package filter

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func referenceSanitizeSubtitleForFeatureScan(desc string) string {
	if desc == "" {
		return desc
	}
	out := reSubNegOrCompareTech.ReplaceAllString(desc, " ")
	out = reSubAudioSourceNoise.ReplaceAllString(out, " ")
	out = reSubExtraResNoise.ReplaceAllString(out, " ")
	return out
}

func TestSubtitle10kSanitizeParityAndTriggers(t *testing.T) {
	f, err := os.Open("../../testdata/corpus/subtitle_10k.jsonl.gz")
	if err != nil {
		t.Fatalf("打开 subtitle_10k 失败: %v", err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("解压 subtitle_10k 失败: %v", err)
	}
	defer gz.Close()

	sc := bufio.NewScanner(gz)
	sc.Buffer(make([]byte, 1024*1024), 8*1024*1024)

	samples := 0
	triggered := 0
	regexMatched := 0
	changed := 0

	for sc.Scan() && samples < 10000 {
		var row struct {
			Title    string `json:"title"`
			Subtitle string `json:"subtitle"`
		}
		if json.Unmarshal(sc.Bytes(), &row) != nil || row.Title == "" {
			continue
		}
		samples++
		want := referenceSanitizeSubtitleForFeatureScan(row.Subtitle)
		got := sanitizeSubtitleForFeatureScan(row.Subtitle)
		if got != want {
			t.Fatalf("样本 #%d 清洗不一致: sub=%q got=%q want=%q", samples, row.Subtitle, got, want)
		}
		flags := classifySubtitleNoiseFlags(row.Subtitle)
		if flags != 0 {
			triggered++
			if ((flags&subNoiseTech) != 0 && reSubNegOrCompareTech.MatchString(row.Subtitle)) ||
				((flags&subNoiseAudioDVD) != 0 && reSubAudioSourceNoise.MatchString(row.Subtitle)) ||
				((flags&subNoiseExtraRes) != 0 && reSubExtraResNoise.MatchString(row.Subtitle)) {
				regexMatched++
			}
		}
		if got != row.Subtitle {
			changed++
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("扫描 subtitle_10k 失败: %v", err)
	}
	if samples != 10000 {
		t.Fatalf("预期 10000 条样本，实际 %d", samples)
	}
	if triggered > 50 {
		t.Fatalf("副标题精筛触发次数过高（预期极低空转），got=%d", triggered)
	}
	t.Logf("samples=%d triggered=%d regexMatched=%d changed=%d", samples, triggered, regexMatched, changed)
}

func TestSubtitleNoisePreservationAndFlags(t *testing.T) {
	noTriggerCases := []string{
		"无中字 仅英字",
		"官方源码",
		"未附中字",
		"中英特效字幕",
		"简繁双语 内封字幕",
		"杜比视界 国粤双语",
		"仅英字 无中文字幕",
	}
	for _, sub := range noTriggerCases {
		if flags := classifySubtitleNoiseFlags(sub); flags != 0 {
			t.Errorf("常规副标题 %q 不应置位噪声掩码，got=%#x", sub, flags)
		}
		if got, want := sanitizeSubtitleForFeatureScan(sub), referenceSanitizeSubtitleForFeatureScan(sub); got != want {
			t.Errorf("清洗结果不一致 %q: got=%q want=%q", sub, got, want)
		}
	}

	noiseCases := []string{
		"对比WEB-DL 简繁中字",
		"非x265 压制",
		"含DVD国配 中文字幕",
		"另附480p花絮",
		"附赠2K特典",
		"非REMUX / 对比HDR10+ / 洗自原盘",
		"not HDR10 / no DV / vs WEB-DL",
		"non-DoVi 1080p",
		"含DVD台配",
		"仅附720p预告",
	}
	for _, sub := range noiseCases {
		got := sanitizeSubtitleForFeatureScan(sub)
		want := referenceSanitizeSubtitleForFeatureScan(sub)
		if got != want {
			t.Errorf("噪声剥离不一致 %q: got=%q want=%q", sub, got, want)
		}
		if got == sub {
			t.Errorf("预期噪声短语被剥离 %q，实际未变化", sub)
		}
	}

	// 验证典型组合保留 #244/#245 全部语义
	prof := domain.StructuredFilterProfile{
		Name:    "test",
		Enabled: true,
		L1: domain.L1HardGates{
			BlockedSources:    []string{"DVD", "CAM", "TS"},
			RequireChineseSub: true,
		},
		L2Tiers: []domain.L2QualityTier{
			{Name: "1080p BluRay", Resolutions: []string{"1080p"}, Sources: []string{"BluRay"}},
		},
	}
	dec := EvaluateProfile(prof,
		&domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "BluRay"},
		&domain.TorrentInfo{
			Title:       "Sample.Movie.2024.1080p.BluRay.x264-Group",
			Description: "简繁中字 | 对比WEB-DL | 含DVD国配 | 另附480p花絮",
			Seeders:     10,
		},
	)
	if !dec.Passed {
		t.Fatalf("对比WEB-DL/含DVD国配/另附480p花絮 应被剥离并正常放行，实际拒绝: %s", dec.RejectReason)
	}
}

func TestBracketCacheParityAndTCBoundaries(t *testing.T) {
	cases := []struct {
		name     string
		text     string
		wantSub  bool
		wantCAM  bool
	}{
		{"square_tc", "Movie.2024.1080p.[TC]", true, false},
		{"wide_square_tc", "Movie.2024.1080p.【TC】", true, false},
		{"paren_tc", "Movie.2024.1080p.(TC)", true, false},
		{"wide_paren_tc", "Movie.2024.1080p.（TC）", true, false},
		{"pair_chs_tc", "Movie.2024.1080p.CHS&TC", true, false},
		{"pair_zh_tc", "Movie.2024.1080p.简繁/TC", true, false},
		{"hd_tc", "Movie.2024.HD.TC.x264", false, true},
		{"tc_rip", "Movie.2024.TC.Rip.x264", false, true},
		{"bare_tc", "Movie.2024.TC.x264", false, true},
		{"unclosed_open_sq", "[Movie.2024.TC.x264", false, true},
		{"unclosed_open_paren", "(Movie.2024.TC.x264", false, true},
		{"unclosed_open_hex", "【Movie.2024.TC.x264", false, true},
		{"unclosed_open_wide_paren", "（Movie.2024.TC.x264", false, true},
		{"unclosed_close", "Movie.2024].TC.x264", false, true},
		{"nested_square_inner", "[outer [TC] outer]", true, false},
		{"nested_square_outer", "[outer TC [inner] outer]", false, true},
		{"nested_paren_inner", "(outer (TC) outer)", true, false},
		{"nested_paren_outer", "(outer TC (inner) outer)", false, true},
		{"mixed_grp_then_tc", "[Grp] Track.TC.Track.TC", false, true},
		{"many_tc_no_brackets", strings.Repeat("Track.TC.", 200), false, true},
		{"many_tc_after_grp", "[Grp] " + strings.Repeat("Track.TC.", 200), false, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bits, ext := scanTokensExt(tc.text)
			gotSub := (bits & ftCNSubASCII) != 0
			if gotSub != tc.wantSub {
				t.Errorf("ftCNSubASCII mismatch for %q: got=%v want=%v", tc.text, gotSub, tc.wantSub)
			}
			gotCAM := hasNonTitleAmbiguousCamToken(tc.text) || (bits&ftCAMStrict) != 0
			if gotCAM != tc.wantCAM {
				t.Errorf("CAM mismatch for %q: got=%v want=%v (ext=%#x)", tc.text, gotCAM, tc.wantCAM, ext)
			}
		})
	}

	// 验证 filterBracketCache 与逐次扫描 isInsideSubtitleBrackets / isInsideAnyBrackets 100% 等价
	fuzzInputs := []string{
		"[GB] [TC] (TC) 【TC】 （TC）",
		"[outer [GB] [TC] outer]",
		"【outer [TC] (GB) 【内】】",
		"[unclosed 【TC】 [GB] (TC",
		"no brackets TC GB here",
		"[Grp] Track.TC.Track.TC.GB.TC",
	}
	for _, s := range fuzzInputs {
		var bc filterBracketCache
		for i := 0; i < len(s); i++ {
			if i+2 <= len(s) && (s[i:i+2] == "TC" || s[i:i+2] == "GB") {
				wantSub := isInsideSubtitleBrackets(s, i, i+2)
				gotSub := bc.insideSubBrackets(s, i, i+2)
				if gotSub != wantSub {
					t.Fatalf("insideSubBrackets 不一致 s=%q pos=%d: got=%v want=%v", s, i, gotSub, wantSub)
				}
				wantAny := isInsideAnyBrackets(s, i, i+2)
				gotAny := bc.insideAnyBrackets(s, i, i+2)
				if gotAny != wantAny {
					t.Fatalf("insideAnyBrackets 不一致 s=%q pos=%d: got=%v want=%v", s, i, gotAny, wantAny)
				}
			}
		}
	}
}

func makeRepeatPattern(prefix, unit string, targetBytes int) string {
	n := (targetBytes - len(prefix)) / len(unit)
	if n < 1 {
		n = 1
	}
	return prefix + strings.Repeat(unit, n)
}

func BenchmarkTCScanScaling(b *testing.B) {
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
			s := makeRepeatPattern(v.prefix, v.unit, sz)
			b.Run(fmt.Sprintf("%s_%dB", v.name, sz), func(b *testing.B) {
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					_ = scanCombinedTokens(s)
				}
			})
		}
	}
}
