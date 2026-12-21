package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

func TestBatchH06_Loop3_05_DownloadDispatchTrimSpaceAndSSRF(t *testing.T) {
	clean := []byte("d8:announce27:https://tracker.example/ann4:infod6:lengthi1024e4:name10:sample.mkv12:piece lengthi16384e6:pieces20:01234567890123456789ee")
	dirty := append([]byte("  \n\t "), clean...)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(dirty)
	}))
	defer srv.Close()

	res, err := fetchTorrentWithSiteClient(context.Background(), srv.Client(), indexer.TorrentFetchOptions{
		URL:      srv.URL + "/download.php?id=1",
		SiteName: "TestSite",
	})
	if err != nil {
		t.Fatalf("fetchTorrentWithSiteClient 对前导空白合法种子应成功: %v", err)
	}
	if len(res.TorrentBytes) == 0 || res.TorrentBytes[0] != 'd' {
		t.Fatalf("返回种子字节应已清除前导空白")
	}

	var internalHits atomic.Int32
	internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		internalHits.Add(1)
		_, _ = w.Write(clean)
	}))
	defer internalSrv.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internalSrv.URL+"/internal.torrent", http.StatusFound)
	}))
	defer redirectSrv.Close()

	if _, err := fetchTorrentWithSiteClient(context.Background(), redirectSrv.Client(), indexer.TorrentFetchOptions{
		URL:      redirectSrv.URL + "/dl",
		SiteName: "TestSite",
	}); err == nil {
		t.Fatalf("302 跳转回环地址必须被拦截")
	}
	if internalHits.Load() != 0 {
		t.Fatalf("回环内部目标不应被命中，实际=%d", internalHits.Load())
	}
}

func TestBatchH06_Loop3_08_SharedProxyTransportPoolFailClosed(t *testing.T) {
	var targetHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer targetSrv.Close()

	for _, badProxy := range []string{
		"http://user:pa#ss@proxy.example.test:7890",
		"http://",
		"socks5://",
	} {
		t.Run(badProxy, func(t *testing.T) {
			targetHits.Store(0)
			cfgMgr := config.NewManager(nil, &issue196MemConfigStore{
				values: map[string]any{"Env:PROXY_HOST": badProxy},
			})
			deps := Dependencies{Config: cfgMgr}
			pool := &sharedProxyTransportPool{}

			cli := pool.newHTTPClient(context.Background(), deps, 5*time.Second, true)
			resp, err := cli.Get(targetSrv.URL)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if err == nil {
				t.Fatalf("非法 PROXY_HOST=%q 必须 fail-closed 报错", badProxy)
			}
			if strings.Contains(err.Error(), "pa#ss") {
				t.Fatalf("错误文本严禁泄露代理密码: %s", err.Error())
			}
			if targetHits.Load() != 0 {
				t.Fatalf("非法代理配置不得降级直连，实际命中 %d 次", targetHits.Load())
			}
		})
	}
}
