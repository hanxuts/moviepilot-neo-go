package pluginctl

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestCreatePluginTarGzDeterministicAcrossMtimes(t *testing.T) {
	dir := t.TempDir()
	pluginDir := filepath.Join(dir, "plugin")
	if err := os.MkdirAll(filepath.Join(pluginDir, "ui", "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		filepath.Join(pluginDir, "manifest.yaml"):           "id: DetPlugin\nbinary: plugin\n",
		filepath.Join(pluginDir, "LICENSE"):                 "AGPL\n",
		filepath.Join(pluginDir, "icon.png"):                "icon",
		filepath.Join(pluginDir, "config.env"):              "must not be packed",
		filepath.Join(pluginDir, "ui", "dist", "index.mjs"): "export default {}",
		filepath.Join(pluginDir, "ui", "dist", "style.css"): "body{}",
	}
	for p, body := range files {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	builtBin := filepath.Join(dir, "built-plugin")
	if err := os.WriteFile(builtBin, []byte("binary artifact"), 0o755); err != nil {
		t.Fatal(err)
	}

	setMtime := func(ts time.Time) {
		for p := range files {
			if err := os.Chtimes(p, ts, ts); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(builtBin, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	build := func(name string) []byte {
		out := filepath.Join(dir, name)
		if err := createPluginTarGz(pluginDir, &pluginsdk.Manifest{ID: "DetPlugin", Binary: "plugin", Icon: "icon.png"}, builtBin, out); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	setMtime(time.Unix(1700000000, 0))
	first := build("first.tar.gz")
	setMtime(time.Unix(1800000000, 0))
	second := build("second.tar.gz")
	if !bytes.Equal(first, second) {
		t.Fatalf("同源码不同文件 mtime 打包结果不一致: len=%d vs %d", len(first), len(second))
	}

	gz, err := gzip.NewReader(bytes.NewReader(first))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	names := make(map[string]bool)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if !hdr.ModTime.Equal(deterministicTarModTime) {
			t.Fatalf("归档条目 %s 时间戳未固定: %v", hdr.Name, hdr.ModTime)
		}
		names[hdr.Name] = true
	}
	for _, want := range []string{"manifest.yaml", "plugin", "LICENSE", "icon.png", "ui/dist/index.mjs", "ui/dist/style.css"} {
		if !names[want] {
			t.Fatalf("归档缺少条目 %q: %v", want, names)
		}
	}
	if names["config.env"] {
		t.Fatal("归档不应包含插件配置文件 config.env")
	}
}
