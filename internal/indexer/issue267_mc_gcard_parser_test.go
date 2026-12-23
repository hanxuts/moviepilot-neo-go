package indexer

import (
	"strings"
	"testing"
)

func newIssue267TestSite(listSel string) *ResolvedSite {
	return &ResolvedSite{
		Def: SiteDefinition{
			Name:   "TestSite",
			Domain: "card-pt.example.org",
			URL:    "https://card-pt.example.org/",
			Schema: "NexusPhp",
			Torrents: &TorrentsConfig{
				List: ListSelectorConfig{
					Selector: listSel,
				},
				Fields: map[string]FieldConfig{
					"title":       {Selector: "table.torrentname a[href*='details.php']", Attribute: "title"},
					"description": {Selector: "table.torrentname td.embedded"},
					"details":     {Selector: "table.torrentname a[href*='details.php']", Attribute: "href"},
					"download":    {Selector: "a[href*='download.php']", Attribute: "href"},
					"size":        {Selector: "td:nth-child(5)"},
					"seeders":     {Selector: "td:nth-child(6)"},
					"leechers":    {Selector: "td:nth-child(7)"},
					"grabs":       {Selector: "td:nth-child(8)"},
				},
			},
		},
		Runtime: RuntimeSiteConfig{
			ID:     267,
			Name:   "TestSite",
			Domain: "card-pt.example.org",
			URL:    "https://card-pt.example.org/",
		},
	}
}

func TestIssue267_ParseMetricCountMatrix(t *testing.T) {
	cases := []struct {
		raw    string
		want   int
		wantOK bool
	}{
		{raw: "↑ 179", want: 179, wantOK: true},
		{raw: "↓ 1", want: 1, wantOK: true},
		{raw: "✓ 346", want: 346, wantOK: true},
		{raw: "✔ 5,678", want: 5678, wantOK: true},
		{raw: "↑ 1,234", want: 1234, wantOK: true},
		{raw: "▲ 0", want: 0, wantOK: true},
		{raw: "0", want: 0, wantOK: true},
		{raw: "1080p", want: 0, wantOK: false},
		{raw: "1.5 GB", want: 0, wantOK: false},
		{raw: "S07 · 单集", want: 0, wantOK: false},
		{raw: "↑ 179 ↓ 1 ✓ 346", want: 0, wantOK: false},
		{raw: "-5", want: 0, wantOK: false},
		{raw: "50%", want: 0, wantOK: false},
		{raw: ",", want: 0, wantOK: false},
		{raw: "1,,234", want: 0, wantOK: false},
	}

	for _, tc := range cases {
		got, ok := parseMetricCount(tc.raw)
		if ok != tc.wantOK || got != tc.want {
			t.Fatalf("parseMetricCount(%q) = (%d, %v), want (%d, %v)", tc.raw, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestIssue267_ModernMcGcardStandardLayout(t *testing.T) {
	htmlDoc := `<html><body><table class="torrents"><tbody>
	<tr class="mc-gcard">
		<td class="mc-gcard__col-cat"><a href="?cat=405"><img alt="Animations" title="Animations"/></a></td>
		<td class="mc-gcard__col-name">
			<div class="mc-gcard__row-title">
				<a href="details.php?id=12345" title="Cosmic Horizon S07E255 2026 2160p WEB-DL H265 DDP2.0-DemoWeb">[国创连载] 示例剧集 第05集 | 类型：动画 奇幻</a>
				<span class="mc-gcard__badge">S07 · 单集</span>
			</div>
			<div class="mc-gcard__row-sub">Cosmic Horizon S07E255 2026 2160p WEB-DL H265 DDP2.0-DemoWeb</div>
			<a href="download.php?id=12345">下载</a>
		</td>
		<td class="mc-gcard__col-time"><span title="2026-12-20 18:30:00">2小时前</span></td>
		<td class="mc-gcard__col-size">2.45 GB</td>
		<td class="mc-gcard__col-peers">
			<span class="mc-gcard__seed">↑ 179</span>
			<span class="mc-gcard__leech">↓ 1</span>
			<span class="mc-gcard__done">✓ 346</span>
		</td>
	</tr>
	<tr class="mc-gcard">
		<td class="mc-gcard__col-cat"><a href="?cat=405"><img alt="Animations" title="Animations"/></a></td>
		<td class="mc-gcard__col-name">
			<div class="mc-gcard__row-title">
				<a href="details.php?id=12346">[国创连载] 奇幻物语 第08集 | 类型：动画 悬疑</a>
				<span class="mc-gcard__badge">S01 · 单集</span>
			</div>
			<div class="mc-gcard__row-sub">Mystic Chronicle S01E08 2026 1080p WEB-DL H264 AAC-ExampleGroup</div>
			<a href="download.php?id=12346">下载</a>
		</td>
		<td class="mc-gcard__col-time"><span title="2026-12-20 17:15:00">3小时前</span></td>
		<td class="mc-gcard__col-size">1.18 GB</td>
		<td class="mc-gcard__col-peers">
			<span class="mc-gcard__seed">↑ 85</span>
			<span class="mc-gcard__leech">↓ 4</span>
			<span class="mc-gcard__done">✓ 210</span>
		</td>
	</tr>
	</tbody></table></body></html>`

	// 同时验证 fallback 路径（传统 :has(table.torrentname) 未命中）与常规 rows 循环路径（宽泛 tr 选择器命中）
	for _, tc := range []struct {
		name    string
		listSel string
	}{
		{name: "fallback_path", listSel: "table.torrents > tbody > tr:has(table.torrentname)"},
		{name: "regular_rows_path", listSel: "table.torrents > tbody > tr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp := NewHTMLSpider(newIssue267TestSite(tc.listSel), nil, nil)
			items, err := sp.ParseHTML(htmlDoc, false)
			if err != nil {
				t.Fatalf("ParseHTML failed: %v", err)
			}
			if len(items) != 2 {
				t.Fatalf("expected 2 items, got %d: %+v", len(items), items)
			}

			first := items[0]
			if first.Title != "Cosmic Horizon S07E255 2026 2160p WEB-DL H265 DDP2.0-DemoWeb" {
				t.Fatalf("item[0] Title mismatch: got=%q", first.Title)
			}
			if first.Description != "[国创连载] 示例剧集 第05集 | 类型：动画 奇幻" {
				t.Fatalf("item[0] Description mismatch: got=%q", first.Description)
			}
			if strings.Contains(first.Description, "S07") || strings.Contains(first.Description, "单集") {
				t.Fatalf("item[0] Description polluted by badge: %q", first.Description)
			}
			if first.Seeders != 179 || first.Peers != 1 || first.Grabs != 346 {
				t.Fatalf("item[0] peers mismatch: seeders=%d peers=%d grabs=%d", first.Seeders, first.Peers, first.Grabs)
			}
			if first.Size <= 0 {
				t.Fatalf("item[0] Size should be > 0, got %d", first.Size)
			}
			if first.PageURL != "https://card-pt.example.org/details.php?id=12345" {
				t.Fatalf("item[0] PageURL mismatch: %q", first.PageURL)
			}
			if first.Enclosure != "https://card-pt.example.org/download.php?id=12345" {
				t.Fatalf("item[0] Enclosure mismatch: %q", first.Enclosure)
			}

			second := items[1]
			if second.Title != "Mystic Chronicle S01E08 2026 1080p WEB-DL H264 AAC-ExampleGroup" {
				t.Fatalf("item[1] Title mismatch: got=%q", second.Title)
			}
			if second.Description != "[国创连载] 奇幻物语 第08集 | 类型：动画 悬疑" {
				t.Fatalf("item[1] Description mismatch: got=%q", second.Description)
			}
			if second.Seeders != 85 || second.Peers != 4 || second.Grabs != 210 {
				t.Fatalf("item[1] peers mismatch: seeders=%d peers=%d grabs=%d", second.Seeders, second.Peers, second.Grabs)
			}
			if second.Size <= 0 {
				t.Fatalf("item[1] Size should be > 0, got %d", second.Size)
			}
		})
	}
}

func TestIssue267_ModernMcGcardThousandsAndNestedIcons(t *testing.T) {
	// 覆盖千分位逗号、嵌套 <svg>/<i>/<span> 图标、6 列 <td> 防列偏移误覆盖、以及真 0 做种不被无关数字污染
	htmlDoc := `<html><body><table class="torrents"><tbody>
	<tr class="mc-gcard">
		<td class="mc-gcard__col-cat"><a href="?cat=401">Movie</a></td>
		<td class="mc-gcard__col-name">
			<div class="mc-gcard__row-title">
				<a href="details.php?id=22001">[电影] 星辰远征 2026 4K 杜比视界</a>
				<span class="mc-gcard__badge">4K · 官种</span>
			</div>
			<div class="mc-gcard__row-sub">Star Expedition 2026 2160p BluRay REMUX HEVC TrueHD-ExampleGroup</div>
		</td>
		<td class="mc-gcard__col-time"><time title="2026-12-21 10:00:00">1天前</time></td>
		<td class="mc-gcard__col-size"><svg width="12" height="12"><title>Size</title></svg> 48.60 GB</td>
		<td class="mc-gcard__col-peers">
			<span class="mc-gcard__seed"><svg viewBox="0 0 16 16"><title>Seeders</title><path d="M8 2l5 6H3z"/></svg> ↑ 1,234</span>
			<span class="mc-gcard__leech"><i class="icon-down"></i> ↓ 12</span>
			<span class="mc-gcard__done"><span class="mc-gcard__icon">✓</span> 5,678</span>
		</td>
		<td class="mc-gcard__col-act"><a href="download.php?id=22001">下载</a></td>
	</tr>
	<tr class="mc-gcard">
		<td class="mc-gcard__col-cat"><a href="?cat=402">TV</a></td>
		<td class="mc-gcard__col-name">
			<div class="mc-gcard__row-title">
				<a href="details.php?id=22002">[剧集] 零做种示例 第一季 第01集</a>
				<span>S01 · 单集</span>
			</div>
			<div class="mc-gcard__row-sub">Zero Seed Demo S01E01 2026 1080p WEB-DL H264-ExampleGroup</div>
		</td>
		<td class="mc-gcard__col-time"><span class="year-hint">2026</span></td>
		<td class="mc-gcard__col-size">1.50 GB</td>
		<td class="mc-gcard__col-peers">
			<span class="mc-gcard__seed"><svg><path d="M0 0"/></svg> 0</span>
			<span class="mc-gcard__leech">↓ 2</span>
			<span class="mc-gcard__done">✓ 9</span>
		</td>
		<td class="mc-gcard__col-act"><a href="download.php?id=22002">下载</a></td>
	</tr>
	</tbody></table></body></html>`

	sp := NewHTMLSpider(newIssue267TestSite("table.torrents > tbody > tr:has(table.torrentname)"), nil, nil)
	items, err := sp.ParseHTML(htmlDoc, false)
	if err != nil {
		t.Fatalf("ParseHTML failed: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}

	if items[0].Seeders != 1234 || items[0].Peers != 12 || items[0].Grabs != 5678 {
		t.Fatalf("item[0] metrics mismatch: seeders=%d peers=%d grabs=%d", items[0].Seeders, items[0].Peers, items[0].Grabs)
	}
	if items[0].Size <= 0 {
		t.Fatalf("item[0] Size should be > 0, got %d", items[0].Size)
	}
	if items[0].Title != "Star Expedition 2026 2160p BluRay REMUX HEVC TrueHD-ExampleGroup" {
		t.Fatalf("item[0] Title mismatch: %q", items[0].Title)
	}
	if items[0].Description != "[电影] 星辰远征 2026 4K 杜比视界" {
		t.Fatalf("item[0] Description mismatch: %q", items[0].Description)
	}

	if items[1].Seeders != 0 || items[1].Peers != 2 || items[1].Grabs != 9 {
		t.Fatalf("item[1] zero-seeder metrics mismatch: seeders=%d peers=%d grabs=%d", items[1].Seeders, items[1].Peers, items[1].Grabs)
	}
}

func TestIssue267_ModernMcGcardReverseVariant(t *testing.T) {
	// 反向变体：<a> 文本为英文主标题，.mc-gcard__row-sub 为中文副标题；
	// 以及 <a> title 为完整英文主标题、<a> 可见文本截断、.mc-gcard__row-sub 为中文副标题。
	htmlDoc := `<html><body><table class="torrents"><tbody>
	<tr class="mc-gcard">
		<td class="mc-gcard__col-name">
			<div class="mc-gcard__row-title">
				<a href="details.php?id=33001">Frontier Voyagers S03E02 2026 2160p WEB-DL H265 DDP5.1-DemoWeb</a>
				<span class="mc-gcard__badge">S03 · 单集</span>
			</div>
			<div class="mc-gcard__row-sub">边疆航行者 第三季 第02集 | 科幻 冒险 中文字幕</div>
			<a href="download.php?id=33001">下载</a>
		</td>
		<td class="mc-gcard__col-size">3.20 GB</td>
		<td class="mc-gcard__col-peers">
			<span class="mc-gcard__seed">↑ 64</span>
			<span class="mc-gcard__leech">↓ 3</span>
			<span class="mc-gcard__done">✓ 128</span>
		</td>
	</tr>
	<tr class="mc-gcard">
		<td class="mc-gcard__col-name">
			<div class="mc-gcard__row-title">
				<a href="details.php?id=33002" title="Frontier Voyagers S03E03 2026 2160p WEB-DL H265 DDP5.1-DemoWeb">Frontier Voyagers S03E03...</a>
				<span class="mc-gcard__badge">S03 · 单集</span>
			</div>
			<div class="mc-gcard__row-sub">边疆航行者 第三季 第03集 | 科幻 冒险 中文字幕</div>
			<a href="download.php?id=33002">下载</a>
		</td>
		<td class="mc-gcard__col-size">3.15 GB</td>
		<td class="mc-gcard__col-peers">
			<span class="mc-gcard__seed">↑ 51</span>
			<span class="mc-gcard__leech">↓ 2</span>
			<span class="mc-gcard__done">✓ 95</span>
		</td>
	</tr>
	</tbody></table></body></html>`

	sp := NewHTMLSpider(newIssue267TestSite("table.torrents > tbody > tr:has(table.torrentname)"), nil, nil)
	items, err := sp.ParseHTML(htmlDoc, false)
	if err != nil {
		t.Fatalf("ParseHTML failed: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}

	if items[0].Title != "Frontier Voyagers S03E02 2026 2160p WEB-DL H265 DDP5.1-DemoWeb" {
		t.Fatalf("item[0] Title mismatch: %q", items[0].Title)
	}
	if items[0].Description != "边疆航行者 第三季 第02集 | 科幻 冒险 中文字幕" {
		t.Fatalf("item[0] Description mismatch: %q", items[0].Description)
	}
	if items[0].Seeders != 64 || items[0].Peers != 3 || items[0].Grabs != 128 {
		t.Fatalf("item[0] peers mismatch: seeders=%d peers=%d grabs=%d", items[0].Seeders, items[0].Peers, items[0].Grabs)
	}

	if items[1].Title != "Frontier Voyagers S03E03 2026 2160p WEB-DL H265 DDP5.1-DemoWeb" {
		t.Fatalf("item[1] Title mismatch: %q", items[1].Title)
	}
	if items[1].Description != "边疆航行者 第三季 第03集 | 科幻 冒险 中文字幕" {
		t.Fatalf("item[1] Description mismatch: %q", items[1].Description)
	}
}

func TestIssue267_ClassicNexusPHPTableRegression(t *testing.T) {
	// 旧版经典 table.torrentname 布局回归对照，确认零退化
	classicHTML := `<html><body><table class="torrents"><tbody>
	<tr>
		<td class="rowfollow"><a href="?cat=402"><img alt="TV Series" title="TV Series"/></a></td>
		<td class="rowfollow">
			<table class="torrentname"><tr>
				<td class="embedded">
					<a title="Classic.Drama.S02E04.2026.1080p.WEB-DL.H264.AAC-TestTeam" href="details.php?id=44001"><b>Classic.Drama.S02E04.2026.1080p.WEB-DL.H264.AAC-TestTeam</b></a>
					<br/>
					<span class="tag">官方</span><span class="tag">中字</span>
					经典示例剧集 第二季 第04集 简繁中字
				</td>
				<td class="embedded"><a href="download.php?id=44001">下载</a></td>
			</tr></table>
		</td>
		<td class="rowfollow">0</td>
		<td class="rowfollow"><span title="2026-12-22 12:00:00">4小时</span></td>
		<td class="rowfollow">1.85 GB</td>
		<td class="rowfollow">92</td>
		<td class="rowfollow">5</td>
		<td class="rowfollow">410</td>
	</tr>
	</tbody></table></body></html>`

	sp := NewHTMLSpider(newIssue267TestSite("table.torrents > tbody > tr:has(table.torrentname)"), nil, nil)
	items, err := sp.ParseHTML(classicHTML, false)
	if err != nil {
		t.Fatalf("ParseHTML failed: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 classic item, got %d", len(items))
	}

	got := items[0]
	if got.Title != "Classic.Drama.S02E04.2026.1080p.WEB-DL.H264.AAC-TestTeam" {
		t.Fatalf("classic Title mismatch: %q", got.Title)
	}
	if got.Description != "经典示例剧集 第二季 第04集 简繁中字" {
		t.Fatalf("classic Description mismatch: %q", got.Description)
	}
	if got.Seeders != 92 || got.Peers != 5 || got.Grabs != 410 {
		t.Fatalf("classic metrics mismatch: seeders=%d peers=%d grabs=%d", got.Seeders, got.Peers, got.Grabs)
	}
	if got.Size <= 0 {
		t.Fatalf("classic Size should be > 0, got %d", got.Size)
	}
	if got.PageURL != "https://card-pt.example.org/details.php?id=44001" {
		t.Fatalf("classic PageURL mismatch: %q", got.PageURL)
	}
	if got.Enclosure != "https://card-pt.example.org/download.php?id=44001" {
		t.Fatalf("classic Enclosure mismatch: %q", got.Enclosure)
	}
}
