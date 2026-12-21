package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
)

func mustWriteCmdTestFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

type asyncRemoveMockDownloader struct {
	*issue158MockDownloader
	asyncRemovePath string
	delay           time.Duration
}

func (a *asyncRemoveMockDownloader) RemoveTorrents(ctx context.Context, hashes []string, deleteFiles bool) (*downloader.DeleteResult, error) {
	res, err := a.issue158MockDownloader.RemoveTorrents(ctx, hashes, deleteFiles)
	if err == nil && a.asyncRemovePath != "" {
		target := a.asyncRemovePath
		delay := a.delay
		go func() {
			time.Sleep(delay)
			_ = os.Remove(target)
		}()
	}
	return res, err
}

func TestTryAutoDeleteMovedTorrent_HarmlessCleanupAsyncRetryAndGuard(t *testing.T) {
	ctx := context.Background()

	t.Run("异步删文件窗口通过短重试清理残留杂项并回收目录", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		libRoot := filepath.Join(tmp, "library")
		torDir := filepath.Join(dlRoot, "Async.Show.S01E01")
		// 模拟 qB 在 RemoveTorrents 返回 60ms 后才异步删除某个 .rar/.bin 临时占位文件
		delayedFile := filepath.Join(torDir, "temp.part")
		mustWriteCmdTestFile(t, delayedFile, "deleting")
		mustWriteCmdTestFile(t, filepath.Join(torDir, "README.txt"), "txt")
		mustWriteCmdTestFile(t, filepath.Join(torDir, "Sample", "sample.mkv"), "sample")
		mustWriteCmdTestFile(t, filepath.Join(torDir, "Subs", "orphan.srt"), "srt")
		destFile := filepath.Join(libRoot, "Async Show - S01E01.mkv")
		mustWriteCmdTestFile(t, destFile, "moved-video")

		h := strings.Repeat("7", 40)
		tor := downloader.TorrentItem{
			Hash:        h,
			Name:        "Async.Show.S01E01",
			SavePath:    dlRoot,
			ContentPath: torDir,
			IsCompleted: true,
		}
		drv := &asyncRemoveMockDownloader{
			issue158MockDownloader: &issue158MockDownloader{
				name:     "qb-async",
				torrents: []downloader.TorrentItem{tor},
				files: map[string][]downloader.TorrentFile{
					h: {
						{Name: "Async.Show.S01E01/Async.Show.S01E01.mkv", Wanted: true},
						{Name: "Async.Show.S01E01/README.txt", Wanted: true},
					},
				},
			},
			asyncRemovePath: delayedFile,
			delay:           60 * time.Millisecond,
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-async", Type: downloader.TypeQBittorrent, Enabled: true}, drv)

		ok := tryAutoDeleteMovedTorrent(ctx, transferJobDeps{Downloader: mgr}, autoDeleteMovedTorrentInput{
			DownloaderName: "qb-async",
			TorHash:        h,
			Torrent:        tor,
			LocalTarget:    torDir,
			LocalRoot:      libRoot,
			BoundType:      domain.MediaTypeTV,
			DestLocalPaths: []string{destFile},
			SourceRoots:    []string{dlRoot},
		})
		if !ok {
			t.Fatalf("期望自动删种成功")
		}
		if _, err := os.Stat(torDir); !os.IsNotExist(err) {
			t.Fatalf("异步删文件窗口结束后应通过短重试回收种子目录: %v", err)
		}
		if _, err := os.Stat(dlRoot); err != nil {
			t.Fatalf("下载根目录绝不可被删除: %v", err)
		}
	})

	t.Run("目录含未知zip文件时删种但绝不误删未知文件", func(t *testing.T) {
		tmp := t.TempDir()
		dlRoot := filepath.Join(tmp, "downloads")
		libRoot := filepath.Join(tmp, "library")
		torDir := filepath.Join(dlRoot, "ZipKeep.Show.S01E01")
		userZip := filepath.Join(torDir, "important.zip")
		mustWriteCmdTestFile(t, userZip, "keep")
		destFile := filepath.Join(libRoot, "ZipKeep Show - S01E01.mkv")
		mustWriteCmdTestFile(t, destFile, "moved")

		h := strings.Repeat("8", 40)
		tor := downloader.TorrentItem{
			Hash:        h,
			Name:        "ZipKeep.Show.S01E01",
			SavePath:    dlRoot,
			ContentPath: torDir,
			IsCompleted: true,
		}
		drv := &issue158MockDownloader{
			name:     "qb-zip",
			torrents: []downloader.TorrentItem{tor},
			files: map[string][]downloader.TorrentFile{
				h: {{Name: "ZipKeep.Show.S01E01/ZipKeep.Show.S01E01.mkv", Wanted: true}},
			},
		}
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-zip", Type: downloader.TypeQBittorrent, Enabled: true}, drv)

		ok := tryAutoDeleteMovedTorrent(ctx, transferJobDeps{Downloader: mgr}, autoDeleteMovedTorrentInput{
			DownloaderName: "qb-zip",
			TorHash:        h,
			Torrent:        tor,
			LocalTarget:    torDir,
			LocalRoot:      libRoot,
			BoundType:      domain.MediaTypeTV,
			DestLocalPaths: []string{destFile},
			SourceRoots:    []string{dlRoot},
		})
		if !ok {
			t.Fatalf("删种应正常完成")
		}
		if _, err := os.Stat(userZip); err != nil {
			t.Fatalf("未知 .zip 文件绝不可被源侧清理误删: %v", err)
		}
	})
}
