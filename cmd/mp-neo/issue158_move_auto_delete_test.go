package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
)

type issue158MockDownloader struct {
	mu           sync.Mutex
	name         string
	torrents     []downloader.TorrentItem
	files        map[string][]downloader.TorrentFile
	removed      []string
	tagged       map[string][]string
	removeErr    error
	listErr      error
	rejectV1Hash bool // 模拟 qB 5.2+ 按 v1 hash 过滤返回空数组，必须全量回退 MatchTorrentByHash
}

func (d *issue158MockDownloader) Name() string { return d.name }
func (d *issue158MockDownloader) Type() string { return downloader.TypeQBittorrent }
func (d *issue158MockDownloader) Ping(context.Context) (string, error) {
	return "v5.3.0", nil
}
func (d *issue158MockDownloader) ListTorrents(_ context.Context, filter downloader.ListFilter) ([]downloader.TorrentItem, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.listErr != nil {
		return nil, d.listErr
	}
	if len(filter.Hashes) > 0 {
		var out []downloader.TorrentItem
		for _, t := range d.torrents {
			for _, want := range filter.Hashes {
				if d.rejectV1Hash {
					if strings.EqualFold(t.Hash, want) {
						out = append(out, t)
					}
				} else if _, ok := downloader.MatchTorrentByHash(t, want); ok {
					out = append(out, t)
				}
			}
		}
		return out, nil
	}
	out := make([]downloader.TorrentItem, len(d.torrents))
	copy(out, d.torrents)
	return out, nil
}
func (d *issue158MockDownloader) AddTorrent(context.Context, downloader.AddOptions) (*downloader.AddResult, error) {
	return &downloader.AddResult{}, nil
}
func (d *issue158MockDownloader) StartTorrents(context.Context, []string) error { return nil }
func (d *issue158MockDownloader) StopTorrents(context.Context, []string) error  { return nil }
func (d *issue158MockDownloader) RemoveTorrents(_ context.Context, hashes []string, _ bool) (*downloader.DeleteResult, error) {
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
func (d *issue158MockDownloader) SetTorrentTags(_ context.Context, hashes []string, tags []string, _ bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.tagged == nil {
		d.tagged = make(map[string][]string)
	}
	for _, h := range hashes {
		d.tagged[h] = append(d.tagged[h], tags...)
	}
	return nil
}
func (d *issue158MockDownloader) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *issue158MockDownloader) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *issue158MockDownloader) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *issue158MockDownloader) GetTorrentFiles(_ context.Context, hash string) ([]downloader.TorrentFile, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]downloader.TorrentFile(nil), d.files[hash]...), nil
}
func (d *issue158MockDownloader) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *issue158MockDownloader) Reannounce(context.Context, []string) error { return nil }

func TestIssue158TryAutoDeleteMovedTorrentMatrix(t *testing.T) {
	ctx := context.Background()

	t.Run("单集move且残留nfo杂项自动删种并回收空目录", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		libRoot := filepath.Join(tmp, "library")
		torDir := filepath.Join(dlRoot, "Demo.Show.S01E01")
		if err := os.MkdirAll(torDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(libRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		// 模拟 move 后主视频已移走，但目录中残留 .nfo 与 Sample 噪音视频
		if err := os.WriteFile(filepath.Join(torDir, "Demo.Show.S01E01.nfo"), []byte("nfo"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(torDir, "Demo.Show.S01E01.sample.mkv"), []byte("sample"), 0o644); err != nil {
			t.Fatal(err)
		}
		destFile := filepath.Join(libRoot, "Demo Show - S01E01.mkv")
		if err := os.WriteFile(destFile, []byte("moved-video"), 0o644); err != nil {
			t.Fatal(err)
		}

		h := strings.Repeat("1", 40)
		tor := downloader.TorrentItem{
			Hash:        h,
			Name:        "Demo.Show.S01E01",
			SavePath:    dlRoot,
			ContentPath: torDir,
			IsCompleted: true,
		}
		drv := &issue158MockDownloader{
			name:     "qb-main",
			torrents: []downloader.TorrentItem{tor},
			files: map[string][]downloader.TorrentFile{
				h: {
					{Name: "Demo.Show.S01E01/Demo.Show.S01E01.mkv", Wanted: true},
					{Name: "Demo.Show.S01E01/Demo.Show.S01E01.nfo", Wanted: true},
					{Name: "Demo.Show.S01E01/Demo.Show.S01E01.sample.mkv", Wanted: true},
				},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Enabled: true}, drv)

		deleted := tryAutoDeleteMovedTorrent(ctx, transferJobDeps{Downloader: mgr}, autoDeleteMovedTorrentInput{
			DownloaderName: "qb-main",
			TorHash:        h,
			Torrent:        tor,
			LocalTarget:    torDir,
			LocalRoot:      libRoot,
			BoundType:      domain.MediaTypeTV,
			DestLocalPaths: []string{destFile},
			SourceRoots:    []string{dlRoot},
		})
		if !deleted {
			t.Fatalf("期望残留无害杂项(.nfo/sample)时仍自动删种")
		}
		if len(drv.removed) != 1 || drv.removed[0] != h {
			t.Fatalf("期望删除 hash=%s，实际=%v", h, drv.removed)
		}
		if _, err := os.Stat(dlRoot); err != nil {
			t.Fatalf("SourceRoot 下载根目录不得被删: %v", err)
		}
	})

	t.Run("多集种子仍有未移走正片时跳过自动删种", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		libRoot := filepath.Join(tmp, "library")
		torDir := filepath.Join(dlRoot, "Demo.Show.S01")
		if err := os.MkdirAll(torDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(libRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		// E01 已移走，E02 仍在磁盘上
		if err := os.WriteFile(filepath.Join(torDir, "Demo.Show.S01E02.mkv"), []byte("ep2"), 0o644); err != nil {
			t.Fatal(err)
		}
		destFile := filepath.Join(libRoot, "Demo Show - S01E01.mkv")
		if err := os.WriteFile(destFile, []byte("moved-ep1"), 0o644); err != nil {
			t.Fatal(err)
		}

		h := strings.Repeat("2", 40)
		tor := downloader.TorrentItem{Hash: h, Name: "Demo.Show.S01", SavePath: dlRoot, ContentPath: torDir, IsCompleted: true}
		drv := &issue158MockDownloader{
			name:     "qb-main",
			torrents: []downloader.TorrentItem{tor},
			files: map[string][]downloader.TorrentFile{
				h: {
					{Name: "Demo.Show.S01/Demo.Show.S01E01.mkv", Wanted: true},
					{Name: "Demo.Show.S01/Demo.Show.S01E02.mkv", Wanted: true},
				},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Enabled: true}, drv)

		deleted := tryAutoDeleteMovedTorrent(ctx, transferJobDeps{Downloader: mgr}, autoDeleteMovedTorrentInput{
			DownloaderName: "qb-main",
			TorHash:        h,
			Torrent:        tor,
			LocalTarget:    torDir,
			LocalRoot:      libRoot,
			BoundType:      domain.MediaTypeTV,
			DestLocalPaths: []string{destFile},
			SourceRoots:    []string{dlRoot},
		})
		if deleted {
			t.Fatalf("多集种子尚有 E02 未移走，绝不可自动删种")
		}
		if len(drv.removed) != 0 {
			t.Fatalf("不应调用 RemoveTorrents，实际=%v", drv.removed)
		}
	})

	t.Run("存在同路径辅种时安全跳过自动删种", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		libRoot := filepath.Join(tmp, "library")
		torDir := filepath.Join(dlRoot, "CrossSeed.Show.S01E01")
		if err := os.MkdirAll(torDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(libRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		destFile := filepath.Join(libRoot, "CrossSeed Show - S01E01.mkv")
		if err := os.WriteFile(destFile, []byte("moved"), 0o644); err != nil {
			t.Fatal(err)
		}

		hMain := strings.Repeat("3", 40)
		hPeer := strings.Repeat("4", 40)
		torMain := downloader.TorrentItem{Hash: hMain, Name: "CrossSeed.Show.S01E01", SavePath: dlRoot, ContentPath: torDir, IsCompleted: true}
		torPeer := downloader.TorrentItem{Hash: hPeer, Name: "CrossSeed.Show.S01E01-Peer", SavePath: dlRoot, ContentPath: torDir, IsCompleted: true}

		drv1 := &issue158MockDownloader{
			name:     "qb-main",
			torrents: []downloader.TorrentItem{torMain},
			files: map[string][]downloader.TorrentFile{
				hMain: {{Name: "CrossSeed.Show.S01E01/ep01.mkv", Wanted: true}},
			},
		}
		drv2 := &issue158MockDownloader{
			name:     "qb-seed",
			torrents: []downloader.TorrentItem{torPeer},
			files: map[string][]downloader.TorrentFile{
				hPeer: {{Name: "CrossSeed.Show.S01E01/ep01.mkv", Wanted: true}},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Enabled: true}, drv1)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-seed", Type: downloader.TypeQBittorrent, Enabled: true}, drv2)

		deleted := tryAutoDeleteMovedTorrent(ctx, transferJobDeps{Downloader: mgr}, autoDeleteMovedTorrentInput{
			DownloaderName: "qb-main",
			TorHash:        hMain,
			Torrent:        torMain,
			LocalTarget:    torDir,
			LocalRoot:      libRoot,
			BoundType:      domain.MediaTypeTV,
			DestLocalPaths: []string{destFile},
			SourceRoots:    []string{dlRoot},
		})
		if deleted {
			t.Fatalf("跨下载器存在同路径辅种，必须安全跳过自动删种")
		}
		if len(drv1.removed) != 0 {
			t.Fatalf("同路径辅种存在时绝不可删种，实际=%v", drv1.removed)
		}
	})

	t.Run("本地保存目录不可访问时Fail-Closed跳过删种", func(t *testing.T) {
		tmp := t.TempDir()
		libRoot := filepath.Join(tmp, "library")
		if err := os.MkdirAll(libRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		destFile := filepath.Join(libRoot, "Remote Show - S01E01.mkv")
		if err := os.WriteFile(destFile, []byte("moved"), 0o644); err != nil {
			t.Fatal(err)
		}

		unmappedSave := filepath.Join(tmp, "non-existent-remote-mount")
		h := strings.Repeat("5", 40)
		tor := downloader.TorrentItem{
			Hash:        h,
			Name:        "Remote.Show.S01",
			SavePath:    unmappedSave,
			ContentPath: filepath.Join(unmappedSave, "Remote.Show.S01"),
			IsCompleted: true,
		}
		drv := &issue158MockDownloader{
			name:     "qb-remote",
			torrents: []downloader.TorrentItem{tor},
			files: map[string][]downloader.TorrentFile{
				h: {
					{Name: "Remote.Show.S01/ep01.mkv", Wanted: true},
					{Name: "Remote.Show.S01/ep02.mkv", Wanted: true},
				},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-remote", Type: downloader.TypeQBittorrent, Enabled: true}, drv)

		deleted := tryAutoDeleteMovedTorrent(ctx, transferJobDeps{Downloader: mgr}, autoDeleteMovedTorrentInput{
			DownloaderName: "qb-remote",
			TorHash:        h,
			Torrent:        tor,
			LocalTarget:    filepath.Join(unmappedSave, "Remote.Show.S01"),
			LocalRoot:      libRoot,
			BoundType:      domain.MediaTypeTV,
			DestLocalPaths: []string{destFile},
			SourceRoots:    []string{unmappedSave},
		})
		if deleted || len(drv.removed) != 0 {
			t.Fatalf("保存目录在本地不可访问时必须 Fail-Closed 跳过删种")
		}
	})

	t.Run("BEP-52_Hybrid_v1触发匹配v2主索引并删除原种子", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		libRoot := filepath.Join(tmp, "library")
		if err := os.MkdirAll(dlRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(libRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		destFile := filepath.Join(libRoot, "Hybrid Show - S01E01.mkv")
		if err := os.WriteFile(destFile, []byte("moved"), 0o644); err != nil {
			t.Fatal(err)
		}

		v1Hash := strings.Repeat("a", 40)
		v2Trunc := strings.Repeat("b", 40)
		v2Full := v2Trunc + strings.Repeat("c", 24)
		tor := downloader.TorrentItem{
			Hash:        v2Trunc,
			InfoHashV1:  v1Hash,
			InfoHashV2:  v2Full,
			Name:        "Hybrid.Show.S01E01.mkv",
			SavePath:    dlRoot,
			ContentPath: filepath.Join(dlRoot, "Hybrid.Show.S01E01.mkv"),
			IsCompleted: true,
		}
		drv := &issue158MockDownloader{
			name:         "qb-hybrid",
			rejectV1Hash: true,
			torrents:     []downloader.TorrentItem{tor},
			files: map[string][]downloader.TorrentFile{
				v2Trunc: {{Name: "Hybrid.Show.S01E01.mkv", Wanted: true}},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-hybrid", Type: downloader.TypeQBittorrent, Enabled: true}, drv)

		deleted := tryAutoDeleteMovedTorrent(ctx, transferJobDeps{Downloader: mgr}, autoDeleteMovedTorrentInput{
			DownloaderName: "qb-hybrid",
			TorHash:        v1Hash, // 传入 v1 hash，应自动解析为 v2Trunc 主索引
			Torrent:        tor,
			LocalTarget:    filepath.Join(dlRoot, "Hybrid.Show.S01E01.mkv"),
			LocalRoot:      libRoot,
			BoundType:      domain.MediaTypeTV,
			DestLocalPaths: []string{destFile},
			SourceRoots:    []string{dlRoot},
		})
		if !deleted {
			t.Fatalf("BEP-52 Hybrid 种子应自动解析真实主索引并完成删种")
		}
		if len(drv.removed) != 1 || drv.removed[0] != v2Trunc {
			t.Fatalf("期望删除真实主索引 %s，实际=%v", v2Trunc, drv.removed)
		}
	})
}

func TestIssue158TransferScraperEndToEndWithMissingOnly(t *testing.T) {
	ctx := context.Background()
	fakeJPG := []byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/3/tv/158009/season/1":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"season_number": 1,
				"name":          "第一季",
				"poster_path":   "/s1.jpg",
				"episodes": []map[string]any{
					{
						"season_number":  1,
						"episode_number": 5,
						"name":           "破晓之火",
						"overview":       "单集剧情测试",
						"air_date":       "2026-12-18",
						"still_path":     "/e05-still.jpg",
						"vote_average":   8.8,
					},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/img/"):
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(fakeJPG)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmp := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmp, "scrape_e2e.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	dlRoot := filepath.Join(tmp, "downloads")
	libRoot := filepath.Join(tmp, "library")
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":          "TVMoveScrape",
			"download_path": dlRoot,
			"library_path":  libRoot,
			"transfer_type": "move",
			"scraping":      true,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "ScrapingSwitchs", map[string]any{
		"tv_nfo":        "missingOnly",
		"tv_poster":     "missingOnly",
		"episode_nfo":   "missingOnly",
		"episode_thumb": "missingOnly",
	}); err != nil {
		t.Fatal(err)
	}

	// 验证目录规则正确读取 scraping=true
	srcDir := filepath.Join(dlRoot, "Flame.S01E05")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(srcDir, "Flame.S01E05.1080p.mkv")
	if err := os.WriteFile(srcFile, []byte("video-e05"), 0o644); err != nil {
		t.Fatal(err)
	}

	pol := resolveDirectoryRuleForMediaSource(ctx, database, srcFile, domain.MediaTypeTV, "", libRoot)
	if !pol.Scraping || pol.Mode != chain.TransferModeLocalMove {
		t.Fatalf("期望目录策略解析出 Scraping=true, Mode=move，实际=%+v", pol)
	}

	// 预先在剧集目录放好旧 tvshow.nfo 与旧 poster.jpg
	showDir := filepath.Join(libRoot, "Flame (2025)")
	if err := os.MkdirAll(showDir, 0o755); err != nil {
		t.Fatal(err)
	}
	oldShowNFO := filepath.Join(showDir, "tvshow.nfo")
	if err := os.WriteFile(oldShowNFO, []byte("<tvshow><title>旧剧集信息</title></tvshow>"), 0o644); err != nil {
		t.Fatal(err)
	}

	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		APIKeyOrToken: "demo-token",
		BaseURL:       srv.URL + "/3",
		ImageBaseURL:  srv.URL + "/img",
		HTTPClient:    srv.Client(),
	})
	localScraper := metadata.NewLocalScraper(metadata.LocalScraperDeps{
		TMDB:       tmdbCli,
		HTTPClient: srv.Client(),
	})
	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:    domain.PathProjector{LocalRoot: libRoot},
		LocalExec:    &localTransferExecutor{},
		HistoryStore: chain.NewDBTransferHistoryStore(database),
		Scraper: &transferScraperAdapter{
			scraper:  localScraper,
			database: database,
		},
	})

	rel, err := domain.NewMediaRelPath("Flame (2025)/Season 01/Flame - S01E05.mkv")
	if err != nil {
		t.Fatal(err)
	}
	out, err := tc.Execute(ctx, chain.TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "local",
		DestRoot:     libRoot,
		MediaRelPath: rel,
		Mode:         pol.Mode,
		SourceRoot:   pol.SourceRoot,
		Scraping:     pol.Scraping,
		Media: &domain.MediaInfo{
			Title:  "Flame",
			Year:   "2025",
			Type:   domain.MediaTypeTV,
			TMDBID: 158009,
		},
		Season:   1,
		Episodes: []int{5},
	})
	if err != nil || out == nil || !out.Status {
		t.Fatalf("TransferChain move + scrape failed: out=%+v err=%v", out, err)
	}

	// 验证空源目录已被回收，且新入库单集已生成 .nfo 和 -thumb.jpg，旧 tvshow.nfo 未被覆写
	if _, err := os.Stat(srcDir); !os.IsNotExist(err) {
		t.Fatalf("本地 move 空源目录应被回收: %v", err)
	}
	epNFO := filepath.Join(showDir, "Season 01", "Flame - S01E05.nfo")
	epThumb := filepath.Join(showDir, "Season 01", "Flame - S01E05-thumb.jpg")
	if raw, err := os.ReadFile(epNFO); err != nil || !strings.Contains(string(raw), "<title>破晓之火</title>") {
		t.Fatalf("整理后应生成单集 NFO: err=%v content=%s", err, string(raw))
	}
	if raw, err := os.ReadFile(epThumb); err != nil || string(raw) != string(fakeJPG) {
		t.Fatalf("整理后应生成单集封面: err=%v len=%d", err, len(raw))
	}
	if raw, _ := os.ReadFile(oldShowNFO); string(raw) != "<tvshow><title>旧剧集信息</title></tvshow>" {
		t.Fatalf("旧 tvshow.nfo 不应被覆写，实际=%s", string(raw))
	}
}
