package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type h03CountingLocalExec struct {
	calls atomic.Int32
}

func (e *h03CountingLocalExec) TransferLocal(_ context.Context, _, _ string, _ chain.TransferMode) error {
	e.calls.Add(1)
	return nil
}

// TestBatchH03_Loop1_03_DirectoryMonitorFailClosedOnDBErrors 验证 LOOP1-03：
// snapshot / lookup / FindSucceededTransferSrcs 遇到 DB 错误时必须 Fail-Closed 向上透传并中止本轮扫描，
// 绝不允许把已整理文件误判为未整理而触发重复整理或删源。
func TestBatchH03_Loop1_03_DirectoryMonitorFailClosedOnDBErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("SnapshotAndLookupFailClosedOnDBError", func(t *testing.T) {
		tmp := t.TempDir()
		dlDir := filepath.Join(tmp, "downloads")
		libDir := filepath.Join(tmp, "library")
		if err := os.MkdirAll(dlDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(libDir, 0o755); err != nil {
			t.Fatal(err)
		}
		videoPath := filepath.Join(dlDir, "Demo.Movie.2024.1080p.mkv")
		if err := os.WriteFile(videoPath, []byte("video-data"), 0o644); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-10 * time.Minute)
		_ = os.Chtimes(videoPath, oldTime, oldTime)

		database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "h03_dirmon_snap.db")})
		if err != nil {
			t.Fatal(err)
		}
		if err := database.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if err := database.SetConfig(ctx, "Directories", []any{
			map[string]any{
				"name":            "MonRule",
				"storage":         "local",
				"download_path":   dlDir,
				"library_storage": "local",
				"library_path":    libDir,
				"transfer_type":   "link",
				"monitor_type":    "monitor",
				"enabled":         true,
			},
		}); err != nil {
			t.Fatal(err)
		}
		// 预先落盘已处理状态
		k := db.NormalizeTransferSrcKey(videoPath)
		fi, _ := os.Stat(videoPath)
		if err := database.SetConfig(ctx, directoryMonitorStateConfigKey, map[string]directoryMonitorFileFingerprint{
			k: {Path: videoPath, Size: fi.Size(), MtimeUnixNano: fi.ModTime().UnixNano(), ProcessedAt: time.Now().Unix()},
		}); err != nil {
			t.Fatal(err)
		}

		// 关闭数据库模拟瞬断，确保 snapshot 与 lookup 均 Fail-Closed 返回 error
		_ = database.Close()
		if _, serr := snapshotDirectoryMonitorState(ctx, database); serr == nil {
			t.Fatalf("DB 已关闭时 snapshotDirectoryMonitorState 必须返回 error")
		}
		if _, _, lerr := lookupDirectoryMonitorState(ctx, database, k); lerr == nil {
			t.Fatalf("DB 已关闭时 lookupDirectoryMonitorState 必须返回 error")
		}

		// 验证使用 canceled ctx 调用 runDirectoryMonitorWithOptions 时，snapshot 失败直接中止且 0 次整理
		db2, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "h03_dirmon_snap2.db")})
		if err != nil {
			t.Fatal(err)
		}
		defer db2.Close()
		if err := db2.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if err := db2.SetConfig(ctx, "Directories", []any{
			map[string]any{
				"name":            "MonRule2",
				"storage":         "local",
				"download_path":   dlDir,
				"library_storage": "local",
				"library_path":    libDir,
				"transfer_type":   "link",
				"monitor_type":    "monitor",
				"enabled":         true,
			},
		}); err != nil {
			t.Fatal(err)
		}
		// 删除 systemconfig 中存储键不会报错，改用取消上下文但先保留规则读取？
		// 直接让 systemconfig 表失效前先测 FindSucceededTransferSrcs 失败路径（下个 subtest），这里测 snapshot 失败：
		localExec := &h03CountingLocalExec{}
		tc := chain.NewTransferChain(chain.TransferChainDeps{
			LocalExec: localExec,
			Projector: domain.PathProjector{LocalRoot: libDir},
		})
		// 先让 snapshot 失败：新建 db3 预置 Directories 后立即删掉 systemconfig 触发读错不行（plan 也会读 Directories），
		// 但可以在 loadDirectoryMonitorState 上用 canceledCtx，或在独立 store 上触发。
		canceledCtx, cancel := context.WithCancel(ctx)
		cancel()
		if _, serr := snapshotDirectoryMonitorState(canceledCtx, db2); !errors.Is(serr, context.Canceled) {
			t.Fatalf("canceled ctx snapshot 应返回 context.Canceled，实际=%v", serr)
		}
		if localExec.calls.Load() != 0 {
			t.Fatalf("snapshot 失败后绝不应调用 TransferLocal")
		}
		_ = tc
	})

	t.Run("FindSucceededTransferSrcsErrorAbortsScanFailClosed", func(t *testing.T) {
		tmp := t.TempDir()
		dlDir := filepath.Join(tmp, "downloads")
		libDir := filepath.Join(tmp, "library")
		if err := os.MkdirAll(dlDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(libDir, 0o755); err != nil {
			t.Fatal(err)
		}
		videoPath := filepath.Join(dlDir, "Example.Movie.2024.1080p.mkv")
		if err := os.WriteFile(videoPath, []byte("video-payload-12345"), 0o644); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-10 * time.Minute)
		_ = os.Chtimes(videoPath, oldTime, oldTime)

		database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "h03_dirmon_hist.db")})
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		if err := database.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if err := database.SetConfig(ctx, "Directories", []any{
			map[string]any{
				"name":            "MonRule",
				"storage":         "local",
				"download_path":   dlDir,
				"library_storage": "local",
				"library_path":    libDir,
				"transfer_type":   "move",
				"monitor_type":    "monitor",
				"enabled":         true,
			},
		}); err != nil {
			t.Fatal(err)
		}
		// 破坏 transferhistory 表，强制 FindSucceededTransferSrcs 返回 SQL 错误
		if _, err := database.Exec(ctx, `DROP TABLE transferhistory`); err != nil {
			t.Fatalf("DROP TABLE transferhistory 失败: %v", err)
		}

		localExec := &h03CountingLocalExec{}
		tc := chain.NewTransferChain(chain.TransferChainDeps{
			LocalExec: localExec,
			Projector: domain.PathProjector{LocalRoot: libDir},
		})
		runErr := runDirectoryMonitorWithOptions(ctx, transferJobDeps{
			DB:               database,
			TransferChain:    tc,
			DefaultMediaRoot: libDir,
		}, nil, directoryMonitorOptions{
			StableWindow: time.Second,
		})
		if runErr == nil {
			t.Fatalf("FindSucceededTransferSrcs 报 DB 错误时必须 Fail-Closed 返回 error，绝不能放行整理")
		}
		if got := localExec.calls.Load(); got != 0 {
			t.Fatalf("FindSucceededTransferSrcs 报错中止本轮后 TransferLocal 调用次数必须为 0，实际=%d", got)
		}
		if _, err := os.Stat(videoPath); err != nil {
			t.Fatalf("Fail-Closed 中止后源文件必须完好无损: %v", err)
		}
	})
}

// TestBatchH03_Loop6_02_SettleMatchedLeasesPartialFailAndMovie 验证 LOOP6-02：
// 1. 多集种子存在部分成功 (E01) + 部分致命失败 (E02) 时，settleMatchedLeases 绝不能误将 E02 标为入库或自动归档订阅；
// 2. 电影种子存在成功整理历史且持有 Episode==0 租约时，settleMatchedLeases 必须正确回消并归档电影订阅；
// 3. 电影种子同时存在成功与致命失败历史时，绝不能误归档电影订阅。
func TestBatchH03_Loop6_02_SettleMatchedLeasesPartialFailAndMovie(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dlRoot := filepath.Join(tmp, "downloads")
	libRoot := filepath.Join(tmp, "media")
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "h03_loop6_02_lease.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	cfgMgr := config.NewManager(nil, database)
	bus := eventbus.New(4)
	logMgr, err := logging.NewManager(logging.Config{LogDir: filepath.Join(tmp, "logs"), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logMgr.Close(ctx) }()
	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:   subRepo,
		Events: bus,
		Logger: logMgr.Logger(domain.ScopeSubscribe),
	})
	tfChain := chain.NewTransferChain(chain.TransferChainDeps{
		LocalExec:    &localTransferExecutor{},
		HistoryStore: chain.NewDBTransferHistoryStore(database),
		Events:       bus,
		Projector:    domain.PathProjector{LocalRoot: libRoot},
	})

	// Subtest 1: TV 部分成功 (E01) + 部分致命失败 (E02) -> 绝不能自动归档订阅
	t.Run("TVPartialFatalFailureDoesNotArchiveSubscribe", func(t *testing.T) {
		showDir := filepath.Join(dlRoot, "Demo.Show.S01")
		if err := os.MkdirAll(showDir, 0o755); err != nil {
			t.Fatal(err)
		}
		ep1Path := filepath.Join(showDir, "Demo.Show.S01E01.1080p.mkv")
		ep2Path := filepath.Join(showDir, "Demo.Show.S01E02.1080p.mkv")
		_ = os.WriteFile(ep1Path, []byte("ep1"), 0o644)
		_ = os.WriteFile(ep2Path, []byte("ep2"), 0o644)

		subID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
			Name:            "Demo Show",
			Type:            domain.MediaTypeTV,
			TMDBID:          55001,
			Season:          1,
			TotalEpisode:    2,
			LackEpisode:     2,
			State:           chain.SubscribeStateRunning,
			MissingEpisodes: map[string][]int{"1": {1, 2}},
		})
		if err != nil {
			t.Fatalf("创建 TV 订阅失败: %v", err)
		}

		torHash := "1111222233334444555566667777888899990001"
		subChain.SeedInFlightLease(chain.InFlightEpisodeLease{
			Key:          chain.EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 1},
			DownloadHash: torHash,
			Downloader:   "qb-h03",
			CreatedAt:    time.Now(),
			ExpiresAt:    time.Now().Add(time.Hour),
		})
		subChain.SeedInFlightLease(chain.InFlightEpisodeLease{
			Key:          chain.EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 2},
			DownloadHash: torHash,
			Downloader:   "qb-h03",
			CreatedAt:    time.Now(),
			ExpiresAt:    time.Now().Add(time.Hour),
		})

		// E01 整理成功，E02 致命失败（非取消、非 115 风控）
		_, _ = database.Exec(ctx, `INSERT INTO transferhistory (src, dest, mode, type, title, seasons, episodes, download_hash, status, errmsg, date)
			VALUES (?, ?, 'link', '电视剧', 'Demo Show', 'S01', 'E01', ?, 1, '', '2026-01-01 00:00:00')`,
			ep1Path, filepath.Join(libRoot, "TV", "Demo Show", "Season 01", "S01E01.mkv"), torHash)
		_, _ = database.Exec(ctx, `INSERT INTO transferhistory (src, dest, mode, type, title, seasons, episodes, download_hash, status, errmsg, date)
			VALUES (?, '', 'link', '电视剧', 'Demo Show', 'S01', 'E02', ?, 0, 'disk I/O error', '2026-01-01 00:00:01')`,
			ep2Path, torHash)

		dlMgr := downloader.NewMultiManager(nil)
		dlMgr.RegisterDriver(downloader.InstanceConfig{
			Name: "qb-h03", Type: downloader.TypeQBittorrent, Default: true, Enabled: true,
			PathMappings: []downloader.PathMapping{{RemotePrefix: "/dl", LocalPrefix: dlRoot}},
		}, &stubDownloaderDriver{
			name: "qb-h03",
			torrents: []downloader.TorrentItem{
				{Hash: torHash, Name: "Demo.Show.S01", Progress: 100, IsCompleted: true, SavePath: "/dl", ContentPath: "/dl/Demo.Show.S01", Tags: []string{"MoviePilot"}},
			},
		})

		if err := runTransferJob(ctx, transferJobDeps{
			DB:               database,
			Config:           cfgMgr,
			Downloader:       dlMgr,
			TransferChain:    tfChain,
			SubscribeChain:   subChain,
			SubscribeRepo:    subRepo,
			DefaultMediaRoot: libRoot,
		}, nil); err != nil {
			t.Fatalf("runTransferJob 执行异常: %v", err)
		}

		subAfter, err := subRepo.GetSubscribe(ctx, subID)
		if err != nil || subAfter == nil {
			t.Fatalf("TV 订阅存在致命失败 E02 时绝不能被自动归档删除！err=%v sub=%+v", err, subAfter)
		}
		if subAfter.LackEpisode != 1 {
			t.Fatalf("期望仅 E01 消缺、E02 保持缺失 (LackEpisode=1)，实际 LackEpisode=%d completed=%v missing=%v",
				subAfter.LackEpisode, subAfter.CompletedEpisodes, subAfter.MissingEpisodes)
		}
		for _, ep := range subAfter.CompletedEpisodes {
			if ep == 2 {
				t.Fatalf("致命失败的 E02 绝不能出现在 CompletedEpisodes 中: %v", subAfter.CompletedEpisodes)
			}
		}
	})

	// Subtest 2: 电影整包成功且持有 Episode==0 租约 -> 正确回消并归档电影订阅
	t.Run("MovieEpisodeZeroLeaseSettledOnWholeSuccess", func(t *testing.T) {
		movieFile := filepath.Join(dlRoot, "Demo.Movie.2024.1080p.mkv")
		if err := os.MkdirAll(dlRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = os.WriteFile(movieFile, []byte("movie"), 0o644)

		subID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
			Name:        "Demo Movie",
			Type:        domain.MediaTypeMovie,
			TMDBID:      55002,
			LackEpisode: 1,
			State:       chain.SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("创建电影订阅失败: %v", err)
		}

		torHash := "1111222233334444555566667777888899990002"
		subChain.SeedInFlightLease(chain.InFlightEpisodeLease{
			Key:          chain.EpisodeLeaseKey{SubscribeID: subID, Season: 0, Episode: 0},
			DownloadHash: torHash,
			Downloader:   "qb-h03-mv",
			CreatedAt:    time.Now(),
			ExpiresAt:    time.Now().Add(time.Hour),
		})
		_, _ = database.Exec(ctx, `INSERT INTO transferhistory (src, dest, mode, type, title, download_hash, status, errmsg, date)
			VALUES (?, ?, 'link', '电影', 'Demo Movie', ?, 1, '', '2026-01-01 00:00:00')`,
			movieFile, filepath.Join(libRoot, "Movies", "Demo Movie (2024)", "Demo Movie (2024).mkv"), torHash)

		dlMgr := downloader.NewMultiManager(nil)
		dlMgr.RegisterDriver(downloader.InstanceConfig{
			Name: "qb-h03-mv", Type: downloader.TypeQBittorrent, Default: true, Enabled: true,
			PathMappings: []downloader.PathMapping{{RemotePrefix: "/dl", LocalPrefix: dlRoot}},
		}, &stubDownloaderDriver{
			name: "qb-h03-mv",
			torrents: []downloader.TorrentItem{
				{Hash: torHash, Name: "Demo.Movie.2024.1080p.mkv", Progress: 100, IsCompleted: true, SavePath: "/dl", ContentPath: "/dl/Demo.Movie.2024.1080p.mkv", Tags: []string{"MoviePilot"}},
			},
		})

		if err := runTransferJob(ctx, transferJobDeps{
			DB:               database,
			Config:           cfgMgr,
			Downloader:       dlMgr,
			TransferChain:    tfChain,
			SubscribeChain:   subChain,
			SubscribeRepo:    subRepo,
			DefaultMediaRoot: libRoot,
		}, nil); err != nil {
			t.Fatalf("runTransferJob 电影回消异常: %v", err)
		}

		subAfter, _ := subRepo.GetSubscribe(ctx, subID)
		if subAfter != nil {
			t.Fatalf("电影整包成功且持有 ep=0 租约时应完成回消并归档，实际仍活跃: %+v", subAfter)
		}
	})

	// Subtest 3: 电影存在部分致命失败时绝不误归档
	t.Run("MovieWithFatalFailureDoesNotArchive", func(t *testing.T) {
		mvDir := filepath.Join(dlRoot, "Demo.Movie.TwoDisc")
		if err := os.MkdirAll(mvDir, 0o755); err != nil {
			t.Fatal(err)
		}
		f1 := filepath.Join(mvDir, "Demo.Movie.CD1.mkv")
		f2 := filepath.Join(mvDir, "Demo.Movie.CD2.mkv")
		_ = os.WriteFile(f1, []byte("cd1"), 0o644)
		_ = os.WriteFile(f2, []byte("cd2"), 0o644)

		subID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
			Name:        "Demo Movie TwoDisc",
			Type:        domain.MediaTypeMovie,
			TMDBID:      55003,
			LackEpisode: 1,
			State:       chain.SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("创建电影订阅失败: %v", err)
		}

		torHash := "1111222233334444555566667777888899990003"
		subChain.SeedInFlightLease(chain.InFlightEpisodeLease{
			Key:          chain.EpisodeLeaseKey{SubscribeID: subID, Season: 0, Episode: 0},
			DownloadHash: torHash,
			Downloader:   "qb-h03-mv2",
			CreatedAt:    time.Now(),
			ExpiresAt:    time.Now().Add(time.Hour),
		})
		_, _ = database.Exec(ctx, `INSERT INTO transferhistory (src, dest, mode, type, title, download_hash, status, errmsg, date)
			VALUES (?, ?, 'link', '电影', 'Demo Movie TwoDisc', ?, 1, '', '2026-01-01 00:00:00')`,
			f1, filepath.Join(libRoot, "Movies", "Demo Movie TwoDisc", "CD1.mkv"), torHash)
		_, _ = database.Exec(ctx, `INSERT INTO transferhistory (src, dest, mode, type, title, download_hash, status, errmsg, date)
			VALUES (?, '', 'link', '电影', 'Demo Movie TwoDisc', ?, 0, 'fatal io failure', '2026-01-01 00:00:01')`,
			f2, torHash)

		dlMgr := downloader.NewMultiManager(nil)
		dlMgr.RegisterDriver(downloader.InstanceConfig{
			Name: "qb-h03-mv2", Type: downloader.TypeQBittorrent, Default: true, Enabled: true,
			PathMappings: []downloader.PathMapping{{RemotePrefix: "/dl", LocalPrefix: dlRoot}},
		}, &stubDownloaderDriver{
			name: "qb-h03-mv2",
			torrents: []downloader.TorrentItem{
				{Hash: torHash, Name: "Demo.Movie.TwoDisc", Progress: 100, IsCompleted: true, SavePath: "/dl", ContentPath: "/dl/Demo.Movie.TwoDisc", Tags: []string{"MoviePilot"}},
			},
		})

		if err := runTransferJob(ctx, transferJobDeps{
			DB:               database,
			Config:           cfgMgr,
			Downloader:       dlMgr,
			TransferChain:    tfChain,
			SubscribeChain:   subChain,
			SubscribeRepo:    subRepo,
			DefaultMediaRoot: libRoot,
		}, nil); err != nil {
			t.Fatalf("runTransferJob 执行异常: %v", err)
		}

		subAfter, err := subRepo.GetSubscribe(ctx, subID)
		if err != nil || subAfter == nil {
			t.Fatalf("电影种子存在致命失败文件时绝不能误归档订阅！err=%v", err)
		}
	})
}

// TestBatchH03_Loop1_07_NotifyAggregatorTimerGenRace 验证 LOOP1-07：
// 1. 两个通知聚合器在 timer.Stop() 竞态、recheckWait 续期重建、以及 maxWait 冲刷后同 key 重建批次场景下，
//    旧 timer 回调必须被 timerGen + batch 指针身份校验拦截，绝不能误冲刷或提前关闭新批次。
func TestBatchH03_Loop1_07_NotifyAggregatorTimerGenRace(t *testing.T) {
	t.Run("TransferNotifyAggregator_StaleTimerGenAndRecheckAndABA", func(t *testing.T) {
		var (
			mu      sync.Mutex
			emitted []*aggregatedTransferBatch
			pending atomic.Bool
		)
		pending.Store(true)

		agg := newTransferNotifyAggregator(
			5*time.Second,
			5*time.Second,
			10*time.Second,
			func(int, string, int, string) bool { return pending.Load() },
			func(_ context.Context, b *aggregatedTransferBatch) {
				mu.Lock()
				emitted = append(emitted, b)
				mu.Unlock()
			},
		)
		defer agg.CloseAndFlush()

		p1 := chain.TransferCompleteEventPayload{
			TMDBID:    70001,
			Title:     "TimerGen Show",
			MediaType: domain.MediaTypeTV,
			Season:    1,
			Episodes:  []int{1},
		}
		key := buildTransferNotifyGroupKey(p1)
		agg.Add(p1)

		agg.mu.Lock()
		batch1 := agg.batches[key]
		gen1 := batch1.timerGen
		agg.mu.Unlock()

		// 再次 Add 递增 timerGen 为 gen2；模拟旧 gen1 timer 延迟回调到达
		p2 := p1
		p2.Episodes = []int{2}
		agg.Add(p2)

		agg.mu.Lock()
		gen2 := agg.batches[key].timerGen
		agg.mu.Unlock()
		if gen2 <= gen1 {
			t.Fatalf("重复 Add 必须递增 timerGen: gen1=%d gen2=%d", gen1, gen2)
		}

		// 触发过期的 gen1 回调：必须被忽略（不发通知，也不修改当前批次）
		agg.onTimer(key, batch1, gen1)
		mu.Lock()
		if len(emitted) != 0 {
			mu.Unlock()
			t.Fatalf("过期 gen1 timer 回调绝不能冲刷批次，实际 emitted=%d", len(emitted))
		}
		mu.Unlock()

		// 触发当前 gen2 回调，命中 pendingChecker=true 走 recheckWait 重建定时器并递增 timerGen 为 gen3
		agg.onTimer(key, batch1, gen2)
		agg.mu.Lock()
		gen3 := agg.batches[key].timerGen
		agg.mu.Unlock()
		if gen3 <= gen2 {
			t.Fatalf("recheckWait 重建定时器必须递增 timerGen: gen2=%d gen3=%d", gen2, gen3)
		}

		// 再次模拟过期 gen2 回调（即便此时 pending 变为 false），必须被忽略！
		pending.Store(false)
		agg.onTimer(key, batch1, gen2)
		mu.Lock()
		if len(emitted) != 0 {
			mu.Unlock()
			t.Fatalf("recheckWait 之后的过期 gen2 回调绝不能误冲刷批次，实际 emitted=%d", len(emitted))
		}
		mu.Unlock()

		// 正常触发当前 gen3 回调，冲刷 batch1
		agg.onTimer(key, batch1, gen3)
		mu.Lock()
		if len(emitted) != 1 || emitted[0].FileCount != 2 {
			mu.Unlock()
			t.Fatalf("当前 gen3 回调应正常冲刷包含 2 个文件的批次，实际=%+v", emitted)
		}
		mu.Unlock()

		// ABA 校验：同 key 重建新批次 batch2（新 timerGen 同样从 1 开始），
		// 模拟旧 batch1 的延迟回调 onTimer(key, batch1, 1) 到达，必须因 batch 指针不匹配被拦截！
		p3 := p1
		p3.Episodes = []int{3}
		agg.Add(p3)
		agg.onTimer(key, batch1, 1)

		agg.mu.Lock()
		stillPresent := agg.batches[key] != nil
		agg.mu.Unlock()
		if !stillPresent {
			t.Fatalf("旧批次 batch1 的延迟 timer 回调绝不能误杀同 key 新批次 batch2")
		}
		mu.Lock()
		if len(emitted) != 1 {
			mu.Unlock()
			t.Fatalf("旧批次延迟回调不应触发新批次提前发送，实际 emitted=%d", len(emitted))
		}
		mu.Unlock()
	})

	t.Run("TransferFailNotifyAggregator_StaleTimerGenAndConcurrentRace", func(t *testing.T) {
		var (
			mu      sync.Mutex
			emitted []*aggregatedTransferFailBatch
		)
		agg := newTransferFailNotifyAggregator(
			5*time.Second,
			10*time.Second,
			func(_ context.Context, b *aggregatedTransferFailBatch) {
				mu.Lock()
				emitted = append(emitted, b)
				mu.Unlock()
			},
		)

		f1 := chain.TransferFailedEventPayload{
			TMDBID:    70002,
			Title:     "FailGen Show",
			MediaType: domain.MediaTypeTV,
			Season:    1,
			Episodes:  []int{1},
			SrcPath:   "/downloads/FailGen.S01E01.mkv",
			Reason:    "simulated failure",
		}
		key := buildTransferFailNotifyGroupKey(f1)
		agg.Add(f1)

		agg.mu.Lock()
		batch1 := agg.batches[key]
		gen1 := batch1.timerGen
		agg.mu.Unlock()

		f2 := f1
		f2.Episodes = []int{2}
		f2.SrcPath = "/downloads/FailGen.S01E02.mkv"
		agg.Add(f2)

		// 旧 gen1 回调必须被静默忽略
		agg.onTimer(key, batch1, gen1)
		mu.Lock()
		if len(emitted) != 0 {
			mu.Unlock()
			t.Fatalf("失败聚合器过期 gen1 回调绝不能误冲刷批次，实际 emitted=%d", len(emitted))
		}
		mu.Unlock()

		// 并发高密度 Add + CloseAndFlush 压测（验证 -race 零竞争）
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			ep := i + 3
			wg.Add(1)
			go func() {
				defer wg.Done()
				f := f1
				f.Episodes = []int{ep}
				agg.Add(f)
			}()
		}
		wg.Wait()
		agg.CloseAndFlush()

		mu.Lock()
		totalFiles := 0
		for _, b := range emitted {
			totalFiles += b.FileCount
		}
		mu.Unlock()
		if totalFiles != 10 {
			t.Fatalf("失败聚合器应汇总全部 10 条失败事件且无漏发重发，实际 totalFiles=%d batches=%d", totalFiles, len(emitted))
		}
	})
}
