package chain

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type bug224MemoryBus struct {
	mu       sync.Mutex
	handlers map[domain.EventType][]domain.EventHandler
	events   []domain.Event
}

func newBug224MemoryBus() *bug224MemoryBus {
	return &bug224MemoryBus{
		handlers: make(map[domain.EventType][]domain.EventHandler),
	}
}

func (b *bug224MemoryBus) Subscribe(eventType domain.EventType, handler domain.EventHandler) func() {
	b.mu.Lock()
	b.handlers[eventType] = append(b.handlers[eventType], handler)
	idx := len(b.handlers[eventType]) - 1
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		if idx < len(b.handlers[eventType]) {
			b.handlers[eventType][idx] = nil
		}
		b.mu.Unlock()
	}
}

func (b *bug224MemoryBus) Publish(ctx context.Context, eventType domain.EventType, payload any) {
	ev := domain.Event{Type: eventType, Payload: payload, Timestamp: time.Now()}
	b.mu.Lock()
	b.events = append(b.events, ev)
	hs := append([]domain.EventHandler(nil), b.handlers[eventType]...)
	b.mu.Unlock()
	for _, h := range hs {
		if h != nil {
			h(ctx, ev)
		}
	}
}

func (b *bug224MemoryBus) DispatchChain(_ context.Context, eventType domain.EventType, payload any) (*domain.ChainEvent, error) {
	return &domain.ChainEvent{Event: domain.Event{Type: eventType, Payload: payload, Timestamp: time.Now()}}, nil
}

func (b *bug224MemoryBus) SubscribeAll(_ domain.EventHandler) func() {
	return func() {}
}

func (b *bug224MemoryBus) RegisterChain(_ domain.EventType, _ int, _ domain.ChainEventHandler) func() {
	return func() {}
}

func (b *bug224MemoryBus) Close() {}

func (b *bug224MemoryBus) countEvents(evType domain.EventType) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, ev := range b.events {
		if ev.Type == evType {
			n++
		}
	}
	return n
}

type bug225FailingArchiveRepo struct {
	*raceSubscribeRepo
	archiveErr error
}

func (r *bug225FailingArchiveRepo) ArchiveSubscribe(ctx context.Context, sub *SubscribeRecord) error {
	if r.archiveErr != nil {
		return r.archiveErr
	}
	return r.raceSubscribeRepo.ArchiveSubscribe(ctx, sub)
}

type bug225StaticLibChecker struct {
	presence LibraryPresence
}

func (c bug225StaticLibChecker) CheckLibraryPresence(_ context.Context, _ *SubscribeRecord) (LibraryPresence, error) {
	return c.presence, nil
}

func TestBug224_DecodeIngestMapPayloadRoundtripAndSubscribeConsumption(t *testing.T) {
	t.Run("full_payload_json_roundtrip_preserves_episodes_and_all_fields", func(t *testing.T) {
		orig := TransferCompleteEventPayload{
			TransferID:   42,
			SubscribeID:  7,
			TMDBID:       1396,
			Title:        "Breaking Bad",
			Year:         "2008",
			VoteAverage:  8.9,
			Category:     "欧美剧",
			MediaType:    domain.MediaTypeTV,
			Season:       1,
			Episodes:     []int{1, 2},
			VersionID:    "v1",
			DownloadHash: "deadbeef0123456789",
			MediaRelPath: domain.MediaRelPath("Breaking Bad (2008)/Season 01/S01E01-E02.mkv"),
			Skipped:      false,
			FileSize:     4096,
			TotalSize:    8192,
			ResourceTerm: "1080p",
			Image:        "/poster.jpg",
		}
		raw, err := json.Marshal(orig)
		if err != nil {
			t.Fatalf("json.Marshal 失败: %v", err)
		}
		var wire map[string]any
		if err := json.Unmarshal(raw, &wire); err != nil {
			t.Fatalf("json.Unmarshal 失败: %v", err)
		}
		decoded, err := decodeIngestMapPayload(wire)
		if err != nil {
			t.Fatalf("decodeIngestMapPayload 失败: %v", err)
		}
		if !reflect.DeepEqual(decoded, orig) {
			t.Fatalf("JSON map 往返解码不一致:\n got=%+v\nwant=%+v", decoded, orig)
		}
	})

	t.Run("mixed_episode_types_json_number_and_strings", func(t *testing.T) {
		wire := map[string]any{
			"subscribe_id":  json.Number("9"),
			"season":        "2",
			"episodes":      []any{float64(1), json.Number("2"), "3"},
			"skipped":       "false",
			"download_hash": "abc123",
		}
		decoded, err := decodeIngestMapPayload(wire)
		if err != nil {
			t.Fatalf("混合数字类型解码失败: %v", err)
		}
		if decoded.SubscribeID != 9 || decoded.Season != 2 || !reflect.DeepEqual(decoded.Episodes, []int{1, 2, 3}) {
			t.Fatalf("期望 sub=9 season=2 episodes=[1 2 3]，实际=%+v", decoded)
		}
		if decoded.DownloadHash != "abc123" || decoded.Skipped {
			t.Fatalf("扩展字段未完整解析，实际=%+v", decoded)
		}
	})

	t.Run("invalid_non_empty_field_returns_error", func(t *testing.T) {
		badCases := []map[string]any{
			{"episodes": []any{"not-a-number"}},
			{"episodes": []any{1.5}},
			{"episodes": "1,2"},
			{"subscribe_id": "invalid-id"},
		}
		for _, bad := range badCases {
			if _, err := decodeIngestMapPayload(bad); err == nil {
				t.Fatalf("非法非空载荷 %+v 应报错而非静默丢弃", bad)
			}
		}
	})

	t.Run("bind_events_json_map_updates_tv_subscribe_episodes_and_paths", func(t *testing.T) {
		ctx := context.Background()
		repo := newRaceSubscribeRepo()
		bus := newBug224MemoryBus()
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:   repo,
			Events: bus,
		})
		unsub := sc.BindEvents(bus)
		defer unsub()

		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:            "Core50B",
			Type:            domain.MediaTypeTV,
			TMDBID:          55501,
			Season:          1,
			TotalEpisode:    3,
			LackEpisode:     3,
			State:           SubscribeStateRunning,
			MissingEpisodes: map[string][]int{"1": {1, 2, 3}},
		})
		if err != nil {
			t.Fatalf("创建订阅失败: %v", err)
		}

		orig := TransferCompleteEventPayload{
			SubscribeID:  subID,
			TMDBID:       55501,
			MediaType:    domain.MediaTypeTV,
			Season:       1,
			Episodes:     []int{1, 2},
			MediaRelPath: "Core50B/Season 01/S01E01-E02.mkv",
		}
		raw, _ := json.Marshal(orig)
		var wire map[string]any
		_ = json.Unmarshal(raw, &wire)

		bus.Publish(ctx, domain.EventTransferComplete, wire)

		after, err := repo.GetSubscribe(ctx, subID)
		if err != nil || after == nil {
			t.Fatalf("查询订阅失败: err=%v sub=%v", err, after)
		}
		if !reflect.DeepEqual(after.CompletedEpisodes, []int{1, 2}) {
			t.Fatalf("期望 CompletedEpisodes=[1 2]，实际=%v", after.CompletedEpisodes)
		}
		if after.LackEpisode != 1 || !reflect.DeepEqual(after.MissingEpisodes["1"], []int{3}) {
			t.Fatalf("期望剩余缺集 [3] 且 LackEpisode=1，实际 lack=%d missing=%v", after.LackEpisode, after.MissingEpisodes)
		}
		if after.ExistingRelPaths[1] != "Core50B/Season 01/S01E01-E02.mkv" || after.ExistingRelPaths[2] != "Core50B/Season 01/S01E01-E02.mkv" {
			t.Fatalf("期望两集均记录入库路径，实际=%v", after.ExistingRelPaths)
		}
	})
}

func TestBug225_ArchiveSubscribeFailureDoesNotPublishCompleteAndReturnsError(t *testing.T) {
	t.Run("HandleIngestEvent_archive_failure", func(t *testing.T) {
		ctx := context.Background()
		baseRepo := newRaceSubscribeRepo()
		faultRepo := &bug225FailingArchiveRepo{
			raceSubscribeRepo: baseRepo,
			archiveErr:        errors.New("sqlite busy: archive failed"),
		}
		bus := newBug224MemoryBus()
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:   faultRepo,
			Events: bus,
		})

		subID, err := faultRepo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:        "ArchiveFailMovie",
			Type:        domain.MediaTypeMovie,
			TMDBID:      77701,
			State:       SubscribeStateRunning,
			LackEpisode: 1,
		})
		if err != nil {
			t.Fatalf("创建电影订阅失败: %v", err)
		}

		err = sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID:  subID,
			TMDBID:       77701,
			MediaType:    domain.MediaTypeMovie,
			MediaRelPath: "ArchiveFailMovie (2024)/ArchiveFailMovie.mkv",
		})
		if err == nil || !strings.Contains(err.Error(), "archive failed") {
			t.Fatalf("ArchiveSubscribe 失败时 HandleIngestEvent 必须返回错误，实际=%v", err)
		}
		if got := bus.countEvents(domain.EventSubscribeComplete); got != 0 {
			t.Fatalf("归档写库失败不得广播 EventSubscribeComplete，实际广播次数=%d", got)
		}
		rem, gerr := faultRepo.GetSubscribe(ctx, subID)
		if gerr != nil || rem == nil {
			t.Fatalf("归档失败后订阅应仍保留在活跃表中待重试，实际 err=%v rem=%v", gerr, rem)
		}
	})

	t.Run("ExecuteSubscribeSearch_library_auto_archive_failure", func(t *testing.T) {
		ctx := context.Background()
		baseRepo := newRaceSubscribeRepo()
		faultRepo := &bug225FailingArchiveRepo{
			raceSubscribeRepo: baseRepo,
			archiveErr:        errors.New("db disk full"),
		}
		bus := newBug224MemoryBus()
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:           faultRepo,
			Events:         bus,
			LibraryChecker: bug225StaticLibChecker{presence: LibraryPresence{MovieExists: true, LiveQueried: true}},
		})

		subID, err := faultRepo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:        "LibArchiveFailMovie",
			Type:        domain.MediaTypeMovie,
			TMDBID:      77702,
			State:       SubscribeStateRunning,
			LackEpisode: 1,
		})
		if err != nil {
			t.Fatalf("创建电影订阅失败: %v", err)
		}

		_, err = sc.ExecuteSubscribeSearch(ctx, subID, "manual", nil)
		if err == nil || !strings.Contains(err.Error(), "db disk full") {
			t.Fatalf("媒体库自动归档写库失败必须返回错误，实际=%v", err)
		}
		if got := bus.countEvents(domain.EventSubscribeComplete); got != 0 {
			t.Fatalf("媒体库自动归档失败不得广播 EventSubscribeComplete，实际=%d", got)
		}
		rem, gerr := faultRepo.GetSubscribe(ctx, subID)
		if gerr != nil || rem == nil {
			t.Fatalf("归档失败后订阅应保持活跃，实际 err=%v rem=%v", gerr, rem)
		}
	})
}
