package notify

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHunt204_NewSSRFSafeHTTPClientDisablesEnvProxyAndBlocksRestricted(t *testing.T) {
	SetAllowedPrivateRangesResolver(nil)
	t.Cleanup(func() { SetAllowedPrivateRangesResolver(nil) })

	// 1. 模拟宿主机配置回环 HTTP/HTTPS 代理，验证 NewSSRFSafeHTTPClient 显式 Proxy == nil，
	//    直连放行目标时绝不经代理转发，也不触发 proxyconnect tcp: 拒绝连接受限 IP。
	var proxyHits atomic.Int64
	fakeProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer fakeProxy.Close()

	var targetHits atomic.Int64
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("direct-ok"))
	}))
	defer targetSrv.Close()

	t.Setenv("HTTP_PROXY", fakeProxy.URL)
	t.Setenv("HTTPS_PROXY", fakeProxy.URL)
	t.Setenv("NO_PROXY", "")

	cli := NewSSRFSafeHTTPClient(3*time.Second, false)
	tr, ok := cli.Transport.(*http.Transport)
	if !ok || tr == nil {
		t.Fatalf("NewSSRFSafeHTTPClient Transport 应为 *http.Transport")
	}
	if tr.Proxy != nil {
		t.Fatalf("NewSSRFSafeHTTPClient 必须显式设置 Transport.Proxy == nil，禁止继承环境变量代理")
	}

	// 放行测试目标回环 IP 后直连验证：不走代理、不报 proxyconnect 错误
	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", `["127.0.0.1/32"]`)
	resp, err := cli.Get(targetSrv.URL)
	if err != nil {
		t.Fatalf("放行目标回环后直连应成功且不触发 proxyconnect，实际 err=%v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || targetHits.Load() != 1 {
		t.Fatalf("直连目标未按预期命中: status=%d targetHits=%d", resp.StatusCode, targetHits.Load())
	}
	if proxyHits.Load() != 0 {
		t.Fatalf("NewSSRFSafeHTTPClient 不得通过环境代理转发，实际 proxyHits=%d", proxyHits.Load())
	}

	// 2. 清空白名单后，使用全新 SSRF 客户端（不复用前面白名单放行时的 Keep-Alive 连接），回环 / 私网 / 云元数据目标仍被严格拦截
	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "")
	cliBlocked := NewSSRFSafeHTTPClient(3*time.Second, false)
	for _, targetURL := range []string{
		targetSrv.URL,
		"http://192.168.1.1/health",
		"http://169.254.169.254/latest/meta-data/",
	} {
		_, err := cliBlocked.Get(targetURL)
		if err == nil || (!errors.Is(err, ErrSSRFBlocked) && !strings.Contains(err.Error(), ErrSSRFBlocked.Error())) {
			t.Fatalf("受限目标 %s 应被 ErrSSRFBlocked 拦截，实际 err=%v", targetURL, err)
		}
		if strings.Contains(err.Error(), "proxyconnect") {
			t.Fatalf("受限目标 %s 错误不应包含 proxyconnect，实际 err=%v", targetURL, err)
		}
	}
	if targetHits.Load() != 1 || proxyHits.Load() != 0 {
		t.Fatalf("未放行时不得触达目标或代理: targetHits=%d proxyHits=%d", targetHits.Load(), proxyHits.Load())
	}
}
