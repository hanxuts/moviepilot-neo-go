package downloader

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAuditBatch3_A09_SharedDirCleanupShortCircuitsWithout1500msSpin(t *testing.T) {
	t.Run("qb_single_file_in_shared_category_dir_zero_spin", func(t *testing.T) {
		dlRoot := t.TempDir()
		sharedCatDir := filepath.Join(dlRoot, "movies")
		if err := os.MkdirAll(sharedCatDir, 0o755); err != nil {
			t.Fatal(err)
		}
		targetFile := filepath.Join(sharedCatDir, "MovieA.2024.mkv")
		otherFile := filepath.Join(sharedCatDir, "MovieB.Other.2024.mkv")
		if err := os.WriteFile(targetFile, []byte("movie-a"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(otherFile, []byte("movie-b"), 0o644); err != nil {
			t.Fatal(err)
		}

		const hash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/info":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"hash":         hash,
						"name":         "MovieA.2024.mkv",
						"save_path":    sharedCatDir,
						"content_path": targetFile,
					},
				})
			case "/api/v2/torrents/delete":
				_ = os.Remove(targetFile)
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name:         "qb-shared",
			Type:         TypeQBittorrent,
			Host:         srv.URL,
			DownloadRoot: dlRoot,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}

		start := time.Now()
		res, err := qb.RemoveTorrents(context.Background(), []string{hash}, true)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("qB RemoveTorrents 失败: %v", err)
		}
		if res.RemovedDirs != 0 {
			t.Fatalf("含其他文件的共享目录不得删除，实际 RemovedDirs=%d", res.RemovedDirs)
		}
		if _, err := os.Stat(otherFile); err != nil {
			t.Fatalf("共享目录内的其他文件必须保留: %v", err)
		}
		// 原实现会空转整整 1500ms；短路优化后应在极短时间内立即返回
		if elapsed > 300*time.Millisecond {
			t.Fatalf("含其他文件的共享目录应立即短路返回（零 1.5s 空转），实际耗时=%v", elapsed)
		}
	})

	t.Run("qb_flat_layout_content_equals_save_path_zero_spin", func(t *testing.T) {
		dlRoot := t.TempDir()
		sharedDir := filepath.Join(dlRoot, "flat-shared")
		if err := os.MkdirAll(sharedDir, 0o755); err != nil {
			t.Fatal(err)
		}
		otherFile := filepath.Join(sharedDir, "Sibling.Show.mkv")
		if err := os.WriteFile(otherFile, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}

		const hash = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/info":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"hash":         hash,
						"name":         "FlatPack",
						"save_path":    sharedDir,
						"content_path": sharedDir,
					},
				})
			case "/api/v2/torrents/delete":
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name:         "qb-flat",
			Type:         TypeQBittorrent,
			Host:         srv.URL,
			DownloadRoot: dlRoot,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}

		start := time.Now()
		res, err := qb.RemoveTorrents(context.Background(), []string{hash}, true)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("qB RemoveTorrents 失败: %v", err)
		}
		if res.RemovedDirs != 0 {
			t.Fatalf("扁平共享目录含其他文件不得删除，实际 RemovedDirs=%d", res.RemovedDirs)
		}
		if elapsed > 300*time.Millisecond {
			t.Fatalf("扁平共享目录应立即短路返回，实际耗时=%v", elapsed)
		}
	})

	t.Run("tr_already_moved_dir_with_shared_parent_zero_spin", func(t *testing.T) {
		dlRoot := t.TempDir()
		sharedParent := filepath.Join(dlRoot, "tv")
		if err := os.MkdirAll(sharedParent, 0o755); err != nil {
			t.Fatal(err)
		}
		otherShow := filepath.Join(sharedParent, "Another.Show.S01.mkv")
		if err := os.WriteFile(otherShow, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		// 模拟 move 已将带点号的专属目录移走，删种时仅剩共享父目录 sharedParent
		movedJobDir := filepath.Join(sharedParent, "Show.A.S01.1080p.WEB-DL")
		const hash = "cccccccccccccccccccccccccccccccccccccccc"

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Method string `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			switch req.Method {
			case "torrent-get":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": "success",
					"arguments": map[string]any{
						"torrents": []map[string]any{
							{
								"hashString":  hash,
								"name":        filepath.Base(movedJobDir),
								"downloadDir": sharedParent,
							},
						},
					},
				})
			case "torrent-remove":
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "success", "arguments": map[string]any{}})
			}
		}))
		defer srv.Close()

		tr, err := NewTransmissionClient(InstanceConfig{
			Name:         "tr-shared",
			Type:         TypeTransmission,
			Host:         srv.URL,
			DownloadRoot: dlRoot,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}

		start := time.Now()
		res, err := tr.RemoveTorrents(context.Background(), []string{hash}, true)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("TR RemoveTorrents 失败: %v", err)
		}
		if res.RemovedDirs != 0 {
			t.Fatalf("含其他剧集的共享父目录不得删除，实际 RemovedDirs=%d", res.RemovedDirs)
		}
		if elapsed > 300*time.Millisecond {
			t.Fatalf("专属目录已移走仅剩非空共享父目录时应立即短路返回，实际耗时=%v", elapsed)
		}
	})
}
