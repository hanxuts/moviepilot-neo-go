package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

func TestIssue226_FullCapabilitiesTMDBTVEpisodesWiringAndCaching(t *testing.T) {
	ctx := context.Background()
	const fakeAPIKey = "0123456789abcdef0123456789abcdef"

	var season1Calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tv/22601":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":                22601,
				"name":              "星光物语",
				"original_name":     "Starlight Tale",
				"first_air_date":    "2025-01-05",
				"number_of_seasons": 2,
				"seasons": []map[string]any{
					{"season_number": 0, "name": "特别篇", "episode_count": 1},
					{"season_number": 1, "name": "第 1 季", "episode_count": 2},
					{"season_number": 2, "name": "第 2 季", "episode_count": 1},
					{"season_number": 3, "name": "缺失季", "episode_count": 1},
				},
			})
		case "/tv/22601/season/0":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 0,
				"name":          "特别篇",
				"air_date":      "2025-03-20",
				"episodes": []map[string]any{
					{"id": 9001, "season_number": 0, "episode_number": 1, "name": "SP 01", "air_date": "2025-03-20", "overview": "OVA简介", "runtime": 25},
				},
			})
		case "/tv/22601/season/1":
			season1Calls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 1,
				"name":          "第 1 季",
				"air_date":      "2025-01-05",
				"episodes": []map[string]any{
					{"id": 9101, "season_number": 1, "episode_number": 1, "name": "第 1 话", "air_date": "2025-01-05", "overview": "首集", "runtime": 24},
					{"id": 9102, "season_number": 1, "episode_number": 2, "name": "第 2 话", "air_date": "2025-01-12", "overview": "次集", "runtime": 24},
				},
			})
		case "/tv/22601/season/2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 2,
				"name":          "第 2 季",
				"air_date":      "2025-04-06",
				"episodes": []map[string]any{
					{"id": 9201, "season_number": 2, "episode_number": 1, "name": "第 1 话", "air_date": "2025-04-06", "overview": "二季首集", "runtime": 24},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"status_code": 34, "status_message": "not found"})
		}
	}))
	defer srv.Close()

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: fakeAPIKey,
		BaseURL:       srv.URL,
		Language:      "zh-CN",
		HTTPClient:    srv.Client(),
	})

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		TMDB: tmdbCli,
	})
	epGW, ok := caps.Metadata.(pluginhost.TMDBEpisodesGateway)
	if !ok || epGW == nil {
		t.Fatal("NewFullPluginCapabilities must wire TMDBEpisodesGateway on caps.Metadata")
	}

	// 1. 单季查询（season=1）+ 缓存复用校验
	s1 := 1
	resS1, err := epGW.GetTMDBTVEpisodes(ctx, 22601, &s1, "")
	if err != nil {
		t.Fatalf("GetTMDBTVEpisodes season=1 failed: %v", err)
	}
	if resS1.TMDBID != 22601 || resS1.Season == nil || *resS1.Season != 1 || len(resS1.Episodes) != 2 {
		t.Fatalf("unexpected season=1 result: %+v", resS1)
	}
	if _, err := epGW.GetTMDBTVEpisodes(ctx, 22601, &s1, ""); err != nil {
		t.Fatalf("cached GetTMDBTVEpisodes season=1 failed: %v", err)
	}
	if got := season1Calls.Load(); got != 1 {
		t.Fatalf("expected TMDB season cache hit (1 upstream call), got %d", got)
	}

	// 2. 单季查询 season=0 特别篇边界
	s0 := 0
	resS0, err := epGW.GetTMDBTVEpisodes(ctx, 22601, &s0, "")
	if err != nil {
		t.Fatalf("GetTMDBTVEpisodes season=0 failed: %v", err)
	}
	if resS0.Season == nil || *resS0.Season != 0 || len(resS0.Episodes) != 1 || resS0.Episodes[0].SeasonNumber != 0 {
		t.Fatalf("unexpected season=0 result: %+v", resS0)
	}

	// 3. 全剧多季查询（含 season=0/1/2 成功且 season=3 404 错误隔离）
	resAll, err := epGW.GetTMDBTVEpisodes(ctx, 22601, nil, "")
	if err != nil {
		t.Fatalf("GetTMDBTVEpisodes all seasons failed: %v", err)
	}
	if resAll.Name != "星光物语" || resAll.TotalSeasons != 4 || len(resAll.Seasons) != 3 || len(resAll.Episodes) != 4 {
		t.Fatalf("unexpected all seasons result: %+v", resAll)
	}
	if resAll.PartialErrors == nil || resAll.PartialErrors["3"] == "" {
		t.Fatalf("expected season 3 error isolated in partial_errors, got %+v", resAll.PartialErrors)
	}
	rawBytes, _ := json.Marshal(resAll)
	if strings.Contains(string(rawBytes), fakeAPIKey) {
		t.Fatalf("TMDB episodes response leaked API key: %s", string(rawBytes))
	}

	// 4. 查无剧集返回 ErrMetadataNotFound
	if _, err := epGW.GetTMDBTVEpisodes(ctx, 999999, nil, ""); !errors.Is(err, pluginhost.ErrMetadataNotFound) {
		t.Fatalf("expected ErrMetadataNotFound for 404 show, got %v", err)
	}

	// 5. 未配置 TMDB 凭证返回 ErrMetadataUnavailable
	unconfiguredTMDB := metadata.NewTMDBClient(metadata.TMDBConfig{BaseURL: srv.URL, HTTPClient: srv.Client()})
	capsUnconfigured := NewFullPluginCapabilities(PluginCapabilitiesDeps{TMDB: unconfiguredTMDB})
	epGW2 := capsUnconfigured.Metadata.(pluginhost.TMDBEpisodesGateway)
	if _, err := epGW2.GetTMDBTVEpisodes(ctx, 22601, &s1, ""); !errors.Is(err, pluginhost.ErrMetadataUnavailable) {
		t.Fatalf("expected ErrMetadataUnavailable when TMDB key empty, got %v", err)
	}
}

func TestIssue226_FullCapabilitiesDownloadContextWiringAndRedaction(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("open sqlite db failed: %v", err)
	}
	defer database.Close()

	const hash = "0123456789abcdef0123456789abcdef01234567"
	_, err = database.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
		Path:               "/mnt/mock-downloads/anime/Starlight.S01E13.mkv",
		Type:               "电视剧",
		Title:              "星光物语",
		Year:               "2025",
		TMDBID:             22601,
		Seasons:            "S01",
		Episodes:           "E13",
		Downloader:         "qb-primary",
		DownloadHash:       strings.ToUpper(hash),
		TorrentName:        "[Sub] Starlight - 13 [1080p] passkey=LEAKED_NAME_PASSKEY",
		TorrentDescription: "第13话 简繁日内封 https://private.example.invalid/download.php?id=88&passkey=LEAKED_PK&token=LEAKED_TK authkey=LEAKED_AK",
		TorrentSite:        "https://private.example.invalid",
		Username:           "alice",
		Channel:            "subscribe",
		Date:               "2025-04-06 21:30:00",
	})
	if err != nil {
		t.Fatalf("InsertDownloadHistory failed: %v", err)
	}

	caps := NewFullPluginCapabilities(PluginCapabilitiesDeps{
		DB: database,
	})
	if caps.DownloadContext == nil {
		t.Fatal("NewFullPluginCapabilities must wire caps.DownloadContext")
	}

	// 小写查询匹配大写存储记录
	got, err := caps.DownloadContext.GetDownloadContext(ctx, hash)
	if err != nil {
		t.Fatalf("GetDownloadContext failed: %v", err)
	}
	rawBytes, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	rawJSON := string(rawBytes)
	for _, forbidden := range []string{
		"/mnt/mock-downloads",
		"qb-primary",
		"private.example.invalid",
		"download.php",
		"LEAKED_NAME_PASSKEY",
		"LEAKED_PK",
		"LEAKED_TK",
		"LEAKED_AK",
		"alice",
	} {
		if strings.Contains(rawJSON, forbidden) {
			t.Fatalf("download context JSON leaked forbidden string %q: %s", forbidden, rawJSON)
		}
	}
	if got.Title != "星光物语" || got.TMDBID != 22601 || got.Seasons != "S01" || got.Episodes != "E13" || got.Date != "2025-04-06 21:30:00" || got.CreatedAt != "2025-04-06 21:30:00" {
		t.Fatalf("unexpected download context fields: %+v", got)
	}

	// 未命中返回 ErrDownloadContextNotFound
	if _, err := caps.DownloadContext.GetDownloadContext(ctx, "ffffffffffffffffffffffffffffffffffffffff"); !errors.Is(err, pluginhost.ErrDownloadContextNotFound) {
		t.Fatalf("expected ErrDownloadContextNotFound, got %v", err)
	}
}
