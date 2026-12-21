package metadata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestAuditBatch3_A08_TMDB429RetryAfterBackoffAndRecovery(t *testing.T) {
	const v3Key = "0123456789abcdef0123456789abcdef"

	t.Run("transient_429_with_retry_after_succeeds_on_retry", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hits.Add(1)
			if n <= 2 {
				w.Header().Set("Retry-After", "0.02")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":    27205,
				"title": "盗梦空间",
			})
		}))
		defer srv.Close()

		cli := NewTMDBClient(TMDBConfig{
			APIKeyOrToken: v3Key,
			BaseURL:       srv.URL,
			HTTPClient:    srv.Client(),
		})
		start := time.Now()
		var out map[string]any
		if err := cli.getJSON(context.Background(), "/movie/27205", nil, &out); err != nil {
			t.Fatalf("前两次 429 后第 3 次应退避恢复成功，实际 err=%v", err)
		}
		elapsed := time.Since(start)
		if hits.Load() != 3 {
			t.Fatalf("期望精确请求 3 次（2 次 429 + 1 次成功），实际=%d", hits.Load())
		}
		if elapsed < 30*time.Millisecond {
			t.Fatalf("期望遵守 Retry-After 退避时长（>=30ms），实际=%v", elapsed)
		}
		if out["title"] != "盗梦空间" {
			t.Fatalf("解析结果异常: %+v", out)
		}
	})

	t.Run("huge_retry_after_is_clamped_and_http_date_parsed", func(t *testing.T) {
		now := time.Now().UTC()
		if got := parseTMDBRetryAfter("3600", now, 50*time.Millisecond, 200*time.Millisecond); got != 200*time.Millisecond {
			t.Fatalf("超大 Retry-After 应被钳制到上限 200ms，实际=%v", got)
		}
		httpDate := now.Add(10 * time.Minute).Format(http.TimeFormat)
		if got := parseTMDBRetryAfter(httpDate, now, 50*time.Millisecond, 150*time.Millisecond); got != 150*time.Millisecond {
			t.Fatalf("HTTP-Date 超出上限时应被钳制到 150ms，实际=%v", got)
		}
		if got := parseTMDBRetryAfter("invalid", now, 40*time.Millisecond, 200*time.Millisecond); got != 40*time.Millisecond {
			t.Fatalf("非法 Retry-After 应回退到默认退避 40ms，实际=%v", got)
		}
	})

	t.Run("ctx_cancel_during_429_backoff_exits_immediately", func(t *testing.T) {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		cli := NewTMDBClient(TMDBConfig{
			APIKeyOrToken: v3Key,
			BaseURL:       srv.URL,
			HTTPClient:    srv.Client(),
		})
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(40 * time.Millisecond)
			cancel()
		}()

		start := time.Now()
		var out map[string]any
		err := cli.getJSON(ctx, "/movie/27205", nil, &out)
		elapsed := time.Since(start)
		if err == nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("退避期间 ctx 取消应立即返回 context.Canceled，实际 err=%v", err)
		}
		if elapsed > 400*time.Millisecond {
			t.Fatalf("ctx 取消应即时退出而非等待完整 Retry-After，实际耗时=%v", elapsed)
		}
		if hits.Load() != 1 {
			t.Fatalf("退避期取消不应发出重试请求，实际 hits=%d", hits.Load())
		}
		if strings.Contains(err.Error(), v3Key) || strings.Contains(err.Error(), "api_key") {
			t.Fatalf("取消错误不得泄露 api_key: %v", err)
		}
	})
}

func TestAuditBatch3_A08_TMDBConcurrencySemaphoreBound(t *testing.T) {
	const (
		v3Key   = "0123456789abcdef0123456789abcdef"
		maxConc = 3
		total   = 18
	)
	var (
		inFlight     atomic.Int32
		peakInFlight atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := peakInFlight.Load()
			if cur <= prev || peakInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
		inFlight.Add(-1)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))
	defer srv.Close()

	cli := NewTMDBClient(TMDBConfig{
		APIKeyOrToken:  v3Key,
		BaseURL:        srv.URL,
		HTTPClient:     srv.Client(),
		MaxConcurrency: maxConc,
	})

	var wg sync.WaitGroup
	errCh := make(chan error, total)
	for i := 0; i < total; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out map[string]any
			if err := cli.getJSON(context.Background(), fmt.Sprintf("/movie/%d", 1000+idx), nil, &out); err != nil {
				errCh <- err
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("并发信号量下请求不应失败: %v", err)
	}
	peak := peakInFlight.Load()
	if peak > maxConc {
		t.Fatalf("并发在途请求突破信号量上界: peak=%d > maxConc=%d", peak, maxConc)
	}
	if peak < 2 {
		t.Fatalf("期望存在并发请求（验证非完全串行），实际 peak=%d", peak)
	}
}

func TestAuditBatch3_A08_RecognizeTransient429NotFatal(t *testing.T) {
	if isFatalTMDBSearchErr(errors.New("TMDB HTTP 429 (/search/movie)")) {
		t.Fatalf("HTTP 429 属于瞬态限流，不得被判定为致命错误")
	}
	if !isFatalTMDBSearchErr(errors.New("TMDB HTTP 401 (/search/movie)")) {
		t.Fatalf("HTTP 401 鉴权失败应维持致命错误语义")
	}

	// 场景：首轮识别首次遇到瞬态 429 后经 Retry-After 退避成功，直接准确命中正主，零误判零熔断污染
	var searchHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/search/movie":
			if searchHits.Add(1) == 1 {
				w.Header().Set("Retry-After", "0.01")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"results": []map[string]any{
					{
						"id":             27205,
						"title":          "盗梦空间",
						"original_title": "Inception",
						"release_date":   "2010-07-16",
						"poster_path":    "/inception.jpg",
						"vote_count":     35000,
					},
				},
			})
		case "/movie/27205":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             27205,
				"title":          "盗梦空间",
				"original_title": "Inception",
				"release_date":   "2010-07-16",
				"poster_path":    "/inception.jpg",
				"external_ids":   map[string]any{"imdb_id": "tt1375666"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	tmdb := NewTMDBClient(TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       srv.URL,
		HTTPClient:    srv.Client(),
	})
	agg := NewAggregator(AggregatorConfig{TMDB: tmdb})
	res, err := agg.Scrape(context.Background(), ScrapeQuery{
		Title:         "Inception",
		ENName:        "Inception",
		Year:          "2010",
		MediaType:     domain.MediaTypeMovie,
		RecognizeMode: true,
	})
	if err != nil || res == nil || res.Media == nil {
		t.Fatalf("瞬态 429 应经退避重试后识别成功，实际 res=%+v err=%v", res, err)
	}
	if res.Media.TMDBID != 27205 {
		t.Fatalf("期望识别 TMDBID=27205，实际=%d", res.Media.TMDBID)
	}
}
