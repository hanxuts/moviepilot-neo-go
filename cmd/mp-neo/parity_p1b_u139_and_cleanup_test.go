package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

func TestParityP1B_D104_U139MoveCloudFileRefreshesCloudFileCache(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "p1b_u139.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	var (
		mu             sync.Mutex
		failTargetList bool
		trashedIDs     []string
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reqBody map[string]any
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/hcy/file/list":
			pid, _ := reqBody["parentFileId"].(string)
			mu.Lock()
			failList := failTargetList
			mu.Unlock()
			switch pid {
			case "/":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"data": map[string]any{
						"items": []map[string]any{
							{"fileId": "dir-media", "name": "media", "type": "folder"},
							{"fileId": "dir-bt", "name": "BT", "type": "folder"},
						},
						"nextPageCursor": nil,
					},
				})
			case "dir-media":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"data": map[string]any{
						"items": []map[string]any{
							{"fileId": "dir-movies", "name": "Movies", "type": "folder"},
						},
						"nextPageCursor": nil,
					},
				})
			case "dir-movies":
				if failList {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"data": map[string]any{
						"items": []map[string]any{
							{"fileId": "f139-1", "name": "Demo Movie (2025).mkv", "type": "file", "size": 4096, "contentHash": "sha256-demo"},
						},
						"nextPageCursor": nil,
					},
				})
			case "dir-bt":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"data": map[string]any{
						"items": []map[string]any{
							{"fileId": "dir-bt-empty", "name": "OldMovieDir", "type": "folder"},
						},
						"nextPageCursor": nil,
					},
				})
			case "dir-bt-empty":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"success": true,
					"data":    map[string]any{"items": []map[string]any{}, "nextPageCursor": nil},
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"items": []map[string]any{}, "nextPageCursor": nil}})
			}
		case "/hcy/file/batchMove":
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		case "/hcy/recyclebin/batchTrash":
			if ids, ok := reqBody["fileIds"].([]any); ok {
				mu.Lock()
				for _, raw := range ids {
					trashedIDs = append(trashedIDs, fmt.Sprint(raw))
				}
				mu.Unlock()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	exp := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
	authRaw := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("web:13800138000:tokA|tokB|tokC|%d", exp)))
	c139 := cloud139.NewClient(cloud139.Config{
		AllowAnyHost: true,
	})
	c139.SyncCredential(cloud139.Credential{
		Authorization: "Basic " + authRaw,
		Mode:          cloud139.ModePersonalNew,
		Phone:         "13800138000",
		APIHost:       srv.URL + "/hcy",
		RootID:        "/",
	})

	// 1. 预置陈旧的 u139 cloud_file_cache 节点，验证 MoveCloudFile 刷新至新路径并清旧路径
	if err := database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
		StorageSlug:  "u139",
		RemoteFileID: "f139-1",
		ParentCID:    "dir-bt-empty",
		CloudPath:    "/BT/OldMovieDir/raw.mkv",
		FileSize:     4096,
		IsDir:        false,
	}); err != nil {
		t.Fatal(err)
	}
	adapter := &cloudExecAdapter{
		c139:      c139,
		treeStore: api.NewDBCloudTreeStore(database),
	}
	mvRes, err := adapter.MoveCloudFile(ctx, "u139", "f139-1", "/media/Movies")
	if err != nil {
		t.Fatalf("u139 MoveCloudFile 失败: %v", err)
	}
	if mvRes.CloudPath != "/media/Movies/Demo Movie (2025).mkv" {
		t.Fatalf("u139 MoveCloudFile 应返回刷新后的目标路径，实际=%q", mvRes.CloudPath)
	}
	cached, err := database.GetCloudFileCacheByID(ctx, "u139", "f139-1")
	if err != nil || cached == nil || cached.CloudPath != "/media/Movies/Demo Movie (2025).mkv" || cached.ParentCID != "dir-movies" {
		t.Fatalf("u139 cloud_file_cache 未刷新至最新目标路径: rec=%+v err=%v", cached, err)
	}
	if oldRec, _ := database.GetCloudFileCacheByPath(ctx, "u139", "/BT/OldMovieDir/raw.mkv"); oldRec != nil {
		t.Fatalf("旧路径缓存不应继续命中: %+v", oldRec)
	}

	// 2. 验证 ListCloudDir 返回空目录 + DeleteCloudFile 清理空源目录并同步清理 u139 缓存
	if err := database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
		StorageSlug:  "u139",
		RemoteFileID: "dir-bt-empty",
		ParentCID:    "dir-bt",
		CloudPath:    "/BT/OldMovieDir",
		IsDir:        true,
	}); err != nil {
		t.Fatal(err)
	}
	dirID, entries, err := adapter.ListCloudDir(ctx, "u139", "/BT/OldMovieDir")
	if err != nil || dirID != "dir-bt-empty" || len(entries) != 0 {
		t.Fatalf("ListCloudDir 应返回空目录 dir-bt-empty，实际 id=%q entries=%v err=%v", dirID, entries, err)
	}
	if err := adapter.DeleteCloudFile(ctx, "u139", dirID, "/BT/OldMovieDir", true); err != nil {
		t.Fatalf("DeleteCloudFile u139 空目录失败: %v", err)
	}
	if staleDir, _ := database.GetCloudFileCacheByID(ctx, "u139", "dir-bt-empty"); staleDir != nil {
		t.Fatalf("u139 删除空源目录后应清理对应缓存: %+v", staleDir)
	}

	// 3. 验证 ListDir 失败时兜底失效 u139 旧节点缓存，绝不留陈旧路径
	if err := database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
		StorageSlug:  "u139",
		RemoteFileID: "f139-stale",
		ParentCID:    "dir-bt",
		CloudPath:    "/BT/stale.mkv",
		FileSize:     1024,
	}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	failTargetList = true
	mu.Unlock()
	if _, err := adapter.MoveCloudFile(ctx, "u139", "f139-stale", "/media/Movies"); err != nil {
		t.Fatalf("ListDir 失败不应导致已完成 Move 报错: %v", err)
	}
	if staleRec, _ := database.GetCloudFileCacheByID(ctx, "u139", "f139-stale"); staleRec != nil {
		t.Fatalf("u139 ListDir 失败时应兜底删除旧节点缓存，防止陈旧旧路径滞留: %+v", staleRec)
	}
	mu.Lock()
	if len(trashedIDs) != 1 || trashedIDs[0] != "dir-bt-empty" {
		mu.Unlock()
		t.Fatalf("期望回收站收到 dir-bt-empty，实际=%v", trashedIDs)
	}
	mu.Unlock()
}

func TestParityP1B_D105_WiringTryAutoDeleteMovedTorrentWithExcludeWordsFromDB(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "p1b_wiring.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	if err := database.SetConfig(ctx, "TransferExcludeWords", []string{"ExcludedExtra"}); err != nil {
		t.Fatal(err)
	}

	dlRoot := filepath.Join(tmp, "downloads")
	libRoot := filepath.Join(tmp, "library")
	torDir := filepath.Join(dlRoot, "Wiring.Show.S01")
	if err := os.MkdirAll(torDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	destEp1 := filepath.Join(libRoot, "Wiring Show - S01E01.mkv")
	if err := os.WriteFile(destEp1, []byte("moved"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(torDir, "Wiring.ExcludedExtra.mkv"), []byte("extra"), 0o644); err != nil {
		t.Fatal(err)
	}

	h := strings.Repeat("d", 40)
	tor := downloader.TorrentItem{
		Hash:        h,
		Name:        "Wiring.Show.S01",
		SavePath:    dlRoot,
		ContentPath: torDir,
		IsCompleted: true,
	}
	drv := &issue158MockDownloader{
		name:     "qb-main",
		torrents: []downloader.TorrentItem{tor},
		files: map[string][]downloader.TorrentFile{
			h: {
				{Name: "Wiring.Show.S01/Wiring.Show.S01E01.mkv", Priority: 1, Wanted: true},
				{Name: "Wiring.Show.S01/Wiring.ExcludedExtra.mkv", Priority: 1, Wanted: true},
			},
		},
	}
	mgr := downloader.NewMultiManager(nil)
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Enabled: true, DownloadRoot: dlRoot}, drv)

	deleted := tryAutoDeleteMovedTorrent(ctx, transferJobDeps{
		DB:         database,
		Downloader: mgr,
	}, autoDeleteMovedTorrentInput{
		DownloaderName: "qb-main",
		TorHash:        h,
		Torrent:        tor,
		LocalTarget:    torDir,
		LocalRoot:      libRoot,
		BoundType:      domain.MediaTypeTV,
		DestLocalPaths: []string{destEp1},
		SourceRoots:    []string{dlRoot},
	})
	if !deleted || len(drv.removed) != 1 || drv.removed[0] != h {
		t.Fatalf("wiring 层应自动从 DB 加载 TransferExcludeWords 豁免屏蔽词视频并安全删种，deleted=%v removed=%v", deleted, drv.removed)
	}
}
