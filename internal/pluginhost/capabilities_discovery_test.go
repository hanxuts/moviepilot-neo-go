package pluginhost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type stubSiteProfileGateway struct{}

func (stubSiteProfileGateway) ListSites(context.Context) ([]pluginsdk.SiteSummary, error) {
	return nil, nil
}

func (stubSiteProfileGateway) GetSiteFetchProfile(context.Context, int64) (*SiteFetchProfile, error) {
	return nil, nil
}

func TestHostCapabilitiesEndpointAndFeatureList(t *testing.T) {
	tmpDir := t.TempDir()
	mgr, err := NewManager(Config{
		PluginsDir:  tmpDir,
		ConfigDir:   tmpDir,
		CoreVersion: "v1.0.9",
	}, Capabilities{
		Sites: stubSiteProfileGateway{},
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer mgr.Shutdown(context.Background())

	features := mgr.HostFeatures()
	for _, want := range []string{
		pluginsdk.HostFeatureCapabilitiesEndpoint,
		pluginsdk.HostFeatureSiteFetch,
		pluginsdk.HostFeatureSiteFetchAPI,
		pluginsdk.HostFeatureUIESMCSS,
	} {
		if !slices.Contains(features, want) {
			t.Fatalf("expected feature %q in %v", want, features)
		}
	}
	if slices.Contains(features, pluginsdk.HostFeatureLibraryLite) {
		t.Fatalf("unwired LibraryGateway must not advertise %q: %v", pluginsdk.HostFeatureLibraryLite, features)
	}

	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:          "ProbePlugin",
			Permissions: []string{pluginsdk.PermSiteRead, pluginsdk.PermSiteFetch},
		},
		grants: &PluginGrantRecord{
			PluginID: "ProbePlugin",
			// 刻意混入一条 manifest 未声明的历史残留权限，验证 /host/v1/capabilities 严格按 A4 交集过滤
			Granted: []string{pluginsdk.PermSiteFetch, pluginsdk.PermSiteRead, pluginsdk.PermDownloaderWrite},
		},
	}
	mgr.registerPluginToken(mp, "valid-cap-token")

	handler := mgr.buildHostBridgeHandler()

	// 1. 无效令牌拒绝访问
	unauthReq := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/capabilities", nil)
	unauthRec := httptest.NewRecorder()
	handler.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", unauthRec.Code)
	}

	// 2. 合法插件令牌无需额外权限即可探测宿主能力与自身授权快照
	req := httptest.NewRequest(http.MethodGet, "http://plugin-host/host/v1/capabilities", nil)
	req.Header.Set(pluginsdk.HeaderPluginToken, "valid-cap-token")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var out pluginsdk.HostCapabilitiesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode capabilities failed: %v", err)
	}
	if out.CoreVersion != "v1.0.9" || out.APIVersion != pluginsdk.CurrentAPIVersion {
		t.Fatalf("unexpected metadata: %+v", out)
	}
	if !out.HasFeature(pluginsdk.HostFeatureSiteFetchAPI) {
		t.Fatalf("expected site.fetch.api.v1 in response: %+v", out.Features)
	}
	if !slices.Equal(out.GrantedPermissions, []string{pluginsdk.PermSiteFetch, pluginsdk.PermSiteRead}) {
		t.Fatalf("expected sorted granted permissions, got %+v", out.GrantedPermissions)
	}
}

func TestAutoDetectSelfContainedESMCSSForNewOfficialPlugin(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	plugDir := filepath.Join(pluginsDir, "FutureOfficialPlugin")
	if err := os.MkdirAll(filepath.Join(plugDir, "ui", "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "ui", "dist", "index.mjs"), []byte("export default function Panel(){}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "ui", "dist", "style.css"), []byte(".mp-future{color:red}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	manifestYAML := `api_version: 1
runtime: binary
id: FutureOfficialPlugin
name: Future Official Plugin
version: 1.0.0
binary: future-bin
permissions:
  - ui:esm
ui:
  mode: esm
  esm_entry: ui/dist/index.mjs
`
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(manifestYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	sysCfg := newFaultSysConfigStore()
	_ = sysCfg.SetConfig(ctx, "PluginMeta:FutureOfficialPlugin", InstalledPluginMeta{
		PluginID:   "FutureOfficialPlugin",
		TrustLevel: pluginsdk.TrustLevelOfficial,
		RegistryID: officialRegistryID,
	})
	_ = sysCfg.SetConfig(ctx, "PluginGrants:FutureOfficialPlugin", PluginGrantRecord{
		PluginID: "FutureOfficialPlugin",
		Version:  "1.0.0",
		Granted:  []string{pluginsdk.PermUIESM},
	})

	mgr, err := NewManager(Config{
		PluginsDir: pluginsDir,
		ConfigDir:  tmpDir,
	}, Capabilities{SystemConfig: sysCfg})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	det := mgr.GetPluginDetail("FutureOfficialPlugin")
	if det == nil {
		t.Fatal("expected FutureOfficialPlugin to be discovered")
	}
	if det.TrustLevel != pluginsdk.TrustLevelOfficial {
		t.Fatalf("expected official trust level from PluginMeta without hardcoding ID, got %q", det.TrustLevel)
	}
	if det.ESMCSS != "/api/v1/plugin/assets/FutureOfficialPlugin/ui/dist/style.css" {
		t.Fatalf("expected auto-detected ui/dist/style.css, got %q", det.ESMCSS)
	}

	// 验证 ServeAsset 使用与 PluginDetail 一致的 AssetsVersion（含自动探测的 ui/dist/style.css），返回 immutable 缓存头
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets/FutureOfficialPlugin/ui/dist/style.css?v="+det.AssetsVersion, nil)
	mgr.ServeAsset(rec, req, "FutureOfficialPlugin", "ui/dist/style.css")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 serving style.css, got %d: %s", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, max-age=31536000, immutable" {
		t.Fatalf("expected immutable Cache-Control matching detail.AssetsVersion=%q, got %q", det.AssetsVersion, cc)
	}
}
