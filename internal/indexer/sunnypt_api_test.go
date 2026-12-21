package indexer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestSunnyPT_BundleAndAPICompat(t *testing.T) {
	reg, err := NewBundleRegistry("")
	if err != nil {
		t.Fatalf("NewBundleRegistry failed: %v", err)
	}
	def, ok := reg.MatchCatalogSite("sunnypt.top")
	if !ok {
		t.Fatal("内置站点包未匹配到 sunnypt.top")
	}
	if def.Schema != "SunnyPT" {
		t.Fatalf("期望 Schema=SunnyPT，实际=%q", def.Schema)
	}
	if def.APIURL != "https://api.sunnypt.top/api/v1/mp" {
		t.Fatalf("期望 APIURL=https://api.sunnypt.top/api/v1/mp，实际=%q", def.APIURL)
	}
	authSites := reg.GetAuthSites()
	sunnyAuth, ok := authSites["sunny"]
	if !ok {
		t.Fatal("内置认证站点缺少 sunny")
	}
	if sunnyAuth.BaseURL != "https://api.sunnypt.top" || sunnyAuth.Endpoint != "/api/v1/mp/profile" {
		t.Fatalf("sunny 认证端点配置不符合契约: base=%q endpoint=%q", sunnyAuth.BaseURL, sunnyAuth.Endpoint)
	}
}

func TestSunnyPT_ProfileSearchMessages_And_SiteAuthHeaders(t *testing.T) {
	var seenPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.URL.RequestURI())
		if got := r.Header.Get("X-API-Key"); got != "test-sunny-key" {
			t.Errorf("请求 %s 缺少正确 X-API-Key，got=%q", r.URL.Path, got)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("请求 %s 严禁发送 Authorization，got=%q", r.URL.Path, got)
		}
		if got := r.Header.Get("Cookie"); got != "" {
			t.Errorf("请求 %s 严禁发送 Cookie，got=%q", r.URL.Path, got)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		switch r.URL.Path {
		case "/api/v1/mp/profile":
			_, _ = w.Write([]byte(`{
				"code": 0, "msg": "ok",
				"data": {
					"id": 1001, "username": "sunnyuser", "class": 2, "level": "Power User",
					"registered_at": "2025-01-01T12:00:00+08:00",
					"uploaded": 1099511627776, "downloaded": 536870912000, "ratio": 2.048,
					"bonus": 12345.6, "seeding_count": 30, "seeding_size": 2147483648000,
					"leeching_count": 1, "leeching_size": 10737418240, "unread_messages": 2,
					"download_allowed": true
				}
			}`))
		case "/api/v1/mp/torrents":
			_, _ = w.Write([]byte(`{
				"code": 0, "msg": "ok",
				"data": {
					"items": [{
						"id": 1234567,
						"title": "Movie.2026.2160p.WEB-DL.H.265-GROUP",
						"subtitle": "电影中文副标题",
						"media_type": "movie",
						"category": {"id": 401, "name": "电影"},
						"size": 21474836480,
						"created_at": "2026-07-21T14:00:00+08:00",
						"seeders": 15, "leechers": 2, "completed": 30,
						"imdb_id": "tt1234567", "tmdb_id": 1234567,
						"tags": ["中字", "HDR"], "hit_and_run": true,
						"promotion": {"is_active": true, "up_multiplier": 2.0, "down_multiplier": 0.0, "until": "2026-07-23T14:00:00+08:00"},
						"details_url": "https://tracker-sunny.example/torrent/1234567"
					}, {
						"id": 1234568,
						"title": "Movie.ExpiredPromo.2026.1080p-GROUP",
						"subtitle": "促销已过期",
						"media_type": "movie",
						"category": {"id": 401, "name": "电影"},
						"size": 1073741824,
						"created_at": "2026-07-21T14:00:00+08:00",
						"seeders": 3, "leechers": 1, "completed": 5,
						"promotion": {"is_active": false, "up_multiplier": 2.0, "down_multiplier": 0.0, "until": null},
						"details_url": "https://tracker-sunny.example/torrent/1234568"
					}],
					"page": 1, "page_size": 100, "total": 2, "has_more": false
				}
			}`))
		case "/api/v1/mp/messages":
			if r.URL.Query().Get("unread_only") != "true" {
				t.Errorf("messages 应传 unread_only=true，got=%q", r.URL.RawQuery)
			}
			_, _ = w.Write([]byte(`{
				"code": 0, "msg": "ok",
				"data": {
					"items": [{
						"id": 9001001,
						"title": "种子审核通过",
						"content": "你发布的种子已审核通过。",
						"created_at": "2026-07-21T16:30:00+08:00",
						"unread": true,
						"link": "https://tracker-sunny.example/torrent/1234567"
					}],
					"page": 1, "page_size": 100, "total": 1, "unread_count": 75, "has_more": false
				}
			}`))
		default:
			t.Errorf("未预期的请求路径: %s", r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	site := &ResolvedSite{
		Def: SiteDefinition{
			ID:     "sunnypt",
			Name:   "SunnyMock",
			Domain: "tracker-sunny.example",
			URL:    "https://tracker-sunny.example/",
			APIURL: srv.URL + "/api/v1/mp",
			Parser: "SunnyPT",
			Schema: "SunnyPT",
		},
		Runtime: RuntimeSiteConfig{
			ID:     1,
			Name:   "SunnyMock",
			Domain: "tracker-sunny.example",
			URL:    "https://tracker-sunny.example/",
			APIKey: "test-sunny-key",
			Cookie: "web=should-not-be-sent",
		},
	}

	// 1. UserData profile
	udEng := NewUserDataEngine(srv.Client())
	ud, err := udEng.FetchAndParseWithClient(context.Background(), srv.Client(), site)
	if err != nil {
		t.Fatalf("FetchUserData failed: %v", err)
	}
	if ud.Username != "sunnyuser" || ud.UserLevel != "Power User" || ud.Seeding != 30 ||
		ud.LeechingSize != 10737418240 || ud.MessageUnread != 2 ||
		ud.JoinAt != "2025-01-01T12:00:00+08:00" || ud.Upload != 1099511627776 {
		t.Fatalf("SunnyPT 用户数据解析不符合预期: %+v", ud)
	}

	// 2. Torrents search（校验百万级整数 ID 不变科学计数法、tags/category/until 映射、is_active=false 不误标 Free）
	adapter := &sunnyPTAdapter{cli: srv.Client()}
	res, err := adapter.Search(context.Background(), site, "tt1234567", domain.MediaTypeMovie, "401", 0)
	if err != nil {
		t.Fatalf("sunnyPTAdapter.Search failed: %v", err)
	}
	if len(res.Torrents) != 2 {
		t.Fatalf("期望 2 条种子，实际 %d", len(res.Torrents))
	}
	tr := res.Torrents[0]
	if tr.Title != "Movie.2026.2160p.WEB-DL.H.265-GROUP" ||
		tr.PageURL != "https://tracker-sunny.example/torrent/1234567" ||
		tr.TMDBID != 1234567 || tr.Category != "电影" || len(tr.Labels) != 2 ||
		tr.FreeDate != "2026-07-23T14:00:00+08:00" ||
		tr.UploadVolumeFactor != 2.0 || tr.DownloadVolumeFactor != 0.0 || !tr.HitAndRun {
		t.Fatalf("SunnyPT 种子字段解析不符合预期: %+v", tr)
	}
	trExpired := res.Torrents[1]
	if trExpired.DownloadVolumeFactor != 1.0 || trExpired.UploadVolumeFactor != 1.0 || trExpired.FreeDate != "" {
		t.Fatalf("promotion.is_active=false 不应误判为促销免费: %+v", trExpired)
	}

	// 3. Unread messages（校验百万级 ID 与 unread_count）
	msgRes, err := udEng.FetchUnreadMessages(context.Background(), srv.Client(), site)
	if err != nil {
		t.Fatalf("FetchUnreadMessages failed: %v", err)
	}
	if len(msgRes.Messages) != 1 || msgRes.Messages[0].ID != "9001001" || msgRes.TotalUnread != 75 || msgRes.Messages[0].Title != "种子审核通过" {
		t.Fatalf("SunnyPT 未读消息解析不符合预期: %+v", msgRes)
	}

	// 4. SiteAuth sunny_apikey 仅发送 X-API-Key 且校验 JSON code=0
	authReq, err := buildAuthHTTPRequest(context.Background(), "sunny", srv.URL, AuthSiteSpec{
		Protocol: "sunny_apikey",
		BaseURL:  srv.URL,
		Endpoint: "/api/v1/mp/profile",
	}, map[string]string{"apikey": "test-sunny-key"})
	if err != nil {
		t.Fatalf("buildAuthHTTPRequest failed: %v", err)
	}
	if authReq.Header.Get("X-API-Key") != "test-sunny-key" || authReq.Header.Get("Authorization") != "" {
		t.Fatalf("sunny_apikey 认证头不符合预期: x-api-key=%q auth=%q", authReq.Header.Get("X-API-Key"), authReq.Header.Get("Authorization"))
	}
	if diag, _ := classifyAuthHTTPResponse(http.StatusOK, `<html>unexpected error</html>`, "sunny_apikey", "/api/v1/mp/profile"); diag == DiagOK {
		t.Fatalf("sunny_apikey 收到非 JSON 200 响应不应判 DiagOK")
	}
	if diag, _ := classifyAuthHTTPResponse(http.StatusOK, `{"code":401001,"msg":"revoked","data":null}`, "sunny_apikey", "/api/v1/mp/profile"); diag != DiagInvalidCredentials {
		t.Fatalf("sunny_apikey 业务码 401001 应判 DiagInvalidCredentials，实际=%v", diag)
	}
}

func TestSunnyPT_EnvelopeErrorsAndNoCookieFallback(t *testing.T) {
	var sawMessagesPHP bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/messages.php":
			sawMessagesPHP = true
			w.WriteHeader(http.StatusOK)
		case "/api/v1/mp/profile", "/api/v1/mp/torrents":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":401001,"msg":"api key revoked","data":null}`))
		case "/api/v1/mp/messages":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"code":503001,"msg":"redis down","data":null}`))
		}
	}))
	defer srv.Close()

	site := &ResolvedSite{
		Def: SiteDefinition{
			ID:     "sunnypt",
			Name:   "SunnyMock",
			Domain: "tracker-sunny.example",
			URL:    srv.URL,
			APIURL: srv.URL + "/api/v1/mp",
			Parser: "SunnyPT",
			Schema: "SunnyPT",
		},
		Runtime: RuntimeSiteConfig{
			ID:     1,
			Name:   "SunnyMock",
			Domain: "tracker-sunny.example",
			URL:    srv.URL,
			APIKey: "revoked-key",
			Cookie: "web_session=must-never-be-used",
		},
	}

	udEng := NewUserDataEngine(srv.Client())
	ud, err := udEng.FetchAndParseWithClient(context.Background(), srv.Client(), site)
	if err == nil || ud == nil || !ud.AuthFailed {
		t.Fatalf("HTTP 200 code=401001 必须触发 AuthFailed 错误而非返回全 0 成功: ud=%+v err=%v", ud, err)
	}

	adapter := &sunnyPTAdapter{cli: srv.Client()}
	sr, err := adapter.Search(context.Background(), site, "test", domain.MediaTypeMovie, "", 0)
	if err == nil || !sr.AuthFailed {
		t.Fatalf("torrents HTTP 200 code=401001 必须返回 AuthFailed 错误: sr=%+v err=%v", sr, err)
	}

	if _, err := udEng.FetchUnreadMessages(context.Background(), srv.Client(), site); err == nil {
		t.Fatalf("messages HTTP 503 必须返回错误而非静默吞错")
	}
	if sawMessagesPHP {
		t.Fatalf("SunnyPT 消息失败时严禁回退请求 NexusPHP /messages.php 并发送 Cookie")
	}
}
