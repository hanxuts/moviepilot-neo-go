package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

func TestMoveCleanup_SubdirSavePathAndBlurayCleanedUnderSourceRoot(t *testing.T) {
	ctx := context.Background()

	t.Run("子目录型save_path在move阶段被提前清空后仍可安全自动删种", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		libRoot := filepath.Join(tmp, "library")
		catSaveDir := filepath.Join(dlRoot, "TV", "Demo.Show.S01E01")
		if err := os.MkdirAll(catSaveDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(libRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		srcFile := filepath.Join(catSaveDir, "Demo.Show.S01E01.1080p.mkv")
		if err := os.WriteFile(srcFile, []byte("video-data"), 0o644); err != nil {
			t.Fatal(err)
		}

		tc := chain.NewTransferChain(chain.TransferChainDeps{
			Projector: domain.PathProjector{LocalRoot: libRoot},
			LocalExec: &localTransferExecutor{},
		})
		rel, err := domain.NewMediaRelPath("Demo Show (2025)/Season 01/Demo Show - S01E01.mkv")
		if err != nil {
			t.Fatal(err)
		}
		out, err := tc.Execute(ctx, chain.TransferTask{
			SrcStorage:   "local",
			SrcPath:      srcFile,
			DestStorage:  "local",
			DestRoot:     libRoot,
			MediaRelPath: rel,
			Mode:         chain.TransferModeLocalMove,
			SourceRoot:   dlRoot,
			Media:        &domain.MediaInfo{Title: "Demo Show", Year: "2025", Type: domain.MediaTypeTV, TMDBID: 158101},
			Season:       1,
			Episodes:     []int{1},
		})
		if err != nil || out == nil || !out.Status {
			t.Fatalf("Execute move failed: out=%+v err=%v", out, err)
		}
		// 确认前置空目录回收已把子目录型 save_path 删空，复现原 Fail-Closed 误杀前置条件
		if _, statErr := os.Stat(catSaveDir); !os.IsNotExist(statErr) {
			t.Fatalf("期望子目录型 save_path 已被前置清理: err=%v", statErr)
		}

		h := strings.Repeat("1", 40)
		tor := downloader.TorrentItem{
			Hash:        h,
			Name:        "Demo.Show.S01E01.1080p.mkv",
			SavePath:    catSaveDir,
			ContentPath: srcFile,
			IsCompleted: true,
		}
		drv := &issue158MockDownloader{
			name:     "qb-main",
			torrents: []downloader.TorrentItem{tor},
			files: map[string][]downloader.TorrentFile{
				h: {{Name: "Demo.Show.S01E01.1080p.mkv", Wanted: true}},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Enabled: true}, drv)

		deleted := tryAutoDeleteMovedTorrent(ctx, transferJobDeps{Downloader: mgr}, autoDeleteMovedTorrentInput{
			DownloaderName: "qb-main",
			TorHash:        h,
			Torrent:        tor,
			LocalTarget:    srcFile,
			LocalRoot:      libRoot,
			BoundType:      domain.MediaTypeTV,
			DestLocalPaths: []string{out.DestPath},
			SourceRoots:    []string{dlRoot},
		})
		if !deleted || len(drv.removed) != 1 || drv.removed[0] != h {
			t.Fatalf("子目录型 save_path 位于已挂载 SourceRoot 下被清空时仍应自动删种，deleted=%v removed=%v", deleted, drv.removed)
		}
	})

	t.Run("BDMV整盘save_path等于content_path被rename移走后仍可自动删种", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		libRoot := filepath.Join(tmp, "library")
		bdSrc := filepath.Join(dlRoot, "Movie.BDMV")
		if err := os.MkdirAll(filepath.Join(bdSrc, "BDMV", "STREAM"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bdSrc, "BDMV", "STREAM", "00001.m2ts"), []byte("bdmv"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(libRoot, 0o755); err != nil {
			t.Fatal(err)
		}

		bdDest := filepath.Join(libRoot, "Movie (2025)", "Movie (2025)")
		if err := os.MkdirAll(filepath.Dir(bdDest), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(bdSrc, bdDest); err != nil {
			t.Fatal(err)
		}

		h := strings.Repeat("2", 40)
		tor := downloader.TorrentItem{
			Hash:        h,
			Name:        "Movie.BDMV",
			SavePath:    bdSrc,
			ContentPath: bdSrc,
			IsCompleted: true,
		}
		drv := &issue158MockDownloader{
			name:     "qb-main",
			torrents: []downloader.TorrentItem{tor},
			files: map[string][]downloader.TorrentFile{
				h: {{Name: "BDMV/STREAM/00001.m2ts", Wanted: true}},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Enabled: true, DownloadRoot: dlRoot}, drv)

		deleted := tryAutoDeleteMovedTorrent(ctx, transferJobDeps{Downloader: mgr}, autoDeleteMovedTorrentInput{
			DownloaderName: "qb-main",
			TorHash:        h,
			Torrent:        tor,
			LocalTarget:    bdSrc,
			LocalRoot:      libRoot,
			BoundType:      domain.MediaTypeMovie,
			DestLocalPaths: []string{bdDest},
		})
		if !deleted || len(drv.removed) != 1 || drv.removed[0] != h {
			t.Fatalf("BDMV 整盘 save_path 在 DownloadRoot 下被移走后应自动删种，deleted=%v removed=%v", deleted, drv.removed)
		}
	})

	t.Run("DownloadRoot兜底且qB异步未及时unlink杂项时仍能回收空父目录", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		libRoot := filepath.Join(tmp, "library")
		nestedParent := filepath.Join(dlRoot, "SubCategory")
		torDir := filepath.Join(nestedParent, "Async.Remnant.S01E01")
		if err := os.MkdirAll(torDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(libRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		// 模拟 qB RemoveTorrents 异步删盘尚未 unlink 完杂项（mock RemoveTorrents 不删盘）
		if err := os.WriteFile(filepath.Join(torDir, "Async.Remnant.S01E01.nfo"), []byte("nfo"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(torDir, "Async.Remnant.S01E01.sample.mkv"), []byte("sample"), 0o644); err != nil {
			t.Fatal(err)
		}
		destFile := filepath.Join(libRoot, "Async Remnant - S01E01.mkv")
		if err := os.WriteFile(destFile, []byte("moved"), 0o644); err != nil {
			t.Fatal(err)
		}

		h := strings.Repeat("3", 40)
		tor := downloader.TorrentItem{
			Hash:        h,
			Name:        "Async.Remnant.S01E01",
			SavePath:    nestedParent,
			ContentPath: torDir,
			IsCompleted: true,
		}
		drv := &issue158MockDownloader{
			name:     "qb-main",
			torrents: []downloader.TorrentItem{tor},
			files: map[string][]downloader.TorrentFile{
				h: {
					{Name: "Async.Remnant.S01E01/Async.Remnant.S01E01.mkv", Wanted: true},
					{Name: "Async.Remnant.S01E01/Async.Remnant.S01E01.nfo", Wanted: true},
					{Name: "Async.Remnant.S01E01/Async.Remnant.S01E01.sample.mkv", Wanted: true},
				},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{
			Name:         "qb-main",
			Type:         downloader.TypeQBittorrent,
			Enabled:      true,
			DownloadRoot: dlRoot,
		}, drv)

		// SourceRoots 故意传空，验证自动回退 DownloadRoot 边界并主动清理滞留杂项与空父目录
		deleted := tryAutoDeleteMovedTorrent(ctx, transferJobDeps{Downloader: mgr}, autoDeleteMovedTorrentInput{
			DownloaderName: "qb-main",
			TorHash:        h,
			Torrent:        tor,
			LocalTarget:    torDir,
			LocalRoot:      libRoot,
			BoundType:      domain.MediaTypeTV,
			DestLocalPaths: []string{destFile},
		})
		if !deleted {
			t.Fatalf("期望自动删种成功")
		}
		if _, err := os.Stat(torDir); !os.IsNotExist(err) {
			t.Fatalf("滞留杂项与种子子目录应已清理干净: err=%v", err)
		}
		if _, err := os.Stat(nestedParent); !os.IsNotExist(err) {
			t.Fatalf("已变空的中间分类目录应已回收: err=%v", err)
		}
		if _, err := os.Stat(dlRoot); err != nil {
			t.Fatalf("DownloadRoot 根目录绝不可被删除: err=%v", err)
		}
	})
}

func TestMoveCleanup_DirectoryMonitorDeletesTorrentAndAvoidsJobTransferFailure(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "dirmon_move.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	dlRoot := filepath.Join(tmp, "downloads")
	libRoot := filepath.Join(tmp, "library")
	torDir := filepath.Join(dlRoot, "Monitor.Show.S01")
	if err := os.MkdirAll(torDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	ep1 := filepath.Join(torDir, "Monitor.Show.S01E01.1080p.mkv")
	ep2 := filepath.Join(torDir, "Monitor.Show.S01E02.1080p.mkv")
	if err := os.WriteFile(ep1, []byte("ep1-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ep2, []byte("ep2-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-5 * time.Minute)
	_ = os.Chtimes(ep1, oldTime, oldTime)
	_ = os.Chtimes(ep2, oldTime, oldTime)

	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "MonitorMoveTV",
			"download_path":           dlRoot,
			"library_path":            libRoot,
			"library_storage":         "local",
			"monitor_type":            "monitor",
			"transfer_type":           "move",
			"scraping":                false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	hMain := strings.Repeat("4", 40)
	torMain := downloader.TorrentItem{
		Hash:        hMain,
		Name:        "Monitor.Show.S01",
		SavePath:    dlRoot,
		ContentPath: torDir,
		IsCompleted: true,
	}
	drv := &issue158MockDownloader{
		name:     "qb-main",
		torrents: []downloader.TorrentItem{torMain},
		files: map[string][]downloader.TorrentFile{
			hMain: {
				{Name: "Monitor.Show.S01/Monitor.Show.S01E01.1080p.mkv", Wanted: true},
				{Name: "Monitor.Show.S01/Monitor.Show.S01E02.1080p.mkv", Wanted: true},
			},
		},
	}
	mgr := downloader.NewMultiManager(nil)
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Enabled: true, DownloadRoot: dlRoot}, drv)

	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:    domain.PathProjector{LocalRoot: libRoot},
		LocalExec:    &localTransferExecutor{},
		HistoryStore: chain.NewDBTransferHistoryStore(database),
	})
	tfDeps := transferJobDeps{
		DB:               database,
		Downloader:       mgr,
		TransferChain:    tc,
		DefaultMediaRoot: libRoot,
	}

	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{StableWindow: time.Second}); err != nil {
		t.Fatalf("runDirectoryMonitorWithOptions failed: %v", err)
	}
	if len(drv.removed) != 1 || drv.removed[0] != hMain {
		t.Fatalf("目录监控 move 移完全部正片后应联动删除 qB 种子，removed=%v", drv.removed)
	}

	// 再测同路径辅种场景：目录监控 move 后跳过删种并补打「已整理」标签；
	// 即使后续 JobTransfer 扫到该空目录种子，也绝不误写「下载目录未发现可整理视频文件」失败历史。
	crossDir := filepath.Join(dlRoot, "Cross.Show.S01E01")
	if err := os.MkdirAll(crossDir, 0o755); err != nil {
		t.Fatal(err)
	}
	crossEp := filepath.Join(crossDir, "Cross.Show.S01E01.1080p.mkv")
	if err := os.WriteFile(crossEp, []byte("cross-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(crossEp, oldTime, oldTime)

	hCrossA := strings.Repeat("5", 40)
	hCrossB := strings.Repeat("6", 40)
	drv.removed = nil
	drv.tagged = nil
	drv.torrents = []downloader.TorrentItem{
		{Hash: hCrossA, Name: "Cross.Show.S01E01", SavePath: dlRoot, ContentPath: crossDir, IsCompleted: true, Tags: []string{"MOVIEPILOT"}},
		{Hash: hCrossB, Name: "Cross.Show.S01E01-Peer", SavePath: dlRoot, ContentPath: crossDir, IsCompleted: true, Tags: []string{"MOVIEPILOT"}},
	}
	drv.files[hCrossA] = []downloader.TorrentFile{{Name: "Cross.Show.S01E01/Cross.Show.S01E01.1080p.mkv", Wanted: true}}
	drv.files[hCrossB] = []downloader.TorrentFile{{Name: "Cross.Show.S01E01/Cross.Show.S01E01.1080p.mkv", Wanted: true}}

	if err := runDirectoryMonitorWithOptions(ctx, tfDeps, nil, directoryMonitorOptions{StableWindow: time.Second}); err != nil {
		t.Fatalf("runDirectoryMonitorWithOptions cross-seed failed: %v", err)
	}
	if len(drv.removed) != 0 {
		t.Fatalf("存在同路径辅种时目录监控绝不可删种，removed=%v", drv.removed)
	}
	if len(drv.tagged[hCrossA]) == 0 || drv.tagged[hCrossA][0] != downloader.TransferredTag {
		t.Fatalf("存在辅种跳过删种时应补贴「已整理」标签防 JobTransfer 重复扫描，tagged=%v", drv.tagged)
	}

	// 即使未贴标签而触发 JobTransfer，凭借 transferhistory 成功记录兜底也绝不写假失败历史
	if err := runTransferJob(ctx, tfDeps, nil); err != nil {
		t.Fatalf("runTransferJob failed: %v", err)
	}
	var failCount int
	if err := database.QueryRow(ctx, `SELECT COUNT(1) FROM transferhistory WHERE status = ?`, false).Scan(&failCount); err != nil {
		t.Fatal(err)
	}
	if failCount != 0 {
		t.Fatalf("目录监控已 move 成功后，JobTransfer 绝不应写入假失败记录，failCount=%d", failCount)
	}
}

func TestMoveCleanup_JobTransferRetriesStrandedMoveTorrentButNeverDeletesLink(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "retry_move.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	dlRoot := filepath.Join(tmp, "downloads")
	libRoot := filepath.Join(tmp, "library")
	moveDir := filepath.Join(dlRoot, "Stranded.Move.S01E01")
	linkDir := filepath.Join(dlRoot, "Keep.Link.S01E01")
	if err := os.MkdirAll(moveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	moveDest := filepath.Join(libRoot, "Stranded Move - S01E01.mkv")
	linkDest := filepath.Join(libRoot, "Keep Link - S01E01.mkv")
	if err := os.WriteFile(moveDest, []byte("moved-dest"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(linkDest, []byte("linked-dest"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linkDir, "Keep.Link.S01E01.mkv"), []byte("seed-source"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":          "MoveRule",
			"download_path": dlRoot,
			"library_path":  libRoot,
			"transfer_type": "move",
			"scraping":      false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	hMove := strings.Repeat("7", 40)
	hLink := strings.Repeat("8", 40)
	histStore := chain.NewDBTransferHistoryStore(database)
	if _, err := histStore.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:          filepath.Join(moveDir, "Stranded.Move.S01E01.mkv"),
		SrcStorage:   "local",
		Dest:         moveDest,
		DestStorage:  "local",
		Mode:         "move",
		DownloadHash: hMove,
		Status:       true,
		Date:         time.Now().Format("2006-01-02 15:04:05"),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := histStore.InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
		Src:          filepath.Join(linkDir, "Keep.Link.S01E01.mkv"),
		SrcStorage:   "local",
		Dest:         linkDest,
		DestStorage:  "local",
		Mode:         "link",
		DownloadHash: hLink,
		Status:       true,
		Date:         time.Now().Format("2006-01-02 15:04:05"),
	}); err != nil {
		t.Fatal(err)
	}

	drv := &issue158MockDownloader{
		name: "qb-main",
		torrents: []downloader.TorrentItem{
			{Hash: hMove, Name: "Stranded.Move.S01E01", SavePath: dlRoot, ContentPath: moveDir, IsCompleted: true, Tags: []string{"MOVIEPILOT"}},
			{Hash: hLink, Name: "Keep.Link.S01E01", SavePath: dlRoot, ContentPath: linkDir, IsCompleted: true, Tags: []string{"MOVIEPILOT"}},
		},
		files: map[string][]downloader.TorrentFile{
			hMove: {{Name: "Stranded.Move.S01E01/Stranded.Move.S01E01.mkv", Wanted: true}},
			hLink: {{Name: "Keep.Link.S01E01/Keep.Link.S01E01.mkv", Wanted: true}},
		},
	}
	mgr := downloader.NewMultiManager(nil)
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Enabled: true, DownloadRoot: dlRoot}, drv)

	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:    domain.PathProjector{LocalRoot: libRoot},
		LocalExec:    &localTransferExecutor{},
		HistoryStore: histStore,
	})
	if err := runTransferJob(ctx, transferJobDeps{
		DB:               database,
		Downloader:       mgr,
		TransferChain:    tc,
		DefaultMediaRoot: libRoot,
	}, nil); err != nil {
		t.Fatalf("runTransferJob retry failed: %v", err)
	}
	if len(drv.removed) != 1 || drv.removed[0] != hMove {
		t.Fatalf("重启续跑后应仅补删 move 遗留种子 hMove，绝不误删 link 种子，removed=%v", drv.removed)
	}
	if len(drv.tagged[hLink]) == 0 || drv.tagged[hLink][0] != downloader.TransferredTag {
		t.Fatalf("link 种子应补打「已整理」标签并保留，tagged=%v", drv.tagged)
	}
}

type spyStageScraper struct {
	mu           sync.Mutex
	tc           *chain.TransferChain
	seenState    string
	seenLabel    string
	seenProgress float64
}

func (s *spyStageScraper) ScrapeAfterTransfer(_ context.Context, _ chain.TransferTask, _ *chain.TransferOutcome) error {
	tasks := s.tc.ActiveTasks()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(tasks) > 0 {
		s.seenState = tasks[0].State
		s.seenLabel = tasks[0].StageLabel
		s.seenProgress = tasks[0].Progress
	}
	return nil
}

func TestLocalTransferProgressAndScrapeStageTracking(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	srcCopy := filepath.Join(tmp, "src_copy.mkv")
	dstCopy := filepath.Join(tmp, "dst_copy.mkv")
	payload := make([]byte, 2*1024*1024+12345)
	if err := os.WriteFile(srcCopy, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	exec := &localTransferExecutor{}
	var events []chain.LocalTransferProgress
	actualMode, _, err := exec.TransferLocalWithProgress(ctx, srcCopy, dstCopy, chain.TransferModeLocalCopy, func(ev chain.LocalTransferProgress) {
		events = append(events, ev)
	})
	if err != nil {
		t.Fatalf("TransferLocalWithProgress copy failed: %v", err)
	}
	if actualMode != chain.TransferModeLocalCopy {
		t.Fatalf("actualMode=%q, want copy", actualMode)
	}
	if len(events) < 2 {
		t.Fatalf("期望至少上报起止进度回调，实际=%d", len(events))
	}
	last := events[len(events)-1]
	if last.Stage != "copying" || last.TransferredBytes != int64(len(payload)) || last.TotalBytes != int64(len(payload)) || last.Percent != 100 {
		t.Fatalf("最终进度快照异常: %+v", last)
	}

	// 验证本地 move + scraping 期间，ActiveTasks 会切到 completing / 「正在刮削元数据」
	dlRoot := filepath.Join(tmp, "dl")
	libRoot := filepath.Join(tmp, "lib")
	if err := os.MkdirAll(dlRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	srcMove := filepath.Join(dlRoot, "Stage.Show.S01E01.mkv")
	if err := os.WriteFile(srcMove, []byte("move-video"), 0o644); err != nil {
		t.Fatal(err)
	}

	spy := &spyStageScraper{}
	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector: domain.PathProjector{LocalRoot: libRoot},
		LocalExec: exec,
		Scraper:   spy,
	})
	spy.tc = tc

	rel, err := domain.NewMediaRelPath("Stage Show (2025)/Season 01/Stage Show - S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}
	out, err := tc.Execute(ctx, chain.TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcMove,
		DestStorage:  "local",
		DestRoot:     libRoot,
		MediaRelPath: rel,
		Mode:         chain.TransferModeLocalMove,
		SourceRoot:   dlRoot,
		Scraping:     true,
		Media:        &domain.MediaInfo{Title: "Stage Show", Year: "2025", Type: domain.MediaTypeTV, TMDBID: 158202},
		Season:       1,
		Episodes:     []int{1},
	})
	if err != nil || out == nil || !out.Status {
		t.Fatalf("Execute failed: out=%+v err=%v", out, err)
	}
	spy.mu.Lock()
	defer spy.mu.Unlock()
	if spy.seenState != "completing" || spy.seenLabel != "正在刮削元数据" || spy.seenProgress != 100 {
		t.Fatalf("刮削阶段活跃任务状态异常: state=%q label=%q progress=%v", spy.seenState, spy.seenLabel, spy.seenProgress)
	}
}
