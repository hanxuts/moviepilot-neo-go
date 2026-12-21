package api_test

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
)

func TestMCPDownloadAddSiteParamProxySavePathAndHistory(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "mcp_dl.db")
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("打开测试数据库失败: %v", err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(&config.BootstrapConfig{
		ConfigDir:    filepath.Join(tmpDir, "config"),
		DBSQLitePath: dbPath,
		Superuser:    "admin",
	}, database)
	bus := eventbus.New(64)
	defer bus.Close()
	logMgr, _ := logging.NewManager(logging.Config{})

	sampleTorrent := []byte("d8:announce24:https://trk.example.test4:infod6:lengthi4096e4:name16:Proxy.Sample.mkv12:piece lengthi16384e6:pieces20:12345678901234567890ee")
	rawInfo, err := downloader.ExtractRawInfoBytes(sampleTorrent)
	if err != nil {
		t.Fatalf("提取 info 字典失败: %v", err)
	}
	sum := sha1.Sum(rawInfo)
	wantHash := hex.EncodeToString(sum[:])

	// 1. 模拟私有站（仅允许通过代理到达，要求 x-api-key 完成 genDlToken 换票）
	var (
		proxyHits   atomic.Int32
		dlTokenHits atomic.Int32
	)
	const testSiteAPIKey = "synthetic-site-key-for-proxy-test"
	siteSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/torrent/genDlToken":
			dlTokenHits.Add(1)
			if r.Header.Get("x-api-key") != testSiteAPIKey {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": "0",
				"data": "http://" + r.Host + "/dl/signed-sample.torrent",
			})
		case "/dl/signed-sample.torrent":
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(sampleTorrent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer siteSrv.Close()

	// 2. 模拟 HTTP 正向代理，验证 siteRow.Proxy=1 时 MCP download_add 确实走代理 Transport
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		targetURL := r.RequestURI
		if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
			targetURL = "http://" + r.Host + r.RequestURI
		}
		fwdReq, ferr := http.NewRequestWithContext(r.Context(), r.Method, targetURL, r.Body)
		if ferr != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		fwdReq.Header = r.Header.Clone()
		resp, derr := http.DefaultTransport.RoundTrip(fwdReq)
		if derr != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		buf := new(bytes.Buffer)
		_, _ = buf.ReadFrom(resp.Body)
		_, _ = w.Write(buf.Bytes())
	}))
	defer proxySrv.Close()

	if err := database.SetConfig(ctx, "PROXY_HOST", proxySrv.URL); err != nil {
		t.Fatalf("写入 PROXY_HOST 失败: %v", err)
	}
	autoDir := filepath.Join(tmpDir, "auto_downloads")
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"enabled":       true,
			"monitor_type":  "downloader",
			"storage":       "local",
			"download_path": autoDir,
		},
	}); err != nil {
		t.Fatalf("写入 Directories 失败: %v", err)
	}

	// 站点域名刻意与 siteSrv URL 域名不同，确保必须通过 Schema 参数 args["site"] 命中该站点
	siteRow, err := database.UpsertSite(ctx, &db.SiteRow{
		Name:       "ProxyPrivateSite",
		Domain:     "private-site.example.test",
		URL:        "https://private-site.example.test",
		APIKey:     testSiteAPIKey,
		Proxy:      1,
		Public:     0,
		Downloader: "qb_site",
		IsActive:   true,
	})
	if err != nil {
		t.Fatalf("写入测试站点失败: %v", err)
	}
	siteID := siteRow.ID

	// 3. 模拟两个 qBittorrent 实例：默认 qb_default 与站点绑定 qb_site
	var (
		qbMu            sync.Mutex
		qbSiteAddCount  int
		qbSiteSavePath  string
		qbSiteAddTags   int
		qbDefaultAddCnt int
	)
	newMockQB := func(isSiteBound bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v2/auth/login":
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/add":
				_ = r.ParseMultipartForm(4 << 20)
				qbMu.Lock()
				if isSiteBound {
					qbSiteAddCount++
					qbSiteSavePath = r.FormValue("savepath")
				} else {
					qbDefaultAddCnt++
				}
				qbMu.Unlock()
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/addTags":
				qbMu.Lock()
				if isSiteBound {
					qbSiteAddTags++
				}
				qbMu.Unlock()
				_, _ = w.Write([]byte("Ok."))
			case "/api/v2/torrents/info":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"hash": wantHash, "name": "Proxy.Sample.mkv", "state": "downloading"},
				})
			default:
				_, _ = w.Write([]byte("{}"))
			}
		}))
	}
	qbDefaultSrv := newMockQB(false)
	defer qbDefaultSrv.Close()
	qbSiteSrv := newMockQB(true)
	defer qbSiteSrv.Close()

	dlMgr := downloader.NewMultiManager(nil)
	_, _ = dlMgr.Register(downloader.InstanceConfig{Name: "qb_default", Type: "qbittorrent", BaseURL: qbDefaultSrv.URL, Enabled: true, Default: true})
	_, _ = dlMgr.Register(downloader.InstanceConfig{Name: "qb_site", Type: "qbittorrent", BaseURL: qbSiteSrv.URL, Enabled: true})

	var eventCount atomic.Int32
	unsub := bus.Subscribe(domain.EventDownloadAdded, func(_ context.Context, _ domain.Event) {
		eventCount.Add(1)
	})
	defer unsub()

	backend := api.NewMCPBackend(api.Dependencies{
		DB:         database,
		Config:     cfgMgr,
		Downloader: dlMgr,
		Bus:        bus,
		Logs:       logMgr,
	})

	// 场景 A：传非法 save_path（/etc/evil）必须拦截
	if ok, _, _, err := backend.Download.Add(ctx, "admin", map[string]any{
		"enclosure": "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
		"save_path": "/etc/evil",
	}); ok || err == nil {
		t.Fatalf("敏感保存路径 /etc/evil 必须被拦截")
	}

	// 场景 B：传非合法 Bencode 的 torrent_content 必须拦截
	if ok, _, _, err := backend.Download.Add(ctx, "admin", map[string]any{
		"torrent_content": base64.StdEncoding.EncodeToString([]byte("<html>not a torrent</html>")),
	}); ok || err == nil {
		t.Fatalf("非 Bencode 的 torrent_content 必须被拒绝")
	}

	// 场景 C：经真实 MCP JSON-RPC（dec.UseNumber -> json.Number）按 Schema 传 site（非 site_id），
	// 验证命中代理站点 + 走代理 Transport + ResolveTargetStrict 选 qb_site + 自动分配 Directories + 写 downloadhistory + 广播事件
	mcpAuth := mcp.NewAuthenticator(mcp.AuthConfig{
		APITokenProvider: func() string { return "test-mcp-dl-token" },
		Superuser:        "alice_admin",
	})
	mcpSrv := mcp.NewServer(mcpAuth, backend)
	rpcReqBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name": "download_add",
			"arguments": map[string]any{
				"enclosure": siteSrv.URL + "/api/torrent/genDlToken?id=99",
				"site":      siteID,
				"title":     "Proxy.Sample.2026",
			},
		},
	})
	httpReq := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(rpcReqBody))
	httpReq.Header.Set("X-API-KEY", "test-mcp-dl-token")
	httpRR := httptest.NewRecorder()
	mcpSrv.ServeHTTP(httpRR, httpReq)
	if httpRR.Code != http.StatusOK || !strings.Contains(httpRR.Body.String(), wantHash) || strings.Contains(httpRR.Body.String(), `"isError":true`) {
		t.Fatalf("MCP HTTP download_add 使用 site(json.Number) 走代理换票失败: code=%d body=%s", httpRR.Code, httpRR.Body.String())
	}
	if proxyHits.Load() == 0 {
		t.Fatalf("siteRow.Proxy=1 时必须走代理 Transport，实际 proxyHits=0")
	}
	if dlTokenHits.Load() != 1 {
		t.Fatalf("期望调用一次 genDlToken，实际 %d", dlTokenHits.Load())
	}
	qbMu.Lock()
	gotSiteAdds := qbSiteAddCount
	gotDefaultAdds := qbDefaultAddCnt
	gotSavePath := qbSiteSavePath
	qbMu.Unlock()
	if gotSiteAdds != 1 || gotDefaultAdds != 0 {
		t.Fatalf("ResolveTargetStrict 应优先命中站点绑定下载器 qb_site，实际 qb_site=%d qb_default=%d", gotSiteAdds, gotDefaultAdds)
	}
	if gotSavePath != autoDir {
		t.Fatalf("未传 save_path 时应自动回退 Directories 下载目录 %q，实际 %q", autoDir, gotSavePath)
	}

	// 验证 downloadhistory 落库含 username 与 Channel="MCP"
	hist, err := database.ListDownloadHistory(ctx, 1, 10)
	if err != nil || len(hist) != 1 {
		t.Fatalf("MCP download_add 推送成功后必须写入 downloadhistory，实际 len=%d err=%v", len(hist), err)
	}
	if hist[0].Username != "alice_admin" || hist[0].Downloader != "qb_site" || hist[0].DownloadHash != wantHash || hist[0].Channel != "MCP" {
		t.Fatalf("downloadhistory 字段落库异常: %+v", hist[0])
	}
	deadline := time.Now().Add(2 * time.Second)
	for eventCount.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if eventCount.Load() == 0 {
		t.Fatalf("MCP download_add 推送成功后应广播 EventDownloadAdded 事件")
	}
}
