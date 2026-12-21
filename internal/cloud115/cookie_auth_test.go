package cloud115

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type captureLogRecord struct {
	Level   slog.Level
	Message string
}

type captureLogHandler struct {
	mu      sync.Mutex
	records []captureLogRecord
}

func (h *captureLogHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *captureLogHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, captureLogRecord{Level: r.Level, Message: r.Message})
	h.mu.Unlock()
	return nil
}
func (h *captureLogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *captureLogHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *captureLogHandler) countByLevel(lvl slog.Level) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.records {
		if r.Level == lvl {
			n++
		}
	}
	return n
}

func TestCookieAuthExpiredErrorCodeClassification(t *testing.T) {
	// 确定性登录失效码应命中
	for _, tc := range []struct {
		code string
		msg  string
		want bool
	}{
		{"990001", "登录超时，请重新登录。", true},
		{"990002", "登录验证失败", true},
		{"990003", "未登录", true},
		{"990099", "会话已失效", true},
		{"0", "登录超时，请重新登录", true},
		// 瞬时限流与端受限码绝不能误判为 Cookie 过期
		{"99", "请使用对应客户端", false},
		{"405", "Method Not Allowed", false},
		{"429", "Too Many Requests", false},
		{"40101012", "访问频繁，请稍后再试", false},
		{"20130827", "需要切换排序接口", false},
		{"0", "已达到当前访问上限", false},
	} {
		if got := isCookieAuthExpiredCode(tc.code, tc.msg); got != tc.want {
			t.Errorf("isCookieAuthExpiredCode(%q, %q) = %v, want %v", tc.code, tc.msg, got, tc.want)
		}
	}

	// 脱敏检查：严禁将 Cookie 键值泄漏进错误原因
	sanitized := sanitizeCookieAuthError("990001", "bad header UID=10001_A1_1; CID=synth_c; SEID=synth_s")
	if strings.Contains(sanitized, "SEID=") || strings.Contains(sanitized, "UID=") {
		t.Fatalf("sanitizeCookieAuthError 未脱敏敏感键值: %q", sanitized)
	}
	if !strings.Contains(sanitized, "errno=990001") {
		t.Fatalf("sanitizeCookieAuthError 应保留 errno=990001: %q", sanitized)
	}
}

func TestCookieAuthExpiredBackoffAndAutoRecovery(t *testing.T) {
	ctx := context.Background()
	var lifeCalls atomic.Int32
	var cookieValid atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/behavior/detail":
			lifeCalls.Add(1)
			if !cookieValid.Load() {
				_, _ = w.Write([]byte(`{"state":false,"errno":990001,"error":"登录超时，请重新登录。"}`))
				return
			}
			_, _ = w.Write([]byte(`{"state":true,"data":{"count":0,"next_page":false,"list":[]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	logCap := &captureLogHandler{}
	logger := slog.New(logCap)

	expiredCookie := "UID=100001_I1_1700000001; CID=synth_cid_expired; SEID=synth_seid_expired"
	freshCookie := "UID=100001_I1_1700000002; CID=synth_cid_fresh; SEID=synth_seid_fresh"

	cli := NewClient(Config{
		StorageSlug:       "u115",
		WebAPIBaseURL:     srv.URL,
		OpenAPIBaseURL:    srv.URL,
		APIQPS:            50,
		DownURLQPS:        50,
		CookieAuthBackoff: 6 * time.Hour,
		Logger:            logger,
		Cookies: []CookieCredential{
			{ID: "ck-tv", App: AppTV, Cookie: expiredCookie},
		},
	})
	defer cli.Close()

	ts := NewTreeSynchronizer(cli, nil)
	ts.SetLogger(logger)

	// 1. 首次自动同步遇到 errno=990001 -> 标记过期并仅记 1 条 WARN
	if _, err := ts.SyncIncremental(ctx); !errors.Is(err, ErrCookieAuthExpired) {
		t.Fatalf("首次过期同步应返回 ErrCookieAuthExpired，实际: %v", err)
	}
	if lifeCalls.Load() != 1 {
		t.Fatalf("首次同步应触发 1 次 LifeEvent 请求，实际 %d", lifeCalls.Load())
	}
	if !cli.IsCookieAuthExpired() || !cli.IsCookieAuthInBackoff() {
		t.Fatalf("应已进入 CookieAuthExpired 退避态: %+v", cli.CookieAuthStatus())
	}
	if cli.HasHealthyCookieChannel() {
		t.Fatalf("Cookie 已过期时 HasHealthyCookieChannel 应返回 false")
	}
	if got := cli.ActiveChannelLabel(); got != "none" {
		t.Fatalf("仅过期 Cookie 时 ActiveChannelLabel 应为 none，实际 %q", got)
	}
	if warns := logCap.countByLevel(slog.LevelWarn); warns != 1 {
		t.Fatalf("首次转入失效态应仅记录 1 条 WARN，实际 %d", warns)
	}

	// 2. 后续连续 3 轮自动同步均在退避窗口内安静跳过：0 实网请求、0 新增 WARN
	for i := 0; i < 3; i++ {
		if _, err := ts.SyncIncremental(ctx); !errors.Is(err, ErrCookieAuthExpired) {
			t.Fatalf("退避窗口内第 %d 轮应返回 ErrCookieAuthExpired，实际 %v", i+1, err)
		}
	}
	if lifeCalls.Load() != 1 {
		t.Fatalf("退避窗口内不应继续发实网请求，期望 1 次，实际 %d 次", lifeCalls.Load())
	}
	if warns := logCap.countByLevel(slog.LevelWarn); warns != 1 {
		t.Fatalf("退避窗口内不应继续刷 WARN，期望 1 条，实际 %d 条", warns)
	}

	// 3. 修改无关配置触发 SyncCredentials（Cookie 相同）不应误清除失效态
	cli.SyncCredentials([]CookieCredential{{ID: "ck-tv", App: AppTV, Cookie: expiredCookie}}, nil)
	if !cli.IsCookieAuthExpired() {
		t.Fatalf("SyncCredentials 传入相同旧 Cookie 不应误重置 CookieAuthExpired")
	}

	// 4. 手动点击「立即同步」强制探活：绕过退避窗口发实网，若仍失效不新增 WARN
	if _, err := ts.SyncIncrementalForce(ctx); !errors.Is(err, ErrCookieAuthExpired) {
		t.Fatalf("手动探活仍过期应返回 ErrCookieAuthExpired，实际 %v", err)
	}
	if lifeCalls.Load() != 2 {
		t.Fatalf("手动探活应发起第 2 次实网请求，实际 %d", lifeCalls.Load())
	}
	if warns := logCap.countByLevel(slog.LevelWarn); warns != 1 {
		t.Fatalf("重复探活仍失效不应重复刷 WARN，期望 1 条，实际 %d 条", warns)
	}

	// 5. 更新新 Cookie 凭证后自动重置失效状态并恢复同步
	cookieValid.Store(true)
	cli.SyncCredentials([]CookieCredential{{ID: "ck-tv", App: AppTV, Cookie: freshCookie}}, nil)
	if cli.IsCookieAuthExpired() {
		t.Fatalf("更新 Cookie 后应自动清除 CookieAuthExpired 标记")
	}
	if !cli.HasHealthyCookieChannel() {
		t.Fatalf("更新 Cookie 后 HasHealthyCookieChannel 应恢复为 true")
	}
	res, err := ts.SyncIncremental(ctx)
	if err != nil || res == nil || res.Mode != "life_event" {
		t.Fatalf("更新 Cookie 后 SyncIncremental 应恢复成功，实际 res=%+v err=%v", res, err)
	}
	if lifeCalls.Load() != 3 {
		t.Fatalf("恢复后应发起第 3 次 LifeEvent 请求，实际 %d", lifeCalls.Load())
	}

	// 6. 再次模拟失效后，清空 Cookie 同样应清除失效状态
	cli.RecordCookieAuthExpired(ctx, "990001", "登录超时，请重新登录。")
	if !cli.IsCookieAuthExpired() {
		t.Fatalf("预期已标记失效")
	}
	cli.UpdateCookies(nil)
	if cli.IsCookieAuthExpired() {
		t.Fatalf("清空 Cookie 后应重置 CookieAuthExpired")
	}
}

func TestCookieAuthExpiredWithOpenAPIFallback(t *testing.T) {
	ctx := context.Background()
	var lifeCalls atomic.Int32
	var openapiCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/behavior/detail":
			lifeCalls.Add(1)
			_, _ = w.Write([]byte(`{"state":false,"errno":990001,"error":"登录超时，请重新登录。"}`))
		case "/open/ufile/files":
			openapiCalls.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"data":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	logCap := &captureLogHandler{}
	logger := slog.New(logCap)

	cli := NewClient(Config{
		StorageSlug:       "u115",
		WebAPIBaseURL:     srv.URL,
		OpenAPIBaseURL:    srv.URL,
		APIQPS:            50,
		DownURLQPS:        50,
		CookieAuthBackoff: 6 * time.Hour,
		Logger:            logger,
		OpenAPI: OpenAPICredential{
			AccessToken: "synth_openapi_access_token",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
		Cookies: []CookieCredential{
			{ID: "ck-web", App: AppWeb, Cookie: "UID=100002_A1_1700000001; CID=synth_c; SEID=synth_s"},
		},
	})
	defer cli.Close()

	ts := NewTreeSynchronizer(cli, []WatchRoot{{CID: "0", CloudPath: "/"}})
	ts.SetLogger(logger)

	// 1. 首轮 LifeEvent 990001 后自动降级为 OpenAPI 巡检，并记 1 条 WARN
	res1, err := ts.SyncIncremental(ctx)
	if err != nil || res1 == nil || res1.Mode != "openapi_poll" {
		t.Fatalf("首轮应优雅降级为 openapi_poll，实际 res=%+v err=%v", res1, err)
	}
	if !cli.IsCookieAuthExpired() {
		t.Fatalf("应已标记 CookieAuthExpired")
	}
	if got := cli.ActiveChannelLabel(); got != "openapi" {
		t.Fatalf("Cookie 过期但有 OpenAPI 时 ActiveChannelLabel 应为 openapi，实际 %q", got)
	}
	if warns := logCap.countByLevel(slog.LevelWarn); warns != 1 {
		t.Fatalf("首轮降级应仅记 1 条 WARN，实际 %d", warns)
	}

	// 2. 次轮在退避窗口内直接跳过 LifeEvent 走 OpenAPI：LifeEvent 仍为 1 次、WARN 仍为 1 条
	res2, err := ts.SyncIncremental(ctx)
	if err != nil || res2 == nil || res2.Mode != "openapi_poll" {
		t.Fatalf("次轮应直接走 openapi_poll，实际 res=%+v err=%v", res2, err)
	}
	if lifeCalls.Load() != 1 {
		t.Fatalf("退避窗口内不应重复打 LifeEvent，期望 1 次，实际 %d 次", lifeCalls.Load())
	}
	if openapiCalls.Load() < 2 {
		t.Fatalf("两轮均应执行 OpenAPI 巡检，实际 %d 次", openapiCalls.Load())
	}
	if warns := logCap.countByLevel(slog.LevelWarn); warns != 1 {
		t.Fatalf("退避期间不应再新增 WARN，实际 %d 条", warns)
	}
}

func TestClearCookieSlotAndAll(t *testing.T) {
	ctx := context.Background()
	cli := NewClient(Config{
		StorageSlug: "u115",
		OpenAPI: OpenAPICredential{
			AccessToken:  "test_openapi_access_placeholder",
			RefreshToken: "test_openapi_refresh_placeholder",
		},
		Cookies: []CookieCredential{
			{ID: "ck-web", App: AppWeb, Cookie: "UID=123456_A1_1700000000; CID=test_cid_web; SEID=test_seid_web"},
			{ID: "ck-tv", App: AppTV, Cookie: "UID=123456_I1_1700000000; CID=test_cid_tv; SEID=test_seid_tv"},
		},
	})
	defer cli.Close()

	cli.RecordCookieAuthExpired(ctx, "990001", "登录超时，请重新登录。")
	if !cli.IsCookieAuthExpired() {
		t.Fatalf("预期已标记 CookieAuthExpired")
	}

	// 非法终端类型应报错且不改动现有 Cookie
	if _, err := cli.ClearCookie(CookieChannelApp("invalid_slot")); err == nil {
		t.Fatalf("非法终端类型应返回错误")
	}

	// 1. 按槽位清除 tv，保留 web 与 OpenAPI
	removed, err := cli.ClearCookie(AppTV)
	if err != nil {
		t.Fatalf("ClearCookie(tv) failed: %v", err)
	}
	if len(removed) != 1 || removed[0] != AppTV {
		t.Fatalf("期望移除 [tv]，实际 %v", removed)
	}
	if !cli.HasCookieChannel() || !cli.HasHealthyCookieChannel() {
		t.Fatalf("仅删除 tv 后 web 槽位应保持可用且失效状态已重置")
	}
	if !cli.HasOpenAPIChannel() {
		t.Fatalf("删除 Cookie 不应影响 OpenAPI 通道")
	}

	// 2. 再次标记失效并清空全部 Cookie
	cli.RecordCookieAuthExpired(ctx, "990001", "登录超时，请重新登录。")
	removedAll, err := cli.ClearCookie("")
	if err != nil {
		t.Fatalf("ClearCookie(all) failed: %v", err)
	}
	if len(removedAll) != 1 || removedAll[0] != AppWeb {
		t.Fatalf("期望移除剩余 [web]，实际 %v", removedAll)
	}
	if cli.HasCookieChannel() || cli.HasHealthyCookieChannel() {
		t.Fatalf("清空全部 Cookie 后 HasCookieChannel/HasHealthyCookieChannel 均应为 false")
	}
	if cli.IsCookieAuthExpired() {
		t.Fatalf("清空全部 Cookie 后 CookieAuthExpired 应重置为 false")
	}
	if !cli.HasOpenAPIChannel() {
		t.Fatalf("清空全部 Cookie 后 OpenAPI 通道应保持完好")
	}
}
