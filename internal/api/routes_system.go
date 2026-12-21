package api

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaproxy"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo/extmodel"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

var publicSettingKeys = map[string]bool{
	"TMDB_IMAGE_DOMAIN":  true,
	"GLOBAL_IMAGE_CACHE": true,
	"ADVANCED_MODE":      true,
	"RECOGNIZE_SOURCE":   true,
	"SEARCH_SOURCE":      true,
}

// actorFromContext 提取当前请求操作人用户名，用于管理与安全审计日志。
func actorFromContext(ctx context.Context) string {
	if p, ok := PrincipalFromContext(ctx); ok && p != nil && p.User != nil {
		if name := strings.TrimSpace(p.User.Name); name != "" {
			return name
		}
	}
	return ""
}

func (s *Server) registerSystemRoutes() {
	s.mux.HandleFunc("GET /api/v1/system/ping", s.RequireUser(s.handleSystemPing))
	s.mux.HandleFunc("POST /api/v1/system/restart", s.RequireInteractiveAdmin(s.handleSystemRestart))
	s.mux.HandleFunc("GET /api/v1/system/global", s.handleSystemGlobal)
	s.mux.HandleFunc("GET /api/v1/system/global/user", s.RequireUser(s.handleSystemGlobalUser))

	s.mux.HandleFunc("GET /api/v1/system/env", s.RequireInteractiveAdmin(s.handleGetEnv))
	s.mux.HandleFunc("POST /api/v1/system/env", s.RequireInteractiveAdmin(s.handleSetEnv))
	s.mux.HandleFunc("GET /api/v1/system/settings/domains", s.RequireInteractiveAdmin(s.handleSettingsDomains))
	s.mux.HandleFunc("GET /api/v1/system/settings/batch", s.RequireAdmin(s.handleGetSettingsBatch))

	s.mux.HandleFunc("GET /api/v1/system/setting/public/{key}", s.RequireUser(s.handleGetPublicSetting))
	s.mux.HandleFunc("GET /api/v1/system/setting/{key}", s.RequireAdmin(s.handleGetSetting))
	s.mux.HandleFunc("POST /api/v1/system/setting/{key}", s.RequireAdmin(s.handleSetSetting))

	// 初始化向导（Setup Wizard v2：真实状态回显、跳过持久化、无损合并与连通性自检）
	s.mux.HandleFunc("GET /api/v1/system/setup-wizard", s.RequireInteractiveAdmin(s.handleGetSetupWizard))
	s.mux.HandleFunc("POST /api/v1/system/setup-wizard", s.RequireInteractiveAdmin(s.handleSaveSetupWizard))
	s.mux.HandleFunc("POST /api/v1/system/setup-wizard/test", s.RequireInteractiveAdmin(s.handleTestSetupWizardTarget))

	// NeoLog v2 全量端点（Fetch-SSE Bearer + Resource Cookie 双鉴权）
	s.mux.HandleFunc("GET /api/v1/system/logging", s.RequireResourceAdmin(s.handleLegacyLogging))
	s.mux.HandleFunc("GET /api/v1/system/logging/scopes", s.RequireResourceAdmin(s.handleLoggingScopes))
	s.mux.HandleFunc("GET /api/v1/system/logging/query", s.RequireResourceAdmin(s.handleLoggingQuery))
	s.mux.HandleFunc("GET /api/v1/system/logging/stream", s.RequireResourceAdmin(s.handleLoggingStream))
	s.mux.HandleFunc("PUT /api/v1/system/logging/level", s.RequireInteractiveAdmin(s.handleLoggingSetLevel))
	s.mux.HandleFunc("POST /api/v1/system/logging/clear", s.RequireInteractiveAdmin(s.handleLoggingClear))
	s.mux.HandleFunc("DELETE /api/v1/system/logging/clear", s.RequireInteractiveAdmin(s.handleLoggingClear))
	s.mux.HandleFunc("POST /api/v1/system/logging/ack", s.RequireInteractiveAdmin(s.handleLoggingAck))
	s.mux.HandleFunc("GET /api/v1/system/logging/trace/{trace_id}", s.RequireResourceAdmin(s.handleLoggingTrace))
	s.mux.HandleFunc("GET /api/v1/system/logging/download/{target}", s.RequireResourceAdmin(s.handleLoggingDownload))

	// 系统工具端点（定时触发 / 定时任务启停 / 规则 PK 模拟 / 外置 TSLM 探活与状态 / 二级分类 YAML / 通知测试 / 图片代理）
	s.mux.HandleFunc("GET /api/v1/system/runscheduler", s.RequireInteractiveAdmin(s.handleRunScheduler))
	// 兼容老 MP 通过 API Token（?token=）远程触发指定定时任务
	s.mux.HandleFunc("GET /api/v1/system/runscheduler2", s.RequireAdmin(s.handleRunScheduler))
	s.mux.HandleFunc("POST /api/v1/system/scheduler/{job_id}/enabled", s.RequireInteractiveAdmin(s.handleSetSchedulerJobEnabled))
	s.mux.HandleFunc("GET /api/v1/system/ruletest", s.RequireAdmin(s.handleRuleTest))
	s.mux.HandleFunc("POST /api/v1/system/ruletest/pk", s.RequireAdmin(s.handleRuleTestPK))
	s.mux.HandleFunc("POST /api/v1/system/tslm/probe", s.RequireInteractiveAdmin(s.handleTSLMProbe))
	s.mux.HandleFunc("GET /api/v1/system/tslm/status", s.RequireAdmin(s.handleTSLMStatus))
	s.mux.HandleFunc("GET /api/v1/system/category", s.RequireAdmin(s.handleGetCategoryYAML))
	s.mux.HandleFunc("PUT /api/v1/system/category", s.RequireInteractiveAdmin(s.handleSaveCategoryYAML))
	s.mux.HandleFunc("POST /api/v1/system/notification/test", s.RequireInteractiveAdmin(s.handleNotificationTest))
	s.mux.HandleFunc("GET /api/v1/system/img/{proxy}", s.handleSystemImageProxyEntry)
	s.mux.HandleFunc("GET /api/v1/system/cache/image", s.handleSystemImageProxyEntry)
}

func (s *Server) handleSystemPing(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func (s *Server) handleSystemRestart(w http.ResponseWriter, r *http.Request) {
	onRestart := s.onRestartFunc()
	if onRestart == nil {
		writeDetailError(w, http.StatusNotImplemented, "当前运行模式未启用在线重启")
		return
	}
	if !s.restartInFlight.CompareAndSwap(false, true) {
		writeJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Message: "系统正在重启中，请稍候...",
		})
		return
	}

	actor := actorFromContext(r.Context())
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSystem).Warn("收到系统重启指令，准备执行优雅重启", "actor", actor)
	}

	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "系统正在重启，请稍候...",
	})
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}

	delay := s.restartDelay
	if delay <= 0 {
		delay = 250 * time.Millisecond
	}
	go func() {
		time.Sleep(delay)
		if err := onRestart(); err != nil {
			s.restartInFlight.Store(false)
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeSystem).Error("触发系统重启失败", "actor", actor, "error", err)
			}
		}
	}()
}

func (s *Server) handleSystemGlobal(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if subtle.ConstantTimeCompare([]byte(token), []byte("moviepilot")) != 1 {
		writeDetailError(w, http.StatusForbidden, "Forbidden")
		return
	}
	ctx := r.Context()
	info := map[string]any{
		"TMDB_IMAGE_DOMAIN":  s.deps.Config.GetString(ctx, "TMDB_IMAGE_DOMAIN", "image.tmdb.org"),
		"GLOBAL_IMAGE_CACHE": s.deps.Config.GetBool(ctx, "GLOBAL_IMAGE_CACHE", false),
		"ADVANCED_MODE":      s.deps.Config.GetBool(ctx, "ADVANCED_MODE", false),
		"FRONTEND_VERSION":   config.AppVersion,
		"BACKEND_VERSION":    config.AppVersion,
	}
	if s.deps.Config.Bootstrap != nil && s.deps.Config.Bootstrap.Dev {
		info["BACKEND_DEV"] = true
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: info})
}

func (s *Server) siteAuthSummary(ctx context.Context) (authenticated bool, authLevel int, primarySite string, managed bool) {
	if s.deps.SiteChain != nil && s.deps.SiteChain.HasAuthManager() {
		st := s.deps.SiteChain.AuthStatus()
		return st.Authenticated, st.AuthLevel, strings.TrimSpace(st.PrimarySite), true
	}
	if s.deps.SiteAuth != nil {
		lvl := s.deps.SiteAuth.AuthLevel(ctx)
		return lvl >= 2, lvl, "", true
	}
	return true, 2, "", false
}

func (s *Server) handleSystemGlobalUser(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	tvFmt := s.deps.Config.GetString(ctx, "TV_RENAME_FORMAT", "")
	siteAuthenticated, siteAuthLevel, primarySite, siteAuthManaged := s.siteAuthSummary(ctx)
	info := map[string]any{
		"RECOGNIZE_SOURCE":             s.deps.Config.GetString(ctx, "RECOGNIZE_SOURCE", "themoviedb"),
		"SEARCH_SOURCE":                s.deps.Config.GetString(ctx, "SEARCH_SOURCE", "themoviedb"),
		"TV_RENAME_FORMAT_HAS_VARIANT": strings.Contains(tvFmt, "variant"),
		"site_authenticated":           siteAuthenticated,
		"site_auth_level":              siteAuthLevel,
		"site_auth_primary_site":       primarySite,
		"site_auth_managed":            siteAuthManaged,
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: info})
}

func isRevealParam(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "all", "secrets":
		return true
	default:
		return false
	}
}

func (s *Server) handleGetEnv(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	revealMode := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("reveal")))
	revealAll := isRevealParam(revealMode)
	proj, err := s.deps.Config.EnvProjection(ctx, !revealAll)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询系统配置失败")
		return
	}
	// 兼容旧版 ?reveal=tokens，仅回显 API_TOKEN 与 GITHUB_TOKEN 原文
	if !revealAll && revealMode == "tokens" {
		if rawProj, rerr := s.deps.Config.EnvProjection(ctx, false); rerr == nil {
			for _, tk := range []string{"API_TOKEN", "GITHUB_TOKEN"} {
				if v, ok := rawProj[tk]; ok {
					proj[tk] = v
				}
			}
		}
	}
	// 自动清洗历史 app.env 导入遗留的单引号反斜杠转义（如 MOVIE_RENAME_FORMAT 中的 \'）
	for _, rk := range []string{"MOVIE_RENAME_FORMAT", "TV_RENAME_FORMAT"} {
		if s, ok := proj[rk].(string); ok && strings.Contains(s, `\'`) {
			proj[rk] = strings.ReplaceAll(s, `\'`, `'`)
		}
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: proj})
}

func (s *Server) handleSetEnv(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var envMap map[string]any
	if err := decodeJSONBody(r, &envMap); err != nil || envMap == nil {
		writeDetailError(w, http.StatusUnprocessableEntity, "配置载荷必须是 JSON 对象")
		return
	}
	// 先按与 UpdateEnv 一致的大写键规范化，防止小写/混合大小写键绕过前置模板与类型校验
	normalizedEnv := make(map[string]any, len(envMap))
	for rawKey, val := range envMap {
		normKey := strings.ToUpper(strings.TrimSpace(rawKey))
		if normKey == "" {
			continue
		}
		normalizedEnv[normKey] = val
	}
	for _, rk := range []string{"MOVIE_RENAME_FORMAT", "TV_RENAME_FORMAT"} {
		if rawTpl, exists := normalizedEnv[rk]; exists && rawTpl != nil {
			tplStr, ok := rawTpl.(string)
			if !ok {
				writeDetailError(w, http.StatusBadRequest, rk+" 必须为字符串类型")
				return
			}
			if errMsg := validateRenameFormatTemplate(tplStr, rk == "TV_RENAME_FORMAT"); errMsg != "" {
				writeDetailError(w, http.StatusBadRequest, errMsg)
				return
			}
		}
	}
	if rawAPITok, exists := normalizedEnv["API_TOKEN"]; exists && rawAPITok != nil {
		if _, ok := rawAPITok.(string); !ok {
			writeDetailError(w, http.StatusBadRequest, "API_TOKEN 必须为字符串类型")
			return
		}
	}
	if rawGHProxy, exists := normalizedEnv["GITHUB_PROXY"]; exists && rawGHProxy != nil {
		ghProxyStr, ok := rawGHProxy.(string)
		if !ok {
			writeDetailError(w, http.StatusBadRequest, "GITHUB_PROXY 必须为字符串类型")
			return
		}
		cleanGHProxy := strings.TrimSpace(ghProxyStr)
		if cleanGHProxy != "" {
			if err := validateStaticGitHubProxyPrefix(ctx, cleanGHProxy); err != nil {
				writeDetailError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		normalizedEnv["GITHUB_PROXY"] = cleanGHProxy
	}
	succeeded, blocked, ignoredDeprecated, err := s.deps.Config.UpdateEnv(ctx, normalizedEnv)
	if len(blocked) > 0 {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "修改受保护环境变量被拒绝",
				"blocked_keys", blocked,
				"actor", actorFromContext(ctx),
			)
		}
		writeDetailError(w, http.StatusForbidden, "安全配置项禁止通过接口修改："+strings.Join(blocked, ", "))
		return
	}
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "修改系统环境变量失败",
				"actor", actorFromContext(ctx),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "更新配置失败")
		return
	}
	if len(succeeded) > 0 {
		updatedKeys := make([]string, 0, len(succeeded))
		for k := range succeeded {
			updatedKeys = append(updatedKeys, k)
			s.reloadPhase2OnConfigChange(ctx, k)
			s.invokeOnConfigSaved(ctx, k)
		}
		sort.Strings(updatedKeys)
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "已更新系统环境变量",
				"keys", updatedKeys,
				"count", len(updatedKeys),
				"ignored_deprecated_count", len(ignoredDeprecated),
				"actor", actorFromContext(ctx),
			)
		}
		if s.deps.Bus != nil {
			s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{
				"keys":               succeeded,
				"ignored_deprecated": ignoredDeprecated,
			})
		}
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "所有配置项更新成功",
		Data: map[string]any{
			"success_updates":    succeeded,
			"ignored_deprecated": ignoredDeprecated,
		},
	})
}

func (s *Server) handleSettingsDomains(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data:    config.SettingsDomainsMeta(),
	})
}

func (s *Server) handleGetPublicSetting(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	key := strings.TrimSpace(r.PathValue("key"))
	if publicSettingKeys[key] {
		val, _ := s.deps.Config.GetRuntimeEnv(ctx, key)
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: map[string]any{"value": val}})
		return
	}
	if key == "Storages" {
		raw, _, _ := s.deps.DB.GetConfig(ctx, "Storages")
		// 仅返回脱敏后的 {type, name} 投影，绝不暴露网盘凭据
		sanitized := sanitizePublicStorages(raw)
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: map[string]any{"value": sanitized}})
		return
	}
	writeDetailError(w, http.StatusNotFound, "配置项不存在")
}

func sanitizePublicStorages(raw any) []map[string]any {
	items, ok := raw.([]any)
	if !ok {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		out = append(out, map[string]any{
			"type": m["type"],
			"name": m["name"],
		})
	}
	return out
}

// apiTokenAccessibleSettingKeys 定义允许管理员全局 API_TOKEN 读写的非凭证业务规则与词表配置白名单。
// 凭证类、存储/下载器/媒体服/用户安全类及未知系统配置键仍严格要求交互式管理员 JWT 会话（Principal.Interactive == true）。
var apiTokenAccessibleSettingKeys = map[string]bool{
	"CUSTOMIDENTIFIERS":           true, // 自定义识别词
	"CUSTOMRELEASEGROUPS":         true, // 自定义制作组
	"CONTENTVARIANTRULES":         true, // 内容变体词表
	"EPISODEFORMATRULES":          true, // 集数格式词表
	"WORDSSYNCSOURCES":            true, // 远程词表同步源
	"CUSTOMIZATION":               true, // 自定义占位符
	"CUSTOMIZATIONMARKERS":        true, // 自定义标记词
	"TRANSFEREXCLUDEWORDS":        true, // 整理屏蔽词
	"DEFAULTFILTERRULES":          true, // 默认过滤规则
	"CUSTOMFILTERRULES":           true, // 自定义过滤规则
	"STRUCTUREDFILTERPROFILES":    true, // 结构化过滤策略组
	"SEARCHFILTERRULEGROUPS":      true, // 搜索过滤规则组
	"SUBSCRIBEFILTERRULEGROUPS":   true, // 订阅过滤规则组
	"BESTVERSIONFILTERRULEGROUPS": true, // 洗版过滤规则组
	"USERFILTERRULEGROUPS":        true, // 用户过滤规则组
	"TORRENTPRIORITY":             true, // 种子优先级
	"SUBSCRIBECATEGORYRULES":      true, // 二级分类自动填充规则
	"SUBSCRIBEDOWNLOADBACKFILL":   true, // 订阅下载后自动回填字段
	"SUBSCRIBEDEFAULTSITES":       true, // 订阅默认站点
	"RSSSITES":                    true, // RSS 站点列表
	"INDEXERSITES":                true, // 默认搜索站点列表
	"SEARCHSITES":                 true, // 搜索站点列表（兼容旧键）
}

func normalizeSettingKey(key string) string {
	upper := strings.ToUpper(strings.TrimSpace(key))
	return strings.TrimPrefix(upper, "ENV:")
}

func isAPITokenAllowedSettingKey(key string) bool {
	return apiTokenAccessibleSettingKeys[normalizeSettingKey(key)]
}

const maxSystemSettingBodyBytes = 4 * 1024 * 1024

func (s *Server) readSettingValueForPrincipal(ctx context.Context, p *Principal, key string, reveal bool) (any, int, string) {
	normKey := normalizeSettingKey(key)
	if p == nil || (!p.Interactive && !isAPITokenAllowedSettingKey(key)) {
		return nil, http.StatusForbidden, "该系统配置仅允许交互式管理员会话访问，API 令牌仅可读写识别词与过滤/订阅规则配置"
	}
	if config.SensitiveReadBlocklist[normKey] || normKey == "APPPUSHCREDENTIALS" ||
		normKey == "CLOUD115PENDINGRESUMES" || normKey == "CLOUD115UPLOADHASHCACHE" ||
		normKey == "NOTIFICATIONREADSTATE" || normKey == "NOTIFICATIONCLEARBEFORE" ||
		normKey == strings.ToUpper(auth.RevokedTokensConfigKey) {
		return nil, http.StatusForbidden, "敏感安全配置不支持直接读取"
	}
	if config.IsDeprecatedKey(normKey) {
		return nil, http.StatusOK, ""
	}
	var val any
	fromDB := false
	if normKey == "API_TOKEN" && s.deps.Config != nil {
		if envVal, ok := s.deps.Config.GetRuntimeEnv(ctx, "API_TOKEN"); ok {
			val = envVal
		}
	} else if v, ok, err := s.deps.DB.GetConfig(ctx, key); err == nil && ok {
		val = v
		fromDB = true
	} else if envVal, ok := s.deps.Config.GetRuntimeEnv(ctx, key); ok {
		val = envVal
	}
	// BUG-264: 为结构化服务数组（Downloaders/MediaServers/Storages/Notifications）存量缺 id 项补齐不可变稳定 id 并回填落库，
	// 使默认脱敏 GET 回显给客户端/前端的每一项均携带稳定 id，改名回写时可精准还原真实凭据。
	if fromDB && val != nil && config.IsStructuredArraySettingKey(key) {
		if withIDs, changed := config.EnsureStructuredItemIDs(key, val); changed {
			val = withIDs
			_ = s.deps.DB.SetConfig(ctx, key, withIDs)
		}
	}
	// 默认对任意嵌套结构化配置执行递归脱敏；仅交互式超管前端显式请求 ?reveal=1/all 时返回原文（API 令牌永不解掩码）
	if val != nil && (!p.Interactive || !reveal) {
		val = config.MaskStructuredValue(key, val)
	}
	return val, http.StatusOK, ""
}

func (s *Server) handleGetSetting(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	key := strings.TrimSpace(r.PathValue("key"))
	p, _ := PrincipalFromContext(ctx)
	val, status, errMsg := s.readSettingValueForPrincipal(ctx, p, key, isRevealParam(r.URL.Query().Get("reveal")))
	if status != http.StatusOK {
		writeDetailError(w, status, errMsg)
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: map[string]any{"value": val}})
}

func (s *Server) handleGetSettingsBatch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)
	rawKeys := strings.TrimSpace(r.URL.Query().Get("keys"))
	if rawKeys == "" {
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: map[string]any{"values": map[string]any{}}})
		return
	}
	parts := strings.Split(rawKeys, ",")
	if len(parts) > 64 {
		writeDetailError(w, http.StatusBadRequest, "单次批量读取配置键数量不能超过 64 个")
		return
	}
	reveal := isRevealParam(r.URL.Query().Get("reveal"))
	values := make(map[string]any, len(parts))
	for _, raw := range parts {
		key := strings.TrimSpace(raw)
		if key == "" {
			continue
		}
		if _, dup := values[key]; dup {
			continue
		}
		val, status, errMsg := s.readSettingValueForPrincipal(ctx, p, key, reveal)
		if status != http.StatusOK {
			writeDetailError(w, status, errMsg)
			return
		}
		values[key] = val
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: map[string]any{"values": values}})
}

func (s *Server) handleSetSetting(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	key := strings.TrimSpace(r.PathValue("key"))
	upper := strings.ToUpper(key)
	normKey := normalizeSettingKey(key)
	p, _ := PrincipalFromContext(ctx)
	if p == nil || (!p.Interactive && !isAPITokenAllowedSettingKey(key)) {
		writeDetailError(w, http.StatusForbidden, "该系统配置仅允许交互式管理员会话修改，API 令牌仅可读写识别词与过滤/订阅规则配置")
		return
	}
	if config.SensitiveWriteBlocklist[normKey] ||
		normKey == "CLOUD115PENDINGRESUMES" || normKey == "CLOUD115UPLOADHASHCACHE" ||
		normKey == "NOTIFICATIONREADSTATE" || normKey == "NOTIFICATIONCLEARBEFORE" ||
		normKey == strings.ToUpper(auth.RevokedTokensConfigKey) {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "修改受保护系统配置被拒绝",
				"key", key,
				"actor", actorFromContext(ctx),
			)
		}
		writeDetailError(w, http.StatusForbidden, "安全配置项禁止通过接口修改")
		return
	}
	if config.IsDeprecatedKey(normKey) {
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "该配置项已在新版中废弃清理"})
		return
	}
	if r.ContentLength > maxSystemSettingBodyBytes {
		writeDetailError(w, http.StatusRequestEntityTooLarge, "系统配置内容大小不能超过 4MB")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxSystemSettingBodyBytes)
	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		if isMaxBytesExceededErr(err) {
			writeDetailError(w, http.StatusRequestEntityTooLarge, "系统配置内容大小不能超过 4MB")
			return
		}
		writeDetailError(w, http.StatusBadRequest, "读取配置内容失败")
		return
	}
	var val any
	trimmedBody := bytes.TrimSpace(bodyBytes)
	jsonParsed := len(trimmedBody) == 0
	if len(trimmedBody) > 0 {
		if err := json.Unmarshal(trimmedBody, &val); err == nil {
			jsonParsed = true
		} else {
			val = string(bodyBytes)
		}
	}
	// API_TOKEN 统一走 Config.UpdateEnv 单一路径落盘 Env:API_TOKEN 并立即热同步 Bootstrap.SetAPIToken，
	// 同步覆写历史裸键消除双键阴影，且支持清空撤销（"" / null）与掩码占位符无损跳过。
	if normKey == "API_TOKEN" {
		if val != nil {
			tokStr, ok := val.(string)
			if !ok {
				writeDetailError(w, http.StatusBadRequest, "API_TOKEN 必须为字符串类型")
				return
			}
			if config.IsMaskedPlaceholder(tokStr) {
				writeJSON(w, http.StatusOK, APIResponse{Success: true})
				return
			}
			val = strings.TrimSpace(tokStr)
		} else {
			val = ""
		}
		if s.deps.Config != nil {
			if _, blocked, _, err := s.deps.Config.UpdateEnv(ctx, map[string]any{"API_TOKEN": val}); len(blocked) > 0 {
				writeDetailError(w, http.StatusForbidden, "安全配置项禁止通过接口修改")
				return
			} else if err != nil {
				if s.deps.Logs != nil {
					s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "保存系统配置失败",
						"key", key,
						"actor", actorFromContext(ctx),
						"error", err.Error(),
					)
				}
				writeDetailError(w, http.StatusInternalServerError, "写入系统配置失败")
				return
			}
		} else {
			if err := s.deps.DB.SetConfig(ctx, config.EnvConfigKeyPrefix+"API_TOKEN", val); err != nil {
				writeDetailError(w, http.StatusInternalServerError, "写入系统配置失败")
				return
			}
		}
		s.invokeOnConfigSaved(ctx, "API_TOKEN")
		if s.deps.Bus != nil {
			s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{"key": "API_TOKEN"})
		}
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "已保存系统配置",
				"key", "API_TOKEN",
				"actor", actorFromContext(ctx),
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true})
		return
	}
	// 严格校验关键结构化配置（过滤规则组、自定义规则、场景规则组列表、电影/剧集重命名模板）与订阅自动填充配置
	if status, errMsg := s.validateSystemSettingValue(ctx, key, trimmedBody, jsonParsed, val); errMsg != "" {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "保存系统配置校验未通过",
				"key", key,
				"actor", actorFromContext(ctx),
				"error", errMsg,
			)
		}
		writeDetailError(w, status, errMsg)
		return
	}
	// 写回结构化配置前合并保留掩码占位符（******）对应的原真实密钥，防止修改其它字段误覆盖密钥
	if existing, found, err := s.deps.DB.GetConfig(ctx, key); err == nil && found && existing != nil {
		val = config.PreserveMaskedSecrets(existing, val)
	}
	// BUG-264: 若 PreserveMaskedSecrets 后仍存在未匹配的掩码占位符（如改名未带 id 或新增项误填 ******），
	// 严格返回 HTTP 422 拒绝落库，杜绝将真实凭据静默覆写为掩码，同时保持 BUG-119 新增项不继承旧密钥。
	if config.HasUnresolvedMaskedSecretsForKey(key, val) {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "保存系统配置被拒绝：存在未解析的掩码凭据占位符",
				"key", key,
				"actor", actorFromContext(ctx),
			)
		}
		writeDetailError(w, http.StatusUnprocessableEntity, "配置项包含未匹配的掩码凭据占位符（******），请保留原配置项 ID 或重新填写完整凭据后再保存")
		return
	}
	// 确保新写入的结构化配置数组项均具备不可变稳定 id
	if val != nil && config.IsStructuredArraySettingKey(key) {
		val, _ = config.EnsureStructuredItemIDs(key, val)
	}
	if err := s.deps.DB.SetConfig(ctx, key, val); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "保存系统配置失败",
				"key", key,
				"actor", actorFromContext(ctx),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "写入系统配置失败")
		return
	}
	// 若同时存在 Env:<UPPER> 键（由旧 app.env 吸收或 /system/env 写入），同步刷新避免双键阴影
	if key == upper {
		envKey := config.EnvConfigKeyPrefix + upper
		if _, envExists, _ := s.deps.DB.GetConfig(ctx, envKey); envExists {
			_ = s.deps.DB.SetConfig(ctx, envKey, val)
		}
	}
	// 配置写回后按需热更新 Phase 2 NeoLex v2 词表与三层过滤规则组，并同步刷新通知渠道等运行态驱动
	if strings.EqualFold(key, "Directories") {
		s.invalidateLocalStorageUsageCache()
		s.invalidateLibraryRecommendCache()
	}
	s.reloadPhase2OnConfigChange(ctx, key)
	s.invokeOnConfigSaved(ctx, key)
	// 兼容旧版前端仍写入 SetupWizard 的场景：同步持久化 SetupWizardState，杜绝新设备反复弹出向导
	if key == "SetupWizard" && !isExplicitSetupIncomplete(val) {
		_ = s.deps.DB.SetConfig(ctx, "SetupWizardState", map[string]any{
			"completed":    true,
			"skipped":      false,
			"version":      2,
			"legacy_sync":  true,
			"completed_at": time.Now().UTC().Format(time.RFC3339),
		})
	}
	if s.deps.Bus != nil {
		s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{"key": key})
	}
	if s.deps.Logs != nil {
		attrs := []any{
			"key", key,
			"actor", actorFromContext(ctx),
		}
		if arr, ok := val.([]any); ok {
			attrs = append(attrs, "item_count", len(arr))
		}
		s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "已保存系统配置", attrs...)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func validateRenameFormatTemplate(rawTpl string, isTV bool) string {
	trimmed := strings.TrimSpace(rawTpl)
	if trimmed == "" {
		return ""
	}
	s1 := 1
	e1 := 1
	mtype := domain.MediaTypeMovie
	orgStr := "Fight.Club.1999.1080p.BluRay.x265-WiKi.mkv"
	if isTV {
		mtype = domain.MediaTypeTV
		orgStr = "Fight.Club.S01E01.1999.1080p.BluRay.x265-WiKi.mkv"
	}
	samplePM := &domain.ParsedMedia{
		OrgString:      orgStr,
		Title:          "Fight Club",
		ENName:         "Fight Club",
		Year:           "1999",
		Type:           mtype,
		ResourcePix:    "1080p",
		ResourceType:   "BluRay",
		VideoEncode:    "H.265",
		VideoBit:       "10bit",
		AudioEncode:    "TrueHD",
		AudioChannels:  "7.1",
		ResourceEffect: "DV",
		WebSource:      "NF",
		ResourceTeam:   "WiKi",
		Part:           "part1",
	}
	sampleMedia := &domain.MediaInfo{
		Title:         "Fight Club",
		EnTitle:       "Fight Club",
		OriginalTitle: "Fight Club",
		Year:          "1999",
		TMDBID:        550,
		IMDBID:        "tt0137523",
		Type:          mtype,
	}
	if isTV {
		samplePM.BeginSeason = &s1
		samplePM.BeginEpisode = &e1
		samplePM.TotalEpisode = 12
		samplePM.SeasonEpisode = "S01E01"
		sampleMedia.Season = &s1
	}
	ctxMap := metainfo.BuildRenameContext(samplePM, sampleMedia, ".mkv")
	if _, err := metainfo.RenderRenamePath(trimmed, ctxMap, ""); err != nil {
		return fmt.Sprintf("重命名模板语法无效: %v", err)
	}
	return ""
}

func (s *Server) validateSystemSettingValue(ctx context.Context, key string, rawBody []byte, jsonParsed bool, val any) (int, string) {
	if errMsg := validateSubscribeAutofillSetting(key, val); errMsg != "" {
		return http.StatusUnprocessableEntity, errMsg
	}
	upperKey := normalizeSettingKey(key)
	if val == nil {
		switch upperKey {
		case "DIRECTORIES", "DOWNLOADERS", "MEDIASERVERS", "STORAGES", "NOTIFICATIONS":
			return http.StatusBadRequest, key + " 不能为 null，必须是 JSON 对象数组（清空请显式传入 []）"
		case "CUSTOMFILTERRULES":
			// 清空 CustomFilterRules（传 null）同样需要校验规则组反向引用，禁止孤儿引用破坏运行态过滤
			if conflictMsg := s.checkCustomFilterRuleReferences(ctx, nil); conflictMsg != "" {
				return http.StatusConflict, conflictMsg
			}
		}
		return 0, ""
	}

	switch upperKey {
	case "DIRECTORIES", "DOWNLOADERS", "MEDIASERVERS", "STORAGES", "NOTIFICATIONS":
		if !jsonParsed {
			return http.StatusBadRequest, key + " 必须是合法的 JSON 数组"
		}
		arr, ok := val.([]any)
		if !ok {
			return http.StatusBadRequest, key + " 必须是 JSON 数组格式"
		}
		for idx, item := range arr {
			if _, ok := item.(map[string]any); !ok {
				return http.StatusBadRequest, fmt.Sprintf("%s 第 %d 项必须是对象", key, idx+1)
			}
		}
	case "STRUCTUREDFILTERPROFILES":
		if !jsonParsed {
			return http.StatusBadRequest, "StructuredFilterProfiles 必须是合法的 JSON 数组"
		}
		arr, ok := val.([]any)
		if !ok {
			return http.StatusBadRequest, "StructuredFilterProfiles 必须是 JSON 数组格式"
		}
		for idx, item := range arr {
			if _, ok := item.(map[string]any); !ok {
				return http.StatusBadRequest, fmt.Sprintf("StructuredFilterProfiles 第 %d 项必须是对象", idx+1)
			}
		}
		var profiles []domain.StructuredFilterProfile
		if err := json.Unmarshal(rawBody, &profiles); err != nil {
			return http.StatusBadRequest, fmt.Sprintf("StructuredFilterProfiles 字段结构无效: %v", err)
		}
		var knownCustomRules []domain.CustomFilterRule
		if s != nil && s.deps.DB != nil {
			knownCustomRules = LoadCustomFilterRules(ctx, s.deps.DB)
		} else if s != nil && s.deps.FilterEngine != nil {
			knownCustomRules = s.deps.FilterEngine.ListCustomRules()
		}
		if err := filter.ValidateStructuredFilterProfilesWithCustomRules(profiles, knownCustomRules); err != nil {
			return http.StatusBadRequest, err.Error()
		}
	case "CUSTOMFILTERRULES":
		if !jsonParsed {
			return http.StatusBadRequest, "CustomFilterRules 必须是合法的 JSON 数组"
		}
		arr, ok := val.([]any)
		if !ok {
			return http.StatusBadRequest, "CustomFilterRules 必须是 JSON 数组格式"
		}
		for idx, item := range arr {
			if _, ok := item.(map[string]any); !ok {
				return http.StatusBadRequest, fmt.Sprintf("CustomFilterRules 第 %d 项必须是对象", idx+1)
			}
		}
		var rules []domain.CustomFilterRule
		if err := json.Unmarshal(rawBody, &rules); err != nil {
			return http.StatusBadRequest, fmt.Sprintf("CustomFilterRules 字段结构无效: %v", err)
		}
		if err := filter.ValidateCustomFilterRules(rules); err != nil {
			return http.StatusBadRequest, err.Error()
		}
		if conflictMsg := s.checkCustomFilterRuleReferences(ctx, rules); conflictMsg != "" {
			return http.StatusConflict, conflictMsg
		}
	case "SEARCHFILTERRULEGROUPS", "SUBSCRIBEFILTERRULEGROUPS", "BESTVERSIONFILTERRULEGROUPS":
		if !jsonParsed {
			return http.StatusBadRequest, key + " 必须是合法的 JSON 字符串数组"
		}
		arr, ok := val.([]any)
		if !ok {
			return http.StatusBadRequest, key + " 必须是字符串数组 ([]string)"
		}
		names := make([]string, 0, len(arr))
		for idx, item := range arr {
			str, ok := item.(string)
			if !ok {
				return http.StatusBadRequest, fmt.Sprintf("%s 第 %d 项必须是字符串", key, idx+1)
			}
			names = append(names, str)
		}
		if err := filter.ValidateScenarioFilterRuleGroups(key, names, LoadStructuredFilterProfiles(ctx, s.deps.DB)); err != nil {
			return http.StatusBadRequest, err.Error()
		}
	case "MOVIE_RENAME_FORMAT", "TV_RENAME_FORMAT":
		tplStr, ok := val.(string)
		if !ok {
			return http.StatusBadRequest, key + " 必须是字符串类型"
		}
		if errMsg := validateRenameFormatTemplate(tplStr, upperKey == "TV_RENAME_FORMAT"); errMsg != "" {
			return http.StatusBadRequest, errMsg
		}
	}
	return 0, ""
}

// checkCustomFilterRuleReferences 检查新提交的 CustomFilterRules 是否删除了仍被 StructuredFilterProfiles 引用的规则 ID。
func (s *Server) checkCustomFilterRuleReferences(ctx context.Context, nextRules []domain.CustomFilterRule) string {
	if s == nil {
		return ""
	}
	var profiles []domain.StructuredFilterProfile
	if s.deps.DB != nil {
		profiles = LoadStructuredFilterProfiles(ctx, s.deps.DB)
	} else if s.deps.FilterEngine != nil {
		profiles = s.deps.FilterEngine.ListProfiles()
	}
	if len(profiles) == 0 {
		return ""
	}
	nextIDs := make(map[string]bool, len(nextRules))
	for _, r := range nextRules {
		if id := strings.TrimSpace(r.ID); id != "" {
			nextIDs[id] = true
		}
	}
	for _, prof := range profiles {
		for _, rid := range prof.L1.IncludeRuleIDs {
			if id := strings.TrimSpace(rid); id != "" && !nextIDs[id] {
				return fmt.Sprintf("自定义规则 %q 仍被过滤规则组 %q (L1 必含规则) 引用，请先解除引用后再删除", id, prof.Name)
			}
		}
		for _, rid := range prof.L1.ExcludeRuleIDs {
			if id := strings.TrimSpace(rid); id != "" && !nextIDs[id] {
				return fmt.Sprintf("自定义规则 %q 仍被过滤规则组 %q (L1 排除规则) 引用，请先解除引用后再删除", id, prof.Name)
			}
		}
		for _, tier := range prof.L2Tiers {
			for _, rid := range tier.CustomRuleIDs {
				if id := strings.TrimSpace(rid); id != "" && !nextIDs[id] {
					return fmt.Sprintf("自定义规则 %q 仍被过滤规则组 %q (L2 档位 %q) 引用，请先解除引用后再删除", id, prof.Name, tier.Name)
				}
			}
		}
		for _, w := range prof.L3Weights {
			if id := strings.TrimSpace(w.RuleID); id != "" && !nextIDs[id] {
				return fmt.Sprintf("自定义规则 %q 仍被过滤规则组 %q (L3 加权项 %q) 引用，请先解除引用后再删除", id, prof.Name, w.Label)
			}
		}
	}
	return ""
}

func validateSubscribeAutofillSetting(key string, val any) string {
	if val == nil {
		return ""
	}
	switch normalizeSettingKey(key) {
	case "SUBSCRIBEDOWNLOADBACKFILL":
		arr, ok := val.([]any)
		if !ok {
			return "订阅下载回填配置必须是字段列表"
		}
		for _, item := range arr {
			s, ok := item.(string)
			if !ok || !chain.IsValidSubscribeBackfillField(s) {
				return fmt.Sprintf("订阅下载回填包含不支持的字段：%v", item)
			}
		}
	case "SUBSCRIBECATEGORYRULES":
		arr, ok := val.([]any)
		if !ok {
			return "分类订阅规则必须是列表格式"
		}
		for idx, item := range arr {
			m, ok := item.(map[string]any)
			if !ok {
				return fmt.Sprintf("分类订阅规则第 %d 条必须是对象", idx+1)
			}
			for _, pair := range [][2]string{{"include", "包含"}, {"exclude", "排除"}} {
				if raw, exists := m[pair[0]]; exists && raw != nil {
					if pattern, ok := raw.(string); ok && strings.TrimSpace(pattern) != "" {
						if _, err := regexp.Compile(pattern); err != nil {
							return fmt.Sprintf("分类订阅规则第 %d 条「%s」正则语法无效：%v", idx+1, pair[1], err)
						}
					}
				}
			}
		}
	}
	return ""
}

func (s *Server) reloadPhase2OnConfigChange(ctx context.Context, key string) {
	switch key {
	case "StructuredFilterProfiles":
		if s.deps.FilterEngine != nil {
			s.deps.FilterEngine.SetProfiles(LoadStructuredFilterProfiles(ctx, s.deps.DB))
		}
	case "SearchFilterRuleGroups", "SubscribeFilterRuleGroups", "BestVersionFilterRuleGroups":
		if s.deps.FilterEngine != nil {
			SyncAllSceneFilterRuleGroups(ctx, s.deps.DB, s.deps.FilterEngine)
		}
	case "CustomFilterRules":
		if s.deps.FilterEngine != nil {
			s.deps.FilterEngine.SetCustomRules(LoadCustomFilterRules(ctx, s.deps.DB))
		}
	case "CustomIdentifiers", "CustomReleaseGroups", "ContentVariantRules", "EpisodeFormatRules", "WordsSyncSources", "Customization", "CustomizationMarkers":
		if s.deps.LexEngine != nil {
			s.deps.LexEngine.UpdateOptions(LoadNeoLexOptions(ctx, s.deps.DB))
		}
	case "Storages", "U115StrmConfig", cloud115CredsConfigKey, cloud139CredsConfigKey,
		"U115_QPS_LIMIT", "Env:U115_QPS_LIMIT",
		"U115_DOWNURL_QPS", "Env:U115_DOWNURL_QPS",
		"U115_AUTH_MODE", "Env:U115_AUTH_MODE":
		if key == "Storages" {
			BackfillCloud115CredentialsToStorages(ctx, s.deps.DB)
			BackfillCloud139CredentialsToStorages(ctx, s.deps.DB)
		}
		if s.deps.Cloud115 != nil {
			LoadCloud115CredentialsFromDB(ctx, s.deps.DB, s.deps.Cloud115)
		}
		if s.deps.Cloud139 != nil {
			LoadCloud139CredentialsFromDB(ctx, s.deps.DB, s.deps.Cloud139)
		}
	case Cloud115UploadPolicyConfigKey:
		if s.deps.TransferChain != nil {
			s.deps.TransferChain.SetUploadPolicy(LoadCloud115UploadPolicy(ctx, s.deps.DB))
		}
	case SchedulerDisabledJobsConfigKey:
		if s.deps.Scheduler != nil {
			disabled := LoadDisabledSchedulerJobs(ctx, s.deps.DB)
			for _, job := range s.deps.Scheduler.List() {
				if disabled[job.ID] && job.Enabled {
					s.deps.Scheduler.SetJobEnabled(job.ID, false)
				} else if !disabled[job.ID] && !job.Enabled {
					s.deps.Scheduler.SetJobEnabled(job.ID, true)
				}
			}
		}
	}
}

// ==================== NeoLog v2 全部端点 ====================

func (s *Server) handleLegacyLogging(w http.ResponseWriter, r *http.Request) {
	scope := strings.TrimSpace(r.URL.Query().Get("logfile"))
	if scope == "" || strings.EqualFold(scope, "moviepilot.log") {
		scope = domain.ScopeAll
	}
	normScope, err := logging.NormalizeScope(scope)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit := parseIntQuery(r, "length", 200)
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_ = s.deps.Logs.WritePlainTextLog(w, normScope, limit)
}

func (s *Server) handleLoggingScopes(w http.ResponseWriter, _ *http.Request) {
	scopes := s.deps.Logs.ScopesStatus()
	totalSize, quotaMB, _ := s.deps.Logs.DiskUsage()
	writeJSON(w, http.StatusOK, map[string]any{
		"success":        true,
		"scopes":         scopes,
		"data":           scopes,
		"total_size":     totalSize,
		"total_quota_mb": quotaMB,
	})
}

func parseLogQueryParams(r *http.Request) domain.LogQueryParams {
	q := r.URL.Query()
	scope := q.Get("scope")
	if scope == "" {
		scope = domain.ScopeAll
	}
	keyword := q.Get("keyword")
	if keyword == "" {
		keyword = q.Get("q")
	}
	subID := q.Get("sub_id")
	if subID == "" {
		subID = q.Get("subscribe_id")
	}
	wfID := q.Get("wf_id")
	if wfID == "" {
		wfID = q.Get("workflow_id")
	}
	beforeSeq := parseInt64Query(r, "before_seq", 0)
	if beforeSeq == 0 {
		beforeSeq = parseInt64Query(r, "before_cursor", 0)
	}
	return domain.LogQueryParams{
		Scope:      scope,
		Level:      q.Get("level"),
		Keyword:    keyword,
		TraceID:    q.Get("trace_id"),
		Site:       q.Get("site"),
		SubID:      subID,
		WorkflowID: wfID,
		TransferID: q.Get("transfer_id"),
		PickCode:   q.Get("pick_code"),
		BeforeSeq:  beforeSeq,
		AfterSeq:   parseInt64Query(r, "after_seq", 0),
		Limit:      parseIntQuery(r, "limit", 200),
	}
}

func (s *Server) handleLoggingQuery(w http.ResponseWriter, r *http.Request) {
	params := parseLogQueryParams(r)
	beforeTsMs := parseInt64Query(r, "before_ts_ms", 0)
	var (
		res logging.QueryResult
		err error
	)
	if beforeTsMs > 0 {
		res, err = s.deps.Logs.QueryWithCursor(logging.QueryOptions{
			LogQueryParams: params,
			BeforeTsMs:     beforeTsMs,
		})
	} else {
		res, err = s.deps.Logs.Query(params)
	}
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":           true,
		"scope":             res.Scope,
		"items":             res.Items,
		"has_more":          res.HasMore,
		"next_cursor":       res.NextCursor,
		"next_cursor_ts_ms": res.NextCursorTsMs,
		"data":              res,
	})
}

// handleLoggingStream 实现 Fetch-SSE 事件驱动批量日志流：
// - 支持 query after_seq 与 Header Last-Event-ID 断点续传
// - 按 100ms 或 50 条合批输出 event: batch / id: <seq> / data: [...]
// - 空闲 15 秒发送 : keepalive 心跳保活
func (s *Server) handleLoggingStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeDetailError(w, http.StatusInternalServerError, "当前响应不支持 SSE 流式刷新")
		return
	}

	params := parseLogQueryParams(r)
	normScope, err := logging.NormalizeScope(params.Scope)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	params.Scope = normScope

	afterSeq := params.AfterSeq
	if afterSeq <= 0 {
		if rawLastID := strings.TrimSpace(r.Header.Get("Last-Event-ID")); rawLastID != "" {
			if n, err := strconv.ParseInt(rawLastID, 10, 64); err == nil && n > 0 {
				afterSeq = n
			}
		}
	}
	initialLimit := parseIntQuery(r, "initial_limit", 100)
	if initialLimit < 0 || initialLimit > 1000 {
		initialLimit = 100
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	// 先注册订阅再补发历史初始记录，确保建连瞬间零丢日志
	subCh, unsub := s.deps.Logs.Subscribe(normScope, func(rec domain.LogRecord) bool {
		return logging.MatchRecord(rec, params)
	})
	defer unsub()

	lastSentSeq := afterSeq
	emitBatch := func(items []domain.LogRecord) bool {
		if len(items) == 0 {
			return true
		}
		maxSeq := lastSentSeq
		for _, it := range items {
			if it.Seq > maxSeq {
				maxSeq = it.Seq
			}
		}
		payload, err := json.Marshal(items)
		if err != nil {
			return true
		}
		lastSentSeq = maxSeq
		if _, err := fmt.Fprintf(w, "event: batch\nid: %d\ndata: %s\n\n", maxSeq, payload); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	initialItems, _ := s.deps.Logs.StreamInitial(params, afterSeq, initialLimit)
	if len(initialItems) > 0 {
		if !emitBatch(initialItems) {
			return
		}
	} else {
		_, _ = fmt.Fprint(w, ": connected\n\n")
		flusher.Flush()
	}

	ctx := r.Context()
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	batchTicker := time.NewTicker(100 * time.Millisecond)
	defer batchTicker.Stop()

	var pending []domain.LogRecord
	for {
		select {
		case <-ctx.Done():
			return
		case rec, open := <-subCh:
			if !open {
				return
			}
			if rec.Seq > lastSentSeq {
				pending = append(pending, rec)
				if len(pending) >= 50 {
					if !emitBatch(pending) {
						return
					}
					pending = pending[:0]
				}
			}
		case <-batchTicker.C:
			if len(pending) > 0 {
				if !emitBatch(pending) {
					return
				}
				pending = pending[:0]
			}
		case <-keepalive.C:
			if len(pending) > 0 {
				if !emitBatch(pending) {
					return
				}
				pending = pending[:0]
				continue
			}
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

const (
	maxLoggingLevelTTLSeconds int64 = 30 * 24 * 3600 // 最长临时覆盖 30 天，防 time.Duration 乘法溢出
	maxLoggingLevelTTLMinutes int64 = 30 * 24 * 60
)

func (s *Server) handleLoggingSetLevel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Scope      string `json:"scope"`
		Level      string `json:"level"`
		TTLMinutes int64  `json:"ttl_minutes,omitempty"`
		TTLSeconds int64  `json:"ttl_seconds,omitempty"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "请求体无效")
		return
	}
	if req.TTLMinutes < 0 || req.TTLSeconds < 0 {
		writeDetailError(w, http.StatusBadRequest, "日志级别有效时长不能为负数")
		return
	}
	if req.TTLSeconds > maxLoggingLevelTTLSeconds {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("ttl_seconds 超出允许上限（最大 %d 秒）", maxLoggingLevelTTLSeconds))
		return
	}
	if req.TTLMinutes > maxLoggingLevelTTLMinutes {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("ttl_minutes 超出允许上限（最大 %d 分钟）", maxLoggingLevelTTLMinutes))
		return
	}
	var ttl time.Duration
	if req.TTLSeconds > 0 {
		ttl = time.Duration(req.TTLSeconds) * time.Second
	} else if req.TTLMinutes > 0 {
		ttl = time.Duration(req.TTLMinutes) * time.Minute
	}
	ov, err := s.deps.Logs.SetScopeLevel(req.Scope, req.Level, ttl)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "日志级别已动态生效",
		Data:    ov,
	})
}

func (s *Server) handleLoggingClear(w http.ResponseWriter, r *http.Request) {
	if s.deps.Logs == nil {
		writeDetailError(w, http.StatusInternalServerError, "日志服务未初始化")
		return
	}
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	if scope == "" && r.Body != nil {
		bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
		if err != nil {
			writeDetailError(w, http.StatusBadRequest, "读取请求体失败")
			return
		}
		if len(strings.TrimSpace(string(bodyBytes))) > 0 {
			var req struct {
				Scope string `json:"scope"`
			}
			if err := json.Unmarshal(bodyBytes, &req); err != nil {
				writeDetailError(w, http.StatusBadRequest, "请求体无效")
				return
			}
			scope = strings.TrimSpace(req.Scope)
		}
	}
	if scope == "" {
		scope = domain.ScopeAll
	}
	normScope, err := logging.NormalizeScope(scope)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	cleared, err := s.deps.Logs.ClearScope(normScope)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, fmt.Sprintf("清空日志失败: %v", err))
		return
	}
	msg := "已清空全部日志"
	if normScope != domain.ScopeAll {
		msg = fmt.Sprintf("已清空 %s 板块日志", normScope)
	}
	if cleared > 0 {
		msg = fmt.Sprintf("%s（清理 %d 条）", msg, cleared)
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: msg,
		Data: map[string]any{
			"scope":   normScope,
			"cleared": cleared,
		},
	})
}

func (s *Server) handleLoggingAck(w http.ResponseWriter, r *http.Request) {
	if s.deps.Logs == nil {
		writeDetailError(w, http.StatusInternalServerError, "日志服务未初始化")
		return
	}
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	if scope == "" && r.Body != nil {
		bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
		if err != nil {
			writeDetailError(w, http.StatusBadRequest, "读取请求体失败")
			return
		}
		if len(strings.TrimSpace(string(bodyBytes))) > 0 {
			var req struct {
				Scope string `json:"scope"`
			}
			if err := json.Unmarshal(bodyBytes, &req); err != nil {
				writeDetailError(w, http.StatusBadRequest, "请求体无效")
				return
			}
			scope = strings.TrimSpace(req.Scope)
		}
	}
	if scope == "" {
		scope = domain.ScopeAll
	}
	normScope, err := logging.NormalizeScope(scope)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	ackMs, err := s.deps.Logs.AckScope(normScope)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, fmt.Sprintf("确认日志失败: %v", err))
		return
	}
	msg := "已将全部板块异常标为已读（历史日志已保留）"
	if normScope != domain.ScopeAll {
		msg = fmt.Sprintf("已将 %s 板块异常标为已读（历史日志已保留）", normScope)
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: msg,
		Data: map[string]any{
			"scope":        normScope,
			"ack_until_ms": ackMs,
		},
	})
}

func (s *Server) handleLoggingTrace(w http.ResponseWriter, r *http.Request) {
	traceID := strings.TrimSpace(r.PathValue("trace_id"))
	if traceID == "" {
		writeDetailError(w, http.StatusBadRequest, "缺少 trace_id")
		return
	}
	limit := parseIntQuery(r, "limit", 500)
	items := s.deps.Logs.QueryByTraceID(traceID, limit)
	if items == nil {
		items = []domain.LogRecord{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"trace_id": traceID,
		"items":    items,
		"count":    len(items),
		"data":     items,
	})
}

func sanitizeLogDownloadFilename(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		switch {
		case r < 0x20 || r == 0x7f,
			r == '"', r == '\'', r == ';', r == '/', r == '\\',
			r == ':', r == '*', r == '?', r == '<', r == '>', r == '|':
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), " .")
	if out == "" {
		return domain.ScopeAll
	}
	return out
}

func (s *Server) handleLoggingDownload(w http.ResponseWriter, r *http.Request) {
	if s.deps.Logs == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "日志管理器未初始化")
		return
	}
	rawTarget := strings.TrimSpace(r.PathValue("target"))
	if rawTarget == "" {
		rawTarget = domain.ScopeAll
	}
	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	lowerTarget := strings.ToLower(rawTarget)
	target := rawTarget
	// 兼容 /system/logging/download/all.log 或 *.txt 直下纯文本日志（避免返回 ZIP 二进制）
	if strings.HasSuffix(lowerTarget, ".log") {
		target = strings.TrimSuffix(rawTarget, rawTarget[len(rawTarget)-4:])
		if format == "" {
			format = "log"
		}
	} else if strings.HasSuffix(lowerTarget, ".txt") {
		target = strings.TrimSuffix(rawTarget, rawTarget[len(rawTarget)-4:])
		if format == "" {
			format = "txt"
		}
	} else if strings.HasSuffix(lowerTarget, ".zip") {
		target = strings.TrimSuffix(rawTarget, rawTarget[len(rawTarget)-4:])
		if format == "" {
			format = "zip"
		}
	}
	if strings.TrimSpace(target) == "" {
		target = domain.ScopeAll
	}
	safeName := sanitizeLogDownloadFilename(target)
	if format == "log" || format == "txt" {
		plainScope := target
		if strings.EqualFold(plainScope, "moviepilot") {
			plainScope = domain.ScopeAll
		}
		normScope, err := logging.NormalizeScope(plainScope)
		if err != nil {
			writeDetailError(w, http.StatusBadRequest, err.Error())
			return
		}
		// BUG-261: 先构建到内存缓冲区（上限 2000 行），可预见导出错误在写响应头前返回 500；
		// 写出响应时携带精确 Content-Length 并严格检查 writer 错误，绝不静默丢弃。
		var buf bytes.Buffer
		if err := s.deps.Logs.WritePlainTextLog(&buf, normScope, 2000); err != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(r.Context(), "构建纯文本日志导出失败",
				"scope", normScope,
				"format", format,
				"error", err.Error(),
			)
			writeDetailError(w, http.StatusInternalServerError, "导出纯文本日志失败")
			return
		}
		data := buf.Bytes()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": safeName + ".log"}))
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		written, writeErr := w.Write(data)
		if writeErr != nil || written != len(data) {
			s.logDownloadWriteErrors.Add(1)
			errMsg := "短写截断"
			if writeErr != nil {
				errMsg = writeErr.Error()
			}
			recordResponseErrorDetail(w, "日志下载写出失败: "+errMsg)
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(r.Context(), "纯文本日志下载写出失败",
				"scope", normScope,
				"format", format,
				"written_bytes", written,
				"expected_bytes", len(data),
				"error", errMsg,
			)
		}
		return
	}
	normZipScope, err := s.deps.Logs.ResolveDiagnosticScope(target)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	// BUG-261: 诊断 ZIP 先构建至临时文件，打包阶段任何错误均在写响应头前返回 HTTP 500；
	// 写出阶段附带精确 Content-Length 防止代理误判截断流为完整 200，并记录 writer 错误。
	tmpFile, err := os.CreateTemp("", "mp-neo-logs-*.zip")
	if err != nil {
		s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(r.Context(), "创建诊断日志临时包失败",
			"scope", normZipScope,
			"error", err.Error(),
		)
		writeDetailError(w, http.StatusInternalServerError, "构建诊断日志包失败")
		return
	}
	tmpPath := tmpFile.Name()
	defer func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}()
	if err := s.deps.Logs.WriteDiagnosticZip(tmpFile, normZipScope); err != nil {
		s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(r.Context(), "生成诊断日志 ZIP 失败",
			"scope", normZipScope,
			"error", err.Error(),
		)
		writeDetailError(w, http.StatusInternalServerError, "生成诊断日志包失败")
		return
	}
	fi, statErr := tmpFile.Stat()
	if statErr != nil {
		writeDetailError(w, http.StatusInternalServerError, "读取诊断日志包元数据失败")
		return
	}
	if _, seekErr := tmpFile.Seek(0, io.SeekStart); seekErr != nil {
		writeDetailError(w, http.StatusInternalServerError, "定位诊断日志包失败")
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": "mp-neo-logs-" + safeName + ".zip"}))
	w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	w.WriteHeader(http.StatusOK)
	written, copyErr := io.Copy(w, tmpFile)
	if copyErr != nil || written != fi.Size() {
		s.logDownloadWriteErrors.Add(1)
		errMsg := "短写截断"
		if copyErr != nil {
			errMsg = copyErr.Error()
		}
		recordResponseErrorDetail(w, "诊断日志包下载写出失败: "+errMsg)
		s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(r.Context(), "诊断日志包下载写出失败",
			"scope", normZipScope,
			"format", "zip",
			"written_bytes", written,
			"expected_bytes", fi.Size(),
			"error", errMsg,
		)
	}
}

func parseIntQuery(r *http.Request, key string, def int) int {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return n
}

func parseInt64Query(r *http.Request, key string, def int64) int64 {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return def
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return def
	}
	return n
}

func (s *Server) handleRunScheduler(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	jobID := strings.TrimSpace(r.URL.Query().Get("jobid"))
	if jobID == "" {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "缺少 jobid 参数"})
		return
	}
	if s.deps.Scheduler == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "调度器未启用"})
		return
	}
	if err := s.deps.Scheduler.TriggerAsync(jobID); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(ctx, "手动触发定时任务失败",
				"job_id", jobID,
				"actor", actorFromContext(ctx),
				"error", err.Error(),
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "已手动触发定时任务",
			"job_id", jobID,
			"actor", actorFromContext(ctx),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "后台任务已触发执行"})
}

// SchedulerDisabledJobsConfigKey 持久化保存由管理员显式暂停定时调度的任务 ID 集合（零冗余业务开关，直接作用于调度器）。
const SchedulerDisabledJobsConfigKey = "SchedulerDisabledJobs"

// LoadDisabledSchedulerJobs 从 systemconfig 读取持久化的已暂停定时任务 ID 集合。
func LoadDisabledSchedulerJobs(ctx context.Context, database *db.DB) map[string]bool {
	out := make(map[string]bool)
	if database == nil {
		return out
	}
	if ctx == nil {
		ctx = context.Background()
	}
	raw, ok, err := database.GetConfig(ctx, SchedulerDisabledJobsConfigKey)
	if err != nil || !ok || raw == nil {
		return out
	}
	switch v := raw.(type) {
	case []string:
		for _, id := range v {
			if s := strings.TrimSpace(id); s != "" {
				out[s] = true
			}
		}
	case []any:
		for _, it := range v {
			if s := strings.TrimSpace(fmt.Sprint(it)); s != "" && s != "<nil>" {
				out[s] = true
			}
		}
	case map[string]any:
		for k, val := range v {
			if b, ok := coerceFlexBool(val); ok && b {
				if s := strings.TrimSpace(k); s != "" {
					out[s] = true
				}
			}
		}
	}
	return out
}

// SetSchedulerJobDisabled 持久化更新指定任务的暂停状态。
func SetSchedulerJobDisabled(ctx context.Context, database *db.DB, jobID string, disabled bool) error {
	if database == nil {
		return nil
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return nil
	}
	set := LoadDisabledSchedulerJobs(ctx, database)
	if disabled {
		set[jobID] = true
	} else {
		delete(set, jobID)
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return database.SetConfig(ctx, SchedulerDisabledJobsConfigKey, ids)
}

func (s *Server) handleSetSchedulerJobEnabled(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	jobID := strings.TrimSpace(r.PathValue("job_id"))
	if jobID == "" {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "缺少 job_id 参数"})
		return
	}
	if s.deps.Scheduler == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "调度器未启用"})
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "请求参数无效")
		return
	}
	if ok := s.deps.Scheduler.SetJobEnabled(jobID, req.Enabled); !ok {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "定时任务不存在或不支持自动调度"})
		return
	}
	if s.deps.DB != nil {
		if err := SetSchedulerJobDisabled(ctx, s.deps.DB, jobID, !req.Enabled); err != nil {
			writeDetailError(w, http.StatusInternalServerError, "持久化定时任务状态失败")
			return
		}
	}
	if s.deps.Bus != nil {
		s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{"key": SchedulerDisabledJobsConfigKey})
	}
	actionText := "已启用定时任务自动调度"
	if !req.Enabled {
		actionText = "已暂停定时任务自动调度（仍支持手动触发）"
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, actionText,
			"job_id", jobID,
			"enabled", req.Enabled,
			"actor", actorFromContext(ctx),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: actionText,
		Data: map[string]any{
			"job_id":  jobID,
			"enabled": req.Enabled,
		},
	})
}

func resolveRuleTestPromo(freePercent float64) (dlFactor float64, freeleechLabel string) {
	if freePercent < 0 {
		freePercent = 0
	}
	if freePercent > 100 {
		freePercent = 100
	}
	switch {
	case freePercent >= 100:
		return 0.0, "免费"
	case freePercent > 0:
		dlFactor = (100.0 - freePercent) / 100.0
		return dlFactor, fmt.Sprintf("%.0f%%", 100.0-freePercent)
	default:
		return 1.0, "普通"
	}
}

func (s *Server) handleRuleTest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	title := strings.TrimSpace(r.URL.Query().Get("title"))
	subtitle := strings.TrimSpace(r.URL.Query().Get("subtitle"))
	profileName := strings.TrimSpace(r.URL.Query().Get("rulegroup_name"))
	if profileName == "" {
		profileName = strings.TrimSpace(r.URL.Query().Get("profile"))
	}
	if title == "" {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "请输入测试标题"})
		return
	}
	seeders := 10
	if rawSeeders := strings.TrimSpace(r.URL.Query().Get("seeders")); rawSeeders != "" {
		n, err := strconv.Atoi(rawSeeders)
		if err != nil || n < 0 {
			writeDetailError(w, http.StatusBadRequest, "seeders 必须是非负整数")
			return
		}
		seeders = n
	}
	dlFactor, freeleechLabel := 1.0, "普通"
	if rawFree := strings.TrimSpace(r.URL.Query().Get("free_percent")); rawFree != "" {
		fp, err := strconv.ParseFloat(rawFree, 64)
		if err != nil || math.IsNaN(fp) || math.IsInf(fp, 0) || fp < 0 || fp > 100 {
			writeDetailError(w, http.StatusBadRequest, "free_percent 必须是 0 到 100 之间的有效数值")
			return
		}
		dlFactor, freeleechLabel = resolveRuleTestPromo(fp)
	}
	var parsed *domain.ParsedMedia
	if s.deps.Recognizer != nil {
		parsed, _ = s.deps.Recognizer.Parse(ctx, title, subtitle, nil, false)
	}
	if parsed == nil {
		parsed = &domain.ParsedMedia{OrgString: title, Subtitle: subtitle, Title: title, Type: domain.MediaTypeUnknown}
	}
	ti := &domain.TorrentInfo{
		Title:                title,
		Description:          subtitle,
		Seeders:              seeders,
		DownloadVolumeFactor: dlFactor,
		Freeleech:            freeleechLabel,
	}
	if s.deps.FilterEngine != nil && profileName != "" {
		if p, ok := s.deps.FilterEngine.GetProfile(profileName); ok {
			if verr := filter.ValidateStructuredFilterProfile(p); verr != nil {
				writeDetailError(w, http.StatusBadRequest, verr.Error())
				return
			}
		}
	}
	var decision *domain.FilterDecision
	var evalErr error
	if s.deps.Filter != nil {
		if ma, ok := s.deps.Filter.(domain.MediaAwareTorrentFilter); ok {
			mediaTypeParam := strings.TrimSpace(r.URL.Query().Get("media_type"))
			categoryParam := strings.TrimSpace(r.URL.Query().Get("category"))
			var mtype domain.MediaType
			if mediaTypeParam != "" {
				mtype = domain.NormalizeMediaType(mediaTypeParam)
				if mtype == domain.MediaTypeUnknown {
					writeDetailError(w, http.StatusBadRequest, "无效的媒体类型参数")
					return
				}
			} else if parsed != nil && parsed.Type != domain.MediaTypeUnknown {
				mtype = parsed.Type
			}
			decision, evalErr = ma.EvaluateForMedia(ctx, profileName, domain.FilterMediaContext{
				MediaType: mtype,
				Category:  categoryParam,
				Scene:     "subscribe",
			}, parsed, ti)
		} else {
			decision, evalErr = s.deps.Filter.Evaluate(ctx, profileName, parsed, ti)
		}
	}
	if evalErr != nil {
		writeDetailError(w, http.StatusBadRequest, evalErr.Error())
		return
	}
	if decision == nil {
		decision = &domain.FilterDecision{Passed: true, TierIndex: 0, TierCount: 1, EncodedPriority: domain.EncodePriority(1, 0, 0)}
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data: map[string]any{
			"matched":      decision.Passed,
			"priority":     decision.EncodedPriority,
			"parsed":       parsed,
			"decision":     decision,
			"filter_trace": decision,
		},
	})
}

func (s *Server) handleRuleTestPK(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		ProfileName   string                          `json:"profile_name"`
		Profile       *domain.StructuredFilterProfile `json:"profile,omitempty"`
		InlineProfile *domain.StructuredFilterProfile `json:"inline_profile,omitempty"`
		Candidates    []struct {
			Title       string  `json:"title"`
			Subtitle    string  `json:"subtitle,omitempty"`
			SizeBytes   int64   `json:"size_bytes,omitempty"`
			Seeders     int     `json:"seeders,omitempty"`
			SiteName    string  `json:"site_name,omitempty"`
			FreePercent float64 `json:"free_percent,omitempty"`
		} `json:"candidates"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "请求体 JSON 格式错误: "+err.Error())
		return
	}
	if len(req.Candidates) == 0 {
		writeDetailError(w, http.StatusBadRequest, "请至少提供一条待对比种子候选")
		return
	}
	if req.Profile == nil && req.InlineProfile != nil {
		req.Profile = req.InlineProfile
	}
	var prof domain.StructuredFilterProfile
	if req.Profile != nil {
		prof = *req.Profile
	} else {
		trimmedName := strings.TrimSpace(req.ProfileName)
		if trimmedName == "" || strings.EqualFold(trimmedName, "default") || trimmedName == "默认" || trimmedName == "默认 4K 洗版" || trimmedName == "默认4K洗版" {
			if s.deps.FilterEngine != nil && trimmedName != "" {
				if p, ok := s.deps.FilterEngine.GetProfile(trimmedName); ok {
					prof = p
				} else {
					prof = filter.DefaultStructuredProfile()
				}
			} else {
				prof = filter.DefaultStructuredProfile()
			}
		} else if s.deps.FilterEngine != nil {
			p, ok := s.deps.FilterEngine.GetProfile(trimmedName)
			if !ok {
				writeDetailError(w, http.StatusBadRequest, "未找到过滤规则组: "+trimmedName)
				return
			}
			prof = p
		} else {
			writeDetailError(w, http.StatusBadRequest, "未找到过滤规则组: "+trimmedName)
			return
		}
	}
	cands := make([]filter.RankedCandidate, 0, len(req.Candidates))
	for i, c := range req.Candidates {
		if c.Seeders < 0 {
			writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("第 %d 条候选的 seeders 不能为负数", i+1))
			return
		}
		if c.SizeBytes < 0 {
			writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("第 %d 条候选的 size_bytes 不能为负数", i+1))
			return
		}
		if math.IsNaN(c.FreePercent) || math.IsInf(c.FreePercent, 0) || c.FreePercent < 0 || c.FreePercent > 100 {
			writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("第 %d 条候选的 free_percent 必须是 0 到 100 之间的有效数值", i+1))
			return
		}
		var pm *domain.ParsedMedia
		if s.deps.Recognizer != nil {
			pm, _ = s.deps.Recognizer.Parse(ctx, c.Title, c.Subtitle, nil, false)
		}
		dlFactor, freeleechLabel := resolveRuleTestPromo(c.FreePercent)
		cands = append(cands, filter.RankedCandidate{
			Index:  i,
			Parsed: pm,
			Torrent: &domain.TorrentInfo{
				Title:                c.Title,
				Description:          c.Subtitle,
				Size:                 c.SizeBytes,
				Seeders:              c.Seeders,
				SiteName:             c.SiteName,
				DownloadVolumeFactor: dlFactor,
				Freeleech:            freeleechLabel,
			},
		})
	}
	var (
		ranked []filter.RankedCandidate
		pkErr  error
	)
	if s.deps.FilterEngine != nil {
		ranked, pkErr = s.deps.FilterEngine.EvaluatePK(prof, cands)
	} else {
		ranked, pkErr = filter.EvaluatePK(prof, cands)
	}
	if pkErr != nil {
		writeDetailError(w, http.StatusBadRequest, pkErr.Error())
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data: map[string]any{
			"profile": prof.Name,
			"results": ranked,
		},
	})
}

func (s *Server) handleTSLMProbe(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		Endpoint    string `json:"endpoint"`
		Token       string `json:"token"`
		BearerToken string `json:"bearer_token"`
	}
	if err := decodeJSONBody(r, &req); err != nil && !errors.Is(err, io.EOF) {
		writeDetailError(w, http.StatusBadRequest, "请求体 JSON 格式无效")
		return
	}
	endpoint := strings.TrimRight(strings.TrimSpace(req.Endpoint), "/")
	token := strings.TrimSpace(req.Token)
	if token == "" {
		token = strings.TrimSpace(req.BearerToken)
	}

	var savedEndpoint, savedToken string
	if s.deps.DB != nil {
		if raw, ok, _ := s.deps.DB.GetConfig(ctx, "ExtModelConfig"); ok {
			if m, ok := raw.(map[string]any); ok {
				if ep, ok := m["endpoint"].(string); ok {
					savedEndpoint = strings.TrimRight(strings.TrimSpace(ep), "/")
				}
				if tok, ok := m["bearer_token"].(string); ok && strings.TrimSpace(tok) != "" {
					savedToken = strings.TrimSpace(tok)
				} else if tok, ok := m["token"].(string); ok && strings.TrimSpace(tok) != "" {
					savedToken = strings.TrimSpace(tok)
				}
			}
		}
	}
	if endpoint == "" {
		endpoint = savedEndpoint
	}
	if endpoint == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": "未配置外置 TSLM Endpoint"})
		return
	}
	if token == "" || isMaskedInputPlaceholder(token) {
		if savedEndpoint != "" && endpoint == savedEndpoint {
			token = savedToken
		} else if isMaskedInputPlaceholder(token) {
			writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": "更改网关地址后请重新输入访问令牌"})
			return
		}
	}
	probeCli := extmodel.NewClient(extmodel.Config{
		Endpoint:    endpoint,
		BearerToken: token,
		Mode:        extmodel.ModeIngestAndFallback,
		Timeout:     5 * time.Second,
	})
	caps, err := probeCli.ProbeCapabilities(ctx)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": "连接外置 TSLM 失败: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":           true,
		"capabilities": caps,
		"model_hash":   caps.ModelHash,
		"version":      caps.Version,
		"protocol":     caps.Protocol,
		"data":         caps,
	})
}

func (s *Server) handleTSLMStatus(w http.ResponseWriter, _ *http.Request) {
	if s.deps.ExtModelClient == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: map[string]any{"enabled": false}})
		return
	}
	cfg := s.deps.ExtModelClient.Config()
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data: map[string]any{
			"enabled":      cfg.Endpoint != "" && cfg.Mode != extmodel.ModeOff,
			"mode":         cfg.Mode,
			"endpoint":     cfg.Endpoint,
			"metrics":      s.deps.ExtModelClient.Metrics(),
			"shadow_diffs": s.deps.ExtModelClient.ShadowDiffs(),
		},
	})
}

// readCategoryRawYAML 统一二级分类配置读取：优先读取实时内存/文件权威源 CategoryMatcher.RawYAML()，为空时回退 DB 与磁盘。
func (s *Server) readCategoryRawYAML(ctx context.Context) (string, metainfo.CategoryConfig) {
	if s.deps.CategoryMatcher != nil {
		raw := s.deps.CategoryMatcher.RawYAML()
		if strings.TrimSpace(raw) != "" {
			return raw, s.deps.CategoryMatcher.Config()
		}
	}
	var rawContent string
	if s.deps.DB != nil {
		if raw, ok, _ := s.deps.DB.GetConfig(ctx, "CategoryYAML"); ok {
			if str, ok := raw.(string); ok && strings.TrimSpace(str) != "" {
				rawContent = str
			}
		}
	}
	if rawContent == "" {
		if b, err := os.ReadFile(s.categoryYAMLPath()); err == nil {
			rawContent = string(b)
		}
	}
	var cfg metainfo.CategoryConfig
	if strings.TrimSpace(rawContent) != "" {
		if parsed, err := metainfo.ParseCategoryYAML(rawContent); err == nil {
			cfg = parsed
		}
	}
	return rawContent, cfg
}

// saveCategoryRawYAML 统一二级分类配置校验与原子保存：保证 CategoryMatcher 内存/文件与 DB systemconfig("CategoryYAML") 100% 同步。
func (s *Server) saveCategoryRawYAML(ctx context.Context, rawContent string) error {
	if _, err := metainfo.ParseCategoryYAML(rawContent); err != nil {
		return err
	}
	var prevYAML string
	if s.deps.CategoryMatcher != nil {
		prevYAML = s.deps.CategoryMatcher.RawYAML()
		if err := s.deps.CategoryMatcher.SaveRawYAML(rawContent); err != nil {
			return err
		}
	}
	if s.deps.DB != nil {
		if err := s.deps.DB.SetConfig(ctx, "CategoryYAML", rawContent); err != nil {
			if s.deps.CategoryMatcher != nil && strings.TrimSpace(prevYAML) != "" {
				_ = s.deps.CategoryMatcher.SaveRawYAML(prevYAML)
			}
			return fmt.Errorf("同步写入数据库失败: %w", err)
		}
	}
	if s.deps.CategoryMatcher == nil {
		if err := os.WriteFile(s.categoryYAMLPath(), []byte(rawContent), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) handleGetCategoryYAML(w http.ResponseWriter, r *http.Request) {
	rawYAML, cfg := s.readCategoryRawYAML(r.Context())
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data: map[string]any{
			"yaml":   rawYAML,
			"config": cfg,
		},
	})
}

func (s *Server) handleSaveCategoryYAML(w http.ResponseWriter, r *http.Request) {
	if s.deps.CategoryMatcher == nil && s.deps.DB == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "二级分类管理器未初始化"})
		return
	}
	var req struct {
		YAML string `json:"yaml"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "二级分类 YAML 请求体格式无效")
		return
	}
	if err := s.saveCategoryRawYAML(r.Context(), req.YAML); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(r.Context(), "保存二级分类 YAML 策略失败",
				"actor", actorFromContext(r.Context()),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusBadRequest, "二级分类 YAML 校验失败: "+err.Error())
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(r.Context(), "已保存二级分类 YAML 策略",
			"bytes", len(req.YAML),
			"actor", actorFromContext(r.Context()),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "二级分类策略已校验并原子保存"})
}

func (s *Server) handleNotificationTest(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req struct {
		Channel     string `json:"channel"`
		MType       string `json:"mtype"`
		Type        string `json:"type"`
		Title       string `json:"title"`
		Text        string `json:"text"`
		RichMessage *bool  `json:"rich_message,omitempty"`
	}
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		rawBody, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			if isMaxBytesExceededErr(readErr) {
				writeDetailError(w, http.StatusRequestEntityTooLarge, "测试通知请求体过大")
				return
			}
			writeDetailError(w, http.StatusBadRequest, "读取测试通知请求体失败")
			return
		}
		if trimmed := bytes.TrimSpace(rawBody); len(trimmed) > 0 {
			dec := json.NewDecoder(bytes.NewReader(trimmed))
			if err := dec.Decode(&req); err != nil {
				writeDetailError(w, http.StatusBadRequest, "测试通知请求体格式无效")
				return
			}
			var extra any
			if err := dec.Decode(&extra); err != io.EOF {
				writeDetailError(w, http.StatusBadRequest, "测试通知请求体格式无效")
				return
			}
		}
	}
	if req.Title == "" {
		req.Title = "MoviePilot-Neo-Go 测试通知"
	}
	if req.Text == "" {
		req.Text = "通知渠道连通性验证正常。"
	}
	if s.deps.Notifier == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "通知分发器未初始化"})
		return
	}
	mtype := strings.TrimSpace(req.MType)
	if mtype == "" {
		mtype = strings.TrimSpace(req.Type)
	}
	msg := domain.NotificationMessage{
		Channel: req.Channel,
		// 未显式指定 mtype 时保持空串用于连通性测试；若显式指定分类则严格按分类过滤且校验实际投递数量
		MType:            mtype,
		Title:            req.Title,
		Text:             req.Text,
		SkipDispatchHook: true,
	}
	if req.RichMessage != nil {
		if *req.RichMessage {
			msg.ForceRich = true
		} else {
			msg.ForcePlain = true
		}
	}
	msgID, delivered, err := s.deps.Notifier.SendWithStats(ctx, msg)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeNotification).WarnContext(ctx, "通知渠道测试发送失败",
				"channel", req.Channel,
				"mtype", mtype,
				"actor", actorFromContext(ctx),
				"error", err.Error(),
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	if delivered == 0 {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeNotification).WarnContext(ctx, "通知渠道测试未匹配任何可发送目标",
				"channel", req.Channel,
				"mtype", mtype,
				"actor", actorFromContext(ctx),
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{
			Success: false,
			Message: "没有匹配的可发送通知渠道（目标渠道未启用或被消息分类开关过滤）",
		})
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeNotification).InfoContext(ctx, "通知渠道测试发送成功",
			"channel", req.Channel,
			"message_id", msgID,
			"delivered", delivered,
			"actor", actorFromContext(ctx),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "测试通知已发送", Data: map[string]any{"message_id": msgID, "delivered": delivered}})
}

func isTrustedPosterCDN(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case host == "image.tmdb.org" || host == "lain.bgm.tv" || host == "s4.anilist.co":
		return true
	}
	for _, suffix := range []string{"doubanio.com", "hdslb.com", "qpic.cn", "gtimg.com", "hitv.com", "mgtv.com", "hunantv.com"} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

func (s *Server) handleSystemImageProxyEntry(w http.ResponseWriter, r *http.Request) {
	imgURL := strings.TrimSpace(r.URL.Query().Get("imgurl"))
	if imgURL == "" {
		imgURL = strings.TrimSpace(r.URL.Query().Get("url"))
	}
	if isTrustedPosterCDN(imgURL) {
		s.serveSystemImageProxy(w, r, true)
		return
	}
	s.RequireResourceAdmin(func(rw http.ResponseWriter, req *http.Request) {
		s.serveSystemImageProxy(rw, req, false)
	})(w, r)
}

var doubanImgShardHostRe = regexp.MustCompile(`^img\d+\.doubanio\.com$`)

// doubanStableCDNHosts 列出与 img9 共享同一回源、在服务端代理下稳定返回原图的豆瓣官方图片 CDN 节点。
var doubanStableCDNHosts = []string{
	"img3.doubanio.com",
	"img1.doubanio.com",
	"img2.doubanio.com",
}

// BuildImageProxyCandidates 为豆瓣多节点图片 CDN 构建优选与容错回退序列：
// - img9.doubanio.com 在非浏览器代理请求下易被上游返回非图片页，优先使用同源稳定节点 img3/img1/img2；
// - 其余 img*.doubanio.com 优先请求原地址，异常或非有效图片时依次回退其余同源节点；
// - 非豆瓣图片域名保持原地址单次请求。
func BuildImageProxyCandidates(rawURL string) []string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return []string{rawURL}
	}
	host := strings.ToLower(u.Hostname())
	if !doubanImgShardHostRe.MatchString(host) {
		return []string{rawURL}
	}
	port := u.Port()
	withHost := func(targetHost string) string {
		cp := *u
		if port != "" {
			cp.Host = targetHost + ":" + port
		} else {
			cp.Host = targetHost
		}
		return cp.String()
	}

	var hostOrder []string
	if host == "img9.doubanio.com" {
		hostOrder = append(hostOrder, doubanStableCDNHosts...)
		hostOrder = append(hostOrder, host)
	} else {
		hostOrder = append(hostOrder, host)
		hostOrder = append(hostOrder, doubanStableCDNHosts...)
	}

	out := make([]string, 0, len(hostOrder))
	seen := make(map[string]struct{}, len(hostOrder))
	for _, h := range hostOrder {
		if _, dup := seen[h]; dup {
			continue
		}
		seen[h] = struct{}{}
		out = append(out, withHost(h))
	}
	return out
}

type cachedImageEntry struct {
	contentType string
	etag        string
	body        []byte
	expiresAt   time.Time
}

var (
	imgProxyPoolMu         sync.RWMutex
	imgProxyPoolTransports = make(map[string]*http.Transport)

	imgMemCacheMu    sync.RWMutex
	imgMemCache      = make(map[string]cachedImageEntry)
	imgMemCacheBytes int64
	imgMemCacheGen   uint64
	imgProxyFetchSF  singleflight.Group
)

const (
	imgMemCacheMaxBytes = 32 * 1024 * 1024 // 32MB 有界海报热缓存
	imgMemCacheMaxItem  = 2 * 1024 * 1024  // 单张 <= 2MB 入热缓存
	imgMemCacheTTL      = 6 * time.Hour
)

func (s *Server) getImageProxyClient(ctx context.Context) *http.Client {
	return s.getImageProxyClientWithPolicy(ctx, false)
}

func (s *Server) getImageProxyClientWithPolicy(ctx context.Context, requireTrustedCDN bool) *http.Client {
	var tr http.RoundTripper
	if s != nil {
		// 优先按当前系统 PROXY_HOST 复用长连接池（仅池化 Transport，CheckRedirect 始终绑定当前 *Server 实例）
		if proxyStr := strings.TrimSpace(s.resolveProxyURL(ctx)); proxyStr != "" {
			imgProxyPoolMu.RLock()
			if existing, ok := imgProxyPoolTransports[proxyStr]; ok && existing != nil {
				tr = existing
			}
			imgProxyPoolMu.RUnlock()
			if tr == nil {
				if pu, err := url.Parse(proxyStr); err == nil && pu.Host != "" {
					candTr := http.DefaultTransport.(*http.Transport).Clone()
					candTr.MaxIdleConnsPerHost = 16
					candTr.IdleConnTimeout = 90 * time.Second
					// 所有经图片代理的出站目标均已通过 ValidateExternalURL 校验，严禁将回环地址放行直连本机
					candTr.Proxy = http.ProxyURL(pu)
					imgProxyPoolMu.Lock()
					if existing, ok := imgProxyPoolTransports[proxyStr]; ok && existing != nil {
						imgProxyPoolMu.Unlock()
						candTr.CloseIdleConnections()
						tr = existing
					} else {
						if len(imgProxyPoolTransports) > 8 {
							for _, oldTr := range imgProxyPoolTransports {
								if oldTr != nil {
									oldTr.CloseIdleConnections()
								}
							}
							clear(imgProxyPoolTransports)
						}
						imgProxyPoolTransports[proxyStr] = candTr
						imgProxyPoolMu.Unlock()
						tr = candTr
					}
				}
			}
		}
		if tr == nil && s.imgProxyClient != nil && s.imgProxyClient.Transport != nil {
			tr = s.imgProxyClient.Transport
		}
	}
	if tr == nil {
		tr = notify.NewSSRFSafeHTTPClient(10*time.Second, false).Transport
	}
	return &http.Client{
		Timeout:   10 * time.Second,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("重定向次数过多")
			}
			if err := notify.ValidateExternalURL(req.Context(), req.URL.String(), false); err != nil {
				return err
			}
			if !s.isAllowedImageProxyDomain(req.Context(), req.URL.String()) {
				return fmt.Errorf("%w: 重定向目标域名不在安全图片白名单中", notify.ErrSSRFBlocked)
			}
			if requireTrustedCDN && !isTrustedPosterCDN(req.URL.String()) {
				return fmt.Errorf("%w: 未鉴权海报代理禁止重定向至非受信任 CDN 域名", notify.ErrSSRFBlocked)
			}
			return nil
		},
	}
}

// isAllowedImageProxyDomain 检查图片代理目标 URL 是否符合 SECURITY_IMAGE_DOMAINS 白名单。
// 未配置（为空）时默认放行（仅受 SSRF 校验保护）；配置非空列表时允许精确域名或子域名匹配，
// 并自动放行当前配置的 TMDB_IMAGE_DOMAIN 以防误拦截媒体海报。
func (s *Server) isAllowedImageProxyDomain(ctx context.Context, rawURL string) bool {
	if s == nil || s.deps.Config == nil {
		return true
	}
	raw, ok := s.deps.Config.GetRuntimeEnv(ctx, "SECURITY_IMAGE_DOMAINS")
	if !ok || raw == nil {
		return true
	}
	domains := parseSecurityImageDomains(raw)
	if len(domains) == 0 {
		return true
	}
	if tmdbImg := strings.TrimSpace(s.deps.Config.GetString(ctx, "TMDB_IMAGE_DOMAIN", "")); tmdbImg != "" {
		domains = append(domains, tmdbImg)
	}
	// 内置探索源官方海报域名自动放行（仍严格受 SSRF 外网校验约束）
	domains = append(domains, "hdslb.com", "qpic.cn", "gtimg.com", "hitv.com", "mgtv.com", "hunantv.com")
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host == "" {
		return false
	}
	for _, d := range domains {
		cand := strings.ToLower(strings.TrimSpace(d))
		cand = strings.TrimPrefix(cand, "https://")
		cand = strings.TrimPrefix(cand, "http://")
		if idx := strings.IndexByte(cand, '/'); idx >= 0 {
			cand = cand[:idx]
		}
		if idx := strings.IndexByte(cand, ':'); idx >= 0 {
			cand = cand[:idx]
		}
		cand = strings.TrimPrefix(cand, "*.")
		cand = strings.TrimPrefix(cand, ".")
		if cand == "" {
			continue
		}
		if host == cand || strings.HasSuffix(host, "."+cand) {
			return true
		}
	}
	return false
}

func parseSecurityImageDomains(raw any) []string {
	switch v := raw.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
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
			if err := json.Unmarshal([]byte(trimmed), &arr); err == nil {
				return parseSecurityImageDomains(arr)
			}
		}
		parts := strings.FieldsFunc(trimmed, func(r rune) bool {
			return r == ',' || r == ';' || r == '\n' || r == '\r'
		})
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if s := strings.TrimSpace(p); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func clearImageProxyMemCache() int {
	imgMemCacheMu.Lock()
	n := len(imgMemCache)
	clear(imgMemCache)
	imgMemCacheBytes = 0
	imgMemCacheGen++
	imgMemCacheMu.Unlock()
	return n
}

func isLocalOrNonCanonicalIPHost(host string) bool {
	h := strings.ToLower(strings.TrimRight(strings.TrimSpace(host), "."))
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
		return true
	}
	if _, err := netip.ParseAddr(h); err == nil {
		return true
	}
	if net.ParseIP(h) != nil {
		return true
	}
	// 非规范 IPv4 字面量（如十进制 2130706433、十六进制 0x7f000001、简写 127.1、八进制 0177.0.0.1）需强制走 ValidateExternalURL
	allNumericOrHex := true
	for _, part := range strings.Split(h, ".") {
		if part == "" {
			allNumericOrHex = false
			break
		}
		if _, err := strconv.ParseUint(part, 0, 32); err != nil {
			allNumericOrHex = false
			break
		}
	}
	return allNumericOrHex
}

type imgProxyFetchResult struct {
	contentType string
	etag        string
	body        []byte
	statusCode  int
	errStatus   int
	errMsg      string
}

func (s *Server) handleSystemImageProxy(w http.ResponseWriter, r *http.Request) {
	s.serveSystemImageProxy(w, r, false)
}

func (s *Server) serveSystemImageProxy(w http.ResponseWriter, r *http.Request, requireTrustedCDN bool) {
	imgURL := strings.TrimSpace(r.URL.Query().Get("imgurl"))
	if imgURL == "" {
		imgURL = strings.TrimSpace(r.URL.Query().Get("url"))
	}
	if imgURL == "" || (!strings.HasPrefix(imgURL, "http://") && !strings.HasPrefix(imgURL, "https://")) {
		writeDetailError(w, http.StatusBadRequest, "无效图片地址")
		return
	}
	parsedImgURL, parseErr := url.Parse(imgURL)
	if parseErr != nil || parsedImgURL.User != nil || strings.TrimSpace(parsedImgURL.Hostname()) == "" {
		writeDetailError(w, http.StatusForbidden, "目标图片地址被安全策略拦截")
		return
	}
	if !s.isAllowedImageProxyDomain(r.Context(), imgURL) {
		writeDetailError(w, http.StatusForbidden, "目标图片域名不在安全图片白名单中")
		return
	}
	// IP/非规范 IP/本地后缀无需外网 DNS 或属高危本地主机，始终在查缓存前实时执行完整安全校验
	needsPreCacheValidate := isLocalOrNonCanonicalIPHost(parsedImgURL.Hostname())
	if needsPreCacheValidate {
		if err := notify.ValidateExternalURL(r.Context(), imgURL, false); err != nil {
			writeDetailError(w, http.StatusForbidden, "目标图片地址被安全策略拦截")
			return
		}
	}

	proxyStr := strings.TrimSpace(s.resolveProxyURL(r.Context()))
	cacheKey := proxyStr + "\x00" + imgURL

	// 优先命中内存海报热缓存（域名命中时无任何外网出站连接，跳过同步 DNS 查询；支持 ETag 304 零字节返回）
	now := time.Now()
	imgMemCacheMu.RLock()
	startGen := imgMemCacheGen
	cached, hit := imgMemCache[cacheKey]
	imgMemCacheMu.RUnlock()
	if hit && now.Before(cached.expiresAt) {
		w.Header().Set("Content-Type", cached.contentType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		if cached.etag != "" {
			w.Header().Set("ETag", cached.etag)
			if r.Header.Get("If-None-Match") == cached.etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(cached.body)
		return
	}

	// 缓存未命中时再执行完整 SSRF + DNS 校验（避免每次热缓存命中都产生同步 DNS 往返）
	if !needsPreCacheValidate {
		if err := notify.ValidateExternalURL(r.Context(), imgURL, false); err != nil {
			writeDetailError(w, http.StatusForbidden, "目标图片地址被安全策略拦截")
			return
		}
	}

	// 单飞合并同代际、同代理配置与同 URL 的并发穿透请求；含代际号防止配置撤销后在途请求写回旧缓存
	cdnScope := "0"
	if requireTrustedCDN {
		cdnScope = "1"
	}
	sfKey := fmt.Sprintf("%d\x00%s\x00%s", startGen, cdnScope, cacheKey)
	sfCh := imgProxyFetchSF.DoChan(sfKey, func() (any, error) {
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 12*time.Second)
		defer cancel()

		cli := s.getImageProxyClientWithPolicy(fetchCtx, requireTrustedCDN)
		candidates := BuildImageProxyCandidates(imgURL)
		res := &imgProxyFetchResult{
			errStatus: http.StatusBadGateway,
			errMsg:    "获取远程图片失败",
		}

		for _, candURL := range candidates {
			if candURL != imgURL {
				if err := notify.ValidateExternalURL(fetchCtx, candURL, false); err != nil {
					continue
				}
			}
			req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, candURL, nil)
			if err != nil {
				res.errStatus = http.StatusBadRequest
				res.errMsg = "构造图片请求失败"
				continue
			}
			req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
			req.Header.Set("Accept", "image/avif,image/webp,image/apng,image/*,*/*;q=0.8")
			lowCand := strings.ToLower(candURL)
			switch {
			case strings.Contains(lowCand, "doubanio.com"):
				req.Header.Set("Referer", "https://movie.douban.com/")
			case strings.Contains(lowCand, "hdslb.com"):
				req.Header.Set("Referer", "https://www.bilibili.com/")
			case strings.Contains(lowCand, "qpic.cn") || strings.Contains(lowCand, "gtimg.com"):
				req.Header.Set("Referer", "https://v.qq.com/")
			case strings.Contains(lowCand, "hitv.com") || strings.Contains(lowCand, "mgtv.com") || strings.Contains(lowCand, "hunantv.com"):
				req.Header.Set("Referer", "https://www.mgtv.com/")
			}
			resp, err := cli.Do(req)
			if err != nil {
				res.errStatus = http.StatusBadGateway
				res.errMsg = "获取远程图片失败"
				continue
			}
			ct := resp.Header.Get("Content-Type")
			ctLow := strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0]))
			if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices || !strings.HasPrefix(ctLow, "image/") || strings.Contains(ctLow, "svg") {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				res.errStatus = http.StatusBadGateway
				res.errMsg = "目标响应非有效安全图片"
				continue
			}
			data, rerr := io.ReadAll(io.LimitReader(resp.Body, 15*1024*1024))
			resp.Body.Close()
			if rerr != nil || len(data) == 0 {
				res.errStatus = http.StatusBadGateway
				res.errMsg = "读取远程图片失败"
				continue
			}
			etag := fmt.Sprintf(`"%x-%d"`, fnv32aBytes(data), len(data))
			if len(data) <= imgMemCacheMaxItem {
				imgMemCacheMu.Lock()
				if imgMemCacheGen == startGen {
					if imgMemCacheBytes+int64(len(data)) > imgMemCacheMaxBytes {
						// 优先清理过期或半数旧条目维持 32MB 预算上限
						for k, v := range imgMemCache {
							delete(imgMemCache, k)
							imgMemCacheBytes -= int64(len(v.body))
							if imgMemCacheBytes+int64(len(data)) <= imgMemCacheMaxBytes/2 {
								break
							}
						}
						if imgMemCacheBytes < 0 {
							imgMemCacheBytes = 0
						}
					}
					if old, exists := imgMemCache[cacheKey]; exists {
						imgMemCacheBytes -= int64(len(old.body))
					}
					imgMemCache[cacheKey] = cachedImageEntry{
						contentType: ct,
						etag:        etag,
						body:        data,
						expiresAt:   time.Now().Add(imgMemCacheTTL),
					}
					imgMemCacheBytes += int64(len(data))
				}
				imgMemCacheMu.Unlock()
			}
			res.contentType = ct
			res.etag = etag
			res.body = data
			res.statusCode = resp.StatusCode
			res.errStatus = 0
			res.errMsg = ""
			return res, nil
		}
		return res, nil
	})

	select {
	case <-r.Context().Done():
		return
	case sfRes := <-sfCh:
		res, ok := sfRes.Val.(*imgProxyFetchResult)
		if !ok || res == nil || len(res.body) == 0 {
			status := http.StatusBadGateway
			msg := "获取远程图片失败"
			if res != nil && res.errStatus != 0 {
				status = res.errStatus
				msg = res.errMsg
			}
			writeDetailError(w, status, msg)
			return
		}
		w.Header().Set("Content-Type", res.contentType)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Header().Set("ETag", res.etag)
		if res.etag != "" && r.Header.Get("If-None-Match") == res.etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.WriteHeader(res.statusCode)
		_, _ = w.Write(res.body)
	}
}

func fnv32aBytes(b []byte) uint32 {
	var h uint32 = 2166136261
	for _, c := range b {
		h ^= uint32(c)
		h *= 16777619
	}
	return h
}

// ==================== Setup Wizard v2（状态智能判定 / 回显 / 无损落盘 / 连通性测活） ====================

type setupWizardDownloaderInput struct {
	Skip     bool   `json:"skip"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	Host     string `json:"host"`
	Username string `json:"username"`
	Password string `json:"password"`
	APIKey   string `json:"apikey"`
}

type setupWizardMediaServerInput struct {
	Skip      bool   `json:"skip"`
	Name      string `json:"name"`
	Type      string `json:"type"`
	Host      string `json:"host"`
	PlayHost  string `json:"play_host"`
	APIKey    string `json:"apikey"`
	Username  string `json:"username"`
	Password  string `json:"password,omitempty"`
	Mode      string `json:"mode,omitempty"`
	ScanMode  string `json:"scan_mode,omitempty"`
	VerifySSL *bool  `json:"verify_ssl,omitempty"`
}

type setupWizardDirectoryInput struct {
	Skip           bool   `json:"skip"`
	Name           string `json:"name"`
	Storage        string `json:"storage"`
	DownloadPath   string `json:"download_path"`
	LibraryStorage string `json:"library_storage"`
	LibraryPath    string `json:"library_path"`
	TransferType   string `json:"transfer_type"`
}

type setupWizardNeoWarpInput struct {
	Enabled     *bool  `json:"enabled,omitempty"`
	Port        *int   `json:"port,omitempty"`
	ServerType  string `json:"server_type,omitempty"`
	UpstreamURL string `json:"upstream_url,omitempty"`
}

type setupWizardSaveRequest struct {
	Skip         bool                         `json:"skip"`
	ProxyHost    *string                      `json:"proxy_host,omitempty"`
	TMDBAPIKey   string                       `json:"tmdb_api_key,omitempty"`
	Downloader   *setupWizardDownloaderInput  `json:"downloader,omitempty"`
	Directory    *setupWizardDirectoryInput   `json:"directory,omitempty"`
	MediaServer  *setupWizardMediaServerInput `json:"media_server,omitempty"`
	NeoWarp      *setupWizardNeoWarpInput     `json:"neowarp,omitempty"`
	FilterPreset string                       `json:"filter_preset,omitempty"`
}

type setupWizardTestRequest struct {
	Kind      string `json:"kind"` // downloader | mediaserver
	Name      string `json:"name"`
	Type      string `json:"type"`
	Host      string `json:"host"`
	Username  string `json:"username"`
	Password  string `json:"password"`
	APIKey    string `json:"apikey"`
	Mode      string `json:"mode,omitempty"`
	ScanMode  string `json:"scan_mode,omitempty"`
	VerifySSL *bool  `json:"verify_ssl,omitempty"`
}

func asBoolValue(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		s := strings.ToLower(strings.TrimSpace(x))
		return s == "true" || s == "1" || s == "yes" || s == "on"
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	default:
		return false
	}
}

func isExplicitSetupIncomplete(val any) bool {
	if b, ok := val.(bool); ok {
		return !b
	}
	if m, ok := val.(map[string]any); ok {
		if c, has := m["completed"]; has && !asBoolValue(c) {
			return true
		}
	}
	return false
}

func hasNonEmptySlice(raw any) bool {
	switch s := raw.(type) {
	case []any:
		return len(s) > 0
	case []map[string]any:
		return len(s) > 0
	default:
		return false
	}
}

func isMaskedInputPlaceholder(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	return strings.Contains(s, "******") || strings.Contains(s, "***")
}

// isSetupWizardCompleted 统一判定当前系统是否已完成初始化向导：
// ① SetupWizardState 为 true 或 map 中 completed == true；
// ② 兼容历史 SetupWizard 非空 map 且未显式 completed: false；
// ③ 存量自动判定：已有下载器/媒体服务器/整理目录、或已有站点/整理记录、或开启 ADVANCED_MODE。
func (s *Server) isSetupWizardCompleted(ctx context.Context) (completed bool, autoDetected bool) {
	if s.deps.DB != nil {
		if raw, found, err := s.deps.DB.GetConfig(ctx, "SetupWizardState"); err == nil && found && raw != nil {
			switch v := raw.(type) {
			case bool:
				if v {
					return true, false
				}
			case map[string]any:
				if c, ok := v["completed"]; ok && asBoolValue(c) {
					return true, false
				}
			}
		}
		if rawLegacy, found, err := s.deps.DB.GetConfig(ctx, "SetupWizard"); err == nil && found && rawLegacy != nil {
			switch v := rawLegacy.(type) {
			case bool:
				if v {
					return true, false
				}
			case map[string]any:
				if len(v) > 0 {
					c, has := v["completed"]
					if !has || asBoolValue(c) {
						return true, false
					}
				}
			}
		}
	}

	if s.deps.Config != nil && s.deps.Config.GetBool(ctx, "ADVANCED_MODE", false) {
		return true, true
	}

	if s.deps.DB != nil {
		for _, key := range []string{"Downloaders", "MediaServers", "Directories"} {
			if raw, found, err := s.deps.DB.GetConfig(ctx, key); err == nil && found && hasNonEmptySlice(raw) {
				return true, true
			}
		}
		var siteCount int64
		if err := s.deps.DB.QueryRow(ctx, `SELECT COUNT(*) FROM site`).Scan(&siteCount); err == nil && siteCount > 0 {
			return true, true
		}
		var transferCount int64
		if err := s.deps.DB.QueryRow(ctx, `SELECT COUNT(*) FROM transferhistory`).Scan(&transferCount); err == nil && transferCount > 0 {
			return true, true
		}
	}

	return false, false
}

func (s *Server) loadConfigMapSlice(ctx context.Context, key string) []map[string]any {
	if s.deps.DB == nil {
		return nil
	}
	raw, ok, err := s.deps.DB.GetConfig(ctx, key)
	if err != nil || !ok || raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out []map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil
	}
	return out
}

func cloneStringAnyMap(src map[string]any) map[string]any {
	if src == nil {
		return map[string]any{}
	}
	b, err := json.Marshal(src)
	if err != nil {
		out := make(map[string]any, len(src))
		for k, v := range src {
			out[k] = v
		}
		return out
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

func mapNestedString(item map[string]any, key string) string {
	if cfg, ok := item["config"].(map[string]any); ok && cfg != nil {
		if v, ok2 := cfg[key].(string); ok2 && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	if v, ok := item[key].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// handleGetSetupWizard 返回初始化向导完成状态与脱敏后的真实系统配置摘要。
func (s *Server) handleGetSetupWizard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	completed, autoDetected := s.isSetupWizardCompleted(ctx)

	var (
		skipped     bool
		version     int
		completedAt string
		stateObj    any
	)
	if s.deps.DB != nil {
		if raw, found, err := s.deps.DB.GetConfig(ctx, "SetupWizardState"); err == nil && found && raw != nil {
			stateObj = raw
			if m, ok := raw.(map[string]any); ok {
				skipped = asBoolValue(m["skipped"])
				if ver, ok := m["version"].(float64); ok {
					version = int(ver)
				}
				if ts, ok := m["completed_at"].(string); ok {
					completedAt = ts
				}
			}
		}
	}

	rawProxy := ""
	rawTMDBKey := ""
	if s.deps.Config != nil {
		rawProxy = strings.TrimSpace(s.deps.Config.GetString(ctx, "PROXY_HOST", ""))
		rawTMDBKey = strings.TrimSpace(s.deps.Config.GetString(ctx, "TMDB_API_KEY", ""))
	}

	siteCount := 0
	activeSiteCount := 0
	if s.deps.DB != nil {
		if sites, err := s.deps.DB.ListSites(ctx); err == nil {
			siteCount = len(sites)
			for _, st := range sites {
				if st.IsActive {
					activeSiteCount++
				}
			}
		}
	}

	rawDownloaders := s.loadConfigMapSlice(ctx, "Downloaders")
	dlSummaries := make([]map[string]any, 0, len(rawDownloaders))
	for _, item := range rawDownloaders {
		dlSummaries = append(dlSummaries, map[string]any{
			"name":         stringVal(item, "name", ""),
			"type":         strings.ToLower(stringVal(item, "type", "")),
			"host":         mapNestedString(item, "host"),
			"username":     mapNestedString(item, "username"),
			"default":      asBoolValue(item["default"]),
			"enabled":      item["enabled"] == nil || asBoolValue(item["enabled"]),
			"has_password": mapNestedString(item, "password") != "",
			"has_apikey":   mapNestedString(item, "apikey") != "" || mapNestedString(item, "api_key") != "",
		})
	}

	rawMediaServers := s.loadConfigMapSlice(ctx, "MediaServers")
	msSummaries := make([]map[string]any, 0, len(rawMediaServers))
	for _, item := range rawMediaServers {
		hasKey := mapNestedString(item, "apikey") != "" ||
			mapNestedString(item, "api_key") != "" ||
			mapNestedString(item, "token") != "" ||
			mapNestedString(item, "password") != ""
		msSummaries = append(msSummaries, map[string]any{
			"name":       stringVal(item, "name", ""),
			"type":       strings.ToLower(stringVal(item, "type", "")),
			"host":       mapNestedString(item, "host"),
			"play_host":  mapNestedString(item, "play_host"),
			"username":   mapNestedString(item, "username"),
			"enabled":    item["enabled"] == nil || asBoolValue(item["enabled"]),
			"has_apikey": hasKey,
		})
	}

	rawDirs := s.loadConfigMapSlice(ctx, "Directories")
	dirSummaries := make([]map[string]any, 0, len(rawDirs))
	for _, item := range rawDirs {
		dirSummaries = append(dirSummaries, map[string]any{
			"name":            stringVal(item, "name", ""),
			"storage":         stringVal(item, "storage", "local"),
			"download_path":   stringVal(item, "download_path", ""),
			"library_storage": stringVal(item, "library_storage", "local"),
			"library_path":    stringVal(item, "library_path", ""),
			"transfer_type":   stringVal(item, "transfer_type", "link"),
			"monitor_type":    stringVal(item, "monitor_type", "downloader"),
		})
	}

	neoWarpCfg := DefaultMediaProxyConfig()
	neoWarpPort := 8097
	if s.deps.DB != nil {
		if rawNW, ok, _ := s.deps.DB.GetConfig(ctx, "NeoWarpConfig"); ok && rawNW != nil {
			if b, err := json.Marshal(rawNW); err == nil {
				_ = json.Unmarshal(b, &neoWarpCfg)
			}
		}
	}
	if p := parsePortFromListenAddr(neoWarpCfg.ListenAddr); p > 0 {
		neoWarpPort = p
	} else if s.deps.Config != nil {
		if rawPort, ok := s.deps.Config.GetRuntimeEnv(ctx, "NEOWARP_PORT"); ok {
			if p := asIntValue(rawPort); p > 0 {
				neoWarpPort = p
			}
		}
	}

	profiles := LoadStructuredFilterProfiles(ctx, s.deps.DB)
	profileSummaries := make([]map[string]any, 0, len(profiles))
	activeProfile := ""
	for _, p := range profiles {
		profileSummaries = append(profileSummaries, map[string]any{
			"name":        p.Name,
			"description": p.Description,
			"enabled":     p.Enabled,
			"media_type":  p.MediaType,
		})
		if activeProfile == "" && p.Enabled {
			activeProfile = p.Name
		}
	}
	if activeProfile == "" && len(profiles) > 0 {
		activeProfile = profiles[0].Name
	}

	siteAuthSummary := map[string]any{
		"authenticated":   false,
		"auth_level":      1,
		"primary_site":    "",
		"backup_site":     "",
		"in_grace_mode":   false,
		"sites":           map[string]any{},
		"available_sites": []any{},
	}
	if s.deps.SiteChain != nil {
		st := s.deps.SiteChain.AuthStatus()
		authSites := s.deps.SiteChain.GetAuthSites()
		avail := make([]map[string]any, 0, len(authSites))
		for key, spec := range authSites {
			avail = append(avail, map[string]any{
				"key":   key,
				"name":  spec.Name,
				"label": spec.Name,
			})
		}
		sort.Slice(avail, func(i, j int) bool {
			return fmt.Sprint(avail[i]["key"]) < fmt.Sprint(avail[j]["key"])
		})
		siteAuthSummary = map[string]any{
			"authenticated":    st.Authenticated,
			"auth_level":       st.AuthLevel,
			"primary_site":     st.PrimarySite,
			"backup_site":      st.BackupSite,
			"in_grace_mode":    st.InGraceMode,
			"grace_until":      st.GraceUntil,
			"last_verified_at": st.LastVerifiedAt,
			"last_message":     st.LastMessage,
			"sites":            authSites,
			"available_sites":  avail,
		}
	} else if authenticated, authLevel, primarySite, managed := s.siteAuthSummary(ctx); managed {
		siteAuthSummary["authenticated"] = authenticated
		siteAuthSummary["auth_level"] = authLevel
		siteAuthSummary["primary_site"] = primarySite
	}

	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data: map[string]any{
			"completed":     completed,
			"auto_detected": autoDetected,
			"skipped":       skipped,
			"version":       version,
			"completed_at":  completedAt,
			"state":         stateObj,
			"summary": map[string]any{
				"proxy_host":              config.MaskProxyURL(rawProxy),
				"tmdb_api_key_configured": rawTMDBKey != "",
				"tmdb_api_key_masked":     config.MaskSecretValue(rawTMDBKey),
				"site_count":              siteCount,
				"active_site_count":       activeSiteCount,
				"site_auth":               siteAuthSummary,
				"downloaders":             dlSummaries,
				"media_servers":           msSummaries,
				"directories":             dirSummaries,
				"directory_count":         len(dirSummaries),
				"neowarp": map[string]any{
					"enabled":      neoWarpCfg.Enabled,
					"listen_port":  neoWarpPort,
					"server_type":  neoWarpCfg.ServerType,
					"server_name":  neoWarpCfg.ServerName,
					"upstream_url": neoWarpCfg.UpstreamURL,
				},
				"filter_profiles":       profileSummaries,
				"active_filter_profile": activeProfile,
			},
		},
	})
}

func stringVal(m map[string]any, key, def string) string {
	if m == nil {
		return def
	}
	if v, ok := m[key].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func asIntValue(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	default:
		return 0
	}
}

// handleSaveSetupWizard 持久化初始化状态，支持一键跳过或将用户配置无损合并到真实设置项并广播热重载。
func (s *Server) handleSaveSetupWizard(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.deps.DB == nil {
		writeDetailError(w, http.StatusInternalServerError, "数据库未初始化")
		return
	}
	var req setupWizardSaveRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "初始化请求体格式无效")
		return
	}

	nowStr := time.Now().UTC().Format(time.RFC3339)
	if req.Skip {
		state := map[string]any{
			"completed":    true,
			"skipped":      true,
			"version":      2,
			"completed_at": nowStr,
		}
		if err := s.deps.DB.SetConfig(ctx, "SetupWizardState", state); err != nil {
			writeDetailError(w, http.StatusInternalServerError, "写入初始化状态失败")
			return
		}
		if s.deps.Bus != nil {
			s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{
				"keys":   []string{"SetupWizardState"},
				"source": "setup_wizard_skip",
			})
		}
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "已跳过系统初始化向导",
				"actor", actorFromContext(ctx),
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Message: "已跳过初始化向导",
			Data:    state,
		})
		return
	}

	// 前置校验所有传入模块参数，拦截非法配置在任何写库之前
	if req.Downloader != nil && !req.Downloader.Skip && strings.TrimSpace(req.Downloader.Host) != "" {
		dlHost := strings.TrimSpace(req.Downloader.Host)
		if u, uerr := url.Parse(dlHost); uerr != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
			writeDetailError(w, http.StatusBadRequest, "下载器地址必须为合法的 http:// 或 https:// URL")
			return
		}
		if dlType := strings.ToLower(strings.TrimSpace(req.Downloader.Type)); dlType != "" &&
			dlType != downloader.TypeQBittorrent && dlType != downloader.TypeTransmission && dlType != downloader.TypeRTorrent {
			writeDetailError(w, http.StatusBadRequest, "不支持的下载器类型: "+req.Downloader.Type)
			return
		}
	}
	if req.MediaServer != nil && !req.MediaServer.Skip && strings.TrimSpace(req.MediaServer.Host) != "" {
		msHost := strings.TrimSpace(req.MediaServer.Host)
		if u, uerr := url.Parse(msHost); uerr != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
			writeDetailError(w, http.StatusBadRequest, "媒体服务器地址必须为合法的 http:// 或 https:// URL")
			return
		}
		if msType := strings.ToLower(strings.TrimSpace(req.MediaServer.Type)); msType != "" &&
			msType != mediaserver.ServerTypeEmby && msType != mediaserver.ServerTypeJellyfin &&
			msType != mediaserver.ServerTypePlex && msType != mediaserver.ServerTypeUgreen {
			writeDetailError(w, http.StatusBadRequest, "不支持的媒体服务器类型: "+req.MediaServer.Type)
			return
		}
	}
	if req.Directory != nil && !req.Directory.Skip {
		st := strings.ToLower(strings.TrimSpace(req.Directory.Storage))
		libSt := strings.ToLower(strings.TrimSpace(req.Directory.LibraryStorage))
		cfgDirs, dbFiles := s.protectedConfigAndDBPaths()
		if dlPath := strings.TrimSpace(req.Directory.DownloadPath); dlPath != "" && (st == "" || st == "local") {
			if _, pst, pmsg := domain.ValidateSafeLocalPath(dlPath, domain.PathGuardOptions{ProtectedDirs: cfgDirs, ProtectedFiles: dbFiles}); pst != domain.PathStatusOK {
				writeDetailError(w, http.StatusBadRequest, "下载目录无效: "+pmsg)
				return
			}
		}
		if libPath := strings.TrimSpace(req.Directory.LibraryPath); libPath != "" && (libSt == "" || libSt == "local") {
			if _, pst, pmsg := domain.ValidateSafeLocalPath(libPath, domain.PathGuardOptions{ProtectedDirs: cfgDirs, ProtectedFiles: dbFiles}); pst != domain.PathStatusOK {
				writeDetailError(w, http.StatusBadRequest, "媒体库目录无效: "+pmsg)
				return
			}
		}
	}
	if req.NeoWarp != nil {
		nwST := strings.ToLower(strings.TrimSpace(req.NeoWarp.ServerType))
		if nwST == "plex" {
			writeDetailError(w, http.StatusBadRequest, mediaproxy.ErrPlexProxyForbidden.Error())
			return
		}
		if nwST != "" && nwST != "emby" && nwST != "jellyfin" && nwST != "ugreen" {
			writeDetailError(w, http.StatusBadRequest, "不支持的 Neo-Warp 服务器类型: "+req.NeoWarp.ServerType)
			return
		}
		if req.NeoWarp.Port != nil && (*req.NeoWarp.Port < 1 || *req.NeoWarp.Port > 65535) {
			writeDetailError(w, http.StatusBadRequest, "Neo-Warp 反代端口必须在 1-65535 之间")
			return
		}
		if up := strings.TrimSpace(req.NeoWarp.UpstreamURL); up != "" {
			if _, uerr := mediaproxy.ValidateUpstreamURL(up); uerr != nil {
				writeDetailError(w, http.StatusBadRequest, uerr.Error())
				return
			}
		}
	}

	updatedKeys := make([]string, 0, 8)
	appendKey := func(k string) {
		for _, existing := range updatedKeys {
			if existing == k {
				return
			}
		}
		updatedKeys = append(updatedKeys, k)
	}

	stateSaved := false
	published := false
	publishUpdatedKeys := func() {
		if published || len(updatedKeys) == 0 {
			return
		}
		published = true
		for _, k := range updatedKeys {
			s.reloadPhase2OnConfigChange(ctx, k)
			s.invokeOnConfigSaved(ctx, k)
		}
		if s.deps.Bus != nil {
			keysToPublish := append([]string(nil), updatedKeys...)
			if stateSaved {
				keysToPublish = append(keysToPublish, "SetupWizardState")
			}
			s.deps.Bus.Publish(ctx, domain.EventConfigUpdated, map[string]any{
				"keys":   keysToPublish,
				"source": "setup_wizard",
			})
		}
	}
	// 兜底一致性守卫：即便中途某步或最终写 SetupWizardState 报错退出，已落库的配置也必定触发运行时热重载
	defer publishUpdatedKeys()

	// 1. 代理与 TMDB API Key（仅当真正改动或非空非掩码时落盘 Env:*）
	if s.deps.Config != nil {
		if req.ProxyHost != nil {
			incomingProxy := strings.TrimSpace(*req.ProxyHost)
			currProxy := strings.TrimSpace(s.deps.Config.GetString(ctx, "PROXY_HOST", ""))
			maskedCurr := config.MaskProxyURL(currProxy)
			if incomingProxy != currProxy && incomingProxy != maskedCurr && !isMaskedInputPlaceholder(incomingProxy) {
				if _, blocked, _, err := s.deps.Config.UpdateEnv(ctx, map[string]any{"PROXY_HOST": incomingProxy}); err != nil || len(blocked) > 0 {
					writeDetailError(w, http.StatusInternalServerError, "保存代理设置失败")
					return
				}
				appendKey("PROXY_HOST")
				appendKey("Env:PROXY_HOST")
			}
		}

		tmdbTrim := strings.TrimSpace(req.TMDBAPIKey)
		if tmdbTrim != "" && !isMaskedInputPlaceholder(tmdbTrim) {
			currTMDB := strings.TrimSpace(s.deps.Config.GetString(ctx, "TMDB_API_KEY", ""))
			if tmdbTrim != currTMDB && tmdbTrim != config.MaskSecretValue(currTMDB) {
				if _, blocked, _, err := s.deps.Config.UpdateEnv(ctx, map[string]any{"TMDB_API_KEY": tmdbTrim}); err != nil || len(blocked) > 0 {
					writeDetailError(w, http.StatusInternalServerError, "保存 TMDB API Key 失败")
					return
				}
				appendKey("TMDB_API_KEY")
				appendKey("Env:TMDB_API_KEY")
			}
		}
	}

	// 2. 下载器无损合并（按 name 匹配更新非空字段，掩码/空密钥保留原值；新名称则追加且不破坏存量多实例）
	if req.Downloader != nil && !req.Downloader.Skip && strings.TrimSpace(req.Downloader.Host) != "" {
		existing := s.loadConfigMapSlice(ctx, "Downloaders")
		merged, changed := mergeSetupDownloader(existing, *req.Downloader)
		if changed {
			if err := s.deps.DB.SetConfig(ctx, "Downloaders", merged); err != nil {
				writeDetailError(w, http.StatusInternalServerError, "保存下载器配置失败")
				return
			}
			appendKey("Downloaders")
		}
	}

	// 3. 整理目录无损合并
	if req.Directory != nil && !req.Directory.Skip &&
		(strings.TrimSpace(req.Directory.DownloadPath) != "" || strings.TrimSpace(req.Directory.LibraryPath) != "") {
		existing := s.loadConfigMapSlice(ctx, "Directories")
		merged, changed := mergeSetupDirectory(existing, *req.Directory)
		if changed {
			if err := s.deps.DB.SetConfig(ctx, "Directories", merged); err != nil {
				writeDetailError(w, http.StatusInternalServerError, "保存整理目录失败")
				return
			}
			s.invalidateLocalStorageUsageCache()
			s.invalidateLibraryRecommendCache()
			appendKey("Directories")
		}
	}

	// 4. 媒体服务器无损合并
	var savedPrimaryMS struct {
		name string
		tp   string
		host string
	}
	if req.MediaServer != nil && !req.MediaServer.Skip && strings.TrimSpace(req.MediaServer.Host) != "" {
		existing := s.loadConfigMapSlice(ctx, "MediaServers")
		merged, changed, msName, msType, msHost := mergeSetupMediaServer(existing, *req.MediaServer)
		savedPrimaryMS.name = msName
		savedPrimaryMS.tp = msType
		savedPrimaryMS.host = msHost
		if changed {
			if err := s.deps.DB.SetConfig(ctx, "MediaServers", merged); err != nil {
				writeDetailError(w, http.StatusInternalServerError, "保存媒体服务器配置失败")
				return
			}
			appendKey("MediaServers")
		}
	}

	// 5. Neo-Warp 302 反代无损合并（保留其余高阶字段，严禁 Plex 反代）
	if req.NeoWarp != nil && (req.NeoWarp.Enabled != nil || req.NeoWarp.Port != nil) {
		nwMap := s.loadNeoWarpRawMap(ctx)
		if req.NeoWarp.Enabled != nil {
			nwMap["enabled"] = *req.NeoWarp.Enabled
		}
		if req.NeoWarp.Port != nil && *req.NeoWarp.Port > 0 {
			nwMap["listen_addr"] = fmt.Sprintf(":%d", *req.NeoWarp.Port)
		}
		if up := strings.TrimSpace(req.NeoWarp.UpstreamURL); up != "" {
			nwMap["upstream_url"] = up
		} else if stringVal(nwMap, "upstream_url", "") == "" {
			if savedPrimaryMS.host != "" && (savedPrimaryMS.tp == "emby" || savedPrimaryMS.tp == "jellyfin" || savedPrimaryMS.tp == "ugreen") {
				nwMap["server_type"] = savedPrimaryMS.tp
				nwMap["server_name"] = savedPrimaryMS.name
				nwMap["upstream_url"] = savedPrimaryMS.host
			}
		}
		if st := strings.ToLower(strings.TrimSpace(req.NeoWarp.ServerType)); st == "emby" || st == "jellyfin" || st == "ugreen" {
			nwMap["server_type"] = st
		}
		if err := s.deps.DB.SetConfig(ctx, "NeoWarpConfig", nwMap); err != nil {
			writeDetailError(w, http.StatusInternalServerError, "保存 Neo-Warp 配置失败")
			return
		}
		appendKey("NeoWarpConfig")
	}

	// 6. 过滤规则预设（无损启用/追加，绝不覆盖已有自定义规则组）
	presetID := strings.TrimSpace(req.FilterPreset)
	if presetID != "" && presetID != "keep_existing" && presetID != "skip" {
		if tpl, ok := buildSetupFilterPreset(presetID); ok {
			existingProfiles := LoadStructuredFilterProfiles(ctx, s.deps.DB)
			mergedProfiles, changed := mergeSetupFilterProfile(existingProfiles, tpl)
			if changed {
				if err := s.deps.DB.SetConfig(ctx, "StructuredFilterProfiles", mergedProfiles); err != nil {
					writeDetailError(w, http.StatusInternalServerError, "保存过滤规则预设失败")
					return
				}
				s.reloadPhase2OnConfigChange(ctx, "StructuredFilterProfiles")
				appendKey("StructuredFilterProfiles")
			}
		}
	}

	// 7. 持久化 SetupWizardState（偶发锁竞争/瞬态失败时 30ms 短延迟重试一次）
	state := map[string]any{
		"completed":    true,
		"skipped":      false,
		"version":      2,
		"completed_at": nowStr,
	}
	if err := s.deps.DB.SetConfig(ctx, "SetupWizardState", state); err != nil {
		time.Sleep(30 * time.Millisecond)
		if err2 := s.deps.DB.SetConfig(ctx, "SetupWizardState", state); err2 != nil {
			writeDetailError(w, http.StatusInternalServerError, "写入初始化完成状态失败")
			return
		}
	}
	stateSaved = true
	publishUpdatedKeys()

	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(ctx, "已保存系统初始化向导配置",
			"updated_keys", updatedKeys,
			"count", len(updatedKeys),
			"actor", actorFromContext(ctx),
		)
	}

	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "初始化配置已保存并生效",
		Data: map[string]any{
			"state":        state,
			"updated_keys": updatedKeys,
		},
	})
}

func mergeSetupDownloader(existing []map[string]any, in setupWizardDownloaderInput) ([]map[string]any, bool) {
	host := strings.TrimSpace(in.Host)
	if host == "" {
		return existing, false
	}
	tp := strings.ToLower(strings.TrimSpace(in.Type))
	if tp == "" {
		tp = downloader.TypeQBittorrent
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		switch tp {
		case downloader.TypeTransmission:
			name = "Transmission"
		case downloader.TypeRTorrent:
			name = "rTorrent"
		default:
			name = "qBittorrent"
		}
	}

	out := make([]map[string]any, 0, len(existing)+1)
	matchedIdx := -1
	hasDefault := false
	for i, item := range existing {
		cp := cloneStringAnyMap(item)
		if asBoolValue(cp["default"]) {
			hasDefault = true
		}
		itemName := stringVal(cp, "name", "")
		if matchedIdx < 0 && strings.EqualFold(itemName, name) {
			matchedIdx = i
		}
		out = append(out, cp)
	}

	if matchedIdx >= 0 {
		target := out[matchedIdx]
		target["type"] = tp
		if target["enabled"] == nil {
			target["enabled"] = true
		}
		cfg := cloneStringAnyMap(asStringAnyMap(target["config"]))
		cfg["host"] = host
		if u := strings.TrimSpace(in.Username); u != "" {
			cfg["username"] = u
		}
		if p := strings.TrimSpace(in.Password); p != "" && !isMaskedInputPlaceholder(p) {
			cfg["password"] = p
		}
		if k := strings.TrimSpace(in.APIKey); k != "" && !isMaskedInputPlaceholder(k) {
			cfg["apikey"] = k
		}
		target["config"] = cfg
		out[matchedIdx] = target
		return out, true
	}

	cfg := map[string]any{
		"host":     host,
		"category": true,
	}
	if u := strings.TrimSpace(in.Username); u != "" {
		cfg["username"] = u
	}
	if p := strings.TrimSpace(in.Password); p != "" && !isMaskedInputPlaceholder(p) {
		cfg["password"] = p
	}
	if k := strings.TrimSpace(in.APIKey); k != "" && !isMaskedInputPlaceholder(k) {
		cfg["apikey"] = k
	}
	out = append(out, map[string]any{
		"name":         name,
		"type":         tp,
		"default":      !hasDefault,
		"enabled":      true,
		"path_mapping": []any{},
		"config":       cfg,
	})
	return out, true
}

func mergeSetupMediaServer(existing []map[string]any, in setupWizardMediaServerInput) ([]map[string]any, bool, string, string, string) {
	host := strings.TrimSpace(in.Host)
	if host == "" {
		return existing, false, "", "", ""
	}
	tp := strings.ToLower(strings.TrimSpace(in.Type))
	if tp == "" {
		tp = mediaserver.ServerTypeEmby
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		switch tp {
		case mediaserver.ServerTypeJellyfin:
			name = "Jellyfin"
		case mediaserver.ServerTypePlex:
			name = "Plex"
		case mediaserver.ServerTypeUgreen:
			name = "绿联影视"
		default:
			name = "Emby"
		}
	}

	out := make([]map[string]any, 0, len(existing)+1)
	matchedIdx := -1
	for i, item := range existing {
		cp := cloneStringAnyMap(item)
		itemName := stringVal(cp, "name", "")
		if matchedIdx < 0 && strings.EqualFold(itemName, name) {
			matchedIdx = i
		}
		out = append(out, cp)
	}

	secretField := "apikey"
	switch tp {
	case mediaserver.ServerTypePlex:
		secretField = "token"
	case mediaserver.ServerTypeUgreen:
		secretField = "password"
	}

	secretValue := strings.TrimSpace(in.APIKey)
	if tp == mediaserver.ServerTypeUgreen && strings.TrimSpace(in.Password) != "" {
		secretValue = strings.TrimSpace(in.Password)
	}

	if matchedIdx >= 0 {
		target := out[matchedIdx]
		target["type"] = tp
		if target["enabled"] == nil {
			target["enabled"] = true
		}
		cfg := cloneStringAnyMap(asStringAnyMap(target["config"]))
		cfg["host"] = host
		if ph := strings.TrimSpace(in.PlayHost); ph != "" {
			cfg["play_host"] = ph
		}
		if u := strings.TrimSpace(in.Username); u != "" {
			cfg["username"] = u
		}
		if secretValue != "" && !isMaskedInputPlaceholder(secretValue) {
			cfg[secretField] = secretValue
		}
		if tp == mediaserver.ServerTypeUgreen {
			if m := strings.TrimSpace(in.Mode); m != "" {
				cfg["mode"] = m
			}
			if sm := strings.TrimSpace(in.ScanMode); sm != "" {
				cfg["scan_mode"] = sm
			}
			if in.VerifySSL != nil {
				cfg["verify_ssl"] = *in.VerifySSL
			}
		}
		target["config"] = cfg
		out[matchedIdx] = target
		return out, true, name, tp, host
	}

	cfg := map[string]any{
		"host": host,
	}
	if ph := strings.TrimSpace(in.PlayHost); ph != "" {
		cfg["play_host"] = ph
	}
	if u := strings.TrimSpace(in.Username); u != "" {
		cfg["username"] = u
	}
	if secretValue != "" && !isMaskedInputPlaceholder(secretValue) {
		cfg[secretField] = secretValue
	}
	if tp == mediaserver.ServerTypeUgreen {
		if m := strings.TrimSpace(in.Mode); m != "" {
			cfg["mode"] = m
		}
		if sm := strings.TrimSpace(in.ScanMode); sm != "" {
			cfg["scan_mode"] = sm
		}
		if in.VerifySSL != nil {
			cfg["verify_ssl"] = *in.VerifySSL
		}
	}
	out = append(out, map[string]any{
		"name":           name,
		"type":           tp,
		"enabled":        true,
		"sync_libraries": []string{"all"},
		"config":         cfg,
	})
	return out, true, name, tp, host
}

func mergeSetupDirectory(existing []map[string]any, in setupWizardDirectoryInput) ([]map[string]any, bool) {
	dlPath := strings.TrimSpace(in.DownloadPath)
	libPath := strings.TrimSpace(in.LibraryPath)
	if dlPath == "" && libPath == "" {
		return existing, false
	}
	storage := strings.TrimSpace(in.Storage)
	if storage == "" {
		storage = "local"
	}
	libStorage := strings.TrimSpace(in.LibraryStorage)
	if libStorage == "" {
		libStorage = storage
	}
	transferType := strings.TrimSpace(in.TransferType)
	if transferType == "" {
		if storage == "local" && libStorage == "local" {
			transferType = "link"
		} else {
			transferType = "copy"
		}
	}
	name := strings.TrimSpace(in.Name)

	out := make([]map[string]any, 0, len(existing)+1)
	matchedIdx := -1
	for i, item := range existing {
		cp := cloneStringAnyMap(item)
		itemName := stringVal(cp, "name", "")
		if name != "" && strings.EqualFold(itemName, name) {
			matchedIdx = i
		} else if name == "" &&
			stringVal(cp, "storage", "local") == storage &&
			stringVal(cp, "download_path", "") == dlPath &&
			stringVal(cp, "library_storage", "local") == libStorage &&
			stringVal(cp, "library_path", "") == libPath {
			matchedIdx = i
		}
		out = append(out, cp)
	}

	if matchedIdx >= 0 {
		target := out[matchedIdx]
		target["storage"] = storage
		if dlPath != "" {
			target["download_path"] = dlPath
		}
		target["library_storage"] = libStorage
		if libPath != "" {
			target["library_path"] = libPath
		}
		target["transfer_type"] = transferType
		out[matchedIdx] = target
		return out, true
	}

	if name == "" {
		name = fmt.Sprintf("目录配置 %d", len(out)+1)
	}
	entry := map[string]any{
		"name":                    name,
		"storage":                 storage,
		"download_path":           dlPath,
		"priority":                len(out),
		"monitor_type":            "downloader",
		"monitor_mode":            "fast",
		"media_type":              "",
		"media_category":          "",
		"transfer_type":           transferType,
		"library_storage":         libStorage,
		"library_path":            libPath,
		"library_type_folder":     true,
		"library_category_folder": true,
		"renaming":                true,
		"scraping":                true,
		"notify":                  true,
		"overwrite_mode":          "size",
	}
	out = append(out, entry)
	return out, true
}

func (s *Server) loadNeoWarpRawMap(ctx context.Context) map[string]any {
	defBytes, _ := json.Marshal(DefaultMediaProxyConfig())
	out := map[string]any{}
	_ = json.Unmarshal(defBytes, &out)
	if s.deps.DB != nil {
		if raw, ok, _ := s.deps.DB.GetConfig(ctx, "NeoWarpConfig"); ok && raw != nil {
			if m, ok2 := raw.(map[string]any); ok2 {
				for k, v := range m {
					out[k] = v
				}
			}
		}
	}
	return out
}

func asStringAnyMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func buildSetupFilterPreset(presetID string) (domain.StructuredFilterProfile, bool) {
	switch strings.ToLower(strings.TrimSpace(presetID)) {
	case "4k_collect", "4k_dv_remux":
		return domain.StructuredFilterProfile{
			Name:        "4K 影音收藏",
			Description: "4K REMUX / BluRay / WEB-DL 逐级洗版，偏好杜比视界、中字与全景声",
			Enabled:     true,
			L1: domain.L1HardGates{
				BlockedResolutions: []string{"480p"},
				BlockedSources:     []string{"CAM"},
				MinSeeders:         1,
			},
			L2Tiers: []domain.L2QualityTier{
				{Name: "4K REMUX / 蓝光", Resolutions: []string{"2160p"}, Sources: []string{"Remux", "BluRay"}, VideoCodecs: []string{"HEVC"}},
				{Name: "4K WEB-DL", Resolutions: []string{"2160p"}, Sources: []string{"WEB-DL"}, VideoCodecs: []string{"HEVC"}},
				{Name: "1080p 蓝光 / WEB", Resolutions: []string{"1080p"}, Sources: []string{"Remux", "BluRay", "WEB-DL"}},
			},
			L3Weights: []domain.L3WeightRule{
				{ID: "w-dvp8", Label: "杜比视界 P8", Feature: "dvp8", Weight: 40},
				{ID: "w-zhsub", Label: "中文字幕", Feature: "chinese_sub", Weight: 35},
				{ID: "w-atmos", Label: "杜比全景声", Feature: "atmos", Weight: 20},
				{ID: "w-free", Label: "免费种", Feature: "freeleech", Weight: 15},
			},
			UpgradeMinDelta: 25,
		}, true
	case "jp_kr_drama", "webdl_fast":
		return domain.StructuredFilterProfile{
			Name:        "日韩剧追更",
			Description: "适合日剧/韩剧/美剧追更，优先熟肉中字、特效字幕与一线官组",
			Enabled:     true,
			MediaType:   "电视剧",
			L1: domain.L1HardGates{
				BlockedResolutions: []string{"480p"},
				BlockedSources:     []string{"CAM", "DVDRip"},
				RequireChineseSub:  true,
				MinSeeders:         1,
			},
			L2Tiers: []domain.L2QualityTier{
				{Name: "4K WEB-DL", Resolutions: []string{"2160p"}, Sources: []string{"WEB-DL"}},
				{Name: "1080p WEB-DL / 蓝光", Resolutions: []string{"1080p"}, Sources: []string{"WEB-DL", "BluRay"}},
				{Name: "1080p 通用兜底", Resolutions: []string{"1080p"}},
			},
			L3Weights: []domain.L3WeightRule{
				{ID: "w-effect", Label: "特效字幕", Feature: "effect_sub", Weight: 30},
				{ID: "w-zhsub", Label: "中文字幕", Feature: "chinese_sub", Weight: 25},
				{ID: "w-official", Label: "官组/官种", Feature: "official", Weight: 20},
				{ID: "w-free", Label: "免费种", Feature: "freeleech", Weight: 10},
			},
			UpgradeMinDelta: 20,
		}, true
	case "anime":
		return domain.StructuredFilterProfile{
			Name:        "动漫番剧",
			Description: "适合日漫番剧追更与 BD 洗版，优先简繁特效字幕与知名字幕组",
			Enabled:     true,
			MediaType:   "电视剧",
			L1: domain.L1HardGates{
				BlockedResolutions: []string{"480p"},
				BlockedSources:     []string{"CAM"},
				MinSeeders:         1,
			},
			L2Tiers: []domain.L2QualityTier{
				{Name: "BD 蓝光洗版档", Resolutions: []string{"2160p", "1080p"}, Sources: []string{"BluRay", "Remux"}},
				{Name: "1080p WEB 新番档", Resolutions: []string{"1080p"}, Sources: []string{"WEB-DL"}},
				{Name: "番剧通用兜底"},
			},
			L3Weights: []domain.L3WeightRule{
				{ID: "w-effect", Label: "特效字幕", Feature: "effect_sub", Weight: 35},
				{ID: "w-zhsub", Label: "中文字幕", Feature: "chinese_sub", Weight: 30},
				{ID: "w-team", Label: "知名番剧字幕组", Feature: "team:LoliHouse|VCB-Studio|Nekomoe|ANi|Sakurato|Snow-Raws", Weight: 25},
				{ID: "w-flac", Label: "FLAC 无损音轨", Feature: "flac", Weight: 15},
			},
			UpgradeMinDelta: 20,
		}, true
	case "slim_1080p", "compact_1080p":
		return domain.StructuredFilterProfile{
			Name:        "省流 1080P",
			Description: "控制硬盘空间占用，仅收 1080p 资源并限制单集最大体积",
			Enabled:     true,
			L1: domain.L1HardGates{
				BlockedResolutions:  []string{"2160p", "480p"},
				BlockedSources:      []string{"CAM", "Remux"},
				MinSeeders:          1,
				MaxSizeGBPerEpisode: 5,
			},
			L2Tiers: []domain.L2QualityTier{
				{Name: "1080p HEVC 优选", Resolutions: []string{"1080p"}, Sources: []string{"WEB-DL", "BluRay"}, VideoCodecs: []string{"HEVC"}},
				{Name: "1080p 通用档", Resolutions: []string{"1080p"}},
			},
			L3Weights: []domain.L3WeightRule{
				{ID: "w-zhsub", Label: "中文字幕", Feature: "chinese_sub", Weight: 35},
				{ID: "w-hevc", Label: "HEVC", Feature: "hevc", Weight: 15},
				{ID: "w-free", Label: "免费种", Feature: "freeleech", Weight: 15},
			},
			UpgradeMinDelta: 20,
		}, true
	default:
		return domain.StructuredFilterProfile{}, false
	}
}

func mergeSetupFilterProfile(existing []domain.StructuredFilterProfile, tpl domain.StructuredFilterProfile) ([]domain.StructuredFilterProfile, bool) {
	out := make([]domain.StructuredFilterProfile, len(existing))
	copy(out, existing)
	for i := range out {
		if strings.EqualFold(strings.TrimSpace(out[i].Name), strings.TrimSpace(tpl.Name)) {
			if out[i].Enabled {
				return out, false
			}
			out[i].Enabled = true
			return out, true
		}
	}
	out = append(out, tpl)
	return out, true
}

// handleTestSetupWizardTarget 支持在向导保存前即时检测下载器或媒体服务器连通性与认证状态。
func (s *Server) handleTestSetupWizardTarget(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req setupWizardTestRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "测试请求格式无效")
		return
	}
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	host := strings.TrimSpace(req.Host)
	name := strings.TrimSpace(req.Name)
	tp := strings.ToLower(strings.TrimSpace(req.Type))
	username := strings.TrimSpace(req.Username)
	password := strings.TrimSpace(req.Password)
	apiKey := strings.TrimSpace(req.APIKey)

	switch kind {
	case "downloader":
		// 若凭证未填或为掩码占位符，从库中同名既有实例无损补齐真实凭据再探测
		if name != "" {
			for _, item := range s.loadConfigMapSlice(ctx, "Downloaders") {
				if strings.EqualFold(stringVal(item, "name", ""), name) {
					if host == "" {
						host = mapNestedString(item, "host")
					}
					if tp == "" {
						tp = strings.ToLower(stringVal(item, "type", ""))
					}
					if username == "" {
						username = mapNestedString(item, "username")
					}
					if password == "" || isMaskedInputPlaceholder(password) {
						password = mapNestedString(item, "password")
					}
					if apiKey == "" || isMaskedInputPlaceholder(apiKey) {
						apiKey = mapNestedString(item, "apikey")
						if apiKey == "" {
							apiKey = mapNestedString(item, "api_key")
						}
					}
					break
				}
			}
		}
		if tp == "" {
			tp = downloader.TypeQBittorrent
		}
		if host == "" || (!strings.HasPrefix(host, "http://") && !strings.HasPrefix(host, "https://")) {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "请填写以 http:// 或 https:// 开头的下载器访问地址"})
			return
		}
		drv, err := downloader.NewDriver(downloader.InstanceConfig{
			Name:     name,
			Type:     tp,
			Host:     host,
			Username: username,
			Password: password,
			APIKey:   apiKey,
			Enabled:  true,
			Timeout:  6 * time.Second,
		}, nil)
		if err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "初始化下载器驱动失败: " + err.Error()})
			return
		}
		start := time.Now()
		testCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
		ver, err := drv.Ping(testCtx)
		if err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "连接下载器失败: " + err.Error()})
			return
		}
		msg := "下载器连接与认证正常"
		if strings.TrimSpace(ver) != "" {
			msg += " (" + strings.TrimSpace(ver) + ")"
		}
		writeJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Message: msg,
			Data: map[string]any{
				"ok":         true,
				"version":    ver,
				"latency_ms": time.Since(start).Milliseconds(),
			},
		})

	case "mediaserver":
		mode := strings.TrimSpace(req.Mode)
		scanMode := strings.TrimSpace(req.ScanMode)
		verifySSL := req.VerifySSL
		if name != "" {
			for _, item := range s.loadConfigMapSlice(ctx, "MediaServers") {
				if strings.EqualFold(stringVal(item, "name", ""), name) {
					if host == "" {
						host = mapNestedString(item, "host")
					}
					if tp == "" {
						tp = strings.ToLower(stringVal(item, "type", ""))
					}
					if username == "" {
						username = mapNestedString(item, "username")
					}
					if password == "" || isMaskedInputPlaceholder(password) {
						password = mapNestedString(item, "password")
					}
					if apiKey == "" || isMaskedInputPlaceholder(apiKey) {
						apiKey = mapNestedString(item, "apikey")
						if apiKey == "" {
							apiKey = mapNestedString(item, "token")
						}
					}
					if mode == "" {
						mode = mapNestedString(item, "mode")
					}
					if scanMode == "" {
						scanMode = mapNestedString(item, "scan_mode")
					}
					if verifySSL == nil {
						if cfgMap := asStringAnyMap(item["config"]); cfgMap != nil {
							if rv, ok := cfgMap["verify_ssl"]; ok && rv != nil {
								b := asBoolValue(rv)
								verifySSL = &b
							}
						}
					}
					break
				}
			}
		}
		if tp == "" {
			tp = mediaserver.ServerTypeEmby
		}
		if host == "" || (!strings.HasPrefix(host, "http://") && !strings.HasPrefix(host, "https://")) {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "请填写以 http:// 或 https:// 开头的媒体服务器地址"})
			return
		}
		scfg := mediaserver.ServerConfig{
			Name:           name,
			Type:           tp,
			Host:           host,
			APIKey:         apiKey,
			Username:       username,
			Password:       password,
			Mode:           mode,
			ScanMode:       scanMode,
			VerifySSL:      verifySSL,
			Enabled:        true,
			RequestTimeout: 8 * time.Second,
		}
		var cli mediaserver.ServerClient
		switch tp {
		case mediaserver.ServerTypeEmby:
			cli = mediaserver.NewEmbyClient(scfg)
		case mediaserver.ServerTypeJellyfin:
			cli = mediaserver.NewJellyfinClient(scfg)
		case mediaserver.ServerTypePlex:
			cli = mediaserver.NewPlexClient(scfg)
		case mediaserver.ServerTypeUgreen:
			cli = mediaserver.NewUgreenClient(scfg)
		default:
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "不支持的媒体服务器类型: " + tp})
			return
		}
		start := time.Now()
		testCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		libs, err := cli.GetLibraries(testCtx)
		if err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "连接媒体服务器失败: " + err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Message: fmt.Sprintf("媒体服务器连接正常（共 %d 个媒体库）", len(libs)),
			Data: map[string]any{
				"ok":         true,
				"libraries":  len(libs),
				"latency_ms": time.Since(start).Milliseconds(),
			},
		})

	default:
		writeDetailError(w, http.StatusBadRequest, "不支持的测试目标类型")
	}
}

// validateStaticGitHubProxyPrefix 对系统设置 GITHUB_PROXY 执行静态安全校验（零外网 DNS 依赖，防 URL 注入与明显内网 SSRF）。
func validateStaticGitHubProxyPrefix(ctx context.Context, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return fmt.Errorf("GITHUB_PROXY 必须是有效的 http:// 或 https:// 地址: %q", raw)
	}
	if u.User != nil {
		return errors.New("GITHUB_PROXY 禁止包含用户名或密码凭据")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("GITHUB_PROXY 禁止包含查询参数或锚点片段")
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return errors.New("GITHUB_PROXY 安全策略拦截：禁止配置本机或内网域名")
	}
	if addr, perr := netip.ParseAddr(host); perr == nil {
		unmapped := addr.Unmap()
		if domain.IsBlockedExternalIP(ctx, net.IP(unmapped.AsSlice())) {
			return fmt.Errorf("GITHUB_PROXY 安全策略拦截：目标地址 %s 属于受限内网/保留网段", unmapped.String())
		}
		return nil
	}
	if ip := net.ParseIP(host); ip != nil {
		if domain.IsBlockedExternalIP(ctx, ip) {
			return fmt.Errorf("GITHUB_PROXY 安全策略拦截：目标地址 %s 属于受限内网/保留网段", ip.String())
		}
		return nil
	}
	if domain.IsNonCanonicalNumericIPv4Host(host) {
		return fmt.Errorf("GITHUB_PROXY 安全策略拦截：禁止非规范数字 IP 主机名 %q", u.Hostname())
	}
	return nil
}
