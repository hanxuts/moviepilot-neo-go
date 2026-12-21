package mediaproxy

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestHunt208_LinkCacheInflightResolveDoesNotResurrectAfterClear 验证 HUNT2-08：
// 在途前台 GetOrResolve 阻塞期间调用 lc.Clear()，放行后旧直链仅返回给当次调用方而不写入缓存，
// 后续再次调用 GetOrResolve 必须重新触发 resolver（totalResolverCalls == 2）而非命中清空前的旧直链。
func TestHunt208_LinkCacheInflightResolveDoesNotResurrectAfterClear(t *testing.T) {
	ctx := context.Background()
	firstStarted := make(chan struct{}, 1)
	firstRelease := make(chan struct{})
	var totalResolverCalls atomic.Int32

	resolver := &stubCloudResolver{
		fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			callNum := totalResolverCalls.Add(1)
			if callNum == 1 {
				select {
				case firstStarted <- struct{}{}:
				default:
				}
				<-firstRelease
				return &domain.CloudDirectLink{
					URL:       "https://cdn.example.test/stale-before-clear",
					ExpiresAt: time.Now().Add(30 * time.Minute),
				}, nil
			}
			return &domain.CloudDirectLink{
				URL:       "https://cdn.example.test/fresh-after-clear",
				ExpiresAt: time.Now().Add(30 * time.Minute),
			}, nil
		},
	}

	lc := NewLinkCache(resolver, IPBucketServerEgress, nil, 120*time.Second, 10*time.Minute, nil)
	req := domain.CloudLinkRequest{
		StorageSlug: "u115",
		PickCode:    "pc_hunt208",
		UserAgent:   "TestPlayer/1.0",
	}

	type resolveResult struct {
		link *domain.CloudDirectLink
		hit  bool
		err  error
	}
	firstDone := make(chan resolveResult, 1)
	go func() {
		link, hit, err := lc.GetOrResolve(ctx, req, "egress")
		firstDone <- resolveResult{link: link, hit: hit, err: err}
	}()

	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("首次在途 GetOrResolve 未进入 resolver")
	}

	// 在途解析阻塞期间清空缓存，递增 clearGen
	lc.Clear()
	close(firstRelease)

	r1 := <-firstDone
	if r1.err != nil || r1.link == nil || r1.link.URL != "https://cdn.example.test/stale-before-clear" {
		t.Fatalf("首次在途调用应正常返回当次解析结果，实际=%+v", r1)
	}

	// Clear() 之后再次调用 GetOrResolve：绝不能命中清空前的旧直链，必须重新触发 resolver
	link2, hit2, err2 := lc.GetOrResolve(ctx, req, "egress")
	if err2 != nil || link2 == nil {
		t.Fatalf("第 2 次 GetOrResolve 失败: err=%v link=%+v", err2, link2)
	}
	if hit2 {
		t.Fatalf("HUNT2-08: Clear 后第 2 次调用不得命中旧直链缓存")
	}
	if link2.URL != "https://cdn.example.test/fresh-after-clear" {
		t.Fatalf("HUNT2-08: 期望返回新直链，实际=%q", link2.URL)
	}
	if got := totalResolverCalls.Load(); got != 2 {
		t.Fatalf("HUNT2-08: 期望重新触发 resolver（totalResolverCalls == 2），实际=%d", got)
	}

	// 第 3 次调用应命中代数一致的新直链缓存
	link3, hit3, err3 := lc.GetOrResolve(ctx, req, "egress")
	if err3 != nil || !hit3 || link3 == nil || link3.URL != "https://cdn.example.test/fresh-after-clear" {
		t.Fatalf("新直链应正常写入并命中缓存: hit=%v err=%v link=%+v", hit3, err3, link3)
	}
	if got := totalResolverCalls.Load(); got != 2 {
		t.Fatalf("第 3 次命中缓存后 resolver 调用数应保持为 2，实际=%d", got)
	}
}
