package workflow

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGroup3_BUG060_BUG061_ValidateDAGAndExecutionParams(t *testing.T) {
	// BUG-060: 重复节点 ID
	dupWF := &Workflow{
		Name: "dup",
		Actions: []Action{
			{ID: "n1", Type: "NoteAction", Name: "A"},
			{ID: "n1", Type: "NoteAction", Name: "B"},
		},
	}
	if err := ValidateWorkflowDefinition(dupWF); err == nil || !strings.Contains(err.Error(), "重复") {
		t.Fatalf("重复节点 ID 必须被拒绝，实际 err=%v", err)
	}

	// BUG-060: 悬空边
	dangleWF := &Workflow{
		Name:    "dangle",
		Actions: []Action{{ID: "n1", Type: "NoteAction"}},
		Flows:   []ActionFlow{{Source: "n1", Target: "missing"}},
	}
	if err := ValidateWorkflowDefinition(dangleWF); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("悬空边必须被拒绝，实际 err=%v", err)
	}

	// BUG-060: 自循环
	selfLoopWF := &Workflow{
		Name:    "selfloop",
		Actions: []Action{{ID: "n1", Type: "NoteAction"}},
		Flows:   []ActionFlow{{Source: "n1", Target: "n1"}},
	}
	if err := ValidateWorkflowDefinition(selfLoopWF); err == nil || !strings.Contains(err.Error(), "自循环") {
		t.Fatalf("自循环必须被拒绝，实际 err=%v", err)
	}

	// BUG-060: 多节点有向环
	cycleWF := &Workflow{
		Name: "cycle",
		Actions: []Action{
			{ID: "n1", Type: "NoteAction"},
			{ID: "n2", Type: "NoteAction"},
		},
		Flows: []ActionFlow{
			{Source: "n1", Target: "n2"},
			{Source: "n2", Target: "n1"},
		},
	}
	if err := ValidateWorkflowDefinition(cycleWF); err == nil || !strings.Contains(err.Error(), "环路") {
		t.Fatalf("有向环必须被拒绝，实际 err=%v", err)
	}

	// BUG-061 & BUG-162 & BUG-163: 负数及溢出上限参数
	badCases := []struct {
		name string
		wf   *Workflow
	}{
		{
			name: "negative_timeout",
			wf:   &Workflow{Actions: []Action{{ID: "n1", Type: "NoteAction", Timeout: -1}}},
		},
		{
			name: "overflow_timeout",
			wf:   &Workflow{Actions: []Action{{ID: "n1", Type: "NoteAction", Timeout: 10000000000}}},
		},
		{
			name: "negative_loop_interval",
			wf:   &Workflow{Actions: []Action{{ID: "n1", Type: "NoteAction", Loop: true, LoopInterval: -2}}},
		},
		{
			name: "negative_retry_attempts",
			wf:   &Workflow{Actions: []Action{{ID: "n1", Type: "NoteAction", Retry: &RetryConfig{MaxAttempts: -1}}}},
		},
		{
			name: "negative_retry_interval",
			wf:   &Workflow{Actions: []Action{{ID: "n1", Type: "NoteAction", Retry: &RetryConfig{MaxAttempts: 2, Interval: -1}}}},
		},
		{
			name: "overflow_retry_interval",
			wf:   &Workflow{Actions: []Action{{ID: "n1", Type: "NoteAction", Retry: &RetryConfig{MaxAttempts: 3, Interval: 1e20}}}},
		},
		{
			name: "negative_max_workers",
			wf:   &Workflow{Actions: []Action{{ID: "n1", Type: "NoteAction"}}, ExecutionConfig: &ExecutionConfig{MaxWorkers: -3}},
		},
		{
			name: "data_negative_timeout",
			wf:   &Workflow{Actions: []Action{{ID: "n1", Type: "NoteAction", Data: map[string]any{"timeout": -5}}}},
		},
	}
	for _, tc := range badCases {
		if err := ValidateWorkflowDefinition(tc.wf); err == nil {
			t.Fatalf("用例 %s 应校验失败但通过了", tc.name)
		}
	}

	// BUG-061: 模拟器对负数执行参数必须输出 error 诊断且 success=false
	sim := NewSimulator(nil, nil)
	simResp := sim.Simulate(context.Background(), WorkflowSimulateRequest{
		Actions:  []Action{{ID: "n1", Type: "NoteAction", Timeout: -1, LoopInterval: -2}},
		Scenario: "normal",
	})
	if simResp.Success || len(simResp.Diagnostics) == 0 {
		t.Fatalf("模拟器对负数执行参数必须返回诊断错误，实际 success=%v diags=%+v", simResp.Success, simResp.Diagnostics)
	}
}

func TestGroup3_BUG126_ValidateWorkflowState(t *testing.T) {
	if st, err := ValidateWorkflowState("", true); err != nil || st != "W" {
		t.Fatalf("空状态默认应为 W: st=%q err=%v", st, err)
	}
	if st, err := ValidateWorkflowState("p", true); err != nil || st != "P" {
		t.Fatalf("p 应规范化为 P: st=%q err=%v", st, err)
	}
	if _, err := ValidateWorkflowState("BT4B_NONSENSE", true); err == nil {
		t.Fatalf("非法状态必须被拒绝")
	}
}

func TestGroup3_BUG161_ResumeRerunsFailedNodeAndNeverWritesFalseSuccess(t *testing.T) {
	reg := NewRegistry()
	var ran atomic.Int32
	reg.Register(customFuncAction{
		typ: "RecoverableAction",
		fn: func(_ context.Context, req ActionRequest) ActionResult {
			ran.Add(1)
			return ActionResult{Success: true, Done: true, Message: "recovered", Context: req.Context}
		},
	})
	reg.Register(customFuncAction{
		typ: "AlwaysFailAction",
		fn: func(_ context.Context, req ActionRequest) ActionResult {
			ran.Add(1)
			return ActionResult{Success: false, Done: true, Message: "still broken", Context: req.Context}
		},
	})

	// 场景 1：历史失败节点被修复为可成功节点后，from_begin=false 必须真实执行它并清理错误
	wfFixed := &Workflow{
		ID: 1611,
		Actions: []Action{
			{ID: "n1", Type: "RecoverableAction", Name: "已修复节点"},
		},
		ExecutionState: &ExecutionState{
			Version: 1,
			Nodes: map[string]*NodeExecutionMeta{
				"n1": {State: "failed", Message: "old err"},
			},
			Errors: map[string]string{"n1": "old err"},
		},
	}
	resFixed := ExecuteWorkflow(context.Background(), wfFixed, ExecuteOptions{Registry: reg, FromBegin: false})
	if !resFixed.Success || ran.Load() != 1 {
		t.Fatalf("修复后断点续跑应执行节点并成功: ok=%v ran=%d err=%s", resFixed.Success, ran.Load(), resFixed.ErrMsg)
	}
	if resFixed.ExecutionState.Nodes["n1"].State != "success" || len(resFixed.ExecutionState.Errors) != 0 {
		t.Fatalf("修复后节点状态与错误未清理: node=%+v errs=%+v", resFixed.ExecutionState.Nodes["n1"], resFixed.ExecutionState.Errors)
	}

	// 场景 2：历史失败节点未修复时，from_begin=false 绝不能跳过并报告成功
	ran.Store(0)
	wfBroken := &Workflow{
		ID: 1612,
		Actions: []Action{
			{ID: "n1", Type: "AlwaysFailAction", Name: "仍失败节点"},
		},
		ExecutionState: &ExecutionState{
			Version: 1,
			Nodes: map[string]*NodeExecutionMeta{
				"n1": {State: "failed", Message: "old err"},
			},
			Errors: map[string]string{"n1": "old err"},
		},
	}
	resBroken := ExecuteWorkflow(context.Background(), wfBroken, ExecuteOptions{Registry: reg, FromBegin: false})
	if resBroken.Success || ran.Load() != 1 {
		t.Fatalf("未修复失败节点绝不能报告成功: ok=%v ran=%d", resBroken.Success, ran.Load())
	}
}

func TestGroup3_BUG162_BUG163_SafeDurationPreventsOverflow(t *testing.T) {
	// BUG-162: 超大 timeout 秒数运行期安全换算不会溢出成负 Duration 导致立即超时
	wf := &Workflow{
		ID: 1621,
		Actions: []Action{
			{ID: "n1", Type: "NoteAction", Name: "大超时备注", Timeout: 10000000000, Data: map[string]any{"note": "ok"}},
		},
	}
	res := ExecuteWorkflow(context.Background(), wf, ExecuteOptions{FromBegin: true})
	if !res.Success {
		t.Fatalf("超大 timeout 不应因 Duration 溢出立即超时失败: err=%s", res.ErrMsg)
	}

	// BUG-163: safeFloatSecondsToDuration 对 1e20 不会溢出成负数
	d := safeFloatSecondsToDuration(1e20, MaxRetryIntervalSeconds)
	if d <= 0 || d != time.Duration(MaxRetryIntervalSeconds)*time.Second {
		t.Fatalf("safeFloatSecondsToDuration(1e20) 应安全钳位至上限正值，实际=%v", d)
	}
}

func TestGroup3_BUG140_TimeoutCancelsCtxAndGatesLateStateWrites(t *testing.T) {
	reg := NewRegistry()
	unblock := make(chan struct{})
	lateDone := make(chan struct{})
	var ctxCancelled atomic.Bool
	reg.Register(customFuncAction{
		typ: "SlowBlockAction",
		fn: func(ctx context.Context, req ActionRequest) ActionResult {
			defer close(lateDone)
			<-unblock
			if ctx.Err() != nil {
				ctxCancelled.Store(true)
			}
			// 模拟迟到副作用尝试写 StateAccess 缓存
			if req.State != nil {
				req.State.SaveCache(req.Action.ID, "late-side-effect-key")
			}
			return ActionResult{Success: true, Done: true, Context: req.Context}
		},
	})

	wf := &Workflow{
		ID: 1401,
		Actions: []Action{
			{ID: "slow1", Type: "SlowBlockAction", Name: "慢动作", Timeout: 1},
		},
	}
	res := ExecuteWorkflow(context.Background(), wf, ExecuteOptions{Registry: reg, FromBegin: true})
	if res.Success || !strings.Contains(res.ErrMsg, "超时") {
		t.Fatalf("慢动作应超时失败: ok=%v err=%s", res.Success, res.ErrMsg)
	}
	close(unblock)
	select {
	case <-lateDone:
	case <-time.After(2 * time.Second):
		t.Fatal("等待迟到 goroutine 退出超时")
	}
	if !ctxCancelled.Load() {
		t.Fatal("动作超时返回前必须取消传入 handler 的 ctx")
	}
	if res.ExecutionState != nil && len(res.ExecutionState.ActionCache["slow1"]) > 0 {
		t.Fatalf("超时后的迟到写入不得污染 ActionCache: %+v", res.ExecutionState.ActionCache)
	}
}

func TestGroup3_BUG198_LargeInt64ConditionComparisonExact(t *testing.T) {
	ctx := NewActionContext()
	ctx.WorkflowContext["a"] = int64(9007199254740993)
	ctx.WorkflowContext["b"] = int64(9007199254740992)

	eq, err := EvaluateCondition("workflow_context.a == workflow_context.b", ctx)
	if err != nil || eq {
		t.Fatalf("9007199254740993 == 9007199254740992 应为 false，实际 eq=%v err=%v", eq, err)
	}
	gt, err := EvaluateCondition("workflow_context.a > workflow_context.b", ctx)
	if err != nil || !gt {
		t.Fatalf("9007199254740993 > 9007199254740992 应为 true，实际 gt=%v err=%v", gt, err)
	}
	lt, err := EvaluateCondition("workflow_context.a < workflow_context.b", ctx)
	if err != nil || lt {
		t.Fatalf("9007199254740993 < 9007199254740992 应为 false，实际 lt=%v err=%v", lt, err)
	}
	ne, err := EvaluateCondition("workflow_context.a != workflow_context.b", ctx)
	if err != nil || !ne {
		t.Fatalf("9007199254740993 != 9007199254740992 应为 true，实际 ne=%v err=%v", ne, err)
	}
}
