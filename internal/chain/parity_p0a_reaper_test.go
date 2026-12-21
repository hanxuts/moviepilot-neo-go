package chain

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

type stubReaperDriver struct {
	items []downloader.TorrentItem
}

func (s *stubReaperDriver) Type() string { return downloader.TypeQBittorrent }
func (s *stubReaperDriver) Name() string { return "qb-reaper-test" }
func (s *stubReaperDriver) Ping(context.Context) (string, error) {
	return "5.0.0", nil
}
func (s *stubReaperDriver) AddTorrent(context.Context, downloader.AddOptions) (*downloader.AddResult, error) {
	return &downloader.AddResult{}, nil
}
func (s *stubReaperDriver) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return append([]downloader.TorrentItem(nil), s.items...), nil
}
func (s *stubReaperDriver) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (s *stubReaperDriver) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (s *stubReaperDriver) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (s *stubReaperDriver) StopTorrents(context.Context, []string) error  { return nil }
func (s *stubReaperDriver) StartTorrents(context.Context, []string) error { return nil }
func (s *stubReaperDriver) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (s *stubReaperDriver) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (s *stubReaperDriver) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (s *stubReaperDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (s *stubReaperDriver) Reannounce(context.Context, []string) error { return nil }

type reaperSpyDispatcher struct {
	mu        sync.Mutex
	active    []StalledDownloadItem
	cancelErr map[string]error
	canceled  []string
}

func (d *reaperSpyDispatcher) DispatchDownload(context.Context, *SubscribeRecord, domain.TorrentInfo, string) (string, error) {
	return "", nil
}

func (d *reaperSpyDispatcher) CancelDownload(_ context.Context, _, downloadHash string, _ bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.cancelErr[downloadHash]; err != nil {
		return err
	}
	d.canceled = append(d.canceled, downloadHash)
	return nil
}

func (d *reaperSpyDispatcher) ListActiveDownloads(_ context.Context) ([]StalledDownloadItem, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]StalledDownloadItem(nil), d.active...), nil
}

func TestDownloaderDispatcherAdapter_ListActiveDownloadsSkipsPaused(t *testing.T) {
	now := time.Now().UTC()
	mgr := downloader.NewMultiManager(nil)
	drv := &stubReaperDriver{
		items: []downloader.TorrentItem{
			{Hash: "1111111111111111111111111111111111111111", Name: "PausedFlag", Progress: 0, AddedOn: now.Add(-8 * time.Hour).Unix(), State: "pausedDL", IsPaused: true},
			{Hash: "2222222222222222222222222222222222222222", Name: "QB5Stopped", Progress: 0, AddedOn: now.Add(-8 * time.Hour).Unix(), State: "stoppedDL", IsPaused: false},
			{Hash: "3333333333333333333333333333333333333333", Name: "Completed", Progress: 100, AddedOn: now.Add(-8 * time.Hour).Unix(), State: "uploading", IsCompleted: true},
			{Hash: "4444444444444444444444444444444444444444", Name: "ActiveStalled", Progress: 0, AddedOn: now.Add(-8 * time.Hour).Unix(), State: "stalledDL", IsPaused: false},
		},
	}
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-reaper-test", Type: downloader.TypeQBittorrent, Enabled: true}, drv)

	adapter := NewDownloaderDispatcherAdapter(mgr)
	got, err := adapter.ListActiveDownloads(context.Background())
	if err != nil {
		t.Fatalf("ListActiveDownloads 失败: %v", err)
	}
	if len(got) != 1 || got[0].DownloadHash != "4444444444444444444444444444444444444444" {
		t.Fatalf("ListActiveDownloads 应过滤已暂停与已完成任务，仅保留活跃死种，实际=%+v", got)
	}
}

func TestReapStalledDownloads_SkipsPausedAndGuardsCancelFailure(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	repo := newMockSubRepo()
	disp := &reaperSpyDispatcher{
		cancelErr: map[string]error{},
	}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:             repo,
		Dispatcher:       disp,
		NowFunc:          func() time.Time { return now },
		StalledThreshold: 6 * time.Hour,
	})

	pausedHash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	pausedStateHash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	failCancelHash := "cccccccccccccccccccccccccccccccccccccccc"
	realStalledHash := "dddddddddddddddddddddddddddddddddddddddd"

	// 预先为 4 个种子注册在途租约，验证只有成功取消的非暂停死种才会释放租约并写拉黑
	for idx, h := range []string{pausedHash, pausedStateHash, failCancelHash, realStalledHash} {
		ep := idx + 1
		sc.SeedInFlightLease(InFlightEpisodeLease{
			Key:          EpisodeLeaseKey{SubscribeID: 100, Season: 1, Episode: ep},
			DownloadHash: h,
			Fingerprint:  "fp_" + h[:8],
			CreatedAt:    now.Add(-8 * time.Hour),
			ExpiresAt:    now.Add(16 * time.Hour),
		})
	}

	disp.cancelErr[failCancelHash] = errors.New("downloader offline: connection refused")
	disp.active = []StalledDownloadItem{
		{
			Downloader:   "qb-1",
			DownloadHash: pausedHash,
			Title:        "Manual Paused By Flag",
			Progress:     0,
			AddedAt:      now.Add(-8 * time.Hour),
			State:        "downloading",
			IsPaused:     true,
		},
		{
			Downloader:   "qb-1",
			DownloadHash: pausedStateHash,
			Title:        "Manual Stopped QB5",
			Progress:     0,
			AddedAt:      now.Add(-9 * time.Hour),
			State:        "stoppedDL",
			IsPaused:     false,
		},
		{
			Downloader:   "qb-1",
			DownloadHash: failCancelHash,
			Title:        "Cancel Error Torrent",
			Progress:     0,
			AddedAt:      now.Add(-8 * time.Hour),
			State:        "stalledDL",
			IsPaused:     false,
		},
		{
			Downloader:   "qb-1",
			DownloadHash: realStalledHash,
			Title:        "Real Dead Torrent",
			Progress:     0,
			AddedAt:      now.Add(-8 * time.Hour),
			State:        "stalledDL",
			IsPaused:     false,
		},
	}

	reaped, err := sc.ReapStalledDownloads(ctx)
	if err != nil {
		t.Fatalf("ReapStalledDownloads 返回意外错误: %v", err)
	}
	if len(reaped) != 1 || reaped[0] != realStalledHash {
		t.Fatalf("应仅收割 1 个正常非暂停超时死种，实际=%v", reaped)
	}
	if len(disp.canceled) != 1 || disp.canceled[0] != realStalledHash {
		t.Fatalf("CancelDownload 仅应成功执行于正常死种，实际=%v", disp.canceled)
	}

	// 验证手动暂停的两个种子 + 删种失败的种子：租约仍存在且未进入拉黑表
	for idx, h := range []string{pausedHash, pausedStateHash, failCancelHash} {
		ep := idx + 1
		if _, hasLease := sc.getActiveLease(EpisodeLeaseKey{SubscribeID: 100, Season: 1, Episode: ep}, now); !hasLease {
			t.Fatalf("种子 %s 的在途租约绝不可被释放", h)
		}
		if cooled, _ := repo.IsDownloadBlacklisted(ctx, h, now); cooled {
			t.Fatalf("种子 %s 绝不可被写入拉黑冷却表", h)
		}
		if cooled, _ := repo.IsDownloadBlacklisted(ctx, "fp_"+h[:8], now); cooled {
			t.Fatalf("种子指纹 fp_%s 绝不可被写入拉黑冷却表", h[:8])
		}
	}

	// 验证正常死种：租约已释放且 hash 与指纹均已写入拉黑表
	if _, hasLease := sc.getActiveLease(EpisodeLeaseKey{SubscribeID: 100, Season: 1, Episode: 4}, now); hasLease {
		t.Fatalf("正常死种 %s 的租约应已释放", realStalledHash)
	}
	if cooled, _ := repo.IsDownloadBlacklisted(ctx, realStalledHash, now); !cooled {
		t.Fatalf("正常死种 %s 应已写入拉黑冷却表", realStalledHash)
	}
	if cooled, _ := repo.IsDownloadBlacklisted(ctx, "fp_"+realStalledHash[:8], now); !cooled {
		t.Fatalf("正常死种指纹应已写入拉黑冷却表")
	}

	// 下载器恢复后，原本删种失败的死种下次巡检可成功收割
	delete(disp.cancelErr, failCancelHash)
	disp.active = disp.active[:3] // 移除已收割项
	reaped2, err := sc.ReapStalledDownloads(ctx)
	if err != nil {
		t.Fatalf("二次巡检失败: %v", err)
	}
	if len(reaped2) != 1 || reaped2[0] != failCancelHash {
		t.Fatalf("下载器恢复后应成功收割原失败死种，实际=%v", reaped2)
	}
}
