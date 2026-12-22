package indexer

import (
	"strings"
	"testing"
)

func TestResolveSiteSubdomainAndURLHostFallback(t *testing.T) {
	reg, err := NewBundleRegistry("")
	if err != nil {
		t.Fatalf("NewBundleRegistry 失败: %v", err)
	}

	t.Run("kp.m-team.cc 与 xp.m-team.io 解析到内置 MTorrent 定义且保留用户 URL", func(t *testing.T) {
		cases := []struct {
			domain         string
			url            string
			wantCanonDom   string
			wantAPIURLHint string
		}{
			{
				domain:         "kp.m-team.cc",
				url:            "https://kp.m-team.cc/",
				wantCanonDom:   "m-team.cc",
				wantAPIURLHint: "https://api.m-team.cc/api",
			},
			{
				domain:         "xp.m-team.io",
				url:            "https://xp.m-team.io/",
				wantCanonDom:   "m-team.io",
				wantAPIURLHint: "https://api.m-team.",
			},
		}
		for _, tc := range cases {
			rt := &RuntimeSiteConfig{
				ID:       100,
				Name:     "M-Team",
				Domain:   tc.domain,
				URL:      tc.url,
				APIKey:   "mock-ak",
				IsActive: true,
			}
			// 私有站门禁：authLevel < 2 必须被拦截
			if _, ok := reg.ResolveSite(tc.domain, 1, rt); ok {
				t.Fatalf("未认证 (authLevel=1) 时私有站 %s 不应解锁", tc.domain)
			}

			rs, ok := reg.ResolveSite(tc.domain, 2, rt)
			if !ok || rs == nil {
				t.Fatalf("ResolveSite(%s, 2) 失败", tc.domain)
			}
			if !strings.EqualFold(rs.Def.Schema, "MTorrent") {
				t.Fatalf("%s 期望命中 MTorrent schema，实际=%q", tc.domain, rs.Def.Schema)
			}
			if rs.Def.Domain != tc.wantCanonDom {
				t.Fatalf("%s 规范域名应保持 %s，实际=%q", tc.domain, tc.wantCanonDom, rs.Def.Domain)
			}
			if rs.Def.URL != tc.url {
				t.Fatalf("%s Def.URL 应沿用用户输入 %s，实际=%q", tc.domain, tc.url, rs.Def.URL)
			}
			if !strings.HasPrefix(strings.ToLower(rs.Def.APIURL), tc.wantAPIURLHint) {
				t.Fatalf("%s Def.APIURL 期望前缀 %s，实际=%q", tc.domain, tc.wantAPIURLHint, rs.Def.APIURL)
			}
			targetURL, method, headers := buildUserDataRequest(rs, rs.Def.Schema)
			if method != "POST" || !strings.HasSuffix(targetURL, "/member/profile") || !strings.Contains(targetURL, "api.m-team.") {
				t.Fatalf("%s 用户数据请求构造错误: method=%s url=%s", tc.domain, method, targetURL)
			}
			if headers["x-api-key"] != "mock-ak" {
				t.Fatalf("%s 缺少 x-api-key 请求头: %+v", tc.domain, headers)
			}
		}
	})

	t.Run("pt.0ff.cc 与 share.dmhy.org 等子域解析与缓存隔离", func(t *testing.T) {
		if _, ok := reg.ResolveSite("pt.0ff.cc", 1, nil); ok {
			t.Fatal("pt.0ff.cc 为私有站，authLevel=1 时不应解锁")
		}
		off, ok := reg.ResolveSite("pt.0ff.cc", 2, &RuntimeSiteConfig{
			ID:       201,
			Name:     "OffPT",
			Domain:   "pt.0ff.cc",
			URL:      "https://pt.0ff.cc/",
			IsActive: true,
		})
		if !ok || off == nil || off.Def.Domain != "0ff.cc" || off.Def.URL != "https://pt.0ff.cc/" {
			t.Fatalf("pt.0ff.cc 解析异常: ok=%v rs=%+v", ok, off)
		}

		// 验证同子域不同 URL 不会互相污染缓存
		offMirror, ok := reg.ResolveSite("pt.0ff.cc", 2, &RuntimeSiteConfig{
			ID:       202,
			Name:     "OffMirror",
			Domain:   "pt.0ff.cc",
			URL:      "https://mirror.0ff.cc/",
			IsActive: true,
		})
		if !ok || offMirror == nil || offMirror.Def.URL != "https://mirror.0ff.cc/" || offMirror.Def.Name != "OffMirror" {
			t.Fatalf("pt.0ff.cc 缓存隔离失败: %+v", offMirror)
		}
		if off.Def.URL != "https://pt.0ff.cc/" || off.Def.Name != "OffPT" {
			t.Fatalf("首次解析结果被污染: %+v", off.Def)
		}

		dmhy, ok := reg.ResolveSite("share.dmhy.org", 1, nil)
		if !ok || dmhy == nil || !dmhy.Def.Public || dmhy.Def.Domain != "dmhy.org" {
			t.Fatalf("share.dmhy.org 公开站解析异常: ok=%v rs=%+v", ok, dmhy)
		}
	})

	t.Run("历史脏 domain 通过 rt.URL 回退匹配目录且不污染同脏 domain 的其他 URL", func(t *testing.T) {
		rsMT, ok := reg.ResolveSite("legacy-custom.invalid", 2, &RuntimeSiteConfig{
			ID:       301,
			Name:     "LegacyMT",
			Domain:   "legacy-custom.invalid",
			URL:      "https://kp.m-team.cc/",
			APIKey:   "mock-ak",
			IsActive: true,
		})
		if !ok || rsMT == nil || rsMT.Def.Domain != "m-team.cc" || !strings.EqualFold(rsMT.Def.Schema, "MTorrent") {
			t.Fatalf("通过 rt.URL 回退匹配 m-team.cc 失败: ok=%v rs=%+v", ok, rsMT)
		}

		// 若同一脏 domain 下次传的是未收录普通 URL，不应错误命中缓存的 m-team.cc
		rsOther, ok := reg.ResolveSite("legacy-custom.invalid", 2, &RuntimeSiteConfig{
			ID:       302,
			Name:     "LegacyCustom",
			Domain:   "legacy-custom.invalid",
			URL:      "https://unlisted-custom.example.invalid/",
			IsActive: true,
		})
		if !ok || rsOther == nil || rsOther.Def.Domain != "legacy-custom.invalid" || strings.EqualFold(rsOther.Def.Schema, "MTorrent") {
			t.Fatalf("脏 domain 不应错误复用 rt.URL 缓存: ok=%v rs=%+v", ok, rsOther)
		}
	})
}
