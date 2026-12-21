package filter

import (
	"context"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestA11_L2AndL3RegexMatchTorrentLabelsConsistentWithL1(t *testing.T) {
	ctx := context.Background()

	singleProfile := domain.StructuredFilterProfile{
		Name:    "labels-single",
		Enabled: true,
		L2Tiers: []domain.L2QualityTier{
			{
				Name:       "官组原生中字标签档",
				MatchRegex: `(?i)官方|中字标签`,
			},
			{
				Name:        "兜底 1080p",
				Resolutions: []string{"1080p"},
			},
		},
		L3Weights: []domain.L3WeightRule{
			{
				ID:     "l3_label_bonus",
				Label:  "命中标签加分",
				Regex:  `(?i)特效中字`,
				Weight: 60,
			},
		},
		UpgradeMinDelta: 10,
	}

	secondProfile := domain.StructuredFilterProfile{
		Name:    "labels-chain-2",
		Enabled: true,
		L2Tiers: []domain.L2QualityTier{
			{
				Name:       "杜比标签优先",
				MatchRegex: `(?i)杜比视界标签`,
			},
			{
				Name:        "兜底档",
				Resolutions: []string{"1080p"},
			},
		},
		L3Weights: []domain.L3WeightRule{
			{
				ID:     "l3_chain_label_bonus",
				Label:  "串联标签加分",
				Regex:  `(?i)国语标签`,
				Weight: 45,
			},
		},
		UpgradeMinDelta: 10,
	}

	eng := NewEngine([]domain.StructuredFilterProfile{singleProfile, secondProfile})
	parsed := &domain.ParsedMedia{
		Title:        "Sample Show",
		ResourcePix:  "1080p",
		ResourceType: "WEB-DL",
	}
	// 关键：标题和副标题均不含标签关键词，仅在 TorrentInfo.Labels 中携带
	tor := &domain.TorrentInfo{
		Title:       "Sample.Show.S01E01.1080p.WEB-DL.H264-GROUP",
		Description: "Plain English subtitle only",
		Labels:      []string{"官方", "特效中字", "杜比视界标签", "国语标签"},
		Seeders:     50,
	}

	// 1. 单规则组路径：L2 档位正则与 L3 权重正则均应命中 TorrentInfo.Labels
	decSingle, err := eng.Evaluate(ctx, "labels-single", parsed, tor)
	if err != nil {
		t.Fatalf("Evaluate single failed: %v", err)
	}
	if !decSingle.Passed || decSingle.TierIndex != 0 {
		t.Fatalf("单规则组 L2 MatchRegex 应命中 Labels 进入 Tier 0，实际 passed=%v tierIdx=%d tierName=%q", decSingle.Passed, decSingle.TierIndex, decSingle.TierName)
	}
	if decSingle.L3Score != 60 {
		t.Fatalf("单规则组 L3 Regex 应命中 Labels 获得 +60 分，实际 L3Score=%d", decSingle.L3Score)
	}

	// 2. 多规则组串联路径：两组 L2 档位正则与两组 L3 权重正则均应命中 TorrentInfo.Labels
	decChain, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
		MediaType:        domain.MediaTypeTV,
		OrderedRuleNames: []string{"labels-single", "labels-chain-2"},
		Scene:            "subscribe",
	}, parsed, tor)
	if err != nil {
		t.Fatalf("EvaluateForMedia chain failed: %v", err)
	}
	if !decChain.Passed || decChain.TierCount != 4 || decChain.TierIndex != 0 {
		t.Fatalf("多规则组串联 L2 MatchRegex 应全部命中 Labels 进入 0/4 档，实际 passed=%v tier=%d/%d", decChain.Passed, decChain.TierIndex, decChain.TierCount)
	}
	if decChain.L3Score != 105 {
		t.Fatalf("多规则组串联 L3 Regex 应累加两组 Labels 加分 60+45=105，实际 L3Score=%d", decChain.L3Score)
	}
}
