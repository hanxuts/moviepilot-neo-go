package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestIssue159_SubscribeAddedSkipNotifyEndToEnd 端到端验证：
// 1. SkipNotify=true 建订时成功落库，EventSubscribeAdded 仍对其他监听者正常广播，但核心跳过 subscribeAdded 通知入队；
// 2. SkipNotify=false（默认）建订时正常推送 subscribeAdded 通知；
// 3. 对曾以 SkipNotify=true 创建的订阅发布 EventSubscribeComplete，后续生命周期通知不受影响。
func TestIssue159_SubscribeAddedSkipNotifyEndToEnd(t *testing.T) {
	ctx := context.Background()
	app, _, authReq, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	var (
		mu       sync.Mutex
		received []string
	)
	mockTG := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		received = append(received, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":159}}`))
	}))
	defer mockTG.Close()

	notifRes := authReq(http.MethodPost, "/api/v1/system/setting/Notifications", []map[string]any{
		{
			"name":    "TG-SkipNotify",
			"type":    "telegram",
			"enabled": true,
			"switchs": []string{"订阅"},
			"config": map[string]any{
				"TELEGRAM_TOKEN":        "159:DEMO_TOKEN",
				"TELEGRAM_CHAT_ID":      "999159",
				"TELEGRAM_API_URL":      mockTG.URL,
				"TELEGRAM_RICH_MESSAGE": false,
			},
		},
	})
	if notifRes.StatusCode != http.StatusOK {
		t.Fatalf("保存 Notifications 失败: %d", notifRes.StatusCode)
	}
	notifRes.Body.Close()

	waitUntil(t, 2*time.Second, "等待 TG-SkipNotify 通道加载", func() bool {
		for _, ch := range app.Notifier.Channels() {
			if ch == "tg-skipnotify" {
				return true
			}
		}
		return false
	})

	// 注册第三方业务监听者，验证 EventSubscribeAdded 未被阻断
	var (
		obsMu       sync.Mutex
		observedSub []*chain.SubscribeRecord
	)
	unsubObs := app.Bus.Subscribe(domain.EventSubscribeAdded, func(_ context.Context, ev domain.Event) {
		if sub, ok := ev.Payload.(*chain.SubscribeRecord); ok && sub != nil {
			cp := *sub
			obsMu.Lock()
			observedSub = append(observedSub, &cp)
			obsMu.Unlock()
		}
	})
	defer unsubObs()

	// 1. SkipNotify=true 新建订阅：落库成功 + 监听者收到事件 + 零核心通知
	silentSub := &chain.SubscribeRecord{
		Name:       "静默插件订阅样本",
		Year:       "2025",
		Type:       domain.MediaTypeMovie,
		TMDBID:     935901,
		Username:   "DemoPlugin",
		SkipNotify: true,
	}
	silentID, err := app.SubscribeChain.AddSubscribe(ctx, silentSub, true, false)
	if err != nil || silentID <= 0 {
		t.Fatalf("AddSubscribe(SkipNotify=true) 失败: id=%d err=%v", silentID, err)
	}

	// 短暂等待通知队列，确认不会发出任何 subscribeAdded 通知
	time.Sleep(250 * time.Millisecond)
	mu.Lock()
	silentNotifyCount := len(received)
	mu.Unlock()
	if silentNotifyCount != 0 {
		t.Fatalf("SkipNotify=true 不应触发 subscribeAdded 通知，实际收到 %d 条", silentNotifyCount)
	}

	// 2. SkipNotify=false（默认）新建订阅：正常推送 subscribeAdded 通知
	normalSub := &chain.SubscribeRecord{
		Name:     "正常默认订阅样本",
		Year:     "2025",
		Type:     domain.MediaTypeMovie,
		TMDBID:   935902,
		Username: "admin",
	}
	normalID, err := app.SubscribeChain.AddSubscribe(ctx, normalSub, true, false)
	if err != nil || normalID <= 0 {
		t.Fatalf("AddSubscribe(SkipNotify=false) 失败: id=%d err=%v", normalID, err)
	}

	waitUntil(t, 3*time.Second, "等待默认 subscribeAdded 通知送达", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(received) >= 1
	})

	// 3. 对静默建订的记录触发 EventSubscribeComplete：后续订阅完成通知不受 SkipNotify 影响
	app.Bus.Publish(ctx, domain.EventSubscribeComplete, &chain.SubscribeRecord{
		ID:         silentID,
		Name:       silentSub.Name,
		Year:       silentSub.Year,
		Type:       silentSub.Type,
		TMDBID:     silentSub.TMDBID,
		Username:   silentSub.Username,
		SkipNotify: true,
	})

	waitUntil(t, 3*time.Second, "等待 subscribeComplete 通知送达", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(received) >= 2
	})
	time.Sleep(150 * time.Millisecond)

	mu.Lock()
	allBodies := append([]string(nil), received...)
	mu.Unlock()
	joined := strings.Join(allBodies, "\n")

	if len(allBodies) != 2 {
		t.Fatalf("期望恰好收到 2 条通知（默认 subscribeAdded + subscribeComplete），实际=%d:\n%s", len(allBodies), joined)
	}
	if strings.Contains(allBodies[0], "静默插件订阅样本") || !strings.Contains(allBodies[0], "正常默认订阅样本") {
		t.Fatalf("第 1 条通知应为默认新增订阅通知，实际=%s", allBodies[0])
	}
	if !strings.Contains(allBodies[1], "静默插件订阅样本") || !strings.Contains(allBodies[1], "已完成订阅") {
		t.Fatalf("第 2 条通知应为订阅完成通知且不受 SkipNotify 影响，实际=%s", allBodies[1])
	}

	// 验证外部事件监听者收到了全部 2 次 EventSubscribeAdded 广播
	obsMu.Lock()
	obsLen := len(observedSub)
	obs0Skip := obsLen > 0 && observedSub[0].SkipNotify
	obs1Skip := obsLen > 1 && observedSub[1].SkipNotify
	obsMu.Unlock()
	if obsLen != 2 || !obs0Skip || obs1Skip {
		t.Fatalf("EventSubscribeAdded 应对其他监听者完整广播且保留 SkipNotify 标记，obsLen=%d obs0Skip=%v obs1Skip=%v", obsLen, obs0Skip, obs1Skip)
	}
}
