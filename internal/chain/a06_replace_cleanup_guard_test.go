package chain

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestA06_CleanupReplacedOldTargetsProtectsCategoryBoundaryDirs 验证 A-06：
// 洗版替旧/重新整理清理空父目录时（含本地媒体库与 STRM 根），必须严格保护一级类型目录与标准/自定义二级分类边界目录，
// 同时正常回收空季目录与空影片目录（包括无二级分类时的直接剧集目录）。
func TestA06_CleanupReplacedOldTargetsProtectsCategoryBoundaryDirs(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	localRoot := filepath.Join(tmp, "library")
	strmRoot := filepath.Join(tmp, "strm")
	rawDir := filepath.Join(tmp, "downloads")

	// 1. 本地标准二级分类：电视剧/国产剧/OldShow (2024)/Season 01/OldShow.S01E01.mkv
	stdCatDir := filepath.Join(localRoot, "电视剧", "国产剧")
	oldShowDir := filepath.Join(stdCatDir, "OldShow (2024)")
	oldSeasonDir := filepath.Join(oldShowDir, "Season 01")
	oldLocalVideo := filepath.Join(oldSeasonDir, "OldShow - S01E01.mkv")
	mustWriteFile(t, oldLocalVideo, "old-local-video")
	mustWriteFile(t, filepath.Join(oldSeasonDir, "season.nfo"), "<season/>")
	mustWriteFile(t, filepath.Join(oldShowDir, "tvshow.nfo"), "<tvshow/>")

	// 2. 本地自定义二级分类：电视剧/自定义番剧/OldAnime (2024)/Season 01/OldAnime.S01E01.mkv
	customCatDir := filepath.Join(localRoot, "电视剧", "自定义番剧")
	oldAnimeDir := filepath.Join(customCatDir, "OldAnime (2024)")
	oldAnimeSeasonDir := filepath.Join(oldAnimeDir, "Season 01")
	oldAnimeVideo := filepath.Join(oldAnimeSeasonDir, "OldAnime - S01E01.mkv")
	mustWriteFile(t, oldAnimeVideo, "old-anime")
	mustWriteFile(t, filepath.Join(oldAnimeDir, "tvshow.nfo"), "<tvshow/>")

	// 3. STRM 标准二级分类：电影/华语电影/OldMovie (2024)/OldMovie.strm
	strmCatDir := filepath.Join(strmRoot, "电影", "华语电影")
	oldStrmMovieDir := filepath.Join(strmCatDir, "OldMovie (2024)")
	oldStrm := filepath.Join(oldStrmMovieDir, "OldMovie.strm")
	mustWriteFile(t, oldStrm, "http://example.com/redirect/old")
	mustWriteFile(t, filepath.Join(oldStrmMovieDir, "movie.nfo"), "<movie/>")

	// 4. 无二级分类的直接剧集目录：电视剧/DirectShow (2024)/Season 01/DirectShow.S01E01.mkv（剧集目录应被回收，止步「电视剧」）
	directShowDir := filepath.Join(localRoot, "电视剧", "DirectShow (2024)")
	directSeasonDir := filepath.Join(directShowDir, "Season 01")
	directVideo := filepath.Join(directSeasonDir, "DirectShow - S01E01.mkv")
	mustWriteFile(t, directVideo, "direct-old")

	newSrc := filepath.Join(rawDir, "NewShow.S01E01.mkv")
	mustWriteFile(t, newSrc, "new-video")

	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{LocalRoot: localRoot, StrmRoot: strmRoot},
		LocalExec: &reorgLocalExec{},
	})
	defer tc.Close()

	rel, err := domain.NewMediaRelPath("电视剧/欧美剧/NewShow (2025)/Season 01/NewShow - S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}
	out, err := tc.Execute(ctx, TransferTask{
		Mode:          TransferModeLocalCopy,
		SrcStorage:    "local",
		SrcPath:       newSrc,
		DestStorage:   "local",
		MediaRelPath:  rel,
		Media:         &domain.MediaInfo{Type: domain.MediaTypeTV, Category: "自定义番剧"},
		ReplaceReason: "upgrade",
		ReplaceOldTargets: []ReplacedTargetSnapshot{
			{Dest: oldLocalVideo, DestStorage: "local"},
			{Dest: oldAnimeVideo, DestStorage: "local"},
			{Dest: directVideo, DestStorage: "local"},
			{StrmPath: oldStrm, DestStorage: "u115"},
		},
	})
	if err != nil || !out.Status {
		t.Fatalf("洗版替旧执行失败: err=%v out=%+v", err, out)
	}

	// 空影片/季目录均应被回收
	for _, gone := range []string{oldLocalVideo, oldSeasonDir, oldShowDir, oldAnimeVideo, oldAnimeSeasonDir, oldAnimeDir, directVideo, directSeasonDir, directShowDir, oldStrm, oldStrmMovieDir} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("期望旧文件/空影片目录被清理(%s): err=%v", gone, err)
		}
	}

	// 一级类型目录与标准/自定义二级分类边界目录绝不可被误删
	for _, keep := range []string{
		localRoot,
		filepath.Join(localRoot, "电视剧"),
		stdCatDir,
		customCatDir,
		strmRoot,
		filepath.Join(strmRoot, "电影"),
		strmCatDir,
	} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("A-06 回归：受保护类型/二级分类边界目录绝不可被误删(%s): %v", keep, err)
		}
	}
}

// TestA06_CustomDestRootOldBDMVAndSingleFileBoundarySafety 验证 A-06：
// 1. 自定义 DestRoot（与 proj.LocalRoot 不同）下旧 BDMV 原盘目录应被允许正常清理，且止步于分类/DestRoot；
// 2. 自定义 DestRoot 下旧单文件删除后绝不越界向上删除 DestRoot 本身或外部父目录；
// 3. 位于允许根（LocalRoot / DestRoot）之外的旧单文件/目录必须被拒绝清理。
func TestA06_CustomDestRootOldBDMVAndSingleFileBoundarySafety(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	defaultRoot := filepath.Join(tmp, "default-lib")
	customParent := filepath.Join(tmp, "custom-mount")
	customRoot := filepath.Join(customParent, "custom-lib")
	outsideDir := filepath.Join(tmp, "outside-secret")
	rawDir := filepath.Join(tmp, "downloads")

	if err := os.MkdirAll(defaultRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// Case 1: 自定义 DestRoot 下的旧 BDMV 原盘目录
	oldBDMVDir := filepath.Join(customRoot, "电影", "4K原盘", "OldDisc (2024)")
	mustWriteFile(t, filepath.Join(oldBDMVDir, "BDMV", "STREAM", "00001.m2ts"), "stream-data")
	mustWriteFile(t, filepath.Join(oldBDMVDir, "BDMV", "index.bdmv"), "idx")

	// Case 2: 自定义 DestRoot 下的旧单文件（位于自定义根的直接影片目录内）
	oldSoloDir := filepath.Join(customRoot, "SoloMovie (2024)")
	oldSoloFile := filepath.Join(oldSoloDir, "SoloMovie.mkv")
	mustWriteFile(t, oldSoloFile, "old-solo")

	// Case 3: 合法根之外的外部文件，绝不可被删除
	outsideFile := filepath.Join(outsideDir, "important.mkv")
	mustWriteFile(t, outsideFile, "do-not-delete")

	newSrc := filepath.Join(rawDir, "NewDisc.mkv")
	mustWriteFile(t, newSrc, "new-video")

	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{LocalRoot: defaultRoot},
		LocalExec: &reorgLocalExec{},
	})
	defer tc.Close()

	// 先单独验证 safeRemoveReplacedLocalTarget 拒绝根外文件
	if err := safeRemoveReplacedLocalTarget(outsideFile, []string{defaultRoot, customRoot}, nil); err == nil {
		t.Fatalf("A-06 回归：位于允许根之外的旧单文件必须拒绝删除")
	}
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("根外文件不应被删除: %v", err)
	}

	// 验证自定义 DestRoot 下旧 BDMV 与旧单文件安全清理且绝不越界删除 customRoot 与 customParent
	rel, err := domain.NewMediaRelPath("电影/4K原盘/NewMovie (2025)/NewMovie.mkv")
	if err != nil {
		t.Fatal(err)
	}
	// 将新文件放在 defaultRoot，而 task.DestRoot 指向 customRoot 之外或自定义目标本身：
	// 这里直接通过 cleanupReplacedOldTargets（在 proj.LocalRoot=defaultRoot、task.DestRoot=customRoot 场景下）验证双根边界。
	task := TransferTask{
		Mode:          TransferModeLocalCopy,
		SrcStorage:    "local",
		SrcPath:       newSrc,
		DestStorage:   "local",
		DestRoot:      customRoot,
		MediaRelPath:  rel,
		ReplaceReason: "upgrade",
		ReplaceOldTargets: []ReplacedTargetSnapshot{
			{Dest: oldBDMVDir, DestStorage: "local", IsDir: true},
			{Dest: oldSoloFile, DestStorage: "local"},
			{Dest: outsideFile, DestStorage: "local"},
		},
	}
	tc.cleanupReplacedOldTargets(
		ctx,
		task,
		domain.PathProjector{LocalRoot: defaultRoot},
		"",
		filepath.Join(customRoot, "电影", "4K原盘", "NewMovie (2025)", "NewMovie.mkv"),
		"",
		"",
		"",
	)

	// 自定义 DestRoot 下的旧 BDMV 与旧单文件及其空影片目录应被清理
	if _, err := os.Stat(oldBDMVDir); !os.IsNotExist(err) {
		t.Fatalf("A-06 回归：自定义 DestRoot 下的旧 BDMV 原盘应被允许清理，实际仍存在: err=%v", err)
	}
	if _, err := os.Stat(oldSoloFile); !os.IsNotExist(err) {
		t.Fatalf("自定义 DestRoot 下的旧单文件应被清理: err=%v", err)
	}
	if _, err := os.Stat(oldSoloDir); !os.IsNotExist(err) {
		t.Fatalf("自定义 DestRoot 下的空影片目录应被回收: err=%v", err)
	}

	// 自定义 DestRoot、外部父目录、分类目录与根外文件必须全部完好保留
	for _, keep := range []string{
		customParent,
		customRoot,
		filepath.Join(customRoot, "电影"),
		filepath.Join(customRoot, "电影", "4K原盘"),
		outsideFile,
	} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("A-06 回归：受保护目录/自定义 DestRoot/根外文件绝不可被误删(%s): %v", keep, err)
		}
	}
}
