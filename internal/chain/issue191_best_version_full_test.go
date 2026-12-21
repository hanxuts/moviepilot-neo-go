package chain

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type issue191DispatchEntry struct {
	Title string
	Hash  string
	Meta  *SubscribeDispatchMeta
}

type issue191RecordingDispatcher struct {
	mu      sync.Mutex
	entries []issue191DispatchEntry
}

func (d *issue191RecordingDispatcher) DispatchDownload(ctx context.Context, _ *SubscribeRecord, tor domain.TorrentInfo, _ string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var metaCopy *SubscribeDispatchMeta
	if m := SubscribeDispatchMetaFromContext(ctx); m != nil {
		cp := *m
		cp.Episodes = append([]int(nil), m.Episodes...)
		metaCopy = &cp
	}
	h := strings.ToLower(strings.TrimSpace(tor.InfoHash))
	if h == "" {
		h = TorrentFingerprint(tor)
	}
	d.entries = append(d.entries, issue191DispatchEntry{
		Title: tor.Title,
		Hash:  h,
		Meta:  metaCopy,
	})
	return h, nil
}

func (d *issue191RecordingDispatcher) CancelDownload(_ context.Context, _, _ string, _ bool) error {
	return nil
}

func (d *issue191RecordingDispatcher) ListActiveDownloads(_ context.Context) ([]StalledDownloadItem, error) {
	return nil, nil
}

func (d *issue191RecordingDispatcher) Reset() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.entries = nil
}

func (d *issue191RecordingDispatcher) Snapshot() []issue191DispatchEntry {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]issue191DispatchEntry(nil), d.entries...)
}

func issue191CandidateByTitle(round *DecisionRoundSummary, title string) *CandidateDecisionRecord {
	if round == nil {
		return nil
	}
	for i := range round.Candidates {
		if round.Candidates[i].Title == title {
			return &round.Candidates[i]
		}
	}
	return nil
}

func issue191NewTestChain(t *testing.T, disp SubscribeDownloadDispatcher) (*SubscribeChain, *mockSubRepo) {
	t.Helper()
	repo := newMockSubRepo()
	filterEng := filter.NewEngine(buildRichFilterProfiles())
	lexEng := metainfo.NewEngine(metainfo.ParseOptions{})
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Dispatcher: disp,
		Filter:     filterEng,
		Recognizer: lexEng,
	})
	return sc, repo
}

func issue191EpisodePriorityMap(start, end, prio int) map[string]int {
	out := make(map[string]int, end-start+1)
	for ep := start; ep <= end; ep++ {
		out[strconv.Itoa(ep)] = prio
	}
	return out
}

func issue191Cand(title, hash string, sizeGB int64, parsed *domain.ParsedMedia) indexer.SearchResultItem {
	return indexer.SearchResultItem{
		Torrent: domain.TorrentInfo{
			SiteName:   "ExampleTracker",
			SiteDomain: "example.com",
			Title:      title,
			InfoHash:   hash,
			Seeders:    25,
			Size:       sizeGB * 1024 * 1024 * 1024,
		},
		Parsed: parsed,
	}
}

func TestIssue191_BestVersionFullNoOngoingSingleUpgrade(t *testing.T) {
	ctx := context.Background()

	// 1080p WEB-DL 在 default 规则组位于 Tier 3（4 档，EncodedPriority = (4-1-3)*1000 + 0 = 0；
	// 实际写入一个大于 0 的 1080p WEB-DL + 中字分数作为已入库基线，如 15，而 2160p REMUX 位于 Tier 0 = 3000+）
	const lowBaselinePriority = 15

	t.Run("Scene1_OngoingBlocksCompletedSingleUpgradeAllowsMissing", func(t *testing.T) {
		disp := &issue191RecordingDispatcher{}
		sc, repo := issue191NewTestChain(t, disp)

		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:              "示例连载剧",
			Year:              "2026",
			Type:              domain.MediaTypeTV,
			TMDBID:            991910,
			Season:            1,
			TotalEpisode:      24,
			StartEpisode:      1,
			BestVersion:       true,
			BestVersionFull:   true,
			FilterGroups:      []string{"default"},
			CompletedEpisodes: issue190Range(1, 10),
			MissingEpisodes:   map[string][]int{"1": issue190Range(11, 24)},
			EpisodePriority:   issue191EpisodePriorityMap(1, 10, lowBaselinePriority),
			LackEpisode:       14,
			State:             SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("create subscribe failed: %v", err)
		}

		// 同时给已入库的 E05 放一个低分在途租约，验证 6a 在途锁分支同样严禁单集洗版抢占
		now := time.Now()
		sc.putLease(InFlightEpisodeLease{
			Key:             EpisodeLeaseKey{SubscribeID: subID, Season: 1, Episode: 5},
			TMDBID:          991910,
			DownloadHash:    "old_lease_e05",
			TorrentTitle:    "Example.Show.S01E05.1080p.WEB-DL",
			EncodedPriority: lowBaselinePriority,
			CreatedAt:       now,
			ExpiresAt:       now.Add(DefaultLeaseTTL),
		})

		const (
			singleExistingTitle = "Example.Show.S01E05.2160p.REMUX"
			singleExistingNoL   = "Example.Show.S01E03.2160p.REMUX"
			singleMissingTitle  = "Example.Show.S01E11.1080p.WEB-DL"
		)
		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", []indexer.SearchResultItem{
			issue191Cand(singleExistingTitle, "hash_s01e05_remux", 12, &domain.ParsedMedia{
				Title: "Example Show", Type: domain.MediaTypeTV, BeginSeason: ptrInt(1), BeginEpisode: ptrInt(5),
				ResourcePix: "2160p", ResourceType: "REMUX",
			}),
			issue191Cand(singleExistingNoL, "hash_s01e03_remux", 12, &domain.ParsedMedia{
				Title: "Example Show", Type: domain.MediaTypeTV, BeginSeason: ptrInt(1), BeginEpisode: ptrInt(3),
				ResourcePix: "2160p", ResourceType: "REMUX",
			}),
			issue191Cand(singleMissingTitle, "hash_s01e11_webdl", 2, &domain.ParsedMedia{
				Title: "Example Show", Type: domain.MediaTypeTV, BeginSeason: ptrInt(1), BeginEpisode: ptrInt(11),
				ResourcePix: "1080p", ResourceType: "WEB-DL",
			}),
		})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
		}

		if round.SelectedCount != 1 || round.CoveredExisting != 2 {
			t.Fatalf("连载期应仅放行缺集 E11 并拒收已入库 E03/E05 单集洗版，实际 Selected=%d CoveredExisting=%d round=%+v",
				round.SelectedCount, round.CoveredExisting, round)
		}

		for _, blockedTitle := range []string{singleExistingTitle, singleExistingNoL} {
			rec := issue191CandidateByTitle(round, blockedTitle)
			if rec == nil || rec.Outcome != "rejected_existing" {
				t.Fatalf("已入库单集 %s 应被 rejected_existing 明确拒收，实际 %+v", blockedTitle, rec)
			}
		}
		okRec := issue191CandidateByTitle(round, singleMissingTitle)
		if okRec == nil || okRec.Outcome != "selected" {
			t.Fatalf("缺集单集 %s 应正常选中追更，实际 %+v", singleMissingTitle, okRec)
		}

		dispatched := disp.Snapshot()
		if len(dispatched) != 1 || dispatched[0].Title != singleMissingTitle {
			t.Fatalf("应仅向下载器推送缺集 %s，实际 %+v", singleMissingTitle, dispatched)
		}
		if dispatched[0].Meta == nil || dispatched[0].Meta.BestVersion {
			t.Fatalf("连载期纯补缺单集下传 BestVersion 应为 false，实际 %+v", dispatched[0].Meta)
		}
	})

	t.Run("Scene2_OngoingPartialMultiEpisodePackAllCompletedVsHasMissing", func(t *testing.T) {
		disp := &issue191RecordingDispatcher{}
		sc, repo := issue191NewTestChain(t, disp)

		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:              "示例连载剧",
			Year:              "2026",
			Type:              domain.MediaTypeTV,
			TMDBID:            991911,
			Season:            1,
			TotalEpisode:      24,
			StartEpisode:      1,
			BestVersion:       true,
			BestVersionFull:   true,
			FilterGroups:      []string{"default"},
			CompletedEpisodes: issue190Range(1, 10),
			MissingEpisodes:   map[string][]int{"1": issue190Range(11, 24)},
			EpisodePriority:   issue191EpisodePriorityMap(1, 10, lowBaselinePriority),
			LackEpisode:       14,
			State:             SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("create subscribe failed: %v", err)
		}

		const (
			allDoneMultiTitle    = "Example.Show.S01E01-E10.2160p.REMUX"
			hasMissingMultiTitle = "Example.Show.S01E09-E12.2160p.REMUX"
		)
		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", []indexer.SearchResultItem{
			issue191Cand(allDoneMultiTitle, "hash_e01_e10_remux", 120, &domain.ParsedMedia{
				Title: "Example Show", Type: domain.MediaTypeTV,
				BeginSeason: ptrInt(1), BeginEpisode: ptrInt(1), EndEpisode: ptrInt(10),
				ResourcePix: "2160p", ResourceType: "REMUX",
			}),
			issue191Cand(hasMissingMultiTitle, "hash_e09_e12_remux", 48, &domain.ParsedMedia{
				Title: "Example Show", Type: domain.MediaTypeTV,
				BeginSeason: ptrInt(1), BeginEpisode: ptrInt(9), EndEpisode: ptrInt(12),
				ResourcePix: "2160p", ResourceType: "REMUX",
			}),
		})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
		}

		if round.SelectedCount != 1 || round.CoveredExisting != 1 {
			t.Fatalf("应拒收全已入库多集包并放行含缺集多集包，实际 Selected=%d CoveredExisting=%d round=%+v",
				round.SelectedCount, round.CoveredExisting, round)
		}
		if rec := issue191CandidateByTitle(round, allDoneMultiTitle); rec == nil || rec.Outcome != "rejected_existing" {
			t.Fatalf("全已入库非整季包应被 rejected_existing 拒收，实际 %+v", rec)
		}
		if rec := issue191CandidateByTitle(round, hasMissingMultiTitle); rec == nil || rec.Outcome != "selected" {
			t.Fatalf("含缺集 E11-E12 的非整季多集包应作为补缺放行，实际 %+v", rec)
		}

		dispatched := disp.Snapshot()
		if len(dispatched) != 1 || dispatched[0].Title != hasMissingMultiTitle {
			t.Fatalf("应仅推送含缺集多集包，实际 %+v", dispatched)
		}
		if dispatched[0].Meta == nil || dispatched[0].Meta.BestVersion || dispatched[0].Meta.IsSeasonPack {
			t.Fatalf("连载期非整季多集包纯补缺应保持 IsSeasonPack=false 且 BestVersion=false（供下载器侧 partialSkipPlan 排除已入库集），实际 %+v", dispatched[0].Meta)
		}

		// 端到端联动 DownloaderDispatcherAdapter：验证真实 .torrent 下 partialSkipPlan 自动排除已入库 E09-E10，仅选缺集 E11-E12 且租约仅落在 [11, 12]
		eng := metainfo.NewEngine(metainfo.ParseOptions{})
		multiTorrentBytes, multiDLFiles := issue190BuildSeasonTorrent("Example.Show.S01E09-E12.2160p.REMUX", "Example.Show", 1, 9, 12)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/x-bittorrent")
			_, _ = w.Write(multiTorrentBytes)
		}))
		defer srv.Close()

		drv := newIssue190RecordingDriver()
		drv.defaultFiles = multiDLFiles
		mgr := downloader.NewMultiManager(nil)
		mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, drv)
		adapter := NewDownloaderDispatcherAdapter(mgr).WithRecognizer(eng).WithHTTPClient(srv.Client())
		scE2E, repoE2E := issue191NewTestChain(t, adapter)
		subIDE2E, err := repoE2E.CreateSubscribe(ctx, &SubscribeRecord{
			Name:              "示例连载剧",
			Year:              "2026",
			Type:              domain.MediaTypeTV,
			TMDBID:            991912,
			Season:            1,
			TotalEpisode:      24,
			StartEpisode:      1,
			BestVersion:       true,
			BestVersionFull:   true,
			FilterGroups:      []string{"default"},
			CompletedEpisodes: issue190Range(1, 10),
			MissingEpisodes:   map[string][]int{"1": issue190Range(11, 24)},
			EpisodePriority:   issue191EpisodePriorityMap(1, 10, lowBaselinePriority),
			LackEpisode:       14,
			State:             SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("create e2e subscribe failed: %v", err)
		}
		rE2E, err := scE2E.ExecuteSubscribeSearch(ctx, subIDE2E, "rss", []indexer.SearchResultItem{
			{
				Torrent: domain.TorrentInfo{
					SiteName:   "ExampleTracker",
					SiteDomain: "example.com",
					Title:      hasMissingMultiTitle,
					Enclosure:  srv.URL + "/e09-e12.torrent",
					Seeders:    25,
					Size:       48 * 1024 * 1024 * 1024,
				},
				Parsed: &domain.ParsedMedia{
					Title: "Example Show", Type: domain.MediaTypeTV,
					BeginSeason: ptrInt(1), BeginEpisode: ptrInt(9), EndEpisode: ptrInt(12),
					ResourcePix: "2160p", ResourceType: "REMUX",
				},
			},
		})
		if err != nil {
			t.Fatalf("e2e ExecuteSubscribeSearch failed: %v", err)
		}
		if rE2E.SelectedCount != 1 {
			t.Fatalf("e2e 应放行含缺集多集包，实际 %+v", rE2E)
		}
		if len(drv.addOpts) != 1 || !drv.addOpts[0].Paused {
			t.Fatalf("partialSkipPlan 应以暂停态添加并先排除已入库 E09-E10，实际 addOpts=%+v", drv.addOpts)
		}
		var gotWanted, gotUnwanted []int
		for _, calls := range drv.wantedByHash {
			if len(calls) > 0 {
				gotWanted = calls[0].wanted
				gotUnwanted = calls[0].unwanted
			}
		}
		if !reflect.DeepEqual(gotUnwanted, []int{0, 1}) || !reflect.DeepEqual(gotWanted, []int{2, 3}) {
			t.Fatalf("partialSkipPlan 应排除已入库 [0,1](E09-E10) 仅选缺集 [2,3](E11-E12)，实际 wanted=%v unwanted=%v", gotWanted, gotUnwanted)
		}
		if leaseEps := issue190LeaseEpisodes(scE2E.ActiveLeasesSnapshot()); !reflect.DeepEqual(leaseEps, []int{11, 12}) {
			t.Fatalf("连载期多集包纯补缺租约应仅落在缺集 [11,12]，实际 %v", leaseEps)
		}
	})

	t.Run("Scene3_CompletedAcceptsHighScoreFullPackRejectsLowPackAndSingle", func(t *testing.T) {
		disp := &issue191RecordingDispatcher{}
		sc, repo := issue191NewTestChain(t, disp)

		// 全部 24 集已入库（1080p BluRay 对应 Tier 2 = 1000）
		const tier2Baseline = 1000
		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:               "示例完结剧",
			Year:               "2026",
			Type:               domain.MediaTypeTV,
			TMDBID:             991913,
			Season:             1,
			TotalEpisode:       24,
			StartEpisode:       1,
			BestVersion:        true,
			BestVersionFull:    true,
			HoldForBestVersion: true,
			FilterGroups:       []string{"default"},
			CompletedEpisodes:  issue190Range(1, 24),
			MissingEpisodes:    map[string][]int{},
			EpisodePriority:    issue191EpisodePriorityMap(1, 24, tier2Baseline),
			LackEpisode:        0,
			State:              SubscribeStateHold,
		})
		if err != nil {
			t.Fatalf("create subscribe failed: %v", err)
		}

		// 3a. 完结态出现高分单集 & 低分整季包 -> 分别被 rejected_existing / rejected_delta 拦截
		const (
			highSingleTitle = "Example.Completed.S01E05.2160p.REMUX"
			lowPackTitle    = "Example.Completed.S01.Complete.1080p.WEB-DL"
			highPackTitle   = "Example.Completed.S01.Complete.2160p.REMUX"
		)
		rReject, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", []indexer.SearchResultItem{
			issue191Cand(highSingleTitle, "hash_done_single_remux", 12, &domain.ParsedMedia{
				Title: "Example Completed", Type: domain.MediaTypeTV, BeginSeason: ptrInt(1), BeginEpisode: ptrInt(5),
				ResourcePix: "2160p", ResourceType: "REMUX",
			}),
			issue191Cand(lowPackTitle, "hash_done_pack_webdl", 48, &domain.ParsedMedia{
				Title: "Example Completed", Type: domain.MediaTypeTV, BeginSeason: ptrInt(1),
				ResourcePix: "1080p", ResourceType: "WEB-DL",
			}),
		})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch reject round failed: %v", err)
		}
		if rReject.SelectedCount != 0 || rReject.CoveredExisting != 1 || rReject.DeltaInsufficient != 1 {
			t.Fatalf("完结态高分单集应 rejected_existing、低分整季包应 rejected_delta，实际 %+v", rReject)
		}
		if rec := issue191CandidateByTitle(rReject, highSingleTitle); rec == nil || rec.Outcome != "rejected_existing" {
			t.Fatalf("完结态高分单集应被 rejected_existing 拒收，实际 %+v", rec)
		}
		if rec := issue191CandidateByTitle(rReject, lowPackTitle); rec == nil || rec.Outcome != "rejected_delta" {
			t.Fatalf("完结态低分整季包应被 rejected_delta 拦截，实际 %+v", rec)
		}
		if len(disp.Snapshot()) != 0 {
			t.Fatalf("拒收轮次不应推送任何下载，实际 %+v", disp.Snapshot())
		}

		// 3b. 完结态出现高分 2160p REMUX 整季包 -> 正常命中洗版推送且保持完整下载（BestVersion=true, IsSeasonPack=true）
		rPack, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", []indexer.SearchResultItem{
			issue191Cand(highPackTitle, "hash_done_pack_remux", 260, &domain.ParsedMedia{
				Title: "Example Completed", Type: domain.MediaTypeTV, BeginSeason: ptrInt(1),
				ResourcePix: "2160p", ResourceType: "REMUX",
			}),
		})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch high pack round failed: %v", err)
		}
		if rPack.SelectedCount != 1 || !rPack.SeasonPackUsed {
			t.Fatalf("完结态高分整季包应放行统一洗版，实际 %+v", rPack)
		}
		dispatched := disp.Snapshot()
		if len(dispatched) != 1 || dispatched[0].Title != highPackTitle {
			t.Fatalf("应推送高分整季包 %s，实际 %+v", highPackTitle, dispatched)
		}
		if dispatched[0].Meta == nil || !dispatched[0].Meta.BestVersion || !dispatched[0].Meta.IsSeasonPack {
			t.Fatalf("完结态整季包洗版应保持 BestVersion=true 与 IsSeasonPack=true（确保整季完整下载），实际 %+v", dispatched[0].Meta)
		}
	})

	t.Run("Scene4_BestVersionFullDisabledKeepsOngoingSingleUpgrade", func(t *testing.T) {
		disp := &issue191RecordingDispatcher{}
		sc, repo := issue191NewTestChain(t, disp)

		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:              "示例按集洗版剧",
			Year:              "2026",
			Type:              domain.MediaTypeTV,
			TMDBID:            991914,
			Season:            1,
			TotalEpisode:      24,
			StartEpisode:      1,
			BestVersion:       true,
			BestVersionFull:   false,
			FilterGroups:      []string{"default"},
			CompletedEpisodes: issue190Range(1, 10),
			MissingEpisodes:   map[string][]int{"1": issue190Range(11, 24)},
			EpisodePriority:   issue191EpisodePriorityMap(1, 10, lowBaselinePriority),
			LackEpisode:       14,
			State:             SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("create subscribe failed: %v", err)
		}

		const highSingleTitle = "Example.EpisodeWash.S01E05.2160p.REMUX"
		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", []indexer.SearchResultItem{
			issue191Cand(highSingleTitle, "hash_epwash_e05", 12, &domain.ParsedMedia{
				Title: "Example EpisodeWash", Type: domain.MediaTypeTV, BeginSeason: ptrInt(1), BeginEpisode: ptrInt(5),
				ResourcePix: "2160p", ResourceType: "REMUX",
			}),
		})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
		}
		if round.SelectedCount != 1 {
			t.Fatalf("未开 BestVersionFull 时连载期高分单集应正常洗版，实际 %+v", round)
		}
		dispatched := disp.Snapshot()
		if len(dispatched) != 1 || dispatched[0].Title != highSingleTitle || dispatched[0].Meta == nil || !dispatched[0].Meta.BestVersion {
			t.Fatalf("按集洗版应正常推送单集洗版且 BestVersion=true，实际 %+v", dispatched)
		}
	})

	t.Run("Scene5_DerivativeVariantUnaffectedByBestVersionFull", func(t *testing.T) {
		disp := &issue191RecordingDispatcher{}
		sc, repo := issue191NewTestChain(t, disp)

		subID, err := repo.CreateSubscribe(ctx, &SubscribeRecord{
			Name:                "示例衍生分轨综艺",
			Year:                "2026",
			Type:                domain.MediaTypeTV,
			TMDBID:              991915,
			Season:              1,
			TotalEpisode:        12,
			StartEpisode:        1,
			BestVersion:         true,
			BestVersionFull:     true,
			IncludeVariants:     true,
			IncludeVariantTypes: []string{"Plus"},
			FilterGroups:        []string{"default"},
			CompletedEpisodes:   issue190Range(1, 6),
			MissingEpisodes:     map[string][]int{"1": issue190Range(7, 12)},
			EpisodePriority:     issue191EpisodePriorityMap(1, 6, lowBaselinePriority),
			LackEpisode:         6,
			State:               SubscribeStateRunning,
		})
		if err != nil {
			t.Fatalf("create subscribe failed: %v", err)
		}

		const variantTitle = "Example.Show.S01E05.Plus.1080p.WEB-DL"
		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "rss", []indexer.SearchResultItem{
			issue191Cand(variantTitle, "hash_variant_plus_e05", 2, &domain.ParsedMedia{
				Title: "Example Show", Type: domain.MediaTypeTV, BeginSeason: ptrInt(1), BeginEpisode: ptrInt(5),
				ContentVariant: domain.VariantPlus,
				ResourcePix:    "1080p", ResourceType: "WEB-DL",
			}),
		})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch failed: %v", err)
		}
		if round.SelectedCount != 1 {
			t.Fatalf("衍生变体应独立分轨不受正片 BestVersionFull 误拦，实际 %+v", round)
		}
	})
}
