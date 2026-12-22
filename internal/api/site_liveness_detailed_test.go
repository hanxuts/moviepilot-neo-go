package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type siteLivenessAPIRT func(*http.Request) (*http.Response, error)

func (f siteLivenessAPIRT) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestHandleTestSite_SubdomainMTorrentAndDetailedSanitizedError(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatalf("NewBundleRegistry 失败: %v", err)
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "user.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	logMgr, err := logging.NewManager(logging.Config{LogDir: filepath.Join(tmpDir, "logs")})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	boot := &config.BootstrapConfig{
		SecretKey:         "test-liveness-detail-secret-32-by",
		ResourceSecretKey: "test-liveness-detail-res-key-32-b",
		Superuser:         "admin",
		SuperuserPassword: "AdminPassword123!",
	}
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	user, err := database.GetUserByName(ctx, "admin")
	if err != nil || user == nil {
		t.Fatalf("获取管理员失败: %v", err)
	}
	jwtTok, err := authSvc.CreateToken(user.ID, user.Name, true, 2, auth.PurposeAuthentication, auth.ComputePasswordFingerprint(boot.SecretKey, user.HashedPassword), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	var mode atomic.Int32 // 0: 200 ok, 1: 401, 2: 502 with secret echo attempt
	const mockAPIKey = "mock-ak"

	mockCli := &http.Client{
		Transport: siteLivenessAPIRT(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/member/profile") {
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(bytes.NewBufferString("unexpected request")),
					Request:    req,
				}, nil
			}
			if req.Header.Get("x-api-key") != mockAPIKey {
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Body:       io.NopCloser(bytes.NewBufferString(`{"code":401,"message":"invalid key"}`)),
					Request:    req,
				}, nil
			}
			switch mode.Load() {
			case 0:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewBufferString(`{"code":"0","message":"SUCCESS","data":{"id":"77","username":"mtuser","memberCount":{"uploaded":"4096","downloaded":"1024","bonus":10,"shareRate":4.0}}}`)),
					Request:    req,
				}, nil
			case 1:
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewBufferString(`{"code":401,"message":"unauthorized"}`)),
					Request:    req,
				}, nil
			default:
				return &http.Response{
					StatusCode: http.StatusBadGateway,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewBufferString(`{"code":502,"message":"bad gateway"}`)),
					Request:    req,
				}, nil
			}
		}),
	}

	bus := eventbus.New(64)
	defer bus.Close()
	sentinel := indexer.NewSiteHealthSentinel(bus)
	ude := indexer.NewUserDataEngine(mockCli)
	siteChain := chain.NewSiteChain(reg, nil, sentinel, ude, chain.NewDBSiteRepository(database))

	srv := api.NewServer(api.Dependencies{
		DB:           database,
		Auth:         authSvc,
		Logs:         logMgr,
		SiteChain:    siteChain,
		SiteSentinel: sentinel,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	siteRow, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "M-Team",
		Domain:   "kp.m-team.cc",
		URL:      "https://kp.m-team.cc/",
		APIKey:   mockAPIKey,
		Token:    "",
		IsActive: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	callTest := func() (bool, string) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/site/test/"+strconv.FormatInt(siteRow.ID, 10), nil)
		req.Header.Set("Authorization", "Bearer "+jwtTok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var res struct {
			Success bool   `json:"success"`
			Message string `json:"message"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&res); err != nil {
			t.Fatal(err)
		}
		return res.Success, res.Message
	}

	// 1. 正常：带 domain="kp.m-team.cc", APIKey="mock-ak" 真正走 POST /api/member/profile 测活成功
	mode.Store(0)
	ok, msg := callTest()
	if !ok {
		t.Fatalf("kp.m-team.cc 测活应成功，实际 ok=%v msg=%q", ok, msg)
	}

	// 2. 401 鉴权失败：透出具体原因且不泄露 APIKey
	mode.Store(1)
	ok, msg = callTest()
	if ok || !strings.HasPrefix(msg, "站点测活失败或凭证已失效：") || !strings.Contains(msg, "401") {
		t.Fatalf("401 应透出含状态码的具体失败原因，实际 ok=%v msg=%q", ok, msg)
	}
	if strings.Contains(msg, mockAPIKey) {
		t.Fatalf("错误提示泄露了 APIKey: %q", msg)
	}

	// 3. 502 上游异常：透出 HTTP 502 明细并同步写入 sitestatistic
	mode.Store(2)
	ok, msg = callTest()
	if ok || !strings.HasPrefix(msg, "站点测活失败或凭证已失效：") || !strings.Contains(msg, "502") {
		t.Fatalf("502 应透出含状态码的具体失败原因，实际 ok=%v msg=%q", ok, msg)
	}
	stats, err := database.ListSiteStatistics(ctx)
	if err != nil || len(stats) != 1 {
		t.Fatalf("查询 sitestatistic 失败: err=%v stats=%+v", err, stats)
	}
	noteMap, _ := stats[0].Note.(map[string]any)
	lastErr, _ := noteMap["last_error"].(string)
	if !strings.Contains(lastErr, "502") || strings.Contains(lastErr, mockAPIKey) {
		t.Fatalf("sitestatistic.last_error 异常或泄露凭据: %q", lastErr)
	}
}
