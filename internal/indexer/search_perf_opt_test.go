package indexer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type batchTrackingRecognizer struct {
	batchCalls  atomic.Int32
	singleCalls atomic.Int32
}

func (r *batchTrackingRecognizer) Parse(_ context.Context, title, _ string, _ []string, _ bool) (*domain.ParsedMedia, error) {
	r.singleCalls.Add(1)
	return &domain.ParsedMedia{Title: title, Type: domain.MediaTypeMovie, Year: "2024"}, nil
}

func (r *batchTrackingRecognizer) ParseBatch(_ context.Context, items []domain.RecognizeInput) ([]*domain.ParsedMedia, error) {
	r.batchCalls.Add(1)
	out := make([]*domain.ParsedMedia, len(items))
	for i, it := range items {
		out[i] = &domain.ParsedMedia{
			Title: it.Title,
			Type:  domain.MediaTypeMovie,
			Year:  "2024",
		}
	}
	return out, nil
}

func TestSearchEngine_RateLimitWaitOutsideSemAndCacheHitSkipsPersistAndBatchParse(t *testing.T) {
	sentinel := NewSiteHealthSentinel(nil)
	var persistCount atomic.Int32
	sentinel.SetPersistHook(func(_ string, ok bool, _ string) {
		if ok {
			persistCount.Add(1)
		}
	})

	// 让 slow.pt 先触发一次 1.5s 的流控等待窗口
	if limited, _ := sentinel.WaitRateLimit(context.Background(), "slow.pt", 0, 0, 2, 3*time.Second); limited {
		t.Fatal("首次请求不应被限流")
	}

	var fastDoneAt atomic.Int64
	var slowCalls atomic.Int32
	var fastCalls atomic.Int32
	spiders := NewSpiderRegistry(nil, nil)
	spiders.register(&funcSpider{
		schema: "stub_perf_opt",
		fn: func(_ context.Context, site *ResolvedSite, kw string, _ domain.MediaType, _ string, page int) (SpiderResult, error) {
			if site.Def.Domain == "slow.pt" {
				slowCalls.Add(1)
				return SpiderResult{
					PageSize: 2,
					Torrents: []domain.TorrentInfo{
						{SiteDomain: "slow.pt", SiteName: "Slow", Title: "Dune.2024.1080p", InfoHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
						{SiteDomain: "slow.pt", SiteName: "Slow", Title: "Dune.2024.2160p", InfoHash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
					},
				}, nil
			}
			fastCalls.Add(1)
			fastDoneAt.Store(time.Now().UnixNano())
			return SpiderResult{
				PageSize: 50,
				Torrents: []domain.TorrentInfo{
					{SiteDomain: "fast.pt", SiteName: "Fast", Title: "Dune.2024.REMUX", InfoHash: "cccccccccccccccccccccccccccccccccccccccc"},
					{SiteDomain: "fast.pt", SiteName: "Fast", Title: "Dune.2024.WEB-DL", InfoHash: "dddddddddddddddddddddddddddddddddddddddd"},
				},
			}, nil
		},
	})

	eng := NewSearchEngine(spiders, sentinel)
	rec := &batchTrackingRecognizer{}
	slowSite := &ResolvedSite{
		Def:     SiteDefinition{Domain: "slow.pt", Name: "Slow", Schema: "stub_perf_opt"},
		Runtime: RuntimeSiteConfig{ID: 1, Name: "Slow", Domain: "slow.pt", IsActive: true, LimitSeconds: 2},
	}
	fastSite := &ResolvedSite{
		Def:     SiteDefinition{Domain: "fast.pt", Name: "Fast", Schema: "stub_perf_opt"},
		Runtime: RuntimeSiteConfig{ID: 2, Name: "Fast", Domain: "fast.pt", IsActive: true},
	}

	// MaxConcurrency=1：如果 slow.pt 在持有 sem 期间睡 2s，fast.pt 将被拖慢 >1.5s；
	// 挪出 sem 后，fast.pt 应在 <400ms 内完成抓取！
	start := time.Now()
	items := eng.Search(context.Background(), SearchRequest{
		Keywords:         []string{"Dune"},
		Sites:            []*ResolvedSite{slowSite, fastSite},
		MaxConcurrency:   1,
		RateLimitMaxWait: 3 * time.Second,
		Recognizer:       rec,
	}, nil)
	if len(items) < 4 {
		t.Fatalf("期望返回 4 条结果，实际=%d", len(items))
	}
	fastElapsed := time.Duration(fastDoneAt.Load() - start.UnixNano())
	if fastElapsed > 800*time.Millisecond {
		t.Fatalf("限流站睡眠不应占用跨站并发槽位阻塞快站，fast.pt 耗时=%v", fastElapsed)
	}
	if rec.batchCalls.Load() < 2 {
		t.Fatalf("同页多条种子应调用 ParseBatch 批量识别，实际 batchCalls=%d singleCalls=%d", rec.batchCalls.Load(), rec.singleCalls.Load())
	}

	// 再次不绕过缓存搜索 fastSite：100% 命中 120s searchCache，不应再次触发 persistHook 写库
	beforePersist := persistCount.Load()
	itemsCached := eng.Search(context.Background(), SearchRequest{
		Keywords:   []string{"Dune"},
		Sites:      []*ResolvedSite{fastSite},
		Recognizer: rec,
	}, nil)
	if len(itemsCached) != 2 {
		t.Fatalf("缓存搜索应返回 2 条，实际=%d", len(itemsCached))
	}
	if persistCount.Load() != beforePersist {
		t.Fatalf("100%% 命中内存缓存时不应再次写 sitestatistic，before=%d after=%d", beforePersist, persistCount.Load())
	}
}

func TestSearchEngine_PaginationStopsEarlyOnZeroMediaMatchPage(t *testing.T) {
	var pagesCalled atomic.Int32
	spiders := NewSpiderRegistry(nil, nil)
	spiders.register(&funcSpider{
		schema: "stub_zero_match_page",
		fn: func(_ context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, page int) (SpiderResult, error) {
			pagesCalled.Add(1)
			// 返回满页（PageSize=2）完全无关的电影，模拟短词命中噪音页
			return SpiderResult{
				PageSize: 2,
				Torrents: []domain.TorrentInfo{
					{SiteDomain: "noise.pt", Title: fmt.Sprintf("Completely.Unrelated.A.%d.2024.1080p", page), InfoHash: fmt.Sprintf("%040d", page*2+1)},
					{SiteDomain: "noise.pt", Title: fmt.Sprintf("Completely.Unrelated.B.%d.2024.1080p", page), InfoHash: fmt.Sprintf("%040d", page*2+2)},
				},
			}, nil
		},
	})
	eng := NewSearchEngine(spiders, nil)
	site := &ResolvedSite{
		Def:     SiteDefinition{Domain: "noise.pt", Name: "Noise", Schema: "stub_zero_match_page"},
		Runtime: RuntimeSiteConfig{ID: 9, Name: "Noise", Domain: "noise.pt", IsActive: true},
	}
	eng.Search(context.Background(), SearchRequest{
		Keywords:        []string{"NoiseKw"},
		Sites:           []*ResolvedSite{site},
		MaxPagesPerSite: 5,
		ExpectedMedia: &domain.MediaInfo{
			Type:  domain.MediaTypeMovie,
			Title: "沙丘2",
			Year:  "2024",
		},
		Recognizer: &batchTrackingRecognizer{},
	}, nil)
	if got := pagesCalled.Load(); got != 2 {
		t.Fatalf("目标媒体搜索在连续 2 满页 0 相关命中时应停止翻页，期望 2 页，实际=%d", got)
	}

	// 验证第 0 页无命中但第 1 页命中（按发布时间倒序的 PT 站常见老片场景）不会被误裁
	var page2Calls atomic.Int32
	spiders.register(&funcSpider{
		schema: "stub_page1_hit",
		fn: func(_ context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, page int) (SpiderResult, error) {
			page2Calls.Add(1)
			if page == 0 {
				return SpiderResult{
					PageSize: 2,
					Torrents: []domain.TorrentInfo{
						{SiteDomain: "time.pt", Title: "Unrelated.Newer.A.2024.1080p", InfoHash: "1111111111111111111111111111111111111111"},
						{SiteDomain: "time.pt", Title: "Unrelated.Newer.B.2024.1080p", InfoHash: "2222222222222222222222222222222222222222"},
					},
				}, nil
			}
			return SpiderResult{
				PageSize: 2,
				Torrents: []domain.TorrentInfo{
					{SiteDomain: "time.pt", Title: "Dune", InfoHash: "3333333333333333333333333333333333333333"},
				},
			}, nil
		},
	})
	timeSite := &ResolvedSite{
		Def:     SiteDefinition{Domain: "time.pt", Name: "TimePT", Schema: "stub_page1_hit"},
		Runtime: RuntimeSiteConfig{ID: 10, Name: "TimePT", Domain: "time.pt", IsActive: true},
	}
	hits := eng.Search(context.Background(), SearchRequest{
		Keywords:        []string{"Dune"},
		Sites:           []*ResolvedSite{timeSite},
		MaxPagesPerSite: 3,
		ExpectedMedia: &domain.MediaInfo{
			Type:  domain.MediaTypeMovie,
			Title: "Dune",
			Year:  "2024",
		},
		Recognizer: &batchTrackingRecognizer{},
	}, nil)
	if len(hits) != 1 || page2Calls.Load() != 2 {
		t.Fatalf("第 0 页 0 命中但第 1 页命中时应允许翻到第 1 页并找回结果: hits=%d pages=%d", len(hits), page2Calls.Load())
	}
}

func TestSearchEngine_CacheHitPlusLiveAuthFailurePreservesCircuit(t *testing.T) {
	sentinel := NewSiteHealthSentinel(nil)
	var failPage1 atomic.Bool
	spiders := NewSpiderRegistry(nil, nil)
	spiders.register(&funcSpider{
		schema: "stub_cache_then_authfail",
		fn: func(_ context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, page int) (SpiderResult, error) {
			if page == 0 {
				return SpiderResult{
					PageSize: 2,
					Torrents: []domain.TorrentInfo{
						{SiteDomain: "auth.pt", Title: "Movie.A.2024.1080p", InfoHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"},
						{SiteDomain: "auth.pt", Title: "Movie.B.2024.1080p", InfoHash: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"},
					},
				}, nil
			}
			if failPage1.Load() {
				return SpiderResult{AuthFailed: true}, errors.New("401 cookie expired")
			}
			return SpiderResult{PageSize: 2}, nil
		},
	})
	eng := NewSearchEngine(spiders, sentinel)
	site := &ResolvedSite{
		Def:     SiteDefinition{Domain: "auth.pt", Name: "AuthPT", Schema: "stub_cache_then_authfail"},
		Runtime: RuntimeSiteConfig{ID: 11, Name: "AuthPT", Domain: "auth.pt", IsActive: true},
	}
	// 先预热 page=0 到 120s 搜索缓存（MaxPagesPerSite=1）
	eng.Search(context.Background(), SearchRequest{
		Keywords:        []string{"Movie"},
		Sites:           []*ResolvedSite{site},
		MaxPagesPerSite: 1,
		Recognizer:      &batchTrackingRecognizer{},
	}, nil)

	// 再次搜索允许翻 2 页：page=0 命中缓存，page=1 实时请求遭遇 AuthFailed -> 必须保持熔断打开，绝不能被 RecordSuccess 抹掉！
	failPage1.Store(true)
	eng.Search(context.Background(), SearchRequest{
		Keywords:        []string{"Movie"},
		Sites:           []*ResolvedSite{site},
		MaxPagesPerSite: 2,
		Recognizer:      &batchTrackingRecognizer{},
	}, nil)

	if open, _ := sentinel.IsCircuitOpen("auth.pt", false); !open {
		t.Fatal("page 0 命中缓存 + page 1 实时 AuthFailed 后必须保持站点熔断，不应被 RecordSuccess 误清除")
	}
}

func TestBundleRegistry_IsCatalogSitePublicMatchesCatalogWithoutCloning(t *testing.T) {
	reg := &BundleRegistry{
		base: &SitesBundle{
			Sites: map[string]*SiteDefinition{
				"public.example.com": {
					ID:     "public-example",
					Name:   "PublicExample",
					Domain: "public.example.com",
					URL:    "https://public.example.com",
					Public: true,
				},
				"private.example.com": {
					ID:     "private-example",
					Name:   "PrivateExample",
					Domain: "private.example.com",
					URL:    "https://private.example.com",
					Public: false,
				},
			},
		},
	}
	if !reg.IsCatalogSitePublic("public.example.com") {
		t.Fatal("public.example.com 应被零拷贝识别为公开站")
	}
	if reg.IsCatalogSitePublic("private.example.com") {
		t.Fatal("private.example.com 为私有站，不应被判为公开站")
	}
	if reg.IsCatalogSitePublic("definitely-not-in-catalog.invalid") {
		t.Fatal("未知域名不应被判为公开站")
	}
}

type funcSpider struct {
	schema string
	mu     sync.Mutex
	fn     func(ctx context.Context, site *ResolvedSite, kw string, mtype domain.MediaType, category string, page int) (SpiderResult, error)
}

func (s *funcSpider) Name() string  { return s.schema }
func (s *funcSpider) PageSize() int { return 50 }
func (s *funcSpider) Match(site *ResolvedSite) bool {
	return site != nil && site.Def.Schema == s.schema
}
func (s *funcSpider) Search(ctx context.Context, site *ResolvedSite, kw string, mtype domain.MediaType, category string, page int) (SpiderResult, error) {
	return s.fn(ctx, site, kw, mtype, category, page)
}
