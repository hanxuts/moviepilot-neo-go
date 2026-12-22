package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type captureSubInterceptHook struct {
	lastPayload map[string]any
}

func (h *captureSubInterceptHook) InvokeAuthIntercept(_ context.Context, _ string, _ bool, _ string, _ map[string]any) domain.HookDecision {
	return domain.HookDecision{Allow: true}
}

func (h *captureSubInterceptHook) InvokeSubscribeIntercept(_ context.Context, _ string, isSuper bool, payload map[string]any) domain.HookDecision {
	if isSuper {
		return domain.HookDecision{Allow: true}
	}
	h.lastPayload = payload
	return domain.HookDecision{
		Allow:  false,
		Reason: "已提交订阅审批，等待管理员审核",
		ModifiedPayload: map[string]any{
			"pending_approval": true,
			"source_plugin":    "Emby用户管理",
			"request_id":       "req-9988",
		},
	}
}

func TestSubscribeApprovalPosterPayload_And_TGPluginCallback_And_ApproverCheck(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "sub_approval_secret_001",
		ResourceSecretKey:                "sub_approval_res_001",
		APIToken:                         "sub_approval_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	normalHash, _ := auth.HashPassword("NestPass@2026!")
	normalUser, err := database.CreateUser(ctx, &db.User{
		Name:           "Nest",
		HashedPassword: normalHash,
		IsActive:       true,
		IsSuperuser:    false,
	})
	if err != nil {
		t.Fatal(err)
	}
	pwdVer := auth.ComputePasswordFingerprint(boot.SecretKey, normalUser.HashedPassword)
	normalJWT, err := authSvc.CreateToken(normalUser.ID, normalUser.Name, false, 2, auth.PurposeAuthentication, pwdVer, time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	hook := &captureSubInterceptHook{}
	bus := eventbus.New(16)
	defer bus.Close()
	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:        subRepo,
		PluginHooks: hook,
	})

	srv := api.NewServer(api.Dependencies{
		Config:         cfgMgr,
		DB:             database,
		Logs:           logMgr,
		Auth:           authSvc,
		Bus:            bus,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	})

	// 1. 普通用户提交电影订阅（带相对路径 poster、overview、vote）
	//    -> subscribe.intercept 必须收到规范化完整 TMDB 海报 URL 与评分/简介；
	//    -> 接口返回 200 且 data.pending_approval == true。
	reqBody := `{"name":"复仇者联盟5","year":"2026","type":"电影","tmdbid":1003596,"poster":"/avengers5.jpg","backdrop":"/avengers5_bg.jpg","vote":8.6,"description":"多元宇宙决战"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/subscribe/", bytes.NewBufferString(reqBody))
	req.Header.Set("Authorization", "Bearer "+normalJWT)
	req.Header.Set("Content-Type", "application/json")
	rw := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rw, req)
	if rw.Code != http.StatusOK {
		t.Fatalf("审批拦截应返回 200，实际=%d body=%s", rw.Code, rw.Body.String())
	}

	var resp struct {
		Success bool           `json:"success"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rw.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Success {
		t.Fatalf("审批拦截响应 success 应为 false，避免误判已建订阅")
	}
	if resp.Data["pending_approval"] != true || resp.Data["request_id"] != "req-9988" || resp.Data["title"] != "复仇者联盟5" {
		t.Fatalf("响应缺少结构化审批字段: %+v", resp)
	}
	if gotPoster, _ := hook.lastPayload["poster"].(string); gotPoster != "https://image.tmdb.org/t/p/w500/avengers5.jpg" {
		t.Fatalf("subscribe.intercept 未规范化海报 URL，实际=%q", gotPoster)
	}
	if gotOverview, _ := hook.lastPayload["overview"].(string); gotOverview != "多元宇宙决战" {
		t.Fatalf("subscribe.intercept 未透传简介，实际=%q", gotOverview)
	}
	if gotVote, _ := hook.lastPayload["vote"].(float64); gotVote != 8.6 {
		t.Fatalf("subscribe.intercept 未透传评分，实际=%v", gotVote)
	}

	// 2. 验证 Telegram [PLUGIN]EmbyUserManager|sub_approve:req-9988 回调解析出 plugin_id/text/original_message_id/original_chat_id 且只发布一次
	var eventCount atomic.Int32
	gotCh := make(chan map[string]any, 4)
	unsub := bus.Subscribe(domain.EventMessageAction, func(_ context.Context, ev domain.Event) {
		eventCount.Add(1)
		if m, ok := ev.Payload.(map[string]any); ok {
			gotCh <- m
		}
	})
	defer unsub()

	tgHandler := api.NewTelegramBotHandler(api.TelegramBotDeps{
		DB:  database,
		Bus: bus,
	})
	cbResp, err := tgHandler.OnCallback(ctx, &notify.TelegramCallbackQuery{
		ID:   "cb-approval-1",
		Data: "[PLUGIN]EmbyUserManager|sub_approve:req-9988",
		From: notify.TelegramUser{ID: 88001, Username: "boss"},
		Message: &notify.TelegramMessage{
			MessageID: 54820,
			Chat:      notify.TelegramChat{ID: 88001, Type: "private"},
		},
	})
	if err != nil || cbResp == nil {
		t.Fatalf("TG 插件回调执行失败: resp=%+v err=%v", cbResp, err)
	}
	select {
	case evPayload := <-gotCh:
		if evPayload["plugin_id"] != "EmbyUserManager" {
			t.Fatalf("未解析 plugin_id，实际=%v", evPayload["plugin_id"])
		}
		if evPayload["text"] != "sub_approve:req-9988" {
			t.Fatalf("未剥离 [PLUGIN] 前缀，实际 text=%v", evPayload["text"])
		}
		if evPayload["original_message_id"] != "54820" || evPayload["original_chat_id"] != "88001" {
			t.Fatalf("未补齐 original_message_id / original_chat_id: %+v", evPayload)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("EventBus 未收到 EventMessageAction")
	}
	time.Sleep(50 * time.Millisecond)
	if eventCount.Load() != 1 {
		t.Fatalf("EventMessageAction 应只发布 1 次，实际=%d", eventCount.Load())
	}

	// 3. 验证 NewPluginCapabilities.Notify.CheckTGApprover 校验 Telegram 配置管理员（含 TELEGRAM_ADMINS / TELEGRAM_CHAT_ID）
	if err := database.SetConfig(ctx, "Notifications", []map[string]any{
		{
			"name":    "通知1",
			"type":    "telegram",
			"enabled": true,
			"config": map[string]any{
				"TELEGRAM_TOKEN":   "123:abc",
				"TELEGRAM_ADMINS":  "88001",
				"TELEGRAM_CHAT_ID": "88001",
				"TELEGRAM_USERS":   "88001",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	caps := api.NewPluginCapabilities(database, logMgr, bus, nil, nil, subChain, subRepo, nil)
	okAuth, err := caps.Notify.CheckTGApprover(ctx, pluginsdk.CheckTGApproverRequest{
		UserID:   "88001",
		Username: "boss",
		Source:   "通知1",
	})
	if err != nil || !okAuth {
		t.Fatalf("已配置 TELEGRAM_ADMINS 应通过审批校验，实际 ok=%v err=%v", okAuth, err)
	}
	okOther, err := caps.Notify.CheckTGApprover(ctx, pluginsdk.CheckTGApproverRequest{
		UserID:   "99999",
		Username: "stranger",
		Source:   "通知1",
	})
	if err != nil || okOther {
		t.Fatalf("陌生用户严禁通过 TG 审批校验，实际 ok=%v err=%v", okOther, err)
	}

	// 3b. 验证审批通过（ExistOK: true, SkipIntercept: true）在订阅已存在时幂等返回真实 SubscribeID > 0，且普通用户再点已有订阅直接报已存在不发新审批
	tmdbID := 1003596
	firstAdd, err := caps.Subscribes.AddSubscribe(ctx, pluginsdk.AddSubscribeRequest{
		Title:         "复仇者联盟5",
		Year:          "2026",
		Type:          "电影",
		TMDBID:        &tmdbID,
		Username:      "Nest",
		ExistOK:       true,
		SkipIntercept: true,
	})
	if err != nil || !firstAdd.Success || firstAdd.SubscribeID <= 0 {
		t.Fatalf("首次审批提交订阅应成功: res=%+v err=%v", firstAdd, err)
	}
	dupAdd, err := caps.Subscribes.AddSubscribe(ctx, pluginsdk.AddSubscribeRequest{
		Title:         "复仇者联盟5",
		Year:          "2026",
		Type:          "电影",
		TMDBID:        &tmdbID,
		Username:      "Nest",
		ExistOK:       true,
		SkipIntercept: true,
	})
	if err != nil || !dupAdd.Success || dupAdd.SubscribeID != firstAdd.SubscribeID {
		t.Fatalf("已有同订阅时 ExistOK:true 应幂等返回已有 SubscribeID=%d，实际 res=%+v err=%v", firstAdd.SubscribeID, dupAdd, err)
	}
	// 普通用户再次提交已存在的订阅 -> 直接报已存在，不再触发审批 Hook
	hook.lastPayload = nil
	dupReq := httptest.NewRequest(http.MethodPost, "/api/v1/subscribe/", bytes.NewBufferString(reqBody))
	dupReq.Header.Set("Authorization", "Bearer "+normalJWT)
	dupReq.Header.Set("Content-Type", "application/json")
	dupRW := httptest.NewRecorder()
	srv.Handler().ServeHTTP(dupRW, dupReq)
	if !strings.Contains(dupRW.Body.String(), "已存在") || hook.lastPayload != nil {
		t.Fatalf("已有订阅不应再次触发审批拦截，实际 body=%s hook=%v", dupRW.Body.String(), hook.lastPayload)
	}

	// 4. 验证 TelegramClient.Edit 在编辑带海报 sendPhoto 消息遇 "there is no text in the message to edit" 时自动降级 editMessageCaption
	var captionEdited atomic.Bool
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/editMessageText"):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: there is no text in the message to edit"}`))
		case strings.HasSuffix(r.URL.Path, "/editMessageCaption"):
			captionEdited.Store(true)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":54820}}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	defer tgSrv.Close()

	tgCli := notify.NewTelegramClient(notify.TelegramConfig{
		Name:               "通知1",
		BotToken:           "123:test",
		DefaultChatID:      "88001",
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: false,
	})
	if err := tgCli.Edit(ctx, domain.NotificationMessage{
		Channel:   "telegram",
		UserID:    "88001",
		MessageID: "54820",
		Title:     "🔔 新订阅审批",
		Text:      "✅ 已通过并提交 MoviePilot",
		ForcePlain: true,
	}); err != nil {
		t.Fatalf("带海报消息降级 editMessageCaption 不应报错，实际=%v", err)
	}
	if !captionEdited.Load() {
		t.Fatalf("期望调用 editMessageCaption 原地更新带图审批卡片")
	}

	// 5. P1-3 回归：群聊场景（负 CHAT_ID + TELEGRAM_USERS 无 ADMINS）严禁普通群友越权审批；大整数 float64 ID 严禁科学计数法失配；IsAdminUser(nil) 严格 Fail-Closed
	if err := database.SetConfig(ctx, "Notifications", []map[string]any{
		{
			"name":    "群聊渠道",
			"type":    "telegram",
			"enabled": true,
			"config": map[string]any{
				"TELEGRAM_TOKEN":   "123:group",
				"TELEGRAM_CHAT_ID": "-1001234567890",
				"TELEGRAM_USERS":   "777777777",
			},
		},
		{
			"name":    "数字ID渠道",
			"type":    "telegram",
			"enabled": true,
			"config": map[string]any{
				"TELEGRAM_TOKEN":   "123:num",
				"TELEGRAM_ADMINS":  float64(880010000),
				"TELEGRAM_CHAT_ID": float64(-1009999999999),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if okGroupUser, err := caps.Notify.CheckTGApprover(ctx, pluginsdk.CheckTGApproverRequest{
		UserID: "777777777",
		Source: "群聊渠道",
	}); err != nil || okGroupUser {
		t.Fatalf("群聊场景未配置 TELEGRAM_ADMINS 时 TELEGRAM_USERS 严禁越权审批，实际 ok=%v err=%v", okGroupUser, err)
	}
	if okFloatAdmin, err := caps.Notify.CheckTGApprover(ctx, pluginsdk.CheckTGApproverRequest{
		UserID: "880010000",
		Source: "数字ID渠道",
	}); err != nil || !okFloatAdmin {
		t.Fatalf("大整数数字型 TELEGRAM_ADMINS(880010000) 应准确匹配，实际 ok=%v err=%v", okFloatAdmin, err)
	}
	if tgCli.IsAdminUser(nil) {
		t.Fatalf("TelegramClient.IsAdminUser(nil) 必须 Fail-Closed 返回 false")
	}
	groupCli := notify.NewTelegramClient(notify.TelegramConfig{
		Name:           "群聊渠道",
		BotToken:       "123:group",
		DefaultChatID:  "-1001234567890",
		AllowedUserIDs: []string{"777777777"},
	})
	if groupCli.IsAdminUser(&notify.TelegramUser{ID: 777777777}) {
		t.Fatalf("群聊渠道未设管理员时，普通 AllowedUsers 成员严禁被 IsAdminUser 放行")
	}

	// 6. P1-4 回归：含大量 Emoji 的超长 HTML 消息降级 editMessageCaption 严格 <= 1024 UTF-16 code units 且 HTML 标签闭合
	var lastCaption string
	emojiTGSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch {
		case strings.HasSuffix(r.URL.Path, "/editMessageText"):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: there is no text in the message to edit"}`))
		case strings.HasSuffix(r.URL.Path, "/editMessageCaption"):
			capStr, _ := body["caption"].(string)
			u16Len := len(utf16.Encode([]rune(capStr)))
			if u16Len > 1024 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: message caption is too long"}`))
				return
			}
			lastCaption = capStr
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":54821}}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		}
	}))
	defer emojiTGSrv.Close()

	emojiTGCli := notify.NewTelegramClient(notify.TelegramConfig{
		Name:               "通知Emoji",
		BotToken:           "123:emoji",
		DefaultChatID:      "88001",
		APIBaseURL:         emojiTGSrv.URL,
		RichMessageEnabled: false,
	})
	longEmojiBody := strings.Repeat("🎬", 20) + strings.Repeat("影", 1005)
	if err := emojiTGCli.Edit(ctx, domain.NotificationMessage{
		Channel:    "telegram",
		UserID:     "88001",
		MessageID:  "54821",
		Title:      "🔔 审批卡片",
		Text:       longEmojiBody,
		ForcePlain: true,
	}); err != nil {
		t.Fatalf("含 20 个 Emoji 超长 caption 编辑应按 UTF-16 安全截断并成功，实际 err=%v", err)
	}
	if gotU16 := len(utf16.Encode([]rune(lastCaption))); gotU16 == 0 || gotU16 > 1024 {
		t.Fatalf("editMessageCaption 发出的 UTF-16 长度非法: %d", gotU16)
	}
}
