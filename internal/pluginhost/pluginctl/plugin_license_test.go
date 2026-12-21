package pluginctl

import (
	"archive/tar"
	"compress/gzip"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestPluginArchivePreservesLicenseAndSourceNotices(t *testing.T) {
	dir := t.TempDir()
	want := map[string]string{"LICENSE": "AGPL source license\n", "COPYING.GPLv3": "GPL engine license\n", "NOTICE": "Source: https://github.com/wikrin/CureTMDbAnime\n", "LICENSE.txt": "Additional license text\n"}
	for name, body := range want {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{"manifest.yaml": "id: LicensedPlugin\nbinary: plugin\n", "built-plugin": "binary artifact", "config.env": "must not distribute plugin configuration"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "plugin.tar.gz")
	if err := createPluginTarGz(dir, &pluginsdk.Manifest{Binary: "plugin"}, filepath.Join(dir, "built-plugin"), out); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	reader := tar.NewReader(gz)
	found := make(map[string]string)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		found[header.Name] = string(data)
	}
	for name, body := range want {
		if found[name] != body {
			t.Fatalf("license/notice %s missing or altered: %q", name, found[name])
		}
	}
	if _, ok := found["config.env"]; ok {
		t.Fatal("configuration leaked into plugin archive")
	}
}
