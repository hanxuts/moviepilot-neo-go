package pluginhost

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func newBatchH08Manager(t *testing.T, sysCfg domain.SystemConfigStore) *Manager {
	t.Helper()
	tmpDir := t.TempDir()
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatalf("生成随机测试签名密钥失败: %v", err)
	}
	mgr, err := NewManager(Config{
		PluginsDir:      filepath.Join(tmpDir, "plugins"),
		ConfigDir:       tmpDir,
		RunDir:          filepath.Join(tmpDir, "run"),
		ProxySignSecret: secret,
		Superuser:       "admin",
		CoreVersion:     "test",
	}, Capabilities{
		SystemConfig: sysCfg,
	})
	if err != nil {
		t.Fatalf("创建测试 Manager 失败: %v", err)
	}
	t.Cleanup(func() {
		_ = mgr.Shutdown(context.Background())
	})
	return mgr
}

// ==================== LOOP9-02：事件零值保留与 failed 状态识别 ====================

func TestBatchH08_LOOP9_02_EventZeroSeasonAndFailedStatus(t *testing.T) {
	t.Run("anyToIntPtr_preserves_zero_for_numeric_types", func(t *testing.T) {
		zInt := 0
		zInt32 := int32(0)
		zInt64 := int64(0)
		validZeroCases := []struct {
			name string
			in   any
		}{
			{"int", int(0)},
			{"int8", int8(0)},
			{"int16", int16(0)},
			{"int32", int32(0)},
			{"int64", int64(0)},
			{"uint", uint(0)},
			{"uint32", uint32(0)},
			{"uint64", uint64(0)},
			{"float32", float32(0)},
			{"float64", float64(0)},
			{"json.Number_int", json.Number("0")},
			{"json.Number_float_int", json.Number("0.0")},
			{"ptr_int", &zInt},
			{"ptr_int32", &zInt32},
			{"ptr_int64", &zInt64},
		}
		for _, tc := range validZeroCases {
			got := anyToIntPtr(tc.in)
			if got == nil || *got != 0 {
				t.Errorf("%s: anyToIntPtr(%T) = %v, want *0", tc.name, tc.in, got)
			}
		}

		var nilIntPtr *int
		invalidCases := []struct {
			name string
			in   any
		}{
			{"nil", nil},
			{"nil_ptr", nilIntPtr},
			{"bad_json_number", json.Number("not-a-number")},
			{"non_int_json_number", json.Number("1.5")},
			{"nan", math.NaN()},
			{"inf", math.Inf(1)},
			{"string", "0"},
		}
		for _, tc := range invalidCases {
			if got := anyToIntPtr(tc.in); got != nil {
				t.Errorf("%s: anyToIntPtr(%T) = %d, want nil", tc.name, tc.in, *got)
			}
		}
	})

	t.Run("convertDomainEvent_preserves_S00_E00_and_failed_status", func(t *testing.T) {
		mgr := newBatchH08Manager(t, nil)

		type transferStructPayload struct {
			TransferID int64  `json:"transfer_id"`
			Title      string `json:"title"`
			MediaType  string `json:"media_type"`
			Season     int    `json:"season"`
			Episode    int    `json:"episode"`
			Status     string `json:"status"`
		}

		evTransfer, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-s00-fail",
			Type: domain.EventType(pluginsdk.EventTransferComplete),
			Payload: transferStructPayload{
				TransferID: 1001,
				Title:      "SpecialShow",
				MediaType:  "电视剧",
				Season:     0,
				Episode:    0,
				Status:     "failed",
			},
		})
		if !ok {
			t.Fatalf("convertDomainEvent(transfer.complete) 返回 false")
		}
		if got := anyToIntPtr(evTransfer.Payload["season"]); got == nil || *got != 0 {
			t.Fatalf("transfer.complete 丢失 S00 零值季号: payload=%+v", evTransfer.Payload)
		}
		if got := anyToIntPtr(evTransfer.Payload["episode"]); got == nil || *got != 0 {
			t.Fatalf("transfer.complete 丢失 E00 零值集号: payload=%+v", evTransfer.Payload)
		}
		if success, ok := evTransfer.Payload["success"].(bool); !ok || success {
			t.Fatalf("status=\"failed\" 绝不能误判为 success=true: payload=%+v", evTransfer.Payload)
		}

		// 验证各种失败状态字符串与缺省默认行为
		for _, rawStatus := range []any{"failed", "FAILED", " fail ", "error", "false", "0", false} {
			clean, _ := sanitizeEventPayload(pluginsdk.EventTransferComplete, map[string]any{
				"transfer_id": int64(2),
				"season":      int64(0),
				"episode":     int32(0),
				"status":      rawStatus,
			})
			if b, ok := clean["success"].(bool); !ok || b {
				t.Errorf("status=%#v 时 success 应为 false，实际 %#v", rawStatus, clean["success"])
			}
			if s := anyToIntPtr(clean["season"]); s == nil || *s != 0 {
				t.Errorf("status=%#v 时 season 应保留 0，实际 %v", rawStatus, s)
			}
		}

		// 默认无 success/status 字段时保持 success=true，且显式 success=false 优先于 status="ok"
		cleanDefault, _ := sanitizeEventPayload(pluginsdk.EventTransferComplete, map[string]any{
			"transfer_id": int64(3),
			"season":      json.Number("0"),
		})
		if b, ok := cleanDefault["success"].(bool); !ok || !b {
			t.Fatalf("缺省 status/success 应维持 success=true，实际 %#v", cleanDefault["success"])
		}
		cleanOverride, _ := sanitizeEventPayload(pluginsdk.EventTransferComplete, map[string]any{
			"transfer_id": int64(4),
			"success":     false,
			"status":      "ok",
		})
		if b, ok := cleanOverride["success"].(bool); !ok || b {
			t.Fatalf("显式 success=false 应优先于 status=ok，实际 %#v", cleanOverride["success"])
		}

		// media.scraped 与 subscribe.matched 同样经 struct -> toPayloadMap(UseNumber) 保留 S00/E00
		type scrapedStruct struct {
			TargetPath string `json:"target_path"`
			Title      string `json:"title"`
			Season     int    `json:"season"`
			Episode    int    `json:"episode"`
		}
		evScraped, ok := mgr.convertDomainEvent(domain.Event{
			ID:   "ev-scraped-s00",
			Type: domain.EventType(pluginsdk.EventMediaScraped),
			Payload: scrapedStruct{
				TargetPath: "/library/tv/SpecialShow/Season 00/SpecialShow - S00E00.mkv",
				Title:      "SpecialShow",
				Season:     0,
				Episode:    0,
			},
		})
		if !ok {
			t.Fatalf("convertDomainEvent(media.scraped) 返回 false")
		}
		if s := anyToIntPtr(evScraped.Payload["season"]); s == nil || *s != 0 {
			t.Fatalf("media.scraped 丢失 season=0: %+v", evScraped.Payload)
		}
		if ep := anyToIntPtr(evScraped.Payload["episode"]); ep == nil || *ep != 0 {
			t.Fatalf("media.scraped 丢失 episode=0: %+v", evScraped.Payload)
		}
	})
}

// ==================== LOOP9-03：copyDirRecursive 显式拦截符号链接 ====================

func TestBatchH08_LOOP9_03_CopyDirRecursiveRejectsSymlink(t *testing.T) {
	base := t.TempDir()
	outsideDir := filepath.Join(base, "outside")
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsideSecret := filepath.Join(outsideDir, "sentinel.txt")
	if err := os.WriteFile(outsideSecret, []byte("SYNTHETIC_OUTSIDE_SENTINEL"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("reject_file_symlink_inside_src", func(t *testing.T) {
		src := filepath.Join(base, "src_file_symlink")
		dst := filepath.Join(base, "dst_file_symlink")
		if err := os.MkdirAll(src, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "manifest.yaml"), []byte("id: Demo\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideSecret, filepath.Join(src, "leak.txt")); err != nil {
			t.Fatal(err)
		}

		err := copyDirRecursive(src, dst)
		if err == nil || !strings.Contains(err.Error(), "符号链接") {
			t.Fatalf("包含文件符号链接时应拒绝拷贝并返回安全错误，实际 err=%v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(dst, "leak.txt")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("不应写出符号链接目标文件，statErr=%v", statErr)
		}
	})

	t.Run("reject_dir_symlink_inside_src", func(t *testing.T) {
		src := filepath.Join(base, "src_dir_symlink")
		dst := filepath.Join(base, "dst_dir_symlink")
		if err := os.MkdirAll(src, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, filepath.Join(src, "escape_dir")); err != nil {
			t.Fatal(err)
		}

		err := copyDirRecursive(src, dst)
		if err == nil || !strings.Contains(err.Error(), "符号链接") {
			t.Fatalf("包含目录符号链接时应拒绝拷贝，实际 err=%v", err)
		}
	})

	t.Run("reject_symlink_src_root", func(t *testing.T) {
		realSrc := filepath.Join(base, "real_root")
		if err := os.MkdirAll(realSrc, 0o755); err != nil {
			t.Fatal(err)
		}
		linkSrc := filepath.Join(base, "link_root")
		if err := os.Symlink(realSrc, linkSrc); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(base, "dst_root_symlink")
		err := copyDirRecursive(linkSrc, dst)
		if err == nil || !strings.Contains(err.Error(), "符号链接") {
			t.Fatalf("源目录本身为符号链接时应拒绝拷贝，实际 err=%v", err)
		}
	})

	t.Run("reject_symlink_at_destination_target", func(t *testing.T) {
		src := filepath.Join(base, "src_clean_for_dst_check")
		dst := filepath.Join(base, "dst_with_preexisting_symlink")
		if err := os.MkdirAll(src, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dst, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "payload.txt"), []byte("OVERWRITE_ATTEMPT"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideSecret, filepath.Join(dst, "payload.txt")); err != nil {
			t.Fatal(err)
		}

		err := copyDirRecursive(src, dst)
		if err == nil || !strings.Contains(err.Error(), "符号链接") {
			t.Fatalf("目标路径存在符号链接时应拒绝覆写，实际 err=%v", err)
		}
		gotOutside, rErr := os.ReadFile(outsideSecret)
		if rErr != nil || string(gotOutside) != "SYNTHETIC_OUTSIDE_SENTINEL" {
			t.Fatalf("外部宿主机文件不应被覆写: err=%v content=%q", rErr, string(gotOutside))
		}
	})

	t.Run("allow_regular_files_and_dirs", func(t *testing.T) {
		src := filepath.Join(base, "src_valid")
		dst := filepath.Join(base, "dst_valid")
		if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "sub", "data.txt"), []byte("ok-data"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := copyDirRecursive(src, dst); err != nil {
			t.Fatalf("合法普通插件目录拷贝失败: %v", err)
		}
		got, err := os.ReadFile(filepath.Join(dst, "sub", "data.txt"))
		if err != nil || string(got) != "ok-data" {
			t.Fatalf("拷贝结果校验失败: err=%v content=%q", err, string(got))
		}
	})
}

// ==================== LOOP1-06：Cron 单飞 token 归属防误释放 ====================

func TestBatchH08_LOOP1_06_CronFlightTokenOwnership(t *testing.T) {
	mgr := newBatchH08Manager(t, nil)

	// 1. cron1 获取占位
	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	key1, tok1, ok1 := mgr.tryAcquireCronFlight("DemoCron", "sync_job", cancel1)
	if !ok1 || tok1 == 0 {
		t.Fatalf("cron1 应成功获取占位: ok=%v tok=%d", ok1, tok1)
	}

	// 2. 插件重启/停机清理 in-flight（会取消 ctx1 并清空占位），随后 cron2 启动获取新占位
	mgr.clearPluginCronInFlight("DemoCron")
	if ctx1.Err() == nil {
		t.Fatalf("clearPluginCronInFlight 应取消 cron1 的上下文")
	}

	_, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	key2, tok2, ok2 := mgr.tryAcquireCronFlight("DemoCron", "sync_job", cancel2)
	if !ok2 || tok2 == 0 || tok2 == tok1 {
		t.Fatalf("cron2 应获取全新的递增 token: ok=%v tok1=%d tok2=%d", ok2, tok1, tok2)
	}

	// 3. 滞后退出的 cron1 调用 releaseCronFlight(key1, tok1) 绝不能误释放 cron2 的占位
	mgr.releaseCronFlight(key1, tok1)

	// 4. 此时 cron3 尝试获取同一 job 必须被拦截（证明 cron2 占位仍在）
	_, cancel3 := context.WithCancel(context.Background())
	defer cancel3()
	if _, _, ok3 := mgr.tryAcquireCronFlight("DemoCron", "sync_job", cancel3); ok3 {
		t.Fatalf("cron1 滞后释放不应清空 cron2 占位，cron3 不应并发抢入")
	}

	// 5. cron2 正常结束后，cron4 可以获取新占位
	mgr.releaseCronFlight(key2, tok2)
	_, cancel4 := context.WithCancel(context.Background())
	defer cancel4()
	key4, tok4, ok4 := mgr.tryAcquireCronFlight("DemoCron", "sync_job", cancel4)
	if !ok4 || tok4 <= tok2 {
		t.Fatalf("cron2 释放后 cron4 应能获取更大 token: ok=%v tok2=%d tok4=%d", ok4, tok2, tok4)
	}
	mgr.releaseCronFlight(key4, tok4)

	// 6. 并发 -race 压力验证：多线程交替 acquire / clear / stale-release 不触发竞态且无幽灵释放
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				_, c := context.WithCancel(context.Background())
				k, tok, acq := mgr.tryAcquireCronFlight("RacePlug", "job", c)
				if acq {
					if j%5 == 0 {
						mgr.clearPluginCronInFlight("RacePlug")
					}
					mgr.releaseCronFlight(k, tok)
				}
				c()
			}
		}()
	}
	wg.Wait()
	mgr.clearPluginCronInFlight("RacePlug")
}

// ==================== LOOP4-10：UpdatePluginGrants 生命周期锁防并发卸载残留 ====================

type blockingGrantSystemConfigStore struct {
	mu       sync.Mutex
	data     map[string]any
	onDelete func(key string)
	onSet    func(key string)
}

func newBlockingGrantSystemConfigStore() *blockingGrantSystemConfigStore {
	return &blockingGrantSystemConfigStore{data: make(map[string]any)}
}

func (s *blockingGrantSystemConfigStore) GetConfig(_ context.Context, key string) (any, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[key]
	return v, ok, nil
}

func (s *blockingGrantSystemConfigStore) SetConfig(_ context.Context, key string, value any) error {
	if s.onSet != nil {
		s.onSet(key)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = value
	return nil
}

func (s *blockingGrantSystemConfigStore) ListConfigs(_ context.Context) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]any, len(s.data))
	for k, v := range s.data {
		out[k] = v
	}
	return out, nil
}

func (s *blockingGrantSystemConfigStore) DeleteConfig(_ context.Context, key string) error {
	if s.onDelete != nil {
		s.onDelete(key)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, key)
	return nil
}

func TestBatchH08_LOOP4_10_UpdateGrantsConcurrentUninstall(t *testing.T) {
	t.Run("uninstall_first_blocks_concurrent_update_and_leaves_no_zombie_grant", func(t *testing.T) {
		store := newBlockingGrantSystemConfigStore()
		deleteEntered := make(chan struct{})
		allowDeleteProceed := make(chan struct{})
		var deleteOnce sync.Once
		store.onDelete = func(key string) {
			if key == sysCfgPrefixPluginGrants+"RaceGrantPlug" {
				deleteOnce.Do(func() {
					close(deleteEntered)
					<-allowDeleteProceed
				})
			}
		}

		mgr := newBatchH08Manager(t, store)
		plugDir := filepath.Join(mgr.cfg.PluginsDir, "RaceGrantPlug")
		if err := os.MkdirAll(plugDir, 0o755); err != nil {
			t.Fatal(err)
		}
		mp := newManagedPlugin(plugDir, pluginsdk.Manifest{
			ID:               "RaceGrantPlug",
			Name:             "RaceGrantPlug",
			Version:          "1.0.0",
			StorageNamespace: "RaceGrantPlug",
			Permissions:      []string{pluginsdk.PermKVRead, pluginsdk.PermKVWrite},
		})
		mgr.mu.Lock()
		mgr.plugins["RaceGrantPlug"] = mp
		mgr.mu.Unlock()

		// 预置旧授权快照
		if _, err := mgr.UpdatePluginGrants(context.Background(), "RaceGrantPlug", []string{pluginsdk.PermKVRead}, "admin"); err != nil {
			t.Fatalf("预置授权失败: %v", err)
		}

		uninstallErrCh := make(chan error, 1)
		go func() {
			_, err := mgr.Uninstall(context.Background(), "RaceGrantPlug", false)
			uninstallErrCh <- err
		}()

		// 等 Uninstall 持 pluginOpLock 并执行到 deleteGrantRecord
		<-deleteEntered

		updateErrCh := make(chan error, 1)
		go func() {
			_, err := mgr.UpdatePluginGrants(context.Background(), "RaceGrantPlug", []string{pluginsdk.PermKVRead, pluginsdk.PermKVWrite}, "admin")
			updateErrCh <- err
		}()

		// UpdatePluginGrants 必须等待 Uninstall 释放 pluginOpLock，不能抢先完成
		select {
		case err := <-updateErrCh:
			t.Fatalf("Uninstall 持有 pluginOpLock 期间 UpdatePluginGrants 不应并发返回: err=%v", err)
		case <-time.After(80 * time.Millisecond):
		}

		close(allowDeleteProceed)
		if err := <-uninstallErrCh; err != nil {
			t.Fatalf("Uninstall 失败: %v", err)
		}
		if err := <-updateErrCh; err == nil {
			t.Fatalf("卸载完成后滞后的 UpdatePluginGrants 必须返回错误，严禁写回僵尸授权")
		}

		if _, exists, _ := store.GetConfig(context.Background(), sysCfgPrefixPluginGrants+"RaceGrantPlug"); exists {
			t.Fatalf("已卸载插件残留僵尸 PluginGrants 记录")
		}
	})

	t.Run("update_first_blocks_uninstall_until_done_then_uninstall_cleans_grant", func(t *testing.T) {
		store := newBlockingGrantSystemConfigStore()
		setEntered := make(chan struct{})
		allowSetProceed := make(chan struct{})
		var setOnce sync.Once
		store.onSet = func(key string) {
			if key == sysCfgPrefixPluginGrants+"OrderGrantPlug" {
				setOnce.Do(func() {
					close(setEntered)
					<-allowSetProceed
				})
			}
		}

		mgr := newBatchH08Manager(t, store)
		plugDir := filepath.Join(mgr.cfg.PluginsDir, "OrderGrantPlug")
		if err := os.MkdirAll(plugDir, 0o755); err != nil {
			t.Fatal(err)
		}
		mp := newManagedPlugin(plugDir, pluginsdk.Manifest{
			ID:               "OrderGrantPlug",
			Name:             "OrderGrantPlug",
			Version:          "1.0.0",
			StorageNamespace: "OrderGrantPlug",
			Permissions:      []string{pluginsdk.PermKVRead},
		})
		mgr.mu.Lock()
		mgr.plugins["OrderGrantPlug"] = mp
		mgr.mu.Unlock()

		updateErrCh := make(chan error, 1)
		go func() {
			_, err := mgr.UpdatePluginGrants(context.Background(), "OrderGrantPlug", []string{pluginsdk.PermKVRead}, "admin")
			updateErrCh <- err
		}()
		<-setEntered

		uninstallErrCh := make(chan error, 1)
		go func() {
			_, err := mgr.Uninstall(context.Background(), "OrderGrantPlug", false)
			uninstallErrCh <- err
		}()

		select {
		case err := <-uninstallErrCh:
			t.Fatalf("UpdatePluginGrants 持有 pluginOpLock 期间 Uninstall 不应抢先完成: err=%v", err)
		case <-time.After(80 * time.Millisecond):
		}

		close(allowSetProceed)
		if err := <-updateErrCh; err != nil {
			t.Fatalf("先入场的 UpdatePluginGrants 应正常完成: %v", err)
		}
		if err := <-uninstallErrCh; err != nil {
			t.Fatalf("后入场的 Uninstall 应正常完成: %v", err)
		}
		if _, exists, _ := store.GetConfig(context.Background(), sysCfgPrefixPluginGrants+"OrderGrantPlug"); exists {
			t.Fatalf("Uninstall 完成后不应残留 PluginGrants 记录")
		}
	})

	t.Run("update_rejected_after_manager_shutdown", func(t *testing.T) {
		mgr := newBatchH08Manager(t, nil)
		if err := mgr.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown 失败: %v", err)
		}
		_, err := mgr.UpdatePluginGrants(context.Background(), "AnyPlug", []string{pluginsdk.PermKVRead}, "admin")
		if !errors.Is(err, ErrManagerClosed) {
			t.Fatalf("Shutdown 后 UpdatePluginGrants 应返回 ErrManagerClosed，实际 %v", err)
		}
	})
}

// ==================== LOOP7-06：插件代理签名绑定全部规范化业务 query ====================

type mockProxyRuntime struct {
	transport http.RoundTripper
	token     string
}

func (r *mockProxyRuntime) Kind() string                 { return "mock" }
func (r *mockProxyRuntime) PID() int                     { return 0 }
func (r *mockProxyRuntime) PGID() int                    { return 0 }
func (r *mockProxyRuntime) Client() *http.Client         { return &http.Client{Transport: r.transport} }
func (r *mockProxyRuntime) Transport() http.RoundTripper { return r.transport }
func (r *mockProxyRuntime) SocketPath() string           { return "" }
func (r *mockProxyRuntime) Token() string                { return r.token }
func (r *mockProxyRuntime) Stop(context.Context, time.Duration, chan error) {
}
func (r *mockProxyRuntime) Kill()       {}
func (r *mockProxyRuntime) CloseStdin() {}

func TestBatchH08_LOOP7_06_ProxySignatureBindsQueryParams(t *testing.T) {
	mgr := newBatchH08Manager(t, nil)

	var backendHits atomic.Int32
	rt := &mockProxyRuntime{
		token: "test-ephemeral-token",
		transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			backendHits.Add(1)
			body, _ := json.Marshal(map[string]any{
				"path":  req.URL.Path,
				"query": req.URL.RawQuery,
				"actor": req.Header.Get(pluginsdk.HeaderActor),
			})
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(string(body))),
				Request:    req,
			}, nil
		}),
	}

	mp := newManagedPlugin(filepath.Join(mgr.cfg.PluginsDir, "SigQueryDemo"), pluginsdk.Manifest{
		ID:               "SigQueryDemo",
		Name:             "SigQueryDemo",
		Version:          "1.0.0",
		StorageNamespace: "SigQueryDemo",
		HTTPProxy: pluginsdk.HTTPProxySpec{
			Enabled: true,
			Routes: []pluginsdk.HTTPProxyRouteSpec{
				{Prefix: "/public", MinRole: "user"},
			},
		},
	})
	mp.state = StateRunning
	mp.enabled = true
	mp.runtime = rt
	mgr.mu.Lock()
	mgr.plugins["SigQueryDemo"] = mp
	mgr.mu.Unlock()

	actor := ProxyActor{Username: "alice", Role: "user", IsSuperuser: false}

	// 1. ResolveProxyMinRole 正确忽略 ?query 部分
	role, enabled, err := mgr.ResolveProxyMinRole("SigQueryDemo", "/public/read?file=alice.txt")
	if err != nil || !enabled || role != "user" {
		t.Fatalf("ResolveProxyMinRole 应识别带 query 路径为 user，实际 role=%q enabled=%v err=%v", role, enabled, err)
	}

	// 2. 签发无 query 路径后，追加任意 query 均必须拒绝
	noQuerySigned, err := mgr.SignProxyURL("SigQueryDemo", "/public/read", actor, 60*time.Second)
	if err != nil {
		t.Fatalf("SignProxyURL(无 query) 失败: %v", err)
	}
	if _, ok := mgr.VerifyProxySignature(http.MethodGet, "SigQueryDemo", "/public/read", noQuerySigned.Sig); !ok {
		t.Fatalf("无 query 原样验签应通过")
	}
	if _, ok := mgr.VerifyProxySignature(http.MethodGet, "SigQueryDemo", "/public/read?file=other.secret&admin_debug=1", noQuerySigned.Sig); ok {
		t.Fatalf("无 query 签名附加业务参数时 VerifyProxySignature 必须拒绝")
	}
	if _, ok := mgr.VerifyProxySignatureWithQuery(http.MethodGet, "SigQueryDemo", "/public/read", "sig="+url.QueryEscape(noQuerySigned.Sig)+"&file=other.secret", noQuerySigned.Sig); ok {
		t.Fatalf("无 query 签名附加业务参数时 VerifyProxySignatureWithQuery 必须拒绝")
	}

	// 直接调用 ServeProxy 时同样必须拦截篡改 query，绝不透传给插件后端
	tamperedReq := httptest.NewRequest(http.MethodGet, noQuerySigned.URL+"&file=other.secret&admin_debug=1", nil)
	tamperedRec := httptest.NewRecorder()
	mgr.ServeProxy(tamperedRec, tamperedReq, "SigQueryDemo", "/public/read", actor)
	if tamperedRec.Code != http.StatusUnauthorized {
		t.Fatalf("ServeProxy 拦截篡改 query 应返回 401，实际 %d body=%s", tamperedRec.Code, tamperedRec.Body.String())
	}
	if backendHits.Load() != 0 {
		t.Fatalf("被拦截的篡改请求绝不应转发到插件后端，实际 hits=%d", backendHits.Load())
	}

	// 3. 签发带业务 query 路径：规范化排序等价放行，任何增删改或非法编码均拒绝
	withQuerySigned, err := mgr.SignProxyURL("SigQueryDemo", "/public/read?b=2&a=1&tag=z&tag=a&sig=ignored_old", actor, 60*time.Second)
	if err != nil {
		t.Fatalf("SignProxyURL(带 query) 失败: %v", err)
	}
	if !strings.Contains(withQuerySigned.URL, "a=1&b=2&tag=a&tag=z&sig=") {
		t.Fatalf("签发 URL 应包含规范化 query 且排除旧 sig: %s", withQuerySigned.URL)
	}

	// 原样顺序与重排顺序均合法
	reorderedQuery := "tag=z&b=2&sig=" + url.QueryEscape(withQuerySigned.Sig) + "&tag=a&a=1"
	if gotActor, ok := mgr.VerifyProxySignatureWithQuery(http.MethodGet, "SigQueryDemo", "/public/read", reorderedQuery, withQuerySigned.Sig); !ok || gotActor.Username != "alice" {
		t.Fatalf("等价重排 query 参数验签应通过: ok=%v actor=%+v", ok, gotActor)
	}
	if _, ok := mgr.VerifyProxySignatureWithQuery(http.MethodHead, "SigQueryDemo", "/public/read", reorderedQuery, withQuerySigned.Sig); !ok {
		t.Fatalf("HEAD 方法等价重排 query 验签应通过")
	}

	// 经 ServeProxy 正常转发且剥离 sig
	okReq := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/proxy/SigQueryDemo/public/read?"+reorderedQuery, nil)
	okRec := httptest.NewRecorder()
	mgr.ServeProxy(okRec, okReq, "SigQueryDemo", "/public/read", actor)
	if okRec.Code != http.StatusOK {
		t.Fatalf("合法带 query 签名经 ServeProxy 转发失败: status=%d body=%s", okRec.Code, okRec.Body.String())
	}
	var echoed map[string]any
	if err := json.Unmarshal(okRec.Body.Bytes(), &echoed); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(anyToString(echoed["query"]), "sig=") || !strings.Contains(anyToString(echoed["query"]), "a=1") {
		t.Fatalf("后端收到的 query 应保留业务参数并剥离 sig: %+v", echoed)
	}

	// 篡改/删减/新增/重复 sig/非法编码全部拒绝
	badQueries := []string{
		"",
		"a=1&b=9&tag=a&tag=z",
		"a=1&b=2&tag=a&tag=z&extra=1",
		"a=1&tag=a&tag=z",
		"a=1&b=2&tag=a&tag=z&sig=" + url.QueryEscape(withQuerySigned.Sig) + "&sig=dup",
		"a=%zz&b=2",
	}
	for _, bq := range badQueries {
		if _, ok := mgr.VerifyProxySignatureWithQuery(http.MethodGet, "SigQueryDemo", "/public/read", bq, withQuerySigned.Sig); ok {
			t.Errorf("非法或被篡改的 query=%q 必须验签失败", bq)
		}
	}
	if _, ok := mgr.VerifyProxySignature(http.MethodGet, "SigQueryDemo", "/public/read", withQuerySigned.Sig); ok {
		t.Fatalf("剥离全部 query 后 VerifyProxySignature 必须拒绝")
	}
}

// ==================== LOOP9-04：Cron dom 与 dow 同时非通配遵循标准 Vixie Cron || 语义 ====================

func TestBatchH08_LOOP9_04_CronDomDowOrSemantics(t *testing.T) {
	t.Run("both_dom_and_dow_restricted_uses_OR", func(t *testing.T) {
		sched, err := parseCronExpr("0 12 15 * 1")
		if err != nil {
			t.Fatalf("parseCronExpr 失败: %v", err)
		}
		// 仅命中 dom（2026-07-15 为周三）
		domOnly := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
		if !sched.Matches(domOnly) {
			t.Fatalf("仅命中 dom(15日/周三) 按 Vixie || 语义应为 true")
		}
		// 仅命中 dow（2026-06-22 为周一）
		dowOnly := time.Date(2026, 6, 22, 12, 0, 0, 0, time.UTC)
		if !sched.Matches(dowOnly) {
			t.Fatalf("仅命中 dow(22日/周一) 按 Vixie || 语义应为 true")
		}
		// 两者皆命中（2026-06-15 为周一）
		both := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
		if !sched.Matches(both) {
			t.Fatalf("同时命中 dom 与 dow 应为 true")
		}
		// 两者皆不命中（2026-06-16 为周二）
		neither := time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)
		if sched.Matches(neither) {
			t.Fatalf("dom 与 dow 均不命中应为 false")
		}
		// 小时不匹配仍应返回 false
		wrongHour := time.Date(2026, 6, 15, 13, 0, 0, 0, time.UTC)
		if sched.Matches(wrongHour) {
			t.Fatalf("小时不匹配应为 false")
		}
	})

	t.Run("wildcard_single_side_and_step_combinations", func(t *testing.T) {
		// 仅 dom 受限：0 12 15 * *
		domOnlySched, err := parseCronExpr("0 12 15 * *")
		if err != nil {
			t.Fatal(err)
		}
		if !domOnlySched.Matches(time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)) {
			t.Fatalf("0 12 15 * * 应命中 15 日")
		}
		if domOnlySched.Matches(time.Date(2026, 7, 16, 12, 0, 0, 0, time.UTC)) {
			t.Fatalf("0 12 15 * * 不应命中 16 日")
		}

		// 仅 dow 受限：0 12 * * 1
		dowOnlySched, err := parseCronExpr("0 12 * * 1")
		if err != nil {
			t.Fatal(err)
		}
		if !dowOnlySched.Matches(time.Date(2026, 6, 22, 12, 0, 0, 0, time.UTC)) {
			t.Fatalf("0 12 * * 1 应命中周一")
		}
		if dowOnlySched.Matches(time.Date(2026, 6, 23, 12, 0, 0, 0, time.UTC)) {
			t.Fatalf("0 12 * * 1 不应命中周二")
		}

		// 两者皆通配：0 12 * * *
		anySched, err := parseCronExpr("0 12 * * *")
		if err != nil {
			t.Fatal(err)
		}
		if !anySched.Matches(time.Date(2026, 6, 23, 12, 0, 0, 0, time.UTC)) {
			t.Fatalf("0 12 * * * 应命中任意日期 12:00")
		}

		// 步长 */2 为非通配：0 12 */2 * 1 -> 奇数日 OR 周一
		stepSched, err := parseCronExpr("0 12 */2 * 1")
		if err != nil {
			t.Fatal(err)
		}
		// 2026-06-22 是偶数日(22)但是周一 -> OR 命中 true
		if !stepSched.Matches(time.Date(2026, 6, 22, 12, 0, 0, 0, time.UTC)) {
			t.Fatalf("0 12 */2 * 1 对偶数日周一应按 || 命中")
		}
		// 2026-06-16 是偶数日(16)且周二 -> false
		if stepSched.Matches(time.Date(2026, 6, 16, 12, 0, 0, 0, time.UTC)) {
			t.Fatalf("0 12 */2 * 1 对偶数日周二不应命中")
		}

		// 周日 7 折算 0 与 dom 组合：0 12 15 * 7
		sunSched, err := parseCronExpr("0 12 15 * 7")
		if err != nil {
			t.Fatal(err)
		}
		// 2026-06-21 为周日（非 15 日）
		if !sunSched.Matches(time.Date(2026, 6, 21, 12, 0, 0, 0, time.UTC)) {
			t.Fatalf("0 12 15 * 7 应命中周日")
		}
	})
}
