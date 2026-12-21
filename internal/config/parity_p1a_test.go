package config

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

type syncMemConfigStore struct {
	mu   sync.RWMutex
	data map[string]any
}

func newSyncMemConfigStore() *syncMemConfigStore {
	return &syncMemConfigStore{data: make(map[string]any)}
}

func (s *syncMemConfigStore) GetConfig(_ context.Context, key string) (any, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.data[key]
	return v, ok, nil
}

func (s *syncMemConfigStore) SetConfig(_ context.Context, key string, value any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = value
	return nil
}

func (s *syncMemConfigStore) ListConfigs(_ context.Context) (map[string]any, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := make(map[string]any, len(s.data))
	for k, v := range s.data {
		cp[k] = v
	}
	return cp, nil
}

func TestParityP1A_APITokenClearDoesNotResurrectOnRestart(t *testing.T) {
	ctx := context.Background()
	store := newSyncMemConfigStore()

	// 1. 初始未落盘 DB 覆盖时，RestoreAPIToken 保留 env/app.env 吸收的令牌
	boot1 := &BootstrapConfig{APIToken: "env_initial_tok_001"}
	mgr1 := NewManager(boot1, store)
	mgr1.RestoreAPIToken(ctx)
	if got := boot1.GetAPIToken(); got != "env_initial_tok_001" {
		t.Fatalf("DB 无覆盖记录时应保留初始 env 令牌，实际=%q", got)
	}

	// 2. 通过 UpdateEnv 清空 API_TOKEN（""）立即生效
	if _, blocked, _, err := mgr1.UpdateEnv(ctx, map[string]any{"API_TOKEN": ""}); err != nil || len(blocked) > 0 {
		t.Fatalf("清空 API_TOKEN 失败: blocked=%v err=%v", blocked, err)
	}
	if got := boot1.GetAPIToken(); got != "" {
		t.Fatalf("清空 API_TOKEN 后运行期必须立即为空，实际=%q", got)
	}

	// 3. 模拟服务重启：新 BootstrapConfig 再次从旧 env/app.env 读到旧令牌，RestoreAPIToken 后严禁复活
	boot2 := &BootstrapConfig{APIToken: "env_initial_tok_001"}
	mgr2 := NewManager(boot2, store)
	mgr2.RestoreAPIToken(ctx)
	if got := boot2.GetAPIToken(); got != "" {
		t.Fatalf("清空 API_TOKEN 重启后旧 env 令牌复活: got=%q want=\"\"", got)
	}
	projRaw, err := mgr2.EnvProjection(ctx, false)
	if err != nil {
		t.Fatalf("EnvProjection 失败: %v", err)
	}
	if projRaw["API_TOKEN"] != "" {
		t.Fatalf("重启后 EnvProjection 不应回显旧令牌: got=%v", projRaw["API_TOKEN"])
	}
	if rtVal, ok := mgr2.GetRuntimeEnv(ctx, "API_TOKEN"); !ok || rtVal != "" {
		t.Fatalf("重启后 GetRuntimeEnv(API_TOKEN) 应返回空串: ok=%v val=%v", ok, rtVal)
	}

	// 4. 验证历史上写过裸键 API_TOKEN 时的双键同步与 nil 清空语义
	storeLegacy := newSyncMemConfigStore()
	_ = storeLegacy.SetConfig(ctx, "API_TOKEN", "legacy_bare_tok_001")
	boot3 := &BootstrapConfig{APIToken: "env_initial_tok_002"}
	mgr3 := NewManager(boot3, storeLegacy)
	if _, _, _, err := mgr3.UpdateEnv(ctx, map[string]any{"API_TOKEN": nil}); err != nil {
		t.Fatalf("nil 清空 API_TOKEN 失败: %v", err)
	}
	if bare, ok, _ := storeLegacy.GetConfig(ctx, "API_TOKEN"); !ok || bare != "" {
		t.Fatalf("UpdateEnv 更新 API_TOKEN 后应同步覆写历史裸键消除双键阴影: ok=%v val=%v", ok, bare)
	}
	boot4 := &BootstrapConfig{APIToken: "env_initial_tok_002"}
	NewManager(boot4, storeLegacy).RestoreAPIToken(ctx)
	if got := boot4.GetAPIToken(); got != "" {
		t.Fatalf("nil 清空后重启不得复活旧 env 令牌: got=%q", got)
	}
}

func TestParityP1A_APITokenConcurrentReadWriteWithRestoreNoRace(t *testing.T) {
	ctx := context.Background()
	store := newSyncMemConfigStore()
	boot := &BootstrapConfig{APIToken: "seed_tok"}
	mgr := NewManager(boot, store)

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				if j%3 == 0 {
					_, _, _, _ = mgr.UpdateEnv(ctx, map[string]any{"API_TOKEN": ""})
				} else {
					_, _, _, _ = mgr.UpdateEnv(ctx, map[string]any{"API_TOKEN": fmt.Sprintf("rot_%d_%d", id, j)})
				}
			}
		}(i)
	}
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 80; j++ {
				_ = boot.GetAPIToken()
				mgr.RestoreAPIToken(ctx)
			}
		}()
	}
	wg.Wait()
}
