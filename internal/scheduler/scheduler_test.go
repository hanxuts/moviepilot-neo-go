package scheduler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func TestCronParsingAndNext(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	base := time.Date(2026, 5, 10, 14, 23, 45, 0, loc) // 2026-05-10 是周日

	cases := []struct {
		expr string
		want time.Time
	}{
		{"*/15 * * * *", time.Date(2026, 5, 10, 14, 30, 0, 0, loc)},
		{"30 3 * * *", time.Date(2026, 5, 11, 3, 30, 0, 0, loc)},
		{"0 9-17/2 * * 1-5", time.Date(2026, 5, 11, 9, 0, 0, 0, loc)}, // 周一 09:00
		{"5,25,45 14 * * *", time.Date(2026, 5, 10, 14, 25, 0, 0, loc)},
		{"0 0 1 JAN,JUN *", time.Date(2026, 6, 1, 0, 0, 0, 0, loc)},
		{"0 12 * * 7", time.Date(2026, 5, 17, 12, 0, 0, 0, loc)}, // 7 等价周日
		{"@daily", time.Date(2026, 5, 11, 0, 0, 0, 0, loc)},
		{"@hourly", time.Date(2026, 5, 10, 15, 0, 0, 0, loc)},
	}

	for _, tc := range cases {
		trig, err := ParseCron(tc.expr, loc)
		if err != nil {
			t.Fatalf("解析 Cron %q 失败: %v", tc.expr, err)
		}
		got := trig.Next(base)
		if !got.Equal(tc.want) {
			t.Errorf("Cron %q: 期望 %s, 实际 %s", tc.expr, tc.want, got)
		}
	}

	// 验证非法 Cron 被明确拒绝
	invalid := []string{
		"",
		"* * *",
		"60 * * * *",
		"0 24 * * *",
		"0 0 30 2 *", // 2月30日不可达
		"*/0 * * * *",
		"10-5 * * * *",
	}
	for _, expr := range invalid {
		if _, err := ParseCron(expr, loc); err == nil {
			t.Errorf("非法 Cron %q 应报错，但解析成功", expr)
		}
	}
}

func TestBuiltinCoreJobsRegistration(t *testing.T) {
	specs := BuiltinJobSpecs()
	if len(specs) != 12 {
		t.Fatalf("应预置 12 项内置核心任务，实际 %d", len(specs))
	}
	expectedIDs := []string{
		JobCookieCloud,
		JobNewSubscribeSearch,
		JobSubscribeTMDB,
		JobWordsSync,
		JobSubscribeSearch,
		JobSubscribeRefresh,
		JobTransfer,
		JobDirectoryMonitor,
		JobDataCleanup,
		JobUserAuth,
		JobSiteDataRefresh,
		JobSiteMessageCheck,
	}

	sched := New(Options{})
	handlers := make(map[string]JobFunc, len(expectedIDs))
	for _, id := range expectedIDs {
		handlers[id] = func(context.Context, ProgressReporter) error { return nil }
	}
	if err := sched.RegisterBuiltins(handlers, nil); err != nil {
		t.Fatalf("批量注册 12 项内置任务失败: %v", err)
	}
	list := sched.List()
	if len(list) != 12 {
		t.Fatalf("已注册任务数应为 12，实际 %d", len(list))
	}
}

func TestBuiltinJobUserAuthDefaultIntervalAndDelay(t *testing.T) {
	var found *BuiltinJobSpec
	for _, spec := range BuiltinJobSpecs() {
		if spec.ID == JobUserAuth {
			cp := spec
			found = &cp
			break
		}
	}
	if found == nil {
		t.Fatalf("BuiltinJobSpecs 缺少 %s", JobUserAuth)
	}
	if found.DefaultInterval != 24*time.Hour {
		t.Fatalf("JobUserAuth DefaultInterval 应为 24h，实际 %v", found.DefaultInterval)
	}
	if found.InitialDelay != 6*time.Hour {
		t.Fatalf("JobUserAuth InitialDelay 应为 6h，实际 %v", found.InitialDelay)
	}
	if found.LogScope != domain.ScopeSystem {
		t.Fatalf("JobUserAuth LogScope 应为 %q，实际 %q", domain.ScopeSystem, found.LogScope)
	}

	baseNow := time.Date(2026, 12, 19, 4, 0, 0, 0, time.UTC)
	sched := New(Options{Clock: func() time.Time { return baseNow }})
	err := sched.RegisterBuiltins(map[string]JobFunc{
		JobUserAuth: func(context.Context, ProgressReporter) error { return nil },
	}, nil)
	if err != nil {
		t.Fatalf("注册 JobUserAuth 失败: %v", err)
	}
	list := sched.List()
	if len(list) != 1 || list[0].ID != JobUserAuth {
		t.Fatalf("期望注册 1 项 JobUserAuth，实际: %+v", list)
	}
	if list[0].Trigger != "interval(24h0m0s)" {
		t.Fatalf("期望触发器为 interval(24h0m0s)，实际 %q", list[0].Trigger)
	}
	if list[0].NextRunAt == nil || !list[0].NextRunAt.Equal(baseNow.Add(6*time.Hour)) {
		t.Fatalf("首次触发时间应遵循 6h InitialDelay（%v），实际 %v", baseNow.Add(6*time.Hour), list[0].NextRunAt)
	}
}

func TestSchedulerReentryLockAndSkippedHistory(t *testing.T) {
	sched := New(Options{})
	startedCh := make(chan struct{})
	releaseCh := make(chan struct{})
	var runs atomic.Int32

	err := sched.Register(JobConfig{
		ID:   "slow_job",
		Name: "耗时任务",
		Fn: func(_ context.Context, report ProgressReporter) error {
			runs.Add(1)
			report(50, "处理中", nil)
			close(startedCh)
			<-releaseCh
			return nil
		},
	})
	if err != nil {
		t.Fatalf("注册任务失败: %v", err)
	}

	var wg sync.WaitGroup
	var res1, res2 RunResult
	wg.Add(1)
	go func() {
		defer wg.Done()
		res1 = sched.RunNow(context.Background(), "slow_job")
	}()

	<-startedCh
	// 在第一个任务仍在运行时再次触发，必须立即 skipped 且不重叠
	res2 = sched.RunNow(context.Background(), "slow_job")
	close(releaseCh)
	wg.Wait()

	if res1.Status != StatusSuccess {
		t.Fatalf("首个任务应成功: %+v", res1)
	}
	if res2.Status != StatusSkipped || !errors.Is(res2.Err, ErrJobSkipped) {
		t.Fatalf("重叠触发应返回 skipped: %+v", res2)
	}
	if runs.Load() != 1 {
		t.Fatalf("防重入锁失效，实际并发执行了 %d 次", runs.Load())
	}

	hist, err := sched.JobHistory(context.Background(), "slow_job", 20)
	if err != nil {
		t.Fatalf("查询历史失败: %v", err)
	}
	if len(hist) != 2 {
		t.Fatalf("期望记录 2 条历史 (1 skipped + 1 success)，实际 %d: %+v", len(hist), hist)
	}
	hasSkipped, hasSuccess := false, false
	for _, h := range hist {
		if h.Status == StatusSkipped {
			hasSkipped = true
		}
		if h.Status == StatusSuccess {
			hasSuccess = true
		}
	}
	if !hasSkipped || !hasSuccess {
		t.Fatalf("历史记录缺少 skipped 或 success: %+v", hist)
	}
}

func TestSchedulerRolling20HistoryAndWorkflowHotReload(t *testing.T) {
	sched := New(Options{KeepPerJob: 20})
	var counter atomic.Int32
	if err := sched.UpsertWorkflowJob(7, "每日追新", "*/5 * * * *", func(_ context.Context, _ ProgressReporter) error {
		n := counter.Add(1)
		if n%5 == 0 {
			return errors.New("模拟失败")
		}
		return nil
	}); err != nil {
		t.Fatalf("注册工作流定时任务失败: %v", err)
	}

	jobID := WorkflowJobID(7)
	for i := 0; i < 25; i++ {
		_ = sched.RunNow(context.Background(), jobID)
	}

	hist, err := sched.JobHistory(context.Background(), jobID, 50)
	if err != nil {
		t.Fatalf("读取历史失败: %v", err)
	}
	if len(hist) != 20 {
		t.Fatalf("每个 job_id 应严格滚动保留最新 20 条历史，实际 %d", len(hist))
	}
	failedOnly, err := sched.History(context.Background(), 50, true)
	if err != nil {
		t.Fatalf("查询失败历史失败: %v", err)
	}
	if len(failedOnly) == 0 {
		t.Fatalf("期望存在失败历史记录")
	}
	for _, rec := range failedOnly {
		if rec.Status != StatusFailed {
			t.Fatalf("failedOnly 返回了非失败记录: %+v", rec)
		}
	}

	// 热更新 Cron 表达式与移除
	if err := sched.UpsertWorkflowJob(7, "每日追新v2", "0 4 * * *", func(context.Context, ProgressReporter) error { return nil }); err != nil {
		t.Fatalf("热更新工作流定时任务失败: %v", err)
	}
	if !sched.RemoveWorkflowJob(7) {
		t.Fatalf("移除工作流定时任务失败")
	}
	res := sched.RunNow(context.Background(), jobID)
	if !errors.Is(res.Err, ErrJobNotFound) {
		t.Fatalf("移除后应返回 ErrJobNotFound, 实际 %+v", res)
	}
}

func TestSchedulerPeriodicLoopAndGracefulShutdown(t *testing.T) {
	sched := New(Options{})
	var ticks atomic.Int32
	inFlightStarted := make(chan struct{})
	inFlightFinished := atomic.Bool{}

	trig, err := NewIntervalTrigger(25*time.Millisecond, 0)
	if err != nil {
		t.Fatalf("构建 interval trigger 失败: %v", err)
	}
	if err := sched.Register(JobConfig{
		ID:      "periodic",
		Name:    "高频测试任务",
		Trigger: trig,
		Fn: func(ctx context.Context, _ ProgressReporter) error {
			n := ticks.Add(1)
			if n == 1 {
				close(inFlightStarted)
				select {
				case <-ctx.Done():
					time.Sleep(40 * time.Millisecond)
				case <-time.After(150 * time.Millisecond):
				}
				inFlightFinished.Store(true)
			}
			return nil
		},
	}); err != nil {
		t.Fatalf("注册任务失败: %v", err)
	}

	if err := sched.Start(); err != nil {
		t.Fatalf("启动调度器失败: %v", err)
	}

	select {
	case <-inFlightStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("定时任务未按预期触发")
	}

	// 执行 6 步优雅停机步骤 2：等待在途任务退出，且之后不再接受新触发
	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := sched.Stop(stopCtx); err != nil {
		t.Fatalf("优雅停机失败: %v", err)
	}
	if !inFlightFinished.Load() {
		t.Fatalf("Stop 返回前未等待在途任务完成退出")
	}

	afterStopTicks := ticks.Load()
	time.Sleep(60 * time.Millisecond)
	if ticks.Load() != afterStopTicks {
		t.Fatalf("停机后不应再有新任务触发: before=%d after=%d", afterStopTicks, ticks.Load())
	}
	if res := sched.RunNow(context.Background(), "periodic"); !errors.Is(res.Err, ErrSchedulerStopped) {
		t.Fatalf("停机后 RunNow 应返回 ErrSchedulerStopped, 实际 %+v", res)
	}
	if hook := sched.ShutdownHook(); hook.Name != "scheduler" || hook.Fn == nil {
		t.Fatalf("ShutdownHook 无效: %+v", hook)
	}
}

func TestSchedulerIdleNoiseSuppressionAndRichSummary(t *testing.T) {
	logMgr, err := logging.NewManager(logging.Config{
		LogDir:       t.TempDir(),
		DefaultLevel: "INFO",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())

	sched := New(Options{Logger: logMgr.Logger})
	idleDone := make(chan struct{}, 4)
	activeDone := make(chan struct{}, 4)

	idleTrig, _ := NewIntervalTrigger(20*time.Millisecond, 0)
	if err := sched.Register(JobConfig{
		ID:       "idle_transfer",
		Name:     "下载文件整理",
		LogScope: domain.ScopeTransfer,
		Trigger:  idleTrig,
		Fn: func(ctx context.Context, _ ProgressReporter) error {
			SetJobOutcome(ctx, JobOutcome{
				Changed: false,
				Summary: "扫描 0 个待整理种子",
				Metrics: map[string]any{"scanned": 0, "transferred": 0},
			})
			select {
			case idleDone <- struct{}{}:
			default:
			}
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	var activeRan atomic.Bool
	activeTrig, _ := NewIntervalTrigger(20*time.Millisecond, 0)
	if err := sched.Register(JobConfig{
		ID:       "active_transfer",
		Name:     "下载文件整理",
		LogScope: domain.ScopeTransfer,
		Trigger:  activeTrig,
		Fn: func(ctx context.Context, _ ProgressReporter) error {
			if activeRan.Swap(true) {
				// 后续周期空转
				return nil
			}
			SetJobOutcome(ctx, JobOutcome{
				Changed: true,
				Summary: "入库 2 个文件",
				Metrics: map[string]any{"count": 2, "succeeded": 2},
			})
			select {
			case activeDone <- struct{}{}:
			default:
			}
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := sched.Register(JobConfig{
		ID:       "manual_only",
		Name:     "手动同步站点",
		LogScope: domain.ScopeSearch,
		Fn: func(ctx context.Context, _ ProgressReporter) error {
			SetJobOutcome(ctx, JobOutcome{
				Changed: false,
				Summary: "3 个站点均正常无需更新",
				Metrics: map[string]any{"checked": 3},
			})
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := sched.Register(JobConfig{
		ID:       "failing_job",
		Name:     "异常巡检任务",
		LogScope: domain.ScopeWorkflow,
		Fn: func(_ context.Context, _ ProgressReporter) error {
			return errors.New("上游超时")
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := sched.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-idleDone:
	case <-time.After(2 * time.Second):
		t.Fatal("空转定时任务未触发")
	}
	select {
	case <-activeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("有效产出定时任务未触发")
	}
	// 再等 2 个周期确认重复空转完全静默
	time.Sleep(60 * time.Millisecond)
	_ = sched.Stop(context.Background())

	// 校验 transfer 板块与 all 板块：仅应有 1 条有效产出的 INFO，绝无空转与「开始执行」废话！
	allRes, err := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeAll, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(allRes.Items) != 1 {
		t.Fatalf("默认 INFO 级别下空转定时任务应完全静默，all 仅应有 1 条有效产出汇总，实际=%d: %+v", len(allRes.Items), allRes.Items)
	}
	rec := allRes.Items[0]
	if !strings.Contains(rec.Message, "定时巡检[下载文件整理]完成：入库 2 个文件") {
		t.Fatalf("有效产出汇总文案不符预期: %q", rec.Message)
	}
	if rec.TraceID == "" {
		t.Fatalf("定时任务应自动注入 trace_id 贯通全链路")
	}

	// 新调度器测试手动触发与失败任务
	sched2 := New(Options{Logger: logMgr.Logger})
	_ = sched2.Register(JobConfig{
		ID:       "manual_only",
		Name:     "手动同步站点",
		LogScope: domain.ScopeSearch,
		Fn: func(ctx context.Context, _ ProgressReporter) error {
			SetJobOutcome(ctx, JobOutcome{
				Changed: false,
				Summary: "3 个站点均正常无需更新",
				Metrics: map[string]any{"checked": 3},
			})
			return nil
		},
	})
	_ = sched2.Register(JobConfig{
		ID:       "failing_job",
		Name:     "异常巡检任务",
		LogScope: domain.ScopeWorkflow,
		Fn: func(_ context.Context, _ ProgressReporter) error {
			return errors.New("上游超时")
		},
	})

	_ = sched2.RunNow(context.Background(), "manual_only")
	_ = sched2.RunNow(context.Background(), "failing_job")

	searchRes, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSearch, Limit: 10})
	var hasManualStart, hasManualDone bool
	for _, it := range searchRes.Items {
		if it.Level == "INFO" && strings.Contains(it.Message, "开始执行手动任务[手动同步站点]") {
			hasManualStart = true
		}
		if it.Level == "INFO" && strings.Contains(it.Message, "手动任务[手动同步站点]完成：3 个站点均正常无需更新") {
			hasManualDone = true
		}
	}
	if len(searchRes.Items) != 2 || !hasManualStart || !hasManualDone {
		t.Fatalf("手动触发任务即便是无变更也应输出开始+完成 2 条 INFO，实际=%+v", searchRes.Items)
	}
	c115Res, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeWorkflow, Limit: 10})
	var hasFailStart, hasFailErr bool
	for _, it := range c115Res.Items {
		if it.Level == "INFO" && strings.Contains(it.Message, "开始执行手动任务[异常巡检任务]") {
			hasFailStart = true
		}
		if it.Level == "ERROR" && strings.Contains(it.Message, "定时任务[异常巡检任务]执行失败：上游超时") {
			hasFailErr = true
		}
	}
	if len(c115Res.Items) != 2 || !hasFailStart || !hasFailErr {
		t.Fatalf("手动触发失败任务应输出开始 INFO 与失败 ERROR，实际=%+v", c115Res.Items)
	}

	// 验证手动重叠触发输出 WARN
	blockStart := make(chan struct{})
	blockRelease := make(chan struct{})
	_ = sched2.Register(JobConfig{
		ID:       "overlap_manual",
		Name:     "重叠手动任务",
		LogScope: domain.ScopeSystem,
		Fn: func(_ context.Context, _ ProgressReporter) error {
			close(blockStart)
			<-blockRelease
			return nil
		},
	})
	var overlapWG sync.WaitGroup
	overlapWG.Add(1)
	go func() {
		defer overlapWG.Done()
		_ = sched2.RunNow(context.Background(), "overlap_manual")
	}()
	<-blockStart
	skipRes := sched2.RunNow(context.Background(), "overlap_manual")
	close(blockRelease)
	overlapWG.Wait()
	if skipRes.Status != StatusSkipped {
		t.Fatalf("重叠手动触发应返回 skipped，实际=%+v", skipRes)
	}
	sysRes, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSystem, Limit: 10})
	hasOverlapWarn := false
	for _, it := range sysRes.Items {
		if it.Level == "WARN" && strings.Contains(it.Message, "手动任务[重叠手动任务]跳过：上一轮仍在运行") {
			hasOverlapWarn = true
		}
	}
	if !hasOverlapWarn {
		t.Fatalf("手动任务重叠跳过应输出 WARN，实际=%+v", sysRes.Items)
	}

	// 开启 transfer 板块临时 DEBUG 后，验证空转定时任务可见于 transfer 板块且不进 all
	if _, err := logMgr.SetScopeLevel(domain.ScopeTransfer, "DEBUG", time.Minute); err != nil {
		t.Fatal(err)
	}
	sched3 := New(Options{Logger: logMgr.Logger})
	done3 := make(chan struct{}, 1)
	trig3, _ := NewIntervalTrigger(10*time.Millisecond, 0)
	_ = sched3.Register(JobConfig{
		ID:       "dbg_idle",
		Name:     "调试空转",
		LogScope: domain.ScopeTransfer,
		Trigger:  trig3,
		Fn: func(_ context.Context, _ ProgressReporter) error {
			select {
			case done3 <- struct{}{}:
			default:
			}
			return nil
		},
	})
	_ = sched3.Start()
	<-done3
	_ = sched3.Stop(context.Background())

	tfDbg, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeTransfer, Level: "DEBUG", Limit: 50})
	foundIdleDbg := false
	for _, it := range tfDbg.Items {
		if it.Level == "DEBUG" && strings.Contains(it.Message, "定时巡检[调试空转]空转跳过") {
			foundIdleDbg = true
		}
	}
	if !foundIdleDbg {
		t.Fatalf("开启临时 DEBUG 后应能在目标板块观测空转巡检记录")
	}
	allAfterDbg, _ := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeAll, Level: "DEBUG", Limit: 50})
	for _, it := range allAfterDbg.Items {
		if it.Level == "DEBUG" || strings.Contains(it.Message, "调试空转") {
			t.Fatalf("空转 DEBUG 日志绝不可镜像进全局摘要 all: %+v", it)
		}
	}
}

func TestSchedulerCoalesceTriggersForTransferJob(t *testing.T) {
	// 1. 验证事件驱动型整理任务（JobTransfer / JobDirectoryMonitor / JobCloud115OfflineSync）默认开启 CoalesceTriggers，其他任务默认关闭
	var transferSpecFound bool
	for _, spec := range BuiltinJobSpecs() {
		if spec.ID == JobTransfer || spec.ID == JobDirectoryMonitor {
			if spec.ID == JobTransfer {
				transferSpecFound = true
			}
			if !spec.CoalesceTriggers {
				t.Fatalf("内置 %s 应默认开启 CoalesceTriggers", spec.ID)
			}
		} else if spec.CoalesceTriggers {
			t.Fatalf("非事件驱动内置任务 %s 不应开启 CoalesceTriggers", spec.ID)
		}
	}
	if !transferSpecFound {
		t.Fatalf("BuiltinJobSpecs 缺少 JobTransfer")
	}

	// 2. 验证运行期间多次并发 TriggerAsync 自动合并为 1 次补跑，且全程无重叠执行
	sched := New(Options{})
	var (
		runCount     atomic.Int32
		activeCount  atomic.Int32
		maxOverlap   atomic.Int32
		firstStarted = make(chan struct{})
		releaseFirst = make(chan struct{})
		secondDone   = make(chan struct{})
	)
	if err := sched.Register(JobConfig{
		ID:               JobTransfer,
		Name:             "下载文件整理",
		LogScope:         domain.ScopeTransfer,
		CoalesceTriggers: true,
		Fn: func(_ context.Context, _ ProgressReporter) error {
			cur := activeCount.Add(1)
			defer activeCount.Add(-1)
			for {
				prev := maxOverlap.Load()
				if cur <= prev || maxOverlap.CompareAndSwap(prev, cur) {
					break
				}
			}
			n := runCount.Add(1)
			if n == 1 {
				close(firstStarted)
				<-releaseFirst
			} else if n == 2 {
				close(secondDone)
			}
			return nil
		},
	}); err != nil {
		t.Fatalf("注册 JobTransfer 失败: %v", err)
	}

	if err := sched.TriggerAsync(JobTransfer); err != nil {
		t.Fatalf("首次 TriggerAsync 失败: %v", err)
	}
	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("首轮整理未启动")
	}

	// 窗口内连续撞锁触发 5 次（模拟多个种子同时下载完成回调 /api/v1/transfer/now）
	for i := 0; i < 5; i++ {
		if err := sched.TriggerAsync(JobTransfer); err != nil {
			t.Fatalf("并发 TriggerAsync[%d] 失败: %v", i, err)
		}
	}
	// 同步 RunNow 撞锁也应立即返回 StatusSkipped 并合并进待补跑标记
	if skipRes := sched.RunNow(context.Background(), JobTransfer); skipRes.Status != StatusSkipped {
		t.Fatalf("运行中同步 RunNow 应返回 skipped, 实际=%+v", skipRes)
	}

	// 放行首轮 -> 应自动且仅补跑 1 轮
	close(releaseFirst)
	select {
	case <-secondDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("首轮结束后未自动触发合并补跑，runCount=%d", runCount.Load())
	}

	// 停机等待全部在途 goroutine 收敛后校验最终执行次数与并发度
	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := sched.Stop(stopCtx); err != nil {
		t.Fatalf("Stop 失败: %v", err)
	}
	if got := runCount.Load(); got != 2 {
		t.Fatalf("窗口内多次并发触发应严格合并为 1 次补跑（共 2 轮），实际=%d", got)
	}
	if got := maxOverlap.Load(); got != 1 {
		t.Fatalf("严禁重叠并发执行，maxOverlap=%d", got)
	}

	// 3. 验证优雅停机时即使存在 rerunPending 也绝不启动新补跑
	schedStop := New(Options{})
	var stopRuns atomic.Int32
	startedStop := make(chan struct{})
	releaseStop := make(chan struct{})
	if err := schedStop.Register(JobConfig{
		ID:               JobTransfer,
		Name:             "下载文件整理",
		CoalesceTriggers: true,
		Fn: func(_ context.Context, _ ProgressReporter) error {
			n := stopRuns.Add(1)
			if n == 1 {
				close(startedStop)
				<-releaseStop
			}
			return nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := schedStop.TriggerAsync(JobTransfer); err != nil {
		t.Fatal(err)
	}
	<-startedStop
	if res := schedStop.RunNow(context.Background(), JobTransfer); res.Status != StatusSkipped {
		t.Fatalf("预期 skipped，实际=%+v", res)
	}
	stopDone := make(chan error, 1)
	go func() {
		stopDone <- schedStop.Stop(context.Background())
	}()
	// 等待 Stop 设置 stopping 标志后再放行首轮
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		schedStop.mu.RLock()
		isStopping := schedStop.stopping
		schedStop.mu.RUnlock()
		if isStopping {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(releaseStop)
	if err := <-stopDone; err != nil {
		t.Fatalf("优雅停机失败: %v", err)
	}
	if got := stopRuns.Load(); got != 1 {
		t.Fatalf("停机期间不应再启动待补跑任务，实际执行次数=%d", got)
	}
}
