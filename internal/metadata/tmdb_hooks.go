package metadata

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func (c *TMDBClient) SetMetadataHooks(inv domain.TMDBMetadataHookInvoker) {
	c.mu.Lock(); c.hooks = inv; c.mu.Unlock()
}

func (c *TMDBClient) metadataHooks(ctx context.Context) domain.TMDBMetadataHookInvoker {
	if domain.MetadataHooksBypassed(ctx) { return nil }
	c.mu.RLock(); inv := c.hooks; c.mu.RUnlock(); return inv
}

// GetRawMetadata is the credential-free bypass source for plugin splitters.
// The raw upstream response is never patched, including calls made inside hooks.
func (c *TMDBClient) GetRawMetadata(ctx context.Context, resource string, id, season, episode int) (map[string]any, error) {
	if id <= 0 || season < 0 || episode < 0 { return nil, fmt.Errorf("invalid TMDB resource coordinates") }
	path := fmt.Sprintf("/tv/%d", id)
	switch resource {
	case "movie": path = fmt.Sprintf("/movie/%d", id)
	case "tv":
	case "season": path += fmt.Sprintf("/season/%d", season)
	case "episode":
		if episode == 0 { return nil, fmt.Errorf("episode must be positive") }
		path += fmt.Sprintf("/season/%d/episode/%d", season, episode)
	default: return nil, fmt.Errorf("unsupported TMDB resource %q", resource)
	}
	var data map[string]any
	params := map[string]string{"language": c.languageSnapshot()}
	if resource == "tv" || resource == "movie" { params["append_to_response"] = "external_ids" }
	err := c.getJSON(domain.WithMetadataHookBypass(ctx), path, params, &data)
	return data, err
}

func (c *TMDBClient) applyTVMetadataHook(ctx context.Context, id int, res *TMDBDetailResult) {
	inv := c.metadataHooks(ctx)
	if inv == nil || res == nil || len(res.originalJSON) == 0 || ctx.Err() != nil { return }
	var original map[string]any
	if json.Unmarshal(res.originalJSON, &original) != nil { return }
	result := inv.InvokeTMDBMetadata(ctx, domain.TMDBMetadataHookInput{TMDBID: id, Resource: "tv", Metadata: original})
	if !result.Updated { return }
	raw, err := json.Marshal(result.Metadata); if err != nil { return }
	var detail tmdbDetailPayload
	if json.Unmarshal(raw, &detail) != nil || detail.ID != id { return }
	res.metadataUpdated = true
	m := &res.Media
	var originalDetail tmdbDetailPayload
	if json.Unmarshal(res.originalJSON, &originalDetail) != nil { return }
	if m.Extra == nil { m.Extra = make(map[string]any) }
	originalGenres := make([]int, 0, len(originalDetail.Genres))
	for _, genre := range originalDetail.Genres { originalGenres = append(originalGenres, genre.ID) }
	m.Extra["original_genre_ids"] = originalGenres
	m.Extra["original_origin_country"] = originalDetail.OriginCountry
	changed := func(key string) bool { return !reflect.DeepEqual(original[key], result.Metadata[key]) }
	if changed("name") { m.Title = strings.TrimSpace(detail.Name) }
	if changed("original_name") { m.OriginalTitle = strings.TrimSpace(detail.OriginalName) }
	if changed("original_language") { m.OriginalLanguage = detail.OriginalLanguage }
	if changed("overview") { m.Overview = SanitizePlainTextOverview(detail.Overview) }
	if changed("poster_path") { m.PosterPath = c.fullPosterURL(detail.PosterPath) }
	if changed("backdrop_path") { m.BackdropPath = c.fullBackdropURL(detail.BackdropPath) }
	if changed("first_air_date") { m.ReleaseDate = detail.FirstAirDate; m.Year = extractYearStr(detail.FirstAirDate) }
	if changed("vote_average") { m.VoteAverage = detail.VoteAverage }
	if changed("vote_count") { m.VoteCount = detail.VoteCount }
	if changed("genres") {
		m.Genres, m.GenreIDs = nil, nil
		for _, g := range detail.Genres { m.Genres = append(m.Genres, g.Name); m.GenreIDs = append(m.GenreIDs, g.ID) }
	}
	if changed("origin_country") { m.OriginCountry = append([]string(nil), detail.OriginCountry...) }
	if changed("number_of_seasons") { m.NumberOfSeasons = detail.NumberOfSeasons }
	if changed("number_of_episodes") { m.NumberOfEpisodes = detail.NumberOfEpisodes }
	if changed("seasons") {
		m.Seasons = make(map[int][]int, len(detail.Seasons))
		positive, total := 0, 0
		for _, s := range detail.Seasons {
			if s.SeasonNumber < 0 || s.EpisodeCount < 0 || s.EpisodeCount > 100000 { return }
			eps := make([]int, s.EpisodeCount)
			for i := range eps { eps[i] = i+1 }
			m.Seasons[s.SeasonNumber] = eps
			if s.SeasonNumber > 0 { positive++; total += s.EpisodeCount }
		}
		if !changed("number_of_seasons") { m.NumberOfSeasons = positive }
		if !changed("number_of_episodes") { m.NumberOfEpisodes = total }
	}
	if m.Extra == nil { m.Extra = make(map[string]any) }
	m.Extra["original_seasons"] = curatedMetadataRows(original["seasons"], []string{"id", "season_number", "episode_count", "name", "air_date"})
	if changed("status") { m.Extra["status"] = detail.Status }
	if changed("last_air_date") { m.Extra["last_air_date"] = detail.LastAirDate }
	if changed("episode_run_time") && len(detail.EpisodeRunTime) > 0 { m.Runtime = detail.EpisodeRunTime[0] }
}

func (c *TMDBClient) getSeasonCalendar(ctx context.Context, id, season int, refresh bool) (*SeasonAirCalendar, error) {
	return c.getSeasonCalendarWithLang(ctx, id, season, "", refresh)
}

func (c *TMDBClient) getSeasonCalendarWithLang(ctx context.Context, id, season int, language string, refresh bool) (*SeasonAirCalendar, error) {
	original, err := c.getSeasonCalendarWithLangOriginal(ctx, id, season, language, refresh)
	inv := c.metadataHooks(ctx)
	if inv == nil || ctx.Err() != nil || id <= 0 || season < 0 { return original, err }
	data := make(map[string]any)
	if original != nil && len(original.originalJSON) > 0 {
		if json.Unmarshal(original.originalJSON, &data) != nil { return original, err }
	}
	resp := inv.InvokeTMDBMetadata(ctx, domain.TMDBMetadataHookInput{TMDBID: id, Resource: "season", Season: season, Metadata: data})
	if !resp.Updated { return original, err }
	sc, decodeErr := c.decodeSeasonMetadata(resp.Metadata, season)
	if decodeErr != nil { return original, err }
	if original != nil { sc.originalEpisodes = cloneEpisodeAirInfos(original.Episodes) } else { sc.originalEpisodes = []EpisodeAirInfo{} }
	return sc, nil
}

func (c *TMDBClient) decodeSeasonMetadata(data map[string]any, season int) (*SeasonAirCalendar, error) {
	raw, err := json.Marshal(data); if err != nil { return nil, err }
	var p struct {
		ID int `json:"id"`
		Name string `json:"name"`
		AirDate string `json:"air_date"`
		Season int `json:"season_number"`
		Episodes []struct {
			Number int `json:"episode_number"`
			Name string `json:"name"`
			AirDate string `json:"air_date"`
			Overview string `json:"overview"`
			StillPath string `json:"still_path"`
			Runtime int `json:"runtime"`
			VoteAverage float64 `json:"vote_average"`
		} `json:"episodes"`
	}
	if err := json.Unmarshal(raw, &p); err != nil { return nil, err }
	if p.Season != season { return nil, fmt.Errorf("TMDB season identity mismatch") }
	sc := &SeasonAirCalendar{Season: season, Name: p.Name, AirDate: p.AirDate, EpisodeCount: len(p.Episodes)}
	for _, ep := range p.Episodes {
		if ep.Number <= 0 { return nil, fmt.Errorf("invalid episode number") }
		sc.Episodes = append(sc.Episodes, EpisodeAirInfo{Source: SourceTMDB, Season: season, Episode: ep.Number, AirDate: ep.AirDate, Name: ep.Name, Overview: SanitizePlainTextOverview(ep.Overview), StillPath: c.fullPosterURL(ep.StillPath), Runtime: ep.Runtime, VoteAverage: ep.VoteAverage})
	}
	return sc, nil
}

func curatedMetadataRows(value any, keys []string) []map[string]any {
	rows, _ := value.([]any)
	out := make([]map[string]any, 0, len(rows))
	for _, value := range rows {
		row, ok := value.(map[string]any); if !ok { continue }
		curated := make(map[string]any, len(keys))
		for _, key := range keys {
			switch v := row[key].(type) { case string, float64, int, json.Number: curated[key] = v }
		}
		out = append(out, curated)
	}
	return out
}

// GetSeasonMetadata and GetEpisodeMetadata also permit virtual coordinates:
// plugins are consulted before an upstream missing-resource error is returned.
func (c *TMDBClient) GetSeasonMetadata(ctx context.Context, id, season int) (map[string]any, error) {
	return c.getResourceMetadata(ctx, "season", id, season, 0)
}

func (c *TMDBClient) GetEpisodeMetadata(ctx context.Context, id, season, episode int) (map[string]any, error) {
	return c.getResourceMetadata(ctx, "episode", id, season, episode)
}

func (c *TMDBClient) getResourceMetadata(ctx context.Context, resource string, id, season, episode int) (map[string]any, error) {
	original, err := c.GetRawMetadata(ctx, resource, id, season, episode)
	if inv := c.metadataHooks(ctx); inv != nil && ctx.Err() == nil {
		resp := inv.InvokeTMDBMetadata(ctx, domain.TMDBMetadataHookInput{TMDBID: id, Resource: resource, Season: season, Episode: episode, Metadata: original})
		if resp.Updated { return resp.Metadata, nil }
	}
	return original, err
}
