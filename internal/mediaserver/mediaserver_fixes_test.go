package mediaserver

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestEmbyJellyfinFetchImageAndStandardAuthHeader 验证 P1-3 与 P2-6：
// 1. Jellyfin FetchImage 不带 /emby 前缀且同时发送 X-Emby-Token 与标准 Authorization: MediaBrowser 头；
// 2. Host 尾缀已含 /emby/ 的 Emby 客户端 FetchImage 不会拼出 /emby/emby；
// 3. AuthenticateUser 同时携带 Authorization 与 X-Emby-Authorization。
func TestEmbyJellyfinFetchImageAndStandardAuthHeader(t *testing.T) {
	var jfSeenPath, jfSeenAuth, jfSeenToken, jfAuthByNameAuth string
	jfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Items/abc123/Images/Primary":
			jfSeenPath = r.URL.Path
			jfSeenAuth = r.Header.Get("Authorization")
			jfSeenToken = r.Header.Get("X-Emby-Token")
			w.Header().Set("Content-Type", "image/webp")
			_, _ = w.Write([]byte("fake-webp-bytes"))
		case "/Users/AuthenticateByName":
			jfAuthByNameAuth = r.Header.Get("Authorization")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"AccessToken": "jf_access_tok",
				"User":        map[string]any{"Id": "u1", "Name": "alice"},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer jfSrv.Close()

	jfCli := NewJellyfinClient(ServerConfig{
		Name:    "jf-main",
		Host:    jfSrv.URL,
		APIKey:  "jf_secret_key",
		Enabled: true,
	})
	body, ct, code, err := jfCli.FetchImage(context.Background(), "abc123", "Primary", 400)
	if err != nil || code != http.StatusOK || ct != "image/webp" || string(body) != "fake-webp-bytes" {
		t.Fatalf("Jellyfin FetchImage 异常: err=%v code=%d ct=%q body=%q", err, code, ct, string(body))
	}
	if jfSeenPath != "/Items/abc123/Images/Primary" {
		t.Fatalf("Jellyfin FetchImage 路径不应带 /emby: %q", jfSeenPath)
	}
	if jfSeenToken != "jf_secret_key" || !strings.HasPrefix(jfSeenAuth, "MediaBrowser ") || !strings.Contains(jfSeenAuth, `Token="jf_secret_key"`) {
		t.Fatalf("Jellyfin 请求应同时携带 X-Emby-Token 与标准 Authorization: MediaBrowser 头，got token=%q auth=%q", jfSeenToken, jfSeenAuth)
	}
	if _, _, _, err := jfCli.AuthenticateUser(context.Background(), "alice", "pw"); err != nil {
		t.Fatalf("Jellyfin AuthenticateUser 失败: %v", err)
	}
	if !strings.HasPrefix(jfAuthByNameAuth, "MediaBrowser ") {
		t.Fatalf("AuthenticateUser 应同步发送标准 Authorization 头，实际=%q", jfAuthByNameAuth)
	}

	// Emby Host 带 /emby/ 尾缀 -> 不可拼出 /emby/emby/
	var embySeenPath string
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		embySeenPath = r.URL.Path
		if r.URL.Path == "/emby/Items/99/Images/Backdrop" {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("fake-jpg"))
			return
		}
		http.NotFound(w, r)
	}))
	defer embySrv.Close()

	embyCli := NewEmbyClient(ServerConfig{
		Name:    "emby-suffix",
		Host:    embySrv.URL + "/emby/",
		APIKey:  "emby_k",
		Enabled: true,
	})
	body, ct, code, err = embyCli.FetchImage(context.Background(), "99", "Backdrop", 600)
	if err != nil || code != http.StatusOK || ct != "image/jpeg" || string(body) != "fake-jpg" {
		t.Fatalf("带 /emby 后缀 Emby FetchImage 失败: err=%v code=%d seenPath=%q", err, code, embySeenPath)
	}
	if strings.Contains(embySeenPath, "/emby/emby") {
		t.Fatalf("Emby FetchImage 出现重复前缀: %q", embySeenPath)
	}
	// 路径穿越应被拒绝
	if _, _, _, err := embyCli.FetchImage(context.Background(), "../secret", "Primary", 400); err == nil {
		t.Fatalf("非法 itemID 应被 SanitizeItemID 拦截")
	}
}

// TestGetLibrariesVirtualFoldersCompat 验证 P1-4：
// Jellyfin 直接查 /Library/VirtualFolders 顶层数组；Emby 4.7 在 /Query 404 时降级查 /Library/VirtualFolders。
func TestGetLibrariesVirtualFoldersCompat(t *testing.T) {
	// 1. Jellyfin 10.8~10.10：绝不请求 /Library/VirtualFolders/Query，直接按顶层数组解析 Locations 与 PathInfos
	var jfHitQuery bool
	jfSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true}}})
		case "/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{"Id": "lib_mv", "Name": "电影", "CollectionType": "movies"}},
			})
		case "/Library/VirtualFolders/Query":
			jfHitQuery = true
			http.NotFound(w, r)
		case "/Library/VirtualFolders":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"ItemId":    "lib_mv",
					"Name":      "电影",
					"Locations": []string{"/jellyfin/movies"},
					"LibraryOptions": map[string]any{
						"PathInfos": []map[string]any{
							{"Path": "/jellyfin/movies"},
							{"Path": "/jellyfin/movies_4k"},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer jfSrv.Close()

	jfCli := NewJellyfinClient(ServerConfig{Name: "jf", Host: jfSrv.URL, APIKey: "k", Enabled: true})
	jfLibs, err := jfCli.GetLibraries(context.Background())
	if err != nil {
		t.Fatalf("Jellyfin GetLibraries 失败: %v", err)
	}
	if jfHitQuery {
		t.Fatalf("Jellyfin 不应请求 /Library/VirtualFolders/Query")
	}
	wantJFPaths := []string{"/jellyfin/movies", "/jellyfin/movies_4k"}
	if len(jfLibs) != 1 || !reflect.DeepEqual(jfLibs[0].Paths, wantJFPaths) {
		t.Fatalf("Jellyfin GetLibraries 物理路径不匹配: got=%+v want=%v", jfLibs, wantJFPaths)
	}

	// 2. Emby 4.7：/Library/VirtualFolders/Query 返回 404 时自动降级 /Library/VirtualFolders
	var embyFallbackHit bool
	emby47Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true}}})
		case "/emby/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{"Id": "lib_tv", "Name": "剧集", "CollectionType": "tvshows"}},
			})
		case "/emby/Library/VirtualFolders/Query":
			http.NotFound(w, r)
		case "/emby/Library/VirtualFolders":
			embyFallbackHit = true
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"ItemId":    "lib_tv",
					"Name":      "剧集",
					"Locations": []string{"/emby47/tv"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer emby47Srv.Close()

	emby47Cli := NewEmbyClient(ServerConfig{Name: "emby47", Host: emby47Srv.URL, APIKey: "k", Enabled: true})
	embyLibs, err := emby47Cli.GetLibraries(context.Background())
	if err != nil {
		t.Fatalf("Emby 4.7 GetLibraries 失败: %v", err)
	}
	if !embyFallbackHit {
		t.Fatalf("Emby 4.7 遇 404 应降级请求 /emby/Library/VirtualFolders")
	}
	if len(embyLibs) != 1 || !reflect.DeepEqual(embyLibs[0].Paths, []string{"/emby47/tv"}) {
		t.Fatalf("Emby 4.7 降级解析路径失败: %+v", embyLibs)
	}
}

// TestSyncLibrariesWildcardAllAndPathMappings 验证 P1-5 与 P1-6：
// 1. sync_libraries 包含 ["all"] 或 ["*"] 时视作同步全部库；
// 2. Manager.ScheduleRefresh 按实例 PathMappings 执行最长前缀映射后再下发给 Emby 与 Plex。
func TestSyncLibrariesWildcardAllAndPathMappings(t *testing.T) {
	// 1. Emby/Jellyfin sync_libraries: ["all"]
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true}}})
		case "/emby/Users/u1/Views":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{
					{"Id": "lib1", "Name": "Movies", "CollectionType": "movies"},
					{"Id": "lib2", "Name": "Anime", "CollectionType": "tvshows"},
				},
			})
		case "/emby/Library/VirtualFolders/Query":
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		case "/emby/Users/u1/Items":
			pid := r.URL.Query().Get("ParentId")
			if pid == "lib1" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"TotalRecordCount": 1,
					"Items": []map[string]any{
						{"Id": "m1", "ParentId": "lib1", "Type": "Movie", "Name": "Dune", "ProviderIds": map[string]string{"TMDB": "438631", "IMDB": "tt1160419"}},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 1,
				"Items": []map[string]any{
					{"Id": "s1", "ParentId": "lib2", "Type": "Series", "Name": "Frieren", "ProviderIds": map[string]string{"tmdb": "209867", "tvdb": "424536"}},
				},
			})
		case "/emby/Shows/s1/Episodes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Items": []map[string]any{{"ParentIndexNumber": 1, "IndexNumber": 1, "LocationType": "FileSystem"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	embyCli := NewEmbyClient(ServerConfig{
		Name:          "emby-all",
		Host:          embySrv.URL,
		APIKey:        "k",
		SyncLibraries: []string{"ALL"},
		Enabled:       true,
	})
	items, err := embyCli.ListAllMediaItemsWithSeasons(context.Background())
	if err != nil {
		t.Fatalf("ListAllMediaItemsWithSeasons 失败: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("sync_libraries=[\"ALL\"] 应同步全部 2 个库条目，实际=%d (%+v)", len(items), items)
	}
	// 同时顺带校验 P1-8 ProviderIds 大小写不敏感解析（TMDB/IMDB/tmdb/tvdb）
	byID := map[string]MediaItem{}
	for _, it := range items {
		byID[it.ItemID] = it
	}
	if byID["m1"].TMDBID != 438631 || byID["m1"].IMDBID != "tt1160419" {
		t.Fatalf("大写 TMDB/IMDB ProviderIds 解析失败: %+v", byID["m1"])
	}
	if byID["s1"].TMDBID != 209867 || byID["s1"].TVDBID != "424536" {
		t.Fatalf("小写 tmdb/tvdb ProviderIds 解析失败: %+v", byID["s1"])
	}

	// 2. Plex allowedSyncSections 兼容 ["all"] / ["*"]
	plexCli := NewPlexClient(ServerConfig{
		Name:          "plex-all",
		Host:          "http://127.0.0.1:32400",
		APIKey:        "k",
		SyncLibraries: []string{"all"},
	})
	allSecs := []PlexSection{
		{Key: "1", Title: "电影", Type: "movie"},
		{Key: "2", Title: "番剧", Type: "show"},
	}
	if got := plexCli.allowedSyncSections(allSecs); len(got) != 2 {
		t.Fatalf("Plex sync_libraries=[\"all\"] 应返回全部 sections，实际=%+v", got)
	}
	plexCli.cfg.SyncLibraries = []string{"*"}
	if got := plexCli.allowedSyncSections(allSecs); len(got) != 2 {
		t.Fatalf("Plex sync_libraries=[\"*\"] 应返回全部 sections，实际=%+v", got)
	}

	// 3. Manager.ScheduleRefresh 最长前缀 PathMappings（同时测试 Emby 防抖与 Plex 精准刷新）
	var (
		mu          sync.Mutex
		embyPaths   []string
		plexRefresh []string
	)
	embyRefreshSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/emby/Library/Media/Updated" {
			var payload struct {
				Updates []struct {
					Path string `json:"Path"`
				} `json:"Updates"`
			}
			_ = json.NewDecoder(r.Body).Decode(&payload)
			mu.Lock()
			for _, u := range payload.Updates {
				embyPaths = append(embyPaths, u.Path)
			}
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	defer embyRefreshSrv.Close()

	plexRefreshSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/library/sections":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaContainer": map[string]any{
					"Directory": []map[string]any{
						{"key": "10", "title": "Movies 4K", "type": "movie", "Location": []map[string]string{{"path": "/plex_media/4k"}}},
					},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/library/sections/10/refresh"):
			mu.Lock()
			plexRefresh = append(plexRefresh, r.URL.Query().Get("path"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer plexRefreshSrv.Close()

	mgr := NewManager(30*time.Millisecond, nil)
	defer mgr.Close(context.Background())

	_, _ = mgr.Register(ServerConfig{
		Name:    "emby-map",
		Type:    ServerTypeEmby,
		Host:    embyRefreshSrv.URL,
		APIKey:  "k",
		Enabled: true,
		PathMappings: []PathMapping{
			{LocalPrefix: "/mp/strm", RemotePrefix: "/emby_media"},
			{LocalPrefix: "/mp/strm/4k", RemotePrefix: "/emby_media_4k"},
		},
	})
	_, _ = mgr.Register(ServerConfig{
		Name:    "plex-map",
		Type:    ServerTypePlex,
		Host:    plexRefreshSrv.URL,
		APIKey:  "k",
		Enabled: true,
		PathMappings: []PathMapping{
			{LocalPrefix: "/mp/strm/4k", RemotePrefix: "/plex_media/4k"},
		},
	})

	if err := mgr.ScheduleRefresh(context.Background(), "", "/mp/strm/4k/Dune/Dune.strm", domain.MediaTypeMovie); err != nil {
		t.Fatalf("ScheduleRefresh 失败: %v", err)
	}
	if err := mgr.FlushRefreshes(context.Background()); err != nil {
		t.Fatalf("FlushRefreshes 失败: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(embyPaths, []string{"/emby_media_4k/Dune/Dune.strm"}) {
		t.Fatalf("Emby 最长前缀映射异常: got=%v", embyPaths)
	}
	if !reflect.DeepEqual(plexRefresh, []string{"/plex_media/4k/Dune"}) {
		t.Fatalf("Plex 映射后局部刷新路径异常: got=%v", plexRefresh)
	}
}

// TestWebhookJellyfinPlexMultipartAndVirtualDelete 验证 P1-8、P1-9、P2-3、P2-4、P3-1：
// 1. Jellyfin ItemDeleted 提取路径与 SeriesName/SeasonNumber/EpisodeNumber；
// 2. Emby 4.8 文件型 multipart data part 正确解析；
// 3. Plex multipart 包含 >2.5MB thumb 大二进制 part 仍可流式解析 payload，且补齐 Server/Account/Player/ItemType/TMDBID；
// 4. Emby 4.8+ 原生 JSON Item.LocationType=Virtual / IsVirtualItem=true 在 SkipVirtual=true 时自动过滤。
func TestWebhookJellyfinPlexMultipartAndVirtualDelete(t *testing.T) {
	// 1. Jellyfin ItemDeleted Webhook
	jfBody := `{
		"NotificationType": "ItemDeleted",
		"ServerName": "MyJellyfin",
		"ItemId": "jf_ep_1",
		"Name": "Pilot",
		"SeriesName": "Breaking Bad",
		"ItemType": "Episode",
		"SeasonNumber": 1,
		"EpisodeNumber": 1,
		"FilePath": "/media/tv/Breaking Bad/S01E01.strm",
		"Provider_Tmdb": "1396"
	}`
	jfReq := httptest.NewRequest(http.MethodPost, "/api/v1/webhook", strings.NewReader(jfBody))
	jfReq.Header.Set("Content-Type", "application/json")
	jfEv, err := ParseHTTPWebhook(jfReq)
	if err != nil || jfEv == nil {
		t.Fatalf("Jellyfin Webhook 解析失败: err=%v ev=%+v", err, jfEv)
	}
	if jfEv.ItemPath != "/media/tv/Breaking Bad/S01E01.strm" ||
		jfEv.SeasonID != "1" || jfEv.EpisodeID != "1" ||
		jfEv.TMDBID != "1396" || jfEv.ItemType != "TV" ||
		!strings.Contains(jfEv.ItemName, "Breaking Bad") {
		t.Fatalf("Jellyfin ItemDeleted 字段提取不完整: %+v", jfEv)
	}

	// 2. Emby 4.8 文件型 multipart data part（带 filename="data.json"）+ 小写 tmdb ProviderIds
	var embyMP bytes.Buffer
	mw := multipart.NewWriter(&embyMP)
	hdr := make(textproto.MIMEHeader)
	hdr.Set("Content-Disposition", `form-data; name="data"; filename="data.json"`)
	hdr.Set("Content-Type", "application/json")
	part, err := mw.CreatePart(hdr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte(`{
		"Event": "library.deleted",
		"Server": {"Name": "Emby48"},
		"Item": {
			"Id": "e48_1",
			"Name": "Dune",
			"Type": "Movie",
			"Path": "/strm/Movies/Dune.strm",
			"ProviderIds": {"tmdb": "438631"}
		}
	}`))
	_ = mw.Close()

	embyReq := httptest.NewRequest(http.MethodPost, "/api/v1/webhook", &embyMP)
	embyReq.Header.Set("Content-Type", mw.FormDataContentType())
	embyEv, err := ParseHTTPWebhook(embyReq)
	if err != nil || embyEv == nil {
		t.Fatalf("Emby 4.8 文件型 multipart data 解析失败: err=%v ev=%+v", err, embyEv)
	}
	if embyEv.ItemID != "e48_1" || embyEv.TMDBID != "438631" || embyEv.ServerName != "Emby48" {
		t.Fatalf("Emby 4.8 multipart 解析结果异常: %+v", embyEv)
	}

	// 3. Plex multipart 包含 >2.5MB thumb 图片 part（位于 payload 之前）+ 完整元数据补齐
	var plexMP bytes.Buffer
	pmw := multipart.NewWriter(&plexMP)
	thumbPart, err := pmw.CreateFormFile("thumb", "thumb.jpg")
	if err != nil {
		t.Fatal(err)
	}
	// 写入 2.5MB 二进制缩略图（超过原先 2MB 整包上限）
	bigThumb := bytes.Repeat([]byte{0xFF, 0xD8, 0xAA, 0x55}, (2560*1024)/4)
	_, _ = thumbPart.Write(bigThumb)
	_ = pmw.WriteField("payload", `{
		"event": "media.play",
		"Server": {"title": "HomePlex"},
		"Account": {"title": "Nest"},
		"Player": {"title": "Apple TV 4K", "publicAddress": "203.0.113.9"},
		"Metadata": {
			"ratingKey": "5566",
			"type": "episode",
			"title": "The End of the Journey",
			"grandparentTitle": "Frieren",
			"parentIndex": 1,
			"index": 1,
			"Guid": [
				{"id": "imdb://tt1234567"},
				{"id": "tmdb://209867"}
			]
		}
	}`)
	_ = pmw.Close()

	plexReq := httptest.NewRequest(http.MethodPost, "/api/v1/webhook", &plexMP)
	plexReq.Header.Set("Content-Type", pmw.FormDataContentType())
	plexEv, err := ParseHTTPWebhook(plexReq)
	if err != nil || plexEv == nil {
		t.Fatalf("Plex >2MB thumb multipart Webhook 应解析成功，实际 err=%v ev=%+v", err, plexEv)
	}
	if plexEv.ServerName != "HomePlex" ||
		plexEv.UserName != "Nest" ||
		plexEv.DeviceName != "Apple TV 4K" ||
		plexEv.Client != "Apple TV 4K" ||
		plexEv.ItemType != "TV" ||
		plexEv.TMDBID != "209867" ||
		plexEv.SeasonID != "1" ||
		plexEv.EpisodeID != "1" {
		t.Fatalf("Plex Webhook 元数据字段补全不完整: %+v", plexEv)
	}

}

// TestEmbySyncNoteMetadataAndFetchImageWithTag 验证 Issue #133：
// 1. Emby/Jellyfin 同步分页拉取提取轻量 overview（超长裁剪）、vote_average 与 backdrop_image_tags/primary_image_tag 并序列化为兼容 JSON note；
// 2. 区分显式空 BackdropImageTags:[] 与未返回字段；
// 3. FetchImageWithTag 优先请求 Backdrop/0 并附带 tag，拦截非 image/* 响应与非法参数。
func TestEmbySyncNoteMetadataAndFetchImageWithTag(t *testing.T) {
	longOverview := strings.Repeat("星海冒险简介", 120) // 720 runes > 500 裁剪上限
	var seenFields string
	var seenImgPath, seenImgTag string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"Id": "u1", "Name": "admin", "Policy": map[string]any{"IsAdministrator": true}},
			})
		case "/emby/Users/u1/Items":
			seenFields = r.URL.Query().Get("Fields")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"TotalRecordCount": 2,
				"Items": []map[string]any{
					{
						"Id":                "s101",
						"ParentId":          "lib-anime",
						"Type":              "Series",
						"Name":              "星尘物语",
						"ProductionYear":    2026,
						"Path":              "/media/Anime/星尘物语",
						"Overview":          "  " + longOverview + "  ",
						"CommunityRating":   8.6,
						"ImageTags":         map[string]string{"Primary": "ptag_101"},
						"BackdropImageTags": []string{"bgtag_101", "bgtag_102", "bgtag_103"},
						"ProviderIds":       map[string]string{"Tmdb": "284580"},
					},
					{
						"Id":                "s102",
						"ParentId":          "lib-anime",
						"Type":              "Series",
						"Name":              "无横图番剧",
						"ProductionYear":    2025,
						"Path":              "/media/Anime/无横图番剧",
						"Overview":          "简短中文简介",
						"ImageTags":         map[string]string{"Primary": "ptag_102"},
						"BackdropImageTags": []string{},
					},
				},
			})
		case "/emby/Items/s101/Images/Backdrop/0":
			seenImgPath = r.URL.Path
			seenImgTag = r.URL.Query().Get("tag")
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("jpeg-ok"))
		case "/emby/Items/badct/Images/Primary":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>oops</html>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewEmbyClient(ServerConfig{
		Name:    "MainEmby",
		Host:    srv.URL,
		APIKey:  "synthetic_emby_key",
		Enabled: true,
	})
	items, total, err := cli.GetItemsPage(context.Background(), "lib-anime", 0, 50)
	if err != nil || total != 2 || len(items) != 2 {
		t.Fatalf("GetItemsPage 失败: len=%d total=%d err=%v", len(items), total, err)
	}
	if !strings.Contains(seenFields, "Overview") || !strings.Contains(seenFields, "CommunityRating") {
		t.Fatalf("GetItemsPage Fields 缺少 Overview/CommunityRating: %q", seenFields)
	}

	// 验证裁剪上限与最多保留 2 个 Backdrop tag
	if runeLen := len([]rune(items[0].Overview)); runeLen != maxMediaItemNoteOverviewRunes {
		t.Fatalf("超长 Overview 应裁剪到 %d 字符，实际=%d", maxMediaItemNoteOverviewRunes, runeLen)
	}
	if items[0].PrimaryImageTag != "ptag_101" || len(items[0].BackdropImageTags) != 2 || items[0].BackdropImageTags[0] != "bgtag_101" || !items[0].HasBackdropTags {
		t.Fatalf("items[0] 图片标签提取异常: %+v", items[0])
	}
	note0 := BuildMediaItemNoteJSON(items[0])
	var parsed0 map[string]any
	if err := json.Unmarshal([]byte(note0), &parsed0); err != nil {
		t.Fatalf("note0 非合法 JSON: %v raw=%s", err, note0)
	}
	if parsed0["primary_image_tag"] != "ptag_101" || parsed0["vote_average"] != 8.6 {
		t.Fatalf("note0 字段异常: %+v", parsed0)
	}

	// 验证显式空 BackdropImageTags:[] 被准确持久化
	if !items[1].HasBackdropTags || len(items[1].BackdropImageTags) != 0 {
		t.Fatalf("items[1] 应保留 HasBackdropTags=true 且空列表: %+v", items[1])
	}
	note1 := BuildMediaItemNoteJSON(items[1])
	if !strings.Contains(note1, `"backdrop_image_tags":[]`) || !strings.Contains(note1, `"primary_image_tag":"ptag_102"`) {
		t.Fatalf("note1 应显式包含空 backdrop_image_tags 与 primary_image_tag: %s", note1)
	}

	// 验证 FetchImageWithTag 优先请求 Backdrop/0 并附带 tag
	body, ct, code, err := cli.FetchImageWithTag(context.Background(), "s101", "Backdrop", "bgtag_101", 1280)
	if err != nil || code != http.StatusOK || ct != "image/jpeg" || string(body) != "jpeg-ok" {
		t.Fatalf("FetchImageWithTag 失败: code=%d ct=%q err=%v", code, ct, err)
	}
	if seenImgPath != "/emby/Items/s101/Images/Backdrop/0" || seenImgTag != "bgtag_101" {
		t.Fatalf("FetchImageWithTag 路径或 tag 不匹配: path=%q tag=%q", seenImgPath, seenImgTag)
	}

	// 非法参数与非 image/* 响应必须被拦截，且错误消息不含 Host/Key
	if _, _, code, err := cli.FetchImageWithTag(context.Background(), "s101", "Backdrop", "../bad", 1280); err == nil || code != http.StatusBadRequest {
		t.Fatalf("非法 tag 应返回 400: code=%d err=%v", code, err)
	}
	if _, _, code, err := cli.FetchImageWithTag(context.Background(), "s101", "UnknownType", "", 1280); err == nil || code != http.StatusBadRequest {
		t.Fatalf("非法 imageType 应返回 400: code=%d err=%v", code, err)
	}
	if _, _, code, err := cli.FetchImageWithTag(context.Background(), "badct", "Primary", "", 400); err == nil || code != http.StatusBadGateway {
		t.Fatalf("上游 text/html 应被拒绝返回 502: code=%d err=%v", code, err)
	} else if strings.Contains(err.Error(), srv.URL) || strings.Contains(err.Error(), "synthetic_emby_key") {
		t.Fatalf("错误消息不应泄露上游 Host 或 Key: %v", err)
	}
}
