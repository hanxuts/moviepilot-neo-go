package chain

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

// ==================== DBSiteRepository ====================

// DBSiteRepository 直连存量 site 与 siteuserdata 表，实现 chain.SiteRepository 与 SiteAutoSyncRepository。
type DBSiteRepository struct {
	db       *db.DB
	regMu    sync.RWMutex
	registry *indexer.BundleRegistry
	writeMu  sync.Mutex
}

// NewDBSiteRepository 创建基于 internal/db 的站点仓库适配器（按需加载内置 bundle，避免重复解包，动态感知热更公开站）。
func NewDBSiteRepository(database *db.DB) *DBSiteRepository {
	return &DBSiteRepository{
		db: database,
	}
}

// WithBundleRegistry 允许显式注入带热更覆盖的 BundleRegistry 以动态识别公开站与站点别名组。
func (r *DBSiteRepository) WithBundleRegistry(reg *indexer.BundleRegistry) *DBSiteRepository {
	if reg == nil {
		return r
	}
	r.regMu.Lock()
	r.registry = reg
	r.regMu.Unlock()
	return r
}

func (r *DBSiteRepository) getRegistry() *indexer.BundleRegistry {
	r.regMu.RLock()
	reg := r.registry
	r.regMu.RUnlock()
	if reg != nil {
		return reg
	}
	r.regMu.Lock()
	defer r.regMu.Unlock()
	if r.registry != nil {
		return r.registry
	}
	if loaded, err := indexer.NewBundleRegistry(""); err == nil {
		r.registry = loaded
	}
	return r.registry
}

// ListAllSites 返回全部站点配置（含停用站点），供 CookieCloud 同步判重与停用站凭据更新。
func (r *DBSiteRepository) ListAllSites(ctx context.Context) ([]indexer.RuntimeSiteConfig, error) {
	rows, err := r.db.ListSites(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]indexer.RuntimeSiteConfig, 0, len(rows))
	for _, row := range rows {
		out = append(out, r.siteRowToRuntimeConfig(row))
	}
	return out, nil
}

func (r *DBSiteRepository) siteRowToRuntimeConfig(row db.SiteRow) indexer.RuntimeSiteConfig {
	cfg := indexer.RuntimeSiteConfig{
		ID:            row.ID,
		Name:          row.Name,
		Domain:        row.Domain,
		URL:           row.URL,
		Pri:           row.Pri,
		RSS:           row.RSS,
		Cookie:        row.Cookie,
		UA:            row.UA,
		APIKey:        row.APIKey,
		Token:         row.Token,
		Proxy:         row.Proxy != 0,
		Filter:        row.Filter,
		Render:        row.Render != 0,
		Public:        row.Public != 0,
		LimitInterval: row.LimitInterval,
		LimitCount:    row.LimitCount,
		LimitSeconds:  row.LimitSeconds,
		Timeout:       row.Timeout,
		IsActive:      row.IsActive,
		Downloader:    row.Downloader,
	}
	if !cfg.Public {
		if reg := r.getRegistry(); reg != nil {
			if reg.IsCatalogSitePublic(firstNonEmptyStr(cfg.Domain, cfg.URL)) ||
				(cfg.URL != "" && reg.IsCatalogSitePublic(cfg.URL)) {
				cfg.Public = true
			}
		}
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15
	}
	return cfg
}

func (r *DBSiteRepository) ListActiveSites(ctx context.Context) ([]indexer.RuntimeSiteConfig, error) {
	rows, err := r.db.ListSites(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]indexer.RuntimeSiteConfig, 0, len(rows))
	for _, row := range rows {
		if !row.IsActive {
			continue
		}
		out = append(out, r.siteRowToRuntimeConfig(row))
	}
	return out, nil
}

// CreateSiteFromCookieCloud 持锁查重后新增站点记录（防并发写重，并通过聚合 SQL 原子顺延优先级）。
func (r *DBSiteRepository) CreateSiteFromCookieCloud(ctx context.Context, site indexer.RuntimeSiteConfig) (int64, error) {
	r.writeMu.Lock()
	defer r.writeMu.Unlock()

	newDom := indexer.NormalizeDomain(firstNonEmptyStr(site.Domain, site.URL))
	newURLHost := indexer.NormalizeDomain(site.URL)
	reg := r.getRegistry()
	var newGroupKey string
	if reg != nil {
		if def, ok := reg.MatchCatalogSite(firstNonEmptyStr(newDom, newURLHost)); ok {
			newGroupKey = indexer.CatalogGroupKey(def)
		}
	}

	if existingRows, err := r.db.ListSites(ctx); err == nil {
		for _, ex := range existingRows {
			exDom := indexer.NormalizeDomain(firstNonEmptyStr(ex.Domain, ex.URL))
			exURLHost := indexer.NormalizeDomain(ex.URL)
			if newDom != "" && (exDom == newDom || exURLHost == newDom) {
				return 0, fmt.Errorf("站点域名 %s 已存在", newDom)
			}
			if newURLHost != "" && (exDom == newURLHost || exURLHost == newURLHost) {
				return 0, fmt.Errorf("站点域名 %s 已存在", newURLHost)
			}
			if newGroupKey != "" && reg != nil {
				if exDef, ok := reg.MatchCatalogSite(firstNonEmptyStr(exDom, exURLHost)); ok && indexer.CatalogGroupKey(exDef) == newGroupKey {
					return 0, fmt.Errorf("站点 %s（同站别名）已存在", firstNonEmptyStr(newDom, newURLHost))
				}
			}
		}
	}

	pri := site.Pri
	if pri <= 0 {
		var nextPri int
		if err := r.db.QueryRow(ctx, `SELECT COALESCE(MAX(pri), 0) + 1 FROM site`).Scan(&nextPri); err == nil && nextPri > 0 {
			pri = nextPri
		} else {
			pri = 1
		}
	}
	timeout := site.Timeout
	if timeout <= 0 {
		timeout = 15
	}
	proxyFlag := 0
	if site.Proxy {
		proxyFlag = 1
	}
	renderFlag := 0
	if site.Render {
		renderFlag = 1
	}
	pub := 0
	if site.Public {
		pub = 1
	}
	saved, err := r.db.UpsertSite(ctx, &db.SiteRow{
		Name:          strings.TrimSpace(site.Name),
		Domain:        firstNonEmptyStr(newDom, site.Domain),
		URL:           strings.TrimSpace(site.URL),
		Pri:           pri,
		RSS:           site.RSS,
		Cookie:        site.Cookie,
		UA:            site.UA,
		APIKey:        site.APIKey,
		Token:         site.Token,
		Proxy:         proxyFlag,
		Filter:        site.Filter,
		Render:        renderFlag,
		Public:        pub,
		LimitInterval: site.LimitInterval,
		LimitCount:    site.LimitCount,
		LimitSeconds:  site.LimitSeconds,
		Timeout:       timeout,
		IsActive:      site.IsActive,
		Downloader:    site.Downloader,
	})
	if err != nil {
		return 0, err
	}
	return saved.ID, nil
}

func (r *DBSiteRepository) UpdateSiteCredentials(ctx context.Context, siteID int64, cookie, ua string) error {
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	_, err := r.db.Exec(ctx, `UPDATE site SET cookie = ?, ua = ?, lst_mod_date = ? WHERE id = ?`, cookie, ua, nowStr, siteID)
	return err
}

// UpdateSiteFromCookieCloud 更新已存在停用站点的 Cookie、UA 与代理标记（保留其停用状态与其余配置）。
func (r *DBSiteRepository) UpdateSiteFromCookieCloud(ctx context.Context, siteID int64, cookie, ua string, proxy bool) error {
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	proxyFlag := 0
	if proxy {
		proxyFlag = 1
	}
	_, err := r.db.Exec(ctx, `UPDATE site SET cookie = ?, ua = ?, proxy = ?, lst_mod_date = ? WHERE id = ?`, cookie, ua, proxyFlag, nowStr, siteID)
	return err
}

// UpdateSiteRSS 更新站点的 RSS 订阅地址（供 CookieCloud 自动补全全资源 RSS 落库使用）。
func (r *DBSiteRepository) UpdateSiteRSS(ctx context.Context, siteID int64, rss string) error {
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	_, err := r.db.Exec(ctx, `UPDATE site SET rss = ?, lst_mod_date = ? WHERE id = ?`, strings.TrimSpace(rss), nowStr, siteID)
	return err
}

func (r *DBSiteRepository) SaveSiteUserData(ctx context.Context, data *indexer.SiteUserData) error {
	if data == nil {
		return nil
	}
	now := data.UpdatedAt
	if now.IsZero() {
		now = time.Now()
	}
	// 严格兼容存量 siteuserdata.seeding_info 表存 JSON 对象 {} 约束
	seedingJSON, _ := json.Marshal(data.SeedingInfoDBMap())
	var unreadContents any
	if len(data.MessageUnreadContents) > 0 {
		if b, err := json.Marshal(data.MessageUnreadContents); err == nil {
			unreadContents = string(b)
		}
	}
	userIDArg := r.db.SiteUserDataUserIDArg(ctx, data.UserID)
	_, err := r.db.Exec(ctx, `
		INSERT INTO siteuserdata (
			domain, name, username, userid, user_level, join_at, bonus,
			upload, download, ratio, seeding, leeching, seeding_size, leeching_size,
			seeding_info, message_unread, message_unread_contents, err_msg, updated_day, updated_time
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		data.Domain, data.SiteName, data.Username, userIDArg, data.UserLevel, data.JoinAt, data.Bonus,
		float64(data.Upload), float64(data.Download), data.Ratio, float64(data.Seeding), float64(data.Leeching),
		float64(data.SeedingSize), float64(data.LeechingSize), string(seedingJSON), data.MessageUnread, unreadContents, data.ErrMsg,
		now.Format("2006-01-02"), now.Format("15:04:05"),
	)
	return err
}

const siteMessageStateConfigKey = "SiteMessageSentState"

// LoadSiteMessageState 从 systemconfig 读取持久化的站点站内信去重基线状态。
func (r *DBSiteRepository) LoadSiteMessageState(ctx context.Context) (*SiteMessageState, error) {
	if r == nil || r.db == nil {
		return newEmptySiteMessageState(), nil
	}
	raw, ok, err := r.db.GetConfig(ctx, siteMessageStateConfigKey)
	if err != nil || !ok || raw == nil {
		return newEmptySiteMessageState(), err
	}
	b, merr := json.Marshal(raw)
	if merr != nil {
		return newEmptySiteMessageState(), merr
	}
	var st SiteMessageState
	if uerr := json.Unmarshal(b, &st); uerr != nil {
		return newEmptySiteMessageState(), uerr
	}
	if st.Domains == nil {
		st.Domains = make(map[string]*SiteDomainMessageState)
	}
	for _, ds := range st.Domains {
		if ds != nil && ds.Seen == nil {
			ds.Seen = make(map[string]int64)
		}
	}
	return &st, nil
}

// SaveSiteMessageState 将站点站内信去重基线状态原子写回 systemconfig。
func (r *DBSiteRepository) SaveSiteMessageState(ctx context.Context, state *SiteMessageState) error {
	if r == nil || r.db == nil || state == nil {
		return nil
	}
	return r.db.SetConfig(ctx, siteMessageStateConfigKey, state)
}

// ==================== DBSubscribeRepository ====================

// DBSubscribeRepository 直连存量 subscribe / subscribehistory / downloadfailure 表（零改列），实现 chain.SubscribeRepository。
type DBSubscribeRepository struct {
	db *db.DB

	pgTypeMu                  sync.Mutex
	pgHistBestVerFullResolved bool
	pgHistBestVerFullIsText   bool
	pgHistBestVerFullIsBool   bool

	compactDecMu    sync.RWMutex
	compactDecCache map[int64]*SubscribeDecisionHistory
	compactDecGen   uint64
}

// NewDBSubscribeRepository 创建基于 internal/db 的订阅仓库适配器。
func NewDBSubscribeRepository(database *db.DB) *DBSubscribeRepository {
	return &DBSubscribeRepository{
		db:              database,
		compactDecCache: make(map[int64]*SubscribeDecisionHistory),
	}
}

func compactDecisionFromFull(h *SubscribeDecisionHistory) *SubscribeDecisionHistory {
	if h == nil {
		return nil
	}
	cp := &SubscribeDecisionHistory{
		HoldMode: h.HoldMode,
	}
	if len(h.Rounds) > 0 {
		cp.Rounds = make([]DecisionRoundSummary, len(h.Rounds))
		for i, r := range h.Rounds {
			r.Candidates = nil
			r.transientFailedFingerprints = nil
			cp.Rounds[i] = r
		}
	}
	return cp
}

func cloneCompactDecisionHistory(h *SubscribeDecisionHistory) *SubscribeDecisionHistory {
	if h == nil {
		return nil
	}
	cp := &SubscribeDecisionHistory{
		HoldMode: h.HoldMode,
	}
	if len(h.Rounds) > 0 {
		cp.Rounds = make([]DecisionRoundSummary, len(h.Rounds))
		copy(cp.Rounds, h.Rounds)
	}
	return cp
}

func parseCompactDecisionSummaryJSON(raw string) *SubscribeDecisionHistory {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var compact compactDecisionHistoryStruct
	if json.Unmarshal([]byte(trimmed), &compact) != nil {
		return nil
	}
	hist := &SubscribeDecisionHistory{
		HoldMode: compact.HoldMode,
	}
	if len(compact.Rounds) > 0 {
		hist.Rounds = make([]DecisionRoundSummary, len(compact.Rounds))
		for i, r := range compact.Rounds {
			hist.Rounds[i] = DecisionRoundSummary{
				RoundID:            r.RoundID,
				Trigger:            r.Trigger,
				Timestamp:          r.Timestamp,
				TotalFound:         r.TotalFound,
				SelectedCount:      r.SelectedCount,
				RejectedL1Count:    r.RejectedL1Count,
				RejectedBlacklist:  r.RejectedBlacklist,
				CoveredInFlight:    r.CoveredInFlight,
				CoveredExisting:    r.CoveredExisting,
				DeltaInsufficient:  r.DeltaInsufficient,
				FoldedBySeasonPack: r.FoldedBySeasonPack,
				SeasonPackUsed:     r.SeasonPackUsed,
				SkipReason:         r.SkipReason,
			}
		}
	}
	return hist
}

func (r *DBSubscribeRepository) setCompactDecisionCache(id int64, h *SubscribeDecisionHistory) {
	if r == nil || id <= 0 {
		return
	}
	compact := compactDecisionFromFull(h)
	r.compactDecMu.Lock()
	r.compactDecGen++
	if r.compactDecCache == nil {
		r.compactDecCache = make(map[int64]*SubscribeDecisionHistory)
	}
	r.compactDecCache[id] = compact
	r.compactDecMu.Unlock()
}

func (r *DBSubscribeRepository) deleteCompactDecisionCache(id int64) {
	if r == nil || id <= 0 {
		return
	}
	r.compactDecMu.Lock()
	r.compactDecGen++
	delete(r.compactDecCache, id)
	r.compactDecMu.Unlock()
}

// InvalidateCompactDecisionCache 在绕过 Repository 直接删除订阅时主动失效紧凑决策摘要缓存。
func (r *DBSubscribeRepository) InvalidateCompactDecisionCache(id int64) {
	r.deleteCompactDecisionCache(id)
}

// ClearCompactDecisionCache 清空全部紧凑决策摘要缓存（供全局缓存清理调用）。
func (r *DBSubscribeRepository) ClearCompactDecisionCache() {
	if r == nil {
		return
	}
	r.compactDecMu.Lock()
	r.compactDecGen++
	clear(r.compactDecCache)
	r.compactDecMu.Unlock()
}

// GetSubscribeCompactDecision 优先命中内存紧凑决策摘要缓存，未命中时仅按单行读取并解析 decision_summary 列。
func (r *DBSubscribeRepository) GetSubscribeCompactDecision(ctx context.Context, id int64) (*SubscribeDecisionHistory, error) {
	if r == nil || r.db == nil || id <= 0 {
		return nil, nil
	}
	r.compactDecMu.RLock()
	if cached, ok := r.compactDecCache[id]; ok {
		cp := cloneCompactDecisionHistory(cached)
		r.compactDecMu.RUnlock()
		return cp, nil
	}
	snapGen := r.compactDecGen
	r.compactDecMu.RUnlock()

	var decSumRaw sql.NullString
	err := r.db.QueryRow(ctx, `SELECT decision_summary FROM subscribe WHERE id = ? LIMIT 1`, id).Scan(&decSumRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var h *SubscribeDecisionHistory
	if decSumRaw.Valid {
		h = parseCompactDecisionSummaryJSON(decSumRaw.String)
	}
	r.compactDecMu.Lock()
	if r.compactDecGen == snapGen {
		if r.compactDecCache == nil {
			r.compactDecCache = make(map[int64]*SubscribeDecisionHistory)
		}
		if _, exists := r.compactDecCache[id]; !exists {
			r.compactDecCache[id] = h
		}
	}
	r.compactDecMu.Unlock()
	return cloneCompactDecisionHistory(h), nil
}

const subscribeSelectCols = `
	id, name, year, type, keyword, tmdbid, imdbid, doubanid, bangumiid, media_source, media_id, season,
	poster, backdrop, description, vote, custom_words,
	total_episode, start_episode, lack_episode, note, state, last_update, date,
	username, sites, downloader, best_version, best_version_full, current_priority,
	episode_priority, version_rules, version_progress, decision_summary, version_mode,
	save_path, search_imdbid, skip_library_check, include_variants, include_variant_types,
	include, exclude, quality, resolution, effect, media_category, filter_groups, episode_group`

// subscribeLiteSelectCols 省略巨型 decision_summary JSON 列，供定时任务、RSS 匹配、日历、入库回消等无需决策明细的路径零开销读取。
const subscribeLiteSelectCols = `
	id, name, year, type, keyword, tmdbid, imdbid, doubanid, bangumiid, media_source, media_id, season,
	poster, backdrop, description, vote, custom_words,
	total_episode, start_episode, lack_episode, note, state, last_update, date,
	username, sites, downloader, best_version, best_version_full, current_priority,
	episode_priority, version_rules, version_progress, version_mode,
	save_path, search_imdbid, skip_library_check, include_variants, include_variant_types,
	include, exclude, quality, resolution, effect, media_category, filter_groups, episode_group`

type subscribeScanMode int

const (
	subscribeScanFull subscribeScanMode = iota
	subscribeScanLite
	subscribeScanCompactDecision
)

// compactDecisionRoundStruct 跳过巨型 candidates 数组反序列化，仅供列表视图卡片展示轮次计数与统计摘要。
type compactDecisionRoundStruct struct {
	RoundID            string    `json:"round_id"`
	Trigger            string    `json:"trigger"`
	Timestamp          time.Time `json:"timestamp"`
	TotalFound         int       `json:"total_found"`
	SelectedCount      int       `json:"selected_count"`
	RejectedL1Count    int       `json:"rejected_l1_count"`
	RejectedBlacklist  int       `json:"rejected_blacklist_count"`
	CoveredInFlight    int       `json:"covered_inflight_count"`
	CoveredExisting    int       `json:"covered_existing_count"`
	DeltaInsufficient  int       `json:"delta_insufficient_count"`
	FoldedBySeasonPack int       `json:"folded_by_season_pack_count"`
	SeasonPackUsed     bool      `json:"season_pack_used,omitempty"`
	SkipReason         string    `json:"skip_reason,omitempty"`
}

type compactDecisionHistoryStruct struct {
	Rounds   []compactDecisionRoundStruct `json:"rounds"`
	HoldMode bool                         `json:"hold_mode,omitempty"`
}

func extractIntSliceFromAny(raw any) []int {
	arr, ok := raw.([]any)
	if !ok || len(arr) == 0 {
		return nil
	}
	out := make([]int, 0, len(arr))
	for _, item := range arr {
		out = append(out, toIntAny(item))
	}
	return out
}

func extractIntSliceMapFromAny(raw any) map[string][]int {
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out := make(map[string][]int, len(m))
	for k, v := range m {
		if arr, ok := v.([]any); ok {
			eps := make([]int, 0, len(arr))
			for _, item := range arr {
				eps = append(eps, toIntAny(item))
			}
			out[k] = eps
		} else if v == nil {
			out[k] = nil
		}
	}
	return out
}

func extractIntStringMapFromAny(raw any) map[int]string {
	m, ok := raw.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out := make(map[int]string, len(m))
	for k, v := range m {
		if n, err := strconv.Atoi(strings.TrimSpace(k)); err == nil {
			if s, ok := v.(string); ok {
				out[n] = s
			}
		}
	}
	return out
}

func scanSubscribeRow(row interface{ Scan(...any) error }) (*SubscribeRecord, error) {
	return scanSubscribeRowWithMode(row, subscribeScanFull)
}

func scanSubscribeRowWithMode(row interface{ Scan(...any) error }, mode subscribeScanMode) (*SubscribeRecord, error) {
	var (
		rec                                                                                                  SubscribeRecord
		year, mtype, keyword, imdb, douban, mediaSource, mediaID, poster, backdrop, desc, customWords        sql.NullString
		noteRaw, lastUpdate, createdDate, username, sitesRaw, downloader                                     sql.NullString
		epPriRaw, verRulesRaw, verProgRaw, decSumRaw, verMode, savePath, incVarTypesRaw                      sql.NullString
		inc, exc, qual, res, eff, mediaCat, filterGroupsRaw, epGroup                                         sql.NullString
		tmdbID, bangumiID, season, totalEp, startEp, lackEp, bestVer, bestVerFull, curPri, searchIMDB, skipL sql.NullInt64
		incVar                                                                                               sql.NullInt64
		vote                                                                                                 sql.NullFloat64
		err                                                                                                  error
	)
	if mode == subscribeScanLite {
		err = row.Scan(
			&rec.ID, &rec.Name, &year, &mtype, &keyword, &tmdbID, &imdb, &douban, &bangumiID, &mediaSource, &mediaID, &season,
			&poster, &backdrop, &desc, &vote, &customWords,
			&totalEp, &startEp, &lackEp, &noteRaw, &rec.State, &lastUpdate, &createdDate,
			&username, &sitesRaw, &downloader, &bestVer, &bestVerFull, &curPri,
			&epPriRaw, &verRulesRaw, &verProgRaw, &verMode,
			&savePath, &searchIMDB, &skipL, &incVar, &incVarTypesRaw,
			&inc, &exc, &qual, &res, &eff, &mediaCat, &filterGroupsRaw, &epGroup,
		)
	} else {
		err = row.Scan(
			&rec.ID, &rec.Name, &year, &mtype, &keyword, &tmdbID, &imdb, &douban, &bangumiID, &mediaSource, &mediaID, &season,
			&poster, &backdrop, &desc, &vote, &customWords,
			&totalEp, &startEp, &lackEp, &noteRaw, &rec.State, &lastUpdate, &createdDate,
			&username, &sitesRaw, &downloader, &bestVer, &bestVerFull, &curPri,
			&epPriRaw, &verRulesRaw, &verProgRaw, &decSumRaw, &verMode,
			&savePath, &searchIMDB, &skipL, &incVar, &incVarTypesRaw,
			&inc, &exc, &qual, &res, &eff, &mediaCat, &filterGroupsRaw, &epGroup,
		)
	}
	if err != nil {
		return nil, err
	}
	rec.Year = year.String
	rec.Type = domain.NormalizeMediaType(mtype.String)
	rec.Keyword = keyword.String
	rec.TMDBID = int(tmdbID.Int64)
	rec.IMDBID = imdb.String
	rec.DoubanID = douban.String
	rec.BangumiID = int(bangumiID.Int64)
	rec.MediaSource = mediaSource.String
	rec.MediaID = mediaID.String
	NormalizeSubscribeMediaIdentity(&rec)
	rec.Season = int(season.Int64)
	rec.Poster = poster.String
	rec.Backdrop = backdrop.String
	rec.Description = desc.String
	rec.Vote = vote.Float64
	rec.CustomWords = customWords.String
	rec.TotalEpisode = int(totalEp.Int64)
	rec.StartEpisode = int(startEp.Int64)
	rec.LackEpisode = int(lackEp.Int64)
	rec.LastUpdate = lastUpdate.String
	rec.Date = createdDate.String
	rec.Username = username.String
	rec.Downloader = downloader.String
	rec.BestVersion = bestVer.Int64 != 0
	rec.BestVersionFull = bestVerFull.Int64 != 0
	rec.CurrentPriority = int(curPri.Int64)
	rec.VersionMode = verMode.String
	rec.SavePath = savePath.String
	rec.SearchIMDBID = searchIMDB.Int64 != 0
	rec.SkipLibraryCheck = skipL.Int64 != 0
	rec.IncludeVariants = incVar.Int64 != 0
	rec.Include = inc.String
	rec.Exclude = exc.String
	rec.Quality = qual.String
	rec.Resolution = res.String
	rec.Effect = eff.String
	rec.MediaCategory = mediaCat.String
	if epGroup.Valid {
		v := epGroup.String
		rec.EpisodeGroup = &v
	}

	unmarshalNullJSON(sitesRaw, &rec.Sites)
	unmarshalNullJSON(epPriRaw, &rec.EpisodePriority)
	unmarshalNullJSON(verRulesRaw, &rec.VersionRules)
	unmarshalNullJSON(verProgRaw, &rec.VersionProgress)
	unmarshalNullJSON(incVarTypesRaw, &rec.IncludeVariantTypes)
	unmarshalNullJSON(filterGroupsRaw, &rec.FilterGroups)
	if mode != subscribeScanLite && decSumRaw.Valid && strings.TrimSpace(decSumRaw.String) != "" {
		if mode == subscribeScanCompactDecision {
			var compact compactDecisionHistoryStruct
			if json.Unmarshal([]byte(decSumRaw.String), &compact) == nil {
				hist := &SubscribeDecisionHistory{
					HoldMode: compact.HoldMode,
				}
				if len(compact.Rounds) > 0 {
					hist.Rounds = make([]DecisionRoundSummary, len(compact.Rounds))
					for i, r := range compact.Rounds {
						hist.Rounds[i] = DecisionRoundSummary{
							RoundID:            r.RoundID,
							Trigger:            r.Trigger,
							Timestamp:          r.Timestamp,
							TotalFound:         r.TotalFound,
							SelectedCount:      r.SelectedCount,
							RejectedL1Count:    r.RejectedL1Count,
							RejectedBlacklist:  r.RejectedBlacklist,
							CoveredInFlight:    r.CoveredInFlight,
							CoveredExisting:    r.CoveredExisting,
							DeltaInsufficient:  r.DeltaInsufficient,
							FoldedBySeasonPack: r.FoldedBySeasonPack,
							SeasonPackUsed:     r.SeasonPackUsed,
							SkipReason:         r.SkipReason,
						}
					}
				}
				rec.DecisionSummary = hist
			}
		} else {
			var hist SubscribeDecisionHistory
			if json.Unmarshal([]byte(decSumRaw.String), &hist) == nil {
				rec.DecisionSummary = &hist
			}
		}
	}
	if noteRaw.Valid && strings.TrimSpace(noteRaw.String) != "" {
		trimmedNote := strings.TrimSpace(noteRaw.String)
		// 兼容存量 Python note 列为 JSON 数组 [1,2,3]（已存在/已完成集数）
		if strings.HasPrefix(trimmedNote, "[") {
			var epArr []int
			if json.Unmarshal([]byte(trimmedNote), &epArr) == nil {
				rec.CompletedEpisodes = epArr
			} else {
				var anyArr []any
				if json.Unmarshal([]byte(trimmedNote), &anyArr) == nil {
					for _, item := range anyArr {
						if n := toIntAny(item); n > 0 {
							rec.CompletedEpisodes = appendUniqueInt(rec.CompletedEpisodes, n)
						}
					}
				}
			}
		} else {
			var noteObj map[string]any
			if json.Unmarshal([]byte(trimmedNote), &noteObj) == nil && noteObj != nil {
				rec.Note = noteObj
				if h, ok := noteObj["hold_for_best_version"].(bool); ok {
					rec.HoldForBestVersion = h
				}
				if r, ok := noteObj["replace_old_on_upgrade"].(bool); ok {
					rec.ReplaceOldOnUpgrade = r
				} else if rn, ok := noteObj["replace_old_on_upgrade"].(float64); ok {
					rec.ReplaceOldOnUpgrade = rn != 0
				}
				if b, ok := noteObj["backfill_on_first_download"].(bool); ok {
					rec.BackfillOnFirstDL = b
				}
				if d, ok := noteObj["upgrade_min_delta"].(float64); ok {
					rec.UpgradeMinDelta = int(d)
				}
				if un, ok := noteObj["user_note"].(string); ok {
					rec.UserNote = un
				}
				if rg, ok := noteObj["release_group"].(string); ok {
					rec.ReleaseGroup = strings.TrimSpace(rg)
				}
				if eo, ok := noteObj["episode_offset"].(string); ok {
					rec.EpisodeOffset = strings.TrimSpace(eo)
				}
				if ts, ok := noteObj["target_storage"].(string); ok {
					rec.TargetStorage = strings.TrimSpace(ts)
				}
				if mte, ok := noteObj["manual_total_episode"].(bool); ok {
					rec.ManualTotalEpisode = mte
				} else if mten, ok := noteObj["manual_total_episode"].(float64); ok {
					rec.ManualTotalEpisode = mten != 0
				}
				if rawMissing, ok := noteObj["missing_episodes"]; ok {
					rec.MissingEpisodes = extractIntSliceMapFromAny(rawMissing)
				}
				if rawComp, ok := noteObj["completed_episodes"]; ok {
					rec.CompletedEpisodes = extractIntSliceFromAny(rawComp)
				}
				if rawCompVar, ok := noteObj["completed_variants"]; ok {
					rec.CompletedVariants = extractIntSliceMapFromAny(rawCompVar)
				}
				if rawRel, ok := noteObj["existing_rel_paths"]; ok {
					rec.ExistingRelPaths = extractIntStringMapFromAny(rawRel)
				}
			} else {
				// 兼容存量纯文本备注
				rec.UserNote = trimmedNote
			}
		}
	}
	return &rec, nil
}

func (r *DBSubscribeRepository) GetSubscribe(ctx context.Context, id int64) (*SubscribeRecord, error) {
	rec, err := scanSubscribeRow(r.db.QueryRow(ctx, `SELECT `+subscribeSelectCols+` FROM subscribe WHERE id = ? LIMIT 1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return rec, err
}

// GetSubscribeLite 查询单条订阅记录（省略巨型 decision_summary 列）。
func (r *DBSubscribeRepository) GetSubscribeLite(ctx context.Context, id int64) (*SubscribeRecord, error) {
	rec, err := scanSubscribeRowWithMode(r.db.QueryRow(ctx, `SELECT `+subscribeLiteSelectCols+` FROM subscribe WHERE id = ? LIMIT 1`, id), subscribeScanLite)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return rec, err
}

// GetSubscribesLiteByIDs 按 ID 集合批量轻量查询订阅记录（省略 decision_summary），消除批量操作 N+1 全量读。
func (r *DBSubscribeRepository) GetSubscribesLiteByIDs(ctx context.Context, ids []int64) (map[int64]*SubscribeRecord, error) {
	out := make(map[int64]*SubscribeRecord, len(ids))
	if r == nil || r.db == nil || len(ids) == 0 {
		return out, nil
	}
	const chunkSize = 200
	for start := 0; start < len(ids); start += chunkSize {
		end := start + chunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = id
		}
		q := `SELECT ` + subscribeLiteSelectCols + ` FROM subscribe WHERE id IN (` + strings.Join(placeholders, ",") + `)`
		list, err := r.listSubscribesQuery(ctx, q, subscribeScanLite, args...)
		if err != nil {
			return nil, err
		}
		for _, rec := range list {
			if rec != nil {
				out[rec.ID] = rec
			}
		}
	}
	return out, nil
}

func (r *DBSubscribeRepository) ListActiveSubscribes(ctx context.Context) ([]*SubscribeRecord, error) {
	return r.listSubscribesQuery(ctx, `SELECT `+subscribeSelectCols+` FROM subscribe WHERE state IN ('N', 'R', 'H') ORDER BY id ASC`, subscribeScanFull)
}

// ListActiveSubscribesLite 查询活跃订阅（N/R/H），跳过巨型 decision_summary 列读取与反序列化。
func (r *DBSubscribeRepository) ListActiveSubscribesLite(ctx context.Context) ([]*SubscribeRecord, error) {
	return r.listSubscribesQuery(ctx, `SELECT `+subscribeLiteSelectCols+` FROM subscribe WHERE state IN ('N', 'R', 'H') ORDER BY id ASC`, subscribeScanLite)
}

// ListSubscribesByStatesLite 按指定状态集合轻量查询订阅（省略 decision_summary），供 JobNewSubscribeSearch / JobSubscribeSearch 使用。
func (r *DBSubscribeRepository) ListSubscribesByStatesLite(ctx context.Context, states ...string) ([]*SubscribeRecord, error) {
	if len(states) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(states))
	args := make([]any, len(states))
	for i, s := range states {
		placeholders[i] = "?"
		args[i] = s
	}
	q := `SELECT ` + subscribeLiteSelectCols + ` FROM subscribe WHERE state IN (` + strings.Join(placeholders, ",") + `) ORDER BY id ASC`
	return r.listSubscribesQuery(ctx, q, subscribeScanLite, args...)
}

// ListAllSubscribes 查询全部未归档订阅（N/R/H/S/P 全部返回给前端列表与日历，暂停后绝不消失）。
func (r *DBSubscribeRepository) ListAllSubscribes(ctx context.Context) ([]*SubscribeRecord, error) {
	return r.listSubscribesQuery(ctx, `SELECT `+subscribeSelectCols+` FROM subscribe ORDER BY id ASC`, subscribeScanFull)
}

// ListAllSubscribesLite 查询全部未归档订阅（省略 decision_summary），供日历、热门标记与判重使用。
func (r *DBSubscribeRepository) ListAllSubscribesLite(ctx context.Context) ([]*SubscribeRecord, error) {
	return r.listSubscribesQuery(ctx, `SELECT `+subscribeLiteSelectCols+` FROM subscribe ORDER BY id ASC`, subscribeScanLite)
}

// ListAllSubscribesCompactDecisions 查询全部未归档订阅，优先复用内存紧凑决策摘要缓存避免每次列表刷新都从磁盘读取并反序列化巨型 decision_summary JSON。
func (r *DBSubscribeRepository) ListAllSubscribesCompactDecisions(ctx context.Context) ([]*SubscribeRecord, error) {
	r.compactDecMu.RLock()
	listStartGen := r.compactDecGen
	r.compactDecMu.RUnlock()

	list, err := r.ListAllSubscribesLite(ctx)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		r.compactDecMu.Lock()
		if r.compactDecGen == listStartGen && len(r.compactDecCache) > 0 {
			clear(r.compactDecCache)
		}
		r.compactDecMu.Unlock()
		return list, nil
	}

	var missedIDs []int64
	r.compactDecMu.RLock()
	lookupGen := r.compactDecGen
	for _, rec := range list {
		if rec == nil {
			continue
		}
		if cached, ok := r.compactDecCache[rec.ID]; ok {
			rec.DecisionSummary = cloneCompactDecisionHistory(cached)
		} else {
			missedIDs = append(missedIDs, rec.ID)
		}
	}
	needPrune := len(r.compactDecCache) > len(list)+64
	r.compactDecMu.RUnlock()

	if len(missedIDs) > 0 {
		loaded := make(map[int64]*SubscribeDecisionHistory, len(missedIDs))
		const chunkSize = 100
		for start := 0; start < len(missedIDs); start += chunkSize {
			end := start + chunkSize
			if end > len(missedIDs) {
				end = len(missedIDs)
			}
			chunk := missedIDs[start:end]
			placeholders := make([]string, len(chunk))
			args := make([]any, len(chunk))
			for i, id := range chunk {
				placeholders[i] = "?"
				args[i] = id
			}
			rows, qerr := r.db.Query(ctx,
				`SELECT id, decision_summary FROM subscribe WHERE id IN (`+strings.Join(placeholders, ",")+`)`,
				args...,
			)
			if qerr != nil {
				return nil, qerr
			}
			for rows.Next() {
				var (
					id        int64
					decSumRaw sql.NullString
				)
				if serr := rows.Scan(&id, &decSumRaw); serr != nil {
					_ = rows.Close()
					return nil, serr
				}
				if decSumRaw.Valid {
					loaded[id] = parseCompactDecisionSummaryJSON(decSumRaw.String)
				} else {
					loaded[id] = nil
				}
			}
			if rerr := rows.Err(); rerr != nil {
				_ = rows.Close()
				return nil, rerr
			}
			_ = rows.Close()
		}

		r.compactDecMu.Lock()
		// 仅在代际号未发生并发写/删变动时回填，且仅回填 DB 真实存在的行，杜绝旧快照覆盖或复活已删订阅 ID
		if r.compactDecGen == lookupGen {
			if r.compactDecCache == nil {
				r.compactDecCache = make(map[int64]*SubscribeDecisionHistory, len(list))
			}
			for id, h := range loaded {
				if _, exists := r.compactDecCache[id]; !exists {
					r.compactDecCache[id] = h
				}
			}
		}
		r.compactDecMu.Unlock()

		for _, rec := range list {
			if rec == nil {
				continue
			}
			if h, ok := loaded[rec.ID]; ok {
				rec.DecisionSummary = cloneCompactDecisionHistory(h)
			}
		}
	}

	if needPrune {
		liveIDs := make(map[int64]struct{}, len(list))
		for _, rec := range list {
			if rec != nil {
				liveIDs[rec.ID] = struct{}{}
			}
		}
		r.compactDecMu.Lock()
		if r.compactDecGen == listStartGen {
			for id := range r.compactDecCache {
				if _, ok := liveIDs[id]; !ok {
					delete(r.compactDecCache, id)
				}
			}
		}
		r.compactDecMu.Unlock()
	}
	return list, nil
}

func (r *DBSubscribeRepository) listSubscribesQuery(ctx context.Context, query string, mode subscribeScanMode, args ...any) ([]*SubscribeRecord, error) {
	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*SubscribeRecord
	for rows.Next() {
		rec, err := scanSubscribeRowWithMode(rows, mode)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (r *DBSubscribeRepository) CreateSubscribe(ctx context.Context, sub *SubscribeRecord) (int64, error) {
	noteStr := encodeSubscribeNote(sub)
	sitesStr := marshalJSONStr(sub.Sites)
	epPriStr := marshalJSONStr(sub.EpisodePriority)
	verRulesStr := marshalJSONStr(sub.VersionRules)
	verProgStr := marshalJSONStr(sub.VersionProgress)
	decSumStr := marshalJSONStr(sub.DecisionSummary)
	incVarTypesStr := marshalJSONStr(sub.IncludeVariantTypes)
	filterGroupsStr := marshalJSONStr(sub.FilterGroups)
	var epGroupArg any
	if sub.EpisodeGroup != nil {
		epGroupArg = *sub.EpisodeGroup
	}
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	createdDate := strings.TrimSpace(sub.Date)
	if createdDate == "" {
		createdDate = nowStr
		sub.Date = createdDate
	}
	NormalizeSubscribeMediaIdentity(sub)
	args := []any{
		sub.Name, sub.Year, string(sub.Type), sub.Keyword, sub.TMDBID, sub.IMDBID, sub.DoubanID, sub.BangumiID, sub.MediaSource, sub.MediaID, sub.Season,
		sub.Poster, sub.Backdrop, sub.Description, sub.Vote, sub.CustomWords,
		sub.TotalEpisode, sub.StartEpisode, sub.LackEpisode, noteStr, sub.State, nowStr, createdDate,
		sub.Username, sitesStr, sub.Downloader, boolToInt(sub.BestVersion), boolToInt(sub.BestVersionFull), sub.CurrentPriority,
		epPriStr, verRulesStr, verProgStr, decSumStr, sub.VersionMode,
		sub.SavePath, boolToInt(sub.SearchIMDBID), boolToInt(sub.SkipLibraryCheck), boolToInt(sub.IncludeVariants), incVarTypesStr,
		sub.Include, sub.Exclude, sub.Quality, sub.Resolution, sub.Effect, sub.MediaCategory, filterGroupsStr, epGroupArg,
	}
	q := `INSERT INTO subscribe (
		name, year, type, keyword, tmdbid, imdbid, doubanid, bangumiid, media_source, media_id, season,
		poster, backdrop, description, vote, custom_words,
		total_episode, start_episode, lack_episode, note, state, last_update, date,
		username, sites, downloader, best_version, best_version_full, current_priority,
		episode_priority, version_rules, version_progress, decision_summary, version_mode,
		save_path, search_imdbid, skip_library_check, include_variants, include_variant_types,
		include, exclude, quality, resolution, effect, media_category, filter_groups, episode_group
	) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`

	if r.db.Dialect == db.DialectPostgres {
		var id int64
		err := r.db.QueryRowWrite(ctx, q+` RETURNING id`, args...).Scan(&id)
		if err == nil && id > 0 {
			r.setCompactDecisionCache(id, sub.DecisionSummary)
		}
		return id, err
	}
	res, err := r.db.Exec(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err == nil && id > 0 {
		r.setCompactDecisionCache(id, sub.DecisionSummary)
	}
	return id, err
}

func (r *DBSubscribeRepository) SaveSubscribe(ctx context.Context, sub *SubscribeRecord) error {
	NormalizeSubscribeMediaIdentity(sub)
	noteStr := encodeSubscribeNote(sub)
	var epGroupArg any
	if sub.EpisodeGroup != nil {
		epGroupArg = *sub.EpisodeGroup
	}
	_, err := r.db.Exec(ctx, `
		UPDATE subscribe SET
			name = ?, year = ?, type = ?, keyword = ?, tmdbid = ?, imdbid = ?, doubanid = ?, bangumiid = ?, media_source = ?, media_id = ?, season = ?,
			poster = ?, backdrop = ?, description = ?, vote = ?, custom_words = ?,
			total_episode = ?, start_episode = ?,
			lack_episode = ?, note = ?, state = ?, last_update = ?, sites = ?, downloader = ?,
			best_version = ?, best_version_full = ?, current_priority = ?, episode_priority = ?,
			version_rules = ?, version_progress = ?, decision_summary = ?, version_mode = ?,
			save_path = ?, search_imdbid = ?, skip_library_check = ?, include_variants = ?,
			include_variant_types = ?, include = ?, exclude = ?, quality = ?, resolution = ?,
			effect = ?, media_category = ?, filter_groups = ?, episode_group = ?
		WHERE id = ?`,
		sub.Name, sub.Year, string(sub.Type), sub.Keyword, sub.TMDBID, sub.IMDBID, sub.DoubanID, sub.BangumiID, sub.MediaSource, sub.MediaID, sub.Season,
		sub.Poster, sub.Backdrop, sub.Description, sub.Vote, sub.CustomWords,
		sub.TotalEpisode, sub.StartEpisode,
		sub.LackEpisode, noteStr, sub.State, sub.LastUpdate, marshalJSONStr(sub.Sites), sub.Downloader,
		boolToInt(sub.BestVersion), boolToInt(sub.BestVersionFull), sub.CurrentPriority, marshalJSONStr(sub.EpisodePriority),
		marshalJSONStr(sub.VersionRules), marshalJSONStr(sub.VersionProgress), marshalJSONStr(sub.DecisionSummary), sub.VersionMode,
		sub.SavePath, boolToInt(sub.SearchIMDBID), boolToInt(sub.SkipLibraryCheck), boolToInt(sub.IncludeVariants),
		marshalJSONStr(sub.IncludeVariantTypes), sub.Include, sub.Exclude, sub.Quality, sub.Resolution,
		sub.Effect, sub.MediaCategory, marshalJSONStr(sub.FilterGroups), epGroupArg,
		sub.ID,
	)
	if err == nil {
		r.setCompactDecisionCache(sub.ID, sub.DecisionSummary)
	}
	return err
}

// SaveSubscribeWithoutDecision 更新订阅主体字段但保留数据库现有的 decision_summary 列，避免普通状态/缺集更新重写巨型决策 JSON。
func (r *DBSubscribeRepository) SaveSubscribeWithoutDecision(ctx context.Context, sub *SubscribeRecord) error {
	NormalizeSubscribeMediaIdentity(sub)
	noteStr := encodeSubscribeNote(sub)
	var epGroupArg any
	if sub.EpisodeGroup != nil {
		epGroupArg = *sub.EpisodeGroup
	}
	_, err := r.db.Exec(ctx, `
		UPDATE subscribe SET
			name = ?, year = ?, type = ?, keyword = ?, tmdbid = ?, imdbid = ?, doubanid = ?, bangumiid = ?, media_source = ?, media_id = ?, season = ?,
			poster = ?, backdrop = ?, description = ?, vote = ?, custom_words = ?,
			total_episode = ?, start_episode = ?,
			lack_episode = ?, note = ?, state = ?, last_update = ?, sites = ?, downloader = ?,
			best_version = ?, best_version_full = ?, current_priority = ?, episode_priority = ?,
			version_rules = ?, version_progress = ?, version_mode = ?,
			save_path = ?, search_imdbid = ?, skip_library_check = ?, include_variants = ?,
			include_variant_types = ?, include = ?, exclude = ?, quality = ?, resolution = ?,
			effect = ?, media_category = ?, filter_groups = ?, episode_group = ?
		WHERE id = ?`,
		sub.Name, sub.Year, string(sub.Type), sub.Keyword, sub.TMDBID, sub.IMDBID, sub.DoubanID, sub.BangumiID, sub.MediaSource, sub.MediaID, sub.Season,
		sub.Poster, sub.Backdrop, sub.Description, sub.Vote, sub.CustomWords,
		sub.TotalEpisode, sub.StartEpisode,
		sub.LackEpisode, noteStr, sub.State, sub.LastUpdate, marshalJSONStr(sub.Sites), sub.Downloader,
		boolToInt(sub.BestVersion), boolToInt(sub.BestVersionFull), sub.CurrentPriority, marshalJSONStr(sub.EpisodePriority),
		marshalJSONStr(sub.VersionRules), marshalJSONStr(sub.VersionProgress), sub.VersionMode,
		sub.SavePath, boolToInt(sub.SearchIMDBID), boolToInt(sub.SkipLibraryCheck), boolToInt(sub.IncludeVariants),
		marshalJSONStr(sub.IncludeVariantTypes), sub.Include, sub.Exclude, sub.Quality, sub.Resolution,
		sub.Effect, sub.MediaCategory, marshalJSONStr(sub.FilterGroups), epGroupArg,
		sub.ID,
	)
	return err
}

// classifyPGFlagColumnType 按 PostgreSQL 列类型名判定布尔标志位是否需编码为文本或布尔值。
func classifyPGFlagColumnType(dataType string) (isText bool, isBool bool) {
	low := strings.ToLower(strings.TrimSpace(dataType))
	if low == "" {
		return false, false
	}
	if low == "boolean" || low == "bool" {
		return false, true
	}
	if strings.Contains(low, "text") || strings.Contains(low, "char") {
		return true, false
	}
	return false, false
}

// subscribeHistoryBestVersionFullArg 兼容旧版 Python / sqlite-to-postgres 迁入 PostgreSQL 时
// subscribehistory.best_version_full 可能为 text/varchar/boolean 而非 integer 的存量列类型（零改表结构）。
func (r *DBSubscribeRepository) subscribeHistoryBestVersionFullArg(ctx context.Context, v bool) any {
	if r == nil || r.db == nil || r.db.Dialect != db.DialectPostgres {
		return boolToInt(v)
	}
	r.pgTypeMu.Lock()
	resolved := r.pgHistBestVerFullResolved
	isText := r.pgHistBestVerFullIsText
	isBool := r.pgHistBestVerFullIsBool
	r.pgTypeMu.Unlock()

	if !resolved && r.db.ReadPool != nil {
		var dataType string
		// 使用 to_regclass('subscribehistory') 与 INSERT 保持完全一致的 search_path 解析
		err := r.db.QueryRow(ctx, `
			SELECT LOWER(format_type(a.atttypid, a.atttypmod))
			FROM pg_catalog.pg_attribute a
			WHERE a.attrelid = to_regclass('subscribehistory')
			  AND a.attname = 'best_version_full'
			  AND a.attnum > 0
			  AND NOT a.attisdropped
			LIMIT 1`).Scan(&dataType)
		if err == nil {
			isText, isBool = classifyPGFlagColumnType(dataType)
			r.pgTypeMu.Lock()
			r.pgHistBestVerFullIsText = isText
			r.pgHistBestVerFullIsBool = isBool
			r.pgHistBestVerFullResolved = true
			r.pgTypeMu.Unlock()
		}
	}

	if isText {
		return strconv.Itoa(boolToInt(v))
	}
	if isBool {
		return v
	}
	return boolToInt(v)
}

func (r *DBSubscribeRepository) ArchiveSubscribe(ctx context.Context, sub *SubscribeRecord) error {
	if r == nil || r.db == nil || sub == nil {
		return nil
	}
	NormalizeSubscribeMediaIdentity(sub)
	bestVerFullArg := r.subscribeHistoryBestVersionFullArg(ctx, sub.BestVersionFull)
	err := r.db.WithTx(ctx, func(tx *db.Tx) error {
		var epGroupArg any
		if sub.EpisodeGroup != nil {
			epGroupArg = *sub.EpisodeGroup
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO subscribehistory (
				name, year, type, keyword, tmdbid, imdbid, doubanid, bangumiid, media_source, media_id, season,
				poster, backdrop, description, vote, custom_words,
				total_episode, start_episode, date, username, sites, best_version, best_version_full,
				episode_priority, version_rules, version_progress, version_mode, save_path,
				search_imdbid, media_category, filter_groups, episode_group
			) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			sub.Name, sub.Year, string(sub.Type), sub.Keyword, sub.TMDBID, sub.IMDBID, sub.DoubanID, sub.BangumiID, sub.MediaSource, sub.MediaID, sub.Season,
			sub.Poster, sub.Backdrop, sub.Description, sub.Vote, sub.CustomWords,
			sub.TotalEpisode, sub.StartEpisode, time.Now().Format("2006-01-02 15:04:05"), sub.Username,
			marshalJSONStr(sub.Sites), boolToInt(sub.BestVersion), bestVerFullArg,
			marshalJSONStr(sub.EpisodePriority), marshalJSONStr(sub.VersionRules), marshalJSONStr(sub.VersionProgress),
			sub.VersionMode, sub.SavePath, boolToInt(sub.SearchIMDBID), sub.MediaCategory,
			marshalJSONStr(sub.FilterGroups), epGroupArg,
		)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM subscribe WHERE id = ?`, sub.ID)
		return err
	})
	if err == nil {
		r.deleteCompactDecisionCache(sub.ID)
	}
	return err
}

func (r *DBSubscribeRepository) RecordDownloadFailure(ctx context.Context, rec DownloadFailureRecord) error {
	fp := strings.ToLower(strings.TrimSpace(rec.Fingerprint))
	if fp == "" {
		return nil
	}
	failedAt := rec.FailedAt.UTC().Format(time.RFC3339)
	nextRetry := rec.CooldownEnd.UTC().Format(time.RFC3339)
	return r.db.WithTx(ctx, func(tx *db.Tx) error {
		var existingID int64
		err := tx.QueryRow(ctx, `SELECT id FROM downloadfailure WHERE fingerprint = ? LIMIT 1`, fp).Scan(&existingID)
		if errors.Is(err, sql.ErrNoRows) {
			_, err = tx.Exec(ctx, `
				INSERT INTO downloadfailure (
					fingerprint, torrent_id, torrent_name, error_message, retry_count,
					first_failed_at, last_failed_at, next_retry_at
				) VALUES (?, ?, ?, ?, 1, ?, ?, ?)`,
				fp, rec.InfoHash, rec.Title, rec.Reason, failedAt, failedAt, nextRetry,
			)
			return err
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			UPDATE downloadfailure
			SET error_message = ?, retry_count = retry_count + 1, last_failed_at = ?, next_retry_at = ?
			WHERE id = ?`,
			rec.Reason, failedAt, nextRetry, existingID,
		)
		return err
	})
}

func parseDownloadFailureTime(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	// 兼容存量 Python 写入的无时区本地时间格式（如 "2026-12-05 19:12:29" / "2026-12-05T19:12:29"）
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
	} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func (r *DBSubscribeRepository) IsDownloadBlacklisted(ctx context.Context, fingerprint string, now time.Time) (bool, error) {
	fp := strings.ToLower(strings.TrimSpace(fingerprint))
	if fp == "" {
		return false, nil
	}
	var nextRetry sql.NullString
	err := r.db.QueryRow(ctx, `SELECT next_retry_at FROM downloadfailure WHERE fingerprint = ? LIMIT 1`, fp).Scan(&nextRetry)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !nextRetry.Valid || strings.TrimSpace(nextRetry.String) == "" {
		return false, nil
	}
	until, ok := parseDownloadFailureTime(nextRetry.String)
	if !ok {
		return false, nil
	}
	return now.UTC().Before(until.UTC()), nil
}

// BatchIsDownloadBlacklisted 批量校验一批种子指纹是否处于 downloadfailure 坏种冷却黑名单，消除候选循环内的 N+1 查询。
func (r *DBSubscribeRepository) BatchIsDownloadBlacklisted(ctx context.Context, fingerprints []string, now time.Time) (map[string]bool, error) {
	out := make(map[string]bool)
	if r == nil || r.db == nil || len(fingerprints) == 0 {
		return out, nil
	}
	unique := make([]string, 0, len(fingerprints))
	seen := make(map[string]struct{}, len(fingerprints))
	for _, raw := range fingerprints {
		fp := strings.ToLower(strings.TrimSpace(raw))
		if fp == "" {
			continue
		}
		if _, dup := seen[fp]; dup {
			continue
		}
		seen[fp] = struct{}{}
		unique = append(unique, fp)
	}
	if len(unique) == 0 {
		return out, nil
	}
	nowUTC := now.UTC()
	const chunkSize = 400
	for start := 0; start < len(unique); start += chunkSize {
		end := start + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, fp := range chunk {
			args[i] = fp
		}
		rows, err := r.db.Query(ctx, `SELECT fingerprint, next_retry_at FROM downloadfailure WHERE fingerprint IN (`+placeholders+`)`, args...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var fp string
			var nextRetry sql.NullString
			if serr := rows.Scan(&fp, &nextRetry); serr != nil {
				continue
			}
			if !nextRetry.Valid || strings.TrimSpace(nextRetry.String) == "" {
				continue
			}
			if until, ok := parseDownloadFailureTime(nextRetry.String); ok && nowUTC.Before(until.UTC()) {
				out[strings.ToLower(strings.TrimSpace(fp))] = true
			}
		}
		if rerr := rows.Err(); rerr != nil {
			_ = rows.Close()
			return out, rerr
		}
		_ = rows.Close()
	}
	return out, nil
}

// HasDownloadOrTransferHashForOtherTMDB 检查指定 info_hash 是否已被另一个不同 TMDBID 的作品下载或入库占用，避免跨代翻拍冲突。
func (r *DBSubscribeRepository) HasDownloadOrTransferHashForOtherTMDB(ctx context.Context, infoHash string, tmdbID int, _ domain.MediaType) (bool, int, error) {
	if r == nil {
		return false, 0, nil
	}
	return hasDownloadHashConflictForOtherTMDB(ctx, r.db, infoHash, tmdbID)
}

func hasDownloadHashConflictForOtherTMDB(ctx context.Context, database *db.DB, infoHash string, tmdbID int) (bool, int, error) {
	h := strings.ToLower(strings.TrimSpace(infoHash))
	if database == nil || h == "" || tmdbID <= 0 {
		return false, 0, nil
	}
	var conflictTMDB sql.NullInt64
	// 仅当冲突 TMDBID 仍存在对应订阅（未删除）、已归档历史或已成功整理入库时视为有效占用；
	// 若用户已主动 DELETE 删除了未入库的误匹配订阅，其历史 downloadhistory 不应永久封锁重新识别订阅。
	err := database.QueryRow(ctx, `
		SELECT tmdbid FROM (
			SELECT dh.tmdbid AS tmdbid
			FROM downloadhistory dh
			WHERE dh.download_hash = ?
			  AND dh.tmdbid > 0
			  AND dh.tmdbid != ?
			  AND (
				EXISTS (SELECT 1 FROM subscribe s WHERE s.tmdbid = dh.tmdbid)
				OR EXISTS (SELECT 1 FROM subscribehistory sh WHERE sh.tmdbid = dh.tmdbid)
				OR EXISTS (SELECT 1 FROM transferhistory th WHERE th.tmdbid = dh.tmdbid AND th.status = ?)
			  )
			UNION ALL
			SELECT th.tmdbid AS tmdbid
			FROM transferhistory th
			WHERE th.download_hash = ?
			  AND th.tmdbid > 0
			  AND th.tmdbid != ?
			  AND th.status = ?
		) AS t LIMIT 1`,
		h, tmdbID, true, h, tmdbID, true,
	).Scan(&conflictTMDB)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, err
	}
	return conflictTMDB.Int64 > 0, int(conflictTMDB.Int64), nil
}

// ==================== DBTransferHistoryStore ====================

// DBTransferHistoryStore 直连存量 transferhistory 表（严禁改写原表列定义），实现 chain.TransferHistoryStore。
type DBTransferHistoryStore struct {
	db *db.DB
}

// NewDBTransferHistoryStore 创建基于 internal/db 的整理历史写入器。
func NewDBTransferHistoryStore(database *db.DB) *DBTransferHistoryStore {
	return &DBTransferHistoryStore{db: database}
}

func (s *DBTransferHistoryStore) InsertTransferHistory(ctx context.Context, rec *TransferHistoryRecord) (int64, error) {
	// 对齐老 Neo TransferHistoryOper.add_force：同一源文件（src + src_storage）再次整理或重新整理时，
	// 仅在本次成功（status=true）时清理全部旧记录避免重复堆叠；
	// 若本次失败（status=false），仅覆盖同源旧失败记录，绝不删除既有的成功入库历史（保留旧目标快照以便后续重试与清理）。
	// 将读取重试次数、删除旧记录与插入新记录收口在单事务内，避免跨 ReadPool/WritePool 竞态或 INSERT 失败时永久丢失旧历史。
	var srcItemJSON, destItemJSON sql.NullString
	if len(rec.SrcFileItem) > 0 {
		if b, err := json.Marshal(rec.SrcFileItem); err == nil {
			srcItemJSON = sql.NullString{String: string(b), Valid: true}
		}
	}
	if len(rec.DestFileItem) > 0 {
		if b, err := json.Marshal(rec.DestFileItem); err == nil {
			destItemJSON = sql.NullString{String: string(b), Valid: true}
		}
	}
	srcTrim := strings.TrimSpace(rec.Src)
	normSrcStorage := strings.ToLower(strings.TrimSpace(rec.SrcStorage))
	if normSrcStorage == "" {
		normSrcStorage = "local"
	}

	var insertedID int64
	err := s.db.WithTx(ctx, func(tx *db.Tx) error {
		if srcTrim != "" {
			if rec.Status {
				if _, uerr := tx.Exec(ctx,
					`UPDATE strm_record SET transfer_id = NULL WHERE transfer_id IN (SELECT id FROM transferhistory WHERE src = ? AND COALESCE(NULLIF(LOWER(TRIM(src_storage)), ''), 'local') = ?)`,
					srcTrim, normSrcStorage,
				); uerr != nil {
					return uerr
				}
				if _, derr := tx.Exec(ctx,
					`DELETE FROM transferhistory WHERE src = ? AND COALESCE(NULLIF(LOWER(TRIM(src_storage)), ''), 'local') = ?`,
					srcTrim, normSrcStorage,
				); derr != nil {
					return derr
				}
			} else {
				if db.IsCloudGuardTransferError(rec.ErrMsg) {
					var prevErr string
					if qerr := tx.QueryRow(ctx,
						`SELECT COALESCE(errmsg, '') FROM transferhistory WHERE src = ? AND COALESCE(NULLIF(LOWER(TRIM(src_storage)), ''), 'local') = ? AND status = ? ORDER BY id DESC LIMIT 1`,
						srcTrim, normSrcStorage, false,
					).Scan(&prevErr); qerr == nil {
						if prevCnt := db.ParseCloudGuardRetryCount(prevErr); prevCnt > 0 {
							rec.ErrMsg = db.FormatCloudGuardRetryErrMsg(rec.ErrMsg, prevCnt+1)
						}
					}
				}
				if _, uerr := tx.Exec(ctx,
					`UPDATE strm_record SET transfer_id = NULL WHERE transfer_id IN (SELECT id FROM transferhistory WHERE src = ? AND COALESCE(NULLIF(LOWER(TRIM(src_storage)), ''), 'local') = ? AND status = ?)`,
					srcTrim, normSrcStorage, false,
				); uerr != nil {
					return uerr
				}
				if _, derr := tx.Exec(ctx,
					`DELETE FROM transferhistory WHERE src = ? AND COALESCE(NULLIF(LOWER(TRIM(src_storage)), ''), 'local') = ? AND status = ?`,
					srcTrim, normSrcStorage, false,
				); derr != nil {
					return derr
				}
			}
		}
		q := `INSERT INTO transferhistory (
			src, src_storage, src_fileitem, dest, dest_storage, dest_fileitem,
			mode, type, category, title, year,
			tmdbid, imdbid, seasons, episodes, episode_group, image, download_hash, status, errmsg, date
		) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`
		args := []any{
			rec.Src, rec.SrcStorage, srcItemJSON, rec.Dest, rec.DestStorage, destItemJSON,
			rec.Mode, string(rec.Type), strings.TrimSpace(rec.Category), rec.Title, rec.Year,
			rec.TMDBID, rec.IMDBID, rec.Seasons, rec.Episodes, strings.TrimSpace(rec.EpisodeGroup), strings.TrimSpace(rec.Image),
			strings.ToLower(strings.TrimSpace(rec.DownloadHash)),
			rec.Status, rec.ErrMsg, rec.Date,
		}
		if s.db.Dialect == db.DialectPostgres {
			return tx.QueryRow(ctx, q+` RETURNING id`, args...).Scan(&insertedID)
		}
		res, ierr := tx.Exec(ctx, q, args...)
		if ierr != nil {
			return ierr
		}
		id, lerr := res.LastInsertId()
		if lerr != nil {
			return lerr
		}
		insertedID = id
		return nil
	})
	return insertedID, err
}

// DeleteTransferHistoryByID 按 ID 删除单条整理历史记录（供异步重新整理完成后清理旧 ID）。
func (s *DBTransferHistoryStore) DeleteTransferHistoryByID(ctx context.Context, id int64) error {
	if s == nil || s.db == nil || id <= 0 {
		return nil
	}
	return s.db.DeleteTransferHistory(ctx, id)
}

// ---------- 辅助函数 ----------

func encodeSubscribeNote(sub *SubscribeRecord) string {
	note := make(map[string]any)
	for k, v := range sub.Note {
		note[k] = v
	}
	note["hold_for_best_version"] = sub.HoldForBestVersion
	note["replace_old_on_upgrade"] = sub.ReplaceOldOnUpgrade
	note["backfill_on_first_download"] = sub.BackfillOnFirstDL
	if sub.UpgradeMinDelta > 0 {
		note["upgrade_min_delta"] = sub.UpgradeMinDelta
	}
	if len(sub.MissingEpisodes) > 0 {
		note["missing_episodes"] = sub.MissingEpisodes
	} else {
		delete(note, "missing_episodes")
	}
	if len(sub.CompletedEpisodes) > 0 {
		note["completed_episodes"] = sub.CompletedEpisodes
	} else {
		delete(note, "completed_episodes")
	}
	if len(sub.CompletedVariants) > 0 {
		note["completed_variants"] = sub.CompletedVariants
	} else {
		delete(note, "completed_variants")
	}
	if len(sub.ExistingRelPaths) > 0 {
		note["existing_rel_paths"] = sub.ExistingRelPaths
	} else {
		delete(note, "existing_rel_paths")
	}
	delete(note, "early_release")
	delete(note, "early_release_days")
	delete(note, "rss_unlocked_episodes")
	if sub.UserNote != "" {
		note["user_note"] = sub.UserNote
	} else {
		delete(note, "user_note")
	}
	if strings.TrimSpace(sub.ReleaseGroup) != "" {
		note["release_group"] = strings.TrimSpace(sub.ReleaseGroup)
	} else {
		delete(note, "release_group")
	}
	if strings.TrimSpace(sub.EpisodeOffset) != "" {
		note["episode_offset"] = strings.TrimSpace(sub.EpisodeOffset)
	} else {
		delete(note, "episode_offset")
	}
	if strings.TrimSpace(sub.TargetStorage) != "" {
		note["target_storage"] = strings.TrimSpace(sub.TargetStorage)
	} else {
		delete(note, "target_storage")
	}
	if sub.ManualTotalEpisode {
		note["manual_total_episode"] = true
	} else {
		delete(note, "manual_total_episode")
	}
	raw, _ := json.Marshal(note)
	return string(raw)
}

func marshalJSONStr(v any) sql.NullString {
	if v == nil {
		return sql.NullString{Valid: false}
	}
	raw, err := json.Marshal(v)
	if err != nil || len(raw) == 0 {
		return sql.NullString{Valid: false}
	}
	return sql.NullString{String: string(raw), Valid: true}
}

func unmarshalNullJSON(ns sql.NullString, dst any) {
	if !ns.Valid || strings.TrimSpace(ns.String) == "" {
		return
	}
	_ = json.Unmarshal([]byte(ns.String), dst)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
