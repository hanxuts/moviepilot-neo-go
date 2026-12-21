package api

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

// registerPluginEcosystemRoutes 注册阶段 A6 透明代理与阶段 C3 插件源/安装/授权/回滚/卸载路由。
func (s *Server) registerPluginEcosystemRoutes() {
	// A6：短时代理签名签发（按目标路由 min_role 鉴权，user 路径允许普通登录用户签发）
	s.mux.HandleFunc("POST /api/v1/plugin/proxy-sign", s.RequireUser(s.handlePluginProxySign))

	// A6：透明 HTTP 代理（Go ServeMux 的 GET 自动涵盖 HEAD；支持全部 HTTP 方法、流式 Multipart、默认 admin / 放宽 user / ?sig= 短时签名）
	for _, m := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
		s.mux.HandleFunc(m+" /api/v1/plugin/proxy/{id}/{rest...}", s.handlePluginProxy)
	}

	// Stage B：115 5 分钟短时 Range 流代理端点（GET 自动涵盖 HEAD；仅校验 HMAC 短时令牌，115 Cookie 永不出宿主）
	s.mux.HandleFunc("GET /api/v1/plugin/storage-stream", s.handlePluginStorageStream)

	// 轻量只读媒体库社区沙箱安全封面代理端点（GET 自动涵盖 HEAD；仅校验 HMAC 短时令牌，无 Cookie / 无 allow-same-origin 沙箱可直接 <img src> 加载）
	s.mux.HandleFunc("GET /api/v1/plugin/artwork", s.handlePluginArtwork)

	// 沙箱 iframe 静态资产签名路径前缀（仅校验绑定单插件的 HMAC 资产令牌，支持 opaque origin 子资源加载）
	s.mux.HandleFunc("GET /api/v1/plugin/assets-signed/{token}/{id}/{rest...}", s.handlePluginSignedAsset)
	// 社区沙箱 iframe 官方零依赖 postMessage Bridge 客户端 SDK（公共只读脚本，同时兼容 /plugin-bridge.js 别名）
	s.mux.HandleFunc("GET /api/v1/plugin/bridge.js", s.handlePluginBridgeJS)
	s.mux.HandleFunc("GET /plugin-bridge.js", s.handlePluginBridgeJS)

	// C3：去中心化源管理、安装、本地导入、授权审批、回滚、卸载 —— 全部强制 RequireInteractiveAdmin（严禁 API_TOKEN）
	s.mux.HandleFunc("GET /api/v1/plugin/registries", s.RequireInteractiveAdmin(s.handleListPluginRegistries))
	s.mux.HandleFunc("POST /api/v1/plugin/registries", s.RequireInteractiveAdmin(s.handleAddOrUpdatePluginRegistry))
	s.mux.HandleFunc("DELETE /api/v1/plugin/registries", s.RequireInteractiveAdmin(s.handleDeletePluginRegistry))
	s.mux.HandleFunc("DELETE /api/v1/plugin/registries/{id}", s.RequireInteractiveAdmin(s.handleDeletePluginRegistry))
	s.mux.HandleFunc("GET /api/v1/plugin/registries/catalog", s.RequireInteractiveAdmin(s.handlePluginRegistriesCatalog))

	s.mux.HandleFunc("POST /api/v1/plugin/install/inspect", s.RequireInteractiveAdmin(s.handleInspectPluginInstall))
	s.mux.HandleFunc("POST /api/v1/plugin/install", s.RequireInteractiveAdmin(s.handleInstallPlugin))
	s.mux.HandleFunc("POST /api/v1/plugin/install/upload", s.RequireInteractiveAdmin(s.handleUploadPluginArchive))

	s.mux.HandleFunc("POST /api/v1/plugin/{id}/grants", s.RequireInteractiveAdmin(s.handleUpdatePluginGrants))
	s.mux.HandleFunc("POST /api/v1/plugin/{id}/rollback", s.RequireInteractiveAdmin(s.handleRollbackPlugin))
	s.mux.HandleFunc("DELETE /api/v1/plugin/{id}", s.RequireInteractiveAdmin(s.handleUninstallPlugin))
}

//go:embed plugin_bridge.js
var pluginBridgeJS []byte

func (s *Server) handlePluginBridgeJS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	_, _ = w.Write(pluginBridgeJS)
}

func (s *Server) handlePluginSignedAsset(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.PathValue("token"))
	id := strings.TrimSpace(r.PathValue("id"))
	rest := strings.TrimSpace(r.PathValue("rest"))
	if s.deps.PluginManager == nil || !s.deps.PluginManager.VerifyAssetToken(id, token) {
		writeDetailError(w, http.StatusUnauthorized, "无效或已过期的插件资产令牌")
		return
	}
	// 实时二次校验 ui:esm 权限，确保管理员撤销授权后尚未过期的短时资产令牌立即失效（Fail-Closed 403）
	s.deps.PluginManager.ServeAsset(w, r, id, rest)
}

// ==================== A6：透明代理与短时签名 ====================

func (s *Server) handlePluginProxySign(w http.ResponseWriter, r *http.Request) {
	if s.deps.PluginManager == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "插件宿主未启用")
		return
	}
	p, _ := PrincipalFromContext(r.Context())
	var req struct {
		PluginID   string `json:"plugin_id"`
		Path       string `json:"path"`
		RestPath   string `json:"rest_path,omitempty"`
		TTLSeconds int    `json:"ttl_seconds,omitempty"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "签名请求参数无效")
		return
	}
	pluginID := strings.TrimSpace(req.PluginID)
	restPath := strings.TrimSpace(req.Path)
	if restPath == "" {
		restPath = strings.TrimSpace(req.RestPath)
	}
	if pluginID == "" {
		writeDetailError(w, http.StatusBadRequest, "plugin_id 不能为空")
		return
	}

	minRole, enabled, err := s.deps.PluginManager.ResolveProxyMinRole(pluginID, restPath)
	if err != nil {
		writeDetailError(w, http.StatusNotFound, err.Error())
		return
	}
	if !enabled {
		writeDetailError(w, http.StatusForbidden, fmt.Sprintf("插件 %s 未启用 HTTP 透明代理", pluginID))
		return
	}
	isSuper := p.IsAdmin()
	if !isSuper && minRole != "user" {
		writeDetailError(w, http.StatusForbidden, "当前用户无权为管理员专属代理路径签发访问令牌")
		return
	}
	role := "user"
	if isSuper {
		role = "admin"
	}
	username := ""
	if p != nil && p.User != nil {
		username = p.User.Name
	}
	ttl := time.Duration(req.TTLSeconds) * time.Second
	res, err := s.deps.PluginManager.SignProxyURL(pluginID, restPath, pluginhost.ProxyActor{
		Username:    username,
		Role:        role,
		IsSuperuser: isSuper,
		TraceID:     logging.TraceIDFromContext(r.Context()),
	}, ttl)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: res})
}

func (s *Server) handlePluginProxy(w http.ResponseWriter, r *http.Request) {
	if s.deps.PluginManager == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "插件宿主未启用")
		return
	}
	pluginID := strings.TrimSpace(r.PathValue("id"))
	restPath := strings.TrimLeft(r.PathValue("rest"), "/")
	traceID := logging.TraceIDFromContext(r.Context())

	// 1. 若携带短时签名 ?sig=，仅允许只读 GET/HEAD 验签放行（用于 <img>、iframe 资产与浏览器直下），禁止重放为写方法
	if sig := strings.TrimSpace(r.URL.Query().Get("sig")); sig != "" {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeDetailError(w, http.StatusForbidden, "插件代理短时签名仅允许 GET/HEAD 只读请求，禁止用于写操作")
			return
		}
		actor, ok := s.deps.PluginManager.VerifyProxySignatureWithQuery(r.Method, pluginID, restPath, r.URL.RawQuery, sig)
		if !ok {
			writeDetailError(w, http.StatusUnauthorized, "无效或已过期的插件代理签名")
			return
		}
		actor.TraceID = traceID
		s.deps.PluginManager.ServeProxy(w, r, pluginID, restPath, actor)
		return
	}

	// 2. 先查询目标路径允许的最低角色（不存在或未启用时默认要求 admin 鉴权，防未认证探测）
	minRole, enabled, resolveErr := s.deps.PluginManager.ResolveProxyMinRole(pluginID, restPath)
	requireAdmin := true
	if resolveErr == nil && enabled && minRole == "user" {
		requireAdmin = false
	}

	p, status, msg := s.authenticateRequest(w, r, requireAdmin, false)
	if status != 0 {
		if status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
		writeDetailError(w, status, msg)
		return
	}
	if resolveErr != nil {
		writeDetailError(w, http.StatusNotFound, resolveErr.Error())
		return
	}
	if !enabled {
		writeDetailError(w, http.StatusForbidden, fmt.Sprintf("插件 %s 未启用 HTTP 透明代理", pluginID))
		return
	}

	isSuper := p.IsAdmin()
	role := "user"
	if isSuper {
		role = "admin"
	}
	username := ""
	if p != nil && p.User != nil {
		username = p.User.Name
	}
	s.deps.PluginManager.ServeProxy(w, r, pluginID, restPath, pluginhost.ProxyActor{
		Username:    username,
		Role:        role,
		IsSuperuser: isSuper,
		TraceID:     traceID,
	})
}

// ==================== Stage B：115 5 分钟短时 Range 流转发端点 ====================

func (s *Server) handlePluginStorageStream(w http.ResponseWriter, r *http.Request) {
	secret := ""
	if s.deps.Config != nil && s.deps.Config.Bootstrap != nil {
		secret = s.deps.Config.Bootstrap.ResourceSecretKey
	}
	claims, ok := VerifyPluginStorageStreamToken(secret, r.URL.Query().Get("token"))
	if !ok {
		writeDetailError(w, http.StatusForbidden, "无效或已过期的短时存储流令牌")
		return
	}
	if s.deps.Cloud115 == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "115 存储客户端未配置")
		return
	}
	link, err := s.deps.Cloud115.ResolveDirectLink(r.Context(), domain.CloudLinkRequest{
		StorageSlug: claims.Storage,
		PickCode:    claims.PickCode,
		CloudPath:   claims.Path,
		Priority:    domain.QoSP1Transfer,
	})
	if err != nil {
		writeDetailError(w, http.StatusBadGateway, "解析云端流失败")
		return
	}
	res, err := proxyCloudDirectLinkStream(r.Context(), nil, link, r.Header.Get("Range"), claims.Name)
	if err != nil {
		writeDetailError(w, http.StatusBadGateway, err.Error())
		return
	}
	defer res.Stream.Close()

	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Accept-Ranges", "bytes")
	if res.ContentType != "" {
		w.Header().Set("Content-Type", res.ContentType)
	} else {
		w.Header().Set("Content-Type", "application/octet-stream")
	}
	if res.ContentRange != "" {
		w.Header().Set("Content-Range", res.ContentRange)
	}
	if res.Size > 0 {
		w.Header().Set("Content-Length", fmt.Sprintf("%d", res.Size))
	}
	code := res.StatusCode
	if code == 0 {
		code = http.StatusOK
	}
	w.WriteHeader(code)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, res.Stream)
	}
}

// ==================== C3：去中心化插件源与目录 ====================

func (s *Server) handleListPluginRegistries(w http.ResponseWriter, r *http.Request) {
	if s.deps.PluginManager == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "插件宿主未启用")
		return
	}
	regs, proxy, err := s.deps.PluginManager.ListRegistries(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, err.Error())
		return
	}
	effectiveProxy, proxySource := s.deps.PluginManager.GetEffectiveDownloadProxy(r.Context())
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data: map[string]any{
			"registries":               regs,
			"download_proxy":           proxy,
			"effective_download_proxy": effectiveProxy,
			"download_proxy_source":    proxySource,
		},
	})
}

func (s *Server) handleAddOrUpdatePluginRegistry(w http.ResponseWriter, r *http.Request) {
	if s.deps.PluginManager == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "插件宿主未启用")
		return
	}
	var req struct {
		ID            string  `json:"id,omitempty"`
		Name          string  `json:"name,omitempty"`
		URL           string  `json:"url,omitempty"`
		Enabled       *bool   `json:"enabled,omitempty"`
		DownloadProxy *string `json:"download_proxy,omitempty"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "请求参数无效")
		return
	}
	ctx := r.Context()
	if strings.TrimSpace(req.URL) == "" && req.DownloadProxy == nil {
		writeDetailError(w, http.StatusBadRequest, "必须提供插件源 url 或 download_proxy")
		return
	}

	var regSrc *pluginhost.RegistrySource
	if strings.TrimSpace(req.URL) != "" {
		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		}
		regSrc = &pluginhost.RegistrySource{
			ID:              req.ID,
			Name:            req.Name,
			URL:             req.URL,
			Enabled:         enabled,
			EnabledOverride: req.Enabled,
		}
	}
	// BUG-077 & BUG-168：先全量校验插件源与下载代理再原子持久化，并精确尊重显式 enabled=false
	added, err := s.deps.PluginManager.SaveRegistryAndProxy(ctx, regSrc, req.DownloadProxy)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}

	regs, proxy, _ := s.deps.PluginManager.ListRegistries(ctx)
	effectiveProxy, proxySource := s.deps.PluginManager.GetEffectiveDownloadProxy(ctx)
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "插件源设置已保存",
		Data: map[string]any{
			"registry":                 added,
			"registries":               regs,
			"download_proxy":           proxy,
			"effective_download_proxy": effectiveProxy,
			"download_proxy_source":    proxySource,
		},
	})
}

func (s *Server) handleDeletePluginRegistry(w http.ResponseWriter, r *http.Request) {
	if s.deps.PluginManager == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "插件宿主未启用")
		return
	}
	ctx := r.Context()
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		id = strings.TrimSpace(r.URL.Query().Get("id"))
	}
	rawURL := strings.TrimSpace(r.URL.Query().Get("url"))
	if id == "" && rawURL == "" {
		writeDetailError(w, http.StatusBadRequest, "缺少插件源 id 或 url")
		return
	}

	err := error(nil)
	removed := false
	if id != "" {
		err = s.deps.PluginManager.RemoveRegistry(ctx, id)
		if err == nil {
			removed = true
		}
	}
	// 兼容前端传 url（或 id 实为 url）删除；BUG-203：未知 URL 必须返回 404，不得返回假成功
	if !removed && rawURL != "" {
		regs, _, _ := s.deps.PluginManager.ListRegistries(ctx)
		targetID := ""
		normWant := strings.TrimRight(rawURL, "/")
		for _, reg := range regs {
			if strings.TrimRight(strings.TrimSpace(reg.URL), "/") == normWant {
				targetID = reg.ID
				break
			}
		}
		if targetID == "" {
			writeDetailError(w, http.StatusNotFound, "未找到匹配该 URL 的插件源")
			return
		}
		err = s.deps.PluginManager.RemoveRegistry(ctx, targetID)
		if err == nil {
			removed = true
		}
	}
	if err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "不存在") {
			status = http.StatusNotFound
		}
		writeDetailError(w, status, err.Error())
		return
	}
	if !removed {
		writeDetailError(w, http.StatusNotFound, "插件源不存在")
		return
	}
	regs, proxy, _ := s.deps.PluginManager.ListRegistries(ctx)
	effectiveProxy, proxySource := s.deps.PluginManager.GetEffectiveDownloadProxy(ctx)
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "插件源已移除",
		Data: map[string]any{
			"registries":               regs,
			"download_proxy":           proxy,
			"effective_download_proxy": effectiveProxy,
			"download_proxy_source":    proxySource,
		},
	})
}

func (s *Server) handlePluginRegistriesCatalog(w http.ResponseWriter, r *http.Request) {
	if s.deps.PluginManager == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "插件宿主未启用")
		return
	}
	cat, err := s.deps.PluginManager.FetchCatalog(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusBadGateway, err.Error())
		return
	}
	if filterReg := strings.TrimSpace(r.URL.Query().Get("registry_id")); filterReg != "" && cat != nil {
		filtered := make([]pluginhost.CatalogPluginItem, 0, len(cat.Plugins))
		for _, p := range cat.Plugins {
			if strings.EqualFold(p.RegistryID, filterReg) {
				filtered = append(filtered, p)
			}
		}
		cat.Plugins = filtered
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data:    cat,
	})
}

// ==================== C3：安装预检、源安装、本地归档导入、授权、回滚、卸载 ====================

func (s *Server) handleInspectPluginInstall(w http.ResponseWriter, r *http.Request) {
	if s.deps.PluginManager == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "插件宿主未启用")
		return
	}
	var req pluginhost.InspectInstallRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "预检请求参数无效")
		return
	}
	res, err := s.deps.PluginManager.InspectInstall(r.Context(), req)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data:    res,
	})
}

func (s *Server) handleInstallPlugin(w http.ResponseWriter, r *http.Request) {
	if s.deps.PluginManager == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "插件宿主未启用")
		return
	}
	p, _ := PrincipalFromContext(r.Context())
	var req struct {
		RegistryID           string   `json:"registry_id"`
		PluginID             string   `json:"plugin_id"`
		ConfirmedPermissions []string `json:"confirmed_permissions"`
		GrantedPermissions   []string `json:"granted_permissions"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "安装请求参数无效")
		return
	}
	perms := req.ConfirmedPermissions
	if len(perms) == 0 && len(req.GrantedPermissions) > 0 {
		perms = req.GrantedPermissions
	}
	actor := ""
	if p != nil && p.User != nil {
		actor = p.User.Name
	}
	detail, err := s.deps.PluginManager.Install(r.Context(), pluginhost.InstallRequest{
		RegistryID:           req.RegistryID,
		PluginID:             req.PluginID,
		ConfirmedPermissions: perms,
		Actor:                actor,
	})
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, pluginhost.ErrPluginInstallInProgress) {
			status = http.StatusConflict
		}
		writeDetailError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: fmt.Sprintf("插件 %s v%s 安装并启动成功", detail.Name, detail.Version),
		Data:    detail,
	})
}

func (s *Server) handleUploadPluginArchive(w http.ResponseWriter, r *http.Request) {
	if s.deps.PluginManager == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "插件宿主未启用")
		return
	}
	// 限制本地包上传最大 130 MB，防内存/磁盘放大攻击
	r.Body = http.MaxBytesReader(w, r.Body, 130<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeDetailError(w, http.StatusBadRequest, "解析插件包上传表单失败: "+err.Error())
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, "缺少插件归档字段 file")
		return
	}
	defer file.Close()

	origName := "plugin.tar.gz"
	if header != nil && strings.TrimSpace(header.Filename) != "" {
		origName = header.Filename
	}

	tmpF, err := os.CreateTemp("", "mp-plugin-upload-*")
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "创建上传临时文件失败")
		return
	}
	tmpPath := tmpF.Name()
	defer os.Remove(tmpPath)

	if _, err := io.Copy(tmpF, io.LimitReader(file, (130<<20)+1)); err != nil {
		_ = tmpF.Close()
		writeDetailError(w, http.StatusBadRequest, "读取上传插件包失败: "+err.Error())
		return
	}
	if err := tmpF.Close(); err != nil {
		writeDetailError(w, http.StatusInternalServerError, "落盘上传插件包失败")
		return
	}

	inspectOnly := parseBoolFlag(r.FormValue("inspect_only")) || parseBoolFlag(r.URL.Query().Get("inspect_only"))
	if inspectOnly {
		res, err := s.deps.PluginManager.InspectArchive(r.Context(), tmpPath, origName)
		if err != nil {
			writeDetailError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Data:    res,
		})
		return
	}

	perms := parsePermissionsFormValue(r.FormValue("confirmed_permissions"))
	if len(perms) == 0 {
		perms = parsePermissionsFormValue(r.FormValue("granted_permissions"))
	}
	p, _ := PrincipalFromContext(r.Context())
	actor := ""
	if p != nil && p.User != nil {
		actor = p.User.Name
	}
	detail, err := s.deps.PluginManager.InstallFromArchive(r.Context(), tmpPath, origName, perms, actor)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, pluginhost.ErrPluginInstallInProgress) {
			status = http.StatusConflict
		}
		writeDetailError(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: fmt.Sprintf("本地插件包 %s v%s 导入并启动成功", detail.Name, detail.Version),
		Data:    detail,
	})
}

func parsePermissionsFormValue(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var arr []string
	if strings.HasPrefix(raw, "[") {
		if err := json.Unmarshal([]byte(raw), &arr); err == nil {
			return arr
		}
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (s *Server) handleUpdatePluginGrants(w http.ResponseWriter, r *http.Request) {
	if s.deps.PluginManager == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "插件宿主未启用")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if err := pluginhost.ValidatePluginID(id); err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	var req struct {
		Granted              []string `json:"granted"`
		GrantedPermissions   []string `json:"granted_permissions"`
		ConfirmedPermissions []string `json:"confirmed_permissions"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "授权请求参数无效")
		return
	}
	perms := req.Granted
	if perms == nil {
		perms = req.GrantedPermissions
	}
	if perms == nil {
		perms = req.ConfirmedPermissions
	}
	if perms == nil {
		perms = []string{}
	}
	p, _ := PrincipalFromContext(r.Context())
	actor := ""
	if p != nil && p.User != nil {
		actor = p.User.Name
	}
	rec, err := s.deps.PluginManager.UpdatePluginGrants(r.Context(), id, perms, actor)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	detail := s.deps.PluginManager.GetPluginDetail(id)
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: "插件权限授权快照已更新",
		Data: map[string]any{
			"grant":  rec,
			"plugin": detail,
		},
	})
}

func (s *Server) handleRollbackPlugin(w http.ResponseWriter, r *http.Request) {
	if s.deps.PluginManager == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "插件宿主未启用")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if err := pluginhost.ValidatePluginID(id); err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	var req struct {
		Version string `json:"version,omitempty"`
	}
	// 允许空请求体（默认回滚到最近上一版本）
	if r.Body != nil {
		_ = decodeJSONBody(r, &req)
	}
	detail, err := s.deps.PluginManager.Rollback(r.Context(), id, req.Version)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: fmt.Sprintf("插件 %s 已回滚至版本 %s", detail.Name, detail.Version),
		Data:    detail,
	})
}

func (s *Server) handleUninstallPlugin(w http.ResponseWriter, r *http.Request) {
	if s.deps.PluginManager == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "插件宿主未启用")
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if err := pluginhost.ValidatePluginID(id); err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	purgeData := parseBoolFlag(r.URL.Query().Get("purge_data"))
	res, err := s.deps.PluginManager.Uninstall(r.Context(), id, purgeData)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: fmt.Sprintf("插件 %s 已卸载", res.PluginID),
		Data:    res,
	})
}
