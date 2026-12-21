package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type parityP1DResumeExec struct {
	uploadStarted chan struct{}
	uploadCache   *api.DBUploadCacheStore
	resumeKey     string
	resumePayload []byte
	savedBeforeCl atomic.Bool
}

func (e *parityP1DResumeExec) UploadToCloud(ctx context.Context, storageSlug, localSrc, cloudDest string) (*chain.CloudUploadResult, error) {
	return e.UploadToCloudWithOptions(ctx, storageSlug, localSrc, cloudDest, chain.CloudUploadOptions{})
}

func (e *parityP1DResumeExec) UploadToCloudWithOptions(ctx context.Context, _, _, _ string, opts chain.CloudUploadOptions) (*chain.CloudUploadResult, error) {
	if opts.RapidOnly {
		return &chain.CloudUploadResult{Rapid: false, NeedUpload: true}, nil
	}
	select {
	case e.uploadStarted <- struct{}{}:
	default:
	}
	<-ctx.Done()
	// 收到取消信号后回写 115 分片续传断点至 UploadCache（此时 UploadCache 绝不能已关闭）
	time.Sleep(35 * time.Millisecond)
	if err := e.uploadCache.Set(e.resumeKey, e.resumePayload, time.Hour); err == nil {
		e.savedBeforeCl.Store(true)
	}
	return nil, ctx.Err()
}

func (e *parityP1DResumeExec) RenameCloudFile(_ context.Context, _, _, _ string) error {
	return errors.New("not implemented")
}

func (e *parityP1DResumeExec) MoveCloudFile(_ context.Context, _, _, _ string) (*chain.CloudUploadResult, error) {
	return nil, errors.New("not implemented")
}

func TestParityP1DAppShutdownStep3WaitsUploadBeforeClosingUploadCache(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "step3_shutdown.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	uploadCache := api.NewDBUploadCacheStore(ctx, database, nil)
	srcFile := filepath.Join(tmpDir, "Sample.Film.2026.mkv")
	if err := os.WriteFile(srcFile, []byte("sample-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	const resumeKey = "resume_p1d_test_001"
	resumeVal := []byte(`{"upload_id":"u-p1d-001","parts":[1,2,3]}`)
	uploadStarted := make(chan struct{}, 1)
	exec := &parityP1DResumeExec{
		uploadStarted: uploadStarted,
		uploadCache:   uploadCache,
		resumeKey:     resumeKey,
		resumePayload: resumeVal,
	}

	pol := domain.Cloud115UploadPolicy{
		CheckInstantUpload: true,
		NonRapidStrategy:   domain.NonRapidDirect,
		MaxUploadTasks:     1,
	}
	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:            domain.PathProjector{LocalRoot: filepath.Join(tmpDir, "media"), CloudRoot: "/media", StrmRoot: filepath.Join(tmpDir, "strm")},
		CloudExec:            exec,
		StrmStore:            database,
		HistoryStore:         chain.NewDBTransferHistoryStore(database),
		UploadPolicy:         &pol,
		ShutdownGraceTimeout: 70 * time.Millisecond,
	})

	rel, _ := domain.NewMediaRelPath("Movies/Sample Film (2026)/Sample Film (2026).mkv")
	var asyncCallbackDone atomic.Bool
	out, err := tc.Execute(ctx, chain.TransferTask{
		SrcStorage:   "local",
		SrcPath:      srcFile,
		DestStorage:  "u115",
		MediaRelPath: rel,
		Mode:         chain.TransferModeLocalUpload115,
		FileSize:     12,
		AsyncUpload:  true,
		Media:        &domain.MediaInfo{Type: domain.MediaTypeMovie, Title: "Sample Film"},
		OnAsyncComplete: func(cbCtx context.Context, _ *chain.TransferOutcome, _ error) {
			// 验证 OnAsyncComplete 在 DB 关闭前安全运行
			_, _, _ = database.GetConfig(cbCtx, "probe_key")
			asyncCallbackDone.Store(true)
		},
	})
	if err != nil || out == nil || !out.Queued {
		t.Fatalf("预期进入异步上传队列，实际 out=%+v err=%v", out, err)
	}
	<-uploadStarted

	app := &App{
		DB:            database,
		TransferChain: tc,
		UploadCache:   uploadCache,
	}
	steps := app.ShutdownStepsFor(nil)
	step3Ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if err := steps.Save115Resume(step3Ctx); err != nil {
		t.Fatalf("Step 3 优雅停机不应报错，实际: %v", err)
	}

	if !exec.savedBeforeCl.Load() {
		t.Fatalf("异步上传应在 UploadCache.Close 之前成功写入分片断点")
	}
	if !asyncCallbackDone.Load() {
		t.Fatalf("Step 3 返回前 OnAsyncComplete 必须已完成")
	}

	// 重新从 DB 加载 UploadCache，确认刚刚在停机取消瞬间保存的分片断点已真实持久化落库
	reloaded := api.NewDBUploadCacheStore(ctx, database, nil)
	got, ok := reloaded.Get(resumeKey)
	if !ok || string(got) != string(resumeVal) {
		t.Fatalf("持久化断点丢失: ok=%v got=%q want=%q", ok, string(got), string(resumeVal))
	}
}

func TestParityP1DAppShutdownStep5DrainsEventBusBeforeUnsubAndClose(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	logMgr, err := logging.NewManager(logging.Config{LogDir: filepath.Join(tmpDir, "logs"), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	bus := eventbus.New(16)

	var (
		sub1ConsumedAt atomic.Int64
		sub2ConsumedAt atomic.Int64
		unsubCalledAt  atomic.Int64
		subUnbindAt    atomic.Int64
	)

	unsub1 := bus.Subscribe(domain.EventTransferComplete, func(evCtx context.Context, _ domain.Event) {
		time.Sleep(80 * time.Millisecond)
		sub1ConsumedAt.Store(time.Now().UnixNano())
		bus.Publish(evCtx, domain.EventSubscribeComplete, "verified")
	})
	unsub2 := bus.Subscribe(domain.EventSubscribeComplete, func(_ context.Context, _ domain.Event) {
		time.Sleep(40 * time.Millisecond)
		sub2ConsumedAt.Store(time.Now().UnixNano())
	})

	app := &App{
		Bus:  bus,
		Logs: logMgr,
		EventUnsubs: []func(){
			func() {
				unsubCalledAt.Store(time.Now().UnixNano())
				unsub1()
				unsub2()
			},
		},
		SubUnbind: func() {
			subUnbindAt.Store(time.Now().UnixNano())
		},
	}

	// 发布在途事件后立刻触发 Step 5 停机
	bus.Publish(ctx, domain.EventTransferComplete, "ep1")

	steps := app.ShutdownStepsFor(nil)
	step5Ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	if err := steps.DrainLogsAndBus(step5Ctx); err != nil {
		t.Fatalf("Step 5 排空事件总线与日志不应报错，实际: %v", err)
	}

	t1 := sub1ConsumedAt.Load()
	t2 := sub2ConsumedAt.Load()
	tu := unsubCalledAt.Load()
	ts := subUnbindAt.Load()
	if t1 == 0 || t2 == 0 {
		t.Fatalf("停机前已发布事件与链式派生事件必须全部被活跃订阅者消费: t1=%d t2=%d", t1, t2)
	}
	if tu == 0 || ts == 0 {
		t.Fatalf("事件排空后仍必须执行 EventUnsubs 与 SubUnbind: tu=%d ts=%d", tu, ts)
	}
	if t2 > tu || t2 > ts {
		t.Fatalf("必须先等 Bus.WaitIdle 消费完毕再解绑订阅: t2=%d unsub=%d subUnbind=%d", t2, tu, ts)
	}
}

func TestParityP1DAppShutdownStep5StuckSubscriberBoundedByTimeout(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	logMgr, err := logging.NewManager(logging.Config{LogDir: filepath.Join(tmpDir, "logs"), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	bus := eventbus.New(16)

	started := make(chan struct{}, 1)
	var unsubRan atomic.Bool
	unsubStuck := bus.Subscribe(domain.EventTransferComplete, func(evCtx context.Context, _ domain.Event) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-evCtx.Done()
	})

	app := &App{
		Bus:  bus,
		Logs: logMgr,
		EventUnsubs: []func(){
			func() {
				unsubRan.Store(true)
				unsubStuck()
			},
		},
	}

	bus.Publish(ctx, domain.EventTransferComplete, "stuck")
	<-started

	steps := app.ShutdownStepsFor(nil)
	start := time.Now()
	step5Ctx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	err = steps.DrainLogsAndBus(step5Ctx)
	elapsed := time.Since(start)

	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("卡死订阅者触发 Step 5 排空超时应返回 DeadlineExceeded 警告，实际: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Step 5 未受超时兜底，耗时过长: %v", elapsed)
	}
	if !unsubRan.Load() {
		t.Fatalf("WaitIdle 超时后仍必须继续执行解绑与下游关闭清理")
	}
}
