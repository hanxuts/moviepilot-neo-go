package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

func TestCloudOfflineAPI_SubmitRefreshThrottleCleanupRetryAndDelete(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "api_offline.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	var submitWPPathID string
	var listCalls atomic.Int32
	var delCalls atomic.Int32
	var delSourceFlag string

	testHash := "abcdef0123456789abcdef0123456789abcdef01"
	mock115 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/offline/get_quota_info":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"count": 100, "surplus": 99}})
		case "/open/offline/add_task_urls":
			_ = r.ParseForm()
			submitWPPathID = r.FormValue("wp_path_id")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": true})
		case "/open/offline/get_task_list":
			listCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"page_count": 1,
					"tasks": []map[string]any{
						{"info_hash": testHash, "name": "Demo.Release.mkv", "status": 1, "percentDone": 66.0, "wp_path_id": "345678"},
					},
				},
			})
		case "/open/offline/del_task":
			_ = r.ParseForm()
			delCalls.Add(1)
			delSourceFlag = r.FormValue("del_source_file")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": true})
		}
	}))
	defer mock115.Close()

	cli := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: mock115.URL,
		WebAPIBaseURL:  mock115.URL,
		OpenAPI:        cloud115.OpenAPICredential{AccessToken: "tok"},
		OfflineStore:   NewDBOfflineTaskStore(database),
		APIQPS:         100,
	})
	defer cli.Close()

	sched := scheduler.New(scheduler.Options{})
	var triggeredOfflineJob atomic.Int32
	_ = sched.Register(scheduler.JobConfig{
		ID: scheduler.JobCloud115OfflineSync,
		Fn: func(context.Context, scheduler.ProgressReporter) error {
			triggeredOfflineJob.Add(1)
			return nil
		},
	})
	sched.Start()
	defer sched.Stop(context.Background())

	boot := &config.BootstrapConfig{
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		SecretKey:                        "test-secret-offline",
		ResourceSecretKey:                "test-res-secret-offline",
		APIToken:                         "api-token-offline",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	authSvc := auth.NewService(boot, database, nil, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("初始化超管失败: %v", err)
	}

	srv := NewServer(Dependencies{
		DB:        database,
		Auth:      authSvc,
		Cloud115:  cli,
		Scheduler: sched,
	})
	srv.SetOfflineRefreshCooldown(30 * time.Second)
	handler := srv.Handler()

	doReq := func(method, target string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, target, &buf)
		req.Header.Set("X-API-KEY", boot.APIToken)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rw := httptest.NewRecorder()
		handler.ServeHTTP(rw, req)
		return rw
	}

	// 1. 0 活跃任务时 GET ?refresh=1 必须 0 API 调用
	rw0 := doReq(http.MethodGet, "/api/v1/cloud/offline/tasks?refresh=1", nil)
	if rw0.Code != http.StatusOK || listCalls.Load() != 0 {
		t.Fatalf("0 活跃任务刷新应 0 API 调用: code=%d calls=%d body=%s", rw0.Code, listCalls.Load(), rw0.Body.String())
	}

	// 2. POST submit 传 wp_path_id 正确透传至 115（修复参数错位）
	rwSub := doReq(http.MethodPost, "/api/v1/cloud/offline/submit", map[string]any{
		"urls":       []string{"magnet:?xt=urn:btih:" + testHash + "&dn=Demo.Release"},
		"wp_path_id": "345678",
	})
	if rwSub.Code != http.StatusOK || submitWPPathID != "345678" {
		t.Fatalf("submit 应正确透传 wp_path_id=345678: code=%d got=%q body=%s", rwSub.Code, submitWPPathID, rwSub.Body.String())
	}

	// 3. 普通 GET 不带 refresh=1 纯读 DB（0 API 调用）
	rwPlain := doReq(http.MethodGet, "/api/v1/cloud/offline/tasks", nil)
	if rwPlain.Code != http.StatusOK || listCalls.Load() != 0 {
		t.Fatalf("普通 GET 不应调用 115 API: code=%d calls=%d", rwPlain.Code, listCalls.Load())
	}

	// 4. GET ?refresh=1 触发 1 次同步并更新进度到 66%；30s 内再次 ?refresh=1 命中节流
	rwRef1 := doReq(http.MethodGet, "/api/v1/cloud/offline/tasks?refresh=1", nil)
	if rwRef1.Code != http.StatusOK || listCalls.Load() != 1 {
		t.Fatalf("首次 ?refresh=1 应调用 1 次 115 API: code=%d calls=%d body=%s", rwRef1.Code, listCalls.Load(), rwRef1.Body.String())
	}
	var refResp1 struct {
		Synced bool                        `json:"synced"`
		Items  []db.OfflineTaskTrackRecord `json:"items"`
	}
	_ = json.Unmarshal(rwRef1.Body.Bytes(), &refResp1)
	if !refResp1.Synced || len(refResp1.Items) != 1 || refResp1.Items[0].Percent != 66.0 {
		t.Fatalf("刷新结果异常: %+v", refResp1)
	}
	taskID := refResp1.Items[0].ID

	rwRef2 := doReq(http.MethodGet, "/api/v1/cloud/offline/tasks?refresh=1", nil)
	var refResp2 struct {
		Synced    bool `json:"synced"`
		Throttled bool `json:"throttled"`
	}
	_ = json.Unmarshal(rwRef2.Body.Bytes(), &refResp2)
	if refResp2.Synced || !refResp2.Throttled || listCalls.Load() != 1 {
		t.Fatalf("30s 节流期内再次刷新应返回 throttled=true 且不再请求 115 API: resp=%+v calls=%d", refResp2, listCalls.Load())
	}

	// 5. 插入 1 条 failed 与 1 条 skipped，测试 retry 与 cleanup
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
		StorageSlug:   "u115",
		InfoHash:      "9999999999999999999999999999999999999999",
		Name:          "Retry.Target.mkv",
		Status:        "2",
		Percent:       100,
		TransferState: "failed",
		Retries:       3,
		LastError:     "上次失败",
	})
	_ = database.UpsertOfflineTaskTrack(ctx, db.OfflineTaskTrackRecord{
		StorageSlug:   "u115",
		InfoHash:      "8888888888888888888888888888888888888888",
		Name:          "Skipped.Target.mkv",
		Status:        "2",
		Percent:       100,
		TransferState: "skipped",
		LastError:     "无规则",
	})
	failRec, _ := database.GetOfflineTaskTrack(ctx, "u115", "9999999999999999999999999999999999999999")
	rwRetry := doReq(http.MethodPost, "/api/v1/cloud/offline/tasks/"+strconv.FormatInt(failRec.ID, 10)+"/retry", nil)
	if rwRetry.Code != http.StatusOK {
		t.Fatalf("retry 接口失败: code=%d body=%s", rwRetry.Code, rwRetry.Body.String())
	}
	afterRetry, _ := database.GetOfflineTaskTrackByID(ctx, failRec.ID)
	if afterRetry.TransferState != "pending" || afterRetry.Retries != 0 || afterRetry.LastError != "" {
		t.Fatalf("retry 后应重置为 pending 且 retries=0: %+v", afterRetry)
	}

	// cleanup 仅清理终态（skipped），保留 pending
	rwClean := doReq(http.MethodPost, "/api/v1/cloud/offline/tasks/cleanup", map[string]any{"scope": "all_terminal"})
	if rwClean.Code != http.StatusOK {
		t.Fatalf("cleanup 接口失败: code=%d body=%s", rwClean.Code, rwClean.Body.String())
	}
	remaining, _ := database.ListOfflineTaskTracks(ctx, "u115")
	if len(remaining) != 2 {
		t.Fatalf("cleanup 后应仅保留 2 条 pending 记录，实际=%d", len(remaining))
	}

	// 6. DELETE ?delete_remote=1 同步删远端任务且强制 del_source_file=0
	rwDel := doReq(http.MethodDelete, "/api/v1/cloud/offline/tasks/"+strconv.FormatInt(taskID, 10)+"?delete_remote=1", nil)
	if rwDel.Code != http.StatusOK || delCalls.Load() != 1 || delSourceFlag != "0" {
		t.Fatalf("DELETE ?delete_remote=1 失败或 del_source_file!=0: code=%d delCalls=%d flag=%q body=%s", rwDel.Code, delCalls.Load(), delSourceFlag, rwDel.Body.String())
	}
}

func TestCloudOfflineSubmit_CustomSavePathAndBoundaries(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "api_offline_custom_path.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	var (
		addCalls      atomic.Int32
		folderCalls   atomic.Int32
		lastWPPathID  string
		lastFolderReq string
	)
	folderCIDMap := map[string]string{
		"/offline/anime":  "10086001",
		"/offline/movies": "10086002",
		"/离线下载/剧集/4K":     "10086003",
	}

	mock115 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/offline/get_quota_info":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"count": 100, "surplus": 99}})
		case "/open/folder/get_info":
			folderCalls.Add(1)
			_ = r.ParseForm()
			p := r.FormValue("path")
			lastFolderReq = p
			switch p {
			case "/offline/conflict-file":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true,
					"data": map[string]any{
						"file_id":       "10086999",
						"file_name":     "conflict-file",
						"file_category": "1",
					},
				})
			case "/offline/broken-dir":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state":   false,
					"code":    50003,
					"message": "目录不存在或无权访问",
				})
			default:
				if cid, ok := folderCIDMap[p]; ok {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"state": true,
						"data": map[string]any{
							"file_id":       cid,
							"file_name":     filepath.Base(p),
							"file_category": "0",
						},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state":   false,
					"code":    404,
					"message": "目录不存在",
				})
			}
		case "/open/folder/add":
			folderCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state":   false,
				"code":    50004,
				"message": "无权创建该目录",
			})
		case "/open/offline/add_task_urls":
			addCalls.Add(1)
			_ = r.ParseForm()
			lastWPPathID = r.FormValue("wp_path_id")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": true})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mock115.Close()

	cli := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: mock115.URL,
		WebAPIBaseURL:  mock115.URL,
		OpenAPI:        cloud115.OpenAPICredential{AccessToken: "tok"},
		OfflineStore:   NewDBOfflineTaskStore(database),
		APIQPS:         100,
	})
	defer cli.Close()

	boot := &config.BootstrapConfig{
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		SecretKey:                        "test-secret-offline-path",
		ResourceSecretKey:                "test-res-secret-offline-path",
		APIToken:                         "api-token-offline-path",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	authSvc := auth.NewService(boot, database, nil, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("初始化超管失败: %v", err)
	}

	srv := NewServer(Dependencies{
		DB:       database,
		Auth:     authSvc,
		Cloud115: cli,
	})
	handler := srv.Handler()

	postSubmit := func(body map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		var buf bytes.Buffer
		_ = json.NewEncoder(&buf).Encode(body)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/cloud/offline/submit", &buf)
		req.Header.Set("X-API-KEY", boot.APIToken)
		req.Header.Set("Content-Type", "application/json")
		rw := httptest.NewRecorder()
		handler.ServeHTTP(rw, req)
		return rw
	}

	makeMagnet := func(hexChar string) (string, string) {
		hash := strings.Repeat(hexChar, 40)
		return hash, "magnet:?xt=urn:btih:" + hash + "&dn=Demo." + hexChar
	}

	// 1. 未传 save_path 与 wp_path_id -> 沿用默认目录（透传空 wp_path_id）
	hDefault, magDefault := makeMagnet("1")
	rw := postSubmit(map[string]any{"urls": []string{magDefault}})
	if rw.Code != http.StatusOK || lastWPPathID != "" {
		t.Fatalf("留空提交应沿用默认目录(wp_path_id=''): code=%d got=%q body=%s", rw.Code, lastWPPathID, rw.Body.String())
	}
	recDefault, _ := database.GetOfflineTaskTrack(ctx, "u115", hDefault)
	if recDefault == nil || recDefault.WPPathID != "" {
		t.Fatalf("默认目录任务追踪记录应保持空 wp_path_id: %+v", recDefault)
	}

	// 2. 传入合法 save_path（带前导斜杠 / 无前导斜杠 / 多级中文目录）-> 准确解析 CID 并透传及落盘
	validCases := []struct {
		name     string
		hexChar  string
		savePath string
		wantPath string
		wantCID  string
	}{
		{name: "leading_slash", hexChar: "2", savePath: "/offline/anime", wantPath: "/offline/anime", wantCID: "10086001"},
		{name: "no_leading_slash", hexChar: "3", savePath: "offline/movies", wantPath: "/offline/movies", wantCID: "10086002"},
		{name: "nested_cjk", hexChar: "4", savePath: "/离线下载/剧集/4K/", wantPath: "/离线下载/剧集/4K", wantCID: "10086003"},
	}
	for _, tc := range validCases {
		t.Run(tc.name, func(t *testing.T) {
			h, mag := makeMagnet(tc.hexChar)
			rw := postSubmit(map[string]any{
				"urls":      []string{mag},
				"save_path": tc.savePath,
			})
			if rw.Code != http.StatusOK {
				t.Fatalf("合法 save_path 应返回 200: code=%d body=%s", rw.Code, rw.Body.String())
			}
			var resp APIResponse
			_ = json.Unmarshal(rw.Body.Bytes(), &resp)
			if !resp.Success || lastWPPathID != tc.wantCID || lastFolderReq != tc.wantPath {
				t.Fatalf("save_path=%q 解析或透传不符: resp=%+v gotCID=%q wantCID=%q folderReq=%q", tc.savePath, resp, lastWPPathID, tc.wantCID, lastFolderReq)
			}
			rec, _ := database.GetOfflineTaskTrack(ctx, "u115", h)
			if rec == nil || rec.WPPathID != tc.wantCID {
				t.Fatalf("offline_task_track 应准确落盘 wp_path_id=%s，实际=%+v", tc.wantCID, rec)
			}
		})
	}

	// 3. 传入非法路径或非法 wp_path_id -> 返回 400 Bad Request 且 0 次远端 115 API 调用
	addBefore := addCalls.Load()
	folderBefore := folderCalls.Load()
	_, magInvalid := makeMagnet("5")
	invalidPayloads := []struct {
		name string
		body map[string]any
	}{
		{name: "dotdot_traversal", body: map[string]any{"urls": []string{magInvalid}, "save_path": "/offline/../etc"}},
		{name: "null_byte", body: map[string]any{"urls": []string{magInvalid}, "save_path": "/offline/a\x00b"}},
		{name: "control_char", body: map[string]any{"urls": []string{magInvalid}, "save_path": "/offline/bad\x1bdir"}},
		{name: "newline", body: map[string]any{"urls": []string{magInvalid}, "save_path": "/offline/a\nb"}},
		{name: "root_only", body: map[string]any{"urls": []string{magInvalid}, "save_path": "/"}},
		{name: "http_url", body: map[string]any{"urls": []string{magInvalid}, "save_path": "https://example.com/dir"}},
		{name: "too_long", body: map[string]any{"urls": []string{magInvalid}, "save_path": "/" + strings.Repeat("a", 1030)}},
		{name: "invalid_wp_path_id_zero", body: map[string]any{"urls": []string{magInvalid}, "wp_path_id": "0"}},
		{name: "invalid_wp_path_id_alpha", body: map[string]any{"urls": []string{magInvalid}, "wp_path_id": "not-a-cid"}},
		{name: "valid_wp_id_but_traversal_save_path", body: map[string]any{"urls": []string{magInvalid}, "wp_path_id": "10086009", "save_path": "/offline/../secret"}},
	}
	for _, tc := range invalidPayloads {
		t.Run(tc.name, func(t *testing.T) {
			rw := postSubmit(tc.body)
			if rw.Code != http.StatusBadRequest {
				t.Fatalf("非法输入 %s 应返回 400，实际 code=%d body=%s", tc.name, rw.Code, rw.Body.String())
			}
		})
	}
	if addCalls.Load() != addBefore || folderCalls.Load() != folderBefore {
		t.Fatalf("非法输入不应触发任何远端 115 API 调用: addCalls=%d->%d folderCalls=%d->%d", addBefore, addCalls.Load(), folderBefore, folderCalls.Load())
	}

	// 4. 目标路径解析失败（同名文件 / 115 报错）-> 明确返回错误、绝不静默回退默认目录
	addBeforeFail := addCalls.Load()
	_, magFail1 := makeMagnet("6")
	rwConflict := postSubmit(map[string]any{"urls": []string{magFail1}, "save_path": "/offline/conflict-file"})
	var respConflict APIResponse
	_ = json.Unmarshal(rwConflict.Body.Bytes(), &respConflict)
	if respConflict.Success || !strings.Contains(respConflict.Message, "同名文件") {
		t.Fatalf("同名文件冲突应明确报错: code=%d resp=%+v", rwConflict.Code, respConflict)
	}

	_, magFail2 := makeMagnet("7")
	rwBroken := postSubmit(map[string]any{"urls": []string{magFail2}, "save_path": "/offline/broken-dir"})
	var respBroken APIResponse
	_ = json.Unmarshal(rwBroken.Body.Bytes(), &respBroken)
	if respBroken.Success || respBroken.Message == "" {
		t.Fatalf("115 解析/创建目录失败应明确报错: code=%d resp=%+v", rwBroken.Code, respBroken)
	}
	if addCalls.Load() != addBeforeFail {
		t.Fatalf("目标路径解析失败时严禁静默回退提交离线任务: addCalls=%d->%d", addBeforeFail, addCalls.Load())
	}

	// 5. 同时传合法 wp_path_id 与合法 save_path -> 契约一致优先使用显式 wp_path_id 且不额外查询目录
	folderBeforeBoth := folderCalls.Load()
	hBoth, magBoth := makeMagnet("8")
	rwBoth := postSubmit(map[string]any{
		"urls":       []string{magBoth},
		"wp_path_id": "10086009",
		"save_path":  "/offline/anime",
	})
	if rwBoth.Code != http.StatusOK || lastWPPathID != "10086009" {
		t.Fatalf("同时传入合法 wp_path_id 与 save_path 应采用显式 wp_path_id=10086009: code=%d got=%q body=%s", rwBoth.Code, lastWPPathID, rwBoth.Body.String())
	}
	if folderCalls.Load() != folderBeforeBoth {
		t.Fatalf("显式传入合法 wp_path_id 时无需额外调用目录解析 API: folderCalls=%d->%d", folderBeforeBoth, folderCalls.Load())
	}
	recBoth, _ := database.GetOfflineTaskTrack(ctx, "u115", hBoth)
	if recBoth == nil || recBoth.WPPathID != "10086009" {
		t.Fatalf("offline_task_track 应记录显式 wp_path_id=10086009，实际=%+v", recBoth)
	}

	// 6. 纯 Cookie 通道且本地缓存未命中自定义路径 -> 明确报错，绝不静默回退默认目录
	cookieOnlyCli := cloud115.NewClient(cloud115.Config{
		StorageSlug:   "u115",
		WebAPIBaseURL: mock115.URL,
		Cookies:       []cloud115.CookieCredential{{ID: "c1", App: cloud115.AppWeb, Cookie: "UID=10001;CID=10002;SEID=10003"}},
		OfflineStore:  NewDBOfflineTaskStore(database),
		APIQPS:        100,
	})
	defer cookieOnlyCli.Close()
	cookieSrv := NewServer(Dependencies{
		DB:       database,
		Auth:     authSvc,
		Cloud115: cookieOnlyCli,
	})
	addBeforeCookie := addCalls.Load()
	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(map[string]any{
		"urls":      []string{magInvalid},
		"save_path": "/offline/uncached-dir",
	})
	reqCookie := httptest.NewRequest(http.MethodPost, "/api/v1/cloud/offline/submit", &buf)
	reqCookie.Header.Set("X-API-KEY", boot.APIToken)
	reqCookie.Header.Set("Content-Type", "application/json")
	rwCookie := httptest.NewRecorder()
	cookieSrv.Handler().ServeHTTP(rwCookie, reqCookie)
	var respCookie APIResponse
	_ = json.Unmarshal(rwCookie.Body.Bytes(), &respCookie)
	if respCookie.Success || !strings.Contains(respCookie.Message, "未缓存目录") {
		t.Fatalf("纯 Cookie 通道未命中缓存时应明确报错: code=%d resp=%+v", rwCookie.Code, respCookie)
	}
	if addCalls.Load() != addBeforeCookie {
		t.Fatalf("纯 Cookie 通道目录未命中时严禁静默回退默认目录提交")
	}
}
