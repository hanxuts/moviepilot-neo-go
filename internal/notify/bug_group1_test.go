package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// BUG-093: Telegram 入站消息与回调强制白名单校验，陌生用户不得触发 OnIngestLink 或任何业务回调。
func TestBug093_TelegramWhitelistBlocksStrangerIngestAndCallback(t *testing.T) {
	ctx := context.Background()
	tg := NewTelegramClient(TelegramConfig{
		BotToken:      "123456:TEST",
		DefaultChatID: "111111",
		WebhookSecret: "sec-93",
	})

	ingestCalled := false
	cbCalled := false
	handler := TelegramInteractionHandler{
		OnIngestLink: func(_ context.Context, _ IngestEvent) error {
			ingestCalled = true
			return nil
		},
		OnRequestApproval: func(_ context.Context, _ RequestApprovalEvent) (*CallbackResponse, error) {
			cbCalled = true
			return &CallbackResponse{ToastText: "ok"}, nil
		},
	}

	// 1. 陌生人 from=999999 / chat=888888 发送磁力链接必须拒绝
	strangerMsg, _ := json.Marshal(TelegramUpdate{
		UpdateID: 1,
		Message: &TelegramMessage{
			MessageID: 10,
			From:      &TelegramUser{ID: 999999, Username: "stranger"},
			Chat:      TelegramChat{ID: 888888, Type: "private"},
			Text:      "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		},
	})
	if err := tg.HandleVerifiedWebhookUpdate(ctx, strangerMsg, handler); !errors.Is(err, ErrUnauthorizedTelegramSender) {
		t.Fatalf("陌生人入库消息必须返回 ErrUnauthorizedTelegramSender，实际 err=%v", err)
	}
	if ingestCalled {
		t.Fatal("陌生人绝不能触发 OnIngestLink")
	}

	// 2. 私聊伪造 chat=111111 但 from=999999 同样必须拒绝
	spoofMsg, _ := json.Marshal(TelegramUpdate{
		UpdateID: 2,
		Message: &TelegramMessage{
			MessageID: 11,
			From:      &TelegramUser{ID: 999999},
			Chat:      TelegramChat{ID: 111111, Type: "private"},
			Text:      "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		},
	})
	if err := tg.HandleVerifiedWebhookUpdate(ctx, spoofMsg, handler); !errors.Is(err, ErrUnauthorizedTelegramSender) {
		t.Fatalf("私聊伪造 from.id 必须被拒绝，实际 err=%v", err)
	}
	if ingestCalled {
		t.Fatal("私聊伪造 from.id 绝不能触发 OnIngestLink")
	}

	// 3. 陌生人触发 inline callback 必须拒绝
	strangerCB, _ := json.Marshal(TelegramUpdate{
		UpdateID: 3,
		CallbackQuery: &TelegramCallbackQuery{
			ID:      "cb-stranger",
			From:    TelegramUser{ID: 999999},
			Message: &TelegramMessage{MessageID: 12, Chat: TelegramChat{ID: 888888, Type: "private"}},
			Data:    "req:approve:item-1",
		},
	})
	if err := tg.HandleVerifiedWebhookUpdate(ctx, strangerCB, handler); !errors.Is(err, ErrUnauthorizedTelegramSender) {
		t.Fatalf("陌生人回调必须被拒绝，实际 err=%v", err)
	}
	if cbCalled {
		t.Fatal("陌生人绝不能触发 OnRequestApproval")
	}

	// 4. 未配置任何 chat_id / allowed_users / admins 时必须 fail-closed 拒绝
	noListTG := NewTelegramClient(TelegramConfig{BotToken: "123456:TEST"})
	if err := noListTG.HandleVerifiedWebhookUpdate(ctx, strangerMsg, handler); !errors.Is(err, ErrUnauthorizedTelegramSender) {
		t.Fatalf("空白名单必须 fail-closed 拒绝，实际 err=%v", err)
	}

	// 5. 白名单合法发送者应正常通过
	allowedMsg, _ := json.Marshal(TelegramUpdate{
		UpdateID: 4,
		Message: &TelegramMessage{
			MessageID: 13,
			From:      &TelegramUser{ID: 111111, Username: "owner"},
			Chat:      TelegramChat{ID: 111111, Type: "private"},
			Text:      "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		},
	})
	if err := tg.HandleVerifiedWebhookUpdate(ctx, allowedMsg, handler); err != nil || !ingestCalled {
		t.Fatalf("白名单发送者应正常放行: err=%v ingestCalled=%v", err, ingestCalled)
	}
}

// BUG-141: 429 Retry-After 严禁被 MaxRetryDelay 向下截断。
func TestBug141_RetryAfterNotTruncatedByMaxRetryDelay(t *testing.T) {
	var timestamps []time.Time
	drv := &mockFlakyDriver{
		name: "rate-limited",
		sendFn: func(_ context.Context, _ domain.NotificationMessage) (string, error) {
			timestamps = append(timestamps, time.Now())
			if len(timestamps) == 1 {
				return "", &HTTPStatusError{
					Channel:    "rate-limited",
					StatusCode: http.StatusTooManyRequests,
					RetryAfter: 80 * time.Millisecond,
				}
			}
			return "ok-id", nil
		},
	}
	disp := NewDispatcher(QueueOptions{
		MaxRetries:     2,
		BaseRetryDelay: 2 * time.Millisecond,
		MaxRetryDelay:  5 * time.Millisecond, // 远小于服务端 Retry-After=80ms
	})
	disp.Register(drv)

	id, err := disp.Send(context.Background(), domain.NotificationMessage{Channel: "rate-limited", Title: "t"})
	if err != nil || id != "ok-id" {
		t.Fatalf("429 重试应成功: id=%q err=%v", id, err)
	}
	if len(timestamps) != 2 {
		t.Fatalf("期望 2 次发送，实际=%d", len(timestamps))
	}
	gap := timestamps[1].Sub(timestamps[0])
	if gap < 70*time.Millisecond {
		t.Fatalf("Retry-After=80ms 被 MaxRetryDelay=5ms 错误截断，实际间隔=%v", gap)
	}
}

// BUG-194: Jinja 沙箱审计与渲染统一支持 dict.items() 与 str.rsplit()。
func TestBug194_JinjaSupportsItemsAndRsplit(t *testing.T) {
	tplItems := `{% for k, v in data.items() %}{{ k }}={{ v }};{% endfor %}`
	if diags := AuditJinjaTemplate(tplItems); len(diags) > 0 {
		t.Fatalf("data.items() 审计应无诊断，实际 diags=%+v", diags)
	}
	out, err := RenderJinjaTemplate(tplItems, map[string]any{
		"data": map[string]any{"b": "2", "a": "1"},
	})
	if err != nil {
		t.Fatalf("data.items() 渲染失败: %v", err)
	}
	if out != "a=1;b=2;" {
		t.Fatalf("data.items() 渲染结果异常: got=%q want=%q", out, "a=1;b=2;")
	}

	tplRsplit := `{{ path.rsplit("/", 1)[1] }}|{{ path.rsplit("/", 1)[0] }}`
	if diags := AuditJinjaTemplate(tplRsplit); len(diags) > 0 {
		t.Fatalf("str.rsplit() 审计应无诊断，实际 diags=%+v", diags)
	}
	out2, err := RenderJinjaTemplate(tplRsplit, map[string]any{"path": "/media/movies/Fight.Club.mkv"})
	if err != nil {
		t.Fatalf("str.rsplit() 渲染失败: %v", err)
	}
	if out2 != "Fight.Club.mkv|/media/movies" {
		t.Fatalf("str.rsplit() 渲染结果异常: got=%q", out2)
	}
}

// BUG-195: Jinja 单表达式/末次打印超过 64KB (65536 字节) 必须返回 ErrTemplateOutputTooLarge。
func TestBug195_JinjaOutputLimitEnforcedStrictlyOnSingleExpression(t *testing.T) {
	seg := strings.Repeat("A", 4096)
	parts := make([]string, 17)
	for i := range parts {
		parts[i] = "seg"
	}
	tpl := "{{ " + strings.Join(parts, " ~ ") + " }}"
	out, err := RenderJinjaTemplate(tpl, map[string]any{"seg": seg})
	if !errors.Is(err, ErrTemplateOutputTooLarge) {
		t.Fatalf("17x4096=69632 字节输出必须触发 ErrTemplateOutputTooLarge，实际 err=%v len=%d", err, len(out))
	}

	// 恰好 64KB (16x4096 = 65536) 应允许通过
	tpl64k := "{{ " + strings.Join(parts[:16], " ~ ") + " }}"
	out64k, err := RenderJinjaTemplate(tpl64k, map[string]any{"seg": seg})
	if err != nil || len(out64k) != TemplateMaxOutputLength {
		t.Fatalf("恰好 65536 字节输出应通过: err=%v len=%d", err, len(out64k))
	}
}

// BUG-196: AppPush 自定义小写 authorization 头必须稳定优先生效，绝不与 TokenOrKey 随机互相覆盖。
func TestBug196_AppPushAuthorizationHeaderCaseInsensitiveDeterministic(t *testing.T) {
	var (
		mu       sync.Mutex
		gotAuths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotAuths = append(gotAuths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"1"}`))
	}))
	defer srv.Close()

	cli := NewAppPushClient(AppPushConfig{
		Name:                "wh-auth",
		Provider:            AppPushProviderWebhook,
		ServerURL:           srv.URL,
		TokenOrKey:          "BearerFromToken",
		Headers:             map[string]string{"authorization": "CustomHeaderToken"},
		AllowPrivateNetwork: true,
		HTTPClient:          srv.Client(),
	})

	for i := 0; i < 50; i++ {
		if _, err := cli.Send(context.Background(), domain.NotificationMessage{Title: "t", Text: "b"}); err != nil {
			t.Fatalf("第 %d 次发送失败: %v", i, err)
		}
	}
	for i, got := range gotAuths {
		if got != "CustomHeaderToken" {
			t.Fatalf("第 %d 次请求 Authorization 头被随机覆盖: got=%q want=%q", i, got, "CustomHeaderToken")
		}
	}
}

// BUG-197: 企业微信超长空白行切分绝不生成空分片。
func TestBug197_WeComSplitSkipsEmptyChunksOnLongWhitespaceLine(t *testing.T) {
	text := "文字A\n" + strings.Repeat(" ", 2050) + "\n文字B"
	chunks := splitUTF8ByBytes(text, weComTextMaxBytes)
	if len(chunks) == 0 {
		t.Fatal("splitUTF8ByBytes 不应返回空切片")
	}
	for i, ch := range chunks {
		if strings.TrimSpace(ch) == "" {
			t.Fatalf("第 %d 个分片为空字符串: %#v", i, chunks)
		}
	}
	joined := strings.Join(chunks, "\n")
	if !strings.Contains(joined, "文字A") || !strings.Contains(joined, "文字B") {
		t.Fatalf("切分后丢失有效文本: %#v", chunks)
	}
}
