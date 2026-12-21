package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
)

func TestTransferLocalMoveHardlinkedSameInodeRemovesSource(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "downloads", "sample.mkv")
	dst := filepath.Join(root, "library", "sample.mkv")
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("hardlink-content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(src, dst); err != nil {
		t.Fatalf("os.Link failed: %v", err)
	}

	exec := &localTransferExecutor{
		configDir: filepath.Join(root, "config"),
	}
	actual, _, err := exec.TransferLocalWithOutcome(context.Background(), src, dst, chain.TransferModeLocalMove)
	if err != nil {
		t.Fatalf("TransferLocalWithOutcome failed: %v", err)
	}
	if actual != chain.TransferModeLocalMove {
		t.Fatalf("expected actual mode=move, got %s", actual)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("hardlinked source should be removed on move, stat err=%v", err)
	}
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("destination should still exist, stat err=%v", err)
	}

	// 同路径移动绝不删除自身
	if _, _, err := exec.TransferLocalWithOutcome(context.Background(), dst, dst, chain.TransferModeLocalMove); err != nil {
		t.Fatalf("same-path move failed: %v", err)
	}
	if _, err := os.Stat(dst); err != nil {
		t.Fatalf("same-path move must preserve file, stat err=%v", err)
	}
}

func TestTransferLocalMoveSymlinkParentAliasPreservesFile(t *testing.T) {
	root := t.TempDir()
	realDir := filepath.Join(root, "real_dir")
	aliasDir := filepath.Join(root, "alias_dir")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, aliasDir); err != nil {
		t.Fatalf("os.Symlink dir failed: %v", err)
	}

	realFile := filepath.Join(realDir, "sample.mkv")
	aliasFile := filepath.Join(aliasDir, "sample.mkv")
	const payload = "alias-parent-preserved-content"
	if err := os.WriteFile(realFile, []byte(payload), 0o644); err != nil {
		t.Fatal(err)
	}

	exec := &localTransferExecutor{
		configDir: filepath.Join(root, "config"),
	}
	if _, _, err := exec.TransferLocalWithOutcome(context.Background(), aliasFile, realFile, chain.TransferModeLocalMove); err != nil {
		t.Fatalf("TransferLocalWithOutcome failed: %v", err)
	}

	data, err := os.ReadFile(realFile)
	if err != nil {
		t.Fatalf("real file should be preserved, read err=%v", err)
	}
	if string(data) != payload {
		t.Fatalf("real file content mismatch: got %q, want %q", string(data), payload)
	}
	if _, err := os.Stat(aliasFile); err != nil {
		t.Fatalf("alias path should still resolve to preserved file, stat err=%v", err)
	}
}

func TestTransferLocalMoveReplacesSymlinkTargetWithoutDataLoss(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "downloads", "sample.mkv")
	dst := filepath.Join(root, "library", "sample.mkv")
	if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		t.Fatal(err)
	}
	const payload = "symlink-target-move-content"
	if err := os.WriteFile(src, []byte(payload), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(src, dst); err != nil {
		t.Fatalf("os.Symlink file failed: %v", err)
	}

	exec := &localTransferExecutor{
		configDir: filepath.Join(root, "config"),
	}
	actual, _, err := exec.TransferLocalWithOutcome(context.Background(), src, dst, chain.TransferModeLocalMove)
	if err != nil {
		t.Fatalf("TransferLocalWithOutcome failed: %v", err)
	}
	if actual != chain.TransferModeLocalMove {
		t.Fatalf("expected actual mode=move, got %s", actual)
	}

	dstLInfo, err := os.Lstat(dst)
	if err != nil {
		t.Fatalf("destination should exist, lstat err=%v", err)
	}
	if dstLInfo.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("destination should be replaced by a regular file, not remain a symlink")
	}
	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read replaced destination failed: %v", err)
	}
	if string(data) != payload {
		t.Fatalf("destination content mismatch: got %q, want %q", string(data), payload)
	}
	if _, err := os.Lstat(src); !os.IsNotExist(err) {
		t.Fatalf("source should be moved away, lstat err=%v", err)
	}
}
