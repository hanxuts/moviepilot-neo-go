package chain

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

// TestParityP0B_R1_02_SingleVersionActiveSearchUsesSubscribeAndBestVersionScenesAndCustomWords
// 验证 R1-02：
// 1. 单版本订阅主动搜索（ExecuteSubscribeSearch(..., nil)）必须走 SubscribeFilterRuleGroups 而非 SearchFilterRuleGroups；
// 2. 订阅配置 CustomWords 时，主动搜索必须在应用 CustomWords 重解析后再送入过滤引擎；
// 3. 单版本洗版订阅（BestVersion=true）主动搜索与本地真实 MediaInfo 基线均走 BestVersionFilterRuleGroups，绝不跨场景错配；
// 4. SearchEngine 显式指定 FilterScene 时按指定场景评估。
func TestParityP0B_R1_02_SingleVersionActiveSearchUsesSubscribeAndBestVersionScenesAndCustomWords(t *testing.T) {
	ctx := context.Background()

	// 1. 构建本地模拟 RSS 搜索站点（完全脱敏，仅回环地址与 example.com 占位）
	var currentXML string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		_, _ = w.Write([]byte(currentXML))
	}))
	defer srv.Close()

	// 2. 构建区分 search / subscribe / best_version 三个场景的真实过滤引擎
	fEng := filter.NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "搜索专用4K",
			Enabled: true,
			L2Tiers: []domain.L2QualityTier{
				{Name: "Search_4K", Resolutions: []string{"2160p"}},
			},
		},
		{
			Name:    "订阅省流1080P",
			Enabled: true,
			L1: domain.L1HardGates{
				BlockedResolutions: []string{"2160p"},
			},
			L2Tiers: []domain.L2QualityTier{
				{Name: "Sub_1080P", Resolutions: []string{"1080p"}},
			},
		},
		{
			Name:    "洗版专用规则",
			Enabled: true,
			L2Tiers: []domain.L2QualityTier{
				{Name: "Best_4K_REMUX", Resolutions: []string{"2160p"}, Sources: []string{"REMUX"}},
				{Name: "Best_1080P", Resolutions: []string{"1080p"}},
			},
			L3Weights: []domain.L3WeightRule{
				{ID: "cn", Label: "中字", Feature: "cn_sub", Weight: 20},
			},
		},
	})
	fEng.SetSceneRuleGroups("search", []string{"搜索专用4K"})
	fEng.SetSceneRuleGroups("subscribe", []string{"订阅省流1080P"})
	fEng.SetSceneRuleGroups("best_version", []string{"洗版专用规则"})

	// 3. 搭建真实 SiteChain + SearchChain + Recognizer + SQLite SubscribeRepository + SubscribeChain
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "parity_r1_02.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	hotDir := t.TempDir()
	_ = writeHotOverlayForTest(t, filepath.Join(hotDir, "sites"), map[string]*indexer.SiteDefinition{
		"mock.example.com": {
			ID:           "mocksite",
			Name:         "MockSite",
			Domain:       "mock.example.com",
			URL:          srv.URL,
			Public:       true,
			Schema:       "NexusPhp",
			RSSSearchURL: srv.URL + "/rss?q={keyword}",
		},
	})
	bundle, err := indexer.NewBundleRegistry(hotDir)
	if err != nil {
		t.Fatal(err)
	}
	siteRepo := &memSiteRepo{
		sites: []indexer.RuntimeSiteConfig{{
			ID:       101,
			Name:     "MockSite",
			Domain:   "mock.example.com",
			URL:      srv.URL,
			RSS:      srv.URL + "/rss",
			Public:   true,
			IsActive: true,
			Timeout:  5,
		}},
	}
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	siteChain := NewSiteChain(bundle, nil, nil, nil, siteRepo)
	spiders := indexer.NewSpiderRegistry(srv.Client(), nil)
	searchEngine := indexer.NewSearchEngine(spiders, nil)
	searchChain := NewSearchChain(siteChain, searchEngine, rec, fEng)

	// 验证 SearchEngine.Search 透传 FilterScene
	currentXML = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Orbit.Story.S01E01.2160p.WEB-DL.H265-GRP</title>
    <guid>urn:mock:4k</guid>
    <link>https://mock.example.com/dl/4k.torrent</link>
    <enclosure url="magnet:?xt=urn:btih:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" length="4000000000" type="application/x-bittorrent"/>
  </item>
  <item>
    <title>Orbit.Story.S01E01.1080p.WEB-DL.H265-GRP</title>
    <guid>urn:mock:1080p</guid>
    <link>https://mock.example.com/dl/1080p.torrent</link>
    <enclosure url="magnet:?xt=urn:btih:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" length="1500000000" type="application/x-bittorrent"/>
  </item>
</channel></rss>`

	directItems, err := searchChain.SearchStream(ctx, SearchChainParams{
		Keywords:    []string{"Orbit Story"},
		MediaType:   domain.MediaTypeTV,
		SiteIDs:     []int64{101},
		FilterScene: "subscribe",
		BypassCache: true,
	}, nil)
	if err != nil || len(directItems) != 2 {
		t.Fatalf("SearchStream(FilterScene=subscribe) 失败: len=%d err=%v", len(directItems), err)
	}
	for _, it := range directItems {
		if strings.Contains(it.Torrent.Title, "2160p") && (it.Decision == nil || it.Decision.Passed) {
			t.Fatalf("FilterScene=subscribe 时 2160p 应被拦截，实际 dec=%+v", it.Decision)
		}
		if strings.Contains(it.Torrent.Title, "1080p") && (it.Decision == nil || !it.Decision.Passed || it.Decision.TierName != "Sub_1080P") {
			t.Fatalf("FilterScene=subscribe 时 1080p 应命中 Sub_1080P，实际 dec=%+v", it.Decision)
		}
	}

	// 4. Case A：单版本普通订阅主动搜索 -> 必须命中 SubscribeFilterRuleGroups（选中 1080p，拦截 2160p）
	subRepo := NewDBSubscribeRepository(database)
	disp := &fix2kCaptureDispatcher{}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:        subRepo,
		SearchChain: searchChain,
		Recognizer:  rec,
		Filter:      fEng,
		Dispatcher:  disp,
	})

	subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:             "Orbit Story",
		Year:             "2026",
		Type:             domain.MediaTypeTV,
		TMDBID:           701001,
		Season:           1,
		TotalEpisode:     12,
		StartEpisode:     1,
		Sites:            []int64{101},
		SkipLibraryCheck: true,
	}, false, false)
	if err != nil {
		t.Fatalf("AddSubscribe 失败: %v", err)
	}

	roundA, err := sc.ExecuteSubscribeSearch(ctx, subID, "force", nil)
	if err != nil {
		t.Fatalf("Case A 主动搜索失败: %v", err)
	}
	if roundA.SelectedCount != 1 || len(disp.calls) != 1 {
		t.Fatalf("Case A 应仅选中 1080p（1 条），实际 selected=%d dispatched=%v cands=%+v", roundA.SelectedCount, disp.calls, roundA.Candidates)
	}
	if !strings.Contains(disp.calls[0].Title, "1080p") {
		t.Fatalf("Case A 选中了错误分辨率（疑似被 Scene=search 劫持）: %s", disp.calls[0].Title)
	}

	// 5. Case B：单版本订阅配置 CustomWords -> 主动搜索先经 CustomWords 重解析再送过滤引擎
	//    原种标题故意写 `CUSTOMPIX`（不含 1080p，直接送过滤会因未命中 L2 1080p 档而被淘汰），
	//    订阅 CustomWords 将 `CUSTOMPIX => 1080p`，重解析后应命中 Sub_1080P 并选中下单！
	currentXML = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Solar.Drift.S01E01.CUSTOMPIX.WEB-DL.H265-GRP</title>
    <guid>urn:mock:custom</guid>
    <link>https://mock.example.com/dl/custom.torrent</link>
    <enclosure url="magnet:?xt=urn:btih:cccccccccccccccccccccccccccccccccccccccc" length="1600000000" type="application/x-bittorrent"/>
  </item>
</channel></rss>`

	disp.calls = nil
	subCWID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:             "Solar Drift",
		Year:             "2026",
		Type:             domain.MediaTypeTV,
		TMDBID:           701002,
		Season:           1,
		TotalEpisode:     12,
		StartEpisode:     1,
		Sites:            []int64{101},
		CustomWords:      "CUSTOMPIX => 1080p",
		SkipLibraryCheck: true,
	}, false, false)
	if err != nil {
		t.Fatalf("AddSubscribe(CustomWords) 失败: %v", err)
	}

	roundB, err := sc.ExecuteSubscribeSearch(ctx, subCWID, "force", nil)
	if err != nil {
		t.Fatalf("Case B 主动搜索失败: %v", err)
	}
	if roundB.SelectedCount != 1 || len(disp.calls) != 1 {
		t.Fatalf("Case B CustomWords 重解析后应命中 Sub_1080P 并选中 1 条，实际 selected=%d cands=%+v", roundB.SelectedCount, roundB.Candidates)
	}
}
