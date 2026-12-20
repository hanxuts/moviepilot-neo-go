package pluginhost

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type captureSubscribeGateway struct {
	mu    sync.Mutex
	calls []pluginsdk.AddSubscribeRequest
}

func (g *captureSubscribeGateway) ListSubscribes(_ context.Context, _ string) ([]pluginsdk.SubscribeItem, error) {
	return nil, nil
}

func (g *captureSubscribeGateway) UserHasSubscribe(_ context.Context, _ pluginsdk.SubscribeExistsRequest) (bool, error) {
	return false, nil
}

func (g *captureSubscribeGateway) AddSubscribe(_ context.Context, req pluginsdk.AddSubscribeRequest) (*pluginsdk.AddSubscribeResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, req)
	return &pluginsdk.AddSubscribeResponse{
		Success:     true,
		SubscribeID: int64(len(g.calls)),
	}, nil
}

func (g *captureSubscribeGateway) AddSubscribeHistory(_ context.Context, _ pluginsdk.AddSubscribeRequest) error {
	return nil
}

func (g *captureSubscribeGateway) DeleteUserSubscribes(_ context.Context, _ string) (*pluginsdk.DeleteUserSubscribesResponse, error) {
	return &pluginsdk.DeleteUserSubscribesResponse{}, nil
}

func TestHostBridge_AddSubscribeForwardsSkipNotify(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	token := "issue159-bridge-token"
	gw := &captureSubscribeGateway{}

	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(tmpDir, "plugins"),
		RunDir:     filepath.Join(tmpDir, "run"),
	}, Capabilities{
		Subscribes: gw,
	})
	if err != nil {
		t.Fatalf("NewManager failed: %v", err)
	}
	defer func() { _ = mgr.Shutdown(ctx) }()

	granted := []string{pluginsdk.PermSubscribeWrite}
	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			APIVersion:  pluginsdk.CurrentAPIVersion,
			Runtime:     pluginsdk.RuntimeBinary,
			ID:          "DemoSubPlugin",
			Name:        "DemoSubPlugin",
			Version:     "1.0.0",
			Binary:      "demo-sub-plugin",
			Permissions: granted,
		},
		grants: &PluginGrantRecord{
			PluginID: "DemoSubPlugin",
			Version:  "1.0.0",
			Granted:  granted,
		},
	}
	mgr.mu.Lock()
	mgr.plugins["DemoSubPlugin"] = mp
	mgr.tokenIndex[token] = mp
	mgr.mu.Unlock()

	client := pluginsdk.NewHostClient(mgr.hostSocketPath, token)
	tmdb1, tmdb2 := 915901, 915902

	res1, err := client.AddSubscribe(ctx, pluginsdk.AddSubscribeRequest{
		Title:         "桥接静默订阅",
		Year:          "2025",
		Type:          "电影",
		TMDBID:        &tmdb1,
		Username:      "DemoSubPlugin",
		SkipIntercept: true,
		SkipNotify:    true,
	})
	if err != nil || res1 == nil || !res1.Success || res1.SubscribeID != 1 {
		t.Fatalf("HostClient.AddSubscribe(SkipNotify=true) 失败: res=%+v err=%v", res1, err)
	}

	res2, err := client.AddSubscribe(ctx, pluginsdk.AddSubscribeRequest{
		Title:    "桥接默认订阅",
		Year:     "2025",
		Type:     "电影",
		TMDBID:   &tmdb2,
		Username: "DemoSubPlugin",
	})
	if err != nil || res2 == nil || !res2.Success || res2.SubscribeID != 2 {
		t.Fatalf("HostClient.AddSubscribe(SkipNotify=false) 失败: res=%+v err=%v", res2, err)
	}

	gw.mu.Lock()
	defer gw.mu.Unlock()
	if len(gw.calls) != 2 {
		t.Fatalf("期望宿主订阅网关收到 2 次调用，实际=%d", len(gw.calls))
	}
	if !gw.calls[0].SkipNotify {
		t.Fatalf("第 1 次调用应完整透传 SkipNotify=true")
	}
	if gw.calls[1].SkipNotify {
		t.Fatalf("第 2 次调用默认 SkipNotify 应为 false")
	}
}
