package auth

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/golang-jwt/jwt/v5"
)

func newRevocationTestFixture(t *testing.T) (*Service, *db.DB, *config.BootstrapConfig, *db.User) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmpDir, "revocation.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试 SQLite 失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfg := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		ConfigDir:                        tmpDir,
		SecretKey:                        "unit_test_secret_key_revocation_123456",
		ResourceSecretKey:                "unit_test_resource_secret_key_123456",
		APIToken:                         "unit_test_api_token_123456",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	svc := NewService(cfg, database, nil, nil, nil)
	if err := svc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("初始化默认管理员失败: %v", err)
	}
	adminUser, err := database.GetUserByName(ctx, "admin")
	if err != nil || adminUser == nil {
		t.Fatalf("查询管理员失败: user=%v err=%v", adminUser, err)
	}
	return svc, database, cfg, adminUser
}

func TestBugP1_03_JWTRevocationLegacyCompatibilityRestartAndExpiryPrune(t *testing.T) {
	ctx := context.Background()
	svc, database, cfg, adminUser := newRevocationTestFixture(t)

	var clockMu sync.RWMutex
	now := time.Now().UTC().Truncate(time.Second)
	svc.nowFn = func() time.Time {
		clockMu.RLock()
		defer clockMu.RUnlock()
		return now
	}
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	pwdVer := ComputePasswordFingerprint(cfg.SecretKey, adminUser.HashedPassword)

	// 1. 两次签发均带唯一 jti 且互不相同
	tokA, err := svc.CreateToken(adminUser.ID, adminUser.Name, true, 2, PurposeAuthentication, pwdVer, 10*time.Minute)
	if err != nil {
		t.Fatalf("CreateToken A 失败: %v", err)
	}
	tokB, err := svc.CreateToken(adminUser.ID, adminUser.Name, true, 2, PurposeAuthentication, pwdVer, 30*time.Minute)
	if err != nil {
		t.Fatalf("CreateToken B 失败: %v", err)
	}
	payA, err := svc.DecodeToken(tokA, PurposeAuthentication)
	if err != nil || payA.JTI == "" {
		t.Fatalf("新签发 JWT 必须包含非空 jti: payload=%+v err=%v", payA, err)
	}
	payB, err := svc.DecodeToken(tokB, PurposeAuthentication)
	if err != nil || payB.JTI == "" || payB.JTI == payA.JTI {
		t.Fatalf("两次签发 JWT 的 jti 必须唯一: a=%q b=%q err=%v", payA.JTI, payB.JTI, err)
	}

	// 2. 吊销 tokA 仅拦截 tokA，不影响同用户的另一会话 tokB
	if revoked, err := svc.RevokeToken(ctx, tokA, PurposeAuthentication); err != nil || !revoked {
		t.Fatalf("RevokeToken(tokA) 应返回 true 且无错误: revoked=%v err=%v", revoked, err)
	}
	if _, _, err := svc.ValidateToken(ctx, tokA, PurposeAuthentication, true); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("已吊销 tokA 应返回 ErrTokenRevoked，实际=%v", err)
	}
	if _, _, err := svc.ValidateToken(ctx, tokB, PurposeAuthentication, true); err != nil {
		t.Fatalf("同用户另一活跃会话 tokB 不应被误杀: %v", err)
	}

	// 3. 伪造/非法令牌不得污染吊销表
	beforeCnt := svc.RevokedTokenCount()
	if revoked, err := svc.RevokeToken(ctx, "not.a.valid.jwt", PurposeAuthentication); revoked || err != nil {
		t.Fatalf("非法 JWT 不应被写入吊销表: revoked=%v err=%v", revoked, err)
	}
	if svc.RevokedTokenCount() != beforeCnt {
		t.Fatalf("非法 JWT 污染了吊销表计数: before=%d after=%d", beforeCnt, svc.RevokedTokenCount())
	}

	// 4. 兼容无 jti 的存量旧 JWT：按 SHA-256 指纹吊销直至其 exp
	legacyClaims := jwtClaims{
		Username:  adminUser.Name,
		SuperUser: true,
		Level:     2,
		Purpose:   PurposeAuthentication,
		PwdVer:    pwdVer,
		RegisteredClaims: jwt.RegisteredClaims{
			Subject:   strconv.FormatInt(adminUser.ID, 10),
			IssuedAt:  jwt.NewNumericDate(now),
			ExpiresAt: jwt.NewNumericDate(now.Add(15 * time.Minute)),
		},
	}
	legacyTok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, legacyClaims).SignedString([]byte(cfg.SecretKey))
	if err != nil {
		t.Fatalf("签发无 jti 旧 JWT 失败: %v", err)
	}
	legacyPay, err := svc.DecodeToken(legacyTok, PurposeAuthentication)
	if err != nil || legacyPay.JTI != "" {
		t.Fatalf("旧 JWT 应成功解码且 jti 为空: payload=%+v err=%v", legacyPay, err)
	}
	if revoked, err := svc.RevokeToken(ctx, legacyTok, PurposeAuthentication); err != nil || !revoked {
		t.Fatalf("吊销无 jti 旧 JWT 失败: revoked=%v err=%v", revoked, err)
	}
	if _, _, err := svc.ValidateToken(ctx, legacyTok, PurposeAuthentication, true); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("已吊销无 jti 旧 JWT 应返回 ErrTokenRevoked，实际=%v", err)
	}

	// 5. 模拟服务重启（新建 Service 共享同一 DB）：已吊销的 tokA 与 legacyTok 仍不可复活，tokB 仍有效
	restartedSvc := NewService(cfg, database, nil, nil, nil)
	restartedSvc.nowFn = svc.nowFn
	if _, _, err := restartedSvc.ValidateToken(ctx, tokA, PurposeAuthentication, true); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("重启后已吊销 tokA 不得复活，实际=%v", err)
	}
	if _, _, err := restartedSvc.ValidateToken(ctx, legacyTok, PurposeAuthentication, true); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("重启后已吊销无 jti 旧 JWT 不得复活，实际=%v", err)
	}
	if _, _, err := restartedSvc.ValidateToken(ctx, tokB, PurposeAuthentication, true); err != nil {
		t.Fatalf("重启后未登出 tokB 应继续有效: %v", err)
	}

	// 6. 推进时钟越过 tokA 与 legacyTok 的 exp，验证过期条目自动回收且不无限增长
	advanceClock(20 * time.Minute)
	if got, err := restartedSvc.PruneRevokedTokens(ctx); err != nil || got != 2 {
		t.Fatalf("应回收 2 条已过期吊销记录，实际=%d err=%v", got, err)
	}
	if restartedSvc.RevokedTokenCount() != 0 {
		t.Fatalf("过期回收后内存吊销表应为空，实际=%d", restartedSvc.RevokedTokenCount())
	}
	if _, exists, err := database.GetConfig(ctx, RevokedTokensConfigKey); err != nil || exists {
		t.Fatalf("全部吊销条目过期清理后持久化键应被移除，实际 exists=%v err=%v", exists, err)
	}

	// 7. 验证改密 pwd_ver 机制不受破坏：改密后未显式登出的 tokB 仍立即失效
	newHash, err := HashPassword("UpdatedAdmin@2026!")
	if err != nil {
		t.Fatal(err)
	}
	if err := database.UpdateUserProfile(ctx, adminUser.ID, nil, &newHash, nil, nil); err != nil {
		t.Fatal(err)
	}
	restartedSvc.RevokeUserTokens(ctx, adminUser.ID, adminUser.Name)
	if _, _, err := restartedSvc.ValidateToken(ctx, tokB, PurposeAuthentication, true); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("改密后旧会话 tokB 必须因 pwd_ver 变更被吊销，实际=%v", err)
	}
}

func TestBugP1_03_ConcurrentRevokeAndValidateRace(t *testing.T) {
	ctx := context.Background()
	svc, _, cfg, adminUser := newRevocationTestFixture(t)
	pwdVer := ComputePasswordFingerprint(cfg.SecretKey, adminUser.HashedPassword)

	const workers = 16
	tokens := make([]string, workers)
	for i := 0; i < workers; i++ {
		tok, err := svc.CreateToken(adminUser.ID, adminUser.Name, true, 2, PurposeAuthentication, pwdVer, time.Hour)
		if err != nil {
			t.Fatalf("CreateToken[%d] 失败: %v", i, err)
		}
		tokens[i] = tok
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, _ = svc.RevokeToken(ctx, tokens[idx], PurposeAuthentication)
			_, _, _ = svc.ValidateToken(ctx, tokens[idx], PurposeAuthentication, true)
			_, _ = svc.PruneRevokedTokens(ctx)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, tok := range tokens {
		if _, _, err := svc.ValidateToken(ctx, tok, PurposeAuthentication, true); !errors.Is(err, ErrTokenRevoked) {
			t.Fatalf("并发吊销后 tokens[%d] 应返回 ErrTokenRevoked，实际=%v", i, err)
		}
	}
	if svc.RevokedTokenCount() != workers {
		t.Fatalf("并发吊销计数异常: got=%d want=%d", svc.RevokedTokenCount(), workers)
	}
}

func TestBugP1_03_RevocationLoadFailureDoesNotAcceptAndRecovers(t *testing.T) {
	ctx := context.Background()
	svc, database, cfg, adminUser := newRevocationTestFixture(t)
	pwdVer := ComputePasswordFingerprint(cfg.SecretKey, adminUser.HashedPassword)

	tok, err := svc.CreateToken(adminUser.ID, adminUser.Name, true, 2, PurposeAuthentication, pwdVer, time.Hour)
	if err != nil {
		t.Fatalf("CreateToken 失败: %v", err)
	}
	if revoked, err := svc.RevokeToken(ctx, tok, PurposeAuthentication); err != nil || !revoked {
		t.Fatalf("吊销令牌失败: revoked=%v err=%v", revoked, err)
	}

	// SetConfig 已使配置缓存失效；新服务首次加载持久化吊销表时注入读取失败。
	restarted := NewService(cfg, database, nil, nil, nil)
	failedCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := restarted.ValidateToken(failedCtx, tok, PurposeAuthentication, true); err == nil {
		t.Fatal("持久化吊销表加载失败时不得接受令牌")
	} else if !errors.Is(err, context.Canceled) {
		t.Fatalf("加载失败应透传底层错误，实际=%v", err)
	}
	restarted.tokenRevokeMu.RLock()
	loaded := restarted.revokedTokensLoaded
	restarted.tokenRevokeMu.RUnlock()
	if loaded {
		t.Fatal("加载失败后不得标记 revokedTokensLoaded=true")
	}

	// 恢复可读后重新加载，已登出令牌仍必须被拒绝。
	if _, _, err := restarted.ValidateToken(ctx, tok, PurposeAuthentication, true); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("加载恢复后已吊销令牌应返回 ErrTokenRevoked，实际=%v", err)
	}
	restarted.tokenRevokeMu.RLock()
	loaded = restarted.revokedTokensLoaded
	restarted.tokenRevokeMu.RUnlock()
	if !loaded {
		t.Fatal("成功加载后应标记 revokedTokensLoaded=true")
	}
}

func TestBugP1_03_RevocationPersistenceFailurePreservesMemoryAndPropagates(t *testing.T) {
	ctx := context.Background()
	svc, database, cfg, adminUser := newRevocationTestFixture(t)
	pwdVer := ComputePasswordFingerprint(cfg.SecretKey, adminUser.HashedPassword)

	var clockMu sync.RWMutex
	now := time.Now().UTC().Truncate(time.Second)
	svc.nowFn = func() time.Time {
		clockMu.RLock()
		defer clockMu.RUnlock()
		return now
	}

	if removed, err := svc.PruneRevokedTokens(ctx); err != nil || removed != 0 {
		t.Fatalf("预加载吊销表失败: removed=%d err=%v", removed, err)
	}

	failedCtx, cancel := context.WithCancel(ctx)
	cancel()

	tokA, err := svc.CreateToken(adminUser.ID, adminUser.Name, true, 2, PurposeAuthentication, pwdVer, time.Hour)
	if err != nil {
		t.Fatalf("CreateToken A 失败: %v", err)
	}
	revoked, err := svc.RevokeToken(failedCtx, tokA, PurposeAuthentication)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("SetConfig 失败应向上透传，实际=%v", err)
	}
	if !revoked {
		t.Fatal("持久化失败仍应在内存中完成吊销")
	}
	if _, _, err := svc.ValidateToken(ctx, tokA, PurposeAuthentication, true); !errors.Is(err, ErrTokenRevoked) {
		t.Fatalf("持久化失败后内存吊销状态应保留，实际=%v", err)
	}

	// 后续成功持久化应写入完整内存快照（包含之前持久化失败的条目）。
	tokB, err := svc.CreateToken(adminUser.ID, adminUser.Name, true, 2, PurposeAuthentication, pwdVer, time.Hour)
	if err != nil {
		t.Fatalf("CreateToken B 失败: %v", err)
	}
	if revoked, err := svc.RevokeToken(ctx, tokB, PurposeAuthentication); err != nil || !revoked {
		t.Fatalf("恢复持久化失败: revoked=%v err=%v", revoked, err)
	}
	raw, found, err := database.GetConfig(ctx, RevokedTokensConfigKey)
	if err != nil || !found {
		t.Fatalf("持久化恢复后应写入吊销配置: found=%v err=%v", found, err)
	}
	stored, ok := raw.(map[string]any)
	if !ok || len(stored) != 2 {
		t.Fatalf("持久化快照应包含全部 2 条内存吊销记录: raw=%#v", raw)
	}
	restarted := NewService(cfg, database, nil, nil, nil)
	restarted.nowFn = svc.nowFn
	for _, tok := range []string{tokA, tokB} {
		if _, _, err := restarted.ValidateToken(ctx, tok, PurposeAuthentication, true); !errors.Is(err, ErrTokenRevoked) {
			t.Fatalf("重启后已吊销令牌不应复活: err=%v", err)
		}
	}

	// 推进时钟使全部条目过期，DeleteConfig 失败必须返回错误且内存过期项已被清理。
	clockMu.Lock()
	now = now.Add(2 * time.Hour)
	clockMu.Unlock()
	removed, err := svc.PruneRevokedTokens(failedCtx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("DeleteConfig 失败应向上透传，实际=%v", err)
	}
	if removed != 2 {
		t.Fatalf("应回收 2 条已过期记录，实际=%d", removed)
	}
	if svc.RevokedTokenCount() != 0 {
		t.Fatalf("过期回收后内存吊销表应为空，实际=%d", svc.RevokedTokenCount())
	}
}

func TestBugP1_03_RevocationStandaloneRetainsOver4096UnexpiredEntries(t *testing.T) {
	ctx := context.Background()
	cfg := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		SecretKey:                        "standalone_revocation_secret_key_123456",
		ResourceSecretKey:                "standalone_revocation_resource_key_123456",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	svc := NewService(cfg, nil, nil, nil, nil)

	var clockMu sync.RWMutex
	now := time.Now().UTC().Truncate(time.Second)
	svc.nowFn = func() time.Time {
		clockMu.RLock()
		defer clockMu.RUnlock()
		return now
	}

	const total = 4105
	tokens := make([]string, total)
	for i := range total {
		tok, err := svc.CreateToken(1, "admin", true, 2, PurposeAuthentication, "", time.Hour)
		if err != nil {
			t.Fatalf("CreateToken[%d] 失败: %v", i, err)
		}
		revoked, err := svc.RevokeToken(ctx, tok, PurposeAuthentication)
		if err != nil || !revoked {
			t.Fatalf("RevokeToken[%d] 失败: revoked=%v err=%v", i, revoked, err)
		}
		tokens[i] = tok
	}
	if svc.RevokedTokenCount() != total {
		t.Fatalf("超过 4096 条未过期吊销记录不得被淘汰: got=%d want=%d", svc.RevokedTokenCount(), total)
	}
	for _, idx := range []int{0, total / 2, total - 1} {
		payload, err := svc.DecodeToken(tokens[idx], PurposeAuthentication)
		if err != nil {
			t.Fatalf("DecodeToken[%d] 失败: %v", idx, err)
		}
		revoked, err := svc.IsTokenRevoked(ctx, tokens[idx], payload)
		if err != nil || !revoked {
			t.Fatalf("未过期吊销条目[%d] 不应被淘汰: revoked=%v err=%v", idx, revoked, err)
		}
	}

	clockMu.Lock()
	now = now.Add(2 * time.Hour)
	clockMu.Unlock()
	removed, err := svc.PruneRevokedTokens(ctx)
	if err != nil || removed != total {
		t.Fatalf("过期后应回收全部 %d 条记录: removed=%d err=%v", total, removed, err)
	}
	if svc.RevokedTokenCount() != 0 {
		t.Fatalf("过期回收后内存吊销表应为空，实际=%d", svc.RevokedTokenCount())
	}
}
