package metainfo

import (
	"context"
	"strings"
	"testing"
)

func TestMPv3Guardrail_ParseSeasonDirWithYear(t *testing.T) {
	cases := []struct {
		dir    string
		wantS  int
		wantOK bool
	}{
		{"Season 5 (2026)", 5, true},
		{"Season 05（2026）", 5, true},
		{"Season_02 (2024)", 2, true},
		{"S05 [2026]", 5, true},
		{"S03 (2025)", 3, true},
		{"Specials (2024)", 0, true},
		{"Season 1 - Bonus Arc", 0, false},
		{"Season 01 (9999)", 0, false},
	}
	for _, tc := range cases {
		gotS, gotOK := parseSeasonDirFast(tc.dir)
		if gotOK != tc.wantOK || gotS != tc.wantS {
			t.Errorf("parseSeasonDirFast(%q) = (%d, %v), want (%d, %v)", tc.dir, gotS, gotOK, tc.wantS, tc.wantOK)
		}
	}

	eng := NewEngine(ParseOptions{})
	pm, err := eng.Parse(context.Background(), "01.mkv", "", []string{"media", "Anime", "My Show (2021)", "Season 5 (2026)"}, true)
	if err != nil {
		t.Fatalf("Parse 失败: %v", err)
	}
	if pm.BeginSeason == nil || *pm.BeginSeason != 5 {
		t.Fatalf("Parse 带年份季目录期望 BeginSeason=5，实际 %+v", pm.BeginSeason)
	}
	if pm.BeginEpisode == nil || *pm.BeginEpisode != 1 {
		t.Fatalf("Parse 带年份季目录期望 BeginEpisode=1，实际 %+v", pm.BeginEpisode)
	}
}

func TestMPv3Guardrail_ExtraWordsDirectivesAndCrossFieldOffset(t *testing.T) {
	ctx := context.Background()
	eng := NewEngine(ParseOptions{
		CustomIdentifiers: []string{
			"GlobalOld => GlobalNew",
			"OrderProbe => FromGlobal",
		},
	})

	// 1. @no-global：完全屏蔽全局词表
	pmIso, err := eng.ParseWithExtra(ctx, "GlobalOld S01E01 1080p", "", nil, []string{"@no-global", "LocalOnly => ReplacedLocal"})
	if err != nil {
		t.Fatalf("ParseWithExtra 失败: %v", err)
	}
	if pmIso.ENName == "GlobalNew" {
		t.Fatalf("@no-global 应禁止全局替换词生效，实际 ENName=%q", pmIso.ENName)
	}

	// 2. @global 原位展开：全局词表在后置自定义词之前生效
	pmOrder, err := eng.ParseWithExtra(ctx, "OrderProbe S01E01 1080p", "", nil, []string{"@global", "FromGlobal => AfterGlobal"})
	if err != nil {
		t.Fatalf("ParseWithExtra 失败: %v", err)
	}
	if !strings.EqualFold(pmOrder.ENName, "AfterGlobal") {
		t.Fatalf("@global 原位展开后应先变 FromGlobal 再被后置词改写为 AfterGlobal，实际 ENName=%q", pmOrder.ENName)
	}

	// 3. 跨主/副标题集偏移（纯偏移规则：主标题命中前定位但无集号，集号位于副标题）
	pmCross, err := eng.ParseWithExtra(
		ctx,
		"SpecialAnime 2026 1080p WEB-DL H264-GRP",
		"某番剧 2026 第01集 中字",
		nil,
		[]string{"@no-global", "SpecialAnime <> >> EP+12"},
	)
	if err != nil {
		t.Fatalf("ParseWithExtra 失败: %v", err)
	}
	if pmCross.BeginEpisode == nil || *pmCross.BeginEpisode != 13 {
		got := -1
		if pmCross.BeginEpisode != nil {
			got = *pmCross.BeginEpisode
		}
		t.Fatalf("跨主/副标题集偏移期望 BeginEpisode=13，实际 %d (SE=%q ApplyWords=%v)", got, pmCross.SeasonEpisode, pmCross.ApplyWords)
	}
	if pmCross.Year != "2026" {
		t.Fatalf("跨主/副标题集偏移不得误改年份 2026，实际 Year=%q", pmCross.Year)
	}

	// 4. 跨主/副标题集偏移（复合规则：主标题触发替换，副标题含 Episode 02）
	pmCompound, err := eng.ParseWithExtra(
		ctx,
		"AlphaArc 1080p WEB-DL-GRP",
		"阿尔法篇 Episode 02 简繁",
		nil,
		[]string{"@no-global", "AlphaArc => AlphaShow && AlphaShow <> >> EP+10"},
	)
	if err != nil {
		t.Fatalf("ParseWithExtra 失败: %v", err)
	}
	if pmCompound.BeginEpisode == nil || *pmCompound.BeginEpisode != 12 {
		t.Fatalf("复合规则跨主/副标题集偏移期望 BeginEpisode=12，实际 %+v", pmCompound.BeginEpisode)
	}

	// 5. 若主标题已有集号并已被偏移，严禁对副标题再次触发跨字段偏移
	pmNoDouble, err := eng.ParseWithExtra(
		ctx,
		"SpecialAnime E01 1080p WEB-DL-GRP",
		"某番剧 第01集 中字",
		nil,
		[]string{"@no-global", "SpecialAnime <> 1080p >> EP+12"},
	)
	if err != nil {
		t.Fatalf("ParseWithExtra 失败: %v", err)
	}
	if pmNoDouble.BeginEpisode == nil || *pmNoDouble.BeginEpisode != 13 {
		t.Fatalf("主标题已偏移时应保持 BeginEpisode=13 且不二次偏移，实际 %+v", pmNoDouble.BeginEpisode)
	}
}
