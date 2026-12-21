package mediaserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestB06_PlexListAllMediaItemsPropagatesSeasonFetchError 验证 B-06（Plex）：
// 部分剧集 allLeaves 季集接口返回 500 时，ListAllMediaItemsWithSeasons 必须传播错误
// （防止空 SeasonInfo 覆写库内剧集），同时保留正常剧集的季集数据。
func TestB06_PlexListAllMediaItemsPropagatesSeasonFetchError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/library/sections":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Directory": []map[string]any{
						{"key": "2", "title": "Shows", "type": "show"},
					},
				},
			})
		case "/library/sections/2/all":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"totalSize": 2,
					"size":      2,
					"Metadata": []map[string]any{
						{"ratingKey": "show-bad", "type": "show", "title": "Broken Plex Show", "year": 2025, "Guid": []map[string]any{{"id": "tmdb://9101"}}},
						{"ratingKey": "show-ok", "type": "show", "title": "Healthy Plex Show", "year": 2025, "Guid": []map[string]any{{"id": "tmdb://9102"}}},
					},
				},
			})
		case "/library/metadata/show-bad/allLeaves":
			http.Error(w, "plex upstream 500", http.StatusInternalServerError)
		case "/library/metadata/show-ok/allLeaves":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Metadata": []map[string]any{
						{"type": "episode", "parentIndex": 1, "index": 1},
						{"type": "episode", "parentIndex": 1, "index": 2},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewPlexClient(ServerConfig{
		Name:    "plex-b06",
		Type:    ServerTypePlex,
		Host:    srv.URL,
		APIKey:  "plex-token",
		Enabled: true,
	})

	items, err := cli.ListAllMediaItemsWithSeasons(context.Background())
	if err == nil {
		t.Fatalf("B-06 回归：Plex 季集接口 500 时 ListAllMediaItemsWithSeasons 必须返回错误，实际 err=nil items=%+v", items)
	}
	if len(items) != 2 {
		t.Fatalf("应保留已成功拉取的剧集条目，实际 len=%d", len(items))
	}
	foundHealthy := false
	for _, it := range items {
		if it.ItemID == "show-ok" && len(it.SeasonInfo[1]) == 2 {
			foundHealthy = true
		}
	}
	if !foundHealthy {
		t.Fatalf("正常剧集 show-ok 的季集数据应被保留，实际=%+v", items)
	}
}

// TestB06_UgreenMediaServiceEmptyPageGuardAndSeasonError 验证 B-06（绿联 MediaService 模式）：
// 1. 分页返回空页但 TotalRecordCount > start 时，防误删守卫必须触发并返回错误（不再被前置 break 绕过）；
// 2. 剧集季集接口返回 500 时，ListAllMediaItemsWithSeasons 与 FindMediaPresence 必须传播错误。
func TestB06_UgreenMediaServiceEmptyPageGuardAndSeasonError(t *testing.T) {
	t.Run("空页防误删守卫生效", func(t *testing.T) {
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/emby/Users/AuthenticateByName":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"AccessToken": "ms-tok",
					"User":        map[string]any{"Id": "u1", "Name": "admin"},
				})
			case "/emby/Users/u1/Views":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{{"Id": "lib1", "Name": "Movies", "CollectionType": "movies"}},
				})
			case "/emby/Users/u1/Items":
				// TotalRecordCount=5 但返回空 Items，模拟异常空页
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 5,
					"Items":            []any{},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer tlsSrv.Close()

		verifyFalse := false
		cli := NewUgreenClient(ServerConfig{
			Name:      "ugreen-empty-page",
			Type:      ServerTypeUgreen,
			Host:      tlsSrv.URL,
			Username:  "admin",
			Password:  "pwd",
			Mode:      UgreenModeMediaService,
			VerifySSL: &verifyFalse,
			Enabled:   true,
		})

		_, err := cli.ListAllMediaItemsWithSeasons(context.Background())
		if err == nil || !strings.Contains(err.Error(), "分页返回空页") {
			t.Fatalf("B-06 回归：绿联分页返回空页(total>start)必须触发防误删守卫错误，实际 err=%v", err)
		}
	})

	t.Run("季集拉取失败传播错误且保留健康剧集", func(t *testing.T) {
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/emby/Users/AuthenticateByName":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"AccessToken": "ms-tok",
					"User":        map[string]any{"Id": "u1", "Name": "admin"},
				})
			case "/emby/Users/u1/Views":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{{"Id": "lib-tv", "Name": "TV", "CollectionType": "tvshows"}},
				})
			case "/emby/Users/u1/Items":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 2,
					"Items": []map[string]any{
						{"Id": "ug-bad", "Type": "Series", "Name": "Broken Ugreen Show", "ProductionYear": 2025, "ProviderIds": map[string]string{"Tmdb": "9201"}},
						{"Id": "ug-ok", "Type": "Series", "Name": "Healthy Ugreen Show", "ProductionYear": 2025, "ProviderIds": map[string]string{"Tmdb": "9202"}},
					},
				})
			case "/emby/Shows/ug-bad/Episodes":
				http.Error(w, "ugreen ms episodes error", http.StatusInternalServerError)
			case "/emby/Shows/ug-ok/Episodes":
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
		defer tlsSrv.Close()

		verifyFalse := false
		cli := NewUgreenClient(ServerConfig{
			Name:      "ugreen-ms-b06",
			Type:      ServerTypeUgreen,
			Host:      tlsSrv.URL,
			Username:  "admin",
			Password:  "pwd",
			Mode:      UgreenModeMediaService,
			VerifySSL: &verifyFalse,
			Enabled:   true,
		})

		items, err := cli.ListAllMediaItemsWithSeasons(context.Background())
		if err == nil {
			t.Fatalf("B-06 回归：绿联 MediaService 季集 500 时 ListAllMediaItemsWithSeasons 必须返回错误，实际 err=nil")
		}
		foundOK := false
		for _, it := range items {
			if it.ItemID == "ug-ok" && len(it.SeasonInfo[1]) == 2 {
				foundOK = true
			}
		}
		if !foundOK {
			t.Fatalf("健康剧集 ug-ok 季集应保留，实际=%+v", items)
		}

		if _, err := cli.FindMediaPresence(context.Background(), domain.MediaTypeTV, 9201, "", "Broken Ugreen Show", "2025"); err == nil {
			t.Fatalf("B-06 回归：绿联 MediaService FindMediaPresence 遇季集 500 必须返回错误")
		}
	})
}

// TestB06_UgreenInternalSeasonFetchErrorPropagates 验证 B-06（绿联 Internal 模式）：
// 剧集季集拉取失败时 ListAllMediaItemsWithSeasons 必须返回错误，防止拿空 SeasonInfo 覆写库内剧集。
func TestB06_UgreenInternalSeasonFetchErrorPropagates(t *testing.T) {
	priv, pubPEM := generateTestRSAKeyPair(t)
	const wantUser = "ugadmin"
	const wantPass = "UgreenPass!2026"
	const activeToken = "ug-b06-token"

	writeEncrypted := func(w http.ResponseWriter, aesKey string, payload any) {
		plain, _ := json.Marshal(payload)
		enc, err := UgreenAESGCMEncrypt(string(plain), aesKey)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"encrypt_resp_body": enc})
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ugreen/v1/verify/check":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-rsa-token", base64.StdEncoding.EncodeToString([]byte(pubPEM)))
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "msg": "ok", "data": map[string]any{}})
			return
		case "/ugreen/v1/verify/login":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"msg":  "ok",
				"data": map[string]any{
					"token_id":     activeToken,
					"static_token": "static-" + activeToken,
					"is_ugk":       false,
					"public_key":   base64.StdEncoding.EncodeToString([]byte(pubPEM)),
				},
			})
			return
		}
		aesKey := rsaDecryptLongForTest(t, priv, r.Header.Get("X-Ugreen-Security-Code"))
		plainQ, err := UgreenAESGCMDecrypt(r.URL.Query().Get("encrypt_query"), aesKey)
		if err != nil {
			http.Error(w, "bad query", http.StatusBadRequest)
			return
		}
		qVals, _ := url.ParseQuery(plainQ)

		switch r.URL.Path {
		case "/ugreen/v1/video/homepage/media_list":
			writeEncrypted(w, aesKey, map[string]any{
				"code": 200,
				"data": map[string]any{
					"media_lib_info_list": []map[string]any{
						{"media_lib_set_id": 103, "media_name": "剧集库", "video_count": 2},
					},
				},
			})
		case "/ugreen/v1/video/poster_wall/media_lib/get_folder":
			switch qVals.Get("path") {
			case "":
				writeEncrypted(w, aesKey, map[string]any{
					"code": 200,
					"data": map[string]any{
						"is_last_page": true,
						"folder_arr": []map[string]any{
							{"media_lib_set_id": 103, "path": "/vol/tv"},
						},
					},
				})
			case "/vol/tv":
				writeEncrypted(w, aesKey, map[string]any{
					"code": 200,
					"data": map[string]any{
						"is_last_page": true,
						"video_arr": []map[string]any{
							{"ug_video_info_id": 5001, "media_lib_set_id": 103, "type": 2, "name": "Bad Internal Show", "tmdb_id": 9301, "year": 2025},
							{"ug_video_info_id": 5002, "media_lib_set_id": 103, "type": 2, "name": "Good Internal Show", "tmdb_id": 9302, "year": 2025},
						},
					},
				})
			default:
				writeEncrypted(w, aesKey, map[string]any{"code": 200, "data": map[string]any{"is_last_page": true}})
			}
		case "/ugreen/v2/video/details/getTV":
			if qVals.Get("ug_video_info_id") == "5001" {
				http.Error(w, "internal detail failed", http.StatusInternalServerError)
				return
			}
			writeEncrypted(w, aesKey, map[string]any{
				"code": 200,
				"data": map[string]any{
					"season_info": []map[string]any{
						{"category_id": "cat-s1", "season_num": 1},
					},
					"tv_info": []map[string]any{
						{"category_id": "cat-s1", "episode": 1},
						{"category_id": "cat-s1", "episode": 2},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewUgreenClient(ServerConfig{
		Name:     "ugreen-internal-b06",
		Type:     ServerTypeUgreen,
		Host:     srv.URL,
		Username: wantUser,
		Password: wantPass,
		Mode:     UgreenModeInternal,
		Enabled:  true,
	})

	items, err := cli.ListAllMediaItemsWithSeasons(context.Background())
	if err == nil {
		t.Fatalf("B-06 回归：绿联 Internal 模式季集接口失败时 ListAllMediaItemsWithSeasons 必须返回错误，实际 err=nil")
	}
	foundGood := false
	for _, it := range items {
		if it.ItemID == "5002" && len(it.SeasonInfo[1]) == 2 {
			foundGood = true
		}
	}
	if !foundGood {
		t.Fatalf("健康剧集 5002 季集应保留，实际=%+v", items)
	}
}
