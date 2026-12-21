package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestHunt06_MCPMediaSearchZeroHitVsUpstreamError(t *testing.T) {
	var (
		mu         sync.Mutex
		tmdbStatus = http.StatusOK
	)

	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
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

	eng := metainfo.NewEngine(metainfo.ParseOptions{})
	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{
		BaseURL:       tmdbSrv.URL,
		APIKeyOrToken: "test-key",
	})
	agg := metadata.NewAggregator(metadata.AggregatorConfig{TMDB: tmdbCli})
	mc := chain.NewMediaChain(eng, chain.NewMetadataAggregatorAdapter(agg, tmdbCli))
	backend := api.NewMCPBackend(api.Dependencies{
		MediaChain: mc,
		Metadata:   agg,
		Recognizer: eng,
	})
	mcpSrv := mcp.NewServer(mcp.NewAuthenticator(mcp.AuthConfig{
		APITokenProvider: func() string { return "test-mcp-token" },
	}), backend)

	callRaw := func(title string) (isError bool, rawBody string, structured map[string]any) {
		payload, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "media_search",
				"arguments": map[string]any{"title": title},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/mcp", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer test-mcp-token")
		rr := httptest.NewRecorder()
		mcpSrv.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("MCP HTTP=%d body=%s", rr.Code, rr.Body.String())
		}
		var rpcResp struct {
			Result struct {
				IsError           bool           `json:"isError"`
				StructuredContent map[string]any `json:"structuredContent"`
			} `json:"result"`
			Error any `json:"error"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &rpcResp); err != nil {
			t.Fatalf("解析 MCP JSON 失败: %v body=%s", err, rr.Body.String())
		}
		if rpcResp.Error != nil {
			t.Fatalf("MCP 返回协议层错误: %v", rpcResp.Error)
		}
		return rpcResp.Result.IsError, rr.Body.String(), rpcResp.Result.StructuredContent
	}

	// 1. 缺省 source 零命中且无上游错误 -> isError: false 且返回空结果列表，严禁透出 map[] 错误
	isErr, rawBody, sc := callRaw("CompletelyUnknownMovieXYZ999")
	if isErr {
		t.Fatalf("缺省 source 零命中且无上游报错时必须返回 isError=false，实际 body=%s", rawBody)
	}
	if strings.Contains(rawBody, "map[]") {
		t.Fatalf("零命中响应不得包含原始 map[] 错误文本，实际 body=%s", rawBody)
	}
	results, ok := sc["results"].([]any)
	if !ok || len(results) != 0 {
		t.Fatalf("零命中应返回空 results 列表，实际=%+v body=%s", sc, rawBody)
	}

	// 2. 上游 TMDB 真实 500 故障 -> 仍返回 isError: true
	mu.Lock()
	tmdbStatus = http.StatusInternalServerError
	mu.Unlock()
	isErr, rawBody, _ = callRaw("UpstreamBrokenMovieXYZ999")
	if !isErr {
		t.Fatalf("真实上游 500 报错时 MCP media_search 必须返回 isError=true，实际 body=%s", rawBody)
	}
}
