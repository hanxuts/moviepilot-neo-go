package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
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

type issue158StubDownloader struct {
	mu        sync.Mutex
	name      string
	torrents  []downloader.TorrentItem
	files     map[string][]downloader.TorrentFile
	removed   []string
	removeErr error
}

func (d *issue158StubDownloader) Name() string { return d.name }
func (d *issue158StubDownloader) Type() string { return downloader.TypeQBittorrent }
func (d *issue158StubDownloader) Ping(context.Context) (string, error) {
	return "v5.3.0", nil
}
func (d *issue158StubDownloader) ListTorrents(_ context.Context, _ downloader.ListFilter) ([]downloader.TorrentItem, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]downloader.TorrentItem, len(d.torrents))
	copy(out, d.torrents)
	return out, nil
}
func (d *issue158StubDownloader) AddTorrent(context.Context, downloader.AddOptions) (*downloader.AddResult, error) {
	return &downloader.AddResult{}, nil
}
func (d *issue158StubDownloader) StartTorrents(context.Context, []string) error { return nil }
func (d *issue158StubDownloader) StopTorrents(context.Context, []string) error  { return nil }
func (d *issue158StubDownloader) RemoveTorrents(_ context.Context, hashes []string, _ bool) (*downloader.DeleteResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.removeErr != nil {
		return nil, d.removeErr
	}
	drop := make(map[string]bool, len(hashes))
	for _, h := range hashes {
		drop[strings.ToLower(h)] = true
		d.removed = append(d.removed, h)
	}
	kept := make([]downloader.TorrentItem, 0, len(d.torrents))
	for _, t := range d.torrents {
		if !drop[strings.ToLower(t.Hash)] {
			kept = append(kept, t)
		}
	}
	d.torrents = kept
	return &downloader.DeleteResult{DeletedCount: len(hashes)}, nil
}
func (d *issue158StubDownloader) SetTorrentTags(context.Context, []string, []string, bool) error {
	return nil
}
func (d *issue158StubDownloader) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *issue158StubDownloader) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *issue158StubDownloader) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *issue158StubDownloader) GetTorrentFiles(_ context.Context, hash string) ([]downloader.TorrentFile, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]downloader.TorrentFile(nil), d.files[hash]...), nil
}
func (d *issue158StubDownloader) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *issue158StubDownloader) Reannounce(context.Context, []string) error { return nil }

type issue158APILocalMoveExec struct{}

func (issue158APILocalMoveExec) TransferLocal(_ context.Context, srcPath, destPath string, mode chain.TransferMode) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	if mode == chain.TransferModeLocalMove {
		return os.Rename(srcPath, destPath)
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	return os.WriteFile(destPath, data, 0o644)
}

func TestIssue158HistoryTransferDelete_AllBugFixes(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot",
		Host:                     "127.0.0.1",
		Port:                     3858,
		ConfigDir:                tmp,
		LogDir:                   filepath.Join(tmp, "logs"),
		DBType:                   "sqlite",
		DBSQLitePath:             filepath.Join(tmp, "issue158_hist.db"),
		DBWALEnable:              true,
		SecretKey:                "issue158_secret_key_001",
		ResourceSecretKey:        "issue158_res_key_001",
		APIToken:                 "issue158_api_token_001",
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
			"name":          "TVRule",
			"download_path": dlRoot,
			"library_path":  libRoot,
			"transfer_type": "move",
		},
	}); err != nil {
		t.Fatal(err)
	}

	stubDL := &issue158StubDownloader{
		name:  "qb-main",
		files: make(map[string][]downloader.TorrentFile),
	}
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Enabled: true}, stubDL)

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
		DB:         database,
		Config:     cfgMgr,
		Auth:       authSvc,
		Logs:       logMgr,
		Downloader: dlMgr,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := loginTestToken(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	// Case 1: src 和 dest 主视频均已不存在，但仍残留同 stem 伴生字幕、空父目录、以及仅剩 .nfo 的 BEP-52 Hybrid 种子
	torDir1 := filepath.Join(dlRoot, "Moved.Show.S01E01")
	destDir1 := filepath.Join(libRoot, "Moved Show (2025)", "Season 01")
	if err := os.MkdirAll(torDir1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(destDir1, 0o755); err != nil {
		t.Fatal(err)
	}
	missingSrc1 := filepath.Join(torDir1, "Moved.Show.S01E01.mkv")
	srcSub1 := filepath.Join(torDir1, "Moved.Show.S01E01.zh.srt")
	if err := os.WriteFile(srcSub1, []byte("sub"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 残留 .nfo 不应阻断删种
	nfoRemnant := filepath.Join(torDir1, "Moved.Show.S01E01.nfo")
	if err := os.WriteFile(nfoRemnant, []byte("nfo"), 0o644); err != nil {
		t.Fatal(err)
	}
	missingDest1 := filepath.Join(destDir1, "Moved Show - S01E01.mkv")
	destSub1 := filepath.Join(destDir1, "Moved Show - S01E01.zh.srt")
	if err := os.WriteFile(destSub1, []byte("dest-sub"), 0o644); err != nil {
		t.Fatal(err)
	}

	v1Hash1 := strings.Repeat("a", 40)
	v2Trunc1 := strings.Repeat("b", 40)
	stubDL.torrents = []downloader.TorrentItem{
		{
			Hash:        v2Trunc1,
			InfoHashV1:  v1Hash1,
			InfoHashV2:  v2Trunc1 + strings.Repeat("c", 24),
			Name:        "Moved.Show.S01E01",
			SavePath:    dlRoot,
			ContentPath: torDir1,
		},
	}
	stubDL.files[v2Trunc1] = []downloader.TorrentFile{
		{Name: "Moved.Show.S01E01/Moved.Show.S01E01.mkv"},
		{Name: "Moved.Show.S01E01/Moved.Show.S01E01.nfo"},
	}

	r1, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, download_hash, status, date) VALUES (?, 'local', ?, 'local', 'move', '电视剧', 'Moved Show', 1581, ?, ?, '2026-12-20 10:00:00')`,
		missingSrc1, missingDest1, v1Hash1, true)
	if err != nil {
		t.Fatal(err)
	}
	id1, _ := r1.LastInsertId()

	resp1, body1 := doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id1, 10)+"&deletesrc=true&deletedest=true", token, nil)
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
		t.Fatalf("期望 src 不存在但仅剩 .nfo 的 Hybrid 种子联动删除成功，body=%s", string(body1))
	}
	if _, err := os.Stat(srcSub1); !os.IsNotExist(err) {
		t.Fatalf("src 不存在时仍应清理残留伴生字幕: %v", err)
	}
	if _, err := os.Stat(destSub1); !os.IsNotExist(err) {
		t.Fatalf("dest 不存在时仍应清理残留伴生字幕: %v", err)
	}
	if _, err := os.Stat(destDir1); !os.IsNotExist(err) {
		t.Fatalf("dest 变空的季目录应被回收: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(destDir1)); !os.IsNotExist(err) {
		t.Fatalf("dest 变空的剧集目录应被回收: %v", err)
	}
	if _, err := os.Stat(libRoot); err != nil {
		t.Fatalf("媒体库根目录绝不可被删: %v", err)
	}

	// Case 2: src 为空但 download_hash 非空时仍应联动删种
	h2 := strings.Repeat("d", 40)
	stubDL.removed = nil
	stubDL.torrents = []downloader.TorrentItem{
		{
			Hash:        h2,
			Name:        "OnlyHash.Show.S01E01.mkv",
			SavePath:    dlRoot,
			ContentPath: filepath.Join(dlRoot, "OnlyHash.Show.S01E01.mkv"),
		},
	}
	stubDL.files[h2] = []downloader.TorrentFile{{Name: "OnlyHash.Show.S01E01.mkv"}}
	r2, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, download_hash, status, date) VALUES ('', 'local', '', 'local', 'move', '电视剧', 'OnlyHash', 1582, ?, ?, '2026-12-20 10:05:00')`,
		h2, true)
	if err != nil {
		t.Fatal(err)
	}
	id2, _ := r2.LastInsertId()

	_, body2 := doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id2, 10)+"&deletesrc=true", token, nil)
	var out2 struct {
		Success bool `json:"success"`
		Data    struct {
			TorrentsDeleted int `json:"torrents_deleted"`
		} `json:"data"`
	}
	_ = json.Unmarshal(body2, &out2)
	if !out2.Success || out2.Data.TorrentsDeleted != 1 {
		t.Fatalf("src 为空但 download_hash 非空时仍应联动删种，body=%s", string(body2))
	}

	// Case 3: 不建子目录布局（content_path == save_path）仅精确命中所属种子，绝不误删同目录下其他无关种子
	hFlatTarget := strings.Repeat("e", 40)
	hFlatOther := strings.Repeat("f", 40)
	flatTargetSrc := filepath.Join(dlRoot, "FlatTarget.S01E01.mkv")
	flatOtherFile := filepath.Join(dlRoot, "FlatOther.S01E01.mkv")
	if err := os.WriteFile(flatOtherFile, []byte("other-keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	stubDL.removed = nil
	stubDL.torrents = []downloader.TorrentItem{
		{Hash: hFlatTarget, Name: "FlatTarget", SavePath: dlRoot, ContentPath: dlRoot},
		{Hash: hFlatOther, Name: "FlatOther", SavePath: dlRoot, ContentPath: dlRoot},
	}
	stubDL.files[hFlatTarget] = []downloader.TorrentFile{{Name: "FlatTarget.S01E01.mkv"}}
	stubDL.files[hFlatOther] = []downloader.TorrentFile{{Name: "FlatOther.S01E01.mkv"}}
	r3, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date) VALUES (?, 'local', '', 'local', 'move', '电视剧', 'FlatTarget', 1583, ?, '2026-12-20 10:10:00')`,
		flatTargetSrc, true)
	if err != nil {
		t.Fatal(err)
	}
	id3, _ := r3.LastInsertId()
	_, body3 := doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id3, 10)+"&deletesrc=true", token, nil)
	if len(stubDL.removed) != 1 || stubDL.removed[0] != hFlatTarget {
		t.Fatalf("不建子目录布局仅应精确删除 hFlatTarget，实际 removed=%v body=%s", stubDL.removed, string(body3))
	}

	// Case 4: 下载根目录本地不可访问时 Fail-Closed 保留种子并写入明确 warnings
	hUnmapped := strings.Repeat("7", 40)
	unmappedRoot := filepath.Join(mediaTmp, "unmapped-remote-dir")
	stubDL.removed = nil
	stubDL.torrents = []downloader.TorrentItem{
		{
			Hash:        hUnmapped,
			Name:        "Unmapped.Season.Pack",
			SavePath:    unmappedRoot,
			ContentPath: filepath.Join(unmappedRoot, "Unmapped.Season.Pack"),
		},
	}
	stubDL.files[hUnmapped] = []downloader.TorrentFile{
		{Name: "Unmapped.Season.Pack/ep01.mkv"},
		{Name: "Unmapped.Season.Pack/ep02.mkv"},
	}
	r4, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, download_hash, status, date) VALUES (?, 'local', '', 'local', 'move', '电视剧', 'Unmapped', 1584, ?, ?, '2026-12-20 10:15:00')`,
		filepath.Join(unmappedRoot, "Unmapped.Season.Pack", "ep01.mkv"), hUnmapped, true)
	if err != nil {
		t.Fatal(err)
	}
	id4, _ := r4.LastInsertId()
	_, body4 := doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id4, 10)+"&deletesrc=true", token, nil)
	var out4 struct {
		Success bool `json:"success"`
		Data    struct {
			TorrentsDeleted int      `json:"torrents_deleted"`
			Warnings        []string `json:"warnings"`
		} `json:"data"`
	}
	_ = json.Unmarshal(body4, &out4)
	if !out4.Success || out4.Data.TorrentsDeleted != 0 || len(out4.Data.Warnings) == 0 {
		t.Fatalf("保存目录不可达应 Fail-Closed 保留种子并输出明确 warning，body=%s", string(body4))
	}

	// Case 5: 下载器 RemoveTorrents 真正执行失败时，必须阻断删除 DB 记录以便用户重试
	hFail := strings.Repeat("8", 40)
	stubDL.removed = nil
	stubDL.removeErr = errors.New("qbittorrent 500 internal error")
	stubDL.torrents = []downloader.TorrentItem{
		{
			Hash:        hFail,
			Name:        "FailDelete.S01E01.mkv",
			SavePath:    dlRoot,
			ContentPath: filepath.Join(dlRoot, "FailDelete.S01E01.mkv"),
		},
	}
	stubDL.files[hFail] = []downloader.TorrentFile{{Name: "FailDelete.S01E01.mkv"}}
	r5, err := database.Exec(ctx, `INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, download_hash, status, date) VALUES (?, 'local', '', 'local', 'move', '电视剧', 'FailDelete', 1585, ?, ?, '2026-12-20 10:20:00')`,
		filepath.Join(dlRoot, "FailDelete.S01E01.mkv"), hFail, true)
	if err != nil {
		t.Fatal(err)
	}
	id5, _ := r5.LastInsertId()
	_, body5 := doAuthedJSON(t, http.MethodDelete, ts.URL+"/api/v1/history/transfer?id="+strconv.FormatInt(id5, 10)+"&deletesrc=true", token, nil)
	var out5 struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body5, &out5)
	if out5.Success || !strings.Contains(out5.Message, "联动删除下载器") {
		t.Fatalf("删种失败时必须阻断删 DB 并返回失败错误，body=%s", string(body5))
	}
	var stillCount int
	if err := database.QueryRow(ctx, `SELECT COUNT(1) FROM transferhistory WHERE id = ?`, id5).Scan(&stillCount); err != nil || stillCount != 1 {
		t.Fatalf("删种失败后 DB 记录应保留以供重试，count=%d err=%v", stillCount, err)
	}
}

func TestIssue158ManualTransferLocalMoveCleansEmptySourceDir(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot",
		Host:                     "127.0.0.1",
		Port:                     3859,
		ConfigDir:                tmp,
		LogDir:                   filepath.Join(tmp, "logs"),
		DBType:                   "sqlite",
		DBSQLitePath:             filepath.Join(tmp, "issue158_manual.db"),
		DBWALEnable:              true,
		SecretKey:                "issue158_manual_sec_001",
		ResourceSecretKey:        "issue158_manual_res_001",
		APIToken:                 "issue158_manual_api_001",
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
	srcSubDir := filepath.Join(dlRoot, "Manual.Move.Movie.2025")
	if err := os.MkdirAll(srcSubDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(srcSubDir, "Manual.Move.Movie.2025.1080p.mkv")
	if err := os.WriteFile(srcFile, []byte("manual-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "MovieMove",
			"download_path":           dlRoot,
			"library_path":            libRoot,
			"library_storage":         "local",
			"transfer_type":           "move",
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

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
		TransferChain: tc,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := loginTestToken(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	resp, body := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", token, map[string]any{
		"path":           srcFile,
		"storage":        "local",
		"target_storage": "local",
		"target_path":    "Manual Move Movie (2025)/Manual Move Movie (2025).mkv",
		"dest_root":      libRoot,
		"transfer_type":  "move",
		"tmdbid":         15899,
		"type_name":      "电影",
		"media_type":     "电影",
		"background":     false,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manual transfer status=%d body=%s", resp.StatusCode, string(body))
	}
	if _, err := os.Stat(srcSubDir); !os.IsNotExist(err) {
		t.Fatalf("手动本地 move 后应回收已变空的原下载子目录 (%s): err=%v body=%s", srcSubDir, err, string(body))
	}
	if _, err := os.Stat(dlRoot); err != nil {
		t.Fatalf("下载根目录绝不可被删除: %v", err)
	}
}
