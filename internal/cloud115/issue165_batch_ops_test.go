package cloud115

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestIssue165_MoveAndDeleteIDs_ChunkingAndRootGuard(t *testing.T) {
	var mu sync.Mutex
	var moveChunks [][]string
	var deleteChunks [][]string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open/ufile/move":
			ids := strings.Split(r.FormValue("file_ids"), ",")
			mu.Lock()
			moveChunks = append(moveChunks, ids)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0})
		case "/open/ufile/delete":
			ids := strings.Split(r.FormValue("file_ids"), ",")
			mu.Lock()
			deleteChunks = append(deleteChunks, ids)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0})
		case "/open/ufile/update":
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		APIQPS:         1000,
		DownURLQPS:     1000,
		OpenAPI: OpenAPICredential{
			AccessToken: "test-access-token",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
	})
	ctx := context.Background()

	// 1. 拒绝空列表、空元素与根目录 "0"
	for _, badIDs := range [][]string{
		nil,
		{},
		{""},
		{"0"},
		{"1001", "0"},
		{"1001", "   "},
	} {
		if err := cli.Move(ctx, badIDs, "9001"); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("Move(%v) 应返回 ErrInvalidPath，实际=%v", badIDs, err)
		}
		if err := cli.DeleteIDs(ctx, badIDs); !errors.Is(err, ErrInvalidPath) {
			t.Fatalf("DeleteIDs(%v) 应返回 ErrInvalidPath，实际=%v", badIDs, err)
		}
	}
	if err := cli.Move(ctx, []string{"1001"}, "  "); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("Move 空 destCID 应返回 ErrInvalidPath，实际=%v", err)
	}
	if err := cli.Rename(ctx, "0", "new_name"); !errors.Is(err, ErrInvalidPath) {
		t.Fatalf("Rename 根目录 0 应返回 ErrInvalidPath，实际=%v", err)
	}

	// 2. 45 个 ID 应自动按 20/20/5 分成 3 批依次调用 /open/ufile/move 与 /open/ufile/delete
	ids := make([]string, 0, 45)
	for i := 1; i <= 45; i++ {
		ids = append(ids, fmt.Sprintf("%d", 20000+i))
	}
	if err := cli.Move(ctx, ids, "9900"); err != nil {
		t.Fatalf("Move 45 项失败: %v", err)
	}
	if err := cli.DeleteIDs(ctx, ids); err != nil {
		t.Fatalf("DeleteIDs 45 项失败: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(moveChunks) != 3 || len(moveChunks[0]) != 20 || len(moveChunks[1]) != 20 || len(moveChunks[2]) != 5 {
		t.Fatalf("Move 分块不符合预期 (期望 20/20/5): got=%v", moveChunks)
	}
	if len(deleteChunks) != 3 || len(deleteChunks[0]) != 20 || len(deleteChunks[1]) != 20 || len(deleteChunks[2]) != 5 {
		t.Fatalf("DeleteIDs 分块不符合预期 (期望 20/20/5): got=%v", deleteChunks)
	}
}
