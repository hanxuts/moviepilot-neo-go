package pluginhost

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	// MaxStorageWriteBytes 限制插件通过 /host/v1/storage/write 写入的单文件大小上限（20 MB）。
	MaxStorageWriteBytes = 20 << 20
	// MaxCrossPluginCallDepth 限制跨插件 RPC 嵌套调用最大深度。
	MaxCrossPluginCallDepth = 4
	// CrossPluginCallTimeout 限制单次跨插件 RPC 调用超时上限。
	CrossPluginCallTimeout = 30 * time.Second
)

// allowedStorageWriteExts 严格限定 /host/v1/storage/write 允许写入的字幕/封面/NFO 扩展名白名单。
var allowedStorageWriteExts = map[string]struct{}{
	".srt":  {},
	".ass":  {},
	".ssa":  {},
	".vtt":  {},
	".sup":  {},
	".sub":  {},
	".idx":  {},
	".jpg":  {},
	".png":  {},
	".webp": {},
	".nfo":  {},
}

// memoryKVConfigStore 在未注入 DB 存储时提供线程安全的内存回退（便于单测与无状态演练）。
type memoryKVConfigStore struct {
	mu      sync.RWMutex
	kv      map[string]map[string]any
	configs map[string]map[string]any
	sysCfg  map[string]any
}

func newMemoryKVConfigStore() *memoryKVConfigStore {
	return &memoryKVConfigStore{
		kv:      make(map[string]map[string]any),
		configs: make(map[string]map[string]any),
		sysCfg:  make(map[string]any),
	}
}

func (m *memoryKVConfigStore) GetPluginData(pluginID, key string) (any, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ns, ok := m.kv[pluginID]
	if !ok {
		return nil, false
	}
	v, exists := ns[key]
	return v, exists
}

func (m *memoryKVConfigStore) SetPluginData(pluginID, key string, value any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.kv[pluginID] == nil {
		m.kv[pluginID] = make(map[string]any)
	}
	m.kv[pluginID][key] = value
}

func (m *memoryKVConfigStore) DeletePluginData(pluginID, key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if ns, ok := m.kv[pluginID]; ok {
		delete(ns, key)
	}
}

func (m *memoryKVConfigStore) DeleteAllPluginData(pluginID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.kv, pluginID)
}

func (m *memoryKVConfigStore) GetPluginConfig(pluginID string) map[string]any {
	m.mu.RLock()
	defer m.mu.RUnlock()
	raw := m.configs[pluginID]
	if raw == nil {
		return map[string]any{}
	}
	cp := make(map[string]any, len(raw))
	for k, v := range raw {
		cp[k] = v
	}
	return cp
}

func (m *memoryKVConfigStore) SavePluginConfig(pluginID string, cfg map[string]any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make(map[string]any, len(cfg))
	for k, v := range cfg {
		cp[k] = v
	}
	m.configs[pluginID] = cp
}

func (m *memoryKVConfigStore) DeletePluginConfig(pluginID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.configs, pluginID)
}

func (m *memoryKVConfigStore) GetSystemConfig(key string) (any, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	v, ok := m.sysCfg[key]
	return v, ok
}

func (m *memoryKVConfigStore) SetSystemConfig(key string, val any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sysCfg[key] = val
}

func (m *memoryKVConfigStore) DeleteSystemConfig(key string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.sysCfg, key)
}

// HostFeatures 返回当前宿主实例支持并已装配的运行时能力特性清单（按字典序稳定返回）。
// 插件可通过 InitRequest.HostFeatures 或 GET /host/v1/capabilities 探测并优雅降级，
// 避免为单个增量能力一刀切提高 min_core_version 导致老宿主无法安装普通修复版本。
func (m *Manager) HostFeatures() []string {
	if m == nil {
		return nil
	}
	features := []string{
		pluginsdk.HostFeatureCapabilitiesEndpoint,
		pluginsdk.HostFeatureCrossPluginRPC,
		pluginsdk.HostFeatureEpisodeRemapHook,
		pluginsdk.HostFeatureTransferRenameHook,
		pluginsdk.HostFeatureUIESMCSS,
	}
	if m.caps.Sites != nil {
		if _, ok := m.caps.Sites.(SiteProfileProvider); ok {
			features = append(features, pluginsdk.HostFeatureSiteFetch, pluginsdk.HostFeatureSiteFetchAPI)
		}
	}
	if m.caps.Subscribes != nil {
		features = append(features, pluginsdk.HostFeatureSubscribeSkipNotify)
		if _, ok := m.caps.Subscribes.(SubscribeControlGateway); ok {
			features = append(features, pluginsdk.HostFeatureSubscribeControl)
		}
	}
	if m.caps.Library != nil {
		features = append(features, pluginsdk.HostFeatureLibraryLite)
	}
	if m.caps.TransferSafety != nil {
		features = append(features, pluginsdk.HostFeatureTransferSafetyPaging)
	}
	if m.caps.NetFetch != nil {
		features = append(features, pluginsdk.HostFeatureNetFetch)
	}
	if m.caps.Storage != nil {
		features = append(features, pluginsdk.HostFeatureStorageBridge)
	}
	if m.caps.MediaRecognize != nil {
		features = append(features, pluginsdk.HostFeatureMediaRecognize)
	}
	if m.caps.MediaServerRefresh != nil {
		features = append(features, pluginsdk.HostFeatureMediaServerRefresh)
	}
	if m.caps.Metadata != nil {
		if _, ok := m.caps.Metadata.(TMDBEpisodesGateway); ok {
			features = append(features, pluginsdk.HostFeatureTMDBTVEpisodes)
		}
	}
	if m.caps.DownloadContext != nil {
		features = append(features, pluginsdk.HostFeatureDownloadContext)
	}
	if m.caps.AnnualStats != nil {
		features = append(features, pluginsdk.HostFeatureAnnualStats)
	}
	sort.Strings(features)
	return features
}

// buildHostBridgeHandler 构建宿主侧 /host/v1/* 能力桥（A8 干净切换，不保留旧 /host/* 路径）。
func (m *Manager) buildHostBridgeHandler() http.Handler {
	mux := http.NewServeMux()

	// withAuth 严格执行 A4 权限交集校验：manifest.Permissions ∩ PluginGrants:<id>.Granted。
	withAuth := func(requiredPerm string, handler func(w http.ResponseWriter, r *http.Request, mp *managedPlugin)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			token := r.Header.Get(pluginsdk.HeaderPluginToken)
			if token == "" {
				token = r.Header.Get(pluginsdk.HeaderMPPluginToken)
			}
			mp := m.authenticateToken(token)
			if mp == nil {
				w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonAuth)
				writeBridgeJSON(w, http.StatusUnauthorized, pluginsdk.APIResponse{
					Success: false,
					Message: "无效的插件 Scoped Token",
				})
				return
			}
			manifest := mp.getManifest()
			if requiredPerm != "" {
				if !manifest.HasPermission(requiredPerm) {
					m.logHost("WARN", "plugin:"+manifest.ID, "拦截未声明权限的能力调用", map[string]any{
						"required_perm": requiredPerm,
						"path":          r.URL.Path,
					})
					w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonAuth)
					writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{
						Success: false,
						Message: "插件 " + manifest.ID + " 未在 manifest.yaml 中声明权限: " + requiredPerm,
					})
					return
				}
				if !m.isPermissionGranted(mp, requiredPerm) {
					m.logHost("WARN", "plugin:"+manifest.ID, "拦截未获用户授权的能力调用（待授权）", map[string]any{
						"required_perm": requiredPerm,
						"path":          r.URL.Path,
					})
					w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonAuth)
					writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{
						Success: false,
						Message: "插件 " + manifest.ID + " 的权限 " + requiredPerm + " 尚未获得用户授权（待授权）",
					})
					return
				}
			}
			if strings.HasPrefix(r.URL.Path, "/host/v1/metadata/") || r.URL.Path == "/host/v1/media/recognize" || r.URL.Path == "/host/v1/media/search" {
				r = r.WithContext(domain.WithMetadataHookBypass(r.Context()))
			}
			handler(w, r, mp)
		}
	}

	// ==================== 0. 宿主运行时能力探测（无需额外权限，仅校验有效插件令牌） ====================
	mux.HandleFunc("/host/v1/capabilities", withAuth("", func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "仅支持 GET"})
			return
		}
		mp.mu.RLock()
		_, granted, _ := computeGrantState(mp.manifest, mp.grants)
		mp.mu.RUnlock()
		sort.Strings(granted)
		writeBridgeJSON(w, http.StatusOK, pluginsdk.HostCapabilitiesResponse{
			CoreVersion:        m.cfg.CoreVersion,
			APIVersion:         pluginsdk.CurrentAPIVersion,
			Features:           m.HostFeatures(),
			GrantedPermissions: granted,
		})
	}))

	// ==================== 1. 插件自身命名空间 KV ====================
	mux.HandleFunc("/host/v1/kv/", func(w http.ResponseWriter, r *http.Request) {
		perm := pluginsdk.PermKVRead
		if r.Method == http.MethodPut || r.Method == http.MethodPost || r.Method == http.MethodDelete {
			perm = pluginsdk.PermKVWrite
		}
		withAuth(perm, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
			// BUG-105：基于 EscapedPath 提取原始转义键名并严格只做单次 PathUnescape，彻底消除 %2F/% 双解码碰撞
			escapedPath := r.URL.EscapedPath()
			if !strings.HasPrefix(escapedPath, "/host/v1/kv/") {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "无效的 KV 键名"})
				return
			}
			rawKey := strings.TrimPrefix(escapedPath, "/host/v1/kv/")
			key, err := url.PathUnescape(rawKey)
			if err != nil || strings.TrimSpace(key) == "" {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "无效的 KV 键名"})
				return
			}
			manifest := mp.getManifest()
			ns := manifest.StorageNamespace
			if !m.isNamespaceOwnedBy(ns, manifest.ID) {
				writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "storage_namespace 归属校验失败，拒绝访问私有 KV"})
				return
			}
			switch r.Method {
			case http.MethodGet:
				val, found, err := m.getKV(r.Context(), ns, key)
				if err != nil {
					writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				writeBridgeJSON(w, http.StatusOK, map[string]any{
					"key":   key,
					"found": found,
					"value": val,
				})
			case http.MethodPut:
				var body struct {
					Value any `json:"value"`
				}
				if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&body); err != nil {
					writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				if err := m.setKV(r.Context(), ns, key, body.Value); err != nil {
					writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
			case http.MethodDelete:
				if err := m.deleteKV(r.Context(), ns, key); err != nil {
					writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
			default:
				writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			}
		})(w, r)
	})

	// ==================== 2. 插件自身配置读写 ====================
	mux.HandleFunc("/host/v1/config", func(w http.ResponseWriter, r *http.Request) {
		perm := pluginsdk.PermConfigRead
		if r.Method == http.MethodPut || r.Method == http.MethodPost {
			perm = pluginsdk.PermConfigWrite
		}
		withAuth(perm, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
			manifest := mp.getManifest()
			ns := manifest.StorageNamespace
			if !m.isNamespaceOwnedBy(ns, manifest.ID) {
				writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "storage_namespace 归属校验失败，拒绝访问私有配置"})
				return
			}
			switch r.Method {
			case http.MethodGet:
				cfg, err := m.getConfig(r.Context(), ns)
				if err != nil {
					writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				writeBridgeJSON(w, http.StatusOK, cfg)
			case http.MethodPut:
				var cfg map[string]any
				if err := json.NewDecoder(io.LimitReader(r.Body, 4<<20)).Decode(&cfg); err != nil {
					writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				if err := m.saveConfig(r.Context(), ns, cfg); err != nil {
					writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				mp.runtimeStatusDirty.Store(true)
				writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
			default:
				writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			}
		})(w, r)
	})

	// ==================== 3. 下载器快照与删种 ====================
	mux.HandleFunc("/host/v1/downloaders", withAuth(pluginsdk.PermDownloaderRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.Downloader == nil {
			writeBridgeJSON(w, http.StatusOK, map[string]any{"downloaders": []pluginsdk.DownloaderSnapshot{}})
			return
		}
		list, err := m.caps.Downloader.ListDownloaders(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"downloaders": list})
	}))

	mux.HandleFunc("/host/v1/downloaders/delete", withAuth(pluginsdk.PermDownloaderWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.Downloader == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "下载器网关未配置"})
			return
		}
		var req pluginsdk.DeleteTorrentRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		ok, msg, err := m.caps.Downloader.DeleteTorrent(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.DeleteTorrentResponse{Deleted: ok, Message: msg})
	}))

	// 严格脱敏下载上下文只读查询（按 hash 精确查询，禁止无 hash 全表导出，复用 downloader:read 权限）
	mux.HandleFunc("/host/v1/download/context", withAuth(pluginsdk.PermDownloaderRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		rawHash := strings.TrimSpace(r.URL.Query().Get("hash"))
		if rawHash == "" || !validDownloadContextHashRe.MatchString(rawHash) {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{
				Success: false,
				Message: "hash 参数必填且仅允许 1~128 位字母、数字、下划线或连字符",
			})
			return
		}
		if m.caps.DownloadContext == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{
				Success: false,
				Message: ErrDownloadContextUnavailable.Error(),
			})
			return
		}
		ctxResp, err := m.caps.DownloadContext.GetDownloadContext(r.Context(), rawHash)
		if err != nil {
			switch {
			case errors.Is(err, ErrDownloadContextNotFound):
				writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: ErrDownloadContextNotFound.Error()})
			case errors.Is(err, ErrDownloadContextUnavailable):
				writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrDownloadContextUnavailable.Error()})
			default:
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			}
			return
		}
		if ctxResp == nil {
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: ErrDownloadContextNotFound.Error()})
			return
		}
		// 强类型白名单投影 + 文本凭据二次掩码兜底，确保绝不暴露路径、下载器、站点 URL 或凭据明文。
		cleanDate := strings.TrimSpace(ctxResp.Date)
		cleanCreatedAt := strings.TrimSpace(ctxResp.CreatedAt)
		if cleanCreatedAt == "" {
			cleanCreatedAt = cleanDate
		}
		if cleanDate == "" {
			cleanDate = cleanCreatedAt
		}
		cleanHash := strings.TrimSpace(ctxResp.DownloadHash)
		if cleanHash == "" {
			cleanHash = rawHash
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.DownloadContextResponse{
			DownloadHash:       cleanHash,
			Title:              strings.TrimSpace(ctxResp.Title),
			Year:               strings.TrimSpace(ctxResp.Year),
			Type:               strings.TrimSpace(ctxResp.Type),
			TMDBID:             ctxResp.TMDBID,
			Seasons:            strings.TrimSpace(ctxResp.Seasons),
			Episodes:           strings.TrimSpace(ctxResp.Episodes),
			TorrentName:        SanitizeDownloadContextText(ctxResp.TorrentName),
			TorrentDescription: SanitizeDownloadContextText(ctxResp.TorrentDescription),
			Date:               cleanDate,
			CreatedAt:          cleanCreatedAt,
			MediaCategory:      strings.TrimSpace(ctxResp.MediaCategory),
		})
	}))

	// ==================== 4. 整理安全索引 & 游标历史补偿 ====================
	mux.HandleFunc("/host/v1/transfer/safety-index", withAuth(pluginsdk.PermTransferRead, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.TransferSafety == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.TransferSafetyPage{
				Items:   []pluginsdk.TransferSafetyItem{},
				HasMore: false,
				Total:   0,
			})
			return
		}

		q := r.URL.Query()
		rawSnapshotID := strings.TrimSpace(q.Get("snapshot_id"))
		rawCursor := strings.TrimSpace(q.Get("cursor"))
		rawLimit := strings.TrimSpace(q.Get("limit"))
		rawMaxBytes := strings.TrimSpace(q.Get("max_bytes"))

		pagingRequested := rawSnapshotID != "" || rawCursor != "" || rawLimit != "" || rawMaxBytes != ""
		if !pagingRequested {
			safe, err := m.loadFilteredSafetyItems(r.Context())
			if err != nil {
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
				return
			}
			payload := pluginsdk.TransferSafetyPage{
				Items:   safe,
				HasMore: false,
				Total:   len(safe),
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
				return
			}
			if int64(len(raw)) > maxTransferSafetyMaxBytes {
				writeBridgeJSON(w, http.StatusRequestEntityTooLarge, pluginsdk.APIResponse{
					Success: false,
					Message: fmt.Sprintf("安全索引体积 (%d 字节) 超过单次响应上限，请使用分页参数 (limit/cursor) 拉取", len(raw)),
				})
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}

		offset := 0
		if rawCursor != "" {
			v, err := strconv.Atoi(rawCursor)
			if err != nil || v < 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "cursor 必须为非负整数"})
				return
			}
			offset = v
		}

		limit := defaultTransferSafetyPageLimit
		if rawLimit != "" {
			v, err := strconv.Atoi(rawLimit)
			if err != nil || v <= 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "limit 必须为正整数"})
				return
			}
			if v > maxTransferSafetyPageLimit {
				v = maxTransferSafetyPageLimit
			}
			limit = v
		}

		maxBytes := int64(defaultTransferSafetyMaxBytes)
		if rawMaxBytes != "" {
			v, err := strconv.ParseInt(rawMaxBytes, 10, 64)
			if err != nil || v <= 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "max_bytes 必须为正整数"})
				return
			}
			if v > maxTransferSafetyMaxBytes {
				v = maxTransferSafetyMaxBytes
			}
			maxBytes = v
		}

		pluginID := mp.getManifest().ID
		store := m.safetySnapshots
		if store == nil {
			store = newTransferSafetySnapshotStore()
			m.safetySnapshots = store
		}

		var snap *transferSafetySnapshot
		if rawSnapshotID == "" {
			if offset > 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "分页续拉必须提供 snapshot_id"})
				return
			}
			safe, err := m.loadFilteredSafetyItems(r.Context())
			if err != nil {
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
				return
			}
			snap = store.create(pluginID, safe, time.Now())
		} else {
			var ok bool
			snap, ok = store.get(pluginID, rawSnapshotID, time.Now())
			if !ok {
				writeBridgeJSON(w, http.StatusConflict, pluginsdk.APIResponse{
					Success: false,
					Message: "安全索引快照已过期或不存在，请从头重新分页拉取",
				})
				return
			}
		}

		pageItems, nextOffset, hasMore, err := sliceSafetyPage(snap.items, offset, limit, maxBytes)
		if err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if !hasMore {
			store.delete(snap.id)
		}

		nextCursor := ""
		if hasMore {
			nextCursor = strconv.Itoa(nextOffset)
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.TransferSafetyPage{
			Items:      pageItems,
			SnapshotID: snap.id,
			NextCursor: nextCursor,
			HasMore:    hasMore,
			Total:      len(snap.items),
		})
	}))

	mux.HandleFunc("/host/v1/transfer/history", withAuth(pluginsdk.PermTransferRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.TransferHistory == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.TransferHistoryPage{Items: []pluginsdk.TransferHistoryEntry{}})
			return
		}
		var sinceID int64
		if rawSince := strings.TrimSpace(r.URL.Query().Get("since_id")); rawSince != "" {
			v, err := strconv.ParseInt(rawSince, 10, 64)
			if err != nil || v < 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "since_id 必须为非负整数"})
				return
			}
			sinceID = v
		}
		limit := 50
		if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
			v, err := strconv.Atoi(rawLimit)
			if err != nil || v <= 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "limit 必须为正整数"})
				return
			}
			if v > 200 {
				v = 200
			}
			limit = v
		}
		items, hasMore, err := m.caps.TransferHistory.ListTransferHistorySince(r.Context(), sinceID, limit)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if items == nil {
			items = []pluginsdk.TransferHistoryEntry{}
		}
		lastID := sinceID
		for _, it := range items {
			if it.ID > lastID {
				lastID = it.ID
			}
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.TransferHistoryPage{
			Items:   items,
			LastID:  lastID,
			HasMore: hasMore,
		})
	}))

	// ==================== 5. Emby 媒体服用户 CRUD & 局部/任务刷新 ====================
	mux.HandleFunc("/host/v1/mediaserver/emby/servers", withAuth(pluginsdk.PermMediaServerRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.EmbyUsers == nil {
			writeBridgeJSON(w, http.StatusOK, map[string]any{"servers": []pluginsdk.EmbyServerInfo{}})
			return
		}
		servers, err := m.caps.EmbyUsers.ListEmbyServers(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"servers": servers})
	}))

	mux.HandleFunc("/host/v1/mediaserver/emby/user", withAuth(pluginsdk.PermMediaServerRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.EmbyUsers == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "媒体服网关未配置"})
			return
		}
		userID := strings.TrimSpace(r.URL.Query().Get("user_id"))
		server := strings.TrimSpace(r.URL.Query().Get("server"))
		resolved, user, folders, err := m.caps.EmbyUsers.GetEmbyUser(r.Context(), server, userID)
		if err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{
			"server":  resolved,
			"user":    user,
			"folders": folders,
		})
	}))

	mux.HandleFunc("/host/v1/mediaserver/emby/user/create", withAuth(pluginsdk.PermMediaServerWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.EmbyUsers == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "媒体服网关未配置"})
			return
		}
		var req pluginsdk.CreateEmbyUserRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.EmbyUsers.CreateEmbyUser(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/mediaserver/emby/user/update", withAuth(pluginsdk.PermMediaServerWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.EmbyUsers == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "媒体服网关未配置"})
			return
		}
		var req pluginsdk.UpdateEmbyUserRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if err := m.caps.EmbyUsers.UpdateEmbyUser(r.Context(), req); err != nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
	}))

	mux.HandleFunc("/host/v1/mediaserver/emby/user/delete", withAuth(pluginsdk.PermMediaServerWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.EmbyUsers == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "媒体服网关未配置"})
			return
		}
		var req pluginsdk.DeleteEmbyUserRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if err := m.caps.EmbyUsers.DeleteEmbyUser(r.Context(), req.Server, req.UserID); err != nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
	}))

	mux.HandleFunc("/host/v1/mediaserver/refresh", withAuth(pluginsdk.PermMediaServerWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.MediaServerRefresh == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "媒体服刷新网关未配置"})
			return
		}
		var req pluginsdk.MediaServerRefreshRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		req.Mode = strings.ToLower(strings.TrimSpace(req.Mode))
		switch req.Mode {
		case pluginsdk.RefreshModeByPath, pluginsdk.RefreshModeItem, pluginsdk.RefreshModeLibrary, pluginsdk.RefreshModeScheduledTask:
		default:
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "mode 仅支持 by_path、item、library 或 scheduled_task"})
			return
		}
		res, err := m.caps.MediaServerRefresh.Refresh(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if res == nil {
			res = &pluginsdk.MediaServerRefreshResponse{Success: true, Server: req.Server, Mode: req.Mode}
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	// ==================== 6. 本地 MP 用户 ====================
	mux.HandleFunc("/host/v1/users", withAuth(pluginsdk.PermUserRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.LocalUsers == nil {
			writeBridgeJSON(w, http.StatusOK, map[string]any{"users": []pluginsdk.MPUserSummary{}})
			return
		}
		users, err := m.caps.LocalUsers.ListMPUsers(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"users": users})
	}))

	mux.HandleFunc("/host/v1/users/status", withAuth(pluginsdk.PermUserWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.LocalUsers == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "用户网关未配置"})
			return
		}
		var req pluginsdk.SetMPUserStatusRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if strings.TrimSpace(req.Username) == m.cfg.Superuser {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "不允许修改超级管理员状态"})
			return
		}
		if err := m.caps.LocalUsers.SetMPUserStatus(r.Context(), req.Username, req.IsActive); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
	}))

	mux.HandleFunc("/host/v1/users/rename", withAuth(pluginsdk.PermUserWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.LocalUsers == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "用户网关未配置"})
			return
		}
		var req pluginsdk.RenameMPUserRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if req.OldUsername == m.cfg.Superuser || req.NewUsername == m.cfg.Superuser {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "不允许对超级管理员执行改名迁移"})
			return
		}
		if err := m.caps.LocalUsers.RenameMPUserCascade(r.Context(), req.OldUsername, req.NewUsername); err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
	}))

	mux.HandleFunc("/host/v1/users/delete", withAuth(pluginsdk.PermUserWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.LocalUsers == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "用户网关未配置"})
			return
		}
		var req pluginsdk.DeleteMPUserRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if strings.TrimSpace(req.Username) == m.cfg.Superuser {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "不允许删除超级管理员"})
			return
		}
		if err := m.caps.LocalUsers.DeleteMPUser(r.Context(), req.Username); err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
	}))

	// ==================== 7. 订阅管理 ====================
	mux.HandleFunc("/host/v1/subscribes", withAuth(pluginsdk.PermSubscribeRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.Subscribes == nil {
			writeBridgeJSON(w, http.StatusOK, map[string]any{"items": []pluginsdk.SubscribeItem{}})
			return
		}
		username := strings.TrimSpace(r.URL.Query().Get("username"))
		items, err := m.caps.Subscribes.ListSubscribes(r.Context(), username)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"items": items})
	}))

	mux.HandleFunc("/host/v1/subscribes/exists", withAuth(pluginsdk.PermSubscribeRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.Subscribes == nil {
			writeBridgeJSON(w, http.StatusOK, map[string]any{"exists": false})
			return
		}
		var req pluginsdk.SubscribeExistsRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		exists, err := m.caps.Subscribes.UserHasSubscribe(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"exists": exists})
	}))

	mux.HandleFunc("/host/v1/subscribes/add", withAuth(pluginsdk.PermSubscribeWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.Subscribes == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "订阅网关未配置"})
			return
		}
		var req pluginsdk.AddSubscribeRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.Subscribes.AddSubscribe(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.AddSubscribeResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/subscribes/history", func(w http.ResponseWriter, r *http.Request) {
		perm := pluginsdk.PermSubscribeWrite
		if r.Method == http.MethodGet {
			perm = pluginsdk.PermSubscribeRead
		}
		withAuth(perm, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
			switch r.Method {
			case http.MethodGet:
				reader, ok := m.caps.Subscribes.(SubscribeHistoryReader)
				if !ok || reader == nil {
					writeBridgeJSON(w, http.StatusOK, map[string]any{"items": []pluginsdk.SubscribeHistoryItem{}})
					return
				}
				limit := 200
				if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
					v, perr := strconv.Atoi(rawLimit)
					if perr != nil || v <= 0 {
						writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "limit 必须为正整数"})
						return
					}
					limit = v
				}
				if limit > 500 {
					limit = 500
				}
				items, err := reader.ListSubscribeHistory(r.Context(), limit)
				if err != nil {
					writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				if items == nil {
					items = []pluginsdk.SubscribeHistoryItem{}
				}
				writeBridgeJSON(w, http.StatusOK, map[string]any{"items": items})
			case http.MethodPost:
				if m.caps.Subscribes == nil {
					writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "订阅网关未配置"})
					return
				}
				var req pluginsdk.AddSubscribeRequest
				if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
					writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				if err := m.caps.Subscribes.AddSubscribeHistory(r.Context(), req); err != nil {
					writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
					return
				}
				writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
			default:
				writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			}
		})(w, r)
	})

	mux.HandleFunc("/host/v1/subscribes/delete", withAuth(pluginsdk.PermSubscribeWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.Subscribes == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "订阅网关未配置"})
			return
		}
		var req pluginsdk.DeleteUserSubscribesRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.Subscribes.DeleteUserSubscribes(r.Context(), req.Username)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/subscribes/state", withAuth(pluginsdk.PermSubscribeWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		ctrl, ok := m.caps.Subscribes.(SubscribeControlGateway)
		if !ok || ctrl == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "宿主订阅控制网关未配置"})
			return
		}
		var req pluginsdk.SetSubscribeStateRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := ctrl.SetSubscribeState(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/subscribes/remove", withAuth(pluginsdk.PermSubscribeWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		ctrl, ok := m.caps.Subscribes.(SubscribeControlGateway)
		if !ok || ctrl == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "宿主订阅控制网关未配置"})
			return
		}
		var req pluginsdk.RemoveSubscribesRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := ctrl.RemoveSubscribes(r.Context(), req.IDs)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/mediaserver/exists", withAuth(pluginsdk.PermMediaServerRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.LibraryExists == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.MediaLibraryExistsResponse{})
			return
		}
		var req pluginsdk.MediaLibraryExistsRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.LibraryExists.CheckMediaLibraryExists(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	// ==================== 8. 通知与事件发布 ====================
	mux.HandleFunc("/host/v1/notify/send", withAuth(pluginsdk.PermNotifySend, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if m.caps.Notify == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.NotifySendResponse{Success: false, Message: "通知网关未配置"})
			return
		}
		var req pluginsdk.NotifyMessageRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 12<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		sendCtx := r.Context()
		skipDispatch := false
		// 若调用插件自身订阅了 notice.message，跳过 OnDispatch 防止 notice.message <-> notify/send 级联自激循环
		if mp != nil {
			mf := mp.getManifest()
			if mf.SubscribesEvent(pluginsdk.EventNoticeMessage) {
				skipDispatch = true
				sendCtx = withSkipNotifyDispatch(sendCtx)
			}
		}
		if !skipDispatch && len(m.runningEventPlugins(pluginsdk.EventNoticeMessage)) > 0 {
			sendCtx = withExternalNoticeForwarder(sendCtx)
		}
		res, err := m.caps.Notify.SendMessage(sendCtx, req)
		if err != nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.NotifySendResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/notify/edit", withAuth(pluginsdk.PermNotifySend, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.Notify == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: false, Message: "通知网关未配置"})
			return
		}
		var req pluginsdk.NotifyMessageRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 12<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if err := m.caps.Notify.EditMessage(r.Context(), req); err != nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
	}))

	mux.HandleFunc("/host/v1/notify/tg-approvers", withAuth(pluginsdk.PermNotifySend, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.Notify == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.CheckTGApproverResponse{Authorized: false})
			return
		}
		var req pluginsdk.CheckTGApproverRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		ok, err := m.caps.Notify.CheckTGApprover(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.CheckTGApproverResponse{Authorized: false})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.CheckTGApproverResponse{Authorized: ok})
	}))

	mux.HandleFunc("/host/v1/events/emit", withAuth(pluginsdk.PermEventEmit, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		var ev pluginsdk.PluginEvent
		if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&ev); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		evType := strings.TrimSpace(ev.Type)
		if isHostReservedEvent(evType) {
			m.logHost("WARN", "plugin:"+mp.getManifest().ID, "拦截插件伪造宿主保留事件", map[string]any{"event_type": evType})
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{
				Success: false,
				Message: fmt.Sprintf("禁止通过 events/emit 发布宿主保留事件 %q", evType),
			})
			return
		}
		if m.caps.Events != nil && evType != "" {
			m.caps.Events.Publish(r.Context(), domain.EventType(evType), ev.Payload)
		}
		m.logHost("DEBUG", "plugin:"+mp.getManifest().ID, "插件发布事件", map[string]any{"event_type": evType})
		writeBridgeJSON(w, http.StatusOK, pluginsdk.APIResponse{Success: true})
	}))

	// ==================== 9. 阶段 B：目录与存储受控读写 ====================
	mux.HandleFunc("/host/v1/directories", withAuth(pluginsdk.PermStorageRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		dirs, err := m.listConfiguredDirectories(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"directories": dirs})
	}))

	mux.HandleFunc("/host/v1/storage/list", withAuth(pluginsdk.PermStorageRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		reqPath := strings.TrimSpace(r.URL.Query().Get("path"))
		if err := rejectUnsafePath(reqPath); err != nil {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		roots, err := m.collectAllowedRoots(r.Context(), "")
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		realPath, err := validatePathInAllowedRoots(reqPath, roots, true)
		if err != nil {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if m.caps.Storage != nil {
			entries, sErr := m.caps.Storage.ListFiles(r.Context(), realPath)
			if sErr != nil {
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sErr.Error()})
				return
			}
			writeBridgeJSON(w, http.StatusOK, map[string]any{"entries": entries})
			return
		}
		entries, lErr := listLocalDirectorySafe(realPath)
		if lErr != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: lErr.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"entries": entries})
	}))

	mux.HandleFunc("/host/v1/storage/read", withAuth(pluginsdk.PermStorageRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		reqPath := strings.TrimSpace(r.URL.Query().Get("path"))
		if err := rejectUnsafePath(reqPath); err != nil {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		roots, err := m.collectAllowedRoots(r.Context(), "")
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		realPath, err := validatePathInAllowedRoots(reqPath, roots, true)
		if err != nil {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if m.caps.Storage == nil {
			f, oErr := os.Open(realPath)
			if oErr != nil {
				writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: oErr.Error()})
				return
			}
			defer f.Close()
			st, sErr := f.Stat()
			if sErr != nil || st.IsDir() {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "目标不是普通文件"})
				return
			}
			http.ServeContent(w, r, st.Name(), st.ModTime(), f)
			return
		}
		res, err := m.caps.Storage.OpenRead(r.Context(), StorageReadRequest{
			Path:        realPath,
			RangeHeader: r.Header.Get("Range"),
		})
		if err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if res == nil {
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "未找到目标文件"})
			return
		}
		if res.Stream == nil {
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "文件流不可用"})
			return
		}
		defer res.Stream.Close()
		if rs, ok := res.Stream.(io.ReadSeeker); ok {
			mod := res.ModTime
			if mod.IsZero() {
				mod = time.Now()
			}
			name := res.Name
			if name == "" {
				name = filepath.Base(realPath)
			}
			if res.ContentType != "" {
				w.Header().Set("Content-Type", res.ContentType)
			}
			http.ServeContent(w, r, name, mod, rs)
			return
		}
		if res.ContentType != "" {
			w.Header().Set("Content-Type", res.ContentType)
		} else {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		if res.Size > 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(res.Size, 10))
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, res.Stream)
	}))

	mux.HandleFunc("/host/v1/storage/write", withAuth(pluginsdk.PermStorageWrite, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		target, destPath, overwrite, data, statusCode, err := parseStorageWritePayload(r)
		if err != nil {
			writeBridgeJSON(w, statusCode, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if int64(len(data)) > MaxStorageWriteBytes {
			writeBridgeJSON(w, http.StatusRequestEntityTooLarge, pluginsdk.APIResponse{
				Success: false,
				Message: fmt.Sprintf("写入文件超过 20 MB 上限（实际 %d 字节）", len(data)),
			})
			return
		}

		// 安全约束 1：target 仅允许 library_local
		if target != pluginsdk.StorageWriteTargetLibraryLocal {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "target 仅允许 library_local"})
			return
		}

		// 安全约束 2：拒绝路径穿越 ".."、NUL 字节与非绝对路径
		if err := rejectUnsafePath(destPath); err != nil {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if !strings.HasPrefix(destPath, "/") {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "写入目标路径必须为绝对路径"})
			return
		}

		// 安全约束 3：严格扩展名白名单校验（仅字幕、封面、NFO）
		ext := strings.ToLower(filepath.Ext(destPath))
		if _, ok := allowedStorageWriteExts[ext]; !ok {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{
				Success: false,
				Message: fmt.Sprintf("安全拦截：不允许写入扩展名 %q（仅允许 .srt .ass .ssa .vtt .sup .sub .idx .jpg .png .webp .nfo）", ext),
			})
			return
		}

		// 安全约束 4：本地目标必须在已配置媒体库根目录之内（防符号链接逃逸）
		roots, rErr := m.collectAllowedRoots(r.Context(), target)
		if rErr != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: rErr.Error()})
			return
		}
		cleanTargetPath, vErr := validatePathInAllowedRoots(destPath, roots, false)
		if vErr != nil {
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: vErr.Error()})
			return
		}

		writeReq := StorageWriteFileRequest{
			Target:    target,
			Path:      cleanTargetPath,
			Size:      int64(len(data)),
			Overwrite: overwrite,
		}

		if m.caps.Storage != nil {
			res, wErr := m.caps.Storage.WriteFile(r.Context(), writeReq, bytes.NewReader(data))
			if wErr != nil {
				writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: wErr.Error()})
				return
			}
			writeBridgeJSON(w, http.StatusOK, res)
			return
		}

		// 未注入自定义 StorageGateway 时由宿主直接安全原子写入本地媒体库
		if !overwrite {
			if _, statErr := os.Stat(cleanTargetPath); statErr == nil {
				writeBridgeJSON(w, http.StatusConflict, pluginsdk.APIResponse{Success: false, Message: "目标文件已存在且未开启 overwrite"})
				return
			}
		}
		if err := os.MkdirAll(filepath.Dir(cleanTargetPath), 0o755); err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if err := os.WriteFile(cleanTargetPath, data, 0o644); err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, pluginsdk.StorageWriteResponse{
			Success: true,
			Path:    cleanTargetPath,
			Target:  target,
			Size:    int64(len(data)),
		})
	}))

	// ==================== 10. 阶段 B：媒体识别 / TMDB 元数据 / 脱敏站点 ====================
	mux.HandleFunc("/host/v1/media/recognize", withAuth(pluginsdk.PermMediaRecognize, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.MediaRecognize == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "媒体识别网关未配置"})
			return
		}
		var req pluginsdk.MediaRecognizeRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.MediaRecognize.Recognize(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/media/exists", withAuth(pluginsdk.PermMediaServerRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.MediaPresence == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.MediaExistsResponse{SeasonEpisodes: map[int][]int{}})
			return
		}
		var req pluginsdk.MediaExistsRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.MediaPresence.CheckMediaExists(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if res == nil {
			res = &pluginsdk.MediaExistsResponse{SeasonEpisodes: map[int][]int{}}
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/metadata/tmdb/match", withAuth(pluginsdk.PermMetadataRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		matcher, ok := m.caps.Metadata.(TMDBMatchGateway)
		if !ok || matcher == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "TMDB 匹配网关未配置"})
			return
		}
		var req pluginsdk.TMDBMatchRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if strings.TrimSpace(req.Name) == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "匹配名称不能为空"})
			return
		}
		res, err := matcher.MatchTMDB(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if res == nil {
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "未匹配到 TMDB 条目"})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/metadata/tvdb/", withAuth(pluginsdk.PermMetadataRead, m.handleTVDBReference))
	mux.HandleFunc("/host/v1/metadata/bangumi/reference", withAuth(pluginsdk.PermMetadataRead, m.handleBangumiReference))

	mux.HandleFunc("/host/v1/metadata/tmdb/", withAuth(pluginsdk.PermMetadataRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/host/v1/metadata/tmdb/")
		parts := strings.Split(strings.Trim(rest, "/"), "/")
		if len(parts) > 0 && parts[len(parts)-1] == "raw" {
			m.handleTMDBRaw(w, r, parts)
			return
		}

		// 逐集只读查询：GET /host/v1/metadata/tmdb/tv/{id}/episodes?season=<n>&language=<lang>
		if len(parts) == 3 && strings.EqualFold(strings.TrimSpace(parts[0]), "tv") && strings.EqualFold(strings.TrimSpace(parts[2]), "episodes") {
			tmdbID, err := strconv.Atoi(strings.TrimSpace(parts[1]))
			if err != nil || tmdbID <= 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "无效的 TMDB ID，必须为正整数"})
				return
			}
			var seasonPtr *int
			if rawSeason := strings.TrimSpace(r.URL.Query().Get("season")); rawSeason != "" {
				s, serr := strconv.Atoi(rawSeason)
				if serr != nil || s < 0 || s > domain.MaxEpisodeRemapNumber {
					writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "season 必须为非负整数"})
					return
				}
				seasonPtr = &s
			}
			epGW, ok := m.caps.Metadata.(TMDBEpisodesGateway)
			if !ok || epGW == nil {
				writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrMetadataUnavailable.Error()})
				return
			}
			lang := strings.TrimSpace(r.URL.Query().Get("language"))
			res, err := epGW.GetTMDBTVEpisodes(r.Context(), tmdbID, seasonPtr, lang)
			if err != nil {
				switch {
				case errors.Is(err, ErrMetadataNotFound):
					writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: ErrMetadataNotFound.Error()})
				case errors.Is(err, ErrMetadataUnavailable):
					writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: ErrMetadataUnavailable.Error()})
				default:
					writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
				}
				return
			}
			if res == nil {
				writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: ErrMetadataNotFound.Error()})
				return
			}
			out := *res
			if out.Seasons == nil {
				out.Seasons = []pluginsdk.TMDBSeasonEpisodes{}
			}
			if out.Episodes == nil {
				out.Episodes = []pluginsdk.TMDBEpisodeItem{}
			}
			if len(out.PartialErrors) > 0 {
				sanitizedPartial := make(map[string]string, len(out.PartialErrors))
				for k, v := range out.PartialErrors {
					sanitizedPartial[k] = sanitizeBridgeErrorText(v)
				}
				out.PartialErrors = sanitizedPartial
			}
			writeBridgeJSON(w, http.StatusOK, &out)
			return
		}

		if m.caps.Metadata == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "元数据网关未配置"})
			return
		}
		if len(parts) != 2 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "路径格式应为 /host/v1/metadata/tmdb/{movie|tv}/{id} 或 /host/v1/metadata/tmdb/tv/{id}/episodes"})
			return
		}
		mediaType := strings.ToLower(strings.TrimSpace(parts[0]))
		if mediaType != "movie" && mediaType != "tv" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "TMDB 类型仅支持 movie 或 tv"})
			return
		}
		tmdbID, err := strconv.Atoi(strings.TrimSpace(parts[1]))
		if err != nil || tmdbID <= 0 {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "无效的 TMDB ID"})
			return
		}
		lang := strings.TrimSpace(r.URL.Query().Get("language"))
		res, err := m.caps.Metadata.GetTMDB(r.Context(), mediaType, tmdbID, lang)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/metadata/options", withAuth(pluginsdk.PermConfigRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.MetadataOptions == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.MetadataOptionsResponse{
				TargetStorages: []string{"local"},
			})
			return
		}
		res, err := m.caps.MetadataOptions.GetMetadataOptions(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/metadata/search", withAuth(pluginsdk.PermMetadataRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.MediaSearch == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "元数据搜索网关未配置"})
			return
		}
		var req pluginsdk.MediaSearchRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.MediaSearch.SearchMedia(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/net/fetch", withAuth(pluginsdk.PermMetadataRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		if m.caps.NetFetch == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "外网代发网关未配置"})
			return
		}
		var req pluginsdk.NetFetchRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if err := validateExternalFetchURL(r.Context(), req.URL); err != nil {
			writeBridgePolicyDenied(w, err.Error())
			return
		}
		res, err := m.caps.NetFetch.NetFetch(r.Context(), req)
		if err != nil {
			if isSameSiteOrSSRFError(err) {
				writeBridgePolicyDenied(w, err.Error())
				return
			}
			writeBridgeJSON(w, http.StatusBadGateway, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/metadata/douban/", withAuth(pluginsdk.PermMetadataRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		dg, ok := m.caps.Metadata.(DoubanMetadataGateway)
		if !ok || dg == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "豆瓣元数据网关未配置"})
			return
		}
		doubanID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/host/v1/metadata/douban/"), "/")
		if doubanID == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "缺少 douban_id"})
			return
		}
		res, err := dg.GetDouban(r.Context(), doubanID, strings.TrimSpace(r.URL.Query().Get("type")))
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/metadata/rss-fetch", withAuth(pluginsdk.PermMetadataRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		fg, ok := m.caps.Metadata.(RSSFetchGateway)
		if !ok || fg == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "RSS 抓取网关未配置"})
			return
		}
		var req pluginsdk.RSSFetchRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := fg.FetchRSS(r.Context(), req)
		if err != nil {
			writeBridgeJSON(w, http.StatusBadGateway, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/sites", withAuth(pluginsdk.PermSiteRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if m.caps.Sites == nil {
			writeBridgeJSON(w, http.StatusOK, map[string]any{"sites": []pluginsdk.SiteSummary{}})
			return
		}
		rawSites, err := m.caps.Sites.ListSites(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		// 强类型白名单投影：仅保留脱敏元数据与布尔状态，确保绝不泄露 Cookie/UA/APIKey/Token/Proxy
		clean := make([]pluginsdk.SiteSummary, 0, len(rawSites))
		for _, s := range rawSites {
			clean = append(clean, pluginsdk.SiteSummary{
				ID:        s.ID,
				Name:      s.Name,
				Domain:    s.Domain,
				Enabled:   s.Enabled,
				Public:    s.Public,
				RSS:       s.RSS,
				Schema:    s.Schema,
				HasAPIKey: s.HasAPIKey,
				HasCookie: s.HasCookie,
			})
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"sites": clean})
	}))

	mux.HandleFunc("/host/v1/sites/fetch", withAuth(pluginsdk.PermSiteFetch, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		provider, ok := m.caps.Sites.(SiteProfileProvider)
		if !ok || provider == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "站点代发网关未配置"})
			return
		}
		var req pluginsdk.SiteFetchRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 2<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := executeSiteFetch(r.Context(), provider, req)
		if err != nil {
			status := http.StatusBadGateway
			var sfe *siteFetchError
			if errors.As(err, &sfe) && sfe.status > 0 {
				status = sfe.status
			}
			if status == http.StatusForbidden {
				writeBridgePolicyDenied(w, err.Error())
				return
			}
			writeBridgeJSON(w, status, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	// ==================== 10.5. 轻量只读媒体库聚合、文件目标与沙箱安全封面 ====================
	mux.HandleFunc("/host/v1/library/media", withAuth(pluginsdk.PermMetadataRead, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		q := r.URL.Query()
		mediaType := strings.ToLower(strings.TrimSpace(q.Get("type")))
		switch mediaType {
		case "", "movie", "tv", "电影", "电视剧":
		default:
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "type 仅支持 movie、tv 或留空"})
			return
		}
		page := 1
		if rawPage := strings.TrimSpace(q.Get("page")); rawPage != "" {
			v, err := strconv.Atoi(rawPage)
			if err != nil || v < 1 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "page 必须为正整数"})
				return
			}
			page = v
		}
		pageSize := 30
		if rawSize := strings.TrimSpace(q.Get("page_size")); rawSize != "" {
			v, err := strconv.Atoi(rawSize)
			if err != nil || v < 1 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "page_size 必须为正整数"})
				return
			}
			if v > 100 {
				v = 100
			}
			pageSize = v
		}
		if m.caps.Library == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.LibraryMediaPage{
				Items:    []pluginsdk.LibraryMediaItem{},
				Total:    0,
				Page:     page,
				PageSize: pageSize,
				HasMore:  false,
				Source:   "unavailable",
			})
			return
		}
		dirs, err := m.listConfiguredDirectories(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.Library.ListLibraryMedia(r.Context(), LibraryRequestContext{
			PluginID:    mp.getManifest().ID,
			AllowedDirs: dirs,
		}, pluginsdk.LibraryMediaQuery{
			Type:     mediaType,
			Query:    strings.TrimSpace(q.Get("query")),
			Page:     page,
			PageSize: pageSize,
		})
		if err != nil {
			if errors.Is(err, ErrLibraryPolicyDenied) {
				writeBridgePolicyDenied(w, err.Error())
				return
			}
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if res == nil {
			res = &pluginsdk.LibraryMediaPage{
				Items:    []pluginsdk.LibraryMediaItem{},
				Page:     page,
				PageSize: pageSize,
			}
		}
		if res.Items == nil {
			res.Items = []pluginsdk.LibraryMediaItem{}
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/library/media/", withAuth(pluginsdk.PermStorageRead, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		escaped := r.URL.EscapedPath()
		const prefix = "/host/v1/library/media/"
		const suffix = "/targets"
		if !strings.HasPrefix(escaped, prefix) || !strings.HasSuffix(escaped, suffix) {
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "路径格式应为 /host/v1/library/media/{id}/targets"})
			return
		}
		rawID := strings.TrimSuffix(strings.TrimPrefix(escaped, prefix), suffix)
		mediaID, err := url.PathUnescape(rawID)
		mediaID = strings.TrimSpace(mediaID)
		if err != nil || mediaID == "" || strings.Contains(mediaID, "/") {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "无效的 media_id"})
			return
		}
		q := r.URL.Query()
		var seasonPtr *int
		if rawSeason := strings.TrimSpace(q.Get("season")); rawSeason != "" {
			v, perr := strconv.Atoi(rawSeason)
			if perr != nil || v < 0 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "season 必须为非负整数"})
				return
			}
			seasonPtr = &v
		}
		page := 1
		if rawPage := strings.TrimSpace(q.Get("page")); rawPage != "" {
			v, perr := strconv.Atoi(rawPage)
			if perr != nil || v < 1 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "page 必须为正整数"})
				return
			}
			page = v
		}
		pageSize := 100
		if rawSize := strings.TrimSpace(q.Get("page_size")); rawSize != "" {
			v, perr := strconv.Atoi(rawSize)
			if perr != nil || v < 1 {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "page_size 必须为正整数"})
				return
			}
			if v > 200 {
				v = 200
			}
			pageSize = v
		}
		if m.caps.Library == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.LibraryTargetPage{
				MediaID:  mediaID,
				Items:    []pluginsdk.LibraryTargetItem{},
				Total:    0,
				Page:     page,
				PageSize: pageSize,
				HasMore:  false,
			})
			return
		}
		dirs, err := m.listConfiguredDirectories(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.Library.ListLibraryTargets(r.Context(), LibraryRequestContext{
			PluginID:    mp.getManifest().ID,
			AllowedDirs: dirs,
		}, pluginsdk.LibraryTargetQuery{
			MediaID:  mediaID,
			Season:   seasonPtr,
			Page:     page,
			PageSize: pageSize,
		})
		if err != nil {
			if errors.Is(err, ErrLibraryPolicyDenied) {
				writeBridgePolicyDenied(w, err.Error())
				return
			}
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if res == nil {
			res = &pluginsdk.LibraryTargetPage{
				MediaID:  mediaID,
				Items:    []pluginsdk.LibraryTargetItem{},
				Page:     page,
				PageSize: pageSize,
			}
		}
		if res.Items == nil {
			res.Items = []pluginsdk.LibraryTargetItem{}
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/library/artwork/resolve", withAuth(pluginsdk.PermMetadataRead, func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		var req pluginsdk.ResolveLibraryArtworkRequest
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if m.caps.Library == nil {
			writeBridgeJSON(w, http.StatusOK, pluginsdk.ResolveLibraryArtworkResponse{URL: ""})
			return
		}
		dirs, err := m.listConfiguredDirectories(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.Library.ResolveLibraryArtwork(r.Context(), LibraryRequestContext{
			PluginID:    mp.getManifest().ID,
			AllowedDirs: dirs,
		}, req)
		if err != nil {
			if errors.Is(err, ErrLibraryPolicyDenied) {
				writeBridgePolicyDenied(w, err.Error())
				return
			}
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		if res == nil {
			res = &pluginsdk.ResolveLibraryArtworkResponse{URL: ""}
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	// ==================== 11. 阶段 B：跨插件 RPC（exports 白名单 + 深度上限 4 + 30s 超时） ====================
	mux.HandleFunc("/host/v1/plugins/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "method not allowed"})
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, "/host/v1/plugins/")
		idx := strings.Index(rest, "/call/")
		if idx <= 0 {
			writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "路径格式应为 /host/v1/plugins/{target}/call/{action}"})
			return
		}
		targetRaw := rest[:idx]
		actionRaw := rest[idx+len("/call/"):]
		targetID, err := url.PathUnescape(targetRaw)
		if err != nil || strings.TrimSpace(targetID) == "" || strings.TrimSpace(actionRaw) == "" {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: "缺少目标插件 ID 或动作名称"})
			return
		}

		reqPerm := pluginsdk.PluginCallPermission(targetID)
		withAuth(reqPerm, func(w http.ResponseWriter, r *http.Request, caller *managedPlugin) {
			callerID := caller.getManifest().ID

			// 调用深度上限 4 守卫（防循环递归炸毁进程池）
			curDepth := 0
			if rawDepth := strings.TrimSpace(r.Header.Get(pluginsdk.HeaderCallDepth)); rawDepth != "" {
				if d, convErr := strconv.Atoi(rawDepth); convErr == nil && d > 0 {
					curDepth = d
				}
			}
			nextDepth := curDepth + 1
			if nextDepth > MaxCrossPluginCallDepth {
				m.logHost("WARN", "plugin:"+callerID, "拦截超深度跨插件 RPC 调用", map[string]any{
					"target": targetID,
					"action": actionRaw,
					"depth":  nextDepth,
				})
				writeBridgeJSON(w, http.StatusTooManyRequests, pluginsdk.APIResponse{
					Success: false,
					Message: fmt.Sprintf("跨插件调用深度超过上限 (%d)", MaxCrossPluginCallDepth),
				})
				return
			}

			targetMP := m.findPlugin(targetID)
			if targetMP == nil {
				writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "目标插件不存在: " + targetID})
				return
			}
			targetManifest := targetMP.getManifest()
			if !targetManifest.HasExport(actionRaw) {
				m.logHost("WARN", "plugin:"+callerID, "拦截未导出的跨插件动作调用", map[string]any{
					"target": targetManifest.ID,
					"action": actionRaw,
				})
				writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{
					Success: false,
					Message: fmt.Sprintf("目标插件 %s 未在 exports 中导出动作: %s", targetManifest.ID, actionRaw),
				})
				return
			}

			body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
			if err != nil {
				writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
				return
			}

			callCtx, cancel := context.WithTimeout(r.Context(), CrossPluginCallTimeout)
			defer cancel()
			callCtx = WithActionContext(callCtx, ActionContext{
				Actor:        "plugin:" + callerID,
				Role:         "plugin",
				CallerPlugin: callerID,
				CallDepth:    nextDepth,
				TraceID:      r.Header.Get(pluginsdk.HeaderTraceID),
			})

			status, respBody, ct, callErr := m.InvokeAction(callCtx, targetManifest.ID, "/"+strings.TrimPrefix(actionRaw, "/"), http.MethodPost, body, nil)
			if callErr != nil {
				writeBridgeJSON(w, status, pluginsdk.APIResponse{Success: false, Message: callErr.Error()})
				return
			}
			if ct == "" {
				ct = "application/json; charset=utf-8"
			}
			w.Header().Set("Content-Type", ct)
			w.WriteHeader(status)
			_, _ = w.Write(respBody)
		})(w, r)
	})

	// ==================== 年度报告三源只读统计能力桥（MoviePilot / Emby / Plex） ====================
	mux.HandleFunc("/host/v1/stats/mediaservers", withAuth(pluginsdk.PermMediaServerRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodGet {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "仅支持 GET"})
			return
		}
		if m.caps.AnnualStats == nil {
			writeBridgeJSON(w, http.StatusOK, map[string]any{"servers": []pluginsdk.AnnualMediaServerOverview{}})
			return
		}
		servers, err := m.caps.AnnualStats.ListAnnualMediaServers(r.Context())
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		writeBridgeJSON(w, http.StatusOK, map[string]any{"servers": servers})
	}))

	mux.HandleFunc("/host/v1/stats/mp-annual", withAuth("", func(w http.ResponseWriter, r *http.Request, mp *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "仅支持 POST"})
			return
		}
		manifest := mp.getManifest()
		hasPerm := func(perm string) bool {
			return manifest.HasPermission(perm) && m.isPermissionGranted(mp, perm)
		}
		scope := MPAnnualBridgeScope{
			AllowTransfer:    hasPerm(pluginsdk.PermTransferRead),
			AllowSubscribe:   hasPerm(pluginsdk.PermSubscribeRead),
			AllowSite:        hasPerm(pluginsdk.PermSiteRead),
			AllowMediaServer: hasPerm(pluginsdk.PermMediaServerRead),
		}
		if !scope.AllowTransfer && !scope.AllowSubscribe && !scope.AllowSite {
			w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonAuth)
			writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{
				Success: false,
				Message: "插件至少需声明并获授 transfer:read、subscribe:read 或 site:read 之一方可调用 /host/v1/stats/mp-annual",
			})
			return
		}
		if m.caps.AnnualStats == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "年度统计网关未配置"})
			return
		}
		var q pluginsdk.MPAnnualStatsQuery
		if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&q); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.AnnualStats.GetMPAnnualStats(r.Context(), q, scope)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/mediaserver/emby/annual", withAuth(pluginsdk.PermMediaServerRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "仅支持 POST"})
			return
		}
		if m.caps.AnnualStats == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "年度统计网关未配置"})
			return
		}
		var q pluginsdk.EmbyAnnualStatsQuery
		if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&q); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.AnnualStats.GetEmbyAnnualStats(r.Context(), q)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	mux.HandleFunc("/host/v1/mediaserver/plex/annual", withAuth(pluginsdk.PermMediaServerRead, func(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
		if r.Method != http.MethodPost {
			writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Success: false, Message: "仅支持 POST"})
			return
		}
		if m.caps.AnnualStats == nil {
			writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "年度统计网关未配置"})
			return
		}
		var q pluginsdk.PlexAnnualStatsQuery
		if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&q); err != nil {
			writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
			return
		}
		res, err := m.caps.AnnualStats.GetPlexAnnualStats(r.Context(), q)
		if err != nil {
			writeBridgeJSON(w, http.StatusInternalServerError, pluginsdk.APIResponse{Success: false, Message: sanitizeBridgeErrorText(err.Error())})
			return
		}
		writeBridgeJSON(w, http.StatusOK, res)
	}))

	return mux
}

// ---------------- 存储路径安全防线辅助 ----------------

func (m *Manager) listConfiguredDirectories(ctx context.Context) ([]pluginsdk.DirectoryMapping, error) {
	if m.caps.Directories == nil {
		return []pluginsdk.DirectoryMapping{}, nil
	}
	dirs, err := m.caps.Directories.ListDirectories(ctx)
	if err != nil {
		return nil, err
	}
	if dirs == nil {
		return []pluginsdk.DirectoryMapping{}, nil
	}
	return dirs, nil
}

// collectAllowedRoots 按用途收集宿主已配置的本地根目录白名单（target="" 表示所有本地可读目录；library_local 严格限定媒体库根）。
func (m *Manager) collectAllowedRoots(ctx context.Context, target string) ([]string, error) {
	dirs, err := m.listConfiguredDirectories(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	var roots []string
	addRoot := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if !filepath.IsAbs(clean) {
			return
		}
		if _, dup := seen[clean]; !dup {
			seen[clean] = struct{}{}
			roots = append(roots, clean)
		}
	}

	for _, d := range dirs {
		switch target {
		case pluginsdk.StorageWriteTargetLibraryLocal:
			addRoot(d.LibraryPath)
		default:
			addRoot(d.DownloadPath)
			addRoot(d.LibraryPath)
		}
	}
	return roots, nil
}

func rejectUnsafePath(p string) error {
	if strings.TrimSpace(p) == "" {
		return errors.New("路径不能为空")
	}
	if strings.ContainsRune(p, 0) {
		return errors.New("路径包含非法空字节")
	}
	slash := strings.ReplaceAll(p, "\\", "/")
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return errors.New("安全拦截：路径禁止包含 '..'")
		}
	}
	return nil
}

// validatePathInAllowedRoots 校验 targetPath 必须落在 allowedRoots 中至少一个根目录内，并对符号链接做逃逸检查。
func validatePathInAllowedRoots(targetPath string, allowedRoots []string, mustExist bool) (string, error) {
	if err := rejectUnsafePath(targetPath); err != nil {
		return "", err
	}
	if len(allowedRoots) == 0 {
		return "", errors.New("安全拦截：宿主未配置允许访问的本地媒体库根目录")
	}
	cleanTarget := filepath.Clean(targetPath)
	if !filepath.IsAbs(cleanTarget) {
		return "", errors.New("安全拦截：必须提供绝对路径")
	}

	resolvedTarget, err := resolvePathForRootCheck(cleanTarget, mustExist)
	if err != nil {
		return "", err
	}

	for _, root := range allowedRoots {
		realRoot, rErr := resolvePathForRootCheck(root, false)
		if rErr != nil {
			continue
		}
		rel, relErr := filepath.Rel(realRoot, resolvedTarget)
		if relErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel) {
			return resolvedTarget, nil
		}
	}
	return "", fmt.Errorf("安全拦截：目标路径 %q 不在已配置的媒体库根目录范围之内", targetPath)
}

func resolvePathForRootCheck(p string, mustExist bool) (string, error) {
	clean := filepath.Clean(p)
	if realPath, err := filepath.EvalSymlinks(clean); err == nil {
		return realPath, nil
	} else if mustExist {
		return "", fmt.Errorf("目标路径不存在或不可访问: %w", err)
	}
	// 文件或其多级子目录尚不存在：向上寻找最近已存在的祖先目录解析符号链接，再拼回后缀
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean, nil
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
		if realAnc, err := filepath.EvalSymlinks(cur); err == nil {
			parts := append([]string{realAnc}, tail...)
			return filepath.Join(parts...), nil
		}
	}
}

func listLocalDirectorySafe(dirPath string) ([]pluginsdk.StorageEntry, error) {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return nil, err
	}
	out := make([]pluginsdk.StorageEntry, 0, len(entries))
	for _, e := range entries {
		info, iErr := e.Info()
		if iErr != nil {
			continue
		}
		// 跳过指向目录外的符号链接条目
		if info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		out = append(out, pluginsdk.StorageEntry{
			Name:    e.Name(),
			Path:    filepath.Join(dirPath, e.Name()),
			IsDir:   e.IsDir(),
			Size:    info.Size(),
			ModTime: info.ModTime().Unix(),
		})
	}
	return out, nil
}

func parseStorageWritePayload(r *http.Request) (target, destPath string, overwrite bool, data []byte, statusCode int, err error) {
	ct := r.Header.Get("Content-Type")
	mediaType, _, _ := mime.ParseMediaType(ct)
	if strings.EqualFold(mediaType, "multipart/form-data") {
		if r.ContentLength > MaxStorageWriteBytes+(1<<20) {
			return "", "", false, nil, http.StatusRequestEntityTooLarge, errors.New("上传文件超过 20 MB 上限")
		}
		r.Body = http.MaxBytesReader(nil, r.Body, MaxStorageWriteBytes+(1<<20))
		mr, mErr := r.MultipartReader()
		if mErr != nil {
			return "", "", false, nil, http.StatusBadRequest, mErr
		}
		var fileData []byte
		hasFile := false
		for {
			part, pErr := mr.NextPart()
			if errors.Is(pErr, io.EOF) {
				break
			}
			if pErr != nil {
				var maxErr *http.MaxBytesError
				if errors.As(pErr, &maxErr) {
					return "", "", false, nil, http.StatusRequestEntityTooLarge, errors.New("上传文件超过 20 MB 上限")
				}
				return "", "", false, nil, http.StatusBadRequest, pErr
			}
			switch part.FormName() {
			case "target":
				b, _ := io.ReadAll(io.LimitReader(part, 128))
				target = strings.ToLower(strings.TrimSpace(string(b)))
			case "path":
				b, _ := io.ReadAll(io.LimitReader(part, 8192))
				destPath = strings.TrimSpace(string(b))
			case "overwrite":
				b, _ := io.ReadAll(io.LimitReader(part, 32))
				v := strings.TrimSpace(string(b))
				overwrite = strings.EqualFold(v, "true") || v == "1"
			case "file":
				hasFile = true
				raw, rErr := io.ReadAll(io.LimitReader(part, MaxStorageWriteBytes+1))
				if rErr != nil {
					var maxErr *http.MaxBytesError
					if errors.As(rErr, &maxErr) {
						return "", "", false, nil, http.StatusRequestEntityTooLarge, errors.New("写入文件超过 20 MB 上限")
					}
					return "", "", false, nil, http.StatusBadRequest, rErr
				}
				if int64(len(raw)) > MaxStorageWriteBytes {
					return "", "", false, nil, http.StatusRequestEntityTooLarge, errors.New("写入文件超过 20 MB 上限")
				}
				fileData = raw
			}
			_ = part.Close()
		}
		if !hasFile {
			return "", "", false, nil, http.StatusBadRequest, errors.New("缺少 multipart 文件字段 file")
		}
		return target, destPath, overwrite, fileData, http.StatusOK, nil
	}

	const maxJSONBytes = (MaxStorageWriteBytes*4)/3 + (256 << 10)
	if r.ContentLength > maxJSONBytes {
		return "", "", false, nil, http.StatusRequestEntityTooLarge, errors.New("写入文件超过 20 MB 上限")
	}
	var req pluginsdk.StorageWriteRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxJSONBytes+1)).Decode(&req); err != nil {
		return "", "", false, nil, http.StatusBadRequest, err
	}
	raw, dErr := base64.StdEncoding.DecodeString(req.ContentBase64)
	if dErr != nil {
		return "", "", false, nil, http.StatusBadRequest, fmt.Errorf("content_base64 解码失败: %w", dErr)
	}
	return strings.ToLower(strings.TrimSpace(req.Target)),
		strings.TrimSpace(req.Path),
		req.Overwrite,
		raw,
		http.StatusOK,
		nil
}

func (m *Manager) authenticateToken(token string) *managedPlugin {
	if token == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for tok, mp := range m.tokenIndex {
		if subtle.ConstantTimeCompare([]byte(tok), []byte(token)) == 1 {
			return mp
		}
	}
	return nil
}

func writeBridgeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeBridgePolicyDenied(w http.ResponseWriter, msg string) {
	w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonPolicy)
	writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: msg})
}

var (
	validDownloadContextHashRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	// reSensitiveKVInText 匹配文本或 URL Query 中夹带的常见敏感凭据参数，强制脱敏为 <key><sep>******。
	reSensitiveKVInText = regexp.MustCompile(`(?i)\b(passkey|authkey|rsskey|api_?key|access_?token|token|sign|signature|secret|cookie|password|pwd|credential|auth_?token)\s*([=:])\s*([^\s&;,"'<>()\[\]{}]+)`)
	// reURLUserInfoInText 匹配任意 URL 中内嵌的 user:pass@ 凭据并掩码。
	reURLUserInfoInText = regexp.MustCompile(`(?i)(https?|socks5h?)://[^/\s@]+@`)
	// reInlineDownloadURLInText 匹配可能夹带站点私有下载链接（download.php / .torrent / 含敏感查询参数）的 URL。
	reInlineDownloadURLInText = regexp.MustCompile(`(?i)https?://[^\s"'<>()\[\]{}]+`)
)

// SanitizeDownloadContextText 对下载上下文中的种子标题/副标题文本执行安全脱敏：
// 1. 掩码内嵌的 URL userinfo（user:pass@）；
// 2. 掩码 URL 或纯文本中出现的 passkey/authkey/token/sign/apikey/rsskey/secret/cookie/pwd 等凭据；
// 3. 对疑似私有种子下载链接（download.php / .torrent 或含敏感参数）抹除主机名与路径查询凭据，防止泄露私有站点域名与下载链接。
func SanitizeDownloadContextText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reInlineDownloadURLInText.ReplaceAllStringFunc(s, func(match string) string {
		low := strings.ToLower(match)
		if strings.Contains(low, "download.php") ||
			strings.Contains(low, ".torrent") ||
			reSensitiveKVInText.MatchString(match) ||
			strings.Contains(match, "@") {
			return "[redacted-url]"
		}
		return match
	})
	s = reURLUserInfoInText.ReplaceAllString(s, "$1://******@")
	s = reSensitiveKVInText.ReplaceAllString(s, "$1$2******")
	return s
}

func sanitizeBridgeErrorText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reURLUserInfoInText.ReplaceAllString(s, "$1://******@")
	s = reSensitiveKVInText.ReplaceAllString(s, "$1$2******")
	return s
}

func validateExternalIP(ctx context.Context, ip net.IP) error {
	if ip == nil {
		return errors.New("SSRF 安全策略拦截：禁止访问无效 IP")
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return errors.New("SSRF 安全策略拦截：禁止访问无效 IP")
	}
	addr = addr.Unmap()
	if domain.IsBlockedExternalIP(ctx, ip) {
		return fmt.Errorf("SSRF 安全策略拦截：目标地址 %s 属于受限内网/保留网段（如需放行内网或 FakeIP 网段，请配置 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES）", addr.String())
	}
	return nil
}

// validateExternalFetchURL 对插件委托宿主代发或插件源拉取的外网 HTTP 请求执行 SSRF 护栏校验：
// 仅允许 http/https，禁止内嵌账密、localhost、非规范数字 IPv4 与未在 IMAGE_PROXY_ALLOWED_PRIVATE_RANGES 白名单内的回环/RFC1918 私网/CGNAT/链路本地（含 IMDS 169.254.169.254）地址。
func validateExternalFetchURL(ctx context.Context, rawURL string) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("无效请求地址: %w", err)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("仅允许 http/https 协议，拒绝 %q", u.Scheme)
	}
	if u.User != nil {
		return errors.New("SSRF 安全策略拦截：禁止 URL 内嵌用户名/密码凭据")
	}
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(u.Hostname()), "."))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return errors.New("SSRF 安全策略拦截：禁止访问本机或内网域名")
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		unmapped := addr.Unmap()
		return validateExternalIP(ctx, net.IP(unmapped.AsSlice()))
	}
	if ip := net.ParseIP(host); ip != nil {
		return validateExternalIP(ctx, ip)
	}
	if domain.IsNonCanonicalNumericIPv4Host(host) {
		return fmt.Errorf("SSRF 安全策略拦截：禁止非规范数字 IP 主机名 %q", u.Hostname())
	}
	resolveCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ips, rerr := net.DefaultResolver.LookupIPAddr(resolveCtx, host)
	if rerr != nil || len(ips) == 0 {
		return fmt.Errorf("解析外网目标域名失败: %s", host)
	}
	for _, ipAddr := range ips {
		if err := validateExternalIP(ctx, ipAddr.IP); err != nil {
			return err
		}
	}
	return nil
}

// normalizeHostProxyURL 校验并规范化插件宿主网络代理地址。
// 支持 http://、https://、socks5://、socks5h:// 以及无协议前缀的 host:port（默认补全 http://）。
func normalizeHostProxyURL(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	pu, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("解析网络代理地址失败: %w", err)
	}
	if strings.TrimSpace(pu.Host) == "" {
		return nil, errors.New("网络代理地址缺少主机名")
	}
	scheme := strings.ToLower(strings.TrimSpace(pu.Scheme))
	switch scheme {
	case "http", "https", "socks5", "socks5h":
		pu.Scheme = scheme
	default:
		return nil, fmt.Errorf("不支持的网络代理协议 %q（仅支持 http/https/socks5/socks5h）", pu.Scheme)
	}
	if hp := canonicalHostProxyAddr(pu); hp != "" {
		pu.Host = hp
	}
	return pu, nil
}

func canonicalHostProxyAddr(u *url.URL) string {
	if u == nil || strings.TrimSpace(u.Host) == "" {
		return ""
	}
	if host, port, err := net.SplitHostPort(u.Host); err == nil && host != "" && port != "" {
		return net.JoinHostPort(host, port)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return ""
	}
	port := "80"
	switch strings.ToLower(strings.TrimSpace(u.Scheme)) {
	case "https":
		port = "443"
	case "socks5", "socks5h":
		port = "1080"
	}
	return net.JoinHostPort(host, port)
}

// newSSRFSafeHTTPClient 构造带连接期二次 IP 校验（防 DNS Rebinding）与重定向目标校验的安全 HTTP 客户端（纯直连）。
func newSSRFSafeHTTPClient(timeout time.Duration) *http.Client {
	cli, _ := newSSRFSafeHTTPClientWithProxy(timeout, nil, nil)
	return cli
}

// newSSRFSafeHTTPClientWithProxy 构造带 SSRF 护栏且支持受控代理拨号的安全 HTTP 客户端：
// 1. CheckRedirect 每一跳均执行 validateExternalFetchURL，严格拦截跳转到回环/私网/云元数据目标；
// 2. 仅当拨号目标精确匹配用户显式配置（或环境变量配置）的代理服务器 host:port 时，放行标准 net.Dialer；
// 3. 其余一切直连目标（无代理或命中 NO_PROXY）一律走连接期二次 IP 校验 DialContext，严防 DNS Rebinding。
func newSSRFSafeHTTPClientWithProxy(
	timeout time.Duration,
	proxyFn func(*http.Request) (*url.URL, error),
	allowedProxyAddrs map[string]struct{},
) (*http.Client, *http.Transport) {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	transport := &http.Transport{
		Proxy:                 proxyFn,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          32,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if len(allowedProxyAddrs) > 0 {
				if _, ok := allowedProxyAddrs[strings.ToLower(strings.TrimSpace(addr))]; ok {
					return dialer.DialContext(ctx, network, addr)
				}
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, fmt.Errorf("无效目标地址 %q: %w", addr, err)
			}
			cleanHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
			if cleanHost == "" || cleanHost == "localhost" || strings.HasSuffix(cleanHost, ".localhost") || strings.HasSuffix(cleanHost, ".local") || strings.HasSuffix(cleanHost, ".internal") {
				return nil, errors.New("SSRF 安全策略拦截：禁止连接本机或内网域名")
			}
			if parsedAddr, perr := netip.ParseAddr(cleanHost); perr == nil {
				unmapped := parsedAddr.Unmap()
				if err := validateExternalIP(ctx, net.IP(unmapped.AsSlice())); err != nil {
					return nil, err
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(unmapped.String(), port))
			}
			if ip := net.ParseIP(cleanHost); ip != nil {
				if err := validateExternalIP(ctx, ip); err != nil {
					return nil, err
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			}
			if domain.IsNonCanonicalNumericIPv4Host(cleanHost) {
				return nil, fmt.Errorf("SSRF 安全策略拦截：禁止连接非规范数字 IP 主机名 %q", host)
			}
			resolveCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			ips, rerr := net.DefaultResolver.LookupIPAddr(resolveCtx, cleanHost)
			cancel()
			if rerr != nil || len(ips) == 0 {
				return nil, fmt.Errorf("解析外网目标域名失败: %s", cleanHost)
			}
			for _, ipAddr := range ips {
				if err := validateExternalIP(ctx, ipAddr.IP); err != nil {
					return nil, err
				}
			}
			var lastErr error
			for _, ipAddr := range ips {
				conn, derr := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
				if derr == nil {
					return conn, nil
				}
				lastErr = derr
			}
			return nil, lastErr
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("超过最大允许重定向次数 (5)")
			}
			return validateExternalFetchURL(req.Context(), req.URL.String())
		},
	}, transport
}

const (
	defaultTransferSafetyPageLimit = 2000
	maxTransferSafetyPageLimit     = 5000
	defaultTransferSafetyMaxBytes  = 4 << 20 // 4 MiB，远低于 SDK 24 MiB 上限
	maxTransferSafetyMaxBytes      = 8 << 20 // 8 MiB 单页硬上限
	transferSafetySnapshotTTL      = 5 * time.Minute
	maxTransferSafetySnapshots     = 16
)

type transferSafetySnapshot struct {
	id        string
	pluginID  string
	items     []pluginsdk.TransferSafetyItem
	createdAt time.Time
	expiresAt time.Time
}

type transferSafetySnapshotStore struct {
	mu        sync.Mutex
	seq       uint64
	snapshots map[string]*transferSafetySnapshot
}

func newTransferSafetySnapshotStore() *transferSafetySnapshotStore {
	return &transferSafetySnapshotStore{
		snapshots: make(map[string]*transferSafetySnapshot),
	}
}

func (s *transferSafetySnapshotStore) create(pluginID string, items []pluginsdk.TransferSafetyItem, now time.Time) *transferSafetySnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredLocked(now)
	for len(s.snapshots) >= maxTransferSafetySnapshots {
		var oldestID string
		var oldestAt time.Time
		for id, sn := range s.snapshots {
			if oldestID == "" || sn.createdAt.Before(oldestAt) {
				oldestID = id
				oldestAt = sn.createdAt
			}
		}
		if oldestID == "" {
			break
		}
		delete(s.snapshots, oldestID)
	}
	s.seq++
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	id := fmt.Sprintf("ss-%d-%s", s.seq, hex.EncodeToString(rnd[:]))
	sn := &transferSafetySnapshot{
		id:        id,
		pluginID:  pluginID,
		items:     items,
		createdAt: now,
		expiresAt: now.Add(transferSafetySnapshotTTL),
	}
	s.snapshots[id] = sn
	return sn
}

func (s *transferSafetySnapshotStore) get(pluginID, snapshotID string, now time.Time) (*transferSafetySnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredLocked(now)
	sn, ok := s.snapshots[snapshotID]
	if !ok || sn.pluginID != pluginID {
		return nil, false
	}
	sn.expiresAt = now.Add(transferSafetySnapshotTTL)
	return sn, true
}

func (s *transferSafetySnapshotStore) delete(snapshotID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.snapshots, snapshotID)
}

func (s *transferSafetySnapshotStore) pruneExpiredLocked(now time.Time) {
	for id, sn := range s.snapshots {
		if !sn.expiresAt.After(now) {
			delete(s.snapshots, id)
		}
	}
}

func (m *Manager) loadFilteredSafetyItems(ctx context.Context) ([]pluginsdk.TransferSafetyItem, error) {
	rawItems, err := m.caps.TransferSafety.ListSafeTransferredItems(ctx)
	if err != nil {
		return nil, err
	}
	safe := make([]pluginsdk.TransferSafetyItem, 0, len(rawItems))
	for _, it := range rawItems {
		if !it.Status {
			continue
		}
		safe = append(safe, it)
	}
	sort.SliceStable(safe, func(i, j int) bool {
		return safe[i].TransferID < safe[j].TransferID
	})
	return safe, nil
}

func sliceSafetyPage(items []pluginsdk.TransferSafetyItem, offset, limit int, maxBytes int64) ([]pluginsdk.TransferSafetyItem, int, bool, error) {
	if offset < 0 || offset > len(items) {
		return nil, offset, false, errors.New("cursor 游标越界")
	}
	if offset == len(items) {
		return []pluginsdk.TransferSafetyItem{}, offset, false, nil
	}
	end := offset + limit
	if end > len(items) {
		end = len(items)
	}
	const envelopeOverhead int64 = 256
	budget := maxBytes - envelopeOverhead
	if budget < 512 {
		budget = 512
	}
	var used int64
	page := make([]pluginsdk.TransferSafetyItem, 0, end-offset)
	for i := offset; i < end; i++ {
		raw, err := json.Marshal(items[i])
		if err != nil {
			return nil, offset, false, fmt.Errorf("序列化安全索引条目失败: %w", err)
		}
		itemCost := int64(len(raw))
		if len(page) > 0 {
			itemCost++
		}
		if len(page) > 0 && used+itemCost > budget {
			break
		}
		page = append(page, items[i])
		used += itemCost
	}
	nextOffset := offset + len(page)
	hasMore := nextOffset < len(items)
	return page, nextOffset, hasMore, nil
}
