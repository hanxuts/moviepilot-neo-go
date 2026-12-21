package workflow

import (
	"context"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

type hunt210DirtyContextRetryAction struct {
	calls              atomic.Int32
	failAll            bool
	secondFileItems    []FileItem
	secondRuntimeState map[string]any
	secondWorkflowCtx  map[string]any
}

func (a *hunt210DirtyContextRetryAction) Type() string                { return "hunt210_dirty_ctx_retry" }
func (a *hunt210DirtyContextRetryAction) Name() string                { return "hunt210_dirty_ctx_retry" }
func (a *hunt210DirtyContextRetryAction) Description() string         { return "hunt210_dirty_ctx_retry" }
func (a *hunt210DirtyContextRetryAction) Contract() ActionContract    { return ActionContract{} }
func (a *hunt210DirtyContextRetryAction) DefaultData() map[string]any { return map[string]any{} }

func (a *hunt210DirtyContextRetryAction) Execute(_ context.Context, req ActionRequest) ActionResult {
	n := a.calls.Add(1)
	if n == 1 {
		// 模拟第 1 次失败前就地污染 FileItems / RuntimeState / WorkflowContext
		if len(req.Context.FileItems) > 0 {
			req.Context.FileItems[0].Name = "CORRUPTED_BY_ATTEMPT_1.mkv"
		}
		req.Context.FileItems = append(req.Context.FileItems, FileItem{
			Storage: "local",
			Type:    "file",
			Path:    "/media/dirty_attempt_1.mkv",
			Name:    "dirty_attempt_1.mkv",
		})
		req.Context.EnsurePartitions()
		req.Context.RuntimeState["dirty_marker"] = "leaked_from_attempt_1"
		if nested, ok := req.Context.RuntimeState["nested_state"].(map[string]any); ok {
			nested["stage"] = "mutated_in_attempt_1"
		}
		req.Context.WorkflowContext["dirty_wf_key"] = "polluted"
		return ActionResult{Success: false, Done: true, Message: "attempt 1 transient error", Context: req.Context}
	}

	// 记录第 2 次重试收到的上下文快照
	a.secondFileItems = append([]FileItem(nil), req.Context.FileItems...)
	a.secondRuntimeState = deepCloneMap(req.Context.RuntimeState)
	a.secondWorkflowCtx = deepCloneMap(req.Context.WorkflowContext)

	if a.failAll {
		req.Context.RuntimeState["final_diag"] = "attempt_2_failed"
		return ActionResult{Success: false, Done: true, Message: "attempt 2 failed", Context: req.Context}
	}
	req.Context.RuntimeState["clean_result"] = "attempt_2_ok"
	return ActionResult{Success: true, Done: true, Message: "ok on attempt 2", Context: req.Context}
}

// TestHunt210_RetryActionContextSnapshotIsolation 验证 HUNT2-10：
// retry.max_attempts=2 时，第 1 次失败写入的脏 FileItems / RuntimeState / WorkflowContext 绝不泄露给第 2 次重试。
func TestHunt210_RetryActionContextSnapshotIsolation(t *testing.T) {
	t.Run("首次失败污染上下文后第2次重试收到干净初始快照", func(t *testing.T) {
		reg := NewRegistry()
		retryAct := &hunt210DirtyContextRetryAction{}
		reg.Register(retryAct)
		reg.Register(customFuncAction{
			typ: "hunt210_seed_ctx",
			fn: func(_ context.Context, req ActionRequest) ActionResult {
				req.Context.EnsurePartitions()
				req.Context.FileItems = []FileItem{
					{Storage: "local", Type: "file", Path: "/media/clean.mkv", Name: "clean.mkv"},
				}
				req.Context.RuntimeState["initial_flag"] = "clean"
				req.Context.RuntimeState["nested_state"] = map[string]any{"stage": "initial"}
				req.Context.WorkflowContext["seed"] = "clean_seed"
				return ActionResult{
					Success: true,
					Done:    true,
					Context: req.Context,
					Outputs: map[string]any{
						"fileitems": req.Context.FileItems,
					},
				}
			},
		})

		wf := &Workflow{
			ID:   3101,
			Name: "HUNT2-10 Retry Context Snapshot Isolation",
			Actions: []Action{
				{ID: "seed", Type: "hunt210_seed_ctx", Name: "初始化上下文"},
				{
					ID:   "retry_node",
					Type: "hunt210_dirty_ctx_retry",
					Name: "可重试节点",
					Retry: &RetryConfig{
						MaxAttempts: 2,
						Interval:    0,
					},
				},
			},
			Flows: []ActionFlow{{ID: "e1", Source: "seed", Target: "retry_node"}},
		}

		res := ExecuteWorkflow(context.Background(), wf, ExecuteOptions{Registry: reg, FromBegin: true})
		if !res.Success {
			t.Fatalf("期望重试成功后工作流成功，实际 res=%+v", res)
		}
		if retryAct.calls.Load() != 2 {
			t.Fatalf("期望执行 2 次，实际=%d", retryAct.calls.Load())
		}

		wantFiles := []FileItem{
			{Storage: "local", Type: "file", Path: "/media/clean.mkv", Name: "clean.mkv"},
		}
		if !reflect.DeepEqual(retryAct.secondFileItems, wantFiles) {
			t.Fatalf("HUNT2-10: 第 2 次重试 FileItems 被第 1 次失败污染: got=%+v want=%+v", retryAct.secondFileItems, wantFiles)
		}
		if _, leaked := retryAct.secondRuntimeState["dirty_marker"]; leaked {
			t.Fatalf("HUNT2-10: 第 2 次重试 RuntimeState 泄露了 dirty_marker: %+v", retryAct.secondRuntimeState)
		}
		if retryAct.secondRuntimeState["initial_flag"] != "clean" {
			t.Fatalf("HUNT2-10: 第 2 次重试缺少干净 initial_flag: %+v", retryAct.secondRuntimeState)
		}
		wantNested := map[string]any{"stage": "initial"}
		if !reflect.DeepEqual(retryAct.secondRuntimeState["nested_state"], wantNested) {
			t.Fatalf("HUNT2-10: 第 2 次重试 RuntimeState.nested_state 被污染: got=%+v want=%+v", retryAct.secondRuntimeState["nested_state"], wantNested)
		}
		if _, leaked := retryAct.secondWorkflowCtx["dirty_wf_key"]; leaked {
			t.Fatalf("HUNT2-10: 第 2 次重试 WorkflowContext 被污染: %+v", retryAct.secondWorkflowCtx)
		}
		if retryAct.secondWorkflowCtx["seed"] != "clean_seed" {
			t.Fatalf("HUNT2-10: 第 2 次重试 WorkflowContext.seed 异常: %+v", retryAct.secondWorkflowCtx)
		}
		if res.Context == nil || res.Context.RuntimeState["clean_result"] != "attempt_2_ok" {
			t.Fatalf("期望工作流最终上下文保留成功重试的产出，实际=%+v", res.Context)
		}
		if _, leaked := res.Context.RuntimeState["dirty_marker"]; leaked {
			t.Fatalf("工作流最终上下文不应残留第 1 次失败的 dirty_marker: %+v", res.Context.RuntimeState)
		}
	})

	t.Run("全部重试失败时第2次仍干净且最终返回第2次诊断结果", func(t *testing.T) {
		reg := NewRegistry()
		retryAct := &hunt210DirtyContextRetryAction{failAll: true}
		reg.Register(retryAct)

		wf := &Workflow{
			ID:   3102,
			Name: "HUNT2-10 Retry Exhausted",
			Actions: []Action{
				{
					ID:    "retry_fail",
					Type:  "hunt210_dirty_ctx_retry",
					Name:  "持续失败节点",
					Retry: &RetryConfig{MaxAttempts: 2, Interval: 0},
				},
			},
		}

		res := ExecuteWorkflow(context.Background(), wf, ExecuteOptions{Registry: reg, FromBegin: true})
		if res.Success {
			t.Fatalf("持续失败的工作流不得返回成功")
		}
		if retryAct.calls.Load() != 2 {
			t.Fatalf("期望执行 2 次，实际=%d", retryAct.calls.Load())
		}
		if len(retryAct.secondFileItems) != 0 {
			t.Fatalf("第 2 次重试不应携带第 1 次追加的脏 FileItems: %+v", retryAct.secondFileItems)
		}
		if _, leaked := retryAct.secondRuntimeState["dirty_marker"]; leaked {
			t.Fatalf("第 2 次重试不应携带第 1 次写入的 dirty_marker: %+v", retryAct.secondRuntimeState)
		}
	})
}

// TestHunt210_ValidateWorkflowRejectsEmptyOrWhitespaceActionIDWithoutFlows 验证 HUNT2-10：
// 无论 flows 是否为空，ValidateWorkflowDefinition 均必须拒绝空或纯空白 Action.ID，避免 0 节点假成功。
func TestHunt210_ValidateWorkflowRejectsEmptyOrWhitespaceActionIDWithoutFlows(t *testing.T) {
	invalidCases := []struct {
		name string
		wf   *Workflow
	}{
		{
			name: "无flows且空字符串ID",
			wf: &Workflow{
				Name: "empty-id-no-flows",
				Actions: []Action{
					{ID: "", Type: "NoteAction", Name: "无ID节点"},
				},
			},
		},
		{
			name: "无flows且纯空白ID",
			wf: &Workflow{
				Name: "whitespace-id-no-flows",
				Actions: []Action{
					{ID: "n1", Type: "NoteAction", Name: "正常节点"},
					{ID: "  \t\n ", Type: "NoteAction", Name: "空白ID节点"},
				},
				Flows: []ActionFlow{},
			},
		},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateWorkflowDefinition(tc.wf)
			if err == nil {
				t.Fatalf("HUNT2-10: %s 必须被 ValidateWorkflowDefinition 拒绝", tc.name)
			}
			if !strings.Contains(err.Error(), "id") {
				t.Fatalf("期望错误信息指明缺少有效 id，实际=%v", err)
			}
		})
	}

	validWF := &Workflow{
		Name: "valid-no-flows",
		Actions: []Action{
			{ID: "n1", Type: "NoteAction", Name: "节点1"},
			{ID: "n2", Type: "NoteAction", Name: "节点2"},
		},
	}
	if err := ValidateWorkflowDefinition(validWF); err != nil {
		t.Fatalf("有效非空 Action.ID（无 flows）应通过校验，实际=%v", err)
	}
}
