package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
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

func TestExtractScrapeEpisodesFromParsedSupportsEpisodeZero(t *testing.T) {
	e0, e1 := 0, 1
	if got := extractScrapeEpisodesFromParsed(&domain.ParsedMedia{BeginEpisode: &e0}); !reflect.DeepEqual(got, []int{0}) {
		t.Fatalf("BeginEpisode=0 期望 [0]，实际=%v", got)
	}
	if got := extractScrapeEpisodesFromParsed(&domain.ParsedMedia{BeginEpisode: &e0, EndEpisode: &e1}); !reflect.DeepEqual(got, []int{0, 1}) {
		t.Fatalf("BeginEpisode=0..1 期望 [0 1]，实际=%v", got)
	}
	if got := extractScrapeEpisodesFromParsed(&domain.ParsedMedia{EpisodeList: []int{0, 1}}); !reflect.DeepEqual(got, []int{0, 1}) {
		t.Fatalf("EpisodeList=[0,1] 期望 [0 1]，实际=%v", got)
	}
	if got := extractScrapeEpisodesFromParsed(&domain.ParsedMedia{Title: "Movie Without Episode"}); len(got) != 0 {
		t.Fatalf("无集号 ParsedMedia 不应返回 E00，实际=%v", got)
	}
}

func TestParityD503_ManualScrapeCrossYearAndEpisodeZero(t *testing.T) {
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
		case "/tv/670001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             670001,
				"name":           "手动刮削跨年剧",
				"original_name":  "Manual Cross Year",
				"overview":       "示例剧集剧情",
				"poster_path":    "/tv-poster.png",
				"backdrop_path":  "/tv-bg.png",
				"first_air_date": "2022-10-01",
				"vote_average":   8.6,
				"external_ids":   map[string]any{"imdb_id": "tt9670001"},
			})
		case "/tv/670001/season/0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 0,
				"name":          "特别篇",
				"air_date":      "2024-05-01",
				"poster_path":   "/s00-poster.png",
				"episodes": []map[string]any{
					{
						"id":             970000,
						"season_number":  0,
						"episode_number": 0,
						"name":           "特别篇先导",
						"overview":       "S00E00 特别先导简介",
						"air_date":       "2024-05-01",
						"still_path":     "/s00e00.png",
					},
				},
			})
		case "/tv/670001/season/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 1,
				"name":          "第一季",
				"air_date":      "2022-10-01",
				"poster_path":   "/s01-poster.png",
				"episodes": []map[string]any{
					{
						"id":             970100,
						"season_number":  1,
						"episode_number": 0,
						"name":           "第一季序章",
						"overview":       "S01E00 先导简介",
						"air_date":       "2022-09-25",
						"still_path":     "/s01e00.png",
					},
				},
			})
		case "/tv/670001/season/2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 2,
				"name":          "第二季",
				"air_date":      "2026-03-12",
				"poster_path":   "/s02-poster.png",
				"episodes": []map[string]any{
					{
						"id":             970201,
						"season_number":  2,
						"episode_number": 1,
						"name":           "跨年新篇",
						"overview":       "第二季首集简介",
						"air_date":       "2026-03-12",
						"still_path":     "/s02e01.png",
					},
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
		Port:                             3898,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "parity_p0c_secret_key_001",
		ResourceSecretKey:                "parity_p0c_res_secret_001",
		APIToken:                         "parity_p0c_api_token",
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
		t.Fatalf("登录获取测试令牌失败: err=%v", err)
	}

	showDir := filepath.Join(tmpDir, "media", "Manual Cross Year (2022)")
	s0Dir := filepath.Join(showDir, "Season 00")
	s1Dir := filepath.Join(showDir, "Season 01")
	s2Dir := filepath.Join(showDir, "Season 02")
	for _, d := range []string{s0Dir, s1Dir, s2Dir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{
		filepath.Join(s0Dir, "Manual.Cross.Year.S00E00.1080p.mkv"),
		filepath.Join(s1Dir, "Manual.Cross.Year.S01E00.1080p.mkv"),
		filepath.Join(s2Dir, "Manual.Cross.Year.S02E01.1080p.mkv"),
	} {
		if err := os.WriteFile(f, []byte("mock-video"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	reqBody, _ := json.Marshal(map[string]any{"path": showDir})
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/v1/media/scrape/local?tmdbid=670001&type_name=tv", bytes.NewReader(reqBody))
	if err != nil {
		t.Fatal(err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := ts.Client().Do(httpReq)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"success":true`) {
		t.Fatalf("手动目录刮削失败: status=%d body=%s", resp.StatusCode, string(body))
	}

	// 验证 S02E01：单集 ID + 单集播出年 2026
	s2NFOBytes, err := os.ReadFile(filepath.Join(s2Dir, "Manual.Cross.Year.S02E01.1080p.nfo"))
	if err != nil {
		t.Fatalf("S02E01 NFO 未生成: %v", err)
	}
	s2NFO := string(s2NFOBytes)
	for _, want := range []string{"<tmdbid>970201</tmdbid>", `<uniqueid type="tmdb" default="true">970201</uniqueid>`, "<year>2026</year>", "<aired>2026-03-12</aired>"} {
		if !strings.Contains(s2NFO, want) {
			t.Fatalf("手动刮削 S02E01 NFO 缺少 %q:\n%s", want, s2NFO)
		}
	}
	for _, bad := range []string{"670001", "tt9670001", "<year>2022</year>"} {
		if strings.Contains(s2NFO, bad) {
			t.Fatalf("手动刮削 S02E01 NFO 不应含剧集 ID 或剧集首播年 %q:\n%s", bad, s2NFO)
		}
	}

	// 验证 S01E00 与 S00E00 先导片均正常生成 NFO 与 -thumb.jpg
	for _, tc := range []struct {
		dir       string
		stem      string
		wantSe    string
		wantEp    string
		wantID    string
		wantYear  string
		wantTitle string
	}{
		{s1Dir, "Manual.Cross.Year.S01E00.1080p", "<season>1</season>", "<episode>0</episode>", "<tmdbid>970100</tmdbid>", "<year>2022</year>", "<title>第一季序章</title>"},
		{s0Dir, "Manual.Cross.Year.S00E00.1080p", "<season>0</season>", "<episode>0</episode>", "<tmdbid>970000</tmdbid>", "<year>2024</year>", "<title>特别篇先导</title>"},
	} {
		nfoBytes, err := os.ReadFile(filepath.Join(tc.dir, tc.stem+".nfo"))
		if err != nil {
			t.Fatalf("E00 NFO 未生成 (%s): %v", tc.stem, err)
		}
		nfo := string(nfoBytes)
		for _, want := range []string{tc.wantSe, tc.wantEp, tc.wantID, tc.wantYear, tc.wantTitle} {
			if !strings.Contains(nfo, want) {
				t.Fatalf("E00 NFO (%s) 缺少 %q:\n%s", tc.stem, want, nfo)
			}
		}
		if strings.Contains(nfo, "670001") || strings.Contains(nfo, "tt9670001") {
			t.Fatalf("E00 NFO (%s) 不应含剧集主 ID:\n%s", tc.stem, nfo)
		}
		if thumb, err := os.ReadFile(filepath.Join(tc.dir, tc.stem+"-thumb.jpg")); err != nil || len(thumb) == 0 {
			t.Fatalf("E00 缩略图未生成 (%s): err=%v", tc.stem, err)
		}
	}
}
