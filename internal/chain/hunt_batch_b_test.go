package chain

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

// TestHunt02_HoldForBestVersionAndBestVersionFullGating 验证 HUNT-02：
// - Part A：连载期（State=R, BestVersion=false, HoldForBestVersion=true, BestVersionFull=true）严禁放行已入库单集洗版，仅放行缺集；
// - Part B：完结待机态（State=H, BestVersion=false, HoldForBestVersion=true, BestVersionFull=true）严格拦截单集洗版、仅放行整季合集包且下传 BestVersion=true。
func TestHunt02_HoldForBestVersionAndBestVersionFullGating(t *testing.T) {
	ctx := context.Background()

	t.Run("PartA_OngoingHoldForBestBlocksSingleUpgradeAllowsMissing", func(t *testing.T) {
		disp := &issue191RecordingDispatcher{}
		sc, repo := issue191NewTestChain(t, disp)

		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:               "Nebula Drift",
			Year:               "2026",
			Type:               domain.MediaTypeTV,
			TMDBID:             941001,
			Season:             1,
			State:              SubscribeStateRunning,
			TotalEpisode:       6,
			StartEpisode:       1,
			LackEpisode:        1,
			CompletedEpisodes:  []int{1, 2, 3, 4, 5},
			EpisodePriority:    issue191EpisodePriorityMap(1, 5, 2000), // 低基线，若误开洗版会被高分单集抢占
			BestVersion:        false,
			HoldForBestVersion: true,
			BestVersionFull:    true,
			SkipLibraryCheck:   true,
		})
		if err != nil {
			t.Fatal(err)
		}

		s1 := 1
		e3 := 3
		e6 := 6
		cands := []indexer.SearchResultItem{
			issue191Cand(
				"Nebula.Drift.S01E03.2160p.BluRay.REMUX.HEVC.DV-TeamA",
				"aaaa000000000000000000000000000000000003",
				12,
				&domain.ParsedMedia{
					Type: domain.MediaTypeTV, Title: "Nebula Drift", Year: "2026",
					BeginSeason: &s1, BeginEpisode: &e3, EpisodeList: []int{3},
					ResourcePix: "2160p", ResourceType: "REMUX", ResourceEffect: "DV", VideoEncode: "HEVC",
				},
			),
			issue191Cand(
				"Nebula.Drift.S01E06.1080p.WEB-DL.H265-TeamB",
				"aaaa000000000000000000000000000000000006",
				2,
				&domain.ParsedMedia{
					Type: domain.MediaTypeTV, Title: "Nebula Drift", Year: "2026",
					BeginSeason: &s1, BeginEpisode: &e6, EpisodeList: []int{6},
					ResourcePix: "1080p", ResourceType: "WEB-DL", VideoEncode: "H265",
				},
			),
		}

		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", cands)
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
		}
		dispatched := disp.Snapshot()
		if len(dispatched) != 1 || dispatched[0].Title != cands[1].Torrent.Title {
			t.Fatalf("连载期 HoldForBest=true 只应放行缺集 E06、严禁放行已入库单集 E03 洗版，实际=%+v", dispatched)
		}
		recE3 := issue191CandidateByTitle(round, cands[0].Torrent.Title)
		if recE3 == nil || recE3.Outcome != "rejected_existing" {
			t.Fatalf("已入库单集 E03 在连载期应被 rejected_existing 拦截，实际=%+v", recE3)
		}
	})

	t.Run("PartB_HoldStateBestVersionFullBlocksSingleAllowsSeasonPack", func(t *testing.T) {
		disp := &issue191RecordingDispatcher{}
		sc, repo := issue191NewTestChain(t, disp)

		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:               "Nebula Drift",
			Year:               "2026",
			Type:               domain.MediaTypeTV,
			TMDBID:             941002,
			Season:             1,
			State:              SubscribeStateHold,
			TotalEpisode:       6,
			StartEpisode:       1,
			LackEpisode:        0,
			CompletedEpisodes:  []int{1, 2, 3, 4, 5, 6},
			EpisodePriority:    issue191EpisodePriorityMap(1, 6, 2000),
			BestVersion:        false,
			HoldForBestVersion: true,
			BestVersionFull:    true,
			SkipLibraryCheck:   true,
		})
		if err != nil {
			t.Fatal(err)
		}

		s1 := 1
		e3 := 3
		e1 := 1
		e6 := 6
		cands := []indexer.SearchResultItem{
			issue191Cand(
				"Nebula.Drift.S01E03.2160p.BluRay.REMUX.HEVC.DV-TeamA",
				"bbbb000000000000000000000000000000000003",
				12,
				&domain.ParsedMedia{
					Type: domain.MediaTypeTV, Title: "Nebula Drift", Year: "2026",
					BeginSeason: &s1, BeginEpisode: &e3, EpisodeList: []int{3},
					ResourcePix: "2160p", ResourceType: "REMUX", ResourceEffect: "DV", VideoEncode: "HEVC",
				},
			),
			issue191Cand(
				"Nebula.Drift.S01E01-E06.2160p.BluRay.REMUX.HEVC.DV-TeamPack",
				"bbbb000000000000000000000000000000000099",
				68,
				&domain.ParsedMedia{
					Type: domain.MediaTypeTV, Title: "Nebula Drift", Year: "2026",
					BeginSeason: &s1, BeginEpisode: &e1, EndEpisode: &e6, EpisodeList: []int{1, 2, 3, 4, 5, 6},
					ResourcePix: "2160p", ResourceType: "REMUX", ResourceEffect: "DV", VideoEncode: "HEVC",
				},
			),
		}

		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", cands)
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
		}
		dispatched := disp.Snapshot()
		if len(dispatched) != 1 || dispatched[0].Title != cands[1].Torrent.Title {
			t.Fatalf("State=H + BestVersionFull=true 应拦截单集 E03 并仅放行整季包，实际=%+v", dispatched)
		}
		if dispatched[0].Meta == nil || !dispatched[0].Meta.BestVersion || !dispatched[0].Meta.IsSeasonPack {
			t.Fatalf("State=H 整季包洗版应下传 BestVersion=true & IsSeasonPack=true，实际=%+v", dispatched[0].Meta)
		}
		recE3 := issue191CandidateByTitle(round, cands[0].Torrent.Title)
		if recE3 == nil || recE3.Outcome != "rejected_existing" {
			t.Fatalf("State=H + BestVersionFull=true 单集 E03 应被 rejected_existing 拦截，实际=%+v", recE3)
		}
	})
}

// hunt03InspectableDispatcher 既记录派发又实现 subscribeTorrentInspector，用于模拟未核验整包经 .torrent 预检后降级为部分多集包。
type hunt03InspectableDispatcher struct {
	issue191RecordingDispatcher
	inspectByHash map[string]*torrentPackInspectResult
}

func (d *hunt03InspectableDispatcher) InspectTVTorrent(_ context.Context, _ *SubscribeRecord, tor domain.TorrentInfo) (*torrentPackInspectResult, error) {
	if res, ok := d.inspectByHash[strings.ToLower(strings.TrimSpace(tor.InfoHash))]; ok {
		return res, nil
	}
	return &torrentPackInspectResult{}, nil
}

// hunt03CustomFilter 按标题显式分配档位与 L3 分数，精准构造同档分差与跨档分差。
type hunt03CustomFilter struct {
	byTitle map[string]*domain.FilterDecision
}

func (f hunt03CustomFilter) Evaluate(_ context.Context, _ string, _ *domain.ParsedMedia, tor *domain.TorrentInfo) (*domain.FilterDecision, error) {
	if tor != nil {
		if dec, ok := f.byTitle[tor.Title]; ok {
			cp := *dec
			return &cp, nil
		}
	}
	return &domain.FilterDecision{Passed: true, TierIndex: 0, TierCount: 2, L3Score: 50, EncodedPriority: 2550}, nil
}

// TestHunt03_DemotedPartialPackActionableEpisodesDedupAndFold 验证 HUNT-03：
// - Case 1：同档高分单集 E07 vs 降级低分包 [1,2,3,7]（1,2,3 已入库，仅 E07 为 actionable）→ 只派高分单集 E07，绝不被低分包反向折叠淘汰；
// - Case 2：跨档 Tier 0 单集 E07 vs Tier 1 降级包 [1,2,3,7] → 仅派 Tier 0 单集 E07，绝不重复双下。
func TestHunt03_DemotedPartialPackActionableEpisodesDedupAndFold(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, name string, singleDec, packDec *domain.FilterDecision) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			singleHash := "cccc000000000000000000000000000000000007"
			packHash := "cccc000000000000000000000000000000000099"
			singleTitle := "Orbit.Chronicle.S01E07.1080p.WEB-DL.H265-TopGrp"
			packTitle := "Orbit.Chronicle.S01.1080p.WEB-DL.H265-LowGrp"

			disp := &hunt03InspectableDispatcher{
				inspectByHash: map[string]*torrentPackInspectResult{
					packHash: {
						Episodes:  []int{1, 2, 3, 7},
						Inspected: true,
					},
				},
			}
			repo := newMockSubRepo()
			sc := NewSubscribeChain(SubscribeChainDeps{
				Repo:       repo,
				Dispatcher: disp,
				Filter: hunt03CustomFilter{
					byTitle: map[string]*domain.FilterDecision{
						singleTitle: singleDec,
						packTitle:   packDec,
					},
				},
				Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
			})

			subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
				Name:              "Orbit Chronicle",
				Year:              "2026",
				Type:              domain.MediaTypeTV,
				TMDBID:            942001,
				Season:            1,
				State:             SubscribeStateRunning,
				TotalEpisode:      12,
				StartEpisode:      1,
				LackEpisode:       6,
				CompletedEpisodes: []int{1, 2, 3, 4, 5, 6},
				BestVersion:       false,
				SkipLibraryCheck:  true,
			})
			if err != nil {
				t.Fatal(err)
			}

			s1 := 1
			e7 := 7
			cands := []indexer.SearchResultItem{
				{
					Torrent: domain.TorrentInfo{
						SiteName:   "ExampleTracker",
						SiteDomain: "example.com",
						Title:      singleTitle,
						InfoHash:   singleHash,
						Seeders:    40,
						Size:       2 * 1024 * 1024 * 1024,
					},
					Parsed: &domain.ParsedMedia{
						Type: domain.MediaTypeTV, Title: "Orbit Chronicle", Year: "2026",
						BeginSeason: &s1, BeginEpisode: &e7, EpisodeList: []int{7},
						ResourcePix: "1080p", ResourceType: "WEB-DL",
					},
				},
				{
					Torrent: domain.TorrentInfo{
						SiteName:   "ExampleTracker",
						SiteDomain: "example.com",
						Title:      packTitle,
						InfoHash:   packHash,
						Seeders:    80,
						Size:       24 * 1024 * 1024 * 1024,
					},
					Parsed: &domain.ParsedMedia{
						Type: domain.MediaTypeTV, Title: "Orbit Chronicle", Year: "2026",
						BeginSeason: &s1,
						ResourcePix: "1080p", ResourceType: "WEB-DL",
					},
				},
			}

			round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", cands)
			if err != nil {
				t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
			}
			dispatched := disp.Snapshot()
			if len(dispatched) != 1 {
				t.Fatalf("期望仅派发 1 个高分单集 E07，实际派发 %d 个: %+v", len(dispatched), dispatched)
			}
			if dispatched[0].Title != singleTitle {
				t.Fatalf("期望派发高分单集 %q，实际派发 %q", singleTitle, dispatched[0].Title)
			}
			recPack := issue191CandidateByTitle(round, packTitle)
			if recPack == nil || recPack.Outcome != "rejected_inflight" {
				t.Fatalf("降级包有效集仅含已被高分单集覆盖的 E07，应记为 rejected_inflight，实际=%+v", recPack)
			}
		})
	}

	runCase(
		t,
		"Case1_SameTierHighScoreSingleBeatsDemotedLowScorePack",
		&domain.FilterDecision{Passed: true, TierName: "T0", TierIndex: 0, TierCount: 2, L3Score: 90, EncodedPriority: 4090},
		&domain.FilterDecision{Passed: true, TierName: "T0", TierIndex: 0, TierCount: 2, L3Score: 50, EncodedPriority: 4050},
	)
	runCase(
		t,
		"Case2_CrossTier0SingleBeatsTier1DemotedPackNoDoubleDownload",
		&domain.FilterDecision{Passed: true, TierName: "T0", TierIndex: 0, TierCount: 2, L3Score: 80, EncodedPriority: 4080},
		&domain.FilterDecision{Passed: true, TierName: "T1", TierIndex: 1, TierCount: 2, L3Score: 80, EncodedPriority: 2080},
	)
}

type hunt04FailClosedDriver struct {
	mu             sync.Mutex
	returnedHash   string
	listErr        error
	listItems      []downloader.TorrentItem
	setTagCalls    int
	removeTagCalls int
	wantedCalls    int
	startCalls     int
}

func (d *hunt04FailClosedDriver) Name() string                         { return "shared-qb" }
func (d *hunt04FailClosedDriver) Type() string                         { return downloader.TypeQBittorrent }
func (d *hunt04FailClosedDriver) Ping(context.Context) (string, error) { return "5.0", nil }
func (d *hunt04FailClosedDriver) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.listErr != nil {
		return nil, d.listErr
	}
	return append([]downloader.TorrentItem(nil), d.listItems...), nil
}
func (d *hunt04FailClosedDriver) AddTorrent(context.Context, downloader.AddOptions) (*downloader.AddResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return &downloader.AddResult{
		Hash:          d.returnedHash,
		Name:          "Shared.Foreign.Title",
		AlreadyExists: true,
	}, nil
}
func (d *hunt04FailClosedDriver) StartTorrents(context.Context, []string) error {
	d.mu.Lock()
	d.startCalls++
	d.mu.Unlock()
	return nil
}
func (d *hunt04FailClosedDriver) StopTorrents(context.Context, []string) error { return nil }
func (d *hunt04FailClosedDriver) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *hunt04FailClosedDriver) SetTorrentTags(context.Context, []string, []string, bool) error {
	d.mu.Lock()
	d.setTagCalls++
	d.mu.Unlock()
	return nil
}
func (d *hunt04FailClosedDriver) RemoveTorrentTags(context.Context, []string, []string) error {
	d.mu.Lock()
	d.removeTagCalls++
	d.mu.Unlock()
	return nil
}
func (d *hunt04FailClosedDriver) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *hunt04FailClosedDriver) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *hunt04FailClosedDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *hunt04FailClosedDriver) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return []downloader.TorrentFile{
		{Index: 0, Name: "Show.S01E01.mkv", Size: 1024, Wanted: false, Priority: 0},
	}, nil
}
func (d *hunt04FailClosedDriver) SetWantedFiles(context.Context, string, []int, []int) error {
	d.mu.Lock()
	d.wantedCalls++
	d.mu.Unlock()
	return nil
}
func (d *hunt04FailClosedDriver) Reannounce(context.Context, []string) error { return nil }

// TestHunt04_L2AdapterPostAddOwnershipFailClosed 验证 HUNT-04：
// 共享下载器 Post-Add 返回 AlreadyExists=true 时，若 ListTorrents 报错 500 或返回空列表未命中，
// 必须严格 Fail-Closed 返回明确错误，严禁调用 SetTorrentTags / RemoveTorrentTags / SetWantedFiles / StartTorrents / 写 downloadhistory。
func TestHunt04_L2AdapterPostAddOwnershipFailClosed(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name    string
		listErr error
	}{
		{name: "ListTorrents返回500错误", listErr: errors.New("http 500 internal server error")},
		{name: "ListTorrents返回空列表未命中", listErr: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "hunt04.db")})
			if err != nil {
				t.Fatalf("打开测试库失败: %v", err)
			}
			defer database.Close()

			const targetHash = "dddd111122223333444455556666777788889999"
			drv := &hunt04FailClosedDriver{
				returnedHash: targetHash,
				listErr:      tc.listErr,
			}
			mgr := downloader.NewMultiManager(nil)
			mgr.SetRequiredTags([]string{"MP-NEO"})
			mgr.RegisterDriver(downloader.InstanceConfig{
				Name:    "shared-qb",
				Type:    downloader.TypeQBittorrent,
				Default: true,
				Enabled: true,
			}, drv)

			adapter := NewDownloaderDispatcherAdapter(mgr).WithHistoryDB(database)
			sub := &SubscribeRecord{
				ID:       404,
				Name:     "Shared Show",
				Type:     domain.MediaTypeTV,
				TMDBID:   943001,
				Season:   1,
				SavePath: "/downloads/neo/tv",
			}
			dispatchCtx := WithSubscribeDispatchMeta(ctx, SubscribeDispatchMeta{
				Episodes:   []int{1},
				MissingSet: map[int]bool{1: true},
			})

			gotHash, derr := adapter.DispatchDownload(dispatchCtx, sub, domain.TorrentInfo{
				Title:     "Shared.Show.S01E01.1080p",
				Enclosure: "ftp://example.invalid/remote.torrent",
			}, "v1")
			if derr == nil {
				t.Fatalf("Post-Add 归属查询失败/未命中必须 Fail-Closed 返回错误，实际 hash=%q err=nil", gotHash)
			}
			if errors.Is(derr, ErrTorrentAlreadyInDownloader) {
				t.Fatalf("不可将归属未核验错误伪装为可建租约的 ErrTorrentAlreadyInDownloader，实际=%v", derr)
			}

			drv.mu.Lock()
			setTags, rmTags, wanted, starts := drv.setTagCalls, drv.removeTagCalls, drv.wantedCalls, drv.startCalls
			drv.mu.Unlock()
			if setTags != 0 || rmTags != 0 || wanted != 0 || starts != 0 {
				t.Fatalf("Fail-Closed 后严禁执行任何写操作，实际 setTag=%d rmTag=%d wanted=%d start=%d", setTags, rmTags, wanted, starts)
			}
			if hist, _ := database.GetDownloadHistoryByHashes(ctx, []string{targetHash}); len(hist) != 0 {
				t.Fatalf("Fail-Closed 后严禁写入 downloadhistory，实际=%+v", hist)
			}
		})
	}
}
