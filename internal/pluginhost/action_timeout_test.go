package pluginhost

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestActionTimeoutPolicyAndUnixClientTimeout(t *testing.T) {
	longActions := []string{"/run", "/run/rule-1", "/dry-run", "/workflow/exec", "/scan", "/sync", "/backfill", "/refresh", "/execute", "/test"}
	for _, act := range longActions {
		if got := actionTimeoutFor(act); got != LongActionTimeout {
			t.Fatalf("动作 %s 期望长耗时超时 %s，实际 %s", act, LongActionTimeout, got)
		}
	}
	normalActions := []string{"/overview", "/config", "/history", "/options", "/rules"}
	for _, act := range normalActions {
		if got := actionTimeoutFor(act); got != DefaultActionTimeout {
			t.Fatalf("动作 %s 期望常规超时 %s，实际 %s", act, DefaultActionTimeout, got)
		}
	}

	client, _ := makeUnixHTTPClientAndTransport("/tmp/nonexistent-test.sock", 0)
	if client.Timeout != 0 {
		t.Fatalf("插件 UDS client 不应设置硬编码总 Timeout，期望 0，实际 %s", client.Timeout)
	}
}

type fakeSlowRuntime struct {
	client *http.Client
	token  string
}

func (f *fakeSlowRuntime) Kind() string                 { return "binary" }
func (f *fakeSlowRuntime) Client() *http.Client         { return f.client }
func (f *fakeSlowRuntime) Transport() http.RoundTripper { return f.client.Transport }
func (f *fakeSlowRuntime) Token() string                { return f.token }
func (f *fakeSlowRuntime) PID() int                     { return 0 }
func (f *fakeSlowRuntime) PGID() int                    { return 0 }
func (f *fakeSlowRuntime) SocketPath() string           { return "" }
func (f *fakeSlowRuntime) CloseStdin()                  {}
func (f *fakeSlowRuntime) Kill()                        {}
func (f *fakeSlowRuntime) Stop(_ context.Context, _ time.Duration, _ chan error) {
}

func TestInvokeActionReturns504OnContextDeadlineExceeded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(300 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	// 把 http://plugin/... 重定向到测试服务器，模拟真实 UDS Transport 行为
	baseClient := srv.Client()
	origTransport := baseClient.Transport
	redirectClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			cloned := req.Clone(req.Context())
			cloned.URL.Scheme = "http"
			cloned.URL.Host = strings.TrimPrefix(srv.URL, "http://")
			return origTransport.RoundTrip(cloned)
		}),
	}

	mp := newManagedPlugin(t.TempDir(), pluginsdk.Manifest{ID: "SlowDemo", Name: "SlowDemo"})
	mp.state = StateRunning
	mp.runtime = &fakeSlowRuntime{client: redirectClient, token: "tok"}

	mgr := &Manager{
		plugins: map[string]*managedPlugin{"slowdemo": mp},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	status, body, _, err := mgr.InvokeAction(ctx, "SlowDemo", "/run", http.MethodPost, nil, nil)
	if err == nil {
		t.Fatalf("期望超时返回错误，但得到 nil")
	}
	if status != http.StatusGatewayTimeout {
		t.Fatalf("期望超时状态码 504，实际 %d (body=%s)", status, string(body))
	}
	if !strings.Contains(string(body), "插件动作执行超时") {
		t.Fatalf("期望中文超时提示，实际 body=%s", string(body))
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
