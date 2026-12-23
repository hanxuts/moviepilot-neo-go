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

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
)

type issue266TGHarness struct {
	t           *testing.T
	ctx         context.Context
	db          *db.DB
	cfgMgr      *config.Manager
	subRepo     *chain.DBSubscribeRepository
	subChain    *chain.SubscribeChain
	tgCli       *notify.TelegramClient
	handler     *notify.TelegramInteractionHandler
	callsMu     sync.Mutex
	calls       []tgMockCall
	queryMu     sync.Mutex
	tmdbQueries []string
	doubanQ     []string
}

func newIssue266TGHarness(t *testing.T, recognizeSource string, tmdbHandler, doubanHandler http.HandlerFunc) *issue266TGHarness {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "issue266_tg.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("打开测试 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	boot := &config.BootstrapConfig{
		ConfigDir:    tmpDir,
		DBType:       "sqlite",
		DBSQLitePath: dbPath,
		Superuser:    "admin",
	}
	cfgMgr := config.NewManager(boot, database)
	if strings.TrimSpace(recognizeSource) != "" {
		if err := database.SetConfig(ctx, "RECOGNIZE_SOURCE", recognizeSource); err != nil {
			t.Fatalf("写入 RECOGNIZE_SOURCE 失败: %v", err)
		}
	}

	h := &issue266TGHarness{
		t:      t,
		ctx:    ctx,
		db:     database,
		cfgMgr: cfgMgr,
	}

	var tmdbCli *metadata.TMDBClient
	if tmdbHandler != nil {
		tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if q := strings.TrimSpace(r.URL.Query().Get("query")); q != "" {
				h.queryMu.Lock()
				h.tmdbQueries = append(h.tmdbQueries, q)
				h.queryMu.Unlock()
			}
			tmdbHandler(w, r)
		}))
		t.Cleanup(tmdbSrv.Close)
		tmdbCli = metadata.NewTMDBClient(metadata.TMDBConfig{
			APIKeyOrToken: "issue266-test-tmdb-key",
			BaseURL:       tmdbSrv.URL + "/3",
			HTTPClient:    tmdbSrv.Client(),
		})
	}

	var doubanCli *metadata.DoubanClient
	if doubanHandler != nil {
		doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
				h.queryMu.Lock()
				h.doubanQ = append(h.doubanQ, q)
				h.queryMu.Unlock()
			}
			doubanHandler(w, r)
		}))
		t.Cleanup(doubanSrv.Close)
		doubanCli = metadata.NewDoubanClient(metadata.DoubanConfig{
			RexxarBaseURL: doubanSrv.URL + "/rexxar",
			WebBaseURL:    doubanSrv.URL + "/web",
			HTTPClient:    doubanSrv.Client(),
		})
	}

	metaAgg := metadata.NewAggregator(metadata.AggregatorConfig{
		TMDB:   tmdbCli,
		Douban: doubanCli,
	})
	metaGW := chain.NewMetadataAggregatorAdapter(metaAgg, tmdbCli)
	mediaChain := chain.NewMediaChain(nil, metaGW)

	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo: subRepo,
	})
	h.subRepo = subRepo
	h.subChain = subChain

	tgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var payload map[string]any
		_ = json.Unmarshal(raw, &payload)
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		method := parts[len(parts)-1]
		h.callsMu.Lock()
		h.calls = append(h.calls, tgMockCall{Method: method, Payload: payload})
		h.callsMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":66}}`))
	}))
	t.Cleanup(tgSrv.Close)

	tgCli := notify.NewTelegramClient(notify.TelegramConfig{
		Name:               "telegram",
		BotToken:           "266000:TEST_TOKEN",
		DefaultChatID:      "10001",
		AllowedChatIDs:     []string{"10001"},
		AllowedUserIDs:     []string{"10001"},
		AdminUserIDs:       []string{"10001"},
		APIBaseURL:         tgSrv.URL,
		RichMessageEnabled: false,
		HTTPClient:         tgSrv.Client(),
	})
	h.tgCli = tgCli
	h.handler = NewTelegramBotHandler(TelegramBotDeps{
		ClientProvider: func() *notify.TelegramClient { return tgCli },
		DB:             database,
		Config:         cfgMgr,
		Metadata:       metaAgg,
		MediaChain:     mediaChain,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
		Superuser:      "admin",
	})
	return h
}

func (h *issue266TGHarness) sendText(updateID int64, text string) {
	h.t.Helper()
	if err := h.tgCli.DispatchUpdate(h.ctx, notify.TelegramUpdate{
		UpdateID: updateID,
		Message: &notify.TelegramMessage{
			MessageID: updateID,
			Chat:      notify.TelegramChat{ID: 10001, Type: "private"},
			From:      &notify.TelegramUser{ID: 10001, Username: "owner"},
			Text:      text,
		},
	}, *h.handler); err != nil {
		h.t.Fatalf("发送文本 %q 失败: %v", text, err)
	}
}

func (h *issue266TGHarness) sendCallback(updateID int64, data string) {
	h.t.Helper()
	if err := h.tgCli.DispatchUpdate(h.ctx, notify.TelegramUpdate{
		UpdateID: updateID,
		CallbackQuery: &notify.TelegramCallbackQuery{
			ID:      fmt.Sprintf("cb-%d", updateID),
			From:    notify.TelegramUser{ID: 10001, Username: "owner"},
			Message: &notify.TelegramMessage{MessageID: 66, Chat: notify.TelegramChat{ID: 10001, Type: "private"}},
			Data:    data,
		},
	}, *h.handler); err != nil {
		h.t.Fatalf("发送回调 %q 失败: %v", data, err)
	}
}

func (h *issue266TGHarness) lastCall(method string) *tgMockCall {
	h.callsMu.Lock()
	defer h.callsMu.Unlock()
	for i := len(h.calls) - 1; i >= 0; i-- {
		if h.calls[i].Method == method {
			cp := h.calls[i]
			return &cp
		}
	}
	return nil
}

func (h *issue266TGHarness) resetRecordedQueries() {
	h.queryMu.Lock()
	h.tmdbQueries = nil
	h.doubanQ = nil
	h.queryMu.Unlock()
}

func (h *issue266TGHarness) recordedTMDBQueries() []string {
	h.queryMu.Lock()
	defer h.queryMu.Unlock()
	out := make([]string, len(h.tmdbQueries))
	copy(out, h.tmdbQueries)
	return out
}

func (h *issue266TGHarness) recordedDoubanQueries() []string {
	h.queryMu.Lock()
	defer h.queryMu.Unlock()
	out := make([]string, len(h.doubanQ))
	copy(out, h.doubanQ)
	return out
}

func extractInlineCallbacks(payload map[string]any) []string {
	var out []string
	rm, _ := payload["reply_markup"].(map[string]any)
	kb, _ := rm["inline_keyboard"].([]any)
	for _, rowRaw := range kb {
		row, _ := rowRaw.([]any)
		for _, btnRaw := range row {
			btn, _ := btnRaw.(map[string]any)
			if cb, _ := btn["callback_data"].(string); cb != "" {
				out = append(out, cb)
			}
		}
	}
	return out
}

func TestIssue266_ParseTelegramNaturalAction(t *testing.T) {
	tests := []struct {
		raw        string
		wantAction string
		wantQuery  string
		wantBest   bool
	}{
		{raw: "订阅沙丘2", wantAction: "订阅", wantQuery: "沙丘2", wantBest: false},
		{raw: "订阅 沙丘2", wantAction: "订阅", wantQuery: "沙丘2", wantBest: false},
		{raw: "订阅：沙丘2", wantAction: "订阅", wantQuery: "沙丘2", wantBest: false},
		{raw: "订阅: 沙丘2", wantAction: "订阅", wantQuery: "沙丘2", wantBest: false},
		{raw: "洗版 沙丘2", wantAction: "洗版", wantQuery: "沙丘2", wantBest: true},
		{raw: "洗版：庆余年 第2季", wantAction: "洗版", wantQuery: "庆余年 第2季", wantBest: true},
		{raw: "搜索 沙丘2", wantAction: "搜索", wantQuery: "沙丘2", wantBest: false},
		{raw: "下载 沙丘2 2024", wantAction: "下载", wantQuery: "沙丘2 2024", wantBest: false},
		{raw: "订阅", wantAction: "订阅", wantQuery: "", wantBest: false},
		{raw: "订阅：", wantAction: "订阅", wantQuery: "", wantBest: false},
		{raw: "洗版", wantAction: "洗版", wantQuery: "", wantBest: true},
		{raw: "沙丘2", wantAction: "", wantQuery: "沙丘2", wantBest: false},
	}
	for _, tc := range tests {
		gotAction, gotQuery, gotBest := parseTelegramNaturalAction(tc.raw)
		if gotAction != tc.wantAction || gotQuery != tc.wantQuery || gotBest != tc.wantBest {
			t.Errorf("parseTelegramNaturalAction(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.raw, gotAction, gotQuery, gotBest, tc.wantAction, tc.wantQuery, tc.wantBest)
		}
	}
}

func TestIssue266_NaturalActionPrefixStripping(t *testing.T) {
	inputs := []string{"订阅沙丘2", "订阅 沙丘2", "订阅：沙丘2", "搜索 沙丘2", "下载 沙丘2"}
	for idx, text := range inputs {
		t.Run(text, func(t *testing.T) {
			h := newIssue266TGHarness(t, "", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				q := strings.TrimSpace(r.URL.Query().Get("query"))
				if strings.Contains(r.URL.Path, "/search/") && q == "沙丘2" {
					_, _ = w.Write([]byte(`{"results":[{"id":693134,"media_type":"movie","title":"沙丘2","release_date":"2024-02-27","vote_average":8.3}]}`))
					return
				}
				_, _ = w.Write([]byte(`{"results":[]}`))
			}, nil)

			h.sendText(int64(100+idx), text)

			queries := h.recordedTMDBQueries()
			if len(queries) == 0 || queries[0] != "沙丘2" {
				t.Fatalf("输入 %q 应剥离前缀并检索 \"沙丘2\"，实际 queries=%v", text, queries)
			}
			msg := h.lastCall("sendMessage")
			if msg == nil || !strings.Contains(fmt.Sprint(msg.Payload["text"]), "沙丘2") {
				t.Fatalf("输入 %q 未返回沙丘2卡片: %+v", text, msg)
			}
			cbs := extractInlineCallbacks(msg.Payload)
			if len(cbs) != 1 || cbs[0] != "tg_add:m:693134:0" {
				t.Fatalf("输入 %q 期望按钮回调 tg_add:m:693134:0，实际=%v", text, cbs)
			}
		})
	}
}

func TestIssue266_BestVersionFlowAndLegacyCallbackCompat(t *testing.T) {
	h := newIssue266TGHarness(t, "", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/search/") && r.URL.Query().Get("query") == "沙丘2":
			_, _ = w.Write([]byte(`{"results":[{"id":693134,"media_type":"movie","title":"沙丘2","release_date":"2024-02-27","vote_average":8.3}]}`))
		case strings.Contains(r.URL.Path, "/movie/693134"):
			_, _ = w.Write([]byte(`{"id":693134,"title":"沙丘2","release_date":"2024-02-27","vote_average":8.3}`))
		case strings.Contains(r.URL.Path, "/movie/438631"):
			_, _ = w.Write([]byte(`{"id":438631,"title":"沙丘","release_date":"2021-09-15","vote_average":7.8}`))
		default:
			_, _ = w.Write([]byte(`{"results":[]}`))
		}
	}, nil)

	// 1. 洗版前缀搜片 → 卡片含「洗版订阅」，按钮回调为 5 段 tg_add:m:693134:0:1
	h.sendText(201, "洗版 沙丘2")
	msg := h.lastCall("sendMessage")
	if msg == nil || !strings.Contains(fmt.Sprint(msg.Payload["text"]), "洗版订阅") {
		t.Fatalf("洗版搜片卡片应包含「洗版订阅」标识，实际=%+v", msg)
	}
	cbs := extractInlineCallbacks(msg.Payload)
	if len(cbs) != 1 || cbs[0] != "tg_add:m:693134:0:1" {
		t.Fatalf("洗版模式应生成 5 段回调 tg_add:m:693134:0:1，实际=%v", cbs)
	}

	// 2. 点击 5 段洗版回调 → BestVersion == true，回执含「洗版」
	h.sendCallback(202, cbs[0])
	edit := h.lastCall("editMessageText")
	if edit == nil || !strings.Contains(fmt.Sprint(edit.Payload["text"]), "洗版") {
		t.Fatalf("洗版订阅回执应注明「洗版」，实际=%+v", edit)
	}
	subs, err := h.subRepo.ListAllSubscribes(h.ctx)
	if err != nil {
		t.Fatalf("查询订阅失败: %v", err)
	}
	var dune2 *chain.SubscribeRecord
	for _, s := range subs {
		if s.TMDBID == 693134 {
			dune2 = s
			break
		}
	}
	if dune2 == nil || !dune2.BestVersion {
		t.Fatalf("5 段洗版回调创建的订阅应满足 BestVersion=true，实际=%+v", dune2)
	}

	// 3. 旧 4 段回调仍保持 BestVersion == false 向后兼容
	h.sendCallback(203, "tg_add:m:438631:0")
	subs, _ = h.subRepo.ListAllSubscribes(h.ctx)
	var dune1 *chain.SubscribeRecord
	for _, s := range subs {
		if s.TMDBID == 438631 {
			dune1 = s
			break
		}
	}
	if dune1 == nil || dune1.BestVersion {
		t.Fatalf("旧 4 段回调应向后兼容并保持 BestVersion=false，实际=%+v", dune1)
	}
}

func TestIssue266_StandaloneActionBoundaryAndLiteralTitleFallback(t *testing.T) {
	h := newIssue266TGHarness(t, "", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := strings.TrimSpace(r.URL.Query().Get("query"))
		if strings.Contains(r.URL.Path, "/search/") && q == "搜索者" {
			_, _ = w.Write([]byte(`{"results":[{"id":3114,"media_type":"movie","title":"搜索者","release_date":"1956-03-13","vote_average":7.7}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[]}`))
	}, nil)

	if _, err := h.subRepo.CreateSubscribe(h.ctx, &chain.SubscribeRecord{
		Name:     "演示剧集",
		Year:     "2025",
		Type:     domain.MediaTypeTV,
		TMDBID:   266001,
		Season:   1,
		State:    "R",
		Username: "admin",
	}); err != nil {
		t.Fatalf("预置订阅失败: %v", err)
	}

	// 1. 单独发送「订阅」返回订阅列表，绝不触发元数据搜索
	h.sendText(301, "订阅")
	if qs := h.recordedTMDBQueries(); len(qs) != 0 {
		t.Fatalf("单独发送「订阅」不应触发元数据搜索，实际 queries=%v", qs)
	}
	subMsg := h.lastCall("sendMessage")
	if subMsg == nil || !strings.Contains(fmt.Sprint(subMsg.Payload["text"]), "演示剧集") {
		t.Fatalf("单独发送「订阅」应返回订阅列表，实际=%+v", subMsg)
	}

	// 2. 单独发送「洗版」「搜索」「下载」返回简洁提示，绝不触发元数据搜索
	for i, w := range []string{"洗版", "搜索", "下载"} {
		h.sendText(int64(302+i), w)
		if qs := h.recordedTMDBQueries(); len(qs) != 0 {
			t.Fatalf("单独发送 %q 不应触发元数据搜索，实际 queries=%v", w, qs)
		}
		tipMsg := h.lastCall("sendMessage")
		if tipMsg == nil || !strings.Contains(fmt.Sprint(tipMsg.Payload["text"]), "请附带片名") {
			t.Fatalf("单独发送 %q 应返回用法提示，实际=%+v", w, tipMsg)
		}
	}

	// 3. 无分隔符真实片名（如「搜索者」）：剥离成「者」搜空后自动回退原串「搜索者」命中
	h.sendText(310, "搜索者")
	qs := h.recordedTMDBQueries()
	foundFallback := false
	for _, q := range qs {
		if q == "搜索者" {
			foundFallback = true
			break
		}
	}
	if !foundFallback {
		t.Fatalf("无分隔符剥离搜空后应回退原串「搜索者」，实际 queries=%v", qs)
	}
	msg := h.lastCall("sendMessage")
	if msg == nil || !strings.Contains(fmt.Sprint(msg.Payload["text"]), "搜索者") {
		t.Fatalf("回退原串后应命中「搜索者」卡片，实际=%+v", msg)
	}
	cbs := extractInlineCallbacks(msg.Payload)
	if len(cbs) != 1 || cbs[0] != "tg_add:m:3114:0" {
		t.Fatalf("回退原串应生成正确订阅按钮 tg_add:m:3114:0，实际=%v", cbs)
	}
}

func TestIssue266_LexicalYearRankingAndSeasonPropagation(t *testing.T) {
	h := newIssue266TGHarness(t, "", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := strings.TrimSpace(r.URL.Query().Get("query"))
		switch {
		case strings.Contains(r.URL.Path, "/search/") && q == "沙丘2":
			// 故意把 2021 条目排在前面，验证 hintYear=2024 将 2024 条目提升到第一位
			_, _ = w.Write([]byte(`{"results":[
				{"id":438631,"media_type":"movie","title":"沙丘2 旧版","release_date":"2021-09-15","vote_average":7.8},
				{"id":693134,"media_type":"movie","title":"沙丘2","release_date":"2024-02-27","vote_average":8.3}
			]}`))
		case strings.Contains(r.URL.Path, "/search/") && q == "庆余年":
			_, _ = w.Write([]byte(`{"results":[{"id":95559,"media_type":"tv","name":"庆余年","first_air_date":"2019-11-26","vote_average":8.2}]}`))
		case strings.Contains(r.URL.Path, "/tv/95559"):
			_, _ = w.Write([]byte(`{"id":95559,"name":"庆余年","first_air_date":"2019-11-26","vote_average":8.2}`))
		default:
			_, _ = w.Write([]byte(`{"results":[]}`))
		}
	}, nil)

	// 1. 发送「沙丘2 2024」：剥离年份 2024 搜「沙丘2」，并将 2024 年条目排在首位
	h.sendText(401, "沙丘2 2024")
	qs := h.recordedTMDBQueries()
	if len(qs) == 0 || qs[0] != "沙丘2" {
		t.Fatalf("「沙丘2 2024」应剥离年份后检索 \"沙丘2\"，实际 queries=%v", qs)
	}
	msg := h.lastCall("sendMessage")
	cbs := extractInlineCallbacks(msg.Payload)
	if len(cbs) < 2 || cbs[0] != "tg_add:m:693134:0" || cbs[1] != "tg_add:m:438631:0" {
		t.Fatalf("2024 年条目应排在第一位（tg_add:m:693134:0 在前），实际 callbacks=%v", cbs)
	}

	// 2. 发送「订阅 庆余年 第2季」与「庆余年 S02」：搜索词为「庆余年」，回调携带 season=2
	tvMockHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := strings.TrimSpace(r.URL.Query().Get("query"))
		switch {
		case strings.Contains(r.URL.Path, "/search/") && q == "庆余年":
			_, _ = w.Write([]byte(`{"results":[{"id":95559,"media_type":"tv","name":"庆余年","first_air_date":"2019-11-26","vote_average":8.2}]}`))
		case strings.Contains(r.URL.Path, "/tv/95559"):
			_, _ = w.Write([]byte(`{"id":95559,"name":"庆余年","first_air_date":"2019-11-26","vote_average":8.2}`))
		default:
			_, _ = w.Write([]byte(`{"results":[]}`))
		}
	}
	for idx, input := range []string{"订阅 庆余年 第2季", "庆余年 S02"} {
		tvH := newIssue266TGHarness(t, "", tvMockHandler, nil)
		tvH.sendText(int64(410+idx), input)
		tvQS := tvH.recordedTMDBQueries()
		if len(tvQS) == 0 || tvQS[0] != "庆余年" {
			t.Fatalf("%q 应提取干净片名 \"庆余年\" 搜索，实际 queries=%v", input, tvQS)
		}
		tvMsg := tvH.lastCall("sendMessage")
		if tvMsg == nil || !strings.Contains(fmt.Sprint(tvMsg.Payload["text"]), "S02") {
			t.Fatalf("%q 展示卡片应体现目标季号 S02，实际=%+v", input, tvMsg)
		}
		tvCBs := extractInlineCallbacks(tvMsg.Payload)
		if len(tvCBs) != 1 || tvCBs[0] != "tg_add:t:95559:2" {
			t.Fatalf("%q 按钮回调应携带 season=2 (tg_add:t:95559:2)，实际=%v", input, tvCBs)
		}
	}

	// 3. 点击 tg_add:t:95559:2 → 落库订阅 Season == 2
	h.sendCallback(420, "tg_add:t:95559:2")
	subs, err := h.subRepo.ListAllSubscribes(h.ctx)
	if err != nil {
		t.Fatalf("查询订阅失败: %v", err)
	}
	var qyn *chain.SubscribeRecord
	for _, s := range subs {
		if s.TMDBID == 95559 {
			qyn = s
			break
		}
	}
	if qyn == nil || qyn.Season != 2 {
		t.Fatalf("点击 tg_add:t:95559:2 创建的订阅应满足 Season=2，实际=%+v", qyn)
	}
}

func TestIssue266_NonTMDBSourceAutoEnrichTMDBIDAndSubscribeButton(t *testing.T) {
	doubanHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/rexxar/search"):
			_, _ = w.Write([]byte(`{
				"subjects": {
					"items": [
						{
							"target_type": "movie",
							"target_id": "35208463",
							"target": {
								"id": "35208463",
								"title": "沙丘2",
								"year": "2024",
								"rating": {"value": 8.2},
								"card_subtitle": "2024 / 科幻"
							}
						}
					]
				}
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{}`))
		}
	}

	tmdbHandler := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		q := strings.TrimSpace(r.URL.Query().Get("query"))
		switch {
		case strings.Contains(r.URL.Path, "/search/") && q == "沙丘2":
			_, _ = w.Write([]byte(`{"results":[{"id":693134,"media_type":"movie","title":"沙丘2","release_date":"2024-02-27","vote_average":8.3}]}`))
		case strings.Contains(r.URL.Path, "/movie/693134"):
			_, _ = w.Write([]byte(`{"id":693134,"title":"沙丘2","release_date":"2024-02-27","vote_average":8.3}`))
		default:
			_, _ = w.Write([]byte(`{"results":[]}`))
		}
	}

	h := newIssue266TGHarness(t, "douban", tmdbHandler, doubanHandler)

	h.sendText(501, "订阅 沙丘2")
	dq := h.recordedDoubanQueries()
	if len(dq) == 0 || dq[0] != "沙丘2" {
		t.Fatalf("RECOGNIZE_SOURCE=douban 时应优先检索豆瓣，实际 doubanQueries=%v", dq)
	}
	msg := h.lastCall("sendMessage")
	if msg == nil {
		t.Fatal("未收到搜索回复消息")
	}
	text := fmt.Sprint(msg.Payload["text"])
	if !strings.Contains(text, "沙丘2") || !strings.Contains(text, "themoviedb.org/movie/693134") {
		t.Fatalf("非 TMDB 主源返回结果应自动补齐 TMDBID 链接展示，实际 text=%s", text)
	}
	cbs := extractInlineCallbacks(msg.Payload)
	if len(cbs) != 1 || cbs[0] != "tg_add:m:693134:0" {
		t.Fatalf("补齐 TMDBID 后应生成可点击订阅按钮 tg_add:m:693134:0，实际 callbacks=%v", cbs)
	}

	// 同时验证 /help 与 /subscribe 未命中空态提示
	h.sendText(502, "/help")
	helpMsg := h.lastCall("sendMessage")
	if helpMsg == nil || !strings.Contains(fmt.Sprint(helpMsg.Payload["text"]), "订阅/洗版") {
		t.Fatalf("/help 文案应包含自然语言 订阅/洗版 引导，实际=%+v", helpMsg)
	}
	h.sendText(503, "/subscribe 不存在的片名")
	emptySubMsg := h.lastCall("sendMessage")
	if emptySubMsg == nil ||
		!strings.Contains(fmt.Sprint(emptySubMsg.Payload["text"]), "未找到匹配「不存在的片名」的订阅") ||
		!strings.Contains(fmt.Sprint(emptySubMsg.Payload["text"]), "订阅 不存在的片名") {
		t.Fatalf("/subscribe 空态卡片应保留原提示并附带新增订阅引导，实际=%+v", emptySubMsg)
	}
}
