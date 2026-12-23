package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestIssue270_BuildRelPathLocalTransferAndCategoryBoundaryE2E(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "config")
	libRoot := filepath.Join(tmpDir, "library")
	dlRoot := filepath.Join(tmpDir, "downloads")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dlRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(cfgDir, "user.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("Open db failed: %v", err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}

	v2YAML := `movie:
  电影/华语电影:
    original_language: zh
tv:
  剧集/华语剧集:
    origin_country: CN
  动漫/日韩动漫:
    genre_ids: '16'
    origin_country: JP
`
	catMatcher, err := metainfo.NewCategoryMatcherFromYAML(v2YAML)
	if err != nil {
		t.Fatalf("NewCategoryMatcherFromYAML failed: %v", err)
	}

	s1 := 1
	e1 := 1
	parsed := &domain.ParsedMedia{
		Title:        "Example Show",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		BeginSeason:  &s1,
		BeginEpisode: &e1,
	}
	media := &domain.MediaInfo{
		Title:         "Example Show",
		Year:          "2025",
		Type:          domain.MediaTypeTV,
		OriginCountry: []string{"CN"},
	}
	srcFile := filepath.Join(dlRoot, "Example.Show.S01E01.mkv")
	if err := os.WriteFile(srcFile, []byte("sample-video"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. 生成含两级分类的 MediaRelPath（关闭一级类型目录，开启二级分类目录）
	rel, err := buildStandardMediaRelPathWithFlags(ctx, database, catMatcher, parsed, media, srcFile, true, false, true)
	if err != nil {
		t.Fatalf("buildStandardMediaRelPathWithFlags failed: %v", err)
	}
	wantRel := "剧集/华语剧集/Example Show (2025)/Season 01/Example Show - S01E01.mkv"
	if rel.String() != wantRel {
		t.Fatalf("MediaRelPath = %q, want %q", rel.String(), wantRel)
	}

	// 2. 非法穿越分类名必须被 buildStandardMediaRelPathWithFlags 直接拒绝
	badMedia := &domain.MediaInfo{
		Title:    "Example Show",
		Year:     "2025",
		Type:     domain.MediaTypeTV,
		Category: "../escape",
	}
	if _, err := buildStandardMediaRelPathWithFlags(ctx, database, catMatcher, parsed, badMedia, srcFile, true, false, true); err == nil {
		t.Fatalf("非法穿越分类名 '../escape' 必须被拒绝")
	}

	// 3. 经 localTransferExecutor 真实落盘，验证形成 <target>/剧集/华语剧集/<Show>/Season 1/... 两级目录
	exec := &localTransferExecutor{configDir: cfgDir, dbPath: dbPath}
	proj := domain.PathProjector{LocalRoot: libRoot}
	destPath := proj.LocalPath(rel)
	if err := exec.TransferLocal(ctx, srcFile, destPath, chain.TransferModeLocalCopy); err != nil {
		t.Fatalf("TransferLocal 落盘失败: %v", err)
	}
	wantDest := filepath.Join(libRoot, "剧集", "华语剧集", "Example Show (2025)", "Season 01", "Example Show - S01E01.mkv")
	if _, err := os.Stat(wantDest); err != nil {
		t.Fatalf("期望目标文件真实落盘于两级分类目录下(%s): %v", wantDest, err)
	}

}
