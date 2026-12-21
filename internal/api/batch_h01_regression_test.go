package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

func newBatchH01TestEnv(t *testing.T) (*Server, *db.DB, *config.Manager, string, string) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		SQLitePath: filepath.Join(tmpDir, "batch_h01.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("db.Open failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	boot := &config.BootstrapConfig{
		ConfigDir:                tmpDir,
		ProjectName:              "MoviePilot",
		SecretKey:                "batch-h01-test-secret-key-0123456789abcdef",
		Superuser:                "admin",
		SuperuserPassword:        "AdminPass!2026",
		AccessTokenExpireMinutes: 60,
	}
	cfgMgr := config.NewManager(boot, database)

	adminHash, err := auth.HashPassword("AdminPass!2026")
	if err != nil {
		t.Fatalf("HashPassword admin failed: %v", err)
	}
	userHash, err := auth.HashPassword("UserPass!2026")
	if err != nil {
		t.Fatalf("HashPassword user failed: %v", err)
	}
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "admin",
		HashedPassword: adminHash,
		IsActive:       true,
		IsSuperuser:    true,
	}); err != nil {
		t.Fatalf("CreateUser admin failed: %v", err)
	}
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "alice",
		HashedPassword: userHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatalf("CreateUser alice failed: %v", err)
	}

	authSvc := auth.NewService(boot, database, nil, nil, nil)
	srv := NewServer(Dependencies{
		Config: cfgMgr,
		DB:     database,
		Auth:   authSvc,
	})

	adminUser, _ := database.GetUserByName(ctx, "admin")
	aliceUser, _ := database.GetUserByName(ctx, "alice")
	adminVer := auth.ComputePasswordFingerprint(boot.SecretKey, adminUser.HashedPassword)
	aliceVer := auth.ComputePasswordFingerprint(boot.SecretKey, aliceUser.HashedPassword)
	adminJWT, err := authSvc.CreateToken(adminUser.ID, adminUser.Name, true, 2, auth.PurposeAuthentication, adminVer, time.Hour)
	if err != nil {
		t.Fatalf("CreateToken admin failed: %v", err)
	}
	aliceJWT, err := authSvc.CreateToken(aliceUser.ID, aliceUser.Name, false, 2, auth.PurposeAuthentication, aliceVer, time.Hour)
	if err != nil {
		t.Fatalf("CreateToken alice failed: %v", err)
	}
	return srv, database, cfgMgr, adminJWT, aliceJWT
}

// TestLoop7_01_SearchRoutesMaskPTCredentialsForNonAdmin 验证 LOOP7-01：
// 1. 全部 5 条 /api/v1/search/* 路由对普通用户深拷贝脱敏 enclosure / page_url 中的 passkey/authkey；
// 2. 管理员仍可收到完整原始 URL，且共享缓存切片绝不被普通用户脱敏过程污染。
func TestLoop7_01_SearchRoutesMaskPTCredentialsForNonAdmin(t *testing.T) {
	const (
		secretPasskey = "testpasskey1234567890abcdef1234"
		secretAuthkey = "testauthkey9876543210fedcba4321"
	)

	rssSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0"><channel><title>Synthetic RSS</title>
<item>
  <title>Synthetic.Movie.2026.1080p.WEB-DL</title>
  <link>https://tracker.example.test/details.php?id=42&amp;authkey=%s</link>
  <enclosure url="https://tracker.example.test/download.php?id=42&amp;passkey=%s" length="1073741824" type="application/x-bittorrent" />
</item>
</channel></rss>`, secretAuthkey, secretPasskey)
	}))
	defer rssSrv.Close()

	srv, database, cfgMgr, adminJWT, aliceJWT := newBatchH01TestEnv(t)
	ctx := context.Background()

	// 在隔离 ConfigDir 注册完全合成的公开 RSS 测试站（零真实域名），完整走通 SearchChain -> SearchEngine -> ParseRSSStream
	sitesDir := filepath.Join(cfgMgr.Bootstrap.ConfigDir, "sites")
	if err := os.MkdirAll(sitesDir, 0o755); err != nil {
		t.Fatalf("MkdirAll sites failed: %v", err)
	}
	overlayJSON := fmt.Sprintf(`{
		"overrides": {
			"tracker.example.test": {
				"id": "synth_rss",
				"name": "合成公开测试站",
				"domain": "tracker.example.test",
				"url": %q,
				"rss_search_url": %q,
				"public": true
			}
		}
	}`, rssSrv.URL, rssSrv.URL+"/rss.xml?q={keyword}")
	if err := os.WriteFile(filepath.Join(sitesDir, "neo.sites.json"), []byte(overlayJSON), 0o600); err != nil {
		t.Fatalf("WriteFile neo.sites.json failed: %v", err)
	}
	reg, err := indexer.NewBundleRegistry(cfgMgr.Bootstrap.ConfigDir)
	if err != nil {
		t.Fatalf("NewBundleRegistry failed: %v", err)
	}
	if _, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "合成公开测试站",
		Domain:   "tracker.example.test",
		URL:      rssSrv.URL,
		RSS:      rssSrv.URL + "/rss.xml",
		Public:   1,
		IsActive: true,
	}); err != nil {
		t.Fatalf("UpsertSite failed: %v", err)
	}

	siteRepo := chain.NewDBSiteRepository(database).WithBundleRegistry(reg)
	siteChain := chain.NewSiteChain(reg, nil, nil, nil, siteRepo)
	spiders := indexer.NewSpiderRegistry(rssSrv.Client(), nil)
	searchEng := indexer.NewSearchEngine(spiders, nil)
	searchChain := chain.NewSearchChain(siteChain, searchEng, nil, nil)
	srv = NewServer(Dependencies{
		Config:       cfgMgr,
		DB:           database,
		Auth:         srv.deps.Auth,
		SiteChain:    siteChain,
		SearchEngine: searchEng,
		SearchChain:  searchChain,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	call := func(path, jwt string) (int, string) {
		req, err := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		if err != nil {
			t.Fatalf("NewRequest(%s) failed: %v", path, err)
		}
		req.Header.Set("Authorization", "Bearer "+jwt)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do(%s) failed: %v", path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}

	// 普通用户调用 5 条搜索路由，绝不可泄漏明文 passkey 或 authkey
	nonAdminPaths := []string{
		"/api/v1/search/title?keyword=Synthetic",
		"/api/v1/search/title/stream?keyword=Synthetic",
		"/api/v1/search/last",
		"/api/v1/search/media/Synthetic",
		"/api/v1/search/media/Synthetic/stream",
	}
	for _, p := range nonAdminPaths {
		code, body := call(p, aliceJWT)
		if code != http.StatusOK {
			t.Fatalf("普通用户请求 %s 状态码异常: %d body=%s", p, code, body)
		}
		if strings.Contains(body, secretPasskey) || strings.Contains(body, secretAuthkey) {
			t.Fatalf("LOOP7-01: 普通用户请求 %s 泄漏明文 PT 凭据: %s", p, body)
		}
		if !strings.Contains(body, "Synthetic.Movie.2026.1080p.WEB-DL") {
			t.Fatalf("普通用户请求 %s 未返回预期搜索结果: %s", p, body)
		}
		if !strings.Contains(body, "******") {
			t.Fatalf("普通用户请求 %s 响应未体现脱敏掩码: %s", p, body)
		}
	}

	// 管理员随后调用同一搜索（命中 SearchEngine 缓存），必须仍获得完整未脱敏凭据
	adminCode, adminBody := call("/api/v1/search/title?keyword=Synthetic", adminJWT)
	if adminCode != http.StatusOK {
		t.Fatalf("管理员搜索失败: %d %s", adminCode, adminBody)
	}
	if !strings.Contains(adminBody, secretPasskey) || !strings.Contains(adminBody, secretAuthkey) {
		t.Fatalf("管理员搜索结果不应被普通用户脱敏污染: %s", adminBody)
	}

	// 验证 magnet tracker URL 中的 passkey 也会被 maskSensitiveURLCredentials 脱敏
	maskedMag := maskSensitiveURLCredentials("magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&tr=https%3A%2F%2Ftracker.example.test%2Fannounce%3Fpasskey%3D" + secretPasskey)
	if strings.Contains(maskedMag, secretPasskey) {
		t.Fatalf("magnet tracker 中的 passkey 未被脱敏: %s", maskedMag)
	}
}

// TestLoop7_03_LocalCookieCloudAuthHeaderAndRateLimit 验证 LOOP7-03：
// 1. GET/POST /cookiecloud/get/{uuid} 与 /api/v1/cookiecloud/get/{uuid} 强制校验 COOKIECLOUD_AUTH_HEADER；
// 2. POST 带错误 password 触发 RateLimiter 429 + Retry-After 阻断解密爆破预言机。
func TestLoop7_03_LocalCookieCloudAuthHeaderAndRateLimit(t *testing.T) {
	srv, database, _, _, _ := newBatchH01TestEnv(t)
	ctx := context.Background()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	const (
		authSecret = "test-cc-auth-header-secret"
		uuid       = "loop7_03_test_uuid"
		pass       = "TestCCPass!2026"
	)
	_ = database.SetConfig(ctx, config.EnvConfigKeyPrefix+"COOKIECLOUD_ENABLE_LOCAL", true)
	_ = database.SetConfig(ctx, config.EnvConfigKeyPrefix+"COOKIECLOUD_AUTH_HEADER", authSecret)

	plain := `{"cookie_data":{"site.example.test":[{"domain":".site.example.test","name":"sid","value":"synthetic_val"}]}}`
	encrypted, err := indexer.EncryptCryptoJSAESCBC([]byte(plain), indexer.DeriveCookieCloudKey(uuid, pass), []byte("12345678"))
	if err != nil {
		t.Fatalf("EncryptCryptoJSAESCBC failed: %v", err)
	}

	// 上传密文（带正确认证头）
	upBody, _ := json.Marshal(map[string]string{"uuid": uuid, "encrypted": encrypted})
	upReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/cookiecloud/update", bytes.NewReader(upBody))
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("X-CookieCloud-Auth", authSecret)
	upResp, err := http.DefaultClient.Do(upReq)
	if err != nil || upResp.StatusCode != http.StatusOK {
		t.Fatalf("带正确认证头上传失败: err=%v resp=%v", err, upResp)
	}
	upResp.Body.Close()

	// 1. 未携带或错误 X-CookieCloud-Auth 访问 GET/POST 两个前缀均返回 403
	for _, prefix := range []string{"/cookiecloud", "/api/v1/cookiecloud"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			var body io.Reader
			if method == http.MethodPost {
				body = strings.NewReader(`{"password":"wrong"}`)
			}
			req, _ := http.NewRequest(method, ts.URL+prefix+"/get/"+uuid, body)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("%s %s failed: %v", method, prefix, err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("LOOP7-03: 无认证头 %s %s/get/%s 应返回 403，实际=%d", method, prefix, uuid, resp.StatusCode)
			}
		}
	}

	// 2. 携带正确认证头，GET 返回 200 密文
	getReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/cookiecloud/get/"+uuid, nil)
	getReq.Header.Set("X-CookieCloud-Auth", authSecret)
	getResp, err := http.DefaultClient.Do(getReq)
	if err != nil {
		t.Fatalf("GET /cookiecloud/get failed: %v", err)
	}
	getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("带认证头 GET 应返回 200，实际=%d", getResp.StatusCode)
	}

	// 3. 连续错误密码 POST 解密应触发 429 + Retry-After
	got429 := false
	for i := 0; i < 12; i++ {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/cookiecloud/get/"+uuid, strings.NewReader(fmt.Sprintf(`{"password":"wrong-%d"}`, i)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-CookieCloud-Auth", authSecret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST decrypt attempt %d failed: %v", i, err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			if resp.Header.Get("Retry-After") == "" {
				t.Fatalf("429 响应缺少 Retry-After 头")
			}
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("LOOP7-03: 连续错误密码 POST /get/{uuid} 未触发 429 限流")
	}

	// 4. 限流重置后正确密码可正常解密返回 cookie_data
	srv.deps.Auth.RateLimiter.Reset()
	okReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/cookiecloud/get/"+uuid, strings.NewReader(fmt.Sprintf(`{"password":%q}`, pass)))
	okReq.Header.Set("Content-Type", "application/json")
	okReq.Header.Set("X-CookieCloud-Auth", authSecret)
	okResp, err := http.DefaultClient.Do(okReq)
	if err != nil {
		t.Fatalf("POST valid decrypt failed: %v", err)
	}
	okBody, _ := io.ReadAll(okResp.Body)
	okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK || !strings.Contains(string(okBody), "cookie_data") {
		t.Fatalf("合法密码解密失败: code=%d body=%s", okResp.StatusCode, string(okBody))
	}
}

// TestLoop7_04_PasskeyStartRateLimitDisabledAccountAndIPv6Origin 验证 LOOP7-04。
func TestLoop7_04_PasskeyStartRateLimitDisabledAccountAndIPv6Origin(t *testing.T) {
	srv, database, _, _, _ := newBatchH01TestEnv(t)
	ctx := context.Background()

	// 创建已禁用账号并绑定 Passkey
	disabledHash, _ := auth.HashPassword("DisabledPass!2026")
	disabledUser, err := database.CreateUser(ctx, &db.User{
		Name:           "disabled_bob",
		HashedPassword: disabledHash,
		IsActive:       false,
		IsSuperuser:    false,
	})
	if err != nil {
		t.Fatalf("CreateUser disabled_bob failed: %v", err)
	}
	if _, err := database.CreatePassKey(ctx, &db.PassKey{
		UserID:       disabledUser.ID,
		CredentialID: "disabled_cred_id_01",
		PublicKey:    "synthetic_pub_key",
		Name:         "Disabled Key",
	}); err != nil {
		t.Fatalf("CreatePassKey disabled failed: %v", err)
	}

	// 为活跃账号 alice 绑定 Passkey
	alice, _ := database.GetUserByName(ctx, "alice")
	if _, err := database.CreatePassKey(ctx, &db.PassKey{
		UserID:       alice.ID,
		CredentialID: "alice_cred_id_01",
		PublicKey:    "synthetic_pub_key",
		Name:         "Alice Key",
	}); err != nil {
		t.Fatalf("CreatePassKey alice failed: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. 禁用账号不得返回 allowCredentials 或 transaction_token
	disResp, err := http.Post(ts.URL+"/api/v1/mfa/passkey/authenticate/start", "application/json", strings.NewReader(`{"username":"disabled_bob"}`))
	if err != nil {
		t.Fatalf("POST passkey start disabled failed: %v", err)
	}
	disBody, _ := io.ReadAll(disResp.Body)
	disResp.Body.Close()
	if strings.Contains(string(disBody), "disabled_cred_id_01") || strings.Contains(string(disBody), "transaction_token") {
		t.Fatalf("LOOP7-04: 禁用账号泄漏了 Passkey 凭证或签发了挑战: %s", string(disBody))
	}
	var disRes APIResponse
	if err := json.Unmarshal(disBody, &disRes); err != nil || disRes.Success {
		t.Fatalf("禁用账号应返回 success=false，实际=%s", string(disBody))
	}

	// 2. 活跃账号高频调用 authenticate/start 应触发 429 + Retry-After
	got429 := false
	for i := 0; i < 15; i++ {
		resp, err := http.Post(ts.URL+"/api/v1/mfa/passkey/authenticate/start", "application/json", strings.NewReader(`{"username":"alice"}`))
		if err != nil {
			t.Fatalf("POST passkey start alice #%d failed: %v", i, err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			if resp.Header.Get("Retry-After") == "" {
				t.Fatal("429 响应缺少 Retry-After 头")
			}
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("LOOP7-04: 匿名 passkey/authenticate/start 未触发 429 限流")
	}

	// 3. resolveRPIDAndOrigin 裸 IPv6 与伪造 Origin 校验
	r1 := httptest.NewRequest(http.MethodPost, "http://[2001:db8::1]/api/v1/mfa/passkey/authenticate/start", nil)
	r1.Host = "[2001:db8::1]"
	rp1, orig1 := srv.resolveRPIDAndOrigin(r1)
	if rp1 != "2001:db8::1" || orig1 != "http://[2001:db8::1]" {
		t.Fatalf("裸方括号 IPv6 解析异常: rpID=%q origin=%q", rp1, orig1)
	}

	r2 := httptest.NewRequest(http.MethodPost, "http://[2001:db8::2]:8443/api/v1/mfa/passkey/authenticate/start", nil)
	r2.Host = "[2001:db8::2]:8443"
	rp2, orig2 := srv.resolveRPIDAndOrigin(r2)
	if rp2 != "2001:db8::2" || orig2 != "http://[2001:db8::2]:8443" {
		t.Fatalf("带端口 IPv6 解析异常: rpID=%q origin=%q", rp2, orig2)
	}

	r3 := httptest.NewRequest(http.MethodPost, "http://[::1]/api/v1/mfa/passkey/authenticate/start", nil)
	r3.Host = "[::1]"
	rp3, orig3 := srv.resolveRPIDAndOrigin(r3)
	if rp3 != "::1" || orig3 != "http://[::1]" {
		t.Fatalf("回环 IPv6 解析异常: rpID=%q origin=%q", rp3, orig3)
	}

	// 伪造跨站 Origin 必须被拒绝并回退至服务端自身源
	rSpoof := httptest.NewRequest(http.MethodPost, "http://app.example.test/api/v1/mfa/passkey/authenticate/start", nil)
	rSpoof.Host = "app.example.test"
	rSpoof.Header.Set("Origin", "https://attacker.example.test")
	rpSpoof, origSpoof := srv.resolveRPIDAndOrigin(rSpoof)
	if rpSpoof != "app.example.test" || origSpoof != "http://app.example.test" {
		t.Fatalf("LOOP7-04: 伪造 Origin 不应被信任，实际 rpID=%q origin=%q", rpSpoof, origSpoof)
	}

	// 同源 HTTPS 反代带默认端口 443 时，合法 Origin 应被采纳
	rSame := httptest.NewRequest(http.MethodPost, "http://app.example.test:443/api/v1/mfa/passkey/authenticate/start", nil)
	rSame.Host = "app.example.test:443"
	rSame.Header.Set("X-Forwarded-Proto", "https")
	rSame.Header.Set("Origin", "https://app.example.test")
	rpSame, origSame := srv.resolveRPIDAndOrigin(rSame)
	if rpSame != "app.example.test" || origSame != "https://app.example.test" {
		t.Fatalf("同源 HTTPS Origin 解析异常: rpID=%q origin=%q", rpSame, origSame)
	}
}

// TestLoop7_05_PasswordCheckEndpointsRateLimited 验证 LOOP7-05：
// PUT /api/v1/user/current 与 POST /api/v1/mfa/passkey/delete 接入 RateLimiter。
func TestLoop7_05_PasswordCheckEndpointsRateLimited(t *testing.T) {
	srv, _, _, _, aliceJWT := newBatchH01TestEnv(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. PUT /api/v1/user/current 连续错当前密码触发 429
	gotUser429 := false
	for i := 0; i < 12; i++ {
		body := fmt.Sprintf(`{"current_password":"wrong-%d","password":"NewStrongPass!2026"}`, i)
		req, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/user/current", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+aliceJWT)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("PUT /user/current #%d failed: %v", i, err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			if resp.Header.Get("Retry-After") == "" {
				t.Fatal("PUT /user/current 429 缺少 Retry-After")
			}
			gotUser429 = true
			break
		}
	}
	if !gotUser429 {
		t.Fatal("LOOP7-05: PUT /api/v1/user/current 未触发 429 限流")
	}

	// 普通资料修改（不传 password）不受密码限流阻塞
	nickReq, _ := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/user/current", strings.NewReader(`{"nickname":"Alice"}`))
	nickReq.Header.Set("Content-Type", "application/json")
	nickReq.Header.Set("Authorization", "Bearer "+aliceJWT)
	nickResp, err := http.DefaultClient.Do(nickReq)
	if err != nil {
		t.Fatalf("PUT /user/current nickname failed: %v", err)
	}
	nickResp.Body.Close()
	if nickResp.StatusCode != http.StatusOK {
		t.Fatalf("不改密码的资料更新不应被密码限流拦截，实际=%d", nickResp.StatusCode)
	}

	// 2. POST /api/v1/mfa/passkey/delete 连续错密码触发 429
	gotDelete429 := false
	for i := 0; i < 12; i++ {
		body := fmt.Sprintf(`{"id":999,"password":"wrong-%d"}`, i)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/mfa/passkey/delete", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+aliceJWT)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /mfa/passkey/delete #%d failed: %v", i, err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			if resp.Header.Get("Retry-After") == "" {
				t.Fatal("POST /mfa/passkey/delete 429 缺少 Retry-After")
			}
			gotDelete429 = true
			break
		}
	}
	if !gotDelete429 {
		t.Fatal("LOOP7-05: POST /api/v1/mfa/passkey/delete 未触发 429 限流")
	}
}

type loop105TestAction struct {
	typ string
	fn  func(context.Context, workflow.ActionRequest) workflow.ActionResult
}

func (a loop105TestAction) Type() string                      { return a.typ }
func (a loop105TestAction) Name() string                      { return a.typ }
func (a loop105TestAction) Description() string               { return "loop1-05 test action" }
func (a loop105TestAction) Contract() workflow.ActionContract { return workflow.ActionContract{} }
func (a loop105TestAction) DefaultData() map[string]any       { return map[string]any{} }
func (a loop105TestAction) Execute(ctx context.Context, req workflow.ActionRequest) workflow.ActionResult {
	return a.fn(ctx, req)
}

// TestLoop1_05_WorkflowDeleteRunLockAndRestoreTriggerOnError 验证 LOOP1-05：
// 1. 删库持锁并阻断与 handleRunWorkflow（异步/同步）及 ExecuteAndPersistWorkflow 的 TOCTOU 竞态；
// 2. DeleteWorkflowChecked 返回数据库错误时必然调用 restoreTrigger() 恢复调度器定时触发器。
func TestLoop1_05_WorkflowDeleteRunLockAndRestoreTriggerOnError(t *testing.T) {
	t.Run("并发删库与运行互斥且删后绝不启动孤儿执行", func(t *testing.T) {
		var executedAfterDelete atomic.Int32
		var deletedFlag atomic.Bool

		act := loop105TestAction{
			typ: "Loop105ProbeAction",
			fn: func(ctx context.Context, req workflow.ActionRequest) workflow.ActionResult {
				if deletedFlag.Load() {
					executedAfterDelete.Add(1)
				}
				select {
				case <-ctx.Done():
					return workflow.ActionResult{Success: false, Done: true, Message: "cancelled", Context: req.Context}
				case <-time.After(10 * time.Millisecond):
					return workflow.ActionResult{Success: true, Done: true, Message: "ok", Context: req.Context}
				}
			},
		}

		srv, database, cfgMgr, adminJWT, _ := newBatchH01TestEnv(t)
		reg := workflow.NewRegistry()
		reg.Register(act)
		wfEngine := workflow.NewEngine(reg, nil)
		sched := scheduler.New(scheduler.Options{})
		srv = NewServer(Dependencies{
			Config:         cfgMgr,
			DB:             database,
			Auth:           srv.deps.Auth,
			WorkflowEngine: wfEngine,
			Scheduler:      sched,
		})
		handler := srv.Handler()

		for round := 0; round < 20; round++ {
			deletedFlag.Store(false)
			created, err := database.CreateWorkflow(context.Background(), &db.WorkflowRow{
				Name:        fmt.Sprintf("loop105-race-%d", round),
				TriggerType: "manual",
				State:       "W",
				Actions:     []any{map[string]any{"id": "n1", "type": "Loop105ProbeAction", "name": "探针节点"}},
				Flows:       []any{},
			})
			if err != nil || created == nil {
				t.Fatalf("CreateWorkflow failed: %v", err)
			}
			wfIDStr := strconv.FormatInt(created.ID, 10)

			var wg sync.WaitGroup
			startGate := make(chan struct{})
			var delCode int

			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				req := httptest.NewRequest(http.MethodDelete, "/api/v1/workflow/"+wfIDStr, nil)
				req.Header.Set("Authorization", "Bearer "+adminJWT)
				rr := httptest.NewRecorder()
				handler.ServeHTTP(rr, req)
				delCode = rr.Code
				if delCode == http.StatusOK {
					deletedFlag.Store(true)
				}
			}()

			for _, asyncFlag := range []string{"true", "false"} {
				wg.Add(1)
				go func(af string) {
					defer wg.Done()
					<-startGate
					req := httptest.NewRequest(http.MethodPost, "/api/v1/workflow/"+wfIDStr+"/run?async="+af, nil)
					req.Header.Set("Authorization", "Bearer "+adminJWT)
					rr := httptest.NewRecorder()
					handler.ServeHTTP(rr, req)
				}(asyncFlag)
			}

			close(startGate)
			wg.Wait()

			// 等待任意在删库前已合法启动的后台执行彻底退出
			deadline := time.Now().Add(time.Second)
			for wfEngine.Locker.IsRunning(created.ID) && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if delCode != http.StatusOK {
				t.Fatalf("round %d: 期望删除成功 200，实际=%d", round, delCode)
			}
			// 删库后再调用同步/异步 run 与 ExecuteAndPersistWorkflow 均必须拒绝
			reqAfter := httptest.NewRequest(http.MethodPost, "/api/v1/workflow/"+wfIDStr+"/run?async=true", nil)
			reqAfter.Header.Set("Authorization", "Bearer "+adminJWT)
			rrAfter := httptest.NewRecorder()
			handler.ServeHTTP(rrAfter, reqAfter)
			if rrAfter.Code != http.StatusNotFound {
				t.Fatalf("round %d: 删除后调用 run 应返回 404，实际=%d body=%s", round, rrAfter.Code, rrAfter.Body.String())
			}
			if _, execErr := ExecuteAndPersistWorkflow(context.Background(), database, wfEngine, created, true, "", nil); execErr == nil {
				t.Fatalf("round %d: 删除后 ExecuteAndPersistWorkflow 持有旧快照应返回错误而非执行", round)
			}
		}
		if got := executedAfterDelete.Load(); got != 0 {
			t.Fatalf("LOOP1-05: 删库成功后仍观察到 %d 次孤儿执行", got)
		}
	})

	t.Run("DeleteWorkflowChecked失败时必然调用restoreTrigger恢复调度器", func(t *testing.T) {
		srv, database, cfgMgr, adminJWT, _ := newBatchH01TestEnv(t)
		reg := workflow.NewRegistry()
		wfEngine := workflow.NewEngine(reg, nil)
		sched := scheduler.New(scheduler.Options{})
		srv = NewServer(Dependencies{
			Config:         cfgMgr,
			DB:             database,
			Auth:           srv.deps.Auth,
			WorkflowEngine: wfEngine,
			Scheduler:      sched,
		})
		handler := srv.Handler()
		ctx := context.Background()

		// 创建 timer 工作流并注册调度器任务
		reqCreate := httptest.NewRequest(http.MethodPost, "/api/v1/workflow", strings.NewReader(`{
			"name": "loop105-restore-trigger",
			"trigger_type": "timer",
			"timer": "*/15 * * * *",
			"actions": []
		}`))
		reqCreate.Header.Set("Content-Type", "application/json")
		reqCreate.Header.Set("Authorization", "Bearer "+adminJWT)
		rrCreate := httptest.NewRecorder()
		handler.ServeHTTP(rrCreate, reqCreate)
		if rrCreate.Code != http.StatusOK {
			t.Fatalf("创建测试工作流失败: %d %s", rrCreate.Code, rrCreate.Body.String())
		}
		var created struct {
			Data struct {
				ID int64 `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(rrCreate.Body.Bytes(), &created); err != nil || created.Data.ID <= 0 {
			t.Fatalf("解析工作流 ID 失败: %v body=%s", err, rrCreate.Body.String())
		}
		wfID := created.Data.ID
		wfJobID := scheduler.WorkflowJobID(wfID)

		hasJob := func() bool {
			for _, j := range sched.List() {
				if j.ID == wfJobID {
					return true
				}
			}
			return false
		}
		if !hasJob() {
			t.Fatalf("前置条件失败：调度器中应已注册 %s", wfJobID)
		}

		// 注入 SQLite BEFORE DELETE 触发器，确定性模拟 DeleteWorkflowChecked 返回数据库错误
		if _, err := database.Exec(ctx, `CREATE TRIGGER block_wf_delete BEFORE DELETE ON workflow BEGIN SELECT RAISE(ABORT, 'simulated delete failure'); END;`); err != nil {
			t.Fatalf("创建模拟删库失败触发器失败: %v", err)
		}
		defer func() {
			_, _ = database.Exec(context.Background(), `DROP TRIGGER IF EXISTS block_wf_delete;`)
		}()

		reqDel := httptest.NewRequest(http.MethodDelete, "/api/v1/workflow/"+strconv.FormatInt(wfID, 10), nil)
		reqDel.Header.Set("Authorization", "Bearer "+adminJWT)
		rrDel := httptest.NewRecorder()
		handler.ServeHTTP(rrDel, reqDel)
		if rrDel.Code != http.StatusInternalServerError {
			t.Fatalf("模拟删库失败应返回 500，实际=%d body=%s", rrDel.Code, rrDel.Body.String())
		}
		if !hasJob() {
			t.Fatalf("LOOP1-05: DeleteWorkflowChecked 失败后必须调用 restoreTrigger() 恢复定时任务 %s", wfJobID)
		}
		if wfEngine.Locker.IsRunning(wfID) {
			t.Fatalf("LOOP1-05: 删库失败返回后必须释放 Locker 锁")
		}
	})
}
