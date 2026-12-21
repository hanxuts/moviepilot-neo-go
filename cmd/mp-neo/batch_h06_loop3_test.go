package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

type h06MemConfigStore struct {
	values map[string]any
}

func (s *h06MemConfigStore) GetConfig(_ context.Context, key string) (any, bool, error) {
	v, ok := s.values[key]
	return v, ok, nil
}

func (s *h06MemConfigStore) SetConfig(_ context.Context, key string, value any) error {
	if s.values == nil {
		s.values = make(map[string]any)
	}
	s.values[key] = value
	return nil
}

func (s *h06MemConfigStore) ListConfigs(_ context.Context) (map[string]any, error) {
	out := make(map[string]any, len(s.values))
	for k, v := range s.values {
		out[k] = v
	}
	return out, nil
}

func TestBatchH06_Loop3_08_DownloadProxyPoolAndGatewaysFailClosed(t *testing.T) {
	var directHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	for _, badProxy := range []string{
		"http://user:pa#ss@proxy.example.test:7890",
		"http://",
		"ftp://proxy.example.test:21",
	} {
		t.Run("downloadProxyClientPool_"+badProxy, func(t *testing.T) {
			directHits.Store(0)
			cfgMgr := config.NewManager(nil, &h06MemConfigStore{
				values: map[string]any{"Env:PROXY_HOST": badProxy},
			})
			pool := newDownloadProxyClientPool(cfgMgr, nil)

			cli := pool.newClient(context.Background(), true)
			resp, err := cli.Get(targetSrv.URL)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if err == nil {
				t.Fatalf("downloadProxyClientPool 对非法代理 %q 必须 fail-closed 报错", badProxy)
			}
			if strings.Contains(err.Error(), "pa#ss") {
				t.Fatalf("错误文本严禁泄露密码: %s", err.Error())
			}
			if directHits.Load() != 0 {
				t.Fatalf("downloadProxyClientPool 发生直连泄漏，目标命中 %d 次", directHits.Load())
			}

			// useProxy=false 仍可正常直连
			dCli := pool.newClient(context.Background(), false)
			resp2, err2 := dCli.Get(targetSrv.URL)
			if resp2 != nil {
				_ = resp2.Body.Close()
			}
			if err2 != nil || directHits.Load() != 1 {
				t.Fatalf("useProxy=false 应正常直连: err=%v hits=%d", err2, directHits.Load())
			}
		})
	}

	t.Run("buildMetadataHTTPClient与buildTelegramHTTPClient与workflowRSSGateway防降级", func(t *testing.T) {
		database, err := db.Open(context.Background(), db.Config{Type: "sqlite", SQLitePath: t.TempDir() + "/test.db"})
		if err != nil {
			t.Fatalf("db.Open 失败: %v", err)
		}
		defer database.Close()
		if err := database.SetConfig(context.Background(), "PROXY_HOST", "http://user:pa#ss@proxy.example.test:7890"); err != nil {
			t.Fatalf("SetConfig 失败: %v", err)
		}
		cfgMgr := config.NewManager(&config.BootstrapConfig{}, database)

		// 1) buildMetadataHTTPClient：对外网地址必须 fail-closed 报错
		metaCli := buildMetadataHTTPClient(context.Background(), cfgMgr, database, 5*time.Second)
		metaTr := metaCli.Transport.(*http.Transport)
		extReq, _ := http.NewRequest(http.MethodGet, "https://api.tracker.example.test/v1", nil)
		if _, perr := metaTr.Proxy(extReq); perr == nil {
			t.Fatalf("buildMetadataHTTPClient 对非法 PROXY_HOST 必须 fail-closed")
		}

		// 2) buildTelegramHTTPClient：官方地址必须 fail-closed
		tgCli := buildTelegramHTTPClient(context.Background(), database, "")
		tgTr := tgCli.Transport.(*http.Transport)
		if _, perr := tgTr.Proxy(extReq); perr == nil {
			t.Fatalf("buildTelegramHTTPClient 对非法 PROXY_HOST 必须 fail-closed")
		}

		// 3) workflowRSSGateway：useProxy=true 必须 fail-closed
		gw := &workflowRSSGateway{database: database}
		rssTr := gw.transportFor(context.Background(), true)
		if _, perr := rssTr.Proxy(extReq); perr == nil {
			t.Fatalf("workflowRSSGateway 对非法 PROXY_HOST 必须 fail-closed")
		}
	})
}
