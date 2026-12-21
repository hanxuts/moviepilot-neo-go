package metadata

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestHunt06_AggregatorScrapeDistinguishesZeroHitFromUpstreamError(t *testing.T) {
	ctx := context.Background()

	t.Run("所有上游无错误未命中返回哨兵错误ErrNoMetadataResult", func(t *testing.T) {
		tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[]}`))
		}))
		defer tmdbSrv.Close()

		agg := NewAggregator(AggregatorConfig{
			TMDB: NewTMDBClient(TMDBConfig{BaseURL: tmdbSrv.URL, APIKeyOrToken: "test-key"}),
		})
		res, err := agg.Scrape(ctx, ScrapeQuery{
			Title:      "Nonexistent Title Zero Hit",
			MediaType:  domain.MediaTypeMovie,
			SearchMode: true,
		})
		if res != nil {
			t.Fatalf("期望零命中返回 nil 结果，实际=%+v", res)
		}
		if !errors.Is(err, ErrNoMetadataResult) {
			t.Fatalf("无上游错误零命中必须返回 ErrNoMetadataResult，实际 err=%v", err)
		}
		if strings.Contains(err.Error(), "map[]") {
			t.Fatalf("零命中错误文案不应泄露原始 map[]，实际 err=%v", err)
		}
	})

	t.Run("真实上游报错不返回ErrNoMetadataResult并保留原始错误信息", func(t *testing.T) {
		tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer tmdbSrv.Close()

		agg := NewAggregator(AggregatorConfig{
			TMDB: NewTMDBClient(TMDBConfig{BaseURL: tmdbSrv.URL, APIKeyOrToken: "test-key"}),
		})
		res, err := agg.Scrape(ctx, ScrapeQuery{
			Title:      "Upstream Error Title",
			MediaType:  domain.MediaTypeMovie,
			SearchMode: true,
		})
		if res != nil {
			t.Fatalf("上游失败不应返回结果，实际=%+v", res)
		}
		if err == nil {
			t.Fatalf("真实上游 500 必须返回非 nil 错误")
		}
		if errors.Is(err, ErrNoMetadataResult) {
			t.Fatalf("真实上游报错不得伪装为 ErrNoMetadataResult，实际 err=%v", err)
		}
	})
}
