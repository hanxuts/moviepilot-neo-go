package indexer

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIssue264_ExtractBestRSSURLPrefersAllAndHighRowsOverNarrowPreset(t *testing.T) {
	allowed := map[string]struct{}{"pt-center.example.org": {}}
	baseURL, _ := url.Parse("https://pt-center.example.org/getrss.php")

	// Case 1A: 页面同时存在窄分类低条数预设、全站 50 条预设、以及无 preset 的 100 条全站链接
	htmlWith100 := `<html><body>
		<div class="rss-card">
			<input readonly data-rss-copy-url="1" value="https://pt-center.example.org/torrentrss.php?preset=variety&amp;rows=10&amp;linktype=dl&amp;rsskey=rk1">
			<a href="https://pt-center.example.org/torrentrss.php?preset=all&amp;rows=50&amp;linktype=dl&amp;rsskey=rk1">全站 50</a>
			<a href="https://pt-center.example.org/torrentrss.php?rows=100&amp;linktype=dl&amp;rsskey=rk1">全站 100</a>
		</div>
	</body></html>`
	want100 := "https://pt-center.example.org/torrentrss.php?rows=100&linktype=dl&rsskey=rk1"
	for i := 0; i < 20; i++ {
		got := extractBestRSSURLFromHTML(htmlWith100, baseURL, allowed)
		if got != want100 {
			t.Fatalf("第 %d 次提取期望命中全站 100 条链接:\nwant=%s\ngot =%s", i+1, want100, got)
		}
	}

	// Case 1B: 仅有窄分类预设（含更长 URL 与 readonly 控件加权）与 preset=all&rows=50 时，必须选中全站大条数链接
	htmlWith50 := `<html><body>
		<div class="rss-card">
			<input readonly data-rss-copy-url="1" value="https://pt-center.example.org/torrentrss.php?preset=variety&amp;rows=10&amp;icat=1&amp;ismalldescr=1&amp;linktype=dl&amp;rsskey=rk1">
			<a href="https://pt-center.example.org/torrentrss.php?preset=all&amp;rows=50&amp;linktype=dl&amp;rsskey=rk1">全站 50</a>
		</div>
	</body></html>`
	want50 := "https://pt-center.example.org/torrentrss.php?preset=all&rows=50&linktype=dl&rsskey=rk1"
	for i := 0; i < 20; i++ {
		got := extractBestRSSURLFromHTML(htmlWith50, baseURL, allowed)
		if got != want50 {
			t.Fatalf("第 %d 次提取期望命中 preset=all&rows=50，绝不选窄分类预设:\nwant=%s\ngot =%s", i+1, want50, got)
		}
	}

	// 同分确定性决胜：相同分数且均非窄预设、同 rows=50 时，参数更简洁的无 preset 全站链接稳定胜出
	htmlTie := `<html><body>
		<a href="https://pt-center.example.org/torrentrss.php?preset=all&amp;rows=50&amp;linktype=dl&amp;rsskey=rk1">带 preset=all</a>
		<a href="https://pt-center.example.org/torrentrss.php?rows=50&amp;linktype=dl&amp;rsskey=rk1">简洁全站</a>
	</body></html>`
	wantConcise := "https://pt-center.example.org/torrentrss.php?rows=50&linktype=dl&rsskey=rk1"
	for i := 0; i < 20; i++ {
		got := extractBestRSSURLFromHTML(htmlTie, baseURL, allowed)
		if got != wantConcise {
			t.Fatalf("第 %d 次同分决胜期望更简洁参数链接:\nwant=%s\ngot =%s", i+1, wantConcise, got)
		}
	}
}

func TestIssue264_ExtractBestRSSURLPrefersCustomRuleOverNarrowPresets(t *testing.T) {
	allowed := map[string]struct{}{"pt-center.example.org": {}}
	baseURL, _ := url.Parse("https://pt-center.example.org/getrss.php")

	// Case 2A: 同时存在窄预设与用户自定义 rule_id 规则 -> 优先选中 rule_id 规则
	htmlCustomVsNarrow := `<html><body>
		<section class="presets">
			<input readonly value="https://pt-center.example.org/torrentrss.php?preset=variety&amp;rows=10&amp;linktype=dl&amp;rsskey=rk1">
			<input readonly value="https://pt-center.example.org/torrentrss.php?preset=music&amp;rows=15&amp;linktype=dl&amp;rsskey=rk1">
		</section>
		<section class="my-rules">
			<a href="https://pt-center.example.org/torrentrss.php?rule_id=2979&amp;linktype=dl&amp;rsskey=rk1">自定义订阅规则</a>
		</section>
	</body></html>`
	wantRule := "https://pt-center.example.org/torrentrss.php?rule_id=2979&linktype=dl&rsskey=rk1"
	for i := 0; i < 20; i++ {
		got := extractBestRSSURLFromHTML(htmlCustomVsNarrow, baseURL, allowed)
		if got != wantRule {
			t.Fatalf("第 %d 次期望优先选中用户自定义规则 rule_id=2979:\nwant=%s\ngot =%s", i+1, wantRule, got)
		}
	}

	// Case 2B: 同时存在全站大条数链接与用户 rule_id（无 rows）时，仍优先全站大条数链接
	htmlAllVsRule := `<html><body>
		<a href="https://pt-center.example.org/torrentrss.php?rule_id=2979&amp;linktype=dl&amp;rsskey=rk1">自定义规则</a>
		<a href="https://pt-center.example.org/torrentrss.php?preset=all&amp;rows=50&amp;linktype=dl&amp;rsskey=rk1">全站 50</a>
	</body></html>`
	wantAll := "https://pt-center.example.org/torrentrss.php?preset=all&rows=50&linktype=dl&rsskey=rk1"
	if got := extractBestRSSURLFromHTML(htmlAllVsRule, baseURL, allowed); got != wantAll {
		t.Fatalf("同时存在全站大条数链接与自定义规则时应优先全站大条数链接:\nwant=%s\ngot =%s", wantAll, got)
	}
}

func TestIssue264_DiscoverNexusPHPDirectUpgradeProbeAndSafeFallback(t *testing.T) {
	const narrowCardHTML = `<html><body>
		<div class="rss-hub">
			<p>订阅卡片（无传统表单）</p>
			<a href="https://pt-center.example.org/torrentrss.php?preset=variety&amp;rows=10&amp;linktype=dl&amp;rsskey=rk1">综艺最新 10 条</a>
		</div>
	</body></html>`

	t.Run("升级探测返回合法XML时采用全资源升级端点", func(t *testing.T) {
		var probeHits atomic.Int32
		var probedQuery string
		cli := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/getrss.php":
					return makeTextResp(req, 200, "text/html", narrowCardHTML, nil), nil
				case "/torrentrss.php":
					probeHits.Add(1)
					probedQuery = req.URL.RawQuery
					q := req.URL.Query()
					if q.Get("preset") != "" {
						t.Errorf("升级探测 URL 不应保留窄 preset 参数: %s", req.URL.RawQuery)
					}
					if q.Get("rows") != "50" || q.Get("linktype") != "dl" || q.Get("rsskey") != "rk1" {
						t.Errorf("升级探测 URL 参数异常: %s", req.URL.RawQuery)
					}
					xmlBody := `<?xml version="1.0" encoding="utf-8"?><rss version="2.0"><channel><title>TestSite</title></channel></rss>`
					return makeTextResp(req, 200, "application/rss+xml", xmlBody, nil), nil
				default:
					return makeTextResp(req, 404, "text/plain", "not found", nil), nil
				}
			}),
		}

		res := DiscoverSiteRSS(context.Background(), cli, RSSDiscoverInput{
			Site: RuntimeSiteConfig{
				Name:   "TestSite",
				Domain: "pt-center.example.org",
				URL:    "https://pt-center.example.org/",
				Cookie: "c_secure_uid=3001",
			},
			Def: &SiteDefinition{
				Domain: "pt-center.example.org",
				URL:    "https://pt-center.example.org/",
				Schema: "NexusPhp",
			},
		})
		if probeHits.Load() != 1 {
			t.Fatalf("期望触发 1 次全资源升级探测，实际=%d", probeHits.Load())
		}
		if res.Strategy != "nexusphp_direct_upgraded" || !res.VerifiedXML {
			t.Fatalf("期望策略 nexusphp_direct_upgraded 且 VerifiedXML=true，实际: %+v", res)
		}
		parsed, err := url.Parse(res.RSSURL)
		if err != nil {
			t.Fatalf("返回 RSS URL 无法解析: %v", err)
		}
		if parsed.Query().Get("preset") != "" || parsed.Query().Get("rows") != "50" || parsed.Query().Get("rsskey") != "rk1" {
			t.Fatalf("升级后的 RSS URL 不符合预期: %s (probed=%s)", res.RSSURL, probedQuery)
		}
	})

	t.Run("升级探测返回403或非XML时安全回退原直出链接", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			status int
			ctype  string
			body   string
		}{
			{name: "403拒绝", status: 403, ctype: "text/html", body: "forbidden"},
			{name: "200非XML", status: 200, ctype: "text/html", body: "<html><body>invalid rss</body></html>"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cli := &http.Client{
					Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
						switch req.URL.Path {
						case "/getrss.php":
							return makeTextResp(req, 200, "text/html", narrowCardHTML, nil), nil
						case "/torrentrss.php":
							return makeTextResp(req, tc.status, tc.ctype, tc.body, nil), nil
						default:
							return makeTextResp(req, 404, "text/plain", "not found", nil), nil
						}
					}),
				}
				res := DiscoverSiteRSS(context.Background(), cli, RSSDiscoverInput{
					Site: RuntimeSiteConfig{
						Name:   "TestSite",
						Domain: "pt-center.example.org",
						URL:    "https://pt-center.example.org/",
						Cookie: "c_secure_uid=3002",
					},
				})
				wantFallback := "https://pt-center.example.org/torrentrss.php?preset=variety&rows=10&linktype=dl&rsskey=rk1"
				if res.Strategy != "nexusphp_direct" || res.VerifiedXML || res.RSSURL != wantFallback {
					t.Fatalf("探测失败后应安全回退原链接:\nwant=%s (nexusphp_direct)\ngot =%+v", wantFallback, res)
				}
			})
		}
	})

	t.Run("带rule_id的直出规则不触发升级改写", func(t *testing.T) {
		var rssProbeHits atomic.Int32
		cli := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case "/getrss.php":
					return makeTextResp(req, 200, "text/html",
						`<a href="https://pt-center.example.org/torrentrss.php?rule_id=2979&amp;rows=10&amp;linktype=dl&amp;rsskey=rk1">自定义规则</a>`, nil), nil
				case "/torrentrss.php":
					rssProbeHits.Add(1)
					return makeTextResp(req, 200, "application/rss+xml", `<rss version="2.0"><channel></channel></rss>`, nil), nil
				default:
					return makeTextResp(req, 404, "text/plain", "not found", nil), nil
				}
			}),
		}
		res := DiscoverSiteRSS(context.Background(), cli, RSSDiscoverInput{
			Site: RuntimeSiteConfig{
				Name:   "TestSite",
				Domain: "pt-center.example.org",
				URL:    "https://pt-center.example.org/",
				Cookie: "c_secure_uid=3003",
			},
		})
		if rssProbeHits.Load() != 0 {
			t.Fatalf("带 rule_id 的自定义规则不应触发升级探测，实际探测 %d 次", rssProbeHits.Load())
		}
		if res.Strategy != "nexusphp_direct" || !strings.Contains(res.RSSURL, "rule_id=2979") {
			t.Fatalf("带 rule_id 的链接应原样返回，实际: %+v", res)
		}
	})
}

func TestIssue264_NeedsAutoRSSDiscoveryPreservesRuleIDCustomRSS(t *testing.T) {
	customURLs := []string{
		"https://pt-center.example.org/torrentrss.php?rule_id=2979&rsskey=rk1",
		"https://tracker.example.org/torrentrss.php?rule_id=2979&linktype=dl&rsskey=rk1",
	}
	for _, raw := range customURLs {
		if NeedsAutoRSSDiscovery(raw) {
			t.Errorf("合法自定义规则 RSS(%q) 必须返回 NeedsAutoRSSDiscovery=false，避免被自动覆写", raw)
		}
	}
}
