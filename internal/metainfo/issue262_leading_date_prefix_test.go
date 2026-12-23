package metainfo

import (
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestIssue262LeadingDateYearPrefix 回归验证 Issue #262：
// 行首 `(YYYY.MM.DD)` / `(YYYY-MM-DD)` / `(YYYY)` / `（YYYY）` / 裸日期前缀剥离、
// 年份回填、纯数字片名防对调与全矩阵防误伤护栏。
func TestIssue262LeadingDateYearPrefix(t *testing.T) {
	t.Run("行首括号日期与年份前缀剥离", func(t *testing.T) {
		cases := []struct {
			name      string
			input     string
			isFile    bool
			wantTitle string
			wantYear  string
		}{
			{
				name:      "半角点分日期括号前缀",
				input:     "(2022.02.25)Deemo Sakura no Oto-[1080p][BDRIP][x265.FLAC].mkv",
				isFile:    true,
				wantTitle: "Deemo Sakura No Oto",
				wantYear:  "2022",
			},
			{
				name:      "半角短横日期括号前缀",
				input:     "(2022-02-25)Deemo Sakura no Oto-[1080p].mkv",
				isFile:    true,
				wantTitle: "Deemo Sakura No Oto",
				wantYear:  "2022",
			},
			{
				name:      "半角纯年份括号前缀带技术标签",
				input:     "(2022)Deemo Sakura no Oto-[1080p].mkv",
				isFile:    true,
				wantTitle: "Deemo Sakura No Oto",
				wantYear:  "2022",
			},
			{
				name:      "半角纯年份括号前缀无技术标签",
				input:     "(2022)Deemo.mkv",
				isFile:    true,
				wantTitle: "Deemo",
				wantYear:  "2022",
			},
			{
				name:      "半角纯年份括号前缀带连字符间隔",
				input:     "(2022) - Deemo.mkv",
				isFile:    true,
				wantTitle: "Deemo",
				wantYear:  "2022",
			},
			{
				name:      "全角中文纯年份括号前缀",
				input:     "（2022）古树旋律 剧场版-[1080p].mkv",
				isFile:    true,
				wantTitle: "古树旋律 剧场版",
				wantYear:  "2022",
			},
			{
				name:      "全角中文完整日期括号前缀",
				input:     "（2022.02.25）古树旋律 剧场版-[1080p].mkv",
				isFile:    true,
				wantTitle: "古树旋律 剧场版",
				wantYear:  "2022",
			},
			{
				name:      "纯数字片名带技术后缀不与前缀年份对调",
				input:     "(2019)1917.1080p.mkv",
				isFile:    true,
				wantTitle: "1917",
				wantYear:  "2019",
			},
			{
				name:      "纯数字片名无技术后缀不与前缀年份对调",
				input:     "(2019)1917.mkv",
				isFile:    true,
				wantTitle: "1917",
				wantYear:  "2019",
			},
			{
				name:      "裸日期前缀带空格",
				input:     "2022.02.25 Deemo Sakura no Oto [1080p].mkv",
				isFile:    true,
				wantTitle: "Deemo Sakura No Oto",
				wantYear:  "2022",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var pm = ParseTitle(tc.input, "")
				if tc.isFile {
					pm = ParsePath(tc.input)
				}
				if pm.Title != tc.wantTitle {
					t.Fatalf("input=%q: Title=%q, want %q (CN=%q EN=%q Year=%q Dialect=%s)",
						tc.input, pm.Title, tc.wantTitle, pm.CNName, pm.ENName, pm.Year, pm.Dialect)
				}
				if pm.Year != tc.wantYear {
					t.Fatalf("input=%q: Year=%q, want %q (Title=%q Dialect=%s)",
						tc.input, pm.Year, tc.wantYear, pm.Title, pm.Dialect)
				}
				if strings.Contains(pm.Title, ")") || strings.HasPrefix(pm.Title, "-") {
					t.Fatalf("input=%q: Title=%q 残留括号或前导连字符", tc.input, pm.Title)
				}
			})
		}
	})

	t.Run("真实归档路径端到端联动父目录发布组", func(t *testing.T) {
		fileName := "(2022.02.25)Deemo Sakura no Oto-[1080p][BDRIP][x265.FLAC].mkv"
		parentDir := "[BDrip] Deemo Sakura no Oto 2022 [7³ACG]"
		cases := []struct {
			name string
			pm   *domain.ParsedMedia
		}{
			{
				name: "ParsePath绝对路径",
				pm:   ParsePath("/downloads/" + parentDir + "/" + fileName),
			},
			{
				name: "ParseWithOptions显式DirChain",
				pm:   ParseWithOptions(fileName, "", []string{parentDir}, true, ParseOptions{}),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if tc.pm.Title != "Deemo Sakura No Oto" {
					t.Fatalf("Title=%q, want %q", tc.pm.Title, "Deemo Sakura No Oto")
				}
				if tc.pm.Year != "2022" {
					t.Fatalf("Year=%q, want %q", tc.pm.Year, "2022")
				}
				if tc.pm.ReleaseGroupSource != "7³ACG" {
					t.Fatalf("ReleaseGroupSource=%q, want %q (ResourceTeam=%q)", tc.pm.ReleaseGroupSource, "7³ACG", tc.pm.ResourceTeam)
				}
			})
		}
	})

	t.Run("防误伤对照用例", func(t *testing.T) {
		t.Run("500天片名前导括号不误剥", func(t *testing.T) {
			pm := ParsePath("(500)Days.of.Summer.2009.1080p.mkv")
			if !strings.Contains(pm.Title, "(500)") {
				t.Fatalf("Title=%q 应保留 (500)", pm.Title)
			}
			if pm.Year != "2009" {
				t.Fatalf("Year=%q, want 2009", pm.Year)
			}
		})

		t.Run("非年份括号标签不误剥", func(t *testing.T) {
			pm := ParsePath("(1080p)Title.2020.mkv")
			if pm.Year != "2020" {
				t.Fatalf("Year=%q, want 2020 (Title=%q)", pm.Year, pm.Title)
			}
			if _, _, _, stripped := splitLeadingDatePrefix("(1080p)Title.2020"); stripped {
				t.Fatalf("(1080p)Title.2020 不应被 splitLeadingDatePrefix 剥离")
			}
		})

		t.Run("纯括号年份或紧跟技术词不剥成空片名", func(t *testing.T) {
			for _, p := range []string{"(2022).mkv", "(2022).1080p.mkv", "(2022) 1080p x265.mkv", "(2022) S01E01.mkv"} {
				stem := strings.TrimSuffix(p, ".mkv")
				if _, _, _, stripped := splitLeadingDatePrefix(stem); stripped {
					t.Fatalf("%q 不应被 splitLeadingDatePrefix 剥离", p)
				}
				if p == "(2022).mkv" || p == "(2022).1080p.mkv" {
					pm := ParsePath(p)
					if pm.Title == "" {
						t.Fatalf("%q 不应被剥成空片名", p)
					}
				}
			}
		})

		t.Run("非标准三位日裸数字不误当日期", func(t *testing.T) {
			if _, _, _, stripped := splitLeadingDatePrefix("2022.02.251.Title"); stripped {
				t.Fatalf("2022.02.251.Title 不应被当成裸日期剥离")
			}
			pm := ParsePath("2022.02.251.Title.mkv")
			if pm.Title == "Title" && pm.Year == "2022" {
				t.Fatalf("2022.02.251.Title.mkv 不应误触发裸日期剥离: Title=%q Year=%q", pm.Title, pm.Year)
			}
		})

		t.Run("裸发布日期不覆盖片名右侧真实上映年份", func(t *testing.T) {
			pm := ParsePath("2022.8.2.Twelve.Monkeys.1995.1080p.mkv")
			if pm.Title != "Twelve Monkeys" || pm.Year != "1995" {
				t.Fatalf("got Title=%q Year=%q, want Title=\"Twelve Monkeys\" Year=\"1995\"", pm.Title, pm.Year)
			}
		})

		t.Run("非行首与非括号日期前缀保持基线行为", func(t *testing.T) {
			if _, _, _, stripped := splitLeadingDatePrefix("x(2022)Deemo"); stripped {
				t.Fatalf("x(2022)Deemo 非行首前缀不应剥离")
			}
			pmMid := ParsePath("Deemo Sakura no Oto (2022.02.25)-[1080p].mkv")
			if pmMid.Title != "Deemo Sakura No Oto" || pmMid.Year != "2022" {
				t.Fatalf("后置括号日期基线异常: Title=%q Year=%q", pmMid.Title, pmMid.Year)
			}
			pmAnime := ParsePath("[2022]Deemo Sakura no Oto-[1080p].mkv")
			if pmAnime.Dialect != domain.DialectAnime || pmAnime.Title != "Deemo Sakura No Oto" || pmAnime.Year != "" {
				t.Fatalf("Anime 方括号基线异常: Title=%q Year=%q Dialect=%s", pmAnime.Title, pmAnime.Year, pmAnime.Dialect)
			}
		})
	})
}

func TestSplitLeadingDatePrefixZeroAllocFastPath(t *testing.T) {
	// 常规 99%+ 样本走首字节快筛应 0 分配
	allocs := testing.AllocsPerRun(1000, func() {
		rest, y, b, ok := splitLeadingDatePrefix("The.Shawshank.Redemption.1994.1080p.BluRay.x264")
		if ok || y != "" || b || rest == "" {
			t.Fatalf("unexpected hit")
		}
	})
	if allocs != 0 {
		t.Fatalf("快筛路径分配次数=%v, want 0", allocs)
	}
}
