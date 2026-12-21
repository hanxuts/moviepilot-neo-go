package chain

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

func TestA01_MultiGroupChainedTopTierNotPrematurelyArchivedAndLeaseTierCountProtected(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{SQLitePath: filepath.Join(t.TempDir(), "a01.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	// 两个各含 2 档的规则组串联 => combinedTierCount = 2 * 2 = 4。
	// 若已入库资源命中 (groupA: tier0, groupB: tier1) => combinedTierIdx = 1, encoded = (4-1)*2000 + 550 = 6550。
	// 旧代码错用单组 tierCount=2 解码 6550，将 tierIdx=-1 截断为 0，错误判定为已达最高档并提前永久归档！
	profA := domain.StructuredFilterProfile{
		Name:    "grp-res",
		Enabled: true,
		L2Tiers: []domain.L2QualityTier{
			{Name: "2160p", Resolutions: []string{"2160p"}},
			{Name: "1080p", Resolutions: []string{"1080p"}},
		},
		L3Weights: []domain.L3WeightRule{
			{ID: "w_cn", Label: "中字", Feature: "chinese_sub", Weight: 50},
		},
		UpgradeMinDelta: 10,
	}
	profB := domain.StructuredFilterProfile{
		Name:    "grp-src",
		Enabled: true,
		L2Tiers: []domain.L2QualityTier{
			{Name: "REMUX", Sources: []string{"REMUX"}},
			{Name: "WEB-DL", Sources: []string{"WEB-DL"}},
		},
		L3Weights: []domain.L3WeightRule{
			{ID: "w_atmos", Label: "Atmos", Feature: "atmos", Weight: 40},
		},
		UpgradeMinDelta: 10,
	}
	eng := filter.NewEngine([]domain.StructuredFilterProfile{profA, profB})

	sub := &SubscribeRecord{
		ID:                101,
		Name:              "Chained Show",
		Year:              "2025",
		Type:              domain.MediaTypeTV,
		TMDBID:            60101,
		Season:            1,
		TotalEpisode:      1,
		LackEpisode:       0,
		BestVersion:       true,
		FilterGroups:      []string{"grp-res", "grp-src"},
		CompletedEpisodes: []int{1},
		EpisodePriority:   map[string]int{"1": domain.EncodePriority(4, 1, 50)}, // 2160p + WEB-DL，仅次高档
		CurrentPriority:   domain.EncodePriority(4, 1, 50),
		State:             SubscribeStateRunning,
	}

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:   NewDBSubscribeRepository(database),
		Filter: eng,
	})

	if sc.isTopTierReachedForScope(ctx, sub, "", "grp-res", sub.CompletedEpisodes, 10) {
		t.Fatalf("多规则组串联(4档)中仅命中次高档(tierIdx=1, encoded=%d)时，绝不应误判为已达最高档而提前永久归档", sub.CurrentPriority)
	}

	// 仅当命中真正顶档(tierIdx=0, 4档)且 L3 剩余可涨分低于 upgradeDelta(10) 时才允许封顶
	subTopLowL3 := *sub
	subTopLowL3.EpisodePriority = map[string]int{"1": domain.EncodePriority(4, 0, 50)} // 差 40 分 < maxL3=90
	subTopLowL3.CurrentPriority = subTopLowL3.EpisodePriority["1"]
	if sc.isTopTierReachedForScope(ctx, &subTopLowL3, "", "grp-res", subTopLowL3.CompletedEpisodes, 10) {
		t.Fatalf("多规则组串联正向 L3 总上限为 50+40=90，当前仅 50 分（仍有 40 分提升空间）不应提前封顶")
	}

	subTopFull := *sub
	subTopFull.EpisodePriority = map[string]int{"1": domain.EncodePriority(4, 0, 85)} // 剩余 5 < 10
	subTopFull.CurrentPriority = subTopFull.EpisodePriority["1"]
	if !sc.isTopTierReachedForScope(ctx, &subTopFull, "", "grp-res", subTopFull.CompletedEpisodes, 10) {
		t.Fatalf("命中串联最高档(tierIdx=0)且剩余正向 L3 权重(90-85=5 < 10)时应准确判定封顶")
	}

	// 场景 2：在途租约记录的是旧 2 档规则最高档(TierCount=2, tierIdx=0, encoded=4550)，
	// 随后串联变成 4 档规则，新候选仅为次高档(TierCount=4, tierIdx=1, encoded=6590)。
	// 新候选绝不应错误抢占取消原本的最高档在途租约！
	disp := &a03OrderDispatcher{returnHash: "dddddddddddddddddddddddddddddddddddddddd"}
	repo := NewDBSubscribeRepository(database)
	subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:            "Lease Guard Show",
		Year:            "2025",
		Type:            domain.MediaTypeTV,
		TMDBID:          60102,
		Season:          1,
		TotalEpisode:    1,
		LackEpisode:     1,
		BestVersion:     true,
		FilterGroups:    []string{"grp-res", "grp-src"},
		Downloader:      "qb-main",
		MissingEpisodes: map[string][]int{"1": {1}},
		State:           SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	sc2 := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Filter:     eng,
		Dispatcher: disp,
		NowFunc:    func() time.Time { return now },
	})
	sc2.putLease(InFlightEpisodeLease{
		Key:             EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 1, VersionID: "default"},
		TMDBID:          60102,
		DownloadHash:    "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
		Downloader:      "qb-main",
		TorrentTitle:    "Lease.Guard.Show.S01E01.2160p.REMUX-OLDTOP",
		EncodedPriority: domain.EncodePriority(2, 0, 50), // 旧 2 档最高档
		TierCount:       2,
		CreatedAt:       now,
		ExpiresAt:       now.Add(DefaultLeaseTTL),
	})
	s1, e1 := 1, 1
	round, err := sc2.ExecuteSubscribeSearch(ctx, subID, "rss", []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				Title:       "Lease.Guard.Show.S01E01.2160p.WEB-DL.DDP5.1.Atmos-NEW",
				Description: "中字",
				Enclosure:   "magnet:?xt=urn:btih:ffffffffffffffffffffffffffffffffffffffff",
				Seeders:     80,
				Size:        6 << 30,
			},
			Parsed: &domain.ParsedMedia{
				Title:        "Lease Guard Show",
				Year:         "2025",
				Type:         domain.MediaTypeTV,
				BeginSeason:  &s1,
				BeginEpisode: &e1,
				EpisodeList:  []int{1},
				ResourcePix:  "2160p",
				ResourceType: "WEB-DL",
			},
		},
	})
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
	}
	if round.SelectedCount != 0 {
		t.Fatalf("规则组扩为 4 档后，次高档(tierIdx=1) 绝不应反向抢占旧 2 档最高档在途租约，Selected=%d events=%v", round.SelectedCount, disp.snapshotEvents())
	}
}
