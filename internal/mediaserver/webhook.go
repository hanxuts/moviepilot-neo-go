package mediaserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// DeleteActionCallback 由 L4 装配实际删除本地 STRM 与可选删除 115 云端文件的执行回调。
type DeleteActionCallback func(ctx context.Context, rec *DeleteConfirmRecord, deleteCloud bool) error

// SyncDeleteMode 定义收到 Emby 删片事件后的处理模式。
const (
	SyncDeleteModeConfirm  = "confirm"   // 写入待确认列表 + TG 三按钮审批（默认最安全）
	SyncDeleteModeAutoStrm = "auto_strm" // 自动安全删除本地 STRM，保留 115 云端与外挂字幕
	SyncDeleteModeAutoBoth = "auto_both" // 自动同步删除本地 STRM 与 115 云端源文件
)

// SyncDeletePolicy 定义同步删除策略（支持运行期热更新）。
type SyncDeletePolicy struct {
	Enabled          bool     `json:"enabled"`
	Mode             string   `json:"mode"`                         // confirm | auto_strm | auto_both
	NotifyTelegram   bool     `json:"notify_telegram"`              // 是否发送 TG 通知
	SkipVirtual      bool     `json:"skip_virtual"`                 // 是否自动忽略 Emby 虚拟占位条目 (item_isvirtual=true)
	EmbyPathPrefix   string   `json:"emby_path_prefix"`             // 可选：Emby 内部 STRM 根路径前缀（如 /media/strm）
	LocalStrmRoot    string   `json:"local_strm_root"`              // 本机 STRM 输出根目录（用于前缀映射）
	AllowedStrmRoots []string `json:"allowed_strm_roots,omitempty"` // 允许同步删除的全部合法本地 STRM 根目录（含多映射目录）
}

func (pol SyncDeletePolicy) effectiveAllowedStrmRoots() []string {
	var roots []string
	seen := make(map[string]bool)
	add := func(r string) {
		trimmed := strings.TrimRight(strings.TrimSpace(r), "/")
		if trimmed == "" || domain.HasDotDotSegment(trimmed) {
			return
		}
		clean := filepath.Clean(trimmed)
		if !filepath.IsAbs(clean) || clean == "/" || clean == "." {
			return
		}
		if !seen[clean] {
			seen[clean] = true
			roots = append(roots, clean)
		}
	}
	add(pol.LocalStrmRoot)
	for _, r := range pol.AllowedStrmRoots {
		add(r)
	}
	return roots
}

// NormalizeSyncDeleteMode 规范化同步删除模式，未知值回退到 confirm。
func NormalizeSyncDeleteMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case SyncDeleteModeAutoStrm:
		return SyncDeleteModeAutoStrm
	case SyncDeleteModeAutoBoth:
		return SyncDeleteModeAutoBoth
	default:
		return SyncDeleteModeConfirm
	}
}

const (
	defaultDeleteExecTimeout         = 10 * time.Minute
	defaultStatusUpdateTimeout       = 10 * time.Second
	defaultNotifyTimeout             = 15 * time.Second
	defaultStaleExecutingThreshold   = 15 * time.Minute
	defaultAsyncAutoDeleteWaitWindow = 1500 * time.Millisecond
)

// WebhookProcessor 统一解析 Emby / Jellyfin / Plex Webhook（支持 POST JSON、POST Form 与 GET 未编码 +/& 兼容），
// 并按 SyncDeletePolicy 驱动 Emby 同步删除（待确认审批 / 自动仅删 STRM / 自动同步删云端）。
type WebhookProcessor struct {
	mu                      sync.RWMutex
	claimMu                 sync.Mutex
	inFlight                map[int64]string // confirmID -> targetKey
	inFlightTargets         map[string]int64 // targetKey -> confirmID
	persistFailedIDs        map[int64]bool   // 已完成删片但 executed 落库失败的记录（按 BUG-242 保留 executing 防重入）
	lifecycleMu             sync.Mutex
	baseCtx                 context.Context
	shutdownCtx             context.Context
	shutdownCancel          context.CancelFunc
	bgWG                    sync.WaitGroup
	policy                  SyncDeletePolicy
	policyConfigured        bool
	DeleteConfirmEnabled    bool          // 兼容旧字段；调用 SetSyncDeletePolicy 后以 policy 为准
	ExecTimeout             time.Duration // 单次同步删除最大执行超时（默认 10 分钟，避免整季删除被短请求掐断）
	StatusUpdateTimeout     time.Duration // 状态落库与失败回滚的独立超时上下文（默认 10 秒）
	StaleExecutingThreshold time.Duration // 运行时僵尸 executing 超期自愈阈值（默认 15 分钟）
	AsyncAutoDelete         bool          // true 时自动同步删除在后台受控 goroutine 中执行，快速响应 Webhook 防止客户端 20s 断连重发
	AsyncAutoDeleteWait     time.Duration // AsyncAutoDelete 模式下短同步等待窗口（<=0 时默认 1.5s，单集快删可当次返回结果）
	AsyncApproveWait        time.Duration // 手动审批等待窗口（>0 时长耗时整季删除超时后先返回 executing，后台继续完成）
	ConfirmStore            DeleteConfirmStore
	StrmStore               domain.StrmMetaStore
	FindStrmsByPrefix       func(ctx context.Context, pathPrefix string) ([]domain.StrmRecord, error)
	SelfDeleteSuppressor    *SelfDeleteSuppressor
	Notifier                domain.NotificationSender
	Publisher               domain.EventPublisher
	OnExecuteDelete         DeleteActionCallback
	Logger                  *slog.Logger
}

// SetBaseContext 绑定应用生命周期上下文；应用退出时会自动取消在途删除任务并触发干净回滚。
func (p *WebhookProcessor) SetBaseContext(ctx context.Context) {
	if p == nil {
		return
	}
	p.lifecycleMu.Lock()
	p.baseCtx = ctx
	p.lifecycleMu.Unlock()
}

func (p *WebhookProcessor) ensureLifecycleContexts() (context.Context, context.Context) {
	p.lifecycleMu.Lock()
	defer p.lifecycleMu.Unlock()
	if p.shutdownCtx == nil {
		p.shutdownCtx, p.shutdownCancel = context.WithCancel(context.Background())
	}
	return p.baseCtx, p.shutdownCtx
}

func (p *WebhookProcessor) deleteExecTimeout() time.Duration {
	if p != nil && p.ExecTimeout > 0 {
		return p.ExecTimeout
	}
	return defaultDeleteExecTimeout
}

func (p *WebhookProcessor) statusUpdateTimeout() time.Duration {
	if p != nil && p.StatusUpdateTimeout > 0 {
		return p.StatusUpdateTimeout
	}
	return defaultStatusUpdateTimeout
}

func (p *WebhookProcessor) staleExecutingThreshold() time.Duration {
	if p != nil && p.StaleExecutingThreshold > 0 {
		return p.StaleExecutingThreshold
	}
	return defaultStaleExecutingThreshold
}

func (p *WebhookProcessor) asyncAutoDeleteWait() time.Duration {
	if p != nil && p.AsyncAutoDeleteWait > 0 {
		return p.AsyncAutoDeleteWait
	}
	return defaultAsyncAutoDeleteWaitWindow
}

// newDeleteExecContext 构造脱离 HTTP 请求取消、保留日志 trace 值且受应用生命周期与充裕超时管控的删除执行上下文。
func (p *WebhookProcessor) newDeleteExecContext(reqCtx context.Context) (context.Context, context.CancelFunc) {
	if reqCtx == nil {
		reqCtx = context.Background()
	}
	detached := context.WithoutCancel(reqCtx)
	execCtx, cancel := context.WithTimeout(detached, p.deleteExecTimeout())
	baseCtx, shutdownCtx := p.ensureLifecycleContexts()

	var stopBase, stopShutdown func() bool
	if baseCtx != nil && baseCtx.Done() != nil {
		stopBase = context.AfterFunc(baseCtx, cancel)
	}
	if shutdownCtx != nil && shutdownCtx.Done() != nil {
		stopShutdown = context.AfterFunc(shutdownCtx, cancel)
	}
	return execCtx, func() {
		if stopBase != nil {
			stopBase()
		}
		if stopShutdown != nil {
			stopShutdown()
		}
		cancel()
	}
}

// newStatusPersistContext 构造独立于已取消业务上下文的状态持久化/回滚上下文（默认 10s 超时）。
func (p *WebhookProcessor) newStatusPersistContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(parent), p.statusUpdateTimeout())
}

// newNotifyContext 构造独立的异步通知发送上下文（默认 15s 超时）。
func (p *WebhookProcessor) newNotifyContext(parent context.Context) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	return context.WithTimeout(context.WithoutCancel(parent), defaultNotifyTimeout)
}

// WaitBackground 等待全部后台同步删除 goroutine 执行完毕（受 ctx 超时管控）。
func (p *WebhookProcessor) WaitBackground(ctx context.Context) error {
	if p == nil {
		return nil
	}
	done := make(chan struct{})
	go func() {
		p.bgWG.Wait()
		close(done)
	}()
	if ctx == nil {
		<-done
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Shutdown 优雅停机：通知在途后台删除任务安全取消并等待其完成独立上下文回滚。
func (p *WebhookProcessor) Shutdown(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.lifecycleMu.Lock()
	cancel := p.shutdownCancel
	p.lifecycleMu.Unlock()
	if cancel != nil {
		cancel()
	}
	return p.WaitBackground(ctx)
}

// InFlightIDs 返回当前进程内正在执行的同步删除确认单 ID 列表。
func (p *WebhookProcessor) InFlightIDs() []int64 {
	if p == nil {
		return nil
	}
	p.claimMu.Lock()
	defer p.claimMu.Unlock()
	if len(p.inFlight) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(p.inFlight))
	for id := range p.inFlight {
		ids = append(ids, id)
	}
	return ids
}

// IsInFlight 判断指定确认单是否仍在当前进程内存中活跃执行。
func (p *WebhookProcessor) IsInFlight(id int64) bool {
	if p == nil || id <= 0 {
		return false
	}
	p.claimMu.Lock()
	_, ok := p.inFlight[id]
	p.claimMu.Unlock()
	return ok
}

func (p *WebhookProcessor) excludedRecoveryIDs(allowInFlightID int64) []int64 {
	p.claimMu.Lock()
	defer p.claimMu.Unlock()
	seen := make(map[int64]bool, len(p.inFlight)+len(p.persistFailedIDs))
	ids := make([]int64, 0, len(p.inFlight)+len(p.persistFailedIDs))
	for id := range p.inFlight {
		if allowInFlightID > 0 && id == allowInFlightID {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	// persistFailedIDs 严格无条件排除（含 allowInFlightID），防止 BUG-242 已删片但落库失败的记录被恢复重入
	for id := range p.persistFailedIDs {
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	return ids
}

func (p *WebhookProcessor) markPersistFailed(id int64) {
	p.claimMu.Lock()
	if p.persistFailedIDs == nil {
		p.persistFailedIDs = make(map[int64]bool)
	}
	p.persistFailedIDs[id] = true
	p.claimMu.Unlock()
}

// RecoverExecutingOnStartup 服务启动自愈：将旧进程崩溃或异常遗留的全部 executing 状态记录复位为 pending。
func (p *WebhookProcessor) RecoverExecutingOnStartup(ctx context.Context) (int64, error) {
	if p == nil || p.ConfirmStore == nil {
		return 0, nil
	}
	recoveryStore, ok := p.ConfirmStore.(DeleteConfirmRecoveryStore)
	if !ok {
		return 0, nil
	}
	rCtx, cancel := p.newStatusPersistContext(ctx)
	defer cancel()
	n, err := recoveryStore.ResetAllExecuting(rCtx)
	if err != nil {
		if p.Logger != nil {
			p.Logger.WarnContext(rCtx, "启动自愈残留 executing 同步删除记录失败", "error", err.Error())
		}
		return 0, err
	}
	if n > 0 && p.Logger != nil {
		p.Logger.InfoContext(rCtx, fmt.Sprintf("服务启动自愈：已将 %d 条残留 executing 状态的 Emby 同步删除记录重置为待确认", n),
			"recovered_count", n)
	}
	return n, nil
}

// RecoverStaleExecuting 运行时超期僵尸自愈：将超期且不在活跃执行集合中的 executing 记录安全复位为 pending。
func (p *WebhookProcessor) RecoverStaleExecuting(ctx context.Context) (int64, error) {
	return p.recoverStaleExecuting(ctx, 0)
}

func (p *WebhookProcessor) recoverStaleExecuting(ctx context.Context, allowInFlightID int64) (int64, error) {
	if p == nil || p.ConfirmStore == nil {
		return 0, nil
	}
	recoveryStore, ok := p.ConfirmStore.(DeleteConfirmRecoveryStore)
	if !ok {
		return 0, nil
	}
	olderThan := time.Now().UTC().Add(-p.staleExecutingThreshold())
	exclude := p.excludedRecoveryIDs(allowInFlightID)
	rCtx, cancel := p.newStatusPersistContext(ctx)
	defer cancel()
	n, err := recoveryStore.ResetStaleExecuting(rCtx, olderThan, exclude)
	if err != nil {
		if p.Logger != nil {
			p.Logger.WarnContext(rCtx, "运行时自愈超期 executing 同步删除记录失败", "error", err.Error())
		}
		return 0, err
	}
	if n > 0 && p.Logger != nil {
		p.Logger.WarnContext(rCtx, fmt.Sprintf("运行时僵尸自愈：已将 %d 条超期卡死的 executing 同步删除记录重置为待确认", n),
			"recovered_count", n, "threshold_sec", int(p.staleExecutingThreshold().Seconds()))
	}
	return n, nil
}

func deleteTargetDedupKey(rec *DeleteConfirmRecord) string {
	if rec == nil {
		return ""
	}
	if sp := strings.TrimSpace(rec.StrmPath); sp != "" {
		return "strm:" + filepath.Clean(sp)
	}
	if iid := strings.TrimSpace(rec.ItemID); iid != "" {
		return "item:" + strings.TrimSpace(rec.ServerName) + "|" + iid
	}
	return ""
}

// SetSyncDeletePolicy 线程安全地热更新同步删除策略。
func (p *WebhookProcessor) SetSyncDeletePolicy(pol SyncDeletePolicy) {
	if p == nil {
		return
	}
	pol.Mode = NormalizeSyncDeleteMode(pol.Mode)
	pol.EmbyPathPrefix = strings.TrimRight(strings.TrimSpace(pol.EmbyPathPrefix), "/")
	pol.LocalStrmRoot = strings.TrimRight(strings.TrimSpace(pol.LocalStrmRoot), "/")
	if len(pol.AllowedStrmRoots) > 0 {
		cleanedRoots := make([]string, 0, len(pol.AllowedStrmRoots))
		for _, r := range pol.AllowedStrmRoots {
			if tr := strings.TrimRight(strings.TrimSpace(r), "/"); tr != "" {
				cleanedRoots = append(cleanedRoots, tr)
			}
		}
		pol.AllowedStrmRoots = cleanedRoots
	}
	p.mu.Lock()
	// B-13：当配置刷新未显式传入 AllowedStrmRoots 且 LocalStrmRoot 未变更时，原子保留现有多目录白名单，
	// 避免刷新窗口期瞬态丢失 AllowedStrmRoots 导致合法多映射目录被误判越界拦截。
	if pol.AllowedStrmRoots == nil && p.policyConfigured && len(p.policy.AllowedStrmRoots) > 0 && pol.LocalStrmRoot == p.policy.LocalStrmRoot {
		pol.AllowedStrmRoots = append([]string(nil), p.policy.AllowedStrmRoots...)
	}
	p.policy = pol
	p.policyConfigured = true
	p.DeleteConfirmEnabled = pol.Enabled
	p.mu.Unlock()
}

// GetSyncDeletePolicy 返回当前生效的同步删除策略（未显式设置时平滑兼容 DeleteConfirmEnabled）。
func (p *WebhookProcessor) GetSyncDeletePolicy() SyncDeletePolicy {
	if p == nil {
		return SyncDeletePolicy{Enabled: true, Mode: SyncDeleteModeConfirm, NotifyTelegram: true, SkipVirtual: true}
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	if p.policyConfigured {
		return p.policy
	}
	return SyncDeletePolicy{
		Enabled:        p.DeleteConfirmEnabled,
		Mode:           SyncDeleteModeConfirm,
		NotifyTelegram: true,
		SkipVirtual:    true,
	}
}

// ParseHTTPWebhook 解析 Emby / Jellyfin HTTP Webhook 请求：
// - POST application/json：直接解析 JSON 正文；
// - POST multipart/form-data 或 x-www-form-urlencoded：提取 data 字段 JSON；
// - GET 请求：按已知键名边界无损解析 RawQuery，绝不把片名/路径里的 '+' 变空格、绝不被 '&' 截断！
func ParseHTTPWebhook(r *http.Request) (*WebhookEvent, error) {
	source := strings.TrimSpace(r.URL.Query().Get("source"))
	if r.Method == http.MethodGet {
		ev, err := ParseEmbyGetRawQuery(r.URL.RawQuery)
		if err != nil {
			return nil, err
		}
		if ev != nil && source != "" {
			ev.ServerName = source
		}
		return ev, nil
	}

	ct := strings.ToLower(r.Header.Get("Content-Type"))

	// POST multipart/form-data：使用 MultipartReader 流式逐 part 读取，
	// 跳过 Plex >2MB thumb 等大二进制 part，同时兼容 Emby 4.8 带 filename 的文件型 data part。
	if strings.Contains(ct, "multipart/form-data") {
		mr, err := r.MultipartReader()
		if err != nil {
			return nil, err
		}
		const maxJSONPartBytes = 2 << 20
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			name := strings.ToLower(strings.TrimSpace(part.FormName()))
			if name == "data" || name == "payload" {
				partData, rerr := io.ReadAll(io.LimitReader(part, maxJSONPartBytes+1))
				_ = part.Close()
				if rerr != nil {
					return nil, rerr
				}
				if len(partData) > maxJSONPartBytes {
					return nil, fmt.Errorf("webhook %s 字段超过 2MB 上限", name)
				}
				if len(strings.TrimSpace(string(partData))) > 0 {
					return parseWebhookJSON(partData, source)
				}
				continue
			}
			_, _ = io.Copy(io.Discard, part)
			_ = part.Close()
		}
		if r.URL.RawQuery != "" {
			ev, err := ParseEmbyGetRawQuery(r.URL.RawQuery)
			if err == nil && ev != nil && source != "" {
				ev.ServerName = source
			}
			return ev, err
		}
		return nil, nil
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		return nil, err
	}

	// POST x-www-form-urlencoded 中的 data=<json> 或 payload=<json>
	if strings.Contains(ct, "application/x-www-form-urlencoded") {
		trimmed := strings.TrimSpace(string(body))
		if trimmed != "" {
			// 兼容误传 x-www-form-urlencoded Content-Type 但正文为原样 JSON 对象的请求
			if strings.HasPrefix(trimmed, "{") {
				return parseWebhookJSON([]byte(trimmed), source)
			}
			// 兼容 Emby ScripterX web:post 等直接拼接 <field>=<rawJSON>（未 URL 编码）的单字段表单
			if rawJSON, ok := extractUnencodedFormJSON(trimmed); ok {
				return parseWebhookJSON([]byte(rawJSON), source)
			}
			vals, err := url.ParseQuery(string(body))
			if err != nil {
				return nil, fmt.Errorf("解析 x-www-form-urlencoded webhook 表单失败: %w", err)
			}
			if data := vals.Get("data"); data != "" {
				return parseWebhookJSON([]byte(data), source)
			}
			if payload := vals.Get("payload"); payload != "" {
				return parseWebhookJSON([]byte(payload), source)
			}
			return nil, fmt.Errorf("webhook 表单缺少 data 或 payload 字段")
		}
	}
	// 默认按 POST JSON 解析
	if len(strings.TrimSpace(string(body))) > 0 {
		return parseWebhookJSON(body, source)
	}
	// 若 POST 空正文但携带 query 参数，兼容回退 GET 解析
	if r.URL.RawQuery != "" {
		ev, err := ParseEmbyGetRawQuery(r.URL.RawQuery)
		if err == nil && ev != nil && source != "" {
			ev.ServerName = source
		}
		return ev, err
	}
	return nil, nil
}

// extractUnencodedFormJSON 识别并提取未 URL 编码的单字段原样 JSON（如 Emby ScripterX web:post 的 data={...}）。
// 仅当表单为单个已知 JSON 字段（data 或 payload）且值以 '{' 开头并通过 json.Valid 校验时才原样提取，
// 以免破坏标准 URL 编码表单与多字段表单。
func extractUnencodedFormJSON(trimmedBody string) (string, bool) {
	eq := strings.IndexByte(trimmedBody, '=')
	if eq <= 0 {
		return "", false
	}
	field := strings.TrimSpace(trimmedBody[:eq])
	if field != "data" && field != "payload" {
		return "", false
	}
	candidate := strings.TrimSpace(trimmedBody[eq+1:])
	if !strings.HasPrefix(candidate, "{") || !json.Valid([]byte(candidate)) {
		return "", false
	}
	return candidate, true
}

// ParseEmbyGetRawQuery 无损解析 Emby GET Webhook RawQuery，
// 完整保留未编码 '+'（如 Disney+ / HDR10+）与路径/片名中的裸 '&'（如 Fast & Furious）。
func ParseEmbyGetRawQuery(rawQuery string) (*WebhookEvent, error) {
	if strings.TrimSpace(rawQuery) == "" {
		return nil, nil
	}
	knownKeys := map[string]bool{
		"token": true, "apikey": true, "source": true, "slug": true, "server": true,
		"event": true, "item_id": true, "itemid": true,
		"item_name": true, "itemname": true, "name": true,
		"item_path": true, "itempath": true, "path": true,
		"item_type": true, "itemtype": true, "media_type": true,
		"item_isvirtual": true, "year": true, "season_id": true, "episode_id": true, "mp_sync_del": true,
		"tmdb_id": true, "tmdbid": true, "user_name": true, "username": true,
		"server_name": true, "servername": true, "client": true,
		"device_name": true, "data": true,
	}

	rawMap := make(map[string]string)
	segments := strings.Split(rawQuery, "&")
	var currentKey string
	for _, seg := range segments {
		if eq := strings.IndexByte(seg, '='); eq > 0 {
			lk := strings.ToLower(seg[:eq])
			if knownKeys[lk] {
				currentKey = lk
				rawMap[currentKey] = seg[eq+1:]
				continue
			}
		}
		if currentKey != "" {
			rawMap[currentKey] += "&" + seg
		}
	}

	decodePreservingPlus := func(v string) string {
		if p, err := url.PathUnescape(v); err == nil {
			return p
		}
		return v
	}

	// 若 GET 携带 data=<json>
	if rawData, ok := rawMap["data"]; ok && strings.TrimSpace(rawData) != "" {
		decoded := decodePreservingPlus(rawData)
		return parseWebhookJSON([]byte(decoded), decodePreservingPlus(rawMap["source"]))
	}

	eventName := decodePreservingPlus(rawMap["event"])
	if eventName == "" {
		return nil, nil
	}
	itemName := firstNonEmpty(
		decodePreservingPlus(rawMap["item_name"]),
		decodePreservingPlus(rawMap["itemname"]),
		decodePreservingPlus(rawMap["name"]),
	)
	itemPath := firstNonEmpty(
		decodePreservingPlus(rawMap["item_path"]),
		decodePreservingPlus(rawMap["itempath"]),
		decodePreservingPlus(rawMap["path"]),
	)
	itemID := firstNonEmpty(
		decodePreservingPlus(rawMap["item_id"]),
		decodePreservingPlus(rawMap["itemid"]),
	)
	serverName := firstNonEmpty(
		decodePreservingPlus(rawMap["source"]),
		decodePreservingPlus(rawMap["server"]),
		decodePreservingPlus(rawMap["server_name"]),
		decodePreservingPlus(rawMap["servername"]),
		decodePreservingPlus(rawMap["slug"]),
	)

	rawAny := make(map[string]any, len(rawMap))
	for k, v := range rawMap {
		if k == "token" || k == "apikey" {
			continue // 绝不留存明文鉴权 token
		}
		rawAny[k] = decodePreservingPlus(v)
	}
	return &WebhookEvent{
		Channel:    ServerTypeEmby,
		ServerName: serverName,
		Event:      eventName,
		ItemID:     itemID,
		ItemName:   itemName,
		ItemPath:   itemPath,
		ItemType:   firstNonEmpty(decodePreservingPlus(rawMap["item_type"]), decodePreservingPlus(rawMap["itemtype"])),
		MediaType:  decodePreservingPlus(rawMap["media_type"]),
		TMDBID:     firstNonEmpty(decodePreservingPlus(rawMap["tmdb_id"]), decodePreservingPlus(rawMap["tmdbid"])),
		UserName:   firstNonEmpty(decodePreservingPlus(rawMap["user_name"]), decodePreservingPlus(rawMap["username"])),
		Client:     decodePreservingPlus(rawMap["client"]),
		DeviceName: decodePreservingPlus(rawMap["device_name"]),
		Raw:        rawAny,
	}, nil
}

func parseWebhookJSON(raw []byte, source string) (*WebhookEvent, error) {
	var msg map[string]any
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil, err
	}
	if len(msg) == 0 {
		return nil, nil
	}

	// Jellyfin 格式（NotificationType）
	if nt, ok := msg["NotificationType"].(string); ok && nt != "" {
		itemName := strFromMap(msg, "Name")
		seriesName := strFromMap(msg, "SeriesName")
		mediaType := strFromMap(msg, "ItemType")
		if seriesName != "" {
			if itemName == "" {
				itemName = seriesName
			} else if strings.EqualFold(mediaType, "Episode") && !strings.HasPrefix(itemName, seriesName) {
				itemName = fmt.Sprintf("%s %s", seriesName, itemName)
			}
		}
		ev := &WebhookEvent{
			Channel:    ServerTypeJellyfin,
			ServerName: firstNonEmpty(source, strFromMap(msg, "ServerName")),
			Event:      nt,
			ItemID:     strFromMap(msg, "ItemId"),
			ItemName:   itemName,
			MediaType:  mediaType,
			ItemPath:   firstNonEmpty(strFromMap(msg, "ItemPath"), strFromMap(msg, "Path"), strFromMap(msg, "FilePath")),
			TMDBID:     firstNonEmpty(lookupProviderIDAny(msg, "Provider_tmdb"), strFromMap(msg, "Provider_tmdb")),
			SeriesID:   firstNonEmpty(strFromMap(msg, "SeriesId"), strFromMap(msg, "SeriesID")),
			SeasonID:   firstNonEmpty(strFromMap(msg, "SeasonNumber"), strFromMap(msg, "SeasonNumber00"), strFromMap(msg, "SeasonId")),
			EpisodeID:  firstNonEmpty(strFromMap(msg, "EpisodeNumber"), strFromMap(msg, "EpisodeNumber00"), strFromMap(msg, "EpisodeId")),
			UserName:   strFromMap(msg, "NotificationUsername"),
			Client:     strFromMap(msg, "ClientName"),
			DeviceName: strFromMap(msg, "DeviceName"),
			Raw:        msg,
		}
		if ev.MediaType == "Episode" || ev.MediaType == "Series" || ev.MediaType == "Season" {
			ev.ItemType = "TV"
		} else {
			ev.ItemType = "MOV"
		}
		return ev, nil
	}

	// Emby 4.x 格式（Event + Item + Server + User + Session）
	if eventType, ok := msg["Event"].(string); ok && eventType != "" {
		ev := &WebhookEvent{
			Channel:    ServerTypeEmby,
			ServerName: source,
			Event:      eventType,
			Raw:        msg,
		}
		if srv, ok := msg["Server"].(map[string]any); ok && ev.ServerName == "" {
			ev.ServerName = strFromMap(srv, "Name")
		}
		if usr, ok := msg["User"].(map[string]any); ok {
			ev.UserName = strFromMap(usr, "Name")
		}
		if sess, ok := msg["Session"].(map[string]any); ok {
			ev.IP = strFromMap(sess, "RemoteEndPoint")
			ev.Client = strFromMap(sess, "Client")
			ev.DeviceName = strFromMap(sess, "DeviceName")
		}
		if item, ok := msg["Item"].(map[string]any); ok {
			ev.ItemID = strFromMap(item, "Id")
			ev.ItemPath = strFromMap(item, "Path")
			ev.MediaType = strFromMap(item, "Type")
			ev.SeriesID = strFromMap(item, "SeriesId")
			switch ev.MediaType {
			case "Episode", "Series", "Season":
				ev.ItemType = "TV"
				seriesName := strFromMap(item, "SeriesName")
				if seriesName != "" {
					ev.ItemName = fmt.Sprintf("%s %s", seriesName, strFromMap(item, "Name"))
				} else {
					ev.ItemName = strFromMap(item, "Name")
				}
			default:
				ev.ItemType = "MOV"
				ev.ItemName = strFromMap(item, "Name")
			}
			if pids, ok := item["ProviderIds"].(map[string]any); ok {
				ev.TMDBID = lookupProviderIDAny(pids, "Tmdb")
			}
		}
		return ev, nil
	}

	// Plex Webhook 格式（event + Metadata + Server + Account + Player）
	if eventType, ok := msg["event"].(string); ok && eventType != "" {
		ev := &WebhookEvent{
			Channel:    ServerTypePlex,
			ServerName: source,
			Event:      eventType,
			Raw:        msg,
		}
		if srv, ok := msg["Server"].(map[string]any); ok && ev.ServerName == "" {
			ev.ServerName = strFromMap(srv, "title")
		}
		if acc, ok := msg["Account"].(map[string]any); ok {
			ev.UserName = strFromMap(acc, "title")
		}
		if player, ok := msg["Player"].(map[string]any); ok {
			playerTitle := strFromMap(player, "title")
			ev.DeviceName = playerTitle
			ev.Client = playerTitle
			ev.IP = strFromMap(player, "publicAddress")
		}
		if md, ok := msg["Metadata"].(map[string]any); ok {
			ev.ItemID = strFromMap(md, "ratingKey")
			ev.ItemName = strFromMap(md, "title")
			ev.MediaType = strFromMap(md, "type")
			ev.SeasonID = strFromMap(md, "parentIndex")
			ev.EpisodeID = strFromMap(md, "index")
			switch strings.ToLower(strings.TrimSpace(ev.MediaType)) {
			case "episode", "show", "season":
				ev.ItemType = "TV"
				if gp := strFromMap(md, "grandparentTitle"); gp != "" && ev.ItemName != "" && !strings.HasPrefix(ev.ItemName, gp) {
					ev.ItemName = fmt.Sprintf("%s %s", gp, ev.ItemName)
				}
			case "track", "album", "artist":
				ev.ItemType = "AUD"
			default:
				if ev.MediaType != "" {
					ev.ItemType = "MOV"
				}
			}
			ev.TMDBID = extractPlexMetadataTMDB(md)
		}
		return ev, nil
	}
	return nil, nil
}

// IsEmbyDeleteEvent 判断是否为 Emby 删片事件（兼容原生 Webhooks 与 Emby ScripterX 的 media_del / onMediaItemRemoved）。
func IsEmbyDeleteEvent(ev *WebhookEvent) bool {
	if ev == nil {
		return false
	}
	le := strings.ToLower(strings.TrimSpace(ev.Event))
	return le == "library.deleted" || le == "item.deleted" || le == "itemdeleted" || le == "media_del" || le == "onmediaitemremoved"
}

func isTruthyFlag(raw any) bool {
	if raw == nil {
		return false
	}
	switch v := raw.(type) {
	case bool:
		return v
	case string:
		s := strings.ToLower(strings.TrimSpace(v))
		return s == "true" || s == "1" || s == "yes"
	default:
		return false
	}
}

func extractPlexMetadataTMDB(md map[string]any) string {
	if md == nil {
		return ""
	}
	if guidList, ok := md["Guid"].([]any); ok {
		for _, g := range guidList {
			if gm, ok := g.(map[string]any); ok {
				if idStr := strFromMap(gm, "id"); idStr != "" {
					if m := rePlexGUIDTMDB.FindStringSubmatch(idStr); len(m) >= 2 {
						return m[1]
					}
				}
			}
		}
	}
	if primary := strFromMap(md, "guid"); primary != "" {
		if m := rePlexGUIDTMDB.FindStringSubmatch(primary); len(m) >= 2 {
			return m[1]
		}
	}
	return ""
}

func isVirtualDeleteEvent(ev *WebhookEvent) bool {
	if ev == nil || len(ev.Raw) == 0 {
		return false
	}
	if isTruthyFlag(ev.Raw["item_isvirtual"]) || isTruthyFlag(ev.Raw["IsVirtualItem"]) {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(strFromMap(ev.Raw, "LocationType")), "Virtual") {
		return true
	}
	if item, ok := ev.Raw["Item"].(map[string]any); ok && item != nil {
		if isTruthyFlag(item["IsVirtualItem"]) {
			return true
		}
		if strings.EqualFold(strings.TrimSpace(strFromMap(item, "LocationType")), "Virtual") {
			return true
		}
	}
	return false
}

// MapEmbyPathToLocal 将媒体服上报路径按 EmbyPathPrefix -> LocalStrmRoot 规则映射为本机路径。
func MapEmbyPathToLocal(itemPath, embyPrefix, localRoot string) string {
	return mapEmbyPathToLocal(itemPath, embyPrefix, localRoot)
}

func mapEmbyPathToLocal(itemPath, embyPrefix, localRoot string) string {
	p := strings.TrimSpace(itemPath)
	if p == "" || embyPrefix == "" || localRoot == "" {
		return p
	}
	norm := strings.ReplaceAll(p, "\\", "/")
	ep := strings.TrimRight(strings.ReplaceAll(embyPrefix, "\\", "/"), "/")
	if norm == ep {
		return localRoot
	}
	if strings.HasPrefix(norm, ep+"/") {
		rel := strings.TrimPrefix(norm, ep+"/")
		return filepath.Join(localRoot, filepath.FromSlash(rel))
	}
	return p
}

// HandleWebhook 统一处理媒体服 Webhook：广播 EventWebhookReceived，
// 若为 Emby 删片事件且开启同步删除，则按模式执行「待确认审批」「自动仅删 STRM」或「自动同步删 STRM+云端」。
func (p *WebhookProcessor) HandleWebhook(ctx context.Context, ev *WebhookEvent) (*DeleteConfirmRecord, error) {
	if ev == nil {
		return nil, nil
	}
	if p.Publisher != nil {
		p.Publisher.Publish(ctx, domain.EventWebhookReceived, ev)
	}
	pol := p.GetSyncDeletePolicy()
	if IsEmbyDeleteEvent(ev) && pol.SkipVirtual && isVirtualDeleteEvent(ev) {
		if p.Logger != nil {
			p.Logger.DebugContext(ctx, "忽略 Emby 虚拟占位条目删片事件",
				"server", ev.ServerName, "channel", ev.Channel, "event", ev.Event, "title", ev.ItemName, "path", ev.ItemPath)
		}
		return nil, nil
	}
	if !IsEmbyDeleteEvent(ev) || !pol.Enabled || p.ConfirmStore == nil {
		if p.Logger != nil {
			srvLabel := firstNonEmpty(ev.ServerName, ev.Channel)
			msg := fmt.Sprintf("收到媒体服[%s] Webhook 事件：%s", srvLabel, ev.Event)
			if strings.TrimSpace(ev.ItemName) != "" {
				msg = fmt.Sprintf("%s（%s）", msg, ev.ItemName)
			}
			p.Logger.InfoContext(ctx, msg,
				"server", ev.ServerName,
				"channel", ev.Channel,
				"event", ev.Event,
				"title", ev.ItemName,
				"path", ev.ItemPath,
				"item_type", ev.ItemType,
				"user", ev.UserName,
			)
		}
		return nil, nil
	}

	mappedPath := mapEmbyPathToLocal(ev.ItemPath, pol.EmbyPathPrefix, pol.LocalStrmRoot)
	allowedRoots := pol.effectiveAllowedStrmRoots()
	var cloudPath, strmPath string
	var resolvedTargetStrms []string
	if mappedPath != "" {
		if domain.HasDotDotSegment(mappedPath) {
			if p.Logger != nil {
				p.Logger.WarnContext(ctx, "拦截含路径穿越段的 Webhook 删片事件",
					"server", ev.ServerName, "item_path", ev.ItemPath, "mapped_path", mappedPath)
			}
			return nil, fmt.Errorf("mediaserver: 拒绝含路径穿越段的删片路径 %q", mappedPath)
		}
		if strings.HasSuffix(strings.ToLower(mappedPath), ".strm") {
			if len(allowedRoots) > 0 {
				validPath, boundErr := domain.ValidatePathStrictlyUnderRoots(mappedPath, allowedRoots...)
				if boundErr != nil {
					// 若越界路径命中本地系统敏感目录（如 /config、/etc）或本机磁盘真实存在该文件，属于越界删本地文件企图，必须在入口硬拒绝！
					// 若本机不存在且非敏感路径（如尚未配置 EmbyPathPrefix 时的 Emby 容器远程虚拟前缀 /strm/...），则不绑定本地 strmPath（置空），仅入队供展示/拒绝。
					_, statErr := os.Lstat(mappedPath)
					localExists := statErr == nil
					if localExists || domain.IsBlockedSensitivePath(mappedPath, domain.PathGuardOptions{}) {
						if p.Logger != nil {
							p.Logger.WarnContext(ctx, "拦截越界 STRM 删片事件（路径不在允许的 STRM 根目录内，已拒绝创建待删确认单）",
								"server", ev.ServerName, "title", ev.ItemName, "item_path", ev.ItemPath,
								"mapped_path", mappedPath, "allowed_roots", allowedRoots, "error", boundErr.Error())
						}
						return nil, fmt.Errorf("mediaserver: 拒绝越界 STRM 删片路径 %q: %w", mappedPath, boundErr)
					}
					mappedPath = ""
				} else {
					mappedPath = validPath
				}
			}
			strmPath = mappedPath
			if strmPath != "" {
				resolvedTargetStrms = append(resolvedTargetStrms, strmPath)
			}
		}
		if p.StrmStore != nil {
			if rec, _ := p.StrmStore.GetStrmByPath(ctx, mappedPath); rec != nil {
				cloudPath = rec.CloudPath
				strmPath = rec.StrmPath
				if strmPath != "" && len(resolvedTargetStrms) == 0 {
					resolvedTargetStrms = append(resolvedTargetStrms, strmPath)
				}
			} else if ev.ItemPath != "" && ev.ItemPath != mappedPath {
				if rec, _ := p.StrmStore.GetStrmByPath(ctx, ev.ItemPath); rec != nil {
					cloudPath = rec.CloudPath
					strmPath = rec.StrmPath
					if strmPath != "" && len(resolvedTargetStrms) == 0 {
						resolvedTargetStrms = append(resolvedTargetStrms, strmPath)
					}
				}
			}
		}
		// 若为整剧/整季/电影目录，按路径前缀检索关联 STRM，填充摘要以便日志与云端联动
		if strmPath == "" && p.FindStrmsByPrefix != nil {
			if matches, _ := p.FindStrmsByPrefix(ctx, mappedPath); len(matches) > 0 {
				strmPath = mappedPath
				cloudPath = matches[0].CloudPath
				if len(matches) > 1 {
					// 多文件目录场景：取共同父目录作为云端目录展示（执行器严禁在 targets 为空时直接按该目录删云端）
					cloudPath = filepath.ToSlash(filepath.Dir(matches[0].CloudPath))
				}
				for _, m := range matches {
					if sp := strings.TrimSpace(m.StrmPath); sp != "" {
						resolvedTargetStrms = append(resolvedTargetStrms, sp)
					}
				}
			}
		}
		// 若目录路径本身严格落入允许的本地 STRM 根目录内（如已迁移/已清理的残余剧集目录），
		// 即使 strm_record 中已无前缀记录也绑定 strmPath，避免后续审批误报「未映射到允许的本地 STRM 根目录」。
		if strmPath == "" && len(allowedRoots) > 0 {
			if validDir, boundErr := domain.ValidatePathStrictlyUnderRoots(mappedPath, allowedRoots...); boundErr == nil {
				strmPath = validDir
			}
		}
		if strmPath != "" && len(allowedRoots) > 0 {
			if _, boundErr := domain.ValidatePathStrictlyUnderRoots(strmPath, allowedRoots...); boundErr != nil {
				if p.Logger != nil {
					p.Logger.WarnContext(ctx, "拦截越界关联 STRM 删片记录（路径不在允许的 STRM 根目录内）",
						"server", ev.ServerName, "title", ev.ItemName, "strm_path", strmPath,
						"allowed_roots", allowedRoots, "error", boundErr.Error())
				}
				return nil, fmt.Errorf("mediaserver: 拒绝越界 STRM 删片路径 %q: %w", strmPath, boundErr)
			}
		}
	}

	// Issue #182/#184 防线 2：拦截 MP 内部主动清理 .strm 引发的 Emby media_del 自删回环，
	// 绝不创建 emby_delete_confirm、绝不执行同步删云端、绝不刷屏通知。
	if p.SelfDeleteSuppressor != nil {
		if suppressed, matchReason := p.SelfDeleteSuppressor.MatchWebhookTarget(mappedPath, strmPath, cloudPath, resolvedTargetStrms); suppressed {
			if p.Logger != nil {
				p.Logger.InfoContext(ctx, fmt.Sprintf("忽略 MP 内部自删触发的 Emby 删片回环事件：%s", firstNonEmpty(ev.ItemName, filepath.Base(strmPath), filepath.Base(mappedPath))),
					"reason", "suppressed_self_delete",
					"match_reason", matchReason,
					"server", ev.ServerName,
					"title", ev.ItemName,
					"item_path", ev.ItemPath,
					"mapped_path", mappedPath,
					"strm_path", strmPath,
					"cloud_path", cloudPath,
				)
			}
			return nil, nil
		}
	}

	rawJSON, _ := json.Marshal(ev.Raw)
	rec := &DeleteConfirmRecord{
		ServerName: ev.ServerName,
		ItemID:     ev.ItemID,
		ItemName:   ev.ItemName,
		ItemPath:   ev.ItemPath,
		CloudPath:  cloudPath,
		StrmPath:   strmPath,
		EventRaw:   string(rawJSON),
		Status:     "pending",
		CreatedAt:  time.Now(),
	}

	// 并发与幂等去重（B-13）：
	// 1) 无论自动模式还是 confirm 模式，若相同删片目标已在活跃执行中，直接复用活跃记录，防止并发冲撞；
	// 2) confirm 模式下若已存在同 targetKey 的 pending 确认单，直接幂等复用已有待审批记录，不重复建单或重发通知。
	targetKey := deleteTargetDedupKey(rec)
	if targetKey != "" {
		if activeID, exists := p.findInFlightByTarget(targetKey); exists {
			if p.Logger != nil {
				p.Logger.InfoContext(ctx, fmt.Sprintf("相同 Emby 同步删除目标正在执行中，已忽略重复触发：%s", rec.ItemName),
					"server", rec.ServerName, "title", rec.ItemName, "active_confirm_id", activeID, "strm_path", rec.StrmPath)
			}
			if existing, gerr := p.ConfirmStore.GetByID(ctx, activeID); gerr == nil && existing != nil {
				return existing, nil
			}
			rec.ID = activeID
			rec.Status = "executing"
			return rec, nil
		}
		if pol.Mode == SyncDeleteModeConfirm {
			if pendings, lerr := p.ConfirmStore.ListPending(ctx); lerr == nil {
				for i := range pendings {
					if deleteTargetDedupKey(&pendings[i]) == targetKey {
						if p.Logger != nil {
							p.Logger.InfoContext(ctx, fmt.Sprintf("相同 Emby 删片确认单已存在，已按幂等去重复用：%s", rec.ItemName),
								"server", rec.ServerName, "title", rec.ItemName, "existing_confirm_id", pendings[i].ID, "strm_path", rec.StrmPath)
						}
						existing := pendings[i]
						return &existing, nil
					}
				}
			}
		}
	}

	id, err := p.ConfirmStore.Create(ctx, rec)
	if err != nil {
		if p.Logger != nil {
			p.Logger.ErrorContext(ctx, "写入 Emby 同步删除记录失败",
				"server", rec.ServerName, "title", rec.ItemName, "error", err.Error())
		}
		return nil, err
	}
	rec.ID = id

	// 自动同步删除模式（auto_strm / auto_both）：先原子 claim(pending -> executing) 防止重入，
	// 随后在脱离 HTTP 请求取消的受控 goroutine 中执行删除，并使用独立超时上下文落库/回滚。
	if pol.Mode == SyncDeleteModeAutoStrm || pol.Mode == SyncDeleteModeAutoBoth {
		if !p.acquireDeleteSlot(id, targetKey) {
			return rec, ErrDeleteNotPending
		}
		claimed, claimErr := p.claimPendingConfirm(ctx, id, "executing")
		if claimErr != nil || claimed == nil {
			p.releaseDeleteSlot(id)
			if p.Logger != nil {
				p.Logger.ErrorContext(ctx, fmt.Sprintf("Emby 自动同步删除原子占位失败：%s", rec.ItemName),
					"server", rec.ServerName, "title", rec.ItemName, "confirm_id", id, "error", fmt.Sprint(claimErr))
			}
			if claimErr != nil {
				return rec, fmt.Errorf("mediaserver: 自动删除锁定待确认记录失败(confirm_id=%d): %w", id, claimErr)
			}
			return rec, ErrDeleteNotPending
		}
		rec.Status = "executing"

		deleteCloud := pol.Mode == SyncDeleteModeAutoBoth
		recSnapshot := *rec
		type autoExecResult struct {
			rec            DeleteConfirmRecord
			err            error
			fallbackToPend bool
		}
		doneCh := make(chan autoExecResult, 1)
		p.bgWG.Add(1)
		go func(reqCtx context.Context, taskRec DeleteConfirmRecord, policyCopy SyncDeletePolicy) {
			defer p.bgWG.Done()
			execCtx, cancelExec := p.newDeleteExecContext(reqCtx)
			defer cancelExec()

			res := p.runAutoDelete(execCtx, taskRec, policyCopy, deleteCloud)
			if res.fallbackToPend {
				p.notifyPendingConfirm(execCtx, &res.rec, ev, policyCopy)
			}
			doneCh <- autoExecResult{
				rec:            res.rec,
				err:            res.err,
				fallbackToPend: res.fallbackToPend,
			}
		}(ctx, recSnapshot, pol)

		if p.AsyncAutoDelete {
			wait := p.asyncAutoDeleteWait()
			timer := time.NewTimer(wait)
			defer timer.Stop()
			select {
			case res := <-doneCh:
				out := res.rec
				return &out, res.err
			case <-timer.C:
				if p.Logger != nil {
					p.Logger.InfoContext(ctx, fmt.Sprintf("Emby 自动同步删除已转入后台继续执行：%s", rec.ItemName),
						"server", rec.ServerName, "title", rec.ItemName, "confirm_id", id,
						"strm_path", rec.StrmPath, "cloud_path", rec.CloudPath, "delete_cloud", deleteCloud)
				}
				executingCopy := recSnapshot
				executingCopy.Status = "executing"
				return &executingCopy, nil
			case <-ctx.Done():
				executingCopy := recSnapshot
				executingCopy.Status = "executing"
				return &executingCopy, nil
			}
		}

		res := <-doneCh
		out := res.rec
		return &out, res.err
	}

	p.notifyPendingConfirm(ctx, rec, ev, pol)
	return rec, nil
}

type autoDeleteOutcome struct {
	rec            DeleteConfirmRecord
	err            error
	fallbackToPend bool
}

func (p *WebhookProcessor) invokeExecuteDeleteSafe(execCtx context.Context, rec *DeleteConfirmRecord, deleteCloud bool) (execErr error) {
	if p.OnExecuteDelete == nil {
		return nil
	}
	defer func() {
		if r := recover(); r != nil {
			execErr = fmt.Errorf("mediaserver: 同步删除执行触发 panic: %v", r)
		}
	}()
	return p.OnExecuteDelete(execCtx, rec, deleteCloud)
}

func sanitizeDeleteLastError(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(err.Error(), "\r", " "), "\n", " "))
	if len(msg) > 480 {
		msg = msg[:480] + "..."
	}
	return msg
}

func (p *WebhookProcessor) persistExecutedStatus(execCtx context.Context, id int64) error {
	backoffs := []time.Duration{0, 50 * time.Millisecond, 150 * time.Millisecond}
	var lastErr error
	for _, wait := range backoffs {
		if wait > 0 {
			time.Sleep(wait)
		}
		okCtx, okCancel := p.newStatusPersistContext(execCtx)
		lastErr = p.ConfirmStore.UpdateStatus(okCtx, id, "executed", "")
		okCancel()
		if lastErr == nil {
			return nil
		}
	}
	return lastErr
}

func (p *WebhookProcessor) persistLastError(execCtx context.Context, id int64, msg string) {
	if p == nil || p.ConfirmStore == nil || id <= 0 {
		return
	}
	errStore, ok := p.ConfirmStore.(DeleteConfirmErrorStore)
	if !ok {
		return
	}
	eCtx, eCancel := p.newStatusPersistContext(execCtx)
	_ = errStore.UpdateLastError(eCtx, id, msg)
	eCancel()
}

func (p *WebhookProcessor) runAutoDelete(execCtx context.Context, rec DeleteConfirmRecord, pol SyncDeletePolicy, deleteCloud bool) autoDeleteOutcome {
	id := rec.ID
	execErr := p.invokeExecuteDeleteSafe(execCtx, &rec, deleteCloud)
	if execErr == nil {
		uerr := p.persistExecutedStatus(execCtx, id)
		if uerr != nil {
			// BUG-242：删除已真实执行但 executed 持久化失败时，绝不恢复为 pending，
			// 同时落盘 [persist_failed] 保护标记防服务重启后复活二次误删，也不发完成通知
			p.markPersistFailed(id)
			p.persistLastError(execCtx, id, PersistFailedErrorPrefix+" "+sanitizeDeleteLastError(uerr))
			p.releaseDeleteSlot(id)
			if p.Logger != nil {
				p.Logger.ErrorContext(execCtx, fmt.Sprintf("Emby 自动同步删除已执行但状态落库失败（保留 executing 防止重复执行）：%s", rec.ItemName),
					"server", rec.ServerName, "title", rec.ItemName, "confirm_id", id,
					"strm_path", rec.StrmPath, "cloud_path", rec.CloudPath, "delete_cloud", deleteCloud, "error", uerr.Error())
			}
			return autoDeleteOutcome{
				rec: rec,
				err: fmt.Errorf("mediaserver: 自动删除已执行但状态持久化失败(confirm_id=%d): %w", id, uerr),
			}
		}
		p.releaseDeleteSlot(id)
		rec.Status = "executed"
		rec.LastError = ""
		modeLabel := "自动仅删本地 STRM"
		if deleteCloud {
			modeLabel = "自动同步删 STRM + 115 云端"
		}
		if p.Logger != nil {
			p.Logger.InfoContext(execCtx, fmt.Sprintf("Emby 同步删除已自动执行：%s（%s）", rec.ItemName, modeLabel),
				"server", rec.ServerName, "title", rec.ItemName, "confirm_id", id,
				"strm_path", rec.StrmPath, "cloud_path", rec.CloudPath, "delete_cloud", deleteCloud)
		}
		if pol.NotifyTelegram && p.Notifier != nil {
			nCtx, nCancel := p.newNotifyContext(execCtx)
			_, _ = p.Notifier.Send(nCtx, domain.NotificationMessage{
				Channel: "telegram",
				MType:   "媒体库通知",
				Title:   "Emby 同步删除已完成",
				Text:    fmt.Sprintf("模式：%s\n服务器：%s\n条目：%s\n路径：%s\n云端：%s", modeLabel, rec.ServerName, rec.ItemName, rec.ItemPath, rec.CloudPath),
			})
			nCancel()
		}
		return autoDeleteOutcome{rec: rec}
	}

	// 自动执行回调失败/超时/panic 时，必须使用独立的超时上下文回滚为 pending 并落盘脱敏错误摘要，严禁复用已取消的业务 ctx
	lastErrSummary := sanitizeDeleteLastError(execErr)
	rbCtx, rbCancel := p.newStatusPersistContext(execCtx)
	rollbackErr := p.ConfirmStore.UpdateStatus(rbCtx, id, "pending", "")
	rbCancel()
	if rollbackErr == nil {
		p.persistLastError(execCtx, id, lastErrSummary)
	}
	p.releaseDeleteSlot(id)
	if rollbackErr != nil {
		if p.Logger != nil {
			p.Logger.ErrorContext(execCtx, fmt.Sprintf("Emby 自动同步删除失败且回滚 pending 失败：%s", rec.ItemName),
				"server", rec.ServerName, "title", rec.ItemName, "confirm_id", id,
				"exec_error", execErr.Error(), "rollback_error", rollbackErr.Error())
		}
		return autoDeleteOutcome{
			rec: rec,
			err: fmt.Errorf("mediaserver: 自动删除失败且状态回滚失败(confirm_id=%d): %w", id, rollbackErr),
		}
	}
	rec.Status = "pending"
	rec.LastError = lastErrSummary
	if p.Logger != nil {
		p.Logger.WarnContext(execCtx, fmt.Sprintf("Emby 自动同步删除失败，已转为待确认：%s", rec.ItemName),
			"server", rec.ServerName, "title", rec.ItemName, "confirm_id", id, "error", execErr.Error())
	}
	return autoDeleteOutcome{rec: rec, fallbackToPend: true}
}

func (p *WebhookProcessor) notifyPendingConfirm(ctx context.Context, rec *DeleteConfirmRecord, ev *WebhookEvent, pol SyncDeletePolicy) {
	if rec == nil {
		return
	}
	id := rec.ID
	eventName := ""
	if ev != nil {
		eventName = ev.Event
	}
	if p.Logger != nil {
		p.Logger.InfoContext(ctx, fmt.Sprintf("收到媒体服删片事件，已进入同步删除待确认：%s", rec.ItemName),
			"server", rec.ServerName, "event", eventName, "title", rec.ItemName,
			"confirm_id", id, "strm_path", rec.StrmPath, "cloud_path", rec.CloudPath)
	}

	if pol.NotifyTelegram && p.Notifier != nil {
		nCtx, nCancel := p.newNotifyContext(ctx)
		msgID, sendErr := p.Notifier.Send(nCtx, domain.NotificationMessage{
			Channel: "telegram",
			MType:   "媒体库通知",
			Title:   "Emby 同步删除确认",
			Text:    fmt.Sprintf("服务器：%s\n条目：%s\n路径：%s\n云端路径：%s", rec.ServerName, rec.ItemName, rec.ItemPath, rec.CloudPath),
			Buttons: [][]domain.ActionButton{
				{
					{Text: "仅删 STRM", CallbackData: fmt.Sprintf("emby_del:%d:strm", id)},
					{Text: "同步删 115 云端", CallbackData: fmt.Sprintf("emby_del:%d:both", id)},
					{Text: "保留忽略", CallbackData: fmt.Sprintf("emby_del:%d:reject", id)},
				},
			},
		})
		nCancel()
		if sendErr != nil {
			if p.Logger != nil {
				p.Logger.WarnContext(ctx, "发送同步删除确认通知失败",
					"server", rec.ServerName, "confirm_id", id, "title", rec.ItemName, "error", sendErr.Error())
			}
		} else if msgID != "" {
			rec.TGMsgID = msgID
			uCtx, uCancel := p.newStatusPersistContext(ctx)
			_ = p.ConfirmStore.UpdateStatus(uCtx, id, "pending", msgID)
			uCancel()
		}
	}

	if p.Publisher != nil {
		p.Publisher.Publish(ctx, domain.EventEmbyDeletePending, rec)
	}
}

func (p *WebhookProcessor) findInFlightByTarget(targetKey string) (int64, bool) {
	if targetKey == "" {
		return 0, false
	}
	p.claimMu.Lock()
	defer p.claimMu.Unlock()
	id, ok := p.inFlightTargets[targetKey]
	return id, ok && id > 0
}

func (p *WebhookProcessor) acquireDeleteSlot(id int64, targetKey string) bool {
	p.claimMu.Lock()
	defer p.claimMu.Unlock()
	if p.inFlight == nil {
		p.inFlight = make(map[int64]string)
	}
	if p.inFlightTargets == nil {
		p.inFlightTargets = make(map[string]int64)
	}
	if _, exists := p.inFlight[id]; exists {
		return false
	}
	if targetKey != "" {
		if _, exists := p.inFlightTargets[targetKey]; exists {
			return false
		}
		p.inFlightTargets[targetKey] = id
	}
	p.inFlight[id] = targetKey
	return true
}

func (p *WebhookProcessor) releaseDeleteSlot(id int64) {
	p.claimMu.Lock()
	if targetKey, ok := p.inFlight[id]; ok {
		delete(p.inFlight, id)
		if targetKey != "" && p.inFlightTargets[targetKey] == id {
			delete(p.inFlightTargets, targetKey)
		}
	}
	p.claimMu.Unlock()
}

func (p *WebhookProcessor) claimPendingConfirm(ctx context.Context, id int64, toStatus string) (*DeleteConfirmRecord, error) {
	if claimer, ok := p.ConfirmStore.(DeleteConfirmClaimer); ok {
		return claimer.ClaimPending(ctx, id, toStatus)
	}
	rec, err := p.ConfirmStore.GetByID(ctx, id)
	if err != nil || rec == nil || rec.Status != "pending" {
		return nil, ErrDeleteNotPending
	}
	if err := p.ConfirmStore.UpdateStatus(ctx, id, toStatus, ""); err != nil {
		return nil, ErrDeleteNotPending
	}
	rec.Status = toStatus
	return rec, nil
}

// ApproveDelete 执行已审批通过的 Emby 删片记录（原子状态流转：pending -> executing -> executed，杜绝并发重复执行）。
// 执行阶段脱离短 HTTP 请求 ctx，避免前端超时或切页断连导致整季删除半途中断；失败或 panic 时使用独立超时上下文回滚为 pending。
func (p *WebhookProcessor) ApproveDelete(ctx context.Context, id int64, deleteCloud bool) (*DeleteConfirmRecord, error) {
	startAt := time.Now()
	if p.ConfirmStore == nil {
		return nil, ErrDeleteNotPending
	}
	// B-13：审批占位前先查询记录计算有效 targetKey，防止同目标多条确认单或与自动删除并发冲撞
	preRec, preErr := p.ConfirmStore.GetByID(ctx, id)
	if preErr != nil || preRec == nil {
		return nil, ErrDeleteNotPending
	}
	targetKey := deleteTargetDedupKey(preRec)
	if !p.acquireDeleteSlot(id, targetKey) {
		return nil, ErrDeleteNotPending
	}

	rec, err := p.claimPendingConfirm(ctx, id, "executing")
	if err != nil || rec == nil {
		// 若遇到非活跃超期僵尸 executing 记录，豁免本次刚占位的 id 尝试自愈一次后再原子抢占
		// （仍严格保护其他活跃 inFlight 任务与所有 BUG-242 persistFailed 记录）
		if recovered, rerr := p.recoverStaleExecuting(ctx, id); rerr == nil && recovered > 0 {
			rec, err = p.claimPendingConfirm(ctx, id, "executing")
		}
	}
	if err != nil || rec == nil {
		p.releaseDeleteSlot(id)
		return nil, ErrDeleteNotPending
	}

	recSnapshot := *rec
	recSnapshot.Status = "executing"
	type approveResult struct {
		rec *DeleteConfirmRecord
		err error
	}
	doneCh := make(chan approveResult, 1)
	p.bgWG.Add(1)
	go func(reqCtx context.Context, taskRec DeleteConfirmRecord) {
		defer p.bgWG.Done()
		execCtx, cancelExec := p.newDeleteExecContext(reqCtx)
		defer cancelExec()

		if execErr := p.invokeExecuteDeleteSafe(execCtx, &taskRec, deleteCloud); execErr != nil {
			// 执行回调失败/超时/panic 时，必须使用独立的超时上下文将状态回滚为 pending 并持久化脱敏错误摘要，允许用户重试
			lastErrSummary := sanitizeDeleteLastError(execErr)
			rbCtx, rbCancel := p.newStatusPersistContext(execCtx)
			rbErr := p.ConfirmStore.UpdateStatus(rbCtx, id, "pending", "")
			rbCancel()
			if rbErr == nil {
				p.persistLastError(execCtx, id, lastErrSummary)
			}
			p.releaseDeleteSlot(id)
			if p.Logger != nil {
				attrs := []any{
					"action", "approve_delete", "confirm_id", id, "server", taskRec.ServerName,
					"title", taskRec.ItemName, "delete_cloud", deleteCloud,
					"span_ms", time.Since(startAt).Milliseconds(), "error", execErr.Error(),
				}
				if rbErr != nil {
					attrs = append(attrs, "rollback_error", rbErr.Error())
				}
				p.Logger.ErrorContext(execCtx, fmt.Sprintf("执行删片二次审批失败：%s", taskRec.ItemName), attrs...)
			}
			doneCh <- approveResult{err: execErr}
			return
		}

		uerr := p.persistExecutedStatus(execCtx, id)
		if uerr != nil {
			p.markPersistFailed(id)
			p.persistLastError(execCtx, id, PersistFailedErrorPrefix+" "+sanitizeDeleteLastError(uerr))
			p.releaseDeleteSlot(id)
			if p.Logger != nil {
				p.Logger.ErrorContext(execCtx, fmt.Sprintf("删片二次审批已执行但状态落库失败（保留 executing 防止重复执行）：%s", taskRec.ItemName),
					"action", "approve_delete", "confirm_id", id, "server", taskRec.ServerName,
					"title", taskRec.ItemName, "delete_cloud", deleteCloud,
					"span_ms", time.Since(startAt).Milliseconds(), "error", uerr.Error())
			}
			doneCh <- approveResult{err: uerr}
			return
		}
		p.releaseDeleteSlot(id)
		taskRec.Status = "executed"
		taskRec.LastError = ""
		if p.Logger != nil {
			mode := "仅删 STRM"
			if deleteCloud {
				mode = "同步删除 STRM 与云端文件"
			}
			p.Logger.InfoContext(execCtx, fmt.Sprintf("删片二次审批已执行：%s（%s）", taskRec.ItemName, mode),
				"action", "approve_delete", "confirm_id", id, "server", taskRec.ServerName,
				"title", taskRec.ItemName, "delete_cloud", deleteCloud, "span_ms", time.Since(startAt).Milliseconds())
		}
		cp := taskRec
		doneCh <- approveResult{rec: &cp}
	}(ctx, recSnapshot)

	if p.AsyncApproveWait > 0 {
		timer := time.NewTimer(p.AsyncApproveWait)
		defer timer.Stop()
		select {
		case res := <-doneCh:
			return res.rec, res.err
		case <-timer.C:
			if p.Logger != nil {
				p.Logger.InfoContext(ctx, fmt.Sprintf("删片二次审批耗时较长，已转入后台继续执行：%s", recSnapshot.ItemName),
					"action", "approve_delete", "confirm_id", id, "server", recSnapshot.ServerName,
					"title", recSnapshot.ItemName, "delete_cloud", deleteCloud)
			}
			executingCopy := recSnapshot
			return &executingCopy, nil
		case <-ctx.Done():
			executingCopy := recSnapshot
			return &executingCopy, nil
		}
	}

	res := <-doneCh
	return res.rec, res.err
}

// RejectDelete 拒绝并归档 Emby 删片确认记录（原子 pending -> rejected）。
func (p *WebhookProcessor) RejectDelete(ctx context.Context, id int64) (*DeleteConfirmRecord, error) {
	if p.ConfirmStore == nil {
		return nil, ErrDeleteNotPending
	}
	// B-13：审批占位前先查询记录计算有效 targetKey，防止同目标多条确认单或与自动删除并发冲撞
	preRec, preErr := p.ConfirmStore.GetByID(ctx, id)
	if preErr != nil || preRec == nil {
		return nil, ErrDeleteNotPending
	}
	targetKey := deleteTargetDedupKey(preRec)
	if !p.acquireDeleteSlot(id, targetKey) {
		return nil, ErrDeleteNotPending
	}
	defer p.releaseDeleteSlot(id)

	rec, err := p.claimPendingConfirm(ctx, id, "rejected")
	if err != nil || rec == nil {
		return nil, ErrDeleteNotPending
	}
	rec.Status = "rejected"
	if p.Logger != nil {
		p.Logger.InfoContext(ctx, fmt.Sprintf("已拒绝并忽略删片审批：%s", rec.ItemName),
			"action", "reject_delete", "confirm_id", id, "server", rec.ServerName, "title", rec.ItemName)
	}
	return rec, nil
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func strFromMap(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}
