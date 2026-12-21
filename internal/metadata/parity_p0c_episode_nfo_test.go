package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestParityD503_CrossYearEpisodeNFOAndEpisodeZero(t *testing.T) {
	ctx := context.Background()
	fakeJPG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/img/") || strings.HasPrefix(r.URL.Path, "/orig/") {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(fakeJPG)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/tv/660001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             660001,
				"name":           "跨年编年史",
				"original_name":  "Cross Year Chronicles",
				"overview":       "一部跨多季播出的脱敏示例剧集",
				"poster_path":    "/show-poster.jpg",
				"backdrop_path":  "/show-bg.jpg",
				"first_air_date": "2023-09-29",
				"vote_average":   8.9,
				"external_ids":   map[string]any{"imdb_id": "tt9660001"},
			})
		case "/3/tv/660001/season/2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 2,
				"name":          "第二季",
				"air_date":      "2026-01-16",
				"poster_path":   "/s02-poster.jpg",
				"episodes": []map[string]any{
					{
						"id":             880201,
						"season_number":  2,
						"episode_number": 1,
						"name":           "新章启航",
						"overview":       "第二季首集简介",
						"air_date":       "2026-01-16",
						"runtime":        25,
						"still_path":     "/s02e01-still.jpg",
						"vote_average":   9.2,
					},
					{
						// 刻意不给 id 与 air_date，验证不写剧集 ID 且年份按季播出年回退
						"season_number":  2,
						"episode_number": 2,
						"name":           "未定档番外",
						"overview":       "第二季第 2 集简介",
						"still_path":     "/s02e02-still.jpg",
					},
				},
			})
		case "/3/tv/660001/season/1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 1,
				"name":          "第一季",
				"air_date":      "2023-09-29",
				"poster_path":   "/s01-poster.jpg",
				"episodes": []map[string]any{
					{
						"id":             880100,
						"season_number":  1,
						"episode_number": 0,
						"name":           "第一季先导片",
						"overview":       "S01E00 先导特别节目",
						"air_date":       "2023-09-22",
						"runtime":        15,
						"still_path":     "/s01e00-still.jpg",
						"vote_average":   8.5,
					},
				},
			})
		case "/3/tv/660001/season/0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 0,
				"name":          "特别篇",
				"air_date":      "2024-02-01",
				"poster_path":   "/s00-poster.jpg",
				"episodes": []map[string]any{
					{
						"id":             880000,
						"season_number":  0,
						"episode_number": 0,
						"name":           "特别篇第零集",
						"overview":       "S00E00 特别先导片",
						"air_date":       "2024-02-01",
						"runtime":        12,
						"still_path":     "/s00e00-still.jpg",
						"vote_average":   8.4,
					},
				},
			})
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
	scraper := NewLocalScraper(LocalScraperDeps{
		TMDB:       tmdb,
		HTTPClient: srv.Client(),
	})

	media := &domain.MediaInfo{
		Title:       "跨年编年史",
		Year:        "2023",
		ReleaseDate: "2023-09-29",
		Type:        domain.MediaTypeTV,
		TMDBID:      660001,
		IMDBID:      "tt9660001",
		Overview:    "剧集总简介",
	}

	showRoot := filepath.Join(t.TempDir(), "Cross Year Chronicles (2023)")

	// 1. 跨年多季剧 S02E01：单集 TMDBID + 单集播出年 2026（绝非剧集首播年 2023）
	s2Dir := filepath.Join(showRoot, "Season 02")
	if err := os.MkdirAll(s2Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s2e1File := filepath.Join(s2Dir, "Cross Year Chronicles - S02E01.mkv")
	if err := os.WriteFile(s2e1File, []byte("s2e1"), 0o644); err != nil {
		t.Fatal(err)
	}
	repS2E1, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath:  s2e1File,
		Media:     media,
		Season:    2,
		HasSeason: true,
		Episodes:  []int{1},
		Switches:  DefaultScrapingSwitches(),
	})
	if err != nil {
		t.Fatalf("ScrapeLocalMedia S02E01 failed: %v", err)
	}
	if len(repS2E1.Warnings) > 0 {
		t.Fatalf("S02E01 不应出现警告: %v", repS2E1.Warnings)
	}
	s2e1NFOBytes, err := os.ReadFile(filepath.Join(s2Dir, "Cross Year Chronicles - S02E01.nfo"))
	if err != nil {
		t.Fatalf("S02E01 NFO 未生成: %v", err)
	}
	s2e1NFO := string(s2e1NFOBytes)
	for _, want := range []string{
		"<episodedetails>",
		"<title>新章启航</title>",
		"<year>2026</year>",
		"<aired>2026-01-16</aired>",
		"<tmdbid>880201</tmdbid>",
		`<uniqueid type="tmdb" default="true">880201</uniqueid>`,
	} {
		if !strings.Contains(s2e1NFO, want) {
			t.Fatalf("S02E01 NFO 缺少 %q:\n%s", want, s2e1NFO)
		}
	}
	for _, forbidden := range []string{"<year>2023</year>", "660001", "tt9660001"} {
		if strings.Contains(s2e1NFO, forbidden) {
			t.Fatalf("S02E01 NFO 不应包含剧集首播年或剧集主 ID %q:\n%s", forbidden, s2e1NFO)
		}
	}

	// 2. S02E02（无单集 ID、无单集 air_date）：不污染 ID 且年份回退季年 2026
	s2e2File := filepath.Join(s2Dir, "Cross Year Chronicles - S02E02.mkv")
	if err := os.WriteFile(s2e2File, []byte("s2e2"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath:  s2e2File,
		Media:     media,
		Season:    2,
		HasSeason: true,
		Episodes:  []int{2},
		Switches:  DefaultScrapingSwitches(),
	}); err != nil {
		t.Fatalf("ScrapeLocalMedia S02E02 failed: %v", err)
	}
	s2e2NFOBytes, err := os.ReadFile(filepath.Join(s2Dir, "Cross Year Chronicles - S02E02.nfo"))
	if err != nil {
		t.Fatalf("S02E02 NFO 未生成: %v", err)
	}
	s2e2NFO := string(s2e2NFOBytes)
	if strings.Contains(s2e2NFO, "<tmdbid>") || strings.Contains(s2e2NFO, "<uniqueid") || strings.Contains(s2e2NFO, "<imdbid>") {
		t.Fatalf("无单集 ID 时严禁写入剧集主 ID:\n%s", s2e2NFO)
	}
	if !strings.Contains(s2e2NFO, "<year>2026</year>") {
		t.Fatalf("单集无 air_date 时应按季年回退 2026:\n%s", s2e2NFO)
	}
	if strings.Contains(s2e2NFO, "<aired>2023-09-29</aired>") {
		t.Fatalf("单集无 air_date 时不应错写剧集首播日期:\n%s", s2e2NFO)
	}

	// 3. S01E00 先导片（经 Parsed.BeginEpisode=0 与文件名回退均正常生成 NFO 与 -thumb.jpg）
	s1Dir := filepath.Join(showRoot, "Season 01")
	if err := os.MkdirAll(s1Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s1e0File := filepath.Join(s1Dir, "Cross Year Chronicles - S01E00.mkv")
	if err := os.WriteFile(s1e0File, []byte("s1e0"), 0o644); err != nil {
		t.Fatal(err)
	}
	s1Val, e0Val := 1, 0
	repS1E0, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath: s1e0File,
		Media:    media,
		Parsed: &domain.ParsedMedia{
			Type:         domain.MediaTypeTV,
			BeginSeason:  &s1Val,
			BeginEpisode: &e0Val,
		},
		Season:    1,
		HasSeason: true,
		Switches:  DefaultScrapingSwitches(),
	})
	if err != nil {
		t.Fatalf("ScrapeLocalMedia S01E00 failed: %v", err)
	}
	if len(repS1E0.Warnings) > 0 {
		t.Fatalf("S01E00 不应产生警告: %v", repS1E0.Warnings)
	}
	s1e0NFOBytes, err := os.ReadFile(filepath.Join(s1Dir, "Cross Year Chronicles - S01E00.nfo"))
	if err != nil {
		t.Fatalf("S01E00 NFO 未生成: %v", err)
	}
	s1e0NFO := string(s1e0NFOBytes)
	for _, want := range []string{
		"<season>1</season>",
		"<episode>0</episode>",
		"<title>第一季先导片</title>",
		"<tmdbid>880100</tmdbid>",
		"<year>2023</year>",
		"<aired>2023-09-22</aired>",
	} {
		if !strings.Contains(s1e0NFO, want) {
			t.Fatalf("S01E00 NFO 缺少 %q:\n%s", want, s1e0NFO)
		}
	}
	if thumb, err := os.ReadFile(filepath.Join(s1Dir, "Cross Year Chronicles - S01E00-thumb.jpg")); err != nil || string(thumb) != string(fakeJPG) {
		t.Fatalf("S01E00 -thumb.jpg 未正确生成: err=%v len=%d", err, len(thumb))
	}

	// 4. S00E00 特别篇第零集（仅凭文件名回退解析 season=0, episode=0）
	s0Dir := filepath.Join(showRoot, "Season 00")
	if err := os.MkdirAll(s0Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	s0e0File := filepath.Join(s0Dir, "Cross Year Chronicles - S00E00.mkv")
	if err := os.WriteFile(s0e0File, []byte("s0e0"), 0o644); err != nil {
		t.Fatal(err)
	}
	repS0E0, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath: s0e0File,
		Media:    media,
		Switches: DefaultScrapingSwitches(),
	})
	if err != nil {
		t.Fatalf("ScrapeLocalMedia S00E00 failed: %v", err)
	}
	if len(repS0E0.Warnings) > 0 {
		t.Fatalf("S00E00 不应产生警告: %v", repS0E0.Warnings)
	}
	s0e0NFOBytes, err := os.ReadFile(filepath.Join(s0Dir, "Cross Year Chronicles - S00E00.nfo"))
	if err != nil {
		t.Fatalf("S00E00 NFO 未生成: %v", err)
	}
	s0e0NFO := string(s0e0NFOBytes)
	for _, want := range []string{
		"<season>0</season>",
		"<episode>0</episode>",
		"<title>特别篇第零集</title>",
		"<tmdbid>880000</tmdbid>",
		"<year>2024</year>",
	} {
		if !strings.Contains(s0e0NFO, want) {
			t.Fatalf("S00E00 NFO 缺少 %q:\n%s", want, s0e0NFO)
		}
	}
	if thumb, err := os.ReadFile(filepath.Join(s0Dir, "Cross Year Chronicles - S00E00-thumb.jpg")); err != nil || string(thumb) != string(fakeJPG) {
		t.Fatalf("S00E00 -thumb.jpg 未正确生成: err=%v len=%d", err, len(thumb))
	}

	// 5. 无集号 TV 视频文件不会被误判为 E00
	unknownEpFile := filepath.Join(s1Dir, "Cross Year Chronicles - MakingOf.mkv")
	if err := os.WriteFile(unknownEpFile, []byte("makingof"), 0o644); err != nil {
		t.Fatal(err)
	}
	repUnknown, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath:  unknownEpFile,
		Media:     media,
		Season:    1,
		HasSeason: true,
		Switches:  DefaultScrapingSwitches(),
	})
	if err != nil {
		t.Fatalf("无集号文件刮削不应返回硬错误: %v", err)
	}
	if len(repUnknown.Warnings) == 0 {
		t.Fatalf("无集号文件应记录跳过单集刮削告警，而非误当 E00")
	}
	if _, err := os.Stat(filepath.Join(s1Dir, "Cross Year Chronicles - MakingOf.nfo")); err == nil {
		t.Fatalf("无集号文件不应被误判为 E00 生成单集 NFO")
	}
}
