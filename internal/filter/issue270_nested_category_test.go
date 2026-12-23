package filter

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue270_FilterProfileNestedCategoryRouting(t *testing.T) {
	eng := NewEngine([]domain.StructuredFilterProfile{
		{
			Name:      "华语剧集4K组",
			Enabled:   true,
			MediaType: "电视剧",
			Category:  "剧集/华语剧集,动漫/日韩动漫",
			L1: domain.L1HardGates{
				BlockedResolutions: []string{"1080p"},
			},
			L2Tiers: []domain.L2QualityTier{
				{Name: "NestedCat4K", Resolutions: []string{"2160p"}},
			},
		},
	})

	pm4k := &domain.ParsedMedia{
		Title:        "Example Show",
		Type:         domain.MediaTypeTV,
		ResourcePix:  "2160p",
		ResourceType: "WEB-DL",
	}
	ti4k := &domain.TorrentInfo{
		Title: "Example.Show.S01E01.2025.2160p.WEB-DL.H265-GROUP",
	}

	// 命中带 '/' 的完整二级分类名
	dec, err := eng.EvaluateForMedia(context.Background(), "", domain.FilterMediaContext{
		MediaType: domain.MediaTypeTV,
		Category:  "剧集/华语剧集",
		Scene:     "subscribe",
	}, pm4k, ti4k)
	if err != nil || dec == nil || !dec.Passed || dec.TierName != "NestedCat4K" {
		t.Fatalf("带 '/' 的二级分类名应精确命中规则组: dec=%+v err=%v", dec, err)
	}

	// 不应把 "剧集/华语剧集" 拆成 "剧集" 导致误匹配该规则组
	pm1080 := &domain.ParsedMedia{
		Title:        "Example Show",
		Type:         domain.MediaTypeTV,
		ResourcePix:  "1080p",
		ResourceType: "WEB-DL",
	}
	ti1080 := &domain.TorrentInfo{
		Title: "Example.Show.S01E01.2025.1080p.WEB-DL.H265-GROUP",
	}
	decSplit, err := eng.EvaluateForMedia(context.Background(), "", domain.FilterMediaContext{
		MediaType: domain.MediaTypeTV,
		Category:  "剧集",
		Scene:     "subscribe",
	}, pm1080, ti1080)
	if err != nil {
		t.Fatalf("EvaluateForMedia error: %v", err)
	}
	if decSplit != nil && !decSplit.Passed {
		t.Fatalf("不应将「剧集/华语剧集」按 '/' 拆分导致「剧集」误命中并被 1080p 红线拦截: %+v", decSplit)
	}
}
