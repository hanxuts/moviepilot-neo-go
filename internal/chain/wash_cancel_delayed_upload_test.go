package chain

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
)

type washTestCloudExec struct {
	uploadErr    error
	rapidCalls   atomic.Int32
	uploadCalls  atomic.Int32
	uploadCalled chan struct{}
}

func (m *washTestCloudExec) UploadToCloud(ctx context.Context, slug, src, dst string) (*CloudUploadResult, error) {
	return m.UploadToCloudWithOptions(ctx, slug, src, dst, CloudUploadOptions{})
}

func (m *washTestCloudExec) UploadToCloudWithOptions(_ context.Context, _, _, cloudPath string, opts CloudUploadOptions) (*CloudUploadResult, error) {
	if opts.RapidOnly {
		m.rapidCalls.Add(1)
		return &CloudUploadResult{CloudPath: cloudPath, Rapid: false, NeedUpload: true}, nil
	}
	m.uploadCalls.Add(1)
	if m.uploadCalled != nil {
		select {
		case m.uploadCalled <- struct{}{}:
		default:
		}
	}
	if m.uploadErr != nil {
		return nil, m.uploadErr
	}
	return &CloudUploadResult{
		CloudPath:    cloudPath,
		RemoteFileID: "fid_wash",
		PickCode:     "pc_wash",
		FileSize:     1024,
	}, nil
}

func (m *washTestCloudExec) RenameCloudFile(_ context.Context, _, _, _ string) error { return nil }
func (m *washTestCloudExec) MoveCloudFile(_ context.Context, _, _, _ string) (*CloudUploadResult, error) {
	return nil, nil
}

type washTestHistoryStore struct {
	mu      sync.Mutex
	records []*TransferHistoryRecord
}

func (s *washTestHistoryStore) InsertTransferHistory(_ context.Context, rec *TransferHistoryRecord) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := *rec
	s.records = append(s.records, &copied)
	return int64(len(s.records)), nil
}

func (s *washTestHistoryStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.records)
}

type washTestEvents struct {
	mu     sync.Mutex
	events []domain.EventType
}

func (e *washTestEvents) Publish(_ context.Context, eventType domain.EventType, _ any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, eventType)
}

func (e *washTestEvents) DispatchChain(_ context.Context, eventType domain.EventType, payload any) (*domain.ChainEvent, error) {
	e.Publish(context.Background(), eventType, payload)
	return &domain.ChainEvent{Type: eventType, Payload: payload}, nil
}

func (e *washTestEvents) hasEvent(t domain.EventType) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, ev := range e.events {
		if ev == t {
			return true
		}
	}
	return false
}

// TestWashCancelDownloadHashSilentlyStopsDelayedUploadWithoutFailHistory 验证订阅洗版删旧种触发
// CancelByDownloadHashSilently 时，后台延迟秒传协程立即静默终止：不写假失败历史、不推失败事件、不进入实传。
func TestWashCancelDownloadHashSilentlyStopsDelayedUploadWithoutFailHistory(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(tmpDir, "wash1.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	srcFile := filepath.Join(tmpDir, "old_adweb_1080p.mkv")
	if err := os.WriteFile(srcFile, make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}

	pol := domain.DefaultCloud115UploadPolicy()
	pol.NonRapidStrategy = domain.NonRapidDelayThenUpload
	pol.DelayUploadSeconds = 120
	pol.InstantCheckInterval = 60
	pol.InstantCheckCount = 1
	pol.SmallFileThresholdMB = 1
	pol.PreUploadLocalStrm = false

	cloudExec := &washTestCloudExec{}
	histStore := &washTestHistoryStore{}
	evBus := &washTestEvents{}
	tc := NewTransferChain(TransferChainDeps{
		PathMutex:    keylock.NewPathMutex(),
		Projector:    domain.PathProjector{LocalRoot: filepath.Join(tmpDir, "m"), CloudRoot: "/media", StrmRoot: filepath.Join(tmpDir, "s")},
		CloudExec:    cloudExec,
		StrmWriter:   &mockStrmWriter{},
		StrmStore:    database,
		HistoryStore: histStore,
		Events:       evBus,
		UploadPolicy: &pol,
	})
	defer tc.Close()

	doneCh := make(chan error, 1)
	rel, err := domain.NewMediaRelPath("Movies/The Coffin Swap (2026)/The Coffin Swap (2026) - 1080p.mkv")
	if err != nil {
		t.Fatal(err)
	}
	oldHash := "1d70fa9ba791c22949d6431cf8f9519a030f9216"
	out, err := tc.Execute(ctx, TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "u115",
		MediaRelPath: rel,
		Mode:         TransferModeLocalUpload115,
		FileSize:     100 * 1024 * 1024,
		DownloadHash: oldHash,
		AsyncUpload:  true,
		OnAsyncComplete: func(_ context.Context, _ *TransferOutcome, asyncErr error) {
			doneCh <- asyncErr
		},
	})
	if err != nil || out == nil || !out.Queued || out.QueueState != "waiting_rapid" {
		t.Fatalf("期望进入 waiting_rapid 延迟队列，实际 out=%+v err=%v", out, err)
	}

	// 模拟洗版删旧种：先删文件再按大写 download_hash 静默取消（验证大小写不敏感）
	_ = os.Remove(srcFile)
	canceled := tc.CancelByDownloadHashSilently("1D70FA9BA791C22949D6431CF8F9519A030F9216", "订阅洗版替换旧种")
	if canceled != 1 {
		t.Fatalf("期望静默取消 1 个延迟任务，实际 canceled=%d", canceled)
	}

	select {
	case asyncErr := <-doneCh:
		if !errors.Is(asyncErr, context.Canceled) {
			t.Fatalf("期望后台协程返回 context.Canceled，实际=%v", asyncErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("等待延迟秒传协程静默退出超时")
	}

	if got := len(tc.ActiveTasks()); got != 0 {
		t.Fatalf("取消后活跃队列应清空，实际 ActiveTasks=%d", got)
	}
	if got := cloudExec.uploadCalls.Load(); got != 0 {
		t.Fatalf("静默取消后绝不应发起分片实传，实际 uploadCalls=%d", got)
	}
	if got := histStore.count(); got != 0 {
		t.Fatalf("洗版静默取消不应写入假失败整理历史，实际写入 %d 条", got)
	}
	if evBus.hasEvent(domain.EventTransferFailed) {
		t.Fatal("洗版静默取消不应触发 EventTransferFailed 告警通知")
	}
}

// TestDelayedUploadSilentlyStopsWhenSourceRemovedBeforeUpload 验证即使外部/手工在延迟等待期间删除了本地源文件，
// 延迟到期醒来准备实传前检测到 os.ErrNotExist 也会静默止损，绝不进入分片上传与 4 次重试循环。
func TestDelayedUploadSilentlyStopsWhenSourceRemovedBeforeUpload(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(tmpDir, "wash2.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	srcFile := filepath.Join(tmpDir, "removed_during_delay.mkv")
	if err := os.WriteFile(srcFile, make([]byte, 1024), 0o644); err != nil {
		t.Fatal(err)
	}

	pol := domain.DefaultCloud115UploadPolicy()
	pol.NonRapidStrategy = domain.NonRapidDelayThenUpload
	pol.DelayUploadSeconds = 1
	pol.InstantCheckInterval = 10
	pol.InstantCheckCount = 0
	pol.SmallFileThresholdMB = 1
	pol.PreUploadLocalStrm = false
	pol.UploadRetryCount = 3
	pol.UploadRetryInterval = 30

	cloudExec := &washTestCloudExec{}
	histStore := &washTestHistoryStore{}
	evBus := &washTestEvents{}
	tc := NewTransferChain(TransferChainDeps{
		PathMutex:    keylock.NewPathMutex(),
		Projector:    domain.PathProjector{LocalRoot: filepath.Join(tmpDir, "m"), CloudRoot: "/media", StrmRoot: filepath.Join(tmpDir, "s")},
		CloudExec:    cloudExec,
		StrmWriter:   &mockStrmWriter{},
		StrmStore:    database,
		HistoryStore: histStore,
		Events:       evBus,
		UploadPolicy: &pol,
	})
	defer tc.Close()

	doneCh := make(chan error, 1)
	rel, err := domain.NewMediaRelPath("Movies/The Coffin Swap (2026)/The Coffin Swap (2026) - 2160p.mkv")
	if err != nil {
		t.Fatal(err)
	}
	out, err := tc.Execute(ctx, TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "u115",
		MediaRelPath: rel,
		Mode:         TransferModeLocalUpload115,
		FileSize:     100 * 1024 * 1024,
		AsyncUpload:  true,
		OnAsyncComplete: func(_ context.Context, _ *TransferOutcome, asyncErr error) {
			doneCh <- asyncErr
		},
	})
	if err != nil || out == nil || !out.Queued {
		t.Fatalf("期望进入延迟上传队列，实际 out=%+v err=%v", out, err)
	}

	// 外部删除本地源文件（模拟未被回调覆盖的外部清种）
	if err := os.Remove(srcFile); err != nil {
		t.Fatal(err)
	}

	select {
	case asyncErr := <-doneCh:
		if !errors.Is(asyncErr, context.Canceled) {
			t.Fatalf("源文件被删后延迟任务应静默止损返回 context.Canceled，实际=%v", asyncErr)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("等待延迟任务检测到源文件缺失并退出超时")
	}

	if got := cloudExec.uploadCalls.Load(); got != 0 {
		t.Fatalf("源文件已不存在不应发起实传，实际 uploadCalls=%d", got)
	}
	if got := histStore.count(); got != 0 {
		t.Fatalf("延迟等待期间源文件被删不应写假失败历史，实际=%d", got)
	}
	if evBus.hasEvent(domain.EventTransferFailed) {
		t.Fatal("延迟等待期间源文件被删不应触发失败通知")
	}
}

// TestUploadDoesNotRetryOnErrNotExist 验证直接实传遇到 os.ErrNotExist 时立即中止，
// 绝不浪费 3×UploadRetryInterval 做无效重试。
func TestUploadDoesNotRetryOnErrNotExist(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(tmpDir, "wash3.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	pol := domain.DefaultCloud115UploadPolicy()
	pol.NonRapidStrategy = domain.NonRapidDirect
	pol.UploadRetryCount = 3
	pol.UploadRetryInterval = 30

	cloudExec := &washTestCloudExec{
		uploadErr: fmt.Errorf("stat /media/Raw/Movie/missing.mkv: %w", os.ErrNotExist),
	}
	histStore := &washTestHistoryStore{}
	tc := NewTransferChain(TransferChainDeps{
		PathMutex:    keylock.NewPathMutex(),
		Projector:    domain.PathProjector{LocalRoot: filepath.Join(tmpDir, "m"), CloudRoot: "/media", StrmRoot: filepath.Join(tmpDir, "s")},
		CloudExec:    cloudExec,
		StrmWriter:   &mockStrmWriter{},
		StrmStore:    database,
		HistoryStore: histStore,
		UploadPolicy: &pol,
	})
	defer tc.Close()

	doneCh := make(chan error, 1)
	rel, err := domain.NewMediaRelPath("Movies/Missing (2026)/Missing (2026).mkv")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := tc.Execute(ctx, TransferTask{
		SrcStorage:   "local",
		SrcPath:      "/media/Raw/Movie/missing.mkv",
		DestStorage:  "u115",
		MediaRelPath: rel,
		Mode:         TransferModeLocalUpload115,
		FileSize:     10 * 1024 * 1024,
		AsyncUpload:  true,
		OnAsyncComplete: func(_ context.Context, _ *TransferOutcome, asyncErr error) {
			doneCh <- asyncErr
		},
	}); err != nil {
		t.Fatalf("入队失败: %v", err)
	}

	select {
	case asyncErr := <-doneCh:
		if !errors.Is(asyncErr, os.ErrNotExist) {
			t.Fatalf("期望返回 os.ErrNotExist，实际=%v", asyncErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("遇到 os.ErrNotExist 应立即中止而非进入 30s 退避重试")
	}

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("os.ErrNotExist 耗时异常 (%v)，疑似进入退避重试", elapsed)
	}
	if got := cloudExec.uploadCalls.Load(); got != 1 {
		t.Fatalf("os.ErrNotExist 仅应尝试 1 次，实际尝试 %d 次", got)
	}
	if got := histStore.count(); got != 1 {
		t.Fatalf("非延迟直传遇 os.ErrNotExist 应记录 1 条失败历史，实际=%d", got)
	}
}

// TestDownloaderAdapterCancelInvokesOnDownloadCanceled 验证下载适配器在 CancelDownload 时严格先确认下载器删种成功，
// 再回调通知上层静默取消关联的延迟上传任务；下载器离线或删种失败时绝不误杀关联后台任务。
func TestDownloaderAdapterCancelInvokesOnDownloadCanceled(t *testing.T) {
	// 1. 下载器不存在（Get 失败）时必须返回错误且绝不触发 onDownloadCanceled
	emptyAdapter := NewDownloaderDispatcherAdapter(downloader.NewMultiManager(nil))
	var failedGotHash string
	emptyAdapter.SetOnDownloadCanceled(func(hash string) {
		failedGotHash = hash
	})
	if err := emptyAdapter.CancelDownload(context.Background(), "Main", "abc123def456", true); err == nil {
		t.Fatalf("下载器不存在时 CancelDownload 应返回错误")
	}
	if failedGotHash != "" {
		t.Fatalf("下载器删种失败时绝不应触发 onDownloadCanceled 回调，实际 gotHash=%q", failedGotHash)
	}

	// 2. 下载器 RemoveTorrents 返回失败时同样绝不触发 onDownloadCanceled
	var order []string
	var failDelete atomic.Bool
	failDelete.Store(true)
	qbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte("[]"))
		case "/api/v2/torrents/delete":
			order = append(order, "remove_torrent")
			if failDelete.Load() {
				http.Error(w, "delete failed", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer qbSrv.Close()

	cfg := downloader.InstanceConfig{
		Name: "Main", Type: downloader.TypeQBittorrent, Host: qbSrv.URL,
		Username: "admin", Password: "pwd", Default: true, Enabled: true,
	}
	cli, err := downloader.NewQBittorrentClient(cfg, qbSrv.Client())
	if err != nil {
		t.Fatal(err)
	}
	mgr := downloader.NewMultiManager(nil)
	mgr.RegisterDriver(cfg, cli)

	adapter := NewDownloaderDispatcherAdapter(mgr)
	var gotHash string
	adapter.SetOnDownloadCanceled(func(hash string) {
		order = append(order, "on_canceled:"+hash)
		gotHash = hash
	})
	if err := adapter.CancelDownload(context.Background(), "Main", "abc123def456", true); err == nil {
		t.Fatalf("下载器删种返回 500 时 CancelDownload 应返回错误")
	}
	if gotHash != "" {
		t.Fatalf("下载器删种失败时绝不应触发 onDownloadCanceled，实际 gotHash=%q", gotHash)
	}

	// 3. 下载器 RemoveTorrents 成功后，按「先删下载器旧种 -> 再触发 onDownloadCanceled」顺序执行
	order = nil
	failDelete.Store(false)
	if err := adapter.CancelDownload(context.Background(), "Main", "abc123def456", true); err != nil {
		t.Fatalf("CancelDownload 应成功，实际 err=%v", err)
	}
	if gotHash != "abc123def456" {
		t.Fatalf("期望 CancelDownload 成功后触发 onDownloadCanceled 回调，实际 gotHash=%q", gotHash)
	}
	if len(order) != 2 || order[0] != "remove_torrent" || order[1] != "on_canceled:abc123def456" {
		t.Fatalf("期望先删下载器旧种再取消关联后台上传，实际顺序=%v", order)
	}
}
