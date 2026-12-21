package mediaserver

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestIssue182_SelfDeleteSuppressor_BlocksSingleAndDirEchoLoop 验证防线 2：
// 1. MP 自删单集 .strm 前登记抑制器，随后 Emby media_del 回调在窗口内直接忽略，不建单、不删云端；
// 2. 目录级 media_del 回调：目录内已无存活 .strm 且属于近期自删父目录时被拦截；若目录内仍有其他存活 .strm 则绝不误吞；
// 3. TTL 过期后恢复正常处理，且并发访问零 data race。
func TestIssue182_SelfDeleteSuppressor_BlocksSingleAndDirEchoLoop(t *testing.T) {
	ctx := context.Background()
	strmRoot := t.TempDir()
	seasonDir := filepath.Join(strmRoot, "TV", "SampleShow", "Season 01")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ep1 := filepath.Join(seasonDir, "SampleShow.S01E01.strm")
	ep2 := filepath.Join(seasonDir, "SampleShow.S01E02.strm")

	suppressor := NewSelfDeleteSuppressor(80 * time.Millisecond)
	store := NewMemoryDeleteConfirmStore()
	var execCalls atomic.Int32

	wp := &WebhookProcessor{
		ConfirmStore:         store,
		SelfDeleteSuppressor: suppressor,
		OnExecuteDelete: func(_ context.Context, _ *DeleteConfirmRecord, _ bool) error {
			execCalls.Add(1)
			return nil
		},
	}
	wp.SetSyncDeletePolicy(SyncDeletePolicy{
		Enabled:          true,
		Mode:             SyncDeleteModeAutoBoth,
		SkipVirtual:      true,
		EmbyPathPrefix:   "/emby/strm",
		LocalStrmRoot:    strmRoot,
		AllowedStrmRoots: []string{strmRoot},
	})

	// 1. 模拟 MP 内部自删 ep1：先登记再删除磁盘，随后收到 Emby 回调 media_del
	suppressor.Record(ep1)
	rec, err := wp.HandleWebhook(ctx, &WebhookEvent{
		ServerName: "Emby-Test",
		Event:      "media_del",
		ItemID:     "ep-1",
		ItemName:   "SampleShow S01E01",
		ItemPath:   "/emby/strm/TV/SampleShow/Season 01/SampleShow.S01E01.strm",
	})
	if err != nil {
		t.Fatalf("自删抑制窗口内不应报错: %v", err)
	}
	if rec != nil {
		t.Fatalf("自删抑制窗口内不应创建 emby_delete_confirm，实际=%+v", rec)
	}
	if execCalls.Load() != 0 {
		t.Fatalf("自删抑制窗口内严禁触发 OnExecuteDelete，实际调用=%d", execCalls.Load())
	}

	// 2. 目录级回调：当目录内仍有存活 ep2.strm 时，绝不误吞用户手动删除整季的操作
	if err := os.WriteFile(ep2, []byte("https://example.com/redirect/p/pc2/ep2.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirRec, err := wp.HandleWebhook(ctx, &WebhookEvent{
		ServerName: "Emby-Test",
		Event:      "media_del",
		ItemID:     "season-1",
		ItemName:   "SampleShow Season 01",
		ItemPath:   "/emby/strm/TV/SampleShow/Season 01",
	})
	if err != nil || dirRec == nil {
		t.Fatalf("目录内尚有未自删活 .strm 时不应误吞目录级删片事件: rec=%+v err=%v", dirRec, err)
	}
	if execCalls.Load() != 1 {
		t.Fatalf("目录内尚有活 .strm 时应正常执行删片，实际=%d", execCalls.Load())
	}

	// 3. 删除 ep2 使目录无任何存活 .strm 后，登记自删再收到目录级 media_del 应被准确抑制
	_ = os.Remove(ep2)
	suppressor.Record(ep2)
	dirSuppressed, err := wp.HandleWebhook(ctx, &WebhookEvent{
		ServerName: "Emby-Test",
		Event:      "media_del",
		ItemID:     "season-1-after-clean",
		ItemName:   "SampleShow Season 01",
		ItemPath:   "/emby/strm/TV/SampleShow/Season 01",
	})
	if err != nil || dirSuppressed != nil {
		t.Fatalf("目录已无存活 .strm 且处于自删父目录窗口内应被抑制: rec=%+v err=%v", dirSuppressed, err)
	}
	if execCalls.Load() != 1 {
		t.Fatalf("被抑制的目录级事件严禁触发 OnExecuteDelete，实际=%d", execCalls.Load())
	}

	// 4. 并发压测 + 等待 TTL 过期后恢复正常处理
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			p := filepath.Join(seasonDir, "Concurrent.S01E99.strm")
			suppressor.Record(p)
			_ = suppressor.IsSuppressed(p)
			_, _ = suppressor.MatchWebhookTarget(p, p, "", []string{p})
		}(i)
	}
	wg.Wait()

	time.Sleep(110 * time.Millisecond)
	if suppressor.IsSuppressed(ep1) {
		t.Fatalf("TTL 过期后 ep1 不应继续处于抑制状态")
	}
	afterTTL, err := wp.HandleWebhook(ctx, &WebhookEvent{
		ServerName: "Emby-Test",
		Event:      "media_del",
		ItemID:     "ep-1-after-ttl",
		ItemName:   "SampleShow S01E01",
		ItemPath:   "/emby/strm/TV/SampleShow/Season 01/SampleShow.S01E01.strm",
	})
	if err != nil || afterTTL == nil || execCalls.Load() != 2 {
		t.Fatalf("TTL 过期后应恢复正常同步删除处理: rec=%+v calls=%d err=%v", afterTTL, execCalls.Load(), err)
	}
}

type failingExecutedStore struct {
	*MemoryDeleteConfirmStore
	failExecuted atomic.Bool
}

func (s *failingExecutedStore) UpdateStatus(ctx context.Context, id int64, status, tgMsgID string) error {
	if status == "executed" && s.failExecuted.Load() {
		return errors.New("simulated db locked on executed")
	}
	return s.MemoryDeleteConfirmStore.UpdateStatus(ctx, id, status, tgMsgID)
}

// TestIssue184_WebhookPersistLastErrorAndPersistFailedProtection 验证防线 5：
// 1. 删片失败回滚 pending 时将脱敏错误摘要落盘至 last_error；
// 2. 删片已成功但 executed 写库持续失败时，落盘 [persist_failed] 保护标记，且 RecoverExecutingOnStartup 严禁将其复活为 pending。
func TestIssue184_WebhookPersistLastErrorAndPersistFailedProtection(t *testing.T) {
	ctx := context.Background()
	mem := NewMemoryDeleteConfirmStore()
	fStore := &failingExecutedStore{MemoryDeleteConfirmStore: mem}

	var shouldFailExec atomic.Bool
	shouldFailExec.Store(true)

	wp := &WebhookProcessor{
		ConfirmStore: fStore,
		OnExecuteDelete: func(_ context.Context, _ *DeleteConfirmRecord, _ bool) error {
			if shouldFailExec.Load() {
				return errors.New("cloud rate limited 429")
			}
			return nil
		},
	}
	wp.SetSyncDeletePolicy(SyncDeletePolicy{
		Enabled: true,
		Mode:    SyncDeleteModeAutoBoth,
	})

	// 1. 执行失败回滚 pending 并持久化 last_error
	rec, err := wp.HandleWebhook(ctx, &WebhookEvent{
		ServerName: "Emby-Test",
		Event:      "media_del",
		ItemID:     "ep-err-1",
		ItemName:   "Sample Show E01",
		ItemPath:   "/strm/Sample.E01.strm",
	})
	if err != nil || rec == nil {
		t.Fatalf("首次自动删除回滚不应返回上层异常: rec=%+v err=%v", rec, err)
	}
	got, _ := fStore.GetByID(ctx, rec.ID)
	if got == nil || got.Status != "pending" || got.LastError == "" {
		t.Fatalf("失败回滚 pending 后必须落盘 last_error，实际=%+v", got)
	}

	// 2. 审批执行成功，但写 executed 持续失败 -> 保留 executing 且写入 [persist_failed] 保护前缀
	shouldFailExec.Store(false)
	fStore.failExecuted.Store(true)
	_, approveErr := wp.ApproveDelete(ctx, rec.ID, true)
	if approveErr == nil {
		t.Fatalf("executed 落库持续失败时 ApproveDelete 应返回错误")
	}
	afterPF, _ := fStore.GetByID(ctx, rec.ID)
	if afterPF == nil || afterPF.Status != "executing" {
		t.Fatalf("executed 落库失败必须保留 executing 防重入，实际=%+v", afterPF)
	}
	if len(afterPF.LastError) == 0 || afterPF.LastError[:len(PersistFailedErrorPrefix)] != PersistFailedErrorPrefix {
		t.Fatalf("必须持久化 [persist_failed] 保护标记，实际 last_error=%q", afterPF.LastError)
	}

	// 3. 模拟服务重启调用 RecoverExecutingOnStartup：绝不能把 [persist_failed] 记录复活为 pending！
	recovered, err := wp.RecoverExecutingOnStartup(ctx)
	if err != nil {
		t.Fatalf("RecoverExecutingOnStartup failed: %v", err)
	}
	if recovered != 0 {
		t.Fatalf("[persist_failed] 记录不应被启动自愈复活，实际 recovered=%d", recovered)
	}
	afterRestart, _ := fStore.GetByID(ctx, rec.ID)
	if afterRestart == nil || afterRestart.Status != "executing" {
		t.Fatalf("重启自愈后 [persist_failed] 记录仍必须维持 executing，实际=%+v", afterRestart)
	}
}
