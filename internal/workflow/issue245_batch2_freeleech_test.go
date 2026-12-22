package workflow

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
)

type stubFreeleechRSSSource struct {
	items []RSSItem
}

func (s *stubFreeleechRSSSource) FetchRSS(_ context.Context, _ RSSRequest) ([]RSSItem, error) {
	return s.items, nil
}

func TestIssue245_Batch2_TorrentDownloadVolumeFactorDefaultsToOne(t *testing.T) {
	// 1. decodeCompatTorrentInfo fast path 与 fallback path（Python float size）缺省均应初始化为 1.0
	tiFast, err := decodeCompatTorrentInfo(json.RawMessage(`{"title":"Sample.Movie.2024.1080p-TestGrp","size":1024}`))
	if err != nil || tiFast == nil || tiFast.DownloadVolumeFactor != 1.0 {
		t.Fatalf("fast path 缺省 DownloadVolumeFactor 应为 1.0, err=%v got=%+v", err, tiFast)
	}
	tiFallback, err := decodeCompatTorrentInfo(json.RawMessage(`{"title":"Sample.Movie.2024.1080p-TestGrp","size":1024.0}`))
	if err != nil || tiFallback == nil || tiFallback.DownloadVolumeFactor != 1.0 {
		t.Fatalf("fallback path 缺省 DownloadVolumeFactor 应为 1.0, err=%v got=%+v", err, tiFallback)
	}
	tiExplicitZero, err := decodeCompatTorrentInfo(json.RawMessage(`{"title":"Sample.Movie.2024.1080p-TestGrp","size":1024.0,"downloadvolumefactor":0}`))
	if err != nil || tiExplicitZero == nil || tiExplicitZero.DownloadVolumeFactor != 0 {
		t.Fatalf("显式传入 downloadvolumefactor=0 应保留 0, err=%v got=%+v", err, tiExplicitZero)
	}

	// 2. FetchRssAction 与 Simulator dry-run 构造的 TorrentInfo 缺省 DownloadVolumeFactor=1.0，不得绕过 RequireFreeleech
	now := time.Now()
	rss := &stubFreeleechRSSSource{
		items: []RSSItem{
			{Title: "Sample.Movie.2024.1080p.WEB-DL.H264-TestGrp", Size: 2 << 30, PubDate: &now},
		},
	}
	eng := filter.NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "free-only",
			Enabled: true,
			L1:      domain.L1HardGates{RequireFreeleech: true},
			L2Tiers: []domain.L2QualityTier{{Name: "通用档"}},
		},
	})

	fetchAct := fetchRssAction{}
	fetchRes := fetchAct.Execute(context.Background(), ActionRequest{
		Action:  Action{ID: "rss1", Type: "FetchRssAction", Data: map[string]any{"url": "https://example.com/rss"}},
		Context: &ActionContext{},
		Deps:    &ActionDeps{RSS: rss},
	})
	if !fetchRes.Success || len(fetchRes.Context.Torrents) != 1 {
		t.Fatalf("FetchRssAction 执行失败: %+v", fetchRes)
	}
	if got := fetchRes.Context.Torrents[0].TorrentInfo.DownloadVolumeFactor; got != 1.0 {
		t.Fatalf("FetchRssAction DownloadVolumeFactor 应为 1.0, 实际=%v", got)
	}

	// 传入 FilterTorrentsAction 验证 RequireFreeleech 正确拦截非免费 RSS 种子
	filterAct := filterTorrentsAction{}
	filterRes := filterAct.Execute(context.Background(), ActionRequest{
		Action:  Action{ID: "flt1", Type: "FilterTorrentsAction", Data: map[string]any{"filter_groups": []string{"free-only"}}},
		Context: fetchRes.Context,
		Deps:    &ActionDeps{TorrentFilter: eng},
	})
	if !filterRes.Success || len(filterRes.Context.Torrents) != 0 {
		t.Fatalf("普通 RSS 种子应被 RequireFreeleech 拦截, kept=%d msg=%s", len(filterRes.Context.Torrents), filterRes.Message)
	}

	// 3. Simulator dry-run FetchRssAction 同样应初始化 DownloadVolumeFactor=1.0
	sim := &Simulator{Deps: &ActionDeps{RSS: rss}}
	ok, msg, out, _, _ := sim.liveDryRunAction(context.Background(), Action{
		ID:   "sim_rss",
		Type: "FetchRssAction",
		Data: map[string]any{"url": "https://example.com/rss"},
	}, false, &ActionContext{}, nil, nil)
	if !ok {
		t.Fatalf("Simulator FetchRssAction 失败: %s", msg)
	}
	cands, _ := out["torrents"].([]TorrentContext)
	if len(cands) != 1 || cands[0].TorrentInfo.DownloadVolumeFactor != 1.0 {
		t.Fatalf("Simulator FetchRssAction DownloadVolumeFactor 应为 1.0, got=%+v", cands)
	}
}
