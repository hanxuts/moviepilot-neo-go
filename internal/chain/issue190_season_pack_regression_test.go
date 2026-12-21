package chain

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func issue190Range(start, end int) []int {
	if end < start {
		return nil
	}
	out := make([]int, 0, end-start+1)
	for i := start; i <= end; i++ {
		out = append(out, i)
	}
	return out
}

func issue190BuildSeasonTorrent(rootName, showPrefix string, season, startEp, endEp int) ([]byte, []downloader.TorrentFile) {
	files := make([]struct {
		pathParts []string
		length    int64
	}, 0, endEp-startEp+1)
	dlFiles := make([]downloader.TorrentFile, 0, endEp-startEp+1)
	idx := 0
	for ep := startEp; ep <= endEp; ep++ {
		fname := fmt.Sprintf("%s.S%02dE%02d.1080p.WEB-DL.mkv", showPrefix, season, ep)
		const size int64 = 500 * 1024 * 1024
		files = append(files, struct {
			pathParts []string
			length    int64
		}{
			pathParts: []string{fname},
			length:    size,
		})
		dlFiles = append(dlFiles, downloader.TorrentFile{
			Index:  idx,
			Name:   rootName + "/" + fname,
			Size:   size,
			Wanted: true,
		})
		idx++
	}
	return buildTestMultiFileTorrent(rootName, files), dlFiles
}

// issue190StubFilter 简单的三层打分器：2160p/REMUX 优先于 1080p/WEB-DL，用于稳定验证排序与洗版基线比对。
type issue190StubFilter struct{}

func (issue190StubFilter) Evaluate(_ context.Context, _ string, parsed *domain.ParsedMedia, _ *domain.TorrentInfo) (*domain.FilterDecision, error) {
	pix := ""
	rtype := ""
	if parsed != nil {
		pix = strings.ToLower(strings.TrimSpace(parsed.ResourcePix))
		rtype = strings.ToLower(strings.TrimSpace(parsed.ResourceType))
	}
	switch {
	case strings.Contains(pix, "2160") || strings.Contains(rtype, "remux"):
		return &domain.FilterDecision{
			Passed:          true,
			TierName:        "4K REMUX",
			TierIndex:       0,
			TierCount:       2,
			L3Score:         90,
			EncodedPriority: 4090,
		}, nil
	default:
		return &domain.FilterDecision{
			Passed:          true,
			TierName:        "1080p WEB-DL",
			TierIndex:       1,
			TierCount:       2,
			L3Score:         50,
			EncodedPriority: 2050,
		}, nil
	}
}

// issue190RecordingDriver 支持记录多次 AddTorrent 与各 hash 的文件列表/选集调用。
type issue190RecordingDriver struct {
	mu           sync.Mutex
	addOpts      []downloader.AddOptions
	filesByHash  map[string][]downloader.TorrentFile
	defaultFiles []downloader.TorrentFile
	wantedByHash map[string][]struct{ wanted, unwanted []int }
	started      []string
	nextSeq      int
}

func newIssue190RecordingDriver() *issue190RecordingDriver {
	return &issue190RecordingDriver{
		filesByHash:  make(map[string][]downloader.TorrentFile),
		wantedByHash: make(map[string][]struct{ wanted, unwanted []int }),
	}
}

func (d *issue190RecordingDriver) Name() string                         { return "qb" }
func (d *issue190RecordingDriver) Type() string                         { return downloader.TypeQBittorrent }
func (d *issue190RecordingDriver) Ping(context.Context) (string, error) { return "5.0", nil }
func (d *issue190RecordingDriver) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return nil, nil
}
func (d *issue190RecordingDriver) AddTorrent(_ context.Context, opts downloader.AddOptions) (*downloader.AddResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.addOpts = append(d.addOpts, opts)
	d.nextSeq++
	h := ""
	if len(opts.TorrentBytes) > 0 {
		if hashes, err := downloader.ExtractInfoHashes(opts.TorrentBytes, ""); err == nil {
			h = strings.ToLower(strings.TrimSpace(hashes.Primary()))
		}
	}
	if h == "" {
		h = fmt.Sprintf("%040d", d.nextSeq)
	}
	return &downloader.AddResult{Hash: h, Name: opts.FileName}, nil
}
func (d *issue190RecordingDriver) StartTorrents(_ context.Context, hashes []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.started = append(d.started, hashes...)
	return nil
}
func (d *issue190RecordingDriver) StopTorrents(context.Context, []string) error { return nil }
func (d *issue190RecordingDriver) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *issue190RecordingDriver) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (d *issue190RecordingDriver) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *issue190RecordingDriver) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *issue190RecordingDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *issue190RecordingDriver) GetTorrentFiles(_ context.Context, hash string) ([]downloader.TorrentFile, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if fs, ok := d.filesByHash[strings.ToLower(strings.TrimSpace(hash))]; ok {
		return fs, nil
	}
	return d.defaultFiles, nil
}
func (d *issue190RecordingDriver) SetWantedFiles(_ context.Context, hash string, wantedIDs []int, unwantedIDs []int) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	key := strings.ToLower(strings.TrimSpace(hash))
	d.wantedByHash[key] = append(d.wantedByHash[key], struct{ wanted, unwanted []int }{
		wanted:   append([]int(nil), wantedIDs...),
		unwanted: append([]int(nil), unwantedIDs...),
	})
	return nil
}
func (d *issue190RecordingDriver) Reannounce(context.Context, []string) error { return nil }

func issue190LeaseEpisodes(leases []InFlightEpisodeLease) []int {
	eps := make([]int, 0, len(leases))
	for _, l := range leases {
		eps = append(eps, l.Key.Episode)
	}
	sort.Ints(eps)
	return eps
}

// 场景 1：Issue #190 完整端到端复现
// TMDB S01 total=121, start=109，已有 E01-E108，缺 E109-E121；
// 候选含裸 S01 Complete（真实 .torrent 仅含 E01-E26）+ S01E109..E111 正确单集。
func TestIssue190_Scene1_EndToEndFakeSeasonPackRejectedWithoutFoldingSingles(t *testing.T) {
	ctx := context.Background()
	eng := metainfo.NewEngine(metainfo.ParseOptions{})

	fakePackBytes, _ := issue190BuildSeasonTorrent("Example.Chronicle.S01.Complete", "Example.Chronicle", 1, 1, 26)
	ep109Bytes, _ := issue190BuildSeasonTorrent("Example.Chronicle.S01E109", "Example.Chronicle", 1, 109, 109)
	ep110Bytes, _ := issue190BuildSeasonTorrent("Example.Chronicle.S01E110", "Example.Chronicle", 1, 110, 110)
	ep111Bytes, _ := issue190BuildSeasonTorrent("Example.Chronicle.S01E111", "Example.Chronicle", 1, 111, 111)

	var fakePackFetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-bittorrent")
		switch r.URL.Path {
		case "/pack-fake.torrent":
			fakePackFetches.Add(1)
			_, _ = w.Write(fakePackBytes)
		case "/e109.torrent":
			_, _ = w.Write(ep109Bytes)
		case "/e110.torrent":
			_, _ = w.Write(ep110Bytes)
		case "/e111.torrent":
			_, _ = w.Write(ep111Bytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	drv := newIssue190RecordingDriver()
	mgr := downloader.NewMultiManager(nil)
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)
	adapter := NewDownloaderDispatcherAdapter(mgr).WithRecognizer(eng).WithHTTPClient(srv.Client())

	repo := newMockSubRepo()
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:              "示例长篇连载剧",
		Year:              "2023",
		Type:              domain.MediaTypeTV,
		TMDBID:            990190,
		Season:            1,
		TotalEpisode:      121,
		StartEpisode:      109,
		CompletedEpisodes: issue190Range(1, 108),
		MissingEpisodes:   map[string][]int{"1": issue190Range(109, 121)},
		LackEpisode:       13,
		State:             SubscribeStateRunning,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe failed: %v", err)
	}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Dispatcher: adapter,
		Recognizer: eng,
		Filter:     issue190StubFilter{},
	})

	cands := []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				SiteName:   "ExampleTracker",
				SiteDomain: "example.com",
				Title:      "Example.Chronicle.S01.Complete.1080p.WEB-DL.H264",
				Enclosure:  srv.URL + "/pack-fake.torrent",
				PageURL:    "https://example.com/details.php?id=1000",
				Size:       30 * 1024 * 1024 * 1024, // 30 GB（均集 253 MiB >= 40 MiB，通过体积护栏，交由折叠前预检）
				Seeders:    120,
			},
		},
		{
			Torrent: domain.TorrentInfo{
				SiteName:   "ExampleTracker",
				SiteDomain: "example.com",
				Title:      "Example.Chronicle.S01E109.1080p.WEB-DL.H264",
				Enclosure:  srv.URL + "/e109.torrent",
				PageURL:    "https://example.com/details.php?id=1109",
				Size:       1200 * 1024 * 1024,
				Seeders:    50,
			},
		},
		{
			Torrent: domain.TorrentInfo{
				SiteName:   "ExampleTracker",
				SiteDomain: "example.com",
				Title:      "Example.Chronicle.S01E110.1080p.WEB-DL.H264",
				Enclosure:  srv.URL + "/e110.torrent",
				PageURL:    "https://example.com/details.php?id=1110",
				Size:       1200 * 1024 * 1024,
				Seeders:    45,
			},
		},
		{
			Torrent: domain.TorrentInfo{
				SiteName:   "ExampleTracker",
				SiteDomain: "example.com",
				Title:      "Example.Chronicle.S01E111.1080p.WEB-DL.H264",
				Enclosure:  srv.URL + "/e111.torrent",
				PageURL:    "https://example.com/details.php?id=1111",
				Size:       1200 * 1024 * 1024,
				Seeders:    40,
			},
		},
	}

	round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", cands)
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
	}
	if round.SeasonPackUsed {
		t.Fatalf("假整包被拒收后 SeasonPackUsed 不应为 true: %+v", round)
	}
	if round.FoldedBySeasonPack != 0 {
		t.Fatalf("同轮正确单集绝不可被假整包折叠，实际 FoldedBySeasonPack=%d", round.FoldedBySeasonPack)
	}
	if round.SelectedCount != 3 || round.CoveredExisting != 1 {
		t.Fatalf("期望 SelectedCount=3 CoveredExisting=1，实际 %+v", round)
	}
	sum := round.SelectedCount + round.FoldedBySeasonPack + round.RejectedL1Count + round.RejectedBlacklist + round.CoveredInFlight + round.CoveredExisting + round.DeltaInsufficient
	if sum != round.TotalFound {
		t.Fatalf("决策计数守恒校验失败: sum=%d total=%d round=%+v", sum, round.TotalFound, round)
	}
	if got := fakePackFetches.Load(); got != 1 {
		t.Fatalf("假整包 .torrent 应仅预拉 1 次，实际拉取 %d 次", got)
	}
	if len(drv.addOpts) != 3 {
		t.Fatalf("下载器应收到 3 条正确单集，实际 %d 条", len(drv.addOpts))
	}
	leaseEps := issue190LeaseEpisodes(sc.ActiveLeasesSnapshot())
	if !reflect.DeepEqual(leaseEps, []int{109, 110, 111}) {
		t.Fatalf("在途租约应仅建在 [109 110 111]，实际 %v", leaseEps)
	}

	// 验证决策卡记录了假整包的真实集号与「与订阅缺集无交集」原因
	foundFakeRec := false
	for _, rec := range round.Candidates {
		if strings.Contains(rec.Title, "Complete") {
			foundFakeRec = true
			if rec.Outcome != "rejected_existing" {
				t.Fatalf("假整包应记为 rejected_existing，实际 %s", rec.Outcome)
			}
			if !strings.Contains(rec.Reason, "E01-E26") || !strings.Contains(rec.Reason, "无交集") {
				t.Fatalf("假整包淘汰原因应含真实集号 E01-E26 与无交集说明，实际 %q", rec.Reason)
			}
		}
	}
	if !foundFakeRec {
		t.Fatalf("未在决策记录中找到假整包候选: %+v", round.Candidates)
	}
}

// 场景 2：高风险 Magnet Fail-Closed
// Start=109, Total=121 下遇到 magnet: 链接的裸 S01 Complete -> Fail-Closed 拒收且不折叠正确单集 S01E109。
func TestIssue190_Scene2_HighRiskMagnetFailClosedPreservesSingles(t *testing.T) {
	ctx := context.Background()
	eng := metainfo.NewEngine(metainfo.ParseOptions{})

	ep109Bytes, _ := issue190BuildSeasonTorrent("Example.Chronicle.S01E109", "Example.Chronicle", 1, 109, 109)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(ep109Bytes)
	}))
	defer srv.Close()

	drv := newIssue190RecordingDriver()
	mgr := downloader.NewMultiManager(nil)
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)
	adapter := NewDownloaderDispatcherAdapter(mgr).WithRecognizer(eng).WithHTTPClient(srv.Client())

	repo := newMockSubRepo()
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:              "示例长篇连载剧",
		Year:              "2023",
		Type:              domain.MediaTypeTV,
		TMDBID:            990191,
		Season:            1,
		TotalEpisode:      121,
		StartEpisode:      109,
		CompletedEpisodes: issue190Range(1, 108),
		MissingEpisodes:   map[string][]int{"1": issue190Range(109, 121)},
		LackEpisode:       13,
		State:             SubscribeStateRunning,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe failed: %v", err)
	}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Dispatcher: adapter,
		Recognizer: eng,
		Filter:     issue190StubFilter{},
	})

	cands := []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				SiteName:   "ExampleTracker",
				SiteDomain: "example.com",
				Title:      "Example.Chronicle.S01.Complete.1080p.WEB-DL.H264",
				Enclosure:  "magnet:?xt=urn:btih:111122223333444455556666777788889999aaaa",
				PageURL:    "https://example.com/details.php?id=2000",
				Size:       32 * 1024 * 1024 * 1024,
				Seeders:    100,
			},
		},
		{
			Torrent: domain.TorrentInfo{
				SiteName:   "ExampleTracker",
				SiteDomain: "example.com",
				Title:      "Example.Chronicle.S01E109.1080p.WEB-DL.H264",
				Enclosure:  srv.URL + "/e109.torrent",
				PageURL:    "https://example.com/details.php?id=2109",
				Size:       1200 * 1024 * 1024,
				Seeders:    30,
			},
		},
	}

	round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", cands)
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
	}
	if round.SeasonPackUsed || round.FoldedBySeasonPack != 0 || round.SelectedCount != 1 || round.CoveredExisting != 1 {
		t.Fatalf("高风险 magnet 整包应 Fail-Closed 拒收并保留单集，实际 %+v", round)
	}
	if len(drv.addOpts) != 1 || !strings.Contains(drv.addOpts[0].FileName, "S01E109") {
		t.Fatalf("下载器应仅收到正确单集 S01E109，实际 addOpts=%+v", drv.addOpts)
	}
	if leaseEps := issue190LeaseEpisodes(sc.ActiveLeasesSnapshot()); !reflect.DeepEqual(leaseEps, []int{109}) {
		t.Fatalf("在途租约应仅含 [109]，实际 %v", leaseEps)
	}
}

// 场景 3：BestVersion=true + 缺 E109-E121 两类对照验证
// A) StartEpisode=109 + CompletedSet[1..108] + BestVersion=true（AC-2b 真机复现）：
//    即使高分 S01 Complete（实含 E01-E26）高于已入库基线，也必须被起播集护栏拦截（绝不推入下载器），同轮 S01E111 正常推送；
//    同时验证 DispatchDownload 二道防线在 BestVersion=true 下亦拦截全部 < StartEpisode 的种子。
// B) StartEpisode=1 + CompletedSet[1..108] + 缺 E109-E121 + BestVersion=true：
//    实含 E01-E26 的 S01 Complete 降级为 isPack=false，BestVersionFull=true 直接拒绝；
//    普通 BestVersion=true 低分返回 rejected_delta，高分仅按 E01-E26 独立走洗版且绝不折叠 E109-E121、绝不占 E109-E121 租约。
func TestIssue190_Scene3_BestVersionWithMissingEpisodes(t *testing.T) {
	ctx := context.Background()
	eng := metainfo.NewEngine(metainfo.ParseOptions{})

	fakePackBytes, _ := issue190BuildSeasonTorrent("Example.Chronicle.S01.Complete", "Example.Chronicle", 1, 1, 26)
	ep109Bytes, _ := issue190BuildSeasonTorrent("Example.Chronicle.S01E109", "Example.Chronicle", 1, 109, 109)
	ep111Bytes, _ := issue190BuildSeasonTorrent("Example.Chronicle.S01E111", "Example.Chronicle", 1, 111, 111)

	makeServer := func(packFetches *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			switch r.URL.Path {
			case "/pack-fake.torrent":
				packFetches.Add(1)
				_, _ = w.Write(fakePackBytes)
			case "/e109.torrent":
				_, _ = w.Write(ep109Bytes)
			case "/e111.torrent":
				_, _ = w.Write(ep111Bytes)
			default:
				http.NotFound(w, r)
			}
		}))
	}

	// 3A: StartEpisode=109 + CompletedSet[1..108] + BestVersion=true（AC-2b 真机复现）
	// 即使 S01 Complete（2160p REMUX，实含 E01-E26）远高于已有 1080p 基线，仍必须被起播集护栏拦截，同轮 S01E111 正常推送。
	t.Run("start_episode_109_best_version_blocks_old_episodes_even_when_higher_score", func(t *testing.T) {
		var packFetches atomic.Int32
		srv := makeServer(&packFetches)
		defer srv.Close()

		drv := newIssue190RecordingDriver()
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)
		adapter := NewDownloaderDispatcherAdapter(mgr).WithRecognizer(eng).WithHTTPClient(srv.Client())

		epPrio := make(map[string]int, 108)
		for ep := 1; ep <= 108; ep++ {
			epPrio[strconv.Itoa(ep)] = 2050 // 已入库 1080p，低于 2160p REMUX (4090)
		}
		repo := newMockSubRepo()
		sub := &SubscribeRecord{
			Name:              "示例洗版长剧",
			Year:              "2023",
			Type:              domain.MediaTypeTV,
			TMDBID:            990192,
			Season:            1,
			TotalEpisode:      121,
			StartEpisode:      109,
			BestVersion:       true,
			CompletedEpisodes: issue190Range(1, 108),
			MissingEpisodes:   map[string][]int{"1": issue190Range(109, 121)},
			EpisodePriority:   epPrio,
			LackEpisode:       13,
			State:             SubscribeStateRunning,
		}
		subID, err := repo.CreateSubscribe(ctx, sub)
		if err != nil {
			t.Fatal(err)
		}

		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       repo,
			Dispatcher: adapter,
			Recognizer: eng,
			Filter:     issue190StubFilter{},
		})

		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
			{Torrent: domain.TorrentInfo{
				SiteName: "ExampleTracker", SiteDomain: "example.com",
				Title:     "Example.Chronicle.S01.Complete.2160p.REMUX",
				Enclosure: srv.URL + "/pack-fake.torrent",
				Size:      80 * 1024 * 1024 * 1024, Seeders: 90,
			}},
			{Torrent: domain.TorrentInfo{
				SiteName: "ExampleTracker", SiteDomain: "example.com",
				Title:     "Example.Chronicle.S01E111.1080p.WEB-DL",
				Enclosure: srv.URL + "/e111.torrent",
				Size:      1200 * 1024 * 1024, Seeders: 30,
			}},
		})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
		}
		if round.SeasonPackUsed || round.FoldedBySeasonPack != 0 || round.SelectedCount != 1 || round.CoveredExisting != 1 {
			t.Fatalf("StartEpisode=109 开启洗版时，高分假整包(实含 E01-E26)也必须被起播集护栏拦截并保留 S01E111，实际 %+v", round)
		}
		if len(drv.addOpts) != 1 || !strings.Contains(drv.addOpts[0].FileName, "S01E111") {
			t.Fatalf("下载器应仅收到 S01E111（绝不可推入 E01-E26），实际 addOpts=%+v", drv.addOpts)
		}
		if leaseEps := issue190LeaseEpisodes(sc.ActiveLeasesSnapshot()); !reflect.DeepEqual(leaseEps, []int{111}) {
			t.Fatalf("在途租约应仅建在 [111]，实际 %v", leaseEps)
		}

		// 验证二道防线 DispatchDownload 在 BestVersion=true + StartEpisode=109 下同样拦截全部 < 109 的种子
		completed1To108 := make(map[int]bool, 108)
		for ep := 1; ep <= 108; ep++ {
			completed1To108[ep] = true
		}
		missing109To121 := make(map[int]bool, 13)
		for ep := 109; ep <= 121; ep++ {
			missing109To121[ep] = true
		}
		dCtx := WithSubscribeDispatchMeta(ctx, SubscribeDispatchMeta{
			Episodes:     issue190Range(1, 26),
			CompletedSet: completed1To108,
			MissingSet:   missing109To121,
			BestVersion:  true,
			StartEpisode: 109,
		})
		_, derr := adapter.DispatchDownload(dCtx, sub, domain.TorrentInfo{
			SiteName:  "ExampleTracker",
			Title:     "Example.Chronicle.S01.Complete.2160p.REMUX",
			Enclosure: srv.URL + "/pack-fake.torrent",
		}, "")
		if !errors.Is(derr, ErrTorrentEpisodesAlreadyCovered) {
			t.Fatalf("BestVersion=true 下全部 < StartEpisode 的种子也应被 DispatchDownload 拦截，实际 err=%v", derr)
		}
		if len(drv.addOpts) != 1 {
			t.Fatalf("被二道防线拦截后不应新增下载任务，实际 addOpts=%d", len(drv.addOpts))
		}
	})

	// 3B-1: StartEpisode=1 + BestVersionFull=true -> 实含 E01-E26 降级为 isPack=false 且无缺集命中 -> 直接拒绝，不折叠 S01E109
	t.Run("start_episode_1_best_version_full_rejects_partial_pack", func(t *testing.T) {
		var packFetches atomic.Int32
		srv := makeServer(&packFetches)
		defer srv.Close()

		drv := newIssue190RecordingDriver()
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)
		adapter := NewDownloaderDispatcherAdapter(mgr).WithRecognizer(eng).WithHTTPClient(srv.Client())

		epPrio := make(map[string]int, 108)
		for ep := 1; ep <= 108; ep++ {
			epPrio[strconv.Itoa(ep)] = 2050
		}
		repo := newMockSubRepo()
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:              "示例洗版长剧",
			Year:              "2023",
			Type:              domain.MediaTypeTV,
			TMDBID:            990193,
			Season:            1,
			TotalEpisode:      121,
			StartEpisode:      1,
			BestVersion:       true,
			BestVersionFull:   true,
			CompletedEpisodes: issue190Range(1, 108),
			MissingEpisodes:   map[string][]int{"1": issue190Range(109, 121)},
			EpisodePriority:   epPrio,
			LackEpisode:       13,
			State:             SubscribeStateRunning,
		})
		if err != nil {
			t.Fatal(err)
		}

		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       repo,
			Dispatcher: adapter,
			Recognizer: eng,
			Filter:     issue190StubFilter{},
		})

		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
			{Torrent: domain.TorrentInfo{
				SiteName: "ExampleTracker", SiteDomain: "example.com",
				Title:     "Example.Chronicle.S01.Complete.2160p.REMUX",
				Enclosure: srv.URL + "/pack-fake.torrent",
				Size:      80 * 1024 * 1024 * 1024, Seeders: 90,
			}},
			{Torrent: domain.TorrentInfo{
				SiteName: "ExampleTracker", SiteDomain: "example.com",
				Title:     "Example.Chronicle.S01E109.1080p.WEB-DL",
				Enclosure: srv.URL + "/e109.torrent",
				Size:      1200 * 1024 * 1024, Seeders: 30,
			}},
		})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
		}
		if round.SeasonPackUsed || round.FoldedBySeasonPack != 0 || round.SelectedCount != 1 || round.CoveredExisting != 1 {
			t.Fatalf("BestVersionFull 应直接拒绝非全季假整包并保留 S01E109，实际 %+v", round)
		}
		if leaseEps := issue190LeaseEpisodes(sc.ActiveLeasesSnapshot()); !reflect.DeepEqual(leaseEps, []int{109}) {
			t.Fatalf("在途租约应仅建在 [109]，实际 %v", leaseEps)
		}
	})

	// 3B-2: StartEpisode=1 + 普通 BestVersion=true + 假整包低于已有基线 -> 返回 rejected_delta，不折叠 S01E109
	t.Run("start_episode_1_best_version_low_score_rejected_delta", func(t *testing.T) {
		var packFetches atomic.Int32
		srv := makeServer(&packFetches)
		defer srv.Close()

		drv := newIssue190RecordingDriver()
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)
		adapter := NewDownloaderDispatcherAdapter(mgr).WithRecognizer(eng).WithHTTPClient(srv.Client())

		epPrio := make(map[string]int, 108)
		for ep := 1; ep <= 108; ep++ {
			epPrio[strconv.Itoa(ep)] = 4090 // 已入库 4K REMUX 基线高于 1080p WEB-DL (2050)
		}
		repo := newMockSubRepo()
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:              "示例洗版长剧",
			Year:              "2023",
			Type:              domain.MediaTypeTV,
			TMDBID:            990194,
			Season:            1,
			TotalEpisode:      121,
			StartEpisode:      1,
			BestVersion:       true,
			CompletedEpisodes: issue190Range(1, 108),
			MissingEpisodes:   map[string][]int{"1": issue190Range(109, 121)},
			EpisodePriority:   epPrio,
			LackEpisode:       13,
			State:             SubscribeStateRunning,
		})
		if err != nil {
			t.Fatal(err)
		}

		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       repo,
			Dispatcher: adapter,
			Recognizer: eng,
			Filter:     issue190StubFilter{},
		})

		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
			{Torrent: domain.TorrentInfo{
				SiteName: "ExampleTracker", SiteDomain: "example.com",
				Title:     "Example.Chronicle.S01.Complete.1080p.WEB-DL",
				Enclosure: srv.URL + "/pack-fake.torrent",
				Size:      30 * 1024 * 1024 * 1024, Seeders: 90,
			}},
			{Torrent: domain.TorrentInfo{
				SiteName: "ExampleTracker", SiteDomain: "example.com",
				Title:     "Example.Chronicle.S01E109.1080p.WEB-DL",
				Enclosure: srv.URL + "/e109.torrent",
				Size:      1200 * 1024 * 1024, Seeders: 30,
			}},
		})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
		}
		if round.SeasonPackUsed || round.FoldedBySeasonPack != 0 || round.SelectedCount != 1 || round.DeltaInsufficient != 1 {
			t.Fatalf("低分假整包应返回 rejected_delta (DeltaInsufficient=1) 且不折叠 S01E109，实际 %+v", round)
		}
		if leaseEps := issue190LeaseEpisodes(sc.ActiveLeasesSnapshot()); !reflect.DeepEqual(leaseEps, []int{109}) {
			t.Fatalf("在途租约应仅建在 [109]，实际 %v", leaseEps)
		}
	})

	// 3B-3: StartEpisode=1 + 普通 BestVersion=true + 假整包高于已有基线 -> 降级为非全季包、不折叠 S01E109、仅按 E01-E26 独立走洗版且绝不占 E110-E121、.torrent 仅拉 1 次
	t.Run("start_episode_1_best_version_high_score_demotes_without_folding_or_polluting_missing_leases", func(t *testing.T) {
		var packFetches atomic.Int32
		srv := makeServer(&packFetches)
		defer srv.Close()

		drv := newIssue190RecordingDriver()
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)
		adapter := NewDownloaderDispatcherAdapter(mgr).WithRecognizer(eng).WithHTTPClient(srv.Client())

		epPrio := make(map[string]int, 108)
		for ep := 1; ep <= 108; ep++ {
			epPrio[strconv.Itoa(ep)] = 2050 // 已入库 1080p，低于 2160p REMUX (4090)
		}
		repo := newMockSubRepo()
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:              "示例洗版长剧",
			Year:              "2023",
			Type:              domain.MediaTypeTV,
			TMDBID:            990198,
			Season:            1,
			TotalEpisode:      121,
			StartEpisode:      1,
			BestVersion:       true,
			CompletedEpisodes: issue190Range(1, 108),
			MissingEpisodes:   map[string][]int{"1": issue190Range(109, 121)},
			EpisodePriority:   epPrio,
			LackEpisode:       13,
			State:             SubscribeStateRunning,
		})
		if err != nil {
			t.Fatal(err)
		}

		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       repo,
			Dispatcher: adapter,
			Recognizer: eng,
			Filter:     issue190StubFilter{},
		})

		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
			{Torrent: domain.TorrentInfo{
				SiteName: "ExampleTracker", SiteDomain: "example.com",
				Title:     "Example.Chronicle.S01.Complete.2160p.REMUX",
				Enclosure: srv.URL + "/pack-fake.torrent",
				Size:      80 * 1024 * 1024 * 1024, Seeders: 90,
			}},
			{Torrent: domain.TorrentInfo{
				SiteName: "ExampleTracker", SiteDomain: "example.com",
				Title:     "Example.Chronicle.S01E109.1080p.WEB-DL",
				Enclosure: srv.URL + "/e109.torrent",
				Size:      1200 * 1024 * 1024, Seeders: 30,
			}},
		})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
		}
		if round.SeasonPackUsed || round.FoldedBySeasonPack != 0 || round.SelectedCount != 2 {
			t.Fatalf("高分部分包应降级并存不折叠 S01E109 (SelectedCount=2)，实际 %+v", round)
		}
		if got := packFetches.Load(); got != 1 {
			t.Fatalf("降级后推送下载器必须复用预拉字节（仅拉取 1 次），实际 %d 次", got)
		}
		wantLeases := append(issue190Range(1, 26), 109)
		if gotLeases := issue190LeaseEpisodes(sc.ActiveLeasesSnapshot()); !reflect.DeepEqual(gotLeases, wantLeases) {
			t.Fatalf("租约应精确落在 E01-E26 与 E109（绝不占 E110-E121），实际 %v", gotLeases)
		}
	})
}

// 场景 4：正常 12 集完结季防误伤 + 字节复用 + 部分选集
// Start=1, Total=12，已有 E01-E04 缺 E05-E12，真 S01 Complete（实含 E01-E12）->
// 预拉 1 次复用字节、正常折叠单集、partialSkipPlan 排除 E01-E04 仅下 E05-E12、租约精准记录 E05-E12。
func TestIssue190_Scene4_Normal12EpCompletePackReusesBytesAndPartialSkips(t *testing.T) {
	ctx := context.Background()
	eng := metainfo.NewEngine(metainfo.ParseOptions{})

	truePackBytes, packFiles := issue190BuildSeasonTorrent("Example.Short.S01.Complete", "Example.Short", 1, 1, 12)
	packHashes, err := downloader.ExtractInfoHashes(truePackBytes, "")
	if err != nil || packHashes.Primary() == "" {
		t.Fatalf("ExtractInfoHashes failed: %v", err)
	}

	var packFetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-bittorrent")
		if r.URL.Path == "/short-complete.torrent" {
			packFetches.Add(1)
			_, _ = w.Write(truePackBytes)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	drv := newIssue190RecordingDriver()
	drv.filesByHash[strings.ToLower(packHashes.Primary())] = packFiles
	mgr := downloader.NewMultiManager(nil)
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)
	adapter := NewDownloaderDispatcherAdapter(mgr).WithRecognizer(eng).WithHTTPClient(srv.Client())

	repo := newMockSubRepo()
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:              "示例十二集完结季",
		Year:              "2024",
		Type:              domain.MediaTypeTV,
		TMDBID:            990195,
		Season:            1,
		TotalEpisode:      12,
		StartEpisode:      1,
		CompletedEpisodes: issue190Range(1, 4),
		MissingEpisodes:   map[string][]int{"1": issue190Range(5, 12)},
		LackEpisode:       8,
		State:             SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Dispatcher: adapter,
		Recognizer: eng,
		Filter:     issue190StubFilter{},
	})

	round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
		{Torrent: domain.TorrentInfo{
			SiteName: "ExampleTracker", SiteDomain: "example.com",
			Title:     "Example.Short.S01.Complete.1080p.WEB-DL.H264",
			Enclosure: srv.URL + "/short-complete.torrent",
			Size:      18 * 1024 * 1024 * 1024, Seeders: 80,
		}},
		{Torrent: domain.TorrentInfo{
			SiteName: "ExampleTracker", SiteDomain: "example.com",
			Title:     "Example.Short.S01E05.1080p.WEB-DL.H264",
			Enclosure: srv.URL + "/e05.torrent",
			Size:      1500 * 1024 * 1024, Seeders: 30,
		}},
		{Torrent: domain.TorrentInfo{
			SiteName: "ExampleTracker", SiteDomain: "example.com",
			Title:     "Example.Short.S01E06.1080p.WEB-DL.H264",
			Enclosure: srv.URL + "/e06.torrent",
			Size:      1500 * 1024 * 1024, Seeders: 25,
		}},
	})
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
	}
	if !round.SeasonPackUsed || round.SelectedCount != 1 || round.FoldedBySeasonPack != 2 {
		t.Fatalf("真 12 集完结季应正常确立全季包并折叠 2 条单集，实际 %+v", round)
	}
	if got := packFetches.Load(); got != 1 {
		t.Fatalf("预检后 DispatchDownload 必须复用字节（仅拉取 1 次），实际 %d 次", got)
	}
	if len(drv.addOpts) != 1 || !drv.addOpts[0].Paused {
		t.Fatalf("部分覆盖全季包应先以 Paused=true 添加再部分选集，实际 addOpts=%+v", drv.addOpts)
	}
	wCalls := drv.wantedByHash[strings.ToLower(packHashes.Primary())]
	if len(wCalls) != 1 {
		t.Fatalf("期望调用 1 次 SetWantedFiles，实际 %d 次", len(wCalls))
	}
	if !reflect.DeepEqual(wCalls[0].unwanted, []int{0, 1, 2, 3}) {
		t.Fatalf("应排除已入库 E01-E04 (索引 0..3)，实际 unwanted=%v", wCalls[0].unwanted)
	}
	if !reflect.DeepEqual(wCalls[0].wanted, []int{4, 5, 6, 7, 8, 9, 10, 11}) {
		t.Fatalf("应仅勾选缺集 E05-E12 (索引 4..11)，实际 wanted=%v", wCalls[0].wanted)
	}
	if gotLeases := issue190LeaseEpisodes(sc.ActiveLeasesSnapshot()); !reflect.DeepEqual(gotLeases, issue190Range(5, 12)) {
		t.Fatalf("租约应精准建在 E05-E12，实际 %v", gotLeases)
	}
}

// 场景 5：RSS 同批保护
// ProcessRSSBatchWithSubs 同批进入假 S01 Complete（实含 E01-E26）与 S01E109 -> 推送 S01E109，不被折叠写死 seen。
func TestIssue190_Scene5_RSSBatchProtectsSinglesFromFakePackFold(t *testing.T) {
	ctx := context.Background()
	eng := metainfo.NewEngine(metainfo.ParseOptions{})

	fakePackBytes, _ := issue190BuildSeasonTorrent("Example.Chronicle.S01.Complete", "Example.Chronicle", 1, 1, 26)
	ep109Bytes, _ := issue190BuildSeasonTorrent("Example.Chronicle.S01E109", "Example.Chronicle", 1, 109, 109)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-bittorrent")
		switch r.URL.Path {
		case "/rss-fake-pack.torrent":
			_, _ = w.Write(fakePackBytes)
		case "/rss-e109.torrent":
			_, _ = w.Write(ep109Bytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	drv := newIssue190RecordingDriver()
	mgr := downloader.NewMultiManager(nil)
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)
	adapter := NewDownloaderDispatcherAdapter(mgr).WithRecognizer(eng).WithHTTPClient(srv.Client())

	repo := newMockSubRepo()
	sub := &SubscribeRecord{
		Name:              "Example Chronicle",
		Year:              "2023",
		Type:              domain.MediaTypeTV,
		TMDBID:            990196,
		Season:            1,
		TotalEpisode:      121,
		StartEpisode:      109,
		CompletedEpisodes: issue190Range(1, 108),
		MissingEpisodes:   map[string][]int{"1": issue190Range(109, 121)},
		LackEpisode:       13,
		State:             SubscribeStateRunning,
	}
	subID, err := repo.CreateSubscribe(ctx, sub)
	if err != nil {
		t.Fatal(err)
	}
	storedSub, err := repo.GetSubscribe(ctx, subID)
	if err != nil {
		t.Fatal(err)
	}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Dispatcher: adapter,
		Recognizer: eng,
		Filter:     issue190StubFilter{},
	})

	rssTorrents := []domain.TorrentInfo{
		{
			SiteID:     1,
			SiteName:   "ExampleTracker",
			SiteDomain: "example.com",
			Title:      "Example.Chronicle.S01.Complete.1080p.WEB-DL.H264",
			Enclosure:  srv.URL + "/rss-fake-pack.torrent",
			PageURL:    "https://example.com/details.php?id=5000",
			Size:       30 * 1024 * 1024 * 1024,
			Seeders:    100,
		},
		{
			SiteID:     1,
			SiteName:   "ExampleTracker",
			SiteDomain: "example.com",
			Title:      "Example.Chronicle.S01E109.1080p.WEB-DL.H264",
			Enclosure:  srv.URL + "/rss-e109.torrent",
			PageURL:    "https://example.com/details.php?id=5109",
			Size:       1200 * 1024 * 1024,
			Seeders:    30,
		},
	}

	downloaded, err := sc.ProcessRSSBatchWithSubs(ctx, rssTorrents, []*SubscribeRecord{storedSub})
	if err != nil {
		t.Fatalf("ProcessRSSBatchWithSubs failed: %v", err)
	}
	if downloaded != 1 {
		t.Fatalf("期望 RSS 同批精准推送 S01E109 (downloaded=1)，实际 %d", downloaded)
	}
	if len(drv.addOpts) != 1 || !strings.Contains(drv.addOpts[0].FileName, "S01E109") {
		t.Fatalf("RSS 应推送 S01E109 而不是假整包，实际 addOpts=%+v", drv.addOpts)
	}
	if gotLeases := issue190LeaseEpisodes(sc.ActiveLeasesSnapshot()); !reflect.DeepEqual(gotLeases, []int{109}) {
		t.Fatalf("RSS 推送后租约应仅建在 [109]，实际 %v", gotLeases)
	}
}

// 场景 6：l2_adapters.go 独立单测（空 CompletedSet + StartEpisode 对齐 + 非部分选集回写）与体积护栏回归。
func TestIssue190_Scene6_L2AdapterDirectGuardAndSizeGuardRegression(t *testing.T) {
	ctx := context.Background()
	eng := metainfo.NewEngine(metainfo.ParseOptions{})

	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "scene6.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	defer database.Close()

	fake26Bytes, _ := issue190BuildSeasonTorrent("Example.Chronicle.S01.Complete", "Example.Chronicle", 1, 1, 26)
	full121Bytes, full121Files := issue190BuildSeasonTorrent("Example.Chronicle.S01.Full121", "Example.Chronicle", 1, 1, 121)
	full121Hashes, err := downloader.ExtractInfoHashes(full121Bytes, "")
	if err != nil || full121Hashes.Primary() == "" {
		t.Fatalf("ExtractInfoHashes failed: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-bittorrent")
		switch r.URL.Path {
		case "/fake-26.torrent":
			_, _ = w.Write(fake26Bytes)
		case "/full-121.torrent":
			_, _ = w.Write(full121Bytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	sub := &SubscribeRecord{
		ID:           601,
		Name:         "示例长篇连载剧",
		Year:         "2023",
		Type:         domain.MediaTypeTV,
		TMDBID:       990197,
		Season:       1,
		TotalEpisode: 121,
		StartEpisode: 109,
	}
	missing109To121 := make(map[int]bool, 13)
	for ep := 109; ep <= 121; ep++ {
		missing109To121[ep] = true
	}

	// 6a: CompletedSet 为空 + MissingSet={109..121} + StartEpisode=109，直调 DispatchDownload 推送实含 E01-E26 -> 返回 ErrTorrentEpisodesAlreadyCovered
	t.Run("empty_completed_set_rejects_disjoint_torrent", func(t *testing.T) {
		drv := newIssue190RecordingDriver()
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)
		adapter := NewDownloaderDispatcherAdapter(mgr).WithHistoryDB(database).WithRecognizer(eng).WithHTTPClient(srv.Client())

		dCtx := WithSubscribeDispatchMeta(ctx, SubscribeDispatchMeta{
			Episodes:     issue190Range(109, 121),
			MissingSet:   missing109To121,
			CompletedSet: nil, // 刻意为空，验证穿透口已彻底封死
			StartEpisode: 109,
			BestVersion:  false,
		})
		_, derr := adapter.DispatchDownload(dCtx, sub, domain.TorrentInfo{
			SiteName:  "ExampleTracker",
			Title:     "Example.Chronicle.S01.Complete.1080p",
			Enclosure: srv.URL + "/fake-26.torrent",
		}, "")
		if !errors.Is(derr, ErrTorrentEpisodesAlreadyCovered) {
			t.Fatalf("期望返回 ErrTorrentEpisodesAlreadyCovered，实际 err=%v", derr)
		}
		if len(drv.addOpts) != 0 {
			t.Fatalf("被拦截后绝不应调用 AddTorrent，实际 %d 次", len(drv.addOpts))
		}
	})

	// 6b: CompletedSet 为空 + MissingSet={109..121} + StartEpisode=109，推送实含 E01-E121 真全季包 -> partialSkipPlan 排除 E01-E108 仅选 E109-E121
	t.Run("empty_completed_set_true_full_pack_skips_below_start_episode", func(t *testing.T) {
		drv := newIssue190RecordingDriver()
		drv.filesByHash[strings.ToLower(full121Hashes.Primary())] = full121Files
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)
		adapter := NewDownloaderDispatcherAdapter(mgr).WithHistoryDB(database).WithRecognizer(eng).WithHTTPClient(srv.Client())

		var dispatchedEps []int
		dCtx := WithSubscribeDispatchMeta(ctx, SubscribeDispatchMeta{
			Episodes:           issue190Range(1, 121),
			IsSeasonPack:       true,
			MissingSet:         missing109To121,
			CompletedSet:       nil,
			StartEpisode:       109,
			BestVersion:        false,
			DispatchedEpisodes: &dispatchedEps,
		})
		hash, derr := adapter.DispatchDownload(dCtx, sub, domain.TorrentInfo{
			SiteName:  "ExampleTracker",
			Title:     "Example.Chronicle.S01.Complete.1080p",
			Enclosure: srv.URL + "/full-121.torrent",
		}, "")
		if derr != nil || hash == "" {
			t.Fatalf("真全季包推送失败: hash=%q err=%v", hash, derr)
		}
		if len(drv.addOpts) != 1 || !drv.addOpts[0].Paused {
			t.Fatalf("真全季包应先暂停添加以排除 E01-E108，实际 addOpts=%+v", drv.addOpts)
		}
		wCalls := drv.wantedByHash[strings.ToLower(full121Hashes.Primary())]
		if len(wCalls) != 1 {
			t.Fatalf("期望调用 1 次 SetWantedFiles，实际 %d 次", len(wCalls))
		}
		if len(wCalls[0].unwanted) != 108 || wCalls[0].unwanted[0] != 0 || wCalls[0].unwanted[107] != 107 {
			t.Fatalf("应排除前 108 集 (索引 0..107)，实际 len=%d", len(wCalls[0].unwanted))
		}
		if !reflect.DeepEqual(wCalls[0].wanted, issue190Range(108, 120)) {
			t.Fatalf("应仅勾选 E109-E121 (索引 108..120)，实际 wanted=%v", wCalls[0].wanted)
		}
		if !reflect.DeepEqual(dispatchedEps, issue190Range(109, 121)) {
			t.Fatalf("DispatchedEpisodes 应精准回写 E109-E121，实际 %v", dispatchedEps)
		}
	})

	// 6c: 非部分选集路径（如 H&R 种子跳过排除）同样回写真实目标集号至 DispatchedEpisodes
	t.Run("non_partial_hr_path_writes_back_dispatched_episodes", func(t *testing.T) {
		drv := newIssue190RecordingDriver()
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)
		adapter := NewDownloaderDispatcherAdapter(mgr).WithRecognizer(eng).WithHTTPClient(srv.Client())

		var dispatchedEps []int
		dCtx := WithSubscribeDispatchMeta(ctx, SubscribeDispatchMeta{
			Episodes:           issue190Range(1, 121),
			IsSeasonPack:       true,
			MissingSet:         missing109To121,
			CompletedSet:       nil,
			StartEpisode:       109,
			BestVersion:        false,
			DispatchedEpisodes: &dispatchedEps,
		})
		if _, derr := adapter.DispatchDownload(dCtx, sub, domain.TorrentInfo{
			SiteName:  "ExampleTracker",
			Title:     "Example.Chronicle.S01.Complete.1080p",
			Enclosure: srv.URL + "/full-121.torrent",
			HitAndRun: true,
		}, ""); derr != nil {
			t.Fatalf("H&R 真全季包推送失败: %v", derr)
		}
		if !reflect.DeepEqual(dispatchedEps, issue190Range(109, 121)) {
			t.Fatalf("非部分选集路径也应回写实际命中的目标集号 [109..121]，实际 %v", dispatchedEps)
		}
	})

	// 6d: 体积护栏回归：2.3 GB 2160p 标题含 Complete 冒充 Total=121 (Start=109) -> 按 plannedCount=121 直接拦截；正常 12 集完结季不受误伤
	t.Run("size_guard_blocks_complete_2160p_2_3gb_for_121ep_and_allows_normal_12ep", func(t *testing.T) {
		s1 := 1
		longSub := &SubscribeRecord{
			Name:         "示例长篇连载剧",
			Type:         domain.MediaTypeTV,
			Season:       1,
			TotalEpisode: 121,
			StartEpisode: 109,
		}
		suspiciousTor := domain.TorrentInfo{
			Title:       "Example.Chronicle.S01.Complete.2160p.WEB-DL.H265",
			Description: "示例长篇连载剧 第一季 完结 4K 国语中字",
			Size:        2355 * 1024 * 1024, // 2.3 GiB / 121 ≈ 19.5 MiB < 120 MiB
		}
		parsedSuspicious := &domain.ParsedMedia{
			Type:        domain.MediaTypeTV,
			Title:       "Example Chronicle",
			BeginSeason: &s1,
			ResourcePix: "2160p",
		}
		eps, isPack, unverified := extractCandidateEpisodesWithMeta(longSub, suspiciousTor, parsedSuspicious)
		if len(eps) != 0 || isPack || unverified {
			t.Fatalf("2.3 GB 2160p Complete 对 121 集订阅应被均集体积护栏拦截，实际 eps=%v isPack=%v unverified=%v", eps, isPack, unverified)
		}
		if !isImplausibleSeasonPackCandidate(longSub, suspiciousTor, parsedSuspicious) {
			t.Fatalf("isImplausibleSeasonPackCandidate 应按 plannedCount=121 返回 true")
		}

		// 验证无明确集数的正常整季包在 StartEpisode=109 时展开起点固定为 1（绝不是 109）
		bigTor := domain.TorrentInfo{
			Title: "Example.Chronicle.S01.Complete.1080p.WEB-DL",
			Size:  30 * 1024 * 1024 * 1024,
		}
		parsedBig := &domain.ParsedMedia{
			Type:        domain.MediaTypeTV,
			Title:       "Example Chronicle",
			BeginSeason: &s1,
			ResourcePix: "1080p",
		}
		bigEps, bigPack, bigUnverified := extractCandidateEpisodesWithMeta(longSub, bigTor, parsedBig)
		if !bigPack || !bigUnverified || len(bigEps) != 121 || bigEps[0] != 1 || bigEps[120] != 121 {
			t.Fatalf("无明确集数整季包应固定从 1..121 展开并标 unverifiedPack=true，实际 len=%d first=%d isPack=%v unverified=%v",
				len(bigEps), func() int {
					if len(bigEps) > 0 {
						return bigEps[0]
					}
					return -1
				}(), bigPack, bigUnverified)
		}

		// 正常 12 集 1080p 完结季（18 GB）绝不被体积护栏误杀
		shortSub := &SubscribeRecord{
			Name:         "示例短季完结剧",
			Type:         domain.MediaTypeTV,
			Season:       1,
			TotalEpisode: 12,
			StartEpisode: 1,
		}
		shortTor := domain.TorrentInfo{
			Title: "Example.Short.S01.Complete.1080p.WEB-DL",
			Size:  18 * 1024 * 1024 * 1024,
		}
		shortEps, shortPack, shortUnverified := extractCandidateEpisodesWithMeta(shortSub, shortTor, parsedBig)
		if !shortPack || !shortUnverified || len(shortEps) != 12 || shortEps[0] != 1 || shortEps[11] != 12 {
			t.Fatalf("正常 12 集 1080p Complete 应正常展开 1..12，实际 len=%d isPack=%v unverified=%v", len(shortEps), shortPack, shortUnverified)
		}
	})
}
