package strm

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// RedirectHandler 实现通用 /redirect 302 端点：
// - 原生支持路径/参数中未编码的 + 与 &（如 Disney+ / HDR10+ / Apple.TV+ / Fast & Furious）双候选无损解码；
// - 经 L0 domain.CloudLinkResolver 以 P0 最高优透传真实播放器 User-Agent 签发 302 直链；
// - 联动 StrmPlayHealth 记录播放健康指标。
type RedirectHandler struct {
	Resolver      domain.CloudLinkResolver
	Store         domain.StrmMetaStore
	Health        *PlayHealthMonitor
	SigningSecret string
	DefaultSlug   string
	Logger        *slog.Logger
}

// SetLogger 注入 STRM 重定向处理器结构化日志记录器。
func (h *RedirectHandler) SetLogger(l *slog.Logger) {
	if h != nil {
		h.Logger = l
	}
}

func NewRedirectHandler(resolver domain.CloudLinkResolver, store domain.StrmMetaStore, health *PlayHealthMonitor, signingSecret string) *RedirectHandler {
	return &RedirectHandler{
		Resolver:      resolver,
		Store:         store,
		Health:        health,
		SigningSecret: signingSecret,
		DefaultSlug:   "u115",
	}
}

// ParseRawQueryPreservingPlusAndAmp 从 RawQuery 中按已知键名边界无损提取参数，
// 避免标准 url.ParseQuery 将裸 '+' 错转为 ' ' 或被路径中裸 '&'（如 "Fast & Furious"）提前截断。
func ParseRawQueryPreservingPlusAndAmp(rawQuery string) (rawParams map[string]string, decodedCandidates map[string][]string) {
	knownKeys := map[string]bool{
		"storage": true, "pick_code": true, "pickcode": true,
		"path": true, "cloud_path": true,
		"share_code": true, "receive_code": true, "file_id": true,
		"sig": true,
	}
	rawParams = make(map[string]string)
	decodedCandidates = make(map[string][]string)
	if rawQuery == "" {
		return rawParams, decodedCandidates
	}

	// 按 '&' 分片，但仅当分片符合 "<knownKey>=" 时开启新键，否则拼接回上一个键（完整保留路径里的裸 &）
	segments := strings.Split(rawQuery, "&")
	var currentKey string
	for _, seg := range segments {
		if eq := strings.IndexByte(seg, '='); eq > 0 {
			candidateKey := seg[:eq]
			if knownKeys[candidateKey] {
				currentKey = candidateKey
				rawParams[currentKey] = seg[eq+1:]
				continue
			}
		}
		if currentKey != "" {
			rawParams[currentKey] += "&" + seg
		}
	}

	// 为每个字段生成双候选列表：[保留字面 '+' 的 PathUnescape 结果, 标准 QueryUnescape 结果]
	for k, rawVal := range rawParams {
		var cands []string
		// 候选 1：仅解码 %XX，绝不将 '+' 改为空格（完美守护 Disney+ / HDR10+ / Apple.TV+）
		if pUnesc, err := url.PathUnescape(rawVal); err == nil {
			cands = appendUniqueStr(cands, pUnesc)
		}
		// 候选 2：标准 QueryUnescape（兼容按 application/x-www-form-urlencoded 用 '+' 表示空格的客户端）
		if qUnesc, err := url.QueryUnescape(rawVal); err == nil {
			cands = appendUniqueStr(cands, qUnesc)
		}
		// 候选 3：原始值兜底
		cands = appendUniqueStr(cands, rawVal)
		decodedCandidates[k] = cands
	}
	return rawParams, decodedCandidates
}

func appendUniqueStr(slice []string, v string) []string {
	if v == "" {
		return slice
	}
	for _, s := range slice {
		if s == v {
			return slice
		}
	}
	return append(slice, v)
}

func isHexSig16(s string) bool {
	if len(s) != 16 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// ParseRedirectPathSegments 解析路径前置参数格式的 /redirect 路由：
//   - /redirect[/s/<storage>]/p/<pick_code>[/<sig16>][/<filename>]
//   - /redirect[/s/<storage>]/f/<file_id>[/<sig16>][/<filename>]
//   - /redirect[/s/<storage>]/share/<share_code>/<file_id>[/<sig16>][/<filename>]
func ParseRedirectPathSegments(reqPath string) (storage, pickCode, shareCode, fileID, sig string, ok bool) {
	trimmed := strings.TrimPrefix(reqPath, "/redirect")
	trimmed = strings.TrimPrefix(trimmed, "/")
	if trimmed == "" {
		return "", "", "", "", "", false
	}
	segs := strings.Split(trimmed, "/")
	idx := 0
	if len(segs) >= 3 && segs[0] == "s" && segs[1] != "" {
		storage = segs[1]
		idx = 2
	}
	if idx >= len(segs) {
		return "", "", "", "", "", false
	}
	switch segs[idx] {
	case "p":
		if idx+1 >= len(segs) || strings.TrimSpace(segs[idx+1]) == "" {
			return "", "", "", "", "", false
		}
		pickCode = segs[idx+1]
		if idx+2 < len(segs) && isHexSig16(segs[idx+2]) {
			// 若紧跟 16 位十六进制且不含扩展名点号，即判定为签名段
			sig = segs[idx+2]
		}
		return storage, pickCode, "", "", sig, true
	case "f":
		if idx+1 >= len(segs) || strings.TrimSpace(segs[idx+1]) == "" {
			return "", "", "", "", "", false
		}
		fileID = segs[idx+1]
		if idx+2 < len(segs) && isHexSig16(segs[idx+2]) {
			sig = segs[idx+2]
		}
		return storage, "", "", fileID, sig, true
	case "share":
		if idx+2 >= len(segs) || strings.TrimSpace(segs[idx+1]) == "" || strings.TrimSpace(segs[idx+2]) == "" {
			return "", "", "", "", "", false
		}
		shareCode = segs[idx+1]
		fileID = segs[idx+2]
		if idx+3 < len(segs) && isHexSig16(segs[idx+3]) {
			sig = segs[idx+3]
		}
		return storage, "", shareCode, fileID, sig, true
	default:
		return "", "", "", "", "", false
	}
}

// parsedRedirectFields 保存 Writer 与 RedirectHandler 共享解析契约产出的规范字段。
type parsedRedirectFields struct {
	storage        string
	pickCode       string
	shareCode      string
	receiveCode    string
	fileID         string
	sig            string
	pathCands      []string
	cloudPathCands []string
}

func parseRedirectFieldsFromRawURL(rawURL, defaultSlug string) parsedRedirectFields {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		if qIdx := strings.IndexByte(rawURL, '?'); qIdx >= 0 {
			return parseRedirectRequestFields(rawURL[:qIdx], rawURL[:qIdx], rawURL[qIdx+1:], defaultSlug)
		}
		return parseRedirectRequestFields(rawURL, rawURL, "", defaultSlug)
	}
	return parseRedirectRequestFields(u.Path, u.EscapedPath(), u.RawQuery, defaultSlug)
}

func trimRedirectPathPrefix(p string) string {
	if idx := strings.Index(p, "/redirect"); idx >= 0 {
		p = p[idx+len("/redirect"):]
	}
	return strings.TrimPrefix(p, "/")
}

func extractStructuredTailPath(reqPath string) string {
	trimmed := trimRedirectPathPrefix(reqPath)
	if trimmed == "" {
		return ""
	}
	segs := strings.Split(trimmed, "/")
	idx := 0
	if len(segs) >= 3 && segs[0] == "s" && segs[1] != "" {
		idx = 2
	}
	if idx >= len(segs) {
		return ""
	}
	var tailStart int
	switch segs[idx] {
	case "p", "f":
		tailStart = idx + 2
		if tailStart < len(segs) && isHexSig16(segs[tailStart]) {
			tailStart++
		}
	case "share":
		tailStart = idx + 3
		if tailStart < len(segs) && isHexSig16(segs[tailStart]) {
			tailStart++
		}
	default:
		return ""
	}
	if tailStart >= len(segs) {
		return ""
	}
	// 仅当尾部超过一段（包含目录层次 '/'）时才视为相对路径 {{path}}，单段为普通展示文件名
	if len(segs)-tailStart < 2 {
		return ""
	}
	return strings.Join(segs[tailStart:], "/")
}

func parseRedirectRequestFields(reqPath, escapedPath, rawQuery, defaultSlug string) parsedRedirectFields {
	_, cands := ParseRawQueryPreservingPlusAndAmp(rawQuery)
	firstOrEmpty := func(key string) string {
		if list := cands[key]; len(list) > 0 {
			return list[0]
		}
		return ""
	}

	storage := firstOrEmpty("storage")
	pickCode := firstOrEmpty("pick_code")
	if pickCode == "" {
		pickCode = firstOrEmpty("pickcode")
	}
	shareCode := firstOrEmpty("share_code")
	receiveCode := firstOrEmpty("receive_code")
	fileID := firstOrEmpty("file_id")
	sig := firstOrEmpty("sig")
	pathCands := append([]string(nil), cands["path"]...)
	cloudPathCands := append([]string(nil), cands["cloud_path"]...)

	// 支持清爽路径段格式（文件名在路径最末尾，零 query 尾巴）：
	//   /redirect[/s/<storage>]/p/<pick_code>[/<sig16>]/<filename>
	//   /redirect[/s/<storage>]/f/<file_id>[/<sig16>]/<filename>
	//   /redirect[/s/<storage>]/share/<share_code>/<file_id>[/<sig16>]/<filename>
	matchedStructured := false
	if pickCode == "" && shareCode == "" && fileID == "" {
		pStorage, pPick, pShare, pFileID, pSig, ok := ParseRedirectPathSegments(reqPath)
		if ok {
			matchedStructured = true
			if storage == "" && pStorage != "" {
				storage = pStorage
			}
			if pPick != "" {
				pickCode = pPick
			}
			if pShare != "" {
				shareCode = pShare
			}
			if fileID == "" && pFileID != "" {
				fileID = pFileID
			}
			if sig == "" && pSig != "" {
				sig = pSig
			}
		}
	}
	if storage == "" {
		storage = defaultSlug
	}

	// 路径段提取：
	// 1. 无任何结构化标识时，整个 /redirect/<relpath> 作为 pathCands 兜底；
	// 2. 结构化路径后若带有多级相对路径（如 /redirect/p/<pick>/<dir>/<file>），提取尾部相对路径；
	// 3. query 提供了 pick_code/file_id 但 URL 路径本身承载了多级相对路径（如 /redirect/{{path}}?pick_code=...），也提取该相对路径供签名与回查。
	if len(pathCands) == 0 {
		if matchedStructured {
			if rawTail := extractStructuredTailPath(escapedPath); rawTail != "" {
				if p1, err := url.PathUnescape(rawTail); err == nil {
					pathCands = appendUniqueStr(pathCands, p1)
				}
			}
			if tail := extractStructuredTailPath(reqPath); tail != "" {
				pathCands = appendUniqueStr(pathCands, tail)
			}
		} else {
			trimmed := trimRedirectPathPrefix(reqPath)
			rawTrimmed := trimRedirectPathPrefix(escapedPath)
			noStructuredID := pickCode == "" && shareCode == "" && fileID == ""
			if trimmed != "" && (noStructuredID || strings.Contains(trimmed, "/")) {
				if rawTrimmed != "" {
					if p1, err := url.PathUnescape(rawTrimmed); err == nil {
						pathCands = appendUniqueStr(pathCands, p1)
					}
				}
				pathCands = appendUniqueStr(pathCands, trimmed)
			}
		}
	}

	return parsedRedirectFields{
		storage:        storage,
		pickCode:       pickCode,
		shareCode:      shareCode,
		receiveCode:    receiveCode,
		fileID:         fileID,
		sig:            sig,
		pathCands:      pathCands,
		cloudPathCands: cloudPathCands,
	}
}

func (h *RedirectHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	startAt := time.Now()
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.Resolver == nil {
		http.Error(w, "cloud link resolver not configured", http.StatusServiceUnavailable)
		return
	}

	parsed := parseRedirectRequestFields(r.URL.Path, r.URL.EscapedPath(), r.URL.RawQuery, h.DefaultSlug)
	storage := parsed.storage
	pickCode := parsed.pickCode
	shareCode := parsed.shareCode
	receiveCode := parsed.receiveCode
	fileID := parsed.fileID
	sig := parsed.sig
	pathCands := parsed.pathCands
	cloudPathCands := parsed.cloudPathCands

	// 可选签名校验（按双候选匹配，防 '+' 编码差异误拒；兼容 /redirect/<filename>?pick_code=... 无 path 查询参数，以及 path/cloud_path 模板）
	if h.SigningSecret != "" {
		sigOK := VerifyRedirectSignature(h.SigningSecret, sig, storage, pickCode, shareCode, fileID, "")
		if !sigOK && len(pathCands) > 0 {
			for _, pc := range pathCands {
				if VerifyRedirectSignature(h.SigningSecret, sig, storage, pickCode, shareCode, fileID, pc) {
					sigOK = true
					break
				}
			}
		}
		if !sigOK && len(cloudPathCands) > 0 {
			for _, cc := range cloudPathCands {
				if VerifyRedirectSignature(h.SigningSecret, sig, storage, pickCode, shareCode, fileID, cc) {
					sigOK = true
					break
				}
			}
		}
		if !sigOK {
			if h.Logger != nil {
				h.Logger.WarnContext(r.Context(), "STRM 重定向签名校验失败",
					"storage", storage, "pick_code", pickCode, "reason", "invalid_signature")
			}
			http.Error(w, ErrInvalidSignature.Error(), http.StatusForbidden)
			return
		}
	}

	// 尝试用双候选路径查询 StrmMetaStore 补全 pick_code / cloud_path / share_code
	var matchedRec *domain.StrmRecord
	var resolvedCloudPath string
	if h.Store != nil {
		if pickCode != "" {
			matchedRec, _ = h.Store.GetStrmByPickCode(r.Context(), storage, pickCode)
		}
		if matchedRec == nil && fileID != "" {
			if rfStore, ok := h.Store.(interface {
				GetStrmByRemoteFileID(ctx context.Context, storageSlug, remoteFileID string) (*domain.StrmRecord, error)
			}); ok {
				matchedRec, _ = rfStore.GetStrmByRemoteFileID(r.Context(), storage, fileID)
			}
		}
		if matchedRec == nil {
			for _, pCand := range pathCands {
				if rec, _ := h.Store.GetStrmByRelPath(r.Context(), pCand); rec != nil {
					matchedRec = rec
					break
				}
				if rec, _ := h.Store.GetStrmByPath(r.Context(), pCand); rec != nil {
					matchedRec = rec
					break
				}
			}
		}
	}

	var fallbackCloudPaths []string
	if matchedRec != nil {
		if storage == "" {
			storage = matchedRec.StorageSlug
		}
		if pickCode == "" {
			pickCode = matchedRec.PickCode
		}
		if shareCode == "" {
			shareCode = matchedRec.ShareCode
			receiveCode = matchedRec.ShareReceiveCode
		}
		if fileID == "" {
			fileID = matchedRec.RemoteFileID
		}
		resolvedCloudPath = matchedRec.CloudPath
	} else if len(cloudPathCands) > 0 {
		fallbackCloudPaths = cloudPathCands
		resolvedCloudPath = cloudPathCands[0]
	} else if len(pathCands) > 0 {
		fallbackCloudPaths = pathCands
		resolvedCloudPath = pathCands[0]
	}

	if pickCode == "" && fileID == "" && (shareCode == "" || fileID == "") && resolvedCloudPath == "" {
		http.Error(w, ErrInvalidRedirectReq.Error(), http.StatusBadRequest)
		return
	}

	baseReq := domain.CloudLinkRequest{
		StorageSlug:      storage,
		PickCode:         pickCode,
		CloudPath:        resolvedCloudPath,
		ShareCode:        shareCode,
		ShareReceiveCode: receiveCode,
		RemoteFileID:     fileID,
		UserAgent:        r.Header.Get("User-Agent"),
		ClientIP:         extractRedirectClientIP(r),
		DeviceID:         extractRedirectDeviceID(r),
		Priority:         domain.QoSP0Realtime,
	}
	link, err := h.Resolver.ResolveDirectLink(r.Context(), baseReq)
	// LOOP8-08：纯路径且 DB 未命中时，保留 PathUnescape（保护 Disney+/HDR10+）为第一候选，
	// 仅在首个候选返回未找到错误时按候选序回退尝试 QueryUnescape 等后续候选（兼容 QueryEscape 编码空格 '+'）。
	if err != nil && matchedRec == nil && pickCode == "" && fileID == "" && shareCode == "" && len(fallbackCloudPaths) > 1 && isCloudLinkNotFoundErr(err) {
		for _, altPath := range fallbackCloudPaths[1:] {
			altReq := baseReq
			altReq.CloudPath = altPath
			altLink, altErr := h.Resolver.ResolveDirectLink(r.Context(), altReq)
			if altErr == nil {
				link = altLink
				err = nil
				resolvedCloudPath = altPath
				break
			}
			err = altErr
			if !isCloudLinkNotFoundErr(altErr) {
				break
			}
		}
	}
	if err != nil {
		if h.Logger != nil {
			h.Logger.WarnContext(r.Context(), "STRM 302 重定向解析云端直链失败",
				"storage", storage, "pick_code", pickCode, "cloud_path", resolvedCloudPath,
				"span_ms", time.Since(startAt).Milliseconds(), "error", err.Error())
		}
		http.Error(w, "failed to resolve cloud link", http.StatusBadGateway)
		if h.Health != nil && matchedRec != nil {
			h.Health.RecordOutcomeAsync(matchedRec.StrmPath, false)
		}
		return
	}

	if h.Logger != nil {
		h.Logger.DebugContext(r.Context(), "STRM 302 重定向成功",
			"storage", storage, "pick_code", pickCode, "from_cache", link.FromCache,
			"multi_playback_copy", link.MultiPlaybackCopy,
			"span_ms", time.Since(startAt).Milliseconds())
	}

	if link.MultiPlaybackCopy {
		w.Header().Set("X-MP-MultiPlayback", "COPY")
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", link.URL)
	w.WriteHeader(http.StatusFound)
	if h.Health != nil && matchedRec != nil {
		h.Health.RecordOutcomeAsync(matchedRec.StrmPath, true)
	}
}

func isCloudLinkNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") ||
		strings.Contains(msg, "不存在") ||
		strings.Contains(msg, "404")
}

func extractRedirectClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	remoteHost := r.RemoteAddr
	if h, _, err := net.SplitHostPort(remoteHost); err == nil {
		remoteHost = h
	}
	peerIP := net.ParseIP(strings.TrimSpace(remoteHost))
	if peerIP != nil && (peerIP.IsLoopback() || peerIP.IsPrivate()) {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				cand := strings.TrimSpace(parts[i])
				if ip := net.ParseIP(cand); ip != nil && !ip.IsLoopback() && !ip.IsPrivate() {
					return ip.String()
				}
			}
			if first := strings.TrimSpace(parts[0]); first != "" {
				return first
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			if ip := net.ParseIP(xri); ip != nil {
				return ip.String()
			}
		}
	}
	return strings.TrimSpace(remoteHost)
}

func extractRedirectDeviceID(r *http.Request) string {
	if r == nil {
		return ""
	}
	for _, k := range []string{"DeviceId", "deviceId", "device_id", "X-Plex-Client-Identifier"} {
		if v := strings.TrimSpace(r.URL.Query().Get(k)); v != "" {
			return v
		}
	}
	for _, h := range []string{"X-Emby-Device-Id", "X-Plex-Client-Identifier", "X-Ugreen-Client-Id", "UG-Client-Id", "Client-Id"} {
		if v := strings.TrimSpace(r.Header.Get(h)); v != "" {
			return v
		}
	}
	return ""
}

// ============================
// 内置线程安全内存 StrmMetaStore（供独立单测与轻量运行模式）
// ============================

var _ domain.StrmMetaStore = (*MemoryStore)(nil)

type MemoryStore struct {
	mu           sync.RWMutex
	nextID       int64
	byStrmPath   map[string]*domain.StrmRecord
	byRelPath    map[string]*domain.StrmRecord
	byPickCode   map[string]*domain.StrmRecord
	byFileID     map[string]*domain.StrmRecord
	byTransferID map[int64]*domain.StrmRecord
	mediaInfo    map[string]*domain.StrmMediaInfo
	miByRelPath  map[string]*domain.StrmMediaInfo
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		byStrmPath:   make(map[string]*domain.StrmRecord),
		byRelPath:    make(map[string]*domain.StrmRecord),
		byPickCode:   make(map[string]*domain.StrmRecord),
		byFileID:     make(map[string]*domain.StrmRecord),
		byTransferID: make(map[int64]*domain.StrmRecord),
		mediaInfo:    make(map[string]*domain.StrmMediaInfo),
		miByRelPath:  make(map[string]*domain.StrmMediaInfo),
	}
}

func (s *MemoryStore) GetStrmByPath(_ context.Context, strmPath string) (*domain.StrmRecord, error) {
	s.mu.RLock()
	r := s.byStrmPath[strmPath]
	s.mu.RUnlock()
	if r == nil {
		return nil, nil
	}
	cp := *r
	return &cp, nil
}

func (s *MemoryStore) GetStrmByRelPath(_ context.Context, mediaRelPath string) (*domain.StrmRecord, error) {
	s.mu.RLock()
	r := s.byRelPath[mediaRelPath]
	s.mu.RUnlock()
	if r == nil {
		return nil, nil
	}
	cp := *r
	return &cp, nil
}

func (s *MemoryStore) GetStrmByPickCode(_ context.Context, storageSlug, pickCode string) (*domain.StrmRecord, error) {
	s.mu.RLock()
	r := s.byPickCode[storageSlug+":"+pickCode]
	s.mu.RUnlock()
	if r == nil {
		return nil, nil
	}
	cp := *r
	return &cp, nil
}

func (s *MemoryStore) GetStrmByRemoteFileID(_ context.Context, storageSlug, remoteFileID string) (*domain.StrmRecord, error) {
	s.mu.RLock()
	r := s.byFileID[storageSlug+":"+remoteFileID]
	s.mu.RUnlock()
	if r == nil {
		return nil, nil
	}
	cp := *r
	return &cp, nil
}

func (s *MemoryStore) GetStrmByTransferID(_ context.Context, transferID int64) (*domain.StrmRecord, error) {
	s.mu.RLock()
	r := s.byTransferID[transferID]
	s.mu.RUnlock()
	if r == nil {
		return nil, nil
	}
	cp := *r
	return &cp, nil
}

func (s *MemoryStore) UpsertStrmRecord(_ context.Context, rec *domain.StrmRecord) error {
	if err := domain.AssertNotHTTPURL(rec.CloudPath); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *rec
	if old := s.byStrmPath[cp.StrmPath]; old != nil {
		cp.ID = old.ID
		if old.PickCode != "" && old.PickCode != cp.PickCode {
			delete(s.byPickCode, old.StorageSlug+":"+old.PickCode)
		}
	} else {
		s.nextID++
		cp.ID = s.nextID
	}
	if cp.UpdatedAt.IsZero() {
		cp.UpdatedAt = time.Now()
	}
	s.byStrmPath[cp.StrmPath] = &cp
	if cp.MediaRelPath != "" {
		s.byRelPath[cp.MediaRelPath] = &cp
	}
	if cp.PickCode != "" {
		s.byPickCode[cp.StorageSlug+":"+cp.PickCode] = &cp
	}
	if cp.RemoteFileID != "" {
		s.byFileID[cp.StorageSlug+":"+cp.RemoteFileID] = &cp
	}
	if cp.TransferID != nil {
		s.byTransferID[*cp.TransferID] = &cp
	}
	return nil
}

func (s *MemoryStore) DeleteStrmByPath(_ context.Context, strmPath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.byStrmPath[strmPath]; old != nil {
		delete(s.byStrmPath, strmPath)
		delete(s.byRelPath, old.MediaRelPath)
		if old.PickCode != "" {
			delete(s.byPickCode, old.StorageSlug+":"+old.PickCode)
		}
		if old.RemoteFileID != "" {
			delete(s.byFileID, old.StorageSlug+":"+old.RemoteFileID)
		}
		if old.TransferID != nil {
			delete(s.byTransferID, *old.TransferID)
		}
	}
	return nil
}

func (s *MemoryStore) RecordStrmPlayOutcome(_ context.Context, strmPath string, ok bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.byStrmPath[strmPath]
	if r == nil {
		return nil
	}
	now := time.Now()
	r.LastPlayAt = &now
	if ok {
		r.PlayOKCount++
	} else {
		r.PlayFailCount++
	}
	return nil
}

func (s *MemoryStore) GetStrmMediaInfo(_ context.Context, storageSlug, mediaKey string) (*domain.StrmMediaInfo, error) {
	s.mu.RLock()
	mi := s.mediaInfo[storageSlug+":"+mediaKey]
	s.mu.RUnlock()
	if mi == nil {
		return nil, nil
	}
	cp := *mi
	cp.Streams = append([]domain.MediaStream(nil), mi.Streams...)
	return &cp, nil
}

func (s *MemoryStore) GetStrmMediaInfoByRelPath(_ context.Context, mediaRelPath string) (*domain.StrmMediaInfo, error) {
	s.mu.RLock()
	mi := s.miByRelPath[mediaRelPath]
	s.mu.RUnlock()
	if mi == nil {
		return nil, nil
	}
	cp := *mi
	cp.Streams = append([]domain.MediaStream(nil), mi.Streams...)
	return &cp, nil
}

func (s *MemoryStore) UpsertStrmMediaInfo(_ context.Context, info *domain.StrmMediaInfo) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := *info
	cp.Streams = append([]domain.MediaStream(nil), info.Streams...)
	if cp.UpdatedAt.IsZero() {
		cp.UpdatedAt = time.Now()
	}
	s.mediaInfo[cp.StorageSlug+":"+cp.MediaKey] = &cp
	if cp.MediaRelPath != "" {
		s.miByRelPath[cp.MediaRelPath] = &cp
	}
	return nil
}

func (s *MemoryStore) ListStrmRecordsAfterID(_ context.Context, afterID int64, limit int) ([]domain.StrmRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 {
		limit = 1000
	}
	var all []domain.StrmRecord
	for _, r := range s.byStrmPath {
		if r.ID > afterID {
			all = append(all, *r)
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}
