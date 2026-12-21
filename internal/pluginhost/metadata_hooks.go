package pluginhost

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const MetadataHookTimeout = 30 * time.Second

func (m *Manager) InvokeTMDBMetadata(ctx context.Context, in domain.TMDBMetadataHookInput) domain.TMDBMetadataHookResult {
	out := domain.TMDBMetadataHookResult{Metadata: in.Metadata}
	if m == nil {
		return out
	}
	if domain.MetadataHooksBypassed(ctx) || in.TMDBID <= 0 || in.Season < 0 || in.Episode < 0 ||
		(in.Resource != "tv" && in.Resource != "season" && in.Resource != "episode") || (in.Resource == "episode" && in.Episode == 0) {
		return out
	}
	req := pluginsdk.TMDBMetadataHookRequest(in)
	for _, mp := range m.runningHookPlugins(pluginsdk.HookTMDBMetadata) {
		if ctx.Err() != nil {
			break
		}
		mp.mu.RLock()
		rt, enabled, pid := mp.runtime, mp.enabled, mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil || !m.isPermissionGranted(mp, pluginsdk.PermMetadataRead) {
			continue
		}
		req.Metadata = out.Metadata
		hctx, cancel := context.WithTimeout(ctx, MetadataHookTimeout)
		var resp pluginsdk.TMDBMetadataHookResponse
		err := callPluginJSON(hctx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/tmdb-metadata", req, &resp)
		if err == nil && resp.Updated {
			err = validateTMDBHookMetadata(in, resp.Metadata)
		}
		cancel()
		if err != nil {
			m.logHost("WARN", "plugin:"+pid, "metadata.tmdb Hook 超时或异常，保留上游元数据", map[string]any{"error": err.Error()})
			continue
		}
		if resp.Updated {
			out.Updated = true
			out.Metadata = resp.Metadata
		}
	}
	return out
}

func (m *Manager) InvokeMediaCorrection(ctx context.Context, in domain.MediaCorrectionInput) domain.MediaCorrectionResult {
	out := domain.MediaCorrectionResult{Season: in.Season, SeasonEnd: in.SeasonEnd, Episode: in.Episode, EpisodeEnd: in.EpisodeEnd}
	if m == nil {
		return out
	}
	if domain.MetadataHooksBypassed(ctx) || in.TMDBID <= 0 || domain.NormalizeMediaType(in.MediaType) != domain.MediaTypeTV || !validCorrectionRange(in.Season, in.SeasonEnd, in.Episode, in.EpisodeEnd) {
		return out
	}
	if in.Stage != "" && in.Stage != "recognize" && in.Stage != "search" && in.Stage != "subscribe" && in.Stage != "transfer" {
		return out
	}
	var history *pluginsdk.CorrectionDownloadHistory
	if in.DownloadHistory != nil {
		h := in.DownloadHistory
		convert := func(r domain.CorrectionEpisodeRange) pluginsdk.CorrectionEpisodeRange {
			return pluginsdk.CorrectionEpisodeRange{Begin: pluginsdk.CorrectionEpisodePoint(r.Begin), End: pluginsdk.CorrectionEpisodePoint(r.End)}
		}
		history = &pluginsdk.CorrectionDownloadHistory{OriginalTorrentRange: convert(h.OriginalTorrentRange), TargetTorrentRange: convert(h.TargetTorrentRange), OriginalFileRange: convert(h.OriginalFileRange)}
	}
	req := pluginsdk.MediaCorrectionRequest{TMDBID: in.TMDBID, MediaType: in.MediaType, Anime: in.Anime, MediaTitle: in.MediaTitle, Title: in.Title, Subtitle: in.Subtitle, PublishDate: in.PublishDate, Stage: in.Stage,
		EpisodeGroup: in.EpisodeGroup, ApplyWords: append([]string(nil), in.ApplyWords...),
		Season: in.Season, SeasonEnd: in.SeasonEnd, Episode: in.Episode, EpisodeEnd: in.EpisodeEnd, ExplicitSeason: in.ExplicitSeason,
		OriginalSeason: in.OriginalSeason, OriginalSeasonEnd: in.OriginalSeasonEnd, OriginalEpisode: in.OriginalEpisode, OriginalEpisodeEnd: in.OriginalEpisodeEnd, DownloadHistory: history}
	for _, mp := range m.runningHookPlugins(pluginsdk.HookMediaCorrection) {
		if ctx.Err() != nil {
			break
		}
		mp.mu.RLock()
		rt, enabled, pid := mp.runtime, mp.enabled, mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil || !m.isPermissionGranted(mp, pluginsdk.PermMetadataRead) {
			continue
		}
		req.Season, req.SeasonEnd, req.Episode, req.EpisodeEnd = out.Season, out.SeasonEnd, out.Episode, out.EpisodeEnd
		hctx, cancel := context.WithTimeout(ctx, MetadataHookTimeout)
		var resp pluginsdk.MediaCorrectionResponse
		err := callPluginJSON(hctx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/media-correction", req, &resp)
		if err == nil && resp.Updated && !validCorrectionRange(resp.Season, resp.SeasonEnd, resp.Episode, resp.EpisodeEnd) {
			err = fmt.Errorf("invalid corrected season/episode range")
		}
		cancel()
		if err != nil {
			m.logHost("WARN", "plugin:"+pid, "media.correct Hook 超时或异常，保留原始资源范围", map[string]any{"error": err.Error()})
			continue
		}
		if resp.Updated {
			out = domain.MediaCorrectionResult(resp)
			out.Updated = true
		}
	}
	return out
}

func validCorrectionRange(s, se, e, ee int) bool {
	return s >= 0 && se >= s && se <= 10000 && e > 0 && ee > 0 && e <= 100000 && ee <= 100000 && (s != se || ee >= e)
}

func metadataInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case float64:
		return int(n), n == float64(int(n))
	case json.Number:
		i, err := strconv.Atoi(string(n))
		return i, err == nil
	default:
		return 0, false
	}
}

func validateTMDBHookMetadata(in domain.TMDBMetadataHookInput, data map[string]any) error {
	if len(data) == 0 {
		return fmt.Errorf("empty corrected metadata")
	}
	for _, key := range []string{"number_of_seasons", "number_of_episodes", "episode_count"} {
		if value, exists := data[key]; exists {
			n, ok := metadataInt(value)
			if !ok || n < 0 || n > 100000 {
				return fmt.Errorf("invalid metadata count: %s", key)
			}
		}
	}
	if in.Resource == "tv" {
		if _, ok := data["seasons"].([]any); !ok {
			return fmt.Errorf("corrected TV metadata requires seasons")
		}
	}
	if in.Resource == "season" {
		if _, ok := data["episodes"].([]any); !ok {
			return fmt.Errorf("corrected season metadata requires episodes")
		}
	}
	check := func(key string, expected int) error {
		n, ok := metadataInt(data[key])
		if !ok || n != expected {
			return fmt.Errorf("metadata identity mismatch: %s", key)
		}
		return nil
	}
	switch in.Resource {
	case "tv":
		if err := check("id", in.TMDBID); err != nil {
			return err
		}
	case "season", "episode":
		if err := check("season_number", in.Season); err != nil {
			return err
		}
		if in.Resource == "episode" {
			if err := check("episode_number", in.Episode); err != nil {
				return err
			}
		}
	}
	for _, key := range []string{"seasons", "episodes"} {
		v, present := data[key]
		if !present {
			continue
		}
		rows, ok := v.([]any)
		if !ok || len(rows) > 100000 {
			return fmt.Errorf("invalid metadata %s", key)
		}
		seen := make(map[int]bool, len(rows))
		for _, raw := range rows {
			row, ok := raw.(map[string]any)
			if !ok {
				return fmt.Errorf("invalid metadata %s entry", key)
			}
			numberKey := "season_number"
			minNumber := 0
			if key == "episodes" {
				numberKey = "episode_number"
				minNumber = 1
			}
			n, ok := metadataInt(row[numberKey])
			if !ok || n < minNumber || n > 100000 || seen[n] {
				return fmt.Errorf("invalid or duplicate metadata %s", numberKey)
			}
			seen[n] = true
			if key == "episodes" {
				if s, exists := row["season_number"]; exists {
					n, ok := metadataInt(s)
					if !ok || n != in.Season {
						return fmt.Errorf("episode season identity mismatch")
					}
				}
			}
			if count, exists := row["episode_count"]; exists {
				n, ok := metadataInt(count)
				if !ok || n < 0 || n > 100000 {
					return fmt.Errorf("invalid episode count")
				}
			}
		}
	}
	return nil
}
