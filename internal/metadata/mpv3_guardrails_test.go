package metadata

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestMPv3Guardrail_ExplicitTMDBIDCrossTypeDisambiguation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/3/movie/99901"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             99901,
				"title":          "魔法少女剧场版",
				"original_title": "Magical Girl Movie",
				"release_date":   "2025-07-01",
			})
		case strings.HasPrefix(r.URL.Path, "/3/tv/99901"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             99901,
				"name":           "完全无关的剧集",
				"original_name":  "Unrelated TV Series",
				"first_air_date": "2018-01-01",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmdb := NewTMDBClient(TMDBConfig{APIKeyOrToken: "test-key", BaseURL: srv.URL + "/3"})
	agg := NewAggregator(AggregatorConfig{TMDB: tmdb})
	defer agg.Close()

	// 场景：文件名带 {tmdbid=99901} 且因含「第2话」被词法猜成 TV（TypeFromLexicalHint=true），
	// 但标题与年份匹配 Movie 99901，双路探测应按标题+年份打分选出电影而非误选 TV。
	res, err := agg.Scrape(context.Background(), ScrapeQuery{
		TMDBID:              99901,
		Title:               "魔法少女剧场版",
		Year:                "2025",
		MediaType:           domain.MediaTypeTV,
		TypeFromLexicalHint: true,
		Episode:             2,
		RecognizeMode:       true,
	})
	if err != nil || res == nil || res.Media == nil {
		t.Fatalf("Scrape 失败: res=%+v err=%v", res, err)
	}
	if res.Media.Type != domain.MediaTypeMovie {
		t.Fatalf("显式 TMDBID 词法误猜时应双路消歧选出 Movie，实际 Type=%q Title=%q", res.Media.Type, res.Media.Title)
	}

	// 若用户/锚点显式指定 type=tv（TypeFromLexicalHint=false），则尊重显式类型直接走 TV
	resExplicit, err := agg.Scrape(context.Background(), ScrapeQuery{
		TMDBID:              99901,
		Title:               "魔法少女剧场版",
		Year:                "2025",
		MediaType:           domain.MediaTypeTV,
		TypeFromLexicalHint: false,
		ForceRefresh:        true,
	})
	if err != nil || resExplicit == nil || resExplicit.Media == nil {
		t.Fatalf("显式类型 Scrape 失败: err=%v", err)
	}
	if resExplicit.Media.Type != domain.MediaTypeTV {
		t.Fatalf("显式指定 MediaType=TV 时不应改写为 Movie，实际 %q", resExplicit.Media.Type)
	}
}

func TestMPv3Guardrail_SplitRecognizeCacheAndYearMismatchGuard(t *testing.T) {
	// 1. 正负缓存物理分池：灌入大量负缓存条目不应挤出正缓存
	rc := newRecognizeCacheWithCap(4)
	defer func() {
		rc.pos.close()
		rc.neg.close()
	}()
	rc.set("pos-1", &ScrapeResult{Media: &domain.MediaInfo{TMDBID: 101, Title: "KeepMe"}}, time.Hour)
	for i := 0; i < 120; i++ {
		rc.set("neg-"+string(rune('a'+i%26))+string(rune('0'+i/26)), nil, time.Minute)
	}
	got, hit := rc.get("pos-1")
	if !hit || got == nil || got.Media.TMDBID != 101 {
		t.Fatalf("负缓存风暴不应挤出正缓存 pos-1，实际 hit=%v got=%+v", hit, got)
	}

	// ClearNegative 仅清负池保正池
	rc.set("neg-check", nil, time.Minute)
	rc.clearNegative()
	if _, negHit := rc.get("neg-check"); negHit {
		t.Fatalf("clearNegative 后负缓存应已清空")
	}
	if got2, posHit := rc.get("pos-1"); !posHit || got2 == nil {
		t.Fatalf("clearNegative 不应影响正缓存 pos-1")
	}

	// 2. 纯名识别异年写保护：2024 查出 1995 老电影不得写入 24h 正缓存
	ctx := context.Background()
	oldMovie := &domain.MediaInfo{TMDBID: 555, Type: domain.MediaTypeMovie, Title: "Ghost", Year: "1995"}
	if ok, reason := shouldWriteRecognizePosCacheForQuery(true, false, ScrapeQuery{Title: "Ghost", Year: "2024"}, oldMovie, nil, nil, ctx); ok || reason != "year_mismatch" {
		t.Fatalf("纯名异年电影应拒绝写入 24h 正缓存，实际 ok=%v reason=%q", ok, reason)
	}
	// 显式 TMDBID 指定时放行
	if ok, _ := shouldWriteRecognizePosCacheForQuery(true, false, ScrapeQuery{TMDBID: 555, Title: "Ghost", Year: "2024"}, oldMovie, nil, nil, ctx); !ok {
		t.Fatalf("显式 TMDBID 指定时应允许写入正缓存")
	}
	// TV 续季 S02 晚于首播年应放行
	tvShow := &domain.MediaInfo{TMDBID: 666, Type: domain.MediaTypeTV, Title: "LongShow", Year: "2020"}
	if ok, reason := shouldWriteRecognizePosCacheForQuery(true, false, ScrapeQuery{Title: "LongShow", Year: "2024", Season: 2}, tvShow, nil, nil, ctx); !ok {
		t.Fatalf("TV 续季跨年应允许写入正缓存，实际 reason=%q", reason)
	}
}

func TestMPv3Guardrail_TMDBFindSeasonFallbackAndEpisodeGroupMergeOrder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/3/find/tt9999001":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"movie_results": []any{},
				"tv_results":    []any{},
				"tv_season_results": []map[string]any{
					{
						"id":            7001,
						"show_id":       424242,
						"season_number": 2,
						"name":          "Season 2",
						"air_date":      "2025-04-01",
					},
				},
			})
		case "/3/tv/episode_group/grp-merge-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"groups": []map[string]any{
					{
						"order": 1,
						"name":  "Season 1",
						"episodes": []map[string]any{
							{"id": 11, "order": 0, "name": "Part A", "overview": "First half", "air_date": "2025-01-02", "runtime": 24},
							{"id": 12, "order": 0, "name": "Part B", "overview": "Second half", "air_date": "2025-01-01", "runtime": 24},
							{"id": 13, "order": 1, "name": "Ep 2", "overview": "Next ep", "air_date": "2025-01-08", "runtime": 25},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmdb := NewTMDBClient(TMDBConfig{APIKeyOrToken: "test-key", BaseURL: srv.URL + "/3"})
	defer tmdb.Close()

	// 1. /find tv_season_results 回退提取 show_id
	found, err := tmdb.FindByExternalID(context.Background(), "tt9999001", "imdb_id")
	if err != nil || found == nil {
		t.Fatalf("FindByExternalID 失败: found=%+v err=%v", found, err)
	}
	if found.TMDBID != 424242 || found.Type != domain.MediaTypeTV || found.Season != 2 {
		t.Fatalf("tv_season_results 回退结果异常: %+v", found)
	}

	// 2. episode_group 同 order 分桶合并并连续重编 1..N
	eps, err := tmdb.GetEpisodeGroupCalendar(context.Background(), "grp-merge-1")
	if err != nil {
		t.Fatalf("GetEpisodeGroupCalendar 失败: %v", err)
	}
	if len(eps) != 2 {
		t.Fatalf("同 order 两集应合并为 1 逻辑集，期望总计 2 集，实际 %d: %+v", len(eps), eps)
	}
	if eps[0].Episode != 1 || eps[0].Name != "Part A / Part B" || eps[0].AirDate != "2025-01-01" || eps[0].Runtime != 48 {
		t.Fatalf("第 1 逻辑集合并字段不符: %+v", eps[0])
	}
	if eps[1].Episode != 2 || eps[1].AbsoluteIndex != 2 || eps[1].Name != "Ep 2" {
		t.Fatalf("第 2 逻辑集编号不符: %+v", eps[1])
	}
}
