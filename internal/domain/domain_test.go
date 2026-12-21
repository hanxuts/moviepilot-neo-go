package domain_test

import (
	"errors"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestMediaRelPathAndProjector(t *testing.T) {
	rel, err := domain.NewMediaRelPath("Movies/Dune (2021)/Dune (2021) 2160p.mkv")
	if err != nil {
		t.Fatalf("合法相对路径构造失败: %v", err)
	}
	if rel.Dir() != "Movies/Dune (2021)" {
		t.Fatalf("Dir 错误: got=%q", rel.Dir())
	}

	// 路径穿越与 HTTP URL 拒绝
	if _, err := domain.NewMediaRelPath("../secret/passwd"); !errors.Is(err, domain.ErrInvalidMediaRelPath) {
		t.Fatalf("应拒绝路径穿越，实际 err=%v", err)
	}
	if _, err := domain.NewMediaRelPath("https://cdn.example.com/video.mkv"); !errors.Is(err, domain.ErrInvalidMediaRelPath) {
		t.Fatalf("应拒绝 HTTP URL，实际 err=%v", err)
	}

	proj := domain.PathProjector{LocalRoot: "/media/local"}
	gotLocal := proj.LocalPath(rel)
	if gotLocal != "/media/local/Movies/Dune (2021)/Dune (2021) 2160p.mkv" {
		t.Fatalf("LocalPath 错误: %q", gotLocal)
	}
	back, err := proj.FromLocal(gotLocal)
	if err != nil || back != rel {
		t.Fatalf("FromLocal 反投影不幂等: back=%q err=%v", back, err)
	}
}

func TestPriorityEncodingAndUpgrade(t *testing.T) {
	tierCount := 3
	pTier0Low := domain.EncodePriority(tierCount, 0, -50)
	pTier1High := domain.EncodePriority(tierCount, 1, 900)
	if pTier0Low <= pTier1High {
		t.Fatalf("高档位优先级必须严格大于低档位: tier0=%d tier1=%d", pTier0Low, pTier1High)
	}

	idx, score := domain.DecodePriority(pTier0Low, tierCount)
	if idx != 0 || score != -50 {
		t.Fatalf("DecodePriority 还原错误: idx=%d score=%d", idx, score)
	}

	// 同档分差校验
	existing := domain.EncodePriority(tierCount, 1, 100)
	candSameSmall := domain.FilterDecision{Passed: true, TierCount: tierCount, TierIndex: 1, L3Score: 115}
	if domain.ShouldUpgrade(candSameSmall, existing, 20) {
		t.Fatalf("同档分差 15 < UpgradeMinDelta 20 不应触发洗版")
	}
	candSameEnough := domain.FilterDecision{Passed: true, TierCount: tierCount, TierIndex: 1, L3Score: 120}
	if !domain.ShouldUpgrade(candSameEnough, existing, 20) {
		t.Fatalf("同档分差 20 >= UpgradeMinDelta 20 应触发洗版")
	}
	candHigherTier := domain.FilterDecision{Passed: true, TierCount: tierCount, TierIndex: 0, L3Score: -100}
	if !domain.ShouldUpgrade(candHigherTier, existing, 50) {
		t.Fatalf("跨高档必触发洗版")
	}
}
