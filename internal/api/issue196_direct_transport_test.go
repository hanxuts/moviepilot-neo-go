package api

import (
	"context"
	"net/http"
	"reflect"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
)

type issue196MemConfigStore struct {
	values map[string]any
}

func (s *issue196MemConfigStore) GetConfig(_ context.Context, key string) (any, bool, error) {
	v, ok := s.values[key]
	return v, ok, nil
}

func (s *issue196MemConfigStore) SetConfig(_ context.Context, key string, value any) error {
	if s.values == nil {
		s.values = make(map[string]any)
	}
	s.values[key] = value
	return nil
}

func (s *issue196MemConfigStore) ListConfigs(_ context.Context) (map[string]any, error) {
	out := make(map[string]any, len(s.values))
	for k, v := range s.values {
		out[k] = v
	}
	return out, nil
}

func TestIssue196_SharedProxyTransportPoolDirectIgnoresEnvProxy(t *testing.T) {
	envProxy := "http://127.0.0.1:19998"
	t.Setenv("HTTP_PROXY", envProxy)
	t.Setenv("HTTPS_PROXY", envProxy)

	pool := &sharedProxyTransportPool{}
	ctx := context.Background()

	// 1. useProxy=false 必须返回 Proxy == nil 的直连 transport
	directTr := pool.transport(ctx, Dependencies{}, false)
	if directTr == nil {
		t.Fatalf("directTransport 不应为 nil")
	}
	if directTr.Proxy != nil {
		t.Fatalf("sharedProxyTransportPool 直连 transport 必须清除 Proxy (nil)，禁止继承环境代理")
	}

	// 2. useProxy=true 但未配置 PROXY_HOST 时应返回独立 envProxyTransport（绑定 http.ProxyFromEnvironment），不退化为直连
	fallbackTr := pool.transport(ctx, Dependencies{}, true)
	if fallbackTr == nil || fallbackTr.Proxy == nil {
		t.Fatalf("useProxy=true 且无 PROXY_HOST 时应保留环境代理回退 transport")
	}
	if fallbackTr == directTr {
		t.Fatalf("sharedProxyTransportPool 的 envProxyTransport 不得与直连 directTransport 混用")
	}
	if reflect.ValueOf(fallbackTr.Proxy).Pointer() != reflect.ValueOf(http.ProxyFromEnvironment).Pointer() {
		t.Fatalf("useProxy=true 无 PROXY_HOST 时 envProxyTransport.Proxy 应绑定 http.ProxyFromEnvironment")
	}

	// 2b. useProxy=true 且 PROXY_HOST 不可解析时必须 fail-closed（返回报错代理函数），严禁静默降级直连或绕过配置
	badCfgMgr := config.NewManager(nil, &issue196MemConfigStore{
		values: map[string]any{"Env:PROXY_HOST": "://invalid-proxy"},
	})
	badFallbackTr := pool.transport(ctx, Dependencies{Config: badCfgMgr}, true)
	if badFallbackTr == nil || badFallbackTr == directTr || badFallbackTr.Proxy == nil {
		t.Fatalf("PROXY_HOST 不可解析时必须返回 fail-closed transport，不得退回直连")
	}
	probeReq, err := http.NewRequest(http.MethodGet, "https://site.example.test/download.php?id=1", nil)
	if err != nil {
		t.Fatalf("构造测试请求失败: %v", err)
	}
	if _, perr := badFallbackTr.Proxy(probeReq); perr == nil {
		t.Fatalf("PROXY_HOST 不可解析时 fail-closed transport.Proxy 必须返回错误，严禁静默降级")
	}

	// 3. 显式配置 PROXY_HOST 且 useProxy=true 时走显式代理
	explicitProxy := "http://127.0.0.1:18081"
	cfgMgr := config.NewManager(nil, &issue196MemConfigStore{
		values: map[string]any{"Env:PROXY_HOST": explicitProxy},
	})
	proxyTr := pool.transport(ctx, Dependencies{Config: cfgMgr}, true)
	if proxyTr == nil || proxyTr.Proxy == nil {
		t.Fatalf("显式配置 PROXY_HOST 且 useProxy=true 时应返回带代理的 transport")
	}
	req, err := http.NewRequest(http.MethodGet, "https://site.example.test/download.php?id=1", nil)
	if err != nil {
		t.Fatalf("构造测试请求失败: %v", err)
	}
	gotProxy, err := proxyTr.Proxy(req)
	if err != nil || gotProxy == nil || gotProxy.String() != explicitProxy {
		t.Fatalf("期望走显式代理 %s，实际 got=%v err=%v", explicitProxy, gotProxy, err)
	}
}

func TestIssue196_ServerSharedHTTPTransportDirectVsProxy(t *testing.T) {
	envProxy := "http://127.0.0.1:19997"
	t.Setenv("HTTP_PROXY", envProxy)
	t.Setenv("HTTPS_PROXY", envProxy)
	t.Setenv("NO_PROXY", "")

	s := &Server{}
	ctx := context.Background()

	// 1. useProxy=false（站点直连等）：必须 Proxy == nil，不受环境代理干扰
	directTr := s.sharedHTTPTransport(ctx, false)
	if directTr == nil {
		t.Fatalf("directTransport 不应为 nil")
	}
	if directTr.Proxy != nil {
		t.Fatalf("Server.sharedHTTPTransport(false) 必须设置 Proxy == nil，禁止继承环境代理")
	}

	// 2. useProxy=true 且未配置 PROXY_HOST（如 TMDB/刮削兜底）：保留环境代理回退能力
	// 直接断言 Proxy 绑定为 http.ProxyFromEnvironment，避免全包并发/顺序执行时受标准库进程级 sync.Once 缓存影响
	envTr := s.sharedHTTPTransport(ctx, true)
	if envTr == nil || envTr.Proxy == nil {
		t.Fatalf("Server.sharedHTTPTransport(true) 无 PROXY_HOST 时应保留环境代理回退")
	}
	if envTr == directTr {
		t.Fatalf("环境代理 transport 不得与直连 transport 混用")
	}
	if reflect.ValueOf(envTr.Proxy).Pointer() != reflect.ValueOf(http.ProxyFromEnvironment).Pointer() {
		t.Fatalf("useProxy=true 无 PROXY_HOST 时 envProxyTransport.Proxy 应绑定 http.ProxyFromEnvironment")
	}
	req, err := http.NewRequest(http.MethodGet, "https://api.example.test/3/movie/1", nil)
	if err != nil {
		t.Fatalf("构造测试请求失败: %v", err)
	}

	// 3. 配置显式 PROXY_HOST 且 useProxy=true 时走显式代理
	explicitProxy := "http://127.0.0.1:18082"
	s.deps.Config = config.NewManager(nil, &issue196MemConfigStore{
		values: map[string]any{"Env:PROXY_HOST": explicitProxy},
	})
	proxyTr := s.sharedHTTPTransport(ctx, true)
	if proxyTr == nil || proxyTr.Proxy == nil {
		t.Fatalf("配置 PROXY_HOST 时应返回显式代理 transport")
	}
	gotExplicit, err := proxyTr.Proxy(req)
	if err != nil || gotExplicit == nil || gotExplicit.String() != explicitProxy {
		t.Fatalf("期望显式代理 %s，实际 got=%v err=%v", explicitProxy, gotExplicit, err)
	}
}
