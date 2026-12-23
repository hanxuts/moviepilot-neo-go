package api

import (
	"context"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type pluginAnnualStatsAdapter struct {
	db         *db.DB
	ms         *mediaserver.Manager
	tmdb       *metadata.TMDBClient
	signSecret string
}

func (a *pluginAnnualStatsAdapter) signInternalArtworkRef(raw string, defaultWidth int) string {
	ref := strings.TrimSpace(raw)
	if ref == "" {
		return ""
	}
	if strings.HasPrefix(ref, "/api/v1/plugin/artwork?") {
		return ref
	}
	// 1. TMDB 内部路径引用 tmdb:/abc.jpg
	if strings.HasPrefix(ref, "tmdb:/") {
		tmdbPath := strings.TrimPrefix(ref, "tmdb:")
		if !isValidSafeTMDBArtworkPath(tmdbPath) {
			return ""
		}
		w := defaultWidth
		if w <= 0 {
			w = 500
		}
		tok, _, err := SignPluginArtworkToken(a.signSecret, pluginArtworkClaims{
			Kind:  "tmdb",
			Path:  tmdbPath,
			Width: clampArtworkWidth(w, "Primary"),
		}, maxPluginArtworkTTL)
		if err != nil {
			return ""
		}
		return "/api/v1/plugin/artwork?token=" + url.QueryEscape(tok)
	}
	// 2. 宿主已验证媒体服引用 ms-verified://<server>/<itemID>/<Primary|Backdrop>
	if strings.HasPrefix(ref, mediaserver.VerifiedArtworkScheme) {
		rest := strings.TrimPrefix(ref, mediaserver.VerifiedArtworkScheme)
		parts := strings.Split(rest, "/")
		if len(parts) != 3 {
			return ""
		}
		srv, err1 := url.PathUnescape(parts[0])
		itemID, err2 := url.PathUnescape(parts[1])
		imgType := parts[2]
		if err1 != nil || err2 != nil || srv == "" || itemID == "" {
			return ""
		}
		if _, serr := mediaserver.SanitizeItemID(itemID); serr != nil {
			return ""
		}
		if imgType != "Backdrop" {
			imgType = "Primary"
		}
		w := defaultWidth
		if w <= 0 {
			if imgType == "Backdrop" {
				w = 1280
			} else {
				w = 500
			}
		}
		tok, _, err := SignPluginArtworkToken(a.signSecret, pluginArtworkClaims{
			Kind:     "mediaserver",
			Server:   srv,
			ItemID:   itemID,
			ImgType:  imgType,
			Width:    clampArtworkWidth(w, imgType),
			Verified: true,
		}, maxPluginArtworkTTL)
		if err != nil {
			return ""
		}
		return "/api/v1/plugin/artwork?token=" + url.QueryEscape(tok)
	}
	// 兼容直接提取 TMDB URL
	if extracted := db.ExtractTMDBPathFromImageRef(ref); extracted != "" && extracted != ref {
		return a.signInternalArtworkRef(extracted, defaultWidth)
	}
	return ""
}

func (a *pluginAnnualStatsAdapter) signPosterItems(items []pluginsdk.AnnualMediaPosterItem) {
	for i := range items {
		// 统一使用 w780（白名单高分规格），兼顾 Retina 展厅与 1080×1800/1920 2× 分享长海报导出锐度
		items[i].PosterURL = a.signInternalArtworkRef(items[i].PosterURL, 780)
		items[i].BackdropURL = a.signInternalArtworkRef(items[i].BackdropURL, 1280)
	}
}

func (a *pluginAnnualStatsAdapter) signMonthlyPoints(pts []pluginsdk.AnnualMonthlyPoint) {
	for i := range pts {
		pts[i].TopPosterURL = a.signInternalArtworkRef(pts[i].TopPosterURL, 342)
	}
}

func (a *pluginAnnualStatsAdapter) signTicket(tk *pluginsdk.AnnualTicketMilestone) {
	if tk == nil {
		return
	}
	tk.PosterURL = a.signInternalArtworkRef(tk.PosterURL, 342)
	tk.BackdropURL = a.signInternalArtworkRef(tk.BackdropURL, 780)
}

func (a *pluginAnnualStatsAdapter) ListAnnualMediaServers(ctx context.Context) ([]pluginsdk.AnnualMediaServerOverview, error) {
	if a.ms == nil {
		return []pluginsdk.AnnualMediaServerOverview{}, nil
	}
	clients := a.ms.ListClients()
	sort.Slice(clients, func(i, j int) bool {
		return clients[i].Config().Name < clients[j].Config().Name
	})
	out := make([]pluginsdk.AnnualMediaServerOverview, 0, len(clients))
	for _, cli := range clients {
		if cli == nil {
			continue
		}
		cfg := cli.Config()
		st := strings.ToLower(strings.TrimSpace(cfg.Type))
		if st != mediaserver.ServerTypeEmby && st != mediaserver.ServerTypeJellyfin && st != mediaserver.ServerTypePlex {
			continue
		}
		ov := pluginsdk.AnnualMediaServerOverview{
			Name:    cfg.Name,
			Type:    st,
			Enabled: cfg.Enabled,
		}
		if cfg.Enabled {
			switch c := cli.(type) {
			case *mediaserver.EmbyJellyfinClient:
				if users, err := c.ListUsers(ctx); err == nil {
					for _, u := range users {
						if u.IsDisabled {
							continue
						}
						ov.Users = append(ov.Users, pluginsdk.AnnualServerUser{
							ID:      u.UserID,
							Name:    u.Name,
							IsAdmin: u.IsAdmin,
						})
					}
				}
			case *mediaserver.PlexClient:
				if accs, err := c.ListAccounts(ctx); err == nil {
					ov.Users = accs
				}
			}
		}
		out = append(out, ov)
	}
	return out, nil
}

// enrichMPPortraitPosters 将 MoviePilot 频道中仅来自 transferhistory/downloadhistory.image（常为 16:9 backdrop）
// 的代表作通过宿主带缓存 TMDB 详情接口纠偏为权威 2:3 竖版 poster_path + 16:9 backdrop_path，彻底消灭竖框横图。
func (a *pluginAnnualStatsAdapter) enrichMPPortraitPosters(ctx context.Context, res *pluginsdk.MPAnnualStatsResponse) {
	if a.tmdb == nil || res == nil || len(res.TopWorks) == 0 {
		return
	}
	type task struct {
		idx       int
		tmdbID    int
		mediaType domain.MediaType
		titleKey  string
	}
	var tasks []task
	for i := range res.TopWorks {
		w := &res.TopWorks[i]
		if w.TMDBID <= 0 {
			continue
		}
		if !w.PosterNeedsPortrait && strings.TrimSpace(w.PosterURL) != "" && strings.TrimSpace(w.BackdropURL) != "" {
			continue
		}
		mt := domain.MediaTypeTV
		if w.MediaType == "movie" {
			mt = domain.MediaTypeMovie
		}
		tasks = append(tasks, task{
			idx:       i,
			tmdbID:    w.TMDBID,
			mediaType: mt,
			titleKey:  mediaserver.NormalizeWorkTitleKey(w.Title),
		})
	}
	if len(tasks) == 0 {
		return
	}

	qCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	var (
		mu             sync.Mutex
		wg             sync.WaitGroup
		sem            = make(chan struct{}, 6)
		fixedByTitle   = make(map[string]string, len(tasks))
		fixedBgByTitle = make(map[string]string, len(tasks))
	)
	for _, tk := range tasks {
		wg.Add(1)
		sem <- struct{}{}
		go func(t task) {
			defer wg.Done()
			defer func() { <-sem }()
			det, err := a.tmdb.GetDetailLite(qCtx, t.mediaType, t.tmdbID, 0, "")
			if err != nil || det == nil {
				return
			}
			pRef := db.ExtractTMDBPathFromImageRef(det.Media.PosterPath)
			bRef := db.ExtractTMDBPathFromImageRef(det.Media.BackdropPath)
			if pRef == "" && bRef == "" {
				return
			}
			mu.Lock()
			w := &res.TopWorks[t.idx]
			if pRef != "" {
				// 原 transferhistory.image 若与真正的 poster 不同，顺带转存为 backdrop 备选
				if w.BackdropURL == "" && w.PosterURL != "" && w.PosterURL != pRef {
					w.BackdropURL = w.PosterURL
				}
				w.PosterURL = pRef
				w.PosterNeedsPortrait = false
				if t.titleKey != "" {
					fixedByTitle[t.titleKey] = pRef
				}
			}
			if bRef != "" {
				w.BackdropURL = bRef
				if t.titleKey != "" {
					fixedBgByTitle[t.titleKey] = bRef
				}
			}
			if w.Rating == 0 && det.Media.VoteAverage > 0 {
				w.Rating = float64(int(det.Media.VoteAverage*10+0.5)) / 10.0
			}
			mu.Unlock()
		}(tk)
	}
	wg.Wait()

	// 同步纠偏月度封面与首尾/深夜票根，确保整个 MP 频道无横图混入竖框
	if len(fixedByTitle) > 0 && res.Transfer != nil {
		for i := range res.Transfer.Monthly {
			if k := mediaserver.NormalizeWorkTitleKey(res.Transfer.Monthly[i].TopTitle); k != "" {
				if pRef := fixedByTitle[k]; pRef != "" {
					res.Transfer.Monthly[i].TopPosterURL = pRef
				}
			}
		}
		for _, tk := range []*pluginsdk.AnnualTicketMilestone{
			res.Transfer.FirstTransfer,
			res.Transfer.LatestTransfer,
			res.Transfer.LatestNightTransfer,
		} {
			if tk != nil {
				if k := mediaserver.NormalizeWorkTitleKey(tk.Title); k != "" {
					if pRef := fixedByTitle[k]; pRef != "" {
						tk.PosterURL = pRef
					}
					if bRef := fixedBgByTitle[k]; bRef != "" && tk.BackdropURL == "" {
						tk.BackdropURL = bRef
					}
				}
			}
		}
	}
	if res.Subscribe != nil && len(res.TopWorks) > 0 {
		subMax := len(res.Subscribe.TopWorks)
		if len(res.TopWorks) < subMax {
			subMax = len(res.TopWorks)
		}
		for i := 0; i < subMax; i++ {
			res.Subscribe.TopWorks[i].PosterURL = res.TopWorks[i].PosterURL
			res.Subscribe.TopWorks[i].BackdropURL = res.TopWorks[i].BackdropURL
		}
	}
}

func (a *pluginAnnualStatsAdapter) GetMPAnnualStats(ctx context.Context, query pluginsdk.MPAnnualStatsQuery, scope pluginhost.MPAnnualBridgeScope) (*pluginsdk.MPAnnualStatsResponse, error) {
	if a.db == nil {
		return &pluginsdk.MPAnnualStatsResponse{}, nil
	}
	res, err := a.db.AggregateMPAnnualStats(ctx, query, db.MPAnnualScopeOptions{
		AllowTransfer:  scope.AllowTransfer,
		AllowSubscribe: scope.AllowSubscribe,
		AllowSite:      scope.AllowSite,
	})
	if err != nil {
		return nil, err
	}
	a.enrichMPPortraitPosters(ctx, res)
	a.signPosterItems(res.TopWorks)
	if res.Subscribe != nil {
		a.signPosterItems(res.Subscribe.TopWorks)
	}
	if res.Transfer != nil {
		a.signMonthlyPoints(res.Transfer.Monthly)
		a.signTicket(res.Transfer.FirstTransfer)
		a.signTicket(res.Transfer.LatestTransfer)
		a.signTicket(res.Transfer.LatestNightTransfer)
	}
	if scope.AllowMediaServer && strings.TrimSpace(query.Username) == "" {
		if srvs, serr := a.ListAnnualMediaServers(ctx); serr == nil {
			res.Servers = srvs
		}
	}
	return res, nil
}

func (a *pluginAnnualStatsAdapter) resolveEmbyClient(serverName string) *mediaserver.EmbyJellyfinClient {
	if a.ms == nil {
		return nil
	}
	want := strings.TrimSpace(serverName)
	clients := a.ms.ListClients()
	sort.Slice(clients, func(i, j int) bool {
		return clients[i].Config().Name < clients[j].Config().Name
	})
	for _, cli := range clients {
		ec, ok := cli.(*mediaserver.EmbyJellyfinClient)
		if !ok || !ec.Config().Enabled {
			continue
		}
		if want == "" || strings.EqualFold(ec.Config().Name, want) {
			return ec
		}
	}
	return nil
}

func (a *pluginAnnualStatsAdapter) resolvePlexClient(serverName string) *mediaserver.PlexClient {
	if a.ms == nil {
		return nil
	}
	want := strings.TrimSpace(serverName)
	clients := a.ms.ListClients()
	sort.Slice(clients, func(i, j int) bool {
		return clients[i].Config().Name < clients[j].Config().Name
	})
	for _, cli := range clients {
		pc, ok := cli.(*mediaserver.PlexClient)
		if !ok || !pc.Config().Enabled {
			continue
		}
		if want == "" || strings.EqualFold(pc.Config().Name, want) {
			return pc
		}
	}
	return nil
}

func (a *pluginAnnualStatsAdapter) backfillArtworkFromLocalDB(
	ctx context.Context,
	items []*[]pluginsdk.AnnualMediaPosterItem,
	monthlies []*[]pluginsdk.AnnualMonthlyPoint,
	tickets []*pluginsdk.AnnualTicketMilestone,
) {
	if a.db == nil {
		return
	}
	needsLookup := false
	for _, slicePtr := range items {
		if slicePtr == nil {
			continue
		}
		for _, it := range *slicePtr {
			if strings.TrimSpace(it.PosterURL) == "" || strings.TrimSpace(it.BackdropURL) == "" {
				needsLookup = true
				break
			}
		}
		if needsLookup {
			break
		}
	}
	if !needsLookup {
		for _, mPtr := range monthlies {
			if mPtr == nil {
				continue
			}
			for _, pt := range *mPtr {
				if pt.TopTitle != "" && strings.TrimSpace(pt.TopPosterURL) == "" {
					needsLookup = true
					break
				}
			}
		}
	}
	if !needsLookup {
		for _, tk := range tickets {
			if tk != nil && tk.Title != "" && (strings.TrimSpace(tk.PosterURL) == "" || strings.TrimSpace(tk.BackdropURL) == "") {
				needsLookup = true
				break
			}
		}
	}
	if !needsLookup {
		return
	}

	fallbacks := a.db.LookupAnnualArtworkFallbacks(ctx)
	if len(fallbacks) == 0 {
		return
	}
	findPair := func(title, origTitle string) (db.AnnualTMDBArtworkPair, bool) {
		for _, cand := range []string{title, origTitle} {
			if k := mediaserver.NormalizeWorkTitleKey(cand); k != "" {
				if pair, ok := fallbacks[k]; ok {
					return pair, true
				}
			}
		}
		for _, cand := range []string{title, origTitle} {
			if bk := mediaserver.NormalizeWorkBaseTitleKey(cand); bk != "" {
				if pair, ok := fallbacks[bk]; ok {
					return pair, true
				}
			}
		}
		return db.AnnualTMDBArtworkPair{}, false
	}

	for _, slicePtr := range items {
		if slicePtr == nil {
			continue
		}
		list := *slicePtr
		for i := range list {
			if strings.TrimSpace(list[i].PosterURL) == "" || strings.TrimSpace(list[i].BackdropURL) == "" {
				if pair, ok := findPair(list[i].Title, list[i].OriginalTitle); ok {
					if strings.TrimSpace(list[i].PosterURL) == "" && pair.PosterRef != "" {
						list[i].PosterURL = pair.PosterRef
					}
					if strings.TrimSpace(list[i].BackdropURL) == "" && pair.BackdropRef != "" {
						list[i].BackdropURL = pair.BackdropRef
					}
				}
			}
		}
	}
	for _, mPtr := range monthlies {
		if mPtr == nil {
			continue
		}
		pts := *mPtr
		for i := range pts {
			if pts[i].TopTitle != "" && strings.TrimSpace(pts[i].TopPosterURL) == "" {
				if pair, ok := findPair(pts[i].TopTitle, ""); ok && pair.PosterRef != "" {
					pts[i].TopPosterURL = pair.PosterRef
				}
			}
		}
	}
	for _, tk := range tickets {
		if tk != nil && tk.Title != "" {
			if strings.TrimSpace(tk.PosterURL) == "" || strings.TrimSpace(tk.BackdropURL) == "" {
				if pair, ok := findPair(tk.Title, ""); ok {
					if strings.TrimSpace(tk.PosterURL) == "" && pair.PosterRef != "" {
						tk.PosterURL = pair.PosterRef
					}
					if strings.TrimSpace(tk.BackdropURL) == "" && pair.BackdropRef != "" {
						tk.BackdropURL = pair.BackdropRef
					}
				}
			}
		}
	}
}

func (a *pluginAnnualStatsAdapter) GetEmbyAnnualStats(ctx context.Context, query pluginsdk.EmbyAnnualStatsQuery) (*pluginsdk.EmbyAnnualStatsResponse, error) {
	cli := a.resolveEmbyClient(query.Server)
	if cli == nil {
		return &pluginsdk.EmbyAnnualStatsResponse{Configured: false}, nil
	}
	res, err := cli.CollectAnnualStats(ctx, query)
	if err != nil {
		return nil, err
	}
	a.backfillArtworkFromLocalDB(
		ctx,
		[]*[]pluginsdk.AnnualMediaPosterItem{&res.TopWorks, &res.TopMovies, &res.TopSeries},
		[]*[]pluginsdk.AnnualMonthlyPoint{&res.WatchOverview.Monthly},
		[]*pluginsdk.AnnualTicketMilestone{res.Circadian.FirstWatchTicket, res.Circadian.LastWatchTicket, res.Circadian.LatestNightTicket},
	)
	a.signPosterItems(res.TopWorks)
	a.signPosterItems(res.TopMovies)
	a.signPosterItems(res.TopSeries)
	a.signMonthlyPoints(res.WatchOverview.Monthly)
	a.signTicket(res.Circadian.FirstWatchTicket)
	a.signTicket(res.Circadian.LastWatchTicket)
	a.signTicket(res.Circadian.LatestNightTicket)
	return res, nil
}

func (a *pluginAnnualStatsAdapter) GetPlexAnnualStats(ctx context.Context, query pluginsdk.PlexAnnualStatsQuery) (*pluginsdk.PlexAnnualStatsResponse, error) {
	cli := a.resolvePlexClient(query.Server)
	if cli == nil {
		return &pluginsdk.PlexAnnualStatsResponse{Configured: false}, nil
	}
	res, err := cli.CollectAnnualStats(ctx, query)
	if err != nil {
		return nil, err
	}
	a.backfillArtworkFromLocalDB(
		ctx,
		[]*[]pluginsdk.AnnualMediaPosterItem{&res.TopWorks, &res.TopWatched, &res.TopCurated},
		[]*[]pluginsdk.AnnualMonthlyPoint{&res.LibrarySummary.MonthlyAdded, &res.WatchOverview.MonthlyWatch},
		[]*pluginsdk.AnnualTicketMilestone{res.Circadian.FirstWatchTicket, res.Circadian.LastWatchTicket, res.Circadian.LatestNightTicket},
	)
	a.signPosterItems(res.TopWorks)
	a.signPosterItems(res.TopWatched)
	a.signPosterItems(res.TopCurated)
	a.signMonthlyPoints(res.LibrarySummary.MonthlyAdded)
	a.signMonthlyPoints(res.WatchOverview.MonthlyWatch)
	a.signTicket(res.Circadian.FirstWatchTicket)
	a.signTicket(res.Circadian.LastWatchTicket)
	a.signTicket(res.Circadian.LatestNightTicket)
	return res, nil
}
