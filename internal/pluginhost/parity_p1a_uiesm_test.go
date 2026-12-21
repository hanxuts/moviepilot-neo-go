package pluginhost

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestParityP1A_UIESMFailClosedAcrossDetailSchemaSignAndServe(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")

	// 1. 未声明 ui:esm 但磁盘存在 ESM / iframe / SVG / 伪装 PNG 与合法 icon.png 的插件
	undeclaredDir := filepath.Join(pluginsDir, "UndeclaredUI")
	_ = os.MkdirAll(filepath.Join(undeclaredDir, "ui", "dist"), 0o755)
	_ = os.WriteFile(filepath.Join(undeclaredDir, "manifest.yaml"), []byte(`api_version: 1
runtime: binary
id: UndeclaredUI
name: UndeclaredUI
version: 1.0.0
binary: bin/p
icon: icon.png
ui:
  mode: hybrid
  esm_entry: ui/dist/index.mjs
  esm_css: ui/dist/style.css
  iframe_entry: ui/panel.html
`), 0o644)
	_ = os.WriteFile(filepath.Join(undeclaredDir, "icon.png"), []byte("\x89PNG\r\n\x1a\n"), 0o644)
	_ = os.WriteFile(filepath.Join(undeclaredDir, "ui", "dist", "index.mjs"), []byte("export function mount(){}"), 0o644)
	_ = os.WriteFile(filepath.Join(undeclaredDir, "ui", "dist", "style.css"), []byte("body{}"), 0o644)
	_ = os.WriteFile(filepath.Join(undeclaredDir, "ui", "panel.html"), []byte("<html>ok</html>"), 0o644)
	_ = os.WriteFile(filepath.Join(undeclaredDir, "ui", "fake.png"), []byte("\x89PNG"), 0o644)
	_ = os.WriteFile(filepath.Join(undeclaredDir, "evil.svg"), []byte("<svg/>"), 0o644)

	// 2. 已声明 ui:esm 的社区插件（初始为 pending_grant，待授权 -> 授权 -> 撤销全周期验证）
	declaredDir := filepath.Join(pluginsDir, "DeclaredUI")
	_ = os.MkdirAll(filepath.Join(declaredDir, "ui", "dist"), 0o755)
	_ = os.WriteFile(filepath.Join(declaredDir, "manifest.yaml"), []byte(`api_version: 1
runtime: binary
id: DeclaredUI
name: DeclaredUI
version: 1.0.0
binary: bin/p
permissions:
  - ui:esm
ui:
  mode: hybrid
  esm_entry: ui/dist/index.mjs
  iframe_entry: ui/panel.html
`), 0o644)
	_ = os.WriteFile(filepath.Join(declaredDir, "ui", "dist", "index.mjs"), []byte("export function mount(){}"), 0o644)
	_ = os.WriteFile(filepath.Join(declaredDir, "ui", "panel.html"), []byte("<html>ok</html>"), 0o644)

	mgr, err := NewManager(Config{
		PluginsDir: pluginsDir,
		ConfigDir:  tmpDir,
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)
	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatal(err)
	}

	// A. 未声明 ui:esm：详情/列表/Schema/签发令牌/ServeAsset 全部 Fail-Closed，仅合法光栅 icon.png 放行
	detUnd := mgr.GetPluginDetail("UndeclaredUI")
	if detUnd == nil || detUnd.UIESMAuthorized || !detUnd.UIESMBlocked || detUnd.HasESMUI || detUnd.ESMEntry != "" || detUnd.ESMCSS != "" || detUnd.IframeEntry != "" {
		t.Fatalf("未声明 ui:esm 时 buildPluginDetail 必须 Fail-Closed 清空全部自定义 UI 入口: %+v", detUnd)
	}
	for _, info := range mgr.ListPlugins(ctx) {
		if info.ID == "UndeclaredUI" && (info.HasESMUI || info.ESMEntry != "") {
			t.Fatalf("未声明 ui:esm 时 ListPlugins 不得暴露 ESM 入口: %+v", info)
		}
	}
	if _, err := mgr.SignAssetToken("UndeclaredUI", 0); err == nil {
		t.Fatalf("未声明 ui:esm 时 SignAssetToken 必须拒绝签发")
	}
	if schema, err := mgr.GetPluginUISchema(ctx, "UndeclaredUI"); err != nil || schema["render_mode"] != pluginsdk.RenderModeJSONSchema {
		t.Fatalf("未声明 ui:esm 时离线 schema 应降级为 json_schema: err=%v schema=%+v", err, schema)
	}
	for _, rel := range []string{"ui/dist/index.mjs", "ui/dist/style.css", "ui/panel.html", "ui/fake.png", "evil.svg"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets/UndeclaredUI/"+rel, nil)
		mgr.ServeAsset(rec, req, "UndeclaredUI", rel)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("未声明 ui:esm 请求 %s 必须返回 403，实际=%d", rel, rec.Code)
		}
	}
	recIcon := httptest.NewRecorder()
	mgr.ServeAsset(recIcon, httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets/UndeclaredUI/icon.png", nil), "UndeclaredUI", "icon.png")
	if recIcon.Code != http.StatusOK {
		t.Fatalf("未授权插件的合法光栅 icon.png 应允许只读展示 (200)，实际=%d", recIcon.Code)
	}

	// B. 已声明但未授权（pending_grant）同样 Fail-Closed
	detDecl := mgr.GetPluginDetail("DeclaredUI")
	if detDecl == nil || detDecl.UIESMAuthorized || !detDecl.UIESMBlocked || detDecl.ESMEntry != "" || detDecl.IframeEntry != "" {
		t.Fatalf("待授权 ui:esm 插件必须 Fail-Closed: %+v", detDecl)
	}
	if _, err := mgr.SignAssetToken("DeclaredUI", 0); err == nil {
		t.Fatalf("待授权 ui:esm 插件禁止签发资产令牌")
	}
	recPending := httptest.NewRecorder()
	mgr.ServeAsset(recPending, httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets/DeclaredUI/ui/dist/index.mjs", nil), "DeclaredUI", "ui/dist/index.mjs")
	if recPending.Code != http.StatusForbidden {
		t.Fatalf("待授权 ui:esm 插件 ServeAsset 必须返回 403，实际=%d", recPending.Code)
	}

	// C. 授予 ui:esm 后立即放行
	if _, err := mgr.UpdatePluginGrants(ctx, "DeclaredUI", []string{pluginsdk.PermUIESM}, "admin"); err != nil {
		t.Fatal(err)
	}
	detGranted := mgr.GetPluginDetail("DeclaredUI")
	if detGranted == nil || !detGranted.UIESMAuthorized || detGranted.UIESMBlocked || detGranted.ESMEntry == "" || detGranted.IframeEntry == "" {
		t.Fatalf("授予 ui:esm 后应正常暴露自定义 UI 入口: %+v", detGranted)
	}
	if _, err := mgr.SignAssetToken("DeclaredUI", 0); err != nil {
		t.Fatalf("授予 ui:esm 后应允许签发资产令牌: %v", err)
	}
	recOK := httptest.NewRecorder()
	mgr.ServeAsset(recOK, httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets/DeclaredUI/ui/dist/index.mjs", nil), "DeclaredUI", "ui/dist/index.mjs")
	if recOK.Code != http.StatusOK {
		t.Fatalf("授予 ui:esm 后 ServeAsset 应返回 200，实际=%d", recOK.Code)
	}
	etag := recOK.Header().Get("ETag")

	// D. 实时撤销 ui:esm 后立即恢复 Fail-Closed，即使携带旧 ETag 亦不得返回 304
	if _, err := mgr.UpdatePluginGrants(ctx, "DeclaredUI", []string{}, "admin"); err != nil {
		t.Fatal(err)
	}
	detRevoked := mgr.GetPluginDetail("DeclaredUI")
	if detRevoked == nil || detRevoked.UIESMAuthorized || !detRevoked.UIESMBlocked || detRevoked.ESMEntry != "" || detRevoked.IframeEntry != "" {
		t.Fatalf("撤销 ui:esm 后必须立即清空自定义 UI 入口: %+v", detRevoked)
	}
	reqCached := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets/DeclaredUI/ui/dist/index.mjs", nil)
	reqCached.Header.Set("If-None-Match", etag)
	recRevoked := httptest.NewRecorder()
	mgr.ServeAsset(recRevoked, reqCached, "DeclaredUI", "ui/dist/index.mjs")
	if recRevoked.Code != http.StatusForbidden {
		t.Fatalf("撤销 ui:esm 后即便带旧 ETag 也必须返回 403 而非 304/200，实际=%d", recRevoked.Code)
	}
}
