package chain

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
)

// ErrTorrentAlreadyInDownloader 表示种子已存在于目标下载器中。
// 订阅链路应据此补建在途租约并跳过重复广播「开始下载」通知；工作流链路则据此记为防重跳过。
var ErrTorrentAlreadyInDownloader = errors.New("种子已存在于下载器")

// ErrTorrentOwnedByForeignInstance 表示下载器中已存在同 hash 种子，但其归属/路径属于外部或其他实例，禁止修改原任务标签或补建在途租约。
var ErrTorrentOwnedByForeignInstance = downloader.ErrTorrentOwnedByForeignInstance

// ErrTorrentEpisodesAlreadyCovered 表示预拉取的 .torrent 真实视频文件集号均已在媒体库中存在，拒绝盲目推入下载器。
var ErrTorrentEpisodesAlreadyCovered = errors.New("种子内实际视频集号均已在媒体库覆盖，拦截误下")

// SubscribeDispatchMeta 经由 context 在 SubscribeChain 与 DownloaderDispatcher 间透传本次下单的集号与查重上下文
// （保持 SubscribeDownloadDispatcher 方法签名 100% 向后兼容）。
type SubscribeDispatchMeta struct {
	Episodes               []int
	IsSeasonPack           bool
	ContentVariant         domain.ContentVariant
	MissingSet             map[int]bool
	CompletedSet           map[int]bool
	BestVersion            bool
	StartEpisode           int
	PrefetchedTorrentBytes []byte
	PrefetchedMagnet       string
	DispatchedEpisodes     *[]int
}

type subscribeDispatchMetaCtxKey struct{}

// WithSubscribeDispatchMeta 将订阅下单的集数和媒体库覆盖上下文附加至 ctx。
func WithSubscribeDispatchMeta(ctx context.Context, meta SubscribeDispatchMeta) context.Context {
	return context.WithValue(ctx, subscribeDispatchMetaCtxKey{}, meta)
}

// SubscribeDispatchMetaFromContext 读取订阅下单上下文（无则返回 nil）。
func SubscribeDispatchMetaFromContext(ctx context.Context) *SubscribeDispatchMeta {
	if ctx == nil {
		return nil
	}
	if meta, ok := ctx.Value(subscribeDispatchMetaCtxKey{}).(SubscribeDispatchMeta); ok {
		return &meta
	}
	return nil
}

// FormatEpisodesRange 将有序/无序集号列表格式化为标准紧凑文本（如 E08、E01-E24、E01-E03,E05）。
func FormatEpisodesRange(eps []int) string {
	if len(eps) == 0 {
		return ""
	}
	set := make(map[int]struct{}, len(eps))
	uniq := make([]int, 0, len(eps))
	for _, e := range eps {
		if e <= 0 {
			continue
		}
		if _, dup := set[e]; !dup {
			set[e] = struct{}{}
			uniq = append(uniq, e)
		}
	}
	if len(uniq) == 0 {
		return ""
	}
	sort.Ints(uniq)
	var ranges []string
	start, prev := uniq[0], uniq[0]
	flush := func(s, e int) {
		if s == e {
			ranges = append(ranges, fmt.Sprintf("E%02d", s))
		} else {
			ranges = append(ranges, fmt.Sprintf("E%02d-E%02d", s, e))
		}
	}
	for i := 1; i < len(uniq); i++ {
		if uniq[i] == prev+1 {
			prev = uniq[i]
			continue
		}
		flush(start, prev)
		start, prev = uniq[i], uniq[i]
	}
	flush(start, prev)
	if len(ranges) <= 3 {
		return strings.Join(ranges, ",")
	}
	return fmt.Sprintf("E%02d-E%02d", uniq[0], uniq[len(uniq)-1])
}

// MetadataAggregatorAdapter 将 L2 metadata.Aggregator 适配为 L3 chain.MetadataGateway。
type MetadataAggregatorAdapter struct {
	agg  *metadata.Aggregator
	tmdb *metadata.TMDBClient
}

// NewMetadataAggregatorAdapter 创建元数据聚合器适配器。
func NewMetadataAggregatorAdapter(agg *metadata.Aggregator, tmdb *metadata.TMDBClient) *MetadataAggregatorAdapter {
	return &MetadataAggregatorAdapter{agg: agg, tmdb: tmdb}
}

func (a *MetadataAggregatorAdapter) SearchMedia(ctx context.Context, keyword string, mtype domain.MediaType, page int) ([]domain.MediaInfo, error) {
	var tmdbErr error
	if a.tmdb != nil && a.tmdb.IsConfigured() {
		items, err := a.tmdb.Search(ctx, keyword, mtype, "", page)
		if (err != nil || len(items) == 0) && page <= 1 {
			for _, alt := range buildMediaSearchFallbacks(keyword) {
				if altItems, altErr := a.tmdb.Search(ctx, alt, mtype, "", page); altErr == nil && len(altItems) > 0 {
					items, err = altItems, nil
					break
				}
			}
		}
		if err == nil && len(items) > 0 {
			out := make([]domain.MediaInfo, 0, len(items))
			for _, it := range items {
				out = append(out, it.ToMediaInfo())
			}
			if page <= 1 && len(out) > 1 {
				rankMediaSearchItems(keyword, out)
			}
			return out, nil
		}
		tmdbErr = err
	}
	if a.agg == nil {
		if tmdbErr != nil {
			return nil, tmdbErr
		}
		return []domain.MediaInfo{}, nil
	}
	res, err := a.agg.Scrape(ctx, metadata.ScrapeQuery{
		Title:      keyword,
		MediaType:  mtype,
		SearchMode: true,
	})
	if err != nil {
		if errors.Is(err, metadata.ErrNoMetadataResult) {
			if tmdbErr != nil {
				return nil, tmdbErr
			}
			return []domain.MediaInfo{}, nil
		}
		return nil, err
	}
	if res == nil || res.Media == nil {
		return []domain.MediaInfo{}, nil
	}
	return []domain.MediaInfo{*res.Media}, nil
}

func (a *MetadataAggregatorAdapter) RecognizeMedia(ctx context.Context, parsed *domain.ParsedMedia) (*domain.MediaInfo, error) {
	if a.agg == nil || parsed == nil {
		return nil, nil
	}
	q := metadata.ScrapeQuery{
		Title:          firstNonEmptyStr(parsed.Title, parsed.CNName, parsed.ENName),
		CNName:         parsed.CNName,
		ENName:         parsed.ENName,
		SubtitleCNName: parsed.SubtitleCNName,
		OriginalTitle:  parsed.OriginalName,
		Year:           parsed.Year,
		MediaType:      parsed.Type,
		EpisodeGroup:   parsed.EpisodeGroup,
		RecognizeMode:  true,
		SearchMode:     metadata.IsSearchMode(ctx),
		Parsed:         parsed,
	}
	if parsed.BeginSeason != nil {
		q.Season = *parsed.BeginSeason
	}
	if parsed.BeginEpisode != nil && *parsed.BeginEpisode > 0 {
		q.Episode = *parsed.BeginEpisode
	}
	if parsed.ExplicitTMDBID != nil {
		q.TMDBID = *parsed.ExplicitTMDBID
		// 若文件名仅给了 {tmdbid=...} 而未显式指定 type=movie/tv，词法引擎可能因「第2话」等误猜类型，交由聚合层双路探测消歧
		if (parsed.ExplicitType == "" || parsed.ExplicitType == domain.MediaTypeUnknown) &&
			q.MediaType != "" && q.MediaType != domain.MediaTypeUnknown {
			q.TypeFromLexicalHint = true
		}
	}
	if parsed.ExplicitDoubanID != "" {
		q.DoubanID = parsed.ExplicitDoubanID
	}
	if parsed.ExplicitBangumiID != nil {
		q.BangumiID = *parsed.ExplicitBangumiID
	}
	if parsed.ExplicitAnilistID != nil {
		q.AniListID = *parsed.ExplicitAnilistID
	}
	res, err := a.agg.Scrape(ctx, q)
	if err != nil || res == nil {
		return nil, err
	}
	return res.Media, nil
}

func (a *MetadataAggregatorAdapter) GetMediaDetail(ctx context.Context, source string, mediaID string, mtype domain.MediaType) (*domain.MediaInfo, error) {
	return a.getMediaDetail(ctx, source, mediaID, mtype, false)
}

func (a *MetadataAggregatorAdapter) RefreshMediaDetail(ctx context.Context, source string, mediaID string, mtype domain.MediaType) (*domain.MediaInfo, error) {
	if a.agg == nil {
		return nil, nil
	}
	if strings.EqualFold(strings.TrimSpace(source), metadata.SourceTMDB) && !a.agg.HasTMDB() {
		return nil, nil
	}
	return a.getMediaDetail(ctx, source, mediaID, mtype, true)
}

func (a *MetadataAggregatorAdapter) getMediaDetail(ctx context.Context, source string, mediaID string, mtype domain.MediaType, forceRefresh bool) (*domain.MediaInfo, error) {
	if a.agg == nil {
		return nil, nil
	}
	// GetMediaDetail/RefreshMediaDetail 仅返回 MediaInfo（丢弃 Calendar），启用 Lightweight 且关闭日历拉取，
	// 避免每次订阅搜索/别名补全触发额外 /tv/{id}/season/1 请求、拉回巨型演职员/图片 JSON 并将缓存 TTL 折半为 3h。
	q := metadata.ScrapeQuery{
		MediaType:       mtype,
		Lightweight:     true,
		IncludeCalendar: false,
		ForceRefresh:    forceRefresh,
	}
	switch strings.ToLower(strings.TrimSpace(source)) {
	case metadata.SourceTMDB, "themoviedb", "tmdb_id":
		q.TMDBID, _ = strconv.Atoi(mediaID)
	case metadata.SourceDouban:
		q.DoubanID = mediaID
	case metadata.SourceTVDB:
		q.TVDBID = mediaID
	case metadata.SourceBangumi:
		q.BangumiID, _ = strconv.Atoi(mediaID)
	case metadata.SourceAniList:
		q.AniListID, _ = strconv.Atoi(mediaID)
	}
	res, err := a.agg.Scrape(ctx, q)
	if err != nil || res == nil {
		return nil, err
	}
	return res.Media, nil
}

func (a *MetadataAggregatorAdapter) GetEpisodeAirDates(ctx context.Context, tmdbID int, bangumiID int, season int, episodeGroup string) ([]EpisodeAirDate, error) {
	if a.agg == nil {
		return nil, nil
	}
	res, err := a.agg.Scrape(ctx, metadata.ScrapeQuery{
		MediaType:       domain.MediaTypeTV,
		TMDBID:          tmdbID,
		BangumiID:       bangumiID,
		Season:          season,
		EpisodeGroup:    episodeGroup,
		IncludeCalendar: true,
	})
	if err != nil || res == nil {
		return nil, err
	}
	out := make([]EpisodeAirDate, 0, len(res.Calendar))
	for _, ep := range res.Calendar {
		out = append(out, EpisodeAirDate{
			SeasonNumber:  ep.Season,
			EpisodeNumber: ep.Episode,
			Name:          ep.Name,
			AirDate:       ep.AirDate,
		})
	}
	return out, nil
}

func (a *MetadataAggregatorAdapter) GetEpisodeGroups(ctx context.Context, tmdbID int) ([]EpisodeGroupSummary, error) {
	if a.tmdb == nil || tmdbID <= 0 {
		return nil, nil
	}
	detail, err := a.tmdb.GetDetail(ctx, domain.MediaTypeTV, tmdbID, 0, "")
	if err != nil || detail == nil {
		return nil, err
	}
	out := make([]EpisodeGroupSummary, 0, len(detail.EpisodeGroups))
	for _, g := range detail.EpisodeGroups {
		out = append(out, EpisodeGroupSummary{
			ID:           g.ID,
			Name:         g.Name,
			Type:         g.Type,
			EpisodeCount: g.EpisodeCount,
			GroupCount:   g.GroupCount,
		})
	}
	return out, nil
}

func (a *MetadataAggregatorAdapter) Discover(ctx context.Context, provider string, category string, params map[string]string) ([]domain.MediaInfo, error) {
	if a.agg == nil {
		return nil, nil
	}
	req := metadata.DiscoverRequest{
		Category: category,
	}
	if strings.TrimSpace(provider) != "" {
		req.Sources = []string{strings.ToLower(strings.TrimSpace(provider))}
	}
	if p := params["page"]; p != "" {
		req.Page, _ = strconv.Atoi(p)
	}
	if mt := params["media_type"]; mt != "" {
		req.MediaType = domain.NormalizeMediaType(mt)
	}
	items, err := a.agg.Discover(ctx, req)
	if err != nil {
		return nil, err
	}
	out := make([]domain.MediaInfo, 0, len(items))
	for _, it := range items {
		out = append(out, it.ToMediaInfo())
	}
	return out, nil
}

// DownloaderDispatcherAdapter 将 L2 downloader.MultiManager 适配为 L3 chain.SubscribeDownloadDispatcher，
// 支持带站点 Cookie/UA 预拉取私有 PT .torrent 字节并自动落盘 downloadhistory 供下载管理与整理回消。
type DownloaderDispatcherAdapter struct {
	mgr                 *downloader.MultiManager
	db                  *db.DB
	httpClient          *http.Client
	httpClientFactory   func(ctx context.Context, useProxy bool) *http.Client
	logger              *slog.Logger
	recognizer          domain.MediaRecognizer
	episodeRemapHook    domain.EpisodeRemapHookInvoker
	downloadDirResolver func(ctx context.Context, sub *SubscribeRecord, tor domain.TorrentInfo) string
	onDownloadCanceled  func(downloadHash string)
}

// NewDownloaderDispatcherAdapter 创建下载器多实例分发适配器。
func NewDownloaderDispatcherAdapter(mgr *downloader.MultiManager) *DownloaderDispatcherAdapter {
	return &DownloaderDispatcherAdapter{mgr: mgr}
}

// WithLogger 注入下载推送日志记录器。
func (d *DownloaderDispatcherAdapter) WithLogger(l *slog.Logger) *DownloaderDispatcherAdapter {
	d.logger = l
	return d
}

// WithHistoryDB 绑定数据库实例，使订阅自动下单成功后自动写入 downloadhistory 表。
func (d *DownloaderDispatcherAdapter) WithHistoryDB(database *db.DB) *DownloaderDispatcherAdapter {
	d.db = database
	return d
}

// WithHTTPClient 自定义用于预拉取 .torrent 的 HTTP 客户端（便于代理注入或单测）。
func (d *DownloaderDispatcherAdapter) WithHTTPClient(cli *http.Client) *DownloaderDispatcherAdapter {
	d.httpClient = cli
	return d
}

// WithHTTPClientFactory 注入按站点 proxy 标志与最新 PROXY_HOST 返回 HTTP 客户端的工厂（支持热更新）；
// 未注入或返回 nil 时回退使用 WithHTTPClient 注入的静态客户端。
func (d *DownloaderDispatcherAdapter) WithHTTPClientFactory(fn func(ctx context.Context, useProxy bool) *http.Client) *DownloaderDispatcherAdapter {
	d.httpClientFactory = fn
	return d
}

// WithDownloadDirResolver 注入基于 Directories 规则的下载目录解析器（当订阅未显式配置 save_path 且未命中 BT 默认路径时自动匹配 download_path）。
func (d *DownloaderDispatcherAdapter) WithDownloadDirResolver(fn func(ctx context.Context, sub *SubscribeRecord, tor domain.TorrentInfo) string) *DownloaderDispatcherAdapter {
	d.downloadDirResolver = fn
	return d
}

// WithRecognizer 注入词法识别引擎，用于在推送下载前解析 .torrent 真实视频文件集号及补全 downloadhistory.episodes。
func (d *DownloaderDispatcherAdapter) WithRecognizer(r domain.MediaRecognizer) *DownloaderDispatcherAdapter {
	d.recognizer = r
	return d
}

// WithEpisodeRemapHook 注入 episode.remap 插件执行器，用于种子多文件选集前批量修正视频文件季集。
func (d *DownloaderDispatcherAdapter) WithEpisodeRemapHook(h domain.EpisodeRemapHookInvoker) *DownloaderDispatcherAdapter {
	d.episodeRemapHook = h
	return d
}

func (d *DownloaderDispatcherAdapter) fetchTorrentForSubscribe(ctx context.Context, tor domain.TorrentInfo) ([]byte, string, error) {
	cli := d.httpClient
	if d.httpClientFactory != nil {
		if dynamic := d.httpClientFactory(ctx, tor.SiteProxy); dynamic != nil {
			cli = dynamic
		}
	}
	res, err := indexer.FetchTorrent(ctx, cli, indexer.TorrentFetchOptions{
		URL:      tor.Enclosure,
		Cookie:   tor.SiteCookie,
		APIKey:   tor.SiteAPIKey,
		UA:       tor.SiteUA,
		Referer:  tor.PageURL,
		SiteName: tor.SiteName,
		ValidateTorrent: func(b []byte) error {
			_, verr := downloader.ExtractRawInfoBytes(bytes.TrimSpace(b))
			return verr
		},
	})
	if err != nil {
		return nil, "", err
	}
	return res.TorrentBytes, res.Magnet, nil
}

func hostMatchesSubscribeSiteDomain(host, siteDom string) bool {
	if host == "" || siteDom == "" {
		return false
	}
	if host == siteDom || strings.HasSuffix(host, "."+siteDom) || strings.HasSuffix(siteDom, "."+host) {
		return true
	}
	if parent, ok := strings.CutPrefix(host, "api."); ok && strings.Contains(parent, ".") {
		switch parent {
		case "co.uk", "org.uk", "ac.uk", "gov.uk",
			"com.cn", "net.cn", "org.cn", "gov.cn", "edu.cn",
			"com.hk", "com.tw", "com.au", "co.jp", "ne.jp", "or.jp":
			return false
		}
		return siteDom == parent || strings.HasSuffix(siteDom, "."+parent)
	}
	return false
}

func matchSubscribeSiteRow(sites []db.SiteRow, tor domain.TorrentInfo) *db.SiteRow {
	if len(sites) == 0 {
		return nil
	}
	if tor.SiteID > 0 {
		for i := range sites {
			if sites[i].ID == tor.SiteID {
				cp := sites[i]
				return &cp
			}
		}
	}
	wantName := strings.TrimSpace(tor.SiteName)
	if wantName != "" {
		for i := range sites {
			if strings.EqualFold(strings.TrimSpace(sites[i].Name), wantName) {
				cp := sites[i]
				return &cp
			}
		}
	}
	candidateHosts := make([]string, 0, 3)
	if dom := indexer.NormalizeDomain(tor.SiteDomain); dom != "" {
		candidateHosts = append(candidateHosts, dom)
	}
	for _, rawURL := range []string{tor.Enclosure, tor.PageURL} {
		if pu, err := url.Parse(strings.TrimSpace(rawURL)); err == nil && pu != nil && pu.Hostname() != "" {
			h := strings.ToLower(strings.TrimPrefix(pu.Hostname(), "www."))
			if h != "" {
				candidateHosts = append(candidateHosts, h)
			}
		}
	}
	if len(candidateHosts) > 0 {
		for i := range sites {
			dom := indexer.NormalizeDomain(sites[i].Domain)
			urlDom := indexer.NormalizeDomain(sites[i].URL)
			for _, host := range candidateHosts {
				if hostMatchesSubscribeSiteDomain(host, dom) || hostMatchesSubscribeSiteDomain(host, urlDom) {
					cp := sites[i]
					return &cp
				}
			}
		}
	}
	return nil
}

// enrichTorrentWithSiteRow 从数据库回补站点 Cookie/APIKey/UA、站点专属下载器与公开 BT/代理属性。
func (d *DownloaderDispatcherAdapter) enrichTorrentWithSiteRow(ctx context.Context, tor domain.TorrentInfo) (domain.TorrentInfo, *db.SiteRow) {
	var matchedSite *db.SiteRow
	if d.db != nil {
		if sites, serr := d.db.ListSites(ctx); serr == nil {
			if st := matchSubscribeSiteRow(sites, tor); st != nil {
				matchedSite = st
				if strings.TrimSpace(tor.SiteCookie) == "" && strings.TrimSpace(st.Cookie) != "" {
					tor.SiteCookie = st.Cookie
				}
				if strings.TrimSpace(tor.SiteAPIKey) == "" {
					tor.SiteAPIKey = firstNonEmptyStr(strings.TrimSpace(st.APIKey), strings.TrimSpace(st.Token))
				}
				if strings.TrimSpace(tor.SiteUA) == "" && strings.TrimSpace(st.UA) != "" {
					tor.SiteUA = st.UA
				}
				if strings.TrimSpace(tor.SiteDownloader) == "" && strings.TrimSpace(st.Downloader) != "" {
					tor.SiteDownloader = strings.TrimSpace(st.Downloader)
				}
				if st.Public != 0 {
					tor.SitePublic = true
				}
				if st.Proxy > 0 {
					tor.SiteProxy = true
				}
			}
		}
	}
	return tor, matchedSite
}

// InspectTVTorrent 实现 subscribeTorrentInspector，用于在全季包折叠前按需预拉 .torrent 并提取真实目标季集号，
// 返回的 TorrentBytes/Magnet 可在后续 DispatchDownload 中直接复用（零重复拉种/零重复换票）。
func (d *DownloaderDispatcherAdapter) InspectTVTorrent(ctx context.Context, sub *SubscribeRecord, tor domain.TorrentInfo) (*torrentPackInspectResult, error) {
	if sub == nil || sub.Type != domain.MediaTypeTV {
		return &torrentPackInspectResult{Inspected: false}, nil
	}
	enc := strings.TrimSpace(tor.Enclosure)
	if enc == "" {
		return &torrentPackInspectResult{Inspected: false}, nil
	}
	lowEnc := strings.ToLower(enc)
	if strings.HasPrefix(lowEnc, "magnet:") {
		return &torrentPackInspectResult{Magnet: enc, Inspected: false}, nil
	}
	if !strings.HasPrefix(lowEnc, "http://") && !strings.HasPrefix(lowEnc, "https://") {
		return &torrentPackInspectResult{Inspected: false}, nil
	}
	inspectCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	tor, _ = d.enrichTorrentWithSiteRow(inspectCtx, tor)
	tBytes, magnetRedir, ferr := d.fetchTorrentForSubscribe(inspectCtx, tor)
	if ferr != nil {
		return nil, ferr
	}
	if magnetRedir != "" {
		return &torrentPackInspectResult{Magnet: magnetRedir, Inspected: false}, nil
	}
	if len(tBytes) == 0 {
		return &torrentPackInspectResult{Inspected: false}, nil
	}
	eps := extractTVEpisodesFromTorrentBytes(inspectCtx, tBytes, sub, d.recognizer, d.episodeRemapHook)
	return &torrentPackInspectResult{
		TorrentBytes: tBytes,
		Episodes:     eps,
		Inspected:    true,
	}, nil
}

func (d *DownloaderDispatcherAdapter) DispatchDownload(ctx context.Context, sub *SubscribeRecord, tor domain.TorrentInfo, versionID string) (string, error) {
	if d.mgr == nil {
		return "", fmt.Errorf("MultiManager 未初始化")
	}
	// 先从数据库回补站点 Cookie/APIKey/UA、站点专属下载器及公开 BT 属性（支持 ForceApproveCandidate 等脱敏决策卡场景）
	tor, matchedSite := d.enrichTorrentWithSiteRow(ctx, tor)
	hasSiteCtx := matchedSite != nil || tor.SiteID > 0 || strings.TrimSpace(tor.SiteName) != "" || strings.TrimSpace(tor.SiteDomain) != ""
	isPublicSite := tor.SitePublic
	if matchedSite != nil {
		isPublicSite = matchedSite.Public != 0
	}

	explicitDL := ""
	savePath := ""
	if sub != nil {
		explicitDL = strings.TrimSpace(sub.Downloader)
		savePath = strings.TrimSpace(sub.SavePath)
	}
	// 严格按优先级路由：显式指定 > 站点绑定下载器 > 公开 BT 站 bt_default (+bt_save_path) > 系统 default=true 默认下载器
	dlName, btSavePath := d.mgr.ResolveTarget(explicitDL, tor.SiteDownloader, tor.SitePublic)
	if savePath == "" && btSavePath != "" {
		savePath = btSavePath
	}
	if savePath == "" && d.downloadDirResolver != nil {
		savePath = strings.TrimSpace(d.downloadDirResolver(ctx, sub, tor))
	}
	drv, err := d.mgr.Get(dlName)
	if err != nil {
		return "", err
	}
	// 多版本订阅的 version_id 由内部 EpisodeLease 按 download_hash 精确追踪，不再往下载器写入随机 ver:<id> 标签污染标签栏。
	mergedTags := d.mgr.MergeTorrentTags(nil)
	if len(mergedTags) == 0 && len(d.mgr.RequiredTags()) == 0 {
		// 兼容未通过 app 装配 TORRENT_TAG 的独立单测上下文
		mergedTags = []string{downloader.DefaultTorrentTag}
	}
	// 预拉失败遇 Cookie/APIKey 已阻断回退，下载器无需接触站点登录 Cookie（与 Web/MCP 入口保持一致）。
	dispatchMeta := SubscribeDispatchMetaFromContext(ctx)
	opts := downloader.AddOptions{
		SavePath: savePath,
		Tags:     mergedTags,
	}
	enc := strings.TrimSpace(tor.Enclosure)
	var prefetchErr error
	if dispatchMeta != nil && len(dispatchMeta.PrefetchedTorrentBytes) > 0 {
		opts.TorrentBytes = dispatchMeta.PrefetchedTorrentBytes
		fname := strings.TrimSpace(tor.Title)
		if fname == "" {
			fname = "subscribe.torrent"
		}
		if !strings.HasSuffix(strings.ToLower(fname), ".torrent") {
			fname += ".torrent"
		}
		opts.FileName = fname
	} else if dispatchMeta != nil && strings.TrimSpace(dispatchMeta.PrefetchedMagnet) != "" {
		opts.Magnet = strings.TrimSpace(dispatchMeta.PrefetchedMagnet)
	} else if strings.HasPrefix(strings.ToLower(enc), "magnet:") {
		opts.Magnet = enc
	} else if strings.HasPrefix(strings.ToLower(enc), "http://") || strings.HasPrefix(strings.ToLower(enc), "https://") {
		tBytes, magnetRedir, ferr := d.fetchTorrentForSubscribe(ctx, tor)
		if ferr != nil {
			prefetchErr = ferr
			if d.logger != nil {
				var subID int64
				if sub != nil {
					subID = sub.ID
				}
				d.logger.WarnContext(ctx, "预拉取种子文件失败", "sub_id", subID, "site", tor.SiteName, "title", tor.Title, "error", ferr.Error())
			}
			// 私有站、API Key/Cookie 认证、genDlToken 换票接口或非法种子响应严禁回退交由下载器直拉
			if indexer.ShouldBlockDirectURLFallback(indexer.FallbackBlockCheck{
				URL:        enc,
				Cookie:     tor.SiteCookie,
				APIKey:     tor.SiteAPIKey,
				HasSite:    hasSiteCtx,
				SitePublic: isPublicSite,
				FetchErr:   ferr,
			}) {
				return "", ferr
			}
			opts.URL = enc
		} else if magnetRedir != "" {
			opts.Magnet = magnetRedir
		} else if len(tBytes) > 0 {
			opts.TorrentBytes = tBytes
			fname := strings.TrimSpace(tor.Title)
			if fname == "" {
				fname = "subscribe.torrent"
			}
			if !strings.HasSuffix(strings.ToLower(fname), ".torrent") {
				fname += ".torrent"
			}
			opts.FileName = fname
		} else {
			opts.URL = enc
		}
	} else {
		opts.URL = enc
	}
	preHashes, _ := downloader.ExtractInfoHashes(opts.TorrentBytes, firstNonEmptyStr(opts.Magnet, opts.URL))
	preHash := strings.ToLower(strings.TrimSpace(firstNonEmptyStr(preHashes.Primary(), tor.InfoHash)))
	preHashCandidates := preHashes.Candidates()
	if h := strings.ToLower(strings.TrimSpace(tor.InfoHash)); h != "" && !preHashes.Matches(h) {
		preHashCandidates = append(preHashCandidates, h)
	}
	if d.db != nil && sub != nil && sub.TMDBID > 0 && len(preHashCandidates) > 0 {
		for _, candHash := range preHashCandidates {
			if conflict, conflictTMDB, cerr := hasDownloadHashConflictForOtherTMDB(ctx, d.db, candHash, sub.TMDBID); cerr == nil && conflict {
				if d.logger != nil {
					d.logger.WarnContext(ctx, "预拉取种子命中跨作品 info_hash 冲突，拒绝推入下载器",
						"sub_id", sub.ID,
						"tmdb_id", sub.TMDBID,
						"conflict_tmdb_id", conflictTMDB,
						"hash", candHash,
						"title", tor.Title,
					)
				}
				return "", fmt.Errorf("info_hash %s 已归属另一作品 (tmdb-%d)，拒绝跨作品复下", candHash, conflictTMDB)
			}
		}
	}

	// 推送下载器前的历史成功整理查重 + .torrent 真实视频文件集数核验（终极防误下护栏）：
	// 1. 先解析剧集 .torrent 内真实视频文件清单，判断是否存在明确未覆盖缺集（整季包补下缺集场景需放行历史整理查重）；
	// 2. 非洗版订阅且不存在明确未覆盖缺集时，若 info_hash（含 BEP-52 Hybrid v1/v2 任一候选）已存在成功整理记录，
	//    直接拦截重复推送与「开始下载」通知，杜绝“推完下完却被整理静默跳过”的死循环。
	startEp := 1
	if dispatchMeta != nil && dispatchMeta.StartEpisode > 1 {
		startEp = dispatchMeta.StartEpisode
	} else if sub != nil && sub.StartEpisode > 1 {
		startEp = sub.StartEpisode
	}
	isDerivative := dispatchMeta != nil && dispatchMeta.ContentVariant != "" && dispatchMeta.ContentVariant != domain.VariantMain
	var (
		torrentFileEpisodes        []int
		partialSkipPlan            *tvPartialSkipPlan
		hasUncoveredMissingEpisode bool
	)
	if sub != nil && sub.Type == domain.MediaTypeTV && len(opts.TorrentBytes) > 0 {
		torrentFileEpisodes = extractTVEpisodesFromTorrentBytes(ctx, opts.TorrentBytes, sub, d.recognizer, d.episodeRemapHook)
		// 起播集二道防线：即使开启 BestVersion=true，只要实际视频集号全部低于 startEp 且均不在 MissingSet 中，一律拦截防误洗历史旧集
		if len(torrentFileEpisodes) > 0 && dispatchMeta != nil && !isDerivative && startEp > 1 {
			allBelowStartEp := true
			for _, ep := range torrentFileEpisodes {
				if dispatchMeta.MissingSet[ep] || ep >= startEp {
					allBelowStartEp = false
					break
				}
			}
			if allBelowStartEp {
				if d.logger != nil {
					d.logger.InfoContext(ctx, "预拉取 .torrent 真实视频集号全部低于订阅起播集，拦截误下",
						"sub_id", sub.ID,
						"name", sub.Name,
						"season", sub.Season,
						"start_episode", startEp,
						"best_version", dispatchMeta.BestVersion,
						"actual_episodes", FormatEpisodesRange(torrentFileEpisodes),
						"site", tor.SiteName,
						"title", tor.Title,
					)
				}
				return "", fmt.Errorf("%w: 实际集号 %s 全部低于起播集 E%02d", ErrTorrentEpisodesAlreadyCovered, FormatEpisodesRange(torrentFileEpisodes), startEp)
			}
		}
		if len(torrentFileEpisodes) > 0 && dispatchMeta != nil && !dispatchMeta.BestVersion {
			if isDerivative {
				if len(dispatchMeta.CompletedSet) > 0 {
					allCovered := true
					for _, ep := range torrentFileEpisodes {
						if !dispatchMeta.CompletedSet[ep] {
							allCovered = false
							break
						}
					}
					if allCovered {
						if d.logger != nil {
							d.logger.InfoContext(ctx, "预拉取 .torrent 真实视频集号已全部在媒体库中存在，拦截误下",
								"sub_id", sub.ID,
								"name", sub.Name,
								"season", sub.Season,
								"variant", string(dispatchMeta.ContentVariant),
								"actual_episodes", FormatEpisodesRange(torrentFileEpisodes),
								"site", tor.SiteName,
								"title", tor.Title,
							)
						}
						return "", fmt.Errorf("%w: %s", ErrTorrentEpisodesAlreadyCovered, FormatEpisodesRange(torrentFileEpisodes))
					}
				}
			} else {
				hasMissingIntersection := false
				allCovered := len(dispatchMeta.CompletedSet) > 0
				for _, ep := range torrentFileEpisodes {
					inMissing := dispatchMeta.MissingSet[ep]
					if inMissing {
						hasMissingIntersection = true
						hasUncoveredMissingEpisode = true
						allCovered = false
						continue
					}
					if !dispatchMeta.CompletedSet[ep] && !(startEp > 1 && ep > 0 && ep < startEp) {
						allCovered = false
					}
				}
				if len(dispatchMeta.MissingSet) > 0 && !hasMissingIntersection {
					missingList := make([]int, 0, len(dispatchMeta.MissingSet))
					for ep, ok := range dispatchMeta.MissingSet {
						if ok && ep > 0 {
							missingList = append(missingList, ep)
						}
					}
					sort.Ints(missingList)
					if d.logger != nil {
						d.logger.InfoContext(ctx, "预拉取 .torrent 真实视频集号与订阅缺集无交集，拦截误下",
							"sub_id", sub.ID,
							"name", sub.Name,
							"season", sub.Season,
							"actual_episodes", FormatEpisodesRange(torrentFileEpisodes),
							"missing_episodes", FormatEpisodesRange(missingList),
							"site", tor.SiteName,
							"title", tor.Title,
						)
					}
					return "", fmt.Errorf("%w: 实际集号 %s 与缺集 %s 无交集", ErrTorrentEpisodesAlreadyCovered, FormatEpisodesRange(torrentFileEpisodes), FormatEpisodesRange(missingList))
				}
				if allCovered {
					if d.logger != nil {
						d.logger.InfoContext(ctx, "预拉取 .torrent 真实视频集号已全部在媒体库中存在，拦截误下",
							"sub_id", sub.ID,
							"name", sub.Name,
							"season", sub.Season,
							"variant", string(dispatchMeta.ContentVariant),
							"actual_episodes", FormatEpisodesRange(torrentFileEpisodes),
							"site", tor.SiteName,
							"title", tor.Title,
						)
					}
					return "", fmt.Errorf("%w: %s", ErrTorrentEpisodesAlreadyCovered, FormatEpisodesRange(torrentFileEpisodes))
				}
				// 部分覆盖（既有已入库集或低于起播集的前段旧集，又有缺集）：开启跳过已存在集数开关且非 H&R 种子时，
				// 预计算排除计划并以暂停态添加后精准选文件；衍生变体不套用正片部分选文件排除。
				if len(dispatchMeta.CompletedSet) > 0 || startEp > 1 {
					if tor.HitAndRun {
						if d.logger != nil {
							d.logger.InfoContext(ctx, "命中 H&R 多集种子，跳过部分排除集数以保障整包考核安全",
								"sub_id", sub.ID,
								"name", sub.Name,
								"site", tor.SiteName,
								"title", tor.Title,
							)
						}
					} else if d.isSkipExistingEpisodesEnabled(ctx) {
						if plan := planPartialTVTorrentSkip(ctx, opts.TorrentBytes, sub, d.recognizer, d.episodeRemapHook, dispatchMeta.CompletedSet, dispatchMeta.MissingSet, startEp); plan != nil {
							partialSkipPlan = plan
						}
					}
				}
			}
		}
	}
	if d.db != nil && len(preHashCandidates) > 0 && (dispatchMeta == nil || !dispatchMeta.BestVersion) && !hasUncoveredMissingEpisode {
		for _, candHash := range preHashCandidates {
			if done, herr := d.db.HasSuccessfulTransferByHash(ctx, candHash); herr == nil && done {
				if d.logger != nil {
					var subID int64
					var subName string
					if sub != nil {
						subID = sub.ID
						subName = sub.Name
					}
					d.logger.InfoContext(ctx, "预拉取种子 info_hash 已存在成功整理历史，拦截重复下载与通知",
						"sub_id", subID,
						"name", subName,
						"hash", candHash,
						"site", tor.SiteName,
						"title", tor.Title,
					)
				}
				return "", fmt.Errorf("%w: info_hash %s 已整理入库", ErrTorrentEpisodesAlreadyCovered, candHash)
			}
		}
	}

	// 检查目标下载器是否已存在相同 info_hash（含 BEP-52 Hybrid v1/v2 任一候选）：
	// 1. 若精确命中同 hash 任务且归属判定为外部/其他实例，在调用 AddTorrent 之前直接短路拦截，
	//    彻底避免 qBittorrent/Transmission 等下载器端或后续流程给外部任务追加 TORRENT_TAG、删「已整理」标或改选集；
	// 2. 若属于当前实例，绝不以 Paused=true 打断其当前状态，并保留 partialSkipPlan 供后续对未勾选缺集做纯追加选集与去「已整理」标。
	alreadyPresentBeforeAdd := false
	existingOwnedVerified := false
	var existingTorrentBeforeAdd *downloader.TorrentItem
	if len(preHashCandidates) > 0 {
		expandedPreHashes := downloader.ExpandTorrentHashCandidates(preHashCandidates)
		if existing, lerr := drv.ListTorrents(ctx, downloader.ListFilter{Hashes: expandedPreHashes}); lerr == nil && len(existing) > 0 {
			if matchedItem, matchedHash, ok := downloader.MatchExistingTorrentInItems(existing, expandedPreHashes); ok {
				histHashes := append([]string{matchedHash}, expandedPreHashes...)
				knownInHistory := d.hasDownloadHistoryForHashes(ctx, histHashes)
				ownership := d.mgr.CheckExistingTorrentOwnershipForInstance(dlName, matchedItem, opts.Tags, opts.SavePath, knownInHistory)
				if !ownership.Owned {
					if d.logger != nil {
						var subID int64
						if sub != nil {
							subID = sub.ID
						}
						d.logger.WarnContext(ctx, "下载器已存在同 hash 外部任务，已跳过推送且未修改原任务标签",
							"sub_id", subID,
							"downloader", dlName,
							"site", tor.SiteName,
							"title", tor.Title,
							"hash", matchedHash,
							"existing_save_path", matchedItem.SavePath,
							"existing_tags", strings.Join(matchedItem.Tags, ","),
							"expected_save_path", opts.SavePath,
							"reason", ownership.Reason,
						)
					}
					return "", fmt.Errorf("%w: %s", ErrTorrentOwnedByForeignInstance, ownership.Reason)
				}
				alreadyPresentBeforeAdd = true
				existingOwnedVerified = true
				cp := matchedItem
				existingTorrentBeforeAdd = &cp
			} else if partialSkipPlan != nil || hasUncoveredMissingEpisode || (dispatchMeta != nil && dispatchMeta.BestVersion) {
				alreadyPresentBeforeAdd = true
				cp := existing[0]
				existingTorrentBeforeAdd = &cp
			}
		}
	}

	origPaused := opts.Paused
	if partialSkipPlan != nil && !alreadyPresentBeforeAdd {
		opts.Paused = true
	}

	submittedRemoteURLOnly := len(opts.TorrentBytes) == 0 && strings.TrimSpace(opts.Magnet) == "" && strings.TrimSpace(opts.URL) != ""
	res, err := drv.AddTorrent(ctx, opts)
	if err != nil {
		if d.logger != nil {
			var subID int64
			if sub != nil {
				subID = sub.ID
			}
			d.logger.WarnContext(ctx, "推送种子到下载器失败", "sub_id", subID, "downloader", dlName, "site", tor.SiteName, "title", tor.Title, "error", err.Error())
		}
		return "", err
	}
	resHash := ""
	resName := ""
	resAlreadyExists := alreadyPresentBeforeAdd
	resUnconfirmed := false
	if res != nil {
		resHash = res.Hash
		resName = res.Name
		if res.AlreadyExists {
			resAlreadyExists = true
		}
		if res.Unconfirmed {
			resUnconfirmed = true
		}
	}
	dlHash := strings.ToLower(strings.TrimSpace(firstNonEmptyStr(resHash, preHash)))
	if (submittedRemoteURLOnly && dlHash == "" && !resAlreadyExists) || (resUnconfirmed && dlHash == "" && !resAlreadyExists) {
		if d.logger != nil {
			var subID int64
			if sub != nil {
				subID = sub.ID
			}
			d.logger.WarnContext(ctx, "下载链接已提交但未确认下载器创建任务，中止历史落库与通知",
				"sub_id", subID, "downloader", dlName, "site", tor.SiteName, "title", tor.Title, "reason", "download_task_unconfirmed")
		}
		if prefetchErr != nil {
			return "", prefetchErr
		}
		return "", fmt.Errorf("链接已提交给 %s，但未确认下载任务创建（目标链接可能无法访问或不是有效的 .torrent 文件）", dlName)
	}
	// Post-add 归属兜底校验（严格 Fail-Closed）：针对裸 URL 直推、Hybrid v1->v2 或并发竞态导致 AddTorrent 才返回 AlreadyExists 的场景，
	// 若查询已存在任务报错或未命中详情，必须立即中止并返回错误，严禁在未核验归属前对外部任务执行 SetTorrentTags / 移除「已整理」/ 改选集 / StartTorrents / 写 downloadhistory / 建租约。
	if resAlreadyExists && !existingOwnedVerified {
		var lookupHashes []string
		if dlHash != "" {
			lookupHashes = append(lookupHashes, dlHash)
		}
		lookupHashes = append(lookupHashes, preHashCandidates...)
		matchedItem, matchedHash, found, lerr := downloader.FindExistingTorrentByHashes(ctx, drv, lookupHashes, true)
		if lerr != nil || !found {
			verifyReason := "下载器未返回该已存在任务的详细信息，无法核验归属"
			if lerr != nil {
				verifyReason = fmt.Sprintf("查询下载器已存在任务归属失败: %v", lerr)
			}
			if d.logger != nil {
				var subID int64
				if sub != nil {
					subID = sub.ID
				}
				d.logger.WarnContext(ctx, "下载器返回已存在任务但 Post-Add 归属校验失败，已 Fail-Closed 拒绝接管与修改标签",
					"sub_id", subID,
					"downloader", dlName,
					"site", tor.SiteName,
					"title", tor.Title,
					"hash", dlHash,
					"reason", verifyReason,
				)
			}
			if lerr != nil {
				return "", fmt.Errorf("下载器已存在该任务但归属核验失败，已拒绝接管以免串扰外部任务: %w", lerr)
			}
			return "", fmt.Errorf("下载器已存在该任务（hash=%s）但未能查回任务详情以核验归属，已拒绝接管以免串扰外部任务", dlHash)
		}
		histHashes := append([]string{matchedHash}, lookupHashes...)
		knownInHistory := d.hasDownloadHistoryForHashes(ctx, histHashes)
		ownership := d.mgr.CheckExistingTorrentOwnershipForInstance(dlName, matchedItem, opts.Tags, opts.SavePath, knownInHistory)
		if !ownership.Owned {
			if d.logger != nil {
				var subID int64
				if sub != nil {
					subID = sub.ID
				}
				d.logger.WarnContext(ctx, "下载器返回已存在同 hash 外部任务，拒绝追加标签与补建租约",
					"sub_id", subID,
					"downloader", dlName,
					"site", tor.SiteName,
					"title", tor.Title,
					"hash", matchedHash,
					"existing_save_path", matchedItem.SavePath,
					"existing_tags", strings.Join(matchedItem.Tags, ","),
					"expected_save_path", opts.SavePath,
					"reason", ownership.Reason,
				)
			}
			return "", fmt.Errorf("%w: %s", ErrTorrentOwnedByForeignInstance, ownership.Reason)
		}
		cp := matchedItem
		existingTorrentBeforeAdd = &cp
		existingOwnedVerified = true
	}
	if resAlreadyExists && dlHash != "" && len(opts.Tags) > 0 {
		_ = drv.SetTorrentTags(ctx, []string{dlHash}, opts.Tags, true)
	}

	var (
		effectiveWantedEpisodes []int
		appendedExistingWanted  bool
	)
	if resAlreadyExists && dlHash != "" {
		// 已有种子补下整季包缺集：仅对目标缺集中当前未勾选（!Wanted && Priority==0）的文件做纯追加启用，
		// 绝不关闭任何已有文件，也不误伤已全选做种的种子。
		if sub != nil && sub.Type == domain.MediaTypeTV && dispatchMeta != nil && !isDerivative && len(dispatchMeta.MissingSet) > 0 {
			appendedEps, enabledCount, appErr := d.appendMissingWantedFiles(ctx, drv, dlHash, sub, dispatchMeta.CompletedSet, dispatchMeta.MissingSet, startEp)
			if appErr != nil && d.logger != nil {
				d.logger.WarnContext(ctx, "已有种子追加勾选缺失分集失败",
					"sub_id", sub.ID,
					"downloader", dlName,
					"hash", dlHash,
					"title", tor.Title,
					"error", appErr.Error(),
				)
			} else if enabledCount > 0 {
				appendedExistingWanted = true
				effectiveWantedEpisodes = appendedEps
				if dispatchMeta.DispatchedEpisodes != nil && len(effectiveWantedEpisodes) > 0 {
					*dispatchMeta.DispatchedEpisodes = append([]int(nil), effectiveWantedEpisodes...)
				}
				if !origPaused {
					resumeCtx, resumeCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
					startErr := drv.StartTorrents(resumeCtx, []string{dlHash})
					resumeCancel()
					if startErr != nil && d.logger != nil {
						d.logger.WarnContext(ctx, "已有种子追加选集后启动下载失败",
							"sub_id", sub.ID,
							"downloader", dlName,
							"hash", dlHash,
							"error", startErr.Error(),
						)
					}
				}
				if d.logger != nil {
					d.logger.InfoContext(ctx, "已为已有整季包种子追加勾选缺失分集并恢复下载",
						"sub_id", sub.ID,
						"name", sub.Name,
						"season", sub.Season,
						"downloader", dlName,
						"hash", dlHash,
						"enabled_files", enabledCount,
						"wanted_episodes", FormatEpisodesRange(effectiveWantedEpisodes),
					)
				}
			}
		}

		// 移除旧「已整理」标签：命中补集追加选集、或已有种子确实带有「已整理」标签时清除旧标，
		// 使自动整理巡检重新扫描并入库新补下的集数或重新下单任务。
		shouldClearTransferredTag := appendedExistingWanted
		if !shouldClearTransferredTag {
			if existingTorrentBeforeAdd != nil {
				shouldClearTransferredTag = downloader.HasTransferredTag(existingTorrentBeforeAdd.Tags)
			} else if items, lerr := drv.ListTorrents(ctx, downloader.ListFilter{Hashes: []string{dlHash}}); lerr == nil && len(items) > 0 {
				shouldClearTransferredTag = downloader.HasTransferredTag(items[0].Tags)
			}
		}
		if shouldClearTransferredTag {
			if rmErr := downloader.RemoveTorrentTags(ctx, drv, []string{dlHash}, []string{downloader.TransferredTag}); rmErr != nil && d.logger != nil {
				d.logger.WarnContext(ctx, "已有种子移除旧「已整理」标签失败",
					"downloader", dlName,
					"hash", dlHash,
					"error", rmErr.Error(),
				)
			}
		}
	}

	if partialSkipPlan != nil && !resAlreadyExists && dlHash != "" {
		appliedEps, excludedCount, wantedCount, selErr := d.applyPartialWantedFiles(ctx, drv, dlHash, sub, dispatchMeta.CompletedSet, dispatchMeta.MissingSet, startEp)
		// 无论选文件是否成功或原 ctx 是否临近超时，若调用方原本不要求暂停，必须使用独立超时上下文恢复启动，防止新种永久卡死在暂停态
		if !origPaused {
			resumeCtx, resumeCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			startErr := drv.StartTorrents(resumeCtx, []string{dlHash})
			resumeCancel()
			if startErr != nil && d.logger != nil {
				d.logger.WarnContext(ctx, "部分集数选文件后启动种子失败",
					"sub_id", sub.ID,
					"downloader", dlName,
					"hash", dlHash,
					"error", startErr.Error(),
				)
			}
		}
		if selErr != nil {
			if d.logger != nil {
				d.logger.WarnContext(ctx, "部分覆盖合集包排除已存在集数失败，已回退整包下载",
					"sub_id", sub.ID,
					"downloader", dlName,
					"hash", dlHash,
					"title", tor.Title,
					"error", selErr.Error(),
				)
			}
		} else if excludedCount > 0 {
			effectiveWantedEpisodes = appliedEps
			if dispatchMeta != nil && dispatchMeta.DispatchedEpisodes != nil && len(effectiveWantedEpisodes) > 0 {
				*dispatchMeta.DispatchedEpisodes = append([]int(nil), effectiveWantedEpisodes...)
			}
			if d.logger != nil {
				d.logger.InfoContext(ctx, "已为部分覆盖的多集种子排除媒体库已存在集数",
					"sub_id", sub.ID,
					"name", sub.Name,
					"season", sub.Season,
					"downloader", dlName,
					"hash", dlHash,
					"excluded_files", excludedCount,
					"wanted_files", wantedCount,
					"wanted_episodes", FormatEpisodesRange(effectiveWantedEpisodes),
					"excluded_episodes", FormatEpisodesRange(partialSkipPlan.excludedEpisodes),
				)
			}
		}
	}
	// 非部分选集路径（如洗版整包、H&R 整包、或关闭跳过已存在集数开关）若已从 .torrent 解析出真实集号，
	// 亦将真实覆盖的目标集号回写至 *dispatchMeta.DispatchedEpisodes，防止外层按估算区间锁死 48h 孤儿租约。
	if dispatchMeta != nil && dispatchMeta.DispatchedEpisodes != nil && len(*dispatchMeta.DispatchedEpisodes) == 0 && len(torrentFileEpisodes) > 0 && !isDerivative {
		targetEps := resolveDispatchedEpisodesFromTorrent(torrentFileEpisodes, dispatchMeta, startEp)
		if len(targetEps) > 0 {
			*dispatchMeta.DispatchedEpisodes = targetEps
		}
	}
	if d.logger != nil {
		var subID int64
		if sub != nil {
			subID = sub.ID
		}
		if resAlreadyExists {
			d.logger.InfoContext(ctx, "种子已存在于下载器（跳过重复推送）",
				"sub_id", subID,
				"downloader", dlName,
				"site", tor.SiteName,
				"title", tor.Title,
				"hash", dlHash,
				"save_path", savePath,
			)
		} else {
			d.logger.InfoContext(ctx, "已推送订阅种子到下载器",
				"sub_id", subID,
				"downloader", dlName,
				"site", tor.SiteName,
				"title", tor.Title,
				"hash", dlHash,
				"save_path", savePath,
				"uploaded_torrent_bytes", len(opts.TorrentBytes),
			)
		}
	}

	// 写入存量 downloadhistory，确保下载管理海报、集数展示与下载完成整理精准关联 tmdbid；
	// 若种子已存在于下载器且 downloadhistory 已有该 hash 记录，跳过重复插入（若旧记录缺 episodes 则原地补填）。
	if d.db != nil && sub != nil {
		seasonsStr := ""
		episodesStr := ""
		if sub.Type == domain.MediaTypeTV {
			if sub.Season > 0 {
				seasonsStr = fmt.Sprintf("S%02d", sub.Season)
			}
			var finalEps []int
			switch {
			case len(effectiveWantedEpisodes) > 0:
				finalEps = effectiveWantedEpisodes
			case len(torrentFileEpisodes) > 0:
				finalEps = torrentFileEpisodes
			case dispatchMeta != nil && len(dispatchMeta.Episodes) > 0:
				finalEps = dispatchMeta.Episodes
			default:
				finalEps = parseEpisodesFallbackForHistory(ctx, d.recognizer, tor.Title, tor.Description)
			}
			episodesStr = FormatEpisodesRange(finalEps)
		}
		var subIDPtr *int64
		if sub.ID > 0 {
			sid := sub.ID
			subIDPtr = &sid
		}
		trimmedVersionID := strings.TrimSpace(versionID)
		if strings.EqualFold(trimmedVersionID, "default") {
			trimmedVersionID = ""
		}
		skipHistInsert := false
		if resAlreadyExists && dlHash != "" {
			if existingHist, herr := d.db.GetDownloadHistoryByHashes(ctx, []string{dlHash}); herr == nil {
				if row, found := existingHist[strings.ToLower(dlHash)]; found {
					skipHistInsert = true
					if (strings.TrimSpace(row.Episodes) == "" || appendedExistingWanted) && episodesStr != "" && row.ID > 0 {
						useSeasons := strings.TrimSpace(row.Seasons)
						if useSeasons == "" {
							useSeasons = seasonsStr
						}
						_ = d.db.UpdateDownloadHistorySeasonEpisodes(ctx, row.ID, useSeasons, episodesStr)
					}
					if row.ID > 0 && ((row.SubscribeID == nil && subIDPtr != nil) || (strings.TrimSpace(row.VersionRuleID) == "" && trimmedVersionID != "")) {
						_ = d.db.UpdateDownloadHistorySubscribeLink(ctx, row.ID, subIDPtr, trimmedVersionID)
					}
				}
			}
		}
		if !skipHistInsert {
			histPath := savePath
			if histPath == "" {
				histPath = "/"
			}
			img := strings.TrimSpace(sub.Backdrop)
			if img == "" {
				img = strings.TrimSpace(sub.Poster)
			}
			publishDate := tor.PubDate
			_, _ = d.db.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
				Path:               histPath,
				Type:               string(sub.Type),
				Title:              sub.Name,
				Year:               sub.Year,
				TMDBID:             sub.TMDBID,
				Seasons:            seasonsStr,
				Episodes:           episodesStr,
				Image:              img,
				Poster:             strings.TrimSpace(sub.Poster),
				Downloader:         dlName,
				DownloadHash:       dlHash,
				TorrentName:        firstNonEmptyStr(tor.Title, resName),
				TorrentDescription: tor.Description,
				TorrentPublishDate: publishDate,
				TorrentSite:        tor.SiteName,
				Username:           sub.Username,
				Channel:            "Subscribe",
				SubscribeID:        subIDPtr,
				VersionRuleID:      trimmedVersionID,
			})
		}
	}
	if resAlreadyExists && !appendedExistingWanted {
		return dlHash, ErrTorrentAlreadyInDownloader
	}
	return dlHash, nil
}

func (d *DownloaderDispatcherAdapter) hasDownloadHistoryForHashes(ctx context.Context, rawHashes []string) bool {
	if d == nil || d.db == nil {
		return false
	}
	cands := downloader.ExpandTorrentHashCandidates(rawHashes)
	if len(cands) == 0 {
		return false
	}
	hist, err := d.db.GetDownloadHistoryByHashes(ctx, cands)
	return err == nil && len(hist) > 0
}

var (
	torrentVideoExts = map[string]bool{
		".mkv": true, ".mp4": true, ".ts": true, ".m2ts": true, ".avi": true,
		".mov": true, ".wmv": true, ".flv": true, ".webm": true, ".rmvb": true, ".m4v": true,
	}
	reQuickFileSeasonEp = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])S(\d{1,2})E(\d{1,4})(?:[-~]E?(\d{1,4}))?(?:$|[^A-Za-z0-9])`)
	reQuickFileEpOnly   = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(?:EP|E)(\d{1,4})(?:[-~](?:EP|E)?(\d{1,4}))?(?:$|[^A-Za-z0-9])`)
)

type tvPartialSkipPlan struct {
	excludedEpisodes []int
	wantedEpisodes   []int
}

func parseDispatchConfigBool(raw any) (bool, bool) {
	switch v := raw.(type) {
	case bool:
		return v, true
	case int:
		return v != 0, true
	case int64:
		return v != 0, true
	case float64:
		return v != 0, true
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "yes", "on":
			return true, true
		case "false", "0", "no", "off":
			return false, true
		}
	}
	return false, false
}

// isSkipExistingEpisodesEnabled 判断是否在剧集部分覆盖合集包时自动排除媒体库已存在集数（默认开启，允许 H&R 保种用户关闭）。
// 优先读取 Web 设置页保存的 FilterSubscribeStrategy.subscribe_skip_existing_episodes，避免被旧 Env 键永久遮蔽。
func (d *DownloaderDispatcherAdapter) isSkipExistingEpisodesEnabled(ctx context.Context) bool {
	if d == nil || d.db == nil {
		return true
	}
	if raw, ok, err := d.db.GetConfig(ctx, "FilterSubscribeStrategy"); err == nil && ok && raw != nil {
		if m, isMap := raw.(map[string]any); isMap {
			if v, exists := m["subscribe_skip_existing_episodes"]; exists && v != nil {
				if b, valid := parseDispatchConfigBool(v); valid {
					return b
				}
			}
		}
	}
	for _, key := range []string{"Env:SUBSCRIBE_SKIP_EXISTING_EPISODES", "SUBSCRIBE_SKIP_EXISTING_EPISODES"} {
		if raw, ok, err := d.db.GetConfig(ctx, key); err == nil && ok && raw != nil {
			if b, valid := parseDispatchConfigBool(raw); valid {
				return b
			}
		}
	}
	return true
}

type tvTorrentFileClass int

const (
	tvFileAux tvTorrentFileClass = iota
	tvFileTargetSeason
	tvFileOtherSeason
)

func resolveDispatchedEpisodesFromTorrent(torrentFileEpisodes []int, meta *SubscribeDispatchMeta, startEp int) []int {
	if len(torrentFileEpisodes) == 0 {
		return nil
	}
	if meta != nil {
		if !meta.BestVersion && len(meta.MissingSet) > 0 {
			matched := make([]int, 0, len(torrentFileEpisodes))
			for _, ep := range torrentFileEpisodes {
				if meta.MissingSet[ep] {
					matched = append(matched, ep)
				}
			}
			if len(matched) > 0 {
				return matched
			}
		} else if meta.BestVersion && (len(meta.MissingSet) > 0 || len(meta.CompletedSet) > 0) {
			matched := make([]int, 0, len(torrentFileEpisodes))
			for _, ep := range torrentFileEpisodes {
				if meta.MissingSet[ep] || (meta.CompletedSet[ep] && (startEp <= 1 || ep >= startEp)) {
					matched = append(matched, ep)
				}
			}
			if len(matched) > 0 {
				return matched
			}
		}
	}
	if startEp > 1 {
		filtered := make([]int, 0, len(torrentFileEpisodes))
		for _, ep := range torrentFileEpisodes {
			if ep >= startEp {
				filtered = append(filtered, ep)
			}
		}
		if len(filtered) > 0 {
			return filtered
		}
	}
	return append([]int(nil), torrentFileEpisodes...)
}

func isEpisodeFileFullyCovered(eps []int, completedSet, missingSet map[int]bool, startEp int) bool {
	if len(eps) == 0 {
		return false
	}
	if len(completedSet) == 0 && startEp <= 1 {
		return false
	}
	for _, ep := range eps {
		if missingSet[ep] {
			return false
		}
		if completedSet[ep] {
			continue
		}
		if startEp > 1 && ep > 0 && ep < startEp {
			continue
		}
		return false
	}
	return true
}

func classifyTVTorrentFile(ctx context.Context, filePath string, fileSize int64, totalFiles int, sub *SubscribeRecord, rec domain.MediaRecognizer) (tvTorrentFileClass, []int) {
	normPath := strings.ReplaceAll(strings.TrimSpace(filePath), "\\", "/")
	ext := strings.ToLower(path.Ext(normPath))
	if !torrentVideoExts[ext] {
		return tvFileAux, nil
	}
	lowPath := strings.ToLower(normPath)
	if strings.Contains(lowPath, "/sample/") || strings.HasPrefix(strings.ToLower(path.Base(normPath)), "sample") {
		return tvFileAux, nil
	}
	// 跳过明显过小的预告/花絮片头（当种子内有多文件时）
	if totalFiles > 1 && fileSize > 0 && fileSize < 5*1024*1024 {
		return tvFileAux, nil
	}

	epSet := make(map[int]struct{})
	addEp := func(ep int) {
		if ep > 0 && ep <= 3000 {
			epSet[ep] = struct{}{}
		}
	}

	hasOffset := sub != nil && strings.TrimSpace(sub.EpisodeOffset) != ""
	isS00Sub := sub != nil && isExplicitSpecialSeason(sub)
	targetSeasonMismatch := func(fileSeason int) bool {
		if sub == nil {
			return false
		}
		if sub.Season > 0 {
			if fileSeason == sub.Season {
				return false
			}
			// 与 checkSeasonOnly 对齐：S02+ 订阅配置了绝对集数偏移时，放行未显式标注 S01 的默认 BeginSeason=1
			if fileSeason == 1 && hasOffset && sub.Season >= 2 && !textExplicitlyMentionsSeason(normPath, 1) {
				return false
			}
			return true
		}
		if isS00Sub && fileSeason != 0 {
			return true
		}
		return false
	}

	baseName := path.Base(normPath)
	var parsed *domain.ParsedMedia
	if rec != nil {
		parsed, _ = parseTorrentFileWithSubWords(ctx, rec, normPath, sub)
	}
	matched := false
	if parsed != nil {
		if parsed.BeginSeason != nil && *parsed.BeginSeason >= 0 && targetSeasonMismatch(*parsed.BeginSeason) {
			return tvFileOtherSeason, nil
		}
		if len(parsed.EpisodeList) > 0 {
			for _, e := range parsed.EpisodeList {
				addEp(e)
			}
			matched = true
		} else if parsed.BeginEpisode != nil && *parsed.BeginEpisode > 0 {
			b := *parsed.BeginEpisode
			e := b
			if parsed.EndEpisode != nil && *parsed.EndEpisode >= b && *parsed.EndEpisode-b <= 200 {
				e = *parsed.EndEpisode
			}
			for i := b; i <= e; i++ {
				addEp(i)
			}
			matched = true
		}
	}
	if !matched {
		if m := reQuickFileSeasonEp.FindStringSubmatch(baseName); len(m) >= 3 {
			sNum, _ := strconv.Atoi(m[1])
			if targetSeasonMismatch(sNum) {
				return tvFileOtherSeason, nil
			}
			b, _ := strconv.Atoi(m[2])
			e := b
			if m[3] != "" {
				if e2, err := strconv.Atoi(m[3]); err == nil && e2 >= b && e2-b <= 200 {
					e = e2
				}
			}
			for i := b; i <= e; i++ {
				addEp(i)
			}
		} else if m := reQuickFileEpOnly.FindStringSubmatch(baseName); len(m) >= 2 {
			b, _ := strconv.Atoi(m[1])
			e := b
			if m[2] != "" {
				if e2, err := strconv.Atoi(m[2]); err == nil && e2 >= b && e2-b <= 200 {
					e = e2
				}
			}
			for i := b; i <= e; i++ {
				addEp(i)
			}
		}
	}
	if len(epSet) == 0 {
		return tvFileAux, nil
	}
	raw := make([]int, 0, len(epSet))
	for ep := range epSet {
		raw = append(raw, ep)
	}
	sort.Ints(raw)
	if hasOffset {
		mapped := applyEpisodeOffset(sub.EpisodeOffset, raw)
		if len(mapped) == 0 {
			// 原始集号经偏移后全部落入 <= 0（属于前季绝对集数），归类为非目标季视频文件予以排除
			return tvFileOtherSeason, nil
		}
		return tvFileTargetSeason, mapped
	}
	return tvFileTargetSeason, raw
}

func parseTorrentFileWithSubWords(ctx context.Context, rec domain.MediaRecognizer, normPath string, sub *SubscribeRecord) (*domain.ParsedMedia, error) {
	if rec == nil {
		return nil, nil
	}
	if sub != nil {
		if extraWords := parseSubscribeCustomWords(sub.CustomWords); len(extraWords) > 0 {
			if extFull, ok := rec.(domain.ExtraWordsFullRecognizer); ok {
				return extFull.ParseWithExtraFull(ctx, normPath, "", nil, true, nil, extraWords)
			}
		}
	}
	return rec.Parse(ctx, normPath, "", nil, true)
}

func parseTVEpisodesFromTorrentFilePath(ctx context.Context, filePath string, fileSize int64, totalFiles int, sub *SubscribeRecord, rec domain.MediaRecognizer) []int {
	kind, eps := classifyTVTorrentFile(ctx, filePath, fileSize, totalFiles, sub, rec)
	if kind != tvFileTargetSeason {
		return nil
	}
	return eps
}

type tvTorrentFileEntry struct {
	Path string
	Size int64
}

type tvTorrentFileClassResult struct {
	Kind tvTorrentFileClass
	Eps  []int
}

func classifyTVTorrentFilesBatch(
	ctx context.Context,
	files []tvTorrentFileEntry,
	sub *SubscribeRecord,
	rec domain.MediaRecognizer,
	remapHook domain.EpisodeRemapHookInvoker,
) []tvTorrentFileClassResult {
	out := make([]tvTorrentFileClassResult, len(files))
	if len(files) == 0 {
		return out
	}
	// 无插件 Hook 时退回逐项分类，保持零额外切片分配
	if remapHook == nil {
		for i, f := range files {
			kind, eps := classifyTVTorrentFile(ctx, f.Path, f.Size, len(files), sub, rec)
			out[i] = tvTorrentFileClassResult{Kind: kind, Eps: eps}
		}
		return out
	}

	type videoCandidate struct {
		fileIdx  int
		normPath string
		baseName string
		parsed   *domain.ParsedMedia
		remapped bool
		skipped  bool
	}
	totalFiles := len(files)
	videos := make([]videoCandidate, 0, totalFiles)
	for i, f := range files {
		normPath := strings.ReplaceAll(strings.TrimSpace(f.Path), "\\", "/")
		ext := strings.ToLower(path.Ext(normPath))
		if !torrentVideoExts[ext] {
			out[i] = tvTorrentFileClassResult{Kind: tvFileAux}
			continue
		}
		lowPath := strings.ToLower(normPath)
		if strings.Contains(lowPath, "/sample/") || strings.HasPrefix(strings.ToLower(path.Base(normPath)), "sample") {
			out[i] = tvTorrentFileClassResult{Kind: tvFileAux}
			continue
		}
		if totalFiles > 1 && f.Size > 0 && f.Size < 5*1024*1024 {
			out[i] = tvTorrentFileClassResult{Kind: tvFileAux}
			continue
		}
		baseName := path.Base(normPath)
		var parsed *domain.ParsedMedia
		if rec != nil {
			parsed, _ = parseTorrentFileWithSubWords(ctx, rec, normPath, sub)
		}
		if parsed == nil {
			parsed = quickParseTVTorrentFile(baseName)
		}
		videos = append(videos, videoCandidate{
			fileIdx:  i,
			normPath: normPath,
			baseName: baseName,
			parsed:   parsed,
		})
	}
	if len(videos) == 0 {
		return out
	}

	subMedia := buildSubscribeMediaInfoForRemap(sub, nil)
	targetSeason := subscribeTargetSeasonPtr(sub)
	epGroup := subEpisodeGroupString(sub)
	var subID int64
	if sub != nil {
		subID = sub.ID
	}
	remapInputs := make([]domain.EpisodeRemapItemInput, len(videos))
	for vi, vc := range videos {
		remapInputs[vi] = domain.BuildEpisodeRemapItemInput(
			vi,
			vc.baseName,
			"",
			vc.normPath,
			vc.parsed,
			subMedia,
			subID,
			targetSeason,
			epGroup,
			"",
		)
	}
	remapOut := remapHook.InvokeEpisodeRemap(ctx, domain.EpisodeRemapHookInput{
		Scene: "subscribe",
		Items: remapInputs,
	})
	for _, r := range remapOut.Results {
		if r.Index < 0 || r.Index >= len(videos) || !r.Updated {
			continue
		}
		if r.Skip {
			videos[r.Index].skipped = true
			continue
		}
		applied := domain.ApplyEpisodeRemap(videos[r.Index].parsed, r, targetSeason)
		videos[r.Index].parsed = applied
		if applied != nil && applied.EpisodeRemapped {
			videos[r.Index].remapped = true
		}
	}

	for _, vc := range videos {
		if vc.skipped {
			out[vc.fileIdx] = tvTorrentFileClassResult{Kind: tvFileOtherSeason}
			continue
		}
		kind, eps := classifyTVTorrentFileFromParsed(vc.normPath, vc.baseName, vc.parsed, vc.remapped, sub)
		out[vc.fileIdx] = tvTorrentFileClassResult{Kind: kind, Eps: eps}
	}
	return out
}

func quickParseTVTorrentFile(baseName string) *domain.ParsedMedia {
	if m := reQuickFileSeasonEp.FindStringSubmatch(baseName); len(m) >= 3 {
		sNum, _ := strconv.Atoi(m[1])
		b, _ := strconv.Atoi(m[2])
		e := b
		if m[3] != "" {
			if e2, err := strconv.Atoi(m[3]); err == nil && e2 >= b && e2-b <= 200 {
				e = e2
			}
		}
		eps := make([]int, 0, e-b+1)
		for ep := b; ep <= e; ep++ {
			eps = append(eps, ep)
		}
		return &domain.ParsedMedia{
			IsFile:       true,
			OrgString:    baseName,
			Type:         domain.MediaTypeTV,
			BeginSeason:  &sNum,
			EndSeason:    &sNum,
			BeginEpisode: &b,
			EndEpisode:   &e,
			EpisodeList:  eps,
			TotalEpisode: len(eps),
		}
	}
	if m := reQuickFileEpOnly.FindStringSubmatch(baseName); len(m) >= 2 {
		b, _ := strconv.Atoi(m[1])
		e := b
		if m[2] != "" {
			if e2, err := strconv.Atoi(m[2]); err == nil && e2 >= b && e2-b <= 200 {
				e = e2
			}
		}
		eps := make([]int, 0, e-b+1)
		for ep := b; ep <= e; ep++ {
			eps = append(eps, ep)
		}
		return &domain.ParsedMedia{
			IsFile:       true,
			OrgString:    baseName,
			Type:         domain.MediaTypeTV,
			BeginEpisode: &b,
			EndEpisode:   &e,
			EpisodeList:  eps,
			TotalEpisode: len(eps),
		}
	}
	return nil
}

func classifyTVTorrentFileFromParsed(normPath, baseName string, parsed *domain.ParsedMedia, remapped bool, sub *SubscribeRecord) (tvTorrentFileClass, []int) {
	epSet := make(map[int]struct{})
	addEp := func(ep int) {
		if ep > 0 && ep <= 3000 {
			epSet[ep] = struct{}{}
		}
	}
	hasOffset := sub != nil && strings.TrimSpace(sub.EpisodeOffset) != "" && !remapped && (parsed == nil || !parsed.EpisodeRemapped)
	isS00Sub := sub != nil && isExplicitSpecialSeason(sub)
	targetSeasonMismatch := func(fileSeason int) bool {
		if sub == nil {
			return false
		}
		if sub.Season > 0 {
			if fileSeason == sub.Season {
				return false
			}
			if fileSeason == 1 && hasOffset && sub.Season >= 2 && !textExplicitlyMentionsSeason(normPath, 1) {
				return false
			}
			return true
		}
		if isS00Sub && fileSeason != 0 {
			return true
		}
		return false
	}

	matched := false
	if parsed != nil {
		if len(parsed.RemappedSeasonEpisodes) > 0 && sub != nil && (sub.Season > 0 || isS00Sub) {
			segEps, ok := parsed.RemappedSeasonEpisodes[sub.Season]
			if !ok {
				return tvFileOtherSeason, nil
			}
			for _, e := range segEps {
				addEp(e)
			}
			matched = len(epSet) > 0
		} else {
			if parsed.BeginSeason != nil && *parsed.BeginSeason >= 0 && targetSeasonMismatch(*parsed.BeginSeason) {
				return tvFileOtherSeason, nil
			}
			if len(parsed.EpisodeList) > 0 {
				for _, e := range parsed.EpisodeList {
					addEp(e)
				}
				matched = true
			} else if parsed.BeginEpisode != nil && *parsed.BeginEpisode > 0 {
				b := *parsed.BeginEpisode
				e := b
				if parsed.EndEpisode != nil && *parsed.EndEpisode >= b && *parsed.EndEpisode-b <= 200 {
					e = *parsed.EndEpisode
				}
				for i := b; i <= e; i++ {
					addEp(i)
				}
				matched = true
			}
		}
	}
	if !matched && !remapped {
		if m := reQuickFileSeasonEp.FindStringSubmatch(baseName); len(m) >= 3 {
			sNum, _ := strconv.Atoi(m[1])
			if targetSeasonMismatch(sNum) {
				return tvFileOtherSeason, nil
			}
			b, _ := strconv.Atoi(m[2])
			e := b
			if m[3] != "" {
				if e2, err := strconv.Atoi(m[3]); err == nil && e2 >= b && e2-b <= 200 {
					e = e2
				}
			}
			for i := b; i <= e; i++ {
				addEp(i)
			}
		} else if m := reQuickFileEpOnly.FindStringSubmatch(baseName); len(m) >= 2 {
			b, _ := strconv.Atoi(m[1])
			e := b
			if m[2] != "" {
				if e2, err := strconv.Atoi(m[2]); err == nil && e2 >= b && e2-b <= 200 {
					e = e2
				}
			}
			for i := b; i <= e; i++ {
				addEp(i)
			}
		}
	}
	if len(epSet) == 0 {
		return tvFileAux, nil
	}
	raw := make([]int, 0, len(epSet))
	for ep := range epSet {
		raw = append(raw, ep)
	}
	sort.Ints(raw)
	if hasOffset {
		mapped := applyEpisodeOffset(sub.EpisodeOffset, raw)
		if len(mapped) == 0 {
			return tvFileOtherSeason, nil
		}
		return tvFileTargetSeason, mapped
	}
	return tvFileTargetSeason, raw
}

func planPartialTVTorrentSkip(
	ctx context.Context,
	torrentBytes []byte,
	sub *SubscribeRecord,
	rec domain.MediaRecognizer,
	remapHook domain.EpisodeRemapHookInvoker,
	completedSet, missingSet map[int]bool,
	startEp int,
) *tvPartialSkipPlan {
	files, err := downloader.ExtractTorrentFiles(torrentBytes)
	if err != nil || len(files) <= 1 {
		return nil
	}
	entries := make([]tvTorrentFileEntry, len(files))
	for i, f := range files {
		entries[i] = tvTorrentFileEntry{Path: f.Path, Size: f.Size}
	}
	classified := classifyTVTorrentFilesBatch(ctx, entries, sub, rec, remapHook)
	excludedEps := make(map[int]struct{})
	wantedEps := make(map[int]struct{})
	excludedFiles := 0
	wantedFiles := 0
	for _, cRes := range classified {
		kind, eps := cRes.Kind, cRes.Eps
		if kind == tvFileOtherSeason || (kind == tvFileTargetSeason && isEpisodeFileFullyCovered(eps, completedSet, missingSet, startEp)) {
			excludedFiles++
			for _, ep := range eps {
				excludedEps[ep] = struct{}{}
			}
		} else {
			wantedFiles++
			for _, ep := range eps {
				wantedEps[ep] = struct{}{}
			}
		}
	}
	if excludedFiles == 0 || wantedFiles == 0 {
		return nil
	}
	excl := make([]int, 0, len(excludedEps))
	for ep := range excludedEps {
		excl = append(excl, ep)
	}
	sort.Ints(excl)
	want := make([]int, 0, len(wantedEps))
	for ep := range wantedEps {
		want = append(want, ep)
	}
	sort.Ints(want)
	return &tvPartialSkipPlan{
		excludedEpisodes: excl,
		wantedEpisodes:   want,
	}
}

func (d *DownloaderDispatcherAdapter) applyPartialWantedFiles(
	ctx context.Context,
	drv downloader.Downloader,
	hash string,
	sub *SubscribeRecord,
	completedSet, missingSet map[int]bool,
	startEp int,
) (wantedEpisodes []int, excludedCount int, wantedCount int, err error) {
	pollDelays := []time.Duration{
		0,
		150 * time.Millisecond,
		300 * time.Millisecond,
		500 * time.Millisecond,
		800 * time.Millisecond,
		1200 * time.Millisecond,
		1500 * time.Millisecond,
	}
	var (
		dlFiles []downloader.TorrentFile
		lastErr error
	)
	for _, delay := range pollDelays {
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, 0, 0, ctx.Err()
			case <-timer.C:
			}
		}
		files, ferr := drv.GetTorrentFiles(ctx, hash)
		if ferr != nil {
			lastErr = ferr
			continue
		}
		if len(files) > 0 {
			dlFiles = files
			break
		}
	}
	if len(dlFiles) == 0 {
		if lastErr != nil {
			return nil, 0, 0, lastErr
		}
		return nil, 0, 0, errors.New("等待下载器种子文件清单超时")
	}

	entries := make([]tvTorrentFileEntry, len(dlFiles))
	for i, f := range dlFiles {
		entries[i] = tvTorrentFileEntry{Path: f.Name, Size: f.Size}
	}
	classified := classifyTVTorrentFilesBatch(ctx, entries, sub, d.recognizer, d.episodeRemapHook)
	wantedIDs := make([]int, 0, len(dlFiles))
	unwantedIDs := make([]int, 0, len(dlFiles))
	wantedEpSet := make(map[int]struct{})
	for i, f := range dlFiles {
		kind, eps := classified[i].Kind, classified[i].Eps
		if kind == tvFileOtherSeason || (kind == tvFileTargetSeason && isEpisodeFileFullyCovered(eps, completedSet, missingSet, startEp)) {
			unwantedIDs = append(unwantedIDs, f.Index)
		} else {
			wantedIDs = append(wantedIDs, f.Index)
			for _, ep := range eps {
				wantedEpSet[ep] = struct{}{}
			}
		}
	}
	// 安全护栏：绝不允许把全部文件置为不下载
	if len(unwantedIDs) == 0 || len(wantedIDs) == 0 {
		return nil, 0, len(wantedIDs), nil
	}
	if err := drv.SetWantedFiles(ctx, hash, wantedIDs, unwantedIDs); err != nil {
		return nil, 0, 0, err
	}
	wantedEpisodes = make([]int, 0, len(wantedEpSet))
	for ep := range wantedEpSet {
		wantedEpisodes = append(wantedEpisodes, ep)
	}
	sort.Ints(wantedEpisodes)
	return wantedEpisodes, len(unwantedIDs), len(wantedIDs), nil
}

// appendMissingWantedFiles 对已存在于下载器中的整季包种子执行纯追加选集：
// 仅找出属于目标季缺集（未覆盖且在 MissingSet 中）且当前未勾选（!Wanted && Priority == 0）的文件，
// 调用 SetWantedFiles(wantedIDs, nil) 开启下载优先级，绝不降级或关闭任何已选文件。
func (d *DownloaderDispatcherAdapter) appendMissingWantedFiles(
	ctx context.Context,
	drv downloader.Downloader,
	hash string,
	sub *SubscribeRecord,
	completedSet, missingSet map[int]bool,
	startEp int,
) (wantedEpisodes []int, enabledCount int, err error) {
	if drv == nil || strings.TrimSpace(hash) == "" || len(missingSet) == 0 {
		return nil, 0, nil
	}
	dlFiles, ferr := drv.GetTorrentFiles(ctx, hash)
	if ferr != nil || len(dlFiles) == 0 {
		return nil, 0, ferr
	}
	_ = completedSet
	totalEp := 0
	if sub != nil && sub.TotalEpisode > 0 {
		totalEp = sub.TotalEpisode
	}
	entries := make([]tvTorrentFileEntry, len(dlFiles))
	for i, f := range dlFiles {
		entries[i] = tvTorrentFileEntry{Path: f.Name, Size: f.Size}
	}
	classified := classifyTVTorrentFilesBatch(ctx, entries, sub, d.recognizer, d.episodeRemapHook)
	toEnableIDs := make([]int, 0, len(dlFiles))
	wantedEpSet := make(map[int]struct{})
	for i, f := range dlFiles {
		// 已经勾选或已有优先级的文件绝对不动，仅补开被排除（!Wanted && Priority == 0）的缺集文件
		if f.Wanted || f.Priority > 0 {
			continue
		}
		kind, eps := classified[i].Kind, classified[i].Eps
		if kind != tvFileTargetSeason || len(eps) == 0 {
			continue
		}
		var matchedEps []int
		for _, ep := range eps {
			if ep <= 0 || !missingSet[ep] {
				continue
			}
			if startEp > 1 && ep < startEp {
				continue
			}
			if totalEp > 0 && ep > totalEp {
				continue
			}
			matchedEps = append(matchedEps, ep)
		}
		if len(matchedEps) == 0 {
			continue
		}
		toEnableIDs = append(toEnableIDs, f.Index)
		for _, ep := range matchedEps {
			wantedEpSet[ep] = struct{}{}
		}
	}
	if len(toEnableIDs) == 0 {
		return nil, 0, nil
	}
	if err := drv.SetWantedFiles(ctx, hash, toEnableIDs, nil); err != nil {
		return nil, 0, err
	}
	wantedEpisodes = make([]int, 0, len(wantedEpSet))
	for ep := range wantedEpSet {
		wantedEpisodes = append(wantedEpisodes, ep)
	}
	sort.Ints(wantedEpisodes)
	return wantedEpisodes, len(toEnableIDs), nil
}

func extractTVEpisodesFromTorrentBytes(ctx context.Context, torrentBytes []byte, sub *SubscribeRecord, rec domain.MediaRecognizer, remapHook domain.EpisodeRemapHookInvoker) []int {
	files, err := downloader.ExtractTorrentFiles(torrentBytes)
	if err != nil || len(files) == 0 {
		return nil
	}
	entries := make([]tvTorrentFileEntry, len(files))
	for i, f := range files {
		entries[i] = tvTorrentFileEntry{Path: f.Path, Size: f.Size}
	}
	classified := classifyTVTorrentFilesBatch(ctx, entries, sub, rec, remapHook)
	epSet := make(map[int]struct{})
	for _, cRes := range classified {
		if cRes.Kind != tvFileTargetSeason {
			continue
		}
		for _, ep := range cRes.Eps {
			epSet[ep] = struct{}{}
		}
	}
	if len(epSet) == 0 {
		return nil
	}
	out := make([]int, 0, len(epSet))
	for ep := range epSet {
		out = append(out, ep)
	}
	sort.Ints(out)
	return out
}

func parseEpisodesFallbackForHistory(ctx context.Context, rec domain.MediaRecognizer, title, desc string) []int {
	if rec == nil || strings.TrimSpace(title) == "" {
		return nil
	}
	pm, err := rec.Parse(ctx, title, desc, nil, false)
	if err != nil || pm == nil {
		return nil
	}
	if len(pm.EpisodeList) > 0 {
		return pm.EpisodeList
	}
	if pm.BeginEpisode != nil && *pm.BeginEpisode > 0 {
		b := *pm.BeginEpisode
		e := b
		if pm.EndEpisode != nil && *pm.EndEpisode >= b && *pm.EndEpisode-b <= 500 {
			e = *pm.EndEpisode
		}
		out := make([]int, 0, e-b+1)
		for i := b; i <= e; i++ {
			out = append(out, i)
		}
		return out
	}
	if pm.TotalEpisode > 0 && pm.TotalEpisode <= 500 {
		out := make([]int, 0, pm.TotalEpisode)
		for i := 1; i <= pm.TotalEpisode; i++ {
			out = append(out, i)
		}
		return out
	}
	return nil
}

// SetOnDownloadCanceled 注册下载取消/洗版删旧种回调，用于同步静默终止关联的在途整理任务。
func (d *DownloaderDispatcherAdapter) SetOnDownloadCanceled(fn func(downloadHash string)) {
	if d == nil {
		return
	}
	d.onDownloadCanceled = fn
}

func (d *DownloaderDispatcherAdapter) CancelDownload(ctx context.Context, downloaderName, downloadHash string, deleteFiles bool) error {
	normHash := downloader.NormalizeHash(downloadHash)
	if d.mgr == nil || normHash == "" {
		return nil
	}
	drv, err := d.mgr.Get(downloaderName)
	if err != nil {
		return err
	}
	targetHash := normHash
	if _, matchedHash, found, ferr := downloader.FindTorrentInDriver(ctx, drv, normHash); ferr == nil && found && matchedHash != "" {
		targetHash = matchedHash
	}
	// 先确认下载器旧种成功删除，再触发关联在途整理任务静默取消，防止删种失败导致状态撕裂或遗留孤儿种子
	if _, err = drv.RemoveTorrents(ctx, []string{targetHash}, deleteFiles); err != nil {
		return err
	}
	if d.onDownloadCanceled != nil {
		d.onDownloadCanceled(normHash)
		if !strings.EqualFold(targetHash, normHash) {
			d.onDownloadCanceled(targetHash)
		}
	}
	return nil
}

func (d *DownloaderDispatcherAdapter) ListActiveDownloads(ctx context.Context) ([]StalledDownloadItem, error) {
	if d.mgr == nil {
		return nil, nil
	}
	var out []StalledDownloadItem
	for _, name := range d.mgr.ListNames() {
		items, err := d.mgr.ListTorrents(ctx, name, downloader.ListFilter{
			Tags: d.mgr.RequiredTags(),
		})
		if err != nil {
			continue
		}
		for _, it := range items {
			if it.IsCompleted || it.IsPaused || isPausedDownloadState(it.State) {
				continue
			}
			var addedAt time.Time
			if it.AddedOn > 0 {
				addedAt = time.Unix(it.AddedOn, 0).UTC()
			}
			out = append(out, StalledDownloadItem{
				Downloader:   name,
				DownloadHash: strings.ToLower(strings.TrimSpace(it.Hash)),
				Title:        it.Name,
				Progress:     it.Progress / 100.0,
				AddedAt:      addedAt,
				State:        it.State,
				IsPaused:     it.IsPaused,
			})
		}
	}
	return out, nil
}

func toIntAny(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		i, _ := strconv.Atoi(x)
		return i
	}
	return 0
}

func buildMediaSearchFallbacks(keyword string) []string {
	kw := strings.TrimSpace(keyword)
	if kw == "" {
		return nil
	}
	var out []string
	seen := map[string]bool{strings.ToLower(kw): true}
	add := func(cand string) {
		cand = strings.TrimSpace(cand)
		if len([]rune(cand)) < 2 {
			return
		}
		low := strings.ToLower(cand)
		if !seen[low] {
			seen[low] = true
			out = append(out, cand)
		}
	}

	// 1. 逗号/冒号/竖线/ampersand 等复合长副标题优先截断主标题重试
	for _, sep := range []string{"，", ",", "&", "＆", "：", ":", " / ", "/"} {
		if idx := strings.Index(kw, sep); idx > 0 {
			add(kw[:idx])
		}
	}

	// 2. 混合拉丁字母 + CJK（如 "Biong Biong 地球娱乐室"）拆出纯 CJK 主段与 ASCII 前缀
	var asciiBuf, cjkBuf strings.Builder
	for _, r := range kw {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			cjkBuf.WriteRune(r)
		} else if r <= unicode.MaxASCII {
			asciiBuf.WriteRune(r)
		}
	}
	cjkPart := strings.TrimSpace(cjkBuf.String())
	asciiPart := strings.TrimSpace(asciiBuf.String())
	if cjkPart != "" && asciiPart != "" {
		add(cjkPart)
		// 对 CJK 部分进一步按空格拆分首个高辨识词组（如 "物语系列"）
		if fields := strings.Fields(kw); len(fields) > 1 {
			for _, f := range fields {
				for _, r := range f {
					if unicode.Is(unicode.Han, r) {
						add(f)
						break
					}
				}
			}
		}
		add(asciiPart)
	}
	return out
}

func normalizeMediaTitleForRank(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func rankMediaSearchItems(keyword string, items []domain.MediaInfo) {
	normKW := normalizeMediaTitleForRank(keyword)
	if normKW == "" || len(items) < 2 {
		return
	}
	scoreItem := func(it domain.MediaInfo) float64 {
		bestTitleScore := 0.0
		for _, rawTitle := range []string{it.Title, it.OriginalTitle, it.EnTitle} {
			nt := normalizeMediaTitleForRank(rawTitle)
			if nt == "" {
				continue
			}
			switch {
			case nt == normKW:
				if bestTitleScore < 1000 {
					bestTitleScore = 1000
				}
			case strings.HasPrefix(nt, normKW):
				if bestTitleScore < 200 {
					bestTitleScore = 200
				}
			case strings.Contains(nt, normKW):
				if bestTitleScore < 80 {
					bestTitleScore = 80
				}
			}
		}
		vc := it.VoteCount
		if vc < 0 {
			vc = 0
		}
		pop := math.Log10(float64(vc)+1.0)*50.0 + it.VoteAverage*5.0
		return bestTitleScore + pop
	}
	sort.SliceStable(items, func(i, j int) bool {
		return scoreItem(items[i]) > scoreItem(items[j])
	})
}
