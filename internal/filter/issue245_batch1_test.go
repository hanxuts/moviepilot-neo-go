package filter

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue245_Batch1_CamTCAndScreenerHardening(t *testing.T) {
	ctx := context.Background()
	prof := domain.StructuredFilterProfile{
		Name:    "cam-cnsub-guard",
		Enabled: true,
		L1: domain.L1HardGates{
			BlockedSources:    []string{"CAM", "TS"},
			RequireChineseSub: true,
		},
		L2Tiers: []domain.L2QualityTier{
			{Name: "通用档"},
		},
	}
	eng := NewEngine([]domain.StructuredFilterProfile{prof})

	// 1. [TC] 繁体字幕标签与含高画质来源的模糊词保护（绝不误杀，且 [TC] 归为中字）
	allowCases := []struct {
		name  string
		title string
		desc  string
	}{
		{
			name:  "bracket_tc_webrip_anime",
			title: "[TestGrp] Sample.Show - 01 [WebRip 1080p HEVC-10bit AAC][TC]",
		},
		{
			name:  "subtitle_jianfan_tc",
			title: "Sample.Movie.2024.2160p.UHD.BluRay.REMUX.DV.HDR10.Atmos-TestGrp",
			desc:  "[简繁/TC字幕]",
		},
		{
			name:  "subtitle_chs_and_tc",
			title: "Sample.Movie.2024.1080p.WEB-DL.H264.AAC-TestGrp",
			desc:  "[CHS&TC]",
		},
		{
			name:  "paren_tc",
			title: "Sample.Movie.2024.1080p.WEB-DL.H264-TestGrp (TC)",
		},
		{
			name:  "bluray_x264_tc_highsrc",
			title: "Sample.Movie.2024.1080p.BluRay.x264.TC-TestGrp",
			desc:  "中英字幕",
		},
		{
			name:  "webdl_x264_ts_highsrc",
			title: "Sample.Movie.2024.1080p.WEB-DL.x264.TS-TestGrp",
			desc:  "中英字幕",
		},
		{
			name:  "web_hyphen_rip_x264_ts_highsrc",
			title: "Sample.Movie.2024.1080p.WEB-Rip.x264.TS-TestGrp",
			desc:  "中英字幕",
		},
		{
			name:  "title_body_cam_webdl",
			title: "Body.Cam.2020.1080p.WEB-DL.H264-TestGrp",
			desc:  "中英字幕",
		},
		{
			name:  "title_body_cam_no_highsrc",
			title: "Body.Cam.2020.1080p.H264-TestGrp",
			desc:  "中英字幕",
		},
		{
			name:  "title_night_cam_tv_season",
			title: "Night.Cam.S01E01.1080p.H264-TestGrp",
			desc:  "中英字幕",
		},
		{
			name:  "mpeg_ts_container_and_lowercase_ts_ext",
			title: "Sample.Movie.2024.1080p.MPEG-TS.H264-TestGrp.ts",
			desc:  "中英字幕",
		},
	}
	for _, tc := range allowCases {
		t.Run("allow_"+tc.name, func(t *testing.T) {
			dec, err := eng.Evaluate(ctx, "cam-cnsub-guard", nil, &domain.TorrentInfo{
				Title:       tc.title,
				Description: tc.desc,
			})
			if err != nil || !dec.Passed {
				t.Fatalf("%s 应放行，实际 err=%v dec=%+v", tc.name, err, dec)
			}
		})
	}

	// 2. 显式不可豁免枪版词 + 无高画质来源模糊枪版词 + 收紧大写 .TS 必须拦截
	blockCases := []struct {
		name  string
		title string
		rt    string
	}{
		{name: "strict_hd_ts_even_with_webdl", title: "Sample.Movie.2024.1080p.WEB-DL.HD-TS.x264-TestGrp"},
		{name: "strict_hd_cam", title: "Sample.Movie.2024.1080p.HD-CAM.x264-TestGrp"},
		{name: "strict_hd_tc", title: "Sample.Movie.2024.1080p.HD-TC.x264-TestGrp"},
		{name: "strict_camrip", title: "Sample.Movie.2024.CAMRip.x264-TestGrp"},
		{name: "strict_tsrip", title: "Sample.Movie.2024.TSRip.x264-TestGrp"},
		{name: "strict_tcrip", title: "Sample.Movie.2024.TCRip.x264-TestGrp"},
		{name: "strict_telesync", title: "Sample.Movie.2024.Telesync.x264-TestGrp"},
		{name: "strict_telecine", title: "Sample.Movie.2024.Telecine.x264-TestGrp"},
		{name: "strict_dvdscr", title: "Sample.Movie.2024.DVDSCR.x264-TestGrp"},
		{name: "strict_bdscr", title: "Sample.Movie.2024.BDScr.x264-TestGrp"},
		{name: "strict_webscr", title: "Sample.Movie.2024.WEB-Scr.x264-TestGrp"},
		{name: "strict_predvd", title: "Sample.Movie.2024.PreDVD.x264-TestGrp"},
		{name: "strict_pdvd", title: "Sample.Movie.2024.PDVD.x264-TestGrp"},
		{name: "amb_cam_no_highsrc", title: "Sample.Movie.2024.1080p.CAM.x264-TestGrp"},
		{name: "amb_screener_no_highsrc", title: "Sample.Movie.2024.Screener.x264-TestGrp"},
		{name: "amb_workprint_no_highsrc", title: "Sample.Movie.2024.Workprint.x264-TestGrp"},
		{name: "amb_tc_no_highsrc_no_bracket", title: "Sample.Movie.2024.TC.XviD-TestGrp"},
		{name: "bare_upper_ts_at_end", title: "Sample.Movie.2024.1080p.TS"},
		{name: "bare_upper_ts_before_space", title: "Sample.Movie.2024.TS [中字]"},
		{name: "pm_rt_cam", title: "Sample.Movie.2024.1080p-TestGrp", rt: "CAM"},
	}
	for _, tc := range blockCases {
		t.Run("block_"+tc.name, func(t *testing.T) {
			var pm *domain.ParsedMedia
			if tc.rt != "" {
				pm = &domain.ParsedMedia{ResourceType: tc.rt}
			}
			dec, err := eng.Evaluate(ctx, "cam-cnsub-guard", pm, &domain.TorrentInfo{
				Title:       tc.title,
				Description: "中英字幕",
			})
			if err != nil || dec.Passed || !strings.Contains(dec.RejectReason, "禁用片源") {
				t.Fatalf("%s 应被拦截，实际 err=%v dec=%+v", tc.name, err, dec)
			}
		})
	}
}

func TestIssue245_Batch1_DVDSplitHDDVDTVRipHDRipAndNegationIsolation(t *testing.T) {
	ctx := context.Background()
	eng := NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "dvd-block-disc-only",
			Enabled: true,
			L1:      domain.L1HardGates{BlockedSources: []string{"DVD"}},
		},
		{
			Name:    "dvd-block-rip-only",
			Enabled: true,
			L1:      domain.L1HardGates{BlockedSources: []string{"DVDRip"}},
		},
		{
			Name:    "remux-hdtv-webdl-block",
			Enabled: true,
			L1:      domain.L1HardGates{BlockedSources: []string{"REMUX", "HDTV", "WEB-DL"}},
		},
		{
			Name:    "source-match-tiers",
			Enabled: true,
			L2Tiers: []domain.L2QualityTier{
				{Name: "HDDVD", Sources: []string{"HDDVD"}},
				{Name: "TVRip", Sources: []string{"TVRip"}},
				{Name: "HDRip", Sources: []string{"HDRip"}},
				{Name: "HDTV", Sources: []string{"HDTV"}},
				{Name: "DVD", Sources: []string{"DVD"}},
				{Name: "DVDRip", Sources: []string{"DVDRip"}},
				{Name: "ENCODE", Sources: []string{"ENCODE"}},
			},
		},
	})

	// 1. HDDVD 绝不被 DVD / DVDRip 拦截，且准确落入 HDDVD 档
	for _, prof := range []string{"dvd-block-disc-only", "dvd-block-rip-only"} {
		dec, err := eng.Evaluate(ctx, prof, &domain.ParsedMedia{ResourceType: "HDDVD"}, &domain.TorrentInfo{
			Title: "Sample.Movie.2020.1080p.HDDVD.x264-TestGrp",
		})
		if err != nil || !dec.Passed {
			t.Fatalf("HDDVD 不得被 %s 误杀: err=%v dec=%+v", prof, err, dec)
		}
	}
	decHD, _ := eng.Evaluate(ctx, "source-match-tiers", &domain.ParsedMedia{ResourceType: "HDDVD"}, &domain.TorrentInfo{
		Title: "Sample.Movie.2020.1080p.HD-DVD.x264-TestGrp",
	})
	if !decHD.Passed || decHD.TierName != "HDDVD" {
		t.Fatalf("HD-DVD 应命中 HDDVD 档且不落入 ENCODE, dec=%+v", decHD)
	}

	// 2. DVD 原盘 vs DVDRip 压制精确拆清
	for _, discTitle := range []string{
		"Sample.Movie.2005.480p.DVD5.x264-TestGrp",
		"Sample.Movie.2005.480p.DVD9.HEVC-TestGrp",
		"Sample.Movie.2005.VIDEO_TS-TestGrp",
	} {
		decBlockDisc, _ := eng.Evaluate(ctx, "dvd-block-disc-only", nil, &domain.TorrentInfo{Title: discTitle})
		if decBlockDisc.Passed {
			t.Fatalf("DVD 原盘 %q 应被 BlockedSources:[DVD] 拦截", discTitle)
		}
		decAllowRipRule, _ := eng.Evaluate(ctx, "dvd-block-rip-only", nil, &domain.TorrentInfo{Title: discTitle})
		if !decAllowRipRule.Passed {
			t.Fatalf("DVD 原盘 %q 不应被 BlockedSources:[DVDRip] 误杀", discTitle)
		}
	}
	for _, ripTitle := range []string{
		"Sample.Movie.2005.480p.DVDRip.x264-TestGrp",
		"Sample.Movie.2005.480p.DVD-Rip.x264-TestGrp",
		"Sample.Movie.2005.VCD-TestGrp",
	} {
		decBlockRip, _ := eng.Evaluate(ctx, "dvd-block-rip-only", nil, &domain.TorrentInfo{Title: ripTitle})
		if decBlockRip.Passed {
			t.Fatalf("DVD 压制 %q 应被 BlockedSources:[DVDRip] 拦截", ripTitle)
		}
		decAllowDiscRule, _ := eng.Evaluate(ctx, "dvd-block-disc-only", nil, &domain.TorrentInfo{Title: ripTitle})
		if !decAllowDiscRule.Passed {
			t.Fatalf("DVD 压制 %q 不应被 BlockedSources:[DVD] 误杀", ripTitle)
		}
	}

	// 3. TVRip / HDTVRip / PDTV / DSR / SATRip / DVBRip / HDRip / hdtvraw 对齐
	tvRipCases := []string{
		"Sample.Movie.2024.1080p.TVRip.x264-TestGrp",
		"Sample.Movie.2024.1080p.HDTVRip.x264-TestGrp",
		"Sample.Movie.2024.720p.PDTV.x264-TestGrp",
		"Sample.Movie.2024.720p.DSR.x264-TestGrp",
		"Sample.Movie.2024.720p.SATRip.x264-TestGrp",
		"Sample.Movie.2024.720p.DVBRip.x264-TestGrp",
	}
	for _, title := range tvRipCases {
		dec, _ := eng.Evaluate(ctx, "source-match-tiers", nil, &domain.TorrentInfo{Title: title})
		if !dec.Passed || dec.TierName != "TVRip" {
			t.Fatalf("%q 期望命中 TVRip 档, dec=%+v", title, dec)
		}
	}
	decHDRip, _ := eng.Evaluate(ctx, "source-match-tiers", nil, &domain.TorrentInfo{Title: "Sample.Movie.2024.1080p.HDRip.x264-TestGrp"})
	if !decHDRip.Passed || decHDRip.TierName != "HDRip" {
		t.Fatalf("HDRip 期望命中 HDRip 档, dec=%+v", decHDRip)
	}
	decHDTVRaw, _ := eng.Evaluate(ctx, "source-match-tiers", nil, &domain.TorrentInfo{Title: "Sample.Show.1080p.HDTVRaw.H264-TestGrp"})
	if !decHDTVRaw.Passed || decHDTVRaw.TierName != "HDTV" {
		t.Fatalf("HDTVRaw 期望命中 HDTV 档, dec=%+v", decHDTVRaw)
	}

	// 4. 副标题否定与音轨引用隔离（含DVD国配 / 非DVDRip / 非REMUX直出 / 非HDTV / 非WEB-DL）
	subtitleSafeCases := []struct {
		prof  string
		title string
		desc  string
		neg   domain.NegatedFeatures
	}{
		{"dvd-block-disc-only", "Sample.Movie.2009.1080p.BluRay.x264-TestGrp", "中英字幕 含DVD国配", domain.NegatedFeatures{}},
		{"dvd-block-rip-only", "Sample.Movie.2009.1080p.BluRay.x264-TestGrp", "中英字幕 非DVDRip", domain.NegatedFeatures{}},
		{"remux-hdtv-webdl-block", "Sample.Show.S01E01.2160p.BDRip.HEVC-TestGrp", "中英字幕 非REMUX直出 非HDTV 非WEB-DL", domain.NegatedFeatures{NoRemux: true}},
	}
	for _, tc := range subtitleSafeCases {
		dec, err := eng.Evaluate(ctx, tc.prof, &domain.ParsedMedia{Negated: tc.neg}, &domain.TorrentInfo{
			Title:       tc.title,
			Description: tc.desc,
		})
		if err != nil || !dec.Passed {
			t.Fatalf("副标题噪音 (%q, %q) 不应被 %s 误杀: err=%v dec=%+v", tc.title, tc.desc, tc.prof, err, dec)
		}
	}
}

func TestIssue245_Batch1_SourceCodecPriorityPureWebDLAndBluRayAV1(t *testing.T) {
	prof := domain.StructuredFilterProfile{
		Name:    "source-priority",
		Enabled: true,
		L2Tiers: []domain.L2QualityTier{
			{Name: "BLU原盘", Sources: []string{"BLU"}},
			{Name: "纯正WEB-DL", Sources: []string{"PUREWEBDL"}},
			{Name: "WEB广义", Sources: []string{"WEB-DL"}},
			{Name: "BDRIP", Sources: []string{"BDRIP"}},
			{Name: "ENCODE", Sources: []string{"ENCODE"}},
		},
		L3Weights: []domain.L3WeightRule{
			{ID: "pure_web", Label: "纯正 WEB-DL", Feature: "pure_webdl", Weight: 10},
		},
	}

	// 1. WEB.x264 / WEB_Rip 不进 PUREWEBDL，不进 ENCODE，落入 WEB广义
	for _, title := range []string{
		"Sample.Movie.2024.1080p.WEB.x264-TestGrp",
		"Sample.Movie.2024.2160p.WEB.x265-TestGrp",
		"Sample.Movie.2024.2160p.WEB_Rip.H265-TestGrp",
		"Sample.Movie.2024.2160p.WEB.Rip.H265-TestGrp",
	} {
		dec := EvaluateProfile(prof, nil, &domain.TorrentInfo{Title: title})
		if !dec.Passed || dec.TierName != "WEB广义" || dec.L3Score != 0 {
			t.Fatalf("%q 应落入 WEB广义且 L3Score=0, dec=%+v", title, dec)
		}
	}

	// 2. Scene 裸 WEB.H264 保留为 WEB-DL（在 WEB广义），但不混入 PUREWEBDL
	decBareWeb := EvaluateProfile(prof, &domain.ParsedMedia{ResourceType: "WEB-DL"}, &domain.TorrentInfo{
		Title: "Sample.Show.S01E01.1080p.WEB.H264.DDP5.1-TestGrp",
	})
	if !decBareWeb.Passed || decBareWeb.TierName != "WEB广义" || decBareWeb.L3Score != 0 {
		t.Fatalf("Scene 裸 WEB 不得混入 PUREWEBDL, dec=%+v", decBareWeb)
	}

	// 3. 显式 WEB-DL / WEB_DL / WEB.DL + 副标题 对比WEBRip 仍命中 PUREWEBDL
	for _, title := range []string{
		"Sample.Movie.2024.1080p.WEB-DL.H264-TestGrp",
		"Sample.Movie.2024.1080p.WEB_DL.H264-TestGrp",
		"Sample.Movie.2024.1080p.WEB.DL.H264-TestGrp",
	} {
		dec := EvaluateProfile(prof, nil, &domain.TorrentInfo{
			Title:       title,
			Description: "中英字幕 对比WEBRip码率更高",
		})
		if !dec.Passed || dec.TierName != "纯正WEB-DL" || dec.L3Score != 10 {
			t.Fatalf("%q 应保留 纯正WEB-DL 并得 +10 分, dec=%+v", title, dec)
		}
	}

	// 4. BluRay + AV1 纳入 BDRIP/ENCODE，绝不误判为 BLU 原盘；WEB-DL AV1 不受污染
	decBDAV1 := EvaluateProfile(prof, nil, &domain.TorrentInfo{Title: "Sample.Movie.2024.2160p.UHD.BluRay.AV1.DV-TestGrp"})
	if !decBDAV1.Passed || decBDAV1.TierName != "BDRIP" {
		t.Fatalf("UHD.BluRay.AV1 应命中 BDRIP 而非 BLU 原盘, dec=%+v", decBDAV1)
	}
	decWebAV1 := EvaluateProfile(prof, nil, &domain.TorrentInfo{Title: "Sample.Movie.2024.2160p.WEB-DL.AV1.DV-TestGrp"})
	if !decWebAV1.Passed || decWebAV1.TierName != "纯正WEB-DL" {
		t.Fatalf("WEB-DL.AV1 应保持 纯正WEB-DL, dec=%+v", decWebAV1)
	}

	// 5. 无编码词但带无损原盘音轨（hasDiscAudio）的 UHD BluRay 真原盘命中 BLU；仅普通 DTS 落入 BDRIP
	decDiscAudio := EvaluateProfile(prof, nil, &domain.TorrentInfo{
		Title: "Sample.Movie.2020.2160p.UHD.BluRay.TrueHD.7.1.Atmos.DV-TestGrp",
	})
	if !decDiscAudio.Passed || decDiscAudio.TierName != "BLU原盘" {
		t.Fatalf("带无损原盘音轨的无编码词 UHD BluRay 必须命中 BLU原盘, dec=%+v", decDiscAudio)
	}
	decDTSOnly := EvaluateProfile(prof, nil, &domain.TorrentInfo{
		Title: "Sample.Movie.2020.1080p.BluRay.DTS-TestGrp",
	})
	if !decDTSOnly.Passed || decDTSOnly.TierName != "BDRIP" {
		t.Fatalf("仅裸 DTS 的无编码词 1080p BluRay 应落入 BDRIP, dec=%+v", decDTSOnly)
	}
}

func TestIssue245_Batch1_ResolutionContext4KRemasteredAndMissingTokens(t *testing.T) {
	prof := domain.StructuredFilterProfile{
		Name:    "res-audit",
		Enabled: true,
		L1: domain.L1HardGates{
			BlockedResolutions: []string{"480p"},
		},
		L2Tiers: []domain.L2QualityTier{
			{Name: "4K档", Resolutions: []string{"2160p"}},
			{Name: "1440p档", Resolutions: []string{"1440p"}},
			{Name: "1080p档", Resolutions: []string{"1080p"}},
			{Name: "720p档", Resolutions: []string{"720p"}},
			{Name: "540p档", Resolutions: []string{"540p"}},
			{Name: "360p档", Resolutions: []string{"360p"}},
		},
	}

	// 1. 主标题 2160p + 副标题 "另附480p花絮" 不得触发 blocked_resolutions: ["480p"]
	decExtra := EvaluateProfile(prof, &domain.ParsedMedia{ResourcePix: "2160p"}, &domain.TorrentInfo{
		Title:       "Sample.Movie.2024.2160p.WEB-DL.H265-TestGrp",
		Description: "中英字幕 另附480p花絮",
	})
	if !decExtra.Passed || decExtra.TierName != "4K档" {
		t.Fatalf("副标题花絮分辨率不得污染主分辨率或触发黑名单, dec=%+v", decExtra)
	}

	// 2. 4K Remastered / 4K修复 / 4K重制 豁免（绝不命中 4K档）
	for _, title := range []string{
		"Sample.Movie.1995.1080p.BluRay.x265.4K.Remastered-TestGrp",
		"Sample.Movie.1995.1080p.BluRay.x265.4K修复-TestGrp",
		"Sample.Movie.1995.1080p.BluRay.x265.4K重制-TestGrp",
	} {
		dec := EvaluateProfile(prof, &domain.ParsedMedia{ResourcePix: "1080p"}, &domain.TorrentInfo{Title: title})
		if !dec.Passed || dec.TierName != "1080p档" {
			t.Fatalf("%q 应命中 1080p档 而非 4K档, dec=%+v", title, dec)
		}
	}

	// 3. 补全分辨率词元：1440p / 540p / 360p / 4320p / 8k / bd1080p / bd2160p / bd720p / 3840x2160 / 1920x1080 / 1280x720 / 2k
	resCases := []struct {
		title string
		want  string
	}{
		{"Sample.Movie.2024.4320p.WEB-DL.H265-TestGrp", "4K档"},
		{"Sample.Movie.2024.8K.WEB-DL.H265-TestGrp", "4K档"},
		{"Sample.Movie.2024.bd2160p.UHD.BluRay.HEVC-TestGrp", "4K档"},
		{"Sample.Movie.2024.3840x2160.WEB-DL.H265-TestGrp", "4K档"},
		{"Sample.Movie.2024.1440p.WEB-DL.VP9-TestGrp", "1440p档"},
		{"Sample.Movie.2024.bd1080p.BluRay.x264-TestGrp", "1080p档"},
		{"Sample.Movie.2024.1920x1080.BluRay.x264-TestGrp", "1080p档"},
		{"Sample.Movie.2024.2K.WEB-DL.H264-TestGrp", "1080p档"},
		{"Sample.Movie.2024.bd720p.BluRay.x264-TestGrp", "720p档"},
		{"Sample.Movie.2024.1280x720.WEB-DL.H264-TestGrp", "720p档"},
		{"Sample.Movie.2024.540p.WEB-DL.H264-TestGrp", "540p档"},
		{"Sample.Movie.2024.360p.WEB-DL.H264-TestGrp", "360p档"},
	}
	for _, tc := range resCases {
		dec := EvaluateProfile(prof, nil, &domain.TorrentInfo{Title: tc.title})
		if !dec.Passed || dec.TierName != tc.want {
			t.Fatalf("%q 期望命中 %s, dec=%+v", tc.title, tc.want, dec)
		}
	}
}

func TestIssue245_Batch1_StrictChineseSubAndDotSeparators(t *testing.T) {
	cnProf := domain.StructuredFilterProfile{
		Name:    "strict-cnsub",
		Enabled: true,
		L1:      domain.L1HardGates{RequireChineseSub: true},
	}
	mandarinProf := domain.StructuredFilterProfile{
		Name:    "mandarin",
		Enabled: true,
		L1:      domain.L1HardGates{RequireMandarin: true},
	}

	// Owner 拍板：国语/國語/国配不再充当中字；无字/纯生肉/未收录/未附/缺/禁必须拦截
	rejectTitles := []struct {
		title string
		desc  string
	}{
		{"Sample.Movie.2024.1080p.WEB-DL.H264.国语-TestGrp", "无字"},
		{"Sample.Movie.2024.1080p.WEB-DL.H264.國語-TestGrp", ""},
		{"Sample.Movie.2024.1080p.WEB-DL.H264.国配-TestGrp", ""},
		{"Sample.Movie.2024.1080p.WEB-DL.H264-TestGrp", "纯生肉"},
		{"Sample.Movie.2024.1080p.WEB-DL.H264-TestGrp", "未收录中字"},
		{"Sample.Movie.2024.1080p.WEB-DL.H264-TestGrp", "未附简繁字幕"},
		{"Sample.Movie.2024.1080p.WEB-DL.H264-TestGrp", "缺中字"},
		{"Sample.Movie.2024.1080p.WEB-DL.H264-TestGrp", "无字 国粤双语"},
	}
	for _, tc := range rejectTitles {
		if dec := EvaluateProfile(cnProf, nil, &domain.TorrentInfo{Title: tc.title, Description: tc.desc}); dec.Passed {
			t.Fatalf("RequireChineseSub 必须拦截 (%q, %q), dec=%+v", tc.title, tc.desc, dec)
		}
	}

	// 国语仍正常命中 RequireMandarin
	if dec := EvaluateProfile(mandarinProf, nil, &domain.TorrentInfo{
		Title:       "Sample.Movie.2024.1080p.WEB-DL.H264.国语-TestGrp",
		Description: "无字",
	}); !dec.Passed {
		t.Fatalf("RequireMandarin 应放行国语无字资源, dec=%+v", dec)
	}

	// 点分隔 zh.cn / zh.tw / zh.hans / zh.hant 正常放行 RequireChineseSub
	for _, tag := range []string{"zh.cn", "zh.tw", "zh.hans", "zh.hant"} {
		dec := EvaluateProfile(cnProf, nil, &domain.TorrentInfo{
			Title: "Sample.Movie.2024.1080p.WEB-DL.H264." + tag + "-TestGrp",
		})
		if !dec.Passed {
			t.Fatalf("点分隔中字标签 %q 应通过 RequireChineseSub, dec=%+v", tag, dec)
		}
	}
}

func TestIssue245_Batch1_DVSubNoiseSiteTagsDynSDRAndHints(t *testing.T) {
	// 1. 副标题对比HDR / 洗自BluRay / 对比SDR 不误改 DVP5 且不误得 HDR/SDR
	prof := domain.StructuredFilterProfile{
		Name:    "dv-sdr-guard",
		Enabled: true,
		L1:      domain.L1HardGates{BlockDVP5: true},
		L2Tiers: []domain.L2QualityTier{
			{Name: "SDR档", Dynamic: []string{"SDR"}},
			{Name: "兜底档"},
		},
		L3Weights: []domain.L3WeightRule{
			{ID: "dvp8", Label: "P8", Feature: "dvp8", Weight: 20},
			{ID: "hdr", Label: "HDR", Feature: "hdr", Weight: 10},
			{ID: "sdr", Label: "SDR", Feature: "sdr", Weight: 5},
		},
	}

	for _, desc := range []string{"中英字幕 对比HDR", "中英字幕 洗自BluRay", "中英字幕 对比SDR"} {
		dec := EvaluateProfile(prof, nil, &domain.TorrentInfo{
			Title:       "Sample.Movie.2024.2160p.WEB-DL.DV.H265-TestGrp",
			Description: desc,
		})
		if dec.Passed || !strings.Contains(dec.RejectReason, "DVP5") {
			t.Fatalf("WEB-DL.DV + %q 应判定为 DVP5 并被 BlockDVP5 拦截, dec=%+v", desc, dec)
		}
	}

	// 2. dynSDR 与 l3FeatSDR 必须排除 Dolby 与 HDR（即使带 SDR 噪点）
	sdrCheckProf := domain.StructuredFilterProfile{
		Name:    "sdr-only",
		Enabled: true,
		L2Tiers: []domain.L2QualityTier{
			{Name: "SDR档", Dynamic: []string{"SDR"}},
		},
		L3Weights: []domain.L3WeightRule{
			{ID: "sdr", Label: "SDR", Feature: "sdr", Weight: 10},
		},
	}
	if dec := EvaluateProfile(sdrCheckProf, nil, &domain.TorrentInfo{
		Title:       "Sample.Movie.2024.2160p.WEB-DL.DV.HDR10.H265-TestGrp",
		Description: "对比SDR",
	}); dec.Passed {
		t.Fatalf("DV+HDR10 资源即使副标题写对比SDR 也不得命中 SDR 档位, dec=%+v", dec)
	}

	// 3. EP5 / SP5 / MP5 不得误置 ftP5Hint；dvhe_08 / dvhe-08 识别
	for _, title := range []string{
		"Sample.Show.S01EP5.1080p.WEB-DL.H265-TestGrp",
		"Sample.Show.SP5.1080p.WEB-DL.H265-TestGrp",
		"Sample.Show.MP5.1080p.WEB-DL.H265-TestGrp",
	} {
		bits := scanCombinedTokens(title)
		if (bits & ftP5Hint) != 0 {
			t.Fatalf("%q 不应置位 ftP5Hint", title)
		}
	}
	if got := ClassifyDVProfile("Sample.Movie.2024.2160p.DV.dvhe_08-TestGrp", "", domain.NegatedFeatures{}); got != DVP8 {
		t.Fatalf("dvhe_08 应识别为 DVP8, got=%s", got)
	}
	if got := ClassifyDVProfile("Sample.Movie.2024.2160p.DV.dvhe-08-TestGrp", "", domain.NegatedFeatures{}); got != DVP8 {
		t.Fatalf("dvhe-08 应识别为 DVP8, got=%s", got)
	}

	// 4. site_tags (ti.Labels) 中的 Dolby Vision / 杜比视界透传
	//    - WEB-DL + Labels=["杜比视界"] -> DVP5 (被 BlockDVP5 拦截)
	decLabelP5 := EvaluateProfile(prof, nil, &domain.TorrentInfo{
		Title:  "Sample.Movie.2024.2160p.WEB-DL.H265.DDP5.1-TestGrp",
		Labels: []string{"杜比视界"},
	})
	if decLabelP5.Passed || !strings.Contains(decLabelP5.RejectReason, "DVP5") {
		t.Fatalf("Labels=[杜比视界] + WEB-DL 无HDR 应识别为 DVP5 并拦截, dec=%+v", decLabelP5)
	}
	//    - WEB-DL HDR10 + Labels=["Dolby Vision"] -> DVP8 (放行且得 DVP8+HDR 分)
	decLabelP8 := EvaluateProfile(prof, nil, &domain.TorrentInfo{
		Title:  "Sample.Movie.2024.2160p.WEB-DL.HDR10.H265.DDP5.1-TestGrp",
		Labels: []string{"Dolby Vision"},
	})
	if !decLabelP8.Passed || decLabelP8.L3Score != 30 {
		t.Fatalf("Labels=[Dolby Vision] + WEB-DL HDR10 应识别为 DVP8 并获 30 分, dec=%+v", decLabelP8)
	}
	//    - 否定标签 ["无杜比视界"] 不触发 DV
	decLabelNeg := EvaluateProfile(prof, nil, &domain.TorrentInfo{
		Title:  "Sample.Movie.2024.2160p.WEB-DL.H265.DDP5.1-TestGrp",
		Labels: []string{"无杜比视界"},
	})
	if !decLabelNeg.Passed {
		t.Fatalf("Labels=[无杜比视界] 不应判为 DVP5, dec=%+v", decLabelNeg)
	}
}
