package cloud115

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIssue206_Offline10008_TopLevelSameDirAdopt(t *testing.T) {
	const (
		targetDirCID  = "2981001"
		downloadingH  = "0123456789abcdef0123456789abcdef01234567"
		completedH    = "1123456789abcdef0123456789abcdef01234567"
		failedH       = "2123456789abcdef0123456789abcdef01234567"
		ed2kMD4       = "3123456789abcdef0123456789abcdef"
		ed2kRemoteH   = "4123456789abcdef0123456789abcdef01234567"
		ed2kRawLink   = "ed2k://|file|TestOfflineShow.2026.mkv|2097152|" + ed2kMD4 + "|/"
	)

	var listCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/offline/get_quota_info":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"count": 100, "surplus": 95}})
		case "/open/offline/add_task_urls":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state":   false,
				"code":    10008,
				"message": "任务已存在，请勿输入重复的链接地址",
			})
		case "/open/offline/get_task_list":
			listCalls.Add(1)
			page := r.URL.Query().Get("page")
			if page == "2" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"page_count": 2,
						"count":      4,
						"page_size":  2,
						"tasks": []map[string]any{
							{
								"info_hash":   failedH,
								"name":        "TestOfflineShow.Failed.2026.mkv",
								"status":      -1,
								"percentDone": 12.5,
								"path_id":     targetDirCID,
								"error_msg":   "远端无有效做种源",
							},
							{
								"info_hash":   ed2kRemoteH,
								"name":        "TestOfflineShow.2026.mkv",
								"status":      2,
								"percentDone": 100,
								"file_id":     "88002026",
								"wp_path_id":  targetDirCID,
								"url":         ed2kRawLink,
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"page_count": 2,
					"count":      4,
					"page_size":  2,
					"tasks": []map[string]any{
						{
							"info_hash":   downloadingH,
							"name":        "TestOfflineShow.Downloading.2026.mkv",
							"status":      1,
							"percentDone": 58.5,
							"wp_path_id":  targetDirCID,
						},
						{
							"info_hash":   completedH,
							"name":        "TestOfflineShow.Completed.2026.mkv",
							"status":      2,
							"percentDone": 100,
							"file_id":     "88002025",
							"wp_path_id":  targetDirCID,
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "test-token"},
		APIQPS:         100,
	})
	defer cli.Close()

	ctx := context.Background()

	// 1. 下载中任务：同目录安全认领，保持 pending 与真实进度
	recDL, err := cli.AddOfflineTask(ctx, "magnet:?xt=urn:btih:"+downloadingH+"&dn=LocalHint", targetDirCID, "2999001")
	if err != nil {
		t.Fatalf("顶层 code=10008 同目录下载中任务应安全认领，实际失败: %v", err)
	}
	if recDL.Name != "TestOfflineShow.Downloading.2026.mkv" || recDL.Status != 1 || recDL.Percent != 58.5 || recDL.WPPathID != targetDirCID || recDL.TransferState != "pending" || recDL.TargetCID != "2999001" {
		t.Fatalf("认领记录字段异常: %+v", recDL)
	}
	storedDL, _ := cli.OfflineStore().GetByInfoHash(ctx, "u115", downloadingH)
	if storedDL == nil || storedDL.WPPathID != targetDirCID || storedDL.Percent != 58.5 {
		t.Fatalf("认领记录未正确落盘 offlineStore: %+v", storedDL)
	}

	// 2. 已完成任务：同目录安全认领，保留 file_id 与 status=2 且 transfer_state=pending 以便巡检整理
	recDone, err := cli.AddOfflineTask(ctx, "magnet:?xt=urn:btih:"+completedH, targetDirCID, "")
	if err != nil {
		t.Fatalf("顶层 code=10008 同目录已完成任务应安全认领，实际失败: %v", err)
	}
	if recDone.Status != 2 || recDone.Percent != 100 || recDone.FileID != "88002025" || recDone.TransferState != "pending" {
		t.Fatalf("已完成任务认领字段异常: %+v", recDone)
	}

	// 3. 第 2 页命中 + path_id 回退 + 远端失败态：保留 failed 与错误文案供查看删除
	recFail, err := cli.AddOfflineTask(ctx, "magnet:?xt=urn:btih:"+failedH, targetDirCID, "")
	if err != nil {
		t.Fatalf("第 2 页 path_id 回退同目录失败态任务应安全认领，实际失败: %v", err)
	}
	if recFail.Status != -1 || recFail.TransferState != "failed" || recFail.LastError != "远端无有效做种源" || recFail.WPPathID != targetDirCID {
		t.Fatalf("远端失败态认领字段异常: %+v", recFail)
	}

	// 4. ed2k 归一化 URL 匹配并回填远端真实 info_hash
	recED2K, err := cli.AddOfflineTask(ctx, ed2kRawLink, targetDirCID, "")
	if err != nil {
		t.Fatalf("ed2k code=10008 同目录任务应按 URL 精确匹配安全认领，实际失败: %v", err)
	}
	if recED2K.InfoHash != ed2kRemoteH || recED2K.FileID != "88002026" || recED2K.WPPathID != targetDirCID {
		t.Fatalf("ed2k 认领记录字段异常: %+v", recED2K)
	}
	if listCalls.Load() == 0 {
		t.Fatalf("应触发按需分页查询 /open/offline/get_task_list")
	}
}

func TestIssue206_Offline10008_DataItemErrCodeSameDirAdopt(t *testing.T) {
	const (
		targetDirCID = "2981001"
		taskHash     = "5123456789abcdef0123456789abcdef01234567"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/offline/get_quota_info":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"count": 100, "surplus": 90}})
		case "/open/offline/add_task_urls":
			// 模拟顶层 state=true/code=0，但 data[] 子项返回 errcode=10008
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"code":  0,
				"data": []map[string]any{
					{
						"state":   false,
						"errcode": 10008,
						"message": "任务已存在，请勿输入重复的链接地址",
					},
				},
			})
		case "/open/offline/get_task_list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"page_count": 1,
					"tasks": []map[string]any{
						{
							"info_hash":   taskHash,
							"name":        "TestOfflineShow.SubItem.2026.mkv",
							"status":      1,
							"percentDone": 33.0,
							"wp_path_id":  targetDirCID,
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "test-token"},
		APIQPS:         100,
	})
	defer cli.Close()

	rec, err := cli.AddOfflineTask(context.Background(), "magnet:?xt=urn:btih:"+taskHash, targetDirCID, "")
	if err != nil {
		t.Fatalf("data[] 子项 errcode=10008 同目录应安全认领，实际失败: %v", err)
	}
	if rec.Name != "TestOfflineShow.SubItem.2026.mkv" || rec.WPPathID != targetDirCID || rec.Percent != 33.0 {
		t.Fatalf("子项 errcode=10008 认领字段不符: %+v", rec)
	}
	stored, _ := cli.OfflineStore().GetByInfoHash(context.Background(), "u115", taskHash)
	if stored == nil || stored.WPPathID != targetDirCID {
		t.Fatalf("子项认领未落盘本地 offlineStore: %+v", stored)
	}
}

func TestIssue206_Offline10008_FailClosedGuards(t *testing.T) {
	const (
		targetDirCID   = "2981001"
		otherDirCID    = "2982002"
		mismatchHash   = "6123456789abcdef0123456789abcdef01234567"
		emptyRemoteH   = "7123456789abcdef0123456789abcdef01234567"
		zeroRemoteH    = "8123456789abcdef0123456789abcdef01234567"
		notFoundHash   = "9123456789abcdef0123456789abcdef01234567"
		emptyTargetH   = "a123456789abcdef0123456789abcdef01234567"
		zeroTargetH    = "b123456789abcdef0123456789abcdef01234567"
	)

	var listCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/offline/get_quota_info":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"count": 100, "surplus": 90}})
		case "/open/offline/add_task_urls":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state":   false,
				"code":    10008,
				"message": "任务已存在，请勿输入重复的链接地址",
			})
		case "/open/offline/get_task_list":
			listCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"page_count": 1,
					"tasks": []map[string]any{
						{
							"info_hash":   mismatchHash,
							"name":        "Private.OtherDir.2026.mkv",
							"status":      2,
							"percentDone": 100,
							"file_id":     "990011",
							"wp_path_id":  otherDirCID,
						},
						{
							"info_hash":   emptyRemoteH,
							"name":        "Unknown.Dir.2026.mkv",
							"status":      1,
							"percentDone": 50,
							"wp_path_id":  "",
						},
						{
							"info_hash":   zeroRemoteH,
							"name":        "Root.Dir.2026.mkv",
							"status":      1,
							"percentDone": 50,
							"wp_path_id":  "0",
							"path_id":     "0",
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "test-token"},
		APIQPS:         100,
	})
	defer cli.Close()
	ctx := context.Background()

	// 1. 异目录 Fail-Closed：拒绝认领、本地表零写入、文案脱敏不含其他目录 CID
	if _, err := cli.AddOfflineTask(ctx, "magnet:?xt=urn:btih:"+mismatchHash, targetDirCID, ""); err == nil {
		t.Fatalf("异目录 code=10008 必须拒绝认领")
	} else {
		if !strings.Contains(err.Error(), "保存目录与本次目标目录不一致") {
			t.Fatalf("异目录错误提示不清晰: %v", err)
		}
		if strings.Contains(err.Error(), otherDirCID) {
			t.Fatalf("异目录错误提示不应泄露其他目录 CID: %v", err)
		}
	}

	// 2. 远端 wp_path_id 为空或 "0" -> Fail-Closed 拒绝
	for _, h := range []string{emptyRemoteH, zeroRemoteH} {
		if _, err := cli.AddOfflineTask(ctx, "magnet:?xt=urn:btih:"+h, targetDirCID, ""); err == nil {
			t.Fatalf("远端无有效保存目录时必须拒绝认领: hash=%s", h)
		} else if !strings.Contains(err.Error(), "未返回有效保存目录") {
			t.Fatalf("远端目录缺失错误文案不清晰: %v", err)
		}
	}

	// 3. 远端分页内未找到匹配任务 -> 拒绝盲目建表并返回含 code=10008 的清晰提示
	if _, err := cli.AddOfflineTask(ctx, "magnet:?xt=urn:btih:"+notFoundHash, targetDirCID, ""); err == nil {
		t.Fatalf("远端未查到匹配任务时必须拒绝建表")
	} else if !strings.Contains(err.Error(), "10008") || !strings.Contains(err.Error(), "未找到匹配任务") {
		t.Fatalf("未找到任务错误文案应含 code=10008 与明确提示: %v", err)
	}

	// 4. 本次提交 wpPathID 为空或 "0" -> Fail-Closed 拒绝且不额外查询远端列表
	callsBefore := listCalls.Load()
	for _, tc := range []struct {
		hash string
		wp   string
	}{
		{emptyTargetH, ""},
		{zeroTargetH, "0"},
	} {
		if _, err := cli.AddOfflineTask(ctx, "magnet:?xt=urn:btih:"+tc.hash, tc.wp, ""); err == nil {
			t.Fatalf("本次未确定有效子目录(wp=%q)时必须拒绝认领", tc.wp)
		} else if !strings.Contains(err.Error(), "10008") {
			t.Fatalf("缺少目标目录错误文案应包含 code=10008: %v", err)
		}
	}
	if listCalls.Load() != callsBefore {
		t.Fatalf("本次未确定有效子目录时不应额外请求 get_task_list: before=%d after=%d", callsBefore, listCalls.Load())
	}

	// 校验本地 offlineStore 严格零写入
	all, err := cli.OfflineStore().ListTasks(ctx, "u115")
	if err != nil {
		t.Fatalf("查询本地追踪表失败: %v", err)
	}
	if len(all) != 0 {
		t.Fatalf("Fail-Closed 场景下本地表必须严格零写入，实际写入=%d (%+v)", len(all), all)
	}
}

func TestIssue206_PollOfflineTasks_StillIsolatesExternalTasks(t *testing.T) {
	const (
		targetDirCID = "2981001"
		trackedHash  = "c123456789abcdef0123456789abcdef01234567"
		externalHash = "d123456789abcdef0123456789abcdef01234567"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/offline/get_quota_info":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"count": 100, "surplus": 90}})
		case "/open/offline/add_task_urls":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": true})
		case "/open/offline/get_task_list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"page_count": 1,
					"tasks": []map[string]any{
						{
							"info_hash":   trackedHash,
							"name":        "TestOfflineShow.Tracked.2026.mkv",
							"status":      2,
							"percentDone": 100,
							"file_id":     "88003001",
							"wp_path_id":  targetDirCID,
						},
						{
							"info_hash":   externalHash,
							"name":        "External.Manual.Private.2026.mkv",
							"status":      2,
							"percentDone": 100,
							"file_id":     "88003002",
							"wp_path_id":  targetDirCID, // 即使位于同一目录，PollOfflineTasks 仍绝不被动导入
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cli := NewClient(Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: srv.URL,
		WebAPIBaseURL:  srv.URL,
		OpenAPI:        OpenAPICredential{AccessToken: "test-token"},
		APIQPS:         100,
	})
	defer cli.Close()
	ctx := context.Background()

	if _, err := cli.AddOfflineTask(ctx, "magnet:?xt=urn:btih:"+trackedHash, targetDirCID, ""); err != nil {
		t.Fatalf("提交已追踪任务失败: %v", err)
	}

	ready, err := cli.PollOfflineTasks(ctx)
	if err != nil {
		t.Fatalf("PollOfflineTasks 失败: %v", err)
	}
	if len(ready) != 1 || ready[0].InfoHash != trackedHash {
		t.Fatalf("PollOfflineTasks 只能返回本地已追踪任务，实际=%+v", ready)
	}
	if ext, _ := cli.OfflineStore().GetByInfoHash(ctx, "u115", externalHash); ext != nil {
		t.Fatalf("PollOfflineTasks 绝不得被动导入 115 外部手动任务: %+v", ext)
	}
}
