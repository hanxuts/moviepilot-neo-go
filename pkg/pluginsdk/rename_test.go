package pluginsdk

import (
	"reflect"
	"testing"
)

func TestSanitizeRenameDict(t *testing.T) {
	t.Run("nil与空字典返回非nil空map", func(t *testing.T) {
		gotNil := SanitizeRenameDict(nil)
		if gotNil == nil || len(gotNil) != 0 {
			t.Fatalf("SanitizeRenameDict(nil) = %#v, want empty non-nil map", gotNil)
		}
		gotEmpty := SanitizeRenameDict(map[string]any{})
		if gotEmpty == nil || len(gotEmpty) != 0 {
			t.Fatalf("SanitizeRenameDict(empty) = %#v, want empty non-nil map", gotEmpty)
		}
	})

	t.Run("过滤下划线内部键并保留非字符串字段", func(t *testing.T) {
		in := map[string]any{
			"_internal": "secret",
			"__meta":    123,
			"season":    2,
			"tmdbid":    nil,
			"tags":      []string{"a", "b"},
		}
		got := SanitizeRenameDict(in)
		if _, exists := got["_internal"]; exists {
			t.Fatalf("内部键 _internal 应被过滤")
		}
		if _, exists := got["__meta"]; exists {
			t.Fatalf("内部键 __meta 应被过滤")
		}
		if got["season"] != 2 || got["tmdbid"] != nil {
			t.Fatalf("非字符串字段应原样保留: %#v", got)
		}
		if !reflect.DeepEqual(got["tags"], []string{"a", "b"}) {
			t.Fatalf("切片字段应原样保留: %#v", got["tags"])
		}
	})

	t.Run("单段字段斜杠反斜杠冒号与多空格清洗", func(t *testing.T) {
		in := map[string]any{
			"title":             "Fate/stay night",
			"en_title":          "Face/Off",
			"original_title":    `Top Gun: Maverick\Special`,
			"original_name":     `Series/S01\Demo: Episode 01`,
			"org_string":        "Show.Name/Part.1\\1080p\x00\n",
			"audioCodec":        "DTS:X 7.1",
			"title_year":        "Fate/stay night (2014)",
			"wordRewrittenName": "A/B\\C:D",
		}
		got := SanitizeRenameDict(in)
		cases := map[string]string{
			"title":             "Fate stay night",
			"en_title":          "Face Off",
			"original_title":    "Top Gun： Maverick Special",
			"original_name":     "Series S01 Demo： Episode 01",
			"org_string":        "Show.Name Part.1 1080p",
			"audioCodec":        "DTS-X 7.1",
			"title_year":        "Fate stay night (2014)",
			"wordRewrittenName": "A B C：D",
		}
		for k, want := range cases {
			if got[k] != want {
				t.Errorf("field %q = %q, want %q", k, got[k], want)
			}
		}
	})

	t.Run("严格路径字段额外剥离dotdot", func(t *testing.T) {
		in := map[string]any{
			"variant":       "../Director/Cut\\..2024",
			"customization": `..\HDR/DV`,
			"part":          "../part1",
			"title":         "../Movie/Name", // title 非 strict，保留 ..
		}
		got := SanitizeRenameDict(in)
		if got["variant"] != "Director Cut 2024" {
			t.Fatalf("variant = %q, want %q", got["variant"], "Director Cut 2024")
		}
		if got["customization"] != "HDR DV" {
			t.Fatalf("customization = %q, want %q", got["customization"], "HDR DV")
		}
		if got["part"] != "part1" {
			t.Fatalf("part = %q, want %q", got["part"], "part1")
		}
		if got["title"] != ".. Movie Name" {
			t.Fatalf("title = %q, want %q", got["title"], ".. Movie Name")
		}
	})

	t.Run("非单段字段保留斜杠但清洗控制字符与冒号", func(t *testing.T) {
		in := map[string]any{
			"category": "Anime/TV:1",
			"fileExt":  ".mkv\x01",
		}
		got := SanitizeRenameDict(in)
		if got["category"] != "Anime/TV：1" {
			t.Fatalf("category = %q, want %q", got["category"], "Anime/TV：1")
		}
		if got["fileExt"] != ".mkv" {
			t.Fatalf("fileExt = %q, want %q", got["fileExt"], ".mkv")
		}
	})
}

func TestSanitizeSingleSegment(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"Fate/stay night", "Fate stay night"},
		{"Face/Off", "Face Off"},
		{"Top Gun: Maverick", "Top Gun： Maverick"},
		{"DTS:X", "DTS-X"},
		{"  a / b \\ c  \x00\t", "a b c"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := SanitizeSingleSegment(tc.in); got != tc.want {
			t.Errorf("SanitizeSingleSegment(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestWhitelistHelpers(t *testing.T) {
	if !IsSingleSegmentRenameField("title") || !IsSingleSegmentRenameField("org_string") || !IsSingleSegmentRenameField("original_name") {
		t.Fatalf("title、org_string 与 original_name 应属于单段清洗白名单")
	}
	if IsSingleSegmentRenameField("category") {
		t.Fatalf("category 不应属于单段清洗白名单")
	}
	if !IsStrictPathRenameField("variant") || !IsStrictPathRenameField("customization") || !IsStrictPathRenameField("part") {
		t.Fatalf("variant/customization/part 应属于严格路径白名单")
	}
	if IsStrictPathRenameField("title") {
		t.Fatalf("title 不应属于严格路径白名单")
	}
}

func TestHunt2_03_SanitizeIllegalFilenameChars(t *testing.T) {
	t.Run("清洗全部6个非法字符并折叠空格", func(t *testing.T) {
		cases := []struct {
			in   string
			want string
		}{
			{"What If...?", "What If..."},
			{"M*A*S*H", "M A S H"},
			{`The "Good" <Bad> | Ugly`, "The Good Bad Ugly"},
			{"DTS:X ?*<>|\" 7.1", "DTS-X 7.1"},
			{`Show: Part 1? * <Director> | "Cut"`, "Show： Part 1 Director Cut"},
		}
		for _, tc := range cases {
			if got := SanitizeIllegalFilenameChars(tc.in); got != tc.want {
				t.Errorf("SanitizeIllegalFilenameChars(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if got := SanitizeSingleSegment(tc.in); got != tc.want {
				t.Errorf("SanitizeSingleSegment(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("SanitizeRenameField三类字段统一去除非法字符", func(t *testing.T) {
		in := map[string]any{
			"title":         `What If...? "2021"`,
			"en_title":      "M*A*S*H",
			"original_name": `The "Good" <Bad> | Ugly`,
			"variant":       `../Cut*<2>|"Final"?`,
			"category":      `Sci-Fi/What? <Alt>`,
		}
		got := SanitizeRenameDict(in)
		want := map[string]string{
			"title":         "What If... 2021",
			"en_title":      "M A S H",
			"original_name": "The Good Bad Ugly",
			"variant":       "Cut 2 Final",
			"category":      "Sci-Fi/What Alt",
		}
		for k, w := range want {
			if got[k] != w {
				t.Errorf("SanitizeRenameDict[%q] = %q, want %q", k, got[k], w)
			}
		}
	})
}
