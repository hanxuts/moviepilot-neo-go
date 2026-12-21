package pluginsdk

import (
	"math"
	"strings"
	"testing"
)

func TestBatchH07_JinjaZfillWidthCap(t *testing.T) {
	cases := []struct {
		name    string
		tpl     string
		want    string
		wantLen int
	}{
		{
			name:    "filter_max_int64_capped",
			tpl:     `{{ "1"|zfill(9223372036854775807) }}`,
			wantLen: maxZfillWidth,
		},
		{
			name:    "method_max_int64_capped",
			tpl:     `{{ "1".zfill(9223372036854775807) }}`,
			wantLen: maxZfillWidth,
		},
		{
			name:    "filter_huge_billion_capped",
			tpl:     `{{ "1"|zfill(1000000000) }}`,
			wantLen: maxZfillWidth,
		},
		{
			name:    "pongo_colon_overflow_capped",
			tpl:     `{{ "7"|zfill:9223372036854775807 }}`,
			wantLen: maxZfillWidth,
		},
		{
			name: "normal_season_padding",
			tpl:  `Season {{ "1"|zfill(2) }} - {{ "42".zfill(4) }}`,
			want: "Season 01 - 0042",
		},
		{
			name: "zero_and_negative_width_noop",
			tpl:  `{{ "5"|zfill(0) }}-{{ "5".zfill(-3) }}`,
			want: "5-5",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := RenderJinjaTemplate(tc.tpl, map[string]any{})
			if err != nil {
				t.Fatalf("RenderJinjaTemplate(%q) failed: %v", tc.tpl, err)
			}
			if tc.want != "" && out != tc.want {
				t.Fatalf("got %q, want %q", out, tc.want)
			}
			if tc.wantLen > 0 {
				if len(out) != tc.wantLen {
					t.Fatalf("len(out) = %d, want %d", len(out), tc.wantLen)
				}
				if !strings.HasPrefix(out, strings.Repeat("0", tc.wantLen-1)) {
					t.Fatalf("unexpected zfill padding output prefix: %q", out[:min(16, len(out))])
				}
			}
		})
	}

	if got := applyZfill("9", math.MaxInt); len(got) != maxZfillWidth || !strings.HasSuffix(got, "9") {
		t.Fatalf("applyZfill(math.MaxInt) len=%d suffix=%q, want len=%d suffix=9", len(got), got[max(0, len(got)-1):], maxZfillWidth)
	}
}
