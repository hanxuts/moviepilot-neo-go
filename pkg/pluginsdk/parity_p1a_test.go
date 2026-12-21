package pluginsdk_test

import (
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestParityP1A_ManifestUIESMAndIframeNormalization(t *testing.T) {
	t.Run("iframe_entry_normalizes_and_infers_hybrid_mode", func(t *testing.T) {
		raw := []byte(`
api_version: 1
runtime: binary
id: IframeOnlyPlug
name: IframeOnlyPlug
version: 1.0.0
binary: bin/plug
permissions:
  - " ui:esm "
ui:
  iframe_entry: " ui/panel.html "
`)
		m, err := pluginsdk.ParseManifest(raw)
		if err != nil {
			t.Fatalf("ParseManifest 失败: %v", err)
		}
		if m.UI.Mode != pluginsdk.RenderModeHybrid {
			t.Fatalf("仅配置 iframe_entry 时默认 ui.mode 应推导为 hybrid，实际=%q", m.UI.Mode)
		}
		if m.UI.IframeEntry != "ui/panel.html" {
			t.Fatalf("iframe_entry 应裁剪首尾空白，实际=%q", m.UI.IframeEntry)
		}
		if !m.DeclaresCustomUI() {
			t.Fatalf("DeclaresCustomUI() 应返回 true")
		}
		if !m.HasPermission(pluginsdk.PermUIESM) {
			t.Fatalf("HasPermission(ui:esm) 应返回 true")
		}
	})

	t.Run("unsafe_iframe_entry_rejected", func(t *testing.T) {
		for _, bad := range []string{"/etc/passwd", "../evil.html", "https://example.com/p.html", `ui\evil.html`} {
			raw := []byte("api_version: 1\nruntime: binary\nid: BadIframe\nname: BadIframe\nversion: 1.0.0\nbinary: bin/p\nui:\n  iframe_entry: " + bad + "\n")
			if _, err := pluginsdk.ParseManifest(raw); err == nil {
				t.Fatalf("非法 iframe_entry %q 必须被 Validate 拒绝", bad)
			}
		}
	})
}
