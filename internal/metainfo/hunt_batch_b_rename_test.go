package metainfo

import (
	"strings"
	"testing"
)

func TestHunt2_03_RenderAndSanitizeIllegalFilenameChars(t *testing.T) {
	const forbidden = `?*<>|"`

	cases := []struct {
		name     string
		title    string
		year     string
		wantDir  string
		wantFile string
	}{
		{
			name:     "What If问号",
			title:    "What If...?",
			year:     "2021",
			wantDir:  "What If... (2021)",
			wantFile: "What If... (2021).mkv",
		},
		{
			name:     "MASH星号",
			title:    "M*A*S*H",
			year:     "1972",
			wantDir:  "M A S H (1972)",
			wantFile: "M A S H (1972).mkv",
		},
		{
			name:     "引号尖括号竖线",
			title:    `The "Good" <Bad> | Ugly`,
			year:     "2020",
			wantDir:  "The Good Bad Ugly (2020)",
			wantFile: "The Good Bad Ugly (2020).mkv",
		},
	}

	for _, winMode := range []bool{false, true} {
		opts := RenameContextOptions{WindowsMode: winMode}
		for _, tc := range cases {
			rendered, err := RenderRenamePath(MovieStandardFormat, map[string]any{
				"title":   tc.title,
				"year":    tc.year,
				"fileExt": ".mkv",
			}, "", opts)
			if err != nil {
				t.Fatalf("RenderRenamePath(%s, win=%v) err=%v", tc.name, winMode, err)
			}
			if strings.ContainsAny(rendered, forbidden) {
				t.Fatalf("RenderRenamePath(%s, win=%v) 残留非法字符: %q", tc.name, winMode, rendered)
			}
			want := tc.wantDir + "/" + tc.wantFile
			if rendered != want {
				t.Fatalf("RenderRenamePath(%s, win=%v) = %q, want %q", tc.name, winMode, rendered, want)
			}
		}

		// 直接对插件或模板输出路径调用 SanitizeRenderedPath（绕过 BuildRenameContext）也必须彻底清洗 6 个非法字符且无尾随空格/点
		directCases := []struct {
			raw  string
			want string
		}{
			{"What If...? (2021)/What If...?.mkv", "What If... (2021)/What If.mkv"},
			{"What If...?/What If...? - S01E01.mkv", "What If/What If... - S01E01.mkv"},
			{"M*A*S*H (1972)/M*A*S*H - S01E01.mkv", "M A S H (1972)/M A S H - S01E01.mkv"},
			{`The "Good" <Bad> | Ugly (2020)/The "Good" <Bad> | Ugly (2020).mkv`, "The Good Bad Ugly (2020)/The Good Bad Ugly (2020).mkv"},
		}
		for _, dc := range directCases {
			got, err := SanitizeRenderedPath(dc.raw, "", opts)
			if err != nil {
				t.Fatalf("SanitizeRenderedPath(%q, win=%v) err=%v", dc.raw, winMode, err)
			}
			if strings.ContainsAny(got, forbidden) {
				t.Fatalf("SanitizeRenderedPath(%q, win=%v) 残留非法字符: %q", dc.raw, winMode, got)
			}
			if got != dc.want {
				t.Fatalf("SanitizeRenderedPath(%q, win=%v) = %q, want %q", dc.raw, winMode, got, dc.want)
			}
		}
	}
}
