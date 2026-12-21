package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

func TestParityP1B_D102_ManualMoveUnconfiguredSourceDirSafety(t *testing.T) {
	// 1. 纯函数安全边界矩阵校验
	protected := []string{"/mnt/pool/library", "/mnt/pool/downloads", "/config"}
	cases := []struct {
		name       string
		src        string
		searchRoot string
		isBluray   bool
		want       string
	}{
		{"单层顶层目录拒绝", "/downloads/MovieA.mkv", "/downloads", false, ""},
		{"两层顶层共享目录拒绝", "/mnt/downloads/MovieA.mkv", "/mnt/downloads", false, ""},
		{"系统目录etc拒绝", "/etc/custom/sub/MovieA.mkv", "/etc/custom/sub", false, ""},
		{"受保护媒体库根拒绝", "/mnt/pool/library/MovieA.mkv", "/mnt/pool/library", false, ""},
		{"受保护根祖先拒绝", "/mnt/pool/MovieA.mkv", "/mnt/pool", false, ""},
		{"三层独立非配置目录允许单级回收", "/mnt/pool/inbox/MovieA/MovieA.mkv", "/mnt/pool/inbox/MovieA", false, "/mnt/pool/inbox"},
		{"选中两层共享目录展开子目录仅回收子目录", "/mnt/share/MovieA/MovieA.mkv", "/mnt/share", false, "/mnt/share"},
		{"BDMV直接选盘不删上层容器目录", "/mnt/pool/inbox/MovieBDMV", "/mnt/pool/inbox", true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := api.ResolveSafeFallbackManualSourceRoot(tc.src, tc.searchRoot, tc.isBluray, protected)
			if got != tc.want {
				t.Fatalf("ResolveSafeFallbackManualSourceRoot(%q, %q) = %q, want %q", tc.src, tc.searchRoot, got, tc.want)
			}
		})
	}

	// 2. 端到端手动 move 非配置目录：回收孤儿源目录且保留其父级池目录
	ctx := context.Background()
	tmp := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot",
		Host:                     "127.0.0.1",
		Port:                     3871,
		ConfigDir:                filepath.Join(tmp, "cfg"),
		LogDir:                   filepath.Join(tmp, "logs"),
		DBType:                   "sqlite",
		DBSQLitePath:             filepath.Join(tmp, "p1b_d102.db"),
		DBWALEnable:              true,
		SecretKey:                "p1b_d102_sec_001",
		ResourceSecretKey:        "p1b_d102_res_001",
		APIToken:                 "p1b_d102_tok_001",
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
	libRoot := filepath.Join(mediaTmp, "library")
	poolRoot := filepath.Join(mediaTmp, "unconfigured_pool")
	orphanDir := filepath.Join(poolRoot, "Manual.Orphan.2025")
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(orphanDir, "EmptySub"), 0o755); err != nil {
		t.Fatal(err)
	}
	srcVideo := filepath.Join(orphanDir, "Manual.Orphan.2025.mkv")
	if err := os.WriteFile(srcVideo, []byte("orphan-video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphanDir, "release.nfo"), []byte("nfo"), 0o644); err != nil {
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
		"path":           srcVideo,
		"storage":        "local",
		"target_storage": "local",
		"target_path":    "Manual Orphan (2025)/Manual Orphan (2025).mkv",
		"dest_root":      libRoot,
		"transfer_type":  "move",
		"tmdbid":         901001,
		"type_name":      "电影",
		"media_type":     "电影",
		"background":     false,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("manual move status=%d body=%s", resp.StatusCode, string(body))
	}
	if _, err := os.Stat(orphanDir); !os.IsNotExist(err) {
		t.Fatalf("非配置目录下的单级孤儿空壳目录应安全回收: err=%v", err)
	}
	if _, err := os.Stat(poolRoot); err != nil {
		t.Fatalf("上层共享池目录绝不可被越界删除: err=%v", err)
	}

	// 3. 真实生产场景回归：DB 中已配置常规 Directories 规则（download_path=/.../downloads, media_type=电影），
	//    但对非配置深度 >= 3 层目录（/.../staging_qa/batch1/MovieStage (2024)/MovieStage.2024.mkv 含 info.nfo）执行手动 move 时，
	//    按 media_type 兜底命中的常规规则绝不可旁路安全兜底清理，孤儿目录与 info.nfo 必须被回收，且上层 staging 根与已配置 downloads 根均完好。
	configuredDLRoot := filepath.Join(mediaTmp, "downloads")
	if err := os.MkdirAll(configuredDLRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	dlSentinel := filepath.Join(configuredDLRoot, "keep_me.txt")
	if err := os.WriteFile(dlSentinel, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "MoviesDefault",
			"media_type":              "电影",
			"download_path":           configuredDLRoot,
			"library_path":            libRoot,
			"library_storage":         "local",
			"transfer_type":           "move",
			"scraping":                false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	stagingBatchDir := filepath.Join(mediaTmp, "staging_qa", "batch1")
	stageMovieDir := filepath.Join(stagingBatchDir, "MovieStage (2024)")
	if err := os.MkdirAll(stageMovieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stageVideo := filepath.Join(stageMovieDir, "MovieStage.2024.mkv")
	stageNFO := filepath.Join(stageMovieDir, "info.nfo")
	if err := os.WriteFile(stageVideo, []byte("stage-movie-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stageNFO, []byte("stage-nfo"), 0o644); err != nil {
		t.Fatal(err)
	}

	respStage, bodyStage := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", token, map[string]any{
		"path":           stageVideo,
		"storage":        "local",
		"target_storage": "local",
		"target_path":    "MovieStage (2024)/MovieStage (2024).mkv",
		"dest_root":      libRoot,
		"transfer_type":  "move",
		"tmdbid":         901002,
		"type_name":      "电影",
		"media_type":     "电影",
		"background":     false,
	})
	if respStage.StatusCode != http.StatusOK {
		t.Fatalf("staged manual move status=%d body=%s", respStage.StatusCode, string(bodyStage))
	}
	if _, err := os.Stat(filepath.Join(libRoot, "MovieStage (2024)", "MovieStage (2024).mkv")); err != nil {
		t.Fatalf("目标媒体库主片应已落盘: err=%v", err)
	}
	if _, err := os.Stat(stageNFO); !os.IsNotExist(err) {
		t.Fatalf("非配置目录孤儿杂项 info.nfo 应已随目录一并回收: err=%v", err)
	}
	if _, err := os.Stat(stageMovieDir); !os.IsNotExist(err) {
		t.Fatalf("已配置常规 Directories 规则下，非配置目录 MovieStage (2024) 仍应安全回收: err=%v", err)
	}
	if _, err := os.Stat(stagingBatchDir); err != nil {
		t.Fatalf("上层 staging 根 batch1 绝不可被越界删除: err=%v", err)
	}
	if _, err := os.Stat(configuredDLRoot); err != nil {
		t.Fatalf("已配置受保护目录 downloads 绝不可被误删: err=%v", err)
	}
	if _, err := os.Stat(dlSentinel); err != nil {
		t.Fatalf("已配置受保护目录内文件绝不可被误删: err=%v", err)
	}
}

type p1bAPIStubDownloader struct {
	name     string
	torrents []downloader.TorrentItem
	files    map[string][]downloader.TorrentFile
	removed  []string
	tagged   map[string][]string
}

func (m *p1bAPIStubDownloader) Name() string                         { return m.name }
func (m *p1bAPIStubDownloader) Type() string                         { return downloader.TypeQBittorrent }
func (m *p1bAPIStubDownloader) Ping(context.Context) (string, error) { return "v5.3.0", nil }
func (m *p1bAPIStubDownloader) ListTorrents(context.Context, downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return append([]downloader.TorrentItem(nil), m.torrents...), nil
}
func (m *p1bAPIStubDownloader) AddTorrent(context.Context, downloader.AddOptions) (*downloader.AddResult, error) {
	return &downloader.AddResult{}, nil
}
func (m *p1bAPIStubDownloader) StartTorrents(context.Context, []string) error { return nil }
func (m *p1bAPIStubDownloader) StopTorrents(context.Context, []string) error  { return nil }
func (m *p1bAPIStubDownloader) RemoveTorrents(_ context.Context, hashes []string, _ bool) (*downloader.DeleteResult, error) {
	m.removed = append(m.removed, hashes...)
	return &downloader.DeleteResult{DeletedCount: len(hashes)}, nil
}
func (m *p1bAPIStubDownloader) SetTorrentTags(_ context.Context, hashes []string, tags []string, _ bool) error {
	if m.tagged == nil {
		m.tagged = make(map[string][]string)
	}
	for _, h := range hashes {
		m.tagged[h] = append(m.tagged[h], tags...)
	}
	return nil
}
func (m *p1bAPIStubDownloader) SetTorrentCategory(context.Context, []string, string) error { return nil }
func (m *p1bAPIStubDownloader) SetSpeedLimit(context.Context, downloader.SpeedLimit) error  { return nil }
func (m *p1bAPIStubDownloader) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (m *p1bAPIStubDownloader) GetTorrentFiles(_ context.Context, hash string) ([]downloader.TorrentFile, error) {
	return append([]downloader.TorrentFile(nil), m.files[hash]...), nil
}
func (m *p1bAPIStubDownloader) SetWantedFiles(context.Context, string, []int, []int) error { return nil }
func (m *p1bAPIStubDownloader) Reannounce(context.Context, []string) error                  { return nil }

func TestParityP1B_D105_ManualMoveWithDownloadHashCleanupTagAndLease(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot",
		Host:                     "127.0.0.1",
		Port:                     3872,
		ConfigDir:                filepath.Join(tmp, "cfg"),
		LogDir:                   filepath.Join(tmp, "logs"),
		DBType:                   "sqlite",
		DBSQLitePath:             filepath.Join(tmp, "p1b_d105.db"),
		DBWALEnable:              true,
		SecretKey:                "p1b_d105_sec_001",
		ResourceSecretKey:        "p1b_d105_res_001",
		APIToken:                 "p1b_d105_tok_001",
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
			"name":                    "P1BManualMoveRule",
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
	if err := database.SetConfig(ctx, "TransferExcludeWords", []string{"SpecialPromo"}); err != nil {
		t.Fatal(err)
	}

	stubDL := &p1bAPIStubDownloader{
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

	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{})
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
		DB:             database,
		Config:         cfgMgr,
		Auth:           authSvc,
		Logs:           logMgr,
		Downloader:     dlMgr,
		TransferChain:  tc,
		SubscribeChain: subChain,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	token := loginTestToken(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	// Case 1: 携带 download_hash 手动 move，种子仅剩屏蔽词特典与未勾选文件 -> 自动删种并释放订阅租约
	dir1 := filepath.Join(dlRoot, "HashDelete.S01")
	if err := os.MkdirAll(dir1, 0o755); err != nil {
		t.Fatal(err)
	}
	v1 := filepath.Join(dir1, "HashDelete.S01E01.mkv")
	_ = os.WriteFile(v1, []byte("ep1"), 0o644)
	_ = os.WriteFile(filepath.Join(dir1, "HashDelete.SpecialPromo.mkv"), []byte("promo"), 0o644)
	_ = os.WriteFile(filepath.Join(dir1, "HashDelete.S01E02.mkv"), []byte("unwanted-ep2"), 0o644)
	h1 := strings.Repeat("5", 40)
	stubDL.removed = nil
	stubDL.tagged = nil
	stubDL.torrents = []downloader.TorrentItem{
		{Hash: h1, Name: "HashDelete.S01", SavePath: dlRoot, ContentPath: dir1, IsCompleted: true},
	}
	stubDL.files[h1] = []downloader.TorrentFile{
		{Name: "HashDelete.S01/HashDelete.S01E01.mkv", Priority: 1, Wanted: true},
		{Name: "HashDelete.S01/HashDelete.SpecialPromo.mkv", Priority: 1, Wanted: true},
		{Name: "HashDelete.S01/HashDelete.S01E02.mkv", Priority: 0, Wanted: false},
	}
	hasLeaseForHash := func(h string) bool {
		want := downloader.NormalizeHash(h)
		for _, l := range subChain.ActiveLeasesSnapshot() {
			if downloader.NormalizeHash(l.DownloadHash) == want {
				return true
			}
		}
		return false
	}

	leaseKey1 := chain.EpisodeLeaseKey{SubscribeID: 101, Season: 1, Episode: 1}
	subChain.SeedInFlightLease(chain.InFlightEpisodeLease{
		Key:          leaseKey1,
		DownloadHash: h1,
		CreatedAt:    time.Now(),
		ExpiresAt:    time.Now().Add(time.Hour),
	})

	resp1, body1 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", token, map[string]any{
		"path":           v1,
		"storage":        "local",
		"target_storage": "local",
		"target_path":    "HashDelete (2025)/Season 01/HashDelete - S01E01.mkv",
		"dest_root":      libRoot,
		"transfer_type":  "move",
		"download_hash":  h1,
		"tmdbid":         902001,
		"type_name":      "电视剧",
		"media_type":     "电视剧",
		"season":         1,
		"episodes":       []int{1},
		"background":     false,
	})
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("case1 status=%d body=%s", resp1.StatusCode, string(body1))
	}
	if len(stubDL.removed) != 1 || stubDL.removed[0] != h1 {
		t.Fatalf("携带 download_hash 手动 move 后应豁免屏蔽词与未勾选文件并自动删种，removed=%v", stubDL.removed)
	}
	if hasLeaseForHash(h1) {
		t.Fatalf("手动 move 删种后应释放订阅租约")
	}

	// Case 2: 携带 download_hash 手动 move 命中同路径跨站保种 -> 严禁删种，且自动贴「已整理」标签并释放订阅租约
	dir2 := filepath.Join(dlRoot, "HashCross.2025")
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatal(err)
	}
	v2 := filepath.Join(dir2, "HashCross.2025.mkv")
	_ = os.WriteFile(v2, []byte("movie"), 0o644)
	h2 := strings.Repeat("6", 40)
	h2Peer := strings.Repeat("7", 40)
	stubDL.removed = nil
	stubDL.tagged = nil
	stubDL.torrents = []downloader.TorrentItem{
		{Hash: h2, Name: "HashCross.2025", SavePath: dlRoot, ContentPath: dir2, IsCompleted: true},
		{Hash: h2Peer, Name: "HashCross.2025.Peer", SavePath: dlRoot, ContentPath: dir2, IsCompleted: true},
	}
	stubDL.files[h2] = []downloader.TorrentFile{{Name: "HashCross.2025/HashCross.2025.mkv", Priority: 1, Wanted: true}}
	stubDL.files[h2Peer] = []downloader.TorrentFile{{Name: "HashCross.2025/HashCross.2025.mkv", Priority: 1, Wanted: true}}
	leaseKey2 := chain.EpisodeLeaseKey{SubscribeID: 102, Season: 0, Episode: 0}
	subChain.SeedInFlightLease(chain.InFlightEpisodeLease{
		Key:          leaseKey2,
		DownloadHash: h2,
		CreatedAt:    time.Now(),
		ExpiresAt:    time.Now().Add(time.Hour),
	})

	resp2, body2 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", token, map[string]any{
		"path":           v2,
		"storage":        "local",
		"target_storage": "local",
		"target_path":    "HashCross (2025)/HashCross (2025).mkv",
		"dest_root":      libRoot,
		"transfer_type":  "move",
		"download_hash":  h2,
		"tmdbid":         902002,
		"type_name":      "电影",
		"media_type":     "电影",
		"background":     false,
	})
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("case2 status=%d body=%s", resp2.StatusCode, string(body2))
	}
	if len(stubDL.removed) != 0 {
		t.Fatalf("跨站保种存在时手动 move 绝不可删种，removed=%v", stubDL.removed)
	}
	if len(stubDL.tagged[h2]) == 0 || stubDL.tagged[h2][0] != downloader.TransferredTag {
		t.Fatalf("跨站保种跳过删种后应自动贴「已整理」标签，tagged=%v", stubDL.tagged)
	}
	if hasLeaseForHash(h2) {
		t.Fatalf("跨站保种贴标收尾后应释放订阅租约")
	}

	// Case 3: 种子仍残留未移走的有效已勾选正片（第 2 集）-> 绝不删种、绝不提前贴标、绝不提前放租约
	dir3 := filepath.Join(dlRoot, "HashPartial.S01")
	if err := os.MkdirAll(dir3, 0o755); err != nil {
		t.Fatal(err)
	}
	v3e1 := filepath.Join(dir3, "HashPartial.S01E01.mkv")
	v3e2 := filepath.Join(dir3, "HashPartial.S01E02.mkv")
	_ = os.WriteFile(v3e1, []byte("e1"), 0o644)
	_ = os.WriteFile(v3e2, []byte("e2"), 0o644)
	h3 := strings.Repeat("8", 40)
	stubDL.removed = nil
	stubDL.tagged = nil
	stubDL.torrents = []downloader.TorrentItem{
		{Hash: h3, Name: "HashPartial.S01", SavePath: dlRoot, ContentPath: dir3, IsCompleted: true},
	}
	stubDL.files[h3] = []downloader.TorrentFile{
		{Name: "HashPartial.S01/HashPartial.S01E01.mkv", Priority: 1, Wanted: true},
		{Name: "HashPartial.S01/HashPartial.S01E02.mkv", Priority: 1, Wanted: true},
	}
	leaseKey3 := chain.EpisodeLeaseKey{SubscribeID: 103, Season: 1, Episode: 2}
	subChain.SeedInFlightLease(chain.InFlightEpisodeLease{
		Key:          leaseKey3,
		DownloadHash: h3,
		CreatedAt:    time.Now(),
		ExpiresAt:    time.Now().Add(time.Hour),
	})

	resp3, body3 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", token, map[string]any{
		"path":           v3e1,
		"storage":        "local",
		"target_storage": "local",
		"target_path":    "HashPartial (2025)/Season 01/HashPartial - S01E01.mkv",
		"dest_root":      libRoot,
		"transfer_type":  "move",
		"download_hash":  h3,
		"tmdbid":         902003,
		"type_name":      "电视剧",
		"media_type":     "电视剧",
		"season":         1,
		"episodes":       []int{1},
		"background":     false,
	})
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("case3 status=%d body=%s", resp3.StatusCode, string(body3))
	}
	if len(stubDL.removed) != 0 {
		t.Fatalf("仍有有效未移走正片时绝不可删种，removed=%v", stubDL.removed)
	}
	if len(stubDL.tagged[h3]) != 0 {
		t.Fatalf("仍有有效未移走正片时绝不可提前贴「已整理」标签，tagged=%v", stubDL.tagged)
	}
	if !hasLeaseForHash(h3) {
		t.Fatalf("仍有有效未移走正片时绝不可提前释放第 2 集订阅租约")
	}
}
