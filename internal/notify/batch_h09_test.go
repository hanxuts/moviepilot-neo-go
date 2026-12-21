package notify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBatchH09_Loop407_WeComPermanentErrorNoFallbackNoRetry(t *testing.T) {
	ctx := context.Background()

	// 1. 永久业务错误码（如 40003 invalid userid）：禁止降级双投，且 Dispatcher 绝不无效重试
	t.Run("permanent_errcode_no_fallback_no_retry", func(t *testing.T) {
		var sendCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/cgi-bin/gettoken":
				_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"tok-demo","expires_in":7200}`))
			case "/cgi-bin/message/send":
				sendCalls.Add(1)
				_, _ = w.Write([]byte(`{"errcode":40003,"errmsg":"invalid userid"}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		wc := NewWeComClient(WeComConfig{
			Name:       "wecom-loop407",
			CorpID:     "ww-example-corp",
			AppSecret:  "example-secret",
			AgentID:    10001,
			ProxyURL:   srv.URL,
			HTTPClient: srv.Client(),
		})
		disp := NewDispatcher(QueueOptions{
			Capacity:       8,
			MaxRetries:     2,
			BaseRetryDelay: time.Millisecond,
		})
		disp.Register(wc)

		_, err := disp.Send(ctx, domain.NotificationMessage{
			Channel: "wecom-loop407",
			Title:   "测试通知",
			Text:    "正文内容",
			Image:   "https://example.test/poster.jpg",
		})
		if err == nil {
			t.Fatal("errcode=40003 必须返回错误")
		}
		if got := sendCalls.Load(); got != 1 {
			t.Fatalf("永久业务码禁止双投且禁止队列重试，期望仅发送 1 次，实际=%d", got)
		}
		if retry, _ := disp.classifyRetry(err, 0); retry {
			t.Fatalf("永久业务码 classifyRetry 必须返回 false: err=%v", err)
		}
	})

	// 2. 限流（45009）与系统繁忙（-1）：单次 Send 禁止双投，但 classifyRetry 允许退避重试
	t.Run("rate_limit_and_busy_no_fallback_but_retryable", func(t *testing.T) {
		for _, tc := range []struct {
			code int
			msg  string
		}{
			{45009, "api freq out of limit"},
			{-1, "system busy"},
		} {
			var sendCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/cgi-bin/gettoken" {
					_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"tok-demo","expires_in":7200}`))
					return
				}
				sendCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{"errcode": tc.code, "errmsg": tc.msg})
			}))
			wc := NewWeComClient(WeComConfig{
				Name:       "wecom-retryable",
				CorpID:     "ww-example-corp",
				AppSecret:  "example-secret",
				AgentID:    10001,
				ProxyURL:   srv.URL,
				HTTPClient: srv.Client(),
			})
			_, err := wc.Send(ctx, domain.NotificationMessage{
				Title: "限流测试",
				Text:  "正文",
				Image: "https://example.test/poster.jpg",
			})
			srv.Close()
			if err == nil {
				t.Fatalf("errcode=%d 应返回错误", tc.code)
			}
			if got := sendCalls.Load(); got != 1 {
				t.Fatalf("errcode=%d 单次 Send 不得降级双投，实际发送=%d", tc.code, got)
			}
			disp := NewDispatcher(QueueOptions{BaseRetryDelay: time.Millisecond, MaxRetryDelay: time.Second})
			if retry, _ := disp.classifyRetry(err, 0); !retry {
				t.Fatalf("errcode=%d 应允许队列退避重试", tc.code)
			}
		}
	})

	// 3. 图文内容受限（如 45008）允许从 news 优雅降级为纯文本发送成功
	t.Run("news_format_error_fallbacks_to_text", func(t *testing.T) {
		var mu sync.Mutex
		var msgTypes []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/cgi-bin/gettoken" {
				_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","access_token":"tok-demo","expires_in":7200}`))
				return
			}
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			mt, _ := body["msgtype"].(string)
			mu.Lock()
			msgTypes = append(msgTypes, mt)
			mu.Unlock()
			if mt == "news" {
				_, _ = w.Write([]byte(`{"errcode":45008,"errmsg":"article size out of limit"}`))
				return
			}
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok","msgid":"wx-text-ok"}`))
		}))
		defer srv.Close()

		wc := NewWeComClient(WeComConfig{
			Name:       "wecom-fallback",
			CorpID:     "ww-example-corp",
			AppSecret:  "example-secret",
			AgentID:    10001,
			ProxyURL:   srv.URL,
			HTTPClient: srv.Client(),
		})
		id, err := wc.Send(ctx, domain.NotificationMessage{
			Title: "图文超限测试",
			Text:  "正文内容",
			Image: "https://example.test/poster.jpg",
		})
		if err != nil || id != "wx-text-ok" {
			t.Fatalf("期望图文超限后降级纯文本成功，实际 id=%q err=%v", id, err)
		}
		if strings.Join(msgTypes, ",") != "news,text" {
			t.Fatalf("期望发送序列 news,text，实际=%v", msgTypes)
		}
	})
}

func TestBatchH09_Loop408_PushPlusBizCodeNon200ReturnsError(t *testing.T) {
	ctx := context.Background()
	disp := NewDispatcher(QueueOptions{BaseRetryDelay: time.Millisecond, MaxRetryDelay: time.Second})
	secretToken := "example-pushplus-secret-tok"

	cases := []struct {
		name           string
		respBody       string
		wantErr        bool
		wantStatusCode int
		wantRetryable  bool
		wantID         string
	}{
		{
			name:           "http200_biz_code_900_invalid_token_redacted",
			respBody:       `{"code":900,"msg":"invalid token ` + secretToken + `","data":null}`,
			wantErr:        true,
			wantStatusCode: http.StatusBadRequest,
			wantRetryable:  false,
		},
		{
			name:           "http200_biz_code_903_rate_limit",
			respBody:       `{"code":903,"msg":"请求频率过高","data":null}`,
			wantErr:        true,
			wantStatusCode: http.StatusTooManyRequests,
			wantRetryable:  true,
		},
		{
			name:           "http200_biz_code_999_server_error",
			respBody:       `{"code":999,"msg":"server busy","data":null}`,
			wantErr:        true,
			wantStatusCode: http.StatusBadGateway,
			wantRetryable:  true,
		},
		{
			name:     "http200_biz_code_string_200_success",
			respBody: `{"code":"200","msg":"请求成功","data":"pp-seq-408"}`,
			wantErr:  false,
			wantID:   "pp-seq-408",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(tc.respBody))
			}))
			defer srv.Close()

			cli := NewAppPushClient(AppPushConfig{
				Name:                "pushplus-test",
				Provider:            AppPushProviderPushPlus,
				ServerURL:           srv.URL + "/send",
				TokenOrKey:          secretToken,
				AllowPrivateNetwork: true,
				HTTPClient:          srv.Client(),
			})
			id, err := cli.Send(ctx, domain.NotificationMessage{Title: "标题", Text: "正文"})
			if !tc.wantErr {
				if err != nil || id != tc.wantID {
					t.Fatalf("期望成功 id=%q，实际 id=%q err=%v", tc.wantID, id, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("期望返回错误，实际 err=nil")
			}
			if strings.Contains(err.Error(), secretToken) {
				t.Fatalf("错误文案泄露 PushPlus token: %v", err)
			}
			var se *HTTPStatusError
			if !errors.As(err, &se) || se.StatusCode != tc.wantStatusCode {
				t.Fatalf("期望 HTTPStatusError(code=%d)，实际=%v", tc.wantStatusCode, err)
			}
			if retry, _ := disp.classifyRetry(err, 0); retry != tc.wantRetryable {
				t.Fatalf("classifyRetry 期望 %v，实际 %v (err=%v)", tc.wantRetryable, retry, err)
			}
		})
	}
}

func TestBatchH09_Loop409_TelegramUTF16SplittingAndCaptionCheck(t *testing.T) {
	// 1. 2100 个 🎬 = 2100 runes = 4200 UTF-16 code units，必须切分为 >= 2 段且每段 <= 3900 UTF-16
	emojiText := strings.Repeat("🎬", 2100)
	chunks := SplitRichHTMLBalanced(emojiText, TelegramLegacyMaxChars)
	if len(chunks) < 2 {
		t.Fatalf("2100 个 Emoji（4200 UTF-16 码元）必须拆分为多段，实际 len=%d", len(chunks))
	}
	for i, ch := range chunks {
		if n := telegramUTF16Len(ch); n > TelegramLegacyMaxChars {
			t.Fatalf("HTML 分段[%d] 超出 %d UTF-16 码元上限: %d", i, TelegramLegacyMaxChars, n)
		}
	}

	// 2. HTML 嵌套标签 + Emoji 混合切分：每段 <= limit 且保持标签闭合
	nestedHTML := "<b>" + strings.Repeat("🔥影视入库通知 ", 30) + "</b>"
	nestedChunks := SplitRichHTMLBalanced(nestedHTML, 64)
	if len(nestedChunks) < 2 {
		t.Fatalf("嵌套 HTML 应拆分多段，实际=%d", len(nestedChunks))
	}
	for i, ch := range nestedChunks {
		if n := telegramUTF16Len(ch); n > 64 {
			t.Fatalf("嵌套 HTML 分段[%d] 超出 64 UTF-16 码元: %d (%q)", i, n, ch)
		}
		if strings.Count(ch, "<b>") != strings.Count(ch, "</b>") {
			t.Fatalf("嵌套 HTML 分段[%d] 标签不平衡: %q", i, ch)
		}
	}

	// 3. 含 Emoji 的代码块 Markdown 切分：每段严格 <= maxChars 且围栏成对
	mdCode := "```txt\n" + strings.Repeat("🚀", 80) + "\n```"
	mdChunks := SplitRichMarkdownBalanced(mdCode, 50)
	if len(mdChunks) < 4 {
		t.Fatalf("Markdown 代码块 80 个 Emoji (160 UTF-16) 应拆分 >=4 段，实际=%d", len(mdChunks))
	}
	for i, ch := range mdChunks {
		if n := telegramUTF16Len(ch); n > 50 {
			t.Fatalf("Markdown 分段[%d] 超出 50 UTF-16 码元: %d (%q)", i, n, ch)
		}
		if strings.Count(ch, "```")%2 != 0 {
			t.Fatalf("Markdown 分段[%d] 代码围栏未成对闭合: %q", i, ch)
		}
	}

	// 4. 端到端 Telegram sendPhoto caption UTF-16 校验：600 个 🎬 = 1200 UTF-16 > 1024，必须分片且首段 caption <= 1024 UTF-16
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F'})
	}))
	defer imgSrv.Close()

	var (
		mu           sync.Mutex
		photoCaption string
		msgTexts     []string
	)
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/sendPhoto") {
			if err := r.ParseMultipartForm(4 << 20); err == nil {
				mu.Lock()
				photoCaption = r.FormValue("caption")
				mu.Unlock()
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":501}}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/sendMessage") {
			var payload map[string]any
			_ = json.NewDecoder(r.Body).Decode(&payload)
			mu.Lock()
			msgTexts = append(msgTexts, payload["text"].(string))
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":502}}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer tgSrv.Close()

	tg := NewTelegramClient(TelegramConfig{
		Name:               "tg-utf16",
		BotToken:           "100000:EXAMPLE_UTF16_TOKEN",
		DefaultChatID:      "20001",
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: false,
		AllowPrivateCover:  true,
		HTTPClient:         tgSrv.Client(),
	})
	_, err := tg.Send(context.Background(), domain.NotificationMessage{
		Title: "🎬 海报标题",
		Text:  strings.Repeat("🎬", 600),
		Image: imgSrv.URL + "/poster.jpg",
	})
	if err != nil {
		t.Fatalf("含大量 Emoji 的 sendPhoto + 续段发送失败: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if photoCaption == "" || telegramUTF16Len(photoCaption) > 1024 {
		t.Fatalf("sendPhoto caption 超出 1024 UTF-16 码元上限或为空: utf16=%d", telegramUTF16Len(photoCaption))
	}
	if len(msgTexts) == 0 {
		t.Fatalf("600 个 Emoji（1200 UTF-16）超过 caption 上限，应发送后续 sendMessage 分片")
	}
	for i, txt := range msgTexts {
		if n := telegramUTF16Len(txt); n > 4096 {
			t.Fatalf("后续 sendMessage[%d] 超出 4096 UTF-16 码元: %d", i, n)
		}
	}
}
