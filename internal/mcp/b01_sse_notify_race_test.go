package mcp

import (
	"sync"
	"testing"
)

// TestB01_NotifyToolsListChangedConcurrentUnsubscribeNoPanic 验证 B-01：
// NotifyToolsListChanged 与 SSE 客户端并发 SubscribeNotifications/unsubscribe 交叉执行（>=200 次）时，
// 持读锁内非阻塞发送与写锁关闭严格互斥，绝不触发 send on closed channel panic 或 data race。
func TestB01_NotifyToolsListChangedConcurrentUnsubscribeNoPanic(t *testing.T) {
	srv := NewServer(nil, nil)

	// 保持一个稳定存活订阅者，验证广播仍可正常送达未断开客户端
	steadyCh, steadyUnsub := srv.SubscribeNotifications()
	defer steadyUnsub()

	const iterations = 300
	var wg sync.WaitGroup

	// 并发高频广播者
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				srv.NotifyToolsListChanged()
			}
		}()
	}

	// 并发高频订阅并立即断开（关闭 channel）
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				ch, unsub := srv.SubscribeNotifications()
				// 并发尝试读一帧或直接关闭
				select {
				case <-ch:
				default:
				}
				unsub()
				// 幂等二次取消也必须安全
				unsub()
			}
		}()
	}

	// 持续排空稳定订阅者，防止缓冲写满
	stopDrain := make(chan struct{})
	var drained int
	var drainWG sync.WaitGroup
	drainWG.Add(1)
	go func() {
		defer drainWG.Done()
		for {
			select {
			case frame, ok := <-steadyCh:
				if !ok {
					return
				}
				if frame != "" {
					drained++
				}
			case <-stopDrain:
				return
			}
		}
	}()

	wg.Wait()
	close(stopDrain)
	drainWG.Wait()

	if got := srv.ToolsListVersion(); got != uint64(4*iterations) {
		t.Fatalf("期望 ToolsListVersion=%d，实际=%d", 4*iterations, got)
	}
	if drained == 0 {
		t.Fatalf("稳定存活订阅者应至少收到 1 帧 tools/list_changed 通知")
	}
}
