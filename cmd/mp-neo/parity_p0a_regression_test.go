package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

// TestParityP0A_SecretKeyPersistAcrossAppRestarts 验证 D10-01：
// 无显式 SECRET_KEY / RESOURCE_SECRET_KEY 时，首次 BuildApp 自动持久化 <ConfigDir>/.secret_key (0600)，
// 二次重启加载得到一致密钥，首次签发的登录 JWT 与 .strm /redirect 签名重启后依然验证通过；
// 且显式 env SECRET_KEY 优先生效。
func TestParityP0A_SecretKeyPersistAcrossAppRestarts(t *testing.T) {
	t.Setenv("SECRET_KEY", "")
	t.Setenv("RESOURCE_SECRET_KEY", "")
	t.Setenv("SUPERUSER", "admin")
	t.Setenv("SUPERUSER_PASSWORD", "ParityAdmin@2026!")

	ctx := context.Background()
	cfgDir := t.TempDir()
	keyPath := filepath.Join(cfgDir, ".secret_key")

	// 1. 首次启动 BuildApp
	app1, err := BuildApp(ctx, AppOptions{
		ConfigDir:               cfgDir,
		EchoStderr:              false,
		DisablePlugins:          true,
		DisableTelegramPolling:  true,
		ScheduleSearchDelayFunc: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatalf("首次 BuildApp 失败: %v", err)
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		_ = RunDeterministicShutdown(app1.ShutdownStepsFor(nil))
		t.Fatalf("首次启动后未生成 .secret_key: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		_ = RunDeterministicShutdown(app1.ShutdownStepsFor(nil))
		t.Fatalf(".secret_key 权限应为 0600，实际=%04o", info.Mode().Perm())
	}

	// 首次启动签发登录 JWT 与 /redirect 签名
	ts1 := httptest.NewServer(app1.APIServer.Handler())
	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "ParityAdmin@2026!")
	loginResp, err := http.PostForm(ts1.URL+"/api/v1/login/access-token", form)
	if err != nil || loginResp.StatusCode != http.StatusOK {
		ts1.Close()
		_ = RunDeterministicShutdown(app1.ShutdownStepsFor(nil))
		t.Fatalf("首次启动登录失败: resp=%v err=%v", loginResp, err)
	}
	var loginPayload struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&loginPayload)
	_ = loginResp.Body.Close()
	ts1.Close()
	if loginPayload.AccessToken == "" {
		_ = RunDeterministicShutdown(app1.ShutdownStepsFor(nil))
		t.Fatalf("首次登录未签发 access_token")
	}

	secret1 := app1.Bootstrap.SecretKey
	resSecret1 := app1.Bootstrap.ResourceSecretKey
	redirectSig := strm.SignRedirectParams(resSecret1, "u115", "pc_demo_01", "", "fid_demo_01", "Movies/Example (2026)/Example.mkv")
	if !strm.VerifyRedirectSignature(resSecret1, redirectSig, "u115", "pc_demo_01", "", "fid_demo_01", "Movies/Example (2026)/Example.mkv") {
		_ = RunDeterministicShutdown(app1.ShutdownStepsFor(nil))
		t.Fatalf("首次签发的 /redirect 签名自检失败")
	}

	// 优雅关闭第一次实例，模拟进程重启
	_ = RunDeterministicShutdown(app1.ShutdownStepsFor(nil))

	// 2. 二次重启 BuildApp（相同 ConfigDir，无显式 env）
	app2, err := BuildApp(ctx, AppOptions{
		ConfigDir:               cfgDir,
		EchoStderr:              false,
		DisablePlugins:          true,
		DisableTelegramPolling:  true,
		ScheduleSearchDelayFunc: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatalf("二次重启 BuildApp 失败: %v", err)
	}
	defer func() { _ = RunDeterministicShutdown(app2.ShutdownStepsFor(nil)) }()

	if app2.Bootstrap.SecretKey != secret1 {
		t.Fatalf("重启后 SecretKey 不一致")
	}
	if app2.Bootstrap.ResourceSecretKey != resSecret1 {
		t.Fatalf("重启后 ResourceSecretKey 不一致")
	}
	// 首次签发的 JWT 在二次重启后依然能通过 DecodeToken 与真实受保护路由校验
	if payload, err := app2.Auth.DecodeToken(loginPayload.AccessToken, auth.PurposeAuthentication); err != nil || payload.Username != "admin" {
		t.Fatalf("重启后旧 JWT 验签失败: err=%v payload=%+v", err, payload)
	}
	reqCheck := httptest.NewRequest(http.MethodGet, "/api/v1/user/current", nil)
	reqCheck.Header.Set("Authorization", "Bearer "+loginPayload.AccessToken)
	recCheck := httptest.NewRecorder()
	app2.APIServer.Handler().ServeHTTP(recCheck, reqCheck)
	if recCheck.Code != http.StatusOK {
		t.Fatalf("重启后携带旧 JWT 请求 /api/v1/user/current 期望 200，实际=%d body=%s", recCheck.Code, recCheck.Body.String())
	}
	// 首次签发的 /redirect 签名在二次重启后依然通过校验（不 403）
	if !strm.VerifyRedirectSignature(app2.Bootstrap.ResourceSecretKey, redirectSig, "u115", "pc_demo_01", "", "fid_demo_01", "Movies/Example (2026)/Example.mkv") {
		t.Fatalf("重启后旧 /redirect 签名验签失败（将导致全站 403）")
	}

	// 3. 显式 env SECRET_KEY 优先生效
	const explicitEnvKey = "explicit_env_override_secret_key_p0a_2026"
	t.Setenv("SECRET_KEY", explicitEnvKey)
	app3, err := BuildApp(ctx, AppOptions{
		ConfigDir:               cfgDir,
		EchoStderr:              false,
		DisablePlugins:          true,
		DisableTelegramPolling:  true,
		ScheduleSearchDelayFunc: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatalf("显式 env BuildApp 失败: %v", err)
	}
	defer func() { _ = RunDeterministicShutdown(app3.ShutdownStepsFor(nil)) }()
	if app3.Bootstrap.SecretKey != explicitEnvKey {
		t.Fatalf("显式 env SECRET_KEY 未优先生效")
	}
}

// TestParityP0A_AppSiteProxyHotReloadEndToEnd 验证 D7-01 在 BuildApp 全装配中：
// 配置并热切换 PROXY_HOST 后，启用 proxy=1 的站点经由搜索/测活接口走观测代理，proxy=0 走直连。
func TestParityP0A_AppSiteProxyHotReloadEndToEnd(t *testing.T) {
	ctx := context.Background()
	app, _, authReq, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/public"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		default:
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>Example</title><item><title>AppProxy.Show.S01E01.1080p</title><link>http://example.com/1</link><enclosure url="http://example.com/1.torrent" length="1024" type="application/x-bittorrent"/></item></channel></rss>`))
		}
	}))
	defer targetSrv.Close()

	var proxyHits atomic.Int64
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		target := r.RequestURI
		if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
			target = "http://" + r.Host + r.RequestURI
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxySrv.Close()

	// 热写入全局 PROXY_HOST
	if _, _, _, err := app.Config.UpdateEnv(ctx, map[string]any{"PROXY_HOST": proxySrv.URL}); err != nil {
		t.Fatalf("热更新 PROXY_HOST 失败: %v", err)
	}

	// 新建两个公开测试站点：1 个开启 proxy=1，1 个关闭 proxy=0
	proxyRow, err := app.DB.UpsertSite(ctx, &db.SiteRow{
		Name:     "ProxyPublicSite",
		Domain:   "pub-proxy.example.com",
		URL:      targetSrv.URL + "/public",
		RSS:      targetSrv.URL + "/rss",
		Proxy:    1,
		Public:   1,
		IsActive: true,
		Timeout:  10,
	})
	if err != nil {
		t.Fatalf("创建代理站点失败: %v", err)
	}
	directRow, err := app.DB.UpsertSite(ctx, &db.SiteRow{
		Name:     "DirectPublicSite",
		Domain:   "pub-direct.example.com",
		URL:      targetSrv.URL + "/public",
		RSS:      targetSrv.URL + "/rss",
		Proxy:    0,
		Public:   1,
		IsActive: true,
		Timeout:  10,
	})
	if err != nil {
		t.Fatalf("创建直连站点失败: %v", err)
	}

	// 经真实 API 手动测活接口：proxy=1 命中代理，proxy=0 不命中代理
	resp1 := authReq(http.MethodGet, "/api/v1/site/test/"+strconv.FormatInt(proxyRow.ID, 10), nil)
	body1 := string(readTestRespBody(t, resp1))
	if resp1.StatusCode != http.StatusOK || !strings.Contains(body1, `"success":true`) {
		t.Fatalf("proxy=1 手动测活失败: HTTP=%d body=%s", resp1.StatusCode, body1)
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("proxy=1 手动测活应命中观测代理 1 次，实际=%d", proxyHits.Load())
	}

	resp2 := authReq(http.MethodGet, "/api/v1/site/test/"+strconv.FormatInt(directRow.ID, 10), nil)
	body2 := string(readTestRespBody(t, resp2))
	if resp2.StatusCode != http.StatusOK || !strings.Contains(body2, `"success":true`) {
		t.Fatalf("proxy=0 手动测活失败: HTTP=%d body=%s", resp2.StatusCode, body2)
	}
	if proxyHits.Load() != 1 {
		t.Fatalf("proxy=0 手动测活必须直连不经过代理，实际 proxyHits=%d", proxyHits.Load())
	}
}
