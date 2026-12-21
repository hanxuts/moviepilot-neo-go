package api

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
)

const defaultMCPOfflinePollInterval = 30 * time.Second

type mcpCloudAdapter struct {
	deps Dependencies

	pollMu       sync.Mutex
	lastPollAt   time.Time
	pollInterval time.Duration
	nowFn        func() time.Time
}

func newMCPCloudAdapter(deps Dependencies) *mcpCloudAdapter {
	return &mcpCloudAdapter{
		deps:         deps,
		pollInterval: defaultMCPOfflinePollInterval,
		nowFn:        time.Now,
	}
}

func (a *mcpCloudAdapter) now() time.Time {
	if a != nil && a.nowFn != nil {
		return a.nowFn()
	}
	return time.Now()
}

func (a *mcpCloudAdapter) SubmitOffline(ctx context.Context, links []string, wpPathID, savePath, targetCID string) (*mcp.CloudOfflineSubmitResult, error) {
	if a.deps.Cloud115 == nil {
		return nil, errors.New("115 云盘客户端未初始化")
	}
	wpPathID = strings.TrimSpace(wpPathID)
	savePath = strings.TrimSpace(savePath)
	targetCID = strings.TrimSpace(targetCID)

	if wpPathID == "" && savePath != "" {
		resolvedCID, err := a.resolveCloud115FolderCID(ctx, savePath)
		if err != nil {
			return nil, fmt.Errorf("解析离线保存目录 %q 失败: %w", savePath, err)
		}
		wpPathID = resolvedCID
	}

	res := &mcp.CloudOfflineSubmitResult{
		Submitted:  make([]mcp.CloudOfflineSubmitItem, 0, len(links)),
		Duplicated: make([]mcp.CloudOfflineSubmitItem, 0),
		Failed:     make([]mcp.CloudOfflineSubmitItem, 0),
		WPPathID:   wpPathID,
		TargetCID:  targetCID,
	}
	for _, link := range links {
		rec, err := a.deps.Cloud115.AddOfflineTask(ctx, link, wpPathID, targetCID)
		if err != nil {
			if errors.Is(err, cloud115.ErrOfflineDuplicated) {
				item := mcp.CloudOfflineSubmitItem{
					URL:    link,
					Reason: "离线任务已存在，已自动去重跳过",
				}
				if rec != nil {
					item.InfoHash = rec.InfoHash
					item.Name = rec.Name
					item.WPPathID = rec.WPPathID
					item.TargetCID = rec.TargetCID
					item.TransferState = rec.TransferState
				}
				res.Duplicated = append(res.Duplicated, item)
				continue
			}
			failedItem := mcp.CloudOfflineSubmitItem{
				URL:    link,
				Reason: sanitizeOfflineFailureReason(err),
			}
			if parsed, perr := cloud115.ParseOfflineURL(link); perr == nil && parsed != nil {
				failedItem.InfoHash = parsed.InfoHash
			}
			res.Failed = append(res.Failed, failedItem)
			continue
		}
		item := mcp.CloudOfflineSubmitItem{
			URL:       link,
			WPPathID:  wpPathID,
			TargetCID: targetCID,
		}
		if rec != nil {
			item.InfoHash = rec.InfoHash
			item.Name = rec.Name
			if rec.WPPathID != "" {
				item.WPPathID = rec.WPPathID
			}
			if rec.TargetCID != "" {
				item.TargetCID = rec.TargetCID
			}
			item.TransferState = rec.TransferState
		}
		res.Submitted = append(res.Submitted, item)
	}

	// 可选附带离线配额摘要（查询失败不阻断提交结果）
	qCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	if q, qerr := a.deps.Cloud115.GetOfflineQuota(qCtx); qerr == nil && q != nil {
		res.Quota = map[string]any{
			"total":   q.Total,
			"used":    q.Used,
			"surplus": q.Surplus,
		}
	}
	cancel()
	return res, nil
}

func (a *mcpCloudAdapter) ListOfflineTasks(ctx context.Context, status string, refresh bool, limit int) ([]mcp.CloudOfflineTask, bool, map[string]any, error) {
	if a.deps.DB == nil {
		return nil, false, nil, errors.New("数据库未初始化")
	}
	refreshed := false
	var quota map[string]any

	if refresh && a.deps.Cloud115 != nil {
		interval := a.pollInterval
		if interval <= 0 {
			interval = defaultMCPOfflinePollInterval
		}
		shouldPoll := false
		now := a.now()
		a.pollMu.Lock()
		if a.lastPollAt.IsZero() || now.Sub(a.lastPollAt) >= interval {
			shouldPoll = true
			a.lastPollAt = now
		}
		a.pollMu.Unlock()

		if shouldPoll {
			pCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			_, perr := a.deps.Cloud115.PollOfflineTasks(pCtx)
			cancel()
			if perr == nil {
				refreshed = true
			} else {
				// 轮询失败时释放节流槽位，便于排障重试，但不覆盖本地数据库查询
				a.pollMu.Lock()
				if a.lastPollAt.Equal(now) {
					a.lastPollAt = time.Time{}
				}
				a.pollMu.Unlock()
			}
			qCtx, qCancel := context.WithTimeout(ctx, 5*time.Second)
			if q, qerr := a.deps.Cloud115.GetOfflineQuota(qCtx); qerr == nil && q != nil {
				quota = map[string]any{
					"total":   q.Total,
					"used":    q.Used,
					"surplus": q.Surplus,
				}
			}
			qCancel()
		}
	}

	rows, err := a.deps.DB.ListOfflineTaskTracks(ctx, "")
	if err != nil {
		return nil, refreshed, quota, err
	}
	wantStatus := strings.ToLower(strings.TrimSpace(status))
	out := make([]mcp.CloudOfflineTask, 0, min(len(rows), limit))
	for _, r := range rows {
		stCode, _ := strconv.Atoi(strings.TrimSpace(r.Status))
		if wantStatus != "" && !matchOfflineTaskStatus(r, stCode, wantStatus) {
			continue
		}
		updatedAt := ""
		if !r.UpdatedAt.IsZero() {
			updatedAt = r.UpdatedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, mcp.CloudOfflineTask{
			StorageSlug:   r.StorageSlug,
			InfoHash:      r.InfoHash,
			Name:          r.Name,
			WPPathID:      r.WPPathID,
			TargetCID:     r.TargetCID,
			Status:        stCode,
			Percent:       r.Percent,
			TransferState: r.TransferState,
			Retries:       r.Retries,
			LastError:     r.LastError,
			UpdatedAt:     updatedAt,
		})
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out, refreshed, quota, nil
}

func matchOfflineTaskStatus(r db.OfflineTaskTrackRecord, statusCode int, want string) bool {
	ts := strings.ToLower(strings.TrimSpace(r.TransferState))
	switch want {
	case "transferred":
		return ts == "transferred"
	case "failed":
		return ts == "failed" || statusCode == -1 || statusCode == 1
	case "completed":
		return statusCode == 2 && ts != "failed"
	case "pending":
		return ts == "pending" && statusCode != 2 && statusCode != -1 && statusCode != 1
	default:
		return true
	}
}

func (a *mcpCloudAdapter) ListCloudFiles(ctx context.Context, storage, rawPath, rawFileID string, limit int) ([]mcp.CloudFileItem, error) {
	storage = strings.ToLower(strings.TrimSpace(storage))
	if storage != "u115" && storage != "u139" {
		return nil, fmt.Errorf("不支持的云盘存储类型：%s（仅允许 u115 或 u139）", storage)
	}
	if hasCloudPathParentTraversal(rawPath) {
		return nil, errors.New("云盘路径包含非法路径穿越片段（..）")
	}
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	if storage == "u139" {
		return a.listCloud139Files(ctx, rawPath, rawFileID, limit)
	}
	return a.listCloud115Files(ctx, rawPath, rawFileID, limit)
}

func (a *mcpCloudAdapter) listCloud139Files(ctx context.Context, rawPath, rawFileID string, limit int) ([]mcp.CloudFileItem, error) {
	displayPath := cleanCloudDisplayPath(rawPath)
	fid := strings.TrimSpace(rawFileID)

	if a.deps.Cloud139 != nil && a.deps.Cloud139.HasAuth() {
		listCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		remoteItems, err := a.deps.Cloud139.ListDir(listCtx, fid, displayPath)
		cancel()
		if err == nil {
			now := time.Now()
			out := make([]mcp.CloudFileItem, 0, min(len(remoteItems), limit))
			for _, it := range remoteItems {
				kind := "file"
				if it.IsDir {
					kind = "dir"
				}
				itemPath := cleanCloudDisplayPath(it.Path)
				name := strings.TrimSpace(it.Name)
				if name == "" {
					name = filepath.Base(itemPath)
				}
				ext := strings.TrimPrefix(strings.TrimSpace(it.Extension), ".")
				if !it.IsDir && ext == "" {
					ext = strings.TrimPrefix(filepath.Ext(name), ".")
				}
				if a.deps.DB != nil && strings.TrimSpace(it.FileID) != "" {
					_ = a.deps.DB.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
						StorageSlug:  "u139",
						RemoteFileID: strings.TrimSpace(it.FileID),
						ParentCID:    it.ParentID,
						CloudPath:    itemPath,
						SHA1:         strings.TrimSpace(it.SHA256),
						FileSize:     it.Size,
						IsDir:        it.IsDir,
						UpdatedAt:    now,
					})
				}
				if len(out) < limit {
					out = append(out, mcp.CloudFileItem{
						Storage:    "u139",
						Type:       kind,
						FileID:     strings.TrimSpace(it.FileID),
						Name:       name,
						Path:       itemPath,
						Extension:  ext,
						Size:       it.Size,
						ModifyTime: it.ModifyTime,
					})
				}
			}
			return out, nil
		}
		if a.deps.DB != nil {
			parent := fid
			if parent == "" {
				parent = displayPath
			}
			if cached, cerr := a.deps.DB.ListCloudFileCacheChildren(ctx, "u139", parent); cerr == nil && len(cached) > 0 {
				return mapCachedCloudFiles("u139", cached, limit), nil
			}
		}
		return nil, fmt.Errorf("读取移动云盘目录失败: %w", err)
	}
	if a.deps.DB != nil {
		parent := fid
		if parent == "" {
			parent = displayPath
		}
		if cached, cerr := a.deps.DB.ListCloudFileCacheChildren(ctx, "u139", parent); cerr == nil {
			return mapCachedCloudFiles("u139", cached, limit), nil
		}
	}
	return []mcp.CloudFileItem{}, nil
}

func (a *mcpCloudAdapter) listCloud115Files(ctx context.Context, rawPath, rawFileID string, limit int) ([]mcp.CloudFileItem, error) {
	rawTrimPath := strings.TrimSpace(rawPath)
	displayPath := cleanCloudDisplayPath(rawPath)
	cid := strings.TrimSpace(rawFileID)
	if cid != "" {
		if _, err := strconv.ParseInt(cid, 10, 64); err != nil {
			cid = ""
		}
	}
	if cid == "" {
		if rawTrimPath == "" || rawTrimPath == "/" || rawTrimPath == "0" {
			cid = "0"
		} else if _, err := strconv.ParseInt(rawTrimPath, 10, 64); err == nil {
			cid = rawTrimPath
		} else if cached := a.lookupCloud115CachedNodeByPath(ctx, displayPath); cached != nil {
			cid = cached.RemoteFileID
		} else if a.deps.Cloud115 != nil && (a.deps.Cloud115.HasOpenAPIChannel() || a.deps.Cloud115.HasCookieChannel()) {
			pCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			item, gErr := a.deps.Cloud115.GetItem(pCtx, displayPath)
			cancel()
			if gErr == nil && item != nil && strings.TrimSpace(item.FileID) != "" {
				cid = strings.TrimSpace(item.FileID)
			}
		}
	}

	parentPathResolved := cid == "0" || (rawTrimPath != "" && rawTrimPath != "/" && rawTrimPath != cid)
	if !parentPathResolved && cid != "" && cid != "0" {
		if resolvedPath, ok := a.resolveCloud115PathByID(ctx, cid); ok {
			displayPath = resolvedPath
			parentPathResolved = true
		}
	}

	if a.deps.Cloud115 != nil && (a.deps.Cloud115.HasOpenAPIChannel() || a.deps.Cloud115.HasCookieChannel()) && cid != "" {
		listCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		remoteItems, err := a.deps.Cloud115.ListDirLimited(listCtx, domain.QoSP0Realtime, cid, displayPath, limit)
		cancel()
		if err == nil {
			now := time.Now()
			out := make([]mcp.CloudFileItem, 0, min(len(remoteItems), limit))
			for _, it := range remoteItems {
				kind := "file"
				if it.IsDir {
					kind = "dir"
				}
				name := strings.TrimSpace(it.Name)
				itemPath := ""
				if parentPathResolved {
					itemPath = cleanCloudDisplayPath(it.Path)
					if name == "" {
						name = filepath.Base(itemPath)
					}
				} else if name == "" {
					name = filepath.Base(cleanCloudDisplayPath(it.Path))
				}
				ext := strings.TrimPrefix(strings.TrimSpace(it.Extension), ".")
				if !it.IsDir && ext == "" {
					ext = strings.TrimPrefix(filepath.Ext(name), ".")
				}
				if parentPathResolved && a.deps.DB != nil && strings.TrimSpace(it.FileID) != "" {
					_ = a.deps.DB.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
						StorageSlug:  "u115",
						RemoteFileID: strings.TrimSpace(it.FileID),
						ParentCID:    cid,
						PickCode:     strings.TrimSpace(it.PickCode),
						CloudPath:    itemPath,
						SHA1:         strings.TrimSpace(it.SHA1),
						FileSize:     it.Size,
						IsDir:        it.IsDir,
						UpdatedAt:    now,
					})
				}
				if len(out) < limit {
					out = append(out, mcp.CloudFileItem{
						Storage:    "u115",
						Type:       kind,
						FileID:     strings.TrimSpace(it.FileID),
						Name:       name,
						Path:       itemPath,
						Extension:  ext,
						Size:       it.Size,
						ModifyTime: it.ModifyTime,
					})
				}
			}
			return out, nil
		}
		if a.deps.DB != nil {
			if nodes, cerr := a.deps.DB.ListCloudFileCacheChildren(ctx, "u115", cid); cerr == nil && len(nodes) > 0 {
				return mapCachedCloudFiles("u115", nodes, limit), nil
			}
		}
		return nil, fmt.Errorf("读取 115 网盘目录失败: %w", err)
	}

	if a.deps.DB == nil {
		return []mcp.CloudFileItem{}, nil
	}
	parent := cid
	if parent == "" {
		parent = displayPath
	}
	nodes, err := a.deps.DB.ListCloudFileCacheChildren(ctx, "u115", parent)
	if err != nil {
		return []mcp.CloudFileItem{}, nil
	}
	return mapCachedCloudFiles("u115", nodes, limit), nil
}

func mapCachedCloudFiles(storage string, nodes []db.CloudFileCacheRecord, limit int) []mcp.CloudFileItem {
	out := make([]mcp.CloudFileItem, 0, min(len(nodes), limit))
	for _, n := range nodes {
		kind := "file"
		if n.IsDir {
			kind = "dir"
		}
		itemPath := cleanCloudDisplayPath(n.CloudPath)
		name := filepath.Base(itemPath)
		ext := ""
		if !n.IsDir {
			ext = strings.TrimPrefix(filepath.Ext(name), ".")
		}
		out = append(out, mcp.CloudFileItem{
			Storage:    storage,
			Type:       kind,
			FileID:     strings.TrimSpace(n.RemoteFileID),
			Name:       name,
			Path:       itemPath,
			Extension:  ext,
			Size:       n.FileSize,
			ModifyTime: n.UpdatedAt.Unix(),
		})
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func (a *mcpCloudAdapter) PreviewDeleteCloudFile(ctx context.Context, storage, rawPath, rawFileID string, allowDir bool) (*mcp.CloudDeletePreview, error) {
	storage = strings.ToLower(strings.TrimSpace(storage))
	if storage != "u115" && storage != "u139" {
		return nil, fmt.Errorf("不支持的云盘存储类型：%s（仅允许 u115 或 u139）", storage)
	}
	if hasCloudPathParentTraversal(rawPath) {
		return nil, errors.New("云盘路径包含非法路径穿越片段（..）")
	}
	rawFID := strings.TrimSpace(rawFileID)
	rawTrimPath := strings.TrimSpace(rawPath)
	if rawFID == "0" || (rawTrimPath != "" && cleanCloudDisplayPath(rawTrimPath) == "/") {
		return nil, errors.New("禁止删除云盘根目录（/ 或 0）")
	}

	protectedRoots := a.collectProtectedCloudRoots(ctx, storage)
	if rawTrimPath != "" {
		cleanReqPath := cleanCloudDisplayPath(rawTrimPath)
		if blockedRoot, blocked := matchProtectedCloudRoot(cleanReqPath, protectedRoots); blocked {
			return nil, fmt.Errorf("禁止删除受保护的云盘根目录或媒体库/下载配置根（命中保护路径：%s）", blockedRoot)
		}
	}

	var (
		resolvedID   string
		resolvedPath string
		resolvedName string
		isDir        bool
		size         int64
		err          error
	)
	if storage == "u115" {
		resolvedID, resolvedPath, resolvedName, isDir, size, err = a.resolveCloud115DeleteTarget(ctx, rawFID, rawTrimPath)
	} else {
		resolvedID, resolvedPath, resolvedName, isDir, size, err = a.resolveCloud139DeleteTarget(ctx, rawFID, rawTrimPath)
	}
	if err != nil {
		return nil, err
	}
	resolvedID = strings.TrimSpace(resolvedID)
	if resolvedID == "" || resolvedID == "0" {
		return nil, errors.New("无法解析合法的非根云盘文件 fileid，拒绝删除")
	}
	cleanResolvedPath := cleanCloudDisplayPath(resolvedPath)
	if cleanResolvedPath == "/" {
		return nil, errors.New("禁止删除云盘根目录（/ 或 0）")
	}
	if blockedRoot, blocked := matchProtectedCloudRoot(cleanResolvedPath, protectedRoots); blocked {
		return nil, fmt.Errorf("禁止删除受保护的云盘根目录或媒体库/下载配置根（目标 %s 命中保护路径：%s）", cleanResolvedPath, blockedRoot)
	}
	if isDir && !allowDir {
		return nil, fmt.Errorf("目标 %q（fileid=%s）为目录，默认禁止删除目录；如需删除请显式传入 allow_dir=true 并核对子项数量", cleanResolvedPath, resolvedID)
	}
	if resolvedName == "" {
		resolvedName = filepath.Base(cleanResolvedPath)
	}

	childCount := 0
	childTruncated := false
	if isDir {
		childCount, childTruncated = a.countCloudDirChildren(ctx, storage, resolvedID, cleanResolvedPath)
	}
	return &mcp.CloudDeletePreview{
		Storage:            storage,
		FileID:             resolvedID,
		Name:               resolvedName,
		Path:               cleanResolvedPath,
		IsDir:              isDir,
		Size:               size,
		ChildCount:         childCount,
		ChildCountTruncate: childTruncated,
	}, nil
}

func (a *mcpCloudAdapter) DeleteCloudFile(ctx context.Context, actor, keyID, storage, fileID, cloudPath string, isDir bool) (*mcp.CloudDeleteResult, error) {
	storage = strings.ToLower(strings.TrimSpace(storage))
	if storage != "u115" && storage != "u139" {
		return nil, fmt.Errorf("不支持的云盘存储类型：%s（仅允许 u115 或 u139）", storage)
	}
	fileID = strings.TrimSpace(fileID)
	if fileID == "" || fileID == "0" {
		return nil, errors.New("禁止删除空或根 fileid（0）")
	}
	if hasCloudPathParentTraversal(cloudPath) {
		return nil, errors.New("云盘路径包含非法路径穿越片段（..）")
	}
	cleanPath := cleanCloudDisplayPath(cloudPath)
	if cleanPath == "/" {
		return nil, errors.New("禁止删除云盘根目录")
	}
	// 执行期二次纵深校验受保护配置根
	protectedRoots := a.collectProtectedCloudRoots(ctx, storage)
	if blockedRoot, blocked := matchProtectedCloudRoot(cleanPath, protectedRoots); blocked {
		return nil, fmt.Errorf("禁止删除受保护的云盘媒体库/下载配置根（命中保护路径：%s）", blockedRoot)
	}

	// Issue #182/#184 防线 1 (V-4)：当同时传入 fileID 与 cloudPath 时，强制执行云端权威归属交叉校验，
	// 防止传入过期/伪造 cloudPath 与其他有效 fileID 触发误删或绕过保护根校验。
	var msg string
	if storage == "u115" {
		if a.deps.Cloud115 == nil {
			return nil, errors.New("115 云盘客户端未初始化")
		}
		if a.deps.Cloud115.HasOpenAPIChannel() {
			infoCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			info, ierr := a.deps.Cloud115.GetInfoByID(infoCtx, domain.QoSP0Realtime, fileID)
			cancel()
			if ierr != nil {
				return nil, fmt.Errorf("核验 115 目标 fileid 权威归属失败（Fail-Closed 已拒绝删除）: %w", ierr)
			}
			if info == nil {
				return nil, fmt.Errorf("115 目标 fileid=%s 不存在，已中止删除", fileID)
			}
			if authPath := cleanCloudDisplayPath(info.FullCloudPath()); authPath != "" && authPath != "/" {
				if blockedRoot, blocked := matchProtectedCloudRoot(authPath, protectedRoots); blocked {
					return nil, fmt.Errorf("禁止删除受保护的云盘媒体库/下载配置根（目标真实路径 %s 命中保护路径：%s）", authPath, blockedRoot)
				}
				if strings.TrimSpace(cloudPath) != "" && authPath != cleanPath {
					return nil, fmt.Errorf("云盘路径与 fileid 不一致（期望 %s，实际归属 %s），已拒绝删除", cleanPath, authPath)
				}
				cleanPath = authPath
			}
		} else if strings.TrimSpace(cloudPath) != "" && a.deps.Cloud115.HasCookieChannel() {
			gCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			item, gerr := a.deps.Cloud115.GetItemStrict(gCtx, cleanPath)
			cancel()
			if gerr != nil {
				return nil, fmt.Errorf("核验 115 目标路径失败（Fail-Closed 已拒绝删除）: %w", gerr)
			}
			if item == nil {
				return nil, fmt.Errorf("115 路径 %q 不存在，已拒绝按 fileid=%s 删除", cleanPath, fileID)
			}
			if strings.TrimSpace(item.FileID) != "" && strings.TrimSpace(item.FileID) != fileID {
				return nil, fmt.Errorf("云盘路径与 fileid 不一致（路径 %s 对应 %s，传入 %s），已拒绝删除", cleanPath, item.FileID, fileID)
			}
		}
		if err := a.deps.Cloud115.Delete(ctx, cloud115.FileItem{
			FileID: fileID,
			Path:   cleanPath,
			IsDir:  isDir,
		}); err != nil {
			return nil, err
		}
		if a.deps.DB != nil {
			_ = a.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "u115", fileID, cleanPath)
		}
		msg = "已将 115 云端条目移入回收站并清理本地缓存"
	} else {
		if a.deps.Cloud139 == nil {
			return nil, errors.New("移动云盘客户端未初始化")
		}
		if strings.TrimSpace(cloudPath) != "" && a.deps.Cloud139.HasAuth() {
			gCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			item, gerr := a.deps.Cloud139.GetItemStrict(gCtx, cleanPath)
			cancel()
			if gerr != nil {
				if errors.Is(gerr, cloud139.ErrNotFound) {
					return nil, fmt.Errorf("移动云盘路径 %q 不存在，已拒绝按 fileid=%s 删除", cleanPath, fileID)
				}
				return nil, fmt.Errorf("核验移动云盘目标路径失败（Fail-Closed 已拒绝删除）: %w", gerr)
			}
			if item == nil {
				return nil, fmt.Errorf("移动云盘路径 %q 不存在，已拒绝按 fileid=%s 删除", cleanPath, fileID)
			}
			if strings.TrimSpace(item.FileID) != "" && strings.TrimSpace(item.FileID) != fileID {
				return nil, fmt.Errorf("移动云盘路径与 fileid 不一致（路径 %s 对应 %s，传入 %s），已拒绝删除", cleanPath, item.FileID, fileID)
			}
		}
		if err := a.deps.Cloud139.Trash(ctx, []string{fileID}, isDir); err != nil {
			return nil, err
		}
		if a.deps.DB != nil {
			_ = a.deps.DB.DeleteCloudFileCacheIfPathMatches(ctx, "u139", fileID, cleanPath)
		}
		msg = "已将移动云盘条目移入回收站并清理本地缓存"
	}

	// 第 5 层护栏：完整结构化审计日志
	if a.deps.Logs != nil {
		a.deps.Logs.Logger(domain.ScopeCloud115).InfoContext(ctx, "MCP 受控云盘删除已执行（移入回收站）",
			"action", "mcp_cloud_files_delete",
			"actor", strings.TrimSpace(actor),
			"key_id", strings.TrimSpace(keyID),
			"storage", storage,
			"fileid", fileID,
			"path", cleanPath,
			"is_dir", isDir,
			"recycle_bin", true,
		)
	}
	return &mcp.CloudDeleteResult{
		Success:    true,
		Storage:    storage,
		FileID:     fileID,
		Path:       cleanPath,
		IsDir:      isDir,
		RecycleBin: true,
		Message:    msg,
	}, nil
}

func (a *mcpCloudAdapter) resolveCloud115FolderCID(ctx context.Context, rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" || trimmed == "/" || trimmed == "0" {
		return "0", nil
	}
	if normCID, isRoot, valid := parseCloud115TargetCID(trimmed); valid && !isRoot {
		return normCID, nil
	}
	clean, ok := sanitizeCloudShareTargetPath(trimmed)
	if !ok || clean == "" || clean == "/" {
		return "", fmt.Errorf("云盘目录路径非法: %q", rawPath)
	}
	if cached := a.lookupCloud115CachedNodeByPath(ctx, clean); cached != nil && strings.TrimSpace(cached.RemoteFileID) != "" {
		return strings.TrimSpace(cached.RemoteFileID), nil
	}
	if a.deps.Cloud115 != nil && (a.deps.Cloud115.HasOpenAPIChannel() || a.deps.Cloud115.HasCookieChannel()) {
		pCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		item, err := a.deps.Cloud115.GetItem(pCtx, clean)
		cancel()
		if err != nil {
			return "", err
		}
		if item != nil && strings.TrimSpace(item.FileID) != "" {
			if !item.IsDir {
				return "", fmt.Errorf("路径 %q 不是目录", clean)
			}
			return strings.TrimSpace(item.FileID), nil
		}
	}
	return "", fmt.Errorf("未找到 115 目录 %q", clean)
}

func (a *mcpCloudAdapter) lookupCloud115CachedNodeByPath(ctx context.Context, rawPath string) *db.CloudFileCacheRecord {
	if a.deps.DB == nil {
		return nil
	}
	clean := cleanCloudDisplayPath(rawPath)
	for _, candidate := range []string{clean, clean + "/"} {
		if cached, err := a.deps.DB.GetCloudFileCacheByPath(ctx, "u115", candidate); err == nil && cached != nil && cached.RemoteFileID != "" {
			return cached
		}
	}
	return nil
}

func (a *mcpCloudAdapter) resolveCloud115PathByID(ctx context.Context, cid string) (string, bool) {
	if a.deps.DB != nil {
		if pNode, err := a.deps.DB.GetCloudFileCacheByID(ctx, "u115", cid); err == nil && pNode != nil {
			if cp := cleanCloudDisplayPath(pNode.CloudPath); cp != "" && cp != "/" {
				return cp, true
			}
		}
	}
	if a.deps.Cloud115 != nil && a.deps.Cloud115.TreeStore() != nil {
		if tNode, err := a.deps.Cloud115.TreeStore().GetByFileID(ctx, "u115", cid); err == nil && tNode != nil {
			if cp := cleanCloudDisplayPath(tNode.CloudPath); cp != "" && cp != "/" {
				return cp, true
			}
		}
	}
	if a.deps.Cloud115 != nil && a.deps.Cloud115.HasOpenAPIChannel() {
		infoCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		info, err := a.deps.Cloud115.GetInfoByID(infoCtx, domain.QoSP0Realtime, cid)
		cancel()
		if err == nil && info != nil {
			var segs []string
			for _, anc := range info.Paths {
				if anc.Name != "" && anc.FileID.String() != "0" {
					segs = append(segs, anc.Name)
				}
			}
			if strings.TrimSpace(info.FileName) != "" {
				segs = append(segs, strings.TrimSpace(info.FileName))
			}
			if len(segs) > 0 {
				cp := cleanCloudDisplayPath("/" + strings.Join(segs, "/"))
				if a.deps.DB != nil {
					_ = a.deps.DB.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
						StorageSlug:  "u115",
						RemoteFileID: cid,
						CloudPath:    cp,
						IsDir:        info.FileCategory.String() == "0",
						UpdatedAt:    time.Now(),
					})
				}
				return cp, true
			}
		}
	}
	return "", false
}

func (a *mcpCloudAdapter) resolveCloud115DeleteTarget(ctx context.Context, rawFID, rawPath string) (fid, fullPath, name string, isDir bool, size int64, err error) {
	if rawFID != "" {
		if a.deps.Cloud115 != nil && a.deps.Cloud115.HasOpenAPIChannel() {
			infoCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			info, ierr := a.deps.Cloud115.GetInfoByID(infoCtx, domain.QoSP0Realtime, rawFID)
			cancel()
			if ierr == nil && info != nil {
				var segs []string
				for _, anc := range info.Paths {
					if anc.Name != "" && anc.FileID.String() != "0" {
						segs = append(segs, anc.Name)
					}
				}
				if strings.TrimSpace(info.FileName) != "" {
					segs = append(segs, strings.TrimSpace(info.FileName))
				}
				if len(segs) > 0 {
					fullPath = cleanCloudDisplayPath("/" + strings.Join(segs, "/"))
				} else if rawPath != "" {
					fullPath = cleanCloudDisplayPath(rawPath)
				}
				fid = strings.TrimSpace(info.FileID.String())
				if fid == "" {
					fid = rawFID
				}
				name = strings.TrimSpace(info.FileName)
				isDir = info.FileCategory.String() == "0"
				if n, ok := parseCloudSizeAny(info.SizeByte); ok {
					size = n
				} else if n, ok := parseCloudSizeAny(info.Size); ok {
					size = n
				}
				if fullPath == "" {
					return "", "", "", false, 0, errors.New("未能还原 115 目标完整路径，出于安全考虑拒绝删除")
				}
				return fid, fullPath, name, isDir, size, nil
			}
		}
		if a.deps.DB != nil {
			if cached, cerr := a.deps.DB.GetCloudFileCacheByID(ctx, "u115", rawFID); cerr == nil && cached != nil {
				cp := cleanCloudDisplayPath(cached.CloudPath)
				if cp == "/" && rawPath != "" {
					cp = cleanCloudDisplayPath(rawPath)
				}
				return rawFID, cp, filepath.Base(cp), cached.IsDir, cached.FileSize, nil
			}
		}
	}

	if rawPath != "" {
		clean := cleanCloudDisplayPath(rawPath)
		if a.deps.Cloud115 != nil && (a.deps.Cloud115.HasOpenAPIChannel() || a.deps.Cloud115.HasCookieChannel()) {
			pCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			item, gerr := a.deps.Cloud115.GetItem(pCtx, clean)
			cancel()
			if gerr == nil && item != nil && strings.TrimSpace(item.FileID) != "" {
				cp := cleanCloudDisplayPath(item.Path)
				if cp == "/" {
					cp = clean
				}
				return strings.TrimSpace(item.FileID), cp, strings.TrimSpace(item.Name), item.IsDir, item.Size, nil
			}
		}
		if cached := a.lookupCloud115CachedNodeByPath(ctx, clean); cached != nil {
			cp := cleanCloudDisplayPath(cached.CloudPath)
			return strings.TrimSpace(cached.RemoteFileID), cp, filepath.Base(cp), cached.IsDir, cached.FileSize, nil
		}
	}
	return "", "", "", false, 0, errors.New("未找到指定的 115 云端文件或目录（请先调用 cloud_files_list 确认 fileid 与路径）")
}

func (a *mcpCloudAdapter) resolveCloud139DeleteTarget(ctx context.Context, rawFID, rawPath string) (fid, fullPath, name string, isDir bool, size int64, err error) {
	if rawPath != "" {
		clean := cleanCloudDisplayPath(rawPath)
		if a.deps.Cloud139 != nil && a.deps.Cloud139.HasAuth() {
			pCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			item, gerr := a.deps.Cloud139.GetItemStrict(pCtx, clean)
			cancel()
			if gerr == nil && item != nil && strings.TrimSpace(item.FileID) != "" {
				cp := cleanCloudDisplayPath(item.Path)
				if cp == "/" {
					cp = clean
				}
				return strings.TrimSpace(item.FileID), cp, strings.TrimSpace(item.Name), item.IsDir, item.Size, nil
			}
		}
		if a.deps.DB != nil {
			for _, cand := range []string{clean, clean + "/"} {
				if cached, cerr := a.deps.DB.GetCloudFileCacheByPath(ctx, "u139", cand); cerr == nil && cached != nil && cached.RemoteFileID != "" {
					cp := cleanCloudDisplayPath(cached.CloudPath)
					return strings.TrimSpace(cached.RemoteFileID), cp, filepath.Base(cp), cached.IsDir, cached.FileSize, nil
				}
			}
		}
	}
	if rawFID != "" {
		if a.deps.DB != nil {
			if cached, cerr := a.deps.DB.GetCloudFileCacheByID(ctx, "u139", rawFID); cerr == nil && cached != nil {
				cp := cleanCloudDisplayPath(cached.CloudPath)
				if cp == "/" && rawPath != "" {
					cp = cleanCloudDisplayPath(rawPath)
				}
				return rawFID, cp, filepath.Base(cp), cached.IsDir, cached.FileSize, nil
			}
		}
		if a.deps.Cloud139 != nil {
			if cached, ok := a.deps.Cloud139.LookupCachedItemByID(rawFID); ok && cached != nil {
				cp := cleanCloudDisplayPath(cached.Path)
				if cp == "/" && rawPath != "" {
					cp = cleanCloudDisplayPath(rawPath)
				}
				return rawFID, cp, strings.TrimSpace(cached.Name), cached.IsDir, cached.Size, nil
			}
		}
	}
	return "", "", "", false, 0, errors.New("未找到指定的移动云盘文件或目录（请先调用 cloud_files_list 确认 fileid 与路径）")
}

func (a *mcpCloudAdapter) countCloudDirChildren(ctx context.Context, storage, dirID, dirPath string) (int, bool) {
	const probeMax = 201
	if storage == "u115" {
		if a.deps.Cloud115 != nil && (a.deps.Cloud115.HasOpenAPIChannel() || a.deps.Cloud115.HasCookieChannel()) {
			lCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			items, err := a.deps.Cloud115.ListDirLimited(lCtx, domain.QoSP0Realtime, dirID, dirPath, probeMax)
			cancel()
			if err == nil {
				if len(items) > 200 {
					return 200, true
				}
				return len(items), false
			}
		}
	} else if storage == "u139" {
		if a.deps.Cloud139 != nil && a.deps.Cloud139.HasAuth() {
			lCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			items, err := a.deps.Cloud139.ListDir(lCtx, dirID, dirPath)
			cancel()
			if err == nil {
				if len(items) > 200 {
					return 200, true
				}
				return len(items), false
			}
		}
	}
	if a.deps.DB != nil {
		if cached, err := a.deps.DB.ListCloudFileCacheChildren(ctx, storage, dirID); err == nil {
			if len(cached) > 200 {
				return 200, true
			}
			return len(cached), false
		}
	}
	return 0, false
}

func (a *mcpCloudAdapter) collectProtectedCloudRoots(ctx context.Context, storage string) []string {
	seen := make(map[string]struct{})
	var roots []string
	addRoot := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		// 剥离可能的 storage: 前缀（例如 u115:/媒体库）
		if idx := strings.Index(trimmed, ":"); idx > 0 {
			prefix := normalizeManualStorageSlug(trimmed[:idx])
			if prefix == storage {
				trimmed = trimmed[idx+1:]
			} else if prefix == "local" || IsSupportedCloudStorage(prefix) {
				return
			}
		}
		clean := cleanCloudDisplayPath(trimmed)
		if clean == "/" {
			return
		}
		if _, ok := seen[clean]; !ok {
			seen[clean] = struct{}{}
			roots = append(roots, clean)
		}
	}

	if a.deps.DB == nil {
		return roots
	}
	raw, ok, err := a.deps.DB.GetConfig(ctx, "Directories")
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
		if srcStorage == storage {
			addRoot(strVal("download_path"))
			addRoot(strVal("dir_src_path"))
		}
		dstStorage := normalizeManualStorageSlug(strVal("library_storage"))
		if dstStorage == "" {
			dstStorage = normalizeManualStorageSlug(strVal("target_storage"))
		}
		if dstStorage == storage {
			addRoot(strVal("library_path"))
			addRoot(strVal("dir_dest_path"))
		}
	}
	return roots
}

// matchProtectedCloudRoot 判断 targetPath 是否为根目录、配置库根/下载根或其任意祖先目录。
func matchProtectedCloudRoot(targetPath string, protectedRoots []string) (string, bool) {
	cleanTarget := cleanCloudDisplayPath(targetPath)
	if cleanTarget == "/" {
		return "/", true
	}
	for _, root := range protectedRoots {
		cleanRoot := cleanCloudDisplayPath(root)
		if cleanRoot == "/" {
			continue
		}
		if cleanTarget == cleanRoot {
			return cleanRoot, true
		}
		// 严禁删除受保护配置根的任意祖先目录（如保护 /媒体库/电影 时，禁删 /媒体库）
		if strings.HasPrefix(cleanRoot+"/", cleanTarget+"/") {
			return cleanRoot, true
		}
	}
	return "", false
}

func hasCloudPathParentTraversal(p string) bool {
	if p == "" {
		return false
	}
	if strings.Contains(p, "\\") || strings.ContainsRune(p, 0) {
		return true
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func parseCloudSizeAny(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		return int64(x), true
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0, false
		}
		n, err := strconv.ParseInt(s, 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}
