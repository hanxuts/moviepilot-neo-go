package chain

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestParityP1A_SubscribeFailClosedOnMissingOrDisabledFilterGroup(t *testing.T) {
	ctx := context.Background()

	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "parity_p1a_sub.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()

	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	subRepo := NewDBSubscribeRepository(database)

	makeCand := func(title, desc, hash, pageURL string) indexer.SearchResultItem {
		tor := domain.TorrentInfo{
			SiteID:               101,
			SiteName:             "MockSite",
			SiteDomain:           "mock.example.com",
			Title:                title,
			Description:          desc,
			Enclosure:            "magnet:?xt=urn:btih:" + hash,
			PageURL:              pageURL,
			InfoHash:             hash,
			Size:                 2 << 30,
			Seeders:              25,
			DownloadVolumeFactor: 1.0,
		}
		pm, _ := rec.Parse(ctx, tor.Title, tor.Description, nil, false)
		return indexer.SearchResultItem{Torrent: tor, Parsed: pm}
	}

	t.Run("missing_subscribe_filter_group_fails_closed", func(t *testing.T) {
		fEng := filter.NewEngine([]domain.StructuredFilterProfile{
			{
				Name:    "正常规则组",
				Enabled: true,
				L2Tiers: []domain.L2QualityTier{{Name: "T1", Resolutions: []string{"1080p"}}},
			},
		})
		disp := &fix2kCaptureDispatcher{}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       subRepo,
			Recognizer: rec,
			Filter:     fEng,
			Dispatcher: disp,
			StrmStore:  database,
		})
		subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
			Name:             "Nebula Quest",
			Year:             "2026",
			Type:             domain.MediaTypeTV,
			TMDBID:           810001,
			Season:           1,
			TotalEpisode:     12,
			StartEpisode:     1,
			FilterGroups:     []string{"已删除规则组"},
			SkipLibraryCheck: true,
		}, false, false)
		if err != nil {
			t.Fatal(err)
		}

		cands := []indexer.SearchResultItem{
			makeCand("Nebula.Quest.S01E01.480p.CAM-JUNK", "枪版测试", "1111111111111111111111111111111111111111", "https://mock.example.com/details.php?id=1"),
		}
		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", cands)
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch 返回意外错误: %v", err)
		}
		if round.SelectedCount != 0 || len(disp.calls) != 0 {
			t.Fatalf("规则组缺失时必须 Fail-Closed 零下单，实际 selected=%d dispatched=%d", round.SelectedCount, len(disp.calls))
		}
		if len(round.Candidates) != 1 || round.Candidates[0].Outcome != "rejected_l1" || !strings.Contains(round.Candidates[0].Reason, "过滤规则组配置错误") {
			t.Fatalf("候选必须以 rejected_l1 拦截并记录配置错误原因，实际=%+v", round.Candidates)
		}
		if len(round.Candidates[0].Traces) == 0 || round.Candidates[0].Traces[len(round.Candidates[0].Traces)-1].RuleID != "profile_config_error" {
			t.Fatalf("Trace 必须包含 profile_config_error，实际=%+v", round.Candidates[0].Traces)
		}
	})

	t.Run("disabled_single_filter_group_fails_closed", func(t *testing.T) {
		fEng := filter.NewEngine([]domain.StructuredFilterProfile{
			{
				Name:    "已被禁用的规则组",
				Enabled: false,
				L2Tiers: []domain.L2QualityTier{{Name: "T1", Resolutions: []string{"1080p"}}},
			},
		})
		disp := &fix2kCaptureDispatcher{}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       subRepo,
			Recognizer: rec,
			Filter:     fEng,
			Dispatcher: disp,
			StrmStore:  database,
		})
		subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
			Name:             "Lunar Echo",
			Year:             "2026",
			Type:             domain.MediaTypeTV,
			TMDBID:           810002,
			Season:           1,
			TotalEpisode:     12,
			StartEpisode:     1,
			FilterGroups:     []string{"已被禁用的规则组"},
			SkipLibraryCheck: true,
		}, false, false)
		if err != nil {
			t.Fatal(err)
		}

		cands := []indexer.SearchResultItem{
			makeCand("Lunar.Echo.S01E01.1080p.WEB-DL.H265-GRP", "", "2222222222222222222222222222222222222222", "https://mock.example.com/details.php?id=2"),
		}
		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", cands)
		if err != nil {
			t.Fatal(err)
		}
		if round.SelectedCount != 0 || len(disp.calls) != 0 {
			t.Fatalf("规则组被禁用时必须 Fail-Closed 零下单，实际 selected=%d dispatched=%d", round.SelectedCount, len(disp.calls))
		}
		if len(round.Candidates) != 1 || round.Candidates[0].Outcome != "rejected_l1" {
			t.Fatalf("被禁用规则组候选必须为 rejected_l1，实际=%+v", round.Candidates)
		}
	})

	t.Run("global_subscribe_scene_all_disabled_fails_closed", func(t *testing.T) {
		fEng := filter.NewEngine([]domain.StructuredFilterProfile{
			{
				Name:    "全局订阅组A",
				Enabled: false,
				L2Tiers: []domain.L2QualityTier{{Name: "T1", Resolutions: []string{"2160p"}}},
			},
		})
		fEng.SetSceneRuleGroups("subscribe", []string{"全局订阅组A"})
		disp := &fix2kCaptureDispatcher{}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       subRepo,
			Recognizer: rec,
			Filter:     fEng,
			Dispatcher: disp,
			StrmStore:  database,
		})
		subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
			Name:             "Starlight Path",
			Year:             "2026",
			Type:             domain.MediaTypeTV,
			TMDBID:           810003,
			Season:           1,
			TotalEpisode:     12,
			StartEpisode:     1,
			SkipLibraryCheck: true,
		}, false, false)
		if err != nil {
			t.Fatal(err)
		}

		cands := []indexer.SearchResultItem{
			makeCand("Starlight.Path.S01E01.2160p.WEB-DL.H265-GRP", "", "3333333333333333333333333333333333333333", "https://mock.example.com/details.php?id=3"),
		}
		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", cands)
		if err != nil {
			t.Fatal(err)
		}
		if round.SelectedCount != 0 || len(disp.calls) != 0 {
			t.Fatalf("全局订阅场景规则组全禁用时必须 Fail-Closed 零下单，实际 selected=%d dispatched=%d", round.SelectedCount, len(disp.calls))
		}
		if len(round.Candidates) != 1 || round.Candidates[0].Outcome != "rejected_l1" {
			t.Fatalf("候选必须为 rejected_l1，实际=%+v", round.Candidates)
		}
	})

	t.Run("unconfigured_empty_filter_groups_still_passes_normally", func(t *testing.T) {
		// 未配置任何规则组时（走默认空规则放行），绝不误伤正常订阅
		emptyEng := filter.NewEngine(nil)
		disp := &fix2kCaptureDispatcher{}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       subRepo,
			Recognizer: rec,
			Filter:     emptyEng,
			Dispatcher: disp,
			StrmStore:  database,
		})
		subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
			Name:             "Comet Harbor",
			Year:             "2026",
			Type:             domain.MediaTypeTV,
			TMDBID:           810004,
			Season:           1,
			TotalEpisode:     12,
			StartEpisode:     1,
			SkipLibraryCheck: true,
		}, false, false)
		if err != nil {
			t.Fatal(err)
		}

		cands := []indexer.SearchResultItem{
			makeCand("Comet.Harbor.S01E01.1080p.WEB-DL.H265-GRP", "", "4444444444444444444444444444444444444444", "https://mock.example.com/details.php?id=4"),
		}
		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", cands)
		if err != nil {
			t.Fatal(err)
		}
		if round.SelectedCount != 1 || len(disp.calls) != 1 {
			t.Fatalf("未配置任何规则组的正常订阅不应被误伤，实际 selected=%d dispatched=%d cands=%+v", round.SelectedCount, len(disp.calls), round.Candidates)
		}
	})
}
