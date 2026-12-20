package pluginhost_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func clearProxyEnvForTest(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY",
		"http_proxy", "https_proxy", "no_proxy", "all_proxy",
		"GITHUB_PROXY",
	} {
		t.Setenv(k, "")
	}
}

func makeSignedRegistryFixture(t *testing.T, pluginID, version, artifactURL string, artifactBytes []byte) (pubHex string, rawIndex []byte, sigBytes []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	platformKey, err := pluginhost.CurrentPlatformKey()
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(artifactBytes)
	idx := pluginsdk.RegistryIndex{
		SchemaVersion: 1,
		Plugins: []pluginsdk.RegistryPlugin{
			{
				ID:          pluginID,
				Name:        "Proxy Test Plugin",
				Version:     version,
				APIVersion:  pluginsdk.CurrentAPIVersion,
				Runtime:     pluginsdk.RuntimeBinary,
				Description: "Issue 150 proxy test fixture",
				Author:      "ExampleAuthor",
				Artifacts: map[string]pluginsdk.RegistryArtifact{
					platformKey: {
						URL:    artifactURL,
						SHA256: hex.EncodeToString(sum[:]),
						Size:   int64(len(artifactBytes)),
					},
				},
			},
		},
	}
	rawIndex, err = json.Marshal(idx)
	if err != nil {
		t.Fatal(err)
	}
	sig := ed25519.Sign(priv, rawIndex)
	return hex.EncodeToString(pub), rawIndex, []byte(hex.EncodeToString(sig))
}

func newMockHTTPProxyServer(t *testing.T, routes map[string]http.HandlerFunc) (*httptest.Server, *sync.Mutex, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var hits []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fullURL := r.URL.String()
		if !strings.HasPrefix(fullURL, "http://") && !strings.HasPrefix(fullURL, "https://") {
			fullURL = "http://" + r.Host + r.URL.RequestURI()
		}
		mu.Lock()
		hits = append(hits, fullURL)
		mu.Unlock()
		if h, ok := routes[fullURL]; ok {
			h(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &mu, &hits
}

func TestIssue150_ProxyURLProviderFetchesRegistrySigAndDownloadsArtifact(t *testing.T) {
	clearProxyEnvForTest(t)
	ctx := context.Background()

	// 使用纯生产 SSRF 校验路径（AllowLocalRegistryForTest=false, HTTPClient=nil），
	// 目标为公网字面 IP（93.184.216.34，零外网 DNS 且零真实外网连接），完全经由本机代理转发。
	const (
		regURL      = "http://93.184.216.34/official/registry.json"
		sigURL      = regURL + ".sig"
		artifactURL = "http://93.184.216.34/releases/ProxyDemo-1.0.0.tar.gz"
	)

	tmpDir := t.TempDir()
	// 构造真实可解压的 .tar.gz，使下载与 SHA-256 校验均完整走通
	archivePath := filepath.Join(tmpDir, "ProxyDemo.tar.gz")
	createTarGzFromFiles(t, archivePath, map[string][]byte{
		"manifest.yaml": []byte("id: ProxyDemo\nname: ProxyDemo\nversion: 1.0.0\napi_version: 1\nruntime: binary\nbinary: bin/demo\n"),
		"bin/demo":      []byte("not-a-real-binary"),
	}, map[string]bool{"bin/demo": true})
	archiveBytes, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}

	pubHex, rawIdx, rawSig := makeSignedRegistryFixture(t, "ProxyDemo", "1.0.0", artifactURL, archiveBytes)

	proxySrv, mu, hits := newMockHTTPProxyServer(t, map[string]http.HandlerFunc{
		regURL: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(rawIdx)
		},
		sigURL: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(rawSig)
		},
		artifactURL: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(archiveBytes)
		},
	})

	// 同时验证省略协议前缀的 host:port 形式（127.0.0.1:<port>）可自动规范化为 http://
	hostPortOnly := strings.TrimPrefix(proxySrv.URL, "http://")
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:          filepath.Join(tmpDir, "plugins"),
		ConfigDir:           tmpDir,
		OfficialRegistryURL: regURL,
		OfficialPublicKey:   pubHex,
		ProxyURLProvider: func(context.Context) string {
			return hostPortOnly
		},
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Shutdown(ctx) }()

	// 1. 拉取目录（registry.json + registry.json.sig 均经由代理转发并通过 ed25519 验签）
	cat, err := mgr.FetchCatalog(ctx)
	if err != nil {
		t.Fatalf("经由 ProxyURLProvider 拉取插件目录失败: %v", err)
	}
	if len(cat.Plugins) != 1 || cat.Plugins[0].ID != "ProxyDemo" {
		t.Fatalf("目录插件不符合预期: %+v", cat.Plugins)
	}
	if len(cat.Registries) != 1 || !cat.Registries[0].Verified || cat.Registries[0].Error != "" {
		t.Fatalf("官方源验签状态异常: %+v", cat.Registries)
	}

	// 2. 下载安装包（应经由代理下载并通过 SHA-256 验真，后续在二进制架构头检查阶段中止不影响下载验证）
	_, installErr := mgr.Install(ctx, pluginhost.InstallRequest{
		RegistryID: "official",
		PluginID:   "ProxyDemo",
	})
	if installErr != nil && strings.Contains(installErr.Error(), "下载插件包失败") {
		t.Fatalf("安装包下载阶段不应失败，实际: %v", installErr)
	}
	if installErr != nil && strings.Contains(installErr.Error(), "SHA") {
		t.Fatalf("经代理下载的安装包 SHA-256 校验应通过，实际: %v", installErr)
	}

	mu.Lock()
	gotHits := append([]string(nil), (*hits)...)
	mu.Unlock()
	seen := make(map[string]int)
	for _, u := range gotHits {
		seen[u]++
	}
	if seen[regURL] == 0 || seen[sigURL] == 0 || seen[artifactURL] == 0 {
		t.Fatalf("代理未完整收到 registry.json / .sig / artifact 全部转发请求，实际记录: %+v", seen)
	}
}

func TestIssue150_ProxyHotSwitchAndClearFallback(t *testing.T) {
	clearProxyEnvForTest(t)
	ctx := context.Background()

	const (
		regURL      = "http://93.184.216.34/hot/registry.json"
		sigURL      = regURL + ".sig"
		artifactURL = "http://93.184.216.34/hot/HotDemo.tar.gz"
	)

	pubHexA, rawIdxA, rawSigA := makeSignedRegistryFixture(t, "HotDemoA", "1.0.0", artifactURL, []byte("pkg-a"))
	pubHexB := pubHexA
	// 用同一把公钥构造 A/B 两份有效签名索引
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubHexA = hex.EncodeToString(pub)
	pubHexB = pubHexA
	platformKey, err := pluginhost.CurrentPlatformKey()
	if err != nil {
		t.Fatal(err)
	}
	buildIdx := func(id, ver string) ([]byte, []byte) {
		raw, mErr := json.Marshal(pluginsdk.RegistryIndex{
			SchemaVersion: 1,
			Plugins: []pluginsdk.RegistryPlugin{{
				ID:         id,
				Name:       id,
				Version:    ver,
				APIVersion: pluginsdk.CurrentAPIVersion,
				Runtime:    pluginsdk.RuntimeBinary,
				Artifacts: map[string]pluginsdk.RegistryArtifact{
					platformKey: {URL: artifactURL, SHA256: strings.Repeat("a", 64), Size: 5},
				},
			}},
		})
		if mErr != nil {
			t.Fatal(mErr)
		}
		sig := ed25519.Sign(priv, raw)
		return raw, []byte(hex.EncodeToString(sig))
	}
	rawIdxA, rawSigA = buildIdx("FromProxyA", "1.0.0")
	rawIdxB, rawSigB := buildIdx("FromProxyB", "2.0.0")
	_ = pubHexB

	var hitsA, hitsB atomic.Int32
	proxyA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		switch r.URL.String() {
		case regURL:
			_, _ = w.Write(rawIdxA)
		case sigURL:
			_, _ = w.Write(rawSigA)
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxyA.Close()

	proxyB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		switch r.URL.String() {
		case regURL:
			_, _ = w.Write(rawIdxB)
		case sigURL:
			_, _ = w.Write(rawSigB)
		default:
			http.NotFound(w, r)
		}
	}))
	defer proxyB.Close()

	var currentProxy atomic.Value
	currentProxy.Store(strings.TrimPrefix(proxyA.URL, "http://"))

	tmpDir := t.TempDir()
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:          filepath.Join(tmpDir, "plugins"),
		ConfigDir:           tmpDir,
		OfficialRegistryURL: regURL,
		OfficialPublicKey:   pubHexA,
		ProxyURLProvider: func(context.Context) string {
			v, _ := currentProxy.Load().(string)
			return v
		},
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Shutdown(ctx) }()

	// 1. 初始命中代理 A
	catA, err := mgr.FetchCatalog(ctx)
	if err != nil || len(catA.Plugins) != 1 || catA.Plugins[0].ID != "FromProxyA" {
		t.Fatalf("阶段 1 应命中代理 A，err=%v plugins=%+v", err, catA)
	}
	if hitsA.Load() < 2 || hitsB.Load() != 0 {
		t.Fatalf("阶段 1 代理计数异常: A=%d B=%d", hitsA.Load(), hitsB.Load())
	}

	// 2. 热切换至代理 B（无需重启 Manager）
	aCountBeforeSwitch := hitsA.Load()
	currentProxy.Store(proxyB.URL)
	catB, err := mgr.FetchCatalog(ctx)
	if err != nil || len(catB.Plugins) != 1 || catB.Plugins[0].ID != "FromProxyB" {
		t.Fatalf("阶段 2 热切换后应立即命中代理 B，err=%v plugins=%+v", err, catB)
	}
	if hitsA.Load() != aCountBeforeSwitch || hitsB.Load() < 2 {
		t.Fatalf("阶段 2 代理计数异常: A=%d(期望=%d) B=%d", hitsA.Load(), aCountBeforeSwitch, hitsB.Load())
	}

	// 3. 并发热切换与 RefreshProxyConfig 压测（-race 验证零数据竞争）
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				mgr.RefreshProxyConfig()
			}
			_, _ = mgr.FetchCatalog(ctx)
		}(i)
	}
	wg.Wait()

	// 4. 清空 ProxyURLProvider，回落环境变量 HTTP_PROXY（指向代理 A）
	currentProxy.Store("")
	mgr.RefreshProxyConfig()
	t.Setenv("HTTP_PROXY", proxyA.URL)
	aBeforeEnv := hitsA.Load()
	bBeforeEnv := hitsB.Load()
	catEnv, err := mgr.FetchCatalog(ctx)
	if err != nil || len(catEnv.Plugins) != 1 || catEnv.Plugins[0].ID != "FromProxyA" {
		t.Fatalf("阶段 4 清空显式代理后应自动回退 HTTP_PROXY(代理 A)，err=%v plugins=%+v", err, catEnv)
	}
	if hitsA.Load() <= aBeforeEnv || hitsB.Load() != bBeforeEnv {
		t.Fatalf("阶段 4 代理计数异常: A=%d(前=%d) B=%d(前=%d)", hitsA.Load(), aBeforeEnv, hitsB.Load(), bBeforeEnv)
	}
}

func TestIssue150_EnvHTTPProxyFallbackWhenProviderUnset(t *testing.T) {
	clearProxyEnvForTest(t)
	ctx := context.Background()

	const (
		regURL      = "http://93.184.216.34/env-proxy/registry.json"
		sigURL      = regURL + ".sig"
		artifactURL = "http://93.184.216.34/env-proxy/demo.tar.gz"
	)
	pubHex, rawIdx, rawSig := makeSignedRegistryFixture(t, "EnvProxyDemo", "1.2.3", artifactURL, []byte("env-pkg"))

	proxySrv, mu, hits := newMockHTTPProxyServer(t, map[string]http.HandlerFunc{
		regURL: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(rawIdx) },
		sigURL: func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(rawSig) },
	})
	t.Setenv("HTTP_PROXY", proxySrv.URL)

	tmpDir := t.TempDir()
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:          filepath.Join(tmpDir, "plugins"),
		ConfigDir:           tmpDir,
		OfficialRegistryURL: regURL,
		OfficialPublicKey:   pubHex,
		// 刻意不配置 ProxyURLProvider，验证环境变量兜底
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Shutdown(ctx) }()

	cat, err := mgr.FetchCatalog(ctx)
	if err != nil {
		t.Fatalf("未配置 ProxyURLProvider 时应走 HTTP_PROXY 拉取成功: %v", err)
	}
	if len(cat.Plugins) != 1 || cat.Plugins[0].ID != "EnvProxyDemo" {
		t.Fatalf("环境变量代理拉取结果异常: %+v", cat.Plugins)
	}
	mu.Lock()
	nHits := len(*hits)
	mu.Unlock()
	if nHits < 2 {
		t.Fatalf("环境变量代理应收到 registry.json 与 .sig 请求，实际=%d", nHits)
	}
}

func TestIssue150_SSRFGuardStrictEvenWithExplicitLoopbackProxy(t *testing.T) {
	clearProxyEnvForTest(t)
	ctx := context.Background()

	var (
		mu             sync.Mutex
		restrictedHits []string
		redirectHits   atomic.Int32
	)
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fullURL := r.URL.String()
		if !strings.HasPrefix(fullURL, "http://") && !strings.HasPrefix(fullURL, "https://") {
			fullURL = "http://" + r.Host + r.URL.RequestURI()
		}
		switch fullURL {
		case "http://93.184.216.34/redir-loopback":
			redirectHits.Add(1)
			http.Redirect(w, r, "http://127.0.0.1:9999/evil", http.StatusFound)
			return
		case "http://93.184.216.34/redir-imds":
			redirectHits.Add(1)
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
			return
		case "http://93.184.216.34/redir-private":
			redirectHits.Add(1)
			http.Redirect(w, r, "http://10.20.30.40/secret", http.StatusFound)
			return
		default:
			mu.Lock()
			restrictedHits = append(restrictedHits, fullURL)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"version":1,"plugins":[]}`))
		}
	}))
	defer proxySrv.Close()

	// 1. 直接访问受限目标 URL（回环 / IMDS / 私网 / file://），即使配置了本机代理，代理必须收到 0 次请求
	directBlockedTargets := []string{
		"http://127.0.0.1:9999/evil",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/internal/registry.json",
		"file:///etc/passwd",
	}
	for _, target := range directBlockedTargets {
		tmpDir := t.TempDir()
		mgr, err := pluginhost.NewManager(pluginhost.Config{
			PluginsDir:          filepath.Join(tmpDir, "plugins"),
			ConfigDir:           tmpDir,
			OfficialRegistryURL: target,
			ProxyURLProvider:    func(context.Context) string { return proxySrv.URL },
		}, pluginhost.Capabilities{})
		if err != nil {
			t.Fatal(err)
		}
		cat, err := mgr.FetchCatalog(ctx)
		_ = mgr.Shutdown(ctx)
		if err != nil {
			continue
		}
		if len(cat.Registries) != 1 || cat.Registries[0].Error == "" {
			t.Fatalf("受限目标 %s 必须被 SSRF 拦截，实际: %+v", target, cat.Registries)
		}
	}

	// 2. 外网地址 302 重定向到回环 / IMDS / 私网目标：CheckRedirect 必须拦截，代理不得收到任何对受限目标的转发请求
	redirTargets := []string{
		"http://93.184.216.34/redir-loopback",
		"http://93.184.216.34/redir-imds",
		"http://93.184.216.34/redir-private",
	}
	for _, target := range redirTargets {
		tmpDir := t.TempDir()
		mgr, err := pluginhost.NewManager(pluginhost.Config{
			PluginsDir:          filepath.Join(tmpDir, "plugins"),
			ConfigDir:           tmpDir,
			OfficialRegistryURL: target,
			ProxyURLProvider:    func(context.Context) string { return proxySrv.URL },
		}, pluginhost.Capabilities{})
		if err != nil {
			t.Fatal(err)
		}
		cat, err := mgr.FetchCatalog(ctx)
		_ = mgr.Shutdown(ctx)
		if err != nil {
			t.Fatalf("FetchCatalog 不应整体报错: %v", err)
		}
		if len(cat.Registries) != 1 || cat.Registries[0].Error == "" || !strings.Contains(cat.Registries[0].Error, "SSRF") {
			t.Fatalf("302 重定向目标 %s 必须被 CheckRedirect SSRF 拦截，实际: %+v", target, cat.Registries)
		}
	}

	if redirectHits.Load() != int32(len(redirTargets)) {
		t.Fatalf("期望代理先收到 %d 次外网初始跳转请求，实际=%d", len(redirTargets), redirectHits.Load())
	}
	mu.Lock()
	leaked := append([]string(nil), restrictedHits...)
	mu.Unlock()
	if len(leaked) != 0 {
		t.Fatalf("SSRF 泄露！代理服务器收到了对受限内网目标的转发请求: %+v", leaked)
	}
}

func TestIssue150_GitHubProxyFallbackPriorityAndHotReload(t *testing.T) {
	clearProxyEnvForTest(t)
	ctx := context.Background()

	const (
		regURL         = "http://93.184.216.34/raw/registry.json"
		sigURL         = regURL + ".sig"
		artifactURL    = "http://93.184.216.34/raw/Demo.tar.gz"
		sysGHPrefix1   = "http://93.184.216.35/gh1/"
		sysGHPrefix2   = "http://93.184.216.35/gh2/"
		pluginOverride = "http://93.184.216.36/plugin-override/"
	)

	tmpDir := t.TempDir()
	archivePath := filepath.Join(tmpDir, "Demo.tar.gz")
	createTarGzFromFiles(t, archivePath, map[string][]byte{
		"manifest.yaml": []byte("id: GHDemo\nname: GHDemo\nversion: 1.0.0\napi_version: 1\nruntime: binary\nbinary: bin/demo\n"),
		"bin/demo":      []byte("stub"),
	}, map[string]bool{"bin/demo": true})
	archiveBytes, err := os.ReadFile(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	pubHex, rawIdx, rawSig := makeSignedRegistryFixture(t, "GHDemo", "1.0.0", artifactURL, archiveBytes)

	// 直连 regURL/sigURL 刻意返回 503，迫使 registry 拉取回退走生效的加速前缀，以实证实际请求路径
	proxySrv, mu, hits := newMockHTTPProxyServer(t, map[string]http.HandlerFunc{
		regURL: func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "direct unavailable", http.StatusServiceUnavailable)
		},
		sigURL: func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "direct unavailable", http.StatusServiceUnavailable)
		},
		sysGHPrefix1 + regURL: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(rawIdx)
		},
		sysGHPrefix1 + sigURL: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(rawSig)
		},
		sysGHPrefix1 + artifactURL: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(archiveBytes)
		},
		sysGHPrefix2 + regURL: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(rawIdx)
		},
		sysGHPrefix2 + sigURL: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(rawSig)
		},
		pluginOverride + regURL: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(rawIdx)
		},
		pluginOverride + sigURL: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(rawSig)
		},
		pluginOverride + artifactURL: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(archiveBytes)
		},
	})

	var ghProxyVal atomic.Value
	ghProxyVal.Store(strings.TrimSuffix(sysGHPrefix1, "/")) // 验证自动补齐末尾斜杠

	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:          filepath.Join(tmpDir, "plugins"),
		ConfigDir:           tmpDir,
		OfficialRegistryURL: regURL,
		OfficialPublicKey:   pubHex,
		ProxyURLProvider:    func(context.Context) string { return proxySrv.URL },
		GitHubProxyProvider: func(context.Context) string {
			v, _ := ghProxyVal.Load().(string)
			return v
		},
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Shutdown(ctx) }()

	// 1. PluginDownloadProxy 为空 + GITHUB_PROXY 已配 -> 回退使用 GITHUB_PROXY
	eff, src := mgr.GetEffectiveDownloadProxy(ctx)
	if eff != sysGHPrefix1 || src != "github_proxy" {
		t.Fatalf("期望回退 GITHUB_PROXY=%q(github_proxy)，实际=%q(%q)", sysGHPrefix1, eff, src)
	}
	cat1, err := mgr.FetchCatalog(ctx)
	if err != nil || len(cat1.Plugins) != 1 || !cat1.Registries[0].FetchedViaProxy || cat1.DownloadProxy != sysGHPrefix1 {
		t.Fatalf("GITHUB_PROXY 回退拉取目录异常: err=%v cat=%+v", err, cat1)
	}
	_, _ = mgr.Install(ctx, pluginhost.InstallRequest{RegistryID: "official", PluginID: "GHDemo"})
	mu.Lock()
	foundGH1Artifact := false
	for _, h := range *hits {
		if h == sysGHPrefix1+artifactURL {
			foundGH1Artifact = true
		}
	}
	mu.Unlock()
	if !foundGH1Artifact {
		t.Fatalf("Install 未通过 GITHUB_PROXY 回退下载安装包: hits=%+v", *hits)
	}

	// 2. 同时配置 PluginDownloadProxy -> 优先覆盖 GITHUB_PROXY
	if err := mgr.SetDownloadProxy(ctx, pluginOverride); err != nil {
		t.Fatalf("设置 PluginDownloadProxy 失败: %v", err)
	}
	eff, src = mgr.GetEffectiveDownloadProxy(ctx)
	if eff != pluginOverride || src != "plugin" {
		t.Fatalf("PluginDownloadProxy 应优先覆盖 GITHUB_PROXY，实际=%q(%q)", eff, src)
	}
	cat2, err := mgr.FetchCatalog(ctx)
	if err != nil || cat2.DownloadProxy != pluginOverride || len(cat2.Plugins) != 1 {
		t.Fatalf("PluginDownloadProxy 优先拉取目录异常: err=%v cat=%+v", err, cat2)
	}

	// 3. 清空 PluginDownloadProxy 并热修改 GITHUB_PROXY 为 gh2 -> 无需重启立即生效
	if err := mgr.SetDownloadProxy(ctx, ""); err != nil {
		t.Fatal(err)
	}
	ghProxyVal.Store(sysGHPrefix2)
	eff, src = mgr.GetEffectiveDownloadProxy(ctx)
	if eff != sysGHPrefix2 || src != "github_proxy" {
		t.Fatalf("热修改 GITHUB_PROXY 后应立即生效=%q，实际=%q(%q)", sysGHPrefix2, eff, src)
	}
	cat3, err := mgr.FetchCatalog(ctx)
	if err != nil || cat3.DownloadProxy != sysGHPrefix2 || len(cat3.Plugins) != 1 {
		t.Fatalf("热修改 GITHUB_PROXY 后拉取目录异常: err=%v cat=%+v", err, cat3)
	}

	// 4. 非法/SSRF GITHUB_PROXY 必须被校验安全忽略（不引发 URL 注入或内网探测）
	for _, bad := range []string{
		"javascript:alert(1)",
		"http://169.254.169.254/latest/",
		"http://127.0.0.1:8080/",
		"https://user:pass@93.184.216.35/gh/",
		"https://93.184.216.35/gh/?inject=1",
	} {
		ghProxyVal.Store(bad)
		if gotEff, gotSrc := mgr.GetEffectiveDownloadProxy(ctx); gotEff != "" || gotSrc != "" {
			t.Fatalf("非法 GITHUB_PROXY=%q 必须被忽略，实际返回=%q(%q)", bad, gotEff, gotSrc)
		}
	}

	// 5. 两者均为空 -> 返回空字符串直连原始 URL
	ghProxyVal.Store("")
	if gotEff, gotSrc := mgr.GetEffectiveDownloadProxy(ctx); gotEff != "" || gotSrc != "" {
		t.Fatalf("两者均为空时应直连（返回空），实际=%q(%q)", gotEff, gotSrc)
	}
}

type stubRoundTripper func(*http.Request) (*http.Response, error)

func (f stubRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestIssue150_CustomHTTPClientNotOverridden(t *testing.T) {
	clearProxyEnvForTest(t)
	ctx := context.Background()

	const regURL = "https://example.com/custom/registry.json"
	pubHex, rawIdx, rawSig := makeSignedRegistryFixture(t, "CustomCliDemo", "1.0.0", "https://example.com/custom/demo.tar.gz", []byte("x"))

	var customHits atomic.Int32
	customCli := &http.Client{
		Transport: stubRoundTripper(func(r *http.Request) (*http.Response, error) {
			customHits.Add(1)
			body := rawIdx
			if strings.HasSuffix(r.URL.Path, ".sig") {
				body = rawSig
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(string(body))),
				Header:     make(http.Header),
			}, nil
		}),
	}

	tmpDir := t.TempDir()
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:          filepath.Join(tmpDir, "plugins"),
		ConfigDir:           tmpDir,
		OfficialRegistryURL: regURL,
		OfficialPublicKey:   pubHex,
		HTTPClient:          customCli,
		ProxyURLProvider:    func(context.Context) string { return "http://127.0.0.1:1" },
	}, pluginhost.Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Shutdown(ctx) }()

	cat, err := mgr.FetchCatalog(ctx)
	if err != nil || len(cat.Plugins) != 1 || cat.Plugins[0].ID != "CustomCliDemo" {
		t.Fatalf("自定义 HTTPClient 行为不得被代理逻辑破坏: err=%v cat=%+v", err, cat)
	}
	if customHits.Load() != 2 {
		t.Fatalf("期望自定义 HTTPClient 被调用 2 次，实际=%d", customHits.Load())
	}
}
