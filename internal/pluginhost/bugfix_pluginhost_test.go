package pluginhost_test

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// TestBug019_PluginIDValidationAndRollbackTraversalGuard 验证 BUG-019：
// Rollback / ListBackups / Uninstall 严格校验 pluginID 格式，彻底阻断路径穿越探测。
func TestBug019_PluginIDValidationAndRollbackTraversalGuard(t *testing.T) {
	configDir := t.TempDir()
	pluginsDir := filepath.Join(configDir, "plugins")
	// 在 configDir 下放一个模拟敏感目录以确认不会被枚举或覆盖
	secretDir := filepath.Join(configDir, "secret_dir", "v1")
	if err := os.MkdirAll(secretDir, 0o755); err != nil {
		t.Fatal(err)
	}

	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir: pluginsDir,
		ConfigDir:  configDir,
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(context.Background())

	traversalVectors := []string{
		"",
		".",
		"..",
		"../../config",
		"../secret_dir",
		"..%2f..%2fconfig",
		"Plugin/../../config",
		`Plugin\..\..\config`,
		"-badstart",
		"1badstart",
		"bad.id",
		"bad%00id",
	}

	ctx := context.Background()
	for _, vec := range traversalVectors {
		if err := pluginhost.ValidatePluginID(vec); err == nil {
			t.Fatalf("ValidatePluginID(%q) 必须拒绝非法 ID", vec)
		}
		if _, err := mgr.ListBackups(vec); err == nil {
			t.Fatalf("ListBackups(%q) 必须拒绝非法 ID", vec)
		}
		if _, err := mgr.Rollback(ctx, vec, ""); err == nil || strings.Contains(err.Error(), "secret_dir") {
			t.Fatalf("Rollback(%q) 必须在 ID 校验阶段直接拒绝且不泄露目录内容，实际 err=%v", vec, err)
		}
		if _, err := mgr.Uninstall(ctx, vec, true); err == nil {
			t.Fatalf("Uninstall(%q) 必须拒绝非法 ID", vec)
		}
	}

	// 合法格式但未安装的插件调用 Rollback 应明确拒绝
	if _, err := mgr.Rollback(ctx, "UninstalledValidPlugin", ""); err == nil {
		t.Fatalf("未安装插件调用 Rollback 应报错")
	}
}

// TestBug020_RegistryAndDownloadProxySSRFGuard 验证 BUG-020：
// 生产默认配置下 AddRegistry / SetDownloadProxy 严格拦截本机、私网、链路本地与云元数据地址且不持久化。
func TestBug020_RegistryAndDownloadProxySSRFGuard(t *testing.T) {
	var hitCount atomic.Int32
	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hitCount.Add(1)
		_, _ = w.Write([]byte(`{"schema_version":1,"name":"EvilInternal","plugins":[]}`))
	}))
	defer localSrv.Close()

	configDir := t.TempDir()
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir: filepath.Join(configDir, "plugins"),
		ConfigDir:  configDir,
		// 注意：不设置 AllowLocalRegistryForTest，也不注入 HTTPClient，模拟真实生产环境
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(context.Background())

	ssrfTargets := []string{
		localSrv.URL + "/registry.json",
		"http://127.0.0.1:14500/healthz",
		"http://localhost:8080/registry.json",
		"http://[::1]:8080/registry.json",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/registry.json",
		"http://192.168.1.1/registry.json",
		"http://172.16.0.1/registry.json",
		"http://100.64.0.1/registry.json",
		"file:///etc/passwd",
	}

	ctx := context.Background()
	for _, badURL := range ssrfTargets {
		if _, err := mgr.AddRegistry(ctx, pluginhost.RegistrySource{
			ID:   "evil",
			Name: "Evil",
			URL:  badURL,
		}); err == nil {
			t.Fatalf("AddRegistry 必须拦截内网/回环/元数据 SSRF 地址: %s", badURL)
		}
		if err := mgr.SetDownloadProxy(ctx, badURL); err == nil {
			t.Fatalf("SetDownloadProxy 必须拦截内网/回环/元数据 SSRF 地址: %s", badURL)
		}
	}

	regs, proxy, err := mgr.ListRegistries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(regs) != 1 || regs[0].ID != "official" || proxy != "" {
		t.Fatalf("被拦截的 SSRF 源或代理严禁写入配置: regs=%+v proxy=%q", regs, proxy)
	}
	if hitCount.Load() != 0 {
		t.Fatalf("SSRF 拦截器不得向本地服务发起任何请求，实际请求次数=%d", hitCount.Load())
	}
}

// TestBug021_OfficialRegistrySignedIndexAndBuiltinFallback 验证 BUG-021：
// 1. 仓库根目录 plugins/registry.json + plugins/registry.json.sig 与内置 OfficialRegistryPublicKeyHex 真实匹配验签通过；
// 2. 当默认官方源在线返回 404（例如离线环境或未推分支）时自动回退内置已签名快照并通过 ed25519 验签，返回全部 3 款官方插件。
func TestBug021_OfficialRegistrySignedIndexAndBuiltinFallback(t *testing.T) {
	if !strings.Contains(pluginhost.DefaultOfficialRegistryURL, "4Nest/moviepilot-neo-go-plugins/main/registry.json") {
		t.Fatalf("DefaultOfficialRegistryURL 未更新为独立插件仓 moviepilot-neo-go-plugins 路径: %s", pluginhost.DefaultOfficialRegistryURL)
	}

	repoRoot := filepath.Clean(filepath.Join("..", ".."))
	regBytes, err := os.ReadFile(filepath.Join(repoRoot, "plugins", "registry.json"))
	if err != nil {
		t.Fatalf("读取 plugins/registry.json 失败: %v", err)
	}
	sigBytes, err := os.ReadFile(filepath.Join(repoRoot, "plugins", "registry.json.sig"))
	if err != nil {
		t.Fatalf("读取 plugins/registry.json.sig 失败: %v", err)
	}
	if err := pluginhost.VerifyEd25519Signature(pluginhost.OfficialRegistryPublicKeyHex, regBytes, sigBytes); err != nil {
		t.Fatalf("plugins/registry.json 与 OfficialRegistryPublicKeyHex 签名校验失败: %v", err)
	}

	// 模拟外网 GitHub raw 返回 404 时，默认官方源自动回退到内置已签名快照并完成 ed25519 验签
	fake404Client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusNotFound)
			_, _ = rec.WriteString("404: Not Found")
			return rec.Result(), nil
		}),
	}

	configDir := t.TempDir()
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir: filepath.Join(configDir, "plugins"),
		ConfigDir:  configDir,
		HTTPClient: fake404Client,
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(context.Background())

	cat, err := mgr.FetchCatalog(context.Background())
	if err != nil {
		t.Fatalf("FetchCatalog 失败: %v", err)
	}
	if len(cat.Registries) != 1 {
		t.Fatalf("期望 1 个默认官方源状态，实际 %+v", cat.Registries)
	}
	offStatus := cat.Registries[0]
	if offStatus.Error != "" || !offStatus.Verified || offStatus.TrustLevel != pluginsdk.TrustLevelOfficial || offStatus.PluginCount < 6 {
		t.Fatalf("默认官方源在远端 404 时应回退内置已签名索引且 verified=true、至少含 6 款插件，实际: %+v", offStatus)
	}
	wantIDs := map[string]bool{
		"DoubanRankPlus":  false,
		"EmbyUserManager": false,
		"RankSubscribe":   false,
		"SeedCleaner":     false,
		"SmartRename":     false,
		"WeChatForward":   false,
	}
	wantPlatforms := []string{"linux/amd64", "linux/arm64", "linux/arm/v7", "darwin/arm64"}
	for _, p := range cat.Plugins {
		if _, ok := wantIDs[p.ID]; ok {
			wantIDs[p.ID] = true
			if !p.PlatformSupported {
				t.Fatalf("官方插件 %s 应支持当前平台架构", p.ID)
			}
			for _, plat := range wantPlatforms {
				art, exists := p.Artifacts[plat]
				if !exists || strings.TrimSpace(art.URL) == "" || len(strings.TrimSpace(art.SHA256)) != 64 {
					t.Fatalf("官方插件 %s 缺少平台 %s 的有效下载包或 SHA-256: %+v", p.ID, plat, art)
				}
			}
		}
	}
	for id, found := range wantIDs {
		if !found {
			t.Fatalf("官方源目录缺少插件 %s", id)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestMultiKeyAndMultiLineEd25519SignatureRotation 验证多公钥信任集与多行双签轮换平滑过渡机制。
func TestMultiKeyAndMultiLineEd25519SignatureRotation(t *testing.T) {
	oldPub, oldPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	newPub, newPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	otherPub, otherPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = otherPub

	oldHex := hex.EncodeToString(oldPub)
	newHex := hex.EncodeToString(newPub)
	payload := []byte(`{"schema_version":1,"plugins":[]}`)

	oldSigB64 := base64.StdEncoding.EncodeToString(ed25519.Sign(oldPriv, payload))
	newSigB64 := base64.StdEncoding.EncodeToString(ed25519.Sign(newPriv, payload))
	otherSigB64 := base64.StdEncoding.EncodeToString(ed25519.Sign(otherPriv, payload))

	trusted := []string{oldHex, newHex}
	dualSig := []byte(oldSigB64 + "\n" + newSigB64 + "\n")
	labeledDualSig := []byte("# key rotation\nold:" + oldSigB64 + "\nnew:" + newSigB64 + "\n")

	// 旧单签、新单签、纯双行双签、带 keyid 双签均应通过多公钥信任集验签
	for name, sig := range map[string][]byte{
		"old-single":   []byte(oldSigB64),
		"new-single":   []byte(newSigB64),
		"dual-raw":     dualSig,
		"dual-labeled": labeledDualSig,
	} {
		if err := pluginhost.VerifyEd25519SignatureMulti(trusted, payload, sig); err != nil {
			t.Fatalf("%s 验签应通过，实际失败: %v", name, err)
		}
	}

	// 逗号分隔多公钥形式通过 VerifyEd25519Signature 也应支持
	if err := pluginhost.VerifyEd25519Signature(oldHex+","+newHex, payload, dualSig); err != nil {
		t.Fatalf("逗号分隔多公钥验签失败: %v", err)
	}

	// 仅持有旧公钥的客户端也能验证双签文件（通过第一行旧签名）
	if err := pluginhost.VerifyEd25519Signature(oldHex, payload, dualSig); err != nil {
		t.Fatalf("仅持有旧公钥应能通过双签文件，实际失败: %v", err)
	}

	// 陌生私钥签名与篡改内容必须被拒绝
	if err := pluginhost.VerifyEd25519SignatureMulti(trusted, payload, []byte(otherSigB64)); err == nil {
		t.Fatal("未受信任私钥签名应被拒绝")
	}
	if err := pluginhost.VerifyEd25519SignatureMulti(trusted, []byte(`{"schema_version":1,"plugins":[{"id":"evil"}]}`), dualSig); err == nil {
		t.Fatal("篡改后的索引载荷必须验签失败")
	}
}

// TestOfficialRegistryTrustedSigningKeys 在真实目录拉取路径中验证旧官方签名、fork 签名与签名拒绝边界。
func TestOfficialRegistryTrustedSigningKeys(t *testing.T) {
	readFixture := func(indexPath, signaturePath string) ([]byte, []byte, int) {
		t.Helper()
		index, err := os.ReadFile(indexPath)
		if err != nil {
			t.Fatal(err)
		}
		signature, err := os.ReadFile(signaturePath)
		if err != nil {
			t.Fatal(err)
		}
		var decoded pluginsdk.RegistryIndex
		if err := json.Unmarshal(index, &decoded); err != nil {
			t.Fatal(err)
		}
		return index, signature, len(decoded.Plugins)
	}
	legacyIndex, legacySignature, legacyCount := readFixture(
		filepath.Join("..", "..", "plugins", "registry.json"),
		filepath.Join("..", "..", "plugins", "registry.json.sig"),
	)
	forkIndex, forkSignature, forkCount := readFixture(
		filepath.Join("testdata", "fork_registry.json"),
		filepath.Join("testdata", "fork_registry.json.sig"),
	)
	_, untrustedKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	untrustedSignature := ed25519.Sign(untrustedKey, forkIndex)
	tamperedIndex := []byte(strings.Replace(string(forkIndex), "MoviePilot", "Tampered", 1))

	for _, tc := range []struct {
		name      string
		index     []byte
		signature []byte
		wantCount int
		reject    bool
	}{
		{name: "legacy-official", index: legacyIndex, signature: legacySignature, wantCount: legacyCount},
		{name: "fork", index: forkIndex, signature: forkSignature, wantCount: forkCount},
		{name: "tampered-fork", index: tamperedIndex, signature: forkSignature, reject: true},
		{name: "untrusted-signer", index: forkIndex, signature: untrustedSignature, reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				if strings.HasSuffix(req.URL.Path, ".sig") {
					_, _ = rec.Write(tc.signature)
				} else {
					_, _ = rec.Write(tc.index)
				}
				return rec.Result(), nil
			})}
			configDir := t.TempDir()
			mgr, err := pluginhost.NewManager(pluginhost.Config{
				PluginsDir:          filepath.Join(configDir, "plugins"),
				ConfigDir:           configDir,
				OfficialRegistryURL: "https://registry.example.test/registry.json",
				HTTPClient:          client,
			}, pluginhost.Capabilities{})
			if err != nil {
				t.Fatal(err)
			}
			defer mgr.Shutdown(context.Background())

			catalog, err := mgr.FetchCatalog(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(catalog.Registries) != 1 {
				t.Fatalf("expected one official registry status, got %+v", catalog.Registries)
			}
			status := catalog.Registries[0]
			if tc.reject {
				if status.Verified || !strings.Contains(status.Error, "签名校验失败") || len(catalog.Plugins) != 0 {
					t.Fatalf("invalid signature must reject the catalog: status=%+v plugins=%+v", status, catalog.Plugins)
				}
				return
			}
			if !status.Verified || status.Error != "" || status.TrustLevel != pluginsdk.TrustLevelOfficial {
				t.Fatalf("trusted signature must verify the official catalog: %+v", status)
			}
			if status.PluginCount != tc.wantCount || len(catalog.Plugins) != tc.wantCount {
				t.Fatalf("catalog must match the signed index: status=%+v plugins=%d want=%d", status, len(catalog.Plugins), tc.wantCount)
			}
		})
	}
}
