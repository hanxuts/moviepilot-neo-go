package main

import (
	"context"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
)

func TestResolveUserAuthReverifyIntervalAndSchedulerOverride(t *testing.T) {
	ctx := context.Background()

	// 1. 未配置环境变量 -> 返回未配置（走内置默认 24h）
	t.Setenv("USER_AUTH_REVERIFY_INTERVAL", "")
	if d, ok := resolveUserAuthReverifyInterval(ctx, nil, nil); ok || d != 0 {
		t.Fatalf("未配置时应返回 (0, false)，实际 (%v, %v)", d, ok)
	}

	// 2. 合法正数时长（如 12h）-> 按配置生效
	t.Setenv("USER_AUTH_REVERIFY_INTERVAL", "12h")
	if d, ok := resolveUserAuthReverifyInterval(ctx, nil, nil); !ok || d != 12*time.Hour {
		t.Fatalf("期望 (12h, true)，实际 (%v, %v)", d, ok)
	}

	// 3. 小于安全下限（如 10m）-> 钳位至 1h，防止高频刷认证站点
	t.Setenv("USER_AUTH_REVERIFY_INTERVAL", "10m")
	if d, ok := resolveUserAuthReverifyInterval(ctx, nil, nil); !ok || d != time.Hour {
		t.Fatalf("小于 1h 的配置应钳位为 (1h, true)，实际 (%v, %v)", d, ok)
	}

	// 4. 非法值 / 负数 / 零值 -> 安全忽略回落默认
	for _, invalid := range []string{"not-a-duration", "0s", "-2h"} {
		t.Setenv("USER_AUTH_REVERIFY_INTERVAL", invalid)
		if d, ok := resolveUserAuthReverifyInterval(ctx, nil, nil); ok || d != 0 {
			t.Fatalf("非法值 %q 应返回 (0, false)，实际 (%v, %v)", invalid, d, ok)
		}
	}

	// 5. 端到端核验 registerBuiltinSchedulerJobs 对 JobUserAuth 的默认与环境变量覆写行为
	baseNow := time.Date(2026, 12, 19, 4, 0, 0, 0, time.UTC)

	findUserAuthJob := func(sched *scheduler.Scheduler) scheduler.JobInfo {
		t.Helper()
		for _, j := range sched.List() {
			if j.ID == scheduler.JobUserAuth {
				return j
			}
		}
		t.Fatalf("未找到 %s 定时任务", scheduler.JobUserAuth)
		return scheduler.JobInfo{}
	}

	// 默认 24h + 6h InitialDelay
	t.Setenv("USER_AUTH_REVERIFY_INTERVAL", "")
	schedDefault := scheduler.New(scheduler.Options{Clock: func() time.Time { return baseNow }})
	registerBuiltinSchedulerJobs(schedDefault, nil, nil, nil, nil, nil, nil, "", nil, nil, nil, nil, nil, nil, transferJobDeps{}, nil, 0, nil, nil)
	jDef := findUserAuthJob(schedDefault)
	if jDef.Trigger != "interval(24h0m0s)" {
		t.Fatalf("默认 JobUserAuth 触发器应为 interval(24h0m0s)，实际 %q", jDef.Trigger)
	}
	if jDef.NextRunAt == nil || !jDef.NextRunAt.Equal(baseNow.Add(6*time.Hour)) {
		t.Fatalf("默认 JobUserAuth 首次触发应延迟 6h，实际 %v", jDef.NextRunAt)
	}

	// 配置 USER_AUTH_REVERIFY_INTERVAL=12h -> 12h + 6h InitialDelay
	t.Setenv("USER_AUTH_REVERIFY_INTERVAL", "12h")
	sched12h := scheduler.New(scheduler.Options{Clock: func() time.Time { return baseNow }})
	registerBuiltinSchedulerJobs(sched12h, nil, nil, nil, nil, nil, nil, "", nil, nil, nil, nil, nil, nil, transferJobDeps{}, nil, 0, nil, nil)
	j12 := findUserAuthJob(sched12h)
	if j12.Trigger != "interval(12h0m0s)" {
		t.Fatalf("配置 12h 后 JobUserAuth 触发器应为 interval(12h0m0s)，实际 %q", j12.Trigger)
	}
	if j12.NextRunAt == nil || !j12.NextRunAt.Equal(baseNow.Add(6*time.Hour)) {
		t.Fatalf("配置 12h 后首次触发应延迟 6h，实际 %v", j12.NextRunAt)
	}

	// 配置 USER_AUTH_REVERIFY_INTERVAL=5m -> 钳位 1h + 1h InitialDelay
	t.Setenv("USER_AUTH_REVERIFY_INTERVAL", "5m")
	schedMin := scheduler.New(scheduler.Options{Clock: func() time.Time { return baseNow }})
	registerBuiltinSchedulerJobs(schedMin, nil, nil, nil, nil, nil, nil, "", nil, nil, nil, nil, nil, nil, transferJobDeps{}, nil, 0, nil, nil)
	jMin := findUserAuthJob(schedMin)
	if jMin.Trigger != "interval(1h0m0s)" {
		t.Fatalf("配置 5m 应钳位为 interval(1h0m0s)，实际 %q", jMin.Trigger)
	}
	if jMin.NextRunAt == nil || !jMin.NextRunAt.Equal(baseNow.Add(time.Hour)) {
		t.Fatalf("钳位 1h 后首次触发应不超过 1h，实际 %v", jMin.NextRunAt)
	}
}
