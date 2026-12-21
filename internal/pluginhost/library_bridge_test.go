package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type stubDirectoryGateway struct {
	mu   sync.RWMutex
	dirs []pluginsdk.DirectoryMapping
}

func (s *stubDirectoryGateway) Set(dirs []pluginsdk.DirectoryMapping) {
	s.mu.Lock()
	s.dirs = append([]pluginsdk.DirectoryMapping(nil), dirs...)
	s.mu.Unlock()
}

func (s *stubDirectoryGateway) ListDirectories(_ context.Context) ([]pluginsdk.DirectoryMapping, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]pluginsdk.DirectoryMapping(nil), s.dirs...), nil
}

type stubLibraryGateway struct {
	mu           sync.Mutex
	lastCtx      LibraryRequestContext
	lastMediaQ   pluginsdk.LibraryMediaQuery
	lastTargetQ  pluginsdk.LibraryTargetQuery
	lastArtReq   pluginsdk.ResolveLibraryArtworkRequest
	mediaResp    *pluginsdk.LibraryMediaPage
	targetResp   *pluginsdk.LibraryTargetPage
	artResp      *pluginsdk.ResolveLibraryArtworkResponse
	artPolicyErr bool
}

func (s *stubLibraryGateway) ListLibraryMedia(_ context.Context, rctx LibraryRequestContext, q pluginsdk.LibraryMediaQuery) (*pluginsdk.LibraryMediaPage, error) {
	s.mu.Lock()
	s.lastCtx = rctx
	s.lastMediaQ = q
	resp := s.mediaResp
	s.mu.Unlock()
	return resp, nil
}

func (s *stubLibraryGateway) ListLibraryTargets(_ context.Context, rctx LibraryRequestContext, q pluginsdk.LibraryTargetQuery) (*pluginsdk.LibraryTargetPage, error) {
	s.mu.Lock()
	s.lastCtx = rctx
	s.lastTargetQ = q
	resp := s.targetResp
	s.mu.Unlock()
	return resp, nil
}

func (s *stubLibraryGateway) ResolveLibraryArtwork(_ context.Context, rctx LibraryRequestContext, req pluginsdk.ResolveLibraryArtworkRequest) (*pluginsdk.ResolveLibraryArtworkResponse, error) {
	s.mu.Lock()
	s.lastCtx = rctx
	s.lastArtReq = req
	policyErr := s.artPolicyErr
	resp := s.artResp
	s.mu.Unlock()
	if policyErr {
		return nil, fmt.Errorf("%w: 非法外部封面地址", ErrLibraryPolicyDenied)
	}
	return resp, nil
}

func TestHostBridgeLibraryRoutesGrantsAndPassthrough(t *testing.T) {
	ctx := context.Background()
	dirsGW := &stubDirectoryGateway{
		dirs: []pluginsdk.DirectoryMapping{
			{Name: "电影库", Storage: "local", LibraryStorage: "local", LibraryPath: "/media/movies"},
		},
	}
	season1 := 1
	ep1 := 1
	libGW := &stubLibraryGateway{
		mediaResp: &pluginsdk.LibraryMediaPage{
			Items: []pluginsdk.LibraryMediaItem{
				{
					MediaID:    "tmdb:tv:1399",
					Type:       "tv",
					Title:      "示例剧集",
					Year:       "2024",
					TMDBID:     1399,
					ArtworkRef: "/poster.jpg",
					FileCount:  2,
					Seasons:    []int{1},
				},
			},
			Total:    1,
			Page:     1,
			PageSize: 30,
			HasMore:  false,
			Source:   "transfer_history",
		},
		targetResp: &pluginsdk.LibraryTargetPage{
			MediaID: "tmdb:tv:1399",
			Items: []pluginsdk.LibraryTargetItem{
				{
					FileID:   "file:abcd1234",
					Storage:  "local",
					Path:     "/media/movies/Show/S01E01.mkv",
					FileName: "S01E01.mkv",
					Season:   &season1,
					Episode:  &ep1,
				},
			},
			Total:    1,
			Page:     1,
			PageSize: 100,
			HasMore:  false,
		},
		artResp: &pluginsdk.ResolveLibraryArtworkResponse{
			URL:       "/api/v1/plugin/artwork?token=ok",
			ExpiresAt: 1800001200,
		},
	}

	mgr, err := NewManager(Config{
		PluginsDir: filepath.Join(t.TempDir(), "plugins"),
		ConfigDir:  t.TempDir(),
		Superuser:  "admin",
	}, Capabilities{
		Directories: dirsGW,
		Library:     libGW,
	})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	defer func() { _ = mgr.Shutdown(ctx) }()

	const tok = "scoped-library-test-token"
	mp := &managedPlugin{
		manifest: pluginsdk.Manifest{
			APIVersion:       1,
			Runtime:          pluginsdk.RuntimeBinary,
			ID:               "LibraryReaderPlug",
			StorageNamespace: "LibraryReaderPlug",
			Name:             "Library Reader",
			Version:          "1.0.0",
			Binary:           "dummy",
			Permissions: []string{
				pluginsdk.PermMetadataRead,
				pluginsdk.PermStorageRead,
			},
		},
	}
	mgr.mu.Lock()
	mgr.plugins["LibraryReaderPlug"] = mp
	mgr.tokenIndex[tok] = mp
	mgr.mu.Unlock()

	sockDir, err := os.MkdirTemp("", "mp-lb-*")
	if err != nil {
		t.Fatalf("创建短 UDS 临时目录失败: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "b.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("监听 UDS 失败: %v", err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: mgr.buildHostBridgeHandler()}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	cli := pluginsdk.NewHostClient(sockPath, tok)

	// 1. 尚未授予任何 Grant：全部返回 403 / ErrForbidden
	if _, err := cli.ListLibraryMedia(ctx, pluginsdk.LibraryMediaQuery{}); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("缺 metadata:read 应拒绝 403，实际: %v", err)
	}
	if _, err := cli.ListLibraryTargets(ctx, pluginsdk.LibraryTargetQuery{MediaID: "tmdb:tv:1399"}); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("缺 storage:read 应拒绝 403，实际: %v", err)
	}
	if _, err := cli.ResolveLibraryArtwork(ctx, pluginsdk.ResolveLibraryArtworkRequest{ArtworkRef: "/poster.jpg"}); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("缺 metadata:read 封面解析应拒绝 403，实际: %v", err)
	}

	// 2. 仅授予 metadata:read：媒体分页与封面解析可用，但文件目标仍被拒绝 403
	if _, err := mgr.UpdatePluginGrants(ctx, "LibraryReaderPlug", []string{pluginsdk.PermMetadataRead}, "admin"); err != nil {
		t.Fatalf("授予 metadata:read 失败: %v", err)
	}
	mediaPage, err := cli.ListLibraryMedia(ctx, pluginsdk.LibraryMediaQuery{
		Type:     "tv",
		Query:    "示例",
		Page:     2,
		PageSize: 150, // 应被宿主夹逼至 100
	})
	if err != nil {
		t.Fatalf("已授 metadata:read 调用 ListLibraryMedia 失败: %v", err)
	}
	if len(mediaPage.Items) != 1 || mediaPage.Items[0].MediaID != "tmdb:tv:1399" {
		t.Fatalf("媒体分页响应异常: %+v", mediaPage)
	}
	if libGW.lastMediaQ.Page != 2 || libGW.lastMediaQ.PageSize != 100 || libGW.lastMediaQ.Type != "tv" || libGW.lastMediaQ.Query != "示例" {
		t.Fatalf("桥接解码查询参数异常: %+v", libGW.lastMediaQ)
	}
	if libGW.lastCtx.PluginID != "LibraryReaderPlug" || len(libGW.lastCtx.AllowedDirs) != 1 {
		t.Fatalf("桥接未正确透传实时插件与目录上下文: %+v", libGW.lastCtx)
	}

	art, err := cli.ResolveLibraryArtwork(ctx, pluginsdk.ResolveLibraryArtworkRequest{ArtworkRef: "/poster.jpg", Width: 500})
	if err != nil || art.URL != "/api/v1/plugin/artwork?token=ok" {
		t.Fatalf("封面解析失败: %+v err=%v", art, err)
	}

	if _, err := cli.ListLibraryTargets(ctx, pluginsdk.LibraryTargetQuery{MediaID: "tmdb:tv:1399"}); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("未授 storage:read 调用 targets 应被拒绝 403，实际: %v", err)
	}

	// 3. 授予 storage:read 后，targets 正常解码与透传，同时验证 page_size 上限夹逼到 200
	if _, err := mgr.UpdatePluginGrants(ctx, "LibraryReaderPlug", []string{pluginsdk.PermMetadataRead, pluginsdk.PermStorageRead}, "admin"); err != nil {
		t.Fatalf("授予双权限失败: %v", err)
	}
	targets, err := cli.ListLibraryTargets(ctx, pluginsdk.LibraryTargetQuery{
		MediaID:  "tmdb:tv:1399",
		Season:   &season1,
		Page:     1,
		PageSize: 500, // 应夹逼至 200
	})
	if err != nil {
		t.Fatalf("ListLibraryTargets 失败: %v", err)
	}
	if len(targets.Items) != 1 || targets.Items[0].FileID != "file:abcd1234" {
		t.Fatalf("targets 响应异常: %+v", targets)
	}
	if libGW.lastTargetQ.MediaID != "tmdb:tv:1399" || libGW.lastTargetQ.Season == nil || *libGW.lastTargetQ.Season != 1 || libGW.lastTargetQ.PageSize != 200 {
		t.Fatalf("targets 解码参数异常: %+v", libGW.lastTargetQ)
	}

	// 4. 实时目录变更透传与撤销 Grant 即时阻断
	dirsGW.Set(nil)
	if _, err := cli.ListLibraryTargets(ctx, pluginsdk.LibraryTargetQuery{MediaID: "tmdb:tv:1399"}); err != nil {
		t.Fatalf("空目录透传调用异常: %v", err)
	}
	if len(libGW.lastCtx.AllowedDirs) != 0 {
		t.Fatalf("撤销目录后应实时透传空目录列表，实际: %+v", libGW.lastCtx.AllowedDirs)
	}

	// 5. 策略拒绝映射为 ErrPolicyBlocked
	libGW.artPolicyErr = true
	_, artErr := cli.ResolveLibraryArtwork(ctx, pluginsdk.ResolveLibraryArtworkRequest{ArtworkRef: "http://127.0.0.1/evil.jpg"})
	if !errors.Is(artErr, pluginsdk.ErrPolicyBlocked) {
		t.Fatalf("期望安全策略拒绝返回 ErrPolicyBlocked，实际: %v", artErr)
	}
	libGW.artPolicyErr = false

	// 6. 撤销 storage:read 权限立即生效
	if _, err := mgr.UpdatePluginGrants(ctx, "LibraryReaderPlug", []string{pluginsdk.PermMetadataRead}, "admin"); err != nil {
		t.Fatalf("撤销 storage:read 失败: %v", err)
	}
	if _, err := cli.ListLibraryTargets(ctx, pluginsdk.LibraryTargetQuery{MediaID: "tmdb:tv:1399"}); !errors.Is(err, pluginsdk.ErrForbidden) {
		t.Fatalf("撤销 storage:read 后应立即返回 403，实际: %v", err)
	}
}
