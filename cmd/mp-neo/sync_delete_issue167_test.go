package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
)

// TestIssue167_E2E_PartialFailureIdempotentResume 验证 Issue #167 端到端链路：
// 1. 整季 5 集 auto_both 删除时，第 3 集云端临时故障导致中断并回滚 pending（不卡死 executing）；
// 2. 云端先删、本地 STRM 后删：第 3 集因云端失败保留 strm_record，不会变成永久孤儿；
// 3. 重试前手工模拟前序残缺状态（本地 .strm 已消失、云端已 NotFound），通过 HTTP 审批接口重试后全部 5 集云端与 strm_record 幂等清干净。
func TestIssue167_E2E_PartialFailureIdempotentResume(t *testing.T) {
	ctx := context.Background()
	app, _, authReq, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	// 模拟 115 OpenAPI 服务：维护 5 集云端文件；第 3 集首次删除注入 500 故障
	var mu sync.Mutex
	cloudFiles := map[string]string{
		"/media/TV/Sample Show/Season 01/Sample.Show.S01E01.mkv": "fid-01",
		"/media/TV/Sample Show/Season 01/Sample.Show.S01E02.mkv": "fid-02",
		"/media/TV/Sample Show/Season 01/Sample.Show.S01E03.mkv": "fid-03",
		"/media/TV/Sample Show/Season 01/Sample.Show.S01E04.mkv": "fid-04",
		"/media/TV/Sample Show/Season 01/Sample.Show.S01E05.mkv": "fid-05",
	}
	idToPath := map[string]string{}
	for p, fid := range cloudFiles {
		idToPath[fid] = p
	}
	var failEP3 atomic.Bool
	failEP3.Store(true)

	u115Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/open/folder/get_info":
			p := r.FormValue("path")
			mu.Lock()
			fid, ok := cloudFiles[p]
			mu.Unlock()
			if !ok {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state":   false,
					"code":    430004,
					"message": "not found",
					"data":    []any{},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"code":  0,
				"data": map[string]any{
					"file_id":   fid,
					"file_name": filepath.Base(p),
					"file_type": "1",
				},
			})
		case "/open/ufile/delete":
			fid := r.FormValue("file_ids")
			if fid == "fid-03" && failEP3.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"state":false,"message":"temporary cloud failure"}`))
				return
			}
			mu.Lock()
			p, ok := idToPath[fid]
			if ok {
				if _, stillThere := cloudFiles[p]; stillThere {
					delete(cloudFiles, p)
					mu.Unlock()
					_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0})
					return
				}
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state":   false,
				"code":    430004,
				"message": "file not found",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer u115Srv.Close()

	// 使用指向模拟 115 OpenAPI 服务的客户端装配 OnExecuteDelete（虚拟占位令牌，零真实凭据）
	mockCloud115 := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: u115Srv.URL,
		WebAPIBaseURL:  u115Srv.URL,
		APIQPS:         100,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken:  "synthetic_access_token_issue167",
			RefreshToken: "synthetic_refresh_token_issue167",
		},
	})
	defer mockCloud115.Close()
	app.WebhookProc.OnExecuteDelete = buildSyncDeleteExecutor(
		app.DB,
		mockCloud115,
		app.Cloud139,
		app.StrmWriter,
		app.Bootstrap.ConfigDir,
		app.Bootstrap.DBSQLitePath,
		app.APIServer.Deps().DefaultStrmRoot,
		app.APIServer.Deps().DefaultRedirectBaseURL,
	)

	// 准备整季 5 集本地 .strm 与 strm_record
	strmRoot := filepath.Join(t.TempDir(), "local_strm")
	seasonDir := filepath.Join(strmRoot, "TV", "Sample Show", "Season 01")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := app.DB.SetConfig(ctx, "U115StrmConfig", map[string]any{"strm_output_dir": strmRoot}); err != nil {
		t.Fatal(err)
	}
	saveResp := authReq(http.MethodPost, "/api/v1/cloud/sync-delete/config", map[string]any{
		"enabled":          true,
		"mode":             "auto_both",
		"notify_telegram":  false,
		"skip_virtual":     true,
		"emby_path_prefix": "/media/strm",
	})
	_ = readTestRespBody(t, saveResp)
	if err := app.Bus.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}

	for i := 1; i <= 5; i++ {
		epName := fmt.Sprintf("Sample.Show.S01E%02d", i)
		strmPath := filepath.Join(seasonDir, epName+".strm")
		if err := os.WriteFile(strmPath, []byte("http://example.invalid/redirect/p/pc001/"+epName+".mkv\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := app.DB.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath:     strmPath,
			MediaRelPath: fmt.Sprintf("TV/Sample Show/Season 01/%s.mkv", epName),
			StorageSlug:  "u115",
			RemoteFileID: fmt.Sprintf("fid-%02d", i),
			PickCode:     fmt.Sprintf("pc%02d", i),
			CloudPath:    fmt.Sprintf("/media/TV/Sample Show/Season 01/%s.mkv", epName),
			Source:       "organize",
		}); err != nil {
			t.Fatal(err)
		}
	}

	// 触发整季自动删除（第 3 集注入失败）
	rec, err := app.WebhookProc.HandleWebhook(ctx, &mediaserver.WebhookEvent{
		ServerName: "Emby-Test",
		Event:      "media_del",
		ItemID:     "season-01",
		ItemName:   "Sample Show Season 01",
		ItemType:   "Season",
		ItemPath:   "/media/strm/TV/Sample Show/Season 01",
	})
	if err != nil {
		t.Fatalf("首次整季自动删除不应返回回滚异常: %v", err)
	}
	if err := app.WebhookProc.WaitBackground(ctx); err != nil {
		t.Fatalf("等待首次后台执行失败: %v", err)
	}

	gotAfterFail, err := app.DB.GetEmbyDeleteConfirmByID(ctx, rec.ID)
	if err != nil || gotAfterFail == nil || gotAfterFail.Status != "pending" {
		t.Fatalf("第 3 集云端失败后确认单必须回滚为 pending，实际=%+v err=%v", gotAfterFail, err)
	}
	// 验证第 3 集 strm_record 完整保留，可供后续断点续删
	ep3Rec, err := app.DB.GetStrmByPath(ctx, filepath.Join(seasonDir, "Sample.Show.S01E03.strm"))
	if err != nil || ep3Rec == nil {
		t.Fatalf("云端删除失败的第 3 集必须保留 strm_record 防止云端孤儿，实际=%+v err=%v", ep3Rec, err)
	}

	// 额外模拟残缺重试态：手动删除第 3 集的本地 .strm 文件，并把第 4 集在云端标记为已不存在（仅留一条 strm_record）
	_ = os.Remove(filepath.Join(seasonDir, "Sample.Show.S01E03.strm"))
	mu.Lock()
	delete(cloudFiles, "/media/TV/Sample Show/Season 01/Sample.Show.S01E04.mkv")
	mu.Unlock()
	if err := app.DB.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     filepath.Join(seasonDir, "Sample.Show.S01E04.strm"),
		MediaRelPath: "TV/Sample Show/Season 01/Sample.Show.S01E04.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "fid-04",
		PickCode:     "pc04",
		CloudPath:    "/media/TV/Sample Show/Season 01/Sample.Show.S01E04.mkv",
		Source:       "organize",
	}); err != nil {
		t.Fatal(err)
	}

	// 恢复 115 模拟服务并通过审批 API 幂等重试
	failEP3.Store(false)
	retryResp := authReq(http.MethodPost, fmt.Sprintf("/api/v1/cloud/emby-delete-confirm/%d/both", rec.ID), nil)
	retryBody := readTestRespBody(t, retryResp)
	if retryResp.StatusCode != http.StatusOK {
		t.Fatalf("审批重试 HTTP=%d body=%s", retryResp.StatusCode, string(retryBody))
	}
	var retryParsed struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(retryBody, &retryParsed); err != nil || !retryParsed.Success {
		t.Fatalf("审批重试应成功，实际=%s", string(retryBody))
	}
	if err := app.WebhookProc.WaitBackground(ctx); err != nil {
		t.Fatalf("等待重试后台完成失败: %v", err)
	}

	finalConfirm, err := app.DB.GetEmbyDeleteConfirmByID(ctx, rec.ID)
	if err != nil || finalConfirm == nil || finalConfirm.Status != "executed" {
		t.Fatalf("重试完成后确认单必须落盘为 executed，实际=%+v err=%v", finalConfirm, err)
	}
	remainingStrms, err := app.DB.ListStrmByPathPrefix(ctx, seasonDir)
	if err != nil || len(remainingStrms) != 0 {
		t.Fatalf("重试后不应残留任何 strm_record，实际=%+v err=%v", remainingStrms, err)
	}
	mu.Lock()
	leftCloud := len(cloudFiles)
	mu.Unlock()
	if leftCloud != 0 {
		t.Fatalf("重试后云端 5 集文件必须全部清零，实际剩余=%d", leftCloud)
	}
}

// TestIssue167_E2E_StartupRecoveryResetsZombieExecutingRecord 验证服务重启后，
// 存量卡死在 executing 状态的记录被启动自愈自动重置为 pending，且不误伤其他状态，同时列表接口返回准确 counts。
func TestIssue167_E2E_StartupRecoveryResetsZombieExecutingRecord(t *testing.T) {
	ctx := context.Background()
	cfgDir := t.TempDir()
	envContent := "API_TOKEN=synthetic_startup_recovery_token_01\nSUPERUSER=admin\nSUPERUSER_PASSWORD=SyntheticPass123!\n"
	if err := os.WriteFile(filepath.Join(cfgDir, "app.env"), []byte(envContent), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. 首次启动并写入僵尸 executing 与对照组记录
	app1, err := BuildApp(ctx, AppOptions{
		ConfigDir:              cfgDir,
		DisablePlugins:         true,
		DisableTelegramPolling: true,
	})
	if err != nil {
		t.Fatalf("首次 BuildApp 失败: %v", err)
	}
	zombieID, err := app1.DB.CreateEmbyDeleteConfirm(ctx, &db.EmbyDeleteConfirmRecord{
		ServerName: "Emby-Main",
		ItemID:     "zombie-220",
		ItemName:   "Stuck Season Show",
		ItemPath:   "/strm/TV/Stuck Season Show/Season 01",
		Status:     "executing",
	})
	if err != nil {
		t.Fatal(err)
	}
	executedID, err := app1.DB.CreateEmbyDeleteConfirm(ctx, &db.EmbyDeleteConfirmRecord{
		ServerName: "Emby-Main",
		ItemID:     "done-221",
		ItemName:   "Done Show",
		ItemPath:   "/strm/TV/Done Show/Season 01",
		Status:     "executed",
	})
	if err != nil {
		t.Fatal(err)
	}
	rejectedID, err := app1.DB.CreateEmbyDeleteConfirm(ctx, &db.EmbyDeleteConfirmRecord{
		ServerName: "Emby-Main",
		ItemID:     "kept-222",
		ItemName:   "Kept Show",
		ItemPath:   "/strm/TV/Kept Show/Season 01",
		Status:     "rejected",
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = RunDeterministicShutdown(app1.ShutdownStepsFor(nil))

	// 2. 模拟进程重启：重新 BuildApp 应自动触发启动自愈
	app2, err := BuildApp(ctx, AppOptions{
		ConfigDir:              cfgDir,
		DisablePlugins:         true,
		DisableTelegramPolling: true,
	})
	if err != nil {
		t.Fatalf("重启 BuildApp 失败: %v", err)
	}
	defer func() {
		_ = RunDeterministicShutdown(app2.ShutdownStepsFor(nil))
	}()

	check := func(id int64, want string) {
		t.Helper()
		r, gerr := app2.DB.GetEmbyDeleteConfirmByID(ctx, id)
		if gerr != nil || r == nil || r.Status != want {
			t.Fatalf("重启后记录 #%d 状态异常: want=%q got=%+v err=%v", id, want, r, gerr)
		}
	}
	check(zombieID, "pending")
	check(executedID, "executed")
	check(rejectedID, "rejected")

	// 3. 验证列表接口返回准确的 counts
	req := httptest.NewRequest(http.MethodGet, "/api/v1/cloud/emby-delete-confirm?token=synthetic_startup_recovery_token_01", nil)
	rec := httptest.NewRecorder()
	app2.APIServer.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("列表接口 HTTP=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Success bool           `json:"success"`
		Counts  map[string]int `json:"counts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.Success {
		t.Fatalf("解析列表响应失败: %s", rec.Body.String())
	}
	if resp.Counts["pending"] != 1 || resp.Counts["executing"] != 0 || resp.Counts["executed"] != 1 || resp.Counts["rejected"] != 1 {
		t.Fatalf("列表 counts 统计不符预期: %+v", resp.Counts)
	}
}
