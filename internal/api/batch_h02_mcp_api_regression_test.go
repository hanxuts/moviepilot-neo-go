package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type batchH02InterceptHook struct {
	mu            sync.Mutex
	blockNonAdmin bool
	calls         atomic.Int32
	lastUsername  string
	lastIsSuper   bool
}

func (h *batchH02InterceptHook) InvokeAuthIntercept(_ context.Context, _ string, _ bool, _ string, _ map[string]any) domain.HookDecision {
	return domain.HookDecision{Allow: true}
}

func (h *batchH02InterceptHook) InvokeSubscribeIntercept(_ context.Context, username string, isSuper bool, _ map[string]any) domain.HookDecision {
	h.calls.Add(1)
	h.mu.Lock()
	h.lastUsername = username
	h.lastIsSuper = isSuper
	block := h.blockNonAdmin
	h.mu.Unlock()
	if block && !isSuper {
		return domain.HookDecision{Allow: false, Reason: "blocked_by_intercept_policy"}
	}
	return domain.HookDecision{Allow: true}
}

// TestBatchH02_Loop7_02_MCPSubscribeAddEnforcesInterceptHookForNonAdmin 验证 LOOP7-02：
// 非超管 mpm_ 令牌通过 MCP subscribe_add 创建订阅时，必须透传 isSuper=false 触发 subscribe.intercept 拦截，
// 放行后强制 skip_notify=false；超管令牌正常豁免拦截。
func TestBatchH02_Loop7_02_MCPSubscribeAddEnforcesInterceptHookForNonAdmin(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "loop7_02.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	// 准备普通用户与管理员个人 mpm_ 密钥
	ks := mcp.NewMemoryKeyStore()
	now := time.Now().UTC()
	future := now.Add(24 * time.Hour)
	userKID, userPref, userPlain, userHash, err := mcp.GeneratePersonalKey()
	if err != nil {
		t.Fatal(err)
	}
	ks.Put(&mcp.PersonalKeyAuthRecord{
		KeyID:             userKID,
		KeyHash:           userHash,
		KeyPrefix:         userPref,
		Name:              "alice-key",
		OwnerIdentity:     "ident-alice",
		CreatedAt:         now,
		ExpiresAt:         &future,
		UserID:            2,
		Username:          "alice",
		UserActive:        true,
		UserSuperuser:     false,
		UserOwnerIdentity: "ident-alice",
		Scopes:            []string{mcp.ScopeRead, mcp.ScopeSubscribe},
	})

	adminKID, adminPref, adminPlain, adminHash, err := mcp.GeneratePersonalKey()
	if err != nil {
		t.Fatal(err)
	}
	ks.Put(&mcp.PersonalKeyAuthRecord{
		KeyID:             adminKID,
		KeyHash:           adminHash,
		KeyPrefix:         adminPref,
		Name:              "admin-key",
		OwnerIdentity:     "ident-admin",
		CreatedAt:         now,
		ExpiresAt:         &future,
		UserID:            1,
		Username:          "admin",
		UserActive:        true,
		UserSuperuser:     true,
		UserOwnerIdentity: "ident-admin",
		Scopes:            mcp.AllScopes,
	})

	hook := &batchH02InterceptHook{blockNonAdmin: true}
	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:        subRepo,
		PluginHooks: hook,
	})
	deps := api.Dependencies{
		DB:             database,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	}
	mcpSrv := mcp.NewServer(
		mcp.NewAuthenticator(mcp.AuthConfig{
			APITokenProvider: func() string { return "fake-admin-api-token" },
			Superuser:        "admin",
			KeyStore:         ks,
		}),
		api.NewMCPBackend(deps),
	)

	callSubAdd := func(token string, args map[string]any) (isErr bool, rawBody string, sc map[string]any) {
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "subscribe_add",
				"arguments": args,
			},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		mcpSrv.ServeHTTP(rr, req)
		var env struct {
			Result struct {
				IsError           bool           `json:"isError"`
				StructuredContent map[string]any `json:"structuredContent"`
			} `json:"result"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &env)
		return env.Result.IsError, rr.Body.String(), env.Result.StructuredContent
	}

	// 1. 普通用户调用 subscribe_add 必须被 subscribe.intercept 拦截
	isErr, body, _ := callSubAdd(userPlain, map[string]any{
		"title":       "Blocked Movie",
		"type":        "电影",
		"tmdbid":      90001,
		"skip_notify": true,
	})
	if !isErr || !strings.Contains(body, "blocked_by_intercept_policy") {
		t.Fatalf("普通用户 MCP subscribe_add 必须触发 subscribe.intercept 拦截，实际 isErr=%v body=%s", isErr, body)
	}
	if hook.calls.Load() != 1 {
		t.Fatalf("拦截钩子应被调用 1 次，实际=%d", hook.calls.Load())
	}
	if subs, _ := subRepo.ListActiveSubscribes(ctx); len(subs) != 0 {
		t.Fatalf("被拦截后不得写入订阅记录，实际=%d", len(subs))
	}

	// 2. 无 Principal 直调后端 Add 必须 fail-closed 为 isSuper=false，同样被拦截钩子拦下
	if _, _, derr := api.NewMCPBackend(deps).Subscribe.Add(ctx, "alice", map[string]any{
		"title":  "Direct No Principal Movie",
		"type":   "电影",
		"tmdbid": 90004,
	}); derr == nil || !strings.Contains(derr.Error(), "blocked_by_intercept_policy") {
		t.Fatalf("无 Principal 直调 Subscribe.Add 必须 fail-closed 触发拦截，实际 err=%v", derr)
	}
	if hook.calls.Load() != 2 {
		t.Fatalf("无 Principal 直调应触发拦截钩子（累计 2 次），实际=%d", hook.calls.Load())
	}

	// 3. 拦截放行后，普通用户可创建订阅且归属绑定为 alice
	hook.mu.Lock()
	hook.blockNonAdmin = false
	hook.mu.Unlock()
	isErr, body, sc := callSubAdd(userPlain, map[string]any{
		"title":  "Allowed Movie",
		"type":   "电影",
		"tmdbid": 90002,
	})
	if isErr || sc["success"] != true {
		t.Fatalf("拦截放行后普通用户应添加成功，实际 isErr=%v body=%s", isErr, body)
	}
	if hook.calls.Load() != 3 {
		t.Fatalf("普通用户放行前仍须经由钩子审批（累计 3 次），实际=%d", hook.calls.Load())
	}
	subs, _ := subRepo.ListActiveSubscribes(ctx)
	if len(subs) != 1 || subs[0].Username != "alice" {
		t.Fatalf("普通用户订阅归属异常: %+v", subs)
	}

	// 4. 管理员 mpm_ 令牌调用 subscribe_add 豁免拦截（即使 blockNonAdmin=true）
	hook.mu.Lock()
	hook.blockNonAdmin = true
	hook.mu.Unlock()
	isErr, body, sc = callSubAdd(adminPlain, map[string]any{
		"title":       "Admin Movie",
		"type":        "电影",
		"tmdbid":      90003,
		"skip_notify": true,
	})
	if isErr || sc["success"] != true {
		t.Fatalf("管理员 mpm_ 令牌应豁免拦截并成功创建，实际 isErr=%v body=%s", isErr, body)
	}
	if hook.calls.Load() != 3 {
		t.Fatalf("管理员应豁免 subscribe.intercept 钩子（仍为 3 次），实际=%d", hook.calls.Load())
	}
}

// TestBatchH02_Loop5_03_SystemSettingAndStrmMappingsGuard 验证 LOOP5-03：
// 1. 5 类核心数组系统配置拒绝 null 与非对象数组，防止误覆写清空；
// 2. POST /api/v1/cloud/strm/mappings 拒绝顶层 null 与 custom_mappings:null，单改 staging_prefixes 保留已有 custom_mappings。
func TestBatchH02_Loop5_03_SystemSettingAndStrmMappingsGuard(t *testing.T) {
	srv, database, _, _, _, cleanup := newUnraidAuditAPIServer(t, nil)
	defer cleanup()
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jwt := loginAdminJWT(t, ts.URL)
	ctx := context.Background()

	doRaw := func(method, path, body string) (*http.Response, string) {
		req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+jwt)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(resp.Body)
		return resp, buf.String()
	}

	// Part 1: 5 类数组配置白名单与非 null 校验
	settingKeys := []string{"Directories", "Downloaders", "MediaServers", "Storages", "Notifications"}
	for _, key := range settingKeys {
		seed := `[{"name":"demo-item","type":"demo"}]`
		if resp, raw := doRaw(http.MethodPost, "/api/v1/system/setting/"+key, seed); resp.StatusCode != http.StatusOK {
			t.Fatalf("初始化 %s 失败: %d %s", key, resp.StatusCode, raw)
		}
		for _, badBody := range []string{`null`, `"not_array"`, `{"name":"obj"}`, `["not_object"]`, `123`} {
			resp, raw := doRaw(http.MethodPost, "/api/v1/system/setting/"+key, badBody)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("POST /system/setting/%s body=%s 应返回 400，实际=%d %s", key, badBody, resp.StatusCode, raw)
			}
		}
		// 验证原配置未被破坏
		val, found, err := database.GetConfig(ctx, key)
		if err != nil || !found {
			t.Fatalf("回查 %s 失败: found=%v err=%v", key, found, err)
		}
		arr, ok := val.([]any)
		if !ok || len(arr) != 1 {
			t.Fatalf("%s 原配置被非法请求破坏: %#v", key, val)
		}
		// 显式传空数组 [] 允许清空
		if resp, raw := doRaw(http.MethodPost, "/api/v1/system/setting/"+key, `[]`); resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /system/setting/%s 显式 [] 应允许，实际=%d %s", key, resp.StatusCode, raw)
		}
	}

	// Part 2: STRM mappings 拒绝顶层 null / 字段 null，单改 staging_prefixes 不清空 custom_mappings
	strmDir := filepath.Join(t.TempDir(), "strm_out")
	seedMapping := map[string]any{
		"staging_prefixes": []string{"/BT"},
		"custom_mappings": []map[string]any{
			{
				"id":           "custom-1",
				"name":         "Movies",
				"storage_slug": "u115",
				"cloud_dir":    "/media/Movies",
				"strm_dir":     strmDir,
				"enabled":      true,
				"auto_sync":    true,
			},
		},
	}
	seedBytes, _ := json.Marshal(seedMapping)
	if resp, raw := doRaw(http.MethodPost, "/api/v1/cloud/strm/mappings", string(seedBytes)); resp.StatusCode != http.StatusOK {
		t.Fatalf("初始化 STRM 映射失败: %d %s", resp.StatusCode, raw)
	}

	// 顶层 null / 非对象 / custom_mappings:null / staging_prefixes:null 均返回 400
	for _, badBody := range []string{`null`, `[]`, `"bad"`, `{"custom_mappings":null}`, `{"staging_prefixes":null}`} {
		resp, raw := doRaw(http.MethodPost, "/api/v1/cloud/strm/mappings", badBody)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /cloud/strm/mappings body=%s 应返回 400，实际=%d %s", badBody, resp.StatusCode, raw)
		}
	}

	// 仅更新 staging_prefixes -> 原有 custom_mappings 必须完整保留
	resp, raw := doRaw(http.MethodPost, "/api/v1/cloud/strm/mappings", `{"staging_prefixes":["/BT","/AnimeBT"]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("单改 staging_prefixes 失败: %d %s", resp.StatusCode, raw)
	}
	var saveRes struct {
		Success bool `json:"success"`
		Data    struct {
			CustomMappings  []map[string]any `json:"custom_mappings"`
			StagingPrefixes []string         `json:"staging_prefixes"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &saveRes); err != nil {
		t.Fatalf("解析响应失败: %v", err)
	}
	if !saveRes.Success || len(saveRes.Data.CustomMappings) != 1 || !sliceContains(saveRes.Data.StagingPrefixes, "/AnimeBT") {
		t.Fatalf("单改 staging_prefixes 不得清空 custom_mappings，实际=%s", raw)
	}

	// 显式传 custom_mappings: [] 才清空，且保留 staging_prefixes
	resp, raw = doRaw(http.MethodPost, "/api/v1/cloud/strm/mappings", `{"custom_mappings":[]}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("显式清空 custom_mappings 失败: %d %s", resp.StatusCode, raw)
	}
	saveRes = struct {
		Success bool `json:"success"`
		Data    struct {
			CustomMappings  []map[string]any `json:"custom_mappings"`
			StagingPrefixes []string         `json:"staging_prefixes"`
		} `json:"data"`
	}{}
	_ = json.Unmarshal([]byte(raw), &saveRes)
	if !saveRes.Success || len(saveRes.Data.CustomMappings) != 0 || !sliceContains(saveRes.Data.StagingPrefixes, "/AnimeBT") {
		t.Fatalf("显式清空 custom_mappings 后状态不符: %s", raw)
	}
}

func sliceContains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

// TestBatchH02_Loop5_04_MCPTransferQueueAndStatusReflectActiveTasks 验证 LOOP5-04：
// MCP transfer_queue 与 system_status.transfer_queue_count 真实读取 TransferChain.ActiveTasks() 并脱敏路径凭据。
func TestBatchH02_Loop5_04_MCPTransferQueueAndStatusReflectActiveTasks(t *testing.T) {
	tc := chain.NewTransferChain(chain.TransferChainDeps{})
	tc.EnqueuePendingTask("job-tv-1", chain.ActiveTransferTask{
		Key:        "job-tv-1",
		Title:      "示例剧集",
		Src:        "/downloads/Demo.Show.S01E01.mkv",
		Mode:       "copy",
		State:      "copying",
		StageLabel: "本地复制中",
		TotalBytes: 2048,
		Progress:   45.5,
		SeasonNum:  1,
	}, nil)
	tc.EnqueuePendingTask("job-mv-1", chain.ActiveTransferTask{
		Key:        "job-mv-1",
		Title:      "示例电影",
		Src:        "https://tracker.example.test/dl/movie.mkv?passkey=fake_secret_val&id=1",
		Mode:       "upload_115",
		State:      "uploading",
		TotalBytes: 4096,
		Progress:   80.0,
	}, nil)

	mcpSrv := mcp.NewServer(
		mcp.NewAuthenticator(mcp.AuthConfig{
			APITokenProvider: func() string { return "fake-admin-token" },
		}),
		api.NewMCPBackend(api.Dependencies{TransferChain: tc}),
	)

	callMCP := func(toolName string) (string, map[string]any) {
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": toolName, "arguments": map[string]any{}},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fake-admin-token")
		rr := httptest.NewRecorder()
		mcpSrv.ServeHTTP(rr, req)
		var env struct {
			Result struct {
				IsError           bool           `json:"isError"`
				StructuredContent map[string]any `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &env); err != nil {
			t.Fatalf("解析 MCP 响应失败: %v body=%s", err, rr.Body.String())
		}
		if env.Result.IsError {
			t.Fatalf("%s 不应返回 isError=true: %s", toolName, rr.Body.String())
		}
		return rr.Body.String(), env.Result.StructuredContent
	}

	rawQueue, scQueue := callMCP("transfer_queue")
	if strings.Contains(rawQueue, "fake_secret_val") {
		t.Fatalf("transfer_queue 响应不得泄漏 URL 中的敏感凭据: %s", rawQueue)
	}
	if scQueue["job_count"] != float64(2) {
		t.Fatalf("transfer_queue 应返回 2 个活跃任务组，实际=%+v raw=%s", scQueue, rawQueue)
	}

	rawStatus, scStatus := callMCP("system_status")
	if scStatus["transfer_queue_count"] != float64(2) {
		t.Fatalf("system_status.transfer_queue_count 应为 2，实际=%+v raw=%s", scStatus, rawStatus)
	}
}

// TestBatchH02_Loop5_05_MCPMediaRecognizeSearchAndLogsContract 验证 LOOP5-05：
// 1. media_recognize 保留 source（douban 不回退 TMDB）且零命中返回 isError=false, recognized=false；
// 2. media_search 指定非法 source / media_type 直接报错（不被 Recognize 吞错）；
// 3. system_logs 拒绝非法 level 枚举。
func TestBatchH02_Loop5_05_MCPMediaRecognizeSearchAndLogsContract(t *testing.T) {
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(strings.ToLower(r.URL.RawQuery), "unknownzerohit999") {
			_, _ = w.Write([]byte(`{"results":[]}`))
			return
		}
		if strings.Contains(r.URL.Path, "/movie/550") {
			_, _ = w.Write([]byte(`{"id":550,"title":"测试影片TMDB","release_date":"1999-10-15"}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"id":550,"media_type":"movie","title":"测试影片TMDB","release_date":"1999-10-15"}]}`))
	}))
	defer tmdbSrv.Close()

	doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/search") {
			if strings.Contains(strings.ToLower(r.URL.RawQuery), "unknownzerohit999") {
				_, _ = w.Write([]byte(`{"subjects":{"items":[]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"subjects":{"items":[{"target_type":"movie","target_id":"1291843","target":{"id":"1291843","title":"测试影片豆瓣","year":"1999","rating":{"value":9.1}}}]}}`))
			return
		}
		// 详情回查返回 404，保留 searchRexxar 字段即可离线验证
		w.WriteHeader(http.StatusNotFound)
	}))
	defer doubanSrv.Close()

	eng := metainfo.NewEngine(metainfo.ParseOptions{})
	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		BaseURL:       tmdbSrv.URL,
		APIKeyOrToken: "fake-tmdb-key",
	})
	doubanCli := metadata.NewDoubanClient(metadata.DoubanConfig{
		RexxarBaseURL: doubanSrv.URL,
		WebBaseURL:    doubanSrv.URL,
	})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{
		TMDB:   tmdbCli,
		Douban: doubanCli,
	})
	mc := chain.NewMediaChain(eng, chain.NewMetadataAggregatorAdapter(agg, tmdbCli))
	logMgr, err := logging.NewManager(logging.Config{
		LogDir:       filepath.Join(t.TempDir(), "logs"),
		DefaultLevel: "INFO",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logMgr.Close(context.Background()) }()

	backend := api.NewMCPBackend(api.Dependencies{
		MediaChain: mc,
		Metadata:   agg,
		Recognizer: eng,
		Logs:       logMgr,
	})
	mcpSrv := mcp.NewServer(
		mcp.NewAuthenticator(mcp.AuthConfig{APITokenProvider: func() string { return "fake-admin-token" }}),
		backend,
	)

	callMCP := func(name string, args map[string]any) (errCode int, isErr bool, rawBody string, sc map[string]any) {
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": name, "arguments": args},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fake-admin-token")
		rr := httptest.NewRecorder()
		mcpSrv.ServeHTTP(rr, req)
		var env struct {
			Result struct {
				IsError           bool           `json:"isError"`
				StructuredContent map[string]any `json:"structuredContent"`
			} `json:"result"`
			Error *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rr.Body.Bytes(), &env)
		if env.Error != nil {
			return env.Error.Code, false, rr.Body.String(), nil
		}
		return 0, env.Result.IsError, rr.Body.String(), env.Result.StructuredContent
	}

	// 1. media_recognize 指定 source=douban -> 必须返回 douban 源结果，不得落回 tmdb
	code, isErr, raw, sc := callMCP("media_recognize", map[string]any{
		"title":  "测试影片 1999",
		"source": "douban",
	})
	if code != 0 || isErr {
		t.Fatalf("media_recognize(source=douban) 失败: code=%d isErr=%v body=%s", code, isErr, raw)
	}
	mediaMap, _ := sc["media"].(map[string]any)
	if sc["recognized"] != true || mediaMap["media_source"] != "douban" || mediaMap["douban_id"] != "1291843" {
		t.Fatalf("media_recognize(source=douban) 未保留豆瓣来源: %+v", sc)
	}

	// 2. media_recognize 零命中（缺省源与指定源）均返回 isError=false, recognized=false
	for _, args := range []map[string]any{
		{"title": "UnknownZeroHit999"},
		{"title": "UnknownZeroHit999", "source": "douban"},
	} {
		code, isErr, raw, sc = callMCP("media_recognize", args)
		if code != 0 || isErr {
			t.Fatalf("media_recognize 零命中不得报错: args=%+v code=%d isErr=%v body=%s", args, code, isErr, raw)
		}
		if sc["recognized"] != false {
			t.Fatalf("media_recognize 零命中应返回 recognized=false: %+v", sc)
		}
	}

	// 3. media_search 非法 source 与非法 media_type 返回 -32602；直调 adapter 也不得被 Recognize 吞错
	if code, _, raw, _ := callMCP("media_search", map[string]any{"title": "测试影片", "source": "not_exist_src"}); code != mcp.RPCErrInvalidParams {
		t.Fatalf("media_search 非法 source 应返回 -32602，实际 code=%d body=%s", code, raw)
	}
	if code, _, raw, _ := callMCP("media_search", map[string]any{"title": "测试影片", "media_type": "invalid_type"}); code != mcp.RPCErrInvalidParams {
		t.Fatalf("media_search 非法 media_type 应返回 -32602，实际 code=%d body=%s", code, raw)
	}
	if _, _, err := backend.Media.(mcp.MediaSearchWithTypeBackend).SearchWithType(context.Background(), "测试影片", "not_exist_src", domain.MediaTypeUnknown); !errors.Is(err, metadata.ErrUnsupportedSearchSource) {
		t.Fatalf("adapter.SearchWithType 非法 source 必须返回 ErrUnsupportedSearchSource（禁止被 Recognize 吞错），实际=%v", err)
	}

	// 4. system_logs 非法 level 返回 -32602，合法 WARN 正常返回
	if code, _, raw, _ := callMCP("system_logs", map[string]any{"level": "FATAL_INVALID", "limit": 5}); code != mcp.RPCErrInvalidParams {
		t.Fatalf("system_logs 非法 level 应返回 -32602，实际 code=%d body=%s", code, raw)
	}
	if code, isErr, raw, _ := callMCP("system_logs", map[string]any{"level": "WARN", "limit": 5}); code != 0 || isErr {
		t.Fatalf("system_logs 合法 level=WARN 应成功，实际 code=%d isErr=%v body=%s", code, isErr, raw)
	}
}

type batchH02CalendarMetaGW struct {
	airDates []chain.EpisodeAirDate
	calls    atomic.Int32
}

func (g *batchH02CalendarMetaGW) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (g *batchH02CalendarMetaGW) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}
func (g *batchH02CalendarMetaGW) GetMediaDetail(_ context.Context, _, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	return nil, nil
}
func (g *batchH02CalendarMetaGW) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	g.calls.Add(1)
	return append([]chain.EpisodeAirDate(nil), g.airDates...), nil
}
func (g *batchH02CalendarMetaGW) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (g *batchH02CalendarMetaGW) Discover(_ context.Context, _, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

// TestBatchH02_Loop2_04_SubscribeCalendarCacheRespectsDaysParam 验证 LOOP2-04：
// 超管请求默认 7 天日历写入缓存后，非默认 ?days=30 / ?days=2 请求不得命中或污染默认 7 天缓存。
func TestBatchH02_Loop2_04_SubscribeCalendarCacheRespectsDaysParam(t *testing.T) {
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.Local)
	metaGW := &batchH02CalendarMetaGW{
		airDates: []chain.EpisodeAirDate{
			{SeasonNumber: 1, EpisodeNumber: 1, Name: "Day1", AirDate: today.AddDate(0, 0, 1).Format("2006-01-02")},
			{SeasonNumber: 1, EpisodeNumber: 2, Name: "Day5", AirDate: today.AddDate(0, 0, 5).Format("2006-01-02")},
			{SeasonNumber: 1, EpisodeNumber: 3, Name: "Day15", AirDate: today.AddDate(0, 0, 15).Format("2006-01-02")},
		},
	}

	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "loop2_04.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	boot := &config.BootstrapConfig{
		ProjectName:       "MoviePilot",
		SecretKey:         "fake_calendar_secret_key_001",
		ResourceSecretKey: "fake_calendar_res_key_001",
		Superuser:         "admin",
		SuperuserPassword: "FakeAdminPassword!1",
		APIToken:          "fake_calendar_api_token_001",
	}
	authSvc := auth.NewService(boot, database, nil, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	subRepo := chain.NewDBSubscribeRepository(database)
	mc := chain.NewMediaChain(metainfo.NewEngine(metainfo.ParseOptions{}), metaGW)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:       subRepo,
		MediaChain: mc,
		NowFunc:    func() time.Time { return today.Add(9 * time.Hour) },
	})
	srv := api.NewServer(api.Dependencies{
		DB:             database,
		Auth:           authSvc,
		MediaChain:     mc,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	})
	if _, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:     "日历测试番",
		Type:     domain.MediaTypeTV,
		TMDBID:   778899,
		Season:   1,
		State:    chain.SubscribeStateRunning,
		Username: "admin",
	}); err != nil {
		t.Fatal(err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	adminU, _ := database.GetUserByName(ctx, boot.Superuser)
	fp := auth.ComputePasswordFingerprint(boot.SecretKey, adminU.HashedPassword)
	jwt, err := authSvc.CreateToken(adminU.ID, adminU.Name, adminU.IsSuperuser, 2, auth.PurposeAuthentication, fp, 60*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	getEpisodeCount := func(path string) int {
		resp, body := doAdminJSONReq(t, ts.URL, jwt, http.MethodGet, path, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s 状态异常: %d %s", path, resp.StatusCode, string(body))
		}
		var rows []struct {
			Episodes []map[string]any `json:"episodes"`
		}
		if err := json.Unmarshal(body, &rows); err != nil {
			t.Fatalf("解析日历 JSON 失败: %v body=%s", err, string(body))
		}
		if len(rows) != 1 {
			t.Fatalf("预期返回 1 条剧集订阅日历，实际=%d body=%s", len(rows), string(body))
		}
		return len(rows[0].Episodes)
	}

	// 1. 默认 7 天请求：返回 Day1 + Day5（2 集），写入默认缓存
	if got := getEpisodeCount("/api/v1/subscribe/calendar"); got != 2 {
		t.Fatalf("默认 7 天日历应返回 2 集，实际=%d", got)
	}
	callsAfterDefault := metaGW.calls.Load()

	// 2. 紧接着请求 ?days=30：严禁命中 7 天默认缓存，应实时返回 3 集（含 Day15）
	if got := getEpisodeCount("/api/v1/subscribe/calendar?days=30"); got != 3 {
		t.Fatalf("?days=30 不得命中默认 7 天缓存，应返回 3 集，实际=%d", got)
	}

	// 3. 请求 ?days=2：返回 1 集（仅 Day1），且不得污染默认 7 天缓存
	if got := getEpisodeCount("/api/v1/subscribe/calendar?days=2"); got != 1 {
		t.Fatalf("?days=2 应返回 1 集，实际=%d", got)
	}

	// 4. 再次请求默认 7 天：仍应命中之前的 7 天默认缓存（返回 2 集，且未新增上游调用）
	callsBeforeCached := metaGW.calls.Load()
	if got := getEpisodeCount("/api/v1/subscribe/calendar"); got != 2 {
		t.Fatalf("再次请求默认 7 天应返回缓存的 2 集，实际=%d", got)
	}
	if metaGW.calls.Load() != callsBeforeCached || callsAfterDefault == 0 {
		t.Fatalf("默认 7 天缓存应生效且未被非默认 days 污染: first=%d before=%d after=%d",
			callsAfterDefault, callsBeforeCached, metaGW.calls.Load())
	}
}
