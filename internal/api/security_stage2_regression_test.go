package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func newStage2SecurityServer(t *testing.T, apiToken string, envOverrides map[string]string) (*Server, *db.DB, *config.BootstrapConfig, string, func()) {
	t.Helper()
	ctx := context.Background()
	tmpRoot := t.TempDir()
	cfgDir := filepath.Join(tmpRoot, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3801,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass123!",
		SecretKey:                        "stage2_sec_secret_key_0123456789abcdef0123456789abcdef",
		ResourceSecretKey:                "stage2_res_secret_key_0123456789abcdef0123456789abcdef",
		APIToken:                         apiToken,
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
	for k, v := range envOverrides {
		_ = database.SetConfig(ctx, config.EnvConfigKeyPrefix+strings.ToUpper(k), v)
	}
	authSvc := auth.NewService(boot, database, nil, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		_ = database.Close()
		t.Fatal(err)
	}
	bobHash, _ := auth.HashPassword("BobPass123!")
	_, _ = database.CreateUser(ctx, &db.User{
		Name:           "bob",
		HashedPassword: bobHash,
		IsActive:       true,
		IsSuperuser:    false,
	})

	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{Repo: subRepo})

	srv := NewServer(Dependencies{
		Config:         cfgMgr,
		DB:             database,
		Auth:           authSvc,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	})
	return srv, database, boot, tmpRoot, func() {
		notify.SetAllowedPrivateRangesResolver(nil)
		_ = database.Close()
	}
}

func loginUserTokens(t *testing.T, tsURL, username, password string) (accessTok, resourceTok string) {
	t.Helper()
	form := url.Values{"username": {username}, "password": {password}}
	resp, err := http.PostForm(tsURL+"/api/v1/login/access-token", form)
	if err != nil {
		t.Fatalf("login %s failed: %v", username, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("login %s status=%d body=%s", username, resp.StatusCode, string(raw))
	}
	var out struct {
		AccessToken   string `json:"access_token"`
		ResourceToken string `json:"resource_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode login %s failed: %v", username, err)
	}
	return out.AccessToken, out.ResourceToken
}

func TestStage2Security_StorageProtectedDirAndAncestorDeleteBlocked(t *testing.T) {
	srv, _, boot, tmpRoot, cleanup := newStage2SecurityServer(t, "stage2_api_tok", nil)
	defer cleanup()

	initPwdPath := filepath.Join(boot.ConfigDir, ".initial_admin_password")
	if err := os.WriteFile(initPwdPath, []byte("SecretInitPass!"), 0o600); err != nil {
		t.Fatal(err)
	}
	safeDir := filepath.Join(t.TempDir(), "media_ok")
	if err := os.MkdirAll(safeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	safeFile := filepath.Join(safeDir, "demo.txt")
	if err := os.WriteFile(safeFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlinkToCfg := filepath.Join(t.TempDir(), "link_cfg")
	if err := os.Symlink(boot.ConfigDir, symlinkToCfg); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	adminJWT, _ := loginUserTokens(t, ts.URL, "admin", "AdminPass123!")

	// 1. 禁止删除 ConfigDir 本身、ConfigDir 父目录（祖先目录）、软链接指向 ConfigDir 及系统目录
	for _, target := range []string{boot.ConfigDir, tmpRoot, symlinkToCfg, "/etc", "/app"} {
		body, _ := json.Marshal(map[string]any{"storage": "local", "path": target})
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/storage/delete", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+adminJWT)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("删除受保护路径 %q 应返回 403，实际=%d", target, resp.StatusCode)
		}
	}
	if _, err := os.Stat(initPwdPath); err != nil {
		t.Fatalf("ConfigDir 及其文件不应被删除: %v", err)
	}

	// 2. 禁止下载 .initial_admin_password 或 ConfigDir 下任意文件
	reqDL, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/storage/download?path="+url.QueryEscape(initPwdPath), nil)
	reqDL.Header.Set("Authorization", "Bearer "+adminJWT)
	respDL, err := http.DefaultClient.Do(reqDL)
	if err != nil {
		t.Fatal(err)
	}
	respDL.Body.Close()
	if respDL.StatusCode != http.StatusForbidden {
		t.Fatalf("下载 .initial_admin_password 应返回 403，实际=%d", respDL.StatusCode)
	}

	// 3. 非受保护业务目录允许正常删除
	okBody, _ := json.Marshal(map[string]any{"storage": "local", "path": safeFile})
	reqOK, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/storage/delete", bytes.NewReader(okBody))
	reqOK.Header.Set("Authorization", "Bearer "+adminJWT)
	reqOK.Header.Set("Content-Type", "application/json")
	respOK, err := http.DefaultClient.Do(reqOK)
	if err != nil {
		t.Fatal(err)
	}
	respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("合法媒体文件删除应返回 200，实际=%d", respOK.StatusCode)
	}
}

func TestStage2Security_SubscribeIDORAndUsernameGuard(t *testing.T) {
	srv, _, _, _, cleanup := newStage2SecurityServer(t, "stage2_api_tok", nil)
	defer cleanup()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	adminJWT, _ := loginUserTokens(t, ts.URL, "admin", "AdminPass123!")
	bobJWT, _ := loginUserTokens(t, ts.URL, "bob", "BobPass123!")

	// 1. 管理员与普通用户各建一条订阅
	adminSubID, err := srv.deps.SubscribeRepo.CreateSubscribe(context.Background(), &chain.SubscribeRecord{
		Name:     "Admin Show",
		Type:     domain.MediaTypeTV,
		Season:   1,
		TMDBID:   1001,
		State:    "R",
		Username: "admin",
	})
	if err != nil || adminSubID <= 0 {
		t.Fatalf("seed admin subscribe failed: id=%d err=%v", adminSubID, err)
	}
	bobSubID, err := srv.deps.SubscribeRepo.CreateSubscribe(context.Background(), &chain.SubscribeRecord{
		Name:     "Bob Show",
		Type:     domain.MediaTypeTV,
		Season:   1,
		TMDBID:   1002,
		State:    "R",
		Username: "bob",
	})
	if err != nil || bobSubID <= 0 {
		t.Fatalf("seed bob subscribe failed: id=%d err=%v", bobSubID, err)
	}

	doReq := func(method, path, jwt string, payload any) *http.Response {
		var body io.Reader
		if payload != nil {
			b, _ := json.Marshal(payload)
			body = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, ts.URL+path, body)
		req.Header.Set("Authorization", "Bearer "+jwt)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, rerr := http.DefaultClient.Do(req)
		if rerr != nil {
			t.Fatal(rerr)
		}
		return resp
	}

	// 2. bob 越权修改/暂停/删除 admin 订阅均应 403
	resp := doReq(http.MethodPut, "/api/v1/subscribe", bobJWT, map[string]any{"id": adminSubID, "name": "Hacked", "username": "bob"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("普通用户修改管理员订阅应返回 403，实际=%d", resp.StatusCode)
	}

	resp = doReq(http.MethodPut, "/api/v1/subscribe/status/"+strconv.FormatInt(adminSubID, 10)+"?state=S", bobJWT, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("普通用户切换管理员订阅状态应返回 403，实际=%d", resp.StatusCode)
	}

	resp = doReq(http.MethodDelete, "/api/v1/subscribe/"+strconv.FormatInt(adminSubID, 10), bobJWT, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("普通用户删除管理员订阅应返回 403，实际=%d", resp.StatusCode)
	}

	// 3. bob 修改自己的订阅时不能篡改 username 为 admin
	resp = doReq(http.MethodPut, "/api/v1/subscribe", bobJWT, map[string]any{"id": bobSubID, "name": "Bob Show V2", "username": "admin"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("普通用户修改本人订阅应返回 200，实际=%d", resp.StatusCode)
	}
	gotBob, err := srv.deps.SubscribeRepo.GetSubscribe(context.Background(), bobSubID)
	if err != nil || gotBob == nil || gotBob.Username != "bob" || gotBob.Name != "Bob Show V2" {
		t.Fatalf("普通用户不应能篡改 username: got=%+v err=%v", gotBob, err)
	}

	// 4. bob 可暂停和删除自己的订阅，admin 可操作任意订阅
	resp = doReq(http.MethodPut, "/api/v1/subscribe/status/"+strconv.FormatInt(bobSubID, 10)+"?state=S", bobJWT, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("普通用户切换本人订阅状态应返回 200，实际=%d", resp.StatusCode)
	}
	resp = doReq(http.MethodDelete, "/api/v1/subscribe/"+strconv.FormatInt(bobSubID, 10), bobJWT, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("普通用户删除本人订阅应返回 200，实际=%d", resp.StatusCode)
	}
	resp = doReq(http.MethodDelete, "/api/v1/subscribe/"+strconv.FormatInt(adminSubID, 10), adminJWT, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("管理员删除订阅应返回 200，实际=%d", resp.StatusCode)
	}
}

type stage2RoundTripFunc func(*http.Request) (*http.Response, error)

func (f stage2RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestStage2Security_ImageProxyProxySSRFAndSVGBlocked(t *testing.T) {
	srv, _, _, _, cleanup := newStage2SecurityServer(t, "stage2_api_tok", map[string]string{
		"PROXY_HOST":             "http://127.0.0.1:7890",
		"SECURITY_IMAGE_DOMAINS": "image.tmdb.org",
	})
	defer cleanup()

	// 1. 启用 PROXY_HOST 时 getImageProxyClient 必须具备 CheckRedirect 并阻断回环/IMDS/非白名单跳转
	cli := srv.getImageProxyClient(context.Background())
	if cli == nil || cli.CheckRedirect == nil {
		t.Fatalf("启用 PROXY_HOST 时图片代理客户端必须设置 CheckRedirect")
	}
	for _, badRedirect := range []string{
		"http://127.0.0.1:8080/internal.png",
		"http://169.254.169.254/latest/meta-data/",
		"https://evil.example.com/x.png",
	} {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, badRedirect, nil)
		if err := cli.CheckRedirect(req, []*http.Request{req}); err == nil {
			t.Fatalf("代理图片客户端 CheckRedirect 应拦截 %q", badRedirect)
		}
	}

	// 2. handleSystemImageProxy 拒绝 image/svg+xml，且对正常 PNG 强制加 CSP sandbox + nosniff
	mockTransport := stage2RoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, ".svg") {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"image/svg+xml"}},
				Body:       io.NopCloser(strings.NewReader(`<svg onload="alert(1)"></svg>`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"image/png"}},
			Body:       io.NopCloser(bytes.NewReader([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 1, 2, 3})),
		}, nil
	})
	srvNoProxy, _, _, _, cleanup2 := newStage2SecurityServer(t, "stage2_api_tok", map[string]string{
		"IMAGE_PROXY_ALLOWED_PRIVATE_RANGES": "198.18.0.0/16",
	})
	defer cleanup2()
	srvNoProxy.imgProxyClient = &http.Client{Transport: mockTransport}
	ts := httptest.NewServer(srvNoProxy.Handler())
	defer ts.Close()
	adminJWT2, _ := loginUserTokens(t, ts.URL, "admin", "AdminPass123!")

	reqSVG, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/system/img/0?imgurl="+url.QueryEscape("https://198.18.0.20/xss.svg"), nil)
	reqSVG.Header.Set("Authorization", "Bearer "+adminJWT2)
	respSVG, err := http.DefaultClient.Do(reqSVG)
	if err != nil {
		t.Fatal(err)
	}
	respSVG.Body.Close()
	if respSVG.StatusCode != http.StatusBadGateway {
		t.Fatalf("图片代理应拒绝 image/svg+xml 返回 502，实际=%d", respSVG.StatusCode)
	}

	reqPNG, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/system/img/0?imgurl="+url.QueryEscape("https://198.18.0.20/ok.png"), nil)
	reqPNG.Header.Set("Authorization", "Bearer "+adminJWT2)
	respPNG, err := http.DefaultClient.Do(reqPNG)
	if err != nil {
		t.Fatal(err)
	}
	respPNG.Body.Close()
	if respPNG.StatusCode != http.StatusOK {
		t.Fatalf("正常 PNG 图片代理失败: status=%d", respPNG.StatusCode)
	}
	if respPNG.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("图片代理缺少 nosniff 头")
	}
	if !strings.Contains(respPNG.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("图片代理缺少 CSP sandbox 头: %q", respPNG.Header.Get("Content-Security-Policy"))
	}
}

func TestStage2Security_NetTestSSRFAndCORSAndSettingsAndCloud139Phone(t *testing.T) {
	srv, _, _, _, cleanup := newStage2SecurityServer(t, "stage2_api_tok", map[string]string{
		"CORS_ALLOW_ORIGINS": "https://allowed.example.com",
		"TMDB_API_KEY":       "tmdb_super_secret_key_xyz",
	})
	defer cleanup()

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	adminJWT, _ := loginUserTokens(t, ts.URL, "admin", "AdminPass123!")

	// 1. nettest 阻断未配置的内网/回环/IMDS SSRF
	for _, target := range []string{
		"http://127.0.0.1:1/admin",
		"http://10.0.0.1/internal",
		"http://169.254.169.254/latest/meta-data/",
	} {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/system/nettest?url="+url.QueryEscape(target), nil)
		req.Header.Set("Authorization", "Bearer "+adminJWT)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(raw), `"success":false`) {
			t.Fatalf("nettest 应阻断 SSRF 目标 %q，实际=%s", target, string(raw))
		}
	}

	// 2. 插件 NetFetch 阻断回环/私网/IMDS
	nf := &pluginNetFetchAdapter{}
	for _, bad := range []string{"http://127.0.0.1:80/", "http://10.1.2.3/", "http://169.254.169.254/"} {
		if _, err := nf.NetFetch(context.Background(), pluginsdk.NetFetchRequest{URL: bad}); err == nil {
			t.Fatalf("pluginNetFetchAdapter.NetFetch 应拦截 %q", bad)
		}
	}

	// 3. CORS 拒绝未知 Origin、放行同源与 CORS_ALLOW_ORIGINS 白名单
	reqEvil, _ := http.NewRequest(http.MethodOptions, ts.URL+"/api/v1/system/env", nil)
	reqEvil.Header.Set("Origin", "https://evil.attacker.com")
	respEvil, err := http.DefaultClient.Do(reqEvil)
	if err != nil {
		t.Fatal(err)
	}
	respEvil.Body.Close()
	if respEvil.StatusCode != http.StatusForbidden || respEvil.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("未知 Origin OPTIONS 应被拒且无 ACAO，status=%d acao=%q", respEvil.StatusCode, respEvil.Header.Get("Access-Control-Allow-Origin"))
	}

	reqAllowed, _ := http.NewRequest(http.MethodOptions, ts.URL+"/api/v1/system/env", nil)
	reqAllowed.Header.Set("Origin", "https://allowed.example.com")
	respAllowed, err := http.DefaultClient.Do(reqAllowed)
	if err != nil {
		t.Fatal(err)
	}
	respAllowed.Body.Close()
	if respAllowed.StatusCode != http.StatusNoContent || respAllowed.Header.Get("Access-Control-Allow-Origin") != "https://allowed.example.com" {
		t.Fatalf("白名单 Origin 应放行，status=%d acao=%q", respAllowed.StatusCode, respAllowed.Header.Get("Access-Control-Allow-Origin"))
	}

	reqSame, _ := http.NewRequest(http.MethodOptions, ts.URL+"/api/v1/system/env", nil)
	reqSame.Header.Set("Origin", ts.URL)
	respSame, err := http.DefaultClient.Do(reqSame)
	if err != nil {
		t.Fatal(err)
	}
	respSame.Body.Close()
	if respSame.StatusCode != http.StatusNoContent || respSame.Header.Get("Access-Control-Allow-Origin") != ts.URL {
		t.Fatalf("同源 Origin 应放行，status=%d acao=%q", respSame.StatusCode, respSame.Header.Get("Access-Control-Allow-Origin"))
	}

	// 4. AppPushCredentials 拦截大小写无关
	reqAppPush, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/system/setting/apppushcredentials", nil)
	reqAppPush.Header.Set("Authorization", "Bearer "+adminJWT)
	respAppPush, err := http.DefaultClient.Do(reqAppPush)
	if err != nil {
		t.Fatal(err)
	}
	respAppPush.Body.Close()
	if respAppPush.StatusCode != http.StatusForbidden {
		t.Fatalf("小写 apppushcredentials 也应返回 403，实际=%d", respAppPush.StatusCode)
	}

}
