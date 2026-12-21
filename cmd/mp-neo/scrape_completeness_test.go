package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

type captureTransferScraper struct {
	mu       sync.Mutex
	tasks    []chain.TransferTask
	outcomes []*chain.TransferOutcome
}

func (c *captureTransferScraper) ScrapeAfterTransfer(_ context.Context, task chain.TransferTask, outcome *chain.TransferOutcome) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tasks = append(c.tasks, task)
	if outcome != nil {
		cp := *outcome
		c.outcomes = append(c.outcomes, &cp)
	}
	return nil
}

type copyLocalExecForScrapeTest struct{}

func (copyLocalExecForScrapeTest) TransferLocal(_ context.Context, srcPath, destPath string, _ chain.TransferMode) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	return os.WriteFile(destPath, data, 0o644)
}

func TestTransferScraperAdapterSkippedMissingOnlyAndStatWarn(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "test.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	// 全局配置为 overwrite，验证 outcome.Skipped=true 时会强制降级为 missingOnly（不覆盖既有 NFO/poster，但补齐缺失 clearlogo）
	if err := database.SetConfig(ctx, "ScrapingSwitchs", map[string]any{
		"movie_nfo":      "overwrite",
		"movie_poster":   "overwrite",
		"movie_backdrop": "overwrite",
		"movie_logo":     "overwrite",
		"movie_thumb":    "overwrite",
	}); err != nil {
		t.Fatal(err)
	}

	fakePNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x01, 0x02}
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(fakePNG)
	}))
	defer imgSrv.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	scraper := metadata.NewLocalScraper(metadata.LocalScraperDeps{
		HTTPClient: imgSrv.Client(),
		Logger:     logger,
	})
	adapter := &transferScraperAdapter{
		scraper:  scraper,
		database: database,
		logger:   logger,
	}

	movieDir := filepath.Join(tmpDir, "Library", "Existing Movie (2025)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	movieFile := filepath.Join(movieDir, "Existing Movie (2025).mkv")
	existingNFO := filepath.Join(movieDir, "Existing Movie (2025).nfo")
	existingPoster := filepath.Join(movieDir, "poster.jpg")
	if err := os.WriteFile(movieFile, []byte("mkv"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existingNFO, []byte("<movie><title>Keep Custom NFO</title></movie>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existingPoster, []byte("keep-custom-poster"), 0o644); err != nil {
		t.Fatal(err)
	}

	task := chain.TransferTask{
		Scraping: true,
		Media: &domain.MediaInfo{
			Title:        "Existing Movie",
			Year:         "2025",
			Type:         domain.MediaTypeMovie,
			Overview:     "简介",
			PosterPath:   imgSrv.URL + "/poster.png",
			BackdropPath: imgSrv.URL + "/fanart.png",
			Extra: map[string]any{
				"logo_path":       imgSrv.URL + "/clearlogo.png",
				"thumb_path":      imgSrv.URL + "/landscape.png",
				"detail_enriched": true,
			},
		},
	}

	// 1. Skipped=true：仅补齐缺失 clearlogo.png / fanart.jpg / landscape.jpg，绝不覆写既有 NFO 与 poster.jpg
	if err := adapter.ScrapeAfterTransfer(ctx, task, &chain.TransferOutcome{
		DestPath:    movieFile,
		DestStorage: "local",
		Skipped:     true,
		Status:      true,
	}); err != nil {
		t.Fatalf("ScrapeAfterTransfer(Skipped) failed: %v", err)
	}
	if got, _ := os.ReadFile(existingNFO); string(got) != "<movie><title>Keep Custom NFO</title></movie>" {
		t.Fatalf("Skipped 补刮不应覆写既有 NFO，got=%s", string(got))
	}
	if got, _ := os.ReadFile(existingPoster); string(got) != "keep-custom-poster" {
		t.Fatalf("Skipped 补刮不应覆写既有 poster.jpg，got=%s", string(got))
	}
	for _, mustCreated := range []string{"clearlogo.png", "fanart.jpg", "landscape.jpg"} {
		if _, err := os.Stat(filepath.Join(movieDir, mustCreated)); err != nil {
			t.Fatalf("Skipped 补刮应补齐缺失资产 %s: %v", mustCreated, err)
		}
	}

	// 2. 目标路径不存在导致 os.Stat 失败：必须记录 WARN 日志而非静默返回
	missingFile := filepath.Join(tmpDir, "Library", "Missing (2025)", "Missing.mkv")
	if err := adapter.ScrapeAfterTransfer(ctx, task, &chain.TransferOutcome{
		DestPath:    missingFile,
		DestStorage: "local",
		Status:      true,
	}); err != nil {
		t.Fatalf("目标不存在不应返回致命错误: %v", err)
	}
	if !strings.Contains(logBuf.String(), "目标路径不可访问") {
		t.Fatalf("os.Stat 失败必须输出 WARN 日志，实际日志=%q", logBuf.String())
	}
}

func TestOfflineWiringPassesScrapingPolicyToTransferTask(t *testing.T) {
	ctx := context.Background()
	fake := newFakeOfflineCloudServer()
	database, _, deps, _ := setupOfflineWiringFixture(t, fake)

	scraperSpy := &captureTransferScraper{}
	tfChain := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:    deps.Transfer.TransferChain.Projector(),
		CloudExec:    &cloudExecAdapter{client: deps.Cloud115},
		HistoryStore: chain.NewDBTransferHistoryStore(database),
		StrmStore:    database,
		Scraper:      scraperSpy,
	})
	t.Cleanup(tfChain.Close)
	deps.Transfer.TransferChain = tfChain
	deps.Transfer.MediaChain = chain.NewMediaChain(fakeOfflineMediaRecognizer{}, &spyRecognizeMetadataGW{
		resolveFn: func(_ *domain.ParsedMedia) *domain.MediaInfo {
			return &domain.MediaInfo{Title: "Offline Film", Year: "2025", Type: domain.MediaTypeMovie, TMDBID: 710001}
		},
	})

	_ = database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "u115-offline-movie",
			"storage":         "u115",
			"download_path":   "/CloudDL",
			"library_storage": "u115",
			"library_path":    "/CloudLib",
			"monitor_type":    "downloader",
			"scraping":        true,
		},
	})

	fake.folderByPath["/CloudDL"] = "cid-dl"
	fake.folderByPath["/CloudLib"] = "cid-lib"
	fake.infoByID["fid-off-1"] = map[string]any{
		"file_id":       "fid-off-1",
		"file_name":     "Offline.Film.2025.1080p.mkv",
		"file_category": "1",
		"size_byte":     1048576,
		"pick_code":     "pc-off-1",
		"sha1":          "SHA1OFFLINE1",
		"paths":         []map[string]any{{"file_id": "0", "file_name": "根目录"}, {"file_id": "cid-dl", "file_name": "CloudDL"}},
	}
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
		StorageSlug:   "u115",
		InfoHash:      "cccc000000000000000000000000000000000003",
		Name:          "Offline.Film.2025.1080p.mkv",
		FileID:        "fid-off-1",
		Status:        "2",
		Percent:       100,
		TransferState: "pending",
	})

	state := processCompletedOfflineTask(ctx, deps, cloud115.OfflineTaskRecord{
		StorageSlug: "u115",
		InfoHash:    "cccc000000000000000000000000000000000003",
		Name:        "Offline.Film.2025.1080p.mkv",
		FileID:      "fid-off-1",
		WPPathID:    "cid-dl",
		Status:      2,
		Percent:     100,
	})
	if state != "transferred" {
		t.Fatalf("离线任务整理应成功 transferred，实际=%q", state)
	}
	if len(scraperSpy.tasks) != 1 || !scraperSpy.tasks[0].Scraping {
		t.Fatalf("115 离线自动整理必须透传 Scraping=true 至 TransferTask，实际=%+v", scraperSpy.tasks)
	}
}

func TestWorkflowTransferAndScrapeGatewaysPassScrapingAndDestAndLogWarnings(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dlRoot := filepath.Join(tmpDir, "downloads")
	libRoot := filepath.Join(tmpDir, "library")
	if err := os.MkdirAll(dlRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(dlRoot, "Workflow.Demo.2025.1080p.mkv")
	if err := os.WriteFile(srcFile, []byte("wf-video"), 0o644); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "test.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	_ = database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "wf-local-rule",
			"storage":         "local",
			"download_path":   dlRoot,
			"library_storage": "local",
			"library_path":    libRoot,
			"transfer_type":   "copy",
			"scraping":        true,
		},
	})

	scraperSpy := &captureTransferScraper{}
	tfChain := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:    domain.PathProjector{LocalRoot: libRoot},
		LocalExec:    copyLocalExecForScrapeTest{},
		HistoryStore: chain.NewDBTransferHistoryStore(database),
		Scraper:      scraperSpy,
	})
	defer tfChain.Close()

	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	mc := chain.NewMediaChain(rec, &spyRecognizeMetadataGW{
		resolveFn: func(_ *domain.ParsedMedia) *domain.MediaInfo {
			return &domain.MediaInfo{Title: "Workflow Demo", Year: "2025", Type: domain.MediaTypeMovie, TMDBID: 720001}
		},
	})

	wfTransferGW := &workflowTransferGateway{
		database:         database,
		transferChain:    tfChain,
		mediaChain:       mc,
		recognizer:       rec,
		defaultMediaRoot: libRoot,
	}

	outs, err := wfTransferGW.TransferWithOutcomes(ctx, workflow.FileItem{
		Storage: "local",
		Type:    "file",
		Path:    srcFile,
		Name:    filepath.Base(srcFile),
		Size:    8,
	})
	if err != nil {
		t.Fatalf("TransferWithOutcomes failed: %v", err)
	}
	if len(outs) != 1 || !strings.HasPrefix(outs[0].Path, libRoot) || outs[0].Path == srcFile {
		t.Fatalf("TransferWithOutcomes 必须返回整理后的目标路径（位于 %s 下），实际=%+v", libRoot, outs)
	}
	if len(scraperSpy.tasks) != 1 || !scraperSpy.tasks[0].Scraping || scraperSpy.tasks[0].SourceRoot != dlRoot {
		t.Fatalf("workflowTransferGateway 必须透传 Scraping=true 与 SourceRoot=%q，实际=%+v", dlRoot, scraperSpy.tasks)
	}

	// 验证 workflowMediaGateway.ScrapeMetadata 透传 Logger 且记录 report.Warnings
	var warnBuf bytes.Buffer
	wfLogger := slog.New(slog.NewTextHandler(&warnBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	wfMediaGW := &workflowMediaGateway{
		database: database,
		localScraper: metadata.NewLocalScraper(metadata.LocalScraperDeps{
			Logger: wfLogger,
		}),
		logger: wfLogger,
	}
	// 传入无集号 TV 文件以触发单集刮削 warning
	tvDest := filepath.Join(libRoot, "NoEp.mkv")
	if err := os.WriteFile(tvDest, []byte("tv"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := wfMediaGW.ScrapeMetadata(ctx, workflow.FileItem{Storage: "local", Path: tvDest}, nil, &domain.MediaInfo{
		Title: "NoEp Show",
		Type:  domain.MediaTypeTV,
	}); err != nil {
		t.Fatalf("ScrapeMetadata failed: %v", err)
	}
	if !strings.Contains(warnBuf.String(), "工作流刮削存在") {
		t.Fatalf("workflowMediaGateway.ScrapeMetadata 必须记录 report.Warnings，实际日志=%q", warnBuf.String())
	}
}

func TestTransferWiringAndDirectoryMonitorPropagateHasSeasonAndEpisodeGroup(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dlRoot := filepath.Join(tmpDir, "dl")
	monRoot := filepath.Join(tmpDir, "mon")
	libRoot := filepath.Join(tmpDir, "lib")
	if err := os.MkdirAll(dlRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(monRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "test.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	_ = database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "dl-rule",
			"storage":         "local",
			"download_path":   dlRoot,
			"library_storage": "local",
			"library_path":    libRoot,
			"monitor_type":    "downloader",
			"transfer_type":   "copy",
			"scraping":        true,
		},
		{
			"name":            "mon-rule",
			"storage":         "local",
			"download_path":   monRoot,
			"library_storage": "local",
			"library_path":    libRoot,
			"monitor_type":    "monitor",
			"transfer_type":   "copy",
			"scraping":        true,
		},
	})

	// 写入一条带 EpisodeGroup 的订阅与 downloadhistory，验证 transfer_wiring 透传 HasSeason(S00) 与 EpisodeGroup
	subRepo := chain.NewDBSubscribeRepository(database)
	epGroup := "eg-demo-group-01"
	subID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:         "Specials Demo",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       730001,
		Season:       0,
		EpisodeGroup: &epGroup,
		State:        chain.SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	torHash := "dddd000000000000000000000000000000000004"
	dlFile := filepath.Join(dlRoot, "Specials.Demo.S00E01.1080p.mkv")
	if err := os.WriteFile(dlFile, []byte("sp-dl-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(ctx, `
		INSERT INTO downloadhistory (
			path, type, title, year, tmdbid, seasons, episodes,
			downloader, download_hash, torrent_name, subscribe_id, date
		) VALUES (?, '电视剧', 'Specials Demo', '2025', 730001, 'S00', 'E01', 'mock-dl', ?, 'Specials.Demo.S00E01.1080p.mkv', ?, '2026-03-02 10:00:00')`,
		dlFile, torHash, subID,
	); err != nil {
		t.Fatal(err)
	}
	monFile := filepath.Join(monRoot, "Monitor.Demo.S00E02.1080p.mkv")
	if err := os.WriteFile(monFile, []byte("sp-mon-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-10 * time.Minute)
	_ = os.Chtimes(monFile, oldTime, oldTime)

	scraperSpy := &captureTransferScraper{}
	tfChain := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:    domain.PathProjector{LocalRoot: libRoot},
		LocalExec:    copyLocalExecForScrapeTest{},
		HistoryStore: chain.NewDBTransferHistoryStore(database),
		Scraper:      scraperSpy,
	})
	defer tfChain.Close()

	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	mc := chain.NewMediaChain(rec, &spyRecognizeMetadataGW{
		resolveFn: func(p *domain.ParsedMedia) *domain.MediaInfo {
			if p != nil && strings.Contains(strings.ToLower(p.Title), "monitor") {
				return &domain.MediaInfo{Title: "Monitor Demo", Year: "2025", Type: domain.MediaTypeTV, TMDBID: 730002}
			}
			return &domain.MediaInfo{Title: "Specials Demo", Year: "2025", Type: domain.MediaTypeTV, TMDBID: 730001}
		},
	})

	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid-mock"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"hash":         torHash,
					"name":         "Specials.Demo.S00E01.1080p.mkv",
					"save_path":    dlRoot,
					"content_path": dlFile,
					"state":        "uploading",
					"progress":     1.0,
					"tags":         "MOVIEPILOT",
				},
			})
		case "/api/v2/torrents/files":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"name": "Specials.Demo.S00E01.1080p.mkv", "size": 11, "progress": 1.0},
			})
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer qbSrv.Close()

	dlMgr := downloader.NewMultiManager(qbSrv.Client())
	if _, err := dlMgr.Register(downloader.InstanceConfig{
		Name:     "mock-dl",
		Type:     downloader.TypeQBittorrent,
		Host:     qbSrv.URL,
		Username: "admin",
		Password: "pwd",
		Enabled:  true,
		Default:  true,
	}); err != nil {
		t.Fatal(err)
	}

	deps := transferJobDeps{
		DB:               database,
		Downloader:       dlMgr,
		MediaChain:       mc,
		Recognizer:       rec,
		TransferChain:    tfChain,
		SubscribeRepo:    subRepo,
		DefaultMediaRoot: libRoot,
	}

	// 1. 自动下载整理（transfer_wiring）验证 HasSeason=true (S00) 与 EpisodeGroup 透传
	if err := runTransferJob(ctx, deps, nil); err != nil {
		t.Fatalf("runTransferJob failed: %v", err)
	}
	if len(scraperSpy.tasks) != 1 {
		t.Fatalf("自动整理应触发 1 次刮削，实际=%d", len(scraperSpy.tasks))
	}
	if !scraperSpy.tasks[0].HasSeason || scraperSpy.tasks[0].Season != 0 {
		t.Fatalf("transfer_wiring 必须透传 HasSeason=true (S00)，实际 HasSeason=%v Season=%d", scraperSpy.tasks[0].HasSeason, scraperSpy.tasks[0].Season)
	}
	if scraperSpy.tasks[0].EpisodeGroup != epGroup {
		t.Fatalf("transfer_wiring 必须透传订阅 EpisodeGroup=%q，实际=%q", epGroup, scraperSpy.tasks[0].EpisodeGroup)
	}

	// 2. 目录监控整理（directory_monitor）验证 HasSeason=true (S00) 透传
	if err := runDirectoryMonitorJob(ctx, deps, nil); err != nil {
		t.Fatalf("runDirectoryMonitorJob failed: %v", err)
	}
	if len(scraperSpy.tasks) != 2 {
		t.Fatalf("目录监控应追加触发 1 次刮削，实际总计=%d", len(scraperSpy.tasks))
	}
	if !scraperSpy.tasks[1].HasSeason || scraperSpy.tasks[1].Season != 0 {
		t.Fatalf("directory_monitor 必须透传 HasSeason=true (S00)，实际 HasSeason=%v Season=%d", scraperSpy.tasks[1].HasSeason, scraperSpy.tasks[1].Season)
	}
}
