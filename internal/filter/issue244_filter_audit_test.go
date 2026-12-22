package filter

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue244_ScannerSeparatorsHyphensBitDepthAndISO(t *testing.T) {
	t.Run("codec_separators_dash_underscore_dot", func(t *testing.T) {
		cases := []struct {
			name        string
			title       string
			wantSet     uint64
			wantNotSet  uint64
			wantBDDisc  bool
			wantExtMask uint64
		}{
			{
				name:       "x_dash_264",
				title:      "Sample.Movie.2020.1080p.BluRay.x-264-TestGrp",
				wantSet:    ftBluRay | ft1080P | ftH264 | ftBDEncode,
				wantBDDisc: false,
			},
			{
				name:       "x_underscore_264",
				title:      "Sample.Movie.2020.1080p.BluRay.x_264-TestGrp",
				wantSet:    ftBluRay | ft1080P | ftH264 | ftBDEncode,
				wantBDDisc: false,
			},
			{
				name:       "x_dash_265",
				title:      "Sample.Movie.2020.1080p.BluRay.x-265-TestGrp",
				wantSet:    ftBluRay | ft1080P | ftH265 | ftBDEncode,
				wantBDDisc: false,
			},
			{
				name:       "x_underscore_265",
				title:      "Sample.Movie.2020.1080p.BluRay.x_265-TestGrp",
				wantSet:    ftBluRay | ft1080P | ftH265 | ftBDEncode,
				wantBDDisc: false,
			},
			{
				name:       "h_dash_264_no_bdencode",
				title:      "Sample.Movie.2020.1080p.BluRay.H-264.TrueHD-TestGrp",
				wantSet:    ftBluRay | ft1080P | ftH264,
				wantNotSet: ftBDEncode,
				wantBDDisc: true,
			},
			{
				name:       "h_underscore_264_no_bdencode",
				title:      "Sample.Movie.2020.1080p.BluRay.H_264.DTS-HD.MA-TestGrp",
				wantSet:    ftBluRay | ft1080P | ftH264,
				wantNotSet: ftBDEncode,
				wantBDDisc: true,
			},
			{
				name:       "h_dash_265_no_bdencode_uhd_disc",
				title:      "Sample.Movie.2020.2160p.UHD.BluRay.H-265.TrueHD.7.1-TestGrp",
				wantSet:    ftBluRay | ft4K | ftH265 | ftHEVCOnly,
				wantNotSet: ftBDEncode,
				wantBDDisc: true,
			},
			{
				name:       "h_underscore_265_no_bdencode_uhd_disc",
				title:      "Sample.Movie.2020.2160p.UHD.BluRay.H_265.DTS-HD.MA-TestGrp",
				wantSet:    ftBluRay | ft4K | ftH265 | ftHEVCOnly,
				wantNotSet: ftBDEncode,
				wantBDDisc: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				bits, ext := scanTokensExt(tc.title)
				if (bits & tc.wantSet) != tc.wantSet {
					t.Fatalf("%q 缺失期望位: got=0x%x want=0x%x", tc.title, bits, tc.wantSet)
				}
				if tc.wantNotSet != 0 && (bits&tc.wantNotSet) != 0 {
					t.Fatalf("%q 不应置位 0x%x: got=0x%x", tc.title, tc.wantNotSet, bits)
				}
				if (ext & tc.wantExtMask) != tc.wantExtMask {
					t.Fatalf("%q 扩展位缺失: got=0x%x want=0x%x", tc.title, ext, tc.wantExtMask)
				}
				if got := isBlurayDiscFast(tc.title, bits); got != tc.wantBDDisc {
					t.Fatalf("isBlurayDiscFast(%q) = %v, want %v", tc.title, got, tc.wantBDDisc)
				}
			})
		}
	})

	t.Run("hyphenated_rip_and_disc_tokens_and_minibd", func(t *testing.T) {
		ripCases := []struct {
			title   string
			wantBit uint64
		}{
			{"Sample.Movie.2020.1080p.BluRay.BD-Rip.H264-TestGrp", ftBDRipAll | ftBDEncode},
			{"Sample.Movie.2020.1080p.BR-Rip.H264-TestGrp", ftBDRipAll | ftBDEncode},
			{"Sample.Movie.2020.1080p.BluRay.BD_Rip.H264-TestGrp", ftBDRipAll | ftBDEncode},
			{"Sample.Movie.2020.1080p.BR_Rip.H264-TestGrp", ftBDRipAll | ftBDEncode},
			{"Sample.Movie.2020.1080p.MiniBD.H264-TestGrp", ftBDRipAll | ftBDEncode},
			{"Sample.Movie.2020.1080p.Mini-BD.AVC-TestGrp", ftBDRipAll | ftBDEncode},
			{"Sample.Movie.2020.1080p.Mini_BD.AVC-TestGrp", ftBDRipAll | ftBDEncode},
			{"Sample.Movie.2020.1080p.MiniBD.ISO-TestGrp", ftBDRipAll | ftBDEncode},
			{"Sample.Movie.2020.1080p.BluRay.MiniBD.ISO-TestGrp", ftBDRipAll | ftBDEncode},
		}
		for _, tc := range ripCases {
			bits := scanCombinedTokens(tc.title)
			if (bits & tc.wantBit) != tc.wantBit {
				t.Fatalf("%q 未置位压制标志: got=0x%x want=0x%x", tc.title, bits, tc.wantBit)
			}
			if (bits & ftBDDisc) != 0 {
				t.Fatalf("%q 属于重编码压制，不应置位 ftBDDisc (bits=0x%x)", tc.title, bits)
			}
			if isBlurayDiscFast(tc.title, bits) {
				t.Fatalf("%q 属于压制资源，不应判为蓝光原盘", tc.title)
			}
		}

		discCases := []string{
			"Sample.Movie.2020.1080p.BD-25.AVC-TestGrp",
			"Sample.Movie.2020.1080p.BD-50.AVC-TestGrp",
			"Sample.Movie.2020.2160p.BD-66.HEVC-TestGrp",
			"Sample.Movie.2020.2160p.BD-100.HEVC-TestGrp",
		}
		for _, title := range discCases {
			bits := scanCombinedTokens(title)
			if (bits & ftBDDisc) == 0 {
				t.Fatalf("%q 应置位 ftBDDisc (bits=0x%x)", title, bits)
			}
			if !isBlurayDiscFast(title, bits) {
				t.Fatalf("%q 应判定为蓝光原盘", title)
			}
		}
	})

	t.Run("hi10p_ma10p_encode_vs_bare_10bit_uhd_disc", func(t *testing.T) {
		// Hi10P / Ma10p / Ma10 / Ma10p_1080p 必须置位 ftBDEncode 并阻止误判原盘
		for _, title := range []string{
			"Sample.Movie.2020.1080p.BluRay.Hi10P.FLAC-TestGrp",
			"Sample.Movie.2020.1080p.BluRay.Hi10.FLAC-TestGrp",
			"Sample.Movie.2020.1080p.BluRay.Ma10p.FLAC-TestGrp",
			"Sample.Movie.2020.1080p.BluRay.Ma10.FLAC-TestGrp",
			"[TestGrp] Sample Movie [Ma10p_1080p][HEVC][FLAC]",
			"[TestGrp] Sample Movie [Ma10_1080p][HEVC][FLAC]",
		} {
			bits := scanCombinedTokens(title)
			if (bits & ftBDEncode) == 0 {
				t.Fatalf("%q 应置位 ftBDEncode", title)
			}
			if isBlurayDiscFast(title, bits) {
				t.Fatalf("%q 属于重编码压制，不应判为原盘", title)
			}
		}

		// 绝对红线：裸 10bit / 10-bit 绝不可置位 ftBDEncode，真实 4K UHD 原盘必须保持命中 BLU
		for _, title := range []string{
			"Sample.Movie.2020.2160p.UHD.BluRay.HEVC.10bit.HDR10.TrueHD.7.1-TestGrp",
			"Sample.Movie.2020.2160p.UHD.BluRay.HEVC.10-bit.DV.DTS-HD.MA.5.1-TestGrp",
		} {
			bits := scanCombinedTokens(title)
			if (bits & ftBDEncode) != 0 {
				t.Fatalf("裸 10bit 真实 UHD 原盘 %q 严禁置位 ftBDEncode (bits=0x%x)", title, bits)
			}
			if !isBlurayDiscFast(title, bits) {
				t.Fatalf("带裸 10bit 的真实 4K UHD 原盘 %q 必须继续命中原盘判定", title)
			}
		}
	})

	t.Run("iso_consistency_bluray_vs_dvd", func(t *testing.T) {
		bdISO := "Sample.Movie.2024.2160p.UHD.BluRay.ISO.DV-TestGrp"
		bits, ext := scanTokensExt(bdISO)
		if !isExplicitBDDisc(bits, ext) {
			t.Fatalf("%q 应满足 isExplicitBDDisc", bdISO)
		}
		if !isBlurayDiscFast(bdISO, bits) {
			t.Fatalf("%q 应满足 isBlurayDiscFast", bdISO)
		}
		if got := ClassifyDVProfile(bdISO, "", domain.NegatedFeatures{}); got != DVP7 {
			t.Fatalf("%q 在 dv.go 应与 compiler.go 一致归类为 DVP7, got=%s", bdISO, got)
		}

		dvdISO := "Sample.Movie.2005.DVD.ISO.DV-TestGrp"
		dvdBits, dvdExt := scanTokensExt(dvdISO)
		if isExplicitBDDisc(dvdBits, dvdExt) || isBlurayDiscFast(dvdISO, dvdBits) {
			t.Fatalf("DVD ISO %q 绝不可误判为蓝光原盘", dvdISO)
		}
		if got := ClassifyDVProfile(dvdISO, "", domain.NegatedFeatures{}); got == DVP7 {
			t.Fatalf("DVD ISO %q 绝不可误判为蓝光原盘 DVP7, got=%s", dvdISO, got)
		}
	})
}

func TestIssue244_AllTenReproductionCasesFromIssueTable(t *testing.T) {
	ctx := context.Background()

	// 模拟 Issue #244 实测场景：全局前置（禁 BLU/CAM/DVD） + 动画电影 / 华语电影 / 外语电影
	profiles := []domain.StructuredFilterProfile{
		{
			Name:        "全局前置",
			Enabled:     true,
			IsPreFilter: true,
			L1: domain.L1HardGates{
				BlockedSources: []string{"BLU", "CAM", "DVD"},
			},
		},
		{
			Name:      "动画电影",
			Enabled:   true,
			MediaType: "电影",
			Category:  "动画电影",
			L2Tiers: []domain.L2QualityTier{
				{Name: "4K BDRip H265", Resolutions: []string{"2160p"}, Sources: []string{"BDRIP"}, VideoCodecs: []string{"HEVC"}},
				{Name: "4K REMUX", Resolutions: []string{"2160p"}, Sources: []string{"REMUX"}},
				{Name: "1080p BDRip H265", Resolutions: []string{"1080p"}, Sources: []string{"BDRIP"}, VideoCodecs: []string{"HEVC"}},
				{Name: "1080p BDRip / REMUX", Resolutions: []string{"1080p"}, Sources: []string{"BDRIP", "REMUX"}},
				{Name: "1080p WEB-DL", Resolutions: []string{"1080p"}, Sources: []string{"WEB-DL"}},
			},
			L3Weights: []domain.L3WeightRule{
				{ID: "pure_web", Label: "纯正 WEB-DL", Feature: "pure_webdl", Weight: 15},
				{ID: "bdrip", Label: "BDRip", Feature: "bdrip", Weight: 10},
			},
		},
		{
			Name:      "华语电影",
			Enabled:   true,
			MediaType: "电影",
			Category:  "华语电影",
			L2Tiers: []domain.L2QualityTier{
				{Name: "1080p REMUX", Resolutions: []string{"1080p"}, Sources: []string{"REMUX"}},
				{Name: "1080p BDRip", Resolutions: []string{"1080p"}, Sources: []string{"BDRIP"}},
			},
		},
	}

	eng := NewEngine(profiles)
	eng.SetSceneRuleGroups("search", []string{"全局前置", "动画电影", "华语电影"})

	animeCtx := domain.FilterMediaContext{MediaType: domain.MediaTypeMovie, Category: "动画电影", Scene: "search"}
	cnMovieCtx := domain.FilterMediaContext{MediaType: domain.MediaTypeMovie, Category: "华语电影", Scene: "search"}

	// Case 1: 1080p.BluRay.HEVC.FLAC -> 1080p 不存在 HEVC 原盘，命中 1080p BDRip H265
	t.Run("case01_1080p_bluray_hevc_flac", func(t *testing.T) {
		dec, err := eng.EvaluateForMedia(ctx, "", animeCtx,
			&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay", VideoEncode: "HEVC"},
			&domain.TorrentInfo{Title: "Sample.Movie.2020.1080p.BluRay.HEVC.FLAC-TestGrp", Description: "中英字幕"},
		)
		if err != nil || !dec.Passed || dec.TierName != "1080p BDRip H265" {
			t.Fatalf("期望通过并命中 1080p BDRip H265, err=%v dec=%+v", err, dec)
		}
	})

	// Case 2: 2160p.UHD.BluRay.HEVC.DDP5.1 -> 仅流媒体有损音轨无原盘无损音轨，命中 4K BDRip H265
	t.Run("case02_2160p_uhd_bluray_hevc_ddp51", func(t *testing.T) {
		dec, err := eng.EvaluateForMedia(ctx, "", animeCtx,
			&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "BluRay", VideoEncode: "HEVC"},
			&domain.TorrentInfo{Title: "Sample.Movie.2020.2160p.UHD.BluRay.HEVC.DDP5.1-TestGrp", Description: "中英字幕"},
		)
		if err != nil || !dec.Passed || dec.TierName != "4K BDRip H265" {
			t.Fatalf("期望通过并命中 4K BDRip H265, err=%v dec=%+v", err, dec)
		}
	})

	// Case 3: S01.COMPLETE.1080p.BluRay.AAC -> 剧集整季+AAC 压制，命中 1080p BDRip / REMUX
	t.Run("case03_s01_complete_1080p_bluray_aac", func(t *testing.T) {
		dec, err := eng.EvaluateForMedia(ctx, "", animeCtx,
			&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay"},
			&domain.TorrentInfo{Title: "Sample.Movie.S01.COMPLETE.1080p.BluRay.AAC-TestGrp", Description: "中英字幕"},
		)
		if err != nil || !dec.Passed || dec.TierName != "1080p BDRip / REMUX" {
			t.Fatalf("期望通过并命中 1080p BDRip / REMUX, err=%v dec=%+v", err, dec)
		}
	})

	// Case 4: 1080p.BluRay.BD-Rip.H264 -> 连字符 BD-Rip 识别为压制，命中 1080p BDRip / REMUX
	t.Run("case04_1080p_bluray_bd_rip_h264", func(t *testing.T) {
		dec, err := eng.EvaluateForMedia(ctx, "", animeCtx,
			&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay", VideoEncode: "H264"},
			&domain.TorrentInfo{Title: "Sample.Movie.2020.1080p.BluRay.BD-Rip.H264-TestGrp", Description: "中英字幕"},
		)
		if err != nil || !dec.Passed || dec.TierName != "1080p BDRip / REMUX" {
			t.Fatalf("期望通过并命中 1080p BDRip / REMUX, err=%v dec=%+v", err, dec)
		}
	})

	// Case 5: x_265 / x-265 -> 正确识别为 H265 + BDRip，命中 1080p BDRip H265
	t.Run("case05_1080p_bluray_x_265_variants", func(t *testing.T) {
		for _, title := range []string{
			"Sample.Movie.2020.1080p.BluRay.x_265-TestGrp",
			"Sample.Movie.2020.1080p.BluRay.x-265-TestGrp",
		} {
			dec, err := eng.EvaluateForMedia(ctx, "", animeCtx,
				&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay"},
				&domain.TorrentInfo{Title: title, Description: "中英字幕"},
			)
			if err != nil || !dec.Passed || dec.TierName != "1080p BDRip H265" {
				t.Fatalf("%q 期望命中 1080p BDRip H265, err=%v dec=%+v", title, err, dec)
			}
		}
	})

	// Case 6: 原盘 + 副标题 "中英字幕 原盘直出 非x265" -> 准确判为 BLU 原盘拦截，绝不误判为 1080p BDRip H265
	t.Run("case06_disc_with_subtitle_not_x265", func(t *testing.T) {
		dec, err := eng.EvaluateForMedia(ctx, "", animeCtx,
			&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay", VideoEncode: "AVC"},
			&domain.TorrentInfo{
				Title:       "Sample.Movie.2020.1080p.BluRay.AVC.TrueHD.7.1-TestGrp",
				Description: "中英字幕 原盘直出 非x265",
			},
		)
		if err != nil || dec.Passed || !strings.Contains(dec.RejectReason, "BLU") {
			t.Fatalf("原盘附带副标题 '非x265' 必须被 BLU 拦截, err=%v dec=%+v", err, dec)
		}
	})

	// Case 7: 原盘 + 副标题 "中英字幕 Video encode: H264" -> 准确判为 BLU 原盘拦截，不被 encode 穿透
	t.Run("case07_disc_with_subtitle_video_encode_field", func(t *testing.T) {
		dec, err := eng.EvaluateForMedia(ctx, "", animeCtx,
			&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay", VideoEncode: "H264"},
			&domain.TorrentInfo{
				Title:       "Sample.Movie.2020.1080p.BluRay.H264.TrueHD-TestGrp",
				Description: "中英字幕 Video encode: H264",
			},
		)
		if err != nil || dec.Passed || !strings.Contains(dec.RejectReason, "BLU") {
			t.Fatalf("原盘附带 'Video encode: H264' 必须被 BLU 拦截, err=%v dec=%+v", err, dec)
		}
	})

	// Case 8: 2160p.UHD.HDTV.H265.DDP -> 非蓝光 UHD HDTV 绝不误命中 4K BDRip H265
	t.Run("case08_2160p_uhd_hdtv_not_bdrip", func(t *testing.T) {
		dec, err := eng.EvaluateForMedia(ctx, "", animeCtx,
			&domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "HDTV", VideoEncode: "H265"},
			&domain.TorrentInfo{
				Title:       "Sample.Movie.2024.2160p.UHD.HDTV.H265.DDP-TestGrp",
				Description: "中英字幕",
			},
		)
		if err != nil || dec.Passed {
			t.Fatalf("2160p UHD HDTV 绝不可误命中 4K BDRip H265, err=%v dec=%+v", err, dec)
		}
	})

	// Case 9: 1080p.BDRip.x264 + 副标题 "中英字幕 非REMUX压制" -> 命中 1080p BDRip，绝不误命中 1080p REMUX
	t.Run("case09_bdrip_with_subtitle_not_remux", func(t *testing.T) {
		// 即使上层未填 NoRemux 也能靠副标题清洗正确归类；填了 NoRemux 同样正确归类
		for _, noRemux := range []bool{false, true} {
			dec, err := eng.EvaluateForMedia(ctx, "", cnMovieCtx,
				&domain.ParsedMedia{
					ResourcePix:  "1080p",
					ResourceType: "BDRIP",
					VideoEncode:  "x264",
					Negated:      domain.NegatedFeatures{NoRemux: noRemux},
				},
				&domain.TorrentInfo{
					Title:       "Sample.Movie.2020.1080p.BDRip.x264-TestGrp",
					Description: "中英字幕 非REMUX压制",
				},
			)
			if err != nil || !dec.Passed || dec.TierName != "1080p BDRip" {
				t.Fatalf("noRemux=%v 期望命中 1080p BDRip 而非 REMUX, err=%v dec=%+v", noRemux, err, dec)
			}
		}
	})

	// Case 10: 1080p.BDRip.x264 + 副标题 "中英字幕 对比WEB-DL画质更好" -> 命中 BDRip，绝不误命中 WEB-DL 或加纯正 WEB-DL 分
	t.Run("case10_bdrip_with_subtitle_compare_webdl", func(t *testing.T) {
		webFirstProfile := domain.StructuredFilterProfile{
			Name:    "WEB优先检验",
			Enabled: true,
			L2Tiers: []domain.L2QualityTier{
				{Name: "1080p WEB-DL", Resolutions: []string{"1080p"}, Sources: []string{"WEB-DL"}},
				{Name: "1080p BDRip", Resolutions: []string{"1080p"}, Sources: []string{"BDRIP"}},
			},
			L3Weights: []domain.L3WeightRule{
				{ID: "pure_web", Label: "纯正 WEB-DL", Feature: "pure_webdl", Weight: 15},
				{ID: "bdrip", Label: "BDRip", Feature: "bdrip", Weight: 10},
			},
		}
		dec := EvaluateProfile(webFirstProfile,
			&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BDRIP", VideoEncode: "x264"},
			&domain.TorrentInfo{
				Title:       "Sample.Movie.2020.1080p.BDRip.x264-TestGrp",
				Description: "中英字幕 对比WEB-DL画质更好",
			},
		)
		if !dec.Passed || dec.TierName != "1080p BDRip" || dec.L3Score != 10 {
			t.Fatalf("对比WEB-DL 副标题不得误命中 WEB-DL 或纯正 WEB-DL 加分, dec=%+v", dec)
		}
	})
}

func TestIssue244_DiscPriorityRealDiscPreservationAndSourceExclusions(t *testing.T) {
	t.Run("real_bluray_discs_100_percent_preserved", func(t *testing.T) {
		bluOnly := domain.StructuredFilterProfile{
			Name:    "仅原盘",
			Enabled: true,
			L2Tiers: []domain.L2QualityTier{
				{Name: "BLU原盘档", Sources: []string{"BLU"}},
			},
		}
		realDiscs := []struct {
			title string
			desc  string
		}{
			{"Sample.Movie.2020.2160p.UHD.BluRay.HEVC.TrueHD.7.1-TestGrp", "中英字幕"},
			{"Sample.Movie.2020.2160p.UHD.BluRay.HEVC.DTS-HD.MA.5.1-TestGrp", "中英字幕"},
			{"Sample.Movie.2020.2160p.UHD.BluRay.HEVC.10bit.TrueHD.7.1-TestGrp", "简繁特效字幕"},
			{"Sample.Movie.2020.1080p.BluRay.AVC.TrueHD.7.1-TestGrp", "中英字幕 原盘直出 非x265"},
			{"Sample.Movie.2020.1080p.BluRay.H264.DTS-HD.MA-TestGrp", "中英字幕 Video encode: H264"},
			{"Sample.Movie.2020.1080p.BluRay.BDMV-TestGrp", "中英字幕 对比WEB-DL与x265压制"},
			{"Sample.Movie.2020.1080p.BluRay.ISO-TestGrp", "中英字幕 Audio encode: TrueHD"},
			{"Sample.Movie.2020.2160p.BD66.HEVC.TrueHD-TestGrp", "中英字幕 x265参考说明"},
			{"Sample.Movie.2020.2160p.BD100.HEVC.Atmos-TestGrp", "中英字幕 WEB-DL参考说明"},
			{"Sample.Movie.2020.1080p.BD50.AVC-TestGrp", "中英字幕"},
			{"Sample.Movie.2020.COMPLETE.UHD.BLURAY-TestGrp", "中英字幕"},
			{"Sample.Movie.2020.COMPLETE.BLURAY-TestGrp", "中英字幕"},
			{"Sample.Show.S01.COMPLETE.UHD.BLURAY-TestGrp", "中英字幕"},
			// 商业 1080p 蓝光原盘合法音轨（DD+/DDP/AC3）与 3D 蓝光 MVC 真原盘必须 100% 保护
			{"Sample.Movie.2021.1080p.Blu-ray.AVC.DD+7.1-TestGrp", "中英字幕"},
			{"Sample.Show.S05.1080p.Blu-ray.DDP5.1.H264-TestGrp", "中英字幕"},
			{"Sample.Show.1992.1080p.Blu-ray.AVC.AC3-TestGrp", "中英字幕"},
			{"Sample.Movie.2014.3D.Blu-ray.1080p.MVC.DTS-HD.MA-TestGrp", "中英字幕"},
		}
		for _, tc := range realDiscs {
			dec := EvaluateProfile(bluOnly, nil, &domain.TorrentInfo{Title: tc.title, Description: tc.desc})
			if !dec.Passed || dec.TierName != "BLU原盘档" {
				t.Fatalf("真实蓝光原盘 (%q, %q) 必须命中 BLU原盘档, dec=%+v", tc.title, tc.desc, dec)
			}
		}

		// 主标题明确写 REMUX / WEB-DL / WEBRip / BDRip / MiniBD 时，即便带 BD50/BDMV/ISO 也不误判为 BLU 原盘
		nonDiscs := []string{
			"Sample.Movie.2020.1080p.BluRay.REMUX.BDMV.AVC-TestGrp",
			"Sample.Movie.2020.1080p.BD50.BDRip.x264-TestGrp",
			"Sample.Movie.2020.1080p.MiniBD.H264-TestGrp",
			"Sample.Movie.2020.1080p.MiniBD.ISO-TestGrp",
			"Sample.Movie.2020.1080p.BluRay.MiniBD.ISO-TestGrp",
			"Sample.Movie.2020.2160p.WEB-DL.HEVC-TestGrp",
			"Sample.Movie.2020.1080p.WEBRip.x264-TestGrp",
		}
		for _, title := range nonDiscs {
			dec := EvaluateProfile(bluOnly, nil, &domain.TorrentInfo{Title: title})
			if dec.Passed {
				t.Fatalf("主标题非原盘互斥源 %q 不应命中 BLU原盘档, dec=%+v", title, dec)
			}
		}
	})

	t.Run("subtitle_sanitization_preserves_chinese_positive_features", func(t *testing.T) {
		profile := domain.StructuredFilterProfile{
			Name:    "中字双语检测",
			Enabled: true,
			L1: domain.L1HardGates{
				RequireChineseSub: true,
				RequireMandarin:   true,
			},
			L2Tiers: []domain.L2QualityTier{
				{Name: "1080p BDRip", Resolutions: []string{"1080p"}, Sources: []string{"BDRIP"}},
			},
			L3Weights: []domain.L3WeightRule{
				{ID: "canto", Label: "粤语", Feature: "cantonese", Weight: 10},
				{ID: "fx", Label: "特效", Feature: "effect_sub", Weight: 20},
			},
		}
		dec := EvaluateProfile(profile, nil, &domain.TorrentInfo{
			Title:       "Sample.Movie.2020.1080p.BDRip.x264-TestGrp",
			Description: "非REMUX中英字幕 国语配音 粤语配音 特效字幕 对比WEB-DL画质更好",
		})
		if !dec.Passed || dec.TierName != "1080p BDRip" || dec.L3Score != 30 {
			t.Fatalf("清洗副标题后必须完整保留中字/国语/粤语/特效字幕特征, dec=%+v", dec)
		}
	})

	t.Run("srcEncode_and_srcBDRip_mutual_exclusions_and_noRemux", func(t *testing.T) {
		encodeOnly := domain.StructuredFilterProfile{
			Name:    "仅压制档",
			Enabled: true,
			L2Tiers: []domain.L2QualityTier{
				{Name: "ENCODE", Sources: []string{"ENCODE"}},
			},
		}
		// HDTV / DVD / CAM / TS / WEB / REMUX / 原盘 均不得误入 ENCODE
		for _, title := range []string{
			"Sample.Movie.2024.1080p.HDTV.x264-TestGrp",
			"Sample.Movie.2024.480p.DVDRip.x264-TestGrp",
			"Sample.Movie.2024.1080p.HDCAM.x264-TestGrp",
			"Sample.Movie.2024.1080p.TS.x264-TestGrp",
			"Sample.Movie.2024.1080p.WEB-DL.x264-TestGrp",
			"Sample.Movie.2024.1080p.WEB.x264-TestGrp",
			"Sample.Movie.2024.1080p.BluRay.REMUX.x264-TestGrp",
			"Sample.Movie.2024.1080p.BDMV.AVC-TestGrp",
		} {
			if dec := EvaluateProfile(encodeOnly, nil, &domain.TorrentInfo{Title: title}); dec.Passed {
				t.Fatalf("%q 不应命中 ENCODE 蓝光压制档, dec=%+v", title, dec)
			}
		}
		// 正常蓝光压制命中 ENCODE
		for _, title := range []string{
			"Sample.Movie.2024.1080p.BluRay.x-264-TestGrp",
			"Sample.Movie.2024.1080p.BluRay.x_265-TestGrp",
			"Sample.Movie.2024.1080p.BluRay.Hi10P.FLAC-TestGrp",
			"Sample.Movie.2024.1080p.BluRay.BD-Rip.H264-TestGrp",
			"Sample.Movie.2024.1080p.BluRay.Encode-TestGrp",
		} {
			if dec := EvaluateProfile(encodeOnly, nil, &domain.TorrentInfo{Title: title}); !dec.Passed {
				t.Fatalf("%q 应命中 ENCODE 蓝光压制档, dec=%+v", title, dec)
			}
		}

		// srcBDRip 与 l3FeatBDRip 一致性 + Negated.NoRemux 尊重校验
		bdripProfile := domain.StructuredFilterProfile{
			Name:    "BDRip一致性",
			Enabled: true,
			L2Tiers: []domain.L2QualityTier{
				{Name: "REMUX档", Sources: []string{"REMUX"}},
				{Name: "BDRIP档", Sources: []string{"BDRIP"}},
			},
			L3Weights: []domain.L3WeightRule{
				{ID: "l3_bdrip", Label: "BDRip加分", Feature: "bdrip", Weight: 10},
				{ID: "l3_remux", Label: "REMUX加分", Feature: "remux", Weight: 20},
			},
		}
		// 模拟外部已置 Negated.NoRemux=true 且副标题残留 REMUX 词
		decNoRemux := EvaluateProfile(bdripProfile,
			&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BDRIP", Negated: domain.NegatedFeatures{NoRemux: true}},
			&domain.TorrentInfo{Title: "Sample.Movie.2024.1080p.BDRip.x264-TestGrp", Description: "REMUX参考说明"},
		)
		if !decNoRemux.Passed || decNoRemux.TierName != "BDRIP档" || decNoRemux.L3Score != 10 {
			t.Fatalf("Negated.NoRemux=true 且主标题无 REMUX 时应归类 BDRIP 并仅获 bdrip(10) 分, dec=%+v", decNoRemux)
		}

		// DVD / HDTV / CAM / WEB 不得命中 BDRIP
		for _, title := range []string{
			"Sample.Movie.2024.2160p.UHD.HDTV.H265.DDP-TestGrp",
			"Sample.Movie.2024.480p.DVDRip.x264-TestGrp",
			"Sample.Movie.2024.1080p.HDCAM.x264-TestGrp",
			"Sample.Movie.2024.1080p.WEB.x264-TestGrp",
		} {
			if dec := EvaluateProfile(bdripProfile, nil, &domain.TorrentInfo{Title: title}); dec.Passed {
				t.Fatalf("%q 不应命中 BDRIP 或 REMUX, dec=%+v", title, dec)
			}
		}
	})

	t.Run("dv_profile_hardening_iso_negation_hdtv_dvd_disc", func(t *testing.T) {
		dvCases := []struct {
			name    string
			title   string
			desc    string
			negated domain.NegatedFeatures
			want    DVProfile
		}{
			{
				name:  "uhd_bluray_iso_dv_is_dvp7",
				title: "Sample.Movie.2024.2160p.UHD.BluRay.ISO.DV-TestGrp",
				want:  DVP7,
			},
			{
				name:  "uhd_disc_dv_with_subtitle_not_x264_stays_dvp7",
				title: "Sample.Movie.2024.2160p.UHD.BluRay.HEVC.DV.TrueHD.7.1-TestGrp",
				desc:  "中英字幕 原盘直出 非x264",
				want:  DVP7,
			},
			{
				name:  "bdmv_dv_not_overridden_by_hdtv_or_x264_subtitle_noise",
				title: "Sample.Movie.2024.2160p.BDMV.DV-TestGrp",
				desc:  "中英字幕 对比x264压制",
				want:  DVP7,
			},
			{
				name:  "hdtv_x264_dv_not_misclassified_as_dvp8",
				title: "Sample.Movie.2024.1080p.HDTV.x264.DV-TestGrp",
				want:  DVGray,
			},
			{
				name:  "dvdrip_x264_dv_not_misclassified_as_dvp8",
				title: "Sample.Movie.2024.480p.DVDRip.x264.DV-TestGrp",
				want:  DVGray,
			},
			{
				name:  "bluray_x_dash_264_dv_is_dvp8",
				title: "Sample.Movie.2024.1080p.BluRay.x-264.DV-TestGrp",
				want:  DVP8,
			},
			{
				name:  "bluray_bd_rip_dv_is_dvp8",
				title: "Sample.Movie.2024.1080p.BluRay.BD-Rip.DV-TestGrp",
				want:  DVP8,
			},
			{
				name:  "bluray_hi10p_dv_is_dvp8",
				title: "Sample.Movie.2024.1080p.BluRay.Hi10P.DV-TestGrp",
				want:  DVP8,
			},
			{
				name:  "minibd_iso_dv_is_dvp8_not_dvp7",
				title: "Sample.Movie.2024.1080p.BluRay.MiniBD.ISO.DV-TestGrp",
				want:  DVP8,
			},
			{
				name:    "bdrip_dv_with_no_remux_stays_dvp8",
				title:   "Sample.Movie.2024.2160p.BDRip.x265.DV-TestGrp",
				desc:    "中英字幕 非REMUX压制",
				negated: domain.NegatedFeatures{NoRemux: true},
				want:    DVP8,
			},
		}
		for _, tc := range dvCases {
			t.Run(tc.name, func(t *testing.T) {
				if got := ClassifyDVProfile(tc.title, tc.desc, tc.negated); got != tc.want {
					t.Fatalf("ClassifyDVProfile(%q, %q) = %s, want %s", tc.title, tc.desc, got, tc.want)
				}
			})
		}
	})
}
