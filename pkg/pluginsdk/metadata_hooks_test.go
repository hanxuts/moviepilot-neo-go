package pluginsdk

import (
	"strings"
	"testing"
)

func TestMetadataHooksRequireDeclaredMetadataPermission(t *testing.T) {
	manifest := Manifest{APIVersion: CurrentAPIVersion, Runtime: RuntimeBinary, ID: "CorrectionPlugin", Name: "Correction", Version: "1.0.0", Binary: "correction", Hooks: []string{HookTMDBMetadata, HookMediaCorrection}}
	manifest.Normalize()
	if err := manifest.Validate(); err == nil || !strings.Contains(err.Error(), PermMetadataRead) {
		t.Fatalf("metadata hooks accepted without declared permission: %v", err)
	}
	manifest.Permissions = []string{PermMetadataRead}
	if err := manifest.Validate(); err != nil {
		t.Fatalf("valid correction plugin rejected: %v", err)
	}
	manifest.Hooks = append(manifest.Hooks, "metadata.tmdb.raw")
	if err := manifest.Validate(); err == nil {
		t.Fatal("unsupported hook alias accepted")
	}
}
