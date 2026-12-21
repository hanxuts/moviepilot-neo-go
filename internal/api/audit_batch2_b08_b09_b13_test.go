package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

type b08SlowCancelAction struct {
	started chan struct{}
}

func (a *b08SlowCancelAction) Type() string                      { return "B08SlowCancelAction" }
func (a *b08SlowCancelAction) Name() string                      { return "慢取消测试动作" }
func (a *b08SlowCancelAction) Description() string               { return "等待 ctx 取消" }
func (a *b08SlowCancelAction) Contract() workflow.ActionContract { return workflow.ActionContract{} }
func (a *b08SlowCancelAction) DefaultData() map[string]any       { return map[string]any{} }
func (a *b08SlowCancelAction) Execute(ctx context.Context, req workflow.ActionRequest) workflow.ActionResult {
	select {
	case a.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return workflow.ActionResult{
		Success: false,
		Done:    true,
		Message: "context deadline exceeded",
		Context: req.Context,
	}
}

func TestB08_WorkflowTerminalPersistUsesDetachedContextOnTimeoutOrCancel(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		SQLitePath: filepath.Join(t.TempDir(), "b08.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	created, err := database.CreateWorkflow(ctx, &db.WorkflowRow{
		Name:    "B08 Timeout Workflow",
		State:   "W",
		Actions: []any{map[string]any{"id": "n1", "type": "B08SlowCancelAction", "name": "慢节点"}},
		Flows:   []any{},
	})
	if err != nil || created == nil {
		t.Fatalf("CreateWorkflow failed: %v", err)
	}
	row, err := database.GetWorkflowByID(ctx, created.ID)
	if err != nil || row == nil {
		t.Fatalf("GetWorkflowByID failed: %v", err)
	}

	reg := workflow.NewRegistry()
	slowAct := &b08SlowCancelAction{started: make(chan struct{}, 1)}
	reg.Register(slowAct)
	eng := workflow.NewEngine(reg, nil)

	runCtx, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancel()

	res, err := executeAndPersistWorkflowInternal(runCtx, database, eng, row, true, "", nil, false)
	if err != nil {
		t.Fatalf("executeAndPersistWorkflowInternal unexpected err=%v", err)
	}
	if res.Success {
		t.Fatalf("超时取消的工作流应返回 Success=false")
	}

	// 验证数据库中的工作流终态已成功更新为 F，绝不永久卡在 state=R！
	after, err := database.GetWorkflowByID(ctx, created.ID)
	if err != nil || after == nil {
		t.Fatalf("GetWorkflowByID after run failed: %v", err)
	}
	if after.State != "F" {
		t.Fatalf("超时取消后工作流终态必须通过独立上下文落盘为 F，绝不能永久卡在 state=R，实际 state=%q", after.State)
	}
	if after.RunCount != 1 {
		t.Fatalf("期望 RunCount=1，实际=%d", after.RunCount)
	}
}

func TestB09_StrmManageAPIPreservesGlobalWhitelistAndTemplateOnSaveFalse(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		SQLitePath: filepath.Join(tmpDir, "b09.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	defaultRoot := filepath.Join(tmpDir, "strm-default")
	extraRoot := filepath.Join(tmpDir, "strm-extra")
	adhocRoot := filepath.Join(tmpDir, "strm-adhoc")
	for _, d := range []string{defaultRoot, extraRoot, adhocRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// 写入已有映射配置与全局模板
	if err := database.SetConfig(ctx, U115StrmConfigKey, map[string]any{
		"strm_output_dir":   defaultRoot,
		"strm_url_template": "http://127.0.0.1:3000/global/{{pickcode}}",
		"custom_mappings": []map[string]any{
			{
				"id":           "m1",
				"name":         "剧集库",
				"storage_slug": "u115",
				"cloud_dir":    "/media/tv",
				"strm_dir":     extraRoot,
				"enabled":      true,
				"auto_sync":    true,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	strmFile := filepath.Join(defaultRoot, "Movies", "Demo (2025)", "Demo.strm")
	if err := os.MkdirAll(filepath.Dir(strmFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strmFile, []byte("http://127.0.0.1:3000/old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     strmFile,
		MediaRelPath: "Movies/Demo (2025)/Demo.mkv",
		StorageSlug:  "u115",
		PickCode:     "pc999999",
		CloudPath:    "/media/Movies/Demo (2025)/Demo.mkv",
	}); err != nil {
		t.Fatal(err)
	}

	writer := strm.NewWriter(strm.WriterConfig{
		Projector: domain.PathProjector{
			CloudRoot: "/media",
			StrmRoot:  defaultRoot,
		},
		RedirectBaseURL:  "http://127.0.0.1:3000/api/v1/redirect",
		URLTemplate:      "http://127.0.0.1:3000/global/{{pickcode}}",
		AllowedStrmRoots: []string{defaultRoot, extraRoot},
		Store:            database,
	})
	gen := strm.NewGenerator(writer, database, nil, nil, nil, nil)

	srv := &Server{
		deps: Dependencies{
			DB:                     database,
			DefaultStrmRoot:        defaultRoot,
			DefaultRedirectBaseURL: "http://127.0.0.1:3000/api/v1/redirect",
			StrmWriter:             writer,
			StrmGenerator:          gen,
		},
	}

	// 1. 单目录生成（cloud_dir=/media/adhoc, strm_dir=adhocRoot）：绝不覆写缩小原有全局白名单 extraRoot
	genBody, _ := json.Marshal(map[string]any{
		"mode":      "incremental",
		"cloud_dir": "/media/adhoc",
		"strm_dir":  adhocRoot,
		"sync":      true,
	})
	reqGen := httptest.NewRequest(http.MethodPost, "/api/v1/cloud/strm/generate", bytes.NewReader(genBody))
	recGen := httptest.NewRecorder()
	srv.handleCloudStrmGenerate(recGen, reqGen)

	roots := writer.AllowedStrmRoots()
	hasRoot := make(map[string]bool, len(roots))
	for _, r := range roots {
		hasRoot[r] = true
	}
	if !hasRoot[defaultRoot] || !hasRoot[extraRoot] || !hasRoot[adhocRoot] {
		t.Fatalf("单目录生成绝不能覆写全局白名单，应保留 defaultRoot/extraRoot 并包含 adhocRoot，实际=%v", roots)
	}

	// 2. rewrite 时 save_template=false + 临时模板：仅本次重写生效，严禁污染全局共享模板
	tempTpl := "http://127.0.0.1:3000/ephemeral/{{pickcode}}"
	rwBody, _ := json.Marshal(map[string]any{
		"strm_url_template": tempTpl,
		"save_template":     false,
	})
	reqRW := httptest.NewRequest(http.MethodPost, "/api/v1/cloud/strm/rewrite", bytes.NewReader(rwBody))
	recRW := httptest.NewRecorder()
	srv.handleCloudStrmRewrite(recRW, reqRW)
	if recRW.Code != http.StatusOK {
		t.Fatalf("handleCloudStrmRewrite status=%d body=%s", recRW.Code, recRW.Body.String())
	}
	_, globalTpl := writer.URLTemplateSnapshot()
	if globalTpl != "http://127.0.0.1:3000/global/{{pickcode}}" {
		t.Fatalf("save_template=false 严禁修改全局共享模板，实际=%q", globalTpl)
	}
	content, err := os.ReadFile(strmFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "/ephemeral/pc999999") {
		t.Fatalf("本次重写应应用局部临时模板，实际=%q", string(content))
	}
}

func TestB13_SaveSyncDeleteConfigAtomicallyPreservesAllowedStrmRoots(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		SQLitePath: filepath.Join(tmpDir, "b13.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	defaultRoot := filepath.Join(tmpDir, "strm-main")
	extraRoot := filepath.Join(tmpDir, "strm-anime")
	if err := database.SetConfig(ctx, U115StrmConfigKey, map[string]any{
		"strm_output_dir": defaultRoot,
		"custom_mappings": []map[string]any{
			{
				"id":           "anime",
				"name":         "动漫库",
				"storage_slug": "u115",
				"cloud_dir":    "/media/anime",
				"strm_dir":     extraRoot,
				"enabled":      true,
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	wp := &mediaserver.WebhookProcessor{}
	srv := &Server{
		deps: Dependencies{
			DB:                     database,
			DefaultStrmRoot:        defaultRoot,
			DefaultRedirectBaseURL: "http://127.0.0.1:3000/api/v1/redirect",
			WebhookProc:            wp,
		},
	}

	body, _ := json.Marshal(map[string]any{
		"enabled": true,
		"mode":    "auto_strm",
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/cloud/sync-delete/config", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	srv.handleSaveSyncDeleteConfig(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("handleSaveSyncDeleteConfig failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	pol := wp.GetSyncDeletePolicy()
	has := make(map[string]bool, len(pol.AllowedStrmRoots))
	for _, r := range pol.AllowedStrmRoots {
		has[r] = true
	}
	if !has[defaultRoot] || !has[extraRoot] {
		t.Fatalf("保存同步删除配置后必须原子携带全部合法 AllowedStrmRoots（无瞬态丢失），实际=%v", pol.AllowedStrmRoots)
	}
}
