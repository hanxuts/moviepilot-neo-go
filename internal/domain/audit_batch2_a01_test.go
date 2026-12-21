package domain_test

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestA01_DecodePriorityAndShouldUpgradeAcrossTierCountChanges(t *testing.T) {
	// 场景 1：多规则组串联（combinedTierCount=4）下命中的次档（tierIdx=1, tierRank=3, L3=0）
	// 编码为 3*2000 + 500 = 6500。
	// 若误用单组 tierCount=2 解码，绝不能把 tierIdx=-1 截断为 0（否则会误判为最高档提前永久归档）。
	encodedCombinedTier1 := domain.EncodePriority(4, 1, 0)
	if encodedCombinedTier1 != 6500 {
		t.Fatalf("unexpected encoded value: got=%d want=6500", encodedCombinedTier1)
	}
	if idx, score := domain.DecodePriority(encodedCombinedTier1, 2); idx != -1 || score != 0 {
		t.Fatalf("错用单组 tierCount=2 解码 4 档次档时应保留负值 tierIdx=-1 而非截断为 0，实际 idx=%d score=%d", idx, score)
	}
	if idx, _, valid := domain.DecodePriorityChecked(encodedCombinedTier1, 2); valid || idx != -1 {
		t.Fatalf("DecodePriorityChecked 应识别档位空间失配 valid=false idx=-1，实际 valid=%v idx=%d", valid, idx)
	}
	if idx, score, valid := domain.DecodePriorityChecked(encodedCombinedTier1, 4); !valid || idx != 1 || score != 0 {
		t.Fatalf("使用正确组合总档位数 tierCount=4 应精准还原 tierIdx=1 score=0，实际 valid=%v idx=%d score=%d", valid, idx, score)
	}

	// 场景 2：旧记录为 4 档次档（encoded=6500），当前单组变为 2 档、新候选为 2 档最高档但 L3 较高；
	// 未知旧 TierCount 时，旧编码 tierRank=3 > candTierCount=2，保守禁止误判同档分差反向洗版。
	candTwoTierTop := domain.FilterDecision{
		Passed:          true,
		TierCount:       2,
		TierIndex:       0,
		L3Score:         100,
		EncodedPriority: domain.EncodePriority(2, 0, 100),
	}
	if domain.ShouldUpgrade(candTwoTierTop, encodedCombinedTier1, 10) {
		t.Fatalf("旧记录 tierRank 超出新规则总档位时 ShouldUpgrade 不应将其截断为 tierIdx=0 后按分差误放行")
	}

	// 场景 3：已知旧记录编码时的真实 TierCount=2 且旧记录为最高档（tierIdx=0, encoded=4500）；
	// 规则组扩容为 4 档后，新候选仅为次高档（tierIdx=1, encoded=6500）。
	// 传入 existingTierCount=2 后应精准识别旧记录为 tierIdx=0，禁止次高档反向洗版！
	oldTopInTwoTiers := domain.EncodePriority(2, 0, 50)
	candSecondInFourTiers := domain.FilterDecision{
		Passed:          true,
		TierCount:       4,
		TierIndex:       1,
		L3Score:         200,
		EncodedPriority: domain.EncodePriority(4, 1, 200),
	}
	if domain.ShouldUpgradeWithTierCount(candSecondInFourTiers, oldTopInTwoTiers, 2, 10) {
		t.Fatalf("规则组从 2 档扩为 4 档后，次高档(tierIdx=1) 绝不应反向洗掉旧最高档(tierIdx=0)")
	}

	// 场景 4：同为最高档（oldTier=0 vs candTier=0），分差达标允许正常同档洗版，分差不足拒绝。
	candTopInFourTiersBetter := domain.FilterDecision{
		Passed:          true,
		TierCount:       4,
		TierIndex:       0,
		L3Score:         80,
		EncodedPriority: domain.EncodePriority(4, 0, 80),
	}
	if !domain.ShouldUpgradeWithTierCount(candTopInFourTiersBetter, oldTopInTwoTiers, 2, 20) {
		t.Fatalf("跨 TierCount 同为最高档且 L3 分差 80-50=30 >= 20 应允许升级")
	}
	candTopInFourTiersSmallDelta := domain.FilterDecision{
		Passed:          true,
		TierCount:       4,
		TierIndex:       0,
		L3Score:         60,
		EncodedPriority: domain.EncodePriority(4, 0, 60),
	}
	if domain.ShouldUpgradeWithTierCount(candTopInFourTiersSmallDelta, oldTopInTwoTiers, 2, 20) {
		t.Fatalf("跨 TierCount 同为最高档但 L3 分差 60-50=10 < 20 应拒绝升级")
	}
}
