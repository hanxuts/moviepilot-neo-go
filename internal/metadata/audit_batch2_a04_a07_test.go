package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestA04_RecognizeFallbackWithoutTMDBIDDoesNotPoison24hPosCache(t *testing.T) {
	ctx := context.Background()
	var tmdbDown atomic.Bool
	tmdbDown.Store(true)
	var tmdbCalls atomic.Int32

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tmdbCalls.Add(1)
		if tmdbDown.Load() {
			http.Error(w, "upstream gateway timeout", http.StatusGatewayTimeout)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/3/search/movie"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"id":             778899,
						"title":          "星际航路",
						"original_title": "Star Route",
						"release_date":   "2025-05-01",
						"vote_average":   8.5,
					},
				},
			})
		case r.URL.Path == "/3/movie/778899":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             778899,
				"title":          "星际航路",
				"original_title": "Star Route",
				"release_date":   "2025-05-01",
				"overview":       "TMDB 正常恢复后的权威详情",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbSrv.Close()

	doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/search"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"subjects": map[string]any{
					"items": []map[string]any{
						{
							"target_id": "36000001",
							"target": map[string]any{
								"id":    "36000001",
								"title": "星际航路",
								"year":  "2025",
								"type":  "movie",
							},
						},
					},
				},
			})
		case strings.Contains(r.URL.Path, "/subject/36000001"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    "36000001",
				"title": "星际航路",
				"year":  "2025",
				"type":  "movie",
				"intro": "豆瓣降级条目",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer doubanSrv.Close()

	tmdbCli := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "mock-token",
		BaseURL:       tmdbSrv.URL + "/3",
		HTTPClient:    tmdbSrv.Client(),
	})
	doubanCli := NewDoubanClient(DoubanConfig{
		RexxarBaseURL: doubanSrv.URL,
		WebBaseURL:    doubanSrv.URL,
		HTTPClient:    doubanSrv.Client(),
	})
	agg := NewAggregator(AggregatorConfig{
		TMDB:     tmdbCli,
		Douban:   doubanCli,
		Priority: []string{SourceTMDB, SourceDouban},
	})
	t.Cleanup(agg.Close)

	q := ScrapeQuery{
		Title:         "星际航路",
		Year:          "2025",
		MediaType:     domain.MediaTypeMovie,
		RecognizeMode: true,
	}

	// 1. TMDB 故障 504 时降级到豆瓣（无 TMDBID）：允许本次返回降级结果，但严禁写入 24h recogCache
	res1, err := agg.Scrape(ctx, q)
	if err != nil {
		t.Fatalf("TMDB 故障降级到豆瓣应成功返回，实际 err=%v", err)
	}
	if res1.Media == nil || res1.Media.TMDBID != 0 {
		t.Fatalf("降级阶段不应包含 TMDBID，实际=%+v", res1.Media)
	}

	// 2. TMDB 恢复后立即再次查询：不得被 24h 缓存锁死在 TMDBID=0，必须重新命中 TMDB 拿到 778899
	tmdbDown.Store(false)
	res2, err := agg.Scrape(ctx, q)
	if err != nil {
		t.Fatalf("TMDB 恢复后再次识别失败: %v", err)
	}
	if res2.Media == nil || res2.Media.TMDBID != 778899 {
		t.Fatalf("TMDB 恢复后应拿到 TMDBID=778899（不能被故障降级缓存污染），实际=%+v", res2.Media)
	}

	// 3. 拿到权威 TMDBID 后应正常写入 24h 正缓存，第三次查询零 TMDB 请求直接命中缓存
	callsAfterRecover := tmdbCalls.Load()
	res3, err := agg.Scrape(ctx, q)
	if err != nil || res3.Media == nil || res3.Media.TMDBID != 778899 {
		t.Fatalf("第三次查询应命中正缓存，err=%v media=%+v", err, res3)
	}
	if tmdbCalls.Load() != callsAfterRecover {
		t.Fatalf("正常命中 TMDB 权威结果后应写入 24h 正缓存，期望不再请求 TMDB，before=%d after=%d", callsAfterRecover, tmdbCalls.Load())
	}

	// 4. 守卫函数单测：无任何权威 ID 的残缺结果严禁写入 24h 正缓存
	if shouldWriteRecognizePosCache(true, false, &domain.MediaInfo{Title: "OnlyTitle"}, nil, ctx) {
		t.Fatalf("缺失全部权威外部 ID 的残缺结果不应允许写入 24h 正缓存")
	}
}

func TestA07_LocalScraperSkipsPlaceholderSeasonAndEpisodeNFOOnTMDBFailure(t *testing.T) {
	ctx := context.Background()
	var failSeason atomic.Bool
	failSeason.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/3/tv/910001/season/1":
			if failSeason.Load() {
				http.Error(w, "upstream timeout", http.StatusGatewayTimeout)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":            11001,
				"season_number": 1,
				"name":          "第一季：启航",
				"overview":      "完整的第一季剧情简介",
				"air_date":      "2025-01-10",
				"episodes": []map[string]any{
					{
						"id":             22001,
						"episode_number": 1,
						"season_number":  1,
						"name":           "星门开启",
						"overview":       "第一集完整剧情介绍",
						"air_date":       "2025-01-10",
						"vote_average":   8.9,
						"runtime":        48,
					},
				},
			})
		case r.URL.Path == "/3/tv/910001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             910001,
				"name":           "星海纪元",
				"original_name":  "Star Sea Era",
				"first_air_date": "2025-01-10",
				"overview":       "剧集主简介",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmdbCli := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "mock-token",
		BaseURL:       srv.URL + "/3",
		ImageBaseURL:  srv.URL + "/img",
		HTTPClient:    srv.Client(),
	})

	scraper := NewLocalScraper(LocalScraperDeps{TMDB: tmdbCli})
	root := t.TempDir()
	seasonDir := filepath.Join(root, "星海纪元 (2025)", "Season 01")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	epFile := filepath.Join(seasonDir, "星海纪元 - S01E01.mkv")
	if err := os.WriteFile(epFile, []byte("mock-video"), 0o644); err != nil {
		t.Fatal(err)
	}

	switches := ScrapingSwitches{
		TVNFO:        ScrapingPolicyMissingOnly,
		EpisodeNFO:   ScrapingPolicyMissingOnly,
		TVPoster:     ScrapingPolicySkip,
		TVBackdrop:   ScrapingPolicySkip,
		TVLogo:       ScrapingPolicySkip,
		SeasonPoster: ScrapingPolicySkip,
		EpisodeThumb: ScrapingPolicySkip,
	}
	req := LocalScrapeRequest{
		DestPath: epFile,
		Media: &domain.MediaInfo{
			Type:        domain.MediaTypeTV,
			TMDBID:      910001,
			Title:       "星海纪元",
			Year:        "2025",
			Overview:    "剧集主简介",
			ReleaseDate: "2025-01-10",
			Extra:       map[string]any{"cast": []any{map[string]any{"name": "Actor A"}}},
		},
		Season:    1,
		HasSeason: true,
		Episodes:  []int{1},
		Switches:  switches,
	}

	// 1. TMDB 分季/单集超时失败：不得写入占位 season.nfo 与单集 NFO，并应产出明确 warning
	rep1, err := scraper.ScrapeLocalMedia(ctx, req)
	if err != nil {
		t.Fatalf("ScrapeLocalMedia failed: %v", err)
	}
	seasonNFO := filepath.Join(seasonDir, "season.nfo")
	epNFO := filepath.Join(seasonDir, "星海纪元 - S01E01.nfo")
	if _, err := os.Stat(seasonNFO); !os.IsNotExist(err) {
		t.Fatalf("TMDB 分季超时失败时绝不能写入占位 season.nfo，避免锁死 missingOnly")
	}
	if _, err := os.Stat(epNFO); !os.IsNotExist(err) {
		t.Fatalf("TMDB 单集超时失败时绝不能写入占位单集 NFO，避免锁死 missingOnly")
	}
	if len(rep1.Warnings) == 0 {
		t.Fatalf("TMDB 分季/单集失败跳过落盘时应记录明确 warning")
	}

	// 2. TMDB 恢复后在相同 missingOnly 策略下重新刮削：应成功补写完整 season.nfo 与单集 NFO
	failSeason.Store(false)
	if _, err := scraper.ScrapeLocalMedia(ctx, req); err != nil {
		t.Fatalf("TMDB 恢复后 ScrapeLocalMedia 失败: %v", err)
	}
	seasonRaw, err := os.ReadFile(seasonNFO)
	if err != nil {
		t.Fatalf("TMDB 恢复后 missingOnly 应成功补刮 season.nfo: %v", err)
	}
	if !strings.Contains(string(seasonRaw), "第一季：启航") {
		t.Fatalf("补刮的 season.nfo 应包含完整季标题，实际=%s", string(seasonRaw))
	}
	epRaw, err := os.ReadFile(epNFO)
	if err != nil {
		t.Fatalf("TMDB 恢复后 missingOnly 应成功补刮单集 NFO: %v", err)
	}
	if !strings.Contains(string(epRaw), "星门开启") || !strings.Contains(string(epRaw), "22001") {
		t.Fatalf("补刮的单集 NFO 应包含真实单集标题与单集 TMDB ID，实际=%s", string(epRaw))
	}
}
