package pluginhost_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestServeAssetIndexHTMLPreservesURLAndHTTPStreaming(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := filepath.Join(root, "plugins", "IndexPanel", "ui")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `api_version: 1
runtime: binary
id: IndexPanel
name: IndexPanel
version: 1.0.0
binary: bin/dummy
permissions:
  - ui:esm
ui:
  mode: esm
  mount_protocol: iframe
  iframe_entry: ui/index.html
`
	if err := os.WriteFile(filepath.Join(dir, "..", "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	const content = "<!doctype html><title>Plugin panel</title>"
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr, err := pluginhost.NewManager(pluginhost.Config{PluginsDir: filepath.Join(root, "plugins"), ConfigDir: root}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)
	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.UpdatePluginGrants(ctx, "IndexPanel", []string{pluginsdk.PermUIESM}, "admin"); err != nil {
		t.Fatal(err)
	}
	const url = "/api/v1/plugin/assets/IndexPanel/ui/index.html?v=1.0.0"
	serve := func(method string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, url, nil)
		for name, value := range headers {
			req.Header.Set(name, value)
		}
		rec := httptest.NewRecorder()
		mgr.ServeAsset(rec, req, "IndexPanel", "ui/index.html")
		return rec
	}
	first := serve(http.MethodGet, nil)
	if first.Code != http.StatusOK || first.Body.String() != content || first.Header().Get("Location") != "" {
		t.Fatalf("index.html must be served directly: status=%d location=%q body=%q", first.Code, first.Header().Get("Location"), first.Body.String())
	}
	etag := first.Header().Get("ETag")
	modified := first.Header().Get("Last-Modified")
	if etag == "" || modified == "" {
		t.Fatalf("missing cache validators: %v", first.Header())
	}
	for _, tc := range []struct {
		name, method string
		headers      map[string]string
		status       int
		body         string
	}{
		{"head", http.MethodHead, nil, http.StatusOK, ""},
		{"etag", http.MethodGet, map[string]string{"If-None-Match": etag}, http.StatusNotModified, ""},
		{"etag-list", http.MethodGet, map[string]string{"If-None-Match": `"other", ` + etag}, http.StatusNotModified, ""},
		{"modified", http.MethodGet, map[string]string{"If-Modified-Since": modified}, http.StatusNotModified, ""},
		{"range", http.MethodGet, map[string]string{"Range": "bytes=0-8"}, http.StatusPartialContent, content[:9]},
		{"if-range", http.MethodGet, map[string]string{"Range": "bytes=0-8", "If-Range": modified}, http.StatusPartialContent, content[:9]},
		{"stale-if-range", http.MethodGet, map[string]string{"Range": "bytes=0-8", "If-Range": `"stale"`}, http.StatusOK, content},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := serve(tc.method, tc.headers)
			if rec.Code != tc.status || rec.Body.String() != tc.body {
				t.Fatalf("status=%d body=%q; want %d %q", rec.Code, rec.Body.String(), tc.status, tc.body)
			}
			if rec.Header().Get("Content-Security-Policy") != "sandbox allow-scripts allow-forms" ||
				rec.Header().Get("Content-Disposition") != "inline" || rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
				rec.Header().Get("ETag") != etag || rec.Header().Get("Cache-Control") != "private, max-age=31536000, immutable" || rec.Header().Get("Location") != "" {
				t.Fatalf("asset security/cache headers changed: %v", rec.Header())
			}
			if tc.status == http.StatusPartialContent && rec.Header().Get("Content-Range") != "bytes 0-8/"+strconv.Itoa(len(content)) {
				t.Fatalf("invalid Content-Range: %v", rec.Header())
			}
			if tc.method == http.MethodHead && rec.Header().Get("Content-Length") != strconv.Itoa(len(content)) {
				t.Fatalf("HEAD lost content length: %v", rec.Header())
			}
		})
	}
}
