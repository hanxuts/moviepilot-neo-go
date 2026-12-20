package pluginhost

import (
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// buildFakeMismatchELFHeader 构造最小 64 字节合法 ELF64 头部，确保其操作系统或 CPU 架构与当前宿主必然不匹配。
func buildFakeMismatchELFHeader() []byte {
	hdr := make([]byte, 64)
	// ELF Magic: \x7fELF
	hdr[0], hdr[1], hdr[2], hdr[3] = 0x7f, 'E', 'L', 'F'
	hdr[4] = 2 // ELFCLASS64
	hdr[5] = 1 // ELFDATA2LSB (little endian)
	hdr[6] = 1 // EV_CURRENT
	// e_type = ET_EXEC (2)
	binary.LittleEndian.PutUint16(hdr[16:18], 2)
	// 若当前宿主是 linux/amd64，则伪造 arm64 (EM_AARCH64=183)；其余平台（含 linux/arm64、darwin/*）伪造 amd64 (EM_X86_64=62)
	var fakeMachine uint16 = 62 // EM_X86_64
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		fakeMachine = 183 // EM_AARCH64
	}
	binary.LittleEndian.PutUint16(hdr[18:20], fakeMachine)
	binary.LittleEndian.PutUint32(hdr[20:24], 1) // EV_CURRENT
	return hdr
}

func TestLaunchOnceRejectsIncompatibleBinaryArchBeforeExec(t *testing.T) {
	tmpRoot := t.TempDir()
	pluginsDir := filepath.Join(tmpRoot, "plugins")
	plugDir := filepath.Join(pluginsDir, "ForeignArchPlug")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}

	manifest := `api_version: 1
runtime: binary
id: ForeignArchPlug
name: Foreign Arch Plugin
version: 1.0.0
binary: foreign-bin
`
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(plugDir, "foreign-bin")
	if err := os.WriteFile(binPath, buildFakeMismatchELFHeader(), 0o755); err != nil {
		t.Fatal(err)
	}

	mgr, err := NewManager(Config{
		PluginsDir:            pluginsDir,
		ConfigDir:             tmpRoot,
		Superuser:             "admin",
		StartTimeout:          2 * time.Second,
		RestartBaseBackoff:    10 * time.Millisecond,
		RestartMaxBackoff:     20 * time.Millisecond,
		MaxConsecutiveCrashes: 3,
	}, Capabilities{})
	if err != nil {
		t.Fatalf("NewManager 失败: %v", err)
	}
	defer func() { _ = mgr.Shutdown(context.Background()) }()

	if _, err := mgr.Discover(context.Background()); err != nil {
		t.Fatalf("Discover 失败: %v", err)
	}

	// 1. StartPlugin 应在 exec.Command 之前即被 VerifyBinaryArchHeader 拦截
	startErr := mgr.StartPlugin(context.Background(), "ForeignArchPlug")
	if startErr == nil {
		t.Fatal("期望异构 ELF 二进制在 exec 前即被拦截报错，但 StartPlugin 成功返回")
	}
	if !errors.Is(startErr, ErrIncompatibleBinaryArch) {
		t.Fatalf("期望错误包裹 ErrIncompatibleBinaryArch，实际: %v", startErr)
	}
	wantHost := runtime.GOOS + "/" + runtime.GOARCH
	if !strings.Contains(startErr.Error(), wantHost) {
		t.Fatalf("错误信息应包含当前宿主架构 %q，实际: %v", wantHost, startErr)
	}
	if strings.Contains(strings.ToLower(startErr.Error()), "exec format error") {
		t.Fatalf("应在 exec 前完成校验拦截，不应落到内核 exec format error: %v", startErr)
	}

	mp := mgr.findPlugin("ForeignArchPlug")
	if mp == nil {
		t.Fatal("未找到已发现插件 ForeignArchPlug")
	}

	// 2. Watchdog 重启路径遇到 ErrIncompatibleBinaryArch 时必须立即退出，不盲目重启 3 次触发熔断
	mp.mu.Lock()
	mp.consecutiveCrashes = 1
	mp.wantRunning = true
	mp.mu.Unlock()

	wdCtx, wdCancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer wdCancel()
	wdDone := make(chan struct{})
	go mgr.runWatchdog(wdCtx, mp, nil, wdDone)

	select {
	case <-wdDone:
	case <-wdCtx.Done():
		t.Fatal("runWatchdog 遇到架构不匹配错误后未立即退出")
	}

	mp.mu.RLock()
	gotState := mp.state
	gotCrashes := mp.consecutiveCrashes
	gotWantRunning := mp.wantRunning
	gotLastErr := mp.lastError
	mp.mu.RUnlock()

	if gotState != StateCrashed {
		t.Fatalf("期望状态为 %s（非 %s 熔断态），实际: %s", StateCrashed, StateCircuitOpen, gotState)
	}
	if gotCrashes != 1 {
		t.Fatalf("架构不匹配不应反复累加崩溃计数，期望保持 1，实际: %d", gotCrashes)
	}
	if gotWantRunning {
		t.Fatal("架构不匹配后应停止自动拉起 (wantRunning=false)")
	}
	if !strings.Contains(gotLastErr, wantHost) {
		t.Fatalf("lastError 应清晰提示宿主平台 %q，实际: %q", wantHost, gotLastErr)
	}
}
