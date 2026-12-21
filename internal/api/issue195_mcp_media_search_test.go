package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type issue195SearchCall struct {
	Keyword string
	Type    domain.MediaType
	Page    int
}

type issue195RecordingMetaGW struct {
	mu          sync.Mutex
	searchCalls []issue195SearchCall
	recogResult *domain.MediaInfo
	recogErr    error
	searchFn    func(keyword string, mtype domain.MediaType, page int) ([]domain.MediaInfo, error)
}

func (g *issue195RecordingMetaGW) SearchMedia(_ context.Context, keyword string, mtype domain.MediaType, page int) ([]domain.MediaInfo, error) {
	g.mu.Lock()
	g.searchCalls = append(g.searchCalls, issue195SearchCall{Keyword: keyword, Type: mtype, Page: page})
	fn := g.searchFn
	g.mu.Unlock()
	if fn != nil {
		return fn(keyword, mtype, page)
	}
	return nil, nil
}

func (g *issue195RecordingMetaGW) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.recogResult, g.recogErr
}

func (g *issue195RecordingMetaGW) GetMediaDetail(_ context.Context, _, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	return nil, nil
}

func (g *issue195RecordingMetaGW) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}

func (g *issue195RecordingMetaGW) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}

func (g *issue195RecordingMetaGW) Discover(_ context.Context, _, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func (g *issue195RecordingMetaGW) calls() []issue195SearchCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]issue195SearchCall(nil), g.searchCalls...)
}

type issue195APISlogCapture struct {
	mu    sync.Mutex
	warns []string
}

func (h *issue195APISlogCapture) Enabled(_ context.Context, _ slog.Level) bool { return true }
func (h *issue195APISlogCapture) Handle(_ context.Context, r slog.Record) error {
	if r.Level >= slog.LevelWarn {
		h.mu.Lock()
		h.warns = append(h.warns, r.Message)
		h.mu.Unlock()
	}
	return nil
}
func (h *issue195APISlogCapture) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *issue195APISlogCapture) WithGroup(_ string) slog.Handler      { return h }
func (h *issue195APISlogCapture) snapshot() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.warns...)
}
func (h *issue195APISlogCapture) reset() {
	h.mu.Lock()
	h.warns = nil
	h.mu.Unlock()
}

func callMCPMediaSearch(t *testing.T, srv *mcp.Server, arguments map[string]any) map[string]any {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "media_search",
			"arguments": arguments,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer test-mcp-token")
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("MCP media_search HTTP=%d body=%s", rr.Code, rr.Body.String())
	}
	var rpcResp struct {
		Result struct {
			IsError           bool           `json:"isError"`
			StructuredContent map[string]any `json:"structuredContent"`
		} `json:"result"`
		Error any `json:"error"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &rpcResp); err != nil {
		t.Fatalf("解析 MCP 响应失败: %v body=%s", err, rr.Body.String())
	}
	if rpcResp.Error != nil || rpcResp.Result.IsError {
		t.Fatalf("MCP media_search 返回错误: err=%v body=%s", rpcResp.Error, rr.Body.String())
	}
	return rpcResp.Result.StructuredContent
}

func TestIssue195_MCPMediaSearch_ParsedTitleTypeAndMerge(t *testing.T) {
	ctx := context.Background()
	eng := metainfo.NewEngine(metainfo.ParseOptions{})

	t.Run("发布名使用解析后片名与推断类型并去重合并识别TMDB条目", func(t *testing.T) {
		gw := &issue195RecordingMetaGW{
			recogResult: &domain.MediaInfo{
				Source: "tmdb",
				Type:   domain.MediaTypeTV,
				Title:  "Example Show",
				Year:   "2024",
				TMDBID: 55001,
			},
			searchFn: func(keyword string, mtype domain.MediaType, page int) ([]domain.MediaInfo, error) {
				// 构造 12 条结果（含 1 条与识别条目重复的 (TV, 55001) 与 1 条同 TMDBID 的电影版）验证去重与 10 条 limit
				res := []domain.MediaInfo{
					{Source: "tmdb", Type: domain.MediaTypeTV, Title: "Example Show Spin-off", Year: "2024", TMDBID: 55002},
					{Source: "tmdb", Type: domain.MediaTypeTV, Title: "Example Show", Year: "2024", TMDBID: 55001},
					{Source: "tmdb", Type: domain.MediaTypeMovie, Title: "Example Show Movie", Year: "2024", TMDBID: 55001},
				}
				for i := 3; i <= 11; i++ {
					res = append(res, domain.MediaInfo{
						Source: "tmdb",
						Type:   domain.MediaTypeTV,
						Title:  fmt.Sprintf("Example Show Extra %d", i),
						Year:   "2024",
						TMDBID: 55000 + i,
					})
				}
				return res, nil
			},
		}
		mc := chain.NewMediaChain(eng, gw)
		backend := api.NewMCPBackend(api.Dependencies{MediaChain: mc, Recognizer: eng})

		releaseName := "Example.Show.S01E01.2024.2160p.WEB-DL.H265-GROUP"
		parsed, items, err := backend.Media.Search(ctx, releaseName, "")
		if err != nil {
			t.Fatalf("Search 失败: %v", err)
		}
		if parsed == nil || parsed.Title != "Example Show" || parsed.Type != domain.MediaTypeTV {
			t.Fatalf("NeoLex 解析异常: %+v", parsed)
		}
		calls := gw.calls()
		if len(calls) != 1 {
			t.Fatalf("期望调用 SearchMedia 1 次，实际=%+v", calls)
		}
		if calls[0].Keyword != "Example Show" {
			t.Fatalf("下游 SearchMedia 应收到解析后干净片名 Example Show，实际=%q", calls[0].Keyword)
		}
		if calls[0].Type != domain.MediaTypeTV {
			t.Fatalf("下游 SearchMedia 应收到推断类型 电视剧，实际=%q", calls[0].Type)
		}
		// 识别命中的 (TV, 55001) 应在首位，且不重复，同时同 TMDBID 的电影版不误删
		if len(items) < 3 || items[0].TMDBID != 55001 || items[0].Type != domain.MediaTypeTV {
			t.Fatalf("识别命中的 TMDB 条目应置于首位，实际=%+v", items)
		}
		tv55001Count := 0
		movie55001Count := 0
		for _, it := range items {
			if it.TMDBID == 55001 && it.Type == domain.MediaTypeTV {
				tv55001Count++
			}
			if it.TMDBID == 55001 && it.Type == domain.MediaTypeMovie {
				movie55001Count++
			}
		}
		if tv55001Count != 1 || movie55001Count != 1 {
			t.Fatalf("按 (Type, TMDBID) 去重异常: tv55001=%d movie55001=%d", tv55001Count, movie55001Count)
		}

		// 经 MCP Server 调用验证遵循 limit=10 且首位仍为识别命中条目
		mcpSrv := mcp.NewServer(mcp.NewAuthenticator(mcp.AuthConfig{
			APITokenProvider: func() string { return "test-mcp-token" },
		}), backend)
		sc := callMCPMediaSearch(t, mcpSrv, map[string]any{"title": releaseName})
		results, _ := sc["results"].([]any)
		if len(results) != 10 {
			t.Fatalf("MCP media_search 应遵循 10 条上限，实际=%d", len(results))
		}
		first, _ := results[0].(map[string]any)
		if int(first["tmdb_id"].(float64)) != 55001 {
			t.Fatalf("MCP media_search 首位应为识别命中条目 55001，实际=%+v", first)
		}
	})

	t.Run("显式media_type优先于解析类型且不合并类型冲突的识别结果", func(t *testing.T) {
		gw := &issue195RecordingMetaGW{
			recogResult: &domain.MediaInfo{
				Source: "tmdb",
				Type:   domain.MediaTypeTV,
				Title:  "Example Show",
				TMDBID: 66001,
			},
			searchFn: func(keyword string, mtype domain.MediaType, page int) ([]domain.MediaInfo, error) {
				return []domain.MediaInfo{
					{Source: "tmdb", Type: domain.MediaTypeMovie, Title: "Example Show The Movie", Year: "2024", TMDBID: 66002},
				}, nil
			},
		}
		mc := chain.NewMediaChain(eng, gw)
		backend := api.NewMCPBackend(api.Dependencies{MediaChain: mc, Recognizer: eng})
		mcpSrv := mcp.NewServer(mcp.NewAuthenticator(mcp.AuthConfig{
			APITokenProvider: func() string { return "test-mcp-token" },
		}), backend)

		sc := callMCPMediaSearch(t, mcpSrv, map[string]any{
			"title":      "Example.Show.S01E01.2024.1080p.WEB-DL.H265-GROUP",
			"media_type": "movie",
		})
		calls := gw.calls()
		if len(calls) != 1 || calls[0].Keyword != "Example Show" || calls[0].Type != domain.MediaTypeMovie {
			t.Fatalf("显式传 media_type=movie 应透传 电影，实际=%+v", calls)
		}
		results, _ := sc["results"].([]any)
		if len(results) != 1 {
			t.Fatalf("类型冲突的 TV 识别结果不应被合并进 movie 搜索结果，实际=%+v", results)
		}
		first, _ := results[0].(map[string]any)
		if int(first["tmdb_id"].(float64)) != 66002 {
			t.Fatalf("应仅返回 movie 搜索结果 66002，实际=%+v", first)
		}
	})

	t.Run("普通片名输入零退化", func(t *testing.T) {
		gw := &issue195RecordingMetaGW{
			searchFn: func(keyword string, mtype domain.MediaType, page int) ([]domain.MediaInfo, error) {
				return []domain.MediaInfo{
					{Source: "tmdb", Type: domain.MediaTypeMovie, Title: "Alpha Story", Year: "2022", TMDBID: 77001},
					{Source: "tmdb", Type: domain.MediaTypeTV, Title: "Alpha Story", Year: "2024", TMDBID: 77002},
				}, nil
			},
		}
		mc := chain.NewMediaChain(eng, gw)
		backend := api.NewMCPBackend(api.Dependencies{MediaChain: mc, Recognizer: eng})

		_, items, err := backend.Media.Search(ctx, "Alpha Story", "")
		if err != nil {
			t.Fatalf("普通片名搜索失败: %v", err)
		}
		calls := gw.calls()
		if len(calls) != 1 || calls[0].Keyword != "Alpha Story" || calls[0].Type != domain.MediaTypeUnknown {
			t.Fatalf("普通片名应保持原词与未知类型避免丢失同名电影/剧集，实际=%+v", calls)
		}
		if len(items) != 2 {
			t.Fatalf("期望返回 2 条候选，实际=%d", len(items))
		}
	})

	t.Run("端到端MCP搜索预期未命中0条WARN且真实错误保留WARN", func(t *testing.T) {
		capture := &issue195APISlogCapture{}
		var tmdbStatus int
		var mu sync.Mutex
		tmdbStatus = http.StatusOK

		tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			st := tmdbStatus
			mu.Unlock()
			if st != http.StatusOK {
				w.WriteHeader(st)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"results":[]}`))
		}))
		defer tmdbSrv.Close()

		tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{BaseURL: tmdbSrv.URL, APIKeyOrToken: "test-key"})
		agg := metadata.NewAggregator(metadata.AggregatorConfig{
			TMDB:   tmdbCli,
			Logger: slog.New(capture),
		})
		mc := chain.NewMediaChain(eng, chain.NewMetadataAggregatorAdapter(agg, tmdbCli))
		backend := api.NewMCPBackend(api.Dependencies{
			MediaChain: mc,
			Metadata:   agg,
			Recognizer: eng,
		})

		// 1. 预期未命中：识别阶段 + 搜索阶段均启用 SearchMode，0 条 WARN
		_, _, _ = backend.Media.Search(ctx, "Ghost.Series.S01E01.2024.1080p.WEB-DL.H265-GROUP", "")
		if warns := capture.snapshot(); len(warns) != 0 {
			t.Fatalf("端到端 MCP media_search 预期未命中不应输出 WARN，实际=%v", warns)
		}

		// 2. 真实上游 429 故障：必须保留 WARN
		capture.reset()
		mu.Lock()
		tmdbStatus = http.StatusTooManyRequests
		mu.Unlock()
		_, _, _ = backend.Media.Search(ctx, "Broken.Series.S01E01.2024.1080p.WEB-DL.H265-GROUP", "")
		warns := capture.snapshot()
		if len(warns) == 0 {
			t.Fatalf("端到端 MCP media_search 遇真实 429 故障必须输出 WARN")
		}
		foundMetaWarn := false
		for _, msg := range warns {
			if strings.Contains(msg, "元数据多源识别失败") {
				foundMetaWarn = true
				break
			}
		}
		if !foundMetaWarn {
			t.Fatalf("期望捕获元数据多源识别失败 WARN，实际=%v", warns)
		}
	})
}
