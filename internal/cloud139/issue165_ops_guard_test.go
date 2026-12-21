package cloud139

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func makeIssue165Auth(exp time.Time) string {
	raw := fmt.Sprintf("web:13800138000:tokA|tokB|tokC|%d", exp.UnixMilli())
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

func TestIssue165_Cloud139RootGuardAndBatchChunking(t *testing.T) {
	var mu sync.Mutex
	var moveChunkLens []int
	var trashChunkLens []int
	var upstreamCalls int

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/route":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"routePolicyList": []map[string]any{
						{"modName": "personal", "httpsUrl": srv.URL + "/hcy"},
					},
				},
			})
		case "/hcy/file/batchMove":
			arr, _ := body["fileIds"].([]any)
			mu.Lock()
			upstreamCalls++
			moveChunkLens = append(moveChunkLens, len(arr))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		case "/hcy/recyclebin/batchTrash":
			arr, _ := body["fileIds"].([]any)
			mu.Lock()
			upstreamCalls++
			trashChunkLens = append(trashChunkLens, len(arr))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		case "/hcy/file/update":
			mu.Lock()
			upstreamCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		MinRequestInterval: -1,
		RoutePolicyURL:     srv.URL + "/route",
		AllowAnyHost:       true,
	})
	cli.SyncCredential(Credential{
		Authorization: makeIssue165Auth(time.Now().Add(30 * 24 * time.Hour)),
		Mode:          ModePersonalNew,
		RootID:        "custom-root-id",
	})
	ctx := context.Background()

	// 1. 根目录保护："" / "/" / "0" / RootIDPersonalNew / RootIDPersonalOld / cred.RootID 必须全部在发请求前拒绝
	for _, rootID := range []string{"", "/", "0", RootIDPersonalNew, RootIDPersonalOld, "custom-root-id"} {
		if err := cli.Trash(ctx, []string{rootID}, true); err == nil {
			t.Fatalf("Trash 根 ID %q 应被拒绝", rootID)
		}
		if err := cli.Move(ctx, []string{rootID}, "dest-dir"); err == nil {
			t.Fatalf("Move 根 ID %q 应被拒绝", rootID)
		}
		if err := cli.Rename(ctx, rootID, "NewName", true); err == nil {
			t.Fatalf("Rename 根 ID %q 应被拒绝", rootID)
		}
	}
	if err := cli.Trash(ctx, []string{"file-1", "/"}, false); err == nil {
		t.Fatalf("Trash 混合包含根 ID 时应整体拒绝")
	}
	if err := cli.Move(ctx, []string{"file-1", RootIDPersonalOld}, "dest-dir"); err == nil {
		t.Fatalf("Move 混合包含旧版根 ID 时应整体拒绝")
	}
	mu.Lock()
	if upstreamCalls != 0 {
		t.Fatalf("根 ID 拦截阶段不应触发任何上游写请求，实际=%d", upstreamCalls)
	}
	mu.Unlock()

	// 2. 65 个 ID 自动按 50 + 15 分两批执行 Move 与 Trash
	ids := make([]string, 0, 65)
	for i := 1; i <= 65; i++ {
		ids = append(ids, fmt.Sprintf("f139-%03d", i))
	}
	if err := cli.Move(ctx, ids, "dest-dir-01"); err != nil {
		t.Fatalf("Move 65 项失败: %v", err)
	}
	if err := cli.Trash(ctx, ids, false); err != nil {
		t.Fatalf("Trash 65 项失败: %v", err)
	}
	mu.Lock()
	if len(moveChunkLens) != 2 || moveChunkLens[0] != 50 || moveChunkLens[1] != 15 {
		t.Fatalf("Move 分块不符合预期 (50/15): got=%v", moveChunkLens)
	}
	if len(trashChunkLens) != 2 || trashChunkLens[0] != 50 || trashChunkLens[1] != 15 {
		t.Fatalf("Trash 分块不符合预期 (50/15): got=%v", trashChunkLens)
	}
	mu.Unlock()

	// 3. ModePersonalOld 不支持 Move，仍返回 ErrUnsupportedMode
	cli.SyncCredential(Credential{
		Authorization: makeIssue165Auth(time.Now().Add(30 * 24 * time.Hour)),
		Mode:          ModePersonalOld,
	})
	if err := cli.Move(ctx, []string{"f139-001"}, "dest-dir-01"); !errors.Is(err, ErrUnsupportedMode) {
		t.Fatalf("旧版个人云 Move 应返回 ErrUnsupportedMode，实际=%v", err)
	}
}
