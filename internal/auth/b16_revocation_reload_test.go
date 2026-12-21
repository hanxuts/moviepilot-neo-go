package auth

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

// TestB16_RevocationLoadFailureRetriesAndBlocksBlindOverwrite 验证 B-16：
// 1. 首次从 DB 加载吊销表失败（DB 故障或 ctx 取消）时，严禁将 revokedTokensLoaded 锁死为 true；
// 2. 尚未成功加载历史吊销表前，新吊销操作绝不能盲覆盖持久化层抹除历史已登出 JWT；
// 3. DB 恢复后自动重试加载并合并内存新增吊销条目同步写回，重启前后的已登出 JWT 均不复活。
func TestB16_RevocationLoadFailureRetriesAndBlocksBlindOverwrite(t *testing.T) {
	ctx := context.Background()
	svc1, database, cfg, adminUser := newRevocationTestFixture(t)

	pwdVer := ComputePasswordFingerprint(cfg.SecretKey, adminUser.HashedPassword)
	tokOld, err := svc1.CreateToken(adminUser.ID, adminUser.Name, true, 2, PurposeAuthentication, pwdVer, 30*time.Minute)
	if err != nil {
		t.Fatalf("CreateToken(tokOld) 失败: %v", err)
	}
	tokNew, err := svc1.CreateToken(adminUser.ID, adminUser.Name, true, 2, PurposeAuthentication, pwdVer, 30*time.Minute)
	if err != nil {
		t.Fatalf("CreateToken(tokNew) 失败: %v", err)
	}
	payOld, err := svc1.DecodeToken(tokOld, PurposeAuthentication)
	if err != nil {
		t.Fatalf("DecodeToken(tokOld) 失败: %v", err)
	}
	payNew, err := svc1.DecodeToken(tokNew, PurposeAuthentication)
	if err != nil {
		t.Fatalf("DecodeToken(tokNew) 失败: %v", err)
	}

	// 重启前已登出 tokOld 并落库
	if revoked, err := svc1.RevokeToken(ctx, tokOld, PurposeAuthentication); err != nil || !revoked {
		t.Fatalf("svc1.RevokeToken(tokOld) 应成功: revoked=%v err=%v", revoked, err)
	}

	// 场景 A：重启后首次检查携带已取消 ctx -> 加载失败，不得置 loaded=true
	svcRestart := NewService(cfg, database, nil, nil, nil)
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if revoked, err := svcRestart.IsTokenRevoked(canceledCtx, tokOld, payOld); err == nil || revoked {
		t.Fatalf("已取消 ctx 首载失败时应返回错误且内存中尚无历史记录: revoked=%v err=%v", revoked, err)
	}
	svcRestart.tokenRevokeMu.RLock()
	loadedAfterCancel := svcRestart.revokedTokensLoaded
	svcRestart.tokenRevokeMu.RUnlock()
	if loadedAfterCancel {
		t.Fatalf("ctx 取消导致加载失败时严禁将 revokedTokensLoaded 置为 true")
	}

	// 场景 B：DB 真实读错误（指向一个已关闭的独立 DB 句柄模拟瞬时 DB 故障）
	brokenDB, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "broken.db"),
	})
	if err != nil {
		t.Fatalf("打开临时故障 DB 失败: %v", err)
	}
	_ = brokenDB.Close()

	svcRestart.db = brokenDB
	if revoked, err := svcRestart.IsTokenRevoked(ctx, tokOld, payOld); err == nil || revoked {
		t.Fatalf("DB 故障首载失败时应返回错误且不误报 loaded: revoked=%v err=%v", revoked, err)
	}
	svcRestart.tokenRevokeMu.RLock()
	loadedAfterDBErr := svcRestart.revokedTokensLoaded
	svcRestart.tokenRevokeMu.RUnlock()
	if loadedAfterDBErr {
		t.Fatalf("DB 查询失败时严禁将 revokedTokensLoaded 置为 true")
	}

	// 场景 C：在尚未成功加载历史吊销表期间，新登出 tokNew：
	// 1) 内存中立即拦截 tokNew；
	// 2) 即使直接触发持久化写回，也因 !revokedTokensLoaded 拒绝盲覆盖 DB，DB 中历史 tokOld 必须完好保留。
	if revoked, err := svcRestart.RevokeToken(ctx, tokNew, PurposeAuthentication); err == nil || !revoked {
		t.Fatalf("首载失败期间 RevokeToken(tokNew) 应在内存中生效并向上返回错误: revoked=%v err=%v", revoked, err)
	}
	if revoked, err := svcRestart.IsTokenRevoked(canceledCtx, tokNew, payNew); err == nil || !revoked {
		t.Fatalf("内存中新增的 tokNew 应立即处于吊销态并返回加载错误: revoked=%v err=%v", revoked, err)
	}
	// 切换回正常 DB，但先直接测试未加载态下 persistRevokedTokensSnapshot 严禁盲写覆盖
	svcRestart.db = database
	_ = svcRestart.persistRevokedTokensSnapshot(ctx)

	rawBeforeReload, found, gerr := database.GetConfig(ctx, RevokedTokensConfigKey)
	if gerr != nil || !found {
		t.Fatalf("查询 DB 历史吊销表失败: found=%v err=%v", found, gerr)
	}
	mBefore, ok := rawBeforeReload.(map[string]any)
	if !ok {
		t.Fatalf("DB 吊销表格式异常: %T", rawBeforeReload)
	}
	oldKey := tokenRevocationKey(tokOld, payOld)
	if _, exists := mBefore[oldKey]; !exists {
		t.Fatalf("未加载成功前盲写覆盖抹除了重启前历史吊销记录 tokOld: %+v", mBefore)
	}

	// 场景 D：DB 恢复且传入正常 ctx -> 自动重试加载历史 tokOld，与内存 tokNew 合并并同步落盘
	if revoked, err := svcRestart.IsTokenRevoked(ctx, tokOld, payOld); err != nil || !revoked {
		t.Fatalf("DB 恢复后应重试加载历史吊销表，重启前已登出 tokOld 绝不能复活: revoked=%v err=%v", revoked, err)
	}
	if _, _, verr := svcRestart.ValidateToken(ctx, tokOld, PurposeAuthentication, true); !errors.Is(verr, ErrTokenRevoked) {
		t.Fatalf("tokOld 必须返回 ErrTokenRevoked，实际=%v", verr)
	}
	if _, _, verr := svcRestart.ValidateToken(ctx, tokNew, PurposeAuthentication, true); !errors.Is(verr, ErrTokenRevoked) {
		t.Fatalf("故障期间新吊销的 tokNew 合并后也必须返回 ErrTokenRevoked，实际=%v", verr)
	}

	// 再次模拟重启：验证合并后的完整吊销表（tokOld + tokNew）均已持久化在 DB 中
	svcThird := NewService(cfg, database, nil, nil, nil)
	oldRevoked, oldErr := svcThird.IsTokenRevoked(ctx, tokOld, payOld)
	newRevoked, newErr := svcThird.IsTokenRevoked(ctx, tokNew, payNew)
	if oldErr != nil || newErr != nil || !oldRevoked || !newRevoked {
		t.Fatalf("再次重启后 tokOld 与 tokNew 均应保持持久化吊销态: old=%v/%v new=%v/%v", oldRevoked, oldErr, newRevoked, newErr)
	}
}
