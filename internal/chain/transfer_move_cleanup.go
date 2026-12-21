package chain

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

// MoveCleanupLogger 抽象移动整理自动删种所需的结构化日志能力。
type MoveCleanupLogger interface {
	InfoContext(context.Context, string, ...any)
	WarnContext(context.Context, string, ...any)
}

// MoveCleanupDeps 汇总移动整理自动删种与空目录回收所需的依赖。
type MoveCleanupDeps struct {
	Downloader     *downloader.MultiManager
	SubscribeChain *SubscribeChain
	ExcludeMatcher *TransferExcludeMatcher
	Logger         MoveCleanupLogger
}

// MoveCleanupSnapshot 缓存在单次批量整理/删种周期内各下载器的全量种子内存快照，
// 并在每次成功删种后原地摘除已删种子，将批量删种的全量 ListTorrents RPC 放大从 O(N×M) 降至 O(M)。
type MoveCleanupSnapshot struct {
	mu       sync.RWMutex
	loadMu   sync.Mutex
	torrents map[string][]downloader.TorrentItem
	loaded   map[string]bool
}

// NewMoveCleanupSnapshot 创建一个可并发复用的批量删种下载器快照。
func NewMoveCleanupSnapshot() *MoveCleanupSnapshot {
	return &MoveCleanupSnapshot{
		torrents: make(map[string][]downloader.TorrentItem),
		loaded:   make(map[string]bool),
	}
}

// ListTorrents 返回指定下载器的种子列表快照；首次访问时执行一次全量 ListTorrents RPC，后续复用内存快照。
func (s *MoveCleanupSnapshot) ListTorrents(ctx context.Context, mgr *downloader.MultiManager, dlName string) ([]downloader.TorrentItem, error) {
	if mgr == nil {
		return nil, fmt.Errorf("下载器管理器未初始化")
	}
	if s == nil {
		return mgr.ListTorrents(ctx, dlName, downloader.ListFilter{})
	}
	s.mu.RLock()
	if s.loaded[dlName] {
		out := append([]downloader.TorrentItem(nil), s.torrents[dlName]...)
		s.mu.RUnlock()
		return out, nil
	}
	s.mu.RUnlock()

	s.loadMu.Lock()
	defer s.loadMu.Unlock()

	s.mu.RLock()
	if s.loaded[dlName] {
		out := append([]downloader.TorrentItem(nil), s.torrents[dlName]...)
		s.mu.RUnlock()
		return out, nil
	}
	s.mu.RUnlock()

	items, err := mgr.ListTorrents(ctx, dlName, downloader.ListFilter{})
	if err != nil {
		return nil, err
	}
	copied := append([]downloader.TorrentItem(nil), items...)
	s.mu.Lock()
	s.torrents[dlName] = copied
	s.loaded[dlName] = true
	out := append([]downloader.TorrentItem(nil), copied...)
	s.mu.Unlock()
	return out, nil
}

// FindTorrent 在指定下载器快照内按 BEP-52 v1/v2/Hybrid 规则匹配目标种子（0 次额外 RPC）。
func (s *MoveCleanupSnapshot) FindTorrent(ctx context.Context, mgr *downloader.MultiManager, dlName, rawHash string) (downloader.TorrentItem, string, bool, error) {
	cands := downloader.TorrentHashCandidates(rawHash)
	if len(cands) == 0 {
		return downloader.TorrentItem{}, "", false, nil
	}
	items, err := s.ListTorrents(ctx, mgr, dlName)
	if err != nil {
		return downloader.TorrentItem{}, "", false, err
	}
	for _, t := range items {
		if targetHash, ok := downloader.MatchTorrentByHash(t, rawHash); ok {
			return t, targetHash, true, nil
		}
	}
	return downloader.TorrentItem{}, "", false, nil
}

// RemoveTorrent 在成功删除种子后原地更新内存快照，确保同批次后续辅种检测与空目录守卫立即可见。
func (s *MoveCleanupSnapshot) RemoveTorrent(dlName string, hashes ...string) {
	if s == nil || len(hashes) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded[dlName] {
		return
	}
	cur := s.torrents[dlName]
	if len(cur) == 0 {
		return
	}
	kept := cur[:0]
	for _, tor := range cur {
		matched := false
		for _, h := range hashes {
			if strings.TrimSpace(h) == "" {
				continue
			}
			if _, ok := downloader.MatchTorrentByHash(tor, h); ok {
				matched = true
				break
			}
		}
		if !matched {
			kept = append(kept, tor)
		}
	}
	s.torrents[dlName] = kept
}

// AutoDeleteMovedTorrentInput 描述单条已完成 move 整理种子的自动删种校验上下文。
type AutoDeleteMovedTorrentInput struct {
	DownloaderName    string
	TorHash           string
	Torrent           downloader.TorrentItem
	LocalTarget       string
	LocalRoot         string
	BoundType         domain.MediaType
	DestLocalPaths    []string
	CloudSuccessCount int
	SourceRoots       []string
	ExcludeMatcher    *TransferExcludeMatcher
	Snapshot          *MoveCleanupSnapshot
}

// AutoDeleteMovedTorrentResult 返回自动删种结果与跳过原因（供调用方决定是否补贴「已整理」标签）。
type AutoDeleteMovedTorrentResult struct {
	Deleted        bool
	SkipReason     string
	DownloaderName string
	TargetHash     string
}

// MovedSrcCandidate 描述由目录监控或手动整理移走的一条本地源文件记录，用于按路径或 hash 反查并安全清理对应下载任务。
type MovedSrcCandidate struct {
	SrcPath       string
	DestLocalPath string
	CloudSuccess  bool
	SourceRoot    string
	DownloadHash  string
	BoundType     domain.MediaType
}

// ReleaseSubscribeLeasesForMovedTorrent 释放被删或已整理种子的全部订阅租约（覆盖原始 hash 与 BEP-52 Hybrid/v2 全部索引）。
func ReleaseSubscribeLeasesForMovedTorrent(subChain *SubscribeChain, inputHash, targetHash string, item downloader.TorrentItem) {
	if subChain == nil {
		return
	}
	seen := make(map[string]struct{}, 6)
	rawList := []string{inputHash, targetHash, item.Hash, item.InfoHashV1, item.InfoHashV2}
	if v2 := downloader.NormalizeHash(item.InfoHashV2); len(v2) == 64 {
		rawList = append(rawList, v2[:40])
	}
	for _, raw := range rawList {
		nh := downloader.NormalizeHash(raw)
		if nh == "" {
			continue
		}
		if _, dup := seen[nh]; dup {
			continue
		}
		seen[nh] = struct{}{}
		subChain.ReleaseLeasesByHash(nh)
	}
}

// IsSaveRootCleanedUnderTrustedBoundary 判断种子 save_path 虽然已不存在（ENOENT），
// 但其严格位于某个当前真实挂载且可访问的受信任下载根目录（SourceRoot / DownloadRoot / 已配置 download_path）之下。
// 该判定可区分：
//   - 真正未挂载/未映射的远端路径（trustedBoundary 同样不存在或不包含 saveRoot）-> 返回 false，严格 Fail-Closed；
//   - 因 move/删源提前回收空子目录或 BDMV 整盘改名移走导致子目录型 save_path 已被清空 -> 返回 true，安全放行。
func IsSaveRootCleanedUnderTrustedBoundary(saveRoots, trustedBoundaries []string) bool {
	if len(saveRoots) == 0 || len(trustedBoundaries) == 0 {
		return false
	}
	existingBoundaries := make([]string, 0, len(trustedBoundaries))
	seenBound := make(map[string]struct{}, len(trustedBoundaries))
	for _, rawB := range trustedBoundaries {
		cleanB := filepath.Clean(strings.TrimSpace(rawB))
		if cleanB == "" || !filepath.IsAbs(cleanB) || cleanB == "/" || cleanB == "." {
			continue
		}
		st, err := os.Stat(cleanB)
		if err != nil || !st.IsDir() {
			continue
		}
		if _, dup := seenBound[cleanB]; !dup {
			seenBound[cleanB] = struct{}{}
			existingBoundaries = append(existingBoundaries, cleanB)
		}
		if realB, rerr := filepath.EvalSymlinks(cleanB); rerr == nil && realB != "" {
			realB = filepath.Clean(realB)
			if _, dup := seenBound[realB]; !dup {
				seenBound[realB] = struct{}{}
				existingBoundaries = append(existingBoundaries, realB)
			}
		}
	}
	if len(existingBoundaries) == 0 {
		return false
	}

	for _, rawS := range saveRoots {
		cleanS := filepath.Clean(strings.TrimSpace(rawS))
		if cleanS == "" || !filepath.IsAbs(cleanS) || cleanS == "/" || cleanS == "." {
			continue
		}
		_, err := os.Stat(cleanS)
		if !os.IsNotExist(err) {
			continue
		}
		// 检查是否存在真实可访问的受信任边界目录严格包含该 saveRoot，且沿途最近仍存在的祖先目录可读无权限异常
		for _, bound := range existingBoundaries {
			if isStrictSubPath(cleanS, bound) && nearestExistingAncestorAccessible(cleanS, bound) {
				return true
			}
			// 若 cleanS 的父级存在符号链接别名，解析最近存在祖先的真实路径再次比对
			if resolvedAnc, tail, ok := resolveWithNearestExistingAncestor(cleanS); ok {
				candReal := filepath.Join(resolvedAnc, tail)
				if isStrictSubPath(candReal, bound) && nearestExistingAncestorAccessible(candReal, bound) {
					return true
				}
			}
		}
	}
	return false
}

func isStrictSubPath(child, parent string) bool {
	cleanChild := filepath.Clean(strings.TrimSpace(child))
	cleanParent := filepath.Clean(strings.TrimSpace(parent))
	if cleanChild == "" || cleanParent == "" || cleanChild == cleanParent {
		return false
	}
	rel, err := filepath.Rel(cleanParent, cleanChild)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return false
	}
	return true
}

func nearestExistingAncestorAccessible(target, stopBoundary string) bool {
	cur := filepath.Dir(filepath.Clean(target))
	cleanStop := filepath.Clean(stopBoundary)
	for depth := 0; depth < 16; depth++ {
		st, err := os.Stat(cur)
		if err == nil {
			return st.IsDir()
		}
		if !os.IsNotExist(err) {
			return false
		}
		if cur == cleanStop {
			return false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
	return false
}

func resolveWithNearestExistingAncestor(target string) (resolvedAncestor string, relTail string, ok bool) {
	cleanTarget := filepath.Clean(target)
	cur := filepath.Dir(cleanTarget)
	var parts []string
	parts = append(parts, filepath.Base(cleanTarget))
	for depth := 0; depth < 16; depth++ {
		if _, err := os.Lstat(cur); err == nil {
			realAnc, rerr := filepath.EvalSymlinks(cur)
			if rerr != nil || realAnc == "" {
				return "", "", false
			}
			for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
				parts[i], parts[j] = parts[j], parts[i]
			}
			return filepath.Clean(realAnc), filepath.Join(parts...), true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", "", false
		}
		parts = append(parts, filepath.Base(cur))
		cur = parent
	}
	return "", "", false
}

// AutoDeleteMovedTorrent 在 move 整理全正片成功移走后，经由 Fail-Closed 磁盘核验与全下载器同路径辅种保护，
// 安全删除原下载任务及残留无害杂项，并按 SourceRoot / DownloadRoot 边界回收空下载子目录。
func AutoDeleteMovedTorrent(ctx context.Context, deps MoveCleanupDeps, in AutoDeleteMovedTorrentInput) AutoDeleteMovedTorrentResult {
	res := AutoDeleteMovedTorrentResult{
		DownloaderName: strings.TrimSpace(in.DownloaderName),
	}
	if deps.Downloader == nil || res.DownloaderName == "" || strings.TrimSpace(in.TorHash) == "" {
		res.SkipReason = "invalid_input"
		return res
	}

	// 条件 c)：成品已成功生成（本地至少一个成品存在，或云盘有成功落库记录）
	hasConfirmedOutput := in.CloudSuccessCount > 0
	if !hasConfirmedOutput {
		for _, dp := range in.DestLocalPaths {
			cleanDest := filepath.Clean(strings.TrimSpace(dp))
			if cleanDest == "" || cleanDest == "." {
				continue
			}
			if _, serr := os.Stat(cleanDest); serr == nil {
				hasConfirmedOutput = true
				break
			}
		}
	}
	if !hasConfirmedOutput {
		res.SkipReason = "output_not_confirmed"
		if deps.Logger != nil {
			deps.Logger.WarnContext(ctx, "move 自动删种安全跳过：未确认目标成品存在，保留原任务并改贴「已整理」标签",
				"downloader", in.DownloaderName,
				"hash", in.TorHash,
				"name", in.Torrent.Name,
				"reason", res.SkipReason,
			)
		}
		return res
	}

	drv, derr := deps.Downloader.Get(in.DownloaderName)
	if derr != nil || drv == nil {
		res.SkipReason = "downloader_unavailable"
		if deps.Logger != nil {
			deps.Logger.WarnContext(ctx, "move 自动删种安全跳过：无法获取下载器实例",
				"downloader", in.DownloaderName,
				"hash", in.TorHash,
				"reason", res.SkipReason,
			)
		}
		return res
	}

	// 批次级/单次级共享下载器全量种子快照，消除 FindTorrent + detectCrossSeedingPeer + ActiveTorrentDirGuard 的重复 ListTorrents 放大
	snapshot := in.Snapshot
	if snapshot == nil {
		snapshot = NewMoveCleanupSnapshot()
	}

	// 按 BEP-52 Hybrid/v2 兼容口径定位真实主索引 Hash（直接复用内存快照，0 次额外 RPC）
	matchedTor, targetHash, found, ferr := snapshot.FindTorrent(ctx, deps.Downloader, in.DownloaderName, in.TorHash)
	if ferr != nil || !found || targetHash == "" {
		res.SkipReason = "torrent_not_found"
		if deps.Logger != nil {
			errStr := ""
			if ferr != nil {
				errStr = ferr.Error()
			}
			deps.Logger.WarnContext(ctx, "move 自动删种安全跳过：未能在下载器定位原种子",
				"downloader", in.DownloaderName,
				"hash", in.TorHash,
				"name", in.Torrent.Name,
				"error", errStr,
				"reason", res.SkipReason,
			)
		}
		return res
	}
	res.TargetHash = targetHash

	// 汇总受信任下载根目录边界（显式 SourceRoots + 下载器实例 DownloadRoot 兜底）
	trustedBoundaries := collectTrustedCleanupBoundaries(deps.Downloader, in.DownloaderName, in.SourceRoots)

	// 条件 d)：磁盘安全检查（Fail-Closed）——必须确认本地保存目录真实可访问（或其已被提前清理且严格位于真实挂载的受信任下载根下），且无其他残留正片视频/原盘
	saveRoots := collectMappedTorrentSaveRoots(deps.Downloader, in.DownloaderName, matchedTor, in.Torrent)
	accessibleSaveRoots := filterAccessibleLocalDirs(saveRoots)
	saveRootCleanedUnderBoundary := false
	if len(accessibleSaveRoots) == 0 {
		if IsSaveRootCleanedUnderTrustedBoundary(saveRoots, trustedBoundaries) {
			saveRootCleanedUnderBoundary = true
		} else {
			res.SkipReason = "save_root_inaccessible"
			if deps.Logger != nil {
				deps.Logger.WarnContext(ctx, "move 自动删种安全跳过：种子本地保存目录不可访问（Fail-Closed），保留原任务并改贴「已整理」标签",
					"downloader", in.DownloaderName,
					"hash", targetHash,
					"name", matchedTor.Name,
					"save_path", matchedTor.SavePath,
					"reason", res.SkipReason,
				)
			}
			return res
		}
	}

	// 若单文件 localTarget 仍在磁盘上，直接阻断删种
	cleanLocalTarget := ""
	if strings.TrimSpace(in.LocalTarget) != "" {
		cleanLocalTarget = filepath.Clean(strings.TrimSpace(in.LocalTarget))
		if fi, lerr := os.Lstat(cleanLocalTarget); lerr == nil && !fi.IsDir() {
			res.SkipReason = "source_file_still_exists"
			if deps.Logger != nil {
				deps.Logger.InfoContext(ctx, "move 自动删种安全跳过：源视频文件仍在磁盘上，保留原任务并改贴「已整理」标签",
					"downloader", in.DownloaderName,
					"hash", targetHash,
					"name", matchedTor.Name,
					"target", cleanLocalTarget,
					"reason", res.SkipReason,
				)
			}
			return res
		}
	}

	torFiles, filesErr := drv.GetTorrentFiles(ctx, targetHash)
	excludeMatcher := in.ExcludeMatcher
	if excludeMatcher == nil {
		excludeMatcher = deps.ExcludeMatcher
	}
	if !saveRootCleanedUnderBoundary {
		if filesErr == nil && len(torFiles) > 0 {
			anyWanted := hasAnyWantedTorrentFile(torFiles)
			for _, f := range torFiles {
				fname := strings.TrimSpace(f.Name)
				if fname == "" || IsIgnorableTorrentRemnantFile(fname) {
					continue
				}
				// D1-05(a)：仅当种子文件清单明确包含已勾选文件时，才豁免下载器内明确未勾选的文件（Priority==0 且 !Wanted）；
				// 若驱动未填充 Wanted/Priority（全零值），严禁放宽 Fail-Closed 保护。
				if anyWanted && !isTorrentFileWanted(f) {
					continue
				}
				for _, root := range accessibleSaveRoots {
					cand := filepath.Clean(filepath.Join(root, fname))
					if _, lerr := os.Lstat(cand); lerr == nil {
						// D1-05(a)：命中整理屏蔽词（TransferExcludeWords）的文件允许豁免，未命中屏蔽词的有效视频严格拦截
						if excludeMatcher != nil && !excludeMatcher.IsEmpty() {
							if matched, _ := excludeMatcher.Match(cand, root); matched {
								continue
							}
						}
						res.SkipReason = "remaining_feature_video"
						if deps.Logger != nil {
							deps.Logger.InfoContext(ctx, fmt.Sprintf("move 自动删种安全跳过：种子仍残留未移走的正片文件「%s」，保留原任务并改贴「已整理」标签", filepath.Base(fname)),
								"downloader", in.DownloaderName,
								"hash", targetHash,
								"name", matchedTor.Name,
								"remaining_file", fname,
								"reason", res.SkipReason,
							)
						}
						return res
					}
				}
			}
		} else {
			// GetTorrentFiles 不可用时对 localTarget 做 Fail-Closed 校验
			if cleanLocalTarget == "" {
				res.SkipReason = "torrent_files_unavailable"
				if deps.Logger != nil {
					deps.Logger.WarnContext(ctx, "move 自动删种安全跳过：无法读取种子文件清单且本地路径为空（Fail-Closed）",
						"downloader", in.DownloaderName,
						"hash", targetHash,
						"name", matchedTor.Name,
						"reason", res.SkipReason,
					)
				}
				return res
			}
			fi, lerr := os.Lstat(cleanLocalTarget)
			if lerr != nil && !os.IsNotExist(lerr) {
				res.SkipReason = "stat_failed"
				if deps.Logger != nil {
					deps.Logger.WarnContext(ctx, "move 自动删种安全跳过：检查源路径状态失败（Fail-Closed）",
						"downloader", in.DownloaderName,
						"hash", targetHash,
						"target", cleanLocalTarget,
						"error", lerr.Error(),
						"reason", res.SkipReason,
					)
				}
				return res
			}
			if lerr == nil {
				if !fi.IsDir() {
					res.SkipReason = "source_file_still_exists"
					return res
				}
				rem := CollectLocalVideoFilesForMedia(cleanLocalTarget, in.BoundType)
				if excludeMatcher != nil && !excludeMatcher.IsEmpty() && len(rem) > 0 {
					rem, _ = excludeMatcher.FilterPaths(rem, cleanLocalTarget)
				}
				if len(rem) > 0 {
					res.SkipReason = "remaining_feature_video"
					if deps.Logger != nil {
						deps.Logger.InfoContext(ctx, fmt.Sprintf("move 自动删种安全跳过：目录仍含 %d 个未移走正片视频，保留原任务并改贴「已整理」标签", len(rem)),
							"downloader", in.DownloaderName,
							"hash", targetHash,
							"name", matchedTor.Name,
							"remaining_count", len(rem),
							"reason", res.SkipReason,
						)
					}
					return res
				}
			}
		}
	}

	// 条件 e)：全下载器同路径辅种安全保护（使用完整 saveRoots 构建 exact 文件集，即使 saveRoot 已被清空也能精准识别扁平辅种）
	selfAnchors, selfFlatSaves := collectMappedTorrentContentAnchors(deps.Downloader, in.DownloaderName, matchedTor)
	selfExactFiles := buildMappedTorrentExactFileSet(saveRoots, torFiles)
	if hasCrossSeed, peerDL, peerTor, scanErr := detectCrossSeedingPeer(ctx, deps.Downloader, snapshot, in.DownloaderName, targetHash, in.TorHash, selfAnchors, selfFlatSaves, selfExactFiles); scanErr != nil {
		res.SkipReason = "cross_seed_scan_failed"
		if deps.Logger != nil {
			deps.Logger.WarnContext(ctx, "move 自动删种安全跳过：扫描下载器辅种信息失败（Fail-Closed），保留原任务并改贴「已整理」标签",
				"downloader", in.DownloaderName,
				"hash", targetHash,
				"name", matchedTor.Name,
				"peer_downloader", peerDL,
				"error", scanErr.Error(),
				"reason", res.SkipReason,
			)
		}
		return res
	} else if hasCrossSeed {
		res.SkipReason = "cross_seed_detected"
		if deps.Logger != nil {
			deps.Logger.InfoContext(ctx, fmt.Sprintf("move 自动删种安全跳过：检测到同路径辅种（[%s] %s），已保留原任务并改贴「已整理」标签", peerDL, peerTor.Name),
				"downloader", in.DownloaderName,
				"hash", targetHash,
				"name", matchedTor.Name,
				"peer_downloader", peerDL,
				"peer_hash", peerTor.Hash,
				"peer_name", peerTor.Name,
				"reason", res.SkipReason,
			)
		}
		return res
	}

	// 满足 a)~e) 全部安全锁：执行删种（连同残留无害杂项），并立即原地更新内存快照
	if _, rerr := drv.RemoveTorrents(ctx, []string{targetHash}, true); rerr != nil {
		res.SkipReason = "remove_torrents_failed"
		if deps.Logger != nil {
			deps.Logger.WarnContext(ctx, fmt.Sprintf("move 自动删种失败，已回退贴「已整理」标签：%v", rerr),
				"downloader", in.DownloaderName,
				"hash", targetHash,
				"name", matchedTor.Name,
				"error", rerr.Error(),
			)
		}
		return res
	}
	snapshot.RemoveTorrent(in.DownloaderName, targetHash, in.TorHash)

	// 释放订阅租约（覆盖原始 hash 与 BEP-52 Hybrid/v2 全部索引）
	if deps.SubscribeChain != nil {
		ReleaseSubscribeLeasesForMovedTorrent(deps.SubscribeChain, in.TorHash, targetHash, matchedTor)
	}

	// 按 SourceRoot / DownloadRoot 边界安全清理残留无害杂项并回收已变空的原下载子目录
	// （融合 PR #171 跨下载器活跃种子守卫 NewActiveTorrentDirGuard + qB 异步删文件窗口短重试）
	cleanupBoundaries := make([]string, 0, len(trustedBoundaries)+len(accessibleSaveRoots))
	seenBound := make(map[string]struct{}, len(trustedBoundaries)+len(accessibleSaveRoots))
	addBoundary := func(raw string) {
		cleanSR := filepath.Clean(strings.TrimSpace(raw))
		if cleanSR == "" || cleanSR == "." || cleanSR == "/" || !filepath.IsAbs(cleanSR) {
			return
		}
		key := strings.ToLower(filepath.ToSlash(cleanSR))
		if _, dup := seenBound[key]; dup {
			return
		}
		seenBound[key] = struct{}{}
		cleanupBoundaries = append(cleanupBoundaries, cleanSR)
	}
	for _, sr := range trustedBoundaries {
		addBoundary(sr)
	}
	// 仅当 save_path 不在已有受信任根（SourceRoot / DownloadRoot）严格子树下时才将其追加为兜底边界，
	// 避免拦截 DownloadRoot 下子目录型 save_path 的空父目录回收。
	for _, sr := range accessibleSaveRoots {
		if !isUnderAnyBoundary(sr, trustedBoundaries) {
			addBoundary(sr)
		}
	}

	var cleanupDirs []string
	var primaryTargetDirs []string
	seenDir := make(map[string]struct{}, len(selfAnchors)*2+len(saveRoots)+2)
	addCleanupDir := func(raw string, isPrimary bool) {
		c := filepath.Clean(strings.TrimSpace(raw))
		if c == "" || c == "." || c == "/" || !filepath.IsAbs(c) {
			return
		}
		if isPrimary {
			primaryTargetDirs = append(primaryTargetDirs, c)
		}
		if _, dup := seenDir[c]; dup {
			return
		}
		seenDir[c] = struct{}{}
		cleanupDirs = append(cleanupDirs, c)
	}
	if cleanLocalTarget != "" {
		addCleanupDir(cleanLocalTarget, true)
		addCleanupDir(filepath.Dir(cleanLocalTarget), false)
	}
	for _, a := range selfAnchors {
		p := filepath.FromSlash(a)
		addCleanupDir(p, true)
		addCleanupDir(filepath.Dir(p), false)
	}
	for _, sr := range saveRoots {
		if isUnderAnyBoundary(sr, cleanupBoundaries) {
			addCleanupDir(sr, false)
		}
	}
	sort.Slice(cleanupDirs, func(i, j int) bool {
		return len(cleanupDirs[i]) > len(cleanupDirs[j])
	})

	cleanLocalRoot := filepath.Clean(strings.TrimSpace(in.LocalRoot))
	if len(cleanupBoundaries) > 0 && len(cleanupDirs) > 0 {
		// 复用已原地摘除目标种子的内存快照构造守卫，避免清理与重试阶段重复触发全量 ListTorrents RPC
		dlGuard := NewActiveTorrentDirGuardWithSnapshot(ctx, deps.Downloader, snapshot)
		combinedGuard := func(dir string) bool {
			if cleanLocalRoot != "" && cleanLocalRoot != "." && strings.EqualFold(filepath.ToSlash(filepath.Clean(dir)), filepath.ToSlash(cleanLocalRoot)) {
				return true
			}
			if dlGuard != nil && dlGuard(dir) {
				return true
			}
			return false
		}
		runCleanupPass := func() {
			for _, dir := range cleanupDirs {
				CleanupHarmlessSourceDirParents(dir, cleanupBoundaries, combinedGuard)
			}
		}

		runCleanupPass()
		// 应对 qB 等下载器异步删磁盘文件短暂窗口：若目标专属目录仍存在、仍在安全边界内且未被活跃种子占用，最多额外重试 2 次（间隔 150ms）
		for attempt := 0; attempt < 2; attempt++ {
			stillExists := false
			for _, pd := range primaryTargetDirs {
				if _, vErr := domain.ValidatePathStrictlyUnderRoots(pd, cleanupBoundaries...); vErr != nil {
					continue
				}
				if combinedGuard(pd) {
					continue
				}
				if st, serr := os.Lstat(pd); serr == nil && st.IsDir() {
					stillExists = true
					break
				}
			}
			if !stillExists {
				break
			}
			select {
			case <-ctx.Done():
				attempt = 2
			case <-time.After(150 * time.Millisecond):
				runCleanupPass()
			}
		}
	}

	if deps.Logger != nil {
		deps.Logger.InfoContext(ctx, fmt.Sprintf("move 整理完成且全部正片已移走，已自动删除原下载任务：%s", matchedTor.Name),
			"downloader", in.DownloaderName,
			"hash", targetHash,
			"name", matchedTor.Name,
		)
	}
	res.Deleted = true
	return res
}

// AutoDeleteMovedTorrentsBySrcPaths 根据已成功 move 的本地源文件列表，扫描各下载器已完成任务，
// 精准匹配归属种子（支持 DownloadHash、专属目录锚点与扁平 save_path 清单）并复用 AutoDeleteMovedTorrent 安全删种。
// 当 tagOnCrossSeed 为 true 且因检测到辅种跳过删种时，自动补贴「已整理」标签，防止下载器巡检重复扫描报错。
func AutoDeleteMovedTorrentsBySrcPaths(
	ctx context.Context,
	deps MoveCleanupDeps,
	candidates []MovedSrcCandidate,
	localRoot string,
	tagOnCrossSeed bool,
) int {
	if deps.Downloader == nil || len(candidates) == 0 {
		return 0
	}
	dlNames := deps.Downloader.ListNames()
	if len(dlNames) == 0 {
		return 0
	}

	type normCand struct {
		srcClean    string
		srcSlash    string
		destLocal   string
		cloudOK     bool
		sourceRoot  string
		wantHash    string
		boundType   domain.MediaType
	}
	normList := make([]normCand, 0, len(candidates))
	for _, c := range candidates {
		sc := ""
		ss := ""
		if t := strings.TrimSpace(c.SrcPath); t != "" {
			sc = filepath.Clean(t)
			ss = strings.TrimRight(filepath.ToSlash(sc), "/")
		}
		wh := downloader.NormalizeHash(c.DownloadHash)
		if sc == "" && wh == "" {
			continue
		}
		normList = append(normList, normCand{
			srcClean:   sc,
			srcSlash:   ss,
			destLocal:  strings.TrimSpace(c.DestLocalPath),
			cloudOK:    c.CloudSuccess,
			sourceRoot: strings.TrimSpace(c.SourceRoot),
			wantHash:   wh,
			boundType:  c.BoundType,
		})
	}
	if len(normList) == 0 {
		return 0
	}

	// 同批次共享全量种子内存快照，消除 N 个待删种子 × M 个下载器的 O(N×M) ListTorrents RPC 放大
	snapshot := NewMoveCleanupSnapshot()
	deletedTotal := 0
	seenWantHashInDL := make(map[string]bool)
	anyDLListFailed := false
	for _, dlName := range dlNames {
		drv, derr := deps.Downloader.Get(dlName)
		if derr != nil || drv == nil {
			anyDLListFailed = true
			continue
		}
		torrents, lerr := snapshot.ListTorrents(ctx, deps.Downloader, dlName)
		if lerr != nil {
			anyDLListFailed = true
			continue
		}
		if len(torrents) == 0 {
			continue
		}

		for _, tor := range torrents {
			for _, cand := range normList {
				if cand.wantHash != "" {
					if _, ok := downloader.MatchTorrentByHash(tor, cand.wantHash); ok {
						seenWantHashInDL[cand.wantHash] = true
					}
				}
			}
			if !tor.IsCompleted {
				continue
			}
			torHash := strings.ToLower(strings.TrimSpace(tor.Hash))
			if torHash == "" {
				continue
			}

			anchors, flatSaves := collectMappedTorrentContentAnchors(deps.Downloader, dlName, tor)
			saveRoots := collectMappedTorrentSaveRoots(deps.Downloader, dlName, tor)
			var (
				cachedFiles  []downloader.TorrentFile
				filesLoaded  bool
				exactFileSet map[string]struct{}
			)
			loadExactFiles := func() map[string]struct{} {
				if !filesLoaded {
					filesLoaded = true
					if fs, ferr := drv.GetTorrentFiles(ctx, torHash); ferr == nil && len(fs) > 0 {
						cachedFiles = fs
						exactFileSet = buildMappedTorrentExactFileSet(saveRoots, cachedFiles)
					}
				}
				return exactFileSet
			}

			var (
				matchedAny   bool
				destLocals   []string
				cloudCnt     int
				srcRoots     []string
				boundType    domain.MediaType
				localTarget  string
			)
			for _, cand := range normList {
				hit := false
				if cand.wantHash != "" {
					if _, ok := downloader.MatchTorrentByHash(tor, cand.wantHash); ok {
						hit = true
					}
				}
				if !hit && cand.srcSlash != "" {
					for _, a := range anchors {
						if cand.srcSlash == a || strings.HasPrefix(cand.srcSlash, a+"/") {
							hit = true
							break
						}
					}
				}
				if !hit && cand.srcSlash != "" && len(flatSaves) > 0 {
					underFlat := false
					exactFlat := false
					for _, fs := range flatSaves {
						if cand.srcSlash == fs {
							exactFlat = true
							break
						}
						if strings.HasPrefix(cand.srcSlash, fs+"/") {
							underFlat = true
							break
						}
					}
					if underFlat || exactFlat {
						if ef := loadExactFiles(); len(ef) > 0 {
							if _, ok := ef[cand.srcSlash]; ok {
								hit = true
							} else if exactFlat {
								prefix := cand.srcSlash + "/"
								for fp := range ef {
									if strings.HasPrefix(fp, prefix) {
										hit = true
										break
									}
								}
							}
						}
					}
				}
				if !hit {
					continue
				}
				matchedAny = true
				if cand.destLocal != "" {
					destLocals = append(destLocals, cand.destLocal)
				}
				if cand.cloudOK {
					cloudCnt++
				}
				if cand.sourceRoot != "" {
					srcRoots = append(srcRoots, cand.sourceRoot)
				}
				if boundType == "" && cand.boundType != "" {
					boundType = cand.boundType
				}
				if localTarget == "" {
					rawPath := strings.TrimSpace(tor.ContentPath)
					if rawPath == "" {
						rawPath = filepath.Join(strings.TrimSpace(tor.SavePath), strings.TrimSpace(tor.Name))
					}
					localTarget = deps.Downloader.MapToLocal(dlName, rawPath)
				}
			}
			if !matchedAny {
				continue
			}

			res := AutoDeleteMovedTorrent(ctx, deps, AutoDeleteMovedTorrentInput{
				DownloaderName:    dlName,
				TorHash:           torHash,
				Torrent:           tor,
				LocalTarget:       localTarget,
				LocalRoot:         localRoot,
				BoundType:         boundType,
				DestLocalPaths:    destLocals,
				CloudSuccessCount: cloudCnt,
				SourceRoots:       srcRoots,
				ExcludeMatcher:    deps.ExcludeMatcher,
				Snapshot:          snapshot,
			})
			if res.Deleted {
				deletedTotal++
				continue
			}
			if tagOnCrossSeed && (res.SkipReason == "cross_seed_detected" || res.SkipReason == "remove_torrents_failed") {
				tagHash := res.TargetHash
				if tagHash == "" {
					tagHash = torHash
				}
				_ = drv.SetTorrentTags(ctx, []string{tagHash}, []string{downloader.TransferredTag}, true)
				if deps.SubscribeChain != nil {
					ReleaseSubscribeLeasesForMovedTorrent(deps.SubscribeChain, torHash, tagHash, tor)
				}
			}
		}
	}
	// 当全部下载器枚举成功且显式携带 download_hash 的已完成 move 候选在下载器中已不存在时，安全释放残留订阅租约
	if !anyDLListFailed && deps.SubscribeChain != nil {
		releasedAbsent := make(map[string]struct{})
		for _, cand := range normList {
			if cand.wantHash == "" || seenWantHashInDL[cand.wantHash] {
				continue
			}
			if !cand.cloudOK && cand.destLocal == "" {
				continue
			}
			if _, dup := releasedAbsent[cand.wantHash]; dup {
				continue
			}
			releasedAbsent[cand.wantHash] = struct{}{}
			deps.SubscribeChain.ReleaseLeasesByHash(cand.wantHash)
		}
	}
	return deletedTotal
}

func isTorrentFileWanted(f downloader.TorrentFile) bool {
	return f.Wanted || f.Priority > 0
}

func hasAnyWantedTorrentFile(files []downloader.TorrentFile) bool {
	for _, f := range files {
		if isTorrentFileWanted(f) {
			return true
		}
	}
	return false
}

// CleanupMovedDirsWithRetry 在删除关联种子后，按受信任根边界执行空目录回收；
// 若目标目录仍存在（如 qB 异步 unlink 杂项尚未落盘），最多执行 2 次短间隔重试（总计 <= 160ms）。
func CleanupMovedDirsWithRetry(ctx context.Context, cleanupDirs, boundaries []string, proj domain.PathProjector) {
	cleanupMovedDirsWithRetry(ctx, cleanupDirs, boundaries, proj)
}

func cleanupMovedDirsWithRetry(ctx context.Context, cleanupDirs, boundaries []string, proj domain.PathProjector) {
	if len(cleanupDirs) == 0 || len(boundaries) == 0 {
		return
	}
	uniqBounds := make([]string, 0, len(boundaries))
	seenBound := make(map[string]struct{}, len(boundaries))
	for _, b := range boundaries {
		cleanB := filepath.Clean(strings.TrimSpace(b))
		if cleanB == "" || cleanB == "." || cleanB == "/" {
			continue
		}
		if _, dup := seenBound[cleanB]; dup {
			continue
		}
		seenBound[cleanB] = struct{}{}
		uniqBounds = append(uniqBounds, cleanB)
	}
	if len(uniqBounds) == 0 {
		return
	}
	uniqDirs := make([]string, 0, len(cleanupDirs))
	seenDir := make(map[string]struct{}, len(cleanupDirs))
	for _, d := range cleanupDirs {
		cleanD := filepath.Clean(strings.TrimSpace(d))
		if cleanD == "" || cleanD == "." || cleanD == "/" {
			continue
		}
		if _, dup := seenDir[cleanD]; dup {
			continue
		}
		seenDir[cleanD] = struct{}{}
		uniqDirs = append(uniqDirs, cleanD)
	}
	if len(uniqDirs) == 0 {
		return
	}

	runPass := func() bool {
		anyStillUnderBoundary := false
		for _, sr := range uniqBounds {
			for _, dir := range uniqDirs {
				CleanupMovedEmptySourceParents(dir, sr, proj)
				if isStrictSubPath(dir, sr) {
					if st, err := os.Stat(dir); err == nil && st.IsDir() {
						anyStillUnderBoundary = true
					}
				}
			}
		}
		return anyStillUnderBoundary
	}

	if !runPass() {
		return
	}
	for attempt := 0; attempt < 2; attempt++ {
		timer := time.NewTimer(80 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if !runPass() {
			return
		}
	}
}

func collectTrustedCleanupBoundaries(mgr *downloader.MultiManager, dlName string, sourceRoots []string) []string {
	out := make([]string, 0, len(sourceRoots)+1)
	seen := make(map[string]struct{}, len(sourceRoots)+1)
	add := func(raw string) {
		c := filepath.Clean(strings.TrimSpace(raw))
		if c == "" || !filepath.IsAbs(c) || c == "/" || c == "." {
			return
		}
		if _, dup := seen[c]; dup {
			return
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	for _, sr := range sourceRoots {
		add(sr)
	}
	if mgr != nil && strings.TrimSpace(dlName) != "" {
		if cfg, ok := mgr.GetConfig(dlName); ok {
			add(cfg.DownloadRoot)
		}
	}
	return out
}

func isUnderAnyBoundary(candidate string, boundaries []string) bool {
	for _, b := range boundaries {
		if isStrictSubPath(candidate, b) {
			return true
		}
	}
	return false
}

func collectMappedTorrentSaveRoots(mgr *downloader.MultiManager, dlName string, items ...downloader.TorrentItem) []string {
	var raw []string
	for _, item := range items {
		if sp := strings.TrimSpace(item.MappedSavePath); sp != "" {
			raw = append(raw, sp)
		}
		if sp := strings.TrimSpace(item.SavePath); sp != "" {
			if mgr != nil {
				if mapped := strings.TrimSpace(mgr.MapToLocal(dlName, sp)); mapped != "" {
					raw = append(raw, mapped)
				}
			}
			raw = append(raw, sp)
		}
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, p := range raw {
		c := filepath.Clean(strings.TrimSpace(p))
		if c == "" || c == "." || c == "/" {
			continue
		}
		if _, ok := seen[c]; ok {
			continue
		}
		seen[c] = struct{}{}
		out = append(out, c)
	}
	return out
}

func filterAccessibleLocalDirs(roots []string) []string {
	out := make([]string, 0, len(roots))
	for _, r := range roots {
		if st, err := os.Stat(r); err == nil && st.IsDir() {
			out = append(out, r)
		}
	}
	return out
}

func normalizeCleanupSlashPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	c := filepath.ToSlash(filepath.Clean(trimmed))
	if c == "" || c == "." || c == "/" {
		return ""
	}
	return strings.TrimRight(c, "/")
}

// collectMappedTorrentContentAnchors 收集种子经本地路径映射后的物理内容锚点；
// 明确排除 content_path == save_path（qB 不建子目录布局），防止将共享下载根目录误判为同路径辅种。
func collectMappedTorrentContentAnchors(mgr *downloader.MultiManager, dlName string, tor downloader.TorrentItem) (anchors []string, flatSavePaths []string) {
	saveSet := make(map[string]struct{}, 4)
	addSave := func(p string) {
		if n := normalizeCleanupSlashPath(p); n != "" {
			saveSet[n] = struct{}{}
		}
	}
	addSave(tor.MappedSavePath)
	addSave(tor.SavePath)
	if mgr != nil && strings.TrimSpace(tor.SavePath) != "" {
		addSave(mgr.MapToLocal(dlName, tor.SavePath))
	}

	rawContents := make([]string, 0, 4)
	if cp := strings.TrimSpace(tor.MappedContentPath); cp != "" {
		rawContents = append(rawContents, cp)
	}
	if cp := strings.TrimSpace(tor.ContentPath); cp != "" {
		if mgr != nil {
			rawContents = append(rawContents, mgr.MapToLocal(dlName, cp))
		}
		rawContents = append(rawContents, cp)
	}
	if len(rawContents) == 0 {
		if name := strings.TrimSpace(tor.Name); name != "" {
			for sp := range saveSet {
				rawContents = append(rawContents, filepath.Join(filepath.FromSlash(sp), name))
			}
		}
	}

	seenAnchor := make(map[string]struct{}, len(rawContents))
	seenFlat := make(map[string]struct{}, len(saveSet))
	for _, p := range rawContents {
		n := normalizeCleanupSlashPath(p)
		if n == "" {
			continue
		}
		if _, isSave := saveSet[n]; isSave {
			if _, ok := seenFlat[n]; !ok {
				seenFlat[n] = struct{}{}
				flatSavePaths = append(flatSavePaths, n)
			}
			continue
		}
		if _, ok := seenAnchor[n]; ok {
			continue
		}
		seenAnchor[n] = struct{}{}
		anchors = append(anchors, n)
	}
	return anchors, flatSavePaths
}

func buildMappedTorrentExactFileSet(saveRoots []string, files []downloader.TorrentFile) map[string]struct{} {
	if len(saveRoots) == 0 || len(files) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(files)*len(saveRoots))
	for _, f := range files {
		fname := strings.TrimSpace(f.Name)
		if fname == "" {
			continue
		}
		for _, root := range saveRoots {
			if n := normalizeCleanupSlashPath(filepath.Join(root, fname)); n != "" {
				out[n] = struct{}{}
			}
		}
	}
	return out
}

func anchorPathsOverlap(aList, bList []string) bool {
	for _, a := range aList {
		for _, b := range bList {
			if a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") {
				return true
			}
		}
	}
	return false
}

func anchorUnderFlatSaves(anchors, flatSaves []string) bool {
	for _, a := range anchors {
		for _, fs := range flatSaves {
			if a == fs || strings.HasPrefix(a, fs+"/") {
				return true
			}
		}
	}
	return false
}

func detectCrossSeedingPeer(
	ctx context.Context,
	mgr *downloader.MultiManager,
	snapshot *MoveCleanupSnapshot,
	selfDL, selfTargetHash, selfRawHash string,
	selfAnchors, selfFlatSaves []string,
	selfExactFiles map[string]struct{},
) (bool, string, downloader.TorrentItem, error) {
	for _, otherDL := range mgr.ListNames() {
		otherTors, lerr := snapshot.ListTorrents(ctx, mgr, otherDL)
		if lerr != nil {
			return false, otherDL, downloader.TorrentItem{}, lerr
		}
		var otherDrv downloader.Downloader
		for _, otherTor := range otherTors {
			if otherDL == selfDL {
				if _, ok := downloader.MatchTorrentByHash(otherTor, selfTargetHash); ok {
					continue
				}
				if _, ok := downloader.MatchTorrentByHash(otherTor, selfRawHash); ok {
					continue
				}
			}
			otherAnchors, otherFlatSaves := collectMappedTorrentContentAnchors(mgr, otherDL, otherTor)
			if anchorPathsOverlap(selfAnchors, otherAnchors) {
				return true, otherDL, otherTor, nil
			}
			needExactCheck := (len(selfFlatSaves) > 0 && (anchorPathsOverlap(selfFlatSaves, otherFlatSaves) || anchorUnderFlatSaves(otherAnchors, selfFlatSaves))) ||
				(len(otherFlatSaves) > 0 && anchorUnderFlatSaves(selfAnchors, otherFlatSaves))
			if !needExactCheck {
				continue
			}
			if otherDrv == nil {
				var gerr error
				otherDrv, gerr = mgr.Get(otherDL)
				if gerr != nil || otherDrv == nil {
					return false, otherDL, otherTor, fmt.Errorf("无法获取下载器实例 %s 校验辅种文件", otherDL)
				}
			}
			otherFiles, ferr := otherDrv.GetTorrentFiles(ctx, otherTor.Hash)
			if ferr != nil {
				return false, otherDL, otherTor, ferr
			}
			otherRoots := collectMappedTorrentSaveRoots(mgr, otherDL, otherTor)
			otherExact := buildMappedTorrentExactFileSet(otherRoots, otherFiles)
			for fp := range otherExact {
				if _, hit := selfExactFiles[fp]; hit {
					return true, otherDL, otherTor, nil
				}
				for _, a := range selfAnchors {
					if fp == a || strings.HasPrefix(fp, a+"/") {
						return true, otherDL, otherTor, nil
					}
				}
			}
		}
	}
	return false, "", downloader.TorrentItem{}, nil
}
