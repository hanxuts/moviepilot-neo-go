package downloader

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"
)

// ErrTorrentOwnedByForeignInstance 表示下载器中已存在同 hash 种子，但其标签或保存路径归属于外部/其他实例，禁止接管或修改。
var ErrTorrentOwnedByForeignInstance = errors.New("下载器中已存在相同任务但归属/保存路径不属于当前实例，已跳过且未修改原任务标签")

// ExistingTorrentOwnershipInput 描述核验下载器中已存在种子归属所需的上下文。
type ExistingTorrentOwnershipInput struct {
	Existing         TorrentItem
	RequiredTags     []string      // 当前 Neo 实例配置的 TORRENT_TAG（来自 MultiManager.RequiredTags）
	ExpectedTags     []string      // 本次下单拟写入的标签集合（含 TORRENT_TAG 与附加标签）
	ExpectedSavePath string        // 本次下单目标保存路径（可为空）
	InstanceSavePath string        // 下载器实例默认保存路径（InstanceConfig.SavePath）
	DownloadRoot     string        // 下载器实例下载根目录（InstanceConfig.DownloadRoot）
	PathMappings     []PathMapping // 下载器路径映射表（InstanceConfig.PathMappings）
	KnownInHistory   bool          // Neo downloadhistory 中是否已有该种子记录
}

// ExistingTorrentOwnershipResult 描述已存在种子的归属裁决结果。
type ExistingTorrentOwnershipResult struct {
	Owned           bool
	Reason          string
	HasOwnTag       bool
	HasForeignMPTag bool
	PathMatched     bool
	PathMismatched  bool
}

// CheckExistingTorrentOwnership 综合下载历史、实例标签与保存路径（兼容 PathMappings 正反向映射）判定已存在种子是否属于当前 Neo 实例。
// Fail-Closed 防串扰：外部/其他 MP 实例的任务返回 Owned=false，严禁追加 TORRENT_TAG、移除「已整理」、改文件优先级或补建在途租约。
func CheckExistingTorrentOwnership(in ExistingTorrentOwnershipInput) ExistingTorrentOwnershipResult {
	res := ExistingTorrentOwnershipResult{}

	ownTags := NormalizeTags(in.RequiredTags)
	if len(ownTags) == 0 {
		ownTags = NormalizeTags(in.ExpectedTags)
	}
	usesCustomTag := len(ownTags) > 0 && !containsTagFold(ownTags, DefaultTorrentTag)
	if len(ownTags) > 0 {
		res.HasOwnTag = HasAllTags(in.Existing.Tags, ownTags)
	}
	if usesCustomTag && !res.HasOwnTag && containsTagFold(in.Existing.Tags, DefaultTorrentTag) {
		res.HasForeignMPTag = true
	}

	existingPaths := collectOwnershipPathVariants(in.PathMappings, in.Existing.SavePath, in.Existing.MappedSavePath)
	expectedPaths := collectOwnershipPathVariants(in.PathMappings, in.ExpectedSavePath)
	instancePaths := collectOwnershipPathVariants(in.PathMappings, in.InstanceSavePath, in.DownloadRoot)

	if len(existingPaths) > 0 {
		switch {
		case len(expectedPaths) > 0:
			if pathsMatchAnyRoot(existingPaths, expectedPaths) {
				res.PathMatched = true
			} else if res.HasOwnTag && usesCustomTag && len(instancePaths) > 0 && pathsMatchAnyRoot(existingPaths, instancePaths) {
				// 明确携带当前实例自定义 TORRENT_TAG 且落在当前实例配置的 SavePath/DownloadRoot 内，允许跨分类子目录接管
				res.PathMatched = true
			} else {
				res.PathMismatched = true
			}
		case len(instancePaths) > 0:
			if pathsMatchAnyRoot(existingPaths, instancePaths) {
				res.PathMatched = true
			} else {
				res.PathMismatched = true
			}
		}
	}

	// 1. Neo 自身 downloadhistory 已有记录 -> 明确属于当前实例
	if in.KnownInHistory {
		res.Owned = true
		res.Reason = "已命中当前实例下载历史记录"
		return res
	}
	// 2. 当前实例配置了非默认 TORRENT_TAG，但已有种子带默认 MOVIEPILOT 标签且不含当前实例标签 -> 明确属于外部 MP 实例
	if res.HasForeignMPTag && !res.HasOwnTag {
		res.Owned = false
		res.Reason = fmt.Sprintf("已有种子带有外部实例标签 %s 且不含当前实例标签 %s", DefaultTorrentTag, strings.Join(ownTags, ","))
		return res
	}
	// 3. 已有种子带有当前实例标签且保存路径无冲突 -> 属于当前实例
	if res.HasOwnTag && !res.PathMismatched {
		res.Owned = true
		res.Reason = "已有种子带有当前实例标签且保存路径兼容"
		return res
	}
	// 4. 已有种子保存路径明确落在当前实例目标路径之外 -> 明确属于外部任务
	if res.PathMismatched {
		res.Owned = false
		res.Reason = fmt.Sprintf("已有种子保存路径 %q 不属于当前实例目标路径", strings.TrimSpace(in.Existing.SavePath))
		return res
	}
	// 5. 无外部冲突标签，且路径匹配目标目录或未配置路径约束 -> 向后兼容允许接管
	res.Owned = true
	res.Reason = "已有种子无外部归属冲突"
	return res
}

// CheckExistingTorrentOwnershipForInstance 结合 MultiManager 的 RequiredTags 与实例路径配置核验已存在种子归属。
func (m *MultiManager) CheckExistingTorrentOwnershipForInstance(
	instanceName string,
	existing TorrentItem,
	expectedTags []string,
	expectedSavePath string,
	knownInHistory bool,
) ExistingTorrentOwnershipResult {
	var cfg InstanceConfig
	if m != nil {
		cfg, _ = m.GetConfig(instanceName)
	}
	return CheckExistingTorrentOwnership(ExistingTorrentOwnershipInput{
		Existing:         existing,
		RequiredTags:     m.RequiredTags(),
		ExpectedTags:     expectedTags,
		ExpectedSavePath: expectedSavePath,
		InstanceSavePath: cfg.SavePath,
		DownloadRoot:     cfg.DownloadRoot,
		PathMappings:     cfg.PathMappings,
		KnownInHistory:   knownInHistory,
	})
}

// ExpandTorrentHashCandidates 将一组原始 InfoHash 展开、规范化并去重（兼容 64 位 v2 及其 40 位截断索引）。
func ExpandTorrentHashCandidates(rawHashes []string) []string {
	if len(rawHashes) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(rawHashes)*2)
	out := make([]string, 0, len(rawHashes)*2)
	for _, raw := range rawHashes {
		for _, c := range TorrentHashCandidates(raw) {
			if _, ok := seen[c]; ok {
				continue
			}
			seen[c] = struct{}{}
			out = append(out, c)
		}
	}
	return out
}

// MatchExistingTorrentInItems 在已拉取的种子列表中查找严格匹配任一候选 InfoHash 的条目。
func MatchExistingTorrentInItems(items []TorrentItem, rawHashes []string) (TorrentItem, string, bool) {
	cands := ExpandTorrentHashCandidates(rawHashes)
	if len(items) == 0 || len(cands) == 0 {
		return TorrentItem{}, "", false
	}
	for _, item := range items {
		for _, cand := range cands {
			if matchedHash, ok := MatchTorrentByHash(item, cand); ok {
				return item, matchedHash, true
			}
		}
	}
	return TorrentItem{}, "", false
}

// FindExistingTorrentByHashes 按候选 InfoHash 列表（O(1) 哈希过滤）查询下载器中已存在的精确匹配种子。
// 当 fallbackFullScan 为 true 且首轮按 hashes 未命中时，回退一次全量 ListTorrents 以兼容 Hybrid v1-only 查询 v2-indexed 队列。
func FindExistingTorrentByHashes(ctx context.Context, drv Downloader, rawHashes []string, fallbackFullScan bool) (TorrentItem, string, bool, error) {
	cands := ExpandTorrentHashCandidates(rawHashes)
	if drv == nil || len(cands) == 0 {
		return TorrentItem{}, "", false, nil
	}
	items, err := drv.ListTorrents(ctx, ListFilter{Hashes: cands})
	if err != nil {
		return TorrentItem{}, "", false, err
	}
	if matched, hash, ok := MatchExistingTorrentInItems(items, cands); ok {
		return matched, hash, true, nil
	}
	if !fallbackFullScan {
		return TorrentItem{}, "", false, nil
	}
	allItems, err := drv.ListTorrents(ctx, ListFilter{})
	if err != nil {
		return TorrentItem{}, "", false, err
	}
	if matched, hash, ok := MatchExistingTorrentInItems(allItems, cands); ok {
		return matched, hash, true, nil
	}
	return TorrentItem{}, "", false, nil
}

func containsTagFold(tags []string, target string) bool {
	want := strings.ToLower(strings.TrimSpace(target))
	if want == "" {
		return false
	}
	for _, t := range tags {
		if strings.ToLower(strings.TrimSpace(t)) == want {
			return true
		}
	}
	return false
}

func normalizeOwnershipPath(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if s == "" {
		return ""
	}
	cleaned := strings.TrimRight(path.Clean(s), "/")
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return ""
	}
	return strings.ToLower(cleaned)
}

func collectOwnershipPathVariants(mappings []PathMapping, rawPaths ...string) []string {
	seen := make(map[string]struct{}, len(rawPaths)*3)
	out := make([]string, 0, len(rawPaths)*3)
	add := func(p string) {
		norm := normalizeOwnershipPath(p)
		if norm == "" {
			return
		}
		if _, ok := seen[norm]; ok {
			return
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	for _, raw := range rawPaths {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		add(trimmed)
		if len(mappings) > 0 {
			add(ApplyPathMappingsToLocal(trimmed, mappings))
			add(ApplyPathMappingsToRemote(trimmed, mappings))
		}
	}
	return out
}

func pathsMatchAnyRoot(existingPaths []string, targetRoots []string) bool {
	for _, ep := range existingPaths {
		for _, root := range targetRoots {
			if ep == root || strings.HasPrefix(ep, root+"/") {
				return true
			}
		}
	}
	return false
}
