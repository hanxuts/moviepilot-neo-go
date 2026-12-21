package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type guardStubMetaGateway struct {
	mu    sync.Mutex
	media *domain.MediaInfo
	err   error
}

func (g *guardStubMetaGateway) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (g *guardStubMetaGateway) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return nil, g.err
	}
	if g.media == nil {
		return nil, nil
	}
	cp := *g.media
	return &cp, nil
}
func (g *guardStubMetaGateway) GetMediaDetail(_ context.Context, _ string, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	return nil, nil
}
func (g *guardStubMetaGateway) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (g *guardStubMetaGateway) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (g *guardStubMetaGateway) Discover(_ context.Context, _ string, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestManualTransferOverridesEpisodeGroupSeasonZeroAndFolderFlags(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3820,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "manual_overrides.db"),
		DBWALEnable:                      true,
		SecretKey:                        "override_test_secret_key_001",
		ResourceSecretKey:                "override_test_res_secret_001",
		APIToken:                         "override_test_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	// 配置默认目录规则开启 library_type_folder=true 与 library_category_folder=true
	defaultRoot := filepath.Join(tmpDir, "default_lib")
	_ = database.SetConfig(ctx, "Directories", []map[string]any{{
		"name":                    "默认",
		"library_path":            defaultRoot,
		"library_storage":         "local",
		"library_type_folder":     true,
		"library_category_folder": true,
	}})

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	bus := eventbus.New(32)
	defer bus.Close()
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	engine := metainfo.NewEngine(metainfo.ParseOptions{})
	gw := &guardStubMetaGateway{
		media: &domain.MediaInfo{
			Title:    "胆大党",
			Year:     "2024",
			Type:     domain.MediaTypeTV,
			TMDBID:   240411,
			Category: "日番",
		},
	}
	mediaChain := chain.NewMediaChain(engine, gw)

	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: defaultRoot,
		},
		LocalExec:    localCopyExecForTest{},
		HistoryStore: chain.NewDBTransferHistoryStore(database),
		Events:       bus,
		Logger:       logMgr.Logger(domain.ScopeTransfer),
	})

	srv := api.NewServer(api.Dependencies{
		Config:        cfgMgr,
		DB:            database,
		Logs:          logMgr,
		Cache:         cache.NewShardedLRU(128, 4),
		Bus:           bus,
		Auth:          authSvc,
		Recognizer:    engine,
		MediaChain:    mediaChain,
		TransferChain: tc,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	tok := loginTestToken(t, ts.URL, "admin", "Admin@2026!")

	dlDir := filepath.Join(tmpDir, "downloads")
	_ = os.MkdirAll(dlDir, 0o755)
	customLib := filepath.Join(tmpDir, "custom_lib")

	// 1. season=2 + episode_offset=EP-12 + episode_part=Part1 + episode_group + 自定义 dest_root：
	//    校验预览 GET /api/v1/transfer/name 与实盘 POST /api/v1/transfer/manual 与 DB 三端一致！
	srcA := filepath.Join(dlDir, "[SubsPlease] Dandadan - S01E13 (1080p) [Test].mkv")
	_ = os.WriteFile(srcA, []byte("dandadan-ep13"), 0o644)

	_, prevBody := doAuthedJSON(t, http.MethodGet,
		ts.URL+"/api/v1/transfer/name?filename="+url.QueryEscape(srcA)+"&season=2&episode_offset=EP-12&episode_part=Part1&episode_group=eg-123&dest_root="+url.QueryEscape(customLib),
		tok, nil)
	var prevResp struct {
		Success bool `json:"success"`
		Data    struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal(prevBody, &prevResp); err != nil || !prevResp.Success {
		t.Fatalf("预览请求失败: err=%v body=%s", err, string(prevBody))
	}

	_, execBody := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", tok, map[string]any{
		"path":           srcA,
		"dest_root":      customLib,
		"transfer_type":  "copy",
		"season":         2,
		"episode_offset": "EP-12",
		"episode_part":   "Part1",
		"episode_group":  "eg-123",
	})
	var execResp struct {
		Success bool                  `json:"success"`
		Data    chain.TransferOutcome `json:"data"`
	}
	if err := json.Unmarshal(execBody, &execResp); err != nil || !execResp.Success {
		t.Fatalf("手动整理失败: err=%v body=%s", err, string(execBody))
	}

	if !strings.HasPrefix(prevResp.Data.Name, "电视剧/日番/胆大党 (2024)/Season 02/") ||
		!strings.Contains(prevResp.Data.Name, "S02E01") ||
		!strings.Contains(prevResp.Data.Name, "Part1") {
		t.Fatalf("预览相对路径未生效 season=2/EP-12/Part1/folderFlags: got=%q", prevResp.Data.Name)
	}
	if execResp.Data.MediaRelPath.String() != prevResp.Data.Name {
		t.Fatalf("实盘相对路径与预览不一致: prev=%q exec=%q", prevResp.Data.Name, execResp.Data.MediaRelPath.String())
	}
	rowsA, _, _ := database.ListTransferHistory(ctx, "胆大党", nil, 1, 10)
	if len(rowsA) != 1 || rowsA[0].Seasons != "S02" || rowsA[0].Episodes != "E01" || rowsA[0].EpisodeGroup != "eg-123" {
		t.Fatalf("DB 历史记录应为 S02 E01 eg-123，实际=%+v", rowsA)
	}

	// 2. 验证 S00E00（season=0, episodes=[0]）与绝对集番剧默认季 S01
	srcZero := filepath.Join(dlDir, "Sherlock.S00E00.Special.1080p.mkv")
	_ = os.WriteFile(srcZero, []byte("sherlock-s00e00"), 0o644)
	gw.mu.Lock()
	gw.media = &domain.MediaInfo{Title: "神探夏洛克", Year: "2010", Type: domain.MediaTypeTV, TMDBID: 19885, Category: "欧美剧"}
	gw.mu.Unlock()
	_, zeroBody := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", tok, map[string]any{
		"path":          srcZero,
		"dest_root":     customLib,
		"transfer_type": "copy",
	})
	var zeroResp api.APIResponse
	if err := json.Unmarshal(zeroBody, &zeroResp); err != nil || !zeroResp.Success {
		t.Fatalf("S00E00 整理失败: err=%v body=%s", err, string(zeroBody))
	}
	rowsZ, _, _ := database.ListTransferHistory(ctx, "神探夏洛克", nil, 1, 10)
	if len(rowsZ) != 1 || rowsZ[0].Seasons != "S00" || rowsZ[0].Episodes != "E00" {
		t.Fatalf("S00E00 历史应精确记录 S00/E00，实际=%+v", rowsZ)
	}

	srcAbs := filepath.Join(dlDir, "[LoliHouse] Sousou no Frieren - 28 [1080p].mkv")
	_ = os.WriteFile(srcAbs, []byte("frieren-28"), 0o644)
	gw.mu.Lock()
	gw.media = &domain.MediaInfo{Title: "葬送的芙莉莲", Year: "2023", Type: domain.MediaTypeTV, TMDBID: 209867, Category: "日番"}
	gw.mu.Unlock()
	_, absBody := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", tok, map[string]any{
		"path":          srcAbs,
		"dest_root":     customLib,
		"transfer_type": "copy",
	})
	var absResp api.APIResponse
	if err := json.Unmarshal(absBody, &absResp); err != nil || !absResp.Success {
		t.Fatalf("绝对集番剧整理失败: err=%v body=%s", err, string(absBody))
	}
	rowsAbs, _, _ := database.ListTransferHistory(ctx, "葬送的芙莉莲", nil, 1, 10)
	if len(rowsAbs) != 1 || rowsAbs[0].Seasons != "S01" || rowsAbs[0].Episodes != "E28" {
		t.Fatalf("绝对集番剧缺省季应写入 S01/E28，实际=%+v", rowsAbs)
	}
}

type localCopyExecForTest struct{}

func (localCopyExecForTest) TransferLocal(_ context.Context, srcPath, destPath string, _ chain.TransferMode) error {
	b, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(destPath, b, 0o644)
}

func TestManualTransferBackgroundQueue(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcDir := filepath.Join(tmpDir, "downloads")
	destDir := filepath.Join(tmpDir, "library")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		t.Fatal(err)
	}
	src1 := filepath.Join(srcDir, "Frieren.S01E01.1080p.WEB-DL.mkv")
	src2 := filepath.Join(srcDir, "Frieren.S01E02.1080p.WEB-DL.mkv")
	if err := os.WriteFile(src1, []byte("episode-1-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src2, []byte("episode-2-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3822,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "bg.db"),
		DBWALEnable:                      true,
		SecretKey:                        "bg_queue_secret_key_001",
		ResourceSecretKey:                "bg_queue_res_secret_001",
		APIToken:                         "bg_queue_api_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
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
	bus := eventbus.New(32)
	defer bus.Close()
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	engine := metainfo.NewEngine(metainfo.ParseOptions{})
	gw := &guardStubMetaGateway{
		media: &domain.MediaInfo{
			Title:    "葬送的芙莉莲",
			Year:     "2023",
			Type:     domain.MediaTypeTV,
			TMDBID:   209867,
			Category: "日番",
		},
	}
	mediaChain := chain.NewMediaChain(engine, gw)
	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: destDir,
		},
		HistoryStore: chain.NewDBTransferHistoryStore(database),
		Events:       bus,
	})
	defer tc.Close()

	srv := api.NewServer(api.Dependencies{
		Config:        cfgMgr,
		DB:            database,
		Logs:          logMgr,
		Cache:         cache.NewShardedLRU(128, 4),
		Bus:           bus,
		Auth:          authSvc,
		Recognizer:    engine,
		MediaChain:    mediaChain,
		TransferChain: tc,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	tok := loginTestToken(t, ts.URL, "admin", "Admin@2026!")

	// 提交 background=true 后台整理：HTTP 立即返回受理 2 项
	_, respBody := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", tok, map[string]any{
		"fileitems": []map[string]any{
			{"storage": "local", "path": src1, "name": filepath.Base(src1)},
			{"storage": "local", "path": src2, "name": filepath.Base(src2)},
		},
		"src_storage":    "local",
		"target_storage": "local",
		"dest_root":      destDir,
		"transfer_type":  "copy",
		"background":     true,
	})
	var resp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
		Data    struct {
			Background bool `json:"background"`
			Queued     int  `json:"queued"`
		} `json:"data"`
	}
	if err := json.Unmarshal(respBody, &resp); err != nil || !resp.Success || !resp.Data.Background || resp.Data.Queued != 2 {
		t.Fatalf("background 整理响应异常: err=%v body=%s", err, string(respBody))
	}

	// 轮询等待后台协程顺序完成 2 项整理并清空队列
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		rows, _, _ := database.ListTransferHistory(ctx, "葬送的芙莉莲", nil, 1, 10)
		if len(rows) == 2 && len(tc.ActiveTasks()) == 0 {
			if !rows[0].Status || !rows[1].Status {
				t.Fatalf("后台整理历史状态应全部成功: %+v", rows)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	rows, _, _ := database.ListTransferHistory(ctx, "葬送的芙莉莲", nil, 1, 10)
	t.Fatalf("等待后台整理完成超时: history=%d active=%d", len(rows), len(tc.ActiveTasks()))
}
