package metadata

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type capturedLogRecord struct {
	Level   slog.Level
	Message string
	Attrs   map[string]any
}

type captureSlogHandler struct {
	mu      sync.Mutex
	records []capturedLogRecord
}

func (h *captureSlogHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (h *captureSlogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	h.records = append(h.records, capturedLogRecord{
		Level:   r.Level,
		Message: r.Message,
		Attrs:   attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *captureSlogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *captureSlogHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *captureSlogHandler) reset() {
	h.mu.Lock()
	h.records = nil
	h.mu.Unlock()
}

func (h *captureSlogHandler) warnRecords() []capturedLogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []capturedLogRecord
	for _, r := range h.records {
		if r.Level >= slog.LevelWarn {
			out = append(out, r)
		}
	}
	return out
}

func (h *captureSlogHandler) debugRecords() []capturedLogRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []capturedLogRecord
	for _, r := range h.records {
		if r.Level == slog.LevelDebug {
			out = append(out, r)
		}
	}
	return out
}

func TestIssue195_AggregatorSearchModeWarnLevels(t *testing.T) {
	ctx := context.Background()

	t.Run("SearchMode全源正常未命中_0条WARN", func(t *testing.T) {
		handler := &captureSlogHandler{}
		tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[]}`))
		}))
		defer tmdbSrv.Close()

		doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"subjects":{"items":[]}}`))
		}))
		defer doubanSrv.Close()

		agg := NewAggregator(AggregatorConfig{
			TMDB:   NewTMDBClient(TMDBConfig{BaseURL: tmdbSrv.URL, APIKeyOrToken: "test-key"}),
			Douban: NewDoubanClient(DoubanConfig{RexxarBaseURL: doubanSrv.URL, WebBaseURL: doubanSrv.URL}),
			Logger: slog.New(handler),
		})

		_, err := agg.Scrape(ctx, ScrapeQuery{
			Title:      "Nonexistent Example Show",
			MediaType:  domain.MediaTypeTV,
			SearchMode: true,
		})
		if err == nil {
			t.Fatalf("期望全源未命中返回错误")
		}
		if warns := handler.warnRecords(); len(warns) != 0 {
			t.Fatalf("SearchMode 正常未命中不应输出 WARN，实际=%+v", warns)
		}
		if debugs := handler.debugRecords(); len(debugs) == 0 {
			t.Fatalf("SearchMode 正常未命中应降级记录 DEBUG")
		}
	})

	t.Run("SearchMode主源TMDB正常未命中回退次源_0条WARN", func(t *testing.T) {
		handler := &captureSlogHandler{}
		tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[]}`))
		}))
		defer tmdbSrv.Close()

		doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/search") {
				_, _ = w.Write([]byte(`{"subjects":{"items":[{"target_type":"movie","target":{"id":"4000001","title":"示例冷门影片","year":"2024","rating":{"value":7.8}}}]}}`))
				return
			}
			if strings.Contains(r.URL.Path, "/subject/4000001") {
				_, _ = w.Write([]byte(`{"id":"4000001","title":"示例冷门影片","year":"2024","type":"movie","intro":"测试简介"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer doubanSrv.Close()

		agg := NewAggregator(AggregatorConfig{
			TMDB:   NewTMDBClient(TMDBConfig{BaseURL: tmdbSrv.URL, APIKeyOrToken: "test-key"}),
			Douban: NewDoubanClient(DoubanConfig{RexxarBaseURL: doubanSrv.URL, WebBaseURL: doubanSrv.URL}),
			Logger: slog.New(handler),
		})

		res, err := agg.Scrape(ctx, ScrapeQuery{
			Title:      "示例冷门影片",
			Year:       "2024",
			MediaType:  domain.MediaTypeMovie,
			SearchMode: true,
		})
		if err != nil || res == nil || res.Media == nil || res.Media.DoubanID != "4000001" {
			t.Fatalf("回退豆瓣次源应成功，res=%+v err=%v", res, err)
		}
		if warns := handler.warnRecords(); len(warns) != 0 {
			t.Fatalf("SearchMode 正常主源回退次源不应输出 WARN，实际=%+v", warns)
		}
		foundDebug := false
		for _, d := range handler.debugRecords() {
			if d.Attrs["reason"] == "primary_miss_fallback" {
				foundDebug = true
				break
			}
		}
		if !foundDebug {
			t.Fatalf("SearchMode 正常主源回退应记录 DEBUG，实际=%+v", handler.debugRecords())
		}
	})

	t.Run("SearchMode主源或次源返回真实上游错误_必须输出WARN", func(t *testing.T) {
		handler := &captureSlogHandler{}
		tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer tmdbSrv.Close()

		doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"subjects":{"items":[]}}`))
		}))
		defer doubanSrv.Close()

		agg := NewAggregator(AggregatorConfig{
			TMDB:   NewTMDBClient(TMDBConfig{BaseURL: tmdbSrv.URL, APIKeyOrToken: "test-key"}),
			Douban: NewDoubanClient(DoubanConfig{RexxarBaseURL: doubanSrv.URL, WebBaseURL: doubanSrv.URL}),
			Logger: slog.New(handler),
		})

		_, _ = agg.Scrape(ctx, ScrapeQuery{
			Title:      "Rate Limited Example",
			MediaType:  domain.MediaTypeMovie,
			SearchMode: true,
		})
		warns := handler.warnRecords()
		if len(warns) == 0 {
			t.Fatalf("SearchMode 下 TMDB 返回 429 真实错误时必须输出 WARN")
		}
		if !strings.Contains(warns[0].Message, "元数据多源识别失败") {
			t.Fatalf("期望输出元数据多源识别失败 WARN，实际=%+v", warns)
		}

		// 次源返回 500 真实错误且 TMDB 正常未命中 -> 同样必须输出 WARN
		handler.reset()
		tmdbOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[]}`))
		}))
		defer tmdbOK.Close()
		doubanErr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer doubanErr.Close()

		agg2 := NewAggregator(AggregatorConfig{
			TMDB:   NewTMDBClient(TMDBConfig{BaseURL: tmdbOK.URL, APIKeyOrToken: "test-key"}),
			Douban: NewDoubanClient(DoubanConfig{RexxarBaseURL: doubanErr.URL, WebBaseURL: doubanErr.URL}),
			Logger: slog.New(handler),
		})
		_, _ = agg2.Scrape(ctx, ScrapeQuery{
			Title:      "Secondary Upstream Error",
			MediaType:  domain.MediaTypeMovie,
			SearchMode: true,
		})
		if warns2 := handler.warnRecords(); len(warns2) == 0 {
			t.Fatalf("SearchMode 下次源返回 500 真实错误时必须输出 WARN")
		}

		// 主源返回 429 真实错误但次源成功命中 -> 必须输出降级合并 WARN
		handler.reset()
		doubanHit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/search") {
				_, _ = w.Write([]byte(`{"subjects":{"items":[{"target_type":"movie","target":{"id":"4000002","title":"降级命中示例","year":"2024","rating":{"value":8.0}}}]}}`))
				return
			}
			if strings.Contains(r.URL.Path, "/subject/4000002") {
				_, _ = w.Write([]byte(`{"id":"4000002","title":"降级命中示例","year":"2024","type":"movie"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer doubanHit.Close()

		agg3 := NewAggregator(AggregatorConfig{
			TMDB:   NewTMDBClient(TMDBConfig{BaseURL: tmdbSrv.URL, APIKeyOrToken: "test-key"}),
			Douban: NewDoubanClient(DoubanConfig{RexxarBaseURL: doubanHit.URL, WebBaseURL: doubanHit.URL}),
			Logger: slog.New(handler),
		})
		res3, err3 := agg3.Scrape(ctx, ScrapeQuery{
			Title:      "降级命中示例",
			Year:       "2024",
			MediaType:  domain.MediaTypeMovie,
			SearchMode: true,
		})
		if err3 != nil || res3 == nil || res3.Media == nil || res3.Media.DoubanID != "4000002" {
			t.Fatalf("期望次源命中返回成功，res=%+v err=%v", res3, err3)
		}
		if warns3 := handler.warnRecords(); len(warns3) == 0 || !strings.Contains(warns3[0].Message, "部分来源异常已降级合并") {
			t.Fatalf("SearchMode 下主源 429 异常降级合并必须输出 WARN，实际=%+v", warns3)
		}
	})

	t.Run("非SearchMode默认行为_正常未命中与主源回退仍输出WARN", func(t *testing.T) {
		handler := &captureSlogHandler{}
		tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[]}`))
		}))
		defer tmdbSrv.Close()

		doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/search") {
				if strings.Contains(r.URL.RawQuery, "Miss") {
					_, _ = w.Write([]byte(`{"subjects":{"items":[]}}`))
					return
				}
				_, _ = w.Write([]byte(`{"subjects":{"items":[{"target_type":"movie","target":{"id":"4000003","title":"非搜索回退影片","year":"2024","rating":{"value":7.5}}}]}}`))
				return
			}
			if strings.Contains(r.URL.Path, "/subject/4000003") {
				_, _ = w.Write([]byte(`{"id":"4000003","title":"非搜索回退影片","year":"2024","type":"movie"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer doubanSrv.Close()

		agg := NewAggregator(AggregatorConfig{
			TMDB:   NewTMDBClient(TMDBConfig{BaseURL: tmdbSrv.URL, APIKeyOrToken: "test-key"}),
			Douban: NewDoubanClient(DoubanConfig{RexxarBaseURL: doubanSrv.URL, WebBaseURL: doubanSrv.URL}),
			Logger: slog.New(handler),
		})

		// 1. SearchMode=false 正常未命中 -> 仍输出 WARN
		_, _ = agg.Scrape(ctx, ScrapeQuery{Title: "Regular Miss Case", MediaType: domain.MediaTypeMovie})
		warns := handler.warnRecords()
		if len(warns) != 1 || !strings.Contains(warns[0].Message, "元数据多源识别失败") {
			t.Fatalf("非 SearchMode 正常未命中应保留 WARN，实际=%+v", warns)
		}

		// 2. SearchMode=false 主源回退次源 -> 仍输出 WARN
		handler.reset()
		res, err := agg.Scrape(ctx, ScrapeQuery{Title: "非搜索回退影片", Year: "2024", MediaType: domain.MediaTypeMovie})
		if err != nil || res == nil || res.Media == nil || res.Media.DoubanID != "4000003" {
			t.Fatalf("非 SearchMode 回退豆瓣失败: res=%+v err=%v", res, err)
		}
		warns = handler.warnRecords()
		if len(warns) != 1 || !strings.Contains(warns[0].Message, "元数据主源 TMDB 未命中，已回退次源") {
			t.Fatalf("非 SearchMode 主源回退应保留 WARN，实际=%+v", warns)
		}
	})

	t.Run("WithSearchMode_Context透传生效", func(t *testing.T) {
		handler := &captureSlogHandler{}
		tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[]}`))
		}))
		defer tmdbSrv.Close()

		agg := NewAggregator(AggregatorConfig{
			TMDB:   NewTMDBClient(TMDBConfig{BaseURL: tmdbSrv.URL, APIKeyOrToken: "test-key"}),
			Logger: slog.New(handler),
		})

		_, _ = agg.Scrape(WithSearchMode(ctx), ScrapeQuery{
			Title:         "Context Search Mode Miss",
			MediaType:     domain.MediaTypeTV,
			RecognizeMode: true,
		})
		if warns := handler.warnRecords(); len(warns) != 0 {
			t.Fatalf("WithSearchMode(ctx) 正常未命中不应输出 WARN，实际=%+v", warns)
		}
	})
}
