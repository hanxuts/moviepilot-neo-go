package chain

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

type livenessRoundTripFunc func(*http.Request) (*http.Response, error)

func (f livenessRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestSiteChainTestSiteLivenessDetailed_SubdomainMTorrentAndSanitization(t *testing.T) {
	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatalf("NewBundleRegistry 失败: %v", err)
	}

	t.Run("kp.m-team.cc 仅配置 APIKey 时走 POST /api/member/profile 测活成功", func(t *testing.T) {
		var sawPath atomic.Value
		var sawMethod atomic.Value
		var sawAPIKey atomic.Value

		cli := &http.Client{
			Transport: livenessRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				sawPath.Store(req.URL.Path)
				sawMethod.Store(req.Method)
				sawAPIKey.Store(req.Header.Get("x-api-key"))
				body := `{"code":"0","message":"SUCCESS","data":{"id":"1001","username":"tester","memberCount":{"uploaded":"1024","downloaded":"512","bonus":100,"shareRate":2.0}}}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewBufferString(body)),
					Request:    req,
				}, nil
			}),
		}
		ude := indexer.NewUserDataEngine(cli)
		sc := NewSiteChain(reg, nil, nil, ude, nil)

		ok, detail := sc.TestSiteLivenessDetailed(context.Background(), indexer.RuntimeSiteConfig{
			ID:       11,
			Name:     "M-Team",
			Domain:   "kp.m-team.cc",
			URL:      "https://kp.m-team.cc/",
			APIKey:   "mock-ak",
			Token:    "",
			IsActive: true,
		})
		if !ok || detail != "" {
			t.Fatalf("期望 kp.m-team.cc 测活成功，实际 ok=%v detail=%q", ok, detail)
		}
		if got, _ := sawMethod.Load().(string); got != http.MethodPost {
			t.Fatalf("期望 POST 请求，实际=%q", got)
		}
		if got, _ := sawPath.Load().(string); !strings.HasSuffix(got, "/member/profile") {
			t.Fatalf("期望请求 /member/profile，实际=%q", got)
		}
		if got, _ := sawAPIKey.Load().(string); got != "mock-ak" {
			t.Fatalf("期望携带 x-api-key=mock-ak，实际=%q", got)
		}
	})

	t.Run("MTorrent 401/502 与网络异常返回脱敏明细，绝不泄露凭据", func(t *testing.T) {
		secretKey := "mock-ak-super-secret-value"
		for _, statusCode := range []int{http.StatusUnauthorized, http.StatusBadGateway} {
			cli := &http.Client{
				Transport: livenessRoundTripFunc(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: statusCode,
						Header:     http.Header{"Content-Type": []string{"application/json"}},
						Body:       io.NopCloser(bytes.NewBufferString(`{"code":1,"message":"fail"}`)),
						Request:    req,
					}, nil
				}),
			}
			ude := indexer.NewUserDataEngine(cli)
			sc := NewSiteChain(reg, nil, nil, ude, nil)

			ok, detail := sc.TestSiteLivenessDetailed(context.Background(), indexer.RuntimeSiteConfig{
				ID:       12,
				Name:     "M-Team",
				Domain:   "kp.m-team.cc",
				URL:      "https://kp.m-team.cc/",
				APIKey:   secretKey,
				IsActive: true,
			})
			if ok {
				t.Fatalf("HTTP %d 应测活失败", statusCode)
			}
			if detail == "" || !strings.Contains(detail, "HTTP") {
				t.Fatalf("失败明细应包含 HTTP 状态码，实际=%q", detail)
			}
			if strings.Contains(detail, secretKey) {
				t.Fatalf("测活失败明细泄露凭据: %q", detail)
			}
		}

		// 验证 sanitizeLivenessDetail 会脱敏 URL query 参数、Header、Bearer 及原始 secret 且限制长度
		raw := "请求 https://tracker.example.test/api?apikey=" + secretKey + "&passkey=pk_999 失败 x-api-key: " + secretKey + " Authorization: Bearer tok_abc123 " + strings.Repeat("x", 220)
		cleaned := sanitizeLivenessDetail(raw, secretKey)
		for _, leak := range []string{secretKey, "pk_999", "tok_abc123"} {
			if strings.Contains(cleaned, leak) {
				t.Fatalf("sanitizeLivenessDetail 未脱敏 %q: %q", leak, cleaned)
			}
		}
		if len([]rune(cleaned)) > maxLivenessDetailRunes {
			t.Fatalf("脱敏明细超长: runes=%d", len([]rune(cleaned)))
		}
	})

	t.Run("公开站 HTTP 503 与无有效用户数据返回明确原因", func(t *testing.T) {
		failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer failSrv.Close()

		sc := NewSiteChain(reg, nil, nil, nil, nil)
		ok, detail := sc.TestSiteLivenessDetailed(context.Background(), indexer.RuntimeSiteConfig{
			Domain: "mikanani.me",
			URL:    failSrv.URL,
			Public: true,
		})
		if ok || !strings.Contains(detail, "HTTP 503") {
			t.Fatalf("公开站 503 应返回 HTTP 503 明细，实际 ok=%v detail=%q", ok, detail)
		}

		emptyDataSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html><body>empty</body></html>"))
		}))
		defer emptyDataSrv.Close()

		ude := indexer.NewUserDataEngine(emptyDataSrv.Client())
		sc2 := NewSiteChain(reg, nil, nil, ude, nil)
		ok2, detail2 := sc2.TestSiteLivenessDetailed(context.Background(), indexer.RuntimeSiteConfig{
			Domain: "custom-private.example",
			URL:    emptyDataSrv.URL,
			Cookie: "uid=1",
		})
		if ok2 || !strings.Contains(detail2, "未提取到有效用户信息") {
			t.Fatalf("空用户信息应返回明确提示，实际 ok=%v detail=%q", ok2, detail2)
		}
	})

	t.Run("RefreshSingleUserData 兼容存量 domain=kp.m-team.cc 匹配", func(t *testing.T) {
		cli := &http.Client{
			Transport: livenessRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				body := `{"code":"0","message":"SUCCESS","data":{"id":"2002","username":"subtester","memberCount":{"uploaded":"2048","downloaded":"1024","bonus":50,"shareRate":2.0}}}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewBufferString(body)),
					Request:    req,
				}, nil
			}),
		}
		repo := &memCCRSSSiteRepo{
			sites: []indexer.RuntimeSiteConfig{
				{
					ID:       88,
					Name:     "M-Team",
					Domain:   "kp.m-team.cc",
					URL:      "https://kp.m-team.cc/",
					APIKey:   "mock-ak",
					IsActive: true,
				},
			},
		}
		ude := indexer.NewUserDataEngine(cli)
		authMgr := newAuthenticatedTestSiteAuth(t, reg)
		sc := NewSiteChain(reg, authMgr, nil, ude, repo)

		ud, err := sc.RefreshSingleUserData(context.Background(), "kp.m-team.cc")
		if err != nil || ud == nil || ud.Username != "subtester" {
			t.Fatalf("RefreshSingleUserData(kp.m-team.cc) 失败: err=%v ud=%+v", err, ud)
		}
	})
}
