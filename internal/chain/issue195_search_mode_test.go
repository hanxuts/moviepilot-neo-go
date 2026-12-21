package chain

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
)

type issue195WarnCaptureHandler struct {
	mu    sync.Mutex
	warns []string
}

func (h *issue195WarnCaptureHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (h *issue195WarnCaptureHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		h.mu.Lock()
		h.warns = append(h.warns, r.Message)
		h.mu.Unlock()
	}
	return nil
}

func (h *issue195WarnCaptureHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *issue195WarnCaptureHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *issue195WarnCaptureHandler) snapshot() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.warns...)
}

func (h *issue195WarnCaptureHandler) reset() {
	h.mu.Lock()
	h.warns = nil
	h.mu.Unlock()
}

func TestIssue195_MetadataAggregatorAdapter_SearchMediaPropagatesSearchMode(t *testing.T) {
	ctx := context.Background()

	t.Run("SearchMedia正常未命中与主源回退次源透传SearchMode_0条WARN", func(t *testing.T) {
		capture := &issue195WarnCaptureHandler{}
		tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[]}`))
		}))
		defer tmdbSrv.Close()

		doubanSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/search") {
				if strings.Contains(r.URL.RawQuery, "Fallback") {
					_, _ = w.Write([]byte(`{"subjects":{"items":[{"target_type":"tv","target":{"id":"4100001","title":"Fallback Show","year":"2024","rating":{"value":8.1}}}]}}`))
					return
				}
				_, _ = w.Write([]byte(`{"subjects":{"items":[]}}`))
				return
			}
			if strings.Contains(r.URL.Path, "/subject/4100001") {
				_, _ = w.Write([]byte(`{"id":"4100001","title":"Fallback Show","year":"2024","type":"tv"}`))
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer doubanSrv.Close()

		tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{BaseURL: tmdbSrv.URL, APIKeyOrToken: "test-key"})
		doubanCli := metadata.NewDoubanClient(metadata.DoubanConfig{RexxarBaseURL: doubanSrv.URL, WebBaseURL: doubanSrv.URL})
		agg := metadata.NewAggregator(metadata.AggregatorConfig{
			TMDB:   tmdbCli,
			Douban: doubanCli,
			Logger: slog.New(capture),
		})
		adapter := NewMetadataAggregatorAdapter(agg, tmdbCli)

		// 1. 全源正常未命中 -> 0 WARN
		_, _ = adapter.SearchMedia(ctx, "No Match Keyword", domain.MediaTypeTV, 1)
		if warns := capture.snapshot(); len(warns) != 0 {
			t.Fatalf("SearchMedia 正常未命中不应输出 WARN，实际=%v", warns)
		}

		// 2. TMDB 未命中回退豆瓣次源命中 -> 0 WARN 且返回次源结果
		items, err := adapter.SearchMedia(ctx, "Fallback Show", domain.MediaTypeTV, 1)
		if err != nil || len(items) != 1 || items[0].DoubanID != "4100001" {
			t.Fatalf("SearchMedia 回退次源应返回条目，items=%+v err=%v", items, err)
		}
		if warns := capture.snapshot(); len(warns) != 0 {
			t.Fatalf("SearchMedia 主源正常回退次源不应输出 WARN，实际=%v", warns)
		}
	})

	t.Run("SearchMedia遇真实上游错误仍输出WARN", func(t *testing.T) {
		capture := &issue195WarnCaptureHandler{}
		tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer tmdbSrv.Close()

		tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{BaseURL: tmdbSrv.URL, APIKeyOrToken: "test-key"})
		agg := metadata.NewAggregator(metadata.AggregatorConfig{
			TMDB:   tmdbCli,
			Logger: slog.New(capture),
		})
		adapter := NewMetadataAggregatorAdapter(agg, tmdbCli)

		_, _ = adapter.SearchMedia(ctx, "Upstream Broken Show", domain.MediaTypeTV, 1)
		if warns := capture.snapshot(); len(warns) == 0 {
			t.Fatalf("SearchMedia 遇到 TMDB 500 真实上游错误时必须输出 WARN")
		}
	})

	t.Run("RecognizeMedia仅在WithSearchMode上下文抑制预期未命中WARN", func(t *testing.T) {
		capture := &issue195WarnCaptureHandler{}
		tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[]}`))
		}))
		defer tmdbSrv.Close()

		tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{BaseURL: tmdbSrv.URL, APIKeyOrToken: "test-key"})
		agg := metadata.NewAggregator(metadata.AggregatorConfig{
			TMDB:   tmdbCli,
			Logger: slog.New(capture),
		})
		adapter := NewMetadataAggregatorAdapter(agg, tmdbCli)

		// 搜索探索上下文 -> 0 WARN
		_, _ = adapter.RecognizeMedia(metadata.WithSearchMode(ctx), &domain.ParsedMedia{
			Title: "Search Context Miss One",
			Type:  domain.MediaTypeTV,
		})
		if warns := capture.snapshot(); len(warns) != 0 {
			t.Fatalf("WithSearchMode 下的 RecognizeMedia 正常未命中不应输出 WARN，实际=%v", warns)
		}

		// 常规整理/刮削上下文 -> 保留 WARN
		capture.reset()
		_, _ = adapter.RecognizeMedia(ctx, &domain.ParsedMedia{
			Title: "Transfer Context Miss Two",
			Type:  domain.MediaTypeTV,
		})
		if warns := capture.snapshot(); len(warns) == 0 {
			t.Fatalf("常规 RecognizeMedia 正常未命中应保留 WARN")
		}
	})
}
