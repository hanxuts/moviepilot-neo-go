package api

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func (s *Server) registerAuthRoutes() {
	s.mux.HandleFunc("POST /api/v1/login/access-token", s.handleLoginAccessToken)
	s.mux.HandleFunc("POST /api/v1/login/logout", s.handleLogout)
	s.mux.HandleFunc("POST /api/v1/auth/logout", s.handleLogout)
	s.mux.HandleFunc("GET /api/v1/login/wallpaper", s.handleLoginWallpaper)
	s.mux.HandleFunc("GET /api/v1/login/wallpapers", s.handleLoginWallpapers)
	s.mux.HandleFunc("GET /api/v1/auth/providers", s.handleAuthProviders)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	revokedCount := 0
	var revokeErr error
	if s.deps.Auth != nil {
		ctx := r.Context()
		revokeEither := func(token, firstPurpose, secondPurpose string) (bool, error) {
			revoked, err := s.deps.Auth.RevokeToken(ctx, token, firstPurpose)
			if err != nil || revoked {
				return revoked, err
			}
			return s.deps.Auth.RevokeToken(ctx, token, secondPurpose)
		}
		if bearer := extractBearerToken(r); bearer != "" {
			revoked, err := revokeEither(bearer, auth.PurposeAuthentication, auth.PurposeResource)
			if err != nil {
				revokeErr = err
			} else if revoked {
				revokedCount++
			}
		}
		if revokeErr == nil {
			cookieName := "MoviePilot"
			if s.deps.Config != nil && s.deps.Config.Bootstrap != nil && s.deps.Config.Bootstrap.ProjectName != "" {
				cookieName = s.deps.Config.Bootstrap.ProjectName
			}
			if c, err := r.Cookie(cookieName); err == nil && strings.TrimSpace(c.Value) != "" {
				revoked, err := revokeEither(c.Value, auth.PurposeResource, auth.PurposeAuthentication)
				if err != nil {
					revokeErr = err
				} else if revoked {
					revokedCount++
				}
			}
		}
		s.deps.Auth.ClearResourceCookie(r, w)
	}
	if revokeErr != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).ErrorContext(r.Context(), "退出登录时持久化令牌吊销状态失败",
				"error", revokeErr.Error(),
				"client_ip", clientIPFromRequest(r),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "退出登录失败")
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(r.Context(), "用户已退出登录并清除会话 Cookie",
			"client_ip", clientIPFromRequest(r),
			"revoked_tokens", revokedCount,
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "已退出登录",
	})
}

type loginAccessTokenRequest struct {
	Username    string `json:"username"`
	Password    string `json:"password"`
	OTPPassword string `json:"otp_password,omitempty"`
}

func (s *Server) handleLoginAccessToken(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var username, password, otpPassword string

	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		var body loginAccessTokenRequest
		if err := decodeJSONBody(r, &body); err != nil {
			writeDetailError(w, http.StatusBadRequest, "无效的登录请求体")
			return
		}
		username = body.Username
		password = body.Password
		otpPassword = body.OTPPassword
	} else {
		_ = r.ParseMultipartForm(1 << 20)
		_ = r.ParseForm()
		username = r.FormValue("username")
		password = r.FormValue("password")
		otpPassword = r.FormValue("otp_password")
	}

	clientIP := clientIPFromRequest(r)
	if allowed, retryAfter := s.deps.Auth.RateLimiter.Check("login", clientIP, username); !allowed {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "用户登录被防爆破限流拦截",
				"username", username,
				"client_ip", clientIP,
				"reason", "rate_limited",
				"retry_after", retryAfter,
			)
		}
		w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		writeDetailError(w, http.StatusTooManyRequests, "尝试过于频繁，请稍后再试")
		return
	}

	user, err := s.deps.Auth.Authenticate(ctx, username, password, otpPassword, clientIP)
	if err != nil {
		var mfaErr *auth.MFARequiredError
		if errors.As(err, &mfaErr) {
			if strings.TrimSpace(otpPassword) != "" {
				s.deps.Auth.RateLimiter.RecordFailure("login", clientIP, username)
				if s.deps.Logs != nil {
					s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "用户登录二次验证失败",
						"username", username,
						"client_ip", clientIP,
						"method", "mfa",
						"reason", "invalid_otp",
					)
				}
			}
			w.Header().Set("X-MFA-Required", "true")
			writeJSON(w, http.StatusUnauthorized, map[string]any{
				"success":     false,
				"detail":      "需要二次验证",
				"mfa_methods": mfaErr.Methods,
				"data":        map[string]any{"mfa_methods": mfaErr.Methods},
			})
			return
		}
		var deniedErr *auth.AccessDeniedError
		if errors.As(err, &deniedErr) {
			s.deps.Auth.RateLimiter.RecordFailure("login", clientIP, username)
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "用户登录被准入策略拒绝",
					"username", username,
					"client_ip", clientIP,
					"reason", deniedErr.Error(),
				)
			}
			writeDetailError(w, http.StatusForbidden, deniedErr.Error())
			return
		}
		s.deps.Auth.RateLimiter.RecordFailure("login", clientIP, username)
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "用户登录认证失败",
				"username", username,
				"client_ip", clientIP,
				"method", "password",
				"reason", err.Error(),
			)
		}
		writeDetailError(w, http.StatusUnauthorized, "用户名或密码错误")
		return
	}

	s.deps.Auth.RateLimiter.RecordSuccess("login", username)
	level := s.deps.Auth.CurrentAuthLevel(ctx)

	showWizard := false
	if s.deps.DB != nil || s.deps.Config != nil {
		completed, _ := s.isSetupWizardCompleted(ctx)
		showWizard = !completed
	}

	isAdmin := s.deps.Auth.IsCanonicalAdmin(user)
	pwdVer := auth.ComputePasswordFingerprint(s.deps.Config.Bootstrap.SecretKey, user.HashedPassword)
	ttl := time.Duration(s.deps.Config.Bootstrap.AccessTokenExpireMinutes) * time.Minute
	accessToken, err := s.deps.Auth.CreateToken(
		user.ID,
		user.Name,
		isAdmin,
		level,
		auth.PurposeAuthentication,
		pwdVer,
		ttl,
	)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "签发令牌失败")
		return
	}

	s.deps.Auth.SetOrRefreshResourceCookie(r, w, &auth.TokenPayload{
		Sub:       user.ID,
		Username:  user.Name,
		SuperUser: isAdmin,
		Level:     level,
		Purpose:   auth.PurposeAuthentication,
		PwdVer:    pwdVer,
	}, pwdVer)

	if s.deps.Logs != nil {
		loginMethod := "password"
		if user.IsOTP {
			loginMethod = "mfa"
		}
		s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "用户登录成功",
			"username", user.Name,
			"client_ip", clientIP,
			"method", loginMethod,
		)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": accessToken,
		"token_type":   "bearer",
		"user_id":      user.ID,
		"user_name":    user.Name,
		"super_user":   isAdmin,
		"avatar":       user.Avatar,
		"level":        level,
		"wizard":       showWizard,
	})
}

func (s *Server) handleLoginWallpaper(w http.ResponseWriter, r *http.Request) {
	urlStr := ""
	if s.deps.Config != nil {
		urlStr = sanitizePublicURL(s.deps.Config.GetString(r.Context(), "CUSTOMIZE_WALLPAPER_API_URL", ""))
	}
	if urlStr != "" {
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: urlStr})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: false})
}

func (s *Server) handleLoginWallpapers(w http.ResponseWriter, r *http.Request) {
	list := []string{}
	if s.deps.Config != nil {
		if u := sanitizePublicURL(s.deps.Config.GetString(r.Context(), "CUSTOMIZE_WALLPAPER_API_URL", "")); u != "" {
			list = append(list, u)
		}
	}
	writeJSON(w, http.StatusOK, list)
}

func sanitizePublicURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if (scheme != "http" && scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return ""
	}
	// 严禁在匿名接口回显包含 userinfo（用户名/密码）的 URL
	if u.User != nil {
		return ""
	}
	if u.RawQuery != "" {
		if hasSensitivePublicQuery(u.RawQuery) {
			return ""
		}
	}
	if strings.Contains(u.Fragment, "=") && hasSensitivePublicQuery(u.Fragment) {
		return ""
	}
	return trimmed
}

func hasSensitivePublicQuery(rawQuery string) bool {
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		// 畸形 query 参数一律 fail-closed 拒绝回显，防止编码绕过
		return true
	}
	for k := range values {
		if isSensitivePublicQueryKey(k) {
			return true
		}
	}
	// 额外扫描原始分段（兼容非标准分隔符 ';' 或双重编码）
	for _, seg := range strings.FieldsFunc(rawQuery, func(r rune) bool { return r == '&' || r == ';' }) {
		if seg == "" {
			continue
		}
		rawKey := seg
		if eq := strings.IndexByte(seg, '='); eq >= 0 {
			rawKey = seg[:eq]
		}
		if isSensitivePublicQueryKey(rawKey) {
			return true
		}
	}
	return false
}

func isSensitivePublicQueryKey(rawKey string) bool {
	cur := strings.TrimSpace(rawKey)
	for i := 0; i < 3; i++ {
		if unesc, err := url.QueryUnescape(cur); err == nil && unesc != cur {
			cur = unesc
		} else {
			break
		}
	}
	var b strings.Builder
	b.Grow(len(cur))
	for _, r := range strings.ToLower(cur) {
		switch r {
		case '-', '_', '.', ' ', '\t':
			continue
		default:
			b.WriteRune(r)
		}
	}
	norm := b.String()
	if norm == "" {
		return false
	}
	switch norm {
	case "key", "auth", "sig", "pwd", "pass", "secret", "token", "apikey",
		"password", "passwd", "credential", "authorization", "accesskey",
		"session", "cookie", "xembytoken", "xplextoken":
		return true
	}
	for _, kw := range []string{
		"apikey", "token", "secret", "password", "passwd",
		"credential", "authorization", "authkey", "accesskey",
		"privatekey", "sessionid", "xembytoken", "xplextoken",
	} {
		if strings.Contains(norm, kw) {
			return true
		}
	}
	return false
}

func (s *Server) handleAuthProviders(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	hasPasskey := false
	if s.deps.DB != nil && s.deps.Config != nil && s.deps.Config.Bootstrap != nil {
		if admin, err := s.deps.DB.GetUserByName(ctx, s.deps.Config.Bootstrap.Superuser); err == nil && admin != nil {
			if list, err := s.deps.DB.ListPassKeysByUserID(ctx, admin.ID); err == nil && len(list) > 0 {
				hasPasskey = true
			}
		}
	}
	providers := make([]map[string]any, 0, 1)
	if hasPasskey {
		providers = append(providers, map[string]any{
			"id":      "system:passkey",
			"type":    "system",
			"method":  "passkey",
			"name":    "通行密钥",
			"icon":    "material-symbols:passkey",
			"enabled": true,
		})
	}
	writeJSON(w, http.StatusOK, providers)
}
