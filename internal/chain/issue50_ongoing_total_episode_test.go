package chain

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

type issue50DynamicMetaGW struct {
	mu          sync.Mutex
	detail      *domain.MediaInfo
	err         error
	airDates    []EpisodeAirDate
	airErr      error
	detailHits  atomic.Int32
	refreshHits atomic.Int32
}

func (g *issue50DynamicMetaGW) setAirDates(dates []EpisodeAirDate, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.airDates = append([]EpisodeAirDate(nil), dates...)
	g.airErr = err
}

func (g *issue50DynamicMetaGW) setState(detail *domain.MediaInfo, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.detail = detail
	g.err = err
}

func (g *issue50DynamicMetaGW) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}

func (g *issue50DynamicMetaGW) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}

func (g *issue50DynamicMetaGW) GetMediaDetail(_ context.Context, _, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	g.detailHits.Add(1)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return nil, g.err
	}
	if g.detail == nil {
		return nil, nil
	}
	cp := *g.detail
	return &cp, nil
}

func (g *issue50DynamicMetaGW) RefreshMediaDetail(ctx context.Context, source, id string, mtype domain.MediaType) (*domain.MediaInfo, error) {
	g.refreshHits.Add(1)
	return g.GetMediaDetail(ctx, source, id, mtype)
}

func (g *issue50DynamicMetaGW) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]EpisodeAirDate, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.airErr != nil {
		return nil, g.airErr
	}
	return append([]EpisodeAirDate(nil), g.airDates...), nil
}

func (g *issue50DynamicMetaGW) GetEpisodeGroups(_ context.Context, _ int) ([]EpisodeGroupSummary, error) {
	return nil, nil
}

func (g *issue50DynamicMetaGW) Discover(_ context.Context, _, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

type issue50StubLibraryChecker struct {
	mu       sync.Mutex
	episodes []int
}

func (l *issue50StubLibraryChecker) setEpisodes(eps ...int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.episodes = append([]int(nil), eps...)
}

func (l *issue50StubLibraryChecker) CheckLibraryPresence(_ context.Context, sub *SubscribeRecord) (LibraryPresence, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	season := 1
	if sub != nil && sub.Season > 0 {
		season = sub.Season
	}
	return LibraryPresence{
		SeasonEpisodes: map[int][]int{
			season: append([]int(nil), l.episodes...),
		},
		LiveQueried: true,
	}, nil
}

type issue50StubDispatcher struct {
	mu        sync.Mutex
	submitted []string
}

func (d *issue50StubDispatcher) DispatchDownload(_ context.Context, _ *SubscribeRecord, tor domain.TorrentInfo, _ string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.submitted = append(d.submitted, tor.Title)
	return "dl-" + tor.Title, nil
}

func (d *issue50StubDispatcher) CancelDownload(_ context.Context, _, _ string, _ bool) error {
	return nil
}

func (d *issue50StubDispatcher) ListActiveDownloads(_ context.Context) ([]StalledDownloadItem, error) {
	return nil, nil
}

func (d *issue50StubDispatcher) count() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.submitted)
}

func makeTVDetail(tmdbID int, seasons map[int][]int, numSeasons int, status string, inProd bool) *domain.MediaInfo {
	return &domain.MediaInfo{
		Title:           "Frieren Test",
		Year:            "2026",
		Type:            domain.MediaTypeTV,
		TMDBID:          tmdbID,
		NumberOfSeasons: numSeasons,
		Seasons:         seasons,
		Extra: map[string]any{
			"status":        status,
			"in_production": inProd,
		},
	}
}

func makeEpisodeTorrent(title string, season, ep int) indexer.SearchResultItem {
	return indexer.SearchResultItem{
		Torrent: domain.TorrentInfo{
			SiteID:    1,
			SiteName:  "TestSite",
			Title:     title,
			Enclosure: "https://example.com/" + title + ".torrent",
			Size:      1 << 30,
			Seeders:   20,
		},
		Parsed: &domain.ParsedMedia{
			Title:       "Frieren Test",
			Year:        "2026",
			Type:        domain.MediaTypeTV,
			BeginSeason: intPtr(season),
			EpisodeList: []int{ep},
		},
	}
}

func intPtr(v int) *int { return &v }

// 1. TMDB 初始 4 集，后增至 6 集：第 4 集入库时不误归档，自动扩容至 6 集并可继续匹配第 5 集。
func TestIssue50_OngoingSeriesTMDBExpands4To6OnEp4IngestAndMatchesEp5(t *testing.T) {
	ctx := context.Background()
	repo := newRaceSubscribeRepo()
	metaGW := &issue50DynamicMetaGW{}
	metaGW.setState(makeTVDetail(900501, map[int][]int{1: {1, 2, 3, 4}}, 1, "Returning Series", true), nil)
	dlGW := &issue50StubDispatcher{}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		MediaChain: NewMediaChain(nil, metaGW),
		Dispatcher: dlGW,
	})

	subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:   "Frieren Test",
		Year:   "2026",
		Type:   domain.MediaTypeTV,
		TMDBID: 900501,
		Season: 1,
		State:  SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe failed: %v", err)
	}
	sub, _ := repo.GetSubscribe(ctx, subID)
	if sub.TotalEpisode != 4 || sub.LackEpisode != 4 {
		t.Fatalf("expected initial total=4 lack=4, got total=%d lack=%d", sub.TotalEpisode, sub.LackEpisode)
	}

	// 1-3 集入库
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      900501,
		Season:      1,
		Episodes:    []int{1, 2, 3},
	}); err != nil {
		t.Fatalf("ingest 1-3 failed: %v", err)
	}

	// TMDB 上游更新为 6 集，随后第 4 集入库
	metaGW.setState(makeTVDetail(900501, map[int][]int{1: {1, 2, 3, 4, 5, 6}}, 1, "Returning Series", true), nil)
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      900501,
		Season:      1,
		Episodes:    []int{4},
	}); err != nil {
		t.Fatalf("ingest 4 failed: %v", err)
	}

	sub, _ = repo.GetSubscribe(ctx, subID)
	if sub == nil {
		t.Fatalf("expected subscribe to remain active after ep4 ingest, but it was archived")
	}
	if sub.TotalEpisode != 6 {
		t.Fatalf("expected total_episode expanded to 6, got %d", sub.TotalEpisode)
	}
	if sub.LackEpisode != 2 {
		t.Fatalf("expected lack_episode=2 (ep5, ep6), got %d", sub.LackEpisode)
	}
	if metaGW.refreshHits.Load() == 0 {
		t.Fatalf("expected RefreshMediaDetail to be called before completion check")
	}

	// 第 5 集种子出现，搜索应成功匹配并提交下载
	round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
		makeEpisodeTorrent("Frieren.Test.S01E05.1080p.WEB-DL", 1, 5),
	})
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
	}
	if round.SelectedCount != 1 || dlGW.count() != 1 {
		t.Fatalf("expected ep5 to be matched and downloaded, got selected=%d downloads=%d skip=%q", round.SelectedCount, dlGW.count(), round.SkipReason)
	}
}

// 2. 连载中剧集暂未列出第 5 集时：第 4 集入库不误归档，不死循环搜索；后续 TMDB 增至 6 集时搜索可自动扩容并匹配第 5 集；完结后集齐正常归档。
func TestIssue50_OngoingSeriesNotYetListedEp5DoesNotArchiveAndResumesWhenUpdated(t *testing.T) {
	ctx := context.Background()
	repo := newRaceSubscribeRepo()
	metaGW := &issue50DynamicMetaGW{}
	metaGW.setState(makeTVDetail(900502, map[int][]int{1: {1, 2, 3, 4}}, 1, "Returning Series", true), nil)
	lib := &issue50StubLibraryChecker{}
	dlGW := &issue50StubDispatcher{}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:           repo,
		MediaChain:     NewMediaChain(nil, metaGW),
		LibraryChecker: lib,
		Dispatcher:     dlGW,
	})

	subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:               "Frieren Test",
		Year:               "2026",
		Type:               domain.MediaTypeTV,
		TMDBID:             900502,
		Season:             1,
		State:              SubscribeStateRunning,
		HoldForBestVersion: true, // 即便开启 HoldForBestVersion，连载中也不应误判完结转 Hold
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe failed: %v", err)
	}

	// 1-4 集全部入库，此时 TMDB 仍只有 4 集但状态为 Returning Series
	lib.setEpisodes(1, 2, 3, 4)
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      900502,
		Season:      1,
		Episodes:    []int{1, 2, 3, 4},
	}); err != nil {
		t.Fatalf("ingest 1-4 failed: %v", err)
	}

	sub, _ := repo.GetSubscribe(ctx, subID)
	if sub == nil {
		t.Fatalf("ongoing series should NOT be archived when ep5 is not listed yet")
	}
	if sub.State != SubscribeStateRunning {
		t.Fatalf("ongoing series should remain in state R, got %q", sub.State)
	}

	// 定时搜索与媒体库同步也不应误归档，且 LackEpisode==0 时应跳过站点搜索避免死循环
	round, err := sc.ExecuteSubscribeSearch(ctx, subID, "schedule", nil)
	if err != nil {
		t.Fatalf("schedule search failed: %v", err)
	}
	if round.SkipReason == "" {
		t.Fatalf("expected schedule search with lack=0 to skip site search, got selected=%d", round.SelectedCount)
	}
	if _, archived := sc.SyncActiveSubscribesWithLibrary(ctx); archived != 0 {
		t.Fatalf("expected SyncActiveSubscribesWithLibrary not to archive ongoing series, got archived=%d", archived)
	}
	if sub, _ = repo.GetSubscribe(ctx, subID); sub == nil {
		t.Fatalf("subscribe disappeared after library sync")
	}

	// 随后 TMDB 更新到 6 集，定时搜索应自动扩容并匹配第 5 集
	metaGW.setState(makeTVDetail(900502, map[int][]int{1: {1, 2, 3, 4, 5, 6}}, 1, "Returning Series", true), nil)
	round, err = sc.ExecuteSubscribeSearch(ctx, subID, "schedule", []indexer.SearchResultItem{
		makeEpisodeTorrent("Frieren.Test.S01E05.1080p.WEB-DL", 1, 5),
	})
	if err != nil {
		t.Fatalf("schedule search after TMDB update failed: %v", err)
	}
	if round.SelectedCount != 1 {
		t.Fatalf("expected ep5 selected after TMDB expansion, got selected=%d skip=%q", round.SelectedCount, round.SkipReason)
	}
	sub, _ = repo.GetSubscribe(ctx, subID)
	if sub.TotalEpisode != 6 {
		t.Fatalf("expected total_episode=6, got %d", sub.TotalEpisode)
	}

	// 5-6 集入库，且 TMDB 标记为 Ended 后，取消 Hold 应正常自动归档
	sub.HoldForBestVersion = false
	_ = repo.SaveSubscribe(ctx, sub)
	lib.setEpisodes(1, 2, 3, 4, 5, 6)
	metaGW.setState(makeTVDetail(900502, map[int][]int{1: {1, 2, 3, 4, 5, 6}}, 1, "Ended", false), nil)
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      900502,
		Season:      1,
		Episodes:    []int{5, 6},
	}); err != nil {
		t.Fatalf("ingest 5-6 failed: %v", err)
	}
	if sub, _ = repo.GetSubscribe(ctx, subID); sub != nil {
		t.Fatalf("expected ended series to archive after all episodes collected, still present: %+v", sub)
	}
}

// 3. 已完结剧集 & 已完结的过往季（主剧仍在连载但订阅第 1 季且已有第 2 季）：集齐正常自动归档。
func TestIssue50_EndedSeriesAndPastSeasonArchiveNormally(t *testing.T) {
	ctx := context.Background()
	repo := newRaceSubscribeRepo()
	metaGW := &issue50DynamicMetaGW{}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		MediaChain: NewMediaChain(nil, metaGW),
	})

	// Case A: Ended 剧集
	metaGW.setState(makeTVDetail(900503, map[int][]int{1: {1, 2, 3}}, 1, "Ended", false), nil)
	idEnded, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:   "Ended Show",
		Type:   domain.MediaTypeTV,
		TMDBID: 900503,
		Season: 1,
		State:  SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe Ended failed: %v", err)
	}
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: idEnded,
		TMDBID:      900503,
		Season:      1,
		Episodes:    []int{1, 2, 3},
	}); err != nil {
		t.Fatalf("ingest ended failed: %v", err)
	}
	if s, _ := repo.GetSubscribe(ctx, idEnded); s != nil {
		t.Fatalf("ended series should be archived after all episodes collected")
	}

	// Case B: 主剧 Returning Series，已有第 2 季，订阅的是过往第 1 季
	metaGW.setState(makeTVDetail(900504, map[int][]int{1: {1, 2, 3}, 2: {1, 2}}, 2, "Returning Series", true), nil)
	idPast, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:   "Past Season Show",
		Type:   domain.MediaTypeTV,
		TMDBID: 900504,
		Season: 1,
		State:  SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe past season failed: %v", err)
	}
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: idPast,
		TMDBID:      900504,
		Season:      1,
		Episodes:    []int{1, 2, 3},
	}); err != nil {
		t.Fatalf("ingest past season failed: %v", err)
	}
	if s, _ := repo.GetSubscribe(ctx, idPast); s != nil {
		t.Fatalf("past season of ongoing series should be archived after all episodes collected")
	}
}

// 4. ManualTotalEpisode=true：不被 TMDB/RSS/媒体库同步覆盖，达到设定总集数时正常归档。
func TestIssue50_ManualTotalEpisodePreservedAndArchivesAtManualTarget(t *testing.T) {
	ctx := context.Background()
	repo := newRaceSubscribeRepo()
	metaGW := &issue50DynamicMetaGW{}
	metaGW.setState(makeTVDetail(900505, map[int][]int{1: {1, 2, 3, 4, 5, 6, 7, 8}}, 1, "Returning Series", true), nil)
	lib := &issue50StubLibraryChecker{}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:           repo,
		MediaChain:     NewMediaChain(nil, metaGW),
		LibraryChecker: lib,
	})

	subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:               "Manual Show",
		Type:               domain.MediaTypeTV,
		TMDBID:             900505,
		Season:             1,
		TotalEpisode:       4,
		ManualTotalEpisode: true,
		State:              SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe manual failed: %v", err)
	}
	sub, _ := repo.GetSubscribe(ctx, subID)
	if sub.TotalEpisode != 4 {
		t.Fatalf("manual total_episode=4 should not be overwritten by TMDB(8), got %d", sub.TotalEpisode)
	}

	// RSS 遇到第 5 集也不应覆盖 ManualTotalEpisode
	sc.expandTotalEpisodeForRSS(ctx, subID, []indexer.SearchResultItem{
		makeEpisodeTorrent("Manual.Show.S01E05.1080p", 1, 5),
	})
	sub, _ = repo.GetSubscribe(ctx, subID)
	if sub.TotalEpisode != 4 {
		t.Fatalf("RSS expand must not overwrite manual total_episode=4, got %d", sub.TotalEpisode)
	}

	// 达到手动设定的 4 集后应正常归档
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      900505,
		Season:      1,
		Episodes:    []int{1, 2, 3, 4},
	}); err != nil {
		t.Fatalf("ingest manual 1-4 failed: %v", err)
	}
	if s, _ := repo.GetSubscribe(ctx, subID); s != nil {
		t.Fatalf("manual_total_episode=4 should archive once ep 1-4 are collected")
	}
}

// 5. 数据源临时减少不回退 + TMDB 查询失败安全降级不误归档。
func TestIssue50_MonotonicTotalAndTMDBFailureSafeDegrade(t *testing.T) {
	ctx := context.Background()
	repo := newRaceSubscribeRepo()
	metaGW := &issue50DynamicMetaGW{}
	metaGW.setState(makeTVDetail(900506, map[int][]int{1: {1, 2, 3, 4, 5, 6}}, 1, "Returning Series", true), nil)

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		MediaChain: NewMediaChain(nil, metaGW),
	})

	subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:   "Degrade Show",
		Type:   domain.MediaTypeTV,
		TMDBID: 900506,
		Season: 1,
		State:  SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe failed: %v", err)
	}

	// 数据源临时减少为 4 集，总集数不得从 6 回退为 4
	metaGW.setState(makeTVDetail(900506, map[int][]int{1: {1, 2, 3, 4}}, 1, "Returning Series", true), nil)
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      900506,
		Season:      1,
		Episodes:    []int{1, 2, 3, 4},
	}); err != nil {
		t.Fatalf("ingest 1-4 failed: %v", err)
	}
	sub, _ := repo.GetSubscribe(ctx, subID)
	if sub == nil || sub.TotalEpisode != 6 {
		t.Fatalf("expected total_episode to remain 6 (monotonic), got %+v", sub)
	}

	// TMDB 查询失败，5-6 集入库时安全降级、不误归档
	metaGW.setState(nil, errors.New("tmdb 502 bad gateway"))
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      900506,
		Season:      1,
		Episodes:    []int{5, 6},
	}); err != nil {
		t.Fatalf("ingest 5-6 failed: %v", err)
	}
	sub, _ = repo.GetSubscribe(ctx, subID)
	if sub == nil {
		t.Fatalf("expected subscribe NOT to archive when TMDB refresh fails")
	}
	if sub.TotalEpisode != 6 {
		t.Fatalf("expected total_episode to remain 6 on TMDB failure, got %d", sub.TotalEpisode)
	}
}

// 6. 锁定 EpisodeGroup 的订阅不被标准 TMDB 季集数跨坐标系污染，且支持剧集组自身日历与过往组判定。
func TestIssue50_EpisodeGroupNotPollutedByStandardSeason(t *testing.T) {
	ctx := context.Background()
	repo := newRaceSubscribeRepo()
	metaGW := &issue50DynamicMetaGW{}
	// 标准季 Season 1 有 28 集，且主剧集仍在连载中
	metaGW.setState(makeTVDetail(900507, map[int][]int{
		1: {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28},
	}, 1, "Returning Series", true), nil)

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		MediaChain: NewMediaChain(nil, metaGW),
	})

	epGroup := "grp-part1"
	subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:         "EpisodeGroup Show",
		Type:         domain.MediaTypeTV,
		TMDBID:       900507,
		Season:       1,
		TotalEpisode: 12,
		EpisodeGroup: &epGroup,
		State:        SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe failed: %v", err)
	}

	// 场景 A：无法获取剧集组日历时，不得用标准季 28 集覆盖扩容，且保留连载防误归档
	metaGW.setAirDates(nil, nil)
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      900507,
		Season:      1,
		Episodes:    []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
	}); err != nil {
		t.Fatalf("ingest group ep 1-12 failed: %v", err)
	}
	sub, _ := repo.GetSubscribe(ctx, subID)
	if sub == nil {
		t.Fatalf("ongoing episode_group subscribe without later group should not archive")
	}
	if sub.TotalEpisode != 12 {
		t.Fatalf("episode_group total_episode=12 must NOT be polluted by standard season(28), got %d", sub.TotalEpisode)
	}

	// 场景 B：剧集组日历中已有分组 2（> targetSeason=1），说明分组 1 为过往组，第 12 集入库后应正常归档且不被标准季 28 集污染
	var grpDates []EpisodeAirDate
	for ep := 1; ep <= 12; ep++ {
		grpDates = append(grpDates, EpisodeAirDate{SeasonNumber: 1, EpisodeNumber: ep})
	}
	grpDates = append(grpDates, EpisodeAirDate{SeasonNumber: 2, EpisodeNumber: 1})
	metaGW.setAirDates(grpDates, nil)

	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: subID,
		TMDBID:      900507,
		Season:      1,
		Episodes:    []int{12},
	}); err != nil {
		t.Fatalf("ingest group ep 12 with later group failed: %v", err)
	}
	if s, _ := repo.GetSubscribe(ctx, subID); s != nil {
		t.Fatalf("episode_group with later group season 2 should archive once ep 1-12 collected, got total=%d", s.TotalEpisode)
	}
}

// 7. LackEpisode == 0 且开启 BestVersion 时，单轮搜种只触发 1 次 ForceRefresh TMDB 请求。
func TestIssue50_SingleSearchRoundRefreshesTMDBOnceForBestVersion(t *testing.T) {
	ctx := context.Background()
	repo := newRaceSubscribeRepo()
	metaGW := &issue50DynamicMetaGW{}
	metaGW.setState(makeTVDetail(900508, map[int][]int{1: {1, 2, 3, 4}}, 1, "Returning Series", true), nil)
	lib := &issue50StubLibraryChecker{}
	lib.setEpisodes(1, 2, 3, 4)

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:           repo,
		MediaChain:     NewMediaChain(nil, metaGW),
		LibraryChecker: lib,
	})

	subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:        "BestVersion Ongoing",
		Type:        domain.MediaTypeTV,
		TMDBID:      900508,
		Season:      1,
		BestVersion: true,
		State:       SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe failed: %v", err)
	}
	metaGW.refreshHits.Store(0)

	if _, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", nil); err != nil {
		t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
	}
	if got := metaGW.refreshHits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 RefreshMediaDetail call in single search round, got %d", got)
	}
}

// 8. applyUserSnapshotRebase 并发修改 ManualTotalEpisode 保留最新值，encodeSubscribeNote 置 false 时清理旧键。
func TestIssue50_RebaseAndEncodeNoteManualTotalEpisode(t *testing.T) {
	sub := &SubscribeRecord{
		ID:                 1,
		ManualTotalEpisode: false,
		Note:               map[string]any{},
	}
	initSnap := cloneSubscribeUserSnapshot(sub)

	// 并发 PUT 将 ManualTotalEpisode 设为 true
	latestTrue := &SubscribeRecord{
		ID:                 1,
		ManualTotalEpisode: true,
		Note:               map[string]any{"manual_total_episode": true},
	}
	applyUserSnapshotRebase(sub, latestTrue, initSnap)
	if !sub.ManualTotalEpisode || sub.Note["manual_total_episode"] != true {
		t.Fatalf("expected rebase to preserve ManualTotalEpisode=true, got %v note=%v", sub.ManualTotalEpisode, sub.Note)
	}

	// 再次并发 PUT 将 ManualTotalEpisode 清回 false
	initSnap2 := cloneSubscribeUserSnapshot(sub)
	latestFalse := &SubscribeRecord{
		ID:                 1,
		ManualTotalEpisode: false,
		Note:               map[string]any{},
	}
	applyUserSnapshotRebase(sub, latestFalse, initSnap2)
	if sub.ManualTotalEpisode {
		t.Fatalf("expected rebase to clear ManualTotalEpisode=false")
	}
	if _, exists := sub.Note["manual_total_episode"]; exists {
		t.Fatalf("expected rebase to delete note.manual_total_episode when false")
	}

	// encodeSubscribeNote 在 ManualTotalEpisode=false 时应清理旧 note.manual_total_episode
	dirty := &SubscribeRecord{
		UserNote:           "keep",
		ManualTotalEpisode: false,
		Note:               map[string]any{"manual_total_episode": true, "user_note": "keep"},
	}
	encoded := encodeSubscribeNote(dirty)
	var decoded map[string]any
	if err := json.Unmarshal([]byte(encoded), &decoded); err != nil {
		t.Fatalf("unmarshal encoded note failed: %v", err)
	}
	if _, exists := decoded["manual_total_episode"]; exists {
		t.Fatalf("encodeSubscribeNote should delete manual_total_episode when false, got %s", encoded)
	}
	if decoded["user_note"] != "keep" {
		t.Fatalf("encodeSubscribeNote should preserve user_note, got %s", encoded)
	}
}

// 9. RefreshActiveTVSeasonTotals 在仍有缺集（未集齐）时自动将 TMDB 新增集数（6 -> 12）同步到未锁定订阅，但绝不改动已锁定订阅。
func TestIssue50_RefreshActiveTVSeasonTotalsExpandsUnfinishedSubAndRespectsLock(t *testing.T) {
	ctx := context.Background()
	repo := newRaceSubscribeRepo()
	metaGW := &issue50DynamicMetaGW{}
	metaGW.setState(makeTVDetail(900509, map[int][]int{1: {1, 2, 3, 4, 5, 6}}, 1, "Returning Series", true), nil)

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		MediaChain: NewMediaChain(nil, metaGW),
	})

	unlockedID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:   "Ongoing Show",
		Year:   "2026",
		Type:   domain.MediaTypeTV,
		TMDBID: 900509,
		Season: 1,
		State:  SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe unlocked failed: %v", err)
	}
	lockedID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:               "Locked Show",
		Year:               "2026",
		Type:               domain.MediaTypeTV,
		TMDBID:             900509,
		Season:             2,
		TotalEpisode:       6,
		ManualTotalEpisode: true,
		State:              SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe locked failed: %v", err)
	}

	// 仅入库 1~2 集（此时 LackEpisode=4 > 0，尚未集齐）
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID: unlockedID,
		TMDBID:      900509,
		Season:      1,
		Episodes:    []int{1, 2},
	}); err != nil {
		t.Fatalf("ingest 1-2 failed: %v", err)
	}

	// TMDB 上游补齐为 12 集
	metaGW.setState(makeTVDetail(900509, map[int][]int{
		1: {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
		2: {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
	}, 2, "Returning Series", true), nil)

	expanded := sc.RefreshActiveTVSeasonTotals(ctx)
	if expanded != 1 {
		t.Fatalf("expected 1 expanded subscribe, got %d", expanded)
	}

	unlockedSub, _ := repo.GetSubscribe(ctx, unlockedID)
	if unlockedSub.TotalEpisode != 12 || unlockedSub.LackEpisode != 10 {
		t.Fatalf("expected unlocked sub expanded to total=12 lack=10, got total=%d lack=%d", unlockedSub.TotalEpisode, unlockedSub.LackEpisode)
	}
	lockedSub, _ := repo.GetSubscribe(ctx, lockedID)
	if lockedSub.TotalEpisode != 6 {
		t.Fatalf("expected locked sub preserved at total=6, got %d", lockedSub.TotalEpisode)
	}
}

// 10. 主动搜索实盘观测到同季第 7 集（TMDB 仍停留在 6 集）时，未锁定订阅自动扩至 7 集并当场选中下载；已锁定订阅不扩集也不下载。
func TestIssue50_ActiveSearchObservesNewEpisodeAndExpandsUnlockedSub(t *testing.T) {
	ctx := context.Background()
	repo := newRaceSubscribeRepo()
	metaGW := &issue50DynamicMetaGW{}
	metaGW.setState(makeTVDetail(900510, map[int][]int{1: {1, 2, 3, 4, 5, 6}}, 1, "Returning Series", true), nil)
	dlGW := &issue50StubDispatcher{}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		MediaChain: NewMediaChain(nil, metaGW),
		Dispatcher: dlGW,
	})

	unlockedID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:   "Frieren Test",
		Year:   "2026",
		Type:   domain.MediaTypeTV,
		TMDBID: 900510,
		Season: 1,
		State:  SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe unlocked failed: %v", err)
	}
	lockedID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:               "Frieren Test",
		Year:               "2026",
		Type:               domain.MediaTypeTV,
		TMDBID:             900510,
		Season:             2,
		TotalEpisode:       6,
		ManualTotalEpisode: true,
		State:              SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe locked failed: %v", err)
	}

	// 主动搜索命中第 7 集，未锁定订阅应自动扩至 7 集并选中下载
	round1, err := sc.ExecuteSubscribeSearch(ctx, unlockedID, "manual", []indexer.SearchResultItem{
		makeEpisodeTorrent("Frieren.Test.S01E07.1080p.WEB-DL", 1, 7),
	})
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch unlocked failed: %v", err)
	}
	if round1.SelectedCount != 1 {
		t.Fatalf("expected unlocked sub to expand and select ep7, got selected=%d skip=%q", round1.SelectedCount, round1.SkipReason)
	}
	uAfter, _ := repo.GetSubscribe(ctx, unlockedID)
	if uAfter.TotalEpisode != 7 {
		t.Fatalf("expected unlocked TotalEpisode=7 after search observation, got %d", uAfter.TotalEpisode)
	}

	// 已锁定订阅搜到 S02E07 时绝不自动扩集
	round2, err := sc.ExecuteSubscribeSearch(ctx, lockedID, "manual", []indexer.SearchResultItem{
		makeEpisodeTorrent("Frieren.Test.S02E07.1080p.WEB-DL", 2, 7),
	})
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch locked failed: %v", err)
	}
	if round2.SelectedCount != 0 {
		t.Fatalf("expected locked sub not to select ep7, got selected=%d", round2.SelectedCount)
	}
	lAfter, _ := repo.GetSubscribe(ctx, lockedID)
	if lAfter.TotalEpisode != 6 {
		t.Fatalf("expected locked TotalEpisode preserved at 6, got %d", lAfter.TotalEpisode)
	}
}
