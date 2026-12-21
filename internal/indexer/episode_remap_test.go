package indexer

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type stubSearchRecognizer struct{}

func (stubSearchRecognizer) Parse(_ context.Context, title, subtitle string, _ []string, _ bool) (*domain.ParsedMedia, error) {
	s1 := 1
	pm := &domain.ParsedMedia{
		OrgString:   title,
		Subtitle:    subtitle,
		Type:        domain.MediaTypeTV,
		Title:       "StarlightChronicle",
		ENName:      "StarlightChronicle",
		BeginSeason: &s1,
		EndSeason:   &s1,
	}
	switch {
	case strings.Contains(title, "S01E13"):
		e13 := 13
		pm.BeginEpisode = &e13
		pm.EndEpisode = &e13
		pm.EpisodeList = []int{13}
		pm.TotalEpisode = 1
	case strings.Contains(title, "S01E01-E24"):
		e1, e24 := 1, 24
		pm.BeginEpisode = &e1
		pm.EndEpisode = &e24
		eps := make([]int, 24)
		for i := range eps {
			eps[i] = i + 1
		}
		pm.EpisodeList = eps
		pm.TotalEpisode = 24
	case strings.Contains(title, "S01E05"):
		e5 := 5
		pm.BeginEpisode = &e5
		pm.EndEpisode = &e5
		pm.EpisodeList = []int{5}
		pm.TotalEpisode = 1
	}
	return pm, nil
}

func (r stubSearchRecognizer) ParseBatch(ctx context.Context, items []domain.RecognizeInput) ([]*domain.ParsedMedia, error) {
	out := make([]*domain.ParsedMedia, len(items))
	for i, it := range items {
		pm, err := r.Parse(ctx, it.Title, it.Subtitle, nil, it.IsFile)
		if err != nil {
			return nil, err
		}
		out[i] = pm
	}
	return out, nil
}

type stubSearchRemapInvoker struct {
	calls     atomic.Int32
	lastInput domain.EpisodeRemapHookInput
}

func (s *stubSearchRemapInvoker) InvokeEpisodeRemap(_ context.Context, in domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
	s.calls.Add(1)
	s.lastInput = in
	var results []domain.EpisodeRemapItemResult
	for _, it := range in.Items {
		switch {
		case strings.Contains(it.Title, "S01E13"):
			s2, e1 := 2, 1
			results = append(results, domain.EpisodeRemapItemResult{
				Index:        it.Index,
				Updated:      true,
				Source:       "AnimeRemapStub",
				BeginSeason:  &s2,
				BeginEpisode: &e1,
			})
		case strings.Contains(it.Title, "S01E01-E24"):
			results = append(results, domain.EpisodeRemapItemResult{
				Index:   it.Index,
				Updated: true,
				Source:  "AnimeRemapStub",
				Segments: []domain.EpisodeRemapSegment{
					{Season: 1, Episodes: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
					{Season: 2, Episodes: []int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}},
				},
			})
		}
	}
	return domain.EpisodeRemapHookResult{Results: results}
}

func TestIssue224_SearchEngineEpisodeRemapBeforeSeasonFilter(t *testing.T) {
	spiders := NewSpiderRegistry(nil, nil)
	spiders.register(&bug226FuncAdapter{
		name: "issue224-site",
		fn: func(_ context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
			return SpiderResult{
				PageSize: 50,
				Torrents: []domain.TorrentInfo{
					{
						Title:     "StarlightChronicle S01E13 1080p WEB-DL",
						PubDate:   "2026-04-06 20:00:00",
						Enclosure: "https://tracker.example.test/s01e13.torrent",
					},
					{
						Title:     "StarlightChronicle S01E01-E24 1080p BDRip",
						PubDate:   "2026-06-29 20:00:00",
						Enclosure: "https://tracker.example.test/s01e01-24.torrent",
					},
					{
						Title:     "StarlightChronicle S01E05 1080p WEB-DL",
						PubDate:   "2026-02-09 20:00:00",
						Enclosure: "https://tracker.example.test/s01e05.torrent",
					},
				},
			}, nil
		},
	})

	engine := NewSearchEngine(spiders, nil)
	site := makeBugTestSite(101, "AnimeExample", "tracker.example.test", "issue224-site")
	remap := &stubSearchRemapInvoker{}
	season2 := 2

	var sseAppendCount int
	items := engine.Search(context.Background(), SearchRequest{
		Keywords:        []string{"StarlightChronicle"},
		MediaType:       domain.MediaTypeTV,
		Sites:           []*ResolvedSite{site},
		MaxPagesPerSite: 1,
		DisableFilter:   true,
		RequireSeason:   &season2,
		SubscribeID:     42,
		EpisodeGroup:    "split-12",
		ExpectedMedia: &domain.MediaInfo{
			Type:         domain.MediaTypeTV,
			Title:        "StarlightChronicle",
			EnTitle:      "StarlightChronicle",
			TMDBID:       90224,
			TVDBID:       "41224",
			BangumiID:    55224,
			EpisodeGroup: "split-12",
		},
		Recognizer:       stubSearchRecognizer{},
		EpisodeRemapHook: remap,
	}, func(ev SearchSSEEvent) {
		if ev.Event == SSEEventAppend {
			sseAppendCount += len(ev.Items)
		}
	})

	if remap.calls.Load() != 1 {
		t.Fatalf("同页 3 条候选必须合并为单次批量 IPC，实际调用=%d 次", remap.calls.Load())
	}
	if remap.lastInput.Scene != "search" || len(remap.lastInput.Items) != 3 {
		t.Fatalf("入参异常: scene=%q items=%d", remap.lastInput.Scene, len(remap.lastInput.Items))
	}
	firstIn := remap.lastInput.Items[0]
	if firstIn.TMDBID != 90224 || firstIn.TVDBID != 41224 || firstIn.BangumiID != "55224" ||
		firstIn.SubscribeID != 42 || firstIn.EpisodeGroup != "split-12" ||
		firstIn.TargetSeason == nil || *firstIn.TargetSeason != 2 || firstIn.PublishTime != "2026-04-06 20:00:00" {
		t.Fatalf("插件上下文透传字段不完整: %+v", firstIn)
	}

	// S01E13 (-> S02E01) 与 S01E01-E24 (跨季含 S02E01-E12) 应留存；S01E05 应被目标季 S02 淘汰
	if len(items) != 2 || sseAppendCount != 2 {
		t.Fatalf("期望留存 2 条（S02E01 与跨季合集），实际 items=%d sseAppend=%d", len(items), sseAppendCount)
	}
	foundSingle := false
	foundPack := false
	for _, it := range items {
		if strings.Contains(it.Torrent.Title, "S01E13") {
			foundSingle = true
			if it.Parsed == nil || it.Parsed.BeginSeason == nil || *it.Parsed.BeginSeason != 2 ||
				it.Parsed.BeginEpisode == nil || *it.Parsed.BeginEpisode != 1 {
				t.Fatalf("S01E13 应已修正为 S02E01，实际 parsed=%+v", it.Parsed)
			}
		}
		if strings.Contains(it.Torrent.Title, "S01E01-E24") {
			foundPack = true
			if it.Parsed == nil || it.Parsed.BeginSeason == nil || *it.Parsed.BeginSeason != 2 ||
				len(it.Parsed.EpisodeList) != 12 || it.Parsed.EpisodeList[0] != 1 || it.Parsed.EpisodeList[11] != 12 {
				t.Fatalf("跨季合集应已收敛为 S02E01-E12，实际 parsed=%+v", it.Parsed)
			}
		}
	}
	if !foundSingle || !foundPack {
		t.Fatalf("留存候选不完整: foundSingle=%v foundPack=%v", foundSingle, foundPack)
	}
}
