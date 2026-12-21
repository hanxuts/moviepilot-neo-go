package pluginhost

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestOfficialRegistryVerifiedDiskCacheFallback(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubHex := hex.EncodeToString(pub)

	idx := pluginsdk.RegistryIndex{
		SchemaVersion: 1,
		Name:          "MoviePilot 官方插件源",
		UpdatedAt:     "2026-12-20T18:00:00Z",
		Plugins: []pluginsdk.RegistryPlugin{
			{
				ID:         "IndependentPlugin",
				Name:       "独立发版新插件",
				Version:    "1.2.3",
				APIVersion: pluginsdk.CurrentAPIVersion,
				Runtime:    pluginsdk.RuntimeBinary,
				Artifacts: map[string]pluginsdk.RegistryArtifact{
					"linux/amd64": {URL: "https://example.com/p.tar.gz", SHA256: "0000000000000000000000000000000000000000000000000000000000000000"},
				},
			},
		},
	}
	rawJSON, err := json.Marshal(idx)
	if err != nil {
		t.Fatal(err)
	}
	rawSig := []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, rawJSON)) + "\n")

	var mode atomic.Int32 // 0=online, 1=502 offline, 2=HTTP 200 HTML captive portal
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 1:
			w.WriteHeader(http.StatusBadGateway)
			return
		case 2:
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html><body>proxy blocked</body></html>"))
			return
		}
		switch r.URL.Path {
		case "/registry.json":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(rawJSON)
		case "/registry.json.sig":
			_, _ = w.Write(rawSig)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir:                tmpDir + "/plugins",
		ConfigDir:                 tmpDir,
		OfficialRegistryURL:       srv.URL + "/registry.json",
		OfficialPublicKey:         pubHex,
		AllowLocalRegistryForTest: true,
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	// 1. 首次在线拉取成功并落盘验签缓存
	cat1, err := mgr.FetchCatalog(context.Background())
	if err != nil {
		t.Fatalf("online FetchCatalog failed: %v", err)
	}
	if len(cat1.Plugins) != 1 || cat1.Plugins[0].ID != "IndependentPlugin" || cat1.Plugins[0].Version != "1.2.3" {
		t.Fatalf("unexpected online catalog: %+v", cat1.Plugins)
	}
	cachePath := mgr.officialRegistryCachePath(srv.URL + "/registry.json")
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("expected verified registry disk cache at %s: %v", cachePath, err)
	}

	// 2. 远端断联后应自动回退至最新已验签的本地磁盘缓存
	mode.Store(1)
	cat2, err := mgr.FetchCatalog(context.Background())
	if err != nil {
		t.Fatalf("offline FetchCatalog failed: %v", err)
	}
	if len(cat2.Registries) != 1 || !cat2.Registries[0].Verified || cat2.Registries[0].Error != "" {
		t.Fatalf("expected verified offline fallback from disk cache, got %+v", cat2.Registries)
	}
	if len(cat2.Plugins) != 1 || cat2.Plugins[0].ID != "IndependentPlugin" || cat2.Plugins[0].Version != "1.2.3" {
		t.Fatalf("expected cached plugin in offline catalog, got %+v", cat2.Plugins)
	}

	// 2b. 远端/代理返回 HTTP 200 非 JSON（如拦截页 HTML）时，同样应安全回退本地已验签磁盘缓存
	mode.Store(2)
	catHTML, err := mgr.FetchCatalog(context.Background())
	if err != nil {
		t.Fatalf("captive portal FetchCatalog failed: %v", err)
	}
	if len(catHTML.Plugins) != 1 || catHTML.Plugins[0].ID != "IndependentPlugin" {
		t.Fatalf("expected disk cache fallback on HTTP 200 HTML response, got %+v", catHTML.Plugins)
	}

	// 2c. 较旧时间戳快照不可覆盖本地已缓存的更新快照
	olderIdx := idx
	olderIdx.UpdatedAt = "2026-12-19T00:00:00Z"
	olderIdx.Plugins = []pluginsdk.RegistryPlugin{{ID: "OlderPlugin", Version: "0.1.0", APIVersion: 1}}
	olderJSON, _ := json.Marshal(olderIdx)
	olderSig := []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, olderJSON)) + "\n")
	mgr.saveVerifiedOfficialRegistryCache(srv.URL+"/registry.json", pubHex, &olderIdx, olderJSON, olderSig)
	cachedAfter, ok := mgr.loadVerifiedOfficialDiskCache(srv.URL+"/registry.json", pubHex)
	if !ok || len(cachedAfter.Plugins) != 1 || cachedAfter.Plugins[0].ID != "IndependentPlugin" {
		t.Fatalf("older snapshot must not overwrite newer disk cache, got %+v", cachedAfter)
	}

	// 3. 若磁盘缓存被篡改，验签必须失败且拒绝加载
	mode.Store(1)
	tamperedEnv := cachedRegistryEnvelope{
		URL:     srv.URL + "/registry.json",
		RawJSON: []byte(`{"schema_version":1,"plugins":[{"id":"Evil"}]}`),
		RawSig:  rawSig,
	}
	tamperedBytes, _ := json.Marshal(tamperedEnv)
	if err := os.WriteFile(cachePath, tamperedBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	cat3, err := mgr.FetchCatalog(context.Background())
	if err != nil {
		t.Fatalf("FetchCatalog should not hard-error on tampered cache: %v", err)
	}
	if len(cat3.Plugins) != 0 || len(cat3.Registries) != 1 || cat3.Registries[0].Error == "" {
		t.Fatalf("tampered disk cache must be rejected when offline, got plugins=%+v regs=%+v", cat3.Plugins, cat3.Registries)
	}
}
