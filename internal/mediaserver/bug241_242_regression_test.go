package mediaserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBug241_SeriesEpisodes500PropagatesError 验证 BUG-241：
// Emby/Jellyfin 在 /Shows/{id}/Episodes 返回 500 时，ListAllMediaItemsWithSeasons 与 FindMediaPresence
// 均不得静默当作空季集返回 err=nil，必须汇总返回明确错误同时保留已成功项。
func TestBug241_SeriesEpisodes500PropagatesError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "lib1", "Name": "TV", "CollectionType": "tvshows"},
				},
			})
		case "/emby/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"ItemId": "lib1", "Name": "TV", "CollectionType": "tvshows"}})
		case "/emby/Users/u1/Items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 2,
				"Items": []map[string]any{
					{
						"Id":             "s-bad",
						"Name":           "Broken Show",
						"Type":           "Series",
						"ProductionYear": 2024,
						"ProviderIds":    map[string]string{"Tmdb": "9001"},
					},
					{
						"Id":             "s-ok",
						"Name":           "Healthy Show",
						"Type":           "Series",
						"ProductionYear": 2024,
						"ProviderIds":    map[string]string{"Tmdb": "9002"},
					},
				},
			})
		case "/emby/Shows/s-bad/Episodes":
			http.Error(w, "upstream episodes error", http.StatusInternalServerError)
		case "/emby/Shows/s-ok/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"ParentIndexNumber": 1, "IndexNumber": 1},
					{"ParentIndexNumber": 1, "IndexNumber": 2},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewEmbyClient(ServerConfig{
		Name:    "emby-241",
		Type:    ServerTypeEmby,
		Host:    srv.URL,
		APIKey:  "k",
		Enabled: true,
	})

	items, err := cli.ListAllMediaItemsWithSeasons(context.Background())
	if err == nil {
		t.Fatalf("BUG-241 回归：ListAllMediaItemsWithSeasons 遇到季集接口 500 必须返回错误，实际 err=nil items=%+v", items)
	}
	if len(items) != 2 {
		t.Fatalf("应保留已成功拉取的媒体项，实际 len=%d", len(items))
	}
	foundHealthy := false
	for _, it := range items {
		if it.ItemID == "s-ok" && len(it.SeasonInfo[1]) == 2 {
			foundHealthy = true
		}
	}
	if !foundHealthy {
		t.Fatalf("正常剧集 s-ok 的季集数据应被保留，实际=%+v", items)
	}

	pres, err := cli.FindMediaPresence(context.Background(), domain.MediaTypeTV, 9001, "", "Broken Show", "2024")
	if err == nil {
		t.Fatalf("BUG-241 回归：FindMediaPresence 遇到季集接口 500 必须返回错误，实际 err=nil pres=%+v", pres)
	}
}
