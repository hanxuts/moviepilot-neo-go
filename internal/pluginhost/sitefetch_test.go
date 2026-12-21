package pluginhost

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type mockSiteFetchProvider struct {
	sites    []pluginsdk.SiteSummary
	profiles map[int64]*SiteFetchProfile
}

func (m *mockSiteFetchProvider) ListSites(_ context.Context) ([]pluginsdk.SiteSummary, error) {
	return m.sites, nil
}

func (m *mockSiteFetchProvider) GetSiteFetchProfile(_ context.Context, siteID int64) (*SiteFetchProfile, error) {
	if p, ok := m.profiles[siteID]; ok {
		cp := *p
		return &cp, nil
	}
	return nil, nil
}

func startTestBridge(t *testing.T, granted []string, provider *mockSiteFetchProvider) (*pluginsdk.HostClient, func()) {
	t.Helper()
	tmpDir := t.TempDir()
	token := "test-scoped-token"

	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		RunDir:     filepath.Join(tmpDir, "run"),
	}, Capabilities{
		Sites: provider,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			APIVersion:  pluginsdk.CurrentAPIVersion,
			Runtime:     pluginsdk.RuntimeBinary,
			ID:          "AutoSignInTest",
			Name:        "AutoSignInTest",
			Version:     "1.0.0",
			Binary:      "autosignin-test",
			Permissions: granted,
		},
		grants: &PluginGrantRecord{
			PluginID: "AutoSignInTest",
			Version:  "1.0.0",
			Granted:  granted,
		},
	}
	mgr.mu.Lock()
	mgr.plugins["AutoSignInTest"] = mp
	mgr.tokenIndex[token] = mp
	mgr.mu.Unlock()

	cleanup := func() {
		_ = mgr.Shutdown(context.Background())
	}
	return pluginsdk.NewHostClient(mgr.hostSocketPath, token), cleanup
}

func TestSiteFetch_PermissionDenied403(t *testing.T) {
	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			1: {ID: 1, Name: "PTTest", Domain: "pt.example.test", URL: "https://pt.example.test", Enabled: true},
		},
	}
	// 仅授予 site:read，未授予 site:fetch
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteRead}, provider)
	defer cleanup()

	_, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 1,
		URL:    "/attendance.php",
	})
	if !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("未授权 site:fetch 应返回 ErrForbidden (403)，实际: %v", err)
	}
}

func TestSiteFetch_CookieUAInject_And_HeaderSanitize(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	var gotCookie, gotUA, gotCustom string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCookie = r.Header.Get("Cookie")
		gotUA = r.Header.Get("User-Agent")
		gotCustom = r.Header.Get("X-Custom-Header")

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Add("Set-Cookie", "secret_session=abc123; HttpOnly")
		w.Header().Add("Set-Cookie2", "legacy_cookie=xyz")
		w.Header().Set("ETag", `"v1"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("签到成功"))
	}))
	defer srv.Close()

	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			1: {
				ID:      1,
				Name:    "ExamplePT",
				Domain:  "pt.example.test",
				URL:     srv.URL,
				Cookie:  "uid=1001; pass=host-secret-cookie",
				UA:      "HostInjectedUA/2.0",
				Enabled: true,
			},
		},
	}
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
	defer cleanup()

	resp, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 1,
		URL:    "/attendance.php",
		Headers: map[string]string{
			"Cookie":          "spoofed=evil",
			"User-Agent":      "SpoofedUA/1.0",
			"Host":            "evil.example.test",
			"X-Custom-Header": "allowed-value",
		},
	})
	if err != nil {
		t.Fatalf("SiteFetch failed: %v", err)
	}
	if resp.StatusCode != http.StatusOK || resp.Body != "签到成功" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	if gotCookie != "uid=1001; pass=host-secret-cookie" {
		t.Fatalf("宿主 Cookie 注入或防覆盖失败，got=%q", gotCookie)
	}
	if gotUA != "HostInjectedUA/2.0" {
		t.Fatalf("宿主 UA 注入或防覆盖失败，got=%q", gotUA)
	}
	if gotCustom != "allowed-value" {
		t.Fatalf("自定义非敏感头未透传，got=%q", gotCustom)
	}
	for k := range resp.Headers {
		kl := strings.ToLower(k)
		if kl == "set-cookie" || kl == "set-cookie2" {
			t.Fatalf("响应头未剥离敏感字段 %q", k)
		}
	}
	if resp.Headers["ETag"] != `"v1"` {
		t.Fatalf("预期保留非敏感响应头 ETag，实际 %+v", resp.Headers)
	}
}

func TestSiteFetch_DefaultURL_RelativePath_And_POST(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"method": r.Method,
			"path":   r.URL.RequestURI(),
			"body":   string(body),
		})
	}))
	defer srv.Close()

	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			2: {ID: 2, Name: "PostPT", Domain: "pt.example.test", URL: srv.URL + "/index.php", Enabled: true},
		},
	}
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
	defer cleanup()

	// 1. 空 URL 默认站点主地址
	r1, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{SiteID: 2})
	if err != nil {
		t.Fatalf("空 URL 默认站点主地址失败: %v", err)
	}
	if !strings.Contains(r1.Body, `"/index.php"`) || !strings.Contains(r1.Body, `"GET"`) {
		t.Fatalf("默认主地址解析异常: %s", r1.Body)
	}

	// 2. 相对路径 + POST
	r2, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 2,
		Method: http.MethodPost,
		URL:    "/api/checkin?source=plugin",
		Body:   "action=sign",
	})
	if err != nil {
		t.Fatalf("POST 相对路径请求失败: %v", err)
	}
	if !strings.Contains(r2.Body, `"POST"`) || !strings.Contains(r2.Body, `"/api/checkin?source=plugin"`) || !strings.Contains(r2.Body, `"action=sign"`) {
		t.Fatalf("POST 请求结果异常: %s", r2.Body)
	}
}

func TestSiteFetch_CrossDomainBlocked(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			1: {ID: 1, Name: "SiteA", Domain: "site-a.example.test", URL: "https://site-a.example.test", Enabled: true},
		},
	}
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
	defer cleanup()

	blockedTargets := []string{
		"https://site-b.example.test/steal",
		"//evil.example.com/steal",
		"http://site-a.example.test/downgrade",
		"https://site-a.example.test:8443/port-mismatch",
		"ftp://site-a.example.test/file",
		"https://user:pass@site-a.example.test/",
	}
	for _, target := range blockedTargets {
		_, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
			SiteID: 1,
			URL:    target,
		})
		if !errors.Is(err, pluginsdk.ErrForbidden) {
			t.Fatalf("跨域名或非法协议 %q 应返回 403 ErrForbidden，实际: %v", target, err)
		}
	}
}

func TestSiteFetch_CrossSiteRedirectBlocked_NoCookieLeak(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	var evilHit atomic.Int32
	evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilHit.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilSrv.Close()

	var siteSrv *httptest.Server
	siteSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cross-redirect":
			http.Redirect(w, r, evilSrv.URL+"/collect", http.StatusFound)
		case "/same-redirect":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			_, _ = w.Write([]byte("cookie=" + r.Header.Get("Cookie")))
		}
	}))
	defer siteSrv.Close()

	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			1: {
				ID:      1,
				Name:    "SiteA",
				Domain:  "pt.example.test",
				URL:     siteSrv.URL,
				Cookie:  "secret=do-not-leak",
				Enabled: true,
			},
		},
	}
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
	defer cleanup()

	// 1. 跨站重定向必须被拦截，且 evilSrv 收到 0 次请求
	_, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 1,
		URL:    "/cross-redirect",
	})
	if !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("跨站重定向应被 403 拦截，实际: %v", err)
	}
	if evilHit.Load() != 0 {
		t.Fatalf("跨站重定向目标不应收到任何请求，实际收到 %d 次", evilHit.Load())
	}

	// 2. 同域重定向应正常跟随且保持 Cookie
	resp, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 1,
		URL:    "/same-redirect",
	})
	if err != nil {
		t.Fatalf("同域重定向应成功: %v", err)
	}
	if resp.Body != "cookie=secret=do-not-leak" {
		t.Fatalf("同域重定向后 Cookie 未保持: %q", resp.Body)
	}
}

func TestSiteFetch_SSRFBlocked_And_SiteNotFound(t *testing.T) {
	// 确保 SSRF 护栏默认开启
	if siteFetchAllowLoopbackForTest {
		t.Fatalf("siteFetchAllowLoopbackForTest 必须默认为 false")
	}

	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			10: {ID: 10, Name: "Localhost", Domain: "localhost", URL: "http://localhost:8080", Enabled: true},
			11: {ID: 11, Name: "Loopback", Domain: "127.0.0.1", URL: "http://127.0.0.1:8080", Enabled: true},
			12: {ID: 12, Name: "IMDS", Domain: "169.254.169.254", URL: "http://169.254.169.254/latest/meta-data/", Enabled: true},
			13: {ID: 13, Name: "Private", Domain: "10.0.0.1", URL: "http://10.0.0.1/admin", Enabled: true},
			14: {ID: 14, Name: "IPv6Loopback", Domain: "::1", URL: "http://[::1]/", Enabled: true},
		},
	}
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
	defer cleanup()

	for _, id := range []int64{10, 11, 12, 13, 14} {
		_, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{SiteID: id})
		if !errors.Is(err, pluginsdk.ErrForbidden) {
			t.Fatalf("SSRF 目标 site_id=%d 应返回 403 ErrForbidden，实际: %v", id, err)
		}
	}

	// 站点不存在
	_, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{SiteID: 9999})
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("站点不存在应返回 404 错误，实际: %v", err)
	}
}

func TestSiteFetch_APIChannel_SunnyPT_APIKeyOnly_NoCookieNoAuth(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	var gotMethod, gotPath, gotAPIKey, gotAuth, gotCookie, gotAccept string
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.RequestURI()
		gotAPIKey = r.Header.Get("X-API-Key")
		gotAuth = r.Header.Get("Authorization")
		gotCookie = r.Header.Get("Cookie")
		gotAccept = r.Header.Get("Accept")

		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Retry-After", "60")
		w.Header().Add("Set-Cookie", "should-not-leak=1")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":0,"msg":"ok","data":{"checked_in":true,"already_checked_in":false,"date":"2026-12-20","points":45,"base_points":25,"streak_bonus":20,"days":20,"total_days":58}}`))
	}))
	defer apiSrv.Close()

	provider := &mockSiteFetchProvider{
		sites: []pluginsdk.SiteSummary{
			{
				ID:        1,
				Name:      "SunnyMock",
				Domain:    "tracker-sunny.example",
				Enabled:   true,
				Schema:    "SunnyPT",
				HasAPIKey: true,
				HasCookie: true,
			},
		},
		profiles: map[int64]*SiteFetchProfile{
			1: {
				ID:      1,
				Name:    "SunnyMock",
				Domain:  "tracker-sunny.example",
				URL:     "https://tracker-sunny.example/",
				APIURL:  apiSrv.URL + "/api/v1/mp",
				Schema:  "SunnyPT",
				Cookie:  "web_session=must-not-send",
				APIKey:  "sunny-secret-api-key-123",
				Token:   "unrelated-token-456",
				Enabled: true,
			},
			2: {
				ID:      2,
				Name:    "SunnyNoKey",
				Domain:  "tracker-sunny.example",
				URL:     "https://tracker-sunny.example/",
				APIURL:  apiSrv.URL + "/api/v1/mp",
				Schema:  "SunnyPT",
				Token:   "only-token-not-apikey",
				Enabled: true,
			},
			3: {
				ID:      3,
				Name:    "SunnyMissingAPIURL",
				Domain:  "tracker-sunny.example",
				URL:     apiSrv.URL,
				Schema:  "SunnyPT",
				APIKey:  "sunny-secret-api-key-123",
				Enabled: true,
			},
			4: {
				ID:      4,
				Name:    "NexusWebOnly",
				Domain:  "tracker-web.example",
				URL:     apiSrv.URL,
				APIURL:  apiSrv.URL + "/api/v1/mp",
				Schema:  "NexusPhp",
				APIKey:  "some-key",
				Enabled: true,
			},
		},
	}
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteRead, pluginsdk.PermSiteFetch}, provider)
	defer cleanup()

	// 0. 端到端 UDS /host/v1/sites 必须透传 Schema / HasAPIKey / HasCookie（防白名单投影丢字段）
	listed, err := client.ListSites(context.Background())
	if err != nil {
		t.Fatalf("client.ListSites failed: %v", err)
	}
	if len(listed) != 1 || listed[0].Schema != "SunnyPT" || !listed[0].HasAPIKey || !listed[0].HasCookie {
		t.Fatalf("UDS ListSites 丢失脱敏架构/凭据状态字段: %+v", listed)
	}

	// 1. 相对路径 /attendance/check-in 自动拼接到 APIURL 基址下，严格仅发送 X-API-Key，剥离插件伪造头与 Cookie/Authorization/覆写头
	resp, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 1,
		Method: http.MethodPost,
		Target: pluginsdk.SiteFetchTargetAPI,
		URL:    "/attendance/check-in",
		Headers: map[string]string{
			"X-API-Key":              "spoofed-key",
			"Authorization":          "Bearer spoofed-bearer",
			"Cookie":                 "spoofed-cookie=1",
			"X-Original-URL":         "/api/v1/user-rcp/api-key",
			"X-HTTP-Method-Override": "DELETE",
		},
	})
	if err != nil {
		t.Fatalf("API 通道 SiteFetch 失败: %v", err)
	}
	if resp.StatusCode != http.StatusOK || gotMethod != http.MethodPost || gotPath != "/api/v1/mp/attendance/check-in" {
		t.Fatalf("请求方法或路径不符合预期: status=%d method=%s path=%s", resp.StatusCode, gotMethod, gotPath)
	}
	if gotAPIKey != "sunny-secret-api-key-123" {
		t.Fatalf("宿主 X-API-Key 注入失败，got=%q", gotAPIKey)
	}
	if gotAuth != "" {
		t.Fatalf("SunnyPT API 通道严禁发送 Authorization 头，got=%q", gotAuth)
	}
	if gotCookie != "" {
		t.Fatalf("SunnyPT API 通道严禁发送 Cookie 头，got=%q", gotCookie)
	}
	if gotAccept != "application/json" {
		t.Fatalf("API 通道应默认附带 Accept: application/json，got=%q", gotAccept)
	}
	if resp.Headers["Cache-Control"] != "private, no-store" || resp.Headers["Retry-After"] != "60" {
		t.Fatalf("应保留 Cache-Control 与 Retry-After 响应头，实际=%+v", resp.Headers)
	}
	if _, leaked := resp.Headers["Set-Cookie"]; leaked {
		t.Fatalf("响应头不得透传 Set-Cookie")
	}

	// 2. 携带完整前缀路径 /api/v1/mp/profile 也不应重复拼接
	_, err = client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 1,
		Method: http.MethodGet,
		Target: pluginsdk.SiteFetchTargetAPI,
		URL:    "/api/v1/mp/profile",
	})
	if err != nil {
		t.Fatalf("重复前缀路径应规范化通过: %v", err)
	}
	if gotPath != "/api/v1/mp/profile" {
		t.Fatalf("路径不应重复拼接，got=%q", gotPath)
	}

	// 3. SunnyPT 未配置 APIKey（仅配置 Token）必须拒绝，不混用 Token
	_, err = client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 2,
		Method: http.MethodPost,
		Target: pluginsdk.SiteFetchTargetAPI,
		URL:    "/attendance/check-in",
	})
	if err == nil || !strings.Contains(err.Error(), "API Key") {
		t.Fatalf("SunnyPT 缺失 APIKey 应明确拒绝并提示，实际: %v", err)
	}

	// 4. APIURL 缺失时 target=api 必须 fail-closed（403），绝不回退 Web URL 发送 API Key
	_, err = client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 3,
		Method: http.MethodPost,
		Target: pluginsdk.SiteFetchTargetAPI,
		URL:    "/attendance/check-in",
	})
	if !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
		t.Fatalf("缺失 APIURL 的 target=api 应返回 ErrPolicyBlocked (403)，实际: %v", err)
	}

	// 5. 纯网页架构（如 NexusPhp）禁止使用 target=api
	_, err = client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 4,
		Method: http.MethodGet,
		Target: pluginsdk.SiteFetchTargetAPI,
		URL:    "/profile",
	})
	if err == nil {
		t.Fatalf("NexusPhp 不应允许走 target=api")
	}
}

func TestSiteFetch_APIChannel_PathBoundaryAndRedirectGuards(t *testing.T) {
	oldHook := siteFetchAllowLoopbackForTest
	siteFetchAllowLoopbackForTest = true
	defer func() { siteFetchAllowLoopbackForTest = oldHook }()

	var forbiddenHit atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/mp/redirect-escape":
			http.Redirect(w, r, "/api/v1/user-rcp/api-key", http.StatusFound)
		case "/api/v1/mp/redirect-ok":
			http.Redirect(w, r, "/api/v1/mp/attendance/status", http.StatusFound)
		case "/api/v1/mp/attendance/status":
			_, _ = w.Write([]byte("key=" + r.Header.Get("X-API-Key") + "|cookie=" + r.Header.Get("Cookie")))
		default:
			forbiddenHit.Add(1)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer apiSrv.Close()

	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			1: {
				ID:      1,
				Name:    "SunnyMock",
				Domain:  "tracker-sunny.example",
				URL:     "https://tracker-sunny.example/",
				APIURL:  apiSrv.URL + "/api/v1/mp",
				Schema:  "SunnyPT",
				Cookie:  "web=secret",
				APIKey:  "sunny-secret-key",
				Enabled: true,
			},
		},
	}
	client, cleanup := startTestBridge(t, []string{pluginsdk.PermSiteFetch}, provider)
	defer cleanup()

	blockedTargets := []string{
		"/../user-rcp/api-key",
		"/%2e%2e/user-rcp/api-key",
		"/%252e%252e/user-rcp/api-key",
		"/..;/user-rcp/api-key",
		"/..%3b/user-rcp/api-key",
		"/attendance/%2f..%2fuser-rcp/api-key",
		"/attendance//check-in",
		"/./attendance/check-in",
		"//user:pass@/attendance/check-in",
		apiSrv.URL + "/api/v1/user-rcp/api-key",
		apiSrv.URL + "/api/v1/mp2/attendance/check-in",
		apiSrv.URL + "//api/v1/mp/attendance/check-in",
		"https://evil.example.test/api/v1/mp/attendance/check-in",
	}
	for _, target := range blockedTargets {
		_, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
			SiteID: 1,
			Method: http.MethodGet,
			Target: pluginsdk.SiteFetchTargetAPI,
			URL:    target,
		})
		if !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
			t.Fatalf("越界 API 路径 %q 应返回 ErrPolicyBlocked (403)，实际: %v", target, err)
		}
	}

	// 重定向逃逸出 /api/v1/mp 前缀必须被拦截，目标不可收到请求
	_, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 1,
		Method: http.MethodGet,
		Target: pluginsdk.SiteFetchTargetAPI,
		URL:    "/redirect-escape",
	})
	if !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
		t.Fatalf("API 通道重定向越界应返回 ErrPolicyBlocked (403)，实际: %v", err)
	}
	if forbiddenHit.Load() != 0 {
		t.Fatalf("越界路径不应收到任何请求，实际收到 %d 次", forbiddenHit.Load())
	}

	// 前缀内同源重定向应放行且维持 X-API-Key、不带 Cookie
	resp, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{
		SiteID: 1,
		Method: http.MethodGet,
		Target: pluginsdk.SiteFetchTargetAPI,
		URL:    "/redirect-ok",
	})
	if err != nil {
		t.Fatalf("API 前缀内同源重定向应成功: %v", err)
	}
	if resp.Body != "key=sunny-secret-key|cookie=" {
		t.Fatalf("同源重定向后凭据头不符合预期: %q", resp.Body)
	}

	// 验证错误脱敏覆盖含首尾空白的 APIKey 与 Token
	sanitized := sanitizeSiteFetchErrMsg("boom key=sunny-secret-key tok=tok-xyz", &SiteFetchProfile{
		APIKey: "  sunny-secret-key \n",
		Token:  " tok-xyz ",
	})
	if strings.Contains(sanitized, "sunny-secret-key") || strings.Contains(sanitized, "tok-xyz") {
		t.Fatalf("错误消息未脱敏 APIKey/Token: %q", sanitized)
	}
}
