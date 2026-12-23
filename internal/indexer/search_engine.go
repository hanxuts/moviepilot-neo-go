package indexer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// SSEEventType 定义聚合搜索 SSE 推流事件类型（100% 兼容既有前端契约）。
type SSEEventType string

const (
	SSEEventProgress SSEEventType = "progress"
	SSEEventAppend   SSEEventType = "append"
	SSEEventReplace  SSEEventType = "replace"
	SSEEventDone     SSEEventType = "done"
)

// SearchResultItem 将单个种子及其识别、目标媒体与 L1-L3 过滤决策整合为 SSE 返回条目。
type SearchResultItem struct {
	Torrent  domain.TorrentInfo     `json:"torrent_info"`
	Parsed   *domain.ParsedMedia    `json:"meta_info,omitempty"`
	Media    *domain.MediaInfo      `json:"media_info,omitempty"`
	Decision *domain.FilterDecision `json:"filter_decision,omitempty"`
}

// SearchSiteProgress 描述单站在多站聚合搜索中的实时进度快照。
type SearchSiteProgress struct {
	SiteName string `json:"site_name"`
	Domain   string `json:"domain,omitempty"`
	Status   string `json:"status"` // pending / done / error / timeout / cancelled
	Count    int    `json:"count"`
}

// SearchSSEEvent 描述推送给前端的单帧 SSE 事件。
type SearchSSEEvent struct {
	Event      SSEEventType         `json:"event"`
	Progress   int                  `json:"progress,omitempty"`
	Text       string               `json:"text,omitempty"`
	Status     string               `json:"status,omitempty"` // done / timeout / cancelled
	TimedOut   bool                 `json:"timed_out,omitempty"`
	Cancelled  bool                 `json:"cancelled,omitempty"`
	Items      []SearchResultItem   `json:"items,omitempty"`
	Order      []int                `json:"order,omitempty"`
	Total      int                  `json:"total,omitempty"`
	Site       string               `json:"site,omitempty"`
	TotalSites int                  `json:"total_sites,omitempty"`
	Sites      []SearchSiteProgress `json:"sites,omitempty"`
}

// SearchRequest 定义跨站并发聚合搜索请求。
type SearchRequest struct {
	Keywords             []string
	MediaType            domain.MediaType
	Category             string
	Sites                []*ResolvedSite
	MaxPagesPerSite      int
	MaxConcurrency       int
	FlushInterval        time.Duration // 默认 1s
	FlushBatchSize       int           // 默认 48 条
	SiteTimeout          time.Duration // 可选单站总预算超时（默认基于 site.Runtime.Timeout 自动推导）
	TotalTimeout         time.Duration // 可选多站聚合总超时兜底（多站且 ctx 无 deadline 时默认 90s）
	RateLimitMaxWait     time.Duration // 可选单站短流控最大等待退避时长（==0 默认 8s；显式负值禁用等待直接跳过）
	BypassCache          bool          // 跳过 120s 搜索结果读缓存（强制重新搜索时设为 true，仍保留并发 singleflight 与写回最新缓存）
	FilterProfileName    string
	FilterProfileNames   []string
	FilterScene          string
	MediaCategory        string
	DisableFilter        bool
	PreserveOrder        bool
	RequireEpisode       *int
	RequireEpisodes      []int
	RequireSeason        *int
	ExpectedTMDBID       int
	ExpectedIMDBID       string
	ExpectedMedia        *domain.MediaInfo
	SubscribeID          int64
	ExtraCustomWords     []string
	EpisodeGroup         string
	EpisodeRemapScene    string
	Recognizer           domain.MediaRecognizer
	MediaCorrectionHooks domain.MediaCorrectionHookInvoker
	Filter               domain.TorrentFilter
	EpisodeRemapHook     domain.EpisodeRemapHookInvoker
}

type siteSearchCacheEntry struct {
	res       SpiderResult
	expiresAt time.Time
}

type siteSearchFlight struct {
	done            chan struct{}
	waiters         int
	cancel          context.CancelFunc
	sentinelClaimed atomic.Bool
	res             SpiderResult
	err             error
}

type siteSearchRateLimitError struct {
	reason string
}

func (e *siteSearchRateLimitError) Error() string {
	if e == nil || e.reason == "" {
		return "rate_limited"
	}
	return e.reason
}

// SearchEngine 执行「跨站并发 × 单站限流信号量 × 短期结果缓存与 Singleflight 合并 × 429 外层即停 × 双键去重 × SSE 推流」。
type SearchEngine struct {
	spiders  *SpiderRegistry
	sentinel *SiteHealthSentinel
	logger   *slog.Logger

	siteSemMu   sync.Mutex
	siteSems    map[string]chan struct{}
	cacheMu     sync.RWMutex
	searchCache map[string]siteSearchCacheEntry
	flightMu    sync.Mutex
	flights     map[string]*siteSearchFlight
}

// NewSearchEngine 创建聚合搜索引擎。
func NewSearchEngine(spiders *SpiderRegistry, sentinel *SiteHealthSentinel) *SearchEngine {
	return &SearchEngine{
		spiders:     spiders,
		sentinel:    sentinel,
		siteSems:    make(map[string]chan struct{}),
		searchCache: make(map[string]siteSearchCacheEntry),
		flights:     make(map[string]*siteSearchFlight),
	}
}

func (e *SearchEngine) acquireSiteSlot(ctx context.Context, domainKey string) (func(), error) {
	key := strings.ToLower(strings.TrimSpace(domainKey))
	if key == "" {
		return func() {}, nil
	}
	e.siteSemMu.Lock()
	if e.siteSems == nil {
		e.siteSems = make(map[string]chan struct{})
	}
	sem, ok := e.siteSems[key]
	if !ok {
		// 每个站点域名独立限并发 2，彻底防止并发订阅/多工作流瞬间击穿站点风控
		sem = make(chan struct{}, 2)
		e.siteSems[key] = sem
	}
	e.siteSemMu.Unlock()

	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// cachedSearchSite 对单站单关键词单页搜索提供 120s 短期内存缓存与并发 singleflight 合并（仅缓存成功结果，绝不缓存错误）。
func (e *SearchEngine) cachedSearchSite(ctx context.Context, site *ResolvedSite, kw string, mtype domain.MediaType, category string, page int) (SpiderResult, error) {
	return e.cachedSearchSiteWithBypass(ctx, site, kw, mtype, category, page, false)
}

func makeSiteSearchCacheKey(site *ResolvedSite, kw string, mtype domain.MediaType, category string, page int) string {
	return fmt.Sprintf("%d|%s|%s|%s|%s|%d", site.Runtime.ID, strings.ToLower(site.Def.Domain), strings.ToLower(strings.TrimSpace(kw)), string(mtype), strings.TrimSpace(category), page)
}

func (e *SearchEngine) isSearchCachedOrInFlight(site *ResolvedSite, kw string, mtype domain.MediaType, category string, page int, bypassCache bool) bool {
	if e == nil || site == nil {
		return false
	}
	cacheKey := makeSiteSearchCacheKey(site, kw, mtype, category, page)
	if !bypassCache {
		now := time.Now()
		e.cacheMu.RLock()
		if ent, ok := e.searchCache[cacheKey]; ok && now.Before(ent.expiresAt) {
			e.cacheMu.RUnlock()
			return true
		}
		e.cacheMu.RUnlock()
	}
	e.flightMu.Lock()
	_, inFlight := e.flights[cacheKey]
	e.flightMu.Unlock()
	return inFlight
}

func firstEffectiveKeyword(site *ResolvedSite, keywords []string) (string, bool) {
	if site == nil {
		return "", false
	}
	for _, kw := range keywords {
		if site.Def.Language == "en" && containsHan(kw) {
			continue
		}
		return kw, true
	}
	return "", false
}

// cachedSearchSiteWithBypass 支持按需跳过 120s 读缓存直连实时站点，仍参与并发 singleflight 合并并在成功后刷新缓存。
// 通过等待者引用计数确保：仍有其他并发等待者时不毒化共享请求；当最后一个等待者因 ctx 取消/超时离开时立即取消后台请求并释放站点槽位。
func (e *SearchEngine) cachedSearchSiteWithBypass(ctx context.Context, site *ResolvedSite, kw string, mtype domain.MediaType, category string, page int, bypassCache bool) (SpiderResult, error) {
	res, _, _, err := e.cachedSearchSiteWithStatus(ctx, site, kw, mtype, category, page, bypassCache, nil)
	return res, err
}

// cachedSearchSiteWithStatus 执行单站单页检索（缓存 → Singleflight 合并 → 可选流控回调 → 发起真实上游请求）。
// 返回值：
// - fromCache: 是否命中本地 120s 搜索缓存；
// - shared: 本次调用是否共享了同一 in-flight 请求的记账归属（仅恰好 1 个调用方获得 shared=false 负责向 SiteHealthSentinel 记账，其余并发 follower 为 shared=true 不重复记账）。
func (e *SearchEngine) cachedSearchSiteWithStatus(
	ctx context.Context,
	site *ResolvedSite,
	kw string,
	mtype domain.MediaType,
	category string,
	page int,
	bypassCache bool,
	beforeLiveFetch func() (bool, string),
) (SpiderResult, bool, bool, error) {
	if e == nil || e.spiders == nil || site == nil {
		return SpiderResult{}, false, false, fmt.Errorf("搜索蜘蛛未初始化")
	}
	if ctx != nil && ctx.Err() != nil {
		return SpiderResult{}, false, false, ctx.Err()
	}
	cacheKey := makeSiteSearchCacheKey(site, kw, mtype, category, page)

	if !bypassCache {
		now := time.Now()
		e.cacheMu.RLock()
		if ent, ok := e.searchCache[cacheKey]; ok && now.Before(ent.expiresAt) {
			e.cacheMu.RUnlock()
			return ent.res, true, false, nil
		}
		e.cacheMu.RUnlock()
	}

	e.flightMu.Lock()
	if e.flights == nil {
		e.flights = make(map[string]*siteSearchFlight)
	}
	if fl, ok := e.flights[cacheKey]; ok {
		fl.waiters++
		e.flightMu.Unlock()
		res, shared, err := e.awaitSiteFlight(ctx, cacheKey, fl)
		return res, false, shared, err
	}
	e.flightMu.Unlock()

	// 即将发起真实上游请求前（非缓存命中、非共享既有 flight），在无锁状态下执行站点流控等待
	if beforeLiveFetch != nil {
		if limited, limReason := beforeLiveFetch(); limited {
			return SpiderResult{}, false, false, &siteSearchRateLimitError{reason: limReason}
		}
		if ctx != nil && ctx.Err() != nil {
			return SpiderResult{}, false, false, ctx.Err()
		}
	}

	e.flightMu.Lock()
	if e.flights == nil {
		e.flights = make(map[string]*siteSearchFlight)
	}
	// 流控等待期间可能已有其他并发协程建立了同 cacheKey 的 flight，二次检查避免重复上游请求
	if fl, ok := e.flights[cacheKey]; ok {
		fl.waiters++
		e.flightMu.Unlock()
		res, shared, err := e.awaitSiteFlight(ctx, cacheKey, fl)
		return res, false, shared, err
	}

	// 分离单飞请求上下文与首个调用方 ctx，避免首请求取消/断连连带毒化同源并发等待者；
	// 同时由 waiters 计数控制：当最后一个等待者离开时立即触发 flightCancel 释放站点并发槽位。
	flightTimeout := siteRequestTimeout(site) + 5*time.Second
	if flightTimeout < 20*time.Second {
		flightTimeout = 20 * time.Second
	}
	baseCtx := context.Background()
	if ctx != nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	flightCtx, flightCancel := context.WithTimeout(baseCtx, flightTimeout)
	fl := &siteSearchFlight{
		done:    make(chan struct{}),
		waiters: 1,
		cancel:  flightCancel,
	}
	e.flights[cacheKey] = fl
	e.flightMu.Unlock()

	go func() {
		defer func() {
			if r := recover(); r != nil {
				fl.err = fmt.Errorf("search singleflight panic: %v", r)
			}
			flightCancel()
			e.flightMu.Lock()
			if e.flights[cacheKey] == fl {
				delete(e.flights, cacheKey)
			}
			e.flightMu.Unlock()
			close(fl.done)
		}()

		release, err := e.acquireSiteSlot(flightCtx, site.Def.Domain)
		if err != nil {
			fl.err = err
			return
		}
		defer release()

		res, err := e.spiders.SearchSite(flightCtx, site, kw, mtype, category, page)
		fl.res = res
		fl.err = err
		if err == nil && !res.AuthFailed {
			e.cacheMu.Lock()
			if e.searchCache == nil {
				e.searchCache = make(map[string]siteSearchCacheEntry)
			}
			if len(e.searchCache) >= 512 {
				// 惰性清理过期项，防止无界增长
				cutoff := time.Now()
				for k, v := range e.searchCache {
					if cutoff.After(v.expiresAt) {
						delete(e.searchCache, k)
					}
				}
				if len(e.searchCache) >= 512 {
					for k := range e.searchCache {
						delete(e.searchCache, k)
						if len(e.searchCache) < 384 {
							break
						}
					}
				}
			}
			e.searchCache[cacheKey] = siteSearchCacheEntry{
				res:       res,
				expiresAt: time.Now().Add(120 * time.Second),
			}
			e.cacheMu.Unlock()
		}
	}()

	res, shared, err := e.awaitSiteFlight(ctx, cacheKey, fl)
	return res, false, shared, err
}

func (e *SearchEngine) awaitSiteFlight(ctx context.Context, cacheKey string, fl *siteSearchFlight) (SpiderResult, bool, error) {
	if ctx == nil {
		<-fl.done
		shared := !fl.sentinelClaimed.CompareAndSwap(false, true)
		return fl.res, shared, fl.err
	}
	select {
	case <-fl.done:
		shared := !fl.sentinelClaimed.CompareAndSwap(false, true)
		return fl.res, shared, fl.err
	case <-ctx.Done():
		e.flightMu.Lock()
		fl.waiters--
		if fl.waiters <= 0 {
			if e.flights[cacheKey] == fl {
				delete(e.flights, cacheKey)
			}
			if fl.cancel != nil {
				fl.cancel()
			}
		}
		e.flightMu.Unlock()
		// 客户端主动取消不占用记账权，确保若仍有其他并发等待者继续完成本次 flight 时仍能准确记账 1 次；
		// 站点超时（DeadlineExceeded）则参与原子认领，防止多个并发等待者同时超时把同 1 次上游卡死放大为 N 次失败。
		if errors.Is(ctx.Err(), context.Canceled) {
			return SpiderResult{}, true, ctx.Err()
		}
		shared := !fl.sentinelClaimed.CompareAndSwap(false, true)
		return SpiderResult{}, shared, ctx.Err()
	}
}

// SetLogger 注入搜索板块结构化日志记录器（由 L4 装配 ScopeSearch）。
func (e *SearchEngine) SetLogger(l *slog.Logger) {
	if e != nil {
		e.logger = l
	}
}

// HasLogger 返回引擎是否已装配结构化日志记录器（供 L3 SearchChain 避免重复汇总打日志）。
func (e *SearchEngine) HasLogger() bool {
	return e != nil && e.logger != nil
}

type siteSearchOutcome struct {
	siteName       string
	domain         string
	items          []SearchResultItem
	rawCount       int
	dupSkipped     int
	mediaFiltered  int
	seasonFiltered int
	l1Rejected     int
	pagesFetched   int
	elapsedMs      int64
	skippedReason  string
	errMsg         string
	authFailed     bool
	timedOut       bool
	cancelled      bool
}

// Search 执行聚合搜索并通过 emit 回调推送标准 SSE 事件流（progress -> append -> replace -> done）。
func (e *SearchEngine) Search(ctx context.Context, req SearchRequest, emit func(SearchSSEEvent)) []SearchResultItem {
	if emit == nil {
		emit = func(SearchSSEEvent) {}
	}
	if req.MaxPagesPerSite <= 0 {
		req.MaxPagesPerSite = 5
	}
	if req.MaxConcurrency <= 0 {
		// 单站已有 siteSems=2 并发护栏，跨站默认 10 并发可显著缓解少量慢站/限流站对快站的队头阻塞
		req.MaxConcurrency = 10
	}
	if req.FlushInterval <= 0 {
		req.FlushInterval = time.Second
	}
	if req.FlushBatchSize <= 0 {
		req.FlushBatchSize = 48
	}

	keywords := dedupeNonEmptyStrings(req.Keywords)
	if len(keywords) == 0 {
		keywords = []string{""}
	}
	if len(req.Sites) == 0 {
		if e.logger != nil {
			e.logger.WarnContext(ctx, "多站聚合搜索跳过：没有可用的搜索站点", "keywords", strings.Join(keywords, ", "))
		}
		emit(SearchSSEEvent{Event: SSEEventDone, Progress: 100, Total: 0, Text: "没有可用的搜索站点"})
		return nil
	}

	startAt := time.Now()
	var (
		mu             sync.Mutex
		emitMu         sync.Mutex
		emitQueue      []SearchSSEEvent
		emitCond       = sync.NewCond(&emitMu)
		emitDone       bool
		emitWG         sync.WaitGroup
		dedupSeen      = make(map[string]struct{})
		allItems       []SearchResultItem
		pendingBuf     []SearchResultItem
		lastFlushAt    = time.Now()
		doneSites      int
		totalSites     = len(req.Sites)
		rawTotal       int
		dupSkipped     int
		l1Rejected     int
		relFiltered    int
		succeededSites int
		failedSites    int
		skippedSites   int
		siteSummaries  []string
		circuitSkipped []string
		rateSkipped    []string
		siteSummary    = make(map[string]string, totalSites)
	)

	// 专用 FIFO 发射协程：在 mu 临界区内把事件 O(1) 压入内存队列，由单协程锁外顺序写入网络 SSE，
	// 既彻底消除慢客户端阻塞 worker/mu，又严格保证 append 批次顺序与 allItems / replace Order[] 索引 100% 对齐、progress 单调递增。
	enqueueEmit := func(ev SearchSSEEvent) {
		emitMu.Lock()
		emitQueue = append(emitQueue, ev)
		emitMu.Unlock()
		emitCond.Signal()
	}
	emitWG.Add(1)
	go func() {
		defer emitWG.Done()
		for {
			emitMu.Lock()
			for len(emitQueue) == 0 && !emitDone {
				emitCond.Wait()
			}
			if len(emitQueue) == 0 && emitDone {
				emitMu.Unlock()
				return
			}
			batch := emitQueue
			emitQueue = nil
			emitMu.Unlock()
			for _, ev := range batch {
				emit(ev)
			}
		}
	}()
	finishEmit := func() {
		emitMu.Lock()
		emitDone = true
		emitMu.Unlock()
		emitCond.Signal()
		emitWG.Wait()
	}

	takeFlushEventLocked := func(force bool) *SearchSSEEvent {
		if len(pendingBuf) == 0 {
			return nil
		}
		if !force && len(pendingBuf) < req.FlushBatchSize && time.Since(lastFlushAt) < req.FlushInterval {
			return nil
		}
		batch := make([]SearchResultItem, len(pendingBuf))
		copy(batch, pendingBuf)
		pendingBuf = pendingBuf[:0]
		lastFlushAt = time.Now()
		return &SearchSSEEvent{
			Event: SSEEventAppend,
			Items: batch,
			Total: len(allItems),
		}
	}

	// 初始化所有待搜站点进度快照，保证前端首帧即准确展示 N/M 站与单站命中数
	siteProgress := make([]SearchSiteProgress, 0, len(req.Sites))
	siteProgressIdx := make(map[string]int, len(req.Sites))
	for _, st := range req.Sites {
		if st == nil {
			continue
		}
		dom := strings.ToLower(strings.TrimSpace(st.Def.Domain))
		name := strings.TrimSpace(st.Def.Name)
		if name == "" {
			name = dom
		}
		siteProgressIdx[dom] = len(siteProgress)
		siteProgress = append(siteProgress, SearchSiteProgress{
			SiteName: name,
			Domain:   dom,
			Status:   "pending",
			Count:    0,
		})
	}
	snapshotSites := func() []SearchSiteProgress {
		out := make([]SearchSiteProgress, len(siteProgress))
		copy(out, siteProgress)
		return out
	}

	enqueueEmit(SearchSSEEvent{
		Event:      SSEEventProgress,
		Progress:   0,
		Text:       "开始多站并发搜索...",
		TotalSites: len(siteProgress),
		Sites:      snapshotSites(),
	})

	searchCtx := ctx
	var searchCancel context.CancelFunc
	if req.TotalTimeout > 0 {
		searchCtx, searchCancel = context.WithTimeout(ctx, req.TotalTimeout)
		defer searchCancel()
	} else if len(req.Sites) > 1 {
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			searchCtx, searchCancel = context.WithTimeout(ctx, 90*time.Second)
			defer searchCancel()
		}
	}

	// 定时 1s 刷盘协程，保证低速站点也有平滑 SSE 输出（锁内 O(1) 入队，锁外单协程保序刷网络）
	stopFlush := make(chan struct{})
	var flushWG sync.WaitGroup
	flushWG.Add(1)
	go func() {
		defer flushWG.Done()
		ticker := time.NewTicker(req.FlushInterval)
		defer ticker.Stop()
		for {
			select {
			case <-searchCtx.Done():
				return
			case <-stopFlush:
				return
			case <-ticker.C:
				mu.Lock()
				if ev := takeFlushEventLocked(true); ev != nil {
					enqueueEmit(*ev)
				}
				mu.Unlock()
			}
		}
	}()

	// 跨站并发控制信号量
	sem := make(chan struct{}, req.MaxConcurrency)
	var wg sync.WaitGroup

	recordSiteOutcome := func(st *ResolvedSite, dom, siteName string, outcome siteSearchOutcome) {
		mu.Lock()
		rawTotal += outcome.rawCount
		dupSkipped += outcome.dupSkipped
		relFiltered += outcome.mediaFiltered + outcome.seasonFiltered
		switch {
		case outcome.skippedReason != "":
			skippedSites++
			siteSummaries = append(siteSummaries, fmt.Sprintf("%s(跳过:%s)", outcome.siteName, outcome.skippedReason))
			switch outcome.skippedReason {
			case "circuit_open":
				circuitSkipped = append(circuitSkipped, outcome.siteName)
				siteSummary[outcome.siteName] = "跳过:熔断"
			case "rate_limited":
				rateSkipped = append(rateSkipped, outcome.siteName)
				siteSummary[outcome.siteName] = "跳过:流控"
			default:
				siteSummary[outcome.siteName] = "跳过:" + outcome.skippedReason
			}
		case outcome.errMsg != "" && outcome.rawCount == 0 && len(outcome.items) == 0:
			failedSites++
			siteSummaries = append(siteSummaries, fmt.Sprintf("%s(失败:%dms)", outcome.siteName, outcome.elapsedMs))
			siteSummary[outcome.siteName] = "失败"
		default:
			succeededSites++
			siteSummary[outcome.siteName] = fmt.Sprintf("原始%d/保留%d", outcome.rawCount, len(outcome.items))
			if outcome.rawCount > 0 || len(outcome.items) > 0 {
				siteSummaries = append(siteSummaries, fmt.Sprintf("%s(%d/%d,%dms)", outcome.siteName, len(outcome.items), outcome.rawCount, outcome.elapsedMs))
			}
		}
		for _, it := range outcome.items {
			k1, k2 := torrentDedupKeys(it.Torrent)
			if k1 != "" {
				if _, dup := dedupSeen[k1]; dup {
					dupSkipped++
					continue
				}
			}
			if k2 != "" {
				if _, dup := dedupSeen[k2]; dup {
					dupSkipped++
					continue
				}
			}
			if k1 != "" {
				dedupSeen[k1] = struct{}{}
			}
			if k2 != "" {
				dedupSeen[k2] = struct{}{}
			}
			if it.Decision != nil && !it.Decision.Passed {
				l1Rejected++
			}
			allItems = append(allItems, it)
			pendingBuf = append(pendingBuf, it)
		}
		if appendEv := takeFlushEventLocked(false); appendEv != nil {
			enqueueEmit(*appendEv)
		}
		stStatus := "done"
		stText := siteName + " 搜索完成"
		switch {
		case outcome.cancelled || outcome.skippedReason == "cancelled":
			stStatus = "cancelled"
			stText = siteName + " 搜索已取消"
		case outcome.timedOut || outcome.skippedReason == "timeout":
			stStatus = "timeout"
			stText = siteName + " 搜索超时"
		case outcome.errMsg != "" && outcome.rawCount == 0 && len(outcome.items) == 0:
			stStatus = "error"
		}
		if stStatus != "cancelled" && stStatus != "timeout" {
			doneSites++
		}
		if idx, ok := siteProgressIdx[dom]; ok {
			siteProgress[idx].Status = stStatus
			siteProgress[idx].Count = len(outcome.items)
		}
		pct := int(float64(doneSites) / float64(totalSites) * 95.0)
		enqueueEmit(SearchSSEEvent{
			Event:      SSEEventProgress,
			Progress:   pct,
			Site:       st.Def.Domain,
			Text:       stText,
			Total:      len(allItems),
			TotalSites: len(siteProgress),
			Sites:      snapshotSites(),
		})
		mu.Unlock()
	}

	for _, site := range req.Sites {
		if site == nil {
			continue
		}
		wg.Add(1)
		go func(st *ResolvedSite) {
			defer wg.Done()
			dom := strings.ToLower(strings.TrimSpace(st.Def.Domain))
			siteName := strings.TrimSpace(st.Def.Name)
			if siteName == "" {
				siteName = dom
			}

			// 熔断检查与流控退避睡眠置于跨站信号量 sem 之外，防止限流站点空等占用其余快站的并发配额
			siteStart := time.Now()
			siteBudget := computeSiteSearchBudget(st, req.SiteTimeout)
			skipOutcome, skipped, preflightRateToken := e.preflightSiteSentinel(searchCtx, ctx, st, siteName, keywords, siteBudget, siteStart, req)
			if skipped {
				recordSiteOutcome(st, dom, siteName, skipOutcome)
				return
			}

			select {
			case sem <- struct{}{}:
			case <-searchCtx.Done():
				if e.sentinel != nil {
					e.sentinel.ReleaseHalfOpen(st.Def.Domain)
				}
				termStatus := "cancelled"
				termText := siteName + " 搜索已取消"
				if !errors.Is(ctx.Err(), context.Canceled) && errors.Is(searchCtx.Err(), context.DeadlineExceeded) {
					termStatus = "timeout"
					termText = siteName + " 搜索超时"
				}
				mu.Lock()
				skippedSites++
				siteSummaries = append(siteSummaries, fmt.Sprintf("%s(跳过:%s)", siteName, termStatus))
				siteSummary[siteName] = "跳过:" + termStatus
				if idx, ok := siteProgressIdx[dom]; ok {
					siteProgress[idx].Status = termStatus
				}
				pct := int(float64(doneSites) / float64(totalSites) * 95.0)
				enqueueEmit(SearchSSEEvent{
					Event:      SSEEventProgress,
					Progress:   pct,
					Site:       st.Def.Domain,
					Text:       termText,
					Total:      len(allItems),
					TotalSites: len(siteProgress),
					Sites:      snapshotSites(),
				})
				mu.Unlock()
				return
			}

			outcome := func() (res siteSearchOutcome) {
				// 单站抓取完成或异常 panic 时即刻归还并发槽位，避免慢客户端 SSE Flush 或异常占用站点并发配额
				defer func() {
					if r := recover(); r != nil {
						res = siteSearchOutcome{
							siteName:  siteName,
							domain:    st.Def.Domain,
							errMsg:    fmt.Sprintf("站点搜索异常: %v", r),
							elapsedMs: time.Since(siteStart).Milliseconds(),
						}
						if e.sentinel != nil {
							e.sentinel.ReleaseHalfOpen(st.Def.Domain)
						}
					}
					<-sem
				}()
				return e.searchSingleSiteBody(searchCtx, ctx, st, siteName, keywords, req, siteBudget, siteStart, preflightRateToken)
			}()
			recordSiteOutcome(st, dom, siteName, outcome)
		}(site)
	}

	wg.Wait()
	close(stopFlush)
	flushWG.Wait()

	mu.Lock()
	if tailAppendEv := takeFlushEventLocked(true); tailAppendEv != nil {
		enqueueEmit(*tailAppendEv)
	}
	// 兜底清理任何仍停留 pending 的站点，确保终态快照准确反映 timeout / cancelled
	fallbackTermStatus := ""
	if searchCtx.Err() != nil {
		if !errors.Is(ctx.Err(), context.Canceled) && errors.Is(searchCtx.Err(), context.DeadlineExceeded) {
			fallbackTermStatus = "timeout"
		} else {
			fallbackTermStatus = "cancelled"
		}
	}
	completedSites := 0
	unfinishedSites := 0
	for i := range siteProgress {
		if siteProgress[i].Status == "pending" && fallbackTermStatus != "" {
			siteProgress[i].Status = fallbackTermStatus
		}
		if siteProgress[i].Status == "timeout" || siteProgress[i].Status == "cancelled" || siteProgress[i].Status == "pending" {
			unfinishedSites++
		} else {
			completedSites++
		}
	}
	finalSites := snapshotSites()
	finalItems := make([]SearchResultItem, len(allItems))
	copy(finalItems, allItems)
	mu.Unlock()

	// 单站无关键词浏览时保留站点首页原始最新顺序；常规搜索按 L1-L3 EncodedPriority 降序、做种数降序、站点优先级升序重排
	// 仅下发排序索引数组 Order 给前端重排已 append 的条目，彻底消除 SSE 双倍全量序列化
	order := make([]int, len(finalItems))
	for i := range order {
		order[i] = i
	}
	if !req.PreserveOrder && len(finalItems) > 1 {
		sort.SliceStable(order, func(i, j int) bool {
			a, b := finalItems[order[i]], finalItems[order[j]]
			pi := priorityOfItem(a)
			pj := priorityOfItem(b)
			if pi != pj {
				return pi > pj
			}
			if a.Torrent.Seeders != b.Torrent.Seeders {
				return a.Torrent.Seeders > b.Torrent.Seeders
			}
			return a.Torrent.SiteOrder < b.Torrent.SiteOrder
		})
		sorted := make([]SearchResultItem, len(finalItems))
		for i, origIdx := range order {
			sorted[i] = finalItems[origIdx]
		}
		finalItems = sorted
	}

	doneProgress := 100
	replaceProgress := 99
	doneStatus := "done"
	doneText := "搜索完成"
	doneTimedOut := false
	doneCancelled := false
	if searchCtx.Err() != nil && unfinishedSites > 0 {
		if totalSites > 0 {
			doneProgress = int(float64(completedSites) / float64(totalSites) * 100.0)
			if doneProgress >= 100 {
				doneProgress = 99
			}
		} else {
			doneProgress = 0
		}
		replaceProgress = doneProgress
		if !errors.Is(ctx.Err(), context.Canceled) && errors.Is(searchCtx.Err(), context.DeadlineExceeded) {
			doneStatus = "timeout"
			doneTimedOut = true
			if len(finalItems) > 0 {
				doneText = fmt.Sprintf("搜索超时，已完成 %d/%d 站，返回 %d 条部分结果", completedSites, totalSites, len(finalItems))
			} else {
				doneText = fmt.Sprintf("搜索超时，部分站点未完成（%d/%d 站）", completedSites, totalSites)
			}
		} else {
			doneStatus = "cancelled"
			doneCancelled = true
			if len(finalItems) > 0 {
				doneText = fmt.Sprintf("搜索已取消，已完成 %d/%d 站，返回 %d 条部分结果", completedSites, totalSites, len(finalItems))
			} else {
				doneText = fmt.Sprintf("搜索已取消（已完成 %d/%d 站）", completedSites, totalSites)
			}
		}
	}

	enqueueEmit(SearchSSEEvent{
		Event:    SSEEventReplace,
		Progress: replaceProgress,
		Order:    order,
		Total:    len(finalItems),
	})
	enqueueEmit(SearchSSEEvent{
		Event:      SSEEventDone,
		Progress:   doneProgress,
		Status:     doneStatus,
		TimedOut:   doneTimedOut,
		Cancelled:  doneCancelled,
		Total:      len(finalItems),
		TotalSites: len(finalSites),
		Sites:      finalSites,
		Text:       doneText,
	})
	finishEmit()

	if e.logger != nil {
		elapsedMs := time.Since(startAt).Milliseconds()
		passedCount := len(finalItems) - l1Rejected
		if passedCount < 0 {
			passedCount = 0
		}
		sort.Strings(siteSummaries)
		sort.Strings(circuitSkipped)
		sort.Strings(rateSkipped)
		kwText := strings.Join(keywords, ", ")
		msg := fmt.Sprintf("多站聚合搜索完成：保留 %d 条（通过过滤 %d / 原始 %d / 规则淘汰 %d / 重复跳过 %d，成功 %d/%d 站）",
			len(finalItems), passedCount, rawTotal, l1Rejected+relFiltered, dupSkipped, succeededSites, totalSites)
		if len(circuitSkipped) > 0 {
			msg += fmt.Sprintf("，熔断跳过 %d 站[%s]", len(circuitSkipped), strings.Join(circuitSkipped, ","))
		}
		if len(rateSkipped) > 0 {
			msg += fmt.Sprintf("，流控跳过 %d 站[%s]", len(rateSkipped), strings.Join(rateSkipped, ","))
		}
		attrs := []any{
			"keywords", kwText,
			"count", len(finalItems),
			"passed", passedCount,
			"raw_count", rawTotal,
			"l1_filtered", l1Rejected,
			"rel_filtered", relFiltered,
			"dup_skipped", dupSkipped,
			"site_count", totalSites,
			"succeeded", succeededSites,
			"failed", failedSites,
			"skipped", skippedSites,
			"span_ms", elapsedMs,
		}
		if len(siteSummary) > 0 {
			attrs = append(attrs, "site_summary", siteSummary)
		}
		if len(circuitSkipped) > 0 {
			attrs = append(attrs, "circuit_skipped", circuitSkipped)
		}
		if len(rateSkipped) > 0 {
			attrs = append(attrs, "rate_skipped", rateSkipped)
		}
		if len(siteSummaries) > 0 {
			attrs = append(attrs, "site_details", siteSummaries)
		}
		if (failedSites > 0 || skippedSites == totalSites) && len(finalItems) == 0 {
			e.logger.WarnContext(ctx, msg, attrs...)
		} else {
			e.logger.InfoContext(ctx, msg, attrs...)
		}
	}
	return finalItems
}

func computeSiteSearchBudget(site *ResolvedSite, override time.Duration) time.Duration {
	if override > 0 {
		return override
	}
	perReq := siteRequestTimeout(site)
	siteBudget := perReq * 2
	if siteBudget < 20*time.Second {
		siteBudget = 20 * time.Second
	}
	if siteBudget > 45*time.Second && perReq <= 45*time.Second {
		siteBudget = 45 * time.Second
	} else if perReq > 45*time.Second {
		siteBudget = perReq
	}
	return siteBudget
}

func computeRateLimitMaxWait(ctx context.Context, siteBudget time.Duration, req SearchRequest) time.Duration {
	rateMaxWait := req.RateLimitMaxWait
	if rateMaxWait == 0 {
		rateMaxWait = 8 * time.Second
		if third := siteBudget / 3; third > 0 && third < rateMaxWait {
			rateMaxWait = third
		}
	} else if rateMaxWait < 0 {
		rateMaxWait = 0
	}
	// 结合外层总预算剩余时间预留至少 2s 给实际 HTTP 检索，防止等完流控却无剩余时间误触发熔断
	if rateMaxWait > 0 && ctx != nil {
		if dl, hasDL := ctx.Deadline(); hasDL {
			avail := time.Until(dl) - 2*time.Second
			if avail <= 0 {
				rateMaxWait = 0
			} else if avail < rateMaxWait {
				rateMaxWait = avail
			}
		}
	}
	return rateMaxWait
}

// preflightSiteSentinel 在获取跨站并发槽位前执行熔断与首次真实请求的流控等待，避免限流睡眠占用并发槽位。
// 当首条有效关键词已命中 120s 搜索缓存或已有同 key in-flight 请求时，跳过入口流控等待，不消耗配额。
func (e *SearchEngine) preflightSiteSentinel(
	searchCtx context.Context,
	parentCtx context.Context,
	site *ResolvedSite,
	siteName string,
	keywords []string,
	siteBudget time.Duration,
	siteStart time.Time,
	req SearchRequest,
) (siteSearchOutcome, bool, bool) {
	out := siteSearchOutcome{
		siteName: siteName,
		domain:   site.Def.Domain,
	}
	if e.sentinel == nil {
		return out, false, false
	}
	if open, _ := e.sentinel.IsCircuitOpen(site.Def.Domain, true); open {
		out.skippedReason = "circuit_open"
		out.elapsedMs = time.Since(siteStart).Milliseconds()
		if e.logger != nil {
			e.logger.DebugContext(searchCtx, fmt.Sprintf("站点[%s]处于熔断冷却期，跳过搜索", siteName),
				"site", siteName, "domain", site.Def.Domain, "reason", "circuit_open")
		}
		return out, true, false
	}
	firstKW, hasKW := firstEffectiveKeyword(site, keywords)
	if !hasKW || e.isSearchCachedOrInFlight(site, firstKW, req.MediaType, req.Category, 0, req.BypassCache) {
		return out, false, false
	}
	rateMaxWait := computeRateLimitMaxWait(searchCtx, siteBudget, req)
	if limited, limReason := e.sentinel.WaitRateLimit(searchCtx, site.Def.Domain, site.Runtime.LimitInterval, site.Runtime.LimitCount, site.Runtime.LimitSeconds, rateMaxWait); limited {
		e.sentinel.ReleaseHalfOpen(site.Def.Domain)
		if limReason == "context_cancelled" {
			if !errors.Is(parentCtx.Err(), context.Canceled) && errors.Is(searchCtx.Err(), context.DeadlineExceeded) {
				out.timedOut = true
				out.skippedReason = "timeout"
			} else {
				out.cancelled = true
				out.skippedReason = "cancelled"
			}
		} else {
			out.skippedReason = "rate_limited"
		}
		out.elapsedMs = time.Since(siteStart).Milliseconds()
		if e.logger != nil {
			e.logger.DebugContext(searchCtx, fmt.Sprintf("站点[%s]触发流控跳过搜索", siteName),
				"site", siteName, "domain", site.Def.Domain, "reason", limReason)
		}
		return out, true, false
	}
	return out, false, true
}

// searchSingleSite 对单个站点严格执行：熔断检查 → 流控检查 → 多关键词命中早停 → 单站顺序翻页早停。
func (e *SearchEngine) searchSingleSite(ctx context.Context, site *ResolvedSite, keywords []string, req SearchRequest) siteSearchOutcome {
	siteStart := time.Now()
	siteName := site.Def.Name
	if siteName == "" {
		siteName = site.Def.Domain
	}
	siteBudget := computeSiteSearchBudget(site, req.SiteTimeout)
	skipOut, skipped, preflightRateToken := e.preflightSiteSentinel(ctx, ctx, site, siteName, keywords, siteBudget, siteStart, req)
	if skipped {
		return skipOut
	}
	return e.searchSingleSiteBody(ctx, ctx, site, siteName, keywords, req, siteBudget, siteStart, preflightRateToken)
}

func (e *SearchEngine) searchSingleSiteBody(
	ctx context.Context,
	parentCtx context.Context,
	site *ResolvedSite,
	siteName string,
	keywords []string,
	req SearchRequest,
	siteBudget time.Duration,
	siteStart time.Time,
	preflightRateToken bool,
) siteSearchOutcome {
	out := siteSearchOutcome{
		siteName: siteName,
		domain:   site.Def.Domain,
	}
	siteCtx, siteCancel := context.WithTimeout(ctx, siteBudget)
	defer siteCancel()

	var collected []SearchResultItem
	anySuccess := false
	anyLiveSuccess := false
	hadFailure := false
	rateTokenCredit := preflightRateToken

	consumeRateLimit := func() (bool, string) {
		if e.sentinel == nil {
			return false, ""
		}
		if rateTokenCredit {
			// 复用 preflightSiteSentinel 入口已消耗的首次流控令牌，避免首条关键词重复双重扣减
			rateTokenCredit = false
			return false, ""
		}
		rateMaxWait := computeRateLimitMaxWait(siteCtx, siteBudget, req)
		return e.sentinel.WaitRateLimit(
			siteCtx,
			site.Def.Domain,
			site.Runtime.LimitInterval,
			site.Runtime.LimitCount,
			site.Runtime.LimitSeconds,
			rateMaxWait,
		)
	}

	var requiredEpSet map[int]struct{}
	if len(req.RequireEpisodes) > 0 {
		requiredEpSet = make(map[int]struct{}, len(req.RequireEpisodes))
		for _, ep := range req.RequireEpisodes {
			if ep > 0 {
				requiredEpSet[ep] = struct{}{}
			}
		}
	}
	coveredRequiredEps := make(map[int]struct{}, len(requiredEpSet))
	siteSeen := make(map[string]bool)
	hitNormalizedKeys := make(map[string]struct{})
	searchedKinds := make(map[searchKeywordKind]bool)
	totalQualifiedHits := 0
	effectiveMediaType := req.MediaType
	if effectiveMediaType == "" && req.ExpectedMedia != nil {
		effectiveMediaType = req.ExpectedMedia.Type
	}
	isTVMediaMultiAlias := len(requiredEpSet) == 0 &&
		req.ExpectedMedia != nil &&
		effectiveMediaType == domain.MediaTypeTV &&
		req.RequireEpisode == nil

kwLoop:
	for kwIdx, kw := range keywords {
		if siteCtx.Err() != nil {
			if !anySuccess {
				if errors.Is(parentCtx.Err(), context.Canceled) {
					out.cancelled = true
					out.skippedReason = "cancelled"
				} else if errors.Is(siteCtx.Err(), context.DeadlineExceeded) {
					out.timedOut = true
					out.skippedReason = "timeout"
				}
			}
			break
		}
		// 英文站点跳过纯中文关键字，防止无意义请求
		if site.Def.Language == "en" && containsHan(kw) {
			continue
		}
		// 去标点兜底词跳过：若同归一化键的前置关键词已有合格命中，不再重复请求去标点衍生变体
		kwNormKey := normalizeSearchKeywordKey(kw)
		if kwNormKey != "" {
			if _, covered := hitNormalizedKeys[kwNormKey]; covered {
				continue
			}
		}
		kwKind := classifySearchKeyword(kw)
		// 手动/连载/洗版剧集多语种补搜阶段：已有合格命中后，仅定向补搜尚未尝试过的另一语种核心主词，跳过同语种次词与 IMDb 词
		if isTVMediaMultiAlias && totalQualifiedHits > 0 {
			if targetKind, ok := pendingCrossLangTargetKind(searchedKinds, site.Def.Language); ok && kwKind != targetKind {
				continue
			}
		}

		qualifiedHitsForKeyword := 0
		keywordHadQualified := false
		consecutiveZeroMatchPages := 0
		for page := 0; page < req.MaxPagesPerSite; page++ {
			if siteCtx.Err() != nil {
				if !anySuccess {
					if errors.Is(parentCtx.Err(), context.Canceled) {
						out.cancelled = true
						out.skippedReason = "cancelled"
					} else if errors.Is(siteCtx.Err(), context.DeadlineExceeded) {
						out.timedOut = true
						out.skippedReason = "timeout"
					}
				}
				break kwLoop
			}
			res, fromCache, shared, err := e.cachedSearchSiteWithStatus(siteCtx, site, kw, req.MediaType, req.Category, page, req.BypassCache, consumeRateLimit)
			if err != nil {
				var rlErr *siteSearchRateLimitError
				if errors.As(err, &rlErr) {
					if rlErr.reason == "context_cancelled" {
						if !anySuccess {
							if errors.Is(parentCtx.Err(), context.Canceled) {
								out.cancelled = true
								out.skippedReason = "cancelled"
							} else if errors.Is(siteCtx.Err(), context.DeadlineExceeded) {
								out.timedOut = true
								out.skippedReason = "timeout"
							}
						}
					} else {
						if !anySuccess && len(collected) == 0 {
							out.skippedReason = "rate_limited"
						}
						if e.logger != nil {
							e.logger.DebugContext(ctx, fmt.Sprintf("站点[%s]多关键词/翻页触发流控停止后续请求", siteName),
								"site", siteName,
								"domain", site.Def.Domain,
								"keyword", kw,
								"page", page,
								"reason", rlErr.reason,
								"span_ms", time.Since(siteStart).Milliseconds(),
							)
						}
					}
					break kwLoop
				}
				// 调用方父 ctx 主动取消（而非真实站点超时/网络/鉴权故障）：
				// 绝不计入站点故障或触发熔断，按需释放半开试探令牌并标记 cancelled。
				if !res.AuthFailed && errors.Is(err, context.Canceled) && errors.Is(parentCtx.Err(), context.Canceled) {
					out.cancelled = true
					if !anySuccess && len(collected) == 0 {
						out.skippedReason = "cancelled"
					}
					if e.logger != nil {
						e.logger.DebugContext(ctx, fmt.Sprintf("站点[%s]搜索已随调用方取消中止", siteName),
							"site", siteName,
							"domain", site.Def.Domain,
							"keyword", kw,
							"page", page,
							"reason", "cancelled",
							"span_ms", time.Since(siteStart).Milliseconds(),
						)
					}
					break kwLoop
				}

				hadFailure = true
				out.errMsg = err.Error()
				out.authFailed = res.AuthFailed
				reason := classifySiteSearchError(err, res.AuthFailed)
				if reason == "timeout" || errors.Is(err, context.DeadlineExceeded) {
					out.timedOut = true
				}
				// Singleflight 并发 follower（shared=true）仅复用结果，不重复计入站点健康哨兵
				if e.sentinel != nil && !shared {
					e.sentinel.RecordFailure(context.WithoutCancel(ctx), site.Def.Domain, err.Error(), res.AuthFailed)
				}
				if e.logger != nil {
					e.logger.WarnContext(ctx, fmt.Sprintf("站点[%s]搜索异常：%s", siteName, reason),
						"site", siteName,
						"domain", site.Def.Domain,
						"keyword", kw,
						"page", page,
						"reason", reason,
						"auth_failed", res.AuthFailed,
						"shared_flight", shared,
						"span_ms", time.Since(siteStart).Milliseconds(),
						"error", err.Error(),
					)
				}
				// 遇到限流(429)/认证失效/风控挑战(waf_or_cf)/超时/网络请求故障或已触发熔断，立即中止当前站全部剩余关键词
				if res.AuthFailed ||
					reason == "rate_limited" ||
					reason == "waf_or_cf" ||
					reason == "challenge_blocked" ||
					reason == "auth_failed" ||
					reason == "circuit_open" ||
					reason == "timeout" ||
					reason == "request_error" {
					break kwLoop
				}
				if e.sentinel != nil {
					if open, _ := e.sentinel.IsCircuitOpen(site.Def.Domain, false); open {
						break kwLoop
					}
				}
				break // 其他单关键词错误停止翻页
			}
			anySuccess = true
			if !fromCache && !shared {
				anyLiveSuccess = true
			}
			out.pagesFetched++
			out.rawCount += len(res.Torrents)

			isVideoSearch := req.ExpectedMedia != nil || req.MediaType == domain.MediaTypeMovie || req.MediaType == domain.MediaTypeTV
			videoTorrents := make([]domain.TorrentInfo, 0, len(res.Torrents))
			pageSeen := make(map[string]struct{}, len(res.Torrents)*2)
			for _, tor := range res.Torrents {
				// 影视搜索时先过滤纯音频/有声读物/原声大碟/电子书等非视频资源（含视频特征绝不误杀）
				if isVideoSearch && IsNonVideoTorrent(tor.Title, tor.Description, tor.SiteDomain, tor.Category) {
					out.mediaFiltered++
					continue
				}
				// 站内跨关键词去重：跳过同站先前关键词或同页已处理过的相同种子，避免重复解析过滤与日志虚高
				k1, k2 := torrentDedupKeys(tor)
				if k1 != "" {
					if wasQualified, dup := siteSeen[k1]; dup {
						if wasQualified {
							keywordHadQualified = true
						}
						out.dupSkipped++
						continue
					}
					if _, dup := pageSeen[k1]; dup {
						out.dupSkipped++
						continue
					}
				}
				if k2 != "" {
					if wasQualified, dup := siteSeen[k2]; dup {
						if wasQualified {
							keywordHadQualified = true
						}
						out.dupSkipped++
						continue
					}
					if _, dup := pageSeen[k2]; dup {
						out.dupSkipped++
						continue
					}
				}
				if k1 != "" {
					pageSeen[k1] = struct{}{}
				}
				if k2 != "" {
					pageSeen[k2] = struct{}{}
				}
				videoTorrents = append(videoTorrents, tor)
			}

			// 按页批量识别（共享词法引擎单次快照，透传订阅级 ExtraCustomWords，并在启用外置 TSLM 时自动合并为 MicroBatch 批量预测）
			var batchParsed []*domain.ParsedMedia
			if req.Recognizer != nil && len(videoTorrents) > 1 {
				inputs := make([]domain.RecognizeInput, len(videoTorrents))
				for i, tor := range videoTorrents {
					inputs[i] = domain.RecognizeInput{
						Title:            tor.Title,
						Subtitle:         tor.Description,
						Labels:           tor.Labels,
						ExtraCustomWords: req.ExtraCustomWords,
					}
				}
				if bp, berr := req.Recognizer.ParseBatch(siteCtx, inputs); berr == nil && len(bp) == len(videoTorrents) {
					batchParsed = bp
				}
			}

			pageItems := make([]SearchResultItem, len(videoTorrents))
			for i, tor := range videoTorrents {
				if batchParsed != nil {
					pageItems[i] = SearchResultItem{
						Torrent: tor,
						Media:   slimSearchMedia(req.ExpectedMedia),
						Parsed:  slimSearchParsed(batchParsed[i]),
					}
				} else {
					pageItems[i] = e.parseItem(siteCtx, tor, req)
				}
			}

			var remappedSkip []bool
			if req.EpisodeRemapHook != nil && len(pageItems) > 0 {
				remapScene := strings.TrimSpace(req.EpisodeRemapScene)
				if remapScene == "" {
					remapScene = "search"
				}
				epGroup := strings.TrimSpace(req.EpisodeGroup)
				if epGroup == "" && req.ExpectedMedia != nil {
					epGroup = strings.TrimSpace(req.ExpectedMedia.EpisodeGroup)
				}
				remapInputs := make([]domain.EpisodeRemapItemInput, len(pageItems))
				for i, item := range pageItems {
					in := domain.BuildEpisodeRemapItemInput(
						i,
						item.Torrent.Title,
						item.Torrent.Description,
						"",
						item.Parsed,
						req.ExpectedMedia,
						req.SubscribeID,
						req.RequireSeason,
						epGroup,
						item.Torrent.PubDate,
					)
					if in.TMDBID <= 0 {
						if req.ExpectedTMDBID > 0 {
							in.TMDBID = req.ExpectedTMDBID
						} else if item.Torrent.TMDBID > 0 {
							in.TMDBID = item.Torrent.TMDBID
						}
					}
					if in.IMDBID == "" {
						if req.ExpectedIMDBID != "" {
							in.IMDBID = req.ExpectedIMDBID
						} else if item.Torrent.IMDBID != "" {
							in.IMDBID = item.Torrent.IMDBID
						}
					}
					if in.MediaType == "" && req.MediaType != "" && req.MediaType != domain.MediaTypeUnknown {
						in.MediaType = string(req.MediaType)
					}
					remapInputs[i] = in
				}
				remapOut := req.EpisodeRemapHook.InvokeEpisodeRemap(siteCtx, domain.EpisodeRemapHookInput{
					Scene: remapScene,
					Items: remapInputs,
				})
				for _, r := range remapOut.Results {
					if r.Index < 0 || r.Index >= len(pageItems) || !r.Updated {
						continue
					}
					if r.Skip {
						if remappedSkip == nil {
							remappedSkip = make([]bool, len(pageItems))
						}
						remappedSkip[r.Index] = true
						continue
					}
					pageItems[r.Index].Parsed = domain.ApplyEpisodeRemap(pageItems[r.Index].Parsed, r, req.RequireSeason)
				}
			}

			markSiteSeen := func(tor domain.TorrentInfo, qualified bool) {
				k1, k2 := torrentDedupKeys(tor)
				if k1 != "" {
					siteSeen[k1] = qualified
				}
				if k2 != "" {
					siteSeen[k2] = qualified
				}
			}

			pageMediaMatched := 0
			for i := range pageItems {
				item := pageItems[i]
				if remappedSkip != nil && remappedSkip[i] {
					markSiteSeen(item.Torrent, false)
					out.mediaFiltered++
					continue
				}
				// 先解析（含 episode.remap 插件修正）再执行廉价的媒体身份与目标季淘汰，仅对留存的相关结果运行昂贵的 L1-L3 过滤与 Trace 分配
				correctSearchItem(siteCtx, &item, req)
				if req.ExpectedMedia != nil {
					if !matchesExpectedMediaChecked(item.Torrent, item.Parsed, req.ExpectedMedia, isVideoSearch) {
						markSiteSeen(item.Torrent, false)
						out.mediaFiltered++
						continue
					}
					pageMediaMatched++
				}
				// 指定了剧集目标季时，直接过滤明确属于其他季的种子（如订 S02 时丢弃 S01 / S09）
				if req.RequireSeason != nil && *req.RequireSeason > 0 && item.Parsed != nil {
					seasonAllowed := true
					if len(item.Parsed.RemappedSeasonEpisodes) > 0 {
						_, seasonAllowed = item.Parsed.RemappedSeasonEpisodes[*req.RequireSeason]
					} else if item.Parsed.BeginSeason != nil && *item.Parsed.BeginSeason > 0 {
						startS := *item.Parsed.BeginSeason
						endS := startS
						if item.Parsed.EndSeason != nil && *item.Parsed.EndSeason >= startS {
							endS = *item.Parsed.EndSeason
						}
						if *req.RequireSeason < startS || *req.RequireSeason > endS {
							seasonAllowed = false
						}
					}
					if !seasonAllowed {
						markSiteSeen(item.Torrent, false)
						out.seasonFiltered++
						continue
					}
				}
				e.applyFilterToItem(siteCtx, &item, req)
				if item.Decision != nil && !item.Decision.Passed {
					out.l1Rejected++
				}
				collected = append(collected, item)
				qualified := isQualifiedHit(item, req)
				markSiteSeen(item.Torrent, qualified)
				if qualified {
					qualifiedHitsForKeyword++
					totalQualifiedHits++
					keywordHadQualified = true
					if len(requiredEpSet) > 0 {
						collectCoveredEpisodes(item.Parsed, req.RequireSeason, requiredEpSet, coveredRequiredEps)
					}
				}
			}

			// 单站顺序翻页早停：
			// 1) 当前页返回数低于页容量，说明已无下一页；
			// 2) 按目标媒体精准搜索时，连续 2 页零条命中目标媒体身份再早停（兼容按发布时间倒序的 PT 站，避免老片在第 2 页被误裁）。
			pageSize := res.PageSize
			if pageSize <= 0 {
				pageSize = 100
			}
			if len(res.Torrents) < pageSize {
				break
			}
			if req.ExpectedMedia != nil {
				if pageMediaMatched == 0 {
					consecutiveZeroMatchPages++
					if consecutiveZeroMatchPages >= 2 {
						break
					}
				} else {
					consecutiveZeroMatchPages = 0
				}
			}
		}

		searchedKinds[kwKind] = true
		if keywordHadQualified && kwNormKey != "" {
			hitNormalizedKeys[kwNormKey] = struct{}{}
		}

		// 精准多关键词早停策略：
		// 1) 指定目标缺失集（剧集订阅缺集搜索）：仅当全部目标缺失集均已被覆盖时才早停；
		// 2) 未指定缺失集但为剧集媒体搜索（手动剧集搜索、连载待更或洗版）：已有合格命中时，若后续仍有未搜的另一语种核心主别名则继续补搜，两侧均已尝试即早停；
		// 3) 其他场景（电影、单集精准搜索、无 ExpectedMedia 的裸关键词搜索）：保持首词合格命中即早停。
		if len(requiredEpSet) > 0 {
			if len(coveredRequiredEps) >= len(requiredEpSet) {
				break
			}
		} else if isTVMediaMultiAlias {
			if totalQualifiedHits > 0 && !hasUnsearchedCrossLangTitleAlias(keywords[kwIdx+1:], searchedKinds, hitNormalizedKeys, site.Def.Language) {
				break
			}
		} else if qualifiedHitsForKeyword > 0 {
			break
		}
	}

	if anyLiveSuccess && !hadFailure && !out.authFailed && e.sentinel != nil {
		e.sentinel.RecordSuccess(site.Def.Domain)
	} else if e.sentinel != nil && !hadFailure && !out.authFailed && (anySuccess || out.errMsg == "" || out.cancelled) {
		// 仅命中本地内存缓存或未实际发出请求（如主动取消、ctx 刚好过期或英文站跳过了全部中文关键词）时释放半开试探占位，不触发无意义统计落盘
		e.sentinel.ReleaseHalfOpen(site.Def.Domain)
	}
	out.items = collected
	out.elapsedMs = time.Since(siteStart).Milliseconds()
	if e.logger != nil && anySuccess {
		e.logger.DebugContext(ctx, fmt.Sprintf("站点[%s]搜索明细：原始 %d / 保留 %d", siteName, out.rawCount, len(collected)),
			"site", siteName,
			"domain", site.Def.Domain,
			"raw_count", out.rawCount,
			"count", len(collected),
			"l1_filtered", out.l1Rejected,
			"rel_filtered", out.mediaFiltered+out.seasonFiltered,
			"pages", out.pagesFetched,
			"span_ms", out.elapsedMs,
		)
	}
	return out
}

func classifySiteSearchError(err error, authFailed bool) string {
	if authFailed {
		return "auth_failed"
	}
	if err == nil {
		return ""
	}
	low := strings.ToLower(err.Error())
	switch {
	case strings.Contains(low, "timeout") || strings.Contains(low, "deadline exceeded"):
		return "timeout"
	case strings.Contains(low, "cloudflare") || strings.Contains(low, "403") || strings.Contains(low, "challenge"):
		return "waf_or_cf"
	case strings.Contains(low, "429") || strings.Contains(low, "rate"):
		return "rate_limited"
	default:
		return "request_error"
	}
}

// slimSearchMedia 裁剪挂在每条搜索结果上的冗余 MediaInfo 大字段（如 Extra 演员/推荐、长简介、全季集列表等），
// 保留前端卡片与添加下载弹窗所需的标识与基础元数据，避免 300-1000 条结果重复序列化 ~20MB。
func slimSearchMedia(m *domain.MediaInfo) *domain.MediaInfo {
	if m == nil {
		return nil
	}
	return &domain.MediaInfo{
		Source:           m.Source,
		Type:             m.Type,
		Title:            m.Title,
		EnTitle:          m.EnTitle,
		OriginalTitle:    m.OriginalTitle,
		OriginalLanguage: m.OriginalLanguage,
		Year:             m.Year,
		TMDBID:           m.TMDBID,
		IMDBID:           m.IMDBID,
		TVDBID:           m.TVDBID,
		DoubanID:         m.DoubanID,
		BangumiID:        m.BangumiID,
		PosterPath:       m.PosterPath,
		VoteAverage:      m.VoteAverage,
		Season:           m.Season,
		EpisodeGroup:     m.EpisodeGroup,
		Category:         m.Category,
		ReleaseDate:      m.ReleaseDate,
	}
}

// slimSearchParsed 移除仅供内部词法调试的 Tokens/SpanMaps 大数组（浅拷贝不修改识别器缓存对象）。
func slimSearchParsed(p *domain.ParsedMedia) *domain.ParsedMedia {
	if p == nil {
		return nil
	}
	cp := *p
	domain.SnapshotMediaCorrection(&cp)
	cp.Tokens = nil
	cp.SpanMaps = nil
	return &cp
}

func correctSearchItem(ctx context.Context, item *SearchResultItem, req SearchRequest) {
	media := req.ExpectedMedia
	episodeGroup := strings.TrimSpace(req.EpisodeGroup)
	if media == nil && req.ExpectedTMDBID > 0 {
		media = &domain.MediaInfo{TMDBID: req.ExpectedTMDBID, Type: req.MediaType, EpisodeGroup: episodeGroup}
	} else if media != nil && strings.TrimSpace(media.EpisodeGroup) == "" && episodeGroup != "" {
		mc := *media
		mc.EpisodeGroup = episodeGroup
		media = &mc
	}
	domain.ApplyMediaCorrection(ctx, req.MediaCorrectionHooks, item.Parsed, media, "search", item.Torrent.Title, item.Torrent.Description, item.Torrent.PubDate, nil)
}

func (e *SearchEngine) parseItem(ctx context.Context, tor domain.TorrentInfo, req SearchRequest) SearchResultItem {
	item := SearchResultItem{
		Torrent: tor,
		Media:   slimSearchMedia(req.ExpectedMedia),
	}
	if req.Recognizer != nil {
		if len(req.ExtraCustomWords) > 0 {
			if extFull, ok := req.Recognizer.(domain.ExtraWordsFullRecognizer); ok {
				if parsed, err := extFull.ParseWithExtraFull(ctx, tor.Title, tor.Description, nil, false, tor.Labels, req.ExtraCustomWords); err == nil {
					item.Parsed = slimSearchParsed(parsed)
					return item
				}
			} else if extRec, ok := req.Recognizer.(interface {
				ParseWithExtra(context.Context, string, string, []string, []string) (*domain.ParsedMedia, error)
			}); ok {
				if parsed, err := extRec.ParseWithExtra(ctx, tor.Title, tor.Description, tor.Labels, req.ExtraCustomWords); err == nil {
					item.Parsed = slimSearchParsed(parsed)
					return item
				}
			}
		}
		if labelRec, ok := req.Recognizer.(interface {
			ParseWithLabels(context.Context, string, string, []string) (*domain.ParsedMedia, error)
		}); ok && len(tor.Labels) > 0 {
			if parsed, err := labelRec.ParseWithLabels(ctx, tor.Title, tor.Description, tor.Labels); err == nil {
				item.Parsed = slimSearchParsed(parsed)
			}
		} else if parsed, err := req.Recognizer.Parse(ctx, tor.Title, tor.Description, nil, false); err == nil {
			item.Parsed = slimSearchParsed(parsed)
		}
	}
	return item
}

func (e *SearchEngine) applyFilterToItem(ctx context.Context, item *SearchResultItem, req SearchRequest) {
	if item == nil || req.Filter == nil || req.DisableFilter {
		return
	}
	mediaCat := strings.TrimSpace(req.MediaCategory)
	if mediaCat == "" && req.ExpectedMedia != nil {
		mediaCat = strings.TrimSpace(req.ExpectedMedia.Category)
	}
	if mediaCat == "" {
		mediaCat = strings.TrimSpace(req.Category)
	}
	var (
		dec *domain.FilterDecision
		err error
	)
	if ma, ok := req.Filter.(domain.MediaAwareTorrentFilter); ok {
		scene := strings.TrimSpace(req.FilterScene)
		if scene == "" {
			scene = "search"
		}
		dec, err = ma.EvaluateForMedia(ctx, req.FilterProfileName, domain.FilterMediaContext{
			MediaType:        req.MediaType,
			Category:         mediaCat,
			OrderedRuleNames: req.FilterProfileNames,
			Scene:            scene,
		}, item.Parsed, &item.Torrent)
	} else {
		dec, err = req.Filter.Evaluate(ctx, req.FilterProfileName, item.Parsed, &item.Torrent)
	}
	if err != nil {
		// Fail-Closed：规则组缺失/禁用/配置错误时严禁静默留空 Decision 导致放行
		reason := "过滤规则组配置错误（已安全拦截）：" + err.Error()
		var traces []domain.FilterTraceItem
		if dec != nil && len(dec.Traces) > 0 {
			traces = append(traces, dec.Traces...)
		}
		traces = append(traces, domain.FilterTraceItem{
			Layer:  "L1",
			RuleID: "profile_config_error",
			Label:  "规则组配置错误",
			Passed: false,
			Reason: reason,
		})
		item.Decision = &domain.FilterDecision{
			Passed:       false,
			RejectReason: reason,
			Traces:       traces,
		}
		return
	}
	if dec != nil {
		item.Decision = dec
	}
}

func (e *SearchEngine) evaluateItem(ctx context.Context, tor domain.TorrentInfo, req SearchRequest) SearchResultItem {
	item := e.parseItem(ctx, tor, req)
	correctSearchItem(ctx, &item, req)
	e.applyFilterToItem(ctx, &item, req)
	return item
}

// matchesExpectedMedia 在按媒体（mediaid）精准搜站点资源时执行相关性过滤（对齐原版 Neo TorrentHelper.match_torrent），
// 严格拦截非视频资源、电影/剧集跨类型混入、电影异年与缺年份误配、续集编号双向吞并及无关副标题撞词。
func matchesExpectedMedia(tor domain.TorrentInfo, parsed *domain.ParsedMedia, media *domain.MediaInfo) bool {
	return matchesExpectedMediaChecked(tor, parsed, media, false)
}

func matchesExpectedMediaChecked(tor domain.TorrentInfo, parsed *domain.ParsedMedia, media *domain.MediaInfo, alreadyCheckedVideo bool) bool {
	if media == nil {
		return true
	}
	// 0. 保守拦截纯音频/有声读物/原声大碟/电子书等非影视资源（含任意视频特征绝不误杀）
	if !alreadyCheckedVideo && IsNonVideoTorrent(tor.Title, tor.Description, tor.SiteDomain, tor.Category) {
		return false
	}
	// 1. 强外部 ID 匹配（TMDBID 优先于 IMDb；TMDB 电影/剧集 ID 空间相互独立，不可跨类型命中）
	if matched, decided, _ := MatchTorrentTMDB(tor, parsed, media.TMDBID, media.Type); decided {
		return matched
	}
	if media.IMDBID != "" && tor.IMDBID != "" {
		if strings.EqualFold(strings.TrimSpace(media.IMDBID), strings.TrimSpace(tor.IMDBID)) {
			return true
		}
		return false
	}

	// 2. 媒体类型硬互斥（完全对齐原版 Neo match_torrent）：
	//    电影搜索绝不允许 S01/E19/全18集/TVRip/剧集分类 混入；剧集搜索拦截明确标注为剧场版/电影的种子。
	if media.Type == domain.MediaTypeMovie {
		if IsSeriesTorrentForMovie(tor, parsed) {
			return false
		}
	} else if media.Type == domain.MediaTypeTV && parsed != nil && parsed.Type == domain.MediaTypeMovie {
		return false
	}

	// 3. 电影年份严格校验（对齐原版 Neo match_torrent: ±1 年容差，无年份不放行，彻底拦截 2012 老片/未上映新片误撞）
	if media.Type == domain.MediaTypeMovie {
		if wantYear, okW := parseYear4Int(media.Year); okW {
			gotYear, okG := extractMovieCandidateYear(tor, parsed)
			if !okG {
				return false
			}
			diff := wantYear - gotYear
			if diff < 0 {
				diff = -diff
			}
			if diff > 1 {
				return false
			}
		}
	}

	candidates := collectNormalizedMediaNames(media)
	if len(candidates) == 0 {
		return true
	}

	isNamePairMatch := func(got, want string) bool {
		return IsMediaNameMatch(got, want, media.Type)
	}

	// 4. 剧集按媒体搜索（未通过 IMDb/TMDB 显式命中）时的衍生剧 Spin-off、年份与季集拓扑护栏：
	//    1) 拦截衍生剧 Spin-off 混入正传（如 Solitary Gourmet Spin-off II 2023 混入 孤独的美食家 2012）；
	//    2) 首季（无明确 S02+ 续季号）年份差 >= 2 直接拦截（如 Shogun 2024 vs 1980）；
	//    3) 首季年份差 == 1 时，若种子有独立英文主标题且与目标所有英文/原名候选均不匹配、且主标题不含目标中文名，拦截异版撞车（如美版 3 Body Problem 2024 vs 国产 三体 2023），同时放行跨年完结同剧；
	//    4) 续季（S02+）年份下界守卫：续季不可能早于首播年减 1（如 2015 S02 绝不可能属于 2026 新剧）；
	//    5) 季集拓扑上限守卫：目标已具备确切季/集元数据时，拦截越界季号（> maxSeason+1）与远超全剧总集数的异作撞车。
	if media.Type == domain.MediaTypeTV && parsed != nil {
		if isTorrentSpinoffMismatch(tor, parsed, media) {
			return false
		}
		wantYear, okW := parseYear4Int(media.Year)
		gotYear, okG := parseYear4Int(parsed.Year)
		isNotSequelSeason := parsed.BeginSeason == nil || *parsed.BeginSeason <= 1
		if okW && okG && isNotSequelSeason {
			diff := wantYear - gotYear
			if diff < 0 {
				diff = -diff
			}
			if diff >= 2 {
				return false
			}
			if diff == 1 {
				gotEN := normalizeMatchText(parsed.ENName)
				if len([]rune(gotEN)) >= 2 {
					enMatched := false
					for _, want := range candidates {
						if isNamePairMatch(gotEN, want) {
							enMatched = true
							break
						}
					}
					if !enMatched && !titleContainsTargetCNName(tor.Title, media) {
						return false
					}
				}
			}
		} else if okW && okG && !isNotSequelSeason {
			if gotYear < wantYear-1 {
				return false
			}
		}
		if isTorrentSeasonEpisodeTopologyMismatch(parsed, media) {
			return false
		}
	}

	hasParsedTitle := false
	if parsed != nil {
		parsedNames := []string{
			normalizeMatchText(parsed.Title),
			normalizeMatchText(parsed.CNName),
			normalizeMatchText(parsed.ENName),
			normalizeMatchText(parsed.SubtitleCNName),
		}
		for _, pn := range parsedNames {
			if len([]rune(pn)) < 2 {
				continue
			}
			hasParsedTitle = true
			for _, want := range candidates {
				if isNamePairMatch(pn, want) {
					return true
				}
			}
		}
	}

	// 检查副标题头部片名别名段（按 `/` 拆分的别名，严格截断于 `|` / `：` / `第X期` 剧情简介之前；
	// 严格禁止纯 ASCII 短词 <=5 字母如 Hope / Up / Her 仅凭副标题单词撞中）
	for _, alias := range extractSubtitleTitleAliases(tor.Description) {
		for _, want := range candidates {
			if isShortASCIIOnly(want) {
				continue
			}
			if isNamePairMatch(alias, want) {
				return true
			}
		}
	}

	// 仅当词法引擎未能解析出任何独立片名时，才在主标题中回退精确/非续集冲突前缀匹配（绝不对整段副标题做宽泛 Contains）
	if !hasParsedTitle {
		titleNorm := normalizeMatchText(tor.Title)
		for _, want := range candidates {
			if len([]rune(want)) >= 2 && isNamePairMatch(titleNorm, want) {
				return true
			}
		}
	}
	return false
}

var reMovieTitleYear4 = regexp.MustCompile(`(?:^|[^0-9])(19\d{2}|20\d{2})(?:$|[^0-9])`)

// extractMovieCandidateYear 提取电影候选种子的 4 位年份（优先 parsed.Year，回退主标题合法 4 位年份，兼容手工构造或未填 Year 的解析结果）。
func extractMovieCandidateYear(tor domain.TorrentInfo, parsed *domain.ParsedMedia) (int, bool) {
	if parsed != nil {
		if y, ok := parseYear4Int(parsed.Year); ok {
			return y, true
		}
	}
	matches := reMovieTitleYear4.FindAllStringSubmatch(tor.Title, -1)
	for i := len(matches) - 1; i >= 0; i-- {
		raw := matches[i][1]
		// 排除 1080 / 2160 分辨率以及紧贴 p/i/x 的技术参数
		if raw == "1080" || raw == "2160" {
			continue
		}
		if y, ok := parseYear4Int(raw); ok && y >= 1900 && y <= 2099 {
			return y, true
		}
	}
	return 0, false
}

func isShortASCIIOnly(norm string) bool {
	if len(norm) == 0 || len(norm) > 5 {
		return false
	}
	for i := 0; i < len(norm); i++ {
		if norm[i] > 0x7F {
			return false
		}
	}
	return true
}

// extractNormSequelInfo 从已归一化的紧凑片名提取主干与末尾续集数字（如 "复仇者联盟5" -> ("复仇者联盟", 5)）。
func extractNormSequelInfo(norm string) (string, int) {
	rs := []rune(norm)
	if len(rs) < 3 {
		return norm, 0
	}
	last := rs[len(rs)-1]
	if last >= '2' && last <= '9' {
		prev := rs[len(rs)-2]
		if prev < '0' || prev > '9' {
			base := string(rs[:len(rs)-1])
			if len([]rune(base)) >= 2 {
				return base, int(last - '0')
			}
		}
	}
	return norm, 0
}

// IsMediaNameMatch 在归一化片名层执行续集安全、类型感知的标题匹配（导出供 SubscribeChain RSS/搜索共享同口径）。
// 核心铁律：
// 1. 绝不允许电影或带续集编号的作品通过 HasPrefix 双向吞并续集号（如 复仇者联盟5 <-> 复仇者联盟、沙丘2 <-> 沙丘）；
// 2. 电影要求完全精确相等（或仅差 "电影版"/"剧场版" 缀词且无续集号冲突）；
// 3. 剧集仅允许 got 在 want 后跟明确季号后缀（第X季 / S0X / Season X / Part X / 无续集冲突的单季数字）。
func IsMediaNameMatch(got, want string, mediaType domain.MediaType) bool {
	if got == "" || want == "" {
		return false
	}
	if got == want {
		return true
	}
	// 严格阻断同主干续集编号冲突（如 复仇者联盟5 vs 复仇者联盟、沙丘2 vs 沙丘、蜘蛛侠4 vs 蜘蛛侠）
	gotBase, gotSeq := extractNormSequelInfo(got)
	wantBase, wantSeq := extractNormSequelInfo(want)
	if gotBase == wantBase && gotSeq != wantSeq {
		// 仅当目标是电视剧且无续集号（如 "信号"），候选带单季号 "信号2" 时允许（剧集第2季常见写法）
		if mediaType == domain.MediaTypeTV && wantSeq == 0 && gotSeq >= 2 {
			return true
		}
		return false
	}
	if mediaType == domain.MediaTypeMovie {
		// 电影禁止模糊前缀截断或跨续集匹配；仅放行尾部 "电影版"/"剧场版" 修饰差异
		for _, suffix := range []string{"电影版", "剧场版", "themovie", "movie"} {
			if strings.TrimSuffix(got, suffix) == want || strings.TrimSuffix(want, suffix) == got {
				return true
			}
		}
		return false
	}
	// 电视剧：允许 got 在 want 后附带明确季集后缀（如 "信号第二季" / "信号s02" / "信号season2"）
	if strings.HasPrefix(got, want) {
		suffix := got[len(want):]
		if isReasonableTVTitleSuffix(suffix, wantSeq > 0) {
			return true
		}
	}
	// 电视剧反向前缀：仅当 want 是超长带副标题片名（如 "关于我转生变成史莱姆这档事红莲之绊"）且删去的尾部不是纯数字/续集号时才允许
	if strings.HasPrefix(want, got) {
		dropped := want[len(got):]
		if !isSequelOrDigitOnlySuffix(dropped) {
			gotLen := len([]rune(got))
			wantLen := len([]rune(want))
			if gotLen >= 5 && gotLen*10 >= wantLen*6 {
				return true
			}
		}
	}
	return false
}

func isSequelOrDigitOnlySuffix(s string) bool {
	if s == "" {
		return false
	}
	if s == "ii" || s == "iii" || s == "iv" || s == "v" || s == "vi" ||
		strings.HasPrefix(s, "part") || strings.HasPrefix(s, "第") {
		return true
	}
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

func isReasonableTVTitleSuffix(suffix string, wantHasTrailingNum bool) bool {
	if suffix == "" {
		return true
	}
	if strings.HasPrefix(suffix, "第") || strings.HasPrefix(suffix, "season") || strings.HasPrefix(suffix, "part") {
		return true
	}
	if len(suffix) >= 2 && suffix[0] == 's' && suffix[1] >= '0' && suffix[1] <= '9' {
		return true
	}
	if wantHasTrailingNum {
		return false
	}
	allDigits := true
	for _, r := range suffix {
		if r < '0' || r > '9' {
			allDigits = false
			break
		}
	}
	return allDigits
}

func containsSpinoffTag(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "spin-off") || strings.Contains(low, "spinoff")
}

func isTorrentSpinoffMismatch(tor domain.TorrentInfo, parsed *domain.ParsedMedia, media *domain.MediaInfo) bool {
	torHas := containsSpinoffTag(tor.Title)
	if !torHas && parsed != nil {
		torHas = containsSpinoffTag(parsed.Title) || containsSpinoffTag(parsed.ENName) || containsSpinoffTag(parsed.CNName)
	}
	if !torHas {
		return false
	}
	// 若目标剧名本身包含 spin-off / spinoff 则放行
	if containsSpinoffTag(media.Title) || containsSpinoffTag(media.EnTitle) || containsSpinoffTag(media.OriginalTitle) {
		return false
	}
	if media.Extra != nil {
		if list, ok := media.Extra["names"].([]string); ok {
			for _, n := range list {
				if containsSpinoffTag(n) {
					return false
				}
			}
		} else if listAny, ok := media.Extra["names"].([]any); ok {
			for _, v := range listAny {
				if s, ok := v.(string); ok && containsSpinoffTag(s) {
					return false
				}
			}
		}
	}
	return true
}

func parseYear4Int(raw string) (int, bool) {
	s := strings.TrimSpace(raw)
	if len(s) < 4 {
		return 0, false
	}
	y, err := strconv.Atoi(s[:4])
	if err != nil || y < 1890 || y > 2099 {
		return 0, false
	}
	return y, true
}

func titleContainsTargetCNName(title string, media *domain.MediaInfo) bool {
	titleNorm := normalizeMatchText(title)
	if titleNorm == "" || media == nil {
		return false
	}
	rawNames := []string{media.Title, media.OriginalTitle}
	if media.Extra != nil {
		if list, ok := media.Extra["names"].([]string); ok {
			rawNames = append(rawNames, list...)
		} else if listAny, ok := media.Extra["names"].([]any); ok {
			for _, v := range listAny {
				if s, ok := v.(string); ok {
					rawNames = append(rawNames, s)
				}
			}
		}
	}
	for _, raw := range rawNames {
		if !containsHan(raw) {
			continue
		}
		cn := normalizeMatchText(raw)
		if len([]rune(cn)) >= 2 && strings.Contains(titleNorm, cn) {
			return true
		}
	}
	return false
}

var subtitleLeadingTagPrefixes = []string{
	"官方", "国语", "粤语", "韩语", "日语", "英语", "原声",
	"中字", "简繁", "简中", "繁中", "双语", "内封", "内嵌", "特效",
	"完结", "连载", "全集", "高清", "蓝光", "杜比", "热门", "置顶", "推荐",
}

var subtitleTrailingTags = map[string]struct{}{
	"中字": {}, "简繁": {}, "简中": {}, "繁中": {}, "简日": {}, "繁日": {}, "中英": {}, "中日": {},
	"双语": {}, "双字": {}, "多语": {}, "内封": {}, "内嵌": {}, "外挂": {}, "特效": {}, "字幕": {},
	"国语": {}, "粤语": {}, "韩语": {}, "日语": {}, "英语": {}, "原声": {}, "国粤": {}, "双音轨": {},
	"完结": {}, "连载": {}, "全集": {}, "高清": {}, "蓝光": {}, "杜比": {}, "hdr": {}, "sdr": {},
	"1080p": {}, "2160p": {}, "720p": {}, "4k": {},
}

func stripTrailingSubtitleTags(s string) string {
	fields := strings.Fields(s)
	for len(fields) > 1 {
		last := strings.ToLower(strings.Trim(fields[len(fields)-1], "[]()【】（）.,，"))
		if _, ok := subtitleTrailingTags[last]; ok {
			fields = fields[:len(fields)-1]
			continue
		}
		break
	}
	return strings.Join(fields, " ")
}

// isTorrentSeasonEpisodeTopologyMismatch 校验剧集候选种子的季号与集号是否显著超出目标剧集已知拓扑上限，
// 为连载新番/TMDB 延迟建季保留充足裕量（季号 +1、集号 max(全剧总集数+12, 全剧总集数*2)），绝不误伤绝对集号动漫。
func isTorrentSeasonEpisodeTopologyMismatch(parsed *domain.ParsedMedia, media *domain.MediaInfo) bool {
	if parsed == nil || media == nil {
		return false
	}
	maxSeason := media.NumberOfSeasons
	totalEpsAcrossSeasons := 0
	for s, eps := range media.Seasons {
		if s > maxSeason {
			maxSeason = s
		}
		if s > 0 {
			totalEpsAcrossSeasons += len(eps)
		}
	}
	if parsed.BeginSeason != nil && *parsed.BeginSeason > 0 && maxSeason > 0 {
		if *parsed.BeginSeason > maxSeason+1 {
			return true
		}
	}
	maxKnownEps := media.NumberOfEpisodes
	if totalEpsAcrossSeasons > maxKnownEps {
		maxKnownEps = totalEpsAcrossSeasons
	}
	if parsed.BeginEpisode != nil && *parsed.BeginEpisode > 0 && maxKnownEps > 0 {
		limit := maxKnownEps + 12
		if doubled := maxKnownEps * 2; doubled > limit {
			limit = doubled
		}
		if *parsed.BeginEpisode > limit {
			return true
		}
	}
	return false
}

// dropTruncatedSubtitleTail 剥离 PT 站因字段长度限制而以 `..` / `…` 截断的残缺尾部别名，
// 防止半截词（如 `约瑟芬·..`）与其它片名误撞。
func dropTruncatedSubtitleTail(s string) string {
	trimmed := strings.TrimSpace(s)
	if !strings.HasSuffix(trimmed, "..") && !strings.HasSuffix(trimmed, "…") {
		return trimmed
	}
	lastSep := strings.LastIndexAny(trimmed, "/|｜")
	if lastSep <= 0 {
		return ""
	}
	return strings.TrimSpace(trimmed[:lastSep])
}

// isSingleASCIIWord 判断清洗后的副标题别名是否为单个无空格纯 ASCII 英文词（如 Signal / Hope / Monster），
// 此类单词极易在多语副标题碎片中误撞短片名（多词英文片名与中文片名均放行，主标题 parsed.ENName 亦不受影响）。
func isSingleASCIIWord(s string) bool {
	trimmed := strings.Trim(strings.TrimSpace(s), "[]()【】（）.,，!！?？'\"·-_:;")
	if trimmed == "" || strings.ContainsAny(trimmed, " \t") {
		return false
	}
	hasLetter := false
	for _, r := range trimmed {
		if r > 0x7F {
			return false
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			hasLetter = true
			continue
		}
		if (r >= '0' && r <= '9') || r == '-' || r == '\'' || r == '&' {
			continue
		}
		return false
	}
	return hasLetter
}

// extractSubtitleTitleAliases 从 PT 站副标题头部提取干净的片名别名列表，避开剧情简介/演职员表噪声。
func extractSubtitleTitleAliases(desc string) []string {
	s := dropTruncatedSubtitleTail(desc)
	if s == "" {
		return nil
	}
	// 去除前导方括号站内标签，例如 "[热门] [官组]"
	for strings.HasPrefix(s, "[") || strings.HasPrefix(s, "【") {
		endIdx := strings.IndexAny(s, "]】")
		if endIdx <= 0 || endIdx > 24 {
			break
		}
		s = strings.TrimSpace(s[endIdx+1:])
	}
	// 截断剧情简介 / 演职员 / 分集标题（|、｜、：、:、主演、导演、正片、第X季、第X期、全X集）
	cutMarkers := []string{"|", "｜", "：", ":", "主演", "导演", "正片", "第", "全"}
	cutPos := len(s)
	for _, mk := range cutMarkers {
		if idx := strings.Index(s, mk); idx > 0 && idx < cutPos {
			cutPos = idx
		}
	}
	head := strings.TrimSpace(s[:cutPos])
	if head == "" {
		return nil
	}
	parts := strings.Split(head, "/")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		p := strings.TrimSpace(part)
		if strings.HasSuffix(p, "..") || strings.HasSuffix(p, "…") {
			continue
		}
		// 去掉括注地区，例如 "解码追凶(港)" -> "解码追凶"
		if idx := strings.IndexAny(p, "(（"); idx > 0 {
			p = strings.TrimSpace(p[:idx])
		}
		if isSingleASCIIWord(p) {
			continue
		}
		n := normalizeMatchText(p)
		if len([]rune(n)) < 2 {
			continue
		}
		out = append(out, n)
		// 对空格分隔的后置语言/状态标签（如 "无日历源剧00 中字"）剥离尾部标签保留干净片名
		if trimmedTail := stripTrailingSubtitleTags(p); trimmedTail != "" && trimmedTail != p && !isSingleASCIIWord(trimmedTail) {
			if nt := normalizeMatchText(trimmedTail); len([]rune(nt)) >= 2 && nt != n {
				out = append(out, nt)
			}
		}
		// 对首段额外尝试剥离 PT 站紧贴片名的前缀标签（如 "中字完结信号" -> "信号"，"官方国语中字心动的信号" -> "心动的信号"）
		stripped := n
		for {
			changed := false
			for _, prefix := range subtitleLeadingTagPrefixes {
				if strings.HasPrefix(stripped, prefix) && len([]rune(stripped)) > len([]rune(prefix))+1 {
					stripped = strings.TrimPrefix(stripped, prefix)
					changed = true
				}
			}
			if !changed {
				break
			}
		}
		if stripped != n && len([]rune(stripped)) >= 2 {
			out = append(out, stripped)
		}
	}
	return out
}

func collectNormalizedMediaNames(m *domain.MediaInfo) []string {
	rawNames := []string{m.Title, m.EnTitle, m.OriginalTitle}
	if m.Extra != nil {
		if list, ok := m.Extra["names"].([]string); ok {
			rawNames = append(rawNames, list...)
		} else if listAny, ok := m.Extra["names"].([]any); ok {
			for _, v := range listAny {
				if s, ok := v.(string); ok {
					rawNames = append(rawNames, s)
				}
			}
		}
	}
	seen := make(map[string]struct{}, len(rawNames))
	out := make([]string, 0, len(rawNames))
	for _, r := range rawNames {
		n := normalizeMatchText(r)
		if len([]rune(n)) < 2 {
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

var searchTradToSimp = map[rune]rune{
	'國': '国', '際': '际', '愛': '爱', '夢': '梦', '龍': '龙', '風': '风', '雲': '云', '語': '语',
	'劍': '剑', '滅': '灭', '進': '进', '擊': '击', '轉': '转', '無': '无', '職': '职', '偵': '侦',
	'傳': '传', '說': '说', '戰': '战', '記': '记', '錄': '录', '東': '东', '電': '电', '視': '视',
	'劇': '剧', '畫': '画', '萬': '万', '與': '与', '為': '为', '這': '这', '個': '个', '會': '会',
	'來': '来', '時': '时', '間': '间', '開': '开', '關': '关', '門': '门', '裡': '里', '裏': '里',
	'過': '过', '還': '还', '對': '对', '從': '从', '後': '后', '發': '发', '現': '现', '實': '实',
	'體': '体', '經': '经', '歷': '历', '點': '点', '號': '号', '雙': '双', '單': '单', '別': '别',
	'蓮': '莲', '殼': '壳', '機': '机', '動': '动', '隊': '队', '俠': '侠', '盜': '盗', '賊': '贼',
	'復': '复', '聯': '联', '詭': '诡', '異': '异', '殺': '杀', '獵': '猎', '獸': '兽', '靈': '灵',
	'聖': '圣', '宮': '宫', '歸': '归', '離': '离', '絕': '绝', '終': '终', '結': '结', '續': '续',
	'話': '话', '場': '场', '紀': '纪', '銀': '银', '鐵': '铁', '鋼': '钢', '紅': '红', '藍': '蓝',
	'綠': '绿', '黃': '黄', '葉': '叶', '櫻': '樱', '鈴': '铃', '氣': '气', '聲': '声', '聽': '听',
	'見': '见', '覺': '觉', '鏡': '镜', '謎': '谜', '惡': '恶', '護': '护', '衛': '卫', '師': '师',
	'長': '长', '學': '学', '園': '园', '團': '团', '樂': '乐', '戲': '戏', '藝': '艺', '術': '术',
	'館': '馆', '樓': '楼', '島': '岛', '灣': '湾', '華': '华', '漢': '汉', '軍': '军', '將': '将',
	'騎': '骑', '槍': '枪', '艦': '舰', '飛': '飞', '車': '车', '網': '网', '數': '数', '寶': '宝',
	'醫': '医', '藥': '药', '運': '运', '願': '愿', '勝': '胜', '驚': '惊', '懸': '悬', '獄': '狱',
	'尋': '寻', '憶': '忆', '戀': '恋', '親': '亲', '兒': '儿', '貓': '猫', '獅': '狮', '鳥': '鸟',
	'魚': '鱼', '蟲': '虫', '馬': '马', '豬': '猪', '樹': '树', '陽': '阳', '霧': '雾', '閃': '闪',
	'獨': '独', '靜': '静', '變': '变', '斷': '断', '創': '创', '權': '权', '義': '义', '書': '书',
	'圖': '图', '遊': '游', '瘋': '疯', '讓': '让', '鍊': '炼', '迴': '回', '鏈': '链', '諜': '谍',
	'飯': '饭', '膽': '胆', '黨': '党', '頭': '头', '蒼': '苍', '爾': '尔', '魯': '鲁', '獻': '献',
	'滾': '滚', '敗': '败', '奧': '奥', '滿': '满', '鬧': '闹', '節': '节', '隱': '隐', '騷': '骚',
	'輻': '辐', '紙': '纸', '魷': '鱿',
}

func normalizeMatchText(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if simp, ok := searchTradToSimp[r]; ok {
			r = simp
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') ||
			(r >= 0x4E00 && r <= 0x9FFF) || // CJK
			(r >= 0x3040 && r <= 0x30FF) || // Hiragana/Katakana
			(r >= 0xAC00 && r <= 0xD7AF) { // Hangul
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isQualifiedHit(item SearchResultItem, req SearchRequest) bool {
	if item.Decision != nil && !item.Decision.Passed {
		return false
	}
	// 身份消歧校验（TMDBID 优先于 IMDb；若双方具备 TMDBID 则以 TMDBID 为权威，否则回退 IMDb 校验）
	tmdbMatched := false
	if req.ExpectedTMDBID > 0 {
		if matched, decided, _ := MatchTorrentTMDB(item.Torrent, item.Parsed, req.ExpectedTMDBID, req.MediaType); decided {
			if !matched {
				return false
			}
			tmdbMatched = true
		}
	}
	if !tmdbMatched && req.ExpectedIMDBID != "" && item.Torrent.IMDBID != "" && !strings.EqualFold(req.ExpectedIMDBID, item.Torrent.IMDBID) {
		return false
	}
	if item.Parsed != nil {
		if req.RequireSeason != nil {
			if len(item.Parsed.RemappedSeasonEpisodes) > 0 {
				if _, ok := item.Parsed.RemappedSeasonEpisodes[*req.RequireSeason]; !ok {
					return false
				}
			} else if item.Parsed.BeginSeason != nil {
				begin, end := *item.Parsed.BeginSeason, *item.Parsed.BeginSeason
				if item.Parsed.EndSeason != nil {
					end = *item.Parsed.EndSeason
				}
				if *req.RequireSeason < begin || *req.RequireSeason > end {
					return false
				}
			}
		}
		if req.RequireEpisode != nil {
			if len(item.Parsed.RemappedSeasonEpisodes) > 0 && req.RequireSeason != nil {
				if !parsedContainsEpisodeForSeason(item.Parsed, req.RequireSeason, *req.RequireEpisode) {
					return false
				}
			} else if item.Parsed.BeginEpisode != nil && len(item.Parsed.EpisodeList) == 0 {
				season := 1
				if item.Parsed.BeginSeason != nil {
					season = *item.Parsed.BeginSeason
				}
				if req.RequireSeason != nil {
					season = *req.RequireSeason
				}
				total := 0
				if req.ExpectedMedia != nil {
					total = len(req.ExpectedMedia.Seasons[season])
				}
				begin, end, ok := domain.MediaEpisodeRangeForSeason(item.Parsed, season, total)
				if !ok || *req.RequireEpisode < begin || *req.RequireEpisode > end {
					return false
				}
			} else if !parsedContainsEpisode(item.Parsed, *req.RequireEpisode) {
				return false
			}
		}
	}
	return true
}

func parsedContainsEpisode(p *domain.ParsedMedia, ep int) bool {
	return parsedContainsEpisodeForSeason(p, nil, ep)
}

func parsedContainsEpisodeForSeason(p *domain.ParsedMedia, reqSeason *int, ep int) bool {
	if p == nil {
		return false
	}
	if len(p.RemappedSeasonEpisodes) > 0 && reqSeason != nil {
		eps, ok := p.RemappedSeasonEpisodes[*reqSeason]
		if !ok {
			return false
		}
		for _, e := range eps {
			if e == ep {
				return true
			}
		}
		return false
	}
	if len(p.EpisodeList) > 0 {
		for _, e := range p.EpisodeList {
			if e == ep {
				return true
			}
		}
		return false
	}
	if p.BeginEpisode != nil {
		end := *p.BeginEpisode
		if p.EndEpisode != nil && *p.EndEpisode >= end {
			end = *p.EndEpisode
		}
		return ep >= *p.BeginEpisode && ep <= end
	}
	// 整季包（无明确单集范围）视为覆盖目标集
	return p.BeginSeason != nil
}

// collectCoveredEpisodes 汇总单条合格命中覆盖到的目标缺失集，兼容 episode.remap 跨季映射与整季包。
func collectCoveredEpisodes(p *domain.ParsedMedia, reqSeason *int, required map[int]struct{}, covered map[int]struct{}) {
	if p == nil || len(required) == 0 {
		return
	}
	if len(p.RemappedSeasonEpisodes) > 0 && reqSeason != nil {
		eps, ok := p.RemappedSeasonEpisodes[*reqSeason]
		if !ok {
			return
		}
		for _, ep := range eps {
			if _, need := required[ep]; need {
				covered[ep] = struct{}{}
			}
		}
		return
	}
	if len(p.EpisodeList) > 0 {
		for _, ep := range p.EpisodeList {
			if _, need := required[ep]; need {
				covered[ep] = struct{}{}
			}
		}
		return
	}
	if p.BeginEpisode != nil {
		startEp := *p.BeginEpisode
		endEp := startEp
		if p.EndEpisode != nil && *p.EndEpisode >= startEp {
			endEp = *p.EndEpisode
		}
		for ep := range required {
			if ep >= startEp && ep <= endEp {
				covered[ep] = struct{}{}
			}
		}
		return
	}
	// 整季包（无明确单集且 BeginSeason != nil 且匹配目标季或无 reqSeason）：视为覆盖全部目标缺失集
	if p.BeginSeason != nil {
		if reqSeason != nil {
			startS := *p.BeginSeason
			endS := startS
			if p.EndSeason != nil && *p.EndSeason >= startS {
				endS = *p.EndSeason
			}
			if *reqSeason < startS || *reqSeason > endS {
				return
			}
		}
		for ep := range required {
			covered[ep] = struct{}{}
		}
	}
}

type searchKeywordKind uint8

const (
	kwKindOther searchKeywordKind = iota
	kwKindNonLatin
	kwKindLatin
	kwKindIMDB
)

var searchIMDBKeywordRe = regexp.MustCompile(`(?i)^tt\d+$`)

func containsCJKOrNonLatin(s string) bool {
	for _, r := range s {
		if (r >= 0x4E00 && r <= 0x9FFF) ||
			(r >= 0x3400 && r <= 0x4DBF) ||
			(r >= 0x3040 && r <= 0x30FF) ||
			(r >= 0xAC00 && r <= 0xD7AF) {
			return true
		}
	}
	return false
}

func classifySearchKeyword(kw string) searchKeywordKind {
	trimmed := strings.TrimSpace(kw)
	if trimmed == "" {
		return kwKindOther
	}
	if searchIMDBKeywordRe.MatchString(trimmed) {
		return kwKindIMDB
	}
	if containsCJKOrNonLatin(trimmed) {
		return kwKindNonLatin
	}
	for _, r := range trimmed {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			return kwKindLatin
		}
	}
	return kwKindOther
}

func normalizeSearchKeywordKey(kw string) string {
	var b strings.Builder
	b.Grow(len(kw))
	for _, r := range strings.ToLower(strings.TrimSpace(kw)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// pendingCrossLangTargetKind 判断在已有单语种命中时，是否还缺少另一语种核心主别名待补搜。
func pendingCrossLangTargetKind(searchedKinds map[searchKeywordKind]bool, siteLanguage string) (searchKeywordKind, bool) {
	searchedNonLatin := searchedKinds[kwKindNonLatin]
	searchedLatin := searchedKinds[kwKindLatin]
	if searchedNonLatin && !searchedLatin {
		return kwKindLatin, true
	}
	if searchedLatin && !searchedNonLatin && siteLanguage != "en" {
		return kwKindNonLatin, true
	}
	return kwKindOther, false
}

// hasUnsearchedCrossLangTitleAlias 检查剩余关键词中是否存在尚未尝试过的另一语种核心标题别名。
func hasUnsearchedCrossLangTitleAlias(remaining []string, searchedKinds map[searchKeywordKind]bool, hitNormalizedKeys map[string]struct{}, siteLanguage string) bool {
	targetKind, need := pendingCrossLangTargetKind(searchedKinds, siteLanguage)
	if !need {
		return false
	}
	for _, kw := range remaining {
		if siteLanguage == "en" && containsHan(kw) {
			continue
		}
		if key := normalizeSearchKeywordKey(kw); key != "" {
			if _, covered := hitNormalizedKeys[key]; covered {
				continue
			}
		}
		if classifySearchKeyword(kw) == targetKind {
			return true
		}
	}
	return false
}

func torrentDedupKeys(t domain.TorrentInfo) (string, string) {
	var k1, k2 string
	if h := strings.ToLower(strings.TrimSpace(t.InfoHash)); h != "" {
		k1 = "hash:" + h
	}
	loc := firstNonEmpty(t.Enclosure, t.PageURL, strings.ToLower(strings.TrimSpace(t.Title)))
	if loc != "" {
		k2 = "site:" + strings.ToLower(t.SiteDomain) + "|" + loc
	}
	return k1, k2
}

func priorityOfItem(it SearchResultItem) int {
	if it.Decision == nil {
		return 0
	}
	if !it.Decision.Passed {
		return -1
	}
	return it.Decision.EncodedPriority
}

func dedupeNonEmptyStrings(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, s := range in {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			continue
		}
		low := strings.ToLower(trimmed)
		if _, dup := seen[low]; dup {
			continue
		}
		seen[low] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func containsHan(s string) bool {
	for _, r := range s {
		if r >= 0x4E00 && r <= 0x9FFF {
			return true
		}
	}
	return false
}
