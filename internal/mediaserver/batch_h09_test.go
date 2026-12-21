package mediaserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBatchH09_Loop402_ManagerFindMediaPresenceReportsFailedServers(t *testing.T) {
	onlineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{
						"Id":             "tv-online-1",
						"ParentId":       "lib-tv",
						"Type":           "Series",
						"Name":           "Demo Show",
						"ProductionYear": 2025,
						"ProviderIds":    map[string]string{"Tmdb": "123456"},
					},
				},
			})
		case "/emby/Shows/tv-online-1/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"ParentIndexNumber": 1, "IndexNumber": 1, "LocationType": "FileSystem", "Path": "/media/Demo Show/Season 01/Demo Show - S01E01.mkv"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer onlineSrv.Close()

	offlineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer offlineSrv.Close()

	mgr := NewManager(0, nil)
	if _, err := mgr.Register(ServerConfig{Name: "EmbyOnline", Type: ServerTypeEmby, Host: onlineSrv.URL, APIKey: "k-online", Enabled: true}); err != nil {
		t.Fatalf("Register EmbyOnline 失败: %v", err)
	}
	if _, err := mgr.Register(ServerConfig{Name: "EmbyOffline", Type: ServerTypeEmby, Host: offlineSrv.URL, APIKey: "k-offline", Enabled: true}); err != nil {
		t.Fatalf("Register EmbyOffline 失败: %v", err)
	}

	pres := mgr.FindMediaPresence(context.Background(), domain.MediaTypeTV, 123456, "", "Demo Show", "2025")
	if !pres.QueriedAny {
		t.Fatalf("期望至少一个实例在线时 QueriedAny=true")
	}
	if !reflect.DeepEqual(pres.SeasonEpisodes[1], []int{1}) {
		t.Fatalf("期望保留在线实例结果 S01=[1]，实际=%v", pres.SeasonEpisodes[1])
	}
	if !reflect.DeepEqual(pres.FailedServers, []string{"EmbyOffline"}) {
		t.Fatalf("期望 FailedServers=[EmbyOffline]，实际=%v", pres.FailedServers)
	}
}

func TestBatchH09_Loop403_MediaSourcesNonDerivativeVariantPreserved(t *testing.T) {
	SetEpisodeVariantPathMatcher(nil)
	t.Cleanup(func() { SetEpisodeVariantPathMatcher(nil) })

	var gotSeriesFields string
	var gotBatchFields string
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Shows/tv1/Episodes":
			gotSeriesFields = r.URL.Query().Get("Fields")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					// S01E01: 主 Path 是 [Pure]，但 MediaSources 包含正片 -> 必须保留
					{
						"ParentIndexNumber": 1,
						"IndexNumber":       1,
						"LocationType":      "FileSystem",
						"Path":              "/media/Show/Season 01/Show - S01E01 - 1080p [Pure].mkv",
						"MediaSources": []map[string]any{
							{"Path": "/media/Show/Season 01/Show - S01E01 - 1080p [Pure].mkv"},
							{"Path": "/media/Show/Season 01/Show - S01E01 - 1080p.mkv"},
						},
					},
					// S01E02: 主 Path 与所有 MediaSources 均为衍生变体 -> 必须过滤
					{
						"ParentIndexNumber": 1,
						"IndexNumber":       2,
						"LocationType":      "FileSystem",
						"Path":              "/media/Show/Season 01/Show - S01E02 - 1080p [Pure].mkv",
						"MediaSources": []map[string]any{
							{"Path": "/media/Show/Season 01/Show - S01E02 - 1080p [Plus].mkv"},
						},
					},
					// S01E03: 主 Path 为空，但 MediaSources 仅有衍生变体 -> 必须过滤
					{
						"ParentIndexNumber": 1,
						"IndexNumber":       3,
						"LocationType":      "FileSystem",
						"Path":              "",
						"MediaSources": []map[string]any{
							{"Path": "/media/Show/Season 01/Show - S01E03 - 1080p [Pure].mkv"},
						},
					},
				},
			})
		case "/emby/Users/u1/Items":
			gotBatchFields = r.URL.Query().Get("Fields")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 2,
				"Items": []map[string]any{
					{
						"Type":              "Episode",
						"SeriesId":          "tv1",
						"ParentIndexNumber": 1,
						"IndexNumber":       1,
						"LocationType":      "FileSystem",
						"Path":              "/media/Show/Season 01/Show - S01E01 - 1080p [Pure].mkv",
						"MediaSources": []map[string]any{
							{"Path": "/media/Show/Season 01/Show - S01E01 - 1080p.mkv"},
						},
					},
					{
						"Type":              "Episode",
						"SeriesId":          "tv1",
						"ParentIndexNumber": 1,
						"IndexNumber":       2,
						"LocationType":      "FileSystem",
						"Path":              "/media/Show/Season 01/Show - S01E02 - 1080p [Pure].mkv",
						"MediaSources": []map[string]any{
							{"Path": "/media/Show/Season 01/Show - S01E02 - 1080p [Pure].mkv"},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	embyCli := NewEmbyClient(ServerConfig{Name: "Emby", Type: ServerTypeEmby, Host: embySrv.URL, APIKey: "k", Enabled: true})
	eps, err := embyCli.GetSeriesSeasonEpisodes(context.Background(), "tv1")
	if err != nil {
		t.Fatalf("GetSeriesSeasonEpisodes 失败: %v", err)
	}
	if !strings.Contains(gotSeriesFields, "MediaSources") {
		t.Fatalf("GetSeriesSeasonEpisodes Fields 必须包含 MediaSources，实际=%q", gotSeriesFields)
	}
	if !reflect.DeepEqual(eps[1], []int{1}) {
		t.Fatalf("Emby GetSeriesSeasonEpisodes 期望保留 [1]，实际=%v", eps[1])
	}

	batch, ok, err := embyCli.getLibraryEpisodesBatch(context.Background(), "lib1")
	if err != nil || !ok {
		t.Fatalf("getLibraryEpisodesBatch 失败: ok=%v err=%v", ok, err)
	}
	if !strings.Contains(gotBatchFields, "MediaSources") {
		t.Fatalf("getLibraryEpisodesBatch Fields 必须包含 MediaSources，实际=%q", gotBatchFields)
	}
	if !reflect.DeepEqual(batch["tv1"][1], []int{1}) {
		t.Fatalf("Emby getLibraryEpisodesBatch 期望保留 [1]，实际=%v", batch["tv1"][1])
	}

	// 验证 Ugreen 9443 Emby 兼容模式同样支持 MediaSources 判定
	var gotUgreenFields string
	ugSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users/AuthenticateByName":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "ug-demo-token",
				"User":        map[string]any{"Id": "ug-u1"},
			})
		case "/emby/Shows/ugtv1/Episodes":
			gotUgreenFields = r.URL.Query().Get("Fields")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{
						"ParentIndexNumber": 2,
						"IndexNumber":       5,
						"LocationType":      "FileSystem",
						"Path":              "/media/Show/Season 02/Show - S02E05 - 1080p [Pure].mkv",
						"MediaSources": []map[string]any{
							{"Path": "/media/Show/Season 02/Show - S02E05 - 1080p.mkv"},
						},
					},
					{
						"ParentIndexNumber": 2,
						"IndexNumber":       6,
						"LocationType":      "FileSystem",
						"Path":              "/media/Show/Season 02/Show - S02E06 - 1080p [Pure].mkv",
						"MediaSources": []map[string]any{
							{"Path": "/media/Show/Season 02/Show - S02E06 - 1080p [Plus].mkv"},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ugSrv.Close()

	ugCli := NewUgreenClient(ServerConfig{
		Name:     "Ugreen9443",
		Type:     ServerTypeUgreen,
		Host:     ugSrv.URL,
		Username: "demo-user",
		Password: "demo-password",
		Mode:     UgreenModeMediaService,
		Enabled:  true,
	})
	ugEps, err := ugCli.getMediaServiceSeriesEpisodes(context.Background(), "ugtv1")
	if err != nil {
		t.Fatalf("Ugreen getMediaServiceSeriesEpisodes 失败: %v", err)
	}
	if !strings.Contains(gotUgreenFields, "MediaSources") {
		t.Fatalf("Ugreen Fields 必须包含 MediaSources，实际=%q", gotUgreenFields)
	}
	if !reflect.DeepEqual(ugEps[2], []int{5}) {
		t.Fatalf("Ugreen 期望保留 [5]，实际=%v", ugEps[2])
	}
}

func TestBatchH09_Loop405_PlexRefreshByPathsUsesCachedSectionsAndMixedFallback(t *testing.T) {
	var (
		sectionsCalls atomic.Int32
		secRefCalls   atomic.Int32
		rootRefCalls  atomic.Int32
		includeNewLib atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/library/sections":
			sectionsCalls.Add(1)
			dirs := []map[string]any{
				{
					"key":      "1",
					"title":    "Movies",
					"type":     "movie",
					"Location": []map[string]any{{"path": "/media/movies"}},
				},
			}
			if includeNewLib.Load() {
				dirs = append(dirs, map[string]any{
					"key":      "2",
					"title":    "Anime",
					"type":     "show",
					"Location": []map[string]any{{"path": "/media/anime"}},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{"Directory": dirs},
			})
		case "/library/sections/1/refresh", "/library/sections/2/refresh":
			secRefCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		case "/library/sections/all/refresh":
			rootRefCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewPlexClient(ServerConfig{Name: "PlexTest", Type: ServerTypePlex, Host: srv.URL, APIKey: "tok", Enabled: true})
	ctx := context.Background()

	// 1. 连续两次命中已缓存路径，仅拉取一次 /library/sections
	if err := cli.RefreshByPaths(ctx, []string{"/media/movies/FilmA/FilmA.mkv"}); err != nil {
		t.Fatalf("第一次 RefreshByPaths 失败: %v", err)
	}
	if err := cli.RefreshByPaths(ctx, []string{"/media/movies/FilmB/FilmB.mkv"}); err != nil {
		t.Fatalf("第二次 RefreshByPaths 失败: %v", err)
	}
	if sectionsCalls.Load() != 1 || secRefCalls.Load() != 2 || rootRefCalls.Load() != 0 {
		t.Fatalf("缓存命中预期 secCalls=1 secRef=2 rootRef=0，实际 secCalls=%d secRef=%d rootRef=%d",
			sectionsCalls.Load(), secRefCalls.Load(), rootRefCalls.Load())
	}

	// 2. 模拟缓存过期且传入混合路径（命中 + 未命中）：必须刷新过期分区缓存，且既执行局部刷新又补全库回退
	cli.mu.Lock()
	cli.sectionsExp = time.Now().Add(-time.Minute)
	cli.mu.Unlock()

	if err := cli.RefreshByPaths(ctx, []string{
		"/media/movies/FilmC/FilmC.mkv",
		"/media/unmapped/Other/Other.mkv",
	}); err != nil {
		t.Fatalf("混合路径 RefreshByPaths 失败: %v", err)
	}
	if sectionsCalls.Load() != 2 || secRefCalls.Load() != 3 || rootRefCalls.Load() != 1 {
		t.Fatalf("过期混合路径预期 secCalls=2 secRef=3 rootRef=1，实际 secCalls=%d secRef=%d rootRef=%d",
			sectionsCalls.Load(), secRefCalls.Load(), rootRefCalls.Load())
	}

	// 3. 缓存未过期但 Plex 新增分库 Location：未命中触发一次 FetchSections 刷新后精准命中，无需再触发 RefreshRoot
	includeNewLib.Store(true)
	if err := cli.RefreshByPaths(ctx, []string{"/media/anime/ShowA/S01E01.mkv"}); err != nil {
		t.Fatalf("新增分库路径 RefreshByPaths 失败: %v", err)
	}
	if sectionsCalls.Load() != 3 || secRefCalls.Load() != 4 || rootRefCalls.Load() != 1 {
		t.Fatalf("新增分库精准命中预期 secCalls=3 secRef=4 rootRef=1，实际 secCalls=%d secRef=%d rootRef=%d",
			sectionsCalls.Load(), secRefCalls.Load(), rootRefCalls.Load())
	}
}
