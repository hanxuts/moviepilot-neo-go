package indexer

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
)

func TestParityP1A_SearchEngineApplyFilterFailClosedOnProfileError(t *testing.T) {
	ctx := context.Background()
	eng := filter.NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "已禁用搜索规则",
			Enabled: false,
			L2Tiers: []domain.L2QualityTier{
				{Name: "T1", Resolutions: []string{"1080p"}},
			},
		},
	})
	eng.SetSceneRuleGroups("search", []string{"已禁用搜索规则"})

	se := NewSearchEngine(NewSpiderRegistry(nil, nil), nil)
	item := SearchResultItem{
		Torrent: domain.TorrentInfo{
			Title:   "Example.Movie.2026.1080p.WEB-DL-GRP",
			Size:    2 << 30,
			Seeders: 15,
		},
		Parsed: &domain.ParsedMedia{
			Title:        "Example Movie",
			Year:         "2026",
			Type:         domain.MediaTypeMovie,
			ResourcePix:  "1080p",
			ResourceType: "WEB-DL",
		},
	}

	se.applyFilterToItem(ctx, &item, SearchRequest{
		MediaType:   domain.MediaTypeMovie,
		Filter:      eng,
		FilterScene: "search",
	})

	if item.Decision == nil {
		t.Fatalf("规则组配置错误时 item.Decision 不得为 nil（否则会被下游 Fail-Open 放行）")
	}
	if item.Decision.Passed {
		t.Fatalf("规则组全部禁用时必须 Fail-Closed 拦截，实际 Decision=%+v", item.Decision)
	}
	if !strings.Contains(item.Decision.RejectReason, "过滤规则组配置错误") {
		t.Fatalf("RejectReason 应包含配置错误说明，实际=%q", item.Decision.RejectReason)
	}
	if len(item.Decision.Traces) == 0 || item.Decision.Traces[len(item.Decision.Traces)-1].RuleID != "profile_config_error" {
		t.Fatalf("Traces 应记录 profile_config_error，实际=%+v", item.Decision.Traces)
	}
}
