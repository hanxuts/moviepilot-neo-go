package metadata

import (
	"context"
	"strings"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func (a *Aggregator) SetMediaCorrectionHooks(inv domain.MediaCorrectionHookInvoker) {
	a.hooksMu.Lock(); a.correctionHooks = inv; a.hooksMu.Unlock()
}

// Scrape caches only original upstream data. Hooks are overlaid on every result,
// including recognition and detail cache hits; disabling a plugin is immediate.
func (a *Aggregator) Scrape(ctx context.Context, q ScrapeQuery) (*ScrapeResult, error) {
	res, err := a.scrapeOriginal(ctx, q)
	if err != nil || res == nil || res.Media == nil || domain.MetadataHooksBypassed(ctx) { return res, err }
	media := res.Media
	metadataHooksActive := a.tmdb != nil && a.tmdb.metadataHooks(ctx) != nil
	if metadataHooksActive && media.Type == domain.MediaTypeTV && media.TMDBID > 0 {
		detail, derr := a.tmdb.GetDetailLite(ctx, media.Type, media.TMDBID, q.Season, q.EpisodeGroup)
		if derr == nil && detail != nil && detail.metadataUpdated {
			m := detail.Media
			mergeMediaInfo(&m, media)
			res.Media, media = &m, &m
		}
	}
	a.hooksMu.RLock(); inv := a.correctionHooks; a.hooksMu.RUnlock()
	if q.Parsed != nil {
		if strings.TrimSpace(media.EpisodeGroup) == "" && strings.TrimSpace(q.EpisodeGroup) != "" {
			media.EpisodeGroup = strings.TrimSpace(q.EpisodeGroup)
		}
		domain.ApplyMediaCorrection(ctx, inv, q.Parsed, media, "recognize", q.Parsed.CorrectionTitle, q.Parsed.CorrectionSubtitle, q.Parsed.CorrectionPublishDate, nil)
		if q.Parsed.BeginSeason != nil { s := *q.Parsed.BeginSeason; media.Season = &s }
	}
	season := q.Season
	if media.Season != nil { season = *media.Season }
	if season == 0 && q.IncludeCalendar && media.Type == domain.MediaTypeTV { season = 1 }
	if metadataHooksActive && media.Type == domain.MediaTypeTV && media.TMDBID > 0 && (q.IncludeCalendar || q.Season > 0) && q.EpisodeGroup == "" && season >= 0 {
		if sc, cerr := a.tmdb.GetSeasonCalendar(ctx, media.TMDBID, season); cerr == nil && sc != nil {
			res.Calendar = cloneEpisodeAirInfos(sc.Episodes)
			res.Seasons = groupCalendarBySeason(res.Calendar)
			if sc.originalEpisodes != nil {
				if media.Extra == nil { media.Extra = make(map[string]any) }
				media.Extra["original_episodes"] = sc.originalEpisodes
			}
		}
	}
	return res, nil
}
