package filter

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestParityP0B_R1_01_NoExplicitAliasHijackAndOrderedChaining 验证 R1-01：
// 1. 库内存在启用的「默认 4K 洗版」时，场景池或单条订阅/搜索显式选择「省流 1080P」或
//    ["全局前置", "省流 1080P"] 绝不被全局 explicitAliasFallback 劫持为 4K；
// 2. 多条非前置规则组按用户指定顺序串联执行（AND 过滤 + 字典序档位优先级组合 + L3 叠加），
//    不丢失后续非前置组。
func TestParityP0B_R1_01_NoExplicitAliasHijackAndOrderedChaining(t *testing.T) {
	ctx := context.Background()

	profiles := []domain.StructuredFilterProfile{
		{
			Name:        "默认 4K 洗版",
			Enabled:     true,
			IsPreFilter: false,
			L2Tiers: []domain.L2QualityTier{
				{Name: "4K 档", Resolutions: []string{"2160p"}},
			},
		},
		{
			Name:        "全局前置",
			Enabled:     true,
			IsPreFilter: true,
			L1: domain.L1HardGates{
				BlockedSources:  []string{"CAM", "TS"},
				ExcludePatterns: []string{`BADGRP`},
			},
		},
		{
			Name:        "省流 1080P",
			Enabled:     true,
			IsPreFilter: false,
			L1: domain.L1HardGates{
				BlockedResolutions: []string{"2160p"},
			},
			L2Tiers: []domain.L2QualityTier{
				{Name: "1080P 省流档", Resolutions: []string{"1080p"}},
			},
			L3Weights: []domain.L3WeightRule{
				{ID: "hevc", Label: "HEVC", Feature: "h265", Weight: 10},
			},
		},
		{
			Name:    "画质分层组",
			Enabled: true,
			L2Tiers: []domain.L2QualityTier{
				{Name: "1080p 档", Resolutions: []string{"1080p"}},
				{Name: "720p 档", Resolutions: []string{"720p"}},
			},
		},
		{
			Name:    "来源中字组",
			Enabled: true,
			L1: domain.L1HardGates{
				RequireChineseSub: true,
			},
			L2Tiers: []domain.L2QualityTier{
				{Name: "WEB-DL 档", Sources: []string{"WEB-DL"}},
				{Name: "HDTV 档", Sources: []string{"HDTV"}},
			},
			L3Weights: []domain.L3WeightRule{
				{ID: "cn", Label: "中字加权", Feature: "cn_sub", Weight: 15},
			},
		},
	}

	eng := NewEngine(profiles)
	eng.SetSceneRuleGroups("subscribe", []string{"全局前置", "省流 1080P"})
	eng.SetSceneRuleGroups("search", []string{"省流 1080P"})

	tor4K := &domain.TorrentInfo{
		Title:       "Sample.Show.S01E01.2160p.WEB-DL.H265-GOODGRP",
		Description: "简繁中字",
		Seeders:     20,
	}
	parsed4K := &domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "WEB-DL", VideoEncode: "H265"}

	tor1080 := &domain.TorrentInfo{
		Title:       "Sample.Show.S01E01.1080p.WEB-DL.H265-GOODGRP",
		Description: "简繁中字",
		Seeders:     20,
	}
	parsed1080 := &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "WEB-DL", VideoEncode: "H265"}

	torBadGrp := &domain.TorrentInfo{
		Title:       "Sample.Show.S01E01.1080p.WEB-DL.H265-BADGRP",
		Description: "简繁中字",
		Seeders:     20,
	}

	// 1. 场景池 ["全局前置", "省流 1080P"] 绝不被「默认 4K 洗版」劫持
	dec4KSub, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
		MediaType: domain.MediaTypeTV,
		Category:  "欧美剧",
		Scene:     "subscribe",
	}, parsed4K, tor4K)
	if err != nil {
		t.Fatalf("subscribe 场景评估失败: %v", err)
	}
	if dec4KSub.Passed {
		t.Fatalf("场景配置省流 1080P 不应被默认 4K 洗版劫持放行 2160p，实际 dec=%+v", dec4KSub)
	}

	dec1080Sub, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
		MediaType: domain.MediaTypeTV,
		Category:  "欧美剧",
		Scene:     "subscribe",
	}, parsed1080, tor1080)
	if err != nil || !dec1080Sub.Passed || dec1080Sub.TierName != "1080P 省流档" {
		t.Fatalf("subscribe 场景应命中 1080P 省流档，实际 dec=%+v err=%v", dec1080Sub, err)
	}

	decBadPre, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
		MediaType: domain.MediaTypeTV,
		Category:  "欧美剧",
		Scene:     "subscribe",
	}, parsed1080, torBadGrp)
	if err != nil || decBadPre.Passed || !strings.Contains(decBadPre.RejectReason, "全局前置") {
		t.Fatalf("subscribe 场景前置组应拦截 BADGRP，实际 dec=%+v err=%v", decBadPre, err)
	}

	// 2. search 场景单选通用组 ["省流 1080P"] 同样不被默认 4K 劫持
	dec4KSearch, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
		MediaType: domain.MediaTypeMovie,
		Category:  "外语电影",
		Scene:     "search",
	}, parsed4K, tor4K)
	if err != nil || dec4KSearch.Passed {
		t.Fatalf("search 场景配置省流 1080P 应拦截 2160p，实际 dec=%+v err=%v", dec4KSearch, err)
	}

	// 3. 显式 OrderedRuleNames ["全局前置", "省流 1080P"] 与逗号分隔均不被默认 4K 劫持
	for _, tc := range []struct {
		name    string
		profile string
		ordered []string
	}{
		{"ordered_slice", "", []string{"全局前置", "省流 1080P"}},
		{"comma_profile", "全局前置,省流 1080P", nil},
	} {
		d4k, derr := eng.EvaluateForMedia(ctx, tc.profile, domain.FilterMediaContext{
			MediaType:        domain.MediaTypeTV,
			Category:         "欧美剧",
			OrderedRuleNames: tc.ordered,
			Scene:            "subscribe",
		}, parsed4K, tor4K)
		if derr != nil || d4k.Passed {
			t.Fatalf("%s 不应被默认 4K 洗版劫持放行 2160p，实际 dec=%+v err=%v", tc.name, d4k, derr)
		}
		d1080, derr := eng.EvaluateForMedia(ctx, tc.profile, domain.FilterMediaContext{
			MediaType:        domain.MediaTypeTV,
			Category:         "欧美剧",
			OrderedRuleNames: tc.ordered,
			Scene:            "subscribe",
		}, parsed1080, tor1080)
		if derr != nil || !d1080.Passed || d1080.TierName != "1080P 省流档" {
			t.Fatalf("%s 应命中 1080P 省流档，实际 dec=%+v err=%v", tc.name, d1080, derr)
		}
	}

	// 4. 多非前置规则组按序串联：["全局前置", "画质分层组", "来源中字组"]
	//    - 无中字应被第二组「来源中字组」L1 拦截（不能只跑第一组就返回）
	tor1080NoSub := &domain.TorrentInfo{
		Title:   "Sample.Show.S01E01.1080p.WEB-DL.H265-GOODGRP",
		Seeders: 20,
	}
	decNoSub, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
		MediaType:        domain.MediaTypeTV,
		OrderedRuleNames: []string{"全局前置", "画质分层组", "来源中字组"},
	}, parsed1080, tor1080NoSub)
	if err != nil || decNoSub.Passed || !strings.Contains(decNoSub.RejectReason, "来源中字组") {
		t.Fatalf("多非前置组串联时，无中字必须被第二组「来源中字组」L1 拦截，实际 dec=%+v err=%v", decNoSub, err)
	}

	//    - 组合优先级严格满足：1080p+WEB-DL > 1080p+HDTV > 720p+WEB-DL
	d1080Web, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
		MediaType:        domain.MediaTypeTV,
		OrderedRuleNames: []string{"画质分层组", "来源中字组"},
	}, &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "WEB-DL"}, &domain.TorrentInfo{
		Title: "Sample.Show.S01E01.1080p.WEB-DL-GOODGRP", Description: "中字",
	})
	d1080HDTV, err2 := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
		MediaType:        domain.MediaTypeTV,
		OrderedRuleNames: []string{"画质分层组", "来源中字组"},
	}, &domain.ParsedMedia{ResourcePix: "1080p", ResourceType: "HDTV"}, &domain.TorrentInfo{
		Title: "Sample.Show.S01E01.1080p.HDTV-GOODGRP", Description: "中字",
	})
	d720Web, err3 := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
		MediaType:        domain.MediaTypeTV,
		OrderedRuleNames: []string{"画质分层组", "来源中字组"},
	}, &domain.ParsedMedia{ResourcePix: "720p", ResourceType: "WEB-DL"}, &domain.TorrentInfo{
		Title: "Sample.Show.S01E01.720p.WEB-DL-GOODGRP", Description: "中字",
	})
	if err != nil || err2 != nil || err3 != nil || !d1080Web.Passed || !d1080HDTV.Passed || !d720Web.Passed {
		t.Fatalf("多非前置组串联通过用例失败: err=(%v,%v,%v) decs=(%+v, %+v, %+v)", err, err2, err3, d1080Web, d1080HDTV, d720Web)
	}
	if d1080Web.TierCount != 4 {
		t.Fatalf("2x2 串联组合 TierCount 应为 4，实际=%d", d1080Web.TierCount)
	}
	if !(d1080Web.EncodedPriority > d1080HDTV.EncodedPriority && d1080HDTV.EncodedPriority > d720Web.EncodedPriority) {
		t.Fatalf("多组串联优先级序错误: 1080Web=%d > 1080HDTV=%d > 720Web=%d",
			d1080Web.EncodedPriority, d1080HDTV.EncodedPriority, d720Web.EncodedPriority)
	}
	if !domain.ShouldUpgrade(*d1080Web, d1080HDTV.EncodedPriority, 10) {
		t.Fatalf("1080p+WEB-DL 应可洗版升级 1080p+HDTV")
	}
	if !domain.ShouldUpgrade(*d1080HDTV, d720Web.EncodedPriority, 10) {
		t.Fatalf("1080p+HDTV 应可洗版升级 720p+WEB-DL")
	}

	// 5. 未配置场景且未传 OrderedRuleNames 时，默认全局回退仍命中「默认 4K 洗版」
	decDefault, err := eng.EvaluateForMedia(ctx, "", domain.FilterMediaContext{
		MediaType: domain.MediaTypeMovie,
	}, parsed4K, tor4K)
	if err != nil || !decDefault.Passed || decDefault.TierName != "4K 档" {
		t.Fatalf("未配置场景回退应命中默认 4K 洗版，实际 dec=%+v err=%v", decDefault, err)
	}
}
