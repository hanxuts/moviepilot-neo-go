package cloud115

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// DefaultCookieAuthBackoff 定义 Cookie 确定性认证失效后自动轮询的默认长退避窗口（彻底止血，避免每 15 分钟刷 WARN）。
const DefaultCookieAuthBackoff = 6 * time.Hour

// ErrCookieAuthExpired 表示 115 Cookie 会话已确定性失效（如 errno=990001 登录超时），需用户重新登录。
var ErrCookieAuthExpired = errors.New("cloud115: Cookie 会话已过期，请重新登录")

// CookieAuthStatus 表示 115 Cookie 通道认证健康状态快照（完全脱敏，不含任何凭据）。
type CookieAuthStatus struct {
	Expired      bool      `json:"expired"`
	Error        string    `json:"error,omitempty"`
	FailedAt     time.Time `json:"failed_at,omitempty"`
	FailCount    int       `json:"fail_count,omitempty"`
	BackoffUntil time.Time `json:"backoff_until,omitempty"`
}

// cookieAuthExpiredError 携带脱敏 errno 与提示文本的确定性 Cookie 失效错误。
type cookieAuthExpiredError struct {
	Code    string
	Message string
	Detail  string
}

func (e *cookieAuthExpiredError) Error() string {
	if e.Detail != "" {
		return e.Detail
	}
	return fmt.Sprintf("%s (%s)", ErrCookieAuthExpired.Error(), sanitizeCookieAuthError(e.Code, e.Message))
}

func (e *cookieAuthExpiredError) Unwrap() error {
	return ErrCookieAuthExpired
}

// IsCookieAuthExpiredError 判断错误是否属于 115 Cookie 确定性登录/会话失效。
func IsCookieAuthExpiredError(err error) bool {
	return errors.Is(err, ErrCookieAuthExpired)
}

// isCookieAuthExpiredCode 判定 115 Cookie 接口返回的业务错误码/提示是否属于确定性登录失效。
// 严格区分瞬时限流（405/429/40101012/访问上限）与非 Web 端受限回退码（errno=99）。
func isCookieAuthExpiredCode(code string, msg string) bool {
	c := strings.TrimSpace(code)
	lowMsg := strings.ToLower(strings.TrimSpace(msg))

	// 瞬时限流、风控或排序切换码绝不判为 Cookie 过期
	switch c {
	case "99", "405", "429", "40101012", "20130827":
		return false
	}
	if strings.Contains(lowMsg, "访问上限") || strings.Contains(lowMsg, "限流") || strings.Contains(lowMsg, "频繁") {
		return false
	}

	// 明确确定性登录/会话失效码：990001（登录超时，请重新登录）、990002、990003 及 6 位 99xxxx 认证失效族
	if n, err := strconv.ParseInt(c, 10, 64); err == nil {
		if n >= 990000 && n <= 999999 {
			return true
		}
	}

	// 无有效数字错误码时的文案兜底（仅匹配明确的会话过期/重新登录提示）
	if strings.Contains(lowMsg, "登录超时") ||
		strings.Contains(lowMsg, "请重新登录") ||
		strings.Contains(lowMsg, "未登录") ||
		strings.Contains(lowMsg, "会话失效") ||
		strings.Contains(lowMsg, "session expired") {
		return true
	}
	return false
}

// isCookieRateLimitCode 判定 115 Cookie/分享接口返回的业务错误码或文案是否属于限流/风控退避信号。
func isCookieRateLimitCode(code string, msg string) bool {
	c := strings.TrimSpace(code)
	switch c {
	case "405", "429", "40101012":
		return true
	}
	lowMsg := strings.ToLower(strings.TrimSpace(msg))
	return strings.Contains(lowMsg, "too many requests") ||
		strings.Contains(lowMsg, "访问上限") ||
		strings.Contains(lowMsg, "限流") ||
		strings.Contains(lowMsg, "频繁")
}

// sanitizeCookieAuthError 构造完全脱敏、简洁可读的 Cookie 失效原因，严禁包含任何凭据或路径。
func sanitizeCookieAuthError(code string, msg string) string {
	cleanMsg := strings.TrimSpace(msg)
	// 防御性过滤：若远端异常回显包含敏感键值则替换成通用提示
	upper := strings.ToUpper(cleanMsg)
	if strings.Contains(upper, "UID=") || strings.Contains(upper, "CID=") ||
		strings.Contains(upper, "SEID=") || strings.Contains(upper, "KID=") ||
		strings.Contains(upper, "COOKIE:") || strings.Contains(upper, "BEARER ") {
		cleanMsg = "登录超时，请重新登录"
	}
	if cleanMsg == "" {
		cleanMsg = "登录超时，请重新登录"
	}
	runes := []rune(cleanMsg)
	if len(runes) > 120 {
		cleanMsg = string(runes[:120]) + "…"
	}
	c := strings.TrimSpace(code)
	if c != "" && c != "0" {
		return fmt.Sprintf("%s (errno=%s)", cleanMsg, c)
	}
	return cleanMsg
}

func cookiePoolEqual(a, b []CookieCredential) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].App != b[i].App ||
			strings.TrimSpace(a[i].Cookie) != strings.TrimSpace(b[i].Cookie) ||
			a[i].Disabled != b[i].Disabled {
			return false
		}
	}
	return true
}

// SetCookieAuthBackoff 配置 Cookie 认证失效后的自动调度退避时长（供运行期调优或单测缩短窗口）。
func (c *Client) SetCookieAuthBackoff(d time.Duration) {
	if c == nil || d <= 0 {
		return
	}
	c.cookieAuthMu.Lock()
	c.cookieAuthBackoff = d
	c.cookieAuthMu.Unlock()
}

func (c *Client) cookieAuthBackoffDuration() time.Duration {
	if c == nil {
		return DefaultCookieAuthBackoff
	}
	c.cookieAuthMu.RLock()
	d := c.cookieAuthBackoff
	c.cookieAuthMu.RUnlock()
	if d <= 0 {
		return DefaultCookieAuthBackoff
	}
	return d
}

// CookieAuthStatus 返回当前 115 Cookie 通道的认证健康状态快照。
func (c *Client) CookieAuthStatus() CookieAuthStatus {
	if c == nil {
		return CookieAuthStatus{}
	}
	c.cookieAuthMu.RLock()
	defer c.cookieAuthMu.RUnlock()
	return CookieAuthStatus{
		Expired:      c.cookieAuthExpired,
		Error:        c.cookieAuthError,
		FailedAt:     c.cookieAuthFailedAt,
		FailCount:    c.cookieAuthFailCount,
		BackoffUntil: c.cookieAuthBackoffTo,
	}
}

// IsCookieAuthExpired 返回 115 Cookie 通道当前是否已被标记为确定性认证失效。
func (c *Client) IsCookieAuthExpired() bool {
	if c == nil {
		return false
	}
	c.cookieAuthMu.RLock()
	expired := c.cookieAuthExpired
	c.cookieAuthMu.RUnlock()
	return expired
}

// IsCookieAuthInBackoff 返回 115 Cookie 通道当前是否处于认证失效退避窗口内。
func (c *Client) IsCookieAuthInBackoff() bool {
	if c == nil {
		return false
	}
	now := time.Now()
	c.cookieAuthMu.RLock()
	inBackoff := c.cookieAuthExpired && now.Before(c.cookieAuthBackoffTo)
	c.cookieAuthMu.RUnlock()
	return inBackoff
}

// RecordCookieAuthExpired 记录一次 115 Cookie 确定性认证失效并刷新退避窗口。
// 返回 firstTransition=true 表示首次由正常态转入失效态（调用方可据此仅打 1 条 WARN）。
func (c *Client) RecordCookieAuthExpired(_ context.Context, code, msg string) (firstTransition bool) {
	if c == nil {
		return false
	}
	now := time.Now()
	reason := sanitizeCookieAuthError(code, msg)

	c.cookieAuthMu.Lock()
	backoff := c.cookieAuthBackoff
	if backoff <= 0 {
		backoff = DefaultCookieAuthBackoff
	}
	firstTransition = !c.cookieAuthExpired
	c.cookieAuthExpired = true
	c.cookieAuthError = reason
	c.cookieAuthFailedAt = now
	c.cookieAuthFailCount++
	c.cookieAuthBackoffTo = now.Add(backoff)
	c.cookieAuthMu.Unlock()
	return firstTransition
}

// RecordCookieAuthSuccess 在 Cookie 请求成功后自动清除确定性认证失效标记与失败计数。
func (c *Client) RecordCookieAuthSuccess() {
	c.ResetCookieAuthState()
}

// ResetCookieAuthState 重置 115 Cookie 通道认证失效标记、失败计数与退避窗口。
func (c *Client) ResetCookieAuthState() {
	if c == nil {
		return
	}
	c.cookieAuthMu.Lock()
	c.cookieAuthExpired = false
	c.cookieAuthError = ""
	c.cookieAuthFailedAt = time.Time{}
	c.cookieAuthFailCount = 0
	c.cookieAuthBackoffTo = time.Time{}
	c.cookieAuthMu.Unlock()
}
