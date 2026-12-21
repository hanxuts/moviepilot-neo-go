package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

func TestIssue97_DirectoryRuleRoutingNoCrossLibrary(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	base := t.TempDir()
	moviesDL := filepath.Join(base, "downloads", "movies")
	moviesLib := filepath.Join(base, "library", "movies")
	animeDL := filepath.Join(base, "downloads", "anime")
	animeLib := filepath.Join(base, "library", "anime")
	manualDL := filepath.Join(base, "downloads", "manual_tv")
	manualLib := filepath.Join(base, "library", "manual_tv")
	disabledDL := filepath.Join(base, "downloads", "disabled_tv")
	disabledLib := filepath.Join(base, "library", "disabled_tv")
	offEnabledDL := filepath.Join(base, "downloads", "off_enabled")
	offEnabledLib := filepath.Join(base, "library", "off_enabled")
	fallbackLib := filepath.Join(base, "library", "fallback")

	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "movies",
			"priority":        0,
			"download_path":   moviesDL,
			"library_storage": "local",
			"library_path":    moviesLib,
			"monitor_type":    "downloader",
			"transfer_type":   "link",
			"media_type":      "电影",
		},
		map[string]any{
			"name":            "anime",
			"priority":        1,
			"download_path":   animeDL,
			"library_storage": "local",
			"library_path":    animeLib,
			"monitor_type":    "monitor",
			"transfer_type":   "copy",
			"media_type":      "电视剧",
		},
		map[string]any{
			"name":            "manual_tv",
			"priority":        2,
			"download_path":   manualDL,
			"library_storage": "local",
			"library_path":    manualLib,
			"monitor_type":    "manual",
			"transfer_type":   "move",
			"media_type":      "电视剧",
		},
		map[string]any{
			"name":            "disabled_tv",
			"priority":        3,
			"download_path":   disabledDL,
			"library_storage": "local",
			"library_path":    disabledLib,
			"monitor_type":    "disabled",
			"transfer_type":   "copy",
		},
		map[string]any{
			"name":            "off_enabled",
			"priority":        4,
			"enabled":         false,
			"download_path":   offEnabledDL,
			"library_storage": "local",
			"library_path":    offEnabledLib,
			"monitor_type":    "monitor",
			"transfer_type":   "copy",
		},
	}); err != nil {
		t.Fatal(err)
	}

	// monitor 规则必须命中自己的 library_path 与 transfer_type，绝不串库到 Rule 0
	polAnime := resolveDirectoryRuleForMediaSource(ctx, app.DB, filepath.Join(animeDL, "Sample.Show.S01E01.mkv"), domain.MediaTypeTV, "", fallbackLib)
	if polAnime.DestRoot != animeLib || polAnime.Mode != chain.TransferModeLocalCopy {
		t.Fatalf("monitor 规则路径解析错误（疑似串库）: got DestRoot=%q Mode=%q, want DestRoot=%q Mode=%q", polAnime.DestRoot, polAnime.Mode, animeLib, chain.TransferModeLocalCopy)
	}

	// manual 规则同样参与目标策略解析，不串库
	polManual := resolveDirectoryRuleForMediaSource(ctx, app.DB, filepath.Join(manualDL, "Sample.Drama.S01E01.mkv"), domain.MediaTypeTV, "", fallbackLib)
	if polManual.DestRoot != manualLib || polManual.Mode != chain.TransferModeLocalMove {
		t.Fatalf("manual 规则路径解析错误: got DestRoot=%q Mode=%q, want DestRoot=%q Mode=%q", polManual.DestRoot, polManual.Mode, manualLib, chain.TransferModeLocalMove)
	}

	// disabled / enabled=false 规则必须被排除
	polDisabled := resolveDirectoryRuleForMediaSource(ctx, app.DB, filepath.Join(disabledDL, "Other.S01E01.mkv"), domain.MediaTypeUnknown, "", fallbackLib)
	if polDisabled.DestRoot == disabledLib {
		t.Fatalf("disabled 规则不应被命中: got DestRoot=%q", polDisabled.DestRoot)
	}
	polOffEnabled := resolveDirectoryRuleForMediaSource(ctx, app.DB, filepath.Join(offEnabledDL, "Other2.S01E01.mkv"), domain.MediaTypeUnknown, "", fallbackLib)
	if polOffEnabled.DestRoot == offEnabledLib {
		t.Fatalf("enabled=false 规则不应被命中: got DestRoot=%q", polOffEnabled.DestRoot)
	}
}

func TestIssue97_DirectoryMonitorStableWindowIdempotencyAndBoundaries(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	base := t.TempDir()
	moviesDL := filepath.Join(base, "downloads", "movies")
	moviesLib := filepath.Join(base, "library", "movies")
	animeDL := filepath.Join(base, "downloads", "anime")
	animeLib := filepath.Join(animeDL, "library_nested") // 故意放在 download_path 子目录，验证防自循环
	manualDL := filepath.Join(base, "downloads", "manual")
	manualLib := filepath.Join(base, "library", "manual")
	noneDL := filepath.Join(base, "downloads", "none")
	noneLib := filepath.Join(base, "library", "none")

	for _, dir := range []string{moviesDL, moviesLib, animeDL, animeLib, manualDL, manualLib, noneDL, noneLib} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "movies",
			"priority":                0,
			"download_path":           moviesDL,
			"library_storage":         "local",
			"library_path":            moviesLib,
			"monitor_type":            "downloader",
			"transfer_type":           "copy",
			"media_type":              "电影",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
		map[string]any{
			"name":                    "anime",
			"priority":                1,
			"download_path":           animeDL,
			"library_storage":         "local",
			"library_path":            animeLib,
			"monitor_type":            "monitor",
			"transfer_type":           "copy",
			"media_type":              "电视剧",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
		map[string]any{
			"name":            "manual",
			"priority":        2,
			"download_path":   manualDL,
			"library_storage": "local",
			"library_path":    manualLib,
			"monitor_type":    "manual",
			"transfer_type":   "copy",
		},
		map[string]any{
			"name":            "none",
			"priority":        3,
			"download_path":   noneDL,
			"library_storage": "local",
			"library_path":    noneLib,
			"monitor_type":    "",
			"transfer_type":   "copy",
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 准备目标测试文件：
	// 1) animeDL 下有效视频文件
	animeSrc := filepath.Join(animeDL, "Starlight.Quest.S01E01.1080p.mkv")
	if err := os.WriteFile(animeSrc, []byte("mock-anime-ep1"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 2) 未完成临时文件与 0 字节文件（必须跳过）
	for _, tmpName := range []string{"Partial.S01E02.mkv.!qB", "Downloading.S01E03.mkv.part", "Temp.S01E04.mkv.tmp", "Empty.S01E05.mkv"} {
		payload := []byte("partial")
		if strings.HasPrefix(tmpName, "Empty") {
			payload = nil
		}
		if err := os.WriteFile(filepath.Join(animeDL, tmpName), payload, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// 3) 嵌套 library_path 内的已入库文件（防自循环，必须跳过）
	nestedLibFile := filepath.Join(animeLib, "Already.In.Library.S01E99.mkv")
	if err := os.WriteFile(nestedLibFile, []byte("already-in-library"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 4) 非 monitor 目录下文件（downloader / manual / ""），目录监控不得扫描
	for _, p := range []string{
		filepath.Join(moviesDL, "Should.Not.Scan.Movie.2024.mkv"),
		filepath.Join(manualDL, "Should.Not.Scan.Manual.S01E01.mkv"),
		filepath.Join(noneDL, "Should.Not.Scan.None.S01E01.mkv"),
	} {
		if err := os.WriteFile(p, []byte("skip-me"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	offlineMC := chain.NewMediaChain(
		app.APIServer.Deps().Recognizer,
		&offlineMetadataGateway{
			byTitle: map[string]*domain.MediaInfo{
				"starlight quest": {
					Type:   domain.MediaTypeTV,
					Title:  "Starlight Quest",
					Year:   "2025",
					TMDBID: 990001,
				},
			},
		},
	)
	tfDeps := transferJobDeps{
		DB:               app.DB,
		Config:           app.Config,
		Downloader:       app.Downloader,
		MediaChain:       offlineMC,
		Recognizer:       app.APIServer.Deps().Recognizer,
		CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
		TransferChain:    app.TransferChain,
		DefaultMediaRoot: filepath.Join(app.Bootstrap.ConfigDir, "media"),
	}

	fileTime := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(animeSrc, fileTime, fileTime); err != nil {
		t.Fatal(err)
	}

	// Step 1: 写入未满 30s 稳定窗口（now = fileTime + 10s）-> 跳过，0 次整理
	var run1Outcome scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:        func() time.Time { return fileTime.Add(10 * time.Second) },
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { run1Outcome = o },
	}); err != nil {
		t.Fatalf("第 1 轮目录监控执行失败: %v", err)
	}
	if run1Outcome.Changed {
		t.Fatalf("未满稳定窗口不应触发整理: %+v", run1Outcome)
	}
	rows1, total1, err := app.DB.ListTransferHistory(ctx, "", nil, 1, 20)
	if err != nil || total1 != 0 || len(rows1) != 0 {
		t.Fatalf("未满稳定窗口不应写入 transferhistory: total=%d err=%v", total1, err)
	}

	// Step 2: 推进时钟超过稳定窗口（now = fileTime + 35s）-> 成功整理到 animeLib，且不串库、不扫嵌套库/临时文件/非monitor目录
	var run2Outcome scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:        func() time.Time { return fileTime.Add(35 * time.Second) },
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { run2Outcome = o },
	}); err != nil {
		t.Fatalf("第 2 轮目录监控执行失败: %v", err)
	}
	if !run2Outcome.Changed {
		t.Fatalf("满足稳定窗口后应触发整理: %+v", run2Outcome)
	}
	rows2, total2, err := app.DB.ListTransferHistory(ctx, "", nil, 1, 20)
	if err != nil || total2 != 1 {
		t.Fatalf("应恰好整理 1 个文件写入 transferhistory，实际 total=%d err=%v", total2, err)
	}
	if !rows2[0].Status || !strings.HasPrefix(rows2[0].Dest, animeLib) {
		t.Fatalf("整理目标应落入 animeLib (%q)，实际 Dest=%q Status=%v", animeLib, rows2[0].Dest, rows2[0].Status)
	}
	if _, err := os.Stat(animeSrc); err != nil {
		t.Fatalf("copy 模式源文件应保留: %v", err)
	}

	// Step 3: 幂等去重与持久状态验证（源文件仍在，第 3 轮不得重复整理）
	stateStep3, errStep3 := loadDirectoryMonitorState(ctx, app.DB)
	if errStep3 != nil || len(stateStep3) != 1 {
		t.Fatalf("应持久化 1 条已处理指纹，实际=%d err=%v", len(stateStep3), errStep3)
	}
	var run3Outcome scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:        func() time.Time { return fileTime.Add(90 * time.Second) },
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { run3Outcome = o },
	}); err != nil {
		t.Fatalf("第 3 轮目录监控执行失败: %v", err)
	}
	if run3Outcome.Changed {
		t.Fatalf("幂等去重失败，copy 模式源文件未变化不应重复整理: %+v", run3Outcome)
	}
	_, total3, _ := app.DB.ListTransferHistory(ctx, "", nil, 1, 20)
	if total3 != 1 {
		t.Fatalf("第 3 轮后 transferhistory 仍应为 1 条，实际=%d", total3)
	}

	// Step 4: 修改源文件大小与 mtime（并满足新稳定窗口）-> 允许重新整理并更新指纹
	if err := os.WriteFile(animeSrc, []byte("mock-anime-ep1-v2-upgraded"), 0o644); err != nil {
		t.Fatal(err)
	}
	updatedTime := fileTime.Add(2 * time.Minute)
	if err := os.Chtimes(animeSrc, updatedTime, updatedTime); err != nil {
		t.Fatal(err)
	}
	var run4Outcome scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:        func() time.Time { return updatedTime.Add(35 * time.Second) },
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { run4Outcome = o },
	}); err != nil {
		t.Fatalf("第 4 轮目录监控执行失败: %v", err)
	}
	if !run4Outcome.Changed {
		t.Fatalf("源文件大小与 mtime 更新后应重新触发整理: %+v", run4Outcome)
	}
}

func TestIssue97_SharedDownloadPathScanOnceAndRouteByMediaType(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	base := t.TempDir()
	sharedDL := filepath.Join(base, "downloads", "shared")
	sharedMoviesLib := filepath.Join(base, "library", "shared_movies")
	sharedTVLib := filepath.Join(base, "library", "shared_tv")
	for _, d := range []string{sharedDL, sharedMoviesLib, sharedTVLib} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "shared_movies",
			"priority":                0,
			"download_path":           sharedDL,
			"library_storage":         "local",
			"library_path":            sharedMoviesLib,
			"monitor_type":            "monitor",
			"transfer_type":           "copy",
			"media_type":              "电影",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
		map[string]any{
			"name":                    "shared_tv",
			"priority":                1,
			"download_path":           sharedDL,
			"library_storage":         "local",
			"library_path":            sharedTVLib,
			"monitor_type":            "all",
			"transfer_type":           "copy",
			"media_type":              "电视剧",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	plan := collectDirectoryMonitorScanPlan(ctx, app.DB, "")
	if len(plan.ScanRoots) != 1 || plan.ScanRoots[0] != sharedDL {
		t.Fatalf("共享 download_path 应去重为 1 个扫描根目录，实际=%v", plan.ScanRoots)
	}

	movieSrc := filepath.Join(sharedDL, "Ocean.Voyage.2024.1080p.mkv")
	tvSrc := filepath.Join(sharedDL, "Cloud.City.S01E02.1080p.mkv")
	for _, p := range []string{movieSrc, tvSrc} {
		if err := os.WriteFile(p, []byte("mock-media-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	offlineMC := chain.NewMediaChain(
		app.APIServer.Deps().Recognizer,
		&offlineMetadataGateway{
			byTitle: map[string]*domain.MediaInfo{
				"ocean voyage": {
					Type:   domain.MediaTypeMovie,
					Title:  "Ocean Voyage",
					Year:   "2024",
					TMDBID: 990101,
				},
				"cloud city": {
					Type:   domain.MediaTypeTV,
					Title:  "Cloud City",
					Year:   "2025",
					TMDBID: 990102,
				},
			},
		},
	)
	tfDeps := transferJobDeps{
		DB:               app.DB,
		Config:           app.Config,
		MediaChain:       offlineMC,
		Recognizer:       app.APIServer.Deps().Recognizer,
		CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
		TransferChain:    app.TransferChain,
		DefaultMediaRoot: filepath.Join(app.Bootstrap.ConfigDir, "media"),
	}

	var outcome scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:        func() time.Time { return time.Now().Add(2 * time.Minute) },
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { outcome = o },
	}); err != nil {
		t.Fatalf("共享目录扫描失败: %v", err)
	}
	if !outcome.Changed {
		t.Fatalf("共享目录应触发整理: %+v", outcome)
	}

	rows, total, err := app.DB.ListTransferHistory(ctx, "", nil, 1, 20)
	if err != nil || total != 2 {
		t.Fatalf("共享目录应整理 2 个文件，实际 total=%d err=%v", total, err)
	}
	var gotMovieDest, gotTVDest bool
	for _, r := range rows {
		if strings.HasPrefix(r.Dest, sharedMoviesLib) {
			gotMovieDest = true
		}
		if strings.HasPrefix(r.Dest, sharedTVLib) {
			gotTVDest = true
		}
	}
	if !gotMovieDest || !gotTVDest {
		t.Fatalf("共享目录未按媒体类型正确分流: movie=%v tv=%v", gotMovieDest, gotTVDest)
	}
}

func TestIssue97_NestedMonitorDirectoriesDeduplicateAndPreferSpecificRoot(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	base := t.TempDir()
	parentDL := filepath.Join(base, "downloads")
	parentLib := filepath.Join(base, "library", "general")
	childDL := filepath.Join(parentDL, "anime")
	childLib := filepath.Join(base, "library", "anime")
	for _, d := range []string{parentDL, parentLib, childDL, childLib} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "parent_general",
			"priority":                0,
			"download_path":           parentDL,
			"library_storage":         "local",
			"library_path":            parentLib,
			"monitor_type":            "monitor",
			"transfer_type":           "copy",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
		map[string]any{
			"name":                    "child_anime",
			"priority":                1,
			"download_path":           childDL,
			"library_storage":         "local",
			"library_path":            childLib,
			"monitor_type":            "monitor",
			"transfer_type":           "copy",
			"media_type":              "电视剧",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	srcFile := filepath.Join(childDL, "Dawn.Patrol.S01E01.1080p.mkv")
	if err := os.WriteFile(srcFile, []byte("nested-monitor-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	offlineMC := chain.NewMediaChain(
		app.APIServer.Deps().Recognizer,
		&offlineMetadataGateway{
			byTitle: map[string]*domain.MediaInfo{
				"dawn patrol": {
					Type:   domain.MediaTypeTV,
					Title:  "Dawn Patrol",
					Year:   "2025",
					TMDBID: 990201,
				},
			},
		},
	)
	tfDeps := transferJobDeps{
		DB:               app.DB,
		Config:           app.Config,
		MediaChain:       offlineMC,
		Recognizer:       app.APIServer.Deps().Recognizer,
		CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
		TransferChain:    app.TransferChain,
		DefaultMediaRoot: filepath.Join(app.Bootstrap.ConfigDir, "media"),
	}

	var outcome scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:        func() time.Time { return time.Now().Add(2 * time.Minute) },
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { outcome = o },
	}); err != nil {
		t.Fatalf("嵌套目录监控扫描失败: %v", err)
	}
	if !outcome.Changed {
		t.Fatalf("嵌套目录应整理 1 个文件: %+v", outcome)
	}
	if count, _ := outcome.Metrics["count"].(int); count != 1 {
		t.Fatalf("嵌套目录同轮应仅整理 1 次，实际 count=%v", outcome.Metrics["count"])
	}

	rows, total, err := app.DB.ListTransferHistory(ctx, "", nil, 1, 20)
	if err != nil || total != 1 {
		t.Fatalf("transferhistory 应仅有 1 条记录，实际 total=%d err=%v", total, err)
	}
	if !strings.HasPrefix(rows[0].Dest, childLib) {
		t.Fatalf("应命中更具体的子目录规则 %q，实际 Dest=%q", childLib, rows[0].Dest)
	}
}

func TestIssue97_LegacySucceededTransferHistoryBackfillAndOverwriteRetrigger(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	base := t.TempDir()
	animeDL := filepath.Join(base, "downloads", "anime")
	animeLib := filepath.Join(base, "library", "anime")
	for _, d := range []string{animeDL, animeLib} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := app.DB.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "anime",
			"priority":                0,
			"download_path":           animeDL,
			"library_storage":         "local",
			"library_path":            animeLib,
			"monitor_type":            "all",
			"transfer_type":           "copy",
			"media_type":              "电视剧",
			"library_type_folder":     false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	legacySrc := filepath.Join(animeDL, "Legacy.Horizon.S01E01.1080p.mkv")
	if err := os.WriteFile(legacySrc, []byte("legacy-v1-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(legacySrc, t0, t0); err != nil {
		t.Fatal(err)
	}

	// 预置一条历史成功记录（模拟升级前或由下载器整理写入的 transferhistory，此时 DirectoryMonitorProcessedState 为空）
	if _, err := chain.NewDBTransferHistoryStore(app.DB).InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:         legacySrc,
		SrcStorage:  "local",
		Dest:        filepath.Join(animeLib, "Legacy Horizon (2025)", "Season 01", "Legacy Horizon - S01E01.mkv"),
		DestStorage: "local",
		Mode:        "copy",
		Status:      true,
		Date:        "2026-12-18 10:00:00",
	}); err != nil {
		t.Fatal(err)
	}

	offlineMC := chain.NewMediaChain(
		app.APIServer.Deps().Recognizer,
		&offlineMetadataGateway{
			byTitle: map[string]*domain.MediaInfo{
				"legacy horizon": {
					Type:   domain.MediaTypeTV,
					Title:  "Legacy Horizon",
					Year:   "2025",
					TMDBID: 990301,
				},
			},
		},
	)
	tfDeps := transferJobDeps{
		DB:               app.DB,
		Config:           app.Config,
		MediaChain:       offlineMC,
		Recognizer:       app.APIServer.Deps().Recognizer,
		CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
		TransferChain:    app.TransferChain,
		DefaultMediaRoot: filepath.Join(app.Bootstrap.ConfigDir, "media"),
	}

	// 1. 首次扫描：命中 transferhistory 成功记录 -> 自动补录指纹并跳过（0 次重复整理）
	var out1 scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:        func() time.Time { return t0.Add(2 * time.Minute) },
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out1 = o },
	}); err != nil {
		t.Fatalf("存量兼容扫描失败: %v", err)
	}
	if out1.Changed {
		t.Fatalf("存量已有成功历史不应重复整理: %+v", out1)
	}
	stateAfterBackfill, errBackfill := loadDirectoryMonitorState(ctx, app.DB)
	if errBackfill != nil {
		t.Fatalf("加载目录监控状态失败: %v", errBackfill)
	}
	if _, ok := stateAfterBackfill[db.NormalizeTransferSrcKey(legacySrc)]; !ok {
		t.Fatalf("存量文件应已自动补录指纹至 DirectoryMonitorProcessedState")
	}

	// 2. 源文件覆盖更新（size 与 mtime 改变）并满足稳定窗口 -> 必须重新触发整理
	if err := os.WriteFile(legacySrc, []byte("legacy-v2-upgraded-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	t1 := t0.Add(5 * time.Minute)
	if err := os.Chtimes(legacySrc, t1, t1); err != nil {
		t.Fatal(err)
	}
	var out2 scheduler.JobOutcome
	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
		NowFn:        func() time.Time { return t1.Add(45 * time.Second) },
		StableWindow: 30 * time.Second,
		OnOutcome:    func(o scheduler.JobOutcome) { out2 = o },
	}); err != nil {
		t.Fatalf("覆盖更新后重整扫描失败: %v", err)
	}
	if !out2.Changed {
		t.Fatalf("源文件覆盖更新后应重新触发整理: %+v", out2)
	}
	if count, _ := out2.Metrics["count"].(int); count != 1 {
		t.Fatalf("覆盖更新后应重新入库 1 个文件，实际 count=%v", out2.Metrics["count"])
	}
	stateAfterUpdate, errUpdate := loadDirectoryMonitorState(ctx, app.DB)
	if errUpdate != nil {
		t.Fatalf("加载目录监控状态失败: %v", errUpdate)
	}
	fpAfterUpdate, ok := stateAfterUpdate[db.NormalizeTransferSrcKey(legacySrc)]
	if !ok || fpAfterUpdate.Size != int64(len("legacy-v2-upgraded-payload")) {
		t.Fatalf("覆盖更新后应刷新指纹 Size=%d，实际=%+v ok=%v", len("legacy-v2-upgraded-payload"), fpAfterUpdate, ok)
	}
}

func TestIssue97_ConcurrentStateMutationPreservesAllFingerprints(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	const workers = 12
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		idx := i
		go func() {
			defer wg.Done()
			key := fmt.Sprintf("/downloads/anime/concurrent_%02d.mkv", idx)
			if err := mutateDirectoryMonitorState(ctx, app.DB, func(state map[string]directoryMonitorFileFingerprint) bool {
				state[key] = directoryMonitorFileFingerprint{
					Path:          key,
					Size:          int64(1024 + idx),
					MtimeUnixNano: int64(1700000000000000000 + idx),
					ProcessedAt:   1700000000 + int64(idx),
				}
				return true
			}); err != nil {
				t.Errorf("并发状态更新失败: %v", err)
			}
		}()
	}
	wg.Wait()

	finalState, errFinal := loadDirectoryMonitorState(ctx, app.DB)
	if errFinal != nil {
		t.Fatalf("加载目录监控状态失败: %v", errFinal)
	}
	if len(finalState) != workers {
		t.Fatalf("并发状态更新不应互相覆盖，期望 %d 条指纹，实际 %d 条", workers, len(finalState))
	}
	for i := 0; i < workers; i++ {
		key := fmt.Sprintf("/downloads/anime/concurrent_%02d.mkv", i)
		fp, ok := finalState[key]
		if !ok || fp.Size != int64(1024+i) {
			t.Fatalf("缺失或损坏指纹 key=%s fp=%+v ok=%v", key, fp, ok)
		}
	}
}

func TestIssue97_SelfLoopOverlapDownloadAndLibraryPathsSkipped(t *testing.T) {
	ctx := context.Background()

	t.Run("same_download_and_library_path", func(t *testing.T) {
		app, _, _, cleanup := newTestAppAndAuth(t)
		defer cleanup()

		base := t.TempDir()
		sharedSameDir := filepath.Join(base, "library", "anime")
		if err := os.MkdirAll(sharedSameDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sharedSameDir, "Loop.Guard.S01E01.1080p.mkv"), []byte("loop-guard-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := app.DB.SetConfig(ctx, "Directories", []any{
			map[string]any{
				"name":                    "same_dir_loop",
				"priority":                0,
				"download_path":           sharedSameDir,
				"library_storage":         "local",
				"library_path":            sharedSameDir,
				"monitor_type":            "monitor",
				"transfer_type":           "copy",
				"media_type":              "电视剧",
				"library_type_folder":     false,
				"library_category_folder": false,
			},
		}); err != nil {
			t.Fatal(err)
		}

		offlineMC := chain.NewMediaChain(
			app.APIServer.Deps().Recognizer,
			&offlineMetadataGateway{
				byTitle: map[string]*domain.MediaInfo{
					"loop guard": {Type: domain.MediaTypeTV, Title: "Loop Guard", Year: "2025", TMDBID: 990401},
				},
			},
		)
		tfDeps := transferJobDeps{
			DB:               app.DB,
			Config:           app.Config,
			MediaChain:       offlineMC,
			Recognizer:       app.APIServer.Deps().Recognizer,
			CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
			TransferChain:    app.TransferChain,
			DefaultMediaRoot: filepath.Join(app.Bootstrap.ConfigDir, "media"),
		}

		var outcome scheduler.JobOutcome
		if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
			NowFn:        func() time.Time { return time.Now().Add(2 * time.Minute) },
			StableWindow: 30 * time.Second,
			OnOutcome:    func(o scheduler.JobOutcome) { outcome = o },
		}); err != nil {
			t.Fatalf("执行目录监控失败: %v", err)
		}
		if outcome.Changed {
			t.Fatalf("download_path == library_path 时必须跳过防自循环，实际 outcome=%+v", outcome)
		}
		if _, total, err := app.DB.ListTransferHistory(ctx, "", nil, 1, 20); err != nil || total != 0 {
			t.Fatalf("download_path == library_path 不应产生 transferhistory，实际 total=%d err=%v", total, err)
		}
	})

	t.Run("download_path_inside_other_library_subtree_including_symlink", func(t *testing.T) {
		app, _, _, cleanup := newTestAppAndAuth(t)
		defer cleanup()

		base := t.TempDir()
		otherMoviesDL := filepath.Join(base, "downloads", "movies")
		otherMoviesLib := filepath.Join(base, "library", "movies")
		nestedSubDL := filepath.Join(otherMoviesLib, "incoming_anime")
		nestedSubLib := filepath.Join(base, "library", "anime")
		symlinkAliasDL := filepath.Join(base, "downloads", "alias_inside_lib")

		for _, d := range []string{otherMoviesDL, otherMoviesLib, nestedSubDL, nestedSubLib} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(nestedSubDL, symlinkAliasDL); err != nil {
			t.Fatalf("创建测试 symlink 失败: %v", err)
		}
		if err := os.WriteFile(filepath.Join(nestedSubDL, "Subtree.Guard.S01E01.1080p.mkv"), []byte("subtree-guard-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}

		if err := app.DB.SetConfig(ctx, "Directories", []any{
			map[string]any{
				"name":            "movies",
				"priority":        0,
				"download_path":   otherMoviesDL,
				"library_storage": "local",
				"library_path":    otherMoviesLib,
				"monitor_type":    "downloader",
				"transfer_type":   "copy",
			},
			map[string]any{
				"name":            "nested_inside_movies_lib",
				"priority":        1,
				"download_path":   nestedSubDL,
				"library_storage": "local",
				"library_path":    nestedSubLib,
				"monitor_type":    "monitor",
				"transfer_type":   "copy",
			},
			map[string]any{
				"name":            "symlink_alias_inside_movies_lib",
				"priority":        2,
				"download_path":   symlinkAliasDL,
				"library_storage": "local",
				"library_path":    nestedSubLib,
				"monitor_type":    "monitor",
				"transfer_type":   "copy",
			},
		}); err != nil {
			t.Fatal(err)
		}

		offlineMC := chain.NewMediaChain(
			app.APIServer.Deps().Recognizer,
			&offlineMetadataGateway{
				byTitle: map[string]*domain.MediaInfo{
					"subtree guard": {Type: domain.MediaTypeTV, Title: "Subtree Guard", Year: "2025", TMDBID: 990402},
				},
			},
		)
		tfDeps := transferJobDeps{
			DB:               app.DB,
			Config:           app.Config,
			MediaChain:       offlineMC,
			Recognizer:       app.APIServer.Deps().Recognizer,
			CategoryMatcher:  app.APIServer.Deps().CategoryMatcher,
			TransferChain:    app.TransferChain,
			DefaultMediaRoot: filepath.Join(app.Bootstrap.ConfigDir, "media"),
		}

		var outcome scheduler.JobOutcome
		if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{
			NowFn:        func() time.Time { return time.Now().Add(2 * time.Minute) },
			StableWindow: 30 * time.Second,
			OnOutcome:    func(o scheduler.JobOutcome) { outcome = o },
		}); err != nil {
			t.Fatalf("执行目录监控失败: %v", err)
		}
		if outcome.Changed {
			t.Fatalf("位于其他规则 library_path 子树内的 download_path（含 symlink 别名）必须被跳过，实际 outcome=%+v", outcome)
		}
		if _, total, err := app.DB.ListTransferHistory(ctx, "", nil, 1, 20); err != nil || total != 0 {
			t.Fatalf("子树重叠规则不应产生 transferhistory，实际 total=%d err=%v", total, err)
		}
	})
}
