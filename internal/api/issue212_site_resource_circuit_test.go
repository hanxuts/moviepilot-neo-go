package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func TestIssue212_SiteResourceSkipsRSSFallbackWhenCircuitOpen(t *testing.T) {
	ctx := context.Background()

	var rssHits atomic.Int32
	rssSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rssHits.Add(1)
		w.Header().Set("Content-Type", "application/rss+xml; charset=utf-8")
		_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>TestSite</title><item><title>Fallback.Sample.2026.1080p</title><link>https://testsite.example.com/details.php?id=10</link><enclosure url="https://testsite.example.com/download.php?id=10" length="2048" type="application/x-bittorrent"/></item></channel></rss>`))
	}))
	defer rssSrv.Close()

	tmpRoot := t.TempDir()
	cfgDir := filepath.Join(tmpRoot, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3896,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "issue212.db"),
		DBWALEnable:                      true,
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass123!",
		SecretKey:                        "issue212_secret_0123456789abcdef0123456789abcdef",
		ResourceSecretKey:                "issue212_res_secret_0123456789abcdef0123456789ab",
		APIToken:                         "issue212_api_token",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	bus := eventbus.New(16)
	t.Cleanup(func() { bus.Close() })

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	sentinel := indexer.NewSiteHealthSentinel(bus)
	srv := NewServer(Dependencies{
		DB:           database,
		Config:       cfgMgr,
		Logs:         logMgr,
		Cache:        cache.NewShardedLRU(64, 4),
		Bus:          bus,
		Auth:         authSvc,
		SiteSentinel: sentinel,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	siteRow, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:     "TestSite",
		Domain:   "testsite.example.com",
		URL:      "https://testsite.example.com",
		RSS:      rssSrv.URL + "/rss.xml",
		IsActive: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	adminTok, _ := loginUserTokens(t, ts.URL, "admin", "AdminPass123!")

	// 1. 将站点置为熔断冷却态：请求 /api/v1/site/resource/{id} 必须跳过 RSS 兜底（上游命中=0）并快速返回 200 []
	for i := 0; i < indexer.DefaultCircuitThreshold; i++ {
		sentinel.RecordFailure(ctx, siteRow.Domain, "HTTP 522", false)
	}
	if open, _ := sentinel.IsCircuitOpen(siteRow.Domain, false); !open {
		t.Fatal("前置条件失败：站点应处于熔断状态")
	}

	resp, body := doG5RawReq(t, ts.URL, "Bearer "+adminTok, "", http.MethodGet, fmt.Sprintf("/api/v1/site/resource/%d", siteRow.ID), "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("已熔断站点 GET /api/v1/site/resource/{id} 期望返回 200 空列表，实际 status=%d body=%s", resp.StatusCode, string(body))
	}
	var emptyList []domain.TorrentInfo
	if err := json.Unmarshal(body, &emptyList); err != nil {
		t.Fatalf("响应 JSON 解析失败: %v body=%s", err, string(body))
	}
	if len(emptyList) != 0 {
		t.Fatalf("已熔断站点应返回空列表，实际 len=%d", len(emptyList))
	}
	if got := rssHits.Load(); got != 0 {
		t.Fatalf("已熔断站点必须跳过 RSS 兜底，期望 RSS 上游命中 0 次，实际=%d", got)
	}

	// 2. 解除熔断后，同接口应正常回退拉取 RSS 返回种子列表
	sentinel.RecordSuccess(siteRow.Domain)
	resp2, body2 := doG5RawReq(t, ts.URL, "Bearer "+adminTok, "", http.MethodGet, fmt.Sprintf("/api/v1/site/resource/%d", siteRow.ID), "")
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("恢复健康后 GET /api/v1/site/resource/{id} 期望 200，实际 status=%d body=%s", resp2.StatusCode, string(body2))
	}
	var recoveredList []domain.TorrentInfo
	if err := json.Unmarshal(body2, &recoveredList); err != nil {
		t.Fatalf("恢复后响应 JSON 解析失败: %v body=%s", err, string(body2))
	}
	if len(recoveredList) != 1 || recoveredList[0].Title != "Fallback.Sample.2026.1080p" {
		t.Fatalf("恢复健康后应通过 RSS 兜底返回 1 条种子，实际=%+v", recoveredList)
	}
	if got := rssHits.Load(); got != 1 {
		t.Fatalf("恢复健康后期望 RSS 上游命中 1 次，实际=%d", got)
	}
}
