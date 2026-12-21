package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestParityP1A_APITokenFullAppRestartAndMCPRace(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	const (
		initialEnvTok = "parity_p1a_initial_env_tok_001"
		hotSettingTok = "parity_p1a_hot_setting_tok_002"
	)
	envContent := fmt.Sprintf(`HOST=127.0.0.1
PORT=13831
SECRET_KEY=parity_p1a_secret_key_0001
RESOURCE_SECRET_KEY=parity_p1a_res_key_0001
API_TOKEN=%s
SUPERUSER=admin
SUPERUSER_PASSWORD=ParityAdmin@2026!
`, initialEnvTok)
	if err := os.WriteFile(filepath.Join(tmpDir, "app.env"), []byte(envContent), 0o644); err != nil {
		t.Fatal(err)
	}

	buildTestApp := func() *App {
		t.Helper()
		app, err := BuildApp(ctx, AppOptions{
			ConfigDir:               tmpDir,
			EchoStderr:              false,
			DisablePlugins:          true,
			DisableTelegramPolling:  true,
			ScheduleSearchDelayFunc: func(context.Context) error { return nil },
		})
		if err != nil {
			t.Fatalf("BuildApp 失败: %v", err)
		}
		return app
	}

	callMCPToolsList := func(baseURL, apiKey string) int {
		t.Helper()
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
		req, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/mcp", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if apiKey != "" {
			req.Header.Set("X-API-KEY", apiKey)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	// 1. 首次启动：使用 app.env 中的初始 API_TOKEN 调用 MCP 成功
	app1 := buildTestApp()
	ts1 := httptest.NewServer(app1.APIServer.Handler())
	if code := callMCPToolsList(ts1.URL, initialEnvTok); code != http.StatusOK {
		t.Fatalf("首次启动初始 API_TOKEN 调 MCP 应返回 200，实际=%d", code)
	}

	// 2. 登录交互式超管，经 POST /api/v1/system/setting/API_TOKEN 热更新
	loginResp, err := http.Post(ts1.URL+"/api/v1/login/access-token", "application/x-www-form-urlencoded", strings.NewReader("username=admin&password=ParityAdmin@2026!"))
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("管理员登录失败: err=%v resp=%v", err, loginResp)
	}
	var tokObj struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&tokObj)
	_ = loginResp.Body.Close()

	postSettingAPIToken := func(baseURL, val string) int {
		t.Helper()
		raw, _ := json.Marshal(val)
		req, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/system/setting/API_TOKEN", bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tokObj.AccessToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp.StatusCode
	}

	if code := postSettingAPIToken(ts1.URL, hotSettingTok); code != http.StatusOK {
		t.Fatalf("POST /api/v1/system/setting/API_TOKEN 失败: %d", code)
	}
	if code := callMCPToolsList(ts1.URL, initialEnvTok); code != http.StatusUnauthorized {
		t.Fatalf("热更新后旧 API_TOKEN 调 MCP 必须 401，实际=%d", code)
	}
	if code := callMCPToolsList(ts1.URL, hotSettingTok); code != http.StatusOK {
		t.Fatalf("热更新后新 API_TOKEN 调 MCP 必须立即 200，实际=%d", code)
	}

	// 3. -race 并发读写压测：并发修改 API_TOKEN 与并发 MCP 鉴权，验证零 data race
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				_ = postSettingAPIToken(ts1.URL, fmt.Sprintf("race_tok_%d_%d", idx, j))
			}
		}(i)
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 15; j++ {
				_ = callMCPToolsList(ts1.URL, hotSettingTok)
			}
		}()
	}
	wg.Wait()

	// 4. 显式清空 API_TOKEN 为 "" 并关闭应用
	if code := postSettingAPIToken(ts1.URL, ""); code != http.StatusOK {
		t.Fatalf("清空 API_TOKEN 失败: %d", code)
	}
	if code := callMCPToolsList(ts1.URL, initialEnvTok); code != http.StatusUnauthorized {
		t.Fatalf("清空后旧令牌调 MCP 必须 401，实际=%d", code)
	}
	ts1.Close()
	if errs := RunDeterministicShutdown(app1.ShutdownStepsFor(nil)); len(errs) > 0 {
		t.Fatalf("app1 停机失败: %v", errs)
	}

	// 5. 不改动 app.env（仍残留旧 API_TOKEN）重启 app2：旧令牌严禁复活！
	app2 := buildTestApp()
	defer func() {
		if errs := RunDeterministicShutdown(app2.ShutdownStepsFor(nil)); len(errs) > 0 {
			t.Errorf("app2 停机失败: %v", errs)
		}
	}()
	if got := app2.Config.Bootstrap.GetAPIToken(); got != "" {
		t.Fatalf("重启后已清空的 API_TOKEN 复活为旧 env 值: got=%q", got)
	}
	ts2 := httptest.NewServer(app2.APIServer.Handler())
	defer ts2.Close()
	if code := callMCPToolsList(ts2.URL, initialEnvTok); code != http.StatusUnauthorized {
		t.Fatalf("重启后旧 env API_TOKEN 调 MCP 必须保持 401（禁止复活），实际=%d", code)
	}
}
