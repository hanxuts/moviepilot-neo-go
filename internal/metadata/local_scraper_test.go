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

func TestParseScrapingSwitchesAndPolicies(t *testing.T) {
	sw := ParseScrapingSwitches(map[string]any{
		"episode_nfo":   "missing_only",
		"episode_thumb": "missingOnly",
		"tv_nfo":        "skip",
		"tv_poster":     "overwrite",
		"season_poster": "never",
		"movie_nfo":     "always",
	})
	if sw.EpisodeNFO != ScrapingPolicyMissingOnly {
		t.Fatalf("episode_nfo = %q, want missingOnly", sw.EpisodeNFO)
	}
	if sw.EpisodeThumb != ScrapingPolicyMissingOnly {
		t.Fatalf("episode_thumb = %q, want missingOnly", sw.EpisodeThumb)
	}
	if sw.TVNFO != ScrapingPolicySkip {
		t.Fatalf("tv_nfo = %q, want skip", sw.TVNFO)
	}
	if sw.TVPoster != ScrapingPolicyOverwrite {
		t.Fatalf("tv_poster = %q, want overwrite", sw.TVPoster)
	}
	if sw.SeasonPoster != ScrapingPolicySkip {
		t.Fatalf("season_poster = %q, want skip", sw.SeasonPoster)
	}
	if sw.MovieNFO != ScrapingPolicyOverwrite {
		t.Fatalf("movie_nfo = %q, want overwrite", sw.MovieNFO)
	}
	// 未指定的项默认 missingOnly
	if sw.TVBackdrop != ScrapingPolicyMissingOnly {
		t.Fatalf("tv_backdrop default = %q, want missingOnly", sw.TVBackdrop)
	}
}

func TestParseScrapingSwitchesIgnoresLegacyMovieDiscKey(t *testing.T) {
	// 旧版 DB 中已保存的 ScrapingSwitchs JSON 可能含已废弃的 movie_disc 键，
	// 无论经由 ParseScrapingSwitches 还是 json.Unmarshal 都必须向前兼容忽略且不报错。
	legacyJSON := `{"movie_nfo":"overwrite","movie_poster":"skip","movie_disc":"overwrite","movie_thumb":"missingOnly","tv_nfo":"skip"}`

	swFromStr := ParseScrapingSwitches(legacyJSON)
	if swFromStr.MovieNFO != ScrapingPolicyOverwrite {
		t.Fatalf("movie_nfo = %q, want overwrite", swFromStr.MovieNFO)
	}
	if swFromStr.MoviePoster != ScrapingPolicySkip {
		t.Fatalf("movie_poster = %q, want skip", swFromStr.MoviePoster)
	}
	if swFromStr.MovieThumb != ScrapingPolicyMissingOnly {
		t.Fatalf("movie_thumb = %q, want missingOnly", swFromStr.MovieThumb)
	}
	if swFromStr.TVNFO != ScrapingPolicySkip {
		t.Fatalf("tv_nfo = %q, want skip", swFromStr.TVNFO)
	}

	swFromMap := ParseScrapingSwitches(map[string]any{
		"movie_disc":     "overwrite",
		"movie_backdrop": "skip",
	})
	if swFromMap.MovieBackdrop != ScrapingPolicySkip {
		t.Fatalf("movie_backdrop = %q, want skip", swFromMap.MovieBackdrop)
	}

	var direct ScrapingSwitches
	if err := json.Unmarshal([]byte(legacyJSON), &direct); err != nil {
		t.Fatalf("json.Unmarshal legacy ScrapingSwitchs 失败: %v", err)
	}
	if direct.MovieNFO != ScrapingPolicyOverwrite || direct.MoviePoster != ScrapingPolicySkip {
		t.Fatalf("json.Unmarshal 结果不符: %+v", direct)
	}

	encoded, err := json.Marshal(DefaultScrapingSwitches())
	if err != nil {
		t.Fatalf("json.Marshal DefaultScrapingSwitches 失败: %v", err)
	}
	if strings.Contains(string(encoded), "movie_disc") {
		t.Fatalf("默认序列化结果不应再包含废弃键 movie_disc: %s", string(encoded))
	}
}

func TestLocalScraperTVEpisodeMissingOnlyWithExistingShowAssets(t *testing.T) {
	ctx := context.Background()

	// 构造脱敏 Mock TMDB API + 图片服务器
	fakeJPG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/3/tv/250001/season/1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 1,
				"name":          "第 1 季",
				"poster_path":   "/season1-poster.jpg",
				"episodes": []map[string]any{
					{
						"season_number":  1,
						"episode_number": 52,
						"name":           "旧集标题",
						"overview":       "旧集简介",
						"air_date":       "2026-12-10",
						"still_path":     "/ep52-still.jpg",
						"vote_average":   8.5,
					},
					{
						"season_number":  1,
						"episode_number": 53,
						"name":           "星海初开",
						"overview":       "新入库第 53 集剧情简介",
						"air_date":       "2026-12-17",
						"runtime":        24,
						"still_path":     "/ep53-still.jpg",
						"vote_average":   9.1,
					},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/img/"):
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(fakeJPG)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	tmdb := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "test-token",
		BaseURL:       srvURL + "/3",
		ImageBaseURL:  srvURL + "/img",
		HTTPClient:    srv.Client(),
	})
	scraper := NewLocalScraper(LocalScraperDeps{
		TMDB:       tmdb,
		HTTPClient: srv.Client(),
	})

	tmp := t.TempDir()
	showDir := filepath.Join(tmp, "TV", "Demo Chronicles (2025)")
	seasonDir := filepath.Join(showDir, "Season 01")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 剧集目录中已有旧 tvshow.nfo 与旧 poster.jpg（模拟作者补充场景）
	oldTVShowNFO := filepath.Join(showDir, "tvshow.nfo")
	oldPoster := filepath.Join(showDir, "poster.jpg")
	if err := os.WriteFile(oldTVShowNFO, []byte("<tvshow><title>旧总信息</title></tvshow>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldPoster, []byte("old-poster-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 新入库单集 E53，仅有视频，缺少单集 NFO 与单集封面
	ep53Video := filepath.Join(seasonDir, "Demo Chronicles - S01E53 - 1080p.mkv")
	if err := os.WriteFile(ep53Video, []byte("video-53"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 已存在旧单集 E52 及其既有 .nfo 和 -thumb.jpg（用于验证 missingOnly 不覆写）
	ep52Video := filepath.Join(seasonDir, "Demo Chronicles - S01E52 - 1080p.mkv")
	ep52NFO := filepath.Join(seasonDir, "Demo Chronicles - S01E52 - 1080p.nfo")
	ep52Thumb := filepath.Join(seasonDir, "Demo Chronicles - S01E52 - 1080p-thumb.jpg")
	if err := os.WriteFile(ep52Video, []byte("video-52"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ep52NFO, []byte("<episodedetails><title>手动定制标题</title></episodedetails>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ep52Thumb, []byte("custom-ep52-thumb"), 0o644); err != nil {
		t.Fatal(err)
	}

	switches := ParseScrapingSwitches(map[string]any{
		"tv_nfo":        "missingOnly",
		"tv_poster":     "missingOnly",
		"season_poster": "missingOnly",
		"episode_nfo":   "missingOnly",
		"episode_thumb": "missingOnly",
	})
	media := &domain.MediaInfo{
		Title:      "示例编年史",
		Year:       "2025",
		Type:       domain.MediaTypeTV,
		TMDBID:     250001,
		Overview:   "剧集总简介",
		PosterPath: srvURL + "/img/show-poster.jpg",
	}

	// 1. 刮削新入库 E53：尽管已有 tvshow.nfo，必须真实生成 E53 的 .nfo 和 -thumb.jpg
	rep53, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath: ep53Video,
		Media:    media,
		Season:   1,
		Episodes: []int{53},
		Switches: switches,
	})
	if err != nil {
		t.Fatalf("ScrapeLocalMedia E53 failed: %v", err)
	}
	if len(rep53.Warnings) > 0 {
		t.Fatalf("unexpected warnings for E53: %v", rep53.Warnings)
	}

	ep53NFO := filepath.Join(seasonDir, "Demo Chronicles - S01E53 - 1080p.nfo")
	ep53Thumb := filepath.Join(seasonDir, "Demo Chronicles - S01E53 - 1080p-thumb.jpg")
	nfoRaw, err := os.ReadFile(ep53NFO)
	if err != nil {
		t.Fatalf("必须生成单集 NFO (%s): %v", ep53NFO, err)
	}
	nfoStr := string(nfoRaw)
	if !strings.Contains(nfoStr, "<episodedetails>") ||
		!strings.Contains(nfoStr, "<title>星海初开</title>") ||
		!strings.Contains(nfoStr, "<season>1</season>") ||
		!strings.Contains(nfoStr, "<episode>53</episode>") ||
		!strings.Contains(nfoStr, "新入库第 53 集剧情简介") {
		t.Fatalf("单集 NFO 内容不符合预期:\n%s", nfoStr)
	}

	thumbRaw, err := os.ReadFile(ep53Thumb)
	if err != nil {
		t.Fatalf("必须生成单集封面 (%s): %v", ep53Thumb, err)
	}
	if string(thumbRaw) != string(fakeJPG) {
		t.Fatalf("单集封面字节不匹配，len=%d", len(thumbRaw))
	}

	// 校验旧 tvshow.nfo 与旧 poster.jpg 在 missingOnly 下未被覆写
	if got, _ := os.ReadFile(oldTVShowNFO); string(got) != "<tvshow><title>旧总信息</title></tvshow>" {
		t.Fatalf("旧 tvshow.nfo 不应被覆写，got=%s", string(got))
	}
	if got, _ := os.ReadFile(oldPoster); string(got) != "old-poster-bytes" {
		t.Fatalf("旧 poster.jpg 不应被覆写，got=%s", string(got))
	}

	// 2. 对已存在单集 NFO 与封面的 E52 再次以 missingOnly 刮削：严禁覆写
	if _, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath: ep52Video,
		Media:    media,
		Season:   1,
		Episodes: []int{52},
		Switches: switches,
	}); err != nil {
		t.Fatalf("ScrapeLocalMedia E52 failed: %v", err)
	}
	if got, _ := os.ReadFile(ep52NFO); string(got) != "<episodedetails><title>手动定制标题</title></episodedetails>" {
		t.Fatalf("missingOnly 模式下已存在单集 NFO 不应被覆写，got=%s", string(got))
	}
	if got, _ := os.ReadFile(ep52Thumb); string(got) != "custom-ep52-thumb" {
		t.Fatalf("missingOnly 模式下已存在单集封面不应被覆写，got=%s", string(got))
	}

	// 3. 切换为 overwrite 策略时允许更新 E52 单集 NFO 与封面
	overwriteSW := switches
	overwriteSW.EpisodeNFO = ScrapingPolicyOverwrite
	overwriteSW.EpisodeThumb = ScrapingPolicyOverwrite
	if _, err := scraper.ScrapeLocalMedia(ctx, LocalScrapeRequest{
		DestPath: ep52Video,
		Media:    media,
		Season:   1,
		Episodes: []int{52},
		Switches: overwriteSW,
	}); err != nil {
		t.Fatalf("ScrapeLocalMedia E52 overwrite failed: %v", err)
	}
	if got, _ := os.ReadFile(ep52NFO); !strings.Contains(string(got), "<title>旧集标题</title>") {
		t.Fatalf("overwrite 模式下应更新单集 NFO，got=%s", string(got))
	}
	if got, _ := os.ReadFile(ep52Thumb); string(got) != string(fakeJPG) {
		t.Fatalf("overwrite 模式下应更新单集封面")
	}
}
