package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

const storageBatchMaxItems = 50

type storageOpItem struct {
	Storage string `json:"storage"`
	Path    string `json:"path"`
	FileID  string `json:"fileid"`
	Type    string `json:"type"`
	Name    string `json:"name"`
}

type storageMoveTarget struct {
	Storage string `json:"storage"`
	Path    string `json:"path"`
	FileID  string `json:"fileid"`
}

type storageMoveRequest struct {
	Storage       string             `json:"storage"`
	Item          *storageOpItem     `json:"item"`
	Items         []storageOpItem    `json:"items"`
	Path          string             `json:"path"`
	FileID        string             `json:"fileid"`
	Type          string             `json:"type"`
	Name          string             `json:"name"`
	Target        *storageMoveTarget `json:"target"`
	TargetStorage string             `json:"target_storage"`
	TargetPath    string             `json:"target_path"`
	TargetFileID  string             `json:"target_fileid"`
	OnConflict    string             `json:"on_conflict"` // "" | "error" | "skip"
}

type storageDeleteRequest struct {
	Storage      string          `json:"storage"`
	Path         string          `json:"path"`
	FileID       string          `json:"fileid"`
	Type         string          `json:"type"`
	Name         string          `json:"name"`
	Items        []storageOpItem `json:"items"`
	OnlyEmptyDir bool            `json:"only_empty_dir"`
}

type storageRenameRequest struct {
	Storage   string `json:"storage"`
	Path      string `json:"path"`
	FileID    string `json:"fileid"`
	Type      string `json:"type"`
	NewName   string `json:"new_name"`
	Recursive bool   `json:"recursive"`
}

type storageOpItemResult struct {
	Name    string `json:"name,omitempty"`
	Path    string `json:"path,omitempty"`
	FileID  string `json:"fileid,omitempty"`
	Status  string `json:"status"` // moved | deleted | skipped | failed | conflict
	Reason  string `json:"reason,omitempty"`
	NewPath string `json:"new_path,omitempty"`
}

type storageBatchResponse struct {
	Success   bool                  `json:"success"`
	Message   string                `json:"message"`
	Detail    string                `json:"detail,omitempty"`
	Storage   string                `json:"storage,omitempty"`
	Target    string                `json:"target_path,omitempty"`
	Total     int                   `json:"total"`
	Succeeded int                   `json:"succeeded"`
	Skipped   int                   `json:"skipped"`
	Failed    int                   `json:"failed"`
	Conflicts []string              `json:"conflicts,omitempty"`
	Results   []storageOpItemResult `json:"results"`
}

type storageOpAuditEntry struct {
	Action     string
	Storage    string
	Total      int
	Succeeded  int
	Skipped    int
	Failed     int
	TargetPath string
	Warn       bool
	Reason     string
}

type resolvedCloudItem struct {
	FileID            string
	Path              string
	AuthoritativePath string
	Name              string
	ParentID          string
	ParentDir         string
	IsDir             bool
	DirKnown          bool
	ServerIsDir       bool
	ServerDirKnown    bool
	PathIDConflict    bool
}

func writeStorageOpError(w http.ResponseWriter, status int, detail string) {
	writeJSON(w, status, map[string]any{
		"detail":  detail,
		"success": false,
		"message": detail,
	})
}

func storageOpActorInfo(r *http.Request) (actor, authMethod string, interactive, isAPIToken bool) {
	if r == nil {
		return "direct", "direct", true, false
	}
	p, ok := PrincipalFromContext(r.Context())
	if !ok || p == nil {
		return "direct", "direct", true, false
	}
	authMethod = strings.TrimSpace(p.AuthMethod)
	if authMethod == "" {
		authMethod = "unknown"
	}
	interactive = p.Interactive
	isAPIToken = !p.Interactive
	if p.User != nil && strings.TrimSpace(p.User.Name) != "" {
		actor = strings.TrimSpace(p.User.Name)
	} else if p.Payload != nil && strings.TrimSpace(p.Payload.Username) != "" {
		actor = strings.TrimSpace(p.Payload.Username)
	} else if authMethod == "api_token" {
		actor = "api_token"
	} else {
		actor = "admin"
	}
	return actor, authMethod, interactive, isAPIToken
}

func (s *Server) logStorageOpAudit(r *http.Request, entry storageOpAuditEntry) {
	actor, authMethod, interactive, _ := storageOpActorInfo(r)
	var logger *slog.Logger
	if s != nil && s.deps.Logs != nil {
		scope := domain.ScopeSystem
		if entry.Storage == "u115" || entry.Storage == "u139" {
			scope = domain.ScopeCloud115
		}
		logger = s.deps.Logs.Logger(scope)
	}
	if logger == nil {
		logger = slog.Default()
	}
	ctx := context.Background()
	if r != nil {
		ctx = r.Context()
	}
	args := []any{
		"event", "storage_op_audit",
		"action", entry.Action,
		"actor", actor,
		"auth_method", authMethod,
		"interactive", interactive,
		"storage", entry.Storage,
		"total", entry.Total,
		"succeeded", entry.Succeeded,
		"skipped", entry.Skipped,
		"failed", entry.Failed,
		"target_path", entry.TargetPath,
	}
	if strings.TrimSpace(entry.Reason) != "" {
		args = append(args, "reason", strings.TrimSpace(entry.Reason))
	}
	msg := fmt.Sprintf("存储操作审计：%s (%s)", entry.Action, entry.Storage)
	if entry.Warn || entry.Failed > 0 {
		logger.WarnContext(ctx, msg, args...)
	} else {
		logger.InfoContext(ctx, msg, args...)
	}
}

func isSafeRenameEntryName(name string) bool {
	if !isValidSingleEntryName(name) {
		return false
	}
	if strings.Contains(name, "..") {
		return false
	}
	return true
}

func (s *Server) isCloudRootID(storage, rawID string) bool {
	id := strings.TrimSpace(rawID)
	if id == "" || id == "/" || id == "0" {
		return true
	}
	if storage == "u139" {
		if id == cloud139.RootIDPersonalNew || id == cloud139.RootIDPersonalOld {
			return true
		}
		if s != nil && s.deps.Cloud139 != nil {
			if rootID := strings.TrimSpace(s.deps.Cloud139.SnapshotCredential().RootID); rootID != "" && id == rootID {
				return true
			}
		}
	}
	return false
}

// collectProtectedStorageRoots 从系统配置 Directories 收集指定存储的下载根/媒体库根路径清单。
func (s *Server) collectProtectedStorageRoots(ctx context.Context, storage string) []string {
	seen := make(map[string]struct{})
	var roots []string
	addRoot := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		if idx := strings.Index(trimmed, ":"); idx > 0 {
			prefix := normalizeManualStorageSlug(trimmed[:idx])
			if prefix == storage {
				trimmed = trimmed[idx+1:]
			} else if prefix == "local" || IsSupportedCloudStorage(prefix) {
				return
			}
		}
		var clean string
		if storage == "local" {
			clean = filepath.Clean(trimmed)
			if clean == "" || clean == "." || clean == string(filepath.Separator) {
				return
			}
			if eval, err := domain.EvalNearestExistingSymlinks(clean); err == nil && eval != "" && eval != string(filepath.Separator) {
				if _, ok := seen[eval]; !ok {
					seen[eval] = struct{}{}
					roots = append(roots, eval)
				}
			}
		} else {
			clean = cleanCloudDisplayPath(trimmed)
			if clean == "/" {
				return
			}
		}
		if _, ok := seen[clean]; !ok {
			seen[clean] = struct{}{}
			roots = append(roots, clean)
		}
	}

	if s == nil || s.deps.DB == nil {
		return roots
	}
	raw, ok, err := s.deps.DB.GetConfig(ctx, "Directories")
	if err != nil || !ok || raw == nil {
		return roots
	}
	arr, ok := raw.([]any)
	if !ok {
		return roots
	}
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		strVal := func(k string) string {
			v, _ := m[k].(string)
			return strings.TrimSpace(v)
		}
		srcStorage := normalizeManualStorageSlug(strVal("storage"))
		if srcStorage == "" {
			srcStorage = normalizeManualStorageSlug(strVal("src_storage"))
		}
		if srcStorage == "" && storage == "local" {
			srcStorage = "local"
		}
		if srcStorage == storage {
			addRoot(strVal("download_path"))
			addRoot(strVal("dir_src_path"))
		}
		dstStorage := normalizeManualStorageSlug(strVal("library_storage"))
		if dstStorage == "" {
			dstStorage = normalizeManualStorageSlug(strVal("target_storage"))
		}
		if dstStorage == "" && storage == "local" {
			dstStorage = "local"
		}
		if dstStorage == storage {
			addRoot(strVal("library_path"))
			addRoot(strVal("dir_dest_path"))
		}
	}
	return roots
}

// matchProtectedLocalConfiguredRoot 检查本地路径是否等于某个受保护配置根或其任意祖先目录。
func matchProtectedLocalConfiguredRoot(targetPath string, protectedRoots []string) (string, bool) {
	cleanTarget := filepath.Clean(strings.TrimSpace(targetPath))
	if cleanTarget == "" || cleanTarget == "." || cleanTarget == string(filepath.Separator) {
		return "/", true
	}
	candidates := []string{cleanTarget}
	if eval, err := domain.EvalNearestExistingSymlinks(cleanTarget); err == nil && eval != "" && eval != cleanTarget {
		candidates = append(candidates, eval)
	}
	for _, cand := range candidates {
		candSlash := filepath.ToSlash(cand)
		for _, root := range protectedRoots {
			rootSlash := filepath.ToSlash(filepath.Clean(root))
			if rootSlash == "" || rootSlash == "/" {
				continue
			}
			if candSlash == rootSlash || strings.HasPrefix(rootSlash+"/", candSlash+"/") {
				return root, true
			}
		}
	}
	return "", false
}

// invalidateCloudCacheForNode 在删除/重命名/移动后清理本地 cloud_file_cache 节点与其路径子树（含目标残留缓存）。
func (s *Server) invalidateCloudCacheForNode(ctx context.Context, storage, fileID, oldPath, newPath string) {
	if s == nil || (storage != "u115" && storage != "u139") {
		return
	}
	fid := strings.TrimSpace(fileID)
	cleanOld := ""
	if strings.TrimSpace(oldPath) != "" {
		if p := cleanCloudDisplayPath(oldPath); p != "/" {
			cleanOld = p
		}
	}
	cleanNew := ""
	if strings.TrimSpace(newPath) != "" {
		if p := cleanCloudDisplayPath(newPath); p != "/" {
			cleanNew = p
		}
	}
	if s.deps.DB != nil {
		if cleanOld == "" && fid != "" {
			if cached, err := s.deps.DB.GetCloudFileCacheByID(ctx, storage, fid); err == nil && cached != nil {
				if p := cleanCloudDisplayPath(cached.CloudPath); p != "/" {
					cleanOld = p
				}
			}
		}
		if fid != "" {
			_ = s.deps.DB.DeleteCloudFileCache(ctx, storage, fid)
		}
		if cleanOld != "" {
			_ = s.deps.DB.DeleteCloudFileCacheSubtree(ctx, storage, cleanOld)
		}
		if cleanNew != "" && cleanNew != cleanOld {
			_ = s.deps.DB.DeleteCloudFileCacheSubtree(ctx, storage, cleanNew)
		}
	}
	if storage == "u115" && s.deps.Cloud115 != nil && s.deps.Cloud115.TreeStore() != nil {
		store := s.deps.Cloud115.TreeStore()
		if fid != "" {
			_ = store.DeleteNode(ctx, "u115", fid)
		}
		if subStore, ok := store.(cloud115.TreeSubtreeStore); ok {
			if cleanOld != "" {
				_ = subStore.DeleteSubtree(ctx, "u115", cleanOld)
			}
			if cleanNew != "" && cleanNew != cleanOld {
				_ = subStore.DeleteSubtree(ctx, "u115", cleanNew)
			}
		}
	}
}

// resolveCloudPathForStrmSync 优先从权威路径/展示路径解析云端路径，缺失时兜底查本地缓存。
func (s *Server) resolveCloudPathForStrmSync(ctx context.Context, storage, fileID, authoritativePath, fallbackPath string) string {
	for _, raw := range []string{authoritativePath, fallbackPath} {
		if strings.TrimSpace(raw) != "" {
			if clean := cleanCloudDisplayPath(raw); clean != "/" {
				return clean
			}
		}
	}
	if s != nil && s.deps.DB != nil && strings.TrimSpace(fileID) != "" {
		if cached, err := s.deps.DB.GetCloudFileCacheByID(ctx, storage, strings.TrimSpace(fileID)); err == nil && cached != nil {
			if clean := cleanCloudDisplayPath(cached.CloudPath); clean != "/" {
				return clean
			}
		}
	}
	return ""
}

// filterStrmMappingsForStorage 按云盘标识过滤 STRM 映射规则，防止多云（u115 / u139）存在相同 cloud_dir 时串盘落错本地目录。
func filterStrmMappingsForStorage(mappings []strm.SyncMapping, storage string) []strm.SyncMapping {
	want := normalizeManualStorageSlug(storage)
	if want == "" {
		return mappings
	}
	out := make([]strm.SyncMapping, 0, len(mappings))
	for _, m := range mappings {
		ms := normalizeManualStorageSlug(m.StorageSlug)
		if ms == "" && want == "u115" {
			ms = "u115"
		}
		if ms == want {
			out = append(out, m)
		}
	}
	return out
}

// syncStrmOnCloudDelete 在文件管理删除 115/139 文件或目录后，同步清理受影响的本地 .strm（含严格同主干伴生）、
// strm_record 与孤立媒体父目录（严守 StrmRoot 与分类目录边界，单条失败不中断其余条目）。
func (s *Server) syncStrmOnCloudDelete(ctx context.Context, storage, fileID, cloudPath string, isDir bool) {
	if s == nil || (storage != "u115" && storage != "u139") || s.deps.DB == nil {
		return
	}
	cleanCloud := ""
	if strings.TrimSpace(cloudPath) != "" {
		if p := cleanCloudDisplayPath(cloudPath); p != "/" {
			cleanCloud = p
		}
	}
	fid := strings.TrimSpace(fileID)
	if cleanCloud == "" && fid == "" {
		return
	}

	rtCfg := LoadStrmRuntimeConfig(ctx, s.deps.DB, s.deps.DefaultStrmRoot, s.deps.DefaultRedirectBaseURL)
	storageMappings := filterStrmMappingsForStorage(rtCfg.EffectiveMappings, storage)
	var proj domain.PathProjector
	if s.deps.StrmWriter != nil {
		proj = s.deps.StrmWriter.Projector()
	} else {
		proj = domain.PathProjector{StrmRoot: firstNonEmptyString(rtCfg.StrmOutputDir, s.deps.DefaultStrmRoot)}
	}
	baseStrmRoots := s.collectAllowedLibraryAndStrmRoots(ctx, true)

	affected := make(map[string]domain.StrmRecord)
	addRec := func(rec domain.StrmRecord) {
		p := strings.TrimSpace(rec.StrmPath)
		if p == "" {
			return
		}
		cleanP := filepath.Clean(p)
		if _, dup := affected[cleanP]; !dup {
			affected[cleanP] = rec
		}
	}
	if cleanCloud != "" {
		if recs, err := s.deps.DB.ListStrmByCloudPathPrefix(ctx, storage, cleanCloud); err == nil {
			for _, rec := range recs {
				addRec(rec)
			}
		}
		if !isDir {
			if mappedStrm, _, _, ok := strm.MatchMappingForCloudPath(cleanCloud, storageMappings, proj); ok && strings.TrimSpace(mappedStrm) != "" {
				if rec, err := s.deps.DB.GetStrmByPath(ctx, mappedStrm); err == nil && rec != nil {
					addRec(*rec)
				} else {
					addRec(domain.StrmRecord{StrmPath: mappedStrm, StorageSlug: storage, RemoteFileID: fid, CloudPath: cleanCloud})
				}
			}
		}
	}
	if fid != "" && !isDir {
		if rec, err := s.deps.DB.GetStrmByRemoteFileID(ctx, storage, fid); err == nil && rec != nil {
			addRec(*rec)
		}
	}
	if len(affected) == 0 {
		return
	}

	var logger *slog.Logger
	if s.deps.Logs != nil {
		logger = s.deps.Logs.Logger(domain.ScopeCloud115)
	}
	orderedStrms := make([]string, 0, len(affected))
	for cleanStrm := range affected {
		orderedStrms = append(orderedStrms, cleanStrm)
	}
	sort.Strings(orderedStrms)

	parentDirs := make(map[string]struct{}, len(orderedStrms))
	targetStrms := make([]string, 0, len(orderedStrms))
	for _, cleanStrm := range orderedStrms {
		targetStrms = append(targetStrms, cleanStrm)
		if s.deps.StrmWriter != nil {
			if err := s.deps.StrmWriter.SafeDeleteStrm(ctx, cleanStrm); err != nil {
				if logger != nil {
					logger.WarnContext(ctx, "文件管理删云盘后清理 STRM 失败",
						"storage", storage, "cloud_path", cleanCloud, "strm_path", cleanStrm, "error", err.Error())
				}
				continue
			}
		} else {
			if len(baseStrmRoots) == 0 {
				continue
			}
			validPath, verr := domain.ValidatePathStrictlyUnderRoots(cleanStrm, baseStrmRoots...)
			if verr != nil {
				continue
			}
			if !strings.HasSuffix(strings.ToLower(validPath), ".strm") {
				continue
			}
			if s.deps.WebhookProc != nil && s.deps.WebhookProc.SelfDeleteSuppressor != nil {
				s.deps.WebhookProc.SelfDeleteSuppressor.Record(validPath)
			}
			if err := os.Remove(validPath); err != nil && !os.IsNotExist(err) {
				continue
			}
			_ = s.deps.DB.DeleteStrmByPath(ctx, validPath)
			if s.deps.MediaServer != nil {
				_ = s.deps.MediaServer.ScheduleDeleteRefresh(ctx, "", validPath, domain.MediaTypeUnknown)
			}
			cleanStrm = validPath
		}
		s.cleanupStrmSiblingMediaSidecars(cleanStrm, baseStrmRoots)
		parentDirs[filepath.Dir(cleanStrm)] = struct{}{}
	}

	if len(parentDirs) > 0 {
		protectedRoots := s.collectProtectedLibraryAndStrmRoots(ctx, true, targetStrms...)
		ordered := make([]string, 0, len(parentDirs))
		for d := range parentDirs {
			ordered = append(ordered, d)
		}
		sort.Slice(ordered, func(i, j int) bool {
			return len(ordered[i]) > len(ordered[j])
		})
		for _, d := range ordered {
			chain.CleanupOrphanLibraryParents(d, protectedRoots)
		}
	}
}

// syncStrmOnCloudMoveOrRename 在文件管理重命名或移动 115/139 文件或目录后，同步联动迁移或清理受影响的本地 .strm
// （含同主干伴生）与 strm_record 记录，严守 StrmRoot 与分类目录边界，单条失败不中断其余条目。
func (s *Server) syncStrmOnCloudMoveOrRename(ctx context.Context, storage, fileID, oldCloudPath, newCloudPath string, isDir bool) {
	if s == nil || (storage != "u115" && storage != "u139") || s.deps.DB == nil {
		return
	}
	cleanOld := ""
	if strings.TrimSpace(oldCloudPath) != "" {
		if p := cleanCloudDisplayPath(oldCloudPath); p != "/" {
			cleanOld = p
		}
	}
	cleanNew := ""
	if strings.TrimSpace(newCloudPath) != "" {
		if p := cleanCloudDisplayPath(newCloudPath); p != "/" {
			cleanNew = p
		}
	}
	fid := strings.TrimSpace(fileID)
	if (cleanOld == "" && fid == "") || (cleanOld != "" && cleanOld == cleanNew) {
		return
	}

	affected := make(map[string]domain.StrmRecord)
	addRec := func(rec domain.StrmRecord) {
		p := strings.TrimSpace(rec.StrmPath)
		if p == "" {
			return
		}
		cleanP := filepath.Clean(p)
		if _, dup := affected[cleanP]; !dup {
			affected[cleanP] = rec
		}
	}
	if cleanOld != "" {
		if recs, err := s.deps.DB.ListStrmByCloudPathPrefix(ctx, storage, cleanOld); err == nil {
			for _, rec := range recs {
				addRec(rec)
			}
		}
	}
	if fid != "" && !isDir {
		if rec, err := s.deps.DB.GetStrmByRemoteFileID(ctx, storage, fid); err == nil && rec != nil {
			addRec(*rec)
		}
	}
	if len(affected) == 0 {
		return
	}

	rtCfg := LoadStrmRuntimeConfig(ctx, s.deps.DB, s.deps.DefaultStrmRoot, s.deps.DefaultRedirectBaseURL)
	storageMappings := filterStrmMappingsForStorage(rtCfg.EffectiveMappings, storage)
	var proj domain.PathProjector
	if s.deps.StrmWriter != nil {
		proj = s.deps.StrmWriter.Projector()
	} else {
		proj = domain.PathProjector{StrmRoot: firstNonEmptyString(rtCfg.StrmOutputDir, s.deps.DefaultStrmRoot)}
	}
	baseStrmRoots := s.collectAllowedLibraryAndStrmRoots(ctx, true)
	isInsideBDMV := func(p string) bool {
		up := strings.ToUpper(strings.ReplaceAll(p, `\`, "/"))
		return strings.Contains(up, "/BDMV/")
	}

	var logger *slog.Logger
	if s.deps.Logs != nil {
		logger = s.deps.Logs.Logger(domain.ScopeCloud115)
	}
	orderedOldStrms := make([]string, 0, len(affected))
	for oldStrm := range affected {
		orderedOldStrms = append(orderedOldStrms, oldStrm)
	}
	sort.Strings(orderedOldStrms)

	parentDirs := make(map[string]struct{}, len(orderedOldStrms))
	targetStrms := make([]string, 0, len(orderedOldStrms))

	for _, oldStrm := range orderedOldStrms {
		rec := affected[oldStrm]
		targetStrms = append(targetStrms, oldStrm)
		recCloud := ""
		if strings.TrimSpace(rec.CloudPath) != "" {
			recCloud = cleanCloudDisplayPath(rec.CloudPath)
		}
		updatedCloud := ""
		if cleanNew != "" {
			if cleanOld != "" && recCloud != "" {
				if recCloud == cleanOld {
					updatedCloud = cleanNew
				} else if strings.HasPrefix(recCloud, cleanOld+"/") {
					updatedCloud = cleanNew + strings.TrimPrefix(recCloud, cleanOld)
				}
			} else if !isDir {
				updatedCloud = cleanNew
			}
		}

		newValid := updatedCloud != "" && !isInsideBDMV(updatedCloud) &&
			strm.IsSupportedStrmVideoExt(path.Base(updatedCloud)) &&
			!strm.IsStagingCloudPath(updatedCloud, rtCfg.StagingPrefixes)
		if s.deps.StrmWriter != nil && newValid {
			if targetStrm, mediaRel, mapping, ok := strm.MatchMappingForCloudPath(updatedCloud, storageMappings, proj); ok && mapping != nil && mapping.Enabled {
				in := strm.WriteInput{
					MediaRelPath:   mediaRel,
					TargetStrmPath: targetStrm,
					StorageSlug:    firstNonEmptyString(rec.StorageSlug, mapping.StorageSlug, storage),
					RemoteFileID:   firstNonEmptyString(rec.RemoteFileID, fid),
					PickCode:       rec.PickCode,
					CloudPath:      updatedCloud,
					FileSize:       rec.FileSize,
					SHA1:           rec.SHA1,
					Source:         firstNonEmptyString(rec.Source, "storage_ops"),
					TransferID:     rec.TransferID,
					CloudUploaded:  true,
				}
				if _, err := s.deps.StrmWriter.MoveOrRenameStrm(ctx, oldStrm, in, rtCfg.StrmFollowSubtitles); err != nil {
					if logger != nil {
						logger.WarnContext(ctx, "文件管理改名/移动云盘后迁移 STRM 失败",
							"storage", storage, "old_strm", oldStrm, "new_strm", targetStrm, "error", err.Error())
					}
					continue
				}
				if filepath.Dir(oldStrm) != filepath.Dir(filepath.Clean(targetStrm)) {
					parentDirs[filepath.Dir(oldStrm)] = struct{}{}
				}
				continue
			}
		}

		// 移出了启用映射范围、移入中转目录或改名后不再为视频文件：安全清理旧 .strm 与严格同 stem 伴生
		if s.deps.StrmWriter != nil {
			if err := s.deps.StrmWriter.SafeDeleteStrm(ctx, oldStrm); err != nil {
				if logger != nil {
					logger.WarnContext(ctx, "文件管理改名/移动云盘后清理失效 STRM 失败",
						"storage", storage, "old_strm", oldStrm, "new_cloud", updatedCloud, "error", err.Error())
				}
				continue
			}
		} else {
			if len(baseStrmRoots) == 0 {
				continue
			}
			validPath, verr := domain.ValidatePathStrictlyUnderRoots(oldStrm, baseStrmRoots...)
			if verr != nil || !strings.HasSuffix(strings.ToLower(validPath), ".strm") {
				continue
			}
			if s.deps.WebhookProc != nil && s.deps.WebhookProc.SelfDeleteSuppressor != nil {
				s.deps.WebhookProc.SelfDeleteSuppressor.Record(validPath)
			}
			if err := os.Remove(validPath); err != nil && !os.IsNotExist(err) {
				continue
			}
			_ = s.deps.DB.DeleteStrmByPath(ctx, validPath)
			oldStrm = validPath
		}
		s.cleanupStrmSiblingMediaSidecars(oldStrm, baseStrmRoots)
		parentDirs[filepath.Dir(oldStrm)] = struct{}{}
	}

	if len(parentDirs) > 0 {
		protectedRoots := s.collectProtectedLibraryAndStrmRoots(ctx, true, targetStrms...)
		ordered := make([]string, 0, len(parentDirs))
		for d := range parentDirs {
			ordered = append(ordered, d)
		}
		sort.Slice(ordered, func(i, j int) bool {
			return len(ordered[i]) > len(ordered[j])
		})
		for _, d := range ordered {
			chain.CleanupOrphanLibraryParents(d, protectedRoots)
		}
	}
}

// collectProtectedCloudRootIDs 将受保护云盘目录及其全部祖先目录解析为真实 fileid 映射（fileid -> 保护路径），
// 防止客户端传入无害假 path 搭配受保护目录真实 fileid 绕过路径校验。
func (s *Server) collectProtectedCloudRootIDs(ctx context.Context, storage string, protectedRoots []string) map[string]string {
	out := make(map[string]string)
	if len(protectedRoots) == 0 || (storage != "u115" && storage != "u139") {
		return out
	}
	seenPaths := make(map[string]struct{})
	var candidates []string
	for _, root := range protectedRoots {
		clean := cleanCloudDisplayPath(root)
		if clean == "/" {
			continue
		}
		segs := strings.Split(strings.TrimPrefix(clean, "/"), "/")
		acc := ""
		for _, seg := range segs {
			if seg == "" {
				continue
			}
			acc += "/" + seg
			if _, ok := seenPaths[acc]; !ok {
				seenPaths[acc] = struct{}{}
				candidates = append(candidates, acc)
			}
		}
	}

	for _, p := range candidates {
		var fid string
		if s.deps.DB != nil {
			for _, cand := range []string{p, p + "/"} {
				if cached, err := s.deps.DB.GetCloudFileCacheByPath(ctx, storage, cand); err == nil && cached != nil && strings.TrimSpace(cached.RemoteFileID) != "" {
					fid = strings.TrimSpace(cached.RemoteFileID)
					break
				}
			}
		}
		if fid == "" && storage == "u115" && s.deps.Cloud115 != nil && (s.deps.Cloud115.HasOpenAPIChannel() || s.deps.Cloud115.HasCookieChannel()) {
			gCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			item, gerr := s.deps.Cloud115.GetItem(gCtx, p)
			cancel()
			if gerr == nil && item != nil && strings.TrimSpace(item.FileID) != "" {
				fid = strings.TrimSpace(item.FileID)
			}
		}
		if fid == "" && storage == "u139" && s.deps.Cloud139 != nil && s.deps.Cloud139.HasAuth() {
			gCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
			item, gerr := s.deps.Cloud139.GetItemStrict(gCtx, p)
			cancel()
			if gerr == nil && item != nil && strings.TrimSpace(item.FileID) != "" {
				fid = strings.TrimSpace(item.FileID)
			}
		}
		if fid != "" && !s.isCloudRootID(storage, fid) {
			if _, exists := out[fid]; !exists {
				out[fid] = p
			}
		}
	}
	return out
}

// checkCloudProtectedTarget 对客户端声明路径、服务端权威路径、受保护目录真实 fileid 及路径/ID 一致性执行多重校验。
func (s *Server) checkCloudProtectedTarget(
	storage, actionLabel, rawPath, rawFID string,
	meta resolvedCloudItem,
	protectedRoots []string,
	protectedIDs map[string]string,
) (reason string, auditReason string, blocked bool) {
	if s.isCloudRootID(storage, meta.FileID) || (rawFID != "" && s.isCloudRootID(storage, rawFID)) {
		return fmt.Sprintf("禁止%s云盘根目录", actionLabel), "protected_cloud_root", true
	}
	if rawPath != "" {
		cleanRaw := cleanCloudDisplayPath(rawPath)
		if cleanRaw == "/" {
			return fmt.Sprintf("禁止%s云盘根目录", actionLabel), "protected_cloud_root", true
		}
		if blockedRoot, hit := matchProtectedCloudRoot(cleanRaw, protectedRoots); hit {
			return fmt.Sprintf("禁止%s受保护的云盘媒体库/下载配置目录或其上级目录（命中：%s）", actionLabel, blockedRoot), "protected_configured_root", true
		}
	}
	if meta.AuthoritativePath != "" {
		if meta.AuthoritativePath == "/" {
			return fmt.Sprintf("禁止%s云盘根目录", actionLabel), "protected_cloud_root", true
		}
		if blockedRoot, hit := matchProtectedCloudRoot(meta.AuthoritativePath, protectedRoots); hit {
			return fmt.Sprintf("禁止%s受保护的云盘媒体库/下载配置目录或其上级目录（命中：%s）", actionLabel, blockedRoot), "protected_configured_root", true
		}
	}
	if meta.Path != "" && meta.Path != meta.AuthoritativePath {
		if meta.Path == "/" {
			return fmt.Sprintf("禁止%s云盘根目录", actionLabel), "protected_cloud_root", true
		}
		if blockedRoot, hit := matchProtectedCloudRoot(meta.Path, protectedRoots); hit {
			return fmt.Sprintf("禁止%s受保护的云盘媒体库/下载配置目录或其上级目录（命中：%s）", actionLabel, blockedRoot), "protected_configured_root", true
		}
	}
	for _, checkID := range []string{meta.FileID, rawFID} {
		if checkID == "" {
			continue
		}
		if blockedPath, hit := protectedIDs[checkID]; hit {
			return fmt.Sprintf("禁止%s受保护的云盘媒体库/下载配置目录或其上级目录（命中：%s）", actionLabel, blockedPath), "protected_configured_root", true
		}
	}
	if meta.PathIDConflict {
		return "请求中的路径与 fileid 不匹配，出于安全限制拒绝操作", "path_fileid_mismatch", true
	}
	return "", "", false
}

func (s *Server) resolveCloudItemForOp(ctx context.Context, storage, rawFID, rawPath, rawType, rawName string) resolvedCloudItem {
	clientFID := strings.TrimSpace(rawFID)
	clientPath := ""
	if strings.TrimSpace(rawPath) != "" {
		clientPath = cleanCloudDisplayPath(rawPath)
	}
	clientTypeLow := strings.ToLower(strings.TrimSpace(rawType))
	clientIsDir := false
	clientDirKnown := false
	if clientTypeLow == "dir" || clientTypeLow == "directory" || clientTypeLow == "folder" {
		clientIsDir = true
		clientDirKnown = true
	} else if clientTypeLow == "file" {
		clientIsDir = false
		clientDirKnown = true
	}

	res := resolvedCloudItem{
		FileID: clientFID,
		Name:   strings.TrimSpace(rawName),
	}

	if storage == "u115" {
		if clientFID != "" && !s.isCloudRootID("u115", clientFID) {
			// 1. 先查本地服务端缓存（按 fileid）
			if s.deps.DB != nil {
				if cached, err := s.deps.DB.GetCloudFileCacheByID(ctx, "u115", clientFID); err == nil && cached != nil {
					if cp := cleanCloudDisplayPath(cached.CloudPath); cp != "/" {
						res.AuthoritativePath = cp
					}
					if strings.TrimSpace(cached.ParentCID) != "" {
						res.ParentID = strings.TrimSpace(cached.ParentCID)
					}
					res.ServerIsDir = cached.IsDir
					res.ServerDirKnown = true
				}
			}
			if s.deps.Cloud115 != nil && s.deps.Cloud115.TreeStore() != nil && (res.AuthoritativePath == "" || !res.ServerDirKnown) {
				if node, err := s.deps.Cloud115.TreeStore().GetByFileID(ctx, "u115", clientFID); err == nil && node != nil {
					if res.AuthoritativePath == "" {
						if cp := cleanCloudDisplayPath(node.CloudPath); cp != "/" {
							res.AuthoritativePath = cp
						}
					}
					if res.ParentID == "" && strings.TrimSpace(node.ParentCID) != "" {
						res.ParentID = strings.TrimSpace(node.ParentCID)
					}
					if !res.ServerDirKnown {
						res.ServerIsDir = node.IsDir
						res.ServerDirKnown = true
					}
				}
			}
			// 2. 只要有 OpenAPI 通道，始终按 fileid 实时查 GetInfoByID 获取权威路径与权威类型，禁止因客户端伪造 path/type 跳过
			if s.deps.Cloud115 != nil && s.deps.Cloud115.HasOpenAPIChannel() {
				infoCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				info, ierr := s.deps.Cloud115.GetInfoByID(infoCtx, domain.QoSP0Realtime, clientFID)
				cancel()
				if ierr == nil && info != nil {
					var segs []string
					var lastAncID string
					for _, anc := range info.Paths {
						if anc.Name != "" && anc.FileID.String() != "0" {
							segs = append(segs, anc.Name)
						}
						if aid := strings.TrimSpace(anc.FileID.String()); aid != "" {
							lastAncID = aid
						}
					}
					if fn := strings.TrimSpace(info.FileName); fn != "" {
						segs = append(segs, fn)
						res.Name = fn
					}
					if len(segs) > 0 {
						res.AuthoritativePath = cleanCloudDisplayPath("/" + strings.Join(segs, "/"))
					}
					if lastAncID != "" {
						res.ParentID = lastAncID
					}
					if cat := strings.TrimSpace(info.FileCategory.String()); cat != "" {
						res.ServerIsDir = cat == "0"
						res.ServerDirKnown = true
					}
				}
			}
			// 3. 若客户端同时传了 path，但服务端权威路径仍未获取，校验 clientPath 对应的 fileid 是否一致
			if clientPath != "" && clientPath != "/" && res.AuthoritativePath == "" {
				if s.deps.Cloud115 != nil && (s.deps.Cloud115.HasOpenAPIChannel() || s.deps.Cloud115.HasCookieChannel()) {
					gCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
					item, gerr := s.deps.Cloud115.GetItem(gCtx, clientPath)
					cancel()
					if gerr == nil && item != nil && strings.TrimSpace(item.FileID) != "" {
						if strings.TrimSpace(item.FileID) == clientFID {
							res.AuthoritativePath = cleanCloudDisplayPath(item.Path)
							if res.Name == "" {
								res.Name = strings.TrimSpace(item.Name)
							}
							if res.ParentID == "" && strings.TrimSpace(item.ParentCID) != "" {
								res.ParentID = strings.TrimSpace(item.ParentCID)
							}
							res.ServerIsDir = item.IsDir
							res.ServerDirKnown = true
						} else {
							res.PathIDConflict = true
						}
					}
				} else if cached := s.lookupCloud115CachedNode(ctx, clientPath); cached != nil && strings.TrimSpace(cached.RemoteFileID) != "" {
					if strings.TrimSpace(cached.RemoteFileID) == clientFID {
						res.AuthoritativePath = cleanCloudDisplayPath(cached.CloudPath)
						if res.ParentID == "" {
							res.ParentID = strings.TrimSpace(cached.ParentCID)
						}
						res.ServerIsDir = cached.IsDir
						res.ServerDirKnown = true
					} else {
						res.PathIDConflict = true
					}
				}
			}
		} else if clientFID == "" && clientPath != "" && clientPath != "/" {
			// 未提供 fileid，按路径查缓存与实时接口
			if cached := s.lookupCloud115CachedNode(ctx, clientPath); cached != nil {
				res.FileID = strings.TrimSpace(cached.RemoteFileID)
				if cp := cleanCloudDisplayPath(cached.CloudPath); cp != "/" {
					res.AuthoritativePath = cp
				}
				res.ParentID = strings.TrimSpace(cached.ParentCID)
				res.ServerIsDir = cached.IsDir
				res.ServerDirKnown = true
			}
			if s.deps.Cloud115 != nil && (s.deps.Cloud115.HasOpenAPIChannel() || s.deps.Cloud115.HasCookieChannel()) {
				gCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				item, gerr := s.deps.Cloud115.GetItem(gCtx, clientPath)
				cancel()
				if gerr == nil && item != nil && strings.TrimSpace(item.FileID) != "" {
					res.FileID = strings.TrimSpace(item.FileID)
					if cp := cleanCloudDisplayPath(item.Path); cp != "/" {
						res.AuthoritativePath = cp
					}
					if strings.TrimSpace(item.Name) != "" {
						res.Name = strings.TrimSpace(item.Name)
					}
					if strings.TrimSpace(item.ParentCID) != "" {
						res.ParentID = strings.TrimSpace(item.ParentCID)
					}
					res.ServerIsDir = item.IsDir
					res.ServerDirKnown = true
				}
			}
		}
	} else if storage == "u139" {
		if clientFID != "" && !s.isCloudRootID("u139", clientFID) {
			// 1. 始终按 clientFID 查本地缓存与内存缓存获取服务端权威路径与类型（严禁因 clientPath 非空跳过）
			if s.deps.DB != nil {
				if cached, err := s.deps.DB.GetCloudFileCacheByID(ctx, "u139", clientFID); err == nil && cached != nil {
					if cp := cleanCloudDisplayPath(cached.CloudPath); cp != "/" {
						res.AuthoritativePath = cp
					}
					if strings.TrimSpace(cached.ParentCID) != "" {
						res.ParentID = strings.TrimSpace(cached.ParentCID)
					}
					res.ServerIsDir = cached.IsDir
					res.ServerDirKnown = true
				}
			}
			if s.deps.Cloud139 != nil {
				if cached, ok := s.deps.Cloud139.LookupCachedItemByID(clientFID); ok && cached != nil {
					if cp := cleanCloudDisplayPath(cached.Path); cp != "/" {
						res.AuthoritativePath = cp
					}
					if strings.TrimSpace(cached.Name) != "" {
						res.Name = strings.TrimSpace(cached.Name)
					}
					if strings.TrimSpace(cached.ParentID) != "" {
						res.ParentID = strings.TrimSpace(cached.ParentID)
					}
					res.ServerIsDir = cached.IsDir
					res.ServerDirKnown = true
				}
			}
			// 2. 若客户端同时提供了 path，通过 GetItemStrict 交叉核验：仅当返回 FileID == clientFID 才采信；冲突则置 PathIDConflict
			if clientPath != "" && clientPath != "/" && s.deps.Cloud139 != nil && s.deps.Cloud139.HasAuth() {
				gCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				item, gerr := s.deps.Cloud139.GetItemStrict(gCtx, clientPath)
				cancel()
				if gerr == nil && item != nil && strings.TrimSpace(item.FileID) != "" {
					if strings.TrimSpace(item.FileID) == clientFID {
						if cp := cleanCloudDisplayPath(item.Path); cp != "/" {
							res.AuthoritativePath = cp
						}
						if strings.TrimSpace(item.Name) != "" {
							res.Name = strings.TrimSpace(item.Name)
						}
						if strings.TrimSpace(item.ParentID) != "" {
							res.ParentID = strings.TrimSpace(item.ParentID)
						}
						res.ServerIsDir = item.IsDir
						res.ServerDirKnown = true
					} else {
						res.PathIDConflict = true
					}
				}
			}
			// 3. 若服务端仍未知节点类型，调用 ProbeIsDirByID 实探
			if !res.ServerDirKnown && s.deps.Cloud139 != nil {
				if probed, known := s.deps.Cloud139.ProbeIsDirByID(ctx, clientFID); known {
					res.ServerIsDir = probed
					res.ServerDirKnown = true
				}
			}
		} else if clientFID == "" && clientPath != "" && clientPath != "/" {
			if s.deps.Cloud139 != nil && s.deps.Cloud139.HasAuth() {
				gCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				item, gerr := s.deps.Cloud139.GetItemStrict(gCtx, clientPath)
				cancel()
				if gerr == nil && item != nil && strings.TrimSpace(item.FileID) != "" {
					res.FileID = strings.TrimSpace(item.FileID)
					if cp := cleanCloudDisplayPath(item.Path); cp != "/" {
						res.AuthoritativePath = cp
					}
					if strings.TrimSpace(item.Name) != "" {
						res.Name = strings.TrimSpace(item.Name)
					}
					if strings.TrimSpace(item.ParentID) != "" {
						res.ParentID = strings.TrimSpace(item.ParentID)
					}
					res.ServerIsDir = item.IsDir
					res.ServerDirKnown = true
				}
			}
			if res.FileID == "" && s.deps.DB != nil {
				for _, cand := range []string{clientPath, clientPath + "/"} {
					if cached, err := s.deps.DB.GetCloudFileCacheByPath(ctx, "u139", cand); err == nil && cached != nil && cached.RemoteFileID != "" {
						res.FileID = strings.TrimSpace(cached.RemoteFileID)
						if cp := cleanCloudDisplayPath(cached.CloudPath); cp != "/" {
							res.AuthoritativePath = cp
						}
						res.ParentID = strings.TrimSpace(cached.ParentCID)
						res.ServerIsDir = cached.IsDir
						res.ServerDirKnown = true
						break
					}
				}
			}
		}
	}

	// 汇总有效路径：服务端权威路径优先，仅无权威路径时回退客户端声明路径
	if res.AuthoritativePath != "" {
		res.Path = res.AuthoritativePath
	} else {
		res.Path = clientPath
	}
	// 汇总类型：服务端权威类型优先；客户端声明仅用于非 enforceEmptyDir 的兼容回退
	if res.ServerDirKnown {
		res.IsDir = res.ServerIsDir
		res.DirKnown = true
	} else if clientDirKnown {
		res.IsDir = clientIsDir
		res.DirKnown = true
	}

	if res.Path != "" && res.Path != "/" {
		if res.Name == "" {
			res.Name = path.Base(res.Path)
		}
		res.ParentDir = cleanCloudDisplayPath(path.Dir(res.Path))
	}
	return res
}

// resolveCloudDirTarget 解析云盘目标目录（用于 move 目标目录或 rename 父目录）。
func (s *Server) resolveCloudDirTarget(ctx context.Context, storage, rawPath, rawFID string) (dirID, dirPath string, err error) {
	if hasCloudPathParentTraversal(rawPath) {
		return "", "", errors.New("云盘目录路径包含非法路径穿越片段（..）")
	}
	fid := strings.TrimSpace(rawFID)
	trimmedPath := strings.TrimSpace(rawPath)
	cleanPath := cleanCloudDisplayPath(trimmedPath)

	if storage == "u115" {
		if fid != "" {
			if _, perr := strconv.ParseInt(fid, 10, 64); perr != nil {
				return "", "", errors.New("115 目标目录 fileid 格式无效")
			}
		}
		if fid == "0" || (fid == "" && (trimmedPath == "" || trimmedPath == "/" || trimmedPath == "0")) {
			return "0", "/", nil
		}
		if fid == "" {
			if cached := s.lookupCloud115CachedNode(ctx, cleanPath); cached != nil && cached.RemoteFileID != "" {
				if !cached.IsDir {
					return "", "", fmt.Errorf("目标路径 %s 不是目录", cleanPath)
				}
				return strings.TrimSpace(cached.RemoteFileID), cleanCloudDisplayPath(cached.CloudPath), nil
			}
			if s.deps.Cloud115 != nil && (s.deps.Cloud115.HasOpenAPIChannel() || s.deps.Cloud115.HasCookieChannel()) {
				gCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				item, gerr := s.deps.Cloud115.GetItem(gCtx, cleanPath)
				cancel()
				if gerr != nil {
					return "", "", fmt.Errorf("读取 115 目标目录失败: %w", gerr)
				}
				if item == nil || strings.TrimSpace(item.FileID) == "" {
					return "", "", fmt.Errorf("目标目录不存在: %s", cleanPath)
				}
				if !item.IsDir {
					return "", "", fmt.Errorf("目标路径 %s 不是目录", cleanPath)
				}
				return strings.TrimSpace(item.FileID), cleanCloudDisplayPath(item.Path), nil
			}
			return "", "", fmt.Errorf("无法解析 115 目标目录: %s", cleanPath)
		}
		// 提供了非根 fid：尽量还原真实路径并校验其为目录
		if trimmedPath == "" || trimmedPath == "/" {
			meta := s.resolveCloudItemForOp(ctx, "u115", fid, "", "", "")
			if meta.DirKnown && !meta.IsDir {
				return "", "", errors.New("目标 fileid 不是目录")
			}
			if meta.Path != "" && meta.Path != "/" {
				cleanPath = meta.Path
			}
		} else {
			if s.deps.DB != nil {
				if cached, cerr := s.deps.DB.GetCloudFileCacheByID(ctx, "u115", fid); cerr == nil && cached != nil && !cached.IsDir {
					return "", "", fmt.Errorf("目标路径 %s 不是目录", cleanPath)
				}
			}
		}
		return fid, cleanPath, nil
	}

	if storage == "u139" {
		rootID := cloud139.RootIDPersonalNew
		if s.deps.Cloud139 != nil {
			if cred := s.deps.Cloud139.SnapshotCredential(); strings.TrimSpace(cred.RootID) != "" {
				rootID = strings.TrimSpace(cred.RootID)
			}
		}
		if (fid == "" || fid == "/" || fid == rootID) && (trimmedPath == "" || trimmedPath == "/") {
			return rootID, "/", nil
		}
		if fid == "" {
			if s.deps.Cloud139 != nil && s.deps.Cloud139.HasAuth() {
				gCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
				item, gerr := s.deps.Cloud139.GetItemStrict(gCtx, cleanPath)
				cancel()
				if gerr != nil {
					return "", "", fmt.Errorf("读取移动云盘目标目录失败: %w", gerr)
				}
				if item == nil || strings.TrimSpace(item.FileID) == "" {
					return "", "", fmt.Errorf("目标目录不存在: %s", cleanPath)
				}
				if !item.IsDir {
					return "", "", fmt.Errorf("目标路径 %s 不是目录", cleanPath)
				}
				return strings.TrimSpace(item.FileID), cleanCloudDisplayPath(item.Path), nil
			}
			if s.deps.DB != nil {
				for _, cand := range []string{cleanPath, cleanPath + "/"} {
					if cached, cerr := s.deps.DB.GetCloudFileCacheByPath(ctx, "u139", cand); cerr == nil && cached != nil && cached.RemoteFileID != "" {
						if !cached.IsDir {
							return "", "", fmt.Errorf("目标路径 %s 不是目录", cleanPath)
						}
						return strings.TrimSpace(cached.RemoteFileID), cleanCloudDisplayPath(cached.CloudPath), nil
					}
				}
			}
			return "", "", fmt.Errorf("无法解析移动云盘目标目录: %s", cleanPath)
		}
		if trimmedPath == "" || trimmedPath == "/" {
			meta := s.resolveCloudItemForOp(ctx, "u139", fid, "", "", "")
			if meta.DirKnown && !meta.IsDir {
				return "", "", errors.New("目标 fileid 不是目录")
			}
			if meta.Path != "" && meta.Path != "/" {
				cleanPath = meta.Path
			}
		}
		return fid, cleanPath, nil
	}

	return "", "", fmt.Errorf("不支持的云盘存储类型: %s", storage)
}

// listCloudDirEntriesRealtime 列出云盘目录现有直属子项（用于同名冲突预检）。
// 返回 map[name]fileID。
func (s *Server) listCloudDirEntriesRealtime(ctx context.Context, storage, dirID, dirPath string) (map[string]string, error) {
	out := make(map[string]string)
	if storage == "u115" {
		if s.deps.Cloud115 != nil && (s.deps.Cloud115.HasOpenAPIChannel() || s.deps.Cloud115.HasCookieChannel()) {
			lCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			items, err := s.deps.Cloud115.ListDir(lCtx, domain.QoSP0Realtime, dirID, dirPath)
			cancel()
			if err != nil {
				return nil, err
			}
			for _, it := range items {
				name := strings.TrimSpace(it.Name)
				if name == "" && it.Path != "" {
					name = path.Base(cleanCloudDisplayPath(it.Path))
				}
				if name != "" {
					out[name] = strings.TrimSpace(it.FileID)
				}
			}
			return out, nil
		}
		if s.deps.DB != nil && dirID != "" {
			if nodes, err := s.deps.DB.ListCloudFileCacheChildren(ctx, "u115", dirID); err == nil {
				for _, n := range nodes {
					name := path.Base(cleanCloudDisplayPath(n.CloudPath))
					if name != "" && name != "/" {
						out[name] = strings.TrimSpace(n.RemoteFileID)
					}
				}
				return out, nil
			}
		}
		return out, nil
	}
	if storage == "u139" {
		if s.deps.Cloud139 != nil && s.deps.Cloud139.HasAuth() {
			lCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			items, err := s.deps.Cloud139.ListDir(lCtx, dirID, dirPath)
			cancel()
			if err != nil {
				return nil, err
			}
			for _, it := range items {
				name := strings.TrimSpace(it.Name)
				if name == "" && it.Path != "" {
					name = path.Base(cleanCloudDisplayPath(it.Path))
				}
				if name != "" {
					out[name] = strings.TrimSpace(it.FileID)
				}
			}
			return out, nil
		}
		if s.deps.DB != nil && dirID != "" {
			if nodes, err := s.deps.DB.ListCloudFileCacheChildren(ctx, "u139", dirID); err == nil {
				for _, n := range nodes {
					name := path.Base(cleanCloudDisplayPath(n.CloudPath))
					if name != "" && name != "/" {
						out[name] = strings.TrimSpace(n.RemoteFileID)
					}
				}
				return out, nil
			}
		}
		return out, nil
	}
	return out, nil
}

// verifyCloudDirIsEmpty 实时校验云盘目录是否为空，非空或无法确认时返回明确错误。
func (s *Server) verifyCloudDirIsEmpty(ctx context.Context, storage, dirID, dirPath string) error {
	if storage == "u115" {
		if s.deps.Cloud115 == nil || (!s.deps.Cloud115.HasOpenAPIChannel() && !s.deps.Cloud115.HasCookieChannel()) {
			return errors.New("无法实时确认 115 目录是否为空，出于安全限制拒绝删除目录")
		}
		lCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		items, err := s.deps.Cloud115.ListDirLimited(lCtx, domain.QoSP0Realtime, dirID, dirPath, 1)
		cancel()
		if err != nil {
			return fmt.Errorf("实时检查 115 目录是否为空失败，拒绝删除: %v", err)
		}
		if len(items) > 0 {
			return errors.New("目标目录非空，当前安全策略仅允许删除文件或空目录")
		}
		return nil
	}
	if storage == "u139" {
		if s.deps.Cloud139 == nil || !s.deps.Cloud139.HasAuth() {
			return errors.New("无法实时确认移动云盘目录是否为空，出于安全限制拒绝删除目录")
		}
		lCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		items, err := s.deps.Cloud139.ListDir(lCtx, dirID, dirPath)
		cancel()
		if err != nil {
			return fmt.Errorf("实时检查移动云盘目录是否为空失败，拒绝删除: %v", err)
		}
		if len(items) > 0 {
			return errors.New("目标目录非空，当前安全策略仅允许删除文件或空目录")
		}
		return nil
	}
	return errors.New("不支持的存储类型")
}

// ==================== POST /api/v1/storage/move ====================

func (s *Server) handleStorageMove(w http.ResponseWriter, r *http.Request) {
	var req storageMoveRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeStorageOpError(w, http.StatusBadRequest, "移动参数无效")
		return
	}

	onConflict := strings.ToLower(strings.TrimSpace(req.OnConflict))
	if onConflict == "" {
		onConflict = "error"
	}
	if onConflict != "error" && onConflict != "skip" {
		writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("无效的同名冲突策略: %s（仅支持 error 或 skip）", req.OnConflict))
		return
	}

	rawItems := req.Items
	if len(rawItems) == 0 && req.Item != nil {
		rawItems = []storageOpItem{*req.Item}
	}
	if len(rawItems) == 0 && (strings.TrimSpace(req.Path) != "" || strings.TrimSpace(req.FileID) != "") {
		rawItems = []storageOpItem{{
			Storage: req.Storage,
			Path:    req.Path,
			FileID:  req.FileID,
			Type:    req.Type,
			Name:    req.Name,
		}}
	}
	if len(rawItems) == 0 {
		writeStorageOpError(w, http.StatusBadRequest, "缺少待移动的文件或目录")
		return
	}
	if len(rawItems) > storageBatchMaxItems {
		writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("单次最多移动 %d 项，当前请求 %d 项，请分批操作", storageBatchMaxItems, len(rawItems)))
		return
	}

	targetPath := strings.TrimSpace(req.TargetPath)
	targetFileID := strings.TrimSpace(req.TargetFileID)
	rawTargetStorage := strings.TrimSpace(req.TargetStorage)
	if req.Target != nil {
		if strings.TrimSpace(req.Target.Path) != "" {
			targetPath = strings.TrimSpace(req.Target.Path)
		}
		if strings.TrimSpace(req.Target.FileID) != "" {
			targetFileID = strings.TrimSpace(req.Target.FileID)
		}
		if strings.TrimSpace(req.Target.Storage) != "" {
			rawTargetStorage = strings.TrimSpace(req.Target.Storage)
		}
	}

	primaryRawStorage := strings.TrimSpace(req.Storage)
	if primaryRawStorage == "" {
		primaryRawStorage = rawTargetStorage
	}
	if primaryRawStorage == "" {
		primaryRawStorage = strings.TrimSpace(rawItems[0].Storage)
	}
	storage, okStorage := s.resolveAllowedStorageSlug(r.Context(), primaryRawStorage, false)
	if !okStorage {
		writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("不支持的存储类型: %s", primaryRawStorage))
		return
	}
	// 严禁跨存储移动
	if rawTargetStorage != "" {
		tStorage, okT := s.resolveAllowedStorageSlug(r.Context(), rawTargetStorage, false)
		if !okT || tStorage != storage {
			writeStorageOpError(w, http.StatusBadRequest, "禁止跨存储移动，源与目标必须属于同一存储")
			return
		}
	}
	for _, it := range rawItems {
		if strings.TrimSpace(it.Storage) != "" {
			itStorage, okIt := s.resolveAllowedStorageSlug(r.Context(), it.Storage, false)
			if !okIt || itStorage != storage {
				writeStorageOpError(w, http.StatusBadRequest, "禁止跨存储移动，所有源项与目标必须属于同一存储")
				return
			}
		}
	}

	_, _, _, isAPIToken := storageOpActorInfo(r)
	if isAPIToken && storage == "local" {
		s.logStorageOpAudit(r, storageOpAuditEntry{
			Action:     "move",
			Storage:    storage,
			Total:      len(rawItems),
			Failed:     len(rawItems),
			TargetPath: targetPath,
			Warn:       true,
			Reason:     "api_token_local_forbidden",
		})
		writeStorageOpError(w, http.StatusForbidden, "出于安全限制，API_TOKEN 仅允许操作云盘存储（u115/u139），禁止对本地存储执行移动操作")
		return
	}

	if targetPath == "" && targetFileID == "" {
		writeStorageOpError(w, http.StatusBadRequest, "缺少目标目录路径或 fileid")
		return
	}

	if storage == "local" {
		s.handleStorageMoveLocal(w, r, rawItems, targetPath, onConflict)
		return
	}
	s.handleStorageMoveCloud(w, r, storage, rawItems, targetPath, targetFileID, onConflict)
}

func (s *Server) handleStorageMoveLocal(w http.ResponseWriter, r *http.Request, rawItems []storageOpItem, targetPath, onConflict string) {
	ctx := r.Context()
	safeDestDir, status, msg := s.validateSafeLocalStoragePath(targetPath, false, true)
	if status != 0 {
		writeStorageOpError(w, status, msg)
		return
	}
	destInfo, err := os.Stat(safeDestDir)
	if err != nil || !destInfo.IsDir() {
		writeStorageOpError(w, http.StatusBadRequest, "目标路径不存在或不是目录")
		return
	}
	destEval, evalErr := domain.EvalNearestExistingSymlinks(safeDestDir)
	if evalErr != nil || destEval == "" {
		destEval = safeDestDir
	}

	protectedRoots := s.collectProtectedStorageRoots(ctx, "local")

	type localMovePlan struct {
		srcPath  string
		srcEval  string
		destPath string
		name     string
	}
	plans := make([]localMovePlan, 0, len(rawItems))
	seenSrc := make(map[string]struct{}, len(rawItems))

	for _, it := range rawItems {
		safeSrc, sStatus, sMsg := s.validateSafeLocalStoragePath(it.Path, false, true)
		if sStatus != 0 {
			writeStorageOpError(w, sStatus, sMsg)
			return
		}
		if s.isProtectedOrAncestorPath(safeSrc) {
			s.logStorageOpAudit(r, storageOpAuditEntry{
				Action:     "move",
				Storage:    "local",
				Total:      len(rawItems),
				Failed:     len(rawItems),
				TargetPath: safeDestDir,
				Warn:       true,
				Reason:     "protected_local_root",
			})
			writeStorageOpError(w, http.StatusForbidden, "禁止移动受保护的系统或配置目录及其上级目录")
			return
		}
		if blockedRoot, blocked := matchProtectedLocalConfiguredRoot(safeSrc, protectedRoots); blocked {
			s.logStorageOpAudit(r, storageOpAuditEntry{
				Action:     "move",
				Storage:    "local",
				Total:      len(rawItems),
				Failed:     len(rawItems),
				TargetPath: safeDestDir,
				Warn:       true,
				Reason:     "protected_configured_root",
			})
			writeStorageOpError(w, http.StatusForbidden, fmt.Sprintf("禁止移动受保护的下载/媒体库配置目录或其上级目录（命中：%s）", blockedRoot))
			return
		}
		srcEval, err := domain.EvalNearestExistingSymlinks(safeSrc)
		if err != nil || srcEval == "" {
			srcEval = safeSrc
		}
		if _, dup := seenSrc[srcEval]; dup {
			continue
		}
		seenSrc[srcEval] = struct{}{}

		// 禁止将目录移入自身或自身子目录
		srcSlash := filepath.ToSlash(srcEval)
		destSlash := filepath.ToSlash(destEval)
		if destSlash == srcSlash || strings.HasPrefix(destSlash+"/", srcSlash+"/") {
			writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("禁止将目录移动到自身或其子目录中: %s", filepath.Base(safeSrc)))
			return
		}
		// 源父目录与目标目录相同
		if filepath.Clean(filepath.Dir(srcEval)) == filepath.Clean(destEval) {
			writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("目标目录与源目录相同，无需移动: %s", filepath.Base(safeSrc)))
			return
		}

		baseName := filepath.Base(safeSrc)
		dstItem := filepath.Join(safeDestDir, baseName)
		if s.isBlockedSensitivePath(dstItem) {
			writeStorageOpError(w, http.StatusForbidden, fmt.Sprintf("禁止移动到敏感路径: %s", baseName))
			return
		}
		if blockedRoot, blocked := matchProtectedLocalConfiguredRoot(dstItem, protectedRoots); blocked {
			writeStorageOpError(w, http.StatusForbidden, fmt.Sprintf("目标路径命中受保护的媒体库/下载配置目录（%s），禁止覆盖", blockedRoot))
			return
		}

		plans = append(plans, localMovePlan{
			srcPath:  safeSrc,
			srcEval:  srcEval,
			destPath: dstItem,
			name:     baseName,
		})
	}

	// 同名冲突预检（目标目录已有同名项 + 批内同名项）
	results := make([]storageOpItemResult, len(plans))
	var conflicts []string
	var execIndices []int
	batchNames := make(map[string]struct{}, len(plans))

	for i, p := range plans {
		conflictReason := ""
		if _, dupName := batchNames[p.name]; dupName {
			conflictReason = fmt.Sprintf("批量移动包含多个同名项: %s", p.name)
		} else if _, lerr := os.Lstat(p.destPath); lerr == nil {
			conflictReason = fmt.Sprintf("目标目录已存在同名项: %s", p.name)
		} else if !os.IsNotExist(lerr) {
			conflictReason = fmt.Sprintf("校验目标路径失败: %v", lerr)
		}
		batchNames[p.name] = struct{}{}

		if conflictReason != "" {
			conflicts = append(conflicts, p.name)
			if onConflict == "skip" {
				results[i] = storageOpItemResult{
					Name:   p.name,
					Path:   p.srcPath,
					Status: "skipped",
					Reason: conflictReason + "（已跳过）",
				}
			} else {
				results[i] = storageOpItemResult{
					Name:   p.name,
					Path:   p.srcPath,
					Status: "conflict",
					Reason: conflictReason,
				}
			}
			continue
		}
		execIndices = append(execIndices, i)
	}

	if len(conflicts) > 0 && onConflict == "error" {
		msg := fmt.Sprintf("目标目录已存在 %d 个同名项（%s），已取消移动", len(conflicts), strings.Join(conflicts, "、"))
		s.logStorageOpAudit(r, storageOpAuditEntry{
			Action:     "move",
			Storage:    "local",
			Total:      len(plans),
			Failed:     len(conflicts),
			TargetPath: safeDestDir,
			Warn:       true,
			Reason:     "name_conflict",
		})
		writeJSON(w, http.StatusConflict, storageBatchResponse{
			Success:   false,
			Message:   msg,
			Detail:    msg,
			Storage:   "local",
			Target:    safeDestDir,
			Total:     len(plans),
			Succeeded: 0,
			Skipped:   0,
			Failed:    len(conflicts),
			Conflicts: conflicts,
			Results:   results,
		})
		return
	}

	succeeded := 0
	skipped := len(conflicts)
	failed := 0

	for _, idx := range execIndices {
		p := plans[idx]
		// 二次检查防并发 TOCTOU 静默覆盖
		if _, lerr := os.Lstat(p.destPath); lerr == nil {
			if onConflict == "skip" {
				skipped++
				results[idx] = storageOpItemResult{
					Name:   p.name,
					Path:   p.srcPath,
					Status: "skipped",
					Reason: fmt.Sprintf("目标目录已存在同名项: %s（已跳过）", p.name),
				}
			} else {
				failed++
				results[idx] = storageOpItemResult{
					Name:   p.name,
					Path:   p.srcPath,
					Status: "failed",
					Reason: fmt.Sprintf("目标目录已存在同名项，禁止覆盖: %s", p.name),
				}
			}
			continue
		}
		if err := os.Rename(p.srcPath, p.destPath); err != nil {
			failed++
			reason := err.Error()
			if errors.Is(err, syscall.EXDEV) {
				reason = "源路径与目标路径位于不同文件系统（跨卷），暂不支持直接移动，请使用手动整理功能"
			}
			results[idx] = storageOpItemResult{
				Name:   p.name,
				Path:   p.srcPath,
				Status: "failed",
				Reason: reason,
			}
			continue
		}
		succeeded++
		results[idx] = storageOpItemResult{
			Name:    p.name,
			Path:    p.srcPath,
			Status:  "moved",
			NewPath: p.destPath,
		}
	}

	respMsg := formatMoveBatchSummary(len(plans), succeeded, skipped, failed)
	s.logStorageOpAudit(r, storageOpAuditEntry{
		Action:     "move",
		Storage:    "local",
		Total:      len(plans),
		Succeeded:  succeeded,
		Skipped:    skipped,
		Failed:     failed,
		TargetPath: safeDestDir,
	})
	writeJSON(w, http.StatusOK, storageBatchResponse{
		Success:   failed == 0,
		Message:   respMsg,
		Storage:   "local",
		Target:    safeDestDir,
		Total:     len(plans),
		Succeeded: succeeded,
		Skipped:   skipped,
		Failed:    failed,
		Results:   results,
	})
}

func (s *Server) handleStorageMoveCloud(w http.ResponseWriter, r *http.Request, storage string, rawItems []storageOpItem, targetPath, targetFileID, onConflict string) {
	ctx := r.Context()
	if storage == "u115" && s.deps.Cloud115 == nil {
		writeStorageOpError(w, http.StatusServiceUnavailable, "115 云盘客户端未初始化")
		return
	}
	if storage == "u139" {
		if s.deps.Cloud139 == nil {
			writeStorageOpError(w, http.StatusServiceUnavailable, "移动云盘客户端未初始化")
			return
		}
		if s.deps.Cloud139.SnapshotCredential().Mode == cloud139.ModePersonalOld {
			writeStorageOpError(w, http.StatusBadRequest, cloud139.ErrUnsupportedMode.Error())
			return
		}
	}

	destID, destPath, derr := s.resolveCloudDirTarget(ctx, storage, targetPath, targetFileID)
	if derr != nil {
		writeStorageOpError(w, http.StatusBadRequest, derr.Error())
		return
	}
	protectedRoots := s.collectProtectedStorageRoots(ctx, storage)
	protectedIDs := s.collectProtectedCloudRootIDs(ctx, storage, protectedRoots)

	type cloudMovePlan struct {
		meta    resolvedCloudItem
		newPath string
	}
	plans := make([]cloudMovePlan, 0, len(rawItems))
	seenIDs := make(map[string]struct{}, len(rawItems))

	for _, it := range rawItems {
		if hasCloudPathParentTraversal(it.Path) {
			writeStorageOpError(w, http.StatusForbidden, "云盘路径包含非法路径穿越片段（..）")
			return
		}
		rawFID := strings.TrimSpace(it.FileID)
		rawPath := strings.TrimSpace(it.Path)
		if (rawFID != "" && s.isCloudRootID(storage, rawFID)) || (rawPath != "" && cleanCloudDisplayPath(rawPath) == "/") {
			s.logStorageOpAudit(r, storageOpAuditEntry{
				Action:     "move",
				Storage:    storage,
				Total:      len(rawItems),
				Failed:     len(rawItems),
				TargetPath: destPath,
				Warn:       true,
				Reason:     "protected_cloud_root",
			})
			writeStorageOpError(w, http.StatusForbidden, "禁止移动云盘根目录")
			return
		}

		meta := s.resolveCloudItemForOp(ctx, storage, rawFID, rawPath, it.Type, it.Name)
		if meta.FileID == "" {
			writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("缺少有效的云端文件 ID，请刷新目录后重试: %s", firstNonEmptyString(it.Name, it.Path)))
			return
		}
		if reason, auditReason, blocked := s.checkCloudProtectedTarget(storage, "移动", rawPath, rawFID, meta, protectedRoots, protectedIDs); blocked {
			s.logStorageOpAudit(r, storageOpAuditEntry{
				Action:     "move",
				Storage:    storage,
				Total:      len(rawItems),
				Failed:     len(rawItems),
				TargetPath: destPath,
				Warn:       true,
				Reason:     auditReason,
			})
			writeStorageOpError(w, http.StatusForbidden, reason)
			return
		}
		if _, dup := seenIDs[meta.FileID]; dup {
			continue
		}
		seenIDs[meta.FileID] = struct{}{}

		// 禁止将目录移入自身或自身任意子目录（fileid 与路径前缀双重检查）
		if meta.FileID == destID {
			writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("禁止将目录移动到自身: %s", firstNonEmptyString(meta.Name, meta.Path, meta.FileID)))
			return
		}
		if meta.Path != "" && meta.Path != "/" && destPath != "" && destPath != "/" {
			if destPath == meta.Path || strings.HasPrefix(destPath+"/", meta.Path+"/") {
				writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("禁止将目录移动到自身或其子目录中: %s", firstNonEmptyString(meta.Name, meta.Path)))
				return
			}
		}
		// 源父目录与目标目录相同时明确拒绝
		if (meta.ParentID != "" && meta.ParentID == destID) || (meta.ParentDir != "" && destPath != "" && meta.ParentDir == destPath) {
			writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("目标目录与源目录相同，无需移动: %s", firstNonEmptyString(meta.Name, meta.Path, meta.FileID)))
			return
		}

		itemName := strings.TrimSpace(meta.Name)
		if itemName == "" && meta.Path != "" && meta.Path != "/" {
			itemName = path.Base(meta.Path)
		}
		newPath := ""
		if itemName != "" {
			if destPath == "/" {
				newPath = "/" + itemName
			} else if destPath != "" {
				newPath = cleanCloudDisplayPath(destPath + "/" + itemName)
			}
		}
		if newPath != "" {
			if blockedRoot, blocked := matchProtectedCloudRoot(newPath, protectedRoots); blocked {
				writeStorageOpError(w, http.StatusForbidden, fmt.Sprintf("目标路径命中受保护的云盘配置目录（%s），禁止覆盖", blockedRoot))
				return
			}
		}
		meta.Name = itemName
		plans = append(plans, cloudMovePlan{meta: meta, newPath: newPath})
	}

	// 同名冲突预检：列出目标目录现有条目
	existingEntries, lerr := s.listCloudDirEntriesRealtime(ctx, storage, destID, destPath)
	if lerr != nil {
		writeStorageOpError(w, http.StatusBadGateway, fmt.Sprintf("读取目标目录现有文件列表失败，已取消移动以防静默覆盖: %v", lerr))
		return
	}

	results := make([]storageOpItemResult, len(plans))
	var conflicts []string
	var execIndices []int
	var moveIDs []string
	batchNames := make(map[string]struct{}, len(plans))

	for i, p := range plans {
		name := p.meta.Name
		conflictReason := ""
		if name != "" {
			if _, dupBatch := batchNames[name]; dupBatch {
				conflictReason = fmt.Sprintf("批量移动包含多个同名项: %s", name)
			} else if existID, exists := existingEntries[name]; exists && existID != p.meta.FileID {
				conflictReason = fmt.Sprintf("目标目录已存在同名项: %s", name)
			}
			batchNames[name] = struct{}{}
		}
		if conflictReason != "" {
			conflicts = append(conflicts, firstNonEmptyString(name, p.meta.FileID))
			if onConflict == "skip" {
				results[i] = storageOpItemResult{
					Name:   name,
					Path:   p.meta.Path,
					FileID: p.meta.FileID,
					Status: "skipped",
					Reason: conflictReason + "（已跳过）",
				}
			} else {
				results[i] = storageOpItemResult{
					Name:   name,
					Path:   p.meta.Path,
					FileID: p.meta.FileID,
					Status: "conflict",
					Reason: conflictReason,
				}
			}
			continue
		}
		execIndices = append(execIndices, i)
		moveIDs = append(moveIDs, p.meta.FileID)
	}

	if len(conflicts) > 0 && onConflict == "error" {
		msg := fmt.Sprintf("目标目录已存在 %d 个同名项（%s），已取消移动", len(conflicts), strings.Join(conflicts, "、"))
		s.logStorageOpAudit(r, storageOpAuditEntry{
			Action:     "move",
			Storage:    storage,
			Total:      len(plans),
			Failed:     len(conflicts),
			TargetPath: destPath,
			Warn:       true,
			Reason:     "name_conflict",
		})
		writeJSON(w, http.StatusConflict, storageBatchResponse{
			Success:   false,
			Message:   msg,
			Detail:    msg,
			Storage:   storage,
			Target:    destPath,
			Total:     len(plans),
			Succeeded: 0,
			Skipped:   0,
			Failed:    len(conflicts),
			Conflicts: conflicts,
			Results:   results,
		})
		return
	}

	succeeded := 0
	skipped := len(conflicts)
	failed := 0

	if len(moveIDs) > 0 {
		var moveErr error
		if storage == "u115" {
			moveErr = s.deps.Cloud115.Move(ctx, moveIDs, destID)
		} else {
			moveErr = s.deps.Cloud139.Move(ctx, moveIDs, destID)
		}
		if moveErr != nil {
			errMsg := moveErr.Error()
			if errors.Is(moveErr, cloud139.ErrUnsupportedMode) {
				errMsg = cloud139.ErrUnsupportedMode.Error()
			}
			for _, idx := range execIndices {
				p := plans[idx]
				failed++
				results[idx] = storageOpItemResult{
					Name:   p.meta.Name,
					Path:   p.meta.Path,
					FileID: p.meta.FileID,
					Status: "failed",
					Reason: errMsg,
				}
			}
			s.logStorageOpAudit(r, storageOpAuditEntry{
				Action:     "move",
				Storage:    storage,
				Total:      len(plans),
				Succeeded:  0,
				Skipped:    skipped,
				Failed:     failed,
				TargetPath: destPath,
				Warn:       true,
				Reason:     errMsg,
			})
			writeJSON(w, http.StatusOK, storageBatchResponse{
				Success:   false,
				Message:   fmt.Sprintf("移动失败: %s", errMsg),
				Storage:   storage,
				Target:    destPath,
				Total:     len(plans),
				Succeeded: 0,
				Skipped:   skipped,
				Failed:    failed,
				Results:   results,
			})
			return
		}
		for _, idx := range execIndices {
			p := plans[idx]
			oldCloudPath := s.resolveCloudPathForStrmSync(ctx, storage, p.meta.FileID, p.meta.AuthoritativePath, p.meta.Path)
			s.invalidateCloudCacheForNode(ctx, storage, p.meta.FileID, oldCloudPath, p.newPath)
			s.syncStrmOnCloudMoveOrRename(ctx, storage, p.meta.FileID, oldCloudPath, p.newPath, p.meta.IsDir)
			succeeded++
			results[idx] = storageOpItemResult{
				Name:    p.meta.Name,
				Path:    p.meta.Path,
				FileID:  p.meta.FileID,
				Status:  "moved",
				NewPath: p.newPath,
			}
		}
	}

	respMsg := formatMoveBatchSummary(len(plans), succeeded, skipped, failed)
	s.logStorageOpAudit(r, storageOpAuditEntry{
		Action:     "move",
		Storage:    storage,
		Total:      len(plans),
		Succeeded:  succeeded,
		Skipped:    skipped,
		Failed:     failed,
		TargetPath: destPath,
	})
	writeJSON(w, http.StatusOK, storageBatchResponse{
		Success:   failed == 0,
		Message:   respMsg,
		Storage:   storage,
		Target:    destPath,
		Total:     len(plans),
		Succeeded: succeeded,
		Skipped:   skipped,
		Failed:    failed,
		Results:   results,
	})
}

func formatMoveBatchSummary(total, succeeded, skipped, failed int) string {
	if total == 1 && succeeded == 1 && skipped == 0 && failed == 0 {
		return "移动成功"
	}
	if succeeded == 0 && skipped > 0 && failed == 0 {
		return fmt.Sprintf("全部 %d 项因目标同名已跳过", skipped)
	}
	parts := []string{fmt.Sprintf("已移动 %d 项", succeeded)}
	if skipped > 0 {
		parts = append(parts, fmt.Sprintf("跳过 %d 项", skipped))
	}
	if failed > 0 {
		parts = append(parts, fmt.Sprintf("失败 %d 项", failed))
	}
	return strings.Join(parts, "，")
}

// ==================== POST /api/v1/storage/delete（单条向后兼容 + 批量受控删除） ====================

func (s *Server) handleStorageDeleteOps(w http.ResponseWriter, r *http.Request) {
	var req storageDeleteRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeStorageOpError(w, http.StatusBadRequest, "参数无效")
		return
	}

	isBatch := len(req.Items) > 0
	rawItems := req.Items
	if !isBatch {
		if strings.TrimSpace(req.Path) == "" && strings.TrimSpace(req.FileID) == "" {
			// 兼容旧单条空 path 校验（先检查 storage 合法性以匹配 BUG-145）
			if _, okStorage := s.resolveAllowedStorageSlug(r.Context(), req.Storage, false); !okStorage {
				writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("不支持的存储类型: %s", strings.TrimSpace(req.Storage)))
				return
			}
			writeStorageOpError(w, http.StatusBadRequest, "缺少待删除的文件或目录")
			return
		}
		rawItems = []storageOpItem{{
			Storage: req.Storage,
			Path:    req.Path,
			FileID:  req.FileID,
			Type:    req.Type,
			Name:    req.Name,
		}}
	}
	if len(rawItems) > storageBatchMaxItems {
		writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("单次最多删除 %d 项，当前请求 %d 项，请分批操作", storageBatchMaxItems, len(rawItems)))
		return
	}

	primaryRawStorage := strings.TrimSpace(req.Storage)
	if primaryRawStorage == "" && len(rawItems) > 0 {
		primaryRawStorage = strings.TrimSpace(rawItems[0].Storage)
	}
	storage, okStorage := s.resolveAllowedStorageSlug(r.Context(), primaryRawStorage, false)
	if !okStorage {
		writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("不支持的存储类型: %s", primaryRawStorage))
		return
	}
	for _, it := range rawItems {
		if strings.TrimSpace(it.Storage) != "" {
			itStorage, okIt := s.resolveAllowedStorageSlug(r.Context(), it.Storage, false)
			if !okIt || itStorage != storage {
				writeStorageOpError(w, http.StatusBadRequest, "禁止跨存储批量删除，所有项目必须属于同一存储")
				return
			}
		}
	}

	_, _, _, isAPIToken := storageOpActorInfo(r)
	if isAPIToken && storage == "local" {
		s.logStorageOpAudit(r, storageOpAuditEntry{
			Action:  "delete",
			Storage: storage,
			Total:   len(rawItems),
			Failed:  len(rawItems),
			Warn:    true,
			Reason:  "api_token_local_forbidden",
		})
		writeStorageOpError(w, http.StatusForbidden, "出于安全限制，API_TOKEN 仅允许操作云盘存储（u115/u139），禁止对本地存储执行删除操作")
		return
	}

	enforceEmptyDir := isAPIToken || req.OnlyEmptyDir

	if storage == "local" {
		s.handleStorageDeleteLocal(w, r, rawItems, isBatch, enforceEmptyDir)
		return
	}
	s.handleStorageDeleteCloud(w, r, storage, rawItems, isBatch, enforceEmptyDir)
}

func (s *Server) handleStorageDeleteLocal(w http.ResponseWriter, r *http.Request, rawItems []storageOpItem, isBatch bool, enforceEmptyDir bool) {
	ctx := r.Context()
	protectedRoots := s.collectProtectedStorageRoots(ctx, "local")

	results := make([]storageOpItemResult, len(rawItems))
	succeeded := 0
	failed := 0
	guardBlocked := 0

	for i, it := range rawItems {
		safeTarget, status, msg := s.validateSafeLocalStoragePath(it.Path, false, false)
		if status != 0 {
			if !isBatch {
				s.logStorageOpAudit(r, storageOpAuditEntry{
					Action:     "delete",
					Storage:    "local",
					Total:      1,
					Failed:     1,
					TargetPath: it.Path,
					Warn:       true,
					Reason:     msg,
				})
				writeStorageOpError(w, status, msg)
				return
			}
			failed++
			if status == http.StatusForbidden {
				guardBlocked++
			}
			results[i] = storageOpItemResult{Name: firstNonEmptyString(it.Name, filepath.Base(it.Path)), Path: it.Path, Status: "failed", Reason: msg}
			continue
		}
		if s.isProtectedOrAncestorPath(safeTarget) {
			reason := "禁止删除受保护的系统或配置目录及其上级目录"
			if !isBatch {
				s.logStorageOpAudit(r, storageOpAuditEntry{
					Action:     "delete",
					Storage:    "local",
					Total:      1,
					Failed:     1,
					TargetPath: safeTarget,
					Warn:       true,
					Reason:     "protected_local_root",
				})
				writeStorageOpError(w, http.StatusForbidden, reason)
				return
			}
			failed++
			guardBlocked++
			results[i] = storageOpItemResult{Name: filepath.Base(safeTarget), Path: safeTarget, Status: "failed", Reason: reason}
			continue
		}
		if blockedRoot, blocked := matchProtectedLocalConfiguredRoot(safeTarget, protectedRoots); blocked {
			reason := fmt.Sprintf("禁止删除受保护的下载/媒体库配置目录或其上级目录（命中：%s）", blockedRoot)
			if !isBatch {
				s.logStorageOpAudit(r, storageOpAuditEntry{
					Action:     "delete",
					Storage:    "local",
					Total:      1,
					Failed:     1,
					TargetPath: safeTarget,
					Warn:       true,
					Reason:     "protected_configured_root",
				})
				writeStorageOpError(w, http.StatusForbidden, reason)
				return
			}
			failed++
			guardBlocked++
			results[i] = storageOpItemResult{Name: filepath.Base(safeTarget), Path: safeTarget, Status: "failed", Reason: reason}
			continue
		}
		if enforceEmptyDir {
			if st, serr := os.Lstat(safeTarget); serr == nil && st.IsDir() && st.Mode()&os.ModeSymlink == 0 {
				entries, rerr := os.ReadDir(safeTarget)
				if rerr != nil || len(entries) > 0 {
					reason := "目标目录非空，当前安全策略仅允许删除文件或空目录"
					if !isBatch {
						s.logStorageOpAudit(r, storageOpAuditEntry{
							Action:     "delete",
							Storage:    "local",
							Total:      1,
							Failed:     1,
							TargetPath: safeTarget,
							Warn:       true,
							Reason:     "non_empty_dir_blocked",
						})
						writeStorageOpError(w, http.StatusForbidden, reason)
						return
					}
					failed++
					guardBlocked++
					results[i] = storageOpItemResult{Name: filepath.Base(safeTarget), Path: safeTarget, Status: "failed", Reason: reason}
					continue
				}
			}
		}
		if err := os.RemoveAll(safeTarget); err != nil {
			if !isBatch {
				s.logStorageOpAudit(r, storageOpAuditEntry{
					Action:     "delete",
					Storage:    "local",
					Total:      1,
					Failed:     1,
					TargetPath: safeTarget,
					Warn:       true,
					Reason:     err.Error(),
				})
				writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
				return
			}
			failed++
			results[i] = storageOpItemResult{Name: filepath.Base(safeTarget), Path: safeTarget, Status: "failed", Reason: err.Error()}
			continue
		}
		succeeded++
		results[i] = storageOpItemResult{Name: filepath.Base(safeTarget), Path: safeTarget, Status: "deleted"}
	}

	targetSummary := ""
	if len(rawItems) == 1 {
		targetSummary = rawItems[0].Path
	}
	s.logStorageOpAudit(r, storageOpAuditEntry{
		Action:     "delete",
		Storage:    "local",
		Total:      len(rawItems),
		Succeeded:  succeeded,
		Failed:     failed,
		TargetPath: targetSummary,
	})
	if !isBatch {
		writeJSON(w, http.StatusOK, APIResponse{Success: true})
		return
	}
	statusCode := http.StatusOK
	if succeeded == 0 && guardBlocked == len(rawItems) && guardBlocked > 0 {
		statusCode = http.StatusForbidden
	}
	msg := fmt.Sprintf("已删除 %d 项", succeeded)
	if failed > 0 {
		msg = fmt.Sprintf("已删除 %d 项，失败 %d 项", succeeded, failed)
	}
	writeJSON(w, statusCode, storageBatchResponse{
		Success:   failed == 0,
		Message:   msg,
		Detail:    msg,
		Storage:   "local",
		Total:     len(rawItems),
		Succeeded: succeeded,
		Failed:    failed,
		Results:   results,
	})
}

func (s *Server) handleStorageDeleteCloud(w http.ResponseWriter, r *http.Request, storage string, rawItems []storageOpItem, isBatch bool, enforceEmptyDir bool) {
	ctx := r.Context()
	if storage == "u115" && s.deps.Cloud115 == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "115 客户端未初始化"})
		return
	}
	if storage == "u139" && s.deps.Cloud139 == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "移动云盘客户端未初始化"})
		return
	}

	protectedRoots := s.collectProtectedStorageRoots(ctx, storage)
	protectedIDs := s.collectProtectedCloudRootIDs(ctx, storage, protectedRoots)
	results := make([]storageOpItemResult, len(rawItems))

	type cloudDeleteEntry struct {
		idx  int
		meta resolvedCloudItem
	}
	var validEntries []cloudDeleteEntry
	failed := 0
	guardBlocked := 0

	for i, it := range rawItems {
		rawPath := strings.TrimSpace(it.Path)
		rawFID := strings.TrimSpace(it.FileID)
		failItem := func(httpStatus int, reason string, isGuard bool) bool {
			if !isBatch {
				s.logStorageOpAudit(r, storageOpAuditEntry{
					Action:     "delete",
					Storage:    storage,
					Total:      1,
					Failed:     1,
					TargetPath: firstNonEmptyString(rawPath, rawFID),
					Warn:       true,
					Reason:     reason,
				})
				if httpStatus == http.StatusOK {
					writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: reason})
				} else {
					writeStorageOpError(w, httpStatus, reason)
				}
				return true
			}
			failed++
			if isGuard {
				guardBlocked++
			}
			results[i] = storageOpItemResult{
				Name:   firstNonEmptyString(it.Name, path.Base(cleanCloudDisplayPath(rawPath))),
				Path:   rawPath,
				FileID: rawFID,
				Status: "failed",
				Reason: reason,
			}
			return false
		}

		if hasCloudPathParentTraversal(rawPath) {
			if failItem(http.StatusForbidden, "云盘路径包含非法路径穿越片段（..）", true) {
				return
			}
			continue
		}
		if (rawFID != "" && s.isCloudRootID(storage, rawFID)) || (rawPath != "" && cleanCloudDisplayPath(rawPath) == "/") {
			if failItem(http.StatusForbidden, "禁止删除云盘根目录", true) {
				return
			}
			continue
		}

		meta := s.resolveCloudItemForOp(ctx, storage, rawFID, rawPath, it.Type, it.Name)
		if meta.FileID == "" {
			if rawPath != "" {
				if blockedRoot, blocked := matchProtectedCloudRoot(cleanCloudDisplayPath(rawPath), protectedRoots); blocked {
					if failItem(http.StatusForbidden, fmt.Sprintf("禁止删除受保护的云盘媒体库/下载配置目录或其上级目录（命中：%s）", blockedRoot), true) {
						return
					}
					continue
				}
			}
			missingMsg := "缺少云端文件 ID，请刷新目录后重试"
			if storage == "u139" {
				missingMsg = "缺少移动云盘文件 ID，请刷新目录后重试"
			}
			if failItem(http.StatusOK, missingMsg, false) {
				return
			}
			continue
		}
		if reason, _, blocked := s.checkCloudProtectedTarget(storage, "删除", rawPath, rawFID, meta, protectedRoots, protectedIDs); blocked {
			if failItem(http.StatusForbidden, reason, true) {
				return
			}
			continue
		}

		// API_TOKEN 或显式 only_empty_dir=true 时，严格 Fail-Closed：绝不采信客户端传入的 type:"file"
		if enforceEmptyDir {
			if !meta.ServerDirKnown {
				if failItem(http.StatusForbidden, "无法从服务端确认目标是否为目录，当前安全策略仅允许删除文件或空目录", true) {
					return
				}
				continue
			}
			if meta.ServerIsDir {
				if verr := s.verifyCloudDirIsEmpty(ctx, storage, meta.FileID, firstNonEmptyString(meta.AuthoritativePath, meta.Path)); verr != nil {
					if failItem(http.StatusForbidden, verr.Error(), true) {
						return
					}
					continue
				}
			}
		}

		validEntries = append(validEntries, cloudDeleteEntry{idx: i, meta: meta})
	}

	succeeded := 0
	if len(validEntries) > 0 {
		var execErr error
		if storage == "u115" {
			ids := make([]string, 0, len(validEntries))
			for _, e := range validEntries {
				ids = append(ids, e.meta.FileID)
			}
			if len(ids) == 1 && !isBatch {
				e := validEntries[0]
				execErr = s.deps.Cloud115.Delete(ctx, cloud115.FileItem{
					FileID: e.meta.FileID,
					Path:   e.meta.Path,
					IsDir:  e.meta.IsDir,
				})
			} else {
				execErr = s.deps.Cloud115.DeleteIDs(ctx, ids)
			}
		} else {
			// u139：按 isDir 分组以同时兼容 personal_new 与 personal_old
			var fileIDs, dirIDs []string
			for _, e := range validEntries {
				if e.meta.IsDir {
					dirIDs = append(dirIDs, e.meta.FileID)
				} else {
					fileIDs = append(fileIDs, e.meta.FileID)
				}
			}
			if len(fileIDs) > 0 {
				execErr = s.deps.Cloud139.Trash(ctx, fileIDs, false)
			}
			if execErr == nil && len(dirIDs) > 0 {
				execErr = s.deps.Cloud139.Trash(ctx, dirIDs, true)
			}
		}

		if execErr != nil {
			if !isBatch {
				s.logStorageOpAudit(r, storageOpAuditEntry{
					Action:     "delete",
					Storage:    storage,
					Total:      1,
					Failed:     1,
					TargetPath: firstNonEmptyString(validEntries[0].meta.Path, validEntries[0].meta.FileID),
					Warn:       true,
					Reason:     execErr.Error(),
				})
				writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: execErr.Error()})
				return
			}
			for _, e := range validEntries {
				failed++
				results[e.idx] = storageOpItemResult{
					Name:   e.meta.Name,
					Path:   e.meta.Path,
					FileID: e.meta.FileID,
					Status: "failed",
					Reason: execErr.Error(),
				}
			}
		} else {
			for _, e := range validEntries {
				oldCloudPath := s.resolveCloudPathForStrmSync(ctx, storage, e.meta.FileID, e.meta.AuthoritativePath, e.meta.Path)
				s.invalidateCloudCacheForNode(ctx, storage, e.meta.FileID, oldCloudPath, "")
				s.syncStrmOnCloudDelete(ctx, storage, e.meta.FileID, oldCloudPath, e.meta.IsDir)
				succeeded++
				results[e.idx] = storageOpItemResult{
					Name:   e.meta.Name,
					Path:   e.meta.Path,
					FileID: e.meta.FileID,
					Status: "deleted",
				}
			}
		}
	}

	targetSummary := ""
	if len(rawItems) == 1 {
		targetSummary = firstNonEmptyString(rawItems[0].Path, rawItems[0].FileID)
	}
	s.logStorageOpAudit(r, storageOpAuditEntry{
		Action:     "delete",
		Storage:    storage,
		Total:      len(rawItems),
		Succeeded:  succeeded,
		Failed:     failed,
		TargetPath: targetSummary,
	})

	if !isBatch {
		msg := "已移入 115 网盘回收站"
		if storage == "u139" {
			msg = "已移入移动云盘回收站"
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: msg})
		return
	}

	statusCode := http.StatusOK
	if succeeded == 0 && guardBlocked == len(rawItems) && guardBlocked > 0 {
		statusCode = http.StatusForbidden
	}
	msg := fmt.Sprintf("已移入回收站 %d 项", succeeded)
	if failed > 0 {
		msg = fmt.Sprintf("已移入回收站 %d 项，失败 %d 项", succeeded, failed)
	}
	writeJSON(w, statusCode, storageBatchResponse{
		Success:   failed == 0,
		Message:   msg,
		Detail:    msg,
		Storage:   storage,
		Total:     len(rawItems),
		Succeeded: succeeded,
		Failed:    failed,
		Results:   results,
	})
}

// ==================== POST /api/v1/storage/rename（全存储护栏 + 云盘同名冲突 409 + 缓存清理 + 审计） ====================

func (s *Server) handleStorageRenameOps(w http.ResponseWriter, r *http.Request) {
	var req storageRenameRequest
	if err := decodeJSONBody(r, &req); err != nil || strings.TrimSpace(req.NewName) == "" || (strings.TrimSpace(req.Path) == "" && strings.TrimSpace(req.FileID) == "") {
		writeStorageOpError(w, http.StatusBadRequest, "重命名参数无效")
		return
	}
	newName := strings.TrimSpace(req.NewName)
	if !isSafeRenameEntryName(newName) {
		writeStorageOpError(w, http.StatusForbidden, "非法目标名称（不允许包含路径分隔符、.. 或空字符）")
		return
	}
	storage, okStorage := s.resolveAllowedStorageSlug(r.Context(), req.Storage, false)
	if !okStorage {
		writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("不支持的存储类型: %s", strings.TrimSpace(req.Storage)))
		return
	}

	_, _, _, isAPIToken := storageOpActorInfo(r)
	if isAPIToken && storage == "local" {
		s.logStorageOpAudit(r, storageOpAuditEntry{
			Action:     "rename",
			Storage:    storage,
			Total:      1,
			Failed:     1,
			TargetPath: req.Path,
			Warn:       true,
			Reason:     "api_token_local_forbidden",
		})
		writeStorageOpError(w, http.StatusForbidden, "出于安全限制，API_TOKEN 仅允许操作云盘存储（u115/u139），禁止对本地存储执行重命名操作")
		return
	}

	origBaseName := strings.TrimSpace(filepath.Base(strings.TrimRight(strings.ReplaceAll(req.Path, `\`, "/"), "/")))
	if origBaseName == "." || origBaseName == "/" {
		origBaseName = ""
	}

	if storage == "u139" || storage == "u115" {
		s.handleStorageRenameCloud(w, r, storage, req.Path, req.FileID, req.Type, origBaseName, newName, req.Recursive)
		return
	}

	s.handleStorageRenameLocal(w, r, req.Path, newName, req.Recursive)
}

func (s *Server) handleStorageRenameCloud(w http.ResponseWriter, r *http.Request, storage, rawPath, rawFID, rawType, origBaseName, newName string, recursive bool) {
	ctx := r.Context()
	if storage == "u115" && s.deps.Cloud115 == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "115 客户端未初始化"})
		return
	}
	if storage == "u139" && s.deps.Cloud139 == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "移动云盘客户端未初始化"})
		return
	}
	if hasCloudPathParentTraversal(rawPath) {
		writeStorageOpError(w, http.StatusForbidden, "云盘路径包含非法路径穿越片段（..）")
		return
	}
	trimmedFID := strings.TrimSpace(rawFID)
	trimmedPath := strings.TrimSpace(rawPath)
	if (trimmedFID != "" && s.isCloudRootID(storage, trimmedFID)) || (trimmedPath != "" && cleanCloudDisplayPath(trimmedPath) == "/") {
		s.logStorageOpAudit(r, storageOpAuditEntry{
			Action:     "rename",
			Storage:    storage,
			Total:      1,
			Failed:     1,
			TargetPath: firstNonEmptyString(trimmedPath, trimmedFID),
			Warn:       true,
			Reason:     "protected_cloud_root",
		})
		writeStorageOpError(w, http.StatusForbidden, "禁止重命名云盘根目录")
		return
	}

	protectedRoots := s.collectProtectedStorageRoots(ctx, storage)
	protectedIDs := s.collectProtectedCloudRootIDs(ctx, storage, protectedRoots)

	meta := s.resolveCloudItemForOp(ctx, storage, trimmedFID, trimmedPath, rawType, "")
	if meta.FileID == "" {
		if trimmedPath != "" {
			if blockedRoot, blocked := matchProtectedCloudRoot(cleanCloudDisplayPath(trimmedPath), protectedRoots); blocked {
				s.logStorageOpAudit(r, storageOpAuditEntry{
					Action:     "rename",
					Storage:    storage,
					Total:      1,
					Failed:     1,
					TargetPath: cleanCloudDisplayPath(trimmedPath),
					Warn:       true,
					Reason:     "protected_configured_root",
				})
				writeStorageOpError(w, http.StatusForbidden, fmt.Sprintf("禁止重命名受保护的云盘媒体库/下载配置目录或其上级目录（命中：%s）", blockedRoot))
				return
			}
		}
		msg := "缺少 115 云端文件 ID，请先刷新目录后重试"
		if storage == "u139" {
			msg = "缺少移动云盘文件 ID，请先刷新目录后重试"
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: msg})
		return
	}
	if reason, auditReason, blocked := s.checkCloudProtectedTarget(storage, "重命名", trimmedPath, trimmedFID, meta, protectedRoots, protectedIDs); blocked {
		s.logStorageOpAudit(r, storageOpAuditEntry{
			Action:     "rename",
			Storage:    storage,
			Total:      1,
			Failed:     1,
			TargetPath: firstNonEmptyString(meta.AuthoritativePath, meta.Path, meta.FileID),
			Warn:       true,
			Reason:     auditReason,
		})
		writeStorageOpError(w, http.StatusForbidden, reason)
		return
	}

	if meta.AuthoritativePath != "" && meta.Name != "" {
		origBaseName = meta.Name
	} else if origBaseName == "" && meta.Name != "" {
		origBaseName = meta.Name
	}

	parentDir := meta.ParentDir
	parentID := meta.ParentID
	if parentDir == "" && trimmedPath != "" {
		parentDir = cleanCloudDisplayPath(path.Dir(cleanCloudDisplayPath(trimmedPath)))
	}
	newPath := ""
	if parentDir != "" {
		if parentDir == "/" {
			newPath = "/" + newName
		} else {
			newPath = cleanCloudDisplayPath(parentDir + "/" + newName)
		}
		if blockedRoot, blocked := matchProtectedCloudRoot(newPath, protectedRoots); blocked {
			writeStorageOpError(w, http.StatusForbidden, fmt.Sprintf("目标名称命中受保护的云盘配置目录（%s），禁止重命名", blockedRoot))
			return
		}
	}

	// 同父目录同名冲突预检（Fail-Closed：读取父目录列表失败时取消重命名，不静默覆盖）
	willRename := origBaseName == "" || origBaseName != newName
	if willRename {
		if parentID == "" && parentDir != "" {
			if pid, _, perr := s.resolveCloudDirTarget(ctx, storage, parentDir, ""); perr == nil {
				parentID = pid
			}
		}
		if parentID != "" {
			siblings, lerr := s.listCloudDirEntriesRealtime(ctx, storage, parentID, parentDir)
			if lerr != nil {
				msg := fmt.Sprintf("读取父目录现有文件列表失败，已取消重命名以防静默覆盖: %v", lerr)
				s.logStorageOpAudit(r, storageOpAuditEntry{
					Action:     "rename",
					Storage:    storage,
					Total:      1,
					Failed:     1,
					TargetPath: firstNonEmptyString(newPath, meta.Path, meta.FileID),
					Warn:       true,
					Reason:     "list_parent_failed",
				})
				writeStorageOpError(w, http.StatusBadGateway, msg)
				return
			}
			if existID, exists := siblings[newName]; exists && existID != meta.FileID {
				msg := fmt.Sprintf("目标目录已存在同名项，禁止覆盖: %s", newName)
				s.logStorageOpAudit(r, storageOpAuditEntry{
					Action:     "rename",
					Storage:    storage,
					Total:      1,
					Failed:     1,
					TargetPath: firstNonEmptyString(newPath, meta.Path, meta.FileID),
					Warn:       true,
					Reason:     "name_conflict",
				})
				writeJSON(w, http.StatusConflict, map[string]any{
					"detail":    msg,
					"success":   false,
					"message":   msg,
					"conflicts": []string{newName},
				})
				return
			}
		}
	}

	dirRenamed := false
	if willRename {
		var rerr error
		if storage == "u115" {
			rerr = s.deps.Cloud115.Rename(ctx, meta.FileID, newName)
		} else {
			rerr = s.deps.Cloud139.Rename(ctx, meta.FileID, newName, meta.IsDir)
		}
		if rerr != nil {
			s.logStorageOpAudit(r, storageOpAuditEntry{
				Action:     "rename",
				Storage:    storage,
				Total:      1,
				Failed:     1,
				TargetPath: firstNonEmptyString(newPath, meta.Path, meta.FileID),
				Warn:       true,
				Reason:     rerr.Error(),
			})
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: rerr.Error()})
			return
		}
		dirRenamed = true
		oldCloudPath := s.resolveCloudPathForStrmSync(ctx, storage, meta.FileID, meta.AuthoritativePath, meta.Path)
		s.invalidateCloudCacheForNode(ctx, storage, meta.FileID, oldCloudPath, newPath)
		s.syncStrmOnCloudMoveOrRename(ctx, storage, meta.FileID, oldCloudPath, newPath, meta.IsDir)
	}

	s.logStorageOpAudit(r, storageOpAuditEntry{
		Action:     "rename",
		Storage:    storage,
		Total:      1,
		Succeeded:  1,
		TargetPath: firstNonEmptyString(newPath, meta.Path, meta.FileID),
	})

	if recursive && meta.IsDir {
		targetDisp := firstNonEmptyString(newPath, cleanCloudDisplayPath(path.Join(parentDir, newName)))
		if storage == "u139" {
			summary := s.autoRenameDirFilesCloud139(ctx, meta.FileID, targetDisp, origBaseName)
			summary.DirRenamed = dirRenamed
			writeJSON(w, http.StatusOK, APIResponse{
				Success: true,
				Message: summary.formatMessage("移动云盘目录重命名成功"),
				Data:    summary,
			})
			return
		}
		summary := s.autoRenameDirFilesCloud115(ctx, meta.FileID, targetDisp, origBaseName)
		summary.DirRenamed = dirRenamed
		writeJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Message: summary.formatMessage("115 云端目录重命名成功"),
			Data:    summary,
		})
		return
	}

	okMsg := "115 云端条目重命名成功"
	if storage == "u139" {
		okMsg = "移动云盘条目重命名成功"
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: okMsg})
}

func (s *Server) handleStorageRenameLocal(w http.ResponseWriter, r *http.Request, rawPath, newName string, recursive bool) {
	ctx := r.Context()
	safeSrc, status, msg := s.validateSafeLocalStoragePath(rawPath, false, true)
	if status != 0 {
		writeStorageOpError(w, status, msg)
		return
	}
	if s.isProtectedOrAncestorPath(safeSrc) {
		s.logStorageOpAudit(r, storageOpAuditEntry{
			Action:     "rename",
			Storage:    "local",
			Total:      1,
			Failed:     1,
			TargetPath: safeSrc,
			Warn:       true,
			Reason:     "protected_local_root",
		})
		writeStorageOpError(w, http.StatusForbidden, "禁止重命名受保护的系统或配置目录及其上级目录")
		return
	}
	protectedRoots := s.collectProtectedStorageRoots(ctx, "local")
	if blockedRoot, blocked := matchProtectedLocalConfiguredRoot(safeSrc, protectedRoots); blocked {
		s.logStorageOpAudit(r, storageOpAuditEntry{
			Action:     "rename",
			Storage:    "local",
			Total:      1,
			Failed:     1,
			TargetPath: safeSrc,
			Warn:       true,
			Reason:     "protected_configured_root",
		})
		writeStorageOpError(w, http.StatusForbidden, fmt.Sprintf("禁止重命名受保护的下载/媒体库配置目录或其上级目录（命中：%s）", blockedRoot))
		return
	}

	dst := filepath.Join(filepath.Dir(safeSrc), newName)
	if s.isBlockedSensitivePath(dst) {
		writeStorageOpError(w, http.StatusForbidden, "禁止重命名为敏感路径")
		return
	}
	if blockedRoot, blocked := matchProtectedLocalConfiguredRoot(dst, protectedRoots); blocked {
		writeStorageOpError(w, http.StatusForbidden, fmt.Sprintf("目标路径命中受保护的配置目录（%s），禁止覆盖", blockedRoot))
		return
	}

	srcStat, srcStatErr := os.Lstat(safeSrc)
	isLocalDir := srcStatErr == nil && srcStat.IsDir() && srcStat.Mode()&os.ModeSymlink == 0

	if filepath.Clean(safeSrc) == filepath.Clean(dst) {
		if recursive && isLocalDir {
			summary := s.autoRenameDirFilesLocal(ctx, safeSrc, filepath.Base(safeSrc))
			summary.DirRenamed = false
			s.logStorageOpAudit(r, storageOpAuditEntry{Action: "rename", Storage: "local", Total: 1, Succeeded: 1, TargetPath: dst})
			writeJSON(w, http.StatusOK, APIResponse{
				Success: true,
				Message: summary.formatMessage(""),
				Data:    summary,
			})
			return
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true})
		return
	}
	// BUG-071：目标已存在时返回 409 Conflict，禁止 os.Rename 静默覆盖已有文件或目录
	if _, lerr := os.Lstat(dst); lerr == nil {
		msg := fmt.Sprintf("目标已存在，禁止覆盖: %s", newName)
		s.logStorageOpAudit(r, storageOpAuditEntry{Action: "rename", Storage: "local", Total: 1, Failed: 1, TargetPath: dst, Warn: true, Reason: "name_conflict"})
		writeJSON(w, http.StatusConflict, map[string]any{
			"detail":    msg,
			"success":   false,
			"message":   msg,
			"conflicts": []string{newName},
		})
		return
	} else if !os.IsNotExist(lerr) {
		writeStorageOpError(w, http.StatusInternalServerError, fmt.Sprintf("校验目标路径失败: %v", lerr))
		return
	}
	// 常规文件优先采用 link+remove 无覆盖原子重命名语义，避免并发 TOCTOU 覆盖；目录或不支持硬链的文件系统回退受控 rename
	if srcStatErr == nil && srcStat.Mode().IsRegular() {
		if lErr := os.Link(safeSrc, dst); lErr == nil {
			if rErr := os.Remove(safeSrc); rErr != nil {
				_ = os.Remove(dst)
				writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: rErr.Error()})
				return
			}
			s.logStorageOpAudit(r, storageOpAuditEntry{Action: "rename", Storage: "local", Total: 1, Succeeded: 1, TargetPath: dst})
			writeJSON(w, http.StatusOK, APIResponse{Success: true})
			return
		} else if os.IsExist(lErr) {
			msg := fmt.Sprintf("目标已存在，禁止覆盖: %s", newName)
			writeJSON(w, http.StatusConflict, map[string]any{
				"detail":    msg,
				"success":   false,
				"message":   msg,
				"conflicts": []string{newName},
			})
			return
		}
	}
	if _, lerr := os.Lstat(dst); lerr == nil {
		msg := fmt.Sprintf("目标已存在，禁止覆盖: %s", newName)
		writeJSON(w, http.StatusConflict, map[string]any{
			"detail":    msg,
			"success":   false,
			"message":   msg,
			"conflicts": []string{newName},
		})
		return
	}
	if err := os.Rename(safeSrc, dst); err != nil {
		s.logStorageOpAudit(r, storageOpAuditEntry{Action: "rename", Storage: "local", Total: 1, Failed: 1, TargetPath: dst, Warn: true, Reason: err.Error()})
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	s.logStorageOpAudit(r, storageOpAuditEntry{Action: "rename", Storage: "local", Total: 1, Succeeded: 1, TargetPath: dst})
	if recursive && isLocalDir {
		summary := s.autoRenameDirFilesLocal(ctx, dst, filepath.Base(safeSrc))
		summary.DirRenamed = true
		writeJSON(w, http.StatusOK, APIResponse{
			Success: true,
			Message: summary.formatMessage("目录重命名成功"),
			Data:    summary,
		})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
