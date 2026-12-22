package filter

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"unicode"
	"unicode/utf8"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type resTokenKind uint8

const (
	resCustom resTokenKind = iota
	res4K
	res1440P
	res1080P
	res720P
	res540P
	res480P
	res360P
)

type sourceTokenKind uint8

const (
	srcCustom sourceTokenKind = iota
	srcBluDisc
	srcBluRay
	srcRemux
	srcPureWebDL
	srcWebDL
	srcBDRip
	srcHDTV
	srcCamTS
	srcDVDDisc
	srcDVDRip
	srcHDDVD
	srcTVRip
	srcHDRip
	srcEncode
)

type codecTokenKind uint8

const (
	codecCustom codecTokenKind = iota
	codecH265
	codecH264
	codecAV1
	codecVP9
)

type dynamicTokenKind uint8

const (
	dynUnknown dynamicTokenKind = iota
	dynDVP8
	dynDVP7
	dynDVP5
	dynDolby
	dynHDR10P
	dynHDRVivid
	dynEDR
	dynHDR
	dynHLG
	dynSDR
)

type l3FeatureKind uint8

const (
	l3FeatUnknown l3FeatureKind = iota
	l3FeatTeam
	l3FeatSeedersGE
	l3FeatDVP8
	l3FeatDVP7
	l3FeatDVP5
	l3FeatDolby
	l3FeatHDR10P
	l3FeatHDRVivid
	l3FeatEDR
	l3FeatHDR
	l3FeatHLG
	l3FeatSDR
	l3FeatChineseSub
	l3FeatEffectSub
	l3FeatMandarin
	l3FeatCantonese
	l3FeatAtmos
	l3FeatTrueHD
	l3FeatDTSHD
	l3FeatFLAC
	l3FeatAV1
	l3FeatFreeleech
	l3FeatOfficial
	l3FeatDIY
	l3FeatRemux
	l3FeatBluRay
	l3FeatBDRip
	l3FeatPureWebDL
	l3FeatWebDL
	l3FeatHQ
	l3FeatHighAudio
	l3FeatComplete
	l3Feat4K
	l3Feat1080P
	l3FeatH265
	l3FeatH264
	l3Feat60FPS
	l3Feat3D
)

type compiledPattern struct {
	raw     string
	matcher SafeRegex
	err     error
}

type compiledResToken struct {
	kind  resTokenKind
	lower string
	raw   string
}

type compiledSourceToken struct {
	kind  sourceTokenKind
	upper string
	raw   string
}

type compiledCodecToken struct {
	kind  codecTokenKind
	upper string
}

type compiledTeamTerm struct {
	raw      string
	lower    string
	dashPat  string
	atPat    string
	brkPat   string
	cnBrkPat string
}

type compiledL1Gates struct {
	blockedRes          []compiledResToken
	blockedSources      []compiledSourceToken
	blockDVP5           bool
	requireChineseSub   bool
	requireMandarin     bool
	blockHitAndRun      bool
	blockNoRepost       bool
	requireFreeleech    bool
	maxDownloadFactor   float64
	hasAllowVariants    bool
	allowAllVariants    bool
	allowVariants       []string
	minSizeGBPerEpisode float64
	maxSizeGBPerEpisode float64
	minSeeders          int
	excludePatterns     []compiledPattern
	includePatterns     []compiledPattern
	excludeRuleIDs      []string
	includeRuleIDs      []string
	l1PassedTrace       domain.FilterTraceItem
	l1PrePassedTrace    domain.FilterTraceItem
	preRejectPrefix     string
	preLabelPrefix      string
}

type compiledL2Tier struct {
	resolutions   []compiledResToken
	sources       []compiledSourceToken
	videoCodecs   []compiledCodecToken
	dynamic       []dynamicTokenKind
	customRuleIDs []string
	matchRegex    *compiledPattern
	tierName      string
	passTrace     domain.FilterTraceItem
}

type compiledL3Weight struct {
	ruleID            string
	label             string
	labelIsRulePrefix bool
	weight            int
	linkedRuleID      string
	featureKind       l3FeatureKind
	teamTerms         []compiledTeamTerm
	minSeeders        int
	regexPat          *compiledPattern
	passTrace         domain.FilterTraceItem
}

type compiledProfile struct {
	raw           domain.StructuredFilterProfile
	name          string
	isPreFilter   bool
	isSpecialized bool
	mediaType     domain.MediaType
	categories    []string
	tierCount     int
	l1            compiledL1Gates
	l2Tiers       []compiledL2Tier
	l3Weights     []compiledL3Weight
	selfSlice     []*compiledProfile
}

type compiledCustomRule struct {
	raw          domain.CustomFilterRule
	label        string
	includeRe    *compiledPattern
	excludeRe    *compiledPattern
	excludeOnly  bool
	hasSizeRange bool
	minGB        float64
	maxGB        float64
	minExclusive bool
	maxExclusive bool
	minSeeders   int
	configErr    error
}

type scenePrecomputedPool struct {
	pool          []*compiledProfile
	preFiltersAny []*compiledProfile
	preFiltersMov []*compiledProfile
	preFiltersTV  []*compiledProfile
	configured    bool
	invalidNames  []string
}

type engineSnapshot struct {
	profiles               map[string]*compiledProfile
	orderedEnabled         []*compiledProfile
	scenePools             map[string]*scenePrecomputedPool
	defaultPool            *scenePrecomputedPool
	hasAnyExplicitPre      bool
	explicitAliasFallback  *compiledProfile
	genericDefaultFallback *compiledProfile
	customRules            map[string]*compiledCustomRule
	rawProfiles            map[string]domain.StructuredFilterProfile
	rawCustomRules         map[string]domain.CustomFilterRule
}

var (
	defaultCompiledProfile = compileProfile(cloneProfile(DefaultStructuredProfile()))
	emptyParsedMedia       domain.ParsedMedia
	emptyTorrentInfo       domain.TorrentInfo
	emptyEvalDecision      = domain.FilterDecision{}
)

type compiledProfileCacheSlot struct {
	fp uint64
	cp *compiledProfile
}

var profileCacheSlots [64]atomic.Pointer[compiledProfileCacheSlot]

func compileProfileCached(p domain.StructuredFilterProfile) *compiledProfile {
	fp := fingerprintProfile(&p)
	slot := profileCacheSlots[fp&63].Load()
	if slot != nil && slot.fp == fp && profileEqual(&slot.cp.raw, &p) {
		return slot.cp
	}
	cp := compileProfile(cloneProfile(p))
	profileCacheSlots[fp&63].Store(&compiledProfileCacheSlot{fp: fp, cp: cp})
	return cp
}

func compilePattern(raw string) *compiledPattern {
	pat := strings.TrimSpace(raw)
	if pat == "" {
		return nil
	}
	re, err := CompileSafeRegex(pat)
	return &compiledPattern{raw: pat, matcher: re, err: err}
}

func classifyResToken(raw string) compiledResToken {
	low := strings.ToLower(strings.TrimSpace(raw))
	var k resTokenKind
	switch low {
	case "4k", "2160p", "4320p", "8k", "uhd":
		k = res4K
	case "1440p", "1440i", "2560x1440":
		k = res1440P
	case "1080p", "1080i", "2k", "fhd":
		k = res1080P
	case "720p", "720i", "hd":
		k = res720P
	case "540p", "540i":
		k = res540P
	case "480p", "480i", "576p", "576i", "sd":
		k = res480P
	case "360p", "360i":
		k = res360P
	default:
		k = resCustom
	}
	return compiledResToken{kind: k, lower: low, raw: raw}
}

func classifySourceToken(raw string) compiledSourceToken {
	up := strings.ToUpper(strings.TrimSpace(raw))
	var k sourceTokenKind
	switch up {
	case "BLU", "BLURAY_DISC", "原盘":
		k = srcBluDisc
	case "BLURAY", "BLU-RAY":
		k = srcBluRay
	case "REMUX":
		k = srcRemux
	case "PUREWEBDL", "PURE_WEBDL", "PURE-WEBDL":
		k = srcPureWebDL
	case "WEBDL", "WEB-DL", "WEBRIP", "WEB-RIP", "WEB_RIP", "WEB":
		k = srcWebDL
	case "BDRIP", "BRRIP", "BD-RIP", "BR-RIP":
		k = srcBDRip
	case "HDTV":
		k = srcHDTV
	case "CAM", "TS", "TC", "SCR":
		k = srcCamTS
	case "DVD", "DVD5", "DVD9", "VIDEO_TS":
		k = srcDVDDisc
	case "DVDRIP", "DVD-RIP", "DVD_RIP", "VCD", "SVCD":
		k = srcDVDRip
	case "HDDVD", "HD-DVD":
		k = srcHDDVD
	case "TVRIP", "TV-RIP", "HDTVRIP", "PDTV", "DSR", "SATRIP", "DVBRIP":
		k = srcTVRip
	case "HDRIP", "HD-RIP":
		k = srcHDRip
	case "ENCODE", "BDRIP_ENCODE":
		k = srcEncode
	default:
		k = srcCustom
	}
	return compiledSourceToken{kind: k, upper: up, raw: raw}
}

func classifyCodecToken(raw string) compiledCodecToken {
	up := strings.ToUpper(strings.TrimSpace(raw))
	var k codecTokenKind
	switch up {
	case "H265", "H.265", "HEVC", "X265":
		k = codecH265
	case "H264", "H.264", "AVC", "X264":
		k = codecH264
	case "AV1":
		k = codecAV1
	case "VP9":
		k = codecVP9
	default:
		k = codecCustom
	}
	return compiledCodecToken{kind: k, upper: up}
}

func classifyDynamicToken(raw string) dynamicTokenKind {
	norm := strings.ToUpper(strings.TrimSpace(raw))
	norm = strings.ReplaceAll(norm, " ", "")
	norm = strings.ReplaceAll(norm, "-", "")
	norm = strings.ReplaceAll(norm, "_", "")
	switch norm {
	case "DVP8", "DOLBYP8":
		return dynDVP8
	case "DVP7", "DOLBYP7":
		return dynDVP7
	case "DVP5", "DOLBYP5":
		return dynDVP5
	case "DOLBY", "DV", "DOVI", "DOLBYVISION":
		return dynDolby
	case "HDR10+", "HDR10P", "HDR10PLUS":
		return dynHDR10P
	case "HDRVIVID":
		return dynHDRVivid
	case "EDR":
		return dynEDR
	case "HDR", "HDR10":
		return dynHDR
	case "HLG":
		return dynHLG
	case "SDR":
		return dynSDR
	default:
		return dynUnknown
	}
}

func classifyL3Feature(raw string) (l3FeatureKind, []compiledTeamTerm, int) {
	f := strings.TrimSpace(raw)
	low := strings.ToLower(f)
	if strings.HasPrefix(low, "team:") {
		rawTeams := strings.TrimSpace(f[len("team:"):])
		if rawTeams == "" {
			return l3FeatTeam, nil, 0
		}
		parts := strings.FieldsFunc(rawTeams, func(r rune) bool {
			return r == '|' || r == ',' || r == '，'
		})
		terms := make([]compiledTeamTerm, 0, len(parts))
		for _, wantTeam := range parts {
			wantTeam = strings.TrimSpace(wantTeam)
			if wantTeam == "" {
				continue
			}
			lw := strings.ToLower(wantTeam)
			terms = append(terms, compiledTeamTerm{
				raw:      wantTeam,
				lower:    lw,
				dashPat:  "-" + lw,
				atPat:    "@" + lw,
				brkPat:   "[" + lw + "]",
				cnBrkPat: "【" + lw + "】",
			})
		}
		return l3FeatTeam, terms, 0
	}
	if strings.HasPrefix(low, "seeders>=") {
		if n, err := strconv.Atoi(strings.TrimSpace(low[len("seeders>="):])); err == nil {
			return l3FeatSeedersGE, nil, n
		}
		return l3FeatUnknown, nil, 0
	}
	switch low {
	case "dvp8":
		return l3FeatDVP8, nil, 0
	case "dvp7":
		return l3FeatDVP7, nil, 0
	case "dvp5":
		return l3FeatDVP5, nil, 0
	case "dolby", "dv":
		return l3FeatDolby, nil, 0
	case "hdr10p", "hdr10+", "hdr10plus":
		return l3FeatHDR10P, nil, 0
	case "hdrvivid", "hdr_vivid":
		return l3FeatHDRVivid, nil, 0
	case "edr":
		return l3FeatEDR, nil, 0
	case "hdr", "hdr10":
		return l3FeatHDR, nil, 0
	case "hlg":
		return l3FeatHLG, nil, 0
	case "sdr":
		return l3FeatSDR, nil, 0
	case "chinese_sub", "cnsub":
		return l3FeatChineseSub, nil, 0
	case "effect_sub", "specsub":
		return l3FeatEffectSub, nil, 0
	case "mandarin", "cnvoi":
		return l3FeatMandarin, nil, 0
	case "cantonese", "hkvoi":
		return l3FeatCantonese, nil, 0
	case "atmos":
		return l3FeatAtmos, nil, 0
	case "truehd":
		return l3FeatTrueHD, nil, 0
	case "dtshd", "dts-hd", "dts_hd":
		return l3FeatDTSHD, nil, 0
	case "flac":
		return l3FeatFLAC, nil, 0
	case "av1":
		return l3FeatAV1, nil, 0
	case "freeleech", "free":
		return l3FeatFreeleech, nil, 0
	case "official", "gz":
		return l3FeatOfficial, nil, 0
	case "diy":
		return l3FeatDIY, nil, 0
	case "remux":
		return l3FeatRemux, nil, 0
	case "bluray", "blu":
		return l3FeatBluRay, nil, 0
	case "bdrip":
		return l3FeatBDRip, nil, 0
	case "pure_webdl", "purewebdl":
		return l3FeatPureWebDL, nil, 0
	case "webdl", "web-dl":
		return l3FeatWebDL, nil, 0
	case "hq":
		return l3FeatHQ, nil, 0
	case "ddp", "high_audio":
		return l3FeatHighAudio, nil, 0
	case "complete":
		return l3FeatComplete, nil, 0
	case "4k", "2160p":
		return l3Feat4K, nil, 0
	case "1080p":
		return l3Feat1080P, nil, 0
	case "h265", "hevc":
		return l3FeatH265, nil, 0
	case "h264", "avc":
		return l3FeatH264, nil, 0
	case "60fps":
		return l3Feat60FPS, nil, 0
	case "3d":
		return l3Feat3D, nil, 0
	default:
		return l3FeatUnknown, nil, 0
	}
}

func compileProfile(p domain.StructuredFilterProfile) *compiledProfile {
	cp := &compiledProfile{
		raw:           p,
		name:          p.Name,
		isPreFilter:   isPreFilterProfile(p),
		isSpecialized: isSpecializedProfileName(p.Name),
		mediaType:     normalizeProfileMediaType(p.MediaType),
		categories:    domain.SplitProfileCategories(p.Category),
		tierCount:     max(len(p.L2Tiers), 1),
	}
	cp.selfSlice = []*compiledProfile{cp}

	preLabelPrefix := "前置[" + p.Name + "] "
	cp.l1 = compiledL1Gates{
		blockDVP5:           p.L1.BlockDVP5,
		requireChineseSub:   p.L1.RequireChineseSub,
		requireMandarin:     p.L1.RequireMandarin,
		blockHitAndRun:      p.L1.BlockHitAndRun,
		blockNoRepost:       p.L1.BlockNoRepost,
		requireFreeleech:    p.L1.RequireFreeleech,
		maxDownloadFactor:   p.L1.MaxDownloadFactor,
		minSizeGBPerEpisode: p.L1.MinSizeGBPerEpisode,
		maxSizeGBPerEpisode: p.L1.MaxSizeGBPerEpisode,
		minSeeders:          p.L1.MinSeeders,
		preLabelPrefix:      preLabelPrefix,
		preRejectPrefix:     "[" + p.Name + "] ",
		l1PassedTrace: domain.FilterTraceItem{
			Layer: "L1", RuleID: "l1_all_passed", Label: "L1 硬门槛全部通过", Passed: true,
		},
		l1PrePassedTrace: domain.FilterTraceItem{
			Layer: "L1", RuleID: "l1_all_passed", Label: preLabelPrefix + "L1 硬门槛全部通过", Passed: true,
		},
	}

	if len(p.L1.BlockedResolutions) > 0 {
		seenRes := make(map[resTokenKind]bool, 4)
		for _, r := range p.L1.BlockedResolutions {
			ct := classifyResToken(r)
			if ct.kind != resCustom {
				if seenRes[ct.kind] {
					continue
				}
				seenRes[ct.kind] = true
			}
			cp.l1.blockedRes = append(cp.l1.blockedRes, ct)
		}
	}
	if len(p.L1.BlockedSources) > 0 {
		seenSrc := make(map[sourceTokenKind]bool, 8)
		for _, s := range p.L1.BlockedSources {
			cs := classifySourceToken(s)
			if cs.kind != srcCustom {
				if seenSrc[cs.kind] {
					continue
				}
				seenSrc[cs.kind] = true
			}
			cp.l1.blockedSources = append(cp.l1.blockedSources, cs)
		}
	}
	for _, a := range p.L1.AllowVariants {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		cp.l1.hasAllowVariants = true
		if a == "*" {
			cp.l1.allowAllVariants = true
		}
		cp.l1.allowVariants = append(cp.l1.allowVariants, a)
	}
	for _, pat := range p.L1.ExcludePatterns {
		if c := compilePattern(pat); c != nil {
			cp.l1.excludePatterns = append(cp.l1.excludePatterns, *c)
		}
	}
	for _, pat := range p.L1.IncludePatterns {
		if c := compilePattern(pat); c != nil {
			cp.l1.includePatterns = append(cp.l1.includePatterns, *c)
		}
	}
	for _, rid := range p.L1.ExcludeRuleIDs {
		if rid = strings.TrimSpace(rid); rid != "" {
			cp.l1.excludeRuleIDs = append(cp.l1.excludeRuleIDs, rid)
		}
	}
	for _, rid := range p.L1.IncludeRuleIDs {
		if rid = strings.TrimSpace(rid); rid != "" {
			cp.l1.includeRuleIDs = append(cp.l1.includeRuleIDs, rid)
		}
	}

	if len(p.L2Tiers) > 0 {
		cp.l2Tiers = make([]compiledL2Tier, len(p.L2Tiers))
		for idx, tier := range p.L2Tiers {
			tierName := tier.Name
			if tierName == "" {
				tierName = fmt.Sprintf("Tier %d", idx+1)
			}
			ct := compiledL2Tier{
				tierName: tierName,
				passTrace: domain.FilterTraceItem{
					Layer:  "L2",
					RuleID: fmt.Sprintf("l2_tier_%d", idx),
					Label:  "命中品质档位: " + tierName,
					Passed: true,
				},
			}
			for _, r := range tier.Resolutions {
				ct.resolutions = append(ct.resolutions, classifyResToken(r))
			}
			for _, s := range tier.Sources {
				ct.sources = append(ct.sources, classifySourceToken(s))
			}
			for _, c := range tier.VideoCodecs {
				ct.videoCodecs = append(ct.videoCodecs, classifyCodecToken(c))
			}
			for _, d := range tier.Dynamic {
				ct.dynamic = append(ct.dynamic, classifyDynamicToken(d))
			}
			for _, rid := range tier.CustomRuleIDs {
				if rid = strings.TrimSpace(rid); rid != "" {
					ct.customRuleIDs = append(ct.customRuleIDs, rid)
				}
			}
			ct.matchRegex = compilePattern(tier.MatchRegex)
			cp.l2Tiers[idx] = ct
		}
	}

	if len(p.L3Weights) > 0 {
		cp.l3Weights = make([]compiledL3Weight, len(p.L3Weights))
		for i, w := range p.L3Weights {
			ruleID := w.ID
			if ruleID == "" {
				ruleID = fmt.Sprintf("l3_%d", i)
			}
			label := w.Label
			if label == "" {
				label = w.Feature
				if label == "" {
					label = w.Regex
				}
			}
			linkedRuleID := strings.TrimSpace(w.RuleID)
			trimmedFeat := strings.TrimSpace(w.Feature)
			if linkedRuleID == "" && len(trimmedFeat) >= 5 && strings.EqualFold(trimmedFeat[:5], "rule:") {
				linkedRuleID = strings.TrimSpace(trimmedFeat[5:])
			}
			cw := compiledL3Weight{
				ruleID:            ruleID,
				label:             label,
				labelIsRulePrefix: label == "" || (len(label) >= 5 && strings.EqualFold(label[:5], "rule:")),
				weight:            w.Weight,
				linkedRuleID:      linkedRuleID,
				passTrace: domain.FilterTraceItem{
					Layer:  "L3",
					RuleID: ruleID,
					Label:  label,
					Delta:  w.Weight,
					Passed: true,
				},
			}
			if linkedRuleID == "" {
				if w.Feature != "" {
					cw.featureKind, cw.teamTerms, cw.minSeeders = classifyL3Feature(w.Feature)
				} else if w.Regex != "" {
					cw.regexPat = compilePattern(w.Regex)
				}
			}
			cp.l3Weights[i] = cw
		}
	}
	return cp
}

func compileCustomRule(r domain.CustomFilterRule) *compiledCustomRule {
	cr := &compiledCustomRule{
		raw:       r,
		label:     firstNonEmptyRuleLabel(r.Name, r.ID),
		includeRe: compilePattern(r.Include),
		excludeRe: compilePattern(r.Exclude),
		excludeOnly: strings.TrimSpace(r.Include) == "" &&
			strings.TrimSpace(r.SizeRange) == "" &&
			strings.TrimSpace(r.Seeders) == "" &&
			strings.TrimSpace(r.Exclude) != "",
	}
	if sr := strings.TrimSpace(r.SizeRange); sr != "" {
		minGB, maxGB, minExcl, maxExcl, active, err := parseCustomSizeRangeBounds(sr)
		if err != nil {
			cr.configErr = err
		} else if active {
			cr.hasSizeRange = true
			cr.minGB = minGB
			cr.maxGB = maxGB
			cr.minExclusive = minExcl
			cr.maxExclusive = maxExcl
		}
	}
	if seedRaw := strings.TrimSpace(r.Seeders); seedRaw != "" {
		minSeed, active, err := ParseCustomSeeders(seedRaw)
		if err != nil {
			if cr.configErr == nil {
				cr.configErr = err
			}
		} else if active {
			cr.minSeeders = minSeed
		}
	}
	return cr
}

func cloneProfile(p domain.StructuredFilterProfile) domain.StructuredFilterProfile {
	cp := p
	cp.L1.BlockedResolutions = append([]string(nil), p.L1.BlockedResolutions...)
	cp.L1.BlockedSources = append([]string(nil), p.L1.BlockedSources...)
	cp.L1.AllowVariants = append([]string(nil), p.L1.AllowVariants...)
	cp.L1.ExcludePatterns = append([]string(nil), p.L1.ExcludePatterns...)
	cp.L1.IncludePatterns = append([]string(nil), p.L1.IncludePatterns...)
	cp.L1.IncludeRuleIDs = append([]string(nil), p.L1.IncludeRuleIDs...)
	cp.L1.ExcludeRuleIDs = append([]string(nil), p.L1.ExcludeRuleIDs...)
	if p.L2Tiers != nil {
		cp.L2Tiers = make([]domain.L2QualityTier, len(p.L2Tiers))
		for i, t := range p.L2Tiers {
			nt := t
			nt.Resolutions = append([]string(nil), t.Resolutions...)
			nt.Sources = append([]string(nil), t.Sources...)
			nt.VideoCodecs = append([]string(nil), t.VideoCodecs...)
			nt.Dynamic = append([]string(nil), t.Dynamic...)
			nt.CustomRuleIDs = append([]string(nil), t.CustomRuleIDs...)
			cp.L2Tiers[i] = nt
		}
	}
	if p.L3Weights != nil {
		cp.L3Weights = append([]domain.L3WeightRule(nil), p.L3Weights...)
	}
	return cp
}

func fnv64Uint(h uint64, v uint64) uint64 {
	for i := 0; i < 8; i++ {
		h ^= uint64(byte(v))
		h *= 1099511628211
		v >>= 8
	}
	return h
}

func fnv64Str(h uint64, s string) uint64 {
	h = fnv64Uint(h, uint64(len(s)))
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}

func fnv64Strs(h uint64, xs []string) uint64 {
	h = fnv64Uint(h, uint64(len(xs)))
	for _, s := range xs {
		h = fnv64Str(h, s)
	}
	return h
}

func fnv64Bool(h uint64, b bool) uint64 {
	if b {
		h ^= 1
	}
	return h * 1099511628211
}

func fingerprintProfile(p *domain.StructuredFilterProfile) uint64 {
	h := uint64(14695981039346656037)
	h = fnv64Str(h, p.Name)
	h = fnv64Str(h, p.Description)
	h = fnv64Bool(h, p.Enabled)
	h = fnv64Bool(h, p.IsPreFilter)
	h = fnv64Str(h, p.MediaType)
	h = fnv64Str(h, p.Category)
	h = fnv64Uint(h, uint64(p.UpgradeMinDelta))

	h = fnv64Strs(h, p.L1.BlockedResolutions)
	h = fnv64Strs(h, p.L1.BlockedSources)
	h = fnv64Bool(h, p.L1.BlockDVP5)
	h = fnv64Bool(h, p.L1.RequireChineseSub)
	h = fnv64Bool(h, p.L1.RequireMandarin)
	h = fnv64Bool(h, p.L1.BlockHitAndRun)
	h = fnv64Bool(h, p.L1.BlockNoRepost)
	h = fnv64Bool(h, p.L1.RequireFreeleech)
	h = fnv64Uint(h, math.Float64bits(p.L1.MaxDownloadFactor))
	h = fnv64Strs(h, p.L1.AllowVariants)
	h = fnv64Uint(h, math.Float64bits(p.L1.MinSizeGBPerEpisode))
	h = fnv64Uint(h, math.Float64bits(p.L1.MaxSizeGBPerEpisode))
	h = fnv64Uint(h, uint64(p.L1.MinSeeders))
	h = fnv64Strs(h, p.L1.ExcludePatterns)
	h = fnv64Strs(h, p.L1.IncludePatterns)
	h = fnv64Strs(h, p.L1.IncludeRuleIDs)
	h = fnv64Strs(h, p.L1.ExcludeRuleIDs)

	h = fnv64Uint(h, uint64(len(p.L2Tiers)))
	for i := range p.L2Tiers {
		t := &p.L2Tiers[i]
		h = fnv64Str(h, t.Name)
		h = fnv64Strs(h, t.Resolutions)
		h = fnv64Strs(h, t.Sources)
		h = fnv64Strs(h, t.VideoCodecs)
		h = fnv64Strs(h, t.Dynamic)
		h = fnv64Str(h, t.MatchRegex)
		h = fnv64Strs(h, t.CustomRuleIDs)
	}

	h = fnv64Uint(h, uint64(len(p.L3Weights)))
	for i := range p.L3Weights {
		w := &p.L3Weights[i]
		h = fnv64Str(h, w.ID)
		h = fnv64Str(h, w.Label)
		h = fnv64Str(h, w.Feature)
		h = fnv64Str(h, w.RuleID)
		h = fnv64Str(h, w.Regex)
		h = fnv64Uint(h, uint64(w.Weight))
	}
	return h
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func profileEqual(a, b *domain.StructuredFilterProfile) bool {
	if a.Name != b.Name || a.Description != b.Description || a.Enabled != b.Enabled ||
		a.IsPreFilter != b.IsPreFilter || a.MediaType != b.MediaType || a.Category != b.Category ||
		a.UpgradeMinDelta != b.UpgradeMinDelta {
		return false
	}
	if a.L1.BlockDVP5 != b.L1.BlockDVP5 || a.L1.RequireChineseSub != b.L1.RequireChineseSub ||
		a.L1.RequireMandarin != b.L1.RequireMandarin || a.L1.BlockHitAndRun != b.L1.BlockHitAndRun ||
		a.L1.BlockNoRepost != b.L1.BlockNoRepost || a.L1.RequireFreeleech != b.L1.RequireFreeleech ||
		a.L1.MaxDownloadFactor != b.L1.MaxDownloadFactor ||
		a.L1.MinSizeGBPerEpisode != b.L1.MinSizeGBPerEpisode ||
		a.L1.MaxSizeGBPerEpisode != b.L1.MaxSizeGBPerEpisode ||
		a.L1.MinSeeders != b.L1.MinSeeders {
		return false
	}
	if !stringSlicesEqual(a.L1.BlockedResolutions, b.L1.BlockedResolutions) ||
		!stringSlicesEqual(a.L1.BlockedSources, b.L1.BlockedSources) ||
		!stringSlicesEqual(a.L1.AllowVariants, b.L1.AllowVariants) ||
		!stringSlicesEqual(a.L1.ExcludePatterns, b.L1.ExcludePatterns) ||
		!stringSlicesEqual(a.L1.IncludePatterns, b.L1.IncludePatterns) ||
		!stringSlicesEqual(a.L1.IncludeRuleIDs, b.L1.IncludeRuleIDs) ||
		!stringSlicesEqual(a.L1.ExcludeRuleIDs, b.L1.ExcludeRuleIDs) {
		return false
	}
	if len(a.L2Tiers) != len(b.L2Tiers) {
		return false
	}
	for i := range a.L2Tiers {
		ta, tb := &a.L2Tiers[i], &b.L2Tiers[i]
		if ta.Name != tb.Name || ta.MatchRegex != tb.MatchRegex ||
			!stringSlicesEqual(ta.Resolutions, tb.Resolutions) ||
			!stringSlicesEqual(ta.Sources, tb.Sources) ||
			!stringSlicesEqual(ta.VideoCodecs, tb.VideoCodecs) ||
			!stringSlicesEqual(ta.Dynamic, tb.Dynamic) ||
			!stringSlicesEqual(ta.CustomRuleIDs, tb.CustomRuleIDs) {
			return false
		}
	}
	if len(a.L3Weights) != len(b.L3Weights) {
		return false
	}
	for i := range a.L3Weights {
		if a.L3Weights[i] != b.L3Weights[i] {
			return false
		}
	}
	return true
}

func (e *Engine) loadSnapshot() *engineSnapshot {
	if s := e.snap.Load(); s != nil {
		return s
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if s := e.snap.Load(); s != nil {
		return s
	}
	return e.rebuildSnapshotLocked()
}

func buildScenePrecomputedPool(pool []*compiledProfile) *scenePrecomputedPool {
	sp := &scenePrecomputedPool{pool: pool}
	for _, p := range pool {
		if !p.raw.Enabled || !p.isPreFilter {
			continue
		}
		if p.mediaType == "" {
			sp.preFiltersAny = append(sp.preFiltersAny, p)
			sp.preFiltersMov = append(sp.preFiltersMov, p)
			sp.preFiltersTV = append(sp.preFiltersTV, p)
		} else if p.mediaType == domain.MediaTypeMovie {
			sp.preFiltersMov = append(sp.preFiltersMov, p)
		} else if p.mediaType == domain.MediaTypeTV {
			sp.preFiltersTV = append(sp.preFiltersTV, p)
		}
	}
	return sp
}

func (sp *scenePrecomputedPool) preFiltersFor(mtype domain.MediaType) []*compiledProfile {
	switch domain.NormalizeMediaType(string(mtype)) {
	case domain.MediaTypeMovie:
		if mtype == "" {
			return sp.preFiltersAny
		}
		return sp.preFiltersMov
	case domain.MediaTypeTV:
		return sp.preFiltersTV
	default:
		if mtype == "" {
			return sp.preFiltersAny
		}
		return sp.preFiltersAny
	}
}

func (e *Engine) rebuildSnapshotLocked() *engineSnapshot {
	compiledMap := make(map[string]*compiledProfile, len(e.profiles))
	rawProfMap := make(map[string]domain.StructuredFilterProfile, len(e.profiles))
	hasExplicitPre := false

	for k, p := range e.profiles {
		cp := compileProfile(cloneProfile(p))
		compiledMap[k] = cp
		rawProfMap[k] = cp.raw
		if cp.raw.Enabled && cp.raw.IsPreFilter {
			hasExplicitPre = true
		}
	}

	buildOrderedPool := func(orderedNames []string) []*compiledProfile {
		out := make([]*compiledProfile, 0, len(compiledMap))
		seen := make(map[string]struct{}, len(compiledMap))
		if len(orderedNames) > 0 {
			for _, rawName := range orderedNames {
				name := strings.TrimSpace(rawName)
				if name == "" {
					continue
				}
				if _, dup := seen[name]; dup {
					continue
				}
				if cp, ok := compiledMap[name]; ok {
					if cp.raw.Enabled {
						seen[name] = struct{}{}
						out = append(out, cp)
					}
					continue
				}
				if isBuiltinDefaultProfileAlias(name) {
					const builtinKey = "\x00builtin_default"
					if _, dup := seen[builtinKey]; !dup {
						seen[builtinKey] = struct{}{}
						out = append(out, defaultCompiledProfile)
					}
				}
			}
			return out
		}
		for _, name := range e.profileOrder {
			if _, dup := seen[name]; dup {
				continue
			}
			if cp, ok := compiledMap[name]; ok && cp.raw.Enabled {
				seen[name] = struct{}{}
				out = append(out, cp)
			}
		}
		if len(out) < len(compiledMap) {
			names := make([]string, 0, len(compiledMap))
			for k := range compiledMap {
				if _, ok := seen[k]; !ok {
					names = append(names, k)
				}
			}
			sort.Strings(names)
			for _, k := range names {
				if cp := compiledMap[k]; cp.raw.Enabled {
					out = append(out, cp)
				}
			}
		}
		return out
	}

	orderedEnabled := buildOrderedPool(nil)
	defaultPool := buildScenePrecomputedPool(orderedEnabled)

	scenePools := make(map[string]*scenePrecomputedPool, len(e.sceneRuleGroups))
	for sc, names := range e.sceneRuleGroups {
		if len(names) == 0 {
			continue
		}
		var invalidNames []string
		hasBuiltinAlias := false
		for _, rawName := range names {
			n := strings.TrimSpace(rawName)
			if n == "" {
				continue
			}
			if isBuiltinDefaultProfileAlias(n) {
				hasBuiltinAlias = true
				continue
			}
			if _, exists := compiledMap[n]; !exists {
				invalidNames = append(invalidNames, n)
			}
		}
		sp := buildOrderedPool(names)
		if len(invalidNames) == 0 && len(sp) == 0 && hasBuiltinAlias {
			sp = []*compiledProfile{defaultCompiledProfile}
		}
		poolObj := buildScenePrecomputedPool(sp)
		poolObj.configured = true
		poolObj.invalidNames = invalidNames
		scenePools[sc] = poolObj
	}

	var explicitAlias *compiledProfile
	for _, alias := range []string{"default", "Default", "DEFAULT", "默认", "默认 4K 洗版", "默认4K洗版"} {
		if cp, ok := compiledMap[alias]; ok && cp.raw.Enabled && !cp.isPreFilter {
			explicitAlias = cp
			break
		}
	}

	compiledCR := make(map[string]*compiledCustomRule, len(e.customRules))
	rawCR := make(map[string]domain.CustomFilterRule, len(e.customRules))
	for id, r := range e.customRules {
		compiledCR[id] = compileCustomRule(r)
		rawCR[id] = r
	}

	snap := &engineSnapshot{
		profiles:              compiledMap,
		orderedEnabled:        orderedEnabled,
		scenePools:            scenePools,
		defaultPool:           defaultPool,
		hasAnyExplicitPre:     hasExplicitPre,
		explicitAliasFallback: explicitAlias,
		customRules:           compiledCR,
		rawProfiles:           rawProfMap,
		rawCustomRules:        rawCR,
	}
	e.snap.Store(snap)
	return snap
}

func (snap *engineSnapshot) resolveProfilesForMedia(name string, mediaCtx domain.FilterMediaContext) ([]*compiledProfile, []*compiledProfile, error) {
	trimmed := strings.TrimSpace(name)
	var ordered []string
	if len(mediaCtx.OrderedRuleNames) > 0 {
		ordered = mediaCtx.OrderedRuleNames
	}
	if strings.Contains(trimmed, ",") {
		parts := strings.Split(trimmed, ",")
		cloned := make([]string, 0, len(ordered)+len(parts))
		cloned = append(cloned, ordered...)
		for _, part := range parts {
			s := strings.TrimSpace(part)
			if s == "" {
				continue
			}
			if !isBuiltinDefaultProfileAlias(s) {
				if _, exists := snap.profiles[s]; !exists {
					return nil, nil, fmt.Errorf("未找到过滤规则组: %s", s)
				}
			}
			cloned = append(cloned, s)
		}
		ordered = cloned
		trimmed = ""
	}
	isBuiltin4KAlias := trimmed == "默认 4K 洗版" || trimmed == "默认4K洗版"
	isExplicitDefault := trimmed == "" || strings.EqualFold(trimmed, "default") || trimmed == "默认"

	var scenePool *scenePrecomputedPool
	var activeScene string
	if len(ordered) == 0 {
		if sc := strings.TrimSpace(mediaCtx.Scene); sc != "" {
			activeScene = strings.ToLower(sc)
			scenePool = snap.scenePools[activeScene]
		}
		if scenePool == nil {
			scenePool = snap.defaultPool
		}
	}

	// 1. 显式指定单个规则组名
	if !isExplicitDefault {
		if cp, ok := snap.profiles[trimmed]; ok {
			if !cp.raw.Enabled {
				return nil, nil, fmt.Errorf("过滤规则组 %q 未启用或不可用", trimmed)
			}
			if cp.isPreFilter {
				return nil, cp.selfSlice, nil
			}
			if !snap.hasAnyExplicitPre {
				return nil, cp.selfSlice, nil
			}
			targetType := mediaCtx.MediaType
			if targetType == "" {
				targetType = cp.mediaType
			}
			var pool []*compiledProfile
			if scenePool != nil {
				pool = scenePool.pool
			} else {
				pool = snap.orderedEnabledByNames(ordered)
			}
			var explicitPres []*compiledProfile
			for _, cand := range pool {
				if cand.name == cp.name || !cand.raw.IsPreFilter {
					continue
				}
				if targetType != "" && !matchCompiledMediaType(cand.mediaType, targetType) {
					continue
				}
				if targetType == "" && cand.mediaType != "" {
					continue
				}
				explicitPres = append(explicitPres, cand)
			}
			return explicitPres, cp.selfSlice, nil
		}
		if isBuiltin4KAlias {
			return nil, defaultCompiledProfile.selfSlice, nil
		}
		return nil, nil, fmt.Errorf("未找到过滤规则组: %s", trimmed)
	}

	// 2. 自动按媒体类型 + 二级分类路由（显式多规则组或已配置场景池严禁跳出 pool 回退全局默认别名）
	var pool []*compiledProfile
	var preFilters []*compiledProfile
	mtype := mediaCtx.MediaType
	explicitOrdered := len(ordered) > 0
	explicitScene := scenePool != nil && scenePool.configured
	if scenePool != nil {
		if len(scenePool.invalidNames) > 0 {
			return nil, nil, fmt.Errorf("场景 %q 引用了不存在的过滤规则组: %s", activeScene, strings.Join(scenePool.invalidNames, ", "))
		}
		if scenePool.configured && len(scenePool.pool) == 0 {
			return nil, nil, fmt.Errorf("场景 %q 配置的过滤规则组均未启用或不可用", activeScene)
		}
		pool = scenePool.pool
		if mtype == "" {
			preFilters = scenePool.preFiltersAny
		} else if domain.NormalizeMediaType(string(mtype)) == domain.MediaTypeMovie {
			preFilters = scenePool.preFiltersMov
		} else if domain.NormalizeMediaType(string(mtype)) == domain.MediaTypeTV {
			preFilters = scenePool.preFiltersTV
		} else {
			preFilters = scenePool.preFiltersAny
		}
	} else {
		var missingOrdered []string
		hasBuiltinOrdered := false
		for _, rawName := range ordered {
			n := strings.TrimSpace(rawName)
			if n == "" {
				continue
			}
			if isBuiltinDefaultProfileAlias(n) {
				hasBuiltinOrdered = true
				continue
			}
			if _, exists := snap.profiles[n]; !exists {
				missingOrdered = append(missingOrdered, n)
			}
		}
		if len(missingOrdered) > 0 {
			return nil, nil, fmt.Errorf("过滤规则组列表引用了不存在的配置: %s", strings.Join(missingOrdered, ", "))
		}
		pool = snap.orderedEnabledByNames(ordered)
		if len(pool) == 0 {
			if hasBuiltinOrdered {
				pool = []*compiledProfile{defaultCompiledProfile}
			} else {
				return nil, nil, fmt.Errorf("指定的过滤规则组均未启用或不可用")
			}
		}
		preFilters = buildScenePrecomputedPool(pool).preFiltersFor(mtype)
	}

	cat := strings.TrimSpace(mediaCtx.Category)

	// 2a. 调用方显式指定有序规则组列表（订阅 FilterGroups / 搜索多组 / 逗号分隔多组）：
	// 严格在 pool 范围内按用户指定顺序串联全部适用非前置规则组，绝不跳出 pool 回退全局 explicitAliasFallback。
	if explicitOrdered {
		var matched []*compiledProfile
		for _, cp := range pool {
			if cp.isPreFilter {
				continue
			}
			if mtype != "" && cp.mediaType != "" && !matchCompiledMediaType(cp.mediaType, mtype) {
				continue
			}
			if cat != "" && len(cp.categories) > 0 && !matchCompiledCategory(cp.categories, cat) {
				continue
			}
			matched = append(matched, cp)
		}
		if len(matched) > 0 {
			return preFilters, matched, nil
		}
		return preFilters, []*compiledProfile{defaultCompiledProfile}, nil
	}

	// 2b. 全局场景池已显式配置（SearchFilterRuleGroups / SubscribeFilterRuleGroups / BestVersionFilterRuleGroups）：
	// 按「分类匹配 > 媒体类型匹配 > 通用组」分级在 pool 内收集全部适用非前置组并按序串联，
	// 严禁跳出 pool 回退全局 snap.explicitAliasFallback。
	if explicitScene {
		if cat != "" {
			var catMatched []*compiledProfile
			for _, cp := range pool {
				if cp.isPreFilter {
					continue
				}
				if mtype != "" && cp.mediaType != "" && !matchCompiledMediaType(cp.mediaType, mtype) {
					continue
				}
				if matchCompiledCategory(cp.categories, cat) {
					catMatched = append(catMatched, cp)
				}
			}
			if len(catMatched) > 0 {
				return preFilters, catMatched, nil
			}
			var nameMatched []*compiledProfile
			for _, cp := range pool {
				if cp.isPreFilter {
					continue
				}
				if strings.EqualFold(cp.name, cat) {
					nameMatched = append(nameMatched, cp)
				}
			}
			if len(nameMatched) > 0 {
				return preFilters, nameMatched, nil
			}
		}

		if mtype != "" {
			normM := domain.NormalizeMediaType(string(mtype))
			var typeMatched []*compiledProfile
			for _, cp := range pool {
				if cp.isPreFilter {
					continue
				}
				if cp.mediaType == normM && len(cp.categories) == 0 {
					typeMatched = append(typeMatched, cp)
				}
			}
			if len(typeMatched) > 0 {
				return preFilters, typeMatched, nil
			}
		}

		var genericMatched []*compiledProfile
		for _, cp := range pool {
			if cp.isPreFilter {
				continue
			}
			if cp.mediaType != "" || len(cp.categories) > 0 {
				continue
			}
			genericMatched = append(genericMatched, cp)
		}
		if len(genericMatched) > 0 {
			return preFilters, genericMatched, nil
		}

		return preFilters, []*compiledProfile{defaultCompiledProfile}, nil
	}

	// 2c. 未配置场景且未传显式有序列表：沿用全局默认自动路由与 explicitAliasFallback 兜底
	if cat != "" {
		for _, cp := range pool {
			if cp.isPreFilter {
				continue
			}
			if mtype != "" && cp.mediaType != "" && !matchCompiledMediaType(cp.mediaType, mtype) {
				continue
			}
			if matchCompiledCategory(cp.categories, cat) {
				return preFilters, []*compiledProfile{cp}, nil
			}
		}
		for _, cp := range pool {
			if cp.isPreFilter {
				continue
			}
			if strings.EqualFold(cp.name, cat) {
				return preFilters, []*compiledProfile{cp}, nil
			}
		}
	}

	if mtype != "" {
		normM := domain.NormalizeMediaType(string(mtype))
		for _, cp := range pool {
			if cp.isPreFilter {
				continue
			}
			if cp.mediaType == normM && len(cp.categories) == 0 {
				return preFilters, []*compiledProfile{cp}, nil
			}
		}
	}

	if snap.explicitAliasFallback != nil {
		return preFilters, []*compiledProfile{snap.explicitAliasFallback}, nil
	}

	for _, cp := range pool {
		if cp.isPreFilter {
			continue
		}
		if cp.mediaType != "" || len(cp.categories) > 0 || cp.isSpecialized {
			continue
		}
		return preFilters, []*compiledProfile{cp}, nil
	}

	return preFilters, []*compiledProfile{defaultCompiledProfile}, nil
}

func (snap *engineSnapshot) orderedEnabledByNames(orderedNames []string) []*compiledProfile {
	if len(orderedNames) == 0 {
		return snap.orderedEnabled
	}
	out := make([]*compiledProfile, 0, len(orderedNames))
	seen := make(map[string]struct{}, len(orderedNames))
	for _, rawName := range orderedNames {
		name := strings.TrimSpace(rawName)
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		if cp, ok := snap.profiles[name]; ok {
			if cp.raw.Enabled {
				seen[name] = struct{}{}
				out = append(out, cp)
			}
			continue
		}
		if isBuiltinDefaultProfileAlias(name) {
			const builtinKey = "\x00builtin_default"
			if _, dup := seen[builtinKey]; !dup {
				seen[builtinKey] = struct{}{}
				out = append(out, defaultCompiledProfile)
			}
		}
	}
	return out
}

func matchCompiledMediaType(pType, target domain.MediaType) bool {
	if pType == "" {
		return true
	}
	if target == "" {
		return false
	}
	return pType == domain.NormalizeMediaType(string(target))
}

func matchCompiledCategory(categories []string, target string) bool {
	for _, cat := range categories {
		if strings.EqualFold(cat, target) {
			return true
		}
	}
	return false
}

// =========================================================================
// 热路径评估上下文（指针零拷贝 + 懒计算缓存，消除重复小写与正则扫描）
// =========================================================================

type filterEvalCtx struct {
	pm              *domain.ParsedMedia
	ti              *domain.TorrentInfo
	title           string
	desc            string
	cleanDesc       string
	combined        string
	combinedDone    bool
	scanText        string
	scanTextDone    bool
	titleBits       uint64
	titleExt        uint64
	resBits         uint64
	resExt          uint64
	bits            uint64
	ext             uint64
	dv              DVProfile
	normRes         string
	normResDone     bool
	upRT            string
	upRTDone        bool
	upVC            string
	upVCDone        bool
	lowCombined     string
	lowCombDone     bool
	patternText     string
	patternTextDone bool
	camTSChecked    bool
	camTSResult     bool
	webSrcChecked   bool
	webSrcResult    bool
	bdDiscChecked   bool
	bdDiscResult    bool
}

func labelHasPositiveDV(label string) (pos bool, neg bool) {
	if label == "" {
		return false, false
	}
	low := strings.ToLower(label)
	checkNeg := func(idx int) bool {
		return idx > 0 && reNegZHPrefix.MatchString(label[:idx])
	}
	for _, kw := range []string{"杜比视界", "杜比視界"} {
		if idx := strings.Index(label, kw); idx >= 0 {
			if checkNeg(idx) {
				return false, true
			}
			return true, false
		}
	}
	for _, pat := range []string{"dolby vision", "dolby.vision", "dolby-vision", "dolby_vision"} {
		if idx := strings.Index(low, pat); idx >= 0 {
			if checkNeg(idx) {
				return false, true
			}
			return true, false
		}
	}
	for i := 0; i < len(low); i++ {
		if i > 0 && isASCIIAlphaNumFilter(low[i-1]) {
			continue
		}
		if strings.HasPrefix(low[i:], "dovi") && (i+4 == len(low) || !isASCIIAlphaNumFilter(low[i+4])) {
			if checkNeg(i) {
				return false, true
			}
			return true, false
		}
		if strings.HasPrefix(low[i:], "dvp") && i+3 < len(low) && (low[i+3] == '5' || low[i+3] == '7' || low[i+3] == '8') &&
			(i+4 == len(low) || !isASCIIAlphaNumFilter(low[i+4])) {
			if checkNeg(i) {
				return false, true
			}
			return true, false
		}
		if strings.HasPrefix(low[i:], "dv") && (i+2 == len(low) || !isASCIIAlphaNumFilter(low[i+2])) {
			if checkNeg(i) {
				return false, true
			}
			return true, false
		}
	}
	if idx := strings.Index(label, "杜比"); idx >= 0 && checkNeg(idx) {
		return false, true
	}
	return false, false
}

func hasPMDVEvidence(pm *domain.ParsedMedia) bool {
	if pm == nil || pm.Negated.NoDV {
		return false
	}
	if pm.DVProfile != "" || strings.EqualFold(pm.DynamicRange, "DoVi") {
		return true
	}
	return hasBoundedTokenFold(pm.ResourceEffect, "dv") || hasBoundedTokenFold(pm.ResourceEffect, "dovi")
}

func buildFilterEvalCtx(pm *domain.ParsedMedia, ti *domain.TorrentInfo) filterEvalCtx {
	title := ti.Title
	if title == "" {
		title = pm.OrgString
	}
	desc := ti.Description
	if desc == "" {
		desc = pm.Subtitle
	}
	cleanDesc := sanitizeSubtitleForFeatureScan(desc)
	titleBits, titleExt := scanTokensExt(title)
	var descBits, descExt uint64
	if cleanDesc != "" {
		descBits, descExt = scanTokensExt(cleanDesc)
	}
	bits := titleBits | descBits
	ext := titleExt | descExt

	// 主标题已提取分辨率或 pm.ResourcePix 已确定主分辨率时，屏蔽副标题花絮/说明分辨率污染
	const resBitsMask = ft4K | ft1080P | ft720P | ft480P
	const resExtMask = ftExt1440P | ftExt540P | ftExt360P
	hasTitleRes := (titleBits&resBitsMask) != 0 || (titleExt&resExtMask) != 0
	hasPMRes := normalizeResolutionFast(pm.ResourcePix, 0, 0) != ""
	resBits := titleBits & resBitsMask
	resExt := titleExt & resExtMask
	if !hasTitleRes && !hasPMRes {
		resBits |= descBits & resBitsMask
		resExt |= descExt & resExtMask
	}

	ctx := filterEvalCtx{
		pm:        pm,
		ti:        ti,
		title:     title,
		desc:      desc,
		cleanDesc: cleanDesc,
		titleBits: titleBits,
		titleExt:  titleExt,
		resBits:   resBits,
		resExt:    resExt,
		bits:      bits,
		ext:       ext,
		dv:        DVNone,
	}

	// 站点标签 DV 融合（仅正向标签且检查否定标签）；94%+ 非 DV 种子跳过 joinTitleDesc 与 DV 判别
	if !pm.Negated.NoDV {
		dvNeg := pm.Negated
		dvBits := bits
		dvExt := ext
		labelPosDV := false
		var extraLabel string
		var extraLabels []string
		for _, lbl := range ti.Labels {
			pos, neg := labelHasPositiveDV(lbl)
			if neg {
				dvNeg.NoDV = true
				break
			}
			if pos {
				labelPosDV = true
				lb, le := scanTokensExt(lbl)
				dvBits |= lb | ftDV
				dvExt |= le
				if extraLabel == "" {
					extraLabel = lbl
				} else {
					if extraLabels == nil {
						extraLabels = []string{extraLabel, lbl}
					} else {
						extraLabels = append(extraLabels, lbl)
					}
				}
			}
		}
		if !dvNeg.NoDV {
			hasPMDV := !labelPosDV && (dvBits&(ftDV|ftDolbyWord|ftHasDolbyZH)) == 0 && hasPMDVEvidence(pm)
			if hasPMDV {
				dvBits |= ftDV
				extraLabel = "DV"
			}
			if (dvBits & (ftDV | ftDolbyWord | ftHasDolbyZH)) != 0 {
				dvScanText := ctx.getScanText()
				if len(extraLabels) > 0 {
					joined := strings.Join(extraLabels, " ")
					if dvScanText == "" {
						dvScanText = joined
					} else {
						dvScanText = dvScanText + " " + joined
					}
				} else if extraLabel != "" {
					if dvScanText == "" {
						dvScanText = extraLabel
					} else {
						dvScanText = dvScanText + " " + extraLabel
					}
				}
				ctx.dv = classifyDVProfileWithMeta(dvScanText, titleBits, titleExt, dvBits, dvExt, dvNeg)
			}
		}
	}

	return ctx
}

func (c *filterEvalCtx) getCombined() string {
	if !c.combinedDone {
		c.combinedDone = true
		c.combined = joinTitleDesc(c.title, c.desc)
		if c.cleanDesc == c.desc {
			c.scanText = c.combined
			c.scanTextDone = true
		}
	}
	return c.combined
}

func (c *filterEvalCtx) getScanText() string {
	if !c.scanTextDone {
		c.scanTextDone = true
		if c.cleanDesc == c.desc {
			c.scanText = c.getCombined()
		} else {
			c.scanText = joinTitleDesc(c.title, c.cleanDesc)
		}
	}
	return c.scanText
}

func (c *filterEvalCtx) getPatternText() string {
	if !c.patternTextDone {
		c.patternTextDone = true
		comb := c.getCombined()
		if c.ti == nil || len(c.ti.Labels) == 0 {
			c.patternText = comb
		} else if lbls := strings.TrimSpace(strings.Join(c.ti.Labels, " ")); lbls != "" {
			if comb == "" {
				c.patternText = lbls
			} else {
				c.patternText = comb + " " + lbls
			}
		} else {
			c.patternText = comb
		}
	}
	return c.patternText
}

func (c *filterEvalCtx) getHasNegZH() bool {
	return (c.bits & ftHasNegZH) != 0
}

func (c *filterEvalCtx) getUpRT() string {
	if !c.upRTDone {
		c.upRT = strings.ToUpper(c.pm.ResourceType)
		c.upRTDone = true
	}
	return c.upRT
}

func (c *filterEvalCtx) getUpVC() string {
	if !c.upVCDone {
		c.upVC = strings.ToUpper(c.pm.VideoEncode)
		c.upVCDone = true
	}
	return c.upVC
}

func (c *filterEvalCtx) getNormRes() string {
	if !c.normResDone {
		c.normRes = normalizeResolutionFast(c.pm.ResourcePix, c.resBits, c.resExt)
		c.normResDone = true
	}
	return c.normRes
}

func (c *filterEvalCtx) getLowCombined() string {
	if !c.lowCombDone {
		c.lowCombined = strings.ToLower(c.getCombined())
		c.lowCombDone = true
	}
	return c.lowCombined
}

func (c *filterEvalCtx) checkCamOrTS() bool {
	if !c.camTSChecked {
		c.camTSResult = isCamOrTelesyncSourceFast(c.getUpRT(), c.title, c.getCombined(), c.bits, c.ext)
		c.camTSChecked = true
	}
	return c.camTSResult
}

func (c *filterEvalCtx) isRemux() bool {
	if c.pm.Negated.NoRemux && (c.titleBits&ftRemux) == 0 {
		return false
	}
	return (c.bits&ftRemux) != 0 || strings.Contains(c.getUpRT(), "REMUX")
}

func (c *filterEvalCtx) isWebSource() bool {
	if !c.webSrcChecked {
		c.webSrcResult = (c.bits&(ftPureWebDL|ftWebRip)) != 0 ||
			((c.bits&ftWebWord) != 0 && reDVWebSource.MatchString(c.getScanText()))
		c.webSrcChecked = true
	}
	return c.webSrcResult
}

func (c *filterEvalCtx) isBlurayDisc() bool {
	if !c.bdDiscChecked {
		c.bdDiscResult = isBlurayDiscWithTitle(c.titleBits, c.titleExt, c.bits, c.ext, c.pm.Negated.NoRemux)
		c.bdDiscChecked = true
	}
	return c.bdDiscResult
}

func validateCompiledCustomRuleRefs(cp *compiledProfile, customRules map[string]*compiledCustomRule) error {
	if cp == nil {
		return nil
	}
	checkRule := func(layer, rid string) error {
		rule, ok := customRules[rid]
		if !ok {
			return fmt.Errorf("配置错误：规则组 %q 的 %s 引用了不存在的自定义规则 [%s]", cp.name, layer, rid)
		}
		if rule.configErr != nil {
			return fmt.Errorf("配置错误：规则组 %q 的 %s 自定义规则 [%s] 无效: %w", cp.name, layer, rid, rule.configErr)
		}
		return nil
	}
	for _, rid := range cp.l1.excludeRuleIDs {
		if err := checkRule("L1 排除规则", rid); err != nil {
			return err
		}
	}
	for _, rid := range cp.l1.includeRuleIDs {
		if err := checkRule("L1 必含规则", rid); err != nil {
			return err
		}
	}
	for tIdx := range cp.l2Tiers {
		for _, rid := range cp.l2Tiers[tIdx].customRuleIDs {
			if err := checkRule(fmt.Sprintf("L2 档位[%d]", tIdx+1), rid); err != nil {
				return err
			}
		}
	}
	for wIdx := range cp.l3Weights {
		if rid := cp.l3Weights[wIdx].linkedRuleID; rid != "" {
			if err := checkRule(fmt.Sprintf("L3 权重[%d]", wIdx+1), rid); err != nil {
				return err
			}
		}
	}
	return nil
}

func evaluateCompiledProfileChainWithErr(
	preFilters []*compiledProfile,
	primaries []*compiledProfile,
	parsed *domain.ParsedMedia,
	torrent *domain.TorrentInfo,
	customRules map[string]*compiledCustomRule,
) (domain.FilterDecision, error) {
	if len(primaries) == 0 {
		return evaluateCompiledChainWithErr(preFilters, defaultCompiledProfile, parsed, torrent, customRules)
	}
	if len(primaries) == 1 {
		return evaluateCompiledChainWithErr(preFilters, primaries[0], parsed, torrent, customRules)
	}

	pm := parsed
	if pm == nil {
		pm = &emptyParsedMedia
	}
	ti := torrent
	if ti == nil {
		ti = &emptyTorrentInfo
	}

	ctx := buildFilterEvalCtx(pm, ti)

	dec := domain.FilterDecision{
		TierCount: 1,
		Traces:    make([]domain.FilterTraceItem, 0, len(preFilters)+len(primaries)*3),
	}

	// 0. 公共前置门禁串联
	for _, pre := range preFilters {
		passed, rejectTrace, rejectReason, cfgErr := evaluateCompiledL1(&pre.l1, &ctx, customRules, true)
		if !passed {
			dec.Traces = append(dec.Traces, rejectTrace)
			dec.Passed = false
			dec.RejectReason = pre.l1.preRejectPrefix + rejectReason
			return dec, cfgErr
		}
		dec.Traces = append(dec.Traces, pre.l1.l1PrePassedTrace)
	}

	// 1. 按用户顺序串联全部适用非前置规则组（AND 串联过滤 + 字典序档位优先级组合 + L3 权重累加）
	const maxCombinedTiers = 10000
	combinedTierCount := 1
	combinedTierIdx := 0
	totalL3Score := 0
	var tierNames []string

	for _, profile := range primaries {
		if profile == nil {
			continue
		}
		groupPrefix := ""
		if strings.TrimSpace(profile.name) != "" {
			groupPrefix = "[" + profile.name + "] "
		}

		// L1 硬门槛
		l1Passed, l1RejectTrace, l1Reason, l1CfgErr := evaluateCompiledL1(&profile.l1, &ctx, customRules, false)
		if !l1Passed {
			if groupPrefix != "" && !strings.HasPrefix(l1RejectTrace.Label, "[") {
				l1RejectTrace.Label = groupPrefix + l1RejectTrace.Label
			}
			dec.Traces = append(dec.Traces, l1RejectTrace)
			dec.Passed = false
			dec.RejectReason = groupPrefix + l1Reason
			return dec, l1CfgErr
		}
		l1PassTrace := profile.l1.l1PassedTrace
		if groupPrefix != "" && !strings.HasPrefix(l1PassTrace.Label, "[") {
			l1PassTrace.Label = groupPrefix + l1PassTrace.Label
		}
		dec.Traces = append(dec.Traces, l1PassTrace)

		// L2 品质分档
		tierIdx := -1
		tierCount := profile.tierCount
		if tierCount < 1 {
			tierCount = 1
		}
		tierName := ""
		if len(profile.l2Tiers) == 0 {
			tierIdx = 0
			tierCount = 1
			dec.Traces = append(dec.Traces, domain.FilterTraceItem{
				Layer:  "L2",
				RuleID: "l2_tier_0",
				Label:  groupPrefix + "命中品质档位: 默认档",
				Passed: true,
			})
		} else {
			for idx := range profile.l2Tiers {
				tier := &profile.l2Tiers[idx]
				hit, cfgErr := matchCompiledL2Tier(tier, &ctx, customRules)
				if cfgErr != nil {
					dec.Passed = false
					dec.RejectReason = groupPrefix + cfgErr.Error()
					dec.Traces = append(dec.Traces, domain.FilterTraceItem{
						Layer:  "L2",
						RuleID: fmt.Sprintf("l2_tier_%d_config_err", idx),
						Label:  groupPrefix + "L2 档位配置错误: " + tier.tierName,
						Passed: false,
						Reason: cfgErr.Error(),
					})
					return dec, cfgErr
				}
				if hit {
					tierIdx = idx
					tierName = tier.tierName
					tr := tier.passTrace
					if groupPrefix != "" && !strings.HasPrefix(tr.Label, "[") {
						tr.Label = groupPrefix + tr.Label
					}
					dec.Traces = append(dec.Traces, tr)
					break
				}
			}
			if tierIdx < 0 {
				dec.Passed = false
				dec.RejectReason = groupPrefix + "未命中任何 L2 品质分档"
				dec.Traces = append(dec.Traces, domain.FilterTraceItem{
					Layer:  "L2",
					RuleID: "l2_no_tier",
					Label:  groupPrefix + "L2 品质分档",
					Passed: false,
					Reason: dec.RejectReason,
				})
				return dec, nil
			}
		}
		if tierName != "" {
			tierNames = append(tierNames, tierName)
		}
		if combinedTierCount <= maxCombinedTiers/tierCount {
			combinedTierIdx = combinedTierIdx*tierCount + tierIdx
			combinedTierCount *= tierCount
		}

		// L3 特征权重打分
		for i := range profile.l3Weights {
			w := &profile.l3Weights[i]
			matched := false
			var matchErr error
			customLabel := ""

			if w.linkedRuleID != "" {
				rule, ok := customRules[w.linkedRuleID]
				if !ok {
					reason := fmt.Sprintf("配置错误：引用了不存在的 L3 自定义规则 [%s]", w.linkedRuleID)
					dec.Traces = append(dec.Traces, domain.FilterTraceItem{
						Layer:  "L3",
						RuleID: w.ruleID,
						Label:  groupPrefix + w.label,
						Passed: false,
						Reason: reason,
					})
					dec.Passed = false
					dec.RejectReason = groupPrefix + reason
					return dec, fmt.Errorf("%s", reason)
				}
				if rule.configErr != nil {
					reason := fmt.Sprintf("配置错误：L3 自定义规则 [%s] 配置无效: %v", w.linkedRuleID, rule.configErr)
					dec.Traces = append(dec.Traces, domain.FilterTraceItem{
						Layer:  "L3",
						RuleID: w.ruleID,
						Label:  groupPrefix + w.label,
						Passed: false,
						Reason: reason,
					})
					dec.Passed = false
					dec.RejectReason = groupPrefix + reason
					return dec, fmt.Errorf("%s", reason)
				}
				matched, _ = matchCompiledCustomRule(rule, &ctx)
				if w.labelIsRulePrefix {
					customLabel = rule.label
				}
			} else if w.featureKind != l3FeatUnknown {
				matched = matchCompiledL3Feature(w, &ctx)
			} else if w.regexPat != nil {
				if w.regexPat.err != nil {
					matchErr = w.regexPat.err
				} else {
					matched, matchErr = w.regexPat.matcher.MatchString(ctx.getPatternText())
				}
			}

			if matchErr != nil {
				dec.Traces = append(dec.Traces, domain.FilterTraceItem{
					Layer:  "L3",
					RuleID: w.ruleID,
					Label:  groupPrefix + w.label,
					Delta:  0,
					Passed: false,
					Reason: "正则被安全守卫跳过: " + matchErr.Error(),
				})
				continue
			}
			if matched {
				totalL3Score += w.weight
				tr := w.passTrace
				if customLabel != "" {
					tr.Label = customLabel
				}
				if groupPrefix != "" && !strings.HasPrefix(tr.Label, "[") {
					tr.Label = groupPrefix + tr.Label
				}
				dec.Traces = append(dec.Traces, tr)
			}
		}
	}

	dec.Passed = true
	dec.TierCount = combinedTierCount
	dec.TierIndex = combinedTierIdx
	if len(tierNames) > 0 {
		dec.TierName = strings.Join(tierNames, " / ")
	} else {
		dec.TierName = "默认档"
	}
	dec.L3Score = totalL3Score
	dec.EncodedPriority = domain.EncodePriority(dec.TierCount, dec.TierIndex, dec.L3Score)
	dec.TotalScore = dec.EncodedPriority
	return dec, nil
}

func evaluateCompiledChain(
	preFilters []*compiledProfile,
	profile *compiledProfile,
	parsed *domain.ParsedMedia,
	torrent *domain.TorrentInfo,
	customRules map[string]*compiledCustomRule,
) domain.FilterDecision {
	dec, _ := evaluateCompiledChainWithErr(preFilters, profile, parsed, torrent, customRules)
	return dec
}

func evaluateCompiledChainWithErr(
	preFilters []*compiledProfile,
	profile *compiledProfile,
	parsed *domain.ParsedMedia,
	torrent *domain.TorrentInfo,
	customRules map[string]*compiledCustomRule,
) (domain.FilterDecision, error) {
	pm := parsed
	if pm == nil {
		pm = &emptyParsedMedia
	}
	ti := torrent
	if ti == nil {
		ti = &emptyTorrentInfo
	}

	ctx := buildFilterEvalCtx(pm, ti)

	dec := domain.FilterDecision{
		TierCount: profile.tierCount,
		Traces:    make([]domain.FilterTraceItem, 0, len(preFilters)+2+len(profile.l3Weights)),
	}

	// 0. 公共前置门禁串联
	for _, pre := range preFilters {
		passed, rejectTrace, rejectReason, cfgErr := evaluateCompiledL1(&pre.l1, &ctx, customRules, true)
		if !passed {
			dec.Traces = append(dec.Traces, rejectTrace)
			dec.Passed = false
			dec.RejectReason = pre.l1.preRejectPrefix + rejectReason
			return dec, cfgErr
		}
		dec.Traces = append(dec.Traces, pre.l1.l1PrePassedTrace)
	}

	// L1 主规则组硬门槛
	l1Passed, l1RejectTrace, l1Reason, l1CfgErr := evaluateCompiledL1(&profile.l1, &ctx, customRules, false)
	if !l1Passed {
		dec.Traces = append(dec.Traces, l1RejectTrace)
		dec.Passed = false
		dec.RejectReason = l1Reason
		return dec, l1CfgErr
	}
	dec.Traces = append(dec.Traces, profile.l1.l1PassedTrace)

	// L2 品质分档
	tierIdx := -1
	tierName := "默认档"
	if len(profile.l2Tiers) == 0 {
		tierIdx = 0
		dec.TierCount = 1
		dec.Traces = append(dec.Traces, domain.FilterTraceItem{
			Layer:  "L2",
			RuleID: "l2_tier_0",
			Label:  "命中品质档位: 默认档",
			Passed: true,
		})
	} else {
		for idx := range profile.l2Tiers {
			tier := &profile.l2Tiers[idx]
			hit, cfgErr := matchCompiledL2Tier(tier, &ctx, customRules)
			if cfgErr != nil {
				dec.Passed = false
				dec.RejectReason = cfgErr.Error()
				dec.Traces = append(dec.Traces, domain.FilterTraceItem{
					Layer:  "L2",
					RuleID: fmt.Sprintf("l2_tier_%d_config_err", idx),
					Label:  "L2 档位配置错误: " + tier.tierName,
					Passed: false,
					Reason: cfgErr.Error(),
				})
				return dec, cfgErr
			}
			if hit {
				tierIdx = idx
				tierName = tier.tierName
				dec.Traces = append(dec.Traces, tier.passTrace)
				break
			}
		}
		if tierIdx < 0 {
			dec.Passed = false
			dec.RejectReason = "未命中任何 L2 品质分档"
			dec.Traces = append(dec.Traces, domain.FilterTraceItem{
				Layer: "L2", RuleID: "l2_no_tier", Label: "L2 品质分档", Passed: false, Reason: dec.RejectReason,
			})
			return dec, nil
		}
	}
	dec.TierIndex = tierIdx
	dec.TierName = tierName

	// L3 特征权重打分器
	l3Score := 0
	for i := range profile.l3Weights {
		w := &profile.l3Weights[i]
		matched := false
		var matchErr error
		customLabel := ""

		if w.linkedRuleID != "" {
			rule, ok := customRules[w.linkedRuleID]
			if !ok {
				reason := fmt.Sprintf("配置错误：引用了不存在的 L3 自定义规则 [%s]", w.linkedRuleID)
				dec.Traces = append(dec.Traces, domain.FilterTraceItem{
					Layer:  "L3",
					RuleID: w.ruleID,
					Label:  w.label,
					Passed: false,
					Reason: reason,
				})
				dec.Passed = false
				dec.RejectReason = reason
				return dec, fmt.Errorf("%s", reason)
			}
			if rule.configErr != nil {
				reason := fmt.Sprintf("配置错误：L3 自定义规则 [%s] 配置无效: %v", w.linkedRuleID, rule.configErr)
				dec.Traces = append(dec.Traces, domain.FilterTraceItem{
					Layer:  "L3",
					RuleID: w.ruleID,
					Label:  w.label,
					Passed: false,
					Reason: reason,
				})
				dec.Passed = false
				dec.RejectReason = reason
				return dec, fmt.Errorf("%s", reason)
			}
			matched, _ = matchCompiledCustomRule(rule, &ctx)
			if w.labelIsRulePrefix {
				customLabel = rule.label
			}
		} else if w.featureKind != l3FeatUnknown {
			matched = matchCompiledL3Feature(w, &ctx)
		} else if w.regexPat != nil {
			if w.regexPat.err != nil {
				matchErr = w.regexPat.err
			} else {
				matched, matchErr = w.regexPat.matcher.MatchString(ctx.getPatternText())
			}
		}

		if matchErr != nil {
			dec.Traces = append(dec.Traces, domain.FilterTraceItem{
				Layer:  "L3",
				RuleID: w.ruleID,
				Label:  w.label,
				Delta:  0,
				Passed: false,
				Reason: "正则被安全守卫跳过: " + matchErr.Error(),
			})
			continue
		}
		if matched {
			l3Score += w.weight
			tr := w.passTrace
			if customLabel != "" {
				tr.Label = customLabel
			}
			dec.Traces = append(dec.Traces, tr)
		}
	}

	dec.Passed = true
	dec.L3Score = l3Score
	dec.EncodedPriority = domain.EncodePriority(dec.TierCount, dec.TierIndex, dec.L3Score)
	dec.TotalScore = dec.EncodedPriority
	return dec, nil
}

func evaluateCompiledL1(
	l1 *compiledL1Gates,
	ctx *filterEvalCtx,
	customRules map[string]*compiledCustomRule,
	isPre bool,
) (bool, domain.FilterTraceItem, string, error) {
	reject := func(ruleID, label, reason string) (bool, domain.FilterTraceItem, string, error) {
		lbl := label
		if isPre {
			lbl = l1.preLabelPrefix + label
		}
		return false, domain.FilterTraceItem{
			Layer:  "L1",
			RuleID: ruleID,
			Label:  lbl,
			Passed: false,
			Reason: reason,
		}, reason, nil
	}
	rejectCfg := func(ruleID, label, reason string) (bool, domain.FilterTraceItem, string, error) {
		lbl := label
		if isPre {
			lbl = l1.preLabelPrefix + label
		}
		return false, domain.FilterTraceItem{
			Layer:  "L1",
			RuleID: ruleID,
			Label:  lbl,
			Passed: false,
			Reason: reason,
		}, reason, fmt.Errorf("%s", reason)
	}

	if len(l1.blockedRes) > 0 {
		for i := range l1.blockedRes {
			tok := &l1.blockedRes[i]
			if matchCompiledResToken(ctx, tok) {
				return reject("l1_blocked_res", "分辨率黑名单", "命中禁用分辨率: "+tok.raw)
			}
		}
	}

	if len(l1.blockedSources) > 0 {
		for i := range l1.blockedSources {
			tok := &l1.blockedSources[i]
			if matchCompiledSourceToken(ctx, tok) {
				return reject("l1_blocked_source", "片源黑名单", "命中禁用片源: "+tok.raw)
			}
		}
	}

	if l1.blockDVP5 && ctx.dv == DVP5 {
		return reject("l1_block_dvp5", "排除杜比视界 P5", "识别为纯流媒体无 HDR 回退的 DVP5")
	}

	if l1.blockHitAndRun && ctx.ti.HitAndRun {
		return reject("l1_block_hr", "禁用 H&R", "种子标记为 H&R")
	}
	if l1.blockNoRepost && ((ctx.bits&ftHasNoRepost) != 0 || len(ctx.ti.Labels) > 0) && hasNoRepostMarker(ctx.ti.Labels, ctx.getCombined()) {
		return reject("l1_block_norepost", "禁用禁转", "种子标记为禁转/限转")
	}
	if l1.requireFreeleech && !isFreeleechPtr(ctx.ti) {
		return reject("l1_require_free", "仅限免费种", fmt.Sprintf("当前下载系数 %.2f，未满足免费门槛", ctx.ti.DownloadVolumeFactor))
	}
	if l1.maxDownloadFactor > 0 && ctx.ti.DownloadVolumeFactor > l1.maxDownloadFactor {
		return reject("l1_max_dl_factor", "促销系数门槛", fmt.Sprintf("下载系数 %.2f 超出上限 %.2f", ctx.ti.DownloadVolumeFactor, l1.maxDownloadFactor))
	}
	if l1.minSeeders > 0 && ctx.ti.Seeders < l1.minSeeders {
		return reject("l1_min_seeders", "最低做种数", fmt.Sprintf("当前做种数 %d 低于门槛 %d", ctx.ti.Seeders, l1.minSeeders))
	}

	if l1.requireChineseSub {
		if ctx.pm.Negated.NoChineseSub {
			return reject("l1_negated_cnsub", "必含中字（否定拦截）", "标题或副标题明确声明不含中文字幕")
		}
		if !hasChineseSubFeatureCtx(ctx) {
			return reject("l1_require_cnsub", "必含中字", "未检测到中文字幕特征")
		}
	}
	if l1.requireMandarin {
		if ctx.pm.Negated.NoMandarin {
			return reject("l1_negated_mandarin", "必含国语（否定拦截）", "标题或副标题明确声明不含国语配音")
		}
		if !hasMandarinFeaturePtr(ctx.pm, ctx.ti, ctx.getCombined(), ctx.bits) {
			return reject("l1_require_mandarin", "必含国语", "未检测到国语配音特征")
		}
	}

	if !isPre && ctx.pm.ContentVariant != domain.VariantMain {
		if !l1.allowAllVariants && !isVariantAllowedCompiled(string(ctx.pm.ContentVariant), l1.allowVariants) {
			return reject("l1_variant_guard", "内容变体护栏", "拦截衍生内容变体 ["+string(ctx.pm.ContentVariant)+"]（未在允许列表中）")
		}
	}

	if (l1.minSizeGBPerEpisode > 0 || l1.maxSizeGBPerEpisode > 0) && ctx.ti.Size > 0 {
		epCount := ctx.pm.EffectiveEpisodeCount()
		gbPerEp := float64(ctx.ti.Size) / bytesPerGiB / float64(epCount)
		if l1.minSizeGBPerEpisode > 0 && gbPerEp < l1.minSizeGBPerEpisode {
			return reject("l1_min_size", "单集体积下限", fmt.Sprintf("单集等效 %.2f GB/集（%d 集）低于下限 %.2f GB/集", gbPerEp, epCount, l1.minSizeGBPerEpisode))
		}
		if l1.maxSizeGBPerEpisode > 0 && gbPerEp > l1.maxSizeGBPerEpisode {
			return reject("l1_max_size", "单集体积上限", fmt.Sprintf("单集等效 %.2f GB/集（%d 集）超出上限 %.2f GB/集", gbPerEp, epCount, l1.maxSizeGBPerEpisode))
		}
	}

	for i := range l1.excludePatterns {
		pat := &l1.excludePatterns[i]
		if pat.err != nil {
			return reject("l1_exclude_regex_invalid", "排除正则安全拦截", pat.err.Error())
		}
		matched, err := pat.matcher.MatchString(ctx.getPatternText())
		if err != nil {
			return reject("l1_exclude_regex_invalid", "排除正则安全拦截", err.Error())
		}
		if matched {
			return reject("l1_exclude_regex", "排除正则命中", "命中 L1 排除正则: "+pat.raw)
		}
	}
	for i := range l1.includePatterns {
		pat := &l1.includePatterns[i]
		if pat.err != nil {
			return reject("l1_include_regex_invalid", "必含正则安全拦截", pat.err.Error())
		}
		matched, err := pat.matcher.MatchString(ctx.getPatternText())
		if err != nil {
			return reject("l1_include_regex_invalid", "必含正则安全拦截", err.Error())
		}
		if !matched {
			return reject("l1_include_regex", "必含正则未命中", "未命中 L1 必含正则: "+pat.raw)
		}
	}

	for _, rid := range l1.excludeRuleIDs {
		rule, ok := customRules[rid]
		if !ok {
			return rejectCfg("l1_missing_exclude_rule_"+rid, "排除自定义规则缺失", "配置错误：引用了不存在的 L1 排除规则 ["+rid+"]")
		}
		if rule.configErr != nil {
			return rejectCfg("l1_invalid_exclude_rule_"+rid, "排除自定义规则无效", "配置错误：L1 排除规则 ["+rule.label+"] 无效: "+rule.configErr.Error())
		}
		if matchesExcludeCompiledCustomRule(rule, ctx) {
			return reject("l1_exclude_rule_"+rid, "自定义规则排除", "命中排除规则 ["+rule.label+"]")
		}
	}
	for _, rid := range l1.includeRuleIDs {
		rule, ok := customRules[rid]
		if !ok {
			return rejectCfg("l1_missing_include_rule_"+rid, "必含自定义规则缺失", "配置错误：引用了不存在的 L1 必含规则 ["+rid+"]")
		}
		if rule.configErr != nil {
			return rejectCfg("l1_invalid_include_rule_"+rid, "必含自定义规则无效", "配置错误：L1 必含规则 ["+rule.label+"] 无效: "+rule.configErr.Error())
		}
		if hit, why := matchCompiledCustomRule(rule, ctx); !hit {
			reason := "未命中必含自定义规则 [" + rule.label + "]"
			if why != "" {
				reason += "（" + why + "）"
			}
			return reject("l1_include_rule_"+rid, "自定义规则必含门槛", reason)
		}
	}

	return true, domain.FilterTraceItem{}, "", nil
}

func matchCompiledL2Tier(tier *compiledL2Tier, ctx *filterEvalCtx, customRules map[string]*compiledCustomRule) (bool, error) {
	if len(tier.resolutions) > 0 {
		hit := false
		for i := range tier.resolutions {
			if matchCompiledResToken(ctx, &tier.resolutions[i]) {
				hit = true
				break
			}
		}
		if !hit {
			return false, nil
		}
	}
	if len(tier.sources) > 0 {
		hit := false
		for i := range tier.sources {
			if matchCompiledSourceToken(ctx, &tier.sources[i]) {
				hit = true
				break
			}
		}
		if !hit {
			return false, nil
		}
	}
	if len(tier.videoCodecs) > 0 {
		hit := false
		for i := range tier.videoCodecs {
			if matchCompiledCodecToken(ctx, &tier.videoCodecs[i]) {
				hit = true
				break
			}
		}
		if !hit {
			return false, nil
		}
	}
	if len(tier.dynamic) > 0 {
		hit := false
		for _, d := range tier.dynamic {
			if matchCompiledDynamicToken(ctx, d) {
				hit = true
				break
			}
		}
		if !hit {
			return false, nil
		}
	}
	for _, rid := range tier.customRuleIDs {
		rule, ok := customRules[rid]
		if !ok {
			return false, fmt.Errorf("配置错误：L2 档位 %q 引用了不存在的自定义规则 [%s]", tier.tierName, rid)
		}
		if rule.configErr != nil {
			return false, fmt.Errorf("配置错误：L2 档位 %q 自定义规则 [%s] 无效: %w", tier.tierName, rid, rule.configErr)
		}
		if hit, _ := matchCompiledCustomRule(rule, ctx); !hit {
			return false, nil
		}
	}
	if tier.matchRegex != nil {
		if tier.matchRegex.err != nil {
			return false, nil
		}
		ok, err := tier.matchRegex.matcher.MatchString(ctx.getPatternText())
		if err != nil || !ok {
			return false, nil
		}
	}
	return true, nil
}

func matchCompiledResToken(ctx *filterEvalCtx, tok *compiledResToken) bool {
	norm := ctx.getNormRes()
	switch tok.kind {
	case res4K:
		return norm == "2160p" || (ctx.resBits&ft4K) != 0
	case res1440P:
		return norm == "1440p" || (ctx.resExt&ftExt1440P) != 0
	case res1080P:
		return norm == "1080p" || (ctx.resBits&ft1080P) != 0
	case res720P:
		return norm == "720p" || (ctx.resBits&ft720P) != 0
	case res540P:
		return norm == "540p" || (ctx.resExt&ftExt540P) != 0
	case res480P:
		return norm == "480p" || (ctx.resBits&ft480P) != 0
	case res360P:
		return norm == "360p" || (ctx.resExt&ftExt360P) != 0
	default:
		return strings.EqualFold(norm, tok.lower)
	}
}

func hasBlurayAV1Encode(bits, ext uint64) bool {
	return (bits&ftBluRay) != 0 && (bits&ftAV1) != 0 && !isExplicitBDDisc(bits, ext)
}

func isBDRipSource(ctx *filterEvalCtx) bool {
	bits := ctx.bits
	ext := ctx.ext
	if ctx.isRemux() || ctx.isWebSource() || (bits&(ftHDTV|ftDVD|ftCAMStrict)) != 0 ||
		(ext&(ftExtHDDVD|ftExtTVRip|ftExtHDRip)) != 0 || ctx.checkCamOrTS() || ctx.isBlurayDisc() {
		return false
	}
	upRT := ctx.getUpRT()
	if (!ctx.pm.Negated.NoRemux || (ctx.titleBits&ftRemux) != 0) && strings.Contains(upRT, "REMUX") {
		return false
	}
	if strings.Contains(upRT, "WEB") || strings.Contains(upRT, "HDTV") || strings.Contains(upRT, "DVD") ||
		strings.Contains(upRT, "TVRIP") || strings.Contains(upRT, "HDRIP") {
		return false
	}
	return (bits&(ftBDRipAll|ftBluRay)) != 0 ||
		((bits&ftUHD) != 0 && (bits&ftBDEncode) != 0) ||
		(bits&ftMa10pHint) != 0 ||
		hasBlurayAV1Encode(bits, ext) ||
		strings.Contains(upRT, "BDRIP") || strings.Contains(upRT, "BLURAY")
}

func matchPureWebDL(ctx *filterEvalCtx) bool {
	if (ctx.titleBits&ftPureWebDL) != 0 && (ctx.titleBits&ftWebRip) == 0 && !ctx.isRemux() &&
		(ctx.titleBits&(ftBluRay|ftBDRipAll|ftHDTV|ftDVD)) == 0 &&
		(ctx.titleExt&(ftExtHDDVD|ftExtTVRip|ftExtHDRip)) == 0 {
		return true
	}
	if (ctx.bits&ftWebRip) != 0 || ctx.isRemux() {
		return false
	}
	if (ctx.titleBits&(ftBluRay|ftBDRipAll|ftHDTV|ftDVD)) != 0 ||
		(ctx.titleExt&(ftExtHDDVD|ftExtTVRip|ftExtHDRip)) != 0 {
		return false
	}
	if (ctx.bits & ftPureWebDL) != 0 {
		return true
	}
	// Scene 裸 WEB + H264/H265 不得混入 PUREWEBDL
	if (ctx.titleBits&ftWebWord) != 0 && (ctx.titleBits&ftPureWebDL) == 0 {
		return false
	}
	if ctx.title == "" {
		upRT := ctx.getUpRT()
		if strings.Contains(upRT, "WEBRIP") {
			return false
		}
		return strings.Contains(upRT, "WEB-DL") || strings.Contains(upRT, "WEBDL")
	}
	return false
}

func matchWebDLOrRip(ctx *filterEvalCtx) bool {
	if ctx.isRemux() {
		return false
	}
	if (ctx.titleBits&(ftBluRay|ftBDRipAll|ftHDTV|ftDVD)) != 0 ||
		(ctx.titleExt&(ftExtHDDVD|ftExtTVRip|ftExtHDRip)) != 0 {
		if (ctx.titleBits & (ftPureWebDL | ftWebRip | ftWebWord)) == 0 {
			return false
		}
	}
	if (ctx.bits&(ftPureWebDL|ftWebRip)) != 0 || ((ctx.bits&ftWebWord) != 0 && ctx.isWebSource()) {
		return true
	}
	return strings.Contains(ctx.getUpRT(), "WEB") && (ctx.bits&ftCAMStrict) == 0
}

func matchCompiledSourceToken(ctx *filterEvalCtx, tok *compiledSourceToken) bool {
	bits := ctx.bits
	ext := ctx.ext
	tBits := ctx.titleBits
	tExt := ctx.titleExt
	switch tok.kind {
	case srcBluDisc:
		return ctx.isBlurayDisc()
	case srcBluRay:
		if ctx.isRemux() {
			return false
		}
		if (tBits&(ftPureWebDL|ftWebRip|ftHDTV|ftDVD)) != 0 || (tExt&(ftExtHDDVD|ftExtTVRip|ftExtHDRip)) != 0 {
			if (tBits & ftBluRay) == 0 {
				return false
			}
		}
		return (bits&ftBluRay) != 0 || strings.Contains(ctx.getUpRT(), "BLURAY")
	case srcRemux:
		return ctx.isRemux()
	case srcPureWebDL:
		return matchPureWebDL(ctx)
	case srcWebDL:
		return matchWebDLOrRip(ctx)
	case srcBDRip:
		return isBDRipSource(ctx)
	case srcHDTV:
		if (tBits&(ftBluRay|ftRemux|ftBDRipAll|ftPureWebDL|ftWebRip|ftDVD)) != 0 ||
			(tExt&(ftExtHDDVD|ftExtTVRip|ftExtHDRip)) != 0 {
			if (tBits & ftHDTV) == 0 {
				return false
			}
		}
		return (bits&ftHDTV) != 0 || strings.Contains(ctx.getUpRT(), "HDTV")
	case srcCamTS:
		return ctx.checkCamOrTS()
	case srcDVDDisc:
		if (tBits&(ftBluRay|ftRemux|ftBDRipAll|ftPureWebDL|ftWebRip|ftHDTV)) != 0 && (tExt&ftExtDVDDisc) == 0 {
			return false
		}
		upRT := ctx.getUpRT()
		if (ext&ftExtHDDVD) != 0 && (ext&ftExtDVDDisc) == 0 {
			return false
		}
		return (ext&ftExtDVDDisc) != 0 || upRT == "DVD" || upRT == "DVD5" || upRT == "DVD9" || upRT == "VIDEO_TS"
	case srcDVDRip:
		if (tBits&(ftBluRay|ftRemux|ftBDRipAll|ftPureWebDL|ftWebRip|ftHDTV)) != 0 && (tExt&ftExtDVDRip) == 0 {
			return false
		}
		upRT := ctx.getUpRT()
		return (ext&ftExtDVDRip) != 0 || upRT == "DVDRIP" || upRT == "DVD-RIP" || upRT == "VCD" || upRT == "SVCD"
	case srcHDDVD:
		upRT := ctx.getUpRT()
		return (ext&ftExtHDDVD) != 0 || upRT == "HDDVD" || upRT == "HD-DVD"
	case srcTVRip:
		upRT := ctx.getUpRT()
		return (ext&ftExtTVRip) != 0 || upRT == "TVRIP" || upRT == "TV-RIP" || upRT == "HDTVRIP" ||
			upRT == "PDTV" || upRT == "DSR" || upRT == "SATRIP" || upRT == "DVBRIP"
	case srcHDRip:
		upRT := ctx.getUpRT()
		return (ext&ftExtHDRip) != 0 || upRT == "HDRIP" || upRT == "HD-RIP"
	case srcEncode:
		if (bits&ftBDEncode) == 0 && !hasBlurayAV1Encode(bits, ext) {
			return false
		}
		upRT := ctx.getUpRT()
		if strings.Contains(upRT, "WEB") || strings.Contains(upRT, "HDTV") || strings.Contains(upRT, "DVD") ||
			strings.Contains(upRT, "TVRIP") || strings.Contains(upRT, "HDRIP") {
			return false
		}
		return !ctx.isRemux() && !ctx.isWebSource() &&
			(bits&(ftWebWord|ftHDTV|ftDVD|ftCAMStrict)) == 0 &&
			(ext&(ftExtHDDVD|ftExtTVRip|ftExtHDRip)) == 0 &&
			!ctx.checkCamOrTS() && !ctx.isBlurayDisc()
	default:
		return strings.Contains(ctx.getUpRT(), tok.upper)
	}
}

func matchCompiledCodecToken(ctx *filterEvalCtx, tok *compiledCodecToken) bool {
	switch tok.kind {
	case codecH265:
		return (ctx.bits&ftH265) != 0 || strings.Contains(ctx.getUpVC(), "265") || strings.Contains(ctx.getUpVC(), "HEVC")
	case codecH264:
		return (ctx.bits&ftH264) != 0 || strings.Contains(ctx.getUpVC(), "264") || strings.Contains(ctx.getUpVC(), "AVC")
	case codecAV1:
		return (ctx.bits&ftAV1) != 0 || strings.Contains(ctx.getUpVC(), "AV1")
	case codecVP9:
		return (ctx.ext&ftExtVP9) != 0 || strings.Contains(ctx.getUpVC(), "VP9")
	default:
		return strings.Contains(ctx.getUpVC(), tok.upper)
	}
}

func matchHDR10PBit(ctx *filterEvalCtx) bool {
	if ctx.pm.Negated.NoHDR {
		return false
	}
	if (ctx.bits & ftHDR10Plus) == 0 {
		return false
	}
	if !ctx.getHasNegZH() {
		return true
	}
	return hasPositiveMatchWithNegFlag(ctx.scanText, reFilterHDR10Plus, true)
}

func matchHDRVividBit(ctx *filterEvalCtx) bool {
	if ctx.pm.Negated.NoHDR {
		return false
	}
	if strings.EqualFold(ctx.pm.DynamicRange, "HDRVivid") {
		return true
	}
	if (ctx.bits & (ftHDRVivid | ftVivid)) == 0 {
		return false
	}
	if !ctx.getHasNegZH() && (ctx.bits&ftHDRVivid) != 0 {
		return true
	}
	return hasPositiveMatchWithNegFlag(ctx.scanText, reFilterHDRVivid, ctx.getHasNegZH())
}

func matchHDRBit(ctx *filterEvalCtx) bool {
	if ctx.pm.Negated.NoHDR {
		return false
	}
	const hdrDirect = ftHDR10Plus | ftHDR10 | ftHDR | ftHDRVivid
	if !ctx.getHasNegZH() {
		if (ctx.bits & hdrDirect) != 0 {
			return true
		}
		if (ctx.bits & ftVivid) != 0 {
			return reFilterHDR.MatchString(ctx.scanText)
		}
		return false
	}
	if (ctx.bits & (hdrDirect | ftVivid)) == 0 {
		return false
	}
	return hasPositiveMatchWithNegFlag(ctx.scanText, reFilterHDR, true)
}

func matchHLGBit(ctx *filterEvalCtx) bool {
	if ctx.pm.Negated.NoHDR || (ctx.bits&ftHLG) == 0 {
		return false
	}
	if !ctx.getHasNegZH() {
		return true
	}
	return hasPositiveMatchWithNegFlag(ctx.scanText, reFilterHLG, true)
}

func matchCompiledDynamicToken(ctx *filterEvalCtx, kind dynamicTokenKind) bool {
	switch kind {
	case dynDVP8:
		return ctx.dv == DVP8
	case dynDVP7:
		return ctx.dv == DVP7
	case dynDVP5:
		return ctx.dv == DVP5
	case dynDolby:
		return ctx.dv.IsDolby()
	case dynHDR10P:
		return matchHDR10PBit(ctx)
	case dynHDRVivid:
		return matchHDRVividBit(ctx)
	case dynEDR:
		return (ctx.bits&ftEDR) != 0 || strings.EqualFold(ctx.pm.DynamicRange, "EDR") || containsFold(ctx.pm.ResourceEffect, "edr")
	case dynHDR:
		return matchHDRBit(ctx)
	case dynHLG:
		return matchHLGBit(ctx)
	case dynSDR:
		if ctx.dv.IsDolby() {
			return false
		}
		if matchHDRBit(ctx) || matchHDR10PBit(ctx) || matchHDRVividBit(ctx) || matchHLGBit(ctx) {
			return false
		}
		return true
	default:
		return false
	}
}

func matchCompiledL3Feature(w *compiledL3Weight, ctx *filterEvalCtx) bool {
	switch w.featureKind {
	case l3FeatTeam:
		for i := range w.teamTerms {
			t := &w.teamTerms[i]
			if strings.EqualFold(ctx.pm.ResourceTeam, t.raw) {
				return true
			}
			if ctx.pm.ReleaseGroupSource != "" && containsFold(ctx.pm.ReleaseGroupSource, t.lower) &&
				containsTeamTokenWithBoundaries(strings.ToLower(ctx.pm.ReleaseGroupSource), t.lower) {
				return true
			}
			if containsFold(ctx.getCombined(), t.lower) {
				low := ctx.getLowCombined()
				if containsTeamPatWithRightBoundary(low, t.dashPat) ||
					containsTeamPatWithRightBoundary(low, t.atPat) ||
					strings.Contains(low, t.brkPat) ||
					strings.Contains(low, t.cnBrkPat) {
					return true
				}
			}
		}
		return false
	case l3FeatSeedersGE:
		return ctx.ti.Seeders >= w.minSeeders
	case l3FeatDVP8:
		return ctx.dv == DVP8
	case l3FeatDVP7:
		return ctx.dv == DVP7
	case l3FeatDVP5:
		return ctx.dv == DVP5
	case l3FeatDolby:
		return ctx.dv.IsDolby()
	case l3FeatHDR10P:
		return matchHDR10PBit(ctx)
	case l3FeatHDRVivid:
		return matchHDRVividBit(ctx)
	case l3FeatEDR:
		return (ctx.bits&ftEDR) != 0 || strings.EqualFold(ctx.pm.DynamicRange, "EDR") || containsFold(ctx.pm.ResourceEffect, "edr")
	case l3FeatHDR:
		return matchHDRBit(ctx)
	case l3FeatHLG:
		return matchHLGBit(ctx)
	case l3FeatSDR:
		if ctx.dv.IsDolby() || matchHDRBit(ctx) || matchHDR10PBit(ctx) || matchHDRVividBit(ctx) || matchHLGBit(ctx) {
			return false
		}
		return (ctx.bits & ftSDR) != 0
	case l3FeatChineseSub:
		return !ctx.pm.Negated.NoChineseSub && hasChineseSubFeatureCtx(ctx)
	case l3FeatEffectSub:
		return !ctx.pm.Negated.NoEffectSub && hasEffectSubFeaturePtr(ctx.pm, ctx.ti, ctx.getCombined(), ctx.bits)
	case l3FeatMandarin:
		return !ctx.pm.Negated.NoMandarin && hasMandarinFeaturePtr(ctx.pm, ctx.ti, ctx.getCombined(), ctx.bits)
	case l3FeatCantonese:
		return !ctx.pm.Negated.NoCantonese && hasCantoneseFeaturePtr(ctx.pm, ctx.ti, ctx.getCombined(), ctx.bits)
	case l3FeatAtmos:
		if ctx.pm.Negated.NoAtmos {
			return false
		}
		if hasTag(ctx.pm.AudioTags, "Atmos") {
			return true
		}
		if !ctx.getHasNegZH() {
			if (ctx.bits & (ftAtmos | ftDDPA)) != 0 {
				return true
			}
			return (ctx.bits&ftHasDolbyZH) != 0 && reFilterAtmos.MatchString(ctx.getCombined())
		}
		return (ctx.bits&(ftAtmos|ftDDPA|ftHasDolbyZH)) != 0 && hasPositiveMatchWithNegFlag(ctx.getCombined(), reFilterAtmos, true)
	case l3FeatTrueHD:
		if hasTag(ctx.pm.AudioTags, "TrueHD") {
			return true
		}
		if (ctx.bits & ftTrueHD) == 0 {
			return false
		}
		if !ctx.getHasNegZH() {
			return true
		}
		return hasPositiveMatchWithNegFlag(ctx.getCombined(), reFilterTrueHD, true)
	case l3FeatDTSHD:
		if hasTag(ctx.pm.AudioTags, "DTS-HD") {
			return true
		}
		return (ctx.bits&ftDTSPrefix) != 0 && hasPositiveMatchWithNegFlag(ctx.getCombined(), reFilterDTSHD, ctx.getHasNegZH())
	case l3FeatFLAC:
		if hasTag(ctx.pm.AudioTags, "FLAC") {
			return true
		}
		if (ctx.bits & ftFLAC) == 0 {
			return false
		}
		if !ctx.getHasNegZH() {
			return true
		}
		return hasPositiveMatchWithNegFlag(ctx.getCombined(), reFilterFLAC, true)
	case l3FeatAV1:
		return (ctx.bits&ftAV1) != 0 || strings.Contains(ctx.getUpVC(), "AV1")
	case l3FeatFreeleech:
		return isFreeleechPtr(ctx.ti)
	case l3FeatOfficial:
		return hasOfficialLabel(ctx.ti.Labels)
	case l3FeatDIY:
		if ctx.pm.Negated.NoDIY {
			return false
		}
		if containsFold(ctx.pm.ResourceType, "diy") {
			return true
		}
		if (ctx.bits & ftDIY) == 0 {
			return false
		}
		if !ctx.getHasNegZH() {
			return true
		}
		return hasPositiveMatchWithNegFlag(ctx.getCombined(), reFilterDIY, true)
	case l3FeatRemux:
		return ctx.isRemux()
	case l3FeatBluRay:
		return (ctx.bits&ftBluRay) != 0 || strings.Contains(ctx.getUpRT(), "BLURAY")
	case l3FeatBDRip:
		return isBDRipSource(ctx)
	case l3FeatPureWebDL:
		return matchPureWebDL(ctx)
	case l3FeatWebDL:
		return matchWebDLOrRip(ctx)
	case l3FeatHQ:
		return (ctx.bits&(ftHQ|ftEDR|ftHasNonASCII)) != 0 && reFilterHQ.MatchString(ctx.getCombined())
	case l3FeatHighAudio:
		return (ctx.bits&ftHighAudioHint) != 0 && reFilterHighAudio.MatchString(ctx.getCombined())
	case l3FeatComplete:
		return matchCompleteFeature(ctx)
	case l3Feat4K:
		return ctx.getNormRes() == "2160p" || (ctx.resBits&ft4K) != 0
	case l3Feat1080P:
		return ctx.getNormRes() == "1080p" || (ctx.resBits&ft1080P) != 0
	case l3FeatH265:
		return (ctx.bits&ftH265) != 0 || strings.Contains(ctx.getUpVC(), "265") || strings.Contains(ctx.getUpVC(), "HEVC")
	case l3FeatH264:
		return (ctx.bits&ftH264) != 0 || strings.Contains(ctx.getUpVC(), "264") || strings.Contains(ctx.getUpVC(), "AVC")
	case l3Feat60FPS:
		return (ctx.pm.FPS != nil && *ctx.pm.FPS >= 60) || (ctx.bits&ft60FPS) != 0 || ((ctx.bits&ftHasNonASCII) != 0 && containsFold(ctx.getCombined(), "60") && reFilter60FPS.MatchString(ctx.getCombined()))
	case l3Feat3D:
		return (ctx.bits & ft3D) != 0
	default:
		return false
	}
}

func matchesExcludeCompiledCustomRule(rule *compiledCustomRule, ctx *filterEvalCtx) bool {
	if rule.excludeOnly && rule.excludeRe != nil {
		if rule.excludeRe.err != nil {
			return false
		}
		hit, err := rule.excludeRe.matcher.MatchString(ctx.getPatternText())
		return err == nil && hit
	}
	hit, _ := matchCompiledCustomRule(rule, ctx)
	return hit
}

func matchCompiledCustomRule(rule *compiledCustomRule, ctx *filterEvalCtx) (bool, string) {
	if rule.configErr != nil {
		return false, "配置错误: " + rule.configErr.Error()
	}
	if rule.includeRe != nil {
		if rule.includeRe.err != nil {
			return false, "包含正则无效"
		}
		ok, err := rule.includeRe.matcher.MatchString(ctx.getPatternText())
		if err != nil {
			return false, "包含正则无效"
		}
		if !ok {
			return false, "未命中包含表达式"
		}
	}
	if rule.excludeRe != nil {
		if rule.excludeRe.err != nil {
			return false, "排除正则无效"
		}
		if hit, err := rule.excludeRe.matcher.MatchString(ctx.getPatternText()); err != nil {
			return false, "排除正则无效"
		} else if hit {
			return false, "命中排除表达式"
		}
	}
	if rule.hasSizeRange && ctx.ti.Size > 0 {
		epCount := ctx.pm.EffectiveEpisodeCount()
		gb := float64(ctx.ti.Size) / bytesPerGiB / float64(epCount)
		if rule.minGB > 0 {
			if rule.minExclusive {
				if gb <= rule.minGB {
					return false, fmt.Sprintf("单集体积 %.2f GB 不大于 %.2f GB", gb, rule.minGB)
				}
			} else if gb < rule.minGB {
				return false, fmt.Sprintf("单集体积 %.2f GB 低于 %.2f GB", gb, rule.minGB)
			}
		}
		if rule.maxGB > 0 {
			if rule.maxExclusive {
				if gb >= rule.maxGB {
					return false, fmt.Sprintf("单集体积 %.2f GB 不小于 %.2f GB", gb, rule.maxGB)
				}
			} else if gb > rule.maxGB {
				return false, fmt.Sprintf("单集体积 %.2f GB 超出 %.2f GB", gb, rule.maxGB)
			}
		}
	}
	if rule.minSeeders > 0 && ctx.ti.Seeders < rule.minSeeders {
		return false, fmt.Sprintf("做种数 %d 低于 %d", ctx.ti.Seeders, rule.minSeeders)
	}
	return true, ""
}

// =========================================================================
// 零分配 ASCII 词元与字面量快检辅助（100% 等价原 reFilter* 正则语义）
// =========================================================================

func normalizeResolutionFast(pix string, bits, ext uint64) string {
	switch strings.TrimSpace(pix) {
	case "2160p", "2160P", "4k", "4K", "4320p", "4320P", "8k", "8K":
		return "2160p"
	case "1440p", "1440P", "1440i", "1440I", "2560x1440":
		return "1440p"
	case "1080p", "1080P", "1080i", "1080I":
		return "1080p"
	case "720p", "720P", "720i", "720I":
		return "720p"
	case "540p", "540P", "540i", "540I":
		return "540p"
	case "480p", "480P", "576p", "576P", "480i", "480I", "576i", "576I":
		return "480p"
	case "360p", "360P", "360i", "360I":
		return "360p"
	}
	switch {
	case (bits & ft4K) != 0:
		return "2160p"
	case (ext & ftExt1440P) != 0:
		return "1440p"
	case (bits & ft1080P) != 0:
		return "1080p"
	case (bits & ft720P) != 0:
		return "720p"
	case (ext & ftExt540P) != 0:
		return "540p"
	case (bits & ft480P) != 0:
		return "480p"
	case (ext & ftExt360P) != 0:
		return "360p"
	default:
		return ""
	}
}

func isBlurayDiscFast(combined string, bits uint64) bool {
	_, ext := scanTokensExt(combined)
	return isBlurayDiscWithTitle(bits, ext, bits, ext, false)
}

func isBlurayDiscWithTitle(titleBits, titleExt, bits, ext uint64, noRemux bool) bool {
	// 1. 主标题明确属于非原盘互斥片源时直接排除
	if (titleBits&(ftRemux|ftBDRipAll|ftPureWebDL|ftWebRip|ftHDTV|ftDVD)) != 0 ||
		(titleExt&(ftExtHDDVD|ftExtTVRip|ftExtHDRip)) != 0 {
		return false
	}
	// 2. 主标题明确包含强原盘介质标识（BDMV/BD25/BD50/BD66/BD100 或 BluRay+ISO）且主标题非重编码时，
	//    优先判定为原盘，绝不被副标题杂词短路穿透
	if (titleBits&ftBDEncode) == 0 && !hasBlurayAV1Encode(titleBits, titleExt) && isExplicitBDDisc(titleBits, titleExt) {
		return true
	}
	// 3. 合并位图的互斥排除（尊重 Negated.NoRemux，且排除 BluRay+AV1 重编码与 HDDVD/TVRip/HDRip）
	hasRemux := (titleBits&ftRemux) != 0 || (!noRemux && (bits&ftRemux) != 0)
	if hasRemux || (bits&(ftBDEncode|ftBDRipAll|ftPureWebDL|ftWebRip|ftHDTV|ftDVD)) != 0 ||
		(ext&(ftExtHDDVD|ftExtTVRip|ftExtHDRip)) != 0 || hasBlurayAV1Encode(bits, ext) {
		return false
	}
	// 4. 副标题明确包含强原盘介质标识
	if isExplicitBDDisc(bits, ext) {
		return true
	}
	// 5. 无显式介质时的 BluRay 启发式原盘判定（严格区分真实蓝光原盘与非标压制）
	if (bits & ftBluRay) != 0 {
		// BD-ROM 规范中 1080p/720p/480p 蓝光只支持 AVC/VC-1/MPEG-2，不存在非 4K HEVC 蓝光原盘
		if (bits&ftHEVCOnly) != 0 && (bits&(ft1080P|ft720P|ft480P)) != 0 && (bits&ft4K) == 0 {
			return false
		}
		// 音轨护栏：缺少原始蓝光无损音轨（TrueHD/DTS-HD/DTS:X/LPCM/PCM/Atmos）时，
		// - BD-ROM 不支持的重编码有损音轨（AAC/Opus）任意分辨率一律排除原盘；
		// - 4K UHD/HEVC 仅有 DDP/DD+/EAC3/AC3 排除原盘，同时保护 1080p 商业蓝光原盘（AVC/H264 + DD+/DDP/AC3）
		hasDiscAudio := (bits&(ftTrueHD|ftAtmos)) != 0 || (ext&ftExtDiscAudio) != 0
		if !hasDiscAudio {
			if (ext & ftExtStrictLossyAudio) != 0 {
				return false
			}
			if (ext&(ftExtCompatLossyAudio|ftExtAC3Audio)) != 0 && (bits&(ft4K|ftUHD|ftHEVCOnly)) != 0 {
				return false
			}
		}
		// COMPLETE/FULL 区分原盘完整镜像（COMPLETE.BLURAY / COMPLETE.UHD 等）与剧集整季（S01.COMPLETE），
		// 同时允许带原盘无损音轨 hasDiscAudio 的无编码词纯 BluRay（如 UHD.BluRay.TrueHD.7.1.Atmos）真原盘
		hasDiscCompFull := (ext&ftExtCompleteDisc) != 0 || ((bits&ftCompFull) != 0 && (ext&ftExtSeasonTag) == 0)
		if (bits&(ftHEVCOnly|ftH264)) != 0 || hasDiscCompFull || (ext&ftExtVC1MPEG2) != 0 || hasDiscAudio {
			return true
		}
	}
	return false
}

func isStrictCamResourceType(upRT string) bool {
	switch upRT {
	case "CAM", "TS", "TC", "SCR", "CAMRIP", "TSRIP", "TCRIP",
		"HDCAM", "HD-CAM", "HDTS", "HD-TS", "HDTC", "HD-TC",
		"TELESYNC", "TELECINE", "DVDSCR", "BDSCR", "WEBSCR", "WEB-SCR",
		"SCREENER", "WORKPRINT", "PREDVD", "PDVD":
		return true
	}
	return false
}

func isCamTitleContextWord(s string, tokStart, tokEnd int) bool {
	// 全大写（如 CAM / TC / SCR）直接视作潜在技术词而非英文片名普通词
	allUpper := true
	for k := tokStart; k < tokEnd; k++ {
		if s[k] >= 'a' && s[k] <= 'z' {
			allUpper = false
			break
		}
	}
	if allUpper || tokStart == 0 {
		return false
	}
	// 非全大写单词紧跟分隔符和 4 位年份（如 Body.Cam.2020）属于片名区
	q := tokEnd
	for q < len(s) && (s[q] == '.' || s[q] == ' ' || s[q] == '_' || s[q] == '-' || s[q] == '(') {
		q++
	}
	if q+4 <= len(s) && (s[q] == '1' || s[q] == '2') &&
		s[q+1] >= '0' && s[q+1] <= '9' &&
		s[q+2] >= '0' && s[q+2] <= '9' &&
		s[q+3] >= '0' && s[q+3] <= '9' &&
		(q+4 == len(s) || !isASCIIAlphaNumFilter(s[q+4])) {
		return true
	}
	// 或紧跟剧集季号（如 Night.Cam.S01E01）
	if q+2 <= len(s) && (s[q] == 's' || s[q] == 'S') && s[q+1] >= '0' && s[q+1] <= '9' {
		return true
	}
	return false
}

func hasNonTitleAmbiguousCamToken(s string) bool {
	var (
		bc       *filterBracketCache
		brkState uint8
	)
	n := len(s)
	i := 0
	for i < n {
		if !isASCIIAlphaNumFilter(s[i]) {
			i++
			continue
		}
		start := i
		i++
		for i < n && isASCIIAlphaNumFilter(s[i]) {
			i++
		}
		tok := s[start:i]
		switch len(tok) {
		case 2:
			if equalsLowerASCII(tok, "tc") {
				if isTraditionalCNSubTCContextCached(s, start, i, &bc, &brkState) {
					continue
				}
				if start >= 3 && (s[start-1] == '-' || s[start-1] == '_') &&
					toLowerASCIIByte(s[start-3]) == 'h' && toLowerASCIIByte(s[start-2]) == 'd' {
					continue
				}
				if !isCamTitleContextWord(s, start, i) {
					return true
				}
			}
		case 3:
			if equalsLowerASCII(tok, "cam") || equalsLowerASCII(tok, "scr") {
				if !isCamTitleContextWord(s, start, i) {
					return true
				}
			}
		case 8:
			if equalsLowerASCII(tok, "screener") && !isCamTitleContextWord(s, start, i) {
				return true
			}
		case 9:
			if equalsLowerASCII(tok, "workprint") && !isCamTitleContextWord(s, start, i) {
				return true
			}
		}
	}
	return false
}

func isCamOrTelesyncSourceFast(upRT, title, combined string, bits, ext uint64) bool {
	if isStrictCamResourceType(upRT) {
		return true
	}
	if (bits & ftCAMStrict) != 0 {
		return true
	}
	if (bits&ftTS) == 0 && (ext&ftExtCAMAmb) == 0 {
		return false
	}
	if (bits & ftHighSrc) != 0 {
		return false
	}
	if (bits & ftTS) != 0 {
		for _, m := range reFilterBareTS.FindAllStringSubmatchIndex(combined, -1) {
			tsStart, tsEnd := m[2], m[3]
			if tsStart > 0 && combined[tsStart-1] == '.' && combined[tsStart:tsEnd] == "ts" {
				if tsEnd == len(combined) || combined[tsEnd] == ' ' || combined[tsEnd] == '\t' || combined[tsEnd] == ']' || combined[tsEnd] == ')' || combined[tsEnd] == '|' {
					// 仅当不是紧跟在 4 位年份后（如 2024.ts）才按小写视频扩展名 .ts 跳过
					isAfterYear := tsStart >= 5 &&
						combined[tsStart-2] >= '0' && combined[tsStart-2] <= '9' &&
						combined[tsStart-3] >= '0' && combined[tsStart-3] <= '9' &&
						combined[tsStart-4] >= '0' && combined[tsStart-4] <= '9' &&
						combined[tsStart-5] >= '0' && combined[tsStart-5] <= '9' &&
						(tsStart == 5 || !isASCIIAlphaNumFilter(combined[tsStart-6]))
					if !isAfterYear {
						continue
					}
				}
			}
			if isVideoTSPreceded(combined, tsStart) {
				continue
			}
			if tsStart >= 2 {
				win := tsStart - 7
				if win < 0 {
					win = 0
				}
				pref := combined[win:tsStart]
				if containsFold(pref, "mpeg") || strings.HasSuffix(pref, "m2") || strings.HasSuffix(pref, "M2") ||
					strings.HasSuffix(pref, "m2-") || strings.HasSuffix(pref, "M2-") {
					continue
				}
			}
			return true
		}
	}
	if (ext & ftExtCAMAmb) != 0 {
		checkStr := title
		if checkStr == "" {
			checkStr = combined
		}
		if hasNonTitleAmbiguousCamToken(checkStr) || (checkStr != combined && hasNonTitleAmbiguousCamToken(combined)) {
			return true
		}
	}
	return false
}

func labelHasNegatedKeyword(label string, keywords ...string) bool {
	for _, kw := range keywords {
		idx := 0
		for {
			pos := strings.Index(label[idx:], kw)
			if pos < 0 {
				break
			}
			absPos := idx + pos
			if absPos > 0 && reNegZHPrefix.MatchString(label[:absPos]) {
				return true
			}
			idx = absPos + len(kw)
		}
	}
	return false
}

func labelHasPositiveKeyword(label string, keywords ...string) bool {
	for _, kw := range keywords {
		idx := 0
		for {
			pos := strings.Index(label[idx:], kw)
			if pos < 0 {
				break
			}
			absPos := idx + pos
			if absPos == 0 || !reNegZHPrefix.MatchString(label[:absPos]) {
				return true
			}
			idx = absPos + len(kw)
		}
	}
	return false
}

func stripNegatedCNSubClauses(s string) string {
	// 仅在检测到否定汉字/英文否定词触发时调用，剥离否定中字短语避免未传 ParsedMedia.Negated 时误放行
	locs := reNegatedCNSubDirect.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	for _, loc := range locs {
		b.WriteString(s[last:loc[0]])
		b.WriteByte(' ')
		last = loc[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

func hasNoChineseSubRawMarker(s string) bool {
	return strings.Contains(s, "无字") || strings.Contains(s, "無字") ||
		strings.Contains(s, "纯生肉") || strings.Contains(s, "純生肉")
}

func hasChineseSubFeatureCtx(ctx *filterEvalCtx) bool {
	pm, ti, bits := ctx.pm, ctx.ti, ctx.bits
	if pm.Negated.NoChineseSub {
		return false
	}
	if (bits & ftHasNonASCII) != 0 {
		if hasNoChineseSubRawMarker(ctx.title) || (ctx.desc != "" && hasNoChineseSubRawMarker(ctx.desc)) {
			return false
		}
	}
	for _, l := range ti.Labels {
		if hasNoChineseSubRawMarker(l) ||
			labelHasNegatedKeyword(l, "中字", "中文", "字幕", "简繁", "簡繁", "简体", "簡體", "繁体", "繁體", "简中", "繁中") {
			return false
		}
	}
	if hasTag(pm.SubtitleTags, "中字") || hasTag(pm.SubtitleTags, "特效字幕") {
		return true
	}
	for _, l := range ti.Labels {
		if labelHasPositiveKeyword(l, "中字", "中文", "简繁", "簡繁", "简体", "簡體", "繁体", "繁體", "简中", "繁中", "简日", "繁日", "中英", "双语", "雙語", "特效字幕", "官译", "官譯") {
			return true
		}
		trimmed := strings.TrimSpace(l)
		if strings.EqualFold(trimmed, "chs") || strings.EqualFold(trimmed, "cht") || strings.EqualFold(trimmed, "big5") {
			return true
		}
	}
	if (bits&ftHasNegZH) != 0 && (bits&(ftCNSubASCII|ftHasCNSubExactZH|ftHasCNSubZH|ftGB)) != 0 {
		combined := ctx.getCombined()
		stripped := stripNegatedCNSubClauses(combined)
		if stripped != combined {
			sBits := scanCombinedTokens(stripped)
			if (sBits & (ftCNSubASCII | ftHasCNSubExactZH | ftGB)) != 0 {
				return true
			}
			return (sBits&ftHasCNSubZH) != 0 && reFilterCNSub.MatchString(stripped)
		}
	}
	if (bits & (ftCNSubASCII | ftHasCNSubExactZH)) != 0 {
		return true
	}
	if (bits&ftHasCNSubZH) != 0 && reFilterCNSub.MatchString(ctx.getCombined()) {
		return true
	}
	if (bits & ftGB) != 0 {
		return true
	}
	return false
}

func hasEffectSubFeaturePtr(pm *domain.ParsedMedia, ti *domain.TorrentInfo, combined string, bits uint64) bool {
	if pm.Negated.NoEffectSub {
		return false
	}
	for _, l := range ti.Labels {
		if labelHasNegatedKeyword(l, "特效") {
			return false
		}
	}
	if hasTag(pm.SubtitleTags, "特效字幕") {
		return true
	}
	for _, l := range ti.Labels {
		if labelHasPositiveKeyword(l, "特效") {
			stripped := reFilterNonSubFX.ReplaceAllString(l, " ")
			if strings.Contains(stripped, "特效") {
				return true
			}
		}
	}
	if (bits&ftHasFX) == 0 || !strings.Contains(combined, "特效") {
		return false
	}
	stripped := reFilterNonSubFX.ReplaceAllString(combined, " ")
	return strings.Contains(stripped, "特效")
}

func hasMandarinFeaturePtr(pm *domain.ParsedMedia, ti *domain.TorrentInfo, combined string, bits uint64) bool {
	if pm.Negated.NoMandarin {
		return false
	}
	for _, l := range ti.Labels {
		if labelHasNegatedKeyword(l, "国语", "國語", "国配", "國配") {
			return false
		}
	}
	if hasTag(pm.AudioTags, "国语") {
		return true
	}
	for _, l := range ti.Labels {
		if labelHasPositiveKeyword(l, "国语", "國語", "国配", "國配") {
			return true
		}
	}
	return (bits&ftHasMandarin) != 0 && reFilterMandarin.MatchString(combined)
}

func hasCantoneseFeaturePtr(pm *domain.ParsedMedia, ti *domain.TorrentInfo, combined string, bits uint64) bool {
	if pm.Negated.NoCantonese {
		return false
	}
	for _, l := range ti.Labels {
		if labelHasNegatedKeyword(l, "粤语", "粵語", "粤配", "粵配") {
			return false
		}
	}
	if hasTag(pm.AudioTags, "粤语") {
		return true
	}
	for _, l := range ti.Labels {
		if labelHasPositiveKeyword(l, "粤语", "粵語", "粤配", "粵配") {
			return true
		}
	}
	return (bits&ftHasCantonese) != 0 && reFilterCantonese.MatchString(combined)
}

func isTeamIdentRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}

func hasTeamTokenRightBoundary(s string, endIdx int) bool {
	if endIdx >= len(s) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(s[endIdx:])
	return !isTeamIdentRune(r)
}

func hasTeamTokenLeftBoundary(s string, startIdx int) bool {
	if startIdx <= 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(s[:startIdx])
	return !isTeamIdentRune(r)
}

func containsTeamPatWithRightBoundary(low, pat string) bool {
	if pat == "" {
		return false
	}
	off := 0
	for {
		idx := strings.Index(low[off:], pat)
		if idx < 0 {
			return false
		}
		pos := off + idx
		if hasTeamTokenRightBoundary(low, pos+len(pat)) {
			return true
		}
		off = pos + 1
	}
}

func containsTeamTokenWithBoundaries(low, tok string) bool {
	if tok == "" {
		return false
	}
	off := 0
	for {
		idx := strings.Index(low[off:], tok)
		if idx < 0 {
			return false
		}
		pos := off + idx
		if hasTeamTokenLeftBoundary(low, pos) && hasTeamTokenRightBoundary(low, pos+len(tok)) {
			return true
		}
		off = pos + 1
	}
}

func matchCompleteFeature(ctx *filterEvalCtx) bool {
	if (ctx.bits&(ftCompleteHint|ftHasNonASCII)) != 0 && reFilterCompleteStrong.MatchString(ctx.getCombined()) {
		return true
	}
	if (ctx.ext & ftExtFinOrFull) == 0 {
		return false
	}
	if ctx.pm.Type == domain.MediaTypeMovie {
		return false
	}
	if (ctx.ext&ftExtCompleteDisc) != 0 || (ctx.ext&ftExtDVDDisc) != 0 || ctx.isBlurayDisc() || isExplicitBDDisc(ctx.bits, ctx.ext) {
		return false
	}
	isTVContext := ctx.pm.Type == domain.MediaTypeTV ||
		ctx.pm.BeginSeason != nil ||
		(ctx.ext&ftExtSeasonTag) != 0
	if !isTVContext {
		return false
	}
	isSingleEpisode := (ctx.pm.BeginEpisode != nil && (ctx.pm.EndEpisode == nil || *ctx.pm.EndEpisode <= *ctx.pm.BeginEpisode)) ||
		(ctx.pm.BeginEpisode == nil && (ctx.ext&ftExtEpisodeTag) != 0 && (ctx.ext&ftExtEpRangeTag) == 0)
	if isSingleEpisode {
		return false
	}
	return reFilterCompleteFinFull.MatchString(ctx.getCombined())
}

func isFreeleechPtr(ti *domain.TorrentInfo) bool {
	if ti.DownloadVolumeFactor == 0 && (ti.Freeleech != "" || ti.UploadVolumeFactor > 0 || ti.SiteName != "" || ti.Title != "") {
		if ti.Freeleech != "" {
			return containsFold(ti.Freeleech, "free") || strings.Contains(ti.Freeleech, "免") || containsFold(ti.Freeleech, "2x")
		}
		return true
	}
	return false
}

func isVariantAllowedCompiled(variant string, allowList []string) bool {
	for _, a := range allowList {
		if strings.EqualFold(a, variant) {
			return true
		}
	}
	return false
}
