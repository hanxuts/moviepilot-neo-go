package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue150_AppWiringPluginHostProxyAndGitHubProxyHotReload(t *testing.T) {
	ctx := context.Background()
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "no_proxy", "all_proxy", "GITHUB_PROXY"} {
		t.Setenv(k, "")
	}

	tmpDir := t.TempDir()
	envContent := `HOST=127.0.0.1
PORT=13831
SECRET_KEY=issue150_test_secret_key_0001
RESOURCE_SECRET_KEY=issue150_test_res_key_0001
API_TOKEN=issue150_test_global_token_0001
SUPERUSER=admin
SUPERUSER_PASSWORD=Issue150Admin@2026!
`
	if err := os.WriteFile(filepath.Join(tmpDir, "app.env"), []byte(envContent), 0o644); err != nil {
		t.Fatal(err)
	}
	app, err := BuildApp(ctx, AppOptions{
		ConfigDir:               tmpDir,
		EchoStderr:              false,
		DisablePlugins:          false,
		DisableTelegramPolling:  true,
		ScheduleSearchDelayFunc: func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatalf("BuildApp 失败: %v", err)
	}
	defer func() {
		if errs := RunDeterministicShutdown(app.ShutdownStepsFor(nil)); len(errs) > 0 {
			t.Errorf("停机失败: %v", errs)
		}
	}()

	if app.PluginMgr == nil {
		t.Fatalf("DisablePlugins=false 时必须初始化 PluginMgr")
	}

	ts := httptest.NewServer(app.APIServer.Handler())
	defer ts.Close()

	// 登录获取交互态管理员 JWT
	loginResp, err := http.Post(ts.URL+"/api/v1/login/access-token", "application/x-www-form-urlencoded", strings.NewReader("username=admin&password=Issue150Admin@2026!"))
	if err != nil {
		t.Fatal(err)
	}
	defer loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("管理员登录失败: %d", loginResp.StatusCode)
	}
	var tokenBody struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(loginResp.Body).Decode(&tokenBody); err != nil || tokenBody.AccessToken == "" {
		t.Fatalf("解析管理员 JWT 失败: %v", err)
	}

	authReq := func(method, path string, body any) *http.Response {
		t.Helper()
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req, rErr := http.NewRequest(method, ts.URL+path, &buf)
		if rErr != nil {
			t.Fatal(rErr)
		}
		req.Header.Set("Authorization", "Bearer "+tokenBody.AccessToken)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, dErr := http.DefaultClient.Do(req)
		if dErr != nil {
			t.Fatal(dErr)
		}
		return resp
	}

	const (
		customRegURL = "http://93.184.216.34/app-e2e/registry.json"
		ghPrefix     = "http://93.184.216.35/gh-mirror/"
	)

	platformKey, err := pluginhost.CurrentPlatformKey()
	if err != nil {
		t.Fatal(err)
	}
	idxA, _ := json.Marshal(pluginsdk.RegistryIndex{
		SchemaVersion: 1,
		Plugins: []pluginsdk.RegistryPlugin{{
			ID:         "AppProxyA",
			Name:       "AppProxyA",
			Version:    "1.0.0",
			APIVersion: pluginsdk.CurrentAPIVersion,
			Runtime:    pluginsdk.RuntimeBinary,
			Artifacts: map[string]pluginsdk.RegistryArtifact{
				platformKey: {URL: "http://93.184.216.34/app-e2e/a.tar.gz", SHA256: hex.EncodeToString(make([]byte, 32)), Size: 10},
			},
		}},
	})
	idxB, _ := json.Marshal(pluginsdk.RegistryIndex{
		SchemaVersion: 1,
		Plugins: []pluginsdk.RegistryPlugin{{
			ID:         "AppProxyB",
			Name:       "AppProxyB",
			Version:    "2.0.0",
			APIVersion: pluginsdk.CurrentAPIVersion,
			Runtime:    pluginsdk.RuntimeBinary,
			Artifacts: map[string]pluginsdk.RegistryArtifact{
				platformKey: {URL: "http://93.184.216.34/app-e2e/b.tar.gz", SHA256: hex.EncodeToString(make([]byte, 32)), Size: 10},
			},
		}},
	})

	var hitsA, hitsB, hitsGHMirror atomic.Int32
	proxyA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		switch r.URL.String() {
		case customRegURL:
			_, _ = w.Write(idxA)
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxyA.Close()

	proxyB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		switch r.URL.String() {
		case customRegURL:
			// 模拟直连目标失败，强制回退走 GITHUB_PROXY 前缀，同时验证 PROXY_HOST + GITHUB_PROXY 串联生效
			http.Error(w, "direct fail", http.StatusBadGateway)
		case ghPrefix + customRegURL:
			hitsGHMirror.Add(1)
			_, _ = w.Write(idxB)
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxyB.Close()

	// 1. 添加一个自定义公网 IP 插件源（无需外网 DNS，完整走生产 SSRF 校验）
	addRes := authReq(http.MethodPost, "/api/v1/plugin/registries", map[string]any{
		"id":   "app-e2e",
		"name": "App E2E",
		"url":  customRegURL,
	})
	if addRes.StatusCode != http.StatusOK {
		t.Fatalf("添加自定义插件源失败: %d", addRes.StatusCode)
	}
	_ = addRes.Body.Close()

	// 2. 通过 /api/v1/system/env 设置 PROXY_HOST=proxyA（无 scheme）-> 拉取目录立刻命中 proxyA
	resEnvA := authReq(http.MethodPost, "/api/v1/system/env", map[string]any{
		"PROXY_HOST": strings.TrimPrefix(proxyA.URL, "http://"),
	})
	if resEnvA.StatusCode != http.StatusOK {
		t.Fatalf("设置 PROXY_HOST(A) 失败: %d", resEnvA.StatusCode)
	}
	_ = resEnvA.Body.Close()

	catA, err := app.PluginMgr.FetchCatalog(ctx)
	if err != nil {
		t.Fatalf("经由应用级 PROXY_HOST(A) 拉取插件目录失败: %v", err)
	}
	foundA := false
	for _, p := range catA.Plugins {
		if p.RegistryID == "app-e2e" && p.ID == "AppProxyA" {
			foundA = true
		}
	}
	if !foundA || hitsA.Load() == 0 {
		t.Fatalf("未命中代理 A 拉取结果: foundA=%v hitsA=%d", foundA, hitsA.Load())
	}

	// 3. 热更新切换 PROXY_HOST=proxyB 并配置 GITHUB_PROXY=ghPrefix -> 无需重启立即命中 proxyB + GITHUB_PROXY 回退！
	aCountBefore := hitsA.Load()
	resEnvB := authReq(http.MethodPost, "/api/v1/system/env", map[string]any{
		"PROXY_HOST":   proxyB.URL,
		"GITHUB_PROXY": ghPrefix,
	})
	if resEnvB.StatusCode != http.StatusOK {
		t.Fatalf("热更新 PROXY_HOST(B) + GITHUB_PROXY 失败: %d", resEnvB.StatusCode)
	}
	_ = resEnvB.Body.Close()

	catB, err := app.PluginMgr.FetchCatalog(ctx)
	if err != nil {
		t.Fatalf("热更新后经由 PROXY_HOST(B) + GITHUB_PROXY 拉取目录失败: %v", err)
	}
	foundB := false
	for _, p := range catB.Plugins {
		if p.RegistryID == "app-e2e" && p.ID == "AppProxyB" && p.FetchedViaProxy {
			foundB = true
		}
	}
	if !foundB || hitsB.Load() == 0 || hitsGHMirror.Load() == 0 {
		t.Fatalf("热更新后未同时命中代理 B 与 GITHUB_PROXY 回退: foundB=%v hitsB=%d hitsGH=%d", foundB, hitsB.Load(), hitsGHMirror.Load())
	}
	if hitsA.Load() != aCountBefore {
		t.Fatalf("热更新切换到代理 B 后不应再访问旧代理 A: before=%d after=%d", aCountBefore, hitsA.Load())
	}
}
