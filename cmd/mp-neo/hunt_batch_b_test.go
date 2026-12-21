package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

// TestHunt01_DirectoryMonitorLoadErrorPreservesExistingFingerprints 验证 HUNT-01：
// 预置 2 条历史指纹 → 首次用 canceled ctx 触发读取失败（ensureLoaded 绝不置 loaded=true 且不覆写 DB）
// → 后续正常写入 1 条新记录 → 断言 DB 中完整保留全部 3 条记录。
func TestHunt01_DirectoryMonitorLoadErrorPreservesExistingFingerprints(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "hunt01.db")})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}

	k1 := db.NormalizeTransferSrcKey("/downloads/archive/History.Item.01.mkv")
	k2 := db.NormalizeTransferSrcKey("/downloads/archive/History.Item.02.mkv")
	k3 := db.NormalizeTransferSrcKey("/downloads/archive/New.Item.03.mkv")
	seed := map[string]directoryMonitorFileFingerprint{
		k1: {Path: "/downloads/archive/History.Item.01.mkv", Size: 1001, MtimeUnixNano: 1700000001000000000, ProcessedAt: 1700000001},
		k2: {Path: "/downloads/archive/History.Item.02.mkv", Size: 1002, MtimeUnixNano: 1700000002000000000, ProcessedAt: 1700000002},
	}
	if err := database.SetConfig(ctx, directoryMonitorStateConfigKey, seed); err != nil {
		t.Fatalf("预置历史指纹失败: %v", err)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// 1. 首次用 canceled ctx 触发加载失败
	if _, lerr := loadDirectoryMonitorState(canceledCtx, database); !errors.Is(lerr, context.Canceled) {
		t.Fatalf("canceled ctx 读取状态应返回 context.Canceled，实际=%v", lerr)
	}
	if _, serr := snapshotDirectoryMonitorState(canceledCtx, database); !errors.Is(serr, context.Canceled) {
		t.Fatalf("canceled ctx snapshot 应 Fail-Closed 返回 context.Canceled，实际=%v", serr)
	}
	if _, _, lerr := lookupDirectoryMonitorState(canceledCtx, database, k1); !errors.Is(lerr, context.Canceled) {
		t.Fatalf("canceled ctx lookup 应 Fail-Closed 返回 context.Canceled，实际=%v", lerr)
	}
	if merr := mutateDirectoryMonitorState(canceledCtx, database, func(state map[string]directoryMonitorFileFingerprint) bool {
		state[k3] = directoryMonitorFileFingerprint{Path: "/downloads/archive/New.Item.03.mkv", Size: 999, MtimeUnixNano: 1, ProcessedAt: 1}
		return true
	}); !errors.Is(merr, context.Canceled) {
		t.Fatalf("canceled ctx 写入状态应返回 context.Canceled，实际=%v", merr)
	}

	store := getDirectoryMonitorStateStore(database)
	store.memMu.RLock()
	loadedAfterErr := store.loaded
	store.memMu.RUnlock()
	if loadedAfterErr {
		t.Fatalf("ensureLoaded 失败后严禁置 loaded=true")
	}

	// 验证未加载完成前 persistLatest 亦拒绝以不完整快照覆写 DB
	if perr := store.persistLatest(canceledCtx, database, 1); !errors.Is(perr, context.Canceled) {
		t.Fatalf("未加载前 persistLatest 必须拒绝覆写并返回错误，实际=%v", perr)
	}

	// 验证 DB 中原有 2 条历史记录完好无损
	afterCancel, err := loadDirectoryMonitorState(ctx, database)
	if err != nil {
		t.Fatalf("读取 DB 状态失败: %v", err)
	}
	if len(afterCancel) != 2 {
		t.Fatalf("取消读取后 DB 历史记录被破坏：期望 2 条，实际 %d 条", len(afterCancel))
	}

	// 2. 后续正常写入 1 条新记录 -> 重新加载合并 DB 历史并完整保留全部 3 条
	if err := mutateDirectoryMonitorState(ctx, database, func(state map[string]directoryMonitorFileFingerprint) bool {
		state[k3] = directoryMonitorFileFingerprint{
			Path:          "/downloads/archive/New.Item.03.mkv",
			Size:          1003,
			MtimeUnixNano: 1700000003000000000,
			ProcessedAt:   1700000003,
		}
		return true
	}); err != nil {
		t.Fatalf("后续正常写入新指纹失败: %v", err)
	}

	finalState, err := loadDirectoryMonitorState(ctx, database)
	if err != nil {
		t.Fatalf("最终读取 DB 状态失败: %v", err)
	}
	if len(finalState) != 3 {
		t.Fatalf("期望 DB 中保留全部 3 条记录，实际 %d 条: %+v", len(finalState), finalState)
	}
	for _, wantKey := range []string{k1, k2, k3} {
		if _, ok := finalState[wantKey]; !ok {
			t.Fatalf("缺失预期指纹 key=%s，实际=%+v", wantKey, finalState)
		}
	}
}

// TestHunt2_02_LongFilename236To240BytesNoENAMETOOLONG 验证 HUNT2-02：
// 经 metainfo.SanitizeRenderedPath 产出的 236-240B 合法文件名在 link / copy / softlink 模式下均可原子落盘，零 ENAMETOOLONG。
func TestHunt2_02_LongFilename236To240BytesNoENAMETOOLONG(t *testing.T) {
	ctx := context.Background()
	tmpRoot := t.TempDir()
	srcFile := filepath.Join(tmpRoot, "source_video.mkv")
	payload := []byte("hunt2-02-long-filename-payload")
	if err := os.WriteFile(srcFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	// 构造带复合字幕后缀的长文件名（208B stem + 31B suffix = 239B，落在 236..240B 区间内，原 tempSiblingPath 会净增 21B 触发 ENAMETOOLONG）
	rawLong := "ShowDir/" + strings.Repeat("a", 230) + ".1.default.forced.chi.zh-cn.ass"
	sanitizedRel, err := metainfo.SanitizeRenderedPath(rawLong, "")
	if err != nil {
		t.Fatalf("SanitizeRenderedPath 失败: %v", err)
	}
	baseLen := len(filepath.Base(sanitizedRel))
	if baseLen < 236 || baseLen > metainfo.MaxPathComponentBytes {
		t.Fatalf("构造的合法文件名长度应位于 [236, %d]，实际=%d name=%q", metainfo.MaxPathComponentBytes, baseLen, filepath.Base(sanitizedRel))
	}

	exec := &localTransferExecutor{}
	for _, mode := range []chain.TransferMode{chain.TransferModeLocalLink, chain.TransferModeLocalCopy, chain.TransferModeLocalSoftlink} {
		t.Run(string(mode), func(t *testing.T) {
			destRoot := filepath.Join(t.TempDir(), "lib")
			dstPath := filepath.Join(destRoot, filepath.FromSlash(sanitizedRel))

			_, _, terr := exec.TransferLocalWithOutcome(ctx, srcFile, dstPath, mode)
			if terr != nil {
				t.Fatalf("mode=%s 整理 %dB 合法长文件名失败（疑似 tempSiblingPath 触发 ENAMETOOLONG）: %v", mode, baseLen, terr)
			}
			got, rerr := os.ReadFile(dstPath)
			if rerr != nil || !bytes.Equal(got, payload) {
				t.Fatalf("mode=%s 落盘内容异常: err=%v len=%d", mode, rerr, len(got))
			}

			// 验证同目录无 .mp-tmp-* 残留
			entries, err := os.ReadDir(filepath.Dir(dstPath))
			if err != nil {
				t.Fatal(err)
			}
			for _, ent := range entries {
				if strings.HasPrefix(ent.Name(), ".mp-tmp-") {
					t.Fatalf("落盘后残留临时文件: %s", ent.Name())
				}
			}
		})
	}
}

// TestHunt2_09_BDMVDirAtomicStagingZeroPartialResidue 验证 HUNT2-09：
// 1. BDMV 目录复制中途 ctx 取消 -> 返回错误且目标 dst 与 .mp-dir-tmp-* 均不存在（零残留）；
// 2. BDMV 目录复制中途文件 IO 失败 -> 返回错误且目标 dst 与 .mp-dir-tmp-* 均不存在（零残留）；
// 3. 正常完成 -> 目标 dst 完整落盘且 15 个标准目录齐全、无 .mp-dir-tmp-* 残留；
// 4. 目标 dst 已存在时中途失败 -> 绝不误删已有已入库媒体。
func TestHunt2_09_BDMVDirAtomicStagingZeroPartialResidue(t *testing.T) {
	assertNoStagingTmp := func(t *testing.T, parentDir string) {
		t.Helper()
		entries, err := os.ReadDir(parentDir)
		if err != nil {
			if os.IsNotExist(err) {
				return
			}
			t.Fatal(err)
		}
		for _, ent := range entries {
			if strings.HasPrefix(ent.Name(), ".mp-dir-tmp-") {
				t.Fatalf("父目录残留 staging 临时目录: %s", ent.Name())
			}
		}
	}

	t.Run("CancelMidCopyLeavesNoPartialDestOrStaging", func(t *testing.T) {
		srcDir := filepath.Join(t.TempDir(), "Sample.BDMV.2026")
		mainBytes := bytes.Repeat([]byte("M"), 2*1024*1024)
		createMinimalBlurayDisc(t, srcDir, mainBytes)

		libParent := filepath.Join(t.TempDir(), "movies")
		dstDir := filepath.Join(libParent, "Sample Movie (2026)")

		ctx, cancel := context.WithCancel(context.Background())
		var canceled atomic.Bool
		exec := &localTransferExecutor{}
		_, _, err := exec.TransferLocalWithProgress(ctx, srcDir, dstDir, chain.TransferModeLocalCopy, func(ev chain.LocalTransferProgress) {
			if ev.TransferredBytes > 0 && canceled.CompareAndSwap(false, true) {
				cancel()
			}
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("中途取消应返回 context.Canceled，实际=%v", err)
		}
		if _, statErr := os.Stat(dstDir); !os.IsNotExist(statErr) {
			t.Fatalf("中途取消后绝不可残留半成品目标目录 %s (statErr=%v)", dstDir, statErr)
		}
		assertNoStagingTmp(t, libParent)
	})

	t.Run("IOFailureMidCopyLeavesNoPartialDestOrStaging", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root 权限可绕过 0000 不可读权限限制，跳过权限 IO 故障注入")
		}
		srcDir := filepath.Join(t.TempDir(), "Sample.BDMV.IOErr")
		createMinimalBlurayDisc(t, srcDir, bytes.Repeat([]byte("X"), 4096))
		unreadable := filepath.Join(srcDir, "BDMV", "STREAM", "00002.m2ts")
		if err := os.Chmod(unreadable, 0o000); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(unreadable, 0o644) }()

		libParent := filepath.Join(t.TempDir(), "movies")
		dstDir := filepath.Join(libParent, "Sample IOErr (2026)")

		exec := &localTransferExecutor{}
		_, _, err := exec.TransferLocalWithOutcome(context.Background(), srcDir, dstDir, chain.TransferModeLocalCopy)
		if err == nil {
			t.Fatalf("源文件不可读时必须返回错误")
		}
		if _, statErr := os.Stat(dstDir); !os.IsNotExist(statErr) {
			t.Fatalf("IO 失败后绝不可残留半成品目标目录 %s (statErr=%v)", dstDir, statErr)
		}
		assertNoStagingTmp(t, libParent)
	})

	t.Run("NormalCompleteCommitsAtomicallyWithoutStagingResidue", func(t *testing.T) {
		srcDir := filepath.Join(t.TempDir(), "Sample.BDMV.OK")
		mainBytes := bytes.Repeat([]byte("OK"), 1024)
		createMinimalBlurayDisc(t, srcDir, mainBytes)

		libParent := filepath.Join(t.TempDir(), "movies")
		dstDir := filepath.Join(libParent, "Sample OK (2026)")

		exec := &localTransferExecutor{}
		_, _, err := exec.TransferLocalWithOutcome(context.Background(), srcDir, dstDir, chain.TransferModeLocalCopy)
		if err != nil {
			t.Fatalf("正常 BDMV 整理失败: %v", err)
		}
		assertBlurayStructureAndStandardDirs(t, dstDir, mainBytes)
		assertNoStagingTmp(t, libParent)
	})

	t.Run("ExistingDestIsPreservedOnMidTransferFailure", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root 权限可绕过 0000 不可读权限限制")
		}
		srcDir := filepath.Join(t.TempDir(), "Sample.BDMV.MergeErr")
		createMinimalBlurayDisc(t, srcDir, bytes.Repeat([]byte("N"), 1024))
		unreadable := filepath.Join(srcDir, "BDMV", "STREAM", "00002.m2ts")
		if err := os.Chmod(unreadable, 0o000); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(unreadable, 0o644) }()

		libParent := filepath.Join(t.TempDir(), "movies")
		dstDir := filepath.Join(libParent, "Existing Library Dir")
		existingFile := filepath.Join(dstDir, "keep_existing.nfo")
		if err := os.MkdirAll(dstDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(existingFile, []byte("keep-me"), 0o644); err != nil {
			t.Fatal(err)
		}

		exec := &localTransferExecutor{}
		if _, _, err := exec.TransferLocalWithOutcome(context.Background(), srcDir, dstDir, chain.TransferModeLocalCopy); err == nil {
			t.Fatalf("期望返回错误")
		}
		got, err := os.ReadFile(existingFile)
		if err != nil || string(got) != "keep-me" {
			t.Fatalf("既有已入库目录在失败时绝不可被误删，实际 err=%v content=%q", err, string(got))
		}
		assertNoStagingTmp(t, libParent)
	})
}
