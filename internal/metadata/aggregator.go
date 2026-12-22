package metadata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// AggregatorConfig 配置多源元数据并发刮削与多榜单聚合器。
type AggregatorConfig struct {
	TMDB     *TMDBClient
	TVDB     *TVDBClient
	Douban   *DoubanClient
	Bangumi  *BangumiClient
	AniList  *AniListClient
	Priority []string     // 默认 ["tmdb", "douban", "tvdb", "bangumi", "anilist"]
	Logger   *slog.Logger `json:"-"`
}

const (
	// scrapeInfoLogThrottleWindow 限制同一片名+来源+媒体ID在短窗口内仅输出 1 条 INFO，
	// 其余不同查询组合/强刷/跨缓存命中的重复刮削自动降级为 DEBUG，根治 metadata.jsonl 刷屏失衡。
	scrapeInfoLogThrottleWindow = 10 * time.Minute
	scrapeInfoLogMaxEntries     = 2048
)

// ErrNoMetadataResult 表示所有已启用的元数据来源均未发生上游错误，仅未匹配到对应影视条目。
var ErrNoMetadataResult = errors.New("所有元数据来源均未返回结果")

// Aggregator 统一编排 TMDB / 豆瓣 / TVDB / Bangumi / AniList 多源并发刮削与发现/推荐榜单聚合。
type Aggregator struct {
	tmdb            *TMDBClient
	tvdb            *TVDBClient
	douban          *DoubanClient
	bangumi         *BangumiClient
	anilist         *AniListClient
	streaming       *StreamingDiscoverClient
	priority        []string
	recogCache      *recognizeCache
	detailCache     *ttlLRUCache[*ScrapeResult]
	discoverCache   *ttlLRUCache[[]DiscoverItem]
	backdropCache   *ttlLRUCache[heroBackdropCacheEntry]
	discoverGen     atomic.Uint64
	scrapeSF        *singleflightGroup[*ScrapeResult]
	discoverSF      *singleflightGroup[[]DiscoverItem]
	backdropSF      *singleflightGroup[heroBackdropCacheEntry]
	logger          *slog.Logger
	infoLogMu       sync.Mutex
	infoLogRecent   map[string]time.Time
	infoLogWindow   time.Duration
	hooksMu         sync.RWMutex
	correctionHooks domain.MediaCorrectionHookInvoker
}

// NewAggregator 创建元数据多源聚合器。
func NewAggregator(cfg AggregatorConfig) *Aggregator {
	prio := cfg.Priority
	if len(prio) == 0 {
		prio = []string{SourceTMDB, SourceDouban, SourceTVDB, SourceBangumi, SourceAniList}
	}
	return &Aggregator{
		tmdb:          cfg.TMDB,
		tvdb:          cfg.TVDB,
		douban:        cfg.Douban,
		bangumi:       cfg.Bangumi,
		anilist:       cfg.AniList,
		streaming:     NewStreamingDiscoverClient(nil),
		priority:      prio,
		recogCache:    newRecognizeCache(),
		detailCache:   newTTLLRUCache[*ScrapeResult](tmdbDetailCacheMax),
		discoverCache: newTTLLRUCache[[]DiscoverItem](discoverCacheMax),
		backdropCache: newTTLLRUCache[heroBackdropCacheEntry](heroBackdropCacheMax),
		scrapeSF:      newSingleflightGroup[*ScrapeResult](),
		discoverSF:    newSingleflightGroup[[]DiscoverItem](),
		backdropSF:    newSingleflightGroup[heroBackdropCacheEntry](),
		logger:        cfg.Logger,
		infoLogRecent: make(map[string]time.Time),
		infoLogWindow: scrapeInfoLogThrottleWindow,
	}
}

// SetLogger 注入元数据板块结构化日志记录器（由 L4 装配 ScopeMetadata；INFO 仅留 metadata 板块，WARN/ERROR 镜像进 all）。
func (a *Aggregator) SetLogger(l *slog.Logger) {
	if a != nil {
		a.logger = l
	}
}

// Scrape 执行多源并发刮削：外部 ID 互查 -> 各源并发抓取 -> 按优先级合并 domain.MediaInfo 与单集播出日历。
// HasTMDB 返回聚合器是否已配置有效的 TMDB 数据源。
func (a *Aggregator) HasTMDB() bool {
	return a != nil && a.tmdb != nil && a.tmdb.IsConfigured()
}

// TMDB 返回聚合器内部绑定的 TMDB 客户端实例（只读引用，供本地刮削器复用缓存与详情接口）。
func (a *Aggregator) TMDB() *TMDBClient {
	if a == nil {
		return nil
	}
	return a.tmdb
}

type searchModeCtxKey struct{}

// WithSearchMode 在 context 中标记当前调用属于探索性搜索路径，
// 供 Aggregator.Scrape 抑制预期未命中与正常主源回退次源的 WARN 噪声（真实上游错误仍保留 WARN）。
func WithSearchMode(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, searchModeCtxKey{}, true)
}

// IsSearchMode 判断 context 是否带有探索性搜索模式标记。
func IsSearchMode(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(searchModeCtxKey{}).(bool)
	return v
}

func (a *Aggregator) scrapeOriginal(ctx context.Context, query ScrapeQuery) (*ScrapeResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q := query
	if !q.SearchMode && IsSearchMode(ctx) {
		q.SearchMode = true
	}
	isRecognizeCache := q.RecognizeMode && !q.IncludeCalendar
	recogKey := buildRecognizeCacheKey(q)
	detailKey := buildDetailScrapeCacheKey(q)

	// 1. 识别映射缓存（24h 正缓存 / 30m 负缓存）与详情/日历缓存（6h 详情 / 3h 季日历），支持 ForceRefresh 旁路
	if !q.ForceRefresh {
		if isRecognizeCache && a.recogCache != nil {
			if cached, rem, hit := a.recogCache.getWithTTL(recogKey); hit {
				if cached == nil {
					remStr := formatCacheRemainingTTL(rem)
					if a.logger != nil {
						a.logger.DebugContext(ctx, fmt.Sprintf("元数据识别命中负缓存：%s", scrapeQueryLabel(q)),
							"query", scrapeQueryLabel(q),
							"remaining_ttl", remStr,
							"remaining_sec", int(rem.Seconds()),
						)
					}
					return nil, fmt.Errorf("缓存命中：未匹配到对应影视条目（负缓存剩余 %s）", remStr)
				}
				cp := cloneScrapeResult(cached)
				sanitizeScrapeResult(cp)
				return cp, nil
			}
		} else if !isRecognizeCache && a.detailCache != nil {
			if cached, hit := a.detailCache.get(detailKey); hit && cached != nil {
				cp := cloneScrapeResult(cached)
				sanitizeScrapeResult(cp)
				return cp, nil
			}
		}
	}

	execScrape := func(callCtx context.Context) (*ScrapeResult, error) {
		return a.scrapeUncached(callCtx, q, isRecognizeCache, recogKey, detailKey)
	}

	var (
		res *ScrapeResult
		err error
	)
	if !q.ForceRefresh && a.scrapeSF != nil {
		sfKey := "detail:" + detailKey
		if isRecognizeCache {
			sfKey = "recog:" + recogKey
		}
		res, err = a.scrapeSF.Do(ctx, sfKey, execScrape)
	} else {
		res, err = execScrape(ctx)
	}
	if err != nil {
		return nil, err
	}
	return cloneScrapeResult(res), nil
}

func shouldWriteRecognizeNegCache(hasTMDB bool, q ScrapeQuery, errs map[string]string, ctx context.Context) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	hasExplicitNonTMDBID := strings.TrimSpace(q.DoubanID) != "" || q.BangumiID > 0 || q.AniListID > 0 || strings.TrimSpace(q.TVDBID) != ""
	if hasExplicitNonTMDBID {
		for _, msg := range errs {
			if isTransientMetadataErrMsg(msg) {
				return false
			}
		}
		return len(errs) == 0
	}
	// 主源 TMDB 已配置时，只要 TMDB 本身未出现网络超时/429/5xx 等故障（正常返回空结果），
	// 即使辅助兜底源（如豆瓣风控 403/5xx/超时）失败，也应写入负缓存防止未收录标题被重复狂轰。
	if hasTMDB {
		for _, key := range []string{"tmdb_search", "tmdb_find_imdb", "tmdb_find_tvdb"} {
			if strings.TrimSpace(errs[key]) != "" {
				return false
			}
		}
		if tmdbErr := strings.TrimSpace(errs[SourceTMDB]); tmdbErr != "" && isTransientMetadataErrMsg(tmdbErr) {
			return false
		}
		return true
	}
	for _, msg := range errs {
		if isTransientMetadataErrMsg(msg) {
			return false
		}
	}
	return true
}

func hasAuthoritativeExternalMediaID(m *domain.MediaInfo) bool {
	if m == nil {
		return false
	}
	return m.TMDBID > 0 ||
		strings.TrimSpace(m.DoubanID) != "" ||
		m.BangumiID > 0 ||
		strings.TrimSpace(m.TVDBID) != "" ||
		strings.TrimSpace(m.IMDBID) != ""
}

// shouldWriteRecognizePosCache 守卫 24h 识别正缓存：
// 当 TMDB 故障降级到无 TMDBID 结果，或合并结果缺失任何权威外部 ID 时，严禁写入 24h 长效正缓存污染全天整理与订阅。
func shouldWriteRecognizePosCache(tmdbConfigured bool, hasExplicitNonTMDBID bool, merged *domain.MediaInfo, errs map[string]string, ctx context.Context) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	if !hasAuthoritativeExternalMediaID(merged) {
		return false
	}
	if tmdbConfigured && !hasExplicitNonTMDBID {
		if merged.TMDBID <= 0 {
			// TMDB 主源可用但出现搜索/互查/详情故障，降级到无 TMDBID 的外源结果时严禁长效正缓存
			for _, key := range []string{"tmdb_search", "tmdb_find_imdb", "tmdb_find_tvdb", "tmdb_enrich_detail", SourceTMDB} {
				if strings.TrimSpace(errs[key]) != "" {
					return false
				}
			}
			// 若未记录具体 TMDB key 但存在任意上游错误且缺失 TMDBID，同样不写长效正缓存
			if len(errs) > 0 {
				return false
			}
			return true
		}
		// 已拿到 TMDBID：仅当主源 TMDB 详情未失败时才允许写入 24h 正缓存
		if strings.TrimSpace(errs[SourceTMDB]) != "" || strings.TrimSpace(errs["tmdb_enrich_detail"]) != "" {
			return false
		}
		return true
	}
	return len(errs) == 0
}

// shouldWriteRecognizePosCacheForQuery 在基础正缓存守卫之上增加纯名识别异年防毒化检查：
// 当通过纯片名识别且请求带明确 4 位年份，但合并结果与目标年份相差 >= 2 年且既非 TV 续季/长番跨年也不命中任意季首播年时，
// 拒绝写入 24h 长效正缓存，防止错配结果整天污染整理与订阅。
func shouldWriteRecognizePosCacheForQuery(tmdbConfigured bool, hasExplicitNonTMDBID bool, q ScrapeQuery, merged *domain.MediaInfo, seasons []SeasonAirCalendar, errs map[string]string, ctx context.Context) (bool, string) {
	if !shouldWriteRecognizePosCache(tmdbConfigured, hasExplicitNonTMDBID, merged, errs, ctx) {
		return false, "base_guard"
	}
	// 显式外部 ID 指定或未传年份时不触发异年拦截
	if q.TMDBID > 0 || hasExplicitNonTMDBID || strings.TrimSpace(q.IMDBID) != "" {
		return true, ""
	}
	qYearStr := extractYearStr(q.Year)
	mYearStr := extractYearStr(merged.Year)
	if qYearStr == "" || mYearStr == "" {
		return true, ""
	}
	qY, errQ := strconv.Atoi(qYearStr)
	mY, errM := strconv.Atoi(mYearStr)
	if errQ != nil || errM != nil {
		return true, ""
	}
	diff := qY - mY
	if diff < 0 {
		diff = -diff
	}
	if diff <= 1 {
		return true, ""
	}
	if merged.Type == domain.MediaTypeTV {
		// 续季（S02+）或长番高集号（>=20）晚于首播年属于正常跨年播映
		if (q.Season > 1 || q.Episode >= 20) && qY >= mY {
			return true, ""
		}
		// 检查目标季或已知季首播年是否与请求年份接近
		for _, sc := range seasons {
			syStr := extractYearStr(sc.AirDate)
			if syStr == "" {
				continue
			}
			if sy, err := strconv.Atoi(syStr); err == nil {
				sd := qY - sy
				if sd < 0 {
					sd = -sd
				}
				if sd <= 1 {
					return true, ""
				}
			}
		}
		if merged.Extra != nil {
			if syMap, ok := merged.Extra["season_years"].(map[int]string); ok {
				for _, rawY := range syMap {
					if sy, err := strconv.Atoi(extractYearStr(rawY)); err == nil {
						sd := qY - sy
						if sd < 0 {
							sd = -sd
						}
						if sd <= 1 {
							return true, ""
						}
					}
				}
			}
		}
	}
	return false, "year_mismatch"
}

// scoreTMDBProbeCandidate 对显式 TMDBID 双路探测（movie vs tv）的候选结果进行标题+年份+词法提示综合打分，
// 解决剧场版/电影名含「第2话/Chapter 2」等被词法误猜为 TV 且同 ID 恰有 TV 条目时的跨类型撞车。
func scoreTMDBProbeCandidate(q ScrapeQuery, res *TMDBDetailResult, candType domain.MediaType) int {
	if res == nil {
		return -10000
	}
	m := &res.Media
	score := 0

	// 1. 标题归一化匹配分（权重最高）
	qNames := make([]string, 0, 5)
	for _, raw := range []string{q.Title, q.CNName, q.ENName, q.SubtitleCNName, q.OriginalTitle} {
		if k := normRecognizeTitle(raw); k != "" {
			qNames = append(qNames, k)
		}
	}
	cNames := make([]string, 0, 8)
	for _, raw := range []string{m.Title, m.EnTitle, m.OriginalTitle} {
		if k := normTitleKey(raw); k != "" {
			cNames = append(cNames, k)
		}
	}
	if m.Extra != nil {
		if list, ok := m.Extra["names"].([]string); ok {
			for _, raw := range list {
				if k := normTitleKey(raw); k != "" {
					cNames = append(cNames, k)
				}
			}
		}
	}
	bestTitleScore := 0
	for _, qn := range qNames {
		qLen := len([]rune(qn))
		for _, cn := range cNames {
			if qn == cn {
				bestTitleScore = 100
				break
			}
			cLen := len([]rune(cn))
			if qLen >= 3 && cLen >= 3 && (strings.Contains(qn, cn) || strings.Contains(cn, qn)) {
				if bestTitleScore < 60 {
					bestTitleScore = 60
				}
			}
		}
		if bestTitleScore == 100 {
			break
		}
	}
	score += bestTitleScore

	// 2. 年份匹配分
	if qYearStr := extractYearStr(q.Year); qYearStr != "" {
		if qY, errQ := strconv.Atoi(qYearStr); errQ == nil {
			matchedYear := false
			if mY, errM := strconv.Atoi(extractYearStr(m.Year)); errM == nil {
				d := qY - mY
				if d < 0 {
					d = -d
				}
				switch {
				case d == 0:
					score += 35
					matchedYear = true
				case d == 1:
					score += 15
					matchedYear = true
				case candType == domain.MediaTypeTV && q.Season > 1 && qY >= mY:
					score += 10
					matchedYear = true
				default:
					score -= 20
				}
			}
			if !matchedYear && candType == domain.MediaTypeTV {
				for _, ep := range res.Calendar {
					if extractYearStr(ep.AirDate) == qYearStr {
						score += 25
						break
					}
				}
			}
		}
	}

	// 3. 词法弱提示分（仅在标题/年份无法区分时兜底，绝不压过标题+年份证据）
	if candType == domain.MediaTypeTV {
		if q.Season > 0 {
			score += 12
		} else if q.Episode > 0 {
			score += 6
		}
	}
	if q.MediaType == candType {
		score += 5
	}
	return score
}

func (a *Aggregator) scrapeUncached(
	ctx context.Context,
	q ScrapeQuery,
	isRecognizeCache bool,
	recogKey string,
	detailKey string,
) (*ScrapeResult, error) {
	startAt := time.Now()
	isLite := q.RecognizeMode || q.Lightweight
	wantTMDBCalendar := q.IncludeCalendar || !q.RecognizeMode
	hasExplicitNonTMDBID := strings.TrimSpace(q.DoubanID) != "" || q.BangumiID > 0 || q.AniListID > 0 || strings.TrimSpace(q.TVDBID) != ""
	tmdbConfigured := a.tmdb != nil && a.tmdb.IsConfigured()
	queryLabel := scrapeQueryLabel(q)

	errs := make(map[string]string)
	var errMu sync.Mutex
	recordErr := func(src string, err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		errs[src] = err.Error()
		errMu.Unlock()
	}

	// 阶段 1：若缺少 TMDBID 但提供了 IMDBID / TVDBID，先利用 TMDB /find 完成外部 ID 互查
	if a.tmdb != nil && a.tmdb.IsConfigured() && q.TMDBID <= 0 {
		if strings.TrimSpace(q.IMDBID) != "" {
			if found, err := a.tmdb.FindByExternalID(ctx, q.IMDBID, "imdb_id"); err == nil && found != nil && found.TMDBID > 0 {
				q.TMDBID = found.TMDBID
				if q.MediaType == "" || q.MediaType == domain.MediaTypeUnknown {
					q.MediaType = found.Type
				}
			} else if err != nil {
				recordErr("tmdb_find_imdb", err)
			}
		}
		if q.TMDBID <= 0 && strings.TrimSpace(q.TVDBID) != "" {
			if found, err := a.tmdb.FindByExternalID(ctx, q.TVDBID, "tvdb_id"); err == nil && found != nil && found.TMDBID > 0 {
				q.TMDBID = found.TMDBID
				if q.MediaType == "" || q.MediaType == domain.MediaTypeUnknown {
					q.MediaType = found.Type
				}
			} else if err != nil {
				recordErr("tmdb_find_tvdb", err)
			}
		}
	}

	// 若显式给了 TMDBID 且 MediaType 未知或仅由词法推测（未在锚点显式指定 type），并行试探 movie + tv 择优（轻量模式）
	probedTMDB := false
	if a.tmdb != nil && a.tmdb.IsConfigured() && q.TMDBID > 0 && (q.MediaType == "" || q.MediaType == domain.MediaTypeUnknown || q.TypeFromLexicalHint) {
		var mvRes, tvRes *TMDBDetailResult
		var probeWG sync.WaitGroup
		probeWG.Add(2)
		go func() {
			defer probeWG.Done()
			if r, err := a.tmdb.getDetailWithOptions(domain.WithMetadataHookBypass(ctx), domain.MediaTypeMovie, q.TMDBID, 0, "", true, false, q.ForceRefresh); err == nil {
				mvRes = r
			}
		}()
		go func() {
			defer probeWG.Done()
			if r, err := a.tmdb.getDetailWithOptions(domain.WithMetadataHookBypass(ctx), domain.MediaTypeTV, q.TMDBID, q.Season, q.EpisodeGroup, true, false, q.ForceRefresh); err == nil {
				tvRes = r
			}
		}()
		probeWG.Wait()
		probedTMDB = mvRes != nil || tvRes != nil
		switch {
		case mvRes != nil && tvRes == nil:
			q.MediaType = domain.MediaTypeMovie
		case tvRes != nil && mvRes == nil:
			q.MediaType = domain.MediaTypeTV
		case mvRes != nil && tvRes != nil:
			mvScore := scoreTMDBProbeCandidate(q, mvRes, domain.MediaTypeMovie)
			tvScore := scoreTMDBProbeCandidate(q, tvRes, domain.MediaTypeTV)
			switch {
			case mvScore > tvScore:
				q.MediaType = domain.MediaTypeMovie
			case tvScore > mvScore:
				q.MediaType = domain.MediaTypeTV
			default:
				if q.MediaType != "" && q.MediaType != domain.MediaTypeUnknown {
					// 同分保持原有类型提示
				} else if q.Season > 0 {
					q.MediaType = domain.MediaTypeTV
				} else {
					q.MediaType = domain.MediaTypeMovie
				}
			}
		}
	}

	// 若未指定 ID 但有片名，使用多级智能识别匹配引擎（优先主源 TMDB，避免盲目三源并发拼盘污染！）
	if q.TMDBID <= 0 && strings.TrimSpace(q.DoubanID) == "" && strings.TrimSpace(q.TVDBID) == "" && q.BangumiID <= 0 && q.AniListID <= 0 {
		kw := firstNonEmpty(q.CNName, q.SubtitleCNName, q.Title, q.ENName, q.OriginalTitle)
		if kw == "" {
			return nil, errors.New("刮削查询至少需要提供 ID 或片名")
		}
		bangumiBridgeKW := ""
		if a.tmdb != nil && a.tmdb.IsConfigured() {
			best, bgmKW, err := a.resolveBestTMDBCandidateWithMeta(ctx, q)
			bangumiBridgeKW = bgmKW
			if err != nil {
				recordErr("tmdb_search", err)
			}
			if best != nil && best.TMDBID > 0 {
				q.TMDBID = best.TMDBID
				if q.MediaType == "" || q.MediaType == domain.MediaTypeUnknown || best.Type != domain.MediaTypeUnknown {
					q.MediaType = best.Type
				}
			}
		}
		// 仅当 TMDB 未命中或未配置时，才降级尝试 Douban / Bangumi 兜底（彻底杜绝欧美片被塞入无关 BangumiID 及豆瓣 5 路风暴）
		if q.TMDBID <= 0 && ctx.Err() == nil {
			var fallbackWG sync.WaitGroup
			var idMu sync.Mutex
			if a.douban != nil {
				fallbackWG.Add(1)
				go func() {
					defer fallbackWG.Done()
					items, err := a.douban.Search(ctx, kw, 5)
					if err != nil {
						recordErr("douban_search", err)
						return
					}
					if best := pickBestMatch(items, kw, q.Year); best != nil {
						idMu.Lock()
						q.DoubanID = best.DoubanID
						idMu.Unlock()
					}
				}()
			}
			alreadySearchedBGM := bangumiBridgeKW != "" && strings.EqualFold(strings.TrimSpace(kw), strings.TrimSpace(bangumiBridgeKW))
			if a.bangumi != nil && !alreadySearchedBGM && (!q.RecognizeMode || containsCJK(kw) || q.MediaType != domain.MediaTypeMovie) {
				fallbackWG.Add(1)
				go func() {
					defer fallbackWG.Done()
					items, err := a.bangumi.SearchSubjects(ctx, kw, []int{2}, 5, 0)
					if err != nil {
						recordErr("bangumi_search", err)
						return
					}
					if best := pickBestMatch(items, kw, q.Year); best != nil {
						idMu.Lock()
						q.BangumiID = best.BangumiID
						idMu.Unlock()
					}
				}()
			}
			fallbackWG.Wait()
		}
	}

	// 阶段 2：各来源并发拉取详情与单集播出日历
	bySource := make(map[string]*domain.MediaInfo)
	calendars := make(map[string][]EpisodeAirInfo)
	var tmdbCalPartialErr bool
	var dataMu sync.Mutex
	var fetchWG sync.WaitGroup

	if a.tmdb != nil && a.tmdb.IsConfigured() && q.TMDBID > 0 {
		fetchWG.Add(1)
		go func() {
			defer fetchWG.Done()
			season := q.Season
			if season <= 0 && q.IncludeCalendar && q.MediaType == domain.MediaTypeTV {
				season = 1
			}
			phase2Force := q.ForceRefresh && (!probedTMDB || !isLite)
			res, err := a.tmdb.getDetailWithOptions(domain.WithMetadataHookBypass(ctx), q.MediaType, q.TMDBID, season, q.EpisodeGroup, isLite, wantTMDBCalendar, phase2Force)
			if err != nil {
				recordErr(SourceTMDB, err)
				return
			}
			m := res.Media
			calFailed := res.PartialErrors["season_calendar"] != "" || res.PartialErrors["episode_group_detail"] != ""
			dataMu.Lock()
			bySource[SourceTMDB] = &m
			if len(res.Calendar) > 0 {
				calendars[SourceTMDB] = res.Calendar
			}
			if calFailed {
				tmdbCalPartialErr = true
			}
			dataMu.Unlock()
		}()
	}

	if a.douban != nil && strings.TrimSpace(q.DoubanID) != "" {
		fetchWG.Add(1)
		go func() {
			defer fetchWG.Done()
			info, err := a.douban.GetSubjectWithOptions(ctx, q.DoubanID, q.ForceRefresh)
			if err != nil {
				recordErr(SourceDouban, err)
				return
			}
			dataMu.Lock()
			bySource[SourceDouban] = info
			dataMu.Unlock()
		}()
	}

	if a.tvdb != nil && a.tvdb.IsConfigured() && strings.TrimSpace(q.TVDBID) != "" {
		fetchWG.Add(1)
		go func() {
			defer fetchWG.Done()
			info, err := a.tvdb.GetSeriesExtended(ctx, q.TVDBID)
			if err != nil {
				recordErr(SourceTVDB, err)
				return
			}
			var cal []EpisodeAirInfo
			if q.IncludeCalendar || q.Season > 0 {
				if c, cerr := a.tvdb.GetSeriesEpisodesCalendar(ctx, q.TVDBID, "default", 0); cerr == nil {
					cal = c
				} else {
					recordErr("tvdb_calendar", cerr)
				}
			}
			dataMu.Lock()
			bySource[SourceTVDB] = info
			if len(cal) > 0 {
				calendars[SourceTVDB] = cal
			}
			dataMu.Unlock()
		}()
	}

	if a.bangumi != nil && q.BangumiID > 0 {
		fetchWG.Add(1)
		go func() {
			defer fetchWG.Done()
			info, err := a.bangumi.GetSubject(ctx, q.BangumiID)
			if err != nil {
				recordErr(SourceBangumi, err)
				return
			}
			var cal []EpisodeAirInfo
			if q.IncludeCalendar || q.Season > 0 {
				if c, cerr := a.bangumi.GetEpisodesCalendar(ctx, q.BangumiID, 0, 100, 0); cerr == nil {
					cal = c
				} else {
					recordErr("bangumi_calendar", cerr)
				}
			}
			dataMu.Lock()
			bySource[SourceBangumi] = info
			if len(cal) > 0 {
				calendars[SourceBangumi] = cal
			}
			dataMu.Unlock()
		}()
	}

	if a.anilist != nil && q.AniListID > 0 {
		fetchWG.Add(1)
		go func() {
			defer fetchWG.Done()
			info, cal, err := a.anilist.GetMedia(ctx, q.AniListID)
			if err != nil {
				recordErr(SourceAniList, err)
				return
			}
			dataMu.Lock()
			bySource[SourceAniList] = info
			if len(cal) > 0 {
				calendars[SourceAniList] = cal
			}
			dataMu.Unlock()
		}()
	}
	fetchWG.Wait()

	// 若豆瓣/Bangumi/AniList 详情尚未命中 TMDB，触发反向互查补全海报/背景/译名与季集信息
	if bySource[SourceTMDB] == nil && a.tmdb != nil && a.tmdb.IsConfigured() {
		var discoveredIMDb, discoveredTVDB string
		var primary *domain.MediaInfo
		for _, srcName := range []string{SourceDouban, SourceBangumi, SourceAniList, SourceTVDB} {
			if info := bySource[srcName]; info != nil {
				if primary == nil {
					primary = info
				}
				if info.IMDBID != "" && discoveredIMDb == "" {
					discoveredIMDb = info.IMDBID
				}
				if info.TVDBID != "" && discoveredTVDB == "" {
					discoveredTVDB = info.TVDBID
				}
			}
		}
		var found *DiscoverItem
		if discoveredIMDb != "" {
			var findErr error
			found, findErr = a.tmdb.FindByExternalID(ctx, discoveredIMDb, "imdb_id")
			if findErr != nil && isTransientMetadataErrMsg(findErr.Error()) {
				recordErr("tmdb_enrich_imdb", findErr)
			}
		} else if discoveredTVDB != "" {
			var findErr error
			found, findErr = a.tmdb.FindByExternalID(ctx, discoveredTVDB, "tvdb_id")
			if findErr != nil && isTransientMetadataErrMsg(findErr.Error()) {
				recordErr("tmdb_enrich_tvdb", findErr)
			}
		}
		// 豆瓣 Rexxar 常缺 imdb 字段：回退按中文片名 + 原名 + 年份 + 类型做高置信度 TMDB 消歧联动
		if found == nil && primary != nil && (primary.Title != "" || primary.OriginalTitle != "" || primary.EnTitle != "") {
			linkQ := ScrapeQuery{
				Title:         primary.Title,
				CNName:        primary.Title,
				ENName:        primary.EnTitle,
				OriginalTitle: primary.OriginalTitle,
				Year:          primary.Year,
				MediaType:     primary.Type,
				RecognizeMode: q.RecognizeMode,
				SearchMode:    q.SearchMode,
				ForceRefresh:  q.ForceRefresh,
			}
			if linkQ.MediaType == "" || linkQ.MediaType == domain.MediaTypeUnknown {
				linkQ.MediaType = q.MediaType
			}
			if cand, cerr := a.resolveBestTMDBCandidate(ctx, linkQ); cerr == nil && cand != nil && cand.TMDBID > 0 {
				// 校验年份差防止同名不同年代老片误配
				wantY, _ := strconv.Atoi(extractYearStr(primary.Year))
				candY, _ := strconv.Atoi(extractYearStr(cand.Year))
				yearDiff := wantY - candY
				if yearDiff < 0 {
					yearDiff = -yearDiff
				}
				if wantY == 0 || candY == 0 || yearDiff <= 2 {
					found = cand
				}
			}
		}
		if found != nil && found.TMDBID > 0 {
			season := q.Season
			if season <= 0 && q.IncludeCalendar && found.Type == domain.MediaTypeTV {
				season = 1
			}
			if res, err := a.tmdb.getDetailWithOptions(domain.WithMetadataHookBypass(ctx), found.Type, found.TMDBID, season, q.EpisodeGroup, isLite, wantTMDBCalendar, q.ForceRefresh); err == nil {
				m := res.Media
				bySource[SourceTMDB] = &m
				if len(res.Calendar) > 0 {
					calendars[SourceTMDB] = res.Calendar
				}
				if res.PartialErrors["season_calendar"] != "" || res.PartialErrors["episode_group_detail"] != "" {
					tmdbCalPartialErr = true
				}
			} else if isTransientMetadataErrMsg(err.Error()) {
				recordErr("tmdb_enrich_detail", err)
			}
		}
	}

	if len(bySource) == 0 {
		// 仅当主源未遇瞬时故障且上下文未取消时写入 30m 负缓存（辅助源风控不影响主源空结果负缓存）
		if isRecognizeCache && a.recogCache != nil && shouldWriteRecognizeNegCache(a.tmdb != nil && a.tmdb.IsConfigured(), q, errs, ctx) {
			a.recogCache.set(recogKey, nil, recognizeNegCacheTTL)
		}
		if a.logger != nil && !errors.Is(ctx.Err(), context.Canceled) {
			if q.SearchMode && len(errs) == 0 {
				a.logger.DebugContext(ctx, fmt.Sprintf("搜索模式元数据未命中：%s", queryLabel),
					"query", queryLabel,
					"title", queryLabel,
					"year", q.Year,
					"tmdb_id", q.TMDBID,
					"search_mode", true,
					"reason", "not_found",
					"span_ms", time.Since(startAt).Milliseconds(),
				)
			} else {
				a.logger.WarnContext(ctx, fmt.Sprintf("元数据多源识别失败：%s", queryLabel),
					"query", queryLabel,
					"title", queryLabel,
					"year", q.Year,
					"tmdb_id", q.TMDBID,
					"failed", len(errs),
					"failed_sources", failedMetadataSources(errs),
					"reason", classifyMetadataErrors(errs),
					"span_ms", time.Since(startAt).Milliseconds(),
					"error", summarizeMetadataErrors(errs),
				)
			}
		}
		if len(errs) == 0 {
			return nil, ErrNoMetadataResult
		}
		return nil, fmt.Errorf("所有元数据来源均未返回结果: %v", errs)
	}

	// 阶段 3：按优先级合并 domain.MediaInfo 与集播出日历
	merged := &domain.MediaInfo{
		Extra: make(map[string]any),
	}
	var usedSources []string

	for _, src := range a.priority {
		info, ok := bySource[src]
		if !ok || info == nil {
			continue
		}
		usedSources = append(usedSources, src)
		mergeMediaInfo(merged, info)
	}
	// 兜底合并未在 priority 中的来源
	for src, info := range bySource {
		already := false
		for _, u := range usedSources {
			if u == src {
				already = true
				break
			}
		}
		if !already && info != nil {
			usedSources = append(usedSources, src)
			mergeMediaInfo(merged, info)
		}
	}
	if len(usedSources) > 0 {
		merged.Source = usedSources[0]
	}
	if isLite {
		pruneHeavyMediaExtra(merged.Extra)
	}

	mergedCalendar := mergeEpisodeCalendars(calendars, a.priority, q.Season)
	result := &ScrapeResult{
		Media:       merged,
		Calendar:    mergedCalendar,
		Seasons:     groupCalendarBySeason(mergedCalendar),
		SourcesUsed: usedSources,
	}
	sanitizeScrapeResult(result)
	if len(errs) > 0 {
		result.Errors = errs
	}
	if isRecognizeCache && a.recogCache != nil {
		if okWrite, skipReason := shouldWriteRecognizePosCacheForQuery(tmdbConfigured, hasExplicitNonTMDBID, q, merged, result.Seasons, errs, ctx); okWrite {
			a.recogCache.set(recogKey, cloneScrapeResult(result), recognizePosCacheTTL)
		} else if skipReason == "year_mismatch" && a.logger != nil {
			a.logger.WarnContext(ctx, fmt.Sprintf("元数据纯名识别年份偏差较大，已跳过写入 24h 正缓存：%s（请求年 %s / 命中年 %s）", merged.Title, extractYearStr(q.Year), extractYearStr(merged.Year)),
				"query", queryLabel,
				"title", merged.Title,
				"tmdb_id", merged.TMDBID,
				"query_year", extractYearStr(q.Year),
				"matched_year", extractYearStr(merged.Year),
			)
		}
	} else if !isRecognizeCache && a.detailCache != nil && len(errs) == 0 && !tmdbCalPartialErr {
		ttl := tmdbDetailCacheTTL
		if q.IncludeCalendar {
			ttl = tmdbCalendarCacheTTL
		}
		a.detailCache.set(detailKey, cloneScrapeResult(result), ttl)
	}
	if a.logger != nil && !errors.Is(ctx.Err(), context.Canceled) {
		elapsedMs := time.Since(startAt).Milliseconds()
		srcText := strings.Join(usedSources, ",")
		mediaID := primaryMediaID(merged)
		primaryFallback := tmdbConfigured && !hasExplicitNonTMDBID && q.TMDBID <= 0 && bySource[SourceTMDB] == nil
		switch {
		case len(errs) > 0:
			a.logger.WarnContext(ctx, fmt.Sprintf("元数据刮削部分来源异常已降级合并：%s（采用 %s）", merged.Title, srcText),
				"query", queryLabel,
				"title", merged.Title,
				"tmdb_id", merged.TMDBID,
				"media_id", mediaID,
				"sources", srcText,
				"failed", len(errs),
				"failed_sources", failedMetadataSources(errs),
				"fallback", primaryFallback,
				"reason", classifyMetadataErrors(errs),
				"span_ms", elapsedMs,
				"error", summarizeMetadataErrors(errs),
			)
		case primaryFallback:
			if q.SearchMode {
				a.logger.DebugContext(ctx, fmt.Sprintf("搜索模式元数据主源 TMDB 未命中，已回退次源：%s（采用 %s）", merged.Title, srcText),
					"query", queryLabel,
					"title", merged.Title,
					"media_id", mediaID,
					"sources", srcText,
					"fallback_from", SourceTMDB,
					"search_mode", true,
					"reason", "primary_miss_fallback",
					"span_ms", elapsedMs,
				)
			} else {
				a.logger.WarnContext(ctx, fmt.Sprintf("元数据主源 TMDB 未命中，已回退次源：%s（采用 %s）", merged.Title, srcText),
					"query", queryLabel,
					"title", merged.Title,
					"media_id", mediaID,
					"sources", srcText,
					"fallback_from", SourceTMDB,
					"reason", "primary_miss_fallback",
					"span_ms", elapsedMs,
				)
			}
		default:
			logKey := buildScrapeInfoLogKey(merged, srcText)
			if a.shouldLogScrapeInfo(logKey, time.Now()) {
				// INFO 仅留 metadata 板块，且同片+来源+媒体ID在 10 分钟窗口内节流去重，防止重复查询刷屏
				a.logger.InfoContext(ctx, fmt.Sprintf("元数据刮削完成：%s（%s）", merged.Title, srcText),
					"title", merged.Title,
					"tmdb_id", merged.TMDBID,
					"media_id", mediaID,
					"sources", srcText,
					"span_ms", elapsedMs,
				)
			} else {
				a.logger.DebugContext(ctx, fmt.Sprintf("元数据刮削完成（窗口内已去重）：%s（%s）", merged.Title, srcText),
					"title", merged.Title,
					"tmdb_id", merged.TMDBID,
					"media_id", mediaID,
					"sources", srcText,
					"throttled", true,
					"span_ms", elapsedMs,
				)
			}
		}
	}
	return result, nil
}

func mergeMediaInfo(dst, src *domain.MediaInfo) {
	if dst.Type == "" || dst.Type == domain.MediaTypeUnknown {
		dst.Type = src.Type
	}
	// 优先保留包含中文的译名
	if dst.Title == "" || (!containsCJK(dst.Title) && containsCJK(src.Title)) {
		dst.Title = src.Title
	}
	if dst.EnTitle == "" {
		dst.EnTitle = src.EnTitle
	}
	if dst.OriginalTitle == "" {
		dst.OriginalTitle = src.OriginalTitle
	}
	if dst.OriginalLanguage == "" {
		dst.OriginalLanguage = src.OriginalLanguage
	}
	if dst.Year == "" {
		dst.Year = src.Year
	}
	if dst.TMDBID == 0 && src.TMDBID > 0 {
		dst.TMDBID = src.TMDBID
	}
	if dst.IMDBID == "" && src.IMDBID != "" {
		dst.IMDBID = src.IMDBID
	}
	if dst.TVDBID == "" && src.TVDBID != "" {
		dst.TVDBID = src.TVDBID
	}
	if dst.DoubanID == "" && src.DoubanID != "" {
		dst.DoubanID = src.DoubanID
	}
	if dst.BangumiID == 0 && src.BangumiID > 0 {
		dst.BangumiID = src.BangumiID
	}
	if dst.Overview == "" || (!containsCJK(dst.Overview) && containsCJK(src.Overview)) {
		dst.Overview = src.Overview
	}
	if dst.PosterPath == "" {
		dst.PosterPath = src.PosterPath
	}
	if dst.BackdropPath == "" {
		dst.BackdropPath = src.BackdropPath
	}
	if dst.VoteAverage == 0 && src.VoteAverage > 0 {
		dst.VoteAverage = src.VoteAverage
	}
	if dst.VoteCount == 0 && src.VoteCount > 0 {
		dst.VoteCount = src.VoteCount
	}
	if len(dst.GenreIDs) == 0 && len(src.GenreIDs) > 0 {
		dst.GenreIDs = append([]int(nil), src.GenreIDs...)
	}
	if len(dst.OriginCountry) == 0 && len(src.OriginCountry) > 0 {
		dst.OriginCountry = append([]string(nil), src.OriginCountry...)
	}
	if dst.Season == nil && src.Season != nil {
		s := *src.Season
		dst.Season = &s
	}
	if dst.NumberOfSeasons == 0 && src.NumberOfSeasons > 0 {
		dst.NumberOfSeasons = src.NumberOfSeasons
	}
	if dst.NumberOfEpisodes == 0 && src.NumberOfEpisodes > 0 {
		dst.NumberOfEpisodes = src.NumberOfEpisodes
	}
	if len(dst.Seasons) == 0 && len(src.Seasons) > 0 {
		dst.Seasons = src.Seasons
	}
	if dst.EpisodeGroup == "" && src.EpisodeGroup != "" {
		dst.EpisodeGroup = src.EpisodeGroup
	}
	if len(src.Genres) > 0 {
		dst.Genres = dedupeStrings(append(dst.Genres, src.Genres...))
	}
	if dst.ReleaseDate == "" {
		dst.ReleaseDate = src.ReleaseDate
	}
	if dst.Runtime == 0 && src.Runtime > 0 {
		dst.Runtime = src.Runtime
	}
	for k, v := range src.Extra {
		existing, exists := dst.Extra[k]
		if !exists || isEmptyExtraValue(existing) {
			dst.Extra[k] = v
		}
	}
}

func isEmptyExtraValue(v any) bool {
	if v == nil {
		return true
	}
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x) == ""
	case []string:
		return len(x) == 0
	case []any:
		return len(x) == 0
	case []map[string]any:
		return len(x) == 0
	case []TMDBActor:
		return len(x) == 0
	case []DiscoverItem:
		return len(x) == 0
	}
	return false
}

func mergeEpisodeCalendars(calendars map[string][]EpisodeAirInfo, priority []string, seasonFilter int) []EpisodeAirInfo {
	type epKey struct {
		season  int
		episode int
	}
	byKey := make(map[epKey]EpisodeAirInfo)
	order := append([]string{}, priority...)
	for k := range calendars {
		found := false
		for _, p := range order {
			if p == k {
				found = true
				break
			}
		}
		if !found {
			order = append(order, k)
		}
	}

	for _, src := range order {
		for _, ep := range calendars[src] {
			if seasonFilter > 0 && ep.Season != seasonFilter {
				continue
			}
			key := epKey{season: ep.Season, episode: ep.Episode}
			cur, exists := byKey[key]
			if !exists {
				byKey[key] = ep
				continue
			}
			if cur.TMDBID == 0 && ep.TMDBID > 0 {
				cur.TMDBID = ep.TMDBID
			}
			if cur.AirDate == "" && ep.AirDate != "" {
				cur.AirDate = ep.AirDate
			}
			if cur.Name == "" || (!containsCJK(cur.Name) && containsCJK(ep.Name)) {
				cur.Name = ep.Name
			}
			if cur.Overview == "" && ep.Overview != "" {
				cur.Overview = ep.Overview
			}
			if cur.Runtime == 0 && ep.Runtime > 0 {
				cur.Runtime = ep.Runtime
			}
			if cur.StillPath == "" && ep.StillPath != "" {
				cur.StillPath = ep.StillPath
			}
			byKey[key] = cur
		}
	}

	out := make([]EpisodeAirInfo, 0, len(byKey))
	for _, ep := range byKey {
		out = append(out, ep)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Season != out[j].Season {
			return out[i].Season < out[j].Season
		}
		return out[i].Episode < out[j].Episode
	})
	return out
}

func groupCalendarBySeason(eps []EpisodeAirInfo) []SeasonAirCalendar {
	if len(eps) == 0 {
		return nil
	}
	bySeason := make(map[int][]EpisodeAirInfo)
	for _, ep := range eps {
		bySeason[ep.Season] = append(bySeason[ep.Season], ep)
	}
	seasons := make([]int, 0, len(bySeason))
	for s := range bySeason {
		seasons = append(seasons, s)
	}
	sort.Ints(seasons)
	out := make([]SeasonAirCalendar, 0, len(seasons))
	for _, s := range seasons {
		list := bySeason[s]
		airDate := ""
		if len(list) > 0 {
			airDate = list[0].AirDate
		}
		out = append(out, SeasonAirCalendar{
			Season:       s,
			AirDate:      airDate,
			EpisodeCount: len(list),
			Episodes:     list,
		})
	}
	return out
}

// Discover 面向 /discover 路由提供多源并发榜单发现聚合（任一来源失败自动降级不影响其他源）。
func (a *Aggregator) Discover(ctx context.Context, req DiscoverRequest) ([]DiscoverItem, error) {
	return a.aggregateLists(ctx, req, false)
}

// Recommend 面向 /recommend 路由提供多榜单推荐流聚合（融合 TMDB Trending、豆瓣热映/热门、Bangumi 每日放送、AniList 热门季番）。
func (a *Aggregator) Recommend(ctx context.Context, req DiscoverRequest) ([]DiscoverItem, error) {
	return a.aggregateLists(ctx, req, true)
}

const (
	discoverCacheMax = 256
	discoverCacheTTL = 5 * time.Minute
)

func buildDiscoverCacheKey(req DiscoverRequest, isRecommend bool, tmdbLang string) string {
	normSrcs := make([]string, 0, len(req.Sources))
	for _, s := range req.Sources {
		if t := strings.ToLower(strings.TrimSpace(s)); t != "" {
			normSrcs = append(normSrcs, t)
		}
	}
	return fmt.Sprintf("rec=%t|src=%s|mt=%s|cat=%s|sort=%s|genre=%s|net=%s|lang=%s|tags=%s|season=%s|yr=%d|yraw=%s|gte=%s|lte=%s|vg=%s|vc=%s|ch=%s|area=%s|kind=%s|style=%s|sver=%s|slang=%s|sst=%s|fin=%s|cr=%s|pay=%s|st=%d|scat=%s|nosd=%t|p=%d|l=%d|tl=%s",
		isRecommend,
		strings.Join(normSrcs, ","),
		req.MediaType,
		strings.ToLower(strings.TrimSpace(req.Category)),
		strings.TrimSpace(req.SortBy),
		strings.TrimSpace(req.Genre),
		strings.TrimSpace(req.Networks),
		strings.TrimSpace(req.Language),
		strings.TrimSpace(req.Tags),
		strings.ToUpper(strings.TrimSpace(req.AnimeSeason)),
		req.Year,
		strings.TrimSpace(req.YearRaw),
		strings.TrimSpace(req.DateGte),
		strings.TrimSpace(req.DateLte),
		strings.TrimSpace(req.VoteAvgGte),
		strings.TrimSpace(req.VoteCountGte),
		strings.TrimSpace(req.Channel),
		strings.TrimSpace(req.Area),
		strings.TrimSpace(req.Kind),
		strings.TrimSpace(req.StyleID),
		strings.TrimSpace(req.SeasonVersion),
		strings.TrimSpace(req.SpokenLanguage),
		strings.TrimSpace(req.SeasonStatus),
		strings.TrimSpace(req.IsFinish),
		strings.TrimSpace(req.Copyright),
		strings.TrimSpace(req.PayType),
		req.SubjectType,
		strings.TrimSpace(req.SubjectCat),
		req.ExcludeShortDrama,
		req.Page,
		req.Limit,
		tmdbLang,
	)
}

// ClearDiscoverCache 清空探索与推荐榜单缓存（供元数据域名/密钥/代理热重载时同步失效）。
func (a *Aggregator) ClearDiscoverCache() {
	if a == nil {
		return
	}
	a.discoverGen.Add(1)
	if a.discoverCache != nil {
		a.discoverCache.clear()
	}
	if a.backdropCache != nil {
		a.backdropCache.clear()
	}
}

func (a *Aggregator) aggregateLists(ctx context.Context, req DiscoverRequest, isRecommend bool) ([]DiscoverItem, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sources := req.Sources
	if len(sources) == 0 {
		sources = []string{SourceTMDB, SourceDouban, SourceBangumi, SourceAniList}
	}
	page := req.Page
	if page <= 0 {
		page = 1
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 20
	}
	mt := req.MediaType
	if mt == "" {
		mt = domain.MediaTypeUnknown
	}

	normReq := req
	normReq.Sources = sources
	normReq.Page = page
	normReq.Limit = limit
	normReq.MediaType = mt

	tmdbLang := ""
	if a.tmdb != nil {
		tmdbLang = a.tmdb.languageSnapshot()
	}
	cacheKey := buildDiscoverCacheKey(normReq, isRecommend, tmdbLang)
	startGen := a.discoverGen.Load()
	if a.discoverCache != nil {
		if cached, ok := a.discoverCache.get(cacheKey); ok && len(cached) > 0 {
			out := cloneDiscoverItems(cached)
			sanitizeDiscoverItemsInPlace(out)
			return out, nil
		}
	}

	fetchFn := func(callCtx context.Context) ([]DiscoverItem, error) {
		res, hadPartialErr, err := a.aggregateListsUncached(callCtx, normReq, isRecommend)
		sanitizeDiscoverItemsInPlace(res)
		// 仅在全部源无报错、结果非空且期间未发生缓存失效/配置重载时入缓存，避免降级或过期结果滞留 5 分钟
		if err == nil && !hadPartialErr && len(res) > 0 && a.discoverCache != nil && a.discoverGen.Load() == startGen {
			a.discoverCache.set(cacheKey, cloneDiscoverItems(res), discoverCacheTTL)
		}
		return res, err
	}
	if a.discoverSF != nil {
		sfKey := fmt.Sprintf("%d\x00%s", startGen, cacheKey)
		res, err := a.discoverSF.Do(ctx, sfKey, fetchFn)
		if err != nil {
			return nil, err
		}
		out := cloneDiscoverItems(res)
		sanitizeDiscoverItemsInPlace(out)
		return out, nil
	}
	return fetchFn(ctx)
}

func (a *Aggregator) aggregateListsUncached(ctx context.Context, req DiscoverRequest, isRecommend bool) ([]DiscoverItem, bool, error) {
	sources := req.Sources
	page := req.Page
	limit := req.Limit
	mt := req.MediaType

	resultsBySource := make([][]DiscoverItem, len(sources))
	errCount := 0
	var mu sync.Mutex
	var lastErr error
	var wg sync.WaitGroup

	for idx, rawSrc := range sources {
		src := strings.ToLower(strings.TrimSpace(rawSrc))
		wg.Add(1)
		go func(i int, source string) {
			defer wg.Done()
			var items []DiscoverItem
			var err error

			switch source {
			case SourceTMDB:
				if a.tmdb == nil || !a.tmdb.IsConfigured() {
					return
				}
				switch strings.ToLower(strings.TrimSpace(req.Category)) {
				case "trending":
					items, err = a.tmdb.Trending(ctx, mt, "week", page)
				case "top_rated":
					target := mt
					if target == domain.MediaTypeUnknown {
						target = domain.MediaTypeMovie
					}
					items, err = a.tmdb.TopRated(ctx, target, page)
				case "popular":
					target := mt
					if target == domain.MediaTypeUnknown {
						target = domain.MediaTypeMovie
					}
					items, err = a.tmdb.Popular(ctx, target, page)
				default:
					if isRecommend {
						items, err = a.tmdb.Trending(ctx, mt, "week", page)
					} else {
						target := mt
						if target == domain.MediaTypeUnknown {
							target = domain.MediaTypeMovie
						}
						params := map[string]string{"page": strconv.Itoa(page)}
						if req.Year > 0 {
							if target == domain.MediaTypeMovie {
								params["primary_release_year"] = strconv.Itoa(req.Year)
							} else {
								params["first_air_date_year"] = strconv.Itoa(req.Year)
							}
						}
						if req.DateGte != "" {
							if target == domain.MediaTypeMovie {
								params["primary_release_date.gte"] = req.DateGte
							} else {
								params["first_air_date.gte"] = req.DateGte
							}
						}
						if req.DateLte != "" {
							if target == domain.MediaTypeMovie {
								params["primary_release_date.lte"] = req.DateLte
							} else {
								params["first_air_date.lte"] = req.DateLte
							}
						}
						if req.SortBy != "" {
							sortVal := req.SortBy
							// 剧集自动将电影专属排序字段 primary_release_date 映射为 first_air_date
							if target == domain.MediaTypeTV && strings.HasPrefix(sortVal, "primary_release_date.") {
								sortVal = strings.Replace(sortVal, "primary_release_date.", "first_air_date.", 1)
							}
							params["sort_by"] = sortVal
						}
						if req.Genre != "" {
							params["with_genres"] = req.Genre
						}
						if req.Networks != "" {
							params["with_networks"] = req.Networks
						}
						if req.Language != "" {
							params["with_original_language"] = req.Language
						}
						if req.VoteAvgGte != "" {
							params["vote_average.gte"] = req.VoteAvgGte
						}
						if req.VoteCountGte != "" {
							params["vote_count.gte"] = req.VoteCountGte
						}
						items, err = a.tmdb.Discover(ctx, target, params)
					}
				}

			case SourceDouban:
				if a.douban == nil {
					return
				}
				chart := strings.ToLower(strings.TrimSpace(req.Category))
				if chart == "latest" || chart == "discover" || (!isRecommend && (chart == "" || chart == "popular" || req.Tags != "" || req.SortBy != "")) {
					sortVal := strings.TrimSpace(req.SortBy)
					if sortVal == "" && chart == "latest" {
						// 对齐老版 RecommendChain.douban_movies / douban_tvs 默认按最新上映/首播时间排序
						sortVal = "R"
					}
					items, err = a.douban.Discover(ctx, mt, sortVal, req.Tags, (page-1)*limit, limit)
				} else {
					switch chart {
					case "":
						if mt == domain.MediaTypeTV {
							chart = "tv_hot"
						} else {
							chart = "movie_showing"
						}
					case "top_rated":
						chart = "movie_top250"
					case "popular":
						if mt == domain.MediaTypeTV {
							chart = "tv_hot"
						} else {
							chart = "movie_hot"
						}
					}
					items, err = a.douban.GetChart(ctx, chart, (page-1)*limit, limit)
				}

			case SourceBangumi:
				if a.bangumi == nil {
					return
				}
				if strings.EqualFold(strings.TrimSpace(req.Category), "discover") {
					items, err = a.bangumi.BrowseSubjects(
						ctx,
						req.SubjectType,
						req.SubjectCat,
						req.SortBy,
						req.Year,
						limit,
						(page-1)*limit,
					)
				} else {
					days, derr := a.bangumi.GetDailyCalendar(ctx)
					err = derr
					if derr == nil {
						for _, d := range days {
							items = append(items, d.Items...)
						}
					}
				}

			case SourceAniList:
				if a.anilist == nil {
					return
				}
				sortBy := req.SortBy
				if sortBy == "" && isRecommend {
					sortBy = "TRENDING_DESC"
				}
				items, err = a.anilist.GetSeasonChart(ctx, req.AnimeSeason, req.Year, sortBy, page, limit)

			case SourceBilibili:
				if a.streaming == nil {
					return
				}
				items, err = a.streaming.DiscoverBilibili(ctx, req)

			case SourceTencentVideo:
				if a.streaming == nil {
					return
				}
				items, err = a.streaming.DiscoverTencentVideo(ctx, req)

			case SourceMangguo:
				if a.streaming == nil {
					return
				}
				items, err = a.streaming.DiscoverMangguo(ctx, req)
			}

			mu.Lock()
			if err != nil {
				errCount++
				lastErr = err
			} else {
				resultsBySource[i] = items
			}
			mu.Unlock()
			if err != nil && a.logger != nil && !errors.Is(ctx.Err(), context.Canceled) && !errors.Is(err, context.Canceled) {
				a.logger.WarnContext(ctx, fmt.Sprintf("元数据榜单源[%s]拉取失败，已降级跳过", source),
					"site", source,
					"category", req.Category,
					"reason", classifyMetadataError(err),
					"error", err.Error(),
				)
			}
		}(idx, src)
	}
	wg.Wait()

	// 交错合并多源结果并按多键集合（各 provider ID + 规范化 type|title|year / 原名）跨源去重与元数据补全
	seenIdx := make(map[string]int)
	var merged []DiscoverItem
	maxLen := 0
	for _, list := range resultsBySource {
		if len(list) > maxLen {
			maxLen = len(list)
		}
	}
	for pos := 0; pos < maxLen; pos++ {
		for _, list := range resultsBySource {
			if pos >= len(list) {
				continue
			}
			it := list[pos]
			if mt != domain.MediaTypeUnknown && it.Type != domain.MediaTypeUnknown && it.Type != mt {
				continue
			}
			keys := discoverDedupeKeys(it)
			existingIdx := -1
			for _, k := range keys {
				if idx, ok := seenIdx[k]; ok {
					existingIdx = idx
					break
				}
			}
			if existingIdx >= 0 {
				mergeDiscoverItem(&merged[existingIdx], it)
				for _, k := range keys {
					seenIdx[k] = existingIdx
				}
				for _, k := range discoverDedupeKeys(merged[existingIdx]) {
					seenIdx[k] = existingIdx
				}
				continue
			}
			if len(merged) >= limit {
				continue
			}
			newIdx := len(merged)
			merged = append(merged, it)
			for _, k := range keys {
				seenIdx[k] = newIdx
			}
		}
	}
	if len(merged) == 0 && lastErr != nil && errCount > 0 {
		return nil, true, lastErr
	}
	return merged, errCount > 0, nil
}

// ResolveStreamingItem 查询内置流媒体探索条目缓存，未命中时回查 B 站/腾讯视频单条详情接口。
func (a *Aggregator) ResolveStreamingItem(ctx context.Context, source, mediaID string) (StreamingCachedItem, bool) {
	if a == nil || a.streaming == nil {
		return StreamingCachedItem{}, false
	}
	return a.streaming.ResolveItem(ctx, source, mediaID)
}

func discoverDedupeKey(it DiscoverItem) string {
	if it.TMDBID > 0 {
		return fmt.Sprintf("tmdb:%s:%d", it.Type, it.TMDBID)
	}
	if it.DoubanID != "" {
		return "douban:" + it.DoubanID
	}
	if it.BangumiID > 0 {
		return fmt.Sprintf("bgm:%d", it.BangumiID)
	}
	if it.MediaID != "" && it.Source != "" {
		return fmt.Sprintf("%s:%s", it.Source, it.MediaID)
	}
	if it.AniListID > 0 {
		return fmt.Sprintf("anilist:%d", it.AniListID)
	}
	return strings.ToLower(strings.TrimSpace(it.Title)) + "|" + it.Year
}

func normalizeDiscoverTitleKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// discoverDedupeKeys 为单条发现候选生成多键集合（各 provider ID + 规范化 type|title|year / 原名），
// 仅当 mediaType、标题与年份三者均非空时才生成标题+年份跨源匹配键，防止无年份或跨类型误合并。
func discoverDedupeKeys(it DiscoverItem) []string {
	keys := make([]string, 0, 6)
	added := make(map[string]struct{}, 6)
	addKey := func(k string) {
		if k == "" {
			return
		}
		if _, dup := added[k]; dup {
			return
		}
		added[k] = struct{}{}
		keys = append(keys, k)
	}

	if it.TMDBID > 0 {
		addKey(fmt.Sprintf("tmdb:%s:%d", it.Type, it.TMDBID))
	}
	if id := strings.ToLower(strings.TrimSpace(it.IMDBID)); id != "" {
		addKey("imdb:" + id)
	}
	if id := strings.TrimSpace(it.TVDBID); id != "" {
		addKey("tvdb:" + id)
	}
	if id := strings.TrimSpace(it.DoubanID); id != "" {
		addKey("douban:" + id)
	}
	if it.BangumiID > 0 {
		addKey(fmt.Sprintf("bgm:%d", it.BangumiID))
	}
	if it.AniListID > 0 {
		addKey(fmt.Sprintf("anilist:%d", it.AniListID))
	}
	if id := strings.TrimSpace(it.MediaID); id != "" && strings.TrimSpace(it.Source) != "" {
		addKey(fmt.Sprintf("%s:%s", strings.ToLower(strings.TrimSpace(it.Source)), id))
	}

	year := extractYearStr(firstNonEmpty(it.Year, it.ReleaseDate))
	if it.Type != "" && it.Type != domain.MediaTypeUnknown && year != "" {
		addTitleKey := func(t string) {
			norm := normalizeDiscoverTitleKey(t)
			if norm == "" {
				return
			}
			addKey(fmt.Sprintf("ty:%s|%s|%s", it.Type, norm, year))
		}
		addTitleKey(it.Title)
		addTitleKey(it.OriginalTitle)
		addTitleKey(it.EnTitle)
		for _, alt := range it.AltTitles {
			addTitleKey(alt)
		}
	}

	if len(keys) == 0 {
		addKey(discoverDedupeKey(it))
	}
	return keys
}

// mergeDiscoverItem 合并跨源命中的同一影视条目，优先保留 TMDB 主数据并补全 DoubanID 等跨源字段。
func mergeDiscoverItem(dst *DiscoverItem, src DiscoverItem) {
	if dst == nil {
		return
	}
	// 若后到条目来自 TMDB 而先入条目非 TMDB，以 TMDB 为主数据并将原条目字段作为补充合并
	if dst.Source != SourceTMDB && (src.Source == SourceTMDB || (dst.TMDBID == 0 && src.TMDBID > 0)) {
		prev := *dst
		*dst = src
		src = prev
	}

	if dst.TMDBID == 0 && src.TMDBID > 0 {
		dst.TMDBID = src.TMDBID
	}
	if dst.IMDBID == "" && src.IMDBID != "" {
		dst.IMDBID = src.IMDBID
	}
	if dst.TVDBID == "" && src.TVDBID != "" {
		dst.TVDBID = src.TVDBID
	}
	if dst.DoubanID == "" && src.DoubanID != "" {
		dst.DoubanID = src.DoubanID
	}
	if dst.BangumiID == 0 && src.BangumiID > 0 {
		dst.BangumiID = src.BangumiID
	}
	if dst.AniListID == 0 && src.AniListID > 0 {
		dst.AniListID = src.AniListID
	}
	if dst.MediaID == "" && src.MediaID != "" {
		dst.MediaID = src.MediaID
		if dst.MediaIDPrefix == "" {
			dst.MediaIDPrefix = src.MediaIDPrefix
		}
	}
	if dst.Title == "" && src.Title != "" {
		dst.Title = src.Title
	}
	if dst.OriginalTitle == "" && src.OriginalTitle != "" {
		dst.OriginalTitle = src.OriginalTitle
	}
	if dst.EnTitle == "" && src.EnTitle != "" {
		dst.EnTitle = src.EnTitle
	}
	if len(src.AltTitles) > 0 || (src.Title != "" && !strings.EqualFold(src.Title, dst.Title)) {
		seenAlt := make(map[string]struct{}, len(dst.AltTitles)+len(src.AltTitles)+1)
		for _, a := range dst.AltTitles {
			seenAlt[normalizeDiscoverTitleKey(a)] = struct{}{}
		}
		dstNorm := normalizeDiscoverTitleKey(dst.Title)
		appendAlt := func(t string) {
			t = strings.TrimSpace(t)
			k := normalizeDiscoverTitleKey(t)
			if k == "" || k == dstNorm {
				return
			}
			if _, ok := seenAlt[k]; ok {
				return
			}
			seenAlt[k] = struct{}{}
			dst.AltTitles = append(dst.AltTitles, t)
		}
		appendAlt(src.Title)
		appendAlt(src.OriginalTitle)
		appendAlt(src.EnTitle)
		for _, a := range src.AltTitles {
			appendAlt(a)
		}
	}
	if dst.Year == "" && src.Year != "" {
		dst.Year = src.Year
	}
	if dst.ReleaseDate == "" && src.ReleaseDate != "" {
		dst.ReleaseDate = src.ReleaseDate
	}
	if dst.PosterPath == "" && src.PosterPath != "" {
		dst.PosterPath = src.PosterPath
	}
	if dst.BackdropPath == "" && src.BackdropPath != "" {
		dst.BackdropPath = src.BackdropPath
	}
	if dst.Overview == "" && src.Overview != "" {
		dst.Overview = src.Overview
	}
	if dst.VoteAverage == 0 && src.VoteAverage > 0 {
		dst.VoteAverage = src.VoteAverage
	}
	if dst.VoteCount == 0 && src.VoteCount > 0 {
		dst.VoteCount = src.VoteCount
	}
	if len(dst.Genres) == 0 && len(src.Genres) > 0 {
		dst.Genres = append([]string(nil), src.Genres...)
	}
	if len(dst.GenreIDs) == 0 && len(src.GenreIDs) > 0 {
		dst.GenreIDs = append([]int(nil), src.GenreIDs...)
	}
	if len(dst.Actors) == 0 && len(src.Actors) > 0 {
		dst.Actors = append([]map[string]string(nil), src.Actors...)
	}
	if dst.DetailLink == "" && src.DetailLink != "" {
		dst.DetailLink = src.DetailLink
	}
	if dst.CategoryLabel == "" && src.CategoryLabel != "" {
		dst.CategoryLabel = src.CategoryLabel
	}
	if dst.Season == 0 && src.Season > 0 {
		dst.Season = src.Season
	}
}

func classifyMetadataError(err error) string {
	if err == nil {
		return ""
	}
	low := strings.ToLower(err.Error())
	switch {
	case strings.Contains(low, "429") || strings.Contains(low, "rate") || strings.Contains(low, "too many"):
		return "rate_limited"
	case strings.Contains(low, "timeout") || strings.Contains(low, "deadline"):
		return "timeout"
	case strings.Contains(low, "401") || strings.Contains(low, "403"):
		return "auth_or_blocked"
	default:
		return "source_error"
	}
}

func classifyMetadataErrors(errs map[string]string) string {
	if len(errs) == 0 {
		return "not_found"
	}
	hasTimeout := false
	hasAuth := false
	for _, msg := range errs {
		low := strings.ToLower(msg)
		if strings.Contains(low, "429") || strings.Contains(low, "rate") || strings.Contains(low, "too many") {
			return "rate_limited"
		}
		if strings.Contains(low, "timeout") || strings.Contains(low, "deadline") {
			hasTimeout = true
		}
		if strings.Contains(low, "401") || strings.Contains(low, "403") {
			hasAuth = true
		}
	}
	if hasTimeout {
		return "timeout"
	}
	if hasAuth {
		return "auth_or_blocked"
	}
	return "degraded_or_failed"
}

func failedMetadataSources(errs map[string]string) string {
	if len(errs) == 0 {
		return ""
	}
	keys := make([]string, 0, len(errs))
	for k := range errs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

func scrapeQueryLabel(q ScrapeQuery) string {
	if s := firstNonEmpty(q.CNName, q.Title, q.ENName, q.OriginalTitle, q.SubtitleCNName); s != "" {
		return s
	}
	switch {
	case q.TMDBID > 0:
		return fmt.Sprintf("tmdb:%d", q.TMDBID)
	case strings.TrimSpace(q.DoubanID) != "":
		return "douban:" + strings.TrimSpace(q.DoubanID)
	case strings.TrimSpace(q.IMDBID) != "":
		return strings.TrimSpace(q.IMDBID)
	case strings.TrimSpace(q.TVDBID) != "":
		return "tvdb:" + strings.TrimSpace(q.TVDBID)
	case q.BangumiID > 0:
		return fmt.Sprintf("bangumi:%d", q.BangumiID)
	case q.AniListID > 0:
		return fmt.Sprintf("anilist:%d", q.AniListID)
	default:
		return "unknown"
	}
}

func primaryMediaID(m *domain.MediaInfo) string {
	if m == nil {
		return ""
	}
	switch {
	case m.TMDBID > 0:
		return fmt.Sprintf("tmdb:%d", m.TMDBID)
	case strings.TrimSpace(m.DoubanID) != "":
		return "douban:" + strings.TrimSpace(m.DoubanID)
	case strings.TrimSpace(m.TVDBID) != "":
		return "tvdb:" + strings.TrimSpace(m.TVDBID)
	case m.BangumiID > 0:
		return fmt.Sprintf("bangumi:%d", m.BangumiID)
	case strings.TrimSpace(m.IMDBID) != "":
		return "imdb:" + strings.TrimSpace(m.IMDBID)
	default:
		return ""
	}
}

func buildScrapeInfoLogKey(m *domain.MediaInfo, srcText string) string {
	if m == nil {
		return ""
	}
	titleKey := normTitleKey(m.Title)
	mediaID := primaryMediaID(m)
	if titleKey == "" && mediaID == "" {
		return ""
	}
	return titleKey + "|" + strings.ToLower(strings.TrimSpace(srcText)) + "|" + mediaID
}

func (a *Aggregator) shouldLogScrapeInfo(key string, now time.Time) bool {
	if a == nil || key == "" {
		return true
	}
	window := a.infoLogWindow
	if window <= 0 {
		window = scrapeInfoLogThrottleWindow
	}
	a.infoLogMu.Lock()
	defer a.infoLogMu.Unlock()
	if a.infoLogRecent == nil {
		a.infoLogRecent = make(map[string]time.Time)
	}
	if last, ok := a.infoLogRecent[key]; ok && now.Sub(last) < window {
		return false
	}
	if len(a.infoLogRecent) >= scrapeInfoLogMaxEntries {
		for k, ts := range a.infoLogRecent {
			if now.Sub(ts) >= window {
				delete(a.infoLogRecent, k)
			}
		}
		if len(a.infoLogRecent) >= scrapeInfoLogMaxEntries {
			clear(a.infoLogRecent)
		}
	}
	a.infoLogRecent[key] = now
	return true
}

func (a *Aggregator) clearScrapeInfoLogThrottle() {
	if a == nil {
		return
	}
	a.infoLogMu.Lock()
	if a.infoLogRecent != nil {
		clear(a.infoLogRecent)
	}
	a.infoLogMu.Unlock()
}

func summarizeMetadataErrors(errs map[string]string) string {
	if len(errs) == 0 {
		return "no_match"
	}
	keys := make([]string, 0, len(errs))
	for k := range errs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+": "+errs[k])
	}
	return strings.Join(parts, "; ")
}

func pickBestMatch(items []DiscoverItem, keyword, year string) *DiscoverItem {
	if len(items) == 0 {
		return nil
	}
	wantKey := normTitleKey(keyword)
	if wantKey == "" {
		return nil
	}
	wantYear, _ := strconv.Atoi(extractYearStr(year))
	var best *DiscoverItem
	bestScore := -1e9
	bestTitleScore := 0.0
	for _, it := range items {
		sc, ts := scoreDiscoverCandidate(it, []string{wantKey}, nil, wantYear, domain.MediaTypeUnknown, 0, 0)
		if best == nil || sc > bestScore {
			cp := it
			best = &cp
			bestScore = sc
			bestTitleScore = ts
		}
	}
	if best == nil || bestTitleScore < 5 {
		return nil
	}
	return best
}

var (
	// ErrUnsupportedSearchSource 表示调用方传入了不在白名单内的元数据搜索源。
	ErrUnsupportedSearchSource = errors.New("不支持的元数据搜索数据源")
	// ErrPersonProviderUnsupported 表示指定数据源暂不支持人物详情/作品查询（禁止冒充 TMDB 数据）。
	ErrPersonProviderUnsupported = errors.New("该数据源暂不支持人物详情查询")
)

// IsValidSearchSource 校验媒体搜索 source 参数白名单。
func IsValidSearchSource(source string) bool {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "", "tmdb", "themoviedb", "douban", "bangumi", "anilist":
		return true
	default:
		return false
	}
}

// SearchBySource 按指定元数据来源（themoviedb / tmdb / douban / bangumi / anilist）执行影视词条搜索，
// 供旧版复刻的顶栏媒体搜索与 /browse/media/search 多源切页使用；未知来源直接返回 ErrUnsupportedSearchSource。
func (a *Aggregator) SearchBySource(ctx context.Context, source, keyword string, mtype domain.MediaType, page int) ([]domain.MediaInfo, error) {
	srcLabel := strings.ToLower(strings.TrimSpace(source))
	if !IsValidSearchSource(srcLabel) {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedSearchSource, source)
	}
	kw := strings.TrimSpace(keyword)
	if kw == "" {
		return []domain.MediaInfo{}, nil
	}
	if page <= 0 {
		page = 1
	}
	startAt := time.Now()
	var (
		items []DiscoverItem
		err   error
	)
	switch srcLabel {
	case "douban":
		if a.douban != nil {
			items, err = a.douban.Search(ctx, kw, 20)
		}
	case "bangumi":
		if a.bangumi != nil {
			items, err = a.bangumi.SearchSubjects(ctx, kw, nil, 20, (page-1)*20)
		}
	case "anilist":
		if a.anilist != nil {
			items, err = a.anilist.SearchAnime(ctx, kw, page, 20)
		}
	case "tmdb", "themoviedb":
		srcLabel = SourceTMDB
		if a.tmdb == nil || !a.tmdb.IsConfigured() {
			err = errors.New("TMDB 未配置")
		} else {
			items, err = a.tmdb.Search(ctx, kw, mtype, "", page)
		}
	case "":
		if a.tmdb != nil && a.tmdb.IsConfigured() {
			srcLabel = SourceTMDB
			items, err = a.tmdb.Search(ctx, kw, mtype, "", page)
		} else if a.douban != nil {
			srcLabel = SourceDouban
			items, err = a.douban.Search(ctx, kw, 20)
		}
	}
	if err != nil {
		if a.logger != nil && !errors.Is(ctx.Err(), context.Canceled) && !errors.Is(err, context.Canceled) {
			a.logger.WarnContext(ctx, fmt.Sprintf("元数据搜索失败[%s]：%s", srcLabel, kw),
				"source", srcLabel,
				"query", kw,
				"media_type", string(mtype),
				"page", page,
				"reason", classifyMetadataError(err),
				"span_ms", time.Since(startAt).Milliseconds(),
				"error", err.Error(),
			)
		}
		return nil, err
	}
	out := make([]domain.MediaInfo, 0, len(items))
	for _, it := range items {
		mi := it.ToMediaInfo()
		if mtype != "" && mtype != domain.MediaTypeUnknown && mi.Type != "" && mi.Type != domain.MediaTypeUnknown && mi.Type != mtype {
			continue
		}
		out = append(out, mi)
	}
	return out, nil
}

// GetPersonDetail 获取指定人物的档案详情（TMDB）。
func (a *Aggregator) GetPersonDetail(ctx context.Context, personID int) (*TMDBPersonDetail, error) {
	return a.GetPersonDetailByProvider(ctx, SourceTMDB, personID)
}

// GetPersonDetailByProvider 按数据源严格区分人物详情查询；非 TMDB 源绝不回退或冒充 TMDB 数据。
func (a *Aggregator) GetPersonDetailByProvider(ctx context.Context, provider string, personID int) (*TMDBPersonDetail, error) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "media", SourceTMDB, "themoviedb":
		if a.tmdb == nil || !a.tmdb.IsConfigured() {
			return nil, errors.New("TMDB 未配置")
		}
		return a.tmdb.GetPersonDetail(ctx, personID)
	default:
		return nil, fmt.Errorf("%w: %s", ErrPersonProviderUnsupported, provider)
	}
}

// GetPersonCredits 获取指定人物的参演/执导作品列表（TMDB）。
func (a *Aggregator) GetPersonCredits(ctx context.Context, personID int) ([]DiscoverItem, error) {
	return a.GetPersonCreditsByProvider(ctx, SourceTMDB, personID)
}

// GetPersonCreditsByProvider 按数据源严格区分人物参演/执导作品查询；非 TMDB 源绝不冒充 TMDB 数据。
func (a *Aggregator) GetPersonCreditsByProvider(ctx context.Context, provider string, personID int) ([]DiscoverItem, error) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "media", SourceTMDB, "themoviedb":
		if a.tmdb == nil || !a.tmdb.IsConfigured() {
			return nil, errors.New("TMDB 未配置")
		}
		return a.tmdb.GetPersonCredits(ctx, personID)
	default:
		return nil, fmt.Errorf("%w: %s", ErrPersonProviderUnsupported, provider)
	}
}

// GetMediaCredits 获取影视条目的结构化演职员列表。
func (a *Aggregator) GetMediaCredits(ctx context.Context, mediaType domain.MediaType, tmdbID int) ([]TMDBActor, error) {
	if a.tmdb == nil || !a.tmdb.IsConfigured() {
		return nil, errors.New("TMDB 未配置")
	}
	return a.tmdb.GetCredits(ctx, mediaType, tmdbID)
}

// GetMediaRecommend 获取影视条目的相关推荐列表。
func (a *Aggregator) GetMediaRecommend(ctx context.Context, mediaType domain.MediaType, tmdbID int, page int) ([]DiscoverItem, error) {
	if a.tmdb == nil || !a.tmdb.IsConfigured() {
		return nil, errors.New("TMDB 未配置")
	}
	return a.tmdb.GetRecommendations(ctx, mediaType, tmdbID, page)
}

// GetMediaSimilar 获取影视条目的相似作品列表。
func (a *Aggregator) GetMediaSimilar(ctx context.Context, mediaType domain.MediaType, tmdbID int, page int) ([]DiscoverItem, error) {
	if a.tmdb == nil || !a.tmdb.IsConfigured() {
		return nil, errors.New("TMDB 未配置")
	}
	return a.tmdb.GetSimilar(ctx, mediaType, tmdbID, page)
}

// SearchPersons 检索 TMDB 人物列表。
func (a *Aggregator) SearchPersons(ctx context.Context, keyword string, page int) ([]TMDBPersonDetail, error) {
	if a.tmdb == nil || !a.tmdb.IsConfigured() {
		return []TMDBPersonDetail{}, nil
	}
	return a.tmdb.SearchPersons(ctx, keyword, page)
}

// SearchCollections 检索 TMDB 电影合集列表。
func (a *Aggregator) SearchCollections(ctx context.Context, keyword string, page int) ([]DiscoverItem, error) {
	if a.tmdb == nil || !a.tmdb.IsConfigured() {
		return []DiscoverItem{}, nil
	}
	return a.tmdb.SearchCollections(ctx, keyword, page)
}
