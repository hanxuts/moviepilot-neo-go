package strm

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestParityP1C_SafeDeleteStrmProtectsTypeAndCategoryDirs(t *testing.T) {
	ctx := context.Background()
	strmRoot := t.TempDir()
	store := NewMemoryStore()

	customCatDir := filepath.Join(strmRoot, "电视剧", "自定义番剧")
	writer := NewWriter(WriterConfig{
		Projector:       domain.PathProjector{CloudRoot: "/media", StrmRoot: strmRoot},
		RedirectBaseURL: "http://example.com/redirect",
		SigningSecret:   "p1c-parent-guard-secret",
		Store:           store,
	})
	writer.SetPathGuard([]string{strmRoot}, nil, nil)
	writer.SetProtectedBoundaryDirs([]string{customCatDir})

	// 1. SafeDeleteStrm：删空最后一条 .strm，回收季目录与剧集目录，严格保留一级类型目录「电视剧」与标准二级分类「国产剧」
	stdCatDir := filepath.Join(strmRoot, "电视剧", "国产剧")
	relStd, err := domain.NewMediaRelPath("电视剧/国产剧/Example Drama (2025)/Season 1/Example.S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}
	resStd, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath:  relStd,
		StorageSlug:   "u115",
		RemoteFileID:  "f-std-1",
		PickCode:      "pc-std-1",
		CloudUploaded: true,
	})
	if err != nil {
		t.Fatalf("WriteAtomic std failed: %v", err)
	}
	if err := writer.SafeDeleteStrm(ctx, resStd.StrmPath); err != nil {
		t.Fatalf("SafeDeleteStrm std failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stdCatDir, "Example Drama (2025)")); !os.IsNotExist(err) {
		t.Fatalf("空剧集目录应被回收，实际仍存在")
	}
	if _, err := os.Stat(stdCatDir); err != nil {
		t.Fatalf("标准二级分类目录「电视剧/国产剧」绝不可被误删: %v", err)
	}
	if _, err := os.Stat(filepath.Join(strmRoot, "电视剧")); err != nil {
		t.Fatalf("一级类型目录「电视剧」绝不可被误删: %v", err)
	}

	// 2. SafeDeleteStrm：保护通过 SetProtectedBoundaryDirs 注入的自定义二级分类目录
	relCustom, err := domain.NewMediaRelPath("电视剧/自定义番剧/Example Anime (2025)/Season 1/Anime.S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}
	resCustom, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath:  relCustom,
		StorageSlug:   "u115",
		RemoteFileID:  "f-cust-1",
		PickCode:      "pc-cust-1",
		CloudUploaded: true,
	})
	if err != nil {
		t.Fatalf("WriteAtomic custom failed: %v", err)
	}
	if err := writer.SafeDeleteStrm(ctx, resCustom.StrmPath); err != nil {
		t.Fatalf("SafeDeleteStrm custom failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(customCatDir, "Example Anime (2025)")); !os.IsNotExist(err) {
		t.Fatalf("自定义分类下的空剧集目录应被回收")
	}
	if _, err := os.Stat(customCatDir); err != nil {
		t.Fatalf("自定义二级分类目录「电视剧/自定义番剧」绝不可被误删: %v", err)
	}

	// 3. SafeDeleteOrphanStrm：删空英文一级类型目录 Movies 下孤儿 .strm，严格保留 Movies
	moviesDir := filepath.Join(strmRoot, "Movies")
	orphanMovieDir := filepath.Join(moviesDir, "Orphan Film (2024)")
	if err := os.MkdirAll(orphanMovieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	orphanStrm := filepath.Join(orphanMovieDir, "Orphan Film (2024).strm")
	if err := os.WriteFile(orphanStrm, []byte("http://example.com/redirect/orphan"), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(orphanStrm)
	if err != nil {
		t.Fatal(err)
	}
	deleted, err := writer.SafeDeleteOrphanStrm(ctx, orphanStrm, fi)
	if err != nil || !deleted {
		t.Fatalf("SafeDeleteOrphanStrm 应成功删除孤儿: deleted=%v err=%v", deleted, err)
	}
	if _, err := os.Stat(orphanMovieDir); !os.IsNotExist(err) {
		t.Fatalf("孤儿影片目录应被回收")
	}
	if _, err := os.Stat(moviesDir); err != nil {
		t.Fatalf("一级类型目录 Movies 绝不可被误删: %v", err)
	}

	// 4. MoveOrRenameStrm：将 TV/OldShow 移走后，旧空目录回收但一级类型目录 TV 必须保留
	tvDir := filepath.Join(strmRoot, "TV")
	relOld, _ := domain.NewMediaRelPath("TV/OldShow/Season 1/OldShow.S01E01.mkv")
	relNew, _ := domain.NewMediaRelPath("TV/NewShow/Season 1/NewShow.S01E01.mkv")
	resOld, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath:  relOld,
		StorageSlug:   "u115",
		RemoteFileID:  "f-mv-1",
		PickCode:      "pc-mv-1",
		CloudUploaded: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.MoveOrRenameStrm(ctx, resOld.StrmPath, WriteInput{
		MediaRelPath:  relNew,
		StorageSlug:   "u115",
		RemoteFileID:  "f-mv-1",
		PickCode:      "pc-mv-1",
		CloudUploaded: true,
	}, false); err != nil {
		t.Fatalf("MoveOrRenameStrm failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tvDir, "OldShow")); !os.IsNotExist(err) {
		t.Fatalf("旧剧集目录 OldShow 应被回收")
	}
	if _, err := os.Stat(tvDir); err != nil {
		t.Fatalf("一级类型目录 TV 绝不可被误删: %v", err)
	}
}
