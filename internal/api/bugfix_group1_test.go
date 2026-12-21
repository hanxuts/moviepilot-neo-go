package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type bugfixGroup1StubDownloader struct {
	torrents []downloader.TorrentItem
	started  []string
	stopped  []string
	removed  []string
}

func (d *bugfixGroup1StubDownloader) Name() string                         { return "qb-bugfix" }
func (d *bugfixGroup1StubDownloader) Type() string                         { return downloader.TypeQBittorrent }
func (d *bugfixGroup1StubDownloader) Ping(context.Context) (string, error) { return "4.6.5", nil }
func (d *bugfixGroup1StubDownloader) ListTorrents(_ context.Context, _ downloader.ListFilter) ([]downloader.TorrentItem, error) {
	// 故意模拟部分驱动忽略 Hashes 过滤返回全量的情况，验证 controlDownload 精确比对 hash
	return append([]downloader.TorrentItem(nil), d.torrents...), nil
}
func (d *bugfixGroup1StubDownloader) AddTorrent(context.Context, downloader.AddOptions) (*downloader.AddResult, error) {
	return &downloader.AddResult{}, nil
}
func (d *bugfixGroup1StubDownloader) StartTorrents(_ context.Context, hashes []string) error {
	d.started = append(d.started, hashes...)
	return nil
}
func (d *bugfixGroup1StubDownloader) StopTorrents(_ context.Context, hashes []string) error {
	d.stopped = append(d.stopped, hashes...)
	return nil
}
func (d *bugfixGroup1StubDownloader) RemoveTorrents(_ context.Context, hashes []string, _ bool) (*downloader.DeleteResult, error) {
	d.removed = append(d.removed, hashes...)
	return &downloader.DeleteResult{DeletedCount: len(hashes)}, nil
}
func (d *bugfixGroup1StubDownloader) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (d *bugfixGroup1StubDownloader) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *bugfixGroup1StubDownloader) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *bugfixGroup1StubDownloader) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *bugfixGroup1StubDownloader) GetTorrentFiles(context.Context, string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *bugfixGroup1StubDownloader) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *bugfixGroup1StubDownloader) Reannounce(context.Context, []string) error { return nil }

func doBugfixAuthedReq(t *testing.T, tsURL, jwt, method, pathStr string, body any) (int, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, tsURL+pathStr, rdr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

func TestBugfixGroup1_PathGuardsForManualTransferNamePreviewAndStrmDirs(t *testing.T) {
	ctx := context.Background()
	tmpRoot := t.TempDir()
	cfgDir := filepath.Join(tmpRoot, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	safeDlDir := filepath.Join(t.TempDir(), "downloads")
	safeLibDir := filepath.Join(t.TempDir(), "library")
	if err := os.MkdirAll(safeDlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(safeLibDir, 0o755); err != nil {
		t.Fatal(err)
	}
	safeVideo := filepath.Join(safeDlDir, "Fight.Club.1999.1080p.mkv")
	if err := os.WriteFile(safeVideo, []byte("video-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgProbeVideo := filepath.Join(cfgDir, "probe.mkv")
	if err := os.WriteFile(cfgProbeVideo, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3891,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass123!",
		SecretKey:                        "bugfix_g1_secret_0123456789abcdef0123456789abcdef",
		ResourceSecretKey:                "bugfix_g1_res_0123456789abcdef0123456789abcdef",
		APIToken:                         "bugfix_g1_tok",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)
	bus := eventbus.New(16)
	defer bus.Close()
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	lex := metainfo.NewEngine(metainfo.ParseOptions{})
	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:    domain.PathProjector{LocalRoot: safeLibDir},
		HistoryStore: chain.NewDBTransferHistoryStore(database),
		Events:       bus,
	})
	defer tc.Close()

	srv := NewServer(Dependencies{
		Config:        cfgMgr,
		DB:            database,
		Logs:          logMgr,
		Cache:         cache.NewShardedLRU(64, 4),
		Bus:           bus,
		Auth:          authSvc,
		Recognizer:    lex,
		TransferChain: tc,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jwt, _ := loginUserTokens(t, ts.URL, "admin", "AdminPass123!")

	// 1. BUG-001: POST /api/v1/transfer/manual 拒绝路径穿越、相对路径、/etc/passwd 及写入 /config 或 ConfigDir
	badManualReqs := []map[string]any{
		{"path": "../../etc/passwd", "dest_root": safeLibDir},
		{"path": "relative/Fight.Club.mkv", "dest_root": safeLibDir},
		{"path": "/etc/passwd", "dest_root": safeLibDir},
		{"path": cfgProbeVideo, "dest_root": safeLibDir},
		{"path": safeVideo, "dest_root": "/config"},
		{"path": safeVideo, "dest_root": cfgDir},
		{"path": safeVideo, "dest_root": filepath.Join(cfgDir, "media")},
		{"path": safeVideo, "dest_root": "relative_dest"},
	}
	for _, payload := range badManualReqs {
		code, raw := doBugfixAuthedReq(t, ts.URL, jwt, http.MethodPost, "/api/v1/transfer/manual", payload)
		if code != http.StatusBadRequest && code != http.StatusForbidden {
			t.Fatalf("非法手动整理请求 %+v 应返回 400/403，实际=%d body=%s", payload, code, string(raw))
		}
	}

	// 2. BUG-001: GET /api/v1/transfer/name 拦截路径穿越与敏感 dest_root
	badPreviewURLs := []string{
		"/api/v1/transfer/name?filename=" + url.QueryEscape("../../../etc/passwd"),
		"/api/v1/transfer/name?filename=Fight.Club.1999.mkv&dest_root=" + url.QueryEscape("/config"),
		"/api/v1/transfer/name?filename=Fight.Club.1999.mkv&dest_root=" + url.QueryEscape(cfgDir),
		"/api/v1/transfer/name?filename=Fight.Club.1999.mkv&dest_root=" + url.QueryEscape("relative/lib"),
		"/api/v1/transfer/name?filename=Fight.Club.1999.mkv&dest_root=" + url.QueryEscape("/media/../etc"),
	}
	for _, u := range badPreviewURLs {
		code, raw := doBugfixAuthedReq(t, ts.URL, jwt, http.MethodGet, u, nil)
		if code != http.StatusBadRequest && code != http.StatusForbidden {
			t.Fatalf("非法预览请求 %s 应返回 400/403，实际=%d body=%s", u, code, string(raw))
		}
	}
	// 合法预览应返回 200
	okCode, _ := doBugfixAuthedReq(t, ts.URL, jwt, http.MethodGet,
		"/api/v1/transfer/name?filename=Fight.Club.1999.1080p.mkv&dest_root="+url.QueryEscape(safeLibDir), nil)
	if okCode != http.StatusOK {
		t.Fatalf("合法重命名预览应返回 200，实际=%d", okCode)
	}
}

func TestBugfixGroup1_NotFoundChecksMediaServerLiveFallbackAndNotExistsExplicitTotal(t *testing.T) {
	ctx := context.Background()
	tmpRoot := t.TempDir()
	cfgDir := filepath.Join(tmpRoot, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var embyRootRefreshes atomic.Int32
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/System/Info":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "srv_emby_1", "ServerName": "TestEmby"})
		case "/emby/Library/Refresh":
			embyRootRefreshes.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case "/emby/Users/u1/Items/item_550":
			_ = json.NewEncoder(w).Encode(map[string]any{"Id": "item_550", "Name": "Fight Club", "Type": "Movie"})
		case "/emby/Users/u1/Items":
			// 1. GetLatestItems 请求（SortBy=DateCreated）
			if r.URL.Query().Get("SortBy") == "DateCreated" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "item_550",
							"ParentId":       "lib_mv",
							"Type":           "Movie",
							"Name":           "Fight Club (1999)",
							"ProductionYear": 1999,
							"Path":           "/media/Movies/Fight Club (1999)/Fight Club.strm",
							"ProviderIds":    map[string]string{"Tmdb": "550"},
						},
					},
				})
				return
			}
			// 2. FindMediaPresence 请求：模拟无 ProviderIds 但标题+年份匹配（同时验证 BUG-005 + BUG-015 联动）
			if r.URL.Query().Get("SearchTerm") == "Fight Club" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"Items": []map[string]any{
						{
							"Id":             "item_550",
							"ParentId":       "lib_mv",
							"Type":           "Movie",
							"Name":           "Fight Club (1999)",
							"ProductionYear": 1999,
							"Path":           "/media/Movies/Fight Club (1999)/Fight Club.strm",
							"ProviderIds":    map[string]string{},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer embySrv.Close()

	// Mock TMDB：The Last of Us (100088) 第一季返回 9 集
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/3/tv/100088" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":             100088,
				"name":           "最后生还者",
				"original_name":  "The Last of Us",
				"first_air_date": "2023-01-15",
				"seasons": []map[string]any{
					{"season_number": 1, "episode_count": 9},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer tmdbSrv.Close()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3892,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass123!",
		SecretKey:                        "bugfix_g1b_secret_0123456789abcdef0123456789abcdef",
		ResourceSecretKey:                "bugfix_g1b_res_0123456789abcdef0123456789abcdef",
		APIToken:                         "bugfix_g1b_tok",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	msMgr := mediaserver.NewManager(mediaserver.DefaultRefreshDebounce, nil)
	defer func() { _ = msMgr.Close(ctx) }()
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    "test-emby",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embySrv.URL,
		APIKey:  "emby_k",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	stubDL := &bugfixGroup1StubDownloader{
		torrents: []downloader.TorrentItem{
			{Hash: "1111222233334444555566667777888899990000", Name: "Real.Torrent"},
		},
	}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:    "qb-bugfix",
		Type:    downloader.TypeQBittorrent,
		Enabled: true,
		Default: true,
	}, stubDL)

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "0123456789abcdef0123456789abcdef",
		BaseURL:       tmdbSrv.URL + "/3",
		HTTPClient:    tmdbSrv.Client(),
	})
	metaAgg := metadata.NewAggregator(metadata.AggregatorConfig{TMDB: tmdbCli})

	srv := NewServer(Dependencies{
		Config:      cfgMgr,
		DB:          database,
		Logs:        logMgr,
		Cache:       cache.NewShardedLRU(64, 4),
		Auth:        authSvc,
		Downloader:  dlMgr,
		MediaServer: msMgr,
		Metadata:    metaAgg,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jwt, _ := loginUserTokens(t, ts.URL, "admin", "AdminPass123!")

	// 1. BUG-008: 下载控制对不存在 hash 返回 404，对存在 hash 返回 200
	for _, reqSpec := range [][2]string{
		{http.MethodGet, "/api/v1/download/start/nonexistent_hash"},
		{http.MethodGet, "/api/v1/download/stop/nonexistent_hash"},
		{http.MethodDelete, "/api/v1/download/nonexistent_hash"},
	} {
		code, raw := doBugfixAuthedReq(t, ts.URL, jwt, reqSpec[0], reqSpec[1], nil)
		if code != http.StatusNotFound {
			t.Fatalf("%s %s 不存在 hash 应返回 404，实际=%d body=%s", reqSpec[0], reqSpec[1], code, string(raw))
		}
	}
	okDLCode, _ := doBugfixAuthedReq(t, ts.URL, jwt, http.MethodGet, "/api/v1/download/start/1111222233334444555566667777888899990000", nil)
	if okDLCode != http.StatusOK || len(stubDL.started) != 1 {
		t.Fatalf("存在的下载任务 start 应成功返回 200，实际 code=%d started=%v", okDLCode, stubDL.started)
	}

	// 2. BUG-012/BUG-025: storage/mkdir 空目录名返回 400
	existingDir := t.TempDir()
	for _, body := range []map[string]any{
		{"storage": "local", "path": existingDir, "name": ""},
		{"storage": "local", "path": existingDir, "name": "   "},
		{"storage": "local", "path": existingDir},
	} {
		code, raw := doBugfixAuthedReq(t, ts.URL, jwt, http.MethodPost, "/api/v1/storage/mkdir", body)
		if code != http.StatusBadRequest {
			t.Fatalf("storage/mkdir 空目录名 %+v 应返回 400，实际=%d body=%s", body, code, string(raw))
		}
	}

	// 3. BUG-012/BUG-025: storage/usage/{name} 未知名称返回 404，已知存储返回 200
	uCode, uRaw := doBugfixAuthedReq(t, ts.URL, jwt, http.MethodGet, "/api/v1/storage/usage/nonexistent", nil)
	if uCode != http.StatusNotFound {
		t.Fatalf("未知存储 usage 应返回 404，实际=%d body=%s", uCode, string(uRaw))
	}
	localCode, _ := doBugfixAuthedReq(t, ts.URL, jwt, http.MethodGet, "/api/v1/storage/usage/local", nil)
	if localCode != http.StatusOK {
		t.Fatalf("local 存储 usage 应返回 200，实际=%d", localCode)
	}

	// 4. BUG-012: mediaserver/play/{itemid} 对 -1 与不存在 ID 返回 404，真实存在条目返回 200
	for _, badID := range []string{"-1", "99999999"} {
		pCode, pRaw := doBugfixAuthedReq(t, ts.URL, jwt, http.MethodGet, "/api/v1/mediaserver/play/"+badID, nil)
		if pCode != http.StatusNotFound {
			t.Fatalf("mediaserver/play/%s 应返回 404，实际=%d body=%s", badID, pCode, string(pRaw))
		}
	}
	okPlayCode, okPlayRaw := doBugfixAuthedReq(t, ts.URL, jwt, http.MethodGet, "/api/v1/mediaserver/play/item_550", nil)
	if okPlayCode != http.StatusOK {
		t.Fatalf("真实存在条目 mediaserver/play/item_550 应返回 200，实际=%d body=%s", okPlayCode, string(okPlayRaw))
	}

	// 5. BUG-005 & BUG-015: 本地 mediaserveritem 为空时，exists 实时回源并回填快照；latest 同样支持实时拉取
	exCode, exRaw := doBugfixAuthedReq(t, ts.URL, jwt, http.MethodGet,
		"/api/v1/mediaserver/exists?tmdbid=550&title="+url.QueryEscape("Fight Club")+"&year=1999&type=movie", nil)
	if exCode != http.StatusOK {
		t.Fatalf("mediaserver/exists 请求失败: code=%d body=%s", exCode, string(exRaw))
	}
	var exResp struct {
		Item map[string]any `json:"item"`
	}
	_ = json.Unmarshal(exRaw, &exResp)
	if exResp.Item == nil || exResp.Item["id"] != "item_550" {
		t.Fatalf("本地快照为空时 exists 应实时回源命中 item_550，实际=%s", string(exRaw))
	}

	// 清空快照表验证 latest 实时回源拉取并回填
	_, _ = database.Exec(ctx, `DELETE FROM mediaserveritem`)
	latCode, latRaw := doBugfixAuthedReq(t, ts.URL, jwt, http.MethodGet, "/api/v1/mediaserver/latest", nil)
	if latCode != http.StatusOK {
		t.Fatalf("mediaserver/latest 请求失败: code=%d body=%s", latCode, string(latRaw))
	}
	var latItems []map[string]any
	_ = json.Unmarshal(latRaw, &latItems)
	if len(latItems) != 1 || latItems[0]["id"] != "item_550" {
		t.Fatalf("本地快照为空时 latest 应实时拉取最新条目，实际=%s", string(latRaw))
	}

	// 6. BUG-012/BUG-025: mediaserver/refresh 空路径且未传 name/all 返回 400；传 {name} 触发全库刷新返回 200
	for _, emptyReq := range []map[string]any{{}, {"server": "test-emby", "path": ""}} {
		rCode, rRaw := doBugfixAuthedReq(t, ts.URL, jwt, http.MethodPost, "/api/v1/mediaserver/refresh", emptyReq)
		if rCode != http.StatusBadRequest {
			t.Fatalf("空路径刷新 %+v 应返回 400，实际=%d body=%s", emptyReq, rCode, string(rRaw))
		}
	}
	nameRefCode, nameRefRaw := doBugfixAuthedReq(t, ts.URL, jwt, http.MethodPost, "/api/v1/mediaserver/refresh", map[string]any{"name": "test-emby"})
	if nameRefCode != http.StatusOK || embyRootRefreshes.Load() != 1 {
		t.Fatalf("{name: test-emby} 应触发 RefreshRoot 全库刷新并返回 200，实际 code=%d count=%d body=%s",
			nameRefCode, embyRootRefreshes.Load(), string(nameRefRaw))
	}

	// 7. BUG-012/BUG-025: 删除不存在的整理历史与下载历史返回 404
	if code, raw := doBugfixAuthedReq(t, ts.URL, jwt, http.MethodDelete, "/api/v1/history/transfer?id=999999", nil); code != http.StatusNotFound {
		t.Fatalf("删除不存在的整理历史应返回 404，实际=%d body=%s", code, string(raw))
	}
	if code, raw := doBugfixAuthedReq(t, ts.URL, jwt, http.MethodDelete, "/api/v1/history/download?id=999999", nil); code != http.StatusNotFound {
		t.Fatalf("删除不存在的下载历史应返回 404，实际=%d body=%s", code, string(raw))
	}

	// 8. BUG-031: mediaserver/notexists 显式传 season=1 + total_episode=2 时优先使用调用方参数，不被 TMDB 9 集覆盖
	neCode, neRaw := doBugfixAuthedReq(t, ts.URL, jwt, http.MethodPost, "/api/v1/mediaserver/notexists", map[string]any{
		"tmdbid":        100088,
		"type":          "tv",
		"season":        1,
		"total_episode": 2,
	})
	if neCode != http.StatusOK {
		t.Fatalf("mediaserver/notexists 请求失败: code=%d body=%s", neCode, string(neRaw))
	}
	var neList []struct {
		Season       int   `json:"season"`
		Episodes     []int `json:"episodes"`
		TotalEpisode int   `json:"total_episode"`
	}
	if err := json.Unmarshal(neRaw, &neList); err != nil || len(neList) != 1 {
		t.Fatalf("解析 notexists 响应失败: err=%v body=%s", err, string(neRaw))
	}
	if neList[0].Season != 1 || neList[0].TotalEpisode != 2 || !reflect.DeepEqual(neList[0].Episodes, []int{1, 2}) {
		t.Fatalf("显式 season=1 + total_episode=2 应返回缺失 [1,2] total_episode=2，实际=%+v", neList[0])
	}
}
