package api_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

type group1Env struct {
	srv      *api.Server
	ts       *httptest.Server
	db       *db.DB
	cfg      *config.Manager
	authSvc  *auth.Service
	logs     *logging.Manager
	notifier *notify.Dispatcher
	jwt      string
	cookie   *http.Cookie
	apiToken string
}

func newGroup1Env(t *testing.T) *group1Env {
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
		SecretKey:                        "group1_secret_key_001",
		ResourceSecretKey:                "group1_resource_secret_001",
		APIToken:                         "group1_initial_api_token_12345",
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
	disp := notify.NewDispatcher(notify.QueueOptions{
		MaxRetries:     0,
		BaseRetryDelay: time.Millisecond,
	})
	fe := filter.NewEngine(nil)

	srv := api.NewServer(api.Dependencies{
		Config:       cfgMgr,
		DB:           database,
		Logs:         logMgr,
		Cache:        lru,
		Bus:          bus,
		Auth:         authSvc,
		Notifier:     disp,
		FilterEngine: fe,
		Filter:       fe,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	// 登录获取 JWT 和 HttpOnly resource Cookie
	loginBody, _ := json.Marshal(map[string]string{
		"username": "admin",
		"password": "Admin@2026!",
	})
	resp, err := http.Post(ts.URL+"/api/v1/login/access-token", "application/json", bytes.NewReader(loginBody))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("登录失败: %d %s", resp.StatusCode, raw)
	}
	var loginRes struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&loginRes); err != nil {
		t.Fatal(err)
	}
	var resCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == "MoviePilot" {
			resCookie = c
			break
		}
	}
	return &group1Env{
		srv:      srv,
		ts:       ts,
		db:       database,
		cfg:      cfgMgr,
		authSvc:  authSvc,
		logs:     logMgr,
		notifier: disp,
		jwt:      loginRes.AccessToken,
		cookie:   resCookie,
		apiToken: boot.APIToken,
	}
}

func (e *group1Env) doRaw(t *testing.T, method, path string, body []byte, contentType string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, e.ts.URL+path, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

func (e *group1Env) authHeader() map[string]string {
	return map[string]string{"Authorization": "Bearer " + e.jwt}
}

// BUG-058: PUT /api/v1/system/logging/level 传入极大 ttl_seconds 必须返回 400 而非溢出成功。
func TestBug058_LoggingLevelTTLOverflowReturns400(t *testing.T) {
	env := newGroup1Env(t)
	resp, raw := env.doRaw(t, http.MethodPut, "/api/v1/system/logging/level",
		[]byte(`{"scope":"system","level":"DEBUG","ttl_seconds":9223372036854775807}`),
		"application/json", env.authHeader())
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("极大 ttl_seconds 应返回 400，实际 %d: %s", resp.StatusCode, raw)
	}
}

// BUG-059: 删除被 StructuredFilterProfiles (L1/L2/L3) 引用的自定义规则必须返回 409 Conflict。
func TestBug059_DeleteReferencedCustomFilterRuleReturns409(t *testing.T) {
	env := newGroup1Env(t)

	// 1. 先保存自定义规则 bt3-rule1
	rulesPayload := `[{"id":"bt3-rule1","name":"必含规则","include":"1080p"}]`
	resp, raw := env.doRaw(t, http.MethodPost, "/api/v1/system/setting/CustomFilterRules", []byte(rulesPayload), "application/json", env.authHeader())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("保存 CustomFilterRules 失败: %d %s", resp.StatusCode, raw)
	}

	// 2. 保存引用 bt3-rule1 的 StructuredFilterProfiles
	profPayload := `[{"name":"P1","enabled":true,"l1":{"include_rule_ids":["bt3-rule1"]},"l2_tiers":[{"name":"T1","resolutions":["1080p"]}]}]`
	resp, raw = env.doRaw(t, http.MethodPost, "/api/v1/system/setting/StructuredFilterProfiles", []byte(profPayload), "application/json", env.authHeader())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("保存 StructuredFilterProfiles 失败: %d %s", resp.StatusCode, raw)
	}

	// 3. 尝试清空 CustomFilterRules -> 必须返回 409
	resp, raw = env.doRaw(t, http.MethodPost, "/api/v1/system/setting/CustomFilterRules", []byte(`[]`), "application/json", env.authHeader())
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("删除被 L1 引用的自定义规则应返回 409 Conflict，实际 %d: %s", resp.StatusCode, raw)
	}
	// 传 null 清空同样必须返回 409
	resp, raw = env.doRaw(t, http.MethodPost, "/api/v1/system/setting/CustomFilterRules", []byte(`null`), "application/json", env.authHeader())
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("传 null 清空被引用的自定义规则应返回 409 Conflict，实际 %d: %s", resp.StatusCode, raw)
	}
}

// BUG-065: 系统设置超过 4MiB 原始字符串必须返回 413 而非静默截断。
func TestBug065_SystemSettingOversizedRawBodyReturns413(t *testing.T) {
	env := newGroup1Env(t)
	oversized := bytes.Repeat([]byte("A"), 4*1024*1024+100)
	resp, raw := env.doRaw(t, http.MethodPost, "/api/v1/system/setting/BT3_TRUNCATE", oversized, "text/plain", env.authHeader())
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("超过 4MiB 的系统设置请求应返回 413，实际 %d: %s", resp.StatusCode, raw)
	}
}

// BUG-079: 通过 /api/v1/system/env 清空 API_TOKEN 后，旧 X-API-KEY 必须立即返回 401。
func TestBug079_ClearAPITokenViaEnvRevokesOldKeyImmediately(t *testing.T) {
	env := newGroup1Env(t)

	// 基线：旧 X-API-KEY 可访问 /api/v1/user
	resp, _ := env.doRaw(t, http.MethodGet, "/api/v1/user", nil, "", map[string]string{"X-API-KEY": env.apiToken})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("基线旧 API_TOKEN 应返回 200，实际 %d", resp.StatusCode)
	}

	// 清空 API_TOKEN
	resp, raw := env.doRaw(t, http.MethodPost, "/api/v1/system/env", []byte(`{"API_TOKEN":""}`), "application/json", env.authHeader())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("清空 API_TOKEN 失败: %d %s", resp.StatusCode, raw)
	}

	// 旧 X-API-KEY 必须立即 401
	resp, _ = env.doRaw(t, http.MethodGet, "/api/v1/user", nil, "", map[string]string{"X-API-KEY": env.apiToken})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("清空 API_TOKEN 后旧 X-API-KEY 必须立即返回 401，实际 %d", resp.StatusCode)
	}
}

// BUG-080: 匿名壁纸接口必须拒绝含编码参数/变体凭据/userinfo 的 URL。
func TestBug080_WallpaperSanitizePublicURLBlocksEncodedAndVariantSecrets(t *testing.T) {
	env := newGroup1Env(t)
	badURLs := []string{
		"https://emby.local/img?%61pi_key=BT3_SECRET&api-key=BT3_SECRET2",
		"https://user:pass@emby.local/wallpaper.jpg",
		"https://emby.local/wallpaper.jpg?secret=abc",
		"https://emby.local/wallpaper.jpg?password=123",
		"https://emby.local/wallpaper.jpg?key=xyz",
		"https://emby.local/wallpaper.jpg#%74oken=leak",
	}
	for _, bad := range badURLs {
		_ = env.db.SetConfig(context.Background(), "Env:CUSTOMIZE_WALLPAPER_API_URL", bad)
		resp, raw := env.doRaw(t, http.MethodGet, "/api/v1/login/wallpapers", nil, "", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("wallpapers 接口异常: %d", resp.StatusCode)
		}
		if strings.TrimSpace(string(raw)) != "[]" {
			t.Fatalf("敏感壁纸 URL %q 未被过滤，实际返回: %s", bad, raw)
		}
	}

	// 合法无凭据公网壁纸 URL 应正常返回
	goodURL := "https://images.example.com/wallpaper.jpg?w=1920&fmt=webp"
	_ = env.db.SetConfig(context.Background(), "Env:CUSTOMIZE_WALLPAPER_API_URL", goodURL)
	resp, raw := env.doRaw(t, http.MethodGet, "/api/v1/login/wallpapers", nil, "", nil)
	var wallpapers []string
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &wallpapers) != nil || len(wallpapers) != 1 || wallpapers[0] != goodURL {
		t.Fatalf("合法壁纸 URL 应保留: %d %s", resp.StatusCode, raw)
	}
}

// BUG-092: Env: 前缀不能绕过 SubscribeDownloadBackfill / SubscribeCategoryRules 校验。
func TestBug092_EnvPrefixDoesNotBypassAutofillValidation(t *testing.T) {
	env := newGroup1Env(t)
	resp, raw := env.doRaw(t, http.MethodPost, "/api/v1/system/setting/Env:SUBSCRIBEDOWNLOADBACKFILL",
		[]byte(`["not_a_valid_field"]`), "application/json", env.authHeader())
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("Env:SUBSCRIBEDOWNLOADBACKFILL 非法值应返回 422，实际 %d: %s", resp.StatusCode, raw)
	}
}

// BUG-114 & BUG-115: PUT /api/v1/user/current 严格拒绝非法 avatar URI 与字段类型错误。
func TestBug114And115_UpdateCurrentUserAvatarAndTypeValidation(t *testing.T) {
	env := newGroup1Env(t)

	// BUG-114: javascript: / data:text/html / data:image/svg+xml 全部 400
	for _, badAvatar := range []string{
		`{"avatar":"javascript:alert(1)"}`,
		`{"avatar":"data:text/html;base64,PHNjcmlwdD4="}`,
		`{"avatar":"data:image/svg+xml;base64,PHN2Zz4="}`,
		`{"avatar":"//evil.example/a.png"}`,
	} {
		resp, raw := env.doRaw(t, http.MethodPut, "/api/v1/user/current", []byte(badAvatar), "application/json", env.authHeader())
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("非法 avatar %s 应返回 400，实际 %d: %s", badAvatar, resp.StatusCode, raw)
		}
	}

	// BUG-115: settings / nickname / avatar 类型错误全部返回 400
	for _, badTypes := range []string{
		`{"settings":"not_an_object"}`,
		`{"nickname":true}`,
		`{"avatar":12345}`,
		`{"password":999}`,
	} {
		resp, raw := env.doRaw(t, http.MethodPut, "/api/v1/user/current", []byte(badTypes), "application/json", env.authHeader())
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("字段类型错误 %s 应返回 400，实际 %d: %s", badTypes, resp.StatusCode, raw)
		}
	}

	// 合法站内头像路径与合法字段类型应 200
	resp, raw := env.doRaw(t, http.MethodPut, "/api/v1/user/current",
		[]byte(`{"avatar":"/assets/avatar.png","nickname":"影迷","settings":{"theme":"dark"}}`),
		"application/json", env.authHeader())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("合法用户资料更新应返回 200，实际 %d: %s", resp.StatusCode, raw)
	}
}

// BUG-116: POST /api/v1/login/logout 与 /api/v1/auth/logout 必须清除 HttpOnly MoviePilot Cookie。
func TestBug116_LogoutClearsResourceCookie(t *testing.T) {
	env := newGroup1Env(t)
	if env.cookie == nil || env.cookie.Value == "" {
		t.Fatal("登录应签发 MoviePilot resource Cookie")
	}

	for _, endpoint := range []string{"/api/v1/login/logout", "/api/v1/auth/logout"} {
		resp, raw := env.doRaw(t, http.MethodPost, endpoint, nil, "", map[string]string{
			"Cookie": env.cookie.Name + "=" + env.cookie.Value,
		})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s 应返回 200，实际 %d: %s", endpoint, resp.StatusCode, raw)
		}
		var cleared *http.Cookie
		for _, c := range resp.Cookies() {
			if c.Name == "MoviePilot" {
				cleared = c
				break
			}
		}
		if cleared == nil || cleared.MaxAge != -1 || !cleared.HttpOnly || cleared.Value != "" {
			t.Fatalf("%s 未正确清除 HttpOnly MoviePilot Cookie: %+v", endpoint, cleared)
		}
	}
}

// BUG-117 / BUG-118 / BUG-136: 完整 Passkey 标准 attestationObject 注册 -> 登录选项要求 UV -> 断言验签与 signCount 归零防克隆。
func TestBug117_118_136_PasskeyEndToEndAttestationUVAndSignCount(t *testing.T) {
	env := newGroup1Env(t)

	// 1. register/start
	resp, raw := env.doRaw(t, http.MethodPost, "/api/v1/mfa/passkey/register/start", nil, "application/json", env.authHeader())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register/start 失败: %d %s", resp.StatusCode, raw)
	}
	var regStart struct {
		Data struct {
			Token   string         `json:"transaction_token"`
			Options map[string]any `json:"options"`
		} `json:"data"`
	}
	_ = json.Unmarshal(raw, &regStart)
	challenge, _ := regStart.Data.Options["challenge"].(string)
	rpMap, _ := regStart.Data.Options["rp"].(map[string]any)
	rpID, _ := rpMap["id"].(string)

	// 2. 构造标准 none attestationObject（不传 publicKey 字段！）
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	credIDBytes := []byte("e2e-cred-id-118")
	credIDB64 := base64.RawURLEncoding.EncodeToString(credIDBytes)
	cdCreateRaw, _ := json.Marshal(map[string]string{
		"type":      "webauthn.create",
		"challenge": challenge,
		"origin":    env.ts.URL,
	})
	attObjB64 := buildTestAttestationB64(rpID, credIDBytes, &priv.PublicKey)

	finishBody, _ := json.Marshal(map[string]any{
		"transaction_token": regStart.Data.Token,
		"name":              "TestKey",
		"credential": map[string]any{
			"id": credIDB64,
			"response": map[string]any{
				"clientDataJSON":    base64.RawURLEncoding.EncodeToString(cdCreateRaw),
				"attestationObject": attObjB64,
			},
		},
	})
	resp, raw = env.doRaw(t, http.MethodPost, "/api/v1/mfa/passkey/register/finish", finishBody, "application/json", env.authHeader())
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("标准 attestationObject 注册失败: %d %s", resp.StatusCode, raw)
	}

	// 3. authenticate/start 必须声明 userVerification="required" (BUG-136)
	resp, raw = env.doRaw(t, http.MethodPost, "/api/v1/mfa/passkey/authenticate/start", []byte(`{"username":"admin"}`), "application/json", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticate/start 失败: %d %s", resp.StatusCode, raw)
	}
	var authStart struct {
		Data struct {
			Token   string         `json:"transaction_token"`
			Options map[string]any `json:"options"`
		} `json:"data"`
	}
	_ = json.Unmarshal(raw, &authStart)
	if authStart.Data.Options["userVerification"] != "required" {
		t.Fatalf("authenticate/start 必须声明 userVerification=required，实际=%v", authStart.Data.Options["userVerification"])
	}

	signAssertion := func(txToken, ch string, flags byte, signCount uint32) (int, []byte) {
		cdGetRaw, _ := json.Marshal(map[string]string{
			"type":      "webauthn.get",
			"challenge": ch,
			"origin":    env.ts.URL,
		})
		rpHash := sha256.Sum256([]byte(rpID))
		ad := make([]byte, 37)
		copy(ad[:32], rpHash[:])
		ad[32] = flags
		binary.BigEndian.PutUint32(ad[33:37], signCount)
		cHash := sha256.Sum256(cdGetRaw)
		digest := sha256.Sum256(append(append([]byte{}, ad...), cHash[:]...))
		sig, _ := ecdsa.SignASN1(rand.Reader, priv, digest[:])
		body, _ := json.Marshal(map[string]any{
			"transaction_token": txToken,
			"credential": map[string]any{
				"id": credIDB64,
				"response": map[string]any{
					"clientDataJSON":    base64.RawURLEncoding.EncodeToString(cdGetRaw),
					"authenticatorData": base64.RawURLEncoding.EncodeToString(ad),
					"signature":         base64.RawURLEncoding.EncodeToString(sig),
				},
			},
		})
		r, b := env.doRaw(t, http.MethodPost, "/api/v1/mfa/passkey/authenticate/finish", body, "application/json", nil)
		return r.StatusCode, b
	}

	// 4. BUG-136: flags=0x01 (无 UV) 必须 401
	authCh1, _ := authStart.Data.Options["challenge"].(string)
	if code, b := signAssertion(authStart.Data.Token, authCh1, 0x01, 1); code != http.StatusUnauthorized {
		t.Fatalf("缺少 UV bit 的断言必须返回 401，实际 %d: %s", code, b)
	}

	// 5. BUG-118: 合法 flags=0x05, signCount=1 登录成功
	resp, raw = env.doRaw(t, http.MethodPost, "/api/v1/mfa/passkey/authenticate/start", []byte(`{"username":"admin"}`), "application/json", nil)
	_ = json.Unmarshal(raw, &authStart)
	authCh2, _ := authStart.Data.Options["challenge"].(string)
	if code, b := signAssertion(authStart.Data.Token, authCh2, 0x05, 1); code != http.StatusOK {
		t.Fatalf("标准 attestationObject 注册凭证合法断言应返回 200，实际 %d: %s", code, b)
	}

	// 6. BUG-117: signCount 归零 (1 -> 0) 必须 401
	resp, raw = env.doRaw(t, http.MethodPost, "/api/v1/mfa/passkey/authenticate/start", []byte(`{"username":"admin"}`), "application/json", nil)
	_ = json.Unmarshal(raw, &authStart)
	authCh3, _ := authStart.Data.Options["challenge"].(string)
	if code, b := signAssertion(authStart.Data.Token, authCh3, 0x05, 0); code != http.StatusUnauthorized {
		t.Fatalf("signCount 归零 (1->0) 必须返回 401，实际 %d: %s", code, b)
	}
}

// BUG-173 & BUG-174 & BUG-175: 通知测试畸形 JSON 400、全部被分类过滤不假成功、模板测试严禁回退不匹配渠道。
func TestBug173_174_175_NotificationTestAndTemplateCategoryFiltering(t *testing.T) {
	env := newGroup1Env(t)

	webhookHits := 0
	mockWH := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		webhookHits++
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"wh-1"}`))
	}))
	defer mockWH.Close()

	// 配置仅接收「资源下载」分类的 webhook
	_ = env.db.SetConfig(context.Background(), "Notifications", []any{
		map[string]any{
			"name":    "dl-webhook",
			"type":    "webhook",
			"enabled": true,
			"switchs": []any{"资源下载"},
			"config": map[string]any{
				"url": mockWH.URL,
			},
		},
	})
	env.notifier.ReplaceAllWithMeta([]notify.ChannelRegistration{
		{
			Driver: notify.NewAppPushClient(notify.AppPushConfig{
				Name:                "dl-webhook",
				Provider:            notify.AppPushProviderWebhook,
				ServerURL:           mockWH.URL,
				AllowPrivateNetwork: true,
				HTTPClient:          mockWH.Client(),
			}),
			Type:     "webhook",
			Switches: []string{"资源下载"},
		},
	}, nil)

	// BUG-174: 畸形 JSON 必须返回 400 且绝不触发发送
	resp, raw := env.doRaw(t, http.MethodPost, "/api/v1/system/notification/test", []byte(`{"title": broken`), "application/json", env.authHeader())
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("畸形 JSON 应返回 400，实际 %d: %s", resp.StatusCode, raw)
	}
	if webhookHits != 0 {
		t.Fatalf("畸形 JSON 不得触发真实通知发送，实际 hits=%d", webhookHits)
	}

	// BUG-173: 指定不匹配分类导致全部目标被过滤时，不得返回 success=true
	resp, raw = env.doRaw(t, http.MethodPost, "/api/v1/system/notification/test",
		[]byte(`{"mtype":"订阅","title":"测试","text":"正文"}`), "application/json", env.authHeader())
	var testRes api.APIResponse
	_ = json.Unmarshal(raw, &testRes)
	if testRes.Success {
		t.Fatalf("全部目标被分类过滤时不应返回 success=true: %s", raw)
	}
	if webhookHits != 0 {
		t.Fatalf("被过滤渠道不应收到请求，实际 hits=%d", webhookHits)
	}

	// BUG-175: 模板测试 subscribeAdded（分类=订阅）严禁回退发送到仅支持「资源下载」的 webhook
	tplTestBody, _ := json.Marshal(map[string]any{
		"template_type":  "subscribeAdded",
		"plain_template": "{{ title }}\n已添加订阅",
		"media_kind":     "movie",
		"mode":           "plain",
	})
	resp, raw = env.doRaw(t, http.MethodPost, "/api/v1/system/notification/template/test", tplTestBody, "application/json", env.authHeader())
	var tplRes api.APIResponse
	_ = json.Unmarshal(raw, &tplRes)
	if tplRes.Success {
		t.Fatalf("模板测试渠道分类不匹配时不应回退全渠道并返回 success=true: %s", raw)
	}
	if webhookHits != 0 {
		t.Fatalf("不匹配分类的 webhook 不应收到模板测试请求，实际 hits=%d", webhookHits)
	}
}

// BUG-201: 日志导出非法 scope 必须返回 400（绝不返回 200 空文件或回退全量 ZIP）。
func TestBug201_LoggingExportInvalidScopeReturns400(t *testing.T) {
	env := newGroup1Env(t)

	for _, path := range []string{
		"/api/v1/system/logging?logfile=all.log&length=5",
		"/api/v1/system/logging/download/BT4H_INVALID_SCOPE.log",
		"/api/v1/system/logging/download/BT4H_INVALID_SCOPE.zip",
		"/api/v1/system/logging/download/BT4H_INVALID_SCOPE",
	} {
		resp, raw := env.doRaw(t, http.MethodGet, path, nil, "", env.authHeader())
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("非法 scope 导出路径 %s 应返回 400，实际 %d (bodyLen=%d)", path, resp.StatusCode, len(raw))
		}
		if ct := resp.Header.Get("Content-Type"); strings.Contains(ct, "application/zip") || strings.Contains(ct, "text/plain") {
			t.Fatalf("非法 scope %s 拒绝前不应写入下载响应头 Content-Type=%q", path, ct)
		}
	}
}

// 局部 CBOR 构造器（仅用于本文件 Passkey E2E 测试）
func buildTestAttestationB64(rpID string, credID []byte, pub *ecdsa.PublicKey) string {
	encUint := func(major byte, n uint64) []byte {
		hdr := major << 5
		switch {
		case n < 24:
			return []byte{hdr | byte(n)}
		case n <= 0xff:
			return []byte{hdr | 24, byte(n)}
		default:
			b := []byte{hdr | 25, 0, 0}
			binary.BigEndian.PutUint16(b[1:], uint16(n))
			return b
		}
	}
	encInt := func(v int64) []byte {
		if v >= 0 {
			return encUint(0, uint64(v))
		}
		return encUint(1, uint64(-1-v))
	}
	encBytes := func(b []byte) []byte { return append(encUint(2, uint64(len(b))), b...) }
	encText := func(s string) []byte { return append(encUint(3, uint64(len(s))), []byte(s)...) }
	pad32 := func(b []byte) []byte {
		out := make([]byte, 32)
		if len(b) >= 32 {
			copy(out, b[len(b)-32:])
		} else {
			copy(out[32-len(b):], b)
		}
		return out
	}

	var cose bytes.Buffer
	cose.Write(encUint(5, 5))
	cose.Write(encInt(1))
	cose.Write(encInt(2))
	cose.Write(encInt(3))
	cose.Write(encInt(-7))
	cose.Write(encInt(-1))
	cose.Write(encInt(1))
	cose.Write(encInt(-2))
	cose.Write(encBytes(pad32(pub.X.Bytes())))
	cose.Write(encInt(-3))
	cose.Write(encBytes(pad32(pub.Y.Bytes())))

	rpHash := sha256.Sum256([]byte(rpID))
	var authData bytes.Buffer
	authData.Write(rpHash[:])
	authData.WriteByte(0x45) // UP | UV | AT
	authData.Write([]byte{0, 0, 0, 0})
	authData.Write(make([]byte, 16))
	var cidLen [2]byte
	binary.BigEndian.PutUint16(cidLen[:], uint16(len(credID)))
	authData.Write(cidLen[:])
	authData.Write(credID)
	authData.Write(cose.Bytes())

	var att bytes.Buffer
	att.Write(encUint(5, 3))
	att.Write(encText("fmt"))
	att.Write(encText("none"))
	att.Write(encText("attStmt"))
	att.Write(encUint(5, 0))
	att.Write(encText("authData"))
	att.Write(encBytes(authData.Bytes()))
	return base64.RawURLEncoding.EncodeToString(att.Bytes())
}
