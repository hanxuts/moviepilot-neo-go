package api

import (
	"context"
	"path/filepath"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

// correctTransferMedia runs before ranges and rename contexts are constructed,
// including explicit-TMDB/manual and directory-cache recognition paths.
func (s *Server) correctTransferMedia(ctx context.Context, parsed *domain.ParsedMedia, media *domain.MediaInfo, title, subtitle string, row *db.DownloadHistoryRow) bool {
	inv, ok := s.transferRenameHooks().(domain.MediaCorrectionHookInvoker)
	if !ok { return false }
	var history *domain.CorrectionDownloadHistory
	date := ""
	if row != nil && media != nil && row.TMDBID == media.TMDBID {
		history = domain.NewCorrectionDownloadHistory(metainfo.ParseTitle(row.TorrentName,""), metainfo.ParseTitle(row.Seasons+row.Episodes,""), metainfo.ParseTitle(filepath.Base(title),""))
		subtitle, date = row.TorrentDescription, row.TorrentPublishDate
	}
	updated := domain.ApplyMediaCorrection(ctx,inv,parsed,media,"transfer",title,subtitle,date,history)
	if updated && parsed.BeginSeason != nil { sn := *parsed.BeginSeason; media.Season = &sn }
	return updated
}
