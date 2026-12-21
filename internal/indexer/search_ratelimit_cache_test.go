package indexer

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type countingStubSpider struct {
	schema string
	calls  atomic.Int32
	fn     func(call int32, kw string) SpiderResult
}

func (s *countingStubSpider) Name() string  { return s.schema }
func (s *countingStubSpider) PageSize() int { return 50 }
func (s *countingStubSpider) Match(site *ResolvedSite) bool {
	return site != nil && site.Def.Schema == s.schema
}
func (s *countingStubSpider) Search(_ context.Context, _ *ResolvedSite, kw string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
	n := s.calls.Add(1)
	if s.fn != nil {
		return s.fn(n, kw), nil
	}
	return SpiderResult{PageSize: 50}, nil
}

func TestSentinelWaitRateLimit_ShortBackoffWaitsAndSucceeds(t *testing.T) {
	sentinel := NewSiteHealthSentinel(nil)
	if limited, reason := sentinel.WaitRateLimit(context.Background(), "fast.pt", 0, 0, 1, 3*time.Second); limited {
		t.Fatalf("首次请求不应被限流: reason=%s", reason)
	}
	start := time.Now()
	if limited, reason := sentinel.WaitRateLimit(context.Background(), "fast.pt", 0, 0, 1, 3*time.Second); limited {
		t.Fatalf("短流控在 maxWait 范围内应平滑等待放行，实际被跳过: reason=%s", reason)
	}
	if elapsed := time.Since(start); elapsed < 900*time.Millisecond {
		t.Fatalf("短流控应至少等待约 1s，实际仅等待 %v", elapsed)
	}
}

func TestSentinelWaitRateLimit_ExceedsMaxWaitSkipsImmediately(t *testing.T) {
	sentinel := NewSiteHealthSentinel(nil)
	if limited, _ := sentinel.WaitRateLimit(context.Background(), "window.pt", 60, 1, 0, 2*time.Second); limited {
		t.Fatal("首次窗口请求不应被限流")
	}
	start := time.Now()
	limited, reason := sentinel.WaitRateLimit(context.Background(), "window.pt", 60, 1, 0, 2*time.Second)
	if !limited {
		t.Fatal("窗口等待超过 maxWait 应立即跳过")
	}
	if reason == "" {
		t.Fatal("跳过时应返回明确的流控原因")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("超阈值跳过不应空等，实际耗时 %v", elapsed)
	}
}

func TestSentinelWaitRateLimit_RespectsContextCancel(t *testing.T) {
	sentinel := NewSiteHealthSentinel(nil)
	if limited, _ := sentinel.WaitRateLimit(context.Background(), "cancel.pt", 0, 0, 5, 10*time.Second); limited {
		t.Fatal("首次请求不应被限流")
	}
	// 1. 若 ctx 截止时间早于放行时间（2s < 5s），应快速跳过而不空等
	dlCtx, dlCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer dlCancel()
	dlStart := time.Now()
	if limited, _ := sentinel.WaitRateLimit(dlCtx, "cancel.pt", 0, 0, 5, 10*time.Second); !limited {
		t.Fatal("ctx 剩余预算不足以覆盖等待时应立即跳过")
	}
	if time.Since(dlStart) > 500*time.Millisecond {
		t.Fatalf("截止时间预判跳过不应空等，耗时 %v", time.Since(dlStart))
	}

	// 2. 等待中被主动取消时应立即唤醒返回 context_cancelled
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(80*time.Millisecond, cancel)
	start := time.Now()
	limited, reason := sentinel.WaitRateLimit(ctx, "cancel.pt", 0, 0, 5, 10*time.Second)
	if !limited || reason != "context_cancelled" {
		t.Fatalf("ctx 取消应立刻返回 context_cancelled，实际 limited=%v reason=%q", limited, reason)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("ctx 取消未及时唤醒，耗时 %v", elapsed)
	}
}

func TestSentinelWaitRateLimit_MisconfiguredCountWithoutIntervalDoesNotLeak(t *testing.T) {
	sentinel := NewSiteHealthSentinel(nil)
	for i := 0; i < 20; i++ {
		if limited, reason := sentinel.WaitRateLimit(context.Background(), "misconf.pt", 0, 5, 0, time.Second); limited {
			t.Fatalf("limitInterval=0 且 limitSeconds=0 不应限流，实际 reason=%q", reason)
		}
	}
	sentinel.rateMu.Lock()
	n := len(sentinel.rateLogs["misconf.pt"])
	sentinel.rateMu.Unlock()
	if n != 0 {
		t.Fatalf("无效流控配置不应累积 rateLogs，实际 len=%d", n)
	}
}

func TestSentinelWaitRateLimit_ConcurrentRaceAndDisableWaitNegative(t *testing.T) {
	sentinel := NewSiteHealthSentinel(nil)
	stub := &countingStubSpider{
		schema: "stub_ratelimit_neg",
		fn: func(call int32, _ string) SpiderResult {
			return SpiderResult{
				PageSize: 50,
				Torrents: []domain.TorrentInfo{{
					SiteDomain: "neg.pt",
					SiteName:   "NegPT",
					Title:      "Movie.2025.1080p",
					InfoHash:   "3333333333333333333333333333333333333333",
				}},
			}
		},
	}
	spiders := NewSpiderRegistry(nil, nil)
	spiders.register(stub)
	eng := NewSearchEngine(spiders, sentinel)

	site := &ResolvedSite{
		Def:     SiteDefinition{Domain: "neg.pt", Name: "NegPT", Schema: "stub_ratelimit_neg"},
		Runtime: RuntimeSiteConfig{ID: 8, Name: "NegPT", Domain: "neg.pt", IsActive: true, LimitSeconds: 2},
	}

	// 首次命中放行；紧接着以 RateLimitMaxWait < 0 发起第二次应零等待跳过
	items1 := eng.Search(context.Background(), SearchRequest{Keywords: []string{"M1"}, Sites: []*ResolvedSite{site}, BypassCache: true}, nil)
	if len(items1) != 1 {
		t.Fatalf("首次搜索应返回 1 条，实际=%d", len(items1))
	}
	start := time.Now()
	items2 := eng.Search(context.Background(), SearchRequest{
		Keywords:         []string{"M2"},
		Sites:            []*ResolvedSite{site},
		BypassCache:      true,
		RateLimitMaxWait: -1,
	}, nil)
	if len(items2) != 0 {
		t.Fatalf("RateLimitMaxWait < 0 应立即跳过限频站，实际返回 %d 条", len(items2))
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("RateLimitMaxWait < 0 不应等待，实际耗时 %v", elapsed)
	}

	// 多协程并发触发同一域名短窗口限频，验证 -race 下单调时间戳无数据竞争
	done := make(chan bool, 4)
	for i := 0; i < 4; i++ {
		go func() {
			limited, _ := sentinel.WaitRateLimit(context.Background(), "race.pt", 10, 4, 0, time.Second)
			done <- limited
		}()
	}
	for i := 0; i < 4; i++ {
		if limited := <-done; limited {
			t.Fatalf("配额内并发请求不应被限流")
		}
	}
	sentinel.rateMu.Lock()
	logs := sentinel.rateLogs["race.pt"]
	for i := 1; i < len(logs); i++ {
		if logs[i].Before(logs[i-1]) {
			t.Errorf("rateLogs 时间戳未保持单调递增: %v < %v", logs[i], logs[i-1])
		}
	}
	sentinel.rateMu.Unlock()
}

func TestSearchEngine_BypassCacheSkips120sCacheAndRefreshes(t *testing.T) {
	stub := &countingStubSpider{
		schema: "stub_bypass_cache",
		fn: func(call int32, kw string) SpiderResult {
			title := "Frieren.S01E01.1080p"
			hash := "1111111111111111111111111111111111111111"
			if call >= 2 {
				title = "Frieren.S01E02.2160p"
				hash = "2222222222222222222222222222222222222222"
			}
			return SpiderResult{
				PageSize: 50,
				Torrents: []domain.TorrentInfo{{
					SiteDomain: "cache.pt",
					SiteName:   "CachePT",
					Title:      title,
					InfoHash:   hash,
				}},
			}
		},
	}
	spiders := NewSpiderRegistry(nil, nil)
	spiders.register(stub)
	eng := NewSearchEngine(spiders, nil)

	site := &ResolvedSite{
		Def:     SiteDefinition{Domain: "cache.pt", Name: "CachePT", Schema: "stub_bypass_cache"},
		Runtime: RuntimeSiteConfig{ID: 7, Name: "CachePT", Domain: "cache.pt", IsActive: true},
	}

	// 1. 首次普通搜索：真实访问站点并写入 120s 缓存
	items1 := eng.Search(context.Background(), SearchRequest{Keywords: []string{"Frieren"}, Sites: []*ResolvedSite{site}}, nil)
	if got := stub.calls.Load(); got != 1 || len(items1) != 1 || items1[0].Torrent.Title != "Frieren.S01E01.1080p" {
		t.Fatalf("首次搜索异常: calls=%d items=%+v", got, items1)
	}

	// 2. 第二次普通搜索：命中 120s 缓存，不重复请求站点
	items2 := eng.Search(context.Background(), SearchRequest{Keywords: []string{"Frieren"}, Sites: []*ResolvedSite{site}}, nil)
	if got := stub.calls.Load(); got != 1 || len(items2) != 1 || items2[0].Torrent.Title != "Frieren.S01E01.1080p" {
		t.Fatalf("第二次普通搜索应命中缓存: calls=%d items=%+v", got, items2)
	}

	// 3. 强制重搜（BypassCache=true）：绕过旧缓存直连站点并刷新缓存
	items3 := eng.Search(context.Background(), SearchRequest{Keywords: []string{"Frieren"}, Sites: []*ResolvedSite{site}, BypassCache: true}, nil)
	if got := stub.calls.Load(); got != 2 || len(items3) != 1 || items3[0].Torrent.Title != "Frieren.S01E02.2160p" {
		t.Fatalf("BypassCache 应绕过旧缓存返回新结果: calls=%d items=%+v", got, items3)
	}

	// 4. 后续普通搜索应读到刷新后的最新缓存
	items4 := eng.Search(context.Background(), SearchRequest{Keywords: []string{"Frieren"}, Sites: []*ResolvedSite{site}}, nil)
	if got := stub.calls.Load(); got != 2 || len(items4) != 1 || items4[0].Torrent.Title != "Frieren.S01E02.2160p" {
		t.Fatalf("强制重搜后普通搜索应命中刷新缓存: calls=%d items=%+v", got, items4)
	}
}
