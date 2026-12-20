package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type siteAuthGuidanceTestEnv struct {
	srv         *api.Server
	ts          *httptest.Server
	db          *db.DB
	authMgr     *indexer.SiteAuthManager
	sampleSite  string
	validParams map[string]string
	badParams   map[string]string
	adminTok    string
	userTok     string
	apiToken    string
	cleanup     func()
}

func newSiteAuthGuidanceTestEnv(t *testing.T) *siteAuthGuidanceTestEnv {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatalf("加载站点包失败: %v", err)
	}
	authSitesMap := reg.GetAuthSites()
	if len(authSitesMap) == 0 {
		t.Fatal("站点包中未发现可认证站点定义")
	}
	// 动态选取一个认证站点规格用于校验（不在测试代码中硬编码任何真实私有站点名）
	var (
		sampleSiteKey  string
		sampleSiteSpec indexer.AuthSiteSpec
	)
	for k, spec := range authSitesMap {
		if sampleSiteKey == "" || k < sampleSiteKey {
			sampleSiteKey = k
			sampleSiteSpec = spec
		}
	}
	validParams := make(map[string]string, len(sampleSiteSpec.Params))
	badParams := make(map[string]string, len(sampleSiteSpec.Params))
	for pk := range sampleSiteSpec.Params {
		validParams[pk] = "demo-valid-" + pk
		badParams[pk] = "demo-invalid-" + pk
	}
	if len(validParams) == 0 {
		validParams["passkey"] = "demo-valid-passkey"
		badParams["passkey"] = "demo-invalid-passkey"
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3819,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "site_auth_guidance.db"),
		DBWALEnable:                      true,
		SecretKey:                        "site_auth_guidance_test_secret_01",
		ResourceSecretKey:                "site_auth_guidance_res_secret_001",
		APIToken:                         "site_auth_guidance_api_token_xyz",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: boot.DBSQLitePath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	bus := eventbus.New(64)
	lru := cache.NewShardedLRU(128, 4)
	filterEng := filter.NewEngine(nil)

	authMgr := indexer.NewSiteAuthManager(indexer.SiteAuthOptions{
		Registry:  reg,
		Store:     database,
		Events:    bus,
		SecretKey: boot.SecretKey,
		Verifier: func(_ context.Context, siteKey string, _ indexer.AuthSiteSpec, params map[string]string) (indexer.AuthDiagCode, string) {
			if siteKey != sampleSiteKey {
				return indexer.DiagInvalidCredentials, "站点不匹配"
			}
			for pk, want := range validParams {
				if params[pk] != want {
					return indexer.DiagInvalidCredentials, "测试凭据校验失败，请检查认证参数"
				}
			}
			return indexer.DiagOK, "测试站点认证通过"
		},
	})
	sentinel := indexer.NewSiteHealthSentinel(bus)
	udEng := indexer.NewUserDataEngine(nil)
	siteRepo := chain.NewDBSiteRepository(database).WithBundleRegistry(reg)
	siteChain := chain.NewSiteChain(reg, authMgr, sentinel, udEng, siteRepo)
	searchEng := indexer.NewSearchEngine(nil, sentinel)
	searchChain := chain.NewSearchChain(siteChain, searchEng, nil, filterEng)
	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:        subRepo,
		SearchChain: searchChain,
	})

	authSvc := auth.NewService(boot, database, logMgr, nil, authMgr)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	// 创建一个普通非管理员用户，校验权限边界与全局状态读取
	userHash, err := auth.HashPassword("User@2026!")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "member",
		Email:          "member@example.com",
		HashedPassword: userHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatal(err)
	}

	srv := api.NewServer(api.Dependencies{
		Config:         cfgMgr,
		DB:             database,
		Logs:           logMgr,
		Cache:          lru,
		Bus:            bus,
		Auth:           authSvc,
		FilterEngine:   filterEng,
		SiteAuthMgr:    authMgr,
		SiteAuth:       authMgr,
		SiteSentinel:   sentinel,
		SiteChain:      siteChain,
		SearchChain:    searchChain,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	})
	ts := httptest.NewServer(srv.Handler())

	loginUser := func(username, password string) string {
		form := url.Values{}
		form.Set("username", username)
		form.Set("password", password)
		resp, lerr := http.PostForm(ts.URL+"/api/v1/login/access-token", form)
		if lerr != nil {
			t.Fatalf("登录 %s 失败: %v", username, lerr)
		}
		defer resp.Body.Close()
		var out struct {
			AccessToken string `json:"access_token"`
		}
		if derr := json.NewDecoder(resp.Body).Decode(&out); derr != nil || out.AccessToken == "" {
			t.Fatalf("解析 %s 登录令牌失败: status=%d err=%v", username, resp.StatusCode, derr)
		}
		return out.AccessToken
	}

	return &siteAuthGuidanceTestEnv{
		srv:         srv,
		ts:          ts,
		db:          database,
		authMgr:     authMgr,
		sampleSite:  sampleSiteKey,
		validParams: validParams,
		badParams:   badParams,
		adminTok:    loginUser("admin", "Admin@2026!"),
		userTok:     loginUser("member", "User@2026!"),
		apiToken:    boot.APIToken,
		cleanup: func() {
			ts.Close()
			subChain.Close()
			bus.Close()
			_ = logMgr.Close(context.Background())
			_ = database.Close()
		},
	}
}

func (e *siteAuthGuidanceTestEnv) doJSON(t *testing.T, method, path, bearer string, payload any) (int, map[string]any, string) {
	t.Helper()
	var bodyReader io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, bodyReader)
	if err != nil {
		t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s 请求失败: %v", method, path, err)
	}
	defer resp.Body.Close()
	rawBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]any
	_ = json.Unmarshal(rawBytes, &parsed)
	return resp.StatusCode, parsed, string(rawBytes)
}

func TestSiteAuthGuidance_GlobalStateRestrictedEndpointsAndWizardFlow(t *testing.T) {
	env := newSiteAuthGuidanceTestEnv(t)
	defer env.cleanup()
	ctx := context.Background()

	// 1. 准备 1 个私有站点与 1 条活跃订阅，模拟用户尚未完成站点认证时的真实场景
	privSite, err := env.db.UpsertSite(ctx, &db.SiteRow{
		Name:     "TestSite",
		Domain:   "testsite.example.com",
		URL:      "https://testsite.example.com",
		RSS:      "https://testsite.example.com/rss.xml",
		Cookie:   "uid=10086; pass=demo-cookie",
		IsActive: true,
		Public:   0,
	})
	if err != nil {
		t.Fatalf("创建测试私有站点失败: %v", err)
	}
	subRepo := chain.NewDBSubscribeRepository(env.db)
	subID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:     "Example Drama",
		Year:     "2026",
		Type:     domain.MediaTypeTV,
		TMDBID:   900001,
		Season:   1,
		State:    chain.SubscribeStateRunning,
		Username: "admin",
		Sites:    []int64{privSite.ID},
	})
	if err != nil {
		t.Fatalf("创建测试订阅失败: %v", err)
	}

	// 2. 全局状态接口：普通用户与管理员均可准确读取 site_authenticated=false
	for label, tok := range map[string]string{"admin": env.adminTok, "member": env.userTok} {
		code, body, raw := env.doJSON(t, http.MethodGet, "/api/v1/system/global/user", tok, nil)
		if code != http.StatusOK {
			t.Fatalf("%s GET /system/global/user 期望 200，实际=%d body=%s", label, code, raw)
		}
		data, _ := body["data"].(map[string]any)
		if data["site_authenticated"] != false || data["site_auth_managed"] != true || data["site_auth_level"] != float64(1) {
			t.Fatalf("%s 未认证全局状态不正确: %+v", label, data)
		}
	}

	// 3. 首次配置向导摘要准确包含 site_auth 未认证状态及可用站点定义
	code, wizBody, wizRaw := env.doJSON(t, http.MethodGet, "/api/v1/system/setup-wizard", env.adminTok, nil)
	if code != http.StatusOK {
		t.Fatalf("GET /system/setup-wizard 失败: %d %s", code, wizRaw)
	}
	wizData, _ := wizBody["data"].(map[string]any)
	wizSummary, _ := wizData["summary"].(map[string]any)
	siteAuthSum, _ := wizSummary["site_auth"].(map[string]any)
	if siteAuthSum == nil || siteAuthSum["authenticated"] != false {
		t.Fatalf("向导摘要应返回未认证 site_auth: %+v", wizSummary)
	}
	availSites, _ := siteAuthSum["available_sites"].([]any)
	if len(availSites) == 0 {
		t.Fatalf("向导摘要应包含可认证站点列表，实际=%+v", availSites)
	}

	// 4. 权限安全边界：未登录 / API_TOKEN / 普通非管理员用户均不得调用 POST /api/v1/site/auth
	unauthCode, _, _ := env.doJSON(t, http.MethodPost, "/api/v1/site/auth", "", map[string]any{
		"site":   env.sampleSite,
		"params": env.validParams,
	})
	if unauthCode != http.StatusUnauthorized {
		t.Fatalf("匿名请求 POST /site/auth 应返回 401，实际=%d", unauthCode)
	}
	memberCode, _, _ := env.doJSON(t, http.MethodPost, "/api/v1/site/auth", env.userTok, map[string]any{
		"site":   env.sampleSite,
		"params": env.validParams,
	})
	if memberCode != http.StatusForbidden {
		t.Fatalf("普通用户 POST /site/auth 应返回 403，实际=%d", memberCode)
	}
	apiTokBody, _ := json.Marshal(map[string]any{"site": env.sampleSite, "params": env.validParams})
	apiTokReq, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/site/auth", bytes.NewReader(apiTokBody))
	apiTokReq.Header.Set("X-API-KEY", env.apiToken)
	apiTokReq.Header.Set("Content-Type", "application/json")
	apiTokResp, err := http.DefaultClient.Do(apiTokReq)
	if err != nil {
		t.Fatal(err)
	}
	apiTokResp.Body.Close()
	if apiTokResp.StatusCode != http.StatusForbidden {
		t.Fatalf("API_TOKEN 调用 POST /site/auth 应返回 403，实际=%d", apiTokResp.StatusCode)
	}

	// 5. 未认证时所有受限后端接口必须返回清晰明确提示（非 500、非静默空）
	assertSiteAuthRequired := func(name string, status int, expectedStatus int, body map[string]any, raw string) {
		t.Helper()
		if status != expectedStatus {
			t.Fatalf("%s 状态码期望 %d，实际=%d body=%s", name, expectedStatus, status, raw)
		}
		msg, _ := body["message"].(string)
		if msg == "" {
			msg, _ = body["detail"].(string)
		}
		if !strings.Contains(msg, "站点认证") {
			t.Fatalf("%s 未返回明确站点认证提示，实际 body=%s", name, raw)
		}
		codeVal, _ := body["code"].(string)
		if codeVal == "" {
			if data, ok := body["data"].(map[string]any); ok {
				codeVal, _ = data["code"].(string)
			}
		}
		if codeVal != "site_auth_required" {
			t.Fatalf("%s 缺少可识别错误码 site_auth_required，实际 body=%s", name, raw)
		}
	}

	// 5a. 私有站点测活（且不能误记录为失败统计）
	st, b, raw := env.doJSON(t, http.MethodGet, fmt.Sprintf("/api/v1/site/test/%d", privSite.ID), env.adminTok, nil)
	assertSiteAuthRequired("GET /site/test/{id}", st, http.StatusOK, b, raw)
	if b["success"] != false {
		t.Fatalf("未认证测活应返回 success=false: %s", raw)
	}
	if stats, _ := env.db.ListSiteStatistics(ctx); len(stats) != 0 {
		t.Fatalf("未认证拦截测活不应写入失败统计，实际=%+v", stats)
	}

	// 5b. 私有站点资源浏览
	st, b, raw = env.doJSON(t, http.MethodGet, fmt.Sprintf("/api/v1/site/resource/%d", privSite.ID), env.adminTok, nil)
	assertSiteAuthRequired("GET /site/resource/{id}", st, http.StatusForbidden, b, raw)

	// 5c. 站点用户数据刷新（全站 + 单站）
	st, b, raw = env.doJSON(t, http.MethodPost, "/api/v1/site/userdata/refresh", env.adminTok, map[string]any{})
	assertSiteAuthRequired("POST /site/userdata/refresh (all)", st, http.StatusOK, b, raw)
	st, b, raw = env.doJSON(t, http.MethodPost, "/api/v1/site/userdata/refresh", env.adminTok, map[string]any{"domain": "testsite.example.com"})
	assertSiteAuthRequired("POST /site/userdata/refresh (single)", st, http.StatusOK, b, raw)

	// 5d. 站点站内信巡检
	st, b, raw = env.doJSON(t, http.MethodPost, "/api/v1/site/messages/check", env.adminTok, map[string]any{})
	assertSiteAuthRequired("POST /site/messages/check", st, http.StatusOK, b, raw)

	// 5e. 同步资源搜索
	st, b, raw = env.doJSON(t, http.MethodGet, "/api/v1/search/title?keyword=Example", env.adminTok, nil)
	assertSiteAuthRequired("GET /search/title", st, http.StatusOK, b, raw)
	if b["success"] != false {
		t.Fatalf("未认证同步搜索应返回 success=false: %s", raw)
	}

	// 5f. SSE 流式搜索
	sseReq, _ := http.NewRequest(http.MethodGet, env.ts.URL+"/api/v1/search/title/stream?keyword=Example", nil)
	sseReq.Header.Set("Authorization", "Bearer "+env.adminTok)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	sseBodyBytes, _ := io.ReadAll(sseResp.Body)
	sseResp.Body.Close()
	sseBody := string(sseBodyBytes)
	if sseResp.StatusCode != http.StatusOK || !strings.Contains(sseBody, "event: error") || !strings.Contains(sseBody, "site_auth_required") || !strings.Contains(sseBody, "站点认证") {
		t.Fatalf("SSE 搜索未认证应输出明确 error 事件，实际 status=%d body=%s", sseResp.StatusCode, sseBody)
	}

	// 5g. 订阅刷新、单条强制搜索、批量搜索
	st, b, raw = env.doJSON(t, http.MethodGet, "/api/v1/subscribe/refresh", env.adminTok, nil)
	assertSiteAuthRequired("GET /subscribe/refresh", st, http.StatusOK, b, raw)
	st, b, raw = env.doJSON(t, http.MethodPost, fmt.Sprintf("/api/v1/subscribe/%d/force-search", subID), env.adminTok, nil)
	assertSiteAuthRequired("POST /subscribe/{id}/force-search", st, http.StatusOK, b, raw)
	st, b, raw = env.doJSON(t, http.MethodPost, "/api/v1/subscribe/batch-search", env.adminTok, map[string]any{"ids": []int64{subID}})
	assertSiteAuthRequired("POST /subscribe/batch-search", st, http.StatusOK, b, raw)

	// 6. 公开站点不被站点认证门禁误杀：启用 1 个公开站点后同步搜索不再返回 site_auth_required
	pubSite, err := env.db.UpsertSite(ctx, &db.SiteRow{
		Name:     "PublicSite",
		Domain:   "public.example.com",
		URL:      "https://public.example.com",
		IsActive: true,
		Public:   1,
	})
	if err != nil {
		t.Fatalf("创建测试公开站点失败: %v", err)
	}
	stPub, bPub, rawPub := env.doJSON(t, http.MethodGet, fmt.Sprintf("/api/v1/search/title?keyword=Example&sites=%d", pubSite.ID), env.adminTok, nil)
	if stPub != http.StatusOK || bPub["success"] != true {
		t.Fatalf("显式搜索公开站点不应被站点认证门禁误杀: status=%d body=%s", stPub, rawPub)
	}

	// 7. 管理员在首次配置向导阶段提交站点认证：错误凭据被明确拒绝，正确凭据即时解锁全站
	badAuthCode, badAuthBody, badAuthRaw := env.doJSON(t, http.MethodPost, "/api/v1/site/auth", env.adminTok, map[string]any{
		"site":   env.sampleSite,
		"params": env.badParams,
	})
	if badAuthCode != http.StatusOK || badAuthBody["success"] != false || !strings.Contains(fmt.Sprint(badAuthBody["message"]), "校验失败") {
		t.Fatalf("错误凭据应返回明确失败原因，实际 status=%d body=%s", badAuthCode, badAuthRaw)
	}

	okAuthCode, okAuthBody, okAuthRaw := env.doJSON(t, http.MethodPost, "/api/v1/site/auth", env.adminTok, map[string]any{
		"site":   env.sampleSite,
		"params": env.validParams,
	})
	if okAuthCode != http.StatusOK || okAuthBody["success"] != true {
		t.Fatalf("管理员向导内提交有效站点认证应成功，实际 status=%d body=%s", okAuthCode, okAuthRaw)
	}

	// 8. 认证完成后，/system/global/user 与 /system/setup-wizard 即刻反映已认证状态
	_, globalAfter, globalAfterRaw := env.doJSON(t, http.MethodGet, "/api/v1/system/global/user", env.userTok, nil)
	globalAfterData, _ := globalAfter["data"].(map[string]any)
	if globalAfterData["site_authenticated"] != true || globalAfterData["site_auth_level"] != float64(2) || globalAfterData["site_auth_primary_site"] != env.sampleSite {
		t.Fatalf("认证后 /system/global/user 应立即返回已认证状态，实际=%s", globalAfterRaw)
	}

	_, wizAfter, wizAfterRaw := env.doJSON(t, http.MethodGet, "/api/v1/system/setup-wizard", env.adminTok, nil)
	wizAfterData, _ := wizAfter["data"].(map[string]any)
	wizAfterSum, _ := wizAfterData["summary"].(map[string]any)
	siteAuthAfter, _ := wizAfterSum["site_auth"].(map[string]any)
	if siteAuthAfter == nil || siteAuthAfter["authenticated"] != true || siteAuthAfter["primary_site"] != env.sampleSite {
		t.Fatalf("认证后 /system/setup-wizard 摘要应返回已认证，实际=%s", wizAfterRaw)
	}

	// 9. 认证完成后，先前被拦的同步搜索不再返回 site_auth_required
	stAfter, bAfter, rawAfter := env.doJSON(t, http.MethodGet, fmt.Sprintf("/api/v1/search/title?keyword=Example&sites=%d", privSite.ID), env.adminTok, nil)
	if stAfter != http.StatusOK || bAfter["success"] != true {
		t.Fatalf("认证完成后搜索私有站点不应再被 site_auth_required 阻断，实际 status=%d body=%s", stAfter, rawAfter)
	}
	_ = time.Now()
}
