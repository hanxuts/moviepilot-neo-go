package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

const (
	passwordUpdatedAtConfigKey = "__password_updated_at__"
	// LastTOTPCounterConfigKey 持久化记录用户最近一次成功消费的 TOTP 时间步 counter（禁止外部接口覆写）。
	LastTOTPCounterConfigKey = "__last_totp_counter__"
)

// MFARequiredError 表示密码验证已通过，但账号开启了二次验证需补充 OTP 或 Passkey。
type MFARequiredError struct {
	Methods []string
}

func (e *MFARequiredError) Error() string { return "需要二次验证" }

// AccessDeniedError 表示账号密码认证已通过，但被插件准入规则（如 auth.intercept 黑白名单）明确拒绝。
type AccessDeniedError struct {
	Reason string
}

func (e *AccessDeniedError) Error() string {
	if strings.TrimSpace(e.Reason) != "" {
		return strings.TrimSpace(e.Reason)
	}
	return "登录被准入策略拒绝"
}

// Service 编排认证、会话校验、密码吊销、MFA、防爆破与超管免锁死保护。
type Service struct {
	cfg      *config.BootstrapConfig
	db       *db.DB
	logMgr   *logging.Manager
	hooks    domain.PluginHookInvoker
	siteAuth domain.SiteAuthProvider
	msAuth   domain.MediaServerAuthenticator

	RateLimiter       *RateLimiter
	OTPChallenges     *OTPChallengeStore
	PasskeyChallenges *PasskeyChallengeStore

	revokedMu sync.RWMutex
	revokedAt map[int64]float64

	tokenRevokeMu        sync.RWMutex
	tokenRevokePersistMu sync.Mutex
	revokedTokens        map[string]int64
	revokedTokensLoaded  bool
	revokedTokensPruned  int64
	nowFn                func() time.Time

	totpMu          sync.Mutex
	lastTOTPCounter map[int64]int64

	// provisionMu 串行化外部辅助认证首次自动落库建号，避免并发首次登录插入重复同名用户。
	provisionMu sync.Mutex
}

// NewService 创建认证服务（hooks 与 siteAuth 允许为 nil，按需装配）。
func NewService(
	cfg *config.BootstrapConfig,
	database *db.DB,
	logMgr *logging.Manager,
	hooks domain.PluginHookInvoker,
	siteAuth domain.SiteAuthProvider,
) *Service {
	return &Service{
		cfg:               cfg,
		db:                database,
		logMgr:            logMgr,
		hooks:             hooks,
		siteAuth:          siteAuth,
		RateLimiter:       NewRateLimiter(5*time.Minute, 8, 25),
		OTPChallenges:     NewOTPChallengeStore(5 * time.Minute),
		PasskeyChallenges: NewPasskeyChallengeStore(5 * time.Minute),
		revokedAt:         make(map[int64]float64),
		revokedTokens:     make(map[string]int64),
		lastTOTPCounter:   make(map[int64]int64),
	}
}

// SetPluginHooks 允许主入口在插件宿主就绪后注入 auth.intercept 钩子。
func (s *Service) SetPluginHooks(hooks domain.PluginHookInvoker) {
	s.hooks = hooks
}

// SetSiteAuthProvider 允许主入口在索引器就绪后注入站点认证等级提供方。
func (s *Service) SetSiteAuthProvider(p domain.SiteAuthProvider) {
	s.siteAuth = p
}

// SetMediaServerAuth 允许主入口在媒体服务器管理器就绪后注入 Emby/Jellyfin 辅助认证提供方。
func (s *Service) SetMediaServerAuth(a domain.MediaServerAuthenticator) {
	s.msAuth = a
}

// HasMediaServerAuth 返回是否已装配媒体服务器辅助认证。
func (s *Service) HasMediaServerAuth() bool {
	return s.msAuth != nil
}

// CurrentAuthLevel 返回当前站点认证等级（未挂载站点提供方时默认返回 1）。
func (s *Service) CurrentAuthLevel(ctx context.Context) int {
	if s.siteAuth != nil {
		return s.siteAuth.AuthLevel(ctx)
	}
	return 1
}

// EnsureDefaultAdmin 当数据库尚无任何用户时，初始化默认超级管理员账号。
// 严禁在日志中打印明文密码：若未显式设置 SUPERUSER_PASSWORD，生成的随机初始密码仅写入 0600 本地引导提示文件。
func (s *Service) EnsureDefaultAdmin(ctx context.Context) error {
	count, err := s.db.CountUsers(ctx)
	if err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	username := strings.TrimSpace(s.cfg.Superuser)
	if username == "" {
		username = "admin"
	}
	plain := strings.TrimSpace(s.cfg.SuperuserPassword)
	generated := false
	if plain == "" {
		buf := make([]byte, 12)
		_, _ = rand.Read(buf)
		plain = "Mp1!" + base64.RawURLEncoding.EncodeToString(buf)
		generated = true
	}
	hashed, err := HashPassword(plain)
	if err != nil {
		return err
	}
	_, err = s.db.CreateUser(ctx, &db.User{
		Name:           username,
		HashedPassword: hashed,
		IsActive:       true,
		IsSuperuser:    true,
		Settings:       map[string]any{},
	})
	if err != nil {
		return err
	}
	if generated && s.cfg.ConfigDir != "" {
		hintFile := filepath.Join(s.cfg.ConfigDir, ".initial_admin_password")
		_ = os.WriteFile(hintFile, []byte(plain+"\n"), 0o600)
		if s.logMgr != nil {
			s.logMgr.Logger(domain.ScopeSystem).InfoContext(ctx, "首次初始化默认超管账号完成，初始随机密码已写入 0600 本地引导文件（请登录后立即修改密码并删除该文件）",
				"superuser", username,
				"hint_file", hintFile,
			)
		}
	}
	return nil
}

// Authenticate 执行用户名/密码/MFA 全流程认证：
// 1. 优先校验本地数据库用户；若本地已禁用，直接拒绝（不允许辅助认证绕过禁用态）；
// 2. 规范超管严禁回退媒体服务器辅助认证（防止同名普通外部账号接管超管）；
// 3. 本地无该用户或本地非超管活跃用户密码未命中时，自动尝试已启用的 Emby/Jellyfin 辅助认证，
//    认证通过后携带 channel/service 触发 auth.intercept Hook，放行后复用或自动创建本地普通用户；
// 4. 架构铁律第 10 条：is_superuser == true 的规范本地超管自动绕过 auth.intercept，防止超管被插件锁死。
func (s *Service) Authenticate(ctx context.Context, username, password, mfaCode, clientIP string) (*db.User, error) {
	uname := strings.TrimSpace(username)
	if uname == "" {
		VerifyDummyPassword(password)
		return nil, errors.New("用户名或密码错误")
	}

	user, err := s.db.GetUserByNameFold(ctx, uname)
	if err != nil {
		return nil, err
	}

	// 本地已明确禁用的账号一律直接拒绝，防止外部媒体服务器绕过本地封禁态
	if user != nil && !user.IsActive {
		VerifyDummyPassword(password)
		return nil, errors.New("用户名或密码错误")
	}

	var hookExtra map[string]any
	localVerified := user != nil && VerifyPassword(password, user.HashedPassword)
	if localVerified {
		hookExtra = map[string]any{"channel": "local"}
	} else {
		// 规范超管或任何本地超级管理员账号严禁通过外部媒体服务器辅助认证回退登录
		canonicalSuper := strings.TrimSpace(s.cfg.Superuser)
		isSuperCandidate := (user != nil && (user.IsSuperuser || s.IsCanonicalAdmin(user))) ||
			(canonicalSuper != "" && strings.EqualFold(uname, canonicalSuper))
		if isSuperCandidate || s.msAuth == nil || password == "" {
			if user == nil {
				VerifyDummyPassword(password)
			}
			return nil, errors.New("用户名或密码错误")
		}

		msRes, msErr := s.msAuth.AuthenticateUser(ctx, uname, password)
		if msErr != nil || msRes == nil {
			if user == nil {
				VerifyDummyPassword(password)
			}
			return nil, errors.New("用户名或密码错误")
		}

		canonicalName := strings.TrimSpace(msRes.CanonicalName)
		if canonicalName == "" {
			canonicalName = uname
		}
		// 二次防提权校验：媒体服返回的规范用户名同样严禁命中本地超管
		if canonicalSuper != "" && strings.EqualFold(canonicalName, canonicalSuper) {
			return nil, errors.New("用户名或密码错误")
		}

		// 若输入与媒体服规范名存在大小写差异，以规范名按大小写不敏感重查本地记录避免绕过封禁或重复建号
		if user == nil || !strings.EqualFold(user.Name, canonicalName) {
			found, lookupErr := s.db.GetUserByNameFold(ctx, canonicalName)
			if lookupErr != nil {
				return nil, lookupErr
			}
			if found != nil {
				user = found
			}
		}
		if user != nil {
			if user.IsSuperuser || s.IsCanonicalAdmin(user) || !user.IsActive {
				return nil, errors.New("用户名或密码错误")
			}
		}

		hookExtra = map[string]any{
			"channel":              msRes.Channel,
			"service":              msRes.ServerName,
			"media_server_type":    msRes.ServerType,
			"media_server_user_id": msRes.UserID,
		}

		// 先执行插件 auth.intercept（如 EmbyUserManager 黑白名单 / 服务器准入 / Emby 管理员限制），
		// 被拒时直接返回明确原因且绝不自动落库建号。
		if s.hooks != nil {
			dec := s.hooks.InvokeAuthIntercept(ctx, canonicalName, false, clientIP, hookExtra)
			if !dec.Allow && !dec.TimedOut {
				reason := strings.TrimSpace(dec.Reason)
				if reason == "" {
					reason = "登录被插件拦截"
				}
				return nil, &AccessDeniedError{Reason: reason}
			}
		}

		// 本地尚无记录时自动同步创建一个活跃普通用户（随机高强度占位哈希，不持久化外部明文密码）。
		// 锁外计算占位哈希后在 provisionMu 内做双重大小写查重并建号，防止并发首次登录写入重复同名记录。
		if user == nil {
			buf := make([]byte, 24)
			_, _ = rand.Read(buf)
			placeholderHash, hashErr := HashPassword(base64.RawURLEncoding.EncodeToString(buf))
			if hashErr != nil {
				return nil, hashErr
			}
			s.provisionMu.Lock()
			existing, checkErr := s.db.GetUserByNameFold(ctx, canonicalName)
			if checkErr != nil {
				s.provisionMu.Unlock()
				return nil, checkErr
			}
			if existing != nil {
				s.provisionMu.Unlock()
				if existing.IsSuperuser || s.IsCanonicalAdmin(existing) || !existing.IsActive {
					return nil, errors.New("用户名或密码错误")
				}
				user = existing
			} else {
				created, createErr := s.db.CreateUser(ctx, &db.User{
					Name:           canonicalName,
					HashedPassword: placeholderHash,
					IsActive:       true,
					IsSuperuser:    false,
					Settings: map[string]any{
						"auth_source":          strings.ToLower(msRes.Channel),
						"media_server":         msRes.ServerName,
						"media_server_user_id": msRes.UserID,
					},
				})
				s.provisionMu.Unlock()
				if createErr != nil {
					// 兜底重查：若仍被外部写入则再次核验非超管且活跃
					reloaded, reloadErr := s.db.GetUserByNameFold(ctx, canonicalName)
					if reloadErr != nil || reloaded == nil || reloaded.IsSuperuser || s.IsCanonicalAdmin(reloaded) || !reloaded.IsActive {
						return nil, errors.New("同步创建本地用户失败")
					}
					user = reloaded
				} else {
					user = created
				}
			}
		} else {
			// 存量普通用户首次通过 Emby/Jellyfin 登录时补写 auth_source 元信息，供通知卡片标注用户来源
			wantSrc := strings.ToLower(strings.TrimSpace(msRes.Channel))
			curSrc, _ := user.Settings["auth_source"].(string)
			curSrv, _ := user.Settings["media_server"].(string)
			if wantSrc != "" && (curSrc != wantSrc || (msRes.ServerName != "" && curSrv != msRes.ServerName)) {
				nextSettings := make(map[string]any, len(user.Settings)+3)
				for k, v := range user.Settings {
					nextSettings[k] = v
				}
				nextSettings["auth_source"] = wantSrc
				if msRes.ServerName != "" {
					nextSettings["media_server"] = msRes.ServerName
				}
				if msRes.UserID != "" {
					nextSettings["media_server_user_id"] = msRes.UserID
				}
				if err := s.db.UpdateUserProfile(ctx, user.ID, nil, nil, nil, nextSettings); err == nil {
					user.Settings = nextSettings
				}
			}
		}

		// 辅助认证路径已完成 auth.intercept，直接进入 MFA 校验
		return s.verifyMFAIfRequired(ctx, user, mfaCode)
	}

	// 本地密码认证路径：外挂插件 auth.intercept 拦截（仅规范本地超管免锁死豁免）
	if !s.IsCanonicalAdmin(user) && s.hooks != nil {
		dec := s.hooks.InvokeAuthIntercept(ctx, user.Name, false, clientIP, hookExtra)
		if !dec.Allow && !dec.TimedOut {
			reason := strings.TrimSpace(dec.Reason)
			if reason == "" {
				reason = "登录被插件拦截"
			}
			return nil, &AccessDeniedError{Reason: reason}
		}
	}

	return s.verifyMFAIfRequired(ctx, user, mfaCode)
}

func (s *Service) verifyMFAIfRequired(ctx context.Context, user *db.User, mfaCode string) (*db.User, error) {
	// 只有密码校验通过后才返回 MFA 需求，防止枚举账号安全配置
	if user.IsOTP {
		methods := []string{"otp"}
		if pks, err := s.db.ListPassKeysByUserID(ctx, user.ID); err == nil && len(pks) > 0 {
			methods = append(methods, "passkey")
		}
		if strings.TrimSpace(mfaCode) == "" {
			return nil, &MFARequiredError{Methods: methods}
		}
		if !s.VerifyAndConsumeTOTP(ctx, user.ID, user.Name, user.OTPSecret, mfaCode, time.Now().UTC()) {
			return nil, &MFARequiredError{Methods: methods}
		}
	}

	return user, nil
}

// VerifyAndConsumeTOTP 校验 TOTP 并按用户原子消费对应 time-step counter，严格拒绝同窗口及更旧 counter 重放。
func (s *Service) VerifyAndConsumeTOTP(ctx context.Context, userID int64, username, secret, code string, now time.Time) bool {
	counter, ok := VerifyTOTPWithCounter(secret, code, now)
	if !ok {
		return false
	}
	s.totpMu.Lock()
	defer s.totpMu.Unlock()

	if s.lastTOTPCounter == nil {
		s.lastTOTPCounter = make(map[int64]int64)
	}
	last, hasLast := s.lastTOTPCounter[userID]
	if !hasLast && s.db != nil && username != "" {
		if raw, found, err := s.db.GetUserConfig(ctx, username, LastTOTPCounterConfigKey); err == nil && found && raw != nil {
			if parsed, ok := toInt64(raw); ok && parsed >= 0 {
				last = parsed
				hasLast = true
				s.lastTOTPCounter[userID] = parsed
			}
		}
	}
	if hasLast && counter <= last {
		return false
	}
	s.lastTOTPCounter[userID] = counter
	if s.db != nil && username != "" {
		_ = s.db.SetUserConfig(ctx, username, LastTOTPCounterConfigKey, counter)
	}
	return true
}

// ResetUserTOTPCounter 清理用户已消费的 TOTP counter 记录（用于解绑或重置 OTP 时）。
func (s *Service) ResetUserTOTPCounter(ctx context.Context, userID int64, username string) {
	s.totpMu.Lock()
	delete(s.lastTOTPCounter, userID)
	s.totpMu.Unlock()
	if s.db != nil && username != "" {
		_ = s.db.SetUserConfig(ctx, username, LastTOTPCounterConfigKey, int64(-1))
	}
}

// ValidateToken 解码 JWT 并回查数据库验证吊销表、用户活跃态、改密指纹/时间戳吊销边界与 canonical admin 权限。
func (s *Service) ValidateToken(ctx context.Context, tokenStr string, purpose string, requireAdmin bool) (*TokenPayload, *db.User, error) {
	payload, err := s.DecodeToken(tokenStr, purpose)
	if err != nil {
		return nil, nil, err
	}
	revoked, err := s.IsTokenRevoked(ctx, tokenStr, payload)
	if err != nil {
		return nil, nil, err
	}
	if revoked {
		if s.logMgr != nil {
			s.logMgr.Logger(domain.ScopeSystem).WarnContext(ctx, "拒绝已登出吊销令牌访问",
				"username", payload.Username,
				"purpose", purpose,
				"reason", "logout_revoked",
			)
		}
		return nil, nil, ErrTokenRevoked
	}
	user, err := s.db.GetUserByID(ctx, payload.Sub)
	if err != nil {
		return nil, nil, ErrInvalidToken
	}
	if user == nil || !user.IsActive {
		return nil, nil, ErrUserInactive
	}
	if payload.Username != "" && user.Name != payload.Username {
		return nil, nil, ErrInvalidToken
	}

	// 密码版本指纹校验（兼容新令牌 pwd_ver 与旧令牌 __password_updated_at__ 吊销）
	if payload.PwdVer != "" {
		currentFP := ComputePasswordFingerprint(s.cfg.SecretKey, user.HashedPassword)
		if currentFP == "" || subtle.ConstantTimeCompare([]byte(payload.PwdVer), []byte(currentFP)) != 1 {
			if s.logMgr != nil {
				s.logMgr.Logger(domain.ScopeSystem).WarnContext(ctx, "拒绝已吊销会话令牌访问",
					"username", user.Name,
					"purpose", purpose,
					"reason", "password_changed",
				)
			}
			return nil, nil, ErrTokenRevoked
		}
	} else {
		if revokedBefore, ok := s.getUserRevokedBefore(ctx, user.ID, user.Name); ok {
			if float64(payload.IssuedAt) < revokedBefore {
				if s.logMgr != nil {
					s.logMgr.Logger(domain.ScopeSystem).WarnContext(ctx, "拒绝已吊销会话令牌访问",
						"username", user.Name,
						"purpose", purpose,
						"reason", "token_revoked",
					)
				}
				return nil, nil, ErrTokenRevoked
			}
		}
	}

	isCanonicalAdmin := s.IsCanonicalAdmin(user)
	if requireAdmin && !isCanonicalAdmin {
		if s.logMgr != nil {
			s.logMgr.Logger(domain.ScopeSystem).WarnContext(ctx, "拒绝非管理员访问管理员接口",
				"username", user.Name,
				"purpose", purpose,
				"reason", "forbidden_admin",
			)
		}
		return nil, nil, ErrForbiddenAdmin
	}

	payload.Username = user.Name
	payload.SuperUser = isCanonicalAdmin
	return payload, user, nil
}

// RevokeUserTokens 记录用户改密吊销时间戳（内存缓存 + userconfig.__password_updated_at__ 持久化）。
func (s *Service) RevokeUserTokens(ctx context.Context, userID int64, username string) float64 {
	ts := float64(time.Now().UTC().UnixNano()) / 1e9
	s.revokedMu.Lock()
	s.revokedAt[userID] = ts
	s.revokedMu.Unlock()
	if username != "" {
		_ = s.db.SetUserConfig(ctx, username, passwordUpdatedAtConfigKey, ts)
	}
	return ts
}

func (s *Service) getUserRevokedBefore(ctx context.Context, userID int64, username string) (float64, bool) {
	s.revokedMu.RLock()
	ts, ok := s.revokedAt[userID]
	s.revokedMu.RUnlock()
	if ok {
		return ts, true
	}
	if username != "" {
		if raw, found, err := s.db.GetUserConfig(ctx, username, passwordUpdatedAtConfigKey); err == nil && found && raw != nil {
			if parsed, ok := toFloat64(raw); ok {
				s.revokedMu.Lock()
				s.revokedAt[userID] = parsed
				s.revokedMu.Unlock()
				return parsed, true
			}
		}
	}
	return 0, false
}

func toFloat64(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func toInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case int:
		return int64(x), true
	case float64:
		return int64(x), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

// IsCanonicalAdmin 判断用户是否为当前配置认可的唯一规范超级管理员（BUG-215 单一权威判定）。
func (s *Service) IsCanonicalAdmin(user *db.User) bool {
	if s == nil || s.cfg == nil || user == nil {
		return false
	}
	return user.IsSuperuser && user.Name == s.cfg.Superuser
}

// VerifyAPIToken 常时间比对系统全局 API_TOKEN（严格拒绝 mpm_ 个人 MCP 令牌）。
func (s *Service) VerifyAPIToken(raw string) bool {
	tok := strings.TrimSpace(raw)
	expected := strings.TrimSpace(s.cfg.GetAPIToken())
	if tok == "" || strings.HasPrefix(tok, "mpm_") || expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(tok), []byte(expected)) == 1
}

// SuperuserPayload 构建供受信全局 API_TOKEN 使用的管理员载荷。
func (s *Service) SuperuserPayload(ctx context.Context) (*TokenPayload, *db.User, error) {
	user, err := s.db.GetUserByName(ctx, s.cfg.Superuser)
	if err != nil || user == nil || !user.IsSuperuser {
		return nil, nil, fmt.Errorf("%w: 未找到超级管理员", ErrForbiddenAdmin)
	}
	return &TokenPayload{
		Sub:       user.ID,
		Username:  user.Name,
		SuperUser: true,
		Level:     s.CurrentAuthLevel(ctx),
		Purpose:   PurposeAuthentication,
	}, user, nil
}

// IsPersonalMCPToken 判断令牌是否为个人 MCP 令牌（mpm_ 前缀，严禁用于普通 REST 接口）。
func IsPersonalMCPToken(raw string) bool {
	return strings.HasPrefix(strings.TrimSpace(raw), "mpm_")
}
