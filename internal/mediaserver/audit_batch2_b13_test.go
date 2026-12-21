package mediaserver

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type b13MemoryConfirmStore struct {
	mu      sync.Mutex
	nextID  int64
	records map[int64]DeleteConfirmRecord
}

func newB13MemoryConfirmStore() *b13MemoryConfirmStore {
	return &b13MemoryConfirmStore{
		nextID:  1,
		records: make(map[int64]DeleteConfirmRecord),
	}
}

func (s *b13MemoryConfirmStore) Create(_ context.Context, rec *DeleteConfirmRecord) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.nextID
	s.nextID++
	cp := *rec
	cp.ID = id
	s.records[id] = cp
	return id, nil
}

func (s *b13MemoryConfirmStore) GetByID(_ context.Context, id int64) (*DeleteConfirmRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[id]
	if !ok {
		return nil, nil
	}
	cp := r
	return &cp, nil
}

func (s *b13MemoryConfirmStore) ListPending(_ context.Context) ([]DeleteConfirmRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []DeleteConfirmRecord
	for _, r := range s.records {
		if r.Status == "pending" {
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *b13MemoryConfirmStore) UpdateStatus(_ context.Context, id int64, status string, tgMsgID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[id]
	if !ok {
		return errors.New("not found")
	}
	r.Status = status
	if tgMsgID != "" {
		r.TGMsgID = tgMsgID
	}
	s.records[id] = r
	return nil
}

func (s *b13MemoryConfirmStore) ClaimPending(_ context.Context, id int64, toStatus string) (*DeleteConfirmRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[id]
	if !ok || r.Status != "pending" {
		return nil, ErrDeleteNotPending
	}
	r.Status = toStatus
	s.records[id] = r
	cp := r
	return &cp, nil
}

func (s *b13MemoryConfirmStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.records)
}

type b13SpyNotifier struct {
	calls atomic.Int32
}

func (n *b13SpyNotifier) Send(_ context.Context, _ domain.NotificationMessage) (string, error) {
	n.calls.Add(1)
	return "msg-1", nil
}

func (n *b13SpyNotifier) Edit(_ context.Context, _ domain.NotificationMessage) error {
	return nil
}

func TestB13_ApproveDeleteTargetKeyDedupConfirmIdempotencyAndPolicyRootsAtomic(t *testing.T) {
	ctx := context.Background()
	strmRoot := t.TempDir()
	extraRoot := t.TempDir()
	targetStrm := filepath.Join(strmRoot, "Movies", "Sample (2025)", "Sample.strm")

	store := newB13MemoryConfirmStore()
	notifier := &b13SpyNotifier{}
	execEntered := make(chan struct{}, 2)
	releaseExec := make(chan struct{})
	var execCalls atomic.Int32

	wp := &WebhookProcessor{
		ConfirmStore: store,
		Notifier:     notifier,
		OnExecuteDelete: func(_ context.Context, _ *DeleteConfirmRecord, _ bool) error {
			execCalls.Add(1)
			execEntered <- struct{}{}
			<-releaseExec
			return nil
		},
	}
	wp.SetSyncDeletePolicy(SyncDeletePolicy{
		Enabled:          true,
		Mode:             SyncDeleteModeConfirm,
		NotifyTelegram:   true,
		LocalStrmRoot:    strmRoot,
		AllowedStrmRoots: []string{strmRoot, extraRoot},
	})

	// 1. confirm 模式幂等去重：同删片目标连续触发两次 HandleWebhook，仅建 1 条确认单且只通知 1 次
	ev := &WebhookEvent{
		Channel:    "emby",
		ServerName: "emby-main",
		Event:      "library.deleted",
		ItemID:     "item-8801",
		ItemName:   "Sample (2025)",
		ItemPath:   targetStrm,
	}
	rec1, err := wp.HandleWebhook(ctx, ev)
	if err != nil || rec1 == nil {
		t.Fatalf("首次 confirm HandleWebhook 失败: rec=%+v err=%v", rec1, err)
	}
	rec2, err := wp.HandleWebhook(ctx, ev)
	if err != nil || rec2 == nil {
		t.Fatalf("重复 confirm HandleWebhook 失败: rec=%+v err=%v", rec2, err)
	}
	if rec2.ID != rec1.ID || store.count() != 1 || notifier.calls.Load() != 1 {
		t.Fatalf("confirm 模式重复删片事件必须幂等复用已有确认单，rec1=%d rec2=%d count=%d notify=%d",
			rec1.ID, rec2.ID, store.count(), notifier.calls.Load())
	}

	// 2. ApproveDelete 携带有效 targetKey 互斥：两条指向同一 STRM 的 pending 记录并发审批，第二条必须被拦截
	dupID, err := store.Create(ctx, &DeleteConfirmRecord{
		ServerName: "emby-main",
		ItemID:     "item-8801",
		ItemName:   "Sample (2025)",
		ItemPath:   targetStrm,
		StrmPath:   targetStrm,
		Status:     "pending",
		CreatedAt:  time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}

	approveDone := make(chan error, 1)
	go func() {
		_, aerr := wp.ApproveDelete(ctx, rec1.ID, false)
		approveDone <- aerr
	}()

	select {
	case <-execEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first ApproveDelete to enter OnExecuteDelete")
	}

	// 第二条指向同一 targetStrm 的确认单在第一条执行期间调用 ApproveDelete，必须因同 targetKey 互斥拒绝
	if _, err := wp.ApproveDelete(ctx, dupID, false); !errors.Is(err, ErrDeleteNotPending) {
		t.Fatalf("同 targetKey 审批并发冲撞应被 acquireDeleteSlot 拦截返回 ErrDeleteNotPending，实际 err=%v", err)
	}
	close(releaseExec)
	if err := <-approveDone; err != nil {
		t.Fatalf("first ApproveDelete failed: %v", err)
	}
	if execCalls.Load() != 1 {
		t.Fatalf("同 targetKey 审批应只执行 1 次删除，实际=%d", execCalls.Load())
	}

	// 3. SetSyncDeletePolicy 刷新未显式传 AllowedStrmRoots 且同 LocalStrmRoot 时，原子保留已有 AllowedStrmRoots
	wp.SetSyncDeletePolicy(SyncDeletePolicy{
		Enabled:        true,
		Mode:           SyncDeleteModeAutoStrm,
		NotifyTelegram: false,
		LocalStrmRoot:  strmRoot,
	})
	polAfter := wp.GetSyncDeletePolicy()
	if len(polAfter.AllowedStrmRoots) != 2 {
		t.Fatalf("SetSyncDeletePolicy 刷新同 LocalStrmRoot 且未传 AllowedStrmRoots 时应原子保留原有白名单，实际=%v", polAfter.AllowedStrmRoots)
	}
}
