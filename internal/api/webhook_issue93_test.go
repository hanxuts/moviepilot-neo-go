package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
)

func TestAPIWebhook_Issue93_UnencodedFormJSON(t *testing.T) {
	bus := eventbus.New(16)
	defer bus.Close()

	gotCh := make(chan *mediaserver.WebhookEvent, 1)
	unsub := bus.Subscribe(domain.EventWebhookReceived, func(_ context.Context, ev domain.Event) {
		if wh, ok := ev.Payload.(*mediaserver.WebhookEvent); ok {
			select {
			case gotCh <- wh:
			default:
			}
		}
	})
	defer unsub()

	srv, _, _, _ := setupMediaServerFixesTestServer(t, nil, bus)
	handler := srv.Handler()

	t.Run("accepts unencoded single-field form json with valid token", func(t *testing.T) {
		body := `data={"Event":"playback.start","Item":{"Id":"fixture-1","Name":"100% Complete; A+B"}}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook?token=ms_fix_api_token", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rw := httptest.NewRecorder()
		handler.ServeHTTP(rw, req)
		if rw.Code != http.StatusOK {
			t.Fatalf("期望 200 OK，实际=%d body=%s", rw.Code, rw.Body.String())
		}

		select {
		case wh := <-gotCh:
			if wh.ItemID != "fixture-1" || wh.ItemName != "100% Complete; A+B" {
				t.Fatalf("事件总线收到的 WebhookEvent 字段异常: %+v", wh)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("超时未收到 EventWebhookReceived")
		}
	})

	t.Run("rejects malformed form with clear 400 error", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook?token=ms_fix_api_token", strings.NewReader(`data=%ZZ`))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rw := httptest.NewRecorder()
		handler.ServeHTTP(rw, req)
		if rw.Code != http.StatusBadRequest {
			t.Fatalf("期望 400 Bad Request，实际=%d body=%s", rw.Code, rw.Body.String())
		}
		if strings.Contains(rw.Body.String(), "invalid character 'd'") {
			t.Fatalf("不应返回误导性的 JSON 首字符错误: %s", rw.Body.String())
		}
	})

	t.Run("still enforces token auth", func(t *testing.T) {
		body := `data={"Event":"playback.start","Item":{"Id":"fixture-1","Name":"100% Complete; A+B"}}`
		req := httptest.NewRequest(http.MethodPost, "/api/v1/webhook", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rw := httptest.NewRecorder()
		handler.ServeHTTP(rw, req)
		if rw.Code != http.StatusUnauthorized {
			t.Fatalf("无 token 请求期望 401 Unauthorized，实际=%d body=%s", rw.Code, rw.Body.String())
		}
	})
}
