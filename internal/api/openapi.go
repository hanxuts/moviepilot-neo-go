package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

// routeAuthLevel 表示路由在运行期的真实鉴权边界（供 OpenAPI x-auth-level 与 security 自动生成）。
type routeAuthLevel string

const (
	authLevelPublic               routeAuthLevel = "public"
	authLevelUserOrAPIKey         routeAuthLevel = "user_or_api_key"
	authLevelInteractiveUserOnly  routeAuthLevel = "interactive_user_only"
	authLevelAdminOrAPIKey        routeAuthLevel = "admin_or_api_key"
	authLevelInteractiveAdminOnly routeAuthLevel = "interactive_admin_only"
	authLevelResourceUser         routeAuthLevel = "resource_user"
	authLevelResourceAdmin        routeAuthLevel = "resource_admin"
	authLevelUserOrResource       routeAuthLevel = "user_or_resource"
	authLevelAdminOrResource      routeAuthLevel = "admin_or_resource"
	authLevelAPITokenQuery        routeAuthLevel = "api_token_query"
	authLevelSignedOrWebhook      routeAuthLevel = "signed_or_webhook"
)

// registeredRoute 记录挂载到 Server 主 ServeMux 的真实路由元信息（零漂移来源）。
type registeredRoute struct {
	Pattern   string
	Method    string // GET | POST | PUT | DELETE | PATCH | HEAD | OPTIONS | ""（多方法挂载）
	Path      string // 原始 Go 1.22 ServeMux 路径模板
	AuthLevel routeAuthLevel
	HasAuthMW bool
	HandlerPC uintptr
}

// trackedServeMux 封装标准库 *http.ServeMux，在不改变路由行为的前提下记录全部真实注册路由及其鉴权中间件。
type trackedServeMux struct {
	*http.ServeMux
	server *Server

	mu     sync.RWMutex
	routes []registeredRoute
}

func newTrackedServeMux(s *Server) *trackedServeMux {
	return &trackedServeMux{
		ServeMux: http.NewServeMux(),
		server:   s,
	}
}

func (m *trackedServeMux) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	m.record(pattern, handler)
	m.ServeMux.HandleFunc(pattern, handler)
}

func (m *trackedServeMux) Handle(pattern string, handler http.Handler) {
	m.record(pattern, handler)
	m.ServeMux.Handle(pattern, handler)
}

func (m *trackedServeMux) record(pattern string, handler any) {
	authLvl, hasMW := m.server.consumePendingAuth()
	method, path := splitServeMuxPattern(pattern)
	var pc uintptr
	if handler != nil {
		v := reflect.ValueOf(handler)
		if v.Kind() == reflect.Func {
			pc = v.Pointer()
		}
	}
	m.mu.Lock()
	m.routes = append(m.routes, registeredRoute{
		Pattern:   pattern,
		Method:    method,
		Path:      path,
		AuthLevel: authLvl,
		HasAuthMW: hasMW,
		HandlerPC: pc,
	})
	m.mu.Unlock()
}

func (s *Server) markPendingAuth(level routeAuthLevel) {
	if s == nil || !s.registeringRoutes {
		return
	}
	s.pendingAuthLevel = level
	s.pendingAuthSet = true
}

func (s *Server) consumePendingAuth() (routeAuthLevel, bool) {
	if s == nil || !s.pendingAuthSet {
		return "", false
	}
	lvl := s.pendingAuthLevel
	s.pendingAuthLevel = ""
	s.pendingAuthSet = false
	return lvl, true
}

// RegisteredRoutes 返回当前 Server 实际挂载到主 ServeMux 的路由快照（供 OpenAPI 生成与防漂移单测使用）。
func (s *Server) RegisteredRoutes() []registeredRoute {
	if s == nil || s.mux == nil {
		return nil
	}
	s.mux.mu.RLock()
	defer s.mux.mu.RUnlock()
	out := make([]registeredRoute, len(s.mux.routes))
	copy(out, s.mux.routes)
	return out
}

func splitServeMuxPattern(pattern string) (method, path string) {
	trimmed := strings.TrimSpace(pattern)
	if idx := strings.IndexByte(trimmed, ' '); idx > 0 {
		cand := strings.TrimSpace(trimmed[:idx])
		rest := strings.TrimSpace(trimmed[idx+1:])
		if rest != "" && isUpperHTTPMethod(cand) {
			return cand, rest
		}
	}
	return "", trimmed
}

func isUpperHTTPMethod(s string) bool {
	switch s {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
		http.MethodPatch, http.MethodDelete, http.MethodConnect,
		http.MethodOptions, http.MethodTrace:
		return true
	default:
		return false
	}
}

// normalizeOpenAPIPath 将 Go 1.22 ServeMux 路径模板规范化为合法 OpenAPI 3.0.3 路径模板：
// - 去除精确根尾斜杠标记 "/{$}"（如 /api/v1/subscribe/{$} -> /api/v1/subscribe）；
// - 去除非根路径多余尾斜杠（如 /api/v1/mcp/ -> /api/v1/mcp）；
// - 将多段通配参数 "{rest...}" 规范化为 "{rest}"。
func normalizeOpenAPIPath(rawPath string) string {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return ""
	}
	p = strings.TrimSuffix(p, "/{$}")
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	p = wildcardParamSuffixRe.ReplaceAllString(p, "{$1}")
	return p
}

var (
	wildcardParamSuffixRe = regexp.MustCompile(`\{([A-Za-z0-9_]+)\.\.\.\}`)
	openAPIPathParamRe    = regexp.MustCompile(`\{([A-Za-z0-9_]+)\}`)
)

// registerOpenAPIRoutes 注册内置 OpenAPI 3.0.3 规范只读端点（强制 RequireUser 鉴权，杜绝匿名暴露与 SPA HTML 回退）。
func (s *Server) registerOpenAPIRoutes() {
	s.mux.HandleFunc("GET /api/v1/openapi.json", s.RequireUser(s.handleOpenAPISpec))
	s.mux.HandleFunc("GET /openapi.json", s.RequireUser(s.handleOpenAPISpec))
}

func (s *Server) handleOpenAPISpec(w http.ResponseWriter, _ *http.Request) {
	payload, err := s.openAPISpecJSON()
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "生成 OpenAPI 规范失败")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

func currentOpenAPIVersion() string {
	v := strings.TrimSpace(config.AppVersion)
	if v == "" {
		return "dev"
	}
	return v
}

func (s *Server) openAPISpecJSON() ([]byte, error) {
	ver := currentOpenAPIVersion()

	s.openAPIMu.RLock()
	if s.openAPICachedVersion == ver && len(s.openAPICachedBytes) > 0 {
		cached := s.openAPICachedBytes
		s.openAPIMu.RUnlock()
		return cached, nil
	}
	s.openAPIMu.RUnlock()

	s.openAPIMu.Lock()
	defer s.openAPIMu.Unlock()
	if s.openAPICachedVersion == ver && len(s.openAPICachedBytes) > 0 {
		return s.openAPICachedBytes, nil
	}

	doc := s.buildOpenAPISpec(ver)
	encoded, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	s.openAPICachedVersion = ver
	s.openAPICachedBytes = encoded
	return encoded, nil
}

// ==================== 路由鉴权策略与特例表（覆盖无外层标准中间件的公开/签名/Webhook/协议端点） ====================

type specialRouteAuthPolicy struct {
	AuthLevel routeAuthLevel
	Security  []map[string][]string
	Notes     string
}

// specialRouteAuthPolicies 为未包裹 s.Require* 标准中间件的路由声明精确鉴权边界；
// 单测会强制校验：任何无标准中间件的业务路由均必须在此表中显式登记。
var specialRouteAuthPolicies = map[string]specialRouteAuthPolicy{
	"/healthz": {
		AuthLevel: authLevelPublic,
		Security:  []map[string][]string{},
		Notes:     "容器探活端点，无需鉴权，仅返回状态与运行版本号。",
	},
	"/api/v1/login/access-token": {
		AuthLevel: authLevelPublic,
		Security:  []map[string][]string{},
		Notes:     "登录换取 JWT 访问令牌（支持表单与 JSON，受防爆破限流与可选 MFA 二步验证保护）。",
	},
	"/api/v1/login/logout": {
		AuthLevel: authLevelPublic,
		Security:  []map[string][]string{},
		Notes:     "退出登录并吊销当前请求携带的 Bearer JWT 及 resource Cookie。",
	},
	"/api/v1/auth/logout": {
		AuthLevel: authLevelPublic,
		Security:  []map[string][]string{},
		Notes:     "退出登录别名端点，吊销当前请求携带的 Bearer JWT 及 resource Cookie。",
	},
	"/api/v1/login/wallpaper": {
		AuthLevel: authLevelPublic,
		Security:  []map[string][]string{},
		Notes:     "登录页单张壁纸只读接口，无需鉴权。",
	},
	"/api/v1/login/wallpapers": {
		AuthLevel: authLevelPublic,
		Security:  []map[string][]string{},
		Notes:     "登录页壁纸列表只读接口，无需鉴权。",
	},
	"/api/v1/auth/providers": {
		AuthLevel: authLevelPublic,
		Security:  []map[string][]string{},
		Notes:     "查询当前启用的登录认证方式（密码 / Passkey），无需鉴权。",
	},
	"/api/v1/mfa/passkey/authenticate/start": {
		AuthLevel: authLevelPublic,
		Security:  []map[string][]string{},
		Notes:     "WebAuthn Passkey 登录质询启动接口，无需前置登录态。",
	},
	"/api/v1/mfa/passkey/authenticate/finish": {
		AuthLevel: authLevelPublic,
		Security:  []map[string][]string{},
		Notes:     "WebAuthn Passkey 登录校验接口，校验通过后签发 JWT 与 resource Cookie。",
	},
	"/api/v1/system/global": {
		AuthLevel: authLevelPublic,
		Security:  []map[string][]string{},
		Notes:     "前端启动基础信息端点，无用户态鉴权但要求携带固定查询参数 ?token=moviepilot。",
	},
	"/api/v1/plugin/bridge.js": {
		AuthLevel: authLevelPublic,
		Security:  []map[string][]string{},
		Notes:     "只读插件沙箱桥接脚本（Cross-Origin 只读静态资产，不携带站点凭据）。",
	},
	"/plugin-bridge.js": {
		AuthLevel: authLevelPublic,
		Security:  []map[string][]string{},
		Notes:     "只读插件沙箱桥接脚本根路径别名。",
	},
	"/api/v1/webhook": {
		AuthLevel: authLevelSignedOrWebhook,
		Security: []map[string][]string{
			{"ApiTokenQuery": {}},
			{"ApiKeyHeader": {}},
			{"ApiKeyQuery": {}},
		},
		Notes: "Fail-Closed Webhook 接入端点：必须配置全局 API_TOKEN 并通过 ?token= / ?apikey= / X-API-KEY 校验，否则返回 401。",
	},
	"/api/v1/webhook/telegram": {
		AuthLevel: authLevelSignedOrWebhook,
		Security: []map[string][]string{
			{"ApiTokenQuery": {}},
			{"ApiKeyHeader": {}},
		},
		Notes: "Telegram Bot Webhook 端点：优先校验 X-Telegram-Bot-Api-Secret-Token 请求头，未配置 Secret 时回退校验全局 API_TOKEN。",
	},
	"/redirect": {
		AuthLevel: authLevelSignedOrWebhook,
		Security:  []map[string][]string{},
		Notes:     "STRM 302 直链重定向端点：依赖 HMAC 短时签名与过期时间戳校验，无有效签名返回 403。",
	},
	"/api/v1/mcp": {
		AuthLevel: authLevelSignedOrWebhook,
		Security: []map[string][]string{
			{"BearerAuth": {}},
			{"ApiKeyHeader": {}},
			{"ApiKeyQuery": {}},
		},
		Notes: "MCP 2.0 Streamable HTTP 端点（支持 GET/POST/DELETE）：支持个人 MCP 密钥（mpm_，按 scopes 隔离且严禁调用普通 REST）、用户 JWT 与全局 API_TOKEN。",
	},
	"/api/v1/system/img/{proxy}": {
		AuthLevel: authLevelSignedOrWebhook,
		Security: []map[string][]string{
			{"BearerAuth": {}},
			{"ResourceCookie": {}},
		},
		Notes: "受信任海报 CDN（如 TMDB/豆瓣图片节点）允许公开代理；其余自定义目标域名强制要求超级管理员 Bearer JWT 或 resource Cookie，且每跳执行 SSRF 防护。",
	},
	"/api/v1/system/cache/image": {
		AuthLevel: authLevelSignedOrWebhook,
		Security: []map[string][]string{
			{"BearerAuth": {}},
			{"ResourceCookie": {}},
		},
		Notes: "图片缓存代理别名端点：受信任海报 CDN 允许公开代理，其余目标域名需超级管理员 Bearer JWT 或 resource Cookie。",
	},
	"/api/v1/plugin/assets-signed/{token}/{id}/{rest}": {
		AuthLevel: authLevelSignedOrWebhook,
		Security:  []map[string][]string{},
		Notes:     "插件作用域短时签名资产端点：校验路径段 {token} 有效性与插件归属，无效或过期返回 401。",
	},
	"/api/v1/plugin/storage-stream": {
		AuthLevel: authLevelSignedOrWebhook,
		Security:  []map[string][]string{},
		Notes:     "云盘短时 Range 流转发端点：校验查询参数 ?token= 短时签名令牌，无效或过期返回 403。",
	},
	"/api/v1/plugin/artwork": {
		AuthLevel: authLevelSignedOrWebhook,
		Security:  []map[string][]string{},
		Notes:     "插件沙箱封面代理端点：校验查询参数 ?token= 短时签名令牌。",
	},
	"/api/v1/plugin/proxy/{id}/{rest}": {
		AuthLevel: authLevelSignedOrWebhook,
		Security: []map[string][]string{
			{"BearerAuth": {}},
			{"ApiKeyHeader": {}},
			{"ApiKeyQuery": {}},
		},
		Notes: "插件透明 HTTP 代理端点：支持短时签名 ?sig= 验签放行，或按插件声明的最低角色校验 Bearer JWT / API_TOKEN（默认要求管理员权限）。",
	},
	"/api/v1/plugin/{seg1}/{seg2}/{rest}": {
		AuthLevel: authLevelSignedOrWebhook,
		Security: []map[string][]string{
			{"BearerAuth": {}},
			{"ApiKeyHeader": {}},
			{"ApiKeyQuery": {}},
			{"ResourceCookie": {}},
		},
		Notes: "插件动态深度路由：/assets/* 支持 API_TOKEN、Bearer JWT 与 resource Cookie（HTML 入口自动签发短时资产令牌跳转）；/{id}/action/* 强制要求管理员权限（Bearer JWT 或 API_TOKEN）。",
	},
	"/cookiecloud": {
		AuthLevel: authLevelSignedOrWebhook,
		Security:  []map[string][]string{},
		Notes:     "内置本地 CookieCloud 协议根端点（需先在系统设置启用 COOKIECLOUD_ENABLE_LOCAL）。",
	},
	"/cookiecloud/update": {
		AuthLevel: authLevelSignedOrWebhook,
		Security:  []map[string][]string{},
		Notes:     "内置本地 CookieCloud 推送更新端点：配置 COOKIECLOUD_AUTH_HEADER 时强制校验 X-CookieCloud-Auth 请求头。",
	},
	"/cookiecloud/get/{uuid}": {
		AuthLevel: authLevelSignedOrWebhook,
		Security:  []map[string][]string{},
		Notes:     "内置本地 CookieCloud 拉取端点：按加密载荷 UUID 访问（POST 支持服务端使用 password 解密）。",
	},
	"/api/v1/cookiecloud": {
		AuthLevel: authLevelSignedOrWebhook,
		Security:  []map[string][]string{},
		Notes:     "内置本地 CookieCloud 协议 /api/v1 别名根端点（需启用 COOKIECLOUD_ENABLE_LOCAL）。",
	},
	"/api/v1/cookiecloud/update": {
		AuthLevel: authLevelSignedOrWebhook,
		Security:  []map[string][]string{},
		Notes:     "内置本地 CookieCloud 推送更新端点（/api/v1 别名）：配置 COOKIECLOUD_AUTH_HEADER 时校验 X-CookieCloud-Auth。",
	},
	"/api/v1/cookiecloud/get/{uuid}": {
		AuthLevel: authLevelSignedOrWebhook,
		Security:  []map[string][]string{},
		Notes:     "内置本地 CookieCloud 拉取端点（/api/v1 别名）。",
	},
}

// resolveRouteAuth 将真实注册路由的中间件级别解析为标准 OpenAPI security、x-auth-level 与 x-auth-notes。
func resolveRouteAuth(normPath string, route registeredRoute) (authLevel string, security []map[string][]string, notes string) {
	if route.HasAuthMW {
		switch route.AuthLevel {
		case authLevelUserOrAPIKey:
			return string(authLevelUserOrAPIKey), []map[string][]string{
				{"BearerAuth": {}},
				{"ApiKeyHeader": {}},
				{"ApiKeyQuery": {}},
				{"ApiTokenQuery": {}},
			}, "支持普通用户/超级管理员 Bearer JWT，或全局 X-API-KEY / ?apikey= / ?token= 鉴权。"
		case authLevelInteractiveUserOnly:
			return string(authLevelInteractiveUserOnly), []map[string][]string{
				{"BearerAuth": {}},
			}, "仅允许交互式活跃用户 Bearer JWT 会话，禁止使用全局 API_TOKEN 调用。"
		case authLevelAdminOrAPIKey:
			return string(authLevelAdminOrAPIKey), []map[string][]string{
				{"BearerAuth": {}},
				{"ApiKeyHeader": {}},
				{"ApiKeyQuery": {}},
				{"ApiTokenQuery": {}},
			}, "要求超级管理员权限，支持超级管理员 Bearer JWT 或全局 X-API-KEY / ?apikey= / ?token= 鉴权。"
		case authLevelInteractiveAdminOnly:
			return string(authLevelInteractiveAdminOnly), []map[string][]string{
				{"BearerAuth": {}},
			}, "仅允许交互式超级管理员 Bearer JWT 会话（Web UI 登录会话），严禁使用全局 API_TOKEN 调用。"
		case authLevelResourceUser:
			return string(authLevelResourceUser), []map[string][]string{
				{"BearerAuth": {}},
				{"ResourceCookie": {}},
			}, "支持活跃用户 Bearer JWT 或浏览器 HttpOnly MoviePilot resource Cookie，不支持全局 API_TOKEN。"
		case authLevelResourceAdmin:
			return string(authLevelResourceAdmin), []map[string][]string{
				{"BearerAuth": {}},
				{"ResourceCookie": {}},
			}, "支持超级管理员 Bearer JWT 或浏览器 HttpOnly MoviePilot resource Cookie，不支持全局 API_TOKEN。"
		case authLevelUserOrResource:
			return string(authLevelUserOrAPIKey), []map[string][]string{
				{"BearerAuth": {}},
				{"ApiKeyHeader": {}},
				{"ApiKeyQuery": {}},
				{"ApiTokenQuery": {}},
				{"ResourceCookie": {}},
			}, "同时兼容活跃用户 Bearer JWT、全局 API_TOKEN 与浏览器 HttpOnly MoviePilot resource Cookie。"
		case authLevelAdminOrResource:
			return string(authLevelAdminOrAPIKey), []map[string][]string{
				{"BearerAuth": {}},
				{"ApiKeyHeader": {}},
				{"ApiKeyQuery": {}},
				{"ApiTokenQuery": {}},
				{"ResourceCookie": {}},
			}, "同时兼容超级管理员 Bearer JWT、全局 API_TOKEN 与浏览器 HttpOnly MoviePilot resource Cookie。"
		case authLevelAPITokenQuery:
			return string(authLevelAPITokenQuery), []map[string][]string{
				{"ApiTokenQuery": {}},
			}, "仅校验查询参数 ?token=<API_TOKEN>，专供外部仪表盘/监控卡片拉取。"
		}
	}

	if policy, ok := specialRouteAuthPolicies[normPath]; ok {
		return string(policy.AuthLevel), policy.Security, policy.Notes
	}

	return "unknown", []map[string][]string{}, "未显式分类鉴权边界，请核查路由中间件绑定。"
}

// ==================== 核心高频端点元数据与零漂移 Schema 覆盖 ====================

type openAPIParamSpec struct {
	Name        string
	In          string // query | header
	Required    bool
	SchemaType  string // string | integer | boolean | number
	Description string
}

type openAPIOpOverride struct {
	Summary     string
	Description string
	AuthNotes   string
	QueryParams []openAPIParamSpec
	RequestBody openAPISchema
	RequestDesc string
	RequestReq  bool
	ContentType string // 默认 application/json
	Response200 openAPISchema
	Resp200Desc string
}

func buildOpenAPIOpOverrides(sb *openAPISchemaBuilder) map[string]openAPIOpOverride {
	apiRespRef := sb.Ref(APIResponse{})
	storageBatchRespRef := sb.Ref(storageBatchResponse{})

	storageListReqRef := sb.RegisterWithRequired(storageListRequest{}, []string{"storage"}, map[string]string{
		"storage": "存储标识：local | u115 | u139（支持别名 115 / 139）",
		"path":    "待浏览目录路径（默认根目录 /）",
		"fileid":  "云盘目录 fileid（u115/u139 可选，优先于 path 定位）",
	})
	storageMkdirReqRef := sb.RegisterWithRequired(storageMkdirRequest{}, []string{"storage", "path"}, map[string]string{
		"storage": "存储标识：local | u115 | u139",
		"path":    "父目录路径或完整新建目录路径",
		"name":    "可选子目录名称（与 path 拼接）",
	})
	storageDeleteReqRef := sb.RegisterWithRequired(storageDeleteRequest{}, []string{"storage"}, map[string]string{
		"storage":        "存储标识：local | u115 | u139（API_TOKEN 模式下仅允许 u115/u139）",
		"path":           "单条模式待删除路径（与 items 二选一）",
		"fileid":         "云盘文件/目录 fileid（u115/u139 单条模式可选）",
		"items":          "批量删除列表，单次最多 50 项，禁止跨存储",
		"only_empty_dir": "仅允许删除文件或空目录；API_TOKEN 模式下服务端强制为 true",
	})
	storageRenameReqRef := sb.RegisterWithRequired(storageRenameRequest{}, []string{"storage", "new_name"}, map[string]string{
		"storage":   "存储标识：local | u115 | u139（API_TOKEN 模式下仅允许 u115/u139）",
		"path":      "待重命名文件或目录路径（与 fileid 二选一）",
		"fileid":    "云盘文件/目录 fileid（u115/u139 可选）",
		"new_name":  "目标新名称（禁止包含路径分隔符、.. 或空字符）",
		"recursive": "目录重命名时是否联动更新内部关联字幕/伴生文件命名",
	})
	storageMoveReqRef := sb.RegisterWithRequired(storageMoveRequest{}, []string{"storage"}, map[string]string{
		"storage":       "存储标识：local | u115 | u139（API_TOKEN 模式下仅允许 u115/u139，禁止跨存储）",
		"item":          "单条待移动项对象（可选，亦可直接传 items 或顶层 path/fileid）",
		"items":         "批量待移动列表，单次最多 50 项",
		"target":        "目标目录对象（亦可传 target_path / target_fileid）",
		"target_path":   "目标目录路径（与 target_fileid 二选一）",
		"target_fileid": "目标云盘目录 fileid",
		"on_conflict":   "同名冲突策略：error（默认报错）| skip（跳过冲突项）",
	})

	manualTransferReqRef := sb.RegisterWithRequired(manualTransferRequest{}, nil, map[string]string{
		"path":               "单路径整理源路径（与 src / fileitems / logid / logids 任选其一）",
		"src_storage":        "源存储标识（local | u115 | u139）",
		"fileitems":          "批量手动整理文件项列表（云盘目录会自动递归展开正片视频）",
		"target_path":        "目标媒体库路径（留空则按目录配置自动路由）",
		"target_storage":     "目标存储标识（local | u115 | u139）",
		"transfer_type":      "整理方式：copy | move | link | softlink | rclone_copy | rclone_move",
		"type_name":          "媒体类型覆盖：电影 | 电视剧",
		"tmdbid":             "强制指定 TMDB ID",
		"season":             "强制指定季号（0-100）",
		"episode_offset":     "集号偏移表达式（如 EP+12 / EP-1）",
		"episode_group":      "TMDB 剧集组 ID",
		"non_rapid_strategy": "云盘非秒传上传策略覆盖",
		"overwrite_mode":     "覆盖策略：always | size | never | latest",
		"logid":              "按单条整理历史 ID 重整理",
		"logids":             "按多条整理历史 ID 批量重整理",
		"reorganize":         "设为 true 时对已入库目标执行重新整理",
		"background":         "设为 true 时转入后台异步执行",
		"dry_run":            "设为 true 时仅预览识别与目标路径，不落盘",
	})
	queueKeyReqRef := sb.RegisterWithRequired(transferQueueTaskKeyRequest{}, []string{"key"}, map[string]string{
		"key": "进行中整理任务的唯一标识 key（来自 GET /api/v1/transfer/queue）",
	})
	historyTransferDelReqRef := sb.RegisterWithRequired(historyTransferDeleteRequest{}, nil, map[string]string{
		"id":          "整理历史记录 ID（亦可传 query ?id= 或 logid）",
		"deletesrc":   "是否同步删除源文件（亦兼容 delete_src）",
		"deletedest":  "是否同步删除目标入库文件（亦兼容 delete_dest）",
	})
	historyTransferListRespRef := sb.Ref(openAPIHistoryTransferListData{})

	subscribePayloadRef := sb.RegisterWithRequired(openAPISubscribePayload{}, []string{"name"}, map[string]string{
		"id":                      "订阅 ID（PUT /api/v1/subscribe 更新时必填；PUT /api/v1/subscribe/{id} 可从路径提供）",
		"name":                    "订阅媒体名称（创建时必填）",
		"type":                    "媒体类型：电影 | 电视剧（兼容 movie / tv）",
		"tmdbid":                  "TMDB ID",
		"doubanid":                "豆瓣 ID",
		"bangumiid":               "Bangumi ID",
		"season":                  "订阅季号（电视剧适用）",
		"state":                   "订阅状态：N(新建) | R(订阅中) | P(暂停) | S(待定) | H(洗版待机)",
		"skip_notify":             "设为 true 时跳过本次新订阅默认的「已添加订阅」通知（仅创建时生效）",
		"best_version":            "是否开启洗版",
		"hold_for_best_version":   "完结后转洗版待机开关",
		"replace_old_on_upgrade":  "洗版命中更优版本时自动清理旧版入库文件",
		"episode_group":           "剧集组 ID（可空三态：null 未设 / 空串显式清空 / ID 锁定）",
		"filter_groups":           "绑定的过滤规则组名称列表",
		"sites":                   "限定搜索的站点 ID 列表",
		"save_path":               "自定义保存路径",
		"target_storage":          "目标存储标识",
	})
	subscribeStatusReqRef := sb.RegisterWithRequired(openAPISubscribeStatusRequest{}, []string{"state"}, map[string]string{
		"state": "目标状态：R(启用) | P(暂停) | S(待定) | H(洗版待机)",
	})
	subscribeBatchSearchReqRef := sb.RegisterWithRequired(openAPISubscribeBatchSearchRequest{}, []string{"ids"}, map[string]string{
		"ids": "待触发批量搜索的订阅 ID 列表",
	})

	downloadAddReqRef := sb.RegisterWithRequired(downloadAddRequest{}, nil, map[string]string{
		"downloader":      "目标下载器名称（留空使用默认下载器）",
		"enclosure":       "种子下载链接（HTTP/HTTPS/Magnet，与 url/magnet/torrent_content/torrent_in 任选其一）",
		"magnet":          "磁力链接",
		"torrent_content": "Base64 编码的 .torrent 文件内容",
		"save_path":       "自定义下载保存路径",
		"labels":          "下载任务标签列表",
		"torrent_in":      "结构化种子对象（来自搜索结果，含站点与 Cookie/UA 透传信息）",
		"media_in":        "结构化媒体元数据（供下载历史与入库回溯关联）",
	})

	siteRowRef := sb.RegisterWithRequired(db.SiteRow{}, []string{"name", "url"}, map[string]string{
		"name":   "站点显示名称",
		"domain": "站点域名（留空时从 url 自动提取，例如 example.com）",
		"url":    "站点访问地址（例如 https://example.com）",
		"rss":    "可选 RSS 订阅地址",
		"cookie": "站点 Cookie（仅交互式管理员可写，列表接口自动脱敏）",
	})
	mediaScrapeReqRef := sb.RegisterWithRequired(mediaScrapeRequest{}, []string{"path"}, map[string]string{
		"path":          "待刮削的文件或目录路径（也可通过 ?path= 传递）",
		"tmdbid":        "可选强制指定 TMDB ID",
		"type_name":     "可选媒体类型：电影 | 电视剧",
		"episode_group": "可选 TMDB 剧集组 ID",
	})
	workflowRowRef := sb.RegisterWithRequired(db.WorkflowRow{}, []string{"name"}, map[string]string{
		"name":         "工作流名称",
		"trigger_type": "触发类型：timer | event | manual",
		"timer":        "Cron 表达式（trigger_type=timer 时必填）",
		"event_type":   "事件类型（trigger_type=event 时必填）",
		"state":        "初始状态：W(等待) | P(暂停)",
		"actions":      "工作流节点列表（DAG）",
		"flows":        "工作流连线列表",
	})
	workflowSimReqRef := sb.Ref(workflow.WorkflowSimulateRequest{})
	loginReqRef := sb.RegisterWithRequired(loginAccessTokenRequest{}, []string{"username", "password"}, map[string]string{
		"username":     "用户名",
		"password":     "登录密码",
		"otp_password": "可选 TOTP 六位动态验证码（启用 MFA 时必填）",
	})
	loginRespRef := sb.Ref(openAPILoginTokenResponse{})
	mcpCreateKeyReqRef := sb.RegisterWithRequired(mcpCreateKeyRequest{}, []string{"name"}, map[string]string{
		"name":            "个人 MCP 密钥备注名称",
		"scopes":          "权限作用域列表（留空按当前用户角色赋予默认权限）",
		"expires_in_days": "有效期天数（0 表示永不过期，安全上限 3650 天）",
	})
	healthzRespRef := sb.Ref(openAPIHealthzResponse{})

	return map[string]openAPIOpOverride{
		// 健康检查与 OpenAPI 自描述
		"GET /healthz": {
			Summary:     "健康检查与当前运行版本",
			Description: "返回服务健康状态及构建版本号，供容器探活与外部监控使用。",
			Response200: healthzRespRef,
		},
		"GET /api/v1/openapi.json": {
			Summary:     "获取当前运行版本的 OpenAPI 3.0.3 规范",
			Description: "由当前运行实例的路由树与结构体动态生成，实时同步版本号、全部 REST 接口路径、鉴权边界及核心请求/响应 Schema。",
			Response200: openAPISchema{"type": "object", "additionalProperties": true},
		},
		"GET /openapi.json": {
			Summary:     "获取当前运行版本的 OpenAPI 3.0.3 规范（根路径别名）",
			Description: "与 GET /api/v1/openapi.json 返回完全一致的 OpenAPI 3.0.3 JSON 文档，同样受登录鉴权保护。",
			Response200: openAPISchema{"type": "object", "additionalProperties": true},
		},

		// 登录认证
		"POST /api/v1/login/access-token": {
			Summary:     "账号密码登录获取 JWT 访问令牌",
			Description: "支持 application/json 及 application/x-www-form-urlencoded / multipart 表单提交，登录成功后返回 Bearer JWT 并下发 HttpOnly resource Cookie。",
			RequestBody: loginReqRef,
			RequestReq:  true,
			Response200: loginRespRef,
		},

		// Storage 存储管理（含 X-API-KEY 安全护栏显式标注）
		"POST /api/v1/storage/list": {
			Summary:     "列出指定存储下的目录文件列表",
			Description: "支持本地存储（local）与云盘（u115 / u139）。",
			RequestBody: storageListReqRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"POST /api/v1/storage/mkdir": {
			Summary:     "在指定存储中创建目录",
			Description: "支持本地存储（local）与云盘（u115 / u139），禁止路径穿越与写入受保护目录。",
			RequestBody: storageMkdirReqRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"POST /api/v1/storage/delete": {
			Summary:     "删除文件或目录（支持单条兼容与最多 50 项批量删除）",
			Description: "支持传单条 path/fileid 或批量 items[]，禁止跨存储批量操作。",
			AuthNotes:   "支持管理员 JWT 与全局 X-API-KEY。X-API-KEY 安全护栏：仅允许操作云盘存储（u115/u139），操作 local 本地存储强制返回 403；X-API-KEY 模式下服务端强制开启 only_empty_dir=true（仅允许删除文件或空目录）；全存储均禁止删除受保护根目录（ConfigDir、系统目录及媒体库/下载根目录）。",
			RequestBody: storageDeleteReqRef,
			RequestReq:  true,
			Response200: storageBatchRespRef,
		},
		"POST /api/v1/storage/rename": {
			Summary:     "重命名文件或目录",
			Description: "支持本地存储与云盘（u115 / u139），云盘同名冲突返回 409，可选 recursive 联动更新目录内关联字幕命名。",
			AuthNotes:   "支持管理员 JWT 与全局 X-API-KEY。X-API-KEY 安全护栏：仅允许操作云盘存储（u115/u139），操作 local 本地存储强制返回 403；全存储禁止重命名受保护根目录及非法含路径分隔符/.. 名称。",
			RequestBody: storageRenameReqRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"POST /api/v1/storage/move": {
			Summary:     "同存储内移动文件或目录（支持最多 50 项批量移动）",
			Description: "支持传 item、items[] 或顶层 path/fileid，以及 target 或 target_path/target_fileid；on_conflict 支持 error（默认）与 skip；严禁跨存储移动。",
			AuthNotes:   "支持管理员 JWT 与全局 X-API-KEY。X-API-KEY 安全护栏：仅允许操作云盘存储（u115/u139），操作 local 本地存储强制返回 403；全存储禁止移动受保护根目录或移入自身子目录。",
			RequestBody: storageMoveReqRef,
			RequestReq:  true,
			Response200: storageBatchRespRef,
		},

		// Transfer & History 整理与历史
		"POST /api/v1/transfer/manual": {
			Summary:     "执行手动整理或按历史记录重新整理",
			Description: "支持单路径、fileitems 批量或按 logid/logids 重整理，支持 dry_run 预览、background 异步及多种整理模式（copy/move/link/softlink 等）。",
			RequestBody: manualTransferReqRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"GET /api/v1/transfer/queue": {
			Summary:     "查询当前正在执行的整理与上传队列任务",
			Response200: openAPISchema{"type": "array", "items": openAPISchema{"type": "object", "additionalProperties": true}},
		},
		"POST /api/v1/transfer/queue/force-upload": {
			Summary:     "触发队列中待秒传任务立即上传云盘",
			RequestBody: queueKeyReqRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"POST /api/v1/transfer/queue/cancel": {
			Summary:     "取消队列中指定的整理/上传任务",
			RequestBody: queueKeyReqRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"GET /api/v1/transfer/name": {
			Summary: "预览文件识别与整理目标命名",
			QueryParams: []openAPIParamSpec{
				{Name: "path", In: "query", Required: true, SchemaType: "string", Description: "待预览文件路径"},
				{Name: "filetype", In: "query", SchemaType: "string", Description: "文件类型：file | dir"},
				{Name: "tmdbid", In: "query", SchemaType: "integer", Description: "可选覆盖 TMDB ID"},
				{Name: "type_name", In: "query", SchemaType: "string", Description: "可选媒体类型：电影 | 电视剧"},
				{Name: "season", In: "query", SchemaType: "integer", Description: "可选覆盖季号（0-100）"},
			},
			Response200: apiRespRef,
		},
		"GET /api/v1/history/transfer": {
			Summary: "分页查询媒体整理历史记录",
			QueryParams: []openAPIParamSpec{
				{Name: "title", In: "query", SchemaType: "string", Description: "按标题/路径关键词模糊筛选"},
				{Name: "status", In: "query", SchemaType: "boolean", Description: "按整理结果筛选：true(成功) | false(失败)"},
				{Name: "page", In: "query", SchemaType: "integer", Description: "页码（默认 1）"},
				{Name: "count", In: "query", SchemaType: "integer", Description: "每页数量（默认 30）"},
			},
			Response200: openAPISchema{
				"type": "object",
				"properties": map[string]any{
					"success": openAPISchema{"type": "boolean"},
					"data":    historyTransferListRespRef,
				},
			},
		},
		"DELETE /api/v1/history/transfer": {
			Summary:     "删除单条整理历史记录（可选联动删除源文件/目标文件）",
			Description: "ID 及 deletesrc/deletedest 可通过 Query 参数或 JSON 请求体传递。",
			QueryParams: []openAPIParamSpec{
				{Name: "id", In: "query", SchemaType: "integer", Description: "整理历史记录 ID（也可在 JSON Body 中传 id 或 logid）"},
				{Name: "deletesrc", In: "query", SchemaType: "boolean", Description: "是否同步删除源文件"},
				{Name: "deletedest", In: "query", SchemaType: "boolean", Description: "是否同步删除目标入库文件"},
			},
			RequestBody: historyTransferDelReqRef,
			Response200: apiRespRef,
		},
		"DELETE /api/v1/history/empty/transfer": {
			Summary:     "清空全部整理历史记录（不删媒体文件）",
			Response200: apiRespRef,
		},
		"GET /api/v1/history/download": {
			Summary: "分页查询下载历史记录",
			QueryParams: []openAPIParamSpec{
				{Name: "page", In: "query", SchemaType: "integer", Description: "页码（默认 1）"},
				{Name: "count", In: "query", SchemaType: "integer", Description: "每页数量（默认 30）"},
			},
			Response200: apiRespRef,
		},
		"DELETE /api/v1/history/download": {
			Summary: "删除单条下载历史记录",
			QueryParams: []openAPIParamSpec{
				{Name: "id", In: "query", Required: true, SchemaType: "integer", Description: "下载历史记录 ID"},
			},
			Response200: apiRespRef,
		},

		// Subscribe 订阅管理（明确区分 POST 创建与 PUT 增量更新）
		"GET /api/v1/subscribe": {
			Summary:     "获取当前用户可见的订阅列表",
			Description: "管理员返回全部订阅，普通用户仅返回本人订阅。",
			Response200: openAPISchema{"type": "array", "items": sb.Ref(chain.SubscribeRecord{})},
		},
		"POST /api/v1/subscribe": {
			Summary:     "创建新订阅（支持 skip_notify 跳过默认通知）",
			Description: "仅用于新增订阅；修改已有订阅请使用 PUT /api/v1/subscribe 或 PUT /api/v1/subscribe/{id}。",
			RequestBody: subscribePayloadRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"PUT /api/v1/subscribe": {
			Summary:     "增量更新已有订阅（请求体需含 id）",
			Description: "按请求体实际出现的字段增量合并可编辑项，不覆盖清空运行态进度字段，严禁使用 POST 更新订阅。",
			RequestBody: subscribePayloadRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"PUT /api/v1/subscribe/{id}": {
			Summary:     "按路径 ID 增量更新已有订阅",
			Description: "按请求体实际出现的字段增量合并可编辑项，不覆盖清空运行态进度字段；若同时传 body.id 必须与路径 {id} 一致。",
			RequestBody: subscribePayloadRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"DELETE /api/v1/subscribe/{id}": {
			Summary:     "删除指定订阅",
			Response200: apiRespRef,
		},
		"GET /api/v1/subscribe/refresh": {
			Summary:     "手动触发全量订阅刷新",
			Response200: apiRespRef,
		},
		"PUT /api/v1/subscribe/status/{id}": {
			Summary:     "更新指定订阅运行状态",
			RequestBody: subscribeStatusReqRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"POST /api/v1/subscribe/batch-search": {
			Summary:     "批量触发多条订阅异步搜索",
			RequestBody: subscribeBatchSearchReqRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},

		// Download 下载器管理
		"GET /api/v1/download": {
			Summary:     "查询下载器任务列表",
			Description: "默认仅返回带 MoviePilot 标签的未完成任务；可按下载器名称、状态与标签过滤。",
			QueryParams: []openAPIParamSpec{
				{Name: "name", In: "query", SchemaType: "string", Description: "指定下载器名称"},
				{Name: "status", In: "query", SchemaType: "string", Description: "状态过滤：active | all | seeding | completed | paused"},
				{Name: "include_all_tags", In: "query", SchemaType: "boolean", Description: "设为 true 返回下载器全部任务（不过滤标签）"},
				{Name: "exclude_transferred", In: "query", SchemaType: "boolean", Description: "排除已整理完成的任务"},
			},
			Response200: openAPISchema{"type": "array", "items": openAPISchema{"type": "object", "additionalProperties": true}},
		},
		"POST /api/v1/download": {
			Summary:     "添加下载任务（支持 JSON 与 multipart 种子文件上传）",
			Description: "支持传 magnet/enclosure/url、Base64 torrent_content、搜索结果 torrent_in+media_in 或 multipart 上传 .torrent 文件。",
			RequestBody: downloadAddReqRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"POST /api/v1/download/add": {
			Summary:     "添加下载任务（兼容别名）",
			RequestBody: downloadAddReqRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"GET /api/v1/download/start/{hash}": {
			Summary: "启动/恢复指定下载任务",
			QueryParams: []openAPIParamSpec{
				{Name: "name", In: "query", SchemaType: "string", Description: "目标下载器名称"},
			},
			Response200: apiRespRef,
		},
		"GET /api/v1/download/stop/{hash}": {
			Summary: "暂停指定下载任务",
			QueryParams: []openAPIParamSpec{
				{Name: "name", In: "query", SchemaType: "string", Description: "目标下载器名称"},
			},
			Response200: apiRespRef,
		},
		"DELETE /api/v1/download/{hash}": {
			Summary: "删除指定下载任务",
			QueryParams: []openAPIParamSpec{
				{Name: "name", In: "query", SchemaType: "string", Description: "目标下载器名称"},
				{Name: "delete_files", In: "query", SchemaType: "boolean", Description: "是否同时删除本地已下载数据文件"},
			},
			Response200: apiRespRef,
		},

		// Search 搜索
		"GET /api/v1/search/title": {
			Summary: "按标题或媒体标识搜索站点种子（同步返回）",
			QueryParams: []openAPIParamSpec{
				{Name: "keyword", In: "query", SchemaType: "string", Description: "搜索关键词或媒体标识（如 tmdb:12345）"},
				{Name: "mtype", In: "query", SchemaType: "string", Description: "媒体类型：电影 | 电视剧"},
				{Name: "season", In: "query", SchemaType: "integer", Description: "限定季号"},
				{Name: "sites", In: "query", SchemaType: "string", Description: "逗号分隔的站点 ID 列表，或 all"},
				{Name: "rule_group", In: "query", SchemaType: "string", Description: "过滤规则组名称（传 none 关闭过滤）"},
			},
			Response200: apiRespRef,
		},
		"GET /api/v1/search/media/{mediaid}": {
			Summary: "按媒体 ID 搜索站点种子（同步返回）",
			QueryParams: []openAPIParamSpec{
				{Name: "mtype", In: "query", SchemaType: "string", Description: "媒体类型：电影 | 电视剧"},
				{Name: "title", In: "query", SchemaType: "string", Description: "可选媒体标题提示"},
				{Name: "year", In: "query", SchemaType: "string", Description: "可选年份提示"},
				{Name: "season", In: "query", SchemaType: "integer", Description: "限定季号"},
				{Name: "sites", In: "query", SchemaType: "string", Description: "逗号分隔的站点 ID 列表，或 all"},
				{Name: "rule_group", In: "query", SchemaType: "string", Description: "过滤规则组名称（传 none 关闭过滤）"},
			},
			Response200: apiRespRef,
		},

		// Media 识别与刮削
		"GET /api/v1/media/recognize": {
			Summary: "识别标题或路径并返回解析与元数据结果",
			QueryParams: []openAPIParamSpec{
				{Name: "title", In: "query", SchemaType: "string", Description: "待识别标题或文件名"},
				{Name: "subtitle", In: "query", SchemaType: "string", Description: "可选副标题"},
				{Name: "path", In: "query", SchemaType: "string", Description: "可选完整路径（自动提取目录链辅助识别）"},
				{Name: "custom_words", In: "query", SchemaType: "string", Description: "可选临时自定义识别词（支持 @global 展开）"},
				{Name: "isfile", In: "query", SchemaType: "boolean", Description: "是否按文件路径模式解析"},
			},
			Response200: apiRespRef,
		},
		"GET /api/v1/media/recognize_file": {
			Summary: "识别单个文件或目录路径的媒体信息",
			QueryParams: []openAPIParamSpec{
				{Name: "path", In: "query", Required: true, SchemaType: "string", Description: "待识别的文件路径"},
			},
			Response200: apiRespRef,
		},
		"GET /api/v1/media/search": {
			Summary: "跨元数据聚合源搜索媒体信息",
			QueryParams: []openAPIParamSpec{
				{Name: "title", In: "query", Required: true, SchemaType: "string", Description: "搜索关键词"},
				{Name: "type", In: "query", SchemaType: "string", Description: "媒体类型过滤"},
				{Name: "page", In: "query", SchemaType: "integer", Description: "页码"},
			},
			Response200: apiRespRef,
		},
		"GET /api/v1/media/{mediaid}": {
			Summary: "获取媒体详情（支持 tmdb:/douban:/bangumi: 前缀）",
			QueryParams: []openAPIParamSpec{
				{Name: "type_name", In: "query", SchemaType: "string", Description: "媒体类型：电影 | 电视剧"},
				{Name: "title", In: "query", SchemaType: "string", Description: "可选标题回退提示"},
				{Name: "year", In: "query", SchemaType: "string", Description: "可选年份提示"},
			},
			Response200: apiRespRef,
		},
		"POST /api/v1/media/scrape/{storage}": {
			Summary:     "对指定存储的文件或目录执行原地元数据刮削",
			RequestBody: mediaScrapeReqRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},

		// Site 站点管理
		"GET /api/v1/site": {
			Summary:     "获取已配置站点列表（敏感凭据自动脱敏）",
			Response200: openAPISchema{"type": "array", "items": sb.Ref(db.SiteRow{})},
		},
		"POST /api/v1/site": {
			Summary:     "新增站点配置（仅交互式管理员会话）",
			RequestBody: siteRowRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"PUT /api/v1/site": {
			Summary:     "更新站点配置（仅交互式管理员会话）",
			RequestBody: siteRowRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},

		// System 系统配置与调度
		"GET /api/v1/system/env": {
			Summary:     "读取运行期系统环境变量配置（仅交互式管理员）",
			Response200: apiRespRef,
		},
		"POST /api/v1/system/env": {
			Summary:     "批量更新运行期系统环境变量配置（仅交互式管理员）",
			RequestBody: openAPISchema{"type": "object", "additionalProperties": true},
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"GET /api/v1/system/setting/{key}": {
			Summary:   "读取单项系统配置（受脱敏与 API_TOKEN 白名单约束）",
			AuthNotes: "支持超级管理员 JWT 与全局 X-API-KEY。X-API-KEY 仅允许读取识别词、过滤规则及订阅规则等非敏感白名单配置键且永不解掩码（?reveal=1 仅交互式超管有效）。",
			QueryParams: []openAPIParamSpec{
				{Name: "reveal", In: "query", SchemaType: "string", Description: "传 1/all 时交互式超管可查看脱敏原文（API_TOKEN 模式下忽略）"},
			},
			Response200: apiRespRef,
		},
		"POST /api/v1/system/setting/{key}": {
			Summary:     "写入单项系统配置（受安全黑名单与 API_TOKEN 白名单约束）",
			AuthNotes:   "支持超级管理员 JWT 与全局 X-API-KEY。X-API-KEY 仅允许修改识别词、过滤规则及订阅规则白名单配置键，其余敏感配置必须使用交互式超管 JWT；核心安全配置项禁止通过接口修改。",
			RequestBody: openAPISchema{},
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"GET /api/v1/system/settings/batch": {
			Summary:   "批量读取多项系统配置（最多 64 个键）",
			AuthNotes: "支持超级管理员 JWT 与全局 X-API-KEY。X-API-KEY 同样受白名单与强制脱敏限制。",
			QueryParams: []openAPIParamSpec{
				{Name: "keys", In: "query", Required: true, SchemaType: "string", Description: "逗号分隔的配置键列表（单次上限 64 个）"},
				{Name: "reveal", In: "query", SchemaType: "string", Description: "仅交互式超管支持解掩码"},
			},
			Response200: apiRespRef,
		},
		"GET /api/v1/system/runscheduler": {
			Summary: "手动触发指定后台定时任务（仅交互式管理员）",
			QueryParams: []openAPIParamSpec{
				{Name: "jobid", In: "query", Required: true, SchemaType: "string", Description: "定时任务 ID"},
			},
			Response200: apiRespRef,
		},
		"GET /api/v1/system/runscheduler2": {
			Summary: "手动触发指定后台定时任务（支持 X-API-KEY 自动化调用）",
			QueryParams: []openAPIParamSpec{
				{Name: "jobid", In: "query", Required: true, SchemaType: "string", Description: "定时任务 ID"},
			},
			Response200: apiRespRef,
		},
		"POST /api/v1/system/restart": {
			Summary:     "优雅重启当前 MoviePilot 实例（仅交互式管理员）",
			Response200: apiRespRef,
		},

		// Workflow 工作流
		"GET /api/v1/workflow": {
			Summary:     "获取工作流列表",
			Response200: openAPISchema{"type": "array", "items": sb.Ref(db.WorkflowRow{})},
		},
		"POST /api/v1/workflow": {
			Summary:     "创建工作流（仅交互式管理员，禁止伪造 execution_state）",
			RequestBody: workflowRowRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"PUT /api/v1/workflow/{id}": {
			Summary:     "更新工作流定义（仅交互式管理员）",
			RequestBody: workflowRowRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"POST /api/v1/workflow/simulate": {
			Summary:     "在隔离沙盒中推演工作流执行路径",
			RequestBody: workflowSimReqRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},

		// Plugin 插件与 MCP
		"GET /api/v1/plugin": {
			Summary:     "获取已安装插件列表与运行状态",
			Response200: apiRespRef,
		},
		"PUT /api/v1/plugin/{id}": {
			Summary:     "更新插件配置参数（仅交互式管理员）",
			RequestBody: openAPISchema{"type": "object", "additionalProperties": true},
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"GET /api/v1/mcp/keys": {
			Summary:     "列出当前登录用户的个人 MCP 密钥（mpm_）",
			Response200: openAPISchema{"type": "array", "items": openAPISchema{"type": "object", "additionalProperties": true}},
		},
		"POST /api/v1/mcp/keys": {
			Summary:     "创建个人 MCP 密钥（mpm_，仅交互式用户会话）",
			RequestBody: mcpCreateKeyReqRef,
			RequestReq:  true,
			Response200: apiRespRef,
		},
		"DELETE /api/v1/mcp/keys/{key_id}": {
			Summary:     "吊销并删除指定的个人 MCP 密钥（仅交互式用户会话）",
			Response200: apiRespRef,
		},
		"POST /api/v1/mcp": {
			Summary:     "MCP 2.0 Streamable HTTP JSON-RPC 入口",
			RequestBody: openAPISchema{"type": "object", "additionalProperties": true},
			Response200: openAPISchema{"type": "object", "additionalProperties": true},
		},
		"GET /api/v1/mcp": {
			Summary:     "MCP 2.0 Streamable HTTP SSE 事件流",
			Response200: openAPISchema{"type": "string"},
		},
		"DELETE /api/v1/mcp": {
			Summary:     "关闭 MCP 2.0 Streamable HTTP 会话",
			Response200: openAPISchema{"type": "object", "additionalProperties": true},
		},
	}
}

// ==================== OpenAPI 3.0.3 文档装配 ====================

var tagDescriptions = map[string]string{
	"anilist":      "AniList 动画榜单与人物元数据",
	"auth":         "登录认证、登出与认证方式查询",
	"bangumi":      "Bangumi 番组日历与人物元数据",
	"cloud":        "115/移动云盘、离线下载、分享转存、STRM 与同步删除",
	"cloud115":     "115 网盘上传与秒传策略",
	"cookiecloud":  "内置本地 CookieCloud 协议端点",
	"dashboard":    "仪表盘统计与系统资源监控指标",
	"discover":     "跨源影视发现列表",
	"douban":       "豆瓣人物与影视元数据",
	"download":     "下载器任务管理与推送",
	"health":       "运行健康探活与 OpenAPI 规范自描述",
	"history":      "整理历史与下载历史查询和清理",
	"login":        "用户登录、登出与登录页壁纸",
	"mcp":          "MCP 2.0 Streamable HTTP 服务端与个人密钥管理",
	"media":        "媒体识别、搜索、详情、刮削与二级分类配置",
	"mediaproxy":   "Neo-Warp 302 媒体直链反代控制与遥测",
	"mediaserver":  "Emby/Jellyfin/Plex 媒体库查询与刷新",
	"message":      "站内消息与通知已读状态",
	"mfa":          "TOTP 二步验证与 WebAuthn Passkey 管理",
	"notification": "通知模板预览与测试推送",
	"plugin":       "插件生命周期、配置、代理、资产与去中心化商店",
	"recommend":    "媒体推荐与基于媒体库的智能推荐",
	"redirect":     "STRM 签名 302 直链重定向",
	"search":       "站点种子同步搜索与 SSE 流式搜索",
	"site":         "PT/BT 站点管理、认证、测活、统计与 CookieCloud 同步",
	"storage":      "本地与云盘文件浏览、建目录、删除、重命名、移动与下载",
	"subscribe":    "影视订阅增删改查、状态切换、强制搜索与进度维护",
	"system":       "系统配置、环境变量、日志中心、调度器与诊断工具",
	"tmdb":         "TMDB 演职员、分季、相似与推荐元数据",
	"torrent":      "种子标题/内容解析",
	"transfer":     "手动整理、整理队列控制与目标命名预览",
	"user":         "当前用户信息、头像与用户管理",
	"webhook":      "媒体服务器与 Telegram Webhook 接入",
	"workflow":     "可视化工作流 DAG 编排、启停、执行与沙盒推演",
}

func classifyOpenAPITag(normPath string) string {
	switch {
	case normPath == "/healthz" || normPath == "/openapi.json" || normPath == "/api/v1/openapi.json":
		return "health"
	case strings.HasPrefix(normPath, "/cookiecloud"):
		return "cookiecloud"
	case strings.HasPrefix(normPath, "/redirect"):
		return "redirect"
	case normPath == "/plugin-bridge.js":
		return "plugin"
	case strings.HasPrefix(normPath, "/api/v1/"):
		rest := strings.TrimPrefix(normPath, "/api/v1/")
		seg := rest
		if idx := strings.IndexByte(rest, '/'); idx >= 0 {
			seg = rest[:idx]
		}
		if seg != "" {
			return seg
		}
	}
	return "default"
}

func expandRouteMethods(normPath, method string) []string {
	if method != "" {
		return []string{method}
	}
	switch normPath {
	case "/api/v1/mcp":
		return []string{http.MethodGet, http.MethodPost, http.MethodDelete}
	case "/redirect":
		return []string{http.MethodGet, http.MethodHead}
	default:
		return []string{http.MethodGet}
	}
}

func isSkippedFromOpenAPI(rawPath string) bool {
	p := strings.TrimSpace(rawPath)
	return p == "" || p == "/"
}

func (s *Server) buildOpenAPISpec(appVersion string) map[string]any {
	sb := newOpenAPISchemaBuilder()
	apiRespRef := sb.Ref(APIResponse{})
	errRespRef := sb.Ref(openAPIErrorResponse{})
	overrides := buildOpenAPIOpOverrides(sb)

	paths := make(map[string]map[string]any)
	usedTags := make(map[string]struct{})

	for _, r := range s.RegisteredRoutes() {
		if isSkippedFromOpenAPI(r.Path) {
			continue
		}
		normPath := normalizeOpenAPIPath(r.Path)
		if normPath == "" || normPath == "/" {
			continue
		}
		methods := expandRouteMethods(normPath, r.Method)
		for _, m := range methods {
			lowerMethod := strings.ToLower(m)
			pathItem, ok := paths[normPath]
			if !ok {
				pathItem = make(map[string]any)
				paths[normPath] = pathItem
			}
			// 相同 (method, path) 已由非 {$} 或标准路由注册过时跳过重复（例如 /subscribe 与 /subscribe/{$}）
			if _, exists := pathItem[lowerMethod]; exists {
				continue
			}

			tag := classifyOpenAPITag(normPath)
			usedTags[tag] = struct{}{}

			authLevel, security, authNotes := resolveRouteAuth(normPath, r)
			opKey := m + " " + normPath
			ov, hasOv := overrides[opKey]
			if hasOv && ov.AuthNotes != "" {
				authNotes = ov.AuthNotes
			}

			op := map[string]any{
				"operationId":  buildOperationID(m, normPath),
				"tags":         []string{tag},
				"summary":      defaultOperationSummary(m, normPath, ov, hasOv),
				"security":     security,
				"x-auth-level": authLevel,
			}
			if hasOv && ov.Description != "" {
				op["description"] = ov.Description
			}
			if authNotes != "" {
				op["x-auth-notes"] = authNotes
			}

			params := buildOperationParameters(normPath, ov.QueryParams)
			if len(params) > 0 {
				op["parameters"] = params
			}

			if hasOv && ov.RequestBody != nil {
				ct := ov.ContentType
				if ct == "" {
					ct = "application/json"
				}
				rb := map[string]any{
					"required": ov.RequestReq,
					"content": map[string]any{
						ct: map[string]any{
							"schema": ov.RequestBody,
						},
					},
				}
				if ov.RequestDesc != "" {
					rb["description"] = ov.RequestDesc
				}
				op["requestBody"] = rb
			}

			resp200Schema := apiRespRef
			resp200Desc := "请求成功"
			if hasOv && ov.Response200 != nil {
				resp200Schema = ov.Response200
			}
			if hasOv && ov.Resp200Desc != "" {
				resp200Desc = ov.Resp200Desc
			}

			responses := map[string]any{
				"200": map[string]any{
					"description": resp200Desc,
					"content": map[string]any{
						"application/json": map[string]any{
							"schema": resp200Schema,
						},
					},
				},
			}
			if authLevel != string(authLevelPublic) {
				responses["401"] = map[string]any{
					"description": "未鉴权或令牌无效",
					"content": map[string]any{
						"application/json": map[string]any{
							"schema": errRespRef,
						},
					},
				}
				responses["403"] = map[string]any{
					"description": "权限不足或受安全护栏拦截",
					"content": map[string]any{
						"application/json": map[string]any{
							"schema": errRespRef,
						},
					},
				}
			}
			op["responses"] = responses
			pathItem[lowerMethod] = op
		}
	}

	tagNames := make([]string, 0, len(usedTags))
	for t := range usedTags {
		tagNames = append(tagNames, t)
	}
	sort.Strings(tagNames)
	tags := make([]map[string]any, 0, len(tagNames))
	for _, t := range tagNames {
		entry := map[string]any{"name": t}
		if desc := tagDescriptions[t]; desc != "" {
			entry["description"] = desc
		}
		tags = append(tags, entry)
	}

	return map[string]any{
		"openapi": "3.0.3",
		"info": map[string]any{
			"title":   "MoviePilot Neo REST API",
			"version": appVersion,
			"description": "由当前运行的 MoviePilot-Neo-Go 实例路由树自动生成的 OpenAPI 3.0.3 规范。" +
				"每个接口均通过 security 与 x-auth-level 精确标注鉴权边界（public / user_or_api_key / interactive_user_only / admin_or_api_key / interactive_admin_only / resource_user / resource_admin / api_token_query / signed_or_webhook）。" +
				"注意：个人 MCP 密钥（mpm_ 前缀）仅允许调用 /api/v1/mcp，调用任何普通 REST API 均会被硬拦截返回 403。",
		},
		"tags":  tags,
		"paths": paths,
		"components": map[string]any{
			"securitySchemes": map[string]any{
				"BearerAuth": map[string]any{
					"type":         "http",
					"scheme":       "bearer",
					"bearerFormat": "JWT",
					"description":  "Web UI 登录会话签发的 Bearer JWT 令牌（支持普通用户与超级管理员，交互式管理接口仅接受此方式）。",
				},
				"ApiKeyHeader": map[string]any{
					"type":        "apiKey",
					"in":          "header",
					"name":        "X-API-KEY",
					"description": "全局 API_TOKEN 请求头，适用于自动化脚本调用允许非交互鉴权的接口。",
				},
				"ApiKeyQuery": map[string]any{
					"type":        "apiKey",
					"in":          "query",
					"name":        "apikey",
					"description": "全局 API_TOKEN 查询参数别名（?apikey=）。",
				},
				"ApiTokenQuery": map[string]any{
					"type":        "apiKey",
					"in":          "query",
					"name":        "token",
					"description": "全局 API_TOKEN 查询参数（?token=），用于 /dashboard/*2 与 /api/v1/webhook 及兼容调用。",
				},
				"ResourceCookie": map[string]any{
					"type":        "apiKey",
					"in":          "cookie",
					"name":        "MoviePilot",
					"description": "Web UI 登录后自动维护的 HttpOnly resource Cookie，用于日志流、媒体海报等浏览器直出资源端点。",
				},
			},
			"schemas": sb.defs,
		},
	}
}

func buildOperationParameters(normPath string, extra []openAPIParamSpec) []map[string]any {
	matches := openAPIPathParamRe.FindAllStringSubmatch(normPath, -1)
	pathNames := make([]string, 0, len(matches))
	seenPath := make(map[string]struct{}, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		name := m[1]
		if _, dup := seenPath[name]; dup {
			continue
		}
		seenPath[name] = struct{}{}
		pathNames = append(pathNames, name)
	}
	sort.Strings(pathNames)

	params := make([]map[string]any, 0, len(pathNames)+len(extra))
	for _, name := range pathNames {
		params = append(params, map[string]any{
			"name":     name,
			"in":       "path",
			"required": true,
			"schema":   map[string]any{"type": "string"},
		})
	}

	if len(extra) > 0 {
		sortedExtra := make([]openAPIParamSpec, len(extra))
		copy(sortedExtra, extra)
		sort.Slice(sortedExtra, func(i, j int) bool {
			if sortedExtra[i].In != sortedExtra[j].In {
				return sortedExtra[i].In < sortedExtra[j].In
			}
			return sortedExtra[i].Name < sortedExtra[j].Name
		})
		for _, q := range sortedExtra {
			in := q.In
			if in == "" {
				in = "query"
			}
			st := q.SchemaType
			if st == "" {
				st = "string"
			}
			entry := map[string]any{
				"name":     q.Name,
				"in":       in,
				"required": q.Required,
				"schema":   map[string]any{"type": st},
			}
			if q.Description != "" {
				entry["description"] = q.Description
			}
			params = append(params, entry)
		}
	}
	return params
}

func defaultOperationSummary(method, normPath string, ov openAPIOpOverride, hasOv bool) string {
	if hasOv && ov.Summary != "" {
		return ov.Summary
	}
	return method + " " + normPath
}

func buildOperationID(method, normPath string) string {
	clean := strings.TrimPrefix(normPath, "/api/v1/")
	clean = strings.TrimPrefix(clean, "/")
	if clean == "" {
		clean = "root"
	}
	var b strings.Builder
	b.WriteString(strings.ToLower(method))
	for _, seg := range strings.Split(clean, "/") {
		if seg == "" {
			continue
		}
		seg = strings.TrimPrefix(seg, "{")
		seg = strings.TrimSuffix(seg, "}")
		for _, part := range strings.FieldsFunc(seg, func(r rune) bool {
			return r == '-' || r == '_' || r == '.'
		}) {
			if part == "" {
				continue
			}
			b.WriteString(exportSchemaName(part))
		}
	}
	return b.String()
}
