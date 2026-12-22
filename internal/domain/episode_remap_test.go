package domain

import (
	"reflect"
	"testing"
)

func intPtr(v int) *int { return &v }

func TestApplyEpisodeRemap_SingleAndImmutability(t *testing.T) {
	orig := &ParsedMedia{
		OrgString:     "StarlightChronicle S01E13 1080p",
		Type:          MediaTypeTV,
		Title:         "StarlightChronicle",
		BeginSeason:   intPtr(1),
		EndSeason:     intPtr(1),
		BeginEpisode:  intPtr(13),
		EndEpisode:    intPtr(13),
		EpisodeList:   []int{13},
		TotalEpisode:  1,
		SeasonEpisode: "S01E13",
	}

	remapped := ApplyEpisodeRemap(orig, EpisodeRemapItemResult{
		Index:        0,
		Updated:      true,
		BeginSeason:  intPtr(2),
		BeginEpisode: intPtr(1),
	}, intPtr(2))

	if remapped == orig {
		t.Fatalf("ApplyEpisodeRemap 必须返回新指针，禁止原地修改原 ParsedMedia")
	}
	// 原指针必须丝毫不受污染
	if *orig.BeginSeason != 1 || *orig.BeginEpisode != 13 || !reflect.DeepEqual(orig.EpisodeList, []int{13}) || orig.SeasonEpisode != "S01E13" {
		t.Fatalf("原 ParsedMedia 遭到污染: %+v", orig)
	}
	// 新结果必须完整一致
	if remapped.BeginSeason == nil || *remapped.BeginSeason != 2 || remapped.EndSeason == nil || *remapped.EndSeason != 2 {
		t.Fatalf("季号互推失败: begin=%v end=%v", remapped.BeginSeason, remapped.EndSeason)
	}
	if remapped.BeginEpisode == nil || *remapped.BeginEpisode != 1 || remapped.EndEpisode == nil || *remapped.EndEpisode != 1 {
		t.Fatalf("集号互推失败: begin=%v end=%v", remapped.BeginEpisode, remapped.EndEpisode)
	}
	if !reflect.DeepEqual(remapped.EpisodeList, []int{1}) || remapped.TotalEpisode != 1 || remapped.SeasonEpisode != "S02E01" {
		t.Fatalf("归一化结果不完整: list=%v total=%d se=%q", remapped.EpisodeList, remapped.TotalEpisode, remapped.SeasonEpisode)
	}
}

func TestApplyEpisodeRemap_DiscreteAndRangeDerivation(t *testing.T) {
	t.Run("离散集号去重排序并同步首尾与总数", func(t *testing.T) {
		orig := &ParsedMedia{Type: MediaTypeTV, BeginSeason: intPtr(1)}
		got := ApplyEpisodeRemap(orig, EpisodeRemapItemResult{
			Updated:     true,
			BeginSeason: intPtr(2),
			EpisodeList: []int{5, 1, 3, 3, -2, 9999},
		}, nil)
		wantList := []int{1, 3, 5}
		if !reflect.DeepEqual(got.EpisodeList, wantList) {
			t.Fatalf("EpisodeList=%v want=%v", got.EpisodeList, wantList)
		}
		if *got.BeginEpisode != 1 || *got.EndEpisode != 5 || got.TotalEpisode != 3 {
			t.Fatalf("首尾或总数未同步: begin=%d end=%d total=%d", *got.BeginEpisode, *got.EndEpisode, got.TotalEpisode)
		}
		if *got.BeginSeason != 2 || *got.EndSeason != 2 {
			t.Fatalf("季号未互推: begin=%d end=%d", *got.BeginSeason, *got.EndSeason)
		}
	})

	t.Run("连续区间BeginEnd自动展开EpisodeList", func(t *testing.T) {
		orig := &ParsedMedia{Type: MediaTypeTV}
		got := ApplyEpisodeRemap(orig, EpisodeRemapItemResult{
			Updated:      true,
			BeginSeason:  intPtr(2),
			BeginEpisode: intPtr(1),
			EndEpisode:   intPtr(12),
		}, nil)
		if len(got.EpisodeList) != 12 || got.EpisodeList[0] != 1 || got.EpisodeList[11] != 12 || got.TotalEpisode != 12 {
			t.Fatalf("区间展开失败: list=%v total=%d", got.EpisodeList, got.TotalEpisode)
		}
		if got.SeasonEpisode != "S02E01-E12" {
			t.Fatalf("SeasonEpisode=%q want=S02E01-E12", got.SeasonEpisode)
		}
	})

	t.Run("允许S00E00特别篇且拒绝全非法值污染", func(t *testing.T) {
		orig := &ParsedMedia{
			Type:         MediaTypeTV,
			BeginSeason:  intPtr(1),
			BeginEpisode: intPtr(7),
			EpisodeList:  []int{7},
		}
		sp := ApplyEpisodeRemap(orig, EpisodeRemapItemResult{
			Updated:      true,
			BeginSeason:  intPtr(0),
			BeginEpisode: intPtr(0),
		}, nil)
		if *sp.BeginSeason != 0 || *sp.BeginEpisode != 0 || !reflect.DeepEqual(sp.EpisodeList, []int{0}) || sp.SeasonEpisode != "S00E00" {
			t.Fatalf("S00E00 合法特别篇被误拦: %+v", sp)
		}

		bad := ApplyEpisodeRemap(orig, EpisodeRemapItemResult{
			Updated:      true,
			BeginSeason:  intPtr(-1),
			BeginEpisode: intPtr(8888),
			EpisodeList:  []int{-5, 5001},
		}, nil)
		if bad != orig || *bad.BeginSeason != 1 || *bad.BeginEpisode != 7 {
			t.Fatalf("全非法修正不应破坏原 ParsedMedia: %+v", bad)
		}
	})
}

func TestApplyEpisodeRemap_CrossSeasonSegments(t *testing.T) {
	orig := &ParsedMedia{
		OrgString:    "StarlightChronicle S01E01-E24 1080p",
		Type:         MediaTypeTV,
		BeginSeason:  intPtr(1),
		EndSeason:    intPtr(1),
		BeginEpisode: intPtr(1),
		EndEpisode:   intPtr(24),
		TotalEpisode: 24,
	}
	res := EpisodeRemapItemResult{
		Index:   0,
		Updated: true,
		Segments: []EpisodeRemapSegment{
			{Season: 2, Episodes: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
			{Season: 1, Episodes: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
		},
	}

	t.Run("指定TargetSeason=2时精准收敛至第二季并保留完整跨季映射", func(t *testing.T) {
		got := ApplyEpisodeRemap(orig, res, intPtr(2))
		if *got.BeginSeason != 2 || *got.EndSeason != 2 || got.TotalSeason != 1 {
			t.Fatalf("期望收敛至 S02，实际 begin=%v end=%v totalSeason=%d", got.BeginSeason, got.EndSeason, got.TotalSeason)
		}
		if *got.BeginEpisode != 1 || *got.EndEpisode != 12 || len(got.EpisodeList) != 12 || got.TotalEpisode != 12 {
			t.Fatalf("期望 S02 E01-E12 (12集)，实际 begin=%v end=%v list=%v total=%d", got.BeginEpisode, got.EndEpisode, got.EpisodeList, got.TotalEpisode)
		}
		if got.SeasonEpisode != "S02E01-E12" {
			t.Fatalf("SeasonEpisode=%q want=S02E01-E12", got.SeasonEpisode)
		}
		if len(got.RemappedSeasonEpisodes) != 2 || len(got.RemappedSeasonEpisodes[1]) != 12 || len(got.RemappedSeasonEpisodes[2]) != 12 {
			t.Fatalf("RemappedSeasonEpisodes 未完整保留跨季映射: %+v", got.RemappedSeasonEpisodes)
		}
	})

	t.Run("未指定TargetSeason时汇总多季范围与总集数", func(t *testing.T) {
		got := ApplyEpisodeRemap(orig, res, nil)
		if *got.BeginSeason != 1 || *got.EndSeason != 2 || got.TotalSeason != 2 {
			t.Fatalf("期望汇总 S01-S02，实际 begin=%v end=%v totalSeason=%d", got.BeginSeason, got.EndSeason, got.TotalSeason)
		}
		if got.TotalEpisode != 24 {
			t.Fatalf("期望总集数 24，实际 %d", got.TotalEpisode)
		}
		if len(got.RemappedSeasonEpisodes) != 2 {
			t.Fatalf("RemappedSeasonEpisodes 缺失: %+v", got.RemappedSeasonEpisodes)
		}
	})
}

func TestMergeEpisodeRemapResult_PartialDimensions(t *testing.T) {
	// 插件 A 仅修正季号为 S02，插件 B 仅修正集号为 E01
	prev, ok := NormalizeEpisodeRemapResult(EpisodeRemapItemResult{
		Index:       0,
		Updated:     true,
		Source:      "PlugA",
		BeginSeason: intPtr(2),
	})
	if !ok {
		t.Fatalf("prev 归一化失败")
	}
	next, ok := NormalizeEpisodeRemapResult(EpisodeRemapItemResult{
		Index:        0,
		Updated:      true,
		Source:       "PlugB",
		BeginEpisode: intPtr(1),
	})
	if !ok {
		t.Fatalf("next 归一化失败")
	}

	merged := MergeEpisodeRemapResult(prev, next)
	if !merged.Updated || merged.BeginSeason == nil || *merged.BeginSeason != 2 || merged.EndSeason == nil || *merged.EndSeason != 2 {
		t.Fatalf("合并后丢失上游季号: %+v", merged)
	}
	if merged.BeginEpisode == nil || *merged.BeginEpisode != 1 || merged.EndEpisode == nil || *merged.EndEpisode != 1 || !reflect.DeepEqual(merged.EpisodeList, []int{1}) {
		t.Fatalf("合并后集号不正确: %+v", merged)
	}

	orig := &ParsedMedia{
		Type:         MediaTypeTV,
		BeginSeason:  intPtr(1),
		EndSeason:    intPtr(1),
		BeginEpisode: intPtr(13),
		EndEpisode:   intPtr(13),
		EpisodeList:  []int{13},
	}
	applied := ApplyEpisodeRemap(orig, merged, intPtr(2))
	if !applied.EpisodeRemapped || *applied.BeginSeason != 2 || *applied.BeginEpisode != 1 || applied.SeasonEpisode != "S02E01" {
		t.Fatalf("合并后应用到 ParsedMedia 期望 S02E01 且 EpisodeRemapped=true，实际=%+v", applied)
	}

	// 反向验证：上游改集 + 下游改季，同样完整保留两个维度
	mergedRev := MergeEpisodeRemapResult(next, prev)
	if mergedRev.BeginSeason == nil || *mergedRev.BeginSeason != 2 || mergedRev.BeginEpisode == nil || *mergedRev.BeginEpisode != 1 {
		t.Fatalf("反向合并丢失维度: %+v", mergedRev)
	}
}

func TestApplyEpisodeRemap_SkipOnlyAndInvalidDoNotSetEpisodeRemapped(t *testing.T) {
	orig := &ParsedMedia{
		OrgString:     "StarlightChronicle S01E13 1080p",
		Type:          MediaTypeTV,
		Title:         "StarlightChronicle",
		BeginSeason:   intPtr(1),
		EndSeason:     intPtr(1),
		BeginEpisode:  intPtr(13),
		EndEpisode:    intPtr(13),
		EpisodeList:   []int{13},
		TotalEpisode:  1,
		SeasonEpisode: "S01E13",
	}

	t.Run("仅返回Skip时Normalize保留Skip语义但ApplyEpisodeRemap绝不置位EpisodeRemapped", func(t *testing.T) {
		res := EpisodeRemapItemResult{
			Index:   0,
			Updated: true,
			Skip:    true,
			Source:  "SkipOnlyPlug",
		}
		norm, ok := NormalizeEpisodeRemapResult(res)
		if !ok || !norm.Skip || !norm.Updated {
			t.Fatalf("NormalizeEpisodeRemapResult 必须保留 Skip=true 供搜索/订阅链路跳过候选，实际 norm=%+v ok=%v", norm, ok)
		}
		got := ApplyEpisodeRemap(orig, res, intPtr(2))
		if got != orig {
			t.Fatalf("仅 Skip=true 未改写季集时应零拷贝返回原指针")
		}
		if got.EpisodeRemapped {
			t.Fatalf("仅 Skip=true 绝不可置位 EpisodeRemapped=true")
		}
		if *got.BeginSeason != 1 || *got.BeginEpisode != 13 {
			t.Fatalf("原季集不应被修改，实际 S%dE%d", *got.BeginSeason, *got.BeginEpisode)
		}
	})

	t.Run("全字段非法清洗后ok=false且绝不置位EpisodeRemapped", func(t *testing.T) {
		res := EpisodeRemapItemResult{
			Index:        0,
			Updated:      true,
			BeginSeason:  intPtr(-1),
			EndSeason:    intPtr(MaxEpisodeRemapNumber + 10),
			BeginEpisode: intPtr(-99),
			EpisodeList:  []int{-2, 99999},
		}
		norm, ok := NormalizeEpisodeRemapResult(res)
		if ok || norm.Updated {
			t.Fatalf("全非法字段清洗后应返回 ok=false, Updated=false，实际 norm=%+v ok=%v", norm, ok)
		}
		got := ApplyEpisodeRemap(orig, res, intPtr(2))
		if got != orig || got.EpisodeRemapped {
			t.Fatalf("全非法字段清洗后应返回原指针且 EpisodeRemapped=false，实际 got=%+v", got)
		}
	})

	t.Run("仅TotalEpisode有效变更时正常置位EpisodeRemapped", func(t *testing.T) {
		got := ApplyEpisodeRemap(orig, EpisodeRemapItemResult{
			Index:        0,
			Updated:      true,
			TotalEpisode: intPtr(24),
		}, nil)
		if got == orig || !got.EpisodeRemapped || got.TotalEpisode != 24 {
			t.Fatalf("有效 TotalEpisode 变更应置位 EpisodeRemapped=true，实际=%+v", got)
		}
	})
}
