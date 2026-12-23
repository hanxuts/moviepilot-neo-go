package chain

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type stubOverlayDispatcher struct {
	mu      sync.Mutex
	records []struct {
		subID int64
		title string
	}
}

func (d *stubOverlayDispatcher) DispatchDownload(_ context.Context, sub *SubscribeRecord, tor domain.TorrentInfo, _ string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.records = append(d.records, struct {
		subID int64
		title string
	}{subID: sub.ID, title: tor.Title})
	return "hash_" + time.Now().Format("150405.000000000"), nil
}

func (d *stubOverlayDispatcher) CancelDownload(context.Context, string, string, bool) error {
	return nil
}

func (d *stubOverlayDispatcher) ListActiveDownloads(context.Context) ([]StalledDownloadItem, error) {
	return nil, nil
}

func TestOverlayChainFixes_OV03_OVC01_RSSDirectivesNotBypassed(t *testing.T) {
	ctx := context.Background()

	t.Run("no-global屏蔽全局替换与全局偏移", func(t *testing.T) {
		_, subRepo, closeDB := openFix2KChainDB(t)
		defer closeDB()

		eng := metainfo.NewEngine(metainfo.ParseOptions{
			CustomIdentifiers: []string{
				`TargetShow => BlockedWrongShow`,
				`SharedTitle <> 1080p >> EP+12`,
			},
		})
		rec := &countingRSSRecognizer{base: eng}

		sub1ID, err := subRepo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:         "TargetShow",
			Type:         domain.MediaTypeTV,
			TMDBID:       901001,
			Season:       1,
			TotalEpisode: 12,
			LackEpisode:  12,
			State:        SubscribeStateRunning,
			CustomWords:  "@no-global",
		})
		if err != nil {
			t.Fatal(err)
		}
		sub2ID, err := subRepo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:         "SharedTitle",
			Type:         domain.MediaTypeTV,
			TMDBID:       901002,
			Season:       1,
			TotalEpisode: 12,
			LackEpisode:  12,
			State:        SubscribeStateRunning,
			CustomWords:  "@no-global",
		})
		if err != nil {
			t.Fatal(err)
		}

		disp := &stubOverlayDispatcher{}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       subRepo,
			Recognizer: rec,
			SubLock:    keylock.NewSubscribeLock(),
			Dispatcher: disp,
		})

		matched, err := sc.ProcessRSSBatch(ctx, []domain.TorrentInfo{
			{
				SiteID:      1,
				SiteName:    "TestSite",
				Title:       "TargetShow.S01E05.1080p.WEB-DL-GRP",
				Description: "TargetShow | 第05集",
				Enclosure:   "https://example.test/t1.torrent",
				Size:        1024 * 1024 * 500,
			},
			{
				SiteID:      1,
				SiteName:    "TestSite",
				Title:       "SharedTitle.S01E01.1080p.WEB-DL-GRP",
				Description: "SharedTitle | 第01集",
				Enclosure:   "https://example.test/t2.torrent",
				Size:        1024 * 1024 * 500,
			},
		})
		if err != nil {
			t.Fatalf("ProcessRSSBatch 失败: %v", err)
		}
		if matched != 2 {
			t.Fatalf("期望 2 条 @no-global 订阅均命中 RSS，实际 matched=%d (parseExtraCalls=%d)", matched, rec.parseExtraCalls.Load())
		}
		if rec.parseExtraCalls.Load() < 2 {
			t.Fatalf("期望触发 ParseWithExtra >=2，实际=%d", rec.parseExtraCalls.Load())
		}
		// 核实 sub1 和 sub2 各自均有派发记录，且 sub2 的租约是 E01 而非被全局 EP+12 污染的 E13
		var gotSub1, gotSub2 bool
		for _, r := range disp.records {
			if r.subID == sub1ID {
				gotSub1 = true
			}
			if r.subID == sub2ID {
				gotSub2 = true
			}
		}
		if !gotSub1 || !gotSub2 {
			t.Fatalf("期望两条 @no-global 订阅均触发派发，实际=%+v", disp.records)
		}
		leases := sc.ActiveLeasesSnapshot()
		for _, l := range leases {
			if l.Key.SubscribeID == sub2ID && l.Key.Episode == 13 {
				t.Fatalf("@no-global 未屏蔽全局 EP+12 偏移，租约错记为 E13: %+v", l)
			}
		}
	})

	t.Run("@global级联触发二次替换规则", func(t *testing.T) {
		_, subRepo, closeDB := openFix2KChainDB(t)
		defer closeDB()

		eng := metainfo.NewEngine(metainfo.ParseOptions{
			CustomIdentifiers: []string{`RawAlias => MidAlias`},
		})
		rec := &countingRSSRecognizer{base: eng}

		if _, err := subRepo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:         "FinalTarget",
			Type:         domain.MediaTypeTV,
			TMDBID:       901003,
			Season:       1,
			TotalEpisode: 12,
			LackEpisode:  12,
			State:        SubscribeStateRunning,
			CustomWords:  "@global\nMidAlias => FinalTarget",
		}); err != nil {
			t.Fatal(err)
		}

		disp := &stubOverlayDispatcher{}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       subRepo,
			Recognizer: rec,
			SubLock:    keylock.NewSubscribeLock(),
			Dispatcher: disp,
		})

		matched, err := sc.ProcessRSSBatch(ctx, []domain.TorrentInfo{
			{
				SiteID:    1,
				SiteName:  "TestSite",
				Title:     "RawAlias.S01E01.1080p.WEB-DL-GRP",
				Enclosure: "https://example.test/t3.torrent",
				Size:      1024 * 1024 * 500,
			},
		})
		if err != nil {
			t.Fatalf("ProcessRSSBatch 失败: %v", err)
		}
		if matched != 1 {
			t.Fatalf("@global 级联替换未在 RSS 命中，matched=%d parseExtraCalls=%d", matched, rec.parseExtraCalls.Load())
		}
	})
}

func TestOverlayChainFixes_OVC02_SearchEngineAppliesSubCustomWords(t *testing.T) {
	ctx := context.Background()
	eng := metainfo.NewEngine(metainfo.ParseOptions{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>MockSite</title>
<item>
  <title>UnrelatedAlias.S02E01.1080p.WEB-DL.H264-GRP</title>
  <description>葬送的芙莉莲 第01集</description>
  <enclosure url="https://example.test/1.torrent" length="838860800" type="application/x-bittorrent" />
  <guid>https://example.test/details.php?id=1</guid>
</item>
</channel></rss>`))
	}))
	defer srv.Close()

	spiders := indexer.NewSpiderRegistry(srv.Client(), nil)
	searchEng := indexer.NewSearchEngine(spiders, nil)

	s1 := 1
	items := searchEng.Search(ctx, indexer.SearchRequest{
		Keywords: []string{"UnrelatedAlias"},
		Sites: []*indexer.ResolvedSite{{
			Def: indexer.SiteDefinition{
				Name:         "MockSite",
				Domain:       "mock.test",
				URL:          srv.URL,
				RSSSearchURL: srv.URL + "/rss?q={keyword}",
				Public:       true,
			},
			Runtime: indexer.RuntimeSiteConfig{ID: 1, Name: "MockSite", Domain: "mock.test", URL: srv.URL, Timeout: 5, IsActive: true},
		}},
		MediaType:        domain.MediaTypeTV,
		RequireSeason:    &s1,
		ExpectedTMDBID:   209867,
		ExpectedMedia:    &domain.MediaInfo{TMDBID: 209867, Title: "Frieren", Type: domain.MediaTypeTV},
		DisableFilter:    true,
		Recognizer:       eng,
		ExtraCustomWords: []string{`UnrelatedAlias\.S02 => Frieren.S01`},
	}, nil)

	if len(items) != 1 {
		t.Fatalf("SearchEngine 未在预裁前应用 ExtraCustomWords，期望保留 1 条候选，实际 len=%d", len(items))
	}
	if items[0].Parsed == nil || items[0].Parsed.BeginSeason == nil || *items[0].Parsed.BeginSeason != 1 {
		t.Fatalf("候选未被纠偏到 S01: parsed=%+v", items[0].Parsed)
	}
}

func TestOverlayChainFixes_OVC03_L2TorrentPrecheckAppliesSubCustomWords(t *testing.T) {
	ctx := context.Background()
	eng := metainfo.NewEngine(metainfo.ParseOptions{
		CustomIdentifiers: []string{`GlobalShow <> 1080p >> EP+20`},
	})

	t.Run("订阅私有偏移在.torrent单文件与批量预检均生效", func(t *testing.T) {
		sub := &SubscribeRecord{
			ID:           101,
			Name:         "SplitShow",
			Type:         domain.MediaTypeTV,
			Season:       1,
			TotalEpisode: 24,
			CustomWords:  "SplitShow <> 1080p >> EP+12",
		}
		kind, eps := classifyTVTorrentFile(ctx, "SplitShow.S01E01.1080p.WEB-DL.H264-GRP.mkv", 500*1024*1024, 1, sub, eng)
		if kind != tvFileTargetSeason || len(eps) != 1 || eps[0] != 13 {
			t.Fatalf("classifyTVTorrentFile 丢弃了 sub.CustomWords 偏移: kind=%v eps=%v, want=[13]", kind, eps)
		}
	})

	t.Run("订阅@no-global在.torrent预检隔离全局偏移", func(t *testing.T) {
		sub := &SubscribeRecord{
			ID:           102,
			Name:         "GlobalShow",
			Type:         domain.MediaTypeTV,
			Season:       1,
			TotalEpisode: 12,
			CustomWords:  "@no-global",
		}
		kind, eps := classifyTVTorrentFile(ctx, "GlobalShow.S01E01.1080p.WEB-DL.H264-GRP.mkv", 500*1024*1024, 1, sub, eng)
		if kind != tvFileTargetSeason || len(eps) != 1 || eps[0] != 1 {
			t.Fatalf("classifyTVTorrentFile 丢弃了 @no-global: kind=%v eps=%v, want=[1]", kind, eps)
		}
	})
}
