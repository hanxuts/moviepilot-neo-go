package chain

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

type ccRSSRoundTripFunc func(req *http.Request) (*http.Response, error)

func (f ccRSSRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type memCCRSSSiteRepo struct {
	mu           sync.Mutex
	sites        []indexer.RuntimeSiteConfig
	nextID       int64
	rssUpdatedBy map[int64]string
}

func (r *memCCRSSSiteRepo) ListActiveSites(_ context.Context) ([]indexer.RuntimeSiteConfig, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]indexer.RuntimeSiteConfig, 0, len(r.sites))
	for _, s := range r.sites {
		if s.IsActive {
			out = append(out, s)
		}
	}
	return out, nil
}

func (r *memCCRSSSiteRepo) ListAllSites(_ context.Context) ([]indexer.RuntimeSiteConfig, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]indexer.RuntimeSiteConfig, len(r.sites))
	copy(out, r.sites)
	return out, nil
}

func (r *memCCRSSSiteRepo) UpdateSiteCredentials(_ context.Context, siteID int64, cookie, ua string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.sites {
		if r.sites[i].ID == siteID {
			r.sites[i].Cookie = cookie
			if ua != "" {
				r.sites[i].UA = ua
			}
			return nil
		}
	}
	return nil
}

func (r *memCCRSSSiteRepo) UpdateSiteFromCookieCloud(_ context.Context, siteID int64, cookie, ua string, proxy bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range r.sites {
		if r.sites[i].ID == siteID {
			r.sites[i].Cookie = cookie
			if ua != "" {
				r.sites[i].UA = ua
			}
			r.sites[i].Proxy = proxy
			return nil
		}
	}
	return nil
}

func (r *memCCRSSSiteRepo) CreateSiteFromCookieCloud(_ context.Context, site indexer.RuntimeSiteConfig) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	site.ID = r.nextID
	r.sites = append(r.sites, site)
	return site.ID, nil
}

func (r *memCCRSSSiteRepo) UpdateSiteRSS(_ context.Context, siteID int64, rss string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rssUpdatedBy == nil {
		r.rssUpdatedBy = make(map[int64]string)
	}
	r.rssUpdatedBy[siteID] = rss
	for i := range r.sites {
		if r.sites[i].ID == siteID {
			r.sites[i].RSS = rss
			return nil
		}
	}
	return nil
}

func (r *memCCRSSSiteRepo) SaveSiteUserData(_ context.Context, _ *indexer.SiteUserData) error {
	return nil
}

func TestSiteChain_CookieCloudSyncAutoBackfillsAndPreservesCustomRSS(t *testing.T) {
	const (
		ccUUID = "test-rss-sync-uuid"
		ccPass = "test-rss-sync-pass"
	)
	plainCC, _ := json.Marshal(map[string]any{
		"cookie_data": map[string][]map[string]string{
			"tracker-a.example": {
				{"domain": ".tracker-a.example", "name": "c_secure_uid", "value": "101"},
			},
			"tracker-b.example": {
				{"domain": ".tracker-b.example", "name": "c_secure_uid", "value": "202"},
			},
			"tracker-c.example": {
				{"domain": ".tracker-c.example", "name": "c_secure_uid", "value": "303"},
			},
			"tracker-e.example": {
				{"domain": ".tracker-e.example", "name": "c_secure_uid", "value": "404"},
			},
		},
	})
	encCC, err := indexer.EncryptCryptoJSAESCBC(plainCC, indexer.DeriveCookieCloudKey(ccUUID, ccPass), []byte("12345678"))
	if err != nil {
		t.Fatalf("加密 CookieCloud 测试载荷失败: %v", err)
	}
	ccEnvelope, _ := json.Marshal(map[string]string{
		"encrypted":  encCC,
		"user_agent": "Mozilla/5.0 TestBrowser",
	})

	var siteCGetRSSHits atomic.Int32
	var blacklistGetRSSHits atomic.Int32

	httpResp := func(req *http.Request, code int, ctype, body string) *http.Response {
		h := make(http.Header)
		h.Set("Content-Type", ctype)
		return &http.Response{
			StatusCode: code,
			Header:     h,
			Body:       io.NopCloser(bytes.NewBufferString(body)),
			Request:    req,
		}
	}

	stubClient := &http.Client{
		Transport: ccRSSRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Host {
			case "cc.example.test":
				return httpResp(req, 200, "application/json", string(ccEnvelope)), nil
			case "tracker-a.example":
				if req.URL.Path == "/getrss.php" && req.Method == http.MethodGet {
					return httpResp(req, 200, "text/html", `<form action="getrss.php" method="post"><input type="checkbox" name="itemsmalldescr" value="1"><select name="showrows"><option value="50">50</option></select><input type="submit" value="ok"></form>`), nil
				}
				if req.URL.Path == "/getrss.php" && req.Method == http.MethodPost {
					return httpResp(req, 200, "text/html", `<a href="https://tracker-a.example/torrentrss.php?rows=50&amp;ismalldescr=1&amp;linktype=dl&amp;passkey=pk_site_a">dl</a>`), nil
				}
				return httpResp(req, 200, "text/html", `<a href="logout.php">退出</a>`), nil
			case "tracker-b.example":
				if req.URL.Path == "/getrss.php" && req.Method == http.MethodGet {
					return httpResp(req, 200, "text/html", `<form action="getrss.php" method="post"><input type="hidden" name="_token" value="site_b_tok"><input type="checkbox" name="itemsmalldescr" value="1"><select name="showrows"><option value="50">50</option></select><input type="submit" value="ok"></form>`), nil
				}
				if req.URL.Path == "/getrss.php" && req.Method == http.MethodPost {
					return httpResp(req, 200, "text/html", `<a href="https://tracker-b.example/torrentrss.php?rows=50&amp;ismalldescr=1&amp;linktype=dl&amp;passkey=pk_site_b">dl</a>`), nil
				}
				return httpResp(req, 200, "text/html", `<a href="logout.php">退出</a>`), nil
			case "tracker-c.example":
				if req.URL.Path == "/getrss.php" {
					siteCGetRSSHits.Add(1)
				}
				return httpResp(req, 200, "text/html", `<a href="logout.php">退出</a>`), nil
			case "tracker-e.example":
				if req.URL.Path == "/getrss.php" {
					blacklistGetRSSHits.Add(1)
				}
				return httpResp(req, 200, "text/html", `<a href="logout.php">退出</a>`), nil
			case "api.m-team.cc":
				if req.URL.Path == "/api/rss/genlink" && req.Header.Get("x-api-key") == "mt_ak_ok" {
					return httpResp(req, 200, "application/json", `{"code":"0","message":"SUCCESS","data":{"dlUrl":"https://rss.m-team.cc/api/rss/fetch?dl=1&pageSize=50&sign=mt_sig&t=1&uid=9"}}`), nil
				}
				return httpResp(req, 401, "application/json", `{}`), nil
			default:
				return httpResp(req, 404, "text/plain", "not found"), nil
			}
		}),
	}

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatalf("加载 BundleRegistry 失败: %v", err)
	}
	const customSiteCRSS = "https://tracker-c.example/torrentrss.php?rows=50&cat401=1&linktype=dl&rsskey=user_custom_keep"
	repo := &memCCRSSSiteRepo{
		nextID: 10,
		sites: []indexer.RuntimeSiteConfig{
			{ID: 1, Name: "TestSiteA", Domain: "tracker-a.example", URL: "https://tracker-a.example/", Cookie: "c_secure_uid=101", RSS: "", IsActive: true},
			{ID: 2, Name: "TestSiteB", Domain: "tracker-b.example", URL: "https://tracker-b.example/", Cookie: "c_secure_uid=202", RSS: "https://tracker-b.example/attendance.php", IsActive: true},
			{ID: 3, Name: "TestSiteC", Domain: "tracker-c.example", URL: "https://tracker-c.example/", Cookie: "c_secure_uid=303", RSS: customSiteCRSS, IsActive: true},
			{ID: 4, Name: "MTorrent-Proto", Domain: "m-team.cc", URL: "https://kp.m-team.cc/", APIKey: "mt_ak_ok", RSS: "", IsActive: true},
			{ID: 5, Name: "TestSiteE", Domain: "tracker-e.example", URL: "https://tracker-e.example/", Cookie: "c_secure_uid=404", RSS: "", IsActive: true},
		},
	}

	sc := NewSiteChain(reg, nil, nil, nil, repo)
	sc.SetHTTPClient(stubClient)

	rep, err := sc.SyncCookieCloudWithOptions(context.Background(), indexer.CookieCloudConfig{
		ServerURL: "https://cc.example.test",
		UUID:      ccUUID,
		Password:  ccPass,
	}, CookieCloudSyncOptions{
		Blacklist:     []string{"tracker-e.example"},
		OnlyOnInvalid: false,
	})
	if err != nil {
		t.Fatalf("SyncCookieCloudWithOptions 失败: %v", err)
	}

	// 1. tracker-a.example (空 RSS)、tracker-b.example (误填 attendance.php)、MTorrent 协议站 (APIKey 无 RSS) 全部按规范补全
	gotSiteA := repo.rssUpdatedBy[1]
	if gotSiteA != "https://tracker-a.example/torrentrss.php?rows=50&ismalldescr=1&linktype=dl&passkey=pk_site_a" {
		t.Fatalf("TestSiteA RSS 未按规范补全: %q", gotSiteA)
	}
	gotSiteB := repo.rssUpdatedBy[2]
	if gotSiteB != "https://tracker-b.example/torrentrss.php?rows=50&ismalldescr=1&linktype=dl&passkey=pk_site_b" {
		t.Fatalf("TestSiteB 误填 attendance.php 未自动修复: %q", gotSiteB)
	}
	gotMT := repo.rssUpdatedBy[4]
	if !strings.Contains(gotMT, "https://rss.m-team.cc/api/rss/fetch?dl=1") {
		t.Fatalf("MTorrent 官方 API RSS 未自动补全: %q", gotMT)
	}

	// 2. tracker-c.example 已有合法自定义 RSS，绝不能被覆盖或请求 getrss.php
	if _, touched := repo.rssUpdatedBy[3]; touched || siteCGetRSSHits.Load() != 0 {
		t.Fatalf("已有合法 RSS 不应被覆盖或探测: touched=%v hits=%d", touched, siteCGetRSSHits.Load())
	}
	if repo.sites[2].RSS != customSiteCRSS {
		t.Fatalf("自定义 RSS 被篡改: %q", repo.sites[2].RSS)
	}

	// 3. 黑名单站点 tracker-e.example 严格跳过
	if _, touched := repo.rssUpdatedBy[5]; touched || blacklistGetRSSHits.Load() != 0 {
		t.Fatalf("黑名单站点不应自动补全 RSS: touched=%v hits=%d", touched, blacklistGetRSSHits.Load())
	}

	// 4. 报告汇总包含 3 个已补全 RSS 域名
	if len(rep.RSSUpdatedDomains) != 3 {
		t.Fatalf("期望 RSSUpdatedDomains=3，实际=%v", rep.RSSUpdatedDomains)
	}
}

func TestSiteChain_CookieCloudSyncPreservesRuleIDCustomRSS(t *testing.T) {
	const (
		ccUUID        = "test-issue264-ruleid-uuid"
		ccPass        = "test-issue264-ruleid-pass"
		customRuleRSS = "https://pt-center.example.org/torrentrss.php?rule_id=2979&rsskey=rk1"
	)
	plainCC, _ := json.Marshal(map[string]any{
		"cookie_data": map[string][]map[string]string{
			"pt-center.example.org": {
				{"domain": ".pt-center.example.org", "name": "c_secure_uid", "value": "9001"},
			},
		},
	})
	encCC, err := indexer.EncryptCryptoJSAESCBC(plainCC, indexer.DeriveCookieCloudKey(ccUUID, ccPass), []byte("87654321"))
	if err != nil {
		t.Fatalf("加密 CookieCloud 测试载荷失败: %v", err)
	}
	ccEnvelope, _ := json.Marshal(map[string]string{
		"encrypted":  encCC,
		"user_agent": "Mozilla/5.0 TestBrowser",
	})

	var getRSSHits atomic.Int32
	stubClient := &http.Client{
		Transport: ccRSSRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			h := make(http.Header)
			switch req.URL.Host {
			case "cc.example.test":
				h.Set("Content-Type", "application/json")
				return &http.Response{
					StatusCode: 200,
					Header:     h,
					Body:       io.NopCloser(bytes.NewBuffer(ccEnvelope)),
					Request:    req,
				}, nil
			case "pt-center.example.org":
				if req.URL.Path == "/getrss.php" {
					getRSSHits.Add(1)
				}
				h.Set("Content-Type", "text/html")
				return &http.Response{
					StatusCode: 200,
					Header:     h,
					Body:       io.NopCloser(bytes.NewBufferString(`<a href="logout.php">退出</a>`)),
					Request:    req,
				}, nil
			default:
				return &http.Response{
					StatusCode: 404,
					Header:     h,
					Body:       io.NopCloser(bytes.NewBufferString("not found")),
					Request:    req,
				}, nil
			}
		}),
	}

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatalf("加载 BundleRegistry 失败: %v", err)
	}
	repo := &memCCRSSSiteRepo{
		nextID: 1,
		sites: []indexer.RuntimeSiteConfig{
			{
				ID:       1,
				Name:     "TestSite",
				Domain:   "pt-center.example.org",
				URL:      "https://pt-center.example.org/",
				Cookie:   "c_secure_uid=old_val",
				RSS:      customRuleRSS,
				IsActive: true,
			},
		},
	}

	sc := NewSiteChain(reg, nil, nil, nil, repo)
	sc.SetHTTPClient(stubClient)

	rep, err := sc.SyncCookieCloudWithOptions(context.Background(), indexer.CookieCloudConfig{
		ServerURL: "https://cc.example.test",
		UUID:      ccUUID,
		Password:  ccPass,
	}, CookieCloudSyncOptions{OnlyOnInvalid: false})
	if err != nil {
		t.Fatalf("SyncCookieCloudWithOptions 失败: %v", err)
	}
	if getRSSHits.Load() != 0 {
		t.Fatalf("已有 rule_id 自定义 RSS 不应触发 getrss.php 探测，实际 hits=%d", getRSSHits.Load())
	}
	if _, touched := repo.rssUpdatedBy[1]; touched {
		t.Fatalf("已有 rule_id 自定义 RSS 绝不能被 UpdateSiteRSS 覆盖，实际=%q", repo.rssUpdatedBy[1])
	}
	if repo.sites[0].RSS != customRuleRSS {
		t.Fatalf("站点自定义 RSS 被意外修改:\nwant=%s\ngot =%s", customRuleRSS, repo.sites[0].RSS)
	}
	if len(rep.RSSUpdatedDomains) != 0 {
		t.Fatalf("期望 RSSUpdatedDomains 为空，实际=%v", rep.RSSUpdatedDomains)
	}
}
