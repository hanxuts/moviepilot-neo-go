package chain

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type parityP1DCloudExec struct {
	mu            sync.Mutex
	uploadStarted chan struct{}
	uploadFn      func(ctx context.Context, storageSlug, localSrc, cloudDest string, opts CloudUploadOptions) (*CloudUploadResult, error)
}

func (e *parityP1DCloudExec) UploadToCloud(ctx context.Context, storageSlug, localSrc, cloudDest string) (*CloudUploadResult, error) {
	return e.UploadToCloudWithOptions(ctx, storageSlug, localSrc, cloudDest, CloudUploadOptions{})
}

func (e *parityP1DCloudExec) UploadToCloudWithOptions(ctx context.Context, storageSlug, localSrc, cloudDest string, opts CloudUploadOptions) (*CloudUploadResult, error) {
	if opts.RapidOnly {
		return &CloudUploadResult{Rapid: false, NeedUpload: true}, nil
	}
	if e.uploadStarted != nil {
		select {
		case e.uploadStarted <- struct{}{}:
		default:
		}
	}
	if e.uploadFn != nil {
		return e.uploadFn(ctx, storageSlug, localSrc, cloudDest, opts)
	}
	return &CloudUploadResult{
		PickCode:     "pc_p1d_default",
		RemoteFileID: "fid_p1d_default",
		CloudPath:    cloudDest,
		FileSize:     1024,
	}, nil
}

func (e *parityP1DCloudExec) RenameCloudFile(_ context.Context, _, _, _ string) error {
	return errors.New("not implemented")
}

func (e *parityP1DCloudExec) MoveCloudFile(_ context.Context, _, _, _ string) (*CloudUploadResult, error) {
	return nil, errors.New("not implemented")
}

func newParityP1DTestDB(t *testing.T) (*db.DB, string) {
	t.Helper()
	tmpDir := t.TempDir()
	database, err := db.Open(context.Background(), db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "p1d_chain.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试 DB 失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return database, tmpDir
}

func TestParityP1DTransferChainCloseGracefulCompleteInFlightUpload(t *testing.T) {
	ctx := context.Background()
	database, tmpDir := newParityP1DTestDB(t)

	srcFile := filepath.Join(tmpDir, "Demo.Movie.2026.mkv")
	if err := os.WriteFile(srcFile, []byte("demo-video-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	uploadStarted := make(chan struct{}, 1)
	var uploadCanceled atomic.Bool
	var uploadFinished atomic.Bool
	var callbackDone atomic.Bool

	exec := &parityP1DCloudExec{
		uploadStarted: uploadStarted,
		uploadFn: func(upCtx context.Context, _, _, cloudDest string, _ CloudUploadOptions) (*CloudUploadResult, error) {
			select {
			case <-time.After(120 * time.Millisecond):
				uploadFinished.Store(true)
				return &CloudUploadResult{
					PickCode:     "pc_grace_ok",
					RemoteFileID: "fid_grace_ok",
					CloudPath:    cloudDest,
					FileSize:     16,
				}, nil
			case <-upCtx.Done():
				uploadCanceled.Store(true)
				return nil, upCtx.Err()
			}
		},
	}

	pol := domain.Cloud115UploadPolicy{
		CheckInstantUpload: true,
		NonRapidStrategy:   domain.NonRapidDirect,
		MaxUploadTasks:     2,
	}
	tc := NewTransferChain(TransferChainDeps{
		Projector:            domain.PathProjector{LocalRoot: filepath.Join(tmpDir, "media"), CloudRoot: "/media", StrmRoot: filepath.Join(tmpDir, "strm")},
		CloudExec:            exec,
		StrmWriter:           &mockStrmWriter{},
		StrmStore:            database,
		HistoryStore:         NewDBTransferHistoryStore(database),
		UploadPolicy:         &pol,
		ShutdownGraceTimeout: 1500 * time.Millisecond,
	})

	rel, _ := domain.NewMediaRelPath("Movies/Demo Movie (2026)/Demo Movie (2026).mkv")
	out, err := tc.Execute(ctx, TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "u115",
		MediaRelPath: rel,
		Mode:         TransferModeLocalUpload115,
		FileSize:     16,
		AsyncUpload:  true,
		Media:        &domain.MediaInfo{Type: domain.MediaTypeMovie, Title: "Demo Movie"},
		OnAsyncComplete: func(_ context.Context, asyncOut *TransferOutcome, asyncErr error) {
			if asyncErr == nil && asyncOut != nil && asyncOut.Status {
				time.Sleep(30 * time.Millisecond)
				callbackDone.Store(true)
			}
		},
	})
	if err != nil || out == nil || !out.Queued {
		t.Fatalf("预期进入异步上传队列，实际 out=%+v err=%v", out, err)
	}

	select {
	case <-uploadStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("异步上传未按预期开始")
	}

	closeCtx, closeCancel := context.WithTimeout(ctx, 3*time.Second)
	defer closeCancel()
	if err := tc.CloseContext(closeCtx); err != nil {
		t.Fatalf("宽限内应优雅完成在途上传，实际错误: %v", err)
	}

	if uploadCanceled.Load() {
		t.Fatalf("在途上传在宽限期内不应被强制 cancel")
	}
	if !uploadFinished.Load() || !callbackDone.Load() {
		t.Fatalf("CloseContext 返回时在途上传与 OnAsyncComplete 必须已全部完成: upload=%v cb=%v", uploadFinished.Load(), callbackDone.Load())
	}

	// 关闭后必须拒绝接收新任务
	rel2, _ := domain.NewMediaRelPath("Movies/Demo Movie 2 (2026)/Demo Movie 2 (2026).mkv")
	if _, err := tc.Execute(ctx, TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "u115",
		MediaRelPath: rel2,
		Mode:         TransferModeLocalUpload115,
		AsyncUpload:  true,
	}); !errors.Is(err, ErrTransferChainClosed) {
		t.Fatalf("关闭后 Execute 应返回 ErrTransferChainClosed，实际: %v", err)
	}

	rows, _, err := database.ListTransferHistory(ctx, "Demo Movie", nil, 1, 10)
	if err != nil || len(rows) != 1 || !rows[0].Status {
		t.Fatalf("宽限完成后的入库历史应成功落库，rows=%+v err=%v", rows, err)
	}
}

func TestParityP1DTransferChainCloseGraceTimeoutThenCancelAndSaveResume(t *testing.T) {
	ctx := context.Background()
	database, tmpDir := newParityP1DTestDB(t)

	srcFile := filepath.Join(tmpDir, "Long.Series.S01E01.mkv")
	if err := os.WriteFile(srcFile, []byte("long-upload-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	uploadStarted := make(chan struct{}, 1)
	var (
		canceledAt   atomic.Int64
		resumeSaved  atomic.Bool
		callbackDone atomic.Bool
	)

	exec := &parityP1DCloudExec{
		uploadStarted: uploadStarted,
		uploadFn: func(upCtx context.Context, _, _, _ string, _ CloudUploadOptions) (*CloudUploadResult, error) {
			<-upCtx.Done()
			canceledAt.Store(time.Now().UnixNano())
			// 模拟收到取消后保存 115 分片续传断点耗时
			time.Sleep(45 * time.Millisecond)
			resumeSaved.Store(true)
			return nil, upCtx.Err()
		},
	}

	pol := domain.Cloud115UploadPolicy{
		CheckInstantUpload: true,
		NonRapidStrategy:   domain.NonRapidDirect,
		MaxUploadTasks:     2,
	}
	tc := NewTransferChain(TransferChainDeps{
		Projector:            domain.PathProjector{LocalRoot: filepath.Join(tmpDir, "media"), CloudRoot: "/media", StrmRoot: filepath.Join(tmpDir, "strm")},
		CloudExec:            exec,
		StrmWriter:           &mockStrmWriter{},
		StrmStore:            database,
		HistoryStore:         NewDBTransferHistoryStore(database),
		UploadPolicy:         &pol,
		ShutdownGraceTimeout: 80 * time.Millisecond,
	})

	rel, _ := domain.NewMediaRelPath("TV/Long Series/Season 01/Long Series - S01E01.mkv")
	out, err := tc.Execute(ctx, TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "u115",
		MediaRelPath: rel,
		Mode:         TransferModeLocalUpload115,
		FileSize:     17,
		AsyncUpload:  true,
		Media:        &domain.MediaInfo{Type: domain.MediaTypeTV, Title: "Long Series"},
		OnAsyncComplete: func(_ context.Context, _ *TransferOutcome, _ error) {
			time.Sleep(25 * time.Millisecond)
			callbackDone.Store(true)
		},
	})
	if err != nil || out == nil || !out.Queued {
		t.Fatalf("预期进入异步上传队列，实际 out=%+v err=%v", out, err)
	}
	<-uploadStarted

	closeStart := time.Now()
	closeCtx, closeCancel := context.WithTimeout(ctx, 2*time.Second)
	defer closeCancel()
	if err := tc.CloseContext(closeCtx); err != nil {
		t.Fatalf("宽限超时后应取消并等待断点保存与收尾完成，实际错误: %v", err)
	}

	if canceledAt.Load() == 0 {
		t.Fatalf("宽限超时后应触发取消")
	}
	if waited := time.Unix(0, canceledAt.Load()).Sub(closeStart); waited < 60*time.Millisecond {
		t.Fatalf("应先等待宽限期 (~80ms) 再取消，实际提前取消耗时: %v", waited)
	}
	if !resumeSaved.Load() {
		t.Fatalf("CloseContext 返回前上传协程必须已完成断点保存")
	}
	if !callbackDone.Load() {
		t.Fatalf("CloseContext 返回前 OnAsyncComplete 必须已执行完毕")
	}
	if len(tc.ActiveTasks()) != 0 {
		t.Fatalf("收尾完成后活跃任务队列应清空，实际=%+v", tc.ActiveTasks())
	}

	rows, _, _ := database.ListTransferHistory(ctx, "Long Series", nil, 1, 10)
	if len(rows) != 0 {
		t.Fatalf("停机取消不应写入假失败历史，实际=%+v", rows)
	}
}

func TestParityP1DTransferChainCloseStuckUploadBoundedByContext(t *testing.T) {
	ctx := context.Background()
	database, tmpDir := newParityP1DTestDB(t)

	srcFile := filepath.Join(tmpDir, "Stuck.Movie.2026.mkv")
	if err := os.WriteFile(srcFile, []byte("stuck-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	uploadStarted := make(chan struct{}, 1)
	releaseStuck := make(chan struct{})
	defer close(releaseStuck)

	exec := &parityP1DCloudExec{
		uploadStarted: uploadStarted,
		uploadFn: func(_ context.Context, _, _, _ string, _ CloudUploadOptions) (*CloudUploadResult, error) {
			// 刻意忽略 ctx.Done() 模拟卡死传输
			<-releaseStuck
			return nil, context.Canceled
		},
	}

	pol := domain.Cloud115UploadPolicy{
		CheckInstantUpload: true,
		NonRapidStrategy:   domain.NonRapidDirect,
		MaxUploadTasks:     1,
	}
	tc := NewTransferChain(TransferChainDeps{
		Projector:            domain.PathProjector{LocalRoot: filepath.Join(tmpDir, "media"), CloudRoot: "/media", StrmRoot: filepath.Join(tmpDir, "strm")},
		CloudExec:            exec,
		StrmWriter:           &mockStrmWriter{},
		StrmStore:            database,
		HistoryStore:         NewDBTransferHistoryStore(database),
		UploadPolicy:         &pol,
		ShutdownGraceTimeout: 50 * time.Millisecond,
	})

	rel, _ := domain.NewMediaRelPath("Movies/Stuck Movie (2026)/Stuck Movie (2026).mkv")
	out, err := tc.Execute(ctx, TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "u115",
		MediaRelPath: rel,
		Mode:         TransferModeLocalUpload115,
		FileSize:     11,
		AsyncUpload:  true,
		Media:        &domain.MediaInfo{Type: domain.MediaTypeMovie, Title: "Stuck Movie"},
	})
	if err != nil || out == nil || !out.Queued {
		t.Fatalf("预期进入异步上传队列，实际 out=%+v err=%v", out, err)
	}
	<-uploadStarted

	closeCtx, closeCancel := context.WithTimeout(ctx, 160*time.Millisecond)
	defer closeCancel()
	start := time.Now()
	err = tc.CloseContext(closeCtx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("卡死任务受外层停机 ctx 兜底应返回 DeadlineExceeded，实际: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("停机被卡死任务拖住超时未返回")
	}
}

func TestParityP1DTransferChainCloseWakesDelayedRapidImmediately(t *testing.T) {
	ctx := context.Background()
	database, tmpDir := newParityP1DTestDB(t)

	srcFile := filepath.Join(tmpDir, "Delayed.Show.S01E02.mkv")
	if err := os.WriteFile(srcFile, []byte("delayed-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	exec := &parityP1DCloudExec{}
	pol := domain.Cloud115UploadPolicy{
		CheckInstantUpload:   true,
		NonRapidStrategy:     domain.NonRapidDelayThenUpload,
		DelayUploadSeconds:   3600,
		InstantCheckInterval: 600,
		InstantCheckCount:    3,
		MaxUploadTasks:       2,
	}
	tc := NewTransferChain(TransferChainDeps{
		Projector:            domain.PathProjector{LocalRoot: filepath.Join(tmpDir, "media"), CloudRoot: "/media", StrmRoot: filepath.Join(tmpDir, "strm")},
		CloudExec:            exec,
		StrmWriter:           &mockStrmWriter{},
		StrmStore:            database,
		HistoryStore:         NewDBTransferHistoryStore(database),
		UploadPolicy:         &pol,
		ShutdownGraceTimeout: 3 * time.Second,
	})

	rel, _ := domain.NewMediaRelPath("TV/Delayed Show/Season 01/Delayed Show - S01E02.mkv")
	var cbDone atomic.Bool
	out, err := tc.Execute(ctx, TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "u115",
		MediaRelPath: rel,
		Mode:         TransferModeLocalUpload115,
		FileSize:     13,
		AsyncUpload:  true,
		Media:        &domain.MediaInfo{Type: domain.MediaTypeTV, Title: "Delayed Show"},
		OnAsyncComplete: func(_ context.Context, _ *TransferOutcome, _ error) {
			cbDone.Store(true)
		},
	})
	if err != nil || out == nil || !out.Queued || out.QueueState != "waiting_rapid" {
		t.Fatalf("预期进入延迟秒传队列，实际 out=%+v err=%v", out, err)
	}

	start := time.Now()
	closeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if err := tc.CloseContext(closeCtx); err != nil {
		t.Fatalf("关闭延迟秒传队列失败: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("延迟秒传休眠任务应由 drainCh 立即唤醒退出而非傻等宽限期，耗时: %v", elapsed)
	}
	if !cbDone.Load() {
		t.Fatalf("CloseContext 返回前应已完成 OnAsyncComplete")
	}
}
