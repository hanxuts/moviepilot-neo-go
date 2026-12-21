package mediaserver

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// ctxCheckingConfirmStore 在 UpdateStatus 收到已取消上下文时严格返回 ctx.Err()，
// 用于 100% 复现并回归验证 Issue #167 回滚必须使用独立上下文。
type ctxCheckingConfirmStore struct {
	*MemoryDeleteConfirmStore
}

func (s *ctxCheckingConfirmStore) UpdateStatus(ctx context.Context, id int64, status, tgMsgID string) error {
	if ctx == nil {
		return errors.New("nil context")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.MemoryDeleteConfirmStore.UpdateStatus(ctx, id, status, tgMsgID)
}

func (s *ctxCheckingConfirmStore) ClaimPending(ctx context.Context, id int64, toStatus string) (*DeleteConfirmRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return s.MemoryDeleteConfirmStore.ClaimPending(ctx, id, toStatus)
}

type issue167NotifyRecorder struct {
	mu   sync.Mutex
	msgs []domain.NotificationMessage
}

func (n *issue167NotifyRecorder) Send(ctx context.Context, msg domain.NotificationMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	n.mu.Lock()
	n.msgs = append(n.msgs, msg)
	n.mu.Unlock()
	return fmt.Sprintf("msg-%d", len(n.msgs)), nil
}

func (n *issue167NotifyRecorder) Edit(_ context.Context, _ domain.NotificationMessage) error {
	return nil
}

func (n *issue167NotifyRecorder) count() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.msgs)
}

// TestIssue167_AutoDeleteSurvivesRequestCancelAndCompletesAllEpisodes 验证 Issue #167：
// 当 Emby Webhook HTTP 请求上下文提前取消（模拟 Emby 20s 断连）时，
// 自动同步删除在独立受控后台上下文中完整删完 20 集并最终落盘 executed，绝不被请求取消掐断。
func TestIssue167_AutoDeleteSurvivesRequestCancelAndCompletesAllEpisodes(t *testing.T) {
	store := &ctxCheckingConfirmStore{MemoryDeleteConfirmStore: NewMemoryDeleteConfirmStore()}
	notifier := &issue167NotifyRecorder{}

	const totalEpisodes = 20
	var deletedEpisodes atomic.Int32
	execStarted := make(chan struct{}, 1)

	proc := &WebhookProcessor{
		ConfirmStore:        store,
		Notifier:            notifier,
		AsyncAutoDelete:     true,
		AsyncAutoDeleteWait: 40 * time.Millisecond,
		ExecTimeout:         5 * time.Second,
		StatusUpdateTimeout: 3 * time.Second,
		OnExecuteDelete: func(execCtx context.Context, _ *DeleteConfirmRecord, deleteCloud bool) error {
			if !deleteCloud {
				return errors.New("auto_both 必须传入 deleteCloud=true")
			}
			select {
			case execStarted <- struct{}{}:
			default:
			}
			for i := 0; i < totalEpisodes; i++ {
				if err := execCtx.Err(); err != nil {
					return err
				}
				time.Sleep(5 * time.Millisecond)
				deletedEpisodes.Add(1)
			}
			return nil
		},
	}
	proc.SetSyncDeletePolicy(SyncDeletePolicy{
		Enabled:        true,
		Mode:           SyncDeleteModeAutoBoth,
		NotifyTelegram: true,
	})

	reqCtx, reqCancel := context.WithCancel(context.Background())
	go func() {
		<-execStarted
		// 模拟客户端在删除刚开始后立刻断开连接取消 HTTP 请求 ctx
		reqCancel()
	}()

	rec, err := proc.HandleWebhook(reqCtx, &WebhookEvent{
		ServerName: "Emby-Main",
		Event:      "media_del",
		ItemID:     "season-167",
		ItemName:   "Synthetic Season Show S01",
		ItemType:   "Season",
		ItemPath:   "/strm/TV/Synthetic Season Show/Season 01",
	})
	if err != nil {
		t.Fatalf("请求取消后 HandleWebhook 不应返回错误，实际=%v", err)
	}
	if rec == nil || rec.Status != "executing" {
		t.Fatalf("异步接管后应先返回 executing 状态，实际=%+v", rec)
	}

	waitCtx, waitCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer waitCancel()
	if err := proc.WaitBackground(waitCtx); err != nil {
		t.Fatalf("等待后台删除完成超时: %v", err)
	}

	if got := deletedEpisodes.Load(); got != totalEpisodes {
		t.Fatalf("后台任务应删完全部 %d 集，实际=%d", totalEpisodes, got)
	}
	persisted, err := store.GetByID(context.Background(), rec.ID)
	if err != nil || persisted == nil {
		t.Fatalf("读取持久化记录失败: rec=%+v err=%v", persisted, err)
	}
	if persisted.Status != "executed" {
		t.Fatalf("后台删完后持久化状态必须为 executed，实际=%q", persisted.Status)
	}
	if notifier.count() != 1 {
		t.Fatalf("后台删完后应发送 1 条完成通知，实际=%d", notifier.count())
	}
}

// TestIssue167_RollbackUsesDetachedContextOnExecTimeoutAndPanic 验证 Issue #167：
// 1. 自动同步删除因执行超时(execCtx canceled/deadline exceeded)失败时，回滚使用独立上下文成功恢复 pending；
// 2. 手动审批执行遇到错误、BaseContext 取消或 panic 时，同样使用独立上下文成功回滚 pending 且允许再次重试成功。
func TestIssue167_RollbackUsesDetachedContextOnExecTimeoutAndPanic(t *testing.T) {
	store := &ctxCheckingConfirmStore{MemoryDeleteConfirmStore: NewMemoryDeleteConfirmStore()}

	// 场景 A：自动删除触发 ExecTimeout，回滚必须使用独立上下文恢复为 pending
	procA := &WebhookProcessor{
		ConfirmStore:        store,
		ExecTimeout:         30 * time.Millisecond,
		StatusUpdateTimeout: 3 * time.Second,
		OnExecuteDelete: func(execCtx context.Context, _ *DeleteConfirmRecord, _ bool) error {
			<-execCtx.Done()
			return execCtx.Err()
		},
	}
	procA.SetSyncDeletePolicy(SyncDeletePolicy{
		Enabled: true,
		Mode:    SyncDeleteModeAutoBoth,
	})

	recA, err := procA.HandleWebhook(context.Background(), &WebhookEvent{
		ServerName: "Emby-Main",
		Event:      "media_del",
		ItemID:     "timeout-167",
		ItemName:   "Timeout Season",
		ItemType:   "Season",
		ItemPath:   "/strm/TV/Timeout Season/Season 01",
	})
	if err != nil {
		t.Fatalf("超时回滚为 pending 后 HandleWebhook 不应返回回滚失败错误，实际=%v", err)
	}
	if recA == nil || recA.Status != "pending" {
		t.Fatalf("超时失败后记录应回滚为 pending，实际=%+v", recA)
	}
	persistedA, _ := store.GetByID(context.Background(), recA.ID)
	if persistedA == nil || persistedA.Status != "pending" {
		t.Fatalf("数据库中的记录状态必须已恢复为 pending，实际=%+v", persistedA)
	}

	// 场景 B：手动审批触发 panic，独立上下文回滚 pending，随后重试期间请求 ctx 中途取消仍成功落盘 executed
	var attempt atomic.Int32
	retryStarted := make(chan struct{}, 1)
	retryReqCanceled := make(chan struct{})
	procB := &WebhookProcessor{
		ConfirmStore:        store,
		ExecTimeout:         3 * time.Second,
		StatusUpdateTimeout: 3 * time.Second,
		OnExecuteDelete: func(execCtx context.Context, _ *DeleteConfirmRecord, _ bool) error {
			if attempt.Add(1) == 1 {
				panic("simulated cloud client panic")
			}
			select {
			case retryStarted <- struct{}{}:
			default:
			}
			<-retryReqCanceled
			return execCtx.Err()
		},
	}

	if _, err := procB.ApproveDelete(context.Background(), recA.ID, true); err == nil {
		t.Fatalf("首次触发 panic 时 ApproveDelete 必须返回错误")
	}
	afterPanic, _ := store.GetByID(context.Background(), recA.ID)
	if afterPanic == nil || afterPanic.Status != "pending" {
		t.Fatalf("panic 后必须回滚为 pending，实际=%+v", afterPanic)
	}

	// 第二次重试：抢占成功后在执行中途取消请求 ctx，验证 ApproveDelete 脱离短请求 ctx 并成功落盘 executed
	retryReqCtx, cancelRetryReq := context.WithCancel(context.Background())
	go func() {
		<-retryStarted
		cancelRetryReq()
		close(retryReqCanceled)
	}()
	approved, err := procB.ApproveDelete(retryReqCtx, recA.ID, true)
	if err != nil {
		t.Fatalf("第二次重试应成功，实际=%v", err)
	}
	if approved == nil || approved.Status != "executed" {
		t.Fatalf("重试成功后状态应为 executed，实际=%+v", approved)
	}
	finalRec, _ := store.GetByID(context.Background(), recA.ID)
	if finalRec == nil || finalRec.Status != "executed" {
		t.Fatalf("数据库最终状态应为 executed，实际=%+v", finalRec)
	}
}

// TestIssue167_StartupAndRuntimeStaleExecutingRecovery 验证启动自愈与运行时超期僵尸自愈，
// 精确恢复卡死的 executing 记录，绝不误伤活跃执行任务或其他终态记录。
func TestIssue167_StartupAndRuntimeStaleExecutingRecovery(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryDeleteConfirmStore()

	zombieID, _ := store.Create(ctx, &DeleteConfirmRecord{
		ServerName: "Emby-Main",
		ItemID:     "zombie-1",
		ItemName:   "Zombie Season",
		Status:     "executing",
		CreatedAt:  time.Now().Add(-2 * time.Hour),
	})
	pendingID, _ := store.Create(ctx, &DeleteConfirmRecord{
		ServerName: "Emby-Main",
		ItemID:     "pending-1",
		ItemName:   "Pending Show",
		Status:     "pending",
	})
	executedID, _ := store.Create(ctx, &DeleteConfirmRecord{
		ServerName: "Emby-Main",
		ItemID:     "executed-1",
		ItemName:   "Executed Show",
		Status:     "executed",
	})
	rejectedID, _ := store.Create(ctx, &DeleteConfirmRecord{
		ServerName: "Emby-Main",
		ItemID:     "rejected-1",
		ItemName:   "Rejected Show",
		Status:     "rejected",
	})

	proc := &WebhookProcessor{
		ConfirmStore:            store,
		StaleExecutingThreshold: 15 * time.Minute,
	}

	// 1. 启动全量自愈
	recovered, err := proc.RecoverExecutingOnStartup(ctx)
	if err != nil {
		t.Fatalf("RecoverExecutingOnStartup 失败: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("启动自愈应仅重置 1 条僵尸 executing 记录，实际=%d", recovered)
	}
	checkStatus := func(id int64, want string) {
		t.Helper()
		r, gerr := store.GetByID(ctx, id)
		if gerr != nil || r == nil || r.Status != want {
			t.Fatalf("记录 #%d 状态不符: want=%q got=%+v err=%v", id, want, r, gerr)
		}
	}
	checkStatus(zombieID, "pending")
	checkStatus(pendingID, "pending")
	checkStatus(executedID, "executed")
	checkStatus(rejectedID, "rejected")

	// 2. 运行时超期僵尸自愈：保护活跃 inFlight 任务，只恢复非活跃超期僵尸
	activeID, _ := store.Create(ctx, &DeleteConfirmRecord{
		ServerName: "Emby-Main",
		ItemID:     "active-1",
		ItemName:   "Active Executing",
		Status:     "executing",
		CreatedAt:  time.Now().Add(-1 * time.Hour),
	})
	staleID, _ := store.Create(ctx, &DeleteConfirmRecord{
		ServerName: "Emby-Main",
		ItemID:     "stale-1",
		ItemName:   "Stale Executing",
		Status:     "executing",
		CreatedAt:  time.Now().Add(-1 * time.Hour),
	})
	if !proc.acquireDeleteSlot(activeID, "strm:/strm/active") {
		t.Fatalf("占位活跃任务失败")
	}
	defer proc.releaseDeleteSlot(activeID)

	runtimeRecovered, err := proc.RecoverStaleExecuting(ctx)
	if err != nil {
		t.Fatalf("RecoverStaleExecuting 失败: %v", err)
	}
	if runtimeRecovered != 1 {
		t.Fatalf("运行时自愈应仅恢复 1 条非活跃僵尸记录，实际=%d", runtimeRecovered)
	}
	checkStatus(activeID, "executing")
	checkStatus(staleID, "pending")
}

// TestIssue167_ConcurrentDuplicateWebhookDedupWhileExecuting 验证 Emby 在长耗时删除期间重发相同 Webhook 时，
// 不会重复创建记录也不会并发重入执行。
func TestIssue167_ConcurrentDuplicateWebhookDedupWhileExecuting(t *testing.T) {
	store := NewMemoryDeleteConfirmStore()
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	var execCalls atomic.Int32

	proc := &WebhookProcessor{
		ConfirmStore:        store,
		AsyncAutoDelete:     true,
		AsyncAutoDeleteWait: 15 * time.Millisecond,
		OnExecuteDelete: func(_ context.Context, _ *DeleteConfirmRecord, _ bool) error {
			execCalls.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			<-gate
			return nil
		},
	}
	proc.SetSyncDeletePolicy(SyncDeletePolicy{
		Enabled: true,
		Mode:    SyncDeleteModeAutoStrm,
	})

	ev := &WebhookEvent{
		ServerName: "Emby-Main",
		Event:      "media_del",
		ItemID:     "dup-season-1",
		ItemName:   "Duplicate Season",
		ItemType:   "Season",
		ItemPath:   "/strm/TV/Duplicate Season/Season 01.strm",
	}

	first, err := proc.HandleWebhook(context.Background(), ev)
	if err != nil || first == nil || first.Status != "executing" {
		t.Fatalf("首次 Webhook 应返回 executing，实际 rec=%+v err=%v", first, err)
	}
	<-started

	second, err := proc.HandleWebhook(context.Background(), ev)
	if err != nil || second == nil {
		t.Fatalf("重复 Webhook 不应报错，实际 rec=%+v err=%v", second, err)
	}
	if second.ID != first.ID {
		t.Fatalf("重复 Webhook 应复用活跃任务 ID=%d，实际=%d", first.ID, second.ID)
	}

	close(gate)
	if err := proc.WaitBackground(context.Background()); err != nil {
		t.Fatalf("WaitBackground 失败: %v", err)
	}
	if execCalls.Load() != 1 {
		t.Fatalf("OnExecuteDelete 应仅执行 1 次，实际=%d", execCalls.Load())
	}
}

// TestIssue167_ApproveDeleteDirectSelfRecoveryAndPersistFailedGuard 验证：
// 1. 直接对超期且非活跃的僵尸 executing 记录调用 ApproveDelete（不预先调用 RecoverStaleExecuting 或列表接口），
//    能豁免自身刚占位的 inFlight 槽位完成自愈抢占并落盘 executed，同时继续保护其他活跃 inFlight 记录；
// 2. 对已记入 persistFailedIDs（BUG-242 已执行删片但 executed 落库失败）的超期 executing 记录直接调用 ApproveDelete，
//    严格返回 ErrDeleteNotPending、OnExecuteDelete 零调用且状态维持 executing。
func TestIssue167_ApproveDeleteDirectSelfRecoveryAndPersistFailedGuard(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryDeleteConfirmStore()

	staleID, err := store.Create(ctx, &DeleteConfirmRecord{
		ServerName: "Emby-Main",
		ItemID:     "stale-direct-1",
		ItemName:   "Stale Direct Approve Season",
		ItemPath:   "/strm/TV/Stale Direct/Season 01",
		Status:     "executing",
		CreatedAt:  time.Now().Add(-1 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	otherActiveID, err := store.Create(ctx, &DeleteConfirmRecord{
		ServerName: "Emby-Main",
		ItemID:     "other-active-1",
		ItemName:   "Other Active Executing Season",
		ItemPath:   "/strm/TV/Other Active/Season 01",
		Status:     "executing",
		CreatedAt:  time.Now().Add(-1 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	persistFailedID, err := store.Create(ctx, &DeleteConfirmRecord{
		ServerName: "Emby-Main",
		ItemID:     "persist-failed-1",
		ItemName:   "Persist Failed Executing Season",
		ItemPath:   "/strm/TV/Persist Failed/Season 01",
		Status:     "executing",
		CreatedAt:  time.Now().Add(-1 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}

	var execCalls atomic.Int32
	proc := &WebhookProcessor{
		ConfirmStore:            store,
		StaleExecutingThreshold: 15 * time.Minute,
		OnExecuteDelete: func(_ context.Context, _ *DeleteConfirmRecord, deleteCloud bool) error {
			if !deleteCloud {
				return errors.New("expected deleteCloud=true")
			}
			execCalls.Add(1)
			return nil
		},
	}

	// 占位另一条活跃任务，同时标记 persistFailedID（模拟 BUG-242）
	if !proc.acquireDeleteSlot(otherActiveID, "strm:/strm/other-active") {
		t.Fatalf("占位 otherActiveID 失败")
	}
	defer proc.releaseDeleteSlot(otherActiveID)
	proc.markPersistFailed(persistFailedID)

	// 用例 A：不预先调用 RecoverStaleExecuting，直接调用 ApproveDelete(staleID) -> 自愈抢占并落盘 executed
	approved, err := proc.ApproveDelete(ctx, staleID, true)
	if err != nil {
		t.Fatalf("对超期僵尸 executing 记录直接 ApproveDelete 应成功自愈并执行，实际=%v", err)
	}
	if approved == nil || approved.Status != "executed" {
		t.Fatalf("自愈执行后返回状态应为 executed，实际=%+v", approved)
	}
	if execCalls.Load() != 1 {
		t.Fatalf("OnExecuteDelete 应执行 1 次，实际=%d", execCalls.Load())
	}
	persistedStale, _ := store.GetByID(ctx, staleID)
	if persistedStale == nil || persistedStale.Status != "executed" {
		t.Fatalf("数据库状态应为 executed，实际=%+v", persistedStale)
	}
	// 其他活跃 inFlight 记录必须继续保持 executing 未被误恢复
	persistedOther, _ := store.GetByID(ctx, otherActiveID)
	if persistedOther == nil || persistedOther.Status != "executing" {
		t.Fatalf("其他活跃 inFlight 记录不应被误重置，实际=%+v", persistedOther)
	}

	// 用例 B：对 persistFailedID（BUG-242）直接 ApproveDelete -> 严禁恢复，返回 ErrDeleteNotPending 且零执行
	if _, err := proc.ApproveDelete(ctx, persistFailedID, true); !errors.Is(err, ErrDeleteNotPending) {
		t.Fatalf("BUG-242 persistFailed 记录直接 ApproveDelete 必须返回 ErrDeleteNotPending，实际=%v", err)
	}
	if execCalls.Load() != 1 {
		t.Fatalf("BUG-242 persistFailed 记录绝不得再次调用 OnExecuteDelete，实际 calls=%d", execCalls.Load())
	}
	persistedFailed, _ := store.GetByID(ctx, persistFailedID)
	if persistedFailed == nil || persistedFailed.Status != "executing" {
		t.Fatalf("BUG-242 persistFailed 记录状态必须维持 executing，实际=%+v", persistedFailed)
	}
}
