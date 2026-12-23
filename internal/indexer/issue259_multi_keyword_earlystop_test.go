package indexer

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type issue259FuncAdapter struct {
	name string
	fn   func(ctx context.Context, site *ResolvedSite, keyword string, mtype domain.MediaType, category string, page int) (SpiderResult, error)
}

func (a *issue259FuncAdapter) Name() string { return a.name }
func (a *issue259FuncAdapter) PageSize() int { return 50 }
func (a *issue259FuncAdapter) Supports(site *ResolvedSite) bool {
	return site != nil && site.Def.Schema == a.name
}
func (a *issue259FuncAdapter) Search(ctx context.Context, site *ResolvedSite, keyword string, mtype domain.MediaType, category string, page int) (SpiderResult, error) {
	return a.fn(ctx, site, keyword, mtype, category, page)
}

var (
	issue259SeasonEpRe = regexp.MustCompile(`(?i)S(\d{2})E(\d{2})(?:-E?(\d{2}))?`)
	issue259SeasonOnly = regexp.MustCompile(`(?i)\bS(\d{2})\b`)
)

type issue259StubRecognizer struct{}

func (issue259StubRecognizer) Parse(_ context.Context, title, subtitle string, _ []string, _ bool) (*domain.ParsedMedia, error) {
	pm := &domain.ParsedMedia{
		OrgString: title,
		Subtitle:  subtitle,
		Title:     "星辰物语",
		ENName:    "Starlight Chronicles",
		Type:      domain.MediaTypeMovie,
	}
	if m := issue259SeasonEpRe.FindStringSubmatch(title); len(m) >= 3 {
		s, _ := strconv.Atoi(m[1])
		e1, _ := strconv.Atoi(m[2])
		e2 := e1
		if m[3] != "" {
			if parsedEnd, err := strconv.Atoi(m[3]); err == nil && parsedEnd >= e1 {
				e2 = parsedEnd
			}
		}
		pm.Type = domain.MediaTypeTV
		pm.BeginSeason = &s
		pm.EndSeason = &s
		pm.BeginEpisode = &e1
		pm.EndEpisode = &e2
		eps := make([]int, 0, e2-e1+1)
		for ep := e1; ep <= e2; ep++ {
			eps = append(eps, ep)
		}
		pm.EpisodeList = eps
		pm.TotalEpisode = len(eps)
	} else if m := issue259SeasonOnly.FindStringSubmatch(title); len(m) >= 2 {
		s, _ := strconv.Atoi(m[1])
		pm.Type = domain.MediaTypeTV
		pm.BeginSeason = &s
		pm.EndSeason = &s
	}
	return pm, nil
}

func (r issue259StubRecognizer) ParseBatch(ctx context.Context, items []domain.RecognizeInput) ([]*domain.ParsedMedia, error) {
	out := make([]*domain.ParsedMedia, len(items))
	for i, it := range items {
		pm, err := r.Parse(ctx, it.Title, it.Subtitle, it.Labels, it.IsFile)
		if err != nil {
			return nil, err
		}
		out[i] = pm
	}
	return out, nil
}

func makeIssue259TestSite(id int64, schema, lang string) *ResolvedSite {
	if lang == "" {
		lang = "zh"
	}
	return &ResolvedSite{
		Def: SiteDefinition{
			ID:       schema,
			Name:     "TestSite",
			Domain:   "site.example.com",
			URL:      "https://site.example.com/",
			Schema:   schema,
			Language: lang,
		},
		Runtime: RuntimeSiteConfig{
			ID:       id,
			Name:     "TestSite",
			Domain:   "site.example.com",
			URL:      "https://site.example.com/",
			IsActive: true,
			Timeout:  5,
		},
	}
}

func makeIssue259EpisodeTorrent(ep int, zhSub bool) domain.TorrentInfo {
	desc := ""
	if zhSub {
		desc = fmt.Sprintf("星辰物语 第一季 第%02d集", ep)
	}
	return domain.TorrentInfo{
		SiteDomain: "site.example.com",
		SiteName:   "TestSite",
		Title:      fmt.Sprintf("Starlight.Chronicles.S01E%02d.2026.1080p.WEB-DL.H265-TEST", ep),
		Description: desc,
		Enclosure:  fmt.Sprintf("https://site.example.com/download.php?id=100%02d", ep),
		PageURL:    fmt.Sprintf("https://site.example.com/details.php?id=100%02d", ep),
		InfoHash:   fmt.Sprintf("11111111111111111111111111111111111110%02d", ep),
		Seeders:    50 + ep,
	}
}

func issue259TestMedia() *domain.MediaInfo {
	return &domain.MediaInfo{
		Type:    domain.MediaTypeTV,
		Title:   "星辰物语",
		EnTitle: "Starlight Chronicles",
		Year:    "2026",
		TMDBID:  991234,
		IMDBID:  "tt9912345",
	}
}

func TestIssue259_MultiKeywordEarlyStop_MissingEpisodes(t *testing.T) {
	var mu sync.Mutex
	var calledKeywords []string

	spiders := NewSpiderRegistry(nil, nil)
	spiders.register(&issue259FuncAdapter{
		name: "issue259-case1",
		fn: func(_ context.Context, _ *ResolvedSite, kw string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
			mu.Lock()
			calledKeywords = append(calledKeywords, kw)
			mu.Unlock()
			switch kw {
			case "星辰物语":
				return SpiderResult{
					PageSize: 50,
					Torrents: []domain.TorrentInfo{
						makeIssue259EpisodeTorrent(1, true),
						makeIssue259EpisodeTorrent(2, true),
						makeIssue259EpisodeTorrent(3, true),
					},
				}, nil
			case "Starlight Chronicles":
				return SpiderResult{
					PageSize: 50,
					Torrents: []domain.TorrentInfo{
						makeIssue259EpisodeTorrent(1, false),
						makeIssue259EpisodeTorrent(2, false),
						makeIssue259EpisodeTorrent(3, false),
						makeIssue259EpisodeTorrent(4, false),
						makeIssue259EpisodeTorrent(5, false),
					},
				}, nil
			default:
				return SpiderResult{PageSize: 50}, nil
			}
		},
	})

	engine := NewSearchEngine(spiders, nil)
	s1 := 1
	items := engine.Search(context.Background(), SearchRequest{
		Keywords:        []string{"星辰物语", "Starlight Chronicles", "tt9912345"},
		MediaType:       domain.MediaTypeTV,
		Sites:           []*ResolvedSite{makeIssue259TestSite(1, "issue259-case1", "zh")},
		MaxPagesPerSite: 1,
		DisableFilter:   true,
		RequireSeason:   &s1,
		RequireEpisodes: []int{4, 5},
		ExpectedMedia:   issue259TestMedia(),
		Recognizer:      issue259StubRecognizer{},
	}, nil)

	if len(calledKeywords) != 2 || calledKeywords[0] != "星辰物语" || calledKeywords[1] != "Starlight Chronicles" {
		t.Fatalf("期望先搜中文再搜英文补齐 [4,5] 后早停跳过 tt9912345，实际请求顺序=%v", calledKeywords)
	}
	if len(items) != 5 {
		t.Fatalf("期望去重合并后包含 E01-E05 共 5 条结果，实际=%d", len(items))
	}
	seenEps := make(map[int]bool)
	for _, it := range items {
		if it.Parsed != nil && it.Parsed.BeginEpisode != nil {
			seenEps[*it.Parsed.BeginEpisode] = true
		}
	}
	for ep := 1; ep <= 5; ep++ {
		if !seenEps[ep] {
			t.Fatalf("合并结果缺少第 %d 集，已收录集=%v", ep, seenEps)
		}
	}
}

func TestIssue259_MultiKeywordEarlyStop_PartialAndSeasonPackCoverage(t *testing.T) {
	t.Run("partial_coverage_continues_until_all_missing_covered", func(t *testing.T) {
		var calledKeywords []string
		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&issue259FuncAdapter{
			name: "issue259-partial",
			fn: func(_ context.Context, _ *ResolvedSite, kw string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				calledKeywords = append(calledKeywords, kw)
				switch kw {
				case "星辰物语":
					return SpiderResult{
						PageSize: 50,
						Torrents: []domain.TorrentInfo{
							makeIssue259EpisodeTorrent(3, true),
							makeIssue259EpisodeTorrent(4, true),
						},
					}, nil
				case "Starlight Chronicles":
					return SpiderResult{
						PageSize: 50,
						Torrents: []domain.TorrentInfo{
							makeIssue259EpisodeTorrent(4, false),
							makeIssue259EpisodeTorrent(5, false),
						},
					}, nil
				default:
					return SpiderResult{PageSize: 50}, nil
				}
			},
		})

		engine := NewSearchEngine(spiders, nil)
		s1 := 1
		items := engine.Search(context.Background(), SearchRequest{
			Keywords:        []string{"星辰物语", "Starlight Chronicles", "tt9912345"},
			MediaType:       domain.MediaTypeTV,
			Sites:           []*ResolvedSite{makeIssue259TestSite(2, "issue259-partial", "zh")},
			MaxPagesPerSite: 1,
			DisableFilter:   true,
			RequireSeason:   &s1,
			RequireEpisodes: []int{4, 5},
			ExpectedMedia:   issue259TestMedia(),
			Recognizer:      issue259StubRecognizer{},
		}, nil)

		if len(calledKeywords) != 2 || calledKeywords[0] != "星辰物语" || calledKeywords[1] != "Starlight Chronicles" {
			t.Fatalf("中文仅覆盖 E04 仍缺 E05 时应继续搜英文补齐 E05 后早停，实际请求=%v", calledKeywords)
		}
		if len(items) != 3 {
			t.Fatalf("期望去重合并后包含 E03-E05 共 3 条，实际=%d", len(items))
		}
	})

	t.Run("season_pack_covers_all_missing_and_early_stops_immediately", func(t *testing.T) {
		var calledKeywords []string
		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&issue259FuncAdapter{
			name: "issue259-pack",
			fn: func(_ context.Context, _ *ResolvedSite, kw string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				calledKeywords = append(calledKeywords, kw)
				return SpiderResult{
					PageSize: 50,
					Torrents: []domain.TorrentInfo{
						{
							SiteDomain:  "site.example.com",
							SiteName:    "TestSite",
							Title:       "Starlight.Chronicles.S01.2026.1080p.WEB-DL.H265-TEST",
							Description: "星辰物语 第一季 全集",
							Enclosure:   "https://site.example.com/download.php?id=20001",
							InfoHash:    "2222222222222222222222222222222222222001",
							Seeders:     120,
						},
					},
				}, nil
			},
		})

		engine := NewSearchEngine(spiders, nil)
		s1 := 1
		items := engine.Search(context.Background(), SearchRequest{
			Keywords:        []string{"星辰物语", "Starlight Chronicles", "tt9912345"},
			MediaType:       domain.MediaTypeTV,
			Sites:           []*ResolvedSite{makeIssue259TestSite(3, "issue259-pack", "zh")},
			MaxPagesPerSite: 1,
			DisableFilter:   true,
			RequireSeason:   &s1,
			RequireEpisodes: []int{4, 5},
			ExpectedMedia:   issue259TestMedia(),
			Recognizer:      issue259StubRecognizer{},
		}, nil)

		if len(calledKeywords) != 1 || calledKeywords[0] != "星辰物语" {
			t.Fatalf("首词命中整季包覆盖全部缺失集时应立刻早停，实际请求=%v", calledKeywords)
		}
		if len(items) != 1 {
			t.Fatalf("期望返回 1 条整季包结果，实际=%d", len(items))
		}
	})

	t.Run("punctuation_fallback_skipped_when_base_keyword_already_hit", func(t *testing.T) {
		var calledKeywords []string
		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&issue259FuncAdapter{
			name: "issue259-punct",
			fn: func(_ context.Context, _ *ResolvedSite, kw string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				calledKeywords = append(calledKeywords, kw)
				switch kw {
				case "星辰：物语":
					return SpiderResult{
						PageSize: 50,
						Torrents: []domain.TorrentInfo{makeIssue259EpisodeTorrent(1, true)},
					}, nil
				case "Starlight: Chronicles":
					return SpiderResult{
						PageSize: 50,
						Torrents: []domain.TorrentInfo{makeIssue259EpisodeTorrent(4, false)},
					}, nil
				default:
					return SpiderResult{PageSize: 50}, nil
				}
			},
		})

		engine := NewSearchEngine(spiders, nil)
		s1 := 1
		_ = engine.Search(context.Background(), SearchRequest{
			Keywords:        []string{"星辰：物语", "Starlight: Chronicles", "星辰 物语", "Starlight Chronicles", "tt9912345"},
			MediaType:       domain.MediaTypeTV,
			Sites:           []*ResolvedSite{makeIssue259TestSite(4, "issue259-punct", "zh")},
			MaxPagesPerSite: 1,
			DisableFilter:   true,
			RequireSeason:   &s1,
			RequireEpisodes: []int{4, 5},
			ExpectedMedia:   issue259TestMedia(),
			Recognizer:      issue259StubRecognizer{},
		}, nil)

		// 仍缺 E05 所以会搜到 tt9912345，但两个已有合格命中的去标点衍生变体必须被跳过
		want := []string{"星辰：物语", "Starlight: Chronicles", "tt9912345"}
		if len(calledKeywords) != len(want) {
			t.Fatalf("已命中原词的去标点变体应跳过，期望请求=%v，实际=%v", want, calledKeywords)
		}
		for i := range want {
			if calledKeywords[i] != want[i] {
				t.Fatalf("请求顺序异常：期望=%v，实际=%v", want, calledKeywords)
			}
		}
	})
}

func TestIssue259_MultiKeywordEarlyStop_ManualTVMediaCrossLangMerge(t *testing.T) {
	var calledKeywords []string
	spiders := NewSpiderRegistry(nil, nil)
	spiders.register(&issue259FuncAdapter{
		name: "issue259-manual-tv",
		fn: func(_ context.Context, _ *ResolvedSite, kw string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
			calledKeywords = append(calledKeywords, kw)
			switch kw {
			case "星辰：物语":
				return SpiderResult{
					PageSize: 50,
					Torrents: []domain.TorrentInfo{
						makeIssue259EpisodeTorrent(1, true),
						makeIssue259EpisodeTorrent(2, true),
						makeIssue259EpisodeTorrent(3, true),
					},
				}, nil
			case "Starlight: Chronicles":
				return SpiderResult{
					PageSize: 50,
					Torrents: []domain.TorrentInfo{
						makeIssue259EpisodeTorrent(2, false),
						makeIssue259EpisodeTorrent(4, false),
						makeIssue259EpisodeTorrent(5, false),
					},
				}, nil
			default:
				return SpiderResult{PageSize: 50}, nil
			}
		},
	})

	engine := NewSearchEngine(spiders, nil)
	items := engine.Search(context.Background(), SearchRequest{
		Keywords:        []string{"星辰：物语", "Starlight: Chronicles", "tt9912345", "星辰 物语", "Starlight Chronicles"},
		MediaType:       domain.MediaTypeTV,
		Sites:           []*ResolvedSite{makeIssue259TestSite(5, "issue259-manual-tv", "zh")},
		MaxPagesPerSite: 1,
		DisableFilter:   true,
		ExpectedMedia:   issue259TestMedia(),
		Recognizer:      issue259StubRecognizer{},
	}, nil)

	if len(calledKeywords) != 2 || calledKeywords[0] != "星辰：物语" || calledKeywords[1] != "Starlight: Chronicles" {
		t.Fatalf("手动剧集媒体搜索应合并中英双主词后立即早停跳过 IMDb 与去标点变体，实际请求=%v", calledKeywords)
	}
	if len(items) != 5 {
		t.Fatalf("期望去重合并后包含 E01-E05 共 5 条，实际=%d", len(items))
	}
}

type issue259RemapHook struct{}

func (issue259RemapHook) InvokeEpisodeRemap(_ context.Context, in domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
	var results []domain.EpisodeRemapItemResult
	for _, it := range in.Items {
		switch {
		case strings.Contains(it.Title, "S01E13"):
			s2, e1 := 2, 1
			results = append(results, domain.EpisodeRemapItemResult{
				Index: it.Index, Updated: true, Source: "RemapTest", BeginSeason: &s2, BeginEpisode: &e1,
			})
		case strings.Contains(it.Title, "S01E16"):
			results = append(results, domain.EpisodeRemapItemResult{
				Index:   it.Index,
				Updated: true,
				Source:  "RemapTest",
				Segments: []domain.EpisodeRemapSegment{
					{Season: 2, Episodes: []int{4}},
				},
			})
		case strings.Contains(it.Title, "S01E17"):
			results = append(results, domain.EpisodeRemapItemResult{
				Index:   it.Index,
				Updated: true,
				Source:  "RemapTest",
				Segments: []domain.EpisodeRemapSegment{
					{Season: 2, Episodes: []int{5}},
				},
			})
		}
	}
	return domain.EpisodeRemapHookResult{Results: results}
}

func TestIssue259_MultiKeywordEarlyStop_GuardrailsAndEpisodeRemap(t *testing.T) {
	t.Run("bare_search_and_movie_search_keep_first_hit_early_stop", func(t *testing.T) {
		var bareHits atomic.Int32
		var movieHits atomic.Int32
		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&issue259FuncAdapter{
			name: "issue259-bare",
			fn: func(_ context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				bareHits.Add(1)
				return SpiderResult{
					PageSize: 50,
					Torrents: []domain.TorrentInfo{makeIssue259EpisodeTorrent(1, true)},
				}, nil
			},
		})
		spiders.register(&issue259FuncAdapter{
			name: "issue259-movie",
			fn: func(_ context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				movieHits.Add(1)
				return SpiderResult{
					PageSize: 50,
					Torrents: []domain.TorrentInfo{
						{
							SiteDomain:  "site.example.com",
							SiteName:    "TestSite",
							Title:       "Starlight.Chronicles.2026.2160p.WEB-DL.H265-TEST",
							Description: "星辰物语 剧场版",
							Enclosure:   "https://site.example.com/download.php?id=30001",
							InfoHash:    "3333333333333333333333333333333333333001",
							Seeders:     90,
						},
					},
				}, nil
			},
		})

		engine := NewSearchEngine(spiders, nil)
		_ = engine.Search(context.Background(), SearchRequest{
			Keywords:        []string{"星辰物语", "Starlight Chronicles"},
			MediaType:       domain.MediaTypeTV,
			Sites:           []*ResolvedSite{makeIssue259TestSite(6, "issue259-bare", "zh")},
			MaxPagesPerSite: 1,
			DisableFilter:   true,
			Recognizer:      issue259StubRecognizer{},
		}, nil)
		if got := bareHits.Load(); got != 1 {
			t.Fatalf("无 ExpectedMedia 的裸搜索必须保持首词命中即早停，期望 1 次，实际=%d", got)
		}

		_ = engine.Search(context.Background(), SearchRequest{
			Keywords:        []string{"星辰物语", "Starlight Chronicles", "tt9912345"},
			MediaType:       domain.MediaTypeMovie,
			Sites:           []*ResolvedSite{makeIssue259TestSite(7, "issue259-movie", "zh")},
			MaxPagesPerSite: 1,
			DisableFilter:   true,
			ExpectedMedia: &domain.MediaInfo{
				Type:    domain.MediaTypeMovie,
				Title:   "星辰物语",
				EnTitle: "Starlight Chronicles",
				Year:    "2026",
			},
			Recognizer: issue259StubRecognizer{},
		}, nil)
		if got := movieHits.Load(); got != 1 {
			t.Fatalf("电影搜索必须保持首词命中即早停，期望 1 次，实际=%d", got)
		}
	})

	t.Run("rate_limit_429_and_timeout_still_break_kwloop_immediately", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{name: "http_429", err: errors.New("HTTP 429 Too Many Requests")},
			{name: "timeout", err: context.DeadlineExceeded},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var hits atomic.Int32
				schema := "issue259-err-" + tc.name
				spiders := NewSpiderRegistry(nil, nil)
				spiders.register(&issue259FuncAdapter{
					name: schema,
					fn: func(_ context.Context, _ *ResolvedSite, _ string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
						hits.Add(1)
						return SpiderResult{}, tc.err
					},
				})
				engine := NewSearchEngine(spiders, nil)
				s1 := 1
				_ = engine.Search(context.Background(), SearchRequest{
					Keywords:        []string{"星辰物语", "Starlight Chronicles", "tt9912345"},
					MediaType:       domain.MediaTypeTV,
					Sites:           []*ResolvedSite{makeIssue259TestSite(8, schema, "zh")},
					MaxPagesPerSite: 1,
					DisableFilter:   true,
					RequireSeason:   &s1,
					RequireEpisodes: []int{4, 5},
					ExpectedMedia:   issue259TestMedia(),
					Recognizer:      issue259StubRecognizer{},
				}, nil)
				if got := hits.Load(); got != 1 {
					t.Fatalf("%s 必须立即中断 kwLoop，期望请求 1 次，实际=%d", tc.name, got)
				}
			})
		}
	})

	t.Run("remapped_season_episodes_drives_coverage_and_early_stop", func(t *testing.T) {
		var calledKeywords []string
		spiders := NewSpiderRegistry(nil, nil)
		spiders.register(&issue259FuncAdapter{
			name: "issue259-remap",
			fn: func(_ context.Context, _ *ResolvedSite, kw string, _ domain.MediaType, _ string, _ int) (SpiderResult, error) {
				calledKeywords = append(calledKeywords, kw)
				switch kw {
				case "星辰物语":
					// 原始 S01E13 -> remap 为 S02E01（不覆盖缺失集 [4,5]）
					return SpiderResult{
						PageSize: 50,
						Torrents: []domain.TorrentInfo{makeIssue259EpisodeTorrent(13, true)},
					}, nil
				case "Starlight Chronicles":
					// 原始 S01E16/S01E17 -> remap 为 S02E04/S02E05（完整覆盖缺失集 [4,5]）
					return SpiderResult{
						PageSize: 50,
						Torrents: []domain.TorrentInfo{
							makeIssue259EpisodeTorrent(16, false),
							makeIssue259EpisodeTorrent(17, false),
						},
					}, nil
				default:
					return SpiderResult{PageSize: 50}, nil
				}
			},
		})

		engine := NewSearchEngine(spiders, nil)
		s2 := 2
		items := engine.Search(context.Background(), SearchRequest{
			Keywords:         []string{"星辰物语", "Starlight Chronicles", "tt9912345"},
			MediaType:        domain.MediaTypeTV,
			Sites:            []*ResolvedSite{makeIssue259TestSite(9, "issue259-remap", "zh")},
			MaxPagesPerSite:  1,
			DisableFilter:    true,
			RequireSeason:    &s2,
			RequireEpisodes:  []int{4, 5},
			ExpectedMedia:    issue259TestMedia(),
			Recognizer:       issue259StubRecognizer{},
			EpisodeRemapHook: issue259RemapHook{},
		}, nil)

		if len(calledKeywords) != 2 || calledKeywords[0] != "星辰物语" || calledKeywords[1] != "Starlight Chronicles" {
			t.Fatalf("remap 后 S02E01 未覆盖 [4,5] 应继续搜英文，覆盖 S02E04/E05 后应立即早停，实际请求=%v", calledKeywords)
		}
		if len(items) != 3 {
			t.Fatalf("期望留存 3 条 remap 后属于 S02 的结果，实际=%d", len(items))
		}
	})
}
