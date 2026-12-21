package mediaproxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBug081_SanitizeUpstreamURLAndControllerStatus 验证 upstream_url userinfo 与敏感 query 绝不在 Status 中泄露。
func TestBug081_SanitizeUpstreamURLAndControllerStatus(t *testing.T) {
	raw := "http://admin:SuperSecretPass@127.0.0.1:8096/emby?api_key=RAW_KEY&token=TOK&keep=1"
	sanitized := SanitizeUpstreamURL(raw)
	if strings.Contains(sanitized, "admin") || strings.Contains(sanitized, "SuperSecretPass") ||
		strings.Contains(sanitized, "RAW_KEY") || strings.Contains(sanitized, "TOK") {
		t.Fatalf("SanitizeUpstreamURL 仍含敏感凭据: %q", sanitized)
	}
	if !strings.Contains(sanitized, "127.0.0.1:8096/emby") || !strings.Contains(sanitized, "keep=1") {
		t.Fatalf("SanitizeUpstreamURL 过度破坏非敏感部分: %q", sanitized)
	}

	ctrl := NewController(ControllerDeps{})
	err := ctrl.Start(context.Background(), Config{
		ListenAddr:  "127.0.0.1:0",
		ServerType:  "emby",
		UpstreamURL: raw,
	})
	if err != nil {
		t.Fatalf("Controller.Start 失败: %v", err)
	}
	defer func() { _ = ctrl.Stop(context.Background()) }()

	st := ctrl.Status()
	up, _ := st["upstream_url"].(string)
	if strings.Contains(up, "SuperSecretPass") || strings.Contains(up, "RAW_KEY") {
		t.Fatalf("Controller.Status 泄露 upstream_url 凭据: %q", up)
	}
}

// TestBug104_PlayingProgressRejectsOversizedBody 验证播放进度请求体超 2MiB 返回 413 且绝不截断转发给上游。
func TestBug104_PlayingProgressRejectsOversizedBody(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()

	proxy, err := NewProxy(Config{
		ServerType:        "emby",
		UpstreamURL:       upstream.URL,
		PrewarmOnProgress: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	oversized := bytes.Repeat([]byte("a"), maxPlayingProgressBodyBytes+16)
	req := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing/Progress", bytes.NewReader(oversized))
	rw := httptest.NewRecorder()
	proxy.ServeHTTP(rw, req)

	if rw.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超过 2MiB 的进度上报应返回 413，实际=%d", rw.Code)
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("超限请求不应被截断转发至上游，实际 hits=%d", upstreamHits.Load())
	}

	// 合法体积正常透传
	smallReq := httptest.NewRequest(http.MethodPost, "/emby/Sessions/Playing/Progress", strings.NewReader(`{"ItemId":"1","PositionTicks":10}`))
	rw2 := httptest.NewRecorder()
	proxy.ServeHTTP(rw2, smallReq)
	if rw2.Code != http.StatusNoContent || upstreamHits.Load() != 1 {
		t.Fatalf("合法进度请求应透传返回 204，实际 code=%d hits=%d", rw2.Code, upstreamHits.Load())
	}
}

type bug135StubResolver struct {
	calls atomic.Int32
}

func (r *bug135StubResolver) GuardState(context.Context, string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

func (r *bug135StubResolver) PrewarmDirectLink(context.Context, domain.CloudLinkRequest) error {
	return nil
}

func (r *bug135StubResolver) ResolveDirectLink(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	r.calls.Add(1)
	return &domain.CloudDirectLink{
		URL:       "https://cdn.example.com/" + req.PickCode,
		ExpiresAt: time.Now().Add(10 * time.Minute),
	}, nil
}

// TestBug135_UnknownMediaSourceIDDoesNotFallbackToOtherVersion 验证未知/过期非空 MediaSourceId 严禁串播另一版本。
func TestBug135_UnknownMediaSourceIDDoesNotFallbackToOtherVersion(t *testing.T) {
	var upstreamHits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer upstream.Close()

	resolver := &bug135StubResolver{}
	proxy, err := NewProxy(Config{
		ServerType:    "emby",
		UpstreamURL:   upstream.URL,
		CloudResolver: resolver,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()

	proxy.saveSourceMapping(itemSourceMapping{
		ItemID:        "item-1",
		MediaSourceID: "source-a",
		StorageSlug:   "u115",
		PickCode:      "pick-A",
		UpdatedAt:     time.Now(),
	})
	proxy.saveSourceMapping(itemSourceMapping{
		ItemID:        "item-1",
		MediaSourceID: "source-b",
		StorageSlug:   "u115",
		PickCode:      "pick-B",
		UpdatedAt:     time.Now(),
	})

	proxy.recordVerifiedEmbyToken("tok-bug135-verified")

	// 1. 携带不存在的非空 MediaSourceId -> 不得命中 byItemFirst 串播 pick-B，必须回源上游
	reqStale := httptest.NewRequest(http.MethodGet, "/emby/Videos/item-1/stream.mkv?MediaSourceId=stale-source-id&api_key=tok-bug135-verified", nil)
	rwStale := httptest.NewRecorder()
	proxy.ServeHTTP(rwStale, reqStale)
	if rwStale.Code == http.StatusFound || strings.Contains(rwStale.Header().Get("Location"), "pick-B") || strings.Contains(rwStale.Header().Get("Location"), "pick-A") {
		t.Fatalf("未知 MediaSourceId 不得串播其他版本: code=%d loc=%q", rwStale.Code, rwStale.Header().Get("Location"))
	}
	if upstreamHits.Load() != 1 || resolver.calls.Load() != 0 {
		t.Fatalf("期望回源上游且不触发云盘解析: upstreamHits=%d resolverCalls=%d", upstreamHits.Load(), resolver.calls.Load())
	}

	// 2. 精确 MediaSourceId 正常命中
	reqA := httptest.NewRequest(http.MethodGet, "/emby/Videos/item-1/stream.mkv?MediaSourceId=source-a&api_key=tok-bug135-verified", nil)
	rwA := httptest.NewRecorder()
	proxy.ServeHTTP(rwA, reqA)
	if rwA.Code != http.StatusFound || !strings.Contains(rwA.Header().Get("Location"), "pick-A") {
		t.Fatalf("精确 MediaSourceId 应 302 至 pick-A，实际 code=%d loc=%q", rwA.Code, rwA.Header().Get("Location"))
	}

	// 3. 空 MediaSourceId 允许回退默认版本
	reqEmpty := httptest.NewRequest(http.MethodGet, "/emby/Videos/item-1/stream.mkv?api_key=tok-bug135-verified", nil)
	rwEmpty := httptest.NewRecorder()
	proxy.ServeHTTP(rwEmpty, reqEmpty)
	if rwEmpty.Code != http.StatusFound {
		t.Fatalf("空 MediaSourceId 应允许回退默认版本 302，实际 code=%d", rwEmpty.Code)
	}
}

// TestBug148_ValidateIPBucketModeRejectsInvalid 验证 ValidateConfig 与 NewProxy 严格校验 ip_bucket_mode。
func TestBug148_ValidateIPBucketModeRejectsInvalid(t *testing.T) {
	badCfg := Config{
		ServerType:   "emby",
		ListenAddr:   "127.0.0.1:8097",
		UpstreamURL:  "http://127.0.0.1:8096",
		IPBucketMode: IPBucketMode("BT4C_INVALID"),
	}
	if err := ValidateConfig(badCfg, true, true); err == nil {
		t.Fatalf("ValidateConfig 应拒绝非法 ip_bucket_mode")
	}
	if _, err := NewProxy(badCfg); err == nil {
		t.Fatalf("NewProxy 应拒绝非法 ip_bucket_mode")
	}

	for _, valid := range []IPBucketMode{"", IPBucketServerEgress, IPBucketClientIP} {
		cfg := badCfg
		cfg.IPBucketMode = valid
		if err := ValidateConfig(cfg, true, true); err != nil {
			t.Fatalf("合法 ip_bucket_mode=%q 不应报错: %v", valid, err)
		}
	}
}
