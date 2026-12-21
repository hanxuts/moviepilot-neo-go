package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

func (s *Server) registerCloudWarpNotifyRoutes() {
	// /api/v1/message/* & /api/v1/notification/*
	s.mux.HandleFunc("GET /api/v1/message", s.RequireUser(s.handleListMessages))
	s.mux.HandleFunc("GET /api/v1/message/{$}", s.RequireUser(s.handleListMessages))
	s.mux.HandleFunc("GET /api/v1/message/web", s.RequireUser(s.handleListMessages))
	s.mux.HandleFunc("POST /api/v1/message/web", s.RequireUser(s.handlePostWebMessage))
	s.mux.HandleFunc("GET /api/v1/message/notification", s.RequireUser(s.handleGetNotificationMessages))
	s.mux.HandleFunc("POST /api/v1/message/notification/read", s.RequireUser(s.handleMarkNotificationRead))
	s.mux.HandleFunc("DELETE /api/v1/message/notification", s.RequireAdmin(s.handleClearNotificationMessages))
	s.mux.HandleFunc("GET /api/v1/notification/templates", s.RequireAdmin(s.handleListNotificationTemplates))
	s.mux.HandleFunc("POST /api/v1/notification/preview", s.RequireAdmin(s.handlePreviewNotificationTemplate))
	s.mux.HandleFunc("POST /api/v1/notification/test", s.RequireInteractiveAdmin(s.handleNotificationTest))
	s.registerNotificationTemplateRoutes()

	// /api/v1/webhook（支持 Emby 4.10 GET 未编码 +/& 与 POST JSON 删片二次确认 + TG Webhook 回调）
	s.mux.HandleFunc("GET /api/v1/webhook", s.handleWebhook)
	s.mux.HandleFunc("POST /api/v1/webhook", s.handleWebhook)
	s.mux.HandleFunc("GET /api/v1/webhook/{$}", s.handleWebhook)
	s.mux.HandleFunc("POST /api/v1/webhook/{$}", s.handleWebhook)
	s.mux.HandleFunc("POST /api/v1/webhook/telegram", s.handleTelegramWebhook)

	// 接线图片代理 / 外链校验私网白名单（兼容 systemconfig 与 app.env 中的 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES）
	if s.deps.Config != nil {
		notify.SetAllowedPrivateRangesResolver(func(ctx context.Context) []string {
			if val, ok := s.deps.Config.GetRuntimeEnv(ctx, "IMAGE_PROXY_ALLOWED_PRIVATE_RANGES"); ok && val != nil {
				return notify.ExtractAllowedPrivateRangeTokens(val)
			}
			if s.deps.Config.Bootstrap != nil {
				if raw := strings.TrimSpace(s.deps.Config.Bootstrap.RawLegacyEnv["IMAGE_PROXY_ALLOWED_PRIVATE_RANGES"]); raw != "" {
					return notify.ExtractAllowedPrivateRangeTokens(raw)
				}
			}
			return nil
		})
	}
}

// ==================== /api/v1/message/* & /api/v1/notification/* ====================

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	page := parseIntQuery(r, "page", 1)
	count := parseIntQuery(r, "count", 30)
	p, _ := PrincipalFromContext(r.Context())
	if p == nil || p.User == nil {
		writeDetailError(w, http.StatusUnauthorized, "未登录或令牌无效")
		return
	}
	var (
		list []db.MessageRow
		err  error
	)
	if p.IsAdmin() {
		list, err = s.deps.DB.ListMessages(r.Context(), page, count)
	} else {
		list, err = s.deps.DB.ListMessagesForUser(r.Context(), p.User.Name, strconv.FormatInt(p.User.ID, 10), page, count)
	}
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询消息记录失败")
		return
	}
	type messageAPIItem struct {
		db.MessageRow
		DateTS int64 `json:"date_ts,omitempty"`
	}
	out := make([]messageAPIItem, len(list))
	for i, row := range list {
		out[i] = messageAPIItem{
			MessageRow: row,
			DateTS:     parseServerDateToUnixMilli(row.RegTime),
		}
	}
	writeJSON(w, http.StatusOK, out)
}

type notificationHistoryItem struct {
	ID      int64  `json:"id"`
	Channel string `json:"channel,omitempty"`
	Source  string `json:"source,omitempty"`
	MType   string `json:"mtype,omitempty"`
	Title   string `json:"title,omitempty"`
	Text    string `json:"text,omitempty"`
	Image   string `json:"image,omitempty"`
	Link    string `json:"link,omitempty"`
	UserID  string `json:"userid,omitempty"`
	RegTime string `json:"reg_time,omitempty"`
	Date    string `json:"date,omitempty"`
	DateTS  int64  `json:"date_ts,omitempty"`
	Action  int    `json:"action"`
	Note    any    `json:"note,omitempty"`
	Read    bool   `json:"read"`
}

const (
	notificationReadStateConfigKey = "NotificationReadState"
	maxTrackedReadNotificationIDs  = 200
)

type notificationUserReadState struct {
	ReadBeforeID int64   `json:"read_before_id"`
	ReadAt       int64   `json:"read_at"`
	ReadIDs      []int64 `json:"read_ids,omitempty"`
}

func notificationReadUserKey(p *Principal) string {
	if p != nil && p.User != nil {
		if p.User.ID > 0 {
			return "uid:" + strconv.FormatInt(p.User.ID, 10)
		}
		if name := strings.TrimSpace(p.User.Name); name != "" {
			return "user:" + name
		}
	}
	return "default"
}

func isSystemNotificationMType(mtype string) bool {
	return mtype == "" ||
		strings.Contains(mtype, "系统") ||
		strings.Contains(mtype, "站点") ||
		strings.Contains(mtype, "插件") ||
		strings.Contains(mtype, "告警")
}

func parseConfigInt64(raw any) int64 {
	switch v := raw.(type) {
	case float64:
		return int64(v)
	case int64:
		return v
	case int:
		return int64(v)
	case json.Number:
		n, _ := v.Int64()
		return n
	}
	return 0
}

func (s *Server) loadNotificationReadStateMap(ctx context.Context) (map[string]notificationUserReadState, error) {
	out := make(map[string]notificationUserReadState)
	if s.deps.DB == nil {
		return out, nil
	}
	raw, ok, err := s.deps.DB.GetConfigRaw(ctx, notificationReadStateConfigKey)
	if err != nil {
		return nil, err
	}
	if !ok || len(strings.TrimSpace(raw)) == 0 {
		return out, nil
	}
	var parsed map[string]notificationUserReadState
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return out, nil
	}
	for k, st := range parsed {
		if len(st.ReadIDs) > 0 {
			seen := make(map[int64]struct{}, len(st.ReadIDs))
			clean := make([]int64, 0, len(st.ReadIDs))
			for _, id := range st.ReadIDs {
				if id > 0 && id > st.ReadBeforeID {
					if _, dup := seen[id]; !dup {
						seen[id] = struct{}{}
						clean = append(clean, id)
					}
				}
			}
			st.ReadIDs = clean
		}
		out[k] = st
	}
	return out, nil
}

func (s *Server) loadNotificationClearBefore(ctx context.Context) (map[string]int64, error) {
	out := map[string]int64{"all": 0, "system": 0, "media": 0}
	if s.deps.DB == nil {
		return out, nil
	}
	raw, ok, err := s.deps.DB.GetConfigRaw(ctx, "NotificationClearBefore")
	if err != nil {
		return nil, err
	}
	if !ok || len(strings.TrimSpace(raw)) == 0 {
		return out, nil
	}
	var parsed map[string]int64
	if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
		for _, k := range []string{"all", "system", "media"} {
			if v, exists := parsed[k]; exists && v > 0 {
				out[k] = v
			}
		}
		return out, nil
	}
	var generic map[string]any
	if err := json.Unmarshal([]byte(raw), &generic); err == nil {
		for _, k := range []string{"all", "system", "media"} {
			if v := parseConfigInt64(generic[k]); v > 0 {
				out[k] = v
			}
		}
	}
	return out, nil
}

func parseMessageTimeMs(regTime string) int64 {
	s := strings.TrimSpace(regTime)
	if s == "" {
		return 0
	}
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		time.RFC3339,
		"2006-01-02T15:04:05",
	} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t.UnixMilli()
		}
	}
	return 0
}

// handleGetNotificationMessages 对齐旧版 GET /api/v1/message/notification（供顶栏通知铃铛全站轮询），
// 附带按当前用户持久化的 read 状态，并在启用清理水位线时按过滤后分页补齐避免空页截断。
func (s *Server) handleGetNotificationMessages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	page := parseIntQuery(r, "page", 1)
	count := parseIntQuery(r, "count", 20)
	if page < 1 {
		page = 1
	}
	if count <= 0 || count > 200 {
		count = 20
	}
	p, _ := PrincipalFromContext(ctx)
	isAdmin := p.IsAdmin()

	clearBefore, err := s.loadNotificationClearBefore(ctx)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "读取通知清理水位线失败")
		return
	}
	allCutoff := clearBefore["all"]
	sysCutoff := clearBefore["system"]
	mediaCutoff := clearBefore["media"]
	hasCutoff := allCutoff > 0 || sysCutoff > 0 || mediaCutoff > 0

	readMap, err := s.loadNotificationReadStateMap(ctx)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "读取通知已读状态失败")
		return
	}
	readState := readMap[notificationReadUserKey(p)]
	readIDSet := make(map[int64]bool, len(readState.ReadIDs))
	for _, rid := range readState.ReadIDs {
		readIDSet[rid] = true
	}

	fetchBatch := func(batchPage, batchSize int) ([]db.MessageRow, error) {
		if isAdmin || p == nil || p.User == nil {
			return s.deps.DB.ListMessages(ctx, batchPage, batchSize)
		}
		return s.deps.DB.ListMessagesForUser(ctx, p.User.Name, strconv.FormatInt(p.User.ID, 10), batchPage, batchSize)
	}

	toHistoryItem := func(row db.MessageRow, ts int64) notificationHistoryItem {
		var isRead bool
		if row.ID > 0 && readState.ReadBeforeID > 0 {
			// 有自增主键 ID 水位线时严格按 ID 判定，彻底避免秒级 reg_time 截断导致同秒内新到达通知被误标已读
			isRead = row.ID <= readState.ReadBeforeID || readIDSet[row.ID]
		} else {
			isRead = (readState.ReadAt > 0 && ts > 0 && ts <= readState.ReadAt) || readIDSet[row.ID]
		}
		return notificationHistoryItem{
			ID:      row.ID,
			Channel: row.Channel,
			Source:  row.Source,
			MType:   row.MType,
			Title:   row.Title,
			Text:    row.Text,
			Image:   row.Image,
			Link:    row.Link,
			UserID:  row.UserID,
			RegTime: row.RegTime,
			Date:    row.RegTime,
			DateTS:  ts,
			Action:  row.Action,
			Note:    row.Note,
			Read:    isRead,
		}
	}

	shouldInclude := func(row db.MessageRow, ts int64) bool {
		if !isAdmin && p != nil && p.User != nil && row.UserID != "" && row.UserID != p.User.Name && row.UserID != strconv.FormatInt(p.User.ID, 10) {
			return false
		}
		if ts > 0 {
			if allCutoff > 0 && ts <= allCutoff {
				return false
			}
			isSystem := isSystemNotificationMType(row.MType)
			if isSystem && sysCutoff > 0 && ts <= sysCutoff {
				return false
			}
			if !isSystem && mediaCutoff > 0 && ts <= mediaCutoff {
				return false
			}
		}
		return true
	}

	out := make([]notificationHistoryItem, 0, count)
	if !hasCutoff {
		rows, err := fetchBatch(page, count)
		if err != nil {
			writeDetailError(w, http.StatusInternalServerError, "查询通知消息失败")
			return
		}
		for _, row := range rows {
			ts := parseMessageTimeMs(row.RegTime)
			if !shouldInclude(row, ts) {
				continue
			}
			out = append(out, toHistoryItem(row, ts))
		}
		writeJSON(w, http.StatusOK, out)
		return
	}

	// 启用了按分类/全量清理水位线时，按批扫描直至凑满目标页或到达安全扫描上限，防止按分类清理后出现空页截断
	batchSize := count * 2
	if batchSize < 50 {
		batchSize = 50
	}
	if batchSize > 200 {
		batchSize = 200
	}
	const maxScanBatches = 20
	maxTotal := maxScanBatches * batchSize
	if page-1 > (maxTotal-1)/count {
		writeJSON(w, http.StatusOK, out)
		return
	}
	skip := (page - 1) * count
	target := skip + count
	seenIDs := make(map[int64]struct{}, target)
	matched := 0
	for scanPage := 1; scanPage <= maxScanBatches && matched < target; scanPage++ {
		rows, err := fetchBatch(scanPage, batchSize)
		if err != nil {
			writeDetailError(w, http.StatusInternalServerError, "查询通知消息失败")
			return
		}
		allOlderThanAllCutoff := allCutoff > 0 && len(rows) > 0
		for _, row := range rows {
			if row.ID > 0 {
				if _, dup := seenIDs[row.ID]; dup {
					continue
				}
				seenIDs[row.ID] = struct{}{}
			}
			ts := parseMessageTimeMs(row.RegTime)
			if allOlderThanAllCutoff && (ts <= 0 || ts > allCutoff) {
				allOlderThanAllCutoff = false
			}
			if !shouldInclude(row, ts) {
				continue
			}
			if matched >= skip && len(out) < count {
				out = append(out, toHistoryItem(row, ts))
			}
			matched++
			if matched >= target {
				break
			}
		}
		if len(rows) < batchSize || allOlderThanAllCutoff {
			break
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// handleMarkNotificationRead 持久化当前用户的通知已读状态（支持单条 id 标记或全部已读水位线），跨浏览器/设备实时同步。
func (s *Server) handleMarkNotificationRead(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.deps.DB == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "数据库未初始化")
		return
	}
	var req struct {
		ID     int64 `json:"id"`
		UpToID int64 `json:"up_to_id"`
	}
	if r.Body != nil {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 8*1024))
		if err != nil {
			writeDetailError(w, http.StatusBadRequest, "读取请求体失败")
			return
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &req); err != nil {
				writeDetailError(w, http.StatusBadRequest, "无效的通知已读请求参数")
				return
			}
		}
	}
	if req.ID < 0 || req.UpToID < 0 {
		writeDetailError(w, http.StatusBadRequest, "通知 ID 不能为负数")
		return
	}

	p, _ := PrincipalFromContext(ctx)
	isAdmin := p.IsAdmin()
	userKey := notificationReadUserKey(p)

	var (
		maxVisibleID int64
		maxErr       error
	)
	if isAdmin || p == nil || p.User == nil {
		maxVisibleID, maxErr = s.deps.DB.MaxMessageID(ctx)
	} else {
		maxVisibleID, maxErr = s.deps.DB.MaxMessageIDForUser(ctx, p.User.Name, strconv.FormatInt(p.User.ID, 10))
	}
	if maxErr != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询最新通知水位线失败")
		return
	}

	s.notifyReadMu.Lock()
	stateMap, loadErr := s.loadNotificationReadStateMap(ctx)
	if loadErr != nil {
		s.notifyReadMu.Unlock()
		writeDetailError(w, http.StatusInternalServerError, "读取通知已读状态失败")
		return
	}
	st := stateMap[userKey]
	changed := false
	if req.ID > 0 {
		// 仅记录当前已存在的合法消息 ID，防止未来 ID 污染或越界静默预标
		if maxVisibleID > 0 && req.ID <= maxVisibleID && req.ID > st.ReadBeforeID {
			exists := false
			for _, id := range st.ReadIDs {
				if id == req.ID {
					exists = true
					break
				}
			}
			if !exists {
				st.ReadIDs = append(st.ReadIDs, req.ID)
				if len(st.ReadIDs) > maxTrackedReadNotificationIDs {
					st.ReadIDs = st.ReadIDs[len(st.ReadIDs)-maxTrackedReadNotificationIDs:]
				}
				changed = true
			}
		}
	} else if maxVisibleID > 0 {
		// 全部已读：严格封顶于服务端真实 maxVisibleID（避免伪造超大 up_to_id 永久静音），
		// 同时尊重客户端传入的较小 up_to_id（避免将尚未展示的新到达消息误标已读）
		targetID := maxVisibleID
		if req.UpToID > 0 && req.UpToID < targetID {
			targetID = req.UpToID
		}
		if targetID > st.ReadBeforeID {
			st.ReadBeforeID = targetID
			changed = true
		}
		nowMs := time.Now().UnixMilli()
		if nowMs > st.ReadAt {
			st.ReadAt = nowMs
			changed = true
		}
		if len(st.ReadIDs) > 0 {
			pruned := st.ReadIDs[:0]
			for _, id := range st.ReadIDs {
				if id > st.ReadBeforeID {
					pruned = append(pruned, id)
				}
			}
			if len(pruned) != len(st.ReadIDs) {
				st.ReadIDs = pruned
				changed = true
			}
		}
	}
	var saveErr error
	if changed {
		stateMap[userKey] = st
		saveErr = s.deps.DB.SetConfig(ctx, notificationReadStateConfigKey, stateMap)
	}
	s.notifyReadMu.Unlock()

	if saveErr != nil {
		if errors.Is(saveErr, context.Canceled) {
			return
		}
		writeDetailError(w, http.StatusInternalServerError, "保存通知已读状态失败")
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data: map[string]any{
			"read_before_id": st.ReadBeforeID,
			"read_at":        st.ReadAt,
			"read_ids":       st.ReadIDs,
		},
	})
}

// handleClearNotificationMessages 对齐旧版 DELETE /api/v1/message/notification（记录清理水位线）。
func (s *Server) handleClearNotificationMessages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.deps.DB == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "数据库未初始化")
		return
	}
	scope := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("scope")))
	if scope == "" {
		scope = "all"
	}
	if scope != "all" && scope != "system" && scope != "media" {
		writeDetailError(w, http.StatusBadRequest, "无效的通知清理范围，仅支持 all/system/media")
		return
	}
	s.notifyReadMu.Lock()
	val, loadErr := s.loadNotificationClearBefore(ctx)
	var saveErr error
	if loadErr == nil {
		val[scope] = time.Now().UnixMilli()
		saveErr = s.deps.DB.SetConfig(ctx, "NotificationClearBefore", val)
	}
	s.notifyReadMu.Unlock()

	if loadErr != nil {
		writeDetailError(w, http.StatusInternalServerError, "读取通知清理水位线失败")
		return
	}
	if saveErr != nil {
		writeDetailError(w, http.StatusInternalServerError, "记录通知清理水位线失败")
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data:    map[string]any{"clear_before": val},
	})
}

const maxWebMessageFieldBytes = 16 * 1024

func (s *Server) handlePostWebMessage(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	var req struct {
		Title   string `json:"title"`
		Text    string `json:"text"`
		Content string `json:"content"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "消息格式无效")
		return
	}
	title := strings.TrimSpace(req.Title)
	content := strings.TrimSpace(req.Text)
	if content == "" {
		content = strings.TrimSpace(req.Content)
	}
	if title == "" && content == "" {
		writeDetailError(w, http.StatusBadRequest, "消息标题和内容不能同时为空")
		return
	}
	if len(title) > maxWebMessageFieldBytes || len(content) > maxWebMessageFieldBytes {
		writeDetailError(w, http.StatusBadRequest, "消息单字段长度不能超过 16KB")
		return
	}
	uname := ""
	if p != nil && p.User != nil {
		uname = p.User.Name
	}
	if err := s.deps.DB.InsertMessage(r.Context(), &db.MessageRow{
		Channel: "web", Source: uname, MType: "交互", Title: title, Text: content, UserID: uname, Action: 0,
	}); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(r.Context(), "持久化 Web 消息失败",
				"user", uname,
				"title", title,
				"error", err.Error(),
			)
		}
		writeJSON(w, http.StatusInternalServerError, APIResponse{
			Success: false,
			Message: "保存消息失败，请稍后重试",
		})
		return
	}
	if s.deps.Bus != nil {
		s.deps.Bus.Publish(r.Context(), domain.EventMessageAction, map[string]any{"channel": "web", "user": uname, "title": title, "text": content})
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func (s *Server) handleListNotificationTemplates(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: s.deps.TemplateSandbox.ListBuiltins()})
}

func (s *Server) handlePreviewNotificationTemplate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TitleTemplate string         `json:"title_template"`
		TextTemplate  string         `json:"text_template"`
		Variables     map[string]any `json:"variables,omitempty"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "模板预览参数无效")
		return
	}
	vars := req.Variables
	if len(vars) == 0 {
		vars = notify.DefaultPreviewSampleVars()
	}
	preview, err := s.deps.TemplateSandbox.Preview(req.TitleTemplate, req.TextTemplate, vars)
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: preview})
}

// ==================== /api/v1/webhook (Emby 删片确认 + TG Webhook) ====================

func extractWebhookTokens(r *http.Request) []string {
	var out []string
	for _, raw := range []string{
		r.URL.Query().Get("token"),
		r.URL.Query().Get("apikey"),
		r.Header.Get("X-API-Key"),
		extractBearerToken(r),
	} {
		if tok := strings.TrimSpace(raw); tok != "" {
			out = append(out, tok)
		}
	}
	return out
}

func (s *Server) configuredAPIToken(ctx context.Context) string {
	if s.deps.Config != nil && s.deps.Config.Bootstrap != nil {
		if tok := strings.TrimSpace(s.deps.Config.Bootstrap.GetAPIToken()); tok != "" {
			return tok
		}
	}
	if s.deps.DB != nil {
		if raw, ok, err := s.deps.DB.GetConfig(ctx, config.EnvConfigKeyPrefix+"API_TOKEN"); err == nil && ok {
			if tok, ok2 := raw.(string); ok2 && strings.TrimSpace(tok) != "" {
				return strings.TrimSpace(tok)
			}
		}
	}
	return ""
}

func (s *Server) verifyWebhookAPIToken(ctx context.Context, tok string) bool {
	trimmed := strings.TrimSpace(tok)
	if trimmed == "" || strings.HasPrefix(trimmed, "mpm_") {
		return false
	}
	if s.deps.Auth != nil {
		return s.deps.Auth.VerifyAPIToken(trimmed)
	}
	expected := s.configuredAPIToken(ctx)
	if expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(trimmed), []byte(expected)) == 1
}

func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	hasAPIToken := s.configuredAPIToken(ctx) != "" || (s.deps.Config == nil && s.deps.Auth != nil)
	if !hasAPIToken {
		writeDetailError(w, http.StatusUnauthorized, "Webhook 未配置 API_TOKEN 鉴权密钥")
		return
	}
	tokens := extractWebhookTokens(r)
	if len(tokens) == 0 {
		writeDetailError(w, http.StatusUnauthorized, "Webhook 缺少有效鉴权 token")
		return
	}
	for _, tok := range tokens {
		if !s.verifyWebhookAPIToken(ctx, tok) {
			writeDetailError(w, http.StatusUnauthorized, "Webhook token 校验不通过")
			return
		}
	}
	ev, err := mediaserver.ParseHTTPWebhook(r)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.deps.Bus != nil && ev != nil {
		s.deps.Bus.Publish(ctx, domain.EventWebhookReceived, ev)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func (s *Server) handleTelegramWebhook(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tgCli := s.telegramClient()
	secretHeader := r.Header.Get("X-Telegram-Bot-Api-Secret-Token")
	if tgCli != nil && tgCli.HasWebhookSecret() {
		if !tgCli.VerifyWebhookSecret(secretHeader) {
			writeDetailError(w, http.StatusUnauthorized, "Telegram Webhook Secret 校验不通过")
			return
		}
	} else {
		if s.configuredAPIToken(ctx) == "" && !(s.deps.Config == nil && s.deps.Auth != nil) {
			writeDetailError(w, http.StatusUnauthorized, "Telegram Webhook 未配置鉴权密钥")
			return
		}
		tokens := extractWebhookTokens(r)
		if len(tokens) == 0 {
			writeDetailError(w, http.StatusUnauthorized, "Telegram Webhook 缺少有效鉴权 token")
			return
		}
		for _, tok := range tokens {
			if !s.verifyWebhookAPIToken(ctx, tok) {
				writeDetailError(w, http.StatusUnauthorized, "Telegram Webhook token 校验不通过")
				return
			}
		}
	}

	if tgCli == nil || s.deps.TelegramHandler == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: true})
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 2*1024*1024))
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, "读取 Telegram Webhook 请求体失败")
		return
	}
	if err := tgCli.HandleVerifiedWebhookUpdate(ctx, body, *s.deps.TelegramHandler); err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}
