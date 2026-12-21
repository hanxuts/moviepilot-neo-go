package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type detailErrorRecorder interface {
	SetErrorDetail(detail string)
}

type apiStatusObserverWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	errDetail   string
}

func (w *apiStatusObserverWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.status = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *apiStatusObserverWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.status = http.StatusOK
		w.wroteHeader = true
	}
	return w.ResponseWriter.Write(p)
}

func (w *apiStatusObserverWriter) SetErrorDetail(detail string) {
	w.errDetail = strings.TrimSpace(detail)
}

func (w *apiStatusObserverWriter) Flush() {
	if fl, ok := w.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (w *apiStatusObserverWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := w.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, errors.New("http.Hijacker unsupported")
}

func (w *apiStatusObserverWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func recordResponseErrorDetail(w http.ResponseWriter, detail string) {
	cur := w
	for cur != nil {
		if rec, ok := cur.(detailErrorRecorder); ok {
			rec.SetErrorDetail(detail)
			return
		}
		u, ok := cur.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		cur = u.Unwrap()
	}
}

type authCtxKey int

const (
	ctxKeyPrincipal authCtxKey = iota + 1
)

// Principal 描述已通过鉴权的请求上下文主体（JWT 交互会话、Resource Cookie 或全局 API_TOKEN）。
type Principal struct {
	Payload     *auth.TokenPayload
	User        *db.User
	AuthMethod  string // jwt | resource_cookie | api_token
	Interactive bool
}

// IsAdmin 返回当前已认证主体是否具备规范超级管理员权限（BUG-215 单一权威判定）。
// 仅认认证层降权后的 Payload.SuperUser；全局 API_TOKEN 路径显式为 true（与 SuperuserPayload 一致），
// 严禁各 Handler 直接读取未降权的 p.User.IsSuperuser。
func (p *Principal) IsAdmin() bool {
	if p == nil {
		return false
	}
	if p.AuthMethod == "api_token" {
		return p.Payload == nil || p.Payload.SuperUser
	}
	return p.Payload != nil && p.Payload.SuperUser
}

// PrincipalFromContext 从请求上下文读取当前已认证主体。
func PrincipalFromContext(ctx context.Context) (*Principal, bool) {
	p, ok := ctx.Value(ctxKeyPrincipal).(*Principal)
	return p, ok && p != nil
}

func (s *Server) traceAndRecoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startAt := time.Now()
		traceID := strings.TrimSpace(r.Header.Get("X-Trace-ID"))
		if traceID == "" || len(traceID) > 64 {
			traceID = logging.NewTraceID()
		}
		ctx := logging.WithTraceID(r.Context(), traceID)
		ctx = logging.WithSpanStart(ctx, startAt)
		w.Header().Set("X-Trace-ID", traceID)

		obs := &apiStatusObserverWriter{ResponseWriter: w, status: http.StatusOK}

		defer func() {
			if rec := recover(); rec != nil {
				if s.deps.Logs != nil {
					s.deps.Logs.Logger(domain.ScopeSystem).ErrorContext(ctx, "HTTP 请求触发未捕获 panic",
						"method", r.Method,
						"path", r.URL.Path,
						"panic", rec,
					)
				}
				writeDetailError(obs, http.StatusInternalServerError, "服务器内部错误")
				return
			}
			// 统一记录 /api/ 端点的 400/403/422 与 5xx 失败日志，杜绝“前端弹出报错但日志中心一片空白”
			// 客户端主动取消连接（如前端 SPA 切页中止在途请求）属于正常中断，不记为服务端异常，避免误点亮日志红点。
			if s.deps.Logs != nil && strings.HasPrefix(r.URL.Path, "/api/") && !errors.Is(r.Context().Err(), context.Canceled) {
				st := obs.status
				spanMs := time.Since(startAt).Milliseconds()
				switch {
				case st >= 500:
					s.deps.Logs.Logger(domain.ScopeSystem).ErrorContext(ctx, "API 请求异常",
						"method", r.Method,
						"path", r.URL.Path,
						"status", st,
						"detail", obs.errDetail,
						"span_ms", spanMs,
					)
				case st == http.StatusBadRequest || st == http.StatusUnprocessableEntity || st == http.StatusForbidden:
					s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "API 请求被拒",
						"method", r.Method,
						"path", r.URL.Path,
						"status", st,
						"detail", obs.errDetail,
						"span_ms", spanMs,
					)
				}
			}
		}()

		next.ServeHTTP(obs, r.WithContext(ctx))
	})
}

func (s *Server) isAllowedCORSOrigin(r *http.Request, origin string) bool {
	origin = strings.TrimSpace(origin)
	if origin == "" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	// 1. 同源请求默认放行（兼容局域网 IP、域名及反代 X-Forwarded-Host）
	originHost := strings.ToLower(strings.TrimSpace(u.Host))
	if reqHost := strings.ToLower(strings.TrimSpace(r.Host)); reqHost != "" && originHost == reqHost {
		return true
	}
	if fwdHost := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); fwdHost != "" {
		first := strings.ToLower(strings.TrimSpace(strings.Split(fwdHost, ",")[0]))
		if first != "" && originHost == first {
			return true
		}
	}
	// 2. 显式配置的 CORS_ALLOW_ORIGINS 白名单（有 Config 时以单源覆盖语义读取 DB/env；无 Config 时降级直读进程环境变量）
	normOrigin := strings.TrimRight(strings.ToLower(origin), "/")
	matchAllowList := func(raw any) bool {
		for _, tok := range extractCORSOriginTokens(raw) {
			cand := strings.TrimRight(strings.ToLower(strings.TrimSpace(tok)), "/")
			if cand != "" && cand == normOrigin {
				return true
			}
		}
		return false
	}
	if s != nil && s.deps.Config != nil {
		if raw, ok := s.deps.Config.GetRuntimeEnv(r.Context(), "CORS_ALLOW_ORIGINS"); ok && raw != nil {
			return matchAllowList(raw)
		}
		return false
	}
	if envRaw := strings.TrimSpace(os.Getenv("CORS_ALLOW_ORIGINS")); envRaw != "" {
		return matchAllowList(envRaw)
	}
	return false
}

func extractCORSOriginTokens(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil
		}
		if strings.HasPrefix(trimmed, "[") {
			var arr []string
			if json.Unmarshal([]byte(trimmed), &arr) == nil {
				return arr
			}
		}
		return strings.FieldsFunc(trimmed, func(r rune) bool {
			return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
		})
	default:
		return nil
	}
}

func isPublicCookieCloudEndpointPath(p string) bool {
	return p == "/cookiecloud" || strings.HasPrefix(p, "/cookiecloud/") ||
		p == "/api/v1/cookiecloud" || strings.HasPrefix(p, "/api/v1/cookiecloud/")
}

func isPluginReadonlyAssetCORSPath(p string) bool {
	return strings.HasPrefix(p, "/api/v1/plugin/assets-signed/") ||
		strings.HasPrefix(p, "/api/v1/plugin/assets/") ||
		p == "/api/v1/plugin/bridge.js" ||
		p == "/plugin-bridge.js"
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isPluginReadonlyAssetCORSPath(r.URL.Path) {
			// 允许无 allow-same-origin 沙箱 iframe（Origin: null）加载只读静态资产，严禁携带 Credentials
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
			w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if isPublicCookieCloudEndpointPath(r.URL.Path) {
			// 允许浏览器 CookieCloud 扩展（chrome-extension:// / moz-extension:// 等）跨域推送，严禁携带本站凭证
			w.Header().Set("Access-Control-Allow-Origin", "*")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Content-Encoding, X-CookieCloud-Auth, Authorization")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		origin := r.Header.Get("Origin")
		allowed := origin != "" && s.isAllowedCORSOrigin(r, origin)
		if origin != "" {
			w.Header().Set("Vary", "Origin")
			if allowed {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Set("Access-Control-Allow-Credentials", "true")
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-API-KEY, X-Trace-ID, Last-Event-ID")
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			}
		}
		if r.Method == http.MethodOptions {
			if origin != "" && !allowed {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// mcpRESTGuardMiddleware 硬性隔离规则：任何携 mpm_ 个人 MCP 令牌访问非 /api/v1/mcp 路径的普通 REST 请求（含根路径别名 /openapi.json）一律 403！
func (s *Server) mcpRESTGuardMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		if !strings.HasPrefix(path, "/api/v1/mcp") && (strings.HasPrefix(path, "/api/") || path == "/openapi.json") {
			candidates := []string{
				extractBearerToken(r),
				r.Header.Get("X-API-KEY"),
				r.URL.Query().Get("apikey"),
				r.URL.Query().Get("token"),
			}
			for _, c := range candidates {
				if auth.IsPersonalMCPToken(c) {
					writeDetailError(w, http.StatusForbidden, "个人 MCP 令牌（mpm_）严禁用于调用普通 REST API")
					return
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func extractBearerToken(r *http.Request) string {
	raw := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(raw) > 7 && strings.EqualFold(raw[:7], "Bearer ") {
		return strings.TrimSpace(raw[7:])
	}
	return ""
}

func (s *Server) authenticateRequest(w http.ResponseWriter, r *http.Request, requireAdmin bool, requireInteractive bool) (*Principal, int, string) {
	ctx := r.Context()
	bearer := extractBearerToken(r)
	apiKey := strings.TrimSpace(r.Header.Get("X-API-KEY"))
	if apiKey == "" {
		apiKey = strings.TrimSpace(r.URL.Query().Get("apikey"))
	}
	apiToken := strings.TrimSpace(r.URL.Query().Get("token"))

	if bearer != "" {
		payload, user, err := s.deps.Auth.ValidateToken(ctx, bearer, auth.PurposeAuthentication, requireAdmin)
		if err != nil {
			if errors.Is(err, auth.ErrForbiddenAdmin) {
				return nil, http.StatusForbidden, err.Error()
			}
			return nil, http.StatusUnauthorized, err.Error()
		}
		// 交互会话校验通过后自动维护 MoviePilot resource Cookie
		s.deps.Auth.SetOrRefreshResourceCookie(r, w, payload, payload.PwdVer)
		return &Principal{
			Payload:     payload,
			User:        user,
			AuthMethod:  "jwt",
			Interactive: true,
		}, 0, ""
	}

	if apiKey != "" || apiToken != "" {
		if requireInteractive {
			return nil, http.StatusForbidden, "API 令牌无权执行此敏感管理操作，请使用管理员登录会话"
		}
		cand := apiKey
		if cand == "" {
			cand = apiToken
		}
		if !s.deps.Auth.VerifyAPIToken(cand) {
			return nil, http.StatusUnauthorized, "API 令牌校验不通过"
		}
		payload, user, err := s.deps.Auth.SuperuserPayload(ctx)
		if err != nil {
			return nil, http.StatusUnauthorized, err.Error()
		}
		return &Principal{
			Payload:     payload,
			User:        user,
			AuthMethod:  "api_token",
			Interactive: false,
		}, 0, ""
	}

	return nil, http.StatusUnauthorized, "Not authenticated"
}

// RequireUser 要求已通过认证的活跃用户（JWT 或全局 API_TOKEN）。
func (s *Server) RequireUser(next http.HandlerFunc) http.HandlerFunc {
	s.markPendingAuth(authLevelUserOrAPIKey)
	return func(w http.ResponseWriter, r *http.Request) {
		p, status, msg := s.authenticateRequest(w, r, false, false)
		if status != 0 {
			if status == http.StatusUnauthorized {
				w.Header().Set("WWW-Authenticate", "Bearer")
			}
			writeDetailError(w, status, msg)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKeyPrincipal, p)))
	}
}

// RequireInteractiveUser 要求交互式活跃用户 JWT 会话（允许非管理员普通活跃用户操作本人资产，但严禁全局 API_TOKEN 越权）。
func (s *Server) RequireInteractiveUser(next http.HandlerFunc) http.HandlerFunc {
	s.markPendingAuth(authLevelInteractiveUserOnly)
	return func(w http.ResponseWriter, r *http.Request) {
		p, status, msg := s.authenticateRequest(w, r, false, true)
		if status != 0 {
			if status == http.StatusUnauthorized {
				w.Header().Set("WWW-Authenticate", "Bearer")
			}
			writeDetailError(w, status, msg)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKeyPrincipal, p)))
	}
}

// RequireAdmin 要求管理员权限（JWT 或全局 API_TOKEN）。
func (s *Server) RequireAdmin(next http.HandlerFunc) http.HandlerFunc {
	s.markPendingAuth(authLevelAdminOrAPIKey)
	return func(w http.ResponseWriter, r *http.Request) {
		p, status, msg := s.authenticateRequest(w, r, true, false)
		if status != 0 {
			if status == http.StatusUnauthorized {
				w.Header().Set("WWW-Authenticate", "Bearer")
			}
			writeDetailError(w, status, msg)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKeyPrincipal, p)))
	}
}

// RequireInteractiveAdmin 要求交互式管理员 JWT 会话（严禁 API_TOKEN 越权修改密码/MFA/系统敏感配置）。
func (s *Server) RequireInteractiveAdmin(next http.HandlerFunc) http.HandlerFunc {
	s.markPendingAuth(authLevelInteractiveAdminOnly)
	return func(w http.ResponseWriter, r *http.Request) {
		p, status, msg := s.authenticateRequest(w, r, true, true)
		if status != 0 {
			if status == http.StatusUnauthorized {
				w.Header().Set("WWW-Authenticate", "Bearer")
			}
			writeDetailError(w, status, msg)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), ctxKeyPrincipal, p)))
	}
}

// RequireResourceUser 供登录用户浏览器直出资源（如媒体服海报代理）使用：支持 Bearer JWT 或 MoviePilot resource Cookie。
func (s *Server) RequireResourceUser(next http.HandlerFunc) http.HandlerFunc {
	s.markPendingAuth(authLevelResourceUser)
	return s.requireResource(next, false)
}

// RequireResourceAdmin 专供日志查询/Fetch-SSE/诊断下载/资源端点使用：
// 同时支持 Authorization: Bearer <jwt>（Fetch-SSE 推荐）与 MoviePilot resource Cookie（浏览器直下）。
func (s *Server) RequireResourceAdmin(next http.HandlerFunc) http.HandlerFunc {
	s.markPendingAuth(authLevelResourceAdmin)
	return s.requireResource(next, true)
}

func (s *Server) requireResource(next http.HandlerFunc, requireAdmin bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if bearer := extractBearerToken(r); bearer != "" {
			payload, user, err := s.deps.Auth.ValidateToken(ctx, bearer, auth.PurposeAuthentication, requireAdmin)
			if err != nil {
				status := http.StatusUnauthorized
				if errors.Is(err, auth.ErrForbiddenAdmin) {
					status = http.StatusForbidden
				}
				writeDetailError(w, status, err.Error())
				return
			}
			p := &Principal{Payload: payload, User: user, AuthMethod: "jwt", Interactive: true}
			next(w, r.WithContext(context.WithValue(ctx, ctxKeyPrincipal, p)))
			return
		}

		cookieName := "MoviePilot"
		if s.deps.Config != nil && s.deps.Config.Bootstrap != nil && s.deps.Config.Bootstrap.ProjectName != "" {
			cookieName = s.deps.Config.Bootstrap.ProjectName
		}
		if c, err := r.Cookie(cookieName); err == nil && c.Value != "" {
			payload, user, err := s.deps.Auth.ValidateToken(ctx, c.Value, auth.PurposeResource, requireAdmin)
			if err != nil {
				status := http.StatusUnauthorized
				if errors.Is(err, auth.ErrForbiddenAdmin) {
					status = http.StatusForbidden
				}
				writeDetailError(w, status, err.Error())
				return
			}
			p := &Principal{Payload: payload, User: user, AuthMethod: "resource_cookie", Interactive: true}
			next(w, r.WithContext(context.WithValue(ctx, ctxKeyPrincipal, p)))
			return
		}

		writeDetailError(w, http.StatusUnauthorized, "resource token not found")
	}
}

// RequireAPITokenQuery 专供 /dashboard/*2 端点使用（?token=xxx 校验全局 API_TOKEN）。
func (s *Server) RequireAPITokenQuery(next http.HandlerFunc) http.HandlerFunc {
	s.markPendingAuth(authLevelAPITokenQuery)
	return func(w http.ResponseWriter, r *http.Request) {
		tok := strings.TrimSpace(r.URL.Query().Get("token"))
		if !s.deps.Auth.VerifyAPIToken(tok) {
			writeDetailError(w, http.StatusUnauthorized, "token 校验不通过")
			return
		}
		next(w, r)
	}
}
