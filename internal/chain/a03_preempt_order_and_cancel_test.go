package chain

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

type a03OrderDispatcher struct {
	mu          sync.Mutex
	events      []string
	dispatchErr error
	cancelErr   error
	returnHash  string
}

func (d *a03OrderDispatcher) DispatchDownload(_ context.Context, _ *SubscribeRecord, _ domain.TorrentInfo, _ string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.events = append(d.events, "dispatch")
	if d.dispatchErr != nil {
		return "", d.dispatchErr
	}
	return d.returnHash, nil
}

func (d *a03OrderDispatcher) CancelDownload(_ context.Context, _, hash string, _ bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.events = append(d.events, "cancel:"+hash)
	return d.cancelErr
}

func (d *a03OrderDispatcher) ListActiveDownloads(_ context.Context) ([]StalledDownloadItem, error) {
	return nil, nil
}

func (d *a03OrderDispatcher) snapshotEvents() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.events...)
}

func setupA03PreemptTest(t *testing.T, disp SubscribeDownloadDispatcher) (*SubscribeChain, int64, EpisodeLeaseKey, []indexer.SearchResultItem) {
	t.Helper()
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(t.TempDir(), "a03.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	repo := NewDBSubscribeRepository(database)
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:            "Sample Show",
		Year:            "2025",
		Type:            domain.MediaTypeTV,
		TMDBID:          55001,
		Season:          1,
		TotalEpisode:    1,
		LackEpisode:     1,
		BestVersion:     true,
		Downloader:      "qb-main",
		MissingEpisodes: map[string][]int{"1": {1}},
		State:           SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Dispatcher: disp,
		NowFunc:    func() time.Time { return now },
	})

	// 预置一个低优先级的在途租约（oldHash）
	oldKey := EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 1, VersionID: "default"}
	sc.putLease(InFlightEpisodeLease{
		Key:             oldKey,
		TMDBID:          55001,
		DownloadHash:    "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Downloader:      "qb-main",
		TorrentTitle:    "Sample.Show.S01E01.720p.WEB-DL-LOW",
		EncodedPriority: domain.EncodePriority(1, 0, -500),
		TierCount:       1,
		CreatedAt:       now,
		ExpiresAt:       now.Add(DefaultLeaseTTL),
	})

	// 本轮出现更高优候选（2160p REMUX），满足抢占升级条件
	newHash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	s1 := 1
	e1 := 1
	cands := []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				Title:     "Sample.Show.S01E01.2160p.UHD.BluRay.REMUX.DV.HDR-HIGH",
				Enclosure: "magnet:?xt=urn:btih:" + newHash,
				Seeders:   120,
				Size:      12 << 30,
			},
			Parsed: &domain.ParsedMedia{
				Title:          "Sample Show",
				Year:           "2025",
				Type:           domain.MediaTypeTV,
				BeginSeason:    &s1,
				BeginEpisode:   &e1,
				EpisodeList:    []int{1},
				ResourcePix:    "2160p",
				ResourceType:   "BluRay REMUX",
				ResourceEffect: "DV HDR",
			},
		},
	}
	return sc, subID, oldKey, cands
}

// TestA03_PreemptKeepsOldTorrentWhenDispatchFails 验证 A-03：
// 推新失败或跨作品 hash 冲突被拦截时，绝不提前取消旧下载，旧种与旧租约必须完好保留。
func TestA03_PreemptKeepsOldTorrentWhenDispatchFails(t *testing.T) {
	ctx := context.Background()

	t.Run("推新失败保旧种与旧租约", func(t *testing.T) {
		disp := &a03OrderDispatcher{
			dispatchErr: errors.New("downloader temporarily unavailable"),
		}
		sc, subID, oldKey, cands := setupA03PreemptTest(t, disp)

		if _, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", cands); err != nil {
			t.Fatalf("ExecuteSubscribeSearch 返回意外错误: %v", err)
		}
		events := disp.snapshotEvents()
		if len(events) != 1 || events[0] != "dispatch" {
			t.Fatalf("推新失败时严禁调用 CancelDownload 删旧种，实际调用序列=%v", events)
		}
		lease, ok := sc.getActiveLease(oldKey, sc.deps.NowFunc().UTC())
		if !ok || lease.DownloadHash != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
			t.Fatalf("推新失败时必须保留原旧在途租约，实际 ok=%v lease=%+v", ok, lease)
		}
	})

	t.Run("跨作品hash冲突拦截保旧种与旧租约", func(t *testing.T) {
		disp := &a03OrderDispatcher{returnHash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
		sc, subID, oldKey, cands := setupA03PreemptTest(t, disp)

		// 在另一个 TMDB 作品下登记同 info_hash 租约，触发 checkHashCrossTMDBConflict 冲突拦截
		sc.putLease(InFlightEpisodeLease{
			Key:             EpisodeLeaseKey{SubscribeID: 99999, Season: 1, Episode: 1},
			TMDBID:          88888,
			DownloadHash:    "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			Downloader:      "qb-main",
			TorrentTitle:    "Other.Show.S01E01",
			EncodedPriority: 500,
			CreatedAt:       sc.deps.NowFunc().UTC(),
			ExpiresAt:       sc.deps.NowFunc().UTC().Add(DefaultLeaseTTL),
		})

		if _, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", cands); err != nil {
			t.Fatalf("ExecuteSubscribeSearch 返回意外错误: %v", err)
		}
		if events := disp.snapshotEvents(); len(events) != 0 {
			t.Fatalf("跨作品 hash 冲突拦截前绝不可推新或取消旧种，实际调用序列=%v", events)
		}
		lease, ok := sc.getActiveLease(oldKey, sc.deps.NowFunc().UTC())
		if !ok || lease.DownloadHash != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
			t.Fatalf("冲突拦截后必须保留原旧租约，实际 ok=%v lease=%+v", ok, lease)
		}
	})
}

// TestA03_PreemptDispatchesNewBeforeCancelingOldAndPreservesLeaseOnCancelErr 验证 A-03：
// 1. 推新成功后才取消旧下载（顺序严格为 dispatch -> cancel:oldHash），并切换租约到 newHash；
// 2. CancelDownload 返回错误时绝不吞错删除/覆盖旧租约。
func TestA03_PreemptDispatchesNewBeforeCancelingOldAndPreservesLeaseOnCancelErr(t *testing.T) {
	ctx := context.Background()

	t.Run("先推新成功再删旧种", func(t *testing.T) {
		newHash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		disp := &a03OrderDispatcher{returnHash: newHash}
		sc, subID, oldKey, cands := setupA03PreemptTest(t, disp)

		if _, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", cands); err != nil {
			t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
		}
		events := disp.snapshotEvents()
		if len(events) != 2 || events[0] != "dispatch" || events[1] != "cancel:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
			t.Fatalf("期望严格顺序 [dispatch, cancel:oldHash]，实际=%v", events)
		}
		lease, ok := sc.getActiveLease(oldKey, sc.deps.NowFunc().UTC())
		if !ok || !strings.EqualFold(lease.DownloadHash, newHash) {
			t.Fatalf("抢占成功后租约应切换为新 hash=%s，实际 ok=%v lease=%+v", newHash, ok, lease)
		}
	})

	t.Run("CancelDownload失败严禁吞错删除旧租约", func(t *testing.T) {
		newHash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		disp := &a03OrderDispatcher{
			returnHash: newHash,
			cancelErr:  errors.New("qb remove failed: timeout"),
		}
		sc, subID, oldKey, cands := setupA03PreemptTest(t, disp)

		if _, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", cands); err != nil {
			t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
		}
		events := disp.snapshotEvents()
		if len(events) != 2 || events[0] != "dispatch" || events[1] != "cancel:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
			t.Fatalf("期望先推新再尝试取消旧种，实际=%v", events)
		}
		lease, ok := sc.getActiveLease(oldKey, sc.deps.NowFunc().UTC())
		if !ok || lease.DownloadHash != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
			t.Fatalf("CancelDownload 失败时严禁删除或覆写旧租约，实际 ok=%v lease=%+v", ok, lease)
		}
	})
}
