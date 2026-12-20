package chain

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type captureEventBus struct {
	mu     sync.Mutex
	events []domain.Event
}

func (b *captureEventBus) Publish(_ context.Context, evType domain.EventType, payload any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.events = append(b.events, domain.Event{
		Type:    evType,
		Payload: payload,
	})
}

func (b *captureEventBus) DispatchChain(_ context.Context, evType domain.EventType, payload any) (*domain.ChainEvent, error) {
	return &domain.ChainEvent{Type: evType, Payload: payload}, nil
}

func (b *captureEventBus) snapshot() []domain.Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]domain.Event, len(b.events))
	copy(out, b.events)
	return out
}

func TestSubscribeChain_AddSubscribePreservesSkipNotifyAndHidesJSON(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	defer database.Close()

	repo := NewDBSubscribeRepository(database)
	bus := &captureEventBus{}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:   repo,
		Events: bus,
	})

	// 1. SkipNotify=true：落库成功，EventSubscribeAdded 保留 SkipNotify=true，但 DB 回读与 JSON 不落盘不泄露
	subSilent := &SubscribeRecord{
		Name:       "静默剧集样本",
		Year:       "2025",
		Type:       domain.MediaTypeTV,
		TMDBID:     901591,
		Season:     1,
		Username:   "demo-plugin",
		SkipNotify: true,
	}
	idSilent, err := sc.AddSubscribe(ctx, subSilent, true, false)
	if err != nil || idSilent <= 0 {
		t.Fatalf("AddSubscribe(SkipNotify=true) 失败: id=%d err=%v", idSilent, err)
	}

	// 2. 默认 SkipNotify=false：事件载荷保留 SkipNotify=false
	subNormal := &SubscribeRecord{
		Name:     "正常电影样本",
		Year:     "2025",
		Type:     domain.MediaTypeMovie,
		TMDBID:   901592,
		Username: "demo-user",
	}
	idNormal, err := sc.AddSubscribe(ctx, subNormal, true, false)
	if err != nil || idNormal <= 0 {
		t.Fatalf("AddSubscribe(SkipNotify=false) 失败: id=%d err=%v", idNormal, err)
	}

	evs := bus.snapshot()
	if len(evs) != 2 {
		t.Fatalf("期望广播 2 条 EventSubscribeAdded，实际=%d", len(evs))
	}
	if evs[0].Type != domain.EventSubscribeAdded {
		t.Fatalf("事件 0 类型错误: %s", evs[0].Type)
	}
	gotSilent, ok := evs[0].Payload.(*SubscribeRecord)
	if !ok || gotSilent == nil {
		t.Fatalf("事件 0 载荷类型错误: %T", evs[0].Payload)
	}
	if gotSilent.ID != idSilent || !gotSilent.SkipNotify {
		t.Fatalf("事件 0 必须保留 ID=%d 且 SkipNotify=true，实际 ID=%d SkipNotify=%v", idSilent, gotSilent.ID, gotSilent.SkipNotify)
	}

	gotNormal, ok := evs[1].Payload.(*SubscribeRecord)
	if !ok || gotNormal == nil {
		t.Fatalf("事件 1 载荷类型错误: %T", evs[1].Payload)
	}
	if gotNormal.ID != idNormal || gotNormal.SkipNotify {
		t.Fatalf("事件 1 必须保留 ID=%d 且 SkipNotify=false，实际 ID=%d SkipNotify=%v", idNormal, gotNormal.ID, gotNormal.SkipNotify)
	}

	// 3. 校验 JSON 序列化不暴露 skip_notify，且 DB 回读运行期字段保持默认 false
	rawJSON, err := json.Marshal(gotSilent)
	if err != nil {
		t.Fatalf("marshal SubscribeRecord: %v", err)
	}
	if strings.Contains(string(rawJSON), "skip_notify") || strings.Contains(string(rawJSON), "SkipNotify") {
		t.Fatalf("SubscribeRecord JSON 不应泄露 skip_notify，实际=%s", string(rawJSON))
	}

	fromDB, err := repo.GetSubscribe(ctx, idSilent)
	if err != nil || fromDB == nil {
		t.Fatalf("GetSubscribe(%d) 失败: %v", idSilent, err)
	}
	if fromDB.SkipNotify {
		t.Fatalf("SkipNotify 不应持久化至数据库，回读后应为 false")
	}
}
