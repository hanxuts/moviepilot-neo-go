package main

import (
 "context"
 "path/filepath"
 "testing"
 "github.com/4Nest/moviepilot-neo-go/internal/db"
 "github.com/4Nest/moviepilot-neo-go/internal/domain"
 "github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type planningResourceCorrection struct{last domain.MediaCorrectionInput}
func(h *planningResourceCorrection)InvokeMediaCorrection(_ context.Context,in domain.MediaCorrectionInput)domain.MediaCorrectionResult{
 h.last=in
 return domain.MediaCorrectionResult{Updated:true,Season:2,SeasonEnd:2,Episode:1,EpisodeEnd:1}
}
func(h *planningResourceCorrection)InvokeTransferRename(context.Context,domain.TransferRenameHookInput)domain.TransferRenameHookResult{return domain.TransferRenameHookResult{}}
func TestTransferPlanningUsesCorrectedCoordinatesBeforeRendering(t *testing.T){
 ctx:=context.Background()
 database,err:=db.Open(ctx,db.Config{Type:"sqlite",SQLitePath:filepath.Join(t.TempDir(),"planning.db")});if err!=nil{t.Fatal(err)};defer database.Close()
 if err:=database.SetConfig(ctx,"Env:TV_RENAME_FORMAT","{{title}}/{{title}} - {{season_episode}}{{fileExt}}");err!=nil{t.Fatal(err)}
 parsed:=metainfo.ParseTitle("Series S01E13","")
 media:=&domain.MediaInfo{TMDBID:42,Type:domain.MediaTypeTV,Title:"Series"}
 hooks:=&planningResourceCorrection{}
 rel,err:=buildStandardMediaRelPath(ctx,database,nil,parsed,media,"Series.S01E13.mkv",hooks)
 if err!=nil{t.Fatal(err)}
 if rel.Base()!="Series - S02E01.mkv" || *parsed.BeginSeason!=2 || *parsed.BeginEpisode!=1{t.Fatalf("plan/render did not consume correction: rel=%s parsed=%+v",rel,parsed)}
 if hooks.last.Stage!="transfer" || hooks.last.OriginalSeason!=1 || hooks.last.OriginalEpisode!=13 || parsed.OriginalRange.Begin.Episode!=13{t.Fatalf("transfer original evidence lost: %+v",hooks.last)}
}
