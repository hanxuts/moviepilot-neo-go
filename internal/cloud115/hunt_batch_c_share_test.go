package cloud115

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// TestHunt207_SnapShareTreePropagatesSubdirErrors 验证 HUNT2-07：
// 子目录递归拉取发生 state=false、ctx.Canceled 或 CloudGuard 冻结时，SnapShareTree 必须向上返回错误而非静默吞错。
func TestHunt207_SnapShareTreePropagatesSubdirErrors(t *testing.T) {
	t.Run("子目录返回state=false必须向上报错", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/share/snap" {
				http.NotFound(w, r)
				return
			}
			cid := r.URL.Query().Get("cid")
			if cid == "0" {
				_, _ = w.Write([]byte(`{"state":true,"data":{"count":1,"list":[{"cid":"sub_bad","n":"Season 1"}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"state":false,"error":"share expired"}`))
		}))
		defer srv.Close()

		cli := NewClient(Config{
			StorageSlug:   "u115",
			WebAPIBaseURL: srv.URL,
			Cookies:       []CookieCredential{{ID: "c1", App: AppWeb, Cookie: "UID=1;CID=2;SEID=3"}},
			APIQPS:        100,
		})
		defer cli.Close()

		nodes, err := cli.SnapShareTree(context.Background(), "sw_test_err", "1234", 3)
		if err == nil {
			t.Fatalf("HUNT2-07: 子目录返回 state=false 时 SnapShareTree 必须返回错误，实际 err=nil nodes=%+v", nodes)
		}
	})

	t.Run("子目录递归期间ctx取消必须返回Canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cid := r.URL.Query().Get("cid")
			if cid == "0" {
				_, _ = w.Write([]byte(`{"state":true,"data":{"count":1,"list":[{"cid":"sub_cancel","n":"Movies"}]}}`))
				return
			}
			cancel()
			<-r.Context().Done()
		}))
		defer srv.Close()

		cli := NewClient(Config{
			StorageSlug:   "u115",
			WebAPIBaseURL: srv.URL,
			Cookies:       []CookieCredential{{ID: "c1", App: AppWeb, Cookie: "UID=1;CID=2;SEID=3"}},
			APIQPS:        100,
		})
		defer cli.Close()

		_, err := cli.SnapShareTree(ctx, "sw_test_cancel", "1234", 3)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("HUNT2-07: 子目录递归期间取消 ctx 应返回 context.Canceled，实际=%v", err)
		}
	})

	t.Run("子目录递归前触发CloudGuard冻结必须向上返回ErrCloudGuardFrozen", func(t *testing.T) {
		var cli *Client
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("cid") == "0" {
				// 模拟根目录拉取刚结束即触发全局风控冻结
				cli.qos.TripGuard(context.Background(), "test_freeze", time.Minute)
				_, _ = w.Write([]byte(`{"state":true,"data":{"count":1,"list":[{"cid":"sub_frozen","n":"Docs"}]}}`))
				return
			}
			t.Errorf("全局冻结后不应再发出子目录 HTTP 请求")
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer srv.Close()

		cli = NewClient(Config{
			StorageSlug:   "u115",
			WebAPIBaseURL: srv.URL,
			Cookies:       []CookieCredential{{ID: "c1", App: AppWeb, Cookie: "UID=1;CID=2;SEID=3"}},
			APIQPS:        100,
		})
		defer cli.Close()

		_, err := cli.SnapShareTree(context.Background(), "sw_test_frozen", "1234", 3)
		if !errors.Is(err, ErrCloudGuardFrozen) {
			t.Fatalf("HUNT2-07: 子目录触发 CloudGuard 冻结应返回 ErrCloudGuardFrozen，实际=%v", err)
		}
	})
}

// TestHunt207_SnapShareTreeAppliesQoSPerPage 验证 HUNT2-07：
// 多页（3 页）分享目录遍历时，每一页 HTTP 请求均必须通过 qos.Acquire 限流与风控熔断检查。
func TestHunt207_SnapShareTreeAppliesQoSPerPage(t *testing.T) {
	t.Run("3页分页遍历每页均受QoS限流控制", func(t *testing.T) {
		const totalCount = 450
		var httpCalls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			httpCalls.Add(1)
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			if limit <= 0 {
				limit = 200
			}
			end := offset + limit
			if end > totalCount {
				end = totalCount
			}
			type rawItem struct {
				FID string `json:"fid"`
				N   string `json:"n"`
				S   int64  `json:"s"`
			}
			items := make([]rawItem, 0, max(0, end-offset))
			for i := offset; i < end; i++ {
				items = append(items, rawItem{
					FID: fmt.Sprintf("f_%03d", i),
					N:   fmt.Sprintf("episode_%03d.mkv", i),
					S:   1024,
				})
			}
			payload := map[string]any{
				"state": true,
				"data": map[string]any{
					"count": totalCount,
					"list":  items,
				},
			}
			_ = json.NewEncoder(w).Encode(payload)
		}))
		defer srv.Close()

		// 20 QPS => 50ms/次；单令牌平滑桶第 1 页立得，第 2、3 页各需等待 50ms（理论总耗时 >= 100ms）
		cli := NewClient(Config{
			StorageSlug:   "u115",
			WebAPIBaseURL: srv.URL,
			Cookies:       []CookieCredential{{ID: "c1", App: AppWeb, Cookie: "UID=1;CID=2;SEID=3"}},
			APIQPS:        20,
		})
		defer cli.Close()

		start := time.Now()
		nodes, err := cli.SnapShareTree(context.Background(), "sw_paged", "abcd", 2)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("3 页分享遍历失败: %v", err)
		}
		if len(nodes) != totalCount {
			t.Fatalf("期望拉取 %d 条文件，实际=%d", totalCount, len(nodes))
		}
		if got := httpCalls.Load(); got != 3 {
			t.Fatalf("期望发起 3 次分页 HTTP 请求，实际=%d", got)
		}
		if got := cli.qos.p1Count.Load(); got != 3 {
			t.Fatalf("HUNT2-07: 3 页分页遍历必须触发 3 次 QoS Acquire(P1)，实际=%d", got)
		}
		if elapsed < 80*time.Millisecond {
			t.Fatalf("HUNT2-07: 20 QPS 下 3 页请求耗时过短（%v），疑似后续分页绕过令牌桶限流", elapsed)
		}
	})

	t.Run("第2页前触发CloudGuard冻结必须阻断第2页HTTP请求", func(t *testing.T) {
		var cli *Client
		var httpCalls atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := httpCalls.Add(1)
			if n == 1 {
				cli.qos.TripGuard(context.Background(), "page2_freeze", time.Minute)
			}
			type rawItem struct {
				FID string `json:"fid"`
				N   string `json:"n"`
				S   int64  `json:"s"`
			}
			items := make([]rawItem, 200)
			for i := range items {
				items[i] = rawItem{FID: fmt.Sprintf("f_%d", i), N: fmt.Sprintf("item_%d.mkv", i), S: 100}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"data": map[string]any{
					"count": 400,
					"list":  items,
				},
			})
		}))
		defer srv.Close()

		cli = NewClient(Config{
			StorageSlug:   "u115",
			WebAPIBaseURL: srv.URL,
			Cookies:       []CookieCredential{{ID: "c1", App: AppWeb, Cookie: "UID=1;CID=2;SEID=3"}},
			APIQPS:        100,
		})
		defer cli.Close()

		_, err := cli.SnapShareTree(context.Background(), "sw_paged_freeze", "abcd", 2)
		if !errors.Is(err, ErrCloudGuardFrozen) {
			t.Fatalf("HUNT2-07: 第 2 页前触发冻结应返回 ErrCloudGuardFrozen，实际=%v", err)
		}
		if got := httpCalls.Load(); got != 1 {
			t.Fatalf("HUNT2-07: 冻结后不应再发出第 2 页 HTTP 请求，实际请求数=%d", got)
		}
	})
}
