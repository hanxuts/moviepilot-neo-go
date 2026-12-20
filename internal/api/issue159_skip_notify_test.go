package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue159_SkipNotifyAcrossPluginHTTPAndMCP(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	defer database.Close()

	bus := eventbus.New(64)
	var (
		mu     sync.Mutex
		events []*chain.SubscribeRecord
	)
	unsub := bus.Subscribe(domain.EventSubscribeAdded, func(_ context.Context, ev domain.Event) {
		if sub, ok := ev.Payload.(*chain.SubscribeRecord); ok && sub != nil {
			cp := *sub
			mu.Lock()
			events = append(events, &cp)
			mu.Unlock()
		}
	})
	defer unsub()
	defer bus.Close()

	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:   subRepo,
		Events: bus,
	})

	// 1. pluginSubscribeAdapter.AddSubscribe 透传 SkipNotify=true 与默认 false
	pluginAdapter := &pluginSubscribeAdapter{
		db:    database,
		chain: subChain,
		repo:  subRepo,
	}
	tmdb1, tmdb2 := 925901, 925902
	resSilent, err := pluginAdapter.AddSubscribe(ctx, pluginsdk.AddSubscribeRequest{
		Title:         "插件静默影片",
		Year:          "2025",
		Type:          "电影",
		TMDBID:        &tmdb1,
		Username:      "DemoPlugin",
		SkipIntercept: true,
		SkipNotify:    true,
	})
	if err != nil || resSilent == nil || !resSilent.Success || resSilent.SubscribeID <= 0 {
		t.Fatalf("plugin AddSubscribe(SkipNotify=true) 失败: res=%+v err=%v", resSilent, err)
	}
	resNormal, err := pluginAdapter.AddSubscribe(ctx, pluginsdk.AddSubscribeRequest{
		Title:         "插件正常影片",
		Year:          "2025",
		Type:          "电影",
		TMDBID:        &tmdb2,
		Username:      "DemoPlugin",
		SkipIntercept: true,
	})
	if err != nil || resNormal == nil || !resNormal.Success || resNormal.SubscribeID <= 0 {
		t.Fatalf("plugin AddSubscribe(SkipNotify=false) 失败: res=%+v err=%v", resNormal, err)
	}

	// 2. HTTP POST /api/v1/subscribe 支持可选 skip_notify，且响应与 GET 均不泄露 skip_notify 字段
	srv := NewServer(Dependencies{
		DB:             database,
		Config:         &config.Manager{Store: database},
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	})
	adminCtx := context.WithValue(ctx, ctxKeyPrincipal, &Principal{
		Payload:     &auth.TokenPayload{Sub: 1, Username: "admin", SuperUser: true},
		User:        &db.User{ID: 1, Name: "admin", IsSuperuser: true, IsActive: true},
		AuthMethod:  "jwt",
		Interactive: true,
	})

	postSubscribe := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/subscribe", bytes.NewBufferString(body)).WithContext(adminCtx)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		srv.handleAddSubscribe(w, req)
		return w
	}

	wSilent := postSubscribe(`{"name":"接口静默影片","year":"2025","type":"电影","tmdbid":925903,"skip_notify":true}`)
	if wSilent.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/subscribe skip_notify=true 状态码错误: %d body=%s", wSilent.Code, wSilent.Body.String())
	}
	if strings.Contains(wSilent.Body.String(), "skip_notify") {
		t.Fatalf("POST 响应不应泄露 skip_notify: %s", wSilent.Body.String())
	}
	var addResp struct {
		Success bool `json:"success"`
		Data    struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(wSilent.Body.Bytes(), &addResp); err != nil || !addResp.Success || addResp.Data.ID <= 0 {
		t.Fatalf("POST 响应解析失败: err=%v body=%s", err, wSilent.Body.String())
	}

	// GET /api/v1/subscribe/{id} 不泄露 skip_notify
	getReq := httptest.NewRequest(http.MethodGet, "/api/v1/subscribe/0", nil).WithContext(adminCtx)
	getReq.SetPathValue("id", jsonNumberID(addResp.Data.ID))
	wGet := httptest.NewRecorder()
	srv.handleGetSubscribe(wGet, getReq)
	if wGet.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/subscribe/{id} 失败: %d body=%s", wGet.Code, wGet.Body.String())
	}
	if strings.Contains(wGet.Body.String(), "skip_notify") {
		t.Fatalf("GET 订阅详情不应泄露 skip_notify: %s", wGet.Body.String())
	}

	// 未传与显式 false
	wDefault := postSubscribe(`{"name":"接口默认影片","year":"2025","type":"电影","tmdbid":925904}`)
	if wDefault.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/subscribe 默认状态码错误: %d body=%s", wDefault.Code, wDefault.Body.String())
	}
	wExplicitFalse := postSubscribe(`{"name":"接口显式关闭静默","year":"2025","type":"电影","tmdbid":925905,"skip_notify":false}`)
	if wExplicitFalse.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/subscribe skip_notify=false 状态码错误: %d body=%s", wExplicitFalse.Code, wExplicitFalse.Body.String())
	}

	// 非法类型返回 400
	wInvalid := postSubscribe(`{"name":"非法参数影片","year":"2025","type":"电影","tmdbid":925906,"skip_notify":{"bad":1}}`)
	if wInvalid.Code != http.StatusBadRequest {
		t.Fatalf("非法 skip_notify 应返回 400，实际=%d body=%s", wInvalid.Code, wInvalid.Body.String())
	}

	// 3. MCP 同源建订入口透传 skip_notify
	mcpAdapter := &mcpSubscribeAdapter{deps: srv.deps}
	mcpSilentID, _, err := mcpAdapter.Add(ctx, "admin", map[string]any{
		"title":       "MCP静默影片",
		"year":        "2025",
		"type":        "电影",
		"tmdbid":      925907,
		"skip_notify": true,
	})
	if err != nil || mcpSilentID <= 0 {
		t.Fatalf("MCP Add(skip_notify=true) 失败: id=%d err=%v", mcpSilentID, err)
	}

	// 等待异步事件总线消费完成
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(events)
		mu.Unlock()
		if n >= 6 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 校验所有 6 次建订广播的 EventSubscribeAdded 载荷
	mu.Lock()
	defer mu.Unlock()
	if len(events) != 6 {
		t.Fatalf("期望收到 6 条 EventSubscribeAdded，实际=%d", len(events))
	}
	wantByName := map[string]bool{
		"插件静默影片":   true,
		"插件正常影片":   false,
		"接口静默影片":   true,
		"接口默认影片":   false,
		"接口显式关闭静默": false,
		"MCP静默影片":  true,
	}
	for _, ev := range events {
		want, ok := wantByName[ev.Name]
		if !ok {
			t.Fatalf("意外订阅事件: %+v", ev)
		}
		if ev.SkipNotify != want {
			t.Fatalf("订阅 %q 的 EventSubscribeAdded.SkipNotify=%v，期望=%v", ev.Name, ev.SkipNotify, want)
		}
	}
}

func jsonNumberID(id int64) string {
	b, _ := json.Marshal(id)
	return string(b)
}
