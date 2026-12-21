package cloud115

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestBug186_LifeEventPaginationTruncationDoesNotAdvanceCursor 验证 BUG-186：
// 115 生活事件达到分页上限（lifeEventMaxPages）发生截断时，首轮绝不将游标超前推进到最新事件时间戳，
// 次轮从断点 offset 继续补拉剩余旧事件（fid-1864 / fid-2200 / fid-2299），补齐后才推进游标。
func TestBug186_LifeEventPaginationTruncationDoesNotAdvanceCursor(t *testing.T) {
	ctx := context.Background()
	const totalEvents = 2300
	baseTS := time.Now().Unix() - 5000
	initialCursor := baseTS - 10

	// 构造 2300 条按 update_time 严格倒序排列的新增文件事件（index 0 最新，index 2299 最旧）
	allEvents := make([]map[string]any, totalEvents)
	for i := 0; i < totalEvents; i++ {
		ts := baseTS + int64(totalEvents-i)
		allEvents[i] = map[string]any{
			"id":            fmt.Sprintf("ev-%d", i),
			"type":          lifeTypeUploadFile,
			"file_id":       fmt.Sprintf("fid-%d", i),
			"parent_id":     "0",
			"file_name":     fmt.Sprintf("movie-%04d.mkv", i),
			"pick_code":     fmt.Sprintf("pc-%d", i),
			"file_size":     1024,
			"file_category": 1,
			"update_time":   ts,
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/behavior/detail" {
			http.NotFound(w, r)
			return
		}
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 64
		}
		if offset > len(allEvents) {
			offset = len(allEvents)
		}
		end := offset + limit
		if end > len(allEvents) {
			end = len(allEvents)
		}
		nextPage := end < len(allEvents)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state": true,
			"data": map[string]any{
				"count":     len(allEvents),
				"next_page": nextPage,
				"list":      allEvents[offset:end],
			},
		})
	}))
	defer srv.Close()

	store := NewMemoryTreeStore()
	_ = store.SetCursor(ctx, "u115", initialCursor)
	cli := NewClient(Config{
		StorageSlug:   "u115",
		WebAPIBaseURL: srv.URL,
		APIQPS:        1000,
		DownURLQPS:    1000,
		Cookies: []CookieCredential{
			{ID: "ck1", App: AppWeb, Cookie: "UID=1; CID=2; SEID=3"},
		},
		TreeStore: store,
	})
	syncer := NewTreeSynchronizer(cli, nil)

	// 第 1 轮：达到 10 页上限（64 + 9*200 = 1864 条），发生截断；
	// 按 B-04 正序回放契约，截断未追平至 cursor 前暂存新事件、不提前回放且游标保持不变。
	res1, err := syncer.SyncIncremental(ctx)
	if err != nil {
		t.Fatalf("首轮 SyncIncremental 失败: %v", err)
	}
	if len(res1.Changes) != 0 {
		t.Fatalf("首轮截断未追平至游标边界前不应提前乱序回放，期望 0 条变更，实际=%d", len(res1.Changes))
	}
	curAfter1, _ := store.GetCursor(ctx, "u115")
	if curAfter1 != initialCursor {
		t.Fatalf("BUG-186 回归：发生截断时游标不得超前推进！期望保持 %d，实际=%d (res.Cursor=%d)", initialCursor, curAfter1, res1.Cursor)
	}
	if res1.Cursor != initialCursor {
		t.Fatalf("首轮返回 Cursor 应保持旧游标 %d，实际=%d", initialCursor, res1.Cursor)
	}

	// 第 2 轮：续传补齐剩余 436 条旧事件（fid-1864..fid-2299），追平后一次性按严格时间正序回放全部 2300 条并推进游标
	res2, err := syncer.SyncIncremental(ctx)
	if err != nil {
		t.Fatalf("次轮 SyncIncremental 失败: %v", err)
	}
	if len(res2.Changes) != totalEvents {
		t.Fatalf("次轮追平后应统一正序回放全部 %d 条事件，实际=%d", totalEvents, len(res2.Changes))
	}
	for _, wantFID := range []string{"fid-0", "fid-1863", "fid-1864", "fid-2200", "fid-2299"} {
		if n, _ := store.GetByFileID(ctx, "u115", wantFID); n == nil {
			t.Fatalf("事件 %s 应完整入库，实际缺失", wantFID)
		}
	}
	curAfter2, _ := store.GetCursor(ctx, "u115")
	latestTS := baseTS + totalEvents
	if curAfter2 < latestTS {
		t.Fatalf("补齐全部事件后游标应推进至 >= %d，实际=%d", latestTS, curAfter2)
	}
}

// TestBug187_DirectoryRenameMoveDeleteCascadesDescendants 验证 BUG-187：
// TreeSubtreeStore 接口由 MemoryTreeStore 实现，目录重命名/移动/删除时级联更新或清除全部后代节点。
func TestBug187_DirectoryRenameMoveDeleteCascadesDescendants(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryTreeStore()
	var _ TreeSubtreeStore = store

	nowTS := time.Now().Unix() - 10
	_ = store.SetCursor(ctx, "u115", nowTS-5)

	// 预置目录 P (/Old/) + 后代 C (/Old/ep.mkv) 与目录 Q (/Gone/) + 后代 D (/Gone/ep.mkv) + 无关兄弟 (/Old2/keep.mkv)
	seedNodes := []CloudTreeNode{
		{StorageSlug: "u115", RemoteFileID: "P", ParentCID: "0", CloudPath: "/Old/", IsDir: true},
		{StorageSlug: "u115", RemoteFileID: "C", ParentCID: "P", CloudPath: "/Old/ep.mkv", PickCode: "pcC", IsDir: false},
		{StorageSlug: "u115", RemoteFileID: "Q", ParentCID: "0", CloudPath: "/Gone/", IsDir: true},
		{StorageSlug: "u115", RemoteFileID: "D", ParentCID: "Q", CloudPath: "/Gone/ep.mkv", PickCode: "pcD", IsDir: false},
		{StorageSlug: "u115", RemoteFileID: "K", ParentCID: "0", CloudPath: "/Old2/keep.mkv", PickCode: "pcK", IsDir: false},
	}
	for _, n := range seedNodes {
		_ = store.UpsertNode(ctx, n)
	}

	// LifeEvent：P 改名为 New，Q 被删除
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state": true,
			"data": map[string]any{
				"count":     2,
				"next_page": false,
				"list": []map[string]any{
					{
						"id": "ev-del-q", "type": lifeTypeDeleteFile,
						"file_id": "Q", "parent_id": "0", "file_name": "Gone",
						"file_category": 0, "update_time": nowTS + 2,
					},
					{
						"id": "ev-ren-p", "type": lifeTypeFolderRename,
						"file_id": "P", "parent_id": "0", "file_name": "New",
						"file_category": 0, "update_time": nowTS + 1,
					},
				},
			},
		})
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:   "u115",
		WebAPIBaseURL: srv.URL,
		APIQPS:        1000,
		DownURLQPS:    1000,
		Cookies: []CookieCredential{
			{ID: "ck1", App: AppWeb, Cookie: "UID=1; CID=2; SEID=3"},
		},
		TreeStore: store,
	})
	syncer := NewTreeSynchronizer(cli, nil)
	if _, err := syncer.SyncIncremental(ctx); err != nil {
		t.Fatalf("SyncIncremental 失败: %v", err)
	}

	// 校验 P 改名后：C 的路径已级联更新为 /New/ep.mkv，旧路径 /Old/ep.mkv 不存在
	if oldC, _ := store.GetByPath(ctx, "u115", "/Old/ep.mkv"); oldC != nil {
		t.Fatalf("BUG-187：旧路径 /Old/ep.mkv 仍残留在缓存中: %+v", oldC)
	}
	newC, _ := store.GetByPath(ctx, "u115", "/New/ep.mkv")
	if newC == nil || newC.RemoteFileID != "C" {
		t.Fatalf("BUG-187：后代 C 未级联更新到 /New/ep.mkv，实际=%+v", newC)
	}
	// 校验 Q 删除后：D 也被级联删除，绝无幽灵记录
	if ghostD, _ := store.GetByFileID(ctx, "u115", "D"); ghostD != nil {
		t.Fatalf("BUG-187：已删目录 Q 的后代 D 仍残留幽灵记录: %+v", ghostD)
	}
	if ghostDByPath, _ := store.GetByPath(ctx, "u115", "/Gone/ep.mkv"); ghostDByPath != nil {
		t.Fatalf("BUG-187：/Gone/ep.mkv 仍残留幽灵记录: %+v", ghostDByPath)
	}
	// 校验前缀近似但无关目录 /Old2/keep.mkv 不受影响
	if keepK, _ := store.GetByPath(ctx, "u115", "/Old2/keep.mkv"); keepK == nil {
		t.Fatalf("无关节点 /Old2/keep.mkv 不应被误改或误删")
	}
}

// TestBug188_CalcRangeSHA1RejectsOutOfBoundsAndOverflow 验证 BUG-188：
// 区间越界、完全越界 EOF 及溢出范围均必须报错，合法范围返回准确大写 SHA1。
func TestBug188_CalcRangeSHA1RejectsOutOfBoundsAndOverflow(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), "tiny.bin")
	if err := os.WriteFile(tmp, []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. 合法区间 [0, 2]
	got, err := CalcRangeSHA1(tmp, 0, 2)
	if err != nil {
		t.Fatalf("合法区间 [0,2] 不应报错: %v", err)
	}
	wantSum := sha1.Sum([]byte("abc"))
	want := strings.ToUpper(hex.EncodeToString(wantSum[:]))
	if got != want {
		t.Fatalf("合法区间 SHA1 不匹配: got=%s want=%s", got, want)
	}

	// 2. 部分越界 [0, 9]
	if h, err := CalcRangeSHA1(tmp, 0, 9); err == nil {
		t.Fatalf("BUG-188：部分越界 [0,9] 必须报错，实际返回 nil hash=%s", h)
	}
	// 3. 完全越界 [10, 20]
	if h, err := CalcRangeSHA1(tmp, 10, 20); err == nil {
		t.Fatalf("BUG-188：完全越界 [10,20] 必须报错，实际返回 nil hash=%s", h)
	}
	// 4. 长度溢出 [0, math.MaxInt64]
	if h, err := CalcRangeSHA1(tmp, 0, math.MaxInt64); err == nil {
		t.Fatalf("BUG-188：溢出区间 [0,MaxInt64] 必须报错，实际返回 nil hash=%s", h)
	}
}
