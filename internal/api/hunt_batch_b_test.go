package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type hunt04APIFailClosedDriver struct {
	mu             sync.Mutex
	returnedHash   string
	listErr        error
	setTagCalls    int
	removeTagCalls int
}

func (d *hunt04APIFailClosedDriver) Name() string                         { return "shared-qb" }
func (d *hunt04APIFailClosedDriver) Type() string                         { return downloader.TypeQBittorrent }
func (d *hunt04APIFailClosedDriver) Ping(context.Context) (string, error) { return "5.0.0", nil }
func (d *hunt04APIFailClosedDriver) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.listErr != nil {
		return nil, d.listErr
	}
	return nil, nil
}
func (d *hunt04APIFailClosedDriver) AddTorrent(context.Context, downloader.AddOptions) (*downloader.AddResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return &downloader.AddResult{
		Hash:          d.returnedHash,
		Name:          "Remote.AlreadyExists.Title",
		AlreadyExists: true,
	}, nil
}
func (d *hunt04APIFailClosedDriver) StartTorrents(context.Context, []string) error { return nil }
func (d *hunt04APIFailClosedDriver) StopTorrents(context.Context, []string) error  { return nil }
func (d *hunt04APIFailClosedDriver) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *hunt04APIFailClosedDriver) SetTorrentTags(context.Context, []string, []string, bool) error {
	d.mu.Lock()
	d.setTagCalls++
	d.mu.Unlock()
	return nil
}
func (d *hunt04APIFailClosedDriver) RemoveTorrentTags(context.Context, []string, []string) error {
	d.mu.Lock()
	d.removeTagCalls++
	d.mu.Unlock()
	return nil
}
func (d *hunt04APIFailClosedDriver) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *hunt04APIFailClosedDriver) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *hunt04APIFailClosedDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *hunt04APIFailClosedDriver) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *hunt04APIFailClosedDriver) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *hunt04APIFailClosedDriver) Reannounce(context.Context, []string) error { return nil }

func newHunt04TestServer(t *testing.T, drv downloader.Downloader) (*Server, *db.DB, string) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	apiKey := "hunt04_api_token_demo"
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3894,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "hunt04_api.db"),
		DBWALEnable:                      true,
		SecretKey:                        "hunt04_secret_key_001",
		ResourceSecretKey:                "hunt04_res_secret_key_001",
		APIToken:                         apiKey,
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatalf("open db failed: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate failed: %v", err)
	}
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("new logMgr failed: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("EnsureDefaultAdmin failed: %v", err)
	}

	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.SetRequiredTags([]string{"MP-NEO"})
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "shared-qb",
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
	})
	return srv, database, apiKey
}

// TestHunt04_WebAPIAndMCPPostAddOwnershipFailClosed 验证 HUNT-04：
// 模拟 /torrents/add 返回已存在且 Post-Add /torrents/info 报错 500 或返回空，
// 断言 Web API (handleAddDownload) 与 MCP (mcpDownloadAdapter.Add) 均 Fail-Closed 返回错误，
// 且 SetTorrentTags / RemoveTorrentTags 调用次数严格为 0，downloadhistory 零写入。
func TestHunt04_WebAPIAndMCPPostAddOwnershipFailClosed(t *testing.T) {
	ctx := context.Background()
	const targetHash = "eeee111122223333444455556666777788889999"

	cases := []struct {
		name    string
		listErr error
	}{
		{name: "PostAddInfo报500错误", listErr: errors.New("qbittorrent /api/v2/torrents/info HTTP 500")},
		{name: "PostAddInfo返回空列表", listErr: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			drv := &hunt04APIFailClosedDriver{
				returnedHash: targetHash,
				listErr:      tc.listErr,
			}
			srv, database, apiKey := newHunt04TestServer(t, drv)
			ts := httptest.NewServer(srv.Handler())
			defer ts.Close()

			// 1. Web API handleAddDownload
			raw, _ := json.Marshal(map[string]any{
				"downloader": "shared-qb",
				"save_path":  "/downloads/neo/movies",
				"url":        "ftp://example.invalid/remote_item.torrent",
			})
			req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/download/", bytes.NewReader(raw))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Api-Key", apiKey)
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			var apiOut APIResponse
			_ = json.NewDecoder(resp.Body).Decode(&apiOut)
			_ = resp.Body.Close()

			if resp.StatusCode != http.StatusConflict || apiOut.Success {
				t.Fatalf("Web API Post-Add 归属查询失败/未命中应返回 409 Conflict 且 Success=false，实际 status=%d resp=%+v", resp.StatusCode, apiOut)
			}

			// 2. MCP mcpDownloadAdapter.Add
			mcpAdapter := &mcpDownloadAdapter{deps: srv.deps}
			ok, msg, _, merr := mcpAdapter.Add(ctx, "admin", map[string]any{
				"downloader": "shared-qb",
				"save_path":  "/downloads/neo/movies",
				"title":      "Remote.AlreadyExists.Title",
				"enclosure":  "ftp://example.invalid/remote_item.torrent",
			})
			if ok || merr == nil {
				t.Fatalf("MCP Post-Add 归属查询失败/未命中应 Fail-Closed 返回错误，实际 ok=%v msg=%q err=%v", ok, msg, merr)
			}

			// 3. 断言 SetTorrentTags / RemoveTorrentTags 零调用，downloadhistory 零写入
			drv.mu.Lock()
			setCalls, rmCalls := drv.setTagCalls, drv.removeTagCalls
			drv.mu.Unlock()
			if setCalls != 0 || rmCalls != 0 {
				t.Fatalf("Fail-Closed 后严禁调用 SetTorrentTags/RemoveTorrentTags，实际 setTag=%d removeTag=%d", setCalls, rmCalls)
			}
			if hists, _ := database.GetDownloadHistoryByHashes(ctx, []string{targetHash}); len(hists) != 0 {
				t.Fatalf("Fail-Closed 后严禁写入 downloadhistory，实际=%+v", hists)
			}
		})
	}
}
