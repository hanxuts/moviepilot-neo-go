package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

type tgTestEventBus struct {
	mu     sync.Mutex
	events []string
}

func (b *tgTestEventBus) Publish(_ context.Context, topic domain.EventType, _ any) {
	b.mu.Lock()
	b.events = append(b.events, string(topic))
	b.mu.Unlock()
}

func (b *tgTestEventBus) DispatchChain(_ context.Context, topic domain.EventType, _ any) (*domain.ChainEvent, error) {
	b.mu.Lock()
	b.events = append(b.events, string(topic))
	b.mu.Unlock()
	return &domain.ChainEvent{Type: topic}, nil
}

func (b *tgTestEventBus) Count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.events)
}

func TestBatchH09_Loop404_TelegramCallbackAdminAuthorization(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "loop404_tg.db")})
	if err != nil {
		t.Fatalf("打开测试 DB 失败: %v", err)
	}
	defer database.Close()

	subRepo := chain.NewDBSubscribeRepository(database)
	subID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:         "Demo Auth Show",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       404001,
		Season:       1,
		TotalEpisode: 12,
		LackEpisode:  2,
		State:        "R",
		Username:     "admin",
	})
	if err != nil {
		t.Fatalf("预置订阅失败: %v", err)
	}
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{Repo: subRepo})

	mockDL := &tgMockDownloader{
		name: "MainDL",
		torrents: []downloader.TorrentItem{
			{Hash: "abcdef1234567890abcdef1234567890abcdef12", Name: "Demo.2025.1080p.mkv", Progress: 50, Size: 1 << 30, IsPaused: false},
		},
	}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "MainDL", Type: downloader.TypeQBittorrent, Enabled: true, Default: true}, mockDL)

	confirmStore := mediaserver.NewMemoryDeleteConfirmStore()
	recID, err := confirmStore.Create(ctx, &mediaserver.DeleteConfirmRecord{
		ServerName: "EmbyDemo",
		ItemID:     "item-404",
		ItemName:   "Demo Movie",
		ItemPath:   "/media/demo/demo.strm",
		Status:     "pending",
	})
	if err != nil {
		t.Fatalf("创建删片确认记录失败: %v", err)
	}
	webhookProc := &mediaserver.WebhookProcessor{ConfirmStore: confirmStore}
	bus := &tgTestEventBus{}

	var (
		mu      sync.Mutex
		answers []map[string]any
	)
	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		method := parts[len(parts)-1]
		if method == "answerCallbackQuery" {
			mu.Lock()
			answers = append(answers, payload)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":99}}`))
	}))
	defer tgSrv.Close()

	tgCli := notify.NewTelegramClient(notify.TelegramConfig{
		Name:               "telegram",
		BotToken:           "100000:EXAMPLE_TEST_TOKEN",
		DefaultChatID:      "10001",
		AllowedChatIDs:     []string{"10001"},
		AllowedUserIDs:     []string{"10001", "20002"},
		AdminUserIDs:       []string{"10001"},
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: false,
		HTTPClient:         tgSrv.Client(),
	})

	handler := NewTelegramBotHandler(TelegramBotDeps{
		ClientProvider: func() *notify.TelegramClient { return tgCli },
		DB:             database,
		Bus:            bus,
		WebhookProc:    webhookProc,
		Downloader:     dlMgr,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
		Superuser:      "admin",
	})

	lastAnswer := func() map[string]any {
		mu.Lock()
		defer mu.Unlock()
		if len(answers) == 0 {
			return nil
		}
		return answers[len(answers)-1]
	}

	dispatchCB := func(uid int64, user string, cbData string) {
		t.Helper()
		if err := tgCli.DispatchUpdate(ctx, notify.TelegramUpdate{
			UpdateID: uid,
			CallbackQuery: &notify.TelegramCallbackQuery{
				ID:      fmt.Sprintf("cb-%d", uid),
				From:    notify.TelegramUser{ID: uid, Username: user},
				Message: &notify.TelegramMessage{MessageID: 88, Chat: notify.TelegramChat{ID: 10001, Type: "group"}},
				Data:    cbData,
			},
		}, *handler); err != nil {
			t.Fatalf("回调 %s 分发异常: %v", cbData, err)
		}
	}

	// 非管理员（20002）触发 7 类管理/高危回调全部拦截且零副作用
	blockedCases := []string{
		fmt.Sprintf("emby_del:%d:reject", recID),
		fmt.Sprintf("del:cancel:%d", recID),
		"req:approve:req-404",
		"tg_dl:pause:0:abcdef123456",
		"tg_dl:pause_all",
		fmt.Sprintf("tg_sub:toggle:%d:1", subID),
		fmt.Sprintf("tg_sub:search:%d:1", subID),
		"tg_add:m:693134:0",
	}
	for idx, cbData := range blockedCases {
		dispatchCB(20002, "guest", cbData)
		ans := lastAnswer()
		if ans == nil || ans["show_alert"] != true || !strings.Contains(fmt.Sprint(ans["text"]), "仅管理员") {
			t.Fatalf("case[%d] %s 应拦截非管理员并返回 show_alert=true，实际=%+v", idx, cbData, ans)
		}
	}

	// 验证全部零副作用
	if rec, _ := confirmStore.GetByID(ctx, recID); rec == nil || rec.Status != "pending" {
		t.Fatalf("非管理员不应修改删片确认状态，实际=%+v", rec)
	}
	if bus.Count() != 0 {
		t.Fatalf("非管理员求片审批不应广播事件，实际=%d", bus.Count())
	}
	if mockDL.torrents[0].IsPaused {
		t.Fatalf("非管理员不应暂停下载任务")
	}
	if sub, _ := subRepo.GetSubscribe(ctx, subID); sub == nil || sub.State != "R" {
		t.Fatalf("非管理员不应修改订阅状态，实际=%+v", sub)
	}
	if subs, _ := subRepo.ListAllSubscribes(ctx); len(subs) != 1 {
		t.Fatalf("非管理员不应一键添加订阅，实际订阅数=%d", len(subs))
	}

	// 非管理员只读刷新 tg_dl:refresh 仍可正常放行
	dispatchCB(20002, "guest", "tg_dl:refresh")
	if ans := lastAnswer(); ans == nil || strings.Contains(fmt.Sprint(ans["text"]), "仅管理员") {
		t.Fatalf("只读 tg_dl:refresh 不应被管理员校验拦截，实际=%+v", ans)
	}

	// 管理员（10001）执行审批、删片拒绝与暂停订阅均正常放行生效
	dispatchCB(10001, "owner", "req:approve:req-404")
	if bus.Count() != 1 {
		t.Fatalf("管理员求片审批应广播事件，实际=%d", bus.Count())
	}
	dispatchCB(10001, "owner", fmt.Sprintf("emby_del:%d:reject", recID))
	if rec, _ := confirmStore.GetByID(ctx, recID); rec == nil || rec.Status != "rejected" {
		t.Fatalf("管理员拒绝删片确认应更新为 rejected，实际=%+v", rec)
	}
	dispatchCB(10001, "owner", fmt.Sprintf("tg_sub:toggle:%d:1", subID))
	if sub, _ := subRepo.GetSubscribe(ctx, subID); sub == nil || sub.State != "S" {
		t.Fatalf("管理员暂停订阅应生效，实际=%+v", sub)
	}
}

func TestBatchH09_Loop406_TelegramSubFilterShortKeyAndBounds(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "loop406_tg.db")})
	if err != nil {
		t.Fatalf("打开测试 DB 失败: %v", err)
	}
	defer database.Close()

	subRepo := chain.NewDBSubscribeRepository(database)
	longKeyword := "超长中文筛选关键词用于验证回调数据严格不超过六十四字节上限防溢出回归用例"
	if len(longKeyword) <= 64 {
		t.Fatalf("测试前置条件错误：longKeyword 字节数应 > 64，实际=%d", len(longKeyword))
	}
	for i := 1; i <= 7; i++ {
		if _, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
			Name:     fmt.Sprintf("%s-第%d部", longKeyword, i),
			Year:     "2025",
			Type:     domain.MediaTypeTV,
			TMDBID:   406000 + i,
			Season:   1,
			State:    "R",
			Username: "admin",
		}); err != nil {
			t.Fatalf("创建匹配订阅失败: %v", err)
		}
	}
	for i := 1; i <= 3; i++ {
		if _, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
			Name:     fmt.Sprintf("无关剧集-%d", i),
			Year:     "2025",
			Type:     domain.MediaTypeTV,
			TMDBID:   406900 + i,
			Season:   1,
			State:    "R",
			Username: "admin",
		}); err != nil {
			t.Fatalf("创建无关订阅失败: %v", err)
		}
	}

	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	rt := &tgBotRuntime{
		deps: TelegramBotDeps{SubscribeRepo: subRepo},
		nowFn: func() time.Time {
			return now
		},
	}

	// 1. 生成筛选视图并验证全部按钮 callback_data <= 64 字节
	view1 := rt.buildSubscribesView(ctx, 1, longKeyword, true)
	if !strings.Contains(view1.Text, "筛选「"+longKeyword+"」 · 7 条") {
		t.Fatalf("第 1 页应命中 7 条筛选结果，实际=%s", view1.Text)
	}
	var nextCB, detailCB string
	for _, row := range view1.Buttons {
		for _, btn := range row {
			if len(btn.CallbackData) > 64 {
				t.Fatalf("按钮 %q callback_data 超出 64 字节 (%dB): %q", btn.Text, len(btn.CallbackData), btn.CallbackData)
			}
			if strings.HasPrefix(btn.CallbackData, "tg_sub:page:2:") {
				nextCB = btn.CallbackData
			}
			if detailCB == "" && strings.HasPrefix(btn.CallbackData, "tg_sub:detail:") {
				detailCB = btn.CallbackData
			}
		}
	}
	if nextCB == "" || detailCB == "" {
		t.Fatalf("期望生成带短键的翻页与详情按钮，实际 buttons=%+v", view1.Buttons)
	}

	// 2. 点击下一页：保留长筛选关键词，只展示剩余 2 条而非全部 10 条
	adminUser := &notify.TelegramUser{ID: 10001, Username: "owner"}
	page2Resp, err := rt.handleSubscribeCallback(ctx, nextCB, adminUser)
	if err != nil || page2Resp == nil {
		t.Fatalf("翻页回调失败: %v", err)
	}
	if !strings.Contains(page2Resp.UpdatedText, "筛选「"+longKeyword+"」 · 7 条") || strings.Contains(page2Resp.UpdatedText, "无关剧集") {
		t.Fatalf("第 2 页丢失筛选关键词或混入无关订阅: %s", page2Resp.UpdatedText)
	}

	// 3. 进入详情 -> 验证详情页所有按钮 <= 64B -> 返回列表依然保留筛选词
	detailResp, err := rt.handleSubscribeCallback(ctx, detailCB, adminUser)
	if err != nil || detailResp == nil {
		t.Fatalf("详情回调失败: %v", err)
	}
	var backCB string
	for _, row := range detailResp.Buttons {
		for _, btn := range row {
			if len(btn.CallbackData) > 64 {
				t.Fatalf("详情按钮 %q callback_data 超出 64 字节 (%dB): %q", btn.Text, len(btn.CallbackData), btn.CallbackData)
			}
			if strings.HasPrefix(btn.CallbackData, "tg_sub:page:1:") {
				backCB = btn.CallbackData
			}
		}
	}
	if backCB == "" {
		t.Fatalf("详情页返回列表按钮未携带筛选短键: %+v", detailResp.Buttons)
	}
	backResp, err := rt.handleSubscribeCallback(ctx, backCB, adminUser)
	if err != nil || backResp == nil || !strings.Contains(backResp.UpdatedText, "筛选「"+longKeyword+"」 · 7 条") {
		t.Fatalf("从详情页返回列表后丢失筛选关键词: %+v err=%v", backResp, err)
	}

	// 4. 验证容量上限（防内存泄漏）与 TTL 过期淘汰
	for i := 0; i < tgSubFilterMaxEntries+50; i++ {
		now = now.Add(time.Second)
		k := rt.storeSubFilterKey(fmt.Sprintf("kw-bound-%d", i))
		if len(k) == 0 || len(k) > 16 {
			t.Fatalf("生成的短键长度异常: %q", k)
		}
	}
	rt.subFilterMu.Lock()
	mapSize := len(rt.subFilters)
	rt.subFilterMu.Unlock()
	if mapSize > tgSubFilterMaxEntries {
		t.Fatalf("短键缓存超出容量上限 %d，实际=%d", tgSubFilterMaxEntries, mapSize)
	}

	freshKey := rt.storeSubFilterKey("ttl-check-keyword")
	if got := rt.lookupSubFilterKey(freshKey); got != "ttl-check-keyword" {
		t.Fatalf("未过期短键查询失败: got=%q", got)
	}
	now = now.Add(tgSubFilterTTL + time.Minute)
	if got := rt.lookupSubFilterKey(freshKey); got != "" {
		t.Fatalf("过期短键应返回空串，实际=%q", got)
	}
}
