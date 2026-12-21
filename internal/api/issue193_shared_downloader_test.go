package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type issue193APISharedStubDriver struct {
	mu              sync.Mutex
	items           map[string]downloader.TorrentItem
	addCalls        int
	setTagCalls     int
	removeTagCalls  int
	postAddRespHash string
}

func newIssue193APISharedStubDriver(initial []downloader.TorrentItem) *issue193APISharedStubDriver {
	m := make(map[string]downloader.TorrentItem, len(initial))
	for _, it := range initial {
		h := downloader.NormalizeHash(it.Hash)
		it.Hash = h
		m[h] = it
	}
	return &issue193APISharedStubDriver{items: m}
}

func (d *issue193APISharedStubDriver) Name() string                         { return "shared-qb" }
func (d *issue193APISharedStubDriver) Type() string                         { return downloader.TypeQBittorrent }
func (d *issue193APISharedStubDriver) Ping(context.Context) (string, error) { return "v5.0.4", nil }
func (d *issue193APISharedStubDriver) ListTorrents(_ context.Context, filter downloader.ListFilter) ([]downloader.TorrentItem, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(filter.Hashes) == 0 {
		out := make([]downloader.TorrentItem, 0, len(d.items))
		for _, it := range d.items {
			cp := it
			cp.Tags = append([]string(nil), it.Tags...)
			out = append(out, cp)
		}
		return out, nil
	}
	var out []downloader.TorrentItem
	for _, raw := range filter.Hashes {
		nh := downloader.NormalizeHash(raw)
		if it, ok := d.items[nh]; ok {
			cp := it
			cp.Tags = append([]string(nil), it.Tags...)
			out = append(out, cp)
		}
	}
	return out, nil
}
func (d *issue193APISharedStubDriver) AddTorrent(_ context.Context, opts downloader.AddOptions) (*downloader.AddResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.addCalls++
	if d.postAddRespHash != "" {
		return &downloader.AddResult{Hash: d.postAddRespHash, AlreadyExists: true, Name: "Remote.Torrent"}, nil
	}
	hashes, _ := downloader.ExtractInfoHashes(opts.TorrentBytes, firstNonEmptyAPI(opts.Magnet, opts.URL))
	h := hashes.Primary()
	if it, ok := d.items[h]; ok {
		return &downloader.AddResult{Hash: it.Hash, AlreadyExists: true, Name: it.Name}, nil
	}
	return &downloader.AddResult{Hash: h, Name: opts.FileName}, nil
}
func (d *issue193APISharedStubDriver) StartTorrents(context.Context, []string) error { return nil }
func (d *issue193APISharedStubDriver) StopTorrents(context.Context, []string) error  { return nil }
func (d *issue193APISharedStubDriver) RemoveTorrents(context.Context, []string, bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *issue193APISharedStubDriver) SetTorrentTags(_ context.Context, hashes []string, tags []string, appendMode bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.setTagCalls++
	for _, h := range hashes {
		nh := downloader.NormalizeHash(h)
		if it, ok := d.items[nh]; ok {
			if appendMode {
				it.Tags = downloader.NormalizeTags(append(it.Tags, tags...))
			} else {
				it.Tags = downloader.NormalizeTags(tags)
			}
			d.items[nh] = it
		}
	}
	return nil
}
func (d *issue193APISharedStubDriver) RemoveTorrentTags(_ context.Context, hashes []string, tags []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.removeTagCalls++
	rm := make(map[string]bool, len(tags))
	for _, tg := range downloader.NormalizeTags(tags) {
		rm[strings.ToLower(tg)] = true
	}
	for _, h := range hashes {
		nh := downloader.NormalizeHash(h)
		if it, ok := d.items[nh]; ok {
			var kept []string
			for _, tg := range it.Tags {
				if !rm[strings.ToLower(tg)] {
					kept = append(kept, tg)
				}
			}
			it.Tags = kept
			d.items[nh] = it
		}
	}
	return nil
}
func (d *issue193APISharedStubDriver) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *issue193APISharedStubDriver) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *issue193APISharedStubDriver) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *issue193APISharedStubDriver) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *issue193APISharedStubDriver) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *issue193APISharedStubDriver) Reannounce(context.Context, []string) error { return nil }

func newIssue193TestServer(t *testing.T, drv *issue193APISharedStubDriver) (*Server, *db.DB, string) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	const apiKey = "issue193_test_api_key_token"
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3893,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "issue193_api.db"),
		DBWALEnable:                      true,
		SecretKey:                        "issue193_secret_key_001",
		ResourceSecretKey:                "issue193_res_secret_key_001",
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

func TestIssue193_HandleAddDownload_SharedDownloaderOwnership(t *testing.T) {
	ctx := context.Background()
	foreignTorrent := []byte("d8:announce24:http://tracker.example/a4:infod6:lengthi1048576e4:name16:foreign_show.mkv12:piece lengthi16384e6:pieces20:11111111111111111111ee")
	foreignHash, err := downloader.ExtractInfoHash(foreignTorrent, "")
	if err != nil || foreignHash == "" {
		t.Fatalf("extract foreign hash failed: %v", err)
	}
	ownTorrent := []byte("d8:announce24:http://tracker.example/b4:infod6:lengthi1048576e4:name12:own_show.mkv12:piece lengthi16384e6:pieces20:22222222222222222222ee")
	ownHash, err := downloader.ExtractInfoHash(ownTorrent, "")
	if err != nil || ownHash == "" {
		t.Fatalf("extract own hash failed: %v", err)
	}
	remoteForeignHash := "3333333333333333333333333333333333333333"

	drv := newIssue193APISharedStubDriver([]downloader.TorrentItem{
		{
			Hash:     foreignHash,
			Name:     "foreign_show.mkv",
			SavePath: "/downloads/v3/tv",
			Tags:     []string{"MOVIEPILOT", downloader.TransferredTag},
		},
		{
			Hash:     ownHash,
			Name:     "own_show.mkv",
			SavePath: "/downloads/neo/tv",
			Tags:     []string{"MP-NEO", downloader.TransferredTag},
		},
		{
			Hash:     remoteForeignHash,
			Name:     "remote_foreign.mkv",
			SavePath: "/downloads/v3/movies",
			Tags:     []string{"MOVIEPILOT", downloader.TransferredTag},
		},
	})
	srv, database, apiKey := newIssue193TestServer(t, drv)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	postDownload := func(payload map[string]any) (*http.Response, APIResponse) {
		raw, _ := json.Marshal(payload)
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
		defer resp.Body.Close()
		var out APIResponse
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp, out
	}

	// 1. 上传 .torrent 命中外部 v3 种子：返回 409、零 AddTorrent、零改标签、零删「已整理」、零写 downloadhistory
	resp1, out1 := postDownload(map[string]any{
		"downloader":      "shared-qb",
		"save_path":       "/downloads/neo/tv",
		"tname":           "foreign_show",
		"torrent_content": base64.StdEncoding.EncodeToString(foreignTorrent),
	})
	if resp1.StatusCode != http.StatusConflict || out1.Success {
		t.Fatalf("命中外部种子应返回 409 Conflict 且 Success=false，实际 status=%d resp=%+v", resp1.StatusCode, out1)
	}
	if !strings.Contains(out1.Message, "不属于当前实例") {
		t.Fatalf("错误提示应明确说明归属不属于当前实例，实际=%q", out1.Message)
	}

	// 2. magnet 链接命中外部 v3 种子：同样 pre-check 直接拦截
	resp2, out2 := postDownload(map[string]any{
		"downloader": "shared-qb",
		"save_path":  "/downloads/neo/tv",
		"magnet":     "magnet:?xt=urn:btih:" + strings.ToUpper(foreignHash),
	})
	if resp2.StatusCode != http.StatusConflict || out2.Success {
		t.Fatalf("magnet 命中外部种子应返回 409 Conflict，实际 status=%d resp=%+v", resp2.StatusCode, out2)
	}

	drv.mu.Lock()
	if drv.addCalls != 0 || drv.setTagCalls != 0 || drv.removeTagCalls != 0 {
		t.Fatalf("pre-check 拦截外部任务不得触发 AddTorrent/SetTorrentTags/RemoveTorrentTags，实际 add=%d set=%d rm=%d", drv.addCalls, drv.setTagCalls, drv.removeTagCalls)
	}
	if !slices.Equal(drv.items[foreignHash].Tags, []string{"MOVIEPILOT", downloader.TransferredTag}) {
		t.Fatalf("外部任务标签被篡改，实际=%v", drv.items[foreignHash].Tags)
	}
	drv.mu.Unlock()

	if hists, _ := database.GetDownloadHistoryByHashes(ctx, []string{foreignHash}); len(hists) != 0 {
		t.Fatalf("外部任务不得写入 Neo downloadhistory，实际=%+v", hists)
	}

	// 3. Post-add 兜底：无预知 hash 裸链推入后驱动回报 AlreadyExists=true + remoteForeignHash -> 拦截且零改标签、零写历史
	drv.mu.Lock()
	drv.postAddRespHash = remoteForeignHash
	drv.mu.Unlock()
	resp3, out3 := postDownload(map[string]any{
		"downloader": "shared-qb",
		"save_path":  "/downloads/neo/movies",
		"url":        "ftp://example.invalid/remote_foreign.torrent",
	})
	drv.mu.Lock()
	drv.postAddRespHash = ""
	if drv.setTagCalls != 0 || drv.removeTagCalls != 0 {
		t.Fatalf("post-add 拦截外部任务不得修改标签，set=%d rm=%d", drv.setTagCalls, drv.removeTagCalls)
	}
	if !slices.Equal(drv.items[remoteForeignHash].Tags, []string{"MOVIEPILOT", downloader.TransferredTag}) {
		t.Fatalf("post-add 外部任务标签被篡改，实际=%v", drv.items[remoteForeignHash].Tags)
	}
	drv.mu.Unlock()
	if resp3.StatusCode != http.StatusConflict || out3.Success {
		t.Fatalf("post-add 命中外部种子应返回 409 Conflict，实际 status=%d resp=%+v", resp3.StatusCode, out3)
	}
	if hists, _ := database.GetDownloadHistoryByHashes(ctx, []string{remoteForeignHash}); len(hists) != 0 {
		t.Fatalf("post-add 外部任务不得写入 Neo downloadhistory，实际=%+v", hists)
	}

	// 4. 反向对照：同实例已有种子（MP-NEO + 已整理，位于 /downloads/neo/tv）允许接管并移除「已整理」标签
	resp4, out4 := postDownload(map[string]any{
		"downloader":      "shared-qb",
		"save_path":       "/downloads/neo/tv",
		"tname":           "own_show",
		"torrent_content": base64.StdEncoding.EncodeToString(ownTorrent),
	})
	if resp4.StatusCode != http.StatusOK || !out4.Success {
		t.Fatalf("同实例已有种子应允许正常接管，实际 status=%d resp=%+v", resp4.StatusCode, out4)
	}
	drv.mu.Lock()
	ownTags := append([]string(nil), drv.items[ownHash].Tags...)
	drv.mu.Unlock()
	if downloader.HasTransferredTag(ownTags) || !slices.Contains(ownTags, "MP-NEO") {
		t.Fatalf("同实例种子重推应移除已整理并保留 MP-NEO，实际=%v", ownTags)
	}

	// 5. 同源 MCP 下载入口：遇外部同 hash 种子同样拦截且零改标签、零写历史
	mcpAdapter := &mcpDownloadAdapter{deps: srv.deps}
	ok, msg, _, merr := mcpAdapter.Add(ctx, "admin", map[string]any{
		"downloader":      "shared-qb",
		"save_path":       "/downloads/neo/tv",
		"title":           "foreign_show",
		"torrent_content": base64.StdEncoding.EncodeToString(foreignTorrent),
	})
	if ok || !errors.Is(merr, downloader.ErrTorrentOwnedByForeignInstance) || !strings.Contains(msg, "不属于当前实例") {
		t.Fatalf("MCP 入口遇到外部种子应拒绝并返回 ErrTorrentOwnedByForeignInstance，实际 ok=%v msg=%q err=%v", ok, msg, merr)
	}
	drv.mu.Lock()
	if !slices.Equal(drv.items[foreignHash].Tags, []string{"MOVIEPILOT", downloader.TransferredTag}) {
		t.Fatalf("MCP 入口拦截外部任务后标签被篡改，实际=%v", drv.items[foreignHash].Tags)
	}
	drv.mu.Unlock()
}
