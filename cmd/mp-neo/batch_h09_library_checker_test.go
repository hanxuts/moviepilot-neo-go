package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
)

func TestBatchH09_Loop402_LibraryCheckerPartialOfflineFallbackOnlyOfflineServer(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "loop402_checker.db")})
	if err != nil {
		t.Fatalf("打开测试 SQLite 失败: %v", err)
	}
	defer database.Close()

	// 本地 mediaserveritem 快照：
	// - EmbyOnline 旧快照有 S01E01, S01E02（但实时库里 S01E02 已被用户删片）
	// - EmbyOffline 快照有 S01E03, S01E04（实时接口离线 500）
	if err := database.UpsertMediaServerItems(ctx, []db.MediaServerItemRow{
		{
			Server:     "EmbyOnline",
			Library:    "TV",
			ItemID:     "online-series-1",
			ItemType:   string(domain.MediaTypeTV),
			Title:      "Multi Server Drama",
			Year:       "2025",
			TMDBID:     778899,
			SeasonInfo: map[int][]int{1: {1, 2}},
		},
		{
			Server:     "EmbyOffline",
			Library:    "TV",
			ItemID:     "offline-series-1",
			ItemType:   string(domain.MediaTypeTV),
			Title:      "Multi Server Drama",
			Year:       "2025",
			TMDBID:     778899,
			SeasonInfo: map[int][]int{1: {3, 4}},
		},
	}); err != nil {
		t.Fatalf("预置 mediaserveritem 失败: %v", err)
	}

	onlineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{
						"Id":             "online-series-1",
						"ParentId":       "lib-tv",
						"Type":           "Series",
						"Name":           "Multi Server Drama",
						"ProductionYear": 2025,
						"ProviderIds":    map[string]string{"Tmdb": "778899"},
					},
				},
			})
		case "/emby/Shows/online-series-1/Episodes":
			// 实时 EmbyOnline 仅剩 S01E01（S01E02 已删除）
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"ParentIndexNumber": 1, "IndexNumber": 1, "LocationType": "FileSystem", "Path": "/media/Multi Server Drama/Season 01/Multi Server Drama - S01E01.mkv"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer onlineSrv.Close()

	offlineSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer offlineSrv.Close()

	msMgr := mediaserver.NewManager(0, nil)
	if _, err := msMgr.Register(mediaserver.ServerConfig{Name: "EmbyOnline", Type: mediaserver.ServerTypeEmby, Host: onlineSrv.URL, APIKey: "tok-a", Enabled: true}); err != nil {
		t.Fatalf("Register EmbyOnline 失败: %v", err)
	}
	if _, err := msMgr.Register(mediaserver.ServerConfig{Name: "EmbyOffline", Type: mediaserver.ServerTypeEmby, Host: offlineSrv.URL, APIKey: "tok-b", Enabled: true}); err != nil {
		t.Fatalf("Register EmbyOffline 失败: %v", err)
	}

	checker := &dbAndMediaServerLibraryChecker{
		database: database,
		msMgr:    msMgr,
		cacheTTL: time.Minute,
	}
	sub := &chain.SubscribeRecord{
		Name:   "Multi Server Drama",
		Year:   "2025",
		Type:   domain.MediaTypeTV,
		TMDBID: 778899,
		Season: 1,
	}

	// 首次查询（穿透实时查重 + 离线实例快照回退）与二次查询（命中短缓存仍保留 FailedServers）均应返回 [1, 3, 4]
	for round := 1; round <= 2; round++ {
		pres, err := checker.CheckLibraryPresence(ctx, sub)
		if err != nil {
			t.Fatalf("第 %d 轮 CheckLibraryPresence 失败: %v", round, err)
		}
		if !pres.LiveQueried {
			t.Fatalf("第 %d 轮期望 LiveQueried=true", round)
		}
		want := []int{1, 3, 4}
		if !reflect.DeepEqual(pres.SeasonEpisodes[1], want) {
			t.Fatalf("第 %d 轮期望合并在线实时[1]与离线快照[3,4]（排除在线已删的2）得到 %v，实际=%v", round, want, pres.SeasonEpisodes[1])
		}
	}
}
