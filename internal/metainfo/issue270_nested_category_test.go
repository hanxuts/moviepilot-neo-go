package metainfo

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue270_ParseCategoryYAML_NestedAndSecurityMatrix(t *testing.T) {
	v2YAML := `
movie:
  电影/动画电影:
    genre_ids: '16'
  电影/华语电影:
    original_language: 'zh,cn,bo,za'
  电影/外语电影:
tv:
  动漫/日韩动漫:
    genre_ids: '16'
    origin_country: 'JP,KR'
  剧集/亚洲/华语剧集:
    origin_country: 'CN,TW,HK'
  剧集/华语剧集:
    original_language: 'zh'
  剧集/欧美剧集:
`
	cm, err := NewCategoryMatcherFromYAML(v2YAML)
	if err != nil {
		t.Fatalf("V2 多级 category.yaml 应成功解析: %v", err)
	}

	if got := cm.MatchMediaInfo(&domain.MediaInfo{
		Type:             domain.MediaTypeMovie,
		OriginalLanguage: "zh",
	}); got != "电影/华语电影" {
		t.Fatalf("电影/华语电影 匹配偏差: got %q", got)
	}
	if got := cm.MatchMediaInfo(&domain.MediaInfo{
		Type:          domain.MediaTypeTV,
		GenreIDs:      []int{16},
		OriginCountry: []string{"JP"},
	}); got != "动漫/日韩动漫" {
		t.Fatalf("动漫/日韩动漫 匹配偏差: got %q", got)
	}
	if got := cm.MatchMediaInfo(&domain.MediaInfo{
		Type:          domain.MediaTypeTV,
		OriginCountry: []string{"CN"},
	}); got != "剧集/亚洲/华语剧集" {
		t.Fatalf("三级分类 剧集/亚洲/华语剧集 匹配偏差: got %q", got)
	}
	if got := cm.MatchMediaInfo(&domain.MediaInfo{
		Type:             domain.MediaTypeTV,
		OriginalLanguage: "zh",
	}); got != "剧集/华语剧集" {
		t.Fatalf("剧集/华语剧集 匹配偏差: got %q", got)
	}
	if got := cm.MatchMediaInfo(&domain.MediaInfo{
		Type:          domain.MediaTypeTV,
		OriginCountry: []string{"US"},
	}); got != "剧集/欧美剧集" {
		t.Fatalf("兜底多级分类 剧集/欧美剧集 匹配偏差: got %q", got)
	}

	// 严格拒绝全部不安全分类名形态
	invalidNames := []string{
		"/电影/华语",
		"电影/华语/",
		"电影//华语",
		"电影/ /华语",
		"电影 /华语",
		`电影\华语`,
		"../电影",
		"电影/../剧集",
		"./电影",
		"电影/.",
		"电影/..",
		"电影\x00/华语",
		"C:/电影",
		"a/b/c/d/e",
	}
	for _, bad := range invalidNames {
		raw := fmt.Sprintf("movie:\n  %q:\n    original_language: zh\n", bad)
		if _, err := ParseCategoryYAML(raw); err == nil {
			t.Fatalf("ParseCategoryYAML 应拒绝非法分类名 %q", bad)
		}
	}
}

func TestIssue270_RenderRenamePath_WithNestedCategoryTemplate(t *testing.T) {
	s1 := 1
	e1 := 1
	pm := &domain.ParsedMedia{
		Title:        "Example Show",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		BeginSeason:  &s1,
		BeginEpisode: &e1,
	}
	media := &domain.MediaInfo{
		Title:    "Example Show",
		Year:     "2025",
		Type:     domain.MediaTypeTV,
		Category: "剧集/华语剧集",
	}
	tpl := "{{category}}/{{title_year}}/Season {{season}}/{{title}} - {{season_episode}}{{fileExt}}"
	ctxMap := BuildRenameContext(pm, media, ".mkv")
	got, err := RenderRenamePath(tpl, ctxMap, "")
	if err != nil {
		t.Fatalf("RenderRenamePath 渲染多级 {{category}} 失败: %v", err)
	}
	want := "剧集/华语剧集/Example Show (2025)/Season 1/Example Show - S01E01.mkv"
	if got != want {
		t.Fatalf("RenderRenamePath = %q, want %q", got, want)
	}

	// 校验带 baseDir 时合法多级目录放行，路径穿越段严格拦截
	baseDir := t.TempDir()
	full, err := RenderRenamePath(tpl, ctxMap, baseDir)
	if err != nil {
		t.Fatalf("RenderRenamePath(baseDir) 失败: %v", err)
	}
	wantFull := filepath.Join(baseDir, "剧集", "华语剧集", "Example Show (2025)", "Season 1", "Example Show - S01E01.mkv")
	if full != wantFull {
		t.Fatalf("RenderRenamePath(baseDir) = %q, want %q", full, wantFull)
	}

	badMedia := &domain.MediaInfo{
		Title:    "Example Show",
		Year:     "2025",
		Type:     domain.MediaTypeTV,
		Category: "../escape",
	}
	badCtx := BuildRenameContext(pm, badMedia, ".mkv")
	if out, err := RenderRenamePath(tpl, badCtx, baseDir); err == nil {
		t.Fatalf("RenderRenamePath 应对包含 '..' 的 category 报错拦截，实际输出 %q", out)
	}
}
