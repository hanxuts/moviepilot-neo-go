package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

func TestIssue147_LibraryTypeFolderFalseAndTrueAcrossAutoTransferChains(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "test.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "通用总库",
			"storage":                 "local",
			"download_path":           "/downloads",
			"priority":                0,
			"monitor_type":            "downloader",
			"transfer_type":           "link",
			"library_storage":         "local",
			"library_path":            "/media",
			"library_type_folder":     true,
			"library_category_folder": false,
		},
		map[string]any{
			"name":                    "日番直出库",
			"storage":                 "local",
			"download_path":           "/downloads/anime",
			"priority":                1,
			"monitor_type":            "monitor",
			"media_type":              "电视剧",
			"media_category":          "日番",
			"transfer_type":           "link",
			"library_storage":         "local",
			"library_path":            "/media/Anime/日番",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
		map[string]any{
			"name":                    "115 通用库",
			"storage":                 "u115",
			"download_path":           "/云下载",
			"priority":                2,
			"monitor_type":            "downloader",
			"transfer_type":           "move",
			"library_storage":         "u115",
			"library_path":            "/media/Cloud",
			"library_type_folder":     true,
			"library_category_folder": false,
		},
		map[string]any{
			"name":                    "115 日番直出库",
			"storage":                 "u115",
			"download_path":           "/云下载",
			"priority":                3,
			"monitor_type":            "downloader",
			"media_type":              "电视剧",
			"media_category":          "日番",
			"transfer_type":           "move",
			"library_storage":         "u115",
			"library_path":            "/media/Anime/日番",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatalf("写入 Directories 失败: %v", err)
	}

	season1 := 1
	ep1 := 1
	tvParsed := &domain.ParsedMedia{
		Type:         domain.MediaTypeTV,
		Title:        "Sample Anime",
		Year:         "2025",
		BeginSeason:  &season1,
		BeginEpisode: &ep1,
	}
	tvMedia := &domain.MediaInfo{
		Type:     domain.MediaTypeTV,
		Title:    "示例日番",
		Year:     "2025",
		TMDBID:   123456,
		Category: "日番",
	}

	// 1. 下载器 / 目录监控规则解析：日番规则 library_type_folder=false 不应追加 电视剧/
	animePol := resolveDirectoryRuleForMediaSource(ctx, database, "/downloads/anime/Sample.Anime.S01E01.mkv", domain.MediaTypeTV, "日番", "/fallback")
	if animePol.DestRoot != "/media/Anime/日番" || !animePol.HasFolderFlags || animePol.UseTypeFolder || animePol.UseCatFolder {
		t.Fatalf("日番目录策略解析异常: %+v", animePol)
	}
	animeRel, err := buildStandardMediaRelPathWithFlags(ctx, database, nil, tvParsed, tvMedia, "/downloads/anime/Sample.Anime.S01E01.mkv", animePol.HasFolderFlags, animePol.UseTypeFolder, animePol.UseCatFolder)
	if err != nil {
		t.Fatalf("渲染日番路径失败: %v", err)
	}
	if strings.HasPrefix(animeRel.String(), "电视剧/") || strings.Contains(animeRel.String(), "/电视剧/") {
		t.Fatalf("library_type_folder=false 不得追加 电视剧/ 目录，实际 rel=%q", animeRel.String())
	}

	// 2. 通用总库 library_type_folder=true 保持原有行为追加 电视剧/
	generalPol := resolveDirectoryRuleForMediaSource(ctx, database, "/downloads/Sample.Drama.S01E01.mkv", domain.MediaTypeTV, "国产剧", "/fallback")
	if generalPol.DestRoot != "/media" || !generalPol.HasFolderFlags || !generalPol.UseTypeFolder {
		t.Fatalf("通用总库策略解析异常: %+v", generalPol)
	}
	generalRel, err := buildStandardMediaRelPathWithFlags(ctx, database, nil, tvParsed, tvMedia, "/downloads/Sample.Drama.S01E01.mkv", generalPol.HasFolderFlags, generalPol.UseTypeFolder, generalPol.UseCatFolder)
	if err != nil {
		t.Fatalf("渲染通用剧集路径失败: %v", err)
	}
	if !strings.HasPrefix(generalRel.String(), "电视剧/") {
		t.Fatalf("library_type_folder=true 应保持追加 电视剧/ 前缀，实际 rel=%q", generalRel.String())
	}

	// 3. 115 离线自动整理策略解析：命中日番专用规则（library_type_folder=false）时不追加 电视剧/
	offAnimePol, matched := resolveCloud115OfflineDirectoryPolicy(ctx, database, "/云下载/Sample.Anime.S01E01.mkv", domain.MediaTypeTV, "日番", []string{"/云下载"})
	if !matched {
		t.Fatal("115 离线日番应命中 u115 日番直出库规则")
	}
	if offAnimePol.DestRoot != "/media/Anime/日番" || !offAnimePol.HasFolderFlags || offAnimePol.UseTypeFolder || offAnimePol.UseCatFolder {
		t.Fatalf("115 离线日番策略应保留 library_type_folder=false，实际=%+v", offAnimePol)
	}
	offAnimeRel, err := buildStandardMediaRelPathWithFlags(ctx, database, nil, tvParsed, tvMedia, "/云下载/Sample.Anime.S01E01.mkv", offAnimePol.HasFolderFlags, offAnimePol.UseTypeFolder, offAnimePol.UseCatFolder)
	if err != nil {
		t.Fatalf("渲染 115 离线日番路径失败: %v", err)
	}
	if strings.HasPrefix(offAnimeRel.String(), "电视剧/") || strings.Contains(offAnimeRel.String(), "/电视剧/") {
		t.Fatalf("115 离线 library_type_folder=false 不得追加 电视剧/，实际 rel=%q", offAnimeRel.String())
	}

	// 4. 115 离线自动整理命中 library_type_folder=true 的通用库时保持追加 电视剧/
	offGeneralPol, matched := resolveCloud115OfflineDirectoryPolicy(ctx, database, "/云下载/Sample.Drama.S01E01.mkv", domain.MediaTypeTV, "欧美剧", []string{"/云下载"})
	if !matched {
		t.Fatal("115 离线欧美剧应命中 u115 通用库规则")
	}
	if offGeneralPol.DestRoot != "/media/Cloud" || !offGeneralPol.HasFolderFlags || !offGeneralPol.UseTypeFolder {
		t.Fatalf("115 离线通用库策略应保留 library_type_folder=true，实际=%+v", offGeneralPol)
	}
	offGeneralRel, err := buildStandardMediaRelPathWithFlags(ctx, database, nil, tvParsed, tvMedia, "/云下载/Sample.Drama.S01E01.mkv", offGeneralPol.HasFolderFlags, offGeneralPol.UseTypeFolder, offGeneralPol.UseCatFolder)
	if err != nil {
		t.Fatalf("渲染 115 离线通用库路径失败: %v", err)
	}
	if !strings.HasPrefix(offGeneralRel.String(), "电视剧/") {
		t.Fatalf("115 离线 library_type_folder=true 应保持追加 电视剧/，实际 rel=%q", offGeneralRel.String())
	}
}

func TestIssue147_Cloud115OfflineSyncEndToEndRespectsLibraryTypeFolderFalse(t *testing.T) {
	ctx := context.Background()
	fake := newFakeOfflineCloudServer()
	database, _, deps, _ := setupOfflineWiringFixture(t, fake)

	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "通用本地库（开启类型目录）",
			"storage":                 "local",
			"download_path":           "/downloads",
			"priority":                0,
			"monitor_type":            "downloader",
			"library_storage":         "local",
			"library_path":            "/media",
			"library_type_folder":     true,
			"library_category_folder": true,
		},
		map[string]any{
			"name":                    "115 剧集专用目录（关闭类型目录）",
			"storage":                 "u115",
			"download_path":           "/云下载",
			"priority":                1,
			"monitor_type":            "downloader",
			"media_type":              "电视剧",
			"library_storage":         "u115",
			"library_path":            "/media/Anime/日番",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatalf("写入 Directories 失败: %v", err)
	}

	h := "dddd000000000000000000000000000000000147"
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
		StorageSlug:   "u115",
		InfoHash:      h,
		Name:          "Starlight.Anime.S01E01.1080p.mkv",
		Status:        "0",
		Percent:       0,
		TransferState: "pending",
	})
	fake.tasks = []map[string]any{
		{"info_hash": h, "name": "Starlight.Anime.S01E01.1080p.mkv", "status": 2, "percentDone": 100, "file_id": "fid-anime-1", "wp_path_id": "wp-dl"},
	}
	fake.infoByID["fid-anime-1"] = map[string]any{
		"file_id":       "fid-anime-1",
		"file_name":     "Starlight.Anime.S01E01.1080p.mkv",
		"file_category": "1",
		"pick_code":     "pc-anime-1",
		"size_byte":     104857600,
		"sha1":          "SHA1ANIME147",
		"paths":         []map[string]any{{"file_id": "0", "file_name": "根目录"}, {"file_id": "wp-dl", "file_name": "云下载"}},
	}

	if err := runCloud115OfflineSyncJob(ctx, deps, nil); err != nil {
		t.Fatalf("115 离线整理执行失败: %v", err)
	}
	row, err := database.GetOfflineTaskTrack(ctx, "u115", h)
	if err != nil || row == nil || row.TransferState != "transferred" {
		t.Fatalf("离线任务应成功整理完成: row=%+v err=%v", row, err)
	}

	// 检查云端目标目录树：应在 /media/Anime/日番 下直接建立剧集与 Season 01 目录，绝不出现 /media/Anime/日番/电视剧
	foundTargetSeason := false
	for p := range fake.folderByPath {
		if strings.Contains(p, "/电视剧") {
			t.Fatalf("library_type_folder=false 时 115 离线自动整理不得创建 电视剧/ 子目录，实际创建了路径=%q (all=%v)", p, fake.folderByPath)
		}
		if strings.HasPrefix(p, "/media/Anime/日番/") && strings.HasSuffix(p, "/Season 01") {
			foundTargetSeason = true
		}
	}
	if !foundTargetSeason {
		t.Fatalf("预期在 /media/Anime/日番/<剧名>/Season 01 落盘，实际目录表=%v", fake.folderByPath)
	}
}

func TestIssue147_WorkflowTransferRespectsMatchedDirectoryLibraryTypeFolderFalse(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcRoot := filepath.Join(tmpDir, "downloads", "anime")
	libRoot := filepath.Join(tmpDir, "media", "Anime", "日番")
	generalDL := filepath.Join(tmpDir, "downloads")
	generalLib := filepath.Join(tmpDir, "media")
	if err := os.MkdirAll(srcRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(srcRoot, "Sample.Anime.S01E01.1080p.mkv")
	if err := os.WriteFile(srcFile, []byte("mock-video-content"), 0o644); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "wf.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	// 第 0 条开启 library_type_folder=true，第 1 条日番目录关闭 library_type_folder=false
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "通用库",
			"storage":                 "local",
			"download_path":           generalDL,
			"priority":                0,
			"monitor_type":            "downloader",
			"transfer_type":           "copy",
			"library_storage":         "local",
			"library_path":            generalLib,
			"library_type_folder":     true,
			"library_category_folder": true,
		},
		map[string]any{
			"name":                    "日番库",
			"storage":                 "local",
			"download_path":           srcRoot,
			"priority":                1,
			"monitor_type":            "downloader",
			"media_type":              "电视剧",
			"media_category":          "日番",
			"transfer_type":           "copy",
			"library_storage":         "local",
			"library_path":            libRoot,
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatalf("写入 Directories 失败: %v", err)
	}

	localExec := &wfDirTestLocalExec{}
	tfChain := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:    domain.PathProjector{LocalRoot: generalLib},
		LocalExec:    localExec,
		HistoryStore: chain.NewDBTransferHistoryStore(database),
	})
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	mc := chain.NewMediaChain(rec, &wfDirTestMetaGW{
		media: &domain.MediaInfo{
			Type:     domain.MediaTypeTV,
			Title:    "示例日番",
			Year:     "2025",
			TMDBID:   123456,
			Category: "日番",
		},
	})
	gw := &workflowTransferGateway{
		database:         database,
		defaultMediaRoot: generalLib,
		transferChain:    tfChain,
		mediaChain:       mc,
		recognizer:       rec,
	}

	if err := gw.transferSingleFile(ctx, workflow.FileItem{
		Storage: "local",
		Path:    srcFile,
		Type:    "file",
		Size:    18,
	}); err != nil {
		t.Fatalf("工作流整理失败: %v", err)
	}

	if len(localExec.moves) != 1 {
		t.Fatalf("预期工作流整理产出 1 个目标文件，实际=%+v", localExec.moves)
	}
	destPath := localExec.moves[0][1]
	relCreated, err := filepath.Rel(libRoot, destPath)
	if err != nil {
		t.Fatalf("计算相对路径失败: %v", err)
	}
	relSlash := filepath.ToSlash(relCreated)
	if strings.HasPrefix(relSlash, "..") {
		t.Fatalf("文件未落入日番专库目录 %s，实际=%s", libRoot, destPath)
	}
	if strings.HasPrefix(relSlash, "电视剧/") || strings.Contains(relSlash, "/电视剧/") {
		t.Fatalf("工作流整理命中 library_type_folder=false 目录时不得追加 电视剧/，实际=%q", relSlash)
	}
}
