package metainfo

import (
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
)

// builtinReleaseGroups 完整内置 50+ PT 站群与动漫字幕组字典（源自定义事实表）。
var builtinReleaseGroups = []string{
	// 0ff
	"FFAB", "FFWEB", "FFCD", "FFEDU", "FFEB", "FFTV",
	// audiences
	"Audies", "ADAudio", "ADEbook", "ADE", "ADMusic", "ADWeb",
	// beitai
	"BeiTai",
	// btschool
	"BtsCHOOL", "BtsHD", "BtsPAD", "BtsTV", "Zone",
	// carpt
	"CarPT",
	// chdbits
	"CHDBits", "CHDPAD", "CHDHKTV", "CHDTV", "CHDWEB", "CHD", "StBOX", "OneHD", "Lee", "xiaopie",
	// eastgame
	"iNT-TLF", "HALFC-TLF", "MiniSD-TLF", "MiniHD-TLF", "MiniFHD-TLF", "TLF",
	// gainbound
	"DGB", "GBWEB",
	// hares
	"HaresMV", "HaresTV", "HaresWeb", "Hares",
	// hdarea
	"HDApad", "HDArea", "HDATV", "EPiC",
	// hdchina
	"HDChina", "HDCTV", "HDC", "k9611", "tudou", "iHD",
	// hddolby
	"Dream", "DBTV", "HDo", "QHstudIo",
	// hdfans
	"beAstTV", "beAst",
	// hdhome
	"HDHome", "HDHPad", "HDHTV", "HDHWEB", "HDH",
	// hdpt
	"HDPTWeb", "HDPT",
	// hdsky
	"HDSky", "HDSTV", "HDSPad", "HDSWEB", "HDS", "AQLJ",
	// hdzone
	"HDZone", "HDZ",
	// hhanclub
	"HHWEB",
	// htpt
	"HTPT",
	// keepfrds
	"FRDS", "Yumi", "cXcY",
	// lemonhd
	"LeagueCD", "LeagueHD", "LeagueMV", "LeagueTV", "LeagueNF", "LeagueWEB", "LHD", "i18n", "CiNT",
	// mteam
	"MTeamTV", "MTeam", "MPAD", "MWeb",
	// ourbits
	"OurBits", "OurTV", "FLTTH", "Ao", "PbK", "MGs", "iLoveHD", "iLoveTV",
	// panda
	"Panda", "AilMWeb",
	// piggo
	"PiGoNF", "PiGoHB", "PiGoWEB",
	// pterclub
	"PTerDIY", "PTerGame", "PTerMV", "PTerTV", "PTerWEB", "PTer",
	// pthome
	"PTHAudio", "PTHeBook", "PTHmusic", "PTHome", "PTHtv", "PTHWEB", "PTH",
	// ptsbao
	"PTsbao", "OPS", "FFansAIeNcE", "FFansBD", "FFansDVD", "FFansDIY", "FFansTV", "FFansWEB", "FHDMv", "SGXT",
	// putao
	"PuTao",
	// springsunday
	"CMCTV", "CMCT",
	// sharkpt
	"SharkWEB", "SharkDIY", "SharkTV", "SharkMV", "Shark",
	// tjupt
	"TJUPT",
	// totheglory
	"TTG", "WiKi", "NGB", "DoA", "ARiN", "ExREN",
	// U2
	"U2",
	// others
	"BMDru", "BeyondHD", "BTN", "Cfandora", "CtrlHD", "CMRG", "CHORTLE",
	"DON", "EDITH", "EPSiLON", "EVO", "FLUX", "FraMeSToR", "FULLBRUTALiTY",
	"HONEyG", "HONE", "Kitsune", "MMR", "NoGroup", "NTb", "NTG", "PandaMoon",
	"playWEB", "RAWR", "SMURF", "TEPES", "TMT", "Taengoo", "TrollHD", "VARYG", "ZmWeb",
	"CiNEPHiLES", "HiDt", "FULLSiZE", "CAKES", "BYNDR", "SumVision", "ETHEL", "SAiNT", "ZdS",
	"AGSVWEB", "FROGWeb", "FROGE", "FROG", "UBits", "UBWEB", "UBTV",
	"DepWeb", "OnlyWeb", "3MWEB", "NHDWEB", "LuckAni", "CSPT", "MainFrame", "BAKED", "GodDramas", "GrassTV", "TheFarm", "PSA",
	// anime
	"ANi", "HYSUB", "KTXP", "LoliHouse", "MCE", "Nekomoe kissaten", "SweetSub", "MingY",
	"Lilith-Raws", "NC-Raws", "VCB-Studio", "SubsPlease", "Erai-raws", "Nix-Raws",
	"DBD-Raws", "GM-Team", "AI-Raws", "7³ACG", "MagicStar", "ANK-Raws",
	"SBSUB", "smzase", "OPFansMaplesnow", "Sakurato", "Haruhana", "KitaujiSub", "Studio GreenTea",
	"织梦字幕组", "枫叶字幕组", "猎户手抄部", "喵萌奶茶屋", "漫猫字幕社",
	"霜庭云花Sub", "北宇治字幕组", "氢气烤肉架", "云歌字幕组", "萌樱字幕组", "极影字幕社",
	"悠哈璃羽字幕社", "❀拨雪寻春❀", "沸羊羊制作", "沸羊羊字幕组", "桜都字幕组", "樱都字幕组",
	"银色子弹字幕组", "三明治摆烂组", "OPFans枫雪动漫", "绿茶字幕组",
}

// ReleaseGroupResult 表达双轨官组还原结果：
// Team 为归并官组名（如 "ADWeb"），Source 为保留完整压制者@官组或联合组的原始串（如 "BiVerse@ADWeb" / "LoliHouse&VCB-Studio"）。
type ReleaseGroupResult struct {
	Team   string
	Source string
}

type customGroupRegex struct {
	re           *regexp.Regexp
	re2          *regexp2.Regexp
	hasOwnBounds bool // 正则自身显式声明了锚点/边界/定界符（如 ^ / $ / \[ / (?<= 等），不再受硬编码左右定界二次否决
}

type releaseGroupMatcher struct {
	ac          *acAutomaton
	knownSet    map[string]string // lower -> canonical
	customRegex []customGroupRegex
}

var (
	defaultGroupMatcherOnce sync.Once
	defaultGroupMatcher     *releaseGroupMatcher

	customGroupCacheMu sync.RWMutex
	customGroupCache   = make(map[string]*releaseGroupMatcher)

	reAtInvalidChar = regexp.MustCompile(`[/\\:*?"<>|\s@&]`)
	reAtEncoderTech = regexp.MustCompile(
		`(?i)^(?:DIY|\d+|\d{3,4}[pi]|[248]K|\d{3,4}x\d{3,4}|UHD|FHD|QHD|HD|SD|` +
			`H\.?26[45]|x\.?26[45]|HEVC|AVC|AV1|VP9|VC-?1|MPEG-?[24]?|Xvid|DivX|` +
			`\d{1,2}bits?|Hi10P?|Ma10p|\d{2,3}fps|` +
			`AAC\d*|FLAC|AC3|EAC3|DDP\d*|DD\+\d*|DD\d*|DTS|DTSHD|DTS-?HD|MA|HR|` +
			`TrueHD|Atmos|LPCM|OPUS|Vorbis|MP3|ALAC|AV[3S]A|\dAudios?|` +
			`HDR\d*|HDR10\+|HDR10P|HDR10Plus|HDRVivid|Dolby|DolbyVision|DoVi|DV|HLG|SDR|3D|HQ|EDR|VIVID|` +
			`WEB-?DL|WEB|DL|WEBRip|Blu-?Ray|Blu|Ray|BDRip|BDRemux|BD|DVD|DVDRip|HDTV|UHDTV|HDRip|REMUX|SDTV|` +
			`REPACK|PROPER|RERIP|UNCUT|UNRATED|EXTENDED|INTERNAL|COMPLETE|LIMITED|` +
			`MKV|MP4|AVI|TS|M2TS|MOV|WMV|FLV|WEBM|STRM|ISO|RMVB|ASS|SSA|SRT|PGS|SUP|VTT|SUB|` +
			`CHS|CHT|SC|TC|GB|BIG5|JPSC|JPTC|JPN|ENG)$`,
	)
	reGroupSeasonEpToken   = regexp.MustCompile(`(?i)^(?:S\d{1,4}(?:[\s._\-]?EP?\d{1,4})?|EP?\d{1,4})$`)
	reGroupAudioChanToken  = regexp.MustCompile(`(?i)^(?:AAC|FLAC|AC3|E-?AC-?3|EAC3|DDPA|DDP|DD\+|DD|DTS(?:-?HD)?(?:MA|HR)?|TrueHD|LPCM|PCM|OPUS|MP[23]|ALAC|AV[3S]A)(?:x[1-9])?[12567]\.[01]$`)
	reAtCompoundTechPrefix = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(?:WEB|Blu|DTS|H|x)[-._]$`)
	reVersionAfterGroup    = regexp.MustCompile(`(?i)^-(?:v\d+|fix|(?:Part|CD|Disc|DVD)(?:\d+|[ABC]|I{1,3}))(?:[^A-Za-z0-9]|$)`)
	reTailGroup            = regexp.MustCompile(`-([A-Za-z0-9_@#.\p{Han}&]+)(?:\.[A-Za-z0-9]{2,4})?$`)
)

const maxAtChainSegments = 6

func getReleaseGroupMatcher(customGroups []string) *releaseGroupMatcher {
	if len(customGroups) == 0 {
		defaultGroupMatcherOnce.Do(func() {
			defaultGroupMatcher = buildReleaseGroupMatcher(nil)
		})
		return defaultGroupMatcher
	}
	key := strings.Join(customGroups, "\x00")
	customGroupCacheMu.RLock()
	if m, ok := customGroupCache[key]; ok {
		customGroupCacheMu.RUnlock()
		return m
	}
	customGroupCacheMu.RUnlock()

	m := buildReleaseGroupMatcher(customGroups)
	customGroupCacheMu.Lock()
	if len(customGroupCache) > 64 {
		clear(customGroupCache)
	}
	customGroupCache[key] = m
	customGroupCacheMu.Unlock()
	return m
}

func buildReleaseGroupMatcher(customGroups []string) *releaseGroupMatcher {
	knownSet := make(map[string]string, len(builtinReleaseGroups)+len(customGroups))
	pats := make([]acPattern, 0, len(builtinReleaseGroups)+len(customGroups))
	var customRe []customGroupRegex

	addLiteral := func(g string) {
		g = strings.TrimSpace(g)
		if g == "" {
			return
		}
		low := strings.ToLower(g)
		if _, ok := knownSet[low]; ok {
			return
		}
		knownSet[low] = g
		pats = append(pats, acPattern{Pattern: g, ID: len(pats) + 1, Tag: g})
	}

	for _, g := range builtinReleaseGroups {
		addLiteral(g)
	}
	for _, cg := range customGroups {
		cg = strings.TrimSpace(cg)
		if cg == "" || strings.HasPrefix(cg, "#") {
			continue
		}
		if strings.ContainsAny(cg, `()[]{}*+?|^$\`) {
			hasBounds := customRegexHasExplicitBounds(cg)
			if re, err := regexp.Compile("(?i)(?:" + cg + ")"); err == nil {
				customRe = append(customRe, customGroupRegex{re: re, hasOwnBounds: hasBounds})
				continue
			}
			// 兼容 PCRE 零宽断言（如 (?<=@)OnlyAfterAt / (?<!...) / (?=...)），严禁静默退化为字面量
			if re2, err := regexp2.Compile(cg, regexp2.IgnoreCase); err == nil {
				re2.MatchTimeout = 50 * time.Millisecond
				customRe = append(customRe, customGroupRegex{re2: re2, hasOwnBounds: true})
				continue
			}
			// 若显式含断言语法但正则非法，直接忽略不降级为字面量
			if strings.Contains(cg, "(?") {
				continue
			}
		}
		addLiteral(cg)
	}

	return &releaseGroupMatcher{
		ac:          newACAutomaton(pats, true),
		knownSet:    knownSet,
		customRegex: customRe,
	}
}

func customRegexHasExplicitBounds(pat string) bool {
	return strings.HasPrefix(pat, "^") ||
		strings.HasSuffix(pat, "$") ||
		strings.Contains(pat, `\[`) ||
		strings.Contains(pat, `\]`) ||
		strings.Contains(pat, `\b`) ||
		strings.Contains(pat, `(?`) ||
		strings.HasPrefix(pat, "-") ||
		strings.HasPrefix(pat, "@") ||
		strings.HasPrefix(pat, `\-`)
}

// normalizeCustomRegexSpan 清理自定义正则命中的外层成对括号（[Grp]/【Grp】）或前导定界符（-Grp/@Grp），
// 返回紧贴实际制作组名称的字节区间，确保双轨压制者@官组还原精确。
func normalizeCustomRegexSpan(title string, start, end int) (int, int, string) {
	if start < 0 || end > len(title) || start >= end {
		return start, end, ""
	}
	s, e := start, end
	// 剥离外层成对 [ ... ] 或 【 ... 】
	if e-s >= 2 && title[s] == '[' && title[e-1] == ']' {
		s++
		e--
	} else if strings.HasPrefix(title[s:e], "【") && strings.HasSuffix(title[s:e], "】") && e-s > len("【】") {
		s += len("【")
		e -= len("】")
	}
	// 剥离前导分隔符 - / @
	for s < e && (title[s] == '-' || title[s] == '@' || title[s] == ' ') {
		s++
	}
	for e > s && title[e-1] == ' ' {
		e--
	}
	return s, e, title[s:e]
}

func runeIndexToByteOffset(s string, runeIdx int) int {
	if runeIdx <= 0 {
		return 0
	}
	i := 0
	for off := range s {
		if i == runeIdx {
			return off
		}
		i++
	}
	return len(s)
}

func isGroupLeftDelim(s string, pos int) bool {
	if pos <= 0 {
		return false
	}
	prev := s[pos-1]
	if prev == '-' || prev == '@' || prev == '[' || prev == '&' {
		return true
	}
	// 处理多字节左定界符 ￡ / 【
	if pos >= 2 && strings.HasSuffix(s[:pos], "￡") {
		return true
	}
	if pos >= 3 && strings.HasSuffix(s[:pos], "【") {
		return true
	}
	return false
}

func isGroupRightDelim(s string, pos int) bool {
	if pos >= len(s) {
		return true
	}
	ch := s[pos]
	if ch == '@' || ch == '.' || ch == ' ' || ch == '\t' || ch == ']' || ch == '[' || ch == '&' || ch == ')' {
		return true
	}
	if strings.HasPrefix(s[pos:], "】") || strings.HasPrefix(s[pos:], "）") {
		return true
	}
	if ch == '-' && reVersionAfterGroup.MatchString(s[pos:]) {
		return true
	}
	return false
}

// Match 在标题中精确匹配官组并完成 压制者@官组 与 A&B 联合组双轨还原。
func (m *releaseGroupMatcher) Match(title string) ReleaseGroupResult {
	if title == "" {
		return ReleaseGroupResult{}
	}
	// 零分配栈缓冲收集所有合法定界命中，95%+ 种子仅 0~1 个命中，直接免排序/免堆分配！
	type spanHit struct {
		start int
		end   int
		text  string
	}
	var validBuf [8]spanHit
	valid := validBuf[:0]
	// 内联 AC 遍历避免闭包捕获 validBuf 导致栈逃逸堆分配
	if ac := m.ac; ac != nil && len(ac.trans) > 1 {
		trans := ac.trans
		outputs := ac.outputs
		cur := int32(0)
		for i := 0; i < len(title); i++ {
			cur = trans[cur][title[i]]
			if outs := outputs[cur]; len(outs) > 0 {
				end := i + 1
				for _, out := range outs {
					start := end - out.length
					if isGroupLeftDelim(title, start) && isGroupRightDelim(title, end) {
						valid = append(valid, spanHit{
							start: start,
							end:   end,
							text:  title[start:end],
						})
					}
				}
			}
		}
	}
	for _, cre := range m.customRegex {
		if cre.re != nil {
			for _, loc := range cre.re.FindAllStringIndex(title, -1) {
				if !cre.hasOwnBounds && !(isGroupLeftDelim(title, loc[0]) && isGroupRightDelim(title, loc[1])) {
					continue
				}
				ns, ne, txt := normalizeCustomRegexSpan(title, loc[0], loc[1])
				if txt == "" {
					continue
				}
				// 显式正则若匹配到词中（右侧紧跟普通字母/数字且非整个词边界），跳过防误伤片名词根
				if cre.hasOwnBounds && !isGroupRightDelim(title, loc[1]) && loc[1] < len(title) && isASCIIAlphaNum(title[loc[1]]) {
					continue
				}
				valid = append(valid, spanHit{
					start: ns,
					end:   ne,
					text:  txt,
				})
			}
			continue
		}
		if cre.re2 != nil {
			for match, err := cre.re2.FindStringMatch(title); err == nil && match != nil; match, err = cre.re2.FindNextMatch(match) {
				if match.Length == 0 {
					continue
				}
				bStart := runeIndexToByteOffset(title, match.Index)
				bEnd := runeIndexToByteOffset(title, match.Index+match.Length)
				if bEnd > len(title) || !utf8.ValidString(title[bStart:bEnd]) {
					continue
				}
				ns, ne, txt := normalizeCustomRegexSpan(title, bStart, bEnd)
				if txt == "" {
					continue
				}
				if !isGroupRightDelim(title, bEnd) && bEnd < len(title) && isASCIIAlphaNum(title[bEnd]) {
					continue
				}
				valid = append(valid, spanHit{
					start: ns,
					end:   ne,
					text:  txt,
				})
			}
		}
	}
	if len(valid) == 0 {
		return ReleaseGroupResult{}
	}

	var team string
	if len(valid) == 1 {
		team = valid[0].text
	} else {
		// 原地插入排序（len(valid) 通常 2~4），严禁 sort.Slice 闭包捕获 valid 导致 validBuf 栈逃逸堆分配！
		for i := 1; i < len(valid); i++ {
			cur := valid[i]
			curLen := cur.end - cur.start
			j := i - 1
			for j >= 0 {
				prev := valid[j]
				prevLen := prev.end - prev.start
				if prev.start < cur.start || (prev.start == cur.start && prevLen >= curLen) {
					break
				}
				valid[j+1] = valid[j]
				j--
			}
			valid[j+1] = cur
		}

		var filteredBuf [8]spanHit
		filtered := filteredBuf[:0]
		for _, h := range valid {
			overlapped := false
			for _, prev := range filtered {
				if h.start < prev.end && h.end > prev.start {
					overlapped = true
					break
				}
			}
			if !overlapped {
				filtered = append(filtered, h)
			}
		}

		if len(filtered) == 1 {
			team = filtered[0].text
		} else {
			// 仅在紧邻 `&`、`@` 或合法 `@Mid@` 多段链桥接时拼接联合/子组；若两个命中相隔较远（如片名 `Bruce-Lee` 与末尾 `-WiKi`），
			// 严禁误拼为 `Lee@WiKi`！此时保留最靠后的有效组（如 `-WiKi`）所在紧邻簇。
			type groupCluster struct {
				hits []spanHit
			}
			var clusters []groupCluster
			for _, h := range filtered {
				if len(clusters) > 0 {
					lastC := &clusters[len(clusters)-1]
					prev := lastC.hits[len(lastC.hits)-1]
					rawBetween := title[prev.end:h.start]
					between := strings.TrimSpace(rawBetween)
					if between == "&" || between == "@" || isValidAtBridge(rawBetween) {
						lastC.hits = append(lastC.hits, h)
						continue
					}
				}
				clusters = append(clusters, groupCluster{hits: []spanHit{h}})
			}
			chosen := clusters[len(clusters)-1].hits
			// 若以 `[组名]` 开头且末尾没有紧贴尾部 `-Group` 簇（例如 `[LoliHouse] ...` 中间片名偶含短词，
			// 或后置方括号仅命中被配置入自定义制作组的孤立流媒体平台标记如 `[B-Intl ...]`），优先取首簇
			if len(clusters) > 1 && (strings.HasPrefix(strings.TrimSpace(title), "[") || strings.HasPrefix(strings.TrimSpace(title), "【")) {
				firstEnd := clusters[0].hits[len(clusters[0].hits)-1].end
				lastHits := clusters[len(clusters)-1].hits
				lastStart := lastHits[0].start
				if firstEnd <= 40 && (lastStart < len(title)-24 || (len(lastHits) == 1 && isStandalonePlatformHit(title, lastHits[0].start, lastHits[0].end, lastHits[0].text))) {
					chosen = clusters[0].hits
				}
			}

			if len(chosen) == 1 {
				team = chosen[0].text
			} else {
				seen := make(map[string]struct{}, len(chosen))
				var teamBuf strings.Builder
				prevEnd := -1
				for _, h := range chosen {
					key := strings.ToLower(h.text)
					if _, dup := seen[key]; dup {
						continue
					}
					if teamBuf.Len() > 0 {
						rawBetween := title[prevEnd:h.start]
						between := strings.TrimSpace(rawBetween)
						if between == "&" || between == "@" {
							teamBuf.WriteString(between)
						} else if isValidAtBridge(rawBetween) {
							teamBuf.WriteString(rawBetween)
						} else {
							teamBuf.WriteByte('@')
						}
					}
					teamBuf.WriteString(h.text)
					prevEnd = h.end
					seen[key] = struct{}{}
				}
				team = teamBuf.String()
			}
		}
	}
	source := team

	// 优先检查联合组 A&B（仅当标题中确实含 `&` 时扫描，免无效调用）
	if strings.IndexByte(title, '&') >= 0 {
		if joint := extractOriginalJointGroup(title, team); joint != "" {
			team = joint
			source = joint
		}
	}
	// 检查 压制者@官组 及多段 A@B@C 链双轨还原（仅当标题中确实含 `@` 时扫描）
	if strings.IndexByte(title, '@') >= 0 {
		if atGrp := m.extractOriginalAtGroup(title, team); atGrp != "" {
			source = atGrp
		}
	}
	// 检查尾部 `-KnownGroupA-KnownGroupB` 双已知复合组（不含 @/& 避免干涉）
	if strings.IndexByte(title, '-') >= 0 && !strings.ContainsAny(source, "@&") {
		if composite := m.extractTailHyphenGroup(title); composite != "" {
			team = composite
			source = composite
		}
	}
	return ReleaseGroupResult{
		Team:   team,
		Source: source,
	}
}

func isGroupTechOrSeasonToken(tok string) bool {
	cleaned := strings.TrimSpace(tok)
	n := len(cleaned)
	if n == 0 {
		return true
	}
	if reAtEncoderTech.MatchString(cleaned) {
		return true
	}
	c0 := cleaned[0]
	if (c0 == 's' || c0 == 'S' || c0 == 'e' || c0 == 'E') && reGroupSeasonEpToken.MatchString(cleaned) {
		return true
	}
	if n >= 5 && cleaned[n-2] == '.' && (cleaned[n-1] == '0' || cleaned[n-1] == '1') && reGroupAudioChanToken.MatchString(cleaned) {
		return true
	}
	return false
}

func isValidAtEncoder(encoder string, prefixCtx string) bool {
	cleaned := strings.TrimSpace(encoder)
	if cleaned == "" || reAtInvalidChar.MatchString(cleaned) {
		return false
	}
	if isGroupTechOrSeasonToken(cleaned) {
		return false
	}
	if prefixCtx != "" && reAtCompoundTechPrefix.MatchString(prefixCtx) {
		return false
	}
	return true
}

func (m *releaseGroupMatcher) isKnownGroupLiteral(tok string) bool {
	if m == nil || tok == "" {
		return false
	}
	_, ok := m.knownSet[strings.ToLower(strings.TrimSpace(tok))]
	return ok
}

func (m *releaseGroupMatcher) isKnownHyphenGroupOrPlatform(tok string) bool {
	cleaned := strings.TrimSpace(tok)
	if cleaned == "" || strings.IndexByte(cleaned, '-') < 0 {
		return false
	}
	low := strings.ToLower(cleaned)
	inKnown := false
	if m != nil {
		_, inKnown = m.knownSet[low]
	}
	if !inKnown {
		_, inKnown = streamingPlatformMap[low]
	}
	if !inKnown {
		return false
	}
	return !isGroupTechOrSeasonToken(cleaned)
}

// isStandalonePlatformHit 判断单个命中是否为孤立流媒体平台标记（前后不紧邻 `@`/`&` 复合链），
// 防止后置 `[B-Intl ...]` 在任意技术词长度下顶掉前缀 `[制作组]`。
func isStandalonePlatformHit(title string, start, end int, text string) bool {
	if _, isPlat := streamingPlatformMap[strings.ToLower(text)]; !isPlat {
		return false
	}
	if start > 0 && (title[start-1] == '@' || title[start-1] == '&') {
		return false
	}
	if end < len(title) && (title[end] == '@' || title[end] == '&') {
		return false
	}
	return true
}

func (m *releaseGroupMatcher) canMergeHyphenAtSegment(prevSeg, curSeg, combined, beforePrevCtx string) bool {
	if isGroupTechOrSeasonToken(combined) {
		return false
	}
	if m.isKnownHyphenGroupOrPlatform(combined) {
		return true
	}
	if m.isKnownGroupLiteral(prevSeg) && m.isKnownGroupLiteral(curSeg) &&
		!isGroupTechOrSeasonToken(prevSeg) && !isGroupTechOrSeasonToken(curSeg) &&
		(beforePrevCtx == "" || !reAtCompoundTechPrefix.MatchString(beforePrevCtx)) {
		return true
	}
	return false
}

func (m *releaseGroupMatcher) isValidAtChainSegment(seg, prefixCtx string) bool {
	cleaned := strings.TrimSpace(seg)
	if cleaned == "" || reAtInvalidChar.MatchString(cleaned) {
		return false
	}
	if m.isKnownGroupLiteral(cleaned) || m.isKnownHyphenGroupOrPlatform(cleaned) {
		return !isGroupTechOrSeasonToken(cleaned)
	}
	return isValidAtEncoder(cleaned, prefixCtx)
}

// isValidAtBridge 判断两个已知组命中之间的片段是否为合法的 `@Mid@`（或 `@Mid1@Mid2@`）多段链桥接。
func isValidAtBridge(rawBetween string) bool {
	if len(rawBetween) < 3 || rawBetween[0] != '@' || rawBetween[len(rawBetween)-1] != '@' {
		return false
	}
	inner := rawBetween[1 : len(rawBetween)-1]
	segs := strings.Split(inner, "@")
	if len(segs) == 0 || len(segs) > maxAtChainSegments-2 {
		return false
	}
	for _, seg := range segs {
		if seg == "" || strings.ContainsAny(seg, ".[]()【】（）") {
			return false
		}
		if !isValidAtEncoder(seg, "") {
			return false
		}
	}
	return true
}

func isAtChainRightBoundary(title string, pos int) bool {
	if pos >= len(title) {
		return true
	}
	return isGroupRightDelim(title, pos) || (title[pos] == '-' && reVersionAfterGroup.MatchString(title[pos:]))
}

func scanBasicAtTokenLeft(title string, end int) int {
	j := end
	for j > 0 {
		b := title[j-1]
		if b == '-' || b == '.' || b == ' ' || b == '\t' || b == '[' || b == '(' || b == '&' || b == '@' || b == '/' || b == '\\' {
			break
		}
		if j >= 2 && strings.HasSuffix(title[:j], "￡") {
			break
		}
		if j >= 3 && (strings.HasSuffix(title[:j], "【") || strings.HasSuffix(title[:j], "（")) {
			break
		}
		j--
	}
	return j
}

func scanBasicAtTokenRight(title string, start int) int {
	j := start
	for j < len(title) {
		b := title[j]
		if b == '@' || b == '.' || b == ' ' || b == '\t' || b == ']' || b == '[' || b == '&' || b == ')' || b == '/' || b == '\\' || b == '-' {
			break
		}
		if strings.HasPrefix(title[j:], "】") || strings.HasPrefix(title[j:], "）") {
			break
		}
		j++
	}
	return j
}

func (m *releaseGroupMatcher) scanAtSegmentLeft(title string, segEnd int) int {
	segStart := scanBasicAtTokenLeft(title, segEnd)
	if segStart >= segEnd {
		return segEnd
	}
	// 仅在构成已知含连字符组/平台名或双已知组时跨越组内 '-'，严禁误吞技术参数前缀
	for hops := 0; hops < 2 && segStart > 0 && title[segStart-1] == '-'; hops++ {
		prevEnd := segStart - 1
		prevStart := scanBasicAtTokenLeft(title, prevEnd)
		if prevStart >= prevEnd {
			break
		}
		combined := title[prevStart:segEnd]
		prevSeg := title[prevStart:prevEnd]
		curSeg := title[segStart:segEnd]
		if m.canMergeHyphenAtSegment(prevSeg, curSeg, combined, title[:prevStart]) {
			segStart = prevStart
		} else {
			break
		}
	}
	return segStart
}

func (m *releaseGroupMatcher) scanAtSegmentRight(title string, segStart int) int {
	segEnd := scanBasicAtTokenRight(title, segStart)
	if segEnd <= segStart {
		return segStart
	}
	for hops := 0; hops < 2 && segEnd < len(title) && title[segEnd] == '-'; hops++ {
		if reVersionAfterGroup.MatchString(title[segEnd:]) {
			break
		}
		nextStart := segEnd + 1
		nextEnd := scanBasicAtTokenRight(title, nextStart)
		if nextEnd <= nextStart {
			break
		}
		combined := title[segStart:nextEnd]
		curSeg := title[segStart:segEnd]
		nextSeg := title[nextStart:nextEnd]
		if m.canMergeHyphenAtSegment(curSeg, nextSeg, combined, "") {
			segEnd = nextEnd
		} else {
			break
		}
	}
	return segEnd
}

// expandAtChain 以已命中的已知组锚点 [anchorStart, anchorEnd) 为中心，双向展开整条连续 `@` 发布组链。
func (m *releaseGroupMatcher) expandAtChain(title string, anchorStart, anchorEnd int, hyphenSuffixes map[string]struct{}) (string, int) {
	anchor := title[anchorStart:anchorEnd]

	leftPos := anchorStart
	var leftSegs [maxAtChainSegments]string
	leftN := 0
	for leftPos > 0 && title[leftPos-1] == '@' && leftN+1 < maxAtChainSegments {
		segEnd := leftPos - 1
		segStart := m.scanAtSegmentLeft(title, segEnd)
		if segStart >= segEnd {
			break
		}
		seg := title[segStart:segEnd]
		prefixCtx := title[:segStart]
		if _, isHyphenTail := hyphenSuffixes[strings.ToLower(seg)]; isHyphenTail {
			// 避免将 A&B-C@Group 截断为 C@Group
			lastSpace := strings.LastIndexAny(prefixCtx, " [【(")
			head := prefixCtx[lastSpace+1:]
			if strings.Contains(head, "&") {
				break
			}
		}
		if !m.isValidAtChainSegment(seg, prefixCtx) {
			break
		}
		nextSeg := anchor
		if leftN > 0 {
			nextSeg = leftSegs[leftN-1]
		}
		if strings.EqualFold(seg, nextSeg) {
			break
		}
		leftSegs[leftN] = seg
		leftN++
		leftPos = segStart
	}

	rightPos := anchorEnd
	var rightSegs [maxAtChainSegments]string
	rightN := 0
	for rightPos < len(title) && title[rightPos] == '@' && leftN+1+rightN < maxAtChainSegments {
		segStart := rightPos + 1
		segEnd := m.scanAtSegmentRight(title, segStart)
		if segEnd <= segStart {
			break
		}
		if !isAtChainRightBoundary(title, segEnd) {
			break
		}
		seg := title[segStart:segEnd]
		if !m.isValidAtChainSegment(seg, "") {
			break
		}
		prevSeg := anchor
		if rightN > 0 {
			prevSeg = rightSegs[rightN-1]
		}
		if strings.EqualFold(seg, prevSeg) {
			break
		}
		rightSegs[rightN] = seg
		rightN++
		rightPos = segEnd
	}

	if leftN == 0 && rightN == 0 {
		return "", anchorEnd
	}

	var b strings.Builder
	for k := leftN - 1; k >= 0; k-- {
		b.WriteString(leftSegs[k])
		b.WriteByte('@')
	}
	b.WriteString(anchor)
	for k := 0; k < rightN; k++ {
		b.WriteByte('@')
		b.WriteString(rightSegs[k])
	}
	return b.String(), rightPos
}

// extractOriginalAtGroup 从标题提取包含已知官组的完整连续 `@` 链原始串（支持任意多段 A@B@C 及组内连字符如 B-Global@Group）。
func (m *releaseGroupMatcher) extractOriginalAtGroup(title, resourceTeam string) string {
	if title == "" || resourceTeam == "" || strings.IndexByte(title, '@') < 0 {
		return ""
	}
	rawMembers := strings.FieldsFunc(resourceTeam, func(r rune) bool { return r == '@' || r == '&' })
	if len(rawMembers) == 0 {
		return ""
	}
	sort.Slice(rawMembers, func(i, j int) bool { return len(rawMembers[i]) > len(rawMembers[j]) })
	hyphenSuffixes := make(map[string]struct{})
	for _, mb := range rawMembers {
		if idx := strings.LastIndex(mb, "-"); idx >= 0 {
			hyphenSuffixes[strings.ToLower(mb[idx+1:])] = struct{}{}
		}
	}

	best := ""
	bestEnd := -1
	consider := func(chain string, endPos int) {
		if chain == "" {
			return
		}
		if endPos > bestEnd || (endPos == bestEnd && len(chain) > len(best)) {
			best = chain
			bestEnd = endPos
		}
	}

	for i := 0; i < len(title); i++ {
		if title[i] != '@' {
			continue
		}
		// 1. 优先检查 '@' 右侧是否命中已知组成员
		rest := title[i+1:]
		matchedRight := false
		for _, mb := range rawMembers {
			if len(rest) >= len(mb) && strings.EqualFold(rest[:len(mb)], mb) {
				afterPos := i + 1 + len(mb)
				if isAtChainRightBoundary(title, afterPos) {
					chain, endPos := m.expandAtChain(title, i+1, afterPos, hyphenSuffixes)
					consider(chain, endPos)
					matchedRight = true
					break
				}
			}
		}
		if matchedRight {
			continue
		}
		// 2. 兼容已知组位于 '@' 链首的情况（如 KnownGroup@SubB@SubC）
		for _, mb := range rawMembers {
			if i >= len(mb) && strings.EqualFold(title[i-len(mb):i], mb) {
				startPos := i - len(mb)
				if isGroupLeftDelim(title, startPos) {
					chain, endPos := m.expandAtChain(title, startPos, i, hyphenSuffixes)
					consider(chain, endPos)
					break
				}
			}
		}
	}
	return best
}

// restoreLeadingHyphenAtPrefix 供尾部兜底正则使用：当兜底提取的 `@` 链左侧紧邻 `-` 且可构成已知含连字符组/平台名（如 B-Global@UnknownGroup）时补回前缀。
func (m *releaseGroupMatcher) restoreLeadingHyphenAtPrefix(text string, candStart int, cand string) string {
	atIdx := strings.IndexByte(cand, '@')
	if atIdx <= 0 || candStart <= 0 || text[candStart-1] != '-' {
		return cand
	}
	firstSegEnd := candStart + atIdx
	expandedStart := m.scanAtSegmentLeft(text, firstSegEnd)
	if expandedStart < candStart {
		return text[expandedStart:candStart] + cand
	}
	return cand
}

// resolveTailHyphenCandidate 供无 `@` 尾部兜底正则使用：
// 当 `reTailGroup` 命中已知含连字符平台/发布组名的后半段（如 `B-Global` 中的 `Global`、`B-Intl` 中的 `Intl`、
// `AT-X` 中的 `X`、`U-NEXT` 中的 `NEXT`）时：
// 1. 若完整词左侧紧邻 `-`（处于 0day 尾部 `-Group` 槽位，如 `WEB-DL-B-Global` / `AAC-B-Intl`），完整还原为 `B-Global` / `B-Intl`；
// 2. 若完整词左侧非 `-`（如 `.B-Global` / ` B-Global`），说明 `-` 为词内连字符而非发布组分隔符：
//    仅当完整词属于已知发布组时完整还原，孤立流媒体平台则直接抑制，避免将 `Global`/`Intl` 误判为 `team`。
func (m *releaseGroupMatcher) resolveTailHyphenCandidate(text string, candStart, candEnd int, cand string) (string, bool) {
	if candStart <= 0 || candEnd > len(text) || text[candStart-1] != '-' {
		return cand, true
	}
	expandedStart := m.scanAtSegmentLeft(text, candEnd)
	if expandedStart >= candStart {
		return cand, true
	}
	full := text[expandedStart:candEnd]
	if isGroupTechOrSeasonToken(full) {
		return "", false
	}
	if expandedStart > 0 && text[expandedStart-1] == '-' {
		return full, true
	}
	if m.isKnownGroupLiteral(full) {
		return full, true
	}
	return "", false
}

// extractTailHyphenGroup 识别位于标题尾部组位的 `-GroupA-GroupB` 双已知复合组。
// 严格要求 GroupA 与 GroupB 均为已知非技术发布组（排除任意未知后缀词如 -Chinese/-Final/-Bonus/-Dual 及技术/版本/分卷后缀）。
func (m *releaseGroupMatcher) extractTailHyphenGroup(title string) string {
	s := strings.TrimSpace(title)
	if s == "" || strings.IndexByte(s, '-') < 0 {
		return ""
	}
	for len(s) > 0 {
		last := s[len(s)-1]
		if last == ']' || last == ')' {
			s = strings.TrimSpace(s[:len(s)-1])
			continue
		}
		if strings.HasSuffix(s, "】") {
			s = strings.TrimSpace(s[:len(s)-len("】")])
			continue
		}
		if strings.HasSuffix(s, "）") {
			s = strings.TrimSpace(s[:len(s)-len("）")])
			continue
		}
		break
	}
	// 轻量剥离尾部扩展名（仅当末 6 字节内存在 '.' 时才查表，避免热路径调用 filepath.Ext）
	if dotIdx := strings.LastIndexByte(s, '.'); dotIdx > 0 && len(s)-dotIdx <= 5 {
		if knownSafeMediaExts[strings.ToLower(s[dotIdx:])] {
			s = s[:dotIdx]
		}
	}
	if dashIdx := strings.LastIndexByte(s, '-'); dashIdx > 0 && dashIdx+1 < len(s) {
		switch s[dashIdx+1] {
		case 'v', 'V', 'f', 'F', 'p', 'P', 'c', 'C', 'd', 'D':
			if reVersionAfterGroup.MatchString(s[dashIdx:]) {
				s = s[:dashIdx]
			}
		}
	}

	lastDash := strings.LastIndexByte(s, '-')
	if lastDash <= 0 || lastDash+1 >= len(s) {
		return ""
	}
	groupB := s[lastDash+1:]
	// 纯字节快筛：含 @/&/./空白/括号 的直接短路，无需查表或跑正则
	for i := 0; i < len(groupB); i++ {
		switch groupB[i] {
		case '@', '&', '.', ' ', '\t', '[', ']', '(', ')', '/', '\\':
			return ""
		}
	}
	// 严格要求 GroupB 必须是已知非技术发布组（防止误吞 -Chinese/-Final/-Bonus/-Dual 等普通后缀词）
	if !m.isKnownGroupLiteral(groupB) || isGroupTechOrSeasonToken(groupB) || reVersionAfterGroup.MatchString("-"+groupB) {
		return ""
	}

	// O(1) 哈希表检查 GroupA 是否为已知非技术发布组
	prefix := s[:lastDash]
	groupA := ""
	searchPos := len(prefix)
	for segs := 1; segs <= 2; segs++ {
		prevDash := strings.LastIndexByte(prefix[:searchPos], '-')
		if prevDash <= 0 {
			break
		}
		// 排除 " - " 归档字段分隔符（前一个 '-' 紧贴空白）
		if prefix[prevDash-1] == ' ' || prefix[prevDash-1] == '\t' {
			searchPos = prevDash
			continue
		}
		candA := prefix[prevDash+1:]
		if m.isKnownGroupLiteral(candA) && !isGroupTechOrSeasonToken(candA) {
			if !reAtCompoundTechPrefix.MatchString(prefix[:prevDash+1]) {
				groupA = candA
				break
			}
		}
		searchPos = prevDash
	}
	if groupA == "" || strings.EqualFold(groupA, groupB) {
		return ""
	}
	return groupA + "-" + groupB
}

// extractOriginalJointGroup 验证标题中的联合组标签（如 [银色子弹字幕组&VCB-Studio] / [LoliHouse&VCB-Studio]），保留完整 & 原始名。
func extractOriginalJointGroup(title, resourceTeam string) string {
	if title == "" || resourceTeam == "" || !strings.Contains(title, "&") {
		return ""
	}
	knownMembers := make(map[string]struct{})
	for _, g := range strings.FieldsFunc(resourceTeam, func(r rune) bool { return r == '@' || r == '&' }) {
		g = strings.TrimSpace(g)
		if g != "" {
			knownMembers[strings.ToLower(g)] = struct{}{}
		}
	}
	// 查找包含 & 且被方括号包围或位于尾部 `-` 后的联合标签
	for i := 0; i < len(title); i++ {
		if title[i] == '[' || strings.HasPrefix(title[i:], "【") {
			openLen := 1
			closeSym := "]"
			if strings.HasPrefix(title[i:], "【") {
				openLen = len("【")
				closeSym = "】"
			}
			end := strings.Index(title[i+openLen:], closeSym)
			if end <= 0 {
				continue
			}
			inner := strings.TrimSpace(title[i+openLen : i+openLen+end])
			if !strings.Contains(inner, "&") {
				continue
			}
			parts := strings.Split(inner, "&")
			hasKnown := false
			for _, p := range parts {
				if _, ok := knownMembers[strings.ToLower(strings.TrimSpace(p))]; ok {
					hasKnown = true
					break
				}
			}
			if hasKnown && len(parts) <= 4 {
				return inner
			}
		}
	}
	return ""
}
