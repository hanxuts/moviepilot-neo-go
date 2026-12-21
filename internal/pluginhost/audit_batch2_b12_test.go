package pluginhost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type b12SpyTransport struct {
	base           http.RoundTripper
	closeIdleCalls atomic.Int32
}

func (t *b12SpyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.base.RoundTrip(req)
}

func (t *b12SpyTransport) CloseIdleConnections() {
	t.closeIdleCalls.Add(1)
}

type b12FakeRuntime struct {
	client      *http.Client
	token       string
	socketPath  string
	stdinClosed atomic.Bool
}

func (r *b12FakeRuntime) Kind() string                 { return "binary" }
func (r *b12FakeRuntime) PID() int                     { return 10001 }
func (r *b12FakeRuntime) PGID() int                    { return 10001 }
func (r *b12FakeRuntime) Client() *http.Client         { return r.client }
func (r *b12FakeRuntime) Transport() http.RoundTripper { return r.client.Transport }
func (r *b12FakeRuntime) SocketPath() string           { return r.socketPath }
func (r *b12FakeRuntime) Token() string                { return r.token }
func (r *b12FakeRuntime) CloseStdin()                  { r.stdinClosed.Store(true) }
func (r *b12FakeRuntime) Kill() {
	if r.client != nil {
		r.client.CloseIdleConnections()
	}
	r.CloseStdin()
}
func (r *b12FakeRuntime) Stop(_ context.Context, _ time.Duration, _ chan error) { r.Kill() }

type b12MemConfigStore struct {
	mu   sync.Mutex
	data map[string]map[string]any
}

func (s *b12MemConfigStore) GetPluginConfig(_ context.Context, pluginID string) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil || s.data[pluginID] == nil {
		return map[string]any{}, nil
	}
	return deepCloneJSONMap(s.data[pluginID]), nil
}

func (s *b12MemConfigStore) SavePluginConfig(_ context.Context, pluginID string, cfg map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		s.data = make(map[string]map[string]any)
	}
	s.data[pluginID] = deepCloneJSONMap(cfg)
	return nil
}

func (s *b12MemConfigStore) DeletePluginConfig(_ context.Context, pluginID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, pluginID)
	return nil
}

func TestB12_SavePluginConfigOpLockGenerationGuardAndCloseIdleConnections(t *testing.T) {
	ctx := context.Background()

	// 1. 验证 binaryRuntime.Kill 与 cleanupAfterExit 均调用 CloseIdleConnections 防止连接泄露
	spyKillTr := &b12SpyTransport{base: http.DefaultTransport}
	binRT := &binaryRuntime{client: &http.Client{Transport: spyKillTr}}
	binRT.Kill()
	if spyKillTr.closeIdleCalls.Load() != 1 {
		t.Fatalf("binaryRuntime.Kill() 必须调用 client.CloseIdleConnections()，实际次数=%d", spyKillTr.closeIdleCalls.Load())
	}

	tmpDir := t.TempDir()
	cfgStore := &b12MemConfigStore{
		data: map[string]map[string]any{
			"demo_ns": {"key": "v1"},
		},
	}
	mgr, err := NewManager(Config{
		PluginsDir: tmpDir,
		ConfigDir:  tmpDir,
		RunDir:     tmpDir,
	}, Capabilities{
		Config: cfgStore,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mgr.Shutdown(context.Background()) })

	spyExitTr := &b12SpyTransport{base: http.DefaultTransport}
	exitRT := &b12FakeRuntime{client: &http.Client{Transport: spyExitTr}, token: "tok-exit"}
	mpExit := &managedPlugin{
		manifest: pluginsdk.Manifest{ID: "demo-exit", StorageNamespace: "demo_exit"},
		state:    StateRunning,
		runtime:  exitRT,
	}
	mgr.cleanupAfterExit(mpExit, nil)
	if spyExitTr.closeIdleCalls.Load() != 1 {
		t.Fatalf("cleanupAfterExit 必须调用 rt.Client().CloseIdleConnections()，实际次数=%d", spyExitTr.closeIdleCalls.Load())
	}

	// 2. 验证 SavePluginConfig 代际校验与 pluginOpLock 串行互斥
	initEntered := make(chan struct{}, 1)
	releaseInit := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_internal/init" {
			select {
			case initEntered <- struct{}{}:
			default:
			}
			<-releaseInit
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(pluginsdk.InitResponse{
				OK:      true,
				Enabled: false, // 旧实例返回 false，绝不能覆写新代际实例的 Enabled=true
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	// 将 http://plugin/... 请求重定向到 httptest.Server
	redirClient := &http.Client{
		Transport: b12RoundTripFunc(func(req *http.Request) (*http.Response, error) {
			clone := req.Clone(req.Context())
			clone.URL.Scheme = "http"
			clone.URL.Host = srv.Listener.Addr().String()
			return http.DefaultTransport.RoundTrip(clone)
		}),
	}

	oldRT := &b12FakeRuntime{client: redirClient, token: "tok-old"}
	newRT := &b12FakeRuntime{client: redirClient, token: "tok-new"}
	mp := &managedPlugin{
		manifest:   pluginsdk.Manifest{ID: "demo", StorageNamespace: "demo_ns"},
		state:      StateRunning,
		enabled:    true,
		runtime:    oldRT,
		runtimeGen: 1,
	}
	mgr.mu.Lock()
	mgr.plugins["demo"] = mp
	mgr.mu.Unlock()

	errCh := make(chan error, 1)
	go func() {
		errCh <- mgr.SavePluginConfig(ctx, "demo", map[string]any{"key": "v2"})
	}()

	select {
	case <-initEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SavePluginConfig /_internal/init")
	}

	// 模拟并发期间进程替换到了新一代实例（runtimeGen=2, enabled=true）
	mp.mu.Lock()
	mp.runtime = newRT
	mp.runtimeGen = 2
	mp.enabled = true
	mp.mu.Unlock()

	// 验证 pluginOpLock 被 SavePluginConfig 持有：此时并发 StopPlugin 必须串行等待
	stopDone := make(chan struct{})
	go func() {
		_ = mgr.StopPlugin(ctx, "demo")
		close(stopDone)
	}()
	select {
	case <-stopDone:
		t.Fatalf("SavePluginConfig 执行期间应持有 pluginOpLock，StopPlugin 不应抢先并发完成")
	case <-time.After(80 * time.Millisecond):
	}

	close(releaseInit)
	if err := <-errCh; err != nil {
		t.Fatalf("SavePluginConfig failed: %v", err)
	}
	<-stopDone

	mp.mu.RLock()
	enabledAfter := mp.enabled
	mp.mu.RUnlock()
	if !enabledAfter {
		t.Fatalf("旧代际 Init 响应(enabled=false) 不得污染新代际实例的 enabled=true 状态")
	}
}

type b12RoundTripFunc func(*http.Request) (*http.Response, error)

func (f b12RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
