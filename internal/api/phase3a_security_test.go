package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

func newPhase3ASecurityEnv(t *testing.T) (*httptest.Server, *db.DB, *auth.Service, *atomic.Int32) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "phase3a.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open 失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		ConfigDir:                        tmpDir,
		SecretKey:                        "phase3a_test_secret_key_abcdef123456",
		ResourceSecretKey:                "phase3a_test_res_key_abcdef123456",
		APIToken:                         "phase3a_test_api_token_123456",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	cfgMgr := &config.Manager{Bootstrap: boot, Store: database}
	authSvc := auth.NewService(boot, database, nil, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin 失败: %v", err)
	}
	normalHash, err := auth.HashPassword("Member@2026!")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "alice",
		HashedPassword: normalHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatalf("创建普通用户失败: %v", err)
	}

	var rssHits atomic.Int32
	mockRSS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rssHits.Add(1)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>Mock</title></channel></rss>`))
	}))
	t.Cleanup(mockRSS.Close)

	if _, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "MockRSS",
		Domain:   "mockrss.example.com",
		URL:      mockRSS.URL,
		RSS:      mockRSS.URL + "/rss.xml",
		Public:   1,
		IsActive: true,
	}); err != nil {
		t.Fatalf("写入测试站点失败: %v", err)
	}

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatalf("NewBundleRegistry 失败: %v", err)
	}
	siteRepo := chain.NewDBSiteRepository(database).WithBundleRegistry(reg)
	siteChain := chain.NewSiteChain(reg, nil, nil, nil, siteRepo)
	siteChain.SetHTTPClient(mockRSS.Client())

	subRepo := chain.NewDBSubscribeRepository(database)
	if _, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:   "Sample Show",
		Year:   "2026",
		Type:   domain.MediaTypeTV,
		TMDBID: 770001,
		Season: 1,
		State:  chain.SubscribeStateRunning,
	}); err != nil {
		t.Fatalf("写入测试订阅失败: %v", err)
	}
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{Repo: subRepo})

	srv := NewServer(Dependencies{
		Config:         cfgMgr,
		DB:             database,
		Auth:           authSvc,
		SiteChain:      siteChain,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, database, authSvc, &rssHits
}

func loginForPhase3ATest(t *testing.T, baseURL, username, password string) (string, *http.Cookie) {
	t.Helper()
	payload, _ := json.Marshal(map[string]string{
		"username": username,
		"password": password,
	})
	resp, err := http.Post(baseURL+"/api/v1/login/access-token", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("登录请求失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("用户 %s 登录返回非 200: %d", username, resp.StatusCode)
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || strings.TrimSpace(out.AccessToken) == "" {
		t.Fatalf("登录响应缺少 access_token: err=%v token=%q", err, out.AccessToken)
	}
	var resCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "MoviePilot" {
			resCookie = c
			break
		}
	}
	return out.AccessToken, resCookie
}

func doBearerJSONForPhase3A(t *testing.T, method, url, token string, body any) (*http.Response, []byte) {
	t.Helper()
	var bodyReader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, bodyReader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	rawBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, rawBody
}

// TestBugP1_01_SubscribeRefreshRequiresAdmin 验证 GET /api/v1/subscribe/refresh 仅允许管理员调用：
// 未登录返回 401，普通用户严格返回 403 且不触发全局 RSS 巡检，管理员返回 200。
func TestBugP1_01_SubscribeRefreshRequiresAdmin(t *testing.T) {
	ts, _, _, rssHits := newPhase3ASecurityEnv(t)

	// 1. 匿名访问必须返回 401
	unauthResp, err := http.Get(ts.URL + "/api/v1/subscribe/refresh")
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("匿名调 GET /api/v1/subscribe/refresh 应返回 401，实际=%d", unauthResp.StatusCode)
	}

	// 2. 普通用户访问必须严格返回 403 且不得触发任何 RSS 抓取
	memberTok, _ := loginForPhase3ATest(t, ts.URL, "alice", "Member@2026!")
	memberResp, memberBody := doBearerJSONForPhase3A(t, http.MethodGet, ts.URL+"/api/v1/subscribe/refresh", memberTok, nil)
	if memberResp.StatusCode != http.StatusForbidden {
		t.Fatalf("普通用户调 GET /api/v1/subscribe/refresh 应严格返回 403，实际=%d body=%s", memberResp.StatusCode, string(memberBody))
	}
	if rssHits.Load() != 0 {
		t.Fatalf("普通用户越权调用被拒后不应触发 RSS 抓取，实际命中 %d 次", rssHits.Load())
	}

	// 3. 管理员访问返回 200 并正常触发巡检
	adminTok, _ := loginForPhase3ATest(t, ts.URL, "admin", "Admin@2026!")
	adminResp, adminBody := doBearerJSONForPhase3A(t, http.MethodGet, ts.URL+"/api/v1/subscribe/refresh", adminTok, nil)
	if adminResp.StatusCode != http.StatusOK {
		t.Fatalf("管理员调 GET /api/v1/subscribe/refresh 应返回 200，实际=%d body=%s", adminResp.StatusCode, string(adminBody))
	}
	if rssHits.Load() == 0 {
		t.Fatalf("管理员调 GET /api/v1/subscribe/refresh 应触发活跃 RSS 巡检")
	}
}

// TestBugP1_03_LogoutRevokesBearerJWTAndResourceCookie 验证登出双端点（/api/v1/auth/logout 与 /api/v1/login/logout）
// 均立即吊销 Bearer JWT 与 MoviePilot Cookie，不影响同用户其他活跃会话，重新登录的新 JWT 可正常访问，
// 且内部吊销配置键严禁通过 /api/v1/system/setting 接口读写。
func TestBugP1_03_LogoutRevokesBearerJWTAndResourceCookie(t *testing.T) {
	ts, _, authSvc, _ := newPhase3ASecurityEnv(t)

	callCurrent := func(token string) int {
		t.Helper()
		resp, _ := doBearerJSONForPhase3A(t, http.MethodGet, ts.URL+"/api/v1/user/current", token, nil)
		return resp.StatusCode
	}

	callLogout := func(endpoint, token string, cookie *http.Cookie) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+endpoint, nil)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp
	}

	// 1. 同一用户登录两个独立会话，均返回 200
	tok1, cookie1 := loginForPhase3ATest(t, ts.URL, "admin", "Admin@2026!")
	tok2, _ := loginForPhase3ATest(t, ts.URL, "admin", "Admin@2026!")
	if st := callCurrent(tok1); st != http.StatusOK {
		t.Fatalf("登录后 GET /api/v1/user/current 应返回 200，实际=%d", st)
	}
	if st := callCurrent(tok2); st != http.StatusOK {
		t.Fatalf("第二会话 GET /api/v1/user/current 应返回 200，实际=%d", st)
	}

	// 2. 通过 POST /api/v1/auth/logout 登出会话 1
	logoutResp1 := callLogout("/api/v1/auth/logout", tok1, cookie1)
	if logoutResp1.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/auth/logout 应返回 200，实际=%d", logoutResp1.StatusCode)
	}
	// 复用旧 Bearer JWT 必须返回 401
	if st := callCurrent(tok1); st != http.StatusUnauthorized {
		t.Fatalf("登出后复用旧 Bearer JWT 应返回 401，实际=%d", st)
	}
	// 复用旧 MoviePilot resource Cookie 调受保护资源端点必须返回 401
	if cookie1 != nil {
		resReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/system/logging", nil)
		resReq.AddCookie(cookie1)
		resResp, err := http.DefaultClient.Do(resReq)
		if err != nil {
			t.Fatal(err)
		}
		_ = resResp.Body.Close()
		if resResp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("登出后复用旧 resource Cookie 应返回 401，实际=%d", resResp.StatusCode)
		}
	}
	// 会话 2 不受会话 1 登出影响
	if st := callCurrent(tok2); st != http.StatusOK {
		t.Fatalf("登出会话 1 不应影响同用户另一活跃会话 2，实际=%d", st)
	}

	// 3. 通过 POST /api/v1/login/logout 登出会话 2
	logoutResp2 := callLogout("/api/v1/login/logout", tok2, nil)
	if logoutResp2.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/login/logout 应返回 200，实际=%d", logoutResp2.StatusCode)
	}
	if st := callCurrent(tok2); st != http.StatusUnauthorized {
		t.Fatalf("经 /api/v1/login/logout 登出后复用旧 Bearer JWT 应返回 401，实际=%d", st)
	}

	// 4. 重新登录获取新 JWT 返回 200
	tok3, _ := loginForPhase3ATest(t, ts.URL, "admin", "Admin@2026!")
	if st := callCurrent(tok3); st != http.StatusOK {
		t.Fatalf("重新登录获取新 JWT 应返回 200，实际=%d", st)
	}

	// 5. 内部吊销键严禁通过 /api/v1/system/setting 读写
	getBlkResp, getBlkBody := doBearerJSONForPhase3A(t, http.MethodGet, ts.URL+"/api/v1/system/setting/"+auth.RevokedTokensConfigKey, tok3, nil)
	if getBlkResp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /system/setting/%s 应返回 403，实际=%d body=%s", auth.RevokedTokensConfigKey, getBlkResp.StatusCode, string(getBlkBody))
	}
	postBlkResp, postBlkBody := doBearerJSONForPhase3A(t, http.MethodPost, ts.URL+"/api/v1/system/setting/"+auth.RevokedTokensConfigKey, tok3, map[string]any{})
	if postBlkResp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST /system/setting/%s 应返回 403，实际=%d body=%s", auth.RevokedTokensConfigKey, postBlkResp.StatusCode, string(postBlkBody))
	}

	// 6. 短 TTL 令牌登出后过期自动回收
	adminUser, err := authSvc.Authenticate(context.Background(), "admin", "Admin@2026!", "", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	shortTok, err := authSvc.CreateToken(adminUser.ID, adminUser.Name, true, 2, auth.PurposeAuthentication, "", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	beforeCnt := authSvc.RevokedTokenCount()
	_ = callLogout("/api/v1/auth/logout", shortTok, nil)
	if authSvc.RevokedTokenCount() != beforeCnt+1 {
		t.Fatalf("短 TTL 令牌登出后应写入吊销表: before=%d after=%d", beforeCnt, authSvc.RevokedTokenCount())
	}
	time.Sleep(1100 * time.Millisecond)
	if pruned, err := authSvc.PruneRevokedTokens(context.Background()); err != nil || pruned < 1 {
		t.Fatalf("过期吊销条目应被自动回收，实际 pruned=%d err=%v", pruned, err)
	}
}

// TestBugP1_03_LogoutReportsFailureWhenRevocationPersistenceFails 验证吊销持久化失败时登出不得返回成功，
// 且已写入内存的吊销状态继续生效。
func TestBugP1_03_LogoutReportsFailureWhenRevocationPersistenceFails(t *testing.T) {
	ts, database, authSvc, _ := newPhase3ASecurityEnv(t)
	tok, _ := loginForPhase3ATest(t, ts.URL, "admin", "Admin@2026!")

	if removed, err := authSvc.PruneRevokedTokens(context.Background()); err != nil || removed != 0 {
		t.Fatalf("预加载吊销表失败: removed=%d err=%v", removed, err)
	}
	beforeCnt := authSvc.RevokedTokenCount()
	if err := database.Close(); err != nil {
		t.Fatalf("关闭数据库以注入持久化失败: %v", err)
	}

	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/auth/logout", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("登出请求失败: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("持久化失败时登出应返回 500，实际=%d body=%s", resp.StatusCode, string(body))
	}
	var payload struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("解析登出失败响应失败: %v body=%s", err, string(body))
	}
	if payload.Success {
		t.Fatalf("持久化失败时登出不得报告成功: %s", string(body))
	}
	if authSvc.RevokedTokenCount() != beforeCnt+1 {
		t.Fatalf("持久化失败时应保留内存吊销状态: before=%d after=%d", beforeCnt, authSvc.RevokedTokenCount())
	}
}
