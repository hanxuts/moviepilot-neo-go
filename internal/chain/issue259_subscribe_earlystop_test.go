package chain

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func buildIssue259RSSXML(items ...string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>TestSite</title>%s</channel></rss>`, strings.Join(items, ""))
}

func makeIssue259RSSItem(id int, title, desc string) string {
	return fmt.Sprintf(`<item>
      <title>%s</title>
      <description>%s</description>
      <enclosure url="https://site.example.com/download.php?id=%d" length="1073741824" type="application/x-bittorrent" />
      <guid>https://site.example.com/details.php?id=%d</guid>
      <link>https://site.example.com/details.php?id=%d</link>
    </item>`, title, desc, id, id, id)
}

func TestIssue259_SubscribeChainPassesRequireEpisodesAndFindsEnglishOnlyEpisodes(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue259_sub.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	repo := NewDBSubscribeRepository(database)
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:              "星辰物语",
		Year:              "2026",
		Type:              domain.MediaTypeTV,
		TMDBID:            991234,
		IMDBID:            "tt9912345",
		Season:            1,
		TotalEpisode:      5,
		StartEpisode:      1,
		CompletedEpisodes: []int{1, 2, 3},
		MissingEpisodes:   map[string][]int{"1": {4, 5}},
		LackEpisode:       2,
		State:             SubscribeStateNew,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe 失败: %v", err)
	}

	var mu sync.Mutex
	var requestedKeywords []string
	ptSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kw := r.URL.Query().Get("q")
		mu.Lock()
		requestedKeywords = append(requestedKeywords, kw)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		switch kw {
		case "星辰物语":
			_, _ = w.Write([]byte(buildIssue259RSSXML(
				makeIssue259RSSItem(25901, "Starlight Chronicles S01E01 2026 1080p WEB-DL H265-TEST", "星辰物语 第一季 第01集"),
				makeIssue259RSSItem(25902, "Starlight Chronicles S01E02 2026 1080p WEB-DL H265-TEST", "星辰物语 第一季 第02集"),
				makeIssue259RSSItem(25903, "Starlight Chronicles S01E03 2026 1080p WEB-DL H265-TEST", "星辰物语 第一季 第03集"),
			)))
		case "Starlight Chronicles":
			_, _ = w.Write([]byte(buildIssue259RSSXML(
				makeIssue259RSSItem(25901, "Starlight Chronicles S01E01 2026 1080p WEB-DL H265-TEST", ""),
				makeIssue259RSSItem(25902, "Starlight Chronicles S01E02 2026 1080p WEB-DL H265-TEST", ""),
				makeIssue259RSSItem(25903, "Starlight Chronicles S01E03 2026 1080p WEB-DL H265-TEST", ""),
				makeIssue259RSSItem(25904, "Starlight Chronicles S01E04 2026 1080p WEB-DL H265-TEST", ""),
				makeIssue259RSSItem(25905, "Starlight Chronicles S01E05 2026 1080p WEB-DL H265-TEST", ""),
			)))
		default:
			_, _ = w.Write([]byte(buildIssue259RSSXML()))
		}
	}))
	defer ptSrv.Close()

	hotDir := t.TempDir()
	_ = writeHotOverlayForTest(t, filepath.Join(hotDir, "sites"), map[string]*indexer.SiteDefinition{
		"site.example.com": {
			ID:           "testsite",
			Name:         "TestSite",
			Domain:       "site.example.com",
			URL:          ptSrv.URL,
			Public:       true,
			Language:     "zh",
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
			Domain:   "site.example.com",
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
		detailFn: func(_ context.Context, _ string, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
			return &domain.MediaInfo{
				Source:        "themoviedb",
				Type:          domain.MediaTypeTV,
				Title:         "星辰物语",
				EnTitle:       "Starlight Chronicles",
				OriginalTitle: "星辰物语",
				Year:          "2026",
				TMDBID:        991234,
				IMDBID:        "tt9912345",
				Seasons:       map[int][]int{1: {1, 2, 3, 4, 5}},
			}, nil
		},
		recognizeFn: func(_ context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error) {
			if parsed != nil && strings.Contains(strings.ToLower(parsed.ENName+parsed.Title), "starlight") {
				return &domain.MediaInfo{
					Type:    domain.MediaTypeTV,
					Title:   "星辰物语",
					EnTitle: "Starlight Chronicles",
					Year:    "2026",
					TMDBID:  991234,
					IMDBID:  "tt9912345",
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
		LibraryChecker: issue60LibChecker{existing: []int{1, 2, 3}},
	})

	round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", nil)
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
	}
	if round == nil {
		t.Fatal("期望返回非空订阅搜索轮次结果")
	}

	mu.Lock()
	gotKeywords := append([]string(nil), requestedKeywords...)
	mu.Unlock()
	if len(gotKeywords) != 2 || gotKeywords[0] != "星辰物语" || gotKeywords[1] != "Starlight Chronicles" {
		t.Fatalf("订阅缺 E04-E05 时应先搜中文再搜英文补齐并早停跳过 tt9912345，实际请求=%v", gotKeywords)
	}
	if len(disp.dispatched) != 2 {
		t.Fatalf("期望仅推送缺失的 E04 与 E05 共 2 条种子，实际 dispatched=%v", disp.dispatched)
	}
	joined := strings.Join(disp.dispatched, " | ")
	if !strings.Contains(joined, "S01E04") || !strings.Contains(joined, "S01E05") {
		t.Fatalf("推送结果未包含仅英文标题的 S01E04 与 S01E05: %v", disp.dispatched)
	}

	// 洗版订阅不传入固定缺失集早停阈值：即使中文关键词已覆盖缺失集 E04-E05，仍继续搜英文主别名并早停跳过 IMDb
	subBestID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:              "星辰物语",
		Year:              "2026",
		Type:              domain.MediaTypeTV,
		TMDBID:            991234,
		IMDBID:            "tt9912345",
		Season:            1,
		TotalEpisode:      5,
		StartEpisode:      1,
		CompletedEpisodes: []int{1, 2, 3},
		MissingEpisodes:   map[string][]int{"1": {4, 5}},
		LackEpisode:       2,
		BestVersion:       true,
		State:             SubscribeStateNew,
	})
	if err != nil {
		t.Fatalf("CreateSubscribe(BestVersion) 失败: %v", err)
	}

	var bestMu sync.Mutex
	var bestKeywords []string
	bestSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		kw := r.URL.Query().Get("q")
		bestMu.Lock()
		bestKeywords = append(bestKeywords, kw)
		bestMu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		switch kw {
		case "星辰物语":
			_, _ = w.Write([]byte(buildIssue259RSSXML(
				makeIssue259RSSItem(25914, "Starlight Chronicles S01E04 2026 1080p WEB-DL H264-TEST", "星辰物语 第一季 第04集"),
				makeIssue259RSSItem(25915, "Starlight Chronicles S01E05 2026 1080p WEB-DL H264-TEST", "星辰物语 第一季 第05集"),
			)))
		case "Starlight Chronicles":
			_, _ = w.Write([]byte(buildIssue259RSSXML(
				makeIssue259RSSItem(25924, "Starlight Chronicles S01E04 2026 2160p WEB-DL H265-TEST", ""),
				makeIssue259RSSItem(25925, "Starlight Chronicles S01E05 2026 2160p WEB-DL H265-TEST", ""),
			)))
		default:
			_, _ = w.Write([]byte(buildIssue259RSSXML()))
		}
	}))
	defer bestSrv.Close()

	bestHotDir := t.TempDir()
	_ = writeHotOverlayForTest(t, filepath.Join(bestHotDir, "sites"), map[string]*indexer.SiteDefinition{
		"site.example.com": {
			ID:           "testsite-best",
			Name:         "TestSite",
			Domain:       "site.example.com",
			URL:          bestSrv.URL,
			Public:       true,
			Language:     "zh",
			Schema:       "NexusPhp",
			RSSSearchURL: bestSrv.URL + "/rss?q={keyword}",
		},
	})
	bestBundle, err := indexer.NewBundleRegistry(bestHotDir)
	if err != nil {
		t.Fatal(err)
	}
	bestSiteRepo := &memSiteRepo{
		sites: []indexer.RuntimeSiteConfig{{
			ID:       2,
			Name:     "TestSite",
			Domain:   "site.example.com",
			URL:      bestSrv.URL,
			RSS:      bestSrv.URL + "/rss",
			Public:   true,
			IsActive: true,
			Timeout:  5,
		}},
	}
	bestSearchChain := NewSearchChain(NewSiteChain(bestBundle, nil, nil, nil, bestSiteRepo), indexer.NewSearchEngine(indexer.NewSpiderRegistry(bestSrv.Client(), nil), nil), rec, nil)
	bestDisp := &flakyRSSDispatcher{}
	bestSC := NewSubscribeChain(SubscribeChainDeps{
		Repo:           repo,
		MediaChain:     mediaChain,
		SearchChain:    bestSearchChain,
		Recognizer:     rec,
		Dispatcher:     bestDisp,
		LibraryChecker: issue60LibChecker{existing: []int{1, 2, 3}},
	})

	if _, err := bestSC.ExecuteSubscribeSearch(ctx, subBestID, "manual", nil); err != nil {
		t.Fatalf("ExecuteSubscribeSearch(BestVersion) 失败: %v", err)
	}
	bestMu.Lock()
	gotBestKeywords := append([]string(nil), bestKeywords...)
	bestMu.Unlock()
	if len(gotBestKeywords) != 2 || gotBestKeywords[0] != "星辰物语" || gotBestKeywords[1] != "Starlight Chronicles" {
		t.Fatalf("洗版订阅不应因中文已覆盖缺集而跳过英文主别名，且中英双主词后应早停跳过 IMDb，实际请求=%v", gotBestKeywords)
	}
}
