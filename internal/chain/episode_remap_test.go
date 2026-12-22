package chain

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type issue224StubDispatcher struct {
	mu         sync.Mutex
	dispatched []domain.TorrentInfo
}

func (d *issue224StubDispatcher) DispatchDownload(_ context.Context, _ *SubscribeRecord, tor domain.TorrentInfo, _ string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dispatched = append(d.dispatched, tor)
	return "hash-" + tor.InfoHash, nil
}

func (d *issue224StubDispatcher) CancelDownload(context.Context, string, string, bool) error {
	return nil
}

func (d *issue224StubDispatcher) ListActiveDownloads(context.Context) ([]StalledDownloadItem, error) {
	return nil, nil
}

type issue224AnimeRemapHook struct {
	calls     atomic.Int32
	mu        sync.Mutex
	scenes    []string
	lastItems []domain.EpisodeRemapItemInput
}

func (h *issue224AnimeRemapHook) InvokeEpisodeRemap(_ context.Context, in domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
	h.calls.Add(1)
	h.mu.Lock()
	h.scenes = append(h.scenes, in.Scene)
	h.lastItems = append([]domain.EpisodeRemapItemInput(nil), in.Items...)
	h.mu.Unlock()

	var results []domain.EpisodeRemapItemResult
	for _, it := range in.Items {
		switch {
		case strings.Contains(it.Title, "S01E13"):
			s2, e1 := 2, 1
			results = append(results, domain.EpisodeRemapItemResult{
				Index:        it.Index,
				Updated:      true,
				Source:       "AnimeSplit12",
				BeginSeason:  &s2,
				BeginEpisode: &e1,
			})
		case strings.Contains(it.Title, "S01E01-E24"):
			results = append(results, domain.EpisodeRemapItemResult{
				Index:   it.Index,
				Updated: true,
				Source:  "AnimeSplit12",
				Segments: []domain.EpisodeRemapSegment{
					{Season: 1, Episodes: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
					{Season: 2, Episodes: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
				},
			})
		}
	}
	return domain.EpisodeRemapHookResult{Results: results}
}

func TestIssue224_RSSAndSubscribeEpisodeRemapEndToEnd(t *testing.T) {
	ctx := context.Background()
	_, subRepo, closeDB := openFix2KChainDB(t)
	defer closeDB()

	epGroup := "split-12"
	sub := &SubscribeRecord{
		Name:         "StarlightChronicle",
		Year:         "2026",
		Type:         domain.MediaTypeTV,
		TMDBID:       90224,
		Season:       2,
		TotalEpisode: 12,
		StartEpisode: 1,
		LackEpisode:  12,
		EpisodeGroup: &epGroup,
		State:        SubscribeStateRunning,
	}
	subID, err := subRepo.CreateSubscribe(ctx, sub)
	if err != nil {
		t.Fatalf("CreateSubscribe 失败: %v", err)
	}
	sub.ID = subID

	dispatcher := &issue224StubDispatcher{}
	remap := &issue224AnimeRemapHook{}
	rec := metainfo.NewEngine(metainfo.ParseOptions{})

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:             subRepo,
		Dispatcher:       dispatcher,
		Recognizer:       rec,
		EpisodeRemapHook: remap,
	})

	// 1. RSS 增量批量匹配：收到 S01E13（映射到 S02E01）与 S01E05（纯 S01 应淘汰）
	rssTorrents := []domain.TorrentInfo{
		{
			SiteID:    1,
			SiteName:  "AnimeExample",
			Title:     "StarlightChronicle S01E13 1080p WEB-DL H265-GROUP",
			PubDate:   "2026-04-06 20:00:00",
			TMDBID:    90224,
			InfoHash:  "1111111111111111111111111111111111111111",
			Enclosure: "https://tracker.example.test/e13.torrent",
		},
		{
			SiteID:    1,
			SiteName:  "AnimeExample",
			Title:     "StarlightChronicle S01E05 1080p WEB-DL H265-GROUP",
			PubDate:   "2026-02-09 20:00:00",
			TMDBID:    90224,
			InfoHash:  "2222222222222222222222222222222222222222",
			Enclosure: "https://tracker.example.test/e05.torrent",
		},
	}

	selected, err := sc.ProcessRSSBatchWithSubs(ctx, rssTorrents, []*SubscribeRecord{sub})
	if err != nil {
		t.Fatalf("ProcessRSSBatchWithSubs 失败: %v", err)
	}
	if selected != 1 {
		t.Fatalf("期望 RSS 精准命中并派发 1 条（S01E13 -> S02E01），实际 selected=%d", selected)
	}
	// RSS 批内只应调用 1 次批量 IPC（不会在 ExecuteSubscribeSearch 重复触发二次 IPC）
	if remap.calls.Load() != 1 {
		t.Fatalf("RSS 匹配应仅触发 1 次批量 IPC，实际=%d", remap.calls.Load())
	}
	remap.mu.Lock()
	if len(remap.scenes) != 1 || remap.scenes[0] != "rss" {
		remap.mu.Unlock()
		t.Fatalf("期望 Scene=rss，实际=%v", remap.scenes)
	}
	remap.mu.Unlock()

	dispatcher.mu.Lock()
	if len(dispatcher.dispatched) != 1 || !strings.Contains(dispatcher.dispatched[0].Title, "S01E13") {
		dispatcher.mu.Unlock()
		t.Fatalf("期望派发 S01E13 种子，实际=%+v", dispatcher.dispatched)
	}
	dispatcher.mu.Unlock()

	// 2. 订阅匹配跨季合集 S01E01-E24：经 Segments 收敛为 S02 E01-E12，命中剩余缺集 E02-E12 并派发
	packCand := indexer.SearchResultItem{
		Torrent: domain.TorrentInfo{
			SiteID:    1,
			SiteName:  "AnimeExample",
			Title:     "StarlightChronicle S01E01-E24 1080p BDRip H265-GROUP",
			PubDate:   "2026-06-29 20:00:00",
			TMDBID:    90224,
			InfoHash:  "3333333333333333333333333333333333333333",
			Enclosure: "https://tracker.example.test/s01e01-24.torrent",
			Size:      24 * 1024 * 1024 * 1024,
		},
	}
	round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{packCand})
	if err != nil {
		t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
	}
	if round.SelectedCount != 1 {
		t.Fatalf("跨季合集应精准命中 S02 剩余缺集并派发，实际 round=%+v", round)
	}
	if len(round.Candidates) != 1 || len(round.Candidates[0].Episodes) != 12 {
		t.Fatalf("跨季合集候选应覆盖 S02 共 12 集，实际 candidates=%+v", round.Candidates)
	}
}

func TestIssue224_TorrentMultiFileSelectionBatchEpisodeRemap(t *testing.T) {
	ctx := context.Background()
	sub := &SubscribeRecord{
		ID:           224,
		Name:         "StarlightChronicle",
		Type:         domain.MediaTypeTV,
		TMDBID:       90224,
		Season:       2,
		TotalEpisode: 12,
		StartEpisode: 1,
	}

	files := []struct {
		pathParts []string
		length    int64
	}{
		{pathParts: []string{"StarlightChronicle.S01E01.1080p.mkv"}, length: 500 * 1024 * 1024},
		{pathParts: []string{"StarlightChronicle.S01E12.1080p.mkv"}, length: 500 * 1024 * 1024},
		{pathParts: []string{"StarlightChronicle.S01E13.1080p.mkv"}, length: 500 * 1024 * 1024},
	}
	torrentBytes := buildTestMultiFileTorrent("StarlightChronicle.S01E01-E24", files)

	remap := &issue224AnimeRemapHook{}
	rec := metainfo.NewEngine(metainfo.ParseOptions{})

	// 1. 提取目标季真实集号：仅 S01E13.mkv 映射为 S02E01，且 3 个视频文件仅单次批量 IPC
	eps := extractTVEpisodesFromTorrentBytes(ctx, torrentBytes, sub, rec, remap)
	if !reflect.DeepEqual(eps, []int{1}) {
		t.Fatalf("期望从种子多文件中识别出 S02 E01，实际=%v", eps)
	}
	if remap.calls.Load() != 1 {
		t.Fatalf("种子多文件列表应单次批量调用 episode.remap，实际=%d 次", remap.calls.Load())
	}

	// 2. 部分跳过选集计划：S01E01/S01E12 属于非目标季排除，S01E13 (-> S02E01) 属于目标季缺集保留下载
	plan := planPartialTVTorrentSkip(ctx, torrentBytes, sub, rec, remap, map[int]bool{}, map[int]bool{1: true}, 1)
	if plan == nil {
		t.Fatalf("期望生成部分选集跳过计划，实际为 nil")
	}
	if !reflect.DeepEqual(plan.wantedEpisodes, []int{1}) {
		t.Fatalf("期望勾选目标季 S02 E01 下载，实际 wanted=%v excluded=%v", plan.wantedEpisodes, plan.excludedEpisodes)
	}
}

func TestIssue224_EpisodeRemapSkipsDoubleEpisodeOffset(t *testing.T) {
	ctx := context.Background()
	_, subRepo, closeDB := openFix2KChainDB(t)
	defer closeDB()

	// 订阅同时配置了 Season=2 与 EpisodeOffset="EP-12"；
	// 当 episode.remap 插件已经把 S01E13 修正为 S02E01 后，订阅 RSS 与搜索链路绝不可再次执行 EP-12（否则 1-12=-11 被丢弃）。
	sub := &SubscribeRecord{
		Name:          "StarlightChronicle",
		Year:          "2026",
		Type:          domain.MediaTypeTV,
		TMDBID:        90224,
		Season:        2,
		TotalEpisode:  12,
		StartEpisode:  1,
		LackEpisode:   12,
		EpisodeOffset: "EP-12",
		State:         SubscribeStateRunning,
	}
	subID, err := subRepo.CreateSubscribe(ctx, sub)
	if err != nil {
		t.Fatalf("CreateSubscribe 失败: %v", err)
	}
	sub.ID = subID

	dispatcher := &issue224StubDispatcher{}
	remap := &issue224AnimeRemapHook{}
	rec := metainfo.NewEngine(metainfo.ParseOptions{})
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:             subRepo,
		Dispatcher:       dispatcher,
		Recognizer:       rec,
		EpisodeRemapHook: remap,
	})

	// 1. RSS 路径：S01E13 经插件映射为 S02E01，跳过 EpisodeOffset 二次减 12，精准命中 E01 并派发
	rssTor := domain.TorrentInfo{
		SiteID:    1,
		SiteName:  "AnimeExample",
		Title:     "StarlightChronicle S01E13 1080p WEB-DL H265-GROUP",
		PubDate:   "2026-04-06 20:00:00",
		TMDBID:    90224,
		InfoHash:  "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Enclosure: "https://tracker.example.test/offset-e13.torrent",
	}
	selected, err := sc.ProcessRSSBatchWithSubs(ctx, []domain.TorrentInfo{rssTor}, []*SubscribeRecord{sub})
	if err != nil {
		t.Fatalf("ProcessRSSBatchWithSubs 失败: %v", err)
	}
	if selected != 1 {
		t.Fatalf("配置了 EpisodeOffset 的订阅在插件已修正 S01E13->S02E01 后不应二次偏移丢弃，期望 selected=1，实际=%d", selected)
	}

	// 2. 订阅直接评估路径（模拟 SearchEngine 已在搜索阶段修正完 ParsedMedia 后送入 SubscribeChain）：
	// 即使 skipEpisodeRemap / 仅凭 parsed.EpisodeRemapped 标记，extractCandidateEpisodesWithMeta 也不二次应用 EpisodeOffset。
	s1, e13, s2 := 1, 13, 2
	rawParsed := &domain.ParsedMedia{
		OrgString:    "StarlightChronicle S01E13 1080p",
		Type:         domain.MediaTypeTV,
		Title:        "StarlightChronicle",
		BeginSeason:  &s1,
		BeginEpisode: &e13,
		EpisodeList:  []int{13},
	}
	remappedParsed := domain.ApplyEpisodeRemap(rawParsed, domain.EpisodeRemapItemResult{
		Index:        0,
		Updated:      true,
		BeginSeason:  &s2,
		BeginEpisode: func() *int { v := 1; return &v }(),
	}, &s2)

	eps, isPack, _ := extractCandidateEpisodesWithMeta(sub, rssTor, remappedParsed)
	if isPack || !reflect.DeepEqual(eps, []int{1}) {
		t.Fatalf("已由 episode.remap 修正的 ParsedMedia 不得再叠加 EpisodeOffset 二次偏移，期望 [1]，实际 eps=%v isPack=%v", eps, isPack)
	}
	if okSeason, msg := checkSeasonOnly(sub, rssTor, remappedParsed); !okSeason {
		t.Fatalf("已修正为 S02 的候选应通过 checkSeasonOnly，实际拒绝: %s", msg)
	}
}

type customRemapHookFunc struct {
	calls atomic.Int32
	fn    func(in domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult
}

func (h *customRemapHookFunc) InvokeEpisodeRemap(_ context.Context, in domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
	h.calls.Add(1)
	if h.fn != nil {
		return h.fn(in)
	}
	return domain.EpisodeRemapHookResult{}
}

func TestBug01_ProcessRSSBatchWithCustomWordsPreservesEpisodeRemap(t *testing.T) {
	t.Run("订阅启用CustomWords时RSS阶段episode.remap结果不被重解析覆写清空且保持单次IPC", func(t *testing.T) {
		ctx := context.Background()
		_, subRepo, closeDB := openFix2KChainDB(t)
		defer closeDB()

		sub := &SubscribeRecord{
			Name:         "StarlightChronicle",
			Year:         "2026",
			Type:         domain.MediaTypeTV,
			TMDBID:       90224,
			Season:       2,
			TotalEpisode: 12,
			StartEpisode: 1,
			LackEpisode:  12,
			CustomWords:  "H265 => x265",
			State:        SubscribeStateRunning,
		}
		subID, err := subRepo.CreateSubscribe(ctx, sub)
		if err != nil {
			t.Fatalf("CreateSubscribe 失败: %v", err)
		}
		sub.ID = subID

		dispatcher := &issue224StubDispatcher{}
		remap := &issue224AnimeRemapHook{}
		rec := metainfo.NewEngine(metainfo.ParseOptions{})

		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:             subRepo,
			Dispatcher:       dispatcher,
			Recognizer:       rec,
			EpisodeRemapHook: remap,
		})

		rssTor := domain.TorrentInfo{
			SiteID:    1,
			SiteName:  "AnimeExample",
			Title:     "StarlightChronicle S01E13 1080p WEB-DL H265-GROUP",
			PubDate:   "2026-04-06 20:00:00",
			TMDBID:    90224,
			InfoHash:  "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
			Enclosure: "https://tracker.example.test/cw-e13.torrent",
		}
		selected, err := sc.ProcessRSSBatchWithSubs(ctx, []domain.TorrentInfo{rssTor}, []*SubscribeRecord{sub})
		if err != nil {
			t.Fatalf("ProcessRSSBatchWithSubs 失败: %v", err)
		}
		if selected != 1 {
			t.Fatalf("BUG-01 回归：启用 CustomWords 的订阅在 RSS 经 episode.remap(S01E13->S02E01) 后必须命中下载，实际 selected=%d", selected)
		}
		if remap.calls.Load() != 1 {
			t.Fatalf("期望保持单次批量 episode.remap IPC，实际 calls=%d", remap.calls.Load())
		}
		dispatcher.mu.Lock()
		gotDispatched := len(dispatcher.dispatched)
		dispatcher.mu.Unlock()
		if gotDispatched != 1 {
			t.Fatalf("期望派发 1 条下载任务，实际=%d", gotDispatched)
		}
	})

	t.Run("先应用CustomWords改写识别词再由episode.remap修正季集", func(t *testing.T) {
		ctx := context.Background()
		_, subRepo, closeDB := openFix2KChainDB(t)
		defer closeDB()

		sub := &SubscribeRecord{
			Name:         "StarlightChronicle",
			Year:         "2026",
			Type:         domain.MediaTypeTV,
			TMDBID:       90224,
			Season:       2,
			TotalEpisode: 12,
			StartEpisode: 1,
			LackEpisode:  12,
			CustomWords:  `SpecialNo(\d+) => S01E$1`,
			State:        SubscribeStateRunning,
		}
		subID, err := subRepo.CreateSubscribe(ctx, sub)
		if err != nil {
			t.Fatalf("CreateSubscribe 失败: %v", err)
		}
		sub.ID = subID

		dispatcher := &issue224StubDispatcher{}
		var sawS01E13 atomic.Bool
		remap := &customRemapHookFunc{
			fn: func(in domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
				var res []domain.EpisodeRemapItemResult
				for _, it := range in.Items {
					if it.BeginSeason != nil && *it.BeginSeason == 1 && it.BeginEpisode != nil && *it.BeginEpisode == 13 {
						sawS01E13.Store(true)
						s2, e1 := 2, 1
						res = append(res, domain.EpisodeRemapItemResult{
							Index:        it.Index,
							Updated:      true,
							Source:       "Split12",
							BeginSeason:  &s2,
							BeginEpisode: &e1,
						})
					}
				}
				return domain.EpisodeRemapHookResult{Results: res}
			},
		}
		rec := metainfo.NewEngine(metainfo.ParseOptions{})
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:             subRepo,
			Dispatcher:       dispatcher,
			Recognizer:       rec,
			EpisodeRemapHook: remap,
		})

		rssTor := domain.TorrentInfo{
			SiteID:    1,
			SiteName:  "AnimeExample",
			Title:     "StarlightChronicle SpecialNo13 1080p WEB-DL H265-GROUP",
			PubDate:   "2026-04-06 20:00:00",
			TMDBID:    90224,
			InfoHash:  "cccccccccccccccccccccccccccccccccccccccc",
			Enclosure: "https://tracker.example.test/cw-specialno13.torrent",
		}
		selected, err := sc.ProcessRSSBatchWithSubs(ctx, []domain.TorrentInfo{rssTor}, []*SubscribeRecord{sub})
		if err != nil {
			t.Fatalf("ProcessRSSBatchWithSubs 失败: %v", err)
		}
		if !sawS01E13.Load() {
			t.Fatalf("RSS 阶段应先应用 CustomWords 将 SpecialNo13 识别为 S01E13 再送入 episode.remap")
		}
		if selected != 1 || remap.calls.Load() != 1 {
			t.Fatalf("期望 selected=1 且 remapCalls=1，实际 selected=%d calls=%d", selected, remap.calls.Load())
		}
	})

	t.Run("skipEpisodeRemap为true但CustomWords并发变化触发重解析时自动补调episode.remap", func(t *testing.T) {
		ctx := context.Background()
		_, subRepo, closeDB := openFix2KChainDB(t)
		defer closeDB()

		sub := &SubscribeRecord{
			Name:         "StarlightChronicle",
			Year:         "2026",
			Type:         domain.MediaTypeTV,
			TMDBID:       90224,
			Season:       2,
			TotalEpisode: 12,
			StartEpisode: 1,
			LackEpisode:  12,
			CustomWords:  "H265 => x265",
			State:        SubscribeStateRunning,
		}
		subID, err := subRepo.CreateSubscribe(ctx, sub)
		if err != nil {
			t.Fatalf("CreateSubscribe 失败: %v", err)
		}

		dispatcher := &issue224StubDispatcher{}
		remap := &issue224AnimeRemapHook{}
		rec := metainfo.NewEngine(metainfo.ParseOptions{})
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:             subRepo,
			Dispatcher:       dispatcher,
			Recognizer:       rec,
			EpisodeRemapHook: remap,
		})

		s2, e1 := 2, 1
		preParsed := &domain.ParsedMedia{
			OrgString:       "StarlightChronicle S01E13 1080p WEB-DL H265-GROUP",
			Type:            domain.MediaTypeTV,
			Title:           "StarlightChronicle",
			BeginSeason:     &s2,
			EndSeason:       &s2,
			BeginEpisode:    &e1,
			EndEpisode:      &e1,
			EpisodeList:     []int{1},
			TotalEpisode:    1,
			SeasonEpisode:   "S02E01",
			EpisodeRemapped: true,
		}
		cand := indexer.SearchResultItem{
			Torrent: domain.TorrentInfo{
				SiteID:    1,
				SiteName:  "AnimeExample",
				Title:     "StarlightChronicle S01E13 1080p WEB-DL H265-GROUP",
				TMDBID:    90224,
				InfoHash:  "dddddddddddddddddddddddddddddddddddddddd",
				Enclosure: "https://tracker.example.test/cw-changed-e13.torrent",
			},
			Parsed: preParsed,
		}

		// 模拟 RSS 阶段当时 CustomWords 为空，入队后用户把 CustomWords 改成了 "H265 => x265"
		round, err := sc.executeSubscribeSearchWithOpts(ctx, subID, "rss", []indexer.SearchResultItem{cand}, subscribeSearchOpts{
			skipEpisodeRemap:   true,
			customWordsApplied: true,
			appliedCustomWords: "",
		})
		if err != nil {
			t.Fatalf("executeSubscribeSearchWithOpts 失败: %v", err)
		}
		if round.SelectedCount != 1 {
			t.Fatalf("CustomWords 并发变更触发重解析后必须补调 episode.remap 保持命中，实际 round=%+v", round)
		}
		if remap.calls.Load() != 1 {
			t.Fatalf("期望补调 1 次 episode.remap，实际 calls=%d", remap.calls.Load())
		}
	})
}

func TestBug04_ApplyTransferEpisodeRemap_SkipAndInvalidDoNotReportRemapped(t *testing.T) {
	ctx := context.Background()
	s1, e13, s2 := 1, 13, 2
	makeOrig := func() *domain.ParsedMedia {
		bs, es, be, ee := s1, s1, e13, e13
		return &domain.ParsedMedia{
			OrgString:     "StarlightChronicle.S01E13.1080p.mkv",
			Type:          domain.MediaTypeTV,
			Title:         "StarlightChronicle",
			BeginSeason:   &bs,
			EndSeason:     &es,
			BeginEpisode:  &be,
			EndEpisode:    &ee,
			EpisodeList:   []int{13},
			TotalEpisode:  1,
			SeasonEpisode: "S01E13",
		}
	}

	t.Run("插件仅返回Skip=true时返回remapped=false且不置位EpisodeRemapped", func(t *testing.T) {
		orig := makeOrig()
		hook := &customRemapHookFunc{
			fn: func(domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
				return domain.EpisodeRemapHookResult{
					Results: []domain.EpisodeRemapItemResult{{
						Index:   0,
						Updated: true,
						Skip:    true,
						Source:  "SkipPlug",
					}},
				}
			},
		}
		got, remapped := ApplyTransferEpisodeRemap(ctx, hook, "/downloads/StarlightChronicle.S01E13.1080p.mkv", "", orig, nil, 1, &s2, "")
		if remapped {
			t.Fatalf("BUG-04 回归：仅返回 Skip=true 时 ApplyTransferEpisodeRemap 必须返回 remapped=false")
		}
		if got != orig || got.EpisodeRemapped {
			t.Fatalf("BUG-04 回归：仅 Skip=true 不得改写 parsed 或置位 EpisodeRemapped，实际 got=%+v", got)
		}
	})

	t.Run("插件返回全越界非法字段清洗后返回remapped=false且不置位EpisodeRemapped", func(t *testing.T) {
		orig := makeOrig()
		badSeason, badEp := -1, domain.MaxEpisodeRemapNumber+100
		hook := &customRemapHookFunc{
			fn: func(domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
				return domain.EpisodeRemapHookResult{
					Results: []domain.EpisodeRemapItemResult{{
						Index:        0,
						Updated:      true,
						BeginSeason:  &badSeason,
						BeginEpisode: &badEp,
						EpisodeList:  []int{-5, 99999},
					}},
				}
			},
		}
		got, remapped := ApplyTransferEpisodeRemap(ctx, hook, "/downloads/StarlightChronicle.S01E13.1080p.mkv", "", orig, nil, 1, &s2, "")
		if remapped {
			t.Fatalf("BUG-04 回归：全字段非法被清洗时 ApplyTransferEpisodeRemap 必须返回 remapped=false")
		}
		if got != orig || got.EpisodeRemapped {
			t.Fatalf("BUG-04 回归：全字段非法被清洗时不得置位 EpisodeRemapped，实际 got=%+v", got)
		}
	})

	t.Run("插件正常改写季集时返回remapped=true且置位EpisodeRemapped", func(t *testing.T) {
		orig := makeOrig()
		e1 := 1
		hook := &customRemapHookFunc{
			fn: func(domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
				return domain.EpisodeRemapHookResult{
					Results: []domain.EpisodeRemapItemResult{{
						Index:        0,
						Updated:      true,
						BeginSeason:  &s2,
						BeginEpisode: &e1,
					}},
				}
			},
		}
		got, remapped := ApplyTransferEpisodeRemap(ctx, hook, "/downloads/StarlightChronicle.S01E13.1080p.mkv", "", orig, nil, 1, &s2, "")
		if !remapped || got == orig || !got.EpisodeRemapped {
			t.Fatalf("正常改写季集应返回 remapped=true 与新指针，实际 remapped=%v got=%+v", remapped, got)
		}
		if *got.BeginSeason != 2 || *got.BeginEpisode != 1 || got.SeasonEpisode != "S02E01" {
			t.Fatalf("期望 S02E01，实际 got=%+v", got)
		}
	})

	t.Run("订阅链路Skip=true仍正确跳过候选且种子多文件非法字段清洗不屏蔽EpisodeOffset", func(t *testing.T) {
		_, subRepo, closeDB := openFix2KChainDB(t)
		defer closeDB()

		sub := &SubscribeRecord{
			Name:          "StarlightChronicle",
			Year:          "2026",
			Type:          domain.MediaTypeTV,
			TMDBID:        90224,
			Season:        2,
			TotalEpisode:  12,
			StartEpisode:  1,
			LackEpisode:   12,
			EpisodeOffset: "EP-12",
			State:         SubscribeStateRunning,
		}
		subID, err := subRepo.CreateSubscribe(ctx, sub)
		if err != nil {
			t.Fatalf("CreateSubscribe 失败: %v", err)
		}
		sub.ID = subID

		dispatcher := &issue224StubDispatcher{}
		skipHook := &customRemapHookFunc{
			fn: func(in domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
				res := make([]domain.EpisodeRemapItemResult, 0, len(in.Items))
				for _, it := range in.Items {
					res = append(res, domain.EpisodeRemapItemResult{
						Index:   it.Index,
						Updated: true,
						Skip:    true,
					})
				}
				return domain.EpisodeRemapHookResult{Results: res}
			},
		}
		rec := metainfo.NewEngine(metainfo.ParseOptions{})
		sc := NewSubscribeChain(SubscribeChainDeps{
			Repo:             subRepo,
			Dispatcher:       dispatcher,
			Recognizer:       rec,
			EpisodeRemapHook: skipHook,
		})

		cand := indexer.SearchResultItem{
			Torrent: domain.TorrentInfo{
				SiteID:    1,
				SiteName:  "AnimeExample",
				Title:     "StarlightChronicle S02E01 1080p WEB-DL H265-GROUP",
				TMDBID:    90224,
				InfoHash:  "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee",
				Enclosure: "https://tracker.example.test/skip-e01.torrent",
			},
		}
		round, err := sc.ExecuteSubscribeSearch(ctx, subID, "manual", []indexer.SearchResultItem{cand})
		if err != nil {
			t.Fatalf("ExecuteSubscribeSearch 失败: %v", err)
		}
		if round.SelectedCount != 0 {
			t.Fatalf("插件返回 Skip=true 时订阅搜索应跳过该候选，实际 SelectedCount=%d", round.SelectedCount)
		}

		// 同源检查：种子多文件选集遇到全非法清洗结果时，不得误置 remapped=true 屏蔽 EpisodeOffset="EP-12"
		badSeason := -1
		invalidHook := &customRemapHookFunc{
			fn: func(in domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
				res := make([]domain.EpisodeRemapItemResult, 0, len(in.Items))
				for _, it := range in.Items {
					res = append(res, domain.EpisodeRemapItemResult{
						Index:       it.Index,
						Updated:     true,
						BeginSeason: &badSeason,
					})
				}
				return domain.EpisodeRemapHookResult{Results: res}
			},
		}
		files := []struct {
			pathParts []string
			length    int64
		}{
			{pathParts: []string{"StarlightChronicle.E13.1080p.mkv"}, length: 500 * 1024 * 1024},
		}
		torrentBytes := buildTestMultiFileTorrent("StarlightChronicle.Ep13", files)
		eps := extractTVEpisodesFromTorrentBytes(ctx, torrentBytes, sub, rec, invalidHook)
		if !reflect.DeepEqual(eps, []int{1}) {
			t.Fatalf("多文件选集遇到非法清洗结果时应继续应用 EpisodeOffset(13-12=1)，实际 eps=%v", eps)
		}
	})
}
