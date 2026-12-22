package filter

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue245_Batch2_L3TeamRightBoundary(t *testing.T) {
	ctx := context.Background()
	prof := domain.StructuredFilterProfile{
		Name:    "team-boundary",
		Enabled: true,
		L2Tiers: []domain.L2QualityTier{{Name: "通用档"}},
		L3Weights: []domain.L3WeightRule{
			{ID: "hds", Label: "HDS", Feature: "team:HDS", Weight: 40},
			{ID: "chd", Label: "CHD", Feature: "team:CHD", Weight: 30},
			{ID: "pter", Label: "PTer", Feature: "team:PTer", Weight: 20},
			{ID: "nest", Label: "NEST", Feature: "team:NEST", Weight: 10},
		},
	}
	eng := NewEngine([]domain.StructuredFilterProfile{prof})

	// 1. 误碰撞样本绝不能命中短组名
	noMatchCases := []struct {
		name  string
		title string
		pm    *domain.ParsedMedia
	}{
		{name: "hds_vs_hdsweb", title: "Sample.Movie.2024.1080p.WEB-DL.H264-HDSWEB"},
		{name: "hds_at_hdsweb", title: "Sample.Movie.2024.1080p.WEB-DL.H264@HDSWEB"},
		{name: "hds_rgs_hdsweb", title: "Sample.Movie.2024.1080p.WEB-DL.H264-Other", pm: &domain.ParsedMedia{ReleaseGroupSource: "HDSWEB"}},
		{name: "chd_vs_chdweb", title: "Sample.Movie.2024.1080p.WEB-DL.H264-CHDWEB"},
		{name: "chd_vs_chdbits", title: "Sample.Movie.2024.1080p.WEB-DL.H264-CHDBits"},
		{name: "pter_vs_pterweb", title: "Sample.Movie.2024.1080p.WEB-DL.H264-PTerWEB"},
		{name: "nest_vs_nesto", title: "Sample.Movie.2024.1080p.WEB-DL.H264-Nesto"},
	}
	for _, tc := range noMatchCases {
		t.Run("nomatch_"+tc.name, func(t *testing.T) {
			dec, err := eng.Evaluate(ctx, "team-boundary", tc.pm, &domain.TorrentInfo{Title: tc.title})
			if err != nil || !dec.Passed || dec.L3Score != 0 {
				t.Fatalf("%s 不应命中任何 team 权重, err=%v dec=%+v", tc.name, err, dec)
			}
		})
	}

	// 2. 合法左右边界（-HDS@CHD 同时命中 HDS 和 CHD；后段再次出现也命中；ReleaseGroupSource 词元边界命中）
	matchCases := []struct {
		name      string
		title     string
		pm        *domain.ParsedMedia
		wantScore int
	}{
		{
			name:      "dash_hds_at_chd",
			title:     "Sample.Movie.2024.1080p.WEB-DL.H264-HDS@CHD",
			wantScore: 70,
		},
		{
			name:      "prefix_hdsweb_then_dash_hds",
			title:     "Sample.Movie-HDSWEB.1080p.WEB-DL.H264-HDS",
			wantScore: 40,
		},
		{
			name:      "bracket_nest",
			title:     "[NEST] Sample.Movie.2024.1080p.WEB-DL.H264",
			wantScore: 10,
		},
		{
			name:      "cn_bracket_pter",
			title:     "【PTer】Sample.Movie.2024.1080p.WEB-DL.H264",
			wantScore: 20,
		},
		{
			name:      "rgs_biverse_at_chd",
			title:     "Sample.Movie.2024.1080p.WEB-DL.H264-Other",
			pm:        &domain.ParsedMedia{ReleaseGroupSource: "BiVerse@CHD"},
			wantScore: 30,
		},
	}
	for _, tc := range matchCases {
		t.Run("match_"+tc.name, func(t *testing.T) {
			dec, err := eng.Evaluate(ctx, "team-boundary", tc.pm, &domain.TorrentInfo{Title: tc.title})
			if err != nil || !dec.Passed || dec.L3Score != tc.wantScore {
				t.Fatalf("%s 期望 L3Score=%d, 实际 err=%v dec=%+v", tc.name, tc.wantScore, err, dec)
			}
		})
	}
}

func TestIssue245_Batch2_DDPAHighAudio(t *testing.T) {
	ctx := context.Background()
	prof := domain.StructuredFilterProfile{
		Name:    "ddpa-audio",
		Enabled: true,
		L2Tiers: []domain.L2QualityTier{{Name: "通用档"}},
		L3Weights: []domain.L3WeightRule{
			{ID: "high_audio", Label: "高规音轨", Feature: "ddp", Weight: 12},
		},
	}
	eng := NewEngine([]domain.StructuredFilterProfile{prof})

	for _, title := range []string{
		"Sample.Movie.2024.2160p.WEB-DL.H265.DDPA5.1-TestGrp",
		"Sample.Movie.2024.2160p.WEB-DL.H265.DDPA.5.1-TestGrp",
		"Sample.Movie.2024.1080p.WEB-DL.H264.DDPA2.0-TestGrp",
		"Sample.Movie.2024.1080p.WEB-DL.H264.DDPA-TestGrp",
	} {
		dec, err := eng.Evaluate(ctx, "ddpa-audio", nil, &domain.TorrentInfo{Title: title})
		if err != nil || !dec.Passed || dec.L3Score != 12 {
			t.Fatalf("%q 应命中 ddp 高规音轨并获 12 分, err=%v dec=%+v", title, err, dec)
		}
	}
}

func TestIssue245_Batch2_FinFullCompleteContextGuard(t *testing.T) {
	ctx := context.Background()
	prof := domain.StructuredFilterProfile{
		Name:    "complete-guard",
		Enabled: true,
		L2Tiers: []domain.L2QualityTier{{Name: "通用档"}},
		L3Weights: []domain.L3WeightRule{
			{ID: "comp", Label: "全集合集", Feature: "complete", Weight: 12},
		},
	}
	eng := NewEngine([]domain.StructuredFilterProfile{prof})

	// 1. 电影 / 单集 / 原盘里的 FIN / FULL 绝不能误触发全集合集
	noComplete := []struct {
		name  string
		title string
		pm    *domain.ParsedMedia
	}{
		{name: "movie_fin_nil_pm", title: "Sample.Movie.2024.FIN.1080p.WEB-DL.H264-TestGrp"},
		{name: "movie_full_nil_pm", title: "Sample.Movie.2024.2160p.WEB-DL.FULL.H265-TestGrp"},
		{name: "movie_full_metal_jacket", title: "Full.Metal.Jacket.1987.1080p.BluRay.x264-TestGrp"},
		{name: "movie_sin_fin", title: "Sin.Fin.2018.1080p.WEB-DL.H264-TestGrp"},
		{name: "movie_full_bluray_disc", title: "Sample.Movie.2024.2160p.UHD.FULL.BLURAY-TestGrp"},
		{name: "tv_season_full_bluray_disc", title: "Sample.Show.S01.2160p.UHD.FULL.BLURAY-TestGrp"},
		{name: "single_ep_fin_nil_pm", title: "Sample.Show.S01E01.FIN.1080p.WEB-DL.H264-TestGrp"},
		{name: "single_ep_full_nil_pm", title: "Sample.Show.S01E05.FULL.1080p.WEB-DL.H265-TestGrp"},
		{
			name:  "single_ep_fin_with_pm",
			title: "Sample.Show.S01E12.FIN.1080p.WEB-DL.H264-TestGrp",
			pm: func() *domain.ParsedMedia {
				s, e := 1, 12
				return &domain.ParsedMedia{Type: domain.MediaTypeTV, BeginSeason: &s, BeginEpisode: &e}
			}(),
		},
		{
			name:  "movie_pm_even_with_fin",
			title: "Sample.Movie.2024.FIN.1080p.WEB-DL-TestGrp",
			pm:    &domain.ParsedMedia{Type: domain.MediaTypeMovie},
		},
	}
	for _, tc := range noComplete {
		t.Run("no_complete_"+tc.name, func(t *testing.T) {
			dec, err := eng.Evaluate(ctx, "complete-guard", tc.pm, &domain.TorrentInfo{Title: tc.title})
			if err != nil || !dec.Passed || dec.L3Score != 0 {
				t.Fatalf("%s 不应获得全集合集加分, err=%v dec=%+v", tc.name, err, dec)
			}
		})
	}

	// 2. 剧集整季 / 多集范围 / Complete / 中文全集完结 必须正常加分
	withComplete := []struct {
		name  string
		title string
		pm    *domain.ParsedMedia
	}{
		{name: "tv_s01_fin", title: "Sample.Show.S01.FIN.1080p.WEB-DL.H264-TestGrp"},
		{name: "tv_s01_full_webdl", title: "Sample.Show.S01.FULL.1080p.WEB-DL.H265-TestGrp"},
		{name: "tv_range_e01_e12_fin", title: "Sample.Show.S01E01-E12.FIN.1080p.WEB-DL.H264-TestGrp"},
		{name: "tv_range_e01_12_full", title: "Sample.Show.S01E01-12.FULL.1080p.WEB-DL.H264-TestGrp"},
		{name: "tv_s01_complete_bluray_aac", title: "Sample.Show.S01.COMPLETE.1080p.BluRay.AAC-TestGrp"},
		{name: "zh_quanji", title: "Sample.Show.2024.全集.1080p.WEB-DL-TestGrp"},
		{name: "zh_wanjie", title: "Sample.Show.2024.全12集完结.1080p.WEB-DL-TestGrp"},
		{
			name:  "tv_pm_fin_pack",
			title: "Sample.Show.2024.FIN.1080p.WEB-DL-TestGrp",
			pm: func() *domain.ParsedMedia {
				s, b, e := 1, 1, 12
				return &domain.ParsedMedia{Type: domain.MediaTypeTV, BeginSeason: &s, BeginEpisode: &b, EndEpisode: &e}
			}(),
		},
	}
	for _, tc := range withComplete {
		t.Run("with_complete_"+tc.name, func(t *testing.T) {
			dec, err := eng.Evaluate(ctx, "complete-guard", tc.pm, &domain.TorrentInfo{Title: tc.title})
			if err != nil || !dec.Passed || dec.L3Score != 12 {
				t.Fatalf("%s 应获得全集合集 12 分, err=%v dec=%+v", tc.name, err, dec)
			}
		})
	}
}

func TestIssue245_Batch2_NoRepostCombinedAndNegation(t *testing.T) {
	ctx := context.Background()
	prof := domain.StructuredFilterProfile{
		Name:    "no-repost",
		Enabled: true,
		L1:      domain.L1HardGates{BlockNoRepost: true},
		L2Tiers: []domain.L2QualityTier{{Name: "通用档"}},
	}
	eng := NewEngine([]domain.StructuredFilterProfile{prof})

	// 应拦截（Labels 或 combined 含正向禁转/禁轉/限转）
	blockCases := []struct {
		name   string
		title  string
		desc   string
		labels []string
	}{
		{name: "label_jinzhuan", title: "Sample.Movie.2024.1080p-TestGrp", labels: []string{"禁转"}},
		{name: "label_jinzhuan_trad", title: "Sample.Movie.2024.1080p-TestGrp", labels: []string{"禁轉"}},
		{name: "label_xianzhuan", title: "Sample.Movie.2024.1080p-TestGrp", labels: []string{"限转"}},
		{name: "desc_xianzhuan_no_labels", title: "Sample.Movie.2024.1080p-TestGrp", desc: "官方作品 限转"},
		{name: "title_jinzhuan_no_labels", title: "Sample.Movie.2024.1080p[禁转]-TestGrp"},
		{name: "mixed_neg_and_pos", title: "Sample.Movie.2024.1080p-TestGrp", desc: "非禁转 本站限转"},
	}
	for _, tc := range blockCases {
		dec, err := eng.Evaluate(ctx, "no-repost", nil, &domain.TorrentInfo{
			Title:       tc.title,
			Description: tc.desc,
			Labels:      tc.labels,
		})
		if err != nil || dec.Passed || !strings.Contains(dec.RejectReason, "禁转") {
			t.Fatalf("%s 应被 BlockNoRepost 拦截, err=%v dec=%+v", tc.name, err, dec)
		}
	}

	// 否定语境应放行
	allowCases := []struct {
		name   string
		desc   string
		labels []string
	}{
		{name: "desc_fei_jinzhuan", desc: "中英字幕 非禁转"},
		{name: "desc_fei_xianzhuan", desc: "中英字幕 非限转"},
		{name: "desc_bu_xianzhuan", desc: "中英字幕 不限转"},
		{name: "desc_wu_jinzhuan", desc: "中英字幕 无禁转"},
		{name: "label_fei_jinzhuan", labels: []string{"非禁转", "中字"}},
	}
	for _, tc := range allowCases {
		dec, err := eng.Evaluate(ctx, "no-repost", nil, &domain.TorrentInfo{
			Title:       "Sample.Movie.2024.1080p-TestGrp",
			Description: tc.desc,
			Labels:      tc.labels,
		})
		if err != nil || !dec.Passed {
			t.Fatalf("%s 否定禁转/限转应放行, err=%v dec=%+v", tc.name, err, dec)
		}
	}
}

func TestIssue245_Batch2_FreeleechNonFreeTagRejection(t *testing.T) {
	ctx := context.Background()
	prof := domain.StructuredFilterProfile{
		Name:    "free-only",
		Enabled: true,
		L1:      domain.L1HardGates{RequireFreeleech: true},
		L2Tiers: []domain.L2QualityTier{{Name: "通用档"}},
		L3Weights: []domain.L3WeightRule{
			{ID: "free", Label: "免费", Feature: "freeleech", Weight: 15},
		},
	}
	eng := NewEngine([]domain.StructuredFilterProfile{prof})

	// DownloadVolumeFactor=0 但 Freeleech 为非免费标签时，绝不能 fallthrough 返回 true
	for _, tag := range []string{"普通", "50%", "30%", "未知"} {
		dec, err := eng.Evaluate(ctx, "free-only", nil, &domain.TorrentInfo{
			Title:                "Sample.Movie.2024.1080p-TestGrp",
			SiteName:             "example.com",
			Freeleech:            tag,
			DownloadVolumeFactor: 0,
		})
		if err != nil || dec.Passed {
			t.Fatalf("Freeleech=%q 时不得判为免费通过, err=%v dec=%+v", tag, err, dec)
		}
	}

	// 正常免费标签与空标签（显式 0 系数）仍通过
	for _, tag := range []string{"免费", "Free", "2xFree", ""} {
		dec, err := eng.Evaluate(ctx, "free-only", nil, &domain.TorrentInfo{
			Title:                "Sample.Movie.2024.1080p-TestGrp",
			SiteName:             "example.com",
			Freeleech:            tag,
			DownloadVolumeFactor: 0,
		})
		if err != nil || !dec.Passed || dec.L3Score != 15 {
			t.Fatalf("Freeleech=%q DownloadVolumeFactor=0 应放行并加 15 分, err=%v dec=%+v", tag, err, dec)
		}
	}
}

func TestIssue245_Batch2_MigratorAndValidateEnums(t *testing.T) {
	// 1. Migrator 映射补齐（全层级共有全局否定进入 L1；L2 正向源/编码/动态范围进入 L2Tiers）
	commonBlock := "!BDRIP & !BRRIP & !WEBRIP & !HDTV & !DVD & !DVDRIP & !HDDVD & !TVRIP & !HDRIP & !CAM & !TS & !TC & !SCR & !ENCODE"
	prof, warns := ConvertSingleLegacyGroup(LegacyRuleGroup{
		Name: "迁移全量映射",
		RuleString: "4K & PUREWEBDL & AV1 & HDR10+ & " + commonBlock +
			" > 1080P & BDRIP & VP9 & HLG & " + commonBlock +
			" > 720P & WEBRIP & HDTV & DVD & DVDRIP & HDDVD & TVRIP & HDRIP & HDRVIVID & EDR & " + commonBlock,
	}, nil)
	if len(warns) != 0 {
		t.Fatalf("迁移不应产生告警: %v", warns)
	}
	if err := ValidateStructuredFilterProfile(prof); err != nil {
		t.Fatalf("迁移生成的规则组必须通过 ValidateStructuredFilterProfile: %v", err)
	}
	wantBlocked := map[string]bool{
		"BDRIP": true, "WEBRIP": true, "HDTV": true,
		"DVD": true, "DVDRIP": true, "HDDVD": true, "TVRIP": true, "HDRIP": true,
		"CAM": true, "TS": true, "TC": true, "SCR": true, "ENCODE": true,
	}
	for _, s := range prof.L1.BlockedSources {
		delete(wantBlocked, s)
	}
	if len(wantBlocked) != 0 {
		t.Fatalf("L1.BlockedSources 缺少迁移映射: %v (got=%v)", wantBlocked, prof.L1.BlockedSources)
	}
	if len(prof.L2Tiers) != 3 {
		t.Fatalf("期望 3 个 L2 档位, got=%d", len(prof.L2Tiers))
	}
	if !hasTag(prof.L2Tiers[0].Sources, "PUREWEBDL") || !hasTag(prof.L2Tiers[0].VideoCodecs, "AV1") || !hasTag(prof.L2Tiers[0].Dynamic, "HDR10+") {
		t.Fatalf("Tier0 映射缺失: %+v", prof.L2Tiers[0])
	}
	if !hasTag(prof.L2Tiers[1].Sources, "BDRIP") || !hasTag(prof.L2Tiers[1].VideoCodecs, "VP9") || !hasTag(prof.L2Tiers[1].Dynamic, "HLG") {
		t.Fatalf("Tier1 映射缺失: %+v", prof.L2Tiers[1])
	}
	for _, src := range []string{"WEBRIP", "HDTV", "DVD", "DVDRIP", "HDDVD", "TVRIP", "HDRIP"} {
		if !hasTag(prof.L2Tiers[2].Sources, src) {
			t.Fatalf("Tier2 缺少源映射 %s: %+v", src, prof.L2Tiers[2].Sources)
		}
	}
	for _, dyn := range []string{"HDRVIVID", "EDR"} {
		if !hasTag(prof.L2Tiers[2].Dynamic, dyn) {
			t.Fatalf("Tier2 缺少动态范围映射 %s: %+v", dyn, prof.L2Tiers[2].Dynamic)
		}
	}

	// 2. ValidateStructuredFilterProfile 兼容全部历史别名与大小写、跳过空串
	validAliases := domain.StructuredFilterProfile{
		Name: "alias-valid",
		L1: domain.L1HardGates{
			BlockedResolutions: []string{"", "4K", "UHD", "4320P", "8K", "1440P", "FHD", "HD", "540P", "360P", "SD"},
			BlockedSources:     []string{"", "Remux", "REMUX", "WEBDL", "WEB-DL", "BLURAY_DISC", "BLU", "原盘", "DVD", "DVDRIP", "HDDVD", "TVRIP", "HDRIP", "ENCODE"},
		},
		L2Tiers: []domain.L2QualityTier{
			{
				Name:        "T1",
				Resolutions: []string{"", "2160p", "1440p", "1080p", "720p", "540p", "480p", "360p"},
				Sources:     []string{"", "Remux", "PUREWEBDL", "WEB-DL", "BDRIP", "BRRIP", "BluRay", "BLU", "HDTV", "DVD", "DVDRip", "HDDVD", "TVRip", "HDRip", "ENCODE"},
				VideoCodecs: []string{"", "HEVC", "H265", "H.265", "AVC", "H264", "H.264", "AV1", "VP9"},
				Dynamic:     []string{"", "DVP8", "DV P8", "DVP7", "DVP5", "DOLBY", "DV", "DoVi", "HDR10P", "HDR10Plus", "HDR10+", "HDRVivid", "EDR", "HDR", "HDR10", "HLG", "SDR"},
			},
		},
	}
	if err := ValidateStructuredFilterProfile(validAliases); err != nil {
		t.Fatalf("合法别名集合不应被拒绝: %v", err)
	}

	// 3. 非法枚举值必须拒绝
	invalidCases := []struct {
		name string
		prof domain.StructuredFilterProfile
	}{
		{
			name: "invalid_l1_res",
			prof: domain.StructuredFilterProfile{Name: "bad1", L1: domain.L1HardGates{BlockedResolutions: []string{"999p"}}},
		},
		{
			name: "invalid_l1_src",
			prof: domain.StructuredFilterProfile{Name: "bad2", L1: domain.L1HardGates{BlockedSources: []string{"BOGUS_SRC"}}},
		},
		{
			name: "invalid_l2_res",
			prof: domain.StructuredFilterProfile{Name: "bad3", L2Tiers: []domain.L2QualityTier{{Name: "T", Resolutions: []string{"123p"}}}},
		},
		{
			name: "invalid_l2_src",
			prof: domain.StructuredFilterProfile{Name: "bad4", L2Tiers: []domain.L2QualityTier{{Name: "T", Sources: []string{"UNKNOWN_SRC"}}}},
		},
		{
			name: "invalid_l2_codec",
			prof: domain.StructuredFilterProfile{Name: "bad5", L2Tiers: []domain.L2QualityTier{{Name: "T", VideoCodecs: []string{"DIVX99"}}}},
		},
		{
			name: "invalid_l2_dynamic",
			prof: domain.StructuredFilterProfile{Name: "bad6", L2Tiers: []domain.L2QualityTier{{Name: "T", Dynamic: []string{"HDR999"}}}},
		},
	}
	for _, tc := range invalidCases {
		if err := ValidateStructuredFilterProfile(tc.prof); err == nil {
			t.Fatalf("%s: 非法枚举值必须返回 error", tc.name)
		}
	}
}
