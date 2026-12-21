package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	maxAvatarBytes     = 2 * 1024 * 1024
	maxUserConfigBytes = 2 << 20
)

func (s *Server) registerUserRoutes() {
	s.mux.HandleFunc("GET /api/v1/user/current", s.RequireUser(s.handleReadCurrentUser))
	s.mux.HandleFunc("PUT /api/v1/user/current", s.RequireInteractiveUser(s.handleUpdateCurrentUser))
	s.mux.HandleFunc("POST /api/v1/user/current/avatar", s.RequireInteractiveUser(s.handleUploadAvatar))
	s.mux.HandleFunc("GET /api/v1/user/config/{key}", s.RequireUser(s.handleGetUserConfig))
	s.mux.HandleFunc("POST /api/v1/user/config/{key}", s.RequireUser(s.handleSetUserConfig))
	s.mux.HandleFunc("GET /api/v1/user", s.RequireAdmin(s.handleReadUsers))
	s.mux.HandleFunc("GET /api/v1/user/{$}", s.RequireAdmin(s.handleReadUsers))
	s.mux.HandleFunc("GET /api/v1/user/{user_name}", s.RequireAdmin(s.handleReadUserByName))
}

func (s *Server) handleReadCurrentUser(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	if p == nil || p.User == nil {
		writeDetailError(w, http.StatusUnauthorized, "未登录或令牌无效")
		return
	}
	view := *p.User
	view.IsSuperuser = p.IsAdmin()
	writeJSON(w, http.StatusOK, &view)
}

func (s *Server) handleUpdateCurrentUser(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)

	var rawMap map[string]any
	if err := decodeJSONBody(r, &rawMap); err != nil {
		writeDetailError(w, http.StatusUnprocessableEntity, "请求体格式无效")
		return
	}
	// 严格拒绝非白名单特权字段（与旧 user.py UserProfileUpdate extra='forbid' 100% 一致）
	allowedKeys := map[string]bool{
		"email":            true,
		"password":         true,
		"current_password": true,
		"avatar":           true,
		"nickname":         true,
		"settings":         true,
	}
	for k := range rawMap {
		if !allowedKeys[k] {
			writeDetailError(w, http.StatusUnprocessableEntity, "不允许修改字段: "+k)
			return
		}
	}

	var emailPtr, hashedPwdPtr, avatarPtr *string
	var nextSettings map[string]any
	passwordChanged := false

	if rawEmail, exists := rawMap["email"]; exists && rawEmail != nil {
		v, ok := rawEmail.(string)
		if !ok {
			writeDetailError(w, http.StatusBadRequest, "邮箱地址格式无效")
			return
		}
		trimmedEmail := strings.TrimSpace(v)
		if trimmedEmail != "" && !isValidUserEmail(trimmedEmail) {
			writeDetailError(w, http.StatusBadRequest, "邮箱地址格式无效")
			return
		}
		emailPtr = &trimmedEmail
	}
	if rawAvatar, exists := rawMap["avatar"]; exists && rawAvatar != nil {
		v, ok := rawAvatar.(string)
		if !ok {
			writeDetailError(w, http.StatusBadRequest, "avatar 字段必须为字符串类型")
			return
		}
		trimmedAvatar := strings.TrimSpace(v)
		if err := validateUserAvatarURI(trimmedAvatar); err != nil {
			writeDetailError(w, http.StatusBadRequest, err.Error())
			return
		}
		avatarPtr = &trimmedAvatar
	}
	var curPwd string
	if rawCurPwd, exists := rawMap["current_password"]; exists && rawCurPwd != nil {
		v, ok := rawCurPwd.(string)
		if !ok {
			writeDetailError(w, http.StatusBadRequest, "current_password 字段必须为字符串类型")
			return
		}
		curPwd = v
	}
	if rawPwd, exists := rawMap["password"]; exists && rawPwd != nil {
		pwd, ok := rawPwd.(string)
		if !ok {
			writeDetailError(w, http.StatusBadRequest, "password 字段必须为字符串类型")
			return
		}
		if pwd != "" {
			clientIP := clientIPFromRequest(r)
			if s.deps.Auth != nil && s.deps.Auth.RateLimiter != nil {
				if allowed, retry := s.deps.Auth.RateLimiter.Check("user_password_change", clientIP, p.User.Name); !allowed {
					if s.deps.Logs != nil {
						s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "修改密码被防爆破限流拦截",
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
			if !auth.VerifyPassword(curPwd, p.User.HashedPassword) {
				if s.deps.Auth != nil && s.deps.Auth.RateLimiter != nil {
					s.deps.Auth.RateLimiter.RecordFailure("user_password_change", clientIP, p.User.Name)
				}
				if s.deps.Logs != nil {
					s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "用户修改密码失败：当前密码错误",
						"username", p.User.Name,
						"client_ip", clientIP,
						"reason", "invalid_current_password",
					)
				}
				writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "当前登录密码错误"})
				return
			}
			if s.deps.Auth != nil && s.deps.Auth.RateLimiter != nil {
				s.deps.Auth.RateLimiter.RecordSuccess("user_password_change", p.User.Name)
			}
			if err := auth.ValidatePasswordStrength(pwd); err != nil {
				writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
				return
			}
			hashed, err := auth.HashPassword(pwd)
			if err != nil {
				writeDetailError(w, http.StatusInternalServerError, "密码哈希生成失败")
				return
			}
			hashedPwdPtr = &hashed
			passwordChanged = true
		}
	}

	if rawSettings, exists := rawMap["settings"]; exists && rawSettings != nil {
		st, ok := rawSettings.(map[string]any)
		if !ok {
			writeDetailError(w, http.StatusBadRequest, "settings 字段必须为 JSON 对象类型")
			return
		}
		nextSettings = make(map[string]any, len(st)+1)
		for k, v := range st {
			nextSettings[k] = v
		}
	}
	if rawNick, exists := rawMap["nickname"]; exists && rawNick != nil {
		nick, ok := rawNick.(string)
		if !ok {
			writeDetailError(w, http.StatusBadRequest, "nickname 字段必须为字符串类型")
			return
		}
		if nextSettings == nil {
			nextSettings = make(map[string]any, len(p.User.Settings)+1)
			for k, v := range p.User.Settings {
				nextSettings[k] = v
			}
		}
		nextSettings["nickname"] = nick
	}

	if err := s.deps.DB.UpdateUserProfile(ctx, p.User.ID, emailPtr, hashedPwdPtr, avatarPtr, nextSettings); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "更新用户资料失败",
				"username", p.User.Name,
				"password_changed", passwordChanged,
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "更新用户资料失败")
		return
	}
	if passwordChanged {
		s.deps.Auth.RevokeUserTokens(ctx, p.User.ID, p.User.Name)
		s.deps.Auth.ClearResourceCookie(r, w)
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "用户密码修改成功，已吊销旧会话令牌",
				"username", p.User.Name,
				"client_ip", clientIPFromRequest(r),
			)
		}
	} else if s.deps.Logs != nil {
		updatedFields := make([]string, 0, 4)
		if emailPtr != nil {
			updatedFields = append(updatedFields, "email")
		}
		if avatarPtr != nil {
			updatedFields = append(updatedFields, "avatar")
		}
		if _, ok := rawMap["nickname"]; ok {
			updatedFields = append(updatedFields, "nickname")
		}
		if _, ok := rawMap["settings"]; ok {
			updatedFields = append(updatedFields, "settings")
		}
		if len(updatedFields) > 0 {
			s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "用户资料已更新",
				"username", p.User.Name,
				"fields", updatedFields,
			)
		}
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func isValidUserEmail(trimmedEmail string) bool {
	if trimmedEmail == "" || len(trimmedEmail) > 254 || strings.ContainsAny(trimmedEmail, " \t\r\n") {
		return false
	}
	addr, err := mail.ParseAddress(trimmedEmail)
	if err != nil || addr == nil || addr.Address != trimmedEmail {
		return false
	}
	atIdx := strings.LastIndexByte(trimmedEmail, '@')
	if atIdx <= 0 || atIdx == len(trimmedEmail)-1 {
		return false
	}
	domainPart := trimmedEmail[atIdx+1:]
	if !strings.Contains(domainPart, ".") || strings.HasPrefix(domainPart, ".") || strings.HasSuffix(domainPart, ".") || strings.Contains(domainPart, "..") {
		return false
	}
	return true
}

func validateUserAvatarURI(raw string) error {
	if raw == "" {
		return nil
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return errors.New("avatar 地址包含非法控制字符")
		}
	}
	// 1. 允许站内相对路径（如 /assets/avatar.png），禁止协议相对 // 与目录穿越 ..
	if strings.HasPrefix(raw, "/") {
		if strings.HasPrefix(raw, "//") || strings.Contains(raw, "..") || strings.ContainsAny(raw, `\ `) || len(raw) > 1024 {
			return errors.New("无效的站内头像路径")
		}
		return nil
	}
	// 2. 允许合规图片 data URI（强制校验 base64、2MB 上限与图片魔数，严禁 SVG/HTML）
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "data:") {
		commaIdx := strings.IndexByte(raw, ',')
		if commaIdx <= 5 {
			return errors.New("无效的头像 data URI 格式")
		}
		header := strings.ToLower(strings.TrimSpace(raw[5:commaIdx]))
		var declaredMime string
		switch header {
		case "image/png;base64":
			declaredMime = "image/png"
		case "image/jpeg;base64", "image/jpg;base64":
			declaredMime = "image/jpeg"
		case "image/gif;base64":
			declaredMime = "image/gif"
		case "image/webp;base64":
			declaredMime = "image/webp"
		default:
			return errors.New("不支持的头像图片格式（仅支持 png/jpeg/gif/webp）")
		}
		b64Payload := raw[commaIdx+1:]
		if len(b64Payload) == 0 || base64.StdEncoding.DecodedLen(len(b64Payload)) > maxAvatarBytes+4 {
			return errors.New("头像图片数据大小超出 2MB 上限")
		}
		decoded, err := base64.StdEncoding.DecodeString(b64Payload)
		if err != nil || len(decoded) == 0 {
			return errors.New("头像图片 Base64 数据无效")
		}
		if len(decoded) > maxAvatarBytes {
			return errors.New("头像图片大小不能超过 2MB")
		}
		detected := http.DetectContentType(decoded)
		if detected != declaredMime {
			return errors.New("头像图片内容与声明的 MIME 类型不匹配")
		}
		return nil
	}
	// 3. 仅允许 http:// 或 https:// 绝对 URL
	if len(raw) > 2048 {
		return errors.New("avatar URL 长度超出上限")
	}
	u, err := url.Parse(raw)
	if err != nil || u == nil {
		return errors.New("无效的头像 URL")
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if (scheme != "http" && scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return errors.New("avatar 仅允许站内路径、http(s) 图片 URL 或合法图片 data URI")
	}
	return nil
}

func isMaxBytesExceededErr(err error) bool {
	if err == nil {
		return false
	}
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "request body too large") || strings.Contains(low, "http: message too large")
}

func (s *Server) handleUploadAvatar(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)

	if r.ContentLength > maxAvatarBytes+(64<<10) {
		writeJSON(w, http.StatusRequestEntityTooLarge, APIResponse{Success: false, Message: "头像文件大小不能超过 2MB"})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxAvatarBytes+64*1024)
	file, header, err := r.FormFile("file")
	if err != nil {
		if isMaxBytesExceededErr(err) {
			writeJSON(w, http.StatusRequestEntityTooLarge, APIResponse{Success: false, Message: "头像文件大小不能超过 2MB"})
			return
		}
		writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: "缺少头像上传文件"})
		return
	}
	defer file.Close()

	raw, err := io.ReadAll(io.LimitReader(file, maxAvatarBytes+1))
	if err != nil {
		if isMaxBytesExceededErr(err) {
			writeJSON(w, http.StatusRequestEntityTooLarge, APIResponse{Success: false, Message: "头像文件大小不能超过 2MB"})
			return
		}
		writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: "读取头像文件失败"})
		return
	}
	if len(raw) == 0 {
		writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: "头像文件不能为空"})
		return
	}
	if len(raw) > maxAvatarBytes {
		writeJSON(w, http.StatusRequestEntityTooLarge, APIResponse{Success: false, Message: "头像文件大小不能超过 2MB"})
		return
	}
	mimeType := http.DetectContentType(raw)
	switch mimeType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		writeJSON(w, http.StatusBadRequest, APIResponse{Success: false, Message: "不支持的头像图片格式"})
		return
	}
	dataURI := "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(raw)
	if err := s.deps.DB.UpdateUserProfile(ctx, p.User.ID, nil, nil, &dataURI, nil); err != nil {
		writeDetailError(w, http.StatusInternalServerError, "保存头像失败")
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: map[string]any{"filename": header.Filename}})
}

func (s *Server) handleGetUserConfig(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)
	key := strings.TrimSpace(r.PathValue("key"))
	val, _, err := s.deps.DB.GetUserConfig(ctx, p.User.Name, key)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "读取用户配置失败")
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: map[string]any{"value": val}})
}

func (s *Server) handleSetUserConfig(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)
	key := strings.TrimSpace(r.PathValue("key"))
	if key == "__password_updated_at__" || key == auth.LastTOTPCounterConfigKey {
		writeDetailError(w, http.StatusForbidden, "禁止覆写内部安全键")
		return
	}
	if r.ContentLength > maxUserConfigBytes {
		writeDetailError(w, http.StatusRequestEntityTooLarge, "用户配置内容大小不能超过 2MB")
		return
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxUserConfigBytes+1))
	if err != nil {
		if isMaxBytesExceededErr(err) {
			writeDetailError(w, http.StatusRequestEntityTooLarge, "用户配置内容大小不能超过 2MB")
			return
		}
		writeDetailError(w, http.StatusBadRequest, "读取用户配置请求体失败")
		return
	}
	if len(bodyBytes) > maxUserConfigBytes {
		writeDetailError(w, http.StatusRequestEntityTooLarge, "用户配置内容大小不能超过 2MB")
		return
	}
	trimmed := bytes.TrimSpace(bodyBytes)
	if len(trimmed) == 0 {
		writeDetailError(w, http.StatusBadRequest, "用户配置内容不能为空")
		return
	}
	var val any
	if err := json.Unmarshal(trimmed, &val); err != nil {
		writeDetailError(w, http.StatusBadRequest, "用户配置必须为合法的 JSON 格式")
		return
	}
	if err := s.deps.DB.SetUserConfig(ctx, p.User.Name, key, val); err != nil {
		writeDetailError(w, http.StatusInternalServerError, "更新用户配置失败")
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func (s *Server) handleReadUsers(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	writeJSON(w, http.StatusOK, []any{p.User})
}

func (s *Server) handleReadUserByName(w http.ResponseWriter, r *http.Request) {
	p, _ := PrincipalFromContext(r.Context())
	name := r.PathValue("user_name")
	if name != p.User.Name {
		writeDetailError(w, http.StatusNotFound, "用户不存在")
		return
	}
	writeJSON(w, http.StatusOK, p.User)
}
