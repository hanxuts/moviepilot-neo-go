package metainfo

import (
	"fmt"
	"math"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	maxOverlayPatternLen     = 2000
	maxOverlayExplicitRepeat = 100
	maxOverlayWildcards      = 4
	overlayRegexTimeout      = 50 // ms
	minPrefilterLiteralLen   = 2
	maxEpisodeOffsetResult   = 99999
)

// EpisodeFormatRule 定义 EpisodeFormatRuleTable 中的单条自定义集数定位提取规则。
type EpisodeFormatRule struct {
	Name       string `json:"name,omitempty" yaml:"name,omitempty"`
	Pattern    string `json:"pattern" yaml:"pattern"`
	SeasonGrp  int    `json:"season_group,omitempty" yaml:"season_group,omitempty"`
	BeginGrp   int    `json:"begin_group,omitempty" yaml:"begin_group,omitempty"`
	EndGrp     int    `json:"end_group,omitempty" yaml:"end_group,omitempty"`
	OffsetExpr string `json:"offset_expr,omitempty" yaml:"offset_expr,omitempty"`
}

// WordsSyncSource 描述远程词表同步源（WordsSyncSources）。
type WordsSyncSource struct {
	ID      string   `json:"id,omitempty"`
	Name    string   `json:"name,omitempty"`
	URL     string   `json:"url,omitempty"`
	Enabled bool     `json:"enabled"`
	Tables  []string `json:"tables,omitempty"`
	Words   []string `json:"words,omitempty"`
}

// IncludesIdentifiers 判断远程词表同步源是否面向自定义识别词（未显式限定 Tables 时兼容默认包含 identifiers）。
func (s WordsSyncSource) IncludesIdentifiers() bool {
	if len(s.Tables) == 0 {
		return true
	}
	for _, t := range s.Tables {
		if strings.EqualFold(strings.TrimSpace(t), "identifiers") {
			return true
		}
	}
	return false
}

// IncludesExcludeWords 判断远程词表同步源是否勾选了整理屏蔽词（excludeWords）。
func (s WordsSyncSource) IncludesExcludeWords() bool {
	for _, t := range s.Tables {
		norm := strings.ToLower(strings.TrimSpace(t))
		if norm == "excludewords" || norm == "exclude_words" || norm == "transferexcludewords" {
			return true
		}
	}
	return false
}

// OverlayConfig 汇总 Stage 0 非破坏性词表 Overlay 的全部可热更新配置。
type OverlayConfig struct {
	CustomIdentifiers    []string
	SyncedWords          []string
	WordsSyncSources     []WordsSyncSource
	EpisodeFormatRules   []EpisodeFormatRule
	CustomReleaseGroups  []string
	ContentVariantRules  []string
	CustomizationMarkers []string
}

// ExplicitAnchor 记录显式锚点（{[tmdbid=...;type=...;s=...;e=...]} 或 Emby/Jellyfin 括号 ID）。
type ExplicitAnchor struct {
	TMDBID       *int
	DoubanID     string
	BangumiID    *int
	AnilistID    *int
	MediaSource  string
	MediaID      string
	MediaType    domain.MediaType
	EpisodeGroup string
	BeginSeason  *int
	EndSeason    *int
	BeginEpisode *int
	EndEpisode   *int
}

// HasAny 判断是否提取到任意显式锚点覆盖字段。
func (a ExplicitAnchor) HasAny() bool {
	return a.TMDBID != nil || a.DoubanID != "" || a.BangumiID != nil || a.AnilistID != nil ||
		a.MediaType != "" && a.MediaType != domain.MediaTypeUnknown ||
		a.EpisodeGroup != "" || a.BeginSeason != nil || a.BeginEpisode != nil
}

// OverlayResult 是 Stage 0 输出的无损词表覆写结果。
type OverlayResult struct {
	OriginalText string
	PreparedText string
	SpanMaps     []domain.RuneSpanMap
	AppliedWords []string
	Anchor       ExplicitAnchor
	Warnings     []string
}

// MapPreparedToOrigRune 将改写后串中的 rune 区间 [newStart, newEnd) 反向映射回原串 rune 区间。
func (r OverlayResult) MapPreparedToOrigRune(newStart, newEnd int) (int, int) {
	if len(r.SpanMaps) == 0 {
		return newStart, newEnd
	}
	origStart := mapPointPreparedToOrig(r.SpanMaps, newStart, false)
	origEnd := mapPointPreparedToOrig(r.SpanMaps, newEnd, true)
	if origEnd < origStart {
		origEnd = origStart
	}
	return origStart, origEnd
}

func mapPointPreparedToOrig(spans []domain.RuneSpanMap, pos int, isEnd bool) int {
	delta := 0
	for _, sp := range spans {
		if pos < sp.NewStart {
			return pos - delta
		}
		if pos <= sp.NewEnd {
			if isEnd {
				return sp.OrigEnd
			}
			return sp.OrigStart
		}
		delta += (sp.NewEnd - sp.NewStart) - (sp.OrigEnd - sp.OrigStart)
	}
	return pos - delta
}

type wordRuleKind int

const (
	wordRuleBlock wordRuleKind = iota
	wordRuleReplace
	wordRuleOffset
	wordRuleReplaceAndOffset
)

type compiledWordRule struct {
	raw           string
	kind          wordRuleKind
	patternText   string
	replaceText   string
	replaceRe     *regexp2.Regexp
	frontText     string
	backText      string
	offsetExpr    string
	frontRe       *regexp2.Regexp
	backRe        *regexp2.Regexp
	spanRe        *regexp2.Regexp
	offsetAST     offsetExprNode
	requiredLits  []string // 任一字面量命中才执行正则（顶层预检，加速百条规则场景）
	prefilterFold bool
	errMsg        string
}

// compiledOverlayBundle 缓存预编译好的 Stage 0 规则束与必需字面量 AC 自动机。
type compiledOverlayBundle struct {
	rules          []compiledWordRule
	prefilterAC    *acAutomaton
	literalRules   [][]int // literalRules[acID] -> 对应规则下标（1-based 切片直查，零 map 哈希）
	alwaysRunIdx   []int   // 无法安全推导字面量的规则索引
	epRules        []compiledEpisodeFormatRule
	hasOffsetRules bool    // 是否包含集数偏移规则（供跨主/副标题集偏移 O(1) 短路）
}

type compiledEpisodeFormatRule struct {
	rule EpisodeFormatRule
	re   *regexp2.Regexp
	ast  offsetExprNode
}

var (
	overlayCacheMu sync.RWMutex
	overlayCache   = make(map[string]*compiledOverlayBundle)
)

func isCustomWordDirective(trimmed string) bool {
	return strings.EqualFold(trimmed, "@global") ||
		strings.EqualFold(trimmed, "@no-global") ||
		strings.EqualFold(trimmed, "@isolated")
}

// MergeCustomWords 合并 CustomIdentifiers、SyncedWords 与已启用的 WordsSyncSources（去重保序，支持 @global 原位展开与 @no-global/@isolated 隔离）。
func MergeCustomWords(cfg OverlayConfig) []string {
	var synced []string
	synced = append(synced, cfg.SyncedWords...)
	for _, src := range cfg.WordsSyncSources {
		if src.Enabled && len(src.Words) > 0 && src.IncludesIdentifiers() {
			synced = append(synced, src.Words...)
		}
	}
	seen := make(map[string]struct{}, len(cfg.CustomIdentifiers)+len(synced))
	out := make([]string, 0, len(cfg.CustomIdentifiers)+len(synced))
	add := func(line string) {
		cleaned := strings.TrimRight(line, "\r\n")
		trimmed := strings.TrimSpace(cleaned)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || isCustomWordDirective(trimmed) {
			return
		}
		// 含 `=>` 替换词时保留行尾有意留下的空格（例如 `Soul Land S02 => Soul Land II `），避免替换后与 E183 粘连
		kept := trimmed
		if strings.Contains(cleaned, "=>") {
			kept = strings.TrimLeft(cleaned, " \t")
		}
		if _, ok := seen[kept]; ok {
			return
		}
		seen[kept] = struct{}{}
		out = append(out, kept)
	}
	expandedGlobal := false
	isolated := false
	for _, w := range cfg.CustomIdentifiers {
		tw := strings.TrimSpace(w)
		if strings.EqualFold(tw, "@no-global") || strings.EqualFold(tw, "@isolated") {
			isolated = true
			continue
		}
		if strings.EqualFold(tw, "@global") {
			expandedGlobal = true
			if !isolated {
				for _, sw := range synced {
					add(sw)
				}
			}
			continue
		}
		add(w)
	}
	if !expandedGlobal && !isolated {
		for _, sw := range synced {
			add(sw)
		}
	}
	return out
}

func getCompiledOverlayBundle(words []string, epRules []EpisodeFormatRule) *compiledOverlayBundle {
	if len(words) == 0 && len(epRules) == 0 {
		return &compiledOverlayBundle{}
	}
	var keyB strings.Builder
	for _, w := range words {
		keyB.WriteString(w)
		keyB.WriteByte('\n')
	}
	keyB.WriteString("\x00EP\x00")
	for _, er := range epRules {
		keyB.WriteString(er.Pattern)
		keyB.WriteByte('|')
		keyB.WriteString(er.OffsetExpr)
		keyB.WriteByte('\n')
	}
	key := keyB.String()

	overlayCacheMu.RLock()
	if b, ok := overlayCache[key]; ok {
		overlayCacheMu.RUnlock()
		return b
	}
	overlayCacheMu.RUnlock()

	bundle := compileOverlayBundle(words, epRules)

	overlayCacheMu.Lock()
	if len(overlayCache) > 256 {
		clear(overlayCache)
	}
	overlayCache[key] = bundle
	overlayCacheMu.Unlock()
	return bundle
}

func compileWordBundle(words []string) *compiledOverlayBundle {
	if len(words) == 0 {
		return &compiledOverlayBundle{}
	}
	b := &compiledOverlayBundle{
		rules: make([]compiledWordRule, 0, len(words)),
	}
	var acPats []acPattern
	litToID := make(map[string]int, len(words))

	for _, raw := range words {
		cleaned := strings.TrimRight(raw, "\r\n")
		trimmed := strings.TrimSpace(cleaned)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || isCustomWordDirective(trimmed) {
			continue
		}
		ruleLine := trimmed
		if strings.Contains(cleaned, "=>") {
			ruleLine = strings.TrimLeft(cleaned, " \t")
		}
		r := compileSingleWordRule(ruleLine)
		idx := len(b.rules)
		b.rules = append(b.rules, r)
		if r.errMsg != "" {
			continue
		}
		if (r.kind == wordRuleOffset || r.kind == wordRuleReplaceAndOffset) && r.offsetAST != nil {
			b.hasOffsetRules = true
		}
		if len(r.requiredLits) > 0 && r.prefilterFold {
			for _, lit := range r.requiredLits {
				pid, ok := litToID[lit]
				if !ok {
					pid = len(acPats) + 1
					litToID[lit] = pid
					acPats = append(acPats, acPattern{Pattern: lit, ID: pid})
				}
				for len(b.literalRules) <= pid {
					b.literalRules = append(b.literalRules, nil)
				}
				b.literalRules[pid] = append(b.literalRules[pid], idx)
			}
		} else {
			b.alwaysRunIdx = append(b.alwaysRunIdx, idx)
		}
	}
	if len(acPats) > 0 {
		b.prefilterAC = newACAutomaton(acPats, true)
	}
	return b
}

func compileEpisodeFormatRules(epRules []EpisodeFormatRule) []compiledEpisodeFormatRule {
	if len(epRules) == 0 {
		return nil
	}
	out := make([]compiledEpisodeFormatRule, 0, len(epRules))
	for _, er := range epRules {
		if strings.TrimSpace(er.Pattern) == "" || hasOverlayReDoSRisk(er.Pattern) {
			continue
		}
		re, err := compileSafeRegexp2(er.Pattern, regexp2.IgnoreCase)
		if err != nil {
			continue
		}
		var astNode offsetExprNode
		if strings.TrimSpace(er.OffsetExpr) != "" {
			if n, err := parseOffsetExpr(er.OffsetExpr); err == nil {
				astNode = n
			}
		}
		out = append(out, compiledEpisodeFormatRule{
			rule: er,
			re:   re,
			ast:  astNode,
		})
	}
	return out
}

func compileOverlayBundle(words []string, epRules []EpisodeFormatRule) *compiledOverlayBundle {
	b := compileWordBundle(words)
	b.epRules = compileEpisodeFormatRules(epRules)
	return b
}

// compileSingleWordRule 解析 MoviePilot 4 类自定义识别词：
// 1. 屏蔽词: `<pattern>`
// 2. 替换词: `<pattern> => <replacement>`
// 3. 集偏移: `<front> <> <back> >> <EP+N>`
// 4. 复合词: `<pattern> => <replacement> && <front> <> <back> >> <EP+N>`
func compileSingleWordRule(raw string) compiledWordRule {
	rule := compiledWordRule{raw: raw}

	// 检查复合规则：替换 && 偏移（兼容无空格/多空格分隔符以及单侧 <> 定位，同时保留 `" => "` 右侧有意留白）
	if strings.Contains(raw, "&&") && strings.Contains(raw, "=>") && strings.Contains(raw, "<>") && strings.Contains(raw, ">>") {
		var leftPart, rightPart string
		if andIdx := strings.Index(raw, " && "); andIdx >= 0 {
			leftPart = raw[:andIdx]
			rightPart = raw[andIdx+4:]
		} else {
			parts := strings.SplitN(raw, "&&", 2)
			leftPart = parts[0]
			rightPart = parts[1]
		}
		offIdx := strings.LastIndex(rightPart, ">>")
		if offIdx >= 0 {
			locStr := rightPart[:offIdx]
			locIdx := strings.Index(locStr, "<>")
			if locIdx >= 0 {
				var patText, repText string
				if repIdx := strings.Index(leftPart, " => "); repIdx >= 0 {
					patText = strings.TrimLeft(leftPart[:repIdx], " \t")
					repText = leftPart[repIdx+4:]
				} else if repIdx := strings.Index(leftPart, "=>"); repIdx >= 0 {
					patText = strings.TrimSpace(leftPart[:repIdx])
					repText = strings.TrimSpace(leftPart[repIdx+2:])
				}
				if patText != "" {
					rule.kind = wordRuleReplaceAndOffset
					rule.patternText = patText
					rule.replaceText = repText
					rule.frontText = strings.TrimSpace(locStr[:locIdx])
					rule.backText = strings.TrimSpace(locStr[locIdx+2:])
					rule.offsetExpr = strings.TrimSpace(rightPart[offIdx+2:])
					compileReplacePart(&rule)
					compileOffsetPart(&rule)
					return rule
				}
			}
		}
	}

	// 检查纯集偏移：前定位 <> 后定位 >> 偏移表达式（兼容单侧定位如 `<> 后定位 >> EP+1` 与紧凑写法）
	if strings.Contains(raw, "<>") && strings.Contains(raw, ">>") {
		offIdx := strings.LastIndex(raw, ">>")
		if offIdx >= 0 {
			locStr := raw[:offIdx]
			locIdx := strings.Index(locStr, "<>")
			if locIdx >= 0 {
				rule.kind = wordRuleOffset
				rule.frontText = strings.TrimSpace(locStr[:locIdx])
				rule.backText = strings.TrimSpace(locStr[locIdx+2:])
				rule.offsetExpr = strings.TrimSpace(raw[offIdx+2:])
				compileOffsetPart(&rule)
				return rule
			}
		}
	}

	// 检查替换词：原词 => 新词（标准 `" => "` 切分完整保留右值刻意书写的尾随/前导空格，对齐原版 MoviePilot；兼容无空格紧凑 `=>`）
	if idx := strings.Index(raw, " => "); idx >= 0 {
		rule.kind = wordRuleReplace
		rule.patternText = strings.TrimLeft(raw[:idx], " \t")
		rule.replaceText = raw[idx+4:]
		compileReplacePart(&rule)
		return rule
	}
	if idx := strings.Index(raw, "=>"); idx >= 0 {
		rule.kind = wordRuleReplace
		rule.patternText = strings.TrimSpace(raw[:idx])
		rule.replaceText = strings.TrimSpace(raw[idx+2:])
		compileReplacePart(&rule)
		return rule
	}

	// 默认屏蔽词
	rule.kind = wordRuleBlock
	rule.patternText = raw
	rule.replaceText = ""
	compileReplacePart(&rule)
	return rule
}

func compileReplacePart(rule *compiledWordRule) {
	if rule.patternText == "" {
		rule.errMsg = "空的替换模式"
		return
	}
	if hasOverlayReDoSRisk(rule.patternText) {
		rule.errMsg = fmt.Sprintf("正则存在 ReDoS 风险: %s", rule.patternText)
		return
	}
	re, err := compileSafeRegexp2(rule.patternText, 0)
	if err != nil {
		rule.errMsg = err.Error()
		return
	}
	rule.replaceRe = re
	if lits := extractRequiredLiterals(rule.patternText); len(lits) > 0 {
		rule.requiredLits = lits
		rule.prefilterFold = true
	}
}

func compileOffsetPart(rule *compiledWordRule) {
	astNode, err := parseOffsetExpr(rule.offsetExpr)
	if err != nil {
		rule.errMsg = fmt.Sprintf("集数偏移表达式非法: %v", err)
		return
	}
	// 预校验一次求值
	if _, err := astNode.Eval(1); err != nil {
		rule.errMsg = fmt.Sprintf("集数偏移表达式求值失败: %v", err)
		return
	}
	rule.offsetAST = astNode

	if rule.frontText != "" {
		if hasOverlayReDoSRisk(rule.frontText) {
			rule.errMsg = "前定位正则存在 ReDoS 风险"
			return
		}
		re, err := compileSafeRegexp2(rule.frontText, 0)
		if err != nil {
			rule.errMsg = err.Error()
			return
		}
		rule.frontRe = re
	}
	if rule.backText != "" {
		if hasOverlayReDoSRisk(rule.backText) {
			rule.errMsg = "后定位正则存在 ReDoS 风险"
			return
		}
		re, err := compileSafeRegexp2(rule.backText, 0)
		if err != nil {
			rule.errMsg = err.Error()
			return
		}
		rule.backRe = re
	}
	if rule.frontText != "" && rule.backText != "" {
		spanPat := fmt.Sprintf("(?:%s)(?P<mid>.*?)(?:%s)", rule.frontText, rule.backText)
		re, err := compileSafeRegexp2(spanPat, 0)
		if err != nil {
			rule.errMsg = err.Error()
			return
		}
		rule.spanRe = re
		// 若还没有替换预检字面量，则从前定位推导
		if len(rule.requiredLits) == 0 && rule.kind == wordRuleOffset {
			if lits := extractRequiredLiterals(rule.frontText); len(lits) > 0 {
				rule.requiredLits = lits
				rule.prefilterFold = true
			}
		}
	}
}

func compileSafeRegexp2(pattern string, opts regexp2.RegexOptions) (*regexp2.Regexp, error) {
	re, err := regexp2.Compile(pattern, opts|regexp2.RE2)
	if err != nil {
		// 含 lookaround / 反向引用时回退标准 PCRE 语义（带 50ms 超时与静态 ReDoS 守卫）
		re, err = regexp2.Compile(pattern, opts)
		if err != nil {
			return nil, err
		}
	}
	re.MatchTimeout = overlayRegexTimeout * 1e6 // 50ms
	return re, nil
}

// hasOverlayReDoSRisk 在编译期对正则语法树做静态 ReDoS 守卫（与 filter 包同源规则，零跨包导入）。
func hasOverlayReDoSRisk(pattern string) bool {
	if len(pattern) > maxOverlayPatternLen {
		return true
	}
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		// 若包含 PCRE lookaround 等 syntax.Parse 不支持的扩展，做快速嵌套量词静态扫描
		return quickPCREBacktrackRisk(pattern)
	}
	return walkRegexSyntaxForReDoS(parsed, false)
}

var (
	reQuickNestedQuant = regexp.MustCompile(`\([^()]*(?:[+*]|\{\d*,\d*\})[^()]*\)\s*(?:[+*]|\{\d*,\d*\})`)
	reQuickWildcard    = regexp.MustCompile(`(?:\.|\\[wWsSdD]|\[[^\]]+\])(?:[+*]|\{\d*,\d*\})`)
)

func quickPCREBacktrackRisk(pattern string) bool {
	if reQuickNestedQuant.MatchString(pattern) {
		return true
	}
	if len(reQuickWildcard.FindAllStringIndex(pattern, maxOverlayWildcards)) >= maxOverlayWildcards {
		return true
	}
	return false
}

func walkRegexSyntaxForReDoS(re *syntax.Regexp, insideRepeat bool) bool {
	if re == nil {
		return false
	}
	switch re.Op {
	case syntax.OpConcat:
		wildcards := 0
		for _, sub := range re.Sub {
			if isUnboundedWildcard(sub) {
				wildcards++
				if wildcards >= maxOverlayWildcards {
					return true
				}
			} else {
				wildcards = 0
			}
			if walkRegexSyntaxForReDoS(sub, insideRepeat) {
				return true
			}
		}
		return false
	case syntax.OpStar, syntax.OpPlus, syntax.OpQuest, syntax.OpRepeat:
		minRep, maxRep := repeatBounds(re)
		if maxRep > 0 && maxRep > maxOverlayExplicitRepeat {
			return true
		}
		ambiguous := maxRep < 0 || (maxRep > minRep && maxRep > 1) || maxRep >= 20
		variable := maxRep < 0 || maxRep != minRep
		if insideRepeat && (ambiguous || variable) {
			return true
		}
		for _, sub := range re.Sub {
			if walkRegexSyntaxForReDoS(sub, insideRepeat || ambiguous) {
				return true
			}
		}
		return false
	case syntax.OpAlternate:
		if insideRepeat && len(re.Sub) > 1 {
			// 重叠分支检测：若存在相同首字或含通配符/可空分支则拦截
			if alternateMayOverlap(re.Sub) {
				return true
			}
		}
		for _, sub := range re.Sub {
			if walkRegexSyntaxForReDoS(sub, insideRepeat) {
				return true
			}
		}
		return false
	default:
		for _, sub := range re.Sub {
			if walkRegexSyntaxForReDoS(sub, insideRepeat) {
				return true
			}
		}
		return false
	}
}

func repeatBounds(re *syntax.Regexp) (int, int) {
	switch re.Op {
	case syntax.OpStar:
		return 0, -1
	case syntax.OpPlus:
		return 1, -1
	case syntax.OpQuest:
		return 0, 1
	case syntax.OpRepeat:
		return re.Min, re.Max
	default:
		return 1, 1
	}
}

func isUnboundedWildcard(re *syntax.Regexp) bool {
	if re == nil {
		return false
	}
	if re.Op != syntax.OpStar && re.Op != syntax.OpPlus && !(re.Op == syntax.OpRepeat && re.Max < 0) {
		return false
	}
	if len(re.Sub) != 1 {
		return false
	}
	sub := re.Sub[0]
	return sub.Op == syntax.OpAnyChar || sub.Op == syntax.OpAnyCharNotNL || sub.Op == syntax.OpCharClass
}

func alternateMayOverlap(subs []*syntax.Regexp) bool {
	seenStarts := make(map[rune]struct{}, len(subs))
	for _, s := range subs {
		first, ok := leadingLiteralRune(s)
		if !ok {
			return true // 非常量首字符，保守视为可能重叠
		}
		if _, dup := seenStarts[first]; dup {
			return true
		}
		seenStarts[first] = struct{}{}
	}
	return false
}

func leadingLiteralRune(re *syntax.Regexp) (rune, bool) {
	if re == nil {
		return 0, false
	}
	switch re.Op {
	case syntax.OpLiteral:
		if len(re.Rune) > 0 {
			return unicode.ToLower(re.Rune[0]), true
		}
		return 0, false
	case syntax.OpConcat, syntax.OpCapture:
		for _, sub := range re.Sub {
			if sub.Op == syntax.OpEmptyMatch || sub.Op == syntax.OpBeginLine || sub.Op == syntax.OpBeginText || sub.Op == syntax.OpWordBoundary {
				continue
			}
			return leadingLiteralRune(sub)
		}
	}
	return 0, false
}

// extractRequiredLiterals 从正则 AST 推导命中所必需的字面量集合（任一出现才可能命中）。
// 无法安全推导时返回 nil（始终执行正则，绝不误跳过）。
func extractRequiredLiterals(pattern string) []string {
	parsed, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil
	}
	lits := requiredLiteralsFromNode(parsed)
	if len(lits) == 0 {
		return nil
	}
	// 全部折叠为小写供 AC 自动机统一检索，检查最短字面量长度 >= 2
	seen := make(map[string]struct{}, len(lits))
	out := make([]string, 0, len(lits))
	for _, l := range lits {
		if len(l) < minPrefilterLiteralLen {
			return nil
		}
		low := toASCIIFold(l)
		if _, ok := seen[low]; !ok {
			seen[low] = struct{}{}
			out = append(out, low)
		}
	}
	return out
}

func requiredLiteralsFromNode(re *syntax.Regexp) []string {
	if re == nil {
		return nil
	}
	switch re.Op {
	case syntax.OpLiteral:
		if len(re.Rune) == 0 {
			return nil
		}
		s := string(re.Rune)
		if len(s) >= minPrefilterLiteralLen {
			return []string{s}
		}
		return nil
	case syntax.OpCapture:
		if len(re.Sub) == 1 {
			return requiredLiteralsFromNode(re.Sub[0])
		}
		return nil
	case syntax.OpPlus:
		if len(re.Sub) == 1 {
			return requiredLiteralsFromNode(re.Sub[0])
		}
		return nil
	case syntax.OpRepeat:
		if re.Min >= 1 && len(re.Sub) == 1 {
			return requiredLiteralsFromNode(re.Sub[0])
		}
		return nil
	case syntax.OpConcat:
		var best []string
		var run strings.Builder
		flushRun := func() {
			if run.Len() >= minPrefilterLiteralLen {
				cand := []string{run.String()}
				if betterLiteralSet(cand, best) {
					best = cand
				}
			}
			run.Reset()
		}
		for _, sub := range re.Sub {
			switch sub.Op {
			case syntax.OpLiteral:
				run.WriteString(string(sub.Rune))
			case syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText, syntax.OpWordBoundary, syntax.OpNoWordBoundary:
				continue
			case syntax.OpCapture:
				if len(sub.Sub) == 1 && sub.Sub[0].Op == syntax.OpLiteral {
					run.WriteString(string(sub.Sub[0].Rune))
					continue
				}
				flushRun()
				if cand := requiredLiteralsFromNode(sub); betterLiteralSet(cand, best) {
					best = cand
				}
			default:
				flushRun()
				if cand := requiredLiteralsFromNode(sub); betterLiteralSet(cand, best) {
					best = cand
				}
			}
		}
		flushRun()
		return best
	case syntax.OpAlternate:
		if len(re.Sub) == 0 || len(re.Sub) > 16 {
			return nil
		}
		var merged []string
		for _, sub := range re.Sub {
			req := requiredLiteralsFromNode(sub)
			if len(req) == 0 {
				return nil
			}
			merged = append(merged, req...)
		}
		return merged
	default:
		return nil
	}
}

func betterLiteralSet(cand, cur []string) bool {
	if len(cand) == 0 {
		return false
	}
	if len(cur) == 0 {
		return true
	}
	minLen := func(xs []string) int {
		m := len(xs[0])
		for _, s := range xs[1:] {
			if len(s) < m {
				m = len(s)
			}
		}
		return m
	}
	cm, bm := minLen(cand), minLen(cur)
	if cm != bm {
		return cm > bm
	}
	return len(cand) < len(cur)
}

// =========================================================================
// 纯 Go 递归下降算术集偏移 AST（安全零 eval）
// 支持：整数、EP、括号、+ - * / // % 以及一元 + -
// =========================================================================

type offsetExprNode interface {
	Eval(ep int) (int, error)
}

type offsetConstNode struct{ val int }

func (n offsetConstNode) Eval(_ int) (int, error) { return n.val, nil }

type offsetEPNode struct{}

func (n offsetEPNode) Eval(ep int) (int, error) { return ep, nil }

type offsetUnaryNode struct {
	op    byte
	inner offsetExprNode
}

func (n offsetUnaryNode) Eval(ep int) (int, error) {
	v, err := n.inner.Eval(ep)
	if err != nil {
		return 0, err
	}
	if n.op == '-' {
		return -v, nil
	}
	return v, nil
}

type offsetBinNode struct {
	op    string
	left  offsetExprNode
	right offsetExprNode
}

func (n offsetBinNode) Eval(ep int) (int, error) {
	l, err := n.left.Eval(ep)
	if err != nil {
		return 0, err
	}
	r, err := n.right.Eval(ep)
	if err != nil {
		return 0, err
	}
	switch n.op {
	case "+":
		if (r > 0 && l > math.MaxInt-r) || (r < 0 && l < math.MinInt-r) {
			return 0, fmt.Errorf("集号偏移加法溢出")
		}
		return l + r, nil
	case "-":
		if (r < 0 && l > math.MaxInt+r) || (r > 0 && l < math.MinInt+r) {
			return 0, fmt.Errorf("集号偏移减法溢出")
		}
		return l - r, nil
	case "*":
		if l != 0 && r != 0 {
			if (l == -1 && r == math.MinInt) || (r == -1 && l == math.MinInt) {
				return 0, fmt.Errorf("集号偏移乘法溢出")
			}
			prod := l * r
			if prod/l != r {
				return 0, fmt.Errorf("集号偏移乘法溢出")
			}
			return prod, nil
		}
		return 0, nil
	case "/", "//":
		if r == 0 {
			return 0, fmt.Errorf("除数为零")
		}
		return l / r, nil
	case "%":
		if r == 0 {
			return 0, fmt.Errorf("取模除数为零")
		}
		return l % r, nil
	default:
		return 0, fmt.Errorf("不支持的运算符: %s", n.op)
	}
}

type offsetTokKind int

const (
	otEOF offsetTokKind = iota
	otNum
	otEP
	otOp
	otLParen
	otRParen
)

type offsetTok struct {
	kind offsetTokKind
	text string
	num  int
}

func tokenizeOffsetExpr(expr string) ([]offsetTok, error) {
	var toks []offsetTok
	i := 0
	for i < len(expr) {
		c := expr[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' {
			i++
			continue
		}
		if c >= '0' && c <= '9' {
			j := i
			for j < len(expr) && expr[j] >= '0' && expr[j] <= '9' {
				j++
			}
			v, err := strconv.Atoi(expr[i:j])
			if err != nil {
				return nil, err
			}
			// 禁止隐式乘法如 2EP
			if j+1 < len(expr) && expr[j:j+2] == "EP" {
				return nil, fmt.Errorf("EP 表达式不支持省略运算符")
			}
			toks = append(toks, offsetTok{kind: otNum, text: expr[i:j], num: v})
			i = j
			continue
		}
		if i+1 < len(expr) && expr[i:i+2] == "EP" {
			if i+2 < len(expr) && (isASCIIAlphaNum(expr[i+2]) || expr[i+2] == '_') {
				return nil, fmt.Errorf("EP 占位符格式不正确")
			}
			toks = append(toks, offsetTok{kind: otEP, text: "EP"})
			i += 2
			continue
		}
		if c == '/' && i+1 < len(expr) && expr[i+1] == '/' {
			toks = append(toks, offsetTok{kind: otOp, text: "//"})
			i += 2
			continue
		}
		switch c {
		case '+', '-', '*', '/', '%':
			toks = append(toks, offsetTok{kind: otOp, text: string(c)})
			i++
		case '(':
			toks = append(toks, offsetTok{kind: otLParen, text: "("})
			i++
		case ')':
			toks = append(toks, offsetTok{kind: otRParen, text: ")"})
			i++
		default:
			return nil, fmt.Errorf("集数偏移表达式包含非法字符: %q", c)
		}
	}
	// 检查隐式乘法（例如 `) EP`、`EP (`、`2 (`、`EP 2`）
	for k := 0; k+1 < len(toks); k++ {
		a, b := toks[k].kind, toks[k+1].kind
		if (a == otNum || a == otEP || a == otRParen) && (b == otNum || b == otEP || b == otLParen) {
			return nil, fmt.Errorf("EP 表达式不支持省略运算符")
		}
	}
	toks = append(toks, offsetTok{kind: otEOF})
	return toks, nil
}

type offsetParser struct {
	toks []offsetTok
	pos  int
}

func parseOffsetExpr(expr string) (offsetExprNode, error) {
	trimmed := strings.TrimSpace(expr)
	if trimmed == "" {
		return nil, fmt.Errorf("空偏移表达式")
	}
	toks, err := tokenizeOffsetExpr(trimmed)
	if err != nil {
		return nil, err
	}
	p := &offsetParser{toks: toks}
	node, err := p.parseAddSub()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != otEOF {
		return nil, fmt.Errorf("未预期的多余标记: %s", p.peek().text)
	}
	return node, nil
}

func (p *offsetParser) peek() offsetTok { return p.toks[p.pos] }
func (p *offsetParser) next() offsetTok { t := p.toks[p.pos]; p.pos++; return t }

func (p *offsetParser) parseAddSub() (offsetExprNode, error) {
	left, err := p.parseMulDiv()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == otOp && (p.peek().text == "+" || p.peek().text == "-") {
		op := p.next().text
		right, err := p.parseMulDiv()
		if err != nil {
			return nil, err
		}
		left = offsetBinNode{op: op, left: left, right: right}
	}
	return left, nil
}

func (p *offsetParser) parseMulDiv() (offsetExprNode, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == otOp && (p.peek().text == "*" || p.peek().text == "/" || p.peek().text == "//" || p.peek().text == "%") {
		op := p.next().text
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		left = offsetBinNode{op: op, left: left, right: right}
	}
	return left, nil
}

func (p *offsetParser) parseUnary() (offsetExprNode, error) {
	if p.peek().kind == otOp && (p.peek().text == "+" || p.peek().text == "-") {
		op := p.next().text[0]
		inner, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		return offsetUnaryNode{op: op, inner: inner}, nil
	}
	return p.parsePrimary()
}

func (p *offsetParser) parsePrimary() (offsetExprNode, error) {
	t := p.next()
	switch t.kind {
	case otNum:
		return offsetConstNode{val: t.num}, nil
	case otEP:
		return offsetEPNode{}, nil
	case otLParen:
		inner, err := p.parseAddSub()
		if err != nil {
			return nil, err
		}
		if p.next().kind != otRParen {
			return nil, fmt.Errorf("缺少右括号")
		}
		return inner, nil
	default:
		return nil, fmt.Errorf("无法解析表达式标记: %q", t.text)
	}
}

// =========================================================================
// 显式锚点提取与 Stage 0 执行主入口
// =========================================================================

var (
	reBracedMetaAnchor = regexp.MustCompile(`\{\[([^\]]+)\]\}|\{\[(.+?)\]\}`)
	reEmbyTMDBList     = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\[tmdbid[=\-]\s*(\d+)\s*\]`),
		regexp.MustCompile(`(?i)\[tmdb[=\-]\s*(\d+)\s*\]`),
		regexp.MustCompile(`(?i)\{tmdbid[=\-]\s*(\d+)\s*\}`),
		regexp.MustCompile(`(?i)\{tmdb[=\-]\s*(\d+)\s*\}`),
		regexp.MustCompile(`(?i)\(tmdbid[=\-]\s*(\d+)\s*\)`),
		regexp.MustCompile(`(?i)\(tmdb[=\-]\s*(\d+)\s*\)`),
	}
	reDoubanIDList = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\[doubanid[=\-]\s*(\d+)\s*\]`),
		regexp.MustCompile(`(?i)\[douban[=\-]\s*(\d+)\s*\]`),
		regexp.MustCompile(`(?i)\{doubanid[=\-]\s*(\d+)\s*\}`),
		regexp.MustCompile(`(?i)\{douban[=\-]\s*(\d+)\s*\}`),
		regexp.MustCompile(`(?i)\(doubanid[=\-]\s*(\d+)\s*\)`),
		regexp.MustCompile(`(?i)\(douban[=\-]\s*(\d+)\s*\)`),
	}
	reBangumiIDList = []*regexp.Regexp{
		regexp.MustCompile(`(?i)[\[{]bangumi(?:id)?[=\-]\s*(\d+)\s*[\]}]`),
	}
	reAnilistIDList = []*regexp.Regexp{
		regexp.MustCompile(`(?i)[\[{]anilist(?:id)?[=\-]\s*(\d+)\s*[\]}]`),
	}
	reOffsetNum          = regexp.MustCompile(`(?:[0-9]+|(?:[一二三四五六七八九两兩〇][百佰千仟十拾]?|[十拾]|零[一二三四五六七八九])[一二三四五六七八九十拾百佰千仟两兩〇零]*)`)
	reNonEpSuffix        = regexp.MustCompile(`(?i)^(?:[pik]|fps|bits?|hz|audios?)(?:$|[^A-Za-z0-9])`)
	reNonEpSuffix3D      = regexp.MustCompile(`(?i)^d(?:$|[^A-Za-z0-9])`)
	reNonEpDecimalFPS    = regexp.MustCompile(`(?i)^\.\d+\s*fps(?:$|[^A-Za-z0-9])`)
	reNonEpResRight      = regexp.MustCompile(`(?i)^[x×]\d{3,4}(?:$|[^A-Za-z0-9])`)
	reNonEpResLeft       = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])\d{3,4}[x×]$`)
	reNonEpVersionLeft   = regexp.MustCompile(`(?i)\dv$`)
	reNonEpAnchorKVLeft  = regexp.MustCompile(`(?i)(?:tmdbid|tmdb|doubanid|douban|bangumiid|bangumi|anilistid|anilist|imdbid|tvdbid)\s*[=\-]\s*$`)
	reNonEpPrefix        = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(?:x\.?|h\.?|av|vc-?|mpeg-?|ddp?|dd\+?|ac|aac|e-?ac-?|dts|flac|opus|lpcm|hevc|avc|truehd|hdr|dvp|vp|mp|bd|dvd|rec\.?|hi|ma|s)$`)
	reExplicitEpPref     = regexp.MustCompile(`(?i)(?:(?:^|[^A-Za-z0-9]|S\d{1,2})EP?|第|-)\s*$`)
	reBrokenAnchorKV     = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])(?:tmdbid|tmdb|doubanid|douban|imdbid|tvdbid|bangumiid|bangumi|anilistid|anilist)\s*=\s*[a-z0-9_-]+`)
	reBrokenAnchorSemiKV = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])(?:type|epgroup|episode_group|ep_group|s|e)\s*=\s*[a-z0-9_-]+\s*;\s*(?:type|epgroup|episode_group|ep_group|s|e|tmdbid|tmdb|doubanid|douban|imdbid|tvdbid|bangumiid|bangumi|anilistid|anilist)\s*=`)
)

var explicitAnchorHintAC = newACAutomaton(buildHintPatterns([]string{
	"{[", "tmdb", "douban", "bangumi", "anilist",
}), true)

// ExtractExplicitAnchor 从字符串中提取显式锚点 {[tmdbid=...;type=...;s=...;e=...]} 及括号 ID，
// 返回剥离锚点后的干净文本与结构化锚点。
func ExtractExplicitAnchor(text string) (string, ExplicitAnchor) {
	if !hasExplicitAnchorDelimiter(text) {
		return text, ExplicitAnchor{}
	}
	if cleaned, anc, handled := extractSimpleTMDBAnchorFast(text); handled {
		return cleaned, anc
	}
	var anchor ExplicitAnchor
	if !explicitAnchorHintAC.ContainsAny(text) {
		return text, anchor
	}
	cleaned := text

	// 1. 解析全部 {[key=val;...]} 显式覆盖块（支持单条路径中多个锚点块，如目录 {[tmdbid=123]} + 文件 {[s=2;e=5]}）
	for {
		loc := reBracedMetaAnchor.FindStringSubmatchIndex(cleaned)
		if loc == nil {
			break
		}
		inner := ""
		if loc[2] >= 0 && loc[3] >= 0 {
			inner = cleaned[loc[2]:loc[3]]
		} else if loc[4] >= 0 && loc[5] >= 0 {
			inner = cleaned[loc[4]:loc[5]]
		}
		parseBracedKV(inner, &anchor)
		cleaned = joinStrippedAnchor(cleaned[:loc[0]], cleaned[loc[1]:])
	}

	// 2. 提取 Emby/Jellyfin 风格 [tmdbid=xxx] / {tmdb-xxx} / (tmdb-xxx)
	for _, re := range reEmbyTMDBList {
		if m := re.FindStringSubmatchIndex(cleaned); m != nil {
			if id, ok := parsePositiveID(cleaned[m[2]:m[3]]); ok {
				if anchor.TMDBID == nil {
					v := id
					anchor.TMDBID = &v
				}
				if anchor.MediaSource == "" {
					anchor.MediaSource = "themoviedb"
					anchor.MediaID = strconv.Itoa(id)
				}
			}
			cleaned = strings.TrimSpace(cleaned[:m[0]] + " " + cleaned[m[1]:])
		}
	}

	// 3. Douban / Bangumi / AniList ID
	for _, re := range reDoubanIDList {
		if m := re.FindStringSubmatchIndex(cleaned); m != nil {
			if id, ok := parsePositiveID(cleaned[m[2]:m[3]]); ok {
				if anchor.DoubanID == "" {
					anchor.DoubanID = strconv.Itoa(id)
				}
				if anchor.MediaSource == "" {
					anchor.MediaSource = "douban"
					anchor.MediaID = strconv.Itoa(id)
				}
			}
			cleaned = strings.TrimSpace(cleaned[:m[0]] + " " + cleaned[m[1]:])
		}
	}
	for _, re := range reBangumiIDList {
		if m := re.FindStringSubmatchIndex(cleaned); m != nil {
			if id, ok := parsePositiveID(cleaned[m[2]:m[3]]); ok {
				v := id
				anchor.BangumiID = &v
				if anchor.MediaSource == "" {
					anchor.MediaSource = "bangumi"
					anchor.MediaID = strconv.Itoa(id)
				}
			}
			cleaned = strings.TrimSpace(cleaned[:m[0]] + " " + cleaned[m[1]:])
		}
	}
	for _, re := range reAnilistIDList {
		if m := re.FindStringSubmatchIndex(cleaned); m != nil {
			if id, ok := parsePositiveID(cleaned[m[2]:m[3]]); ok {
				v := id
				anchor.AnilistID = &v
				if anchor.MediaSource == "" {
					anchor.MediaSource = "anilist"
					anchor.MediaID = strconv.Itoa(id)
				}
			}
			cleaned = strings.TrimSpace(cleaned[:m[0]] + " " + cleaned[m[1]:])
		}
	}

	// 折叠多余空格
	cleaned = collapseSpaces(cleaned)
	return cleaned, anchor
}

func parseBracedKV(inner string, anchor *ExplicitAnchor) {
	for _, part := range strings.Split(inner, ";") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(kv[0]))
		v := strings.TrimSpace(kv[1])
		switch k {
		case "tmdbid", "tmdb":
			if id, ok := parsePositiveID(v); ok {
				anchor.TMDBID = &id
				anchor.MediaSource = "themoviedb"
				anchor.MediaID = strconv.Itoa(id)
			}
		case "doubanid", "douban":
			if id, ok := parsePositiveID(v); ok {
				anchor.DoubanID = strconv.Itoa(id)
				if anchor.MediaSource == "" {
					anchor.MediaSource = "douban"
					anchor.MediaID = strconv.Itoa(id)
				}
			}
		case "bangumiid", "bangumi":
			if id, ok := parsePositiveID(v); ok {
				anchor.BangumiID = &id
				if anchor.MediaSource == "" {
					anchor.MediaSource = "bangumi"
					anchor.MediaID = strconv.Itoa(id)
				}
			}
		case "anilistid", "anilist":
			if id, ok := parsePositiveID(v); ok {
				anchor.AnilistID = &id
				if anchor.MediaSource == "" {
					anchor.MediaSource = "anilist"
					anchor.MediaID = strconv.Itoa(id)
				}
			}
		case "type":
			anchor.MediaType = domain.NormalizeMediaType(v)
		case "g", "epgroup", "episode_group", "ep_group":
			anchor.EpisodeGroup = v
		case "s":
			b, e := parseIntRange(v)
			if b != nil {
				anchor.BeginSeason = b
				anchor.EndSeason = e
			}
		case "e":
			b, e := parseIntRange(v)
			if b != nil {
				anchor.BeginEpisode = b
				anchor.EndEpisode = e
			}
		}
	}
}

func parsePositiveID(s string) (int, bool) {
	v, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

func parseIntRange(s string) (*int, *int) {
	parts := strings.SplitN(strings.TrimSpace(s), "-", 2)
	b, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || b < 0 {
		return nil, nil
	}
	if len(parts) == 2 {
		if e, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil && e >= b {
			return &b, &e
		}
	}
	return &b, nil
}

func hasExplicitAnchorDelimiter(text string) bool {
	return strings.IndexByte(text, '{') >= 0 || strings.IndexByte(text, '[') >= 0 || strings.IndexByte(text, '(') >= 0
}

func isAnchorJoinSep(b byte) bool {
	return b == ' ' || b == '\t' || b == '.' || b == '-' || b == '_' || b == '/' || b == '[' || b == ']' || b == '(' || b == ')'
}

func joinStrippedAnchor(left, right string) string {
	if left == "" {
		return strings.TrimSpace(right)
	}
	if right == "" {
		return strings.TrimSpace(left)
	}
	if isAnchorJoinSep(left[len(left)-1]) || isAnchorJoinSep(right[0]) {
		return strings.TrimSpace(left + right)
	}
	return strings.TrimSpace(left + " " + right)
}

// ApplyOverlay 执行 Stage 0 非破坏性词表 Overlay：
// 保留原串，经字面量预检跳过不命中规则，执行替换/屏蔽/算术集偏移并记录精确 RuneSpanMap。
func ApplyOverlay(text string, words []string, epRules []EpisodeFormatRule) OverlayResult {
	if text == "" {
		return OverlayResult{}
	}
	var bundle *compiledOverlayBundle
	if len(words) > 0 {
		// ApplyOverlay 仅依赖词表规则，不耦合 epRules，防止主副标题重复构建双份缓存键
		bundle = getCompiledOverlayBundle(words, nil)
	}
	return applyOverlayWithBundle(text, bundle)
}

func applyOverlayWithBundle(text string, bundle *compiledOverlayBundle) OverlayResult {
	res := OverlayResult{
		OriginalText: text,
		PreparedText: text,
	}
	if text == "" {
		return res
	}

	// 先提取显式锚点（若存在）
	if hasExplicitAnchorDelimiter(text) && explicitAnchorHintAC.ContainsAny(text) {
		stripped, anchor := ExtractExplicitAnchor(text)
		if anchor.HasAny() {
			res.Anchor = anchor
			res.PreparedText = stripped
		}
	}

	if bundle == nil || len(bundle.rules) == 0 {
		warnBrokenExplicitAnchorResidue(res.PreparedText, &res.Warnings)
		return res
	}

	// 快速短路：若既无必须执行的无字面量规则，且 AC 预检也未命中任何必需字面量，直接 O(N) 零分配返回！
	if bundle.prefilterAC != nil && len(bundle.alwaysRunIdx) == 0 && !bundle.prefilterAC.ContainsAny(res.PreparedText) {
		warnBrokenExplicitAnchorResidue(res.PreparedText, &res.Warnings)
		return res
	}

	var stackMask [128]bool
	var candidateMask []bool
	if len(bundle.rules) <= len(stackMask) {
		candidateMask = stackMask[:len(bundle.rules)]
	} else {
		candidateMask = make([]bool, len(bundle.rules))
	}
	for _, idx := range bundle.alwaysRunIdx {
		candidateMask[idx] = true
	}
	if bundle.prefilterAC != nil {
		bundle.prefilterAC.Walk(res.PreparedText, func(_, _, id int) bool {
			if id > 0 && id < len(bundle.literalRules) {
				for _, idx := range bundle.literalRules[id] {
					candidateMask[idx] = true
				}
			}
			return true
		})
	}

	cur := res.PreparedText
	for idx, rule := range bundle.rules {
		if rule.errMsg != "" {
			res.Warnings = append(res.Warnings, rule.errMsg)
			continue
		}
		if !candidateMask[idx] {
			// 注意：前面规则修改了 cur 后，可能新触发后续字面量规则，故若已发生变更则兜底检查字面量
			if cur == res.PreparedText {
				continue
			}
			lowCur := toASCIIFold(cur)
			hit := false
			for _, lit := range rule.requiredLits {
				if strings.Contains(lowCur, lit) {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}

		next, applied, spans := applySingleWordRule(cur, rule)
		if applied {
			cur = next
			res.AppliedWords = append(res.AppliedWords, rule.raw)
			res.SpanMaps = append(res.SpanMaps, spans...)

			// 规则命中并注入显式锚点后立即剥离并合并入 res.Anchor，
			// 防止后续括号处理等规则破坏 {[...]} 结构，同时保留规则表原有执行顺序。
			if hasExplicitAnchorDelimiter(cur) && explicitAnchorHintAC.ContainsAny(cur) {
				if stripped, anc := ExtractExplicitAnchor(cur); anc.HasAny() {
					mergeAnchor(&res.Anchor, anc)
					cur = stripped
				}
			}
		}
	}

	// 兜底：若循环结束后仍存在未抽取的显式锚点，再提取一次
	if cur != res.PreparedText && hasExplicitAnchorDelimiter(cur) && explicitAnchorHintAC.ContainsAny(cur) {
		stripped, anchor2 := ExtractExplicitAnchor(cur)
		if anchor2.HasAny() {
			mergeAnchor(&res.Anchor, anchor2)
			cur = stripped
		}
	}
	res.PreparedText = cur
	warnBrokenExplicitAnchorResidue(res.PreparedText, &res.Warnings)
	return res
}

func warnBrokenExplicitAnchorResidue(text string, warnings *[]string) {
	if reason := detectBrokenExplicitAnchorResidue(text); reason != "" {
		*warnings = append(*warnings, fmt.Sprintf("检测到疑似残缺的显式锚点语法残留（%s），请检查自定义识别词中的 {[...]} 括号是否完整配对", reason))
	}
}

func detectBrokenExplicitAnchorResidue(text string) string {
	// 纳秒级快速预检：正常片名几乎不含 {[、]} 或 =
	if !strings.Contains(text, "{[") && !strings.Contains(text, "]}") && strings.IndexByte(text, '=') < 0 {
		return ""
	}
	if m := reBrokenAnchorKV.FindString(text); m != "" {
		return strings.TrimSpace(m)
	}
	if m := reBrokenAnchorSemiKV.FindString(text); m != "" {
		return strings.TrimSpace(m)
	}
	if strings.Contains(text, "{[") && !reBracedMetaAnchor.MatchString(text) {
		return "未闭合的 {["
	}
	if strings.Contains(text, "]}") && (strings.IndexByte(text, '=') >= 0 || explicitAnchorHintAC.ContainsAny(text)) {
		return "未配对的 ]}"
	}
	return ""
}

func mergeAnchor(dst *ExplicitAnchor, src ExplicitAnchor) {
	if src.TMDBID != nil && dst.TMDBID == nil {
		dst.TMDBID = src.TMDBID
	}
	if src.DoubanID != "" && dst.DoubanID == "" {
		dst.DoubanID = src.DoubanID
	}
	if src.BangumiID != nil && dst.BangumiID == nil {
		dst.BangumiID = src.BangumiID
	}
	if src.AnilistID != nil && dst.AnilistID == nil {
		dst.AnilistID = src.AnilistID
	}
	if src.MediaSource != "" && dst.MediaSource == "" {
		dst.MediaSource = src.MediaSource
		dst.MediaID = src.MediaID
	}
	if src.MediaType != "" && src.MediaType != domain.MediaTypeUnknown && (dst.MediaType == "" || dst.MediaType == domain.MediaTypeUnknown) {
		dst.MediaType = src.MediaType
	}
	if src.EpisodeGroup != "" && dst.EpisodeGroup == "" {
		dst.EpisodeGroup = src.EpisodeGroup
	}
	if src.BeginSeason != nil && dst.BeginSeason == nil {
		dst.BeginSeason = src.BeginSeason
		dst.EndSeason = src.EndSeason
	}
	if src.BeginEpisode != nil && dst.BeginEpisode == nil {
		dst.BeginEpisode = src.BeginEpisode
		dst.EndEpisode = src.EndEpisode
	}
}

func applySingleWordRule(text string, rule compiledWordRule) (string, bool, []domain.RuneSpanMap) {
	cur := text
	applied := false
	var spans []domain.RuneSpanMap

	// Step A: 替换或屏蔽
	if rule.kind == wordRuleBlock || rule.kind == wordRuleReplace || rule.kind == wordRuleReplaceAndOffset {
		if rule.replaceRe != nil {
			replaced, changed, sps := replaceAllWithSpans(cur, rule.replaceRe, rule.replaceText, rule.raw)
			if changed {
				cur = replaced
				applied = true
				spans = append(spans, sps...)
			}
		}
	}

	// Step B: 算术集数偏移（复合规则仅当替换已命中，或原文本身满足定位条件时执行）
	if rule.kind == wordRuleOffset || (rule.kind == wordRuleReplaceAndOffset && applied) {
		if rule.offsetAST != nil {
			shifted, changed, sps := applyEpisodeOffset(cur, rule)
			if changed {
				cur = shifted
				applied = true
				spans = append(spans, sps...)
			}
		}
	}
	return cur, applied, spans
}

func replaceAllWithSpans(text string, re *regexp2.Regexp, repl string, ruleID string) (string, bool, []domain.RuneSpanMap) {
	m, err := re.FindStringMatch(text)
	if err != nil || m == nil {
		return text, false, nil
	}
	runes := []rune(text)
	var out strings.Builder
	out.Grow(len(text))
	var spans []domain.RuneSpanMap
	lastRune := 0
	newRuneOffset := 0

	for m != nil {
		startR := m.Index
		endR := m.Index + m.Length
		if startR < lastRune {
			break
		}
		prefix := string(runes[lastRune:startR])
		out.WriteString(prefix)
		newRuneOffset += startR - lastRune

		// 展开捕获组引用（如 $1 / \1）
		expanded := expandBackrefs(repl, m)
		out.WriteString(expanded)
		repRuneLen := utf8.RuneCountInString(expanded)
		spans = append(spans, domain.RuneSpanMap{
			OrigStart: startR,
			OrigEnd:   endR,
			NewStart:  newRuneOffset,
			NewEnd:    newRuneOffset + repRuneLen,
			RuleID:    ruleID,
		})
		newRuneOffset += repRuneLen
		lastRune = endR

		if m.Length == 0 {
			if endR >= len(runes) {
				break
			}
			out.WriteRune(runes[endR])
			newRuneOffset++
			lastRune = endR + 1
			m, err = re.FindNextMatch(m)
		} else {
			m, err = re.FindNextMatch(m)
		}
		if err != nil {
			break
		}
	}
	out.WriteString(string(runes[lastRune:]))
	return out.String(), len(spans) > 0, spans
}

func expandBackrefs(repl string, m *regexp2.Match) string {
	if !strings.ContainsAny(repl, `\$`) {
		return repl
	}
	groups := m.Groups()
	var b strings.Builder
	b.Grow(len(repl))
	for i := 0; i < len(repl); i++ {
		if (repl[i] == '\\' || repl[i] == '$') && i+1 < len(repl) && repl[i+1] >= '0' && repl[i+1] <= '9' {
			idx := int(repl[i+1] - '0')
			if idx < len(groups) {
				b.WriteString(groups[idx].String())
				i++
				continue
			}
		}
		b.WriteByte(repl[i])
	}
	return b.String()
}

func applyEpisodeOffset(text string, rule compiledWordRule) (string, bool, []domain.RuneSpanMap) {
	if rule.spanRe != nil {
		m, err := rule.spanRe.FindStringMatch(text)
		if err != nil || m == nil {
			return text, false, nil
		}
		midGrp := m.GroupByName("mid")
		if midGrp == nil {
			return text, false, nil
		}
		runes := []rune(text)
		midStart := midGrp.Index
		midEnd := midGrp.Index + midGrp.Length
		midStr := string(runes[midStart:midEnd])
		prefixContext := string(runes[:midStart])
		shiftedMid, changed := shiftNumbersInSpan(midStr, prefixContext, rule.offsetAST)
		if !changed {
			return text, false, nil
		}
		newText := string(runes[:midStart]) + shiftedMid + string(runes[midEnd:])
		spans := []domain.RuneSpanMap{{
			OrigStart: midStart,
			OrigEnd:   midEnd,
			NewStart:  midStart,
			NewEnd:    midStart + utf8.RuneCountInString(shiftedMid),
			RuleID:    rule.raw,
		}}
		return newText, true, spans
	}

	// 单侧定位：仅前定位或仅后定位
	runes := []rune(text)
	searchStart := 0
	searchEnd := len(runes)
	if rule.frontRe != nil {
		m, err := rule.frontRe.FindStringMatch(text)
		if err != nil || m == nil {
			return text, false, nil
		}
		searchStart = m.Index + m.Length
	}
	if rule.backRe != nil {
		m, err := rule.backRe.FindStringMatch(text)
		if err != nil || m == nil {
			return text, false, nil
		}
		searchEnd = m.Index
	}
	if searchStart >= searchEnd {
		return text, false, nil
	}
	midStr := string(runes[searchStart:searchEnd])
	shiftedMid, changed := shiftNumbersInSpan(midStr, string(runes[:searchStart]), rule.offsetAST)
	if !changed {
		return text, false, nil
	}
	newText := string(runes[:searchStart]) + shiftedMid + string(runes[searchEnd:])
	spans := []domain.RuneSpanMap{{
		OrigStart: searchStart,
		OrigEnd:   searchEnd,
		NewStart:  searchStart,
		NewEnd:    searchStart + utf8.RuneCountInString(shiftedMid),
		RuleID:    rule.raw,
	}}
	return newText, true, spans
}

func shiftNumbersInSpan(mid string, globalPrefix string, astNode offsetExprNode) (string, bool) {
	locs := reOffsetNum.FindAllStringIndex(mid, -1)
	if len(locs) == 0 {
		return mid, false
	}
	var out strings.Builder
	out.Grow(len(mid))
	last := 0
	changed := false

	for _, loc := range locs {
		numStr := mid[loc[0]:loc[1]]
		leftCtx := globalPrefix + mid[:loc[0]]
		rightCtx := mid[loc[1]:]

		// 受保护数字豁免：1080p / 720p / 60fps / 10bit / 5.1 声道 / x264 / H265 / 四位年份
		if isProtectedNonEpisodeNumber(numStr, leftCtx, rightCtx) {
			continue
		}
		epVal, ok := parseChineseOrArabicInt(numStr)
		if !ok {
			continue
		}
		newVal, err := astNode.Eval(epVal)
		if err != nil || newVal <= 0 || newVal > maxEpisodeOffsetResult {
			// 非正集号中止本次偏移，防破坏原串
			return mid, false
		}
		formatted := strconv.Itoa(newVal)
		// 保持前导零宽度（例如 01 -> 13 或 02）
		if isAllASCIIDigits(numStr) && len(numStr) > len(formatted) {
			formatted = strings.Repeat("0", len(numStr)-len(formatted)) + formatted
		}
		out.WriteString(mid[last:loc[0]])
		out.WriteString(formatted)
		last = loc[1]
		changed = true
	}
	if !changed {
		return mid, false
	}
	out.WriteString(mid[last:])
	return out.String(), true
}

func isInsideExplicitAnchor(leftCtx, rightCtx string) bool {
	// 1. 位于 {[...]} 显式锚点块内部（保护 tmdbid / doubanid / s / e 等所有键值数字不被偏移篡改或触发上限中止）
	if openIdx := strings.LastIndex(leftCtx, "{["); openIdx >= 0 {
		closeIdx := strings.LastIndex(leftCtx, "]}")
		if closeIdx < openIdx && strings.Contains(rightCtx, "]}") {
			return true
		}
	}
	// 2. 紧跟 Emby/Jellyfin 等显式 ID 键（[tmdbid=xxx] / {tmdb-xxx} / (douban-xxx) 等）
	if reNonEpAnchorKVLeft.MatchString(leftCtx) {
		return true
	}
	return false
}

func isProtectedNonEpisodeNumber(numStr, leftCtx, rightCtx string) bool {
	if isInsideExplicitAnchor(leftCtx, rightCtx) {
		return true
	}
	if reNonEpSuffix.MatchString(rightCtx) {
		return true
	}
	if reNonEpPrefix.MatchString(leftCtx) {
		return true
	}
	// 保护 3D 中的 3（避免正偏改坏或负偏因 3-N<=0 中止整条偏移）
	if numStr == "3" && reNonEpSuffix3D.MatchString(rightCtx) {
		return true
	}
	// 保护小数帧率整数段（23.976fps / 29.97fps / 59.94fps）
	if isAllASCIIDigits(numStr) && reNonEpDecimalFPS.MatchString(rightCtx) {
		return true
	}
	// 保护分辨率 WxH（如 3840x2160 / 1920x1080 / 1280x720），限定 3~4 位数字防误伤 1x02 季集记法
	if isAllASCIIDigits(numStr) && len(numStr) >= 3 && len(numStr) <= 4 {
		if reNonEpResRight.MatchString(rightCtx) || reNonEpResLeft.MatchString(leftCtx) {
			return true
		}
	}
	// 保护集号后缀版本号（如 01v2 / E05v3 中的 2/3）
	if isAllASCIIDigits(numStr) && len(numStr) <= 2 && reNonEpVersionLeft.MatchString(leftCtx) {
		return true
	}
	// 保护声道 5.1 / 7.1 / 2.0
	if len(rightCtx) >= 2 && rightCtx[0] == '.' && (rightCtx[1] == '0' || rightCtx[1] == '1') {
		if len(rightCtx) == 2 || !isASCIIAlphaNum(rightCtx[2]) {
			if numStr == "2" || numStr == "5" || numStr == "6" || numStr == "7" {
				return true
			}
		}
	}
	if len(leftCtx) >= 2 && leftCtx[len(leftCtx)-1] == '.' {
		prev := leftCtx[len(leftCtx)-2]
		if (prev == '2' || prev == '5' || prev == '6' || prev == '7') && (numStr == "0" || numStr == "1") {
			return true
		}
	}
	// 保护四位年份（1895..2099），除非紧邻显式 E/EP/第/- 前缀
	if len(numStr) == 4 && isAllASCIIDigits(numStr) {
		if v, err := strconv.Atoi(numStr); err == nil && v >= 1895 && v <= 2099 {
			if !reExplicitEpPref.MatchString(leftCtx) {
				return true
			}
		}
	}
	return false
}

var (
	reCrossFieldCNSubEp = regexp.MustCompile(`第\s*[0-9一二三四五六七八九十拾百佰千仟两兩零〇]+(?:\s*[-~～–—至到]\s*第?\s*[0-9一二三四五六七八九十拾百佰千仟两兩零〇]+)?\s*[集话話期回]`)
	reCrossFieldENSubEp = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(?:S\d{1,2}\s*)?(?:Episode|EP|E)\s*\d{1,4}(?:\s*[-~～–—]\s*(?:Episode|EP|E)?\s*\d{1,4})?(?:$|[^A-Za-z0-9])`)
)

// applyCrossFieldSubtitleOffsets 处理「主标题命中触发定位/替换、集号仅出现在副标题」的跨字段集偏移场景：
// 仅在主标题无集号、且规则未在副标题直接命中时触发，并严格只偏移副标题里的显式集号（如 第01集 / EP01 / E01-E02），
// 避免误伤副标题里的年份、评分、分辨率或豆瓣编号。
func applyCrossFieldSubtitleOffsets(rawTitle, preparedTitle, preparedSub string, bundle *compiledOverlayBundle, titleApplied, subApplied []string) (string, []string) {
	if preparedSub == "" || bundle == nil || !bundle.hasOffsetRules {
		return preparedSub, nil
	}
	subAppliedSet := make(map[string]struct{}, len(subApplied))
	for _, w := range subApplied {
		subAppliedSet[w] = struct{}{}
	}
	titleAppliedSet := make(map[string]struct{}, len(titleApplied))
	for _, w := range titleApplied {
		titleAppliedSet[w] = struct{}{}
	}

	cur := preparedSub
	var newlyApplied []string
	for _, rule := range bundle.rules {
		if rule.errMsg != "" || rule.offsetAST == nil {
			continue
		}
		if rule.kind != wordRuleOffset && rule.kind != wordRuleReplaceAndOffset {
			continue
		}
		if _, alreadySub := subAppliedSet[rule.raw]; alreadySub {
			continue
		}
		// 判定该偏移规则是否在主标题上成立
		matchedTitle := false
		switch rule.kind {
		case wordRuleReplaceAndOffset:
			// 复合规则「A => B && 前定位 <> 后定位 >> EP+N」必须先满足左侧替换在主标题命中，
			// 严禁在左侧替换未命中时退化去裸匹配前定位（如 S01）误伤其他不相关作品。
			if _, ok := titleAppliedSet[rule.raw]; ok {
				if rule.frontRe == nil {
					matchedTitle = true
				} else if ok, _ := rule.frontRe.MatchString(preparedTitle); ok {
					matchedTitle = true
				} else if rawTitle != preparedTitle {
					matchedTitle, _ = rule.frontRe.MatchString(rawTitle)
				}
			}
		case wordRuleOffset:
			// 纯偏移规则若已在主标题生效过，严禁再对副标题做二次偏移
			if _, ok := titleAppliedSet[rule.raw]; ok {
				continue
			}
			if rule.frontRe != nil {
				if ok, _ := rule.frontRe.MatchString(preparedTitle); ok {
					matchedTitle = true
				} else if rawTitle != preparedTitle {
					matchedTitle, _ = rule.frontRe.MatchString(rawTitle)
				}
			}
		}
		if !matchedTitle {
			continue
		}

		// 若配置了后定位：
		// 1) 优先在副标题中查找位于集号之后的后定位并仅偏移其前段显式集号；
		// 2) 若副标题中无后定位，或后定位出现在集号之前（如 "2025国创 | 百炼成神 | 第01-12集"）导致前段无可偏移集号，
		//    则要求主标题满足该后定位（如 S01 <> 2025 >> EP+104 的年份限定）才对整段副标题显式集号应用偏移；
		//    主副标题均不满足后定位时禁止跨字段偏移。
		var shiftedCur string
		changed := false
		if rule.backRe != nil {
			runes := []rune(cur)
			for m, err := rule.backRe.FindStringMatch(cur); err == nil && m != nil; m, err = rule.backRe.FindNextMatch(m) {
				if m.Index > 0 {
					target := string(runes[:m.Index])
					if st, ok := shiftExplicitSubtitleEpisodes(target, rule.offsetAST); ok {
						shiftedCur = st + string(runes[m.Index:])
						changed = true
						break
					}
				}
			}
			if !changed {
				backInTitle, _ := rule.backRe.MatchString(preparedTitle)
				if !backInTitle && rawTitle != preparedTitle {
					backInTitle, _ = rule.backRe.MatchString(rawTitle)
				}
				if !backInTitle {
					continue
				}
				shiftedCur, changed = shiftExplicitSubtitleEpisodes(cur, rule.offsetAST)
			}
		} else {
			shiftedCur, changed = shiftExplicitSubtitleEpisodes(cur, rule.offsetAST)
		}
		if !changed {
			continue
		}
		cur = shiftedCur
		newlyApplied = append(newlyApplied, rule.raw)
		subAppliedSet[rule.raw] = struct{}{}
	}
	return cur, newlyApplied
}

// shiftExplicitSubtitleEpisodes 仅对副标题中明确带有集数标识（第X集/话/期/回 或 E/EP+数字）的片段应用偏移公式。
func shiftExplicitSubtitleEpisodes(sub string, astNode offsetExprNode) (string, bool) {
	if sub == "" || astNode == nil {
		return sub, false
	}
	changedAny := false
	applyOneRegex := func(text string, re *regexp.Regexp) (string, bool) {
		locs := re.FindAllStringIndex(text, -1)
		if len(locs) == 0 {
			return text, false
		}
		var out strings.Builder
		out.Grow(len(text))
		last := 0
		changed := false
		for _, loc := range locs {
			seg := text[loc[0]:loc[1]]
			shifted, ok := shiftNumbersInSpan(seg, text[:loc[0]], astNode)
			if !ok {
				continue
			}
			out.WriteString(text[last:loc[0]])
			out.WriteString(shifted)
			last = loc[1]
			changed = true
		}
		if !changed {
			return text, false
		}
		out.WriteString(text[last:])
		return out.String(), true
	}

	cur := sub
	if next, ok := applyOneRegex(cur, reCrossFieldCNSubEp); ok {
		cur = next
		changedAny = true
	}
	if !changedAny {
		if next, ok := applyOneRegex(cur, reCrossFieldENSubEp); ok {
			cur = next
			changedAny = true
		}
	}
	return cur, changedAny
}

func isAllASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func collapseSpaces(s string) string {
	// 绝大多数正常片名无前导/尾随空白且无连续空格，O(N) 预检命中即零分配原样返回
	n := len(s)
	if n == 0 {
		return ""
	}
	needsNorm := false
	prevSpace := true // 用于同时检测前导空白
	for i := 0; i < n; {
		b := s[i]
		if b < 0x80 {
			if b == ' ' {
				if prevSpace {
					needsNorm = true
					break
				}
				prevSpace = true
				i++
				continue
			}
			if b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f' {
				needsNorm = true
				break
			}
			prevSpace = false
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if unicode.IsSpace(r) {
			needsNorm = true
			break
		}
		prevSpace = false
		i += size
	}
	if !needsNorm && !prevSpace {
		return s
	}

	var b strings.Builder
	b.Grow(n)
	inSpace := true
	for i := 0; i < n; {
		c := s[i]
		if c < 0x80 {
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f' {
				if !inSpace && b.Len() > 0 {
					inSpace = true
				}
				i++
				continue
			}
			if inSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			inSpace = false
			b.WriteByte(c)
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if unicode.IsSpace(r) {
			if !inSpace && b.Len() > 0 {
				inSpace = true
			}
		} else {
			if inSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			inSpace = false
			b.WriteRune(r)
		}
		i += size
	}
	return b.String()
}

// ApplyEpisodeFormatRules 使用 EpisodeFormatRuleTable 尝试从文本提取季集号（自定义兜底规则）。
func ApplyEpisodeFormatRules(text string, epRules []EpisodeFormatRule) (season *int, beginEp *int, endEp *int, matched bool) {
	if len(epRules) == 0 || text == "" {
		return nil, nil, nil, false
	}
	bundle := getCompiledOverlayBundle(nil, epRules)
	return applyEpisodeFormatRulesWithBundle(text, bundle.epRules)
}

func applyEpisodeFormatRulesWithBundle(text string, epRules []compiledEpisodeFormatRule) (season *int, beginEp *int, endEp *int, matched bool) {
	if len(epRules) == 0 || text == "" {
		return nil, nil, nil, false
	}
	for _, cr := range epRules {
		m, err := cr.re.FindStringMatch(text)
		if err != nil || m == nil {
			continue
		}
		groups := m.Groups()
		getInt := func(idx int) *int {
			if idx <= 0 || idx >= len(groups) {
				return nil
			}
			v, ok := parseChineseOrArabicInt(groups[idx].String())
			if !ok {
				return nil
			}
			return &v
		}
		bgIdx := cr.rule.BeginGrp
		if bgIdx <= 0 {
			bgIdx = 1
		}
		b := getInt(bgIdx)
		if b == nil {
			continue
		}
		e := getInt(cr.rule.EndGrp)
		s := getInt(cr.rule.SeasonGrp)
		if cr.ast != nil {
			nb, berr := cr.ast.Eval(*b)
			if berr == nil && nb > 0 && nb <= maxEpisodeOffsetResult {
				if e != nil {
					ne, eerr := cr.ast.Eval(*e)
					if eerr == nil && ne > 0 && ne <= maxEpisodeOffsetResult {
						b = &nb
						e = &ne
					}
				} else {
					b = &nb
				}
			}
		}
		return s, b, e, true
	}
	return nil, nil, nil, false
}

func chineseDigitVal(r rune) (int, bool) {
	switch r {
	case '零', '〇', '0':
		return 0, true
	case '一', '壹', '1':
		return 1, true
	case '二', '两', '兩', '贰', '貳', '弐', '2':
		return 2, true
	case '三', '叁', '參', '参', '3':
		return 3, true
	case '四', '肆', '4':
		return 4, true
	case '五', '伍', '5':
		return 5, true
	case '六', '陆', '陸', '6':
		return 6, true
	case '七', '柒', '7':
		return 7, true
	case '八', '捌', '8':
		return 8, true
	case '九', '玖', '9':
		return 9, true
	default:
		return 0, false
	}
}

func chineseUnitVal(r rune) int {
	switch r {
	case '十', '拾':
		return 10
	case '百', '佰':
		return 100
	case '千', '仟':
		return 1000
	default:
		return 0
	}
}

// parseChineseOrArabicInt 将阿拉伯数字、中文数字（含两/兩/〇/十/百/千）与日文大写数字（弐/参）解析为整数。
func parseChineseOrArabicInt(s string) (int, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if isAllASCIIDigits(s) {
		v, err := strconv.Atoi(s)
		if err != nil {
			return 0, false
		}
		return v, true
	}
	// 零分配遍历 UTF-8 字符（严禁每次构建 map[rune]int 与 []rune 切片）
	hasUnit := false
	for _, r := range s {
		if chineseUnitVal(r) != 0 {
			hasUnit = true
			break
		}
	}
	if !hasUnit {
		// 逐位拼接，如 "〇一" -> 1, "一二" -> 12
		total := 0
		for _, r := range s {
			d, ok := chineseDigitVal(r)
			if !ok {
				return 0, false
			}
			total = total*10 + d
		}
		return total, true
	}

	total := 0
	current := 0
	hasDigit := false
	for _, r := range s {
		if d, ok := chineseDigitVal(r); ok {
			current = d
			hasDigit = true
		} else if u := chineseUnitVal(r); u != 0 {
			if !hasDigit && u == 10 {
				current = 1
			}
			total += current * u
			current = 0
			hasDigit = false
		} else {
			return 0, false
		}
	}
	total += current
	return total, true
}
