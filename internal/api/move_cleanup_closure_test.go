package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func TestAPIMoveCleanupClosure_ManualTransferAndCleanedSavePath(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot",
		Host:                     "127.0.0.1",
		Port:                     3861,
		ConfigDir:                tmp,
		LogDir:                   filepath.Join(tmp, "logs"),
		DBType:                   "sqlite",
		DBSQLitePath:             filepath.Join(tmp, "move_closure_api.db"),
		DBWALEnable:              true,
		SecretKey:                "move_closure_sec_001",
		ResourceSecretKey:        "move_closure_res_001",
		APIToken:                 "move_closure_api_token_001",
		Superuser:                "admin",
		SuperuserPassword:        "Admin@2026!",
		AccessTokenExpireMinutes: 60,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	mediaTmp := t.TempDir()
	dlRoot := filepath.Join(mediaTmp, "downloads")
	libRoot := filepath.Join(mediaTmp, "library")
	if err := os.MkdirAll(dlRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "MoveClosureRule",
			"download_path":           dlRoot,
			"library_path":            libRoot,
			"library_storage":         "local",
			"transfer_type":           "move",
			"scraping":                false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	stubDL := &issue158StubDownloader{
		name:  "qb-main",
		files: make(map[string][]downloader.TorrentFile),
	}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{
		Name:         "qb-main",
		Type:         downloader.TypeQBittorrent,
		Enabled:      true,
		DownloadRoot: dlRoot,
	}, stubDL)

	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:    domain.PathProjector{LocalRoot: libRoot},
		LocalExec:    issue158APILocalMoveExec{},
		HistoryStore: chain.NewDBTransferHistoryStore(database),
	})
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

	srv := api.NewServer(api.Dependencies{
		DB:            database,
		Config:        cfgMgr,
		Auth:          authSvc,
		Logs:          logMgr,
		Downloader:    dlMgr,
		TransferChain: tc,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := loginTestToken(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	// Case 1: 删历史联动删种时，若子目录型 save_path 已被清空但严格位于真实挂载的 download_path 下，仍应正常删种
	cleanedSaveDir := filepath.Join(dlRoot, "CategorySub", "Gone.Show.S01E01")
	hCleaned := strings.Repeat("1", 40)
	stubDL.torrents = []downloader.TorrentItem{
		{
			Hash:        hCleaned,
			Name:        "Gone.Show.S01E01.mkv",
			SavePath:    cleanedSaveDir,
			ContentPath: filepath.Join(cleanedSaveDir, "Gone.Show.S01E01.mkv"),
			IsCompleted: true,
		},
	}
	stubDL.files[hCleaned] = []downloader.TorrentFile{{Name: "Gone.Show.S01E01.mkv", Wanted: true}}
	r1, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, download_hash, status, date) VALUES (?, 'local', '', 'local', 'move', '电视剧', 'Gone Show', 158301, ?, ?, '2026-12-20 13:00:00')`,
		filepath.Join(cleanedSaveDir, "Gone.Show.S01E01.mkv"), hCleaned, true)
	if err != nil {
		t.Fatal(err)
	}
	id1, _ := r1.LastInsertId()
	resp1, body1 := doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id1, 10)+"&deletesrc=true", token, nil)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("case1 status=%d body=%s", resp1.StatusCode, string(body1))
	}
	var out1 struct {
		Success bool `json:"success"`
		Data    struct {
			TorrentsDeleted int `json:"torrents_deleted"`
		} `json:"data"`
	}
	_ = json.Unmarshal(body1, &out1)
	if !out1.Success || out1.Data.TorrentsDeleted != 1 {
		t.Fatalf("已清空子目录型 save_path 位于 download_path 下时应联动删种，body=%s", string(body1))
	}

	// Case 2: 手动整理 move 移走已完成单集 qB 种子后，自动联动删除原 qB 种子并清理残留杂项与空目录
	manualDir := filepath.Join(dlRoot, "Manual.Move.Show.S01E01")
	if err := os.MkdirAll(manualDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manualVideo := filepath.Join(manualDir, "Manual.Move.Show.S01E01.1080p.mkv")
	if err := os.WriteFile(manualVideo, []byte("manual-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(manualDir, "Manual.Move.Show.S01E01.nfo"), []byte("nfo"), 0o644); err != nil {
		t.Fatal(err)
	}
	hManual := strings.Repeat("2", 40)
	stubDL.removed = nil
	stubDL.torrents = []downloader.TorrentItem{
		{
			Hash:        hManual,
			Name:        "Manual.Move.Show.S01E01",
			SavePath:    dlRoot,
			ContentPath: manualDir,
			IsCompleted: true,
		},
	}
	stubDL.files[hManual] = []downloader.TorrentFile{
		{Name: "Manual.Move.Show.S01E01/Manual.Move.Show.S01E01.1080p.mkv", Wanted: true},
		{Name: "Manual.Move.Show.S01E01/Manual.Move.Show.S01E01.nfo", Wanted: true},
	}
	resp2, body2 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", token, map[string]any{
		"path":           manualVideo,
		"storage":        "local",
		"target_storage": "local",
		"target_path":    "Manual Move Show (2025)/Season 01/Manual Move Show - S01E01.mkv",
		"dest_root":      libRoot,
		"transfer_type":  "move",
		"tmdbid":         158302,
		"type_name":      "电视剧",
		"media_type":     "电视剧",
		"season":         1,
		"episodes":       []int{1},
		"background":     false,
	})
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("case2 status=%d body=%s", resp2.StatusCode, string(body2))
	}
	if len(stubDL.removed) != 1 || stubDL.removed[0] != hManual {
		t.Fatalf("手动 move 整理完成后应自动联动删除对应 qB 种子，removed=%v body=%s", stubDL.removed, string(body2))
	}
	if _, err := os.Stat(manualDir); !os.IsNotExist(err) {
		t.Fatalf("手动 move 联动删种后应清理残留杂项并回收空种子目录: err=%v", err)
	}

	// Case 3: 手动整理 move 存在同路径辅种时，绝不可误删原任务
	crossDir := filepath.Join(dlRoot, "Manual.Cross.Movie.2025")
	if err := os.MkdirAll(crossDir, 0o755); err != nil {
		t.Fatal(err)
	}
	crossVideo := filepath.Join(crossDir, "Manual.Cross.Movie.2025.mkv")
	if err := os.WriteFile(crossVideo, []byte("cross-movie"), 0o644); err != nil {
		t.Fatal(err)
	}
	hCross1 := strings.Repeat("3", 40)
	hCross2 := strings.Repeat("4", 40)
	stubDL.removed = nil
	stubDL.torrents = []downloader.TorrentItem{
		{Hash: hCross1, Name: "Manual.Cross.Movie.2025", SavePath: dlRoot, ContentPath: crossDir, IsCompleted: true},
		{Hash: hCross2, Name: "Manual.Cross.Movie.2025-Peer", SavePath: dlRoot, ContentPath: crossDir, IsCompleted: true},
	}
	stubDL.files[hCross1] = []downloader.TorrentFile{{Name: "Manual.Cross.Movie.2025/Manual.Cross.Movie.2025.mkv", Wanted: true}}
	stubDL.files[hCross2] = []downloader.TorrentFile{{Name: "Manual.Cross.Movie.2025/Manual.Cross.Movie.2025.mkv", Wanted: true}}
	resp3, body3 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", token, map[string]any{
		"path":           crossVideo,
		"storage":        "local",
		"target_storage": "local",
		"target_path":    "Manual Cross Movie (2025)/Manual Cross Movie (2025).mkv",
		"dest_root":      libRoot,
		"transfer_type":  "move",
		"tmdbid":         158303,
		"type_name":      "电影",
		"media_type":     "电影",
		"background":     false,
	})
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("case3 status=%d body=%s", resp3.StatusCode, string(body3))
	}
	if len(stubDL.removed) != 0 {
		t.Fatalf("存在同路径辅种时手动 move 绝不可删除原种子，removed=%v", stubDL.removed)
	}
}
