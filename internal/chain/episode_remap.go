package chain

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// ApplyTransferEpisodeRemap 在整理、整理预览、目录监控与工作流整理链路中统一触发 episode.remap 插件季集修正。
// 未装配 invoker 或插件未修改时零拷贝返回原 parsed 与 false；修改时返回归一化后的新 *ParsedMedia 与 true。
func ApplyTransferEpisodeRemap(
	ctx context.Context,
	invoker domain.EpisodeRemapHookInvoker,
	srcPath string,
	subtitle string,
	parsed *domain.ParsedMedia,
	media *domain.MediaInfo,
	subscribeID int64,
	targetSeason *int,
	episodeGroup string,
) (*domain.ParsedMedia, bool) {
	if invoker == nil || (parsed == nil && strings.TrimSpace(srcPath) == "") {
		return parsed, false
	}
	title := strings.TrimSpace(filepath.Base(strings.TrimSpace(srcPath)))
	if title == "" || title == "." || title == "/" {
		if parsed != nil {
			title = strings.TrimSpace(parsed.OrgString)
		}
	}
	item := domain.BuildEpisodeRemapItemInput(
		0,
		title,
		subtitle,
		strings.TrimSpace(srcPath),
		parsed,
		media,
		subscribeID,
		targetSeason,
		episodeGroup,
		"",
	)
	out := invoker.InvokeEpisodeRemap(ctx, domain.EpisodeRemapHookInput{
		Scene: "transfer",
		Items: []domain.EpisodeRemapItemInput{item},
	})
	for _, r := range out.Results {
		if r.Index != 0 || !r.Updated || r.Skip {
			continue
		}
		remappedParsed := domain.ApplyEpisodeRemap(parsed, r, targetSeason)
		if remappedParsed != nil && remappedParsed != parsed && remappedParsed.EpisodeRemapped {
			return remappedParsed, true
		}
		return parsed, false
	}
	return parsed, false
}

func subEpisodeGroupString(sub *SubscribeRecord) string {
	if sub == nil || sub.EpisodeGroup == nil {
		return ""
	}
	return strings.TrimSpace(*sub.EpisodeGroup)
}

func subscribeTargetSeasonPtr(sub *SubscribeRecord) *int {
	if sub == nil || sub.Type != domain.MediaTypeTV {
		return nil
	}
	if sub.Season > 0 || isExplicitSpecialSeason(sub) {
		s := sub.Season
		return &s
	}
	return nil
}

func buildSubscribeMediaInfoForRemap(sub *SubscribeRecord, base *domain.MediaInfo) *domain.MediaInfo {
	var out domain.MediaInfo
	if base != nil {
		out = *base
	}
	if sub == nil {
		if base == nil {
			return nil
		}
		return &out
	}
	if out.Type == "" || out.Type == domain.MediaTypeUnknown {
		out.Type = sub.Type
	}
	if out.Title == "" {
		out.Title = strings.TrimSpace(sub.Name)
	}
	if out.Year == "" {
		out.Year = strings.TrimSpace(sub.Year)
	}
	if out.TMDBID <= 0 {
		out.TMDBID = sub.TMDBID
	}
	if out.IMDBID == "" {
		out.IMDBID = strings.TrimSpace(sub.IMDBID)
	}
	if out.DoubanID == "" {
		out.DoubanID = strings.TrimSpace(sub.DoubanID)
	}
	if out.BangumiID <= 0 {
		out.BangumiID = sub.BangumiID
	}
	if out.EpisodeGroup == "" {
		out.EpisodeGroup = subEpisodeGroupString(sub)
	}
	return &out
}
