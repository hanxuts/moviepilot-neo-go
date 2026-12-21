package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"
)

const (
	// RevokedTokensConfigKey 在 systemconfig 中轻量持久化尚未过期的已登出 JWT 吊销表（禁止通过系统设置 API 读写）。
	RevokedTokensConfigKey = "__revoked_jwt_tokens__"

	revokedTokenPruneInterval = 5 * time.Minute
)

func (s *Service) nowUTC() time.Time {
	if s != nil && s.nowFn != nil {
		return s.nowFn().UTC()
	}
	return time.Now().UTC()
}

// tokenRevocationKey 为 JWT 生成稳定吊销键：
// 1. 新签发令牌优先使用标准 jti（精准吊销单会话）；
// 2. 存量无 jti 旧令牌按原始 token 的 SHA-256 哈希指纹吊销直至其 exp 过期。
func tokenRevocationKey(tokenStr string, payload *TokenPayload) string {
	if payload != nil {
		if jti := strings.TrimSpace(payload.JTI); jti != "" {
			return "jti:" + jti
		}
	}
	trimmed := strings.TrimSpace(tokenStr)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ensureRevokedTokensLoaded 首次加载持久化吊销表；读取或解析失败时返回错误且不标记已加载，
// 保证后续校验/吊销不会在未知持久化状态下放行令牌，并允许下一次调用重试恢复。
func (s *Service) ensureRevokedTokensLoaded(ctx context.Context) error {
	if s == nil {
		return nil
	}
	s.tokenRevokeMu.RLock()
	loaded := s.revokedTokensLoaded
	s.tokenRevokeMu.RUnlock()
	if loaded {
		return nil
	}

	var diskEntries map[string]int64
	if s.db != nil {
		if ctx != nil && ctx.Err() != nil {
			return fmt.Errorf("读取吊销令牌列表失败: %w", ctx.Err())
		}
		raw, found, err := s.db.GetConfig(ctx, RevokedTokensConfigKey)
		if err != nil {
			return fmt.Errorf("读取吊销令牌列表失败: %w", err)
		}
		if found && raw != nil {
			nowUnix := s.nowUTC().Unix()
			switch m := raw.(type) {
			case map[string]any:
				diskEntries = make(map[string]int64, len(m))
				for k, v := range m {
					key := strings.TrimSpace(k)
					if key == "" {
						return fmt.Errorf("吊销令牌配置包含空键")
					}
					exp, ok := toInt64(v)
					if !ok {
						return fmt.Errorf("吊销令牌配置 %q 过期时间无效", key)
					}
					if exp > nowUnix {
						diskEntries[key] = exp
					}
				}
			case map[string]int64:
				diskEntries = make(map[string]int64, len(m))
				for k, exp := range m {
					key := strings.TrimSpace(k)
					if key == "" {
						return fmt.Errorf("吊销令牌配置包含空键")
					}
					if exp > nowUnix {
						diskEntries[key] = exp
					}
				}
			default:
				return fmt.Errorf("吊销令牌配置格式无效: %T", raw)
			}
		}
	}

	nowUnix := s.nowUTC().Unix()
	needSyncPending := false
	s.tokenRevokeMu.Lock()
	if !s.revokedTokensLoaded {
		if s.revokedTokens == nil {
			s.revokedTokens = make(map[string]int64, len(diskEntries))
		}
		// 若首次加载失败期间内存中已有新吊销项，合并后需同步持久化以防新登出项未落盘
		for k, exp := range s.revokedTokens {
			if exp <= nowUnix {
				continue
			}
			if diskExp, exists := diskEntries[k]; !exists || exp > diskExp {
				needSyncPending = true
				break
			}
		}
		for k, exp := range diskEntries {
			if exp <= nowUnix {
				continue
			}
			if cur, exists := s.revokedTokens[k]; !exists || exp > cur {
				s.revokedTokens[k] = exp
			}
		}
		s.pruneRevokedTokensLocked(nowUnix)
		s.revokedTokensLoaded = true
	}
	s.tokenRevokeMu.Unlock()

	if needSyncPending && s.db != nil {
		if err := s.persistRevokedTokensSnapshot(ctx); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) pruneRevokedTokensLocked(nowUnix int64) int {
	removed := 0
	for k, exp := range s.revokedTokens {
		if exp <= nowUnix {
			delete(s.revokedTokens, k)
			removed++
		}
	}
	s.revokedTokensPruned = nowUnix
	return removed
}

// persistRevokedTokensSnapshot 始终以当前完整内存表生成快照并串行化落盘。
// 锁顺序固定为 tokenRevokePersistMu -> tokenRevokeMu，禁止反向持锁；快照在持锁内读取，
// 确保并发写入不会把过期/旧快照覆盖回新状态。持久化失败时保留内存吊销结果并向调用方返回错误。
func (s *Service) persistRevokedTokensSnapshot(ctx context.Context) error {
	if s == nil || s.db == nil {
		return nil
	}
	s.tokenRevokePersistMu.Lock()
	defer s.tokenRevokePersistMu.Unlock()

	nowUnix := s.nowUTC().Unix()
	s.tokenRevokeMu.RLock()
	loaded := s.revokedTokensLoaded
	if !loaded {
		s.tokenRevokeMu.RUnlock()
		// 历史吊销表尚未成功加载，严禁盲覆盖 DB，防止抹除重启前已登出 JWT 记录
		return fmt.Errorf("吊销令牌列表尚未加载，拒绝覆盖持久化数据")
	}
	snap := make(map[string]int64, len(s.revokedTokens))
	for k, exp := range s.revokedTokens {
		if exp > nowUnix {
			snap[k] = exp
		}
	}
	s.tokenRevokeMu.RUnlock()

	if len(snap) == 0 {
		if err := s.db.DeleteConfig(ctx, RevokedTokensConfigKey); err != nil {
			return fmt.Errorf("删除过期吊销令牌列表失败: %w", err)
		}
		return nil
	}
	if err := s.db.SetConfig(ctx, RevokedTokensConfigKey, snap); err != nil {
		return fmt.Errorf("保存吊销令牌列表失败: %w", err)
	}
	return nil
}

// RevokeToken 校验并吊销单个合法未过期的 JWT（支持新令牌 jti 与存量无 jti 旧令牌哈希指纹），
// 自动清理已过期条目并轻量持久化到 systemconfig，确保服务重启后已登出令牌不复活。
// 返回值 revoked 表示令牌已写入内存吊销表；即使持久化失败也会保留内存吊销并同时返回 error。
func (s *Service) RevokeToken(ctx context.Context, tokenStr string, purpose string) (bool, error) {
	if s == nil {
		return false, nil
	}
	payload, err := s.DecodeToken(tokenStr, purpose)
	if err != nil || payload == nil {
		return false, nil
	}
	key := tokenRevocationKey(tokenStr, payload)
	if key == "" {
		return false, nil
	}
	nowUnix := s.nowUTC().Unix()
	exp := payload.ExpiresAt
	if exp <= 0 {
		ttl := time.Hour
		if s.cfg != nil && s.cfg.AccessTokenExpireMinutes > 0 {
			ttl = time.Duration(s.cfg.AccessTokenExpireMinutes) * time.Minute
		}
		exp = nowUnix + int64(ttl.Seconds())
	}
	if exp <= nowUnix {
		return false, nil
	}

	loadErr := s.ensureRevokedTokensLoaded(ctx)

	s.tokenRevokeMu.Lock()
	if s.revokedTokens == nil {
		s.revokedTokens = make(map[string]int64)
	}
	s.pruneRevokedTokensLocked(nowUnix)
	s.revokedTokens[key] = exp
	s.tokenRevokeMu.Unlock()

	if loadErr != nil {
		return true, loadErr
	}
	if err := s.persistRevokedTokensSnapshot(ctx); err != nil {
		return true, err
	}
	return true, nil
}

// IsTokenRevoked 检查令牌是否命中登出吊销表，并在命中过期项或超过清理周期时自动回收过期条目。
// 初始加载或持久化失败时返回错误，调用方不得将令牌视为有效。
func (s *Service) IsTokenRevoked(ctx context.Context, tokenStr string, payload *TokenPayload) (bool, error) {
	if s == nil {
		return false, nil
	}
	loadErr := s.ensureRevokedTokensLoaded(ctx)

	key := tokenRevocationKey(tokenStr, payload)
	if key == "" {
		return false, loadErr
	}
	nowUnix := s.nowUTC().Unix()
	if loadErr != nil {
		s.tokenRevokeMu.RLock()
		exp, exists := s.revokedTokens[key]
		s.tokenRevokeMu.RUnlock()
		return exists && exp > nowUnix, loadErr
	}

	s.tokenRevokeMu.RLock()
	exp, exists := s.revokedTokens[key]
	needPrune := len(s.revokedTokens) > 0 && nowUnix-s.revokedTokensPruned >= int64(revokedTokenPruneInterval.Seconds())
	s.tokenRevokeMu.RUnlock()

	if (exists && exp <= nowUnix) || needPrune {
		s.tokenRevokeMu.Lock()
		removed := s.pruneRevokedTokensLocked(nowUnix)
		s.tokenRevokeMu.Unlock()
		if removed > 0 {
			if err := s.persistRevokedTokensSnapshot(ctx); err != nil {
				return false, err
			}
		}
	}

	return exists && exp > nowUnix, nil
}

// PruneRevokedTokens 显式触发清理所有已过期的令牌吊销条目并同步持久化。
func (s *Service) PruneRevokedTokens(ctx context.Context) (int, error) {
	if s == nil {
		return 0, nil
	}
	if err := s.ensureRevokedTokensLoaded(ctx); err != nil {
		return 0, err
	}
	nowUnix := s.nowUTC().Unix()

	s.tokenRevokeMu.Lock()
	removed := s.pruneRevokedTokensLocked(nowUnix)
	s.tokenRevokeMu.Unlock()

	if removed > 0 {
		if err := s.persistRevokedTokensSnapshot(ctx); err != nil {
			return removed, err
		}
	}
	return removed, nil
}

// RevokedTokenCount 返回当前内存中保留的吊销条目数量（用于可观测性与回归测试断言）。
func (s *Service) RevokedTokenCount() int {
	if s == nil {
		return 0
	}
	s.tokenRevokeMu.RLock()
	defer s.tokenRevokeMu.RUnlock()
	return len(s.revokedTokens)
}
