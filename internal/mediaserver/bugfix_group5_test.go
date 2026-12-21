package mediaserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBug199_EmbyPresenceFallback500ReturnsErrorAndQueriedAnyFalse 验证 TMDB 未命中后 SearchTerm 回退遇到 HTTP 500 必须返回错误且 QueriedAny=false。
func TestBug199_EmbyPresenceFallback500ReturnsErrorAndQueriedAnyFalse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"Id": "u1", "Name": "admin"}})
		case "/emby/Users/u1/Items":
			if r.URL.Query().Get("AnyProviderIdEquals") != "" {
				_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
				return
			}
			if r.URL.Query().Get("SearchTerm") != "" {
				http.Error(w, "emby internal error", http.StatusInternalServerError)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Items": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cli := NewEmbyClient(ServerConfig{
		Name:    "emby-test",
		Type:    ServerTypeEmby,
		Host:    srv.URL,
		APIKey:  "k",
		Enabled: true,
	})

	pres, err := cli.FindMediaPresence(context.Background(), domain.MediaTypeMovie, 157336, "", "Interstellar", "2014")
	if err == nil {
		t.Fatalf("SearchTerm 回退返回 HTTP 500 时必须返回错误，实际 err=nil pres=%+v", pres)
	}
	if pres.QueriedAny {
		t.Fatalf("回退失败时 QueriedAny 必须为 false，实际=%+v", pres)
	}
}
