package filter

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestParityP1A_ExplicitDisabledSingleProfileReturnsError(t *testing.T) {
	ctx := context.Background()
	sampleParsed := &domain.ParsedMedia{
		Title:        "Sample Show",
		Type:         domain.MediaTypeTV,
		ResourcePix:  "1080p",
		ResourceType: "WEB-DL",
		VideoEncode:  "H.265",
	}
	sampleTor := &domain.TorrentInfo{
		Title:                "Sample.Show.S01E01.1080p.WEB-DL.H265-GRP",
		Size:                 2 << 30,
		Seeders:              20,
		DownloadVolumeFactor: 1.0,
	}

	eng := NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "已禁用规则组",
			Enabled: false,
			L2Tiers: []domain.L2QualityTier{
				{Name: "Only1080p", Resolutions: []string{"1080p"}},
			},
		},
		{
			Name:    "启用规则组",
			Enabled: true,
			L2Tiers: []domain.L2QualityTier{
				{Name: "Active1080p", Resolutions: []string{"1080p"}},
			},
		},
	})

	// 1. 显式指定单个被禁用的规则组必须返回 error（Fail-Closed），绝不放行执行
	if dec, err := eng.EvaluateForMedia(ctx, "已禁用规则组", domain.FilterMediaContext{
		MediaType:        domain.MediaTypeTV,
		OrderedRuleNames: []string{"已禁用规则组"},
		Scene:            "subscribe",
	}, sampleParsed, sampleTor); err == nil {
		t.Fatalf("显式指定单个已禁用规则组必须返回 error，实际 dec=%+v", dec)
	} else if !strings.Contains(err.Error(), "未启用") {
		t.Fatalf("错误信息应说明规则组未启用，实际=%v", err)
	}

	// 2. 显式指定不存在的规则组必须返回 error
	if _, err := eng.EvaluateForMedia(ctx, "已删除的规则组", domain.FilterMediaContext{
		MediaType: domain.MediaTypeTV,
		Scene:     "subscribe",
	}, sampleParsed, sampleTor); err == nil {
		t.Fatalf("显式指定不存在规则组必须返回 error")
	}

	// 3. 全局场景配置的规则组全部禁用时必须返回 error
	eng.SetSceneRuleGroups("subscribe", []string{"已禁用规则组"})
	if _, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
		MediaType: domain.MediaTypeTV,
		Scene:     "subscribe",
	}, sampleParsed, sampleTor); err == nil {
		t.Fatalf("场景规则组全部禁用时必须返回 error")
	}

	// 4. 未配置任何规则组的空引擎仍走默认放行，不误伤正常场景
	emptyEng := NewEngine(nil)
	dec, err := emptyEng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
		MediaType: domain.MediaTypeTV,
		Scene:     "subscribe",
	}, sampleParsed, sampleTor)
	if err != nil || dec == nil || !dec.Passed {
		t.Fatalf("未配置任何规则组时应正常默认放行，实际 err=%v dec=%+v", err, dec)
	}
}
