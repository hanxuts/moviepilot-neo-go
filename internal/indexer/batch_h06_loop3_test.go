package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/net/html/charset"
)

func encodeTestBytes(t *testing.T, label, text string) []byte {
	t.Helper()
	enc, _ := charset.Lookup(label)
	if enc == nil {
		t.Fatalf("未找到测试编码器 %q", label)
	}
	out, err := enc.NewEncoder().Bytes([]byte(text))
	if err != nil {
		t.Fatalf("编码 %q 失败: %v", label, err)
	}
	return out
}

func TestBatchH06_Loop3_01_RSSNestedXHTMLPreservesText(t *testing.T) {
	t.Run("RSS2.0 description与title嵌套XHTML不截断且不被source污染", func(t *testing.T) {
		feed := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <item>
      <title>TestMovie <b>2025</b> 1080p</title>
      <description>Prefix <b>Bold Sub</b> Suffix</description>
      <link>https://tracker.example.test/details.php?id=101</link>
      <enclosure url="https://tracker.example.test/download.php?id=101" length="1048576" type="application/x-bittorrent"/>
      <source><title>Source Should Not Override</title></source>
      <torrent><contentLength>2097152</contentLength></torrent>
    </item>
    <item>
      <title>LineBreakSample 2025</title>
      <description>Line1<br/><span>Line2</span></description>
      <link>https://tracker.example.test/details.php?id=102</link>
    </item>
  </channel>
</rss>`
		items, err := ParseRSSStream(strings.NewReader(feed), nil)
		if err != nil {
			t.Fatalf("ParseRSSStream 失败: %v", err)
		}
		if len(items) != 2 {
			t.Fatalf("期望 2 条，实际 %d", len(items))
		}
		if items[0].Title != "TestMovie 2025 1080p" {
			t.Fatalf("嵌套 title 解析异常: got=%q", items[0].Title)
		}
		if items[0].Description != "Prefix Bold Sub Suffix" {
			t.Fatalf("嵌套 description 被截断或丢失: got=%q", items[0].Description)
		}
		if !strings.Contains(items[1].Description, "Line1") || !strings.Contains(items[1].Description, "Line2") {
			t.Fatalf("嵌套 br/span description 解析异常: got=%q", items[1].Description)
		}
	})

	t.Run("Atom summary type=xhtml嵌套标签完整保留", func(t *testing.T) {
		feed := `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry>
    <title>AtomSample 2025</title>
    <link rel="enclosure" href="https://tracker.example.test/dl/201.torrent"/>
    <summary type="xhtml"><div xmlns="http://www.w3.org/1999/xhtml">Atom <span>Nested</span> Text</div></summary>
  </entry>
</feed>`
		items, err := ParseRSSStream(strings.NewReader(feed), nil)
		if err != nil {
			t.Fatalf("ParseRSSStream(Atom) 失败: %v", err)
		}
		if len(items) != 1 {
			t.Fatalf("期望 1 条，实际 %d", len(items))
		}
		if items[0].Description != "Atom Nested Text" {
			t.Fatalf("Atom xhtml summary 丢失: got=%q", items[0].Description)
		}
	})
}

func TestBatchH06_Loop3_02_NonUTF8CharsetDecoding(t *testing.T) {
	t.Run("GBK声明RSS流直接解码", func(t *testing.T) {
		utf8XML := `<?xml version="1.0" encoding="GBK"?>
<rss version="2.0"><channel><item>
  <title>测试电影.2025.1080p</title>
  <description>高清中文简介</description>
  <link>https://tracker.example.test/details.php?id=301</link>
</item></channel></rss>`
		gbkBytes := encodeTestBytes(t, "gbk", utf8XML)
		items, err := ParseRSSStream(bytes.NewReader(gbkBytes), nil)
		if err != nil {
			t.Fatalf("GBK RSS 解析失败: %v", err)
		}
		if len(items) != 1 || !strings.Contains(items[0].Title, "测试电影") || !strings.Contains(items[0].Description, "高清中文简介") {
			t.Fatalf("GBK RSS 解码结果不符: %+v", items)
		}
	})

	t.Run("Big5 HTTP Content-Type RSS通过FetchSiteRSS转码", func(t *testing.T) {
		utf8XML := `<?xml version="1.0"?>
<rss version="2.0"><channel><item>
  <title>繁體測試影片.2025.1080p</title>
  <description>繁體中文說明</description>
  <link>https://tracker.example.test/details.php?id=302</link>
</item></channel></rss>`
		big5Bytes := encodeTestBytes(t, "big5", utf8XML)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/rss+xml; charset=big5")
			_, _ = w.Write(big5Bytes)
		}))
		defer srv.Close()

		site := &ResolvedSite{
			Def:     SiteDefinition{Name: "TestSite", Domain: "tracker.example.test"},
			Runtime: RuntimeSiteConfig{ID: 302, Name: "TestSite", Domain: "tracker.example.test", RSS: srv.URL + "/rss.xml"},
		}
		items, err := FetchSiteRSS(context.Background(), srv.Client(), site)
		if err != nil {
			t.Fatalf("FetchSiteRSS Big5 失败: %v", err)
		}
		if len(items) != 1 || !strings.Contains(items[0].Title, "繁體測試影片") || !strings.Contains(items[0].Description, "繁體中文說明") {
			t.Fatalf("Big5 RSS 转码异常: %+v", items)
		}
	})

	t.Run("GBK/Big5 HTMLSpider Search与ParseHTML转码", func(t *testing.T) {
		gbkHTML := encodeTestBytes(t, "gbk", `<html><head><meta charset="gbk"></head><body>
<table class="torrents">
  <tr>
    <td><a href="details.php?id=401">测试国语电影 2025</a><br/><span>简体副标题</span></td>
    <td>12.50 GB</td>
    <td>15</td>
    <td>2</td>
  </tr>
</table></body></html>`)
		big5HTML := encodeTestBytes(t, "big5", `<html><head><meta http-equiv="Content-Type" content="text/html; charset=big5"></head><body>
<table class="torrents">
  <tr>
    <td><a href="details.php?id=402">繁體電影測試 2025</a><br/><span>繁體副標題</span></td>
    <td>8.00 GB</td>
    <td>9</td>
    <td>1</td>
  </tr>
</table></body></html>`)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=gbk")
			_, _ = w.Write(gbkHTML)
		}))
		defer srv.Close()

		site := &ResolvedSite{
			Def: SiteDefinition{
				Name:   "TestSite",
				Domain: "tracker.example.test",
				URL:    srv.URL,
				Public: true,
				Torrents: &TorrentsConfig{
					List: ListSelectorConfig{Selector: "table.torrents tr"},
					Fields: map[string]FieldConfig{
						"title":       {Selector: "td:nth-child(1) a"},
						"description": {Selector: "td:nth-child(1) span"},
						"details":     {Selector: "td:nth-child(1) a", Attribute: "href"},
						"size":        {Selector: "td:nth-child(2)"},
						"seeders":     {Selector: "td:nth-child(3)"},
						"leechers":    {Selector: "td:nth-child(4)"},
					},
				},
			},
			Runtime: RuntimeSiteConfig{ID: 401, Name: "TestSite", Domain: "tracker.example.test", URL: srv.URL, Public: true},
		}
		spider := NewHTMLSpider(site, srv.Client(), nil)
		items, authFailed, err := spider.Search(context.Background(), "", "", "", 0)
		if err != nil || authFailed {
			t.Fatalf("GBK HTMLSpider.Search 失败: err=%v authFailed=%v", err, authFailed)
		}
		if len(items) != 1 || items[0].Title != "测试国语电影 2025" || items[0].Description != "简体副标题" {
			t.Fatalf("GBK HTMLSpider.Search 解码结果不符: %+v", items)
		}

		itemsBig5, err := spider.ParseHTML(string(big5HTML), false)
		if err != nil {
			t.Fatalf("Big5 ParseHTML 失败: %v", err)
		}
		if len(itemsBig5) != 1 || itemsBig5[0].Title != "繁體電影測試 2025" || itemsBig5[0].Description != "繁體副標題" {
			t.Fatalf("Big5 ParseHTML 解码结果不符: %+v", itemsBig5)
		}
	})

	t.Run("GBK站内信列表与详情页HTML转码", func(t *testing.T) {
		listHTML := encodeTestBytes(t, "gbk", `<html><head><meta charset="gbk"></head><body>
<table>
  <tr>
    <td><img alt="Unread" src="pic/unread.gif"/></td>
    <td><a href="messages.php?action=viewmessage&id=888"><b>考核通知标题</b></a></td>
    <td>系统</td>
    <td>2025-12-01 10:00:00</td>
  </tr>
</table></body></html>`)
		msgs := ParseNexusPHPUnreadMessagesHTML(listHTML, "https://tracker.example.test", "tracker.example.test", "TestSite", false)
		if len(msgs) != 1 || msgs[0].Title != "考核通知标题" {
			t.Fatalf("GBK 站内信列表解码失败: %+v", msgs)
		}

		detailHTML := encodeTestBytes(t, "gb18030", `<html><head><meta charset="gb18030"></head><body>
<div class="message-body">欢迎来到测试站点，请在三十天内完成新手考核。</div>
</body></html>`)
		detail := ExtractNexusPHPMessageDetail(detailHTML)
		if !strings.Contains(detail, "欢迎来到测试站点") || !strings.Contains(detail, "新手考核") {
			t.Fatalf("GB18030 站内信详情解码失败: got=%q", detail)
		}
	})
}

func TestBatchH06_Loop3_03_FileSizeNBSPAndPB(t *testing.T) {
	const (
		gb = int64(1024 * 1024 * 1024)
		pb = int64(1024 * 1024 * 1024 * 1024 * 1024)
	)
	cases := []struct {
		in   string
		want int64
	}{
		{"12.50\u00a0GB", int64(12.5 * float64(gb))},
		{"1.50 PB", int64(1.5 * float64(pb))},
		{"2 PiB", 2 * pb},
		{"2.5\u3000PiB", int64(2.5 * float64(pb))},
		{"999999999999 PB", math.MaxInt64},
	}
	for _, tc := range cases {
		if got := ParseFileSizeBytes(tc.in); got != tc.want {
			t.Errorf("ParseFileSizeBytes(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
	if !isStrictFileSizeText("12.50\u00a0GB") || !isStrictFileSizeText("1.50 PB") || !isStrictFileSizeText("2 PiB") {
		t.Fatalf("isStrictFileSizeText 未识别 NBSP 或 PB/PiB")
	}

	eng := NewUserDataEngine(nil)
	htmlPage := `<html><body><div id="info_block">欢迎回来 <a href="userdetails.php?id=7">test_user</a> 上传量: 1.50` + "\u00a0" + `PB 下载量: 2.00 PiB</div></body></html>`
	ud, err := eng.ParsePayload("NexusPhp", []byte(htmlPage), &ResolvedSite{Def: SiteDefinition{Domain: "tracker.example.test", Name: "TestSite"}})
	if err != nil {
		t.Fatalf("ParsePayload 失败: %v", err)
	}
	if ud.Upload != int64(1.5*float64(pb)) || ud.Download != 2*pb {
		t.Fatalf("HTML 用户数据 PB/PiB 与 NBSP 解析错误: up=%d down=%d", ud.Upload, ud.Download)
	}
}

func TestBatchH06_Loop3_04_JSONAPIErrorEnvelopeAndAuthFailed(t *testing.T) {
	eng := NewUserDataEngine(nil)
	site := &ResolvedSite{
		Def:     SiteDefinition{Name: "TestSite", Domain: "tracker.example.test"},
		Runtime: RuntimeSiteConfig{ID: 1, Name: "TestSite", Domain: "tracker.example.test"},
	}

	t.Run("5种JSON schema HTTP 200返回code=401时必须报错且标记AuthFailed", func(t *testing.T) {
		body := []byte(`{"code":401,"message":"unauthorized","data":null}`)
		for _, schema := range []string{"MTorrent", "SunnyPT", "RousiPro", "Gazelle", "Unit3d"} {
			ud, err := eng.ParsePayload(schema, body, site)
			if err == nil {
				t.Fatalf("schema=%s 对 {code:401,data:null} 静默放行，未报错", schema)
			}
			if ud == nil || !ud.AuthFailed {
				t.Fatalf("schema=%s 未标记 AuthFailed=true: ud=%+v err=%v", schema, ud, err)
			}
			if !IsAuthFailedError(err) {
				t.Fatalf("schema=%s 错误未被 IsAuthFailedError 识别: err=%v", schema, err)
			}
		}
	})

	t.Run("Gazelle failure与Unit3D Unauthenticated与非鉴权500区分", func(t *testing.T) {
		ud, err := eng.ParsePayload("Gazelle", []byte(`{"status":"failure","error":"bad credentials"}`), site)
		if err == nil || ud == nil || !ud.AuthFailed || !IsAuthFailedError(err) {
			t.Fatalf("Gazelle bad credentials 应判为 AuthFailed: ud=%+v err=%v", ud, err)
		}

		ud2, err2 := eng.ParsePayload("Unit3d", []byte(`{"message":"Unauthenticated."}`), site)
		if err2 == nil || ud2 == nil || !ud2.AuthFailed || !IsAuthFailedError(err2) {
			t.Fatalf("Unit3d Unauthenticated 应判为 AuthFailed: ud=%+v err=%v", ud2, err2)
		}

		ud500, err500 := eng.ParsePayload("MTorrent", []byte(`{"code":500,"message":"server busy","data":null}`), site)
		if err500 == nil {
			t.Fatalf("code=500 必须返回错误")
		}
		if (ud500 != nil && ud500.AuthFailed) || IsAuthFailedError(err500) {
			t.Fatalf("code=500 不应误判为 AuthFailed: ud=%+v err=%v", ud500, err500)
		}
	})

	t.Run("正常零数据新账号不被误判", func(t *testing.T) {
		ud, err := eng.ParsePayload("MTorrent", []byte(`{"code":"0","message":"SUCCESS","data":{"id":"42","username":"newbie","memberCount":{"uploaded":"0","downloaded":"0"}}}`), site)
		if err != nil {
			t.Fatalf("正常零数据响应被误判失败: %v", err)
		}
		if ud.AuthFailed || ud.Username != "newbie" || ud.Upload != 0 || ud.Download != 0 {
			t.Fatalf("正常零数据解析结果异常: %+v", ud)
		}

		udG, errG := eng.ParsePayload("Gazelle", []byte(`{"status":"success","response":{"id":9,"username":"zero_user","userstats":{"uploaded":0,"downloaded":0}}}`), site)
		if errG != nil || udG.AuthFailed || udG.Username != "zero_user" {
			t.Fatalf("Gazelle 正常零数据解析异常: ud=%+v err=%v", udG, errG)
		}
	})

	t.Run("FetchAndParseWithClient端到端HTTP 200业务401拦截", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":401,"data":null}`))
		}))
		defer srv.Close()

		rs := &ResolvedSite{
			Def:     SiteDefinition{Name: "TestSite", Domain: "tracker.example.test", Schema: "MTorrent", APIURL: srv.URL},
			Runtime: RuntimeSiteConfig{ID: 1, Name: "TestSite", Domain: "tracker.example.test", URL: srv.URL, APIKey: "placeholder_key"},
		}
		ud, err := eng.FetchAndParseWithClient(context.Background(), srv.Client(), rs)
		if err == nil || ud == nil || !ud.AuthFailed || !IsAuthFailedError(err) {
			t.Fatalf("FetchAndParseWithClient 应拦截 HTTP 200 code=401: ud=%+v err=%v", ud, err)
		}
	})
}

type h06RoundTripFunc func(*http.Request) (*http.Response, error)

func (f h06RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBatchH06_Loop3_05_TorrentFetchSSRFAndTrimAndMTorrent(t *testing.T) {
	t.Run("302重定向至回环地址触发SSRF拦截", func(t *testing.T) {
		var secretHits atomic.Int32
		internalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			secretHits.Add(1)
			_, _ = w.Write(buildValidTestTorrentBytes("secret.mkv"))
		}))
		defer internalSrv.Close()

		outerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, internalSrv.URL+"/internal.torrent", http.StatusFound)
		}))
		defer outerSrv.Close()

		_, err := FetchTorrent(context.Background(), outerSrv.Client(), TorrentFetchOptions{
			URL:      outerSrv.URL + "/download.php?id=1",
			SiteName: "TestSite",
		})
		if err == nil {
			t.Fatalf("302 跳转回环地址必须被 SSRF 防护阻断")
		}
		if secretHits.Load() != 0 {
			t.Fatalf("内网回环目标被实际命中 %d 次，SSRF 绕过未堵住", secretHits.Load())
		}
	})

	t.Run("前导空白种子在ValidateTorrent前已完成TrimSpace且返回干净字节", func(t *testing.T) {
		clean := buildValidTestTorrentBytes("trimmed.1080p.mkv")
		dirty := append([]byte("  \n\t "), clean...)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(dirty)
		}))
		defer srv.Close()

		var validatedFirst byte
		res, err := FetchTorrent(context.Background(), srv.Client(), TorrentFetchOptions{
			URL:      srv.URL + "/download.php?id=2",
			SiteName: "TestSite",
			ValidateTorrent: func(b []byte) error {
				if len(b) == 0 || b[0] != 'd' {
					return errors.New("not starting with d")
				}
				validatedFirst = b[0]
				return nil
			},
		})
		if err != nil {
			t.Fatalf("带前导空白的合法种子应校验通过: %v", err)
		}
		if validatedFirst != 'd' || len(res.TorrentBytes) == 0 || res.TorrentBytes[0] != 'd' {
			t.Fatalf("返回或校验字节未清除前导空白: first=%q", res.TorrentBytes[:min(4, len(res.TorrentBytes))])
		}
	})

	t.Run("ExchangeMTorrentDlToken禁止HTTPS降级为HTTP并检测+1截断超限", func(t *testing.T) {
		// 1) 重定向 HTTPS -> HTTP 降级
		downgradeRedirectCli := &http.Client{
			Transport: h06RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Scheme == "https" {
					return &http.Response{
						StatusCode: http.StatusFound,
						Header:     http.Header{"Location": []string{"http://api.tracker.example.test/api/torrent/genDlToken"}},
						Body:       io.NopCloser(strings.NewReader("")),
						Request:    req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"code":"0","data":"http://dl.tracker.example.test/1.torrent"}`)),
					Request:    req,
				}, nil
			}),
		}
		_, err := ExchangeMTorrentDlToken(context.Background(), downgradeRedirectCli, "https://api.tracker.example.test/api/torrent/genDlToken?id=99", "placeholder_key", "", "", "TestSite")
		if err == nil || !strings.Contains(err.Error(), "HTTPS") {
			t.Fatalf("HTTPS→HTTP 重定向降级应被阻断，实际 err=%v", err)
		}

		// 2) 换票响应返回 HTTP 明文下载地址（源为 HTTPS）
		downgradeBodyCli := &http.Client{
			Transport: h06RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				payload, _ := json.Marshal(map[string]any{
					"code": "0",
					"data": "http://dl.tracker.example.test/99.torrent",
				})
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(payload)),
					Request:    req,
				}, nil
			}),
		}
		_, err = ExchangeMTorrentDlToken(context.Background(), downgradeBodyCli, "https://api.tracker.example.test/api/torrent/genDlToken?id=99", "placeholder_key", "", "", "TestSite")
		if !errors.Is(err, ErrTorrentRedirectBlocked) {
			t.Fatalf("HTTPS 换票返回 HTTP 下载链接应被拦截，实际 err=%v", err)
		}

		// 3) 换票响应超过 2MiB (+1 截断探测)
		oversizedCli := &http.Client{
			Transport: h06RoundTripFunc(func(req *http.Request) (*http.Response, error) {
				big := bytes.Repeat([]byte("a"), maxMTorrentRespBytes+16)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewReader(big)),
					Request:    req,
				}, nil
			}),
		}
		_, err = ExchangeMTorrentDlToken(context.Background(), oversizedCli, "https://api.tracker.example.test/api/torrent/genDlToken?id=99", "placeholder_key", "", "", "TestSite")
		if !errors.Is(err, ErrTorrentInvalidContent) || !strings.Contains(err.Error(), "2MiB") {
			t.Fatalf("超过 2MiB 换票响应应报超限错误，实际 err=%v", err)
		}
	})
}

func TestBatchH06_Loop3_07_NumericCommaAndFloatString(t *testing.T) {
	if got := jsonInt64("1,024"); got != 1024 {
		t.Errorf("jsonInt64(\"1,024\") = %d, want 1024", got)
	}
	if got := jsonInt64("12.0"); got != 12 {
		t.Errorf("jsonInt64(\"12.0\") = %d, want 12", got)
	}
	if got := jsonInt("1,234"); got != 1234 {
		t.Errorf("jsonInt(\"1,234\") = %d, want 1234", got)
	}
	if got := jsonInt("45.0"); got != 45 {
		t.Errorf("jsonInt(\"45.0\") = %d, want 45", got)
	}
	if got := toFloat64("1,234.5", -1); got != 1234.5 {
		t.Errorf("toFloat64(\"1,234.5\") = %v, want 1234.5", got)
	}
	if got := toFloat64("\u00a02,500.25", -1); got != 2500.25 {
		t.Errorf("toFloat64 NBSP = %v, want 2500.25", got)
	}
}
