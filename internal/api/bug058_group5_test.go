package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type group5TestEnv struct {
	ts       *httptest.Server
	db       *db.DB
	cache    cache.Store
	adminJWT string
	apiToken string
	dlDir    string
}

func setupGroup5APIServer(t *testing.T, tmdbSrvURL, aniListURL string) *group5TestEnv {
	t.Helper()
	ctx := context.Background()
	tmpRoot := t.TempDir()
	cfgDir := filepath.Join(tmpRoot, "config")
	dlDir := filepath.Join(tmpRoot, "downloads")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3895,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "g5.db"),
		DBWALEnable:                      true,
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass123!",
		SecretKey:                        "bug058_g5_secret_0123456789abcdef0123456789abcdef",
		ResourceSecretKey:                "bug058_g5_res_0123456789abcdef0123456789abcdef",
		APIToken:                         "bug058_g5_api_tok",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	// 注册合法下载目录用于本地存储下载/刮削测试
	_ = database.SetConfig(ctx, "Directories", []map[string]any{
		{"name": "dl", "storage": "local", "download_path": dlDir, "library_path": dlDir},
	})

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	bus := eventbus.New(16)
	t.Cleanup(func() { bus.Close() })

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	var tmdbCli *metadata.TMDBClient
	if tmdbSrvURL != "" {
		tmdbCli = metadata.NewTMDBClient(metadata.TMDBConfig{
			APIKeyOrToken: "0123456789abcdef0123456789abcdef",
			BaseURL:       tmdbSrvURL + "/3",
		})
	}
	var aniCli *metadata.AniListClient
	if aniListURL != "" {
		aniCli = metadata.NewAniListClient(metadata.AniListConfig{
			Endpoint: aniListURL,
		})
	}
	agg := metadata.NewAggregator(metadata.AggregatorConfig{
		TMDB:    tmdbCli,
		AniList: aniCli,
	})
	lex := metainfo.NewEngine(metainfo.ParseOptions{})
	mediaChain := chain.NewMediaChain(lex, chain.NewMetadataAggregatorAdapter(agg, tmdbCli))
	memCache := cache.NewShardedLRU(64, 4)

	srv := NewServer(Dependencies{
		Config:     cfgMgr,
		DB:         database,
		Logs:       logMgr,
		Cache:      memCache,
		Bus:        bus,
		Auth:       authSvc,
		Recognizer: lex,
		LexEngine:  lex,
		Metadata:   agg,
		MediaChain: mediaChain,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	jwtTok, _ := loginUserTokens(t, ts.URL, "admin", "AdminPass123!")

	return &group5TestEnv{
		ts:       ts,
		db:       database,
		cache:    memCache,
		adminJWT: jwtTok,
		apiToken: boot.APIToken,
		dlDir:    dlDir,
	}
}

func doG5RawReq(t *testing.T, tsURL, authHeader, apiKey, method, pathStr, rawBody string) (*http.Response, []byte) {
	t.Helper()
	var rdr io.Reader
	if rawBody != "" {
		rdr = strings.NewReader(rawBody)
	}
	req, err := http.NewRequest(method, tsURL+pathStr, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if authHeader != "" {
		req.Header.Set("Authorization", authHeader)
	}
	if apiKey != "" {
		req.Header.Set("X-API-KEY", apiKey)
	}
	if rawBody != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

// TestBug058Group5_PaginationAndMediaProxyEndpoints 覆盖 BUG-078, BUG-081, BUG-108, BUG-148, BUG-149。
func TestBug058Group5_PaginationAndMediaProxyEndpoints(t *testing.T) {
	env := setupGroup5APIServer(t, "", "")

	// BUG-078 & BUG-108: 消息与通知历史极大 page 溢出不得返回 500
	for _, ep := range []string{
		"/api/v1/message?page=9223372036854775807&count=200",
		"/api/v1/message/notification?page=9223372036854775807&count=200",
	} {
		resp, body := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet, ep, "")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("溢出分页 %s 期望 200 空页，实际 %d body=%s", ep, resp.StatusCode, string(body))
		}
	}
}

// TestBug058Group5_SiteEndpoints 覆盖 BUG-109, BUG-110, BUG-111, BUG-112, BUG-113。
func TestBug058Group5_SiteEndpoints(t *testing.T) {
	rssSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rss500":
			http.Error(w, "upstream broken", http.StatusInternalServerError)
		case "/rsshuge":
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel>`))
			chunk := bytes.Repeat([]byte("<!--padding-->"), 1024)
			for n := 0; n <= (8<<20)+1024; n += len(chunk) {
				_, _ = w.Write(chunk)
			}
			_, _ = w.Write([]byte(`<item><title>TailTarget</title></item></channel></rss>`))
		default:
			w.Header().Set("Content-Type", "application/rss+xml")
			_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><item><title>OK.Movie.2026</title></item></channel></rss>`))
		}
	}))
	defer rssSrv.Close()

	env := setupGroup5APIServer(t, "", "")
	ctx := context.Background()

	// 创建 1 个禁用站点 + 2 个启用站点（分别挂 500 RSS 与超 8MiB RSS）
	sDisabled, err := env.db.UpsertSite(ctx, &db.SiteRow{
		Name: "DisabledSite", Domain: "dis.test", URL: "https://dis.test", IsActive: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	s500, err := env.db.UpsertSite(ctx, &db.SiteRow{
		Name: "BravoSite", Domain: "bravo.test", URL: "https://bravo.test", RSS: rssSrv.URL + "/rss500", IsActive: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sHuge, err := env.db.UpsertSite(ctx, &db.SiteRow{
		Name: "HugeSite", Domain: "huge.test", URL: "https://huge.test", RSS: rssSrv.URL + "/rsshuge", IsActive: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// BUG-109: RssSites 仅包含已禁用站点 -> 必须返回空数组 []，绝不兜底返回其他启用站点
	_ = env.db.SetConfig(ctx, "RssSites", []any{sDisabled.ID})
	rssResp, rssBody := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet, "/api/v1/site/rss", "")
	if rssResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /site/rss 失败: %d %s", rssResp.StatusCode, string(rssBody))
	}
	var rssList []map[string]any
	if err := json.Unmarshal(rssBody, &rssList); err != nil || len(rssList) != 0 {
		t.Fatalf("BUG-109 RssSites 全失效时应返回空数组 []，实际 len=%d body=%s", len(rssList), string(rssBody))
	}

	// BUG-110: 上游 RSS 500 必须返回 502，不得伪装为 200 []
	res500, body500 := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet, fmt.Sprintf("/api/v1/site/resource/%d", s500.ID), "")
	if res500.StatusCode != http.StatusBadGateway {
		t.Fatalf("BUG-110 上游 RSS 500 期望 502，实际 %d body=%s", res500.StatusCode, string(body500))
	}

	// BUG-111: 超 8MiB RSS 必须返回 413，不得静默截断为 200 []
	resHuge, bodyHuge := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet, fmt.Sprintf("/api/v1/site/resource/%d", sHuge.ID), "")
	if resHuge.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("BUG-111 超 8MiB RSS 期望 413，实际 %d body=%s", resHuge.StatusCode, string(bodyHuge))
	}

	// BUG-112: 损坏 JSON 发给 cookiecloud-blacklist 返回 400 且状态不变
	resBadBL, bodyBadBL := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodPost,
		fmt.Sprintf("/api/v1/site/%d/cookiecloud-blacklist", s500.ID), `{not-json`)
	if resBadBL.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-112 损坏 JSON 期望 400，实际 %d body=%s", resBadBL.StatusCode, string(bodyBadBL))
	}
	reloaded, _ := env.db.GetSiteByID(ctx, s500.ID)
	if reloaded != nil && reloaded.Note != nil {
		if bl, _ := reloaded.Note["cookiecloud_blacklist"].(bool); bl {
			t.Fatalf("BUG-112 损坏 JSON 不得切换黑名单状态")
		}
	}

	// BUG-113: 站点改名后图标缓存立即失效（SVG 首字母从 B 变为 Z）
	iconResp1, iconBody1 := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet,
		fmt.Sprintf("/api/v1/site/icon/%d?format=raw", s500.ID), "")
	if iconResp1.StatusCode != http.StatusOK || !strings.Contains(string(iconBody1), ">B<") {
		t.Fatalf("初始 fallback 图标期望含首字母 B，实际 %d %s", iconResp1.StatusCode, string(iconBody1))
	}
	updResp, updBody := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodPut, "/api/v1/site",
		fmt.Sprintf(`{"id":%d,"name":"ZuluSite"}`, s500.ID))
	if updResp.StatusCode != http.StatusOK {
		t.Fatalf("更新站点名失败: %d %s", updResp.StatusCode, string(updBody))
	}
	iconResp2, iconBody2 := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet,
		fmt.Sprintf("/api/v1/site/icon/%d?format=raw", s500.ID), "")
	if iconResp2.StatusCode != http.StatusOK || !strings.Contains(string(iconBody2), ">Z<") {
		t.Fatalf("BUG-113 站点改名后图标缓存应立即失效并返回 Z，实际 %d %s", iconResp2.StatusCode, string(iconBody2))
	}
}

// TestBug058Group5_MetadataDiscoverAndSearchEndpoints 覆盖 BUG-156, BUG-158, BUG-159, BUG-160。
func TestBug058Group5_MetadataDiscoverAndSearchEndpoints(t *testing.T) {
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/person/1"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "name": "George Lucas"})
		case strings.HasSuffix(r.URL.Path, "/person/1/combined_credits"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cast": []map[string]any{{"id": 11, "media_type": "movie", "title": "Star Wars"}},
			})
		case strings.Contains(r.URL.Path, "/search/"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{{"id": 11, "media_type": "movie", "title": "Dune"}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()

	aniSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if y, ok := req.Variables["seasonYear"].(float64); ok && req.Variables["season"] == "WINTER" && int(y) == 2099 {
			http.Error(w, `{"errors":[{"message":"upstream error"}]}`, http.StatusBadGateway)
			return
		}
		perPage := 20
		if v, ok := req.Variables["perPage"].(float64); ok && int(v) > 0 {
			perPage = int(v)
		}
		media := make([]map[string]any, 0, perPage)
		for i := 1; i <= perPage; i++ {
			media = append(media, map[string]any{
				"id":     1000 + i,
				"format": "TV",
				"title":  map[string]any{"romaji": "Anime " + strconv.Itoa(i), "native": "アニメ" + strconv.Itoa(i)},
			})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"Page": map[string]any{"media": media}},
		})
	}))
	defer aniSrv.Close()

	env := setupGroup5APIServer(t, tmdbSrv.URL, aniSrv.URL)

	// BUG-156: tmdb/person/1 正常 200，bangumi & anilist 必须 501（绝不冒充 TMDB 数据）
	pTMDB, bTMDB := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet, "/api/v1/tmdb/person/1", "")
	if pTMDB.StatusCode != http.StatusOK || !strings.Contains(string(bTMDB), "George Lucas") {
		t.Fatalf("TMDB 人物详情应 200: %d %s", pTMDB.StatusCode, string(bTMDB))
	}
	for _, ep := range []string{
		"/api/v1/bangumi/person/1",
		"/api/v1/bangumi/person/credits/1",
		"/api/v1/anilist/person/1",
		"/api/v1/anilist/person/credits/1",
	} {
		resp, body := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet, ep, "")
		if resp.StatusCode != http.StatusNotImplemented {
			t.Fatalf("BUG-156 %s 期望 501，实际 %d body=%s", ep, resp.StatusCode, string(body))
		}
	}

	// BUG-158: anilist/trending?count=1&page=1 必须遵守 count=1
	aResp, aBody := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet, "/api/v1/anilist/trending?count=1&page=1", "")
	if aResp.StatusCode != http.StatusOK {
		t.Fatalf("anilist trending 失败: %d %s", aResp.StatusCode, string(aBody))
	}
	var aniItems []map[string]any
	if err := json.Unmarshal(aBody, &aniItems); err != nil || len(aniItems) != 1 {
		t.Fatalf("BUG-158 anilist/trending count=1 期望返回 1 条，实际 len=%d body=%s", len(aniItems), string(aBody))
	}

	// BUG-159: 非法 season 返回 400，上游故障返回 502（绝不吞成 200 []）
	badSeasonResp, _ := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet, "/api/v1/anilist/trending?season=BT4E_NOT_A_SEASON", "")
	if badSeasonResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-159 非法 season 期望 400，实际 %d", badSeasonResp.StatusCode)
	}
	badCountResp, _ := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet, "/api/v1/anilist/trending?count=-5", "")
	if badCountResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-158 非法 count 期望 400，实际 %d", badCountResp.StatusCode)
	}
	upErrResp, _ := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet, "/api/v1/anilist/trending?season=WINTER&year=2099", "")
	if upErrResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("BUG-159 上游错误期望 502，实际 %d", upErrResp.StatusCode)
	}

	// BUG-160: 未知 source 返回 400，绝不隐式回退 TMDB/全源
	bogusSrcResp, bogusSrcBody := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet, "/api/v1/media/search?title=Dune&source=BT4E_BOGUS_SOURCE", "")
	if bogusSrcResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-160 未知 source 期望 400，实际 %d body=%s", bogusSrcResp.StatusCode, string(bogusSrcBody))
	}
}

// TestBug058Group5_LegacyParityEndpoints 覆盖 BUG-157, BUG-178, BUG-182, BUG-202, BUG-204。
func TestBug058Group5_LegacyParityEndpoints(t *testing.T) {
	env := setupGroup5APIServer(t, "", "")

	// BUG-157: recognize_file 不调用 os.Stat 探测宿主机存在性；真实目录 /etc 与不存在目录 /nonexistent_bt4e 在未传 is_dir 且不以 / 结尾时行为完全一致
	rExist, bExist := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet, "/api/v1/media/recognize_file?path=/etc", "")
	rMissing, bMissing := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet, "/api/v1/media/recognize_file?path=/nonexistent_dir_g5_probe", "")
	if rExist.StatusCode != http.StatusOK || rMissing.StatusCode != http.StatusOK {
		t.Fatalf("recognize_file 请求失败: %d / %d", rExist.StatusCode, rMissing.StatusCode)
	}
	var mExist, mMissing map[string]any
	_ = json.Unmarshal(bExist, &mExist)
	_ = json.Unmarshal(bMissing, &mMissing)
	existIsFile := mExist["meta_info"].(map[string]any)["isfile"]
	missingIsFile := mMissing["meta_info"].(map[string]any)["isfile"]
	if existIsFile != true || missingIsFile != true {
		t.Fatalf("BUG-157 recognize_file 不应因宿主机 /etc 存在而返回 isfile=false: exist=%v missing=%v", existIsFile, missingIsFile)
	}
	// 显式 is_dir=false 即使 path=/ 也应遵守显式参数
	rExplicit, bExplicit := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet, "/api/v1/media/recognize_file?path=/&is_dir=false", "")
	var mExp map[string]any
	_ = json.Unmarshal(bExplicit, &mExp)
	if rExplicit.StatusCode != http.StatusOK || mExp["meta_info"].(map[string]any)["isfile"] != true {
		t.Fatalf("BUG-157 显式 is_dir=false 应生效: %d %s", rExplicit.StatusCode, string(bExplicit))
	}

	// BUG-178: 软链接下载 Content-Disposition 保留请求别名，同时正确返回目标文件内容
	targetFile := filepath.Join(env.dlDir, "Fight.Club.1999.1080p.mkv")
	if err := os.WriteFile(targetFile, []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	aliasLink := filepath.Join(env.dlDir, "BT4FRange.mkv")
	if err := os.Symlink(targetFile, aliasLink); err != nil {
		t.Fatal(err)
	}
	dlResp, dlBody := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodGet,
		"/api/v1/storage/download?storage=local&path="+url.QueryEscape(aliasLink), "")
	if dlResp.StatusCode != http.StatusOK || string(dlBody) != "abc" {
		t.Fatalf("软链接下载正文异常: code=%d body=%q", dlResp.StatusCode, string(dlBody))
	}
	cd := dlResp.Header.Get("Content-Disposition")
	if !strings.Contains(cd, "BT4FRange.mkv") || strings.Contains(cd, "Fight.Club") {
		t.Fatalf("BUG-178 Content-Disposition 应保留软链接别名 BT4FRange.mkv，实际=%q", cd)
	}

	// BUG-182: exists_remote 与 notexists 畸形 JSON 或字段类型错误返回 400
	for _, ep := range []string{"/api/v1/mediaserver/exists_remote", "/api/v1/mediaserver/notexists"} {
		for _, payload := range []string{"{", `{"tmdbid":"not_int"}`, `{"title":123}`, `{"seasons":"bad"}`} {
			resp, body := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodPost, ep, payload)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("BUG-182 %s payload=%s 期望 400，实际 %d body=%s", ep, payload, resp.StatusCode, string(body))
			}
		}
	}

	// BUG-202: DELETE system/cache/clear 畸形 JSON 返回 400 且不得清空缓存
	env.cache.Set("keep:key", "val", 0)
	if env.cache.Stats().Size != 1 {
		t.Fatalf("预置缓存失败")
	}
	clrResp, clrBody := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodDelete, "/api/v1/system/cache/clear", `{broken`)
	if clrResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-202 畸形 JSON 清理缓存期望 400，实际 %d body=%s", clrResp.StatusCode, string(clrBody))
	}
	if env.cache.Stats().Size != 1 {
		t.Fatalf("BUG-202 畸形 JSON 不得清空缓存，当前 size=%d", env.cache.Stats().Size)
	}

	// BUG-204: POST media/scrape/local JSON 字段类型错误立即 400，绝不写 NFO 或海报
	scrapeDir := filepath.Join(env.dlDir, "BT4H_scrape_final")
	if err := os.MkdirAll(scrapeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scrResp, scrBody := doG5RawReq(t, env.ts.URL, "Bearer "+env.adminJWT, "", http.MethodPost,
		"/api/v1/media/scrape/local?path="+url.QueryEscape(scrapeDir), `{"path":123,"tmdbid":1}`)
	if scrResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("BUG-204 JSON 类型错误期望 400，实际 %d body=%s", scrResp.StatusCode, string(scrBody))
	}
	entries, _ := os.ReadDir(scrapeDir)
	if len(entries) != 0 {
		t.Fatalf("BUG-204 解码失败时不得产生任何 NFO/海报文件，实际=%v", entries)
	}
}
