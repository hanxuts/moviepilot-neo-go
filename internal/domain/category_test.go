package domain

import (
	"reflect"
	"testing"
)

func TestValidateCategoryPath_Matrix(t *testing.T) {
	validCases := []struct {
		in       string
		wantNorm string
		wantSegs []string
		wantPref []string
	}{
		{
			in:       "华语电影",
			wantNorm: "华语电影",
			wantSegs: []string{"华语电影"},
			wantPref: []string{"华语电影"},
		},
		{
			in:       "电影/华语电影",
			wantNorm: "电影/华语电影",
			wantSegs: []string{"电影", "华语电影"},
			wantPref: []string{"电影", "电影/华语电影"},
		},
		{
			in:       "剧集/华语剧集",
			wantNorm: "剧集/华语剧集",
			wantSegs: []string{"剧集", "华语剧集"},
			wantPref: []string{"剧集", "剧集/华语剧集"},
		},
		{
			in:       "动漫/日韩动漫",
			wantNorm: "动漫/日韩动漫",
			wantSegs: []string{"动漫", "日韩动漫"},
			wantPref: []string{"动漫", "动漫/日韩动漫"},
		},
		{
			in:       "剧集/亚洲/华语剧集",
			wantNorm: "剧集/亚洲/华语剧集",
			wantSegs: []string{"剧集", "亚洲", "华语剧集"},
			wantPref: []string{"剧集", "剧集/亚洲", "剧集/亚洲/华语剧集"},
		},
		{
			in:       "Movies/Sci-Fi (CN)/4K HDR/Remux",
			wantNorm: "Movies/Sci-Fi (CN)/4K HDR/Remux",
			wantSegs: []string{"Movies", "Sci-Fi (CN)", "4K HDR", "Remux"},
			wantPref: []string{"Movies", "Movies/Sci-Fi (CN)", "Movies/Sci-Fi (CN)/4K HDR", "Movies/Sci-Fi (CN)/4K HDR/Remux"},
		},
	}

	for _, tc := range validCases {
		norm, segs, err := ValidateCategoryPath(tc.in)
		if err != nil {
			t.Fatalf("ValidateCategoryPath(%q) 应放行，实际返回错误: %v", tc.in, err)
		}
		if norm != tc.wantNorm {
			t.Fatalf("ValidateCategoryPath(%q) norm = %q, want %q", tc.in, norm, tc.wantNorm)
		}
		if !reflect.DeepEqual(segs, tc.wantSegs) {
			t.Fatalf("ValidateCategoryPath(%q) segs = %v, want %v", tc.in, segs, tc.wantSegs)
		}
		prefs, ok := CategoryPathPrefixes(tc.in)
		if !ok || !reflect.DeepEqual(prefs, tc.wantPref) {
			t.Fatalf("CategoryPathPrefixes(%q) = (%v, %v), want (%v, true)", tc.in, prefs, ok, tc.wantPref)
		}
	}

	invalidCases := []string{
		"",
		"   ",
		"/电影/华语",
		"电影/华语/",
		"电影//华语",
		"电影/ /华语",
		"电影 /华语",
		"电影/ 华语",
		`电影\华语`,
		"../电影",
		"电影/../剧集",
		"./电影",
		"电影/.",
		"电影/..",
		".",
		"..",
		"...",
		"电影/...",
		"电影\x00/华语",
		"电影\n/华语",
		"电影\t/华语",
		"C:/电影",
		"电影:华语",
		"电影/测试*片",
		"电影/测试?片",
		"a/b/c/d/e",
	}

	for _, raw := range invalidCases {
		if norm, segs, err := ValidateCategoryPath(raw); err == nil {
			t.Fatalf("ValidateCategoryPath(%q) 应被严格拒绝，实际返回 norm=%q segs=%v", raw, norm, segs)
		}
		if segs, ok := SplitCategoryPath(raw); ok || len(segs) != 0 {
			t.Fatalf("SplitCategoryPath(%q) 应拒绝，实际返回 (%v, %v)", raw, segs, ok)
		}
		if prefs, ok := CategoryPathPrefixes(raw); ok || len(prefs) != 0 {
			t.Fatalf("CategoryPathPrefixes(%q) 应拒绝，实际返回 (%v, %v)", raw, prefs, ok)
		}
	}
}

func TestSplitProfileCategories_PreservesNestedSlash(t *testing.T) {
	got := SplitProfileCategories("电影/华语电影,剧集/华语剧集;动漫/日韩动漫|华语电影，剧集/华语剧集")
	want := []string{"电影/华语电影", "剧集/华语剧集", "动漫/日韩动漫", "华语电影"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SplitProfileCategories = %v, want %v", got, want)
	}
}
