package chain

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

type proxyTestSiteRepo struct {
	sites []indexer.RuntimeSiteConfig
}

func (r *proxyTestSiteRepo) ListActiveSites(_ context.Context) ([]indexer.RuntimeSiteConfig, error) {
	return append([]indexer.RuntimeSiteConfig(nil), r.sites...), nil
}
func (r *proxyTestSiteRepo) UpdateSiteCredentials(context.Context, int64, string, string) error {
	return nil
}
func (r *proxyTestSiteRepo) SaveSiteUserData(context.Context, *indexer.SiteUserData) error {
	return nil
}

func newChainObservingProxy(t *testing.T, hits *atomic.Int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		target := r.RequestURI
		if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
			target = "http://" + r.Host + r.RequestURI
		}
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		for k, vals := range r.Header {
			if strings.HasPrefix(strings.ToLower(k), "proxy-") {
				continue
			}
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
}

func TestSiteChain_SingleSiteProxyAcrossAllFourChainsAndHotReload(t *testing.T) {
	ctx := context.Background()

	var spiderShouldFail atomic.Bool
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/rss"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>Example</title><item><title>Proxy.Feed.S01E01.1080p</title><link>http://example.com/d1</link><enclosure url="http://example.com/1.torrent" length="2048" type="application/x-bittorrent"/></item></channel></rss>`))
		case strings.HasPrefix(r.URL.Path, "/torrents.php"):
			if spiderShouldFail.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body><table class="torrents"><tr><td class="rowfollow"><table class="torrentname"><tr><td class="embedded"><a href="details.php?id=88" title="Proxy.Spider.S01E02.1080p"><b>Proxy.Spider.S01E02.1080p</b></a></td></tr></table></td><td><a href="download.php?id=88">DL</a></td><td>2.0 GB</td><td>12</td><td>1</td><td>30</td></tr></table></body></html>`))
		case strings.HasPrefix(r.URL.Path, "/index.php"):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body>欢迎回来, <a href="userdetails.php?id=7"><b>proxy_user</b></a> 上传量: 20.0 GB 下载量: 1.0 GB 魔力值: 88.0</body></html>`))
		case strings.HasPrefix(r.URL.Path, "/public"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		default:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}
	}))
	defer targetSrv.Close()

	var proxyAHits, proxyBHits atomic.Int64
	proxyA := newChainObservingProxy(t, &proxyAHits)
	defer proxyA.Close()
	proxyB := newChainObservingProxy(t, &proxyBHits)
	defer proxyB.Close()

	var activeProxyURL atomic.Value
	activeProxyURL.Store(proxyA.URL)

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatalf("NewBundleRegistry 失败: %v", err)
	}
	authMgr := newAuthenticatedTestSiteAuth(t, reg)
	spiders := indexer.NewSpiderRegistry(nil, nil)
	udEng := indexer.NewUserDataEngine(nil)

	proxySiteCfg := indexer.RuntimeSiteConfig{
		ID:       1,
		Name:     "ProxySite",
		Domain:   "proxy-site.example.com",
		URL:      targetSrv.URL,
		RSS:      targetSrv.URL + "/rss?site=proxy",
		Cookie:   "uid=7",
		Proxy:    true,
		IsActive: true,
	}
	directSiteCfg := indexer.RuntimeSiteConfig{
		ID:       2,
		Name:     "DirectSite",
		Domain:   "direct-site.example.com",
		URL:      targetSrv.URL,
		RSS:      targetSrv.URL + "/rss?site=direct",
		Cookie:   "uid=7",
		Proxy:    false,
		IsActive: true,
	}
	repo := &proxyTestSiteRepo{sites: []indexer.RuntimeSiteConfig{proxySiteCfg, directSiteCfg}}

	sc := NewSiteChain(reg, authMgr, nil, udEng, repo)
	sc.SetSpiders(spiders)
	sc.SetProxyURLResolver(func(context.Context) string {
		return activeProxyURL.Load().(string)
	})

	// 1. RSS 抓取链路：仅 Proxy=true 站点命中 proxyA，Proxy=false 走直连
	rssItems, err := sc.FetchRSSFeeds(ctx, []int64{1}, 2)
	if err != nil || len(rssItems) != 1 {
		t.Fatalf("Proxy=true FetchRSSFeeds 失败: err=%v count=%d", err, len(rssItems))
	}
	if proxyAHits.Load() != 1 {
		t.Fatalf("FetchRSSFeeds Proxy=true 应命中 proxyA 1 次，实际=%d", proxyAHits.Load())
	}
	rssDirect, err := sc.FetchRSSFeeds(ctx, []int64{2}, 2)
	if err != nil || len(rssDirect) != 1 {
		t.Fatalf("Proxy=false FetchRSSFeeds 失败: err=%v count=%d", err, len(rssDirect))
	}
	if proxyAHits.Load() != 1 {
		t.Fatalf("FetchRSSFeeds Proxy=false 必须直连不经过 proxyA，实际=%d", proxyAHits.Load())
	}

	// 2. Spider 订阅主路径 + 降级 RSS 分支：均严格遵守 site.Proxy
	spiderItems, err := sc.FetchSpiderFeeds(ctx, []int64{1}, 2)
	if err != nil || len(spiderItems) != 1 {
		t.Fatalf("Proxy=true FetchSpiderFeeds 主路径失败: err=%v count=%d", err, len(spiderItems))
	}
	if proxyAHits.Load() != 2 {
		t.Fatalf("FetchSpiderFeeds 主路径 Proxy=true 应命中 proxyA 第 2 次，实际=%d", proxyAHits.Load())
	}
	spiderDirect, err := sc.FetchSpiderFeeds(ctx, []int64{2}, 2)
	if err != nil || len(spiderDirect) != 1 {
		t.Fatalf("Proxy=false FetchSpiderFeeds 主路径失败: err=%v count=%d", err, len(spiderDirect))
	}
	if proxyAHits.Load() != 2 {
		t.Fatalf("FetchSpiderFeeds 主路径 Proxy=false 必须直连不经过代理，实际=%d", proxyAHits.Load())
	}

	// 触发 Spider 失败 -> 自动降级 RSS，并验证热切换 PROXY_HOST 到 proxyB 立即生效
	activeProxyURL.Store(proxyB.URL)
	spiderShouldFail.Store(true)
	fallbackItems, err := sc.FetchSpiderFeeds(ctx, []int64{1}, 2)
	if err != nil || len(fallbackItems) != 1 {
		t.Fatalf("Proxy=true FetchSpiderFeeds 降级 RSS 失败: err=%v count=%d", err, len(fallbackItems))
	}
	// Spider 请求 1 次（500）+ 降级 RSS 请求 1 次（200）= proxyB 共命中 2 次
	if proxyBHits.Load() != 2 {
		t.Fatalf("热切换 proxyB 后 Spider+降级 RSS 应命中 proxyB 2 次，实际=%d", proxyBHits.Load())
	}
	fallbackDirect, err := sc.FetchSpiderFeeds(ctx, []int64{2}, 2)
	if err != nil || len(fallbackDirect) != 1 {
		t.Fatalf("Proxy=false FetchSpiderFeeds 降级 RSS 失败: err=%v count=%d", err, len(fallbackDirect))
	}
	if proxyBHits.Load() != 2 {
		t.Fatalf("Proxy=false Spider+降级 RSS 必须直连不经过 proxyB，实际=%d", proxyBHits.Load())
	}

	// 3. 手动测活链路：私有站 TestSiteLiveness + 公开站 probePublicSite 均遵守 site.Proxy
	if !sc.TestSiteLiveness(ctx, proxySiteCfg) {
		t.Fatalf("私有站 Proxy=true TestSiteLiveness 应返回 true")
	}
	if proxyBHits.Load() != 3 {
		t.Fatalf("私有站 Proxy=true 测活应命中 proxyB 第 3 次，实际=%d", proxyBHits.Load())
	}
	if !sc.TestSiteLiveness(ctx, directSiteCfg) {
		t.Fatalf("私有站 Proxy=false TestSiteLiveness 应返回 true")
	}
	if proxyBHits.Load() != 3 {
		t.Fatalf("私有站 Proxy=false 测活必须直连不经过 proxyB，实际=%d", proxyBHits.Load())
	}

	pubProxyCfg := indexer.RuntimeSiteConfig{
		ID:       3,
		Name:     "PublicProxy",
		Domain:   "pub-proxy.example.com",
		URL:      targetSrv.URL + "/public",
		Public:   true,
		Proxy:    true,
		IsActive: true,
	}
	pubDirectCfg := indexer.RuntimeSiteConfig{
		ID:       4,
		Name:     "PublicDirect",
		Domain:   "pub-direct.example.com",
		URL:      targetSrv.URL + "/public",
		Public:   true,
		Proxy:    false,
		IsActive: true,
	}
	if !sc.TestSiteLiveness(ctx, pubProxyCfg) {
		t.Fatalf("公开站 Proxy=true probePublicSite 应返回 true")
	}
	if proxyBHits.Load() != 4 {
		t.Fatalf("公开站 Proxy=true 测活应命中 proxyB 第 4 次，实际=%d", proxyBHits.Load())
	}
	if !sc.TestSiteLiveness(ctx, pubDirectCfg) {
		t.Fatalf("公开站 Proxy=false probePublicSite 应返回 true")
	}
	if proxyBHits.Load() != 4 {
		t.Fatalf("公开站 Proxy=false 测活必须直连不经过 proxyB，实际=%d", proxyBHits.Load())
	}
}
