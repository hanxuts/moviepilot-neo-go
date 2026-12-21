package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// cloudDeleteConfirmTTL 为受控云盘删除二阶段确认令牌有效期（120 秒一次性消费）。
const cloudDeleteConfirmTTL = 120 * time.Second

type pendingCloudDeleteToken struct {
	subject   string
	storage   string
	fileID    string
	path      string
	isDir     bool
	expiresAt time.Time
}

// Server 是完整的 MCP 2.0 Streamable HTTP 服务端，实现 http.Handler 供 L4 internal/api 挂载至 /api/v1/mcp。
type Server struct {
	auth    *Authenticator
	backend *Backend

	tools        []*registeredTool
	toolMap      map[string]*registeredTool
	toolAliasMap map[string]*registeredTool

	resources   []*registeredResource
	resourceMap map[string]*registeredResource

	prompts   []*registeredPrompt
	promptMap map[string]*registeredPrompt

	notifyMu         sync.RWMutex
	notifySubs       map[chan string]struct{}
	notifyHooks      []func(payload string)
	toolsListVersion atomic.Uint64

	deleteTokenMu sync.Mutex
	deleteTokens  map[string]*pendingCloudDeleteToken
}

// NewServer 构建 MCP 2.0 Streamable HTTP 服务实例，自动注册全部 26 内建工具、动态插件工具、4 资源与 3 提示词。
func NewServer(auth *Authenticator, backend *Backend) *Server {
	if backend == nil {
		backend = &Backend{}
	}
	if auth == nil {
		auth = NewAuthenticator(AuthConfig{Superuser: backend.superuser()})
	}
	s := &Server{
		auth:         auth,
		backend:      backend,
		notifySubs:   make(map[chan string]struct{}),
		deleteTokens: make(map[string]*pendingCloudDeleteToken),
	}
	s.registerAllTools()
	s.registerAllResourcesAndPrompts()
	return s
}

func (s *Server) now() time.Time {
	if s != nil && s.backend != nil && s.backend.Clock != nil {
		return s.backend.Clock()
	}
	return time.Now()
}

func principalDeleteBinding(principal *Principal) string {
	if principal == nil {
		return ""
	}
	// 个人密钥严格绑定 KeyID，全局 API_TOKEN 绑定认证类型与超管身份，避免不同令牌互相复用确认码
	if strings.TrimSpace(principal.KeyID) != "" {
		return "key:" + strings.TrimSpace(principal.KeyID)
	}
	return principal.AuthType + ":" + strings.TrimSpace(principal.Username)
}

func (s *Server) issueCloudDeleteToken(principal *Principal, preview *CloudDeletePreview) (string, time.Time, error) {
	if preview == nil {
		return "", time.Time{}, errors.New("缺少删除预览目标")
	}
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", time.Time{}, err
	}
	token := "mpcd_" + hex.EncodeToString(buf)
	now := s.now().UTC()
	expiresAt := now.Add(cloudDeleteConfirmTTL)

	s.deleteTokenMu.Lock()
	defer s.deleteTokenMu.Unlock()
	if s.deleteTokens == nil {
		s.deleteTokens = make(map[string]*pendingCloudDeleteToken)
	}
	// 顺带清理过期令牌，控制内存有界
	for k, v := range s.deleteTokens {
		if v == nil || !v.expiresAt.After(now) {
			delete(s.deleteTokens, k)
		}
	}
	if len(s.deleteTokens) >= 256 {
		var oldestKey string
		var oldestExp time.Time
		for k, v := range s.deleteTokens {
			if oldestKey == "" || v.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.expiresAt
			}
		}
		if oldestKey != "" {
			delete(s.deleteTokens, oldestKey)
		}
	}
	s.deleteTokens[token] = &pendingCloudDeleteToken{
		subject:   principalDeleteBinding(principal),
		storage:   strings.ToLower(strings.TrimSpace(preview.Storage)),
		fileID:    strings.TrimSpace(preview.FileID),
		path:      normalizeCloudGuardPath(preview.Path),
		isDir:     preview.IsDir,
		expiresAt: expiresAt,
	}
	return token, expiresAt, nil
}

func (s *Server) consumeCloudDeleteToken(principal *Principal, token, storage, fileID, reqPath string, allowDir bool) (*pendingCloudDeleteToken, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, invalidArg("执行真实删除（dry_run=false）必须提供有效的 confirm_token，请先执行 dry_run=true 获取确认令牌")
	}
	now := s.now().UTC()
	s.deleteTokenMu.Lock()
	defer s.deleteTokenMu.Unlock()
	rec, ok := s.deleteTokens[token]
	if !ok || rec == nil {
		return nil, invalidArg("confirm_token 无效或已失效，请重新执行 dry_run=true 预览获取新令牌")
	}
	if !rec.expiresAt.After(now) {
		delete(s.deleteTokens, token)
		return nil, invalidArg("confirm_token 已过期（有效期 120 秒），请重新执行 dry_run=true 获取新令牌")
	}
	if rec.subject != principalDeleteBinding(principal) {
		return nil, permissionDenied("confirm_token 与当前 MCP 密钥主体不匹配，拒绝跨主体使用")
	}
	wantStorage := strings.ToLower(strings.TrimSpace(storage))
	if wantStorage != "" && rec.storage != wantStorage {
		return nil, invalidArg("confirm_token 绑定的存储 (%s) 与当前请求 (%s) 不一致", rec.storage, wantStorage)
	}
	if strings.TrimSpace(fileID) == "" || rec.fileID != strings.TrimSpace(fileID) {
		return nil, invalidArg("confirm_token 绑定的 fileid 与当前请求不精确匹配，已拒绝删除")
	}
	if strings.TrimSpace(reqPath) != "" && normalizeCloudGuardPath(reqPath) != rec.path {
		return nil, invalidArg("confirm_token 绑定的路径与当前请求不一致，已拒绝删除")
	}
	if rec.isDir && !allowDir {
		return nil, invalidArg("目标为目录，默认禁止删除目录；如需删除请显式传入 allow_dir=true")
	}
	// 一次性原子消费，立即作废防止重放
	delete(s.deleteTokens, token)
	cp := *rec
	return &cp, nil
}

// SubscribeNotifications 订阅 MCP 服务端推送的 JSON-RPC 2.0 通知帧（如 notifications/tools/list_changed）。
func (s *Server) SubscribeNotifications() (<-chan string, func()) {
	ch := make(chan string, 16)
	s.notifyMu.Lock()
	s.notifySubs[ch] = struct{}{}
	s.notifyMu.Unlock()
	unsub := func() {
		s.notifyMu.Lock()
		if _, ok := s.notifySubs[ch]; ok {
			delete(s.notifySubs, ch)
			close(ch)
		}
		s.notifyMu.Unlock()
	}
	return ch, unsub
}

// OnNotification 注册轻量回调钩子以观察服务端发出的 JSON-RPC 通知帧（供监控与单测使用）。
func (s *Server) OnNotification(fn func(payload string)) {
	if fn == nil {
		return
	}
	s.notifyMu.Lock()
	s.notifyHooks = append(s.notifyHooks, fn)
	s.notifyMu.Unlock()
}

// ToolsListVersion 返回工具列表动态变更递增版本号。
func (s *Server) ToolsListVersion() uint64 {
	return s.toolsListVersion.Load()
}

// NotifyToolsListChanged 在插件启停、安装、卸载或权限变更后广播 notifications/tools/list_changed。
func (s *Server) NotifyToolsListChanged() {
	s.toolsListVersion.Add(1)
	const frame = `{"jsonrpc":"2.0","method":"notifications/tools/list_changed"}`

	s.notifyMu.RLock()
	for ch := range s.notifySubs {
		select {
		case ch <- frame:
		default:
		}
	}
	hooks := append([]func(string){}, s.notifyHooks...)
	s.notifyMu.RUnlock()

	for _, fn := range hooks {
		fn(frame)
	}
}

// ServeHTTP 实现 http.Handler；支持直接挂载到 /api/v1/mcp 或通过 http.StripPrefix("/api/v1/mcp", srv) 挂载。
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	principal, err := s.auth.Authenticate(r)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"detail":  err.Error(),
			"success": false,
		})
		return
	}
	// BUG-090：个人密钥显式配置的 scopes 经角色过滤后为空时，必须 0 权限 fail-closed 拒绝一切请求
	if principal.AuthType == "personal_mcp_key" && len(principal.EffectiveScopes()) == 0 {
		writeJSON(w, http.StatusForbidden, map[string]any{
			"detail":  "当前 MCP 密钥无任何有效权限范围，请求已拒绝",
			"success": false,
		})
		return
	}

	subPath := normalizeMCPSubPath(r.URL.Path)

	switch {
	case subPath == "" || subPath == "/":
		switch r.Method {
		case http.MethodPost:
			s.handleJSONRPC(w, r, principal)
		case http.MethodGet:
			if clientWantsSSE(r) {
				s.handleNotificationSSE(w, r)
				return
			}
			// 非 SSE 协商的普通 GET 维持 405，引导使用 POST JSON-RPC 2.0 或 Accept: text/event-stream
			w.Header().Set("Allow", "POST, DELETE")
			w.WriteHeader(http.StatusMethodNotAllowed)
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.Header().Set("Allow", "POST, DELETE")
			w.WriteHeader(http.StatusMethodNotAllowed)
		}

	case subPath == "/tools" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, s.visibleToolInfos(principal))

	case subPath == "/tools/call" && r.Method == http.MethodPost:
		s.handleRESTToolCall(w, r, principal)

	case strings.HasPrefix(subPath, "/tools/") && r.Method == http.MethodGet:
		toolName := strings.TrimPrefix(subPath, "/tools/")
		s.handleRESTGetTool(w, principal, toolName)

	case subPath == "/resources" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, s.visibleResourceInfos(principal))

	case subPath == "/prompts" && r.Method == http.MethodGet:
		if !principal.HasScope(ScopeRead) {
			writeJSON(w, http.StatusForbidden, map[string]any{"detail": "当前密钥缺少 'read' 权限范围，无权读取提示词"})
			return
		}
		writeJSON(w, http.StatusOK, s.visiblePromptInfos(principal))

	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": "Not Found"})
	}
}

func normalizeMCPSubPath(p string) string {
	for _, prefix := range []string{"/api/v1/mcp", "/mcp"} {
		if p == prefix {
			return "/"
		}
		if strings.HasPrefix(p, prefix+"/") {
			p = strings.TrimPrefix(p, prefix)
			break
		}
	}
	if p == "" {
		return "/"
	}
	if p != "/" {
		p = strings.TrimSuffix(p, "/")
	}
	return p
}

const maxMCPBodyBytes = 4 << 20

var (
	errMCPBodyTooLarge = errors.New("请求体超过 4MiB 上限")
	errMCPTrailingJSON = errors.New("请求体包含多余的尾随 JSON 内容")
)

// decodeStrictSingleJSON 读取严格不超过 maxMCPBodyBytes 的单个 JSON 值，拒绝超限截断与尾随拼接对象。
func decodeStrictSingleJSON(body io.Reader, dst any) error {
	if body == nil {
		return errors.New("请求体为空")
	}
	raw, err := io.ReadAll(io.LimitReader(body, maxMCPBodyBytes+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > maxMCPBodyBytes {
		return errMCPBodyTooLarge
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing struct{}
	if terr := dec.Decode(&trailing); terr != io.EOF {
		return errMCPTrailingJSON
	}
	return nil
}

// ==================== Streamable HTTP JSON-RPC 2.0 核心分发 ====================

func (s *Server) handleJSONRPC(w http.ResponseWriter, r *http.Request, principal *Principal) {
	wantsSSE := clientWantsSSE(r)

	var rawObj map[string]any
	if err := decodeStrictSingleJSON(r.Body, &rawObj); err != nil || rawObj == nil {
		if errors.Is(err, errMCPBodyTooLarge) {
			s.writeRPC(w, http.StatusRequestEntityTooLarge, wantsSSE, rpcError(nil, RPCErrInvalidRequest, "Request entity too large", err.Error()))
			return
		}
		errMsg := "invalid JSON"
		if err != nil {
			errMsg = err.Error()
		}
		s.writeRPC(w, http.StatusBadRequest, wantsSSE, rpcError(nil, RPCErrParseError, "Parse error", errMsg))
		return
	}

	reqID, idFieldExists := rawObj["id"]
	if idFieldExists && reqID != nil {
		switch reqID.(type) {
		case string, json.Number:
		default:
			s.writeRPC(w, http.StatusBadRequest, wantsSSE, rpcError(nil, RPCErrInvalidRequest, "Invalid Request", "id 必须为字符串、数字或 null"))
			return
		}
	}

	if ver, _ := rawObj["jsonrpc"].(string); ver != "2.0" {
		s.writeRPC(w, http.StatusBadRequest, wantsSSE, rpcError(reqID, RPCErrInvalidRequest, "Invalid Request", nil))
		return
	}

	method, methodOK := rawObj["method"].(string)
	if !methodOK || strings.TrimSpace(method) == "" {
		s.writeRPC(w, http.StatusBadRequest, wantsSSE, rpcError(reqID, RPCErrInvalidRequest, "Invalid Request", "缺少有效的 method"))
		return
	}
	params := map[string]any{}
	if rawParams, exists := rawObj["params"]; exists && rawParams != nil {
		pm, ok := rawParams.(map[string]any)
		if !ok {
			if !idFieldExists {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			s.writeRPC(w, http.StatusBadRequest, wantsSSE, rpcError(reqID, RPCErrInvalidParams, "Invalid params", "params 必须为 JSON 对象"))
			return
		}
		params = pm
	}

	// 处理通知帧（例如 notifications/initialized）及所有无 id 成员的 JSON-RPC 2.0 通知
	if strings.HasPrefix(method, "notifications/") {
		if !idFieldExists {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		s.writeRPC(w, http.StatusBadRequest, wantsSSE, rpcError(reqID, RPCErrInvalidRequest, fmt.Sprintf("%s must be a notification", method), nil))
		return
	}
	if !idFieldExists {
		// 按 JSON-RPC 2.0 / MCP 规范：缺少 id 的请求视为通知，不执行普通查询/调用且不返回响应体
		w.WriteHeader(http.StatusNoContent)
		return
	}

	var result any
	var dispatchErr error

	switch method {
	case "initialize":
		result, dispatchErr = s.handleInitialize(params)
		if dispatchErr == nil {
			if m, ok := result.(map[string]any); ok {
				if v, ok := m["protocolVersion"].(string); ok {
					w.Header().Set("Mcp-Protocol-Version", v)
				}
			}
		}
	case "ping":
		result = map[string]any{}
	case "tools/list":
		result = map[string]any{"tools": s.visibleToolInfos(principal)}
	case "tools/call":
		result, dispatchErr = s.handleToolsCall(r.Context(), params, principal)
	case "resources/list":
		result = map[string]any{"resources": s.visibleResourceInfos(principal)}
	case "resources/read":
		result, dispatchErr = s.handleResourcesRead(r.Context(), params, principal)
	case "prompts/list":
		if !principal.HasScope(ScopeRead) {
			dispatchErr = permissionDenied("当前密钥缺少 '%s' 权限范围，无权列出提示词", ScopeRead)
		} else {
			result = map[string]any{"prompts": s.visiblePromptInfos(principal)}
		}
	case "prompts/get":
		result, dispatchErr = s.handlePromptsGet(params, principal)
	default:
		s.writeRPC(w, http.StatusOK, wantsSSE, rpcError(reqID, RPCErrMethodNotFound, fmt.Sprintf("Method not found: %s", method), nil))
		return
	}

	if dispatchErr != nil {
		switch {
		case errors.Is(dispatchErr, ErrPermissionDenied):
			s.writeRPC(w, http.StatusForbidden, wantsSSE, rpcError(reqID, RPCErrForbidden, "Forbidden", dispatchErr.Error()))
		case errors.Is(dispatchErr, ErrInvalidArgument):
			s.writeRPC(w, http.StatusBadRequest, wantsSSE, rpcError(reqID, RPCErrInvalidParams, "Invalid params", dispatchErr.Error()))
		default:
			s.writeRPC(w, http.StatusInternalServerError, wantsSSE, rpcError(reqID, RPCErrInternalError, "Internal error", dispatchErr.Error()))
		}
		return
	}

	s.writeRPC(w, http.StatusOK, wantsSSE, JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      reqID,
		Result:  result,
	})
}

func (s *Server) handleInitialize(params map[string]any) (map[string]any, error) {
	if rawCI, exists := params["clientInfo"]; exists && rawCI != nil {
		if _, ok := rawCI.(map[string]any); !ok {
			return nil, invalidArg("clientInfo 必须为对象")
		}
	}
	if rawCap, exists := params["capabilities"]; exists && rawCap != nil {
		if _, ok := rawCap.(map[string]any); !ok {
			return nil, invalidArg("capabilities 必须为对象")
		}
	}
	// BUG-170：protocolVersion 为 MCP initialize 必填协商字段
	rawVer, exists := params["protocolVersion"]
	if !exists || rawVer == nil {
		return nil, invalidArg("缺少必填参数 protocolVersion")
	}
	reqVer, ok := rawVer.(string)
	reqVer = strings.TrimSpace(reqVer)
	if !ok || reqVer == "" {
		return nil, invalidArg("protocolVersion 必须为非空字符串")
	}
	negotiated := ""
	for _, supported := range SupportedProtocolVersions {
		if reqVer == supported {
			negotiated = reqVer
			break
		}
	}
	if negotiated == "" {
		return nil, invalidArg("不支持的 protocolVersion: %s（支持：%s）", reqVer, strings.Join(SupportedProtocolVersions, ", "))
	}
	return map[string]any{
		"protocolVersion": negotiated,
		"capabilities": map[string]any{
			"tools":     map[string]any{"listChanged": true},
			"resources": map[string]any{"subscribe": false, "listChanged": false},
			"prompts":   map[string]any{"listChanged": false},
		},
		"serverInfo": map[string]any{
			"name":        "MoviePilot",
			"version":     s.backend.version(),
			"description": "MoviePilot Neo MCP Server - 影视识别、搜索、订阅、下载、整理与诊断工具",
		},
		"instructions": "MoviePilot Neo MCP 服务器，提供媒体搜索/识别/入库检查、站源检索、订阅全生命周期（含综艺衍生内容）、下载管理、115/139 云盘离线与受控文件管理、重命名预览与整理历史、站点/工作流及结构化日志排查能力。",
	}, nil
}

func (s *Server) handleToolsCall(ctx context.Context, params map[string]any, principal *Principal) (map[string]any, error) {
	toolName, err := requireNonEmptyString(params, "name")
	if err != nil {
		return nil, invalidArg("缺少工具名称")
	}
	args := map[string]any{}
	if rawArgs, exists := params["arguments"]; exists && rawArgs != nil {
		m, ok := rawArgs.(map[string]any)
		if !ok {
			return nil, invalidArg("arguments 必须为对象")
		}
		args = m
	}

	tool := s.resolveTool(toolName)
	if tool == nil {
		return nil, invalidArg("工具 '%s' 未找到", toolName)
	}
	if err := s.checkToolAccess(principal, tool); err != nil {
		return nil, err
	}

	text, err := tool.handler(ContextWithPrincipal(ctx, principal), args, principal)
	if err != nil {
		if errors.Is(err, ErrInvalidArgument) || errors.Is(err, ErrPermissionDenied) {
			return nil, err
		}
		return map[string]any{
			"content": []map[string]any{{"type": "text", "text": "错误: " + err.Error()}},
			"isError": true,
		}, nil
	}

	payload := map[string]any{
		"content": []map[string]any{{"type": "text", "text": text}},
	}
	var parsed map[string]any
	if json.Unmarshal([]byte(text), &parsed) == nil && parsed != nil {
		payload["structuredContent"] = parsed
	}
	return payload, nil
}

func (s *Server) handleResourcesRead(ctx context.Context, params map[string]any, principal *Principal) (map[string]any, error) {
	uri, err := requireNonEmptyString(params, "uri")
	if err != nil {
		return nil, invalidArg("缺少必填参数 uri")
	}
	res, ok := s.resourceMap[uri]
	if !ok {
		return nil, invalidArg("资源 '%s' 未找到", uri)
	}
	if res.adminOnly && !principal.IsAdmin {
		return nil, permissionDenied("当前账号无权读取管理员级资源：%s", res.uri)
	}
	if !principal.HasScope(ScopeRead) {
		return nil, permissionDenied("当前密钥缺少 '%s' 权限范围，无权读取资源：%s", ScopeRead, res.uri)
	}
	text, err := res.handler(ctx, principal)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"contents": []map[string]any{
			{
				"uri":      res.uri,
				"mimeType": res.mimeType,
				"text":     text,
			},
		},
	}, nil
}

func (s *Server) handlePromptsGet(params map[string]any, principal *Principal) (map[string]any, error) {
	name, err := requireNonEmptyString(params, "name")
	if err != nil {
		return nil, invalidArg("缺少必填参数 name")
	}
	prompt, ok := s.promptMap[name]
	if !ok {
		return nil, invalidArg("提示词 '%s' 未找到", name)
	}
	if prompt.adminOnly && !principal.IsAdmin {
		return nil, permissionDenied("当前账号无权使用管理员级提示词：%s", prompt.name)
	}
	if !principal.HasScope(ScopeRead) {
		return nil, permissionDenied("当前密钥缺少 '%s' 权限范围，无权读取提示词：%s", ScopeRead, prompt.name)
	}
	args := map[string]any{}
	if rawArgs, exists := params["arguments"]; exists && rawArgs != nil {
		m, ok := rawArgs.(map[string]any)
		if !ok {
			return nil, invalidArg("arguments 必须为对象")
		}
		args = m
	}
	for _, arg := range prompt.arguments {
		if arg.Required {
			v, exists := args[arg.Name]
			if !exists || v == nil || strings.TrimSpace(fmt.Sprint(v)) == "" {
				return nil, invalidArg("缺少必填提示词参数：%s", arg.Name)
			}
		}
	}
	return prompt.builder(args), nil
}

// ==================== REST 便捷端点 ====================

func (s *Server) handleRESTToolCall(w http.ResponseWriter, r *http.Request, principal *Principal) {
	var req struct {
		ToolName  string         `json:"tool_name"`
		Arguments map[string]any `json:"arguments"`
	}
	if err := decodeStrictSingleJSON(r.Body, &req); err != nil {
		if errors.Is(err, errMCPBodyTooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"success": false, "message": err.Error()})
			return
		}
		if errors.Is(err, errMCPTrailingJSON) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": err.Error()})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "无效请求体"})
		return
	}
	tool := s.resolveTool(req.ToolName)
	if tool == nil {
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "message": fmt.Sprintf("工具 '%s' 未找到", req.ToolName)})
		return
	}
	if err := s.checkToolAccess(principal, tool); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": err.Error()})
		return
	}
	if req.Arguments == nil {
		req.Arguments = map[string]any{}
	}
	text, err := tool.handler(ContextWithPrincipal(r.Context(), principal), req.Arguments, principal)
	if err != nil {
		if errors.Is(err, ErrPermissionDenied) {
			writeJSON(w, http.StatusForbidden, map[string]any{"detail": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"success": false, "message": fmt.Sprintf("调用工具失败: %v", err)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true, "data": map[string]any{"result": text}})
}

func (s *Server) handleRESTGetTool(w http.ResponseWriter, principal *Principal, toolName string) {
	tool := s.resolveTool(toolName)
	if tool == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"detail": fmt.Sprintf("工具 '%s' 未找到", toolName)})
		return
	}
	if err := s.checkToolAccess(principal, tool); err != nil {
		writeJSON(w, http.StatusForbidden, map[string]any{"detail": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, ToolInfo{
		Name:        tool.name,
		Description: tool.description,
		InputSchema: tool.inputSchema,
		Annotations: tool.annotations,
	})
}

// ==================== 实时权限裁剪清单 ====================

func (s *Server) checkToolAccess(principal *Principal, tool *registeredTool) error {
	if principal == nil {
		return permissionDenied("未认证主体无权调用 MCP 工具")
	}
	if tool.adminOnly && !principal.IsAdmin {
		return permissionDenied("当前账号无权调用管理员级工具：%s", tool.name)
	}
	reqScope := tool.requiredScope
	if reqScope == "" {
		reqScope = ScopeAdmin
	}
	if !principal.HasScope(reqScope) {
		return permissionDenied("当前 MCP 密钥缺少 '%s' 权限范围，拒绝调用工具：%s", reqScope, tool.name)
	}
	return nil
}

func (s *Server) visibleToolInfos(principal *Principal) []ToolInfo {
	dynamic := s.dynamicPluginTools()
	out := make([]ToolInfo, 0, len(s.tools)+len(dynamic))
	for _, t := range s.tools {
		if s.checkToolAccess(principal, t) != nil {
			continue
		}
		out = append(out, ToolInfo{
			Name:        t.name,
			Description: t.description,
			InputSchema: t.inputSchema,
			Annotations: t.annotations,
		})
	}
	for _, t := range dynamic {
		if s.checkToolAccess(principal, t) != nil {
			continue
		}
		out = append(out, ToolInfo{
			Name:        t.name,
			Description: t.description,
			InputSchema: t.inputSchema,
			Annotations: t.annotations,
		})
	}
	return out
}

func (s *Server) handleNotificationSSE(w http.ResponseWriter, r *http.Request) {
	ch, unsub := s.SubscribeNotifications()
	defer unsub()

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case msg, ok := <-ch:
			if !ok {
				return
			}
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", msg)
			if flusher != nil {
				flusher.Flush()
			}
		}
	}
}

func (s *Server) visibleResourceInfos(principal *Principal) []ResourceInfo {
	if !principal.HasScope(ScopeRead) {
		return []ResourceInfo{}
	}
	out := make([]ResourceInfo, 0, len(s.resources))
	for _, r := range s.resources {
		if r.adminOnly && !principal.IsAdmin {
			continue
		}
		out = append(out, ResourceInfo{
			URI:         r.uri,
			Name:        r.name,
			Description: r.description,
			MimeType:    r.mimeType,
		})
	}
	return out
}

func (s *Server) visiblePromptInfos(principal *Principal) []PromptInfo {
	if !principal.HasScope(ScopeRead) {
		return []PromptInfo{}
	}
	out := make([]PromptInfo, 0, len(s.prompts))
	for _, p := range s.prompts {
		if p.adminOnly && !principal.IsAdmin {
			continue
		}
		out = append(out, PromptInfo{
			Name:        p.name,
			Description: p.description,
			Arguments:   p.arguments,
		})
	}
	return out
}

// ==================== 响应输出与 SSE 协商 ====================

func clientWantsSSE(r *http.Request) bool {
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-MCP-Stream")), "true") ||
		strings.TrimSpace(r.Header.Get("X-MCP-Stream")) == "1" {
		return true
	}
	accept := strings.ToLower(r.Header.Get("Accept"))
	hasSSE := strings.Contains(accept, "text/event-stream")
	hasJSON := strings.Contains(accept, "application/json")
	return hasSSE && !hasJSON
}

func (s *Server) writeRPC(w http.ResponseWriter, statusCode int, sse bool, resp JSONRPCResponse) {
	b, _ := json.Marshal(resp)
	if sse && statusCode == http.StatusOK {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_, _ = w.Write(b)
}

func rpcError(id any, code int, msg string, data any) JSONRPCResponse {
	return JSONRPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &JSONRPCErrorBody{
			Code:    code,
			Message: msg,
			Data:    data,
		},
	}
}

func writeJSON(w http.ResponseWriter, statusCode int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(v)
}
