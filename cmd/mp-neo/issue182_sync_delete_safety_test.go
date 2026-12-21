package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

func makeTest139AuthHeader(phone string, exp time.Time) string {
	raw := fmt.Sprintf("web:%s:tokA|tokB|tokC|%d", phone, exp.UnixMilli())
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

// TestIssue182_SyncDelete_U115_SharedRefNonNotFoundAndDirGuard 验证防线 1（u115）：
// 1. 共享 remote_file_id 硬护栏：存在其他新路径有效 strm_record 时，严禁删云端也严禁删新路径 cloud_file_cache；
// 2. GetItemStrict 返回非 NotFound 500 错误时，Fail-Closed 绝不穿透按旧 remote_file_id 盲删，并回滚 pending + 记录 last_error；
// 3. GetItemStrict 返回同名替换文件（FileID != knownFID）时，Fail-Closed 拦截拒绝误删；
// 4. 空 targets 的目录级删片事件严禁兜底按 rec.CloudPath 删除云端目录。
func TestIssue182_SyncDelete_U115_SharedRefNonNotFoundAndDirGuard(t *testing.T) {
	ctx := context.Background()
	app, _, authReq, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	var (
		mu             sync.Mutex
		deleteCalls    atomic.Int32
		return500Paths = map[string]bool{}
		replacedPaths  = map[string]string{} // path -> different fid
		dirPaths       = map[string]string{} // path -> dir fid
	)

	u115Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/open/folder/get_info":
			p := r.FormValue("path")
			mu.Lock()
			is500 := return500Paths[p]
			repFID, isRep := replacedPaths[p]
			dirFID, isDir := dirPaths[p]
			mu.Unlock()
			if is500 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"state":false,"message":"upstream throttled 500"}`))
				return
			}
			if isDir {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true, "code": 0,
					"data": map[string]any{
						"file_id": dirFID, "file_name": filepath.Base(p), "file_category": "0",
					},
				})
				return
			}
			if isRep {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true, "code": 0,
					"data": map[string]any{
						"file_id": repFID, "file_name": filepath.Base(p), "file_category": "1",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": false, "code": 430004, "message": "not found", "data": []any{},
			})
		case "/open/ufile/delete":
			deleteCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer u115Srv.Close()

	mock115 := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: u115Srv.URL,
		WebAPIBaseURL:  u115Srv.URL,
		APIQPS:         100,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken:  "synthetic_access_182_u115",
			RefreshToken: "synthetic_refresh_182_u115",
		},
	})
	defer mock115.Close()

	app.WebhookProc.OnExecuteDelete = buildSyncDeleteExecutor(
		app.DB,
		mock115,
		app.Cloud139,
		app.StrmWriter,
		app.Bootstrap.ConfigDir,
		app.Bootstrap.DBSQLitePath,
		app.APIServer.Deps().DefaultStrmRoot,
		app.APIServer.Deps().DefaultRedirectBaseURL,
	)

	strmRoot := filepath.Join(t.TempDir(), "local_strm")
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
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
		"emby_path_prefix": "/emby/strm",
	})
	_ = readTestRespBody(t, saveResp)
	_ = app.Bus.WaitIdle(ctx)

	// 场景 1：模拟历史未收敛脏库（临时删唯一索引后同时存在新旧两条共享 fid-shared），删除旧 .strm
	if _, err := app.DB.Exec(ctx, `DROP INDEX IF EXISTS ux_strm_record_storage_remote_file`); err != nil {
		t.Fatal(err)
	}
	oldStrm := filepath.Join(strmRoot, "OldShow", "Season 01", "Show.S01E01.strm")
	newStrm := filepath.Join(strmRoot, "NewShow", "Season 01", "Show.S01E01.strm")
	for _, p := range []string{oldStrm, newStrm} {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("https://example.com/redirect/p/pc1/Show.mkv\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct{ sp, rel, cp string }{
		{oldStrm, "OldShow/Season 01/Show.S01E01.mkv", "/media/OldShow/Season 01/Show.S01E01.mkv"},
		{newStrm, "NewShow/Season 01/Show.S01E01.mkv", "/media/NewShow/Season 01/Show.S01E01.mkv"},
	} {
		if _, err := app.DB.Exec(ctx, `
			INSERT INTO strm_record (strm_path, media_rel_path, storage_slug, remote_file_id, pick_code, share_code, cloud_path, source)
			VALUES (?, ?, 'u115', 'fid-shared-01', 'pc1', '', ?, 'organize')
		`, row.sp, row.rel, row.cp); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.DB.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
		StorageSlug:  "u115",
		RemoteFileID: "fid-shared-01",
		CloudPath:    "/media/NewShow/Season 01/Show.S01E01.mkv",
		UpdatedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	rec1, err := app.WebhookProc.HandleWebhook(ctx, &mediaserver.WebhookEvent{
		ServerName: "Emby-Test",
		Event:      "media_del",
		ItemID:     "shared-ep1",
		ItemName:   "OldShow S01E01",
		ItemPath:   "/emby/strm/OldShow/Season 01/Show.S01E01.strm",
	})
	if err != nil || rec1 == nil {
		t.Fatalf("场景 1 触发失败: rec=%+v err=%v", rec1, err)
	}
	_ = app.WebhookProc.WaitBackground(ctx)
	if deleteCalls.Load() != 0 {
		t.Fatalf("场景 1 共享 remote_file_id 时严禁调用 115 Delete，实际=%d", deleteCalls.Load())
	}
	if cached, _ := app.DB.GetCloudFileCacheByID(ctx, "u115", "fid-shared-01"); cached == nil {
		t.Fatalf("场景 1 严禁误删新路径的 cloud_file_cache")
	}
	if _, err := os.Stat(oldStrm); !os.IsNotExist(err) {
		t.Fatalf("场景 1 旧 .strm 应被安全清理")
	}
	if _, err := os.Stat(newStrm); err != nil {
		t.Fatalf("场景 1 新 .strm 必须毫发无损")
	}

	// 场景 2：GetItemStrict 返回非 NotFound 500 错误 -> Fail-Closed 严禁穿透按旧 fid 删云端，确认单回滚 pending 且有 last_error
	errStrm := filepath.Join(strmRoot, "ErrShow", "Season 01", "Err.S01E01.strm")
	if err := os.MkdirAll(filepath.Dir(errStrm), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(errStrm, []byte("https://example.com/redirect/p/pc2/Err.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	return500Paths["/media/ErrShow/Season 01/Err.S01E01.mkv"] = true
	mu.Unlock()
	if err := app.DB.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     errStrm,
		MediaRelPath: "ErrShow/Season 01/Err.S01E01.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "fid-err-500",
		CloudPath:    "/media/ErrShow/Season 01/Err.S01E01.mkv",
		Source:       "organize",
	}); err != nil {
		t.Fatal(err)
	}
	rec2, err := app.WebhookProc.HandleWebhook(ctx, &mediaserver.WebhookEvent{
		ServerName: "Emby-Test",
		Event:      "media_del",
		ItemID:     "err-ep1",
		ItemName:   "ErrShow S01E01",
		ItemPath:   "/emby/strm/ErrShow/Season 01/Err.S01E01.strm",
	})
	if err != nil || rec2 == nil {
		t.Fatalf("场景 2 触发失败: rec=%+v err=%v", rec2, err)
	}
	_ = app.WebhookProc.WaitBackground(ctx)
	if deleteCalls.Load() != 0 {
		t.Fatalf("场景 2 GetItemStrict 500 时严禁穿透按旧 fid 删云端，实际=%d", deleteCalls.Load())
	}
	gotRec2, _ := app.DB.GetEmbyDeleteConfirmByID(ctx, rec2.ID)
	if gotRec2 == nil || gotRec2.Status != "pending" || gotRec2.LastError == "" {
		t.Fatalf("场景 2 Fail-Closed 报错后应回滚 pending 并记录 last_error，实际=%+v", gotRec2)
	}

	// 场景 3：原路径已被同名新文件替换（FileID 不一致）-> Fail-Closed 拦截拒绝误删
	repStrm := filepath.Join(strmRoot, "RepShow", "Season 01", "Rep.S01E01.strm")
	if err := os.MkdirAll(filepath.Dir(repStrm), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(repStrm, []byte("https://example.com/redirect/p/pc3/Rep.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	replacedPaths["/media/RepShow/Season 01/Rep.S01E01.mkv"] = "fid-brand-new-replacement"
	mu.Unlock()
	if err := app.DB.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     repStrm,
		MediaRelPath: "RepShow/Season 01/Rep.S01E01.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "fid-old-original",
		CloudPath:    "/media/RepShow/Season 01/Rep.S01E01.mkv",
		Source:       "organize",
	}); err != nil {
		t.Fatal(err)
	}
	rec3, err := app.WebhookProc.HandleWebhook(ctx, &mediaserver.WebhookEvent{
		ServerName: "Emby-Test",
		Event:      "media_del",
		ItemID:     "rep-ep1",
		ItemName:   "RepShow S01E01",
		ItemPath:   "/emby/strm/RepShow/Season 01/Rep.S01E01.strm",
	})
	if err != nil || rec3 == nil {
		t.Fatalf("场景 3 触发失败: rec=%+v err=%v", rec3, err)
	}
	_ = app.WebhookProc.WaitBackground(ctx)
	if deleteCalls.Load() != 0 {
		t.Fatalf("场景 3 原路径已被同名新文件替换时严禁删除云端，实际=%d", deleteCalls.Load())
	}

	// 场景 4：空 targets 目录级删片事件（即使 rec.CloudPath 指向云端目录）严禁删云端整目录
	emptySeasonDir := filepath.Join(strmRoot, "EmptySeason", "Season 02")
	if err := os.MkdirAll(emptySeasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	dirPaths["/media/EmptySeason/Season 02"] = "fid-dir-season02"
	mu.Unlock()
	dirErr := app.WebhookProc.OnExecuteDelete(ctx, &mediaserver.DeleteConfirmRecord{
		StrmPath:  emptySeasonDir,
		CloudPath: "/media/EmptySeason/Season 02",
	}, true)
	if dirErr != nil {
		t.Fatalf("场景 4 目录残余清理不应报错: %v", dirErr)
	}
	if deleteCalls.Load() != 0 {
		t.Fatalf("场景 4 空 targets 目录级事件严禁调用云端删除整目录，实际=%d", deleteCalls.Load())
	}
}

// TestIssue182_SyncDelete_U139_NeverBlindTrashOnMovedOrError 验证防线 1 (V-1 u139)：
// 移动云盘旧路径已移走（GetItemStrict 返回 NotFound）或网络报错时，严禁跳过路径核验按旧 remote_file_id 盲调 Trash。
func TestIssue182_SyncDelete_U139_NeverBlindTrashOnMovedOrError(t *testing.T) {
	ctx := context.Background()
	app, _, _, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	var trashCalls atomic.Int32
	var listFail500 atomic.Bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		case "/hcy/file/list":
			if listFail500.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"success":false,"message":"u139 busy"}`))
				return
			}
			// 云端旧路径已不存在（已迁至新目录）
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data":    map[string]any{"items": []map[string]any{}, "nextPageCursor": nil},
			})
		case "/hcy/recyclebin/batchTrash":
			trashCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	mock139 := cloud139.NewClient(cloud139.Config{
		MinRequestInterval: -1,
		RoutePolicyURL:     srv.URL + "/route",
		AllowAnyHost:       true,
	})
	mock139.SyncCredential(cloud139.Credential{
		Authorization: makeTest139AuthHeader("13900139000", time.Now().Add(30*24*time.Hour)),
		Mode:          cloud139.ModePersonalNew,
		RootID:        "/",
	})

	strmRoot := filepath.Join(t.TempDir(), "strm139")
	oldStrm := filepath.Join(strmRoot, "Old139", "Show.S01E01.strm")
	if err := os.MkdirAll(filepath.Dir(oldStrm), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(oldStrm, []byte("https://example.com/redirect/s/u139/f/fid-139-alive/Show.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := app.DB.SetConfig(ctx, "U115StrmConfig", map[string]any{"strm_output_dir": strmRoot}); err != nil {
		t.Fatal(err)
	}
	if err := app.DB.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     oldStrm,
		MediaRelPath: "Old139/Show.S01E01.mkv",
		StorageSlug:  "u139",
		RemoteFileID: "fid-139-alive",
		CloudPath:    "/media/Old139/Show.S01E01.mkv",
		Source:       "organize",
	}); err != nil {
		t.Fatal(err)
	}
	// 新路径缓存指向同一 fid-139-alive
	if err := app.DB.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
		StorageSlug:  "u139",
		RemoteFileID: "fid-139-alive",
		CloudPath:    "/media/New139/Show.S01E01.mkv",
		UpdatedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	execFn := buildSyncDeleteExecutor(
		app.DB, nil, mock139, app.StrmWriter,
		app.Bootstrap.ConfigDir, app.Bootstrap.DBSQLitePath,
		strmRoot, "https://example.com/redirect",
	)

	// 1. NotFound：安全跳过云删且不误删新路径缓存
	if err := execFn(ctx, &mediaserver.DeleteConfirmRecord{
		StrmPath:  oldStrm,
		CloudPath: "/media/Old139/Show.S01E01.mkv",
	}, true); err != nil {
		t.Fatalf("u139 旧路径已移走时应安全幂等跳过云删: %v", err)
	}
	if trashCalls.Load() != 0 {
		t.Fatalf("u139 旧路径 NotFound 时严禁按旧 fid 盲调 Trash，实际=%d", trashCalls.Load())
	}
	if cached, _ := app.DB.GetCloudFileCacheByID(ctx, "u139", "fid-139-alive"); cached == nil {
		t.Fatalf("u139 严禁误删属于新路径的 cloud_file_cache")
	}

	// 2. 非 NotFound 500 错误：Fail-Closed 返回错误，绝不调用 Trash
	errStrm := filepath.Join(strmRoot, "Err139", "Show.S01E02.strm")
	if err := os.MkdirAll(filepath.Dir(errStrm), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(errStrm, []byte("https://example.com/redirect/s/u139/f/fid-139-err/Show2.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = app.DB.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     errStrm,
		MediaRelPath: "Err139/Show.S01E02.mkv",
		StorageSlug:  "u139",
		RemoteFileID: "fid-139-err",
		CloudPath:    "/media/Err139/Show.S01E02.mkv",
		Source:       "organize",
	})
	listFail500.Store(true)
	if err := execFn(ctx, &mediaserver.DeleteConfirmRecord{
		StrmPath:  errStrm,
		CloudPath: "/media/Err139/Show.S01E02.mkv",
	}, true); err == nil {
		t.Fatalf("u139 GetItemStrict 返回 500 时应 Fail-Closed 返回错误")
	}
	if trashCalls.Load() != 0 {
		t.Fatalf("u139 非 NotFound 错误时严禁调用 Trash，实际=%d", trashCalls.Load())
	}
}

// TestIssue182_AuditBatchChecker_DetectsSharedIDPathDriftAndSuppressesEcho 验证防线 2 & 3 端到端联动：
// 1. cloud_file_cache 中 fid-moved 已更新为新路径，旧 .strm 仍指向旧路径 -> audit/run 精准检出 stale_moved；
// 2. clean_orphans=true 仅删旧 .strm 并自动登记 SelfDeleteSuppressor；
// 3. Emby 随后回调 media_del 被自删抑制器直接拦截（0 确认单、0 云端删除）。
func TestIssue182_AuditBatchChecker_DetectsSharedIDPathDriftAndSuppressesEcho(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(t.TempDir(), "audit-drift.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	strmRoot := t.TempDir()
	proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
	suppressor := mediaserver.NewSelfDeleteSuppressor(0)
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:          proj,
		RedirectBaseURL:    "https://example.com/redirect",
		Store:              database,
		OnBeforeSelfDelete: suppressor.Record,
	})

	// 写入旧路径 .strm（模拟迁目录前遗留）
	oldRel, _ := domain.NewMediaRelPath("电视剧/动漫番剧/OldDir/Show.S01E01.mkv")
	oldRes, err := writer.WriteAtomic(ctx, strm.WriteInput{
		MediaRelPath: oldRel,
		StorageSlug:  "u115",
		RemoteFileID: "fid-moved-audit",
		PickCode:     "pc-moved",
		CloudPath:    "/media/OldDir/Show.S01E01.mkv",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 云端缓存已更新至新路径（同一 remote_file_id！）
	if err := database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
		StorageSlug:  "u115",
		RemoteFileID: "fid-moved-audit",
		PickCode:     "pc-moved",
		CloudPath:    "/media/NewDir/Show.S01E01.mkv",
		IsDir:        false,
		UpdatedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	auditor := strm.NewAuditor(writer, database, proj, strm.DefaultLibraryPartitions, newCloudExistenceChecker(database, nil, nil, true))
	auditor.SetCloudBatchChecker(newBatchCloudExistenceChecker(database, nil, nil))

	// DryRun 检出 stale_moved
	dryRep, err := auditor.Run(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if dryRep.TotalDead != 1 || dryRep.TotalClean != 0 {
		t.Fatalf("应精准检出 1 条共享 ID 路径漂移死链，实际=%+v", dryRep)
	}
	foundStale := false
	for _, p := range dryRep.Partitions {
		for _, f := range p.Findings {
			if f.Reason == "stale_moved" && f.StrmPath == oldRes.StrmPath {
				foundStale = true
			}
		}
	}
	if !foundStale {
		t.Fatalf("Findings 应标明 reason=stale_moved，实际=%+v", dryRep.Partitions)
	}

	// Clean=true 安全清理旧 .strm 并自动登记自删抑制
	cleanRep, err := auditor.Run(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if cleanRep.TotalClean != 1 {
		t.Fatalf("clean_orphans=true 应清理 1 条漂移旧 .strm，实际=%+v", cleanRep)
	}

	// 模拟 Emby EnableRealtimeMonitor 8 秒后回调 media_del -> 必须被 SelfDeleteSuppressor 拦截！
	var cloudDelCalls atomic.Int32
	wp := &mediaserver.WebhookProcessor{
		ConfirmStore:         mediaserver.NewMemoryDeleteConfirmStore(),
		SelfDeleteSuppressor: suppressor,
		OnExecuteDelete: func(_ context.Context, _ *mediaserver.DeleteConfirmRecord, _ bool) error {
			cloudDelCalls.Add(1)
			return nil
		},
	}
	wp.SetSyncDeletePolicy(mediaserver.SyncDeletePolicy{
		Enabled:          true,
		Mode:             mediaserver.SyncDeleteModeAutoBoth,
		LocalStrmRoot:    strmRoot,
		AllowedStrmRoots: []string{strmRoot},
	})
	echoRec, err := wp.HandleWebhook(ctx, &mediaserver.WebhookEvent{
		ServerName: "Emby-Test",
		Event:      "media_del",
		ItemID:     "echo-old-1",
		ItemName:   "Show S01E01",
		ItemPath:   oldRes.StrmPath,
	})
	if err != nil || echoRec != nil || cloudDelCalls.Load() != 0 {
		t.Fatalf("audit 清理触发的 Emby media_del 回环必须被抑制：rec=%+v calls=%d err=%v", echoRec, cloudDelCalls.Load(), err)
	}
}

// TestIssue182_TransferOverwriteDeleteCloudFile_FailClosed 验证防线 1 (V-3 洗版替旧)：
// 1. 旧路径已移走返回 NotFound 时安全幂等返回 nil，绝不按旧 remote_file_id 误删新路径有效文件；
// 2. 旧路径已被不同 FileID 替换或 DB 存在新路径共享引用时，Fail-Closed 拒绝删除。
func TestIssue182_TransferOverwriteDeleteCloudFile_FailClosed(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(t.TempDir(), "v3.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	var deleteCalls atomic.Int32
	u115Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/open/folder/get_info":
			p := r.FormValue("path")
			if p == "/media/Replaced/Ep01.mkv" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true, "code": 0,
					"data": map[string]any{"file_id": "fid-different", "file_name": "Ep01.mkv", "file_category": "1"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": false, "code": 430004, "message": "not found", "data": []any{},
			})
		case "/open/ufile/delete":
			deleteCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer u115Srv.Close()

	mock115 := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: u115Srv.URL,
		WebAPIBaseURL:  u115Srv.URL,
		APIQPS:         100,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken:  "synthetic_access_v3",
			RefreshToken: "synthetic_refresh_v3",
		},
	})
	defer mock115.Close()

	adapter := &cloudExecAdapter{client: mock115, database: database}

	// 1. 旧路径已移走 NotFound -> 幂等返回 nil 且 0 次 Delete
	if err := adapter.DeleteCloudFile(ctx, "u115", "fid-moved-v3", "/media/MovedAway/Ep01.mkv", false); err != nil {
		t.Fatalf("旧路径 NotFound 应安全幂等返回 nil: %v", err)
	}
	if deleteCalls.Load() != 0 {
		t.Fatalf("旧路径 NotFound 严禁按旧 fid 删除云端，实际=%d", deleteCalls.Load())
	}

	// 2. 旧路径 FileID 不一致 -> Fail-Closed 返回错误且 0 次 Delete
	if err := adapter.DeleteCloudFile(ctx, "u115", "fid-expected-old", "/media/Replaced/Ep01.mkv", false); err == nil {
		t.Fatalf("FileID 不一致时必须 Fail-Closed 拒绝删除")
	}
	if deleteCalls.Load() != 0 {
		t.Fatalf("FileID 不一致时严禁调用 Delete，实际=%d", deleteCalls.Load())
	}

	// 3. DB 存在指向同一 fid 但不同新路径的活跃 strm_record -> Fail-Closed 拒绝删除
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/NewPath/Ep02.strm",
		MediaRelPath: "NewPath/Ep02.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "fid-shared-v3",
		CloudPath:    "/media/NewPath/Ep02.mkv",
		Source:       "organize",
	}); err != nil {
		t.Fatal(err)
	}
	if err := adapter.DeleteCloudFile(ctx, "u115", "fid-shared-v3", "/media/OldPath/Ep02.mkv", false); err == nil {
		t.Fatalf("存在新路径共享引用时必须 Fail-Closed 拒绝删除")
	}
	if deleteCalls.Load() != 0 {
		t.Fatalf("存在新路径共享引用时严禁调用 Delete，实际=%d", deleteCalls.Load())
	}
}
