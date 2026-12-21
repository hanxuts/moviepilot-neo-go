package workflow

import (
	"context"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

type panicTestAction struct {
	name      string
	panicOnce bool
	calls     atomic.Int32
}

func (a *panicTestAction) Type() string                { return a.name }
func (a *panicTestAction) Name() string                { return a.name }
func (a *panicTestAction) Description() string         { return a.name }
func (a *panicTestAction) Contract() ActionContract    { return ActionContract{} }
func (a *panicTestAction) DefaultData() map[string]any { return map[string]any{} }

func (a *panicTestAction) Execute(_ context.Context, req ActionRequest) ActionResult {
	n := a.calls.Add(1)
	if !a.panicOnce || n == 1 {
		panic("boom from test action")
	}
	return ActionResult{Success: true, Done: true, Message: "recovered on retry", Context: req.Context}
}

type mutatingRetryAction struct {
	calls           atomic.Int32
	secondAttemptIn map[string]any
	secondAttemptRT map[string]any
}

func (a *mutatingRetryAction) Type() string                { return "test_mutating_retry" }
func (a *mutatingRetryAction) Name() string                { return "test_mutating_retry" }
func (a *mutatingRetryAction) Description() string         { return "test_mutating_retry" }
func (a *mutatingRetryAction) Contract() ActionContract    { return ActionContract{} }
func (a *mutatingRetryAction) DefaultData() map[string]any { return map[string]any{} }

func (a *mutatingRetryAction) Execute(_ context.Context, req ActionRequest) ActionResult {
	n := a.calls.Add(1)
	if n == 1 {
		// 模拟第 1 次失败前半途污染 Inputs 与 Runtime（含嵌套 map 与 slice）
		if req.Inputs != nil {
			req.Inputs["dirty_key"] = "polluted"
			req.Inputs["node_outputs.n1.top_val"] = "corrupted"
			if nested, ok := req.Inputs["node_outputs.n1.nested"].(map[string]any); ok {
				nested["inner"] = "mutated_inner"
				nested["extra"] = true
			}
			if list, ok := req.Inputs["node_outputs.n1.items"].([]any); ok && len(list) > 0 {
				list[0] = "mutated_item"
			}
		}
		if req.Runtime != nil {
			req.Runtime["dirty_rt"] = "polluted_rt"
			req.Runtime["node_name"] = "corrupted_name"
		}
		return ActionResult{Success: false, Done: true, Message: "transient failure", Context: req.Context}
	}
	a.secondAttemptIn = deepCloneMap(req.Inputs)
	a.secondAttemptRT = deepCloneMap(req.Runtime)
	return ActionResult{Success: true, Done: true, Message: "ok on retry", Context: req.Context}
}

// TestB02_ActionPanicRecoveredWithoutCrashingProcess 验证 B-02：
// 动作 goroutine 发生 panic 时必须被 recover 捕获转为规范错误，不击穿主进程也不导致 DAG 调度死锁。
func TestB02_ActionPanicRecoveredWithoutCrashingProcess(t *testing.T) {
	t.Run("持续panic节点优雅失败且不阻塞并行健康节点", func(t *testing.T) {
		reg := NewRegistry()
		panicHandler := &panicTestAction{name: "test_always_panic"}
		reg.Register(panicHandler)

		var healthyRan atomic.Bool
		reg.Register(customFuncAction{
			typ: "test_healthy",
			fn: func(_ context.Context, req ActionRequest) ActionResult {
				healthyRan.Store(true)
				return ActionResult{Success: true, Done: true, Message: "healthy", Context: req.Context}
			},
		})

		wf := &Workflow{
			ID:   201,
			Name: "B02 Panic Test",
			Actions: []Action{
				{ID: "n_panic", Type: "test_always_panic", Name: "PanicNode", Data: map[string]any{"fail_policy": "continue"}},
				{ID: "n_ok", Type: "test_healthy", Name: "HealthyNode", Data: map[string]any{}},
			},
		}
		res := ExecuteWorkflow(context.Background(), wf, ExecuteOptions{Registry: reg, FromBegin: true})
		if res.Success {
			t.Fatalf("包含 panic 失败节点的工作流不得报告成功: %+v", res)
		}
		if !strings.Contains(res.ErrMsg, "panic") || !strings.Contains(res.ErrMsg, "boom from test action") {
			t.Fatalf("期望错误信息包含 panic 详情，实际 ErrMsg=%q", res.ErrMsg)
		}
		if !healthyRan.Load() {
			t.Fatalf("同 DAG 并行健康节点应正常执行完成")
		}
		if res.ExecutionState == nil || res.ExecutionState.Nodes["n_panic"] == nil || res.ExecutionState.Nodes["n_panic"].State != "failed" {
			t.Fatalf("panic 节点终态必须为 failed，实际=%+v", res.ExecutionState)
		}
	})

	t.Run("首次panic后可通过重试恢复成功", func(t *testing.T) {
		reg := NewRegistry()
		h := &panicTestAction{name: "test_panic_once", panicOnce: true}
		reg.Register(h)
		wf := &Workflow{
			ID:   202,
			Name: "B02 Panic Retry",
			Actions: []Action{
				{
					ID:   "n_retry",
					Type: "test_panic_once",
					Name: "PanicOnce",
					Data: map[string]any{
						"retry": map[string]any{"max_attempts": 2, "interval": 0},
					},
				},
			},
		}
		res := ExecuteWorkflow(context.Background(), wf, ExecuteOptions{Registry: reg, FromBegin: true})
		if !res.Success {
			t.Fatalf("首次 panic 重试后应恢复成功，实际 res=%+v", res)
		}
		if h.calls.Load() != 2 {
			t.Fatalf("期望执行 2 次，实际=%d", h.calls.Load())
		}
	})
}

// TestB02_RetryDeepClonesInputsAndRuntimeMaps 验证 B-02：
// 动作重试时深拷贝 Inputs 与 Runtime map，前一次失败半途修改绝不污染后续重试。
func TestB02_RetryDeepClonesInputsAndRuntimeMaps(t *testing.T) {
	reg := NewRegistry()
	mutHandler := &mutatingRetryAction{}
	reg.Register(mutHandler)

	reg.Register(customFuncAction{
		typ: "test_producer",
		fn: func(_ context.Context, req ActionRequest) ActionResult {
			return ActionResult{
				Success: true,
				Done:    true,
				Context: req.Context,
				Outputs: map[string]any{
					"top_val": "clean_value",
					"nested":  map[string]any{"inner": "clean_inner"},
					"items":   []any{"alpha", "beta"},
				},
			}
		},
	})

	wf := &Workflow{
		ID:   203,
		Name: "B02 Retry Map Isolation",
		Actions: []Action{
			{ID: "n1", Type: "test_producer", Name: "Producer"},
			{
				ID:     "n2",
				Type:   "test_mutating_retry",
				Name:   "MutatingConsumer",
				Inputs: []string{"node_outputs.n1.top_val", "node_outputs.n1.nested", "node_outputs.n1.items"},
				Data: map[string]any{
					"retry": map[string]any{"max_attempts": 2, "interval": 0},
				},
			},
		},
		Flows: []ActionFlow{{Source: "n1", Target: "n2"}},
	}

	res := ExecuteWorkflow(context.Background(), wf, ExecuteOptions{Registry: reg, FromBegin: true})
	if !res.Success {
		t.Fatalf("重试隔离场景工作流应成功，实际=%+v", res)
	}
	if mutHandler.calls.Load() != 2 {
		t.Fatalf("期望调用 2 次，实际=%d", mutHandler.calls.Load())
	}
	if _, polluted := mutHandler.secondAttemptIn["dirty_key"]; polluted {
		t.Fatalf("第 2 次重试 Inputs 被第 1 次写入的 dirty_key 污染: %+v", mutHandler.secondAttemptIn)
	}
	if mutHandler.secondAttemptIn["node_outputs.n1.top_val"] != "clean_value" {
		t.Fatalf("第 2 次重试 top_val 被污染: %+v", mutHandler.secondAttemptIn)
	}
	wantNested := map[string]any{"inner": "clean_inner"}
	if !reflect.DeepEqual(mutHandler.secondAttemptIn["node_outputs.n1.nested"], wantNested) {
		t.Fatalf("第 2 次重试嵌套 map 被污染: got=%+v want=%+v", mutHandler.secondAttemptIn["node_outputs.n1.nested"], wantNested)
	}
	wantItems := []any{"alpha", "beta"}
	if !reflect.DeepEqual(mutHandler.secondAttemptIn["node_outputs.n1.items"], wantItems) {
		t.Fatalf("第 2 次重试嵌套 slice 被污染: got=%+v want=%+v", mutHandler.secondAttemptIn["node_outputs.n1.items"], wantItems)
	}
	if _, polluted := mutHandler.secondAttemptRT["dirty_rt"]; polluted {
		t.Fatalf("第 2 次重试 Runtime 被 dirty_rt 污染: %+v", mutHandler.secondAttemptRT)
	}
	if mutHandler.secondAttemptRT["attempt"] != 2 {
		t.Fatalf("期望第 2 次重试 Runtime.attempt=2，实际=%+v", mutHandler.secondAttemptRT["attempt"])
	}
}
