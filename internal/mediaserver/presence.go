package mediaserver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var (
	episodeVariantMatcher atomic.Pointer[func(string) bool]

	rePresenceSEAnchor     = regexp.MustCompile(`(?i)(?:^|[\s.\-_\[【(（])S\d{1,4}[\s._\-]?EP?\d{1,4}(?:[\s._\-]*E?\d{1,4})*`)
	rePresenceAtSubGroup   = regexp.MustCompile(`(?:[^\s.\-\[\]()【】（）/\\@]+@)+[^\s.\-\[\]()【】（）/\\@]+`)
	rePresenceBracketTag   = regexp.MustCompile(`\[([^\[\]/\\]{1,32})\]`)
	rePresenceENHighConf   = regexp.MustCompile(`(?i)(?:^|[\s.\-_\[【(（])(?:Extra[\s._\-]+Version|Plus[\s._\-]+Version|Pure[\s._\-]+Version|Advanced[\s._\-]+Bonus[\s._\-]+Scene|Viewing[\s._\-]+Room|Backstage[\s._\-]+Tour|First[\s._\-]+Look|Side[\s._\-]+Story|Behind[\s._\-]+the[\s._\-]+Scenes|Making[\s._\-]+Of|Bonus[\s._\-]+Disc|Warm[\s._\-]?Up|Immersive|Gathering|Preview|Benefit|Bonus|Extra|Uncut|Plus|Pure|Vlog|Backstage|Fancam|Special|Pilot|Egg|Eggs|Compilation|Highlights|Highlight|Planning|Essence|Opening|Peek|Podcast|Documentary|Handpick|VIP|SVIP)\d{0,2}(?:$|[\s.\-_\]】)）])`)
	rePresencePlusFalsePre = regexp.MustCompile(`(?i)(?:HDR10|Digital|Disney|Apple[\s._\-]?TV|Paramount|Discovery|AMC|MGM|ESPN|MAX|Presents|Peacock|Bet|Starz|Canal|Crunchyroll|YouTube|Google|Prime|Dolby)$`)
	rePresencePureFalsePre = regexp.MustCompile(`(?:广告|头尾|片尾|片头|无广)$`)
	rePresenceZHVariant    = regexp.MustCompile(`(?i)(特别加更|会员\s*Plus\s*版?|加更版?|加时版?|加码|会员精选|会员版|VIP版|抢先逛|抢[鲜先]版?|超前营业|超前营夜|超前彩蛋|超前探班|超前企划|超长营业|舞台纯享版?|纯享版?|直拍|沉浸版|歌手集结|预热直播|观演区|陪看|福利篇|特别企划|重制企划|精编版?|精剪版?|精华版?|特辑|一口气|先导片|花絮|番外|未播|彩蛋|全纪实|全纪录|长播客)`)

	presenceKnownBracketVariants = map[string]struct{}{
		"plus": {}, "plusversion": {}, "extraversion": {}, "vip": {}, "svip": {}, "member": {},
		"preview": {}, "advancedbonusscene": {}, "coming": {}, "opening": {}, "open": {}, "peek": {},
		"firstlook": {}, "pure": {}, "pureversion": {}, "fancam": {}, "extra": {}, "bonusdisc": {},
		"sidestory": {}, "bonus": {}, "egg": {}, "eggs": {}, "behindthescenes": {}, "backstagetour": {},
		"backstage": {}, "makingof": {}, "special": {}, "planning": {}, "program": {}, "binge": {},
		"compilation": {}, "highlights": {}, "highlight": {}, "essence": {}, "immersive": {},
		"viewingroom": {}, "watch": {}, "warmup": {}, "gathering": {}, "benefit": {}, "uncut": {},
		"pilot": {}, "prologue": {}, "vlog": {}, "diary": {}, "podcast": {}, "documentary": {},
		"record": {}, "moments": {}, "handpick": {}, "broadcast": {}, "tape": {}, "live": {},
	}
	presenceBracketCompactSep = regexp.MustCompile(`[\s._\-]+`)
)

// SetEpisodeVariantPathMatcher 注入可选的衍生变体路径判定钩子（如 L4 装配的 metainfo.ContentVariantMatcher）。
// 仅在判定单集路径是否属于 Pure/Plus/Special 等衍生变体时调用；传入 nil 则仅使用内置默认正则。
func SetEpisodeVariantPathMatcher(fn func(filePath string) bool) {
	if fn == nil {
		episodeVariantMatcher.Store(nil)
		return
	}
	episodeVariantMatcher.Store(&fn)
}

func isDerivativeVariantEpisodePath(rawPath string) bool {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return false
	}
	if fnPtr := episodeVariantMatcher.Load(); fnPtr != nil && *fnPtr != nil {
		return (*fnPtr)(trimmed)
	}
	return isDefaultDerivativeVariantFile(trimmed)
}

func isDefaultDerivativeVariantFile(rawPath string) bool {
	base := rawPath
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	base = strings.TrimSpace(base)
	if base == "" {
		return false
	}
	stem := base
	if dot := strings.LastIndexByte(base, '.'); dot > 0 {
		ext := strings.ToLower(base[dot:])
		switch ext {
		case ".mkv", ".mp4", ".ts", ".m2ts", ".avi", ".mov", ".wmv", ".flv", ".webm", ".strm", ".iso", ".rmvb":
			stem = base[:dot]
		}
	}
	// 仅判定季集锚点之后的尾段，彻底规避剧名自带变体词（如 "Pure Love - S01E02"）误伤
	seLoc := rePresenceSEAnchor.FindStringIndex(stem)
	if seLoc == nil || seLoc[1] >= len(stem) {
		return false
	}
	nextCh := stem[seLoc[1]]
	if nextCh >= '0' && nextCh <= '9' {
		return false
	}
	tail := stem[seLoc[1]:]
	if strings.ContainsRune(tail, '@') {
		tail = rePresenceAtSubGroup.ReplaceAllString(tail, " ")
	}
	if rePresenceZHVariant.MatchString(tail) {
		if loc := rePresenceZHVariant.FindStringIndex(tail); loc != nil {
			if strings.Contains(tail[loc[0]:loc[1]], "纯享") && rePresencePureFalsePre.MatchString(tail[:loc[0]]) {
				// 忽略 "无广告纯享" 等误触发
			} else {
				return true
			}
		}
	}
	for _, m := range rePresenceBracketTag.FindAllStringSubmatch(tail, -1) {
		if len(m) < 2 {
			continue
		}
		tok := strings.TrimSpace(m[1])
		compact := strings.ToLower(presenceBracketCompactSep.ReplaceAllString(tok, ""))
		if _, ok := presenceKnownBracketVariants[compact]; ok {
			return true
		}
	}
	for _, loc := range rePresenceENHighConf.FindAllStringIndex(tail, -1) {
		seg := strings.ToLower(tail[loc[0]:loc[1]])
		if strings.Contains(seg, "plus") {
			pre := tail[:loc[0]]
			if len(pre) > 24 {
				pre = pre[len(pre)-24:]
			}
			if rePresencePlusFalsePre.MatchString(strings.TrimRight(pre, " ._-")) {
				continue
			}
		}
		return true
	}
	return false
}

type mediaSourcePathItem struct {
	Path string `json:"Path"`
}

// isEpisodeOnlyDerivativeVariant 判断单集条目的所有关联文件路径（顶层 Path 与 MediaSources[*].Path）
// 是否全部属于 Pure/Plus/Special 等衍生变体；只要存在任意一条非衍生正片路径（或无路径信息），即返回 false 保留该集。
func isEpisodeOnlyDerivativeVariant(primaryPath string, sources []mediaSourcePathItem) bool {
	hasPath := false
	if p := strings.TrimSpace(primaryPath); p != "" {
		hasPath = true
		if !isDerivativeVariantEpisodePath(p) {
			return false
		}
	}
	for _, src := range sources {
		if p := strings.TrimSpace(src.Path); p != "" {
			hasPath = true
			if !isDerivativeVariantEpisodePath(p) {
				return false
			}
		}
	}
	return hasPath
}

// GetSeriesSeasonEpisodes 实时查询 Emby/Jellyfin 指定剧集已入库的全部季与集号（自动跳过 Virtual 缺失占位集）。
func (c *EmbyJellyfinClient) GetSeriesSeasonEpisodes(ctx context.Context, seriesID string) (map[int][]int, error) {
	safeID, err := SanitizeItemID(seriesID)
	if err != nil {
		return nil, err
	}
	uid, err := c.ensureUserID(ctx)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("UserId", uid)
	q.Set("IsMissing", "false")
	q.Set("IsVirtualUnaired", "false")
	q.Set("Fields", "Path,MediaSources")

	var resp struct {
		Items []struct {
			ParentIndexNumber *int                  `json:"ParentIndexNumber"`
			IndexNumber       *int                  `json:"IndexNumber"`
			IndexNumberEnd    *int                  `json:"IndexNumberEnd"`
			LocationType      string                `json:"LocationType"`
			Path              string                `json:"Path"`
			MediaSources      []mediaSourcePathItem `json:"MediaSources"`
		} `json:"Items"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, "/Shows/"+safeID+"/Episodes", q, nil, &resp); err != nil {
		return nil, err
	}

	seasonSets := make(map[int]map[int]struct{})
	for _, ep := range resp.Items {
		if isEpisodeOnlyDerivativeVariant(ep.Path, ep.MediaSources) {
			continue
		}
		addEpisodeToSeasonSets(seasonSets, ep.LocationType, ep.ParentIndexNumber, ep.IndexNumber, ep.IndexNumberEnd)
	}
	return finalizeSeasonSets(seasonSets), nil
}

func addEpisodeToSeasonSets(seasonSets map[int]map[int]struct{}, locationType string, parentIndex, index, indexEnd *int) {
	if strings.EqualFold(strings.TrimSpace(locationType), "Virtual") {
		return
	}
	if index == nil || *index <= 0 {
		return
	}
	season := 1
	if parentIndex != nil && *parentIndex >= 0 {
		season = *parentIndex
	}
	startEp := *index
	endEp := startEp
	if indexEnd != nil && *indexEnd >= startEp && *indexEnd-startEp <= 50 {
		endEp = *indexEnd
	}
	set := seasonSets[season]
	if set == nil {
		set = make(map[int]struct{})
		seasonSets[season] = set
	}
	for e := startEp; e <= endEp; e++ {
		set[e] = struct{}{}
	}
}

func finalizeSeasonSets(seasonSets map[int]map[int]struct{}) map[int][]int {
	out := make(map[int][]int, len(seasonSets))
	for s, set := range seasonSets {
		list := make([]int, 0, len(set))
		for e := range set {
			list = append(list, e)
		}
		sort.Ints(list)
		out[s] = list
	}
	return out
}

func cloneSeasonEpisodesMap(src map[int][]int) map[int][]int {
	if len(src) == 0 {
		return nil
	}
	cp := make(map[int][]int, len(src))
	for s, eps := range src {
		if len(eps) > 0 {
			cp[s] = append([]int(nil), eps...)
		}
	}
	return cp
}

// FindMediaPresence 按 TMDBID / IMDbID（无外部 ID 时回退精确标题+年份）实时探测 Emby/Jellyfin 媒体库存在状态。
func (c *EmbyJellyfinClient) FindMediaPresence(
	ctx context.Context,
	mtype domain.MediaType,
	tmdbID int,
	imdbID string,
	title string,
	year string,
) (MediaPresence, error) {
	uid, err := c.ensureUserID(ctx)
	if err != nil {
		return MediaPresence{}, err
	}
	includeType := "Movie"
	if mtype == domain.MediaTypeTV {
		includeType = "Series"
	}

	queryItems := func(providerFilter, searchTerm string) ([]MediaItem, error) {
		q := url.Values{}
		q.Set("Recursive", "true")
		q.Set("IncludeItemTypes", includeType)
		q.Set("Fields", "ProviderIds,OriginalTitle,ProductionYear,Path,ParentId")
		q.Set("Limit", "20")
		if providerFilter != "" {
			q.Set("AnyProviderIdEquals", providerFilter)
		}
		if searchTerm != "" {
			q.Set("SearchTerm", searchTerm)
		}
		var resp struct {
			Items []struct {
				ID             string            `json:"Id"`
				ParentID       string            `json:"ParentId"`
				Type           string            `json:"Type"`
				Name           string            `json:"Name"`
				OriginalTitle  string            `json:"OriginalTitle"`
				ProductionYear int               `json:"ProductionYear"`
				Path           string            `json:"Path"`
				ProviderIds    map[string]string `json:"ProviderIds"`
			} `json:"Items"`
		}
		if _, derr := c.doJSON(ctx, http.MethodGet, "/Users/"+uid+"/Items", q, nil, &resp); derr != nil {
			return nil, derr
		}
		items := make([]MediaItem, 0, len(resp.Items))
		for _, it := range resp.Items {
			tid, _ := strconv.Atoi(lookupProviderID(it.ProviderIds, "Tmdb"))
			if tid <= 0 {
				tid = extractTMDBIDFromMediaPath(it.Path)
			}
			iid := lookupProviderID(it.ProviderIds, "Imdb")
			tvid := lookupProviderID(it.ProviderIds, "Tvdb")
			yr := ""
			if it.ProductionYear > 0 {
				yr = strconv.Itoa(it.ProductionYear)
			}
			items = append(items, MediaItem{
				Server:        c.cfg.Name,
				LibraryID:     it.ParentID,
				ItemID:        it.ID,
				ItemType:      normalizeCanonicalMediaItemType(it.Type, mtype),
				Title:         it.Name,
				OriginalTitle: it.OriginalTitle,
				Year:          yr,
				TMDBID:        tid,
				IMDBID:        iid,
				TVDBID:        tvid,
				Path:          it.Path,
			})
		}
		return items, nil
	}

	var matched []MediaItem
	if tmdbID > 0 {
		items, qerr := queryItems("tmdb."+strconv.Itoa(tmdbID), "")
		if qerr != nil {
			return MediaPresence{}, qerr
		}
		for _, it := range items {
			if it.TMDBID == tmdbID {
				matched = append(matched, it)
			}
		}
	}
	if len(matched) == 0 && strings.TrimSpace(imdbID) != "" {
		iid := strings.TrimSpace(imdbID)
		items, qerr := queryItems("imdb."+iid, "")
		if qerr != nil {
			return MediaPresence{}, qerr
		}
		for _, it := range items {
			if strings.EqualFold(it.IMDBID, iid) {
				matched = append(matched, it)
			}
		}
	}
	if len(matched) == 0 && strings.TrimSpace(title) != "" {
		items, qerr := queryItems("", strings.TrimSpace(title))
		if qerr != nil {
			return MediaPresence{}, qerr
		}
		wantBaseTitle, wantExtractedYear := splitTrailingYearFromTitle(title)
		wantYear := strings.TrimSpace(year)
		if len(wantYear) > 4 {
			wantYear = wantYear[:4]
		}
		if wantYear == "" {
			wantYear = wantExtractedYear
		}
		wantIMDB := strings.TrimSpace(imdbID)
		for _, it := range items {
			// 防止同名异片串台：若媒体服条目自身已刮削出明确的 ProviderIds 且与当前请求不一致，直接跳过
			if tmdbID > 0 && it.TMDBID > 0 && it.TMDBID != tmdbID {
				continue
			}
			if wantIMDB != "" && strings.TrimSpace(it.IMDBID) != "" && !strings.EqualFold(strings.TrimSpace(it.IMDBID), wantIMDB) {
				continue
			}
			itTitleBase, itTitleYear := splitTrailingYearFromTitle(it.Title)
			itOrigBase, itOrigYear := splitTrailingYearFromTitle(it.OriginalTitle)
			titleMatched := (wantBaseTitle != "" && (strings.EqualFold(itTitleBase, wantBaseTitle) || strings.EqualFold(itOrigBase, wantBaseTitle))) ||
				strings.EqualFold(strings.TrimSpace(it.Title), strings.TrimSpace(title)) ||
				strings.EqualFold(strings.TrimSpace(it.OriginalTitle), strings.TrimSpace(title))
			if !titleMatched {
				continue
			}
			itemYear := strings.TrimSpace(it.Year)
			if len(itemYear) > 4 {
				itemYear = itemYear[:4]
			}
			if itemYear == "" {
				if itTitleYear != "" {
					itemYear = itTitleYear
				} else {
					itemYear = itOrigYear
				}
			}
			if wantYear != "" && itemYear != "" && itemYear != wantYear {
				continue
			}
			matched = append(matched, it)
		}
	}

	res := MediaPresence{
		QueriedAny:     true,
		SeasonEpisodes: make(map[int][]int),
	}
	if len(matched) == 0 {
		return res, nil
	}
	if mtype == domain.MediaTypeMovie {
		res.MovieExists = true
		res.MatchedItems = matched
		return res, nil
	}
	var seasonErrs []error
	for i := range matched {
		eps, eerr := c.GetSeriesSeasonEpisodes(ctx, matched[i].ItemID)
		if eerr != nil {
			seasonErrs = append(seasonErrs, fmt.Errorf("series %s(%s): %w", matched[i].Title, matched[i].ItemID, eerr))
			continue
		}
		matched[i].SeasonInfo = eps
		mergeSeasonEpisodesMap(res.SeasonEpisodes, eps)
	}
	res.MatchedItems = matched
	if len(seasonErrs) > 0 {
		return res, fmt.Errorf("mediaserver: 拉取剧集季集信息失败(%d/%d): %w", len(seasonErrs), len(matched), errors.Join(seasonErrs...))
	}
	return res, nil
}

// ListAllMediaItemsWithSeasons 拉取 Emby/Jellyfin 全部启用的同步库条目与剧集季集映射（供定时同步写入 mediaserveritem）。
func (c *EmbyJellyfinClient) ListAllMediaItemsWithSeasons(ctx context.Context) ([]MediaItem, error) {
	return c.ListAllMediaItemsIncremental(ctx, nil, true)
}

// ListAllMediaItemsIncremental 增量拉取 Emby/Jellyfin 全库条目与剧集季集映射：
// 1. 剧集变更指纹与本地快照一致且未强制全量校准时，直接复用本地 SeasonInfo，跳过 Episodes 请求；
// 2. 需要刷新的剧集优先按媒体库批量拉取 IncludeItemTypes=Episode 并按 SeriesId 聚合，消除 N+1 逐剧请求；
// 3. 若批量接口不可用或被忽略，优雅降级为 12 路有界并发逐剧拉取，并保留失败中止保护。
func (c *EmbyJellyfinClient) ListAllMediaItemsIncremental(
	ctx context.Context,
	knownSeries map[string]MediaSeriesSnapshot,
	forceFullReconcile bool,
) ([]MediaItem, error) {
	libs, err := c.GetLibraries(ctx)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]struct{}, len(c.cfg.SyncLibraries))
	if !isSyncAllLibraries(c.cfg.SyncLibraries) {
		for _, id := range c.cfg.SyncLibraries {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				allowed[trimmed] = struct{}{}
			}
		}
	}

	var all []MediaItem
	var needFetchIndices []int
	seriesLibIDs := make(map[int]string)
	seen := make(map[string]struct{})
	for _, lib := range libs {
		if len(allowed) > 0 {
			if _, ok := allowed[lib.ID]; !ok {
				if _, okName := allowed[lib.Name]; !okName {
					continue
				}
			}
		}
		const pageSize = 200
		for start := 0; ; start += pageSize {
			if ctx.Err() != nil {
				return all, ctx.Err()
			}
			items, total, perr := c.GetItemsPage(ctx, lib.ID, start, pageSize)
			if perr != nil {
				return all, perr
			}
			for _, it := range items {
				if _, dup := seen[it.ItemID]; dup {
					continue
				}
				seen[it.ItemID] = struct{}{}
				it.LibraryID = lib.Name
				if it.LibraryID == "" {
					it.LibraryID = lib.ID
				}
				if strings.EqualFold(it.ItemType, "Series") || it.ItemType == "电视剧" {
					it.ItemType = string(domain.MediaTypeTV)
					idx := len(all)
					if !forceFullReconcile && it.SyncFingerprint != "" && len(knownSeries) > 0 {
						if snap, ok := knownSeries[it.ItemID]; ok && snap.Fingerprint != "" && snap.Fingerprint == it.SyncFingerprint && len(snap.SeasonInfo) > 0 {
							it.SeasonInfo = cloneSeasonEpisodesMap(snap.SeasonInfo)
							all = append(all, it)
							continue
						}
					}
					seriesLibIDs[idx] = lib.ID
					needFetchIndices = append(needFetchIndices, idx)
				} else {
					it.ItemType = string(domain.MediaTypeMovie)
				}
				all = append(all, it)
			}
			if len(items) == 0 && total > 0 && start < total {
				return all, fmt.Errorf("emby/jellyfin 媒体库 %s 分页返回空页（start=%d, total=%d），中止本次全量同步以防误删", lib.ID, start, total)
			}
			if len(items) < pageSize || (total > 0 && start+len(items) >= total) {
				break
			}
		}
	}

	if len(needFetchIndices) > 0 {
		// 按媒体库优先尝试批量拉取 IncludeItemTypes=Episode，消除 N+1 逐剧请求
		batchByLib := make(map[string]map[string]map[int][]int)
		batchSupported := make(map[string]bool)
		var fallbackIndices []int
		for _, idx := range needFetchIndices {
			libID := seriesLibIDs[idx]
			if _, checked := batchSupported[libID]; !checked {
				if cerr := ctx.Err(); cerr != nil {
					return all, cerr
				}
				bySeries, supported, berr := c.getLibraryEpisodesBatch(ctx, libID)
				if berr != nil {
					return all, berr
				}
				batchSupported[libID] = supported
				if supported {
					batchByLib[libID] = bySeries
				}
			}
			if batchSupported[libID] {
				if eps, ok := batchByLib[libID][all[idx].ItemID]; ok {
					all[idx].SeasonInfo = eps
				}
				continue
			}
			fallbackIndices = append(fallbackIndices, idx)
		}

		// 批量不可用的库优雅降级为 12 路有界并发逐剧拉取剧集季集信息
		if len(fallbackIndices) > 0 {
			workers := 12
			if len(fallbackIndices) < workers {
				workers = len(fallbackIndices)
			}
			ch := make(chan int, len(fallbackIndices))
			for _, idx := range fallbackIndices {
				ch <- idx
			}
			close(ch)
			var (
				wg         sync.WaitGroup
				errMu      sync.Mutex
				seasonErrs []error
			)
			for w := 0; w < workers; w++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for idx := range ch {
						if cerr := ctx.Err(); cerr != nil {
							errMu.Lock()
							seasonErrs = append(seasonErrs, cerr)
							errMu.Unlock()
							return
						}
						eps, eerr := c.GetSeriesSeasonEpisodes(ctx, all[idx].ItemID)
						if eerr != nil {
							errMu.Lock()
							seasonErrs = append(seasonErrs, fmt.Errorf("series %s(%s): %w", all[idx].Title, all[idx].ItemID, eerr))
							errMu.Unlock()
							continue
						}
						all[idx].SeasonInfo = eps
					}
				}()
			}
			wg.Wait()
			if len(seasonErrs) > 0 {
				return all, fmt.Errorf("mediaserver: 拉取剧集季集信息失败(%d/%d): %w", len(seasonErrs), len(fallbackIndices), errors.Join(seasonErrs...))
			}
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return all, nil
}

// getLibraryEpisodesBatch 尝试按库分页批量拉取全部 Episode 并按 SeriesId 聚合季集映射。
// 若服务端不支持或忽略 IncludeItemTypes=Episode，返回 supported=false 以便上层降级。
func (c *EmbyJellyfinClient) getLibraryEpisodesBatch(ctx context.Context, parentID string) (map[string]map[int][]int, bool, error) {
	uid, err := c.ensureUserID(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, false, nil
	}
	const batchPageSize = 500
	seasonSetsBySeries := make(map[string]map[int]map[int]struct{})
	for start := 0; ; start += batchPageSize {
		if cerr := ctx.Err(); cerr != nil {
			return nil, false, cerr
		}
		q := url.Values{}
		q.Set("ParentId", parentID)
		q.Set("Recursive", "true")
		q.Set("IncludeItemTypes", "Episode")
		q.Set("IsMissing", "false")
		q.Set("IsVirtualUnaired", "false")
		q.Set("Fields", "Path,MediaSources")
		q.Set("StartIndex", strconv.Itoa(start))
		q.Set("Limit", strconv.Itoa(batchPageSize))

		var resp struct {
			TotalRecordCount int `json:"TotalRecordCount"`
			Items            []struct {
				Type              string                `json:"Type"`
				SeriesID          string                `json:"SeriesId"`
				ParentIndexNumber *int                  `json:"ParentIndexNumber"`
				IndexNumber       *int                  `json:"IndexNumber"`
				IndexNumberEnd    *int                  `json:"IndexNumberEnd"`
				LocationType      string                `json:"LocationType"`
				Path              string                `json:"Path"`
				MediaSources      []mediaSourcePathItem `json:"MediaSources"`
			} `json:"Items"`
		}
		if _, derr := c.doJSON(ctx, http.MethodGet, "/Users/"+uid+"/Items", q, nil, &resp); derr != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			return nil, false, nil
		}
		if len(resp.Items) == 0 {
			if start == 0 || (resp.TotalRecordCount > 0 && start < resp.TotalRecordCount) {
				return nil, false, nil
			}
			break
		}
		for _, ep := range resp.Items {
			// 若服务端/mock 忽略 IncludeItemTypes 返回 Movie/Series，或 Episode 缺失 SeriesId，则降级逐剧拉取
			if (ep.Type != "" && !strings.EqualFold(strings.TrimSpace(ep.Type), "Episode")) ||
				(ep.IndexNumber != nil && strings.TrimSpace(ep.SeriesID) == "") {
				return nil, false, nil
			}
			sid := strings.TrimSpace(ep.SeriesID)
			if sid == "" {
				continue
			}
			sets := seasonSetsBySeries[sid]
			if sets == nil {
				sets = make(map[int]map[int]struct{})
				seasonSetsBySeries[sid] = sets
			}
			if isEpisodeOnlyDerivativeVariant(ep.Path, ep.MediaSources) {
				continue
			}
			addEpisodeToSeasonSets(sets, ep.LocationType, ep.ParentIndexNumber, ep.IndexNumber, ep.IndexNumberEnd)
		}
		if len(resp.Items) < batchPageSize || (resp.TotalRecordCount > 0 && start+len(resp.Items) >= resp.TotalRecordCount) {
			break
		}
	}
	if len(seasonSetsBySeries) == 0 {
		return nil, false, nil
	}
	out := make(map[string]map[int][]int, len(seasonSetsBySeries))
	for sid, sets := range seasonSetsBySeries {
		out[sid] = finalizeSeasonSets(sets)
	}
	return out, true, nil
}

// FindMediaPresence 并发查询所有已启用的媒体服务器实例并合并实时存在结果。
func (m *Manager) FindMediaPresence(
	ctx context.Context,
	mtype domain.MediaType,
	tmdbID int,
	imdbID string,
	title string,
	year string,
) MediaPresence {
	out := MediaPresence{
		SeasonEpisodes: make(map[int][]int),
	}
	if m == nil {
		return out
	}
	clients := m.ListClients()
	if len(clients) == 0 {
		return out
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	failedSet := make(map[string]struct{})
	for _, cli := range clients {
		finder, ok := cli.(MediaPresenceFinder)
		if !ok {
			continue
		}
		srvName := strings.TrimSpace(cli.Config().Name)
		wg.Add(1)
		go func(f MediaPresenceFinder, name string) {
			defer wg.Done()
			p, err := f.FindMediaPresence(ctx, mtype, tmdbID, imdbID, title, year)
			if err != nil {
				if name != "" {
					mu.Lock()
					failedSet[name] = struct{}{}
					mu.Unlock()
				}
				return
			}
			mu.Lock()
			if p.QueriedAny {
				out.QueriedAny = true
			}
			if p.MovieExists {
				out.MovieExists = true
			}
			mergeSeasonEpisodesMap(out.SeasonEpisodes, p.SeasonEpisodes)
			out.MatchedItems = append(out.MatchedItems, p.MatchedItems...)
			mu.Unlock()
		}(finder, srvName)
	}
	wg.Wait()
	if len(failedSet) > 0 {
		out.FailedServers = make([]string, 0, len(failedSet))
		for name := range failedSet {
			out.FailedServers = append(out.FailedServers, name)
		}
		sort.Strings(out.FailedServers)
	}
	return out
}

func normalizeCanonicalMediaItemType(raw string, fallback domain.MediaType) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "movie", "电影":
		return string(domain.MediaTypeMovie)
	case "series", "tv", "show", "电视剧":
		return string(domain.MediaTypeTV)
	default:
		if fallback == domain.MediaTypeTV {
			return string(domain.MediaTypeTV)
		}
		return string(domain.MediaTypeMovie)
	}
}

func mergeSeasonEpisodesMap(dst, src map[int][]int) {
	if dst == nil || len(src) == 0 {
		return
	}
	for s, eps := range src {
		if len(eps) == 0 {
			continue
		}
		set := make(map[int]struct{}, len(dst[s])+len(eps))
		for _, e := range dst[s] {
			if e > 0 {
				set[e] = struct{}{}
			}
		}
		for _, e := range eps {
			if e > 0 {
				set[e] = struct{}{}
			}
		}
		merged := make([]int, 0, len(set))
		for e := range set {
			merged = append(merged, e)
		}
		sort.Ints(merged)
		dst[s] = merged
	}
}

// splitTrailingYearFromTitle 剥离未刮削条目名称末尾可能附带的括号年份（如 "Fight Club (1999)" 或 "搏击俱乐部（1999）"），
// 返回剥离后的标题主干与 4 位年份字符串。
func splitTrailingYearFromTitle(raw string) (baseTitle string, extractedYear string) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", ""
	}
	for _, pair := range [][2]string{{"(", ")"}, {"（", "）"}} {
		if strings.HasSuffix(s, pair[1]) {
			openIdx := strings.LastIndex(s, pair[0])
			if openIdx > 0 {
				inner := strings.TrimSpace(s[openIdx+len(pair[0]) : len(s)-len(pair[1])])
				if len(inner) == 4 && inner[0] >= '1' && inner[0] <= '2' &&
					inner[1] >= '0' && inner[1] <= '9' &&
					inner[2] >= '0' && inner[2] <= '9' &&
					inner[3] >= '0' && inner[3] <= '9' {
					return strings.TrimSpace(s[:openIdx]), inner
				}
			}
		}
	}
	return s, ""
}
