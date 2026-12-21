package cloud115

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestB03_TreeSyncFailClosedOnEmptyOrUnresolvedCID(t *testing.T) {
	ctx := context.Background()
	var listDirRootCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open/folder/get_info":
			// 模拟解析目标目录 CID 失败
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state":   false,
				"code":    404,
				"message": "folder not found",
			})
		case "/open/ufile/files":
			if r.URL.Query().Get("cid") == "0" {
				listDirRootCalls.Add(1)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"data": []map[string]any{
					{"fid": "root-secret-1", "pid": "0", "fn": "PrivateDoc.pdf", "pc": "pc-root", "fc": "1"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	store := NewMemoryTreeStore()
	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "mock-token"},
		APIQPS:         1000,
		DownURLQPS:     1000,
		TreeStore:      store,
	})
	syncer := NewTreeSynchronizer(cli, []WatchRoot{
		{CID: "", CloudPath: "/media/movies"},
	})

	// 1. HealSingleCID 直接传空 CID + 子目录路径：必须 Fail-Closed 报错，严禁回退 "0"
	if _, err := syncer.HealSingleCID(ctx, "", "/media/movies"); err == nil {
		t.Fatalf("HealSingleCID 对子目录空 CID 必须 Fail-Closed 报错，严禁静默回退根目录 0")
	}
	// 2. HealSingleCID 误传 "0" + 子目录路径：同样必须拒绝
	if _, err := syncer.HealSingleCID(ctx, "0", "/media/movies"); err == nil {
		t.Fatalf("HealSingleCID 对子目录误传 CID=0 必须报错拒绝")
	}
	// 3. OpenAPI 巡检路径解析 CID 失败：必须 Fail-Closed 报错中止，严禁请求根目录 cid=0 污染缓存
	if _, err := syncer.SyncIncremental(ctx); err == nil {
		t.Fatalf("WatchRoot 解析 CID 失败时 SyncIncremental 必须报错中止")
	}
	if listDirRootCalls.Load() != 0 {
		t.Fatalf("CID 解析失败时绝不允许回退扫描根目录 cid=0，实际请求次数=%d", listDirRootCalls.Load())
	}
	if n, _ := store.GetByFileID(ctx, "u115", "root-secret-1"); n != nil {
		t.Fatalf("根目录文件不应被写入子目录缓存前缀，实际=%+v", n)
	}

	// 4. 游标断层触发 cid_heal 时同样必须 Fail-Closed 报错中止
	_ = store.SetCursor(ctx, "u115", time.Now().Unix()-30*24*3600)
	cliWithCookie := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "mock-token"},
		APIQPS:         1000,
		DownURLQPS:     1000,
		Cookies:        []CookieCredential{{ID: "ck1", App: AppWeb, Cookie: "UID=1; CID=2; SEID=3"}},
		TreeStore:      store,
	})
	syncerHeal := NewTreeSynchronizer(cliWithCookie, []WatchRoot{
		{CID: "", CloudPath: "/media/movies"},
	})
	if _, err := syncerHeal.SyncIncremental(ctx); err == nil {
		t.Fatalf("断层自愈遇到子目录空 CID 且解析失败时必须 Fail-Closed 报错中止")
	}
	if listDirRootCalls.Load() != 0 {
		t.Fatalf("断层自愈失败时绝不允许回退扫描根目录 cid=0，实际=%d", listDirRootCalls.Load())
	}
}

func TestB04_LifeEventTruncatedResumePreservesChronologicalOrderAndMidnightCursor(t *testing.T) {
	ctx := context.Background()

	// 场景 1：跨分页上限截断时，旧事件（上传 fid-del 与 上传 fid-ren）在后页，
	// 新事件（删除 fid-del 与 改名 fid-ren）在首页。
	// 严禁第 1 轮先回放删除/改名、第 2 轮再回放旧上传导致复活已删文件或回滚文件名！
	t.Run("truncated_resume_strict_chronological_replay", func(t *testing.T) {
		const totalEvents = 2000 // > 64 + 9*200 = 1864，必然跨两轮截断
		baseTS := time.Now().Unix() - 4000
		initialCursor := baseTS - 10

		// 构造按 update_time 严格倒序排列的事件流（index 0 最新，index 1999 最旧）
		allEvents := make([]map[string]any, totalEvents)
		for i := 0; i < totalEvents; i++ {
			ts := baseTS + int64(totalEvents-i)
			allEvents[i] = map[string]any{
				"id":            fmt.Sprintf("ev-pad-%d", i),
				"type":          lifeTypeUploadFile,
				"file_id":       fmt.Sprintf("fid-pad-%d", i),
				"parent_id":     "0",
				"file_name":     fmt.Sprintf("pad-%04d.mkv", i),
				"pick_code":     fmt.Sprintf("pc-pad-%d", i),
				"file_size":     1024,
				"file_category": 1,
				"update_time":   ts,
			}
		}
		// index 1950（较旧，在第 2 轮）：上传 fid-del 与 fid-ren(旧名)
		allEvents[1950] = map[string]any{
			"id": "ev-old-upload-del", "type": lifeTypeUploadFile, "file_id": "fid-del",
			"parent_id": "0", "file_name": "WillDelete.mkv", "pick_code": "pc-del",
			"file_size": 2048, "file_category": 1, "update_time": baseTS + 50,
		}
		allEvents[1951] = map[string]any{
			"id": "ev-old-upload-ren", "type": lifeTypeUploadFile, "file_id": "fid-ren",
			"parent_id": "0", "file_name": "OldName.mkv", "pick_code": "pc-ren",
			"file_size": 2048, "file_category": 1, "update_time": baseTS + 49,
		}
		// index 5（较新，在第 1 轮）：删除 fid-del，改名 fid-ren -> NewName.mkv
		allEvents[5] = map[string]any{
			"id": "ev-new-delete-del", "type": lifeTypeDeleteFile, "file_id": "fid-del",
			"parent_id": "0", "file_name": "WillDelete.mkv", "pick_code": "pc-del",
			"file_size": 2048, "file_category": 1, "update_time": baseTS + totalEvents - 5,
		}
		allEvents[6] = map[string]any{
			"id": "ev-new-rename-ren", "type": lifeTypeFileRename, "file_id": "fid-ren",
			"parent_id": "0", "file_name": "NewName.mkv", "pick_code": "pc-ren",
			"file_size": 2048, "file_category": 1, "update_time": baseTS + totalEvents - 6,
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
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"data": map[string]any{
					"count":     len(allEvents),
					"next_page": end < len(allEvents),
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
			Cookies:       []CookieCredential{{ID: "ck1", App: AppWeb, Cookie: "UID=1; CID=2; SEID=3"}},
			TreeStore:     store,
		})
		syncer := NewTreeSynchronizer(cli, nil)

		// 第 1 轮截断：暂存不提前回放
		res1, err := syncer.SyncIncremental(ctx)
		if err != nil {
			t.Fatalf("round 1 failed: %v", err)
		}
		if len(res1.Changes) != 0 {
			t.Fatalf("截断未追平前不应提前回放新事件，实际=%d", len(res1.Changes))
		}
		// 第 2 轮补齐：严格正序回放，先上传后删除/改名
		res2, err := syncer.SyncIncremental(ctx)
		if err != nil {
			t.Fatalf("round 2 failed: %v", err)
		}
		if len(res2.Changes) != totalEvents {
			t.Fatalf("追平后应回放全部 %d 条事件，实际=%d", totalEvents, len(res2.Changes))
		}
		if n, _ := store.GetByFileID(ctx, "u115", "fid-del"); n != nil {
			t.Fatalf("已删除文件 fid-del 绝不能因截断续传乱序回放而复活，实际=%+v", n)
		}
		renNode, _ := store.GetByFileID(ctx, "u115", "fid-ren")
		if renNode == nil || renNode.CloudPath != "/NewName.mkv" {
			t.Fatalf("改名文件 fid-ren 应保持最新路径 /NewName.mkv，绝不能被旧上传覆写，实际=%+v", renNode)
		}
	})

	// 场景 2：东八区跨午夜续传不得将游标推进至次日 now-60，否则次日 00:00~now-60 事件永久丢失
	t.Run("cross_midnight_resume_does_not_skip_new_day_events", func(t *testing.T) {
		day1Late := time.Date(2026, 12, 20, 23, 59, 40, 0, cloud115CST)
		day2Early := time.Date(2026, 12, 21, 0, 2, 0, 0, cloud115CST)
		day2EventTS := time.Date(2026, 12, 21, 0, 0, 30, 0, cloud115CST).Unix()
		day1Cursor := time.Date(2026, 12, 20, 23, 50, 0, 0, cloud115CST).Unix()

		// 构造 1900 条 12-20 晚间事件（触发截断）+ 1 条 12-21 00:00:30 新日事件
		day1Events := make([]map[string]any, 1900)
		for i := 0; i < len(day1Events); i++ {
			ts := day1Late.Unix() - int64(i/10)
			day1Events[i] = map[string]any{
				"id": fmt.Sprintf("d1-%d", i), "type": lifeTypeUploadFile,
				"file_id": fmt.Sprintf("fid-d1-%d", i), "parent_id": "0",
				"file_name": fmt.Sprintf("d1-%04d.mkv", i), "pick_code": fmt.Sprintf("pc-d1-%d", i),
				"file_size": 1024, "file_category": 1, "update_time": ts,
			}
		}
		day2Events := []map[string]any{
			{
				"id": "d2-midnight-1", "type": lifeTypeUploadFile,
				"file_id": "fid-day2-new", "parent_id": "0",
				"file_name": "AfterMidnight.mkv", "pick_code": "pc-d2",
				"file_size": 4096, "file_category": 1, "update_time": day2EventTS,
			},
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/behavior/detail" {
				http.NotFound(w, r)
				return
			}
			dateParam := strings.TrimSpace(r.URL.Query().Get("date"))
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			if limit <= 0 {
				limit = 64
			}
			var src []map[string]any
			if dateParam == "2026-12-20" {
				src = day1Events
			} else {
				src = append(append([]map[string]any(nil), day2Events...), day1Events...)
			}
			if offset > len(src) {
				offset = len(src)
			}
			end := offset + limit
			if end > len(src) {
				end = len(src)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"data": map[string]any{
					"count":     len(src),
					"next_page": end < len(src),
					"list":      src[offset:end],
				},
			})
		}))
		defer srv.Close()

		store := NewMemoryTreeStore()
		_ = store.SetCursor(ctx, "u115", day1Cursor)
		cli := NewClient(Config{
			StorageSlug:   "u115",
			WebAPIBaseURL: srv.URL,
			APIQPS:        1000,
			DownURLQPS:    1000,
			Cookies:       []CookieCredential{{ID: "ck1", App: AppWeb, Cookie: "UID=1; CID=2; SEID=3"}},
			TreeStore:     store,
		})
		curClock := day1Late
		syncer := NewTreeSynchronizer(cli, nil)
		syncer.nowFunc = func() time.Time { return curClock }

		// 第 1 轮（12-20 23:59:40）：携带 date=2026-12-20 发生截断
		if _, err := syncer.SyncIncremental(ctx); err != nil {
			t.Fatalf("round 1 failed: %v", err)
		}

		// 时钟跨午夜到 12-21 00:02:00，第 2 轮用 pendingDateFilter=2026-12-20 续传完 12-20 剩余事件
		curClock = day2Early
		res2, err := syncer.SyncIncremental(ctx)
		if err != nil {
			t.Fatalf("round 2 failed: %v", err)
		}
		if res2.Cursor >= day2EventTS {
			t.Fatalf("跨午夜完成昨日分表续传后，游标绝不能推进到次日 now-60 越过次日事件 %d，实际 cursor=%d", day2EventTS, res2.Cursor)
		}

		// 第 3 轮（12-21 00:02:00）：因 cursor 仍在 12-20，自动不带 dateFilter 跨日查询，成功捕获次日 00:00:30 新事件
		if _, err := syncer.SyncIncremental(ctx); err != nil {
			t.Fatalf("round 3 failed: %v", err)
		}
		if n, _ := store.GetByFileID(ctx, "u115", "fid-day2-new"); n == nil || n.CloudPath != "/AfterMidnight.mkv" {
			t.Fatalf("跨午夜后次日 00:00:30 事件应完整入库零丢失，实际=%+v", n)
		}
	})
}

type b14MemoryOfflineStore struct {
	recs map[string]OfflineTaskRecord
}

func (s *b14MemoryOfflineStore) UpsertTask(_ context.Context, rec OfflineTaskRecord) error {
	if s.recs == nil {
		s.recs = make(map[string]OfflineTaskRecord)
	}
	s.recs[strings.ToLower(rec.InfoHash)] = rec
	return nil
}

func (s *b14MemoryOfflineStore) GetByInfoHash(_ context.Context, _, infoHash string) (*OfflineTaskRecord, error) {
	if r, ok := s.recs[strings.ToLower(infoHash)]; ok {
		cp := r
		return &cp, nil
	}
	return nil, nil
}

func (s *b14MemoryOfflineStore) ListTasks(_ context.Context, _ string) ([]OfflineTaskRecord, error) {
	out := make([]OfflineTaskRecord, 0, len(s.recs))
	for _, r := range s.recs {
		out = append(out, r)
	}
	return out, nil
}

func TestB14_ParseAnyInt64HandlesNegativeStringsAndOfflineFailureStopsPolling(t *testing.T) {
	if got := parseAnyInt64("-1"); got != -1 {
		t.Fatalf("parseAnyInt64(\"-1\") 应返回 -1，实际=%d", got)
	}
	if got := parseAnyInt64(" -42 "); got != -42 {
		t.Fatalf("parseAnyInt64(\" -42 \") 应返回 -42，实际=%d", got)
	}
	if got := parseAnyInt64("2"); got != 2 {
		t.Fatalf("parseAnyInt64(\"2\") 应返回 2，实际=%d", got)
	}
	if got := parseAnyInt64("abc"); got != 0 {
		t.Fatalf("parseAnyInt64(\"abc\") 应返回 0，实际=%d", got)
	}

	ctx := context.Background()
	const failHash = "abcdef0123456789abcdef0123456789abcdef01"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/open/offline/get_task_list" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// 115 接口返回字符串形式的 "-1" 表示离线下载失败
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state": true,
			"data": map[string]any{
				"page_count": "1",
				"count":      "1",
				"tasks": []map[string]any{
					{
						"info_hash":   failHash,
						"name":        "Broken.Magnet.2025",
						"status":      "-1",
						"percentDone": "0",
						"errcode":     "-10008",
						"error_msg":   "种子无效",
					},
				},
			},
		})
	}))
	defer srv.Close()

	store := &b14MemoryOfflineStore{
		recs: map[string]OfflineTaskRecord{
			failHash: {
				InfoHash:      failHash,
				Name:          "Broken.Magnet.2025",
				Status:        0,
				TransferState: "pending",
			},
		},
	}
	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "mock-token"},
		APIQPS:         1000,
		DownURLQPS:     1000,
		OfflineStore:   store,
	})

	if _, err := cli.PollOfflineTasks(ctx); err != nil {
		t.Fatalf("PollOfflineTasks failed: %v", err)
	}
	updated := store.recs[failHash]
	if updated.Status != -1 || updated.TransferState != "failed" {
		t.Fatalf("115 离线返回字符串 status=\"-1\" 时必须标记 Status=-1 且 TransferState=failed 终止死轮询，实际=%+v", updated)
	}
}
