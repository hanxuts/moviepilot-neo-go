package pluginhost

import (
 "context"
 "encoding/json"
 "errors"
 "io"
 "net/http"
 "net/http/httptest"
 "strings"
 "testing"
 "time"
 "github.com/4Nest/moviepilot-neo-go/internal/domain"
 "github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type correctionRoundTrip func(*http.Request) (*http.Response,error)
func (f correctionRoundTrip) RoundTrip(r *http.Request)(*http.Response,error){ return f(r) }
func correctionJSON(v any)*http.Response {
 b,_:=json.Marshal(v)
 return &http.Response{StatusCode:200,Body:io.NopCloser(strings.NewReader(string(b))),Header:make(http.Header)}
}
func addCorrectionPlugin(m *Manager,id string,order int,granted,enabled bool,fn correctionRoundTrip){
 perms:=[]string{pluginsdk.PermMetadataRead}
 var grants []string
 if granted {grants=perms}
 m.plugins[id]=&managedPlugin{manifest:pluginsdk.Manifest{ID:id,Order:order,Hooks:[]string{pluginsdk.HookTMDBMetadata,pluginsdk.HookMediaCorrection},Permissions:perms},state:StateRunning,enabled:enabled,grants:&PluginGrantRecord{Granted:grants},runtime:&mockPluginRuntime{client:&http.Client{Transport:fn}}}
}
func TestTMDBMetadataChainRejectsWrongIdentityAndDuplicateEpisodes(t *testing.T){
 m:=&Manager{plugins:make(map[string]*managedPlugin)}
 addCorrectionPlugin(m,"First",1,true,true,func(r *http.Request)(*http.Response,error){return correctionJSON(pluginsdk.TMDBMetadataHookResponse{Updated:true,Metadata:map[string]any{"id":42,"name":"First","seasons":[]any{map[string]any{"season_number":2,"episode_count":12}}}}),nil})
 addCorrectionPlugin(m,"Wrong",2,true,true,func(r *http.Request)(*http.Response,error){return correctionJSON(pluginsdk.TMDBMetadataHookResponse{Updated:true,Metadata:map[string]any{"id":43,"name":"Wrong","seasons":[]any{}}}),nil})
 addCorrectionPlugin(m,"Last",3,true,true,func(r *http.Request)(*http.Response,error){
  var in pluginsdk.TMDBMetadataHookRequest;_ =json.NewDecoder(r.Body).Decode(&in)
  if in.Metadata["name"]!="First" || len(in.Metadata["seasons"].([]any))!=1{t.Fatalf("invalid result reached next plugin: %+v",in)}
  in.Metadata["name"]="Last"
  return correctionJSON(pluginsdk.TMDBMetadataHookResponse{Updated:true,Metadata:in.Metadata}),nil
 })
 upstream:=map[string]any{"id":42,"name":"Original","seasons":[]any{}}
 out:=m.InvokeTMDBMetadata(context.Background(),domain.TMDBMetadataHookInput{TMDBID:42,Resource:"tv",Metadata:upstream})
 if !out.Updated || out.Metadata["name"]!="Last" || upstream["name"]!="Original"{t.Fatalf("metadata chain/original isolation: %+v original=%v",out,upstream)}
 m.plugins=make(map[string]*managedPlugin)
 addCorrectionPlugin(m,"Duplicate",1,true,true,func(*http.Request)(*http.Response,error){return correctionJSON(pluginsdk.TMDBMetadataHookResponse{Updated:true,Metadata:map[string]any{"season_number":2,"episodes":[]any{map[string]any{"episode_number":1},map[string]any{"episode_number":1}}}}),nil})
 out=m.InvokeTMDBMetadata(context.Background(),domain.TMDBMetadataHookInput{TMDBID:42,Resource:"season",Season:2})
 if out.Updated{t.Fatal("duplicate virtual episodes accepted")}
}

func TestCorrectionParentCancellationPreservesUpstream(t *testing.T){
 m:=&Manager{plugins:make(map[string]*managedPlugin)}
 ctx,cancel:=context.WithCancel(context.Background());defer cancel()
 addCorrectionPlugin(m,"Cancel",1,true,true,func(r *http.Request)(*http.Response,error){cancel();return nil,r.Context().Err()})
 addCorrectionPlugin(m,"NotCalled",2,true,true,func(*http.Request)(*http.Response,error){t.Fatal("dispatch continued after parent cancellation");return nil,nil})
 out:=m.InvokeMediaCorrection(ctx,domain.MediaCorrectionInput{TMDBID:42,MediaType:"tv",Season:1,SeasonEnd:1,Episode:13,EpisodeEnd:13})
 if out.Updated || out.Season!=1 || out.Episode!=13 {t.Fatalf("cancelled request changed upstream: %+v",out)}
}

type correctionRawGateway struct{ m *Manager; t *testing.T }
func(g correctionRawGateway)GetTMDB(context.Context,string,int,string)(*pluginsdk.TMDBMetadataResponse,error){return nil,nil}
func(g correctionRawGateway)GetTMDBRaw(ctx context.Context,_ string,id,_,_ int)(map[string]any,error){
 if !domain.MetadataHooksBypassed(ctx){g.t.Fatal("raw context did not bypass hooks")}
 data:=map[string]any{"id":id,"seasons":[]any{}}
 out:=g.m.InvokeTMDBMetadata(ctx,domain.TMDBMetadataHookInput{TMDBID:id,Resource:"tv",Metadata:data})
 if out.Updated{g.t.Fatal("raw source recursively invoked plugin")}
 return data,nil
}
func TestRawMetadataBridgeBypassesRecursionWithoutDisablingNormalHooks(t *testing.T){
 m:=&Manager{plugins:make(map[string]*managedPlugin),tokenIndex:make(map[string]*managedPlugin)}
 calls:=0
 addCorrectionPlugin(m,"Source",1,true,true,func(r *http.Request)(*http.Response,error){
  calls++
  return correctionJSON(pluginsdk.TMDBMetadataHookResponse{Updated:true,Metadata:map[string]any{"id":42,"seasons":[]any{map[string]any{"season_number":2,"episode_count":12}}}}),nil
 })
 m.tokenIndex["scoped"]=m.plugins["Source"]
 m.caps.Metadata=correctionRawGateway{m,t}
 req:=httptest.NewRequest(http.MethodGet,"/host/v1/metadata/tmdb/tv/42/raw",nil);req.Header.Set(pluginsdk.HeaderPluginToken,"scoped")
 rec:=httptest.NewRecorder();m.buildHostBridgeHandler().ServeHTTP(rec,req)
 if rec.Code!=200 || calls!=0 || !strings.Contains(rec.Body.String(),"\"id\":42"){t.Fatalf("raw bridge: %d %s calls=%d",rec.Code,rec.Body.String(),calls)}
 original:=map[string]any{"id":42,"seasons":[]any{}}
 out:=m.InvokeTMDBMetadata(context.Background(),domain.TMDBMetadataHookInput{TMDBID:42,Resource:"tv",Metadata:original})
 if !out.Updated || calls!=1 || len(original["seasons"].([]any))!=0 {t.Fatalf("normal hooks/original isolation: %+v calls=%d",out,calls)}
 for _,path:=range []string{"tv/42/season/-1/raw","tv/42/season/2/episode/0/raw","movie/42/season/1/raw"}{
  req:=httptest.NewRequest(http.MethodGet,"/host/v1/metadata/tmdb/"+path,nil);req.Header.Set(pluginsdk.HeaderPluginToken,"scoped")
  rec:=httptest.NewRecorder();m.buildHostBridgeHandler().ServeHTTP(rec,req)
  if rec.Code!=400{t.Fatalf("invalid raw coordinate accepted: %s status=%d",path,rec.Code)}
 }
}

func TestMediaCorrectionChainOrderValidationAndFailOpen(t *testing.T){
 m:=&Manager{plugins:make(map[string]*managedPlugin)}
 var order []string
 addCorrectionPlugin(m,"Last",30,true,true,func(r *http.Request)(*http.Response,error){
  var in pluginsdk.MediaCorrectionRequest;_ =json.NewDecoder(r.Body).Decode(&in)
  if in.Season!=2 || in.Episode!=1 || in.OriginalEpisode!=13 || in.PublishDate!="2024-07-01" {t.Fatalf("lost chained range/evidence: %+v",in)}
  order=append(order,"last")
  return correctionJSON(pluginsdk.MediaCorrectionResponse{Updated:true,Season:2,SeasonEnd:2,Episode:2,EpisodeEnd:2}),nil
 })
 addCorrectionPlugin(m,"First",10,true,true,func(r *http.Request)(*http.Response,error){
  deadline,ok:=r.Context().Deadline();if !ok || time.Until(deadline)>MetadataHookTimeout {t.Fatal("unbounded hook context")}
  order=append(order,"first")
  return correctionJSON(pluginsdk.MediaCorrectionResponse{Updated:true,Season:2,SeasonEnd:2,Episode:1,EpisodeEnd:1}),nil
 })
 addCorrectionPlugin(m,"Invalid",20,true,true,func(r *http.Request)(*http.Response,error){order=append(order,"invalid");return correctionJSON(pluginsdk.MediaCorrectionResponse{Updated:true,Season:2,SeasonEnd:2,Episode:9,EpisodeEnd:1}),nil})
 addCorrectionPlugin(m,"Error",25,true,true,func(r *http.Request)(*http.Response,error){order=append(order,"error");return nil,errors.New("reference unavailable")})
 for _,id:=range []string{"Disabled","Ungranted"}{addCorrectionPlugin(m,id,0,id=="Disabled",id=="Ungranted",func(*http.Request)(*http.Response,error){t.Fatal("unauthorized hook called");return nil,nil})}
 out:=m.InvokeMediaCorrection(context.Background(),domain.MediaCorrectionInput{TMDBID:42,MediaType:"tv",Season:1,SeasonEnd:1,Episode:13,EpisodeEnd:13,OriginalSeason:1,OriginalSeasonEnd:1,OriginalEpisode:13,OriginalEpisodeEnd:13,PublishDate:"2024-07-01",Stage:"search"})
 if !out.Updated || out.Season!=2 || out.Episode!=2 || strings.Join(order,",")!="first,invalid,error,last"{t.Fatalf("unexpected chain: %+v %v",out,order)}
}

func TestMediaCorrectionRequestForwardsEpisodeGroupAndApplyWords(t *testing.T){
 m:=&Manager{plugins:make(map[string]*managedPlugin)}
 var got pluginsdk.MediaCorrectionRequest
 addCorrectionPlugin(m,"Capture",1,true,true,func(r *http.Request)(*http.Response,error){
  if err:=json.NewDecoder(r.Body).Decode(&got);err!=nil{t.Fatalf("decode request: %v",err)}
  return correctionJSON(pluginsdk.MediaCorrectionResponse{}),nil
 })
 out:=m.InvokeMediaCorrection(context.Background(),domain.MediaCorrectionInput{
  TMDBID:42,MediaType:"tv",Stage:"search",Season:1,SeasonEnd:1,Episode:13,EpisodeEnd:13,
  EpisodeGroup:"eg-1",ApplyWords:[]string{`EP <> END >> EP+10`},
 })
 if out.Updated || got.EpisodeGroup!="eg-1" || len(got.ApplyWords)!=1 || got.ApplyWords[0]!=`EP <> END >> EP+10` {
  t.Fatalf("contract fields lost: out=%+v req=%+v",out,got)
 }
}
