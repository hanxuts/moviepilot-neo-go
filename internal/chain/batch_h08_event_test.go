package chain

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBatchH08_LOOP9_02_TransferEventPayloadPreservesZeroSeason(t *testing.T) {
	t.Run("TransferCompleteEventPayload_keeps_season_0", func(t *testing.T) {
		payload := TransferCompleteEventPayload{
			TransferID: 101,
			Title:      "SpecialAnime",
			MediaType:  domain.MediaTypeTV,
			Season:     0,
			Episodes:   []int{0, 1},
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("json.Marshal(TransferCompleteEventPayload) 失败: %v", err)
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("json.Decode 失败: %v", err)
		}
		val, exists := m["season"]
		if !exists {
			t.Fatalf("TransferCompleteEventPayload 序列化丢失 season=0 字段: %s", string(raw))
		}
		if num, ok := val.(json.Number); !ok || num.String() != "0" {
			t.Fatalf("season 字段应为 json.Number(\"0\")，实际 %T(%v)", val, val)
		}
	})

	t.Run("TransferFailedEventPayload_keeps_season_0", func(t *testing.T) {
		payload := TransferFailedEventPayload{
			TransferID: 102,
			Title:      "SpecialAnime",
			MediaType:  domain.MediaTypeTV,
			Season:     0,
			Episodes:   []int{0},
			SrcPath:    "/downloads/SpecialAnime.S00E00.mkv",
			Reason:     "target_io_error",
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("json.Marshal(TransferFailedEventPayload) 失败: %v", err)
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("json.Decode 失败: %v", err)
		}
		val, exists := m["season"]
		if !exists {
			t.Fatalf("TransferFailedEventPayload 序列化丢失 season=0 字段: %s", string(raw))
		}
		if num, ok := val.(json.Number); !ok || num.String() != "0" {
			t.Fatalf("season 字段应为 json.Number(\"0\")，实际 %T(%v)", val, val)
		}
	})
}
