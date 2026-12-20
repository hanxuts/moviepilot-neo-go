package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type mockQBTorrentEntry struct {
	Hash       string `json:"hash"`
	InfohashV1 string `json:"infohash_v1,omitempty"`
	InfohashV2 string `json:"infohash_v2,omitempty"`
	Name       string `json:"name"`
	State      string `json:"state"`
}

// mockQBLenientServer 模拟真实 qBittorrent 行为：
// 对不存在的 hash 调用 start/stop/delete 依然返回 HTTP 200 "Ok."，但 /api/v2/torrents/info 会按 hashes 真实过滤。
type mockQBLenientServer struct {
	mu          sync.Mutex
	torrents    []mockQBTorrentEntry
	startCalls  []string
	stopCalls   []string
	deleteCalls []string
	srv         *httptest.Server
}

func newMockQBLenientServer(entries []mockQBTorrentEntry) *mockQBLenientServer {
	m := &mockQBLenientServer{
		torrents: append([]mockQBTorrentEntry(nil), entries...),
	}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			rawHashes := strings.TrimSpace(r.URL.Query().Get("hashes"))
			wantSet := make(map[string]struct{})
			if rawHashes != "" {
				for _, part := range strings.Split(rawHashes, "|") {
					if nh := downloader.NormalizeHash(part); nh != "" {
						wantSet[nh] = struct{}{}
					}
				}
			}
			m.mu.Lock()
			var matched []mockQBTorrentEntry
			for _, t := range m.torrents {
				if len(wantSet) == 0 {
					matched = append(matched, t)
					continue
				}
				hit := false
				for _, cand := range []string{t.Hash, t.InfohashV1, t.InfohashV2} {
					nc := downloader.NormalizeHash(cand)
					if nc == "" {
						continue
					}
					if _, ok := wantSet[nc]; ok {
						hit = true
						break
					}
					if len(nc) == 64 {
						if _, ok := wantSet[nc[:40]]; ok {
							hit = true
							break
						}
					}
				}
				if hit {
					matched = append(matched, t)
				}
			}
			m.mu.Unlock()
			if matched == nil {
				matched = []mockQBTorrentEntry{}
			}
			_ = json.NewEncoder(w).Encode(matched)
		case "/api/v2/torrents/start", "/api/v2/torrents/resume":
			_ = r.ParseForm()
			m.mu.Lock()
			m.startCalls = append(m.startCalls, r.FormValue("hashes"))
			m.mu.Unlock()
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/stop", "/api/v2/torrents/pause":
			_ = r.ParseForm()
			m.mu.Lock()
			m.stopCalls = append(m.stopCalls, r.FormValue("hashes"))
			m.mu.Unlock()
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/delete":
			_ = r.ParseForm()
			hashes := r.FormValue("hashes")
			m.mu.Lock()
			m.deleteCalls = append(m.deleteCalls, hashes)
			drop := make(map[string]bool)
			for _, h := range strings.Split(hashes, "|") {
				drop[downloader.NormalizeHash(h)] = true
			}
			kept := make([]mockQBTorrentEntry, 0, len(m.torrents))
			for _, t := range m.torrents {
				if !drop[downloader.NormalizeHash(t.Hash)] {
					kept = append(kept, t)
				}
			}
			m.torrents = kept
			m.mu.Unlock()
			_, _ = w.Write([]byte("Ok."))
		default:
			_, _ = w.Write([]byte("{}"))
		}
	}))
	return m
}

func (m *mockQBLenientServer) Close() { m.srv.Close() }

func (m *mockQBLenientServer) counts() (starts, stops, deletes int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.startCalls), len(m.stopCalls), len(m.deleteCalls)
}

func (m *mockQBLenientServer) lastDelete() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.deleteCalls) == 0 {
		return ""
	}
	return m.deleteCalls[len(m.deleteCalls)-1]
}

func TestPhase3B_MCPDownloadControl_ExistenceMultiDownloaderAndLeaseRelease(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "mcp_ctrl_lease.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(&config.BootstrapConfig{
		ConfigDir:    filepath.Join(tmpDir, "config"),
		DBSQLitePath: dbPath,
		Superuser:    "admin",
		APIToken:     "synthetic-mcp-api-token",
	}, database)
	logMgr, _ := logging.NewManager(logging.Config{})

	const (
		missingHash  = "0000000000000000000000000000000000000000"
		qb2HashV1    = "1111111111111111111111111111111111111111"
		hybridHashV1 = "2222222222222222222222222222222222222222"
		hybridHashV2 = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	)

	// qb1 为第一台下载器（不含目标种子，且对任意控制请求均返回 HTTP 200 Ok.）
	qb1 := newMockQBLenientServer([]mockQBTorrentEntry{
		{Hash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Name: "Other.Torrent.mkv", State: "downloading"},
	})
	defer qb1.Close()

	// qb2 为第二台下载器（包含目标普通 v1 种子与 BEP-52 Hybrid v1+v2 种子）
	qb2 := newMockQBLenientServer([]mockQBTorrentEntry{
		{Hash: qb2HashV1, InfohashV1: qb2HashV1, Name: "Target.V1.mkv", State: "downloading"},
		{Hash: hybridHashV1, InfohashV1: hybridHashV1, InfohashV2: hybridHashV2, Name: "Target.Hybrid.mkv", State: "downloading"},
	})
	defer qb2.Close()

	dlMgr := downloader.NewMultiManager(nil)
	if _, err := dlMgr.Register(downloader.InstanceConfig{Name: "qb1", Type: downloader.TypeQBittorrent, BaseURL: qb1.srv.URL, Enabled: true, Default: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := dlMgr.Register(downloader.InstanceConfig{Name: "qb2", Type: downloader.TypeQBittorrent, BaseURL: qb2.srv.URL, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		NowFunc: func() time.Time { return time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC) },
	})
	subChain.SeedInFlightLease(chain.InFlightEpisodeLease{
		Key:          chain.EpisodeLeaseKey{SubscribeID: 101, Season: 1, Episode: 1},
		DownloadHash: qb2HashV1,
		Downloader:   "qb2",
		TorrentTitle: "Target.V1.mkv",
	})
	subChain.SeedInFlightLease(chain.InFlightEpisodeLease{
		Key:          chain.EpisodeLeaseKey{SubscribeID: 102, Season: 1, Episode: 2},
		DownloadHash: hybridHashV2,
		Downloader:   "qb2",
		TorrentTitle: "Target.Hybrid.mkv",
	})
	if got := len(subChain.ActiveLeasesSnapshot()); got != 2 {
		t.Fatalf("预期初始在途租约 2 条，实际 %d", got)
	}

	deps := api.Dependencies{
		DB:             database,
		Config:         cfgMgr,
		Downloader:     dlMgr,
		SubscribeChain: subChain,
		Logs:           logMgr,
	}
	backend := api.NewMCPBackend(deps)
	mcpAuth := mcp.NewAuthenticator(mcp.AuthConfig{
		APITokenProvider: func() string { return "synthetic-mcp-api-token" },
		Superuser:        "admin",
	})
	mcpSrv := mcp.NewServer(mcpAuth, backend)

	callMCPTool := func(args map[string]any) (isErr bool, text string) {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "download_control",
				"arguments": args,
			},
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(payload))
		req.Header.Set("Authorization", "Bearer synthetic-mcp-api-token")
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		mcpSrv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("MCP HTTP 状态异常: %d body=%s", rr.Code, rr.Body.String())
		}
		var rpcResp struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &rpcResp); err != nil {
			t.Fatalf("解析 MCP 响应失败: %v body=%s", err, rr.Body.String())
		}
		if rpcResp.Error != nil {
			return true, rpcResp.Error.Message
		}
		txt := ""
		if len(rpcResp.Result.Content) > 0 {
			txt = rpcResp.Result.Content[0].Text
		}
		return rpcResp.Result.IsError, txt
	}

	// 场景 1：对不存在的 hash 执行 stop / delete 必须返回明确错误，绝不短路返回假成功
	if isErr, txt := callMCPTool(map[string]any{"hash": missingHash, "action": "stop"}); !isErr || !strings.Contains(txt, "下载任务不存在") {
		t.Fatalf("不存在 hash 执行 stop 必须报错，实际 isErr=%v text=%s", isErr, txt)
	}
	if ok, err := backend.Download.Control(ctx, missingHash, "delete", ""); ok || err == nil || !strings.Contains(err.Error(), "下载任务不存在") {
		t.Fatalf("不存在 hash 执行 delete 必须返回错误，实际 ok=%v err=%v", ok, err)
	}
	s1, p1, d1 := qb1.counts()
	s2, p2, d2 := qb2.counts()
	if s1+p1+d1+s2+p2+d2 != 0 {
		t.Fatalf("不存在 hash 不得向任何下载器下发控制请求，qb1=(%d,%d,%d) qb2=(%d,%d,%d)", s1, p1, d1, s2, p2, d2)
	}

	// 场景 2：多下载器场景（qb1 无该 hash，qb2 有该 hash）跳过 qb1、精准控制 qb2
	if isErr, txt := callMCPTool(map[string]any{"hash": strings.ToUpper(qb2HashV1), "action": "stop"}); isErr || !strings.Contains(txt, `"success":true`) {
		t.Fatalf("多下载器场景期望命中 qb2 并成功，实际 isErr=%v text=%s", isErr, txt)
	}
	_, p1, _ = qb1.counts()
	_, p2, _ = qb2.counts()
	if p1 != 0 || p2 != 1 {
		t.Fatalf("期望跳过 qb1(0) 且控制 qb2(1)，实际 qb1=%d qb2=%d", p1, p2)
	}

	// 场景 3A：MCP download_control(action="delete") 删种后立即释放对应订阅租约
	if isErr, txt := callMCPTool(map[string]any{"hash": qb2HashV1, "action": "delete"}); isErr || !strings.Contains(txt, `"success":true`) {
		t.Fatalf("delete qb2HashV1 应成功，实际 isErr=%v text=%s", isErr, txt)
	}
	if leases := subChain.ActiveLeasesSnapshot(); len(leases) != 1 || leases[0].DownloadHash != hybridHashV2 {
		t.Fatalf("删种 qb2HashV1 后对应订阅租约必须立即释放，剩余租约=%+v", leases)
	}

	// 场景 3B：BEP-52 Hybrid 种子通过 64 位 v2 hash 删除，精准使用真实索引 v1 删种并释放 v2 租约
	if isErr, txt := callMCPTool(map[string]any{"hash": hybridHashV2, "action": "delete"}); isErr || !strings.Contains(txt, `"success":true`) {
		t.Fatalf("Hybrid 种子通过 v2 hash 删除应成功，实际 isErr=%v text=%s", isErr, txt)
	}
	if got := qb2.lastDelete(); got != hybridHashV1 {
		t.Fatalf("Hybrid 种子删种应使用真实索引 %s，实际下发 %s", hybridHashV1, got)
	}
	if leases := subChain.ActiveLeasesSnapshot(); len(leases) != 0 {
		t.Fatalf("Hybrid 种子删种后订阅租约必须全部释放，剩余=%+v", leases)
	}
}

func TestPhase3B_PluginDownloaderDeleteTorrent_ExistenceAndLeaseRelease(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "plugin_del_lease.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	defer database.Close()

	const (
		missingHash  = "9999999999999999999999999999999999999999"
		targetHashV1 = "3333333333333333333333333333333333333333"
		hybridV1     = "4444444444444444444444444444444444444444"
		hybridV2     = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	)

	qb := newMockQBLenientServer([]mockQBTorrentEntry{
		{Hash: targetHashV1, InfohashV1: targetHashV1, Name: "Plugin.Target.mkv", State: "seeding"},
		{Hash: hybridV1, InfohashV1: hybridV1, InfohashV2: hybridV2, Name: "Plugin.Hybrid.mkv", State: "seeding"},
	})
	defer qb.Close()

	dlMgr := downloader.NewMultiManager(nil)
	if _, err := dlMgr.Register(downloader.InstanceConfig{Name: "MainQB", Type: downloader.TypeQBittorrent, BaseURL: qb.srv.URL, Enabled: true, Default: true}); err != nil {
		t.Fatal(err)
	}

	// 复现 cmd/mp-neo 生产装配顺序：先创建 PluginCapabilities(SubscribeChain=nil)，后调用 BindPluginSubscribeChain 延迟回填
	caps := api.NewFullPluginCapabilities(api.PluginCapabilitiesDeps{
		DB:             database,
		Downloader:     dlMgr,
		SubscribeChain: nil,
	})
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		NowFunc: func() time.Time { return time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC) },
	})
	api.BindPluginSubscribeChain(caps, subChain)

	subChain.SeedInFlightLease(chain.InFlightEpisodeLease{
		Key:          chain.EpisodeLeaseKey{SubscribeID: 201, Season: 1, Episode: 1},
		DownloadHash: targetHashV1,
		Downloader:   "MainQB",
		TorrentTitle: "Plugin.Target.mkv",
	})
	subChain.SeedInFlightLease(chain.InFlightEpisodeLease{
		Key:          chain.EpisodeLeaseKey{SubscribeID: 202, Season: 1, Episode: 2},
		DownloadHash: hybridV2,
		Downloader:   "MainQB",
		TorrentTitle: "Plugin.Hybrid.mkv",
	})

	// 1. 不存在的 hash 必须返回 deleted=false，且不误调 RemoveTorrents
	deleted, msg, err := caps.Downloader.DeleteTorrent(ctx, pluginsdk.DeleteTorrentRequest{
		Downloader:  "MainQB",
		Hash:        missingHash,
		DeleteFiles: true,
	})
	if err != nil || deleted || !strings.Contains(msg, "下载任务不存在") {
		t.Fatalf("不存在 hash 期望 deleted=false 且提示不存在，实际 deleted=%v msg=%q err=%v", deleted, msg, err)
	}
	if _, _, dCnt := qb.counts(); dCnt != 0 {
		t.Fatalf("不存在 hash 不得调用 delete 接口，实际调用 %d 次", dCnt)
	}

	// 2. 真实存在的 hash 删种后立即释放订阅租约
	deleted, msg, err = caps.Downloader.DeleteTorrent(ctx, pluginsdk.DeleteTorrentRequest{
		Downloader:  "MainQB",
		Hash:        strings.ToUpper(targetHashV1),
		DeleteFiles: true,
	})
	if err != nil || !deleted || msg != "ok" {
		t.Fatalf("插件删种应成功，实际 deleted=%v msg=%q err=%v", deleted, msg, err)
	}
	if leases := subChain.ActiveLeasesSnapshot(); len(leases) != 1 || leases[0].DownloadHash != hybridV2 {
		t.Fatalf("插件删种 targetHashV1 后订阅租约必须立即释放，剩余=%+v", leases)
	}

	// 3. BEP-52 Hybrid 种子按 64 位 v2 hash 删除，精准使用真实索引 v1 删种并释放 v2 租约
	deleted, msg, err = caps.Downloader.DeleteTorrent(ctx, pluginsdk.DeleteTorrentRequest{
		Downloader:  "MainQB",
		Hash:        hybridV2,
		DeleteFiles: false,
	})
	if err != nil || !deleted || msg != "ok" {
		t.Fatalf("插件删 Hybrid 种子应成功，实际 deleted=%v msg=%q err=%v", deleted, msg, err)
	}
	if got := qb.lastDelete(); got != hybridV1 {
		t.Fatalf("插件删 Hybrid 种子应传递真实索引 %s，实际=%s", hybridV1, got)
	}
	if leases := subChain.ActiveLeasesSnapshot(); len(leases) != 0 {
		t.Fatalf("插件删 Hybrid 种子后全部订阅租约必须释放，剩余=%+v", leases)
	}
}

// newMockQB520StrictIndexServer 严格模拟 qBittorrent 5.2.0 行为：
// 当 /api/v2/torrents/info 传入非空 hashes 参数时，仅按主索引 t.Hash 精确匹配（不匹配 infohash_v1 / infohash_v2）；
// 当 hashes 为空时返回全量种子列表；控制接口对任意 hash 均返回 HTTP 200 "Ok."。
func newMockQB520StrictIndexServer(entries []mockQBTorrentEntry) *mockQBLenientServer {
	m := &mockQBLenientServer{
		torrents: append([]mockQBTorrentEntry(nil), entries...),
	}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			rawHashes := strings.TrimSpace(r.URL.Query().Get("hashes"))
			wantSet := make(map[string]struct{})
			if rawHashes != "" {
				for _, part := range strings.Split(rawHashes, "|") {
					if nh := downloader.NormalizeHash(part); nh != "" {
						wantSet[nh] = struct{}{}
					}
				}
			}
			m.mu.Lock()
			var matched []mockQBTorrentEntry
			for _, t := range m.torrents {
				if len(wantSet) == 0 {
					matched = append(matched, t)
					continue
				}
				// 严格复现 qB 5.2.0：仅按主索引 t.Hash 过滤，不按 infohash_v1 / infohash_v2 过滤
				if _, ok := wantSet[downloader.NormalizeHash(t.Hash)]; ok {
					matched = append(matched, t)
				}
			}
			m.mu.Unlock()
			if matched == nil {
				matched = []mockQBTorrentEntry{}
			}
			_ = json.NewEncoder(w).Encode(matched)
		case "/api/v2/torrents/start", "/api/v2/torrents/resume":
			_ = r.ParseForm()
			m.mu.Lock()
			m.startCalls = append(m.startCalls, r.FormValue("hashes"))
			m.mu.Unlock()
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/stop", "/api/v2/torrents/pause":
			_ = r.ParseForm()
			m.mu.Lock()
			m.stopCalls = append(m.stopCalls, r.FormValue("hashes"))
			m.mu.Unlock()
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/delete":
			_ = r.ParseForm()
			hashes := r.FormValue("hashes")
			m.mu.Lock()
			m.deleteCalls = append(m.deleteCalls, hashes)
			drop := make(map[string]bool)
			for _, h := range strings.Split(hashes, "|") {
				drop[downloader.NormalizeHash(h)] = true
			}
			kept := make([]mockQBTorrentEntry, 0, len(m.torrents))
			for _, t := range m.torrents {
				if !drop[downloader.NormalizeHash(t.Hash)] {
					kept = append(kept, t)
				}
			}
			m.torrents = kept
			m.mu.Unlock()
			_, _ = w.Write([]byte("Ok."))
		default:
			_, _ = w.Write([]byte("{}"))
		}
	}))
	return m
}

func TestPhase3B_QB520HybridV1Fallback_MCPPluginHTTP(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "qb520_hybrid_v1.db")
	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot",
		Host:                     "127.0.0.1",
		Port:                     3831,
		ConfigDir:                filepath.Join(tmpDir, "config"),
		LogDir:                   filepath.Join(tmpDir, "logs"),
		DBType:                   "sqlite",
		DBSQLitePath:             dbPath,
		DBWALEnable:              true,
		SecretKey:                "synthetic_qb520_secret_key",
		ResourceSecretKey:        "synthetic_qb520_res_key",
		APIToken:                 "synthetic-qb520-api-token",
		Superuser:                "admin",
		SuperuserPassword:        "Admin@2026!",
		AccessTokenExpireMinutes: 60,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatalf("初始化日志管理器失败: %v", err)
	}
	defer logMgr.Close(ctx)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}

	// 3 个 BEP-52 Hybrid 种子（主索引 hash 为 v2 截断 40 位，infohash_v1 为独立 40 位 SHA-1）
	const (
		mcpV1    = "1000000000000000000000000000000000000001"
		mcpV2    = "aaaa1111bbbb2222cccc3333dddd4444eeee5555ffff66667777888899990001"
		mcpTrunc = "aaaa1111bbbb2222cccc3333dddd4444eeee5555"

		plugV1    = "2000000000000000000000000000000000000002"
		plugV2    = "bbbb1111cccc2222dddd3333eeee4444ffff5555000066667777888899990002"
		plugTrunc = "bbbb1111cccc2222dddd3333eeee4444ffff5555"

		httpV1    = "3000000000000000000000000000000000000003"
		httpV2    = "cccc1111dddd2222eeee3333ffff444400005555111166667777888899990003"
		httpTrunc = "cccc1111dddd2222eeee3333ffff444400005555"

		nonExistentHash = "ffffffffffffffffffffffffffffffffffffffff"
	)

	qb := newMockQB520StrictIndexServer([]mockQBTorrentEntry{
		{Hash: mcpTrunc, InfohashV1: mcpV1, InfohashV2: mcpV2, Name: "Hybrid.MCP.2026.mkv", State: "downloading"},
		{Hash: plugTrunc, InfohashV1: plugV1, InfohashV2: plugV2, Name: "Hybrid.Plugin.2026.mkv", State: "seeding"},
		{Hash: httpTrunc, InfohashV1: httpV1, InfohashV2: httpV2, Name: "Hybrid.HTTP.2026.mkv", State: "downloading"},
	})
	defer qb.Close()

	dlMgr := downloader.NewMultiManager(nil)
	if _, err := dlMgr.Register(downloader.InstanceConfig{
		Name:    "qb520",
		Type:    downloader.TypeQBittorrent,
		BaseURL: qb.srv.URL,
		Enabled: true,
		Default: true,
	}); err != nil {
		t.Fatal(err)
	}

	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		NowFunc: func() time.Time { return time.Date(2026, 12, 20, 2, 30, 0, 0, time.UTC) },
	})

	seedHybridLeases := func(subID int64, v1, v2, trunc string) {
		subChain.SeedInFlightLease(chain.InFlightEpisodeLease{
			Key:          chain.EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 1},
			DownloadHash: v1,
			Downloader:   "qb520",
			TorrentTitle: "Hybrid-v1",
		})
		subChain.SeedInFlightLease(chain.InFlightEpisodeLease{
			Key:          chain.EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 2},
			DownloadHash: v2,
			Downloader:   "qb520",
			TorrentTitle: "Hybrid-v2",
		})
		subChain.SeedInFlightLease(chain.InFlightEpisodeLease{
			Key:          chain.EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 3},
			DownloadHash: trunc,
			Downloader:   "qb520",
			TorrentTitle: "Hybrid-trunc",
		})
	}

	deps := api.Dependencies{
		DB:             database,
		Config:         cfgMgr,
		Logs:           logMgr,
		Auth:           authSvc,
		Downloader:     dlMgr,
		SubscribeChain: subChain,
	}
	backend := api.NewMCPBackend(deps)
	srv := api.NewServer(deps)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := loginTestToken(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	caps := api.NewFullPluginCapabilities(api.PluginCapabilitiesDeps{
		DB:             database,
		Downloader:     dlMgr,
		SubscribeChain: nil,
	})
	api.BindPluginSubscribeChain(caps, subChain)

	// 1. MCP download_control（stop / start / delete）传入 Hybrid 40 位 infohash_v1
	seedHybridLeases(301, mcpV1, mcpV2, mcpTrunc)
	if ok, err := backend.Download.Control(ctx, mcpV1, "stop", ""); !ok || err != nil {
		t.Fatalf("MCP stop Hybrid infohash_v1 失败: ok=%v err=%v", ok, err)
	}
	if ok, err := backend.Download.Control(ctx, mcpV1, "start", ""); !ok || err != nil {
		t.Fatalf("MCP start Hybrid infohash_v1 失败: ok=%v err=%v", ok, err)
	}
	if ok, err := backend.Download.Control(ctx, mcpV1, "delete", ""); !ok || err != nil {
		t.Fatalf("MCP delete Hybrid infohash_v1 失败: ok=%v err=%v", ok, err)
	}
	if got := qb.lastDelete(); got != mcpTrunc {
		t.Fatalf("MCP delete 应下发真实主索引 %s，实际 %s", mcpTrunc, got)
	}
	if leases := subChain.ActiveLeasesSnapshot(); len(leases) != 0 {
		t.Fatalf("MCP delete Hybrid infohash_v1 后应释放 v1/v2/truncated 全部租约，剩余=%+v", leases)
	}

	// 2. pluginDownloaderAdapter.DeleteTorrent 传入 Hybrid 40 位 infohash_v1
	seedHybridLeases(302, plugV1, plugV2, plugTrunc)
	deleted, msg, err := caps.Downloader.DeleteTorrent(ctx, pluginsdk.DeleteTorrentRequest{
		Downloader:  "qb520",
		Hash:        plugV1,
		DeleteFiles: true,
	})
	if err != nil || !deleted || msg != "ok" {
		t.Fatalf("插件 DeleteTorrent Hybrid infohash_v1 失败: deleted=%v msg=%q err=%v", deleted, msg, err)
	}
	if got := qb.lastDelete(); got != plugTrunc {
		t.Fatalf("插件 delete 应下发真实主索引 %s，实际 %s", plugTrunc, got)
	}
	if leases := subChain.ActiveLeasesSnapshot(); len(leases) != 0 {
		t.Fatalf("插件 delete Hybrid infohash_v1 后应释放 v1/v2/truncated 全部租约，剩余=%+v", leases)
	}

	// 3. HTTP /api/v1/download/{stop,start,delete}/{infohash_v1} 传入 Hybrid 40 位 infohash_v1
	seedHybridLeases(303, httpV1, httpV2, httpTrunc)
	respStop, bodyStop := doAuthedJSON(t, http.MethodGet, ts.URL+"/api/v1/download/stop/"+httpV1, token, nil)
	if respStop.StatusCode != http.StatusOK || !strings.Contains(string(bodyStop), `"success":true`) {
		t.Fatalf("HTTP stop Hybrid infohash_v1 失败: status=%d body=%s", respStop.StatusCode, string(bodyStop))
	}
	respStart, bodyStart := doAuthedJSON(t, http.MethodGet, ts.URL+"/api/v1/download/start/"+httpV1, token, nil)
	if respStart.StatusCode != http.StatusOK || !strings.Contains(string(bodyStart), `"success":true`) {
		t.Fatalf("HTTP start Hybrid infohash_v1 失败: status=%d body=%s", respStart.StatusCode, string(bodyStart))
	}
	respDel, bodyDel := doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/download/"+httpV1, token, nil)
	if respDel.StatusCode != http.StatusOK || !strings.Contains(string(bodyDel), `"success":true`) {
		t.Fatalf("HTTP delete Hybrid infohash_v1 失败: status=%d body=%s", respDel.StatusCode, string(bodyDel))
	}
	if got := qb.lastDelete(); got != httpTrunc {
		t.Fatalf("HTTP delete 应下发真实主索引 %s，实际 %s", httpTrunc, got)
	}
	if leases := subChain.ActiveLeasesSnapshot(); len(leases) != 0 {
		t.Fatalf("HTTP delete Hybrid infohash_v1 后应释放 v1/v2/truncated 全部租约，剩余=%+v", leases)
	}

	// 4. 真正不存在的 40 位 hash 在回退扫描后仍严格返回不存在 / 404，且不发任何控制请求
	startsBefore, stopsBefore, deletesBefore := qb.counts()
	if ok, err := backend.Download.Control(ctx, nonExistentHash, "stop", ""); ok || err == nil || !strings.Contains(err.Error(), "下载任务不存在") {
		t.Fatalf("MCP 不存在 hash 必须返回下载任务不存在，实际 ok=%v err=%v", ok, err)
	}
	if del, msg, err := caps.Downloader.DeleteTorrent(ctx, pluginsdk.DeleteTorrentRequest{Downloader: "qb520", Hash: nonExistentHash}); err != nil || del || !strings.Contains(msg, "下载任务不存在") {
		t.Fatalf("插件不存在 hash 必须返回下载任务不存在，实际 del=%v msg=%q err=%v", del, msg, err)
	}
	resp404, body404 := doAuthedJSON(t, http.MethodGet, ts.URL+"/api/v1/download/stop/"+nonExistentHash, token, nil)
	if resp404.StatusCode != http.StatusNotFound {
		t.Fatalf("HTTP 不存在 hash 必须返回 404，实际 status=%d body=%s", resp404.StatusCode, string(body404))
	}
	startsAfter, stopsAfter, deletesAfter := qb.counts()
	if startsAfter != startsBefore || stopsAfter != stopsBefore || deletesAfter != deletesBefore {
		t.Fatalf("不存在 hash 回退扫描后仍不得向下载器发控制请求，before=(%d,%d,%d) after=(%d,%d,%d)",
			startsBefore, stopsBefore, deletesBefore, startsAfter, stopsAfter, deletesAfter)
	}
}
