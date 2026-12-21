package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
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
		logger = s.deps.Logs.Logger(domain.ScopeTransfer)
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

// collectProtectedStorageRoots 从系统配置 Directories 收集本地下载根/媒体库根路径清单。
func (s *Server) collectProtectedStorageRoots(ctx context.Context, _ string) []string {
	seen := make(map[string]struct{})
	var roots []string
	addRoot := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		if idx := strings.Index(trimmed, ":"); idx > 0 {
			prefix := normalizeManualStorageSlug(trimmed[:idx])
			if prefix == "local" {
				trimmed = trimmed[idx+1:]
			} else {
				return
			}
		}
		clean := filepath.Clean(trimmed)
		if clean == "" || clean == "." || clean == string(filepath.Separator) {
			return
		}
		if eval, err := domain.EvalNearestExistingSymlinks(clean); err == nil && eval != "" && eval != string(filepath.Separator) {
			if _, ok := seen[eval]; !ok {
				seen[eval] = struct{}{}
				roots = append(roots, eval)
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
		if srcStorage == "" || srcStorage == "local" {
			addRoot(strVal("download_path"))
			addRoot(strVal("dir_src_path"))
		}
		dstStorage := normalizeManualStorageSlug(strVal("library_storage"))
		if dstStorage == "" {
			dstStorage = normalizeManualStorageSlug(strVal("target_storage"))
		}
		if dstStorage == "" || dstStorage == "local" {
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
	if len(rawItems) == 0 && strings.TrimSpace(req.Path) != "" {
		rawItems = []storageOpItem{{
			Storage: req.Storage,
			Path:    req.Path,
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
	rawTargetStorage := strings.TrimSpace(req.TargetStorage)
	if req.Target != nil {
		if strings.TrimSpace(req.Target.Path) != "" {
			targetPath = strings.TrimSpace(req.Target.Path)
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
	if !isLocalStorageLabel(primaryRawStorage) {
		writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("不支持的存储类型: %s", primaryRawStorage))
		return
	}
	if rawTargetStorage != "" && !isLocalStorageLabel(rawTargetStorage) {
		writeStorageOpError(w, http.StatusBadRequest, "仅支持本地存储移动")
		return
	}
	for _, it := range rawItems {
		if strings.TrimSpace(it.Storage) != "" && !isLocalStorageLabel(it.Storage) {
			writeStorageOpError(w, http.StatusBadRequest, "仅支持本地存储移动")
			return
		}
	}

	_, _, _, isAPIToken := storageOpActorInfo(r)
	if isAPIToken {
		s.logStorageOpAudit(r, storageOpAuditEntry{
			Action:     "move",
			Storage:    "local",
			Total:      len(rawItems),
			Failed:     len(rawItems),
			TargetPath: targetPath,
			Warn:       true,
			Reason:     "api_token_local_forbidden",
		})
		writeStorageOpError(w, http.StatusForbidden, "出于安全限制，API_TOKEN 禁止操作本地存储")
		return
	}

	if targetPath == "" {
		writeStorageOpError(w, http.StatusBadRequest, "缺少目标目录路径")
		return
	}
	s.handleStorageMoveLocal(w, r, rawItems, targetPath, onConflict)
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
		if !isLocalStorageLabel(req.Storage) {
			writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("不支持的存储类型: %s", strings.TrimSpace(req.Storage)))
			return
		}
		if strings.TrimSpace(req.Path) == "" {
			writeStorageOpError(w, http.StatusBadRequest, "缺少待删除的文件或目录")
			return
		}
		rawItems = []storageOpItem{{
			Storage: req.Storage,
			Path:    req.Path,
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
	if !isLocalStorageLabel(primaryRawStorage) {
		writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("不支持的存储类型: %s", primaryRawStorage))
		return
	}
	for _, it := range rawItems {
		if strings.TrimSpace(it.Storage) != "" && !isLocalStorageLabel(it.Storage) {
			writeStorageOpError(w, http.StatusBadRequest, "仅支持本地存储删除")
			return
		}
	}

	_, _, _, isAPIToken := storageOpActorInfo(r)
	if isAPIToken {
		s.logStorageOpAudit(r, storageOpAuditEntry{
			Action:  "delete",
			Storage: "local",
			Total:   len(rawItems),
			Failed:  len(rawItems),
			Warn:    true,
			Reason:  "api_token_local_forbidden",
		})
		writeStorageOpError(w, http.StatusForbidden, "出于安全限制，API_TOKEN 禁止操作本地存储")
		return
	}

	s.handleStorageDeleteLocal(w, r, rawItems, isBatch, req.OnlyEmptyDir)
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

// ==================== POST /api/v1/storage/rename ====================

func (s *Server) handleStorageRenameOps(w http.ResponseWriter, r *http.Request) {
	var req storageRenameRequest
	if err := decodeJSONBody(r, &req); err != nil || strings.TrimSpace(req.NewName) == "" || strings.TrimSpace(req.Path) == "" {
		writeStorageOpError(w, http.StatusBadRequest, "重命名参数无效")
		return
	}
	newName := strings.TrimSpace(req.NewName)
	if !isSafeRenameEntryName(newName) {
		writeStorageOpError(w, http.StatusForbidden, "非法目标名称（不允许包含路径分隔符、.. 或空字符）")
		return
	}
	if !isLocalStorageLabel(req.Storage) {
		writeStorageOpError(w, http.StatusBadRequest, fmt.Sprintf("不支持的存储类型: %s", strings.TrimSpace(req.Storage)))
		return
	}

	_, _, _, isAPIToken := storageOpActorInfo(r)
	if isAPIToken {
		s.logStorageOpAudit(r, storageOpAuditEntry{
			Action:     "rename",
			Storage:    "local",
			Total:      1,
			Failed:     1,
			TargetPath: req.Path,
			Warn:       true,
			Reason:     "api_token_local_forbidden",
		})
		writeStorageOpError(w, http.StatusForbidden, "出于安全限制，API_TOKEN 禁止操作本地存储")
		return
	}

	s.handleStorageRenameLocal(w, r, req.Path, newName, req.Recursive)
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
