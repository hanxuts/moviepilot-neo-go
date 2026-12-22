package filter

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue242_X264SetsBDEncodeFlagAndPreservesRealBlurayDisc(t *testing.T) {
	t.Run("scanner_flags_and_isBlurayDiscFast", func(t *testing.T) {
		encodeCases := []struct {
			name     string
			title    string
			wantBit  uint64
			wantDisc bool
		}{
			{
				name:     "bluray_720p_x264",
				title:    "Sample.Movie.1998.Bluray.720p.x264.AC3-TestGrp",
				wantBit:  ftBluRay | ft720P | ftH264 | ftBDEncode,
				wantDisc: false,
			},
			{
				name:     "bluray_1080p_x_dot_264",
				title:    "Sample.Movie.2008.BluRay.1080p.x.264.DTS-TestGrp",
				wantBit:  ftBluRay | ft1080P | ftH264 | ftBDEncode,
				wantDisc: false,
			},
			{
				name:     "bluray_720p_x265",
				title:    "Sample.Movie.1998.Bluray.720p.x265.AC3-TestGrp",
				wantBit:  ftBluRay | ft720P | ftH265 | ftBDEncode,
				wantDisc: false,
			},
			{
				name:     "bluray_1080p_x_dot_265",
				title:    "Sample.Movie.2008.BluRay.1080p.x.265.DTS-TestGrp",
				wantBit:  ftBluRay | ft1080P | ftH265 | ftBDEncode,
				wantDisc: false,
			},
			{
				name:     "bluray_uhdbdrip_hevc",
				title:    "Sample.Movie.2024.2160p.BluRay.UHDBDRip.HEVC-TestGrp",
				wantBit:  ftBluRay | ft4K | ftH265 | ftBDRipAll | ftBDEncode,
				wantDisc: false,
			},
		}

		for _, tc := range encodeCases {
			t.Run(tc.name, func(t *testing.T) {
				bits := scanCombinedTokens(tc.title)
				if (bits & tc.wantBit) != tc.wantBit {
					t.Fatalf("scanCombinedTokens(%q) 缺失期望位: got=0x%x wantMask=0x%x", tc.title, bits, tc.wantBit)
				}
				if gotDisc := isBlurayDiscFast(tc.title, bits); gotDisc != tc.wantDisc {
					t.Fatalf("isBlurayDiscFast(%q) = %v, want %v", tc.title, gotDisc, tc.wantDisc)
				}
			})
		}

		realDiscCases := []struct {
			name     string
			title    string
			wantDisc bool
		}{
			{
				name:     "bluray_1080p_avc_truehd",
				title:    "Sample.Movie.2020.1080p.BluRay.AVC.TrueHD.7.1-TestGrp",
				wantDisc: true,
			},
			{
				name:     "bluray_1080p_h264_dtshd",
				title:    "Sample.Movie.2020.1080p.Blu-ray.H264.DTS-HD.MA.5.1-TestGrp",
				wantDisc: true,
			},
			{
				name:     "bluray_1080p_h_dot_264",
				title:    "Sample.Movie.2020.1080p.BluRay.H.264.LPCM-TestGrp",
				wantDisc: true,
			},
			{
				name:     "bluray_bdmv",
				title:    "Sample.Movie.2020.1080p.BluRay.BDMV.AVC-TestGrp",
				wantDisc: true,
			},
			{
				name:     "bluray_iso",
				title:    "Sample.Movie.2020.1080p.BluRay.ISO-TestGrp",
				wantDisc: true,
			},
			{
				name:     "uhd_bluray_hevc",
				title:    "Sample.Movie.2020.2160p.UHD.BluRay.HEVC.TrueHD.7.1-TestGrp",
				wantDisc: true,
			},
			{
				name:     "bluray_vc1",
				title:    "Sample.Movie.2020.1080p.BluRay.VC-1.TrueHD-TestGrp",
				wantDisc: true,
			},
			{
				name:     "bluray_mpeg2",
				title:    "Sample.Movie.2020.1080p.BluRay.MPEG-2.DTS-HD-TestGrp",
				wantDisc: true,
			},
			{
				name:     "bluray_remux_not_disc",
				title:    "Sample.Movie.2020.1080p.BluRay.REMUX.AVC.TrueHD-TestGrp",
				wantDisc: false,
			},
			{
				name:     "dvd_iso_not_bluray_disc",
				title:    "Sample.Movie.2005.DVD.ISO-TestGrp",
				wantDisc: false,
			},
		}

		for _, tc := range realDiscCases {
			t.Run(tc.name, func(t *testing.T) {
				bits := scanCombinedTokens(tc.title)
				if (bits & ftBDEncode) != 0 {
					t.Fatalf("非重编码标题 %q 不应设置 ftBDEncode (bits=0x%x)", tc.title, bits)
				}
				if gotDisc := isBlurayDiscFast(tc.title, bits); gotDisc != tc.wantDisc {
					t.Fatalf("isBlurayDiscFast(%q) = %v, want %v", tc.title, gotDisc, tc.wantDisc)
				}
			})
		}
	})

	t.Run("l1_blocked_blu_and_prefilter_chain", func(t *testing.T) {
		ctx := context.Background()
		eng := NewEngine([]domain.StructuredFilterProfile{
			{
				Name:        "全局前置",
				Enabled:     true,
				IsPreFilter: true,
				L1: domain.L1HardGates{
					BlockedSources: []string{"BLU"},
				},
			},
			{
				Name:      "电影主规则",
				Enabled:   true,
				MediaType: "电影",
				L1: domain.L1HardGates{
					BlockedSources: []string{"BLU"},
				},
				L2Tiers: []domain.L2QualityTier{
					{Name: "REMUX档", Sources: []string{"REMUX"}},
					{Name: "H264压制档", Sources: []string{"ENCODE"}, VideoCodecs: []string{"H264"}},
					{Name: "H265压制档", Sources: []string{"ENCODE"}, VideoCodecs: []string{"H265"}},
					{Name: "兜底档"},
				},
				L3Weights: []domain.L3WeightRule{
					{ID: "h264_bonus", Label: "H264编码", Feature: "h264", Weight: 15},
					{ID: "bdrip_bonus", Label: "蓝光压制", Feature: "bdrip", Weight: 10},
				},
			},
		})
		eng.SetSceneRuleGroups("search", []string{"全局前置", "电影主规则"})
		mediaCtx := domain.FilterMediaContext{MediaType: domain.MediaTypeMovie, Scene: "search"}

		// 1. x264 / x.264 / x265 / x.265 压制资源必须通过 BLU 屏蔽，且 x264/x.264 正确命中 H264 + ENCODE + BDRIP
		passCases := []struct {
			title       string
			parsed      *domain.ParsedMedia
			wantTier    string
			wantL3Score int
		}{
			{
				title:       "Sample.Movie.1998.Bluray.720p.x264.AC3-TestGrp",
				parsed:      &domain.ParsedMedia{ResourcePix: "720p", ResourceType: "BluRay", VideoEncode: "x264"},
				wantTier:    "H264压制档",
				wantL3Score: 25, // h264(15) + bdrip(10)
			},
			{
				title:       "Sample.Movie.2008.BluRay.1080p.x.264.DTS-TestGrp",
				parsed:      &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay", VideoEncode: "x264"},
				wantTier:    "H264压制档",
				wantL3Score: 25,
			},
			{
				title:       "Sample.Movie.1998.Bluray.720p.x265.AC3-TestGrp",
				parsed:      &domain.ParsedMedia{ResourcePix: "720p", ResourceType: "BluRay", VideoEncode: "x265"},
				wantTier:    "H265压制档",
				wantL3Score: 10, // bdrip(10)
			},
			{
				title:       "Sample.Movie.2008.BluRay.1080p.x.265.DTS-TestGrp",
				parsed:      &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay", VideoEncode: "x265"},
				wantTier:    "H265压制档",
				wantL3Score: 10,
			},
			{
				title:       "Sample.Movie.2020.1080p.BluRay.REMUX.AVC.TrueHD-TestGrp",
				parsed:      &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay REMUX", VideoEncode: "AVC"},
				wantTier:    "REMUX档",
				wantL3Score: 15, // h264(15)，REMUX 不命中 bdrip
			},
		}

		for _, tc := range passCases {
			dec, err := eng.EvaluateForMedia(ctx, "", mediaCtx, tc.parsed, &domain.TorrentInfo{
				Title:   tc.title,
				Seeders: 20,
			})
			if err != nil {
				t.Fatalf("EvaluateForMedia(%q) 报错: %v", tc.title, err)
			}
			if !dec.Passed {
				t.Fatalf("压制/REMUX 资源 %q 不应被 BLU 拦截: reason=%q dec=%+v", tc.title, dec.RejectReason, dec)
			}
			if dec.TierName != tc.wantTier {
				t.Fatalf("%q 命中档位 = %q, want %q", tc.title, dec.TierName, tc.wantTier)
			}
			if dec.L3Score != tc.wantL3Score {
				t.Fatalf("%q L3Score = %d, want %d (traces=%+v)", tc.title, dec.L3Score, tc.wantL3Score, dec.Traces)
			}
		}

		// 2. 真实蓝光原盘必须继续被 BLU 准确拦截
		blockCases := []struct {
			title  string
			parsed *domain.ParsedMedia
		}{
			{
				title:  "Sample.Movie.2020.1080p.BluRay.AVC.TrueHD.7.1-TestGrp",
				parsed: &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay", VideoEncode: "AVC"},
			},
			{
				title:  "Sample.Movie.2020.1080p.Blu-ray.H264.DTS-HD.MA.5.1-TestGrp",
				parsed: &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay", VideoEncode: "H264"},
			},
			{
				title:  "Sample.Movie.2020.1080p.BluRay.H.264.LPCM-TestGrp",
				parsed: &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay", VideoEncode: "H264"},
			},
			{
				title:  "Sample.Movie.2020.1080p.BluRay.BDMV.AVC-TestGrp",
				parsed: &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay", VideoEncode: "AVC"},
			},
			{
				title:  "Sample.Movie.2020.1080p.BluRay.ISO-TestGrp",
				parsed: &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay"},
			},
		}

		for _, tc := range blockCases {
			dec, err := eng.EvaluateForMedia(ctx, "", mediaCtx, tc.parsed, &domain.TorrentInfo{
				Title:   tc.title,
				Seeders: 20,
			})
			if err != nil {
				t.Fatalf("EvaluateForMedia(%q) 报错: %v", tc.title, err)
			}
			if dec.Passed {
				t.Fatalf("真实蓝光原盘 %q 应被 BLU 拦截，却被放行: %+v", tc.title, dec)
			}
			if !strings.Contains(dec.RejectReason, "BLU") {
				t.Fatalf("真实蓝光原盘 %q 拦截原因应含 BLU，实际=%q", tc.title, dec.RejectReason)
			}
		}
	})

	t.Run("l2_include_blu_source_rule", func(t *testing.T) {
		profile := domain.StructuredFilterProfile{
			Name:    "仅收蓝光原盘",
			Enabled: true,
			L2Tiers: []domain.L2QualityTier{
				{Name: "蓝光原盘档", Sources: []string{"BLU"}},
			},
		}

		// 重编码资源不得命中 BLU 档
		for _, title := range []string{
			"Sample.Movie.1998.Bluray.720p.x264.AC3-TestGrp",
			"Sample.Movie.2008.BluRay.1080p.x.264.DTS-TestGrp",
			"Sample.Movie.1998.Bluray.720p.x265.AC3-TestGrp",
			"Sample.Movie.2008.BluRay.1080p.x.265.DTS-TestGrp",
			"Sample.Movie.2020.1080p.BluRay.REMUX.AVC.TrueHD-TestGrp",
		} {
			dec := EvaluateProfile(profile, nil, &domain.TorrentInfo{Title: title})
			if dec.Passed {
				t.Fatalf("%q 不应命中仅收 BLU 的 L2 档位: %+v", title, dec)
			}
		}

		// 真实蓝光原盘应准确命中 BLU 档
		for _, title := range []string{
			"Sample.Movie.2020.1080p.BluRay.AVC.TrueHD.7.1-TestGrp",
			"Sample.Movie.2020.1080p.BluRay.H.264.DTS-HD.MA-TestGrp",
			"Sample.Movie.2020.1080p.BluRay.BDMV-TestGrp",
			"Sample.Movie.2020.1080p.BluRay.ISO-TestGrp",
		} {
			dec := EvaluateProfile(profile, nil, &domain.TorrentInfo{Title: title})
			if !dec.Passed || dec.TierName != "蓝光原盘档" {
				t.Fatalf("真实蓝光原盘 %q 应命中 BLU 档位: %+v", title, dec)
			}
		}
	})

	t.Run("dv_profile_consistency_with_x264_and_x265", func(t *testing.T) {
		if got := ClassifyDVProfile("Sample.Movie.2024.1080p.BluRay.x264.DV-TestGrp", "", domain.NegatedFeatures{}); got != DVP8 {
			t.Fatalf("BluRay x264 DV 应与 x265 一致归类为 DVP8，got=%s", got)
		}
		if got := ClassifyDVProfile("Sample.Movie.2024.1080p.WEB-DL.x264.DV.DDP5.1-TestGrp", "", domain.NegatedFeatures{}); got != DVP5 {
			t.Fatalf("WEB-DL x264 DV 无 HDR 应归类为 DVP5，got=%s", got)
		}
	})
}
