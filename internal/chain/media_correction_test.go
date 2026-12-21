package chain

import (
 "context"
 "testing"
 "time"
 "github.com/4Nest/moviepilot-neo-go/internal/domain"
 "github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type subscriptionCorrection struct{requests []domain.MediaCorrectionInput}
func(h *subscriptionCorrection)InvokeMediaCorrection(_ context.Context,in domain.MediaCorrectionInput)domain.MediaCorrectionResult{
 h.requests=append(h.requests,in)
 return domain.MediaCorrectionResult{Updated:true,Season:2,SeasonEnd:2,Episode:1,EpisodeEnd:1}
}
type correctionCandidateRecognizer struct{p *domain.ParsedMedia}
func(r correctionCandidateRecognizer)Parse(context.Context,string,string,[]string,bool)(*domain.ParsedMedia,error){return r.p,nil}
func(r correctionCandidateRecognizer)ParseBatch(_ context.Context,in []domain.RecognizeInput)([]*domain.ParsedMedia,error){out:=make([]*domain.ParsedMedia,len(in));for i:=range out{out[i]=r.p};return out,nil}
func TestSubscriptionProjectsCrossSeasonCorrectedPack(t *testing.T){
 bs,es,be,ee:=1,2,11,2
 p:=&domain.ParsedMedia{BeginSeason:&bs,EndSeason:&es,BeginEpisode:&be,EndEpisode:&ee}
 sub:=&SubscribeRecord{Type:domain.MediaTypeTV,Season:2,TotalEpisode:12}
 episodes,_:=extractCandidateEpisodes(sub,p)
 if len(episodes)!=2 || episodes[0]!=1 || episodes[1]!=2{t.Fatalf("corrected pack matched wrong season episodes: %v",episodes)}
 sub.Season=1
 episodes,_=extractCandidateEpisodes(sub,p)
 if len(episodes)!=2 || episodes[0]!=11 || episodes[1]!=12{t.Fatalf("first season tail lost: %v",episodes)}
}

func TestSubscriptionCorrectionPrecedesSeasonRejectionAndKeepsOriginal(t *testing.T){
 source:=metainfo.ParseTitle("Series S01E13","")
 source.ApplyWords=[]string{`EP <> END >> EP+10`}
 hooks:=&subscriptionCorrection{}
 c:=NewSubscribeChain(SubscribeChainDeps{Recognizer:correctionCandidateRecognizer{source},MediaCorrectionHooks:hooks})
 pub:=time.Date(2024,7,1,0,0,0,0,time.UTC)
 tor:=domain.TorrentInfo{Title:"Series S01E13",Description:"original subtitle",PubDate:pub.Format(time.RFC3339)}
 eg:="eg-sub"
 sub:=&SubscribeRecord{TMDBID:42,Type:domain.MediaTypeTV,Season:2,Name:"Series",EpisodeGroup:&eg}
 corrected:=c.parseCandidate(context.Background(),tor,sub)
 if ok,reason:=checkSeasonOnly(sub,tor,corrected);!ok{t.Fatalf("correctable resource rejected by subscription: %s",reason)}
 if *corrected.BeginSeason!=2 || *corrected.BeginEpisode!=1 || *source.BeginSeason!=1 || *source.BeginEpisode!=13{t.Fatalf("range propagation/original isolation: corrected=%+v source=%+v",corrected,source)}
 repeated:=c.correctCandidateParsed(context.Background(),corrected,tor,sub)
 if *repeated.BeginEpisode!=1 || repeated.OriginalRange.Begin.Episode!=13{t.Fatalf("repeat stage lost original: %+v",repeated)}
 for _,in:=range hooks.requests{if in.Stage!="subscribe" || in.OriginalEpisode!=13 || in.PublishDate!=pub.Format(time.RFC3339) || in.Subtitle!=tor.Description || in.EpisodeGroup!="eg-sub" || len(in.ApplyWords)!=1{t.Fatalf("lost subscription evidence: %+v",in)}}
}
