package metainfo

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestOverlayAuditFixes_OV01_ExplicitAnchorNotShifted(t *testing.T) {
	ctx := context.Background()

	t.Run("OV01a_5位TMDBID与季号不被同规则偏移篡改", func(t *testing.T) {
		eng := NewEngine(ParseOptions{
			CustomIdentifiers: []string{
				`OldShow => NewShow{[tmdbid=12345;type=tv;s=2]} && NewShow <> 1080p >> EP+12`,
			},
		})
		pm, err := eng.Parse(ctx, "OldShow - 05 [1080p].mkv", "", nil, true)
		if err != nil {
			t.Fatalf("Parse 失败: %v", err)
		}
		if pm.ExplicitTMDBID == nil || *pm.ExplicitTMDBID != 12345 {
			t.Fatalf("ExplicitTMDBID 被篡改: got=%v, want=12345", pm.ExplicitTMDBID)
		}
		if pm.BeginSeason == nil || *pm.BeginSeason != 2 {
			t.Fatalf("BeginSeason 被篡改: got=%v, want=2", pm.BeginSeason)
		}
		if pm.BeginEpisode == nil || *pm.BeginEpisode != 17 {
			t.Fatalf("BeginEpisode 偏移未生效: got=%v, want=17", pm.BeginEpisode)
		}
	})

	t.Run("OV01b_6位TMDBID与S01不中止也不篡改真实集号偏移", func(t *testing.T) {
		eng := NewEngine(ParseOptions{
			CustomIdentifiers: []string{
				`Apotheosis\.S03 => Apotheosis{[tmdbid=213791;type=tv]}.S01 && Apotheosis <> 2025 >> EP+104`,
			},
		})
		pm, err := eng.Parse(ctx, "Apotheosis.S03 - 05 2025 2160p.mkv", "", nil, true)
		if err != nil {
			t.Fatalf("Parse 失败: %v", err)
		}
		if pm.ExplicitTMDBID == nil || *pm.ExplicitTMDBID != 213791 {
			t.Fatalf("ExplicitTMDBID 异常: got=%v, want=213791", pm.ExplicitTMDBID)
		}
		if pm.BeginEpisode == nil || *pm.BeginEpisode != 109 || pm.SeasonEpisode != "S01E109" {
			t.Fatalf("BeginEpisode/SeasonEpisode 偏移未生效: ep=%v SE=%q, want=109/S01E109", pm.BeginEpisode, pm.SeasonEpisode)
		}
	})
}

func TestOverlayAuditFixes_OV02_CrossFieldSubtitleEdgeCases(t *testing.T) {
	ctx := context.Background()
	eng := NewEngine(ParseOptions{
		CustomIdentifiers: []string{
			`(?:百炼成神\.)?Apotheosis\.S03 => Apotheosis{[tmdbid=213791;type=tv]}.S01 && S01 <> 2025 >> EP+104`,
		},
	})
	mainTitle := "Apotheosis.S03 2025 2160p WEB-DL"

	cases := []struct {
		name      string
		sub       string
		wantBegin int
		wantEnd   int
	}{
		{"backRe前置在副标题开头回退主标题", "2025国创 | 百炼成神 | 第01-12集 | 4K", 105, 116},
		{"SxxEyy单集", "百炼成神 | S03E05 | 4K", 109, 0},
		{"SxxEyy-Ezz区间双端偏移", "百炼成神 | S03E01-E12 | 4K", 105, 116},
		{"全角波浪号英文区间不倒挂", "百炼成神 | E01～E12 | 4K", 105, 116},
		{"全角波浪号中文区间", "百炼成神 | 第01～12集 | 4K", 105, 116},
		{"中文百位数字集号", "百炼成神 | 第一百零五集 | 4K", 209, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pm, err := eng.Parse(ctx, mainTitle, tc.sub, nil, false)
			if err != nil {
				t.Fatalf("Parse 失败: %v", err)
			}
			if pm.BeginEpisode == nil || *pm.BeginEpisode != tc.wantBegin {
				t.Fatalf("BeginEpisode=%v, want=%d (SE=%q)", pm.BeginEpisode, tc.wantBegin, pm.SeasonEpisode)
			}
			if tc.wantEnd > 0 {
				if pm.EndEpisode == nil || *pm.EndEpisode != tc.wantEnd {
					t.Fatalf("EndEpisode=%v, want=%d (SE=%q)", pm.EndEpisode, tc.wantEnd, pm.SeasonEpisode)
				}
			}
		})
	}

	t.Run("主标题中文百位不拆段且片名百/千/零不误偏", func(t *testing.T) {
		ov := ApplyOverlay("Show 第一百零五集 1080p", []string{"Show <> 1080p >> EP+10"}, nil)
		if ov.PreparedText != "Show 第115集 1080p" {
			t.Fatalf("PreparedText=%q, want=%q", ov.PreparedText, "Show 第115集 1080p")
		}
		ovGuard := ApplyOverlay("Show 百炼成神 千与千寻 零之使魔 05 1080p", []string{"Show <> 1080p >> EP+10"}, nil)
		if ovGuard.PreparedText != "Show 百炼成神 千与千寻 零之使魔 15 1080p" {
			t.Fatalf("片名中百/千/零被误偏: got=%q", ovGuard.PreparedText)
		}
	})
}

func TestOverlayAuditFixes_OV04_TechSpecNumbersProtected(t *testing.T) {
	ctx := context.Background()

	t.Run("正偏移保护3840x2160/23.976fps/HDR10+/DVP8/EAC3/x.265", func(t *testing.T) {
		eng := NewEngine(ParseOptions{
			CustomIdentifiers: []string{"Show <> 1080p >> EP+12"},
		})
		raw := "Show - 05 3840x2160 23.976fps HDR10+ DVP8 EAC3 x.265 1080p.mkv"
		ov := ApplyOverlay(raw, []string{"Show <> 1080p >> EP+12"}, nil)
		wantPrepared := "Show - 17 3840x2160 23.976fps HDR10+ DVP8 EAC3 x.265 1080p.mkv"
		if ov.PreparedText != wantPrepared {
			t.Fatalf("技术参数被偏移污染:\ngot:  %q\nwant: %q", ov.PreparedText, wantPrepared)
		}
		pm, err := eng.Parse(ctx, raw, "", nil, true)
		if err != nil {
			t.Fatalf("Parse 失败: %v", err)
		}
		if pm.BeginEpisode == nil || *pm.BeginEpisode != 17 {
			t.Fatalf("BeginEpisode=%v, want=17", pm.BeginEpisode)
		}
		if pm.VideoEncode != "x265" || pm.AudioEncode != "EAC3" || pm.DynamicRange != "HDR10+" {
			t.Fatalf("技术规格识别丢失: video=%q audio=%q dr=%q", pm.VideoEncode, pm.AudioEncode, pm.DynamicRange)
		}
	})

	t.Run("负偏移保护3D不中止且保护1x02季集正常偏移", func(t *testing.T) {
		ov3D := ApplyOverlay("Show - 12 3D 1080p.mkv", []string{"Show <> 1080p >> EP-5"}, nil)
		if ov3D.PreparedText != "Show - 07 3D 1080p.mkv" {
			t.Fatalf("3D 导致负偏移中止: got=%q, want=%q", ov3D.PreparedText, "Show - 07 3D 1080p.mkv")
		}
		ovVer := ApplyOverlay("Show - 05v2 1080p.mkv", []string{"Show <> 1080p >> EP+12"}, nil)
		if ovVer.PreparedText != "Show - 17v2 1080p.mkv" {
			t.Fatalf("版本号 v2 未受保护: got=%q", ovVer.PreparedText)
		}
	})
}

func TestOverlayAuditFixes_OV05_DirChainStage0Overlay(t *testing.T) {
	ctx := context.Background()
	eng := NewEngine(ParseOptions{
		CustomIdentifiers: []string{`OldShowAlias => CorrectCanonical{[tmdbid=54321]}`},
	})

	pmPath, err := eng.Parse(ctx, "/media/OldShowAlias (2024)/Season 1/05.mkv", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	pmDirChain, err := eng.Parse(ctx, "05.mkv", "", []string{"media", "OldShowAlias (2024)", "Season 1"}, true)
	if err != nil {
		t.Fatal(err)
	}

	if pmDirChain.ExplicitTMDBID == nil || *pmDirChain.ExplicitTMDBID != 54321 {
		t.Fatalf("dirChain 模式未提取显式 TMDB 锚点: got=%v, pathMode=%v", pmDirChain.ExplicitTMDBID, pmPath.ExplicitTMDBID)
	}
	if !strings.EqualFold(pmDirChain.Title, pmPath.Title) || !strings.EqualFold(pmDirChain.Title, "Correctcanonical") {
		t.Fatalf("dirChain 模式片名与整路径不一致: dirChain=%q path=%q", pmDirChain.Title, pmPath.Title)
	}
	if len(pmDirChain.ApplyWords) == 0 {
		t.Fatalf("dirChain 模式未记录 ApplyWords")
	}
}

func TestOverlayAuditFixes_OV06_VariantRulesAndSubtitleColon(t *testing.T) {
	ctx := context.Background()
	eng := NewEngine(ParseOptions{
		ContentVariantRules: []string{
			"特典 => Special",
			"花絮 => Extra",
			"加更 => Plus",
		},
	})

	falsePositiveCases := []string{
		"Breaking.Bad.S01E01.Special.1080p.DSNP.mkv",
		"The.Office.S02E05.Extra.Credit.1080p.WEB-DL.mkv",
		"Show.S01E01.Dolby.Digital.Plus.1080p.mkv",
	}
	for _, title := range falsePositiveCases {
		pm, err := eng.Parse(ctx, title, "", nil, true)
		if err != nil {
			t.Fatal(err)
		}
		if pm.ContentVariant != domain.VariantMain {
			t.Fatalf("欧美剧/Dolby 正片 %q 被自定义右值规则误判为变体 %q", title, pm.ContentVariant)
		}
	}

	// 显式重命名方括号尾段 [Special] 仍应正常反解析
	pmRenamed, err := eng.Parse(ctx, "Show - S01E01 - 1080p [Special].mkv", "", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if pmRenamed.ContentVariant != "Special" {
		t.Fatalf("重命名方括号 [Special] 未反解析: got=%q", pmRenamed.ContentVariant)
	}

	// 副标题元数据冒号后的管道变体段不应被首个中文冒号截丢
	pmSub, err := eng.Parse(ctx, "奔跑吧.S14E01.2026.2160p.WEB-DL.mkv", "类型：真人秀 | 加更版", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if pmSub.ContentVariant != "Plus" {
		t.Fatalf("副标题 '类型：真人秀 | 加更版' 未识别为 Plus: got=%q", pmSub.ContentVariant)
	}
}

func TestOverlayAuditFixes_OV07_CustomReleaseGroupRegex(t *testing.T) {
	ctx := context.Background()
	eng := NewEngine(ParseOptions{
		CustomReleaseGroups: []string{
			`^MyTopFansub`,
			`-MyTailGrp$`,
			`\[MyBracketGrp\]`,
			`(?<=@)OnlyAfterAt`,
		},
	})

	cases := []struct {
		title      string
		wantTeam   string
		wantSource string
	}{
		{"MyTopFansub - Show - 01 [1080p].mkv", "MyTopFansub", "MyTopFansub"},
		{"Show.2024.1080p-MyTailGrp", "MyTailGrp", "MyTailGrp"},
		{"[Tag][MyBracketGrp] Show - 01 [1080p].mkv", "MyBracketGrp", "MyBracketGrp"},
		{"Show.2024.1080p-Enc@OnlyAfterAt [1080p].mkv", "OnlyAfterAt", "Enc@OnlyAfterAt"},
	}
	for _, tc := range cases {
		pm, err := eng.Parse(ctx, tc.title, "", nil, true)
		if err != nil {
			t.Fatal(err)
		}
		if pm.ResourceTeam != tc.wantTeam {
			t.Fatalf("title=%q: ResourceTeam=%q, want=%q", tc.title, pm.ResourceTeam, tc.wantTeam)
		}
		if tc.wantSource != "" && pm.ReleaseGroupSource != tc.wantSource {
			t.Fatalf("title=%q: ReleaseGroupSource=%q, want=%q", tc.title, pm.ReleaseGroupSource, tc.wantSource)
		}
	}
}

func TestOverlayAuditFixes_OV08_CustomizationMarkersIgnoreNegationAndDesc(t *testing.T) {
	ctx := context.Background()
	eng := NewEngine(ParseOptions{
		CustomizationMarkers: []string{"中字", "特效"},
	})

	pmNeg, err := eng.Parse(ctx, "Show.S01E01.1080p.WEB-DL.mkv", "无中字 | 剧情简介：包含超强特效团队制作", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if pmNeg.Customization != "" {
		t.Fatalf("否定/简介文本误写入 Customization: got=%q", pmNeg.Customization)
	}

	pmPos, err := eng.Parse(ctx, "Show.S01E01.1080p.WEB-DL.mkv", "简繁中字 | 特效字幕 | 剧情简介：讲述冒险故事", nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if pmPos.Customization != "中字.特效" {
		t.Fatalf("正向副标题未写入 Customization: got=%q, want=%q", pmPos.Customization, "中字.特效")
	}
}
