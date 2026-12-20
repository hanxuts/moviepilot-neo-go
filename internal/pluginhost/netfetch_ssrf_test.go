package pluginhost

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestValidateExternalFetchURL_BlocksPrivateAndBypassVectors(t *testing.T) {
	ctx := context.Background()
	domain.SetAllowedPrivateRangesResolver(nil)
	t.Cleanup(func() { domain.SetAllowedPrivateRangesResolver(nil) })
	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "")

	blocked := []string{
		"http://127.0.0.1:8080/",
		"http://localhost:3000/api",
		"http://service.internal/secret",
		"http://10.0.0.1/admin",
		"http://172.16.0.1/admin",
		"http://192.168.1.1/admin",
		"http://100.64.0.1/cgnat",
		"http://198.18.0.1/fake-ip",
		"http://198.19.255.254/fake-ip",
		"http://[::ffff:198.18.2.133]/fake-ip",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]/",
		"http://[::ffff:127.0.0.1]/",
		"http://[::ffff:169.254.169.254]/",
		"http://0177.0.0.1/",
		"http://2130706433/",
		"http://user:pass@1.1.1.1/",
		"file:///etc/passwd",
		"http://nonexistent.invalid.domain.test/",
	}
	for _, raw := range blocked {
		if err := validateExternalFetchURL(ctx, raw); err == nil {
			t.Fatalf("validateExternalFetchURL 应拦截 %q", raw)
		}
	}
	if err := validateExternalFetchURL(ctx, "https://1.1.1.1/dns-query"); err != nil {
		t.Fatalf("公网 IP 应被放行: %v", err)
	}
}

func TestValidateExternalFetchURL_AllowedPrivateRangesWhitelist(t *testing.T) {
	ctx := context.Background()
	domain.SetAllowedPrivateRangesResolver(nil)
	t.Cleanup(func() { domain.SetAllowedPrivateRangesResolver(nil) })

	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", `["10.20.0.0/16", "172.30.0.0/16", "100.64.0.0/10", "198.18.0.0/15", "0.0.0.0/0", "bad-cidr"]`)

	allowed := []string{
		"http://10.20.1.8:8080/attendance.php",
		"https://172.30.5.6/api",
		"http://100.64.2.9/signin",
		"https://198.18.0.12/index.php",
		"https://198.19.255.254/index.php",
		"http://[::ffff:198.18.2.133]/index.php",
	}
	for _, raw := range allowed {
		if err := validateExternalFetchURL(ctx, raw); err != nil {
			t.Fatalf("白名单 CIDR URL %q 应放行，实际 err=%v", raw, err)
		}
	}

	stillBlocked := []string{
		"http://10.99.0.1/admin",
		"http://172.31.0.5/admin",
		"http://127.0.0.1:8080/",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::1]/",
		"http://localhost:8080/",
		"http://metadata.internal/",
	}
	for _, raw := range stillBlocked {
		err := validateExternalFetchURL(ctx, raw)
		if err == nil {
			t.Fatalf("白名单外受限 URL %q 仍须被拦截", raw)
		}
		if !strings.Contains(err.Error(), "SSRF") {
			t.Fatalf("SSRF 拦截错误文案应明确指出 SSRF 策略，实际=%v", err)
		}
	}
}

type noopNetFetchGateway struct{}

func (noopNetFetchGateway) NetFetch(_ context.Context, _ pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error) {
	return &pluginsdk.NetFetchResponse{StatusCode: http.StatusOK, Body: "ok"}, nil
}

func TestSiteFetchAndNetFetch_PolicyErrorDistinctFromAuthError(t *testing.T) {
	domain.SetAllowedPrivateRangesResolver(nil)
	t.Cleanup(func() { domain.SetAllowedPrivateRangesResolver(nil) })
	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "")

	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("lan-site-ok"))
	}))
	defer localSrv.Close()

	provider := &mockSiteFetchProvider{
		profiles: map[int64]*SiteFetchProfile{
			1: {ID: 1, Name: "LANPrivate", Domain: "10.20.0.8", URL: "http://10.20.0.8/attendance.php", Enabled: true},
			2: {ID: 2, Name: "LocalTest", Domain: "127.0.0.1", URL: localSrv.URL, Enabled: true},
		},
	}

	// 1. 权限不足（未授权 site:fetch）-> 仍是纯鉴权失败 ErrForbidden，不匹配 ErrPolicyBlocked
	unauthClient, unauthCleanup := startTestBridge(t, []string{pluginsdk.PermSiteRead}, provider)
	defer unauthCleanup()
	_, err := unauthClient.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{SiteID: 1})
	if !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("未授权调用应命中 ErrForbidden，实际=%v", err)
	}
	if errors.Is(err, pluginsdk.ErrPolicyBlocked) {
		t.Fatalf("未授权调用不应误判为 ErrPolicyBlocked，实际=%v", err)
	}
	if !strings.Contains(err.Error(), "未在 manifest.yaml 中声明权限") {
		t.Fatalf("未授权错误应保留权限原因，实际=%v", err)
	}

	// 2. 已授权但命中 SSRF -> 命中 ErrPolicyBlocked（同时兼容 ErrForbidden），且文案绝不误导为未授权/令牌无效
	tmpDir := t.TempDir()
	token := "test-policy-token"
	mgr, err := NewManager(Config{
		PluginsDir: tmpDir + "/plugins",
		RunDir:     tmpDir + "/run",
	}, Capabilities{
		Sites:    provider,
		NetFetch: noopNetFetchGateway{},
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer func() { _ = mgr.Shutdown(context.Background()) }()

	granted := []string{pluginsdk.PermSiteFetch, pluginsdk.PermMetadataRead}
	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			APIVersion:  pluginsdk.CurrentAPIVersion,
			Runtime:     pluginsdk.RuntimeBinary,
			ID:          "PolicyErrTest",
			Name:        "PolicyErrTest",
			Version:     "1.0.0",
			Binary:      "policy-test",
			Permissions: granted,
		},
		grants: &PluginGrantRecord{
			PluginID: "PolicyErrTest",
			Version:  "1.0.0",
			Granted:  granted,
		},
	}
	mgr.mu.Lock()
	mgr.plugins["PolicyErrTest"] = mp
	mgr.tokenIndex[token] = mp
	mgr.mu.Unlock()
	client := pluginsdk.NewHostClient(mgr.hostSocketPath, token)

	_, err = client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{SiteID: 1})
	if !errors.Is(err, pluginsdk.ErrPolicyBlocked) || !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("SiteFetch SSRF 拦截应命中 ErrPolicyBlocked 且兼容 ErrForbidden，实际=%v", err)
	}
	assertPolicyErrorNotMisleadingAuth(t, err)

	_, err = client.NetFetch(context.Background(), pluginsdk.NetFetchRequest{URL: "http://172.30.1.1/api"})
	if !errors.Is(err, pluginsdk.ErrPolicyBlocked) || !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("NetFetch SSRF 拦截应命中 ErrPolicyBlocked 且兼容 ErrForbidden，实际=%v", err)
	}
	assertPolicyErrorNotMisleadingAuth(t, err)

	// 3. 默认未放行 127.0.0.1 时 SiteFetch 拒绝访问 localSrv；配置 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES=127.0.0.1/32 后完整建连放行
	if _, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{SiteID: 2}); !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
		t.Fatalf("未配白名单时 localSrv 应被 SSRF 拦截，实际=%v", err)
	}

	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", `["127.0.0.1/32"]`)
	resp, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{SiteID: 2})
	if err != nil {
		t.Fatalf("配置 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES=127.0.0.1/32 后 SiteFetch 应放行建连，实际 err=%v", err)
	}
	if resp.StatusCode != http.StatusOK || resp.Body != "lan-site-ok" {
		t.Fatalf("白名单放行后响应异常: %+v", resp)
	}
	// 同时验证白名单外的 10.20.0.8 依然严格拦截
	if _, err := client.SiteFetch(context.Background(), pluginsdk.SiteFetchRequest{SiteID: 1}); !errors.Is(err, pluginsdk.ErrPolicyBlocked) {
		t.Fatalf("白名单外的私网站点 10.20.0.8 仍须拦截，实际=%v", err)
	}
}

func assertPolicyErrorNotMisleadingAuth(t *testing.T, err error) {
	t.Helper()
	msg := err.Error()
	for _, misleading := range []string{"插件未声明所需权限", "尚未获用户授权", "令牌无效"} {
		if strings.Contains(msg, misleading) {
			t.Fatalf("SSRF 策略拒绝错误文案不得误导包含 %q，实际=%q", misleading, msg)
		}
	}
	if !strings.Contains(msg, "安全策略") || !strings.Contains(msg, "SSRF") {
		t.Fatalf("SSRF 策略拒绝错误文案应明确说明安全策略/SSRF 原因，实际=%q", msg)
	}
}
