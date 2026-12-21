package indexer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	DefaultCircuitThreshold       = 3
	DefaultCircuitCooldown        = 30 * time.Minute
	DefaultHalfOpenProbeTimeout   = 120 * time.Second
)

// SentinelStatus 对外展示的站点熔断实时状态快照。
type SentinelStatus struct {
	Domain           string     `json:"domain"`
	ConsecutiveFails int        `json:"consecutive_fails"`
	CircuitOpen      bool       `json:"circuit_open"`
	CircuitUntil     *time.Time `json:"circuit_until,omitempty"`
	LastError        string     `json:"last_error,omitempty"`
	AuthFailed       bool       `json:"auth_failed,omitempty"`
}

type siteHealthState struct {
	consecutiveFails  int
	lastFailAt        time.Time
	circuitUntil      *time.Time
	lastError         string
	authFailed        bool
	alerted           bool
	halfOpenInFlight  bool
	halfOpenStartedAt *time.Time
	halfOpenPending   bool
}

// isFailCountDecayedLocked 判断未处于熔断/半开状态的非鉴权失败计数是否已超过滑窗冷却期而应衰减清零。
func (s *SiteHealthSentinel) isFailCountDecayedLocked(st *siteHealthState, now time.Time) bool {
	if st == nil || st.authFailed || st.consecutiveFails <= 0 || st.lastFailAt.IsZero() {
		return false
	}
	if st.circuitUntil != nil || st.halfOpenInFlight || st.halfOpenPending {
		return false
	}
	return now.Sub(st.lastFailAt) > s.cooldown
}

// SiteHealthSentinel 维护线程安全的站点连续失败熔断、半开单试探防惊群及鉴权失效即时止损。
type SiteHealthSentinel struct {
	mu              sync.Mutex
	enabled         bool
	threshold       int
	cooldown        time.Duration
	halfOpenTimeout time.Duration
	nowFunc         func() time.Time
	events          domain.EventPublisher
	logger          *slog.Logger
	persistHook     func(domain string, ok bool, errMsg string)
	resetHook       func(domain string)
	states          map[string]*siteHealthState

	// 单站滑动窗口限流记录: domain -> 请求时间戳列表
	rateMu   sync.Mutex
	rateLogs map[string][]time.Time
}

// NewSiteHealthSentinel 创建站点健康哨兵实例。
func NewSiteHealthSentinel(events domain.EventPublisher) *SiteHealthSentinel {
	return &SiteHealthSentinel{
		enabled:         true,
		threshold:       DefaultCircuitThreshold,
		cooldown:        DefaultCircuitCooldown,
		halfOpenTimeout: DefaultHalfOpenProbeTimeout,
		nowFunc:         time.Now,
		events:          events,
		states:          make(map[string]*siteHealthState),
		rateLogs:        make(map[string][]time.Time),
	}
}

// Configure 热更新熔断开关、失败阈值与冷却时长；切换启停状态或禁用时重置历史失败计数与告警标记。
func (s *SiteHealthSentinel) Configure(enabled bool, threshold int, cooldown time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.enabled != enabled || !enabled {
		s.states = make(map[string]*siteHealthState)
	}
	s.enabled = enabled
	if threshold >= 1 {
		s.threshold = threshold
	}
	if cooldown >= time.Minute {
		s.cooldown = cooldown
	}
}

// SetLogger 注入站点健康哨兵日志记录器（由 L4 装配 ScopeSearch）。
func (s *SiteHealthSentinel) SetLogger(l *slog.Logger) {
	if s != nil {
		s.mu.Lock()
		s.logger = l
		s.mu.Unlock()
	}
}

// SetPersistHook 注册可选的统计持久化回调，在 RecordSuccess / RecordFailure 时将结果同步写入 sitestatistic。
func (s *SiteHealthSentinel) SetPersistHook(fn func(domain string, ok bool, errMsg string)) {
	if s != nil {
		s.mu.Lock()
		s.persistHook = fn
		s.mu.Unlock()
	}
}

// SetResetHook 注册可选的重置回调，在 ClearState / ResetAll 时同步丢弃尚未刷盘的旧站点统计增量。
func (s *SiteHealthSentinel) SetResetHook(fn func(domain string)) {
	if s != nil {
		s.mu.Lock()
		s.resetHook = fn
		s.mu.Unlock()
	}
}

// ClearState 仅清除内存中的异常与熔断状态（不触发统计持久化回调，供已自行写入统计的调用方使用）。
func (s *SiteHealthSentinel) ClearState(domainRaw string) {
	norm := NormalizeDomain(domainRaw)
	if norm == "" {
		return
	}
	s.mu.Lock()
	prev := s.states[norm]
	hadTripped := prev != nil && (prev.circuitUntil != nil || prev.alerted)
	logger := s.logger
	resetHook := s.resetHook
	delete(s.states, norm)
	s.mu.Unlock()
	if resetHook != nil {
		resetHook(norm)
	}
	if hadTripped && logger != nil {
		logger.Info(fmt.Sprintf("站点[%s]恢复健康，已解除熔断", norm), "site", norm, "reason", "recovered")
	}
}

// RecordSuccess 清除站点全部异常与熔断状态，并同步持久化成功状态。
// 若该站点此前曾触发熔断告警，则广播 EventSiteHealthRecovered 恢复事件。
func (s *SiteHealthSentinel) RecordSuccess(domainRaw string) {
	norm := NormalizeDomain(domainRaw)
	if norm == "" {
		return
	}
	s.mu.Lock()
	prev := s.states[norm]
	hadTripped := prev != nil && (prev.circuitUntil != nil || prev.alerted)
	prevAlerted := prev != nil && prev.alerted
	prevAuthFailed := prev != nil && prev.authFailed
	prevReason := ""
	prevFails := 0
	if prev != nil {
		prevReason = prev.lastError
		prevFails = prev.consecutiveFails
	}
	logger := s.logger
	hook := s.persistHook
	events := s.events
	delete(s.states, norm)
	s.mu.Unlock()
	if hadTripped && logger != nil {
		logger.Info(fmt.Sprintf("站点[%s]恢复健康，已解除熔断", norm), "site", norm, "reason", "recovered")
	}
	if prevAlerted && events != nil {
		events.Publish(context.Background(), domain.EventSiteHealthRecovered, map[string]any{
			"domain":            norm,
			"prev_auth_failed":  prevAuthFailed,
			"prev_reason":       prevReason,
			"consecutive_fails": prevFails,
			"recovered_at":      time.Now().UTC().Format(time.RFC3339),
		})
	}
	if hook != nil {
		hook(norm, true, "")
	}
}

// RecordFailure 记录站点失败；若 authFailed=true 则立即熔断止损（严防过期 Cookie 狂撞风控封号）。
// 返回值表示本轮连续故障是否需要触发首次告警。
func (s *SiteHealthSentinel) RecordFailure(ctx context.Context, domainRaw, reason string, authFailed bool) bool {
	norm := NormalizeDomain(domainRaw)
	if norm == "" {
		return false
	}
	now := s.nowFunc()

	s.mu.Lock()
	if !s.enabled {
		s.mu.Unlock()
		return false
	}
	st := s.states[norm]
	if st == nil {
		st = &siteHealthState{}
		s.states[norm] = st
	}
	// 非鉴权失败滑窗衰减：若距离上次失败已超过冷却窗口且当前未处于熔断/半开试探期，
	// 先清零陈旧计数再从 1 重新计数，避免相隔数小时的偶发故障无限累积触发误熔断。
	if !authFailed && s.isFailCountDecayedLocked(st, now) {
		st.consecutiveFails = 0
		st.alerted = false
		st.authFailed = false
	}
	st.halfOpenInFlight = false
	st.halfOpenStartedAt = nil
	st.halfOpenPending = false
	st.consecutiveFails++
	st.lastFailAt = now
	if reason != "" {
		st.lastError = reason
	}
	if authFailed {
		st.authFailed = true
	}

	if authFailed || st.consecutiveFails >= s.threshold {
		until := now.Add(s.cooldown)
		st.circuitUntil = &until
	}

	shouldAlert := authFailed || st.consecutiveFails >= s.threshold
	alertDue := shouldAlert && !st.alerted
	if alertDue {
		st.alerted = true
	}
	untilCopy := st.circuitUntil
	fails := st.consecutiveFails
	cooldownMin := int(s.cooldown.Minutes())
	logger := s.logger
	hook := s.persistHook
	s.mu.Unlock()

	if hook != nil {
		hook(norm, false, reason)
	}

	if alertDue && logger != nil {
		logger.WarnContext(ctx, fmt.Sprintf("站点[%s]触发健康熔断（冷却 %d 分钟）", norm, cooldownMin),
			"site", norm,
			"reason", reason,
			"auth_failed", authFailed,
			"fails", fails,
			"cooldown_min", cooldownMin,
		)
	}
	if alertDue && s.events != nil {
		s.events.Publish(ctx, domain.EventSiteHealthTripped, map[string]any{
			"domain":            norm,
			"reason":            reason,
			"auth_failed":       authFailed,
			"consecutive_fails": fails,
			"circuit_until":     untilCopy,
			"cooldown_minutes":  cooldownMin,
		})
	}
	return alertDue
}

// ReleaseHalfOpen 半开试探未真正发出请求（例如命中站点流控）时释放占位并保留护栏防惊群。
func (s *SiteHealthSentinel) ReleaseHalfOpen(domainRaw string) {
	norm := NormalizeDomain(domainRaw)
	if norm == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.states[norm]; st != nil && st.halfOpenInFlight {
		st.halfOpenInFlight = false
		st.halfOpenStartedAt = nil
		st.halfOpenPending = true
	}
}

// IsCircuitOpen 判断站点是否处于熔断期；冷却到期后仅放行单个半开试探令牌。
func (s *SiteHealthSentinel) IsCircuitOpen(domainRaw string, consumeHalfOpen bool) (bool, *time.Time) {
	norm := NormalizeDomain(domainRaw)
	if norm == "" {
		return false, nil
	}
	now := s.nowFunc()

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.enabled {
		return false, nil
	}
	st := s.states[norm]
	if st == nil {
		return false, nil
	}
	if st.circuitUntil != nil {
		if now.Before(*st.circuitUntil) {
			cp := *st.circuitUntil
			return true, &cp
		}
		if !consumeHalfOpen {
			return false, nil
		}
		st.circuitUntil = nil
		if s.threshold > 1 {
			st.consecutiveFails = s.threshold - 1
		} else {
			st.consecutiveFails = 0
		}
		st.halfOpenInFlight = true
		started := now
		st.halfOpenStartedAt = &started
		st.halfOpenPending = false
		return false, nil
	}
	if st.halfOpenInFlight {
		if st.halfOpenStartedAt != nil && now.Sub(*st.halfOpenStartedAt) < s.halfOpenTimeout {
			until := st.halfOpenStartedAt.Add(s.halfOpenTimeout)
			return true, &until
		}
		if !consumeHalfOpen {
			return false, nil
		}
		started := now
		st.halfOpenStartedAt = &started
		return false, nil
	}
	if st.halfOpenPending {
		if !consumeHalfOpen {
			return false, nil
		}
		st.halfOpenPending = false
		st.halfOpenInFlight = true
		started := now
		st.halfOpenStartedAt = &started
		return false, nil
	}
	return false, nil
}

// GetStatus 获取单个站点的熔断快照。
func (s *SiteHealthSentinel) GetStatus(domainRaw string) SentinelStatus {
	norm := NormalizeDomain(domainRaw)
	now := s.nowFunc()

	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.states[norm]
	if st == nil || s.isFailCountDecayedLocked(st, now) {
		return SentinelStatus{Domain: norm}
	}
	open := s.enabled && st.circuitUntil != nil && now.Before(*st.circuitUntil)
	out := SentinelStatus{
		Domain:           norm,
		ConsecutiveFails: st.consecutiveFails,
		CircuitOpen:      open,
		LastError:        st.lastError,
		AuthFailed:       st.authFailed,
	}
	if open && st.circuitUntil != nil {
		cp := *st.circuitUntil
		out.CircuitUntil = &cp
	}
	return out
}

// Snapshot 返回当前所有存在失败或熔断记录的站点状态快照（按规范化域名索引）。
func (s *SiteHealthSentinel) Snapshot() map[string]SentinelStatus {
	if s == nil {
		return nil
	}
	now := s.nowFunc()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]SentinelStatus, len(s.states))
	for norm, st := range s.states {
		if st == nil || s.isFailCountDecayedLocked(st, now) {
			continue
		}
		open := s.enabled && st.circuitUntil != nil && now.Before(*st.circuitUntil)
		item := SentinelStatus{
			Domain:           norm,
			ConsecutiveFails: st.consecutiveFails,
			CircuitOpen:      open,
			LastError:        st.lastError,
			AuthFailed:       st.authFailed,
		}
		if open && st.circuitUntil != nil {
			cp := *st.circuitUntil
			item.CircuitUntil = &cp
		}
		out[norm] = item
	}
	return out
}

// ResetAll 清空全部站点的熔断状态，返回清理数量。
func (s *SiteHealthSentinel) ResetAll() int {
	s.mu.Lock()
	n := len(s.states)
	resetHook := s.resetHook
	s.states = make(map[string]*siteHealthState)
	s.mu.Unlock()
	if resetHook != nil {
		resetHook("")
	}
	return n
}

// CheckRateLimit 检查站点滑动窗口流控（limitInterval 秒内最多 limitCount 次，每次至少间隔 limitSeconds 秒）。
// 返回 limited=true 表示应限流跳过。
func (s *SiteHealthSentinel) CheckRateLimit(domainRaw string, limitInterval, limitCount, limitSeconds int) (bool, string) {
	return s.WaitRateLimit(context.Background(), domainRaw, limitInterval, limitCount, limitSeconds, 0)
}

// WaitRateLimit 检查站点滑动窗口流控并在短窗口内平滑等待退避：
// - 若立即可放行：记录本次时间戳并返回 limited=false；
// - 若距下次放行时间 <= maxWait 且不超出 ctx 截止时间：在锁外按 ctx 可取消地等待后再重判；
// - 若需等待时间超过 maxWait 或 ctx 被取消：立即返回 limited=true 及原因，避免长阻塞。
func (s *SiteHealthSentinel) WaitRateLimit(
	ctx context.Context,
	domainRaw string,
	limitInterval, limitCount, limitSeconds int,
	maxWait time.Duration,
) (bool, string) {
	hasWindow := limitInterval > 0 && limitCount > 0
	hasInterval := limitSeconds > 0
	if !hasWindow && !hasInterval {
		return false, ""
	}
	norm := NormalizeDomain(domainRaw)
	if norm == "" {
		return false, ""
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var startWall time.Time
	for {
		if ctx.Err() != nil {
			return true, "context_cancelled"
		}

		s.rateMu.Lock()
		now := s.nowFunc()
		if startWall.IsZero() {
			startWall = now
		}
		logs := s.rateLogs[norm]
		if hasWindow {
			cutoff := now.Add(-time.Duration(limitInterval) * time.Second)
			kept := logs[:0]
			for _, ts := range logs {
				if ts.After(cutoff) {
					kept = append(kept, ts)
				}
			}
			logs = kept
		} else if hasInterval && len(logs) > 1 {
			// 仅配置最小间隔时原地保留最近一条，避免切片容量收缩触发反复堆分配
			logs[0] = logs[len(logs)-1]
			logs = logs[:1]
		}

		var wait time.Duration
		limReason := ""
		if hasInterval && len(logs) > 0 {
			nextAllowed := logs[len(logs)-1].Add(time.Duration(limitSeconds) * time.Second)
			if nextAllowed.After(now) {
				wait = nextAllowed.Sub(now)
				limReason = "触发站点最小请求间隔流控"
			}
		}
		if hasWindow && len(logs) >= limitCount {
			oldestActive := logs[len(logs)-limitCount]
			nextAllowed := oldestActive.Add(time.Duration(limitInterval) * time.Second)
			if nextAllowed.After(now) {
				if w := nextAllowed.Sub(now); w > wait {
					wait = w
					limReason = "触发站点时间窗口次数流控"
				}
			}
		}

		if wait <= 0 {
			if ctx.Err() != nil {
				s.rateLogs[norm] = logs
				s.rateMu.Unlock()
				return true, "context_cancelled"
			}
			if !hasWindow && hasInterval {
				s.rateLogs[norm] = append(logs[:0], now)
			} else {
				s.rateLogs[norm] = append(logs, now)
			}
			s.rateMu.Unlock()
			return false, ""
		}

		s.rateLogs[norm] = logs
		s.rateMu.Unlock()

		if maxWait <= 0 {
			return true, limReason
		}
		remaining := maxWait - now.Sub(startWall)
		if remaining <= 0 || wait > remaining {
			return true, limReason
		}
		if dl, hasDL := ctx.Deadline(); hasDL && !now.Add(wait).Before(dl) {
			return true, limReason
		}

		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return true, "context_cancelled"
		}
	}
}

// HTTPStatusError 表示远端站点返回非预期 HTTP 状态码，供健康哨兵精确区分 401/403 鉴权失效与 5xx/404 故障。
type HTTPStatusError struct {
	StatusCode int
	Message    string
}

func (e *HTTPStatusError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// AuthFailed 仅 HTTP 401/403 视为鉴权失效；5xx/404/429 等均不属于鉴权失败。
func (e *HTTPStatusError) AuthFailed() bool {
	if e == nil {
		return false
	}
	return e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden
}

// IsAuthFailedError 精确判定错误是否属于明确的站点鉴权失效（HTTP 401/403、登录页跳转或明确未登录业务错误）。
// 先检查结构化错误并剥离 *url.Error，严禁对包含完整 URL 的错误文本做裸 "401"/"403" 子串匹配，防止 ?cat401=1 等参数在超时/EOF 时误判。
func IsAuthFailedError(err error) bool {
	if err == nil {
		return false
	}
	var authErr interface{ AuthFailed() bool }
	if errors.As(err, &authErr) {
		return authErr.AuthFailed()
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		if urlErr.Timeout() {
			return false
		}
		return IsAuthFailedError(urlErr.Err)
	}
	if errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return false
	}

	low := strings.ToLower(stripURLsFromErrorText(err.Error()))
	if strings.Contains(low, "cloudflare") || strings.Contains(low, "质询") || strings.Contains(low, "challenge") {
		return false
	}
	return strings.Contains(low, "未登录") ||
		strings.Contains(low, "鉴权失效") ||
		strings.Contains(low, "鉴权失败") ||
		strings.Contains(low, "cookie 可能已失效") ||
		strings.Contains(low, "http 401") ||
		strings.Contains(low, "http 403") ||
		strings.Contains(low, "status 401") ||
		strings.Contains(low, "status 403") ||
		strings.Contains(low, "401 unauthorized") ||
		strings.Contains(low, "403 forbidden")
}

func stripURLsFromErrorText(raw string) string {
	if !strings.Contains(raw, "http://") && !strings.Contains(raw, "https://") {
		return raw
	}
	parts := strings.Fields(raw)
	for i, p := range parts {
		if !strings.Contains(p, "http://") && !strings.Contains(p, "https://") {
			continue
		}
		trimmed := strings.Trim(p, `"'():;,`)
		if u, err := url.Parse(trimmed); err == nil && u.Scheme != "" && u.Host != "" {
			u.User = nil
			u.RawQuery = ""
			u.Fragment = ""
			parts[i] = strings.Replace(p, trimmed, u.String(), 1)
		}
	}
	return strings.Join(parts, " ")
}
