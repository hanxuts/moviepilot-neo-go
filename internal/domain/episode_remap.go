package domain

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// MaxEpisodeRemapNumber 定义季集修正合法季号与集号的硬上限（允许 0 表示 S00/E00 特别篇，拒绝负数与异常超大数值）。
const MaxEpisodeRemapNumber = 5000

const maxEpisodeRemapSeasonRangeExpand = 200

// EpisodeRemapSegment 表达单季或跨季结构化映射片段
// （例如 S01E01-E24 → [{Season:1, Episodes:[1..12]}, {Season:2, Episodes:[1..12]}]）。
type EpisodeRemapSegment struct {
	Season   int   `json:"season"`
	Episodes []int `json:"episodes,omitempty"`
}

// EpisodeRemapItemInput 是宿主向 episode.remap 插件链提交的单条待修正候选/文件上下文。
type EpisodeRemapItemInput struct {
	Index        int    `json:"index"`
	Title        string `json:"title"`
	Subtitle     string `json:"subtitle,omitempty"`
	Path         string `json:"path,omitempty"`
	MediaType    string `json:"media_type,omitempty"`
	TMDBID       int    `json:"tmdb_id,omitempty"`
	TVDBID       int    `json:"tvdb_id,omitempty"`
	IMDBID       string `json:"imdb_id,omitempty"`
	DoubanID     string `json:"douban_id,omitempty"`
	BangumiID    string `json:"bangumi_id,omitempty"`
	MediaTitle   string `json:"media_title,omitempty"`
	Year         string `json:"year,omitempty"`
	SubscribeID  int64  `json:"subscribe_id,omitempty"`
	TargetSeason *int   `json:"target_season,omitempty"`
	EpisodeGroup string `json:"episode_group,omitempty"`
	PublishTime  string `json:"publish_time,omitempty"`
	BeginSeason  *int   `json:"begin_season,omitempty"`
	EndSeason    *int   `json:"end_season,omitempty"`
	SeasonList   []int  `json:"season_list,omitempty"`
	BeginEpisode *int   `json:"begin_episode,omitempty"`
	EndEpisode   *int   `json:"end_episode,omitempty"`
	EpisodeList  []int  `json:"episode_list,omitempty"`
	TotalEpisode int    `json:"total_episode,omitempty"`
}

// EpisodeRemapHookInput 是宿主触发 episode.remap 批量 Hook 的统一入参。
// Scene 取值："search" | "rss" | "subscribe" | "transfer" | "recognize"。
type EpisodeRemapHookInput struct {
	Scene string                  `json:"scene"`
	Items []EpisodeRemapItemInput `json:"items"`
}

// EpisodeRemapItemResult 是单条候选/文件经 episode.remap 插件链修正后的归一化结果。
type EpisodeRemapItemResult struct {
	Index        int                   `json:"index"`
	Updated      bool                  `json:"updated"`
	Source       string                `json:"source,omitempty"`
	BeginSeason  *int                  `json:"begin_season,omitempty"`
	EndSeason    *int                  `json:"end_season,omitempty"`
	SeasonList   []int                 `json:"season_list,omitempty"`
	BeginEpisode *int                  `json:"begin_episode,omitempty"`
	EndEpisode   *int                  `json:"end_episode,omitempty"`
	EpisodeList  []int                 `json:"episode_list,omitempty"`
	TotalEpisode *int                  `json:"total_episode,omitempty"`
	Segments     []EpisodeRemapSegment `json:"segments,omitempty"`
	Skip         bool                  `json:"skip,omitempty"`
}

// EpisodeRemapHookResult 是 episode.remap 批量 Hook 经全部已启用插件叠加后的最终返回。
type EpisodeRemapHookResult struct {
	Results []EpisodeRemapItemResult `json:"results,omitempty"`
}

// EpisodeRemapHookInvoker 跨层 L0 窄接口：供搜索、RSS、订阅与整理全链路同步批量触发 episode.remap 插件链。
type EpisodeRemapHookInvoker interface {
	InvokeEpisodeRemap(ctx context.Context, in EpisodeRemapHookInput) EpisodeRemapHookResult
}

func cloneIntPtrVal(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func validRemapNum(v int) bool {
	return v >= 0 && v <= MaxEpisodeRemapNumber
}

func sanitizeRemapIntSlice(in []int) []int {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[int]struct{}, len(in))
	out := make([]int, 0, len(in))
	for _, v := range in {
		if !validRemapNum(v) {
			continue
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil
	}
	sort.Ints(out)
	return out
}

func sanitizeRemapSegments(segs []EpisodeRemapSegment) []EpisodeRemapSegment {
	if len(segs) == 0 {
		return nil
	}
	bySeason := make(map[int]map[int]struct{}, len(segs))
	seasonOrder := make([]int, 0, len(segs))
	for _, seg := range segs {
		if !validRemapNum(seg.Season) {
			continue
		}
		epSet, exists := bySeason[seg.Season]
		if !exists {
			epSet = make(map[int]struct{}, len(seg.Episodes))
			bySeason[seg.Season] = epSet
			seasonOrder = append(seasonOrder, seg.Season)
		}
		for _, ep := range seg.Episodes {
			if validRemapNum(ep) {
				epSet[ep] = struct{}{}
			}
		}
	}
	if len(seasonOrder) == 0 {
		return nil
	}
	sort.Ints(seasonOrder)
	out := make([]EpisodeRemapSegment, 0, len(seasonOrder))
	for _, s := range seasonOrder {
		epSet := bySeason[s]
		var eps []int
		if len(epSet) > 0 {
			eps = make([]int, 0, len(epSet))
			for ep := range epSet {
				eps = append(eps, ep)
			}
			sort.Ints(eps)
		}
		out = append(out, EpisodeRemapSegment{
			Season:   s,
			Episodes: eps,
		})
	}
	return out
}

// NormalizeEpisodeRemapResult 清洗非法季集数值并执行 Begin/End/List/TotalEpisode 双向一致性归一化。
// 返回归一化后的结果及该结果是否携带了至少一项合法有效的修正内容。
func NormalizeEpisodeRemapResult(res EpisodeRemapItemResult) (EpisodeRemapItemResult, bool) {
	out := EpisodeRemapItemResult{
		Index:   res.Index,
		Updated: res.Updated,
		Source:  strings.TrimSpace(res.Source),
		Skip:    res.Skip,
	}
	if !res.Updated {
		return out, false
	}

	var explicitTotal *int
	if res.TotalEpisode != nil && validRemapNum(*res.TotalEpisode) {
		t := *res.TotalEpisode
		explicitTotal = &t
	}

	cleanSegs := sanitizeRemapSegments(res.Segments)
	if len(cleanSegs) > 0 {
		out.Segments = cleanSegs
		seasons := make([]int, len(cleanSegs))
		epSet := make(map[int]struct{})
		totalEpSum := 0
		for i, seg := range cleanSegs {
			seasons[i] = seg.Season
			totalEpSum += len(seg.Episodes)
			for _, ep := range seg.Episodes {
				epSet[ep] = struct{}{}
			}
		}
		out.SeasonList = seasons
		bs := seasons[0]
		es := seasons[len(seasons)-1]
		out.BeginSeason = &bs
		out.EndSeason = &es
		if len(epSet) > 0 {
			allEps := make([]int, 0, len(epSet))
			for ep := range epSet {
				allEps = append(allEps, ep)
			}
			sort.Ints(allEps)
			out.EpisodeList = allEps
			be := allEps[0]
			ee := allEps[len(allEps)-1]
			out.BeginEpisode = &be
			out.EndEpisode = &ee
		}
		if explicitTotal != nil {
			out.TotalEpisode = explicitTotal
		} else if totalEpSum > 0 {
			t := totalEpSum
			out.TotalEpisode = &t
		}
		return out, true
	}

	hasValidChange := out.Skip

	// 1. 季号清洗与双向互推
	seasonList := sanitizeRemapIntSlice(res.SeasonList)
	var bSeason, eSeason *int
	if res.BeginSeason != nil && validRemapNum(*res.BeginSeason) {
		v := *res.BeginSeason
		bSeason = &v
	}
	if res.EndSeason != nil && validRemapNum(*res.EndSeason) {
		v := *res.EndSeason
		eSeason = &v
	}
	if len(seasonList) > 0 {
		bs := seasonList[0]
		es := seasonList[len(seasonList)-1]
		out.SeasonList = seasonList
		out.BeginSeason = &bs
		out.EndSeason = &es
		hasValidChange = true
	} else if bSeason != nil || eSeason != nil {
		var bs, es int
		if bSeason != nil && eSeason != nil {
			bs, es = *bSeason, *eSeason
			if es < bs {
				es = bs
			}
		} else if bSeason != nil {
			bs, es = *bSeason, *bSeason
		} else {
			bs, es = *eSeason, *eSeason
		}
		out.BeginSeason = &bs
		out.EndSeason = &es
		if es-bs <= maxEpisodeRemapSeasonRangeExpand {
			sl := make([]int, 0, es-bs+1)
			for s := bs; s <= es; s++ {
				sl = append(sl, s)
			}
			out.SeasonList = sl
		} else {
			out.SeasonList = []int{bs, es}
		}
		hasValidChange = true
	}

	// 2. 集号清洗与双向互推
	epList := sanitizeRemapIntSlice(res.EpisodeList)
	var bEp, eEp *int
	if res.BeginEpisode != nil && validRemapNum(*res.BeginEpisode) {
		v := *res.BeginEpisode
		bEp = &v
	}
	if res.EndEpisode != nil && validRemapNum(*res.EndEpisode) {
		v := *res.EndEpisode
		eEp = &v
	}
	if len(epList) > 0 {
		be := epList[0]
		ee := epList[len(epList)-1]
		out.EpisodeList = epList
		out.BeginEpisode = &be
		out.EndEpisode = &ee
		hasValidChange = true
	} else if bEp != nil || eEp != nil {
		var be, ee int
		if bEp != nil && eEp != nil {
			be, ee = *bEp, *eEp
			if ee < be {
				ee = be
			}
		} else if bEp != nil {
			be, ee = *bEp, *bEp
		} else {
			be, ee = *eEp, *eEp
		}
		out.BeginEpisode = &be
		out.EndEpisode = &ee
		el := make([]int, 0, ee-be+1)
		for e := be; e <= ee; e++ {
			el = append(el, e)
		}
		out.EpisodeList = el
		hasValidChange = true
	}

	// 3. TotalEpisode 同步
	if explicitTotal != nil {
		out.TotalEpisode = explicitTotal
		hasValidChange = true
	} else if len(out.EpisodeList) > 0 {
		t := len(out.EpisodeList)
		out.TotalEpisode = &t
	}

	if !hasValidChange {
		out.Updated = false
	}
	return out, hasValidChange
}

// MergeEpisodeRemapResult 将多插件链式执行中下游插件的局部修正结果叠加到上游累计结果上，
// 防止下游插件仅修正集号（或仅修正季号）时覆盖丢失上游已修正的另一维度。
func MergeEpisodeRemapResult(prev, next EpisodeRemapItemResult) EpisodeRemapItemResult {
	nextNorm, nextValid := NormalizeEpisodeRemapResult(next)
	if !nextValid {
		return prev
	}
	prevNorm, prevValid := NormalizeEpisodeRemapResult(prev)
	if !prevValid {
		return nextNorm
	}
	if nextNorm.Skip || len(nextNorm.Segments) > 0 {
		if nextNorm.Source == "" {
			nextNorm.Source = prevNorm.Source
		}
		return nextNorm
	}

	merged := EpisodeRemapItemResult{
		Index:        nextNorm.Index,
		Updated:      true,
		Source:       nextNorm.Source,
		BeginSeason:  cloneIntPtrVal(nextNorm.BeginSeason),
		EndSeason:    cloneIntPtrVal(nextNorm.EndSeason),
		SeasonList:   append([]int(nil), nextNorm.SeasonList...),
		BeginEpisode: cloneIntPtrVal(nextNorm.BeginEpisode),
		EndEpisode:   cloneIntPtrVal(nextNorm.EndEpisode),
		EpisodeList:  append([]int(nil), nextNorm.EpisodeList...),
		TotalEpisode: cloneIntPtrVal(nextNorm.TotalEpisode),
		Skip:         nextNorm.Skip,
	}
	if merged.Source == "" {
		merged.Source = prevNorm.Source
	}
	// 下游未指定季维度时继承上游已修正的季维度
	if merged.BeginSeason == nil && len(merged.SeasonList) == 0 {
		merged.BeginSeason = cloneIntPtrVal(prevNorm.BeginSeason)
		merged.EndSeason = cloneIntPtrVal(prevNorm.EndSeason)
		if len(prevNorm.SeasonList) > 0 {
			merged.SeasonList = append([]int(nil), prevNorm.SeasonList...)
		}
	}
	// 下游未指定集维度时继承上游已修正的集维度
	if merged.BeginEpisode == nil && len(merged.EpisodeList) == 0 {
		merged.BeginEpisode = cloneIntPtrVal(prevNorm.BeginEpisode)
		merged.EndEpisode = cloneIntPtrVal(prevNorm.EndEpisode)
		if len(prevNorm.EpisodeList) > 0 {
			merged.EpisodeList = append([]int(nil), prevNorm.EpisodeList...)
		}
		if merged.TotalEpisode == nil {
			merged.TotalEpisode = cloneIntPtrVal(prevNorm.TotalEpisode)
		}
	}
	final, _ := NormalizeEpisodeRemapResult(merged)
	return final
}

// cloneParsedMediaForRemap 对 ParsedMedia 做防污染拷贝，确保不原地改写任何共享缓存指针。
func cloneParsedMediaForRemap(src *ParsedMedia) *ParsedMedia {
	if src == nil {
		return &ParsedMedia{}
	}
	cp := *src
	cp.BeginSeason = cloneIntPtrVal(src.BeginSeason)
	cp.EndSeason = cloneIntPtrVal(src.EndSeason)
	cp.BeginEpisode = cloneIntPtrVal(src.BeginEpisode)
	cp.EndEpisode = cloneIntPtrVal(src.EndEpisode)
	cp.FPS = cloneIntPtrVal(src.FPS)
	cp.ExplicitTMDBID = cloneIntPtrVal(src.ExplicitTMDBID)
	cp.ExplicitBangumiID = cloneIntPtrVal(src.ExplicitBangumiID)
	cp.ExplicitAnilistID = cloneIntPtrVal(src.ExplicitAnilistID)
	if len(src.DirChain) > 0 {
		cp.DirChain = append([]string(nil), src.DirChain...)
	}
	if len(src.EpisodeList) > 0 {
		cp.EpisodeList = append([]int(nil), src.EpisodeList...)
	}
	if len(src.SubtitleTags) > 0 {
		cp.SubtitleTags = append([]string(nil), src.SubtitleTags...)
	}
	if len(src.AudioTags) > 0 {
		cp.AudioTags = append([]string(nil), src.AudioTags...)
	}
	if len(src.CustomWords) > 0 {
		cp.CustomWords = append([]string(nil), src.CustomWords...)
	}
	if len(src.ApplyWords) > 0 {
		cp.ApplyWords = append([]string(nil), src.ApplyWords...)
	}
	if len(src.RemappedSeasonEpisodes) > 0 {
		cp.RemappedSeasonEpisodes = make(map[int][]int, len(src.RemappedSeasonEpisodes))
		for s, eps := range src.RemappedSeasonEpisodes {
			if len(eps) > 0 {
				cp.RemappedSeasonEpisodes[s] = append([]int(nil), eps...)
			} else {
				cp.RemappedSeasonEpisodes[s] = nil
			}
		}
	}
	return &cp
}

func formatRemappedSeasonEpisode(pm *ParsedMedia) string {
	if pm == nil {
		return ""
	}
	var sb strings.Builder
	if pm.BeginSeason != nil {
		bs := *pm.BeginSeason
		sb.WriteString(fmt.Sprintf("S%02d", bs))
		if pm.EndSeason != nil && *pm.EndSeason > bs {
			sb.WriteString(fmt.Sprintf("-S%02d", *pm.EndSeason))
		}
	}
	if pm.BeginEpisode != nil {
		be := *pm.BeginEpisode
		sb.WriteString(fmt.Sprintf("E%02d", be))
		if pm.EndEpisode != nil && *pm.EndEpisode > be {
			sb.WriteString(fmt.Sprintf("-E%02d", *pm.EndEpisode))
		}
	} else if len(pm.EpisodeList) > 0 {
		be := pm.EpisodeList[0]
		ee := pm.EpisodeList[len(pm.EpisodeList)-1]
		sb.WriteString(fmt.Sprintf("E%02d", be))
		if ee > be {
			sb.WriteString(fmt.Sprintf("-E%02d", ee))
		}
	}
	return sb.String()
}

// ApplyEpisodeRemap 将插件返回的季集修正结果应用到 ParsedMedia 上（纯函数，不修改原指针）。
//   - 若结果包含跨季 Segments 且传入了 targetSeason 并命中其中一季，则精准收敛 BeginSeason/EndSeason/BeginEpisode/EndEpisode/EpisodeList 到目标季；
//   - 同时在 RemappedSeasonEpisodes 中保留完整跨季映射表，供下游需要区分各季集号的逻辑使用；
//   - 若未传 targetSeason 或未提供 Segments，则自动双向同步季/集列表、范围与总集数，并刷新 SeasonEpisode。
func ApplyEpisodeRemap(parsed *ParsedMedia, res EpisodeRemapItemResult, targetSeason *int) *ParsedMedia {
	norm, ok := NormalizeEpisodeRemapResult(res)
	if !ok {
		return parsed
	}
	// 仅当插件实际给出了至少一项合法的季/集/总集数/分片变更时才拷贝并置位 EpisodeRemapped；
	// 仅 Skip: true 或全字段非法被清洗时严禁误置 EpisodeRemapped。
	if len(norm.Segments) == 0 && norm.BeginSeason == nil && len(norm.EpisodeList) == 0 && norm.TotalEpisode == nil {
		return parsed
	}
	cp := cloneParsedMediaForRemap(parsed)

	if len(norm.Segments) > 0 {
		remappedMap := make(map[int][]int, len(norm.Segments))
		for _, seg := range norm.Segments {
			if len(seg.Episodes) > 0 {
				remappedMap[seg.Season] = append([]int(nil), seg.Episodes...)
			} else {
				remappedMap[seg.Season] = nil
			}
		}
		cp.RemappedSeasonEpisodes = remappedMap

		if targetSeason != nil && validRemapNum(*targetSeason) {
			if segEps, hit := remappedMap[*targetSeason]; hit {
				ts := *targetSeason
				cp.BeginSeason = &ts
				cp.EndSeason = cloneIntPtrVal(&ts)
				cp.TotalSeason = 1
				if len(segEps) > 0 {
					cp.EpisodeList = append([]int(nil), segEps...)
					be := segEps[0]
					ee := segEps[len(segEps)-1]
					cp.BeginEpisode = &be
					cp.EndEpisode = &ee
					cp.TotalEpisode = len(segEps)
				} else {
					cp.EpisodeList = nil
					cp.BeginEpisode = nil
					cp.EndEpisode = nil
					if norm.TotalEpisode != nil {
						cp.TotalEpisode = *norm.TotalEpisode
					} else {
						cp.TotalEpisode = 0
					}
				}
				cp.SeasonEpisode = formatRemappedSeasonEpisode(cp)
				cp.EpisodeRemapped = true
				return cp
			}
		}

		// 未限定单季或未命中 targetSeason：汇总全部 Segments 的季范围与集号
		cp.BeginSeason = cloneIntPtrVal(norm.BeginSeason)
		cp.EndSeason = cloneIntPtrVal(norm.EndSeason)
		cp.TotalSeason = len(norm.SeasonList)
		if len(norm.EpisodeList) > 0 {
			cp.EpisodeList = append([]int(nil), norm.EpisodeList...)
			cp.BeginEpisode = cloneIntPtrVal(norm.BeginEpisode)
			cp.EndEpisode = cloneIntPtrVal(norm.EndEpisode)
		} else {
			cp.EpisodeList = nil
			cp.BeginEpisode = nil
			cp.EndEpisode = nil
		}
		if norm.TotalEpisode != nil {
			cp.TotalEpisode = *norm.TotalEpisode
		} else {
			cp.TotalEpisode = len(cp.EpisodeList)
		}
		cp.SeasonEpisode = formatRemappedSeasonEpisode(cp)
		cp.EpisodeRemapped = true
		return cp
	}

	// 非 Segments 标量/列表模式：仅覆写插件明确给出的合法季/集/总集数维度
	if norm.BeginSeason != nil {
		cp.BeginSeason = cloneIntPtrVal(norm.BeginSeason)
		cp.EndSeason = cloneIntPtrVal(norm.EndSeason)
		if len(norm.SeasonList) > 0 {
			cp.TotalSeason = len(norm.SeasonList)
		} else {
			cp.TotalSeason = 1
		}
		// 标量修正覆盖时清除旧的跨季映射残留，防止旧跨季表干扰新结果
		cp.RemappedSeasonEpisodes = nil
	}
	if len(norm.EpisodeList) > 0 {
		cp.EpisodeList = append([]int(nil), norm.EpisodeList...)
		cp.BeginEpisode = cloneIntPtrVal(norm.BeginEpisode)
		cp.EndEpisode = cloneIntPtrVal(norm.EndEpisode)
		cp.TotalEpisode = len(norm.EpisodeList)
		cp.RemappedSeasonEpisodes = nil
	}
	if norm.TotalEpisode != nil {
		cp.TotalEpisode = *norm.TotalEpisode
	}
	cp.SeasonEpisode = formatRemappedSeasonEpisode(cp)
	cp.EpisodeRemapped = true
	return cp
}

// ApplyEpisodeRemapResultToInput 将上游插件的修正结果同步回写到单条输入上下文，
// 供多插件链式执行时向下一插件传递上游已修正的最新季集状态。
func ApplyEpisodeRemapResultToInput(in EpisodeRemapItemInput, res EpisodeRemapItemResult) EpisodeRemapItemInput {
	norm, ok := NormalizeEpisodeRemapResult(res)
	if !ok {
		return in
	}
	out := in
	out.TargetSeason = cloneIntPtrVal(in.TargetSeason)
	if len(norm.Segments) > 0 {
		if in.TargetSeason != nil && validRemapNum(*in.TargetSeason) {
			for _, seg := range norm.Segments {
				if seg.Season == *in.TargetSeason {
					ts := seg.Season
					out.BeginSeason = &ts
					out.EndSeason = cloneIntPtrVal(&ts)
					out.SeasonList = []int{ts}
					if len(seg.Episodes) > 0 {
						out.EpisodeList = append([]int(nil), seg.Episodes...)
						be := seg.Episodes[0]
						ee := seg.Episodes[len(seg.Episodes)-1]
						out.BeginEpisode = &be
						out.EndEpisode = &ee
						out.TotalEpisode = len(seg.Episodes)
					} else {
						out.EpisodeList = nil
						out.BeginEpisode = nil
						out.EndEpisode = nil
						out.TotalEpisode = 0
					}
					return out
				}
			}
		}
		out.BeginSeason = cloneIntPtrVal(norm.BeginSeason)
		out.EndSeason = cloneIntPtrVal(norm.EndSeason)
		out.SeasonList = append([]int(nil), norm.SeasonList...)
		out.BeginEpisode = cloneIntPtrVal(norm.BeginEpisode)
		out.EndEpisode = cloneIntPtrVal(norm.EndEpisode)
		out.EpisodeList = append([]int(nil), norm.EpisodeList...)
		if norm.TotalEpisode != nil {
			out.TotalEpisode = *norm.TotalEpisode
		} else {
			out.TotalEpisode = len(out.EpisodeList)
		}
		return out
	}

	if norm.BeginSeason != nil {
		out.BeginSeason = cloneIntPtrVal(norm.BeginSeason)
		out.EndSeason = cloneIntPtrVal(norm.EndSeason)
		out.SeasonList = append([]int(nil), norm.SeasonList...)
	}
	if len(norm.EpisodeList) > 0 {
		out.BeginEpisode = cloneIntPtrVal(norm.BeginEpisode)
		out.EndEpisode = cloneIntPtrVal(norm.EndEpisode)
		out.EpisodeList = append([]int(nil), norm.EpisodeList...)
		out.TotalEpisode = len(norm.EpisodeList)
	}
	if norm.TotalEpisode != nil {
		out.TotalEpisode = *norm.TotalEpisode
	}
	return out
}

// BuildEpisodeRemapItemInput 从 ParsedMedia、MediaInfo 与业务上下文构造标准化的 EpisodeRemapItemInput。
func BuildEpisodeRemapItemInput(
	index int,
	title string,
	subtitle string,
	filePath string,
	parsed *ParsedMedia,
	media *MediaInfo,
	subscribeID int64,
	targetSeason *int,
	episodeGroup string,
	publishTime string,
) EpisodeRemapItemInput {
	item := EpisodeRemapItemInput{
		Index:        index,
		Title:        strings.TrimSpace(title),
		Subtitle:     strings.TrimSpace(subtitle),
		Path:         strings.TrimSpace(filePath),
		SubscribeID:  subscribeID,
		TargetSeason: cloneIntPtrVal(targetSeason),
		EpisodeGroup: strings.TrimSpace(episodeGroup),
		PublishTime:  strings.TrimSpace(publishTime),
	}
	if media != nil {
		if media.Type != "" && media.Type != MediaTypeUnknown {
			item.MediaType = string(media.Type)
		}
		item.TMDBID = media.TMDBID
		if tvdb, err := strconv.Atoi(strings.TrimSpace(media.TVDBID)); err == nil && tvdb > 0 {
			item.TVDBID = tvdb
		}
		item.IMDBID = strings.TrimSpace(media.IMDBID)
		item.DoubanID = strings.TrimSpace(media.DoubanID)
		if media.BangumiID > 0 {
			item.BangumiID = strconv.Itoa(media.BangumiID)
		}
		item.MediaTitle = strings.TrimSpace(media.Title)
		item.Year = strings.TrimSpace(media.Year)
		if item.EpisodeGroup == "" {
			item.EpisodeGroup = strings.TrimSpace(media.EpisodeGroup)
		}
	}
	if parsed != nil {
		if item.Title == "" {
			item.Title = strings.TrimSpace(parsed.OrgString)
		}
		if item.Subtitle == "" {
			item.Subtitle = strings.TrimSpace(parsed.Subtitle)
		}
		if item.MediaType == "" && parsed.Type != "" && parsed.Type != MediaTypeUnknown {
			item.MediaType = string(parsed.Type)
		}
		if item.TMDBID <= 0 && parsed.ExplicitTMDBID != nil && *parsed.ExplicitTMDBID > 0 {
			item.TMDBID = *parsed.ExplicitTMDBID
		}
		if item.DoubanID == "" {
			item.DoubanID = strings.TrimSpace(parsed.ExplicitDoubanID)
		}
		if item.BangumiID == "" && parsed.ExplicitBangumiID != nil && *parsed.ExplicitBangumiID > 0 {
			item.BangumiID = strconv.Itoa(*parsed.ExplicitBangumiID)
		}
		if item.MediaTitle == "" {
			item.MediaTitle = strings.TrimSpace(parsed.Title)
		}
		if item.Year == "" {
			item.Year = strings.TrimSpace(parsed.Year)
		}
		if item.EpisodeGroup == "" {
			item.EpisodeGroup = strings.TrimSpace(parsed.EpisodeGroup)
		}
		if parsed.BeginSeason != nil && validRemapNum(*parsed.BeginSeason) {
			bs := *parsed.BeginSeason
			es := bs
			if parsed.EndSeason != nil && validRemapNum(*parsed.EndSeason) && *parsed.EndSeason >= bs {
				es = *parsed.EndSeason
			}
			item.BeginSeason = &bs
			item.EndSeason = &es
			if es-bs <= maxEpisodeRemapSeasonRangeExpand {
				sl := make([]int, 0, es-bs+1)
				for s := bs; s <= es; s++ {
					sl = append(sl, s)
				}
				item.SeasonList = sl
			} else {
				item.SeasonList = []int{bs, es}
			}
		}
		if len(parsed.EpisodeList) > 0 {
			el := sanitizeRemapIntSlice(parsed.EpisodeList)
			if len(el) > 0 {
				be := el[0]
				ee := el[len(el)-1]
				item.EpisodeList = el
				item.BeginEpisode = &be
				item.EndEpisode = &ee
			}
		} else if parsed.BeginEpisode != nil && validRemapNum(*parsed.BeginEpisode) {
			be := *parsed.BeginEpisode
			ee := be
			if parsed.EndEpisode != nil && validRemapNum(*parsed.EndEpisode) && *parsed.EndEpisode >= be {
				ee = *parsed.EndEpisode
			}
			item.BeginEpisode = &be
			item.EndEpisode = &ee
			if ee-be <= MaxEpisodeRemapNumber {
				el := make([]int, 0, ee-be+1)
				for e := be; e <= ee; e++ {
					el = append(el, e)
				}
				item.EpisodeList = el
			}
		}
		item.TotalEpisode = parsed.TotalEpisode
		if item.TotalEpisode <= 0 && len(item.EpisodeList) > 0 {
			item.TotalEpisode = len(item.EpisodeList)
		}
	}
	return item
}
