package chain

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

type deadlineRecordingTransport struct {
	mu       sync.Mutex
	observed map[string]time.Duration
	handler  func(req *http.Request) (*http.Response, error)
}

func (rt *deadlineRecordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if dl, ok := req.Context().Deadline(); ok {
		rem := time.Until(dl)
		rt.mu.Lock()
		if rt.observed == nil {
			rt.observed = make(map[string]time.Duration)
		}
		rt.observed[req.URL.Path] = rem
		rt.mu.Unlock()
	}
	return rt.handler(req)
}

func (rt *deadlineRecordingTransport) remainingFor(path string) (time.Duration, bool) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	d, ok := rt.observed[path]
	return d, ok
}

func TestIssue212_SiteCustomTimeoutRespectedAcrossRSSUserDataAndMessages(t *testing.T) {
	ctx := context.Background()

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatalf("加载站点 registry 失败: %v", err)
	}
	authMgr := newAuthenticatedTestSiteAuth(t, reg)

	// 1. 验证默认直连与共享代理客户端均不硬编码 12s / 15s Timeout，且直连 Transport 保持 Proxy == nil（不回退 PR #196/#197）
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:18080")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:18080")

	defaultChain := NewSiteChain(reg, authMgr, nil, indexer.NewUserDataEngine(nil), nil)
	defaultChain.SetProxyURLResolver(func(context.Context) string { return "http://127.0.0.1:18081" })

	directCli := defaultChain.directSiteClient(0)
	if directCli.Timeout != 0 {
		t.Fatalf("默认直连客户端不应硬编码 Timeout，实际=%v", directCli.Timeout)
	}
	directTr, ok := directCli.Transport.(*http.Transport)
	if !ok || directTr == nil {
		t.Fatalf("默认直连客户端应使用 *http.Transport，实际=%T", directCli.Transport)
	}
	if directTr.Proxy != nil {
		t.Fatal("直连 Transport 必须保持 Proxy=nil，防止继承宿主机 HTTP_PROXY")
	}

	proxyCli, closeProxy := defaultChain.buildSharedProxyClient(ctx, 0)
	if closeProxy != nil {
		defer closeProxy()
	}
	if proxyCli == nil {
		t.Fatal("配置代理地址时 buildSharedProxyClient 不应返回 nil")
	}
	if proxyCli.Timeout != 0 {
		t.Fatalf("共享代理客户端不应硬编码 12s/15s Timeout，实际=%v", proxyCli.Timeout)
	}

	// 2. 使用无 Timeout 截断的自定义 RoundTripper，验证 RSS、用户数据刷新、站内信巡检（列表+详情）均按站点自定义 timeout=30s 派生 context deadline
	rt := &deadlineRecordingTransport{
		handler: func(req *http.Request) (*http.Response, error) {
			var body string
			ct := "text/html; charset=utf-8"
			switch req.URL.Path {
			case "/rss.xml":
				ct = "application/xml"
				body = `<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>TestSite</title><item><title>Sample.2026.1080p</title><link>https://testsite.example.com/details.php?id=1</link><enclosure url="https://testsite.example.com/download.php?id=1" length="1024" type="application/x-bittorrent"/></item></channel></rss>`
			case "/index.php":
				body = `<html><body>欢迎回来, <a href="userdetails.php?id=101"><b>tester</b></a> 上传量: 10.0 GB 下载量: 1.0 GB 魔力值: 50.0</body></html>`
			case "/messages.php":
				body = `<html><body><table><tr><td><img src="pic/unreadpm.gif" title="未读"/></td><td><a href="messages.php?action=viewmessage&id=99">系统通知</a></td><td>System</td><td>2026-12-20 12:00:00</td></tr></table></body></html>`
			default:
				if strings.Contains(req.URL.RawQuery, "viewmessage") {
					body = `<html><body><td class="text">测试站内信正文内容</td></body></html>`
				} else {
					body = `<html><body>OK</body></html>`
				}
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{ct}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		},
	}

	customCli := &http.Client{Transport: rt} // Timeout == 0，完全由单次请求 ctx deadline 控制
	repo := &memCCSiteRepo{
		sites: []indexer.RuntimeSiteConfig{
			{
				ID:       1,
				Name:     "SlowTestSite",
				Domain:   "slow.example.com",
				URL:      "https://slow.example.com",
				RSS:      "https://slow.example.com/rss.xml",
				Cookie:   "uid=test_placeholder",
				Timeout:  30,
				IsActive: true,
			},
			{
				ID:       2,
				Name:     "DefaultTestSite",
				Domain:   "default.example.com",
				URL:      "https://default.example.com",
				RSS:      "https://default.example.com/rss.xml",
				Cookie:   "uid=test_placeholder",
				Timeout:  0,
				IsActive: true,
			},
		},
	}

	udEng := indexer.NewUserDataEngine(customCli)
	sc := NewSiteChain(reg, authMgr, indexer.NewSiteHealthSentinel(nil), udEng, repo)
	sc.SetHTTPClient(customCli)

	// 2a. RSS 抓取应按 slow.example.com timeout=30s 生效（不会被 12s/15s 截断）
	items, err := sc.FetchRSSFeeds(ctx, []int64{1}, 1)
	if err != nil || len(items) != 1 {
		t.Fatalf("FetchRSSFeeds 失败: err=%v count=%d", err, len(items))
	}
	if rem, ok := rt.remainingFor("/rss.xml"); !ok || rem < 25*time.Second || rem > 31*time.Second {
		t.Fatalf("RSS 请求应使用站点自定义 timeout=30s，实际 deadline 剩余=%v (ok=%v)", rem, ok)
	}

	// 2b. 默认 timeout=0 的站点 RSS 应回退 15s 兜底超时
	if _, err := sc.FetchRSSFeeds(ctx, []int64{2}, 1); err != nil {
		t.Fatalf("默认超时站点 FetchRSSFeeds 失败: %v", err)
	}
	if rem, ok := rt.remainingFor("/rss.xml"); !ok || rem < 12*time.Second || rem > 16*time.Second {
		t.Fatalf("未配置 timeout 的站点 RSS 应回退 15s 兜底，实际 deadline 剩余=%v (ok=%v)", rem, ok)
	}

	// 2c. 用户数据刷新应按站点自定义 timeout=30s 生效
	ud, err := sc.RefreshSingleUserData(ctx, "slow.example.com")
	if err != nil || ud == nil {
		t.Fatalf("RefreshSingleUserData 失败: err=%v ud=%+v", err, ud)
	}
	if rem, ok := rt.remainingFor("/index.php"); !ok || rem < 25*time.Second || rem > 31*time.Second {
		t.Fatalf("用户数据刷新应使用站点自定义 timeout=30s，实际 deadline 剩余=%v (ok=%v)", rem, ok)
	}

	// 2d. 站内信巡检（列表 + 详情）均应按站点自定义 timeout=30s 生效
	report, err := sc.CheckUnreadMessages(ctx, "slow.example.com", 1)
	if err != nil || report == nil || report.CheckedSites != 1 {
		t.Fatalf("CheckUnreadMessages 失败: err=%v report=%+v", err, report)
	}
	if rem, ok := rt.remainingFor("/messages.php"); !ok || rem < 25*time.Second || rem > 31*time.Second {
		t.Fatalf("站内信巡检应使用站点自定义 timeout=30s，实际 deadline 剩余=%v (ok=%v)", rem, ok)
	}
}

func TestIssue212_FetchRSSFeeds_HTMLMaintenanceAndCFDoNotTripCircuitImmediately(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name           string
		handler        http.HandlerFunc
		wantCircuit    bool
		wantAuthFailed bool
	}{
		{
			name: "html_maintenance_not_auth_failed",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Maintenance</title></head><body>Server updating</body></html>`))
			},
			wantCircuit:    false,
			wantAuthFailed: false,
		},
		{
			name: "cloudflare_challenge_not_auth_failed",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Server", "cloudflare")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`<!DOCTYPE html><html><head><title>Just a moment...</title></head><body><div id="cf-browser-verification"></div></body></html>`))
			},
			wantCircuit:    false,
			wantAuthFailed: false,
		},
		{
			name: "login_redirect_trips_immediately",
			handler: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/login.php" {
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					_, _ = w.Write([]byte(`<!DOCTYPE html><html><body><form action="takelogin.php"><input name="username"/><input name="password"/></form></body></html>`))
					return
				}
				http.Redirect(w, r, "/login.php", http.StatusFound)
			},
			wantCircuit:    true,
			wantAuthFailed: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()

			repo := &memCCSiteRepo{
				sites: []indexer.RuntimeSiteConfig{
					{
						ID:       1,
						Name:     "TestSite",
						Domain:   "rss-chain.example.com",
						URL:      srv.URL,
						RSS:      srv.URL + "/rss.php",
						Cookie:   "uid=test_placeholder",
						IsActive: true,
					},
				},
			}
			reg, err := indexer.NewBundleRegistry("")
			if err != nil {
				t.Fatalf("加载站点 registry 失败: %v", err)
			}
			sentinel := indexer.NewSiteHealthSentinel(nil)
			sc := NewSiteChain(reg, newAuthenticatedTestSiteAuth(t, reg), sentinel, nil, repo)
			sc.SetHTTPClient(srv.Client())

			if _, err := sc.FetchRSSFeeds(ctx, nil, 1); err != nil {
				t.Fatalf("FetchRSSFeeds 返回致命 err: %v", err)
			}
			st := sentinel.GetStatus("rss-chain.example.com")
			if st.CircuitOpen != tc.wantCircuit || st.AuthFailed != tc.wantAuthFailed {
				t.Fatalf("%s: 期望 open=%v auth=%v，实际 status=%+v", tc.name, tc.wantCircuit, tc.wantAuthFailed, st)
			}
			if !tc.wantCircuit && st.ConsecutiveFails != 1 {
				t.Fatalf("%s: 期望 fails=1，实际=%d", tc.name, st.ConsecutiveFails)
			}
		})
	}
}
