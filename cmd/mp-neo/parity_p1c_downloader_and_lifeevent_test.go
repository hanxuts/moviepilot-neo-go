package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

func TestParityP1C_D402_LoadDownloadersDownloadRootAndCleanup(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dlRoot := filepath.Join(tmpDir, "downloads")
	dlMovies := filepath.Join(dlRoot, "movies")
	dlTV := filepath.Join(dlRoot, "tv")
	libRoot := filepath.Join(tmpDir, "library")
	for _, p := range []string{dlMovies, dlTV, libRoot} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "p1c_d402.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	_ = database.SetConfig(ctx, "Directories", []any{
		map[string]any{"name": "d-movies", "storage": "local", "download_path": dlMovies, "library_storage": "local", "library_path": libRoot},
		map[string]any{"name": "d-tv", "storage": "local", "download_path": dlTV, "library_storage": "local", "library_path": libRoot},
	})

	// 搭建最小 qB Mock，用于验证 loadDownloadersFromDB 装配 DownloadRoot 后删种真实激活 CleanupEmptyDirTree
	const qbHash = "1111222233334444555566667777888899990000"
	jobSubDir := filepath.Join(dlMovies, "Example.Movie.2025", "Nested")
	if err := os.MkdirAll(jobSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid-d402"})
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"hash":         qbHash,
					"name":         "Example.Movie.2025",
					"save_path":    "/remote-dl/movies",
					"content_path": "/remote-dl/movies/Example.Movie.2025/Nested",
				},
			})
		case "/api/v2/torrents/delete":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer qbSrv.Close()

	_ = database.SetConfig(ctx, "Downloaders", []any{
		// 1. 通过 path_mapping + Directories 多下载目录推导公共安全根 dlRoot
		map[string]any{
			"name":    "qb-auto",
			"type":    "qbittorrent",
			"enabled": true,
			"default": true,
			"config": map[string]any{
				"host":         qbSrv.URL,
				"save_path":    "/remote-dl/movies",
				"path_mapping": []any{[]any{"/remote-dl", dlRoot}},
			},
		},
		// 2. 非法显式 download_root（媒体库根或 "/"）必须被安全边界拦截（DownloadRoot 置空）
		map[string]any{
			"name":    "qb-unsafe-lib",
			"type":    "qbittorrent",
			"enabled": true,
			"config": map[string]any{
				"host":          qbSrv.URL,
				"download_root": libRoot,
			},
		},
		map[string]any{
			"name":    "qb-unsafe-slash",
			"type":    "qbittorrent",
			"enabled": true,
			"config": map[string]any{
				"host":          qbSrv.URL,
				"download_root": "/",
			},
		},
		// 3. 含媒体库根的公共祖先 tmpDir 绝不可被设为 DownloadRoot
		map[string]any{
			"name":    "qb-unsafe-ancestor",
			"type":    "qbittorrent",
			"enabled": true,
			"config": map[string]any{
				"host":          qbSrv.URL,
				"download_root": tmpDir,
			},
		},
	})

	mgr := downloader.NewMultiManager(nil)
	loadDownloadersFromDB(ctx, database, mgr, nil)

	cfgAuto, ok := mgr.GetConfig("qb-auto")
	if !ok {
		t.Fatal("qb-auto 未注册")
	}
	if cfgAuto.DownloadRoot != dlRoot {
		t.Fatalf("qb-auto DownloadRoot 期望 %q，实际 %q", dlRoot, cfgAuto.DownloadRoot)
	}
	for _, unsafeName := range []string{"qb-unsafe-lib", "qb-unsafe-slash", "qb-unsafe-ancestor"} {
		cfg, ok := mgr.GetConfig(unsafeName)
		if !ok {
			t.Fatalf("%s 未注册", unsafeName)
		}
		if cfg.DownloadRoot != "" {
			t.Fatalf("%s 命中非法边界，DownloadRoot 必须为空，实际 %q", unsafeName, cfg.DownloadRoot)
		}
	}

	// 真实调用 RemoveTorrents(deleteFiles=true) 验证内建 CleanupEmptyDirTree 生效并止步于 dlRoot
	drv, err := mgr.Get("qb-auto")
	if err != nil {
		t.Fatalf("mgr.Get(qb-auto) failed: %v", err)
	}
	delRes, err := drv.RemoveTorrents(ctx, []string{qbHash}, true)
	if err != nil {
		t.Fatalf("RemoveTorrents failed: %v", err)
	}
	if delRes.RemovedDirs < 2 {
		t.Fatalf("期望 CleanupEmptyDirTree 回收空子目录（>=2），实际=%+v", delRes)
	}
	if _, err := os.Stat(jobSubDir); !os.IsNotExist(err) {
		t.Fatalf("空任务子目录应已回收: %s", jobSubDir)
	}
	if _, err := os.Stat(dlRoot); err != nil {
		t.Fatalf("DownloadRoot 本身绝不可被删除: %v", err)
	}
}

func TestParityP1C_D402_MixedMonitorTypeDownloadRootIsolation(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	mediaBase := filepath.Join(tmpDir, "media")
	dlRoot := filepath.Join(mediaBase, "downloads")
	watchSrc := filepath.Join(mediaBase, "watch_src")
	libRoot := filepath.Join(mediaBase, "library")
	for _, p := range []string{dlRoot, watchSrc, libRoot} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "p1c_d402_mix.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	// 场景 1：混合 monitor_type=downloader (/media/downloads) + monitor_type=monitor (/media/watch_src) + 媒体库 (/media/library)
	_ = database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":            "dl-rule",
			"monitor_type":    "downloader",
			"storage":         "local",
			"download_path":   dlRoot,
			"library_storage": "local",
			"library_path":    libRoot,
		},
		map[string]any{
			"name":            "watch-rule",
			"monitor_type":    "monitor",
			"storage":         "local",
			"download_path":   watchSrc,
			"library_storage": "local",
			"library_path":    libRoot,
		},
	})
	_ = database.SetConfig(ctx, "Downloaders", []any{
		map[string]any{
			"name":    "qb-mix",
			"type":    "qbittorrent",
			"enabled": true,
			"default": true,
			"config": map[string]any{
				"host": "http://127.0.0.1:18080",
			},
		},
	})

	mgr := downloader.NewMultiManager(nil)
	loadDownloadersFromDB(ctx, database, mgr, nil)
	cfg, ok := mgr.GetConfig("qb-mix")
	if !ok {
		t.Fatal("qb-mix 未注册")
	}
	if cfg.DownloadRoot != dlRoot {
		t.Fatalf("混合 monitor_type 场景下 DownloadRoot 必须精准命中 %q，绝不可被 monitor 规则污染退化为空，实际=%q", dlRoot, cfg.DownloadRoot)
	}

	// 场景 2：多个 downloader 子目录 (/media/downloads/movies + /media/downloads/tv) + monitor (/media/watch_src)
	dlMovies := filepath.Join(dlRoot, "movies")
	dlTV := filepath.Join(dlRoot, "tv")
	_ = os.MkdirAll(dlMovies, 0o755)
	_ = os.MkdirAll(dlTV, 0o755)
	_ = database.SetConfig(ctx, "Directories", []any{
		map[string]any{"name": "dl-m", "monitor_type": "downloader", "storage": "local", "download_path": dlMovies, "library_storage": "local", "library_path": libRoot},
		map[string]any{"name": "dl-t", "monitor_type": "downloader", "storage": "local", "download_path": dlTV, "library_storage": "local", "library_path": libRoot},
		map[string]any{"name": "watch", "monitor_type": "monitor", "storage": "local", "download_path": watchSrc, "library_storage": "local", "library_path": libRoot},
	})
	loadDownloadersFromDB(ctx, database, mgr, nil)
	cfg2, _ := mgr.GetConfig("qb-mix")
	if cfg2.DownloadRoot != dlRoot {
		t.Fatalf("多 downloader 子目录场景应聚合为安全公共根 %q，实际=%q", dlRoot, cfg2.DownloadRoot)
	}
}
