package api_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

func TestHunt206_SiteIconBlocksDirectAndRedirectSSRF(t *testing.T) {
	ctx := context.Background()
	notify.SetAllowedPrivateRangesResolver(nil)
	t.Cleanup(func() { notify.SetAllowedPrivateRangesResolver(nil) })

	tmpDir := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3809,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "site_icon_ssrf.db"),
		DBWALEnable:                      true,
		SecretKey:                        "hunt206_secret_key_001",
		ResourceSecretKey:                "hunt206_res_secret_001",
		APIToken:                         "hunt206_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	defer database.Close()

	lru := cache.NewShardedLRU(128, 4)
	defer lru.Close()

	authSvc := auth.NewService(boot, database, nil, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}

	cfgMgr := config.NewManager(boot, database)
	srv := api.NewServer(api.Dependencies{
		DB:     database,
		Auth:   authSvc,
		Config: cfgMgr,
		Cache:  lru,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	adminTok := loginTestToken(t, ts.URL, "admin", "Admin@2026!")

	// 内网敏感图像服务（监听 IPv4 127.0.0.1，严禁被 /api/v1/site/icon/{id} 直接或经 302 跳转触达）
	var internalHits atomic.Int64
	internalImgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		internalHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(samplePNGBytes)
	}))
	defer internalImgSrv.Close()

	// 1. 直接指向回环 127.0.0.1 且未放行白名单：必须在请求前被 ValidateExternalURL 拦截，internalHits == 0
	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", "")
	directLoopbackSite, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "DirectLoopback",
		Domain:   "direct-loopback.example.test",
		URL:      internalImgSrv.URL,
		Pri:      1,
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("创建测试站点失败: %v", err)
	}

	resp, body := doAuthedJSON(t, http.MethodGet, ts.URL+"/api/v1/site/icon/"+strconv.FormatInt(directLoopbackSite.ID, 10), adminTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /site/icon 状态异常: %d body=%s", resp.StatusCode, string(body))
	}
	var iconResp1 struct {
		Success bool `json:"success"`
		Data    struct {
			Icon     string `json:"icon"`
			Fallback bool   `json:"fallback"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &iconResp1); err != nil {
		t.Fatalf("解析 JSON 失败: %v body=%s", err, string(body))
	}
	if !iconResp1.Data.Fallback || strings.Contains(iconResp1.Data.Icon, "image/png") {
		t.Fatalf("直接指向 127.0.0.1 应被 SSRF 拦截并回退 SVG，实际=%s", string(body))
	}
	if internalHits.Load() != 0 {
		t.Fatalf("内网图像服务不应被直接访问，实际 internalHits=%d", internalHits.Load())
	}

	// 2. 构造 /favicon.ico 返回 302 指向 127.0.0.1 内部图像服务：
	//    使用独立 [::1] 监听模拟已放行源站（仅放行 ::1/128，绝不放行 127.0.0.1），
	//    覆盖直连 (Proxy=0) 与代理 (Proxy=1) 两条路径，确保 CheckRedirect 严格拦截 302 跳向 127.0.0.1。
	ln6, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("当前测试环境不支持 IPv6 loopback [::1]: %v", err)
	}
	var redirectOriginHits atomic.Int64
	redirectOriginSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/favicon.ico" {
			redirectOriginHits.Add(1)
			http.Redirect(w, r, internalImgSrv.URL+"/secret.png", http.StatusFound)
			return
		}
		http.NotFound(w, r)
	}))
	redirectOriginSrv.Listener = ln6
	redirectOriginSrv.Start()
	defer redirectOriginSrv.Close()

	// 仅放行 ::1/128 作为源站，127.0.0.1 保持受限拦截
	t.Setenv("IMAGE_PROXY_ALLOWED_PRIVATE_RANGES", `["::1/128"]`)

	// 2a. 直连模式（site.Proxy == 0）：源站被访问 1 次返回 302，内网 127.0.0.1 必须 0 命中
	redirectSiteDirect, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "RedirectDirect",
		Domain:   "redirect-direct.example.test",
		URL:      redirectOriginSrv.URL,
		Proxy:    0,
		Pri:      2,
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("创建直连重定向测试站点失败: %v", err)
	}
	resp, body = doAuthedJSON(t, http.MethodGet, ts.URL+"/api/v1/site/icon/"+strconv.FormatInt(redirectSiteDirect.ID, 10), adminTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /site/icon (redirect direct) 状态异常: %d body=%s", resp.StatusCode, string(body))
	}
	var iconResp2 struct {
		Data struct {
			Icon     string `json:"icon"`
			Fallback bool   `json:"fallback"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &iconResp2); err != nil {
		t.Fatalf("解析 JSON 失败: %v", err)
	}
	if redirectOriginHits.Load() != 1 {
		t.Fatalf("期望直连源站收到 1 次 /favicon.ico 请求，实际=%d", redirectOriginHits.Load())
	}
	if internalHits.Load() != 0 {
		t.Fatalf("直连 302 跳向 127.0.0.1 必须被 CheckRedirect 阻断，实际 internalHits=%d", internalHits.Load())
	}
	if !iconResp2.Data.Fallback || strings.Contains(iconResp2.Data.Icon, "image/png") {
		t.Fatalf("直连 302 SSRF 拦截后不得回传内网 PNG，实际=%s", string(body))
	}

	// 2b. 代理模式（site.Proxy == 1 + 显式 HTTP 代理）：经代理访问源站收到 302 跳向 127.0.0.1 同样被 CheckRedirect 阻断
	var proxyForwardHits atomic.Int64
	testProxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyForwardHits.Add(1)
		if strings.Contains(r.URL.Host, "127.0.0.1") {
			// 若 CheckRedirect 漏拦，代理会转发至 127.0.0.1
			internalHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(samplePNGBytes)
			return
		}
		http.Redirect(w, r, internalImgSrv.URL+"/secret.png", http.StatusFound)
	}))
	defer testProxySrv.Close()

	if err := database.SetConfig(ctx, "Env:PROXY_HOST", testProxySrv.URL); err != nil {
		t.Fatalf("写入测试 PROXY_HOST 失败: %v", err)
	}
	redirectSiteProxy, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "RedirectProxy",
		Domain:   "redirect-proxy.example.test",
		URL:      redirectOriginSrv.URL,
		Proxy:    1,
		Pri:      3,
		IsActive: true,
	})
	if err != nil {
		t.Fatalf("创建代理重定向测试站点失败: %v", err)
	}
	resp, body = doAuthedJSON(t, http.MethodGet, ts.URL+"/api/v1/site/icon/"+strconv.FormatInt(redirectSiteProxy.ID, 10), adminTok, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /site/icon (redirect proxy) 状态异常: %d body=%s", resp.StatusCode, string(body))
	}
	var iconResp3 struct {
		Data struct {
			Icon     string `json:"icon"`
			Fallback bool   `json:"fallback"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &iconResp3); err != nil {
		t.Fatalf("解析 JSON 失败: %v", err)
	}
	if proxyForwardHits.Load() != 1 {
		t.Fatalf("期望代理仅收到初始 1 次请求，绝不转发重定向目标，实际 proxyForwardHits=%d", proxyForwardHits.Load())
	}
	if internalHits.Load() != 0 {
		t.Fatalf("代理模式 302 跳向 127.0.0.1 必须被 CheckRedirect 阻断，实际 internalHits=%d", internalHits.Load())
	}
	if !iconResp3.Data.Fallback || strings.Contains(iconResp3.Data.Icon, "image/png") {
		t.Fatalf("代理模式 302 SSRF 拦截后不得回传内网 PNG，实际=%s", string(body))
	}
}
