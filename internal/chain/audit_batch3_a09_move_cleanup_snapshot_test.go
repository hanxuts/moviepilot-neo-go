package chain

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

type batch3CountingDownloader struct {
	mu            sync.Mutex
	torrents      map[string]downloader.TorrentItem
	files         map[string][]downloader.TorrentFile
	listCalls     atomic.Int32
	removedHashes []string
	taggedHashes  map[string][]string
}

func (d *batch3CountingDownloader) Name() string                         { return "counting-dl" }
func (d *batch3CountingDownloader) Type() string                         { return downloader.TypeQBittorrent }
func (d *batch3CountingDownloader) Ping(context.Context) (string, error) { return "v5.3.0", nil }
func (d *batch3CountingDownloader) ListTorrents(_ context.Context, filter downloader.ListFilter) ([]downloader.TorrentItem, error) {
	d.listCalls.Add(1)
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(filter.Hashes) > 0 {
		out := make([]downloader.TorrentItem, 0, len(filter.Hashes))
		for _, h := range filter.Hashes {
			if it, ok := d.torrents[h]; ok {
				out = append(out, it)
			}
		}
		return out, nil
	}
	out := make([]downloader.TorrentItem, 0, len(d.torrents))
	for _, it := range d.torrents {
		out = append(out, it)
	}
	return out, nil
}
func (d *batch3CountingDownloader) AddTorrent(context.Context, downloader.AddOptions) (*downloader.AddResult, error) {
	return &downloader.AddResult{}, nil
}
func (d *batch3CountingDownloader) StartTorrents(context.Context, []string) error { return nil }
func (d *batch3CountingDownloader) StopTorrents(context.Context, []string) error  { return nil }
func (d *batch3CountingDownloader) RemoveTorrents(_ context.Context, hashes []string, _ bool) (*downloader.DeleteResult, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, h := range hashes {
		delete(d.torrents, h)
		d.removedHashes = append(d.removedHashes, h)
	}
	return &downloader.DeleteResult{DeletedCount: len(hashes)}, nil
}
func (d *batch3CountingDownloader) SetTorrentTags(_ context.Context, hashes []string, tags []string, _ bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.taggedHashes == nil {
		d.taggedHashes = make(map[string][]string)
	}
	for _, h := range hashes {
		d.taggedHashes[h] = append(d.taggedHashes[h], tags...)
	}
	return nil
}
func (d *batch3CountingDownloader) SetTorrentCategory(context.Context, []string, string) error {
	return nil
}
func (d *batch3CountingDownloader) SetSpeedLimit(context.Context, downloader.SpeedLimit) error {
	return nil
}
func (d *batch3CountingDownloader) GetTransferStats(context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *batch3CountingDownloader) GetTorrentFiles(_ context.Context, hash string) ([]downloader.TorrentFile, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]downloader.TorrentFile(nil), d.files[hash]...), nil
}
func (d *batch3CountingDownloader) SetWantedFiles(context.Context, string, []int, []int) error {
	return nil
}
func (d *batch3CountingDownloader) Reannounce(context.Context, []string) error { return nil }

func TestAuditBatch3_A09_BatchAutoDeleteReusesListTorrentsSnapshot(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	dlRoot := filepath.Join(base, "downloads")
	libRoot := filepath.Join(base, "library")
	if err := os.MkdirAll(dlRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	dl1 := &batch3CountingDownloader{
		torrents: make(map[string]downloader.TorrentItem),
		files:    make(map[string][]downloader.TorrentFile),
	}
	dl2 := &batch3CountingDownloader{
		torrents: make(map[string]downloader.TorrentItem),
		files:    make(map[string][]downloader.TorrentFile),
	}

	const soloCount = 18
	candidates := make([]MovedSrcCandidate, 0, soloCount+1)
	jobDirs := make([]string, 0, soloCount)

	// 18 个独立已完成且正片已移走、仅剩无害 nfo 的种子（应全部安全删种并回收空目录）
	for i := 0; i < soloCount; i++ {
		hash := fmt.Sprintf("%040x", i+1)
		jobName := fmt.Sprintf("Movie.Batch.%02d.2024", i+1)
		jobDir := filepath.Join(dlRoot, jobName)
		if err := os.MkdirAll(jobDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(jobDir, "info.nfo"), []byte("nfo"), 0o644); err != nil {
			t.Fatal(err)
		}
		destFile := filepath.Join(libRoot, fmt.Sprintf("Movie.Batch.%02d.mkv", i+1))
		if err := os.WriteFile(destFile, []byte("moved-dest"), 0o644); err != nil {
			t.Fatal(err)
		}
		srcFile := filepath.Join(jobDir, fmt.Sprintf("Movie.Batch.%02d.mkv", i+1))

		dl1.torrents[hash] = downloader.TorrentItem{
			Hash:        hash,
			Name:        jobName,
			SavePath:    dlRoot,
			ContentPath: jobDir,
			IsCompleted: true,
		}
		dl1.files[hash] = []downloader.TorrentFile{
			{Name: filepath.Join(jobName, fmt.Sprintf("Movie.Batch.%02d.mkv", i+1)), Wanted: true, Priority: 1},
			{Name: filepath.Join(jobName, "info.nfo"), Wanted: true, Priority: 1},
		}
		jobDirs = append(jobDirs, jobDir)
		candidates = append(candidates, MovedSrcCandidate{
			SrcPath:       srcFile,
			DestLocalPath: destFile,
			SourceRoot:    dlRoot,
		})
	}

	// 1 对跨下载器同路径辅种（dl1 与 dl2 共享同一 jobDir）：必须拦截删种并补贴「已整理」标签
	crossDir := filepath.Join(dlRoot, "CrossSeed.Show.2024")
	if err := os.MkdirAll(crossDir, 0o755); err != nil {
		t.Fatal(err)
	}
	crossDest := filepath.Join(libRoot, "CrossSeed.Show.mkv")
	if err := os.WriteFile(crossDest, []byte("moved-cross"), 0o644); err != nil {
		t.Fatal(err)
	}
	crossHash1 := fmt.Sprintf("%040x", 901)
	crossHash2 := fmt.Sprintf("%040x", 902)
	dl1.torrents[crossHash1] = downloader.TorrentItem{
		Hash:        crossHash1,
		Name:        "CrossSeed.Show.2024",
		SavePath:    dlRoot,
		ContentPath: crossDir,
		IsCompleted: true,
	}
	dl1.files[crossHash1] = []downloader.TorrentFile{
		{Name: filepath.Join("CrossSeed.Show.2024", "CrossSeed.Show.mkv"), Wanted: true, Priority: 1},
	}
	dl2.torrents[crossHash2] = downloader.TorrentItem{
		Hash:        crossHash2,
		Name:        "CrossSeed.Show.2024",
		SavePath:    dlRoot,
		ContentPath: crossDir,
		IsCompleted: true,
	}
	dl2.files[crossHash2] = []downloader.TorrentFile{
		{Name: filepath.Join("CrossSeed.Show.2024", "CrossSeed.Show.mkv"), Wanted: true, Priority: 1},
	}
	candidates = append(candidates, MovedSrcCandidate{
		SrcPath:       filepath.Join(crossDir, "CrossSeed.Show.mkv"),
		DestLocalPath: crossDest,
		SourceRoot:    dlRoot,
	})

	mgr := downloader.NewMultiManager(nil)
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-1", Type: downloader.TypeQBittorrent, Enabled: true, DownloadRoot: dlRoot}, dl1)
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-2", Type: downloader.TypeQBittorrent, Enabled: true, DownloadRoot: dlRoot}, dl2)

	deleted := AutoDeleteMovedTorrentsBySrcPaths(ctx, MoveCleanupDeps{Downloader: mgr}, candidates, libRoot, true)
	if deleted != soloCount {
		t.Fatalf("期望安全删除 %d 个非辅种任务并保留跨下载器辅种，实际 deleted=%d", soloCount, deleted)
	}

	// 核心性能断言：2 个下载器 × 19 个候选，全量 ListTorrents RPC 必须恒为 O(M)（每个下载器精确 1 次），而非 O(N×M)！
	if c1 := dl1.listCalls.Load(); c1 != 1 {
		t.Fatalf("dl1 ListTorrents 应仅调用 1 次（复用内存快照），实际=%d", c1)
	}
	if c2 := dl2.listCalls.Load(); c2 != 1 {
		t.Fatalf("dl2 ListTorrents 应仅调用 1 次（复用内存快照），实际=%d", c2)
	}

	// 校验原地更新快照生效：18 个已删种子的空任务目录应全部被成功回收（未被过时快照误判为活跃占用）
	for _, jd := range jobDirs {
		if _, err := os.Stat(jd); !os.IsNotExist(err) {
			t.Fatalf("已删种子任务目录应被回收（说明快照已原地移除已删种子）: %s", jd)
		}
	}
	// 校验跨下载器辅种仍完整保留且被贴「已整理」标签
	if _, ok := dl1.torrents[crossHash1]; !ok {
		t.Fatalf("跨下载器辅种 %s 不应被删除", crossHash1)
	}
	if _, ok := dl2.torrents[crossHash2]; !ok {
		t.Fatalf("跨下载器辅种 %s 不应被删除", crossHash2)
	}
	if len(dl1.taggedHashes[crossHash1]) == 0 {
		t.Fatalf("跨下载器辅种应自动补贴「已整理」标签")
	}
}
