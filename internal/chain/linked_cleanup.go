package chain

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

const maxCleanupParentDepth = 8

var (
	// mediaLibraryImageExts 媒体库刮削图片扩展名白名单。
	mediaLibraryImageExts = map[string]bool{
		".jpg":  true,
		".jpeg": true,
		".png":  true,
		".webp": true,
	}

	// sidecarHyphenAssetNames 同 stem 连字符刮削资产后缀白名单（不含扩展名）。
	sidecarHyphenAssetNames = map[string]bool{
		"thumb":     true,
		"poster":    true,
		"fanart":    true,
		"backdrop":  true,
		"clearlogo": true,
		"logo":      true,
		"landscape": true,
		"disc":      true,
		"discart":   true,
		"banner":    true,
		"clearart":  true,
		"keyart":    true,
	}

	// sharedDirArtworkNames 共享目录级刮削图片基础名（单集 sidecar 匹配时严禁误伤，留给孤立目录阶段统一回收）。
	sharedDirArtworkNames = map[string]bool{
		"poster":    true,
		"folder":    true,
		"cover":     true,
		"fanart":    true,
		"backdrop":  true,
		"clearlogo": true,
		"logo":      true,
		"landscape": true,
		"thumb":     true,
		"banner":    true,
		"disc":      true,
		"discart":   true,
		"clearart":  true,
		"keyart":    true,
	}

	// reOrphanArtworkStem 匹配目录级或遗留单集级刮削图片基础名（不含扩展名）。
	reOrphanArtworkStem = regexp.MustCompile(`(?i)^(?:(?:poster|folder|cover|fanart|backdrop|clearlogo|logo|landscape|thumb|banner|disc|discart|clearart|keyart)\d*|season[a-z0-9_\-]*-(?:poster|fanart|banner|thumb|landscape)|.+-(?:thumb|poster|fanart|backdrop\d*|clearlogo|logo|landscape|disc|discart|banner|clearart))$`)

	// reHyphenBackdropAsset 匹配连字符后带可选编号的 backdrop 资产，例如 -backdrop1.jpg。
	reHyphenBackdropAsset = regexp.MustCompile(`(?i)^backdrop\d*$`)

	// harmlessSourceJunkExts 源下载侧无害 PT 发布/校验/宣传杂项扩展名白名单。
	harmlessSourceJunkExts = map[string]bool{
		".nfo":     true,
		".txt":     true,
		".url":     true,
		".html":    true,
		".htm":     true,
		".sfv":     true,
		".md5":     true,
		".sha1":    true,
		".nzb":     true,
		".torrent": true,
		".jpg":     true,
		".jpeg":    true,
		".png":     true,
		".gif":     true,
		".webp":    true,
	}

	// harmlessSourceSubtitleExts 源下载侧确认零正片与零活跃种子占用时可一并清理的失主残留字幕扩展名。
	harmlessSourceSubtitleExts = map[string]bool{
		".srt": true,
		".ass": true,
		".ssa": true,
		".sub": true,
		".idx": true,
		".sup": true,
		".vtt": true,
	}

	// extraMediaVideoExts 补充保护常见视频容器扩展名，防止媒体库/源侧清理误删存活正片。
	extraMediaVideoExts = map[string]bool{
		".webm": true,
		".vob":  true,
		".m4v":  true,
		".mpg":  true,
		".mpeg": true,
		".ogm":  true,
		".divx": true,
	}
)

// isAnyVideoExt 判断扩展名是否属于任意视频或光盘镜像文件。
func isAnyVideoExt(ext string) bool {
	low := strings.ToLower(strings.TrimSpace(ext))
	return IsSupportedLocalVideoExt(low) || extraMediaVideoExts[low]
}

// isPrimaryMediaExt 判断扩展名是否属于媒体库主文件（本地视频或 .strm）。
func isPrimaryMediaExt(ext string) bool {
	low := strings.ToLower(strings.TrimSpace(ext))
	return low == ".strm" || isAnyVideoExt(low)
}

// isSystemJunkFileName 判断文件名是否属于常见操作系统隐藏垃圾文件。
func isSystemJunkFileName(name string) bool {
	if strings.HasPrefix(name, "._") {
		return true
	}
	switch strings.ToLower(name) {
	case ".ds_store", "thumbs.db", "desktop.ini":
		return true
	default:
		return false
	}
}

// FindSiblingMediaSidecars 扫描与单个主媒体文件（本地视频或 .strm）同目录、严格同 stem 的伴生文件。
// 始终包含点分隔的字幕与外挂音轨（支持任意多语言/双语后缀如 .zh-cn.ass、.chs&eng.srt 及 .mka）；
// 当 includeScrapeAssets 为 true 时，额外包含刮削与探测伴生文件（.nfo、-thumb.*、-poster.*、-fanart.*、
// -backdrop.*、-clearlogo.*、-landscape.*、-disc.*、-banner.*、-mediainfo.json、-*.bif、.tbn 等）。
// 严格排除属于同目录其他更长主文件（otherPrimaryStems）的伴生文件，且绝不误伤共享目录级图片（poster.jpg 等）。
func FindSiblingMediaSidecars(primaryPath string, includeScrapeAssets bool) []string {
	return findSiblingMediaSidecarsWithExtra(primaryPath, true, includeScrapeAssets)
}

// FindSiblingScrapeAssets 仅扫描同目录、严格同 stem 的刮削与探测伴生文件（不含外挂字幕与音轨）。
// 适用于 Emby auto_strm 等要求保护外挂字幕但清理单集刮削残留的场景。
func FindSiblingScrapeAssets(primaryPath string) []string {
	return findSiblingMediaSidecarsWithExtra(primaryPath, false, true)
}

func findSiblingMediaSidecarsWithExtra(
	primaryPath string,
	includeSubtitles bool,
	includeScrapeAssets bool,
	extraOtherPrimaryPaths ...string,
) []string {
	if !includeSubtitles && !includeScrapeAssets {
		return nil
	}
	cleanPrimary := filepath.Clean(strings.TrimSpace(primaryPath))
	if !filepath.IsAbs(cleanPrimary) || cleanPrimary == "/" || cleanPrimary == "." {
		return nil
	}
	base := filepath.Base(cleanPrimary)
	ext := filepath.Ext(base)
	if !isPrimaryMediaExt(ext) {
		return nil
	}
	primaryStem := strings.TrimSuffix(base, ext)
	if primaryStem == "" {
		return nil
	}
	dir := filepath.Dir(cleanPrimary)
	if dir == "" || dir == "/" || dir == "." {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return nil
	}

	// 收集同目录其他存活主文件（视频 / .strm）的 stem，防止当前 stem 是更长主文件名的前缀时误删对方伴生
	var otherPrimaryStems []string
	seenOther := make(map[string]struct{}, 4)
	addOtherStem := func(st string) {
		if st == "" || strings.EqualFold(st, primaryStem) {
			return
		}
		key := strings.ToLower(st)
		if _, dup := seenOther[key]; dup {
			return
		}
		seenOther[key] = struct{}{}
		otherPrimaryStems = append(otherPrimaryStems, st)
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.EqualFold(name, base) || strings.HasPrefix(name, ".") {
			continue
		}
		entExt := filepath.Ext(name)
		if isPrimaryMediaExt(entExt) {
			addOtherStem(strings.TrimSuffix(name, entExt))
		}
	}
	for _, extra := range extraOtherPrimaryPaths {
		trimmed := strings.TrimSpace(extra)
		if trimmed == "" {
			continue
		}
		cleanExtra := filepath.Clean(trimmed)
		if !sameLocalPathString(filepath.Dir(cleanExtra), dir) {
			continue
		}
		extraBase := filepath.Base(cleanExtra)
		if strings.EqualFold(extraBase, base) {
			continue
		}
		extraExt := filepath.Ext(extraBase)
		if isPrimaryMediaExt(extraExt) {
			addOtherStem(strings.TrimSuffix(extraBase, extraExt))
		}
	}

	var matched []string
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.HasPrefix(name, ".") || strings.EqualFold(name, base) {
			continue
		}
		// 跳过任何主视频或 .strm 文件自身
		if isPrimaryMediaExt(filepath.Ext(name)) {
			continue
		}
		if !matchesSidecarForStem(name, primaryStem, includeSubtitles, includeScrapeAssets) {
			continue
		}
		belongsToOther := false
		for _, otherStem := range otherPrimaryStems {
			if len(otherStem) > len(primaryStem) && belongsToLongerStem(name, otherStem) {
				belongsToOther = true
				break
			}
		}
		if belongsToOther {
			continue
		}
		matched = append(matched, filepath.Join(dir, name))
	}
	sort.Strings(matched)
	return matched
}

func belongsToLongerStem(fileName, otherStem string) bool {
	if len(fileName) <= len(otherStem) {
		return false
	}
	if !strings.EqualFold(fileName[:len(otherStem)], otherStem) {
		return false
	}
	next := fileName[len(otherStem)]
	return next == '.' || next == '-'
}

func matchesSidecarForStem(fileName, stem string, includeSubtitles, includeScrapeAssets bool) bool {
	if len(fileName) <= len(stem) {
		return false
	}
	if !strings.EqualFold(fileName[:len(stem)], stem) {
		return false
	}
	rest := fileName[len(stem):]
	lowRest := strings.ToLower(rest)

	// 1. 字幕与外挂音轨（点分隔，支持任意多语言/双语后缀）
	if includeSubtitles && strings.HasPrefix(rest, ".") {
		if IsSupportedLocalCompanionExt(filepath.Ext(fileName)) {
			return true
		}
	}

	if !includeScrapeAssets {
		return false
	}

	// 2. 点分隔刮削与探测伴生文件
	if strings.HasPrefix(lowRest, ".") {
		switch lowRest {
		case ".nfo", ".tbn", ".bif", ".mediainfo.json":
			return true
		}
		// 单视频独立同名图（<stem>.jpg/.jpeg/.png/.webp），避开共享目录图片名（如 poster.jpg/fanart.jpg）
		if mediaLibraryImageExts[lowRest] {
			if !sharedDirArtworkNames[strings.ToLower(stem)] {
				return true
			}
		}
		return false
	}

	// 3. 连字符分隔刮削与探测伴生文件
	if strings.HasPrefix(lowRest, "-") {
		tail := lowRest[1:]
		if tail == "mediainfo.json" {
			return true
		}
		if strings.HasSuffix(tail, ".bif") && len(tail) > len(".bif") {
			return true
		}
		tailExt := filepath.Ext(tail)
		if mediaLibraryImageExts[tailExt] {
			assetKey := strings.TrimSuffix(tail, tailExt)
			if sidecarHyphenAssetNames[assetKey] || reHyphenBackdropAsset.MatchString(assetKey) {
				return true
			}
		}
	}

	return false
}

// isOrphanLibraryAssetFile 判断文件名是否属于媒体库零存活正片时可清理的孤立元数据/系统垃圾白名单。
// 注意：不包含外挂字幕（.ass/.srt 等），以避免误伤 auto_strm 保护字幕或用户独立字幕文件。
func isOrphanLibraryAssetFile(name string) bool {
	if isSystemJunkFileName(name) {
		return true
	}
	low := strings.ToLower(strings.TrimSpace(name))
	if low == "" {
		return false
	}
	if strings.HasSuffix(low, ".nfo") ||
		strings.HasSuffix(low, "-mediainfo.json") ||
		strings.HasSuffix(low, ".mediainfo.json") ||
		strings.HasSuffix(low, ".bif") ||
		strings.HasSuffix(low, ".tbn") {
		return true
	}
	ext := filepath.Ext(low)
	if mediaLibraryImageExts[ext] || ext == ".gif" {
		stem := strings.TrimSuffix(low, ext)
		return reOrphanArtworkStem.MatchString(stem)
	}
	return false
}

// sanitizeAllowedCleanupRoots 清洗并去重合法绝对根目录列表（拒绝根 "/"、相对路径与 ".." 穿越）。
func sanitizeAllowedCleanupRoots(roots []string) []string {
	out := make([]string, 0, len(roots))
	seen := make(map[string]struct{}, len(roots))
	for _, raw := range roots {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || domain.HasDotDotSegment(trimmed) {
			continue
		}
		clean := filepath.Clean(trimmed)
		if !filepath.IsAbs(clean) || clean == "/" || clean == "." {
			continue
		}
		key := strings.ToLower(filepath.ToSlash(clean))
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, clean)
	}
	return out
}

// defaultProtectedLibraryTypeDirs 与 PR #185（internal/strm/writer.go、routes_transfer_download.go）保持一致，
// 定义媒体库/STRM 根下严禁在空目录回收时被连带删除的共享一级类型目录名。
var defaultProtectedLibraryTypeDirs = []string{
	"电影",
	"电视剧",
	"动漫",
	"纪录片",
	"综艺",
	"儿童",
	"其他",
	"Movies",
	"Movie",
	"TV",
	"Shows",
	"Series",
	"Anime",
	"Documentaries",
	"Variety",
}

// defaultProtectedLibraryPartitions 对齐标准子库分区目录，确保洗版/重整删空最后一部影片时绝不连带删掉共享分类目录。
var defaultProtectedLibraryPartitions = []string{
	"电影/华语电影",
	"电影/外语电影",
	"电影/动画电影",
	"电影/4K原盘",
	"电视剧/国产剧",
	"电视剧/欧美剧",
	"电视剧/日韩剧",
	"电视剧/动漫番剧",
	"电视剧/国漫",
	"电视剧/日番",
	"电视剧/纪录片",
	"电视剧/综艺",
	"电视剧/儿童",
	"电视剧/未分类",
	"纪录片",
	"综艺",
	"儿童",
	"其他",
}

func isSeasonDirSegment(seg string) bool {
	low := strings.ToLower(strings.TrimSpace(seg))
	if low == "" {
		return false
	}
	return strings.HasPrefix(low, "season ") || strings.HasPrefix(low, "season_") ||
		(strings.HasPrefix(low, "season") && len(low) > len("season") && low[len("season")] >= '0' && low[len("season")] <= '9') ||
		low == "specials" || low == "sps"
}

// collectEffectiveLocalCleanupRoots 汇总默认本地库根、投影根与非云盘自定义 DestRoot 作为受控本地清理根集合。
func collectEffectiveLocalCleanupRoots(defaultLocalRoot, projLocalRoot, destStorage, destRoot string) []string {
	candidates := []string{defaultLocalRoot, projLocalRoot}
	if !isCloudStorageName(destStorage) && strings.TrimSpace(destRoot) != "" {
		candidates = append(candidates, destRoot)
	}
	return sanitizeAllowedCleanupRoots(candidates)
}

// expandProtectedLibraryCleanupRoots 在基础媒体库/STRM 根目录之上，补充受保护的一级类型目录、
// 标准二级分类目录与来自媒体元数据/路径结构的自定义二级分类目录边界，防止洗版替旧或空目录回收误删共享分类目录。
func expandProtectedLibraryCleanupRoots(baseRoots []string, targetPaths []string, extraCategories []string) []string {
	cleanBase := sanitizeAllowedCleanupRoots(baseRoots)
	if len(cleanBase) == 0 {
		return nil
	}
	typeSet := make(map[string]struct{}, len(defaultProtectedLibraryTypeDirs))
	for _, td := range defaultProtectedLibraryTypeDirs {
		typeSet[strings.ToLower(td)] = struct{}{}
	}
	catSet := make(map[string]struct{}, len(defaultProtectedLibraryPartitions)+len(extraCategories))
	var singleLevelCats []string
	addCat := func(raw string) {
		n := strings.TrimSpace(raw)
		if n == "" || strings.ContainsAny(n, `/\`) || n == "." || n == ".." {
			return
		}
		low := strings.ToLower(n)
		if _, dup := catSet[low]; dup {
			return
		}
		catSet[low] = struct{}{}
		singleLevelCats = append(singleLevelCats, n)
	}
	for _, part := range defaultProtectedLibraryPartitions {
		segs := strings.Split(strings.Trim(filepath.ToSlash(part), "/"), "/")
		if len(segs) == 2 {
			addCat(segs[1])
		}
	}
	for _, cat := range extraCategories {
		addCat(cat)
	}

	expanded := make([]string, 0, len(cleanBase)*(1+len(defaultProtectedLibraryTypeDirs)+len(defaultProtectedLibraryPartitions)))
	expanded = append(expanded, cleanBase...)
	for _, root := range cleanBase {
		for _, td := range defaultProtectedLibraryTypeDirs {
			typeDir := filepath.Join(root, td)
			expanded = append(expanded, typeDir)
			for _, cat := range singleLevelCats {
				expanded = append(expanded, filepath.Join(typeDir, cat))
			}
		}
		for _, part := range defaultProtectedLibraryPartitions {
			expanded = append(expanded, filepath.Join(root, filepath.FromSlash(part)))
		}
		for _, cat := range singleLevelCats {
			expanded = append(expanded, filepath.Join(root, cat))
		}
	}

	// 结合实际目标路径层级补充未登记在默认分类中的自定义二级分类目录（对齐 routes_transfer_download.go）：
	// - <root>/<类型>/<自定义分类>/<电影目录>/movie.mkv（dir 共 3 层且第 2 层非 Season）
	// - <root>/<类型>/<自定义分类>/<剧集目录>/<Season 1>/ep.mkv（dir 共 4 层以上）
	// 严格排除 <root>/<类型>/<剧集目录>/<Season 1>（避免把剧集目录本身误当成二级分类目录保护）。
	for _, tp := range targetPaths {
		trimmed := strings.TrimSpace(tp)
		if trimmed == "" || domain.HasDotDotSegment(trimmed) {
			continue
		}
		cleanTarget := filepath.Clean(trimmed)
		if !filepath.IsAbs(cleanTarget) {
			continue
		}
		targetDir := filepath.Dir(cleanTarget)
		bestRoot := ""
		for _, root := range cleanBase {
			if domain.PathSameOrUnder(targetDir, root) && len(root) > len(bestRoot) {
				bestRoot = root
			}
		}
		if bestRoot == "" {
			continue
		}
		rel, rerr := filepath.Rel(bestRoot, targetDir)
		if rerr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			continue
		}
		segs := strings.Split(filepath.ToSlash(rel), "/")
		if len(segs) >= 3 {
			if _, okType := typeSet[strings.ToLower(segs[0])]; okType && !isSeasonDirSegment(segs[1]) {
				if !isSeasonDirSegment(segs[2]) || len(segs) >= 4 {
					expanded = append(expanded, filepath.Join(bestRoot, segs[0]))
					expanded = append(expanded, filepath.Join(bestRoot, segs[0], segs[1]))
				}
			}
		}
	}

	return sanitizeAllowedCleanupRoots(expanded)
}

// matchesAnyCleanupRoot 判断目标路径（含符号链接解析变体）是否等于任一根目录。
func matchesAnyCleanupRoot(target string, roots []string) bool {
	targetVariants := domain.NormalizePathVariants(target)
	if len(targetVariants) == 0 {
		return false
	}
	for _, root := range roots {
		for _, rv := range domain.NormalizePathVariants(root) {
			rNorm := strings.ToLower(filepath.ToSlash(filepath.Clean(rv)))
			for _, tv := range targetVariants {
				if strings.ToLower(filepath.ToSlash(filepath.Clean(tv))) == rNorm {
					return true
				}
			}
		}
	}
	return false
}

// isStrictlyUnderAnyCleanupRoot 校验 dir 必须严格位于至少一个 allowedRoot 的真子目录内，
// 不等于任何 allowedRoot 本身、不命中系统敏感路径、不发生符号链接逃逸。
func isStrictlyUnderAnyCleanupRoot(dir string, allowedRoots []string) (string, bool) {
	if len(allowedRoots) == 0 {
		return "", false
	}
	valid, err := domain.ValidatePathStrictlyUnderRoots(dir, allowedRoots...)
	if err != nil {
		return "", false
	}
	parts := strings.Split(strings.Trim(filepath.ToSlash(valid), "/"), "/")
	if len(parts) < 2 {
		return "", false
	}
	if matchesAnyCleanupRoot(valid, allowedRoots) {
		return "", false
	}
	if domain.IsBlockedSensitivePath(valid, domain.PathGuardOptions{AllowedSubtrees: allowedRoots}) {
		return "", false
	}
	return valid, true
}

// CleanupOrphanLibraryParents 在媒体库侧删除正片/原盘后，沿父目录链向上安全回收孤立刮削元数据与空目录。
// Fail-Closed 安全边界：
// 1. 严格校验每一层目录位于 allowedRoots 真子目录内，绝不触碰根目录本身、敏感路径或符号链接；
// 2. 递归扫描整棵子树：只要仍存在任意 1 个正片视频、.strm 或 BDMV/VIDEO_TS 原盘，立即终止并保留共享元数据；
// 3. 仅当整棵子树零存活正片且全部剩余文件均命中孤立元数据/系统垃圾白名单时，才逐个清理并回收空目录；
// 4. 遇到任意不在白名单内的未知文件（如 .zip/.pdf/.flac），立即 Fail-Closed 停止不删。
// 返回从深到浅已成功移除的目录列表。
func CleanupOrphanLibraryParents(startDir string, allowedRoots []string) []string {
	trimmedStart := strings.TrimSpace(startDir)
	if trimmedStart == "" || domain.HasDotDotSegment(trimmedStart) {
		return nil
	}
	cleanRoots := sanitizeAllowedCleanupRoots(allowedRoots)
	if len(cleanRoots) == 0 {
		return nil
	}
	cur := filepath.Clean(trimmedStart)
	if !filepath.IsAbs(cur) || cur == "/" || cur == "." {
		return nil
	}

	var removedDirs []string
	for depth := 0; depth < maxCleanupParentDepth; depth++ {
		validCur, ok := isStrictlyUnderAnyCleanupRoot(cur, cleanRoots)
		if !ok {
			break
		}
		fi, lerr := os.Lstat(validCur)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				parent := filepath.Dir(validCur)
				if parent == validCur {
					break
				}
				cur = parent
				continue
			}
			break
		}
		if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			break
		}

		filesToRemove, subDirs, cleanable := inspectOrphanLibrarySubtree(validCur)
		if !cleanable {
			break
		}
		failed := false
		for _, fp := range filesToRemove {
			if err := os.Remove(fp); err != nil && !os.IsNotExist(err) {
				failed = true
				break
			}
		}
		if failed {
			break
		}
		sort.Slice(subDirs, func(i, j int) bool {
			return len(subDirs[i]) > len(subDirs[j])
		})
		for _, sd := range subDirs {
			if err := os.Remove(sd); err != nil && !os.IsNotExist(err) {
				failed = true
				break
			}
		}
		if failed {
			break
		}
		if err := os.Remove(validCur); err != nil {
			break
		}
		removedDirs = append(removedDirs, validCur)

		parent := filepath.Dir(validCur)
		if parent == validCur {
			break
		}
		cur = parent
	}
	return removedDirs
}

func inspectOrphanLibrarySubtree(root string) (files []string, subDirs []string, cleanable bool) {
	canClean := true
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			canClean = false
			return filepath.SkipAll
		}
		if d.Type()&os.ModeSymlink != 0 {
			canClean = false
			return filepath.SkipAll
		}
		if d.IsDir() {
			if p == root {
				return nil
			}
			lowName := strings.ToLower(strings.TrimSpace(d.Name()))
			if lowName == "bdmv" || lowName == "video_ts" || IsLocalBlurayDir(p) {
				canClean = false
				return filepath.SkipAll
			}
			subDirs = append(subDirs, p)
			return nil
		}
		name := d.Name()
		if isPrimaryMediaExt(filepath.Ext(name)) {
			canClean = false
			return filepath.SkipAll
		}
		if !isOrphanLibraryAssetFile(name) {
			canClean = false
			return filepath.SkipAll
		}
		files = append(files, p)
		return nil
	})
	if err != nil || !canClean {
		return nil, nil, false
	}
	return files, subDirs, true
}

// isHarmlessSourceFile 判断源下载侧文件是否属于无害 PT 杂项、系统垃圾、失主字幕或可忽略噪音视频。
// 返回 (isHarmless, isSubtitle)。
func isHarmlessSourceFile(relSlash, baseName string) (bool, bool) {
	if isSystemJunkFileName(baseName) {
		return true, false
	}
	ext := strings.ToLower(filepath.Ext(baseName))
	if ext == ".strm" {
		return false, false
	}
	if isAnyVideoExt(ext) {
		// 仅允许被权威规则明确判定为噪音的视频（Sample/Trailer/Menu/NCOP/NCED/DVD 菜单 VOB），正片与原盘流绝不放行
		return IsIgnorableTorrentRemnantFile(relSlash), false
	}
	if harmlessSourceJunkExts[ext] {
		return true, false
	}
	if harmlessSourceSubtitleExts[ext] {
		return true, true
	}
	return false, false
}

// dirHasLiveFeatureVideo 判断指定目录子树是否仍存在存活正片视频或 BDMV 原盘。
func dirHasLiveFeatureVideo(dir string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			// 读取失败时保守视为存在存活内容
			found = true
			return filepath.SkipAll
		}
		if d.IsDir() {
			if p != dir && IsLocalBlurayDir(p) {
				found = true
				return filepath.SkipAll
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if !isAnyVideoExt(ext) {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			rel = d.Name()
		}
		if !IsIgnorableTorrentRemnantFile(filepath.ToSlash(rel)) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// directDirHasLiveFeatureVideo 判断单层目录（不递归，避免扫描整个下载根）是否存在存活正片视频。
func directDirHasLiveFeatureVideo(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return true
	}
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if isAnyVideoExt(ext) && !IsIgnorableTorrentRemnantFile(name) {
			return true
		}
	}
	return false
}

// CleanupHarmlessSourceDirParents 在源下载侧安全清理仅剩无害 PT 杂项的目录并向上回收空目录。
// 四重 Fail-Closed 硬护栏：
// 1. 根目录边界：严格校验位于 sourceRoots 真子目录内（支持 /downloads/<TorrentDir> 等 2 层路径，绝不删 sourceRoots 本身）；
// 2. 活跃种子占用：hasActiveTorrentInDir 返回 true（含查询异常 Fail-Closed）时立即停止；
// 3. 零正片与零未知文件：子树存在任意非噪音视频/原盘或不在无害白名单内的未知文件（如 .zip/.pdf）时立即停止；
// 4. 多集伴生字幕保护：当子树仅剩字幕子目录（如 Subs/）但父目录（仍在 sourceRoots 内）仍有存活正片时，拒绝提前删掉邻集字幕。
// 返回从深到浅已成功移除的目录列表。
func CleanupHarmlessSourceDirParents(
	startDir string,
	sourceRoots []string,
	hasActiveTorrentInDir func(dir string) bool,
) []string {
	trimmedStart := strings.TrimSpace(startDir)
	if trimmedStart == "" || domain.HasDotDotSegment(trimmedStart) {
		return nil
	}
	cleanRoots := sanitizeAllowedCleanupRoots(sourceRoots)
	if len(cleanRoots) == 0 {
		return nil
	}
	cur := filepath.Clean(trimmedStart)
	if !filepath.IsAbs(cur) || cur == "/" || cur == "." {
		return nil
	}

	var removedDirs []string
	for depth := 0; depth < maxCleanupParentDepth; depth++ {
		validCur, ok := isStrictlyUnderAnyCleanupRoot(cur, cleanRoots)
		if !ok {
			break
		}
		fi, lerr := os.Lstat(validCur)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				parent := filepath.Dir(validCur)
				if parent == validCur {
					break
				}
				cur = parent
				continue
			}
			break
		}
		if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			break
		}

		// 护栏 2：活跃种子/辅种占用检查（调用方查询异常时 Fail-Closed 返回 true）
		if hasActiveTorrentInDir != nil && hasActiveTorrentInDir(validCur) {
			break
		}

		// 护栏 3 & 4：全子树审计（零正片 + 零未知文件 + 全命中无害 PT 杂项白名单）
		filesToRemove, subDirs, hasSubtitles, cleanable := inspectHarmlessSourceSubtree(validCur)
		if !cleanable {
			break
		}
		// 防护多集文件夹未移完时提前清空 Subs/ 下邻集外挂字幕
		if hasSubtitles {
			parent := filepath.Dir(validCur)
			if _, parentUnderRoot := isStrictlyUnderAnyCleanupRoot(parent, cleanRoots); parentUnderRoot {
				if dirHasLiveFeatureVideo(parent) {
					break
				}
			} else if directDirHasLiveFeatureVideo(parent) {
				break
			}
		}

		failed := false
		for _, fp := range filesToRemove {
			if err := os.Remove(fp); err != nil && !os.IsNotExist(err) {
				failed = true
				break
			}
		}
		if failed {
			break
		}
		sort.Slice(subDirs, func(i, j int) bool {
			return len(subDirs[i]) > len(subDirs[j])
		})
		for _, sd := range subDirs {
			if err := os.Remove(sd); err != nil && !os.IsNotExist(err) {
				failed = true
				break
			}
		}
		if failed {
			break
		}
		if err := os.Remove(validCur); err != nil {
			break
		}
		removedDirs = append(removedDirs, validCur)

		parent := filepath.Dir(validCur)
		if parent == validCur {
			break
		}
		cur = parent
	}
	return removedDirs
}

func inspectHarmlessSourceSubtree(root string) (files []string, subDirs []string, hasSubtitles bool, cleanable bool) {
	canClean := true
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			canClean = false
			return filepath.SkipAll
		}
		if d.Type()&os.ModeSymlink != 0 {
			canClean = false
			return filepath.SkipAll
		}
		if d.IsDir() {
			if p == root {
				return nil
			}
			if IsLocalBlurayDir(p) {
				canClean = false
				return filepath.SkipAll
			}
			subDirs = append(subDirs, p)
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			canClean = false
			return filepath.SkipAll
		}
		ok, isSub := isHarmlessSourceFile(filepath.ToSlash(rel), d.Name())
		if !ok {
			canClean = false
			return filepath.SkipAll
		}
		if isSub {
			hasSubtitles = true
		}
		files = append(files, p)
		return nil
	})
	if err != nil || !canClean {
		return nil, nil, false, false
	}
	return files, subDirs, hasSubtitles, true
}

type activeTorrentDirEntry struct {
	dlName        string
	hash          string
	saveRoots     []string
	anchorNorms   []string
	flatSaveNorms []string

	filesOnce   sync.Once
	filesFailed bool
	exactFiles  []string
}

// CleanupStrictlyEmptyDirParents 在下载器离线降级等场景下，仅向上回收「0 文件、0 子目录」的纯空子目录，
// 绝不删除目录内任何文件（哪怕是 .txt/.nfo/.srt），严格受限于 allowedRoots 真子目录边界。
func CleanupStrictlyEmptyDirParents(startDir string, allowedRoots []string, isBlocked func(dir string) bool) []string {
	trimmedStart := strings.TrimSpace(startDir)
	if trimmedStart == "" || domain.HasDotDotSegment(trimmedStart) {
		return nil
	}
	cleanRoots := sanitizeAllowedCleanupRoots(allowedRoots)
	if len(cleanRoots) == 0 {
		return nil
	}
	cur := filepath.Clean(trimmedStart)
	if !filepath.IsAbs(cur) || cur == "/" || cur == "." {
		return nil
	}
	var removedDirs []string
	for depth := 0; depth < maxCleanupParentDepth; depth++ {
		validCur, ok := isStrictlyUnderAnyCleanupRoot(cur, cleanRoots)
		if !ok {
			break
		}
		if isBlocked != nil && isBlocked(validCur) {
			break
		}
		fi, lerr := os.Lstat(validCur)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				parent := filepath.Dir(validCur)
				if parent == validCur {
					break
				}
				cur = parent
				continue
			}
			break
		}
		if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			break
		}
		entries, rerr := os.ReadDir(validCur)
		if rerr != nil || len(entries) > 0 {
			break
		}
		if err := os.Remove(validCur); err != nil {
			break
		}
		removedDirs = append(removedDirs, validCur)
		parent := filepath.Dir(validCur)
		if parent == validCur {
			break
		}
		cur = parent
	}
	return removedDirs
}

// NewActiveTorrentDirGuard 构造跨下载器活跃种子目录占用守卫（Fail-Closed）。
// 首次调用时对全部已注册下载器做一次快照；若任意下载器列表查询或 flat 布局文件列表查询失败，
// 守卫立即 Fail-Closed 返回 true（保守认为目录仍有活跃占用，阻止清理）。
func NewActiveTorrentDirGuard(ctx context.Context, mgr *downloader.MultiManager) func(dir string) bool {
	guard, _ := NewActiveTorrentDirGuardWithStatus(ctx, mgr)
	return guard
}

// NewActiveTorrentDirGuardWithStatus 与 NewActiveTorrentDirGuard 语义一致，额外返回查询是否异常的状态函数，
// 便于调用方在下载器离线时严格 Fail-Closed 保护非空杂项的同时，仍可降级回收 0 文件的纯空子目录。
func NewActiveTorrentDirGuardWithStatus(ctx context.Context, mgr *downloader.MultiManager) (func(dir string) bool, func() bool) {
	return newActiveTorrentDirGuardWithLoader(ctx, mgr, nil)
}

// NewActiveTorrentDirGuardWithSnapshot 复用批次内已加载的 MoveCleanupSnapshot 构造跨下载器活跃种子目录守卫，
// 避免批量删种及空目录回收重试阶段重复触发全量 ListTorrents RPC 放大。
func NewActiveTorrentDirGuardWithSnapshot(ctx context.Context, mgr *downloader.MultiManager, snap *MoveCleanupSnapshot) func(dir string) bool {
	if snap == nil {
		return NewActiveTorrentDirGuard(ctx, mgr)
	}
	guard, _ := newActiveTorrentDirGuardWithLoader(ctx, mgr, func(callCtx context.Context, dlName string) ([]downloader.TorrentItem, error) {
		return snap.ListTorrents(callCtx, mgr, dlName)
	})
	return guard
}

func newActiveTorrentDirGuardWithLoader(
	ctx context.Context,
	mgr *downloader.MultiManager,
	listFn func(context.Context, string) ([]downloader.TorrentItem, error),
) (func(dir string) bool, func() bool) {
	if mgr == nil {
		return nil, func() bool { return false }
	}
	dlNames := mgr.ListNames()
	if len(dlNames) == 0 {
		return nil, func() bool { return false }
	}
	if listFn == nil {
		listFn = func(callCtx context.Context, dlName string) ([]downloader.TorrentItem, error) {
			return mgr.ListTorrents(callCtx, dlName, downloader.ListFilter{})
		}
	}

	var (
		initOnce   sync.Once
		scanFailed bool
		entries    []*activeTorrentDirEntry
	)

	normalizeVariants := func(raw string) []string {
		variants := domain.NormalizePathVariants(raw)
		if len(variants) == 0 {
			return nil
		}
		out := make([]string, 0, len(variants))
		seen := make(map[string]struct{}, len(variants))
		for _, v := range variants {
			n := strings.TrimRight(strings.ToLower(filepath.ToSlash(filepath.Clean(v))), "/")
			if n == "" || n == "." {
				continue
			}
			if _, dup := seen[n]; dup {
				continue
			}
			seen[n] = struct{}{}
			out = append(out, n)
		}
		return out
	}

	loadSnapshot := func() {
		for _, dlName := range dlNames {
			tors, lerr := listFn(ctx, dlName)
			if lerr != nil {
				scanFailed = true
				return
			}
			for _, tor := range tors {
				entry := &activeTorrentDirEntry{
					dlName: dlName,
					hash:   strings.TrimSpace(tor.Hash),
				}
				saveSet := make(map[string]struct{}, 4)
				seenSaveRaw := make(map[string]struct{}, 4)
				addSave := func(raw string) {
					trimmed := strings.TrimSpace(raw)
					if trimmed == "" {
						return
					}
					clean := filepath.Clean(trimmed)
					if clean == "" || clean == "." || clean == "/" {
						return
					}
					if _, dup := seenSaveRaw[clean]; !dup {
						seenSaveRaw[clean] = struct{}{}
						entry.saveRoots = append(entry.saveRoots, clean)
					}
					for _, n := range normalizeVariants(clean) {
						saveSet[n] = struct{}{}
					}
				}
				addSave(tor.MappedSavePath)
				if sp := strings.TrimSpace(tor.SavePath); sp != "" {
					if mapped := strings.TrimSpace(mgr.MapToLocal(dlName, sp)); mapped != "" {
						addSave(mapped)
					}
					addSave(sp)
				}

				rawContents := make([]string, 0, 4)
				if cp := strings.TrimSpace(tor.MappedContentPath); cp != "" {
					rawContents = append(rawContents, cp)
				}
				if cp := strings.TrimSpace(tor.ContentPath); cp != "" {
					if mapped := strings.TrimSpace(mgr.MapToLocal(dlName, cp)); mapped != "" {
						rawContents = append(rawContents, mapped)
					}
					rawContents = append(rawContents, cp)
				}
				if len(rawContents) == 0 && strings.TrimSpace(tor.Name) != "" {
					for _, sr := range entry.saveRoots {
						rawContents = append(rawContents, filepath.Join(sr, tor.Name))
					}
				}

				seenAnchor := make(map[string]struct{}, 4)
				seenFlat := make(map[string]struct{}, 4)
				for _, rc := range rawContents {
					for _, n := range normalizeVariants(rc) {
						if _, isSave := saveSet[n]; isSave {
							if _, dup := seenFlat[n]; !dup {
								seenFlat[n] = struct{}{}
								entry.flatSaveNorms = append(entry.flatSaveNorms, n)
							}
							continue
						}
						if _, dup := seenAnchor[n]; !dup {
							seenAnchor[n] = struct{}{}
							entry.anchorNorms = append(entry.anchorNorms, n)
						}
					}
				}
				entries = append(entries, entry)
			}
		}
	}

	pathsOverlap := func(a, b string) bool {
		return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
	}

	guard := func(dir string) bool {
		initOnce.Do(loadSnapshot)
		if scanFailed {
			return true
		}
		dirNorms := normalizeVariants(dir)
		if len(dirNorms) == 0 {
			return true
		}
		for _, entry := range entries {
			for _, dn := range dirNorms {
				for _, an := range entry.anchorNorms {
					if pathsOverlap(dn, an) {
						return true
					}
				}
			}
			// 不建子目录布局（content_path == save_path）：需拉取精确文件清单判断是否落在 dir 内
			if len(entry.flatSaveNorms) > 0 {
				overlapFlat := false
				for _, dn := range dirNorms {
					for _, fn := range entry.flatSaveNorms {
						if pathsOverlap(dn, fn) {
							overlapFlat = true
							break
						}
					}
					if overlapFlat {
						break
					}
				}
				if !overlapFlat {
					continue
				}
				entry.filesOnce.Do(func() {
					drv, gerr := mgr.Get(entry.dlName)
					if gerr != nil || drv == nil {
						entry.filesFailed = true
						return
					}
					files, ferr := drv.GetTorrentFiles(ctx, entry.hash)
					if ferr != nil {
						entry.filesFailed = true
						return
					}
					seenFP := make(map[string]struct{}, len(files)*len(entry.saveRoots))
					for _, f := range files {
						fname := strings.TrimSpace(f.Name)
						if fname == "" {
							continue
						}
						for _, sr := range entry.saveRoots {
							for _, n := range normalizeVariants(filepath.Join(sr, fname)) {
								if _, dup := seenFP[n]; !dup {
									seenFP[n] = struct{}{}
									entry.exactFiles = append(entry.exactFiles, n)
								}
							}
						}
					}
				})
				if entry.filesFailed {
					return true
				}
				for _, dn := range dirNorms {
					for _, fp := range entry.exactFiles {
						if fp == dn || strings.HasPrefix(fp, dn+"/") {
							return true
						}
					}
				}
			}
		}
		return false
	}
	isScanFailed := func() bool {
		initOnce.Do(loadSnapshot)
		return scanFailed
	}
	return guard, isScanFailed
}
