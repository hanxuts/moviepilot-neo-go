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
		StrmStore:   database,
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

	// 6. Case C：单版本洗版订阅（BestVersion=true）主动搜索 + 本地 MediaInfo 基线同走 best_version 场景
	//    本地已有 1080p（落在 Best_1080P，TierIndex=1），搜索返回 2160p REMUX（落在 Best_4K_REMUX，TierIndex=0）
	//    与 2160p WEB-DL（search 场景放行但 best_version 场景无此档位应淘汰）
	currentXML = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel>
  <item>
    <title>Nova.Chronicle.S01E01.2160p.WEB-DL.H265-GRP</title>
    <guid>urn:mock:best-webdl</guid>
    <link>https://mock.example.com/dl/best-webdl.torrent</link>
    <enclosure url="magnet:?xt=urn:btih:dddddddddddddddddddddddddddddddddddddddd" length="6000000000" type="application/x-bittorrent"/>
  </item>
  <item>
    <title>Nova.Chronicle.S01E01.2160p.BluRay.REMUX.HEVC-GRP</title>
    <guid>urn:mock:best-remux</guid>
    <description>简繁中字</description>
    <link>https://mock.example.com/dl/best-remux.torrent</link>
    <enclosure url="magnet:?xt=urn:btih:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee" length="18000000000" type="application/x-bittorrent"/>
  </item>
</channel></rss>`

	relE1 := "TV/Nova Chronicle (2026)/Season 01/Nova Chronicle - S01E01 - 1080p.mkv"
	if err := database.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
		StorageSlug:  "local",
		MediaKey:     relE1,
		MediaRelPath: relE1,
		ProbeStatus:  "ready",
		FileSize:     1500000000,
		Streams: []domain.MediaStream{
			{Type: "video", Width: 1920, Height: 1080, Codec: "hevc"},
		},
	}); err != nil {
		t.Fatalf("写入本地 MediaInfo 基线失败: %v", err)
	}

	disp.calls = nil
	subBestID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:              "Nova Chronicle",
		Year:              "2026",
		Type:              domain.MediaTypeTV,
		TMDBID:            701003,
		Season:            1,
		TotalEpisode:      1,
		StartEpisode:      1,
		Sites:             []int64{101},
		BestVersion:       true,
		CompletedEpisodes: []int{1},
		ExistingRelPaths:  map[int]string{1: relE1},
		SkipLibraryCheck:  true,
	}, false, false)
	if err != nil {
		t.Fatalf("AddSubscribe(BestVersion) 失败: %v", err)
	}

	roundC, err := sc.ExecuteSubscribeSearch(ctx, subBestID, "force", nil)
	if err != nil {
		t.Fatalf("Case C 洗版主动搜索失败: %v", err)
	}
	if roundC.SelectedCount != 1 || len(disp.calls) != 1 || !strings.Contains(disp.calls[0].Title, "REMUX") {
		t.Fatalf("Case C 应按 best_version 场景拦截 2160p WEB-DL 并选中 2160p REMUX 洗版升级，实际 selected=%d dispatched=%v cands=%+v",
			roundC.SelectedCount, disp.calls, roundC.Candidates)
	}
	var remuxRec *CandidateDecisionRecord
	for i := range roundC.Candidates {
		if strings.Contains(roundC.Candidates[i].Title, "REMUX") {
			remuxRec = &roundC.Candidates[i]
			break
		}
	}
	if remuxRec == nil || remuxRec.TierName != "Best_4K_REMUX" || remuxRec.ExistingScore <= 0 {
		t.Fatalf("Case C 洗版决策账单应走 Best_4K_REMUX 且读取真实本地 1080p 基线分，实际=%+v", remuxRec)
	}
}
