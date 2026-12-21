package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParityP1A_SystemSettingAPITokenHotSyncAndClear(t *testing.T) {
	env := newGroup3Bug058Env(t)

	// 1. 初始令牌有效
	rrInit := doReqG3(t, env.handler, http.MethodGet, "/api/v1/system/setting/CustomIdentifiers", "", env.apiToken, "")
	if rrInit.Code != http.StatusOK {
		t.Fatalf("初始 API_TOKEN 应鉴权通过 (200)，实际=%d body=%s", rrInit.Code, rrInit.Body.String())
	}

	// 2. 通过 POST /api/v1/system/setting/API_TOKEN 热更新新令牌
	const hotTok = "parity_p1a_setting_hot_tok_002"
	rrSet := doReqG3(t, env.handler, http.MethodPost, "/api/v1/system/setting/API_TOKEN", env.adminJWT, "", `"`+hotTok+`"`)
	if rrSet.Code != http.StatusOK {
		t.Fatalf("POST /api/v1/system/setting/API_TOKEN 失败: %d body=%s", rrSet.Code, rrSet.Body.String())
	}

	// 旧令牌立即失效，新令牌立即热生效
	if rrOld := doReqG3(t, env.handler, http.MethodGet, "/api/v1/system/setting/CustomIdentifiers", "", env.apiToken, ""); rrOld.Code != http.StatusUnauthorized {
		t.Fatalf("更新后旧 API_TOKEN 必须立即失效 (401)，实际=%d", rrOld.Code)
	}
	if rrNew := doReqG3(t, env.handler, http.MethodGet, "/api/v1/system/setting/CustomIdentifiers", "", hotTok, ""); rrNew.Code != http.StatusOK {
		t.Fatalf("更新后新 API_TOKEN 必须立即热生效 (200)，实际=%d body=%s", rrNew.Code, rrNew.Body.String())
	}

	// /system/env?reveal=tokens 与 /system/setting/API_TOKEN?reveal=1 立即同步一致
	rrEnv := doReqG3(t, env.handler, http.MethodGet, "/api/v1/system/env?reveal=tokens", env.adminJWT, "", "")
	if rrEnv.Code != http.StatusOK || !strings.Contains(rrEnv.Body.String(), hotTok) {
		t.Fatalf("/system/env?reveal=tokens 未反映新 API_TOKEN: code=%d body=%s", rrEnv.Code, rrEnv.Body.String())
	}
	rrGetSetting := doReqG3(t, env.handler, http.MethodGet, "/api/v1/system/setting/API_TOKEN?reveal=1", env.adminJWT, "", "")
	if rrGetSetting.Code != http.StatusOK || !strings.Contains(rrGetSetting.Body.String(), hotTok) {
		t.Fatalf("/system/setting/API_TOKEN?reveal=1 未反映新 API_TOKEN: code=%d body=%s", rrGetSetting.Code, rrGetSetting.Body.String())
	}
	rrGetMasked := doReqG3(t, env.handler, http.MethodGet, "/api/v1/system/setting/API_TOKEN", env.adminJWT, "", "")
	if rrGetMasked.Code != http.StatusOK || strings.Contains(rrGetMasked.Body.String(), hotTok) {
		t.Fatalf("不带 reveal 时 /system/setting/API_TOKEN 不得返回明文: code=%d body=%s", rrGetMasked.Code, rrGetMasked.Body.String())
	}

	// 3. 传入掩码占位符不覆写原令牌
	rrMask := doReqG3(t, env.handler, http.MethodPost, "/api/v1/system/setting/API_TOKEN", env.adminJWT, "", `"******"`)
	if rrMask.Code != http.StatusOK {
		t.Fatalf("提交掩码占位符应安全跳过 (200)，实际=%d body=%s", rrMask.Code, rrMask.Body.String())
	}
	if rrStill := doReqG3(t, env.handler, http.MethodGet, "/api/v1/system/setting/CustomIdentifiers", "", hotTok, ""); rrStill.Code != http.StatusOK {
		t.Fatalf("提交掩码占位符后原令牌应保持有效，实际=%d", rrStill.Code)
	}

	// 4. 非字符串载荷必须拒绝 (400)
	if rrBad := doReqG3(t, env.handler, http.MethodPost, "/api/v1/system/setting/API_TOKEN", env.adminJWT, "", `12345`); rrBad.Code != http.StatusBadRequest {
		t.Fatalf("非字符串 API_TOKEN 必须返回 400，实际=%d", rrBad.Code)
	}

	// 5. 通过 /system/setting/API_TOKEN 清空为 "" 后立即失效，且 Env:API_TOKEN="" 落盘
	rrClear := doReqG3(t, env.handler, http.MethodPost, "/api/v1/system/setting/API_TOKEN", env.adminJWT, "", `""`)
	if rrClear.Code != http.StatusOK {
		t.Fatalf("清空 API_TOKEN 失败: %d body=%s", rrClear.Code, rrClear.Body.String())
	}
	if rrCleared := doReqG3(t, env.handler, http.MethodGet, "/api/v1/system/setting/CustomIdentifiers", "", hotTok, ""); rrCleared.Code != http.StatusUnauthorized {
		t.Fatalf("清空后 API_TOKEN 必须立即失效 (401)，实际=%d", rrCleared.Code)
	}
	rrEnvAfter := doReqG3(t, env.handler, http.MethodGet, "/api/v1/system/env?reveal=tokens", env.adminJWT, "", "")
	var envResp struct {
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(rrEnvAfter.Body.Bytes(), &envResp); err != nil {
		t.Fatal(err)
	}
	if envResp.Data["API_TOKEN"] != "" {
		t.Fatalf("清空后 /system/env API_TOKEN 必须为空串，实际=%v", envResp.Data["API_TOKEN"])
	}
}

func TestParityP1A_PluginUIESMFailClosedAPI(t *testing.T) {
	env := newGroup3Bug058Env(t)

	// 准备两个插件：未声明 ui:esm 的插件 + 已声明 ui:esm（可授权与撤销）的插件
	noDeclDir := filepath.Join(env.tmpDir, "plugins", "NoUIESMPlug")
	_ = os.MkdirAll(filepath.Join(noDeclDir, "ui", "dist"), 0o755)
	_ = os.WriteFile(filepath.Join(noDeclDir, "manifest.yaml"), []byte(`api_version: 1
runtime: binary
id: NoUIESMPlug
name: NoUIESMPlug
version: 1.0.0
binary: bin/p
icon: icon.png
ui:
  mode: hybrid
  esm_entry: ui/dist/index.mjs
  iframe_entry: ui/panel.html
`), 0o644)
	_ = os.WriteFile(filepath.Join(noDeclDir, "icon.png"), []byte("\x89PNG\r\n\x1a\n"), 0o644)
	_ = os.WriteFile(filepath.Join(noDeclDir, "ui", "dist", "index.mjs"), []byte("export default {}"), 0o644)
	_ = os.WriteFile(filepath.Join(noDeclDir, "ui", "panel.html"), []byte("<html>no-perm</html>"), 0o644)

	revokableDir := filepath.Join(env.tmpDir, "plugins", "RevokableUIPlug")
	_ = os.MkdirAll(filepath.Join(revokableDir, "ui", "dist"), 0o755)
	_ = os.WriteFile(filepath.Join(revokableDir, "manifest.yaml"), []byte(`api_version: 1
runtime: binary
id: RevokableUIPlug
name: RevokableUIPlug
version: 1.0.0
binary: bin/p
permissions:
  - ui:esm
ui:
  mode: hybrid
  esm_entry: ui/dist/index.mjs
  iframe_entry: ui/panel.html
`), 0o644)
	_ = os.WriteFile(filepath.Join(revokableDir, "ui", "dist", "index.mjs"), []byte("export const v = 1;"), 0o644)
	_ = os.WriteFile(filepath.Join(revokableDir, "ui", "panel.html"), []byte("<html>revokable</html>"), 0o644)

	if _, err := env.pluginMgr.Discover(context.Background()); err != nil {
		t.Fatal(err)
	}

	// 1. 未声明 ui:esm：请求 HTML 入口严禁 302 签发签名链接，必须直接 403；请求 .mjs 同样 403；仅光栅 icon.png 200
	reqNoHTML := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets/NoUIESMPlug/ui/panel.html", nil)
	reqNoHTML.AddCookie(&http.Cookie{Name: "MoviePilot", Value: env.adminResTk})
	rrNoHTML := httptest.NewRecorder()
	env.handler.ServeHTTP(rrNoHTML, reqNoHTML)
	if rrNoHTML.Code != http.StatusForbidden {
		t.Fatalf("未声明 ui:esm 请求 HTML 必须直接 403（不得 302 签发 token），实际=%d loc=%q", rrNoHTML.Code, rrNoHTML.Header().Get("Location"))
	}

	rrNoJS := doReqG3(t, env.handler, http.MethodGet, "/api/v1/plugin/assets/NoUIESMPlug/ui/dist/index.mjs", env.adminJWT, "", "")
	if rrNoJS.Code != http.StatusForbidden {
		t.Fatalf("未声明 ui:esm 请求 ESM 必须返回 403，实际=%d", rrNoJS.Code)
	}

	rrIcon := doReqG3(t, env.handler, http.MethodGet, "/api/v1/plugin/assets/NoUIESMPlug/icon.png", env.adminJWT, "", "")
	if rrIcon.Code != http.StatusOK {
		t.Fatalf("未授权插件的光栅 icon.png 应返回 200，实际=%d", rrIcon.Code)
	}

	// 2. 已声明插件：授权前 403 -> 授权后 302 签发并可访问签名资产 -> 撤销后同一未过期签名 URL 立即 403
	rrPending := doReqG3(t, env.handler, http.MethodGet, "/api/v1/plugin/assets/RevokableUIPlug/ui/dist/index.mjs", env.adminJWT, "", "")
	if rrPending.Code != http.StatusForbidden {
		t.Fatalf("待授权插件访问 ESM 必须返回 403，实际=%d", rrPending.Code)
	}

	rrGrant := doReqG3(t, env.handler, http.MethodPost, "/api/v1/plugin/RevokableUIPlug/grants", env.adminJWT, "", `{"granted":["ui:esm"]}`)
	if rrGrant.Code != http.StatusOK {
		t.Fatalf("授予 ui:esm 失败: %d body=%s", rrGrant.Code, rrGrant.Body.String())
	}

	reqTop := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets/RevokableUIPlug/ui/panel.html", nil)
	reqTop.AddCookie(&http.Cookie{Name: "MoviePilot", Value: env.adminResTk})
	rrTop := httptest.NewRecorder()
	env.handler.ServeHTTP(rrTop, reqTop)
	if rrTop.Code != http.StatusFound {
		t.Fatalf("已授权插件请求 HTML 应 302 重定向到签名资产，实际=%d", rrTop.Code)
	}
	signedLoc := rrTop.Header().Get("Location")
	if !strings.HasPrefix(signedLoc, "/api/v1/plugin/assets-signed/") {
		t.Fatalf("签名路径异常: %q", signedLoc)
	}
	rrSignedOK := doReqG3(t, env.handler, http.MethodGet, signedLoc, "", "", "")
	if rrSignedOK.Code != http.StatusOK {
		t.Fatalf("已授权签名 HTML 应返回 200，实际=%d", rrSignedOK.Code)
	}

	// 撤销 ui:esm 授权后，未过期的签名 URL 立即被 403 拦截
	rrRevoke := doReqG3(t, env.handler, http.MethodPost, "/api/v1/plugin/RevokableUIPlug/grants", env.adminJWT, "", `{"granted":[]}`)
	if rrRevoke.Code != http.StatusOK {
		t.Fatalf("撤销 ui:esm 失败: %d body=%s", rrRevoke.Code, rrRevoke.Body.String())
	}
	rrSignedRevoked := doReqG3(t, env.handler, http.MethodGet, signedLoc, "", "", "")
	if rrSignedRevoked.Code != http.StatusForbidden {
		t.Fatalf("撤销 ui:esm 后未过期的签名资产 URL 必须立即返回 403，实际=%d", rrSignedRevoked.Code)
	}
}
