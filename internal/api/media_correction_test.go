package api

import (
 "context"
 "testing"
 "github.com/4Nest/moviepilot-neo-go/internal/db"
 "github.com/4Nest/moviepilot-neo-go/internal/domain"
 "github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type manualCorrectionHost struct{domain.PluginHostGateway;last domain.MediaCorrectionInput}
func(h *manualCorrectionHost)InvokeTransferRename(context.Context,domain.TransferRenameHookInput)domain.TransferRenameHookResult{return domain.TransferRenameHookResult{}}
func(h *manualCorrectionHost)InvokeMediaCorrection(_ context.Context,in domain.MediaCorrectionInput)domain.MediaCorrectionResult{
 h.last=in
 if in.DownloadHistory==nil{return domain.MediaCorrectionResult{}}
 history:=in.DownloadHistory
 episode:=history.TargetTorrentRange.Begin.Episode+history.OriginalFileRange.Begin.Episode-history.OriginalTorrentRange.Begin.Episode
 return domain.MediaCorrectionResult{Updated:true,Season:history.TargetTorrentRange.Begin.Season,SeasonEnd:history.TargetTorrentRange.Begin.Season,Episode:episode,EpisodeEnd:episode}
}
func TestManualTransferCorrectionUsesTrustedDownloadProvenance(t *testing.T){
 host:=&manualCorrectionHost{};s:=&Server{};s.deps.PluginHost=host
 parsed:=metainfo.ParseTitle("Series E14.mkv","")
 media:=&domain.MediaInfo{TMDBID:42,Type:domain.MediaTypeTV,Title:"Series",GenreIDs:[]int{16},OriginCountry:[]string{"JP"}}
 row:=&db.DownloadHistoryRow{TMDBID:42,TorrentName:"Series S01E13-E24",TorrentDescription:"original subtitle",TorrentPublishDate:"2024-07-01T00:00:00Z",Seasons:"S02",Episodes:"E01-E12",Date:"2024-08-01"}
 if !s.correctTransferMedia(context.Background(),parsed,media,"Series E14.mkv","",row){t.Fatal("valid download provenance did not correct manual transfer")}
 rendered,err:=metainfo.RenderRenamePath("{{title}} - {{season_episode}}{{fileExt}}",metainfo.BuildRenameContext(parsed,media,".mkv"),"")
 if err!=nil || rendered!="Series - S02E02.mkv" || *parsed.BeginSeason!=2 || *parsed.BeginEpisode!=2 || *media.Season!=2{t.Fatalf("manual plan/render lost correction: rendered=%s parsed=%+v media=%+v err=%v",rendered,parsed,media,err)}
 if host.last.PublishDate!=row.TorrentPublishDate || host.last.Subtitle!=row.TorrentDescription || host.last.Stage!="transfer" || host.last.OriginalEpisode!=14 || !host.last.Anime{t.Fatalf("manual transfer source evidence lost: %+v",host.last)}
}
