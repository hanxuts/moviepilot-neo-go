package pluginsdk

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func startMockHostUDS(t *testing.T, handler http.Handler) (string, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "mp-226-*")
	if err != nil {
		t.Fatalf("mkdirtemp failed: %v", err)
	}
	sockPath := filepath.Join(dir, "h.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = os.RemoveAll(dir)
		t.Fatalf("listen unix failed: %v", err)
	}
	srv := &http.Server{Handler: handler}
	go func() { _ = srv.Serve(ln) }()
	return sockPath, func() {
		_ = srv.Close()
		_ = ln.Close()
		_ = os.RemoveAll(dir)
	}
}

func TestIssue226_HookPermissionModelUnchanged(t *testing.T) {
	// Owner 拍板红线：绝不新增 hook:episode.remap 权限项，保留 manifest.hooks 现有机制。
	if IsValidPermission("hook:episode.remap") {
		t.Fatal("hook:episode.remap must NOT be registered as a permission")
	}
	if !IsKnownHook(HookEpisodeRemap) {
		t.Fatal("episode.remap must remain a known hook")
	}
}

func TestIssue226_HostClientTMDBTVEpisodesAndDownloadContext(t *testing.T) {
	ctx := context.Background()
	const validToken = "sdk-test-token-226"

	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/metadata/tmdb/tv/", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderPluginToken) != validToken {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "缺少 metadata:read 权限"})
			return
		}
		if r.URL.Path == "/host/v1/metadata/tmdb/tv/404/episodes" {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "未找到对应元数据条目"})
			return
		}
		if r.URL.Path != "/host/v1/metadata/tmdb/tv/22601/episodes" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		q := r.URL.Query()
		if q.Get("season") == "0" {
			s0 := 0
			_ = json.NewEncoder(w).Encode(TMDBTVEpisodesResponse{
				TMDBID:       22601,
				Season:       &s0,
				TotalSeasons: 1,
				Seasons: []TMDBSeasonEpisodes{{
					SeasonNumber: 0,
					Name:         "Specials",
					EpisodeCount: 1,
					Episodes: []TMDBEpisodeItem{{
						ID:            10,
						SeasonNumber:  0,
						EpisodeNumber: 1,
						Name:          "OVA (" + q.Get("language") + ")",
						AirDate:       "2025-03-01",
						Runtime:       24,
					}},
				}},
				Episodes: []TMDBEpisodeItem{{
					ID:            10,
					SeasonNumber:  0,
					EpisodeNumber: 1,
					Name:          "OVA (" + q.Get("language") + ")",
					AirDate:       "2025-03-01",
					Runtime:       24,
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(TMDBTVEpisodesResponse{
			TMDBID:       22601,
			Name:         "Starlight",
			TotalSeasons: 2,
			Seasons: []TMDBSeasonEpisodes{
				{SeasonNumber: 1, EpisodeCount: 1, Episodes: []TMDBEpisodeItem{{SeasonNumber: 1, EpisodeNumber: 1, Name: "E1", AirDate: "2025-01-05"}}},
				{SeasonNumber: 2, EpisodeCount: 1, Episodes: []TMDBEpisodeItem{{SeasonNumber: 2, EpisodeNumber: 1, Name: "E1", AirDate: "2025-04-06"}}},
			},
			Episodes: []TMDBEpisodeItem{
				{SeasonNumber: 1, EpisodeNumber: 1, Name: "E1", AirDate: "2025-01-05"},
				{SeasonNumber: 2, EpisodeNumber: 1, Name: "E1", AirDate: "2025-04-06"},
			},
		})
	})

	mux.HandleFunc("/host/v1/download/context", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderPluginToken) != validToken {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "缺少 downloader:read 权限"})
			return
		}
		h := r.URL.Query().Get("hash")
		if h == "missinghash" {
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(APIResponse{Success: false, Message: "未找到对应下载上下文记录"})
			return
		}
		_ = json.NewEncoder(w).Encode(DownloadContextResponse{
			DownloadHash:       h,
			Title:              "Starlight",
			Year:               "2025",
			Type:               "电视剧",
			TMDBID:             22601,
			Seasons:            "S01",
			Episodes:           "E13",
			TorrentName:        "[Sub] Starlight - 13.mkv",
			TorrentDescription: "第13话",
			Date:               "2025-04-06 20:00:00",
			CreatedAt:          "2025-04-06 20:00:00",
		})
	})

	sockPath, cleanup := startMockHostUDS(t, mux)
	defer cleanup()

	cli := NewHostClient(sockPath, validToken)

	// 1. GetTMDBTVEpisodes 客户端本地参数校验
	if _, err := cli.GetTMDBTVEpisodes(ctx, 0, nil); err == nil {
		t.Fatal("expected error for tmdbID=0")
	}
	neg := -1
	if _, err := cli.GetTMDBTVEpisodes(ctx, 22601, &neg); err == nil {
		t.Fatal("expected error for negative season")
	}

	// 2. GetTMDBTVEpisodes 全剧与 season=0 + language 正常解析
	allRes, err := cli.GetTMDBTVEpisodes(ctx, 22601, nil)
	if err != nil {
		t.Fatalf("GetTMDBTVEpisodes all failed: %v", err)
	}
	if allRes.Name != "Starlight" || len(allRes.Seasons) != 2 || len(allRes.Episodes) != 2 {
		t.Fatalf("unexpected all episodes response: %+v", allRes)
	}

	s0 := 0
	s0Res, err := cli.GetTMDBTVEpisodesWithLanguage(ctx, 22601, &s0, "ja-JP")
	if err != nil {
		t.Fatalf("GetTMDBTVEpisodesWithLanguage failed: %v", err)
	}
	if s0Res.Season == nil || *s0Res.Season != 0 || len(s0Res.Episodes) != 1 || s0Res.Episodes[0].Name != "OVA (ja-JP)" {
		t.Fatalf("unexpected season=0 response: %+v", s0Res)
	}

	// 3. GetTMDBTVEpisodes 404 与 403 错误传播
	if _, err := cli.GetTMDBTVEpisodes(ctx, 404, nil); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("expected 404 error, got %v", err)
	}
	deniedCli := NewHostClient(sockPath, "wrong-token")
	if _, err := deniedCli.GetTMDBTVEpisodes(ctx, 22601, nil); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden, got %v", err)
	}

	// 4. GetDownloadContext 参数校验、正常解析、404 与 403 错误传播
	if _, err := cli.GetDownloadContext(ctx, "   "); err == nil {
		t.Fatal("expected error for empty hash")
	}
	dlRes, err := cli.GetDownloadContext(ctx, "abcdef1234567890")
	if err != nil {
		t.Fatalf("GetDownloadContext failed: %v", err)
	}
	if dlRes.DownloadHash != "abcdef1234567890" || dlRes.Title != "Starlight" || dlRes.TMDBID != 22601 {
		t.Fatalf("unexpected DownloadContextResponse: %+v", dlRes)
	}
	if _, err := cli.GetDownloadContext(ctx, "missinghash"); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("expected 404 error for missing hash, got %v", err)
	}
	if _, err := deniedCli.GetDownloadContext(ctx, "abcdef1234567890"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for GetDownloadContext, got %v", err)
	}
}
