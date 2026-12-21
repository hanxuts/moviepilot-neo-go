package chain

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

type stubVariantLibraryChecker struct {
	presence LibraryPresence
}

func (s *stubVariantLibraryChecker) CheckLibraryPresence(_ context.Context, _ *SubscribeRecord) (LibraryPresence, error) {
	return s.presence, nil
}

func TestSubscribeVariantDualTrackIsolation(t *testing.T) {
	ctx := context.Background()

	t.Run("同轮正片与Pure/Plus互不覆盖且同变体内严格去重", func(t *testing.T) {
		sb := newSubscribeSandbox(t)
		subID, err := sb.chain.AddSubscribe(ctx, &SubscribeRecord{
			Name:                "喜人奇妙夜",
			Type:                domain.MediaTypeTV,
			TMDBID:              255001,
			Season:              3,
			TotalEpisode:        10,
			StartEpisode:        1,
			Include:             "ADWeb",
			IncludeVariants:     true,
			IncludeVariantTypes: []string{"Plus", "Pure", "Special"},
		}, true, false)
		if err != nil {
			t.Fatalf("AddSubscribe 失败: %v", err)
		}

		mainE2 := mkCand("Amazing Night S03E02 2026 2160p TX WEB-DL H265 DDP2.0-ADWeb", "main_e2", &domain.ParsedMedia{
			BeginSeason: ptrInt(3), BeginEpisode: ptrInt(2),
			ResourcePix: "2160p", ResourceType: "WEB-DL", ResourceTeam: "ADWeb",
		})
		mainE2.Torrent.Seeders = 288

		pureE2High := mkCand("Amazing Night S03E02 Pure 2026 2160p TX WEB-DL H265 DDP2.0-ADWeb", "pure_e2_4k", &domain.ParsedMedia{
			BeginSeason: ptrInt(3), BeginEpisode: ptrInt(2),
			ContentVariant: domain.VariantPure,
			ResourcePix:    "2160p", ResourceType: "WEB-DL", ResourceTeam: "ADWeb",
		})
		pureE2High.Torrent.Seeders = 84

		pureE2Low := mkCand("Amazing Night S03E02 Pure 2026 1080p TX WEB-DL H265-ADWeb", "pure_e2_1080p", &domain.ParsedMedia{
			BeginSeason: ptrInt(3), BeginEpisode: ptrInt(2),
			ContentVariant: domain.VariantPure,
			ResourcePix:    "1080p", ResourceType: "WEB-DL", ResourceTeam: "ADWeb",
		})
		pureE2Low.Torrent.Seeders = 50

		plusE2 := mkCand("Amazing Night S03E02 Plus 2026 2160p TX WEB-DL H265 DDP2.0-ADWeb", "plus_e2", &domain.ParsedMedia{
			BeginSeason: ptrInt(3), BeginEpisode: ptrInt(2),
			ContentVariant: domain.VariantPlus,
			ResourcePix:    "2160p", ResourceType: "WEB-DL", ResourceTeam: "ADWeb",
		})
		plusE2.Torrent.Seeders = 60

		round, err := sb.chain.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
			mainE2, pureE2High, pureE2Low, plusE2,
		})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
		}
		if round.SelectedCount != 3 || round.CoveredInFlight != 1 {
			t.Fatalf("正片/Pure/Plus 应各选 1 条且低分 Pure 去重跳过，实际=%+v", round)
		}

		leases := sb.chain.ActiveLeasesSnapshot()
		if len(leases) != 3 {
			t.Fatalf("应建立 3 条按 Variant 隔离的在途租约，实际=%+v", leases)
		}
		variants := make(map[string]bool)
		for _, l := range leases {
			if l.Key.Episode != 2 {
				t.Fatalf("期望集号 2，实际=%+v", l.Key)
			}
			variants[l.Key.Variant] = true
		}
		if !variants[""] || !variants["Pure"] || !variants["Plus"] {
			t.Fatalf("租约 Variant 未正确隔离: %+v", variants)
		}

		// 下一轮仍在途时，同变体再次出现应命中在途锁跳过
		round2, err := sb.chain.ExecuteSubscribeSearch(ctx, subID, "rss", []indexer.SearchResultItem{
			mainE2, pureE2High,
		})
		if err != nil {
			t.Fatalf("第二轮搜索失败: %v", err)
		}
		if round2.SelectedCount != 0 || round2.CoveredInFlight != 2 {
			t.Fatalf("正片与 Pure 仍在途时应分别被对应变体租约跳过，实际=%+v", round2)
		}
	})

	t.Run("正片先入库后Pure仍可下载且Pure入库不扣正片进度也不重复下载", func(t *testing.T) {
		sb := newSubscribeSandbox(t)
		subID, err := sb.chain.AddSubscribe(ctx, &SubscribeRecord{
			Name:                "喜人奇妙夜",
			Type:                domain.MediaTypeTV,
			TMDBID:              255002,
			Season:              3,
			TotalEpisode:        10,
			StartEpisode:        1,
			IncludeVariants:     true,
			IncludeVariantTypes: []string{"Plus", "Pure", "Special"},
		}, true, false)
		if err != nil {
			t.Fatalf("AddSubscribe 失败: %v", err)
		}

		// 1. 正片 E01~E04 先入库回消
		if err := sb.chain.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID: subID, Season: 3, Episodes: []int{1, 2, 3, 4},
		}); err != nil {
			t.Fatalf("正片入库回消失败: %v", err)
		}
		subAfterMain, _ := sb.repo.GetSubscribe(ctx, subID)
		if subAfterMain.LackEpisode != 6 || !slices.Equal(subAfterMain.CompletedEpisodes, []int{1, 2, 3, 4}) {
			t.Fatalf("正片回消后状态异常: lack=%d comp=%v", subAfterMain.LackEpisode, subAfterMain.CompletedEpisodes)
		}

		// 2. 下一轮搜到 E02 正片 + E02 Pure：正片已入库跳过，Pure 未下过必须命中推送！
		mainE2 := mkCand("Amazing Night S03E02 2026 2160p TX WEB-DL H265-ADWeb", "main_e2_done", &domain.ParsedMedia{
			BeginSeason: ptrInt(3), BeginEpisode: ptrInt(2),
			ResourcePix: "2160p", ResourceType: "WEB-DL", ResourceTeam: "ADWeb",
		})
		pureE2 := mkCand("Amazing Night S03E02 Pure 2026 2160p TX WEB-DL H265-ADWeb", "pure_e2_new", &domain.ParsedMedia{
			BeginSeason: ptrInt(3), BeginEpisode: ptrInt(2),
			ContentVariant: domain.VariantPure,
			ResourcePix:    "2160p", ResourceType: "WEB-DL", ResourceTeam: "ADWeb",
		})
		r1, err := sb.chain.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{mainE2, pureE2})
		if err != nil {
			t.Fatalf("搜索失败: %v", err)
		}
		if r1.SelectedCount != 1 || r1.CoveredExisting != 1 {
			t.Fatalf("正片 E02 应已入库跳过、Pure E02 应命中推送，实际=%+v", r1)
		}

		// 3. Pure E02 + Pure E05 先入库：必须记录到 CompletedVariants["Pure"]，且绝不扣除正片 E05 进度！
		if err := sb.chain.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID:    subID,
			Season:         3,
			Episodes:       []int{2},
			ContentVariant: domain.VariantPure,
		}); err != nil {
			t.Fatalf("Pure E02 入库失败: %v", err)
		}
		// 不显式传 ContentVariant，通过 TorrentTitle 兜底识别 Pure E05
		if err := sb.chain.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID:  subID,
			Season:       3,
			Episodes:     []int{5},
			TorrentTitle: "Amazing Night S03E05 Pure 2026 2160p TX WEB-DL H265-ADWeb",
		}); err != nil {
			t.Fatalf("Pure E05 兜底识别入库失败: %v", err)
		}

		subAfterPure, _ := sb.repo.GetSubscribe(ctx, subID)
		if subAfterPure.LackEpisode != 6 || !slices.Equal(subAfterPure.CompletedEpisodes, []int{1, 2, 3, 4}) {
			t.Fatalf("Pure 入库严禁扣除正片进度！actual lack=%d comp=%v", subAfterPure.LackEpisode, subAfterPure.CompletedEpisodes)
		}
		if !slices.Equal(subAfterPure.CompletedVariants["Pure"], []int{2, 5}) {
			t.Fatalf("DB 持久化的 CompletedVariants[Pure] 期望 [2 5]，实际=%+v", subAfterPure.CompletedVariants)
		}

		// 4. 再跑一轮搜索出现正片 E05 + Pure E02 + Pure E05：正片 E05 正常推送，Pure E02/E05 已入库跳过
		mainE5 := mkCand("Amazing Night S03E05 2026 2160p TX WEB-DL H265-ADWeb", "main_e5", &domain.ParsedMedia{
			BeginSeason: ptrInt(3), BeginEpisode: ptrInt(5),
			ResourcePix: "2160p", ResourceType: "WEB-DL", ResourceTeam: "ADWeb",
		})
		pureE5 := mkCand("Amazing Night S03E05 Pure 2026 2160p TX WEB-DL H265-ADWeb", "pure_e5_done", &domain.ParsedMedia{
			BeginSeason: ptrInt(3), BeginEpisode: ptrInt(5),
			ContentVariant: domain.VariantPure,
			ResourcePix:    "2160p", ResourceType: "WEB-DL", ResourceTeam: "ADWeb",
		})
		r2, err := sb.chain.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{mainE5, pureE2, pureE5})
		if err != nil {
			t.Fatalf("第三轮搜索失败: %v", err)
		}
		if r2.SelectedCount != 1 || r2.CoveredExisting != 2 {
			t.Fatalf("正片 E05 应推送，Pure E02/E05 应已入库跳过，实际=%+v", r2)
		}

		// 5. Pure E05 整理失败撤回：只清理 CompletedVariants["Pure"] 中的 5，不影响正片进度
		if err := sb.chain.HandleTransferFailed(ctx, TransferFailedEventPayload{
			SubscribeID:    subID,
			Season:         3,
			Episodes:       []int{5},
			ContentVariant: domain.VariantPure,
			SrcPath:        "/downloads/Amazing.Night.S03E05.Pure.mkv",
			Reason:         "mock fail",
		}); err != nil {
			t.Fatalf("HandleTransferFailed 失败: %v", err)
		}
		subAfterFail, _ := sb.repo.GetSubscribe(ctx, subID)
		if !slices.Equal(subAfterFail.CompletedVariants["Pure"], []int{2}) {
			t.Fatalf("撤回 Pure E05 后期望 CompletedVariants[Pure]=[2]，实际=%+v", subAfterFail.CompletedVariants)
		}
		if !slices.Equal(subAfterFail.CompletedEpisodes, []int{1, 2, 3, 4}) || subAfterFail.LackEpisode != 6 {
			t.Fatalf("Pure 失败撤回不得污染正片状态: comp=%v lack=%d", subAfterFail.CompletedEpisodes, subAfterFail.LackEpisode)
		}
	})

	t.Run("正片全季包不折叠Pure衍生内容", func(t *testing.T) {
		sb := newSubscribeSandbox(t)
		subID, err := sb.chain.AddSubscribe(ctx, &SubscribeRecord{
			Name:                "喜人奇妙夜",
			Type:                domain.MediaTypeTV,
			TMDBID:              255003,
			Season:              3,
			TotalEpisode:        4,
			StartEpisode:        1,
			IncludeVariants:     true,
			IncludeVariantTypes: []string{"Pure"},
		}, true, false)
		if err != nil {
			t.Fatalf("AddSubscribe 失败: %v", err)
		}

		mainPack := mkCand("Amazing Night S03 2026 Complete 2160p TX WEB-DL-ADWeb", "main_pack", &domain.ParsedMedia{
			BeginSeason: ptrInt(3), BeginEpisode: ptrInt(1), EndEpisode: ptrInt(4),
			ResourcePix: "2160p", ResourceType: "WEB-DL", ResourceTeam: "ADWeb",
		})
		mainPack.Torrent.Size = 16 << 30
		mainE1 := mkCand("Amazing Night S03E01 2026 2160p TX WEB-DL-ADWeb", "main_e1", &domain.ParsedMedia{
			BeginSeason: ptrInt(3), BeginEpisode: ptrInt(1),
			ResourcePix: "2160p", ResourceType: "WEB-DL", ResourceTeam: "ADWeb",
		})
		pureE1 := mkCand("Amazing Night S03E01 Pure 2026 2160p TX WEB-DL-ADWeb", "pure_e1", &domain.ParsedMedia{
			BeginSeason: ptrInt(3), BeginEpisode: ptrInt(1),
			ContentVariant: domain.VariantPure,
			ResourcePix:    "2160p", ResourceType: "WEB-DL", ResourceTeam: "ADWeb",
		})

		r, err := sb.chain.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{
			mainPack, mainE1, pureE1,
		})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
		}
		if r.SelectedCount != 2 || r.FoldedBySeasonPack != 1 || !r.SeasonPackUsed {
			t.Fatalf("正片全季包应折叠正片 E01 但放行 Pure E01，实际=%+v", r)
		}
	})

	t.Run("IncludeVariants正片集齐后宽限期内不归档且仍继续搜索衍生内容", func(t *testing.T) {
		sb := newSubscribeSandbox(t)
		sb.chain.deps.LibraryChecker = &stubVariantLibraryChecker{
			presence: LibraryPresence{
				SeasonEpisodes: map[int][]int{3: {1, 2}},
				LiveQueried:    true,
			},
		}
		subID, err := sb.chain.AddSubscribe(ctx, &SubscribeRecord{
			Name:                "喜人奇妙夜",
			Type:                domain.MediaTypeTV,
			TMDBID:              255004,
			Season:              3,
			TotalEpisode:        2,
			StartEpisode:        1,
			IncludeVariants:     true,
			IncludeVariantTypes: []string{"Pure"},
		}, true, false)
		if err != nil {
			t.Fatalf("AddSubscribe 失败: %v", err)
		}

		// 1. 正片全部入库：因开启 IncludeVariants，不得提前归档，且应落盘 main_completed_at 锚点
		if err := sb.chain.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID: subID, Season: 3, Episodes: []int{1, 2},
		}); err != nil {
			t.Fatalf("正片入库回消失败: %v", err)
		}
		subAfterMain, err := sb.repo.GetSubscribe(ctx, subID)
		if err != nil || subAfterMain == nil {
			t.Fatalf("开启 IncludeVariants 时正片集齐不得立即归档: sub=%v err=%v", subAfterMain, err)
		}
		if subAfterMain.Note == nil || subAfterMain.Note["main_completed_at"] == "" {
			t.Fatalf("应写入 main_completed_at 宽限期锚点，实际 note=%+v", subAfterMain.Note)
		}

		// 2. 宽限期内媒体库对齐不得归档
		_, archived := sb.chain.SyncActiveSubscribesWithLibrary(ctx)
		if archived != 0 {
			t.Fatalf("宽限期内媒体库对齐不得归档，实际 archived=%d", archived)
		}

		// 3. 宽限期内 ExecuteSubscribeSearch 不得早停跳过，仍应选中未下载的 Pure E02（跳过已入库正片 E02）
		mainE2 := mkCand("Amazing Night S03E02 2026 2160p TX WEB-DL-ADWeb", "main_e2_lib_done", &domain.ParsedMedia{
			BeginSeason: ptrInt(3), BeginEpisode: ptrInt(2),
			ResourcePix: "2160p", ResourceType: "WEB-DL", ResourceTeam: "ADWeb",
		})
		pureE2 := mkCand("Amazing Night S03E02 Pure 2026 2160p TX WEB-DL-ADWeb", "pure_e2_after_main", &domain.ParsedMedia{
			BeginSeason: ptrInt(3), BeginEpisode: ptrInt(2),
			ContentVariant: domain.VariantPure,
			ResourcePix:    "2160p", ResourceType: "WEB-DL", ResourceTeam: "ADWeb",
		})
		round, err := sb.chain.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{mainE2, pureE2})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
		}
		if round.SkipReason != "" {
			t.Fatalf("开启 IncludeVariants 不得早停跳过搜索，实际 SkipReason=%q", round.SkipReason)
		}
		if round.SelectedCount != 1 || round.CoveredExisting != 1 {
			t.Fatalf("正片集齐后仍应推送 Pure E02 并跳过已入库正片 E02，实际=%+v", round)
		}

		// 4. 即使超过 7 天宽限期，只要仍有未过期的活跃衍生租约，也不得归档
		sb.now = sb.now.Add(DefaultVariantGracePeriod + time.Hour)
		sb.chain.SeedInFlightLease(InFlightEpisodeLease{
			Key:          EpisodeLeaseKey{SubscribeID: subID, Season: 3, Episode: 2, VersionID: "default", Variant: "Pure"},
			TMDBID:       255004,
			DownloadHash: "hash-pure-e02-active",
			TorrentTitle: "Amazing Night S03E02 Pure 2160p",
			Fingerprint:  "fp-pure-e02-active",
		})
		_, archivedWithLease := sb.chain.SyncActiveSubscribesWithLibrary(ctx)
		if archivedWithLease != 0 {
			t.Fatalf("存在活跃衍生租约时不得归档，实际 archived=%d", archivedWithLease)
		}

		// 5. 衍生租约释放且已超 7 天宽限期后，应正常归档
		sb.chain.ReleaseLeasesBySubscribeID(subID)
		_, archivedAfterGrace := sb.chain.SyncActiveSubscribesWithLibrary(ctx)
		if archivedAfterGrace != 1 {
			t.Fatalf("宽限期满且无活跃衍生租约后应正常归档，实际 archived=%d", archivedAfterGrace)
		}
		gone, _ := sb.repo.GetSubscribe(ctx, subID)
		if gone != nil {
			t.Fatalf("归档后活跃表应已删除该订阅，实际=%+v", gone)
		}
	})

	t.Run("HandleTransferFailed按Variant与DownloadHash精准拉黑不误伤同集正片", func(t *testing.T) {
		sb := newSubscribeSandbox(t)
		subID, err := sb.chain.AddSubscribe(ctx, &SubscribeRecord{
			Name:                "喜人奇妙夜",
			Type:                domain.MediaTypeTV,
			TMDBID:              255005,
			Season:              3,
			TotalEpisode:        10,
			StartEpisode:        1,
			IncludeVariants:     true,
			IncludeVariantTypes: []string{"Pure"},
		}, true, false)
		if err != nil {
			t.Fatalf("AddSubscribe 失败: %v", err)
		}

		// 注入同集正片与 Pure 两条在途租约
		sb.chain.SeedInFlightLease(InFlightEpisodeLease{
			Key:          EpisodeLeaseKey{SubscribeID: subID, Season: 3, Episode: 2, VersionID: "default", Variant: ""},
			TMDBID:       255005,
			DownloadHash: "hash-main-e02",
			TorrentTitle: "Amazing Night S03E02 2160p",
			Fingerprint:  "fp-main-e02",
		})
		sb.chain.SeedInFlightLease(InFlightEpisodeLease{
			Key:          EpisodeLeaseKey{SubscribeID: subID, Season: 3, Episode: 2, VersionID: "default", Variant: "Pure"},
			TMDBID:       255005,
			DownloadHash: "hash-pure-e02",
			TorrentTitle: "Amazing Night S03E02 Pure 2160p",
			Fingerprint:  "fp-pure-e02",
		})

		// 场景 A：无 dlHash 时，Pure 失败仅应拉黑 fp-pure-e02，绝不拉黑 fp-main-e02
		if err := sb.chain.HandleTransferFailed(ctx, TransferFailedEventPayload{
			SubscribeID:    subID,
			Season:         3,
			Episodes:       []int{2},
			ContentVariant: domain.VariantPure,
			SrcPath:        "/downloads/Amazing.Night.S03E02.Pure.mkv",
			Reason:         "pure corrupt",
		}); err != nil {
			t.Fatalf("HandleTransferFailed (Pure 无 hash) 失败: %v", err)
		}
		if bl, _ := sb.repo.IsDownloadBlacklisted(ctx, "fp-main-e02", sb.now); bl {
			t.Fatalf("Pure 失败不得误拉黑同集正片指纹 fp-main-e02")
		}
		if bl, _ := sb.repo.IsDownloadBlacklisted(ctx, "fp-pure-e02", sb.now); !bl {
			t.Fatalf("Pure 失败应拉黑自身指纹 fp-pure-e02")
		}

		// 场景 B：有 dlHash 时，仅按 DownloadHash 匹配，绝不误拉黑同集正片指纹
		sb.chain.SeedInFlightLease(InFlightEpisodeLease{
			Key:          EpisodeLeaseKey{SubscribeID: subID, Season: 3, Episode: 3, VersionID: "default", Variant: ""},
			TMDBID:       255005,
			DownloadHash: "hash-main-e03",
			TorrentTitle: "Amazing Night S03E03 2160p",
			Fingerprint:  "fp-main-e03",
		})
		sb.chain.SeedInFlightLease(InFlightEpisodeLease{
			Key:          EpisodeLeaseKey{SubscribeID: subID, Season: 3, Episode: 3, VersionID: "default", Variant: "Pure"},
			TMDBID:       255005,
			DownloadHash: "hash-pure-e03",
			TorrentTitle: "Amazing Night S03E03 Pure 2160p",
			Fingerprint:  "fp-pure-e03",
		})
		if err := sb.chain.HandleTransferFailed(ctx, TransferFailedEventPayload{
			SubscribeID:    subID,
			Season:         3,
			Episodes:       []int{3},
			DownloadHash:   "hash-pure-e03",
			ContentVariant: domain.VariantPure,
			SrcPath:        "/downloads/Amazing.Night.S03E03.Pure.mkv",
			Reason:         "pure e03 corrupt",
		}); err != nil {
			t.Fatalf("HandleTransferFailed (Pure 带 hash) 失败: %v", err)
		}
		if bl, _ := sb.repo.IsDownloadBlacklisted(ctx, "fp-main-e03", sb.now); bl {
			t.Fatalf("Pure 带 hash 失败不得误拉黑同集正片指纹 fp-main-e03")
		}
		if bl, _ := sb.repo.IsDownloadBlacklisted(ctx, "fp-pure-e03", sb.now); !bl {
			t.Fatalf("Pure 带 hash 失败应拉黑自身指纹 fp-pure-e03")
		}
	})
}
