package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

// h03ConcurrentQBStubDriver 模拟 qBittorrent 并发添加行为：
// 即使并发收到相同种子，AddTorrent 也返回 AlreadyExists=false 与相同 Hash（复现 LOOP10-01 根因）。
type h03ConcurrentQBStubDriver struct {
	downloader.Downloader
	name      string
	fixedHash string
	addDelay  time.Duration
	addCalls  atomic.Int32
}

func (d *h03ConcurrentQBStubDriver) Name() string                         { return d.name }
func (d *h03ConcurrentQBStubDriver) Type() string                         { return downloader.TypeQBittorrent }
func (d *h03ConcurrentQBStubDriver) Ping(context.Context) (string, error) { return "v5.0.4", nil }
func (d *h03ConcurrentQBStubDriver) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return nil, nil
}
func (d *h03ConcurrentQBStubDriver) AddTorrent(_ context.Context, opts downloader.AddOptions) (*downloader.AddResult, error) {
	d.addCalls.Add(1)
	if d.addDelay > 0 {
		time.Sleep(d.addDelay)
	}
	h := d.fixedHash
	if h == "" {
		hashes, _ := downloader.ExtractInfoHashes(opts.TorrentBytes, firstNonEmptyAPI(opts.Magnet, opts.URL))
		h = hashes.Primary()
	}
	return &downloader.AddResult{
		Hash:          h,
		Name:          "Demo.Movie.2024.1080p.WEB-DL",
		AlreadyExists: false,
	}, nil
}
func (d *h03ConcurrentQBStubDriver) StartTorrents(context.Context, []string) error { return nil }
func (d *h03ConcurrentQBStubDriver) StopTorrents(context.Context, []string) error  { return nil }
func (d *h03ConcurrentQBStubDriver) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *h03ConcurrentQBStubDriver) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (d *h03ConcurrentQBStubDriver) RemoveTorrentTags(context.Context, []string, []string) error {
	return nil
}
func (d *h03ConcurrentQBStubDriver) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *h03ConcurrentQBStubDriver) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *h03ConcurrentQBStubDriver) Reannounce(context.Context, []string) error { return nil }
func (d *h03ConcurrentQBStubDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}

// TestBatchH03_Loop10_01_ConcurrentDownloadAddDedup 验证 LOOP10-01：
// 1. Web POST /api/v1/download/add 多并发提交同一种子仅写 1 条 downloadhistory 且仅发 1 次 EventDownloadAdded；
// 2. Web + MCP download_add 跨入口混合并发提交同一种子同样受共享 (downloader, hash) 互斥锁保护，仅 1 条历史 + 1 次事件；
// 3. 裸 URL 提交（无预提取 hash，由下载器返回 canonical hash）多并发同样仅 1 条历史 + 1 次事件。
func TestBatchH03_Loop10_01_ConcurrentDownloadAddDedup(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	const apiKey = "h03_loop10_test_api_token"
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3899,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "h03_loop10_01.db"),
		DBWALEnable:                      true,
		SecretKey:                        "h03_loop10_secret_key_001",
		ResourceSecretKey:                "h03_loop10_res_secret_key_001",
		APIToken:                         apiKey,
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("创建日志管理器失败: %v", err)
	}
	defer func() { _ = logMgr.Close(ctx) }()

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("初始化默认管理员失败: %v", err)
	}

	bus := eventbus.New(4)
	var addedEventCount atomic.Int32
	bus.Subscribe(domain.EventDownloadAdded, func(_ context.Context, _ domain.Event) {
		addedEventCount.Add(1)
	})

	drv := &h03ConcurrentQBStubDriver{
		name:     "TestQB",
		addDelay: 20 * time.Millisecond,
	}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "TestQB",
		Type:    downloader.TypeQBittorrent,
		Default: true,
		Enabled: true,
	}, drv)

	srv := NewServer(Dependencies{
		Config:     cfgMgr,
		DB:         database,
		Auth:       authSvc,
		Logs:       logMgr,
		Downloader: dlMgr,
		Bus:        bus,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	postDownloadAdd := func(body map[string]any) {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/download/add", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-API-KEY", apiKey)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("POST /api/v1/download/add 失败: %v", err)
			return
		}
		defer resp.Body.Close()
		var apiResp APIResponse
		if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
			t.Errorf("解析响应失败: %v", err)
			return
		}
		if resp.StatusCode != http.StatusOK || !apiResp.Success {
			t.Errorf("预期成功响应，实际 status=%d resp=%+v", resp.StatusCode, apiResp)
		}
	}

	t.Run("WebConcurrentSameMagnet", func(t *testing.T) {
		addedEventCount.Store(0)
		hashA := "a35d67eedb7f6578476e02d7661c22ccb459bd46"
		magnet := "magnet:?xt=urn:btih:" + hashA + "&dn=Demo.Movie.2024"
		payload := map[string]any{
			"downloader": "TestQB",
			"save_path":  "/downloads/movies",
			"tname":      "Demo.Movie.2024.1080p.WEB-DL",
			"media_in": map[string]any{
				"title":   "Demo Movie",
				"year":    "2024",
				"type":    "电影",
				"tmdb_id": 10001,
			},
			"torrent_in": map[string]any{
				"title":     "Demo.Movie.2024.1080p.WEB-DL",
				"enclosure": magnet,
				"site_name": "ExampleTracker",
			},
		}

		startGate := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				postDownloadAdd(payload)
			}()
		}
		close(startGate)
		wg.Wait()
		_ = bus.WaitIdle(ctx)

		var cnt int
		if err := database.QueryRow(ctx, `SELECT COUNT(*) FROM downloadhistory WHERE LOWER(download_hash) = ?`, hashA).Scan(&cnt); err != nil {
			t.Fatalf("查询 downloadhistory 失败: %v", err)
		}
		if cnt != 1 {
			t.Fatalf("4 并发 Web POST /download/add 必须仅写入 1 条 downloadhistory，实际=%d", cnt)
		}
		if got := addedEventCount.Load(); got != 1 {
			t.Fatalf("4 并发 Web POST /download/add 必须仅广播 1 次 EventDownloadAdded，实际=%d", got)
		}
	})

	t.Run("WebAndMCPMixedConcurrentSameMagnet", func(t *testing.T) {
		addedEventCount.Store(0)
		hashB := "b45d67eedb7f6578476e02d7661c22ccb459bd47"
		magnet := "magnet:?xt=urn:btih:" + hashB + "&dn=Demo.Mixed.2024"
		webPayload := map[string]any{
			"downloader": "TestQB",
			"save_path":  "/downloads/movies",
			"tname":      "Demo.Mixed.2024.1080p",
			"torrent_in": map[string]any{
				"title":     "Demo.Mixed.2024.1080p",
				"enclosure": magnet,
				"site_name": "ExampleTracker",
			},
		}
		mcpAdapter := &mcpDownloadAdapter{deps: srv.deps}

		startGate := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 2; i++ {
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-startGate
				postDownloadAdd(webPayload)
			}()
			go func() {
				defer wg.Done()
				<-startGate
				ok, msg, _, err := mcpAdapter.Add(ctx, "admin", map[string]any{
					"downloader": "TestQB",
					"save_path":  "/downloads/movies",
					"title":      "Demo.Mixed.2024.1080p",
					"enclosure":  magnet,
					"site_name":  "ExampleTracker",
				})
				if err != nil || !ok {
					t.Errorf("MCP download_add 失败: ok=%v msg=%s err=%v", ok, msg, err)
				}
			}()
		}
		close(startGate)
		wg.Wait()
		_ = bus.WaitIdle(ctx)

		var cnt int
		if err := database.QueryRow(ctx, `SELECT COUNT(*) FROM downloadhistory WHERE LOWER(download_hash) = ?`, hashB).Scan(&cnt); err != nil {
			t.Fatalf("查询 downloadhistory 失败: %v", err)
		}
		if cnt != 1 {
			t.Fatalf("Web+MCP 混合 4 并发必须仅写入 1 条 downloadhistory，实际=%d", cnt)
		}
		if got := addedEventCount.Load(); got != 1 {
			t.Fatalf("Web+MCP 混合 4 并发必须仅广播 1 次 EventDownloadAdded，实际=%d", got)
		}
	})

	t.Run("PostAddCanonicalHashFallbackLock", func(t *testing.T) {
		addedEventCount.Store(0)
		hashC := "c55d67eedb7f6578476e02d7661c22ccb459bd48"
		drv.fixedHash = hashC
		defer func() { drv.fixedHash = "" }()

		mcpAdapter := &mcpDownloadAdapter{deps: srv.deps}
		startGate := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				ok, msg, _, err := mcpAdapter.Add(ctx, "admin", map[string]any{
					"downloader": "TestQB",
					"save_path":  "/downloads/movies",
					"title":      "Demo.RemoteURL.2024",
					"enclosure":  "https://example.test/public/download.torrent",
				})
				if err != nil || !ok {
					t.Errorf("MCP 裸 URL 提交失败: ok=%v msg=%s err=%v", ok, msg, err)
				}
			}()
		}
		close(startGate)
		wg.Wait()
		_ = bus.WaitIdle(ctx)

		var cnt int
		if err := database.QueryRow(ctx, `SELECT COUNT(*) FROM downloadhistory WHERE LOWER(download_hash) = ?`, hashC).Scan(&cnt); err != nil {
			t.Fatalf("查询 downloadhistory 失败: %v", err)
		}
		if cnt != 1 {
			t.Fatalf("裸 URL 3 并发提交必须仅写入 1 条 downloadhistory，实际=%d", cnt)
		}
		if got := addedEventCount.Load(); got != 1 {
			t.Fatalf("裸 URL 3 并发提交必须仅广播 1 次 EventDownloadAdded，实际=%d", got)
		}
	})
}
