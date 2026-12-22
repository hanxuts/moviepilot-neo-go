package metainfo

import (
	"context"
	"testing"
)

func TestIssue245_Batch1_FastscanNegationSiteLabelsAndDVParity(t *testing.T) {
	// 1. fastscan 抢先版、DVD/DVD5/DVD9/VIDEO_TS、HDDVD、TVRip/HDTVRip、WEB+x264/x265、BDRip 优先级
	cases := []struct {
		title  string
		wantRT string
	}{
		{"Sample.Movie.2024.1080p.WEB-DL.HD-TS.x264-TestGrp", "HDTS"},
		{"Sample.Movie.2024.CAMRip.x264-TestGrp", "CAMRip"},
		{"Sample.Movie.2024.WEB-Scr.x264-TestGrp", "WEBScr"},
		{"Sample.Movie.2024.PreDVD.x264-TestGrp", "PreDVD"},
		{"Sample.Movie.2020.1080p.BluRay.BDRip.x264-TestGrp", "BDRIP"},
		{"Sample.Movie.2024.1080p.WEB.x264-TestGrp", "WebRip"},
		{"Sample.Movie.2024.2160p.WEB.x265-TestGrp", "WebRip"},
		{"Sample.Movie.2024.2160p.WEB_Rip.H265-TestGrp", "WebRip"},
		{"Sample.Movie.2024.2160p.WEB.Rip.H265-TestGrp", "WebRip"},
		{"Sample.Show.S01E01.1080p.WEB.H264.DDP5.1-TestGrp", "WEB-DL"},
		{"Sample.Movie.2024.1080p.WEB_DL.H264-TestGrp", "WEB-DL"},
		{"Sample.Movie.2024.1080p.WEB.DL.H264-TestGrp", "WEB-DL"},
		{"Sample.Movie.2005.480p.DVD5.x264-TestGrp", "DVD"},
		{"Sample.Movie.2005.480p.DVD9.HEVC-TestGrp", "DVD"},
		{"Sample.Movie.2005.VIDEO_TS-TestGrp", "DVD"},
		{"Sample.Movie.2005.480p.DVDRip.x264-TestGrp", "DVDRip"},
		{"Sample.Movie.2020.1080p.HDDVD.x264-TestGrp", "HDDVD"},
		{"Sample.Movie.2020.1080p.HD-DVD.x264-TestGrp", "HDDVD"},
		{"Sample.Movie.2024.1080p.TVRip.x264-TestGrp", "TVRip"},
		{"Sample.Movie.2024.1080p.HDTVRip.x264-TestGrp", "TVRip"},
		{"Sample.Movie.2024.1080p.HDRip.x264-TestGrp", "HDRip"},
		{"Body.Cam.2020.1080p.WEB-DL.H264-TestGrp", "WEB-DL"},
		{"Body.Cam.2020.1080p.H264-TestGrp", ""},
		{"[TestGrp] Sample.Show - 01 [WebRip 1080p HEVC-10bit AAC][TC]", "WebRip"},
	}
	for _, tc := range cases {
		pm := ParseTitle(tc.title, "")
		if pm.ResourceType != tc.wantRT {
			t.Fatalf("ParseTitle(%q).ResourceType = %q, want %q", tc.title, pm.ResourceType, tc.wantRT)
		}
	}

	// 2. 4K Remastered / 4K修复 / 4K重制 豁免 + MVC 编码保留
	pmRemast := ParseTitle("Sample.Movie.1995.1080p.BluRay.x265.4K修复-TestGrp", "")
	if pmRemast.ResourcePix != "1080p" {
		t.Fatalf("4K修复 不得覆写 1080p: got=%q", pmRemast.ResourcePix)
	}
	pmMVC := ParseTitle("Sample.Movie.2014.3D.Blu-ray.1080p.MVC.DTS-HD.MA-TestGrp", "")
	if pmMVC.VideoEncode != "MVC" {
		t.Fatalf("MVC 编码识别失败: got=%q", pmMVC.VideoEncode)
	}

	// 3. negation.go 补全：无字 / 纯生肉 / 未收录 / 未附 / 缺 / 禁 / HLG / HDR Vivid / TrueHD / FLAC / DTS-HD / 链式否定
	negRaw := AnalyzeNegationAndDescription("Sample.Movie.2024.1080p.WEB-DL.H264.国语-TestGrp", "无字")
	if !negRaw.Negated.NoChineseSub {
		t.Fatalf("「无字」必须置位 NoChineseSub")
	}
	negPureRaw := AnalyzeNegationAndDescription("Sample.Movie.2024.1080p.WEB-DL-TestGrp", "纯生肉")
	if !negPureRaw.Negated.NoChineseSub {
		t.Fatalf("「纯生肉」必须置位 NoChineseSub")
	}
	negMissing := AnalyzeNegationAndDescription("Sample.Movie.2024.1080p.WEB-DL-TestGrp", "未收录中字 未附特效字幕 缺HLG 禁HDR Vivid")
	if !negMissing.Negated.NoChineseSub || !negMissing.Negated.NoEffectSub || !negMissing.Negated.NoHDR {
		t.Fatalf("未收录/未附/缺/禁 否定提取不全: %+v", negMissing.Negated)
	}
	negAudio := AnalyzeNegationAndDescription("Sample.Movie.2024.1080p-TestGrp", "无TrueHD 非FLAC 无DTS-HD")
	if len(negAudio.Negated.RawTerms) < 3 {
		t.Fatalf("TrueHD/FLAC/DTS-HD 否定词条未收集: %+v", negAudio.Negated.RawTerms)
	}
	negChain := AnalyzeNegationAndDescription("Sample.Movie.2024-TestGrp", "不含DV/HDR10+/Atmos/REMUX/简繁")
	if !negChain.Negated.NoDV || !negChain.Negated.NoHDR || !negChain.Negated.NoAtmos || !negChain.Negated.NoRemux || !negChain.Negated.NoChineseSub {
		t.Fatalf("链式否定遗漏: %+v", negChain.Negated)
	}

	// 4. site_tags 透传 Dolby Vision / 杜比视界 + arbiter 与 dv.go 口径一致
	eng := NewEngine(ParseOptions{})
	ctx := context.Background()
	dvParityCases := []struct {
		name   string
		title  string
		sub    string
		labels []string
		wantDV string
	}{
		{"site_label_dv_webdl_p5", "Sample.Movie.2024.2160p.WEB-DL.H265.DDP5.1-TestGrp", "", []string{"杜比视界"}, "DVP5"},
		{"site_label_dv_webdl_hdr_p8", "Sample.Movie.2024.2160p.WEB-DL.HDR10.H265.DDP5.1-TestGrp", "", []string{"Dolby Vision"}, "DVP8"},
		{"site_label_dv_negated", "Sample.Movie.2024.2160p.WEB-DL.H265.DDP5.1-TestGrp", "", []string{"无杜比视界"}, ""},
		{"bluray_av1_dv_p8", "Sample.Movie.2024.2160p.UHD.BluRay.AV1.DV-TestGrp", "", nil, "DVP8"},
		{"uhd_bluray_truehd_atmos_dv_p7", "Sample.Movie.2020.2160p.UHD.BluRay.TrueHD.7.1.Atmos.DV-TestGrp", "", nil, "DVP7"},
		{"hdtv_x264_dv_gray", "Sample.Movie.2024.1080p.HDTV.x264.DV-TestGrp", "", nil, "GRAY"},
		{"dvdrip_x264_dv_gray", "Sample.Movie.2024.480p.DVDRip.x264.DV-TestGrp", "", nil, "GRAY"},
		{"minibd_iso_dv_p8", "Sample.Movie.2024.1080p.BluRay.MiniBD.ISO.DV-TestGrp", "", nil, "DVP8"},
		{"web_dv_sub_compare_hdr_p5", "Sample.Movie.2024.2160p.WEB-DL.DV.H265-TestGrp", "中英字幕 对比HDR", nil, "DVP5"},
		{"web_dv_sub_wash_bluray_p5", "Sample.Movie.2024.2160p.WEB-DL.DV.H265-TestGrp", "中英字幕 洗自BluRay", nil, "DVP5"},
		{"dvhe_underscore_08", "Sample.Movie.2024.2160p.DV.dvhe_08-TestGrp", "", nil, "DVP8"},
		{"ep5_not_dvp5", "Sample.Show.S01EP5.2160p.WEB-DL.DV.HDR10.H265-TestGrp", "", nil, "DVP8"},
	}
	for _, tc := range dvParityCases {
		t.Run(tc.name, func(t *testing.T) {
			pm, err := eng.ParseWithLabels(ctx, tc.title, tc.sub, tc.labels)
			if err != nil {
				t.Fatalf("ParseWithLabels err: %v", err)
			}
			if pm.DVProfile != tc.wantDV {
				t.Fatalf("(%q, %q, %v) DVProfile = %q, want %q", tc.title, tc.sub, tc.labels, pm.DVProfile, tc.wantDV)
			}
		})
	}
}
