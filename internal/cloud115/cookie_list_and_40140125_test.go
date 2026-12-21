package cloud115

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestOpenAPI40140125AutoRefreshAndRetry(t *testing.T) {
	var filesCalls atomic.Int32
	var refreshCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/ufile/files":
			n := filesCalls.Add(1)
			auth := r.Header.Get("Authorization")
			if n == 1 {
				if auth != "Bearer stale_access_token" {
					t.Errorf("首次请求应携带旧 access_token，实际=%q", auth)
				}
				// 115 OpenAPI 实盘返回 HTTP 200 + JSON code=40140125
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state":   false,
					"code":    40140125,
					"message": "access_token 无效",
				})
				return
			}
			if auth != "Bearer fresh_access_token" {
				t.Errorf("刷新后重试应携带新 access_token，实际=%q", auth)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"code":  0,
				"data": []map[string]any{
					{"fid": "101", "fn": "Movies", "fc": "0", "pc": "pc_movies"},
				},
			})
		case "/open/refreshToken":
			refreshCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"code":  0,
				"data": map[string]any{
					"access_token":  "fresh_access_token",
					"refresh_token": "fresh_refresh_token",
					"expires_in":    7200,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		OpenAPIBaseURL:  srv.URL,
		PassportBaseURL: srv.URL,
		OpenAPI: OpenAPICredential{
			AccessToken:  "stale_access_token",
			RefreshToken: "valid_refresh_token",
			ExpiresIn:    7200,
			RefreshTime:  9999999999,
		},
	})
	defer cli.Close()

	items, err := cli.ListDirLimited(context.Background(), domain.QoSP0Realtime, "0", "/", 100)
	if err != nil {
		t.Fatalf("遇到 40140125 应自动刷新 token 并重试成功，实际失败: %v", err)
	}
	if len(items) != 1 || items[0].Name != "Movies" || !items[0].IsDir {
		t.Fatalf("目录解析结果异常: %+v", items)
	}
	if refreshCalls.Load() != 1 || filesCalls.Load() != 2 {
		t.Fatalf("期望 refresh=1 files=2，实际 refresh=%d files=%d", refreshCalls.Load(), filesCalls.Load())
	}
}

func TestListDirFallbackToTVCookieWhenOpenAPIInvalid(t *testing.T) {
	var natsortCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/ufile/files":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state":   false,
				"code":    40140125,
				"message": "access_token 无效",
			})
		case "/open/refreshToken":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state":   false,
				"code":    40140119,
				"message": "refresh_token 已失效",
			})
		case "/files":
			if r.Header.Get("Cookie") != "UID=1001_I1_1700000000; CID=demo_cid; SEID=demo_seid" {
				t.Errorf("未携带 TV 端 Cookie: %q", r.Header.Get("Cookie"))
			}
			// 模拟 115 常见 20130827 要求切 natsort/files.php
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": false,
				"errNo": 20130827,
				"error": "请使用 natsort",
			})
		case "/natsort/files.php":
			natsortCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"errNo": 0,
				"data": []map[string]any{
					{"cid": "2001", "pid": "0", "n": "影视库", "pc": "pc_dir_1", "te": 1700000001},
					{"fid": "3001", "cid": "0", "n": "Sample.2024.mkv", "s": 1048576, "pc": "pc_file_1", "sha": "ABC123", "ico": "mkv", "te": 1700000002},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		OpenAPIBaseURL:  srv.URL,
		PassportBaseURL: srv.URL,
		WebAPIBaseURL:   srv.URL,
		OpenAPI: OpenAPICredential{
			AccessToken:  "dead_access",
			RefreshToken: "dead_refresh",
			ExpiresIn:    7200,
			RefreshTime:  9999999999,
		},
		Cookies: []CookieCredential{
			{ID: "tv-1", App: AppTV, Cookie: "UID=1001_I1_1700000000; CID=demo_cid; SEID=demo_seid"},
		},
	})
	defer cli.Close()

	items, err := cli.ListDirLimited(context.Background(), domain.QoSP0Realtime, "0", "/", 100)
	if err != nil {
		t.Fatalf("OpenAPI 失效且存在健康 TV Cookie 时应自动回退成功，实际失败: %v", err)
	}
	if len(items) != 2 || natsortCalls.Load() != 1 {
		t.Fatalf("回退结果异常: items=%+v natsortCalls=%d", items, natsortCalls.Load())
	}
	if !items[0].IsDir || items[0].FileID != "2001" || items[0].Path != "/影视库/" {
		t.Fatalf("目录项解析异常: %+v", items[0])
	}
	if items[1].IsDir || items[1].FileID != "3001" || items[1].PickCode != "pc_file_1" || items[1].Size != 1048576 {
		t.Fatalf("文件项解析异常: %+v", items[1])
	}
}

func TestPureTVCookieGetItemStrictAndListDir(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/files/getid":
			if r.URL.Query().Get("path") == "/影视库" {
				_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "id": "2001"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "id": "0"})
		case "/files":
			cid := r.URL.Query().Get("cid")
			if cid == "2001" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true,
					"data": []map[string]any{
						{"fid": "9001", "cid": "2001", "n": "Movie.2024.mkv", "s": 2048, "pc": "pc_m1", "ico": "mkv"},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"data": []map[string]any{
					{"cid": "2001", "pid": "0", "n": "影视库", "pc": "pc_d1"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 纯 TV 端 Cookie（无 OpenAPI 凭证）
	cli := NewClient(Config{
		WebAPIBaseURL: srv.URL,
		Cookies: []CookieCredential{
			{ID: "tv-only", App: AppTV, Cookie: "UID=1001_I1_1700000000; CID=demo_cid; SEID=demo_seid"},
		},
	})
	defer cli.Close()

	dirItem, err := cli.GetItemStrict(context.Background(), "/影视库")
	if err != nil || dirItem == nil || !dirItem.IsDir || dirItem.FileID != "2001" {
		t.Fatalf("纯 Cookie 查询目录失败: item=%+v err=%v", dirItem, err)
	}
	fileItem, err := cli.GetItemStrict(context.Background(), "/影视库/Movie.2024.mkv")
	if err != nil || fileItem == nil || fileItem.IsDir || fileItem.FileID != "9001" || fileItem.PickCode != "pc_m1" {
		t.Fatalf("纯 Cookie 查询文件失败: item=%+v err=%v", fileItem, err)
	}
}
