package config_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
)

func TestLoadBootstrap_PersistsSecretKeyAndDerivesStableResourceKey(t *testing.T) {
	t.Setenv("SECRET_KEY", "")
	t.Setenv("RESOURCE_SECRET_KEY", "")

	tmpDir := t.TempDir()
	keyPath := filepath.Join(tmpDir, ".secret_key")

	// 1. 首次加载：未配置 env/app.env 时自动生成并持久化到 <ConfigDir>/.secret_key (0600)
	boot1, err := config.LoadBootstrap(tmpDir)
	if err != nil {
		t.Fatalf("首次 LoadBootstrap 失败: %v", err)
	}
	if boot1.SecretKey == "" || boot1.ResourceSecretKey == "" {
		t.Fatalf("首次加载应生成非空 SecretKey 与 ResourceSecretKey")
	}
	if boot1.SecretKeyPersistWarning != "" {
		t.Fatalf("可写目录不应产生持久化告警: %s", boot1.SecretKeyPersistWarning)
	}
	info, err := os.Stat(keyPath)
	if err != nil {
		t.Fatalf("未生成 .secret_key 文件: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf(".secret_key 权限应为 0600，实际=%04o", info.Mode().Perm())
	}
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatalf("读取 .secret_key 失败: %v", err)
	}
	if strings.TrimSpace(string(raw)) != boot1.SecretKey {
		t.Fatalf(".secret_key 内容与 SecretKey 不一致")
	}

	// 2. 二次重启加载：读取同一持久化密钥并派生完全一致的 ResourceSecretKey
	boot2, err := config.LoadBootstrap(tmpDir)
	if err != nil {
		t.Fatalf("二次 LoadBootstrap 失败: %v", err)
	}
	if boot2.SecretKey != boot1.SecretKey {
		t.Fatalf("重启后 SecretKey 漂移: k1=%q k2=%q", boot1.SecretKey, boot2.SecretKey)
	}
	if boot2.ResourceSecretKey != boot1.ResourceSecretKey {
		t.Fatalf("重启后 ResourceSecretKey 漂移: r1=%q r2=%q", boot1.ResourceSecretKey, boot2.ResourceSecretKey)
	}

	// 3. 显式环境变量 SECRET_KEY 优先生效，且不覆盖已有 .secret_key
	const explicitEnvSecret = "explicit_env_secret_key_for_parity_test_123456"
	t.Setenv("SECRET_KEY", explicitEnvSecret)
	bootEnv, err := config.LoadBootstrap(tmpDir)
	if err != nil {
		t.Fatalf("显式 env LoadBootstrap 失败: %v", err)
	}
	if bootEnv.SecretKey != explicitEnvSecret {
		t.Fatalf("显式 env SECRET_KEY 未优先生效: got=%q", bootEnv.SecretKey)
	}
	afterRaw, err := os.ReadFile(keyPath)
	if err != nil || strings.TrimSpace(string(afterRaw)) != boot1.SecretKey {
		t.Fatalf("显式 env 加载不应覆盖已持久化的 .secret_key")
	}

	// 4. 显式 app.env 中的 SECRET_KEY 同样优先于 .secret_key
	t.Setenv("SECRET_KEY", "")
	const explicitFileSecret = "explicit_app_env_secret_key_parity_test_987654"
	if err := os.WriteFile(filepath.Join(tmpDir, "app.env"), []byte("SECRET_KEY="+explicitFileSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bootFile, err := config.LoadBootstrap(tmpDir)
	if err != nil {
		t.Fatalf("显式 app.env LoadBootstrap 失败: %v", err)
	}
	if bootFile.SecretKey != explicitFileSecret {
		t.Fatalf("app.env SECRET_KEY 未优先生效: got=%q", bootFile.SecretKey)
	}
}

func TestLoadBootstrap_SecretKeyCorruptRecoveryAndConcurrency(t *testing.T) {
	t.Setenv("SECRET_KEY", "")
	t.Setenv("RESOURCE_SECRET_KEY", "")

	// 1. 损坏/空白 .secret_key 自动重新生成并覆盖为合法 0600 密钥
	corruptDir := t.TempDir()
	corruptPath := filepath.Join(corruptDir, ".secret_key")
	if err := os.WriteFile(corruptPath, []byte("   \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bootRecovered, err := config.LoadBootstrap(corruptDir)
	if err != nil {
		t.Fatalf("损坏密钥恢复失败: %v", err)
	}
	if len(bootRecovered.SecretKey) < 16 {
		t.Fatalf("恢复后的 SecretKey 长度异常: %d", len(bootRecovered.SecretKey))
	}
	info, err := os.Stat(corruptPath)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("恢复后的 .secret_key 权限应为 0600，实际=%04o", info.Mode().Perm())
	}

	// 2. 并发首次 LoadBootstrap 共享同一目录：所有协程应收敛到同一个落盘密钥
	raceDir := t.TempDir()
	const workers = 8
	keys := make([]string, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			b, lerr := config.LoadBootstrap(raceDir)
			if lerr != nil {
				t.Errorf("并发 LoadBootstrap 失败: %v", lerr)
				return
			}
			keys[idx] = b.SecretKey
		}(i)
	}
	wg.Wait()
	for i := 1; i < workers; i++ {
		if keys[i] == "" || keys[i] != keys[0] {
			t.Fatalf("并发首次落盘密钥不一致: keys=%v", keys)
		}
	}
}
