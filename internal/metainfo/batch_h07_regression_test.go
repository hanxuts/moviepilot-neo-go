package metainfo

import (
	"strings"
	"testing"

	"github.com/flosch/pongo2/v6"
)

func TestBatchH07_PongoZfillWidthCap(t *testing.T) {
	set := getRestrictedPongoSet()

	cases := []struct {
		name    string
		tpl     string
		want    string
		wantLen int
	}{
		{
			name:    "pongo_zfill_max_int64",
			tpl:     `{{ "1"|zfill:9223372036854775807 }}`,
			wantLen: 128,
		},
		{
			name:    "pongo_zfill_huge_1e9",
			tpl:     `{{ "1"|zfill:1000000000 }}`,
			wantLen: 128,
		},
		{
			name: "pongo_zfill_normal",
			tpl:  `Season {{ season|zfill:2 }}`,
			want: "Season 03",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tpl, err := set.FromString(tc.tpl)
			if err != nil {
				t.Fatalf("FromString(%q) failed: %v", tc.tpl, err)
			}
			out, err := tpl.Execute(pongo2.Context{"season": 3})
			if err != nil {
				t.Fatalf("Execute(%q) failed: %v", tc.tpl, err)
			}
			if tc.want != "" && out != tc.want {
				t.Fatalf("got %q, want %q", out, tc.want)
			}
			if tc.wantLen > 0 {
				if len(out) != tc.wantLen || !strings.HasSuffix(out, "1") {
					t.Fatalf("got len=%d out=%q, want len=%d ending with 1", len(out), out, tc.wantLen)
				}
			}
		})
	}
}

func TestBatchH07_CategoryYAMLNullFallback(t *testing.T) {
	validCases := []struct {
		name string
		yaml string
	}{
		{
			name: "empty_colon",
			yaml: "movie:\n  华语电影:\n    original_language: zh\n  外语电影:\n",
		},
		{
			name: "explicit_null_lower",
			yaml: "movie:\n  华语电影:\n    original_language: zh\n  外语电影: null\n",
		},
		{
			name: "explicit_null_title",
			yaml: "movie:\n  华语电影:\n    original_language: zh\n  外语电影: Null\n",
		},
		{
			name: "explicit_null_upper",
			yaml: "movie:\n  华语电影:\n    original_language: zh\n  外语电影: NULL\n",
		},
		{
			name: "explicit_tilde",
			yaml: "movie:\n  华语电影:\n    original_language: zh\n  外语电影: ~\n",
		},
	}

	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := ParseCategoryYAML(tc.yaml)
			if err != nil {
				t.Fatalf("ParseCategoryYAML(%s) unexpected error: %v", tc.name, err)
			}
			if len(cfg.Movie) != 2 {
				t.Fatalf("len(cfg.Movie) = %d, want 2", len(cfg.Movie))
			}
			if cfg.Movie[1].Name != "外语电影" || len(cfg.Movie[1].Conditions) != 0 {
				t.Fatalf("fallback rule mismatch: %+v", cfg.Movie[1])
			}
		})
	}

	// 带引号的 "null" 与 "~" 属于字符串而非 YAML null，严格模式必须继续拒绝
	invalidCases := []string{
		"movie:\n  外语电影: \"null\"\n",
		"movie:\n  外语电影: \"~\"\n",
	}
	for _, raw := range invalidCases {
		if _, err := ParseCategoryYAML(raw); err == nil {
			t.Fatalf("expected error for quoted string fallback: %s", raw)
		}
	}
}

func TestBatchH07_EpisodeOffsetASTUpperBound(t *testing.T) {
	compileRule := func(t *testing.T, pattern, offsetExpr string, endGrp int) []compiledEpisodeFormatRule {
		t.Helper()
		b := compileOverlayBundle(nil, []EpisodeFormatRule{
			{
				Name:       "test-rule",
				Pattern:    pattern,
				BeginGrp:   1,
				EndGrp:     endGrp,
				OffsetExpr: offsetExpr,
			},
		})
		if len(b.epRules) != 1 {
			t.Fatalf("expected 1 compiled episode format rule, got %d", len(b.epRules))
		}
		return b.epRules
	}

	// 1. 超出 maxEpisodeOffsetResult (99999) 的加法/乘法偏移必须被拦截，不得输出畸形超大集号
	for _, expr := range []string{"EP+999999999999999", "EP*1000000000", "EP+9223372036854775807"} {
		rules := compileRule(t, `E(\d+)`, expr, 0)
		_, beg, end, ok := applyEpisodeFormatRulesWithBundle("SampleShow E02 1080p.mkv", rules)
		if !ok || beg == nil || end != nil {
			t.Fatalf("expr=%s: ok=%v beg=%v end=%v", expr, ok, beg, end)
		}
		if *beg != 2 {
			t.Fatalf("expr=%s: 超上界偏移不应生效，got beg=%d want original 2", expr, *beg)
		}
	}

	// 2. 双端集号范围中若结束集超上界（60000 <= 99999 但 120000 > 99999），须原子保持原始区间避免反转
	rulesRange := compileRule(t, `E(\d+)-E(\d+)`, "EP*60000", 2)
	_, beg, end, ok := applyEpisodeFormatRulesWithBundle("SampleShow E01-E02 1080p.mkv", rulesRange)
	if !ok || beg == nil || end == nil {
		t.Fatalf("range overflow: ok=%v beg=%v end=%v", ok, beg, end)
	}
	if *beg != 1 || *end != 2 {
		t.Fatalf("range overflow 应原子保留原始区间 [1,2]，实际 [%d,%d]", *beg, *end)
	}

	// 3. 合法范围内偏移正常工作
	rulesOK := compileRule(t, `E(\d+)-E(\d+)`, "EP+12", 2)
	_, beg, end, ok = applyEpisodeFormatRulesWithBundle("SampleShow E01-E03 1080p.mkv", rulesOK)
	if !ok || beg == nil || end == nil || *beg != 13 || *end != 15 {
		t.Fatalf("valid offset EP+12 mismatch: ok=%v beg=%v end=%v", ok, beg, end)
	}
}
