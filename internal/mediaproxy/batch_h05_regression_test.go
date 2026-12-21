package mediaproxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBatchH05_LOOP1_02_LinkCacheClearInvalidatesInFlightCoalescing 验证 LOOP1-02：
// 在途请求 A 阻塞期间调用 Clear()，随后新请求 B 到达时绝不可折叠复用到旧在途 flight，
// 必须开启新 flight 重新解析（coalesced=false, calls=2），且并发 Clear/GetOrResolve 零竞态零死锁。
func TestBatchH05_LOOP1_02_LinkCacheClearInvalidatesInFlightCoalescing(t *testing.T) {
	ctx := context.Background()
	firstStarted := make(chan struct{}, 1)
	firstRelease := make(chan struct{})
	var calls atomic.Int32

	resolver := &stubCloudResolver{
		fn: func(_ context.Context, _ domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			n := calls.Add(1)
			if n == 1 {
				select {
				case firstStarted <- struct{}{}:
				default:
				}
				<-firstRelease
				return &domain.CloudDirectLink{
					URL:       "https://cdn.example.test/old-acct-link",
					ExpiresAt: time.Now().Add(30 * time.Minute),
				}, nil
			}
			return &domain.CloudDirectLink{
				URL:       "https://cdn.example.test/new-acct-link",
				ExpiresAt: time.Now().Add(30 * time.Minute),
			}, nil
		},
	}

	lc := NewLinkCache(resolver, IPBucketServerEgress, nil, 120*time.Second, 10*time.Minute, nil)
	req := domain.CloudLinkRequest{
		StorageSlug: "u115",
		PickCode:    "pc_loop1_02",
		UserAgent:   "DemoPlayer/1.0",
	}

	type res struct {
		link *domain.CloudDirectLink
		hit  bool
		err  error
	}
	doneA := make(chan res, 1)
	go func() {
		link, hit, err := lc.GetOrResolve(ctx, req, "egress")
		doneA <- res{link: link, hit: hit, err: err}
	}()

	select {
	case <-firstStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("请求 A 未进入 resolver")
	}

	// 清空缓存：必须同时解绑/失效在途 flights
	lc.Clear()

	// 在 A 仍未放行时发起新请求 B：绝不可折叠到旧 flight
	linkB, coalescedB, errB := lc.GetOrResolve(ctx, req, "egress")
	if errB != nil || linkB == nil {
		t.Fatalf("Clear 后请求 B 解析失败: err=%v link=%+v", errB, linkB)
	}
	if coalescedB {
		t.Fatalf("Clear 后请求 B 不应折叠复用旧在途 flight")
	}
	if linkB.URL != "https://cdn.example.test/new-acct-link" {
		t.Fatalf("Clear 后请求 B 应获得新账号直链，实际=%q", linkB.URL)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("期望触发 2 次独立解析，实际 calls=%d", got)
	}

	// 放行旧请求 A：仅返回给 A 自身，不得覆盖 B 写入的新缓存
	close(firstRelease)
	resA := <-doneA
	if resA.err != nil || resA.link == nil || resA.link.URL != "https://cdn.example.test/old-acct-link" {
		t.Fatalf("旧在途请求 A 返回异常: %+v", resA)
	}

	linkC, hitC, errC := lc.GetOrResolve(ctx, req, "egress")
	if errC != nil || !hitC || linkC == nil || linkC.URL != "https://cdn.example.test/new-acct-link" {
		t.Fatalf("后续请求 C 应命中新缓存，实际 hit=%v err=%v link=%+v", hitC, errC, linkC)
	}

	// 并发压力校验（验证 flightMu -> mu 锁序无死锁、无竞态）
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_, _, _ = lc.GetOrResolve(ctx, req, "egress")
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				lc.Clear()
			}
		}()
	}
	wg.Wait()
}

// TestBatchH05_LOOP8_06_StreamEndpointRejectsForgedNeoSigAndUnauthCacheBypass 验证 LOOP8-06：
// 1. 即使已预热内存 itemSourceMapping 缓存，显式携带伪造或跨 item/跨 MediaSource 的 neo_sig 必须跳过通道 2/3 回源上游鉴权；
// 2. 无 neo_sig 时，匿名请求或伪造未验证 token 严禁命中通道 2/3 直接返回 302 直链或 HEAD 200 文件大小；
// 3. 经上游 Emby 鉴权通过（200 OK）的合法 token 携带在通道 2 请求中可正常秒回 302 / HEAD 200；
// 4. 即使同时携带合法 token，只要显式附带伪造 neo_sig 仍必须回源鉴权。
func TestBatchH05_LOOP8_06_StreamEndpointRejectsForgedNeoSigAndUnauthCacheBypass(t *testing.T) {
	const validEmbyToken = "tok-emby-verified-demo"
	const secret = "loop8-06-signing-secret"

	var upstreamStreamAuthHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/emby/Items/8001/PlaybackInfo":
			if extractEmbyAuthToken(r) != validEmbyToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"MediaSources": []map[string]any{
					{"Id": "ms_4k", "Path": "/strm/Movies/Secret4K.strm", "SupportsDirectPlay": true},
				},
			})
		default:
			upstreamStreamAuthHits.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("unauthorized"))
		}
	}))
	defer upstream.Close()

	store := newStubStrmStore()
	_ = store.UpsertStrmRecord(context.Background(), &domain.StrmRecord{
		StrmPath:     "/strm/Movies/Secret4K.strm",
		MediaRelPath: "Movies/Secret4K.mkv",
		StorageSlug:  "u115",
		PickCode:     "pc_secret_4k",
		FileSize:     9_876_543_210,
	})
	reader := &stubMediaReader{
		itemMeta: map[string]*domain.MediaServerItemMeta{
			"8001": {ItemID: "8001", MediaSourceID: "ms_4k", Path: "/strm/Movies/Secret4K.strm"},
		},
	}
	resolver := &stubCloudResolver{
		fn: func(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
			return &domain.CloudDirectLink{
				URL:       "https://cdn.example.test/secret/" + req.PickCode,
				ExpiresAt: time.Now().Add(10 * time.Minute),
			}, nil
		},
	}

	proxy, err := NewProxy(Config{
		ServerName:    "emby-demo",
		ServerType:    "emby",
		UpstreamURL:   upstream.URL,
		SigningSecret: secret,
		StrmStore:     store,
		MediaReader:   reader,
		CloudResolver: resolver,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	// 预热通道 2 内存映射缓存
	proxy.saveSourceMapping(itemSourceMapping{
		ItemID:        "8001",
		MediaSourceID: "ms_4k",
		StorageSlug:   "u115",
		PickCode:      "pc_secret_4k",
		FileSize:      9_876_543_210,
		Container:     "mkv",
		IsPrimary:     true,
		UpdatedAt:     time.Now(),
	})

	// 1. 显式伪造 neo_sig -> GET 与 HEAD 均必须回源 401，绝不走缓存返回 302 / HEAD 200
	rwForgedGet := httptest.NewRecorder()
	proxy.ServeHTTP(rwForgedGet, httptest.NewRequest(http.MethodGet, "/emby/Videos/8001/stream.mkv?neo_sig=forged.bad", nil))
	if rwForgedGet.Code != http.StatusUnauthorized || rwForgedGet.Header().Get("Location") != "" {
		t.Fatalf("伪造 neo_sig GET 应回源 401，实际 code=%d loc=%q", rwForgedGet.Code, rwForgedGet.Header().Get("Location"))
	}

	rwForgedHead := httptest.NewRecorder()
	proxy.ServeHTTP(rwForgedHead, httptest.NewRequest(http.MethodHead, "/emby/Videos/8001/stream.mkv?neo_sig=forged.bad", nil))
	if rwForgedHead.Code != http.StatusUnauthorized || rwForgedHead.Header().Get("Content-Length") == "9876543210" {
		t.Fatalf("伪造 neo_sig HEAD 应回源 401 且不得泄露大小，实际 code=%d cl=%q", rwForgedHead.Code, rwForgedHead.Header().Get("Content-Length"))
	}

	// 2. 跨 ItemID 复放合法 neo_sig（目标 8001 已在缓存中）-> 必须回源 401
	sigOtherItem, err := SignNeoSig(secret, NeoSigPayload{
		ItemID:        "9999",
		MediaSourceID: "ms_4k",
		StorageSlug:   "u115",
		PickCode:      "pc_other",
		ExpiresAt:     time.Now().Add(time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}
	rwCrossItem := httptest.NewRecorder()
	proxy.ServeHTTP(rwCrossItem, httptest.NewRequest(http.MethodGet, "/emby/Videos/8001/stream.mkv?neo_sig="+sigOtherItem, nil))
	if rwCrossItem.Code != http.StatusUnauthorized {
		t.Fatalf("跨 ItemID neo_sig 即使目标已缓存也必须回源 401，实际 code=%d", rwCrossItem.Code)
	}

	// 3. 完全匿名无 neo_sig 无 token -> GET 与 HEAD 均必须回源 401
	rwAnonGet := httptest.NewRecorder()
	proxy.ServeHTTP(rwAnonGet, httptest.NewRequest(http.MethodGet, "/emby/Videos/8001/stream.mkv", nil))
	if rwAnonGet.Code != http.StatusUnauthorized {
		t.Fatalf("匿名 GET 不得绕过鉴权，实际 code=%d loc=%q", rwAnonGet.Code, rwAnonGet.Header().Get("Location"))
	}
	rwAnonHead := httptest.NewRecorder()
	proxy.ServeHTTP(rwAnonHead, httptest.NewRequest(http.MethodHead, "/emby/Videos/8001/stream.mkv", nil))
	if rwAnonHead.Code != http.StatusUnauthorized {
		t.Fatalf("匿名 HEAD 不得泄露文件大小，实际 code=%d cl=%q", rwAnonHead.Code, rwAnonHead.Header().Get("Content-Length"))
	}

	// 4. 伪造未经上游认证的 api_key -> 必须回源 401
	rwFakeKey := httptest.NewRecorder()
	proxy.ServeHTTP(rwFakeKey, httptest.NewRequest(http.MethodGet, "/emby/Videos/8001/stream.mkv?api_key=fake-never-verified", nil))
	if rwFakeKey.Code != http.StatusUnauthorized {
		t.Fatalf("未验证 api_key 不得命中通道 2，实际 code=%d loc=%q", rwFakeKey.Code, rwFakeKey.Header().Get("Location"))
	}
	if resolver.calls.Load() != 0 {
		t.Fatalf("所有非法/未授权请求均不应调用云盘直链解析，calls=%d", resolver.calls.Load())
	}

	// 5. 合法用户先完成上游 PlaybackInfo 鉴权（200 OK）后，通道 2 携带该 token 的 GET/HEAD 正常极速响应
	pbReq := httptest.NewRequest(http.MethodGet, "/emby/Items/8001/PlaybackInfo?api_key="+validEmbyToken, nil)
	pbRW := httptest.NewRecorder()
	proxy.ServeHTTP(pbRW, pbReq)
	if pbRW.Code != http.StatusOK {
		t.Fatalf("合法 PlaybackInfo 期望 200，实际=%d", pbRW.Code)
	}

	rwAuthHead := httptest.NewRecorder()
	proxy.ServeHTTP(rwAuthHead, httptest.NewRequest(http.MethodHead, "/emby/Videos/8001/stream.mkv?MediaSourceId=ms_4k&api_key="+validEmbyToken, nil))
	if rwAuthHead.Code != http.StatusOK || rwAuthHead.Header().Get("Content-Length") != "9876543210" {
		t.Fatalf("已验证 token 的 HEAD 应秒回 200 与精确大小，实际 code=%d cl=%q", rwAuthHead.Code, rwAuthHead.Header().Get("Content-Length"))
	}

	rwAuthGet := httptest.NewRecorder()
	proxy.ServeHTTP(rwAuthGet, httptest.NewRequest(http.MethodGet, "/emby/Videos/8001/stream.mkv?MediaSourceId=ms_4k&api_key="+validEmbyToken, nil))
	if rwAuthGet.Code != http.StatusFound || rwAuthGet.Header().Get("Location") != "https://cdn.example.test/secret/pc_secret_4k" {
		t.Fatalf("已验证 token 的 GET 应 302 命中直链，实际 code=%d loc=%q", rwAuthGet.Code, rwAuthGet.Header().Get("Location"))
	}

	// 6. 即使携带已验证 token，只要显式附带伪造 neo_sig 仍必须回源鉴权
	rwAuthBadSig := httptest.NewRecorder()
	proxy.ServeHTTP(rwAuthBadSig, httptest.NewRequest(http.MethodGet, "/emby/Videos/8001/stream.mkv?api_key="+validEmbyToken+"&neo_sig=forged.bad", nil))
	if rwAuthBadSig.Code != http.StatusUnauthorized {
		t.Fatalf("显式伪造 neo_sig 即便附带 token 也应回源 401，实际 code=%d", rwAuthBadSig.Code)
	}
	if upstreamStreamAuthHits.Load() != 7 {
		t.Fatalf("期望 7 次非法/未授权请求全部回源上游，实际=%d", upstreamStreamAuthHits.Load())
	}
}
