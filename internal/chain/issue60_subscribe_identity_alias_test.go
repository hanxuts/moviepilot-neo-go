package chain

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type issue60StubMetadataGateway struct {
	detailFn    func(ctx context.Context, source, mediaID string, mtype domain.MediaType) (*domain.MediaInfo, error)
	recognizeFn func(ctx context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error)
}

func (g *issue60StubMetadataGateway) SearchMedia(context.Context, string, domain.MediaType, int) ([]domain.MediaInfo, error) {
	return nil, nil
}

func (g *issue60StubMetadataGateway) RecognizeMedia(ctx context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error) {
	if g.recognizeFn != nil {
		return g.recognizeFn(ctx, parsed)
	}
	return nil, nil
}

func (g *issue60StubMetadataGateway) GetMediaDetail(ctx context.Context, source, mediaID string, mtype domain.MediaType) (*domain.MediaInfo, error) {
	if g.detailFn != nil {
		return g.detailFn(ctx, source, mediaID, mtype)
	}
	return nil, nil
}

func (g *issue60StubMetadataGateway) GetEpisodeAirDates(context.Context, int, int, int, string) ([]EpisodeAirDate, error) {
	return nil, nil
}

func (g *issue60StubMetadataGateway) GetEpisodeGroups(context.Context, int) ([]EpisodeGroupSummary, error) {
	return nil, nil
}

func (g *issue60StubMetadataGateway) Discover(context.Context, string, string, map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

type issue60LibChecker struct {
	existing []int
}

func (c issue60LibChecker) CheckLibraryPresence(_ context.Context, _ *SubscribeRecord) (LibraryPresence, error) {
	return LibraryPresence{
		LiveQueried: true,
		SeasonEpisodes: map[int][]int{
			1: append([]int(nil), c.existing...),
		},
	}, nil
}

func TestIssue60_LegacyDoubanOnlySubscribeResolvesAliasesAndSelfHealsTMDBID(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue60_heal.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	repo := NewDBSubscribeRepository(database)
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:              "FX战士久留美",
		Year:              "2026",
		Type:              domain.MediaTypeTV,
		TMDBID:            0,
		DoubanID:          "37923549",
		Season:            1,
		TotalEpisode:      12,
		StartEpisode:      12,
		CompletedEpisodes: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11},
		MissingEpisodes:   map[string][]int{"1": {12}},
		LackEpisode:       1,
		State:             SubscribeStateNew,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe 失败: %v", err)
	}

	ptSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>TestSite</title>
    <item>
      <title>FX Senshi Kurumi chan S01E12 2026 1080p LINETV WEB-DL H264 AAC-ADWeb</title>
      <description>FX Senshi Kurumi chan S01E12 2026 1080p</description>
      <enclosure url="https://example.com/download.php?id=60012" length="886882304" type="application/x-bittorrent" />
      <guid>https://example.com/details.php?id=60012</guid>
      <link>https://example.com/details.php?id=60012</link>
    </item>
  </channel>
</rss>`))
	}))
	defer ptSrv.Close()

	hotDir := t.TempDir()
	_ = writeHotOverlayForTest(t, filepath.Join(hotDir, "sites"), map[string]*indexer.SiteDefinition{
		"127.0.0.1": {
			ID:           "testsite",
			Name:         "TestSite",
			Domain:       "127.0.0.1",
			URL:          ptSrv.URL,
			Public:       true,
			Schema:       "NexusPhp",
			RSSSearchURL: ptSrv.URL + "/rss?q={keyword}",
		},
	})
	bundle, err := indexer.NewBundleRegistry(hotDir)
	if err != nil {
		t.Fatal(err)
	}
	siteRepo := &memSiteRepo{
		sites: []indexer.RuntimeSiteConfig{{
			ID:       1,
			Name:     "TestSite",
			Domain:   "127.0.0.1",
			URL:      ptSrv.URL,
			RSS:      ptSrv.URL + "/rss",
			Public:   true,
			IsActive: true,
			Timeout:  5,
		}},
	}
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	siteChain := NewSiteChain(bundle, nil, nil, nil, siteRepo)
	spiders := indexer.NewSpiderRegistry(ptSrv.Client(), nil)
	engine := indexer.NewSearchEngine(spiders, nil)
	searchChain := NewSearchChain(siteChain, engine, rec, nil)

	meta := &issue60StubMetadataGateway{
		detailFn: func(_ context.Context, source, mediaID string, mtype domain.MediaType) (*domain.MediaInfo, error) {
			if source == "douban" && mediaID == "37923549" {
				return &domain.MediaInfo{
					Source:        "douban",
					Type:          domain.MediaTypeTV,
					Title:         "FX战士久留美",
					EnTitle:       "FX Fighter Kurumi-chan",
					OriginalTitle: "FX戦士くるみちゃん",
					Year:          "2026",
					TMDBID:        311842,
					DoubanID:      "37923549",
					Extra: map[string]any{
						"names": []string{"FX Senshi Kurumi-chan", "FX Senshi Kurumi chan"},
					},
				}, nil
			}
			return nil, nil
		},
		recognizeFn: func(_ context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error) {
			if parsed != nil && strings.Contains(strings.ToLower(parsed.ENName+parsed.Title), "kurumi") {
				return &domain.MediaInfo{
					Type:   domain.MediaTypeTV,
					Title:  "FX战士久留美",
					Year:   "2026",
					TMDBID: 311842,
				}, nil
			}
			return nil, nil
		},
	}
	mediaChain := NewMediaChain(rec, meta)

	disp := &flakyRSSDispatcher{}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:           repo,
		MediaChain:     mediaChain,
		SearchChain:    searchChain,
		Recognizer:     rec,
		Dispatcher:     disp,
		LibraryChecker: issue60LibChecker{existing: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}},
	})

	round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", nil)
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
	}
	if round == nil || len(disp.dispatched) != 1 {
		t.Fatalf("预期命中并推送 1 条 S01E12 种子，实际 dispatched=%v round=%+v", disp.dispatched, round)
	}
	if !strings.Contains(disp.dispatched[0], "FX Senshi Kurumi chan S01E12") {
		t.Fatalf("推送种子标题异常: %s", disp.dispatched[0])
	}

	updated, err := repo.GetSubscribe(ctx, subID)
	if err != nil || updated == nil {
		t.Fatalf("读取回填后订阅失败: %v", err)
	}
	if updated.TMDBID != 311842 {
		t.Fatalf("预期订阅自愈回填 TMDBID=311842，实际=%d", updated.TMDBID)
	}
	var dbMediaSource, dbMediaID string
	if err := database.QueryRow(ctx, `SELECT COALESCE(media_source,''), COALESCE(media_id,'') FROM subscribe WHERE id = ?`, subID).Scan(&dbMediaSource, &dbMediaID); err != nil {
		t.Fatalf("查询 subscribe.media_source/media_id 失败: %v", err)
	}
	if dbMediaSource != "themoviedb" || dbMediaID != "311842" {
		t.Fatalf("预期 subscribe 落库 media_source=themoviedb media_id=311842，实际=%q/%q", dbMediaSource, dbMediaID)
	}
}

func TestIssue60_AddSubscribeCrossSourceBackfillsTMDBIDAndDeduplicates(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue60_add.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	repo := NewDBSubscribeRepository(database)
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	meta := &issue60StubMetadataGateway{
		detailFn: func(_ context.Context, source, mediaID string, mtype domain.MediaType) (*domain.MediaInfo, error) {
			if source == "douban" && mediaID == "37923549" {
				return &domain.MediaInfo{
					Source:        "douban",
					Type:          domain.MediaTypeTV,
					Title:         "FX战士久留美",
					EnTitle:       "FX Fighter Kurumi-chan",
					OriginalTitle: "FX戦士くるみちゃん",
					Year:          "2026",
					TMDBID:        311842,
					DoubanID:      "37923549",
					Seasons:       map[int][]int{1: {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
				}, nil
			}
			return nil, nil
		},
	}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		MediaChain: NewMediaChain(rec, meta),
		Recognizer: rec,
	})

	id, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:     "FX战士久留美",
		Type:     domain.MediaTypeTV,
		DoubanID: "37923549",
		TMDBID:   0,
		Season:   1,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe 失败: %v", err)
	}
	saved, err := repo.GetSubscribe(ctx, id)
	if err != nil || saved == nil {
		t.Fatalf("GetSubscribe 失败: %v", err)
	}
	if saved.TMDBID != 311842 {
		t.Fatalf("预期 AddSubscribe 自动联动回填 TMDBID=311842，实际=%d", saved.TMDBID)
	}
	if saved.TotalEpisode != 12 {
		t.Fatalf("预期 AddSubscribe 自动补全 TotalEpisode=12，实际=%d", saved.TotalEpisode)
	}
	if saved.MediaSource != "themoviedb" || saved.MediaID != "311842" {
		t.Fatalf("预期 saved.MediaSource=themoviedb MediaID=311842，实际=%q/%q", saved.MediaSource, saved.MediaID)
	}

	// 若再次传入同 TMDBID（无 DoubanID），应被防重拦截
	if _, dupErr := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:   "FX战士久留美",
		Type:   domain.MediaTypeTV,
		TMDBID: 311842,
		Season: 1,
	}, true, false); dupErr == nil {
		t.Fatalf("预期同 TMDBID 重复订阅被拦截")
	}

	// 归档后 subscribehistory 也应持久化 media_source/media_id
	if err := repo.ArchiveSubscribe(ctx, saved); err != nil {
		t.Fatalf("ArchiveSubscribe 失败: %v", err)
	}
	var histSource, histID string
	if err := database.QueryRow(ctx, `SELECT COALESCE(media_source,''), COALESCE(media_id,'') FROM subscribehistory WHERE tmdbid = ? LIMIT 1`, 311842).Scan(&histSource, &histID); err != nil {
		t.Fatalf("查询 subscribehistory.media_source/media_id 失败: %v", err)
	}
	if histSource != "themoviedb" || histID != "311842" {
		t.Fatalf("预期 subscribehistory 落库 media_source=themoviedb media_id=311842，实际=%q/%q", histSource, histID)
	}
}

func TestIssue60_RSSAliasesMultiSourceAndNoNegativeCachePollution(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue60_rss_alias.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	repo := NewDBSubscribeRepository(database)
	sub := &SubscribeRecord{
		Name:              "FX战士久留美",
		Year:              "2026",
		Type:              domain.MediaTypeTV,
		TMDBID:            0,
		DoubanID:          "37923549",
		Season:            1,
		TotalEpisode:      12,
		StartEpisode:      12,
		CompletedEpisodes: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11},
		MissingEpisodes:   map[string][]int{"1": {12}},
		LackEpisode:       1,
		State:             SubscribeStateNew,
	}
	subID, err := repo.CreateSubscribe(ctx, sub)
	if err != nil {
		t.Fatalf("CreateSubscribe 失败: %v", err)
	}
	sub.ID = subID

	var calls atomic.Int32
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	meta := &issue60StubMetadataGateway{
		detailFn: func(_ context.Context, source, mediaID string, mtype domain.MediaType) (*domain.MediaInfo, error) {
			if source != "douban" || mediaID != "37923549" {
				return nil, nil
			}
			if calls.Add(1) == 1 {
				return nil, errors.New("transient metadata timeout")
			}
			return &domain.MediaInfo{
				Source:        "douban",
				Type:          domain.MediaTypeTV,
				Title:         "FX战士久留美",
				EnTitle:       "FX Fighter Kurumi-chan",
				OriginalTitle: "FX戦士くるみちゃん",
				Year:          "2026",
				TMDBID:        311842,
				DoubanID:      "37923549",
				Extra: map[string]any{
					"names": []string{"FX Senshi Kurumi-chan", "FX Senshi Kurumi chan"},
				},
			}, nil
		},
	}

	disp := &flakyRSSDispatcher{}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		MediaChain: NewMediaChain(rec, meta),
		Recognizer: rec,
		Dispatcher: disp,
	})

	// 1. 首次瞬时失败：不得写入 6 小时负缓存
	aliases1 := sc.collectSubscribeRSSAliases(ctx, sub)
	if len(aliases1) != 0 {
		t.Fatalf("首次瞬时失败预期返回空别名，实际=%v", aliases1)
	}
	sc.aliasMu.RLock()
	_, hasNegCache := sc.aliasCache["电视剧:douban:37923549"]
	sc.aliasMu.RUnlock()
	if hasNegCache {
		t.Fatalf("GetDetail 瞬时失败时不应写入 6h 负缓存")
	}

	// 2. 恢复正常后，RSS 批处理应能拉取罗马音别名并成功命中 TestSite 的罗马音种子
	rssTor := domain.TorrentInfo{
		SiteID:      1,
		SiteName:    "TestSite",
		Title:       "FX Senshi Kurumi chan S01E12 2026 1080p LINETV WEB-DL H264 AAC-ADWeb",
		Description: "FX Senshi Kurumi chan S01E12 2026 1080p",
		Enclosure:   "https://example.com/download.php?id=60012",
		PageURL:     "https://example.com/details.php?id=60012",
		InfoHash:    "issue60rsshash0012",
		Size:        886882304,
	}
	matched, err := sc.ProcessRSSBatchWithSubs(ctx, []domain.TorrentInfo{rssTor}, []*SubscribeRecord{sub})
	if err != nil {
		t.Fatalf("ProcessRSSBatchWithSubs 失败: %v", err)
	}
	if matched != 1 || len(disp.dispatched) != 1 {
		t.Fatalf("预期 RSS 命中并推送 1 条罗马音种子，实际 matched=%d dispatched=%v", matched, disp.dispatched)
	}
	if calls.Load() < 2 {
		t.Fatalf("预期恢复后重新拉取详情，实际 calls=%d", calls.Load())
	}
	callsAfterSuccess := calls.Load()
	aliases2 := sc.collectSubscribeRSSAliases(ctx, sub)
	if len(aliases2) == 0 {
		t.Fatalf("预期命中 6h 缓存返回罗马音别名")
	}
	if calls.Load() != callsAfterSuccess {
		t.Fatalf("预期命中 6h 缓存不再重复请求 GetDetail，before=%d after=%d", callsAfterSuccess, calls.Load())
	}
}
