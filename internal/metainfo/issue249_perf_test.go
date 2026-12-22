package metainfo

import (
	"fmt"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestMetainfoTCBracketsAndDVParity(t *testing.T) {
	// 1. TC 括号与枪版边界语义（[TC]/【TC】/(TC)/（TC）不误判为 Telecine 枪版，HD-TC/TC-Rip/HD.TC/TC.Rip 保持枪版判定）
	tcCases := []struct {
		name        string
		title       string
		wantResType string
	}{
		{"square_tc_webdl", "Movie.2024.1080p.WEB-DL.H264.[TC]", "WEB-DL"},
		{"wide_square_tc_webdl", "Movie.2024.1080p.WEB-DL.H264.【TC】", "WEB-DL"},
		{"paren_tc_webdl", "Movie.2024.1080p.WEB-DL.H264.(TC)", "WEB-DL"},
		{"wide_paren_tc_webdl", "Movie.2024.1080p.WEB-DL.H264.（TC）", "WEB-DL"},
		{"square_tc_bare", "Movie.2024.1080p.H264.[TC]", ""},
		{"wide_square_tc_bare", "Movie.2024.1080p.H264.【TC】", ""},
		{"paren_tc_bare", "Movie.2024.1080p.H264.(TC)", ""},
		{"wide_paren_tc_bare", "Movie.2024.1080p.H264.（TC）", ""},
		{"hd_hyphen_tc", "Movie.2024.1080p.HD-TC.x264", "HDTC"},
		{"tc_hyphen_rip", "Movie.2024.TC-Rip.x264", "TCRip"},
		{"hd_dot_tc", "Movie.2024.1080p.HD.TC.x264", "TC"},
		{"tc_dot_rip", "Movie.2024.TC.Rip.x264", "TC"},
		{"chs_tc", "Movie.2024.1080p.WEB-DL.CHS&TC", "WEB-DL"},
	}
	for _, tc := range tcCases {
		t.Run(tc.name, func(t *testing.T) {
			pm := ParseTitle(tc.title, "")
			if pm.ResourceType != tc.wantResType {
				t.Errorf("ResourceType mismatch for %q: got=%q want=%q", tc.title, pm.ResourceType, tc.wantResType)
			}
		})
	}

	// 2. DVProfile 推断与否定词边界
	dvCases := []struct {
		name      string
		title     string
		sub       string
		wantDV    string
		wantNoDV  bool
	}{
		{"webdl_dvp5", "Severance.S02E01.2025.2160p.ATVP.WEB-DL.DDP5.1.Atmos.DV.H.265-NTb", "简繁中字", "DVP5", false},
		{"webdl_dvp8_hdr", "Severance.S02E01.2025.2160p.ATVP.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265-NTb", "简繁中字", "DVP8", false},
		{"webdl_dvp8_hybrid", "Movie.2024.2160p.WEB-DL.HYBRID.DD+5.1.DV.H265-Grp", "", "DVP8", false},
		{"remux_dvp7", "Dune.Part.Two.2024.2160p.UHD.BluRay.REMUX.HEVC.DV.HDR10.TrueHD.7.1.Atmos-FraMeSToR", "沙丘2 | 中英特效字幕", "DVP7", false},
		{"bd_encode_dvp8", "Movie.2024.2160p.BluRay.x265.10bit.DV.TrueHD.7.1-Grp", "", "DVP8", false},
		{"bd_disc_dvp7", "Movie.2024.2160p.UHD.BluRay.HEVC.TrueHD.7.1.Atmos.DV-Grp", "", "DVP7", false},
		{"explicit_p8", "Movie.2024.2160p.REMUX.DV.P8.1.HEVC-Grp", "", "DVP8", false},
		{"explicit_p7", "Movie.2024.2160p.BluRay.DV.FEL.HEVC-Grp", "", "DVP7", false},
		{"negated_dv", "Movie.2024.2160p.WEB-DL.H265-Grp", "无DV 不含杜比视界 中文字幕", "", true},
		{"non_dv", "Old.Movie.1999.1080p.BluRay.x264.DTS-WiKi", "无中字 仅英字", "", false},
		{"web_encode_field_ignored", "Movie.2024.2160p.UHD.BluRay.HEVC.TrueHD.DV-Grp", "Video encode: H264", "DVP7", false},
		{"non_field_encode_dvp8", "Movie.2024.2160p.BluRay.Encode.DV.TrueHD-Grp", "", "DVP8", false},
	}
	for _, tc := range dvCases {
		t.Run(tc.name, func(t *testing.T) {
			pm := ParseTitle(tc.title, tc.sub)
			if pm.DVProfile != tc.wantDV {
				t.Errorf("DVProfile mismatch for %q (%q): got=%q want=%q", tc.title, tc.sub, pm.DVProfile, tc.wantDV)
			}
			if pm.Negated.NoDV != tc.wantNoDV {
				t.Errorf("Negated.NoDV mismatch for %q (%q): got=%v want=%v", tc.title, tc.sub, pm.Negated.NoDV, tc.wantNoDV)
			}
		})
	}

	// 3. scanArbiterDVFlags 关键复合词/前缀边界检查
	s1 := "Movie.2024.2160p.WEB-DL.H.265.E-AC-3.DTS:X.DD+5.1.HDR10+.VC-1.Complete.BluRay.Season.1"
	f1 := scanArbiterDVFlags(s1)
	for _, check := range []struct {
		name string
		ok   bool
	}{
		{"advWebTok", (f1 & advWebTok) != 0},
		{"advHEVC", (f1 & advHEVC) != 0},
		{"advCompatLossy", (f1 & advCompatLossy) != 0},
		{"advDiscAudio", (f1 & advDiscAudio) != 0},
		{"advHDR", (f1 & advHDR) != 0},
		{"advVC1MPEG2", (f1 & advVC1MPEG2) != 0},
		{"advCompFull", (f1 & advCompFull) != 0},
		{"advBluRay", (f1 & advBluRay) != 0},
		{"advSeason", (f1 & advSeason) != 0},
		{"adv4K", (f1 & adv4K) != 0},
	} {
		if !check.ok {
			t.Errorf("scanArbiterDVFlags 遗漏标志 %s", check.name)
		}
	}
	var unused domain.ParsedMedia
	_ = unused
}

func BenchmarkMetainfoTCScanScaling(b *testing.B) {
	sizes := []int{216, 864, 3456, 13824}
	variants := []struct {
		name   string
		prefix string
		unit   string
	}{
		{"TC", "", "Track.TC."},
		{"EN", "", "Track.EN."},
		{"GrpTC", "[Grp] ", "Track.TC."},
	}
	for _, v := range variants {
		for _, sz := range sizes {
			n := (sz - len(v.prefix)) / len(v.unit)
			if n < 1 {
				n = 1
			}
			s := v.prefix + strings.Repeat(v.unit, n)
			b.Run(fmt.Sprintf("%s_%dB", v.name, sz), func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					var ev dialectEvidence
					extractTechSpecsFast(s, &ev)
				}
			})
		}
	}
}

func BenchmarkMetainfoDVProfile(b *testing.B) {
	cases := []struct {
		name  string
		title string
		sub   string
	}{
		{"WEB-DL_DV", "Severance.S02E01.2025.2160p.ATVP.WEB-DL.DDP5.1.Atmos.DV.H.265-NTb", "人生切割术 第二季 第01集 | 简繁中字"},
		{"REMUX_DV", "Dune.Part.Two.2024.2160p.UHD.BluRay.REMUX.HEVC.DV.HDR10.TrueHD.7.1.Atmos-FraMeSToR", "沙丘2 | 中英特效字幕"},
		{"Non_DV", "[LoliHouse] 葬送的芙莉莲 / Sousou no Frieren - 01 [WebRip 1080p HEVC-10bit AAC][简繁日内封字幕]", "备注：简中 / 繁中 / CHS&CHT / 中日双语 / 内封字幕"},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = ParseTitle(tc.title, tc.sub)
			}
		})
	}
}
