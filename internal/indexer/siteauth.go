package indexer

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	// SystemConfigKeyUserSiteAuthParams 100% 兼容存量 systemconfig 键名。
	SystemConfigKeyUserSiteAuthParams = "UserSiteAuthParams"
	// SystemConfigKeySiteAuthReceipt 存放本机 SECRET_KEY HMAC 签名的 30 天宽限票据。
	SystemConfigKeySiteAuthReceipt = "SiteAuthReceipt"

	DefaultAuthGraceDuration       = 30 * 24 * time.Hour
	DefaultReverifyMinAge          = 12 * time.Hour
	DefaultGraceReverifyBackoff    = time.Hour
	encParamPrefix                 = "enc:v1:"
	errUndecryptableCipherParamMsg = "认证参数包含无法被当前实例密钥解密的密文，请重新输入明文认证信息"
)

// AuthDiagCode 精确区分四类站点认证诊断码。
type AuthDiagCode string

const (
	DiagOK                 AuthDiagCode = "ok"
	DiagNetworkError       AuthDiagCode = "network_error"
	DiagSiteMaintenance    AuthDiagCode = "site_maintenance"
	DiagInvalidCredentials AuthDiagCode = "invalid_credentials"
	DiagRequirementNotMet  AuthDiagCode = "requirement_not_met"
)

// FlexStringMap 兼容存量 PG17/Python 写入的数值型、布尔型与字符串参数（反序列化自动转为 string 并忽略 null）。
type FlexStringMap map[string]string

// UnmarshalJSON 将 JSON 对象中的 string、number（保留整数/原始字面量避免科学计数法）、bool 转为 string，忽略 null。
func (m *FlexStringMap) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*m = nil
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		return err
	}
	out := make(FlexStringMap, len(raw))
	for k, v := range raw {
		if v == nil {
			continue
		}
		switch tv := v.(type) {
		case string:
			out[k] = tv
		case json.Number:
			out[k] = tv.String()
		case bool:
			out[k] = strconv.FormatBool(tv)
		default:
			return fmt.Errorf("认证参数 %q 不支持非标量类型 %T", k, v)
		}
	}
	*m = out
	return nil
}

// UserSiteAuthParams 兼容存量 GET/POST /api/v1/site/auth 及 SystemConfigKey.UserSiteAuthParams。
type UserSiteAuthParams struct {
	Site         string        `json:"site"`
	Params       FlexStringMap `json:"params"`
	BackupSite   string        `json:"backup_site,omitempty"`
	BackupParams FlexStringMap `json:"backup_params,omitempty"`
}

// SiteAuthReceipt 记录由本机 SECRET_KEY 签名的离线宽限凭证，防止站点临时 5xx/维护导致伪掉认证。
type SiteAuthReceipt struct {
	Version    int       `json:"version"`
	Site       string    `json:"site"`
	AuthLevel  int       `json:"auth_level"`
	ParamsHash string    `json:"params_hash"`
	IssuedAt   time.Time `json:"issued_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	VerifiedAt time.Time `json:"verified_at"`
	UsedBackup bool      `json:"used_backup,omitempty"`
	Signature  string    `json:"signature"`
}

// AuthResult 表示一次站点认证或后台复验的完整诊断结果（绝不包含凭据明文）。
type AuthResult struct {
	Success    bool         `json:"success"`
	AuthLevel  int          `json:"auth_level"`
	Site       string       `json:"site"`
	UsedBackup bool         `json:"used_backup,omitempty"`
	DiagCode   AuthDiagCode `json:"diag_code"`
	Message    string       `json:"message"`
	ElapsedMs  int64        `json:"elapsed_ms"`
	GraceUntil *time.Time   `json:"grace_until,omitempty"`
}

// SiteAuthStatus 对外展示的站点认证状态卡片快照（用于五域设置中心 ④）。
type SiteAuthStatus struct {
	AuthLevel      int          `json:"auth_level"`
	Authenticated  bool         `json:"authenticated"`
	PrimarySite    string       `json:"primary_site,omitempty"`
	BackupSite     string       `json:"backup_site,omitempty"`
	InGraceMode    bool         `json:"in_grace_mode"`
	GraceUntil     *time.Time   `json:"grace_until,omitempty"`
	LastVerifiedAt *time.Time   `json:"last_verified_at,omitempty"`
	LastDiagCode   AuthDiagCode `json:"last_diag_code,omitempty"`
	LastMessage    string       `json:"last_message,omitempty"`
	LastElapsedMs  int64        `json:"last_elapsed_ms,omitempty"`
}

// RemoteAuthVerifier 允许单测或自定义协议替换远端站点核验器。
type RemoteAuthVerifier func(ctx context.Context, siteKey string, spec AuthSiteSpec, params map[string]string) (AuthDiagCode, string)

// SiteCookieLookup 根据站点域名从本地已配置站点读取运行时 Cookie 与 User-Agent，
// 供已切换至 rsskey / 登录态核验的站点（如观众站）在标准 passkey RSS 返回 403 时执行真实账号验真。
type SiteCookieLookup func(ctx context.Context, domain string) (cookie string, ua string)

// ReverifyOptions 控制站点认证复验的新鲜度短路、宽限恢复退避与强制策略。
type ReverifyOptions struct {
	// Force 为 true 时跳过新鲜度/宽限退避门禁，始终发起实网复验并输出 INFO 日志（适用于手动接口与兼容 Reverify）。
	Force bool
	// MinAge 控制非强制模式下已认证票据的新鲜度窗口（<=0 时默认 DefaultReverifyMinAge = 12h）。
	MinAge time.Duration
	// GraceBackoff 控制处于 inGraceMode（上次网络/5xx 临时失败）时的后台恢复重试退避间隔（<=0 时默认 DefaultGraceReverifyBackoff = 1h）。
	GraceBackoff time.Duration
}

// SiteAuthManager 纯 Go 跨平台站点认证管理器，实现 domain.SiteAuthProvider。
type SiteAuthManager struct {
	registry         *BundleRegistry
	store            domain.SystemConfigStore
	events           domain.EventPublisher
	secretKey        []byte
	graceDuration    time.Duration
	httpClient       *http.Client
	verifier         RemoteAuthVerifier
	siteCookieLookup SiteCookieLookup
	nowFunc          func() time.Time
	logger           *slog.Logger

	mu                  sync.RWMutex
	bgWG                sync.WaitGroup
	authLevel           int
	receipt             *SiteAuthReceipt
	primarySite         string
	backupSite          string
	inGraceMode         bool
	lastReverifyAttempt time.Time
	lastDiagCode        AuthDiagCode
	lastMessage         string
	lastElapsed         int64
}

// SiteAuthOptions 配置 SiteAuthManager。
type SiteAuthOptions struct {
	Registry         *BundleRegistry
	Store            domain.SystemConfigStore
	Events           domain.EventPublisher
	SecretKey        string
	GraceDuration    time.Duration
	HTTPClient       *http.Client
	Verifier         RemoteAuthVerifier
	SiteCookieLookup SiteCookieLookup
	NowFunc          func() time.Time
	Logger           *slog.Logger
}

// NewSiteAuthManager 创建纯 Go 站点认证管理器。
func NewSiteAuthManager(opts SiteAuthOptions) *SiteAuthManager {
	grace := opts.GraceDuration
	if grace <= 0 {
		grace = DefaultAuthGraceDuration
	}
	cli := opts.HTTPClient
	if cli == nil {
		cli = &http.Client{Timeout: 15 * time.Second}
	}
	nowFn := opts.NowFunc
	if nowFn == nil {
		nowFn = time.Now
	}
	key := strings.TrimSpace(opts.SecretKey)
	if key == "" {
		key = "mp-neo-go-default-ephemeral-key"
	}
	m := &SiteAuthManager{
		registry:         opts.Registry,
		store:            opts.Store,
		events:           opts.Events,
		secretKey:        []byte(key),
		graceDuration:    grace,
		httpClient:       cli,
		siteCookieLookup: opts.SiteCookieLookup,
		nowFunc:          nowFn,
		logger:           opts.Logger,
		authLevel:        1,
	}
	if opts.Verifier != nil {
		m.verifier = opts.Verifier
	} else {
		m.verifier = m.defaultVerifyRemote
	}
	return m
}

// SetLogger 注入站点认证结构化日志记录器（由 L3 SiteChain / L4 装配）。
func (m *SiteAuthManager) SetLogger(l *slog.Logger) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.logger = l
	m.mu.Unlock()
}

// HasLogger 返回站点认证管理器是否已配置日志记录器。
func (m *SiteAuthManager) HasLogger() bool {
	return m.getLogger() != nil
}

func (m *SiteAuthManager) getLogger() *slog.Logger {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	l := m.logger
	m.mu.RUnlock()
	return l
}

// AuthLevel 实现 domain.SiteAuthProvider（1=仅公开站，2=全量解锁）。
func (m *SiteAuthManager) AuthLevel(_ context.Context) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.authLevel < 1 {
		return 1
	}
	return m.authLevel
}

// GetAuthSites 返回可认证站点清单（兼容 GET /api/v1/site/auth）。
func (m *SiteAuthManager) GetAuthSites() map[string]AuthSiteSpec {
	if m.registry == nil {
		return map[string]AuthSiteSpec{}
	}
	return m.registry.GetAuthSites()
}

// Status 返回供设置中心展示的认证状态卡片快照（严禁泄露凭据）。
func (m *SiteAuthManager) Status() SiteAuthStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	st := SiteAuthStatus{
		AuthLevel:     m.authLevel,
		Authenticated: m.authLevel >= 2,
		PrimarySite:   m.primarySite,
		BackupSite:    m.backupSite,
		InGraceMode:   m.inGraceMode,
		LastDiagCode:  m.lastDiagCode,
		LastMessage:   m.lastMessage,
		LastElapsedMs: m.lastElapsed,
	}
	if m.receipt != nil {
		exp := m.receipt.ExpiresAt
		ver := m.receipt.VerifiedAt
		st.GraceUntil = &exp
		st.LastVerifiedAt = &ver
	}
	return st
}

// Bootstrap 启动期零阻塞验签：
// 1. 若存在本机有效且未过期的 SiteAuthReceipt，毫秒级验签立即解锁 auth_level = 2（零网络阻塞）；
// 2. 若票据仍在新鲜度窗口内（< DefaultReverifyMinAge）且参数已完成加密存储，跳过启动期实网复验避免每次重启都打站点；
// 3. 若票据已超出新鲜度窗口、尚未达到 auth_level = 2 或存量参数待明文迁移，则在后台异步执行非强制 Reverify，仅明确凭据失效才降级告警。
func (m *SiteAuthManager) Bootstrap(ctx context.Context) SiteAuthStatus {
	savedParams, needsEncrypt, _ := m.loadStoredParamsWithMeta(ctx)
	if savedParams != nil {
		m.mu.Lock()
		m.primarySite = savedParams.Site
		m.backupSite = savedParams.BackupSite
		m.mu.Unlock()
	}

	needAsyncReverify := savedParams != nil && strings.TrimSpace(savedParams.Site) != ""
	now := m.nowFunc().UTC()

	if rec, ok := m.loadValidReceipt(ctx); ok {
		age := now.Sub(rec.VerifiedAt)
		fresh := rec.AuthLevel >= 2 && age >= 0 && age < DefaultReverifyMinAge && !needsEncrypt
		m.mu.Lock()
		m.authLevel = rec.AuthLevel
		m.receipt = rec
		if m.primarySite == "" {
			m.primarySite = rec.Site
		}
		if fresh {
			m.inGraceMode = false
			m.lastDiagCode = DiagOK
			m.lastMessage = "离线签名票据仍在新鲜期内，跳过启动期实网复验"
			needAsyncReverify = false
		} else {
			m.inGraceMode = true
			m.lastDiagCode = DiagOK
			m.lastMessage = "离线签名票据验签通过，后台异步复验中"
		}
		m.mu.Unlock()
	}

	status := m.Status()
	if needAsyncReverify {
		m.bgWG.Add(1)
		go func() {
			defer m.bgWG.Done()
			reverifyCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			_, _ = m.ReverifyWithOptions(reverifyCtx, ReverifyOptions{Force: false})
		}()
	}
	return status
}

// WaitBackground 等待启动期后台异步复验协程结束（用于测试与优雅停机）。
func (m *SiteAuthManager) WaitBackground() {
	m.bgWG.Wait()
}

// Authenticate 执行用户提交的站点认证（对应 POST /api/v1/site/auth）。
// 支持主认证站失败时的备用认证站容灾兜底，成功后 AES-GCM 加密存储参数并签发 30 天 HMAC 票据。
func (m *SiteAuthManager) Authenticate(ctx context.Context, req UserSiteAuthParams) AuthResult {
	start := m.nowFunc()
	siteKey := strings.ToLower(strings.TrimSpace(req.Site))
	if siteKey == "" || len(req.Params) == 0 {
		elapsed := m.nowFunc().Sub(start).Milliseconds()
		if l := m.getLogger(); l != nil {
			l.WarnContext(ctx, "站点认证失败：缺少认证站点或认证参数",
				"site", siteKey, "diag_code", string(DiagInvalidCredentials), "span_ms", elapsed)
		}
		return AuthResult{
			Success:   false,
			AuthLevel: m.AuthLevel(ctx),
			Site:      siteKey,
			DiagCode:  DiagInvalidCredentials,
			Message:   "请输入认证站点和认证参数",
			ElapsedMs: elapsed,
		}
	}

	authSites := m.GetAuthSites()
	primarySpec, ok := authSites[siteKey]
	if !ok {
		elapsed := m.nowFunc().Sub(start).Milliseconds()
		if l := m.getLogger(); l != nil {
			l.WarnContext(ctx, fmt.Sprintf("站点认证失败：不支持的认证站点[%s]", siteKey),
				"site", siteKey, "diag_code", string(DiagInvalidCredentials), "span_ms", elapsed)
		}
		return AuthResult{
			Success:   false,
			AuthLevel: m.AuthLevel(ctx),
			Site:      siteKey,
			DiagCode:  DiagInvalidCredentials,
			Message:   fmt.Sprintf("不支持的认证站点：%s", siteKey),
			ElapsedMs: elapsed,
		}
	}

	plainPrimaryMap, decErr := m.decryptAndValidateParamMap(req.Params)
	if decErr != nil {
		elapsed := m.nowFunc().Sub(start).Milliseconds()
		if l := m.getLogger(); l != nil {
			l.WarnContext(ctx, fmt.Sprintf("站点认证密文参数校验失败[%s]：%s", siteKey, decErr.Error()),
				"site", siteKey, "diag_code", string(DiagInvalidCredentials), "span_ms", elapsed)
		}
		return AuthResult{
			Success:   false,
			AuthLevel: m.AuthLevel(ctx),
			Site:      siteKey,
			DiagCode:  DiagInvalidCredentials,
			Message:   decErr.Error(),
			ElapsedMs: elapsed,
		}
	}
	plainBackupMap, bDecErr := m.decryptAndValidateParamMap(req.BackupParams)
	if bDecErr != nil {
		elapsed := m.nowFunc().Sub(start).Milliseconds()
		if l := m.getLogger(); l != nil {
			l.WarnContext(ctx, fmt.Sprintf("备用站点认证密文参数校验失败[%s]：%s", req.BackupSite, bDecErr.Error()),
				"site", siteKey, "diag_code", string(DiagInvalidCredentials), "span_ms", elapsed)
		}
		return AuthResult{
			Success:   false,
			AuthLevel: m.AuthLevel(ctx),
			Site:      siteKey,
			DiagCode:  DiagInvalidCredentials,
			Message:   bDecErr.Error(),
			ElapsedMs: elapsed,
		}
	}

	if err := validateRequiredParams(siteKey, primarySpec, plainPrimaryMap); err != nil {
		elapsed := m.nowFunc().Sub(start).Milliseconds()
		if l := m.getLogger(); l != nil {
			l.WarnContext(ctx, fmt.Sprintf("站点认证参数校验失败[%s]：%s", siteKey, err.Error()),
				"site", siteKey, "diag_code", string(DiagInvalidCredentials), "span_ms", elapsed)
		}
		return AuthResult{
			Success:   false,
			AuthLevel: m.AuthLevel(ctx),
			Site:      siteKey,
			DiagCode:  DiagInvalidCredentials,
			Message:   err.Error(),
			ElapsedMs: elapsed,
		}
	}

	normPrimaryParams := normalizeAuthParamsForSite(siteKey, primarySpec, plainPrimaryMap)
	diag, msg := m.verifier(ctx, siteKey, primarySpec, normPrimaryParams)
	usedBackup := false
	activeSite := siteKey
	activeParams := normPrimaryParams

	// 主站未通过且配置了备用站时，自动容灾兜底验证备用站
	if diag != DiagOK && strings.TrimSpace(req.BackupSite) != "" && len(plainBackupMap) > 0 {
		backupKey := strings.ToLower(strings.TrimSpace(req.BackupSite))
		if backupSpec, bok := authSites[backupKey]; bok && validateRequiredParams(backupKey, backupSpec, plainBackupMap) == nil {
			normBackupParams := normalizeAuthParamsForSite(backupKey, backupSpec, plainBackupMap)
			bDiag, bMsg := m.verifier(ctx, backupKey, backupSpec, normBackupParams)
			if bDiag == DiagOK {
				diag = DiagOK
				msg = fmt.Sprintf("主认证站（%s）暂不可用，已通过备用站（%s）完成认证：%s", siteKey, backupKey, bMsg)
				usedBackup = true
				activeSite = backupKey
				activeParams = normBackupParams
			}
		}
	}

	elapsed := m.nowFunc().Sub(start).Milliseconds()
	if diag != DiagOK {
		m.mu.Lock()
		m.lastDiagCode = diag
		m.lastMessage = msg
		m.lastElapsed = elapsed
		lvl := m.authLevel
		m.mu.Unlock()
		if l := m.getLogger(); l != nil {
			l.WarnContext(ctx, fmt.Sprintf("站点认证失败[%s]（诊断码：%s）：%s", siteKey, diag, msg),
				"site", siteKey, "diag_code", string(diag), "auth_level", lvl, "span_ms", elapsed, "reason", msg)
		}
		return AuthResult{
			Success:   false,
			AuthLevel: lvl,
			Site:      siteKey,
			DiagCode:  diag,
			Message:   msg,
			ElapsedMs: elapsed,
		}
	}

	now := m.nowFunc().UTC()
	rec := m.signReceipt(SiteAuthReceipt{
		Version:    1,
		Site:       activeSite,
		AuthLevel:  2,
		ParamsHash: hashAuthParams(activeSite, activeParams),
		IssuedAt:   now,
		VerifiedAt: now,
		ExpiresAt:  now.Add(m.graceDuration),
		UsedBackup: usedBackup,
	})

	if err := m.saveStoredParams(ctx, req); err != nil {
		if l := m.getLogger(); l != nil {
			l.WarnContext(ctx, fmt.Sprintf("保存站点认证参数失败[%s]：%s", siteKey, err.Error()),
				"site", siteKey, "diag_code", string(DiagInvalidCredentials), "span_ms", elapsed)
		}
		return AuthResult{
			Success:   false,
			AuthLevel: m.AuthLevel(ctx),
			Site:      siteKey,
			DiagCode:  DiagInvalidCredentials,
			Message:   err.Error(),
			ElapsedMs: elapsed,
		}
	}
	_ = m.saveReceipt(ctx, rec)

	m.mu.Lock()
	prevLevel := m.authLevel
	m.authLevel = 2
	m.receipt = &rec
	m.primarySite = siteKey
	m.backupSite = strings.ToLower(strings.TrimSpace(req.BackupSite))
	m.inGraceMode = false
	m.lastDiagCode = DiagOK
	m.lastMessage = firstNonEmpty(msg, "站点用户认证成功")
	m.lastElapsed = elapsed
	m.mu.Unlock()

	if prevLevel != 2 && m.events != nil {
		m.events.Publish(ctx, domain.EventSiteAuthChanged, map[string]any{
			"auth_level":  2,
			"site":        activeSite,
			"used_backup": usedBackup,
			"diag_code":   string(DiagOK),
		})
	}

	if l := m.getLogger(); l != nil {
		l.InfoContext(ctx, fmt.Sprintf("站点认证成功[%s]（auth_level=2，诊断码：%s）", activeSite, DiagOK),
			"site", activeSite, "primary_site", siteKey, "used_backup", usedBackup,
			"diag_code", string(DiagOK), "auth_level", 2, "span_ms", elapsed)
	}

	exp := rec.ExpiresAt
	return AuthResult{
		Success:    true,
		AuthLevel:  2,
		Site:       activeSite,
		UsedBackup: usedBackup,
		DiagCode:   DiagOK,
		Message:    firstNonEmpty(msg, "站点用户认证成功"),
		ElapsedMs:  elapsed,
		GraceUntil: &exp,
	}
}

// Reverify 对已保存的认证参数执行强制实网复验（适用于手动复验入口与既有调用兼容）。
func (m *SiteAuthManager) Reverify(ctx context.Context) (AuthResult, error) {
	return m.ReverifyWithOptions(ctx, ReverifyOptions{Force: true})
}

// ReverifyIfStale 执行非强制后台复验：票据新鲜期内短路跳过实网请求，宽限期遵循退避窗口恢复尝试。
func (m *SiteAuthManager) ReverifyIfStale(ctx context.Context) (AuthResult, error) {
	return m.ReverifyWithOptions(ctx, ReverifyOptions{Force: false})
}

// ReverifyWithOptions 对已保存的认证参数执行复验（支持非强制新鲜度短路、宽限退避与强制实网复验）：
// - 非强制模式且已认证（auth_level>=2 且 !inGraceMode）且票据在 MinAge 内：本地短路返回 DiagOK（0 外网请求、0 写库、0 INFO）；
// - 非强制模式且处于宽限态（inGraceMode）：遵循 GraceBackoff 退避间隔自动尝试恢复；
// - 网络错误 (network_error) 或站点临时维护/5xx (site_maintenance)：保持宽限期内 auth_level=2 不误降级；
// - 明确凭据失效 (invalid_credentials) 或条件不满足 (requirement_not_met)：先尝试备用站，仍失败才降级为 1 并广播告警。
func (m *SiteAuthManager) ReverifyWithOptions(ctx context.Context, opts ReverifyOptions) (AuthResult, error) {
	minAge := opts.MinAge
	if minAge <= 0 {
		minAge = DefaultReverifyMinAge
	}
	graceBackoff := opts.GraceBackoff
	if graceBackoff <= 0 {
		graceBackoff = DefaultGraceReverifyBackoff
	}

	start := m.nowFunc()
	checkNow := start.UTC()

	if !opts.Force {
		m.mu.RLock()
		curLevel := m.authLevel
		curInGrace := m.inGraceMode
		curReceipt := m.receipt
		curPrimary := m.primarySite
		lastAttempt := m.lastReverifyAttempt
		curDiag := m.lastDiagCode
		curMsg := m.lastMessage
		m.mu.RUnlock()

		if curLevel >= 2 && curReceipt != nil && m.verifyReceiptSignature(*curReceipt) && checkNow.Before(curReceipt.ExpiresAt) {
			if !curInGrace {
				age := checkNow.Sub(curReceipt.VerifiedAt)
				if age >= 0 && age < minAge {
					exp := curReceipt.ExpiresAt
					site := firstNonEmpty(curReceipt.Site, curPrimary)
					if l := m.getLogger(); l != nil {
						l.DebugContext(ctx, fmt.Sprintf("站点认证票据仍在新鲜期内[%s]，跳过后台实网复验", site),
							"site", site, "diag_code", string(DiagOK), "auth_level", curLevel,
							"verified_age_sec", int64(age.Seconds()), "min_age_sec", int64(minAge.Seconds()))
					}
					return AuthResult{
						Success:    true,
						AuthLevel:  curLevel,
						Site:       site,
						UsedBackup: curReceipt.UsedBackup,
						DiagCode:   DiagOK,
						Message:    "离线签名票据仍在有效新鲜期内，跳过本次实网复验",
						ElapsedMs:  m.nowFunc().Sub(start).Milliseconds(),
						GraceUntil: &exp,
					}, nil
				}
			} else if !lastAttempt.IsZero() {
				sinceAttempt := checkNow.Sub(lastAttempt)
				if sinceAttempt >= 0 && sinceAttempt < graceBackoff {
					exp := curReceipt.ExpiresAt
					site := firstNonEmpty(curPrimary, curReceipt.Site)
					diag := curDiag
					if diag == "" {
						diag = DiagNetworkError
					}
					if l := m.getLogger(); l != nil {
						l.DebugContext(ctx, fmt.Sprintf("站点认证宽限恢复处于退避期[%s]，暂缓后台实网复验", site),
							"site", site, "diag_code", string(diag), "auth_level", curLevel,
							"in_grace_mode", true, "retry_after_sec", int64((graceBackoff - sinceAttempt).Seconds()))
					}
					return AuthResult{
						Success:    true,
						AuthLevel:  curLevel,
						Site:       site,
						UsedBackup: curReceipt.UsedBackup,
						DiagCode:   diag,
						Message:    firstNonEmpty(curMsg, "宽限模式退避期内，暂缓本次实网复验"),
						ElapsedMs:  m.nowFunc().Sub(start).Milliseconds(),
						GraceUntil: &exp,
					}, nil
				}
			}
		}
	}

	saved, needsEncrypt, err := m.loadStoredParamsWithMeta(ctx)
	if err != nil || saved == nil || strings.TrimSpace(saved.Site) == "" {
		return AuthResult{
			Success:   false,
			AuthLevel: m.AuthLevel(ctx),
			DiagCode:  DiagInvalidCredentials,
			Message:   "未配置站点认证参数",
			ElapsedMs: m.nowFunc().Sub(start).Milliseconds(),
		}, err
	}

	authSites := m.GetAuthSites()
	primaryKey := strings.ToLower(strings.TrimSpace(saved.Site))
	primarySpec, ok := authSites[primaryKey]
	if !ok {
		return AuthResult{
			Success:   false,
			AuthLevel: m.AuthLevel(ctx),
			Site:      primaryKey,
			DiagCode:  DiagInvalidCredentials,
			Message:   "已保存的认证站点不在清单中",
			ElapsedMs: m.nowFunc().Sub(start).Milliseconds(),
		}, nil
	}

	normPrimary := normalizeAuthParamsForSite(primaryKey, primarySpec, saved.Params)
	diag, msg := m.verifier(ctx, primaryKey, primarySpec, normPrimary)
	usedBackup := false
	activeSite := primaryKey
	activeParams := normPrimary

	if diag != DiagOK && strings.TrimSpace(saved.BackupSite) != "" && len(saved.BackupParams) > 0 {
		backupKey := strings.ToLower(strings.TrimSpace(saved.BackupSite))
		if backupSpec, bok := authSites[backupKey]; bok {
			normBackup := normalizeAuthParamsForSite(backupKey, backupSpec, saved.BackupParams)
			bDiag, bMsg := m.verifier(ctx, backupKey, backupSpec, normBackup)
			if bDiag == DiagOK {
				diag = DiagOK
				msg = fmt.Sprintf("主站复验异常，备用认证站（%s）续验通过：%s", backupKey, bMsg)
				usedBackup = true
				activeSite = backupKey
				activeParams = normBackup
			}
		}
	}

	elapsed := m.nowFunc().Sub(start).Milliseconds()
	now := m.nowFunc().UTC()

	if diag == DiagOK {
		rec := m.signReceipt(SiteAuthReceipt{
			Version:    1,
			Site:       activeSite,
			AuthLevel:  2,
			ParamsHash: hashAuthParams(activeSite, activeParams),
			IssuedAt:   now,
			VerifiedAt: now,
			ExpiresAt:  now.Add(m.graceDuration),
			UsedBackup: usedBackup,
		})
		// 仅当存量参数包含未加密明文时透明升级为 AES-GCM 加密写回，避免每次复验都随机 nonce 重复覆写配置
		if needsEncrypt {
			_ = m.saveStoredParams(ctx, *saved)
		}
		_ = m.saveReceipt(ctx, rec)

		m.mu.Lock()
		prev := m.authLevel
		wasInGrace := m.inGraceMode
		m.authLevel = 2
		m.receipt = &rec
		m.primarySite = primaryKey
		m.backupSite = strings.ToLower(strings.TrimSpace(saved.BackupSite))
		m.inGraceMode = false
		m.lastReverifyAttempt = now
		m.lastDiagCode = DiagOK
		m.lastMessage = firstNonEmpty(msg, "复验通过")
		m.lastElapsed = elapsed
		m.mu.Unlock()

		if prev != 2 && m.events != nil {
			m.events.Publish(ctx, domain.EventSiteAuthChanged, map[string]any{
				"auth_level":  2,
				"site":        activeSite,
				"used_backup": usedBackup,
			})
		}
		if l := m.getLogger(); l != nil {
			logMsg := fmt.Sprintf("站点认证复验成功[%s]（诊断码：%s）", activeSite, DiagOK)
			logAttrs := []any{
				"site", activeSite, "primary_site", primaryKey, "used_backup", usedBackup,
				"diag_code", string(DiagOK), "auth_level", 2, "span_ms", elapsed,
			}
			// 非强制后台例行复验在认证状态无跃迁时降级 DEBUG，避免周期巡检刷屏；
			// 状态跃迁、宽限期恢复、切换备用站或手动强制触发维持 INFO。
			if !opts.Force && prev == 2 && !wasInGrace && !usedBackup {
				l.DebugContext(ctx, logMsg, logAttrs...)
			} else {
				l.InfoContext(ctx, logMsg, logAttrs...)
			}
		}
		exp := rec.ExpiresAt
		return AuthResult{
			Success:    true,
			AuthLevel:  2,
			Site:       activeSite,
			UsedBackup: usedBackup,
			DiagCode:   DiagOK,
			Message:    firstNonEmpty(msg, "复验通过"),
			ElapsedMs:  elapsed,
			GraceUntil: &exp,
		}, nil
	}

	// 关键容错防伪掉认证：网络异常或站点 5xx 维护期间，只要本地签名票据仍在 30 天宽限期内，绝不降级！
	if diag == DiagNetworkError || diag == DiagSiteMaintenance {
		m.mu.Lock()
		m.lastReverifyAttempt = now
		hasValidGrace := m.receipt != nil && m.verifyReceiptSignature(*m.receipt) && now.Before(m.receipt.ExpiresAt)
		if hasValidGrace {
			graceMsg := fmt.Sprintf("站点临时异常（%s），继续沿用 30 天离线宽限票据：%s", diag, msg)
			m.authLevel = 2
			m.inGraceMode = true
			m.lastDiagCode = diag
			m.lastMessage = graceMsg
			m.lastElapsed = elapsed
			exp := m.receipt.ExpiresAt
			m.mu.Unlock()
			if l := m.getLogger(); l != nil {
				l.WarnContext(ctx, fmt.Sprintf("站点认证复验遇到临时异常[%s]（诊断码：%s），继续沿用离线宽限票据", primaryKey, diag),
					"site", primaryKey, "diag_code", string(diag), "auth_level", 2,
					"in_grace_mode", true, "span_ms", elapsed, "reason", msg)
			}
			return AuthResult{
				Success:    true,
				AuthLevel:  2,
				Site:       primaryKey,
				DiagCode:   diag,
				Message:    graceMsg,
				ElapsedMs:  elapsed,
				GraceUntil: &exp,
			}, nil
		}
		m.lastDiagCode = diag
		m.lastMessage = msg
		m.lastElapsed = elapsed
		lvl := m.authLevel
		m.mu.Unlock()
		if l := m.getLogger(); l != nil {
			l.WarnContext(ctx, fmt.Sprintf("站点认证复验失败[%s]（诊断码：%s）：%s", primaryKey, diag, msg),
				"site", primaryKey, "diag_code", string(diag), "auth_level", lvl,
				"in_grace_mode", false, "span_ms", elapsed, "reason", msg)
		}
		return AuthResult{
			Success:   false,
			AuthLevel: lvl,
			Site:      primaryKey,
			DiagCode:  diag,
			Message:   msg,
			ElapsedMs: elapsed,
		}, nil
	}

	// 明确凭据吊销 (401/403) 或不再满足条件：降级并触发告警事件
	m.mu.Lock()
	prev := m.authLevel
	m.authLevel = 1
	m.inGraceMode = false
	m.receipt = nil
	m.lastReverifyAttempt = now
	m.lastDiagCode = diag
	m.lastMessage = msg
	m.lastElapsed = elapsed
	m.mu.Unlock()

	if l := m.getLogger(); l != nil {
		l.WarnContext(ctx, fmt.Sprintf("站点认证复验失效[%s]，权限降级至 auth_level=1（诊断码：%s）：%s", primaryKey, diag, msg),
			"site", primaryKey, "diag_code", string(diag), "auth_level", 1,
			"prev_auth_level", prev, "span_ms", elapsed, "reason", msg)
	}

	if prev != 1 && m.events != nil {
		m.events.Publish(ctx, domain.EventSiteAuthChanged, map[string]any{
			"auth_level": 1,
			"site":       primaryKey,
			"diag_code":  string(diag),
			"message":    msg,
		})
	}
	return AuthResult{
		Success:   false,
		AuthLevel: 1,
		Site:      primaryKey,
		DiagCode:  diag,
		Message:   msg,
		ElapsedMs: elapsed,
	}, nil
}

// BuildAuthParamsFromSite 支持在设置中心一键引用站点管理中已填好的站点凭证。
func (m *SiteAuthManager) BuildAuthParamsFromSite(site RuntimeSiteConfig) (UserSiteAuthParams, bool) {
	norm := NormalizeDomain(firstNonEmpty(site.Domain, site.URL))
	if norm == "" {
		return UserSiteAuthParams{}, false
	}
	for key, spec := range m.GetAuthSites() {
		if NormalizeDomain(spec.Domain) != norm && NormalizeDomain(spec.BaseURL) != norm {
			continue
		}
		params := map[string]string{}
		if _, needAPI := spec.Params["apikey"]; needAPI && site.APIKey != "" {
			params["apikey"] = site.APIKey
		}
		if _, needTok := spec.Params["token"]; needTok && firstNonEmpty(site.Token, site.APIKey) != "" {
			params["token"] = firstNonEmpty(site.Token, site.APIKey)
		}
		if _, needPK := spec.Params["passkey"]; needPK && site.Passkey != "" {
			params["passkey"] = site.Passkey
		}
		if len(params) > 0 {
			return UserSiteAuthParams{Site: key, Params: params}, true
		}
	}
	return UserSiteAuthParams{}, false
}

// defaultVerifyRemote 执行纯 Go HTTP 远端站点认证校验（自动区分 4 类诊断码，无 .so 依赖）。
func (m *SiteAuthManager) defaultVerifyRemote(ctx context.Context, siteKey string, spec AuthSiteSpec, params map[string]string) (AuthDiagCode, string) {
	urls := make([]string, 0, 1+len(spec.FallbackURLs))
	if strings.TrimSpace(spec.BaseURL) != "" {
		urls = append(urls, strings.TrimRight(spec.BaseURL, "/"))
	}
	for _, fu := range spec.FallbackURLs {
		if s := strings.TrimRight(strings.TrimSpace(fu), "/"); s != "" {
			urls = append(urls, s)
		}
	}
	if len(urls) == 0 {
		return DiagInvalidCredentials, fmt.Sprintf("认证站点 %s 缺少有效接口地址", siteKey)
	}

	var lastDiag AuthDiagCode = DiagNetworkError
	var lastMsg = "网络连接失败"

	for _, base := range urls {
		req, err := buildAuthHTTPRequest(ctx, siteKey, base, spec, params)
		if err != nil {
			lastDiag = DiagInvalidCredentials
			lastMsg = "构造认证请求失败"
			continue
		}
		resp, err := m.httpClient.Do(req)
		if err != nil {
			lastDiag = classifyNetError(err)
			lastMsg = "站点网络不可达或连接超时"
			continue
		}
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 128<<10))
		_ = resp.Body.Close()

		// 当主验证接口返回 404 且凭据含 passkey 时，自动降级尝试标准 NexusPHP Passkey RSS 校验端点
		if resp.StatusCode == http.StatusNotFound &&
			!strings.Contains(strings.ToLower(spec.Endpoint), "torrentrss.php") &&
			lookupAuthParam(siteKey, params, "passkey") != "" {
			rssSpec := spec
			rssSpec.Protocol = "nexusphp_passkey_rss"
			rssSpec.Endpoint = "/torrentrss.php?rows=1&passkey={passkey}"
			if fbReq, ferr := buildAuthHTTPRequest(ctx, siteKey, base, rssSpec, params); ferr == nil {
				if fbResp, fdoErr := m.httpClient.Do(fbReq); fdoErr == nil {
					fbBody, _ := io.ReadAll(io.LimitReader(fbResp.Body, 128<<10))
					_ = fbResp.Body.Close()
					diag, msg := classifyAuthHTTPResponse(fbResp.StatusCode, string(fbBody), rssSpec.Protocol, rssSpec.Endpoint)
					if diag == DiagOK {
						return DiagOK, msg
					}
					lastDiag = diag
					lastMsg = msg
					if diag == DiagInvalidCredentials || diag == DiagRequirementNotMet {
						return diag, msg
					}
					continue
				}
			}
		}

		diag, msg := classifyAuthHTTPResponse(resp.StatusCode, string(bodyBytes), spec.Protocol, spec.Endpoint)
		if diag == DiagOK {
			return DiagOK, msg
		}
		// 部分 NexusPHP 站点（如观众站）已将 torrentrss.php 切换为 rsskey，不再接受 passkey 参数（返回 403 missing rsskey）。
		// 若本地已配置同域名站点的有效登录态 Cookie，则执行真实 GET /userdetails.php?id={uid} 核验账号归属，避免误杀合法用户。
		// 纯 API Key / Token 协议（如 sunny_apikey / mteam_apikey）严禁回退发送网页 Cookie。
		isAPIOnlyProtocol := spec.Protocol == "sunny_apikey" || spec.Protocol == "mteam_apikey" ||
			spec.Protocol == "rousipro_token" || spec.Protocol == "api_key_verify" || spec.Protocol == "bearer_token_verify"
		if !isAPIOnlyProtocol && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound) && m.siteCookieLookup != nil {
			if okCookie, cookieMsg := m.verifyBySiteCookie(ctx, siteKey, base, spec, params); okCookie {
				return DiagOK, cookieMsg
			}
		}
		lastDiag = diag
		lastMsg = msg
		// 若明确为凭据错误或等级不满足，无需再试镜像域名
		if diag == DiagInvalidCredentials || diag == DiagRequirementNotMet {
			return diag, msg
		}
	}
	return lastDiag, lastMsg
}

func (m *SiteAuthManager) verifyBySiteCookie(ctx context.Context, siteKey, baseURL string, spec AuthSiteSpec, params map[string]string) (bool, string) {
	if m.siteCookieLookup == nil {
		return false, ""
	}
	dom := NormalizeDomain(firstNonEmpty(spec.Domain, baseURL))
	cookie, ua := m.siteCookieLookup(ctx, dom)
	if strings.TrimSpace(cookie) == "" {
		return false, ""
	}
	uid := firstNonEmpty(lookupAuthParam(siteKey, params, "uid"), lookupAuthParam(siteKey, params, "id"))
	normBase := normalizeSiteBaseURL(baseURL, dom)
	target := normBase + "/index.php"
	if uid != "" {
		target = normBase + "/userdetails.php?id=" + url.QueryEscape(uid)
	} else if isTJUPTDomain(dom) {
		target = normBase + "/torrents.php"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return false, ""
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("User-Agent", firstNonEmpty(ua, "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"))
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return false, ""
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || (resp.Request != nil && IsLoginRedirectURL(resp.Request.URL)) {
		return false, ""
	}
	body := string(bodyBytes)
	lower := strings.ToLower(body)
	if strings.Contains(lower, "just a moment") || strings.Contains(lower, "cf-browser-verification") ||
		strings.Contains(lower, `action="takelogin.php"`) || strings.Contains(lower, "login.php") && len(body) < 8000 {
		return false, ""
	}
	if uid != "" && !strings.Contains(body, "id="+uid) && !strings.Contains(lower, "userdetails") {
		return false, ""
	}
	if len(body) < 1500 {
		return false, ""
	}
	return true, "站点登录态与账号标识真实核验通过"
}

func buildAuthHTTPRequest(ctx context.Context, siteKey, baseURL string, spec AuthSiteSpec, params map[string]string) (*http.Request, error) {
	endpoint := spec.Endpoint
	if endpoint == "" {
		endpoint = "/"
	}
	for k, v := range params {
		endpoint = strings.ReplaceAll(endpoint, "{"+k+"}", url.QueryEscape(strings.TrimSpace(v)))
	}
	// 兜底替换标准占位符，防止仅传大写前缀键（如 AUDIENCES_PASSKEY）时占位符残留
	for _, stdKey := range []string{"passkey", "uid", "id", "username", "apikey", "token", "sign", "auth"} {
		placeholder := "{" + stdKey + "}"
		if strings.Contains(endpoint, placeholder) {
			if resolved := lookupAuthParam(siteKey, params, stdKey); resolved != "" {
				endpoint = strings.ReplaceAll(endpoint, placeholder, url.QueryEscape(resolved))
			}
		}
	}
	targetURL := baseURL + "/" + strings.TrimLeft(endpoint, "/")
	method := http.MethodGet
	var body io.Reader

	switch spec.Protocol {
	case "mteam_apikey":
		method = http.MethodPost
	case "iyuu_sign":
		u, err := url.Parse(targetURL)
		if err != nil {
			return nil, err
		}
		q := u.Query()
		q.Set("sign", lookupAuthParam(siteKey, params, "sign"))
		u.RawQuery = q.Encode()
		targetURL = u.String()
	case "nexusphp_passkey_api", "hddolby_id_passkey", "haidan_id_passkey":
		u, err := url.Parse(targetURL)
		if err != nil {
			return nil, err
		}
		q := u.Query()
		for k, v := range params {
			q.Set(k, strings.TrimSpace(v))
		}
		u.RawQuery = q.Encode()
		targetURL = u.String()
	}

	req, err := http.NewRequestWithContext(ctx, method, targetURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json, application/xml, text/xml, */*")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")

	switch spec.Protocol {
	case "mteam_apikey":
		req.Header.Set("x-api-key", lookupAuthParam(siteKey, params, "apikey"))
	case "rousipro_token", "bearer_token_verify":
		req.Header.Set("Authorization", "Bearer "+firstNonEmpty(lookupAuthParam(siteKey, params, "token"), lookupAuthParam(siteKey, params, "apikey")))
	case "sunny_apikey":
		ak := lookupAuthParam(siteKey, params, "apikey")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-API-Key", ak)
	case "api_key_verify":
		ak := lookupAuthParam(siteKey, params, "apikey")
		req.Header.Set("X-API-Key", ak)
		req.Header.Set("Authorization", "Bearer "+ak)
	case "yemapt_auth":
		req.Header.Set("Authorization", "Bearer "+lookupAuthParam(siteKey, params, "auth"))
	}
	return req, nil
}

func classifyNetError(err error) AuthDiagCode {
	var netErr net.Error
	if errors.As(err, &netErr) {
		return DiagNetworkError
	}
	return DiagNetworkError
}

func classifyAuthHTTPResponse(status int, body string, protocol string, endpoint string) (AuthDiagCode, string) {
	lower := strings.ToLower(body)
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		if strings.Contains(lower, "just a moment") || strings.Contains(lower, "cf-browser-verification") || strings.Contains(lower, "_cf_chl_opt") {
			return DiagSiteMaintenance, "站点触发 Cloudflare 防护质询，请稍后重试"
		}
		return DiagInvalidCredentials, fmt.Sprintf("认证凭据被站点拒绝（HTTP %d）", status)
	}
	if status >= 500 || status == http.StatusTooManyRequests {
		return DiagSiteMaintenance, fmt.Sprintf("站点临时维护或限流（HTTP %d）", status)
	}
	if status < 200 || status >= 300 {
		return DiagNetworkError, fmt.Sprintf("站点返回异常状态码（HTTP %d）", status)
	}

	// 解析常见 JSON/RSS 返回语义
	if strings.Contains(lower, "just a moment") || strings.Contains(lower, "cf-browser-verification") {
		return DiagSiteMaintenance, "站点触发 Cloudflare 防护质询，请稍后重试"
	}
	if strings.Contains(lower, "maintenance") || strings.Contains(lower, "系统维护") || strings.Contains(lower, "站点维护") {
		return DiagSiteMaintenance, "站点正在维护中"
	}
	if strings.Contains(lower, "invalid passkey") || strings.Contains(lower, "passkey 错误") ||
		strings.Contains(lower, "passkey无效") || strings.Contains(lower, "passkey 无效") ||
		strings.Contains(lower, "unauthorized") || strings.Contains(lower, "invalid token") ||
		strings.Contains(lower, "invalid api") || strings.Contains(lower, "密钥无效") {
		return DiagInvalidCredentials, "认证密钥或用户标识无效"
	}
	if strings.Contains(lower, "level") && (strings.Contains(lower, "not met") || strings.Contains(lower, "不足") || strings.Contains(lower, "未达到")) {
		return DiagRequirementNotMet, "账号未达到站点认证等级或分享率要求"
	}

	// 严格校验 NexusPHP Passkey RSS 端点响应：必须为合法 RSS/Atom XML，拒收登录页/错误页 HTML
	isPasskeyRSS := strings.Contains(strings.ToLower(endpoint), "torrentrss.php") ||
		protocol == "nexusphp_uid_passkey" ||
		protocol == "nexusphp_username_passkey" ||
		protocol == "nexusphp_id_passkey" ||
		protocol == "nexusphp_passkey_rss"
	if isPasskeyRSS {
		if strings.Contains(lower, "<rss") || strings.Contains(lower, "<feed") {
			return DiagOK, "站点 Passkey RSS 密钥核验通过"
		}
		if strings.Contains(lower, "<!doctype html") || strings.Contains(lower, "<html") ||
			strings.Contains(lower, "takelogin.php") || strings.Contains(lower, "login.php") ||
			strings.Contains(lower, "对不起") || strings.Contains(lower, "错误") || strings.TrimSpace(body) == "" {
			return DiagInvalidCredentials, "站点 Passkey 无效或未返回合法 RSS 内容"
		}
		return DiagInvalidCredentials, "站点未返回合法 RSS 校验响应"
	}

	if protocol == "sunny_apikey" {
		if authFailed, envErr := checkSunnyPTEnvelope([]byte(body)); envErr != nil {
			if authFailed {
				return DiagInvalidCredentials, envErr.Error()
			}
			if strings.Contains(envErr.Error(), "429") || strings.Contains(envErr.Error(), "500") || strings.Contains(envErr.Error(), "503") {
				return DiagSiteMaintenance, envErr.Error()
			}
			return DiagInvalidCredentials, envErr.Error()
		}
		var env struct {
			Data map[string]any `json:"data"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(body)), &env) != nil || len(env.Data) == 0 {
			return DiagInvalidCredentials, "站点认证接口未返回有效用户数据"
		}
		return DiagOK, "站点用户认证核验通过"
	}

	if strings.HasPrefix(strings.TrimSpace(body), "{") {
		var payload map[string]any
		if json.Unmarshal([]byte(body), &payload) == nil {
			if codeVal, exists := payload["code"]; exists {
				codeStr := fmt.Sprintf("%v", codeVal)
				if codeStr != "0" && codeStr != "200" && !strings.EqualFold(codeStr, "success") {
					if codeStr == "401" || codeStr == "403" || strings.HasPrefix(codeStr, "401") || strings.HasPrefix(codeStr, "403") {
						return DiagInvalidCredentials, "站点接口返回未授权"
					}
					if codeStr == "429" || strings.HasPrefix(codeStr, "429") || strings.HasPrefix(codeStr, "5") {
						return DiagSiteMaintenance, "站点接口暂时繁忙或维护"
					}
					return DiagRequirementNotMet, fmt.Sprintf("站点认证未通过（业务码 %s）", codeStr)
				}
			}
			if okVal, exists := payload["success"]; exists {
				if b, ok := okVal.(bool); ok && !b {
					return DiagInvalidCredentials, "站点接口返回认证失败"
				}
			}
		}
	}
	return DiagOK, "站点用户认证核验通过"
}

func lookupAuthParam(siteKey string, params map[string]string, key string) string {
	if v := strings.TrimSpace(params[key]); v != "" {
		return v
	}
	upperSite := strings.ToUpper(strings.TrimSpace(siteKey))
	upperKey := strings.ToUpper(strings.TrimSpace(key))
	for k, v := range params {
		val := strings.TrimSpace(v)
		if val == "" {
			continue
		}
		uk := strings.ToUpper(strings.TrimSpace(k))
		if uk == upperKey || (upperSite != "" && uk == upperSite+"_"+upperKey) || strings.HasSuffix(uk, "_"+upperKey) {
			return val
		}
	}
	return ""
}

func normalizeAuthParamsForSite(siteKey string, spec AuthSiteSpec, params map[string]string) map[string]string {
	out := make(map[string]string, len(params))
	for k, v := range params {
		out[k] = v
	}
	for k := range spec.Params {
		if strings.TrimSpace(out[k]) == "" {
			if resolved := lookupAuthParam(siteKey, params, k); resolved != "" {
				out[k] = resolved
			}
		}
	}
	return out
}

func validateRequiredParams(siteKey string, spec AuthSiteSpec, params map[string]string) error {
	for k, pSpec := range spec.Params {
		if lookupAuthParam(siteKey, params, k) == "" {
			return fmt.Errorf("缺少必填认证参数：%s", firstNonEmpty(pSpec.Name, k))
		}
	}
	return nil
}

func hashAuthParams(site string, params map[string]string) string {
	raw, _ := json.Marshal(struct {
		Site   string            `json:"s"`
		Params map[string]string `json:"p"`
	}{Site: site, Params: params})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (m *SiteAuthManager) signReceipt(rec SiteAuthReceipt) SiteAuthReceipt {
	rec.Signature = m.computeReceiptMAC(rec)
	return rec
}

func (m *SiteAuthManager) computeReceiptMAC(rec SiteAuthReceipt) string {
	mac := hmac.New(sha256.New, m.secretKey)
	msg := fmt.Sprintf("v%d|%s|%d|%s|%d|%d|%t",
		rec.Version,
		rec.Site,
		rec.AuthLevel,
		rec.ParamsHash,
		rec.IssuedAt.UTC().Unix(),
		rec.ExpiresAt.UTC().Unix(),
		rec.UsedBackup,
	)
	mac.Write([]byte(msg))
	return hex.EncodeToString(mac.Sum(nil))
}

func (m *SiteAuthManager) verifyReceiptSignature(rec SiteAuthReceipt) bool {
	if rec.Signature == "" || rec.AuthLevel < 2 {
		return false
	}
	expected := m.computeReceiptMAC(rec)
	return hmac.Equal([]byte(expected), []byte(rec.Signature))
}

// EncryptParamValue 使用本机 SECRET_KEY 派生的 AES-256-GCM 加密认证敏感参数。
// 若入参已带 enc:v1: 前缀，强制校验其可被当前实例密钥解密，拒绝异机或损坏密文盲目落库。
func (m *SiteAuthManager) EncryptParamValue(plaintext string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	if strings.HasPrefix(plaintext, encParamPrefix) {
		if _, err := m.DecryptParamValue(plaintext); err != nil {
			return "", errors.New(errUndecryptableCipherParamMsg)
		}
		return plaintext, nil
	}
	key := sha256.Sum256(append([]byte("mp-siteauth-aes:"), m.secretKey...))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	ciphertext := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return encParamPrefix + base64.StdEncoding.EncodeToString(ciphertext), nil
}

// DecryptParamValue 解密 AES-256-GCM 封装的认证参数，同时向后兼容读取存量明文。
func (m *SiteAuthManager) DecryptParamValue(stored string) (string, error) {
	if !strings.HasPrefix(stored, encParamPrefix) {
		return stored, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, encParamPrefix))
	if err != nil {
		return "", errors.New("认证参数密文编码无效")
	}
	key := sha256.Sum256(append([]byte("mp-siteauth-aes:"), m.secretKey...))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize() {
		return "", errors.New("认证参数密文长度不足")
	}
	nonce, ct := raw[:gcm.NonceSize()], raw[gcm.NonceSize():]
	pt, err := gcm.Open(nil, nonce, ct, nil)
	if err != nil {
		return "", errors.New("认证参数解密失败（SECRET_KEY 不匹配或数据损坏）")
	}
	return string(pt), nil
}

func (m *SiteAuthManager) decryptAndValidateParamMap(in FlexStringMap) (FlexStringMap, error) {
	if len(in) == 0 {
		return nil, nil
	}
	out := make(FlexStringMap, len(in))
	for k, v := range in {
		if strings.HasPrefix(v, encParamPrefix) {
			pt, err := m.DecryptParamValue(v)
			if err != nil {
				return nil, errors.New(errUndecryptableCipherParamMsg)
			}
			out[k] = pt
		} else {
			out[k] = v
		}
	}
	return out, nil
}

func (m *SiteAuthManager) saveStoredParams(ctx context.Context, req UserSiteAuthParams) error {
	if m.store == nil {
		return nil
	}
	enc := UserSiteAuthParams{
		Site:       strings.ToLower(strings.TrimSpace(req.Site)),
		BackupSite: strings.ToLower(strings.TrimSpace(req.BackupSite)),
		Params:     make(map[string]string, len(req.Params)),
	}
	for k, v := range req.Params {
		ev, err := m.EncryptParamValue(v)
		if err != nil {
			return err
		}
		enc.Params[k] = ev
	}
	if len(req.BackupParams) > 0 {
		enc.BackupParams = make(map[string]string, len(req.BackupParams))
		for k, v := range req.BackupParams {
			ev, err := m.EncryptParamValue(v)
			if err != nil {
				return err
			}
			enc.BackupParams[k] = ev
		}
	}
	return m.store.SetConfig(ctx, SystemConfigKeyUserSiteAuthParams, enc)
}

func (m *SiteAuthManager) loadStoredParams(ctx context.Context) (*UserSiteAuthParams, error) {
	parsed, _, err := m.loadStoredParamsWithMeta(ctx)
	return parsed, err
}

func (m *SiteAuthManager) loadStoredParamsWithMeta(ctx context.Context) (*UserSiteAuthParams, bool, error) {
	if m.store == nil {
		return nil, false, nil
	}
	rawVal, ok, err := m.store.GetConfig(ctx, SystemConfigKeyUserSiteAuthParams)
	if err != nil || !ok || rawVal == nil {
		return nil, false, err
	}
	rawBytes, err := json.Marshal(rawVal)
	if err != nil {
		return nil, false, err
	}
	var parsed UserSiteAuthParams
	if err := json.Unmarshal(rawBytes, &parsed); err != nil {
		return nil, false, err
	}
	needsEncrypt := false
	for k, v := range parsed.Params {
		if v != "" && !strings.HasPrefix(v, encParamPrefix) {
			needsEncrypt = true
		}
		dv, derr := m.DecryptParamValue(v)
		if derr != nil {
			return nil, false, derr
		}
		parsed.Params[k] = dv
	}
	for k, v := range parsed.BackupParams {
		if v != "" && !strings.HasPrefix(v, encParamPrefix) {
			needsEncrypt = true
		}
		dv, derr := m.DecryptParamValue(v)
		if derr != nil {
			return nil, false, derr
		}
		parsed.BackupParams[k] = dv
	}
	return &parsed, needsEncrypt, nil
}

func (m *SiteAuthManager) saveReceipt(ctx context.Context, rec SiteAuthReceipt) error {
	if m.store == nil {
		return nil
	}
	return m.store.SetConfig(ctx, SystemConfigKeySiteAuthReceipt, rec)
}

func (m *SiteAuthManager) loadValidReceipt(ctx context.Context) (*SiteAuthReceipt, bool) {
	if m.store == nil {
		return nil, false
	}
	rawVal, ok, err := m.store.GetConfig(ctx, SystemConfigKeySiteAuthReceipt)
	if err != nil || !ok || rawVal == nil {
		return nil, false
	}
	rawBytes, err := json.Marshal(rawVal)
	if err != nil {
		return nil, false
	}
	var rec SiteAuthReceipt
	if err := json.Unmarshal(rawBytes, &rec); err != nil {
		return nil, false
	}
	if !m.verifyReceiptSignature(rec) {
		return nil, false
	}
	if !m.nowFunc().UTC().Before(rec.ExpiresAt) {
		return nil, false
	}
	return &rec, true
}
