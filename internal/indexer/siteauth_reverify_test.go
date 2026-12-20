package indexer

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type countingConfigStore struct {
	mu     sync.Mutex
	data   map[string]any
	writes map[string]int
}

func newCountingConfigStore() *countingConfigStore {
	return &countingConfigStore{
		data:   make(map[string]any),
		writes: make(map[string]int),
	}
}

func (s *countingConfigStore) GetConfig(_ context.Context, key string) (any, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[key]
	return v, ok, nil
}

func (s *countingConfigStore) SetConfig(_ context.Context, key string, val any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = val
	s.writes[key]++
	return nil
}

func (s *countingConfigStore) ListConfigs(_ context.Context) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make(map[string]any, len(s.data))
	for k, v := range s.data {
		cp[k] = v
	}
	return cp, nil
}

func (s *countingConfigStore) writeCount(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writes[key]
}

func newSyntheticAuthRegistry() *BundleRegistry {
	return NewBundleRegistryWithBundle(&SitesBundle{
		AuthSites: map[string]AuthSiteSpec{
			"example_primary": {
				Name:     "ExamplePrimary",
				Domain:   "primary.example.test",
				BaseURL:  "https://primary.example.test",
				Protocol: "nexusphp_passkey_rss",
				Params: map[string]AuthParamSpec{
					"uid":     {Name: "UID", Type: "string"},
					"passkey": {Name: "Passkey", Type: "string"},
				},
			},
			"example_backup": {
				Name:     "ExampleBackup",
				Domain:   "backup.example.test",
				BaseURL:  "https://backup.example.test",
				Protocol: "mteam_apikey",
				Params: map[string]AuthParamSpec{
					"apikey": {Name: "APIKey", Type: "string"},
				},
			},
		},
	})
}

func TestSiteAuthReverifyFreshShortCircuitAndBootstrapSkip(t *testing.T) {
	ctx := context.Background()
	reg := newSyntheticAuthRegistry()
	store := newCountingConfigStore()
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "DEBUG"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)
	sysLog := logMgr.Logger(domain.ScopeSystem)

	var mu sync.Mutex
	now := time.Date(2026, 12, 19, 4, 0, 0, 0, time.UTC)
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	var verifierCalls atomic.Int32
	mgr := NewSiteAuthManager(SiteAuthOptions{
		Registry:  reg,
		Store:     store,
		SecretKey: "synthetic-test-secret-key-32bytes!",
		NowFunc:   getNow,
		Logger:    sysLog,
		Verifier: func(_ context.Context, _ string, _ AuthSiteSpec, _ map[string]string) (AuthDiagCode, string) {
			verifierCalls.Add(1)
			return DiagOK, "verified"
		},
	})

	// 1. 首次认证成功并签发 30 天票据
	authRes := mgr.Authenticate(ctx, UserSiteAuthParams{
		Site:   "example_primary",
		Params: FlexStringMap{"uid": "10001", "passkey": "synthetic-passkey-001"},
	})
	if !authRes.Success || authRes.AuthLevel != 2 {
		t.Fatalf("首次认证应成功: %+v", authRes)
	}
	if verifierCalls.Load() != 1 {
		t.Fatalf("首次认证应调用 verifier 1 次，实际 %d", verifierCalls.Load())
	}
	paramsWritesAfterAuth := store.writeCount(SystemConfigKeyUserSiteAuthParams)
	receiptWritesAfterAuth := store.writeCount(SystemConfigKeySiteAuthReceipt)

	// 2. 票据新鲜期内（+2h < 12h）调用非强制后台复验：应本地短路（0 实网请求、0 写库、0 INFO）
	advance(2 * time.Hour)
	res, err := mgr.ReverifyIfStale(ctx)
	if err != nil || !res.Success || res.AuthLevel != 2 || res.DiagCode != DiagOK {
		t.Fatalf("新鲜期内后台复验应短路返回 DiagOK: res=%+v err=%v", res, err)
	}
	if verifierCalls.Load() != 1 {
		t.Fatalf("新鲜期内短路不应调用 verifier，实际总调用=%d", verifierCalls.Load())
	}
	if store.writeCount(SystemConfigKeyUserSiteAuthParams) != paramsWritesAfterAuth ||
		store.writeCount(SystemConfigKeySiteAuthReceipt) != receiptWritesAfterAuth {
		t.Fatalf("新鲜期内短路不应写库，paramsWrites=%d->%d receiptWrites=%d->%d",
			paramsWritesAfterAuth, store.writeCount(SystemConfigKeyUserSiteAuthParams),
			receiptWritesAfterAuth, store.writeCount(SystemConfigKeySiteAuthReceipt))
	}
	qRes, err := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSystem, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range qRes.Items {
		if rec.Level == "INFO" && strings.Contains(rec.Message, "站点认证复验成功") {
			t.Fatalf("新鲜期内短路绝不应输出复验成功 INFO 日志: %+v", rec)
		}
	}

	// 3. 模拟新鲜期内重启（+3h < 12h）：Bootstrap 应零阻塞解锁且不发实网请求
	advance(1 * time.Hour)
	restartedFresh := NewSiteAuthManager(SiteAuthOptions{
		Registry:  reg,
		Store:     store,
		SecretKey: "synthetic-test-secret-key-32bytes!",
		NowFunc:   getNow,
		Logger:    sysLog,
		Verifier: func(_ context.Context, _ string, _ AuthSiteSpec, _ map[string]string) (AuthDiagCode, string) {
			verifierCalls.Add(1)
			return DiagOK, "verified"
		},
	})
	stFresh := restartedFresh.Bootstrap(ctx)
	restartedFresh.WaitBackground()
	if !stFresh.Authenticated || stFresh.AuthLevel != 2 || stFresh.InGraceMode {
		t.Fatalf("新鲜期内重启应直接解锁且非宽限态: %+v", stFresh)
	}
	if verifierCalls.Load() != 1 {
		t.Fatalf("新鲜期内重启 Bootstrap 不应发起实网复验，verifierCalls=%d", verifierCalls.Load())
	}

	// 4. 模拟超出新鲜期重启（+13h > 12h）：Bootstrap 零阻塞解锁宽限态并异步复验 1 次
	advance(10 * time.Hour)
	verifyGate := make(chan struct{})
	var verifyGateOnce sync.Once
	releaseVerify := func() { verifyGateOnce.Do(func() { close(verifyGate) }) }
	defer releaseVerify()
	restartedStale := NewSiteAuthManager(SiteAuthOptions{
		Registry:  reg,
		Store:     store,
		SecretKey: "synthetic-test-secret-key-32bytes!",
		NowFunc:   getNow,
		Logger:    sysLog,
		Verifier: func(_ context.Context, _ string, _ AuthSiteSpec, _ map[string]string) (AuthDiagCode, string) {
			verifierCalls.Add(1)
			<-verifyGate
			return DiagOK, "verified"
		},
	})
	stStale := restartedStale.Bootstrap(ctx)
	if !stStale.Authenticated || stStale.AuthLevel != 2 || !stStale.InGraceMode {
		t.Fatalf("超出新鲜期重启应先以宽限态零阻塞解锁: %+v", stStale)
	}
	releaseVerify()
	restartedStale.WaitBackground()
	if verifierCalls.Load() != 2 {
		t.Fatalf("超出新鲜期重启应异步执行 1 次复验，实际 verifierCalls=%d", verifierCalls.Load())
	}
}

func TestSiteAuthReverifyStaleGraceBackoffAndLogLevels(t *testing.T) {
	ctx := context.Background()
	reg := newSyntheticAuthRegistry()
	store := newCountingConfigStore()
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "DEBUG"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)
	sysLog := logMgr.Logger(domain.ScopeSystem)

	var mu sync.Mutex
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	primaryDiag := DiagOK
	backupDiag := DiagInvalidCredentials
	getNow := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}
	setDiags := func(p, b AuthDiagCode) {
		mu.Lock()
		primaryDiag = p
		backupDiag = b
		mu.Unlock()
	}

	var verifierCalls atomic.Int32
	mgr := NewSiteAuthManager(SiteAuthOptions{
		Registry:  reg,
		Store:     store,
		SecretKey: "synthetic-test-secret-key-32bytes!",
		NowFunc:   getNow,
		Logger:    sysLog,
		Verifier: func(_ context.Context, siteKey string, _ AuthSiteSpec, _ map[string]string) (AuthDiagCode, string) {
			verifierCalls.Add(1)
			mu.Lock()
			p, b := primaryDiag, backupDiag
			mu.Unlock()
			if siteKey == "example_primary" {
				return p, "primary-resp"
			}
			return b, "backup-resp"
		},
	})

	if res := mgr.Authenticate(ctx, UserSiteAuthParams{
		Site:         "example_primary",
		Params:       FlexStringMap{"uid": "10002", "passkey": "synthetic-passkey-002"},
		BackupSite:   "example_backup",
		BackupParams: FlexStringMap{"apikey": "synthetic-apikey-002"},
	}); !res.Success {
		t.Fatalf("初始认证失败: %+v", res)
	}

	countReverifySuccessLogs := func() (infoCnt, debugCnt int) {
		qRes, qErr := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSystem, Limit: 200})
		if qErr != nil {
			t.Fatal(qErr)
		}
		for _, rec := range qRes.Items {
			if strings.Contains(rec.Message, "站点认证复验成功") {
				switch rec.Level {
				case "INFO":
					infoCnt++
				case "DEBUG":
					debugCnt++
				}
			}
		}
		return infoCnt, debugCnt
	}

	// 1. 超过 minAge (13h) 后执行后台非强制复验且状态无跃迁 -> 触发复验但仅输出 DEBUG，不输出 INFO
	advance(13 * time.Hour)
	beforeCalls := verifierCalls.Load()
	res1, err := mgr.ReverifyIfStale(ctx)
	if err != nil || !res1.Success || res1.DiagCode != DiagOK {
		t.Fatalf("超过 minAge 后台复验应成功: res=%+v err=%v", res1, err)
	}
	if verifierCalls.Load() != beforeCalls+1 {
		t.Fatalf("超过 minAge 应触发 1 次实网复验，实际增量=%d", verifierCalls.Load()-beforeCalls)
	}
	infoCnt, debugCnt := countReverifySuccessLogs()
	if infoCnt != 0 || debugCnt != 1 {
		t.Fatalf("无状态变化的后台复验应走 DEBUG 而非 INFO，实际 info=%d debug=%d", infoCnt, debugCnt)
	}

	// 2. 新鲜期内手动 Force 复验 -> 绕过新鲜度门禁且输出 INFO
	advance(10 * time.Minute)
	beforeCalls = verifierCalls.Load()
	res2, err := mgr.Reverify(ctx)
	if err != nil || !res2.Success {
		t.Fatalf("手动强制复验应成功: res=%+v err=%v", res2, err)
	}
	if verifierCalls.Load() != beforeCalls+1 {
		t.Fatalf("手动强制复验应立即调用 verifier")
	}
	infoCnt, debugCnt = countReverifySuccessLogs()
	if infoCnt != 1 || debugCnt != 1 {
		t.Fatalf("手动强制复验应输出 INFO，实际 info=%d debug=%d", infoCnt, debugCnt)
	}

	// 3. 超期后网络临时异常进入宽限期 -> 退避期（<1h）内短路；满退避期（>=1h）后自动尝试恢复并输出 INFO
	advance(13 * time.Hour)
	setDiags(DiagNetworkError, DiagNetworkError)
	resGrace, err := mgr.ReverifyIfStale(ctx)
	if err != nil || !resGrace.Success || resGrace.AuthLevel != 2 || !mgr.Status().InGraceMode {
		t.Fatalf("临时网络错误应维持宽限期 auth_level=2: res=%+v st=%+v err=%v", resGrace, mgr.Status(), err)
	}

	// 退避期 20m < 1h：不应再次请求远端
	advance(20 * time.Minute)
	callsDuringBackoff := verifierCalls.Load()
	resBackoff, err := mgr.ReverifyIfStale(ctx)
	if err != nil || !resBackoff.Success || resBackoff.AuthLevel != 2 {
		t.Fatalf("宽限退避期应保持宽限状态: res=%+v err=%v", resBackoff, err)
	}
	if verifierCalls.Load() != callsDuringBackoff {
		t.Fatalf("宽限退避期内不应再次调用 verifier，calls=%d->%d", callsDuringBackoff, verifierCalls.Load())
	}

	// 超过 1h 退避期且远端恢复 -> 自动尝试恢复并因从宽限态恢复输出 INFO
	advance(45 * time.Minute)
	setDiags(DiagOK, DiagInvalidCredentials)
	callsBeforeRecover := verifierCalls.Load()
	resRecover, err := mgr.ReverifyIfStale(ctx)
	if err != nil || !resRecover.Success || mgr.Status().InGraceMode {
		t.Fatalf("退避期满后应恢复正常认证态: res=%+v st=%+v err=%v", resRecover, mgr.Status(), err)
	}
	if verifierCalls.Load() != callsBeforeRecover+1 {
		t.Fatalf("退避期满后应触发 1 次恢复复验")
	}
	infoCnt, _ = countReverifySuccessLogs()
	if infoCnt != 2 {
		t.Fatalf("从宽限态恢复成功应输出 INFO，实际 info=%d", infoCnt)
	}

	// 4. 主站凭据失效切换至备用站（usedBackup == true）-> 输出 INFO
	advance(13 * time.Hour)
	setDiags(DiagInvalidCredentials, DiagOK)
	resBackup, err := mgr.ReverifyIfStale(ctx)
	if err != nil || !resBackup.Success || !resBackup.UsedBackup || resBackup.Site != "example_backup" {
		t.Fatalf("主站失效且备用站有效时应切备用站: res=%+v err=%v", resBackup, err)
	}
	infoCnt, _ = countReverifySuccessLogs()
	if infoCnt != 3 {
		t.Fatalf("切换备用站复验成功应输出 INFO，实际 info=%d", infoCnt)
	}

	// 5. 状态跃迁（auth_level 1 -> 2）通过非强制复验升级 -> 输出 INFO
	plainStore := newCountingConfigStore()
	_ = plainStore.SetConfig(ctx, SystemConfigKeyUserSiteAuthParams, map[string]any{
		"site":   "example_primary",
		"params": map[string]string{"uid": "10003", "passkey": "synthetic-passkey-003"},
	})
	upgradeMgr := NewSiteAuthManager(SiteAuthOptions{
		Registry:  reg,
		Store:     plainStore,
		SecretKey: "synthetic-test-secret-key-32bytes!",
		NowFunc:   getNow,
		Logger:    sysLog,
		Verifier: func(_ context.Context, _ string, _ AuthSiteSpec, _ map[string]string) (AuthDiagCode, string) {
			return DiagOK, "upgraded"
		},
	})
	resUp, err := upgradeMgr.ReverifyIfStale(ctx)
	if err != nil || !resUp.Success || resUp.AuthLevel != 2 {
		t.Fatalf("未解锁状态执行非强制复验应升级至 auth_level=2: res=%+v err=%v", resUp, err)
	}
	infoCnt, _ = countReverifySuccessLogs()
	if infoCnt != 4 {
		t.Fatalf("状态从 auth_level=1 跃迁到 2 应输出 INFO，实际 info=%d", infoCnt)
	}
}

func TestSiteAuthReverifySkipsReEncryptingAlreadyEncryptedParams(t *testing.T) {
	ctx := context.Background()
	reg := newSyntheticAuthRegistry()

	// 场景 A：已通过 Authenticate 加密存储的参数，后续无论强制还是超期后台复验都不应重写 UserSiteAuthParams
	encStore := newCountingConfigStore()
	now := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
	mgr := NewSiteAuthManager(SiteAuthOptions{
		Registry:  reg,
		Store:     encStore,
		SecretKey: "synthetic-test-secret-key-32bytes!",
		NowFunc:   func() time.Time { return now },
		Verifier: func(_ context.Context, _ string, _ AuthSiteSpec, _ map[string]string) (AuthDiagCode, string) {
			return DiagOK, "ok"
		},
	})
	if res := mgr.Authenticate(ctx, UserSiteAuthParams{
		Site:   "example_primary",
		Params: FlexStringMap{"uid": "20001", "passkey": "synthetic-passkey-enc"},
	}); !res.Success {
		t.Fatalf("认证失败: %+v", res)
	}
	if encStore.writeCount(SystemConfigKeyUserSiteAuthParams) != 1 {
		t.Fatalf("Authenticate 应写入 UserSiteAuthParams 1 次，实际 %d", encStore.writeCount(SystemConfigKeyUserSiteAuthParams))
	}
	rawBefore, _, _ := encStore.GetConfig(ctx, SystemConfigKeyUserSiteAuthParams)
	beforeJSON, _ := json.Marshal(rawBefore)

	// 强制复验 + 超期后台复验各 1 次
	now = now.Add(15 * time.Hour)
	if res, err := mgr.Reverify(ctx); err != nil || !res.Success {
		t.Fatalf("强制复验失败: res=%+v err=%v", res, err)
	}
	now = now.Add(15 * time.Hour)
	if res, err := mgr.ReverifyIfStale(ctx); err != nil || !res.Success {
		t.Fatalf("超期后台复验失败: res=%+v err=%v", res, err)
	}
	if encStore.writeCount(SystemConfigKeyUserSiteAuthParams) != 1 {
		t.Fatalf("已加密参数复验成功不应重复写回 UserSiteAuthParams，实际写入次数=%d", encStore.writeCount(SystemConfigKeyUserSiteAuthParams))
	}
	rawAfter, _, _ := encStore.GetConfig(ctx, SystemConfigKeyUserSiteAuthParams)
	afterJSON, _ := json.Marshal(rawAfter)
	if string(beforeJSON) != string(afterJSON) {
		t.Fatalf("已加密参数密文不应被随机 nonce 重写: before=%s after=%s", string(beforeJSON), string(afterJSON))
	}
	if encStore.writeCount(SystemConfigKeySiteAuthReceipt) != 3 {
		t.Fatalf("两次实网复验应更新 SiteAuthReceipt 至总计 3 次，实际 %d", encStore.writeCount(SystemConfigKeySiteAuthReceipt))
	}

	// 场景 B：存量明文参数仅在首次复验时透明升级加密写回 1 次，第二次复验不再重写
	legacyStore := newCountingConfigStore()
	_ = legacyStore.SetConfig(ctx, SystemConfigKeyUserSiteAuthParams, map[string]any{
		"site":   "example_primary",
		"params": map[string]string{"uid": "20002", "passkey": "synthetic-legacy-plain"},
	})
	legacyMgr := NewSiteAuthManager(SiteAuthOptions{
		Registry:  reg,
		Store:     legacyStore,
		SecretKey: "synthetic-test-secret-key-32bytes!",
		NowFunc:   func() time.Time { return now },
		Verifier: func(_ context.Context, _ string, _ AuthSiteSpec, _ map[string]string) (AuthDiagCode, string) {
			return DiagOK, "ok"
		},
	})
	if res, err := legacyMgr.Reverify(ctx); err != nil || !res.Success {
		t.Fatalf("存量明文首次复验失败: res=%+v err=%v", res, err)
	}
	if legacyStore.writeCount(SystemConfigKeyUserSiteAuthParams) != 2 {
		t.Fatalf("存量明文首次复验应执行 1 次透明加密写回（初始1+升级1=2），实际 %d", legacyStore.writeCount(SystemConfigKeyUserSiteAuthParams))
	}
	migratedRaw, _, _ := legacyStore.GetConfig(ctx, SystemConfigKeyUserSiteAuthParams)
	migratedJSON, _ := json.Marshal(migratedRaw)
	if strings.Contains(string(migratedJSON), "synthetic-legacy-plain") || !strings.Contains(string(migratedJSON), encParamPrefix) {
		t.Fatalf("存量明文未升级为加密存储: %s", string(migratedJSON))
	}
	if res, err := legacyMgr.Reverify(ctx); err != nil || !res.Success {
		t.Fatalf("第二次复验失败: res=%+v err=%v", res, err)
	}
	if legacyStore.writeCount(SystemConfigKeyUserSiteAuthParams) != 2 {
		t.Fatalf("加密迁移完成后再次复验不应重写 UserSiteAuthParams，实际 %d", legacyStore.writeCount(SystemConfigKeyUserSiteAuthParams))
	}
}
