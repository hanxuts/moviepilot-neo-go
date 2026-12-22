package indexer

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestMPv3Guardrail_TVSequelYearLowerBoundAndTopology(t *testing.T) {
	s2 := 2
	s5 := 5
	s3 := 3
	ep1 := 1
	ep30 := 30
	ep80 := 80

	media2026 := &domain.MediaInfo{
		Type:             domain.MediaTypeTV,
		Title:            "信号",
		EnTitle:          "Signal",
		Year:             "2026",
		NumberOfSeasons:  2,
		NumberOfEpisodes: 24,
		Seasons: map[int][]int{
			1: {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
			2: {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
		},
	}

	// 1. 续季年份下界守卫：2026 新剧拦截 2015 S02
	oldSequelTor := domain.TorrentInfo{Title: "Signal.S02E01.2015.1080p.WEB-DL-GRP"}
	oldSequelParsed := &domain.ParsedMedia{
		Type: domain.MediaTypeTV, Title: "Signal", ENName: "Signal",
		Year: "2015", BeginSeason: &s2, BeginEpisode: &ep1,
	}
	if matchesExpectedMedia(oldSequelTor, oldSequelParsed, media2026) {
		t.Fatalf("2026 新剧应拦截 2015 年 S02 续季种子")
	}

	// 同年 S02 放行
	sameYearTor := domain.TorrentInfo{Title: "Signal.S02E01.2026.1080p.WEB-DL-GRP"}
	sameYearParsed := &domain.ParsedMedia{
		Type: domain.MediaTypeTV, Title: "Signal", ENName: "Signal",
		Year: "2026", BeginSeason: &s2, BeginEpisode: &ep1,
	}
	if !matchesExpectedMedia(sameYearTor, sameYearParsed, media2026) {
		t.Fatalf("2026 新剧应放行 2026 年 S02 种子")
	}

	// 2. 季号拓扑上限守卫：2 季剧拦截 S05，但放行 S03（+1 容错）
	overSeasonParsed := &domain.ParsedMedia{
		Type: domain.MediaTypeTV, Title: "Signal", ENName: "Signal",
		Year: "2026", BeginSeason: &s5, BeginEpisode: &ep1,
	}
	if matchesExpectedMedia(domain.TorrentInfo{Title: "Signal.S05E01.2026"}, overSeasonParsed, media2026) {
		t.Fatalf("仅 2 季剧集应拦截越界季号 S05")
	}
	nextSeasonParsed := &domain.ParsedMedia{
		Type: domain.MediaTypeTV, Title: "Signal", ENName: "Signal",
		Year: "2027", BeginSeason: &s3, BeginEpisode: &ep1,
	}
	if !matchesExpectedMedia(domain.TorrentInfo{Title: "Signal.S03E01.2027"}, nextSeasonParsed, media2026) {
		t.Fatalf("仅 2 季剧集应放行 +1 容错季号 S03")
	}

	// 3. 集号拓扑上限守卫：总集数 24 时上限为 max(24+12, 48)=48，拦截 E80、放行 E30
	overEpParsed := &domain.ParsedMedia{
		Type: domain.MediaTypeTV, Title: "Signal", ENName: "Signal",
		Year: "2026", BeginSeason: &s2, BeginEpisode: &ep80,
	}
	if matchesExpectedMedia(domain.TorrentInfo{Title: "Signal.S02E80.2026"}, overEpParsed, media2026) {
		t.Fatalf("总集数 24 剧集应拦截严重越界集号 E80")
	}
	withinEpParsed := &domain.ParsedMedia{
		Type: domain.MediaTypeTV, Title: "Signal", ENName: "Signal",
		Year: "2026", BeginSeason: &s2, BeginEpisode: &ep30,
	}
	if !matchesExpectedMedia(domain.TorrentInfo{Title: "Signal.S02E30.2026"}, withinEpParsed, media2026) {
		t.Fatalf("总集数 24 剧集应放行裕量内集号 E30")
	}
}

func TestMPv3Guardrail_TruncatedAndSingleASCIIWordSubtitleAliases(t *testing.T) {
	// 1. 截断副标题 `..` / `…` 尾段必须剥离
	aliases1 := extractSubtitleTitleAliases("真实片名 / 约瑟芬·..")
	if len(aliases1) != 1 || aliases1[0] != "真实片名" {
		t.Fatalf("截断副标题应剥离尾段，实际 %v", aliases1)
	}
	if got := extractSubtitleTitleAliases("单独被截断的片名…"); len(got) != 0 {
		t.Fatalf("无分隔符的整段截断副标题应丢弃，实际 %v", got)
	}

	// 2. 单字纯 ASCII 英文词（无论长度）不得从副标题别名段放行，多词英文片名与中文别名正常放行
	aliases2 := extractSubtitleTitleAliases("其他作品 / Signal! / Monster / Breaking Bad")
	for _, a := range aliases2 {
		if a == "signal" || a == "monster" {
			t.Fatalf("单字纯英文副标题碎片不应进入别名列表，实际 %v", aliases2)
		}
	}
	hasBreakingBad := false
	for _, a := range aliases2 {
		if a == "breakingbad" {
			hasBreakingBad = true
		}
	}
	if !hasBreakingBad {
		t.Fatalf("多词英文副标题别名 Breaking Bad 应保留，实际 %v", aliases2)
	}

	// 3. 主标题正常解析出的单字英文名 Signal 仍可正常匹配
	media := &domain.MediaInfo{Type: domain.MediaTypeTV, Title: "信号", EnTitle: "Signal", Year: "2016"}
	torFromMain := domain.TorrentInfo{Title: "Signal.S01E01.2016.1080p.WEB-DL-GRP"}
	parsedFromMain := &domain.ParsedMedia{Type: domain.MediaTypeTV, Title: "Signal", ENName: "Signal", Year: "2016"}
	if !matchesExpectedMedia(torFromMain, parsedFromMain, media) {
		t.Fatalf("主标题完整解析出的单字英文名 Signal 应正常匹配")
	}
}
