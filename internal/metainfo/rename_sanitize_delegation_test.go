package metainfo

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestRenameSanitizeDelegationToPluginSDK(t *testing.T) {
	t.Run("RenderRenamePath与pluginsdk.SanitizeRenameDict清洗口径一致", func(t *testing.T) {
		cases := []struct {
			name string
			tpl  string
			ctx  map[string]any
			want string
		}{
			{
				name: "Fate/stay night",
				tpl:  "{{title}} ({{year}})/{{title}} ({{year}}){{fileExt}}",
				ctx: map[string]any{
					"title":   "Fate/stay night",
					"year":    "2014",
					"fileExt": ".mkv",
				},
				want: "Fate stay night (2014)/Fate stay night (2014).mkv",
			},
			{
				name: "Face/Off",
				tpl:  "{{title}} ({{year}})/{{title}}{{fileExt}}",
				ctx: map[string]any{
					"title":   "Face/Off",
					"year":    "1997",
					"fileExt": ".mkv",
				},
				want: "Face Off (1997)/Face Off.mkv",
			},
			{
				name: "含斜杠org_string与冒号",
				tpl:  "{{title}}/{{org_string}}{{fileExt}}",
				ctx: map[string]any{
					"title":      "Top Gun: Maverick",
					"org_string": "Movie/2022/Top.Gun:Maverick.2160p",
					"fileExt":    ".mkv",
				},
				want: "Top Gun： Maverick/Movie 2022 Top.Gun：Maverick.2160p.mkv",
			},
			{
				name: "严格字段剥离dotdot",
				tpl:  "{{title}}/{{title}}{% if variant %} [{{variant}}]{% endif %}{{fileExt}}",
				ctx: map[string]any{
					"title":   "Test",
					"variant": "../Director/Cut\\..v2",
					"fileExt": ".mkv",
				},
				want: "Test/Test [Director Cut v2].mkv",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got, err := RenderRenamePath(tc.tpl, tc.ctx, "")
				if err != nil {
					t.Fatalf("RenderRenamePath 失败: %v", err)
				}
				if got != tc.want {
					t.Fatalf("RenderRenamePath = %q, want %q", got, tc.want)
				}
			})
		}

		// 验证 sanitizeRenameDict 与 pluginsdk.SanitizeRenameDict 输出逐字段一致
		sample := map[string]any{
			"_secret":    "hidden",
			"title":      "Fate/stay night: Heaven's Feel",
			"en_title":   "Face/Off",
			"org_string": "Folder/Sub\\Name:1",
			"variant":    "../4K/HDR",
			"audioCodec": "DTS:X",
			"season":     1,
		}
		gotHost := sanitizeRenameDict(sample, false)
		gotSDK := pluginsdk.SanitizeRenameDict(sample)
		if len(gotHost) != len(gotSDK) {
			t.Fatalf("字段数不一致: host=%d sdk=%d", len(gotHost), len(gotSDK))
		}
		for k, want := range gotSDK {
			if gotHost[k] != want {
				t.Errorf("字段 %q 不一致: host=%v sdk=%v", k, gotHost[k], want)
			}
		}
	})

	t.Run("ApplyTransferRenameHook仍透传原始title与org_string", func(t *testing.T) {
		rawCtx := map[string]any{
			"title":      "Fate/stay night",
			"org_string": "Anime/Fate.stay.night.S01E01.mkv",
		}
		var gotTitle, gotOrg string
		invoker := stubTransferRenameInvoker{fn: func(in domain.TransferRenameHookInput) domain.TransferRenameHookResult {
			gotTitle, _ = in.RenameDict["title"].(string)
			gotOrg, _ = in.RenameDict["org_string"].(string)
			return domain.TransferRenameHookResult{Updated: false}
		}}
		_ = ApplyTransferRenameHook(t.Context(), invoker, "{{title}}{{fileExt}}", rawCtx, &domain.MediaInfo{Title: "Fate/stay night"}, "Fate stay night.mkv", "")
		if gotTitle != "Fate/stay night" {
			t.Fatalf("Hook 应收到原始 title=%q, 实际=%q", "Fate/stay night", gotTitle)
		}
		if gotOrg != "Anime/Fate.stay.night.S01E01.mkv" {
			t.Fatalf("Hook 应收到原始 org_string=%q, 实际=%q", "Anime/Fate.stay.night.S01E01.mkv", gotOrg)
		}
	})
}
