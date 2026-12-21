package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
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

func TestParityP1C_D801_Cloud115LifeEventDirSync(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	strmRoot := filepath.Join(tmpDir, "strm")
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "p1c_d801.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	_ = database.SetConfig(ctx, "U115StrmConfig", map[string]any{
		"strm_output_dir":       strmRoot,
		"strm_follow_subtitles": true,
		"staging_prefixes":      []string{"/Staging"},
		"custom_mappings": []map[string]any{
			{"storage_slug": "u115", "cloud_dir": "/Media", "strm_dir": strmRoot, "enabled": true, "auto_sync": true},
		},
	})

	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       domain.PathProjector{CloudRoot: "/Media", StrmRoot: strmRoot},
		RedirectBaseURL: "http://example.com/redirect",
		SigningSecret:   "p1c-d801-secret",
		Store:           database,
	})
	writer.SetPathGuard([]string{strmRoot}, nil, nil)

	bus := eventbus.New(16)
	unsub := bindCloudLifeEventToStrm(bus, database, strmRoot, "http://example.com/redirect", writer, nil)
	defer unsub()

	// 准备目录 /Media/电视剧/ShowA/Season 1 下两集 .strm、伴生字幕与 cloud_file_cache
	typeDir := filepath.Join(strmRoot, "电视剧")
	showADir := filepath.Join(typeDir, "ShowA", "Season 1")
	if err := os.MkdirAll(showADir, 0o755); err != nil {
		t.Fatal(err)
	}
	ep1Old := filepath.Join(showADir, "ShowA.S01E01.strm")
	ep1SubOld := filepath.Join(showADir, "ShowA.S01E01.zh.ass")
	ep2Old := filepath.Join(showADir, "ShowA.S01E02.strm")
	_ = os.WriteFile(ep1Old, []byte("http://example.com/redirect/1"), 0o644)
	_ = os.WriteFile(ep1SubOld, []byte("ass"), 0o644)
	_ = os.WriteFile(ep2Old, []byte("http://example.com/redirect/2"), 0o644)
	_ = os.WriteFile(filepath.Join(filepath.Dir(showADir), "tvshow.nfo"), []byte("<tvshow/>"), 0o644)

	now := time.Now().UTC()
	_ = database.UpsertCloudFileCacheBatch(ctx, []db.CloudFileCacheRecord{
		{StorageSlug: "u115", RemoteFileID: "d-showA", ParentCID: "d-tv", CloudPath: "/Media/电视剧/ShowA", IsDir: true},
		{StorageSlug: "u115", RemoteFileID: "f-ep1", ParentCID: "d-s1", CloudPath: "/Media/电视剧/ShowA/Season 1/ShowA.S01E01.mkv", PickCode: "pc1"},
		{StorageSlug: "u115", RemoteFileID: "f-ep2", ParentCID: "d-s1", CloudPath: "/Media/电视剧/ShowA/Season 1/ShowA.S01E02.mkv", PickCode: "pc2"},
	})
	_ = database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath: ep1Old, MediaRelPath: "电视剧/ShowA/Season 1/ShowA.S01E01.mkv", StorageSlug: "u115",
		RemoteFileID: "f-ep1", PickCode: "pc1", CloudPath: "/Media/电视剧/ShowA/Season 1/ShowA.S01E01.mkv", UpdatedAt: now,
	})
	_ = database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath: ep2Old, MediaRelPath: "电视剧/ShowA/Season 1/ShowA.S01E02.mkv", StorageSlug: "u115",
		RemoteFileID: "f-ep2", PickCode: "pc2", CloudPath: "/Media/电视剧/ShowA/Season 1/ShowA.S01E02.mkv", UpdatedAt: now,
	})

	// 1. 目录级改名事件：/Media/电视剧/ShowA -> /Media/电视剧/ShowB
	bus.Publish(ctx, domain.EventCloudLifeEvent, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeRename,
		StorageSlug:  "u115",
		RemoteFileID: "d-showA",
		OldCloudPath: "/Media/电视剧/ShowA/",
		CloudPath:    "/Media/电视剧/ShowB/",
		IsDir:        true,
	})
	_ = bus.WaitIdle(ctx)

	ep1New := filepath.Join(typeDir, "ShowB", "Season 1", "ShowA.S01E01.strm")
	ep1SubNew := filepath.Join(typeDir, "ShowB", "Season 1", "ShowA.S01E01.zh.ass")
	ep2New := filepath.Join(typeDir, "ShowB", "Season 1", "ShowA.S01E02.strm")
	for _, p := range []string{ep1New, ep1SubNew, ep2New} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("目录改名后新路径必须存在: %s err=%v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(typeDir, "ShowA")); !os.IsNotExist(err) {
		t.Fatalf("旧空剧集目录 ShowA 应被回收，实际仍存在")
	}
	if cached, _ := database.GetCloudFileCacheByPath(ctx, "u115", "/Media/电视剧/ShowB/Season 1/ShowA.S01E01.mkv"); cached == nil {
		t.Fatal("目录改名后子树 cloud_file_cache 路径必须更新到 ShowB")
	}

	// 2. 目录级删除事件：删除 /Media/电视剧/ShowB -> 清理全部 .strm、伴生、strm_record 与子树缓存，并保护一级类型目录「电视剧」与 StrmRoot
	bus.Publish(ctx, domain.EventCloudLifeEvent, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeDelete,
		StorageSlug:  "u115",
		RemoteFileID: "d-showA",
		OldCloudPath: "/Media/电视剧/ShowB/",
		CloudPath:    "/Media/电视剧/ShowB/",
		IsDir:        true,
	})
	_ = bus.WaitIdle(ctx)

	for _, p := range []string{ep1New, ep1SubNew, ep2New, filepath.Join(typeDir, "ShowB")} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("目录删除后应彻底清理: %s", p)
		}
	}
	if _, err := os.Stat(typeDir); err != nil {
		t.Fatalf("一级类型目录「电视剧」必须保留，不得误删: %v", err)
	}
	if _, err := os.Stat(strmRoot); err != nil {
		t.Fatalf("StrmRoot 必须保留，不得误删: %v", err)
	}
	if recs, _ := database.ListStrmByCloudPathPrefix(ctx, "u115", "/Media/电视剧/ShowB"); len(recs) != 0 {
		t.Fatalf("目录删除后 strm_record 必须清空，实际=%+v", recs)
	}
	if cached, _ := database.GetCloudFileCacheByID(ctx, "u115", "f-ep1"); cached != nil {
		t.Fatalf("目录删除后子树 cloud_file_cache 必须清空，实际=%+v", cached)
	}

	// 3. 目录级移出监控范围（移入 /Staging/ArchivedShow）-> 清理全部失效 .strm 杜绝死链
	movDir := filepath.Join(typeDir, "ShowMove")
	if err := os.MkdirAll(movDir, 0o755); err != nil {
		t.Fatal(err)
	}
	movStrm := filepath.Join(movDir, "ShowMove.S01E01.strm")
	movSub := filepath.Join(movDir, "ShowMove.S01E01.srt")
	_ = os.WriteFile(movStrm, []byte("http://example.com/redirect/m1"), 0o644)
	_ = os.WriteFile(movSub, []byte("srt"), 0o644)
	_ = database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath: movStrm, MediaRelPath: "电视剧/ShowMove/ShowMove.S01E01.mkv", StorageSlug: "u115",
		RemoteFileID: "f-mov1", PickCode: "pcm1", CloudPath: "/Media/电视剧/ShowMove/ShowMove.S01E01.mkv", UpdatedAt: now,
	})
	bus.Publish(ctx, domain.EventCloudLifeEvent, cloud115.TreeChangeEvent{
		Kind:         cloud115.TreeChangeMove,
		StorageSlug:  "u115",
		RemoteFileID: "d-mov",
		OldCloudPath: "/Media/电视剧/ShowMove/",
		CloudPath:    "/Staging/ArchivedShow/",
		IsDir:        true,
	})
	_ = bus.WaitIdle(ctx)
	if _, err := os.Stat(movStrm); !os.IsNotExist(err) {
		t.Fatalf("目录移入 staging 后失效 .strm 必须清理: %s", movStrm)
	}
	if _, err := os.Stat(movSub); !os.IsNotExist(err) {
		t.Fatalf("目录移入 staging 后伴生字幕必须清理: %s", movSub)
	}
	if rec, _ := database.GetStrmByPath(ctx, movStrm); rec != nil {
		t.Fatalf("目录移入 staging 后 strm_record 必须删除: %+v", rec)
	}
}
