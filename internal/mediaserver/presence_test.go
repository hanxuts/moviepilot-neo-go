package mediaserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestEmbyFindMediaPresenceAndSkipVirtualEpisodes(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Items":
			if r.URL.Query().Get("IncludeItemTypes") == "Movie" && r.URL.Query().Get("AnyProviderIdEquals") == "tmdb.157336" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "m1",
							"ParentId":       "lib_mv",
							"Type":           "Movie",
							"Name":           "星际穿越",
							"ProductionYear": 2014,
							"ProviderIds":    map[string]string{"Tmdb": "157336", "Imdb": "tt0816692"},
						},
					},
				})
				return
			}
			if r.URL.Query().Get("IncludeItemTypes") == "Series" && r.URL.Query().Get("AnyProviderIdEquals") == "tmdb.101172" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "tv1",
							"ParentId":       "lib_tv",
							"Type":           "Series",
							"Name":           "吞噬星空",
							"ProductionYear": 2020,
							"ProviderIds":    map[string]string{"Tmdb": "101172"},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		case "/emby/Shows/tv1/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"ParentIndexNumber": 1, "IndexNumber": 1, "LocationType": "FileSystem"},
					{"ParentIndexNumber": 1, "IndexNumber": 2, "IndexNumberEnd": 3, "LocationType": "FileSystem"},
					// Virtual 缺失占位集绝不可误判为已入库
					{"ParentIndexNumber": 1, "IndexNumber": 4, "LocationType": "Virtual"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mgr := NewManager(DefaultRefreshDebounce, nil)
	_, err := mgr.Register(ServerConfig{Name: "Emby", Type: ServerTypeEmby, Host: srv.URL, APIKey: "k", Enabled: true})
	if err != nil {
		t.Fatalf("注册 Emby 失败: %v", err)
	}
	defer func() { _ = mgr.Close(context.Background()) }()

	ctx := context.Background()
	mvPres := mgr.FindMediaPresence(ctx, domain.MediaTypeMovie, 157336, "", "星际穿越", "2014")
	if !mvPres.QueriedAny || !mvPres.MovieExists {
		t.Fatalf("期望实时探测到电影已存在: %+v", mvPres)
	}

	tvPres := mgr.FindMediaPresence(ctx, domain.MediaTypeTV, 101172, "", "吞噬星空", "2020")
	if !tvPres.QueriedAny {
		t.Fatalf("期望 QueriedAny=true")
	}
	wantEps := []int{1, 2, 3}
	if !reflect.DeepEqual(tvPres.SeasonEpisodes[1], wantEps) {
		t.Fatalf("期望剧集 S01 仅包含真实入库集 %v（跳过 Virtual 第 4 集），实际=%v", wantEps, tvPres.SeasonEpisodes[1])
	}
}

func TestBug015_TitleYearFallbackWhenProviderIDsMissingAndNoCrossMatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Items":
			// 模拟 Emby 断网未刮削出 ProviderIds：AnyProviderIdEquals 查询返回空，SearchTerm 查询返回同名异片 + 未刮削目标条目
			if r.URL.Query().Get("AnyProviderIdEquals") != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
				return
			}
			if r.URL.Query().Get("SearchTerm") == "Fight Club" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							// 已明确刮削为另一个不同 TMDBID 的同名异片，必须被跳过
							"Id":             "m_other",
							"ParentId":       "lib_mv",
							"Type":           "Movie",
							"Name":           "Fight Club",
							"ProductionYear": 1999,
							"ProviderIds":    map[string]string{"Tmdb": "999999"},
						},
						{
							// 未刮削 ProviderIds 的真实目标条目（名称带括号年份）
							"Id":             "m_unscraped",
							"ParentId":       "lib_mv",
							"Type":           "Movie",
							"Name":           "Fight Club (1999)",
							"ProductionYear": 1999,
							"ProviderIds":    map[string]string{},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mgr := NewManager(DefaultRefreshDebounce, nil)
	defer func() { _ = mgr.Close(context.Background()) }()
	if _, err := mgr.Register(ServerConfig{Name: "Emby", Type: ServerTypeEmby, Host: srv.URL, APIKey: "k", Enabled: true}); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	// 1. 传入 tmdbID=550 + title="Fight Club" + year="1999"，ProviderIds 未命中时应回退标题+年份命中 m_unscraped，且跳过 m_other
	pres := mgr.FindMediaPresence(ctx, domain.MediaTypeMovie, 550, "", "Fight Club", "1999")
	if !pres.MovieExists || len(pres.MatchedItems) != 1 || pres.MatchedItems[0].ItemID != "m_unscraped" {
		t.Fatalf("期望回退标题+年份精准命中未刮削条目 m_unscraped 并排除异片，实际=%+v", pres)
	}

	// 2. 同名但年份不同（例如 2024）时不得串台误匹配 1999 条目
	presWrongYear := mgr.FindMediaPresence(ctx, domain.MediaTypeMovie, 888888, "", "Fight Club", "2024")
	if presWrongYear.MovieExists || len(presWrongYear.MatchedItems) != 0 {
		t.Fatalf("年份不匹配的条目不应被命中: %+v", presWrongYear)
	}
}

func TestBug003_EmbyRefreshByUpdatesTriggersAffectedLibraryScan(t *testing.T) {
	var refreshedItemIDs []string
	var rootRefreshCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "lib_movies", "Name": "Movies", "CollectionType": "movies"},
					{"Id": "lib_tv", "Name": "TV", "CollectionType": "tvshows"},
				},
			})
		case "/emby/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"ItemId": "lib_movies", "Name": "Movies", "CollectionType": "movies", "Locations": []string{"/media/strm/Movies"}},
				{"ItemId": "lib_tv", "Name": "TV", "CollectionType": "tvshows", "Locations": []string{"/media/strm/TV"}},
			})
		case "/emby/Library/Media/Updated":
			w.WriteHeader(http.StatusNoContent)
		case "/emby/Items/lib_movies/Refresh":
			refreshedItemIDs = append(refreshedItemIDs, "lib_movies")
			w.WriteHeader(http.StatusNoContent)
		case "/emby/Items/lib_tv/Refresh":
			refreshedItemIDs = append(refreshedItemIDs, "lib_tv")
			w.WriteHeader(http.StatusNoContent)
		case "/emby/Library/Refresh":
			rootRefreshCount++
			w.WriteHeader(http.StatusNoContent)
		case "/emby/Users/u1/Items/item_ok":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "item_ok", "Name": "Dune"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewEmbyClient(ServerConfig{
		Name:    "emby410",
		Type:    ServerTypeEmby,
		Host:    srv.URL,
		APIKey:  "k",
		Enabled: true,
	})
	ctx := context.Background()

	// 1. 命中具体媒体库路径时，去重调用对应库的 RefreshItemByID
	if err := cli.RefreshByPaths(ctx, []string{
		"/media/strm/Movies/Dune (2021)/Dune.strm",
		"/media/strm/Movies/Fight Club (1999)/Fight Club.strm",
	}); err != nil {
		t.Fatalf("RefreshByPaths 失败: %v", err)
	}
	if !reflect.DeepEqual(refreshedItemIDs, []string{"lib_movies"}) || rootRefreshCount != 0 {
		t.Fatalf("期望对去重后的受影响库 lib_movies 触发一次扫描，实际 refreshed=%v root=%d", refreshedItemIDs, rootRefreshCount)
	}

	// 2. 路径未落入任何已知媒体库时，回退 RefreshRoot 全库扫描
	if err := cli.RefreshByPaths(ctx, []string{"/unmapped/other/Demo.strm"}); err != nil {
		t.Fatalf("未匹配库路径刷新失败: %v", err)
	}
	if rootRefreshCount != 1 {
		t.Fatalf("未命中具体库时应回退 RefreshRoot 1 次，实际=%d", rootRefreshCount)
	}

	// 3. ItemExists 校验合法存在条目、不存在条目及负数非法 ID
	if ok, err := cli.ItemExists(ctx, "item_ok"); err != nil || !ok {
		t.Fatalf("存在条目应返回 true, 实际 ok=%v err=%v", ok, err)
	}
	if ok, err := cli.ItemExists(ctx, "99999999"); err != nil || ok {
		t.Fatalf("不存在条目应返回 false, 实际 ok=%v err=%v", ok, err)
	}
	if ok, err := cli.ItemExists(ctx, "-1"); err != nil || ok {
		t.Fatalf("负数非法 ID 应返回 false, 实际 ok=%v err=%v", ok, err)
	}
}
