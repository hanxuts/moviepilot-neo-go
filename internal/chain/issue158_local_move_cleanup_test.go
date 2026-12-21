package chain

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

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

type issue158LocalMoveExec struct{}

func (issue158LocalMoveExec) TransferLocal(_ context.Context, srcPath, destPath string, mode TransferMode) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	if mode == TransferModeLocalMove {
		return os.Rename(srcPath, destPath)
	}
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	return os.WriteFile(destPath, data, 0o644)
}

func (e issue158LocalMoveExec) TransferLocalWithOutcome(ctx context.Context, srcPath, destPath string, mode TransferMode) (TransferMode, string, error) {
	return mode, "", e.TransferLocal(ctx, srcPath, destPath, mode)
}

func TestIssue158LocalMoveCleansUpEmptySourceDirsAndRespectsSourceRoot(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	dlRoot := filepath.Join(tmp, "downloads")
	libRoot := filepath.Join(tmp, "library")

	torDir := filepath.Join(dlRoot, "Demo.Show.S01E01")
	subDir := filepath.Join(torDir, "Subs")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcVideo := filepath.Join(torDir, "Demo.Show.S01E01.1080p.mkv")
	srcSub := filepath.Join(subDir, "Demo.Show.S01E01.1080p.zh.ass")
	if err := os.WriteFile(srcVideo, []byte("video"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcSub, []byte("sub"), 0o644); err != nil {
		t.Fatal(err)
	}

	rel, err := domain.NewMediaRelPath("Demo Show (2025)/Season 01/Demo Show - S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}

	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{LocalRoot: libRoot},
		LocalExec: issue158LocalMoveExec{},
	})

	out, err := tc.Execute(ctx, TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcVideo,
		DestStorage:  "local",
		DestRoot:     libRoot,
		MediaRelPath: rel,
		Mode:         TransferModeLocalMove,
		SourceRoot:   dlRoot,
		CompanionFiles: []CompanionFile{
			{SrcPath: srcSub, TargetName: "Demo Show - S01E01.zh.ass"},
		},
		Media: &domain.MediaInfo{
			Title:  "Demo Show",
			Year:   "2025",
			Type:   domain.MediaTypeTV,
			TMDBID: 15801,
		},
		Season:   1,
		Episodes: []int{1},
	})
	if err != nil || out == nil || !out.Status {
		t.Fatalf("local move failed: out=%+v err=%v", out, err)
	}
	if _, err := os.Stat(out.DestPath); err != nil {
		t.Fatalf("目标成品应存在: %v", err)
	}
	if _, err := os.Stat(subDir); !os.IsNotExist(err) {
		t.Fatalf("已变空的 Subs 子目录应已回收: %v", err)
	}
	if _, err := os.Stat(torDir); !os.IsNotExist(err) {
		t.Fatalf("已变空的种子子目录应已回收: %v", err)
	}
	if _, err := os.Stat(dlRoot); err != nil {
		t.Fatalf("SourceRoot 下载根目录绝不可被删除: %v", err)
	}
}

func TestIssue158IsIgnorableTorrentRemnantFile(t *testing.T) {
	ignorable := []string{
		"Show.S01E01.nfo",
		"README.txt",
		"poster.jpg",
		"cover.png",
		"checksum.sfv",
		"site.url",
		".DS_Store",
		"._Show.S01E01.mkv",
		"Sample/sample.mkv",
		"Show.S01E01.sample.mkv",
		"VIDEO_TS/VIDEO_TS.VOB",
	}
	for _, f := range ignorable {
		if !IsIgnorableTorrentRemnantFile(f) {
			t.Errorf("期望 %q 判定为可忽略无害杂项，实际返回 false", f)
		}
	}
	features := []string{
		"Show.S01E02.1080p.mkv",
		"Show.S01/Episode 03.mp4",
		"Disc1/BDMV/STREAM/00001.m2ts",
		"VIDEO_TS/VTS_01_1.VOB",
	}
	for _, f := range features {
		if IsIgnorableTorrentRemnantFile(f) {
			t.Errorf("期望正片/原盘文件 %q 不可忽略，实际返回 true", f)
		}
	}
}

func TestIssue158CancelDownloadResolvesBEP52HybridHash(t *testing.T) {
	ctx := context.Background()
	v1Hash := strings.Repeat("a", 40)
	v2Trunc := strings.Repeat("b", 40)
	v2Full := v2Trunc + strings.Repeat("c", 24)

	var (
		mu             sync.Mutex
		deletedHashes  []string
		listCalls      int
	)
	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			mu.Lock()
			listCalls++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			// 模拟 qB 5.2+ 按 v1 hash 过滤返回空数组，需回退全量列表匹配 InfoHashV1 -> 主索引 Hash(v2Trunc)
			if r.URL.Query().Get("hashes") != "" {
				_, _ = w.Write([]byte("[]"))
				return
			}
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"hash":        v2Trunc,
					"infohash_v1": v1Hash,
					"infohash_v2": v2Full,
					"name":        "Hybrid.Show.S01E01.mkv",
					"save_path":   "/downloads/tv",
				},
			})
		case "/api/v2/torrents/delete":
			_ = r.ParseForm()
			mu.Lock()
			deletedHashes = append(deletedHashes, r.FormValue("hashes"))
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer qbSrv.Close()

	cfg := downloader.InstanceConfig{
		Name: "qb-main", Type: downloader.TypeQBittorrent, Host: qbSrv.URL,
		Username: "admin", Password: "pwd", Default: true, Enabled: true,
	}
	cli, err := downloader.NewQBittorrentClient(cfg, qbSrv.Client())
	if err != nil {
		t.Fatal(err)
	}
	mgr := downloader.NewMultiManager(nil)
	mgr.RegisterDriver(cfg, cli)

	adapter := NewDownloaderDispatcherAdapter(mgr)
	if err := adapter.CancelDownload(ctx, "qb-main", v1Hash, true); err != nil {
		t.Fatalf("CancelDownload hybrid failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if listCalls < 2 {
		t.Fatalf("期望先过滤未命中后回退全量列表扫描，listCalls=%d", listCalls)
	}
	if len(deletedHashes) != 1 || deletedHashes[0] != v2Trunc {
		t.Fatalf("期望向 qB 传递真实主索引 hash=%s，实际=%v", v2Trunc, deletedHashes)
	}
}
