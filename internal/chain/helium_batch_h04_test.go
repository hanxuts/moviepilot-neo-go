package chain

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type h04SceneRecordFilter struct {
	mu       sync.Mutex
	scenes   map[string][]string // key: profileName or ordered joined -> scenes seen
	score    int
	tierCnt  int
	rejectOn map[string]bool // scene -> reject
}

func (f *h04SceneRecordFilter) Evaluate(_ context.Context, profileName string, _ *domain.ParsedMedia, _ *domain.TorrentInfo) (*domain.FilterDecision, error) {
	return &domain.FilterDecision{
		Passed:          true,
		TierIndex:       0,
		TierCount:       maxInt(f.tierCnt, 1),
		L3Score:         f.score,
		EncodedPriority: maxInt(f.score, 2000),
		TierName:        profileName,
	}, nil
}

func (f *h04SceneRecordFilter) EvaluateForMedia(
	_ context.Context,
	profileName string,
	mediaCtx domain.FilterMediaContext,
	_ *domain.ParsedMedia,
	_ *domain.TorrentInfo,
) (*domain.FilterDecision, error) {
	key := strings.TrimSpace(profileName)
	if key == "" && len(mediaCtx.OrderedRuleNames) > 0 {
		key = strings.Join(mediaCtx.OrderedRuleNames, ",")
	}
	f.mu.Lock()
	if f.scenes == nil {
		f.scenes = make(map[string][]string)
	}
	f.scenes[key] = append(f.scenes[key], mediaCtx.Scene)
	reject := f.rejectOn[mediaCtx.Scene]
	f.mu.Unlock()
	if reject {
		return &domain.FilterDecision{Passed: false, RejectReason: "rejected in scene " + mediaCtx.Scene}, nil
	}
	score := f.score
	if score <= 0 {
		score = 3000
	}
	return &domain.FilterDecision{
		Passed:          true,
		TierIndex:       0,
		TierCount:       maxInt(f.tierCnt, 1),
		L3Score:         score,
		EncodedPriority: score,
		TierName:        key,
	}, nil
}

type h04MediaInfoStub struct {
	domain.StrmMetaStore
	mu    sync.Mutex
	calls []string
	byRel map[string]*domain.StrmMediaInfo
}

func (s *h04MediaInfoStub) GetStrmMediaInfoByRelPath(_ context.Context, relPath string) (*domain.StrmMediaInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, relPath)
	if mi, ok := s.byRel[relPath]; ok {
		return mi, nil
	}
	return nil, nil
}

type h04RecordDispatcher struct {
	mu      sync.Mutex
	calls   []h04DispatchCall
	handler func(ctx context.Context, sub *SubscribeRecord, tor domain.TorrentInfo, versionID string) (string, error)
}

type h04DispatchCall struct {
	Downloader string
	SavePath   string
	VersionID  string
	InfoHash   string
	Title      string
}

func (d *h04RecordDispatcher) DispatchDownload(ctx context.Context, sub *SubscribeRecord, tor domain.TorrentInfo, versionID string) (string, error) {
	d.mu.Lock()
	call := h04DispatchCall{
		VersionID: versionID,
		InfoHash:  tor.InfoHash,
		Title:     tor.Title,
	}
	if sub != nil {
		call.Downloader = sub.Downloader
		call.SavePath = sub.SavePath
	}
	d.calls = append(d.calls, call)
	h := d.handler
	d.mu.Unlock()
	if h != nil {
		return h(ctx, sub, tor, versionID)
	}
	return tor.InfoHash, nil
}

func (d *h04RecordDispatcher) CancelDownload(_ context.Context, _, _ string, _ bool) error {
	return nil
}

func (d *h04RecordDispatcher) ListActiveDownloads(_ context.Context) ([]StalledDownloadItem, error) {
	return nil, nil
}

// TestHeliumH04_LOOP1_04_BestVersionSceneIsolatedPerVersion 验证多版本订阅中某子版本触发父 State=='H' 时，
// 未开启洗版/待机的其他子版本绝不被连带拖入 best_version 场景或触发洗版下载与洗版基线重算。
func TestHeliumH04_LOOP1_04_BestVersionSceneIsolatedPerVersion(t *testing.T) {
	ctx := context.Background()
	sub := &SubscribeRecord{
		ID:                 101,
		Name:               "Demo Series",
		Year:               "2026",
		Type:               domain.MediaTypeTV,
		TMDBID:             401001,
		Season:             1,
		TotalEpisode:       2,
		State:              SubscribeStateHold,
		BestVersion:        false,
		HoldForBestVersion: false,
		VersionMode:        "all",
		VersionRules: []VersionRule{
			{VersionID: "v-hold", Name: "4K Hold", FilterGroups: []string{"prof-hold"}, HoldForBest: true, BestVersion: false},
			{VersionID: "v-plain", Name: "1080P Plain", FilterGroups: []string{"prof-plain"}, HoldForBest: false, BestVersion: false},
		},
		CompletedEpisodes: []int{1, 2},
		LackEpisode:       0,
		VersionProgress: map[string]VersionProgress{
			"v-hold": {
				CompletedEpisodes: []int{1, 2},
				Completed:         true,
				State:             SubscribeStateHold,
				CurrentPriority:   1000,
				EpisodePriority:   map[string]int{"1": 1000, "2": 1000},
			},
			"v-plain": {
				CompletedEpisodes: []int{1, 2},
				Completed:         true,
				State:             "C",
				CurrentPriority:   1000,
				EpisodePriority:   map[string]int{"1": 1000, "2": 1000},
			},
		},
	}

	// 1. 直接核验 shouldUseBestVersionScene 与 resolveEffectiveScopeForVersion 隔离口径
	if shouldUseBestVersionScene(sub, "v-plain", false, false) {
		t.Fatal("v-plain 未开启洗版/待机，父订阅处于 State='H' 时不应返回 true")
	}
	if !shouldUseBestVersionScene(sub, "v-hold", false, true) {
		t.Fatal("v-hold 开启了 HoldForBest，处于 State='H' 时应返回 true")
	}
	if _, plainBest := resolveEffectiveScopeForVersion(sub, "v-plain"); plainBest {
		t.Fatal("resolveEffectiveScopeForVersion 对 v-plain 不应启用 best_version 场景")
	}
	if _, holdBest := resolveEffectiveScopeForVersion(sub, "v-hold"); !holdBest {
		t.Fatal("resolveEffectiveScopeForVersion 对 v-hold 应启用 best_version 场景")
	}
	// 单版本兼容：无 VersionRules 且 State=='H' 仍走洗版待机场景
	singleHoldSub := &SubscribeRecord{ID: 102, State: SubscribeStateHold}
	if !shouldUseBestVersionScene(singleHoldSub, "", false, false) {
		t.Fatal("单版本 State=='H' 订阅应保持 best_version 场景")
	}

	// 2. 端到端 ExecuteSubscribeSearch：仅 v-hold 走 best_version 并触发升级，v-plain 严格走 subscribe 且不下载
	repo := newMockSubRepo()
	repo.subs[sub.ID] = cloneSubForTest(sub)
	flt := &h04SceneRecordFilter{score: 3000, tierCnt: 1}
	disp := &h04RecordDispatcher{}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
		Filter:     flt,
		Dispatcher: disp,
	})

	cands := []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				SiteName:   "MockSite",
				SiteDomain: "tracker.example.test",
				Title:      "Demo.Series.S01E01.2026.2160p.WEB-DL.H265-DEMO",
				InfoHash:   "aaaa000000000000000000000000000000000001",
				Size:       4 << 30,
				Seeders:    50,
			},
		},
	}
	round, err := sc.ExecuteSubscribeSearch(ctx, sub.ID, "manual", cands)
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
	}
	if len(disp.calls) != 1 || disp.calls[0].VersionID != "v-hold" {
		t.Fatalf("仅 v-hold 应触发洗版下载，v-plain 绝不应被连带下载，实际 calls=%+v selected=%d", disp.calls, round.SelectedCount)
	}
	for _, s := range flt.scenes["prof-plain"] {
		if s != "subscribe" {
			t.Fatalf("v-plain 过滤场景必须为 subscribe，实际收到 %v", flt.scenes["prof-plain"])
		}
	}
	if len(flt.scenes["prof-hold"]) == 0 || flt.scenes["prof-hold"][0] != "best_version" {
		t.Fatalf("v-hold 过滤场景必须为 best_version，实际收到 %v", flt.scenes["prof-hold"])
	}

	// 3. 同源边界：applyMultiVersionIngestLocked 在 sub.State=='H' 时入库 v-plain 不应因父 State=='H' 触发基线重算
	miStub := &h04MediaInfoStub{
		byRel: map[string]*domain.StrmMediaInfo{
			"tv/Demo Series/Season 01/S01E02.mkv": {ProbeStatus: "ready", VideoRange: "SDR", FileSize: 2 << 30},
		},
	}
	subIngest := cloneSubForTest(sub)
	subIngest.ID = 103
	repo.subs[subIngest.ID] = subIngest
	scIngest := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
		Filter:     flt,
		StrmStore:  miStub,
	})
	if err := scIngest.HandleIngestEvent(ctx, TransferCompleteEventPayload{
		SubscribeID:  subIngest.ID,
		Season:       1,
		Episodes:     []int{2},
		VersionID:    "v-plain",
		MediaRelPath: "tv/Demo Series/Season 01/S01E02.mkv",
	}); err != nil {
		t.Fatalf("HandleIngestEvent(v-plain) 失败: %v", err)
	}
	if len(miStub.calls) != 0 {
		t.Fatalf("v-plain 非洗版首次写入新路径时不应因父 State=='H' 触发 MediaInfo 基线评估，实际 calls=%v", miStub.calls)
	}
}

// TestHeliumH04_LOOP6_01_VersionModeAnyCompleteDoesNotDuplicateDownload 验证 VersionMode=="any" 下
// 主订阅已集齐（TV 或 Movie）时，未下载子版本绝不被误判为缺失而触发重复下载。
func TestHeliumH04_LOOP6_01_VersionModeAnyCompleteDoesNotDuplicateDownload(t *testing.T) {
	ctx := context.Background()
	rec := metainfo.NewEngine(metainfo.ParseOptions{})

	t.Run("TV_any_complete_no_duplicate", func(t *testing.T) {
		repo := newMockSubRepo()
		disp := &h04RecordDispatcher{}
		sub := &SubscribeRecord{
			ID:                201,
			Name:              "Any Mode Show",
			Year:              "2026",
			Type:              domain.MediaTypeTV,
			TMDBID:            402001,
			Season:            1,
			TotalEpisode:      4,
			State:             SubscribeStateHold,
			VersionMode:       "any",
			CompletedEpisodes: []int{1, 2, 3, 4},
			LackEpisode:       0,
			VersionRules: []VersionRule{
				{VersionID: "vA", Name: "Version A", HoldForBest: true, BestVersion: false},
				{VersionID: "vB", Name: "Version B", HoldForBest: false, BestVersion: false},
			},
			VersionProgress: map[string]VersionProgress{
				"vA": {CompletedEpisodes: []int{1, 2, 3, 4}, Completed: true, State: SubscribeStateHold, CurrentPriority: 4000},
				"vB": {CompletedEpisodes: nil, Completed: false, State: SubscribeStateRunning},
			},
		}
		repo.subs[sub.ID] = cloneSubForTest(sub)

		targetEps := getEffectiveMissingEpisodes(sub)
		if len(targetEps) != 0 {
			t.Fatalf("any 模式已集齐时 targetEpisodes 应为空，实际=%v", targetEps)
		}
		plans := buildEffectiveVersionPlans(sub, targetEps)
		for _, p := range plans {
			if len(p.MissingSet) != 0 {
				t.Fatalf("any 模式已集齐时版本 %s 的 MissingSet 必须为空，实际=%v", p.VersionID, p.MissingSet)
			}
		}

		// 候选低于 vA 基线（不触发 vA 洗版），同时检验 vB 绝不因误判全集缺失而触发下载
		flt := &h04SceneRecordFilter{score: 2000, tierCnt: 1}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       repo,
			Recognizer: rec,
			Filter:     flt,
			Dispatcher: disp,
		})
		round, err := sc.ExecuteSubscribeSearch(ctx, sub.ID, "manual", []indexer.SearchResultItem{
			{
				Torrent: domain.TorrentInfo{
					SiteName:   "MockSite",
					SiteDomain: "tracker.example.test",
					Title:      "Any.Mode.Show.S01.2026.1080p.WEB-DL.H264-DEMO",
					InfoHash:   "bbbb000000000000000000000000000000000001",
					Size:       8 << 30,
					Seeders:    30,
				},
			},
		})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch(TV any) 失败: %v", err)
		}
		if round.SelectedCount != 0 || len(disp.calls) != 0 {
			t.Fatalf("any 模式 TV 已集齐时不应触发任何重复下载，实际 selected=%d calls=%+v", round.SelectedCount, disp.calls)
		}

		// 部分集齐场景：vA 已有 1..2，缺 3..4 -> vB 仅允许缺 3..4，不得包含 1..2
		partialSub := cloneSubForTest(sub)
		partialSub.State = SubscribeStateRunning
		partialSub.CompletedEpisodes = []int{1, 2}
		partialSub.MissingEpisodes = map[string][]int{"1": {3, 4}}
		partialSub.LackEpisode = 2
		partialSub.VersionProgress["vA"] = VersionProgress{CompletedEpisodes: []int{1, 2}}
		partialSub.VersionProgress["vB"] = VersionProgress{}
		partialPlans := buildEffectiveVersionPlans(partialSub, getEffectiveMissingEpisodes(partialSub))
		for _, p := range partialPlans {
			if p.VersionID == "vB" {
				want := map[int]bool{3: true, 4: true}
				if !reflect.DeepEqual(p.MissingSet, want) {
					t.Fatalf("any 模式部分集齐时 vB MissingSet 期望=%v，实际=%v", want, p.MissingSet)
				}
			}
		}
	})

	t.Run("Movie_any_complete_no_duplicate", func(t *testing.T) {
		repo := newMockSubRepo()
		disp := &h04RecordDispatcher{}
		sub := &SubscribeRecord{
			ID:                202,
			Name:              "Any Mode Movie",
			Year:              "2026",
			Type:              domain.MediaTypeMovie,
			TMDBID:            402002,
			State:             SubscribeStateHold,
			VersionMode:       "any",
			CompletedEpisodes: []int{0},
			LackEpisode:       0,
			VersionRules: []VersionRule{
				{VersionID: "vA", Name: "Version A", HoldForBest: true, BestVersion: false},
				{VersionID: "vB", Name: "Version B", HoldForBest: false, BestVersion: false},
			},
			VersionProgress: map[string]VersionProgress{
				"vA": {CompletedEpisodes: []int{0}, Completed: true, State: SubscribeStateHold, CurrentPriority: 4000},
				"vB": {CompletedEpisodes: nil, Completed: false, State: SubscribeStateRunning},
			},
		}
		repo.subs[sub.ID] = cloneSubForTest(sub)

		plans := buildEffectiveVersionPlans(sub, getEffectiveMissingEpisodes(sub))
		for _, p := range plans {
			if len(p.MissingSet) != 0 {
				t.Fatalf("any 模式电影已完成时版本 %s 的 MissingSet 必须为空，实际=%v", p.VersionID, p.MissingSet)
			}
		}

		flt := &h04SceneRecordFilter{score: 2000, tierCnt: 1}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       repo,
			Recognizer: rec,
			Filter:     flt,
			Dispatcher: disp,
		})
		round, err := sc.ExecuteSubscribeSearch(ctx, sub.ID, "manual", []indexer.SearchResultItem{
			{
				Torrent: domain.TorrentInfo{
					SiteName:   "MockSite",
					SiteDomain: "tracker.example.test",
					Title:      "Any.Mode.Movie.2026.1080p.WEB-DL.H264-DEMO",
					InfoHash:   "bbbb000000000000000000000000000000000002",
					Size:       10 << 30,
					Seeders:    40,
				},
			},
		})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch(Movie any) 失败: %v", err)
		}
		if round.SelectedCount != 0 || len(disp.calls) != 0 {
			t.Fatalf("any 模式电影已完成时不应触发重复双下，实际 selected=%d calls=%+v", round.SelectedCount, disp.calls)
		}

		// 未完成电影在 any 模式下仍应正常标为缺失并可下载
		uncomp := cloneSubForTest(sub)
		uncomp.ID = 203
		uncomp.State = SubscribeStateRunning
		uncomp.CompletedEpisodes = nil
		uncomp.LackEpisode = 1
		uncomp.VersionProgress = map[string]VersionProgress{}
		uncompPlans := buildEffectiveVersionPlans(uncomp, getEffectiveMissingEpisodes(uncomp))
		for _, p := range uncompPlans {
			if !p.MissingSet[0] {
				t.Fatalf("any 模式未完成电影的版本 %s 应标记 MissingSet[0]=true，实际=%v", p.VersionID, p.MissingSet)
			}
		}
	})
}

// TestHeliumH04_LOOP6_03_HandleIngestEventTotalEpisodeGuards 验证 HandleIngestEvent 单/多版本均遵守
// isManualTotalEpisode、MaxAutoExpandEpisodes 跳档护栏与 <= 2000 上限护栏。
func TestHeliumH04_LOOP6_03_HandleIngestEventTotalEpisodeGuards(t *testing.T) {
	ctx := context.Background()

	t.Run("SingleVersion_ManualAndJumpAndMaxLimit", func(t *testing.T) {
		repo := newMockSubRepo()
		sc := NewSubscribeChain(SubscribeChainDeps{Repo: repo})

		// 1) 手动锁定总集数=12：即使入库 ep=13 或 ep=1080，TotalEpisode 绝不被覆写
		subManual := &SubscribeRecord{
			ID:                301,
			Name:              "Manual Locked TV",
			Type:              domain.MediaTypeTV,
			TMDBID:            403001,
			Season:            1,
			TotalEpisode:      12,
			StartEpisode:      1,
			State:             SubscribeStateRunning,
			CompletedEpisodes: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11},
			MissingEpisodes:   map[string][]int{"1": {12}},
			LackEpisode:       1,
			Note:              map[string]any{"manual_total_episode": true},
		}
		repo.subs[subManual.ID] = cloneSubForTest(subManual)

		if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID:  subManual.ID,
			Season:       1,
			Episodes:     []int{13, 1080},
			MediaRelPath: "tv/Manual Locked TV/Season 01/S01E1080.mkv",
		}); err != nil {
			t.Fatalf("HandleIngestEvent 失败: %v", err)
		}
		got, _ := repo.GetSubscribe(ctx, subManual.ID)
		if got.TotalEpisode != 12 {
			t.Fatalf("手动锁定总集数不应被覆写，期望 12，实际=%d", got.TotalEpisode)
		}
		if got.LackEpisode != 1 {
			t.Fatalf("超界集号不应破坏缺集统计，期望 lack=1，实际=%d", got.LackEpisode)
		}
		if containsInt(got.CompletedEpisodes, 13) || containsInt(got.CompletedEpisodes, 1080) {
			t.Fatalf("被拦截的超界集号不应污染 CompletedEpisodes，实际=%v", got.CompletedEpisodes)
		}

		// 2) 非手动锁定：异常大跳档（ep=1080 > 12+50）拦截；上限 2000 拦截；正常加更（12->14）放行并补齐中间缺集 13
		subAuto := &SubscribeRecord{
			ID:                302,
			Name:              "Auto Expand TV",
			Type:              domain.MediaTypeTV,
			TMDBID:            403002,
			Season:            1,
			TotalEpisode:      12,
			StartEpisode:      1,
			State:             SubscribeStateRunning,
			CompletedEpisodes: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11},
			MissingEpisodes:   map[string][]int{"1": {12}},
			LackEpisode:       1,
		}
		repo.subs[subAuto.ID] = cloneSubForTest(subAuto)

		if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID:  subAuto.ID,
			Season:       1,
			Episodes:     []int{1080, 2500},
			MediaRelPath: "tv/Auto Expand TV/Season 01/S01E1080.mkv",
		}); err != nil {
			t.Fatalf("HandleIngestEvent(outlier) 失败: %v", err)
		}
		gotAuto, _ := repo.GetSubscribe(ctx, subAuto.ID)
		if gotAuto.TotalEpisode != 12 {
			t.Fatalf("超跳档/超上限集号不应扩容 TotalEpisode，期望 12，实际=%d", gotAuto.TotalEpisode)
		}

		// 正常加更 ep=14（差 2 <= 50）
		if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID:  subAuto.ID,
			Season:       1,
			Episodes:     []int{14},
			MediaRelPath: "tv/Auto Expand TV/Season 01/S01E14.mkv",
		}); err != nil {
			t.Fatalf("HandleIngestEvent(normal expand) 失败: %v", err)
		}
		gotAuto, _ = repo.GetSubscribe(ctx, subAuto.ID)
		if gotAuto.TotalEpisode != 14 {
			t.Fatalf("合法加更应将 TotalEpisode 扩至 14，实际=%d", gotAuto.TotalEpisode)
		}
		if !containsInt(gotAuto.MissingEpisodes["1"], 13) {
			t.Fatalf("合法加更跳入 14 时应补回中间缺集 13，实际 missing=%v", gotAuto.MissingEpisodes["1"])
		}

		// 绝对上限 2000 边界：1999 -> 入库 [2000, 2001]，仅扩到 2000
		subCap := &SubscribeRecord{
			ID:              303,
			Name:            "Long Running TV",
			Type:            domain.MediaTypeTV,
			TMDBID:          403003,
			Season:          1,
			TotalEpisode:    1999,
			StartEpisode:    1,
			State:           SubscribeStateRunning,
			MissingEpisodes: map[string][]int{"1": {1999}},
			LackEpisode:     1,
		}
		repo.subs[subCap.ID] = cloneSubForTest(subCap)
		if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID: subCap.ID,
			Season:      1,
			Episodes:    []int{2000, 2001},
		}); err != nil {
			t.Fatalf("HandleIngestEvent(cap) 失败: %v", err)
		}
		gotCap, _ := repo.GetSubscribe(ctx, subCap.ID)
		if gotCap.TotalEpisode != 2000 {
			t.Fatalf("绝对上限应卡在 2000，实际=%d", gotCap.TotalEpisode)
		}
		if containsInt(gotCap.CompletedEpisodes, 2001) {
			t.Fatalf("超过 2000 的集号 2001 不应写入 CompletedEpisodes")
		}
	})

	t.Run("MultiVersion_ManualAndOutlier", func(t *testing.T) {
		repo := newMockSubRepo()
		sc := NewSubscribeChain(SubscribeChainDeps{Repo: repo})
		subMV := &SubscribeRecord{
			ID:           304,
			Name:         "Multi Version Guard TV",
			Type:         domain.MediaTypeTV,
			TMDBID:       403004,
			Season:       1,
			TotalEpisode: 12,
			StartEpisode: 1,
			State:        SubscribeStateRunning,
			VersionMode:  "all",
			Note:         map[string]any{"manual_total_episode": true},
			VersionRules: []VersionRule{
				{VersionID: "v1", Name: "V1"},
				{VersionID: "v2", Name: "V2"},
			},
			VersionProgress: map[string]VersionProgress{
				"v1": {CompletedEpisodes: []int{1, 2}},
				"v2": {CompletedEpisodes: []int{1}},
			},
		}
		repo.subs[subMV.ID] = cloneSubForTest(subMV)

		if err := sc.HandleIngestEvent(ctx, TransferCompleteEventPayload{
			SubscribeID: subMV.ID,
			Season:      1,
			Episodes:    []int{3, 2500},
			VersionID:   "v1",
		}); err != nil {
			t.Fatalf("HandleIngestEvent(MV) 失败: %v", err)
		}
		gotMV, _ := repo.GetSubscribe(ctx, subMV.ID)
		if gotMV.TotalEpisode != 12 {
			t.Fatalf("多版本手动锁定/超界集号不应扩容 TotalEpisode，期望 12，实际=%d", gotMV.TotalEpisode)
		}
		if gotMV.LackEpisode > 12 {
			t.Fatalf("多版本不应爆出幽灵缺集，实际 LackEpisode=%d", gotMV.LackEpisode)
		}
		if !containsInt(gotMV.VersionProgress["v1"].CompletedEpisodes, 3) {
			t.Fatalf("同批合法集号 3 应正常回消写入 v1，实际=%v", gotMV.VersionProgress["v1"].CompletedEpisodes)
		}
		if containsInt(gotMV.VersionProgress["v1"].CompletedEpisodes, 2500) {
			t.Fatalf("超界集号 2500 不应写入 v1 CompletedEpisodes，实际=%v", gotMV.VersionProgress["v1"].CompletedEpisodes)
		}
	})
}

// TestHeliumH04_LOOP6_06_ForceApproveCandidateAppliesVersionDownloaderAndSavePath 验证人工强批候选时
// 严格继承命中子版本的独立 Downloader 与 SavePath，并同步写入在途租约，且不篡改父订阅配置。
func TestHeliumH04_LOOP6_06_ForceApproveCandidateAppliesVersionDownloaderAndSavePath(t *testing.T) {
	ctx := context.Background()
	repo := newMockSubRepo()
	disp := &h04RecordDispatcher{}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	sub := &SubscribeRecord{
		ID:           401,
		Name:         "Force Approve MultiVer",
		Year:         "2026",
		Type:         domain.MediaTypeTV,
		TMDBID:       404001,
		Season:       1,
		TotalEpisode: 6,
		Downloader:   "qb-default",
		SavePath:     "/downloads/1080p",
		VersionMode:  "all",
		VersionRules: []VersionRule{
			{VersionID: "v1", Name: "1080p"},
			{VersionID: "v2", Name: "4K", Downloader: "qb-4k", SavePath: "/downloads/4k"},
		},
		DecisionSummary: &SubscribeDecisionHistory{
			Rounds: []DecisionRoundSummary{
				{
					RoundID:   "round-1",
					Trigger:   "manual",
					Timestamp: now,
					Candidates: []CandidateDecisionRecord{
						{
							CandidateID: "cand-v2-ep3",
							VersionID:   "v2",
							SiteName:    "MockSite",
							SiteDomain:  "tracker.example.test",
							Title:       "Force.Approve.MultiVer.S01E03.2160p.WEB-DL-DEMO",
							InfoHash:    "cccc000000000000000000000000000000000003",
							Episodes:    []int{3},
							Outcome:     "rejected_l1",
						},
					},
				},
			},
		},
	}
	repo.subs[sub.ID] = cloneSubForTest(sub)

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Dispatcher: disp,
		NowFunc:    func() time.Time { return now },
	})

	hash, err := sc.ForceApproveCandidate(ctx, sub.ID, "cand-v2-ep3")
	if err != nil {
		t.Fatalf("ForceApproveCandidate 失败: %v", err)
	}
	if hash != "cccc000000000000000000000000000000000003" {
		t.Fatalf("返回 hash 不匹配，实际=%q", hash)
	}
	if len(disp.calls) != 1 {
		t.Fatalf("应推送 1 次下载，实际=%d", len(disp.calls))
	}
	if disp.calls[0].Downloader != "qb-4k" || disp.calls[0].SavePath != "/downloads/4k" || disp.calls[0].VersionID != "v2" {
		t.Fatalf("DispatchDownload 必须按 v2 覆盖 Downloader/SavePath，实际=%+v", disp.calls[0])
	}
	lease, ok := sc.getActiveLease(EpisodeLeaseKey{SubscribeID: sub.ID, Season: 1, Episode: 3, VersionID: "v2"}, now)
	if !ok {
		t.Fatal("应为 v2 第 3 集建立在途租约")
	}
	if lease.Downloader != "qb-4k" {
		t.Fatalf("在途租约 Downloader 应为 qb-4k，实际=%q", lease.Downloader)
	}
	saved, _ := repo.GetSubscribe(ctx, sub.ID)
	if saved.Downloader != "qb-default" || saved.SavePath != "/downloads/1080p" {
		t.Fatalf("父订阅原始 Downloader/SavePath 不应被篡改，实际=%q / %q", saved.Downloader, saved.SavePath)
	}
}

// TestHeliumH04_LOOP6_07_AlreadyInDownloaderUsesDispatchedEpisodesForLease 验证命中
// ErrTorrentAlreadyInDownloader 补建租约时严格遵循 dispatchedEps，严禁为无需下载的已完成/旧集建孤儿租约。
func TestHeliumH04_LOOP6_07_AlreadyInDownloaderUsesDispatchedEpisodesForLease(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 13, 0, 0, 0, time.UTC)
	rec := metainfo.NewEngine(metainfo.ParseOptions{})

	runCase := func(t *testing.T, writeDispatchedEps bool) {
		t.Helper()
		repo := newMockSubRepo()
		sub := &SubscribeRecord{
			ID:                501,
			Name:              "Lease Scope Show",
			Year:              "2026",
			Type:              domain.MediaTypeTV,
			TMDBID:            405001,
			Season:            1,
			TotalEpisode:      3,
			StartEpisode:      1,
			State:             SubscribeStateRunning,
			CompletedEpisodes: []int{1, 2},
			MissingEpisodes:   map[string][]int{"1": {3}},
			LackEpisode:       1,
		}
		repo.subs[sub.ID] = cloneSubForTest(sub)

		disp := &h04RecordDispatcher{
			handler: func(ctx context.Context, _ *SubscribeRecord, tor domain.TorrentInfo, _ string) (string, error) {
				if writeDispatchedEps {
					if meta := SubscribeDispatchMetaFromContext(ctx); meta != nil && meta.DispatchedEpisodes != nil {
						*meta.DispatchedEpisodes = []int{3}
					}
				}
				return tor.InfoHash, ErrTorrentAlreadyInDownloader
			},
		}
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:       repo,
			Recognizer: rec,
			Dispatcher: disp,
			NowFunc:    func() time.Time { return now },
		})
		_, err := sc.ExecuteSubscribeSearch(ctx, sub.ID, "manual", []indexer.SearchResultItem{
			{
				Torrent: domain.TorrentInfo{
					SiteName:    "MockSite",
					SiteDomain:  "tracker.example.test",
					Title:       "Lease.Scope.Show.S01.2026.1080p.WEB-DL.H265-DEMO",
					Description: "全3集",
					InfoHash:    "dddd000000000000000000000000000000000001",
					Size:        6 << 30,
					Seeders:     20,
				},
			},
		})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
		}

		var leasedEps []int
		for _, ep := range []int{1, 2, 3} {
			if _, ok := sc.getActiveLease(EpisodeLeaseKey{SubscribeID: sub.ID, Season: 1, Episode: ep, VersionID: "default"}, now); ok {
				leasedEps = append(leasedEps, ep)
			}
		}
		sort.Ints(leasedEps)
		if !reflect.DeepEqual(leasedEps, []int{3}) {
			t.Fatalf("writeDispatchedEps=%v 时仅应为缺失集 [3] 补建租约，禁止为已完成旧集建孤儿租约，实际=%v", writeDispatchedEps, leasedEps)
		}
	}

	t.Run("UsesDispatchedEpisodes", func(t *testing.T) { runCase(t, true) })
	t.Run("FallbackFiltersCompletedWithoutDispatchedEpisodes", func(t *testing.T) { runCase(t, false) })
}

// TestHeliumH04_LOOP6_08_AppendMissingWantedFilesRespectsBoundsAndMissingSet 验证 appendMissingWantedFiles
// 仅勾选目标 missingSet 内且位于 [startEp..TotalEpisode] 范围内的未选集文件，绝不勾选超总集数、低于起播集或非目标集。
func TestHeliumH04_LOOP6_08_AppendMissingWantedFilesRespectsBoundsAndMissingSet(t *testing.T) {
	ctx := context.Background()
	adapter := &DownloaderDispatcherAdapter{
		recognizer: metainfo.NewEngine(metainfo.ParseOptions{}),
	}

	t.Run("RejectsOutOfTotalEpisodeAndNonMissing", func(t *testing.T) {
		drv := &partialWantedStubDriver{
			filesByAttempt: [][]downloader.TorrentFile{
				{
					{Index: 0, Name: "Pack/Show.S01E01.1080p.mkv", Size: 500 << 20, Wanted: true, Priority: 1},
					{Index: 1, Name: "Pack/Show.S01E02.1080p.mkv", Size: 500 << 20, Wanted: false, Priority: 0},
					{Index: 2, Name: "Pack/Show.S01E03.1080p.mkv", Size: 500 << 20, Wanted: true, Priority: 1},
					{Index: 3, Name: "Pack/Show.S01E04.1080p.mkv", Size: 500 << 20, Wanted: true, Priority: 1},
					{Index: 4, Name: "Pack/Show.S01E05.1080p.mkv", Size: 500 << 20, Wanted: false, Priority: 0},
					{Index: 5, Name: "Pack/Show.S01E06.1080p.mkv", Size: 500 << 20, Wanted: false, Priority: 0},
				},
			},
		}
		sub := &SubscribeRecord{ID: 601, Name: "Show", Type: domain.MediaTypeTV, Season: 1, TotalEpisode: 4, StartEpisode: 1}
		completedSet := map[int]bool{1: true, 3: true, 4: true}
		missingSet := map[int]bool{2: true}

		eps, enabledCnt, err := adapter.appendMissingWantedFiles(ctx, drv, "eeee000000000000000000000000000000000001", sub, completedSet, missingSet, 1)
		if err != nil {
			t.Fatalf("appendMissingWantedFiles 失败: %v", err)
		}
		if enabledCnt != 1 || !reflect.DeepEqual(eps, []int{2}) {
			t.Fatalf("仅应勾选缺集 E02，实际 enabledCnt=%d eps=%v", enabledCnt, eps)
		}
		if len(drv.wantedCalls) != 1 || !reflect.DeepEqual(drv.wantedCalls[0].wanted, []int{1}) || len(drv.wantedCalls[0].unwanted) != 0 {
			t.Fatalf("SetWantedFiles 参数异常，期望 wanted=[1] unwanted=nil，实际=%+v", drv.wantedCalls)
		}
	})

	t.Run("RejectsBelowStartEpAndAboveTotalEpEvenIfInMissingSet", func(t *testing.T) {
		drv := &partialWantedStubDriver{
			filesByAttempt: [][]downloader.TorrentFile{
				{
					{Index: 0, Name: "Pack/Show.S01E02.1080p.mkv", Size: 500 << 20, Wanted: false, Priority: 0},
					{Index: 1, Name: "Pack/Show.S01E04.1080p.mkv", Size: 500 << 20, Wanted: false, Priority: 0},
					{Index: 2, Name: "Pack/Show.S01E05.1080p.mkv", Size: 500 << 20, Wanted: false, Priority: 0},
					{Index: 3, Name: "Pack/Show.S01E07.1080p.mkv", Size: 500 << 20, Wanted: false, Priority: 0},
				},
			},
		}
		sub := &SubscribeRecord{ID: 602, Name: "Show", Type: domain.MediaTypeTV, Season: 1, TotalEpisode: 6, StartEpisode: 3}
		completedSet := map[int]bool{3: true}
		// 故意在 missingSet 中混入低于 startEp 的 2 和超过 TotalEpisode 的 7，同时 E05 不在 missingSet 中
		missingSet := map[int]bool{2: true, 4: true, 7: true}

		eps, enabledCnt, err := adapter.appendMissingWantedFiles(ctx, drv, "eeee000000000000000000000000000000000002", sub, completedSet, missingSet, 3)
		if err != nil {
			t.Fatalf("appendMissingWantedFiles 失败: %v", err)
		}
		if enabledCnt != 1 || !reflect.DeepEqual(eps, []int{4}) {
			t.Fatalf("仅应勾选位于 [3..6] 且命中 missingSet 的 E04，实际 enabledCnt=%d eps=%v", enabledCnt, eps)
		}
		if len(drv.wantedCalls) != 1 || !reflect.DeepEqual(drv.wantedCalls[0].wanted, []int{1}) {
			t.Fatalf("SetWantedFiles 应仅启用索引 [1]，实际=%+v", drv.wantedCalls)
		}
	})
}

func cloneSubForTest(sub *SubscribeRecord) *SubscribeRecord {
	if sub == nil {
		return nil
	}
	cp := *sub
	if sub.CompletedEpisodes != nil {
		cp.CompletedEpisodes = append([]int(nil), sub.CompletedEpisodes...)
	}
	if sub.MissingEpisodes != nil {
		cp.MissingEpisodes = make(map[string][]int, len(sub.MissingEpisodes))
		for k, v := range sub.MissingEpisodes {
			cp.MissingEpisodes[k] = append([]int(nil), v...)
		}
	}
	if sub.VersionRules != nil {
		cp.VersionRules = append([]VersionRule(nil), sub.VersionRules...)
	}
	if sub.VersionProgress != nil {
		cp.VersionProgress = make(map[string]VersionProgress, len(sub.VersionProgress))
		for k, vp := range sub.VersionProgress {
			vpCopy := vp
			if vp.CompletedEpisodes != nil {
				vpCopy.CompletedEpisodes = append([]int(nil), vp.CompletedEpisodes...)
			}
			if vp.EpisodePriority != nil {
				vpCopy.EpisodePriority = make(map[string]int, len(vp.EpisodePriority))
				for ek, ev := range vp.EpisodePriority {
					vpCopy.EpisodePriority[ek] = ev
				}
			}
			if vp.ExistingRelPaths != nil {
				vpCopy.ExistingRelPaths = make(map[int]string, len(vp.ExistingRelPaths))
				for ek, ev := range vp.ExistingRelPaths {
					vpCopy.ExistingRelPaths[ek] = ev
				}
			}
			cp.VersionProgress[k] = vpCopy
		}
	}
	if sub.Note != nil {
		cp.Note = make(map[string]any, len(sub.Note))
		for k, v := range sub.Note {
			cp.Note[k] = v
		}
	}
	if sub.DecisionSummary != nil {
		ds := *sub.DecisionSummary
		if sub.DecisionSummary.Rounds != nil {
			ds.Rounds = append([]DecisionRoundSummary(nil), sub.DecisionSummary.Rounds...)
		}
		cp.DecisionSummary = &ds
	}
	return &cp
}
