package api_test

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIssue46_SignedPluginAssets_OpaqueOrigin_And_BridgeJS(t *testing.T) {
	env := newGroup3Bug058Env(t)

	// 1. 准备带 iframe_entry 与外链静态子资源的社区插件
	plugDir := filepath.Join(env.tmpDir, "plugins", "HyruleCommunity")
	if err := os.MkdirAll(filepath.Join(plugDir, "ui", "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(`api_version: 1
runtime: binary
id: HyruleCommunity
name: HyruleCommunity
version: 1.0.0
binary: bin/hyrule
permissions:
  - ui:esm
ui:
  mode: hybrid
  iframe_entry: ui/panel.html
  mount_protocol: iframe
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "ui", "panel.html"), []byte(`<!doctype html><html><head><script type="module" crossorigin src="./assets/index.mjs"></script><link rel="stylesheet" href="./style.css"></head><body>ok</body></html>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "ui", "my panel.html"), []byte(`<!doctype html><body>space ok</body>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "ui", "assets", "index.mjs"), []byte(`console.log("loaded");`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "ui", "style.css"), []byte(`body { color: #fff; }`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 再准备另一个插件，验证资产令牌严格绑定单插件（防跨插件读取）
	otherDir := filepath.Join(env.tmpDir, "plugins", "OtherPlugin")
	_ = os.MkdirAll(filepath.Join(otherDir, "ui", "assets"), 0o755)
	_ = os.WriteFile(filepath.Join(otherDir, "manifest.yaml"), []byte("api_version: 1\nruntime: binary\nid: OtherPlugin\nname: OtherPlugin\nversion: 1.0.0\nbinary: bin/other\n"), 0o644)
	_ = os.WriteFile(filepath.Join(otherDir, "ui", "assets", "secret.mjs"), []byte("export const s = 1;"), 0o644)

	if _, err := env.pluginMgr.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := env.pluginMgr.UpdatePluginGrants(context.Background(), "HyruleCommunity", []string{"ui:esm"}, "admin"); err != nil {
		t.Fatalf("授予 HyruleCommunity ui:esm 权限失败: %v", err)
	}

	// 2. BUG-210：未鉴权匿名请求裸 /api/v1/plugin/assets/ 必须继续返回 401
	rrAnonHTML := doReqG3(t, env.handler, http.MethodGet, "/api/v1/plugin/assets/HyruleCommunity/ui/panel.html", "", "", "")
	if rrAnonHTML.Code != http.StatusUnauthorized {
		t.Fatalf("BUG-210: 匿名请求 HTML 入口必须返回 401，实际 %d", rrAnonHTML.Code)
	}
	rrAnonJS := doReqG3(t, env.handler, http.MethodGet, "/api/v1/plugin/assets/HyruleCommunity/ui/assets/index.mjs", "", "", "")
	if rrAnonJS.Code != http.StatusUnauthorized {
		t.Fatalf("BUG-210: 匿名请求子资源必须返回 401，实际 %d", rrAnonJS.Code)
	}

	// 3. 顶层带 resource Cookie 请求 HTML 入口 -> 302 跳转至 /api/v1/plugin/assets-signed/{token}/{id}/ui/panel.html
	reqTop := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets/HyruleCommunity/ui/panel.html?v=1.0.0-deadbeef", nil)
	reqTop.AddCookie(&http.Cookie{Name: "MoviePilot", Value: env.adminResTk})
	rrTop := httptest.NewRecorder()
	env.handler.ServeHTTP(rrTop, reqTop)
	if rrTop.Code != http.StatusFound {
		t.Fatalf("期望顶层带 Cookie 请求 HTML 返回 302 重定向，实际 %d body=%s", rrTop.Code, rrTop.Body.String())
	}
	loc := rrTop.Header().Get("Location")
	if !strings.HasPrefix(loc, "/api/v1/plugin/assets-signed/") || !strings.HasSuffix(loc, "/HyruleCommunity/ui/panel.html?v=1.0.0-deadbeef") {
		t.Fatalf("重定向 Location 格式异常: %q", loc)
	}
	if cc := rrTop.Header().Get("Cache-Control"); !strings.Contains(cc, "no-store") {
		t.Fatalf("302 重定向应禁止缓存以免旧令牌失效，实际 Cache-Control=%q", cc)
	}

	// 4. 跟随重定向到签名 HTML（不带 Cookie，模拟 opaque origin iframe 内跳转/刷新）
	reqSignedHTML := httptest.NewRequest(http.MethodGet, loc, nil)
	reqSignedHTML.Header.Set("Origin", "null")
	rrSignedHTML := httptest.NewRecorder()
	env.handler.ServeHTTP(rrSignedHTML, reqSignedHTML)
	if rrSignedHTML.Code != http.StatusOK {
		t.Fatalf("签名 HTML 返回状态码异常: %d body=%s", rrSignedHTML.Code, rrSignedHTML.Body.String())
	}
	if csp := rrSignedHTML.Header().Get("Content-Security-Policy"); csp != "sandbox allow-scripts allow-forms" || strings.Contains(csp, "allow-same-origin") {
		t.Fatalf("BUG-091: 签名 HTML 必须维持无 allow-same-origin 的 sandbox CSP，实际=%q", csp)
	}
	if disp := rrSignedHTML.Header().Get("Content-Disposition"); disp != "inline" {
		t.Fatalf("签名 HTML 必须返回 inline，实际=%q", disp)
	}

	// 从 loc 提取 token: /api/v1/plugin/assets-signed/{token}/HyruleCommunity/...
	trimmed := strings.TrimPrefix(loc, "/api/v1/plugin/assets-signed/")
	token := strings.SplitN(trimmed, "/", 2)[0]
	if token == "" {
		t.Fatalf("无法提取资产签名 token: %q", loc)
	}

	// 5. 子请求：不带任何 Cookie 且带 Origin: null（真实沙箱 iframe 浏览器行为）
	// 5a. OPTIONS 预检请求必须返回 204 并带 ACAO: *（无 ACAC）
	reqOpt := httptest.NewRequest(http.MethodOptions, "/api/v1/plugin/assets-signed/"+token+"/HyruleCommunity/ui/assets/index.mjs", nil)
	reqOpt.Header.Set("Origin", "null")
	reqOpt.Header.Set("Access-Control-Request-Method", "GET")
	rrOpt := httptest.NewRecorder()
	env.handler.ServeHTTP(rrOpt, reqOpt)
	if rrOpt.Code != http.StatusNoContent {
		t.Fatalf("Origin: null 的 OPTIONS 预检应返回 204，实际 %d", rrOpt.Code)
	}
	if acao := rrOpt.Header().Get("Access-Control-Allow-Origin"); acao != "*" {
		t.Fatalf("期望 Access-Control-Allow-Origin: *，实际 %q", acao)
	}
	if acac := rrOpt.Header().Get("Access-Control-Allow-Credentials"); acac != "" {
		t.Fatalf("严禁返回 Access-Control-Allow-Credentials，实际 %q", acac)
	}

	// 5b. GET .mjs 与 .css（无 Cookie + Origin: null）
	for _, sub := range []struct {
		rel      string
		wantType string
		wantBody string
	}{
		{"ui/assets/index.mjs", "application/javascript", `console.log("loaded");`},
		{"ui/style.css", "text/css", `body { color: #fff; }`},
	} {
		reqSub := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets-signed/"+token+"/HyruleCommunity/"+sub.rel, nil)
		reqSub.Header.Set("Origin", "null")
		rrSub := httptest.NewRecorder()
		env.handler.ServeHTTP(rrSub, reqSub)
		if rrSub.Code != http.StatusOK {
			t.Fatalf("沙箱子资源 %s 加载失败: %d body=%s", sub.rel, rrSub.Code, rrSub.Body.String())
		}
		if !strings.Contains(rrSub.Header().Get("Content-Type"), sub.wantType) {
			t.Fatalf("子资源 %s Content-Type 异常: %q", sub.rel, rrSub.Header().Get("Content-Type"))
		}
		if acao := rrSub.Header().Get("Access-Control-Allow-Origin"); acao != "*" {
			t.Fatalf("子资源 %s 必须带 Access-Control-Allow-Origin: *，实际 %q", sub.rel, acao)
		}
		if corp := rrSub.Header().Get("Cross-Origin-Resource-Policy"); corp != "cross-origin" {
			t.Fatalf("子资源 %s 必须带 Cross-Origin-Resource-Policy: cross-origin，实际 %q", sub.rel, corp)
		}
		if acac := rrSub.Header().Get("Access-Control-Allow-Credentials"); acac != "" {
			t.Fatalf("子资源 %s 严禁带 Access-Control-Allow-Credentials，实际 %q", sub.rel, acac)
		}
		if !strings.Contains(rrSub.Body.String(), sub.wantBody) {
			t.Fatalf("子资源 %s 内容不匹配: %q", sub.rel, rrSub.Body.String())
		}
	}

	// 6. 安全边界：跨插件、篡改令牌、访问 manifest.yaml 必须拒绝
	rrCross := doReqG3(t, env.handler, http.MethodGet, "/api/v1/plugin/assets-signed/"+token+"/OtherPlugin/ui/assets/secret.mjs", "", "", "")
	if rrCross.Code != http.StatusUnauthorized {
		t.Fatalf("跨插件复用资产令牌必须返回 401，实际 %d", rrCross.Code)
	}
	rrTamper := doReqG3(t, env.handler, http.MethodGet, "/api/v1/plugin/assets-signed/"+token+"x/HyruleCommunity/ui/assets/index.mjs", "", "", "")
	if rrTamper.Code != http.StatusUnauthorized {
		t.Fatalf("篡改资产令牌必须返回 401，实际 %d", rrTamper.Code)
	}
	rrManifest := doReqG3(t, env.handler, http.MethodGet, "/api/v1/plugin/assets-signed/"+token+"/HyruleCommunity/manifest.yaml", "", "", "")
	if rrManifest.Code != http.StatusForbidden {
		t.Fatalf("签名路径访问 manifest.yaml 必须返回 403，实际 %d", rrManifest.Code)
	}

	// 7. 官方 Bridge 客户端 SDK：/api/v1/plugin/bridge.js
	reqBridge := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/bridge.js", nil)
	reqBridge.Header.Set("Origin", "null")
	rrBridge := httptest.NewRecorder()
	env.handler.ServeHTTP(rrBridge, reqBridge)
	if rrBridge.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/plugin/bridge.js 失败: %d", rrBridge.Code)
	}
	if !strings.Contains(rrBridge.Header().Get("Content-Type"), "application/javascript") {
		t.Fatalf("bridge.js Content-Type 异常: %q", rrBridge.Header().Get("Content-Type"))
	}
	if rrBridge.Header().Get("Access-Control-Allow-Origin") != "*" || rrBridge.Header().Get("Cross-Origin-Resource-Policy") != "cross-origin" {
		t.Fatalf("bridge.js 缺少跨域头: acao=%q corp=%q", rrBridge.Header().Get("Access-Control-Allow-Origin"), rrBridge.Header().Get("Cross-Origin-Resource-Policy"))
	}
	bridgeBody := rrBridge.Body.String()
	if !strings.Contains(bridgeBody, "mpPluginBridge") || !strings.Contains(bridgeBody, "ResizeObserver") {
		t.Fatalf("bridge.js 内容缺少 mpPluginBridge 或 ResizeObserver")
	}
	for _, token := range []string{"getTokens", "setProperty", "removeProperty", "colorScheme", "isSafeCssTokenName"} {
		if !strings.Contains(bridgeBody, token) {
			t.Fatalf("bridge.js 缺少设计令牌安全同步实现标识: %s", token)
		}
	}
	if strings.Contains(bridgeBody, "innerHTML") || strings.Contains(strings.ToLower(bridgeBody), "<style") {
		t.Fatalf("bridge.js 严禁使用 innerHTML 或 <style> 注入方式写入 CSS 变量")
	}

	// 验证 docs/plugin-sdk/bridge.js 副本与宿主内置版本完全一致
	docCopy, err := os.ReadFile(filepath.Join("..", "..", "docs", "plugin-sdk", "bridge.js"))
	if err != nil {
		t.Fatalf("读取 docs/plugin-sdk/bridge.js 失败: %v", err)
	}
	if !bytes.Equal(docCopy, rrBridge.Body.Bytes()) {
		t.Fatalf("docs/plugin-sdk/bridge.js 与 /api/v1/plugin/bridge.js 源码副本不一致，请同步更新")
	}

	// 7b. 兼容 /plugin-bridge.js 别名路由
	reqBridgeAlias := httptest.NewRequest(http.MethodGet, "/plugin-bridge.js", nil)
	reqBridgeAlias.Header.Set("Origin", "null")
	rrBridgeAlias := httptest.NewRecorder()
	env.handler.ServeHTTP(rrBridgeAlias, reqBridgeAlias)
	if rrBridgeAlias.Code != http.StatusOK || !bytes.Equal(rrBridgeAlias.Body.Bytes(), rrBridge.Body.Bytes()) {
		t.Fatalf("GET /plugin-bridge.js 别名响应异常: code=%d", rrBridgeAlias.Code)
	}
	if rrBridgeAlias.Header().Get("Access-Control-Allow-Origin") != "*" || rrBridgeAlias.Header().Get("Cross-Origin-Resource-Policy") != "cross-origin" {
		t.Fatalf("/plugin-bridge.js 缺少跨域头: acao=%q corp=%q", rrBridgeAlias.Header().Get("Access-Control-Allow-Origin"), rrBridgeAlias.Header().Get("Cross-Origin-Resource-Policy"))
	}

	// 8. 带空格文件名的 302 重定向必须按分段转义，且跟随重定向后正常返回 200
	reqSpace := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets/HyruleCommunity/ui/my%20panel.html", nil)
	reqSpace.AddCookie(&http.Cookie{Name: "MoviePilot", Value: env.adminResTk})
	rrSpace := httptest.NewRecorder()
	env.handler.ServeHTTP(rrSpace, reqSpace)
	if rrSpace.Code != http.StatusFound {
		t.Fatalf("带空格 HTML 入口应返回 302，实际 %d", rrSpace.Code)
	}
	spaceLoc := rrSpace.Header().Get("Location")
	if !strings.HasSuffix(spaceLoc, "/HyruleCommunity/ui/my%20panel.html") {
		t.Fatalf("302 Location 必须对含空格分段执行 PathEscape，实际=%q", spaceLoc)
	}
	rrSpaceFollow := httptest.NewRecorder()
	env.handler.ServeHTTP(rrSpaceFollow, httptest.NewRequest(http.MethodGet, spaceLoc, nil))
	if rrSpaceFollow.Code != http.StatusOK || !strings.Contains(rrSpaceFollow.Body.String(), "space ok") {
		t.Fatalf("跟随带空格签名重定向失败: code=%d body=%q", rrSpaceFollow.Code, rrSpaceFollow.Body.String())
	}
}
