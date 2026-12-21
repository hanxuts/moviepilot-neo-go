package chain

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// h03LocalDirCopyExec 用于本地 BDMV 与单文件回归测试（支持向已有目录原地写入）。
type h03LocalDirCopyExec struct{}

func (h03LocalDirCopyExec) TransferLocal(_ context.Context, srcPath, destPath string, _ TransferMode) error {
	fi, err := os.Stat(srcPath)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return err
		}
		data, rerr := os.ReadFile(srcPath)
		if rerr != nil {
			return rerr
		}
		return os.WriteFile(destPath, data, 0o644)
	}
	return filepath.WalkDir(srcPath, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		rel, rerr := filepath.Rel(srcPath, p)
		if rerr != nil {
			return rerr
		}
		target := destPath
		if rel != "." {
			target = filepath.Join(destPath, rel)
		}
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		data, rerr := os.ReadFile(p)
		if rerr != nil {
			return rerr
		}
		return os.WriteFile(target, data, 0o644)
	})
}

func makeH03BlurayDir(t *testing.T, root string, streamFile string, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "BDMV", "STREAM"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "CERTIFICATE"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "BDMV", "index.bdmv"), []byte("INDX0200"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "BDMV", "STREAM", streamFile), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "CERTIFICATE", "id.bdmv"), []byte("CERT"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestBatchH03_Loop1_01_SetProjectorConcurrentRace 验证 LOOP1-01：
// 并发热更新 SetProjector 同时执行本地 BDMV 覆盖整理与 ReplaceOldTargets 清理，-race 下零数据竞争。
func TestBatchH03_Loop1_01_SetProjectorConcurrentRace(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	libRoot := filepath.Join(base, "library")
	strmRoot := filepath.Join(base, "strm")
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	tc := NewTransferChain(TransferChainDeps{
		LocalExec: h03LocalDirCopyExec{},
		Projector: domain.PathProjector{
			LocalRoot: libRoot,
		},
	})

	stopCh := make(chan struct{})
	var writerWG sync.WaitGroup
	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for i := 0; ; i++ {
			select {
			case <-stopCh:
				return
			default:
				tc.SetProjector(domain.PathProjector{
					LocalRoot: libRoot,
				})
			}
		}
	}()

	var workerWG sync.WaitGroup
	for i := 0; i < 4; i++ {
		idx := i
		workerWG.Add(1)
		go func() {
			defer workerWG.Done()
			srcBD := filepath.Join(base, fmt.Sprintf("src_bd_%d", idx))
			makeH03BlurayDir(t, srcBD, "00001.m2ts", "new-stream-payload")
			rel, _ := domain.NewMediaRelPath(fmt.Sprintf("Movies/RaceMovie%d (2024)", idx))
			destDir := filepath.Join(libRoot, fmt.Sprintf("Movies/RaceMovie%d (2024)", idx))
			makeH03BlurayDir(t, destDir, "00000.m2ts", "old")

			oldLocal := filepath.Join(libRoot, fmt.Sprintf("Movies/RaceMovie%d (2024)/old_ver.mkv", idx))
			_ = os.WriteFile(oldLocal, []byte("old-ver"), 0o644)

			out, err := tc.Execute(ctx, TransferTask{
				SrcPath:       srcBD,
				SrcStorage:    "local",
				DestStorage:   "local",
				Mode:          TransferModeLocalCopy,
				OverwriteMode: "always",
				MediaRelPath:  rel,
				Media:         &domain.MediaInfo{Title: fmt.Sprintf("RaceMovie%d", idx), Type: domain.MediaTypeMovie},
				ReplaceOldTargets: []ReplacedTargetSnapshot{
					{DestStorage: "local", Dest: oldLocal},
				},
			})
			if err != nil || out == nil || !out.Status {
				t.Errorf("worker %d 整理失败: err=%v out=%+v", idx, err, out)
			}
		}()
	}
	workerWG.Wait()
	close(stopCh)
	writerWG.Wait()
}

// TestBatchH03_Loop5_01_SingleDiscMovieBDMVAnchorsBlurayDirs 验证 LOOP5-01：
// 单碟电影 BDMV 直落影片根目录时，覆盖判定与清理必须严格锚定 BDMV/CERTIFICATE 子目录，
// 既不因同目录已有 .mkv 误判跳过，也绝不误删同目录下的 .mkv、外挂字幕或海报文件。
func TestBatchH03_Loop5_01_SingleDiscMovieBDMVAnchorsBlurayDirs(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	libRoot := filepath.Join(base, "media")
	movieDir := filepath.Join(libRoot, "Movies", "Demo Film (2024)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 同目录预先存在单文件版本（体积大于待入库 BDMV）与伴生字幕、海报
	mkvPath := filepath.Join(movieDir, "Demo Film (2024).mkv")
	subPath := filepath.Join(movieDir, "Demo Film (2024).chs.ass")
	posterPath := filepath.Join(movieDir, "poster.jpg")
	if err := os.WriteFile(mkvPath, []byte(strings.Repeat("M", 4096)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subPath, []byte("[Script Info]\nTitle: demo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(posterPath, []byte("jpeg-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	srcBD := filepath.Join(base, "downloads", "Demo.Film.2024.BDMV")
	makeH03BlurayDir(t, srcBD, "00002.m2ts", strings.Repeat("N", 512))

	tc := NewTransferChain(TransferChainDeps{
		LocalExec: h03LocalDirCopyExec{},
		Projector: domain.PathProjector{LocalRoot: libRoot},
	})
	rel, err := domain.NewMediaRelPath("Movies/Demo Film (2024)")
	if err != nil {
		t.Fatal(err)
	}

	// 1. 目标目录尚无旧 BDMV：overwrite_mode="never" 和 "size" 均不得因同目录 .mkv 误判跳过
	if skip, reason := shouldSkipByOverwriteMode(srcBD, movieDir, "never"); skip {
		t.Fatalf("目标目录无旧 BDMV 时 overwrite_mode=never 不应跳过，reason=%s", reason)
	}
	if skip, reason := shouldSkipByOverwriteMode(srcBD, movieDir, "size"); skip {
		t.Fatalf("目标目录无旧 BDMV 时 overwrite_mode=size 不应因同目录 mkv 跳过，reason=%s", reason)
	}

	// 2. 在同目录放置一个较小的旧 BDMV (128B)，同时保留 4096B 的 .mkv；
	// 以 overwrite_mode="size" 整理 512B 的新 BDMV，应精确覆盖 BDMV/CERTIFICATE，且绝不删除 .mkv/字幕/海报！
	makeH03BlurayDir(t, movieDir, "00001.m2ts", strings.Repeat("O", 128))
	out, err := tc.Execute(ctx, TransferTask{
		SrcPath:       srcBD,
		SrcStorage:    "local",
		DestStorage:   "local",
		Mode:          TransferModeLocalCopy,
		OverwriteMode: "size",
		MediaRelPath:  rel,
		Media:         &domain.MediaInfo{Title: "Demo Film", Type: domain.MediaTypeMovie},
	})
	if err != nil || out == nil || !out.Status || out.Skipped {
		t.Fatalf("新 BDMV(512B) 覆盖旧 BDMV(128B) 应成功执行而非跳过: err=%v out=%+v", err, out)
	}
	if _, err := os.Stat(filepath.Join(movieDir, "BDMV", "STREAM", "00001.m2ts")); !os.IsNotExist(err) {
		t.Fatalf("旧 BDMV 流文件 00001.m2ts 应已被覆盖清理")
	}
	if _, err := os.Stat(filepath.Join(movieDir, "BDMV", "STREAM", "00002.m2ts")); err != nil {
		t.Fatalf("新 BDMV 流文件 00002.m2ts 应已落盘: %v", err)
	}
	for _, keep := range []string{mkvPath, subPath, posterPath} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("覆盖单碟电影 BDMV 绝不能误删同目录无关文件 %s: %v", filepath.Base(keep), err)
		}
	}

	// 3. 目标目录已有更大旧 BDMV(512B)，待入库小 BDMV(64B)：never 与 size 均应跳过
	smallSrcBD := filepath.Join(base, "downloads", "Demo.Film.2024.Small.BDMV")
	makeH03BlurayDir(t, smallSrcBD, "00003.m2ts", strings.Repeat("S", 64))
	if skip, _ := shouldSkipByOverwriteMode(smallSrcBD, movieDir, "never"); !skip {
		t.Fatalf("目标目录已存在 BDMV 时 overwrite_mode=never 必须跳过")
	}
	if skip, _ := shouldSkipByOverwriteMode(smallSrcBD, movieDir, "size"); !skip {
		t.Fatalf("目标目录已存在更大 BDMV 时 overwrite_mode=size 必须跳过")
	}
}
