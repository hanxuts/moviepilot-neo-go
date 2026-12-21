package chain

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type gatedLibraryChecker struct {
	mu      sync.Mutex
	started map[int64]chan struct{}
	release map[int64]chan struct{}
}

func (g *gatedLibraryChecker) CheckLibraryPresence(ctx context.Context, sub *SubscribeRecord) (LibraryPresence, error) {
	g.mu.Lock()
	st := g.started[sub.ID]
	rel := g.release[sub.ID]
	g.mu.Unlock()
	if st != nil {
		select {
		case st <- struct{}{}:
		default:
		}
	}
	if rel != nil {
		select {
		case <-rel:
		case <-ctx.Done():
			return LibraryPresence{}, ctx.Err()
		}
	}
	return LibraryPresence{}, nil
}

func TestSubscribeChain_AsyncManualQueueIsolationIdempotencyAndForceUpgrade(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(t.TempDir(), "sub_async.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	repo := NewDBSubscribeRepository(database)
	subA, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:            "ShowA",
		Year:            "2024",
		Type:            domain.MediaTypeTV,
		TMDBID:          90001,
		Season:          1,
		TotalEpisode:    10,
		LackEpisode:     10,
		MissingEpisodes: map[string][]int{"1": {1, 2}},
		State:           SubscribeStateRunning,
	})
	if err != nil {
		t.Fatalf("创建订阅 A 失败: %v", err)
	}
	subB, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:            "ShowB",
		Year:            "2024",
		Type:            domain.MediaTypeTV,
		TMDBID:          90002,
		Season:          1,
		TotalEpisode:    10,
		LackEpisode:     10,
		MissingEpisodes: map[string][]int{"1": {1, 2}},
		State:           SubscribeStatePaused, // 验证 force / manual 均可搜索暂停态订阅
	})
	if err != nil {
		t.Fatalf("创建订阅 B 失败: %v", err)
	}

	gate := &gatedLibraryChecker{
		started: map[int64]chan struct{}{
			subA: make(chan struct{}, 2),
			subB: make(chan struct{}, 2),
		},
		release: map[int64]chan struct{}{
			subA: make(chan struct{}),
			subB: make(chan struct{}),
		},
	}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:           repo,
		LibraryChecker: gate,
	})
	// 仅启动 1 个 worker 确定性验证 queued -> force 升级 -> running -> idle 完整状态机
	sc.StartManualSearchWorkers(ctx, 1)
	defer sc.Close()

	var (
		doneMu  sync.Mutex
		doneMap = make(map[int64]string)
		doneAll = make(chan int64, 4)
	)
	onDone := func(id int64, round *DecisionRoundSummary, rerr error) {
		if rerr != nil {
			t.Errorf("订阅 %d 异步搜索失败: %v", id, rerr)
		}
		doneMu.Lock()
		if round != nil {
			doneMap[id] = round.Trigger
		}
		doneMu.Unlock()
		doneAll <- id
	}

	// 1. 先入队 A 并等待其进入运行中
	resA1, err := sc.EnqueueSubscribeSearch(subA, "manual", onDone)
	if err != nil || resA1.Status != SubscribeSearchStatusQueued {
		t.Fatalf("首次入队 A 期望 queued，实际 res=%+v err=%v", resA1, err)
	}
	select {
	case <-gate.started[subA]:
	case <-time.After(3 * time.Second):
		t.Fatal("等待订阅 A 进入运行超时")
	}

	// 2. A 运行中重复点 A（哪怕以 force 触发）：应幂等返回 already_running 并回显实际运行触发器 manual
	resA2, err := sc.EnqueueSubscribeSearch(subA, "force", onDone)
	if err != nil || resA2.Status != "already_running" || resA2.Trigger != "manual" {
		t.Fatalf("运行中重复入队 A 期望 already_running+manual，实际 res=%+v err=%v", resA2, err)
	}

	// 3. 接着入队 B（因 worker=1 正在跑 A，B 处于 queued）
	resB1, err := sc.EnqueueSubscribeSearch(subB, "manual", onDone)
	if err != nil || resB1.Status != SubscribeSearchStatusQueued {
		t.Fatalf("入队 B 期望 queued，实际 res=%+v err=%v", resB1, err)
	}

	// 校验内存态同时精准暴露 A=running、B=queued（互不覆盖）
	statuses := sc.ActiveSearchStatuses()
	if statuses[subA] != SubscribeSearchStatusRunning || statuses[subB] != SubscribeSearchStatusQueued {
		t.Fatalf("活跃搜索状态不符: %+v", statuses)
	}

	// 4. B 排队中再次以 manual 入队 -> already_queued(upgraded=false)；以 force 入队 -> 升级触发器为 force(upgraded=true)；再以 manual 命中已升级项 -> upgraded=false
	resB2, err := sc.EnqueueSubscribeSearch(subB, "manual", onDone)
	if err != nil || resB2.Status != "already_queued" || resB2.Trigger != "manual" || resB2.Upgraded {
		t.Fatalf("排队中重复 manual 入队 B 不符: res=%+v err=%v", resB2, err)
	}
	resB3, err := sc.EnqueueSubscribeSearch(subB, "force", onDone)
	if err != nil || resB3.Status != "already_queued" || resB3.Trigger != "force" || !resB3.Upgraded {
		t.Fatalf("排队中升级 force 入队 B 不符: res=%+v err=%v", resB3, err)
	}
	resB4, err := sc.EnqueueSubscribeSearch(subB, "manual", onDone)
	if err != nil || resB4.Status != "already_queued" || resB4.Trigger != "force" || resB4.Upgraded {
		t.Fatalf("已升级项再次 manual 命中不应误报 upgraded=true: res=%+v err=%v", resB4, err)
	}

	// 5. 放行 A，A 完成后 B 自动接管运行（带升级后的 force 触发器）
	close(gate.release[subA])
	select {
	case id := <-doneAll:
		if id != subA {
			t.Fatalf("期望先完成 A(%d)，实际先完成 %d", subA, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("等待 A 完成超时")
	}

	select {
	case <-gate.started[subB]:
	case <-time.After(3 * time.Second):
		t.Fatal("等待 B 启动超时")
	}
	if st := sc.ActiveSearchStatuses()[subB]; st != SubscribeSearchStatusRunning {
		t.Fatalf("B 应已切换为 running，实际=%q", st)
	}

	close(gate.release[subB])
	select {
	case id := <-doneAll:
		if id != subB {
			t.Fatalf("期望完成 B(%d)，实际完成 %d", subB, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("等待 B 完成超时")
	}

	// 6. 两者均独立持久化各自决策追踪卡且触发器准确（A=manual, B=force），活跃状态归空
	deadline := time.Now().Add(2 * time.Second)
	for len(sc.ActiveSearchStatuses()) > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if st := sc.ActiveSearchStatuses(); len(st) != 0 {
		t.Fatalf("全部完成后活跃搜索状态应为空，实际=%+v", st)
	}
	doneMu.Lock()
	gotA, gotB := doneMap[subA], doneMap[subB]
	doneMu.Unlock()
	if gotA != "manual" || gotB != "force" {
		t.Fatalf("期望触发器 A=manual B=force，实际 A=%q B=%q", gotA, gotB)
	}

	savedA, _ := repo.GetSubscribe(ctx, subA)
	savedB, _ := repo.GetSubscribe(ctx, subB)
	if savedA == nil || savedA.DecisionSummary == nil || len(savedA.DecisionSummary.Rounds) == 0 {
		t.Fatalf("订阅 A 应持久化决策追踪卡: %+v", savedA)
	}
	if savedB == nil || savedB.DecisionSummary == nil || len(savedB.DecisionSummary.Rounds) == 0 {
		t.Fatalf("订阅 B 应持久化决策追踪卡: %+v", savedB)
	}
}

func TestSubscribeChain_ManualQueueCapacityAndCloseContextBounds(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(t.TempDir(), "sub_cap.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	repo := NewDBSubscribeRepository(database)
	subBlock, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:         "BlockShow",
		Type:         domain.MediaTypeTV,
		TMDBID:       91001,
		Season:       1,
		TotalEpisode: 4,
		LackEpisode:  4,
		State:        SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	gate := &gatedLibraryChecker{
		started: map[int64]chan struct{}{subBlock: started},
		release: map[int64]chan struct{}{subBlock: release},
	}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:           repo,
		LibraryChecker: gate,
	})
	sc.StartManualSearchWorkers(ctx, 1)

	// 1. 占用唯一 worker
	if _, err := sc.EnqueueSubscribeSearch(subBlock, "manual", nil); err != nil {
		t.Fatalf("入队阻塞任务失败: %v", err)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("等待阻塞任务启动超时")
	}

	// 2. 填满队列上限 MaxManualSearchQueue，再入队第 MaxManualSearchQueue+1 条应被明确拒绝
	for i := 0; i < MaxManualSearchQueue; i++ {
		if _, err := sc.EnqueueSubscribeSearch(int64(10000+i), "manual", nil); err != nil {
			t.Fatalf("入队第 %d 条不应失败: %v", i+1, err)
		}
	}
	if _, err := sc.EnqueueSubscribeSearch(int64(999999), "manual", nil); err == nil {
		t.Fatal("超出 MaxManualSearchQueue 上限应返回队列已满错误")
	}

	// 3. CloseContext 在 worker 响应 cancel 后快速完成退出，且关闭后拒绝新入队
	closeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := sc.CloseContext(closeCtx); err != nil {
		t.Fatalf("CloseContext 应在取消后快速退出，实际 err=%v", err)
	}
	if _, err := sc.EnqueueSubscribeSearch(subBlock, "manual", nil); err == nil {
		t.Fatal("队列关闭后再次入队应返回错误")
	}
	close(release)
}
