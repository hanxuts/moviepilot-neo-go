package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestHandleMediaScrapeRespectsSwitchesAndDirectorySeasons(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	fakePNG := []byte{
		0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n',
		0x00, 0x00, 0x00, 0x0d, 'I', 'H', 'D', 'R',
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xde, 0x00, 0x00, 0x00, 0x0c, 'I', 'D', 'A',
		'T', 0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0x00,
		0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xdd, 0x8d,
		0xb0, 0x00, 0x00, 0x00, 0x00, 'I', 'E', 'N',
		'D', 0xae, 0x42, 0x60, 0x82,
	}

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/img/") || strings.HasPrefix(r.URL.Path, "/orig/") {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(fakePNG)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		p := strings.TrimPrefix(r.URL.Path, "/3")
		switch p {
		case "/movie/610001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             610001,
				"title":          "示例科幻片",
				"original_title": "Sample Sci-Fi",
				"overview":       "示例电影剧情",
				"poster_path":    "/m-poster.png",
				"backdrop_path":  "/m-bg.png",
				"release_date":   "2025-06-01",
				"vote_average":   8.3,
				"images": map[string]any{
					"logos":     []map[string]any{{"file_path": "/m-logo.png", "iso_639_1": "zh", "width": 800}},
					"backdrops": []map[string]any{{"file_path": "/m-thumb-zh.png", "iso_639_1": "zh", "width": 1920}},
				},
			})
		case "/tv/620001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             620001,
				"name":           "示例奇幻剧",
				"original_name":  "Sample Fantasy",
				"overview":       "示例剧集剧情",
				"poster_path":    "/tv-poster.png",
				"backdrop_path":  "/tv-bg.png",
				"first_air_date": "2025-01-10",
				"vote_average":   8.6,
				"images": map[string]any{
					"logos": []map[string]any{{"file_path": "/tv-logo.png", "iso_639_1": "en", "width": 800}},
				},
			})
		case "/tv/620001/season/0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 0,
				"name":          "特别篇",
				"poster_path":   "/s00-poster.png",
				"episodes": []map[string]any{
					{"id": 880001, "season_number": 0, "episode_number": 1, "name": "SP01 番外", "still_path": "/s00e01.png"},
				},
			})
		case "/tv/620001/season/2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 2,
				"name":          "第二季",
				"poster_path":   "/s02-poster.png",
				"episodes": []map[string]any{
					{"id": 880201, "season_number": 2, "episode_number": 1, "name": "S02 首集", "still_path": "/s02e01.png"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()

	cfgDir := filepath.Join(tmpDir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3899,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "scrape_test_secret_key_001",
		ResourceSecretKey:                "scrape_test_res_secret_001",
		APIToken:                         "scrape_test_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken:   "0123456789abcdef0123456789abcdef",
		BaseURL:         tmdbSrv.URL + "/3",
		ImageBaseURL:    tmdbSrv.URL + "/img",
		BackdropBaseURL: tmdbSrv.URL + "/orig",
		HTTPClient:      tmdbSrv.Client(),
	})
	metaAgg := metadata.NewAggregator(metadata.AggregatorConfig{TMDB: tmdbCli})
	defer metaAgg.Close()
	localScraper := metadata.NewLocalScraper(metadata.LocalScraperDeps{
		Aggregator: metaAgg,
		TMDB:       tmdbCli,
		HTTPClient: tmdbSrv.Client(),
	})

	srv := NewServer(Dependencies{
		Config:       cfgMgr,
		DB:           database,
		Logs:         logMgr,
		Auth:         authSvc,
		Metadata:     metaAgg,
		LocalScraper: localScraper,
		Recognizer:   metainfo.NewEngine(metainfo.ParseOptions{}),
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	form := url.Values{"username": {"admin"}, "password": {"Admin@2026!"}}
	loginResp, err := http.PostForm(ts.URL+"/api/v1/login/access-token", form)
	if err != nil {
		t.Fatal(err)
	}
	defer loginResp.Body.Close()
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(loginResp.Body).Decode(&tokResp); err != nil || tokResp.AccessToken == "" {
		t.Fatalf("登录获取测试令牌失败: err=%v tok=%q", err, tokResp.AccessToken)
	}
	adminTok := tokResp.AccessToken

	// 1. 电影刮削遵守 ScrapingSwitchs：movie_nfo=skip、movie_backdrop=skip、movie_logo/movie_thumb=missingOnly
	if err := database.SetConfig(ctx, "ScrapingSwitchs", map[string]any{
		"movie_nfo":      "skip",
		"movie_poster":   "missingOnly",
		"movie_backdrop": "skip",
		"movie_logo":     "missingOnly",
		"movie_thumb":    "missingOnly",
	}); err != nil {
		t.Fatal(err)
	}
	movieDir := filepath.Join(tmpDir, "Library", "Sample Sci-Fi (2025)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	movieFile := filepath.Join(movieDir, "Sample.Sci-Fi.2025.mkv")
	if err := os.WriteFile(movieFile, []byte("movie"), 0o644); err != nil {
		t.Fatal(err)
	}

	bodyBytes, _ := json.Marshal(map[string]any{"path": movieFile})
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/media/scrape/local?tmdbid=610001&type_name=movie", bytes.NewReader(bodyBytes))
	req.Header.Set("Authorization", "Bearer "+adminTok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d", resp.StatusCode)
	}

	if _, err := os.Stat(filepath.Join(movieDir, "Sample.Sci-Fi.2025.nfo")); !os.IsNotExist(err) {
		t.Fatalf("movie_nfo=skip 时不应生成电影 NFO")
	}
	if _, err := os.Stat(filepath.Join(movieDir, "fanart.jpg")); !os.IsNotExist(err) {
		t.Fatalf("movie_backdrop=skip 时不应生成 fanart.jpg")
	}
	for _, want := range []string{"poster.jpg", "clearlogo.png", "landscape.jpg"} {
		if _, err := os.Stat(filepath.Join(movieDir, want)); err != nil {
			t.Fatalf("电影缺失资产 %s 应通过 LocalScraper 落盘: %v", want, err)
		}
	}

	// 2. 剧集目录刮削：支持 Specials 与「第 2 季」遍历，且遵守 ScrapingSwitchs
	if err := database.SetConfig(ctx, "ScrapingSwitchs", map[string]any{
		"tv_nfo":        "missingOnly",
		"tv_poster":     "missingOnly",
		"tv_logo":       "missingOnly",
		"season_poster": "missingOnly",
		"episode_nfo":   "missingOnly",
		"episode_thumb": "missingOnly",
	}); err != nil {
		t.Fatal(err)
	}
	showDir := filepath.Join(tmpDir, "Library", "Sample Fantasy (2025)")
	spDir := filepath.Join(showDir, "Specials")
	cnSeasonDir := filepath.Join(showDir, "第 2 季")
	if err := os.MkdirAll(spDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cnSeasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	spVideo := filepath.Join(spDir, "Sample Fantasy - EP01.mkv")
	s2Video := filepath.Join(cnSeasonDir, "Sample Fantasy - S02E01.mkv")
	if err := os.WriteFile(spVideo, []byte("sp"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s2Video, []byte("s2"), 0o644); err != nil {
		t.Fatal(err)
	}

	tvBody, _ := json.Marshal(map[string]any{"path": showDir})
	reqTV, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/media/scrape/local?tmdbid=620001&type_name=tv", bytes.NewReader(tvBody))
	reqTV.Header.Set("Authorization", "Bearer "+adminTok)
	reqTV.Header.Set("Content-Type", "application/json")
	respTV, err := http.DefaultClient.Do(reqTV)
	if err != nil {
		t.Fatal(err)
	}
	defer respTV.Body.Close()

	for _, mustExist := range []string{
		filepath.Join(showDir, "tvshow.nfo"),
		filepath.Join(showDir, "clearlogo.png"),
		filepath.Join(showDir, "season-specials-poster.jpg"),
		filepath.Join(showDir, "season02-poster.jpg"),
		filepath.Join(spDir, "season.nfo"),
		filepath.Join(spDir, "Sample Fantasy - EP01.nfo"),
		filepath.Join(cnSeasonDir, "season.nfo"),
		filepath.Join(cnSeasonDir, "Sample Fantasy - S02E01.nfo"),
	} {
		if _, err := os.Stat(mustExist); err != nil {
			t.Fatalf("剧集目录刮削缺少预期文件 %s: %v", mustExist, err)
		}
	}
}

func TestResolveManualItemDirectoryExtrasDefaultScrapingTrueWhenUnmatched(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "test.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "no-scrape-anime",
			"storage":         "local",
			"download_path":   "/dl/anime-only",
			"library_storage": "local",
			"library_path":    "/lib/anime-only",
			"media_type":      "电视剧",
			"scraping":        false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	srv := NewServer(Dependencies{DB: database})

	_, scrapingUnmatched := srv.resolveManualItemDirectoryExtras(ctx, "/custom/manual/Demo.Movie.2025.mkv", domain.MediaTypeMovie, "欧美电影", "/custom/dest")
	if !scrapingUnmatched {
		t.Fatalf("未命中 Directories 规则时手动整理默认应开启 scraping=true")
	}

	_, scrapingMatchedFalse := srv.resolveManualItemDirectoryExtras(ctx, "/dl/anime-only/Show.S01E01.mkv", domain.MediaTypeTV, "日番", "/lib/anime-only")
	if scrapingMatchedFalse {
		t.Fatalf("命中显式 scraping=false 规则时应尊重返回 false")
	}
}
