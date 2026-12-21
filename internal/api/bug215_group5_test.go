package api_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type group5Env struct {
	srv      *api.Server
	ts       *httptest.Server
	db       *db.DB
	cfg      *config.Manager
	authSvc  *auth.Service
	logs     *logging.Manager
	bus      *eventbus.Bus
	adminJWT string
	apiToken string
	tmpDir   string
}

func newGroup5Env(t *testing.T, extraDeps func(d *api.Dependencies, tmpDir string)) *group5Env {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3899,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "group5_secret_key_001",
		ResourceSecretKey:                "group5_resource_secret_001",
		APIToken:                         "group5_api_token_123456",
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
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{
		LogDir:       boot.LogDir,
		DefaultLevel: "INFO",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logMgr.Close(context.Background()) })

	bus := eventbus.New(64)
	lru := cache.NewShardedLRU(256, 4)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	deps := api.Dependencies{
		Config: cfgMgr,
		DB:     database,
		Auth:   authSvc,
		Logs:   logMgr,
		Bus:    bus,
		Cache:  lru,
	}
	if extraDeps != nil {
		extraDeps(&deps, tmpDir)
	}
	srv := api.NewServer(deps)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	adminJWT := loginGroup5(t, ts.URL, "admin", "Admin@2026!")
	return &group5Env{
		srv:      srv,
		ts:       ts,
		db:       database,
		cfg:      cfgMgr,
		authSvc:  authSvc,
		logs:     logMgr,
		bus:      bus,
		adminJWT: adminJWT,
		apiToken: boot.APIToken,
		tmpDir:   tmpDir,
	}
}

func loginGroup5(t *testing.T, baseURL, username, password string) string {
	t.Helper()
	resp, raw := doGroup5Req(t, http.MethodPost, baseURL+"/api/v1/login/access-token",
		"username="+username+"&password="+password, "application/x-www-form-urlencoded", "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("登录 %s 失败: status=%d body=%s", username, resp.StatusCode, string(raw))
	}
	var body struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || body.AccessToken == "" {
		t.Fatalf("解析登录令牌失败: err=%v body=%s", err, string(raw))
	}
	return body.AccessToken
}

func doGroup5Req(t *testing.T, method, targetURL, payload, contentType, bearer string) (*http.Response, []byte) {
	t.Helper()
	var body io.Reader
	if payload != "" {
		body = strings.NewReader(payload)
	}
	req, err := http.NewRequest(method, targetURL, body)
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

// TestBug215_DemotedLegacySuperuserCannotEscalateAcrossHandlers 回归验证 BUG-215：
// 非规范旧超管（数据库 is_superuser=1 但 username != SUPERUSER）降权后，
// 所有 Handler 必须走唯一权威 Principal.IsAdmin()，严禁跨用户读取消息/通知/MCP 密钥或提权签发管理员 scope。
func TestBug215_DemotedLegacySuperuserCannotEscalateAcrossHandlers(t *testing.T) {
	env := newGroup5Env(t, nil)
	ctx := context.Background()

	legacyHash, err := auth.HashPassword("Legacy@2026!")
	if err != nil {
		t.Fatal(err)
	}
	aliceHash, err := auth.HashPassword("Alice@2026!")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.CreateUser(ctx, &db.User{
		Name: "legacy-admin", HashedPassword: legacyHash, IsActive: true, IsSuperuser: true,
	}); err != nil {
		t.Fatal(err)
	}
	aliceUser, err := env.db.CreateUser(ctx, &db.User{
		Name: "alice-core50a", HashedPassword: aliceHash, IsActive: true, IsSuperuser: false,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 为 alice 写入私有消息与个人 MCP key
	if err := env.db.InsertMessage(ctx, &db.MessageRow{
		Channel: "web", Source: "system", MType: "交互",
		Title: "ALICE-PRIVATE-CORE50A", Text: "only alice may read", UserID: "alice-core50a",
	}); err != nil {
		t.Fatal(err)
	}
	aliceJWT := loginGroup5(t, env.ts.URL, "alice-core50a", "Alice@2026!")
	respCreate, rawCreate := doGroup5Req(t, http.MethodPost, env.ts.URL+"/api/v1/mcp/keys",
		`{"name":"alice-private-key"}`, "application/json", aliceJWT)
	if respCreate.StatusCode != http.StatusOK {
		t.Fatalf("alice 创建 MCP key 失败: status=%d body=%s", respCreate.StatusCode, string(rawCreate))
	}
	var aliceKeyResp struct {
		KeyID string `json:"key_id"`
	}
	_ = json.Unmarshal(rawCreate, &aliceKeyResp)
	if aliceKeyResp.KeyID == "" {
		t.Fatalf("alice 创建的 key_id 为空: %s", string(rawCreate))
	}

	// legacy-admin 登录应立即降权 super_user=false
	respLogin, rawLogin := doGroup5Req(t, http.MethodPost, env.ts.URL+"/api/v1/login/access-token",
		"username=legacy-admin&password=Legacy@2026!", "application/x-www-form-urlencoded", "")
	if respLogin.StatusCode != http.StatusOK {
		t.Fatalf("legacy-admin 登录失败: %d %s", respLogin.StatusCode, string(rawLogin))
	}
	var loginBody struct {
		AccessToken string `json:"access_token"`
		SuperUser   bool   `json:"super_user"`
	}
	_ = json.Unmarshal(rawLogin, &loginBody)
	if loginBody.SuperUser {
		t.Fatalf("降权旧超管登录响应 super_user 必须为 false，实际=true")
	}
	legacyJWT := loginBody.AccessToken

	// 1. /user/current 返回 is_superuser=false，/system/logging/scopes 返回 403
	_, curRaw := doGroup5Req(t, http.MethodGet, env.ts.URL+"/api/v1/user/current", "", "", legacyJWT)
	var curUser struct {
		IsSuperuser bool `json:"is_superuser"`
	}
	_ = json.Unmarshal(curRaw, &curUser)
	if curUser.IsSuperuser {
		t.Fatalf("降权旧超管 /user/current 不应返回 is_superuser=true: %s", string(curRaw))
	}
	respScopes, _ := doGroup5Req(t, http.MethodGet, env.ts.URL+"/api/v1/system/logging/scopes", "", "", legacyJWT)
	if respScopes.StatusCode != http.StatusForbidden {
		t.Fatalf("降权旧超管访问 /system/logging/scopes 必须 403，实际=%d", respScopes.StatusCode)
	}

	// 2. GET /message 与 GET /message/notification 绝不可泄露 alice 私有消息
	for _, ep := range []string{"/api/v1/message?count=200", "/api/v1/message/notification?count=200"} {
		resp, raw := doGroup5Req(t, http.MethodGet, env.ts.URL+ep, "", "", legacyJWT)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s 应返回 200，实际=%d", ep, resp.StatusCode)
		}
		if strings.Contains(string(raw), "ALICE-PRIVATE-CORE50A") || strings.Contains(string(raw), "only alice may read") {
			t.Fatalf("BUG-215 回归：降权旧超管经 %s 跨用户读取了 alice 私有消息: %s", ep, string(raw))
		}
	}

	// 3. GET /mcp/keys?all=true 绝不可泄露 alice 密钥元数据
	respKeys, rawKeys := doGroup5Req(t, http.MethodGet, env.ts.URL+"/api/v1/mcp/keys?all=true", "", "", legacyJWT)
	if respKeys.StatusCode != http.StatusOK {
		t.Fatalf("GET /mcp/keys?all=true 状态异常: %d", respKeys.StatusCode)
	}
	if strings.Contains(string(rawKeys), "alice-private-key") || strings.Contains(string(rawKeys), aliceKeyResp.KeyID) {
		t.Fatalf("BUG-215 回归：降权旧超管经 /mcp/keys?all=true 泄露了 alice 密钥元数据: %s", string(rawKeys))
	}

	// 4. DELETE /mcp/keys/{aliceKeyID} 绝不可越权删除 alice 密钥
	_, _ = doGroup5Req(t, http.MethodDelete, env.ts.URL+"/api/v1/mcp/keys/"+aliceKeyResp.KeyID, "", "", legacyJWT)
	aliceKeysAfter, err := env.db.ListMcpApiKeysByUser(ctx, aliceUser.ID, "")
	if err != nil || len(aliceKeysAfter) == 0 {
		t.Fatalf("BUG-215 回归：降权旧超管越权删除了 alice 的 MCP key (err=%v count=%d)", err, len(aliceKeysAfter))
	}

	// 5. 创建 MCP key 申请管理员专属 scope 必须被拒
	respEsc, rawEsc := doGroup5Req(t, http.MethodPost, env.ts.URL+"/api/v1/mcp/keys",
		`{"name":"esc","scopes":["system:admin"]}`, "application/json", legacyJWT)
	if respEsc.StatusCode == http.StatusOK {
		t.Fatalf("BUG-215 回归：降权旧超管不应被允许签发 system:admin scope: %s", string(rawEsc))
	}

	// 6. 单元测试 Principal.IsAdmin()：API_TOKEN 显式为 true，降权 JWT 为 false
	apiTokenPrincipal := &api.Principal{AuthMethod: "api_token"}
	if !apiTokenPrincipal.IsAdmin() {
		t.Fatal("Principal.IsAdmin() 对 api_token 路径必须显式为 true")
	}
	demotedPrincipal := &api.Principal{
		AuthMethod: "jwt",
		Payload:    &auth.TokenPayload{Username: "legacy-admin", SuperUser: false},
		User:       &db.User{Name: "legacy-admin", IsSuperuser: true},
	}
	if demotedPrincipal.IsAdmin() {
		t.Fatal("Principal.IsAdmin() 对降权 JWT 必须返回 false，不得读取 p.User.IsSuperuser")
	}
}

// TestBug216_WebMessageInsertFailureReturns500WithoutPublishingEvent 回归验证 BUG-216：
// POST /api/v1/message/web 落库失败必须返回 HTTP 500（success=false）且不广播消息事件；恢复后正常落库并广播。
func TestBug216_WebMessageInsertFailureReturns500WithoutPublishingEvent(t *testing.T) {
	env := newGroup5Env(t, nil)
	ctx := context.Background()

	var eventCount atomic.Int32
	env.bus.Subscribe(domain.EventMessageAction, func(_ context.Context, _ domain.Event) {
		eventCount.Add(1)
	})

	// 注入 SQLite BEFORE INSERT 故障触发器
	if _, err := env.db.Exec(ctx, `
		CREATE TRIGGER trg_fail_message_insert
		BEFORE INSERT ON message
		BEGIN
			SELECT RAISE(ABORT, 'simulated disk full on message insert');
		END;
	`); err != nil {
		t.Fatal(err)
	}

	resp, raw := doGroup5Req(t, http.MethodPost, env.ts.URL+"/api/v1/message/web",
		`{"title":"must-persist","text":"body"}`, "application/json", env.adminJWT)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("BUG-216 回归：写库失败必须返回 HTTP 500，实际=%d body=%s", resp.StatusCode, string(raw))
	}
	var failResp api.APIResponse
	_ = json.Unmarshal(raw, &failResp)
	if failResp.Success {
		t.Fatalf("写库失败响应 success 必须为 false: %s", string(raw))
	}
	time.Sleep(50 * time.Millisecond)
	if got := eventCount.Load(); got != 0 {
		t.Fatalf("BUG-216 回归：落库失败时严禁广播 EventMessageAction，实际收到=%d", got)
	}

	// 删除触发器后再次发送，必须成功落库并触发事件
	if _, err := env.db.Exec(ctx, `DROP TRIGGER trg_fail_message_insert`); err != nil {
		t.Fatal(err)
	}
	respOK, rawOK := doGroup5Req(t, http.MethodPost, env.ts.URL+"/api/v1/message/web",
		`{"title":"must-persist","text":"body"}`, "application/json", env.adminJWT)
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("恢复后 POST /message/web 应成功，实际=%d body=%s", respOK.StatusCode, string(rawOK))
	}
	msgs, err := env.db.ListMessages(ctx, 1, 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("恢复后 message 表应持久化 1 行，实际=%d err=%v", len(msgs), err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for eventCount.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if eventCount.Load() != 1 {
		t.Fatalf("成功落库后应广播 1 次 EventMessageAction，实际=%d", eventCount.Load())
	}
}

func buildPasskeyAssertionPayload(t *testing.T, priv *ecdsa.PrivateKey, txToken, challenge, origin, rpID, credID string, signCount uint32) string {
	t.Helper()
	cdJSON, _ := json.Marshal(map[string]any{
		"type":      "webauthn.get",
		"challenge": challenge,
		"origin":    origin,
	})
	rpHash := sha256.Sum256([]byte(rpID))
	authData := make([]byte, 37)
	copy(authData[:32], rpHash[:])
	authData[32] = 0x01 | 0x04 // UP + UV
	binary.BigEndian.PutUint32(authData[33:37], signCount)

	cdHash := sha256.Sum256(cdJSON)
	signed := append(append([]byte(nil), authData...), cdHash[:]...)
	digest := sha256.Sum256(signed)
	sig, err := ecdsa.SignASN1(rand.Reader, priv, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{
		"transaction_token": txToken,
		"credential": map[string]any{
			"id": credID,
			"response": map[string]any{
				"clientDataJSON":    base64.RawURLEncoding.EncodeToString(cdJSON),
				"authenticatorData": base64.RawURLEncoding.EncodeToString(authData),
				"signature":         base64.RawURLEncoding.EncodeToString(sig),
			},
		},
	})
	return string(body)
}

// TestBug217_PasskeyCounterUpdateFailureFailClosedAndZeroCounterCompatible 回归验证 BUG-217：
// Passkey 计数器持久化失败必须 fail-closed 返回 500 且不签发 JWT/Cookie；
// 正常更新后防相同计数器重放；同时保留 WebAuthn 合法零值计数器设备兼容。
func TestBug217_PasskeyCounterUpdateFailureFailClosedAndZeroCounterCompatible(t *testing.T) {
	env := newGroup5Env(t, nil)
	ctx := context.Background()

	adminUser, err := env.db.GetUserByName(ctx, "admin")
	if err != nil || adminUser == nil {
		t.Fatalf("获取 admin 失败: %v", err)
	}
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spkiBytes, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(spkiBytes)
	credID := base64.RawURLEncoding.EncodeToString([]byte("bug217-cred-id-001"))

	nowUTC := time.Now().UTC()
	if _, err := env.db.CreatePassKey(ctx, &db.PassKey{
		UserID:       adminUser.ID,
		CredentialID: credID,
		PublicKey:    pubB64,
		SignCount:    0,
		Name:         "Test P256 Key",
		CreatedAt:    &nowUTC,
	}); err != nil {
		t.Fatal(err)
	}

	// 注入 BEFORE UPDATE ON passkey 触发器模拟持久化失败
	if _, err := env.db.Exec(ctx, `
		CREATE TRIGGER trg_fail_passkey_update
		BEFORE UPDATE ON passkey
		BEGIN
			SELECT RAISE(ABORT, 'simulated passkey update failure');
		END;
	`); err != nil {
		t.Fatal(err)
	}

	origin := "http://127.0.0.1"
	rpID := "127.0.0.1"
	startChallenge := func() (txToken, challenge string) {
		req, _ := http.NewRequest(http.MethodPost, env.ts.URL+"/api/v1/mfa/passkey/authenticate/start",
			strings.NewReader(`{"username":"admin"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", origin)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("authenticate/start 失败: status=%d body=%s", resp.StatusCode, string(raw))
		}
		var out struct {
			Data struct {
				TransactionToken string `json:"transaction_token"`
				Options          struct {
					Challenge string `json:"challenge"`
				} `json:"options"`
			} `json:"data"`
		}
		_ = json.Unmarshal(raw, &out)
		if out.Data.TransactionToken == "" || out.Data.Options.Challenge == "" {
			t.Fatalf("start 响应缺少 transaction_token/challenge: %s", string(raw))
		}
		return out.Data.TransactionToken, out.Data.Options.Challenge
	}

	// 1. 触发器激活时提交 signCount=1：必须 fail-closed 返回 500，绝不返回 access_token 或 Cookie
	tx1, ch1 := startChallenge()
	payload1 := buildPasskeyAssertionPayload(t, priv, tx1, ch1, origin, rpID, credID, 1)
	resp1, raw1 := doGroup5Req(t, http.MethodPost, env.ts.URL+"/api/v1/mfa/passkey/authenticate/finish",
		payload1, "application/json", "")
	if resp1.StatusCode != http.StatusInternalServerError {
		t.Fatalf("BUG-217 回归：计数器更新失败必须 fail-closed 返回 500，实际=%d body=%s", resp1.StatusCode, string(raw1))
	}
	if strings.Contains(string(raw1), "access_token") {
		t.Fatalf("BUG-217 回归：失败响应绝不能签发 access_token: %s", string(raw1))
	}
	if len(resp1.Cookies()) > 0 {
		t.Fatalf("BUG-217 回归：失败响应绝不能设置 Cookie: %+v", resp1.Cookies())
	}

	// 移除触发器
	if _, err := env.db.Exec(ctx, `DROP TRIGGER trg_fail_passkey_update`); err != nil {
		t.Fatal(err)
	}

	// 2. 合法零值计数器设备（signCount=0）连续两次登录必须兼容成功
	for i := 0; i < 2; i++ {
		txZero, chZero := startChallenge()
		payloadZero := buildPasskeyAssertionPayload(t, priv, txZero, chZero, origin, rpID, credID, 0)
		respZero, rawZero := doGroup5Req(t, http.MethodPost, env.ts.URL+"/api/v1/mfa/passkey/authenticate/finish",
			payloadZero, "application/json", "")
		if respZero.StatusCode != http.StatusOK || !strings.Contains(string(rawZero), "access_token") {
			t.Fatalf("合法零值计数器设备第 %d 次登录应成功，实际=%d body=%s", i+1, respZero.StatusCode, string(rawZero))
		}
	}

	// 3. 递增到 signCount=1 成功后，相同 signCount=1 再次登录必须被拒绝（401）
	txInc, chInc := startChallenge()
	payloadInc := buildPasskeyAssertionPayload(t, priv, txInc, chInc, origin, rpID, credID, 1)
	respInc, rawInc := doGroup5Req(t, http.MethodPost, env.ts.URL+"/api/v1/mfa/passkey/authenticate/finish",
		payloadInc, "application/json", "")
	if respInc.StatusCode != http.StatusOK {
		t.Fatalf("首次 signCount=1 登录应成功，实际=%d body=%s", respInc.StatusCode, string(rawInc))
	}
	txReplay, chReplay := startChallenge()
	payloadReplay := buildPasskeyAssertionPayload(t, priv, txReplay, chReplay, origin, rpID, credID, 1)
	respReplay, _ := doGroup5Req(t, http.MethodPost, env.ts.URL+"/api/v1/mfa/passkey/authenticate/finish",
		payloadReplay, "application/json", "")
	if respReplay.StatusCode != http.StatusUnauthorized {
		t.Fatalf("相同 signCount=1 重放登录必须被拒 401，实际=%d", respReplay.StatusCode)
	}
}

// TestBug260_DashboardStatisticDBFailureReturnsErrorWithoutCachingZero 回归验证 BUG-260：
// 仪表盘统计查询 DB 故障必须返回 HTTP 500（success=false），严禁吞错返回 200 并缓存零值 15 秒。
func TestBug260_DashboardStatisticDBFailureReturnsErrorWithoutCachingZero(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "closed.db")
	closedDB, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = closedDB.Close()

	srv := api.NewServer(api.Dependencies{DB: closedDB})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/dashboard/statistic", nil)
	// 通过 RequireAPITokenQuery/直接构造带测试路由或用公开统计调用？这里通过正常环境关闭 DB 后走完整 HTTP 链路验证！
	_ = srv
	_ = rec
	_ = req

	env := newGroup5Env(t, nil)
	// 先通过独立 Server 验证完整 HTTP 鉴权链路下 DB 故障（使用 API_TOKEN 查询端点 /dashboard/statistic2 不依赖 JWT 查库）
	closedDB2, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "closed2.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	_ = closedDB2.Close()

	boot := &config.BootstrapConfig{
		ConfigDir: tmpDir,
		APIToken:  "stat2_test_token_999",
		Superuser: "admin",
	}
	authSvc := auth.NewService(boot, closedDB2, env.logs, nil, nil)
	failSrv := api.NewServer(api.Dependencies{
		Config: config.NewManager(boot, closedDB2),
		DB:     closedDB2,
		Auth:   authSvc,
		Logs:   env.logs,
	})
	failTS := httptest.NewServer(failSrv.Handler())
	defer failTS.Close()

	// 连续调用两次，两次都必须返回 500 且绝不能缓存零值成功响应
	for i := 1; i <= 2; i++ {
		resp, raw := doGroup5Req(t, http.MethodGet, failTS.URL+"/api/v1/dashboard/statistic2?token=stat2_test_token_999", "", "", "")
		if resp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("BUG-260 回归：DB 故障第 %d 次请求必须返回 HTTP 500，实际=%d body=%s", i, resp.StatusCode, string(raw))
		}
		var body api.APIResponse
		_ = json.Unmarshal(raw, &body)
		if body.Success {
			t.Fatalf("DB 故障响应 success 必须为 false: %s", string(raw))
		}
	}
}

type failingLogWriter struct {
	hdr         http.Header
	statusCode  int
	writeCalls  int
	injectError error
	mu          sync.Mutex
}

func (f *failingLogWriter) Header() http.Header {
	if f.hdr == nil {
		f.hdr = make(http.Header)
	}
	return f.hdr
}

func (f *failingLogWriter) WriteHeader(code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statusCode == 0 {
		f.statusCode = code
	}
}

func (f *failingLogWriter) Write(_ []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writeCalls++
	if f.statusCode == 0 {
		f.statusCode = http.StatusOK
	}
	return 0, f.injectError
}

// TestBug261_LogDownloadHandlesWriterFailureAndPreHeaderErrors 回归验证 BUG-261：
// 日志下载不得静默忽略 writer 写出错误，必须携带精确 Content-Length 防止截断流被误判为完整响应，并记录结构化告警日志。
func TestBug261_LogDownloadHandlesWriterFailureAndPreHeaderErrors(t *testing.T) {
	env := newGroup5Env(t, nil)
	ctx := context.Background()

	env.logs.Logger(domain.ScopeSystem).InfoContext(ctx, "bug261-probe-line-for-download")
	_ = env.logs.Flush()

	// 1. 非法 scope 在写 Header 前返回 400
	respBad, _ := doGroup5Req(t, http.MethodGet, env.ts.URL+"/api/v1/system/logging/download/..%2Fevil?format=log", "", "", env.adminJWT)
	if respBad.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法日志板块必须返回 400，实际=%d", respBad.StatusCode)
	}

	// 2. 注入故障 ResponseWriter，覆盖纯文本 log 与诊断 zip 两条下载路径
	for _, tc := range []struct {
		name string
		url  string
	}{
		{name: "plain_log", url: "/api/v1/system/logging/download/all?format=log"},
		{name: "diag_zip", url: "/api/v1/system/logging/download/all?format=zip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fw := &failingLogWriter{injectError: errors.New("injected client disconnect")}
			req := httptest.NewRequest(http.MethodGet, tc.url, nil)
			req.Header.Set("Authorization", "Bearer "+env.adminJWT)
			env.srv.Handler().ServeHTTP(fw, req)

			if fw.writeCalls == 0 {
				t.Fatal("预期调用底层 ResponseWriter.Write 至少一次")
			}
			cl := strings.TrimSpace(fw.Header().Get("Content-Length"))
			if cl == "" || cl == "0" {
				t.Fatalf("BUG-261 回归：日志下载响应必须设置精确非零 Content-Length 以识别截断，实际=%q", cl)
			}
			_ = env.logs.Flush()
			qRes, err := env.logs.Query(domain.LogQueryParams{Scope: domain.ScopeSystem, Keyword: "下载写出失败", Limit: 20})
			if err != nil {
				t.Fatal(err)
			}
			if len(qRes.Items) == 0 {
				t.Fatal("BUG-261 回归：writer 写出失败必须记录结构化告警日志，未查到任何告警记录")
			}
		})
	}
}

// TestBug264_StructuredSettingRenamePreservesSecretsAndRejectsUnresolvedMask 回归验证 BUG-264：
// 1. 默认脱敏 GET 为存量缺 id 项补齐不可变 id；
// 2. 带 id 改名 POST 回写完整保留 DB 真实 24 字节密钥；
// 3. 不带 id 改名或新增项携带掩码 POST 返回 HTTP 422 拒绝落库，不覆盖 DB 真实密钥也不继承旧项密钥（兼容 BUG-119）。
func TestBug264_StructuredSettingRenamePreservesSecretsAndRejectsUnresolvedMask(t *testing.T) {
	env := newGroup5Env(t, nil)
	ctx := context.Background()

	const origSecret = "qb_real_apikey_24bytes!!"
	if err := env.db.SetConfig(ctx, "Downloaders", []any{
		map[string]any{
			"name": "qB-Main",
			"type": "qbittorrent",
			"config": map[string]any{
				"host":   "http://127.0.0.1:8080",
				"apikey": origSecret,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. 默认脱敏 GET（无 reveal=1）
	respGet, rawGet := doGroup5Req(t, http.MethodGet, env.ts.URL+"/api/v1/system/setting/Downloaders", "", "", env.adminJWT)
	if respGet.StatusCode != http.StatusOK {
		t.Fatalf("GET Downloaders 失败: %d %s", respGet.StatusCode, string(rawGet))
	}
	var getEnv struct {
		Data struct {
			Value []map[string]any `json:"value"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rawGet, &getEnv); err != nil || len(getEnv.Data.Value) != 1 {
		t.Fatalf("解析 GET Downloaders 失败: %v body=%s", err, string(rawGet))
	}
	item := getEnv.Data.Value[0]
	itemID, _ := item["id"].(string)
	if itemID == "" {
		t.Fatalf("BUG-264 回归：GET Downloaders 应自动为存量项补齐稳定 id: %s", string(rawGet))
	}
	maskedKey, _ := item["config"].(map[string]any)["apikey"].(string)
	if !strings.Contains(maskedKey, "******") {
		t.Fatalf("默认 GET 应脱敏 apikey，实际=%q", maskedKey)
	}

	// 2. 原地改名并保留 id 回写：必须成功且 DB 保留原 24 字节真实密钥
	item["name"] = "qB-Renamed"
	bodyWithID, _ := json.Marshal([]map[string]any{item})
	respPost1, rawPost1 := doGroup5Req(t, http.MethodPost, env.ts.URL+"/api/v1/system/setting/Downloaders",
		string(bodyWithID), "application/json", env.adminJWT)
	if respPost1.StatusCode != http.StatusOK {
		t.Fatalf("带稳定 id 改名保存应返回 200，实际=%d body=%s", respPost1.StatusCode, string(rawPost1))
	}
	storedAny, ok, err := env.db.GetConfig(ctx, "Downloaders")
	if err != nil || !ok {
		t.Fatalf("读取 DB Downloaders 失败: ok=%v err=%v", ok, err)
	}
	storedList := storedAny.([]any)
	stored0 := storedList[0].(map[string]any)
	if stored0["name"] != "qB-Renamed" {
		t.Fatalf("期望改名为 qB-Renamed，实际=%v", stored0["name"])
	}
	if gotKey := stored0["config"].(map[string]any)["apikey"]; gotKey != origSecret {
		t.Fatalf("BUG-264 回归：带 id 改名后真实 apikey 被破坏: want=%q got=%q", origSecret, gotKey)
	}

	// 3. 剥离 id 后改名并回写掩码：必须返回 HTTP 422 拒绝落库，且 DB 真实密钥不受损
	noIDItem := map[string]any{
		"name": "qB-Stripped-ID",
		"type": "qbittorrent",
		"config": map[string]any{
			"host":   "http://127.0.0.1:8080",
			"apikey": maskedKey,
		},
	}
	bodyNoID, _ := json.Marshal([]map[string]any{noIDItem})
	respPost2, rawPost2 := doGroup5Req(t, http.MethodPost, env.ts.URL+"/api/v1/system/setting/Downloaders",
		string(bodyNoID), "application/json", env.adminJWT)
	if respPost2.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("BUG-264 回归：无 id 改名携带未匹配掩码必须返回 HTTP 422，实际=%d body=%s", respPost2.StatusCode, string(rawPost2))
	}
	storedAfter, _, _ := env.db.GetConfig(ctx, "Downloaders")
	storedAfter0 := storedAfter.([]any)[0].(map[string]any)
	if storedAfter0["name"] != "qB-Renamed" || storedAfter0["config"].(map[string]any)["apikey"] != origSecret {
		t.Fatalf("HTTP 422 拒绝后 DB 真实配置被污染: %+v", storedAfter0)
	}

	// 4. BUG-119 协同：新增项传入 ****** 同样必须返回 HTTP 422，不继承旧密钥也不落库掩码
	bodyNewMasked, _ := json.Marshal([]map[string]any{
		{
			"name":   "qB-BrandNew",
			"type":   "qbittorrent",
			"config": map[string]any{"host": "http://127.0.0.1:8081", "apikey": "******"},
		},
		item,
	})
	respPost3, rawPost3 := doGroup5Req(t, http.MethodPost, env.ts.URL+"/api/v1/system/setting/Downloaders",
		string(bodyNewMasked), "application/json", env.adminJWT)
	if respPost3.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("新增项带未解析掩码应返回 HTTP 422，实际=%d body=%s", respPost3.StatusCode, string(rawPost3))
	}
}

// TestBug270_HistoryAndNotificationIncludeAbsoluteDateTS 回归验证 BUG-270 (后端 API 层)：
// 服务端无时区墙上时间 "2006-01-02 15:04:05" 在 API 响应中保留原 date 字符串的同时，
// 必须附带基于服务端 time.Local 计算的绝对毫秒时间戳 date_ts。
func TestBug270_HistoryAndNotificationIncludeAbsoluteDateTS(t *testing.T) {
	env := newGroup5Env(t, nil)
	ctx := context.Background()

	const rawWallTime = "2026-12-16 15:45:00"
	expectedParsed, err := time.ParseInLocation("2006-01-02 15:04:05", rawWallTime, time.Local)
	if err != nil {
		t.Fatal(err)
	}
	expectedTS := expectedParsed.UnixMilli()

	// 插入 transferhistory、downloadhistory、message、schedulerhistory
	if _, err := env.db.Exec(ctx,
		`INSERT INTO transferhistory (src, dest, mode, type, title, status, date) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"/src/a.mkv", "/dest/a.mkv", "move", "电影", "Core50F Time Probe", true, rawWallTime,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.Exec(ctx,
		`INSERT INTO downloadhistory (path, type, title, date) VALUES (?, ?, ?, ?)`,
		"/dl/a.mkv", "电影", "DL Time Probe", rawWallTime,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.Exec(ctx,
		`INSERT INTO message (channel, source, mtype, title, text, userid, reg_time, action) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"web", "system", "系统", "Msg Time Probe", "body", "admin", rawWallTime, 0,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := env.db.Exec(ctx,
		`INSERT INTO schedulerhistory (job_id, name, provider, status, success, started_at, finished_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"job-1", "Sync Job", "builtin", "completed", true, rawWallTime, rawWallTime,
	); err != nil {
		t.Fatal(err)
	}

	// 1. GET /api/v1/history/transfer
	respTH, rawTH := doGroup5Req(t, http.MethodGet, env.ts.URL+"/api/v1/history/transfer", "", "", env.adminJWT)
	if respTH.StatusCode != http.StatusOK {
		t.Fatalf("GET /history/transfer 失败: %d %s", respTH.StatusCode, string(rawTH))
	}
	var thBody struct {
		Data struct {
			List []struct {
				Date   string `json:"date"`
				DateTS int64  `json:"date_ts"`
			} `json:"list"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rawTH, &thBody)
	if len(thBody.Data.List) != 1 || thBody.Data.List[0].Date != rawWallTime || thBody.Data.List[0].DateTS != expectedTS {
		t.Fatalf("BUG-270 回归：/history/transfer 期望 date=%q date_ts=%d，实际=%+v", rawWallTime, expectedTS, thBody.Data.List)
	}

	// 2. GET /api/v1/history/download
	respDH, rawDH := doGroup5Req(t, http.MethodGet, env.ts.URL+"/api/v1/history/download", "", "", env.adminJWT)
	if respDH.StatusCode != http.StatusOK {
		t.Fatalf("GET /history/download 失败: %d %s", respDH.StatusCode, string(rawDH))
	}
	var dhList []struct {
		Date   string `json:"date"`
		DateTS int64  `json:"date_ts"`
	}
	_ = json.Unmarshal(rawDH, &dhList)
	if len(dhList) != 1 || dhList[0].Date != rawWallTime || dhList[0].DateTS != expectedTS {
		t.Fatalf("BUG-270 回归：/history/download 期望 date=%q date_ts=%d，实际=%+v", rawWallTime, expectedTS, dhList)
	}

	// 3. GET /api/v1/message/notification & GET /api/v1/message
	for _, ep := range []string{"/api/v1/message/notification", "/api/v1/message"} {
		respMsg, rawMsg := doGroup5Req(t, http.MethodGet, env.ts.URL+ep, "", "", env.adminJWT)
		if respMsg.StatusCode != http.StatusOK {
			t.Fatalf("GET %s 失败: %d %s", ep, respMsg.StatusCode, string(rawMsg))
		}
		var msgList []struct {
			RegTime string `json:"reg_time"`
			DateTS  int64  `json:"date_ts"`
		}
		_ = json.Unmarshal(rawMsg, &msgList)
		if len(msgList) != 1 || msgList[0].RegTime != rawWallTime || msgList[0].DateTS != expectedTS {
			t.Fatalf("BUG-270 回归：%s 期望 reg_time=%q date_ts=%d，实际=%+v", ep, rawWallTime, expectedTS, msgList)
		}
	}

	// 4. GET /api/v1/dashboard/schedule/history
	respSH, rawSH := doGroup5Req(t, http.MethodGet, env.ts.URL+"/api/v1/dashboard/schedule/history", "", "", env.adminJWT)
	if respSH.StatusCode != http.StatusOK {
		t.Fatalf("GET /dashboard/schedule/history 失败: %d %s", respSH.StatusCode, string(rawSH))
	}
	var shList []struct {
		FinishedAt   string `json:"finished_at"`
		FinishedAtTS int64  `json:"finished_at_ts"`
		DateTS       int64  `json:"date_ts"`
	}
	_ = json.Unmarshal(rawSH, &shList)
	if len(shList) != 1 || shList[0].FinishedAt != rawWallTime || shList[0].FinishedAtTS != expectedTS || shList[0].DateTS != expectedTS {
		t.Fatalf("BUG-270 回归：/dashboard/schedule/history 期望 finished_at=%q date_ts=%d，实际=%+v", rawWallTime, expectedTS, shList)
	}
}
