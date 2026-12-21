package api

import (
	"crypto/subtle"
	"encoding/base64"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func (s *Server) registerMFARoutes() {
	s.mux.HandleFunc("GET /api/v1/mfa/status/{username}", s.RequireUser(s.handleMFAStatus))
	s.mux.HandleFunc("POST /api/v1/mfa/otp/generate", s.RequireInteractiveUser(s.handleOTPGenerate))
	s.mux.HandleFunc("POST /api/v1/mfa/otp/verify", s.RequireInteractiveUser(s.handleOTPVerify))
	s.mux.HandleFunc("POST /api/v1/mfa/otp/disable", s.RequireInteractiveUser(s.handleOTPDisable))

	// PassKey 管理与认证端点
	s.mux.HandleFunc("GET /api/v1/mfa/passkey/list", s.RequireInteractiveUser(s.handlePasskeyList))
	s.mux.HandleFunc("POST /api/v1/mfa/passkey/register/start", s.RequireInteractiveUser(s.handlePasskeyRegisterStart))
	s.mux.HandleFunc("POST /api/v1/mfa/passkey/register/finish", s.RequireInteractiveUser(s.handlePasskeyRegisterFinish))
	s.mux.HandleFunc("POST /api/v1/mfa/passkey/authenticate/start", s.handlePasskeyAuthStart)
	s.mux.HandleFunc("POST /api/v1/mfa/passkey/authenticate/finish", s.handlePasskeyAuthFinish)
	s.mux.HandleFunc("POST /api/v1/mfa/passkey/delete", s.RequireInteractiveUser(s.handlePasskeyDelete))
}

func (s *Server) handleMFAStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)
	username := r.PathValue("username")
	if username != p.User.Name {
		writeDetailError(w, http.StatusForbidden, "无权查询其他用户的二次验证状态")
		return
	}
	u, err := s.deps.DB.GetUserByName(ctx, p.User.Name)
	if err != nil || u == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: u.IsOTP})
}

func (s *Server) handleOTPGenerate(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	if p.User.IsOTP {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "已开启二次验证，请先关闭后再重新绑定"})
		return
	}
	issuer := "MoviePilot"
	if s.deps.Config != nil && s.deps.Config.Bootstrap != nil && s.deps.Config.Bootstrap.ProjectName != "" {
		issuer = s.deps.Config.Bootstrap.ProjectName
	}
	secret, uri, err := auth.GenerateOTPSecret(p.User.Name, issuer)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "生成 OTP 密钥失败")
		return
	}
	s.deps.Auth.OTPChallenges.Issue(p.User.ID, uri, secret)
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data:    map[string]any{"secret": secret, "uri": uri},
	})
}

func (s *Server) handleOTPVerify(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)
	clientIP := clientIPFromRequest(r)

	if allowed, retry := s.deps.Auth.RateLimiter.Check("mfa_otp", clientIP, p.User.Name); !allowed {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "OTP 绑定校验被防爆破限流拦截",
				"username", p.User.Name,
				"client_ip", clientIP,
				"reason", "rate_limited",
				"retry_after", retry,
			)
		}
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeDetailError(w, http.StatusTooManyRequests, "尝试过于频繁，请稍后再试")
		return
	}

	var req struct {
		URI         string `json:"uri"`
		OTPPassword string `json:"otpPassword"`
		Code        string `json:"code"`
		Password    string `json:"password,omitempty"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "请求体无效")
		return
	}
	otpCode := strings.TrimSpace(req.OTPPassword)
	if otpCode == "" {
		otpCode = strings.TrimSpace(req.Code)
	}

	if p.User.IsOTP && !auth.VerifyPassword(req.Password, p.User.HashedPassword) {
		s.deps.Auth.RateLimiter.RecordFailure("mfa_otp", clientIP, p.User.Name)
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "OTP 绑定校验失败",
				"username", p.User.Name,
				"client_ip", clientIP,
				"reason", "invalid_password",
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "已开启二次验证，请先关闭或提供正确的当前登录密码"})
		return
	}

	expectedURI, expectedSecret, ok := s.deps.Auth.OTPChallenges.Get(p.User.ID)
	if !ok {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "验证码绑定会话已失效，请重新生成二维码"})
		return
	}
	if req.URI != "" && subtle.ConstantTimeCompare([]byte(req.URI), []byte(expectedURI)) != 1 {
		s.deps.Auth.RateLimiter.RecordFailure("mfa_otp", clientIP, p.User.Name)
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "OTP 绑定校验失败",
				"username", p.User.Name,
				"client_ip", clientIP,
				"reason", "challenge_mismatch",
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "验证密钥无效或已过期，请重新生成二维码"})
		return
	}
	if !s.deps.Auth.VerifyAndConsumeTOTP(ctx, p.User.ID, p.User.Name, expectedSecret, otpCode, time.Now().UTC()) {
		s.deps.Auth.RateLimiter.RecordFailure("mfa_otp", clientIP, p.User.Name)
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "OTP 绑定校验失败",
				"username", p.User.Name,
				"client_ip", clientIP,
				"reason", "invalid_otp",
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "验证码错误"})
		return
	}

	s.deps.Auth.OTPChallenges.Consume(p.User.ID)
	s.deps.Auth.RateLimiter.RecordSuccess("mfa_otp", p.User.Name)
	if err := s.deps.DB.UpdateUserOTP(ctx, p.User.Name, true, expectedSecret); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "绑定 OTP 二次验证写库失败",
				"username", p.User.Name,
				"client_ip", clientIP,
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "开启二次验证失败")
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "用户已绑定 OTP 二次验证",
			"username", p.User.Name,
			"client_ip", clientIP,
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func (s *Server) handleOTPDisable(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)
	clientIP := clientIPFromRequest(r)

	if allowed, retry := s.deps.Auth.RateLimiter.Check("mfa_otp_disable", clientIP, p.User.Name); !allowed {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "解绑 OTP 被防爆破限流拦截",
				"username", p.User.Name,
				"client_ip", clientIP,
				"reason", "rate_limited",
				"retry_after", retry,
			)
		}
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeDetailError(w, http.StatusTooManyRequests, "尝试过于频繁，请稍后再试")
		return
	}

	var req struct {
		Password string `json:"password"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "请求体无效")
		return
	}
	if !auth.VerifyPassword(req.Password, p.User.HashedPassword) {
		s.deps.Auth.RateLimiter.RecordFailure("mfa_otp_disable", clientIP, p.User.Name)
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "解绑 OTP 失败：当前密码错误",
				"username", p.User.Name,
				"client_ip", clientIP,
				"reason", "invalid_password",
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "密码错误"})
		return
	}
	s.deps.Auth.RateLimiter.RecordSuccess("mfa_otp_disable", p.User.Name)
	s.deps.Auth.OTPChallenges.Consume(p.User.ID)
	s.deps.Auth.ResetUserTOTPCounter(ctx, p.User.ID, p.User.Name)
	if err := s.deps.DB.UpdateUserOTP(ctx, p.User.Name, false, ""); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "解绑 OTP 二次验证写库失败",
				"username", p.User.Name,
				"client_ip", clientIP,
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "关闭二次验证失败")
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "用户已解绑 OTP 二次验证",
			"username", p.User.Name,
			"client_ip", clientIP,
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func extractHostWithoutPort(rawHost string) string {
	h := strings.TrimSpace(rawHost)
	if h == "" {
		return ""
	}
	if parsedHost, _, err := net.SplitHostPort(h); err == nil {
		return strings.ToLower(strings.Trim(parsedHost, "[]"))
	}
	return strings.ToLower(strings.Trim(h, "[]"))
}

func formatHostForOrigin(rawHost string) string {
	h := strings.TrimSpace(rawHost)
	if h == "" {
		return "localhost"
	}
	// 裸 IPv6（无端口且无方括号）补上方括号，构造合法 URL 源
	if !strings.HasPrefix(h, "[") && strings.Count(h, ":") >= 2 {
		if ip := net.ParseIP(h); ip != nil {
			return "[" + h + "]"
		}
	}
	return h
}

func (s *Server) resolveRPIDAndOrigin(r *http.Request) (rpID, origin string) {
	reqHost := strings.TrimSpace(r.Host)
	rpID = extractHostWithoutPort(reqHost)
	if rpID == "" {
		rpID = "localhost"
	}

	reqScheme := "http"
	if r.TLS != nil || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
		reqScheme = "https"
	}
	fallbackOrigin := reqScheme + "://" + formatHostForOrigin(reqHost)

	rawOrigin := strings.TrimSpace(r.Header.Get("Origin"))
	if rawOrigin == "" {
		return rpID, fallbackOrigin
	}
	u, err := url.Parse(rawOrigin)
	if err != nil || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return rpID, fallbackOrigin
	}
	originScheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if originScheme != "http" && originScheme != "https" {
		return rpID, fallbackOrigin
	}
	normOrigin := originScheme + "://" + u.Host

	// 校验入站 Origin 主机名必须与当前服务 r.Host / X-Forwarded-Host 一致（WebAuthn RP ID 绑定至主机名，
	// 兼容反代端口映射及本地测试端口）或显式命中 CORS_ALLOW_ORIGINS 可信白名单，
	// 严禁轻信攻击者伪造的跨站 Origin 写入挑战事务。
	trusted := false
	origHost := extractHostWithoutPort(u.Host)
	if origHost != "" && origHost == rpID {
		trusted = true
	}
	if !trusted {
		if fwdHost := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); fwdHost != "" {
			first := strings.TrimSpace(strings.Split(fwdHost, ",")[0])
			if fHost := extractHostWithoutPort(first); origHost != "" && origHost == fHost {
				trusted = true
			}
		}
	}
	if !trusted && s != nil && s.isAllowedCORSOrigin(r, normOrigin) {
		trusted = true
	}
	if !trusted {
		return rpID, fallbackOrigin
	}
	return rpID, normOrigin
}

func resolveRPIDAndOrigin(r *http.Request) (rpID, origin string) {
	return (*Server)(nil).resolveRPIDAndOrigin(r)
}

func (s *Server) handlePasskeyList(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	list, err := s.deps.DB.ListPassKeysByUserID(r.Context(), p.User.ID)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询 PassKey 失败")
		return
	}
	if list == nil {
		list = []*db.PassKey{}
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: list})
}

func (s *Server) handlePasskeyRegisterStart(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)
	rpID, origin := s.resolveRPIDAndOrigin(r)
	ch := s.deps.Auth.PasskeyChallenges.Issue("register", p.User.ID, p.User.Name, rpID, origin)

	existing, _ := s.deps.DB.ListPassKeysByUserID(ctx, p.User.ID)
	excludeCreds := make([]map[string]any, 0, len(existing))
	for _, pk := range existing {
		excludeCreds = append(excludeCreds, map[string]any{
			"id":   pk.CredentialID,
			"type": "public-key",
		})
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data: map[string]any{
			"transaction_token": ch.Token,
			"options": map[string]any{
				"challenge": ch.Challenge,
				"rp": map[string]any{
					"name": s.deps.Config.Bootstrap.ProjectName,
					"id":   rpID,
				},
				"user": map[string]any{
					"id":          base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(p.User.ID, 10))),
					"name":        p.User.Name,
					"displayName": p.User.Name,
				},
				"pubKeyCredParams": []map[string]any{
					{"type": "public-key", "alg": -7},
					{"type": "public-key", "alg": -257},
				},
				"authenticatorSelection": map[string]any{
					"userVerification": "required",
				},
				"excludeCredentials": excludeCreds,
				"timeout":            60000,
			},
		},
	})
}

func (s *Server) handlePasskeyRegisterFinish(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)

	var req struct {
		TransactionToken string         `json:"transaction_token"`
		Name             string         `json:"name"`
		Credential       map[string]any `json:"credential"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "请求体无效")
		return
	}
	ch, ok := s.deps.Auth.PasskeyChallenges.Consume(req.TransactionToken, "register")
	if !ok || ch.UserID != p.User.ID {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "注册挑战已过期或无效"})
		return
	}
	rawID, _ := req.Credential["id"].(string)
	if rawID == "" {
		rawID, _ = req.Credential["rawId"].(string)
	}
	credID, err := auth.StandardizeCredentialID(rawID)
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	respMap, _ := req.Credential["response"].(map[string]any)
	clientDataB64, _ := respMap["clientDataJSON"].(string)
	if _, err := auth.VerifyClientDataJSON(clientDataB64, "webauthn.create", ch.Challenge, ch.Origin); err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	var (
		pubKey           string
		initialSignCount int
	)
	attObjB64, _ := respMap["attestationObject"].(string)
	rawPubKey, _ := respMap["publicKey"].(string)
	switch {
	case strings.TrimSpace(attObjB64) != "":
		att, aerr := auth.ParseAttestationObject(attObjB64, ch.RPID)
		if aerr != nil {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: aerr.Error()})
			return
		}
		if att.CredentialID != "" && att.CredentialID != credID {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: "attestationObject 中的凭证 ID 与请求不匹配"})
			return
		}
		pubKey = att.PublicKeySPKI
		initialSignCount = att.SignCount
	case strings.TrimSpace(rawPubKey) != "":
		normPub, perr := auth.NormalizePasskeyPublicKey(rawPubKey)
		if perr != nil {
			writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: perr.Error()})
			return
		}
		pubKey = normPub
	default:
		writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: "缺少凭证公钥信息"})
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "通行密钥"
	}
	pk, err := s.deps.DB.CreatePassKey(ctx, &db.PassKey{
		UserID:       p.User.ID,
		CredentialID: credID,
		PublicKey:    pubKey,
		SignCount:    initialSignCount,
		Name:         name,
	})
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "注册 Passkey 设备失败",
				"username", p.User.Name,
				"device_name", name,
				"client_ip", clientIPFromRequest(r),
				"error", err.Error(),
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "保存 PassKey 失败"})
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "用户已注册 Passkey 设备",
			"username", p.User.Name,
			"passkey_id", pk.ID,
			"device_name", pk.Name,
			"client_ip", clientIPFromRequest(r),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: pk})
}

func (s *Server) handlePasskeyAuthStart(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	clientIP := clientIPFromRequest(r)
	rpID, origin := s.resolveRPIDAndOrigin(r)
	var req struct {
		Username string `json:"username,omitempty"`
	}
	_ = decodeJSONBody(r, &req)

	targetName := strings.TrimSpace(req.Username)
	if targetName == "" {
		targetName = s.deps.Config.Bootstrap.Superuser
	}
	if s.deps.Auth != nil && s.deps.Auth.RateLimiter != nil {
		if allowed, retry := s.deps.Auth.RateLimiter.Check("mfa_passkey_start", clientIP, targetName); !allowed {
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "Passkey 发起认证被限流拦截",
					"username", targetName,
					"client_ip", clientIP,
					"reason", "rate_limited",
					"retry_after", retry,
				)
			}
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			writeDetailError(w, http.StatusTooManyRequests, "尝试过于频繁，请稍后再试")
			return
		}
		// 匿名挑战签发入口按请求计数，阻断针对有效用户名的无限刷挑战与内存放大攻击
		s.deps.Auth.RateLimiter.RecordFailure("mfa_passkey_start", clientIP, targetName)
	}

	user, err := s.deps.DB.GetUserByName(ctx, targetName)
	if err != nil || user == nil || !user.IsActive {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "未找到可用通行密钥"})
		return
	}
	pks, _ := s.deps.DB.ListPassKeysByUserID(ctx, user.ID)
	if len(pks) == 0 {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "未找到可用通行密钥"})
		return
	}
	ch := s.deps.Auth.PasskeyChallenges.Issue("authenticate", user.ID, user.Name, rpID, origin)
	allow := make([]map[string]any, 0, len(pks))
	for _, pk := range pks {
		allow = append(allow, map[string]any{"id": pk.CredentialID, "type": "public-key"})
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data: map[string]any{
			"transaction_token": ch.Token,
			"options": map[string]any{
				"challenge":        ch.Challenge,
				"rpId":             rpID,
				"allowCredentials": allow,
				"userVerification": "required",
				"timeout":          60000,
			},
		},
	})
}

func (s *Server) handlePasskeyAuthFinish(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	clientIP := clientIPFromRequest(r)
	if allowed, retry := s.deps.Auth.RateLimiter.Check("mfa_passkey", clientIP, ""); !allowed {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "Passkey 登录被防爆破限流拦截",
				"client_ip", clientIP,
				"method", "passkey",
				"reason", "rate_limited",
				"retry_after", retry,
			)
		}
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeDetailError(w, http.StatusTooManyRequests, "尝试过于频繁，请稍后再试")
		return
	}

	var req struct {
		TransactionToken string         `json:"transaction_token"`
		Credential       map[string]any `json:"credential"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "请求体无效")
		return
	}
	ch, ok := s.deps.Auth.PasskeyChallenges.Consume(req.TransactionToken, "authenticate")
	if !ok {
		s.deps.Auth.RateLimiter.RecordFailure("mfa_passkey", clientIP, "")
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "Passkey 登录失败",
				"client_ip", clientIP,
				"method", "passkey",
				"reason", "challenge_expired",
			)
		}
		writeDetailError(w, http.StatusUnauthorized, "认证挑战已过期或无效")
		return
	}

	rawID, _ := req.Credential["id"].(string)
	if rawID == "" {
		rawID, _ = req.Credential["rawId"].(string)
	}
	credID, err := auth.StandardizeCredentialID(rawID)
	if err != nil {
		s.deps.Auth.RateLimiter.RecordFailure("mfa_passkey", clientIP, ch.Username)
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "Passkey 登录失败",
				"username", ch.Username,
				"client_ip", clientIP,
				"method", "passkey",
				"reason", "invalid_credential_id",
			)
		}
		writeDetailError(w, http.StatusUnauthorized, "无效的通行密钥凭证")
		return
	}
	pk, err := s.deps.DB.GetPassKeyByCredentialID(ctx, credID)
	if err != nil || pk == nil || pk.UserID != ch.UserID {
		s.deps.Auth.RateLimiter.RecordFailure("mfa_passkey", clientIP, ch.Username)
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "Passkey 登录失败",
				"username", ch.Username,
				"client_ip", clientIP,
				"method", "passkey",
				"reason", "credential_not_found",
			)
		}
		writeDetailError(w, http.StatusUnauthorized, "通行密钥不存在或与账号不匹配")
		return
	}
	respMap, _ := req.Credential["response"].(map[string]any)
	cdB64, _ := respMap["clientDataJSON"].(string)
	authB64, _ := respMap["authenticatorData"].(string)
	sigB64, _ := respMap["signature"].(string)

	newCount, err := auth.VerifyPasskeyAssertion(cdB64, authB64, sigB64, ch.Challenge, ch.Origin, ch.RPID, pk.PublicKey, pk.SignCount)
	if err != nil {
		s.deps.Auth.RateLimiter.RecordFailure("mfa_passkey", clientIP, ch.Username)
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "Passkey 登录失败",
				"username", ch.Username,
				"client_ip", clientIP,
				"method", "passkey",
				"reason", "assertion_invalid",
			)
		}
		writeDetailError(w, http.StatusUnauthorized, err.Error())
		return
	}

	user, err := s.deps.DB.GetUserByID(ctx, pk.UserID)
	if err != nil || user == nil || !user.IsActive {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "Passkey 登录失败",
				"username", ch.Username,
				"client_ip", clientIP,
				"method", "passkey",
				"reason", "user_inactive",
			)
		}
		writeDetailError(w, http.StatusUnauthorized, "用户不存在或已禁用")
		return
	}
	// BUG-217: 严格原子更新 Passkey 签名计数器与最后使用时间，失败时 fail-closed 绝不签发 JWT / Cookie；
	// 对非零计数器使用 WHERE sign_count < ? 防并发重放，对 WebAuthn 合法零值设备使用 WHERE sign_count = 0 兼容并防降级重放。
	var (
		updQuery string
		updArgs  []any
	)
	nowUTC := time.Now().UTC()
	if newCount > 0 || pk.SignCount > 0 {
		updQuery = `UPDATE passkey SET sign_count = ?, last_used_at = ? WHERE id = ? AND sign_count < ?`
		updArgs = []any{newCount, nowUTC, pk.ID, newCount}
	} else {
		updQuery = `UPDATE passkey SET sign_count = 0, last_used_at = ? WHERE id = ? AND sign_count = 0`
		updArgs = []any{nowUTC, pk.ID}
	}
	updRes, updErr := s.deps.DB.Exec(ctx, updQuery, updArgs...)
	if updErr != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "Passkey 登录失败：签名计数器持久化失败",
				"username", user.Name,
				"client_ip", clientIP,
				"passkey_id", pk.ID,
				"new_sign_count", newCount,
				"error", updErr.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "通行密钥状态更新失败，请稍后重试")
		return
	}
	affected, affErr := updRes.RowsAffected()
	if affErr != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "Passkey 登录失败：无法确认签名计数器持久化结果",
				"username", user.Name,
				"client_ip", clientIP,
				"passkey_id", pk.ID,
				"new_sign_count", newCount,
				"error", affErr.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "通行密钥状态更新失败，请稍后重试")
		return
	}
	if affected == 0 {
		s.deps.Auth.RateLimiter.RecordFailure("mfa_passkey", clientIP, user.Name)
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "Passkey 登录失败：签名计数器已被并发消费或凭证已变更",
				"username", user.Name,
				"client_ip", clientIP,
				"passkey_id", pk.ID,
				"old_sign_count", pk.SignCount,
				"new_sign_count", newCount,
			)
		}
		writeDetailError(w, http.StatusUnauthorized, "WebAuthn 签名计数器异常或凭证已被并发使用")
		return
	}
	s.deps.Auth.RateLimiter.RecordSuccess("mfa_passkey", user.Name)
	s.deps.Auth.RateLimiter.RecordSuccess("mfa_passkey_start", user.Name)

	isAdmin := s.deps.Auth.IsCanonicalAdmin(user)
	level := s.deps.Auth.CurrentAuthLevel(ctx)
	pwdVer := auth.ComputePasswordFingerprint(s.deps.Config.Bootstrap.SecretKey, user.HashedPassword)
	ttl := time.Duration(s.deps.Config.Bootstrap.AccessTokenExpireMinutes) * time.Minute
	accessToken, err := s.deps.Auth.CreateToken(user.ID, user.Name, isAdmin, level, auth.PurposeAuthentication, pwdVer, ttl)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "签发令牌失败")
		return
	}
	s.deps.Auth.SetOrRefreshResourceCookie(r, w, &auth.TokenPayload{
		Sub: user.ID, Username: user.Name, SuperUser: isAdmin, Level: level, Purpose: auth.PurposeAuthentication, PwdVer: pwdVer,
	}, pwdVer)

	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "用户登录成功",
			"username", user.Name,
			"client_ip", clientIP,
			"method", "passkey",
			"passkey_id", pk.ID,
			"device_name", pk.Name,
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
	})
}

func (s *Server) handlePasskeyDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)
	clientIP := clientIPFromRequest(r)
	if s.deps.Auth != nil && s.deps.Auth.RateLimiter != nil {
		if allowed, retry := s.deps.Auth.RateLimiter.Check("mfa_passkey_delete", clientIP, p.User.Name); !allowed {
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "删除 Passkey 设备被防爆破限流拦截",
					"username", p.User.Name,
					"client_ip", clientIP,
					"reason", "rate_limited",
					"retry_after", retry,
				)
			}
			w.Header().Set("Retry-After", strconv.Itoa(retry))
			writeDetailError(w, http.StatusTooManyRequests, "尝试过于频繁，请稍后再试")
			return
		}
	}

	var req struct {
		PasskeyID int64  `json:"passkey_id"`
		ID        int64  `json:"id"`
		Password  string `json:"password"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "请求体无效")
		return
	}
	pkID := req.PasskeyID
	if pkID <= 0 {
		pkID = req.ID
	}
	if !auth.VerifyPassword(req.Password, p.User.HashedPassword) {
		if s.deps.Auth != nil && s.deps.Auth.RateLimiter != nil {
			s.deps.Auth.RateLimiter.RecordFailure("mfa_passkey_delete", clientIP, p.User.Name)
		}
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "删除 Passkey 设备失败：当前密码错误",
				"username", p.User.Name,
				"passkey_id", pkID,
				"client_ip", clientIP,
				"reason", "invalid_password",
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "密码错误"})
		return
	}
	if s.deps.Auth != nil && s.deps.Auth.RateLimiter != nil {
		s.deps.Auth.RateLimiter.RecordSuccess("mfa_passkey_delete", p.User.Name)
	}
	deleted, err := s.deps.DB.DeletePassKeyByID(ctx, pkID, p.User.ID)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "删除 Passkey 设备失败",
				"username", p.User.Name,
				"passkey_id", pkID,
				"client_ip", clientIPFromRequest(r),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "删除 PassKey 失败")
		return
	}
	if deleted && s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "用户已删除 Passkey 设备",
			"username", p.User.Name,
			"passkey_id", pkID,
			"client_ip", clientIPFromRequest(r),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: deleted})
}
