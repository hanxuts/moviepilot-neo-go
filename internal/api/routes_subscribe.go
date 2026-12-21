package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
)

func (s *Server) registerSubscribeRoutes() {
	s.mux.HandleFunc("GET /api/v1/subscribe", s.RequireUser(s.handleListSubscribes))
	s.mux.HandleFunc("GET /api/v1/subscribe/{$}", s.RequireUser(s.handleListSubscribes))
	s.mux.HandleFunc("POST /api/v1/subscribe", s.RequireUser(s.handleAddSubscribe))
	s.mux.HandleFunc("POST /api/v1/subscribe/{$}", s.RequireUser(s.handleAddSubscribe))
	s.mux.HandleFunc("PUT /api/v1/subscribe", s.RequireUser(s.handleUpdateSubscribe))
	s.mux.HandleFunc("PUT /api/v1/subscribe/{$}", s.RequireUser(s.handleUpdateSubscribe))
	s.mux.HandleFunc("PUT /api/v1/subscribe/{id}", s.RequireUser(s.handleUpdateSubscribe))
	s.mux.HandleFunc("GET /api/v1/subscribe/refresh", s.RequireAdmin(s.handleSubscribeRefresh))
	s.mux.HandleFunc("GET /api/v1/subscribe/search-statuses", s.RequireUser(s.handleSubscribeSearchStatuses))
	s.mux.HandleFunc("GET /api/v1/subscribe/calendar", s.RequireUser(s.handleSubscribeCalendar))
	s.mux.HandleFunc("GET /api/v1/subscribe/popular", s.RequireUser(s.handleSubscribePopular))
	s.mux.HandleFunc("GET /api/v1/subscribe/preset", s.RequireUser(s.handleSubscribePreset))
	s.mux.HandleFunc("PUT /api/v1/subscribe/status/{id}", s.RequireUser(s.handleUpdateSubscribeStatus))
	s.mux.HandleFunc("POST /api/v1/subscribe/batch-search", s.RequireUser(s.handleSubscribeBatchSearch))
	s.mux.HandleFunc("POST /api/v1/subscribe/{id}/force-search", s.RequireUser(s.handleSubscribeForceSearch))
	s.mux.HandleFunc("POST /api/v1/subscribe/{id}/clear-progress", s.RequireUser(s.handleSubscribeClearProgress))
	s.mux.HandleFunc("POST /api/v1/subscribe/{id}/recompute-progress", s.RequireUser(s.handleSubscribeRecomputeProgress))
	s.mux.HandleFunc("POST /api/v1/subscribe/{id}/force-release", s.RequireAdmin(s.handleSubscribeForceRelease))
	s.mux.HandleFunc("DELETE /api/v1/subscribe/history/{id}", s.RequireAdmin(s.handleDeleteSubscribeHistory))
	// 统一分发两段 GET：/subscribe/media/{mediaid} | /subscribe/history/{type} | /subscribe/search/{id} | /subscribe/{id}/decisions
	s.mux.HandleFunc("GET /api/v1/subscribe/{seg1}/{seg2}", s.RequireUser(s.handleSubscribeTwoSegmentGet))
	s.mux.HandleFunc("GET /api/v1/subscribe/{id}", s.RequireUser(s.handleGetSubscribe))
	s.mux.HandleFunc("DELETE /api/v1/subscribe/{id}", s.RequireUser(s.handleDeleteSubscribe))
}

func (s *Server) handleSubscribeTwoSegmentGet(w http.ResponseWriter, r *http.Request) {
	seg1 := r.PathValue("seg1")
	seg2 := r.PathValue("seg2")
	switch {
	case seg1 == "media":
		s.handleSubscribeByMediaValue(w, r, seg2)
	case seg1 == "history":
		s.handleListSubscribeHistoryType(w, r, seg2)
	case seg1 == "search":
		s.handleSubscribeSearchByID(w, r, seg2)
	case seg2 == "decisions":
		s.handleSubscribeDecisionsID(w, r, seg1)
	default:
		writeDetailError(w, http.StatusNotFound, "订阅子路径不存在")
	}
}

type allSubscribeLister interface {
	ListAllSubscribes(ctx context.Context) ([]*chain.SubscribeRecord, error)
}

type liteSubscribeLister interface {
	ListActiveSubscribesLite(ctx context.Context) ([]*chain.SubscribeRecord, error)
	ListAllSubscribesLite(ctx context.Context) ([]*chain.SubscribeRecord, error)
}

type compactSubscribeLister interface {
	ListAllSubscribesCompactDecisions(ctx context.Context) ([]*chain.SubscribeRecord, error)
}

type liteSubscribeSingleReader interface {
	GetSubscribeLite(ctx context.Context, id int64) (*chain.SubscribeRecord, error)
}

type liteSubscribeBatchReader interface {
	GetSubscribesLiteByIDs(ctx context.Context, ids []int64) (map[int64]*chain.SubscribeRecord, error)
}

type subscribeWithoutDecisionSaver interface {
	SaveSubscribeWithoutDecision(ctx context.Context, sub *chain.SubscribeRecord) error
}

func (s *Server) getSubscribeLite(ctx context.Context, id int64) (*chain.SubscribeRecord, error) {
	if s.deps.SubscribeRepo == nil {
		return nil, nil
	}
	if lr, ok := any(s.deps.SubscribeRepo).(liteSubscribeSingleReader); ok {
		return lr.GetSubscribeLite(ctx, id)
	}
	return s.deps.SubscribeRepo.GetSubscribe(ctx, id)
}

func (s *Server) getSubscribesLiteByIDs(ctx context.Context, ids []int64) (map[int64]*chain.SubscribeRecord, error) {
	out := make(map[int64]*chain.SubscribeRecord, len(ids))
	if s.deps.SubscribeRepo == nil || len(ids) == 0 {
		return out, nil
	}
	if br, ok := any(s.deps.SubscribeRepo).(liteSubscribeBatchReader); ok {
		return br.GetSubscribesLiteByIDs(ctx, ids)
	}
	for _, id := range ids {
		if sub, err := s.getSubscribeLite(ctx, id); err == nil && sub != nil {
			out[id] = sub
		}
	}
	return out, nil
}

func (s *Server) saveSubscribeWithoutDecision(ctx context.Context, sub *chain.SubscribeRecord) error {
	if s.deps.SubscribeRepo == nil {
		return nil
	}
	if sw, ok := any(s.deps.SubscribeRepo).(subscribeWithoutDecisionSaver); ok {
		return sw.SaveSubscribeWithoutDecision(ctx, sub)
	}
	return s.deps.SubscribeRepo.SaveSubscribe(ctx, sub)
}

func (s *Server) attachCompactDecision(ctx context.Context, sub *chain.SubscribeRecord) {
	if s == nil || sub == nil || sub.ID <= 0 || sub.DecisionSummary != nil || s.deps.SubscribeRepo == nil {
		return
	}
	if h, err := s.deps.SubscribeRepo.GetSubscribeCompactDecision(ctx, sub.ID); err == nil && h != nil {
		sub.DecisionSummary = h
	}
}

func (s *Server) listAllUnarchivedSubscribes(ctx context.Context) ([]*chain.SubscribeRecord, error) {
	if s.deps.SubscribeRepo == nil {
		return nil, nil
	}
	if lister, ok := any(s.deps.SubscribeRepo).(allSubscribeLister); ok {
		return lister.ListAllSubscribes(ctx)
	}
	return s.deps.SubscribeRepo.ListActiveSubscribes(ctx)
}

func (s *Server) listAllUnarchivedSubscribesLite(ctx context.Context) ([]*chain.SubscribeRecord, error) {
	if s.deps.SubscribeRepo == nil {
		return nil, nil
	}
	if lister, ok := any(s.deps.SubscribeRepo).(liteSubscribeLister); ok {
		return lister.ListAllSubscribesLite(ctx)
	}
	return s.listAllUnarchivedSubscribes(ctx)
}

func (s *Server) listActiveSubscribesLite(ctx context.Context) ([]*chain.SubscribeRecord, error) {
	if s.deps.SubscribeRepo == nil {
		return nil, nil
	}
	if lister, ok := any(s.deps.SubscribeRepo).(liteSubscribeLister); ok {
		return lister.ListActiveSubscribesLite(ctx)
	}
	return s.deps.SubscribeRepo.ListActiveSubscribes(ctx)
}

func (s *Server) listAllUnarchivedSubscribesCompact(ctx context.Context) ([]*chain.SubscribeRecord, error) {
	if s.deps.SubscribeRepo == nil {
		return nil, nil
	}
	if lister, ok := any(s.deps.SubscribeRepo).(compactSubscribeLister); ok {
		return lister.ListAllSubscribesCompactDecisions(ctx)
	}
	list, err := s.listAllUnarchivedSubscribes(ctx)
	if err != nil {
		return nil, err
	}
	for _, sub := range list {
		if sub != nil && sub.DecisionSummary != nil {
			sub.DecisionSummary = compactDecisionHistoryForList(sub.DecisionSummary)
		}
	}
	return list, nil
}

func buildInFlightEpisodesBySub(leases []chain.InFlightEpisodeLease) map[int64][]int {
	if len(leases) == 0 {
		return nil
	}
	epSets := make(map[int64]map[int]struct{})
	for _, l := range leases {
		if l.Key.Variant != "" {
			continue
		}
		if epSets[l.Key.SubscribeID] == nil {
			epSets[l.Key.SubscribeID] = make(map[int]struct{})
		}
		epSets[l.Key.SubscribeID][l.Key.Episode] = struct{}{}
	}
	out := make(map[int64][]int, len(epSets))
	for subID, epSet := range epSets {
		eps := make([]int, 0, len(epSet))
		for ep := range epSet {
			eps = append(eps, ep)
		}
		sort.Ints(eps)
		out[subID] = eps
	}
	return out
}

func (s *Server) enrichSubscribeViews(subs []*chain.SubscribeRecord) {
	if len(subs) == 0 {
		return
	}
	var (
		inFlightBySub map[int64][]int
		activeSearch  map[int64]string
	)
	if s.deps.SubscribeChain != nil {
		inFlightBySub = buildInFlightEpisodesBySub(s.deps.SubscribeChain.ActiveLeasesSnapshot())
		activeSearch = s.deps.SubscribeChain.ActiveSearchStatuses()
	}
	for _, sub := range subs {
		if sub == nil {
			continue
		}
		if sub.DecisionSummary != nil {
			hasCandidates := false
			for i := range sub.DecisionSummary.Rounds {
				if len(sub.DecisionSummary.Rounds[i].Candidates) > 0 {
					hasCandidates = true
					break
				}
			}
			if hasCandidates {
				// 返回给前端前深拷贝脱敏（不改动原记录，保证 ForceApproveCandidate 仍可使用完整下载链接）
				sub.DecisionSummary = sanitizeDecisionHistoryForAPI(sub.DecisionSummary)
			}
		}
		if sub.Note != nil {
			if sub.ReleaseGroup == "" {
				if v, ok := sub.Note["release_group"].(string); ok {
					sub.ReleaseGroup = v
				}
			}
			if sub.EpisodeOffset == "" {
				if v, ok := sub.Note["episode_offset"].(string); ok {
					sub.EpisodeOffset = v
				}
			}
			if sub.TargetStorage == "" {
				if v, ok := sub.Note["target_storage"].(string); ok {
					sub.TargetStorage = v
				}
			}
			if !sub.ReplaceOldOnUpgrade {
				if v, exists := sub.Note["replace_old_on_upgrade"]; exists {
					if b, ok := coerceFlexBool(v); ok && b {
						sub.ReplaceOldOnUpgrade = true
					}
				}
			}
		}
		if eps := inFlightBySub[sub.ID]; len(eps) > 0 {
			sub.InFlightEpisodes = eps
		} else {
			sub.InFlightEpisodes = nil
		}
		if len(activeSearch) > 0 {
			sub.SearchStatus = activeSearch[sub.ID]
		} else {
			sub.SearchStatus = ""
		}
	}
}

func (s *Server) readRssSiteIDs(ctx context.Context) ([]int64, bool) {
	if s.deps.DB == nil {
		return nil, false
	}
	raw, ok, _ := s.deps.DB.GetConfig(ctx, "RssSites")
	if !ok || raw == nil {
		return nil, false
	}
	var ids []int64
	if arr, ok := raw.([]any); ok {
		for _, it := range arr {
			switch v := it.(type) {
			case float64:
				if v > 0 {
					ids = append(ids, int64(v))
				}
			case int:
				if v > 0 {
					ids = append(ids, int64(v))
				}
			case int64:
				if v > 0 {
					ids = append(ids, v)
				}
			case string:
				if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && n > 0 {
					ids = append(ids, n)
				}
			}
		}
	}
	if len(ids) == 0 {
		// 用户显式保存了空列表 []，应跳过 RSS 抓取而非回退全站
		return nil, true
	}
	if s.deps.SiteChain != nil {
		if s.deps.SiteChain.HasAnyActiveSite(ctx, ids) {
			return ids, true
		}
		return nil, true
	}
	return ids, true
}

func (s *Server) resolveSubscribeMode(ctx context.Context) string {
	return config.ResolveSubscribeMode(ctx, s.deps.Config, s.deps.DB)
}

func (s *Server) handleSubscribeRefresh(w http.ResponseWriter, r *http.Request) {
	reaped := []string{}
	rssFetched := 0
	rssMatched := 0
	skippedPrivate := 0
	hasActiveSubs := false
	subMode := s.resolveSubscribeMode(r.Context())
	siteAuthenticated, _, _, siteAuthManaged := s.siteAuthSummary(r.Context())
	if s.deps.SubscribeChain != nil {
		if rHashes, _ := s.deps.SubscribeChain.ReapStalledDownloads(r.Context()); len(rHashes) > 0 {
			reaped = rHashes
		}
	}
	if s.deps.SiteChain != nil && s.deps.SubscribeChain != nil && s.deps.SubscribeRepo != nil {
		if subs, err := s.listActiveSubscribesLite(r.Context()); err == nil && len(subs) > 0 {
			hasActiveSubs = true
			rssSiteIDs, explicitEmpty := s.readRssSiteIDs(r.Context())
			if !explicitEmpty || len(rssSiteIDs) > 0 {
				targetSiteIDs, hasActive := chain.CollectSubscribedRSSSiteIDs(subs, rssSiteIDs)
				if siteAuthManaged && !siteAuthenticated {
					skippedPrivate = s.deps.SiteChain.CountAuthSkippedSites(r.Context(), targetSiteIDs, subMode != "spider")
				}
				if hasActive {
					var (
						torrents []domain.TorrentInfo
						ferr     error
					)
					if subMode == "spider" {
						torrents, ferr = s.deps.SiteChain.FetchSpiderFeeds(r.Context(), targetSiteIDs, 4)
					} else {
						torrents, ferr = s.deps.SiteChain.FetchRSSFeeds(r.Context(), targetSiteIDs, 4)
					}
					if ferr == nil && len(torrents) > 0 {
						rssFetched = len(torrents)
						rssMatched, _ = s.deps.SubscribeChain.ProcessRSSBatchWithSubs(r.Context(), torrents, subs)
					}
				}
			} else if siteAuthManaged && !siteAuthenticated {
				skippedPrivate = s.deps.SiteChain.CountAuthSkippedSites(r.Context(), nil, subMode != "spider")
			}
		} else if siteAuthManaged && !siteAuthenticated {
			skippedPrivate = s.deps.SiteChain.CountAuthSkippedSites(r.Context(), nil, subMode != "spider")
		}
	}
	s.invalidateSubscribeCalendarCache()
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSubscribe).InfoContext(r.Context(), "手动触发订阅刷新完成",
			"mode", subMode,
			"reaped_count", len(reaped),
			"rss_fetched", rssFetched,
			"rss_matched", rssMatched,
			"site_authenticated", siteAuthenticated,
			"skipped_private_sites", skippedPrivate,
		)
	}
	respMsg := "订阅巡检刷新完成"
	respData := map[string]any{
		"mode":                  subMode,
		"reaped_count":          len(reaped),
		"reaped_hashes":         reaped,
		"rss_fetched":           rssFetched,
		"rss_matched":           rssMatched,
		"site_authenticated":    siteAuthenticated,
		"skipped_private_sites": skippedPrivate,
	}
	if siteAuthManaged && !siteAuthenticated && rssFetched == 0 && (skippedPrivate > 0 || (hasActiveSubs && (s.deps.SiteChain == nil || !s.deps.SiteChain.HasAnyActiveSite(r.Context(), nil)))) {
		respData["code"] = errCodeSiteAuthRequired
		if skippedPrivate > 0 {
			respMsg = fmt.Sprintf("尚未完成站点认证，已跳过 %d 个私有站点订阅刷新，请先前往「站点 → 站点配置」完成站点认证", skippedPrivate)
		} else {
			respMsg = "尚未完成站点认证，私有站点订阅刷新暂不可用，请先前往「站点 → 站点配置」完成站点认证"
		}
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Message: respMsg,
		Data:    respData,
	})
}

// compactDecisionHistoryForList 为订阅列表响应裁剪掉每轮的巨型 candidates 明细数组（保留轮次计数与统计摘要供卡片渲染），将列表响应从 10MB 压降至 ~100KB；详情与抽屉请走 GET /api/v1/subscribe/{id}/decisions。
func compactDecisionHistoryForList(h *chain.SubscribeDecisionHistory) *chain.SubscribeDecisionHistory {
	if h == nil {
		return nil
	}
	cp := *h
	if len(h.Rounds) > 0 {
		rounds := make([]chain.DecisionRoundSummary, len(h.Rounds))
		for i := range h.Rounds {
			r := h.Rounds[i]
			r.Candidates = nil
			rounds[i] = r
		}
		cp.Rounds = rounds
	}
	return &cp
}

type subscribeSearchStatusesResponse struct {
	Statuses         map[int64]string `json:"statuses"`
	InFlightEpisodes map[int64][]int  `json:"in_flight_episodes,omitempty"`
	Version          uint64           `json:"version"`
}

func parsePositiveIDsQuery(raw string) []int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	seen := make(map[int64]struct{}, len(parts))
	out := make([]int64, 0, len(parts))
	for _, part := range parts {
		id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err != nil || id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
		if len(out) >= 200 {
			break
		}
	}
	return out
}

func (s *Server) handleSubscribeSearchStatuses(w http.ResponseWriter, r *http.Request) {
	if s.deps.SubscribeChain == nil {
		writeJSON(w, http.StatusOK, subscribeSearchStatusesResponse{
			Statuses: map[int64]string{},
		})
		return
	}
	activeSearch, version := s.deps.SubscribeChain.ActiveSearchStatusSnapshot()
	inFlightBySub := buildInFlightEpisodesBySub(s.deps.SubscribeChain.ActiveLeasesSnapshot())

	var filterSet map[int64]struct{}
	if filterIDs := parsePositiveIDsQuery(r.URL.Query().Get("ids")); len(filterIDs) > 0 {
		filterSet = make(map[int64]struct{}, len(filterIDs))
		for _, id := range filterIDs {
			filterSet[id] = struct{}{}
		}
	}

	statuses := make(map[int64]string, len(activeSearch))
	for id, st := range activeSearch {
		if filterSet != nil {
			if _, ok := filterSet[id]; !ok {
				continue
			}
		}
		statuses[id] = st
	}
	var inFlightFiltered map[int64][]int
	if len(inFlightBySub) > 0 {
		inFlightFiltered = make(map[int64][]int, len(inFlightBySub))
		for id, eps := range inFlightBySub {
			if filterSet != nil {
				if _, ok := filterSet[id]; !ok {
					continue
				}
			}
			inFlightFiltered[id] = eps
		}
	}

	// 普通用户仅返回自身有权管理的订阅状态；仅对活跃 ID 批量轻量查询，零全表开销。
	if p, ok := PrincipalFromContext(r.Context()); !ok || !p.IsAdmin() {
		idSet := make(map[int64]struct{}, len(statuses)+len(inFlightFiltered))
		for id := range statuses {
			idSet[id] = struct{}{}
		}
		for id := range inFlightFiltered {
			idSet[id] = struct{}{}
		}
		if len(idSet) > 0 {
			ids := make([]int64, 0, len(idSet))
			for id := range idSet {
				ids = append(ids, id)
			}
			subsByID, err := s.getSubscribesLiteByIDs(r.Context(), ids)
			if err != nil {
				writeDetailError(w, http.StatusInternalServerError, "查询订阅状态失败")
				return
			}
			for id := range statuses {
				if !s.canManageSubscribe(r, subsByID[id]) {
					delete(statuses, id)
				}
			}
			for id := range inFlightFiltered {
				if !s.canManageSubscribe(r, subsByID[id]) {
					delete(inFlightFiltered, id)
				}
			}
		}
	}

	if len(inFlightFiltered) == 0 {
		inFlightFiltered = nil
	}
	writeJSON(w, http.StatusOK, subscribeSearchStatusesResponse{
		Statuses:         statuses,
		InFlightEpisodes: inFlightFiltered,
		Version:          version,
	})
}

func (s *Server) listSubscribesByIDs(ctx context.Context, ids []int64, includeDecisions bool) ([]*chain.SubscribeRecord, error) {
	if len(ids) == 0 {
		return []*chain.SubscribeRecord{}, nil
	}
	if !includeDecisions {
		byID, err := s.getSubscribesLiteByIDs(ctx, ids)
		if err != nil {
			return nil, err
		}
		out := make([]*chain.SubscribeRecord, 0, len(ids))
		for _, id := range ids {
			if sub := byID[id]; sub != nil {
				s.attachCompactDecision(ctx, sub)
				out = append(out, sub)
			}
		}
		return out, nil
	}
	out := make([]*chain.SubscribeRecord, 0, len(ids))
	for _, id := range ids {
		sub, err := s.deps.SubscribeRepo.GetSubscribe(ctx, id)
		if err != nil || sub == nil {
			continue
		}
		out = append(out, sub)
	}
	return out, nil
}

func (s *Server) handleListSubscribes(w http.ResponseWriter, r *http.Request) {
	if s.deps.SubscribeRepo == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	includeDecisions := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include_decisions")), "true")
	filterIDs := parsePositiveIDsQuery(r.URL.Query().Get("ids"))
	var (
		list []*chain.SubscribeRecord
		err  error
	)
	if len(filterIDs) > 0 {
		list, err = s.listSubscribesByIDs(r.Context(), filterIDs, includeDecisions)
	} else if includeDecisions {
		list, err = s.listAllUnarchivedSubscribes(r.Context())
	} else {
		// 先以紧凑模式加载（跳过巨型 candidates 反序列化与脱敏），再做视图补充
		list, err = s.listAllUnarchivedSubscribesCompact(r.Context())
	}
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询订阅列表失败")
		return
	}
	if list == nil {
		list = []*chain.SubscribeRecord{}
	}
	if p, ok := PrincipalFromContext(r.Context()); !ok || !p.IsAdmin() {
		filtered := make([]*chain.SubscribeRecord, 0, len(list))
		for _, sub := range list {
			if s.canManageSubscribe(r, sub) {
				filtered = append(filtered, sub)
			}
		}
		list = filtered
	}
	s.enrichSubscribeViews(list)
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleGetSubscribe(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 || s.deps.SubscribeRepo == nil {
		writeDetailError(w, http.StatusNotFound, "订阅不存在")
		return
	}
	sub, err := s.deps.SubscribeRepo.GetSubscribe(r.Context(), id)
	if err != nil || sub == nil {
		writeDetailError(w, http.StatusNotFound, "订阅不存在")
		return
	}
	if !s.canManageSubscribe(r, sub) {
		writeDetailError(w, http.StatusForbidden, "无权查看他人订阅")
		return
	}
	s.enrichSubscribeViews([]*chain.SubscribeRecord{sub})
	writeJSON(w, http.StatusOK, sub)
}

// subscribeBoolFields 列出存量订阅载荷中可能以 0/1 整型或 true/false 布尔形式传入的全部字段。
var subscribeBoolFields = []string{
	"best_version",
	"best_version_full",
	"hold_for_best_version",
	"replace_old_on_upgrade",
	"search_imdbid",
	"skip_library_check",
	"include_variants",
	"backfill_on_first_download",
	"manual_total_episode",
}

func coerceFlexBool(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case float64:
		return x != 0, true
	case int:
		return x != 0, true
	case int64:
		return x != 0, true
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "1", "true", "yes", "on":
			return true, true
		case "0", "false", "no", "off", "":
			return false, true
		}
	case nil:
		return false, true
	}
	return false, false
}

func coerceFlexInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		if x < math.MinInt || x > math.MaxInt {
			return 0, false
		}
		return int(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x {
			return 0, false
		}
		if x < float64(math.MinInt32) || x > float64(math.MaxInt32) {
			return 0, false
		}
		return int(x), true
	case string:
		trimmed := strings.TrimSpace(x)
		if trimmed == "" {
			return 0, true
		}
		n, err := strconv.Atoi(trimmed)
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

func coerceSubscribePositiveInt(val any) (int, bool) {
	switch v := val.(type) {
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || v <= 0 {
			return 0, false
		}
		return int(v), true
	case int:
		if v <= 0 {
			return 0, false
		}
		return v, true
	case int64:
		if v <= 0 {
			return 0, false
		}
		return int(v), true
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return 0, false
		}
		n, err := strconv.Atoi(s)
		if err != nil || n <= 0 {
			return 0, false
		}
		return n, true
	default:
		return 0, false
	}
}

func coerceSubscribeString(val any) string {
	switch v := val.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v {
			return ""
		}
		return strconv.FormatInt(int64(v), 10)
	case int:
		return strconv.Itoa(v)
	case int64:
		return strconv.FormatInt(v, 10)
	default:
		return ""
	}
}

func normalizeSubscribeMediaSource(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "themoviedb", "tmdb":
		return "tmdb"
	case "douban":
		return "douban"
	case "bangumi":
		return "bangumi"
	case "imdb":
		return "imdb"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

// normalizeSubscribeExternalIDAliases 兼容 tmdb_id / douban_id / bangumi_id / imdb_id 别名键
// 以及 media_source / mediaid_prefix + media_id / mediaid 组合输入。
func normalizeSubscribeExternalIDAliases(raw map[string]any, present map[string]bool) {
	if raw == nil {
		return
	}
	if cur, ok := coerceSubscribePositiveInt(raw["tmdbid"]); !ok || cur <= 0 {
		if v, ok2 := coerceSubscribePositiveInt(raw["tmdb_id"]); ok2 && v > 0 {
			raw["tmdbid"] = v
			present["tmdbid"] = true
		}
	}
	if coerceSubscribeString(raw["doubanid"]) == "" {
		if s := coerceSubscribeString(raw["douban_id"]); s != "" {
			raw["doubanid"] = s
			present["doubanid"] = true
		}
	}
	if cur, ok := coerceSubscribePositiveInt(raw["bangumiid"]); !ok || cur <= 0 {
		if v, ok2 := coerceSubscribePositiveInt(raw["bangumi_id"]); ok2 && v > 0 {
			raw["bangumiid"] = v
			present["bangumiid"] = true
		}
	}
	if coerceSubscribeString(raw["imdbid"]) == "" {
		if s := coerceSubscribeString(raw["imdb_id"]); s != "" {
			raw["imdbid"] = s
			present["imdbid"] = true
		}
	}

	rawMediaID := coerceSubscribeString(raw["media_id"])
	if rawMediaID == "" {
		rawMediaID = coerceSubscribeString(raw["mediaid"])
	}
	if rawMediaID == "" {
		return
	}
	source := normalizeSubscribeMediaSource(coerceSubscribeString(raw["media_source"]))
	if source == "" {
		source = normalizeSubscribeMediaSource(coerceSubscribeString(raw["mediaid_prefix"]))
	}
	idBody := rawMediaID
	if idx := strings.IndexByte(rawMediaID, ':'); idx > 0 {
		if prefix := normalizeSubscribeMediaSource(rawMediaID[:idx]); prefix != "" {
			source = prefix
			idBody = strings.TrimSpace(rawMediaID[idx+1:])
		}
	}
	if idBody == "" {
		return
	}
	switch source {
	case "tmdb":
		if cur, ok := coerceSubscribePositiveInt(raw["tmdbid"]); !ok || cur <= 0 {
			if v, ok2 := coerceSubscribePositiveInt(idBody); ok2 && v > 0 {
				raw["tmdbid"] = v
				present["tmdbid"] = true
			}
		}
	case "douban":
		if coerceSubscribeString(raw["doubanid"]) == "" {
			raw["doubanid"] = idBody
			present["doubanid"] = true
		}
	case "bangumi":
		if cur, ok := coerceSubscribePositiveInt(raw["bangumiid"]); !ok || cur <= 0 {
			if v, ok2 := coerceSubscribePositiveInt(idBody); ok2 && v > 0 {
				raw["bangumiid"] = v
				present["bangumiid"] = true
			}
		}
	case "imdb":
		if coerceSubscribeString(raw["imdbid"]) == "" {
			raw["imdbid"] = idBody
			present["imdbid"] = true
		}
	}
}

// decodeSubscribeRecordWithMask 兼容存量 SQLite/旧前端传入 0/1 与 true/false 混合布尔、
// note 为纯文本或数组/对象载荷，同时返回请求体中实际出现的字段掩码供 PUT 增量合并。
func decodeSubscribeRecordWithMask(r *http.Request) (chain.SubscribeRecord, map[string]bool, error) {
	var raw map[string]any
	if err := decodeJSONBody(r, &raw); err != nil {
		return chain.SubscribeRecord{}, nil, err
	}
	present := make(map[string]bool, len(raw))
	for k := range raw {
		present[k] = true
	}
	normalizeSubscribeExternalIDAliases(raw, present)

	var manualTotalEp *bool
	var skipNotify bool
	if rawSN, hasSN := raw["skip_notify"]; hasSN {
		b, ok := coerceFlexBool(rawSN)
		if !ok {
			return chain.SubscribeRecord{}, nil, errors.New("skip_notify 参数无效")
		}
		skipNotify = b
		delete(raw, "skip_notify")
	}
	if rawYear, hasYear := raw["year"]; hasYear && rawYear != nil {
		switch yv := rawYear.(type) {
		case float64:
			if math.IsNaN(yv) || math.IsInf(yv, 0) || math.Trunc(yv) != yv {
				return chain.SubscribeRecord{}, nil, fmt.Errorf("年份必须为 %d-%d 之间的有效整数", chain.MinSubscribeYear, chain.MaxSubscribeYear)
			}
			if yv == 0 {
				raw["year"] = ""
			} else if yv < float64(chain.MinSubscribeYear) || yv > float64(chain.MaxSubscribeYear) {
				return chain.SubscribeRecord{}, nil, fmt.Errorf("年份超出合法范围 (%d-%d)", chain.MinSubscribeYear, chain.MaxSubscribeYear)
			} else {
				raw["year"] = strconv.Itoa(int(yv))
			}
		case int:
			if yv == 0 {
				raw["year"] = ""
			} else if yv < chain.MinSubscribeYear || yv > chain.MaxSubscribeYear {
				return chain.SubscribeRecord{}, nil, fmt.Errorf("年份超出合法范围 (%d-%d)", chain.MinSubscribeYear, chain.MaxSubscribeYear)
			} else {
				raw["year"] = strconv.Itoa(yv)
			}
		case string:
			// 保持字符串，由后续 ValidateSubscribeYear 统一校验范围
		default:
			return chain.SubscribeRecord{}, nil, fmt.Errorf("年份格式无效，必须为 %d-%d 之间的整数", chain.MinSubscribeYear, chain.MaxSubscribeYear)
		}
	}
	for _, field := range subscribeBoolFields {
		if val, exists := raw[field]; exists {
			if b, ok := coerceFlexBool(val); ok {
				if field == "manual_total_episode" {
					v := b
					manualTotalEp = &v
					delete(raw, field)
				} else {
					raw[field] = b
				}
			}
		}
	}

	// 兼容前端传 note: "纯文本" / note: [1,2,3] / user_note: "纯文本" / note: {"user_note": "..."}
	var userNoteFromPayload *string
	if rawUN, hasUN := raw["user_note"]; hasUN {
		if s, ok := rawUN.(string); ok {
			v := s
			userNoteFromPayload = &v
		} else if rawUN == nil {
			v := ""
			userNoteFromPayload = &v
		}
	}
	if rawNote, hasNote := raw["note"]; hasNote {
		switch nv := rawNote.(type) {
		case string:
			v := nv
			if userNoteFromPayload == nil {
				userNoteFromPayload = &v
			}
			noteObj := map[string]any{}
			if *userNoteFromPayload != "" {
				noteObj["user_note"] = *userNoteFromPayload
			}
			raw["note"] = noteObj
			present["note_is_string"] = true
		case []any:
			// 兼容存量 Python JSON 数组（已完成集数列表）
			if _, hasComp := raw["completed_episodes"]; !hasComp {
				eps := make([]int, 0, len(nv))
				for _, item := range nv {
					switch x := item.(type) {
					case float64:
						eps = append(eps, int(x))
					case int:
						eps = append(eps, x)
					}
				}
				raw["completed_episodes"] = eps
			}
			delete(raw, "note")
		case map[string]any:
			if userNoteFromPayload != nil {
				if *userNoteFromPayload != "" {
					nv["user_note"] = *userNoteFromPayload
				} else {
					delete(nv, "user_note")
				}
			} else if existingUN, ok := nv["user_note"].(string); ok {
				v := existingUN
				userNoteFromPayload = &v
			}
		case nil:
			delete(raw, "note")
		}
	}
	if userNoteFromPayload != nil {
		raw["user_note"] = *userNoteFromPayload
	}

	b, err := json.Marshal(raw)
	if err != nil {
		return chain.SubscribeRecord{}, nil, err
	}
	var rec chain.SubscribeRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		return chain.SubscribeRecord{}, nil, err
	}
	if userNoteFromPayload != nil {
		rec.UserNote = *userNoteFromPayload
		if rec.Note == nil {
			rec.Note = map[string]any{}
		}
		if rec.UserNote != "" {
			rec.Note["user_note"] = rec.UserNote
		} else {
			delete(rec.Note, "user_note")
		}
	}
	if manualTotalEp != nil {
		rec.ManualTotalEpisode = *manualTotalEp
		if rec.Note == nil {
			rec.Note = map[string]any{}
		}
		rec.Note["manual_total_episode"] = *manualTotalEp
	}
	rec.SkipNotify = skipNotify
	return rec, present, nil
}

// decodeSubscribeRecord 兼容存量 SQLite/旧前端传入 0/1 与 true/false 混合布尔及 note 纯文本载荷。
func decodeSubscribeRecord(r *http.Request) (chain.SubscribeRecord, error) {
	rec, _, err := decodeSubscribeRecordWithMask(r)
	return rec, err
}

func isCloudStorageSavePath(rawSavePath, targetStorage string) (string, bool) {
	ts := strings.ToLower(strings.TrimSpace(targetStorage))
	s := strings.TrimSpace(rawSavePath)
	for _, pref := range []string{"u115:", "115:", "u139:", "139:"} {
		if len(s) >= len(pref) && strings.EqualFold(s[:len(pref)], pref) {
			return strings.TrimSpace(s[len(pref):]), true
		}
	}
	if ts == "u115" || ts == "115" || ts == "u139" || ts == "139" {
		return s, true
	}
	return s, false
}

func (s *Server) isKnownStorageSlug(ctx context.Context, raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.EqualFold(trimmed, "auto") {
		return true
	}
	norm := normalizeManualStorageSlug(trimmed)
	if norm == "local" {
		return true
	}
	if norm == "u115" && s.deps.Cloud115 != nil && (s.deps.Cloud115.HasCookieChannel() || s.deps.Cloud115.HasOpenAPIChannel()) {
		return true
	}
	if norm == "u139" && s.deps.Cloud139 != nil && s.deps.Cloud139.HasAuth() {
		return true
	}
	if s.deps.DB != nil {
		for _, item := range s.loadConfigMapSlice(ctx, "Storages") {
			typ := strings.TrimSpace(stringVal(item, "type", ""))
			name := strings.TrimSpace(stringVal(item, "name", ""))
			if typ != "" && (strings.EqualFold(typ, trimmed) || normalizeManualStorageSlug(typ) == norm) {
				return true
			}
			if name != "" && (strings.EqualFold(name, trimmed) || normalizeManualStorageSlug(name) == norm) {
				return true
			}
		}
	}
	return false
}

func sameEpisodeGroupPtr(a, b *string) bool {
	sa, sb := "", ""
	if a != nil {
		sa = strings.TrimSpace(*a)
	}
	if b != nil {
		sb = strings.TrimSpace(*b)
	}
	return sa == sb
}

func (s *Server) isKnownDownloaderName(ctx context.Context, name string) bool {
	want := strings.TrimSpace(name)
	if want == "" {
		return true
	}
	if s.deps.Downloader != nil {
		if _, ok := s.deps.Downloader.GetConfig(want); ok {
			return true
		}
		for _, n := range s.deps.Downloader.ListNames() {
			if strings.EqualFold(strings.TrimSpace(n), want) {
				return true
			}
		}
	}
	if s.deps.DB != nil {
		for _, item := range s.loadConfigMapSlice(ctx, "Downloaders") {
			if strings.EqualFold(stringVal(item, "name", ""), want) {
				return true
			}
		}
	}
	return false
}

func (s *Server) isKnownFilterProfileName(ctx context.Context, name string) bool {
	want := strings.TrimSpace(name)
	if want == "" {
		return true
	}
	if strings.EqualFold(want, "default") || want == "默认" || want == "默认 4K 洗版" || want == "默认4K洗版" {
		return true
	}
	if s.deps.FilterEngine != nil {
		if _, ok := s.deps.FilterEngine.GetProfile(want); ok {
			return true
		}
		for _, p := range s.deps.FilterEngine.ListProfiles() {
			if strings.EqualFold(strings.TrimSpace(p.Name), want) {
				return true
			}
		}
	}
	if s.deps.DB != nil {
		for _, p := range LoadStructuredFilterProfiles(ctx, s.deps.DB) {
			if strings.EqualFold(strings.TrimSpace(p.Name), want) {
				return true
			}
		}
		for _, legacyKey := range []string{"FilterRuleGroups", "UserFilterRuleGroups"} {
			for _, item := range s.loadConfigMapSlice(ctx, legacyKey) {
				if strings.EqualFold(stringVal(item, "name", ""), want) {
					return true
				}
			}
		}
	}
	return false
}

func (s *Server) validateSingleSubscribeSavePath(rawSavePath, targetStorage string) (string, int, string) {
	trimmed := stripLocalStoragePrefix(rawSavePath)
	if trimmed == "" {
		return "", 0, ""
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return "", http.StatusBadRequest, "保存路径包含非法字符"
	}
	if cloudPath, isCloud := isCloudStorageSavePath(trimmed, targetStorage); isCloud {
		if cloudPath == "" || !strings.HasPrefix(cloudPath, "/") {
			return "", http.StatusBadRequest, "保存路径必须为以 / 开头的绝对路径"
		}
		if domain.HasDotDotSegment(cloudPath) {
			return "", http.StatusBadRequest, "非法保存路径：禁止包含 '..' 路径穿越"
		}
		return trimmed, 0, ""
	}
	if domain.HasDotDotSegment(trimmed) {
		return "", http.StatusBadRequest, "非法保存路径：禁止包含 '..' 路径穿越"
	}
	if !strings.HasPrefix(trimmed, "/") {
		return "", http.StatusBadRequest, "保存路径必须为以 / 开头的绝对路径"
	}
	cfgDirs, dbFiles := s.protectedConfigAndDBPaths()
	cleanPath, status, msg := domain.ValidateSafeLocalPath(trimmed, domain.PathGuardOptions{
		ProtectedDirs:  cfgDirs,
		ProtectedFiles: dbFiles,
	})
	if status != domain.PathStatusOK {
		return "", status, msg
	}
	return cleanPath, 0, ""
}

func (s *Server) validateSubscribeRelationsAndBounds(ctx context.Context, rec *chain.SubscribeRecord) (int, string) {
	if rec == nil {
		return http.StatusBadRequest, "订阅参数无效"
	}
	normYear, yerr := chain.ValidateSubscribeYear(rec.Year)
	if yerr != nil {
		return http.StatusBadRequest, yerr.Error()
	}
	rec.Year = normYear
	if rec.TMDBID < 0 {
		return http.StatusBadRequest, "tmdbid 不能为负数"
	}
	if rec.BangumiID < 0 {
		return http.StatusBadRequest, "bangumiid 不能为负数"
	}
	if rec.Season < 0 || rec.Season > chain.MaxSubscribeSeasonNumber {
		return http.StatusBadRequest, fmt.Sprintf("季号超出合法范围 (0-%d)", chain.MaxSubscribeSeasonNumber)
	}
	if rec.StartEpisode < 0 {
		return http.StatusBadRequest, "起始集数不能为负数"
	}
	if rec.TotalEpisode < 0 {
		return http.StatusBadRequest, "总集数不能为负数"
	}
	if rec.LackEpisode < 0 {
		return http.StatusBadRequest, "缺失集数不能为负数"
	}
	if rec.UpgradeMinDelta < 0 {
		return http.StatusBadRequest, "升级最小分差 (upgrade_min_delta) 不能为负数"
	}
	normMode, merr := chain.ValidateVersionMode(rec.VersionMode)
	if merr != nil {
		return http.StatusBadRequest, merr.Error()
	}
	rec.VersionMode = normMode
	normVariants, verr := chain.ValidateIncludeVariantTypes(rec.IncludeVariantTypes)
	if verr != nil {
		return http.StatusBadRequest, verr.Error()
	}
	rec.IncludeVariantTypes = normVariants
	if err := chain.ValidateSubscribeRegex("include ", rec.Include); err != nil {
		return http.StatusBadRequest, err.Error()
	}
	if err := chain.ValidateSubscribeRegex("exclude ", rec.Exclude); err != nil {
		return http.StatusBadRequest, err.Error()
	}
	if err := chain.ValidateEpisodeOffset(rec.EpisodeOffset); err != nil {
		return http.StatusBadRequest, err.Error()
	}
	if rec.Note != nil {
		if rawEO, ok := rec.Note["episode_offset"].(string); ok && strings.TrimSpace(rawEO) != "" {
			if err := chain.ValidateEpisodeOffset(rawEO); err != nil {
				return http.StatusBadRequest, err.Error()
			}
		}
	}
	if err := chain.ValidateAndNormalizeVersionRules(rec.VersionRules); err != nil {
		return http.StatusBadRequest, err.Error()
	}
	if rec.TotalEpisode > 0 {
		if rec.StartEpisode > rec.TotalEpisode {
			return http.StatusBadRequest, fmt.Sprintf("起始集数(%d)不能大于总集数(%d)", rec.StartEpisode, rec.TotalEpisode)
		}
		if rec.LackEpisode > rec.TotalEpisode {
			return http.StatusBadRequest, fmt.Sprintf("缺失集数(%d)不能大于总集数(%d)", rec.LackEpisode, rec.TotalEpisode)
		}
		if rec.StartEpisode > 1 {
			maxEffective := rec.TotalEpisode - rec.StartEpisode + 1
			if rec.LackEpisode > maxEffective {
				return http.StatusBadRequest, fmt.Sprintf("缺失集数(%d)不能大于有效待追集数(%d)", rec.LackEpisode, maxEffective)
			}
		}
	}

	if ts := strings.TrimSpace(rec.TargetStorage); ts != "" && !s.isKnownStorageSlug(ctx, ts) {
		return http.StatusBadRequest, fmt.Sprintf("指定的目标存储 %q 不存在", ts)
	}
	if rec.Note != nil {
		if rawTS, ok := rec.Note["target_storage"].(string); ok && strings.TrimSpace(rawTS) != "" {
			if !s.isKnownStorageSlug(ctx, rawTS) {
				return http.StatusBadRequest, fmt.Sprintf("指定的目标存储 %q 不存在", strings.TrimSpace(rawTS))
			}
		}
	}

	// 汇总待校验的站点 ID、下载器、过滤规则组与保存路径（含多版本规则）
	var allSiteIDs []int64
	allSiteIDs = append(allSiteIDs, rec.Sites...)
	for _, vr := range rec.VersionRules {
		allSiteIDs = append(allSiteIDs, vr.Sites...)
		if vr.Settings != nil {
			allSiteIDs = append(allSiteIDs, vr.Settings.Sites...)
		}
	}
	if len(allSiteIDs) > 0 {
		for _, sid := range allSiteIDs {
			if sid <= 0 {
				return http.StatusBadRequest, fmt.Sprintf("关联站点 ID 无效: %d", sid)
			}
		}
		if s.deps.DB != nil {
			sites, err := s.deps.DB.ListSites(ctx)
			if err != nil {
				return http.StatusInternalServerError, "校验关联站点失败"
			}
			validSites := make(map[int64]struct{}, len(sites))
			for _, st := range sites {
				validSites[st.ID] = struct{}{}
			}
			for _, sid := range allSiteIDs {
				if _, ok := validSites[sid]; !ok {
					return http.StatusBadRequest, fmt.Sprintf("关联站点 ID %d 不存在", sid)
				}
			}
		}
	}

	if dl := strings.TrimSpace(rec.Downloader); dl != "" {
		if !s.isKnownDownloaderName(ctx, dl) {
			return http.StatusBadRequest, fmt.Sprintf("指定的下载器 %q 不存在", dl)
		}
	}
	for _, vr := range rec.VersionRules {
		if dl := strings.TrimSpace(vr.Downloader); dl != "" && !s.isKnownDownloaderName(ctx, dl) {
			return http.StatusBadRequest, fmt.Sprintf("版本规则指定的下载器 %q 不存在", dl)
		}
	}

	var allFilterGroups []string
	allFilterGroups = append(allFilterGroups, rec.FilterGroups...)
	for _, vr := range rec.VersionRules {
		allFilterGroups = append(allFilterGroups, vr.FilterGroups...)
		if vr.Settings != nil {
			allFilterGroups = append(allFilterGroups, vr.Settings.FilterGroups...)
		}
	}
	for _, fg := range allFilterGroups {
		trimmedFG := strings.TrimSpace(fg)
		if trimmedFG == "" {
			continue
		}
		if !s.isKnownFilterProfileName(ctx, trimmedFG) {
			return http.StatusBadRequest, fmt.Sprintf("过滤规则组 %q 不存在", trimmedFG)
		}
	}

	if cleanSP, st, msg := s.validateSingleSubscribeSavePath(rec.SavePath, rec.TargetStorage); st != 0 {
		return st, msg
	} else if rec.SavePath != "" {
		rec.SavePath = cleanSP
	}
	for i := range rec.VersionRules {
		if vrSP := strings.TrimSpace(rec.VersionRules[i].SavePath); vrSP != "" {
			cleanSP, st, msg := s.validateSingleSubscribeSavePath(vrSP, rec.TargetStorage)
			if st != 0 {
				return st, msg
			}
			rec.VersionRules[i].SavePath = cleanSP
		}
		if rec.VersionRules[i].Settings != nil && strings.TrimSpace(rec.VersionRules[i].Settings.SavePath) != "" {
			cleanSP, st, msg := s.validateSingleSubscribeSavePath(rec.VersionRules[i].Settings.SavePath, rec.TargetStorage)
			if st != 0 {
				return st, msg
			}
			rec.VersionRules[i].Settings.SavePath = cleanSP
		}
	}
	return 0, ""
}

func (s *Server) fetchAuthoritativeMediaForSubscribe(ctx context.Context, mtype domain.MediaType, tmdbID int) (*domain.MediaInfo, error) {
	if tmdbID <= 0 {
		return nil, errors.New("无效的 TMDBID")
	}
	qCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	if s.deps.Metadata != nil {
		res, err := s.deps.Metadata.Scrape(qCtx, metadata.ScrapeQuery{
			TMDBID:    tmdbID,
			MediaType: mtype,
		})
		if err == nil && res != nil && res.Media != nil && strings.TrimSpace(res.Media.Title) != "" {
			if res.Media.TMDBID == 0 || res.Media.TMDBID == tmdbID {
				return res.Media, nil
			}
		}
	}
	if s.deps.MediaChain != nil {
		detail, err := s.deps.MediaChain.GetDetail(qCtx, "tmdb", strconv.Itoa(tmdbID), mtype)
		if err == nil && detail != nil && strings.TrimSpace(detail.Title) != "" {
			if detail.TMDBID == 0 || detail.TMDBID == tmdbID {
				return detail, nil
			}
		}
	}
	return nil, fmt.Errorf("未查询到 TMDBID=%d (%s) 的有效媒体元数据", tmdbID, mtype)
}

func (s *Server) handleAddSubscribe(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := PrincipalFromContext(ctx)
	rec, present, err := decodeSubscribeRecordWithMask(r)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(rec.Name) == "" {
		writeDetailError(w, http.StatusBadRequest, "订阅参数无效")
		return
	}
	// 同步兼容放在 note 里的顶层字段，避免 encodeSubscribeNote 持久化时被旧零值覆盖
	if rec.Note != nil {
		if !present["hold_for_best_version"] {
			if v, exists := rec.Note["hold_for_best_version"]; exists {
				b, ok := coerceFlexBool(v)
				if !ok {
					writeDetailError(w, http.StatusBadRequest, "note.hold_for_best_version 参数无效")
					return
				}
				rec.HoldForBestVersion = b
			}
		}
		if !present["replace_old_on_upgrade"] {
			if v, exists := rec.Note["replace_old_on_upgrade"]; exists {
				b, ok := coerceFlexBool(v)
				if !ok {
					writeDetailError(w, http.StatusBadRequest, "note.replace_old_on_upgrade 参数无效")
					return
				}
				rec.ReplaceOldOnUpgrade = b
			}
		}
		if !present["backfill_on_first_download"] {
			if v, exists := rec.Note["backfill_on_first_download"]; exists {
				b, ok := coerceFlexBool(v)
				if !ok {
					writeDetailError(w, http.StatusBadRequest, "note.backfill_on_first_download 参数无效")
					return
				}
				rec.BackfillOnFirstDL = b
			}
		}
		if !present["upgrade_min_delta"] {
			if v, exists := rec.Note["upgrade_min_delta"]; exists {
				n, ok := coerceFlexInt(v)
				if !ok {
					writeDetailError(w, http.StatusBadRequest, "note.upgrade_min_delta 参数无效")
					return
				}
				rec.UpgradeMinDelta = n
			}
		}
		if !present["release_group"] {
			if v, ok := rec.Note["release_group"].(string); ok {
				rec.ReleaseGroup = v
			}
		}
		if !present["episode_offset"] {
			if v, ok := rec.Note["episode_offset"].(string); ok {
				rec.EpisodeOffset = v
			}
		}
		if !present["target_storage"] {
			if v, ok := rec.Note["target_storage"].(string); ok {
				rec.TargetStorage = v
			}
		}
	}
	rawType := strings.TrimSpace(string(rec.Type))
	normType := domain.NormalizeMediaType(rawType)
	if rawType == "" || (normType != domain.MediaTypeMovie && normType != domain.MediaTypeTV) {
		writeDetailError(w, http.StatusBadRequest, "订阅媒体类型无效（仅支持 电影/movie 或 电视剧/tv）")
		return
	}
	rec.Type = normType
	if rawState := strings.TrimSpace(rec.State); rawState != "" && !chain.IsValidSubscribeState(rawState) {
		writeDetailError(w, http.StatusBadRequest, "订阅状态无效")
		return
	}
	rec.State = chain.NormalizeSubscribeState(rec.State)
	rec.SavePath = stripLocalStoragePrefix(rec.SavePath)
	if st, msg := s.validateSubscribeRelationsAndBounds(ctx, &rec); st != 0 {
		writeDetailError(w, st, msg)
		return
	}
	// 创建订阅时忽略客户端注入的运行态进度字段，统一交由后端按总集数/起始集与媒体库实时计算
	rec.MissingEpisodes = nil
	rec.CompletedEpisodes = nil
	rec.ExistingRelPaths = nil
	rec.EpisodePriority = nil
	rec.CurrentPriority = 0
	rec.VersionProgress = nil
	rec.DecisionSummary = nil
	rec.LackEpisode = 0
	if rec.Note != nil {
		delete(rec.Note, "missing_episodes")
		delete(rec.Note, "completed_episodes")
		delete(rec.Note, "existing_rel_paths")
		delete(rec.Note, "rss_unlocked_episodes")
	}
	// RBAC：非超级管理员强制绑定当前登录用户，禁止伪造他人/孤儿归属；超管留空时默认当前用户
	if p != nil && p.User != nil {
		if !p.IsAdmin() {
			rec.Username = p.User.Name
		} else if strings.TrimSpace(rec.Username) == "" {
			rec.Username = p.User.Name
		}
	}
	if present["season"] && rec.Season == 0 && rec.Type == domain.MediaTypeTV {
		if rec.Note == nil {
			rec.Note = map[string]any{}
		}
		rec.Note["explicit_season_zero"] = true
	}
	if rec.ReleaseGroup != "" || rec.EpisodeOffset != "" || rec.TargetStorage != "" {
		if rec.Note == nil {
			rec.Note = map[string]any{}
		}
		if rec.ReleaseGroup != "" {
			rec.Note["release_group"] = rec.ReleaseGroup
		}
		if rec.EpisodeOffset != "" {
			rec.Note["episode_offset"] = rec.EpisodeOffset
		}
		if rec.TargetStorage != "" {
			rec.Note["target_storage"] = rec.TargetStorage
		}
	}
	if s.deps.SubscribeChain == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "订阅链未初始化"})
		return
	}
	isSuper := p.IsAdmin()
	id, err := s.deps.SubscribeChain.AddSubscribe(ctx, &rec, isSuper, false)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSubscribe).WarnContext(ctx, "新增订阅失败",
				"name", rec.Name,
				"type", string(rec.Type),
				"season", rec.Season,
				"actor", actorFromContext(ctx),
				"error", err.Error(),
			)
		}
		if errors.Is(err, chain.ErrInvalidSubscribeParam) {
			writeDetailError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSubscribe).InfoContext(ctx, "已新增订阅",
			"sub_id", id,
			"name", rec.Name,
			"type", string(rec.Type),
			"season", rec.Season,
			"actor", actorFromContext(ctx),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "添加订阅成功", Data: map[string]any{"id": id}})
	s.invalidateSubscribeCalendarCache()
}

func (s *Server) handleUpdateSubscribe(w http.ResponseWriter, r *http.Request) {
	if s.deps.SubscribeRepo == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "订阅仓储未初始化"})
		return
	}
	rec, present, err := decodeSubscribeRecordWithMask(r)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	if rawPathID := strings.TrimSpace(r.PathValue("id")); rawPathID != "" {
		pathID, perr := strconv.ParseInt(rawPathID, 10, 64)
		if perr != nil || pathID <= 0 {
			writeDetailError(w, http.StatusBadRequest, "订阅 ID 无效")
			return
		}
		if rec.ID > 0 && rec.ID != pathID {
			writeDetailError(w, http.StatusBadRequest, "路径订阅 ID 与请求体 ID 不一致")
			return
		}
		rec.ID = pathID
	}
	if rec.ID <= 0 {
		writeDetailError(w, http.StatusBadRequest, "订阅更新参数无效")
		return
	}
	if present["type"] {
		rawType := strings.TrimSpace(string(rec.Type))
		normType := domain.NormalizeMediaType(rawType)
		if rawType == "" || (normType != domain.MediaTypeMovie && normType != domain.MediaTypeTV) {
			writeDetailError(w, http.StatusBadRequest, "订阅媒体类型无效（仅支持 电影/movie 或 电视剧/tv）")
			return
		}
		rec.Type = normType
	}
	if present["state"] {
		rawState := strings.TrimSpace(rec.State)
		if rawState != "" && !chain.IsValidSubscribeState(rawState) {
			writeDetailError(w, http.StatusBadRequest, "订阅状态无效")
			return
		}
	}
	if s.deps.SubscribeChain != nil {
		unlock, lerr := s.deps.SubscribeChain.AcquireSubscribeLock(r.Context(), rec.ID)
		if lerr != nil {
			writeDetailError(w, http.StatusInternalServerError, "获取订阅锁失败")
			return
		}
		defer unlock()
	}
	existing, err := s.getSubscribeLite(r.Context(), rec.ID)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询存量订阅失败")
		return
	}
	if existing == nil {
		writeDetailError(w, http.StatusNotFound, "订阅不存在")
		return
	}
	if !s.canManageSubscribe(r, existing) {
		writeDetailError(w, http.StatusForbidden, "无权修改他人订阅")
		return
	}

	// 增量合并用户可编辑字段，严禁覆盖清空运行态字段，也严禁通过通用 PUT 篡改订阅所属 username：
	// DecisionSummary / CompletedEpisodes / MissingEpisodes / ExistingRelPaths /
	// EpisodePriority / CurrentPriority / VersionProgress / LastUpdate / Username
	merged := *existing
	if present["name"] && strings.TrimSpace(rec.Name) != "" {
		merged.Name = rec.Name
	}
	if present["year"] {
		merged.Year = rec.Year
	}
	if present["type"] && strings.TrimSpace(string(rec.Type)) != "" {
		merged.Type = domain.NormalizeMediaType(string(rec.Type))
	}
	if present["keyword"] {
		merged.Keyword = rec.Keyword
	}
	tmdbChanged := false
	if present["tmdbid"] {
		if rec.TMDBID < 0 {
			writeDetailError(w, http.StatusBadRequest, "tmdbid 不能为负数")
			return
		}
		if rec.TMDBID != existing.TMDBID {
			tmdbChanged = true
		}
		merged.TMDBID = rec.TMDBID
	}
	if present["imdbid"] {
		merged.IMDBID = rec.IMDBID
	}
	if present["doubanid"] {
		merged.DoubanID = rec.DoubanID
	}
	if present["bangumiid"] {
		merged.BangumiID = rec.BangumiID
	}
	if present["season"] {
		merged.Season = rec.Season
		if merged.Type == domain.MediaTypeTV {
			if merged.Note == nil {
				merged.Note = map[string]any{}
			}
			if rec.Season == 0 {
				merged.Note["explicit_season_zero"] = true
			} else {
				delete(merged.Note, "explicit_season_zero")
			}
		}
	}
	if present["poster"] {
		merged.Poster = rec.Poster
	}
	if present["backdrop"] {
		merged.Backdrop = rec.Backdrop
	}
	if present["description"] {
		merged.Description = rec.Description
	}
	if present["vote"] {
		merged.Vote = rec.Vote
	}
	if present["custom_words"] {
		merged.CustomWords = rec.CustomWords
	}
	if present["total_episode"] {
		merged.TotalEpisode = rec.TotalEpisode
	}
	if present["start_episode"] {
		merged.StartEpisode = rec.StartEpisode
	}
	if present["lack_episode"] {
		merged.LackEpisode = rec.LackEpisode
	}
	if present["state"] && strings.TrimSpace(rec.State) != "" {
		merged.State = chain.NormalizeSubscribeState(rec.State)
	}
	if present["sites"] {
		merged.Sites = rec.Sites
	}
	if present["downloader"] {
		merged.Downloader = rec.Downloader
	}
	if present["save_path"] {
		merged.SavePath = stripLocalStoragePrefix(rec.SavePath)
	}
	if present["filter_groups"] {
		merged.FilterGroups = rec.FilterGroups
	}
	if present["include"] {
		merged.Include = rec.Include
	}
	if present["exclude"] {
		merged.Exclude = rec.Exclude
	}
	if present["quality"] {
		merged.Quality = rec.Quality
	}
	if present["resolution"] {
		merged.Resolution = rec.Resolution
	}
	if present["effect"] {
		merged.Effect = rec.Effect
	}
	if present["release_group"] {
		merged.ReleaseGroup = rec.ReleaseGroup
		if merged.Note == nil {
			merged.Note = map[string]any{}
		}
		if strings.TrimSpace(rec.ReleaseGroup) != "" {
			merged.Note["release_group"] = strings.TrimSpace(rec.ReleaseGroup)
		} else {
			delete(merged.Note, "release_group")
		}
	}
	if present["episode_offset"] {
		merged.EpisodeOffset = rec.EpisodeOffset
		if merged.Note == nil {
			merged.Note = map[string]any{}
		}
		if strings.TrimSpace(rec.EpisodeOffset) != "" {
			merged.Note["episode_offset"] = strings.TrimSpace(rec.EpisodeOffset)
		} else {
			delete(merged.Note, "episode_offset")
		}
	}
	if present["target_storage"] {
		merged.TargetStorage = rec.TargetStorage
		if merged.Note == nil {
			merged.Note = map[string]any{}
		}
		if strings.TrimSpace(rec.TargetStorage) != "" {
			merged.Note["target_storage"] = strings.TrimSpace(rec.TargetStorage)
		} else {
			delete(merged.Note, "target_storage")
		}
	}
	if present["best_version"] {
		merged.BestVersion = rec.BestVersion
	}
	if present["best_version_full"] {
		merged.BestVersionFull = rec.BestVersionFull
	}
	if present["hold_for_best_version"] {
		merged.HoldForBestVersion = rec.HoldForBestVersion
	}
	if present["replace_old_on_upgrade"] {
		merged.ReplaceOldOnUpgrade = rec.ReplaceOldOnUpgrade
	}
	if present["upgrade_min_delta"] {
		merged.UpgradeMinDelta = rec.UpgradeMinDelta
	}
	if present["version_mode"] {
		merged.VersionMode = rec.VersionMode
	}
	if present["version_rules"] {
		merged.VersionRules = rec.VersionRules
	}
	if present["include_variants"] {
		merged.IncludeVariants = rec.IncludeVariants
	}
	if present["include_variant_types"] {
		merged.IncludeVariantTypes = rec.IncludeVariantTypes
	}
	if present["episode_group"] {
		merged.EpisodeGroup = rec.EpisodeGroup
	}
	if present["skip_library_check"] {
		merged.SkipLibraryCheck = rec.SkipLibraryCheck
	}
	if present["search_imdbid"] {
		merged.SearchIMDBID = rec.SearchIMDBID
	}
	if present["media_category"] {
		merged.MediaCategory = rec.MediaCategory
	}
	if present["backfill_on_first_download"] {
		merged.BackfillOnFirstDL = rec.BackfillOnFirstDL
	}
	if present["user_note"] || present["note_is_string"] {
		merged.UserNote = rec.UserNote
		if merged.Note == nil {
			merged.Note = map[string]any{}
		}
		if merged.UserNote != "" {
			merged.Note["user_note"] = merged.UserNote
		} else {
			delete(merged.Note, "user_note")
		}
	} else if present["note"] && rec.Note != nil {
		if merged.Note == nil {
			merged.Note = map[string]any{}
		}
		// 仅合并用户非运行态键，绝不覆盖 missing_episodes / completed_episodes / existing_rel_paths
		for k, v := range rec.Note {
			switch k {
			case "missing_episodes", "completed_episodes", "existing_rel_paths", "rss_unlocked_episodes", "early_release", "early_release_days":
				continue
			case "user_note":
				if s, ok := v.(string); ok {
					merged.UserNote = s
				}
				merged.Note[k] = v
			case "replace_old_on_upgrade":
				if !present["replace_old_on_upgrade"] {
					b, ok := coerceFlexBool(v)
					if !ok {
						writeDetailError(w, http.StatusBadRequest, "note.replace_old_on_upgrade 参数无效")
						return
					}
					merged.ReplaceOldOnUpgrade = b
					merged.Note[k] = b
				}
			case "hold_for_best_version":
				if !present["hold_for_best_version"] {
					b, ok := coerceFlexBool(v)
					if !ok {
						writeDetailError(w, http.StatusBadRequest, "note.hold_for_best_version 参数无效")
						return
					}
					merged.HoldForBestVersion = b
					merged.Note[k] = b
				}
			case "backfill_on_first_download":
				if !present["backfill_on_first_download"] {
					b, ok := coerceFlexBool(v)
					if !ok {
						writeDetailError(w, http.StatusBadRequest, "note.backfill_on_first_download 参数无效")
						return
					}
					merged.BackfillOnFirstDL = b
					merged.Note[k] = b
				}
			case "upgrade_min_delta":
				if !present["upgrade_min_delta"] {
					n, ok := coerceFlexInt(v)
					if !ok {
						writeDetailError(w, http.StatusBadRequest, "note.upgrade_min_delta 参数无效")
						return
					}
					merged.UpgradeMinDelta = n
					merged.Note[k] = n
				}
			case "release_group":
				if !present["release_group"] {
					if s, ok := v.(string); ok {
						merged.ReleaseGroup = s
						if strings.TrimSpace(s) != "" {
							merged.Note[k] = strings.TrimSpace(s)
						} else {
							delete(merged.Note, k)
						}
					}
				}
			case "episode_offset":
				if !present["episode_offset"] {
					if s, ok := v.(string); ok {
						merged.EpisodeOffset = s
						if strings.TrimSpace(s) != "" {
							merged.Note[k] = strings.TrimSpace(s)
						} else {
							delete(merged.Note, k)
						}
					}
				}
			case "target_storage":
				if !present["target_storage"] {
					if s, ok := v.(string); ok {
						merged.TargetStorage = s
						if strings.TrimSpace(s) != "" {
							merged.Note[k] = strings.TrimSpace(s)
						} else {
							delete(merged.Note, k)
						}
					}
				}
			default:
				merged.Note[k] = v
			}
		}
	}
	if present["manual_total_episode"] {
		merged.ManualTotalEpisode = rec.ManualTotalEpisode
		if merged.Note == nil {
			merged.Note = map[string]any{}
		}
		if merged.ManualTotalEpisode {
			merged.Note["manual_total_episode"] = true
		} else {
			delete(merged.Note, "manual_total_episode")
		}
	}
	// 编辑态显式清空总集数（total_episode: 0）且未同时锁定 manual_total_episode: true 时，恢复自动从 TMDB 追更
	if present["total_episode"] && merged.TotalEpisode == 0 && !(present["manual_total_episode"] && merged.ManualTotalEpisode) {
		merged.ManualTotalEpisode = false
		if merged.Note != nil {
			delete(merged.Note, "manual_total_episode")
		}
	}

	mediaIdentityChanged := (present["type"] && merged.Type != existing.Type) ||
		tmdbChanged ||
		(present["doubanid"] && !strings.EqualFold(strings.TrimSpace(merged.DoubanID), strings.TrimSpace(existing.DoubanID))) ||
		(present["bangumiid"] && merged.BangumiID != existing.BangumiID) ||
		(present["season"] && merged.Season != existing.Season) ||
		(present["episode_group"] && !sameEpisodeGroupPtr(merged.EpisodeGroup, existing.EpisodeGroup))

	mediaSwitched := (present["type"] && merged.Type != existing.Type) ||
		tmdbChanged ||
		(present["doubanid"] && !strings.EqualFold(strings.TrimSpace(merged.DoubanID), strings.TrimSpace(existing.DoubanID))) ||
		(present["bangumiid"] && merged.BangumiID != existing.BangumiID) ||
		(present["season"] && merged.Season != existing.Season)

	episodeBoundsChanged := (present["total_episode"] && merged.TotalEpisode != existing.TotalEpisode) ||
		(present["start_episode"] && merged.StartEpisode != existing.StartEpisode)

	// 避免旧剧/旧总集数残留的派生字段误触发新边界校验；但若本次显式传入矛盾值则保留以便校验拒绝
	if mediaSwitched {
		if !present["total_episode"] {
			merged.TotalEpisode = 0
		}
		if !present["start_episode"] {
			merged.StartEpisode = 0
		}
		if !present["lack_episode"] {
			merged.LackEpisode = 0
		}
	} else if episodeBoundsChanged && !present["lack_episode"] {
		merged.LackEpisode = 0
	}

	if st, msg := s.validateSubscribeRelationsAndBounds(r.Context(), &merged); st != 0 {
		writeDetailError(w, st, msg)
		return
	}

	if mediaIdentityChanged && s.deps.SubscribeChain != nil {
		unlockMedia, lerr := s.deps.SubscribeChain.AcquireMediaDedupLocks(r.Context(), &merged)
		if lerr != nil {
			writeDetailError(w, http.StatusInternalServerError, "获取媒体防重锁失败")
			return
		}
		defer unlockMedia()
		dup, derr := s.deps.SubscribeChain.FindDuplicateSubscribeExcluding(r.Context(), &merged, merged.ID)
		if derr != nil {
			writeDetailError(w, http.StatusInternalServerError, "检查重复订阅失败")
			return
		}
		if dup != nil {
			writeDetailError(w, http.StatusConflict, fmt.Sprintf("该媒体已存在订阅（#%d %s）", dup.ID, dup.Name))
			return
		}
	}

	// 若请求修改了 tmdbid（且 newTMDBID > 0），强制拉取对应权威媒体元数据并同步刷新字段，防止媒体标识与海报/IMDB 错乱
	if tmdbChanged && merged.TMDBID > 0 {
		authMedia, merr := s.fetchAuthoritativeMediaForSubscribe(r.Context(), merged.Type, merged.TMDBID)
		if merr != nil || authMedia == nil {
			writeDetailError(w, http.StatusBadRequest, "无法验证新的 TMDB 媒体信息，拒绝修改 tmdbid")
			return
		}
		if !present["name"] || strings.TrimSpace(rec.Name) == "" {
			merged.Name = authMedia.Title
		}
		merged.Year = authMedia.Year
		merged.IMDBID = authMedia.IMDBID
		merged.Poster = authMedia.PosterPath
		merged.Backdrop = authMedia.BackdropPath
		merged.Vote = authMedia.VoteAverage
		merged.Description = authMedia.Overview
		if !present["doubanid"] {
			merged.DoubanID = authMedia.DoubanID
		}
		if !present["media_category"] && strings.TrimSpace(authMedia.Category) != "" {
			merged.MediaCategory = strings.TrimSpace(authMedia.Category)
		}
		// 若拉取新媒体补全了 DoubanID，再次确认未与存量订阅冲突
		if strings.TrimSpace(merged.DoubanID) != "" && s.deps.SubscribeChain != nil {
			if dup, derr := s.deps.SubscribeChain.FindDuplicateSubscribeExcluding(r.Context(), &merged, merged.ID); derr == nil && dup != nil {
				writeDetailError(w, http.StatusConflict, fmt.Sprintf("该媒体已存在订阅（#%d %s）", dup.ID, dup.Name))
				return
			}
		}
	}

	if mediaSwitched {
		if !present["total_episode"] {
			merged.ManualTotalEpisode = false
			if merged.Note != nil {
				delete(merged.Note, "manual_total_episode")
			}
		}
		if s.deps.SubscribeChain != nil {
			s.deps.SubscribeChain.RebuildSubscribeProgress(r.Context(), &merged, true)
		}
	} else if episodeBoundsChanged && s.deps.SubscribeChain != nil {
		s.deps.SubscribeChain.RebuildSubscribeProgress(r.Context(), &merged, false)
	}

	if err := s.saveSubscribeWithoutDecision(r.Context(), &merged); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSubscribe).WarnContext(r.Context(), "更新订阅配置失败",
				"sub_id", merged.ID,
				"name", merged.Name,
				"season", merged.Season,
				"actor", actorFromContext(r.Context()),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "更新订阅失败")
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSubscribe).InfoContext(r.Context(), "已更新订阅配置",
			"sub_id", merged.ID,
			"name", merged.Name,
			"season", merged.Season,
			"state", merged.State,
			"actor", actorFromContext(r.Context()),
		)
	}
	if s.deps.SubscribeChain != nil {
		s.deps.SubscribeChain.InvalidateRSSSeenForSubscribe(merged.ID)
	}
	s.invalidateSubscribeCalendarCache()

	// 从数据库重新读取已持久化的订阅记录构造响应，杜绝未落库字段回显造成 PUT 与 GET 不一致
	outRec := &merged
	if persisted, gerr := s.getSubscribeLite(r.Context(), merged.ID); gerr == nil && persisted != nil {
		outRec = persisted
	}
	s.attachCompactDecision(r.Context(), outRec)
	s.enrichSubscribeViews([]*chain.SubscribeRecord{outRec})
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: outRec})
}

func (s *Server) handleDeleteSubscribe(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeDetailError(w, http.StatusBadRequest, "订阅 ID 无效")
		return
	}
	var subName string
	var subSeason int
	if s.deps.SubscribeRepo != nil {
		sub, gerr := s.getSubscribeLite(ctx, id)
		if gerr != nil {
			writeDetailError(w, http.StatusInternalServerError, "查询订阅失败")
			return
		}
		if sub == nil {
			writeDetailError(w, http.StatusNotFound, "订阅不存在")
			return
		}
		if !s.canManageSubscribe(r, sub) {
			writeDetailError(w, http.StatusForbidden, "无权删除他人订阅")
			return
		}
		subName = sub.Name
		subSeason = sub.Season
	} else if p, ok := PrincipalFromContext(ctx); !ok || !p.IsAdmin() {
		writeDetailError(w, http.StatusForbidden, "无权删除他人订阅")
		return
	}
	deleted, err := s.deps.DB.DeleteSubscribeByIDChecked(ctx, id)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSubscribe).WarnContext(ctx, "删除订阅失败",
				"sub_id", id,
				"name", subName,
				"season", subSeason,
				"actor", actorFromContext(ctx),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "删除订阅失败")
		return
	}
	if !deleted {
		writeDetailError(w, http.StatusNotFound, "订阅不存在")
		return
	}
	if s.deps.SubscribeRepo != nil {
		s.deps.SubscribeRepo.InvalidateCompactDecisionCache(id)
	}
	if s.deps.SubscribeChain != nil {
		s.deps.SubscribeChain.ReleaseLeasesBySubscribeID(id)
		s.deps.SubscribeChain.InvalidateRSSSeenForSubscribe(id)
	}
	s.invalidateSubscribeCalendarCache()
	if s.deps.Bus != nil {
		s.deps.Bus.Publish(ctx, domain.EventSubscribeDeleted, map[string]any{"subscribe_id": id})
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSubscribe).InfoContext(ctx, "已删除订阅",
			"sub_id", id,
			"name", subName,
			"season", subSeason,
			"actor", actorFromContext(ctx),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func (s *Server) handleUpdateSubscribeStatus(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeDetailError(w, http.StatusBadRequest, "订阅 ID 无效")
		return
	}
	state := strings.TrimSpace(r.URL.Query().Get("state"))
	if state == "" {
		var body struct {
			State string `json:"state"`
		}
		_ = decodeJSONBody(r, &body)
		state = strings.TrimSpace(body.State)
	}
	if state == "" {
		writeDetailError(w, http.StatusBadRequest, "缺少 state 参数")
		return
	}
	if !chain.IsValidSubscribeState(state) {
		writeDetailError(w, http.StatusBadRequest, "无效的订阅状态参数")
		return
	}
	state = chain.NormalizeSubscribeState(state)
	var subName, prevState string
	var subSeason int
	if s.deps.SubscribeRepo != nil {
		sub, gerr := s.getSubscribeLite(ctx, id)
		if gerr != nil {
			writeDetailError(w, http.StatusInternalServerError, "查询订阅失败")
			return
		}
		if sub == nil {
			writeDetailError(w, http.StatusNotFound, "订阅不存在")
			return
		}
		if !s.canManageSubscribe(r, sub) {
			writeDetailError(w, http.StatusForbidden, "无权修改他人订阅状态")
			return
		}
		subName = sub.Name
		subSeason = sub.Season
		prevState = sub.State
	} else if p, ok := PrincipalFromContext(ctx); !ok || !p.IsAdmin() {
		writeDetailError(w, http.StatusForbidden, "无权修改他人订阅状态")
		return
	}
	updated, err := s.deps.DB.UpdateSubscribeStateChecked(ctx, id, state)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSubscribe).WarnContext(ctx, "切换订阅状态失败",
				"sub_id", id,
				"name", subName,
				"season", subSeason,
				"state", state,
				"actor", actorFromContext(ctx),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "更新订阅状态失败")
		return
	}
	if !updated {
		writeDetailError(w, http.StatusNotFound, "订阅不存在")
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSubscribe).InfoContext(ctx, "已切换订阅状态",
			"sub_id", id,
			"name", subName,
			"season", subSeason,
			"prev_state", prevState,
			"state", state,
			"actor", actorFromContext(ctx),
		)
	}
	if s.deps.SubscribeChain != nil {
		s.deps.SubscribeChain.InvalidateRSSSeenForSubscribe(id)
	}
	s.invalidateSubscribeCalendarCache()
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

// handleSubscribeByMediaValue 支持 season 与 episode_group 三态精确匹配（空串/NULL 同默认分组）。
func (s *Server) handleSubscribeByMediaValue(w http.ResponseWriter, r *http.Request, rawMediaID string) {
	if s.deps.SubscribeRepo == nil {
		writeJSON(w, http.StatusOK, nil)
		return
	}
	mediaID := strings.TrimSpace(rawMediaID)
	season := parseIntQuery(r, "season", -1)
	epGroup := strings.TrimSpace(r.URL.Query().Get("episode_group"))

	list, err := s.listAllUnarchivedSubscribesLite(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, nil)
		return
	}
	tmdbID := 0
	doubanID := ""
	bangumiID := 0
	lowMediaID := strings.ToLower(mediaID)
	switch {
	case strings.HasPrefix(lowMediaID, "themoviedb:"):
		tmdbID, _ = strconv.Atoi(strings.TrimSpace(mediaID[len("themoviedb:"):]))
	case strings.HasPrefix(lowMediaID, "tmdb:"):
		tmdbID, _ = strconv.Atoi(strings.TrimSpace(mediaID[len("tmdb:"):]))
	case strings.HasPrefix(lowMediaID, "douban:"):
		doubanID = strings.TrimSpace(mediaID[len("douban:"):])
	case strings.HasPrefix(lowMediaID, "bangumi:"):
		bangumiID, _ = strconv.Atoi(strings.TrimSpace(mediaID[len("bangumi:"):]))
	default:
		if n, err := strconv.Atoi(mediaID); err == nil {
			tmdbID = n
		}
	}

	for _, sub := range list {
		if !s.canManageSubscribe(r, sub) {
			continue
		}
		matchedID := (tmdbID > 0 && sub.TMDBID == tmdbID) ||
			(doubanID != "" && sub.DoubanID == doubanID) ||
			(sub.IMDBID != "" && strings.EqualFold(sub.IMDBID, mediaID)) ||
			(bangumiID > 0 && sub.BangumiID == bangumiID)
		if !matchedID {
			continue
		}
		if season >= 0 && sub.Season != season {
			continue
		}
		subEG := ""
		if sub.EpisodeGroup != nil {
			subEG = strings.TrimSpace(*sub.EpisodeGroup)
		}
		if subEG != epGroup {
			continue
		}
		if full, ferr := s.deps.SubscribeRepo.GetSubscribe(r.Context(), sub.ID); ferr == nil && full != nil {
			sub = full
		}
		s.enrichSubscribeViews([]*chain.SubscribeRecord{sub})
		writeJSON(w, http.StatusOK, sub)
		return
	}
	writeJSON(w, http.StatusOK, nil)
}

const subscribeCalendarCacheTTL = 5 * time.Minute

// InvalidateSubscribeCalendarCache 供外部事件监听（如 EventSubscribeComplete 自动归档）主动失效剧集播出日历缓存。
func (s *Server) InvalidateSubscribeCalendarCache() int {
	if s == nil {
		return 0
	}
	return s.invalidateSubscribeCalendarCache()
}

func (s *Server) invalidateSubscribeCalendarCache() int {
	s.subCalMu.Lock()
	n := len(s.subCalItems)
	s.subCalItems = nil
	s.subCalExpiresAt = time.Time{}
	s.subCalMu.Unlock()
	return n
}

func (s *Server) handleSubscribeCalendar(w http.ResponseWriter, r *http.Request) {
	if s.deps.SubscribeRepo == nil || s.deps.SubscribeChain == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	isSuper := false
	if p, ok := PrincipalFromContext(r.Context()); ok && p.IsAdmin() {
		isSuper = true
	}
	forceRefresh := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("refresh")), "1") ||
		strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("refresh")), "true")
	days := parseIntQuery(r, "days", chain.DefaultBroadcastCalendarDays)
	if days <= 0 {
		days = chain.DefaultBroadcastCalendarDays
	}
	if days > 30 {
		days = 30
	}
	now := time.Now()
	if isSuper && !forceRefresh && days == chain.DefaultBroadcastCalendarDays {
		s.subCalMu.RLock()
		if s.subCalItems != nil && now.Before(s.subCalExpiresAt) {
			cached := s.subCalItems
			s.subCalMu.RUnlock()
			writeJSON(w, http.StatusOK, cached)
			return
		}
		s.subCalMu.RUnlock()
	}
	list, err := s.listAllUnarchivedSubscribesLite(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	// 电影订阅无需播出日历，仅对剧集/动漫返回未来 days 天真实分集排期（非超管仅含本人订阅）
	tvList := make([]*chain.SubscribeRecord, 0, len(list))
	for _, sub := range list {
		if sub == nil || sub.Type == domain.MediaTypeMovie {
			continue
		}
		if !isSuper && !s.canManageSubscribe(r, sub) {
			continue
		}
		tvList = append(tvList, sub)
	}
	out := make([]map[string]any, len(tvList))
	if len(tvList) > 0 {
		sem := make(chan struct{}, 16)
		var wg sync.WaitGroup
		for i, sub := range tvList {
			wg.Add(1)
			go func(idx int, rec *chain.SubscribeRecord) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				subCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
				episodes := s.deps.SubscribeChain.BuildBroadcastSchedule(subCtx, rec, days)
				cancel()
				out[idx] = map[string]any{
					"subscribe_id": rec.ID,
					"name":         rec.Name,
					"season":       rec.Season,
					"poster":       rec.Poster,
					"state":        rec.State,
					"episodes":     episodes,
				}
			}(i, sub)
		}
		wg.Wait()
	}
	if isSuper && days == chain.DefaultBroadcastCalendarDays {
		s.subCalMu.Lock()
		s.subCalItems = out
		s.subCalExpiresAt = time.Now().Add(subscribeCalendarCacheTTL)
		s.subCalMu.Unlock()
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSubscribePopular(w http.ResponseWriter, r *http.Request) {
	if s.deps.Metadata == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	stype := domain.NormalizeMediaType(r.URL.Query().Get("stype"))
	if stype == domain.MediaTypeUnknown {
		stype = domain.NormalizeMediaType(r.URL.Query().Get("type"))
	}
	page := parseIntQuery(r, "page", 1)
	items, err := s.deps.Metadata.Recommend(r.Context(), metadata.DiscoverRequest{
		Sources:   []string{metadata.SourceTMDB},
		Category:  "popular",
		MediaType: stype,
		Page:      page,
		Limit:     24,
	})
	if err != nil || items == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	// 补齐 tmdbid 与当前已订阅映射，兼容老 Neo 热门订阅卡片字段
	subTMDB := make(map[int]bool)
	if list, lerr := s.listAllUnarchivedSubscribesLite(r.Context()); lerr == nil {
		for _, sub := range list {
			if sub != nil && sub.TMDBID > 0 {
				subTMDB[sub.TMDBID] = true
			}
		}
	}
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		out = append(out, map[string]any{
			"source":         it.Source,
			"type":           it.Type,
			"title":          it.Title,
			"name":           it.Title,
			"original_title": it.OriginalTitle,
			"year":           it.Year,
			"tmdbid":         it.TMDBID,
			"tmdb_id":        it.TMDBID,
			"poster_path":    it.PosterPath,
			"poster":         it.PosterPath,
			"backdrop_path":  it.BackdropPath,
			"overview":       it.Overview,
			"vote_average":   it.VoteAverage,
			"vote":           it.VoteAverage,
			"count":          it.VoteCount,
			"subscribed":     subTMDB[it.TMDBID],
		})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSubscribePreset(w http.ResponseWriter, r *http.Request) {
	if s.deps.SubscribeChain == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: map[string]any{}})
		return
	}
	title := strings.TrimSpace(r.URL.Query().Get("title"))
	cat := strings.TrimSpace(r.URL.Query().Get("category"))
	tmdbID := parseIntQuery(r, "tmdbid", 0)
	season := 1
	if rawSeason := strings.TrimSpace(r.URL.Query().Get("season")); rawSeason != "" {
		n, err := strconv.Atoi(rawSeason)
		if err != nil || n < 0 || n > chain.MaxSubscribeSeasonNumber {
			writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("季号超出合法范围 (0-%d)", chain.MaxSubscribeSeasonNumber))
			return
		}
		season = n
	}
	preset := s.deps.SubscribeChain.BuildSubscribeFormPreset(r.Context(), &domain.MediaInfo{
		Title:    title,
		Category: cat,
		TMDBID:   tmdbID,
		Type:     domain.NormalizeMediaType(r.URL.Query().Get("type")),
	}, season)
	// 读取全局 RssSites 作为默认订阅站点提示
	if len(preset.Sites) == 0 && s.deps.DB != nil {
		if raw, ok, _ := s.deps.DB.GetConfig(r.Context(), "RssSites"); ok && raw != nil {
			if arr, ok := raw.([]any); ok {
				for _, it := range arr {
					switch v := it.(type) {
					case float64:
						if v > 0 {
							preset.Sites = append(preset.Sites, int64(v))
						}
					case int:
						if v > 0 {
							preset.Sites = append(preset.Sites, int64(v))
						}
					case string:
						if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && n > 0 {
							preset.Sites = append(preset.Sites, n)
						}
					}
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: preset})
}

func (s *Server) canManageSubscribe(r *http.Request, sub *chain.SubscribeRecord) bool {
	p, ok := PrincipalFromContext(r.Context())
	if !ok || p == nil || p.User == nil {
		return false
	}
	if p.IsAdmin() {
		return true
	}
	return sub != nil && strings.EqualFold(strings.TrimSpace(sub.Username), strings.TrimSpace(p.User.Name))
}

func (s *Server) handleSubscribeSearchByID(w http.ResponseWriter, r *http.Request, idStr string) {
	s.handleSubscribeSearchWithTrigger(w, r, idStr, "manual")
}

func (s *Server) handleSubscribeForceSearch(w http.ResponseWriter, r *http.Request) {
	s.handleSubscribeSearchWithTrigger(w, r, r.PathValue("id"), "force")
}

func (s *Server) buildAsyncSubscribeSearchCallback(sub *chain.SubscribeRecord, trigger, actor string) func(int64, *chain.DecisionRoundSummary, error) {
	subName := ""
	subSeason := 0
	subType := domain.MediaTypeUnknown
	subState := ""
	if sub != nil {
		subName = sub.Name
		subSeason = sub.Season
		subType = sub.Type
		subState = sub.State
	}
	return func(subID int64, round *chain.DecisionRoundSummary, err error) {
		// 仅在剧集/动漫订阅状态或进度发生变化（首轮切换、下载命中或自动归档）时失效播出日历缓存，避免空跑批搜反复击穿 5m 缓存
		if err == nil && subType != domain.MediaTypeMovie &&
			(round == nil || round.SelectedCount > 0 || subState == chain.SubscribeStateNew || strings.Contains(round.SkipReason, "归档")) {
			s.invalidateSubscribeCalendarCache()
		}
		if s.deps.Logs == nil {
			return
		}
		actualTrigger := trigger
		if round != nil && strings.TrimSpace(round.Trigger) != "" {
			actualTrigger = strings.TrimSpace(round.Trigger)
		}
		if err != nil {
			s.deps.Logs.Logger(domain.ScopeSubscribe).Warn("后台订阅搜索失败",
				"sub_id", subID,
				"name", subName,
				"season", subSeason,
				"trigger", actualTrigger,
				"actor", actor,
				"error", err.Error(),
			)
			return
		}
		selected := 0
		total := 0
		if round != nil {
			selected = round.SelectedCount
			total = round.TotalFound
		}
		s.deps.Logs.Logger(domain.ScopeSubscribe).Info("后台订阅搜索完成",
			"sub_id", subID,
			"name", subName,
			"season", subSeason,
			"trigger", actualTrigger,
			"actor", actor,
			"found", total,
			"selected", selected,
		)
	}
}

func (s *Server) handleSubscribeSearchWithTrigger(w http.ResponseWriter, r *http.Request, idStr, trigger string) {
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 || s.deps.SubscribeChain == nil || s.deps.SubscribeRepo == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "订阅或订阅链不可用"})
		return
	}
	sub, err := s.getSubscribeLite(r.Context(), id)
	if err != nil || sub == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "订阅不存在"})
		return
	}
	if !s.canManageSubscribe(r, sub) {
		writeDetailError(w, http.StatusForbidden, "无权搜索他人订阅")
		return
	}
	if blocked, skipped, msg := s.isSiteAuthBlockedForSearch(r.Context(), sub.Sites); blocked {
		writeJSON(w, http.StatusOK, APIResponse{
			Success: false,
			Message: msg,
			Data:    s.siteAuthRequiredData(skipped),
		})
		return
	}

	actor := actorFromContext(r.Context())
	syncMode := strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("sync")), "true") ||
		strings.TrimSpace(r.URL.Query().Get("sync")) == "1"

	if syncMode {
		summary, serr := s.deps.SubscribeChain.ExecuteSubscribeSearch(r.Context(), id, trigger, nil)
		if serr != nil {
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeSubscribe).WarnContext(r.Context(), "手动触发订阅同步搜索失败",
					"sub_id", id,
					"name", sub.Name,
					"season", sub.Season,
					"trigger", trigger,
					"actor", actor,
					"error", serr.Error(),
				)
			}
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: serr.Error()})
			return
		}
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSubscribe).InfoContext(r.Context(), "手动触发订阅同步搜索完成",
				"sub_id", id,
				"name", sub.Name,
				"season", sub.Season,
				"trigger", trigger,
				"actor", actor,
			)
		}
		s.invalidateSubscribeCalendarCache()
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "订阅搜索完成", Data: sanitizeDecisionRoundForAPI(summary)})
		return
	}

	res, qerr := s.deps.SubscribeChain.EnqueueSubscribeSearch(id, trigger, s.buildAsyncSubscribeSearchCallback(sub, trigger, actor))
	if qerr != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: qerr.Error()})
		return
	}
	msg := "已加入后台搜索队列"
	if res.Trigger == "force" {
		msg = "已加入强制重新搜索队列（跳过缓存）"
	}
	switch res.Status {
	case "already_running":
		msg = "该订阅正在搜索中，请勿重复触发"
	case "already_queued":
		if res.Upgraded {
			msg = "该订阅已在搜索队列中，已升级为强制重新搜索"
		} else {
			msg = "该订阅已在搜索队列中等待执行"
		}
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: msg, Data: res})
}

const maxBatchSubscribeSearchIDs = 100

func (s *Server) handleSubscribeBatchSearch(w http.ResponseWriter, r *http.Request) {
	if s.deps.SubscribeChain == nil || s.deps.SubscribeRepo == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "订阅或订阅链不可用"})
		return
	}
	var req struct {
		IDs   []int64 `json:"ids"`
		Force bool    `json:"force"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "批量搜索参数无效")
		return
	}
	if len(req.IDs) > maxBatchSubscribeSearchIDs {
		writeDetailError(w, http.StatusBadRequest, fmt.Sprintf("单次批量搜索最多支持 %d 条订阅", maxBatchSubscribeSearchIDs))
		return
	}
	seen := make(map[int64]struct{}, len(req.IDs))
	uniqIDs := make([]int64, 0, len(req.IDs))
	for _, id := range req.IDs {
		if id <= 0 {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniqIDs = append(uniqIDs, id)
	}
	if len(uniqIDs) == 0 {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "请选择至少一条有效订阅"})
		return
	}
	if blocked, skipped, msg := s.isSiteAuthBlockedForSearch(r.Context(), nil); blocked {
		writeJSON(w, http.StatusOK, APIResponse{
			Success: false,
			Message: msg,
			Data:    s.siteAuthRequiredData(skipped),
		})
		return
	}

	trigger := "manual"
	if req.Force {
		trigger = "force"
	}
	actor := actorFromContext(r.Context())

	queuedIDs := []int64{}
	alreadyQueuedIDs := []int64{}
	alreadyRunningIDs := []int64{}
	skippedIDs := []int64{}
	forbiddenCount := 0
	subsByID, berr := s.getSubscribesLiteByIDs(r.Context(), uniqIDs)
	if berr != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询订阅失败")
		return
	}
	for _, id := range uniqIDs {
		sub := subsByID[id]
		if sub == nil {
			skippedIDs = append(skippedIDs, id)
			continue
		}
		if !s.canManageSubscribe(r, sub) {
			forbiddenCount++
			skippedIDs = append(skippedIDs, id)
			continue
		}
		res, qerr := s.deps.SubscribeChain.EnqueueSubscribeSearch(id, trigger, s.buildAsyncSubscribeSearchCallback(sub, trigger, actor))
		if qerr != nil {
			skippedIDs = append(skippedIDs, id)
			continue
		}
		switch res.Status {
		case "already_running":
			alreadyRunningIDs = append(alreadyRunningIDs, id)
		case "already_queued":
			alreadyQueuedIDs = append(alreadyQueuedIDs, id)
		default:
			queuedIDs = append(queuedIDs, id)
		}
	}

	if len(queuedIDs) == 0 && len(alreadyQueuedIDs) == 0 && len(alreadyRunningIDs) == 0 && forbiddenCount > 0 {
		writeDetailError(w, http.StatusForbidden, "无权搜索他人订阅")
		return
	}

	activeDup := len(alreadyQueuedIDs) + len(alreadyRunningIDs)
	skippedCnt := len(skippedIDs)
	var msg string
	switch {
	case len(queuedIDs) > 0 && activeDup > 0:
		msg = fmt.Sprintf("已入队 %d 项订阅搜索（%d 项已在队列或搜索中）", len(queuedIDs), activeDup)
	case len(queuedIDs) > 0:
		msg = fmt.Sprintf("已将 %d 项订阅加入后台搜索队列", len(queuedIDs))
	case activeDup > 0:
		msg = fmt.Sprintf("选中的 %d 项订阅均已在队列或搜索中", activeDup)
	default:
		msg = "未找到可搜索的有效订阅"
	}
	if skippedCnt > 0 && (len(queuedIDs) > 0 || activeDup > 0) {
		msg = fmt.Sprintf("%s，已跳过 %d 项无效或无权限订阅", msg, skippedCnt)
	}

	writeJSON(w, http.StatusOK, APIResponse{
		Success: len(queuedIDs) > 0 || activeDup > 0,
		Message: msg,
		Data: map[string]any{
			"trigger":         trigger,
			"queued":          queuedIDs,
			"already_queued":  alreadyQueuedIDs,
			"already_running": alreadyRunningIDs,
			"skipped":         skippedIDs,
		},
	})
}

// handleSubscribeClearProgress 真实清空订阅的已完成集与进度计数，保留原有暂停/待机状态（S/H）。
func (s *Server) handleSubscribeClearProgress(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 || s.deps.SubscribeRepo == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "订阅不可用"})
		return
	}
	// 先做无锁 RBAC 预检，避免未授权请求竞争 SubLock
	preSub, err := s.getSubscribeLite(r.Context(), id)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询订阅失败")
		return
	}
	if preSub == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "订阅不存在"})
		return
	}
	if !s.canManageSubscribe(r, preSub) {
		writeDetailError(w, http.StatusForbidden, "无权重置他人订阅进度")
		return
	}

	unlock := func() {}
	if s.deps.SubscribeChain != nil {
		var lerr error
		unlock, lerr = s.deps.SubscribeChain.AcquireSubscribeLock(r.Context(), id)
		if lerr != nil {
			writeDetailError(w, http.StatusInternalServerError, "获取订阅锁失败")
			return
		}
	}
	sub, err := s.getSubscribeLite(r.Context(), id)
	if err != nil {
		unlock()
		writeDetailError(w, http.StatusInternalServerError, "查询订阅失败")
		return
	}
	if sub == nil {
		unlock()
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "订阅不存在"})
		return
	}
	if !s.canManageSubscribe(r, sub) {
		unlock()
		writeDetailError(w, http.StatusForbidden, "无权重置他人订阅进度")
		return
	}

	// 保留特别季 S00 显式标记，防止清空 MissingEpisodes 后后续重算误归为第 1 季
	if isExplicitSpecialSeasonRecord(sub) {
		if sub.Note == nil {
			sub.Note = make(map[string]any)
		}
		sub.Note["explicit_season_zero"] = true
	}
	sub.CompletedEpisodes = nil
	sub.CompletedVariants = nil
	sub.ExistingRelPaths = nil
	sub.EpisodePriority = nil
	sub.VersionProgress = nil
	sub.CurrentPriority = 0
	if sub.Note != nil {
		delete(sub.Note, "completed_episodes")
		delete(sub.Note, "completed_variants")
		delete(sub.Note, "existing_rel_paths")
		delete(sub.Note, "missing_episodes")
		delete(sub.Note, "rss_unlocked_episodes")
		delete(sub.Note, "main_completed_at")
	}
	sub.MissingEpisodes = rebuildSubscribeMissingMap(sub, nil)
	if sub.Type == domain.MediaTypeMovie {
		sub.LackEpisode = 1
	} else if sub.TotalEpisode > 0 {
		start := sub.StartEpisode
		if start <= 0 {
			start = 1
		}
		if sub.TotalEpisode >= start {
			sub.LackEpisode = sub.TotalEpisode - start + 1
		} else {
			sub.LackEpisode = 0
		}
	} else {
		sub.LackEpisode = 0
	}
	sub.LastUpdate = time.Now().Format("2006-01-02 15:04:05")
	if err := s.saveSubscribeWithoutDecision(r.Context(), sub); err != nil {
		unlock()
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSubscribe).WarnContext(r.Context(), "清空订阅已完成进度失败",
				"sub_id", id,
				"name", sub.Name,
				"season", sub.Season,
				"actor", actorFromContext(r.Context()),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "清空订阅进度失败")
		return
	}
	if s.deps.SubscribeChain != nil {
		s.deps.SubscribeChain.ReleaseLeasesBySubscribeID(id)
		s.deps.SubscribeChain.InvalidateRSSSeenForSubscribe(id)
	}
	// 落盘与释放租约后立即释放 SubLock，避免在视图装配或 HTTP 响应写回阶段阻塞并发入库/编辑
	unlock()
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSubscribe).InfoContext(r.Context(), "已清空订阅已完成进度",
			"sub_id", id,
			"name", sub.Name,
			"season", sub.Season,
			"lack_episode", sub.LackEpisode,
			"actor", actorFromContext(r.Context()),
		)
	}
	s.invalidateSubscribeCalendarCache()
	s.attachCompactDecision(r.Context(), sub)
	s.enrichSubscribeViews([]*chain.SubscribeRecord{sub})
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已清空订阅进度", Data: sub})
}

// handleSubscribeRecomputeProgress 重新基于实时媒体库、元数据季集数与整理历史重算订阅缺集进度（对齐老 Neo recompute-progress）。
func (s *Server) handleSubscribeRecomputeProgress(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 || s.deps.SubscribeRepo == nil || s.deps.SubscribeChain == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "订阅或订阅链不可用"})
		return
	}
	sub, err := s.getSubscribeLite(r.Context(), id)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询订阅失败")
		return
	}
	if sub == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "订阅不存在"})
		return
	}
	if !s.canManageSubscribe(r, sub) {
		writeDetailError(w, http.StatusForbidden, "无权重算他人订阅进度")
		return
	}

	var extraFetcher chain.SubscribeTransferPresenceFetcher
	if s.deps.DB != nil {
		extraFetcher = func(ctx context.Context, target *chain.SubscribeRecord, basePresence chain.LibraryPresence) (chain.LibraryPresence, bool) {
			if target == nil || target.TMDBID <= 0 {
				return chain.LibraryPresence{}, false
			}
			queryFn := s.deps.DB.QueryVerifiedTransferPresence
			if basePresence.LiveQueried {
				// 媒体服务器实时在线时仅补充经磁盘物理实证的本地整理记录，避免已删云盘文件被旧整理历史复活
				queryFn = s.deps.DB.QueryVerifiedLocalTransferPresence
			}
			tfPres, qerr := queryFn(ctx, target.Type, target.TMDBID)
			if qerr != nil || (!tfPres.MovieExists && len(tfPres.SeasonEpisodes) == 0) {
				return chain.LibraryPresence{}, false
			}
			return chain.LibraryPresence{
				MovieExists:    tfPres.MovieExists,
				SeasonEpisodes: tfPres.SeasonEpisodes,
			}, true
		}
	}

	updated, err := s.deps.SubscribeChain.RecomputeSubscribeProgress(r.Context(), id, extraFetcher)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSubscribe).WarnContext(r.Context(), "重算订阅进度失败",
				"sub_id", id,
				"name", sub.Name,
				"season", sub.Season,
				"actor", actorFromContext(r.Context()),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "重算订阅进度失败")
		return
	}
	if updated == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "订阅不存在"})
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSubscribe).InfoContext(r.Context(), "已重算订阅进度",
			"sub_id", id,
			"name", updated.Name,
			"season", updated.Season,
			"completed_count", len(updated.CompletedEpisodes),
			"total_episode", updated.TotalEpisode,
			"lack_episode", updated.LackEpisode,
			"actor", actorFromContext(r.Context()),
		)
	}
	s.invalidateSubscribeCalendarCache()
	s.attachCompactDecision(r.Context(), updated)
	s.enrichSubscribeViews([]*chain.SubscribeRecord{updated})

	msg := "订阅进度重算完成"
	if updated.Type == domain.MediaTypeMovie {
		if len(updated.CompletedEpisodes) > 0 {
			if updated.SkipLibraryCheck {
				msg = "订阅进度重算完成（已完成）"
			} else {
				msg = "订阅进度重算完成（媒体库已存在）"
			}
		} else if updated.SkipLibraryCheck {
			msg = "订阅进度重算完成（待补齐）"
		} else {
			msg = "订阅进度重算完成（尚未入库）"
		}
	} else if updated.TotalEpisode > 0 {
		startEp := updated.StartEpisode
		if startEp <= 0 {
			startEp = 1
		}
		if startEp > updated.TotalEpisode {
			msg = fmt.Sprintf("订阅进度重算完成（第 %d 集起追，超出当前总集数 %d，当前缺 0 集）", startEp, updated.TotalEpisode)
		} else {
			completed := max(0, updated.TotalEpisode-updated.LackEpisode)
			if startEp > 1 {
				msg = fmt.Sprintf("订阅进度重算完成（第 %d 集起追，已完成 %d / %d 集，缺 %d 集）", startEp, completed, updated.TotalEpisode, updated.LackEpisode)
			} else {
				msg = fmt.Sprintf("订阅进度重算完成（已完成 %d / %d 集，缺 %d 集）", completed, updated.TotalEpisode, updated.LackEpisode)
			}
		}
	} else if len(updated.CompletedEpisodes) > 0 {
		if updated.SkipLibraryCheck {
			msg = fmt.Sprintf("订阅进度重算完成（已记录 %d 集）", len(updated.CompletedEpisodes))
		} else {
			msg = fmt.Sprintf("订阅进度重算完成（已入库 %d 集）", len(updated.CompletedEpisodes))
		}
	}
	if updated.SkipLibraryCheck {
		msg += "，已跳过媒体库检查"
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: msg, Data: updated})
}

// handleSubscribeForceRelease 一键强制放行决策追踪卡中被拒的候选种。
// 同时兼容传 { candidate_id } 与仅传 { title, enclosure } 在近 20 轮候选中自动反查匹配 candidate_id。
func (s *Server) handleSubscribeForceRelease(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 || s.deps.SubscribeChain == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "订阅或订阅链不可用"})
		return
	}
	var req struct {
		CandidateID string `json:"candidate_id"`
		Title       string `json:"title"`
		Enclosure   string `json:"enclosure"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "强制放行参数无效")
		return
	}
	candID := strings.TrimSpace(req.CandidateID)
	title := strings.TrimSpace(req.Title)
	enclosure := strings.TrimSpace(req.Enclosure)
	if candID == "" && title == "" && enclosure == "" {
		writeDetailError(w, http.StatusBadRequest, "缺少 candidate_id 或候选种子 title/enclosure")
		return
	}
	var subName string
	var subSeason int
	if s.deps.SubscribeRepo != nil {
		var (
			sub  *chain.SubscribeRecord
			gerr error
		)
		if candID == "" {
			sub, gerr = s.deps.SubscribeRepo.GetSubscribe(r.Context(), id)
		} else {
			sub, gerr = s.getSubscribeLite(r.Context(), id)
		}
		if gerr == nil && sub != nil {
			subName = sub.Name
			subSeason = sub.Season
		}
		if candID == "" {
			if gerr != nil || sub == nil || sub.DecisionSummary == nil {
				writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "订阅尚无决策追踪记录"})
				return
			}
			candID = lookupCandidateIDInHistory(sub.DecisionSummary, title, enclosure)
			if candID == "" {
				writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "未在近 20 轮决策追踪中找到匹配候选"})
				return
			}
		}
	}
	hash, err := s.deps.SubscribeChain.ForceApproveCandidate(r.Context(), id, candID)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSubscribe).WarnContext(r.Context(), "强制放行订阅候选失败",
				"sub_id", id,
				"name", subName,
				"season", subSeason,
				"candidate_id", candID,
				"actor", actorFromContext(r.Context()),
				"error", err.Error(),
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSubscribe).InfoContext(r.Context(), "已强制放行订阅候选下载",
			"sub_id", id,
			"name", subName,
			"season", subSeason,
			"candidate_id", candID,
			"download_hash", hash,
			"actor", actorFromContext(r.Context()),
		)
	}
	s.invalidateSubscribeCalendarCache()
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "已强制放行下载", Data: map[string]any{"download_hash": hash, "candidate_id": candID}})
}

func lookupCandidateIDInHistory(hist *chain.SubscribeDecisionHistory, title, enclosure string) string {
	if hist == nil || len(hist.Rounds) == 0 {
		return ""
	}
	matchEnc := func(rawEnc string) bool {
		if enclosure == "" {
			return false
		}
		trimmed := strings.TrimSpace(rawEnc)
		return trimmed == enclosure || sanitizeEnclosureURL(trimmed) == enclosure
	}
	// 倒序搜索近 20 轮：优先精确匹配 title+enclosure（兼容原链接与脱敏后链接），其次匹配 enclosure，最后匹配 title
	for rIdx := len(hist.Rounds) - 1; rIdx >= 0; rIdx-- {
		for _, c := range hist.Rounds[rIdx].Candidates {
			if c.CandidateID == "" {
				continue
			}
			if title != "" && enclosure != "" &&
				strings.EqualFold(strings.TrimSpace(c.Title), title) &&
				matchEnc(c.Enclosure) {
				return c.CandidateID
			}
		}
	}
	if enclosure != "" {
		for rIdx := len(hist.Rounds) - 1; rIdx >= 0; rIdx-- {
			for _, c := range hist.Rounds[rIdx].Candidates {
				if c.CandidateID != "" && matchEnc(c.Enclosure) {
					return c.CandidateID
				}
			}
		}
	}
	if title != "" {
		for rIdx := len(hist.Rounds) - 1; rIdx >= 0; rIdx-- {
			for _, c := range hist.Rounds[rIdx].Candidates {
				if c.CandidateID != "" && strings.EqualFold(strings.TrimSpace(c.Title), title) {
					return c.CandidateID
				}
			}
		}
	}
	return ""
}

func isExplicitSpecialSeasonRecord(sub *chain.SubscribeRecord) bool {
	if sub == nil || sub.Type != domain.MediaTypeTV || sub.Season != 0 {
		return false
	}
	if sub.Note != nil {
		if b, ok := sub.Note["explicit_season_zero"].(bool); ok && b {
			return true
		}
		if b, ok := sub.Note["special_season"].(bool); ok && b {
			return true
		}
	}
	if sub.MissingEpisodes != nil {
		if _, ok := sub.MissingEpisodes["0"]; ok {
			return true
		}
	}
	return false
}

func rebuildSubscribeMissingMap(sub *chain.SubscribeRecord, completedSet map[int]bool) map[string][]int {
	if sub == nil || sub.Type == domain.MediaTypeMovie || sub.TotalEpisode <= 0 {
		return nil
	}
	start := sub.StartEpisode
	if start <= 0 {
		start = 1
	}
	var missing []int
	for ep := start; ep <= sub.TotalEpisode; ep++ {
		if completedSet == nil || !completedSet[ep] {
			missing = append(missing, ep)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	seasonKey := strconv.Itoa(max(sub.Season, 1))
	if isExplicitSpecialSeasonRecord(sub) {
		seasonKey = "0"
	}
	return map[string][]int{seasonKey: missing}
}

func sanitizeEnclosureURL(raw string) string {
	return chain.SanitizeCandidateURL(raw)
}

func sanitizeDecisionRoundForAPI(r *chain.DecisionRoundSummary) *chain.DecisionRoundSummary {
	return chain.SanitizeDecisionRound(r)
}

func sanitizeDecisionHistoryForAPI(h *chain.SubscribeDecisionHistory) *chain.SubscribeDecisionHistory {
	return chain.SanitizeDecisionHistory(h)
}

func (s *Server) handleSubscribeDecisionsID(w http.ResponseWriter, r *http.Request, idStr string) {
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 || s.deps.SubscribeRepo == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "订阅不存在"})
		return
	}
	sub, err := s.deps.SubscribeRepo.GetSubscribe(r.Context(), id)
	if err != nil || sub == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "订阅不存在"})
		return
	}
	if !s.canManageSubscribe(r, sub) {
		writeDetailError(w, http.StatusForbidden, "无权查看他人订阅决策")
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: sanitizeDecisionHistoryForAPI(sub.DecisionSummary)})
}

func (s *Server) handleListSubscribeHistoryType(w http.ResponseWriter, r *http.Request, mtype string) {
	page := parseIntQuery(r, "page", 1)
	count := parseIntQuery(r, "count", 100)
	list, err := s.deps.DB.ListSubscribeHistory(r.Context(), mtype, page, count)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询订阅历史失败")
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleDeleteSubscribeHistory(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeDetailError(w, http.StatusBadRequest, "订阅历史 ID 无效")
		return
	}
	deleted, err := s.deps.DB.DeleteSubscribeHistoryChecked(ctx, id)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSubscribe).WarnContext(ctx, "删除订阅历史失败",
				"history_id", id,
				"actor", actorFromContext(ctx),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "删除订阅历史失败")
		return
	}
	if !deleted {
		writeDetailError(w, http.StatusNotFound, "订阅历史不存在")
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSubscribe).InfoContext(ctx, "已删除订阅历史",
			"history_id", id,
			"actor", actorFromContext(ctx),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}
