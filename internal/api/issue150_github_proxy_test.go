package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

func TestIssue150_APIGitHubProxyFallbackValidationAndCompatibility(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	t.Setenv("GITHUB_PROXY", "")

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "issue150.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot-Test",
		Host:                     "127.0.0.1",
		Port:                     3001,
		ConfigDir:                tmpDir,
		LogDir:                   filepath.Join(tmpDir, "logs"),
		SecretKey:                "test-secret-key-issue-150",
		ResourceSecretKey:        "test-res-key-issue-150",
		Superuser:                "admin",
		SuperuserPassword:        "TestPass123!",
		AccessTokenExpireMinutes: 60,
	}
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())
	bus := eventbus.New(64)
	defer bus.Close()
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	pm, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		ConfigDir:  tmpDir,
		Superuser:  "admin",
		GitHubProxyProvider: func(c context.Context) string {
			return cfgMgr.GetString(c, "GITHUB_PROXY", "")
		},
	}, pluginhost.Capabilities{
		SystemConfig: database,
		EventBus:     bus,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pm.Shutdown(ctx) }()

	srv := api.NewServer(api.Dependencies{
		DB:            database,
		Config:        cfgMgr,
		Auth:          authSvc,
		Logs:          logMgr,
		Cache:         cache.NewShardedLRU(256, 4),
		Bus:           bus,
		PluginManager: pm,
	})
	handler := srv.Handler()

	// 登录获取管理员 JWT（交互态，满足 RequireInteractiveAdmin）
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/login/access-token", bytes.NewBufferString("username=admin&password=TestPass123!"))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRR := httptest.NewRecorder()
	handler.ServeHTTP(loginRR, loginReq)
	if loginRR.Code != http.StatusOK {
		t.Fatalf("管理员登录失败: %d %s", loginRR.Code, loginRR.Body.String())
	}
	var loginResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(loginRR.Body.Bytes(), &loginResp); err != nil || loginResp.AccessToken == "" {
		t.Fatalf("解析 JWT 失败: %v", err)
	}

	doJSON := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+loginResp.AccessToken)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}

	// 0. DB 尚未配置 GITHUB_PROXY 时，自动兼容进程环境变量 GITHUB_PROXY（并投影至 /api/v1/system/env）
	t.Setenv("GITHUB_PROXY", "https://93.184.216.33/from-env")
	if got := pm.GetDownloadProxy(ctx); got != "https://93.184.216.33/from-env/" {
		t.Fatalf("DB 未配置时应兼容进程环境变量 GITHUB_PROXY，实际=%q", got)
	}
	rrEnvInit := doJSON(http.MethodGet, "/api/v1/system/env", "")
	if rrEnvInit.Code != http.StatusOK {
		t.Fatalf("读取 /api/v1/system/env 失败: %d", rrEnvInit.Code)
	}
	var envInitResp struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rrEnvInit.Body.Bytes(), &envInitResp); err != nil {
		t.Fatal(err)
	}
	if envInitResp.Data["GITHUB_PROXY"] != "https://93.184.216.33/from-env" {
		t.Fatalf("EnvProjection 应投影进程环境变量 GITHUB_PROXY，实际=%v", envInitResp.Data["GITHUB_PROXY"])
	}

	// 1. 非法或 SSRF GITHUB_PROXY 必须在 /api/v1/system/env 保存时直接拦截 400
	for _, bad := range []string{
		"javascript:alert(1)",
		"http://127.0.0.1:8080/",
		"http://169.254.169.254/latest/",
		"http://localhost:7890/",
		"https://user:pass@93.184.216.34/gh/",
		"https://93.184.216.34/gh/?foo=bar",
	} {
		payload, _ := json.Marshal(map[string]any{"GITHUB_PROXY": bad})
		rr := doJSON(http.MethodPost, "/api/v1/system/env", string(payload))
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("非法 GITHUB_PROXY=%q 应返回 400，实际=%d body=%s", bad, rr.Code, rr.Body.String())
		}
	}

	// 2. 通过 /api/v1/system/env 保存合法 GITHUB_PROXY -> /api/v1/plugin/registries 保留 download_proxy="" 同时汇报 effective_download_proxy
	rrSet := doJSON(http.MethodPost, "/api/v1/system/env", `{"GITHUB_PROXY":"https://93.184.216.34/gh"}`)
	if rrSet.Code != http.StatusOK {
		t.Fatalf("保存合法 GITHUB_PROXY 失败: %d %s", rrSet.Code, rrSet.Body.String())
	}

	rrList := doJSON(http.MethodGet, "/api/v1/plugin/registries", "")
	if rrList.Code != http.StatusOK {
		t.Fatalf("查询插件源失败: %d %s", rrList.Code, rrList.Body.String())
	}
	var listResp struct {
		Success bool `json:"success"`
		Data    struct {
			DownloadProxy          string `json:"download_proxy"`
			EffectiveDownloadProxy string `json:"effective_download_proxy"`
			DownloadProxySource    string `json:"download_proxy_source"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rrList.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	if listResp.Data.DownloadProxy != "" {
		t.Fatalf("未在插件页单独配置时 download_proxy 应保持空字符串以兼容表单，实际=%q", listResp.Data.DownloadProxy)
	}
	if listResp.Data.EffectiveDownloadProxy != "https://93.184.216.34/gh/" || listResp.Data.DownloadProxySource != "github_proxy" {
		t.Fatalf("应回退系统 GITHUB_PROXY，实际=%+v", listResp.Data)
	}

	// 3. 在插件页设置独立覆盖 download_proxy -> 优先覆盖系统 GITHUB_PROXY
	rrOverride := doJSON(http.MethodPost, "/api/v1/plugin/registries", `{"download_proxy":"https://93.184.216.35/override/"}`)
	if rrOverride.Code != http.StatusOK {
		t.Fatalf("保存插件页加速覆盖失败: %d %s", rrOverride.Code, rrOverride.Body.String())
	}
	var overrideResp struct {
		Data struct {
			DownloadProxy          string `json:"download_proxy"`
			EffectiveDownloadProxy string `json:"effective_download_proxy"`
			DownloadProxySource    string `json:"download_proxy_source"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rrOverride.Body.Bytes(), &overrideResp); err != nil {
		t.Fatal(err)
	}
	if overrideResp.Data.DownloadProxy != "https://93.184.216.35/override/" ||
		overrideResp.Data.EffectiveDownloadProxy != "https://93.184.216.35/override/" ||
		overrideResp.Data.DownloadProxySource != "plugin" {
		t.Fatalf("插件页覆盖优先级异常: %+v", overrideResp.Data)
	}

	// 4. 清空插件页覆盖 + 修改 GITHUB_PROXY -> 实时生效无需重启
	if rr := doJSON(http.MethodPost, "/api/v1/plugin/registries", `{"download_proxy":""}`); rr.Code != http.StatusOK {
		t.Fatalf("清空插件页覆盖失败: %d", rr.Code)
	}
	if rr := doJSON(http.MethodPost, "/api/v1/system/env", `{"GITHUB_PROXY":"https://93.184.216.36/new-gh/"}`); rr.Code != http.StatusOK {
		t.Fatalf("热更新 GITHUB_PROXY 失败: %d", rr.Code)
	}
	if got := pm.GetDownloadProxy(ctx); got != "https://93.184.216.36/new-gh/" {
		t.Fatalf("修改 GITHUB_PROXY 后应立即实时生效，实际=%q", got)
	}

	// 5. 清空 GITHUB_PROXY -> 回到直连（返回空）
	if rr := doJSON(http.MethodPost, "/api/v1/system/env", `{"GITHUB_PROXY":""}`); rr.Code != http.StatusOK {
		t.Fatalf("清空 GITHUB_PROXY 失败: %d", rr.Code)
	}
	if got := pm.GetDownloadProxy(ctx); got != "" {
		t.Fatalf("清空 GITHUB_PROXY 后应返回空字符串，实际=%q", got)
	}
}
