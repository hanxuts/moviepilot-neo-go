package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

func (s *Server) registerWorkflowPluginMCPRoutes() {
	// /api/v1/workflow/*
	s.mux.HandleFunc("GET /api/v1/workflow", s.RequireAdmin(s.handleListWorkflows))
	s.mux.HandleFunc("GET /api/v1/workflow/{$}", s.RequireAdmin(s.handleListWorkflows))
	s.mux.HandleFunc("POST /api/v1/workflow", s.RequireInteractiveAdmin(s.handleCreateWorkflow))
	s.mux.HandleFunc("POST /api/v1/workflow/{$}", s.RequireInteractiveAdmin(s.handleCreateWorkflow))
	s.mux.HandleFunc("POST /api/v1/workflow/simulate", s.RequireAdmin(s.handleSimulateWorkflow))
	s.mux.HandleFunc("GET /api/v1/workflow/actions", s.RequireAdmin(s.handleWorkflowActions))
	s.mux.HandleFunc("GET /api/v1/workflow/{id}", s.RequireAdmin(s.handleGetWorkflow))
	s.mux.HandleFunc("PUT /api/v1/workflow/{id}", s.RequireInteractiveAdmin(s.handleUpdateWorkflow))
	s.mux.HandleFunc("DELETE /api/v1/workflow/{id}", s.RequireInteractiveAdmin(s.handleDeleteWorkflow))
	s.mux.HandleFunc("POST /api/v1/workflow/{id}/start", s.RequireInteractiveAdmin(s.handleStartWorkflow))
	s.mux.HandleFunc("POST /api/v1/workflow/{id}/pause", s.RequireInteractiveAdmin(s.handlePauseWorkflow))
	s.mux.HandleFunc("POST /api/v1/workflow/{id}/run", s.RequireInteractiveAdmin(s.handleRunWorkflow))
	s.mux.HandleFunc("POST /api/v1/workflow/{id}/reset", s.RequireInteractiveAdmin(s.handleResetWorkflow))

	// /api/v1/plugin/*（双模 JSON UI Schema + 轻量共享 ESM 静态托管 + Action 代理 + 单插件热启停/重载）
	s.mux.HandleFunc("GET /api/v1/plugin/{$}", s.RequireAdmin(s.handleListPlugins))
	s.mux.HandleFunc("GET /api/v1/plugin", s.RequireAdmin(s.handleListPlugins))
	s.mux.HandleFunc("GET /api/v1/plugin/installed", s.RequireAdmin(s.handleListPlugins))
	s.mux.HandleFunc("GET /api/v1/plugin/nav", s.RequireUser(s.handlePluginSidebarNav))
	s.mux.HandleFunc("GET /api/v1/plugin/member-view/{id}", s.RequireUser(s.handleGetPluginMemberView))
	s.mux.HandleFunc("GET /api/v1/plugin/page/{id}", s.RequireAdmin(s.handlePluginUISchema))
	s.mux.HandleFunc("GET /api/v1/plugin/reload/{id}", s.RequireInteractiveAdmin(s.handleReloadPlugin))
	s.mux.HandleFunc("GET /api/v1/plugin/{id}", s.RequireAdmin(s.handleGetPluginDetail))
	s.mux.HandleFunc("PUT /api/v1/plugin/{id}", s.RequireInteractiveAdmin(s.handleUpdatePluginConfig))
	s.mux.HandleFunc("POST /api/v1/plugin/{id}/start", s.RequireInteractiveAdmin(s.handleStartPlugin))
	s.mux.HandleFunc("POST /api/v1/plugin/{id}/stop", s.RequireInteractiveAdmin(s.handleStopPlugin))
	s.mux.HandleFunc("POST /api/v1/plugin/{id}/reset", s.RequireInteractiveAdmin(s.handleResetPlugin))
	// 阶段 A6 透明代理 / 签名、Stage B 短时流端点、阶段 C3 去中心化源与安装治理路由
	s.registerPluginEcosystemRoutes()
	// 统一分发深层插件路径：/plugin/assets/{id}/{filepath...} 与 /plugin/{id}/action/{action...}（GET 自动涵盖 HEAD）
	for _, m := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
		s.mux.HandleFunc(m+" /api/v1/plugin/{seg1}/{seg2}/{rest...}", s.handlePluginDeepRoute)
	}

	// /api/v1/mcp/keys（交互式活跃用户管理本人 mpm_ 令牌，超管可附加 ?all=true 管理全站；严禁 API_TOKEN 越权）与 /api/v1/mcp（Streamable HTTP 2.0）
	s.mux.HandleFunc("GET /api/v1/mcp/keys", s.RequireInteractiveUser(s.handleListMCPKeys))
	s.mux.HandleFunc("POST /api/v1/mcp/keys", s.RequireInteractiveUser(s.handleCreateMCPKey))
	s.mux.HandleFunc("DELETE /api/v1/mcp/keys/{key_id}", s.RequireInteractiveUser(s.handleDeleteMCPKey))
	if s.deps.MCPServer != nil {
		s.mux.Handle("/api/v1/mcp", http.StripPrefix("/api/v1/mcp", s.deps.MCPServer))
		s.mux.Handle("/api/v1/mcp/", http.StripPrefix("/api/v1/mcp", s.deps.MCPServer))
	}
}

// ==================== 工作流载荷脱敏与执行器/调度器/EventBus 生命周期联动 ====================

const workflowSensitiveMask = "******"

var reWorkflowURLSensitiveParam = regexp.MustCompile(`(?i)([?&](?:passkey|authkey|apikey|api_key|token|sign|cookie|secret)=)([^&#\s]+)`)

func isWorkflowSensitiveKey(key string) bool {
	lk := strings.ToLower(strings.TrimSpace(key))
	if lk == "" || lk == "tokens" {
		return false
	}
	for _, marker := range []string{
		"site_cookie",
		"cookie",
		"apikey",
		"api_key",
		"token",
		"password",
		"passwd",
		"passkey",
		"authkey",
		"secret",
	} {
		if strings.Contains(lk, marker) {
			return true
		}
	}
	return false
}

func isWorkflowURLKey(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "enclosure", "page_url", "url", "link", "download_url":
		return true
	default:
		return false
	}
}

func sanitizeWorkflowURLString(raw string) string {
	if raw == "" {
		return ""
	}
	return reWorkflowURLSensitiveParam.ReplaceAllString(raw, "${1}"+workflowSensitiveMask)
}

func sanitizeWorkflowKV(k string, item any) any {
	if isWorkflowSensitiveKey(k) {
		switch v := item.(type) {
		case nil:
			return nil
		case string:
			if strings.TrimSpace(v) == "" {
				return ""
			}
			return workflowSensitiveMask
		case map[string]any, []any, []map[string]any, []string:
			// 结构化对象或切片不整块替换为掩码，仅递归脱敏内部标量敏感键
			return sanitizeWorkflowValue(v)
		default:
			return v
		}
	}
	if isWorkflowURLKey(k) {
		if s, ok := item.(string); ok {
			return sanitizeWorkflowURLString(s)
		}
	}
	return sanitizeWorkflowValue(item)
}

func sanitizeWorkflowValue(val any) any {
	switch v := val.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = sanitizeWorkflowKV(k, item)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = sanitizeWorkflowValue(item)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(v))
		for i, item := range v {
			if m, ok := sanitizeWorkflowValue(item).(map[string]any); ok {
				out[i] = m
			}
		}
		return out
	case []string:
		out := make([]string, len(v))
		copy(out, v)
		return out
	default:
		return val
	}
}

func sanitizeWorkflowActions(actions []any) []any {
	if actions == nil {
		return nil
	}
	out := make([]any, len(actions))
	for i, item := range actions {
		out[i] = sanitizeWorkflowValue(item)
	}
	return out
}

func preserveWorkflowActionsSecrets(existing, incoming []any) []any {
	if incoming == nil || len(existing) == 0 {
		return incoming
	}
	byID := make(map[string]any, len(existing))
	for _, item := range existing {
		if m, ok := item.(map[string]any); ok {
			if idStr, ok := m["id"].(string); ok {
				idStr = strings.TrimSpace(idStr)
				if idStr != "" {
					byID[idStr] = item
				}
			}
		}
	}
	out := make([]any, len(incoming))
	for i, item := range incoming {
		var orig any
		if incMap, ok := item.(map[string]any); ok {
			if idStr, ok := incMap["id"].(string); ok {
				if matched, exists := byID[strings.TrimSpace(idStr)]; exists {
					orig = matched
				}
			}
		}
		if orig == nil && i < len(existing) {
			orig = existing[i]
		}
		if orig != nil {
			out[i] = config.PreserveMaskedSecrets(orig, item)
		} else {
			out[i] = item
		}
	}
	return out
}

func sanitizeWorkflowMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	if out, ok := sanitizeWorkflowValue(m).(map[string]any); ok {
		return out
	}
	return m
}

func trimAndSanitizeListWorkflowContext(ctxMap map[string]any) map[string]any {
	if len(ctxMap) == 0 {
		return nil
	}
	out := make(map[string]any)
	for k, v := range ctxMap {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "torrents", "medias", "fileitems", "downloads", "sites", "subscribes", "node_outputs", "artifacts", "execute_history", "runtime_state", "current_action_runtime", "last_outputs":
			// 列表视图裁剪重型上下文载荷，避免大包与冗余数据拖垮列表接口
			continue
		}
		out[k] = sanitizeWorkflowKV(k, v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// buildPersistedWorkflowContextMap 构建落盘摘要上下文（剔除大体积中间切片、嵌套 runtime_state 与演员/推荐明细，保留运行历史、进度与计数），将单行 PostgreSQL TOAST 从 21MB 压降至 <30KB。
func buildPersistedWorkflowContextMap(ac *workflow.ActionContext) map[string]any {
	if ac == nil {
		return nil
	}
	out := map[string]any{
		"progress": ac.Progress,
	}
	if len(ac.ExecuteHistory) > 0 {
		hist := ac.ExecuteHistory
		if len(hist) > 64 {
			hist = hist[len(hist)-64:]
		}
		out["execute_history"] = hist
	}
	if len(ac.WorkflowContext) > 0 {
		out["workflow_context"] = sanitizeWorkflowMap(ac.WorkflowContext)
	}
	if len(ac.RuntimeState) > 0 {
		rt := make(map[string]any, 8)
		for k, v := range ac.RuntimeState {
			switch k {
			case "current_action_runtime", "last_outputs":
				continue
			default:
				rt[k] = sanitizeWorkflowValue(v)
			}
		}
		if len(rt) > 0 {
			out["runtime_state"] = rt
		}
	}
	summary := map[string]int{
		"torrents":   len(ac.Torrents),
		"medias":     len(ac.Medias),
		"fileitems":  len(ac.FileItems),
		"downloads":  len(ac.Downloads),
		"subscribes": len(ac.Subscribes),
		"sites":      len(ac.Sites),
	}
	out["summary_counts"] = summary
	return out
}

// buildPersistedWorkflowStateMap 构建落盘摘要执行态（完整保留 Incremental 去重水位线、ActionCache、Nodes 状态与 Errors，剥离巨型 Outputs 与套娃 Runtime 字段）。
func buildPersistedWorkflowStateMap(st *workflow.ExecutionState) map[string]any {
	if st == nil {
		return nil
	}
	compact := map[string]any{
		"version": st.Version,
	}
	if len(st.Nodes) > 0 {
		compact["nodes"] = st.Nodes
	}
	if len(st.Errors) > 0 {
		compact["errors"] = st.Errors
	}
	if len(st.Incremental) > 0 {
		compact["incremental"] = st.Incremental
	}
	if len(st.ActionCache) > 0 {
		compact["action_cache"] = st.ActionCache
	}
	if len(st.Runtime) > 0 {
		rt := make(map[string]any, 8)
		for k, v := range st.Runtime {
			switch k {
			case "current_action_runtime", "last_outputs":
				continue
			default:
				rt[k] = sanitizeWorkflowValue(v)
			}
		}
		if len(rt) > 0 {
			compact["runtime"] = rt
		}
	}
	return compact
}

func sanitizeWorkflowRow(row *db.WorkflowRow) {
	if row == nil {
		return
	}
	row.Actions = sanitizeWorkflowActions(row.Actions)
	row.ExecutionState = sanitizeWorkflowMap(row.ExecutionState)
	row.Context = sanitizeWorkflowMap(row.Context)
	row.EventConditions = sanitizeWorkflowMap(row.EventConditions)
	row.ExecutionConfig = sanitizeWorkflowMap(row.ExecutionConfig)
}

// sanitizeExecuteResult 对执行结果执行就地字段级脱敏，避免重复多轮 JSON Marshal/Unmarshal 与整树深拷贝。
func sanitizeExecuteResult(res *workflow.ExecuteResult) {
	if res == nil {
		return
	}
	if res.Context != nil {
		for i := range res.Context.Torrents {
			if res.Context.Torrents[i].TorrentInfo != nil {
				res.Context.Torrents[i].TorrentInfo.SiteCookie = ""
				res.Context.Torrents[i].TorrentInfo.Enclosure = sanitizeWorkflowURLString(res.Context.Torrents[i].TorrentInfo.Enclosure)
				res.Context.Torrents[i].TorrentInfo.PageURL = sanitizeWorkflowURLString(res.Context.Torrents[i].TorrentInfo.PageURL)
			}
		}
		if len(res.Context.WorkflowContext) > 0 {
			res.Context.WorkflowContext = sanitizeWorkflowMap(res.Context.WorkflowContext)
		}
		if len(res.Context.RuntimeState) > 0 {
			delete(res.Context.RuntimeState, "current_action_runtime")
			res.Context.RuntimeState = sanitizeWorkflowMap(res.Context.RuntimeState)
		}
		if len(res.Context.NodeOutputs) > 0 {
			for nid, out := range res.Context.NodeOutputs {
				res.Context.NodeOutputs[nid] = sanitizeWorkflowMap(out)
			}
		}
	}
	if res.ExecutionState != nil {
		if len(res.ExecutionState.Outputs) > 0 {
			for nid, out := range res.ExecutionState.Outputs {
				res.ExecutionState.Outputs[nid] = sanitizeWorkflowMap(out)
			}
		}
		if len(res.ExecutionState.Runtime) > 0 {
			delete(res.ExecutionState.Runtime, "current_action_runtime")
			res.ExecutionState.Runtime = sanitizeWorkflowMap(res.ExecutionState.Runtime)
		}
	}
}

func structToMapAny(v any) (map[string]any, error) {
	if v == nil {
		return nil, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func eventPayloadToMap(payload any) map[string]any {
	if payload == nil {
		return map[string]any{}
	}
	if m, ok := payload.(map[string]any); ok {
		return m
	}
	if m, err := structToMapAny(payload); err == nil && m != nil {
		return m
	}
	return map[string]any{"value": payload}
}

var (
	errWorkflowNotFound = errors.New("工作流不存在")
	errWorkflowPaused   = errors.New("工作流已暂停，请先启动后再运行")
)

type workflowLifeLockEntry struct {
	mu   sync.Mutex
	refs int
}

// lockWorkflowLifecycle 获取指定 workflow_id 的短生命周期互斥锁（按需创建、引用归零自动回收），
// 用于将删库临界区与启动前复查 DB 串行化，杜绝 delete/run TOCTOU 竞态。
func (s *Server) lockWorkflowLifecycle(id int64) func() {
	s.workflowLifeMu.Lock()
	if s.workflowLifeLocks == nil {
		s.workflowLifeLocks = make(map[int64]*workflowLifeLockEntry)
	}
	ent, ok := s.workflowLifeLocks[id]
	if !ok {
		ent = &workflowLifeLockEntry{}
		s.workflowLifeLocks[id] = ent
	}
	ent.refs++
	s.workflowLifeMu.Unlock()

	ent.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			ent.mu.Unlock()
			s.workflowLifeMu.Lock()
			ent.refs--
			if ent.refs <= 0 && s.workflowLifeLocks[id] == ent {
				delete(s.workflowLifeLocks, id)
			}
			s.workflowLifeMu.Unlock()
		})
	}
}

// ExecuteAndPersistWorkflow 执行工作流并将脱敏后的最新 Context / ExecutionState / RunCount 写回数据库。
func ExecuteAndPersistWorkflow(
	ctx context.Context,
	database *db.DB,
	engine *workflow.Engine,
	row *db.WorkflowRow,
	fromBegin bool,
	eventType string,
	eventPayload map[string]any,
) (workflow.ExecuteResult, error) {
	return executeAndPersistWorkflowInternal(ctx, database, engine, row, fromBegin, eventType, eventPayload, false)
}

func executeAndPersistWorkflowInternal(
	ctx context.Context,
	database *db.DB,
	engine *workflow.Engine,
	row *db.WorkflowRow,
	fromBegin bool,
	eventType string,
	eventPayload map[string]any,
	lockPreAcquired bool,
) (workflow.ExecuteResult, error) {
	if engine == nil {
		return workflow.ExecuteResult{Success: false, ErrMsg: "工作流引擎不可用"}, errors.New("工作流引擎不可用")
	}
	if row == nil {
		return workflow.ExecuteResult{Success: false, ErrMsg: errWorkflowNotFound.Error(), Err: errWorkflowNotFound}, errWorkflowNotFound
	}
	// LOOP1-05：未预取执行锁路径（定时/事件/直调）先原子获取 Locker 并在持锁后复查 DB 存在性与暂停态，
	// 防止并发删库释放后仍基于旧快照启动孤儿执行。
	if !lockPreAcquired && engine.Locker != nil && row.ID > 0 {
		if !engine.Locker.TryAcquire(row.ID) {
			return workflow.ExecuteResult{
				Success: false,
				ErrMsg:  workflow.ErrWorkflowAlreadyRunning.Error(),
				Err:     workflow.ErrWorkflowAlreadyRunning,
			}, workflow.ErrWorkflowAlreadyRunning
		}
		defer engine.Locker.Release(row.ID)
		lockPreAcquired = true
		if database != nil {
			latest, lerr := database.GetWorkflowByID(ctx, row.ID)
			if lerr != nil {
				return workflow.ExecuteResult{Success: false, ErrMsg: lerr.Error(), Err: lerr}, lerr
			}
			if latest == nil {
				return workflow.ExecuteResult{Success: false, ErrMsg: errWorkflowNotFound.Error(), Err: errWorkflowNotFound}, errWorkflowNotFound
			}
			if strings.EqualFold(strings.TrimSpace(latest.State), "P") {
				return workflow.ExecuteResult{Success: false, ErrMsg: errWorkflowPaused.Error(), Err: errWorkflowPaused}, errWorkflowPaused
			}
			row = latest
		}
	}
	wf, err := decodeWorkflowFromRow(row)
	if err != nil {
		return workflow.ExecuteResult{Success: false, ErrMsg: err.Error(), Err: err}, err
	}
	if eventType != "" {
		if wf.Context == nil {
			wf.Context = workflow.NewActionContext()
		}
		wf.Context.EnsurePartitions()
		wf.Context.WorkflowContext["event_type"] = eventType
		if eventPayload != nil {
			wf.Context.WorkflowContext["event_data"] = sanitizeWorkflowMap(eventPayload)
		}
	}

	var (
		stepMu   sync.Mutex
		lastNode string
	)
	onStart := func() {
		if database != nil && row.ID > 0 {
			_ = database.UpdateWorkflowProgress(context.Background(), row.ID, "R", "准备执行...")
		}
	}
	progressCB := func(act workflow.Action, _ bool) {
		if database == nil || row.ID <= 0 {
			return
		}
		label := strings.TrimSpace(act.Name)
		if label == "" {
			label = act.ID
		}
		stepMu.Lock()
		changed := label != "" && label != lastNode
		if changed {
			lastNode = label
		}
		stepMu.Unlock()
		if changed {
			// onStart 已写入 state='R'，节点进度仅更新无索引列 current_action 以保留 PostgreSQL HOT Update
			_ = database.UpdateWorkflowProgress(context.Background(), row.ID, "", label)
		}
	}

	var res workflow.ExecuteResult
	if lockPreAcquired {
		res = engine.ExecuteWithProgressHookPreAcquired(ctx, wf, fromBegin, onStart, progressCB)
	} else {
		res = engine.ExecuteWithProgressHook(ctx, wf, fromBegin, onStart, progressCB)
	}
	if errors.Is(res.Err, workflow.ErrWorkflowAlreadyRunning) {
		return res, res.Err
	}
	// BUG-129：若运行期间被外部 reset 取消取代，绝不将过期结果写回覆盖重置后的状态
	if res.Superseded {
		return res, res.Err
	}

	finalState := "S"
	curAction := ""
	if !res.Success {
		finalState = "F"
		if res.ExecutionState != nil {
			for nodeID := range res.ExecutionState.Errors {
				curAction = nodeID
				break
			}
		}
	}
	// BUG-070：若运行期间工作流已被管理员暂停为 P，结束后保持 P 状态不覆盖
	if database != nil && row.ID > 0 {
		if latest, lerr := database.GetWorkflowByID(context.Background(), row.ID); lerr == nil && latest != nil {
			if strings.EqualFold(strings.TrimSpace(latest.State), "P") {
				finalState = "P"
			}
		}
	}

	sanitizeExecuteResult(&res)
	ctxMap := row.Context
	if res.Context != nil {
		ctxMap = buildPersistedWorkflowContextMap(res.Context)
	}
	stateMap := row.ExecutionState
	if res.ExecutionState != nil {
		stateMap = buildPersistedWorkflowStateMap(res.ExecutionState)
	}
	if database != nil {
		// B-08：工作流因超时或取消退出时，原 ctx 已失效；终态落盘必须使用脱离取消信号的独立短超时上下文，
		// 并记录持久化错误日志，杜绝工作流永久卡死在 state=R。
		persistCtx, persistCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer persistCancel()
		if perr := database.UpdateWorkflowRuntimeState(persistCtx, row.ID, finalState, curAction, res.ErrMsg, row.RunCount+1, ctxMap, stateMap); perr != nil {
			slog.ErrorContext(persistCtx, "工作流终态持久化失败",
				"workflow_id", row.ID,
				"workflow_name", row.Name,
				"final_state", finalState,
				"current_action", curAction,
				"error", perr.Error(),
			)
		}
	}
	return res, nil
}

type workflowEventEntry struct {
	eventType string
	unsub     func()
}

type workflowEventHub struct {
	mu      sync.Mutex
	gen     map[int64]uint64
	entries map[int64]workflowEventEntry
	sem     chan struct{}
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	logger  *slog.Logger
	closed  bool
}

const defaultEventWorkflowTimeout = 30 * time.Minute

var (
	wfEventHubsMu sync.Mutex
	wfEventHubs   = make(map[*eventbus.Bus]*workflowEventHub)
)

func getOrCreateWorkflowEventHub(bus *eventbus.Bus, create bool) *workflowEventHub {
	if bus == nil {
		return nil
	}
	wfEventHubsMu.Lock()
	defer wfEventHubsMu.Unlock()
	hub := wfEventHubs[bus]
	if hub == nil && create {
		hCtx, hCancel := context.WithCancel(context.Background())
		hub = &workflowEventHub{
			gen:     make(map[int64]uint64),
			entries: make(map[int64]workflowEventEntry),
			sem:     make(chan struct{}, 8),
			ctx:     hCtx,
			cancel:  hCancel,
		}
		wfEventHubs[bus] = hub
	}
	return hub
}

func makeWorkflowSchedulerJob(database *db.DB, engine *workflow.Engine, workflowID int64) scheduler.JobFunc {
	return func(jobCtx context.Context, _ scheduler.ProgressReporter) error {
		if database == nil || engine == nil {
			return nil
		}
		cur, err := database.GetWorkflowByID(jobCtx, workflowID)
		if err != nil {
			return err
		}
		if cur == nil || strings.ToUpper(strings.TrimSpace(cur.State)) == "P" {
			scheduler.SetJobOutcome(jobCtx, scheduler.JobOutcome{
				Changed: false,
				Summary: "工作流已暂停或不存在，跳过执行",
			})
			return nil
		}
		res, execErr := ExecuteAndPersistWorkflow(jobCtx, database, engine, cur, true, "", nil)
		if errors.Is(execErr, workflow.ErrWorkflowAlreadyRunning) {
			scheduler.SetJobOutcome(jobCtx, scheduler.JobOutcome{
				Changed: false,
				Summary: "工作流正在执行中，跳过重叠触发",
			})
			return nil
		}
		if errors.Is(execErr, errWorkflowNotFound) || errors.Is(execErr, errWorkflowPaused) {
			scheduler.SetJobOutcome(jobCtx, scheduler.JobOutcome{
				Changed: false,
				Summary: "工作流已暂停或不存在，跳过执行",
			})
			return nil
		}
		if execErr != nil {
			return execErr
		}
		if !res.Success {
			msg := strings.TrimSpace(res.ErrMsg)
			if msg == "" {
				msg = "工作流执行失败"
			}
			return errors.New(msg)
		}
		scheduler.SetJobOutcome(jobCtx, scheduler.JobOutcome{
			Changed: true,
			Summary: fmt.Sprintf("工作流[%s]执行完成", cur.Name),
		})
		return nil
	}
}

func syncWorkflowEventSubscription(database *db.DB, engine *workflow.Engine, bus *eventbus.Bus, row *db.WorkflowRow, active bool, logger *slog.Logger) {
	if bus == nil || row == nil || row.ID <= 0 {
		return
	}
	targetEv := strings.TrimSpace(row.EventType)
	hub := getOrCreateWorkflowEventHub(bus, active)
	if hub == nil {
		return
	}
	if logger != nil {
		hub.mu.Lock()
		hub.logger = logger
		hub.mu.Unlock()
	}

	if !active || targetEv == "" {
		hub.mu.Lock()
		hub.gen[row.ID]++
		prev, exists := hub.entries[row.ID]
		if exists {
			delete(hub.entries, row.ID)
		}
		hub.mu.Unlock()
		if exists && prev.unsub != nil {
			prev.unsub()
		}
		return
	}

	hub.mu.Lock()
	if hub.closed {
		hub.mu.Unlock()
		return
	}
	if cur, exists := hub.entries[row.ID]; exists && cur.eventType == targetEv {
		// 相同事件类型已订阅，直接复用，防止重复订阅
		hub.mu.Unlock()
		return
	}
	hub.gen[row.ID]++
	expectedGen := hub.gen[row.ID]
	prev, hadPrev := hub.entries[row.ID]
	if hadPrev {
		delete(hub.entries, row.ID)
	}
	hub.mu.Unlock()

	if hadPrev && prev.unsub != nil {
		prev.unsub()
	}

	if database == nil || engine == nil {
		return
	}
	wfID := row.ID
	unsub := bus.Subscribe(domain.EventType(targetEv), func(evCtx context.Context, ev domain.Event) {
		cur, err := database.GetWorkflowByID(evCtx, wfID)
		if err != nil || cur == nil || strings.ToUpper(strings.TrimSpace(cur.State)) == "P" {
			return
		}
		if !strings.EqualFold(strings.TrimSpace(cur.TriggerType), "event") || strings.TrimSpace(cur.EventType) != targetEv {
			return
		}
		evMap := eventPayloadToMap(ev.Payload)
		if len(cur.EventConditions) > 0 && !workflow.MatchEventConditions(cur.EventConditions, evMap) {
			return
		}
		// 异步有界派发事件型工作流，按 Bus 实例隔离并发槽位并纳入停机 WaitGroup 追踪
		hub.mu.Lock()
		if hub.closed {
			hub.mu.Unlock()
			return
		}
		hubLogger := hub.logger
		select {
		case hub.sem <- struct{}{}:
			hub.wg.Add(1)
			hub.mu.Unlock()
		default:
			hub.mu.Unlock()
			if hubLogger != nil {
				hubLogger.Warn("事件型工作流并发已满，跳过本次触发",
					"wf_id", cur.ID, "wf_name", cur.Name, "event_type", targetEv, "max_concurrency", cap(hub.sem))
			}
			return
		}
		go func(wfSnapshot *db.WorkflowRow, payload map[string]any) {
			defer hub.wg.Done()
			defer func() { <-hub.sem }()
			runCtx, cancel := context.WithTimeout(hub.ctx, defaultEventWorkflowTimeout)
			defer cancel()
			_, _ = ExecuteAndPersistWorkflow(runCtx, database, engine, wfSnapshot, true, targetEv, payload)
		}(cur, evMap)
	})

	hub.mu.Lock()
	if hub.closed || hub.gen[wfID] != expectedGen {
		// 并发期间状态已再次变更或 hub 已关闭，立即撤销本次过期订阅
		hub.mu.Unlock()
		unsub()
		return
	}
	hub.entries[wfID] = workflowEventEntry{eventType: targetEv, unsub: unsub}
	hub.mu.Unlock()
}

// SyncWorkflowTrigger 根据工作流最新状态同步调度器 Cron 任务与 EventBus 订阅（暂停 "P" 时自动移除，活跃 timer/event 自动热更新）。
func SyncWorkflowTrigger(
	_ context.Context,
	database *db.DB,
	sched *scheduler.Scheduler,
	engine *workflow.Engine,
	bus *eventbus.Bus,
	row *db.WorkflowRow,
	logger *slog.Logger,
) {
	if row == nil || row.ID <= 0 {
		return
	}
	state := strings.ToUpper(strings.TrimSpace(row.State))
	trigType := strings.ToLower(strings.TrimSpace(row.TriggerType))
	if trigType == "" {
		trigType = "timer"
	}

	if state == "P" {
		UnsyncWorkflowTrigger(sched, bus, row.ID)
		return
	}

	switch trigType {
	case "timer":
		syncWorkflowEventSubscription(database, engine, bus, row, false, logger)
		timerExpr := strings.TrimSpace(row.Timer)
		if timerExpr == "" || sched == nil {
			if sched != nil {
				sched.RemoveWorkflowJob(row.ID)
			}
			return
		}
		if err := sched.UpsertWorkflowJob(row.ID, row.Name, timerExpr, makeWorkflowSchedulerJob(database, engine, row.ID)); err != nil && logger != nil {
			logger.Warn("注册定时工作流失败", "wf_id", row.ID, "name", row.Name, "timer", timerExpr, "error", err.Error())
		}
	case "event":
		if sched != nil {
			sched.RemoveWorkflowJob(row.ID)
		}
		syncWorkflowEventSubscription(database, engine, bus, row, strings.TrimSpace(row.EventType) != "", logger)
	default:
		UnsyncWorkflowTrigger(sched, bus, row.ID)
	}
}

// UnsyncWorkflowTrigger 从调度器与 EventBus 同时摘除指定工作流。
func UnsyncWorkflowTrigger(sched *scheduler.Scheduler, bus *eventbus.Bus, workflowID int64) {
	if workflowID <= 0 {
		return
	}
	if sched != nil {
		sched.RemoveWorkflowJob(workflowID)
	}
	if bus != nil {
		if hub := getOrCreateWorkflowEventHub(bus, false); hub != nil {
			hub.mu.Lock()
			prev, exists := hub.entries[workflowID]
			if exists {
				delete(hub.entries, workflowID)
			}
			hub.mu.Unlock()
			if exists && prev.unsub != nil {
				prev.unsub()
			}
		}
	}
}

// BootstrapWorkflowTriggers 启动时加载所有非暂停（state != "P"）的 timer/event 工作流注册到调度器与事件总线，返回停机清理函数。
func BootstrapWorkflowTriggers(
	ctx context.Context,
	database *db.DB,
	sched *scheduler.Scheduler,
	engine *workflow.Engine,
	bus *eventbus.Bus,
	logger *slog.Logger,
) func() {
	if database != nil {
		rows, err := database.ListWorkflows(ctx)
		if err != nil {
			if logger != nil {
				logger.WarnContext(ctx, "启动加载工作流列表失败", "error", err.Error())
			}
		} else {
			for i := range rows {
				SyncWorkflowTrigger(ctx, database, sched, engine, bus, &rows[i], logger)
			}
		}
	}
	return func() {
		if bus == nil {
			return
		}
		wfEventHubsMu.Lock()
		hub := wfEventHubs[bus]
		if hub != nil {
			delete(wfEventHubs, bus)
		}
		wfEventHubsMu.Unlock()
		if hub != nil {
			hub.mu.Lock()
			hub.closed = true
			unsubs := make([]func(), 0, len(hub.entries))
			for id, ent := range hub.entries {
				if ent.unsub != nil {
					unsubs = append(unsubs, ent.unsub)
				}
				delete(hub.entries, id)
				delete(hub.gen, id)
			}
			hub.mu.Unlock()
			for _, u := range unsubs {
				u()
			}
			if hub.cancel != nil {
				hub.cancel()
			}
			hub.wg.Wait()
		}
	}
}

func (s *Server) workflowLogger() *slog.Logger {
	if s.deps.Logs != nil {
		return s.deps.Logs.Logger(domain.ScopeWorkflow)
	}
	return nil
}

func (s *Server) syncWorkflowTriggerByID(ctx context.Context, id int64) {
	if id <= 0 || s.deps.DB == nil {
		return
	}
	row, err := s.deps.DB.GetWorkflowByID(ctx, id)
	if err != nil || row == nil {
		return
	}
	SyncWorkflowTrigger(ctx, s.deps.DB, s.deps.Scheduler, s.deps.WorkflowEngine, s.deps.Bus, row, s.workflowLogger())
}

// ==================== /api/v1/workflow/* ====================

func (s *Server) handleListWorkflows(w http.ResponseWriter, r *http.Request) {
	includeDetails := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include_details")), "true")
	var (
		list []db.WorkflowRow
		err  error
	)
	if includeDetails {
		list, err = s.deps.DB.ListWorkflows(r.Context())
	} else {
		// 列表默认走数据库列投影，绝不拖回 25-55MB context/execution_state TOAST 数据
		list, err = s.deps.DB.ListWorkflowSummaries(r.Context())
	}
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询工作流列表失败")
		return
	}
	for i := range list {
		list[i].Actions = sanitizeWorkflowActions(list[i].Actions)
		if !includeDetails {
			list[i].ExecutionState = nil
			list[i].Context = nil
		} else {
			list[i].ExecutionState = sanitizeWorkflowMap(list[i].ExecutionState)
			list[i].Context = trimAndSanitizeListWorkflowContext(list[i].Context)
		}
		list[i].EventConditions = sanitizeWorkflowMap(list[i].EventConditions)
		list[i].ExecutionConfig = sanitizeWorkflowMap(list[i].ExecutionConfig)
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleGetWorkflow(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeDetailError(w, http.StatusBadRequest, "工作流 ID 无效")
		return
	}
	row, err := s.deps.DB.GetWorkflowByID(r.Context(), id)
	if err != nil || row == nil {
		writeDetailError(w, http.StatusNotFound, "工作流不存在")
		return
	}
	sanitizeWorkflowRow(row)
	writeJSON(w, http.StatusOK, row)
}

func validateAndNormalizeWorkflowTrigger(triggerType, timer, eventType string, allowEmptyDraft bool) (string, string, string, error) {
	tt := strings.ToLower(strings.TrimSpace(triggerType))
	if tt == "" {
		tt = "manual"
	}
	switch tt {
	case "timer", "event", "manual":
	default:
		return "", "", "", fmt.Errorf("无效的工作流触发类型 %q，仅支持 timer、event 或 manual", triggerType)
	}
	tm := strings.TrimSpace(timer)
	et := strings.TrimSpace(eventType)
	if tt == "timer" && tm == "" && !allowEmptyDraft {
		return "", "", "", errors.New("定时工作流（trigger_type=timer）必须提供有效的 5 段 Cron 表达式")
	}
	if tm != "" {
		if _, err := scheduler.ParseCron(tm, nil); err != nil {
			return "", "", "", fmt.Errorf("无效的工作流 Cron 表达式 %q: %w", tm, err)
		}
	}
	if tt == "event" && et == "" && !allowEmptyDraft {
		return "", "", "", errors.New("事件工作流（trigger_type=event）必须指定有效的事件类型（event_type）")
	}
	return tt, tm, et, nil
}

func isNonEmptyJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		return len(obj) > 0
	}
	return true
}

func validateWorkflowRowDefinition(row *db.WorkflowRow) error {
	wf, err := decodeWorkflowFromRow(row)
	if err != nil {
		return fmt.Errorf("解析工作流定义失败: %w", err)
	}
	return workflow.ValidateWorkflowDefinition(wf)
}

func (s *Server) handleCreateWorkflow(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	const maxBodyBytes = 4 << 20
	bodyBytes, rerr := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if rerr != nil {
		writeDetailError(w, http.StatusBadRequest, "读取工作流请求体失败")
		return
	}
	if len(bodyBytes) > maxBodyBytes {
		writeDetailError(w, http.StatusRequestEntityTooLarge, "工作流请求体超过 4MiB 上限")
		return
	}
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(bodyBytes, &rawFields); err != nil || rawFields == nil {
		writeDetailError(w, http.StatusBadRequest, "工作流参数无效")
		return
	}
	// BUG-127：严禁客户端在创建工作流时伪造 execution_state 绕过节点执行
	if rawExecState, hasExecState := rawFields["execution_state"]; hasExecState && isNonEmptyJSONObject(rawExecState) {
		writeDetailError(w, http.StatusBadRequest, "创建工作流禁止提交 execution_state，运行态由服务端独占管理")
		return
	}
	var row db.WorkflowRow
	if err := json.Unmarshal(bodyBytes, &row); err != nil || strings.TrimSpace(row.Name) == "" {
		writeDetailError(w, http.StatusBadRequest, "工作流参数无效")
		return
	}
	// BUG-126：严格校验初始状态枚举（仅允许 W 或 P，缺省为 W）
	normState, serr := workflow.ValidateWorkflowState(row.State, true)
	if serr != nil {
		writeDetailError(w, http.StatusBadRequest, serr.Error())
		return
	}
	row.State = normState
	tt, tm, et, verr := validateAndNormalizeWorkflowTrigger(row.TriggerType, row.Timer, row.EventType, false)
	if verr != nil {
		writeDetailError(w, http.StatusBadRequest, verr.Error())
		return
	}
	row.TriggerType = tt
	row.Timer = tm
	row.EventType = et
	// BUG-060 / 061 / 162 / 163：统一校验 DAG 结构与执行参数边界
	if derr := validateWorkflowRowDefinition(&row); derr != nil {
		writeDetailError(w, http.StatusBadRequest, derr.Error())
		return
	}
	// 强制清空客户端传入的运行态字段
	row.ExecutionState = nil
	row.Context = nil
	row.CurrentAction = ""
	row.Result = ""
	row.RunCount = 0
	saved, err := s.deps.DB.CreateWorkflow(ctx, &row)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeWorkflow).WarnContext(ctx, "新增工作流失败",
				"name", row.Name,
				"actor", actorFromContext(ctx),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "创建工作流失败")
		return
	}
	SyncWorkflowTrigger(ctx, s.deps.DB, s.deps.Scheduler, s.deps.WorkflowEngine, s.deps.Bus, saved, s.workflowLogger())
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeWorkflow).InfoContext(ctx, "已新增工作流",
			"wf_id", saved.ID,
			"workflow_id", saved.ID,
			"name", saved.Name,
			"trigger_type", saved.TriggerType,
			"state", saved.State,
			"actor", actorFromContext(ctx),
		)
	}
	sanitizeWorkflowRow(saved)
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: saved})
}

func (s *Server) handleUpdateWorkflow(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeDetailError(w, http.StatusBadRequest, "工作流 ID 无效")
		return
	}
	cur, cerr := s.deps.DB.GetWorkflowByID(r.Context(), id)
	if cerr != nil || cur == nil {
		writeDetailError(w, http.StatusNotFound, "工作流不存在")
		return
	}
	const maxBodyBytes = 4 << 20
	bodyBytes, rerr := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if rerr != nil {
		writeDetailError(w, http.StatusBadRequest, "读取工作流请求体失败")
		return
	}
	if len(bodyBytes) > maxBodyBytes {
		writeDetailError(w, http.StatusRequestEntityTooLarge, "工作流画布 JSON 超过 4MiB 上限")
		return
	}
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(bodyBytes, &rawFields); err != nil || rawFields == nil {
		writeDetailError(w, http.StatusBadRequest, "工作流画布 JSON 无效")
		return
	}
	var incoming db.WorkflowRow
	dec := json.NewDecoder(bytes.NewReader(bodyBytes))
	if err := dec.Decode(&incoming); err != nil {
		writeDetailError(w, http.StatusBadRequest, "工作流画布 JSON 无效")
		return
	}
	incoming.ID = id
	if strings.TrimSpace(incoming.Name) == "" {
		incoming.Name = cur.Name
	}
	if _, hasDesc := rawFields["description"]; !hasDesc {
		incoming.Description = cur.Description
	}
	if _, hasTrigger := rawFields["trigger_type"]; !hasTrigger {
		incoming.TriggerType = cur.TriggerType
	}
	_, hasTimer := rawFields["timer"]
	if !hasTimer {
		incoming.Timer = cur.Timer
	}
	_, hasEvent := rawFields["event_type"]
	if !hasEvent {
		incoming.EventType = cur.EventType
	}
	allowEmptyDraft := (!hasTimer && strings.EqualFold(strings.TrimSpace(cur.TriggerType), "timer") && strings.TrimSpace(cur.Timer) == "") ||
		(!hasEvent && strings.EqualFold(strings.TrimSpace(cur.TriggerType), "event") && strings.TrimSpace(cur.EventType) == "")
	tt, tm, et, verr := validateAndNormalizeWorkflowTrigger(incoming.TriggerType, incoming.Timer, incoming.EventType, allowEmptyDraft)
	if verr != nil {
		writeDetailError(w, http.StatusBadRequest, verr.Error())
		return
	}
	incoming.TriggerType = tt
	incoming.Timer = tm
	incoming.EventType = et

	if incoming.Actions == nil {
		incoming.Actions = cur.Actions
	} else if len(cur.Actions) > 0 {
		incoming.Actions = preserveWorkflowActionsSecrets(cur.Actions, incoming.Actions)
	}
	if incoming.Flows == nil {
		incoming.Flows = cur.Flows
	}
	if incoming.EventConditions == nil {
		incoming.EventConditions = cur.EventConditions
	} else if cur.EventConditions != nil {
		if merged, ok := config.PreserveMaskedSecrets(cur.EventConditions, incoming.EventConditions).(map[string]any); ok {
			incoming.EventConditions = merged
		}
	}
	if incoming.ExecutionConfig == nil {
		incoming.ExecutionConfig = cur.ExecutionConfig
	} else if cur.ExecutionConfig != nil {
		if merged, ok := config.PreserveMaskedSecrets(cur.ExecutionConfig, incoming.ExecutionConfig).(map[string]any); ok {
			incoming.ExecutionConfig = merged
		}
	}
	// BUG-060 / 061 / 162 / 163：更新画布前统一校验 DAG 与执行参数合法性
	if derr := validateWorkflowRowDefinition(&incoming); derr != nil {
		writeDetailError(w, http.StatusBadRequest, derr.Error())
		return
	}
	// 严格保护：保存画布仅更新定义列，绝不覆盖数据库既有 execution_state / run_count / last_time！
	if err := s.deps.DB.UpdateWorkflowCanvas(r.Context(), &incoming); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeWorkflow).WarnContext(r.Context(), "保存工作流画布失败",
				"wf_id", id,
				"workflow_id", id,
				"name", incoming.Name,
				"actor", actorFromContext(r.Context()),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "保存工作流画布失败")
		return
	}
	s.syncWorkflowTriggerByID(r.Context(), id)
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeWorkflow).InfoContext(r.Context(), "已保存工作流配置",
			"wf_id", id,
			"workflow_id", id,
			"name", incoming.Name,
			"trigger_type", incoming.TriggerType,
			"action_count", len(incoming.Actions),
			"actor", actorFromContext(r.Context()),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "工作流画布已保存（运行态已保留）"})
}

func (s *Server) handleDeleteWorkflow(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeDetailError(w, http.StatusBadRequest, "工作流 ID 无效")
		return
	}
	cur, cerr := s.deps.DB.GetWorkflowByID(ctx, id)
	if cerr != nil || cur == nil {
		writeDetailError(w, http.StatusNotFound, "工作流不存在")
		return
	}
	wfName := cur.Name
	UnsyncWorkflowTrigger(s.deps.Scheduler, s.deps.Bus, id)
	restoreTrigger := func() {
		syncCtx, syncCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer syncCancel()
		s.syncWorkflowTriggerByID(syncCtx, id)
	}
	// HUNT2-05 & LOOP1-05：删库前取消并等待在途异步 DAG 退出，并原子持有 Locker 执行锁与 per-workflow 生命周期锁，
	// 彻底封闭退出轮询至删库之间的 TOCTOU 竞态窗口；任何失败均恢复触发器。
	if s.deps.WorkflowEngine != nil {
		waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		if s.deps.WorkflowEngine.Locker != nil {
			for !s.deps.WorkflowEngine.Locker.TryAcquire(id) {
				if wr, ex := s.deps.WorkflowEngine.StopAndWait(waitCtx, id, true); wr && !ex {
					cancel()
					restoreTrigger()
					writeDetailError(w, http.StatusConflict, "工作流正在执行中且未能及时停止，无法删除")
					return
				}
				if s.deps.WorkflowEngine.Locker.TryAcquire(id) {
					break
				}
				select {
				case <-waitCtx.Done():
					cancel()
					restoreTrigger()
					writeDetailError(w, http.StatusConflict, "工作流正在执行中，无法删除")
					return
				case <-time.After(5 * time.Millisecond):
				}
			}
			defer s.deps.WorkflowEngine.Locker.Release(id)
		} else {
			wasRunning, exited := s.deps.WorkflowEngine.StopAndWait(waitCtx, id, true)
			if wasRunning && !exited {
				cancel()
				restoreTrigger()
				writeDetailError(w, http.StatusConflict, "工作流正在执行中且未能及时停止，无法删除")
				return
			}
		}
		cancel()
	}
	unlockLife := s.lockWorkflowLifecycle(id)
	deleted, err := s.deps.DB.DeleteWorkflowChecked(ctx, id)
	unlockLife()
	if err != nil {
		restoreTrigger()
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeWorkflow).WarnContext(ctx, "删除工作流失败",
				"wf_id", id,
				"workflow_id", id,
				"name", wfName,
				"actor", actorFromContext(ctx),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "删除工作流失败")
		return
	}
	if !deleted {
		writeDetailError(w, http.StatusNotFound, "工作流不存在")
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeWorkflow).InfoContext(ctx, "已删除工作流",
			"wf_id", id,
			"workflow_id", id,
			"name", wfName,
			"actor", actorFromContext(ctx),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func (s *Server) handleStartWorkflow(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeDetailError(w, http.StatusBadRequest, "工作流 ID 无效")
		return
	}
	cur, cerr := s.deps.DB.GetWorkflowByID(ctx, id)
	if cerr != nil || cur == nil {
		writeDetailError(w, http.StatusNotFound, "工作流不存在")
		return
	}
	if _, _, _, verr := validateAndNormalizeWorkflowTrigger(cur.TriggerType, cur.Timer, cur.EventType, false); verr != nil {
		writeDetailError(w, http.StatusBadRequest, verr.Error())
		return
	}
	if derr := validateWorkflowRowDefinition(cur); derr != nil {
		writeDetailError(w, http.StatusBadRequest, derr.Error())
		return
	}
	if strings.EqualFold(strings.TrimSpace(cur.TriggerType), "event") && s.deps.Bus == nil {
		writeDetailError(w, http.StatusInternalServerError, "事件总线未初始化，无法启动事件工作流")
		return
	}
	wfName := cur.Name
	updated, err := s.deps.DB.UpdateWorkflowStateOnlyChecked(ctx, id, "W")
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeWorkflow).WarnContext(ctx, "启动工作流失败",
				"wf_id", id,
				"workflow_id", id,
				"name", wfName,
				"actor", actorFromContext(ctx),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "启用工作流失败")
		return
	}
	if !updated {
		writeDetailError(w, http.StatusNotFound, "工作流不存在")
		return
	}
	s.syncWorkflowTriggerByID(ctx, id)
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeWorkflow).InfoContext(ctx, "已启动工作流",
			"wf_id", id,
			"workflow_id", id,
			"name", wfName,
			"actor", actorFromContext(ctx),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func (s *Server) handlePauseWorkflow(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeDetailError(w, http.StatusBadRequest, "工作流 ID 无效")
		return
	}
	cur, cerr := s.deps.DB.GetWorkflowByID(ctx, id)
	if cerr != nil || cur == nil {
		writeDetailError(w, http.StatusNotFound, "工作流不存在")
		return
	}
	wfName := cur.Name
	updated, err := s.deps.DB.UpdateWorkflowStateOnlyChecked(ctx, id, "P")
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeWorkflow).WarnContext(ctx, "暂停工作流失败",
				"wf_id", id,
				"workflow_id", id,
				"name", wfName,
				"actor", actorFromContext(ctx),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "暂停工作流失败")
		return
	}
	if !updated {
		writeDetailError(w, http.StatusNotFound, "工作流不存在")
		return
	}
	UnsyncWorkflowTrigger(s.deps.Scheduler, s.deps.Bus, id)
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeWorkflow).InfoContext(ctx, "已暂停工作流",
			"wf_id", id,
			"workflow_id", id,
			"name", wfName,
			"actor", actorFromContext(ctx),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func (s *Server) handleResetWorkflow(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeDetailError(w, http.StatusBadRequest, "工作流 ID 无效")
		return
	}
	cur, cerr := s.deps.DB.GetWorkflowByID(ctx, id)
	if cerr != nil || cur == nil {
		writeDetailError(w, http.StatusNotFound, "工作流不存在")
		return
	}
	// BUG-129：运行中调用 reset 先取消旧执行并等待退出（且标记 superseded 防止覆写），超时仍运行则返回 409
	if s.deps.WorkflowEngine != nil {
		waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		wasRunning, exited := s.deps.WorkflowEngine.StopAndWait(waitCtx, id, true)
		if wasRunning && !exited {
			cancel()
			writeDetailError(w, http.StatusConflict, "工作流正在执行中且未能及时停止，无法重置")
			return
		}
		// 异步预取锁路径中，外层 goroutine 的 defer Release 可能晚于 execHandle.done 关闭若干微秒，
		// 在同一 waitCtx 预算内短暂等待锁彻底释放后再判定冲突，避免微秒级竞态误报 409。
		if s.deps.WorkflowEngine.Locker != nil {
			for s.deps.WorkflowEngine.Locker.IsRunning(id) {
				select {
				case <-waitCtx.Done():
					cancel()
					writeDetailError(w, http.StatusConflict, "工作流正在执行中，无法重置")
					return
				case <-time.After(5 * time.Millisecond):
				}
			}
		}
		cancel()
	}
	// 重新读取最新状态，确保不丢失并发 pause 态
	if latest, lerr := s.deps.DB.GetWorkflowByID(ctx, id); lerr == nil && latest != nil {
		cur = latest
	}
	wfName := cur.Name
	// BUG-069：reset 仅清空运行态与计数，严禁解除暂停态 P 或重新注册暂停工作流的触发器
	isPaused := strings.EqualFold(strings.TrimSpace(cur.State), "P")
	targetState := "W"
	if isPaused {
		targetState = "P"
	}
	if err := s.deps.DB.UpdateWorkflowRuntimeState(ctx, id, targetState, "", "", 0, map[string]any{}, map[string]any{}); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeWorkflow).WarnContext(ctx, "重置工作流状态失败",
				"wf_id", id,
				"workflow_id", id,
				"name", wfName,
				"actor", actorFromContext(ctx),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "重置工作流状态失败")
		return
	}
	if isPaused {
		UnsyncWorkflowTrigger(s.deps.Scheduler, s.deps.Bus, id)
	} else {
		s.syncWorkflowTriggerByID(ctx, id)
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeWorkflow).InfoContext(ctx, "已重置工作流状态",
			"wf_id", id,
			"workflow_id", id,
			"name", wfName,
			"state", targetState,
			"actor", actorFromContext(ctx),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func (s *Server) handleRunWorkflow(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 || s.deps.WorkflowEngine == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "工作流引擎不可用"})
		return
	}
	// BUG-164：from_begin 大小写不敏感解析
	rawFromBegin := strings.TrimSpace(r.URL.Query().Get("from_begin"))
	fromBegin := !strings.EqualFold(rawFromBegin, "false") && rawFromBegin != "0"
	actor := actorFromContext(ctx)

	// LOOP1-05：在 per-workflow 生命周期锁内原子获取执行锁并复查 DB 存在性与暂停态，
	// 防止与并发 handleDeleteWorkflow 产生 TOCTOU 竞态启动已删除工作流。
	unlockLife := s.lockWorkflowLifecycle(id)
	lockAcquired := false
	if s.deps.WorkflowEngine.Locker != nil {
		if !s.deps.WorkflowEngine.Locker.TryAcquire(id) {
			unlockLife()
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeWorkflow).WarnContext(ctx, "手动触发工作流跳过：正在执行中",
					"wf_id", id,
					"workflow_id", id,
					"actor", actor,
				)
			}
			writeJSON(w, http.StatusConflict, APIResponse{Success: false, Message: "工作流正在执行中"})
			return
		}
		lockAcquired = true
	}
	row, err := s.deps.DB.GetWorkflowByID(ctx, id)
	if err != nil || row == nil {
		if lockAcquired {
			s.deps.WorkflowEngine.Locker.Release(id)
		}
		unlockLife()
		writeDetailError(w, http.StatusNotFound, "工作流不存在")
		return
	}
	// BUG-070：暂停态（P）工作流拒绝直接运行，要求先启动恢复以保证状态与触发器守恒
	if strings.EqualFold(strings.TrimSpace(row.State), "P") {
		if lockAcquired {
			s.deps.WorkflowEngine.Locker.Release(id)
		}
		unlockLife()
		writeDetailError(w, http.StatusConflict, "工作流已暂停，请先启动后再运行")
		return
	}
	unlockLife()

	if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("async")), "true") {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeWorkflow).InfoContext(ctx, "手动触发工作流异步运行",
				"wf_id", row.ID,
				"workflow_id", row.ID,
				"name", row.Name,
				"from_begin", fromBegin,
				"actor", actor,
			)
		}
		rowCopy := *row
		go func() {
			if lockAcquired {
				defer s.deps.WorkflowEngine.Locker.Release(rowCopy.ID)
			}
			bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
			defer cancel()
			_, _ = executeAndPersistWorkflowInternal(bgCtx, s.deps.DB, s.deps.WorkflowEngine, &rowCopy, fromBegin, "", nil, lockAcquired)
		}()
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "工作流已开始执行"})
		return
	}
	if lockAcquired {
		defer s.deps.WorkflowEngine.Locker.Release(row.ID)
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeWorkflow).InfoContext(ctx, "手动触发工作流运行",
			"wf_id", row.ID,
			"workflow_id", row.ID,
			"name", row.Name,
			"from_begin", fromBegin,
			"actor", actor,
		)
	}
	res, execErr := executeAndPersistWorkflowInternal(ctx, s.deps.DB, s.deps.WorkflowEngine, row, fromBegin, "", nil, lockAcquired)
	if errors.Is(execErr, workflow.ErrWorkflowAlreadyRunning) {
		writeJSON(w, http.StatusConflict, APIResponse{Success: false, Message: "工作流正在执行中"})
		return
	}
	if errors.Is(execErr, errWorkflowNotFound) {
		writeDetailError(w, http.StatusNotFound, "工作流不存在")
		return
	}
	if errors.Is(execErr, errWorkflowPaused) {
		writeDetailError(w, http.StatusConflict, "工作流已暂停，请先启动后再运行")
		return
	}
	if execErr != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeWorkflow).WarnContext(ctx, "手动运行工作流失败",
				"wf_id", row.ID,
				"workflow_id", row.ID,
				"name", row.Name,
				"actor", actor,
				"error", execErr.Error(),
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: execErr.Error()})
		return
	}
	if s.deps.Logs != nil && !res.Success {
		s.deps.Logs.Logger(domain.ScopeWorkflow).WarnContext(ctx, "手动运行工作流未成功",
			"wf_id", row.ID,
			"workflow_id", row.ID,
			"name", row.Name,
			"actor", actor,
			"error", res.ErrMsg,
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: res.Success, Message: res.ErrMsg, Data: res})
}

func (s *Server) handleSimulateWorkflow(w http.ResponseWriter, r *http.Request) {
	if s.deps.WorkflowSim == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "工作流推演沙盒未初始化"})
		return
	}
	var req workflow.WorkflowSimulateRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "推演请求参数无效")
		return
	}
	if req.WorkflowID < 0 {
		writeDetailError(w, http.StatusBadRequest, "工作流 ID 无效")
		return
	}
	if req.WorkflowID > 0 {
		if s.deps.DB == nil {
			writeDetailError(w, http.StatusNotFound, "工作流不存在")
			return
		}
		row, err := s.deps.DB.GetWorkflowByID(r.Context(), req.WorkflowID)
		if err != nil || row == nil {
			writeDetailError(w, http.StatusNotFound, "工作流不存在")
			return
		}
		wf, derr := decodeWorkflowFromRow(row)
		if derr != nil || wf == nil {
			writeDetailError(w, http.StatusInternalServerError, "解析工作流节点定义失败")
			return
		}
		if len(req.Actions) == 0 {
			req.Actions = wf.Actions
			if len(req.Flows) == 0 {
				req.Flows = wf.Flows
			}
		}
		if req.TriggerType == "" {
			req.TriggerType = row.TriggerType
		}
		if req.EventType == "" {
			req.EventType = row.EventType
		}
		if req.EventConditions == nil {
			req.EventConditions = row.EventConditions
		}
		if req.ExecutionConfig == nil {
			req.ExecutionConfig = wf.ExecutionConfig
		}
		if req.ExecutionState == nil {
			req.ExecutionState = wf.ExecutionState
		}
	}
	resp := s.deps.WorkflowSim.Simulate(r.Context(), req)
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: resp})
}

func (s *Server) handleWorkflowActions(w http.ResponseWriter, _ *http.Request) {
	if s.deps.WorkflowEngine != nil && s.deps.WorkflowEngine.Registry != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: s.deps.WorkflowEngine.Registry.ListActions()})
		return
	}
	reg := workflow.NewRegistry()
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: reg.ListActions()})
}

// ==================== /api/v1/plugin/* ====================

func (s *Server) handleListPlugins(w http.ResponseWriter, _ *http.Request) {
	if s.deps.PluginManager != nil {
		writeJSON(w, http.StatusOK, s.deps.PluginManager.ListPluginDetails())
		return
	}
	if s.deps.PluginHost != nil {
		writeJSON(w, http.StatusOK, s.deps.PluginHost.ListPlugins(nil))
		return
	}
	writeJSON(w, http.StatusOK, []any{})
}

func (s *Server) handlePluginSidebarNav(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	isSuper := p.IsAdmin()
	if s.deps.PluginManager != nil {
		writeJSON(w, http.StatusOK, s.deps.PluginManager.GetSidebarNav(isSuper))
		return
	}
	writeJSON(w, http.StatusOK, []any{})
}

func (s *Server) handleGetPluginDetail(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if s.deps.PluginManager != nil {
		if d := s.deps.PluginManager.GetPluginDetail(id); d != nil {
			writeJSON(w, http.StatusOK, d)
			return
		}
	}
	writeDetailError(w, http.StatusNotFound, "插件不存在")
}

func (s *Server) handleGetPluginMemberView(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if s.deps.PluginManager != nil {
		if mv := s.deps.PluginManager.GetPluginMemberView(id); mv != nil {
			writeJSON(w, http.StatusOK, mv)
			return
		}
	}
	writeDetailError(w, http.StatusForbidden, "当前插件未向普通成员开放访问权限")
}

func (s *Server) handleUpdatePluginConfig(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if s.deps.PluginManager == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "插件宿主未启用"})
		return
	}
	var cfg map[string]any
	if err := decodeJSONBody(r, &cfg); err != nil {
		writeDetailError(w, http.StatusBadRequest, "插件配置无效")
		return
	}
	if err := s.deps.PluginManager.SavePluginConfig(r.Context(), id, cfg); err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "插件配置已保存并热生效"})
}

func (s *Server) handlePluginUISchema(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if s.deps.PluginHost == nil {
		writeDetailError(w, http.StatusNotFound, "插件宿主未启用")
		return
	}
	schema, err := s.deps.PluginHost.GetPluginUISchema(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: schema})
}

func (s *Server) handleReloadPlugin(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if s.deps.PluginHost == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "插件宿主未启用"})
		return
	}
	if err := s.deps.PluginHost.ReloadPlugin(r.Context(), id); err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "插件已热重载"})
}

func (s *Server) handleStartPlugin(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if s.deps.PluginHost == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "插件宿主未启用"})
		return
	}
	if err := s.deps.PluginHost.StartPlugin(r.Context(), id); err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func (s *Server) handleStopPlugin(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if s.deps.PluginHost == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "插件宿主未启用"})
		return
	}
	if err := s.deps.PluginHost.StopPlugin(r.Context(), id); err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func (s *Server) handleResetPlugin(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if s.deps.PluginManager == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "插件宿主未启用"})
		return
	}
	if err := s.deps.PluginManager.ResetPlugin(r.Context(), id); err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func isPluginHTMLAssetPath(relPath string) bool {
	switch strings.ToLower(path.Ext(strings.TrimSpace(relPath))) {
	case ".html", ".htm", ".xhtml", ".shtml":
		return true
	default:
		return false
	}
}

func (s *Server) handlePluginDeepRoute(w http.ResponseWriter, r *http.Request) {
	seg1 := strings.TrimSpace(r.PathValue("seg1"))
	seg2 := strings.TrimSpace(r.PathValue("seg2"))
	rest := strings.TrimSpace(r.PathValue("rest"))
	if seg1 == "assets" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		// BUG-210：插件静态 ESM 资产必须鉴权（支持 API_TOKEN、Bearer JWT 与前端动态 import() 携带的 HttpOnly resource Cookie），拒绝匿名访问
		serveAsset := func(rw http.ResponseWriter, req *http.Request) {
			if s.deps.PluginManager == nil {
				writeDetailError(rw, http.StatusNotFound, "插件资产不可用")
				return
			}
			// 对 GET 请求的 HTML 面板入口透明签发插件作用域短时资产令牌并 302 重定向到 /api/v1/plugin/assets-signed/{token}/{id}/{rest}，
			// 使无 allow-same-origin 沙箱 iframe 内的相对子资源（.mjs/.js/.css/字体/图片）自动继承该令牌前缀而无需依赖 Cookie。
			// 仅在插件已声明并获授 ui:esm 高危权限时允许签发与重定向；未授权时直接落入 ServeAsset 返回 403 Fail-Closed。
			if req.Method == http.MethodGet && isPluginHTMLAssetPath(rest) && s.deps.PluginManager.HasUIESMAccess(seg2) {
				if token, err := s.deps.PluginManager.SignAssetToken(seg2, 0); err == nil {
					rw.Header().Set("Cache-Control", "private, no-store")
					rawSegs := strings.Split(strings.TrimLeft(rest, "/"), "/")
					escapedSegs := make([]string, 0, len(rawSegs))
					for _, seg := range rawSegs {
						if seg != "" {
							escapedSegs = append(escapedSegs, url.PathEscape(seg))
						}
					}
					target := "/api/v1/plugin/assets-signed/" + url.PathEscape(token) + "/" + url.PathEscape(seg2) + "/" + strings.Join(escapedSegs, "/")
					if req.URL.RawQuery != "" {
						target += "?" + req.URL.RawQuery
					}
					http.Redirect(rw, req, target, http.StatusFound)
					return
				}
			}
			s.deps.PluginManager.ServeAsset(rw, req, seg2, rest)
		}
		if s.deps.Auth != nil {
			apiKey := strings.TrimSpace(r.Header.Get("X-API-KEY"))
			if apiKey == "" {
				apiKey = extractBearerToken(r)
			}
			if apiKey != "" && !mcp.IsPersonalMCPKey(apiKey) && s.deps.Auth.VerifyAPIToken(apiKey) {
				serveAsset(w, r)
				return
			}
		}
		s.RequireResourceUser(serveAsset)(w, r)
		return
	}
	if seg2 == "action" {
		s.RequireAdmin(func(rw http.ResponseWriter, req *http.Request) {
			// BUG-208：同时校验原始 EscapedPath/RequestURI 与 rest，彻底阻断 %2e%2e%2f 编码路径穿越至 _internal
			rawTarget := req.URL.EscapedPath()
			if rawTarget == "" {
				rawTarget = req.URL.Path
			}
			if idx := strings.Index(rawTarget, "/action/"); idx >= 0 {
				rawActionPart := rawTarget[idx+len("/action"):]
				if _, err := pluginhost.SanitizePluginActionPath(rawActionPart); err != nil {
					writeDetailError(rw, http.StatusBadRequest, err.Error())
					return
				}
			}
			cleanAction, err := pluginhost.SanitizePluginActionPath("/" + strings.TrimLeft(rest, "/"))
			if err != nil {
				writeDetailError(rw, http.StatusBadRequest, err.Error())
				return
			}
			s.proxyPluginAction(rw, req, seg1, cleanAction)
		})(w, r)
		return
	}
	writeDetailError(w, http.StatusNotFound, "插件接口路径不存在")
}

func (s *Server) proxyPluginAction(w http.ResponseWriter, r *http.Request, id, action string) {
	if s.deps.PluginHost == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "插件宿主未启用")
		return
	}
	// BUG-208：二次防御校验动作路径
	cleanAction, aerr := pluginhost.SanitizePluginActionPath(action)
	if aerr != nil {
		writeDetailError(w, http.StatusBadRequest, aerr.Error())
		return
	}
	// BUG-169：检测超过 4MiB 的请求体，直接返回 413 严禁截断转发
	const maxPluginActionBodyBytes = 4 * 1024 * 1024
	body, rerr := io.ReadAll(io.LimitReader(r.Body, maxPluginActionBodyBytes+1))
	if rerr != nil {
		writeDetailError(w, http.StatusBadRequest, "读取插件动作请求体失败")
		return
	}
	if len(body) > maxPluginActionBodyBytes {
		writeDetailError(w, http.StatusRequestEntityTooLarge, "插件动作请求体超过 4MiB 上限")
		return
	}
	query := make(map[string]string, len(r.URL.Query()))
	for k, vals := range r.URL.Query() {
		if len(vals) > 0 {
			query[k] = vals[0]
		}
	}
	ctx := r.Context()
	if p, ok := PrincipalFromContext(ctx); ok && p.User != nil {
		ctx = pluginhost.WithActionContext(ctx, pluginhost.ActionContext{
			Actor:       p.User.Name,
			IsSuperuser: p.IsAdmin(),
		})
	}
	status, respBody, contentType, err := s.deps.PluginHost.InvokeAction(ctx, id, cleanAction, r.Method, body, query)
	if err != nil {
		errStatus := status
		if errStatus < 400 {
			errStatus = http.StatusBadGateway
		}
		writeDetailError(w, errStatus, err.Error())
		return
	}
	if contentType == "" {
		contentType = "application/json; charset=utf-8"
	}
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_, _ = w.Write(respBody)
}

// ==================== /api/v1/mcp/keys ====================

func (s *Server) handleListMCPKeys(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	if p.IsAdmin() && strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("all")), "true") {
		keys, err := s.deps.DB.ListAllMcpApiKeys(r.Context())
		if err != nil {
			writeDetailError(w, http.StatusInternalServerError, "查询全部 MCP 个人密钥失败")
			return
		}
		writeJSON(w, http.StatusOK, keys)
		return
	}
	keys, err := s.deps.DB.ListMcpApiKeysByUser(r.Context(), p.User.ID, userOwnerIdentity(p.User))
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询 MCP 个人密钥失败")
		return
	}
	writeJSON(w, http.StatusOK, keys)
}

type mcpCreateKeyRequest struct {
	Name          string    `json:"name"`
	Scopes        *[]string `json:"scopes,omitempty"`
	ExpiresInDays int       `json:"expires_in_days,omitempty"`
	ExpiresDays   int       `json:"expires_days,omitempty"`
}

func (s *Server) handleCreateMCPKey(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)
	var req mcpCreateKeyRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "参数无效")
		return
	}
	var scopes []string
	if req.Scopes == nil {
		if p.IsAdmin() {
			scopes = append([]string(nil), mcp.AllScopes...)
		} else {
			scopes = append([]string(nil), mcp.DefaultUserScopes...)
		}
	} else {
		normalized, serr := mcp.ValidateAndNormalizeScopes(*req.Scopes, p.IsAdmin())
		if serr != nil {
			writeDetailError(w, http.StatusBadRequest, serr.Error())
			return
		}
		scopes = normalized
	}
	// BUG-172 & BUG-200：严格校验 expires_in_days，拒绝负数与超大溢出天数（安全上限 3650 天 / 10 年）
	const maxMCPKeyExpiresInDays = 3650
	if req.ExpiresInDays < 0 || req.ExpiresDays < 0 {
		writeDetailError(w, http.StatusBadRequest, "expires_in_days 不能为负数（0 表示永不过期）")
		return
	}
	if req.ExpiresInDays == 0 && req.ExpiresDays > 0 {
		req.ExpiresInDays = req.ExpiresDays
	}
	if req.ExpiresInDays > maxMCPKeyExpiresInDays {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("expires_in_days 超出安全上限（最大 %d 天）", maxMCPKeyExpiresInDays))
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "MCP Personal Key"
	}
	keyID, keyPrefix, plaintext, keyHash, err := mcp.GeneratePersonalKey()
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "生成 MCP 个人密钥失败")
		return
	}
	var exp *time.Time
	if req.ExpiresInDays > 0 {
		nowUTC := time.Now().UTC()
		t := nowUTC.AddDate(0, 0, req.ExpiresInDays)
		if !t.After(nowUTC) {
			writeDetailError(w, http.StatusBadRequest, "expires_in_days 计算过期时间发生溢出，请提供有效天数")
			return
		}
		exp = &t
	}
	ownerID := userOwnerIdentity(p.User)
	saved, err := s.deps.DB.CreateMcpApiKey(ctx, &db.McpApiKey{
		UserID:        p.User.ID,
		OwnerIdentity: ownerID,
		KeyID:         keyID,
		KeyHash:       keyHash,
		KeyPrefix:     keyPrefix,
		Name:          name,
		Scopes:        scopes,
		ExpiresAt:     exp,
	})
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "签发 MCP 个人密钥失败",
				"name", name,
				"actor", p.User.Name,
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "持久化 MCP 个人密钥失败")
		return
	}
	if s.deps.Logs != nil {
		expiresAtStr := "never"
		if saved.ExpiresAt != nil {
			expiresAtStr = saved.ExpiresAt.UTC().Format(time.RFC3339)
		}
		s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "已签发 MCP 个人密钥",
			"key_id", saved.KeyID,
			"key_prefix", saved.KeyPrefix,
			"name", saved.Name,
			"scopes", strings.Join(saved.Scopes, ","),
			"expires_in_days", req.ExpiresInDays,
			"expires_at", expiresAtStr,
			"actor", p.User.Name,
		)
	}
	// 明文仅在创建瞬间返回给用户一次，数据库绝不存储明文
	writeJSON(w, http.StatusOK, map[string]any{
		"id":         saved.ID,
		"key_id":     saved.KeyID,
		"key_prefix": saved.KeyPrefix,
		"name":       saved.Name,
		"scopes":     saved.Scopes,
		"created_at": saved.CreatedAt,
		"expires_at": saved.ExpiresAt,
		"api_key":    plaintext,
	})
}

func (s *Server) handleDeleteMCPKey(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)
	keyID := strings.TrimSpace(r.PathValue("key_id"))
	deleted, err := s.deps.DB.DeleteMcpApiKey(ctx, p.User.ID, keyID, userOwnerIdentity(p.User))
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "吊销 MCP 个人密钥失败",
				"key_id", keyID,
				"actor", p.User.Name,
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "吊销 MCP 密钥失败")
		return
	}
	adminOverride := false
	// 超级管理员允许吊销任意用户的泄露密钥；非超管严禁越权删除他人密钥
	if !deleted && p.IsAdmin() {
		deleted, err = s.deps.DB.DeleteMcpApiKeyByKeyID(ctx, keyID)
		if err != nil {
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "吊销 MCP 个人密钥失败",
					"key_id", keyID,
					"actor", p.User.Name,
					"error", err.Error(),
				)
			}
			writeDetailError(w, http.StatusInternalServerError, "吊销 MCP 密钥失败")
			return
		}
		adminOverride = deleted
	}
	if deleted && s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "已吊销 MCP 个人密钥",
			"key_id", keyID,
			"actor", p.User.Name,
			"admin_override", adminOverride,
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: deleted})
}
