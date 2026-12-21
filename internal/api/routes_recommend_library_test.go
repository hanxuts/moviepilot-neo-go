package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
)

type libraryRecommendTestEnv struct {
	ctx     context.Context
	db      *db.DB
	srv     *Server
	handler http.Handler
	token   string
}

func newLibraryRecommendTestEnv(t *testing.T) *libraryRecommendTestEnv {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	boot := &config.BootstrapConfig{
		ConfigDir:                        tmp,
		LogDir:                           filepath.Join(tmp, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmp, "library_recommend.db"),
		SecretKey:                        "lib_recommend_test_secret_key_001",
		ResourceSecretKey:                "lib_recommend_res_secret_key_001",
		APIToken:                         "lib_recommend_api_token_001",
		Superuser:                        "admin",
		SuperuserPassword:                "TestPass@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("new log manager: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("ensure default admin: %v", err)
	}

	srv := NewServer(Dependencies{
		Config: cfgMgr,
		DB:     database,
		Logs:   logMgr,
		Auth:   authSvc,
	})
	handler := srv.Handler()

	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "TestPass@2026!")
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/login/access-token", strings.NewReader(form.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRW := httptest.NewRecorder()
	handler.ServeHTTP(loginRW, loginReq)
	if loginRW.Code != http.StatusOK {
		t.Fatalf("login failed: code=%d body=%s", loginRW.Code, loginRW.Body.String())
	}
	var loginResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(loginRW.Body.Bytes(), &loginResp); err != nil || loginResp.AccessToken == "" {
		t.Fatalf("parse login token failed: %v body=%s", err, loginRW.Body.String())
	}
	return &libraryRecommendTestEnv{
		ctx:     ctx,
		db:      database,
		srv:     srv,
		handler: handler,
		token:   loginResp.AccessToken,
	}
}

func (e *libraryRecommendTestEnv) doGET(target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req.Header.Set("Authorization", "Bearer "+e.token)
	rw := httptest.NewRecorder()
	e.handler.ServeHTTP(rw, req)
	return rw
}

func TestRecommendLibrarySourcesWhitelistAndNoPathLeak(t *testing.T) {
	env := newLibraryRecommendTestEnv(t)

	// 1. 未配置 Directories 时返回空数组
	emptyRec := env.doGET("/api/v1/recommend/library/sources")
	if emptyRec.Code != http.StatusOK {
		t.Fatalf("empty sources status=%d body=%s", emptyRec.Code, emptyRec.Body.String())
	}
	var emptySources []LibraryRecommendSource
	if err := json.Unmarshal(emptyRec.Body.Bytes(), &emptySources); err != nil {
		t.Fatalf("unmarshal empty sources: %v", err)
	}
	if len(emptySources) != 0 {
		t.Fatalf("expected 0 sources when Directories empty, got %d", len(emptySources))
	}

	// 2. 配置多种目录（含重复路径、停用目录、空 library_path、云盘存储）
	if err := env.db.SetConfig(env.ctx, "Directories", []map[string]any{
		{
			"name":            "AnimeLib",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/srv/media/AnimeLib",
			"media_type":      "电视剧",
		},
		{
			"name":            "MovieLib",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/srv/media/MovieLib/",
			"media_type":      "电影",
		},
		{
			"name":            "AnimeLibDup",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/srv/media/AnimeLib/", // 重复物理路径应去重
			"media_type":      "电视剧",
		},
		{
			"name":            "CloudDramaLib",
			"storage":         "u115",
			"library_storage": "", // 应继承 storage=u115
			"library_path":    "/cloud/DramaLib",
			"media_type":      "电视剧",
		},
		{
			"name":            "DisabledLib",
			"enabled":         false,
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/srv/media/DisabledLib",
		},
		{
			"name":          "DownloadOnly",
			"storage":       "local",
			"download_path": "/srv/downloads/temp",
			"library_path":  "",
		},
	}); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	rec := env.doGET("/api/v1/recommend/library/sources")
	if rec.Code != http.StatusOK {
		t.Fatalf("sources status=%d body=%s", rec.Code, rec.Body.String())
	}
	rawBody := rec.Body.String()
	// 严禁在响应中泄露底层物理路径
	for _, forbidden := range []string{"/srv/media", "/cloud/DramaLib", "library_path", "DisabledLib", "DownloadOnly"} {
		if strings.Contains(rawBody, forbidden) {
			t.Fatalf("sources response leaked forbidden substring %q: %s", forbidden, rawBody)
		}
	}

	var sources []LibraryRecommendSource
	if err := json.Unmarshal(rec.Body.Bytes(), &sources); err != nil {
		t.Fatalf("unmarshal sources: %v", err)
	}
	if len(sources) != 3 {
		t.Fatalf("expected 3 deduplicated active sources, got %d: %+v", len(sources), sources)
	}
	if sources[0].Name != "AnimeLib" || sources[0].Storage != "local" || sources[0].MediaType != "电视剧" {
		t.Fatalf("unexpected source[0]: %+v", sources[0])
	}
	if sources[1].Name != "MovieLib" || sources[1].Storage != "local" || sources[1].MediaType != "电影" {
		t.Fatalf("unexpected source[1]: %+v", sources[1])
	}
	if sources[2].Name != "CloudDramaLib" || sources[2].Storage != "u115" {
		t.Fatalf("unexpected source[2]: %+v", sources[2])
	}
	for _, src := range sources {
		if !strings.HasPrefix(src.ID, "lib-") {
			t.Fatalf("expected opaque safe source ID with lib- prefix, got %q", src.ID)
		}
	}
}

func TestRecommendLibraryAggregationDedupFilterOrderAndSecurity(t *testing.T) {
	env := newLibraryRecommendTestEnv(t)

	// 配置含父子目录关系的白名单目录（验证最长前缀优先），以及云盘媒体库
	if err := env.db.SetConfig(env.ctx, "Directories", []map[string]any{
		{
			"name":            "RootMediaLib",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/srv/media",
		},
		{
			"name":            "AnimeLib",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/srv/media/AnimeLib",
			"media_type":      "电视剧",
		},
		{
			"name":            "MovieLib",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/srv/media/MovieLib",
			"media_type":      "电影",
		},
		{
			"name":            "CloudDramaLib",
			"storage":         "u115",
			"library_storage": "u115",
			"library_path":    "/cloud/DramaLib",
			"media_type":      "电视剧",
		},
	}); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	// 插入 12 集同一番剧（应去重为 1 条并保留最新入库时间与海报）
	for ep := 1; ep <= 12; ep++ {
		img := ""
		if ep == 3 {
			img = "/anime_frieren_poster.jpg"
		}
		_, err := env.db.Exec(env.ctx, `
			INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, seasons, episodes, image, status, date)
			VALUES (?, 'local', ?, 'local', '电视剧', '星辰旅人', '2025', 200101, 'S01', ?, ?, ?, ?)
		`,
			fmt.Sprintf("/srv/dl/ep%02d.mkv", ep),
			fmt.Sprintf("/srv/media/AnimeLib/星辰旅人/S01E%02d.mkv", ep),
			fmt.Sprintf("E%02d", ep),
			img,
			true,
			fmt.Sprintf("2026-12-10 10:%02d:00", ep),
		)
		if err != nil {
			t.Fatalf("insert anime ep %d: %v", ep, err)
		}
	}

	// 插入无海报、无 TMDBID 的纯本地电影（缺海报绝不能被丢弃）
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES ('/srv/dl/indie.mkv', 'local', '/srv/media/MovieLib/独立短片 (2024)/indie.mkv', 'local', '电影', '独立短片', '2024', 0, '', ?, '2026-12-12 08:00:00')
	`, true); err != nil {
		t.Fatalf("insert no-poster movie: %v", err)
	}

	// 插入失败记录（status=false，必须忽略）
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES ('/srv/dl/fail.mkv', 'local', '/srv/media/MovieLib/失败影片/fail.mkv', 'local', '电影', '失败影片', '2024', 999999, '/fail.jpg', ?, '2026-12-18 09:00:00')
	`, false); err != nil {
		t.Fatalf("insert failed transfer: %v", err)
	}

	// 插入 115 云盘剧集记录（零扫盘兼容云盘存储）
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES ('/cloud/dl/drama.mkv', 'u115', '/cloud/DramaLib/山海行/S01E01.mkv', 'u115', '电视剧', '山海行', '2026', 300202, 'https://image.tmdb.org/t/p/w500/shanhai.jpg', ?, '2026-12-14 12:00:00')
	`, true); err != nil {
		t.Fatalf("insert cloud drama: %v", err)
	}

	// 插入不在任何白名单目录下的越界记录（应被过滤）
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES ('/srv/dl/secret.mkv', 'local', '/var/private/SecretFilm/a.mkv', 'local', '电影', '私密越界片', '2025', 888888, '/sec.jpg', ?, '2026-12-18 12:00:00')
	`, true); err != nil {
		t.Fatalf("insert outside transfer: %v", err)
	}

	// 插入 mediaserveritem：
	// 1) 同作品「星辰旅人」补充 mediaserver_item_id 与 HTML 简介（需经过清洗）
	// 2) 存量未走本机整理的电影「旧日重现」（通过路径归属 MovieLib）
	// 3) 存量仅按 library 名称归属的番剧「异界手札」（Docker 路径不同但 library == AnimeLib）
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO mediaserveritem (server, library, item_id, item_type, title, original_title, year, tmdbid, path, note, lst_mod_date)
		VALUES
		('MockEmby', 'AnimeLib', 'ms-anime-1', '电视剧', '星辰旅人', 'Star Traveler', '2025', 200101, '/srv/media/AnimeLib/星辰旅人', '{"overview":"<p>穿越星海的<b>奇幻</b>旅程</p>","backdrop_path":"/star_bg.jpg","vote_average":8.7}', '2026-12-15 11:00:00'),
		('MockEmby', 'MovieLib', 'ms-movie-2', '电影', '旧日重现', 'Old Days', '2023', 400303, '/srv/media/MovieLib/旧日重现 (2023)', '{"poster_path":"/old_days.jpg"}', '2026-12-11 09:00:00'),
		('MockEmby', 'AnimeLib', 'ms-anime-3', '电视剧', '异界手札', 'Otherworld Notes', '2026', 500404, '/container_mount/anime/异界手札', '{}', '2026-12-13 15:00:00'),
		('MockEmby', 'UnlistedLib', 'ms-skip-4', '电影', '未授权库影片', '', '2024', 600505, '/other/unlisted/film', '{}', '2026-12-18 15:00:00')
	`); err != nil {
		t.Fatalf("insert mediaserveritem: %v", err)
	}

	// Case 1: 全部库最近入库排序（验证联合聚合 + 12 集作品级去重 + HTML 清洗 + 缺海报保留 + 零物理路径泄露）
	allRec := env.doGET("/api/v1/recommend/library?order=recent&count=20")
	if allRec.Code != http.StatusOK {
		t.Fatalf("recommend library all status=%d body=%s", allRec.Code, allRec.Body.String())
	}
	allRaw := allRec.Body.String()
	for _, forbidden := range []string{"/srv/media", "/cloud/DramaLib", "/var/private", "/container_mount", "失败影片", "私密越界片", "未授权库影片"} {
		if strings.Contains(allRaw, forbidden) {
			t.Fatalf("recommend library response leaked or included forbidden data %q: %s", forbidden, allRaw)
		}
	}

	var allItems []LibraryRecommendItem
	if err := json.Unmarshal(allRec.Body.Bytes(), &allItems); err != nil {
		t.Fatalf("unmarshal all items: %v", err)
	}
	// 期望共 5 部去重后作品，按 added_at 降序：星辰旅人(12-15) > 山海行(12-14) > 异界手札(12-13) > 独立短片(12-12) > 旧日重现(12-11)
	wantTitles := []string{"星辰旅人", "山海行", "异界手札", "独立短片", "旧日重现"}
	if len(allItems) != len(wantTitles) {
		t.Fatalf("expected %d deduplicated items, got %d: %+v", len(wantTitles), len(allItems), allItems)
	}
	for i, want := range wantTitles {
		if allItems[i].Title != want {
			t.Fatalf("item[%d].Title=%q want %q (all=%+v)", i, allItems[i].Title, want, allItems)
		}
		if !allItems[i].FromLibrary {
			t.Fatalf("item[%d] missing from_library=true", i)
		}
	}

	// 验证作品级合并字段完整且 HTML 简介已清洗
	star := allItems[0]
	if star.TMDBID != 200101 || star.PosterPath != "/anime_frieren_poster.jpg" || star.BackdropPath != "/star_bg.jpg" ||
		star.MediaServerItemID != "ms-anime-1" || star.LibraryName != "AnimeLib" || star.LibraryStorage != "local" {
		t.Fatalf("merged anime item unexpected: %+v", star)
	}
	if strings.Contains(star.Overview, "<p>") || strings.Contains(star.Overview, "<b>") || !strings.Contains(star.Overview, "穿越星海的奇幻旅程") {
		t.Fatalf("overview not sanitized cleanly: %q", star.Overview)
	}

	// 验证缺海报且无 TMDBID 条目被完整保留
	indie := allItems[3]
	if indie.TMDBID != 0 || indie.PosterPath != "" || indie.LibraryName != "MovieLib" {
		t.Fatalf("no-poster indie movie unexpected: %+v", indie)
	}

	// Case 2: 按指定库名过滤 & 最长前缀隔离（查 RootMediaLib 不应串出 AnimeLib/MovieLib 的条目）
	rootRec := env.doGET("/api/v1/recommend/library?library=RootMediaLib")
	if rootRec.Code != http.StatusOK {
		t.Fatalf("RootMediaLib status=%d", rootRec.Code)
	}
	var rootItems []LibraryRecommendItem
	if err := json.Unmarshal(rootRec.Body.Bytes(), &rootItems); err != nil {
		t.Fatalf("unmarshal RootMediaLib: %v", err)
	}
	if len(rootItems) != 0 {
		t.Fatalf("longest-prefix isolation failed: RootMediaLib should have 0 items, got %+v", rootItems)
	}

	animeRec := env.doGET("/api/v1/recommend/library?library=AnimeLib&order=added")
	if animeRec.Code != http.StatusOK {
		t.Fatalf("AnimeLib status=%d", animeRec.Code)
	}
	var animeItems []LibraryRecommendItem
	if err := json.Unmarshal(animeRec.Body.Bytes(), &animeItems); err != nil {
		t.Fatalf("unmarshal AnimeLib: %v", err)
	}
	if len(animeItems) != 2 || animeItems[0].Title != "星辰旅人" || animeItems[1].Title != "异界手札" {
		t.Fatalf("AnimeLib items unexpected: %+v", animeItems)
	}

	// Case 3: 分页与多库逗号分隔筛选
	pageRec := env.doGET("/api/v1/recommend/library?library=AnimeLib,CloudDramaLib&order=recent&page=2&count=2")
	if pageRec.Code != http.StatusOK {
		t.Fatalf("paged multi-library status=%d", pageRec.Code)
	}
	var pageItems []LibraryRecommendItem
	if err := json.Unmarshal(pageRec.Body.Bytes(), &pageItems); err != nil {
		t.Fatalf("unmarshal paged items: %v", err)
	}
	if len(pageItems) != 1 || pageItems[0].Title != "异界手札" {
		t.Fatalf("paged page=2 count=2 unexpected: %+v", pageItems)
	}

	// Case 4: 随机漫游 order=random（不破坏原缓存池顺序）
	randRec := env.doGET("/api/v1/recommend/library?order=random&count=3")
	if randRec.Code != http.StatusOK {
		t.Fatalf("random status=%d body=%s", randRec.Code, randRec.Body.String())
	}
	var randItems []LibraryRecommendItem
	if err := json.Unmarshal(randRec.Body.Bytes(), &randItems); err != nil {
		t.Fatalf("unmarshal random items: %v", err)
	}
	if len(randItems) != 3 {
		t.Fatalf("expected 3 random items, got %d", len(randItems))
	}
	// 再次请求 order=recent 确认缓存未被 random 洗牌污染
	recentAgain := env.doGET("/api/v1/recommend/library?order=recent&count=5")
	var recentAgainItems []LibraryRecommendItem
	_ = json.Unmarshal(recentAgain.Body.Bytes(), &recentAgainItems)
	if len(recentAgainItems) != 5 || recentAgainItems[0].Title != "星辰旅人" || recentAgainItems[4].Title != "旧日重现" {
		t.Fatalf("random shuffle mutated cached pool order: %+v", recentAgainItems)
	}

	// Case 5: path 参数严格白名单放行与越权/穿越 400 硬拦截
	okPathRec := env.doGET("/api/v1/recommend/library?path=" + url.QueryEscape("/srv/media/MovieLib"))
	if okPathRec.Code != http.StatusOK {
		t.Fatalf("whitelisted path should succeed, got %d body=%s", okPathRec.Code, okPathRec.Body.String())
	}
	var moviePathItems []LibraryRecommendItem
	_ = json.Unmarshal(okPathRec.Body.Bytes(), &moviePathItems)
	if len(moviePathItems) != 2 {
		t.Fatalf("MovieLib path expected 2 items, got %+v", moviePathItems)
	}

	badRequests := []string{
		"/api/v1/recommend/library?path=" + url.QueryEscape("/etc/passwd"),
		"/api/v1/recommend/library?path=" + url.QueryEscape("/srv/media/AnimeLib/../etc/passwd"),
		"/api/v1/recommend/library?path=" + url.QueryEscape("/srv/media/AnimeLib/sub/.."),
		"/api/v1/recommend/library?path=" + url.QueryEscape("/srv/media/AnimeLib/Season1"),
		"/api/v1/recommend/library?path=" + url.QueryEscape("relative/AnimeLib"),
		"/api/v1/recommend/library?library=" + url.QueryEscape("../../etc/passwd"),
		"/api/v1/recommend/library?library=" + url.QueryEscape("/srv/media/AnimeLib"),
	}
	for _, target := range badRequests {
		badRec := env.doGET(target)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 Bad Request for %s, got %d body=%s", target, badRec.Code, badRec.Body.String())
		}
	}
}

func TestRecommendLibraryCacheHitAndInvalidation(t *testing.T) {
	env := newLibraryRecommendTestEnv(t)
	env.srv.libRecommendTTL = 2 * time.Minute

	if err := env.db.SetConfig(env.ctx, "Directories", []map[string]any{
		{
			"name":            "MovieLib",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/srv/media/MovieLib",
			"media_type":      "电影",
		},
	}); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES ('/srv/dl/m1.mkv', 'local', '/srv/media/MovieLib/电影一/m1.mkv', 'local', '电影', '电影一', '2025', 1001, '/m1.jpg', ?, '2026-12-10 10:00:00')
	`, true); err != nil {
		t.Fatalf("insert movie 1: %v", err)
	}

	// 首次请求写入缓存
	rec1 := env.doGET("/api/v1/recommend/library?library=MovieLib")
	var items1 []LibraryRecommendItem
	if err := json.Unmarshal(rec1.Body.Bytes(), &items1); err != nil || len(items1) != 1 {
		t.Fatalf("first query expected 1 item, got %d err=%v", len(items1), err)
	}

	// 直接向 DB 插入第 2 部影片：TTL 内应命中缓存仍返回 1 条
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES ('/srv/dl/m2.mkv', 'local', '/srv/media/MovieLib/电影二/m2.mkv', 'local', '电影', '电影二', '2026', 1002, '/m2.jpg', ?, '2026-12-16 10:00:00')
	`, true); err != nil {
		t.Fatalf("insert movie 2: %v", err)
	}

	rec2 := env.doGET("/api/v1/recommend/library?library=MovieLib")
	var items2 []LibraryRecommendItem
	_ = json.Unmarshal(rec2.Body.Bytes(), &items2)
	if len(items2) != 1 {
		t.Fatalf("expected cache hit returning 1 item within TTL, got %d", len(items2))
	}

	// 失效缓存后立即反映新增影片
	env.srv.invalidateLibraryRecommendCache()
	rec3 := env.doGET("/api/v1/recommend/library?library=MovieLib")
	var items3 []LibraryRecommendItem
	_ = json.Unmarshal(rec3.Body.Bytes(), &items3)
	if len(items3) != 2 || items3[0].Title != "电影二" {
		t.Fatalf("after cache invalidation expected 2 items with newest first, got %+v", items3)
	}
}

func newLibraryRecommendFullTestEnv(t *testing.T, metaAgg *metadata.Aggregator, msMgr *mediaserver.Manager) (*libraryRecommendTestEnv, []*http.Cookie) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		ConfigDir:                        tmp,
		LogDir:                           filepath.Join(tmp, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmp, "library_recommend_full.db"),
		SecretKey:                        "lib_rec_full_secret_key_001",
		ResourceSecretKey:                "lib_rec_full_res_secret_001",
		APIToken:                         "lib_rec_full_api_token_001",
		Superuser:                        "admin",
		SuperuserPassword:                "TestPass@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("new log manager: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("ensure default admin: %v", err)
	}

	srv := NewServer(Dependencies{
		Config:      cfgMgr,
		DB:          database,
		Logs:        logMgr,
		Auth:        authSvc,
		Metadata:    metaAgg,
		MediaServer: msMgr,
	})
	handler := srv.Handler()

	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "TestPass@2026!")
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/login/access-token", strings.NewReader(form.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRW := httptest.NewRecorder()
	handler.ServeHTTP(loginRW, loginReq)
	if loginRW.Code != http.StatusOK {
		t.Fatalf("login failed: code=%d body=%s", loginRW.Code, loginRW.Body.String())
	}
	var loginResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(loginRW.Body.Bytes(), &loginResp); err != nil || loginResp.AccessToken == "" {
		t.Fatalf("parse login token failed: %v body=%s", err, loginRW.Body.String())
	}
	return &libraryRecommendTestEnv{
		ctx:     ctx,
		db:      database,
		srv:     srv,
		handler: handler,
		token:   loginResp.AccessToken,
	}, loginRW.Result().Cookies()
}

func TestRecommendLibraryIssue133DefaultEnrichOverviewPriorityAndFallback(t *testing.T) {
	// 1. 构造脱敏 Mock TMDB 服务
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tv/284580":
			// 模拟 TMDB 返回英文简介与横版背景图，验证不覆盖库内已有中文简介
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            284580,
				"name":          "Shadow Girls",
				"backdrop_path": "/tmdb-shadow-bg.jpg",
				"poster_path":   "/tmdb-shadow-poster.jpg",
				"overview":      "English overview from TMDB that must not override local Chinese overview.",
				"vote_average":  7.9,
				"external_ids":  map[string]any{},
			})
		case "/tv/334103":
			// 模拟主语言简介为空、translations 中包含 zh-TW 简介，验证补全中文简介
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            334103,
				"name":          "幽灵邂逅少女",
				"backdrop_path": "/tmdb-ghost-bg.jpg",
				"poster_path":   "/tmdb-ghost-poster.jpg",
				"overview":      "",
				"vote_average":  8.3,
				"external_ids":  map[string]any{},
				"translations": map[string]any{
					"translations": []map[string]any{
						{
							"iso_3166_1": "US",
							"iso_639_1":  "en",
							"data":       map[string]any{"overview": "English fallback overview"},
						},
						{
							"iso_3166_1": "TW",
							"iso_639_1":  "zh",
							"data":       map[string]any{"overview": "繁中翻译简介：夏日海边的奇幻邂逅。"},
						},
					},
				},
			})
		case "/search/tv", "/search/movie", "/search/multi":
			// 冷门番与存量条目 TMDB 搜索均返回空，触发媒体服务器安全图片代理回落
			_ = json.NewEncoder(w).Encode(map[string]any{"results": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tmdbSrv.Close()

	// 2. 构造脱敏 Mock Emby 媒体服务器（使用合成密钥，验证绝不泄露到响应）
	const secretEmbyKey = "synthetic_emby_secret_key_never_leak"
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d}
	var seenBackdropPath, seenBackdropTag, seenEmbyToken string
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Emby-Token") != secretEmbyKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/emby/Items/emby-niche-1/Images/Backdrop/0" {
			seenBackdropPath = r.URL.Path
			seenBackdropTag = r.URL.Query().Get("tag")
			seenEmbyToken = r.Header.Get("X-Emby-Token")
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
			return
		}
		if r.URL.Path == "/emby/Items/emby-legacy-2/Images/Backdrop/0" {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("synthetic-legacy-jpg"))
			return
		}
		http.NotFound(w, r)
	}))
	defer embySrv.Close()

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken:   "0123456789abcdef0123456789abcdef",
		BaseURL:         tmdbSrv.URL,
		ImageBaseURL:    "https://image.example.com/t/p/w500",
		BackdropBaseURL: "https://image.example.com/t/p/original",
		HTTPClient:      tmdbSrv.Client(),
	})
	metaAgg := metadata.NewAggregator(metadata.AggregatorConfig{TMDB: tmdbCli})
	defer metaAgg.Close()

	bus := eventbus.New(16)
	defer bus.Close()
	msMgr := mediaserver.NewManager(time.Second, bus)
	defer msMgr.Close(context.Background())
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    "MainEmby",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embySrv.URL,
		APIKey:  secretEmbyKey,
		Enabled: true,
	}); err != nil {
		t.Fatalf("register mock emby: %v", err)
	}

	env, loginCookies := newLibraryRecommendFullTestEnv(t, metaAgg, msMgr)

	if err := env.db.SetConfig(env.ctx, "Directories", []map[string]any{
		{
			"name":            "Anime",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/media/Anime",
			"media_type":      "电视剧",
		},
	}); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	// 写入 5 类代表性本地库条目
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO mediaserveritem (server, library, item_id, item_type, title, original_title, year, tmdbid, path, note, lst_mod_date)
		VALUES
		('MainEmby', 'Anime', 'emby-zh-0', '电视剧', '暗部少女', '', '2026', 284580, '/media/Anime/暗部少女',
		 '{"overview":"库内已有的中文简介，绝不可被英文覆盖。","vote_average":9.1,"backdrop_image_tags":["localBg0"]}', '2026-12-19 10:05:00'),
		('MainEmby', 'Anime', 'emby-empty-ov', '电视剧', '幽灵邂逅少女', '', '2026', 334103, '/media/Anime/幽灵邂逅少女',
		 '{}', '2026-12-19 10:04:00'),
		('MainEmby', 'Anime', 'emby-niche-1', '电视剧', '冷门独立番剧', 'Niche Indie Anime', '2026', 0, '/media/Anime/冷门独立番剧',
		 '{"overview":"库内冷门番中文简介","backdrop_image_tags":["bgTag01"],"primary_image_tag":"pTag01"}', '2026-12-19 10:03:00'),
		('emby', 'Anime', 'emby-legacy-2', '电视剧', '存量老库番剧', 'Legacy Anime', '2024', 0, '/media/Anime/存量老库番剧',
		 '{}', '2026-12-19 10:02:00'),
		('MainEmby', 'Anime', 'emby-nobg-3', '电视剧', '仅海报无横图番剧', '', '2025', 0, '/media/Anime/仅海报无横图番剧',
		 '{"BackdropImageTags":[],"PrimaryImageTag":"pOnlyTag3","Overview":"仅海报条目中文简介"}', '2026-12-19 10:01:00')
	`); err != nil {
		t.Fatalf("insert mediaserveritem: %v", err)
	}

	// 3. 验证默认请求（不带 with_backdrop）与显式带 with_backdrop=1 均补全 backdrop_path 与 overview
	for _, targetURL := range []string{
		"/api/v1/recommend/library?path=" + url.QueryEscape("/media/Anime") + "&count=20",
		"/api/v1/recommend/library?path=" + url.QueryEscape("/media/Anime") + "&count=20&with_backdrop=1",
	} {
		rec := env.doGET(targetURL)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", targetURL, rec.Code, rec.Body.String())
		}
		rawBody := rec.Body.String()
		// 严格脱敏断言：绝不泄露 Emby 真实 Host URL 或 API Key
		for _, secret := range []string{embySrv.URL, secretEmbyKey, "X-Emby-Token", "api_key"} {
			if strings.Contains(rawBody, secret) {
				t.Fatalf("响应泄露敏感信息 %q: %s", secret, rawBody)
			}
		}

		var items []LibraryRecommendItem
		if err := json.Unmarshal(rec.Body.Bytes(), &items); err != nil {
			t.Fatalf("unmarshal %s: %v", targetURL, err)
		}
		if len(items) != 5 {
			t.Fatalf("期望返回 5 条，实际=%d: %+v", len(items), items)
		}
		byTitle := make(map[string]LibraryRecommendItem, len(items))
		for _, it := range items {
			byTitle[it.Title] = it
		}

		// 条目 1：库内中文简介与评分受保护不被 TMDB 英文覆盖，同时补全 TMDB 横图
		zhItem := byTitle["暗部少女"]
		if zhItem.Overview != "库内已有的中文简介，绝不可被英文覆盖。" {
			t.Fatalf("库内已有中文简介被覆盖: got=%q", zhItem.Overview)
		}
		if zhItem.VoteAverage != 9.1 {
			t.Fatalf("库内已有评分被覆盖: got=%v", zhItem.VoteAverage)
		}
		if zhItem.BackdropPath != "https://image.example.com/t/p/original/tmdb-shadow-bg.jpg" {
			t.Fatalf("TMDB 横图未补全: got=%q", zhItem.BackdropPath)
		}

		// 条目 2：库内简介为空时，由 TMDB 补全横图与中文优先翻译简介
		emptyOv := byTitle["幽灵邂逅少女"]
		if emptyOv.BackdropPath != "https://image.example.com/t/p/original/tmdb-ghost-bg.jpg" {
			t.Fatalf("条目 2 横图未补全: got=%q", emptyOv.BackdropPath)
		}
		if !strings.Contains(emptyOv.Overview, "繁中翻译简介") {
			t.Fatalf("条目 2 未按中文优先补全 TMDB 简介: got=%q", emptyOv.Overview)
		}

		// 条目 3：无 tmdb_id 且 TMDB 搜不到，含 BackdropImageTags 回落到受控代理 URL（带 tag）
		niche := byTitle["冷门独立番剧"]
		if !strings.HasPrefix(niche.BackdropPath, "/api/v1/mediaserver/image/emby-niche-1?") ||
			!strings.Contains(niche.BackdropPath, "type=Backdrop") ||
			!strings.Contains(niche.BackdropPath, "tag=bgTag01") ||
			!strings.Contains(niche.BackdropPath, "server=MainEmby") {
			t.Fatalf("冷门番剧未回落到带 tag 的受控 Backdrop 代理 URL: %q", niche.BackdropPath)
		}
		if !strings.HasPrefix(niche.PosterPath, "/api/v1/mediaserver/image/emby-niche-1?") ||
			!strings.Contains(niche.PosterPath, "type=Primary") ||
			!strings.Contains(niche.PosterPath, "tag=pTag01") {
			t.Fatalf("冷门番剧未回落到带 tag 的受控 Primary 代理 URL: %q", niche.PosterPath)
		}
		if niche.Overview != "库内冷门番中文简介" {
			t.Fatalf("冷门番剧未保留库内简介: %q", niche.Overview)
		}

		// 条目 4：存量旧记录（note={} 且 server='emby' 类型名）无 tag 也可回落到受控 Backdrop 代理
		legacy := byTitle["存量老库番剧"]
		if !strings.HasPrefix(legacy.BackdropPath, "/api/v1/mediaserver/image/emby-legacy-2?") ||
			!strings.Contains(legacy.BackdropPath, "type=Backdrop") ||
			strings.Contains(legacy.BackdropPath, "tag=") ||
			!strings.Contains(legacy.BackdropPath, "server=MainEmby") {
			t.Fatalf("存量老库记录未生成受控无 tag Backdrop 代理 URL: %q", legacy.BackdropPath)
		}
		if !strings.HasPrefix(legacy.PosterPath, "/api/v1/mediaserver/image/emby-legacy-2?") ||
			!strings.Contains(legacy.PosterPath, "type=Primary") {
			t.Fatalf("存量老库记录未生成受控 Primary 代理 URL: %q", legacy.PosterPath)
		}

		// 条目 5：note 显式记录 BackdropImageTags: [] 时跳过无效 Backdrop 探测，回落 Primary 代理并保留简介
		noBg := byTitle["仅海报无横图番剧"]
		if noBg.BackdropPath != "" {
			t.Fatalf("显式 BackdropImageTags:[] 不应生成无效 Backdrop URL: %q", noBg.BackdropPath)
		}
		if !strings.HasPrefix(noBg.PosterPath, "/api/v1/mediaserver/image/emby-nobg-3?") ||
			!strings.Contains(noBg.PosterPath, "type=Primary") ||
			!strings.Contains(noBg.PosterPath, "tag=pOnlyTag3") {
			t.Fatalf("仅海报条目未回落到受控 Primary 代理 URL: %q", noBg.PosterPath)
		}
		if noBg.Overview != "仅海报条目中文简介" {
			t.Fatalf("兼容驼峰 Overview 解析失败: %q", noBg.Overview)
		}

		// 4. 模拟浏览器 <img> 仅携带登录下发的 resource Cookie（不带 Bearer Header）请求回落代理 URL
		imgReq := httptest.NewRequest(http.MethodGet, niche.BackdropPath, nil)
		for _, ck := range loginCookies {
			imgReq.AddCookie(ck)
		}
		imgRW := httptest.NewRecorder()
		env.handler.ServeHTTP(imgRW, imgReq)
		if imgRW.Code != http.StatusOK {
			t.Fatalf("浏览器 Cookie 访问代理图片失败: code=%d body=%s", imgRW.Code, imgRW.Body.String())
		}
		if imgRW.Header().Get("Content-Type") != "image/png" ||
			imgRW.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("代理图片响应头不安全: ct=%q nosniff=%q", imgRW.Header().Get("Content-Type"), imgRW.Header().Get("X-Content-Type-Options"))
		}
		if seenBackdropPath != "/emby/Items/emby-niche-1/Images/Backdrop/0" || seenBackdropTag != "bgTag01" || seenEmbyToken != secretEmbyKey {
			t.Fatalf("代理上游转发异常: path=%q tag=%q hasToken=%v", seenBackdropPath, seenBackdropTag, seenEmbyToken == secretEmbyKey)
		}
	}

	// 5. 显式 with_backdrop=0 禁用补全与回落
	offRec := env.doGET("/api/v1/recommend/library?path=" + url.QueryEscape("/media/Anime") + "&count=20&with_backdrop=0")
	if offRec.Code != http.StatusOK {
		t.Fatalf("with_backdrop=0 status=%d", offRec.Code)
	}
	var offItems []LibraryRecommendItem
	_ = json.Unmarshal(offRec.Body.Bytes(), &offItems)
	for _, it := range offItems {
		if it.BackdropPath != "" {
			t.Fatalf("with_backdrop=0 不应注入 backdrop_path: %+v", it)
		}
	}
}

func TestMediaServerImageProxySecurityHardening(t *testing.T) {
	const upstreamSecret = "synthetic_proxy_secret_009"
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Items/ok_item/Images/Backdrop/0":
			w.Header().Set("Content-Type", "image/webp; charset=binary")
			w.Header().Set("X-Emby-Internal-Secret", upstreamSecret)
			_, _ = w.Write([]byte("WEBP_OK"))
		case "/emby/Items/html_item/Images/Primary":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte("<html><script>alert(1)</script></html>"))
		case "/emby/Items/svg_item/Images/Primary":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = w.Write([]byte("<svg onload=alert(1)></svg>"))
		case "/emby/Items/json_item/Images/Primary":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"error":"internal"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	bus := eventbus.New(16)
	defer bus.Close()
	msMgr := mediaserver.NewManager(time.Second, bus)
	defer msMgr.Close(context.Background())
	_, _ = msMgr.Register(mediaserver.ServerConfig{
		Name:    "SafeEmby",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embySrv.URL,
		APIKey:  upstreamSecret,
		Enabled: true,
	})

	env, _ := newLibraryRecommendFullTestEnv(t, nil, msMgr)

	// 1. 合法请求：200 + 规范化 image/* + nosniff + 不透传上游敏感头
	okRec := env.doGET("/api/v1/mediaserver/image/ok_item?server=SafeEmby&type=Backdrop&tag=tag_abc123&maxWidth=1280")
	if okRec.Code != http.StatusOK {
		t.Fatalf("合法图片代理期望 200，实际=%d body=%s", okRec.Code, okRec.Body.String())
	}
	if okRec.Header().Get("Content-Type") != "image/webp" {
		t.Fatalf("期望清洗后的 Content-Type=image/webp，实际=%q", okRec.Header().Get("Content-Type"))
	}
	if okRec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("缺少 X-Content-Type-Options: nosniff")
	}
	if okRec.Header().Get("X-Emby-Internal-Secret") != "" {
		t.Fatalf("不应透传上游自定义/敏感响应头")
	}

	// 2. 安全拦截矩阵：未知 server、非法 item_id、非法 tag、非法 image_type、非 image/* 上游响应
	cases := []struct {
		name     string
		path     string
		wantCode int
	}{
		{"未知 server 拒绝（防越权/SSRF）", "/api/v1/mediaserver/image/ok_item?server=evil-host&type=Backdrop", http.StatusNotFound},
		{"URL 形态 server 拒绝（防 SSRF）", "/api/v1/mediaserver/image/ok_item?server=" + url.QueryEscape("http://169.254.169.254") + "&type=Backdrop", http.StatusNotFound},
		{"路径穿越 item_id（..）", "/api/v1/mediaserver/image/..%2Fsecret?server=SafeEmby&type=Primary", http.StatusBadRequest},
		{"双点段 item_id", "/api/v1/mediaserver/image/foo..bar?server=SafeEmby&type=Primary", http.StatusBadRequest},
		{"参数注入 item_id（?）", "/api/v1/mediaserver/image/ok%3Fapi_key=1?server=SafeEmby&type=Primary", http.StatusBadRequest},
		{"反斜杠 item_id", "/api/v1/mediaserver/image/a%5Cb?server=SafeEmby&type=Primary", http.StatusBadRequest},
		{"非法 tag 穿越注入", "/api/v1/mediaserver/image/ok_item?server=SafeEmby&type=Backdrop&tag=../evil", http.StatusBadRequest},
		{"非法 tag 参数注入", "/api/v1/mediaserver/image/ok_item?server=SafeEmby&type=Backdrop&tag=a%26b=1", http.StatusBadRequest},
		{"非法 image_type 拒绝", "/api/v1/mediaserver/image/ok_item?server=SafeEmby&type=../../etc/passwd", http.StatusBadRequest},
		{"未知 image_type 拒绝", "/api/v1/mediaserver/image/ok_item?server=SafeEmby&type=Arbitrary", http.StatusBadRequest},
		{"上游返回 text/html 拒绝", "/api/v1/mediaserver/image/html_item?server=SafeEmby&type=Primary", http.StatusBadGateway},
		{"上游返回 image/svg+xml 拒绝", "/api/v1/mediaserver/image/svg_item?server=SafeEmby&type=Primary", http.StatusBadGateway},
		{"上游返回 application/json 拒绝", "/api/v1/mediaserver/image/json_item?server=SafeEmby&type=Primary", http.StatusBadGateway},
		{"上游 404 透出 404 且脱敏", "/api/v1/mediaserver/image/missing_item?server=SafeEmby&type=Backdrop", http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := env.doGET(tc.path)
			if rec.Code != tc.wantCode {
				t.Fatalf("%s: want %d got %d body=%q", tc.name, tc.wantCode, rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			for _, forbidden := range []string{embySrv.URL, upstreamSecret, "<script>", "<svg"} {
				if strings.Contains(body, forbidden) {
					t.Fatalf("%s: 错误响应泄露敏感或上游内容 %q: %q", tc.name, forbidden, body)
				}
			}
		})
	}
}
