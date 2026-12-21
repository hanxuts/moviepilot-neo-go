package eventbus_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
)

func TestParityP1DWaitIdleWaitsForInFlightAndChainedPublish(t *testing.T) {
	bus := eventbus.New(16)
	defer bus.Close()

	var (
		fastCount   atomic.Int64
		slowCount   atomic.Int64
		chainStage2 atomic.Int64
		chainStage3 atomic.Int64
	)

	// 快订阅者 + 慢订阅者同听 TransferComplete，验证不会因快订阅者提前完成导致 WaitIdle 误判空闲
	unsubFast := bus.Subscribe(domain.EventTransferComplete, func(_ context.Context, _ domain.Event) {
		fastCount.Add(1)
	})
	defer unsubFast()

	unsubSlow := bus.Subscribe(domain.EventTransferComplete, func(ctx context.Context, ev domain.Event) {
		time.Sleep(15 * time.Millisecond)
		slowCount.Add(1)
		// 链式再发布订阅完成事件
		bus.Publish(ctx, domain.EventSubscribeComplete, ev.Payload)
	})
	defer unsubSlow()

	unsubStage2 := bus.Subscribe(domain.EventSubscribeComplete, func(ctx context.Context, ev domain.Event) {
		time.Sleep(10 * time.Millisecond)
		chainStage2.Add(1)
		// 再派发媒体服刷新联动事件
		bus.Publish(ctx, domain.EventMediaServerRefresh, ev.Payload)
	})
	defer unsubStage2()

	unsubStage3 := bus.Subscribe(domain.EventMediaServerRefresh, func(_ context.Context, _ domain.Event) {
		time.Sleep(5 * time.Millisecond)
		chainStage3.Add(1)
	})
	defer unsubStage3()

	const total = 20
	var pubWG sync.WaitGroup
	for g := 0; g < 4; g++ {
		pubWG.Add(1)
		go func(worker int) {
			defer pubWG.Done()
			for i := 0; i < total/4; i++ {
				bus.Publish(context.Background(), domain.EventTransferComplete, worker*100+i)
			}
		}(g)
	}
	pubWG.Wait()

	// 在事件仍在处理时并发发起多个 WaitIdle 调用，必须全部等到链式事件消费完毕才返回
	var waitWG sync.WaitGroup
	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		waitWG.Add(1)
		go func() {
			defer waitWG.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			errs <- bus.WaitIdle(ctx)
		}()
	}
	waitWG.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("WaitIdle 预期成功等待全部在途与链式事件完成，实际错误: %v", err)
		}
	}

	if got := fastCount.Load(); got != total {
		t.Fatalf("快订阅者应消费 %d 条，实际 %d", total, got)
	}
	if got := slowCount.Load(); got != total {
		t.Fatalf("慢订阅者应消费 %d 条，实际 %d", total, got)
	}
	if got := chainStage2.Load(); got != total {
		t.Fatalf("二跳链式订阅者应消费 %d 条，实际 %d", total, got)
	}
	if got := chainStage3.Load(); got != total {
		t.Fatalf("三跳链式订阅者应消费 %d 条，实际 %d", total, got)
	}
	if pending := bus.PendingCount(); pending != 0 {
		t.Fatalf("WaitIdle 返回后 PendingCount 应为 0，实际 %d", pending)
	}
}

func TestParityP1DWaitIdleRespectsContextTimeoutWhenHandlerStuck(t *testing.T) {
	bus := eventbus.New(16)
	started := make(chan struct{}, 1)
	exited := make(chan struct{}, 1)

	unsub := bus.Subscribe(domain.EventTransferComplete, func(ctx context.Context, _ domain.Event) {
		select {
		case started <- struct{}{}:
		default:
		}
		// 模拟处理器卡死直到订阅取消
		<-ctx.Done()
		select {
		case exited <- struct{}{}:
		default:
		}
	})

	bus.Publish(context.Background(), domain.EventTransferComplete, "stuck-item")
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatalf("卡死订阅者未按预期启动")
	}

	drainCtx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := bus.WaitIdle(drainCtx)
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("卡死处理器场景下 WaitIdle 应返回 DeadlineExceeded，实际: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("WaitIdle 未受超时兜底，耗时过长: %v", elapsed)
	}

	// 超时后解绑并关闭总线应干净取消卡死处理器并退出，无 goroutine 泄漏
	unsub()
	bus.Close()
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatalf("解绑后卡死处理器未退出")
	}
}

func TestParityP1DWaitIdleConcurrentUnsubscribeAndNilCtx(t *testing.T) {
	bus := eventbus.New(16)
	defer bus.Close()

	// nil ctx 空总线不应 panic
	if err := bus.WaitIdle(nil); err != nil {
		t.Fatalf("空总线 WaitIdle(nil) 预期 nil，实际: %v", err)
	}

	blockFirst := make(chan struct{})
	entered := make(chan struct{}, 1)
	unsub := bus.Subscribe(domain.EventTransferComplete, func(_ context.Context, _ domain.Event) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-blockFirst
	})

	for i := 0; i < 10; i++ {
		bus.Publish(context.Background(), domain.EventTransferComplete, i)
	}
	<-entered

	waitDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		waitDone <- bus.WaitIdle(ctx)
	}()

	// 放行第一条并同时解绑剩余队列中的 9 条，pending 必须精确扣减归零
	go func() {
		time.Sleep(30 * time.Millisecond)
		close(blockFirst)
		unsub()
	}()

	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("并发解绑后 WaitIdle 应正常返回 nil，实际: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("并发解绑导致 WaitIdle 永久挂起")
	}
	if got := bus.PendingCount(); got != 0 {
		t.Fatalf("并发解绑后 PendingCount 应归零，实际 %d", got)
	}
}
