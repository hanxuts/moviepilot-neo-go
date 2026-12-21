package metainfo

import (
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestParityD501_OriginalNameAndSeasonFmt(t *testing.T) {
	t.Run("original_name输出清洗后原始文件名而非原语种标题且补齐season_fmt", func(t *testing.T) {
		pm := ParseTitle("Sample.Journey.S01E05.2024.1080p.WEB-DL.H.265-DEMO.mkv", "")
		media := &domain.MediaInfo{
			Title:         "星穹旅途",
			EnTitle:       "Sample Journey",
			OriginalTitle: "サンプル・ジャーニー",
			Year:          "2024",
			Type:          domain.MediaTypeTV,
		}
		ctx := BuildRenameContext(pm, media, ".mkv")

		wantOrigName := "Sample.Journey.S01E05.2024.1080p.WEB-DL.H.265-DEMO"
		if got, ok := ctx["original_name"].(string); !ok || got != wantOrigName {
			t.Fatalf("original_name = %#v, want %q", ctx["original_name"], wantOrigName)
		}
		if got, ok := ctx["original_title"].(string); !ok || got != "サンプル・ジャーニー" {
			t.Fatalf("original_title = %#v, want %q", ctx["original_title"], "サンプル・ジャーニー")
		}
		if got, ok := ctx["season_fmt"].(string); !ok || got != "S01" {
			t.Fatalf("season_fmt = %#v, want %q", ctx["season_fmt"], "S01")
		}
		if got, ok := ctx["season_format"].(string); !ok || got != "S01" {
			t.Fatalf("season_format = %#v, want %q", ctx["season_format"], "S01")
		}

		rendered, err := RenderRenamePath("{{title}} ({{year}})/{{season_fmt}}/{{original_name}} [{{original_title}}]{{fileExt}}", ctx, "")
		if err != nil {
			t.Fatalf("RenderRenamePath 失败: %v", err)
		}
		wantPath := "星穹旅途 (2024)/S01/Sample.Journey.S01E05.2024.1080p.WEB-DL.H.265-DEMO [サンプル・ジャーニー].mkv"
		if rendered != wantPath {
			t.Fatalf("渲染路径不符:\ngot:  %s\nwant: %s", rendered, wantPath)
		}
	})

	t.Run("original_name剥离路径前缀与危险字符且空OrgString不误回退原语种标题", func(t *testing.T) {
		s0, e1 := 0, 1
		pm := &domain.ParsedMedia{
			OrgString:    "../../downloads/Season 00/Demo: Special..S00E01.1080p.mkv",
			Title:        "Demo Special",
			Type:         domain.MediaTypeTV,
			BeginSeason:  &s0,
			BeginEpisode: &e1,
		}
		media := &domain.MediaInfo{
			Title:         "示例特别篇",
			OriginalTitle: "Original Show Title",
			Year:          "2024",
			Type:          domain.MediaTypeTV,
		}
		ctx := BuildRenameContext(pm, media, ".mkv")
		if got, _ := ctx["original_name"].(string); got != "Demo： SpecialS00E01.1080p" {
			t.Fatalf("清洗后 original_name = %q, want %q", got, "Demo： SpecialS00E01.1080p")
		}
		if got, _ := ctx["season_fmt"].(string); got != "S00" {
			t.Fatalf("S00 season_fmt = %q, want S00", got)
		}
		if rendered, err := RenderRenamePath("{{title}}/{{season_fmt}}/{{original_name}}{{fileExt}}", ctx, "/media/lib"); err != nil {
			t.Fatalf("带路径前缀 OrgString 清洗后渲染不应失败: %v", err)
		} else if rendered == "" {
			t.Fatalf("渲染结果不应为空")
		}

		emptyOrgPM := &domain.ParsedMedia{
			Title: "示例电影",
			Type:  domain.MediaTypeMovie,
		}
		emptyCtx := BuildRenameContext(emptyOrgPM, &domain.MediaInfo{
			Title:         "示例电影",
			OriginalTitle: "Original Movie Title",
			Type:          domain.MediaTypeMovie,
		}, ".mkv")
		if got, _ := emptyCtx["original_name"].(string); got != "" {
			t.Fatalf("空 OrgString 时 original_name 应为空字符串而非原语种标题，实际=%q", got)
		}
		if got, _ := emptyCtx["original_title"].(string); got != "Original Movie Title" {
			t.Fatalf("original_title 应保留原语种标题，实际=%q", got)
		}
	})
}

func TestParityD502_SeasonTruthyMovieIsolationAndMultiEpisode(t *testing.T) {
	t.Run("S00特别篇season为字符串0且Jinja条件块判真", func(t *testing.T) {
		pm := ParseTitle("Sample.Anime.S00E01.2024.1080p.WEB-DL.mkv", "")
		media := &domain.MediaInfo{
			Title: "示例番剧",
			Year:  "2024",
			Type:  domain.MediaTypeTV,
		}
		ctx := BuildRenameContext(pm, media, ".mkv")
		if got, ok := ctx["season"].(string); !ok || got != "0" {
			t.Fatalf("S00 season 必须为字符串 \"0\"，实际=%#v", ctx["season"])
		}
		if got, _ := ctx["season_format"].(string); got != "S00" {
			t.Fatalf("S00 season_format = %q, want S00", got)
		}
		if got, _ := ctx["season_fmt"].(string); got != "S00" {
			t.Fatalf("S00 season_fmt = %q, want S00", got)
		}

		tplRaw := "{{title}}{% if season %}/Season {{season}}{% endif %}/{{title}} - {{season_episode}}{{fileExt}}"
		gotRaw, err := RenderRenamePath(tplRaw, ctx, "")
		if err != nil {
			t.Fatalf("S00 模板渲染失败: %v", err)
		}
		if gotRaw != "示例番剧/Season 0/示例番剧 - S00E01.mkv" {
			t.Fatalf("S00 if-season 条件块不应判假: got=%q", gotRaw)
		}

		tplZfill := "{{title}}{% if season %}/Season {{(season|string).zfill(2)}}{% endif %}/{{title}} - {{season_episode}}{{fileExt}}"
		gotZfill, err := RenderRenamePath(tplZfill, ctx, "")
		if err != nil {
			t.Fatalf("S00 zfill 模板渲染失败: %v", err)
		}
		if gotZfill != "示例番剧/Season 00/示例番剧 - S00E01.mkv" {
			t.Fatalf("S00 zfill 渲染异常: got=%q", gotZfill)
		}

		// 验证数值比较向后兼容
		tplCmp := "{{title}}/{% if season == 0 %}Specials{% else %}Season {{season|zfill:2}}{% endif %}/{{title}} - {{season_episode}}{{fileExt}}"
		gotCmp, err := RenderRenamePath(tplCmp, ctx, "")
		if err != nil {
			t.Fatalf("S00 数值比较模板渲染失败: %v", err)
		}
		if gotCmp != "示例番剧/Specials/示例番剧 - S00E01.mkv" {
			t.Fatalf("S00 数值比较向后兼容异常: got=%q", gotCmp)
		}
	})

	t.Run("电影类型绝不注入season或episode且统一模板不产生Season01", func(t *testing.T) {
		pm := ParseTitle("Sample.Movie.2025.2160p.WEB-DL.H.265-DEMO.mkv", "")
		unexpectedSeason := 1
		media := &domain.MediaInfo{
			Title:  "示例电影",
			Year:   "2025",
			Type:   domain.MediaTypeMovie,
			Season: &unexpectedSeason,
		}
		ctx := BuildRenameContext(pm, media, ".mkv")
		for _, forbidden := range []string{"season", "season_format", "season_fmt", "episode", "episode_format", "season_episode"} {
			if val, exists := ctx[forbidden]; exists {
				t.Fatalf("电影重命名上下文不应包含 %q，实际=%#v", forbidden, val)
			}
		}

		unifiedTpl := "{{title}} ({{year}}){% if season %}/Season {{season|zfill:2}}{% endif %}/{{title}} ({{year}}){% if season_episode %} - {{season_episode}}{% endif %}{{fileExt}}"
		got, err := RenderRenamePath(unifiedTpl, ctx, "")
		if err != nil {
			t.Fatalf("电影统一模板渲染失败: %v", err)
		}
		want := "示例电影 (2025)/示例电影 (2025).mkv"
		if got != want {
			t.Fatalf("电影统一模板不应产生 Season 01:\ngot:  %q\nwant: %q", got, want)
		}
	})

	t.Run("电视剧缺省季号兜底字符串1与S01", func(t *testing.T) {
		e3 := 3
		pm := &domain.ParsedMedia{
			OrgString:    "Sample.Show.EP03.1080p.mkv",
			Title:        "Sample Show",
			Type:         domain.MediaTypeTV,
			BeginEpisode: &e3,
		}
		media := &domain.MediaInfo{
			Title: "示例剧集",
			Year:  "2025",
			Type:  domain.MediaTypeTV,
		}
		ctx := BuildRenameContext(pm, media, ".mkv")
		if got, ok := ctx["season"].(string); !ok || got != "1" {
			t.Fatalf("TV 缺省季号应兜底 \"1\"，实际=%#v", ctx["season"])
		}
		if got, _ := ctx["season_format"].(string); got != "S01" {
			t.Fatalf("TV 缺省 season_format = %q, want S01", got)
		}
		if got, _ := ctx["season_fmt"].(string); got != "S01" {
			t.Fatalf("TV 缺省 season_fmt = %q, want S01", got)
		}
	})

	t.Run("单文件多集S01E01-E02保留完整集号范围与E00真值", func(t *testing.T) {
		pmMulti := ParseTitle("Sample.Drama.S01E01-E02.2025.1080p.WEB-DL.mkv", "")
		media := &domain.MediaInfo{
			Title: "示例剧集",
			Year:  "2025",
			Type:  domain.MediaTypeTV,
		}
		ctxMulti := BuildRenameContext(pmMulti, media, ".mkv")
		if got, ok := ctxMulti["episode"].(string); !ok || got != "1-2" {
			t.Fatalf("多集 episode 应为 \"1-2\"，实际=%#v", ctxMulti["episode"])
		}
		if got, _ := ctxMulti["episode_format"].(string); got != "E01-E02" {
			t.Fatalf("多集 episode_format = %q, want E01-E02", got)
		}
		if got, _ := ctxMulti["season_episode"].(string); got != "S01E01-E02" {
			t.Fatalf("多集 season_episode = %q, want S01E01-E02", got)
		}
		gotMulti, err := RenderRenamePath("{{title}}/Season {{season|zfill:2}}/{{title}} - E{{episode}}{{fileExt}}", ctxMulti, "")
		if err != nil {
			t.Fatalf("多集模板渲染失败: %v", err)
		}
		if gotMulti != "示例剧集/Season 01/示例剧集 - E1-2.mkv" {
			t.Fatalf("多集模板渲染结果异常: got=%q", gotMulti)
		}

		// E00 先导片
		pmEp0 := ParseTitle("Sample.Drama.S01E00.2025.1080p.WEB-DL.mkv", "")
		ctxEp0 := BuildRenameContext(pmEp0, media, ".mkv")
		if got, ok := ctxEp0["episode"].(string); !ok || got != "0" {
			t.Fatalf("E00 episode 应为字符串 \"0\"，实际=%#v", ctxEp0["episode"])
		}
		gotEp0, err := RenderRenamePath("{{title}}/{% if episode %}E{{episode|zfill:2}}{% endif %}{% if variant %} [{{variant}}]{% endif %}{{fileExt}}", ctxEp0, "")
		if err != nil {
			t.Fatalf("E00 模板渲染失败: %v", err)
		}
		if !strings.HasPrefix(gotEp0, "示例剧集/E00") {
			t.Fatalf("E00 if-episode 条件块不应判假: got=%q", gotEp0)
		}
	})
}
