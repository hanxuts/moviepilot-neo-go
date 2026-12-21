package pluginhost_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestGroup3_BUG077_BUG168_RegistryEnabledAndAtomicSave(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:                filepath.Join(tmpDir, "plugins"),
		ConfigDir:                 tmpDir,
		AllowLocalRegistryForTest: true,
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	defer mgr.Shutdown(ctx)

	// BUG-077: 显式 enabled=false 必须保留 false
	disabled := false
	added, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{
		ID:              "bt3-disabled",
		Name:            "DisabledReg",
		URL:             "https://example.com/disabled/registry.json",
		Enabled:         false,
		EnabledOverride: &disabled,
	})
	if err != nil {
		t.Fatalf("AddRegistry 失败: %v", err)
	}
	if added.Enabled {
		t.Fatalf("BUG-077: AddRegistry 必须尊重 enabled=false，实际 enabled=true")
	}
	regs, _, _ := mgr.ListRegistries(ctx)
	foundDisabled := false
	for _, r := range regs {
		if r.ID == "bt3-disabled" {
			foundDisabled = true
			if r.Enabled {
				t.Fatalf("BUG-077: ListRegistries 读回 enabled 应为 false")
			}
		}
	}
	if !foundDisabled {
		t.Fatalf("未查回 bt3-disabled 插件源")
	}

	// BUG-168: 合法插件源 + 非法 download_proxy 必须原子失败，不得残留插件源
	badProxy := "://invalid-proxy"
	_, err = mgr.SaveRegistryAndProxy(ctx, &pluginhost.RegistrySource{
		ID:   "bt4d-tx-registry",
		Name: "BT4D-TxRegistry",
		URL:  "https://example.com/tx/registry.json",
	}, &badProxy)
	if err == nil {
		t.Fatalf("BUG-168: 非法 download_proxy 必须拒绝保存")
	}
	regsAfter, _, _ := mgr.ListRegistries(ctx)
	for _, r := range regsAfter {
		if r.ID == "bt4d-tx-registry" {
			t.Fatalf("BUG-168: 保存失败后不得残留脏插件源 %+v", r)
		}
	}
}

func TestGroup3_BUG091_ServeAssetSandboxesHTMLAndSVG(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	plugDir := filepath.Join(tmpDir, "plugins", "AssetSecDemo")
	if err := os.MkdirAll(filepath.Join(plugDir, "ui", "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `api_version: 1
runtime: binary
id: AssetSecDemo
name: AssetSecDemo
version: 1.0.0
binary: bin/dummy
permissions:
  - ui:esm
ui:
  mode: esm
  esm_entry: ui/dist/index.mjs
`
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(plugDir, "ui", "evil.html"), []byte(`<script>alert(1)</script>`), 0o644)
	_ = os.WriteFile(filepath.Join(plugDir, "ui", "evil.svg"), []byte(`<svg onload="alert(1)"/>`), 0o644)
	_ = os.WriteFile(filepath.Join(plugDir, "ui", "dist", "index.mjs"), []byte(`export default {}`), 0o644)

	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		ConfigDir:  tmpDir,
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)
	if _, err := mgr.Discover(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.UpdatePluginGrants(ctx, "AssetSecDemo", []string{pluginsdk.PermUIESM}, "admin"); err != nil {
		t.Fatalf("授予 AssetSecDemo ui:esm 权限失败: %v", err)
	}

	// HTML 面板需 inline 渲染以支持沙箱 iframe，但 CSP 严格不含 allow-same-origin，防止直接新标签访问触发主站同源 XSS
	recHTML := httptest.NewRecorder()
	reqHTML := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets/AssetSecDemo/ui/evil.html", nil)
	mgr.ServeAsset(recHTML, reqHTML, "AssetSecDemo", "ui/evil.html")
	if recHTML.Code != http.StatusOK {
		t.Fatalf("ServeAsset ui/evil.html 异常: %d", recHTML.Code)
	}
	if got := recHTML.Header().Get("Content-Security-Policy"); got != "sandbox allow-scripts allow-forms" || strings.Contains(got, "allow-same-origin") {
		t.Fatalf("BUG-091: ui/evil.html 必须返回无 allow-same-origin 的 sandbox CSP，实际=%q", got)
	}
	if got := recHTML.Header().Get("Content-Disposition"); got != "inline" {
		t.Fatalf("ui/evil.html 必须返回 Content-Disposition: inline 以支持 iframe 渲染，实际=%q", got)
	}
	if got := recHTML.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("ui/evil.html 必须保留 X-Content-Type-Options: nosniff，实际=%q", got)
	}

	// SVG 等非 HTML 主动内容继续强制 sandbox + attachment
	recSVG := httptest.NewRecorder()
	reqSVG := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets/AssetSecDemo/ui/evil.svg", nil)
	mgr.ServeAsset(recSVG, reqSVG, "AssetSecDemo", "ui/evil.svg")
	if recSVG.Code != http.StatusOK {
		t.Fatalf("ServeAsset ui/evil.svg 异常: %d", recSVG.Code)
	}
	if got := recSVG.Header().Get("Content-Security-Policy"); got != "sandbox" {
		t.Fatalf("BUG-091: ui/evil.svg 必须返回 Content-Security-Policy: sandbox，实际=%q", got)
	}
	if got := recSVG.Header().Get("Content-Disposition"); !strings.HasPrefix(got, "attachment;") {
		t.Fatalf("BUG-091: ui/evil.svg 必须返回 Content-Disposition: attachment，实际=%q", got)
	}

	// 正常 ESM .mjs 必须保留内联加载能力
	recJS := httptest.NewRecorder()
	reqJS := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets/AssetSecDemo/ui/dist/index.mjs", nil)
	mgr.ServeAsset(recJS, reqJS, "AssetSecDemo", "ui/dist/index.mjs")
	if recJS.Code != http.StatusOK {
		t.Fatalf("ServeAsset .mjs 失败: %d", recJS.Code)
	}
	if recJS.Header().Get("Content-Disposition") != "" {
		t.Fatalf("正常 .mjs 不应设置 Content-Disposition: attachment")
	}
}

func TestGroup3_BUG208_SanitizeActionPathBlocksTraversal(t *testing.T) {
	badPaths := []string{
		"/../../_internal/health",
		"/%2e%2e%2f%2e%2e%2f_internal%2fhealth",
		"/%2E%2E/_internal/stop",
		"/_internal/health",
		"/_proxy/secret",
		"/foo/../../_internal/health",
		"/foo\\bar",
		"/foo?a=1",
	}
	for _, p := range badPaths {
		if _, err := pluginhost.SanitizePluginActionPath(p); err == nil {
			t.Fatalf("BUG-208: 非法动作路径 %q 必须被拒绝", p)
		}
	}
	if got, err := pluginhost.SanitizePluginActionPath("/overview/stats"); err != nil || got != "/overview/stats" {
		t.Fatalf("合法动作路径应通过: got=%q err=%v", got, err)
	}
}

func TestGroup3_BUG105_BUG106_BUG107_BUG191_RealPluginProcessRegression(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	pluginDir := filepath.Join(pluginsDir, "SecTestPlugin")
	if err := os.MkdirAll(filepath.Join(pluginDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(pluginDir, "ui", "dist"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 构建一个真实小型测试插件：支持 KV 读写、Init 失败模拟、导出环境变量
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	plugMain := `package main

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type secPlugin struct {
	host *pluginsdk.HostClient
}

func (p *secPlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion: 1,
		Runtime:    "binary",
		ID:         "SecTestPlugin",
		Name:       "SecTestPlugin",
		Version:    "1.0.0",
		Binary:     "bin/sec-plugin",
		Permissions: []string{
			pluginsdk.PermKVRead,
			pluginsdk.PermKVWrite,
			pluginsdk.PermConfigRead,
		},
	}
}

func (p *secPlugin) Init(_ context.Context, host *pluginsdk.HostClient, req pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	p.host = host
	if req.Config != nil {
		if fail, ok := req.Config["fail"].(bool); ok && fail {
			return nil, errors.New("forced init failure")
		}
	}
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}

func (p *secPlugin) HandleAction(ctx context.Context, req *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	switch req.Action {
	case "/env":
		envMap := map[string]string{}
		for _, kv := range os.Environ() {
			k, v, ok := strings.Cut(kv, "=")
			if ok {
				envMap[k] = v
			}
		}
		return pluginsdk.OK(envMap)
	case "/kv-test":
		if err := p.host.KVSet(ctx, "a%2Fb", "encoded"); err != nil {
			return pluginsdk.JSON(500, pluginsdk.APIResponse{Success: false, Message: err.Error()})
		}
		if err := p.host.KVSet(ctx, "a/b", "slash"); err != nil {
			return pluginsdk.JSON(500, pluginsdk.APIResponse{Success: false, Message: err.Error()})
		}
		if err := p.host.KVSet(ctx, "100%", "percent"); err != nil {
			return pluginsdk.JSON(500, pluginsdk.APIResponse{Success: false, Message: err.Error()})
		}
		var v1, v2, v3 string
		_, err1 := p.host.KVGet(ctx, "a%2Fb", &v1)
		_, err2 := p.host.KVGet(ctx, "a/b", &v2)
		_, err3 := p.host.KVGet(ctx, "100%", &v3)
		if err1 != nil || err2 != nil || err3 != nil {
			return pluginsdk.JSON(500, pluginsdk.APIResponse{Success: false, Message: "kv get failed"})
		}
		return pluginsdk.OK(map[string]string{"encoded": v1, "slash": v2, "percent": v3})
	default:
		return nil
	}
}

func (p *secPlugin) Stop(_ context.Context) error { return nil }

func main() {
	_ = pluginsdk.Serve(&secPlugin{})
}
`
	binOut := filepath.Join(pluginDir, "bin", "sec-plugin")
	buildTempGoPlugin(t, repoRoot, plugMain, binOut)

	manifestV1 := `api_version: 1
runtime: binary
id: SecTestPlugin
name: SecTestPlugin
version: 1.0.0
binary: bin/sec-plugin
ui:
  mode: esm
  esm_entry: ui/dist/index.mjs
permissions:
  - kv:read
  - kv:write
  - config:read
`
	if err := os.WriteFile(filepath.Join(pluginDir, "manifest.yaml"), []byte(manifestV1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "ui", "dist", "index.mjs"), []byte(`export const v = 1;`), 0o644); err != nil {
		t.Fatal(err)
	}

	// BUG-191：在宿主设置哨兵秘密环境变量
	t.Setenv("MP_ENVTEST_HOST_SECRET", "top-secret-host-token")

	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir: pluginsDir,
		ConfigDir:  tmpDir,
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	if err := mgr.StartAll(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.UpdatePluginGrants(ctx, "SecTestPlugin", []string{
		pluginsdk.PermKVRead,
		pluginsdk.PermKVWrite,
		pluginsdk.PermConfigRead,
	}, "admin"); err != nil {
		t.Fatalf("授权测试插件权限失败: %v", err)
	}

	// 1. BUG-191 验证：插件子进程绝不能继承 MP_ENVTEST_HOST_SECRET
	status, rawEnv, _, err := mgr.InvokeAction(ctx, "SecTestPlugin", "/env", http.MethodGet, nil, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("调用 /env 失败: status=%d err=%v body=%s", status, err, string(rawEnv))
	}
	if strings.Contains(string(rawEnv), "MP_ENVTEST_HOST_SECRET") || strings.Contains(string(rawEnv), "top-secret-host-token") {
		t.Fatalf("BUG-191: 插件子进程泄露了宿主敏感环境变量: %s", string(rawEnv))
	}

	// 2. BUG-105 验证：KV 键 a%2Fb、a/b、100% 各自独立，不发生双重解码碰撞
	status, rawKV, _, err := mgr.InvokeAction(ctx, "SecTestPlugin", "/kv-test", http.MethodPost, nil, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("BUG-105: KV 特殊字符测试失败: status=%d err=%v body=%s", status, err, string(rawKV))
	}
	var kvResp struct {
		Success bool              `json:"success"`
		Data    map[string]string `json:"data"`
	}
	_ = json.Unmarshal(rawKV, &kvResp)
	if kvResp.Data["encoded"] != "encoded" || kvResp.Data["slash"] != "slash" || kvResp.Data["percent"] != "percent" {
		t.Fatalf("BUG-105: KV 键发生碰撞或错误解码: %+v", kvResp.Data)
	}

	// 3. BUG-106 验证：SavePluginConfig 当 init 失败时自动回滚至旧配置
	if err := mgr.SavePluginConfig(ctx, "SecTestPlugin", map[string]any{"mode": "good"}); err != nil {
		t.Fatalf("保存合法配置失败: %v", err)
	}
	if err := mgr.SavePluginConfig(ctx, "SecTestPlugin", map[string]any{"fail": true, "mode": "bad"}); err == nil {
		t.Fatalf("BUG-106: 触发 init 失败的配置保存应返回错误")
	}
	cfgAfter, err := mgr.GetPluginConfig(ctx, "SecTestPlugin")
	if err != nil {
		t.Fatal(err)
	}
	if cfgAfter["mode"] != "good" || cfgAfter["fail"] != nil {
		t.Fatalf("BUG-106: init 失败后配置未回滚至旧快照，实际=%+v", cfgAfter)
	}

	// 4. BUG-107 验证：更新 manifest + UI 并 ReloadPlugin 后 AssetsVersion 必须更新
	d1 := mgr.GetPluginDetail("SecTestPlugin")
	if d1 == nil || d1.AssetsVersion == "" {
		t.Fatalf("获取 v1 详情失败: %+v", d1)
	}
	manifestV2 := strings.Replace(manifestV1, "version: 1.0.0", "version: 2.0.0", 1)
	_ = os.WriteFile(filepath.Join(pluginDir, "manifest.yaml"), []byte(manifestV2), 0o644)
	_ = os.WriteFile(filepath.Join(pluginDir, "ui", "dist", "index.mjs"), []byte(`export const v = 2;`), 0o644)
	if err := mgr.ReloadPlugin(ctx, "SecTestPlugin"); err != nil {
		t.Fatalf("ReloadPlugin 失败: %v", err)
	}
	d2 := mgr.GetPluginDetail("SecTestPlugin")
	if d2 == nil || d2.Version != "2.0.0" || d2.AssetsVersion == d1.AssetsVersion {
		t.Fatalf("BUG-107: Reload 后 AssetsVersion 未失效重算: v1=%s v2=%s ver=%s", d1.AssetsVersion, d2.AssetsVersion, d2.Version)
	}

	// 5. BUG-208 验证：通过 InvokeAction 路径穿越到 _internal/health 必须被拦截
	stTrav, _, _, errTrav := mgr.InvokeAction(ctx, "SecTestPlugin", "/../../_internal/health", http.MethodGet, nil, nil)
	if errTrav == nil || stTrav != http.StatusBadRequest {
		t.Fatalf("BUG-208: 路径穿越到 _internal 必须返回 400 错误，实际 status=%d err=%v", stTrav, errTrav)
	}
}

func TestGroup3_BUG068_ConcurrentInstallSingleflightConflict(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	platformKey := runtime.GOOS + "/" + runtime.GOARCH

	// 构建一个带人为下载延迟的本地 registry，用于可靠触发并发 Install 单飞冲突
	downloadStarted := make(chan struct{})
	releaseDownload := make(chan struct{})
	var once sync.Once

	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	var srvURL string
	mux := http.NewServeMux()
	buildIdx := func() []byte {
		idx := pluginsdk.RegistryIndex{
			SchemaVersion: 1,
			Name:          "TestOfficial",
			Plugins: []pluginsdk.RegistryPlugin{
				{
					ID:         "FlightDemo",
					Name:       "FlightDemo",
					Version:    "1.0.0",
					APIVersion: 1,
					Runtime:    "binary",
					Artifacts: map[string]pluginsdk.RegistryArtifact{
						platformKey: {URL: srvURL + "/pkg.tar.gz", SHA256: strings.Repeat("0", 64)},
					},
				},
			},
		}
		b, _ := json.Marshal(idx)
		return b
	}
	mux.HandleFunc("/official/registry.json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(buildIdx())
	})
	mux.HandleFunc("/official/registry.json.sig", func(w http.ResponseWriter, _ *http.Request) {
		sig := ed25519.Sign(priv, buildIdx())
		_, _ = w.Write([]byte(hex.EncodeToString(sig)))
	})
	mux.HandleFunc("/pkg.tar.gz", func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(downloadStarted) })
		<-releaseDownload
		w.WriteHeader(http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:                filepath.Join(tmpDir, "plugins"),
		ConfigDir:                 tmpDir,
		OfficialRegistryURL:       srvURL + "/official/registry.json",
		OfficialPublicKey:         hex.EncodeToString(pub),
		AllowLocalRegistryForTest: true,
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	errCh := make(chan error, 1)
	go func() {
		_, ierr := mgr.Install(ctx, pluginhost.InstallRequest{
			RegistryID: "official",
			PluginID:   "FlightDemo",
		})
		errCh <- ierr
	}()

	select {
	case <-downloadStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("首个安装请求未按预期进入下载阶段")
	}

	// 第二个并发安装必须立即被单飞锁拒绝并返回 ErrPluginInstallInProgress
	_, dupErr := mgr.Install(ctx, pluginhost.InstallRequest{
		RegistryID: "official",
		PluginID:   "FlightDemo",
	})
	close(releaseDownload)
	<-errCh

	if !errors.Is(dupErr, pluginhost.ErrPluginInstallInProgress) {
		t.Fatalf("BUG-068: 并发重复安装同一插件必须返回 ErrPluginInstallInProgress，实际=%v", dupErr)
	}
}
