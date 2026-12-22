package filter

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const bytesPerGiB = 1024.0 * 1024.0 * 1024.0

// Engine 是 MoviePilot-Neo-Go 单一现代三层过滤洗版引擎（L1 硬门槛 + L2 品质分档 + L3 特征权重打分），
// 完整实现 L0 domain.TorrentFilter 接口，并支持与 CustomFilterRules 原子规则库实时热联动。
type Engine struct {
	mu              sync.Mutex
	profiles        map[string]domain.StructuredFilterProfile
	profileOrder    []string
	customRules     map[string]domain.CustomFilterRule
	sceneRuleGroups map[string][]string // search | subscribe | best_version
	snap            atomic.Pointer[engineSnapshot]
}

// NewEngine 创建三层过滤洗版引擎，并加载初始规则组集合。
func NewEngine(profiles []domain.StructuredFilterProfile) *Engine {
	e := &Engine{
		profiles:        make(map[string]domain.StructuredFilterProfile, len(profiles)),
		customRules:     make(map[string]domain.CustomFilterRule),
		sceneRuleGroups: make(map[string][]string),
	}
	e.SetProfiles(profiles)
	return e
}

// SetSceneRuleGroups 原子更新某个业务场景（search / subscribe / best_version）的全局有序规则组列表。
func (e *Engine) SetSceneRuleGroups(scene string, names []string) {
	key := strings.ToLower(strings.TrimSpace(scene))
	if key == "" {
		return
	}
	cleaned := make([]string, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		cleaned = append(cleaned, n)
	}
	e.mu.Lock()
	if e.sceneRuleGroups == nil {
		e.sceneRuleGroups = make(map[string][]string)
	}
	e.sceneRuleGroups[key] = cleaned
	e.rebuildSnapshotLocked()
	e.mu.Unlock()
}

// SetCustomRules 原子替换全量自定义规则库（支持热更新免重启，供 L1/L2/L3 规则组联动引用）。
func (e *Engine) SetCustomRules(rules []domain.CustomFilterRule) {
	m := make(map[string]domain.CustomFilterRule, len(rules))
	for _, r := range rules {
		if id := strings.TrimSpace(r.ID); id != "" {
			r.ID = id
			m[id] = r
		}
	}
	e.mu.Lock()
	e.customRules = m
	e.rebuildSnapshotLocked()
	e.mu.Unlock()
}

// ListCustomRules 返回所有已注册的自定义原子规则。
func (e *Engine) ListCustomRules() []domain.CustomFilterRule {
	snap := e.loadSnapshot()
	out := make([]domain.CustomFilterRule, 0, len(snap.rawCustomRules))
	for _, r := range snap.rawCustomRules {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// SetProfiles 原子替换全量结构化规则组（保留用户排列顺序，遇到历史脏库重名时保留首条而不静默覆盖，支持热更新免重启）。
func (e *Engine) SetProfiles(profiles []domain.StructuredFilterProfile) {
	m := make(map[string]domain.StructuredFilterProfile, len(profiles))
	seenLower := make(map[string]struct{}, len(profiles))
	order := make([]string, 0, len(profiles))
	for _, p := range profiles {
		if name := strings.TrimSpace(p.Name); name != "" {
			low := strings.ToLower(name)
			if _, dup := seenLower[low]; dup {
				continue
			}
			seenLower[low] = struct{}{}
			order = append(order, name)
			p.Name = name
			m[name] = cloneProfile(p)
		}
	}
	e.mu.Lock()
	e.profiles = m
	e.profileOrder = order
	e.rebuildSnapshotLocked()
	e.mu.Unlock()
}

// UpsertProfile 新增或更新单条三层规则组。
func (e *Engine) UpsertProfile(p domain.StructuredFilterProfile) {
	name := strings.TrimSpace(p.Name)
	if name == "" {
		return
	}
	p.Name = name
	cp := cloneProfile(p)
	e.mu.Lock()
	if _, exists := e.profiles[name]; !exists {
		e.profileOrder = append(e.profileOrder, name)
	}
	e.profiles[name] = cp
	e.rebuildSnapshotLocked()
	e.mu.Unlock()
}

// GetProfile 按名称查询规则组。
func (e *Engine) GetProfile(name string) (domain.StructuredFilterProfile, bool) {
	snap := e.loadSnapshot()
	p, ok := snap.rawProfiles[name]
	return p, ok
}

// ListProfiles 返回所有已注册的规则组。
func (e *Engine) ListProfiles() []domain.StructuredFilterProfile {
	snap := e.loadSnapshot()
	out := make([]domain.StructuredFilterProfile, 0, len(snap.rawProfiles))
	for _, p := range snap.rawProfiles {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// DefaultStructuredProfile 返回内置通用默认三层过滤规则组，确保零配置或未指定 rule_group 时
// 仍能对每条真实搜索种子产出完整的 L1/L2/L3 FilterDecision 与 FilterTrace 透明账单。
func DefaultStructuredProfile() domain.StructuredFilterProfile {
	return domain.StructuredFilterProfile{
		Name:        "default",
		Description: "内置通用三层过滤与洗版默认规则组",
		Enabled:     true,
		L1: domain.L1HardGates{
			BlockedSources: []string{"CAM", "TS"},
		},
		L2Tiers: []domain.L2QualityTier{
			{Name: "Tier 0: 4K REMUX", Resolutions: []string{"2160p"}, Sources: []string{"REMUX"}},
			{Name: "Tier 1: 4K BluRay/WEB", Resolutions: []string{"2160p"}, Sources: []string{"BluRay", "WEB-DL", "WebRip"}},
			{Name: "Tier 2: 1080p BluRay/REMUX", Resolutions: []string{"1080p"}, Sources: []string{"REMUX", "BluRay", "BDRIP"}},
			{Name: "Tier 3: 1080p WEB-DL", Resolutions: []string{"1080p"}, Sources: []string{"WEB-DL", "WebRip", "HDTV"}},
			{Name: "Tier 4: 通用标准档"},
		},
		L3Weights: []domain.L3WeightRule{
			{ID: "dvp8", Label: "杜比视界 P8", Feature: "dvp8", Weight: 20},
			{ID: "hdr10p", Label: "HDR10+", Feature: "hdr10p", Weight: 15},
			{ID: "hdr", Label: "HDR 高动态范围", Feature: "hdr", Weight: 10},
			{ID: "effect_sub", Label: "特效字幕", Feature: "effect_sub", Weight: 15},
			{ID: "chinese_sub", Label: "中文字幕", Feature: "chinese_sub", Weight: 10},
			{ID: "mandarin", Label: "国语音轨", Feature: "mandarin", Weight: 8},
			{ID: "cantonese", Label: "粤语音轨", Feature: "cantonese", Weight: 6},
			{ID: "atmos", Label: "杜比全景声", Feature: "atmos", Weight: 8},
			{ID: "official", Label: "官方压制组", Feature: "official", Weight: 12},
			{ID: "freeleech", Label: "免费促销", Feature: "freeleech", Weight: 10},
			{ID: "seeders_10", Label: "高活跃做种(>=10)", Feature: "seeders>=10", Weight: 6},
			{ID: "groups", Label: "知名制作组", Regex: `(?i)(?:WiKi|FRDS|ADWeb|UBWEB|HDSWEB|CHDWEB|LoliHouse|VCB-Studio|Nekomoe|ANi|SubsPlease)`, Weight: 12},
		},
		UpgradeMinDelta: 15,
	}
}

func isSpecializedProfileName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "动画", "动漫", "动画电影", "华语电影", "外语电影", "现场", "日番", "国漫", "欧美漫",
		"国产剧", "国产剧与综艺", "欧美剧", "日韩剧", "外语剧集", "电影", "电视剧", "剧集", "综艺", "纪录片", "记录片",
		"anime", "movie", "tv", "variety", "documentary":
		return true
	default:
		return false
	}
}

func isPreFilterProfile(p domain.StructuredFilterProfile) bool {
	if p.IsPreFilter {
		return true
	}
	if strings.TrimSpace(p.Category) != "" {
		return false
	}
	switch strings.TrimSpace(p.Name) {
	case "全局前置", "前置过滤", "剧集前置":
		return true
	default:
		return false
	}
}

func normalizeProfileMediaType(raw string) domain.MediaType {
	t := strings.TrimSpace(raw)
	if t == "" {
		return ""
	}
	return domain.NormalizeMediaType(t)
}

func matchProfileMediaType(p domain.StructuredFilterProfile, target domain.MediaType) bool {
	pType := normalizeProfileMediaType(p.MediaType)
	if pType == "" {
		return true
	}
	if target == "" {
		return false
	}
	return pType == domain.NormalizeMediaType(string(target))
}

func matchProfileCategory(p domain.StructuredFilterProfile, targetCategory string) bool {
	target := strings.TrimSpace(targetCategory)
	if target == "" {
		return false
	}
	for _, cat := range domain.SplitProfileCategories(p.Category) {
		if strings.EqualFold(cat, target) {
			return true
		}
	}
	return false
}

// Evaluate 实现 domain.TorrentFilter 接口：按指定规则组名评估单个候选种子（自动携带当前自定义规则库与前置门禁）。
func (e *Engine) Evaluate(ctx context.Context, profileName string, parsed *domain.ParsedMedia, torrent *domain.TorrentInfo) (*domain.FilterDecision, error) {
	return e.EvaluateForMedia(ctx, profileName, domain.FilterMediaContext{}, parsed, torrent)
}

// ValidateStructuredFilterProfile 严格校验单条三层过滤规则组的名称与 L1/L2/L3 全部正则及表达式合法性。
func ValidateStructuredFilterProfile(p domain.StructuredFilterProfile) error {
	name := strings.TrimSpace(p.Name)
	if name == "" {
		return fmt.Errorf("过滤规则组名称不能为空")
	}
	if mt := strings.TrimSpace(p.MediaType); mt != "" {
		if domain.NormalizeMediaType(mt) == domain.MediaTypeUnknown {
			return fmt.Errorf("过滤规则组 %q 的 media_type %q 无效", name, p.MediaType)
		}
	}
	if p.L1.MinSeeders < 0 {
		return fmt.Errorf("过滤规则组 %q 的 L1 min_seeders 不能为负数", name)
	}
	if math.IsNaN(p.L1.MaxDownloadFactor) || math.IsInf(p.L1.MaxDownloadFactor, 0) || p.L1.MaxDownloadFactor < 0 {
		return fmt.Errorf("过滤规则组 %q 的 L1 max_download_factor 不能为负数或非法数值", name)
	}
	if math.IsNaN(p.L1.MinSizeGBPerEpisode) || math.IsInf(p.L1.MinSizeGBPerEpisode, 0) ||
		math.IsNaN(p.L1.MaxSizeGBPerEpisode) || math.IsInf(p.L1.MaxSizeGBPerEpisode, 0) ||
		p.L1.MinSizeGBPerEpisode < 0 || p.L1.MaxSizeGBPerEpisode < 0 {
		return fmt.Errorf("过滤规则组 %q 的 L1 单集体积门槛不能为负数或非法数值", name)
	}
	if p.L1.MinSizeGBPerEpisode > 0 && p.L1.MaxSizeGBPerEpisode > 0 && p.L1.MinSizeGBPerEpisode > p.L1.MaxSizeGBPerEpisode {
		return fmt.Errorf("过滤规则组 %q 的 L1 最小体积不能大于最大体积", name)
	}
	for idx, r := range p.L1.BlockedResolutions {
		if strings.TrimSpace(r) == "" {
			continue
		}
		if classifyResToken(r).kind == resCustom {
			return fmt.Errorf("过滤规则组 %q L1 blocked_resolutions[%d] %q 不在支持的分辨率枚举中", name, idx, r)
		}
	}
	for idx, s := range p.L1.BlockedSources {
		if strings.TrimSpace(s) == "" {
			continue
		}
		if classifySourceToken(s).kind == srcCustom {
			return fmt.Errorf("过滤规则组 %q L1 blocked_sources[%d] %q 不在支持的片源枚举中", name, idx, s)
		}
	}
	for idx, pat := range p.L1.IncludePatterns {
		trimmed := strings.TrimSpace(pat)
		if trimmed == "" {
			continue
		}
		if _, err := CompileSafeRegex(trimmed); err != nil {
			return fmt.Errorf("过滤规则组 %q L1 必含正则[%d] %q 无效: %w", name, idx, pat, err)
		}
	}
	for idx, pat := range p.L1.ExcludePatterns {
		trimmed := strings.TrimSpace(pat)
		if trimmed == "" {
			continue
		}
		if _, err := CompileSafeRegex(trimmed); err != nil {
			return fmt.Errorf("过滤规则组 %q L1 排除正则[%d] %q 无效: %w", name, idx, pat, err)
		}
	}
	for idx, tier := range p.L2Tiers {
		for rIdx, r := range tier.Resolutions {
			if strings.TrimSpace(r) == "" {
				continue
			}
			if classifyResToken(r).kind == resCustom {
				return fmt.Errorf("过滤规则组 %q L2 档位[%d] resolutions[%d] %q 不在支持的分辨率枚举中", name, idx, rIdx, r)
			}
		}
		for sIdx, s := range tier.Sources {
			if strings.TrimSpace(s) == "" {
				continue
			}
			if classifySourceToken(s).kind == srcCustom {
				return fmt.Errorf("过滤规则组 %q L2 档位[%d] sources[%d] %q 不在支持的片源枚举中", name, idx, sIdx, s)
			}
		}
		for cIdx, c := range tier.VideoCodecs {
			if strings.TrimSpace(c) == "" {
				continue
			}
			if classifyCodecToken(c).kind == codecCustom {
				return fmt.Errorf("过滤规则组 %q L2 档位[%d] video_codecs[%d] %q 不在支持的编码枚举中", name, idx, cIdx, c)
			}
		}
		for dIdx, d := range tier.Dynamic {
			if strings.TrimSpace(d) == "" {
				continue
			}
			if classifyDynamicToken(d) == dynUnknown {
				return fmt.Errorf("过滤规则组 %q L2 档位[%d] dynamic_ranges[%d] %q 不在支持的动态范围枚举中", name, idx, dIdx, d)
			}
		}
		if trimmed := strings.TrimSpace(tier.MatchRegex); trimmed != "" {
			if _, err := CompileSafeRegex(trimmed); err != nil {
				return fmt.Errorf("过滤规则组 %q L2 档位[%d] match_regex %q 无效: %w", name, idx, tier.MatchRegex, err)
			}
		}
	}
	for idx, w := range p.L3Weights {
		if trimmed := strings.TrimSpace(w.Regex); trimmed != "" {
			if _, err := CompileSafeRegex(trimmed); err != nil {
				return fmt.Errorf("过滤规则组 %q L3 权重[%d] regex %q 无效: %w", name, idx, w.Regex, err)
			}
		}
		feat := strings.TrimSpace(w.Feature)
		if feat != "" {
			lowFeat := strings.ToLower(feat)
			switch {
			case strings.HasPrefix(lowFeat, "rule:"):
				if strings.TrimSpace(feat[len("rule:"):]) == "" {
					return fmt.Errorf("过滤规则组 %q L3 权重[%d] feature %q 缺少自定义规则 ID", name, idx, w.Feature)
				}
			case strings.HasPrefix(lowFeat, "team:"):
				_, terms, _ := classifyL3Feature(feat)
				if len(terms) == 0 {
					return fmt.Errorf("过滤规则组 %q L3 权重[%d] feature %q 制作组列表不能为空", name, idx, w.Feature)
				}
			case strings.HasPrefix(lowFeat, "seeders>="):
				rawNum := strings.TrimSpace(lowFeat[len("seeders>="):])
				if n, err := strconv.Atoi(rawNum); err != nil || n < 0 {
					return fmt.Errorf("过滤规则组 %q L3 权重[%d] feature %q 做种数表达式无效", name, idx, w.Feature)
				}
			default:
				if kind, _, _ := classifyL3Feature(feat); kind == l3FeatUnknown {
					return fmt.Errorf("过滤规则组 %q L3 权重[%d] feature %q 不在支持的特征白名单中", name, idx, w.Feature)
				}
			}
		}
	}
	return nil
}

// ValidateStructuredFilterProfiles 批量校验结构化三层过滤规则组切片（含规范化名称唯一性校验）。
func ValidateStructuredFilterProfiles(profiles []domain.StructuredFilterProfile) error {
	seenNames := make(map[string]string, len(profiles))
	for i := range profiles {
		if err := ValidateStructuredFilterProfile(profiles[i]); err != nil {
			return fmt.Errorf("第 %d 条规则组校验失败: %w", i+1, err)
		}
		normName := strings.TrimSpace(profiles[i].Name)
		lowKey := strings.ToLower(normName)
		if prev, dup := seenNames[lowKey]; dup {
			return fmt.Errorf("第 %d 条规则组名称 %q 与已有规则组 %q 重复，请使用唯一名称", i+1, normName, prev)
		}
		seenNames[lowKey] = normName
	}
	return nil
}

// ValidateStructuredFilterProfilesWithCustomRules 校验结构化三层规则组及其引用的全部自定义规则 ID 存在性。
func ValidateStructuredFilterProfilesWithCustomRules(profiles []domain.StructuredFilterProfile, customRules []domain.CustomFilterRule) error {
	if err := ValidateStructuredFilterProfiles(profiles); err != nil {
		return err
	}
	validRuleIDs := make(map[string]struct{}, len(customRules))
	for _, r := range customRules {
		if id := strings.TrimSpace(r.ID); id != "" {
			validRuleIDs[id] = struct{}{}
		}
	}
	for i := range profiles {
		p := profiles[i]
		name := strings.TrimSpace(p.Name)
		for _, rid := range p.L1.IncludeRuleIDs {
			trimmed := strings.TrimSpace(rid)
			if trimmed == "" {
				continue
			}
			if _, ok := validRuleIDs[trimmed]; !ok {
				return fmt.Errorf("过滤规则组 %q 的 L1 include_rule_ids 引用了不存在的自定义规则 %q", name, trimmed)
			}
		}
		for _, rid := range p.L1.ExcludeRuleIDs {
			trimmed := strings.TrimSpace(rid)
			if trimmed == "" {
				continue
			}
			if _, ok := validRuleIDs[trimmed]; !ok {
				return fmt.Errorf("过滤规则组 %q 的 L1 exclude_rule_ids 引用了不存在的自定义规则 %q", name, trimmed)
			}
		}
		for tIdx, tier := range p.L2Tiers {
			for _, rid := range tier.CustomRuleIDs {
				trimmed := strings.TrimSpace(rid)
				if trimmed == "" {
					continue
				}
				if _, ok := validRuleIDs[trimmed]; !ok {
					return fmt.Errorf("过滤规则组 %q 的 L2 档位[%d] custom_rule_ids 引用了不存在的自定义规则 %q", name, tIdx+1, trimmed)
				}
			}
		}
		for wIdx, w := range p.L3Weights {
			rid := strings.TrimSpace(w.RuleID)
			if rid == "" {
				trimmedFeat := strings.TrimSpace(w.Feature)
				if len(trimmedFeat) >= 5 && strings.EqualFold(trimmedFeat[:5], "rule:") {
					rid = strings.TrimSpace(trimmedFeat[5:])
				}
			}
			if rid != "" {
				if _, ok := validRuleIDs[rid]; !ok {
					return fmt.Errorf("过滤规则组 %q 的 L3 权重[%d] 引用了不存在的自定义规则 %q", name, wIdx+1, rid)
				}
			}
		}
	}
	return nil
}

// isBuiltinDefaultProfileAlias 判断名称是否为内置默认规则组别名。
func isBuiltinDefaultProfileAlias(name string) bool {
	trimmed := strings.TrimSpace(name)
	return strings.EqualFold(trimmed, "default") ||
		trimmed == "默认" ||
		trimmed == "默认 4K 洗版" ||
		trimmed == "默认4K洗版"
}

// ValidateScenarioFilterRuleGroups 校验场景规则组配置（SearchFilterRuleGroups / SubscribeFilterRuleGroups / BestVersionFilterRuleGroups）
// 中的每项名称均非空且指向已存在的结构化过滤规则组（或内置默认规则组别名）。
func ValidateScenarioFilterRuleGroups(sceneKey string, names []string, profiles []domain.StructuredFilterProfile) error {
	if len(names) == 0 {
		return nil
	}
	validNames := make(map[string]struct{}, len(profiles))
	for _, p := range profiles {
		if n := strings.TrimSpace(p.Name); n != "" {
			validNames[n] = struct{}{}
		}
	}
	label := strings.TrimSpace(sceneKey)
	if label == "" {
		label = "场景规则组"
	}
	for i, raw := range names {
		n := strings.TrimSpace(raw)
		if n == "" {
			return fmt.Errorf("%s 第 %d 项规则组名称不能为空", label, i+1)
		}
		if _, ok := validNames[n]; ok || isBuiltinDefaultProfileAlias(n) {
			continue
		}
		return fmt.Errorf("%s 引用了不存在的过滤规则组 %q", label, n)
	}
	return nil
}

// ValidateCustomFilterRule 严格校验单条自定义原子规则的 ID、正则、体积范围与做种数门槛合法性。
func ValidateCustomFilterRule(r domain.CustomFilterRule) error {
	id := strings.TrimSpace(r.ID)
	if id == "" {
		return fmt.Errorf("自定义过滤规则缺少非空 id")
	}
	label := firstNonEmptyRuleLabel(r.Name, id)
	if inc := strings.TrimSpace(r.Include); inc != "" {
		if _, err := CompileSafeRegex(inc); err != nil {
			return fmt.Errorf("自定义过滤规则 %q include 正则 %q 无效: %w", label, r.Include, err)
		}
	}
	if exc := strings.TrimSpace(r.Exclude); exc != "" {
		if _, err := CompileSafeRegex(exc); err != nil {
			return fmt.Errorf("自定义过滤规则 %q exclude 正则 %q 无效: %w", label, r.Exclude, err)
		}
	}
	if _, _, _, err := ParseCustomSizeRangeGB(r.SizeRange); err != nil {
		return fmt.Errorf("自定义过滤规则 %q size_range 无效: %w", label, err)
	}
	if _, _, err := ParseCustomSeeders(r.Seeders); err != nil {
		return fmt.Errorf("自定义过滤规则 %q seeders 无效: %w", label, err)
	}
	return nil
}

// ValidateCustomFilterRules 批量校验自定义过滤规则切片（含 ID 非空与唯一性校验）。
func ValidateCustomFilterRules(rules []domain.CustomFilterRule) error {
	seenIDs := make(map[string]int, len(rules))
	for i := range rules {
		if err := ValidateCustomFilterRule(rules[i]); err != nil {
			return fmt.Errorf("第 %d 条自定义规则校验失败: %w", i+1, err)
		}
		id := strings.TrimSpace(rules[i].ID)
		if prevIdx, dup := seenIDs[id]; dup {
			return fmt.Errorf("第 %d 条自定义规则 id %q 与第 %d 条重复，请使用唯一 id", i+1, id, prevIdx+1)
		}
		seenIDs[id] = i
	}
	return nil
}

// ValidateRankedCandidates 校验规则 PK 候选列表的标题、体积、做种数与下载系数合法性。
func ValidateRankedCandidates(candidates []RankedCandidate) error {
	if len(candidates) == 0 {
		return fmt.Errorf("请至少提供一条待对比种子候选")
	}
	for i, c := range candidates {
		if c.Torrent == nil || strings.TrimSpace(c.Torrent.Title) == "" {
			return fmt.Errorf("第 %d 条候选标题不能为空", i+1)
		}
		if c.Torrent.Size < 0 {
			return fmt.Errorf("第 %d 条候选体积不能为负数 (%d)", i+1, c.Torrent.Size)
		}
		if c.Torrent.Seeders < 0 {
			return fmt.Errorf("第 %d 条候选做种数不能为负数 (%d)", i+1, c.Torrent.Seeders)
		}
		if math.IsNaN(c.Torrent.DownloadVolumeFactor) || math.IsInf(c.Torrent.DownloadVolumeFactor, 0) || c.Torrent.DownloadVolumeFactor < 0 {
			return fmt.Errorf("第 %d 条候选下载系数无效", i+1)
		}
	}
	return nil
}

// EvaluateForMedia 实现 domain.MediaAwareTorrentFilter：
// 自动串联适用前置门禁 L1（如「全局前置」）并按媒体类型/二级分类路由至对应大类规则组完成 L1-L3 评分。
// 热路径无锁读取预编译不可变快照，零 map/slice 深拷贝。
func (e *Engine) EvaluateForMedia(_ context.Context, profileName string, mediaCtx domain.FilterMediaContext, parsed *domain.ParsedMedia, torrent *domain.TorrentInfo) (*domain.FilterDecision, error) {
	snap := e.loadSnapshot()
	preFilters, primaries, err := snap.resolveProfilesForMedia(profileName, mediaCtx)
	if err != nil {
		return nil, err
	}
	dec, cfgErr := evaluateCompiledProfileChainWithErr(preFilters, primaries, parsed, torrent, snap.customRules)
	if cfgErr != nil {
		return &dec, cfgErr
	}
	return &dec, nil
}

// ResolveMediaScopeStats 解析指定规则组或媒体上下文实际生效的全部串联主规则组的组合总档位数、
// 最大正向 L3 权重总和与有效洗版门槛，与 EvaluateForMedia 的多规则组串联口径严格保持一致。
func (e *Engine) ResolveMediaScopeStats(profileName string, mediaCtx domain.FilterMediaContext) (tierCount int, maxPossibleL3 int, upgradeMinDelta int, ok bool) {
	snap := e.loadSnapshot()
	_, primaries, err := snap.resolveProfilesForMedia(profileName, mediaCtx)
	if err != nil || len(primaries) == 0 {
		return 0, 0, 0, false
	}
	const maxCombinedTiers = 10000
	combinedTierCount := 1
	totalMaxL3 := 0
	resolvedDelta := 0
	for _, p := range primaries {
		if p == nil {
			continue
		}
		tc := p.tierCount
		if len(p.l2Tiers) == 0 || tc < 1 {
			tc = 1
		}
		if combinedTierCount <= maxCombinedTiers/tc {
			combinedTierCount *= tc
		}
		for _, w := range p.l3Weights {
			if w.weight > 0 {
				totalMaxL3 += w.weight
			}
		}
		if resolvedDelta <= 0 && p.raw.UpgradeMinDelta > 0 {
			resolvedDelta = p.raw.UpgradeMinDelta
		}
	}
	return combinedTierCount, totalMaxL3, resolvedDelta, true
}

// EvaluatePK 先校验候选列表、inline 规则组正则/表达式及自定义规则引用合法性，通过后执行多候选 PK 对比评分。
func (e *Engine) EvaluatePK(profile domain.StructuredFilterProfile, candidates []RankedCandidate) ([]RankedCandidate, error) {
	if err := ValidateRankedCandidates(candidates); err != nil {
		return nil, err
	}
	if err := ValidateStructuredFilterProfile(profile); err != nil {
		return nil, err
	}
	snap := e.loadSnapshot()
	if err := validateCompiledCustomRuleRefs(compileProfileCached(profile), snap.customRules); err != nil {
		return nil, err
	}
	return e.SimulatePK(profile, candidates), nil
}

// EvaluatePK 先校验候选列表与 inline 规则组全部正则/表达式合法性，通过后对多候选执行三层评分与排序。
func EvaluatePK(profile domain.StructuredFilterProfile, candidates []RankedCandidate) ([]RankedCandidate, error) {
	if err := ValidateRankedCandidates(candidates); err != nil {
		return nil, err
	}
	if err := ValidateStructuredFilterProfile(profile); err != nil {
		return nil, err
	}
	if err := validateCompiledCustomRuleRefs(compileProfileCached(profile), nil); err != nil {
		return nil, err
	}
	return SimulatePK(profile, candidates), nil
}

// SimulatePK 使用引擎内置的最新自定义规则库与适用前置门禁执行多候选对比评分。
func (e *Engine) SimulatePK(profile domain.StructuredFilterProfile, candidates []RankedCandidate) []RankedCandidate {
	snap := e.loadSnapshot()
	var preFilters []*compiledProfile
	if !isPreFilterProfile(profile) && snap.hasAnyExplicitPre {
		targetType := normalizeProfileMediaType(profile.MediaType)
		for _, p := range snap.orderedEnabled {
			if p.name == profile.Name || !p.raw.IsPreFilter {
				continue
			}
			if targetType != "" && !matchCompiledMediaType(p.mediaType, targetType) {
				continue
			}
			if targetType == "" && p.mediaType != "" {
				continue
			}
			preFilters = append(preFilters, p)
		}
	}
	cp := compileProfileCached(profile)
	return simulateCompiledPK(preFilters, cp, candidates, snap.customRules)
}

// RankedCandidate 用于规则 PK 模拟器与搜索排序结果展示。
type RankedCandidate struct {
	Index    int                   `json:"index"`
	Torrent  *domain.TorrentInfo   `json:"torrent"`
	Parsed   *domain.ParsedMedia   `json:"parsed,omitempty"`
	Decision domain.FilterDecision `json:"decision"`
}

// SimulatePK 对多个候选种子执行同一规则组的三层评分，并按 EncodedPriority 降序排列返回透明账单。
func SimulatePK(profile domain.StructuredFilterProfile, candidates []RankedCandidate) []RankedCandidate {
	return SimulatePKWithRules(profile, candidates, nil)
}

// SimulatePKWithRules 携带自定义规则库对多个候选种子执行三层评分与排序。
func SimulatePKWithRules(profile domain.StructuredFilterProfile, candidates []RankedCandidate, customRules map[string]domain.CustomFilterRule) []RankedCandidate {
	return SimulatePKWithChainAndRules(nil, profile, candidates, customRules)
}

// SimulatePKWithChainAndRules 携带前置门禁组与自定义规则库对多个候选种子执行三层评分与排序。
func SimulatePKWithChainAndRules(preFilters []domain.StructuredFilterProfile, profile domain.StructuredFilterProfile, candidates []RankedCandidate, customRules map[string]domain.CustomFilterRule) []RankedCandidate {
	var cPres []*compiledProfile
	if len(preFilters) > 0 {
		cPres = make([]*compiledProfile, len(preFilters))
		for i := range preFilters {
			cPres[i] = compileProfileCached(preFilters[i])
		}
	}
	cp := compileProfileCached(profile)
	var cRules map[string]*compiledCustomRule
	if len(customRules) > 0 {
		cRules = make(map[string]*compiledCustomRule, len(customRules))
		for id, r := range customRules {
			cRules[id] = compileCustomRule(r)
		}
	}
	return simulateCompiledPK(cPres, cp, candidates, cRules)
}

func simulateCompiledPK(preFilters []*compiledProfile, cp *compiledProfile, candidates []RankedCandidate, customRules map[string]*compiledCustomRule) []RankedCandidate {
	out := make([]RankedCandidate, len(candidates))
	for i, c := range candidates {
		c.Index = i
		c.Decision = evaluateCompiledChain(preFilters, cp, c.Parsed, c.Torrent, customRules)
		out[i] = c
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Decision.Passed != out[j].Decision.Passed {
			return out[i].Decision.Passed
		}
		if out[i].Decision.EncodedPriority != out[j].Decision.EncodedPriority {
			return out[i].Decision.EncodedPriority > out[j].Decision.EncodedPriority
		}
		ti, tj := 0, 0
		if out[i].Torrent != nil {
			ti = out[i].Torrent.Seeders
		}
		if out[j].Torrent != nil {
			tj = out[j].Torrent.Seeders
		}
		return ti > tj
	})
	return out
}

// EvaluateProfile 对单条候选执行完整「L1 硬门槛 → L2 品质分档 → L3 特征权重打分」并生成 FilterTrace 透明账单。
func EvaluateProfile(profile domain.StructuredFilterProfile, parsed *domain.ParsedMedia, torrent *domain.TorrentInfo) domain.FilterDecision {
	return evaluateCompiledChain(nil, compileProfileCached(profile), parsed, torrent, nil)
}

// EvaluateProfileWithRules 携带自定义规则库对单条候选执行完整 L1-L3 评估与自定义规则联动。
func EvaluateProfileWithRules(profile domain.StructuredFilterProfile, parsed *domain.ParsedMedia, torrent *domain.TorrentInfo, customRules map[string]domain.CustomFilterRule) domain.FilterDecision {
	return EvaluateProfileChainWithRules(nil, profile, parsed, torrent, customRules)
}

// EvaluateProfileChainWithRules 先依次执行全部前置门禁组（preFilters）的 L1 硬门槛，全部放行后再用主规则组（profile）执行完整 L1-L3 评估。
func EvaluateProfileChainWithRules(preFilters []domain.StructuredFilterProfile, profile domain.StructuredFilterProfile, parsed *domain.ParsedMedia, torrent *domain.TorrentInfo, customRules map[string]domain.CustomFilterRule) domain.FilterDecision {
	var cPres []*compiledProfile
	if len(preFilters) > 0 {
		cPres = make([]*compiledProfile, len(preFilters))
		for i := range preFilters {
			cPres[i] = compileProfileCached(preFilters[i])
		}
	}
	cp := compileProfileCached(profile)
	var cRules map[string]*compiledCustomRule
	if len(customRules) > 0 {
		cRules = make(map[string]*compiledCustomRule, len(customRules))
		for id, r := range customRules {
			cRules[id] = compileCustomRule(r)
		}
	}
	return evaluateCompiledChain(cPres, cp, parsed, torrent, cRules)
}

// =========================================================================
// L1 / L2 / L3 特征匹配辅助正则与共享工具（严格零回溯且联动 NegatedFeatures）
// =========================================================================

var (
	reFilterHDR       = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(HDR10\+|HDR10P(?:lus)?|HDR10|HDR[\s._\-]*Vivid|HDR)(?:$|[^A-Za-z0-9])|菁彩HDR`)
	reFilterHDR10Plus = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(HDR10\+|HDR10P(?:lus)?)(?:$|[^A-Za-z0-9])`)
	reFilterHDRVivid  = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(HDR[\s._\-]*Vivid)(?:$|[^A-Za-z0-9])|菁彩HDR`)
	reFilterHLG       = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(HLG)(?:$|[^A-Za-z0-9])`)
	reFilterAtmos     = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])((?:Dolby[\s.+]+Atmos|Atmos)(?:$|[^A-Za-z0-9])|DDPA(?:$|[^A-Za-z]))|杜比全景[声聲]`)
	reFilterTrueHD    = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(TrueHD)(?:$|[^A-Za-z])`)
	reFilterDTSHD     = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(DTS-?HD(?:\s*MA)?|DTSHDMA|DTS[:\-]?X(?:MA)?)(?:$|[^A-Za-z])`)
	reFilterFLAC      = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(FLAC)(?:$|[^A-Za-z]|x[1-9](?:$|[^A-Za-z0-9]))`)
	reFilterCNSub     = regexp.MustCompile(`(?i)[中繁简](?:/|\s|\\|\|)?[繁简英粤]|[英繁简](?:/|\s|\\|\|)?[中繁简]|繁體|简体|簡體|中文|中字|简日|繁日|简繁|簡繁|繁体|双语字幕|雙語字幕|(?:简|簡|繁|中|汉|漢|官译|官譯).{0,4}(?:内封|內封|内嵌|內嵌|双语|雙語)|(?:内封|內封|内嵌|內嵌).{0,4}(?:官译|官譯|中|简|簡|繁|双语|雙語)|(?:^|[^a-z0-9])(?:chs|cht|jpsc|jptc|big5|zh[-._]?(?:cn|tw|hans|hant))(?:$|[^a-z0-9])`)
	reFilterMandarin  = regexp.MustCompile(`[国國][语語]配音|[国國]配|[国國][语語]`)
	reFilterCantonese = regexp.MustCompile(`粤语配音|粤语|粵語配音|粵語|粤配|粵配`)
	reFilter60FPS     = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])60fps(?:$|[^A-Za-z0-9])|(?:\D|^)60帧`)
	reFilterHQ        = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(?:HQ|EDR)(?:$|[^A-Za-z0-9])|高码|高碼|臻彩|帧享|幀享|超清高码`)
	reFilterHighAudio       = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(?:DDPA(?:\d*\.?\d*)?|DDP\d*\.?\d*|DD\+(?:\s*\d\.\d)?|EAC3|E-AC-3|TrueHD|DTS-?HD|DTS[:\-]?X|DTS|FLAC|LPCM)(?:$|[^A-Za-z0-9])`)
	reFilterCompleteStrong  = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])Complete(?:$|[^A-Za-z0-9])|全\d+集|全集|合集|完结|完結`)
	reFilterCompleteFinFull = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(?:FIN|FULL)(?:$|[^A-Za-z0-9])`)
	reFilterBareTS    = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(TS)(?:$|[^A-Za-z0-9])`)
	reFilterDIY       = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(DIY)(?:$|[^A-Za-z0-9])`)
	reFilterNonSubFX     = regexp.MustCompile(`(?:视觉|視覺|电脑|電腦|特技|顶级|頂級|影视|影視|动作|動作|光影|数字|數字|后期|後期)特效|特效(?:大片|镜头|鏡頭|制作|製作|团队|團隊|场景|場景|画面|畫面|师|師|奖|獎|爆棚|炸裂|拉满|震撼)`)
	reNegatedCNSubDirect = regexp.MustCompile(`(?i)(?:并非|並非|不是|不包含|不包括|不含|没有|沒有|未带|未帶|未含|未收录|未收錄|未附|未内封|未內封|未内嵌|未內嵌|未配|无需|無需|禁止|禁|无|無|非|缺|\bno\b|\bnot\b|\bnon[- ]?)[\s:：/._\-]{0,3}(?:(?:简繁|简体|簡體|繁体|繁體|双语|雙語|特效|中英)[\s/、]*){0,2}(?:中文字幕|简繁字幕|双语字幕|雙語字幕|中字|中文|简繁|简体|簡體|繁体|繁體|字幕|chs|cht|big5)`)
)

func hasOfficialLabel(labels []string) bool {
	for _, l := range labels {
		if strings.Contains(l, "官方") || strings.Contains(l, "官种") || strings.Contains(l, "官组") {
			return true
		}
	}
	return false
}

func hasNoRepostMarker(labels []string, combined string) bool {
	for _, l := range labels {
		if hasPositiveNoRepostInText(l) {
			return true
		}
	}
	return hasPositiveNoRepostInText(combined)
}

var noRepostTokens = []string{"禁转", "禁轉", "限转", "限轉"}
var noRepostNegPrefixes = []string{"并非", "並非", "不是", "没有", "沒有", "非", "不", "无", "無", "未"}

func hasPositiveNoRepostInText(s string) bool {
	if s == "" {
		return false
	}
	for _, tok := range noRepostTokens {
		off := 0
		for {
			idx := strings.Index(s[off:], tok)
			if idx < 0 {
				break
			}
			pos := off + idx
			if !isPrecededByNoRepostNegation(s[:pos]) {
				return true
			}
			off = pos + len(tok)
		}
	}
	return false
}

func isPrecededByNoRepostNegation(prefix string) bool {
	trimmed := strings.TrimRight(prefix, " \t/.-_:：")
	for _, neg := range noRepostNegPrefixes {
		if strings.HasSuffix(trimmed, neg) {
			return true
		}
	}
	return false
}

func hasTag(tags []string, target string) bool {
	for _, t := range tags {
		if t == target {
			return true
		}
	}
	return false
}

func firstNonEmptyRuleLabel(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func stripOptionalGBUnit(s string) string {
	t := strings.TrimSpace(s)
	if len(t) >= 2 && strings.EqualFold(t[len(t)-2:], "gb") {
		return strings.TrimSpace(t[:len(t)-2])
	}
	return t
}

func parsePositiveFiniteGB(raw string, allowZero bool) (float64, error) {
	numStr := stripOptionalGBUnit(raw)
	if numStr == "" {
		return 0, fmt.Errorf("缺少体积数值")
	}
	v, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, fmt.Errorf("体积数值 %q 非法", raw)
	}
	if allowZero {
		if v < 0 {
			return 0, fmt.Errorf("体积数值 %q 不能为负数", raw)
		}
	} else {
		if v <= 0 {
			return 0, fmt.Errorf("体积数值 %q 必须大于 0", raw)
		}
	}
	return v, nil
}

// ParseCustomSizeRangeGB 严格解析自定义规则 size_range（单位 GB），供保存校验与编译器共用。
// 支持格式：">=5"、">5"、"<=20"、"<20"、"1-80"、"5-"、"1GB-80GB"、"5"；空串表示不启用。
func ParseCustomSizeRangeGB(raw string) (minGB, maxGB float64, active bool, err error) {
	minGB, maxGB, _, _, active, err = parseCustomSizeRangeBounds(raw)
	return minGB, maxGB, active, err
}

// parseCustomSizeRangeBounds 解析自定义规则 size_range，并保留严格不等号（> / <）的开区间语义。
func parseCustomSizeRangeBounds(raw string) (minGB, maxGB float64, minExclusive, maxExclusive, active bool, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, 0, false, false, false, nil
	}
	switch {
	case strings.HasPrefix(s, ">="):
		v, perr := parsePositiveFiniteGB(s[2:], false)
		if perr != nil {
			return 0, 0, false, false, false, fmt.Errorf("体积范围 %q 无效: %w", raw, perr)
		}
		return v, 0, false, false, true, nil
	case strings.HasPrefix(s, ">"):
		v, perr := parsePositiveFiniteGB(s[1:], false)
		if perr != nil {
			return 0, 0, false, false, false, fmt.Errorf("体积范围 %q 无效: %w", raw, perr)
		}
		return v, 0, true, false, true, nil
	case strings.HasPrefix(s, "<="):
		v, perr := parsePositiveFiniteGB(s[2:], false)
		if perr != nil {
			return 0, 0, false, false, false, fmt.Errorf("体积范围 %q 无效: %w", raw, perr)
		}
		return 0, v, false, false, true, nil
	case strings.HasPrefix(s, "<"):
		v, perr := parsePositiveFiniteGB(s[1:], false)
		if perr != nil {
			return 0, 0, false, false, false, fmt.Errorf("体积范围 %q 无效: %w", raw, perr)
		}
		return 0, v, false, true, true, nil
	case strings.Contains(s, "-"):
		if strings.HasPrefix(s, "-") {
			return 0, 0, false, false, false, fmt.Errorf("体积范围 %q 不能为负数或缺少下界", raw)
		}
		parts := strings.Split(s, "-")
		if len(parts) != 2 {
			return 0, 0, false, false, false, fmt.Errorf("体积范围 %q 只能包含一个连字符区间", raw)
		}
		left := strings.TrimSpace(parts[0])
		right := strings.TrimSpace(parts[1])
		if left == "" {
			return 0, 0, false, false, false, fmt.Errorf("体积范围 %q 缺少下界", raw)
		}
		vMin, perr := parsePositiveFiniteGB(left, true)
		if perr != nil {
			return 0, 0, false, false, false, fmt.Errorf("体积范围 %q 下界无效: %w", raw, perr)
		}
		var vMax float64
		if right != "" {
			vMax, perr = parsePositiveFiniteGB(right, false)
			if perr != nil {
				return 0, 0, false, false, false, fmt.Errorf("体积范围 %q 上界无效: %w", raw, perr)
			}
			if vMin > vMax {
				return 0, 0, false, false, false, fmt.Errorf("体积范围 %q 下界 (%.2f) 不能大于上界 (%.2f)", raw, vMin, vMax)
			}
		} else if vMin <= 0 {
			return 0, 0, false, false, false, fmt.Errorf("体积范围 %q 下界必须大于 0", raw)
		}
		return vMin, vMax, false, false, true, nil
	default:
		v, perr := parsePositiveFiniteGB(s, false)
		if perr != nil {
			return 0, 0, false, false, false, fmt.Errorf("体积范围 %q 无效: %w", raw, perr)
		}
		return v, 0, false, false, true, nil
	}
}

// ParseCustomSeeders 严格解析自定义规则 seeders 表达式（支持 ">=N"、">N"、"N"，要求非负整数），供保存校验与编译器共用。
func ParseCustomSeeders(raw string) (minSeeders int, active bool, err error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false, nil
	}
	strictGT := false
	switch {
	case strings.HasPrefix(s, ">="):
		s = strings.TrimSpace(s[2:])
	case strings.HasPrefix(s, ">"):
		strictGT = true
		s = strings.TrimSpace(s[1:])
	}
	if s == "" {
		return 0, false, fmt.Errorf("做种数表达式 %q 缺少数值", raw)
	}
	n, perr := strconv.Atoi(s)
	if perr != nil || n < 0 {
		return 0, false, fmt.Errorf("做种数表达式 %q 必须为非负整数", raw)
	}
	if strictGT {
		if n == math.MaxInt {
			return 0, false, fmt.Errorf("做种数表达式 %q 超出上限", raw)
		}
		n++
	}
	return n, n > 0, nil
}

func parseCustomSizeRangeGB(raw string) (minGB, maxGB float64, valid bool) {
	minGB, maxGB, active, err := ParseCustomSizeRangeGB(raw)
	return minGB, maxGB, err == nil && active
}
