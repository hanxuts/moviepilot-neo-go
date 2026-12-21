package domain

import (
	"os"
	"path/filepath"
	"testing"
)

// TestBatchH03_Loop2_02_DanglingSymlinkFailClosed 验证 LOOP2-02：
// 悬空文件软链、悬空目录软链子路径、相对悬空软链与循环软链均必须 Fail-Closed 拒绝，
// 不得绕过 ValidateSafeLocalPath 与 ValidatePathStrictlyUnderRoots 逃逸到允许根外或敏感目录。
func TestBatchH03_Loop2_02_DanglingSymlinkFailClosed(t *testing.T) {
	base := t.TempDir()
	allowedRoot := filepath.Join(base, "allowed")
	protectedDir := filepath.Join(base, "protected")
	outsideDir := filepath.Join(base, "outside")
	if err := os.MkdirAll(filepath.Join(allowedRoot, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(protectedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	opts := PathGuardOptions{
		ProtectedDirs: []string{protectedDir},
	}

	// Case 1: 悬空文件软链指向受保护目录内不存在的文件
	danglingFile := filepath.Join(allowedRoot, "dangling_secret.txt")
	if err := os.Symlink(filepath.Join(protectedDir, "missing_secret.txt"), danglingFile); err != nil {
		t.Fatal(err)
	}
	if _, status, _ := ValidateSafeLocalPath(danglingFile, opts); status != PathStatusForbidden {
		t.Fatalf("悬空文件软链指向受保护目录必须被拒绝(403)，实际 status=%d", status)
	}
	if _, err := ValidatePathStrictlyUnderRoots(danglingFile, allowedRoot); err == nil {
		t.Fatalf("悬空文件软链逃逸根外必须被 ValidatePathStrictlyUnderRoots 拒绝")
	}

	// Case 2: 悬空目录软链的子路径（指向受保护目录/根外不存在子目录）
	danglingDir := filepath.Join(allowedRoot, "dangling_dir")
	if err := os.Symlink(filepath.Join(protectedDir, "missing_sub"), danglingDir); err != nil {
		t.Fatal(err)
	}
	childUnderDangling := filepath.Join(danglingDir, "nested", "payload.mkv")
	if _, status, _ := ValidateSafeLocalPath(childUnderDangling, opts); status != PathStatusForbidden {
		t.Fatalf("悬空目录软链子路径指向受保护目录必须被拒绝(403)，实际 status=%d", status)
	}
	if _, err := ValidatePathStrictlyUnderRoots(childUnderDangling, allowedRoot); err == nil {
		t.Fatalf("悬空目录软链子路径逃逸根外必须被 ValidatePathStrictlyUnderRoots 拒绝")
	}

	// Case 3: 相对悬空软链逃逸到根外不存在路径
	relEscape := filepath.Join(allowedRoot, "sub", "rel_escape")
	if err := os.Symlink(filepath.Join("..", "..", "outside", "missing_dir", "movie.mkv"), relEscape); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidatePathStrictlyUnderRoots(relEscape, allowedRoot); err == nil {
		t.Fatalf("相对悬空软链逃逸根外必须被 ValidatePathStrictlyUnderRoots 拒绝")
	}

	// Case 4: 悬空软链指向系统敏感目录 (/etc/nonexistent_h03)
	sysEscape := filepath.Join(allowedRoot, "etc_escape")
	if err := os.Symlink("/etc/nonexistent_h03_probe", sysEscape); err != nil {
		t.Fatal(err)
	}
	if _, status, _ := ValidateSafeLocalPath(sysEscape, PathGuardOptions{}); status != PathStatusForbidden {
		t.Fatalf("悬空软链指向 /etc 下不存在路径必须被拒绝(403)，实际 status=%d", status)
	}

	// Case 5: 循环符号链接必须 Fail-Closed 拒绝
	loopA := filepath.Join(allowedRoot, "loop_a")
	loopB := filepath.Join(allowedRoot, "loop_b")
	if err := os.Symlink(loopB, loopA); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(loopA, loopB); err != nil {
		t.Fatal(err)
	}
	if _, err := EvalNearestExistingSymlinks(loopA); err == nil {
		t.Fatalf("循环符号链接必须返回 error")
	}
	if _, status, _ := ValidateSafeLocalPath(loopA, opts); status != PathStatusForbidden {
		t.Fatalf("循环符号链接必须被 ValidateSafeLocalPath 拒绝(403)，实际 status=%d", status)
	}
	if _, err := ValidatePathStrictlyUnderRoots(loopA, allowedRoot); err == nil {
		t.Fatalf("循环符号链接必须被 ValidatePathStrictlyUnderRoots 拒绝")
	}

	// Case 6: 允许根内正常不存在目标与根内悬空软链必须正常放行
	normalMissing := filepath.Join(allowedRoot, "sub", "new_release.mkv")
	if _, status, msg := ValidateSafeLocalPath(normalMissing, opts); status != PathStatusOK {
		t.Fatalf("合法不存在路径不应被误拦: status=%d msg=%s", status, msg)
	}
	if _, err := ValidatePathStrictlyUnderRoots(normalMissing, allowedRoot); err != nil {
		t.Fatalf("合法不存在路径应通过 ValidatePathStrictlyUnderRoots: %v", err)
	}
	inRootDangling := filepath.Join(allowedRoot, "in_root_link")
	if err := os.Symlink(filepath.Join(allowedRoot, "sub", "future.mkv"), inRootDangling); err != nil {
		t.Fatal(err)
	}
	if _, err := ValidatePathStrictlyUnderRoots(inRootDangling, allowedRoot); err != nil {
		t.Fatalf("指向允许根内的悬空软链应正常放行: %v", err)
	}
}
