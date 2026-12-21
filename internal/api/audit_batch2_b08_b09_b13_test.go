package api

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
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
