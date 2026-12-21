package indexer

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func newObservingForwardProxy(t *testing.T, hits *atomic.Int64) *httptest.Server {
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

func clientWithProxyURL(t *testing.T, rawProxy string) *http.Client {
	t.Helper()
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if rawProxy == "" {
		tr.Proxy = nil
	} else {
		pu, err := url.Parse(rawProxy)
		if err != nil {
			t.Fatalf("解析代理地址失败: %v", err)
		}
		tr.Proxy = http.ProxyURL(pu)
	}
	return &http.Client{Transport: tr}
}

func TestSiteProxySelector_SpiderRegistryHTMLSpiderAndUserData(t *testing.T) {
	ctx := context.Background()

	var targetHits atomic.Int64
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v1/torrents"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"101","name":"Proxy.Test.2026.1080p","size":1073741824,"seeders":5}]}`))
		case strings.HasPrefix(r.URL.Path, "/rss.xml"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>Example</title><item><title>Proxy.RSS.2026.1080p</title><link>http://example.com/1</link><enclosure url="http://example.com/1.torrent" length="1024" type="application/x-bittorrent"/></item></channel></rss>`))
		case strings.HasPrefix(r.URL.Path, "/index.php"):
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body>欢迎回来, <a href="userdetails.php?id=42"><b>tester</b></a> 上传量: 10.0 GB 下载量: 1.0 GB 魔力值: 100.0</body></html>`))
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<html><body><table class="torrents"><tr><td><a href="details.php?id=9" title="Proxy.HTML.2026.1080p"><b>Proxy.HTML.2026.1080p</b></a></td><td><a href="download.php?id=9">DL</a></td><td>1.0 GB</td><td>10</td><td>1</td><td>20</td></tr></table></body></html>`))
		}
	}))
	defer targetSrv.Close()

	var proxyAHits, proxyBHits atomic.Int64
	proxyA := newObservingForwardProxy(t, &proxyAHits)
	defer proxyA.Close()
	proxyB := newObservingForwardProxy(t, &proxyBHits)
	defer proxyB.Close()

	var currentProxy atomic.Value
	currentProxy.Store(proxyA.URL)

	selector := func(_ context.Context, useProxy bool) *http.Client {
		if !useProxy {
			return clientWithProxyURL(t, "")
		}
		return clientWithProxyURL(t, currentProxy.Load().(string))
	}

	reg := NewSpiderRegistry(nil, nil)
	reg.SetClientSelector(selector)

	udEng := NewUserDataEngine(nil)
	udEng.SetClientSelector(selector)

	htmlSite := func(useProxy bool) *ResolvedSite {
		return &ResolvedSite{
			Def: SiteDefinition{
				Name:   "ExampleHTML",
				Domain: "example.com",
				URL:    targetSrv.URL + "/",
				Schema: "NexusPhp",
				Search: &SearchConfig{
					Paths: []SearchPath{{Path: "torrents.php"}},
				},
				Torrents: &TorrentsConfig{
					List: ListSelectorConfig{Selector: "table.torrents tr"},
					Fields: map[string]FieldConfig{
						"title":    {Selector: "a[href*='details.php']", Attribute: "title"},
						"details":  {Selector: "a[href*='details.php']", Attribute: "href"},
						"download": {Selector: "a[href*='download.php']", Attribute: "href"},
					},
				},
			},
			Runtime: RuntimeSiteConfig{
				ID:       1,
				Name:     "ExampleHTML",
				Domain:   "example.com",
				URL:      targetSrv.URL + "/",
				Cookie:   "uid=42",
				Proxy:    useProxy,
				IsActive: true,
			},
		}
	}

	// 1. SpiderRegistry 通用 HTML 爬虫：Proxy=true 走 proxyA，Proxy=false 直连
	resProxy, err := reg.SearchSite(ctx, htmlSite(true), "Proxy", domain.MediaTypeMovie, "", 0)
	if err != nil || len(resProxy.Torrents) != 1 {
		t.Fatalf("HTML 代理搜索失败: err=%v count=%d", err, len(resProxy.Torrents))
	}
	if proxyAHits.Load() != 1 {
		t.Fatalf("HTML Proxy=true 应命中 proxyA 1 次，实际=%d", proxyAHits.Load())
	}
	resDirect, err := reg.SearchSite(ctx, htmlSite(false), "Proxy", domain.MediaTypeMovie, "", 0)
	if err != nil || len(resDirect.Torrents) != 1 {
		t.Fatalf("HTML 直连搜索失败: err=%v count=%d", err, len(resDirect.Torrents))
	}
	if proxyAHits.Load() != 1 {
		t.Fatalf("HTML Proxy=false 必须直连不经过 proxyA，实际 proxyA=%d", proxyAHits.Load())
	}

	// 2. 专站 JSON 适配器（RousiPro）与公开 RSS 搜索均遵守动态代理选择器且支持热切换 proxyA -> proxyB
	currentProxy.Store(proxyB.URL)
	specialSite := &ResolvedSite{
		Def: SiteDefinition{
			Name:   "ExampleSpecial",
			Domain: "special.example.com",
			URL:    targetSrv.URL,
			APIURL: targetSrv.URL,
			Parser: "RousiPro",
		},
		Runtime: RuntimeSiteConfig{
			ID:       2,
			Name:     "ExampleSpecial",
			Domain:   "special.example.com",
			URL:      targetSrv.URL,
			Token:    "tok_placeholder",
			Proxy:    true,
			IsActive: true,
		},
	}
	resSpecial, err := reg.SearchSite(ctx, specialSite, "Proxy", domain.MediaTypeMovie, "", 0)
	if err != nil || len(resSpecial.Torrents) != 1 {
		t.Fatalf("专站代理搜索失败: err=%v count=%d", err, len(resSpecial.Torrents))
	}
	if proxyBHits.Load() != 1 {
		t.Fatalf("热切换后专站 Proxy=true 应命中 proxyB 1 次，实际=%d", proxyBHits.Load())
	}

	pubRSSSite := &ResolvedSite{
		Def: SiteDefinition{
			Name:         "ExamplePubRSS",
			Domain:       "rss.example.com",
			URL:          targetSrv.URL,
			Public:       true,
			RSSSearchURL: targetSrv.URL + "/rss.xml?q={keyword}",
		},
		Runtime: RuntimeSiteConfig{
			ID:       3,
			Name:     "ExamplePubRSS",
			Domain:   "rss.example.com",
			URL:      targetSrv.URL,
			Public:   true,
			Proxy:    true,
			IsActive: true,
		},
	}
	resPubRSS, err := reg.SearchSite(ctx, pubRSSSite, "Proxy", domain.MediaTypeMovie, "", 0)
	if err != nil || len(resPubRSS.Torrents) != 1 {
		t.Fatalf("公开 RSS 代理搜索失败: err=%v count=%d", err, len(resPubRSS.Torrents))
	}
	if proxyBHits.Load() != 2 {
		t.Fatalf("公开 RSS Proxy=true 应命中 proxyB 第 2 次，实际=%d", proxyBHits.Load())
	}

	// 3. 直接使用 HTMLSpider + SetClientSelector
	sp := NewHTMLSpider(htmlSite(true), nil, nil)
	sp.SetClientSelector(selector)
	items, _, err := sp.Search(ctx, "Proxy", domain.MediaTypeMovie, "", 0)
	if err != nil || len(items) != 1 {
		t.Fatalf("HTMLSpider 直接代理搜索失败: err=%v count=%d", err, len(items))
	}
	if proxyBHits.Load() != 3 {
		t.Fatalf("HTMLSpider Proxy=true 应命中 proxyB 第 3 次，实际=%d", proxyBHits.Load())
	}

	// 4. UserDataEngine.FetchAndParse：Proxy=true 命中 proxyB，Proxy=false 直连
	udProxy, err := udEng.FetchAndParse(ctx, htmlSite(true))
	if err != nil || udProxy == nil || udProxy.Username != "tester" {
		t.Fatalf("UserDataEngine 代理拉取失败: err=%v ud=%+v", err, udProxy)
	}
	if proxyBHits.Load() != 4 {
		t.Fatalf("UserDataEngine Proxy=true 应命中 proxyB 第 4 次，实际=%d", proxyBHits.Load())
	}
	udDirect, err := udEng.FetchAndParse(ctx, htmlSite(false))
	if err != nil || udDirect == nil || udDirect.Username != "tester" {
		t.Fatalf("UserDataEngine 直连拉取失败: err=%v ud=%+v", err, udDirect)
	}
	if proxyBHits.Load() != 4 {
		t.Fatalf("UserDataEngine Proxy=false 必须直连不经过代理，实际 proxyB=%d", proxyBHits.Load())
	}
	if targetHits.Load() < 7 {
		t.Fatalf("目标站总命中次数异常: %d", targetHits.Load())
	}
}
