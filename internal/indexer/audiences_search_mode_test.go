package indexer

import (
	"net/url"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBuildSearchURLAudiencesSearchMode(t *testing.T) {
	audiencesSite := &ResolvedSite{
		Def: SiteDefinition{
			Domain: "audiences.me",
			Name:   "观众",
			URL:    "https://audiences.me/",
			Schema: "NexusAudiences",
			Search: &SearchConfig{
				Paths: []SearchPath{{Path: "torrents.php"}},
				Params: map[string]any{
					"search":      "{keyword}",
					"search_area": "4",
				},
			},
		},
	}
	otherSite := &ResolvedSite{
		Def: SiteDefinition{
			Domain: "hdsky.me",
			Name:   "HDSky",
			URL:    "https://hdsky.me/",
			Schema: "NexusPhp",
			Search: &SearchConfig{
				Paths: []SearchPath{{Path: "torrents.php"}},
				Params: map[string]any{
					"search":      "{keyword}",
					"search_area": "4",
				},
			},
		},
	}

	cases := []struct {
		name     string
		site     *ResolvedSite
		keyword  string
		wantMode string
		wantArea string
	}{
		{
			name:     "观众站中文单片名切精确匹配绕过全文漏索引",
			site:     audiencesSite,
			keyword:  "火旺",
			wantMode: "2",
			wantArea: "0",
		},
		{
			name:     "观众站带空格多词组合保持AND分词检索",
			site:     audiencesSite,
			keyword:  "火旺 1080p",
			wantMode: "0",
			wantArea: "0",
		},
		{
			name:     "观众站英文片名保持默认模式",
			site:     audiencesSite,
			keyword:  "Dao of the Bizarre Immortal",
			wantMode: "0",
			wantArea: "0",
		},
		{
			name:     "观众站IMDb检索保持默认模式与area=4",
			site:     audiencesSite,
			keyword:  "tt0111161",
			wantMode: "0",
			wantArea: "4",
		},
		{
			name:     "其他NexusPHP站点中文检索保持search_mode=0",
			site:     otherSite,
			keyword:  "火旺",
			wantMode: "0",
			wantArea: "0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spider := NewHTMLSpider(tc.site, nil, nil)
			rawURL, err := spider.BuildSearchURL(tc.keyword, domain.MediaTypeTV, "", 0)
			if err != nil {
				t.Fatalf("BuildSearchURL failed: %v", err)
			}
			parsed, err := url.Parse(rawURL)
			if err != nil {
				t.Fatalf("url.Parse(%q) failed: %v", rawURL, err)
			}
			q := parsed.Query()
			if got := q.Get("search_mode"); got != tc.wantMode {
				t.Fatalf("keyword=%q search_mode=%q, want %q (url=%s)", tc.keyword, got, tc.wantMode, rawURL)
			}
			if got := q.Get("search_area"); got != tc.wantArea {
				t.Fatalf("keyword=%q search_area=%q, want %q (url=%s)", tc.keyword, got, tc.wantArea, rawURL)
			}
		})
	}
}
