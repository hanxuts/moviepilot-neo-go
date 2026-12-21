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
