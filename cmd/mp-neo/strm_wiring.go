package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

// buildDefaultRedirectBaseURL 推导本机默认完整可达 HTTP /redirect 基址，供未配置 MP_PUBLIC_URL / 自定义模板时兜底。
func buildDefaultRedirectBaseURL(host string, port int) string {
	h := strings.TrimSpace(host)
	if h == "" || h == "0.0.0.0" || h == "::" {
		if lanIP := detectPreferredLANIPv4(); lanIP != "" {
			h = lanIP
		} else {
			h = "127.0.0.1"
		}
	}
	if port <= 0 {
		port = 3801
	}
	return fmt.Sprintf("http://%s:%d/redirect", h, port)
}

func detectPreferredLANIPv4() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, aerr := iface.Addrs()
		if aerr != nil {
			continue
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok || ipNet.IP == nil {
				continue
			}
			v4 := ipNet.IP.To4()
			if v4 == nil || v4.IsLoopback() || v4.IsLinkLocalUnicast() {
				continue
			}
			return v4.String()
		}
	}
	return ""
}

func normalizeAuditCloudPath(raw string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	if trimmed == "" {
		return ""
	}
	clean := path.Clean("/" + strings.TrimLeft(trimmed, "/"))
	if clean == "." {
		return ""
	}
	return clean
}

// newCloudExistenceChecker 构造真实多云端存在性校验与 pick_code 自愈回调（支持 115 与移动云盘 u139）：
// - cacheFirst=true（审计巡检场景）：优先查本地 cloud_file_cache 零 API 消耗，缓存缺失或发现同 ID 路径漂移时再低优核验对应云盘；
// - cacheFirst=false（播放自愈场景）：直接请求对应云盘获取最新状态；
// - Issue #182/#184 防线 3：不再仅凭 remote_file_id 存在即判 exists=true，必须校验云端当前真实路径与 rec.CloudPath 规范化一致。
func newCloudExistenceChecker(database *db.DB, cloudClient *cloud115.Client, cloud139Client *cloud139.Client, cacheFirst bool) strm.CloudExistenceChecker {
	return func(ctx context.Context, rec *domain.StrmRecord) (bool, string, error) {
		if rec == nil {
			return false, "", nil
		}
		// 分享直挂条目无自有网盘目录节点，保持存在避免误删
		if rec.ShareCode != "" {
			return true, rec.PickCode, nil
		}
		slug := normalizeCloudStorageSlug(rec.StorageSlug)
		if slug == "" {
			slug = "u115"
		}
		wantPath := normalizeAuditCloudPath(rec.CloudPath)
		driftedInCache := false

		if cacheFirst && database != nil {
			if rec.RemoteFileID != "" {
				if cached, err := database.GetCloudFileCacheByID(ctx, slug, rec.RemoteFileID); err == nil && cached != nil {
					cachedPath := normalizeAuditCloudPath(cached.CloudPath)
					if wantPath == "" || cachedPath == "" || cachedPath == wantPath {
						return true, cached.PickCode, nil
					}
					// 同 remote_file_id 在缓存中已迁至新路径，标记漂移，绝不当作健康放过
					driftedInCache = true
				}
			}
			if rec.CloudPath != "" {
				if cached, err := database.GetCloudFileCacheByPath(ctx, slug, rec.CloudPath); err == nil && cached != nil {
					if rec.RemoteFileID == "" || cached.RemoteFileID == "" || cached.RemoteFileID == rec.RemoteFileID {
						return true, cached.PickCode, nil
					}
				}
			}
		}

		// 移动云盘 u139 存在性核验
		if slug == "u139" {
			if cloud139Client == nil || !cloud139Client.HasAuth() {
				if driftedInCache {
					return false, "", nil
				}
				return true, rec.PickCode, nil
			}
			if rec.CloudPath != "" {
				item, err := cloud139Client.GetItemStrict(ctx, rec.CloudPath)
				if err != nil {
					if err == cloud139.ErrNotFound {
						return false, "", nil
					}
					return true, rec.PickCode, err
				}
				if item == nil {
					return false, "", nil
				}
				if rec.RemoteFileID != "" && item.FileID != "" && item.FileID != rec.RemoteFileID {
					return false, "", nil
				}
				return true, "", nil
			}
			return true, "", nil
		}

		if cloudClient == nil || (!cloudClient.HasOpenAPIChannel() && !cloudClient.HasCookieChannel()) {
			if driftedInCache {
				return false, "", nil
			}
			return true, rec.PickCode, nil
		}
		if cloudClient.GuardState(ctx, slug).Tripped {
			if driftedInCache {
				return false, "", nil
			}
			return true, rec.PickCode, nil
		}
		if rec.RemoteFileID != "" {
			if item, err := cloudClient.GetInfoByID(ctx, domain.QoSP2Backfill, rec.RemoteFileID); err == nil && item != nil {
				realPath := normalizeAuditCloudPath(item.FullCloudPath())
				if wantPath == "" || realPath == "" || realPath == wantPath {
					return true, item.PickCode, nil
				}
				// 云端实时元数据证实该 remote_file_id 已迁至新路径，继续按旧路径核验确认旧路径是否已失效
				driftedInCache = true
			}
		}
		if rec.CloudPath != "" {
			item, err := cloudClient.GetItemStrict(ctx, rec.CloudPath)
			if err != nil {
				if err == cloud115.ErrNotFound {
					return false, "", nil
				}
				return true, rec.PickCode, err
			}
			if item != nil {
				if rec.RemoteFileID != "" && item.FileID != "" && item.FileID != rec.RemoteFileID {
					return false, "", nil
				}
				return true, item.PickCode, nil
			}
			return false, "", nil
		}
		if driftedInCache {
			return false, "", nil
		}
		return true, rec.PickCode, nil
	}
}

// newBatchCloudExistenceChecker 为全盘 STRM 审计构建按批次查询 cloud_file_cache 的云端存在性校验器：
// 仅按当前批次（<=500 条）涉及的存储与 remote_file_id / cloud_path 分批查库，巡检完该批即释放，避免全量加载十万级大 map；
// 同时校验 cloud_path 规范化一致性，精准识别共享 remote_file_id 的过期旧路径死链（stale_moved）。
func newBatchCloudExistenceChecker(database *db.DB, cloudClient *cloud115.Client, cloud139Client *cloud139.Client) strm.CloudBatchExistenceChecker {
	fallback := newCloudExistenceChecker(database, cloudClient, cloud139Client, true)
	return func(ctx context.Context, entries []domain.StrmAuditEntry) ([]strm.CloudBatchCheckResult, error) {
		results := make([]strm.CloudBatchCheckResult, len(entries))
		if len(entries) == 0 {
			return results, nil
		}
		if database == nil {
			for i, entry := range entries {
				exists, pc, err := fallback(ctx, &domain.StrmRecord{
					StrmPath:     entry.StrmPath,
					StorageSlug:  entry.StorageSlug,
					RemoteFileID: entry.RemoteFileID,
					PickCode:     entry.PickCode,
					ShareCode:    entry.ShareCode,
					CloudPath:    entry.CloudPath,
				})
				results[i] = strm.CloudBatchCheckResult{Exists: exists, NewPickCode: pc, Err: err}
			}
			return results, nil
		}

		type slugKeys struct {
			ids   []string
			paths []string
		}
		bySlugReq := make(map[string]*slugKeys, 2)
		for _, entry := range entries {
			if entry.ShareCode != "" {
				continue
			}
			slug := normalizeCloudStorageSlug(entry.StorageSlug)
			if slug == "" {
				slug = "u115"
			}
			sk := bySlugReq[slug]
			if sk == nil {
				sk = &slugKeys{}
				bySlugReq[slug] = sk
			}
			if entry.RemoteFileID != "" {
				sk.ids = append(sk.ids, entry.RemoteFileID)
			}
			if entry.CloudPath != "" {
				sk.paths = append(sk.paths, entry.CloudPath)
			}
		}

		type slugLookup struct {
			byID   map[string]db.CloudFileCacheAuditNode
			byPath map[string]db.CloudFileCacheAuditNode
		}
		lookups := make(map[string]slugLookup, len(bySlugReq))
		for slug, sk := range bySlugReq {
			byID, byPath, err := database.LookupCloudFileCacheBatch(ctx, slug, sk.ids, sk.paths)
			if err != nil {
				return nil, err
			}
			lookups[slug] = slugLookup{byID: byID, byPath: byPath}
		}

		for i, entry := range entries {
			if entry.ShareCode != "" {
				results[i] = strm.CloudBatchCheckResult{Exists: true, NewPickCode: entry.PickCode}
				continue
			}
			slug := normalizeCloudStorageSlug(entry.StorageSlug)
			if slug == "" {
				slug = "u115"
			}
			lk := lookups[slug]
			wantPath := normalizeAuditCloudPath(entry.CloudPath)
			driftedByID := false
			if entry.RemoteFileID != "" {
				if node, ok := lk.byID[entry.RemoteFileID]; ok {
					nodePath := normalizeAuditCloudPath(node.CloudPath)
					if wantPath == "" || nodePath == "" || nodePath == wantPath {
						results[i] = strm.CloudBatchCheckResult{Exists: true, NewPickCode: node.PickCode}
						continue
					}
					// 同 remote_file_id 在云端缓存中已迁至新路径，严禁误判健康
					driftedByID = true
				}
			}
			if !driftedByID && entry.CloudPath != "" {
				if node, ok := lk.byPath[entry.CloudPath]; ok {
					if entry.RemoteFileID == "" || node.RemoteFileID == "" || node.RemoteFileID == entry.RemoteFileID {
						results[i] = strm.CloudBatchCheckResult{Exists: true, NewPickCode: node.PickCode}
						continue
					}
				}
			}
			// 批次缓存未命中或检测到路径漂移时回退云端实时校验（仅占极少比例死链/漂移条目）
			exists, pc, err := fallback(ctx, &domain.StrmRecord{
				StrmPath:     entry.StrmPath,
				StorageSlug:  slug,
				RemoteFileID: entry.RemoteFileID,
				PickCode:     entry.PickCode,
				ShareCode:    entry.ShareCode,
				CloudPath:    entry.CloudPath,
			})
			reason := ""
			if err == nil && !exists && driftedByID {
				reason = "stale_moved"
			}
			results[i] = strm.CloudBatchCheckResult{Exists: exists, NewPickCode: pc, Reason: reason, Err: err}
		}
		return results, nil
	}
}

func newStrmGenerator(writer *strm.Writer, database *db.DB, cloudClient *cloud115.Client, cloud139Client *cloud139.Client, logger *slog.Logger) *strm.Generator {
	lister := func(ctx context.Context, storageSlug, cid, cloudPath string) ([]strm.CloudEntry, error) {
		if normalizeCloudStorageSlug(storageSlug) == "u139" {
			if cloud139Client == nil {
				return nil, fmt.Errorf("移动云盘客户端未初始化")
			}
			// 移动云盘不使用 115 专属根目录 "0"；扫描根目录时置空交由 cloud139.Client 自动回退至 cred.RootID
			normPath := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(cloudPath), "/"))
			if strings.TrimSpace(cid) == "0" && normPath == "/" {
				cid = ""
			}
			items, err := cloud139Client.ListDir(ctx, cid, cloudPath)
			if err != nil {
				return nil, err
			}
			out := make([]strm.CloudEntry, 0, len(items))
			for _, it := range items {
				out = append(out, strm.CloudEntry{
					FileID:     it.FileID,
					ParentCID:  it.ParentID,
					Name:       it.Name,
					Path:       it.Path,
					SHA1:       it.SHA256,
					Size:       it.Size,
					IsDir:      it.IsDir,
					ModifyTime: it.ModifyTime,
				})
			}
			return out, nil
		}
		if cloudClient == nil {
			return nil, fmt.Errorf("115 客户端未初始化")
		}
		items, err := cloudClient.ListDir(ctx, domain.QoSP2Backfill, cid, cloudPath)
		if err != nil {
			return nil, err
		}
		out := make([]strm.CloudEntry, 0, len(items))
		for _, it := range items {
			out = append(out, strm.CloudEntry{
				FileID:     it.FileID,
				ParentCID:  it.ParentCID,
				Name:       it.Name,
				Path:       it.Path,
				PickCode:   it.PickCode,
				SHA1:       it.SHA1,
				Size:       it.Size,
				IsDir:      it.IsDir,
				ModifyTime: it.ModifyTime,
			})
		}
		return out, nil
	}
	resolver := func(ctx context.Context, storageSlug, cloudPath string) (string, error) {
		if normalizeCloudStorageSlug(storageSlug) == "u139" {
			if cloud139Client == nil {
				return "", fmt.Errorf("移动云盘客户端未初始化")
			}
			item, err := cloud139Client.GetItemStrict(ctx, cloudPath)
			if err != nil {
				return "", err
			}
			if item == nil {
				return "", fmt.Errorf("移动云盘目录不存在: %s", cloudPath)
			}
			return item.FileID, nil
		}
		if cloudClient == nil {
			return "", fmt.Errorf("115 客户端未初始化")
		}
		item, err := cloudClient.GetItemStrict(ctx, cloudPath)
		if err != nil {
			return "", err
		}
		if item == nil {
			return "", fmt.Errorf("云端目录不存在: %s", cloudPath)
		}
		return item.FileID, nil
	}
	cacheRec := func(ctx context.Context, storageSlug string, entry strm.CloudEntry) {
		if database == nil || entry.FileID == "" {
			return
		}
		_ = database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
			StorageSlug:  storageSlug,
			RemoteFileID: entry.FileID,
			ParentCID:    entry.ParentCID,
			PickCode:     entry.PickCode,
			CloudPath:    entry.Path,
			SHA1:         entry.SHA1,
			FileSize:     entry.Size,
			IsDir:        entry.IsDir,
			UpdatedAt:    time.Now(),
		})
	}
	var strmStore domain.StrmMetaStore
	if database != nil {
		strmStore = database
	}
	gen := strm.NewGenerator(writer, strmStore, lister, resolver, cacheRec, logger)
	gen.SetBatchCacheRecorder(func(ctx context.Context, storageSlug string, entries []strm.CloudEntry) {
		if database == nil || len(entries) == 0 {
			return
		}
		now := time.Now()
		recs := make([]db.CloudFileCacheRecord, 0, len(entries))
		for _, entry := range entries {
			if entry.FileID == "" {
				continue
			}
			recs = append(recs, db.CloudFileCacheRecord{
				StorageSlug:  storageSlug,
				RemoteFileID: entry.FileID,
				ParentCID:    entry.ParentCID,
				PickCode:     entry.PickCode,
				CloudPath:    entry.Path,
				SHA1:         entry.SHA1,
				FileSize:     entry.Size,
				IsDir:        entry.IsDir,
				UpdatedAt:    now,
			})
		}
		_ = database.UpsertCloudFileCacheBatch(ctx, recs)
	})
	return gen
}

// applyStrmRuntimeConfig 统一从数据库加载 U115StrmConfig + Directories(115) 映射并热应用到全链路组件。
func applyStrmRuntimeConfig(
	ctx context.Context,
	database *db.DB,
	defaultStrmRoot, defaultRedirectBaseURL, localRoot string,
	strmWriter *strm.Writer,
	strmAuditor *strm.Auditor,
	treeSync *cloud115.TreeSynchronizer,
	transferChain *chain.TransferChain,
) api.StrmRuntimeConfig {
	rtCfg := api.LoadStrmRuntimeConfig(ctx, database, defaultStrmRoot, defaultRedirectBaseURL)

	cloudRoot := "/media"
	for _, m := range rtCfg.EffectiveMappings {
		if m.Enabled && strings.TrimSpace(m.CloudDir) != "" {
			cloudRoot = m.CloudDir
			break
		}
	}
	proj := domain.PathProjector{
		LocalRoot: localRoot,
		CloudRoot: cloudRoot,
		StrmRoot:  rtCfg.StrmOutputDir,
	}
	if strmWriter != nil {
		strmWriter.UpdateConfig(proj, rtCfg.EffectiveRedirectURL, rtCfg.StrmURLTemplate)
	}
	if transferChain != nil {
		cur := transferChain.Projector()
		if localRoot != "" {
			cur.LocalRoot = localRoot
		}
		cur.CloudRoot = cloudRoot
		cur.StrmRoot = rtCfg.StrmOutputDir
		transferChain.SetProjector(cur)
	}
	if strmAuditor != nil {
		extraRoots := make([]string, 0, len(rtCfg.EffectiveMappings))
		for _, m := range rtCfg.EffectiveMappings {
			if m.Enabled && strings.TrimSpace(m.StrmDir) != "" {
				extraRoots = append(extraRoots, m.StrmDir)
			}
		}
		strmAuditor.UpdateConfig(proj, extraRoots, strm.DefaultLibraryPartitions)
	}
	if treeSync != nil {
		var watchRoots []cloud115.WatchRoot
		seen := make(map[string]bool)
		for _, m := range rtCfg.EffectiveMappings {
			if !m.Enabled || !m.AutoSync || strings.TrimSpace(m.CloudDir) == "" {
				continue
			}
			if normalizeCloudStorageSlug(m.StorageSlug) != "u115" && strings.TrimSpace(m.StorageSlug) != "" {
				continue
			}
			key := strings.ToLower(m.CloudDir)
			if seen[key] {
				continue
			}
			seen[key] = true
			cid := ""
			cleanCloudDir := path.Clean("/" + strings.TrimSpace(m.CloudDir))
			if cleanCloudDir == "/" {
				cid = "0"
			} else if database != nil {
				if rec, gerr := database.GetCloudFileCacheByPath(ctx, "u115", cleanCloudDir); gerr == nil && rec != nil && rec.IsDir {
					if fid := strings.TrimSpace(rec.RemoteFileID); fid != "" && fid != "0" {
						cid = fid
					}
				}
			}
			watchRoots = append(watchRoots, cloud115.WatchRoot{
				CID:       cid,
				CloudPath: m.CloudDir,
			})
		}
		treeSync.SetWatchRoots(watchRoots)
	}
	return rtCfg
}

// bindCloudLifeEventToStrm 订阅 115 LifeEvent/OpenAPI 增量目录变更事件，实时驱动 STRM 增删改与伴生字幕跟随。
func bindCloudLifeEventToStrm(
	bus *eventbus.Bus,
	database *db.DB,
	defaultStrmRoot, defaultRedirectBaseURL string,
	strmWriter *strm.Writer,
	logger *slog.Logger,
) func() {
	if bus == nil || strmWriter == nil {
		return func() {}
	}
	return bus.Subscribe(domain.EventCloudLifeEvent, func(ctx context.Context, ev domain.Event) {
		var ce cloud115.TreeChangeEvent
		switch x := ev.Payload.(type) {
		case cloud115.TreeChangeEvent:
			ce = x
		case *cloud115.TreeChangeEvent:
			if x == nil {
				return
			}
			ce = *x
		default:
			return
		}
		rtCfg := api.LoadStrmRuntimeConfig(ctx, database, defaultStrmRoot, defaultRedirectBaseURL)
		proj := strmWriter.Projector()

		if ce.IsDir {
			handleCloudDirLifeEvent(ctx, database, defaultStrmRoot, rtCfg, proj, strmWriter, ce, logger)
			return
		}

		// 跳过 BDMV 原盘内部流文件，防止对 BDMV/STREAM/*.m2ts 误建零碎 STRM
		isInsideBDMV := func(p string) bool {
			up := strings.ToUpper(strings.ReplaceAll(p, `\`, "/"))
			return strings.Contains(up, "/BDMV/")
		}

		switch ce.Kind {
		case cloud115.TreeChangeAdd:
			if ce.CloudPath == "" || isInsideBDMV(ce.CloudPath) || !strm.IsSupportedStrmVideoExt(path.Base(ce.CloudPath)) {
				return
			}
			if strm.IsStagingCloudPath(ce.CloudPath, rtCfg.StagingPrefixes) {
				return
			}
			targetStrm, mediaRel, mapping, ok := strm.MatchMappingForCloudPath(ce.CloudPath, rtCfg.EffectiveMappings, proj)
			if !ok || mapping == nil || !mapping.AutoSync {
				return
			}
			slug := firstNonEmptyStrLocal(ce.StorageSlug, mapping.StorageSlug, "u115")
			writeSource := "life_event"
			if database != nil {
				if existingRec, _ := database.GetStrmByPath(ctx, targetStrm); existingRec != nil && existingRec.Source == "organize" {
					writeSource = "organize"
				}
			}
			if _, err := strmWriter.WriteAtomic(ctx, strm.WriteInput{
				MediaRelPath:   mediaRel,
				TargetStrmPath: targetStrm,
				StorageSlug:    slug,
				RemoteFileID:   ce.RemoteFileID,
				PickCode:       ce.PickCode,
				CloudPath:      ce.CloudPath,
				FileSize:       ce.FileSize,
				SHA1:           ce.SHA1,
				Source:         writeSource,
				CloudUploaded:  true,
			}); err != nil && logger != nil {
				logger.WarnContext(ctx, "LifeEvent 增量生成 STRM 失败", "cloud_path", ce.CloudPath, "error", err.Error())
				return
			}
			if database != nil {
				mk := strm.MediaKeyForRecord(&domain.StrmRecord{
					StorageSlug: slug, PickCode: ce.PickCode, RemoteFileID: ce.RemoteFileID,
					CloudPath: ce.CloudPath, MediaRelPath: mediaRel.String(),
				})
				existingByKey, _ := database.GetStrmMediaInfo(ctx, slug, mk)
				existingByRel, _ := database.GetStrmMediaInfoByStorageAndRelPath(ctx, slug, mediaRel.String())
				alreadyReady := (existingByKey != nil && existingByKey.ProbeStatus == "ready") ||
					(existingByRel != nil && existingByRel.ProbeStatus == "ready")
				if !alreadyReady {
					_ = database.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
						StorageSlug:  slug,
						MediaKey:     mk,
						MediaRelPath: mediaRel.String(),
						PickCode:     ce.PickCode,
						FileSize:     ce.FileSize,
						ProbedSource: "cloud_head",
						ProbeStatus:  "pending",
						UpdatedAt:    time.Now(),
					})
				}
			}

		case cloud115.TreeChangeRename, cloud115.TreeChangeMove:
			slug := firstNonEmptyStrLocal(ce.StorageSlug, "u115")
			oldStrmPath := ""
			var extraOldPaths []string
			if ce.OldCloudPath != "" {
				if p, _, _, ok := strm.MatchMappingForCloudPath(ce.OldCloudPath, rtCfg.EffectiveMappings, proj); ok {
					oldStrmPath = p
				}
			}
			if oldStrmPath == "" && database != nil && ce.PickCode != "" {
				if oldRec, _ := database.GetStrmByPickCode(ctx, slug, ce.PickCode); oldRec != nil {
					oldStrmPath = oldRec.StrmPath
				}
			}
			if database != nil && ce.RemoteFileID != "" {
				if oldRecs, lerr := database.ListStrmsByRemoteFileID(ctx, slug, ce.RemoteFileID); lerr == nil && len(oldRecs) > 0 {
					for _, rec := range oldRecs {
						if strings.TrimSpace(rec.ShareCode) != "" || strings.TrimSpace(rec.StrmPath) == "" {
							continue
						}
						if oldStrmPath == "" {
							oldStrmPath = rec.StrmPath
						} else if rec.StrmPath != oldStrmPath {
							extraOldPaths = append(extraOldPaths, rec.StrmPath)
						}
					}
				}
			}
			newValid := ce.CloudPath != "" && !isInsideBDMV(ce.CloudPath) &&
				strm.IsSupportedStrmVideoExt(path.Base(ce.CloudPath)) &&
				!strm.IsStagingCloudPath(ce.CloudPath, rtCfg.StagingPrefixes)
			if newValid {
				if targetStrm, mediaRel, mapping, ok := strm.MatchMappingForCloudPath(ce.CloudPath, rtCfg.EffectiveMappings, proj); ok && mapping != nil && mapping.AutoSync {
					in := strm.WriteInput{
						MediaRelPath:   mediaRel,
						TargetStrmPath: targetStrm,
						StorageSlug:    firstNonEmptyStrLocal(ce.StorageSlug, mapping.StorageSlug, "u115"),
						RemoteFileID:   ce.RemoteFileID,
						PickCode:       ce.PickCode,
						CloudPath:      ce.CloudPath,
						FileSize:       ce.FileSize,
						SHA1:           ce.SHA1,
						Source:         "life_event",
						CloudUploaded:  true,
					}
					if oldStrmPath != "" {
						_, _ = strmWriter.MoveOrRenameStrm(ctx, oldStrmPath, in, rtCfg.StrmFollowSubtitles)
					} else {
						_, _ = strmWriter.WriteAtomic(ctx, in)
					}
					for _, ep := range extraOldPaths {
						if ep != targetStrm {
							_ = strmWriter.SafeDeleteStrm(ctx, ep)
						}
					}
					return
				}
			}
			// 移出了监控目录或移入中转目录：安全清理旧 .strm（含同 remote_file_id 全部旧路径）
			if oldStrmPath != "" {
				_ = strmWriter.SafeDeleteStrm(ctx, oldStrmPath)
			}
			for _, ep := range extraOldPaths {
				_ = strmWriter.SafeDeleteStrm(ctx, ep)
			}

		case cloud115.TreeChangeDelete:
			slug := firstNonEmptyStrLocal(ce.StorageSlug, "u115")
			delPath := ""
			if ce.CloudPath != "" {
				if p, _, _, ok := strm.MatchMappingForCloudPath(ce.CloudPath, rtCfg.EffectiveMappings, proj); ok {
					delPath = p
				}
			}
			if delPath == "" && ce.OldCloudPath != "" {
				if p, _, _, ok := strm.MatchMappingForCloudPath(ce.OldCloudPath, rtCfg.EffectiveMappings, proj); ok {
					delPath = p
				}
			}
			if delPath != "" {
				_ = strmWriter.SafeDeleteStrm(ctx, delPath)
			} else if database != nil && ce.RemoteFileID != "" {
				// 缓存缺失导致事件未携带可映射路径时，按 (storage_slug, remote_file_id) 兜底清理对应旧 .strm 与索引记录
				wantEventPath := normalizeAuditCloudPath(firstNonEmptyStrLocal(ce.CloudPath, ce.OldCloudPath))
				if recs, lerr := database.ListStrmsByRemoteFileID(ctx, slug, ce.RemoteFileID); lerr == nil {
					for _, rec := range recs {
						if strings.TrimSpace(rec.ShareCode) != "" || strings.TrimSpace(rec.StrmPath) == "" {
							continue
						}
						if wantEventPath != "" && normalizeAuditCloudPath(rec.CloudPath) != wantEventPath {
							continue
						}
						_ = strmWriter.SafeDeleteStrm(ctx, rec.StrmPath)
					}
				}
			}
		}
	})
}

func cleanLifeEventCloudDirPath(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	if s == "" || s == "/" || s == "." {
		return ""
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	s = path.Clean(s)
	if s == "/" || s == "." {
		return ""
	}
	return s
}

func collectLifeEventStrmRoots(defaultStrmRoot string, rtCfg api.StrmRuntimeConfig, proj domain.PathProjector) (baseRoots []string, protectedRoots []string) {
	seenBase := make(map[string]struct{}, 6)
	addBase := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || domain.HasDotDotSegment(trimmed) {
			return
		}
		clean := filepath.Clean(trimmed)
		if !filepath.IsAbs(clean) || clean == "/" || clean == "." {
			return
		}
		key := strings.ToLower(filepath.ToSlash(clean))
		if _, dup := seenBase[key]; dup {
			return
		}
		seenBase[key] = struct{}{}
		baseRoots = append(baseRoots, clean)
	}
	addBase(defaultStrmRoot)
	addBase(proj.StrmRoot)
	addBase(rtCfg.StrmOutputDir)
	for _, m := range rtCfg.EffectiveMappings {
		if m.Enabled {
			addBase(m.StrmDir)
		}
	}
	if len(baseRoots) == 0 {
		return nil, nil
	}

	seenProt := make(map[string]struct{}, len(baseRoots)*8)
	addProt := func(p string) {
		clean := filepath.Clean(p)
		key := strings.ToLower(filepath.ToSlash(clean))
		if _, dup := seenProt[key]; dup {
			return
		}
		seenProt[key] = struct{}{}
		protectedRoots = append(protectedRoots, clean)
	}
	typeDirs := []string{"电影", "电视剧", "动漫", "纪录片", "综艺", "儿童", "其他", "Movies", "Movie", "TV", "Shows", "Series", "Anime"}
	for _, r := range baseRoots {
		addProt(r)
		for _, td := range typeDirs {
			addProt(filepath.Join(r, td))
		}
		for _, part := range strm.DefaultLibraryPartitions {
			addProt(filepath.Join(r, filepath.FromSlash(part)))
		}
	}
	return baseRoots, protectedRoots
}

func mapCloudDirPrefixToLocalStrmDir(cloudDir string, mappings []strm.SyncMapping, proj domain.PathProjector) string {
	cleanDir := cleanLifeEventCloudDirPath(cloudDir)
	if cleanDir == "" {
		return ""
	}
	bestLen := -1
	var bestStrmDir string
	for _, m := range mappings {
		if !m.Enabled {
			continue
		}
		cDir := cleanLifeEventCloudDirPath(m.CloudDir)
		sDir := strings.TrimSpace(m.StrmDir)
		if cDir == "" || sDir == "" {
			continue
		}
		if cleanDir == cDir {
			return ""
		}
		if strings.HasPrefix(cleanDir, cDir+"/") && len(cDir) > bestLen {
			rel := strings.TrimPrefix(cleanDir, cDir+"/")
			if rel != "" && !domain.HasDotDotSegment(rel) {
				bestLen = len(cDir)
				bestStrmDir = filepath.Join(filepath.Clean(sDir), filepath.FromSlash(rel))
			}
		}
	}
	if bestStrmDir != "" {
		return bestStrmDir
	}
	if cRoot := cleanLifeEventCloudDirPath(proj.CloudRoot); cRoot != "" && strings.TrimSpace(proj.StrmRoot) != "" {
		if strings.HasPrefix(cleanDir, cRoot+"/") {
			rel := strings.TrimPrefix(cleanDir, cRoot+"/")
			if rel != "" && !domain.HasDotDotSegment(rel) {
				return filepath.Join(filepath.Clean(proj.StrmRoot), filepath.FromSlash(rel))
			}
		}
	}
	return ""
}

// handleCloudDirLifeEvent 处理 115 LifeEvent 目录级删除/改名/移动事件：
// - 删除：查出目录子树下全部 strm_record，安全删除失效 .strm、严格同 stem 伴生与空父目录，并清理子树缓存；
// - 改名/移动：同步子树 cloud_file_cache 路径前缀并迁移/重建有效 .strm（移出监控目录则安全清理失效 .strm），严守 StrmRoot 边界。
func handleCloudDirLifeEvent(
	ctx context.Context,
	database *db.DB,
	defaultStrmRoot string,
	rtCfg api.StrmRuntimeConfig,
	proj domain.PathProjector,
	strmWriter *strm.Writer,
	ce cloud115.TreeChangeEvent,
	logger *slog.Logger,
) {
	if database == nil || strmWriter == nil {
		return
	}
	slug := normalizeCloudStorageSlug(firstNonEmptyStrLocal(ce.StorageSlug, "u115"))
	slugMappings := make([]strm.SyncMapping, 0, len(rtCfg.EffectiveMappings))
	for _, m := range rtCfg.EffectiveMappings {
		ms := normalizeCloudStorageSlug(m.StorageSlug)
		if ms == "" && slug == "u115" {
			ms = "u115"
		}
		if ms == slug {
			slugMappings = append(slugMappings, m)
		}
	}
	baseRoots, protectedRoots := collectLifeEventStrmRoots(defaultStrmRoot, rtCfg, proj)
	isInsideBDMV := func(p string) bool {
		up := strings.ToUpper(strings.ReplaceAll(p, `\`, "/"))
		return strings.Contains(up, "/BDMV/")
	}

	cleanupDirs := func(dirs map[string]struct{}) {
		if len(dirs) == 0 || len(protectedRoots) == 0 {
			return
		}
		ordered := make([]string, 0, len(dirs))
		for d := range dirs {
			ordered = append(ordered, d)
		}
		sort.Slice(ordered, func(i, j int) bool {
			return len(ordered[i]) > len(ordered[j])
		})
		for _, d := range ordered {
			chain.CleanupOrphanLibraryParents(d, protectedRoots)
		}
	}

	switch ce.Kind {
	case cloud115.TreeChangeDelete:
		delDir := cleanLifeEventCloudDirPath(firstNonEmptyStrLocal(ce.OldCloudPath, ce.CloudPath))
		if delDir == "" {
			return
		}
		records, err := database.ListStrmByCloudPathPrefix(ctx, slug, delDir)
		if err != nil && logger != nil {
			logger.WarnContext(ctx, "LifeEvent 目录删除查询关联 STRM 失败", "cloud_dir", delDir, "error", err.Error())
		}
		byPath := make(map[string]domain.StrmRecord, len(records))
		for _, rec := range records {
			if p := strings.TrimSpace(rec.StrmPath); p != "" {
				byPath[filepath.Clean(p)] = rec
			}
		}
		if mappedLocalDir := mapCloudDirPrefixToLocalStrmDir(delDir, slugMappings, proj); mappedLocalDir != "" {
			if localRecs, lerr := database.ListStrmByPathPrefix(ctx, mappedLocalDir); lerr == nil {
				for _, rec := range localRecs {
					if p := strings.TrimSpace(rec.StrmPath); p != "" {
						cleanP := filepath.Clean(p)
						if _, exists := byPath[cleanP]; !exists {
							byPath[cleanP] = rec
						}
					}
				}
			}
		}
		// 幂等兜底清理目录子树缓存
		_ = database.DeleteCloudFileCacheSubtree(ctx, slug, delDir)

		orderedStrms := make([]string, 0, len(byPath))
		for cleanStrm := range byPath {
			orderedStrms = append(orderedStrms, cleanStrm)
		}
		sort.Strings(orderedStrms)

		parentDirs := make(map[string]struct{}, len(orderedStrms))
		deletedCount := 0
		for _, cleanStrm := range orderedStrms {
			if derr := strmWriter.SafeDeleteStrm(ctx, cleanStrm); derr != nil {
				if logger != nil {
					logger.WarnContext(ctx, "LifeEvent 目录删除清理单条 STRM 失败",
						"cloud_dir", delDir, "strm_path", cleanStrm, "error", derr.Error())
				}
				continue
			}
			deletedCount++
			cleanupStrmSidecarsInRoots(cleanStrm, baseRoots, true)
			parentDirs[filepath.Dir(cleanStrm)] = struct{}{}
		}
		cleanupDirs(parentDirs)
		if logger != nil && deletedCount > 0 {
			logger.InfoContext(ctx, "LifeEvent 目录删除已联动清理失效 STRM 与伴生",
				"cloud_dir", delDir, "deleted_strm_count", deletedCount)
		}

	case cloud115.TreeChangeRename, cloud115.TreeChangeMove:
		oldDir := cleanLifeEventCloudDirPath(ce.OldCloudPath)
		newDir := cleanLifeEventCloudDirPath(ce.CloudPath)
		if oldDir == "" || oldDir == newDir {
			return
		}
		if newDir != "" {
			_ = database.RenameCloudFileCachePathPrefix(ctx, slug, oldDir, newDir)
		} else {
			_ = database.DeleteCloudFileCacheSubtree(ctx, slug, oldDir)
		}
		records, err := database.ListStrmByCloudPathPrefix(ctx, slug, oldDir)
		if err != nil {
			if logger != nil {
				logger.WarnContext(ctx, "LifeEvent 目录变更查询关联 STRM 失败",
					"old_dir", oldDir, "new_dir", newDir, "error", err.Error())
			}
			return
		}
		if len(records) == 0 {
			return
		}

		parentDirs := make(map[string]struct{})
		movedCount := 0
		deletedCount := 0
		for _, rec := range records {
			oldStrm := filepath.Clean(strings.TrimSpace(rec.StrmPath))
			if oldStrm == "" || oldStrm == "." {
				continue
			}
			recCloud := cleanLifeEventCloudDirPath(rec.CloudPath)
			newCloud := ""
			if newDir != "" && recCloud != "" {
				if recCloud == oldDir {
					newCloud = newDir
				} else if strings.HasPrefix(recCloud, oldDir+"/") {
					newCloud = newDir + strings.TrimPrefix(recCloud, oldDir)
				}
			}

			newValid := newCloud != "" && !isInsideBDMV(newCloud) &&
				strm.IsSupportedStrmVideoExt(path.Base(newCloud)) &&
				!strm.IsStagingCloudPath(newCloud, rtCfg.StagingPrefixes)
			if newValid {
				if targetStrm, mediaRel, mapping, ok := strm.MatchMappingForCloudPath(newCloud, slugMappings, proj); ok && mapping != nil && mapping.AutoSync {
					in := strm.WriteInput{
						MediaRelPath:   mediaRel,
						TargetStrmPath: targetStrm,
						StorageSlug:    firstNonEmptyStrLocal(rec.StorageSlug, mapping.StorageSlug, slug),
						RemoteFileID:   rec.RemoteFileID,
						PickCode:       rec.PickCode,
						CloudPath:      newCloud,
						FileSize:       rec.FileSize,
						SHA1:           rec.SHA1,
						Source:         firstNonEmptyStrLocal(rec.Source, "life_event"),
						TransferID:     rec.TransferID,
						CloudUploaded:  true,
					}
					if _, merr := strmWriter.MoveOrRenameStrm(ctx, oldStrm, in, rtCfg.StrmFollowSubtitles); merr != nil {
						if logger != nil {
							logger.WarnContext(ctx, "LifeEvent 目录变更迁移单条 STRM 失败",
								"old_strm", oldStrm, "new_strm", targetStrm, "error", merr.Error())
						}
						continue
					}
					movedCount++
					if filepath.Dir(oldStrm) != filepath.Dir(filepath.Clean(targetStrm)) {
						parentDirs[filepath.Dir(oldStrm)] = struct{}{}
					}
					continue
				}
			}

			// 移出了监控目录或移入中转目录：安全清理旧 .strm 与严格同 stem 伴生
			if derr := strmWriter.SafeDeleteStrm(ctx, oldStrm); derr != nil {
				if logger != nil {
					logger.WarnContext(ctx, "LifeEvent 目录移出监控范围清理旧 STRM 失败",
						"old_strm", oldStrm, "new_cloud", newCloud, "error", derr.Error())
				}
				continue
			}
			deletedCount++
			cleanupStrmSidecarsInRoots(oldStrm, baseRoots, true)
			parentDirs[filepath.Dir(oldStrm)] = struct{}{}
		}
		cleanupDirs(parentDirs)
		if logger != nil && (movedCount > 0 || deletedCount > 0) {
			logger.InfoContext(ctx, "LifeEvent 目录变更已联动同步 STRM",
				"old_dir", oldDir, "new_dir", newDir, "moved", movedCount, "deleted", deletedCount)
		}
	}
}

// runPendingMediaInfoBackfill 在对应云盘健康可用时按批次对 pending 状态的 STRM 执行 P2 低优云端 4MB 头探测补全（同时支持 115 与移动云盘 u139）。
func runPendingMediaInfoBackfill(
	ctx context.Context,
	database *db.DB,
	prober *strm.MediaInfoProber,
	cloudClient *cloud115.Client,
	cloud139Client *cloud139.Client,
	maxBatch int,
	logger *slog.Logger,
) (probed int, failed int) {
	if database == nil || prober == nil {
		return 0, 0
	}
	has115 := cloudClient != nil && (cloudClient.HasOpenAPIChannel() || cloudClient.HasCookieChannel())
	has139 := cloud139Client != nil && cloud139Client.HasAuth()

	availableSlugs := make([]string, 0, 7)
	if has115 && !cloudClient.GuardState(ctx, "u115").Tripped {
		availableSlugs = append(availableSlugs, "u115", "115")
	}
	if has139 && !cloud139Client.GuardState(ctx, "u139").Tripped {
		availableSlugs = append(availableSlugs, "u139", "139", "139yun", "cloud139", "mobile139")
	}
	if len(availableSlugs) == 0 {
		return 0, 0
	}

	pending, err := database.ListPendingMediaInfoStrmsForStorages(ctx, availableSlugs, maxBatch)
	if err != nil || len(pending) == 0 {
		return 0, 0
	}
	for i := range pending {
		if ctx.Err() != nil {
			break
		}
		rec := pending[i]
		slug := normalizeCloudStorageSlug(rec.StorageSlug)
		if slug == "u139" {
			if !has139 || cloud139Client.GuardState(ctx, "u139").Tripped {
				continue
			}
		} else {
			if !has115 || cloudClient.GuardState(ctx, "u115").Tripped {
				continue
			}
		}
		if _, perr := prober.BackfillCloudMediaInfo(ctx, &rec); perr != nil {
			failed++
			continue
		}
		probed++
	}
	if (probed > 0 || failed > 0) && logger != nil {
		logger.InfoContext(ctx, fmt.Sprintf("P2 云端 MediaInfo 后台补全完成：成功 %d 条 / 失败 %d 条", probed, failed),
			"probed", probed, "failed", failed)
	}
	return probed, failed
}

func firstNonEmptyStrLocal(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
