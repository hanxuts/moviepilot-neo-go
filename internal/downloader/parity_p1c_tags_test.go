package downloader

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParityP1C_D403_RemoveTorrentTagsAllDrivers(t *testing.T) {
	ctx := context.Background()
	const hash = "0123456789abcdef0123456789abcdef01234567"

	t.Run("qbittorrent_remove_tags", func(t *testing.T) {
		var (
			mu         sync.Mutex
			rmHashes   string
			rmTags     string
			removeHits int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid-p1c"})
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/removeTags":
				_ = r.ParseForm()
				mu.Lock()
				removeHits++
				rmHashes = r.FormValue("hashes")
				rmTags = r.FormValue("tags")
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{Name: "qb-p1c", Type: TypeQBittorrent, Host: srv.URL}, nil)
		if err != nil {
			t.Fatalf("NewQBittorrentClient failed: %v", err)
		}
		if err := RemoveTorrentTags(ctx, qb, []string{hash}, []string{TransferredTag}); err != nil {
			t.Fatalf("qB RemoveTorrentTags failed: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if removeHits != 1 || rmHashes != hash || rmTags != TransferredTag {
			t.Fatalf("qB removeTags 参数异常: hits=%d hashes=%q tags=%q", removeHits, rmHashes, rmTags)
		}
	})

	t.Run("transmission_remove_tags_preserves_others", func(t *testing.T) {
		var (
			mu          sync.Mutex
			savedLabels []string
			setHits     int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Transmission-Session-Id") == "" {
				w.Header().Set("X-Transmission-Session-Id", "tr-sess-p1c")
				w.WriteHeader(http.StatusConflict)
				return
			}
			body, _ := io.ReadAll(r.Body)
			var req struct {
				Method    string         `json:"method"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(body, &req)
			switch req.Method {
			case "torrent-get":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": "success",
					"arguments": map[string]any{
						"torrents": []map[string]any{
							{"hashString": hash, "name": "Example.Pack", "labels": []string{"MOVIEPILOT", TransferredTag, "保种"}},
						},
					},
				})
			case "torrent-set":
				mu.Lock()
				setHits++
				if raw, ok := req.Arguments["labels"].([]any); ok {
					savedLabels = nil
					for _, x := range raw {
						if s, ok := x.(string); ok {
							savedLabels = append(savedLabels, s)
						}
					}
				}
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
			}
		}))
		defer srv.Close()

		tr, err := NewTransmissionClient(InstanceConfig{Name: "tr-p1c", Type: TypeTransmission, Host: srv.URL}, nil)
		if err != nil {
			t.Fatalf("NewTransmissionClient failed: %v", err)
		}
		if err := RemoveTorrentTags(ctx, tr, []string{hash}, []string{TransferredTag}); err != nil {
			t.Fatalf("TR RemoveTorrentTags failed: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if setHits != 1 || strings.Join(savedLabels, ",") != "MOVIEPILOT,保种" {
			t.Fatalf("TR 过滤后标签异常: hits=%d labels=%v", setHits, savedLabels)
		}
	})

	t.Run("rtorrent_remove_tags_preserves_others_and_fail_closed", func(t *testing.T) {
		var (
			mu        sync.Mutex
			custom1   = "MOVIEPILOT," + TransferredTag + ",PT"
			failRead  bool
			setCalled int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			body := string(raw)
			mu.Lock()
			defer mu.Unlock()
			if strings.Contains(body, "<methodName>d.custom1</methodName>") {
				if failRead {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><string>` + custom1 + `</string></value></param></params></methodResponse>`))
				return
			}
			if strings.Contains(body, "<methodName>d.custom1.set</methodName>") {
				setCalled++
				start := strings.LastIndex(body, "<string>")
				end := strings.LastIndex(body, "</string>")
				if start >= 0 && end > start {
					custom1 = body[start+len("<string>") : end]
				}
				_, _ = w.Write([]byte(`<?xml version="1.0"?><methodResponse><params><param><value><i4>0</i4></value></param></params></methodResponse>`))
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		rt, err := NewRTorrentClient(InstanceConfig{Name: "rt-p1c", Type: TypeRTorrent, Host: srv.URL}, nil)
		if err != nil {
			t.Fatalf("NewRTorrentClient failed: %v", err)
		}
		if err := RemoveTorrentTags(ctx, rt, []string{hash}, []string{TransferredTag}); err != nil {
			t.Fatalf("rT RemoveTorrentTags failed: %v", err)
		}
		mu.Lock()
		if setCalled != 1 || custom1 != "MOVIEPILOT,PT" {
			mu.Unlock()
			t.Fatalf("rT 过滤后 custom1 异常: setCalled=%d custom1=%q", setCalled, custom1)
		}
		failRead = true
		mu.Unlock()

		// 读旧标签失败时必须 Fail-Closed 报错且不覆盖
		if err := RemoveTorrentTags(ctx, rt, []string{hash}, []string{"PT"}); err == nil {
			t.Fatal("rT 读 d.custom1 失败时应返回错误")
		}
	})

	t.Run("cleanup_empty_dir_tree_blocks_root_slash", func(t *testing.T) {
		if n := CleanupEmptyDirTree([]string{t.TempDir()}, "/"); n != 0 {
			t.Fatalf("rootDir='/' 必须被拒绝，实际 removed=%d", n)
		}
	})
}

func TestParityP1C_D402_AsyncDeleteCleanupRetryAndBounds(t *testing.T) {
	origTimeout := asyncDeleteCleanupTimeout
	origInterval := asyncDeleteCleanupInterval
	asyncDeleteCleanupTimeout = 280 * time.Millisecond
	asyncDeleteCleanupInterval = 15 * time.Millisecond
	defer func() {
		asyncDeleteCleanupTimeout = origTimeout
		asyncDeleteCleanupInterval = origInterval
	}()

	const hash = "fedcba9876543210fedcba9876543210fedcba98"

	t.Run("qbittorrent_delayed_unlink_recovers_empty_subdirs_early", func(t *testing.T) {
		dlRoot := t.TempDir()
		moviesDir := filepath.Join(dlRoot, "movies")
		nestedDir := filepath.Join(moviesDir, "Example.Movie.2025", "Nested")
		if err := os.MkdirAll(nestedDir, 0o755); err != nil {
			t.Fatal(err)
		}
		videoFile := filepath.Join(nestedDir, "Example.Movie.2025.mkv")
		keepFile := filepath.Join(moviesDir, "keep_other_seed.mkv")
		if err := os.WriteFile(videoFile, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keepFile, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				http.SetCookie(w, &http.Cookie{Name: "SID", Value: "sid-async"})
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/info":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{
						"hash":         hash,
						"name":         "Example.Movie.2025",
						"save_path":    moviesDir,
						"content_path": nestedDir,
					},
				})
			case "/api/v2/torrents/delete":
				// 模拟 qBittorrent 5.2.0 后台 libtorrent 线程延迟 35ms 异步 unlink 文件
				go func() {
					time.Sleep(35 * time.Millisecond)
					_ = os.Remove(videoFile)
				}()
				w.WriteHeader(http.StatusOK)
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
		defer srv.Close()

		qb, err := NewQBittorrentClient(InstanceConfig{
			Name:         "qb-async",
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
			t.Fatalf("RemoveTorrents failed: %v", err)
		}
		if res.RemovedDirs != 2 {
			t.Fatalf("延迟 unlink 后应重试回收 Nested 与 Example.Movie.2025 共 2 层目录，实际=%+v", res)
		}
		if _, err := os.Stat(filepath.Join(moviesDir, "Example.Movie.2025")); !os.IsNotExist(err) {
			t.Fatalf("任务目录应已回收")
		}
		if _, err := os.Stat(keepFile); err != nil {
			t.Fatalf("同级其他种子保留文件绝不可受影响: %v", err)
		}
		if elapsed >= asyncDeleteCleanupTimeout {
			t.Fatalf("任务目录清空后应提前退出重试循环，实际耗时=%v (timeout=%v)", elapsed, asyncDeleteCleanupTimeout)
		}
	})

	t.Run("transmission_delayed_unlink_recovers_empty_subdirs", func(t *testing.T) {
		dlRoot := t.TempDir()
		jobDir := filepath.Join(dlRoot, "Example.TR.Show")
		if err := os.MkdirAll(jobDir, 0o755); err != nil {
			t.Fatal(err)
		}
		epFile := filepath.Join(jobDir, "S01E01.mkv")
		if err := os.WriteFile(epFile, []byte("tr-data"), 0o644); err != nil {
			t.Fatal(err)
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Transmission-Session-Id") == "" {
				w.Header().Set("X-Transmission-Session-Id", "tr-async-sess")
				w.WriteHeader(http.StatusConflict)
				return
			}
			body, _ := io.ReadAll(r.Body)
			var req struct {
				Method string `json:"method"`
			}
			_ = json.Unmarshal(body, &req)
			switch req.Method {
			case "torrent-get":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"result": "success",
					"arguments": map[string]any{
						"torrents": []map[string]any{
							{"hashString": hash, "name": "Example.TR.Show", "downloadDir": dlRoot},
						},
					},
				})
			case "torrent-remove":
				go func() {
					time.Sleep(35 * time.Millisecond)
					_ = os.Remove(epFile)
				}()
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"result": "success"})
			}
		}))
		defer srv.Close()

		tr, err := NewTransmissionClient(InstanceConfig{
			Name:         "tr-async",
			Type:         TypeTransmission,
			Host:         srv.URL,
			DownloadRoot: dlRoot,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := tr.RemoveTorrents(context.Background(), []string{hash}, true)
		if err != nil {
			t.Fatalf("TR RemoveTorrents failed: %v", err)
		}
		if res.RemovedDirs != 1 {
			t.Fatalf("TR 延迟 unlink 后期望回收 1 层目录，实际=%+v", res)
		}
		if _, err := os.Stat(jobDir); !os.IsNotExist(err) {
			t.Fatalf("TR 任务目录应已回收")
		}
		if _, err := os.Stat(dlRoot); err != nil {
			t.Fatalf("DownloadRoot 必须保留: %v", err)
		}
	})

	t.Run("non_empty_dir_returns_within_bound_and_ctx_cancel_exits_promptly", func(t *testing.T) {
		dlRoot := t.TempDir()
		nonEmptyDir := filepath.Join(dlRoot, "StillOccupied")
		if err := os.MkdirAll(nonEmptyDir, 0o755); err != nil {
			t.Fatal(err)
		}
		keepFile := filepath.Join(nonEmptyDir, "remain.mkv")
		if err := os.WriteFile(keepFile, []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}

		// 1. 真实非空保留文件在有界超时内按时返回，绝不无限等待且不删文件
		start := time.Now()
		removed := cleanupEmptyDirTreeWithRetry(context.Background(), []string{nonEmptyDir}, dlRoot)
		elapsed := time.Since(start)
		if removed != 0 {
			t.Fatalf("非空目录不得被删除，实际 removed=%d", removed)
		}
		if _, err := os.Stat(keepFile); err != nil {
			t.Fatalf("保留文件不得被删除: %v", err)
		}
		if elapsed > asyncDeleteCleanupTimeout+150*time.Millisecond {
			t.Fatalf("非空目录重试超出有界超时上限: elapsed=%v", elapsed)
		}

		// 2. ctx 取消时立即退出
		cancelCtx, cancel := context.WithTimeout(context.Background(), 45*time.Millisecond)
		defer cancel()
		cStart := time.Now()
		removed2 := cleanupEmptyDirTreeWithRetry(cancelCtx, []string{nonEmptyDir}, dlRoot)
		cElapsed := time.Since(cStart)
		if removed2 != 0 {
			t.Fatalf("ctx 取消场景期望 removed=0，实际=%d", removed2)
		}
		if cElapsed >= asyncDeleteCleanupTimeout-50*time.Millisecond {
			t.Fatalf("ctx 取消后应立即退出，实际耗时=%v", cElapsed)
		}
	})
}
