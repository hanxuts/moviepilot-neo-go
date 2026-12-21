package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestLocalScraperMovieCompletenessAndLiteEnrichment(t *testing.T) {
	ctx := context.Background()

	fakePNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x01, 0x02}
	fakeJPG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}
	var detailHits atomic.Int32
	var gotImagePaths []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/3/movie/410001":
			detailHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                410001,
				"title":             "星穹之旅",
				"original_title":    "Starfield Journey",
				"original_language": "en",
				"overview":          "一部关于深空探索的脱敏示例电影",
				"poster_path":       "/movie-poster.jpg",
				"backdrop_path":     "/movie-backdrop-nolang.jpg",
				"release_date":      "2025-07-15",
				"runtime":           128,
				"vote_average":      8.4,
				"genres":            []map[string]any{{"id": 878, "name": "科幻"}},
				"production_countries": []map[string]any{
					{"iso_3166_1": "US"},
					{"iso_3166_1": "GB"},
				},
				"external_ids": map[string]any{"imdb_id": "tt9410001"},
				"release_dates": map[string]any{
					"results": []map[string]any{
						{
							"iso_3166_1": "US",
							"release_dates": []map[string]any{
								{"certification": "PG-13"},
							},
						},
					},
				},
				"credits": map[string]any{
					"cast": []map[string]any{
						{
							"id":           101,
							"name":         "Alice Lin",
							"character":    "Captain Nova",
							"profile_path": "/actor-alice.jpg",
							"order":        0,
						},
						{
							"id":           102,
							"name":         "Bob Chen",
							"character":    "Navigator Kai",
							"profile_path": "/actor-bob.jpg",
							"order":        1,
						},
					},
					"crew": []map[string]any{
						{"id": 201, "name": "Chris Director", "job": "Director", "department": "Directing"},
					},
				},
				"images": map[string]any{
					"logos": []map[string]any{
						// 英文 PNG 与中文 SVG/PNG 并存，应按 zh > en 且同语言优先 .png 选中 /logo-zh.png
						{"file_path": "/logo-en.png", "iso_639_1": "en", "width": 1200, "vote_average": 9.0},
						{"file_path": "/logo-zh.svg", "iso_639_1": "zh", "width": 1400, "vote_average": 9.5},
						{"file_path": "/logo-zh.png", "iso_639_1": "zh", "width": 800, "vote_average": 7.0},
					},
					"backdrops": []map[string]any{
						{"file_path": "/bg-nolang.jpg", "iso_639_1": "", "width": 3840, "vote_average": 9.0},
						{"file_path": "/bg-en.jpg", "iso_639_1": "en", "width": 1920, "vote_average": 8.0},
						{"file_path": "/bg-zh.jpg", "iso_639_1": "zh", "width": 1920, "vote_average": 7.5},
					},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/img/") || strings.HasPrefix(r.URL.Path, "/orig/"):
			gotImagePaths = append(gotImagePaths, r.URL.Path)
			if strings.HasSuffix(r.URL.Path, ".png") {
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(fakePNG)
			} else {
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = w.Write(fakeJPG)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmdb := NewTMDBClient(TMDBConfig{
		APIKeyOrToken:   "mock-token",
		BaseURL:         srv.URL + "/3",
		ImageBaseURL:    srv.URL + "/img",
		BackdropBaseURL: srv.URL + "/orig",
		HTTPClient:      srv.Client(),
	})

	// 1. 先验证 GetDetail 解析 logo_path 与 thumb_path 优先级
	fullDet, err := tmdb.GetDetail(ctx, domain.MediaTypeMovie, 410001, 0, "")
	if err != nil {
		t.Fatalf("GetDetail failed: %v", err)
	}
	if fullDet.LogoPath != srv.URL+"/orig/logo-zh.png" {
		t.Fatalf("LogoPath = %q, want zh png %q", fullDet.LogoPath, srv.URL+"/orig/logo-zh.png")
	}
	if fullDet.ThumbPath != srv.URL+"/orig/bg-zh.jpg" {
		t.Fatalf("ThumbPath = %q, want zh backdrop %q", fullDet.ThumbPath, srv.URL+"/orig/bg-zh.jpg")
	}

	// 2. 模拟整理识别热路径产出的 Lite MediaInfo（具备 Overview/PosterPath/BackdropPath，但缺少 credits/certification/logo_path/thumb_path）
	liteDet, err := tmdb.GetDetailLite(ctx, domain.MediaTypeMovie, 410001, 0, "")
	if err != nil {
		t.Fatalf("GetDetailLite failed: %v", err)
	}
	if _, hasLogo := liteDet.Media.Extra["logo_path"]; hasLogo {
		t.Fatalf("Lite 投影不应残留 logo_path")
	}

	scraper := NewLocalScraper(LocalScraperDeps{
		TMDB:       tmdb,
		HTTPClient: srv.Client(),
	})

	movieDir := filepath.Join(t.TempDir(), "Starfield Journey (2025)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	movieFile := filepath.Join(movieDir, "Starfield Journey (2025) - 2160p.mkv")
	if err := os.WriteFile(movieFile, []byte("mock-movie-stream"), 0o644); err != nil {
		t.Fatal(err)
	}

	rep, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath: movieFile,
		Media:    &liteDet.Media,
		Switches: DefaultScrapingSwitches(),
	})
	if err != nil {
		t.Fatalf("ScrapeLocalMedia movie failed: %v", err)
	}
	if len(rep.Warnings) > 0 {
		t.Fatalf("unexpected movie scrape warnings: %v", rep.Warnings)
	}
	// 复用 detailCache，不应触发额外网络风暴
	if detailHits.Load() != 1 {
		t.Fatalf("期望复用 detailCache 仅请求 1 次详情接口，实际=%d", detailHits.Load())
	}

	// 校验 NFO 含 mpaa / director / actor(name/role/thumb) / country
	nfoBytes, err := os.ReadFile(filepath.Join(movieDir, "Starfield Journey (2025) - 2160p.nfo"))
	if err != nil {
		t.Fatalf("未生成电影 NFO: %v", err)
	}
	nfoText := string(nfoBytes)
	for _, want := range []string{
		"<movie>",
		"<mpaa>PG-13</mpaa>",
		"<director>Chris Director</director>",
		"<country>US</country>",
		"<name>Alice Lin</name>",
		"<role>Captain Nova</role>",
		"<thumb>" + srv.URL + "/img/actor-alice.jpg</thumb>",
	} {
		if !strings.Contains(nfoText, want) {
			t.Fatalf("电影 NFO 缺少 %q:\n%s", want, nfoText)
		}
	}

	// 校验 4 张电影图片均落盘（poster.jpg / fanart.jpg / clearlogo.png / landscape.jpg）
	for _, fname := range []string{"poster.jpg", "fanart.jpg", "clearlogo.png", "landscape.jpg"} {
		b, rerr := os.ReadFile(filepath.Join(movieDir, fname))
		if rerr != nil || len(b) == 0 {
			t.Fatalf("电影图片 %s 未正确落盘: err=%v len=%d", fname, rerr, len(b))
		}
	}

	// 3. 验证无带语言横版图时 ThumbPath 回退 BackdropPath
	fallbackThumb := selectPreferredTMDBThumbURL([]TMDBImageAsset{
		{FilePath: "/only-nolang.jpg", FullURL: "https://img.example.test/only-nolang.jpg", Language: ""},
	}, "https://img.example.test/default-bg.jpg")
	if fallbackThumb != "https://img.example.test/default-bg.jpg" {
		t.Fatalf("无带语言横版图应回退 BackdropPath，got=%q", fallbackThumb)
	}
}

func TestLocalScraperTVCompletenessMultiEpisodeSpecialsAndBDMVRoot(t *testing.T) {
	ctx := context.Background()

	fakePNG := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x01, 0x02}
	fakeJPG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/tv/350001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             350001,
				"name":           "霜月物语",
				"original_name":  "Frostmoon Tales",
				"overview":       "示例剧集总简介",
				"poster_path":    "/tv-poster.jpg",
				"backdrop_path":  "/tv-bg.jpg",
				"first_air_date": "2025-04-01",
				"vote_average":   8.7,
				"origin_country": []string{"JP"},
				"external_ids":   map[string]any{"imdb_id": "tt9350001", "tvdb_id": 735001},
				"content_ratings": map[string]any{
					"results": []map[string]any{{"iso_3166_1": "US", "rating": "TV-14"}},
				},
				"credits": map[string]any{
					"cast": []map[string]any{{"id": 301, "name": "Voice Actor A", "character": "Hero", "profile_path": "/va.jpg"}},
					"crew": []map[string]any{{"id": 302, "name": "Director B", "job": "Director"}},
				},
				"images": map[string]any{
					"logos": []map[string]any{
						{"file_path": "/tv-logo-en.png", "iso_639_1": "en", "width": 900, "vote_average": 8.0},
					},
				},
			})
		case "/3/tv/350001/season/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 1,
				"name":          "第一季·启程",
				"overview":      "第一季剧情简介",
				"air_date":      "2025-04-01",
				"poster_path":   "/s01-poster.jpg",
				"episodes": []map[string]any{
					{
						"id":             900101,
						"season_number":  1,
						"episode_number": 1,
						"name":           "序幕",
						"overview":       "第 1 集简介",
						"air_date":       "2025-04-01",
						"runtime":        24,
						"still_path":     "/s01e01-still.jpg",
						"vote_average":   8.8,
					},
					{
						"id":             900102,
						"season_number":  1,
						"episode_number": 2,
						"name":           "远行",
						"overview":       "第 2 集简介",
						"air_date":       "2025-04-08",
						"runtime":        24,
						"still_path":     "/s01e02-still.jpg",
						"vote_average":   8.9,
					},
					{
						// 刻意不给 id，验证绝不把剧集级 TMDBID/IMDBID 错填到单集 NFO
						"season_number":  1,
						"episode_number": 3,
						"name":           "无ID番外",
						"overview":       "第 3 集简介",
						"air_date":       "2025-04-15",
						"still_path":     "/s01e03-still.jpg",
					},
				},
			})
		case "/3/tv/350001/season/0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 0,
				"name":          "特别篇",
				"overview":      "SP 季简介",
				"air_date":      "2025-05-01",
				"poster_path":   "", // 刻意留空测试 SkippedFiles 记录
				"episodes": []map[string]any{
					{
						"id":             900001,
						"season_number":  0,
						"episode_number": 1,
						"name":           "特别篇 OVA",
						"overview":       "SP01 简介",
						"air_date":       "2025-05-01",
						"still_path":     "/s00e01-still.jpg",
					},
				},
			})
		default:
			if strings.HasPrefix(r.URL.Path, "/img/") || strings.HasPrefix(r.URL.Path, "/orig/") {
				if strings.HasSuffix(r.URL.Path, ".png") {
					w.Header().Set("Content-Type", "image/png")
					_, _ = w.Write(fakePNG)
				} else {
					w.Header().Set("Content-Type", "image/jpeg")
					_, _ = w.Write(fakeJPG)
				}
				return
			}
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmdb := NewTMDBClient(TMDBConfig{
		APIKeyOrToken:   "mock-token",
		BaseURL:         srv.URL + "/3",
		ImageBaseURL:    srv.URL + "/img",
		BackdropBaseURL: srv.URL + "/orig",
		HTTPClient:      srv.Client(),
	})
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	scraper := NewLocalScraper(LocalScraperDeps{
		TMDB:       tmdb,
		HTTPClient: srv.Client(),
		Logger:     logger,
	})

	baseMedia := &domain.MediaInfo{
		Title:    "霜月物语",
		Year:     "2025",
		Type:     domain.MediaTypeTV,
		TMDBID:   350001,
		IMDBID:   "tt9350001",
		Overview: "示例剧集总简介",
	}

	// 1. 多集单文件（S01E01-E02）：验证 clearlogo.png + Season 01/season.nfo + 两段 <episodedetails> + 单集自身 TMDBID
	showRoot := filepath.Join(t.TempDir(), "Frostmoon Tales (2025)")
	season1Dir := filepath.Join(showRoot, "Season 01")
	if err := os.MkdirAll(season1Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	multiEpFile := filepath.Join(season1Dir, "Frostmoon Tales - S01E01-E02 - 1080p.mkv")
	if err := os.WriteFile(multiEpFile, []byte("multi-ep"), 0o644); err != nil {
		t.Fatal(err)
	}
	repMulti, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath:  multiEpFile,
		Media:     baseMedia,
		Season:    1,
		HasSeason: true,
		Episodes:  []int{1, 2},
		Switches:  DefaultScrapingSwitches(),
	})
	if err != nil {
		t.Fatalf("ScrapeLocalMedia multi-ep failed: %v", err)
	}
	if len(repMulti.Warnings) > 0 {
		t.Fatalf("unexpected warnings: %v", repMulti.Warnings)
	}

	// 校验 tvshow.nfo / clearlogo.png / Season 01/season.nfo / season01-poster.jpg
	if _, err := os.Stat(filepath.Join(showRoot, "clearlogo.png")); err != nil {
		t.Fatalf("剧集 clearlogo.png 未生成: %v", err)
	}
	tvShowRaw, err := os.ReadFile(filepath.Join(showRoot, "tvshow.nfo"))
	if err != nil {
		t.Fatalf("tvshow.nfo 未生成: %v", err)
	}
	for _, want := range []string{"<mpaa>TV-14</mpaa>", "<director>Director B</director>", "<country>JP</country>", "<name>Voice Actor A</name>"} {
		if !strings.Contains(string(tvShowRaw), want) {
			t.Fatalf("tvshow.nfo 缺少 %q:\n%s", want, string(tvShowRaw))
		}
	}
	seasonNFORaw, err := os.ReadFile(filepath.Join(season1Dir, "season.nfo"))
	if err != nil {
		t.Fatalf("Season 01/season.nfo 未生成: %v", err)
	}
	if !strings.Contains(string(seasonNFORaw), "<seasonnumber>1</seasonnumber>") || !strings.Contains(string(seasonNFORaw), "<title>第一季·启程</title>") {
		t.Fatalf("season.nfo 内容异常:\n%s", string(seasonNFORaw))
	}

	multiNFORaw, err := os.ReadFile(filepath.Join(season1Dir, "Frostmoon Tales - S01E01-E02 - 1080p.nfo"))
	if err != nil {
		t.Fatalf("多集 NFO 未生成: %v", err)
	}
	multiNFOStr := string(multiNFORaw)
	if strings.Count(multiNFOStr, "<episodedetails>") != 2 {
		t.Fatalf("多集单文件应输出 2 段 <episodedetails>，实际:\n%s", multiNFOStr)
	}
	for _, want := range []string{"<tmdbid>900101</tmdbid>", "<tmdbid>900102</tmdbid>", "<title>序幕</title>", "<title>远行</title>"} {
		if !strings.Contains(multiNFOStr, want) {
			t.Fatalf("多集 NFO 缺少 %q:\n%s", want, multiNFOStr)
		}
	}
	if strings.Contains(multiNFOStr, "<tmdbid>350001</tmdbid>") || strings.Contains(multiNFOStr, "tt9350001") {
		t.Fatalf("单集 NFO 严禁填入剧集级 TMDBID/IMDBID:\n%s", multiNFOStr)
	}

	// 2. 单集无 Episode TMDB ID：严禁填剧集 ID
	ep3File := filepath.Join(season1Dir, "Frostmoon Tales - S01E03.mkv")
	if err := os.WriteFile(ep3File, []byte("ep3"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath:  ep3File,
		Media:     baseMedia,
		Season:    1,
		HasSeason: true,
		Episodes:  []int{3},
		Switches:  DefaultScrapingSwitches(),
	}); err != nil {
		t.Fatalf("ScrapeLocalMedia ep3 failed: %v", err)
	}
	ep3NFOStr, err := os.ReadFile(filepath.Join(season1Dir, "Frostmoon Tales - S01E03.nfo"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(ep3NFOStr), "<tmdbid>") || strings.Contains(string(ep3NFOStr), "<imdbid>") || strings.Contains(string(ep3NFOStr), "<uniqueid") {
		t.Fatalf("单集无自身 TMDBID 时严禁写入错误剧集 ID:\n%s", string(ep3NFOStr))
	}

	// 3. Specials 目录季号兜底（文件名不含 S00）且季海报为空时写入 SkippedFiles
	specialsDir := filepath.Join(showRoot, "Specials")
	if err := os.MkdirAll(specialsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	spFile := filepath.Join(specialsDir, "Frostmoon Tales - EP01.mkv")
	if err := os.WriteFile(spFile, []byte("sp1"), 0o644); err != nil {
		t.Fatal(err)
	}
	repSP, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath: spFile,
		Media:    baseMedia,
		Switches: DefaultScrapingSwitches(),
	})
	if err != nil {
		t.Fatalf("ScrapeLocalMedia Specials failed: %v", err)
	}
	spNFOBytes, err := os.ReadFile(filepath.Join(specialsDir, "Frostmoon Tales - EP01.nfo"))
	if err != nil {
		t.Fatalf("Specials 单集 NFO 未生成: %v", err)
	}
	if !strings.Contains(string(spNFOBytes), "<season>0</season>") || !strings.Contains(string(spNFOBytes), "<tmdbid>900001</tmdbid>") {
		t.Fatalf("Specials 目录应兜底解析出 Season 0:\n%s", string(spNFOBytes))
	}
	expectedSPPoster := filepath.Join(showRoot, "season-specials-poster.jpg")
	foundSkippedPoster := false
	for _, sk := range repSP.SkippedFiles {
		if sk == expectedSPPoster {
			foundSkippedPoster = true
			break
		}
	}
	if !foundSkippedPoster {
		t.Fatalf("季海报 poster_path 为空时应记录至 SkippedFiles，got=%v", repSP.SkippedFiles)
	}

	// 4. 剧集 BDMV 两层根目录定位：<Show>/Season 01/<DiscFolder>
	bdShowRoot := filepath.Join(t.TempDir(), "BDMV Series (2025)")
	bdDiscDir := filepath.Join(bdShowRoot, "Season 01", "BDMV Series S01 Disc1")
	if err := os.MkdirAll(filepath.Join(bdDiscDir, "BDMV"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath: bdDiscDir,
		Media:    baseMedia,
		Switches: DefaultScrapingSwitches(),
	}); err != nil {
		t.Fatalf("ScrapeLocalMedia TV BDMV failed: %v", err)
	}
	for _, mustAtShowRoot := range []string{"tvshow.nfo", "poster.jpg", "fanart.jpg", "clearlogo.png", "season01-poster.jpg"} {
		if _, err := os.Stat(filepath.Join(bdShowRoot, mustAtShowRoot)); err != nil {
			t.Fatalf("剧集 BDMV 根资产 %s 应落在剧集根目录 %s: %v", mustAtShowRoot, bdShowRoot, err)
		}
		if _, err := os.Stat(filepath.Join(bdDiscDir, mustAtShowRoot)); err == nil {
			t.Fatalf("剧集 BDMV 根资产 %s 不应错落在光盘子目录 %s", mustAtShowRoot, bdDiscDir)
		}
	}
	if _, err := os.Stat(filepath.Join(bdShowRoot, "Season 01", "season.nfo")); err != nil {
		t.Fatalf("剧集 BDMV 应在 Season 01 下落盘 season.nfo: %v", err)
	}

	// 5. WithoutOverwrite 语义验证
	origSW := ScrapingSwitches{
		MovieNFO:   ScrapingPolicyOverwrite,
		MovieLogo:  ScrapingPolicySkip,
		MovieThumb: ScrapingPolicyMissingOnly,
	}
	downSW := origSW.WithoutOverwrite()
	if downSW.MovieNFO != ScrapingPolicyMissingOnly || downSW.MovieLogo != ScrapingPolicySkip || downSW.MovieThumb != ScrapingPolicyMissingOnly {
		t.Fatalf("WithoutOverwrite 结果异常: %+v", downSW)
	}
}
