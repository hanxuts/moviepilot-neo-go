package chain

import (
	"context"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func (c *MediaChain) SetMediaCorrectionHooks(inv domain.MediaCorrectionHookInvoker) { c.correctionHooks = inv }
func (c *SearchChain) SetMediaCorrectionHooks(inv domain.MediaCorrectionHookInvoker) { c.correctionHooks = inv }

func (c *MediaChain) CorrectMedia(ctx context.Context, parsed *domain.ParsedMedia, media *domain.MediaInfo, stage, title, subtitle, publishDate string, history *domain.CorrectionDownloadHistory) bool {
	if c == nil { return false }
	updated := domain.ApplyMediaCorrection(ctx, c.correctionHooks, parsed, media, stage, title, subtitle, publishDate, history)
	if updated && media != nil && parsed.BeginSeason != nil { s := *parsed.BeginSeason; media.Season = &s }
	return updated
}
