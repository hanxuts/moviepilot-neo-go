package metadata

import (
 "context"
 "encoding/json"
 "net/http"
 "net/http/httptest"
 "strings"
 "testing"
 "github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type virtualMetadataHooks struct{ enabled bool }
func(h *virtualMetadataHooks)InvokeTMDBMetadata(_ context.Context,in domain.TMDBMetadataHookInput)domain.TMDBMetadataHookResult{
 if !h.enabled{return domain.TMDBMetadataHookResult{Metadata:in.Metadata}}
 if in.Resource=="tv"{
  data:=make(map[string]any,len(in.Metadata));for k,v:=range in.Metadata{data[k]=v}
  data["seasons"]=[]any{map[string]any{"season_number":1,"episode_count":12},map[string]any{"season_number":2,"episode_count":12}}
  data["number_of_seasons"]=2
  return domain.TMDBMetadataHookResult{Updated:true,Metadata:data}
 }
 if in.Season==2{
  if in.Resource=="episode"{return domain.TMDBMetadataHookResult{Updated:true,Metadata:map[string]any{"season_number":2,"episode_number":in.Episode,"name":"Logical episode"}}}
  return domain.TMDBMetadataHookResult{Updated:true,Metadata:map[string]any{"season_number":2,"name":"Logical season","episodes":[]any{map[string]any{"season_number":2,"episode_number":1,"name":"Logical episode","air_date":"2024-07-01"}}}}
 }
 return domain.TMDBMetadataHookResult{Metadata:in.Metadata}
}
func TestVirtualMetadataOverlaysOriginalCachesAndMissingResources(t *testing.T){
 tvCalls:=0
 srv:=httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){
  if r.URL.Path=="/3/tv/42"{tvCalls++;w.Header().Set("Content-Type","application/json");_,_=w.Write([]byte(`{"id":42,"name":"Series","number_of_seasons":1,"number_of_episodes":24,"seasons":[{"season_number":1,"episode_count":24}],"external_ids":{},"translations":{"translations":[]},"credits":{},"images":{},"episode_groups":{},"alternative_titles":{},"recommendations":{}}`));return}
  http.NotFound(w,r)
 }));defer srv.Close()
 c:=NewTMDBClient(TMDBConfig{APIKeyOrToken:"test",BaseURL:srv.URL+"/3",HTTPClient:srv.Client()});defer c.Close()
 hooks:=&virtualMetadataHooks{enabled:true};c.SetMetadataHooks(hooks)
 a:=NewAggregator(AggregatorConfig{TMDB:c,Priority:[]string{SourceTMDB}})
 defer a.detailCache.close();defer a.discoverCache.close()
 q:=ScrapeQuery{TMDBID:42,MediaType:domain.MediaTypeTV,Lightweight:true}
 first,err:=a.Scrape(context.Background(),q)
 if err!=nil || first.Media.NumberOfSeasons!=2 || len(first.Media.Seasons[2])!=12 {t.Fatalf("normalized logical seasons: %+v %v",first,err)}
 again,err:=a.Scrape(context.Background(),q)
 if err!=nil || len(again.Media.Seasons[2])!=12 || tvCalls!=1 {t.Fatalf("cache hook overlay calls=%d result=%+v err=%v",tvCalls,again,err)}
 sc,err:=c.GetSeasonCalendar(context.Background(),42,2)
 if err!=nil || len(sc.Episodes)!=1 || sc.Episodes[0].Season!=2 || sc.Episodes[0].Name!="Logical episode"{t.Fatalf("virtual season rejected: %+v %v",sc,err)}
 ep,err:=c.GetEpisodeMetadata(context.Background(),42,2,1)
 if err!=nil || ep["name"]!="Logical episode"{t.Fatalf("virtual episode rejected: %v %v",ep,err)}
 hooks.enabled=false
 original,err:=a.Scrape(context.Background(),q)
 if err!=nil || original.Media.NumberOfSeasons!=1 || len(original.Media.Seasons[1])!=24 || len(original.Media.Seasons[2])!=0 {t.Fatalf("disabled plugin poisoned original cache: %+v %v",original,err)}
 if _,err:=c.GetSeasonCalendar(context.Background(),42,2);err==nil{t.Fatal("disabled virtual season remained cached")}
}

func TestBangumiReferenceRetainsSequelAndAbsoluteNumberEvidence(t *testing.T){
 srv:=httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){
  w.Header().Set("Content-Type","application/json")
  switch r.URL.Path {
  case "/v0/search/subjects": _,_=w.Write([]byte(`{"data":[{"id":101,"name":"Series","name_cn":"Series"}]}`))
  case "/v0/subjects/101": _,_=w.Write([]byte(`{"id":101,"name":"Series","name_cn":"Series","date":"2024-01-01","platform":"TV","total_episodes":12}`))
  case "/v0/subjects/102": _,_=w.Write([]byte(`{"id":102,"name":"Series Part 2","name_cn":"Series Part 2","date":"2024-07-01","platform":"TV","total_episodes":12}`))
  case "/v0/subjects/101/subjects": _,_=w.Write([]byte(`[{"id":102,"relation":"续集"}]`))
  case "/v0/subjects/102/subjects": _,_=w.Write([]byte(`[{"id":101,"relation":"前传"}]`))
  case "/v0/episodes":
   if r.URL.Query().Get("subject_id")=="102"{_,_=w.Write([]byte(`{"total":1,"data":[{"sort":13,"ep":1,"name":"Next","airdate":"2024-07-01"}]}`))}else{_,_=w.Write([]byte(`{"total":1,"data":[{"sort":1,"ep":1,"name":"First","airdate":"2024-01-01"}]}`))}
  default: http.NotFound(w,r)
  }
 }));defer srv.Close()
 c:=NewBangumiClient(BangumiConfig{BaseURL:srv.URL,AccessToken:"host-only",HTTPClient:srv.Client()})
 out,err:=c.GetSeriesReference(context.Background(),"Series");if err!=nil{t.Fatal(err)}
 subjects:=out["subjects"].([]bangumiReferenceSubject)
 if len(subjects)!=2 || subjects[1].ID!=102 || subjects[1].Date!="2024-07-01" || subjects[1].Episodes[0].Sort!=13 || subjects[1].Episodes[0].Ep!=1{t.Fatalf("sequel evidence lost: %+v",subjects)}
 raw,_:=json.Marshal(out);if strings.Contains(string(raw),"host-only"){t.Fatal("Bangumi credential exported")}
}

func TestTVDBReferenceAllPagesAndCredentialFreeAvailability(t *testing.T){
 srv:=httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter,r *http.Request){
  w.Header().Set("Content-Type","application/json")
  if r.URL.Path=="/login"{_,_=w.Write([]byte(`{"status":"success","data":{"token":"host-only-token"}}`));return}
  if r.Header.Get("Authorization")!="Bearer host-only-token"{t.Error("TVDB did not retain authentication host-side")}
  if r.URL.Query().Get("page")=="0"{_,_=w.Write([]byte(`{"status":"success","data":{"name":"Series","episodes":[{"seasonNumber":1,"number":1,"name":"First","aired":"2024-01-01"}]},"links":{"next":"?page=1"}}`));return}
  _,_=w.Write([]byte(`{"status":"success","data":{"episodes":[{"seasonNumber":2,"number":1,"name":"Second","aired":"2024-07-01"}]},"links":{"next":null}}`))
 }));defer srv.Close()
 c:=NewTVDBClient(TVDBConfig{APIKey:"host-only-key",BaseURL:srv.URL,HTTPClient:srv.Client()})
 out,err:=c.GetSeriesReference(context.Background(),42);if err!=nil{t.Fatal(err)}
 raw,_:=json.Marshal(out)
 if strings.Contains(string(raw),"host-only") || !strings.Contains(string(raw),`"season_number":2`) || !strings.Contains(string(raw),`"air_date":"2024-07-01"`){t.Fatalf("incomplete/unsafe reference: %s",raw)}
 if _,err:=NewTVDBClient(TVDBConfig{}).GetSeriesReference(context.Background(),42);err==nil{t.Fatal("unconfigured TVDB pretended to succeed")}
}
