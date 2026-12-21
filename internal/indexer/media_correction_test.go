package indexer

import (
 "context"
 "sync"
 "testing"
 "time"
 "github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type resourceCorrectionRecognizer struct{ parsed *domain.ParsedMedia }
func(r resourceCorrectionRecognizer)Parse(context.Context,string,string,[]string,bool)(*domain.ParsedMedia,error){return r.parsed,nil}
func(r resourceCorrectionRecognizer)ParseBatch(_ context.Context,in []domain.RecognizeInput)([]*domain.ParsedMedia,error){out:=make([]*domain.ParsedMedia,len(in));for i:=range out{out[i]=r.parsed};return out,nil}
type searchResourceCorrection struct{mu sync.Mutex;enabled bool;requests []domain.MediaCorrectionInput}
func(h *searchResourceCorrection)InvokeMediaCorrection(_ context.Context,in domain.MediaCorrectionInput)domain.MediaCorrectionResult{
 h.mu.Lock();defer h.mu.Unlock();h.requests=append(h.requests,in)
 if !h.enabled{return domain.MediaCorrectionResult{}}
 return domain.MediaCorrectionResult{Updated:true,Season:2,SeasonEnd:2,Episode:1,EpisodeEnd:1}
}
func TestCorrectedSearchRangeMatchesOnFreshAndCachedResources(t *testing.T){
 pub:=time.Date(2024,7,1,0,0,0,0,time.UTC)
 spider:=&countingStubSpider{schema:"correction",fn:func(int32,string)SpiderResult{return SpiderResult{PageSize:50,Torrents:[]domain.TorrentInfo{{Title:"Series S01E13",Description:"Release evidence",Enclosure:"https://tracker.example/download/one",PubDate:pub.Format(time.RFC3339)}}}}}
 reg:=NewSpiderRegistry(nil,nil);reg.register(spider);engine:=NewSearchEngine(reg,nil)
 site:=&ResolvedSite{Def:SiteDefinition{Name:"Example",Domain:"tracker.example",Schema:"correction"},Runtime:RuntimeSiteConfig{Name:"Example",Pri:1}}
 s,e:=1,13;p:=&domain.ParsedMedia{Title:"Series",OriginalName:"Series S01E13",Type:domain.MediaTypeTV,BeginSeason:&s,BeginEpisode:&e}
 p.ApplyWords=[]string{`EP <> END >> EP+10`}
 hooks:=&searchResourceCorrection{enabled:true}
 wantS,wantE:=2,1
 req:=SearchRequest{Keywords:[]string{"Series"},MediaType:domain.MediaTypeTV,Sites:[]*ResolvedSite{site},MaxPagesPerSite:1,MaxConcurrency:1,Recognizer:resourceCorrectionRecognizer{p},ExpectedMedia:&domain.MediaInfo{TMDBID:42,Type:domain.MediaTypeTV,Title:"Series"},RequireSeason:&wantS,RequireEpisode:&wantE,EpisodeGroup:"eg-search",MediaCorrectionHooks:hooks}
 for i:=range 2{
  items:=engine.Search(context.Background(),req,nil)
  if len(items)!=1 || *items[0].Parsed.BeginSeason!=2 || *items[0].Parsed.BeginEpisode!=1{t.Fatalf("corrected resource rejected on pass %d: %+v",i,items)}
 }
 if spider.calls.Load()!=1 || *p.BeginSeason!=1 || *p.BeginEpisode!=13 || p.OriginalRange!=nil{t.Fatalf("original/spider cache poisoned: calls=%d parsed=%+v",spider.calls.Load(),p)}
 for _,in:=range hooks.requests{if in.OriginalSeason!=1 || in.OriginalEpisode!=13 || in.PublishDate!=pub.Format(time.RFC3339) || in.Subtitle!="Release evidence" || in.Stage!="search" || in.EpisodeGroup!="eg-search" || len(in.ApplyWords)!=1{t.Fatalf("lost resource evidence: %+v",in)}}
 hooks.enabled=false
 if items:=engine.Search(context.Background(),req,nil);len(items)!=0{t.Fatalf("disabled correction retained cached logical coordinates: %+v",items)}
}
