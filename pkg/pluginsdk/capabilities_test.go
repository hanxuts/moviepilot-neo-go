package pluginsdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func shortTempSock(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "mp-cap-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, name)
}

func TestInitRequestAndHostCapabilitiesHelpers(t *testing.T) {
	req := pluginsdk.InitRequest{
		PluginID: "AutoSignIn",
		HostFeatures: []string{
			pluginsdk.HostFeatureCapabilitiesEndpoint,
			pluginsdk.HostFeatureSiteFetchAPI,
		},
	}
	if !req.HasHostFeature(pluginsdk.HostFeatureSiteFetchAPI) {
		t.Fatal("expected InitRequest.HasHostFeature to match exact feature")
	}
	if !req.HasHostFeature("SITE.FETCH.API.V1") {
		t.Fatal("expected InitRequest.HasHostFeature to be case-insensitive")
	}
	if req.HasHostFeature(pluginsdk.HostFeatureLibraryLite) {
		t.Fatal("expected absent feature to return false")
	}
	if req.HasHostFeature("   ") {
		t.Fatal("expected blank feature to return false")
	}

	var nilResp *pluginsdk.HostCapabilitiesResponse
	if nilResp.HasFeature(pluginsdk.HostFeatureSiteFetchAPI) {
		t.Fatal("expected nil HostCapabilitiesResponse.HasFeature to return false")
	}
}

func TestHostClientGetHostCapabilitiesAndOlderHostFallback(t *testing.T) {
	t.Run("supported_host", func(t *testing.T) {
		sockPath := shortTempSock(t, "host.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/host/v1/capabilities" {
					http.NotFound(w, r)
					return
				}
				if r.Header.Get(pluginsdk.HeaderPluginToken) != "tok-123" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(pluginsdk.HostCapabilitiesResponse{
					CoreVersion:        "v1.0.9",
					APIVersion:         pluginsdk.CurrentAPIVersion,
					Features:           []string{pluginsdk.HostFeatureCapabilitiesEndpoint, pluginsdk.HostFeatureSiteFetchAPI},
					GrantedPermissions: []string{pluginsdk.PermSiteFetch, pluginsdk.PermSiteRead},
				})
			}),
		}
		go func() { _ = srv.Serve(ln) }()
		defer srv.Close()

		cli := pluginsdk.NewHostClient(sockPath, "tok-123")
		caps, err := cli.GetHostCapabilities(context.Background())
		if err != nil {
			t.Fatalf("GetHostCapabilities failed: %v", err)
		}
		if caps.CoreVersion != "v1.0.9" || caps.APIVersion != pluginsdk.CurrentAPIVersion {
			t.Fatalf("unexpected capabilities metadata: %+v", caps)
		}
		if !caps.HasFeature(pluginsdk.HostFeatureSiteFetchAPI) {
			t.Fatalf("expected site.fetch.api.v1 feature, got %+v", caps.Features)
		}
		if !cli.HasHostFeature(context.Background(), pluginsdk.HostFeatureSiteFetchAPI) {
			t.Fatal("expected HasHostFeature to return true")
		}
		if cli.HasHostFeature(context.Background(), pluginsdk.HostFeatureLibraryLite) {
			t.Fatal("expected absent feature to return false")
		}
	})

	t.Run("older_host_404_graceful_fallback", func(t *testing.T) {
		sockPath := shortTempSock(t, "old.sock")
		ln, err := net.Listen("unix", sockPath)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()

		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.NotFound(w, r)
			}),
		}
		go func() { _ = srv.Serve(ln) }()
		defer srv.Close()

		cli := pluginsdk.NewHostClient(sockPath, "tok-123")
		_, err = cli.GetHostCapabilities(context.Background())
		if !errors.Is(err, pluginsdk.ErrUnsupportedCapability) {
			t.Fatalf("expected ErrUnsupportedCapability on 404, got: %v", err)
		}
		if cli.HasHostFeature(context.Background(), pluginsdk.HostFeatureSiteFetchAPI) {
			t.Fatal("expected HasHostFeature to degrade to false on older host")
		}
	})
}
