package chain

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
)

type multiCloudDeleteCall struct {
	StorageSlug  string
	RemoteFileID string
	CloudPath    string
	IsDir        bool
}

type multiCloudCacheDeleteCall struct {
	StorageSlug  string
	RemoteFileID string
}

type multiCloudSpyExec struct {
	mu          sync.Mutex
	uploadRes   *CloudUploadResult
	deleteCalls []multiCloudDeleteCall
}

func (m *multiCloudSpyExec) UploadToCloud(_ context.Context, _, _, targetCloudPath string) (*CloudUploadResult, error) {
	cp := *m.uploadRes
	if cp.CloudPath == "" {
		cp.CloudPath = targetCloudPath
	}
	return &cp, nil
}
func (m *multiCloudSpyExec) RenameCloudFile(context.Context, string, string, string) error { return nil }
func (m *multiCloudSpyExec) MoveCloudFile(_ context.Context, _, fid, dir string) (*CloudUploadResult, error) {
	return &CloudUploadResult{RemoteFileID: fid, CloudPath: dir}, nil
}
func (m *multiCloudSpyExec) StatCloudPath(context.Context, string, string) (*CloudFileStat, error) {
	return nil, nil
}
func (m *multiCloudSpyExec) DeleteCloudFile(_ context.Context, storageSlug, remoteFileID, cloudPath string, isDir bool) error {
	m.mu.Lock()
	m.deleteCalls = append(m.deleteCalls, multiCloudDeleteCall{
		StorageSlug:  storageSlug,
		RemoteFileID: remoteFileID,
		CloudPath:    cloudPath,
		IsDir:        isDir,
	})
	m.mu.Unlock()
	return nil
}

type multiCloudCacheSpyStore struct {
	*reorgMockStrmStore
	mu         sync.Mutex
	cacheDels  []multiCloudCacheDeleteCall
}

func (s *multiCloudCacheSpyStore) DeleteCloudFileCache(_ context.Context, storageSlug, remoteFileID string) error {
	s.mu.Lock()
	s.cacheDels = append(s.cacheDels, multiCloudCacheDeleteCall{
		StorageSlug:  storageSlug,
		RemoteFileID: remoteFileID,
	})
	s.mu.Unlock()
	return nil
}

// TestCrossCloudUpgradeCleanupRoutesToOldStorageAndPreservesIsDir 验证：
// 1. u115 -> u139 同云端路径迁移时，不把旧 u115 RemoteFileID 错赋给新 u139 ReplaceCloudFileID，且正确按 u115 路由删旧云与清缓存；
// 2. u139 -> local 跨存储重新整理时，按 u139 路由删除旧云端目标（含 BDMV 目录 IsDir=true）并清理 u139 缓存。
func TestCrossCloudUpgradeCleanupRoutesToOldStorageAndPreservesIsDir(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	rawDir := filepath.Join(tmpDir, "raw")
	if err := os.MkdirAll(rawDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(rawDir, "Demo.2025.2160p.mkv")
	if err := os.WriteFile(srcFile, []byte("video-payload"), 0o644); err != nil {
		t.Fatal(err)
	}

	rel, err := domain.NewMediaRelPath("电影/Demo (2025)/Demo (2025).mkv")
	if err != nil {
		t.Fatal(err)
	}

	// 场景 A：旧目标在 u115，新目标在 u139，且云端相对路径完全相同
	spyA := &multiCloudSpyExec{
		uploadRes: &CloudUploadResult{
			RemoteFileID: "u139_new_fid",
			PickCode:     "u139_new_pc",
			Rapid:        true,
			FileSize:     13,
		},
	}
	storeA := &multiCloudCacheSpyStore{reorgMockStrmStore: newReorgMockStrmStore()}
	tcA := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		LocalExec:  &reorgLocalExec{},
		CloudExec:  spyA,
		StrmWriter: &realFileStrmWriter{},
		StrmStore:  storeA,
	})
	defer tcA.Close()

	outA, err := tcA.Execute(ctx, TransferTask{
		Mode:          TransferModeLocalUpload115,
		SrcStorage:    "local",
		SrcPath:       srcFile,
		DestStorage:   "u139",
		StorageSlug:   "u139",
		MediaRelPath:  rel,
		ReplaceReason: "upgrade",
		ReplaceOldTargets: []ReplacedTargetSnapshot{
			{
				Dest:         "/media/电影/Demo (2025)/Demo (2025).mkv",
				DestStorage:  "u115",
				RemoteFileID: "u115_old_fid",
				CloudPath:    "/media/电影/Demo (2025)/Demo (2025).mkv",
			},
		},
	})
	if err != nil || !outA.Status {
		t.Fatalf("场景 A 整理失败: err=%v out=%+v", err, outA)
	}
	if len(spyA.deleteCalls) != 1 {
		t.Fatalf("场景 A 应仅向旧云 u115 发起 1 次删除，实际=%+v", spyA.deleteCalls)
	}
	if spyA.deleteCalls[0].StorageSlug != "u115" || spyA.deleteCalls[0].RemoteFileID != "u115_old_fid" {
		t.Fatalf("场景 A 删旧路由错误: %+v", spyA.deleteCalls[0])
	}
	if len(storeA.cacheDels) != 1 || storeA.cacheDels[0].StorageSlug != "u115" || storeA.cacheDels[0].RemoteFileID != "u115_old_fid" {
		t.Fatalf("场景 A 清旧云缓存路由错误: %+v", storeA.cacheDels)
	}

	// 场景 B：旧目标为 u139 云端 BDMV 目录，新目标落本地 local
	spyB := &multiCloudSpyExec{uploadRes: &CloudUploadResult{}}
	storeB := &multiCloudCacheSpyStore{reorgMockStrmStore: newReorgMockStrmStore()}
	tcB := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "localB"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strmB"),
		},
		LocalExec:  &reorgLocalExec{},
		CloudExec:  spyB,
		StrmWriter: &realFileStrmWriter{},
		StrmStore:  storeB,
	})
	defer tcB.Close()

	outB, err := tcB.Execute(ctx, TransferTask{
		Mode:          TransferModeLocalCopy,
		SrcStorage:    "local",
		SrcPath:       srcFile,
		DestStorage:   "local",
		MediaRelPath:  rel,
		ReplaceReason: "reorganize",
		ReplaceOldTargets: []ReplacedTargetSnapshot{
			{
				Dest:         "/media/电影/Demo (2025)",
				DestStorage:  "u139",
				RemoteFileID: "u139_bdmv_dir_fid",
				CloudPath:    "/media/电影/Demo (2025)",
				IsDir:        true,
			},
		},
	})
	if err != nil || !outB.Status {
		t.Fatalf("场景 B 整理失败: err=%v out=%+v", err, outB)
	}
	if len(spyB.deleteCalls) != 1 {
		t.Fatalf("场景 B 应向 u139 发起 1 次删旧，实际=%+v", spyB.deleteCalls)
	}
	gotB := spyB.deleteCalls[0]
	if gotB.StorageSlug != "u139" || gotB.RemoteFileID != "u139_bdmv_dir_fid" || !gotB.IsDir {
		t.Fatalf("场景 B 删旧路由或 isDir 不符预期: %+v", gotB)
	}
	if len(storeB.cacheDels) != 1 || storeB.cacheDels[0].StorageSlug != "u139" {
		t.Fatalf("场景 B 清缓存存储域应为 u139，实际=%+v", storeB.cacheDels)
	}
}

type blockingProgressCloudExec struct {
	mu          sync.Mutex
	callCount   int
	firstStart  chan struct{}
	firstUnblk  chan struct{}
	secondStart chan struct{}
	secondUnblk chan struct{}
}

func (b *blockingProgressCloudExec) UploadToCloud(context.Context, string, string, string) (*CloudUploadResult, error) {
	return &CloudUploadResult{RemoteFileID: "f1", PickCode: "p1", Rapid: true}, nil
}
func (b *blockingProgressCloudExec) RenameCloudFile(context.Context, string, string, string) error {
	return nil
}
func (b *blockingProgressCloudExec) MoveCloudFile(context.Context, string, string, string) (*CloudUploadResult, error) {
	return &CloudUploadResult{}, nil
}
func (b *blockingProgressCloudExec) UploadToCloudWithOptions(ctx context.Context, _, _, targetCloudPath string, opts CloudUploadOptions) (*CloudUploadResult, error) {
	if opts.RapidOnly {
		return &CloudUploadResult{NeedUpload: true}, nil
	}
	b.mu.Lock()
	b.callCount++
	n := b.callCount
	b.mu.Unlock()
	if n == 1 {
		close(b.firstStart)
		select {
		case <-b.firstUnblk:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return &CloudUploadResult{RemoteFileID: "fid1", PickCode: "pc1", CloudPath: targetCloudPath, FileSize: 10}, nil
	}
	if n == 2 {
		close(b.secondStart)
	}
	select {
	case <-b.secondUnblk:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &CloudUploadResult{RemoteFileID: "fid2", PickCode: "pc2", CloudPath: targetCloudPath, FileSize: 10}, nil
}

func waitForPathMutexRefs(t *testing.T, pm *keylock.PathMutex, rel domain.MediaRelPath, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pm.RefCount(rel) >= want {
			return
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("等待 PathMutex(%s) 引用数达到 %d 超时，当前=%d", rel.String(), want, pm.RefCount(rel))
}

// TestAsyncUploadDeferOrderKeepsQueuedSuccessorTracked 验证 runAsyncCloud115Upload 在释放 PathMutex 前
// 先按代际令牌清理 active/controls/asyncPaths，确保阻塞在 PathMutex 上的同路径后继任务不会被错误去重吞掉，
// 也不会被前序协程退出时的 defer 误删活跃状态与控制句柄。
func TestAsyncUploadDeferOrderKeepsQueuedSuccessorTracked(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "AsyncRace.S01E01.mkv")
	if err := os.WriteFile(srcFile, []byte("async-test"), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := domain.NewMediaRelPath("剧集/AsyncRace (2025)/Season 01/AsyncRace - S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}

	pm := keylock.NewPathMutex()
	exec := &blockingProgressCloudExec{
		firstStart:  make(chan struct{}),
		firstUnblk:  make(chan struct{}),
		secondStart: make(chan struct{}),
		secondUnblk: make(chan struct{}),
	}
	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		PathMutex:  pm,
		CloudExec:  exec,
		StrmWriter: &realFileStrmWriter{},
		StrmStore:  newReorgMockStrmStore(),
		UploadPolicy: &domain.Cloud115UploadPolicy{
			NonRapidStrategy:   domain.NonRapidDirect,
			CheckInstantUpload: true,
			MaxUploadTasks:     2,
		},
	})
	defer tc.Close()

	firstDone := make(chan struct{})
	out1, err := tc.Execute(ctx, TransferTask{
		Mode:         TransferModeLocalUpload115,
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "u115",
		StorageSlug:  "u115",
		MediaRelPath: rel,
		AsyncUpload:  true,
		OnAsyncComplete: func(context.Context, *TransferOutcome, error) {
			close(firstDone)
		},
	})
	if err != nil || !out1.Queued || out1.Deduplicated {
		t.Fatalf("首个异步任务应入队且非去重: err=%v out=%+v", err, out1)
	}
	select {
	case <-exec.firstStart:
	case <-time.After(3 * time.Second):
		t.Fatal("等待首个异步任务开始上传超时")
	}

	// 启动第二个同路径任务：确定性等待其阻塞在 PathMutex 上后再放行第一个任务
	secondDone := make(chan struct{})
	secondQueued := make(chan *TransferOutcome, 1)
	secondErr := make(chan error, 1)
	go func() {
		o, e := tc.Execute(ctx, TransferTask{
			Mode:         TransferModeLocalUpload115,
			SrcStorage:   "local",
			SrcPath:      srcFile,
			DestStorage:  "u115",
			StorageSlug:  "u115",
			MediaRelPath: rel,
			AsyncUpload:  true,
			OnAsyncComplete: func(context.Context, *TransferOutcome, error) {
				close(secondDone)
			},
		})
		secondQueued <- o
		secondErr <- e
	}()

	waitForPathMutexRefs(t, pm, rel, 2, 3*time.Second)
	close(exec.firstUnblk)
	select {
	case <-firstDone:
	case <-time.After(3 * time.Second):
		t.Fatal("等待首个异步任务完成回调超时")
	}

	select {
	case e := <-secondErr:
		o := <-secondQueued
		if e != nil || o == nil || !o.Queued || o.Deduplicated {
			t.Fatalf("第二个同路径异步任务应成功入队且不可被前序残留误去重: err=%v out=%+v", e, o)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("等待第二个异步任务入队超时")
	}

	select {
	case <-exec.secondStart:
	case <-time.After(3 * time.Second):
		t.Fatal("等待第二个异步任务真正进入 CloudExec 上传超时")
	}
	// 关键断言：第二个任务此时必须仍在活跃队列与控制表中（未被第一个协程的 defer 误删）
	q := tc.ActiveTasks()
	if len(q) != 1 || q[0].Key != rel.String() {
		t.Fatalf("第二个异步任务应保持在队列中，实际=%+v", q)
	}
	if !tc.CancelTask(rel.String()) {
		t.Fatalf("第二个异步任务应可被正常取消（说明 controls 未被误删）")
	}
	close(exec.secondUnblk)
	select {
	case <-secondDone:
	case <-time.After(3 * time.Second):
		t.Fatal("等待第二个异步任务取消收尾超时")
	}
	if rem := tc.ActiveTasks(); len(rem) != 0 {
		t.Fatalf("全部任务结束后活跃队列应为空，实际=%+v", rem)
	}
	if refs := pm.ActiveCount(); refs != 0 {
		t.Fatalf("全部任务结束后路径锁应无泄漏，实际 ActiveCount=%d", refs)
	}
}

// TestAsyncUploadQueuedDifferentSourceSuccessorNotRejected 验证不同源文件（如洗版替旧）阻塞等待同 MediaRelPath
// 前序实传完成时，不会因前序 asyncPaths 晚删而误报「已有进行中的异步上传任务」。
func TestAsyncUploadQueuedDifferentSourceSuccessorNotRejected(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcOld := filepath.Join(tmpDir, "SampleShow.S01E01.1080p.mkv")
	srcNew := filepath.Join(tmpDir, "SampleShow.S01E01.2160p.mkv")
	if err := os.WriteFile(srcOld, []byte("old-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcNew, []byte("new-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := domain.NewMediaRelPath("剧集/SampleShow (2025)/Season 01/SampleShow - S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}

	pm := keylock.NewPathMutex()
	exec := &blockingProgressCloudExec{
		firstStart:  make(chan struct{}),
		firstUnblk:  make(chan struct{}),
		secondStart: make(chan struct{}),
		secondUnblk: make(chan struct{}),
	}
	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		PathMutex:  pm,
		CloudExec:  exec,
		StrmWriter: &realFileStrmWriter{},
		StrmStore:  newReorgMockStrmStore(),
		UploadPolicy: &domain.Cloud115UploadPolicy{
			NonRapidStrategy:   domain.NonRapidDirect,
			CheckInstantUpload: true,
			MaxUploadTasks:     2,
		},
	})
	defer tc.Close()

	firstDone := make(chan struct{})
	out1, err := tc.Execute(ctx, TransferTask{
		Mode:         TransferModeLocalUpload115,
		SrcStorage:   "local",
		SrcPath:      srcOld,
		DestStorage:  "u115",
		StorageSlug:  "u115",
		MediaRelPath: rel,
		AsyncUpload:  true,
		OnAsyncComplete: func(context.Context, *TransferOutcome, error) {
			close(firstDone)
		},
	})
	if err != nil || !out1.Queued {
		t.Fatalf("首个任务入队失败: err=%v out=%+v", err, out1)
	}
	select {
	case <-exec.firstStart:
	case <-time.After(3 * time.Second):
		t.Fatal("等待首个任务开始上传超时")
	}

	secondDone := make(chan struct{})
	secondRes := make(chan struct {
		out *TransferOutcome
		err error
	}, 1)
	go func() {
		o, e := tc.Execute(ctx, TransferTask{
			Mode:         TransferModeLocalUpload115,
			SrcStorage:   "local",
			SrcPath:      srcNew,
			DestStorage:  "u115",
			StorageSlug:  "u115",
			MediaRelPath: rel,
			AsyncUpload:  true,
			OnAsyncComplete: func(context.Context, *TransferOutcome, error) {
				close(secondDone)
			},
		})
		secondRes <- struct {
			out *TransferOutcome
			err error
		}{out: o, err: e}
	}()

	waitForPathMutexRefs(t, pm, rel, 2, 3*time.Second)
	close(exec.firstUnblk)
	select {
	case <-firstDone:
	case <-time.After(3 * time.Second):
		t.Fatal("等待首个任务收尾超时")
	}

	select {
	case res := <-secondRes:
		if res.err != nil || res.out == nil || !res.out.Queued || res.out.Deduplicated {
			t.Fatalf("不同源文件的同路径后继任务不应被误拒或误去重: err=%v out=%+v", res.err, res.out)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("等待不同源文件后继任务入队超时")
	}

	select {
	case <-exec.secondStart:
	case <-time.After(3 * time.Second):
		t.Fatal("等待不同源文件后继任务进入上传超时")
	}
	close(exec.secondUnblk)
	select {
	case <-secondDone:
	case <-time.After(3 * time.Second):
		t.Fatal("等待不同源文件后继任务完成超时")
	}
}

// TestAsyncUploadWaitingRapidStillDeduplicatesConcurrentDuplicate 验证任务处于延迟秒传等待期（不持 PathMutex）时，
// 同源路径重复请求仍正确命中轻量去重，异源路径同目标请求仍被冲突拦截。
func TestAsyncUploadWaitingRapidStillDeduplicatesConcurrentDuplicate(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "DelayDedup.S01E01.mkv")
	srcOther := filepath.Join(tmpDir, "DelayDedup.S01E01.ALT.mkv")
	if err := os.WriteFile(srcFile, []byte("delay-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srcOther, []byte("other-payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, err := domain.NewMediaRelPath("剧集/DelayDedup (2025)/Season 01/DelayDedup - S01E01.mkv")
	if err != nil {
		t.Fatal(err)
	}

	exec := &blockingProgressCloudExec{
		firstStart:  make(chan struct{}),
		firstUnblk:  make(chan struct{}),
		secondStart: make(chan struct{}),
		secondUnblk: make(chan struct{}),
	}
	tc := NewTransferChain(TransferChainDeps{
		Projector: domain.PathProjector{
			LocalRoot: filepath.Join(tmpDir, "local"),
			CloudRoot: "/media",
			StrmRoot:  filepath.Join(tmpDir, "strm"),
		},
		CloudExec:  exec,
		StrmWriter: &realFileStrmWriter{},
		StrmStore:  newReorgMockStrmStore(),
		UploadPolicy: &domain.Cloud115UploadPolicy{
			NonRapidStrategy:     domain.NonRapidDelayThenUpload,
			DelayUploadSeconds:   30,
			InstantCheckInterval: 10,
			InstantCheckCount:    2,
			CheckInstantUpload:   true,
			MaxUploadTasks:       2,
		},
	})
	defer tc.Close()

	firstDone := make(chan struct{})
	out1, err := tc.Execute(ctx, TransferTask{
		Mode:         TransferModeLocalUpload115,
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "u115",
		StorageSlug:  "u115",
		MediaRelPath: rel,
		AsyncUpload:  true,
		OnAsyncComplete: func(context.Context, *TransferOutcome, error) {
			close(firstDone)
		},
	})
	if err != nil || !out1.Queued || out1.Deduplicated || out1.QueueState != "waiting_rapid" {
		t.Fatalf("延迟秒传任务应进入 waiting_rapid 队列: err=%v out=%+v", err, out1)
	}

	dupOut, dupErr := tc.Execute(ctx, TransferTask{
		Mode:         TransferModeLocalUpload115,
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "u115",
		StorageSlug:  "u115",
		MediaRelPath: rel,
		AsyncUpload:  true,
	})
	if dupErr != nil || dupOut == nil || !dupOut.Queued || !dupOut.Deduplicated {
		t.Fatalf("延迟等待期同源重复任务应命中去重: err=%v out=%+v", dupErr, dupOut)
	}

	_, conflictErr := tc.Execute(ctx, TransferTask{
		Mode:         TransferModeLocalUpload115,
		SrcStorage:   "local",
		SrcPath:      srcOther,
		DestStorage:  "u115",
		StorageSlug:  "u115",
		MediaRelPath: rel,
		AsyncUpload:  true,
	})
	if conflictErr == nil || !strings.Contains(conflictErr.Error(), "已有进行中的异步上传任务") {
		t.Fatalf("延迟等待期异源同目标任务应被冲突拦截，实际 err=%v", conflictErr)
	}

	if !tc.CancelTask(rel.String()) {
		t.Fatalf("等待中的延迟秒传任务应可被取消")
	}
	select {
	case <-firstDone:
	case <-time.After(3 * time.Second):
		t.Fatal("等待延迟秒传任务取消收尾超时")
	}
}

// TestHandleIngestEventMatchesDefaultSeasonZeroWithoutSubscribeID 验证无 SubscribeID 入库回消时，
// 存量 Season==0（非显式 SP）的剧集订阅可被 Season==1 入库事件正确匹配并回消。
func TestHandleIngestEventMatchesDefaultSeasonZeroWithoutSubscribeID(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "sub_season0.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	repo := NewDBSubscribeRepository(database)
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:         "无季号默认第一季番剧",
		Year:         "2025",
		Type:         domain.MediaTypeTV,
		TMDBID:       334455,
		Season:       0,
		TotalEpisode: 12,
		LackEpisode:  12,
		State:        SubscribeStateRunning,
	})
	if err != nil || subID <= 0 {
		t.Fatalf("创建订阅失败: id=%d err=%v", subID, err)
	}

	sc := NewSubscribeChain(SubscribeChainDeps{Repo: repo})
	if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		TransferID: 9001,
		TMDBID:     334455,
		Season:     1,
		Episodes:   []int{1, 2},
	}); err != nil {
		t.Fatalf("HandleIngestEvent 失败: %v", err)
	}

	updated, err := repo.GetSubscribe(ctx, subID)
	if err != nil || updated == nil {
		t.Fatalf("回读订阅失败: %v", err)
	}
	if updated.LackEpisode != 10 {
		t.Fatalf("期望回消 2 集后 LackEpisode=10，实际=%d（说明 Season==0 订阅未命中回消）", updated.LackEpisode)
	}
}
