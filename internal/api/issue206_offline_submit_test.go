package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
)

func TestIssue206_CloudOfflineSubmit_BatchDetailsAnd10008Adopt(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "issue206_api.db"), WALEnable: true})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	const (
		targetDirCID     = "2981001"
		otherDirCID      = "2982002"
		freshHash1       = "0123456789abcdef0123456789abcdef01234567"
		mismatchHash     = "1123456789abcdef0123456789abcdef01234567"
		freshHash2       = "2123456789abcdef0123456789abcdef01234567"
		sameDirAdoptHash = "3123456789abcdef0123456789abcdef01234567"
		notFoundHash     = "4123456789abcdef0123456789abcdef01234567"
	)

	mock115 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open/offline/get_quota_info":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"count": 100, "surplus": 90}})
		case "/open/offline/add_task_urls":
			_ = r.ParseForm()
			u := strings.ToLower(r.FormValue("urls"))
			if strings.Contains(u, mismatchHash) || strings.Contains(u, sameDirAdoptHash) || strings.Contains(u, notFoundHash) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state":   false,
					"code":    10008,
					"message": "任务已存在，请勿输入重复的链接地址",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "state": true})
		case "/open/offline/get_task_list":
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
							"file_id":     "88009001",
							"wp_path_id":  otherDirCID,
						},
						{
							"info_hash":   sameDirAdoptHash,
							"name":        "TestOfflineShow.2026.mkv",
							"status":      1,
							"percentDone": 75.0,
							"wp_path_id":  targetDirCID,
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mock115.Close()

	cli := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: mock115.URL,
		WebAPIBaseURL:  mock115.URL,
		OpenAPI:        cloud115.OpenAPICredential{AccessToken: "test-token"},
		OfflineStore:   NewDBOfflineTaskStore(database),
		APIQPS:         100,
	})
	defer cli.Close()

	boot := &config.BootstrapConfig{
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		SecretKey:                        "test-secret-issue206",
		ResourceSecretKey:                "test-res-secret-issue206",
		APIToken:                         "api-token-issue206",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	authSvc := auth.NewService(boot, database, nil, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("初始化超管失败: %v", err)
	}

	deps := Dependencies{
		DB:       database,
		Auth:     authSvc,
		Cloud115: cli,
	}
	srv := NewServer(deps)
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

	// 1. 批量提交 1 成功 + 1 异目录 code=10008 失败：
	//    - success=true，data 仅含 1 条成功项（兼容既有契约）
	//    - message 明确包含失败标识 [#2 11234567] 与目录不一致原因
	//    - 严禁泄露原始链接中敏感 tracker token 参数
	sensitiveSecret := "SECRET_TRACKER_PASSKEY_998877"
	rwPartial := postSubmit(map[string]any{
		"urls": []string{
			"magnet:?xt=urn:btih:" + freshHash1 + "&dn=TestOfflineShow.New.2026",
			"magnet:?xt=urn:btih:" + mismatchHash + "&tr=https://tracker.example.test/announce?passkey=" + sensitiveSecret,
		},
		"wp_path_id": targetDirCID,
	})
	if rwPartial.Code != http.StatusOK {
		t.Fatalf("部分成功应返回 200: code=%d body=%s", rwPartial.Code, rwPartial.Body.String())
	}
	var partialResp struct {
		Success bool                         `json:"success"`
		Message string                       `json:"message"`
		Data    []cloud115.OfflineTaskRecord `json:"data"`
	}
	if err := json.Unmarshal(rwPartial.Body.Bytes(), &partialResp); err != nil {
		t.Fatalf("解析部分成功响应失败: %v", err)
	}
	if !partialResp.Success || len(partialResp.Data) != 1 || partialResp.Data[0].InfoHash != freshHash1 {
		t.Fatalf("部分成功契约异常: %+v", partialResp)
	}
	if !strings.Contains(partialResp.Message, "部分离线任务提交成功（1/2）") ||
		!strings.Contains(partialResp.Message, "[#2 11234567]") ||
		!strings.Contains(partialResp.Message, "保存目录与本次目标目录不一致") {
		t.Fatalf("部分成功 message 缺少失败明细标识或原因: %q", partialResp.Message)
	}
	if strings.Contains(partialResp.Message, sensitiveSecret) || strings.Contains(partialResp.Message, otherDirCID) {
		t.Fatalf("失败明细严禁泄露敏感链接参数或异目录 CID: %q", partialResp.Message)
	}
	if recMis, _ := database.GetOfflineTaskTrack(ctx, "u115", mismatchHash); recMis != nil {
		t.Fatalf("异目录任务严禁写入本地 offline_task_track: %+v", recMis)
	}

	// 2. 批量提交 1 新任务 + 1 同目录 code=10008 安全认领 -> 2/2 全部成功纳入追踪
	rwAdopt := postSubmit(map[string]any{
		"urls": []string{
			"magnet:?xt=urn:btih:" + freshHash2 + "&dn=TestOfflineShow.Second.2026",
			"magnet:?xt=urn:btih:" + sameDirAdoptHash,
		},
		"wp_path_id": targetDirCID,
	})
	if rwAdopt.Code != http.StatusOK {
		t.Fatalf("同目录认领批量提交应返回 200: code=%d body=%s", rwAdopt.Code, rwAdopt.Body.String())
	}
	var adoptResp struct {
		Success bool                         `json:"success"`
		Message string                       `json:"message"`
		Data    []cloud115.OfflineTaskRecord `json:"data"`
	}
	if err := json.Unmarshal(rwAdopt.Body.Bytes(), &adoptResp); err != nil {
		t.Fatalf("解析认领响应失败: %v", err)
	}
	if !adoptResp.Success || len(adoptResp.Data) != 2 {
		t.Fatalf("1 新建 + 1 同目录认领应 2/2 成功: %+v", adoptResp)
	}
	if adoptResp.Data[1].InfoHash != sameDirAdoptHash || adoptResp.Data[1].Name != "TestOfflineShow.2026.mkv" || adoptResp.Data[1].Percent != 75.0 {
		t.Fatalf("认领项应包含远端真实名称与进度: %+v", adoptResp.Data[1])
	}
	if recAd, _ := database.GetOfflineTaskTrack(ctx, "u115", sameDirAdoptHash); recAd == nil || recAd.WPPathID != targetDirCID {
		t.Fatalf("同目录认领任务应写入本地 offline_task_track: %+v", recAd)
	}

	// 3. 全部失败（0/2）-> success=false 且包含两条带序号的失败明细
	rwAllFail := postSubmit(map[string]any{
		"urls": []string{
			"magnet:?xt=urn:btih:" + mismatchHash,
			"magnet:?xt=urn:btih:" + notFoundHash,
		},
		"wp_path_id": targetDirCID,
	})
	var allFailResp APIResponse
	if err := json.Unmarshal(rwAllFail.Body.Bytes(), &allFailResp); err != nil {
		t.Fatalf("解析全部失败响应失败: %v", err)
	}
	if allFailResp.Success {
		t.Fatalf("0/2 全部失败时 success 必须为 false: %+v", allFailResp)
	}
	if !strings.Contains(allFailResp.Message, "0/2") ||
		!strings.Contains(allFailResp.Message, "[#1 11234567]") ||
		!strings.Contains(allFailResp.Message, "[#2 41234567]") ||
		!strings.Contains(allFailResp.Message, "保存目录与本次目标目录不一致") ||
		!strings.Contains(allFailResp.Message, "10008") {
		t.Fatalf("全部失败 message 应含两条带序号明细与原因: %q", allFailResp.Message)
	}

	// 4. 超多失败条数（7 条）应截断仅展示前 5 条并注明其余数量
	manyInvalid := make([]string, 7)
	for i := range manyInvalid {
		manyInvalid[i] = "https://invalid.example.test/file.torrent?token=SENSITIVE_TOKEN"
	}
	rwManyFail := postSubmit(map[string]any{
		"urls":       manyInvalid,
		"wp_path_id": targetDirCID,
	})
	var manyFailResp APIResponse
	_ = json.Unmarshal(rwManyFail.Body.Bytes(), &manyFailResp)
	if manyFailResp.Success ||
		!strings.Contains(manyFailResp.Message, "[#5]") ||
		strings.Contains(manyFailResp.Message, "[#6]") ||
		!strings.Contains(manyFailResp.Message, "其余 2 条失败已省略") ||
		strings.Contains(manyFailResp.Message, "SENSITIVE_TOKEN") {
		t.Fatalf("超多失败明细应合理截断且脱敏: %q", manyFailResp.Message)
	}

	// 5. MCP 同源入口 cloud_offline_submit 验证：异目录 code=10008 归入 failed 并带 info_hash 与脱敏原因
	mcpAuth := mcp.NewAuthenticator(mcp.AuthConfig{
		APITokenProvider: func() string { return boot.APIToken },
		Superuser:        "admin",
	})
	mcpSrv := mcp.NewServer(mcpAuth, NewMCPBackend(deps))
	rpcBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "cloud_offline_submit",
			"arguments": map[string]any{
				"urls": []string{
					"magnet:?xt=urn:btih:" + mismatchHash,
					"magnet:?xt=urn:btih:" + sameDirAdoptHash,
				},
				"wp_path_id": targetDirCID,
			},
		},
	})
	mcpReq := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(rpcBody))
	mcpReq.Header.Set("X-API-KEY", boot.APIToken)
	mcpRR := httptest.NewRecorder()
	mcpSrv.ServeHTTP(mcpRR, mcpReq)
	if mcpRR.Code != http.StatusOK {
		t.Fatalf("MCP cloud_offline_submit 响应异常: code=%d body=%s", mcpRR.Code, mcpRR.Body.String())
	}
	bodyText := mcpRR.Body.String()
	if !strings.Contains(bodyText, `"info_hash":"`+mismatchHash+`"`) || !strings.Contains(bodyText, "保存目录与本次目标目录不一致") {
		t.Fatalf("MCP cloud_offline_submit 失败项应包含 info_hash 与目录不一致原因: %s", bodyText)
	}
	if !strings.Contains(bodyText, `"duplicated":[{`) {
		t.Fatalf("MCP cloud_offline_submit 已认领的同目录任务二次提交应归入 duplicated: %s", bodyText)
	}
}
