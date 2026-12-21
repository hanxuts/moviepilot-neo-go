package pluginhost

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestIssue46_ComputeAssetsVersion_IncludesIframeEntry(t *testing.T) {
	dir := t.TempDir()
	uiDir := filepath.Join(dir, "ui")
	if err := os.MkdirAll(uiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	panelPath := filepath.Join(uiDir, "panel.html")
	if err := os.WriteFile(panelPath, []byte("<html>v1</html>"), 0o644); err != nil {
		t.Fatal(err)
	}

	v1 := ComputePluginAssetsVersion(dir, "1.0.0", "", "", "ui/panel.html")
	if err := os.WriteFile(panelPath, []byte("<html>v2</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	v2 := ComputePluginAssetsVersion(dir, "1.0.0", "", "", "ui/panel.html")
	if v1 == v2 {
		t.Fatalf("修改 manifest.UI.IframeEntry (ui/panel.html) 后资产指纹必须变化，实际均为 %q", v1)
	}

	// 未显式配置 iframe_entry 时，默认 ui/index.html 变更同样触发指纹变化
	indexPath := filepath.Join(uiDir, "index.html")
	_ = os.WriteFile(indexPath, []byte("<html>idx1</html>"), 0o644)
	idx1 := ComputePluginAssetsVersion(dir, "1.0.0", "", "", "")
	_ = os.WriteFile(indexPath, []byte("<html>idx2</html>"), 0o644)
	idx2 := ComputePluginAssetsVersion(dir, "1.0.0", "", "", "")
	if idx1 == idx2 {
		t.Fatalf("修改默认 ui/index.html 后资产指纹必须变化，实际均为 %q", idx1)
	}

	// 越界 .. 路径与目录等非常规文件必须被安全跳过，不得读取或阻塞
	outsideDir := t.TempDir()
	_ = os.WriteFile(filepath.Join(outsideDir, "outside.html"), []byte("secret"), 0o644)
	_ = os.MkdirAll(filepath.Join(uiDir, "subdir.html"), 0o755)
	relOutside, _ := filepath.Rel(dir, filepath.Join(outsideDir, "outside.html"))
	baseVer := ComputePluginAssetsVersion(dir, "1.0.0", "", "", "ui/subdir.html")
	withEscape := ComputePluginAssetsVersion(dir, "1.0.0", "", "", relOutside)
	if baseVer != withEscape {
		t.Fatalf("ComputePluginAssetsVersion 不得读取越界路径或目录: base=%q escape=%q", baseVer, withEscape)
	}
}

func TestIssue46_PluginDetail_ReturnsIframeEntry(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")

	// 1. 纯 iframe 插件（仅配置 ui.iframe_entry，无 esm_entry；声明并获授 ui:esm）
	pureDir := filepath.Join(pluginsDir, "PureIframePlug")
	_ = os.MkdirAll(filepath.Join(pureDir, "ui"), 0o755)
	_ = os.WriteFile(filepath.Join(pureDir, "manifest.yaml"), []byte("api_version: 1\nruntime: binary\nid: PureIframePlug\nname: PureIframePlug\nversion: 1.0.0\nbinary: bin/p\npermissions:\n  - ui:esm\nui:\n  mode: hybrid\n  iframe_entry: ui/panel.html\n  mount_protocol: iframe\n"), 0o644)
	_ = os.WriteFile(filepath.Join(pureDir, "ui", "panel.html"), []byte("<html>panel</html>"), 0o644)

	// 2. 未显式配置 iframe_entry 但存在默认 ui/index.html（声明并获授 ui:esm）
	defaultDir := filepath.Join(pluginsDir, "DefaultIframePlug")
	_ = os.MkdirAll(filepath.Join(defaultDir, "ui"), 0o755)
	_ = os.WriteFile(filepath.Join(defaultDir, "manifest.yaml"), []byte("api_version: 1\nruntime: binary\nid: DefaultIframePlug\nname: DefaultIframePlug\nversion: 1.0.0\nbinary: bin/p\npermissions:\n  - ui:esm\n"), 0o644)
	_ = os.WriteFile(filepath.Join(defaultDir, "ui", "index.html"), []byte("<html>index</html>"), 0o644)

	// 3. 配置了不存在的 iframe_entry 时不得返回假路径
	missingDir := filepath.Join(pluginsDir, "MissingIframePlug")
	_ = os.MkdirAll(filepath.Join(missingDir, "ui"), 0o755)
	_ = os.WriteFile(filepath.Join(missingDir, "manifest.yaml"), []byte("api_version: 1\nruntime: binary\nid: MissingIframePlug\nname: MissingIframePlug\nversion: 1.0.0\nbinary: bin/p\npermissions:\n  - ui:esm\nui:\n  mode: hybrid\n  iframe_entry: ui/missing.html\n"), 0o644)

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
	for _, pid := range []string{"PureIframePlug", "DefaultIframePlug", "MissingIframePlug"} {
		if _, err := mgr.UpdatePluginGrants(ctx, pid, []string{pluginsdk.PermUIESM}, "admin"); err != nil {
			t.Fatalf("授予 %s ui:esm 权限失败: %v", pid, err)
		}
	}

	if det := mgr.GetPluginDetail("PureIframePlug"); det == nil || det.IframeEntry != "/api/v1/plugin/assets/PureIframePlug/ui/panel.html" {
		t.Fatalf("PureIframePlug 必须返回真实存在的 iframe_entry，实际=%+v", det)
	}
	if det := mgr.GetPluginDetail("DefaultIframePlug"); det == nil || det.IframeEntry != "/api/v1/plugin/assets/DefaultIframePlug/ui/index.html" {
		t.Fatalf("DefaultIframePlug 必须返回默认 ui/index.html，实际=%+v", det)
	}
	if det := mgr.GetPluginDetail("MissingIframePlug"); det == nil || det.IframeEntry != "" {
		t.Fatalf("MissingIframePlug 磁盘文件不存在时 iframe_entry 必须为空，实际=%+v", det)
	}
}

func TestIssue46_BuiltinFeishuWebhookAndCommunityDefault(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")

	// 1. FeishuWebhook 应自动识别为 official 内置插件
	feishuDir := filepath.Join(pluginsDir, "FeishuWebhook")
	_ = os.MkdirAll(feishuDir, 0o755)
	_ = os.WriteFile(filepath.Join(feishuDir, "manifest.yaml"), []byte("api_version: 1\nruntime: binary\nid: FeishuWebhook\nname: FeishuWebhook\nversion: 1.0.0\nbinary: bin/feishu\n"), 0o644)

	// 2. 本地社区插件必须严格保持 community 与 pending_grant 安全边界
	localDir := filepath.Join(pluginsDir, "LocalCustomUI")
	_ = os.MkdirAll(localDir, 0o755)
	_ = os.WriteFile(filepath.Join(localDir, "manifest.yaml"), []byte("api_version: 1\nruntime: binary\nid: LocalCustomUI\nname: LocalCustomUI\nversion: 1.0.0\nbinary: bin/local\npermissions:\n  - ui:esm\n"), 0o644)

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

	feishuDet := mgr.GetPluginDetail("FeishuWebhook")
	if feishuDet == nil || feishuDet.TrustLevel != pluginsdk.TrustLevelOfficial {
		t.Fatalf("FeishuWebhook 应自动识别为 official，实际=%+v", feishuDet)
	}

	localDetDefault := mgr.GetPluginDetail("LocalCustomUI")
	if localDetDefault == nil || localDetDefault.TrustLevel != pluginsdk.TrustLevelCommunity {
		t.Fatalf("本地插件必须保持 community，实际=%+v", localDetDefault)
	}
	if localDetDefault.GrantStatus != GrantStatusPendingGrant {
		t.Fatalf("本地插件未授权前必须保持 pending_grant，实际=%q", localDetDefault.GrantStatus)
	}
}

func TestIssue46_InvokeTransferRename_Logs404EndpointMissing(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	_ = os.MkdirAll(pluginsDir, 0o755)

	sink := &issue46LogSink{}
	mgr, err := NewManager(Config{
		PluginsDir: pluginsDir,
		ConfigDir:  tmpDir,
	}, Capabilities{
		LogSink: sink,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	srv404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv404.Close()

	mgr.mu.Lock()
	mgr.plugins["OldHookPlug"] = &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:      "OldHookPlug",
			Name:    "OldHookPlug",
			Version: "1.0.0",
			Hooks:   []string{pluginsdk.HookTransferRename},
		},
		state:   StateRunning,
		enabled: true,
		runtime: &mockPluginRuntime{
			client: srv404.Client(),
			token:  "tok",
		},
	}
	mgr.mu.Unlock()

	// 将 mock runtime 指向 srv404
	mgr.plugins["OldHookPlug"].runtime.(*mockPluginRuntime).client = &http.Client{
		Transport: rewriteHostTransport{target: srv404.URL, base: srv404.Client().Transport},
	}

	res := mgr.InvokeTransferRename(ctx, domain.TransferRenameHookInput{RenderStr: "Movie.mkv"})
	if res.Updated {
		t.Fatalf("404 插件不应改写重命名结果")
	}

	sink.mu.Lock()
	joined := strings.Join(sink.logs, "\n")
	sink.mu.Unlock()
	if !strings.Contains(joined, "插件未实现 /_internal/hook/transfer-rename 端点") {
		t.Fatalf("404 应记录明确端点缺失诊断日志，实际日志:\n%s", joined)
	}
}

type issue46LogSink struct {
	mu   sync.Mutex
	logs []string
}

func (s *issue46LogSink) WritePluginLog(scope, level, msg string, _ map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append(s.logs, level+"|"+scope+"|"+msg)
}

type mockPluginRuntime struct {
	client *http.Client
	token  string
}

func (m *mockPluginRuntime) Kind() string                                    { return "mock" }
func (m *mockPluginRuntime) PID() int                                        { return 0 }
func (m *mockPluginRuntime) PGID() int                                       { return 0 }
func (m *mockPluginRuntime) Client() *http.Client                            { return m.client }
func (m *mockPluginRuntime) Transport() http.RoundTripper                    { return m.client.Transport }
func (m *mockPluginRuntime) SocketPath() string                              { return "" }
func (m *mockPluginRuntime) Token() string                                   { return m.token }
func (m *mockPluginRuntime) Stop(context.Context, time.Duration, chan error) {}
func (m *mockPluginRuntime) Kill()                                           {}
func (m *mockPluginRuntime) CloseStdin()                                     {}

type rewriteHostTransport struct {
	target string
	base   http.RoundTripper
}

func (t rewriteHostTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	clone.URL.Scheme = "http"
	clone.URL.Host = strings.TrimPrefix(t.target, "http://")
	if t.base != nil {
		return t.base.RoundTrip(clone)
	}
	return http.DefaultTransport.RoundTrip(clone)
}
