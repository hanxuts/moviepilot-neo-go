package domain

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

type metadataHookBypassKey struct{}

// WithMetadataHookBypass prevents plugin-to-host metadata calls from recursively
// dispatching plugin hooks. It never changes normal host request behavior.
func WithMetadataHookBypass(ctx context.Context) context.Context {
	return context.WithValue(ctx, metadataHookBypassKey{}, true)
}

func MetadataHooksBypassed(ctx context.Context) bool {
	v, _ := ctx.Value(metadataHookBypassKey{}).(bool)
	return v
}

type TMDBMetadataHookInput struct {
	TMDBID int `json:"tmdb_id"`
	Resource string `json:"resource"`
	Season int `json:"season"`
	Episode int `json:"episode"`
	Metadata map[string]any `json:"metadata"`
}

type TMDBMetadataHookResult struct {
	Updated bool `json:"updated"`
	Metadata map[string]any `json:"metadata,omitempty"`
}

type TMDBMetadataHookInvoker interface {
	InvokeTMDBMetadata(context.Context, TMDBMetadataHookInput) TMDBMetadataHookResult
}

type CorrectionEpisodePoint struct {
	Season int `json:"season"`
	Episode int `json:"episode"`
}

type CorrectionEpisodeRange struct {
	Begin CorrectionEpisodePoint `json:"begin"`
	End CorrectionEpisodePoint `json:"end"`
}

type CorrectionDownloadHistory struct {
	OriginalTorrentRange CorrectionEpisodeRange `json:"original_torrent_range"`
	TargetTorrentRange CorrectionEpisodeRange `json:"target_torrent_range"`
	OriginalFileRange CorrectionEpisodeRange `json:"original_file_range"`
}

type MediaCorrectionInput struct {
	TMDBID int `json:"tmdb_id"`
	MediaType string `json:"media_type"`
	Anime bool `json:"anime"`
	MediaTitle string `json:"media_title,omitempty"`
	Title string `json:"title"`
	Subtitle string `json:"subtitle,omitempty"`
	PublishDate string `json:"publish_date,omitempty"`
	Stage string `json:"stage,omitempty"`
	EpisodeGroup string `json:"episode_group,omitempty"`
	ApplyWords []string `json:"apply_words,omitempty"`
	Season int `json:"season"`
	SeasonEnd int `json:"season_end"`
	Episode int `json:"episode"`
	EpisodeEnd int `json:"episode_end"`
	ExplicitSeason bool `json:"explicit_season"`
	OriginalSeason int `json:"original_season"`
	OriginalSeasonEnd int `json:"original_season_end"`
	OriginalEpisode int `json:"original_episode"`
	OriginalEpisodeEnd int `json:"original_episode_end"`
	DownloadHistory *CorrectionDownloadHistory `json:"download_history,omitempty"`
}

type MediaCorrectionResult struct {
	Updated bool `json:"updated"`
	Season int `json:"season"`
	SeasonEnd int `json:"season_end"`
	Episode int `json:"episode"`
	EpisodeEnd int `json:"episode_end"`
	Reason string `json:"reason,omitempty"`
}

type MediaCorrectionHookInvoker interface {
	InvokeMediaCorrection(context.Context, MediaCorrectionInput) MediaCorrectionResult
}

// ApplyMediaCorrection retains the untouched source range and changes the real
// parsed coordinates used for matching, download coverage, and transfer plans.
func ApplyMediaCorrection(ctx context.Context, inv MediaCorrectionHookInvoker, p *ParsedMedia, media *MediaInfo, stage, title, subtitle, publishDate string, history *CorrectionDownloadHistory) bool {
	if p == nil || media == nil || media.TMDBID <= 0 || media.Type != MediaTypeTV || p.BeginEpisode == nil {
		return false
	}
	s, e := 1, *p.BeginEpisode
	if p.BeginSeason != nil { s = *p.BeginSeason }
	se, ee := s, e
	if p.EndSeason != nil { se = *p.EndSeason }
	if p.EndEpisode != nil { ee = *p.EndEpisode }
	SnapshotMediaCorrection(p)
	if s == 0 && !p.OriginalExplicitSeason { s = 1; if se == 0 { se = 1 } }
	if title != "" { p.CorrectionTitle = title }
	if subtitle != "" { p.CorrectionSubtitle = subtitle }
	if publishDate != "" { p.CorrectionPublishDate = publishDate }
	if inv == nil || MetadataHooksBypassed(ctx) || ctx.Err() != nil || e <= 0 || ee <= 0 { return false }
	// A disjoint episode list cannot be represented by the range protocol.
	if len(p.EpisodeList) > 0 {
		if len(p.EpisodeList) != ee-e+1 { return false }
		for i, n := range p.EpisodeList { if n != e+i { return false } }
	}
	o := p.OriginalRange
	if p.CorrectionTitle == "" { p.CorrectionTitle = p.OriginalName }
	if p.CorrectionTitle == "" { p.CorrectionTitle = p.Title }
	p.CorrectionStage = stage
	animation := false
	genres := media.GenreIDs
	if original, ok := media.Extra["original_genre_ids"].([]int); ok { genres = original }
	for _, id := range genres { if id == 16 { animation = true; break } }
	episodeGroup := strings.TrimSpace(p.EpisodeGroup)
	if episodeGroup == "" { episodeGroup = strings.TrimSpace(media.EpisodeGroup) }
	applyWords := append([]string(nil), p.ApplyWords...)
	resp := inv.InvokeMediaCorrection(ctx, MediaCorrectionInput{
		TMDBID: media.TMDBID, MediaType: "tv", Anime: animation, MediaTitle: media.Title, Title: p.CorrectionTitle, Subtitle: p.CorrectionSubtitle,
		PublishDate: p.CorrectionPublishDate, Stage: stage, EpisodeGroup: episodeGroup, ApplyWords: applyWords, Season: s, SeasonEnd: se, Episode: e, EpisodeEnd: ee,
		ExplicitSeason: p.OriginalExplicitSeason, OriginalSeason: o.Begin.Season, OriginalSeasonEnd: o.End.Season,
		OriginalEpisode: o.Begin.Episode, OriginalEpisodeEnd: o.End.Episode, DownloadHistory: history,
	})
	if !resp.Updated || resp.Season < 0 || resp.SeasonEnd < resp.Season || resp.Episode <= 0 || resp.EpisodeEnd <= 0 || (resp.Season == resp.SeasonEnd && resp.EpisodeEnd < resp.Episode) { return false }
	p.BeginSeason, p.EndSeason = &resp.Season, &resp.SeasonEnd
	p.BeginEpisode, p.EndEpisode = &resp.Episode, &resp.EpisodeEnd
	p.EpisodeList = nil
	if resp.Season == resp.SeasonEnd {
		p.TotalEpisode = resp.EpisodeEnd-resp.Episode+1
		p.SeasonEpisode = fmt.Sprintf("S%02dE%02d", resp.Season, resp.Episode)
		if resp.EpisodeEnd != resp.Episode { p.SeasonEpisode += fmt.Sprintf("-E%02d", resp.EpisodeEnd) }
	} else {
		p.TotalEpisode = 0
		p.SeasonEpisode = fmt.Sprintf("S%02dE%02d-S%02dE%02d", resp.Season, resp.Episode, resp.SeasonEnd, resp.EpisodeEnd)
	}
	return true
}

// MediaEpisodeRangeForSeason projects a multi-season resource onto a requested
// season. Interior season ends require a factual known episode count.
func MediaEpisodeRangeForSeason(p *ParsedMedia, season, total int) (start, end int, ok bool) {
	if p == nil || p.BeginEpisode == nil { return }
	beginSeason := 1
	if p.BeginSeason != nil { beginSeason = *p.BeginSeason }
	endSeason := beginSeason
	if p.EndSeason != nil { endSeason = *p.EndSeason }
	if season < beginSeason || season > endSeason { return }
	start = *p.BeginEpisode
	if season > beginSeason { start = 1 }
	end = start
	if season == endSeason {
		if p.EndEpisode != nil { end = *p.EndEpisode }
	} else {
		if total <= 0 { return 0, 0, false }
		end = total
	}
	if beginSeason == endSeason && end < start { end = start }
	return start, end, start > 0 && end >= start
}

var explicitCorrectionSeason = regexp.MustCompile(`(?i)(?:\bS\d{1,3}(?:E|\b)|第[零〇一二三四五六七八九十百0-9]+季)`)

// SnapshotMediaCorrection records source coordinates before debug tokens are pruned.
func SnapshotMediaCorrection(p *ParsedMedia) {
	if p == nil || p.OriginalRange != nil || p.BeginEpisode == nil { return }
	s, e := 1, *p.BeginEpisode
	if p.BeginSeason != nil { s = *p.BeginSeason }
	se, ee := s, e
	if p.EndSeason != nil { se = *p.EndSeason }
	if p.EndEpisode != nil { ee = *p.EndEpisode }
	p.OriginalExplicitSeason = explicitCorrectionSeason.MatchString(p.OriginalName)
	for _, t := range p.Tokens { if t.Kind == TokenSeason { p.OriginalExplicitSeason = true; break } }
	if s == 0 && !p.OriginalExplicitSeason { s = 1; if se == 0 { se = 1 } }
	p.OriginalRange = &CorrectionEpisodeRange{Begin: CorrectionEpisodePoint{s,e}, End: CorrectionEpisodePoint{se,ee}}
}

// NewCorrectionDownloadHistory accepts only snapshots parsed by the host from
// untouched torrent/file names and the persisted download-time target range.
func NewCorrectionDownloadHistory(originalTorrent, targetTorrent, originalFile *ParsedMedia) *CorrectionDownloadHistory {
	rangeOf := func(p *ParsedMedia) (CorrectionEpisodeRange, bool) {
		if p == nil || p.BeginEpisode == nil { return CorrectionEpisodeRange{}, false }
		cp := *p; cp.OriginalRange = nil; SnapshotMediaCorrection(&cp)
		r := *cp.OriginalRange
		if r.Begin.Season < 0 || r.Begin.Season != r.End.Season || r.Begin.Episode <= 0 || r.End.Episode < r.Begin.Episode { return r,false }
		if len(p.EpisodeList) > 0 {
			if len(p.EpisodeList) != r.End.Episode-r.Begin.Episode+1 { return r,false }
			for i,n := range p.EpisodeList { if n != r.Begin.Episode+i { return r,false } }
		}
		return r,true
	}
	o, ok := rangeOf(originalTorrent); if !ok { return nil }
	t, ok := rangeOf(targetTorrent); if !ok { return nil }
	f, ok := rangeOf(originalFile); if !ok { return nil }
	if o.End.Episode-o.Begin.Episode != t.End.Episode-t.Begin.Episode || f.Begin.Season != o.Begin.Season || f.Begin.Episode < o.Begin.Episode || f.End.Episode > o.End.Episode { return nil }
	return &CorrectionDownloadHistory{OriginalTorrentRange:o, TargetTorrentRange:t, OriginalFileRange:f}
}
