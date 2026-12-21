package filter

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBatchH07_CNSubNegationLabelsAndGBRegionGuard(t *testing.T) {
	ctx := context.Background()
	cnSubProfile := domain.StructuredFilterProfile{
		Name:    "cn-sub-guard",
		Enabled: true,
		L1: domain.L1HardGates{
			RequireChineseSub: true,
		},
	}
	mandarinProfile := domain.StructuredFilterProfile{
		Name:    "mandarin-guard",
		Enabled: true,
		L1: domain.L1HardGates{
			RequireMandarin: true,
		},
	}
	audioWeightProfile := domain.StructuredFilterProfile{
		Name:    "audio-weight",
		Enabled: true,
		L3Weights: []domain.L3WeightRule{
			{ID: "cantonese", Label: "粤语", Feature: "cantonese", Weight: 20},
			{ID: "effect", Label: "特效字幕", Feature: "effect_sub", Weight: 15},
		},
	}
	eng := NewEngine([]domain.StructuredFilterProfile{cnSubProfile, mandarinProfile, audioWeightProfile})

	// 1. L1 必含中字：否定标签、非中文字幕标签、英国地区码 GB、en-GB、体积 GB 均必须被拦截
	rejectCNSubCases := []struct {
		name   string
		title  string
		desc   string
		labels []string
	}{
		{name: "label_no_cnsub", title: "SampleMovie.2024.2160p.WEB-DL.H265", labels: []string{"无中字"}},
		{name: "label_no_sub", title: "SampleMovie.2024.2160p.WEB-DL.H265", labels: []string{"无字幕"}},
		{name: "label_without_cnsub", title: "SampleMovie.2024.2160p.WEB-DL.H265", labels: []string{"不含中字"}},
		{name: "label_eng_sub", title: "SampleMovie.2024.2160p.WEB-DL.H265", labels: []string{"英文字幕"}},
		{name: "label_jp_sub", title: "SampleMovie.2024.2160p.WEB-DL.H265", labels: []string{"日文字幕"}},
		{name: "title_uk_region_gb", title: "Dune.2021.2160p.GB.BluRay.REMUX.HEVC"},
		{name: "title_uk_region_gb_with_zh_desc", title: "Dune.2021.2160p.GB.BluRay.REMUX.HEVC", desc: "沙丘 2021 英国版蓝光原盘"},
		{name: "title_en_gb_locale", title: "SampleMovie.2024.1080p.en-GB.WEB-DL.H265"},
		{name: "title_size_space_gb", title: "SampleMovie.2024.1080p.BluRay.4.5 GB.x264"},
		{name: "bracket_size_gb", title: "[SampleMovie][10 GB][1080p]"},
		{name: "bracket_uk_bluray_gb", title: "[GB.BluRay] SampleMovie 2024 1080p"},
	}
	for _, tc := range rejectCNSubCases {
		t.Run("reject_cnsub_"+tc.name, func(t *testing.T) {
			dec, err := eng.Evaluate(ctx, "cn-sub-guard",
				&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "BluRay"},
				&domain.TorrentInfo{Title: tc.title, Description: tc.desc, Labels: tc.labels},
			)
			if err != nil {
				t.Fatalf("Evaluate error: %v", err)
			}
			if dec.Passed {
				t.Fatalf("期望拦截 %s，但错误放行: title=%q desc=%q labels=%v", tc.name, tc.title, tc.desc, tc.labels)
			}
		})
	}

	// 2. L1 必含中字：合法中字标签与简体中文字幕 GB 语境必须正常放行（零误杀）
	allowCNSubCases := []struct {
		name   string
		title  string
		desc   string
		labels []string
	}{
		{name: "label_cnsub", title: "SampleMovie.2024.2160p.WEB-DL.H265", labels: []string{"中字"}},
		{name: "label_zh_sub", title: "SampleMovie.2024.2160p.WEB-DL.H265", labels: []string{"中文字幕"}},
		{name: "label_lossless_cnsub", title: "SampleMovie.2024.2160p.WEB-DL.H265", labels: []string{"无损中字"}},
		{name: "bracket_gb", title: "[SubGroup] SampleAnime - 01 [1080p][GB].mp4"},
		{name: "cjk_bracket_gb", title: "[SubGroup] SampleAnime - 01 【GB】.mkv"},
		{name: "bracket_gb_mp4", title: "[SubGroup] SampleAnime - 01 [GB_MP4][1080p].mp4"},
		{name: "bracket_gb_with_file_size", title: "[SubGroup] SampleAnime - 01 [1080p][GB] (4.5 GB)"},
		{name: "pair_gb_jp", title: "SampleAnime.01.1080p.GB_JP.HEVC.mkv"},
		{name: "pair_gb_big5", title: "SampleAnime.01.1080p.GB/BIG5.HEVC.mkv"},
		{name: "pair_chs_gb", title: "SampleAnime.01.1080p.CHS.GB.HEVC.mkv"},
		{name: "zh_adjacent_gb", title: "SampleAnime 01 1080p 简繁/GB"},
	}
	for _, tc := range allowCNSubCases {
		t.Run("allow_cnsub_"+tc.name, func(t *testing.T) {
			dec, err := eng.Evaluate(ctx, "cn-sub-guard",
				&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "WEB-DL"},
				&domain.TorrentInfo{Title: tc.title, Description: tc.desc, Labels: tc.labels},
			)
			if err != nil {
				t.Fatalf("Evaluate error: %v", err)
			}
			if !dec.Passed {
				t.Fatalf("合法中字/简体 GB 语境不应被误杀 (%s): reject=%s", tc.name, dec.RejectReason)
			}
		})
	}

	// 3. 国语否定标签拦截与正向放行
	decNoMandarin, err := eng.Evaluate(ctx, "mandarin-guard",
		&domain.ParsedMedia{ResourcePix: "2160p"},
		&domain.TorrentInfo{Title: "SampleMovie.2024.2160p.WEB-DL.H265", Labels: []string{"无国语"}},
	)
	if err != nil || decNoMandarin.Passed {
		t.Fatalf("Labels=[无国语] 必须被 RequireMandarin 拦截: err=%v dec=%+v", err, decNoMandarin)
	}
	decHasMandarin, err := eng.Evaluate(ctx, "mandarin-guard",
		&domain.ParsedMedia{ResourcePix: "2160p"},
		&domain.TorrentInfo{Title: "SampleMovie.2024.2160p.WEB-DL.H265", Labels: []string{"国语"}},
	)
	if err != nil || !decHasMandarin.Passed {
		t.Fatalf("Labels=[国语] 应通过 RequireMandarin: err=%v dec=%+v", err, decHasMandarin)
	}

	// 4. 粤语/特效否定标签不加分，正向标签正常加分
	decNoCantoFX, err := eng.Evaluate(ctx, "audio-weight",
		&domain.ParsedMedia{ResourcePix: "2160p"},
		&domain.TorrentInfo{Title: "SampleMovie.2024.2160p.WEB-DL.H265", Labels: []string{"无粤语", "无特效字幕"}},
	)
	if err != nil || decNoCantoFX.L3Score != 0 {
		t.Fatalf("否定标签 [无粤语, 无特效字幕] 不应获得加分: err=%v score=%d traces=%+v", err, decNoCantoFX.L3Score, decNoCantoFX.Traces)
	}
	decHasCantoFX, err := eng.Evaluate(ctx, "audio-weight",
		&domain.ParsedMedia{ResourcePix: "2160p"},
		&domain.TorrentInfo{Title: "SampleMovie.2024.2160p.WEB-DL.H265", Labels: []string{"粤语", "特效字幕"}},
	)
	if err != nil || decHasCantoFX.L3Score != 35 {
		t.Fatalf("正向标签 [粤语, 特效字幕] 期望 L3Score=35, got=%d err=%v", decHasCantoFX.L3Score, err)
	}
}
