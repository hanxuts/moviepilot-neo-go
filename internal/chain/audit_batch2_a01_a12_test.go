package chain

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

func TestA01_MultiGroupChainedTopTierNotPrematurelyArchivedAndLeaseTierCountProtected(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(t.TempDir(), "a01.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	// 两个各含 2 档的规则组串联 => combinedTierCount = 2 * 2 = 4。
	// 若已入库资源命中 (groupA: tier0, groupB: tier1) => combinedTierIdx = 1, encoded = (4-1)*2000 + 550 = 6550。
	// 旧代码错用单组 tierCount=2 解码 6550，将 tierIdx=-1 截断为 0，错误判定为已达最高档并提前永久归档！
	profA := domain.StructuredFilterProfile{
		Name:    "grp-res",
		Enabled: true,
		L2Tiers: []domain.L2QualityTier{
			{Name: "2160p", Resolutions: []string{"2160p"}},
			{Name: "1080p", Resolutions: []string{"1080p"}},
		},
		L3Weights: []domain.L3WeightRule{
			{ID: "w_cn", Label: "中字", Feature: "chinese_sub", Weight: 50},
		},
		UpgradeMinDelta: 10,
	}
	profB := domain.StructuredFilterProfile{
		Name:    "grp-src",
		Enabled: true,
		L2Tiers: []domain.L2QualityTier{
			{Name: "REMUX", Sources: []string{"REMUX"}},
			{Name: "WEB-DL", Sources: []string{"WEB-DL"}},
		},
		L3Weights: []domain.L3WeightRule{
			{ID: "w_atmos", Label: "Atmos", Feature: "atmos", Weight: 40},
		},
		UpgradeMinDelta: 10,
	}
	eng := filter.NewEngine([]domain.StructuredFilterProfile{profA, profB})

	sub := &SubscribeRecord{
		ID:                101,
		Name:              "Chained Show",
		Year:              "2025",
		Type:              domain.MediaTypeTV,
		TMDBID:            60101,
		Season:            1,
		TotalEpisode:      1,
		LackEpisode:       0,
		BestVersion:       true,
		FilterGroups:      []string{"grp-res", "grp-src"},
		CompletedEpisodes: []int{1},
		EpisodePriority:   map[string]int{"1": domain.EncodePriority(4, 1, 50)}, // 2160p + WEB-DL，仅次高档
		CurrentPriority:   domain.EncodePriority(4, 1, 50),
		State:             SubscribeStateRunning,
	}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:   NewDBSubscribeRepository(database),
		Filter: eng,
	})

	if sc.isTopTierReachedForScope(ctx, sub, "", "grp-res", sub.CompletedEpisodes, 10) {
		t.Fatalf("多规则组串联(4档)中仅命中次高档(tierIdx=1, encoded=%d)时，绝不应误判为已达最高档而提前永久归档", sub.CurrentPriority)
	}

	// 仅当命中真正顶档(tierIdx=0, 4档)且 L3 剩余可涨分低于 upgradeDelta(10) 时才允许封顶
	subTopLowL3 := *sub
	subTopLowL3.EpisodePriority = map[string]int{"1": domain.EncodePriority(4, 0, 50)} // 差 40 分 < maxL3=90
	subTopLowL3.CurrentPriority = subTopLowL3.EpisodePriority["1"]
	if sc.isTopTierReachedForScope(ctx, &subTopLowL3, "", "grp-res", subTopLowL3.CompletedEpisodes, 10) {
		t.Fatalf("多规则组串联正向 L3 总上限为 50+40=90，当前仅 50 分（仍有 40 分提升空间）不应提前封顶")
	}

	subTopFull := *sub
	subTopFull.EpisodePriority = map[string]int{"1": domain.EncodePriority(4, 0, 85)} // 剩余 5 < 10
	subTopFull.CurrentPriority = subTopFull.EpisodePriority["1"]
	if !sc.isTopTierReachedForScope(ctx, &subTopFull, "", "grp-res", subTopFull.CompletedEpisodes, 10) {
		t.Fatalf("命中串联最高档(tierIdx=0)且剩余正向 L3 权重(90-85=5 < 10)时应准确判定封顶")
	}

	// 场景 2：在途租约记录的是旧 2 档规则最高档(TierCount=2, tierIdx=0, encoded=4550)，
	// 随后串联变成 4 档规则，新候选仅为次高档(TierCount=4, tierIdx=1, encoded=6590)。
	// 新候选绝不应错误抢占取消原本的最高档在途租约！
	disp := &a03OrderDispatcher{returnHash: "dddddddddddddddddddddddddddddddddddddddd"}
	repo := NewDBSubscribeRepository(database)
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:            "Lease Guard Show",
		Year:            "2025",
		Type:            domain.MediaTypeTV,
		TMDBID:          60102,
		Season:          1,
		TotalEpisode:    1,
		LackEpisode:     1,
		BestVersion:     true,
		FilterGroups:    []string{"grp-res", "grp-src"},
		Downloader:      "qb-main",
		MissingEpisodes: map[string][]int{"1": {1}},
		State:           SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sc2 := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Filter:     eng,
		Dispatcher: disp,
		NowFunc:    func() time.Time { return now },
	})
	sc2.putLease(InFlightEpisodeLease{
		Key:             EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 1, VersionID: "default"},
		TMDBID:          60102,
		DownloadHash:    "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
		Downloader:      "qb-main",
		TorrentTitle:    "Lease.Guard.Show.S01E01.2160p.REMUX-OLDTOP",
		EncodedPriority: domain.EncodePriority(2, 0, 50), // 旧 2 档最高档
		TierCount:       2,
		CreatedAt:       now,
		ExpiresAt:       now.Add(DefaultLeaseTTL),
	})
	s1, e1 := 1, 1
	round, err := sc2.ExecuteSubscribeSearch(ctx, subID, "rss", []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				Title:       "Lease.Guard.Show.S01E01.2160p.WEB-DL.DDP5.1.Atmos-NEW",
				Description: "中字",
				Enclosure:   "magnet:?xt=urn:btih:ffffffffffffffffffffffffffffffffffffffff",
				Seeders:     80,
				Size:        6 << 30,
			},
			Parsed: &domain.ParsedMedia{
				Title:        "Lease Guard Show",
				Year:         "2025",
				Type:         domain.MediaTypeTV,
				BeginSeason:  &s1,
				BeginEpisode: &e1,
				EpisodeList:  []int{1},
				ResourcePix:  "2160p",
				ResourceType: "WEB-DL",
			},
		},
	})
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
	}
	if round.SelectedCount != 0 {
		t.Fatalf("规则组扩为 4 档后，次高档(tierIdx=1) 绝不应反向抢占旧 2 档最高档在途租约，Selected=%d events=%v", round.SelectedCount, disp.snapshotEvents())
	}
}

type cancelAwareBDMVExec struct {
	started  chan struct{}
	canceled atomic.Bool
}

func (c *cancelAwareBDMVExec) EnsureCloudFolder(ctx context.Context, _, _ string) error {
	select {
	case <-ctx.Done():
		c.canceled.Store(true)
		return ctx.Err()
	default:
		return nil
	}
}

func (c *cancelAwareBDMVExec) UploadToCloud(ctx context.Context, _, _, _ string) (*CloudUploadResult, error) {
	select {
	case c.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	c.canceled.Store(true)
	return nil, ctx.Err()
}

func (c *cancelAwareBDMVExec) RenameCloudFile(_ context.Context, _, _, _ string) error { return nil }
func (c *cancelAwareBDMVExec) MoveCloudFile(_ context.Context, _, _, _ string) (*CloudUploadResult, error) {
	return &CloudUploadResult{}, nil
}

type a12SpyHistoryRepo struct {
	mu      sync.Mutex
	records []*TransferHistoryRecord
}

func (r *a12SpyHistoryRepo) InsertTransferHistory(_ context.Context, rec *TransferHistoryRecord) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *rec
	cp.ID = int64(len(r.records) + 1)
	r.records = append(r.records, &cp)
	return cp.ID, nil
}

func (r *a12SpyHistoryRepo) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.records)
}

type a12SpyEvents struct {
	mu     sync.Mutex
	events []domain.EventType
}

func (e *a12SpyEvents) Publish(_ context.Context, eventType domain.EventType, _ any) {
	e.mu.Lock()
	e.events = append(e.events, eventType)
	e.mu.Unlock()
}

func (e *a12SpyEvents) DispatchChain(_ context.Context, eventType domain.EventType, payload any) (*domain.ChainEvent, error) {
	return &domain.ChainEvent{Type: eventType, Payload: payload}, nil
}

func (e *a12SpyEvents) failEventCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, ev := range e.events {
		if ev == domain.EventTransferFailed {
			n++
		}
	}
	return n
}

func TestA12_BlurayUploadShutdownOrSilentCancelDoesNotPersistFailHistoryOrAlert(t *testing.T) {
	discDir := filepath.Join(t.TempDir(), "Sample.Bluray.2025.2160p.UHD")
	if err := os.MkdirAll(filepath.Join(discDir, "BDMV", "STREAM"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(discDir, "BDMV", "index.bdmv"), []byte("INDX"), 0o644)
	_ = os.WriteFile(filepath.Join(discDir, "BDMV", "STREAM", "00001.m2ts"), []byte("STREAM"), 0o644)

	rel, err := domain.NewMediaRelPath("Movies/Sample Bluray (2025)")
	if err != nil {
		t.Fatal(err)
	}

	// 场景 1：服务优雅停机（Close）中断 115 原盘异步上传 -> 严禁提前 failTask 落盘失败历史或发失败事件告警
	t.Run("shutdown_no_fail_history_or_alert", func(t *testing.T) {
		exec := &cancelAwareBDMVExec{started: make(chan struct{}, 1)}
		hist := &a12SpyHistoryRepo{}
		ev := &a12SpyEvents{}
		tc := NewTransferChain(TransferChainDeps{
			CloudExec:    exec,
			HistoryStore: hist,
			Events:       ev,
		})
		doneCh := make(chan error, 1)
		out, err := tc.Execute(context.Background(), TransferTask{
			SrcStorage:   "local",
			SrcPath:      discDir,
			DestStorage:  "u115",
			StorageSlug:  "u115",
			DestRoot:     "/115_cloud",
			MediaRelPath: rel,
			Mode:         TransferModeLocalUpload115,
			AsyncUpload:  true,
			Media:        &domain.MediaInfo{Type: domain.MediaTypeMovie, Title: "Sample Bluray", Year: "2025"},
			OnAsyncComplete: func(_ context.Context, _ *TransferOutcome, cbErr error) {
				doneCh <- cbErr
			},
		})
		if err != nil || out == nil || !out.Queued {
			t.Fatalf("expect async handoff queued, got out=%+v err=%v", out, err)
		}
		select {
		case <-exec.started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for bluray upload to start")
		}
		tc.Close()
		select {
		case cbErr := <-doneCh:
			if cbErr != context.Canceled {
				t.Fatalf("停机中断应返回 context.Canceled，实际=%v", cbErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for async callback after Close")
		}
		if hist.count() != 0 {
			t.Fatalf("停机取消 115 原盘上传绝不能提前落盘失败历史，实际记录数=%d", hist.count())
		}
		if ev.failEventCount() != 0 {
			t.Fatalf("停机取消 115 原盘上传绝不能发送失败事件告警，实际=%d", ev.failEventCount())
		}
	})

	// 场景 2：洗版/替换触发静默取消（CancelByDownloadHashSilently）-> 严禁提前 failTask 落盘失败历史或发告警
	t.Run("silent_cancel_no_fail_history_or_alert", func(t *testing.T) {
		exec := &cancelAwareBDMVExec{started: make(chan struct{}, 1)}
		hist := &a12SpyHistoryRepo{}
		ev := &a12SpyEvents{}
		tc := NewTransferChain(TransferChainDeps{
			CloudExec:    exec,
			HistoryStore: hist,
			Events:       ev,
		})
		t.Cleanup(tc.Close)
		doneCh := make(chan error, 1)
		const dlHash = "1234567890abcdef1234567890abcdef12345678"
		out, err := tc.Execute(context.Background(), TransferTask{
			SrcStorage:   "local",
			SrcPath:      discDir,
			DestStorage:  "u115",
			StorageSlug:  "u115",
			DestRoot:     "/115_cloud",
			MediaRelPath: rel,
			Mode:         TransferModeLocalUpload115,
			DownloadHash: dlHash,
			AsyncUpload:  true,
			Media:        &domain.MediaInfo{Type: domain.MediaTypeMovie, Title: "Sample Bluray", Year: "2025"},
			OnAsyncComplete: func(_ context.Context, _ *TransferOutcome, cbErr error) {
				doneCh <- cbErr
			},
		})
		if err != nil || out == nil || !out.Queued {
			t.Fatalf("expect async handoff queued, got out=%+v err=%v", out, err)
		}
		select {
		case <-exec.started:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for bluray upload to start")
		}
		if n := tc.CancelByDownloadHashSilently(dlHash, "洗版替换静默取消"); n != 1 {
			t.Fatalf("expected CancelByDownloadHashSilently to cancel 1 task, got=%d", n)
		}
		select {
		case cbErr := <-doneCh:
			if cbErr != context.Canceled {
				t.Fatalf("静默取消应返回 context.Canceled，实际=%v", cbErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for async callback after silent cancel")
		}
		if hist.count() != 0 {
			t.Fatalf("静默抢占取消 115 原盘上传绝不能提前落盘失败历史，实际记录数=%d", hist.count())
		}
		if ev.failEventCount() != 0 {
			t.Fatalf("静默抢占取消 115 原盘上传绝不能发送失败事件告警，实际=%d", ev.failEventCount())
		}
	})
}
