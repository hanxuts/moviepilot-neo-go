package pluginhost

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func parseTMDBRawPath(parts []string) (resource string, id, season, episode int, err error) {
	if len(parts) < 3 || parts[len(parts)-1] != "raw" { err = fmt.Errorf("invalid raw TMDB path"); return }
	id, err = strconv.Atoi(parts[1]); if err != nil || id <= 0 { err = fmt.Errorf("invalid TMDB ID"); return }
	resource = parts[0]
	switch {
	case len(parts) == 3 && (resource == "tv" || resource == "movie"):
	case len(parts) == 5 && resource == "tv" && parts[2] == "season":
		resource = "season"; season, err = strconv.Atoi(parts[3])
	case len(parts) == 7 && resource == "tv" && parts[2] == "season" && parts[4] == "episode":
		resource = "episode"; season, err = strconv.Atoi(parts[3]); if err == nil { episode, err = strconv.Atoi(parts[5]) }
		if episode <= 0 { err = fmt.Errorf("invalid episode") }
	default: err = fmt.Errorf("invalid raw TMDB path")
	}
	if season < 0 { err = fmt.Errorf("invalid season") }
	return
}

func (m *Manager) handleTMDBRaw(w http.ResponseWriter, r *http.Request, parts []string) {
	if r.Method != http.MethodGet { writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Message: "method not allowed"}); return }
	resource, id, season, episode, err := parseTMDBRawPath(parts)
	if err != nil { writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Message: err.Error()}); return }
	gw, ok := m.caps.Metadata.(TMDBRawGateway)
	if !ok { writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Message: "原始 TMDB 元数据网关未配置"}); return }
	ctx, cancel := context.WithTimeout(domain.WithMetadataHookBypass(r.Context()), MetadataHookTimeout); defer cancel()
	data, err := gw.GetTMDBRaw(ctx, resource, id, season, episode)
	if err != nil { writeBridgeJSON(w, http.StatusBadGateway, pluginsdk.APIResponse{Message: err.Error()}); return }
	writeBridgeJSON(w, http.StatusOK, data)
}

func (m *Manager) handleTVDBReference(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
	if r.Method != http.MethodGet { writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Message: "method not allowed"}); return }
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/host/v1/metadata/tvdb/"), "/")
	if len(parts) != 2 || parts[1] != "reference" { writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Message: "invalid TVDB reference path"}); return }
	id, err := strconv.Atoi(parts[0]); if err != nil || id <= 0 { writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Message: "invalid TVDB ID"}); return }
	gw, ok := m.caps.Metadata.(TVDBReferenceGateway)
	if !ok { writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Message: "TVDB reference unavailable: host provider not configured"}); return }
	ctx, cancel := context.WithTimeout(r.Context(), MetadataHookTimeout); defer cancel()
	data, err := gw.GetTVDBReference(ctx, id)
	if err != nil { writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Message: err.Error()}); return }
	writeBridgeJSON(w, http.StatusOK, data)
}

func (m *Manager) handleBangumiReference(w http.ResponseWriter, r *http.Request, _ *managedPlugin) {
	if r.Method != http.MethodGet { writeBridgeJSON(w, http.StatusMethodNotAllowed, pluginsdk.APIResponse{Message: "method not allowed"}); return }
	title := strings.TrimSpace(r.URL.Query().Get("title"))
	if title == "" || len(title) > 1024 { writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Message: "invalid Bangumi title"}); return }
	gw, ok := m.caps.Metadata.(BangumiReferenceGateway)
	if !ok { writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Message: "Bangumi reference unavailable: host provider not configured"}); return }
	ctx, cancel := context.WithTimeout(r.Context(), MetadataHookTimeout); defer cancel()
	data, err := gw.GetBangumiReference(ctx, title)
	if err != nil { writeBridgeJSON(w, http.StatusBadGateway, pluginsdk.APIResponse{Message: err.Error()}); return }
	writeBridgeJSON(w, http.StatusOK, data)
}
