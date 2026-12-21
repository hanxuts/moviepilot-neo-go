package indexer

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue212_SingleflightCountsFailureOnceAcrossConcurrentWaiters(t *testing.T) {
	t.Run("concurrent_http_522_records_single_failure", func(t *testing.T) {
		var upstreamCalls atomic.Int32
		release := make(chan struct{})
		entered := make(chan struct{}, 1)

		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&bug226FuncAdapter{
			name: "issue212-sf-522",
			fn: func(ctx context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				upstreamCalls.Add(1)
				select {
				case entered <- struct{}{}:
				default:
				}
				select {
				case <-release:
					return SpiderResult{}, &HTTPStatusError{
						StatusCode: 522,
						Message:    "HTTP 522 Connection Timed Out",
					}
				case <-ctx.Done():
					return SpiderResult{}, ctx.Err()
				}
			},
		})

		sentinel := NewSiteHealthSentinel(nil)
		engine := NewSearchEngine(spiders, sentinel)
		site := makeBugTestSite(2121, "TestSite", "testsite.example.com", "issue212-sf-522")

		const waiters = 4
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = engine.Search(context.Background(), SearchRequest{
				Keywords:        []string{"SharedQuery"},
				Sites:           []*ResolvedSite{site},
				MaxPagesPerSite: 1,
				DisableFilter:   true,
			}, nil)
		}()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("等待首个 singleflight 请求进入适配器超时")
		}

		for i := 1; i < waiters; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = engine.Search(context.Background(), SearchRequest{
					Keywords:        []string{"SharedQuery"},
					Sites:           []*ResolvedSite{site},
					MaxPagesPerSite: 1,
					DisableFilter:   true,
				}, nil)
			}()
		}

		// 等待全部 4 个并发请求均挂载到同一个 flight
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			engine.flightMu.Lock()
			var gotWaiters int
			for _, fl := range engine.flights {
				gotWaiters = fl.waiters
			}
			engine.flightMu.Unlock()
			if gotWaiters == waiters {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		close(release)
		wg.Wait()

		if got := upstreamCalls.Load(); got != 1 {
			t.Fatalf("4 个并发请求命中同一 cacheKey 期望上游仅收到 1 次请求，实际=%d", got)
		}
		st := sentinel.GetStatus(site.Def.Domain)
		if st.ConsecutiveFails != 1 {
			t.Fatalf("单次上游 HTTP 522 被并发 follower 共享时失败计数必须严格为 1，实际=%d status=%+v", st.ConsecutiveFails, st)
		}
		if st.CircuitOpen {
			t.Fatalf("仅 1 次上游 HTTP 522 不应触发默认 3 次熔断，实际 status=%+v", st)
		}
	})

	t.Run("concurrent_success_records_single_persist", func(t *testing.T) {
		var upstreamCalls atomic.Int32
		var successPersists atomic.Int32
		release := make(chan struct{})
		entered := make(chan struct{}, 1)

		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&bug226FuncAdapter{
			name: "issue212-sf-ok",
			fn: func(ctx context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				upstreamCalls.Add(1)
				select {
				case entered <- struct{}{}:
				default:
				}
				select {
				case <-release:
					return SpiderResult{
						PageSize: 50,
						Torrents: []domain.TorrentInfo{{
							SiteDomain: "ok.example.com",
							SiteName:   "TestSiteOK",
							Title:      "Sample.Movie.2025.1080p",
							InfoHash:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
						}},
					}, nil
				case <-ctx.Done():
					return SpiderResult{}, ctx.Err()
				}
			},
		})

		sentinel := NewSiteHealthSentinel(nil)
		sentinel.SetPersistHook(func(_ string, ok bool, _ string) {
			if ok {
				successPersists.Add(1)
			}
		})
		engine := NewSearchEngine(spiders, sentinel)
		site := makeBugTestSite(2122, "TestSiteOK", "ok.example.com", "issue212-sf-ok")

		const waiters = 3
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			items := engine.Search(context.Background(), SearchRequest{
				Keywords:        []string{"Sample"},
				Sites:           []*ResolvedSite{site},
				MaxPagesPerSite: 1,
				DisableFilter:   true,
			}, nil)
			if len(items) != 1 {
				t.Errorf("leader 期望 1 条结果，实际=%d", len(items))
			}
		}()

		<-entered
		for i := 1; i < waiters; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				items := engine.Search(context.Background(), SearchRequest{
					Keywords:        []string{"Sample"},
					Sites:           []*ResolvedSite{site},
					MaxPagesPerSite: 1,
					DisableFilter:   true,
				}, nil)
				if len(items) != 1 {
					t.Errorf("follower 期望复用 1 条结果，实际=%d", len(items))
				}
			}()
		}

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			engine.flightMu.Lock()
			var gotWaiters int
			for _, fl := range engine.flights {
				gotWaiters = fl.waiters
			}
			engine.flightMu.Unlock()
			if gotWaiters == waiters {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		close(release)
		wg.Wait()

		if got := upstreamCalls.Load(); got != 1 {
			t.Fatalf("期望上游仅收到 1 次请求，实际=%d", got)
		}
		if got := successPersists.Load(); got != 1 {
			t.Fatalf("并发 singleflight 成功应仅触发 1 次 RecordSuccess，实际=%d", got)
		}
	})

	t.Run("leader_cancel_hands_off_single_failure_report_to_follower", func(t *testing.T) {
		release := make(chan struct{})
		entered := make(chan struct{}, 1)

		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&bug226FuncAdapter{
			name: "issue212-sf-handoff",
			fn: func(ctx context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				select {
				case entered <- struct{}{}:
				default:
				}
				select {
				case <-release:
					return SpiderResult{}, &HTTPStatusError{StatusCode: 522, Message: "HTTP 522"}
				case <-ctx.Done():
					return SpiderResult{}, ctx.Err()
				}
			},
		})

		sentinel := NewSiteHealthSentinel(nil)
		engine := NewSearchEngine(spiders, sentinel)
		site := makeBugTestSite(2123, "TestSiteHandoff", "handoff.example.com", "issue212-sf-handoff")

		leaderCtx, leaderCancel := context.WithCancel(context.Background())
		leaderDone := make(chan struct{})
		go func() {
			defer close(leaderDone)
			_ = engine.Search(leaderCtx, SearchRequest{
				Keywords:        []string{"Handoff"},
				Sites:           []*ResolvedSite{site},
				MaxPagesPerSite: 1,
				DisableFilter:   true,
			}, nil)
		}()
		<-entered

		followerDone := make(chan struct{})
		go func() {
			defer close(followerDone)
			_ = engine.Search(context.Background(), SearchRequest{
				Keywords:        []string{"Handoff"},
				Sites:           []*ResolvedSite{site},
				MaxPagesPerSite: 1,
				DisableFilter:   true,
			}, nil)
		}()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			engine.flightMu.Lock()
			var gotWaiters int
			for _, fl := range engine.flights {
				gotWaiters = fl.waiters
			}
			engine.flightMu.Unlock()
			if gotWaiters == 2 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		leaderCancel()
		<-leaderDone
		close(release)
		<-followerDone

		st := sentinel.GetStatus(site.Def.Domain)
		if st.ConsecutiveFails != 1 || st.CircuitOpen {
			t.Fatalf("leader 取消后由剩余 follower 接棒记账，期望 fails=1 open=false，实际 status=%+v", st)
		}
	})
}

func TestIssue212_RSSHTMLClassificationAvoidsFalseAuthCircuitTrip(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name           string
		handler        http.HandlerFunc
		wantAuthFailed bool
	}{
		{
			name: "plain_html_maintenance_page",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Site Maintenance</title></head><body><h1>503 Maintenance in progress</h1></body></html>`))
			},
			wantAuthFailed: false,
		},
		{
			name: "cloudflare_challenge_html_200",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Server", "cloudflare")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Just a moment...</title></head><body><div id="cf-browser-verification">Checking your browser</div><script src="https://challenges.cloudflare.com/turnstile/v0/api.js"></script></body></html>`))
			},
			wantAuthFailed: false,
		},
		{
			name: "cloudflare_challenge_html_403",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Server", "cloudflare")
				w.Header().Set("CF-Ray", "1234567890abcdef-SIN")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Just a moment...</title></head><body><script>window._cf_chl_opt={};</script></body></html>`))
			},
			wantAuthFailed: false,
		},
		{
			name: "login_form_html_200",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Login</title></head><body><form action="takelogin.php"><input name="username"/><input name="password"/></form></body></html>`))
			},
			wantAuthFailed: true,
		},
		{
			name: "http_302_redirect_to_login_php",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/login.php" {
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Sign In</title></head><body><div id="root"></div></body></html>`))
					return
				}
				http.Redirect(w, r, "/login.php?returnto=rss", http.StatusFound)
			},
			wantAuthFailed: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()

			site := &ResolvedSite{
				Def: SiteDefinition{
					Domain: "rss-test.example.com",
					Name:   "TestSite",
					URL:    srv.URL,
				},
				Runtime: RuntimeSiteConfig{
					ID:     2124,
					Name:   "TestSite",
					Domain: "rss-test.example.com",
					URL:    srv.URL,
					RSS:    srv.URL + "/rss.php?passkey=test_placeholder",
				},
			}

			_, err := FetchSiteRSS(ctx, srv.Client(), site)
			if err == nil {
				t.Fatalf("%s 期望 FetchSiteRSS 返回错误", tc.name)
			}
			gotAuth := IsAuthFailedError(err)
			if gotAuth != tc.wantAuthFailed {
				t.Fatalf("%s: IsAuthFailedError(%q) = %v, want %v", tc.name, err.Error(), gotAuth, tc.wantAuthFailed)
			}

			sentinel := NewSiteHealthSentinel(nil)
			sentinel.RecordFailure(ctx, site.Def.Domain, err.Error(), gotAuth)
			st := sentinel.GetStatus(site.Def.Domain)
			if tc.wantAuthFailed {
				if !st.CircuitOpen || !st.AuthFailed {
					t.Fatalf("%s: 明确登录页/登录重定向应触发鉴权失效熔断，实际 status=%+v", tc.name, st)
				}
			} else {
				if st.CircuitOpen || st.AuthFailed || st.ConsecutiveFails != 1 {
					t.Fatalf("%s: 非鉴权 HTML/CF 错误 1 次不应秒熔断，期望 fails=1 open=false auth=false，实际 status=%+v", tc.name, st)
				}
			}
		})
	}
}

func TestIssue212_MultiKeywordAndPaginationRespectRateLimitWithoutDoubleCharge(t *testing.T) {
	t.Run("multi_keyword_rate_limited_without_double_charge", func(t *testing.T) {
		var calls atomic.Int32
		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&bug226FuncAdapter{
			name: "issue212-rl-multi-kw",
			fn: func(_ context.Context, _ *ResolvedSite, kw string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				calls.Add(1)
				// 返回空列表，迫使搜索引擎顺序尝试全部 3 个关键词
				return SpiderResult{PageSize: 50}, nil
			},
		})

		sentinel := NewSiteHealthSentinel(nil)
		engine := NewSearchEngine(spiders, sentinel)
		site := &ResolvedSite{
			Def: SiteDefinition{
				Name:   "TestSiteRL",
				Domain: "rl-multi.example.com",
				Parser: "issue212-rl-multi-kw",
				Schema: "issue212-rl-multi-kw",
			},
			Runtime: RuntimeSiteConfig{
				ID:            2125,
				Name:          "TestSiteRL",
				Domain:        "rl-multi.example.com",
				IsActive:      true,
				Timeout:       10,
				LimitInterval: 60,
				LimitCount:    3,
				LimitSeconds:  1,
			},
		}

		start := time.Now()
		_ = engine.Search(context.Background(), SearchRequest{
			Keywords:         []string{"kw-alpha", "kw-beta", "kw-gamma"},
			Sites:            []*ResolvedSite{site},
			MaxPagesPerSite:  1,
			RateLimitMaxWait: 3 * time.Second,
			DisableFilter:    true,
		}, nil)
		elapsed := time.Since(start)

		if got := calls.Load(); got != 3 {
			t.Fatalf("期望 3 个未缓存关键词共发起 3 次上游请求（无双重扣减），实际=%d", got)
		}
		if elapsed < 1800*time.Millisecond {
			t.Fatalf("3 个关键词在 LimitSeconds=1 约束下应至少平滑间隔 ~2s，实际耗时=%v", elapsed)
		}

		sentinel.rateMu.Lock()
		logLen := len(sentinel.rateLogs["rl-multi.example.com"])
		sentinel.rateMu.Unlock()
		if logLen != 3 {
			t.Fatalf("3 次真实请求应严格对应 3 次流控扣减（无首条双重扣减），实际 rateLogs=%d", logLen)
		}
	})

	t.Run("pagination_stops_when_window_exhausted_without_failing_site", func(t *testing.T) {
		var calls atomic.Int32
		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&bug226FuncAdapter{
			name: "issue212-rl-page",
			fn: func(_ context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, page int) (SpiderResult, error) {
				calls.Add(1)
				return SpiderResult{
					PageSize: 1,
					Torrents: []domain.TorrentInfo{{
						SiteDomain: "rl-page.example.com",
						SiteName:   "TestSitePage",
						Title:      fmt.Sprintf("Example.Title.P%d.1080p", page),
						InfoHash:   fmt.Sprintf("%040d", page+1),
					}},
				}, nil
			},
		})

		sentinel := NewSiteHealthSentinel(nil)
		engine := NewSearchEngine(spiders, sentinel)
		site := &ResolvedSite{
			Def: SiteDefinition{
				Name:   "TestSitePage",
				Domain: "rl-page.example.com",
				Parser: "issue212-rl-page",
				Schema: "issue212-rl-page",
			},
			Runtime: RuntimeSiteConfig{
				ID:            2126,
				Name:          "TestSitePage",
				Domain:        "rl-page.example.com",
				IsActive:      true,
				Timeout:       10,
				LimitInterval: 60,
				LimitCount:    2,
			},
		}

		items := engine.Search(context.Background(), SearchRequest{
			Keywords:         []string{"page-query"},
			Sites:            []*ResolvedSite{site},
			MaxPagesPerSite:  4,
			RateLimitMaxWait: -1, // 窗口用尽后立判停止翻页不空等
			DisableFilter:    true,
		}, nil)

		if got := calls.Load(); got != 2 {
			t.Fatalf("LimitCount=2 时翻页最多只能发起 2 次真实请求，实际=%d", got)
		}
		if len(items) != 2 {
			t.Fatalf("前 2 页已采集结果必须保留，期望 2 条，实际=%d", len(items))
		}
		st := sentinel.GetStatus(site.Def.Domain)
		if st.ConsecutiveFails != 0 || st.CircuitOpen {
			t.Fatalf("流控停止翻页不应记为站点故障，实际 status=%+v", st)
		}
		sentinel.rateMu.Lock()
		logLen := len(sentinel.rateLogs["rl-page.example.com"])
		sentinel.rateMu.Unlock()
		if logLen != 2 {
			t.Fatalf("期望 rateLogs 严格记录 2 次，实际=%d", logLen)
		}
	})

	t.Run("cache_hit_skips_rate_limit_wait_and_token_consumption", func(t *testing.T) {
		var calls atomic.Int32
		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&bug226FuncAdapter{
			name: "issue212-rl-cache",
			fn: func(_ context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				calls.Add(1)
				return SpiderResult{
					PageSize: 50,
					Torrents: []domain.TorrentInfo{{
						SiteDomain: "rl-cache.example.com",
						SiteName:   "TestSiteCache",
						Title:      "Cached.Release.2025.1080p",
						InfoHash:   "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
					}},
				}, nil
			},
		})

		sentinel := NewSiteHealthSentinel(nil)
		engine := NewSearchEngine(spiders, sentinel)
		site := &ResolvedSite{
			Def: SiteDefinition{
				Name:   "TestSiteCache",
				Domain: "rl-cache.example.com",
				Parser: "issue212-rl-cache",
				Schema: "issue212-rl-cache",
			},
			Runtime: RuntimeSiteConfig{
				ID:            2127,
				Name:          "TestSiteCache",
				Domain:        "rl-cache.example.com",
				IsActive:      true,
				Timeout:       10,
				LimitInterval: 60,
				LimitCount:    1,
				LimitSeconds:  30,
			},
		}

		// 1. 首次请求预热缓存并消耗完唯一 1 个流控配额
		first := engine.Search(context.Background(), SearchRequest{
			Keywords:        []string{"cached-kw"},
			Sites:           []*ResolvedSite{site},
			MaxPagesPerSite: 1,
			DisableFilter:   true,
		}, nil)
		if len(first) != 1 || calls.Load() != 1 {
			t.Fatalf("首次预热失败: len=%d calls=%d", len(first), calls.Load())
		}

		// 2. 紧接着以 RateLimitMaxWait=-1 重查同一关键词：命中 120s 缓存，绝不触发流控等待或跳过
		start := time.Now()
		second := engine.Search(context.Background(), SearchRequest{
			Keywords:         []string{"cached-kw"},
			Sites:            []*ResolvedSite{site},
			MaxPagesPerSite:  1,
			RateLimitMaxWait: -1,
			DisableFilter:    true,
		}, nil)
		if len(second) != 1 {
			t.Fatalf("缓存命中不应被流控拦截，期望返回 1 条，实际=%d", len(second))
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("缓存命中不应等待流控，实际耗时=%v", elapsed)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("缓存命中不应发起真实上游请求，实际 calls=%d", got)
		}
		sentinel.rateMu.Lock()
		logLen := len(sentinel.rateLogs["rl-cache.example.com"])
		sentinel.rateMu.Unlock()
		if logLen != 1 {
			t.Fatalf("缓存命中不应消耗额外流控令牌，期望 rateLogs=1，实际=%d", logLen)
		}
	})
}

func TestIssue212_SentinelFailCountDecaysAfterCooldownWindow(t *testing.T) {
	ctx := context.Background()
	sentinel := NewSiteHealthSentinel(nil)
	now := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	sentinel.nowFunc = func() time.Time { return now }
	sentinel.Configure(true, 3, 30*time.Minute)

	const dom = "decay.example.com"

	// 第 1 次失败（t = 0）
	if sentinel.RecordFailure(ctx, dom, "HTTP 522", false) {
		t.Fatal("第 1 次非鉴权失败不应告警")
	}
	// 第 2 次失败（t = 10m <= 30m 滑窗内，正常累积至 2）
	now = now.Add(10 * time.Minute)
	if sentinel.RecordFailure(ctx, dom, "HTTP 522", false) {
		t.Fatal("第 2 次非鉴权失败不应告警")
	}
	if st := sentinel.GetStatus(dom); st.ConsecutiveFails != 2 || st.CircuitOpen {
		t.Fatalf("滑窗内第 2 次失败期望 fails=2 open=false，实际=%+v", st)
	}

	// 经过超过 cooldown（31m > 30m）无新失败：查询状态已衰减为 0
	now = now.Add(31 * time.Minute)
	if st := sentinel.GetStatus(dom); st.ConsecutiveFails != 0 || st.CircuitOpen {
		t.Fatalf("超过冷却滑窗后未熔断的旧失败计数应衰减清零，实际=%+v", st)
	}
	if snap := sentinel.Snapshot(); len(snap) != 0 {
		t.Fatalf("Snapshot 应过滤已衰减清零的陈旧偶发失败，实际=%+v", snap)
	}

	// 第 3 次偶发失败：先衰减清零旧计数再从 1 重新计数，绝不触发熔断
	if sentinel.RecordFailure(ctx, dom, "HTTP 502", false) {
		t.Fatal("超滑窗后的第 3 次偶发失败不应触发熔断告警")
	}
	if st := sentinel.GetStatus(dom); st.ConsecutiveFails != 1 || st.CircuitOpen {
		t.Fatalf("超滑窗后再次失败期望 fails=1 open=false，实际=%+v", st)
	}

	// 护栏回归：真正连续 3 次触发熔断后，冷却到期放行半开试探，若半开试探失败仍必须立刻重新熔断（不可被衰减清零）
	now = now.Add(1 * time.Minute)
	sentinel.RecordFailure(ctx, dom, "HTTP 502", false)
	now = now.Add(1 * time.Minute)
	if !sentinel.RecordFailure(ctx, dom, "HTTP 502", false) {
		t.Fatal("滑窗内连续 3 次失败应触发熔断告警")
	}
	if open, _ := sentinel.IsCircuitOpen(dom, false); !open {
		t.Fatal("连续 3 次失败后应处于熔断状态")
	}

	now = now.Add(31 * time.Minute)
	if open, _ := sentinel.IsCircuitOpen(dom, true); open {
		t.Fatal("冷却到期首个半开试探应放行")
	}
	sentinel.RecordFailure(ctx, dom, "HTTP 502 probe failed", false)
	if open, _ := sentinel.IsCircuitOpen(dom, false); !open {
		t.Fatal("半开试探失败后必须立即重新进入熔断，不应被滑窗衰减误清零")
	}
}
