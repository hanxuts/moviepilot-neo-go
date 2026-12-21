package pluginsdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func startMockHostUDS(t *testing.T, handler http.Handler) (string, func()) {
	t.Helper()
	tmpDir, err := os.MkdirTemp("", "mp-sdk-safety-")
	if err != nil {
		t.Fatalf("创建临时目录失败: %v", err)
	}
	sock := filepath.Join(tmpDir, "host.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		t.Fatalf("监听 UDS 失败: %v", err)
	}
	srv := &http.Server{Handler: handler}
	go func() {
		_ = srv.Serve(ln)
	}()
	cleanup := func() {
		_ = srv.Close()
		_ = ln.Close()
		_ = os.RemoveAll(tmpDir)
	}
	return sock, cleanup
}

func TestHostClientResponseTooLargeExplicitError(t *testing.T) {
	// 构造一个大于 4 KiB 的完整 JSON 响应，验证 SetMaxResponseBytes(4096) 时显式返回 ErrResponseTooLarge
	// 而非静默截断后报 unexpected end of JSON input。
	largePad := strings.Repeat("a", 5000)
	mux := http.NewServeMux()
	mux.HandleFunc("/host/v1/transfer/safety-index", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(pluginsdk.TransferSafetyPage{
			Items: []pluginsdk.TransferSafetyItem{{
				TransferID:   1,
				DownloadHash: "hash_example_001",
				SrcPath:      "/downloads/example/" + largePad + ".mkv",
				DestStorage:  "local",
				Status:       true,
			}},
			HasMore: false,
			Total:   1,
		})
	})

	sock, cleanup := startMockHostUDS(t, mux)
	defer cleanup()

	client := pluginsdk.NewHostClient(sock, "tok-test")
	client.SetMaxResponseBytes(4096)

	_, err := client.ListTransferSafetyPage(context.Background(), "", "0", 100, 4096)
	if err == nil {
		t.Fatal("期望超过单次读取上限时返回错误，实际为 nil")
	}
	if !errors.Is(err, pluginsdk.ErrResponseTooLarge) {
		t.Fatalf("期望返回 ErrResponseTooLarge，实际: %v", err)
	}
	if strings.Contains(err.Error(), "unexpected end of JSON input") {
		t.Fatalf("不应返回截断 JSON 解码错误: %v", err)
	}
}

func TestHostClientListTransferSafetyItems_FailClosedOnIncompleteOrMismatch(t *testing.T) {
	// 模拟 SeedCleaner 调用方：当 ListTransferSafetyItems 返回错误时，必须 fail-closed 保持保种保护。
	shouldDeleteTorrent := func(items []pluginsdk.TransferSafetyItem, err error, hash string) bool {
		if err != nil {
			// fail-closed：安全索引拉取失败或结果不完整，绝不删种
			return false
		}
		for _, it := range items {
			if it.DownloadHash == hash && it.Status {
				return true
			}
		}
		return false
	}

	t.Run("分页中途服务端错误", func(t *testing.T) {
		var calls atomic.Int32
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/transfer/safety-index", func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				_ = json.NewEncoder(w).Encode(pluginsdk.TransferSafetyPage{
					Items: []pluginsdk.TransferSafetyItem{{
						TransferID: 1, DownloadHash: "hash_a", SrcPath: "/downloads/example/a.mkv",
						DestStorage: "local", Status: true,
					}},
					SnapshotID: "snap-1",
					NextCursor: "1",
					HasMore:    true,
					Total:      2,
				})
				return
			}
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(pluginsdk.APIResponse{Success: false, Message: "快照已过期"})
		})

		sock, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		client := pluginsdk.NewHostClient(sock, "tok-test")
		items, err := client.ListTransferSafetyItems(context.Background())
		if err == nil {
			t.Fatal("分页第 2 页失败时应返回错误")
		}
		if items != nil {
			t.Fatalf("失败时不应返回部分安全索引切片: len=%d", len(items))
		}
		if shouldDeleteTorrent(items, err, "hash_a") {
			t.Fatal("安全索引不完整时不应允许删掉第 1 页出现过的种子")
		}
	})

	t.Run("快照ID跳变拒绝", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/transfer/safety-index", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("snapshot_id") == "" {
				_ = json.NewEncoder(w).Encode(pluginsdk.TransferSafetyPage{
					Items: []pluginsdk.TransferSafetyItem{{
						TransferID: 1, DownloadHash: "hash_a", SrcPath: "/downloads/example/a.mkv",
						DestStorage: "local", Status: true,
					}},
					SnapshotID: "snap-1",
					NextCursor: "1",
					HasMore:    true,
					Total:      2,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(pluginsdk.TransferSafetyPage{
				Items: []pluginsdk.TransferSafetyItem{{
					TransferID: 2, DownloadHash: "hash_b", SrcPath: "/downloads/example/b.mkv",
					DestStorage: "local", Status: true,
				}},
				SnapshotID: "snap-2", // 与第 1 页不一致
				HasMore:    false,
				Total:      2,
			})
		})

		sock, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		client := pluginsdk.NewHostClient(sock, "tok-test")
		items, err := client.ListTransferSafetyItems(context.Background())
		if err == nil || !strings.Contains(err.Error(), "快照不一致") {
			t.Fatalf("期望返回快照不一致错误，实际: err=%v items=%v", err, items)
		}
		if shouldDeleteTorrent(items, err, "hash_a") {
			t.Fatal("快照不一致时必须 fail-closed 保持保种保护")
		}
	})

	t.Run("总数不匹配拒绝", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/transfer/safety-index", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pluginsdk.TransferSafetyPage{
				Items: []pluginsdk.TransferSafetyItem{{
					TransferID: 1, DownloadHash: "hash_a", SrcPath: "/downloads/example/a.mkv",
					DestStorage: "local", Status: true,
				}},
				SnapshotID: "snap-1",
				HasMore:    false,
				Total:      5, // 声明总数 5，实际只返回 1
			})
		})

		sock, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		client := pluginsdk.NewHostClient(sock, "tok-test")
		items, err := client.ListTransferSafetyItems(context.Background())
		if err == nil || !strings.Contains(err.Error(), "不完整") {
			t.Fatalf("期望返回结果不完整错误，实际: err=%v items=%v", err, items)
		}
		if shouldDeleteTorrent(items, err, "hash_a") {
			t.Fatal("总数不匹配时必须 fail-closed 保持保种保护")
		}
	})

	t.Run("游标未推进拒绝", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/host/v1/transfer/safety-index", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			cur := r.URL.Query().Get("cursor")
			_ = json.NewEncoder(w).Encode(pluginsdk.TransferSafetyPage{
				Items: []pluginsdk.TransferSafetyItem{{
					TransferID: 1, DownloadHash: "hash_a", SrcPath: "/downloads/example/a.mkv",
					DestStorage: "local", Status: true,
				}},
				SnapshotID: "snap-1",
				NextCursor: fmt.Sprintf("%s", cur), // 游标原地踏步
				HasMore:    true,
				Total:      2,
			})
		})

		sock, cleanup := startMockHostUDS(t, mux)
		defer cleanup()

		client := pluginsdk.NewHostClient(sock, "tok-test")
		items, err := client.ListTransferSafetyItems(context.Background())
		if err == nil || !strings.Contains(err.Error(), "游标未推进") {
			t.Fatalf("期望返回游标未推进错误，实际: err=%v items=%v", err, items)
		}
	})
}
