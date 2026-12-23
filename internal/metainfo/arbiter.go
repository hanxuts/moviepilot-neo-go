package metainfo

import (
	"context"
	"hash/maphash"
	"path"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/dlclark/regexp2"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// ParseOptions 控制单次 NeoLex v2 解析的词表与规则覆写。
type ParseOptions struct {
	CustomIdentifiers    []string
	SyncedWords          []string
	WordsSyncSources     []WordsSyncSource
	EpisodeFormatRules   []EpisodeFormatRule
	CustomReleaseGroups  []string
	ContentVariantRules  []string
	CustomizationMarkers []string
	SiteLabels           []string
}

const (
	parseCacheBuckets   = 512
	parseCacheWays      = 4
	maxExtraBundleCache = 256
)

type compiledCustomMarker struct {
	raw             string
	lowRaw          string
	re              *regexp.Regexp
	re2             *regexp2.Regexp
	explicitBracket bool
}

type compiledParseOptions struct {
	mergedWords    []string
	wordBundle     *compiledOverlayBundle
	epRules        []compiledEpisodeFormatRule
	groupMatcher   *releaseGroupMatcher
	variantMatcher *ContentVariantMatcher
	markers        []compiledCustomMarker
	siteLabels     []string
}

type compiledOptsCacheSlot struct {
	fp       uint64
	opts     ParseOptions
	compiled *compiledParseOptions
}

type extraBundleEntry struct {
	fp     uint64
	extra  []string
	bundle *compiledOverlayBundle
}

type extraBundleCache struct {
	mu      sync.RWMutex
	entries map[uint64][]*extraBundleEntry
	ring    []*extraBundleEntry
	cursor  int
}

type engineOptionsSnapshot struct {
	version    uint64
	opts       ParseOptions
	compiled   *compiledParseOptions
	extraCache extraBundleCache
}

type parseCacheEntry struct {
	fp       uint64
	version  uint64
	isFile   bool
	title    string
	subtitle string
	dirChain []string
	labels   []string
	extra    []string
	pm       *domain.ParsedMedia
}

type parseCacheBucket struct {
	mu      sync.Mutex
	entries [parseCacheWays]*parseCacheEntry
}

var (
	defaultCompiledOptsOnce sync.Once
	defaultCompiledOptsVal  *compiledParseOptions
	parseOptsCacheSlots     [64]atomic.Pointer[compiledOptsCacheSlot]
	parseOptsHashSeed       = maphash.MakeSeed()
)

func getDefaultCompiledParseOptions() *compiledParseOptions {
	defaultCompiledOptsOnce.Do(func() {
		defaultCompiledOptsVal = &compiledParseOptions{
			wordBundle:     &compiledOverlayBundle{},
			groupMatcher:   getReleaseGroupMatcher(nil),
			variantMatcher: defaultVariantMatcher,
		}
	})
	return defaultCompiledOptsVal
}

func (o ParseOptions) hasCustomConfig() bool {
	return len(o.CustomIdentifiers) > 0 ||
		len(o.SyncedWords) > 0 ||
		len(o.WordsSyncSources) > 0 ||
		len(o.EpisodeFormatRules) > 0 ||
		len(o.CustomReleaseGroups) > 0 ||
		len(o.ContentVariantRules) > 0 ||
		len(o.CustomizationMarkers) > 0 ||
		len(o.SiteLabels) > 0
}

func cloneParseOptions(opts ParseOptions) ParseOptions {
	cp := ParseOptions{
		CustomIdentifiers:    append([]string(nil), opts.CustomIdentifiers...),
		SyncedWords:          append([]string(nil), opts.SyncedWords...),
		EpisodeFormatRules:   append([]EpisodeFormatRule(nil), opts.EpisodeFormatRules...),
		CustomReleaseGroups:  append([]string(nil), opts.CustomReleaseGroups...),
		ContentVariantRules:  append([]string(nil), opts.ContentVariantRules...),
		CustomizationMarkers: append([]string(nil), opts.CustomizationMarkers...),
		SiteLabels:           append([]string(nil), opts.SiteLabels...),
	}
	if len(opts.WordsSyncSources) > 0 {
		cp.WordsSyncSources = make([]WordsSyncSource, len(opts.WordsSyncSources))
		for i, src := range opts.WordsSyncSources {
			ns := src
			ns.Words = append([]string(nil), src.Words...)
			cp.WordsSyncSources[i] = ns
		}
	}
	return cp
}

func compileParseOptions(opts ParseOptions) *compiledParseOptions {
	if !opts.hasCustomConfig() {
		return getDefaultCompiledParseOptions()
	}
	var mergedWords []string
	if len(opts.CustomIdentifiers) > 0 || len(opts.SyncedWords) > 0 || len(opts.WordsSyncSources) > 0 {
		mergedWords = MergeCustomWords(OverlayConfig{
			CustomIdentifiers: opts.CustomIdentifiers,
			SyncedWords:       opts.SyncedWords,
			WordsSyncSources:  opts.WordsSyncSources,
		})
	}
	c := &compiledParseOptions{
		mergedWords:    mergedWords,
		wordBundle:     compileWordBundle(mergedWords),
		epRules:        compileEpisodeFormatRules(opts.EpisodeFormatRules),
		groupMatcher:   getReleaseGroupMatcher(opts.CustomReleaseGroups),
		variantMatcher: GetContentVariantMatcher(opts.ContentVariantRules),
		siteLabels:     append([]string(nil), opts.SiteLabels...),
	}
	if len(opts.CustomizationMarkers) > 0 {
		c.markers = compileCustomizationMarkers(opts.CustomizationMarkers)
	}
	return c
}

func compileCustomizationMarkers(markers []string) []compiledCustomMarker {
	out := make([]compiledCustomMarker, 0, len(markers))
	for _, raw := range markers {
		m := strings.TrimSpace(raw)
		if m == "" || strings.HasPrefix(m, "#") || hasOverlayReDoSRisk(m) {
			continue
		}
		out = append(out, compileSingleCustomMarker(m))
	}
	return out
}

func compileSingleCustomMarker(m string) compiledCustomMarker {
	cm := compiledCustomMarker{
		raw:             m,
		explicitBracket: markerContainsExplicitBracket(m),
	}
	if re, err := regexp.Compile("(?i)" + m); err == nil {
		cm.re = re
		return cm
	}
	// 兼容含 PCRE lookaround（如 (?<=^|\s)简繁日内封(?=\s|$)）的自定义占位符正则
	if re2, err := compileSafeRegexp2(m, regexp2.IgnoreCase); err == nil {
		cm.re2 = re2
		return cm
	}
	cm.lowRaw = strings.ToLower(m)
	return cm
}

func fnv64AddUint(h, v uint64) uint64 {
	for i := 0; i < 8; i++ {
		h ^= uint64(byte(v))
		h *= 1099511628211
		v >>= 8
	}
	return h
}

func fnv64AddStr(h uint64, s string) uint64 {
	return (h ^ maphash.String(parseOptsHashSeed, s)) * 1099511628211
}

func fnv64AddStrSlice(h uint64, xs []string) uint64 {
	h = fnv64AddUint(h, uint64(len(xs)))
	for _, s := range xs {
		h = fnv64AddStr(h, s)
	}
	return h
}

func maphashWriteLenString(mh *maphash.Hash, s string) {
	var lenBuf [8]byte
	n := len(s)
	lenBuf[0] = byte(n)
	lenBuf[1] = byte(n >> 8)
	lenBuf[2] = byte(n >> 16)
	lenBuf[3] = byte(n >> 24)
	lenBuf[4] = byte(n >> 32)
	lenBuf[5] = byte(n >> 40)
	lenBuf[6] = byte(n >> 48)
	lenBuf[7] = byte(n >> 56)
	_, _ = mh.Write(lenBuf[:])
	_, _ = mh.WriteString(s)
}

func maphashWriteUint64(mh *maphash.Hash, v uint64) {
	var buf [8]byte
	buf[0] = byte(v)
	buf[1] = byte(v >> 8)
	buf[2] = byte(v >> 16)
	buf[3] = byte(v >> 24)
	buf[4] = byte(v >> 32)
	buf[5] = byte(v >> 40)
	buf[6] = byte(v >> 48)
	buf[7] = byte(v >> 56)
	_, _ = mh.Write(buf[:])
}

func maphashWriteStrSlice(mh *maphash.Hash, xs []string) {
	maphashWriteUint64(mh, uint64(len(xs)))
	for _, s := range xs {
		maphashWriteLenString(mh, s)
	}
}

func fingerprintParseOptions(opts *ParseOptions) uint64 {
	var mh maphash.Hash
	mh.SetSeed(parseOptsHashSeed)
	maphashWriteStrSlice(&mh, opts.CustomIdentifiers)
	maphashWriteStrSlice(&mh, opts.SyncedWords)
	maphashWriteUint64(&mh, uint64(len(opts.WordsSyncSources)))
	for i := range opts.WordsSyncSources {
		src := &opts.WordsSyncSources[i]
		if src.Enabled {
			_ = mh.WriteByte(1)
		} else {
			_ = mh.WriteByte(0)
		}
		maphashWriteLenString(&mh, src.ID)
		maphashWriteStrSlice(&mh, src.Words)
	}
	maphashWriteUint64(&mh, uint64(len(opts.EpisodeFormatRules)))
	for i := range opts.EpisodeFormatRules {
		er := &opts.EpisodeFormatRules[i]
		maphashWriteLenString(&mh, er.Pattern)
		maphashWriteLenString(&mh, er.OffsetExpr)
		maphashWriteUint64(&mh, uint64(er.SeasonGrp))
		maphashWriteUint64(&mh, uint64(er.BeginGrp))
		maphashWriteUint64(&mh, uint64(er.EndGrp))
	}
	maphashWriteStrSlice(&mh, opts.CustomReleaseGroups)
	maphashWriteStrSlice(&mh, opts.ContentVariantRules)
	maphashWriteStrSlice(&mh, opts.CustomizationMarkers)
	maphashWriteStrSlice(&mh, opts.SiteLabels)
	return mh.Sum64()
}

func stringSlicesEqualMeta(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func parseOptionsEqual(a, b *ParseOptions) bool {
	if !stringSlicesEqualMeta(a.CustomIdentifiers, b.CustomIdentifiers) ||
		!stringSlicesEqualMeta(a.SyncedWords, b.SyncedWords) ||
		!stringSlicesEqualMeta(a.CustomReleaseGroups, b.CustomReleaseGroups) ||
		!stringSlicesEqualMeta(a.ContentVariantRules, b.ContentVariantRules) ||
		!stringSlicesEqualMeta(a.CustomizationMarkers, b.CustomizationMarkers) ||
		!stringSlicesEqualMeta(a.SiteLabels, b.SiteLabels) {
		return false
	}
	if len(a.WordsSyncSources) != len(b.WordsSyncSources) {
		return false
	}
	for i := range a.WordsSyncSources {
		sa, sb := &a.WordsSyncSources[i], &b.WordsSyncSources[i]
		if sa.Enabled != sb.Enabled || sa.ID != sb.ID || sa.URL != sb.URL || !stringSlicesEqualMeta(sa.Words, sb.Words) {
			return false
		}
	}
	if len(a.EpisodeFormatRules) != len(b.EpisodeFormatRules) {
		return false
	}
	for i := range a.EpisodeFormatRules {
		if a.EpisodeFormatRules[i] != b.EpisodeFormatRules[i] {
			return false
		}
	}
	return true
}

func getCompiledParseOptionsCached(opts ParseOptions) *compiledParseOptions {
	if !opts.hasCustomConfig() {
		return getDefaultCompiledParseOptions()
	}
	fp := fingerprintParseOptions(&opts)
	slot := parseOptsCacheSlots[fp&63].Load()
	if slot != nil && slot.fp == fp && parseOptionsEqual(&slot.opts, &opts) {
		return slot.compiled
	}
	cloned := cloneParseOptions(opts)
	compiled := compileParseOptions(cloned)
	parseOptsCacheSlots[fp&63].Store(&compiledOptsCacheSlot{
		fp:       fp,
		opts:     cloned,
		compiled: compiled,
	})
	return compiled
}

// Engine 是 NeoLex v2 六阶段无损 AST 识别引擎的核心实现，并发安全，支持热更新词表配置，
// 并完整实现 L0 domain.MediaRecognizer 窄接口。
// 运行期读取完全无锁：UpdateOptions 一次性预编译全局词表/制作组/变体快照并递增版本号。
type Engine struct {
	mu         sync.Mutex
	snap       atomic.Pointer[engineOptionsSnapshot]
	versionSeq atomic.Uint64
	parseCache [parseCacheBuckets]parseCacheBucket
}

// NewEngine 创建 NeoLex v2 识别引擎实例，并预编译初始词表快照。
func NewEngine(opts ParseOptions) *Engine {
	e := &Engine{}
	e.UpdateOptions(opts)
	return e
}

// UpdateOptions 运行期热更新词表与识别规则配置（预编译全局词表快照并递增版本号，零重启无锁生效）。
func (e *Engine) UpdateOptions(opts ParseOptions) {
	if e == nil {
		return
	}
	cloned := cloneParseOptions(opts)
	compiled := compileParseOptions(cloned)
	e.mu.Lock()
	ver := e.versionSeq.Add(1)
	e.snap.Store(&engineOptionsSnapshot{
		version:  ver,
		opts:     cloned,
		compiled: compiled,
	})
	e.mu.Unlock()
}

func (e *Engine) loadSnapshot() *engineOptionsSnapshot {
	if e == nil {
		return &engineOptionsSnapshot{
			version:  0,
			compiled: getDefaultCompiledParseOptions(),
		}
	}
	if s := e.snap.Load(); s != nil {
		return s
	}
	e.UpdateOptions(ParseOptions{})
	return e.snap.Load()
}

func (snap *engineOptionsSnapshot) getExtraWordBundle(extra []string) *compiledOverlayBundle {
	if len(extra) == 0 {
		return snap.compiled.wordBundle
	}
	fp := fnv64AddStrSlice(14695981039346656037, extra)

	snap.extraCache.mu.RLock()
	for _, entry := range snap.extraCache.entries[fp] {
		if stringSlicesEqualMeta(entry.extra, extra) {
			snap.extraCache.mu.RUnlock()
			return entry.bundle
		}
	}
	snap.extraCache.mu.RUnlock()

	// 将订阅级 extraCustomWords 与当前 snapshot 的全局词表合并不污染全局 overlayCache：
	// - 含 `@no-global` / `@isolated`：仅编译订阅/单次自定义词，不拼接全局词表；
	// - 含 `@global`：在 `@global` 位置原位展开一次全局词表（支持精准编排前置与后置顺序）；
	// - 无指令：保持向后兼容，订阅词前置 + 全局词后置。
	merged := mergeExtraWithGlobalWords(extra, snap.compiled.mergedWords)
	bundle := compileWordBundle(merged)

	entry := &extraBundleEntry{
		fp:     fp,
		extra:  append([]string(nil), extra...),
		bundle: bundle,
	}

	snap.extraCache.mu.Lock()
	for _, existing := range snap.extraCache.entries[fp] {
		if stringSlicesEqualMeta(existing.extra, extra) {
			snap.extraCache.mu.Unlock()
			return existing.bundle
		}
	}
	if snap.extraCache.entries == nil {
		snap.extraCache.entries = make(map[uint64][]*extraBundleEntry, 32)
		snap.extraCache.ring = make([]*extraBundleEntry, 0, maxExtraBundleCache)
	}
	if len(snap.extraCache.ring) >= maxExtraBundleCache {
		evict := snap.extraCache.ring[snap.extraCache.cursor]
		list := snap.extraCache.entries[evict.fp]
		for i, item := range list {
			if item == evict {
				list[i] = list[len(list)-1]
				list = list[:len(list)-1]
				break
			}
		}
		if len(list) == 0 {
			delete(snap.extraCache.entries, evict.fp)
		} else {
			snap.extraCache.entries[evict.fp] = list
		}
		snap.extraCache.ring[snap.extraCache.cursor] = entry
		snap.extraCache.cursor++
		if snap.extraCache.cursor >= maxExtraBundleCache {
			snap.extraCache.cursor = 0
		}
	} else {
		snap.extraCache.ring = append(snap.extraCache.ring, entry)
	}
	snap.extraCache.entries[fp] = append(snap.extraCache.entries[fp], entry)
	snap.extraCache.mu.Unlock()
	return bundle
}

// mergeExtraWithGlobalWords 合并单次/订阅级自定义识别词与全局词表，
// 支持 `@no-global` / `@isolated` 跳过全局词表，以及 `@global` 在指定位置原位展开全局词表。
func mergeExtraWithGlobalWords(extra, globalWords []string) []string {
	seen := make(map[string]struct{}, len(extra)+len(globalWords))
	out := make([]string, 0, len(extra)+len(globalWords))
	add := func(line string) {
		cleaned := strings.TrimRight(line, "\r\n")
		trimmed := strings.TrimSpace(cleaned)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || isCustomWordDirective(trimmed) {
			return
		}
		kept := trimmed
		if strings.Contains(cleaned, "=>") {
			kept = strings.TrimLeft(cleaned, " \t")
		}
		if _, ok := seen[kept]; ok {
			return
		}
		seen[kept] = struct{}{}
		out = append(out, kept)
	}
	isolated := false
	expandedGlobal := false
	for _, w := range extra {
		tw := strings.TrimSpace(w)
		if strings.EqualFold(tw, "@no-global") || strings.EqualFold(tw, "@isolated") {
			isolated = true
			continue
		}
		if strings.EqualFold(tw, "@global") {
			expandedGlobal = true
			if !isolated {
				for _, gw := range globalWords {
					add(gw)
				}
			}
			continue
		}
		add(w)
	}
	if !expandedGlobal && !isolated {
		for _, gw := range globalWords {
			add(gw)
		}
	}
	return out
}

func cloneIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// cloneParsedMedia 对缓存命中的 ParsedMedia 返回独立深拷贝，防止调用方修改指针或切片字段污染缓存。
func cloneParsedMedia(src *domain.ParsedMedia) *domain.ParsedMedia {
	if src == nil {
		return nil
	}
	dst := *src
	dst.BeginSeason = cloneIntPtr(src.BeginSeason)
	dst.EndSeason = cloneIntPtr(src.EndSeason)
	dst.BeginEpisode = cloneIntPtr(src.BeginEpisode)
	dst.EndEpisode = cloneIntPtr(src.EndEpisode)
	dst.FPS = cloneIntPtr(src.FPS)
	dst.ExplicitTMDBID = cloneIntPtr(src.ExplicitTMDBID)
	dst.ExplicitBangumiID = cloneIntPtr(src.ExplicitBangumiID)
	dst.ExplicitAnilistID = cloneIntPtr(src.ExplicitAnilistID)

	if len(src.DirChain) > 0 {
		dst.DirChain = append([]string(nil), src.DirChain...)
	}
	if len(src.EpisodeList) > 0 {
		dst.EpisodeList = append([]int(nil), src.EpisodeList...)
	}
	if len(src.SubtitleTags) > 0 {
		dst.SubtitleTags = append([]string(nil), src.SubtitleTags...)
	}
	if len(src.AudioTags) > 0 {
		dst.AudioTags = append([]string(nil), src.AudioTags...)
	}
	if len(src.CustomWords) > 0 {
		dst.CustomWords = append([]string(nil), src.CustomWords...)
	}
	if len(src.ApplyWords) > 0 {
		dst.ApplyWords = append([]string(nil), src.ApplyWords...)
	}
	if len(src.Tokens) > 0 {
		dst.Tokens = append([]domain.DialectToken(nil), src.Tokens...)
	}
	if len(src.SpanMaps) > 0 {
		dst.SpanMaps = append([]domain.RuneSpanMap(nil), src.SpanMaps...)
	}
	if len(src.Negated.RawTerms) > 0 {
		dst.Negated.RawTerms = append([]string(nil), src.Negated.RawTerms...)
	}
	if len(src.NegatedFeatures) > 0 {
		dst.NegatedFeatures = append([]string(nil), src.NegatedFeatures...)
	}
	if len(src.AmbiguityFlags) > 0 {
		dst.AmbiguityFlags = append([]domain.AmbiguityFlag(nil), src.AmbiguityFlags...)
	}
	return &dst
}

func computeParseCacheKeyFP(version uint64, isFile bool, title, subtitle string, dirChain, labels, extra []string) uint64 {
	h := uint64(14695981039346656037)
	h = fnv64AddUint(h, version)
	if isFile {
		h ^= 1
	}
	h *= 1099511628211
	h = fnv64AddStr(h, title)
	h = fnv64AddStr(h, subtitle)
	h = fnv64AddStrSlice(h, dirChain)
	h = fnv64AddStrSlice(h, labels)
	h = fnv64AddStrSlice(h, extra)
	return h
}

func (e *Engine) lookupParseCache(fp, version uint64, isFile bool, title, subtitle string, dirChain, labels, extra []string) (*domain.ParsedMedia, bool) {
	if e == nil || len(title)+len(subtitle) > 2048 {
		return nil, false
	}
	b := &e.parseCache[fp&(parseCacheBuckets-1)]
	b.mu.Lock()
	for i := 0; i < parseCacheWays; i++ {
		ent := b.entries[i]
		if ent == nil {
			break
		}
		if ent.fp == fp &&
			ent.version == version &&
			ent.isFile == isFile &&
			ent.title == title &&
			ent.subtitle == subtitle &&
			stringSlicesEqualMeta(ent.dirChain, dirChain) &&
			stringSlicesEqualMeta(ent.labels, labels) &&
			stringSlicesEqualMeta(ent.extra, extra) {
			// LRU 前移一位，保持高频条目前置
			if i > 0 {
				copy(b.entries[1:i+1], b.entries[0:i])
				b.entries[0] = ent
			}
			pm := cloneParsedMedia(ent.pm)
			b.mu.Unlock()
			return pm, true
		}
	}
	b.mu.Unlock()
	return nil, false
}

func (e *Engine) storeParseCache(fp, version uint64, isFile bool, title, subtitle string, dirChain, labels, extra []string, pm *domain.ParsedMedia) {
	if e == nil || pm == nil || len(title)+len(subtitle) > 2048 {
		return
	}
	ent := &parseCacheEntry{
		fp:       fp,
		version:  version,
		isFile:   isFile,
		title:    title,
		subtitle: subtitle,
		dirChain: append([]string(nil), dirChain...),
		labels:   append([]string(nil), labels...),
		extra:    append([]string(nil), extra...),
		pm:       cloneParsedMedia(pm),
	}
	b := &e.parseCache[fp&(parseCacheBuckets-1)]
	b.mu.Lock()
	// 避免并发 miss 重复写同 key
	for i := 0; i < parseCacheWays; i++ {
		if b.entries[i] == nil {
			copy(b.entries[1:i+1], b.entries[0:i])
			b.entries[0] = ent
			b.mu.Unlock()
			return
		}
		cur := b.entries[i]
		if cur.fp == fp && cur.version == version && cur.isFile == isFile &&
			cur.title == title && cur.subtitle == subtitle &&
			stringSlicesEqualMeta(cur.dirChain, dirChain) &&
			stringSlicesEqualMeta(cur.labels, labels) &&
			stringSlicesEqualMeta(cur.extra, extra) {
			b.entries[i] = ent
			b.mu.Unlock()
			return
		}
	}
	// 驱逐末尾最久未使用项
	copy(b.entries[1:], b.entries[:parseCacheWays-1])
	b.entries[0] = ent
	b.mu.Unlock()
}

func mergeEffectiveLabels(base, extra []string) []string {
	if len(extra) == 0 {
		return base
	}
	if len(base) == 0 {
		return extra
	}
	out := make([]string, len(base)+len(extra))
	copy(out, base)
	copy(out[len(base):], extra)
	return out
}

// Parse 实现 domain.MediaRecognizer 接口：执行完整 Stage 0 -> Stage 4 无损词法识别。
func (e *Engine) Parse(_ context.Context, title string, subtitle string, dirChain []string, isFile bool) (*domain.ParsedMedia, error) {
	snap := e.loadSnapshot()
	if len(title)+len(subtitle) <= 2048 {
		fp := computeParseCacheKeyFP(snap.version, isFile, title, subtitle, dirChain, nil, nil)
		if cached, ok := e.lookupParseCache(fp, snap.version, isFile, title, subtitle, dirChain, nil, nil); ok {
			return cached, nil
		}
		pm := parseWithCompiled(title, subtitle, dirChain, isFile, snap.compiled, snap.compiled.siteLabels, snap.compiled.wordBundle)
		e.storeParseCache(fp, snap.version, isFile, title, subtitle, dirChain, nil, nil, pm)
		return pm, nil
	}
	return parseWithCompiled(title, subtitle, dirChain, isFile, snap.compiled, snap.compiled.siteLabels, snap.compiled.wordBundle), nil
}

// ParseWithLabels 执行带站点标签融合的完整识别（供搜种引擎传入 torrent.Labels）。
func (e *Engine) ParseWithLabels(_ context.Context, title string, subtitle string, labels []string) (*domain.ParsedMedia, error) {
	snap := e.loadSnapshot()
	if len(title)+len(subtitle) <= 2048 {
		fp := computeParseCacheKeyFP(snap.version, false, title, subtitle, nil, labels, nil)
		if cached, ok := e.lookupParseCache(fp, snap.version, false, title, subtitle, nil, labels, nil); ok {
			return cached, nil
		}
		effLabels := mergeEffectiveLabels(snap.compiled.siteLabels, labels)
		pm := parseWithCompiled(title, subtitle, nil, false, snap.compiled, effLabels, snap.compiled.wordBundle)
		e.storeParseCache(fp, snap.version, false, title, subtitle, nil, labels, nil, pm)
		return pm, nil
	}
	effLabels := mergeEffectiveLabels(snap.compiled.siteLabels, labels)
	return parseWithCompiled(title, subtitle, nil, false, snap.compiled, effLabels, snap.compiled.wordBundle), nil
}

// ParseWithExtra 执行带站点标签与附加自定义识别词（如订阅级 CustomWords）叠加的完整识别。
// extraCustomWords 缓存在当前 optionsVersion 快照内，严禁污染全局词表缓存。
func (e *Engine) ParseWithExtra(ctx context.Context, title string, subtitle string, labels []string, extraCustomWords []string) (*domain.ParsedMedia, error) {
	return e.ParseWithExtraFull(ctx, title, subtitle, nil, false, labels, extraCustomWords)
}

// ParseWithExtraFull 在保留 dirChain / isFile / labels 的同时叠加额外自定义识别词（供 .torrent 预检、JobTransfer 等路径复用）。
func (e *Engine) ParseWithExtraFull(_ context.Context, title string, subtitle string, dirChain []string, isFile bool, labels []string, extraCustomWords []string) (*domain.ParsedMedia, error) {
	snap := e.loadSnapshot()
	if len(title)+len(subtitle) <= 2048 {
		fp := computeParseCacheKeyFP(snap.version, isFile, title, subtitle, dirChain, labels, extraCustomWords)
		if cached, ok := e.lookupParseCache(fp, snap.version, isFile, title, subtitle, dirChain, labels, extraCustomWords); ok {
			return cached, nil
		}
		wordBundle := snap.compiled.wordBundle
		if len(extraCustomWords) > 0 {
			wordBundle = snap.getExtraWordBundle(extraCustomWords)
		}
		effLabels := mergeEffectiveLabels(snap.compiled.siteLabels, labels)
		pm := parseWithCompiled(title, subtitle, dirChain, isFile, snap.compiled, effLabels, wordBundle)
		e.storeParseCache(fp, snap.version, isFile, title, subtitle, dirChain, labels, extraCustomWords, pm)
		return pm, nil
	}
	wordBundle := snap.compiled.wordBundle
	if len(extraCustomWords) > 0 {
		wordBundle = snap.getExtraWordBundle(extraCustomWords)
	}
	effLabels := mergeEffectiveLabels(snap.compiled.siteLabels, labels)
	return parseWithCompiled(title, subtitle, dirChain, isFile, snap.compiled, effLabels, wordBundle), nil
}

// ParseBatch 实现 domain.MediaRecognizer 接口：批量无锁识别（共享单次快照 + 透传站点标签/额外自定义词 + 命中缓存自动深拷贝隔离）。
func (e *Engine) ParseBatch(ctx context.Context, items []domain.RecognizeInput) ([]*domain.ParsedMedia, error) {
	snap := e.loadSnapshot()
	out := make([]*domain.ParsedMedia, len(items))
	for i, item := range items {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		wordBundle := snap.compiled.wordBundle
		if len(item.ExtraCustomWords) > 0 {
			wordBundle = snap.getExtraWordBundle(item.ExtraCustomWords)
		}
		if len(item.Title)+len(item.Subtitle) <= 2048 {
			fp := computeParseCacheKeyFP(snap.version, item.IsFile, item.Title, item.Subtitle, item.DirChain, item.Labels, item.ExtraCustomWords)
			if cached, ok := e.lookupParseCache(fp, snap.version, item.IsFile, item.Title, item.Subtitle, item.DirChain, item.Labels, item.ExtraCustomWords); ok {
				out[i] = cached
				continue
			}
			effLabels := snap.compiled.siteLabels
			if len(item.Labels) > 0 {
				effLabels = mergeEffectiveLabels(snap.compiled.siteLabels, item.Labels)
			}
			pm := parseWithCompiled(item.Title, item.Subtitle, item.DirChain, item.IsFile, snap.compiled, effLabels, wordBundle)
			e.storeParseCache(fp, snap.version, item.IsFile, item.Title, item.Subtitle, item.DirChain, item.Labels, item.ExtraCustomWords, pm)
			out[i] = pm
			continue
		}
		effLabels := snap.compiled.siteLabels
		if len(item.Labels) > 0 {
			effLabels = mergeEffectiveLabels(snap.compiled.siteLabels, item.Labels)
		}
		out[i] = parseWithCompiled(item.Title, item.Subtitle, item.DirChain, item.IsFile, snap.compiled, effLabels, wordBundle)
	}
	return out, nil
}

// ParseTitle 快捷解析标题+副标题（无状态默认配置）。
func ParseTitle(title, subtitle string) *domain.ParsedMedia {
	return ParseWithOptions(title, subtitle, nil, false, ParseOptions{})
}

// ParsePath 快捷解析文件路径（自动拆解 DirChain 并启用 Dialect D 归档幂等反解析）。
func ParsePath(filePath string, opts ...ParseOptions) *domain.ParsedMedia {
	var o ParseOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	return ParseWithOptions(filePath, "", nil, true, o)
}

// ParseWithOptions 执行 NeoLex v2 完整流水线（Stage 0 Overlay -> Stage 1 Lexer -> Stage 2 Dialect -> Stage 3 Negation -> Stage 4 Arbiter）。
func ParseWithOptions(title, subtitle string, dirChain []string, isFile bool, opts ParseOptions) *domain.ParsedMedia {
	compiled := getCompiledParseOptionsCached(opts)
	return parseWithCompiled(title, subtitle, dirChain, isFile, compiled, compiled.siteLabels, compiled.wordBundle)
}

func parseWithCompiled(
	title, subtitle string,
	dirChain []string,
	isFile bool,
	compiled *compiledParseOptions,
	siteLabels []string,
	wordBundle *compiledOverlayBundle,
) *domain.ParsedMedia {
	rawTitle := strings.TrimSpace(title)
	rawSub := strings.TrimSpace(subtitle)

	var dirCopy []string
	if len(dirChain) > 0 {
		dirCopy = append([]string(nil), dirChain...)
	}
	pm := &domain.ParsedMedia{
		IsFile:       isFile,
		OrgString:    rawTitle,
		Subtitle:     rawSub,
		DirChain:     dirCopy,
		Type:         domain.MediaTypeUnknown,
		SourceEngine: "neolex_v2",
	}
	if rawTitle == "" {
		pm.OverallConfidence = 0
		pm.AmbiguityFlags = []domain.AmbiguityFlag{domain.FlagLowConfidence}
		return pm
	}

	// 预处理 TTG RSS `{@}` 点号转义（如 `DDP5{@}1` / `H{@}265` / `TrueHD 7{@}1`），99.9% 标题零分配跳过
	if strings.Contains(rawTitle, "{@}") {
		rawTitle = unescapeTTGDotToken(rawTitle)
	}

	// ---------------- Stage 0: 非破坏性词表 Overlay ----------------
	var overlayRes OverlayResult
	hasWords := wordBundle != nil && len(wordBundle.rules) > 0
	if hasWords || (hasExplicitAnchorDelimiter(rawTitle) && explicitAnchorHintAC.ContainsAny(rawTitle)) {
		overlayRes = applyOverlayWithBundle(rawTitle, wordBundle)
	} else {
		overlayRes = OverlayResult{OriginalText: rawTitle, PreparedText: rawTitle}
	}
	pm.SpanMaps = overlayRes.SpanMaps
	pm.ApplyWords = overlayRes.AppliedWords
	if len(overlayRes.AppliedWords) > 0 {
		pm.CustomWords = append([]string(nil), overlayRes.AppliedWords...)
	}

	// 当调用方以独立 dirChain（如文件路径拆分后）调用 Parse 时，同步对目录段应用 Stage 0 识别词与显式锚点，
	// 保持与 ParsePath 整路径解析完全一致（文件锚点优先，内层目录次之）。
	effectiveDirChain := dirChain
	if isFile && len(dirChain) > 0 {
		var copiedDirChain []string
		for i := len(dirChain) - 1; i >= 0; i-- {
			seg := dirChain[i]
			if seg == "" {
				continue
			}
			if !hasWords && !(hasExplicitAnchorDelimiter(seg) && explicitAnchorHintAC.ContainsAny(seg)) {
				continue
			}
			dirOv := applyOverlayWithBundle(seg, wordBundle)
			if len(dirOv.AppliedWords) == 0 && !dirOv.Anchor.HasAny() {
				continue
			}
			if copiedDirChain == nil {
				copiedDirChain = append([]string(nil), dirChain...)
			}
			copiedDirChain[i] = dirOv.PreparedText
			if dirOv.Anchor.HasAny() {
				mergeAnchor(&overlayRes.Anchor, dirOv.Anchor)
			}
			for _, w := range dirOv.AppliedWords {
				pm.ApplyWords = appendUnique(pm.ApplyWords, w)
				pm.CustomWords = appendUnique(pm.CustomWords, w)
			}
		}
		if copiedDirChain != nil {
			effectiveDirChain = copiedDirChain
		}
	}

	// ---------------- Stage 1: 零回溯 Lexer & 括号 AST ----------------
	tree := ScanLexTree(overlayRes.PreparedText, effectiveDirChain, isFile)
	pm.IsFile = tree.IsFile
	if len(tree.DirChain) > 0 {
		pm.DirChain = tree.DirChain
	}
	pm.Tokens = tree.StaticTokens

	// ---------------- Stage 2: 四大正交命名方言解析 ----------------
	cfg := dialectParseCfg{
		groupMatcher:   compiled.groupMatcher,
		variantMatcher: compiled.variantMatcher,
	}
	ev := parseTitleWithDialectCfg(tree, overlayRes.PreparedText, cfg)
	mergeAnchor(&overlayRes.Anchor, ev.ExplicitAnchor)

	// 仅当自定义词实际修改了标题时，运行轻量仅提取片名+季号的 Stage 1/2 复核（跳过 StaticTokens/TechSpecs/官组/变体重复扫描）
	seasonStrippedByWords := false
	if len(overlayRes.AppliedWords) > 0 {
		origTree := scanLexTree(rawTitle, dirChain, isFile, false)
		liteCfg := cfg
		liteCfg.skipHeavyMeta = true
		origEv := parseTitleWithDialectCfg(origTree, rawTitle, liteCfg)
		pm.OriginalName = preferredTitle(origEv.CNName, origEv.ENName)
		if origEv.BeginSeason != nil && ev.BeginSeason == nil {
			seasonStrippedByWords = true
		}
	}

	// EpisodeFormatRuleTable 自定义集数定位兜底（主标题无集号时生效）
	if ev.BeginEpisode == nil && len(compiled.epRules) > 0 {
		if s, b, e, ok := applyEpisodeFormatRulesWithBundle(overlayRes.PreparedText, compiled.epRules); ok {
			if ev.BeginSeason == nil && s != nil {
				ev.BeginSeason = s
				ev.TotalSeason = 1
			}
			if b != nil {
				ev.BeginEpisode = b
				ev.EndEpisode = e
				if e != nil && *e >= *b {
					ev.TotalEpisode = *e - *b + 1
				} else {
					ev.TotalEpisode = 1
				}
				ev.Type = domain.MediaTypeTV
			}
		}
	}

	// ---------------- Stage 3: 否定作用域与说明长尾隔离 ----------------
	// 若存在自定义识别词或显式锚点，同时对副标题安全执行 Stage 0 词表 Overlay
	preparedSub := rawSub
	var subAppliedWords []string
	if rawSub != "" && (hasWords || (hasExplicitAnchorDelimiter(rawSub) && explicitAnchorHintAC.ContainsAny(rawSub))) {
		subOv := applyOverlayWithBundle(rawSub, wordBundle)
		preparedSub = subOv.PreparedText
		subAppliedWords = subOv.AppliedWords
		mergeAnchor(&overlayRes.Anchor, subOv.Anchor)
		for _, w := range subOv.AppliedWords {
			pm.ApplyWords = appendUnique(pm.ApplyWords, w)
			pm.CustomWords = appendUnique(pm.CustomWords, w)
		}
	}
	// 跨主/副标题集偏移：主标题命中偏移规则触发定位但无集号，集号位于副标题（如 第01集 / Episode 02）时安全应用偏移
	if hasWords && preparedSub != "" && ev.BeginEpisode == nil && wordBundle != nil && wordBundle.hasOffsetRules {
		if shiftedSub, crossApplied := applyCrossFieldSubtitleOffsets(rawTitle, overlayRes.PreparedText, preparedSub, wordBundle, overlayRes.AppliedWords, subAppliedWords); len(crossApplied) > 0 {
			preparedSub = shiftedSub
			for _, w := range crossApplied {
				pm.ApplyWords = appendUnique(pm.ApplyWords, w)
				pm.CustomWords = appendUnique(pm.CustomWords, w)
			}
		}
	}
	negRes := AnalyzeNegationAndDescription(overlayRes.PreparedText, preparedSub)
	pm.Negated = negRes.Negated

	// 解析副标题并遵循主标题优先原则融合（HTML 富文本副标题跳过季集/片名/变体提取，防止历史说明污染）
	if preparedSub != "" && !negRes.IsHTMLSubtitle {
		subEv := parseSubtitleEvidence(negRes.CleanSubtitle, negRes.TagSubtitle, &ev)
		if seasonStrippedByWords {
			// 自定义识别词已主动剥离原主标题季号（归入独立作品第 1 季），禁止被副标题残留的旧季号（如「第二季」）覆写回原季
			subEv.BeginSeason = nil
			subEv.EndSeason = nil
			subEv.TotalSeason = 0
		}
		mergeSubtitleIntoEvidence(&ev, subEv, negRes)
		// 副标题安全变体兜底（主标题无变体且为剧集/未知类型时触发；传入已剥离否定与简介的 TagSubtitle）
		if ev.ContentVariant == domain.VariantMain {
			subForVariant := negRes.TagSubtitle
			if subForVariant == "" {
				subForVariant = preparedSub
			}
			ev.ContentVariant = compiled.variantMatcher.MatchSubtitleSafe(subForVariant)
		}
	}

	// 站点标签融合（受 NegatedFeatures 约束）
	if len(siteLabels) > 0 {
		mergeSiteLabelsIntoEvidence(&ev, siteLabels, &negRes.Negated)
		pm.Negated = negRes.Negated
	}

	// 若主标题自身存在否定特征（如标题写 "无DV" / "不含杜比"），清理被否定的特效与标签
	if negRes.Negated.HasAny() {
		applyNegationFilter(&ev, negRes.Negated)
	}

	// ---------------- 显式锚点最高优先级覆盖 ----------------
	applyExplicitAnchor(&ev, pm, overlayRes.Anchor)

	// 自定义占位符提取（基于 Stage 0 词替换后的主标题 + Stage 3 剥离否定短语与剧情简介后的副标题）
	if len(compiled.markers) > 0 {
		custText := overlayRes.PreparedText
		if preparedSub != "" && !negRes.IsHTMLSubtitle && negRes.TagSubtitle != "" {
			custText = overlayRes.PreparedText + " " + negRes.TagSubtitle
		}
		pm.Customization = matchCompiledCustomization(custText, compiled.markers)
	}

	// ---------------- Stage 4: 多源证据置信度仲裁与落盘 ----------------
	populateParsedMedia(pm, ev)
	scoreConfidenceAndFlags(pm, ev, tree)
	return pm
}

func preferredTitle(cn, en string) string {
	if cn != "" && isAllChineseName(cn) {
		return cn
	}
	if en != "" {
		return en
	}
	return cn
}

func siteLabelHasNegPrefix(label string, idx int) bool {
	if idx <= 0 {
		return false
	}
	win := label[:idx]
	return reDIYNegPre.MatchString(win)
}

func isPositiveDVSiteLabel(l string) (pos bool, neg bool) {
	low := strings.ToLower(l)
	checkNeg := func(idx int) bool {
		return siteLabelHasNegPrefix(l, idx)
	}
	// 中文：杜比视界 / 杜比視界
	for _, kw := range []string{"杜比视界", "杜比視界"} {
		if idx := strings.Index(l, kw); idx >= 0 {
			if checkNeg(idx) {
				return false, true
			}
			return true, false
		}
	}
	// 英文：Dolby Vision（含点/横杠/下划线）
	for _, pat := range []string{"dolby vision", "dolby.vision", "dolby-vision", "dolby_vision"} {
		if idx := strings.Index(low, pat); idx >= 0 {
			if checkNeg(idx) {
				return false, true
			}
			return true, false
		}
	}
	// 独立词边界 DV / DoVi / DVP8 / DVP7 / DVP5（严格排除 DVD / DVDRip / HDDVD）
	for i := 0; i < len(low); i++ {
		if i > 0 && isASCIIAlphaNum(low[i-1]) {
			continue
		}
		if strings.HasPrefix(low[i:], "dovi") && (i+4 == len(low) || !isASCIIAlphaNum(low[i+4])) {
			if checkNeg(i) {
				return false, true
			}
			return true, false
		}
		if strings.HasPrefix(low[i:], "dvp") && i+3 < len(low) && (low[i+3] == '5' || low[i+3] == '7' || low[i+3] == '8') &&
			(i+4 == len(low) || !isASCIIAlphaNum(low[i+4])) {
			if checkNeg(i) {
				return false, true
			}
			return true, false
		}
		if strings.HasPrefix(low[i:], "dv") && (i+2 == len(low) || !isASCIIAlphaNum(low[i+2])) {
			if checkNeg(i) {
				return false, true
			}
			return true, false
		}
	}
	// 否定简写如 "无杜比" / "不含杜比"
	if idx := strings.Index(l, "杜比"); idx >= 0 && checkNeg(idx) {
		return false, true
	}
	return false, false
}

func mergeSiteLabelsIntoEvidence(ev *dialectEvidence, labels []string, neg *domain.NegatedFeatures) {
	for _, raw := range labels {
		l := strings.TrimSpace(raw)
		if l == "" {
			continue
		}
		if posDV, negDV := isPositiveDVSiteLabel(l); negDV {
			neg.NoDV = true
		} else if posDV && !neg.NoDV {
			ev.ResourceEffect = appendEffect(ev.ResourceEffect, "DV")
			ev.DynamicRange = deriveDynamicRange(strings.Fields(ev.ResourceEffect))
			ev.SubHasDV = true
		}
		switch {
		case strings.Contains(l, "特效"):
			if idx := strings.Index(l, "特效"); idx >= 0 && !siteLabelHasNegPrefix(l, idx) && !neg.NoEffectSub {
				ev.SubtitleTags = appendUnique(ev.SubtitleTags, "特效字幕")
			}
		case strings.Contains(l, "中字") || strings.Contains(l, "中文"):
			idx := strings.Index(l, "中字")
			if idx < 0 {
				idx = strings.Index(l, "中文")
			}
			if idx >= 0 && !siteLabelHasNegPrefix(l, idx) && !neg.NoChineseSub {
				ev.SubtitleTags = appendUnique(ev.SubtitleTags, "中字")
			}
		case strings.Contains(l, "国语") || strings.Contains(l, "國語") || strings.Contains(l, "国配") || strings.Contains(l, "國配"):
			if !neg.NoMandarin && !strings.HasPrefix(l, "无") && !strings.HasPrefix(l, "無") && !strings.HasPrefix(l, "非") && !strings.HasPrefix(l, "不含") {
				ev.AudioTags = appendUnique(ev.AudioTags, "国语")
			}
		case strings.Contains(l, "粤语") || strings.Contains(l, "粵語") || strings.Contains(l, "粤配") || strings.Contains(l, "粵配"):
			if !neg.NoCantonese && !strings.HasPrefix(l, "无") && !strings.HasPrefix(l, "無") && !strings.HasPrefix(l, "非") && !strings.HasPrefix(l, "不含") {
				ev.AudioTags = appendUnique(ev.AudioTags, "粤语")
			}
		case strings.EqualFold(l, "DIY") || strings.Contains(l, "DIY"):
			if !neg.NoDIY && !strings.HasPrefix(l, "非") && !strings.HasPrefix(l, "无") && !strings.HasPrefix(l, "無") {
				switch ev.ResourceType {
				case "BluRay":
					ev.ResourceType = "BluRay DIY"
				case "UHD BluRay":
					ev.ResourceType = "UHD BluRay DIY"
				}
			}
		}
	}
}

func applyNegationFilter(ev *dialectEvidence, neg domain.NegatedFeatures) {
	if neg.NoDIY {
		switch ev.ResourceType {
		case "BluRay DIY":
			ev.ResourceType = "BluRay"
		case "UHD BluRay DIY":
			ev.ResourceType = "UHD BluRay"
		}
	}
	if neg.NoDV && ev.ResourceEffect != "" {
		var kept []string
		for _, p := range strings.Fields(ev.ResourceEffect) {
			if strings.EqualFold(p, "DV") || strings.EqualFold(p, "DoVi") {
				continue
			}
			kept = append(kept, p)
		}
		ev.ResourceEffect = strings.Join(kept, " ")
		ev.DynamicRange = deriveDynamicRange(kept)
		ev.DVProfile = ""
	}
	if neg.NoHDR && ev.ResourceEffect != "" {
		var kept []string
		for _, p := range strings.Fields(ev.ResourceEffect) {
			if strings.HasPrefix(strings.ToUpper(p), "HDR") {
				continue
			}
			kept = append(kept, p)
		}
		ev.ResourceEffect = strings.Join(kept, " ")
		ev.DynamicRange = deriveDynamicRange(kept)
	}
	if neg.NoChineseSub {
		ev.SubtitleTags = removeString(ev.SubtitleTags, "中字")
	}
	if neg.NoEffectSub {
		ev.SubtitleTags = removeString(ev.SubtitleTags, "特效字幕")
	}
	if neg.NoMandarin {
		ev.AudioTags = removeString(ev.AudioTags, "国语")
	}
	if neg.NoCantonese {
		ev.AudioTags = removeString(ev.AudioTags, "粤语")
	}
	if neg.NoAtmos {
		ev.AudioTags = removeString(ev.AudioTags, "Atmos")
	}
}

func removeString(xs []string, target string) []string {
	if len(xs) == 0 {
		return xs
	}
	out := xs[:0]
	for _, x := range xs {
		if x != target {
			out = append(out, x)
		}
	}
	return out
}

func applyExplicitAnchor(ev *dialectEvidence, pm *domain.ParsedMedia, anc ExplicitAnchor) {
	if anc.TMDBID != nil {
		v := *anc.TMDBID
		pm.ExplicitTMDBID = &v
	}
	if anc.DoubanID != "" {
		pm.ExplicitDoubanID = anc.DoubanID
	}
	if anc.BangumiID != nil {
		v := *anc.BangumiID
		pm.ExplicitBangumiID = &v
	}
	if anc.AnilistID != nil {
		v := *anc.AnilistID
		pm.ExplicitAnilistID = &v
	}
	if anc.EpisodeGroup != "" {
		pm.EpisodeGroup = anc.EpisodeGroup
	}
	if anc.MediaType != "" && anc.MediaType != domain.MediaTypeUnknown {
		pm.ExplicitType = anc.MediaType
		ev.Type = anc.MediaType
	}
	if anc.BeginSeason != nil {
		b := *anc.BeginSeason
		ev.BeginSeason = &b
		if anc.EndSeason != nil && *anc.EndSeason >= b {
			e := *anc.EndSeason
			ev.EndSeason = &e
			ev.TotalSeason = e - b + 1
		} else {
			ev.EndSeason = nil
			ev.TotalSeason = 1
		}
		if ev.Type == domain.MediaTypeUnknown {
			ev.Type = domain.MediaTypeTV
		}
	}
	if anc.BeginEpisode != nil {
		b := *anc.BeginEpisode
		ev.BeginEpisode = &b
		if anc.EndEpisode != nil && *anc.EndEpisode >= b {
			e := *anc.EndEpisode
			ev.EndEpisode = &e
			ev.TotalEpisode = e - b + 1
		} else {
			ev.EndEpisode = nil
			ev.TotalEpisode = 1
		}
		if ev.Type == domain.MediaTypeUnknown {
			ev.Type = domain.MediaTypeTV
		}
	}
}

func populateParsedMedia(pm *domain.ParsedMedia, ev dialectEvidence) {
	pm.Dialect = ev.Dialect
	pm.Type = ev.Type
	if pm.Type == "" {
		pm.Type = domain.MediaTypeUnknown
	}
	pm.CNName = ev.CNName
	pm.ENName = ev.ENName
	pm.JPName = ev.JPName
	pm.SubtitleCNName = ev.SubtitleCNName
	pm.Title = preferredTitle(ev.CNName, ev.ENName)
	pm.Year = ev.Year
	pm.BeginSeason = ev.BeginSeason
	pm.EndSeason = ev.EndSeason
	pm.TotalSeason = ev.TotalSeason
	pm.BeginEpisode = ev.BeginEpisode
	pm.EndEpisode = ev.EndEpisode
	pm.EpisodeList = ev.EpisodeList
	pm.TotalEpisode = ev.TotalEpisode
	pm.SeasonEpisode = FormatSeasonEpisode(pm)
	pm.Part = ev.Part
	pm.Disc = ev.Disc
	pm.ResourceType = ev.ResourceType
	pm.ResourceEffect = ev.ResourceEffect
	pm.ResourcePix = ev.ResourcePix
	pm.ResourceTeam = ev.ResourceTeam
	pm.ReleaseGroupSource = ev.ReleaseGroupSource
	pm.VideoEncode = ev.VideoEncode
	pm.VideoBit = ev.VideoBit
	pm.AudioEncode = ev.AudioEncode
	pm.AudioChannels = ev.AudioChannels
	pm.DynamicRange = ev.DynamicRange
	pm.DVProfile = ev.DVProfile
	if pm.DVProfile == "" && !pm.Negated.NoDV {
		pm.DVProfile = inferParsedDVProfile(pm, ev.SubHasDV)
	}
	if ev.SubHasDV && !pm.Negated.NoDV && pm.DVProfile != "" && pm.DynamicRange == "" {
		pm.DynamicRange = "DoVi"
	}
	pm.NegatedFeatures = flattenNegatedFeatures(pm.Negated)
	pm.WebSource = ev.WebSource
	pm.Edition = ev.Edition
	pm.FPS = ev.FPS
	pm.SubtitleTags = ev.SubtitleTags
	pm.AudioTags = ev.AudioTags
	pm.ContentVariant = ev.ContentVariant
}

// scoreConfidenceAndFlags 实现 Stage 4 字段级置信度仲裁与歧义标记（供 extmodel 决定是否调用 TSLM 兜底）。
func scoreConfidenceAndFlags(pm *domain.ParsedMedia, ev dialectEvidence, tree LexTree) {
	titleConf := 0.92
	epConf := 0.95
	var flags []domain.AmbiguityFlag

	if pm.Title == "" {
		titleConf = 0.15
		flags = append(flags, domain.FlagLowConfidence)
	}
	if ev.IsNumericOnlyTitle {
		titleConf = 0.65
		flags = append(flags, domain.FlagTitleNumericOnly)
	}
	if len(ev.YearsFound) >= 2 && ev.Dialect != domain.DialectArchive {
		// 主标题出现多个不相同年份候选（且无显式目录锁定）
		titleConf -= 0.12
		flags = append(flags, domain.FlagYearConflict)
	}
	if ev.HasMultiSlashTitle && (pm.CNName == "" || pm.ENName == "") {
		titleConf -= 0.10
		flags = append(flags, domain.FlagMultiSlashTitle)
	}
	if ev.ZeroEpSuspected {
		epConf -= 0.20
		flags = append(flags, domain.FlagZeroEpisodeSuspected)
	}
	if pm.Type == domain.MediaTypeTV && pm.BeginSeason == nil && pm.BeginEpisode == nil && pm.TotalEpisode == 0 {
		epConf = 0.55
		flags = append(flags, domain.FlagSeasonEpisodeUnclear)
	}
	// 归档路径带显式 TMDB ID 极高置信
	if pm.ExplicitTMDBID != nil && pm.Title != "" {
		titleConf = 0.99
		epConf = 0.99
	} else if ev.Dialect == domain.DialectArchive && pm.Title != "" && pm.Year != "" {
		titleConf = 0.97
	}
	// 避免未使用 tree
	if len(tree.StaticTokens) > 0 && pm.Title != "" && titleConf < 0.95 && len(flags) == 0 {
		titleConf += 0.03
	}

	if titleConf < 0 {
		titleConf = 0
	} else if titleConf > 1 {
		titleConf = 1
	}
	if epConf < 0 {
		epConf = 0
	} else if epConf > 1 {
		epConf = 1
	}

	overall := titleConf*0.65 + epConf*0.35
	if overall < 0.85 && !containsAmbiguityFlag(flags, domain.FlagLowConfidence) {
		flags = append(flags, domain.FlagLowConfidence)
	}

	pm.TitleConfidence = titleConf
	pm.EpisodeConfidence = epConf
	pm.OverallConfidence = overall
	pm.Confidence = overall
	pm.AmbiguityFlags = flags
}

func flattenNegatedFeatures(n domain.NegatedFeatures) []string {
	var out []string
	if n.NoDIY {
		out = append(out, "NO_DIY")
	}
	if n.NoDV {
		out = append(out, "NO_DV")
	}
	if n.NoHDR {
		out = append(out, "NO_HDR")
	}
	if n.NoChineseSub {
		out = append(out, "NO_ZH_SUB")
	}
	if n.NoEffectSub {
		out = append(out, "NO_EFFECT_SUB")
	}
	if n.NoMandarin {
		out = append(out, "NO_MANDARIN")
	}
	if n.NoCantonese {
		out = append(out, "NO_CANTONESE")
	}
	if n.NoAtmos {
		out = append(out, "NO_ATMOS")
	}
	if n.NoRemux {
		out = append(out, "NO_REMUX")
	}
	return out
}

var (
	// 严格绑定 DV/杜比/Profile/dvhe/BL+ 上下文，与 filter.ClassifyDVProfile 100% 口径一致，防止 Mel Gibson / Persona 5 / 双层巴士误伤
	reArbiterExpP7 = regexp.MustCompile(
		`(?i)(?:^|[^A-Za-z0-9])(?:Profile[\s._\-]*7(?:\.6)?|dv(?:he|h1)[._\-]07(?:[._\-][0-9A-F]{2})?|BL\+EL\+RPU)(?:$|[^A-Za-z0-9])|` +
			`(?:(?:^|[^A-Za-z0-9])(?:DV|DoVi|Dolby[\s._\-]*Vision)|杜比(?:[视視]界)?)[\s._/\-]*(?:P7(?:\.6)?|FEL|MEL)(?:$|[^A-Za-z0-9])|` +
			`(?:^|[^A-Za-z0-9])(?:P7(?:\.6)?|FEL|MEL)[\s._/\-]*(?:DV|DoVi|杜比|BL\+EL)|` +
			`(?:双层|雙層)[\s._/\-]*(?:杜比|DV|DoVi)|` +
			`(?:杜比(?:[视視]界)?|(?:^|[^A-Za-z0-9])(?:DV|DoVi))[\s._/\-]*(?:双层|雙層)`,
	)
	reArbiterExpP8 = regexp.MustCompile(
		`(?i)(?:^|[^A-Za-z0-9])(?:Profile[\s._\-]*8(?:\.[014])?|dv(?:he|h1)[._\-]08(?:[._\-][0-9A-F]{2})?)(?:$|[^A-Za-z0-9])|` +
			`(?:(?:^|[^A-Za-z0-9])(?:DV|DoVi|Dolby[\s._\-]*Vision)|杜比(?:[视視]界)?)[\s._/\-]*P8(?:\.[014])?(?:$|[^A-Za-z0-9])|` +
			`(?:^|[^A-Za-z0-9])P8(?:\.[014])?[\s._/\-]*(?:DV|DoVi|杜比)|` +
			`(?:单层|單層)[\s._/\-]*(?:杜比|DV|DoVi)|` +
			`(?:杜比(?:[视視]界)?|(?:^|[^A-Za-z0-9])(?:DV|DoVi))[\s._/\-]*(?:单层|單層)`,
	)
	reArbiterExpP5 = regexp.MustCompile(
		`(?i)(?:^|[^A-Za-z0-9])(?:Profile[\s._\-]*5(?:\.0)?|dv(?:he|h1)[._\-]05(?:[._\-][0-9A-F]{2})?)(?:$|[^A-Za-z0-9])|` +
			`(?:(?:^|[^A-Za-z0-9])(?:DV|DoVi|Dolby[\s._\-]*Vision)|杜比(?:[视視]界)?)[\s._/\-]*P5(?:\.0)?(?:$|[^A-Za-z0-9])|` +
			`(?:^|[^A-Za-z0-9])P5(?:\.0)?[\s._/\-]*(?:DV|DoVi|杜比)`,
	)
	reArbiterBDEncode = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(?:x[._\-]?265|x[._\-]?264|UHDBD-?Rip|UHDBR-?Rip|BD-?Rip|BR-?Rip|Mini-?BD|Hi10P?|Ma10p|Ma10|mUHD)(?:$|[^A-Za-z0-9])`)
	reArbiterDVWeb    = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])WEB-?(?:DL|RIP)(?:$|[^A-Za-z0-9])|(?:^|[^A-Za-z0-9])WEB[\s._\-]+(?:H[._\-]?265|H265|HEVC|x[._\-]?265|x[._\-]?264|H[._\-]?264|AVC|DDP|DD\+|AAC|AC3|DTS|FLAC|DV|DoVi|HDR)(?:$|[^A-Za-z0-9])`)
	reArbiterSubNoise = regexp.MustCompile(`(?i)(?:并非|並非|不是|不包含|不包括|不含|没有|沒有|未带|未帶|未含|无需|無需|无|無|非|对比|對比|对照|對照|相比|比起|洗自|压自|壓自)[\s:：/._\-]{0,3}(?:UHD[\s._\-]*Blu-?Ray|Blu-?Ray|BDRip|REMUX|WEB-?DL|WEB-?Rip|HDTV|DVDRip|DVD|x[._\-]?265|x[._\-]?264|HEVC|AVC|HDR10\+|HDR10|HDR[\s._\-]*Vivid|HDR|HLG|SDR|Dolby[\s._\-]*Vision|DoVi|DV)\b`)
	reTTGDotEscape    = regexp.MustCompile(`([A-Za-z0-9])\{@\}([0-9])`)
)

func unescapeTTGDotToken(s string) string {
	return reTTGDotEscape.ReplaceAllString(s, "$1.$2")
}

func hasDVUpperToken(s string) bool {
	for i := 0; i+1 < len(s); i++ {
		if (s[i] == 'd' || s[i] == 'D') && (s[i+1] == 'v' || s[i+1] == 'V') {
			return true
		}
	}
	return false
}

func hasHDRUpperToken(s string) bool {
	for i := 0; i+2 < len(s); i++ {
		c0, c1, c2 := s[i], s[i+1], s[i+2]
		if (c0 == 'h' || c0 == 'H') && (c2 == 'r' || c2 == 'R') {
			if c1 == 'd' || c1 == 'D' {
				return true // HDR
			}
		}
		if (c0 == 'h' || c0 == 'H') && (c1 == 'l' || c1 == 'L') && (c2 == 'g' || c2 == 'G') {
			return true // HLG
		}
	}
	return false
}

func hasExplicitDVWordHint(s string) (hasP7, hasP8, hasP5 bool) {
	if s == "" {
		return false, false, false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 {
			if i+5 < len(s) {
				// 双层(E58F8C E5B182) / 雙層(E99B99 E5B1A4) / 单层(E58D95 E5B182) / 單層(E596AE E5B1A4)
				if (c == 0xE5 && s[i+1] == 0x8F && s[i+2] == 0x8C && s[i+3] == 0xE5 && s[i+4] == 0xB1 && s[i+5] == 0x82) ||
					(c == 0xE9 && s[i+1] == 0x9B && s[i+2] == 0x99 && s[i+3] == 0xE5 && s[i+4] == 0xB1 && s[i+5] == 0xA4) {
					hasP7 = true
				} else if (c == 0xE5 && s[i+1] == 0x8D && s[i+2] == 0x95 && s[i+3] == 0xE5 && s[i+4] == 0xB1 && s[i+5] == 0x82) ||
					(c == 0xE5 && s[i+1] == 0x96 && s[i+2] == 0xAE && s[i+3] == 0xE5 && s[i+4] == 0xB1 && s[i+5] == 0xA4) {
					hasP8 = true
				}
			}
			continue
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		switch c {
		case 'p':
			if i+1 < len(s) {
				n := s[i+1]
				if n == '7' {
					hasP7 = true
				} else if n == '8' {
					hasP8 = true
				} else if n == '5' && (i+2 == len(s) || !isASCIIAlphaNum(s[i+2])) {
					if i == 0 || !isASCIIAlphaNum(s[i-1]) ||
						(i >= 2 && (s[i-2] == 'd' || s[i-2] == 'D') && (s[i-1] == 'v' || s[i-1] == 'V')) ||
						(i >= 4 && containsFoldASCII(s[i-4:i], "dovi")) ||
						(i >= 5 && containsFoldASCII(s[i-5:i], "dolby")) {
						hasP5 = true
					}
				} else if i+6 < len(s) && equalsFoldSuffix6(s[i+1:i+7], "rofile") {
					hasP7, hasP8, hasP5 = true, true, true
					return
				}
			}
		case 'd':
			if i+6 < len(s) && (s[i+4] == '.' || s[i+4] == '-' || s[i+4] == '_') && s[i+5] == '0' &&
				(asciiEqualFold3(s[i+1:i+4], 'v', 'h', 'e') || asciiEqualFold3(s[i+1:i+4], 'v', 'h', '1')) {
				switch s[i+6] {
				case '7':
					hasP7 = true
				case '8':
					hasP8 = true
				case '5':
					hasP5 = true
				}
			}
		case 'f':
			if i+2 < len(s) && (s[i+1] == 'e' || s[i+1] == 'E') && (s[i+2] == 'l' || s[i+2] == 'L') {
				hasP7 = true
			}
		case 'm':
			if i+2 < len(s) && (s[i+1] == 'e' || s[i+1] == 'E') && (s[i+2] == 'l' || s[i+2] == 'L') {
				hasP7 = true
			}
		case 'b':
			if i+4 < len(s) && (s[i+1] == 'l' || s[i+1] == 'L') && s[i+2] == '+' && (s[i+3] == 'e' || s[i+3] == 'E') && (s[i+4] == 'l' || s[i+4] == 'L') {
				hasP7 = true
			}
		}
	}
	return hasP7, hasP8, hasP5
}

func equalsFoldSuffix6(s string, lower string) bool {
	if len(s) < 6 {
		return false
	}
	for i := 0; i < 6; i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower[i] {
			return false
		}
	}
	return true
}

func equalsFoldASCII(s, lowerLit string) bool {
	if len(s) != len(lowerLit) {
		return false
	}
	for i := 0; i < len(s); i++ {
		if asciiLowerByte(s[i]) != lowerLit[i] {
			return false
		}
	}
	return true
}

func hasPrefixFoldASCII(s, lowerPrefix string) bool {
	if len(s) < len(lowerPrefix) {
		return false
	}
	for i := 0; i < len(lowerPrefix); i++ {
		if asciiLowerByte(s[i]) != lowerPrefix[i] {
			return false
		}
	}
	return true
}

func isNonFieldEncodeAt(s string, start, end int) bool {
	j := end
	for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
		j++
	}
	if j < len(s) && (s[j] == ':' || (s[j] == 0xEF && j+2 < len(s) && s[j+1] == 0xBC && s[j+2] == 0x9A)) {
		return false
	}
	p := start - 1
	for p >= 0 && (s[p] == ' ' || s[p] == '\t' || s[p] == '.' || s[p] == '_' || s[p] == '-' || s[p] == '/') {
		p--
	}
	if p >= 0 && isASCIIAlphaNum(s[p]) {
		ps := p
		for ps > 0 && isASCIIAlphaNum(s[ps-1]) {
			ps--
		}
		prev := s[ps : p+1]
		if equalsFoldASCII(prev, "video") || equalsFoldASCII(prev, "audio") ||
			equalsFoldASCII(prev, "sub") || equalsFoldASCII(prev, "subtitle") {
			return false
		}
	}
	return true
}

func hasArbiterBDEncodeIn(s string) bool {
	if s == "" {
		return false
	}
	if reArbiterBDEncode.MatchString(s) {
		return true
	}
	// 单独检查非字段标签形式的 Encode（排除 "Video encode: H264" / "Audio encode:"）
	idx := 0
	for {
		pos := indexFoldASCII(s[idx:], "encode")
		if pos < 0 {
			return false
		}
		abs := idx + pos
		end := abs + 6
		leftOK := abs == 0 || !isASCIIAlphaNum(s[abs-1])
		rightOK := end == len(s) || !isASCIIAlphaNum(s[end])
		if leftOK && rightOK && isNonFieldEncodeAt(s, abs, end) {
			return true
		}
		idx = end
	}
}

func hasBoundedTokenFoldASCII(s, tokLower string) bool {
	tLen := len(tokLower)
	sLen := len(s)
	if tLen == 0 || sLen < tLen {
		return false
	}
	first := tokLower[0]
	for i := 0; i <= sLen-tLen; i++ {
		if asciiLowerByte(s[i]) != first {
			continue
		}
		if i > 0 && isASCIIAlphaNum(s[i-1]) {
			continue
		}
		if i+tLen < sLen && isASCIIAlphaNum(s[i+tLen]) {
			continue
		}
		ok := true
		for j := 1; j < tLen; j++ {
			if asciiLowerByte(s[i+j]) != tokLower[j] {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

func hasBoundedAnyFoldASCII(s string, tokens ...string) bool {
	if s == "" {
		return false
	}
	for _, tok := range tokens {
		if hasBoundedTokenFoldASCII(s, tok) {
			return true
		}
	}
	return false
}

func hasPrefixBoundASCII(s string, prefixes ...string) bool {
	if s == "" {
		return false
	}
	sLen := len(s)
	for _, p := range prefixes {
		pLen := len(p)
		if pLen == 0 || sLen < pLen {
			continue
		}
		first := p[0]
		for i := 0; i <= sLen-pLen; i++ {
			if asciiLowerByte(s[i]) != first {
				continue
			}
			if i > 0 && isASCIIAlphaNum(s[i-1]) {
				continue
			}
			if i+pLen < sLen && isASCIILetter(s[i+pLen]) {
				continue
			}
			ok := true
			for j := 1; j < pLen; j++ {
				if asciiLowerByte(s[i+j]) != p[j] {
					ok = false
					break
				}
			}
			if ok {
				return true
			}
		}
	}
	return false
}

type arbiterDVFlags uint32

const (
	advRemux arbiterDVFlags = 1 << iota
	advWebTok
	advWebWord
	advHybrid
	advHDTV
	advDVD
	advBluRay
	advBDRip
	advBD25_50
	advBD66_100_MV
	advBD2160P
	advISO
	advAV1
	advBDEncodeWord
	advHDR
	advNonASCII
	advHEVC
	advH264
	adv4K
	advNon4KPix
	advDiscAudio
	advStrictLossy
	advCompatLossy
	advUHD
	advSeason
	advCompFull
	advVC1MPEG2
)

func scanArbiterDVFlags(s string) arbiterDVFlags {
	var flags arbiterDVFlags
	n := len(s)
	for i := 0; i < n; {
		b := s[i]
		if b >= 0x80 {
			flags |= advNonASCII
			i++
			continue
		}
		if !isASCIIAlphaNum(b) {
			i++
			continue
		}
		start := i
		i++
		for i < n && isASCIIAlphaNum(s[i]) {
			i++
		}
		end := i
		tok := s[start:end]
		tLen := end - start

		// 前缀词界匹配（对齐 hasPrefixBoundASCII：右侧为 !isASCIILetter）
		if tLen >= 3 {
			switch asciiLowerByte(tok[0]) {
			case 'a':
				if hasPrefixFoldASCII(tok, "aac") && (tLen == 3 || !isASCIILetter(tok[3])) {
					flags |= advStrictLossy
				} else if hasPrefixFoldASCII(tok, "ac3") && (tLen == 3 || !isASCIILetter(tok[3])) {
					flags |= advCompatLossy
				} else if hasPrefixFoldASCII(tok, "atmos") && (tLen == 5 || !isASCIILetter(tok[5])) {
					flags |= advDiscAudio
				}
			case 'd':
				if hasPrefixFoldASCII(tok, "ddpa") && (tLen == 4 || !isASCIILetter(tok[4])) {
					flags |= advCompatLossy
				} else if hasPrefixFoldASCII(tok, "ddp") && (tLen == 3 || !isASCIILetter(tok[3])) {
					flags |= advCompatLossy
				} else if (hasPrefixFoldASCII(tok, "dd5") || hasPrefixFoldASCII(tok, "dd2")) && (tLen == 3 || !isASCIILetter(tok[3])) {
					flags |= advCompatLossy
				} else if hasPrefixFoldASCII(tok, "dtshd") && (tLen == 5 || !isASCIILetter(tok[5])) {
					flags |= advDiscAudio
				} else if hasPrefixFoldASCII(tok, "dtsx") && (tLen == 4 || !isASCIILetter(tok[4])) {
					flags |= advDiscAudio
				}
			case 'e':
				if hasPrefixFoldASCII(tok, "eac3") && (tLen == 4 || !isASCIILetter(tok[4])) {
					flags |= advCompatLossy
				}
			case 'l':
				if hasPrefixFoldASCII(tok, "lpcm") && (tLen == 4 || !isASCIILetter(tok[4])) {
					flags |= advDiscAudio
				}
			case 'o':
				if hasPrefixFoldASCII(tok, "opus") && (tLen == 4 || !isASCIILetter(tok[4])) {
					flags |= advStrictLossy
				}
			case 'p':
				if hasPrefixFoldASCII(tok, "pcm") && (tLen == 3 || !isASCIILetter(tok[3])) {
					flags |= advDiscAudio
				}
			case 't':
				if hasPrefixFoldASCII(tok, "truehd") && (tLen == 6 || !isASCIILetter(tok[6])) {
					flags |= advDiscAudio
				}
			}
		}

		// 检查紧随的分隔符复合词（'-', '_', '.', '+', ':'）
		if end < n {
			sep := s[end]
			switch sep {
			case '+':
				if equalsFoldASCII(tok, "dd") && (end+1 == n || !isASCIILetter(s[end+1])) {
					flags |= advCompatLossy
				}
			case ':':
				if equalsFoldASCII(tok, "dts") && end+1 < n && asciiLowerByte(s[end+1]) == 'x' && (end+2 == n || !isASCIILetter(s[end+2])) {
					flags |= advDiscAudio
				}
			case '-', '_', '.':
				if end+1 < n && isASCIIAlphaNum(s[end+1]) {
					e2 := end + 2
					for e2 < n && isASCIIAlphaNum(s[e2]) {
						e2++
					}
					tok2 := s[end+1 : e2]
					compoundConsumed := false
					switch asciiLowerByte(tok[0]) {
					case 'a':
						if sep == '-' && equalsFoldASCII(tok, "ac") && hasPrefixFoldASCII(tok2, "3") && (len(tok2) == 1 || !isASCIILetter(tok2[1])) {
							flags |= advCompatLossy
						}
					case 'b':
						if (sep == '-' || sep == '_') && equalsFoldASCII(tok, "blu") && equalsFoldASCII(tok2, "ray") {
							flags |= advBluRay
							compoundConsumed = true
						} else if (sep == '-' || sep == '_') && equalsFoldASCII(tok, "bd") {
							switch {
							case equalsFoldASCII(tok2, "rip"):
								flags |= advBDRip | advBDEncodeWord
								compoundConsumed = true
							case equalsFoldASCII(tok2, "25") || equalsFoldASCII(tok2, "50"):
								flags |= advBD25_50
								compoundConsumed = true
							case equalsFoldASCII(tok2, "66") || equalsFoldASCII(tok2, "100"):
								flags |= advBD66_100_MV
								compoundConsumed = true
							}
						} else if (sep == '-' || sep == '_') && equalsFoldASCII(tok, "br") && equalsFoldASCII(tok2, "rip") {
							flags |= advBDRip | advBDEncodeWord
							compoundConsumed = true
						}
					case 'd':
						if sep == '-' && equalsFoldASCII(tok, "dts") && hasPrefixFoldASCII(tok2, "hd") && (len(tok2) == 2 || !isASCIILetter(tok2[2])) {
							flags |= advDiscAudio
						} else if (sep == '-' || sep == '_') && equalsFoldASCII(tok, "dvd") && equalsFoldASCII(tok2, "rip") {
							flags |= advDVD
							compoundConsumed = true
						} else if sep == '-' && equalsFoldASCII(tok, "dvb") && equalsFoldASCII(tok2, "rip") {
							// dvb-rip 不在列表内，保持不置位
						}
					case 'e':
						if sep == '-' && equalsFoldASCII(tok, "e") && hasPrefixFoldASCII(tok2, "ac") && (len(tok2) == 2 || !isASCIILetter(tok2[2])) {
							flags |= advCompatLossy
						}
					case 'h':
						if equalsFoldASCII(tok, "h") {
							if equalsFoldASCII(tok2, "265") {
								flags |= advHEVC
								compoundConsumed = true
							} else if equalsFoldASCII(tok2, "264") {
								flags |= advH264
								compoundConsumed = true
							}
						} else if equalsFoldASCII(tok, "hd") {
							if (sep == '-' || sep == '_') && equalsFoldASCII(tok2, "dvd") {
								flags |= advDVD
								compoundConsumed = true
							} else if sep == '-' && equalsFoldASCII(tok2, "rip") {
								flags |= advDVD
								compoundConsumed = true
							}
						}
					case 'm':
						if (sep == '-' || sep == '_') && equalsFoldASCII(tok, "mini") && equalsFoldASCII(tok2, "bd") {
							flags |= advBDRip | advBDEncodeWord
							compoundConsumed = true
						} else if equalsFoldASCII(tok, "mpeg") && equalsFoldASCII(tok2, "2") {
							flags |= advVC1MPEG2
							compoundConsumed = true
						}
					case 't':
						if sep == '-' && equalsFoldASCII(tok, "tv") && equalsFoldASCII(tok2, "rip") {
							flags |= advDVD
							compoundConsumed = true
						}
					case 'u':
						if sep == '-' && (equalsFoldASCII(tok, "uhdbd") || equalsFoldASCII(tok, "uhdbr")) && equalsFoldASCII(tok2, "rip") {
							flags |= advBDEncodeWord
							compoundConsumed = true
						}
					case 'v':
						if equalsFoldASCII(tok, "vc") && equalsFoldASCII(tok2, "1") {
							flags |= advVC1MPEG2
							compoundConsumed = true
						} else if sep == '_' && equalsFoldASCII(tok, "video") && equalsFoldASCII(tok2, "ts") {
							flags |= advDVD
							compoundConsumed = true
						}
					case 'w':
						if equalsFoldASCII(tok, "web") && (equalsFoldASCII(tok2, "dl") || equalsFoldASCII(tok2, "rip")) {
							flags |= advWebTok
							compoundConsumed = true
						}
					case 'x':
						if equalsFoldASCII(tok, "x") && (equalsFoldASCII(tok2, "265") || equalsFoldASCII(tok2, "264")) {
							flags |= advBDEncodeWord
							compoundConsumed = true
						}
					}
					if compoundConsumed {
						i = e2
						continue
					}
				}
			}
		}

		if tLen < 2 || tLen > 9 {
			continue
		}
		switch asciiLowerByte(tok[0]) {
		case '1':
			if equalsFoldASCII(tok, "1080p") || equalsFoldASCII(tok, "1080i") {
				flags |= advNon4KPix
			}
		case '2':
			if equalsFoldASCII(tok, "2160p") || equalsFoldASCII(tok, "2160i") {
				flags |= adv4K
			}
		case '3':
			if equalsFoldASCII(tok, "3840x2160") {
				flags |= adv4K
			}
		case '4':
			if equalsFoldASCII(tok, "4k") || equalsFoldASCII(tok, "4320p") {
				flags |= adv4K
			} else if equalsFoldASCII(tok, "480p") {
				flags |= advNon4KPix
			}
		case '5':
			if equalsFoldASCII(tok, "576p") {
				flags |= advNon4KPix
			}
		case '7':
			if equalsFoldASCII(tok, "720p") {
				flags |= advNon4KPix
			}
		case 'a':
			if equalsFoldASCII(tok, "av1") {
				flags |= advAV1
			} else if equalsFoldASCII(tok, "avc") {
				flags |= advH264
			}
		case 'b':
			switch {
			case equalsFoldASCII(tok, "bluray"):
				flags |= advBluRay
			case equalsFoldASCII(tok, "bdremux"):
				flags |= advRemux
			case equalsFoldASCII(tok, "bdrip") || equalsFoldASCII(tok, "brrip"):
				flags |= advBDRip | advBDEncodeWord
			case equalsFoldASCII(tok, "bdmv") || equalsFoldASCII(tok, "bd66") || equalsFoldASCII(tok, "bd100"):
				flags |= advBD66_100_MV
			case equalsFoldASCII(tok, "bd25") || equalsFoldASCII(tok, "bd50"):
				flags |= advBD25_50
			case equalsFoldASCII(tok, "bd2160p"):
				flags |= advBD2160P | adv4K
			}
		case 'c':
			if equalsFoldASCII(tok, "complete") {
				flags |= advCompFull
			}
		case 'd':
			if equalsFoldASCII(tok, "dvd") || equalsFoldASCII(tok, "dvd5") || equalsFoldASCII(tok, "dvd9") ||
				equalsFoldASCII(tok, "dvdrip") || equalsFoldASCII(tok, "dsr") || equalsFoldASCII(tok, "dvbrip") {
				flags |= advDVD
			}
		case 'e':
			if equalsFoldASCII(tok, "encode") && isNonFieldEncodeAt(s, start, end) {
				flags |= advBDEncodeWord
			}
		case 'f':
			if equalsFoldASCII(tok, "full") {
				flags |= advCompFull
			}
		case 'h':
			switch {
			case equalsFoldASCII(tok, "hybrid"):
				flags |= advHybrid
			case equalsFoldASCII(tok, "hdtv") || equalsFoldASCII(tok, "hdtvraw"):
				flags |= advHDTV
			case equalsFoldASCII(tok, "hddvd") || equalsFoldASCII(tok, "hdtvrip") || equalsFoldASCII(tok, "hdrip"):
				flags |= advDVD
			case equalsFoldASCII(tok, "hdr") || equalsFoldASCII(tok, "hdr10") || equalsFoldASCII(tok, "hdr10p") ||
				equalsFoldASCII(tok, "hdr10plus") || equalsFoldASCII(tok, "hdrvivid") || equalsFoldASCII(tok, "hlg"):
				flags |= advHDR
			case equalsFoldASCII(tok, "hevc") || equalsFoldASCII(tok, "h265"):
				flags |= advHEVC
			case equalsFoldASCII(tok, "h264"):
				flags |= advH264
			case equalsFoldASCII(tok, "hi10p") || equalsFoldASCII(tok, "hi10"):
				flags |= advBDEncodeWord
			}
		case 'i':
			if equalsFoldASCII(tok, "iso") {
				flags |= advISO
			}
		case 'm':
			if equalsFoldASCII(tok, "minibd") {
				flags |= advBDRip | advBDEncodeWord
			} else if equalsFoldASCII(tok, "ma10p") || equalsFoldASCII(tok, "ma10") || equalsFoldASCII(tok, "muhd") {
				flags |= advBDEncodeWord
			} else if equalsFoldASCII(tok, "mpeg2") || equalsFoldASCII(tok, "mvc") {
				flags |= advVC1MPEG2
			}
		case 'p':
			if equalsFoldASCII(tok, "pdtv") {
				flags |= advDVD
			}
		case 'r':
			if equalsFoldASCII(tok, "remux") {
				flags |= advRemux
			}
		case 's':
			if tok[1] >= '0' && tok[1] <= '9' {
				flags |= advSeason
			} else if equalsFoldASCII(tok, "season") {
				flags |= advSeason
			} else if equalsFoldASCII(tok, "satrip") || equalsFoldASCII(tok, "svcd") {
				flags |= advDVD
			}
		case 't':
			if equalsFoldASCII(tok, "tvrip") {
				flags |= advDVD
			}
		case 'u':
			switch {
			case equalsFoldASCII(tok, "uhdremux"):
				flags |= advRemux
			case equalsFoldASCII(tok, "uhdtv"):
				flags |= advHDTV
			case equalsFoldASCII(tok, "uhdbdrip") || equalsFoldASCII(tok, "uhdbrrip"):
				flags |= advBDRip | advBDEncodeWord
			case equalsFoldASCII(tok, "uhd") || equalsFoldASCII(tok, "ultrahd"):
				flags |= advUHD
			}
		case 'v':
			if equalsFoldASCII(tok, "vcd") {
				flags |= advDVD
			} else if equalsFoldASCII(tok, "vc1") {
				flags |= advVC1MPEG2
			}
		case 'w':
			if equalsFoldASCII(tok, "webdl") || equalsFoldASCII(tok, "webrip") {
				flags |= advWebTok
			} else if equalsFoldASCII(tok, "web") {
				flags |= advWebWord
			}
		case 'x':
			if equalsFoldASCII(tok, "x265") || equalsFoldASCII(tok, "x264") {
				flags |= advBDEncodeWord
			}
		}
	}
	return flags
}

func hasArbiterSubNoiseHint(s string) bool {
	n := len(s)
	for i := 0; i < n; {
		b := s[i]
		if b >= 0xE4 && b <= 0xE9 && i+2 < n {
			b1, b2 := s[i+1], s[i+2]
			switch b {
			case 0xE4:
				if b1 == 0xB8 && ((b2 == 0x8D && i+5 < n) || (b2 == 0xA6 && i+5 < n)) {
					if b2 == 0x8D {
						n0, n1, n2 := s[i+3], s[i+4], s[i+5]
						if (n0 == 0xE6 && n1 == 0x98 && n2 == 0xAF) ||
							(n0 == 0xE5 && ((n1 == 0x8C && n2 == 0x85) || (n1 == 0x90 && n2 == 0xAB))) {
							return true
						}
					} else if s[i+3] == 0xE9 && s[i+4] == 0x9D && s[i+5] == 0x9E {
						return true
					}
				}
			case 0xE5:
				if i+5 < n {
					n0, n1, n2 := s[i+3], s[i+4], s[i+5]
					if (b1 == 0xB9 && b2 == 0xB6 && n0 == 0xE9 && n1 == 0x9D && n2 == 0x9E) ||
						(b1 == 0x8E && b2 == 0x8B && n0 == 0xE8 && n1 == 0x87 && n2 == 0xAA) ||
						(b1 == 0xA3 && b2 == 0x93 && n0 == 0xE8 && n1 == 0x87 && n2 == 0xAA) ||
						(b1 == 0xAF && b2 == 0xB9 && n0 == 0xE6 && n1 == 0xAF && n2 == 0x94) ||
						(b1 == 0xAF && b2 == 0xB9 && n0 == 0xE7 && n1 == 0x85 && n2 == 0xA7) ||
						(b1 == 0xB0 && b2 == 0x8D && n0 == 0xE6 && n1 == 0xAF && n2 == 0x94) ||
						(b1 == 0xB0 && b2 == 0x8D && n0 == 0xE7 && n1 == 0x85 && n2 == 0xA7) {
						return true
					}
				}
			case 0xE6:
				if b1 == 0x97 && b2 == 0xA0 {
					return true
				}
				if i+5 < n {
					n0, n1, n2 := s[i+3], s[i+4], s[i+5]
					if (b1 == 0x9C && b2 == 0xAA && ((n0 == 0xE5 && n1 == 0xB8 && (n2 == 0xA6 || n2 == 0xB6)) || (n0 == 0xE5 && n1 == 0x90 && n2 == 0xAB))) ||
						(b1 == 0xAF && b2 == 0x94 && !(i >= 3 && s[i-3] == 0xE6 && s[i-2] == 0x9D && s[i-1] == 0x9C) && n0 == 0xE8 && n1 == 0xB5 && n2 == 0xB7) ||
						(b1 == 0xB2 && (b2 == 0xA1 || b2 == 0x92) && n0 == 0xE6 && n1 == 0x9C && n2 == 0x89) ||
						(b1 == 0xB4 && b2 == 0x97 && n0 == 0xE8 && n1 == 0x87 && n2 == 0xAA) {
						return true
					}
				}
			case 0xE7:
				if (b1 == 0x84 && b2 == 0xA1) || (b1 == 0x9B && b2 == 0xB8 && i+5 < n && s[i+3] == 0xE6 && s[i+4] == 0xAF && s[i+5] == 0x94) {
					return true
				}
			case 0xE9:
				if b1 == 0x9D && b2 == 0x9E {
					return true
				}
			}
			i += 3
			continue
		}
		i++
	}
	return false
}

// inferParsedDVProfile 轻量零回溯推导 ParsedMedia.DVProfile（与 L2 filter.ClassifyDVProfile 边界 100% 一致，遵守 DAG 不导包）。
func inferParsedDVProfile(pm *domain.ParsedMedia, subHasDV bool) string {
	if pm == nil || pm.Negated.NoDV {
		return ""
	}
	hasDV := subHasDV || hasDVUpperToken(pm.DynamicRange) || hasDVUpperToken(pm.ResourceEffect)
	if !hasDV {
		return ""
	}
	cleanSub := pm.Subtitle
	if cleanSub != "" && hasArbiterSubNoiseHint(cleanSub) && reArbiterSubNoise.MatchString(cleanSub) {
		cleanSub = reArbiterSubNoise.ReplaceAllString(cleanSub, " ")
	}
	tP7, tP8, tP5 := hasExplicitDVWordHint(pm.OrgString)
	var sP7, sP8, sP5 bool
	if cleanSub != "" {
		sP7, sP8, sP5 = hasExplicitDVWordHint(cleanSub)
	}
	var p7, p8, p5 bool
	if tP7 || sP7 {
		p7 = (tP7 && reArbiterExpP7.MatchString(pm.OrgString)) || (sP7 && reArbiterExpP7.MatchString(cleanSub))
	}
	if tP8 || sP8 {
		p8 = (tP8 && reArbiterExpP8.MatchString(pm.OrgString)) || (sP8 && reArbiterExpP8.MatchString(cleanSub))
	}
	if tP5 || sP5 {
		p5 = (tP5 && reArbiterExpP5.MatchString(pm.OrgString)) || (sP5 && reArbiterExpP5.MatchString(cleanSub))
	}
	if !p7 && !p8 && !p5 && cleanSub != "" && (tP7 || sP7 || tP8 || sP8 || tP5 || sP5) {
		combined := pm.OrgString + " " + cleanSub
		if tP7 || sP7 {
			p7 = reArbiterExpP7.MatchString(combined)
		}
		if tP8 || sP8 {
			p8 = reArbiterExpP8.MatchString(combined)
		}
		if tP5 || sP5 {
			p5 = reArbiterExpP5.MatchString(combined)
		}
	}

	if p7 && !p8 && !p5 {
		return "DVP7"
	}
	if p8 && !p7 && !p5 {
		return "DVP8"
	}
	if p5 && !p8 && !p7 {
		return "DVP5"
	}
	if p7 || p8 || p5 {
		return "GRAY"
	}

	title := pm.OrgString
	tFlags := scanArbiterDVFlags(title)
	var sFlags arbiterDVFlags
	if cleanSub != "" {
		sFlags = scanArbiterDVFlags(cleanSub)
	}
	allFlags := tFlags | sFlags

	hasTitleRemux := (tFlags & advRemux) != 0
	hasRemux := hasTitleRemux || (!pm.Negated.NoRemux && (containsFoldASCII(pm.ResourceType, "remux") || (sFlags&advRemux) != 0))
	hasWebRegex := (tFlags&advWebWord) != 0 && reArbiterDVWeb.MatchString(title)
	hasWeb := containsFoldASCII(pm.ResourceType, "web") || hasWebRegex || ((tFlags&advWebTok) != 0 && reArbiterDVWeb.MatchString(title))
	hasTitleWeb := (tFlags&advWebTok) != 0 || hasWebRegex
	hasHybrid := strings.Contains(pm.Edition, "HYBRID") || (allFlags&advHybrid) != 0
	hasHDTV := containsFoldASCII(pm.ResourceType, "hdtv") || (allFlags&advHDTV) != 0
	hasDVD := containsFoldASCII(pm.ResourceType, "dvd") || containsFoldASCII(pm.ResourceType, "tvrip") || containsFoldASCII(pm.ResourceType, "hdrip") ||
		(allFlags&advDVD) != 0

	hasTitleBluRay := (tFlags & advBluRay) != 0
	hasBluRay := hasTitleBluRay || containsFoldASCII(pm.ResourceType, "bluray") || (sFlags&advBluRay) != 0
	hasTitleBDRipTok := (tFlags & advBDRip) != 0
	hasBDRipTok := containsFoldASCII(pm.ResourceType, "bdrip") || (allFlags&advBDRip) != 0

	hasTitleDiscMedia := ((tFlags&(advBD25_50|advBD66_100_MV)) != 0 ||
		(hasTitleBluRay && (tFlags&advISO) != 0)) && !hasTitleBDRipTok
	hasBDDisc := ((allFlags&(advBD25_50|advBD66_100_MV)) != 0 ||
		(hasBluRay && (allFlags&advISO) != 0)) && !hasBDRipTok

	hasAV1 := containsFoldASCII(pm.VideoEncode, "av1") || (allFlags&advAV1) != 0
	hasBDEncode := containsFoldASCII(pm.VideoEncode, "x265") ||
		containsFoldASCII(pm.VideoEncode, "x264") ||
		hasBDRipTok ||
		(allFlags&advBDEncodeWord) != 0 ||
		(hasBluRay && hasAV1 && !hasBDDisc)

	hasTitleBDGuard := hasTitleBluRay || hasTitleDiscMedia || (tFlags&(advBD66_100_MV|advBD2160P)) != 0
	hasBDGuard := hasTitleBDGuard
	if !hasTitleWeb {
		hasBDGuard = hasBDGuard || hasBDDisc || hasBluRay || (sFlags&(advBD66_100_MV|advBD2160P)) != 0
	}

	hasHDR := !pm.Negated.NoHDR && (hasHDRUpperToken(pm.ResourceEffect) || hasHDRUpperToken(pm.DynamicRange) ||
		(allFlags&advHDR) != 0 ||
		((allFlags&advNonASCII) != 0 && (strings.Contains(title, "菁彩HDR") || (cleanSub != "" && strings.Contains(cleanSub, "菁彩HDR")))))

	// 与 filter/dv.go 一致的严格互斥三分支
	isDiscHeuristic := false
	if (hasTitleRemux || hasTitleBDRipTok || hasTitleWeb) && !hasTitleDiscMedia {
		isDiscHeuristic = false
	} else if !hasBDEncode && !hasRemux && !hasWeb && !hasHDTV && !hasDVD {
		if hasBDDisc {
			isDiscHeuristic = true
		} else if hasBluRay {
			hasHEVC := containsFoldASCII(pm.VideoEncode, "hevc") || containsFoldASCII(pm.VideoEncode, "h265") || containsFoldASCII(pm.VideoEncode, "h.265") ||
				(allFlags&advHEVC) != 0
			has4K := pm.ResourcePix == "2160p" || pm.ResourcePix == "4320p" || (allFlags&adv4K) != 0
			hasNon4KPix := pm.ResourcePix == "1080p" || pm.ResourcePix == "1080i" || pm.ResourcePix == "720p" || pm.ResourcePix == "480p" ||
				(allFlags&advNon4KPix) != 0
			isNon4KHEVC := hasHEVC && hasNon4KPix && !has4K
			if !isNon4KHEVC {
				hasDiscAudio := containsFoldASCII(pm.AudioEncode, "truehd") || containsFoldASCII(pm.AudioEncode, "dts-hd") ||
					containsFoldASCII(pm.AudioEncode, "dts:x") || containsFoldASCII(pm.AudioEncode, "lpcm") || containsFoldASCII(pm.AudioEncode, "pcm") ||
					(allFlags&advDiscAudio) != 0
				hasStrictLossy := !hasDiscAudio && (allFlags&advStrictLossy) != 0
				hasCompatLossy := !hasDiscAudio && (allFlags&advCompatLossy) != 0
				hasLossyOnlyAudio := hasStrictLossy || (hasCompatLossy && (has4K || hasHEVC || (allFlags&advUHD) != 0))
				if !hasLossyOnlyAudio {
					hasH264 := containsFoldASCII(pm.VideoEncode, "h264") || containsFoldASCII(pm.VideoEncode, "avc") || containsFoldASCII(pm.VideoEncode, "h.264") ||
						(allFlags&advH264) != 0
					hasVC1MPEG2 := containsFoldASCII(pm.VideoEncode, "vc-1") || containsFoldASCII(pm.VideoEncode, "mpeg-2") || containsFoldASCII(pm.VideoEncode, "mvc") ||
						(allFlags&advVC1MPEG2) != 0
					hasSeasonTag := pm.BeginSeason != nil || (allFlags&advSeason) != 0
					hasDiscCompFull := (allFlags&advCompFull) != 0 && !hasSeasonTag
					if !hasDiscCompFull && (allFlags&advCompFull) != 0 {
						scanAll := title
						if cleanSub != "" {
							scanAll = title + " " + cleanSub
						}
						hasDiscCompFull = containsFoldASCII(scanAll, "complete.bluray") || containsFoldASCII(scanAll, "complete.uhd") ||
							containsFoldASCII(scanAll, "complete bluray") || containsFoldASCII(scanAll, "complete uhd") ||
							containsFoldASCII(scanAll, "full.bluray") || containsFoldASCII(scanAll, "full bluray")
					}
					if (hasHEVC && !isNon4KHEVC) || hasH264 || hasDiscCompFull || hasVC1MPEG2 || hasDiscAudio {
						isDiscHeuristic = true
					}
				}
			}
		}
	}

	isP8 := (hasWeb && hasHDR && !hasRemux) ||
		(hasWeb && hasHybrid && !hasRemux) ||
		(hasBDEncode && !hasWeb && !hasRemux && !hasBDDisc && !hasHDTV && !hasDVD)
	isP7 := (hasRemux && !hasHybrid && !hasWeb) || (!hasHybrid && isDiscHeuristic)
	isP5 := hasWeb && !hasHDR && !hasHybrid && !hasRemux && !hasBDGuard

	hitCount := 0
	if isP8 {
		hitCount++
	}
	if isP7 {
		hitCount++
	}
	if isP5 {
		hitCount++
	}
	if hitCount != 1 {
		return "GRAY"
	}
	switch {
	case isP8:
		return "DVP8"
	case isP7:
		return "DVP7"
	default:
		return "DVP5"
	}
}

func containsAmbiguityFlag(flags []domain.AmbiguityFlag, target domain.AmbiguityFlag) bool {
	for _, f := range flags {
		if f == target {
			return true
		}
	}
	return false
}

var (
	customMarkerRegexCache       sync.Map // pattern -> compiledCustomMarker
	customMarkerRegexCacheMu     sync.Mutex
	customMarkerRegexCacheRing   []string
	customMarkerRegexCacheCursor int

	// 仅用于 customization 匹配文本副本的分组符号边界归一，绝不修改 ParsedMedia 其它字段。
	customizeBoundaryReplacer = strings.NewReplacer(
		"[", " ", "]", " ", "(", " ", ")", " ",
		"{", " ", "}", " ", "【", " ", "】", " ",
		"<", " ", ">", " ", "《", " ", "》", " ",
	)
)

const maxCustomMarkerRegexCache = 512

const (
	custLangSC uint8 = 1 << iota // 简体
	custLangTC                   // 繁体
	custLangJP                   // 日语
	custLangEN                   // 英语
	custLangZH                   // 泛中文（中字/中文）
)

var (
	// 裸语言标记表：不带承载方式词的泛称，可被同语言维度且带承载方式的更具体标记覆盖。
	customizationBareLanguageAxes = map[string]uint8{
		"简体": custLangSC,
		"簡體": custLangSC,
		"简中": custLangSC,
		"簡中": custLangSC,
		"繁体": custLangTC,
		"繁體": custLangTC,
		"繁中": custLangTC,
		"简繁": custLangSC | custLangTC,
		"簡繁": custLangSC | custLangTC,
		"简日": custLangSC | custLangJP,
		"簡日": custLangSC | custLangJP,
		"繁日": custLangTC | custLangJP,
		"中日": custLangZH | custLangJP,
		"简英": custLangSC | custLangEN,
		"簡英": custLangSC | custLangEN,
		"繁英": custLangTC | custLangEN,
		"中英": custLangZH | custLangEN,
		"中字": custLangZH,
		"中文": custLangZH,
	}

	// 承载方式提示词：标识比裸语言更具体的字幕标记（简体内嵌 + 繁体内嵌均含承载词，互不覆盖）。
	customizationCarrierHints = []string{
		"内封", "內封",
		"内嵌", "內嵌",
		"外挂", "外掛",
		"双", "雙",
		"特效",
		"官字",
		"硬字幕", "软字幕", "軟字幕",
		"硬字", "软字", "軟字",
	}
)

// normalizeCustomizationBoundaries 将分组符号归一为空格，解决紧贴 ][ / () / 【】 导致词边界失效的问题。
func normalizeCustomizationBoundaries(text string) string {
	if text == "" {
		return text
	}
	return customizeBoundaryReplacer.Replace(text)
}

func markerContainsExplicitBracket(raw string) bool {
	if strings.Contains(raw, `\[`) || strings.Contains(raw, `\]`) ||
		strings.Contains(raw, `\(`) || strings.Contains(raw, `\)`) ||
		strings.Contains(raw, `\{`) || strings.Contains(raw, `\}`) ||
		strings.ContainsAny(raw, "【】《》") {
		return true
	}
	if (strings.Contains(raw, "<") || strings.Contains(raw, ">")) && !strings.Contains(raw, "(?<") {
		return true
	}
	return false
}

func hasCustomizationCarrier(s string) bool {
	for _, hint := range customizationCarrierHints {
		if strings.Contains(s, hint) {
			return true
		}
	}
	return false
}

func customizationMarkerLangAxes(s string) uint8 {
	if axes, ok := customizationBareLanguageAxes[s]; ok {
		if axes&(custLangSC|custLangTC) != 0 {
			axes |= custLangZH
		}
		return axes
	}
	var axes uint8
	if strings.Contains(s, "简体") || strings.Contains(s, "簡體") || strings.Contains(s, "简中") || strings.Contains(s, "簡中") {
		axes |= custLangSC
	}
	if strings.Contains(s, "繁体") || strings.Contains(s, "繁體") || strings.Contains(s, "繁中") {
		axes |= custLangTC
	}
	if strings.Contains(s, "简繁") || strings.Contains(s, "簡繁") {
		axes |= custLangSC | custLangTC
	}
	if strings.Contains(s, "简日") || strings.Contains(s, "簡日") {
		axes |= custLangSC | custLangJP
	}
	if strings.Contains(s, "繁日") {
		axes |= custLangTC | custLangJP
	}
	if strings.Contains(s, "中日") {
		axes |= custLangZH | custLangJP
	}
	if strings.Contains(s, "简英") || strings.Contains(s, "簡英") {
		axes |= custLangSC | custLangEN
	}
	if strings.Contains(s, "繁英") {
		axes |= custLangTC | custLangEN
	}
	if strings.Contains(s, "中英") {
		axes |= custLangZH | custLangEN
	}
	if strings.Contains(s, "简繁日") || strings.Contains(s, "簡繁日") {
		axes |= custLangSC | custLangTC | custLangJP
	}
	if strings.Contains(s, "简繁英") || strings.Contains(s, "簡繁英") {
		axes |= custLangSC | custLangTC | custLangEN
	}
	if strings.Contains(s, "中字") || strings.Contains(s, "中文") {
		axes |= custLangZH
	}
	if axes&(custLangSC|custLangTC) != 0 {
		axes |= custLangZH
	}
	return axes
}

func isASCIIOnlyString(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

func isASCIILetterByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// containsASCIIWordBounded 区分大小写检查纯 ASCII 标记是否以非字母边界出现在更长标记中，
// 避免 DVD 误覆盖 DV、BDRip 误覆盖 BD、Atmos 误覆盖 AT。
func containsASCIIWordBounded(haystack, needle string) bool {
	if needle == "" || len(needle) >= len(haystack) {
		return false
	}
	start := 0
	for start < len(haystack) {
		idx := strings.Index(haystack[start:], needle)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(needle)
		leftOK := pos == 0 || !isASCIILetterByte(haystack[pos-1])
		rightOK := end == len(haystack) || !isASCIILetterByte(haystack[end])
		if leftOK && rightOK {
			return true
		}
		start = pos + 1
	}
	return false
}

// customizationMarkerCovers 判断 other 是否在字面包含或语言维度上严格覆盖 h。
func customizationMarkerCovers(other, h string) bool {
	if other == h || h == "" || other == "" {
		return false
	}
	// 1. 字面包含：other 比 h 长且完整包含 h（英文区分大小写并校验字母边界）
	if len(other) > len(h) {
		if isASCIIOnlyString(h) {
			if containsASCIIWordBounded(other, h) {
				return true
			}
		} else if strings.Contains(other, h) {
			return true
		}
	}
	// 2. 同语言维度更具体：h 为裸语言泛称，other 覆盖其全部语言轴且带承载方式词
	bareAxes, isBare := customizationBareLanguageAxes[h]
	if isBare && hasCustomizationCarrier(other) {
		otherAxes := customizationMarkerLangAxes(other)
		if otherAxes != 0 && (otherAxes&bareAxes) == bareAxes {
			return true
		}
	}
	return false
}

// dropCoveredLanguageMarkers 去掉语言维度已被更具体标记覆盖的冗余泛称，保留合法双语并存（如 简体内嵌 + 繁体内嵌）。
func dropCoveredLanguageMarkers(hits []string) ([]string, bool) {
	if len(hits) <= 1 {
		return hits, false
	}
	kept := make([]string, 0, len(hits))
	changed := false
	for i, h := range hits {
		drop := false
		for j, other := range hits {
			if i == j || other == h {
				continue
			}
			if customizationMarkerCovers(other, h) {
				drop = true
				break
			}
		}
		if drop {
			changed = true
			continue
		}
		kept = append(kept, h)
	}
	return kept, changed
}

func matchSingleCompiledCustomMarker(cm compiledCustomMarker, normText, rawText string, lowNorm, lowRaw *string) string {
	if cm.re != nil {
		if loc := strings.TrimSpace(cm.re.FindString(normText)); loc != "" {
			return loc
		}
		if normText != rawText && cm.explicitBracket {
			if loc := strings.TrimSpace(cm.re.FindString(rawText)); loc != "" {
				return loc
			}
		}
		return ""
	}
	if cm.re2 != nil {
		if m, err := cm.re2.FindStringMatch(normText); err == nil && m != nil {
			if loc := strings.TrimSpace(m.String()); loc != "" {
				return loc
			}
		}
		if normText != rawText && cm.explicitBracket {
			if m, err := cm.re2.FindStringMatch(rawText); err == nil && m != nil {
				if loc := strings.TrimSpace(m.String()); loc != "" {
					return loc
				}
			}
		}
		return ""
	}
	if cm.lowRaw != "" {
		if *lowNorm == "" {
			*lowNorm = strings.ToLower(normText)
		}
		if strings.Contains(*lowNorm, cm.lowRaw) {
			return cm.raw
		}
		if normText != rawText && strings.ContainsAny(cm.raw, "[](){}【】<>《》") {
			if *lowRaw == "" {
				*lowRaw = strings.ToLower(rawText)
			}
			if strings.Contains(*lowRaw, cm.lowRaw) {
				return cm.raw
			}
		}
	}
	return ""
}

func matchCompiledCustomization(text string, markers []compiledCustomMarker) string {
	if text == "" || len(markers) == 0 {
		return ""
	}
	normText := normalizeCustomizationBoundaries(text)
	var hits []string
	var lowNorm, lowRaw string
	for _, cm := range markers {
		if hit := matchSingleCompiledCustomMarker(cm, normText, text, &lowNorm, &lowRaw); hit != "" {
			hits = appendUnique(hits, hit)
		}
	}
	if len(hits) > 1 {
		hits, _ = dropCoveredLanguageMarkers(hits)
	}
	return strings.Join(hits, ".")
}

func matchCustomization(text string, markers []string) string {
	if text == "" || len(markers) == 0 {
		return ""
	}
	normText := normalizeCustomizationBoundaries(text)
	var hits []string
	var lowNorm, lowRaw string
	for _, raw := range markers {
		m := strings.TrimSpace(raw)
		if m == "" || strings.HasPrefix(m, "#") {
			continue
		}
		var cm compiledCustomMarker
		if v, ok := customMarkerRegexCache.Load(m); ok {
			cm = v.(compiledCustomMarker)
		} else {
			if hasOverlayReDoSRisk(m) {
				continue
			}
			cm = compileSingleCustomMarker(m)
			customMarkerRegexCacheMu.Lock()
			if _, exists := customMarkerRegexCache.Load(m); !exists {
				if customMarkerRegexCacheRing == nil {
					customMarkerRegexCacheRing = make([]string, 0, maxCustomMarkerRegexCache)
				}
				if len(customMarkerRegexCacheRing) >= maxCustomMarkerRegexCache {
					customMarkerRegexCache.Delete(customMarkerRegexCacheRing[customMarkerRegexCacheCursor])
					customMarkerRegexCacheRing[customMarkerRegexCacheCursor] = m
					customMarkerRegexCacheCursor++
					if customMarkerRegexCacheCursor >= maxCustomMarkerRegexCache {
						customMarkerRegexCacheCursor = 0
					}
				} else {
					customMarkerRegexCacheRing = append(customMarkerRegexCacheRing, m)
				}
				customMarkerRegexCache.Store(m, cm)
			}
			customMarkerRegexCacheMu.Unlock()
		}
		if hit := matchSingleCompiledCustomMarker(cm, normText, text, &lowNorm, &lowRaw); hit != "" {
			hits = appendUnique(hits, hit)
		}
	}
	if len(hits) > 1 {
		hits, _ = dropCoveredLanguageMarkers(hits)
	}
	return strings.Join(hits, ".")
}

// FormatSeasonString 将 BeginSeason / EndSeason 格式化为标准 MoviePilot 季串（如 "S01" / "S01-S02" / ""）。
// 电视剧有明确集号但缺省季号时对齐老版默认补 "S01"。
func FormatSeasonString(pm *domain.ParsedMedia) string {
	if pm == nil {
		return ""
	}
	if pm.BeginSeason == nil {
		if pm.Type == domain.MediaTypeTV && pm.BeginEpisode != nil {
			return "S01"
		}
		return ""
	}
	b := *pm.BeginSeason
	if pm.EndSeason != nil && *pm.EndSeason > b {
		return formatSNum(b) + "-" + formatSNum(*pm.EndSeason)
	}
	return formatSNum(b)
}

// FormatEpisodeString 将 BeginEpisode / EndEpisode 格式化为标准 MoviePilot 集串（如 "E01" / "E01-E12" / ""）。
func FormatEpisodeString(pm *domain.ParsedMedia) string {
	if pm == nil || pm.BeginEpisode == nil {
		return ""
	}
	b := *pm.BeginEpisode
	crossSeason := pm.BeginSeason != nil && pm.EndSeason != nil && *pm.EndSeason > *pm.BeginSeason
	if pm.EndEpisode != nil && (*pm.EndEpisode > b || crossSeason) {
		return formatENum(b) + "-" + formatENum(*pm.EndEpisode)
	}
	return formatENum(b)
}

// FormatSeasonEpisode 将季集拼为标准 "S01E01" / "S01E01-E02" 供模板渲染。
func FormatSeasonEpisode(pm *domain.ParsedMedia) string {
	if pm == nil {
		return ""
	}
	if pm.BeginEpisode == nil {
		return FormatSeasonString(pm)
	}
	beginSeason := 1
	if pm.BeginSeason != nil {
		beginSeason = *pm.BeginSeason
	}
	beginEpisode := *pm.BeginEpisode
	endSeason := beginSeason
	if pm.EndSeason != nil && *pm.EndSeason > endSeason {
		endSeason = *pm.EndSeason
	}
	beginPoint := formatSeasonEpisodePoint(beginSeason, beginEpisode)
	if endSeason > beginSeason {
		if pm.EndEpisode == nil {
			return beginPoint + "-" + formatSNum(endSeason)
		}
		return beginPoint + "-" + formatSeasonEpisodePoint(endSeason, *pm.EndEpisode)
	}
	if pm.EndEpisode == nil || *pm.EndEpisode <= beginEpisode {
		return beginPoint
	}
	return beginPoint + "-" + formatENum(*pm.EndEpisode)
}

func formatSeasonEpisodePoint(season, episode int) string {
	if season >= 0 && season < len(fmtSETable) && episode >= 0 && episode < len(fmtSETable[0]) {
		if value := fmtSETable[season][episode]; value != "" {
			return value
		}
	}
	return formatSNum(season) + formatENum(episode)
}

// FormatEditionCombined 返回兼容旧 meta.edition 的片源+特效组合串（如 "BluRay 3D" / "WEB-DL"）。
func FormatEditionCombined(pm *domain.ParsedMedia) string {
	if pm == nil {
		return ""
	}
	if pm.ResourceType != "" && pm.ResourceEffect != "" {
		return pm.ResourceType + " " + pm.ResourceEffect
	}
	if pm.ResourceType != "" {
		return pm.ResourceType
	}
	return pm.ResourceEffect
}

var (
	fmtSNumTable [100]string
	fmtENumTable [100]string
	fmtSETable   [10][32]string
)

func init() {
	for i := 0; i < 100; i++ {
		if i < 10 {
			fmtSNumTable[i] = "S0" + strconvItoa(i)
			fmtENumTable[i] = "E0" + strconvItoa(i)
		} else {
			fmtSNumTable[i] = "S" + strconvItoa(i)
			fmtENumTable[i] = "E" + strconvItoa(i)
		}
	}
	for s := 0; s < len(fmtSETable); s++ {
		for e := 0; e < len(fmtSETable[s]); e++ {
			fmtSETable[s][e] = fmtSNumTable[s] + fmtENumTable[e]
		}
	}
}

func formatSNum(n int) string {
	if n >= 0 && n < len(fmtSNumTable) {
		return fmtSNumTable[n]
	}
	return "S" + strconvItoa(n)
}

func formatENum(n int) string {
	if n >= 0 && n < len(fmtENumTable) {
		return fmtENumTable[n]
	}
	return "E" + strconvItoa(n)
}

func strconvItoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// suppressUnusedPath 确保 path 包保留。
var _ = path.Clean
