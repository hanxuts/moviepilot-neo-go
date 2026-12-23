package api

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo/extmodel"
)

func (s *Server) registerMediaAndDiscoverRoutes() {
	// /api/v1/media/*
	s.mux.HandleFunc("GET /api/v1/media/recognize", s.RequireUser(s.handleMediaRecognize))
	s.mux.HandleFunc("GET /api/v1/media/search", s.RequireUser(s.handleMediaSearch))
	s.mux.HandleFunc("GET /api/v1/media/groups/{tmdbid}", s.RequireUser(s.handleMediaEpisodeGroups))
	s.mux.HandleFunc("GET /api/v1/media/person/{id}", s.RequireUser(s.handlePersonDetailForProvider(metadata.SourceTMDB)))
	s.mux.HandleFunc("GET /api/v1/media/person/credits/{id}", s.RequireUser(s.handlePersonCreditsForProvider(metadata.SourceTMDB)))
	s.mux.HandleFunc("GET /api/v1/media/category", s.RequireUser(s.handleMediaCategoryRaw))
	s.mux.HandleFunc("GET /api/v1/media/category/config", s.RequireUser(s.handleMediaCategoryConfig))
	s.mux.HandleFunc("GET /api/v1/media/category/config/raw", s.RequireAdmin(s.handleMediaCategoryRaw))
	s.mux.HandleFunc("PUT /api/v1/media/category/config/raw", s.RequireInteractiveAdmin(s.handleMediaCategorySaveRaw))
	s.mux.HandleFunc("GET /api/v1/media/{mediaid}", s.RequireUser(s.handleMediaDetail))

	// /api/v1/discover/* & /api/v1/recommend/*
	s.mux.HandleFunc("GET /api/v1/discover/{source}", s.RequireUser(s.handleDiscover))
	s.mux.HandleFunc("GET /api/v1/recommend/library/sources", s.RequireUser(s.handleRecommendLibrarySources))
	s.mux.HandleFunc("GET /api/v1/recommend/library", s.RequireUser(s.handleRecommendLibrary))
	s.mux.HandleFunc("GET /api/v1/recommend/{source}", s.RequireUser(s.handleRecommend))

	// /api/v1/tmdb/*, /douban/*, /bangumi/*, /anilist/*
	s.mux.HandleFunc("GET /api/v1/tmdb/credits/{tmdbid}/{type}", s.RequireUser(s.handleTMDBCredits))
	s.mux.HandleFunc("GET /api/v1/tmdb/recommend/{tmdbid}/{type}", s.RequireUser(s.handleTMDBRecommend))
	s.mux.HandleFunc("GET /api/v1/tmdb/similar/{tmdbid}/{type}", s.RequireUser(s.handleTMDBSimilar))
	s.mux.HandleFunc("GET /api/v1/tmdb/person/{id}", s.RequireUser(s.handlePersonDetailForProvider(metadata.SourceTMDB)))
	s.mux.HandleFunc("GET /api/v1/tmdb/person/credits/{id}", s.RequireUser(s.handlePersonCreditsForProvider(metadata.SourceTMDB)))
	s.mux.HandleFunc("GET /api/v1/tmdb/seasons/{tmdbid}", s.RequireUser(s.handleTMDBSeasons))
	s.mux.HandleFunc("GET /api/v1/douban/person/{id}", s.RequireUser(s.handlePersonDetailForProvider(metadata.SourceDouban)))
	s.mux.HandleFunc("GET /api/v1/douban/person/credits/{id}", s.RequireUser(s.handlePersonCreditsForProvider(metadata.SourceDouban)))
	s.mux.HandleFunc("GET /api/v1/bangumi/person/{id}", s.RequireUser(s.handlePersonDetailForProvider(metadata.SourceBangumi)))
	s.mux.HandleFunc("GET /api/v1/bangumi/person/credits/{id}", s.RequireUser(s.handlePersonCreditsForProvider(metadata.SourceBangumi)))
	s.mux.HandleFunc("GET /api/v1/bangumi/calendar", s.RequireUser(s.handleBangumiCalendar))
	s.mux.HandleFunc("GET /api/v1/anilist/trending", s.RequireUser(s.handleAniListTrending))
	s.mux.HandleFunc("GET /api/v1/anilist/popular-this-season", s.RequireUser(s.handleAniListPopularThisSeason))
	s.mux.HandleFunc("GET /api/v1/anilist/person/{id}", s.RequireUser(s.handlePersonDetailForProvider(metadata.SourceAniList)))
	s.mux.HandleFunc("GET /api/v1/anilist/person/credits/{id}", s.RequireUser(s.handlePersonCreditsForProvider(metadata.SourceAniList)))
}

func (s *Server) currentExtModelMode() string {
	if s == nil || s.deps.ExtModelClient == nil {
		return string(extmodel.ModeOff)
	}
	cfg := s.deps.ExtModelClient.Config()
	if strings.TrimSpace(cfg.Endpoint) == "" || cfg.Mode == "" {
		return string(extmodel.ModeOff)
	}
	return string(cfg.Mode)
}

func parseTemporaryCustomWords(rawCustomWords string) []string {
	rawCustomWords = strings.TrimRight(rawCustomWords, "\r\n")
	if strings.TrimSpace(rawCustomWords) == "" {
		return nil
	}
	// 支持每行一条临时识别词（含 @global 占位符展开全局自定义识别词），单行非正则场景兼容逗号分隔
	hasMultiOrRegex := strings.ContainsAny(rawCustomWords, "\n\r") ||
		strings.Contains(rawCustomWords, "=>") ||
		strings.Contains(rawCustomWords, "<>") ||
		strings.Contains(rawCustomWords, ">>") ||
		strings.ContainsAny(rawCustomWords, "{([")
	var parts []string
	if hasMultiOrRegex {
		parts = strings.Split(strings.ReplaceAll(rawCustomWords, "\r\n", "\n"), "\n")
	} else {
		parts = strings.Split(rawCustomWords, ",")
	}
	var customWords []string
	for _, part := range parts {
		noCR := strings.TrimRight(part, "\r\n")
		p := strings.TrimSpace(noCR)
		if p == "" {
			continue
		}
		if strings.Contains(noCR, "=>") {
			customWords = append(customWords, strings.TrimLeft(noCR, " \t"))
		} else {
			customWords = append(customWords, p)
		}
	}
	return customWords
}

// applyTemporaryCustomWordsToOptions 按临时词表与指令构建隔离/合并后的 ParseOptions：
// - defaultMergeGlobal=false（Web 临时试跑语义）：仅当显式包含 @global（且无 @no-global/@isolated）时，
//   在 @global 处原位展开完整全局词表（CustomIdentifiers + SyncedWords + WordsSyncSources）；否则彻底隔离全部全局与同步词表。
// - defaultMergeGlobal=true（MCP 等默认叠加全局语义）：若含 @no-global/@isolated 则彻底隔离；
//   若含 @global 则在 @global 处原位展开；若均不含则先执行临时词再叠加完整全局词表。
func applyTemporaryCustomWordsToOptions(opts metainfo.ParseOptions, customWords []string, defaultMergeGlobal bool) metainfo.ParseOptions {
	hasNoGlobal := false
	hasGlobal := false
	for _, w := range customWords {
		tw := strings.TrimSpace(w)
		if strings.EqualFold(tw, "@no-global") || strings.EqualFold(tw, "@isolated") {
			hasNoGlobal = true
		} else if strings.EqualFold(tw, "@global") {
			hasGlobal = true
		}
	}

	var globalMerged []string
	if !hasNoGlobal && (hasGlobal || defaultMergeGlobal) {
		globalMerged = metainfo.MergeCustomWords(metainfo.OverlayConfig{
			CustomIdentifiers: opts.CustomIdentifiers,
			SyncedWords:       opts.SyncedWords,
			WordsSyncSources:  opts.WordsSyncSources,
		})
	}

	expanded := make([]string, 0, len(customWords)+len(globalMerged))
	for _, w := range customWords {
		tw := strings.TrimSpace(w)
		if strings.EqualFold(tw, "@no-global") || strings.EqualFold(tw, "@isolated") {
			continue
		}
		if strings.EqualFold(tw, "@global") {
			if !hasNoGlobal && len(globalMerged) > 0 {
				expanded = append(expanded, globalMerged...)
			}
			continue
		}
		expanded = append(expanded, w)
	}
	if !hasNoGlobal && !hasGlobal && defaultMergeGlobal && len(globalMerged) > 0 {
		expanded = append(expanded, globalMerged...)
	}

	// 已完成全局/同步词表的精确原位展开或隔离，清空 SyncedWords 与 WordsSyncSources，
	// 防止后续 metainfo.MergeCustomWords 再次追加或打乱 @global 顺序。
	opts.CustomIdentifiers = expanded
	opts.SyncedWords = nil
	opts.WordsSyncSources = nil
	return opts
}

func (s *Server) parseWithTemporaryCustomWords(
	ctx context.Context,
	title, subtitle string,
	dirChain []string,
	isFile bool,
	customWords []string,
) *domain.ParsedMedia {
	opts := applyTemporaryCustomWordsToOptions(LoadNeoLexOptions(ctx, s.deps.DB), customWords, false)
	tmpRec := extmodel.NewHybridRecognizer(metainfo.NewEngine(opts), s.deps.ExtModelClient)
	parsed, _ := tmpRec.Parse(ctx, title, subtitle, dirChain, isFile)
	return parsed
}

func (s *Server) handleMediaRecognize(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	title := strings.TrimSpace(r.URL.Query().Get("title"))
	subtitle := strings.TrimSpace(r.URL.Query().Get("subtitle"))
	rawPath := strings.TrimSpace(r.URL.Query().Get("path"))
	isFile := r.URL.Query().Get("isfile") == "true" || r.URL.Query().Get("isfile") == "1"

	var dirChain []string
	if rawPath != "" {
		dirChain = extractDirChain(rawPath)
		isFile = true
		if title == "" {
			title = filepath.Base(strings.ReplaceAll(rawPath, `\`, "/"))
		}
	}

	customWords := parseTemporaryCustomWords(r.URL.Query().Get("custom_words"))

	var parsed *domain.ParsedMedia
	var media *domain.MediaInfo
	if len(customWords) > 0 {
		// 临时词表试跑：绝不修改全局引擎配置，完整支持 @global 展开、外置 TSLM 协同与即时 TMDB 识别
		parsed = s.parseWithTemporaryCustomWords(ctx, title, subtitle, dirChain, isFile, customWords)
		if s.deps.MediaChain != nil && parsed != nil {
			media, _ = s.deps.MediaChain.RecognizeMedia(ctx, parsed)
		} else if s.deps.Metadata != nil && parsed != nil {
			q := metadata.ScrapeQuery{
				Title:          parsed.Title,
				CNName:         parsed.CNName,
				ENName:         parsed.ENName,
				SubtitleCNName: parsed.SubtitleCNName,
				Year:           parsed.Year,
				MediaType:      parsed.Type,
				RecognizeMode:  true,
			}
			if parsed.BeginSeason != nil {
				q.Season = *parsed.BeginSeason
			}
			if parsed.BeginEpisode != nil && *parsed.BeginEpisode > 0 {
				q.Episode = *parsed.BeginEpisode
			}
			if parsed.ExplicitTMDBID != nil && *parsed.ExplicitTMDBID > 0 {
				q.TMDBID = *parsed.ExplicitTMDBID
			}
			if parsed.ExplicitDoubanID != "" {
				q.DoubanID = parsed.ExplicitDoubanID
			}
			if parsed.ExplicitBangumiID != nil && *parsed.ExplicitBangumiID > 0 {
				q.BangumiID = *parsed.ExplicitBangumiID
			}
			if parsed.ExplicitAnilistID != nil && *parsed.ExplicitAnilistID > 0 {
				q.AniListID = *parsed.ExplicitAnilistID
			}
			if res, err := s.deps.Metadata.Scrape(ctx, q); err == nil && res != nil && res.Media != nil {
				media = res.Media
				if media.Category == "" && s.deps.CategoryMatcher != nil {
					media.Category = s.deps.CategoryMatcher.MatchMediaInfo(media)
				}
			}
		}
	} else if s.deps.MediaChain != nil {
		parsed, media, _ = s.deps.MediaChain.Recognize(ctx, title, subtitle, dirChain, isFile)
	} else if s.deps.Recognizer != nil {
		parsed, _ = s.deps.Recognizer.Parse(ctx, title, subtitle, dirChain, isFile)
	}
	if parsed == nil {
		parsed = &domain.ParsedMedia{
			IsFile:    isFile,
			OrgString: title,
			Subtitle:  subtitle,
			DirChain:  dirChain,
			Title:     title,
			Type:      domain.MediaTypeUnknown,
		}
	}
	extMode := s.currentExtModelMode()
	writeJSON(w, http.StatusOK, map[string]any{
		"success":        true,
		"path":           rawPath,
		"custom_words":   customWords,
		"ext_model_mode": extMode,
		"meta_info":      parsed,
		"media_info":     media,
		"data": map[string]any{
			"path":           rawPath,
			"custom_words":   customWords,
			"ext_model_mode": extMode,
			"meta_info":      parsed,
			"media_info":     media,
		},
	})
}

func (s *Server) handleMediaSearch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	title := strings.TrimSpace(r.URL.Query().Get("title"))
	if title == "" {
		title = strings.TrimSpace(r.URL.Query().Get("keyword"))
	}
	if title == "" {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	page := parseIntQuery(r, "page", 1)
	rawType := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("type")))
	source := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("source")))

	// 人物 / 合集专用通道（对齐旧版顶栏搜索分组与 /browse/media/search?type=person|collection）
	if rawType == "person" && s.deps.Metadata != nil {
		persons, err := s.deps.Metadata.SearchPersons(ctx, title, page)
		if err != nil || persons == nil {
			writeJSON(w, http.StatusOK, []any{})
			return
		}
		writeJSON(w, http.StatusOK, persons)
		return
	}
	if rawType == "collection" && s.deps.Metadata != nil {
		cols, err := s.deps.Metadata.SearchCollections(ctx, title, page)
		if err != nil || cols == nil {
			writeJSON(w, http.StatusOK, []any{})
			return
		}
		out := make([]domain.MediaInfo, 0, len(cols))
		for _, c := range cols {
			out = append(out, c.ToMediaInfo())
		}
		writeJSON(w, http.StatusOK, out)
		return
	}

	mtype := domain.NormalizeMediaType(rawType)
	if rawType == "media" || rawType == "all" {
		mtype = domain.MediaTypeUnknown
	} else if rawType != "" && mtype == domain.MediaTypeUnknown {
		writeDetailError(w, http.StatusBadRequest, "无效的媒体类型")
		return
	}
	if source != "" {
		if !metadata.IsValidSearchSource(source) {
			writeDetailError(w, http.StatusBadRequest, "不支持的媒体搜索数据源: "+source)
			return
		}
		if s.deps.Metadata == nil {
			writeDetailError(w, http.StatusServiceUnavailable, "元数据服务未初始化")
			return
		}
		items, err := s.deps.Metadata.SearchBySource(ctx, source, title, mtype, page)
		if err != nil {
			if errors.Is(err, metadata.ErrUnsupportedSearchSource) {
				writeDetailError(w, http.StatusBadRequest, err.Error())
				return
			}
			writeDetailError(w, http.StatusBadGateway, "数据源搜索失败: "+err.Error())
			return
		}
		if items == nil {
			items = []domain.MediaInfo{}
		}
		writeJSON(w, http.StatusOK, items)
		return
	}
	if s.deps.MediaChain == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	items, err := s.deps.MediaChain.Search(ctx, title, mtype, page)
	if err != nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleMediaDetail(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	mediaID := strings.TrimSpace(r.PathValue("mediaid"))
	rawTypeName := strings.TrimSpace(r.URL.Query().Get("type_name"))
	rawType := strings.TrimSpace(r.URL.Query().Get("type"))
	if rawTypeName != "" && domain.NormalizeMediaType(rawTypeName) == domain.MediaTypeUnknown {
		writeDetailError(w, http.StatusBadRequest, "无效的媒体类型")
		return
	}
	if rawType != "" && !strings.EqualFold(rawType, "all") && !strings.EqualFold(rawType, "media") &&
		domain.NormalizeMediaType(rawType) == domain.MediaTypeUnknown {
		writeDetailError(w, http.StatusBadRequest, "无效的媒体类型")
		return
	}
	mtype := domain.NormalizeMediaType(rawTypeName)
	if mtype == domain.MediaTypeUnknown {
		mtype = domain.NormalizeMediaType(rawType)
	}
	if s.deps.Metadata == nil {
		writeDetailError(w, http.StatusNotFound, "元数据服务未初始化")
		return
	}
	q := metadata.ScrapeQuery{MediaType: mtype}
	lowMediaID := strings.ToLower(mediaID)
	var streamingFallback *metadata.StreamingCachedItem
	switch {
	case strings.HasPrefix(lowMediaID, "themoviedb:"):
		q.TMDBID, _ = strconv.Atoi(strings.TrimSpace(mediaID[len("themoviedb:"):]))
	case strings.HasPrefix(lowMediaID, "tmdb:"):
		q.TMDBID, _ = strconv.Atoi(strings.TrimSpace(mediaID[len("tmdb:"):]))
	case strings.HasPrefix(lowMediaID, "douban:"):
		q.DoubanID = strings.TrimSpace(mediaID[len("douban:"):])
	case strings.HasPrefix(lowMediaID, "bangumi:"):
		q.BangumiID, _ = strconv.Atoi(strings.TrimSpace(mediaID[len("bangumi:"):]))
	case strings.HasPrefix(lowMediaID, "anilist:"):
		q.AniListID, _ = strconv.Atoi(strings.TrimSpace(mediaID[len("anilist:"):]))
	case strings.HasPrefix(lowMediaID, "bilibili:") ||
		strings.HasPrefix(lowMediaID, "tencentvideo:") ||
		strings.HasPrefix(lowMediaID, "mangguo:"):
		colonIdx := strings.IndexByte(mediaID, ':')
		srcKey := strings.ToLower(strings.TrimSpace(mediaID[:colonIdx]))
		rawID := strings.TrimSpace(mediaID[colonIdx+1:])
		if cached, ok := s.deps.Metadata.ResolveStreamingItem(ctx, srcKey, rawID); ok {
			streamingFallback = &cached
			q.Title = cached.CleanTitle
			if q.Title == "" {
				q.Title = cached.Title
			}
			q.Year = cached.Year
			if cached.Type != "" && cached.Type != domain.MediaTypeUnknown {
				q.MediaType = cached.Type
			}
			if cached.Season > 0 {
				q.Season = cached.Season
			}
		} else if titleParam := strings.TrimSpace(r.URL.Query().Get("title")); titleParam != "" {
			cleanTitle, season := metadata.CleanStreamingDiscoverTitle(titleParam)
			q.Title = cleanTitle
			if season > 0 {
				q.Season = season
			}
			q.Year = strings.TrimSpace(r.URL.Query().Get("year"))
		} else {
			writeDetailError(w, http.StatusNotFound, "未查询到对应流媒体探索条目")
			return
		}
	case strings.HasPrefix(lowMediaID, "imdb:"):
		q.IMDBID = strings.TrimSpace(mediaID[len("imdb:"):])
	case strings.HasPrefix(lowMediaID, "tt") && len(mediaID) >= 7:
		q.IMDBID = mediaID
	default:
		if n, err := strconv.Atoi(mediaID); err == nil {
			q.TMDBID = n
		} else {
			q.Title = mediaID
		}
	}
	res, err := s.deps.Metadata.Scrape(ctx, q)
	if (err != nil || res == nil || res.Media == nil) && streamingFallback != nil {
		// 权威元数据库暂未收录的冷门/极新流媒体条目优雅降级展示自身详情，避免 404
		fallbackMedia := &domain.MediaInfo{
			Source:      streamingFallback.Source,
			Type:        streamingFallback.Type,
			Title:       streamingFallback.Title,
			Year:        streamingFallback.Year,
			PosterPath:  streamingFallback.PosterPath,
			Overview:    metadata.SanitizePlainTextOverview(streamingFallback.Overview),
			VoteAverage: streamingFallback.VoteAvg,
			Genres:      streamingFallback.Genres,
			Extra: map[string]any{
				"media_id":       streamingFallback.MediaID,
				"mediaid_prefix": streamingFallback.Source,
				"detail_link":    streamingFallback.DetailLink,
			},
		}
		if streamingFallback.Season > 0 {
			fallbackMedia.Extra["season"] = streamingFallback.Season
		}
		res = &metadata.ScrapeResult{Media: fallbackMedia}
		err = nil
	}
	if err != nil || res == nil || res.Media == nil {
		writeDetailError(w, http.StatusNotFound, "未查询到对应影视详情")
		return
	}
	if strings.TrimSpace(res.Media.Category) == "" && s.deps.CategoryMatcher != nil {
		res.Media.Category = strings.TrimSpace(s.deps.CategoryMatcher.MatchMediaInfo(res.Media))
	}
	// 将 Extra 中的演职员与推荐提升至响应顶层字段，同时保留完整 MediaInfo 字段
	payload := struct {
		*domain.MediaInfo
		Actors          any `json:"actors,omitempty"`
		Directors       any `json:"directors,omitempty"`
		Recommendations any `json:"recommendations,omitempty"`
	}{
		MediaInfo: res.Media,
	}
	if res.Media.Extra != nil {
		if v, ok := res.Media.Extra["actors"]; ok {
			payload.Actors = v
		}
		if v, ok := res.Media.Extra["directors_info"]; ok {
			payload.Directors = v
		} else if v, ok := res.Media.Extra["directors"]; ok {
			payload.Directors = v
		}
		if v, ok := res.Media.Extra["recommendations"]; ok {
			payload.Recommendations = v
		}
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleMediaEpisodeGroups(w http.ResponseWriter, r *http.Request) {
	tmdbID, _ := strconv.Atoi(r.PathValue("tmdbid"))
	if tmdbID <= 0 || s.deps.Metadata == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	res, err := s.deps.Metadata.Scrape(r.Context(), metadata.ScrapeQuery{
		TMDBID:    tmdbID,
		MediaType: domain.MediaTypeTV,
	})
	if err != nil || res == nil || res.Media == nil || res.Media.Extra == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	if groups, ok := res.Media.Extra["episode_groups"]; ok && groups != nil {
		writeJSON(w, http.StatusOK, groups)
		return
	}
	writeJSON(w, http.StatusOK, []any{})
}

func (s *Server) categoryYAMLPath() string {
	if s.deps.Config != nil && s.deps.Config.Bootstrap != nil && s.deps.Config.Bootstrap.ConfigDir != "" {
		return filepath.Join(s.deps.Config.Bootstrap.ConfigDir, "category.yaml")
	}
	return "category.yaml"
}

func (s *Server) handleMediaCategoryConfig(w http.ResponseWriter, r *http.Request) {
	_, cfg := s.readCategoryRawYAML(r.Context())
	movieMap := make(map[string]any, len(cfg.Movie))
	movieOrder := make([]string, 0, len(cfg.Movie))
	for _, item := range cfg.Movie {
		if item.Name == "" {
			continue
		}
		movieMap[item.Name] = item.Conditions
		movieOrder = append(movieOrder, item.Name)
	}
	tvMap := make(map[string]any, len(cfg.TV))
	tvOrder := make([]string, 0, len(cfg.TV))
	for _, item := range cfg.TV {
		if item.Name == "" {
			continue
		}
		tvMap[item.Name] = item.Conditions
		tvOrder = append(tvOrder, item.Name)
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data: map[string]any{
			"movie":       movieMap,
			"tv":          tvMap,
			"movie_order": movieOrder,
			"tv_order":    tvOrder,
		},
	})
}

func (s *Server) handleMediaCategoryRaw(w http.ResponseWriter, r *http.Request) {
	content, _ := s.readCategoryRawYAML(r.Context())
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data:    map[string]any{"content": content},
	})
}

func (s *Server) handleMediaCategorySaveRaw(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Content string `json:"content"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "请求体无效")
		return
	}
	if err := s.saveCategoryRawYAML(r.Context(), req.Content); err != nil {
		writeDetailError(w, http.StatusBadRequest, "二级分类 YAML 校验失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "category.yaml 已保存并实时热生效"})
}

func (s *Server) handleDiscover(w http.ResponseWriter, r *http.Request) {
	s.handleCatalogQuery(w, r, false)
}

func (s *Server) handleRecommend(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(strings.TrimSpace(r.PathValue("source")), "library") {
		s.handleRecommendLibrary(w, r)
		return
	}
	s.handleCatalogQuery(w, r, true)
}

func (s *Server) handleCatalogQuery(w http.ResponseWriter, r *http.Request, isRecommend bool) {
	if s.deps.Metadata == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	source := strings.ToLower(strings.TrimSpace(r.PathValue("source")))
	page := parseIntQuery(r, "page", 1)
	excludeShortRaw := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("exclude_short_drama")))
	excludeShort := excludeShortRaw != "0" && excludeShortRaw != "false"
	req := metadata.DiscoverRequest{
		Page:              page,
		Limit:             parseIntQuery(r, "count", 0),
		Category:          source,
		SortBy:            firstNonEmptyQuery(r, "sort_by", "sort", "order"),
		Genre:             r.URL.Query().Get("with_genres"),
		Networks:          strings.TrimSpace(r.URL.Query().Get("with_networks")),
		Tags:              strings.TrimSpace(r.URL.Query().Get("tags")),
		Language:          r.URL.Query().Get("with_original_language"),
		Year:              parseIntQuery(r, "year", 0),
		YearRaw:           firstNonEmptyQuery(r, "iyear", "year"),
		DateGte:           strings.TrimSpace(r.URL.Query().Get("date_gte")),
		DateLte:           strings.TrimSpace(r.URL.Query().Get("date_lte")),
		VoteAvgGte:        strings.TrimSpace(r.URL.Query().Get("vote_average.gte")),
		VoteCountGte:      firstNonEmptyQuery(r, "vote_count.gte", "vote_count"),
		AnimeSeason:       strings.TrimSpace(r.URL.Query().Get("season")),
		Channel:           strings.TrimSpace(r.URL.Query().Get("mtype")),
		Area:              firstNonEmptyQuery(r, "area", "iarea"),
		Kind:              firstNonEmptyQuery(r, "kind", "itype"),
		StyleID:           strings.TrimSpace(r.URL.Query().Get("style_id")),
		SeasonVersion:     strings.TrimSpace(r.URL.Query().Get("season_version")),
		SpokenLanguage:    strings.TrimSpace(r.URL.Query().Get("spoken_language_type")),
		SeasonStatus:      strings.TrimSpace(r.URL.Query().Get("season_status")),
		IsFinish:          strings.TrimSpace(r.URL.Query().Get("is_finish")),
		Copyright:         firstNonEmptyQuery(r, "copyright", "_copyright"),
		PayType:           firstNonEmptyQuery(r, "ipay", "chargeInfo"),
		SubjectType:       parseIntQuery(r, "type", 0),
		SubjectCat:        strings.TrimSpace(r.URL.Query().Get("cat")),
		ExcludeShortDrama: excludeShort,
	}
	if req.DateGte == "" {
		req.DateGte = strings.TrimSpace(r.URL.Query().Get("primary_release_date.gte"))
	}
	if req.DateGte == "" {
		req.DateGte = strings.TrimSpace(r.URL.Query().Get("first_air_date.gte"))
	}
	if req.DateLte == "" {
		req.DateLte = strings.TrimSpace(r.URL.Query().Get("primary_release_date.lte"))
	}
	if req.DateLte == "" {
		req.DateLte = strings.TrimSpace(r.URL.Query().Get("first_air_date.lte"))
	}
	switch {
	case strings.HasPrefix(source, "tmdb"):
		req.Sources = []string{metadata.SourceTMDB}
		if strings.Contains(source, "tv") {
			req.MediaType = domain.MediaTypeTV
		} else if strings.Contains(source, "movie") {
			req.MediaType = domain.MediaTypeMovie
		}
		if strings.Contains(source, "trending") {
			req.Category = "trending"
		} else if !isRecommend {
			// /api/v1/discover/tmdb_* 必须走真正的 /discover 接口让全部筛选条件生效
			req.Category = "discover"
		} else {
			req.Category = "popular"
		}
	case strings.HasPrefix(source, "douban"):
		req.Sources = []string{metadata.SourceDouban}
		if strings.Contains(source, "tv") {
			req.MediaType = domain.MediaTypeTV
		} else if strings.Contains(source, "movie") {
			req.MediaType = domain.MediaTypeMovie
		}
		switch source {
		case "douban_showing", "douban_movie_showing":
			req.MediaType = domain.MediaTypeMovie
			req.Category = "movie_showing"
		case "douban_movie_hot":
			req.MediaType = domain.MediaTypeMovie
			req.Category = "movie_hot"
		case "douban_tv_hot":
			req.MediaType = domain.MediaTypeTV
			req.Category = "tv_hot"
		case "douban_tv_animation":
			req.MediaType = domain.MediaTypeTV
			req.Category = "tv_animation"
		case "douban_movie_top250":
			req.MediaType = domain.MediaTypeMovie
			req.Category = "movie_top250"
		case "douban_tv_weekly_chinese":
			req.MediaType = domain.MediaTypeTV
			req.Category = "tv_chinese_best_weekly"
		case "douban_tv_weekly_global":
			req.MediaType = domain.MediaTypeTV
			req.Category = "tv_global_best_weekly"
		case "douban_movies":
			req.MediaType = domain.MediaTypeMovie
			if isRecommend {
				req.Category = "latest"
				if req.SortBy == "" {
					req.SortBy = "R"
				}
			} else {
				req.Category = "discover"
			}
		case "douban_tvs":
			req.MediaType = domain.MediaTypeTV
			if isRecommend {
				req.Category = "latest"
				if req.SortBy == "" {
					req.SortBy = "R"
				}
			} else {
				req.Category = "discover"
			}
		default:
			if strings.Contains(source, "animation") {
				req.MediaType = domain.MediaTypeTV
				req.Category = "tv_animation"
			} else if strings.Contains(source, "weekly_chinese") {
				req.MediaType = domain.MediaTypeTV
				req.Category = "tv_chinese_best_weekly"
			} else if strings.Contains(source, "weekly_global") {
				req.MediaType = domain.MediaTypeTV
				req.Category = "tv_global_best_weekly"
			} else if strings.Contains(source, "top250") {
				req.Category = "movie_top250"
			} else if strings.Contains(source, "showing") {
				req.Category = "movie_showing"
			} else if !isRecommend {
				req.Category = "discover"
			} else {
				req.Category = "popular"
			}
		}
	case strings.HasPrefix(source, "bangumi"):
		req.Sources = []string{metadata.SourceBangumi}
		if isRecommend || strings.Contains(source, "calendar") {
			req.Category = "calendar"
		} else {
			req.Category = "discover"
		}
	case strings.HasPrefix(source, "anilist"):
		req.Sources = []string{metadata.SourceAniList}
		req.Category = "trending"
		// anilist_popular_this_season 等「热门」榜按人气排序，避免与「正在热播」(TRENDING_DESC) 榜单重复
		if req.SortBy == "" && strings.Contains(source, "popular") {
			req.SortBy = "POPULARITY_DESC"
		}
	case source == "bilibili" || strings.HasPrefix(source, "bilibili_"):
		req.Sources = []string{metadata.SourceBilibili}
		if req.Limit <= 0 {
			req.Limit = 30
		}
	case source == "tencentvideo" || source == "tencent" || strings.HasPrefix(source, "tencent"):
		req.Sources = []string{metadata.SourceTencentVideo}
		if req.Limit <= 0 {
			req.Limit = 30
		}
	case source == "mangguo" || source == "mgtv" || strings.HasPrefix(source, "mangguo"):
		req.Sources = []string{metadata.SourceMangguo}
		if req.Limit <= 0 {
			req.Limit = 30
		}
	default:
		req.Sources = []string{source}
	}

	var items []metadata.DiscoverItem
	var err error
	if isRecommend {
		items, err = s.deps.Metadata.Recommend(r.Context(), req)
	} else {
		items, err = s.deps.Metadata.Discover(r.Context(), req)
	}
	if err != nil {
		if !isRecommend {
			writeDetailError(w, http.StatusBadGateway, "上游数据源暂时不可用: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	if items == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	if isTruthyBackdropQuery(r) {
		items = s.deps.Metadata.EnrichDiscoverBackdrops(r.Context(), items, 8)
	}
	writeJSON(w, http.StatusOK, items)
}

func isTruthyBackdropQuery(r *http.Request) bool {
	if r == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("with_backdrop"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func (s *Server) handleBangumiCalendar(w http.ResponseWriter, r *http.Request) {
	if s.deps.Metadata == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	items, err := s.deps.Metadata.Recommend(r.Context(), metadata.DiscoverRequest{
		Sources:  []string{metadata.SourceBangumi},
		Category: "calendar",
	})
	if err != nil {
		writeDetailError(w, http.StatusBadGateway, "Bangumi 每日放送数据源暂时不可用: "+err.Error())
		return
	}
	if items == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	if isTruthyBackdropQuery(r) {
		items = s.deps.Metadata.EnrichDiscoverBackdrops(r.Context(), items, 8)
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleAniListTrending(w http.ResponseWriter, r *http.Request) {
	s.writeAniListSeasonChart(w, r, "TRENDING_DESC")
}

// handleAniListPopularThisSeason 返回 AniList 本季（可用 season/year 覆盖）按人气排序的季番榜。
func (s *Server) handleAniListPopularThisSeason(w http.ResponseWriter, r *http.Request) {
	s.writeAniListSeasonChart(w, r, "POPULARITY_DESC")
}

func (s *Server) writeAniListSeasonChart(w http.ResponseWriter, r *http.Request, sortBy string) {
	if s.deps.Metadata == nil {
		writeDetailError(w, http.StatusServiceUnavailable, "元数据服务未初始化")
		return
	}
	qv := r.URL.Query()
	rawSeason := strings.TrimSpace(qv.Get("season"))
	if rawSeason != "" {
		switch strings.ToUpper(rawSeason) {
		case "WINTER", "SPRING", "SUMMER", "FALL":
		default:
			writeDetailError(w, http.StatusBadRequest, "无效的季番参数 season（仅支持 WINTER / SPRING / SUMMER / FALL）")
			return
		}
	}

	page := 1
	if rawPage := strings.TrimSpace(qv.Get("page")); rawPage != "" {
		n, err := strconv.Atoi(rawPage)
		if err != nil || n <= 0 {
			writeDetailError(w, http.StatusBadRequest, "无效的分页参数 page")
			return
		}
		page = n
	}

	year := 0
	if rawYear := strings.TrimSpace(qv.Get("year")); rawYear != "" {
		n, err := strconv.Atoi(rawYear)
		if err != nil || n < 1900 || n > 2200 {
			writeDetailError(w, http.StatusBadRequest, "无效的年份参数 year")
			return
		}
		year = n
	}

	limit := 20
	rawCount := firstNonEmptyQuery(r, "count", "limit")
	if rawCount != "" {
		n, err := strconv.Atoi(rawCount)
		if err != nil || n <= 0 || n > 100 {
			writeDetailError(w, http.StatusBadRequest, "无效的条数参数 count（仅支持 1..100）")
			return
		}
		limit = n
	}

	items, err := s.deps.Metadata.Discover(r.Context(), metadata.DiscoverRequest{
		Sources:     []string{metadata.SourceAniList},
		Category:    "trending",
		SortBy:      sortBy,
		AnimeSeason: rawSeason,
		Year:        year,
		Page:        page,
		Limit:       limit,
	})
	if err != nil {
		writeDetailError(w, http.StatusBadGateway, "AniList 榜单数据源暂时不可用: "+err.Error())
		return
	}
	if items == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	if isTruthyBackdropQuery(r) {
		items = s.deps.Metadata.EnrichDiscoverBackdrops(r.Context(), items, 8)
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleTMDBSeasons(w http.ResponseWriter, r *http.Request) {
	tmdbID, _ := strconv.Atoi(r.PathValue("tmdbid"))
	if tmdbID <= 0 || s.deps.Metadata == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	res, err := s.deps.Metadata.Scrape(r.Context(), metadata.ScrapeQuery{
		TMDBID:    tmdbID,
		MediaType: domain.MediaTypeTV,
	})
	if err != nil || res == nil || res.Media == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	writeJSON(w, http.StatusOK, res.Media.Seasons)
}

func parseStrictTMDBMediaType(raw string) (domain.MediaType, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return domain.MediaTypeUnknown, false
	}
	mtype := domain.NormalizeMediaType(trimmed)
	if mtype != domain.MediaTypeMovie && mtype != domain.MediaTypeTV {
		return domain.MediaTypeUnknown, false
	}
	return mtype, true
}

func (s *Server) handleTMDBCredits(w http.ResponseWriter, r *http.Request) {
	mtype, ok := parseStrictTMDBMediaType(r.PathValue("type"))
	if !ok {
		writeDetailError(w, http.StatusBadRequest, "无效的媒体类型")
		return
	}
	tmdbID, _ := strconv.Atoi(r.PathValue("tmdbid"))
	if tmdbID <= 0 || s.deps.Metadata == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	actors, err := s.deps.Metadata.GetMediaCredits(r.Context(), mtype, tmdbID)
	if err != nil || actors == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	writeJSON(w, http.StatusOK, actors)
}

func (s *Server) handleTMDBRecommend(w http.ResponseWriter, r *http.Request) {
	mtype, ok := parseStrictTMDBMediaType(r.PathValue("type"))
	if !ok {
		writeDetailError(w, http.StatusBadRequest, "无效的媒体类型")
		return
	}
	tmdbID, _ := strconv.Atoi(r.PathValue("tmdbid"))
	page := parseIntQuery(r, "page", 1)
	if tmdbID <= 0 || s.deps.Metadata == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	items, err := s.deps.Metadata.GetMediaRecommend(r.Context(), mtype, tmdbID, page)
	if err != nil || items == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleTMDBSimilar(w http.ResponseWriter, r *http.Request) {
	mtype, ok := parseStrictTMDBMediaType(r.PathValue("type"))
	if !ok {
		writeDetailError(w, http.StatusBadRequest, "无效的媒体类型")
		return
	}
	tmdbID, _ := strconv.Atoi(r.PathValue("tmdbid"))
	page := parseIntQuery(r, "page", 1)
	if tmdbID <= 0 || s.deps.Metadata == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	items, err := s.deps.Metadata.GetMediaSimilar(r.Context(), mtype, tmdbID, page)
	if err != nil || items == nil {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handlePersonDetailForProvider(provider string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rawID := strings.TrimSpace(r.PathValue("id"))
		personID, err := strconv.Atoi(rawID)
		if err != nil || personID <= 0 {
			writeDetailError(w, http.StatusBadRequest, "无效的人物 ID")
			return
		}
		if s.deps.Metadata == nil {
			writeDetailError(w, http.StatusNotFound, "未查询到对应人物档案")
			return
		}
		detail, derr := s.deps.Metadata.GetPersonDetailByProvider(r.Context(), provider, personID)
		if derr != nil {
			if errors.Is(derr, metadata.ErrPersonProviderUnsupported) {
				writeDetailError(w, http.StatusNotImplemented, derr.Error())
				return
			}
			writeDetailError(w, http.StatusNotFound, "未查询到对应人物档案")
			return
		}
		if detail == nil {
			writeDetailError(w, http.StatusNotFound, "未查询到对应人物档案")
			return
		}
		writeJSON(w, http.StatusOK, detail)
	}
}

func (s *Server) handlePersonCreditsForProvider(provider string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rawID := strings.TrimSpace(r.PathValue("id"))
		personID, err := strconv.Atoi(rawID)
		if err != nil || personID <= 0 {
			writeDetailError(w, http.StatusBadRequest, "无效的人物 ID")
			return
		}
		if s.deps.Metadata == nil {
			writeJSON(w, http.StatusOK, []any{})
			return
		}
		items, derr := s.deps.Metadata.GetPersonCreditsByProvider(r.Context(), provider, personID)
		if derr != nil {
			if errors.Is(derr, metadata.ErrPersonProviderUnsupported) {
				writeDetailError(w, http.StatusNotImplemented, derr.Error())
				return
			}
			writeJSON(w, http.StatusOK, []any{})
			return
		}
		if items == nil {
			writeJSON(w, http.StatusOK, []any{})
			return
		}
		writeJSON(w, http.StatusOK, items)
	}
}

func (s *Server) handlePersonDetail(w http.ResponseWriter, r *http.Request) {
	s.handlePersonDetailForProvider(metadata.SourceTMDB)(w, r)
}

func (s *Server) handlePersonCredits(w http.ResponseWriter, r *http.Request) {
	s.handlePersonCreditsForProvider(metadata.SourceTMDB)(w, r)
}

func firstNonEmptyQuery(r *http.Request, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(r.URL.Query().Get(k)); v != "" {
			return v
		}
	}
	return ""
}
