package mcp

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type batchH02CaptureSubscribeBackend struct {
	*stubSubscribeBackend
	mu               sync.Mutex
	lastHasPrincipal bool
	lastIsAdmin      bool
	lastUsername     string
}

func (b *batchH02CaptureSubscribeBackend) Add(ctx context.Context, username string, args map[string]any) (int64, string, error) {
	b.mu.Lock()
	p, ok := PrincipalFromContext(ctx)
	b.lastHasPrincipal = ok
	if ok && p != nil {
		b.lastIsAdmin = p.IsAdmin
	} else {
		b.lastIsAdmin = false
	}
	b.lastUsername = username
	b.mu.Unlock()
	return b.stubSubscribeBackend.Add(ctx, username, args)
}

type batchH02MediaBackend struct {
	mu                  sync.Mutex
	lastRecognizeSource string
	zeroHitRecognize    bool
}

func (b *batchH02MediaBackend) Search(_ context.Context, title, _ string) (*domain.ParsedMedia, []domain.MediaInfo, error) {
	return &domain.ParsedMedia{Title: title, Type: domain.MediaTypeMovie}, []domain.MediaInfo{}, nil
}

func (b *batchH02MediaBackend) Recognize(_ context.Context, title, _, source string) (*domain.ParsedMedia, *domain.MediaInfo, error) {
	b.mu.Lock()
	b.lastRecognizeSource = source
	zeroHit := b.zeroHitRecognize
	b.mu.Unlock()
	meta := &domain.ParsedMedia{Title: title, Type: domain.MediaTypeMovie}
	if zeroHit {
		return meta, nil, nil
	}
	return meta, &domain.MediaInfo{Title: title, Source: source, DoubanID: "26300001"}, nil
}

func (b *batchH02MediaBackend) Exists(_ context.Context, _ string, _ int, _ domain.MediaType, _ *int, _ string) (*MediaExistResult, error) {
	return &MediaExistResult{Exists: false, Recognized: false}, nil
}

type batchH02LogsBackend struct {
	mu        sync.Mutex
	lastLevel string
}

func (b *batchH02LogsBackend) Query(_ context.Context, params domain.LogQueryParams) (*LogQueryResult, error) {
	b.mu.Lock()
	b.lastLevel = params.Level
	b.mu.Unlock()
	return &LogQueryResult{Items: []domain.LogRecord{}}, nil
}

// TestBatchH02_Loop7_02_SubscribeAddPassesPrincipalToBackend 验证 LOOP7-02：
// MCP tools/call subscribe_add 必须把真实认证主体 Principal 注入 context，严禁丢失 IsAdmin。
func TestBatchH02_Loop7_02_SubscribeAddPassesPrincipalToBackend(t *testing.T) {
	sub := &batchH02CaptureSubscribeBackend{stubSubscribeBackend: newStubSubscribeBackend()}
	ks := NewMemoryKeyStore()
	now := time.Now().UTC()
	future := now.Add(24 * time.Hour)
	kid, pref, plain, hash, err := GeneratePersonalKey()
	if err != nil {
		t.Fatal(err)
	}
	ks.Put(&PersonalKeyAuthRecord{
		KeyID:             kid,
		KeyHash:           hash,
		KeyPrefix:         pref,
		Name:              "alice-key",
		OwnerIdentity:     "ident-alice",
		CreatedAt:         now,
		ExpiresAt:         &future,
		UserID:            2,
		Username:          "alice",
		UserActive:        true,
		UserSuperuser:     false,
		UserOwnerIdentity: "ident-alice",
		Scopes:            []string{ScopeRead, ScopeSubscribe},
	})
	auth := NewAuthenticator(AuthConfig{
		APITokenProvider: func() string { return "fake-global-admin-token" },
		Superuser:        "admin",
		KeyStore:         ks,
	})
	srv := NewServer(auth, &Backend{Subscribe: sub})

	// 1. 普通用户 mpm_ 令牌调用 subscribe_add -> IsAdmin=false
	rec := doRPC(t, srv, "Authorization", "Bearer "+plain, "", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "subscribe_add",
			"arguments": map[string]any{"title": "测试电影", "type": "电影"},
		},
	}, "")
	if rec.Code != 200 {
		t.Fatalf("期望 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	sub.mu.Lock()
	if !sub.lastHasPrincipal || sub.lastIsAdmin || sub.lastUsername != "alice" {
		t.Fatalf("普通用户调用 subscribe_add 必须透传 IsAdmin=false, username=alice，实际 has=%v isAdmin=%v user=%q",
			sub.lastHasPrincipal, sub.lastIsAdmin, sub.lastUsername)
	}
	sub.mu.Unlock()

	// 2. 全局管理员令牌调用 subscribe_add -> IsAdmin=true
	rec = doRPC(t, srv, "Authorization", "Bearer fake-global-admin-token", "", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "subscribe_add",
			"arguments": map[string]any{"title": "管理员电影", "type": "电影"},
		},
	}, "")
	if rec.Code != 200 {
		t.Fatalf("期望 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	sub.mu.Lock()
	if !sub.lastHasPrincipal || !sub.lastIsAdmin {
		t.Fatalf("管理员调用 subscribe_add 必须透传 IsAdmin=true，实际 has=%v isAdmin=%v",
			sub.lastHasPrincipal, sub.lastIsAdmin)
	}
	sub.mu.Unlock()
}

// TestBatchH02_Loop5_05_ToolEnumValidationAndRecognizeContract 验证 LOOP5-05 MCP 工具入口契约：
// media_search/media_recognize 校验 source 与 media_type，media_recognize 透传 source 且零命中不报错，
// system_logs 严格校验 level 枚举。
func TestBatchH02_Loop5_05_ToolEnumValidationAndRecognizeContract(t *testing.T) {
	media := &batchH02MediaBackend{}
	logs := &batchH02LogsBackend{}
	auth := NewAuthenticator(AuthConfig{
		APITokenProvider: func() string { return "fake-admin-token" },
		Superuser:        "admin",
	})
	srv := NewServer(auth, &Backend{
		Media: media,
		Logs:  logs,
	})

	callTool := func(name string, args map[string]any) (rpcErrCode int, isError bool, sc map[string]any) {
		rec := doRPC(t, srv, "Authorization", "Bearer fake-admin-token", "", map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      name,
				"arguments": args,
			},
		}, "")
		var env struct {
			Result struct {
				IsError           bool           `json:"isError"`
				StructuredContent map[string]any `json:"structuredContent"`
			} `json:"result"`
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("解析响应失败: %v body=%s", err, rec.Body.String())
		}
		if env.Error != nil {
			return env.Error.Code, false, nil
		}
		return 0, env.Result.IsError, env.Result.StructuredContent
	}

	// 1. media_search 非法 source / 非法 media_type -> -32602
	if code, _, _ := callTool("media_search", map[string]any{"title": "Matrix", "source": "not_exist_src"}); code != RPCErrInvalidParams {
		t.Fatalf("media_search 非法 source 应返回 -32602，实际=%d", code)
	}
	if code, _, _ := callTool("media_search", map[string]any{"title": "Matrix", "media_type": "invalid_kind"}); code != RPCErrInvalidParams {
		t.Fatalf("media_search 非法 media_type 应返回 -32602，实际=%d", code)
	}

	// 2. media_recognize 非法 source -> -32602；合法 source -> 透传给 backend；零命中 -> isError=false & recognized=false
	if code, _, _ := callTool("media_recognize", map[string]any{"title": "Matrix", "source": "bogus_src"}); code != RPCErrInvalidParams {
		t.Fatalf("media_recognize 非法 source 应返回 -32602，实际=%d", code)
	}
	if code, isErr, sc := callTool("media_recognize", map[string]any{"title": "黑客帝国", "source": "Douban"}); code != 0 || isErr {
		t.Fatalf("media_recognize 合法 source 应成功，实际 code=%d isErr=%v", code, isErr)
	} else if sc["recognized"] != true || media.lastRecognizeSource != "douban" {
		t.Fatalf("media_recognize 必须透传归一化 source=douban，实际 source=%q sc=%+v", media.lastRecognizeSource, sc)
	}
	media.zeroHitRecognize = true
	if code, isErr, sc := callTool("media_recognize", map[string]any{"title": "UnknownMovieXYZ"}); code != 0 || isErr {
		t.Fatalf("media_recognize 零命中必须返回 isError=false，实际 code=%d isErr=%v", code, isErr)
	} else if sc["recognized"] != false {
		t.Fatalf("media_recognize 零命中应返回 recognized=false，实际 sc=%+v", sc)
	}

	// 3. system_logs 非法 level -> -32602；合法 WARNING -> 归一化 WARN
	if code, _, _ := callTool("system_logs", map[string]any{"level": "FATAL_INVALID"}); code != RPCErrInvalidParams {
		t.Fatalf("system_logs 非法 level 应返回 -32602，实际=%d", code)
	}
	if code, isErr, _ := callTool("system_logs", map[string]any{"level": "warning"}); code != 0 || isErr {
		t.Fatalf("system_logs 合法 warning 应成功，实际 code=%d isErr=%v", code, isErr)
	}
	if logs.lastLevel != "WARN" {
		t.Fatalf("system_logs warning 应归一化为 WARN，实际=%q", logs.lastLevel)
	}
}
