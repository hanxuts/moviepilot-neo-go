package chain

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

func TestDispatchDownload_BEP52Hybrid_QB520_HistoryAndDedup(t *testing.T) {
	ctx := context.Background()

	hybridBytes, err := downloader.BencodeEncode(map[string]any{
		"announce": "https://tracker.example.test/announce",
		"info": map[string]any{
			"file tree": map[string]any{
				"Hybrid.Film.2026.2160p.mkv": map[string]any{
					"": map[string]any{
						"length":      int64(4194304),
						"pieces root": strings.Repeat("x", 32),
					},
				},
			},
			"length":       int64(4194304),
			"meta version": int64(2),
			"name":         "Hybrid.Film.2026.2160p.mkv",
			"piece length": int64(262144),
			"pieces":       strings.Repeat("y", 20),
		},
	})
	if err != nil {
		t.Fatalf("encode hybrid torrent: %v", err)
	}
	hashes, err := downloader.ComputeTorrentInfoHashes(hybridBytes)
	if err != nil {
		t.Fatalf("compute hybrid hashes: %v", err)
	}
	if hashes.V1 == "" || hashes.V2Truncated == "" || hashes.V1 == hashes.V2Truncated {
		t.Fatalf("无效 Hybrid 样本: %+v", hashes)
	}

	torrentSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-bittorrent")
		_, _ = w.Write(hybridBytes)
	}))
	defer torrentSrv.Close()

	// 模拟真实 qBittorrent 5.2.0：接收 BEP-52 Hybrid 种子并以 v2 truncated hash 索引返回
	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/add":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"failure_count":     0,
				"pending_count":     0,
				"success_count":     1,
				"added_torrent_ids": []string{hashes.V2Truncated},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer qbSrv.Close()

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "bep52_hybrid.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	_, err = database.Exec(ctx, `
		INSERT INTO subscribe (id, name, year, type, tmdbid, state)
		VALUES (52, 'Hybrid 示例电影', '2026', '电影', 520001, 'R')`)
	if err != nil {
		t.Fatalf("插入订阅记录失败: %v", err)
	}

	qbCfg := downloader.InstanceConfig{
		Name: "qb-520", Type: downloader.TypeQBittorrent, Host: qbSrv.URL,
		Username: "admin", Password: "pwd", Default: true, Enabled: true,
	}
	qbClient, err := downloader.NewQBittorrentClient(qbCfg, qbSrv.Client())
	if err != nil {
		t.Fatal(err)
	}
	mgr := downloader.NewMultiManager(nil)
	mgr.RegisterDriver(qbCfg, qbClient)

	adapter := NewDownloaderDispatcherAdapter(mgr).WithHistoryDB(database).WithHTTPClient(torrentSrv.Client())
	sub := &SubscribeRecord{
		ID:       52,
		Name:     "Hybrid 示例电影",
		Year:     "2026",
		Type:     domain.MediaTypeMovie,
		TMDBID:   520001,
		SavePath: "/downloads/movies",
		Username: "admin",
	}

	gotHash, err := adapter.DispatchDownload(ctx, sub, domain.TorrentInfo{
		SiteName:  "ExampleSite",
		Title:     "Hybrid.Film.2026.2160p",
		Enclosure: torrentSrv.URL + "/hybrid.torrent",
	}, "qb-520")
	if err != nil {
		t.Fatalf("BEP-52 Hybrid 订阅推送失败: %v", err)
	}
	if gotHash != hashes.V2Truncated {
		t.Fatalf("订阅分发必须返回并落库 qB 实际索引 hash=%s，实际=%s", hashes.V2Truncated, gotHash)
	}

	// 验证 downloadhistory 精确写入了 v2 truncated hash 且关联正确 TMDBID
	histMap, err := database.GetDownloadHistoryByHashes(ctx, []string{hashes.V2Truncated})
	if err != nil {
		t.Fatal(err)
	}
	hist, ok := histMap[hashes.V2Truncated]
	if !ok || hist.TMDBID != 520001 {
		t.Fatalf("downloadhistory 应记录 v2 truncated hash 且关联 TMDBID=520001，实际=%+v", histMap)
	}

	// 验证跨作品冲突检测：另一 TMDB 订阅尝试推送同一 Hybrid 种子时，能通过多候选 hash 命中已落库的 v2 truncated hash
	otherSub := &SubscribeRecord{
		ID:       53,
		Name:     "另一部电影",
		Year:     "2026",
		Type:     domain.MediaTypeMovie,
		TMDBID:   520999,
		SavePath: "/downloads/movies",
		Username: "admin",
	}
	if _, err := adapter.DispatchDownload(ctx, otherSub, domain.TorrentInfo{
		SiteName:  "ExampleSite",
		Title:     "Hybrid.Film.2026.2160p",
		Enclosure: torrentSrv.URL + "/hybrid.torrent",
	}, "qb-520"); err == nil || !strings.Contains(err.Error(), "已归属另一作品") {
		t.Fatalf("跨作品重复推送同一 Hybrid 种子应命中 v2 truncated 冲突拦截，实际 err=%v", err)
	}

	// 写入成功整理历史（按 qB 实际索引的 v2 truncated hash）后，同作品再次推送应命中已整理查重
	_, err = database.Exec(ctx, `
		INSERT INTO transferhistory (src, dest, mode, type, title, year, tmdbid, status, download_hash)
		VALUES ('/downloads/movies/Hybrid.Film.2026.2160p.mkv', '/media/movies/Hybrid.mkv', 'copy', '电影', 'Hybrid 示例电影', '2026', 520001, 1, ?)`,
		hashes.V2Truncated)
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.DispatchDownload(ctx, sub, domain.TorrentInfo{
		SiteName:  "ExampleSite",
		Title:     "Hybrid.Film.2026.2160p",
		Enclosure: torrentSrv.URL + "/hybrid.torrent",
	}, "qb-520")
	if !errors.Is(err, ErrTorrentEpisodesAlreadyCovered) {
		t.Fatalf("已整理入库的 Hybrid 种子再次推送应被多候选 hash 查重拦截，实际 err=%v", err)
	}
}
