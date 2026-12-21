package chain

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

type batchH06MockSiteRepo struct {
	mu    sync.Mutex
	sites []indexer.RuntimeSiteConfig
	saved []*indexer.SiteUserData
}

func (r *batchH06MockSiteRepo) ListActiveSites(ctx context.Context) ([]indexer.RuntimeSiteConfig, error) {
	return append([]indexer.RuntimeSiteConfig(nil), r.sites...), nil
}

func (r *batchH06MockSiteRepo) UpdateSiteCredentials(ctx context.Context, siteID int64, cookie, ua string) error {
	return nil
}

func (r *batchH06MockSiteRepo) SaveSiteUserData(ctx context.Context, data *indexer.SiteUserData) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.saved = append(r.saved, data)
	return nil
}

func TestBatchH06_Loop3_04_SiteChainAuthFailedPropagatesToSentinel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":401,"message":"token expired","data":null}`))
	}))
	defer srv.Close()

	reg := indexer.NewBundleRegistryWithBundle(&indexer.SitesBundle{
		AuthSites: map[string]indexer.AuthSiteSpec{
			"test_auth": {
				Name:   "TestSite",
				Domain: "tracker.example.test",
				Params: map[string]indexer.AuthParamSpec{
					"api_key": {Name: "API Key", Type: "text"},
				},
			},
		},
		Sites: map[string]*indexer.SiteDefinition{
			"tracker.example.test": {
				Name:   "TestSite",
				Domain: "tracker.example.test",
				Schema: "MTorrent",
				APIURL: srv.URL,
			},
		},
	})
	repo := &batchH06MockSiteRepo{
		sites: []indexer.RuntimeSiteConfig{
			{
				ID:       101,
				Name:     "TestSite",
				Domain:   "tracker.example.test",
				URL:      srv.URL,
				APIKey:   "placeholder_api_key",
				IsActive: true,
			},
		},
	}
	authMgr := newAuthenticatedTestSiteAuth(t, reg)
	sentinel := indexer.NewSiteHealthSentinel(nil)
	sc := NewSiteChain(reg, authMgr, sentinel, indexer.NewUserDataEngine(srv.Client()), repo)

	if _, err := sc.RefreshSingleUserData(context.Background(), "tracker.example.test"); err == nil {
		t.Fatalf("期望 HTTP 200 code=401 返回错误")
	}
	if len(repo.saved) != 0 {
		t.Fatalf("鉴权失败时严禁写入空数据覆盖 SaveSiteUserData，实际写入 %d 条", len(repo.saved))
	}
	st := sentinel.GetStatus("tracker.example.test")
	if !st.AuthFailed {
		t.Fatalf("期望 sentinel 记录 AuthFailed=true，实际=%+v", st)
	}

	// 同时验证 RefreshAllUserData 遇到同样响应不覆盖历史数据并记录 AuthFailed
	sentinelAll := indexer.NewSiteHealthSentinel(nil)
	scAll := NewSiteChain(reg, authMgr, sentinelAll, indexer.NewUserDataEngine(srv.Client()), repo)
	resList, err := scAll.RefreshAllUserData(context.Background(), 2)
	if err != nil {
		t.Fatalf("RefreshAllUserData 意外返回顶层错误: %v", err)
	}
	if len(resList) != 0 || len(repo.saved) != 0 {
		t.Fatalf("RefreshAllUserData 失败站点不得计入成功或落库: res=%d saved=%d", len(resList), len(repo.saved))
	}
	if !sentinelAll.GetStatus("tracker.example.test").AuthFailed {
		t.Fatalf("RefreshAllUserData 未向 sentinel 写入 AuthFailed=true")
	}
}

func TestBatchH06_Loop3_05_L2AdapterValidateTorrentTrimsLeadingSpace(t *testing.T) {
	clean := []byte("d8:announce27:https://tracker.example/ann4:infod6:lengthi1024e4:name10:sample.mkv12:piece lengthi16384e6:pieces20:01234567890123456789ee")
	dirty := append([]byte("  \n\t "), clean...)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(dirty)
	}))
	defer srv.Close()

	adapter := NewDownloaderDispatcherAdapter(nil).WithHTTPClient(srv.Client())
	raw, mag, err := adapter.fetchTorrentForSubscribe(context.Background(), domain.TorrentInfo{
		Enclosure: srv.URL + "/dl.torrent",
		SiteName:  "TestSite",
	})
	if err != nil {
		t.Fatalf("带前导空白的合法种子应拉取成功: %v", err)
	}
	if mag != "" || len(raw) == 0 || raw[0] != 'd' {
		t.Fatalf("返回种子字节应已去除前导空白，实际 len=%d", len(raw))
	}
}

func TestBatchH06_Loop3_08_SiteChainProxyHashAndFailClosed(t *testing.T) {
	var directHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer targetSrv.Close()

	for _, tc := range []struct {
		name     string
		proxyRaw string
	}{
		{name: "密码含未转义井号", proxyRaw: "http://user:pa#ss@proxy.example.test:7890"},
		{name: "空Host协议头", proxyRaw: "http://"},
		{name: "非法协议", proxyRaw: "ftp://proxy.example.test:21"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directHits.Store(0)
			sc := NewSiteChain(nil, nil, nil, nil, nil)
			sc.SetProxyURLResolver(func(context.Context) string { return tc.proxyRaw })

			// 1) buildSharedProxyClient 必须 fail-closed
			proxyCli, closeFn := sc.buildSharedProxyClient(context.Background(), 5*time.Second)
			if closeFn != nil {
				defer closeFn()
			}
			if proxyCli == nil {
				t.Fatalf("非法代理配置下 buildSharedProxyClient 不得返回 nil 退回直连")
			}
			resp, err := proxyCli.Get(targetSrv.URL)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if err == nil {
				t.Fatalf("非法代理配置发起请求必须报错，不得直连成功")
			}
			if strings.Contains(err.Error(), "pa#ss") {
				t.Fatalf("错误文本不得泄露代理密码: %s", err.Error())
			}
			if directHits.Load() != 0 {
				t.Fatalf("发生直连泄漏，目标命中 %d 次", directHits.Load())
			}

			// 2) siteClientSelector(useProxy=true) 必须 fail-closed
			sel := sc.siteClientSelector(5 * time.Second)
			selCli := sel(context.Background(), true)
			resp2, err2 := selCli.Get(targetSrv.URL)
			if resp2 != nil {
				_ = resp2.Body.Close()
			}
			if err2 == nil {
				t.Fatalf("siteClientSelector(useProxy=true) 非法代理必须报错")
			}
			if directHits.Load() != 0 {
				t.Fatalf("siteClientSelector 发生直连泄漏，目标命中 %d 次", directHits.Load())
			}

			// 3) useProxy=false 不受代理错误影响，仍可直连
			directCli := sel(context.Background(), false)
			resp3, err3 := directCli.Get(targetSrv.URL)
			if resp3 != nil {
				_ = resp3.Body.Close()
			}
			if err3 != nil || directHits.Load() != 1 {
				t.Fatalf("useProxy=false 应正常直连: err=%v hits=%d", err3, directHits.Load())
			}
		})
	}
}
