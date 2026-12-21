package api_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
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

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

type group3FakeWFAction struct {
	typ string
	fn  func(ctx context.Context, req workflow.ActionRequest) workflow.ActionResult
}

func (a group3FakeWFAction) Type() string                      { return a.typ }
func (a group3FakeWFAction) Name() string                      { return a.typ }
func (a group3FakeWFAction) Description() string               { return a.typ }
func (a group3FakeWFAction) Contract() workflow.ActionContract { return workflow.ActionContract{} }
func (a group3FakeWFAction) DefaultData() map[string]any       { return nil }
func (a group3FakeWFAction) Execute(ctx context.Context, req workflow.ActionRequest) workflow.ActionResult {
	return a.fn(ctx, req)
}

type group3TestEnv struct {
	handler    http.Handler
	db         *db.DB
	cfgMgr     *config.Manager
	authSvc    *auth.Service
	wfEngine   *workflow.Engine
	sched      *scheduler.Scheduler
	pluginMgr  *pluginhost.Manager
	mcpServer  *mcp.Server
	adminJWT   string
	userJWT    string
	adminResTk string
	apiToken   string
	tmpDir     string
}

func newGroup3Bug058Env(t *testing.T, customActions ...workflow.ActionHandler) *group3TestEnv {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3811,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "bug058_group3_secret_key",
		ResourceSecretKey:                "bug058_group3_res_secret_key",
		APIToken:                         "bug058_group3_global_api_token",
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
	t.Cleanup(func() { _ = logMgr.Close(context.Background()) })

	bus := eventbus.New(64)
	t.Cleanup(func() { bus.Close() })
	lru := cache.NewShardedLRU(256, 4)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	pwHash, _ := auth.HashPassword("User@2026!")
	_, _ = database.CreateUser(ctx, &db.User{Name: "alice", HashedPassword: pwHash, IsActive: true, IsSuperuser: false})

	wfReg := workflow.NewRegistry()
	for _, h := range customActions {
		wfReg.Register(h)
	}
	wfEngine := workflow.NewEngine(wfReg, &workflow.ActionDeps{Logger: logMgr.Logger(domain.ScopeWorkflow)})
	wfSim := workflow.NewSimulator(wfReg, wfEngine.Deps)
	sched := scheduler.New(scheduler.Options{})
	t.Cleanup(func() { _ = sched.Stop(context.Background()) })

	pluginsDir := filepath.Join(tmpDir, "plugins")
	_ = os.MkdirAll(pluginsDir, 0o755)
	pluginMgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:                pluginsDir,
		ConfigDir:                 tmpDir,
		AllowLocalRegistryForTest: true,
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pluginMgr.Shutdown(context.Background()) })

	lex := metainfo.NewEngine(metainfo.ParseOptions{})
	deps := api.Dependencies{
		Config:         cfgMgr,
		DB:             database,
		Logs:           logMgr,
		Cache:          lru,
		Bus:            bus,
		Auth:           authSvc,
		Recognizer:     lex,
		LexEngine:      lex,
		WorkflowEngine: wfEngine,
		WorkflowSim:    wfSim,
		Scheduler:      sched,
		PluginHost:     pluginMgr,
		PluginManager:  pluginMgr,
	}
	mcpAuth := mcp.NewAuthenticator(mcp.AuthConfig{
		APITokenProvider: func() string { return boot.APIToken },
		Superuser:        boot.Superuser,
		KeyStore:         api.NewDBMCPKeyStore(database, boot.Superuser),
	})
	mcpSrv := mcp.NewServer(mcpAuth, api.NewMCPBackend(deps))
	deps.MCPServer = mcpSrv

	srv := api.NewServer(deps)
	adminU, _ := database.GetUserByName(ctx, "admin")
	aliceU, _ := database.GetUserByName(ctx, "alice")
	adminFP := auth.ComputePasswordFingerprint(boot.SecretKey, adminU.HashedPassword)
	aliceFP := auth.ComputePasswordFingerprint(boot.SecretKey, aliceU.HashedPassword)
	adminJWT, _ := authSvc.CreateToken(adminU.ID, adminU.Name, adminU.IsSuperuser, 2, auth.PurposeAuthentication, adminFP, 60*time.Minute)
	userJWT, _ := authSvc.CreateToken(aliceU.ID, aliceU.Name, aliceU.IsSuperuser, 2, auth.PurposeAuthentication, aliceFP, 60*time.Minute)
	resTk, _ := authSvc.CreateToken(adminU.ID, adminU.Name, adminU.IsSuperuser, 2, auth.PurposeResource, adminFP, 30*time.Minute)

	return &group3TestEnv{
		handler:    srv.Handler(),
		db:         database,
		cfgMgr:     cfgMgr,
		authSvc:    authSvc,
		wfEngine:   wfEngine,
		sched:      sched,
		pluginMgr:  pluginMgr,
		mcpServer:  mcpSrv,
		adminJWT:   adminJWT,
		userJWT:    userJWT,
		adminResTk: resTk,
		apiToken:   boot.APIToken,
		tmpDir:     tmpDir,
	}
}

func doReqG3(t *testing.T, h http.Handler, method, target, jwt, apiKey, body string) *httptest.ResponseRecorder {
	t.Helper()
	var rBody *bytes.Buffer
	if body != "" {
		rBody = bytes.NewBufferString(body)
	} else {
		rBody = bytes.NewBuffer(nil)
	}
	req := httptest.NewRequest(method, target, rBody)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if jwt != "" {
		req.Header.Set("Authorization", "Bearer "+jwt)
	}
	if apiKey != "" {
		req.Header.Set("X-API-KEY", apiKey)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestGroup3_WorkflowAPI_AllBugs(t *testing.T) {
	unblock := make(chan struct{})
	started := make(chan struct{}, 4)
	var execCount atomic.Int32
	slowAction := group3FakeWFAction{
		typ: "SlowGateAction",
		fn: func(ctx context.Context, req workflow.ActionRequest) workflow.ActionResult {
			execCount.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
				return workflow.ActionResult{Success: false, Done: true, Message: "cancelled", Context: req.Context}
			case <-unblock:
				return workflow.ActionResult{Success: true, Done: true, Message: "done", Context: req.Context}
			}
		},
	}

	env := newGroup3Bug058Env(t, slowAction)

	// BUG-060: 重复节点 ID、悬空边、自循环在创建时均必须返回 400
	for _, body := range []string{
		`{"name":"dup","trigger_type":"manual","actions":[{"id":"n1","type":"NoteAction"},{"id":"n1","type":"NoteAction"}]}`,
		`{"name":"dangle","trigger_type":"manual","actions":[{"id":"n1","type":"NoteAction"}],"flows":[{"source":"n1","target":"ghost"}]}`,
		`{"name":"selfloop","trigger_type":"manual","actions":[{"id":"n1","type":"NoteAction"}],"flows":[{"source":"n1","target":"n1"}]}`,
	} {
		rr := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow", env.adminJWT, "", body)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("BUG-060: 非法 DAG 创建应返回 400，实际 %d body=%s", rr.Code, rr.Body.String())
		}
	}

	// BUG-061 & 162 & 163: 负数及溢出参数创建应返回 400
	for _, body := range []string{
		`{"name":"neg1","trigger_type":"manual","actions":[{"id":"n1","type":"NoteAction","timeout":-1}]}`,
		`{"name":"neg2","trigger_type":"manual","actions":[{"id":"n1","type":"NoteAction","loop":true,"loop_interval":-2}]}`,
		`{"name":"neg3","trigger_type":"manual","actions":[{"id":"n1","type":"NoteAction","retry":-1}]}`,
		`{"name":"neg4","trigger_type":"manual","actions":[{"id":"n1","type":"NoteAction"}],"execution_config":{"max_workers":-1}}`,
		`{"name":"ovf1","trigger_type":"manual","actions":[{"id":"n1","type":"NoteAction","timeout":10000000000}]}`,
		`{"name":"ovf2","trigger_type":"manual","actions":[{"id":"n1","type":"NoteAction","retry":{"max_attempts":3,"interval":1e20}}]}`,
	} {
		rr := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow", env.adminJWT, "", body)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("BUG-061/162/163: 非法执行参数应返回 400，实际 %d body=%s", rr.Code, rr.Body.String())
		}
	}

	// BUG-126: 非法 state 必须被拒绝
	rrBadState := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow", env.adminJWT, "",
		`{"name":"badstate","trigger_type":"manual","state":"BT4B_NONSENSE","actions":[{"id":"n1","type":"NoteAction"}]}`)
	if rrBadState.Code != http.StatusBadRequest {
		t.Fatalf("BUG-126: 非法 state 应返回 400，实际 %d body=%s", rrBadState.Code, rrBadState.Body.String())
	}

	// BUG-127: 创建时提交伪造 execution_state 必须被拒绝
	rrForge := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow", env.adminJWT, "",
		`{"name":"forged","trigger_type":"manual","actions":[{"id":"n1","type":"NoteAction"}],"execution_state":{"nodes":{"n1":{"state":"success"}}}}`)
	if rrForge.Code != http.StatusBadRequest {
		t.Fatalf("BUG-127: 伪造 execution_state 应返回 400，实际 %d body=%s", rrForge.Code, rrForge.Body.String())
	}

	// 创建合法定时工作流用于测试 BUG-069 & BUG-070
	rrCreate := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow", env.adminJWT, "",
		`{"name":"timer-wf","trigger_type":"timer","timer":"*/10 * * * *","actions":[{"id":"n1","type":"NoteAction","name":"备注","data":{"note":"hi"}}]}`)
	if rrCreate.Code != http.StatusOK {
		t.Fatalf("创建合法工作流失败: %d %s", rrCreate.Code, rrCreate.Body.String())
	}
	var createResp struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rrCreate.Body.Bytes(), &createResp)
	wfID := strconv.FormatInt(createResp.Data.ID, 10)

	// 暂停工作流 -> reset 必须保留 P 且不重注册定时任务 (BUG-069)
	rrPause := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow/"+wfID+"/pause", env.adminJWT, "", "")
	if rrPause.Code != http.StatusOK {
		t.Fatalf("pause 失败: %d", rrPause.Code)
	}
	rrReset := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow/"+wfID+"/reset", env.adminJWT, "", "")
	if rrReset.Code != http.StatusOK {
		t.Fatalf("reset 失败: %d %s", rrReset.Code, rrReset.Body.String())
	}
	rowAfterReset, _ := env.db.GetWorkflowByID(context.Background(), createResp.Data.ID)
	if rowAfterReset == nil || rowAfterReset.State != "P" {
		t.Fatalf("BUG-069: 暂停工作流 reset 后必须保持 P，实际=%+v", rowAfterReset)
	}
	for _, j := range env.sched.List() {
		if j.ID == "workflow-"+wfID {
			t.Fatalf("BUG-069: 暂停工作流 reset 后不得重新注册定时触发器")
		}
	}

	// BUG-070: 暂停工作流调用 /run 必须返回 409 拒绝且保持 P
	rrRunPaused := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow/"+wfID+"/run", env.adminJWT, "", "")
	if rrRunPaused.Code != http.StatusConflict {
		t.Fatalf("BUG-070: 暂停工作流调用 /run 必须返回 409，实际 %d body=%s", rrRunPaused.Code, rrRunPaused.Body.String())
	}

	// BUG-164: from_begin=FALSE 大小写不敏感解析（恢复执行跳过已完成节点）
	_ = doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow/"+wfID+"/start", env.adminJWT, "", "")
	rrRun1 := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow/"+wfID+"/run", env.adminJWT, "", "")
	if rrRun1.Code != http.StatusOK {
		t.Fatalf("首次运行失败: %d %s", rrRun1.Code, rrRun1.Body.String())
	}
	rrRunResumeUpper := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow/"+wfID+"/run?from_begin=FALSE", env.adminJWT, "", "")
	if rrRunResumeUpper.Code != http.StatusOK {
		t.Fatalf("from_begin=FALSE 请求失败: %d", rrRunResumeUpper.Code)
	}
	var resumeBody struct {
		Data struct {
			Context struct {
				ExecuteHistory []any `json:"execute_history"`
			} `json:"context"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rrRunResumeUpper.Body.Bytes(), &resumeBody)
	if len(resumeBody.Data.Context.ExecuteHistory) != 1 {
		t.Fatalf("BUG-164: from_begin=FALSE 应跳过已成功节点，历史记录应仍为 1 条，实际=%d", len(resumeBody.Data.Context.ExecuteHistory))
	}

	// BUG-128 & BUG-129: 并发 async run 仅允许 1 个成功、其余 409；运行中 reset 取消旧执行且结果不被旧执行覆写
	rrCreateSlow := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow", env.adminJWT, "",
		`{"name":"slow-wf","trigger_type":"manual","actions":[{"id":"s1","type":"SlowGateAction","name":"慢节点"}]}`)
	if rrCreateSlow.Code != http.StatusOK {
		t.Fatalf("创建慢工作流失败: %d %s", rrCreateSlow.Code, rrCreateSlow.Body.String())
	}
	var slowResp struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rrCreateSlow.Body.Bytes(), &slowResp)
	slowID := strconv.FormatInt(slowResp.Data.ID, 10)

	const conc = 8
	var okCnt, conflictCnt atomic.Int32
	var wg sync.WaitGroup
	wg.Add(conc)
	for i := 0; i < conc; i++ {
		go func() {
			defer wg.Done()
			rr := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow/"+slowID+"/run?async=true", env.adminJWT, "", "")
			if rr.Code == http.StatusOK {
				okCnt.Add(1)
			} else if rr.Code == http.StatusConflict {
				conflictCnt.Add(1)
			}
		}()
	}
	wg.Wait()
	if okCnt.Load() != 1 || conflictCnt.Load() != conc-1 {
		t.Fatalf("BUG-128: 并发 async run 应仅 1 个 200、%d 个 409，实际 ok=%d conflict=%d", conc-1, okCnt.Load(), conflictCnt.Load())
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("慢节点未启动")
	}

	// 运行中调用 reset -> 取消旧执行并等待退出，之后状态为 W / run_count=0 且不会被旧执行覆盖为 F/run_count=1
	rrResetRunning := doReqG3(t, env.handler, http.MethodPost, "/api/v1/workflow/"+slowID+"/reset", env.adminJWT, "", "")
	if rrResetRunning.Code != http.StatusOK {
		t.Fatalf("BUG-129: 运行中 reset 应成功取消旧执行并重置，实际 %d body=%s", rrResetRunning.Code, rrResetRunning.Body.String())
	}
	close(unblock)
	time.Sleep(80 * time.Millisecond)
	rowResetSlow, _ := env.db.GetWorkflowByID(context.Background(), slowResp.Data.ID)
	if rowResetSlow == nil || rowResetSlow.State != "W" || rowResetSlow.RunCount != 0 {
		t.Fatalf("BUG-129: reset 后状态不得被旧执行覆写，期望 W/run_count=0，实际 state=%s run_count=%d", rowResetSlow.State, rowResetSlow.RunCount)
	}
}

func TestGroup3_MCP_KeysAndAdapters_AllBugs(t *testing.T) {
	ctx := context.Background()
	env := newGroup3Bug058Env(t)

	// BUG-172: 负数 expires_in_days 必须 400
	rrNegExp := doReqG3(t, env.handler, http.MethodPost, "/api/v1/mcp/keys", env.adminJWT, "", `{"name":"neg","expires_in_days":-1}`)
	if rrNegExp.Code != http.StatusBadRequest {
		t.Fatalf("BUG-172: 负数 expires_in_days 应返回 400，实际 %d body=%s", rrNegExp.Code, rrNegExp.Body.String())
	}

	// BUG-200: 超上限与溢出 expires_in_days 必须 400
	for _, body := range []string{
		`{"name":"huge","expires_in_days":1000000000}`,
		`{"name":"maxint","expires_in_days":9223372036854775807}`,
		`{"name":"over10y","expires_in_days":3651}`,
	} {
		rr := doReqG3(t, env.handler, http.MethodPost, "/api/v1/mcp/keys", env.adminJWT, "", body)
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("BUG-200: 超范围 expires_in_days 应返回 400，实际 %d body=%s", rr.Code, rr.Body.String())
		}
	}

	// BUG-072: mcpMediaAdapter.Exists 返回 Recognized=true、过滤 type/server/season 并返回真实 server_type
	_ = env.db.SetConfig(ctx, "MediaServers", []map[string]any{
		{"name": "MainEmby", "type": "emby", "enabled": true},
	})
	_, err := env.db.Exec(ctx,
		`INSERT INTO mediaserveritem (server, item_id, item_type, title, year, tmdbid, seasoninfo) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"MainEmby", "64", "电影", "黑客帝国", "1999", 603, "{}",
	)
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.db.Exec(ctx,
		`INSERT INTO mediaserveritem (server, item_id, item_type, title, year, tmdbid, seasoninfo) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"MainEmby", "99", "电视剧", "权力的游戏", "2011", 1399, `{"1":[1,2,3]}`,
	)
	if err != nil {
		t.Fatal(err)
	}

	backend := api.NewMCPBackend(api.Dependencies{
		DB:         env.db,
		Config:     env.cfgMgr,
		Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
	})
	exRes, err := backend.Media.Exists(ctx, "黑客帝国", 0, domain.MediaTypeMovie, nil, "MainEmby")
	if err != nil || !exRes.Exists || !exRes.Recognized || exRes.ServerType != "emby" || exRes.ItemID != "64" {
		t.Fatalf("BUG-072: media.exists 命中记录应返回 Exists=true Recognized=true ServerType=emby，实际=%+v err=%v", exRes, err)
	}
	// server 不匹配不应命中
	exMiss, _ := backend.Media.Exists(ctx, "黑客帝国", 0, domain.MediaTypeMovie, nil, "OtherPlex")
	if exMiss.Exists {
		t.Fatalf("BUG-072: server 过滤未生效: %+v", exMiss)
	}
	// season 过滤
	s1 := 1
	s2 := 2
	exTV1, _ := backend.Media.Exists(ctx, "权力的游戏", 0, domain.MediaTypeTV, &s1, "MainEmby")
	exTV2, _ := backend.Media.Exists(ctx, "权力的游戏", 0, domain.MediaTypeTV, &s2, "MainEmby")
	if !exTV1.Exists || len(exTV1.Seasons[1]) != 3 || exTV2.Exists {
		t.Fatalf("BUG-072: season 过滤异常: s1=%+v s2=%+v", exTV1, exTV2)
	}

	// BUG-073: transfer.preview 支持 Schema 的 title/subtitle/type 等参数，不再返回空 path
	okPrev, msgPrev, dataPrev, errPrev := backend.Transfer.Preview(ctx, map[string]any{
		"title": "Fight.Club.1999.1080p.BluRay.mkv",
		"type":  "电影",
	})
	if errPrev != nil || !okPrev {
		t.Fatalf("BUG-073: transfer.preview 失败: ok=%v msg=%s err=%v", okPrev, msgPrev, errPrev)
	}
	prevMap, _ := dataPrev.(map[string]any)
	gotPath, _ := prevMap["path"].(string)
	if strings.TrimSpace(gotPath) == "" || !strings.Contains(gotPath, "Fight Club") {
		t.Fatalf("BUG-073: transfer.preview 应渲染出有效路径，实际=%+v", prevMap)
	}

	// BUG-074: subscribe.search 无 id 且未初始化/无订阅时必须返回错误，严禁空操作返回 nil
	if err := backend.Subscribe.TriggerSearch(ctx, nil, false); err == nil {
		t.Fatalf("BUG-074: SubscribeChain 未初始化时 TriggerSearch 必须返回错误，不得返回 nil")
	}
	// 有 SubscribeChain 但无订阅时同样报错
	subRepo := chain.NewDBSubscribeRepository(env.db)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{Repo: subRepo})
	backendWithSub := api.NewMCPBackend(api.Dependencies{
		DB:             env.db,
		Config:         env.cfgMgr,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
	})
	if err := backendWithSub.Subscribe.TriggerSearch(ctx, nil, false); err == nil {
		t.Fatalf("BUG-074: 无待搜订阅时全量搜索必须返回错误而非空操作成功")
	}

	// BUG-094: torrent.search 仅传 tmdbid 且无法解析出有效关键词时必须拒绝，禁止空关键词全站泛搜
	siteChain := chain.NewSiteChain(nil, nil, nil, nil, nil)
	searchChain := chain.NewSearchChain(siteChain, indexer.NewSearchEngine(nil, nil), nil, nil)
	backendWithSearch := api.NewMCPBackend(api.Dependencies{
		DB:          env.db,
		Config:      env.cfgMgr,
		SearchChain: searchChain,
	})
	if _, err := backendWithSearch.Torrent.Search(ctx, mcp.TorrentSearchRequest{TMDBID: 550}); err == nil {
		t.Fatalf("BUG-094: 无法解析 tmdbid 关键词时必须拒绝空关键词泛搜")
	}

	// BUG-075: download.add 正确解码 torrent_content 传给下载器，拒绝空任务
	var capturedBody []byte
	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/add":
			_ = r.ParseMultipartForm(4 << 20)
			if f, _, ferr := r.FormFile("torrents"); ferr == nil {
				defer f.Close()
				buf := new(bytes.Buffer)
				_, _ = buf.ReadFrom(f)
				capturedBody = buf.Bytes()
			}
			_, _ = w.Write([]byte("Ok."))
		default:
			_, _ = w.Write([]byte("{}"))
		}
	}))
	defer qbSrv.Close()

	dlMgr := downloader.NewMultiManager(nil)
	if _, err := dlMgr.Register(downloader.InstanceConfig{
		Name:    "qb1",
		Type:    "qbittorrent",
		BaseURL: qbSrv.URL,
		Enabled: true,
		Default: true,
	}); err != nil {
		t.Fatalf("注册 mock qB 失败: %v", err)
	}
	backendWithDL := api.NewMCPBackend(api.Dependencies{
		DB:         env.db,
		Config:     env.cfgMgr,
		Downloader: dlMgr,
	})
	// 空 enclosure 和空 torrent_content 必须报错
	if ok, _, _, err := backendWithDL.Download.Add(ctx, "admin", map[string]any{}); err == nil || ok {
		t.Fatalf("BUG-075: 空下载任务必须返回错误")
	}
	// 传合法 Base64 torrent_content 必须透传真实字节给 qBittorrent
	sampleTorrent := []byte("d8:announce15:http://t.co/ann4:infod6:lengthi123e4:name8:test.mkv12:piece lengthi16384e6:pieces20:12345678901234567890ee")
	b64Torrent := base64.StdEncoding.EncodeToString(sampleTorrent)
	okAdd, msgAdd, _, errAdd := backendWithDL.Download.Add(ctx, "admin", map[string]any{
		"torrent_content": b64Torrent,
		"title":           "test",
	})
	if errAdd != nil || !okAdd {
		t.Fatalf("BUG-075: 仅传 torrent_content 应成功提交，实际 ok=%v msg=%s err=%v", okAdd, msgAdd, errAdd)
	}
	if !bytes.Equal(capturedBody, sampleTorrent) {
		t.Fatalf("BUG-075: qBittorrent 收到的种子字节与 torrent_content 解码结果不一致: got=%q", string(capturedBody))
	}
}

func TestGroup3_PluginEcosystemAPI_AllBugs(t *testing.T) {
	env := newGroup3Bug058Env(t)

	// BUG-077: 新增插件源必须尊重 enabled=false
	rrAddDis := doReqG3(t, env.handler, http.MethodPost, "/api/v1/plugin/registries", env.adminJWT, "",
		`{"id":"dis-reg","name":"DisReg","url":"https://example.com/dis/registry.json","enabled":false}`)
	if rrAddDis.Code != http.StatusOK {
		t.Fatalf("BUG-077: 添加禁用插件源失败: %d %s", rrAddDis.Code, rrAddDis.Body.String())
	}
	if !strings.Contains(rrAddDis.Body.String(), `"enabled":false`) {
		t.Fatalf("BUG-077: 响应中插件源 enabled 应为 false: %s", rrAddDis.Body.String())
	}

	// BUG-168: 合法插件源 + 非法 download_proxy 必须 400 且不得留下脏插件源
	rrBadTx := doReqG3(t, env.handler, http.MethodPost, "/api/v1/plugin/registries", env.adminJWT, "",
		`{"id":"tx-reg","name":"TxReg","url":"https://example.com/tx/registry.json","download_proxy":"://bad-proxy"}`)
	if rrBadTx.Code != http.StatusBadRequest {
		t.Fatalf("BUG-168: 非法 download_proxy 应返回 400，实际 %d", rrBadTx.Code)
	}
	rrListReg := doReqG3(t, env.handler, http.MethodGet, "/api/v1/plugin/registries", env.adminJWT, "", "")
	if strings.Contains(rrListReg.Body.String(), "tx-reg") {
		t.Fatalf("BUG-168: 保存失败后不得残留 tx-reg 插件源: %s", rrListReg.Body.String())
	}

	// BUG-203: 按未知 URL 删除插件源必须返回 404，不得假成功
	rrDelUnknown := doReqG3(t, env.handler, http.MethodDelete, "/api/v1/plugin/registries?url=https://bt4h.invalid/unknown.json", env.adminJWT, "", "")
	if rrDelUnknown.Code != http.StatusNotFound {
		t.Fatalf("BUG-203: 删除未知 URL 插件源应返回 404，实际 %d body=%s", rrDelUnknown.Code, rrDelUnknown.Body.String())
	}

	// BUG-169: 插件动作请求体超过 4MiB 必须返回 413
	oversized := strings.Repeat("a", (4*1024*1024)+64)
	rrBig := doReqG3(t, env.handler, http.MethodPost, "/api/v1/plugin/DemoPlugin/action/status", env.adminJWT, "", oversized)
	if rrBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("BUG-169: 超过 4MiB 插件动作请求必须返回 413，实际 %d body=%s", rrBig.Code, rrBig.Body.String())
	}

	// BUG-208: 编码路径穿越访问 _internal 必须返回 400
	reqTrav := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/DemoPlugin/action/%2e%2e%2f%2e%2e%2f_internal%2fhealth", nil)
	reqTrav.Header.Set("Authorization", "Bearer "+env.adminJWT)
	rrTrav := httptest.NewRecorder()
	env.handler.ServeHTTP(rrTrav, reqTrav)
	if rrTrav.Code != http.StatusBadRequest {
		t.Fatalf("BUG-208: 编码路径穿越必须返回 400，实际 %d body=%s", rrTrav.Code, rrTrav.Body.String())
	}

	// BUG-210: 插件静态 ESM 资产必须拒绝匿名访问(401)，允许已登录 JWT / resource Cookie / API_TOKEN 访问(200)
	plugDir := filepath.Join(env.tmpDir, "plugins", "AuthAssetPlugin")
	_ = os.MkdirAll(filepath.Join(plugDir, "ui", "dist"), 0o755)
	_ = os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte("api_version: 1\nruntime: binary\nid: AuthAssetPlugin\nname: AuthAssetPlugin\nversion: 1.0.0\nbinary: bin/p\npermissions:\n  - ui:esm\nui:\n  mode: esm\n  esm_entry: ui/dist/index.mjs\n"), 0o644)
	_ = os.WriteFile(filepath.Join(plugDir, "ui", "dist", "index.mjs"), []byte("export const ok = 1;\n"), 0o644)
	_, _ = env.pluginMgr.Discover(context.Background())
	if _, err := env.pluginMgr.UpdatePluginGrants(context.Background(), "AuthAssetPlugin", []string{"ui:esm"}, "admin"); err != nil {
		t.Fatalf("授予 AuthAssetPlugin ui:esm 权限失败: %v", err)
	}

	assetURL := "/api/v1/plugin/assets/AuthAssetPlugin/ui/dist/index.mjs"
	// 匿名请求 -> 401
	rrAnon := doReqG3(t, env.handler, http.MethodGet, assetURL, "", "", "")
	if rrAnon.Code != http.StatusUnauthorized {
		t.Fatalf("BUG-210: 匿名访问插件静态 ESM 资产必须返回 401，实际 %d", rrAnon.Code)
	}
	// Bearer JWT -> 200
	rrJWT := doReqG3(t, env.handler, http.MethodGet, assetURL, env.userJWT, "", "")
	if rrJWT.Code != http.StatusOK {
		t.Fatalf("BUG-210: 登录用户携带 Bearer JWT 访问插件资产应返回 200，实际 %d", rrJWT.Code)
	}
	// HttpOnly resource Cookie（前端动态 import() 浏览器自动携带） -> 200
	reqCookie := httptest.NewRequest(http.MethodGet, assetURL, nil)
	reqCookie.AddCookie(&http.Cookie{Name: "MoviePilot", Value: env.adminResTk})
	rrCookie := httptest.NewRecorder()
	env.handler.ServeHTTP(rrCookie, reqCookie)
	if rrCookie.Code != http.StatusOK {
		t.Fatalf("BUG-210: 携带 HttpOnly resource Cookie 访问插件资产应返回 200，实际 %d body=%s", rrCookie.Code, rrCookie.Body.String())
	}
	// API_TOKEN -> 200
	rrAPI := doReqG3(t, env.handler, http.MethodGet, assetURL, "", env.apiToken, "")
	if rrAPI.Code != http.StatusOK {
		t.Fatalf("BUG-210: 携带有效 API_TOKEN 访问插件资产应返回 200，实际 %d", rrAPI.Code)
	}
}

func TestGroup3_BUG176_DashboardDownloaderSummaryDoesNotDedupeCloseFreeSpace(t *testing.T) {
	const free1 int64 = 10737418240 // 10 GiB
	const free2 int64 = 10738466816 // 10 GiB + 1 MiB（差值 1 MiB < 64 MiB）

	makeMockQB := func(freeSpace int64) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/sync/maindata":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"server_state": map[string]any{
						"dl_info_speed":      100,
						"up_info_speed":      200,
						"dl_info_data":       1000,
						"up_info_data":       2000,
						"free_space_on_disk": freeSpace,
					},
				})
			case "/api/v2/transfer/info":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"dl_info_speed": 100,
					"up_info_speed": 200,
					"dl_info_data":  1000,
					"up_info_data":  2000,
				})
			default:
				_, _ = w.Write([]byte("{}"))
			}
		}))
	}

	s1 := makeMockQB(free1)
	defer s1.Close()
	s2 := makeMockQB(free2)
	defer s2.Close()

	dlMgr := downloader.NewMultiManager(nil)
	if _, err := dlMgr.Register(downloader.InstanceConfig{Name: "QB1", Type: "qbittorrent", BaseURL: s1.URL, Enabled: true, Default: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := dlMgr.Register(downloader.InstanceConfig{Name: "QB2", Type: "qbittorrent", BaseURL: s2.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	dp := api.NewDashboardProvider(dlMgr, nil)
	_, _, _, _, totalFree := dp.DownloaderSummary(context.Background(), "")
	if totalFree != free1+free2 {
		t.Fatalf("BUG-176: 两个独立下载器剩余空间相差 1MiB 必须累加，期望 %d，实际 %d", free1+free2, totalFree)
	}
}
