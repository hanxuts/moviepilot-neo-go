package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type embyLoginInterceptHook struct {
	allow       bool
	reason      string
	lastChannel string
	lastService string
}

func (h *embyLoginInterceptHook) InvokeAuthIntercept(_ context.Context, _ string, _ bool, _ string, extra map[string]any) domain.HookDecision {
	if extra != nil {
		h.lastChannel, _ = extra["channel"].(string)
		h.lastService, _ = extra["service"].(string)
	}
	return domain.HookDecision{Allow: h.allow, Reason: h.reason}
}

func (h *embyLoginInterceptHook) InvokeSubscribeIntercept(_ context.Context, _ string, _ bool, _ map[string]any) domain.HookDecision {
	return domain.HookDecision{Allow: true}
}

func TestEmbyAuxiliaryLogin_E2E_And_CreateEmbyUser_Errors(t *testing.T) {
	var failSetPassword atomic.Bool
	var failSetPolicy atomic.Bool
	var deleteCalls atomic.Int32
	var lastPasswordReq map[string]any

	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Users/AuthenticateByName":
			var body struct {
				Username string `json:"Username"`
				Pw       string `json:"Pw"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if strings.EqualFold(body.Username, "Test") && body.Pw == "Test114514" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"AccessToken":"emby-tok-1","User":{"Id":"u-test-1","Name":"Test"}}`))
				return
			}
			http.Error(w, "Invalid username or password", http.StatusUnauthorized)
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Users/New":
			var body struct {
				Name string `json:"Name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if strings.EqualFold(body.Name, "Test") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte("A user with the name 'Test' already exists."))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"Id":"u-new-99","Name":"` + body.Name + `"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Users/u-new-99/Password":
			_ = json.NewDecoder(r.Body).Decode(&lastPasswordReq)
			if failSetPassword.Load() {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte("Password does not meet complexity requirements"))
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/emby/Users/u-new-99/Policy":
			if failSetPolicy.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("policy apply failed"))
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/emby/Users/u-new-99":
			deleteCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	bus := eventbus.New(16)
	defer bus.Close()
	msMgr := mediaserver.NewManager(time.Second, bus)
	defer msMgr.Close(context.Background())

	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    "Emby",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embySrv.URL,
		APIKey:  "emby-admin-key",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	srv, database, _, _ := setupMediaServerFixesTestServer(t, msMgr, bus)
	ctx := context.Background()

	// 在 systemconfig 写入 MediaServers 供 pluginEmbyUserAdapter 解析
	if err := database.SetConfig(ctx, "MediaServers", []map[string]any{
		{
			"name":    "Emby",
			"type":    "emby",
			"enabled": true,
			"config": map[string]any{
				"host":   embySrv.URL + "/",
				"apikey": "emby-admin-key",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 1. 端到端 Emby 用户首次登录 POST /api/v1/login/access-token 成功签发普通用户 JWT
	form := url.Values{}
	form.Set("username", "test")
	form.Set("password", "Test114514")
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/login/access-token", strings.NewReader(form.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRW := httptest.NewRecorder()
	srv.Handler().ServeHTTP(loginRW, loginReq)
	if loginRW.Code != http.StatusOK {
		t.Fatalf("Emby 用户登录应返回 200，实际=%d body=%s", loginRW.Code, loginRW.Body.String())
	}
	var loginRes struct {
		AccessToken string `json:"access_token"`
		UserName    string `json:"user_name"`
		SuperUser   bool   `json:"super_user"`
	}
	if err := json.Unmarshal(loginRW.Body.Bytes(), &loginRes); err != nil {
		t.Fatal(err)
	}
	if loginRes.AccessToken == "" || loginRes.UserName != "Test" || loginRes.SuperUser {
		t.Fatalf("Emby 登录响应字段异常: %+v", loginRes)
	}

	// 2. 持该普通用户 JWT 访问 /api/v1/user/current 返回 200
	curReq := httptest.NewRequest(http.MethodGet, "/api/v1/user/current", nil)
	curReq.Header.Set("Authorization", "Bearer "+loginRes.AccessToken)
	curRW := httptest.NewRecorder()
	srv.Handler().ServeHTTP(curRW, curReq)
	if curRW.Code != http.StatusOK {
		t.Fatalf("Emby 普通用户访问 /api/v1/user/current 应返回 200，实际=%d body=%s", curRW.Code, curRW.Body.String())
	}

	// 3. 验证 CreateEmbyUser 重名 HTTP 400 返回清晰「用户名已存在」提示
	caps := api.NewPluginCapabilities(database, nil, bus, nil, msMgr, nil, nil, nil)
	dupRes, err := caps.EmbyUsers.CreateEmbyUser(ctx, pluginsdk.CreateEmbyUserRequest{
		Server:   "Emby",
		Name:     "Test",
		Password: "Test114514",
	})
	if err != nil {
		t.Fatal(err)
	}
	if dupRes.Success || !strings.Contains(dupRes.Message, "已存在") {
		t.Fatalf("重名建号应返回友好「已存在」提示，实际=%+v", dupRes)
	}

	// 4. 验证 CreateEmbyUser 设初始密码或应用策略失败时自动回滚删除新建账号，绝不遗留空密码/未受限孤儿账号
	failSetPassword.Store(true)
	pwFailRes, err := caps.EmbyUsers.CreateEmbyUser(ctx, pluginsdk.CreateEmbyUserRequest{
		Server:   "Emby",
		Name:     "FreshUser",
		Password: "weak",
	})
	if err != nil {
		t.Fatal(err)
	}
	if pwFailRes.Success || !strings.Contains(pwFailRes.Message, "设置初始密码失败") || !strings.Contains(pwFailRes.Message, "complexity") || !strings.Contains(pwFailRes.Message, "已自动回滚") {
		t.Fatalf("初始密码设置失败应显式返回错误与自动回滚提示，实际=%+v", pwFailRes)
	}
	if deleteCalls.Load() != 1 {
		t.Fatalf("初始密码设置失败后必须调用 DELETE /Users/u-new-99 回滚，实际 deleteCalls=%d", deleteCalls.Load())
	}

	failSetPassword.Store(false)
	failSetPolicy.Store(true)
	polFailRes, err := caps.EmbyUsers.CreateEmbyUser(ctx, pluginsdk.CreateEmbyUserRequest{
		Server:        "Emby",
		Name:          "FreshUserPol",
		Password:      "StrongPassword@2026",
		PolicyUpdates: map[string]any{"EnableAllFolders": false},
	})
	if err != nil {
		t.Fatal(err)
	}
	if polFailRes.Success || !strings.Contains(polFailRes.Message, "应用权限策略失败") || !strings.Contains(polFailRes.Message, "已自动回滚") {
		t.Fatalf("应用权限策略失败应显式返回错误与自动回滚提示，实际=%+v", polFailRes)
	}
	if deleteCalls.Load() != 2 {
		t.Fatalf("应用权限策略失败后必须调用 DELETE /Users/u-new-99 回滚，实际 deleteCalls=%d", deleteCalls.Load())
	}
	failSetPolicy.Store(false)

	// 5. 验证 CreateEmbyUser 正常建号且设密码成功（含 CurrentPw 字段）
	failSetPassword.Store(false)
	okRes, err := caps.EmbyUsers.CreateEmbyUser(ctx, pluginsdk.CreateEmbyUserRequest{
		Server:   "Emby",
		Name:     "FreshUser2",
		Password: "StrongPassword@2026",
	})
	if err != nil || !okRes.Success || okRes.User == nil || okRes.User.ID != "u-new-99" {
		t.Fatalf("正常创建 Emby 用户失败: res=%+v err=%v", okRes, err)
	}
	if lastPasswordReq["NewPw"] != "StrongPassword@2026" {
		t.Fatalf("设密码请求未携带 NewPw: %+v", lastPasswordReq)
	}
}

func TestEmbyAuxiliaryLogin_InterceptReturns403(t *testing.T) {
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/emby/Users/AuthenticateByName" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"AccessToken":"tok","User":{"Id":"u-blk","Name":"BlockedEmby"}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer embySrv.Close()

	bus := eventbus.New(8)
	defer bus.Close()
	msMgr := mediaserver.NewManager(time.Second, bus)
	defer msMgr.Close(context.Background())
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name: "Emby", Type: mediaserver.ServerTypeEmby, Host: embySrv.URL, APIKey: "k", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	hook := &embyLoginInterceptHook{allow: false, reason: "用户不在允许登录白名单中"}
	env := newGroup3Bug058Env(t)
	env.authSvc.SetMediaServerAuth(msMgr)
	env.authSvc.SetPluginHooks(hook)

	form := url.Values{}
	form.Set("username", "BlockedEmby")
	form.Set("password", "Pass@2026")
	req := httptest.NewRequest(http.MethodPost, "/api/v1/login/access-token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rw := httptest.NewRecorder()
	env.handler.ServeHTTP(rw, req)

	if rw.Code != http.StatusForbidden {
		t.Fatalf("auth.intercept 拦截应返回 403，实际=%d body=%s", rw.Code, rw.Body.String())
	}
	if !strings.Contains(rw.Body.String(), "用户不在允许登录白名单中") {
		t.Fatalf("响应未透传插件拒绝原因，实际=%s", rw.Body.String())
	}
	if hook.lastChannel != "Emby" || hook.lastService != "Emby" {
		t.Fatalf("Hook 未收到 Emby 上下文: channel=%q service=%q", hook.lastChannel, hook.lastService)
	}
}
