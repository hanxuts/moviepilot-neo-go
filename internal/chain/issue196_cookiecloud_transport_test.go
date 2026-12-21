package chain

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type issue196StubRoundTripper struct{}

func (issue196StubRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, errors.New("stub roundtripper")
}

func TestIssue196_CookieCloudDirectTransportIgnoresEnvProxy(t *testing.T) {
	var proxyHits atomic.Int64
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		http.Error(w, "unexpected proxy request", http.StatusBadGateway)
	}))
	defer proxySrv.Close()

	proxyParsed, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatalf("解析本地代理桩地址失败: %v", err)
	}
	t.Setenv("HTTP_PROXY", proxySrv.URL)
	t.Setenv("HTTPS_PROXY", proxySrv.URL)
	t.Setenv("ALL_PROXY", proxySrv.URL)
	t.Setenv("http_proxy", proxySrv.URL)
	t.Setenv("https_proxy", proxySrv.URL)
	t.Setenv("all_proxy", proxySrv.URL)
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	cases := []struct {
		name string
		base *http.Client
	}{
		{name: "nil_base_client", base: nil},
		{name: "empty_base_client", base: &http.Client{}},
		{
			name: "base_transport_with_env_proxy",
			base: &http.Client{
				Transport: &http.Transport{Proxy: http.ProxyFromEnvironment},
			},
		},
		{
			name: "base_transport_with_explicit_proxy",
			base: &http.Client{
				Transport: &http.Transport{Proxy: http.ProxyURL(proxyParsed)},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt, owns := buildCookieCloudDirectTransport(tc.base)
			if !owns {
				t.Fatalf("标准 transport 应返回 owns=true")
			}
			tr, ok := rt.(*http.Transport)
			if !ok || tr == nil {
				t.Fatalf("期望返回 *http.Transport，实际为 %T", rt)
			}
			defer tr.CloseIdleConnections()

			if tr.Proxy != nil {
				t.Fatalf("CookieCloud 直连 transport 必须将 Proxy 置空 (nil)，禁止继承环境或基线代理")
			}

			// 对非 loopback 的 RFC 5737 文档保留公网地址发起请求：
			// 若误继承 HTTP_PROXY，则 Transport 会先向 127.0.0.1:<proxyPort> 发起 proxyconnect 并被 SSRF 校验拒绝；
			// 修复后应直接尝试拨号目标地址，在 ConnectStart 立即取消，纯离线零外部连接。
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()

			var (
				dialMu      sync.Mutex
				dialedAddrs []string
			)
			trace := &httptrace.ClientTrace{
				ConnectStart: func(_, addr string) {
					dialMu.Lock()
					dialedAddrs = append(dialedAddrs, addr)
					dialMu.Unlock()
					cancel()
				},
			}
			req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, "http://198.51.100.1:80/", nil)
			if err != nil {
				t.Fatalf("构造测试请求失败: %v", err)
			}

			cli := &http.Client{Transport: tr, Timeout: 2 * time.Second}
			resp, doErr := cli.Do(req)
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if doErr == nil {
				t.Fatalf("预期在 ConnectStart 取消后返回错误，实际成功")
			}
			if strings.Contains(strings.ToLower(doErr.Error()), "proxyconnect") {
				t.Fatalf("直连 transport 不应走环境代理触发 proxyconnect，实际错误: %v", doErr)
			}
			if errors.Is(doErr, errCandidateSSRFOrRedirectBlocked) {
				t.Fatalf("对非受限目标直连不应误触发代理 SSRF 拦截，实际错误: %v", doErr)
			}
			if proxyHits.Load() != 0 {
				t.Fatalf("环境代理桩不应收到任何请求，实际命中 %d 次", proxyHits.Load())
			}

			dialMu.Lock()
			gotAddrs := append([]string(nil), dialedAddrs...)
			dialMu.Unlock()
			if len(gotAddrs) == 0 {
				t.Fatalf("预期触发直连拨号 ConnectStart，但未观测到任何拨号地址，err=%v", doErr)
			}
			for _, addr := range gotAddrs {
				if addr == proxyParsed.Host {
					t.Fatalf("直连 transport 意外尝试连接环境代理 %s", addr)
				}
				if addr != "198.51.100.1:80" {
					t.Fatalf("直连 transport 应直连目标 198.51.100.1:80，实际拨号 %s", addr)
				}
			}
		})
	}
}

func TestIssue196_CookieCloudDirectTransportPreservesCustomRoundTripper(t *testing.T) {
	stub := issue196StubRoundTripper{}
	rt, owns := buildCookieCloudDirectTransport(&http.Client{Transport: stub})
	if owns {
		t.Fatalf("自定义非 *http.Transport RoundTripper 应返回 owns=false")
	}
	if rt != stub {
		t.Fatalf("自定义 RoundTripper 应原样透传")
	}
}

func TestIssue196_CookieCloudProxyTransportUsesExplicitProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:19999")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:19999")

	if got := buildCookieCloudProxyTransport(nil, ""); got != nil {
		t.Fatalf("空代理配置应返回 nil，实际=%v", got)
	}
	if got := buildCookieCloudProxyTransport(nil, "ftp://127.0.0.1:1080"); got != nil {
		t.Fatalf("不支持的代理协议应返回 nil，实际=%v", got)
	}

	explicitProxy := "http://127.0.0.1:18080"
	tr := buildCookieCloudProxyTransport(nil, explicitProxy)
	if tr == nil {
		t.Fatalf("有效显式代理应构造非 nil transport")
	}
	defer tr.CloseIdleConnections()
	if tr.Proxy == nil {
		t.Fatalf("显式代理 transport 的 Proxy 回调不应为 nil")
	}

	extReq, err := http.NewRequest(http.MethodGet, "https://site.example.test/index.php", nil)
	if err != nil {
		t.Fatalf("构造外部请求失败: %v", err)
	}
	resolved, err := tr.Proxy(extReq)
	if err != nil {
		t.Fatalf("解析显式代理失败: %v", err)
	}
	if resolved == nil || resolved.String() != explicitProxy {
		t.Fatalf("期望解析为显式代理 %s，实际=%v", explicitProxy, resolved)
	}

	// 保留既有语义：对回环地址仍跳过代理
	for _, localURL := range []string{"http://127.0.0.1:8080/ping", "http://localhost:8080/ping"} {
		localReq, err := http.NewRequest(http.MethodGet, localURL, nil)
		if err != nil {
			t.Fatalf("构造本地请求失败: %v", err)
		}
		got, err := tr.Proxy(localReq)
		if err != nil || got != nil {
			t.Fatalf("回环地址 %s 应跳过代理，实际 got=%v err=%v", localURL, got, err)
		}
	}
}

func TestIssue196_CookieCloudDirectTransportKeepsSSRFGuard(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:19999")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:19999")

	rt, owns := buildCookieCloudDirectTransport(nil)
	if !owns {
		t.Fatalf("期望 owns=true")
	}
	tr, ok := rt.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("期望 *http.Transport，实际 %T", rt)
	}
	defer tr.CloseIdleConnections()

	cli := &http.Client{Transport: tr, Timeout: 2 * time.Second}
	restrictedTargets := []string{
		"http://127.0.0.1:80/",
		"http://[::1]:80/",
		"http://10.0.0.1:80/",
		"http://169.254.169.254/latest/meta-data/",
	}
	for _, target := range restrictedTargets {
		resp, err := cli.Get(target)
		if resp != nil && resp.Body != nil {
			_ = resp.Body.Close()
		}
		if err == nil {
			t.Fatalf("受限目标 %s 必须被 SSRF 护栏拦截", target)
		}
		if !errors.Is(err, errCandidateSSRFOrRedirectBlocked) {
			t.Fatalf("受限目标 %s 应触发 errCandidateSSRFOrRedirectBlocked，实际 err=%v", target, err)
		}
		if strings.Contains(strings.ToLower(err.Error()), "proxyconnect") {
			t.Fatalf("受限目标 %s 不应经由代理触发 proxyconnect，实际 err=%v", target, err)
		}
	}
}
