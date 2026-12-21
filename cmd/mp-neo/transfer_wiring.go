package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

// ==================== 1. 本地文件整理执行器 ====================

type localTransferExecutor struct {
	configDir          string
	dbPath             string
	allowedSubDestDirs func() []string // 仅允许伴生外挂字幕同步至合法的 STRM 输出目录（如 /config/strm）
}

var (
	_ chain.LocalTransferExecutor          = (*localTransferExecutor)(nil)
	_ chain.LocalTransferModeAwareExecutor = (*localTransferExecutor)(nil)
	_ chain.LocalTransferProgressExecutor  = (*localTransferExecutor)(nil)
)

const hardlinkFallbackCopyWarn = "跨挂载点或文件系统不支持硬链接，已自动降级为复制"

func isCompanionSubtitleFile(p string) bool {
	switch strings.ToLower(strings.TrimSpace(filepath.Ext(p))) {
	case ".ass", ".srt", ".ssa", ".sup", ".vtt", ".sub", ".idx":
		return true
	default:
		return false
	}
}

func (e *localTransferExecutor) buildPathGuardOpts(mustExist bool, allowSubtitleStrmDirs bool, targetPath string) domain.PathGuardOptions {
	var opts domain.PathGuardOptions
	opts.MustExist = mustExist
	if e != nil {
		if cfg := strings.TrimSpace(e.configDir); cfg != "" {
			opts.ProtectedDirs = []string{cfg}
		}
		if dbp := strings.TrimSpace(e.dbPath); dbp != "" {
			opts.ProtectedFiles = []string{dbp}
		}
		if allowSubtitleStrmDirs && e.allowedSubDestDirs != nil && isCompanionSubtitleFile(targetPath) {
			opts.AllowedSubtrees = e.allowedSubDestDirs()
		}
	}
	return opts
}

func (e *localTransferExecutor) validateTransferPaths(src, dst string) (string, string, error) {
	srcOpts := e.buildPathGuardOpts(true, false, src)
	cleanSrc, sStatus, sMsg := domain.ValidateSafeLocalPath(src, srcOpts)
	if sStatus != domain.PathStatusOK {
		return "", "", fmt.Errorf("本地整理源路径安全校验未通过(%s): %s", src, sMsg)
	}
	dstOpts := e.buildPathGuardOpts(false, true, dst)
	cleanDst, dStatus, dMsg := domain.ValidateSafeLocalPath(dst, dstOpts)
	if dStatus != domain.PathStatusOK {
		return "", "", fmt.Errorf("本地整理目标路径安全校验未通过(%s): %s", dst, dMsg)
	}
	if domain.IsProtectedOrAncestorPath(cleanDst, dstOpts) {
		return "", "", fmt.Errorf("禁止将本地文件整理至受保护目录或其上级目录(%s)", dst)
	}
	return cleanSrc, cleanDst, nil
}

// TransferLocal 实现本地 link（跨设备自动降级 copy）、copy（原子流式覆写）、move（跨设备自动 copy+remove）与 softlink，
// 自动创建父目录，并安全支持高画质洗版覆写目标文件。
func (e *localTransferExecutor) TransferLocal(ctx context.Context, srcPath, destPath string, mode chain.TransferMode) error {
	_, _, err := e.TransferLocalWithOutcome(ctx, srcPath, destPath, mode)
	return err
}

// TransferLocalWithOutcome 执行本地整理并返回实际生效的传输模式（例如跨挂载点硬链接自动降级为复制）。
func (e *localTransferExecutor) TransferLocalWithOutcome(ctx context.Context, srcPath, destPath string, mode chain.TransferMode) (chain.TransferMode, string, error) {
	return e.TransferLocalWithProgress(ctx, srcPath, destPath, mode, nil)
}

// TransferLocalWithProgress 执行本地整理，并在跨盘移动/本地复制期间实时回调字节级进度。
func (e *localTransferExecutor) TransferLocalWithProgress(
	ctx context.Context,
	srcPath, destPath string,
	mode chain.TransferMode,
	onProgress func(chain.LocalTransferProgress),
) (chain.TransferMode, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	src := strings.TrimSpace(srcPath)
	dst := strings.TrimSpace(destPath)
	if src == "" || dst == "" {
		return "", "", errors.New("本地整理源路径或目标路径为空")
	}
	cleanSrc, cleanDst, guardErr := e.validateTransferPaths(src, dst)
	if guardErr != nil {
		return "", "", guardErr
	}
	src, dst = cleanSrc, cleanDst

	srcInfo, err := os.Stat(src)
	if err != nil {
		return "", "", fmt.Errorf("源文件不可访问(%s): %w", src, err)
	}
	if srcInfo.IsDir() {
		fellBack, dirErr := e.transferLocalDirWithProgress(ctx, src, dst, mode, srcInfo, onProgress)
		if dirErr != nil {
			return "", "", dirErr
		}
		if fellBack {
			return chain.TransferModeLocalCopy, hardlinkFallbackCopyWarn, nil
		}
		return mode, "", nil
	}
	normMode := strings.ToLower(strings.TrimSpace(string(mode)))
	// 若目标路径是指向源文件的符号链接（例如旧软链模式切为移动模式），
	// 移动时必须进入 case "move" 原子替换目标符号链接，绝不能在 sameLocalFile 处误删源文件。
	skipSameFileForSymlinkTarget := normMode == "move" && isSymlinkTargetFromRegularSource(src, dst)
	if !skipSameFileForSymlinkTarget && sameLocalFile(src, dst, srcInfo) {
		if normMode == "move" && isDistinctHardlinkPair(src, dst) {
			if rerr := os.Remove(src); rerr != nil && !os.IsNotExist(rerr) {
				return "", "", fmt.Errorf("同文件硬链接移动解绑源文件失败: %w", rerr)
			}
			return chain.TransferModeLocalMove, "", nil
		}
		return mode, "", nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return "", "", fmt.Errorf("创建目标目录失败: %w", err)
	}

	switch normMode {
	case "link", "hardlink":
		fellBack, lerr := hardlinkOrFallbackCopyWithProgress(ctx, src, dst, srcInfo.Size(), onProgress)
		if lerr != nil {
			return "", "", lerr
		}
		if fellBack {
			return chain.TransferModeLocalCopy, hardlinkFallbackCopyWarn, nil
		}
		return chain.TransferModeLocalLink, "", nil
	case "move":
		if err := os.Rename(src, dst); err == nil {
			if onProgress != nil && srcInfo.Size() > 0 {
				onProgress(chain.LocalTransferProgress{
					Stage:            "moving",
					TransferredBytes: srcInfo.Size(),
					TotalBytes:       srcInfo.Size(),
					Percent:          100,
				})
			}
			return chain.TransferModeLocalMove, "", nil
		}
		// 跨设备或目标不可直接 rename 时降级为原子拷贝再删除源文件
		if err := copyFileAtomicWithProgress(ctx, src, dst, "moving", srcInfo.Size(), 0, onProgress); err != nil {
			return "", "", err
		}
		if err := os.Remove(src); err != nil && !os.IsNotExist(err) {
			return "", "", fmt.Errorf("跨盘移动后删除源文件失败: %w", err)
		}
		return chain.TransferModeLocalMove, "", nil
	case "softlink", "symlink":
		if err := symlinkAtomic(src, dst); err != nil {
			return "", "", err
		}
		return chain.TransferModeLocalSoftlink, "", nil
	default:
		// copy 或默认模式：原子流式拷贝（安全支持洗版覆写目标）
		if err := copyFileAtomicWithProgress(ctx, src, dst, "copying", srcInfo.Size(), 0, onProgress); err != nil {
			return "", "", err
		}
		return chain.TransferModeLocalCopy, "", nil
	}
}

// transferLocalDir 完整保留原目录结构迁移文件夹（用于 BDMV 原盘整文件夹整理）：
// - 保留全部原有子目录（含空目录）与文件，跳过 .DS_Store / ._* 系统垃圾；
// - link / softlink 在目标创建真实目录树并逐文件链接，确保补齐标准空目录时绝不污染做种源目录；
// - move 在同分区且目标不存在时 O(1) 直接 os.Rename，跨分区自动降级逐文件移动并清理空源目录；
// - 迁移完成后若源或目标属于 BDMV 原盘，自动补齐全部 15 个 Blu-ray 标准子目录。
func (e *localTransferExecutor) transferLocalDir(ctx context.Context, src, dst string, mode chain.TransferMode, srcInfo os.FileInfo) (bool, error) {
	return e.transferLocalDirWithProgress(ctx, src, dst, mode, srcInfo, nil)
}

func (e *localTransferExecutor) transferLocalDirWithProgress(
	ctx context.Context,
	src, dst string,
	mode chain.TransferMode,
	srcInfo os.FileInfo,
	onProgress func(chain.LocalTransferProgress),
) (bool, error) {
	isBluray := chain.IsLocalBlurayDir(src)
	if sameLocalFile(src, dst, srcInfo) {
		if isBluray {
			return false, chain.EnsureBlurayStandardDirs(dst)
		}
		return false, nil
	}
	absSrc, err1 := filepath.Abs(src)
	absDst, err2 := filepath.Abs(dst)
	if err1 == nil && err2 == nil {
		if rel, rerr := filepath.Rel(absSrc, absDst); rerr == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			return false, fmt.Errorf("拒绝将目录整理到其自身子目录中: src=%s dst=%s", src, dst)
		}
		if rel, rerr := filepath.Rel(absDst, absSrc); rerr == nil && rel != "." && !strings.HasPrefix(rel, "..") {
			return false, fmt.Errorf("拒绝将目录整理到其父目录覆盖自身: src=%s dst=%s", src, dst)
		}
	}

	normMode := strings.ToLower(strings.TrimSpace(string(mode)))
	parentDir := filepath.Dir(dst)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return false, fmt.Errorf("创建目标父目录失败: %w", err)
	}
	_, dstStatErr := os.Lstat(dst)
	dstNotExist := os.IsNotExist(dstStatErr)

	if normMode == "move" && dstNotExist {
		if rerr := os.Rename(src, dst); rerr == nil {
			cleanLocalBlurayJunkFiles(dst)
			if isBluray || chain.IsLocalBlurayDir(dst) {
				return false, chain.EnsureBlurayStandardDirs(dst)
			}
			return false, nil
		}
	}

	// 新建目标目录采用同父目录临时 staging + 原子 os.Rename 切换，确保中途取消/IO 失败零半成品目录残留；
	// 若目标目录已存在（例如允许覆盖/合并既有目录），原地写入避免误删已入库媒体。
	writeRoot := dst
	useStaging := dstNotExist
	cleanupStage := false
	if useStaging {
		stageDir := tempSiblingDirPath(dst)
		if err := os.Mkdir(stageDir, 0o755); err != nil {
			return false, fmt.Errorf("创建目标临时暂存目录失败: %w", err)
		}
		writeRoot = stageDir
		cleanupStage = true
		defer func() {
			if cleanupStage {
				_ = os.RemoveAll(stageDir)
			}
		}()
	} else {
		if err := os.MkdirAll(dst, 0o755); err != nil {
			return false, fmt.Errorf("创建目标目录失败: %w", err)
		}
	}

	var dirTotalBytes int64
	if onProgress != nil {
		_ = filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || chain.IsBlurayJunkFileName(d.Name()) || d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if fi, ierr := d.Info(); ierr == nil {
				dirTotalBytes += fi.Size()
			}
			return nil
		})
	}
	var dirCopiedBase int64

	var (
		srcSubDirs       []string
		srcMovedFiles    []string
		skippedJunkPaths []string
	)
	fellBack := false
	walkErr := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		rel, rerr := filepath.Rel(src, p)
		if rerr != nil {
			return rerr
		}
		if rel == "." {
			return nil
		}
		if chain.IsBlurayJunkFileName(d.Name()) {
			if normMode == "move" {
				skippedJunkPaths = append(skippedJunkPaths, p)
			}
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		targetPath := filepath.Join(writeRoot, rel)
		if d.IsDir() {
			if mkErr := os.MkdirAll(targetPath, 0o755); mkErr != nil {
				return fmt.Errorf("创建子目录失败(%s): %w", rel, mkErr)
			}
			if normMode == "move" {
				srcSubDirs = append(srcSubDirs, p)
			}
			return nil
		}
		if mkErr := os.MkdirAll(filepath.Dir(targetPath), 0o755); mkErr != nil {
			return fmt.Errorf("创建文件父目录失败(%s): %w", rel, mkErr)
		}
		if d.Type()&os.ModeSymlink != 0 {
			linkDest, lerr := os.Readlink(p)
			if lerr != nil {
				return fmt.Errorf("读取源符号链接失败(%s): %w", rel, lerr)
			}
			_, prevTargetErr := os.Lstat(targetPath)
			targetExisted := prevTargetErr == nil
			if rerr := os.Remove(targetPath); rerr != nil && !os.IsNotExist(rerr) {
				return fmt.Errorf("清理目标旧文件以重建符号链接失败(%s): %w", rel, rerr)
			}
			if serr := os.Symlink(linkDest, targetPath); serr != nil {
				return fmt.Errorf("重建符号链接失败(%s): %w", rel, serr)
			}
			if normMode == "move" {
				if useStaging {
					// staging 模式下延后到原子切换成功后再删源文件，防中途取消导致源文件丢失
					srcMovedFiles = append(srcMovedFiles, p)
				} else {
					// BUG-244：严格检查源符号链接删除结果，失败时回滚清理新建目标链接并报错，杜绝源/目标并存残留
					if rerr := os.Remove(p); rerr != nil && !os.IsNotExist(rerr) {
						if !targetExisted {
							if rbErr := os.Remove(targetPath); rbErr != nil && !os.IsNotExist(rbErr) {
								return fmt.Errorf("移动符号链接后删除源链接失败(%s): %w（回滚目标链接失败: %v）", rel, rerr, rbErr)
							}
						}
						return fmt.Errorf("移动符号链接后删除源链接失败(%s): %w", rel, rerr)
					}
				}
			}
			return nil
		}
		var itemSize int64
		if onProgress != nil {
			if fi, ierr := d.Info(); ierr == nil {
				itemSize = fi.Size()
			}
		}
		switch normMode {
		case "link", "hardlink":
			fb, lerr := hardlinkOrFallbackCopyWithProgressOffset(ctx, p, targetPath, dirTotalBytes, dirCopiedBase, onProgress)
			if fb {
				fellBack = true
			}
			dirCopiedBase += itemSize
			return lerr
		case "move":
			if useStaging {
				// 跨盘 move 走 staging 原子构建：先安全拷贝至暂存目录，待原子切换成功后再删源，避免失败丢数据
				if cerr := copyFileAtomicWithProgress(ctx, p, targetPath, "moving", dirTotalBytes, dirCopiedBase, onProgress); cerr != nil {
					return cerr
				}
				srcMovedFiles = append(srcMovedFiles, p)
				dirCopiedBase += itemSize
				return nil
			}
			if rerr := os.Rename(p, targetPath); rerr == nil {
				dirCopiedBase += itemSize
				if onProgress != nil && dirTotalBytes > 0 {
					pct := float64(dirCopiedBase) * 100 / float64(dirTotalBytes)
					if pct > 100 {
						pct = 100
					}
					onProgress(chain.LocalTransferProgress{
						Stage:            "moving",
						TransferredBytes: dirCopiedBase,
						TotalBytes:       dirTotalBytes,
						Percent:          pct,
					})
				}
				return nil
			}
			if cerr := copyFileAtomicWithProgress(ctx, p, targetPath, "moving", dirTotalBytes, dirCopiedBase, onProgress); cerr != nil {
				return cerr
			}
			if rerr := os.Remove(p); rerr != nil && !os.IsNotExist(rerr) {
				return fmt.Errorf("跨盘移动后删除源文件失败(%s): %w", rel, rerr)
			}
			dirCopiedBase += itemSize
			return nil
		case "softlink", "symlink":
			return symlinkAtomic(p, targetPath)
		default:
			if cerr := copyFileAtomicWithProgress(ctx, p, targetPath, "copying", dirTotalBytes, dirCopiedBase, onProgress); cerr != nil {
				return cerr
			}
			dirCopiedBase += itemSize
			return nil
		}
	})
	if walkErr != nil {
		return false, walkErr
	}

	if isBluray || chain.IsLocalBlurayDir(writeRoot) {
		if err := chain.EnsureBlurayStandardDirs(writeRoot); err != nil {
			return false, err
		}
	}

	if useStaging {
		if err := os.Rename(writeRoot, dst); err != nil {
			return false, fmt.Errorf("原子切换目标目录失败: %w", err)
		}
		cleanupStage = false
	}

	if normMode == "move" {
		var cleanErrs []error
		for _, sp := range srcMovedFiles {
			if rerr := os.Remove(sp); rerr != nil && !os.IsNotExist(rerr) {
				cleanErrs = append(cleanErrs, fmt.Errorf("跨盘移动后删除源文件失败(%s): %w", sp, rerr))
			}
		}
		for _, jp := range skippedJunkPaths {
			if rerr := os.RemoveAll(jp); rerr != nil && !os.IsNotExist(rerr) {
				cleanErrs = append(cleanErrs, fmt.Errorf("清理源目录垃圾项失败(%s): %w", jp, rerr))
			}
		}
		// 由深到浅清理已搬空的源子目录和源根目录（BUG-244：不得静默掩盖残留目录清理失败）
		sort.Slice(srcSubDirs, func(i, j int) bool { return len(srcSubDirs[i]) > len(srcSubDirs[j]) })
		for _, sd := range srcSubDirs {
			if rerr := os.Remove(sd); rerr != nil && !os.IsNotExist(rerr) {
				cleanErrs = append(cleanErrs, fmt.Errorf("清理源子目录失败(%s): %w", sd, rerr))
			}
		}
		if rerr := os.Remove(src); rerr != nil && !os.IsNotExist(rerr) {
			cleanErrs = append(cleanErrs, fmt.Errorf("清理源目录失败(%s): %w", src, rerr))
		}
		if len(cleanErrs) > 0 {
			return fellBack, errors.Join(cleanErrs...)
		}
	}

	return fellBack, nil
}

func cleanLocalBlurayJunkFiles(root string) {
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == root {
			return nil
		}
		if chain.IsBlurayJunkFileName(d.Name()) {
			if d.IsDir() {
				_ = os.RemoveAll(p)
				return filepath.SkipDir
			}
			_ = os.Remove(p)
		}
		return nil
	})
}

func sameLocalFile(src, dst string, srcInfo os.FileInfo) bool {
	absSrc, err1 := filepath.Abs(src)
	absDst, err2 := filepath.Abs(dst)
	if err1 == nil && err2 == nil && absSrc == absDst {
		return true
	}
	if dstInfo, err := os.Stat(dst); err == nil && srcInfo != nil {
		if os.SameFile(srcInfo, dstInfo) {
			return true
		}
	}
	return false
}

// isSymlinkTargetFromRegularSource 判断 src 是否为常规文件且 dst 为已存在的符号链接，
// 用于在移动模式下放行 os.Rename/copyFileAtomic 原子替换目标软链而非误删源文件。
func isSymlinkTargetFromRegularSource(src, dst string) bool {
	srcLInfo, err := os.Lstat(src)
	if err != nil || srcLInfo.Mode()&os.ModeSymlink != 0 || srcLInfo.IsDir() {
		return false
	}
	dstLInfo, err := os.Lstat(dst)
	if err != nil || dstLInfo.Mode()&os.ModeSymlink == 0 {
		return false
	}
	return true
}

// isDistinctHardlinkPair 严格判断 src 与 dst 是否为指向同一 inode 的两个不同真实目录项（硬链接对），
// 排除符号链接文件与父目录 symlink 别名，任何解析失败均保守返回 false。
func isDistinctHardlinkPair(src, dst string) bool {
	absSrc, err1 := filepath.Abs(src)
	absDst, err2 := filepath.Abs(dst)
	if err1 != nil || err2 != nil {
		return false
	}
	srcLInfo, err := os.Lstat(absSrc)
	if err != nil || srcLInfo.Mode()&os.ModeSymlink != 0 || srcLInfo.IsDir() {
		return false
	}
	dstLInfo, err := os.Lstat(absDst)
	if err != nil || dstLInfo.Mode()&os.ModeSymlink != 0 || dstLInfo.IsDir() {
		return false
	}
	if !os.SameFile(srcLInfo, dstLInfo) {
		return false
	}
	if !hasMultipleHardlinks(srcLInfo) || !hasMultipleHardlinks(dstLInfo) {
		return false
	}
	realSrcDir, err := filepath.EvalSymlinks(filepath.Dir(absSrc))
	if err != nil {
		return false
	}
	realDstDir, err := filepath.EvalSymlinks(filepath.Dir(absDst))
	if err != nil {
		return false
	}
	return filepath.Join(realSrcDir, filepath.Base(absSrc)) != filepath.Join(realDstDir, filepath.Base(absDst))
}

func tempSiblingPath(dst string) string {
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	// 固定短临时名（20B），避免 235-240B 合法长文件名叠加临时前缀后触发 ENAMETOOLONG
	return filepath.Join(filepath.Dir(dst), ".mp-tmp-"+hex.EncodeToString(rnd[:]))
}

func tempSiblingDirPath(dst string) string {
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	return filepath.Join(filepath.Dir(dst), ".mp-dir-tmp-"+hex.EncodeToString(rnd[:]))
}

func hardlinkOrFallbackCopy(ctx context.Context, src, dst string) (bool, error) {
	return hardlinkOrFallbackCopyWithProgressOffset(ctx, src, dst, 0, 0, nil)
}

func hardlinkOrFallbackCopyWithProgress(ctx context.Context, src, dst string, totalBytes int64, onProgress func(chain.LocalTransferProgress)) (bool, error) {
	return hardlinkOrFallbackCopyWithProgressOffset(ctx, src, dst, totalBytes, 0, onProgress)
}

func hardlinkOrFallbackCopyWithProgressOffset(
	ctx context.Context,
	src, dst string,
	totalBytes, baseOffset int64,
	onProgress func(chain.LocalTransferProgress),
) (bool, error) {
	tmp := tempSiblingPath(dst)
	if err := os.Link(src, tmp); err == nil {
		if rerr := os.Rename(tmp, dst); rerr == nil {
			return false, nil
		}
		_ = os.Remove(tmp)
	}
	// 跨分区 EXDEV 或底层文件系统不支持硬链时自动降级安全流式拷贝
	if err := copyFileAtomicWithProgress(ctx, src, dst, "copying", totalBytes, baseOffset, onProgress); err != nil {
		return false, err
	}
	return true, nil
}

func symlinkAtomic(src, dst string) error {
	absSrc, err := filepath.Abs(src)
	if err != nil {
		absSrc = src
	}
	tmp := tempSiblingPath(dst)
	if err := os.Symlink(absSrc, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func copyFileAtomic(ctx context.Context, src, dst string) error {
	return copyFileAtomicWithProgress(ctx, src, dst, "copying", 0, 0, nil)
}

func copyFileAtomicWithProgress(
	ctx context.Context,
	src, dst, stage string,
	totalBytes, baseOffset int64,
	onProgress func(chain.LocalTransferProgress),
) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("打开源文件失败: %w", err)
	}
	defer in.Close()

	if totalBytes <= 0 {
		if fi, serr := in.Stat(); serr == nil {
			totalBytes = baseOffset + fi.Size()
		}
	}

	tmp := tempSiblingPath(dst)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("创建目标临时文件失败: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()

	startedAt := time.Now()
	lastReport := time.Time{}
	var copied int64
	emitProgress := func(force bool) {
		if onProgress == nil {
			return
		}
		now := time.Now()
		if !force && !lastReport.IsZero() && now.Sub(lastReport) < 250*time.Millisecond {
			return
		}
		lastReport = now
		doneBytes := baseOffset + copied
		var pct float64
		if totalBytes > 0 {
			pct = float64(doneBytes) * 100 / float64(totalBytes)
			if pct > 100 {
				pct = 100
			}
		}
		var speedBPS, etaSec int64
		if elapsed := now.Sub(startedAt).Seconds(); elapsed > 0.05 && copied > 0 {
			speedBPS = int64(float64(copied) / elapsed)
			if speedBPS > 0 && totalBytes > doneBytes {
				etaSec = (totalBytes - doneBytes) / speedBPS
			}
		}
		onProgress(chain.LocalTransferProgress{
			Stage:            stage,
			TransferredBytes: doneBytes,
			TotalBytes:       totalBytes,
			Percent:          pct,
			SpeedBytesPerSec: speedBPS,
			ETASeconds:       etaSec,
		})
	}
	if onProgress != nil {
		emitProgress(true)
	}

	buf := make([]byte, 1024*1024)
	for {
		if err := ctx.Err(); err != nil {
			_ = out.Close()
			return err
		}
		n, rerr := in.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				_ = out.Close()
				return fmt.Errorf("写入目标文件失败: %w", werr)
			}
			copied += int64(n)
			emitProgress(false)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			_ = out.Close()
			return fmt.Errorf("读取源文件失败: %w", rerr)
		}
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		return fmt.Errorf("原子替换目标文件失败: %w", err)
	}
	emitProgress(true)
	cleanup = false
	return nil
}

// ==================== 2. 本地 MediaInfo 探测器适配器 ====================

type localProberAdapter struct {
	prober *metainfo.LocalProber
}

var _ chain.LocalMediaProber = (*localProberAdapter)(nil)

func (p *localProberAdapter) ProbeLocal(ctx context.Context, localPath string) (*domain.StrmMediaInfo, error) {
	if p == nil || p.prober == nil {
		return nil, errors.New("LocalProber 未初始化")
	}
	target := strings.TrimSpace(localPath)
	if st, err := os.Stat(target); err == nil && st.IsDir() {
		mainStream := chain.FindBlurayMainStreamFile(target)
		if mainStream == "" {
			return nil, errors.New("BDMV 目录内未找到可探测的主正片流文件")
		}
		target = mainStream
	}
	return p.prober.ProbeFile(ctx, target)
}

// ==================== 3. STRM 原子写入器适配器 ====================

type strmWriterAdapter struct {
	writer *strm.Writer
}

var (
	_ chain.StrmWriter      = (*strmWriterAdapter)(nil)
	_ chain.StrmForceWriter = (*strmWriterAdapter)(nil)
	_ chain.StrmDeleter     = (*strmWriterAdapter)(nil)
)

func (w *strmWriterAdapter) WriteAtomicStrm(ctx context.Context, targetStrmPath string, rec *domain.StrmRecord) error {
	return w.WriteAtomicStrmForce(ctx, targetStrmPath, rec, false)
}

func (w *strmWriterAdapter) WriteAtomicStrmForce(ctx context.Context, targetStrmPath string, rec *domain.StrmRecord, forceOverwrite bool) error {
	if w == nil || w.writer == nil {
		return errors.New("strm.Writer 未初始化")
	}
	if rec == nil {
		return errors.New("StrmRecord 不能为空")
	}
	rel, err := domain.NewMediaRelPath(rec.MediaRelPath)
	if err != nil {
		return err
	}
	_, err = w.writer.WriteAtomic(ctx, strm.WriteInput{
		MediaRelPath:     rel,
		TargetStrmPath:   strings.TrimSpace(targetStrmPath),
		StorageSlug:      rec.StorageSlug,
		RemoteFileID:     rec.RemoteFileID,
		PickCode:         rec.PickCode,
		ShareCode:        rec.ShareCode,
		ShareReceiveCode: rec.ShareReceiveCode,
		CloudPath:        rec.CloudPath,
		FileSize:         rec.FileSize,
		SHA1:             rec.SHA1,
		Source:           rec.Source,
		TransferID:       rec.TransferID,
		CloudUploaded:    rec.CloudUploaded,
		ForceOverwrite:   forceOverwrite,
	})
	return err
}

func (w *strmWriterAdapter) SafeDeleteStrm(ctx context.Context, strmPath string) error {
	if w == nil || w.writer == nil {
		return errors.New("strm.Writer 未初始化")
	}
	return w.writer.SafeDeleteStrm(ctx, strmPath)
}

// ==================== 4. 多云（115 / 移动云盘）云端整理执行器适配器 ====================

type cloudExecAdapter struct {
	client    *cloud115.Client
	c139      *cloud139.Client
	treeStore cloud115.CloudTreeStore
	database  *db.DB
}

func (a *cloudExecAdapter) resolveTreeStore() cloud115.CloudTreeStore {
	if a == nil {
		return nil
	}
	if a.treeStore != nil {
		return a.treeStore
	}
	if a.client != nil {
		return a.client.TreeStore()
	}
	return nil
}

var (
	_ chain.CloudProgressTransferExecutor = (*cloudExecAdapter)(nil)
	_ chain.CloudFolderEnsurer            = (*cloudExecAdapter)(nil)
	_ chain.CloudDirCleaner               = (*cloudExecAdapter)(nil)
)

func (a *cloudExecAdapter) EnsureCloudFolder(ctx context.Context, storageSlug string, cloudDir string) error {
	if err := domain.AssertNotHTTPURL(cloudDir); err != nil {
		return err
	}
	norm := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(cloudDir), "/"))
	if normalizeCloudStorageSlug(storageSlug) == "u139" {
		if a == nil || a.c139 == nil {
			return errors.New("cloud139.Client 未初始化")
		}
		_, err := a.c139.EnsureFolder(ctx, norm)
		return err
	}
	if a == nil || a.client == nil {
		return errors.New("cloud115.Client 未初始化")
	}
	_, err := a.client.EnsureFolder(ctx, norm)
	return err
}

func (a *cloudExecAdapter) UploadToCloud(ctx context.Context, storageSlug, localPath, targetCloudPath string) (*chain.CloudUploadResult, error) {
	return a.UploadToCloudWithOptions(ctx, storageSlug, localPath, targetCloudPath, chain.CloudUploadOptions{})
}

func (a *cloudExecAdapter) UploadToCloudWithOptions(ctx context.Context, storageSlug, localPath, targetCloudPath string, opts chain.CloudUploadOptions) (*chain.CloudUploadResult, error) {
	if err := domain.AssertNotHTTPURL(targetCloudPath); err != nil {
		return nil, err
	}
	norm := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(targetCloudPath), "/"))
	cloudDir := path.Dir(norm)
	baseName := path.Base(norm)

	if normalizeCloudStorageSlug(storageSlug) == "u139" {
		if a == nil || a.c139 == nil {
			return nil, errors.New("cloud139.Client 未初始化")
		}
		dirItem, err := a.c139.EnsureFolder(ctx, cloudDir)
		if err != nil {
			return nil, err
		}
		var cb func(cloud139.UploadProgress)
		if opts.OnProgress != nil {
			cb = func(ev cloud139.UploadProgress) {
				opts.OnProgress(chain.UploadProgressSnapshot{
					Stage:            ev.Stage,
					UploadedBytes:    ev.UploadedBytes,
					TotalBytes:       ev.TotalBytes,
					Percent:          ev.Percent,
					SpeedBytesPerSec: ev.SpeedBytesPerSec,
					ETASeconds:       ev.ETASeconds,
					PartNumber:       ev.PartNumber,
					TotalParts:       ev.TotalParts,
				})
			}
		}
		res, err := a.c139.UploadWithOptions(ctx, *dirItem, localPath, baseName, cloud139.UploadOptions{
			RapidOnly:       opts.RapidOnly,
			OnProgressEvent: cb,
		})
		if err != nil {
			return nil, err
		}
		if res.NeedUpload {
			return &chain.CloudUploadResult{
				CloudPath:  norm,
				FileSize:   res.FileSize,
				SHA1:       res.FileSHA256,
				Rapid:      false,
				NeedUpload: true,
			}, nil
		}
		item := res.Item
		if item == nil {
			return nil, errors.New("cloud139 上传未返回文件元数据")
		}
		finalPath := strings.TrimSpace(item.Path)
		if finalPath == "" {
			finalPath = norm
		}
		return &chain.CloudUploadResult{
			RemoteFileID: item.FileID,
			CloudPath:    finalPath,
			FileSize:     item.Size,
			SHA1:         res.FileSHA256,
			Rapid:        res.Rapid,
		}, nil
	}

	if a == nil || a.client == nil {
		return nil, errors.New("cloud115.Client 未初始化")
	}
	dirItem, err := a.client.EnsureFolder(ctx, cloudDir)
	if err != nil {
		return nil, err
	}
	var cb func(cloud115.UploadProgress)
	if opts.OnProgress != nil {
		cb = func(ev cloud115.UploadProgress) {
			opts.OnProgress(chain.UploadProgressSnapshot{
				Stage:            ev.Stage,
				UploadedBytes:    ev.UploadedBytes,
				TotalBytes:       ev.TotalBytes,
				Percent:          ev.Percent,
				SpeedBytesPerSec: ev.SpeedBytesPerSec,
				ETASeconds:       ev.ETASeconds,
				PartNumber:       ev.PartNumber,
				TotalParts:       ev.TotalParts,
			})
		}
	}
	res, err := a.client.UploadWithOptions(ctx, *dirItem, localPath, baseName, cloud115.UploadOptions{
		RapidOnly:       opts.RapidOnly,
		OnProgressEvent: cb,
	})
	if err != nil {
		return nil, err
	}
	if res.NeedUpload {
		return &chain.CloudUploadResult{
			CloudPath:  norm,
			FileSize:   res.FileSize,
			SHA1:       res.FileSHA1,
			Rapid:      false,
			NeedUpload: true,
		}, nil
	}
	item := res.Item
	if item == nil {
		return nil, errors.New("cloud115 上传未返回文件元数据")
	}
	finalPath := strings.TrimSpace(item.Path)
	if finalPath == "" {
		finalPath = norm
	}
	return &chain.CloudUploadResult{
		RemoteFileID: item.FileID,
		PickCode:     item.PickCode,
		CloudPath:    finalPath,
		FileSize:     item.Size,
		SHA1:         item.SHA1,
		Rapid:        res.Rapid,
	}, nil
}

func looksLikeCloudDirName(name string) bool {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return false
	}
	ext := strings.ToLower(path.Ext(trimmed))
	if ext == "" {
		return true
	}
	switch ext {
	case ".mkv", ".mp4", ".avi", ".rmvb", ".wmv", ".mov", ".flv", ".ts", ".m2ts", ".iso", ".webm", ".m4v", ".mpg", ".mpeg",
		".srt", ".ass", ".ssa", ".sub", ".idx", ".sup", ".vtt", ".smi", ".nfo", ".jpg", ".jpeg", ".png", ".webp", ".strm", ".txt", ".json", ".xml":
		return false
	default:
		// 诸如 "Movie.2025.2160p.BluRay" 等点分目录名不含常见文件扩展名
		return true
	}
}

func (a *cloudExecAdapter) RenameCloudFile(ctx context.Context, storageSlug, remoteFileID, newFileName string) error {
	if normalizeCloudStorageSlug(storageSlug) == "u139" {
		if a == nil || a.c139 == nil {
			return errors.New("cloud139.Client 未初始化")
		}
		// 新版个人云文件与目录统一走 /file/update；旧版个人云区分 content 与 catalog，
		// 优先按目标名特征推断目录标识，失败且非上下文取消/鉴权/网络类错误时按另一类型回退一次。
		guessDir := looksLikeCloudDirName(newFileName)
		err := a.c139.Rename(ctx, remoteFileID, newFileName, guessDir)
		if err == nil || ctx.Err() != nil {
			return err
		}
		var ce *cloud139.CloudError
		if errors.As(err, &ce) && (ce.Kind == "auth" || ce.Kind == "rate_limit" || ce.Kind == "network") {
			return err
		}
		if fallbackErr := a.c139.Rename(ctx, remoteFileID, newFileName, !guessDir); fallbackErr == nil {
			return nil
		}
		return err
	}
	if a == nil || a.client == nil {
		return errors.New("cloud115.Client 未初始化")
	}
	return a.client.Rename(ctx, remoteFileID, newFileName)
}

func (a *cloudExecAdapter) MoveCloudFile(ctx context.Context, storageSlug, remoteFileID, targetCloudDir string) (*chain.CloudUploadResult, error) {
	if err := domain.AssertNotHTTPURL(targetCloudDir); err != nil {
		return nil, err
	}
	normDir := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(targetCloudDir), "/"))
	if normalizeCloudStorageSlug(storageSlug) == "u139" {
		if a == nil || a.c139 == nil {
			return nil, errors.New("cloud139.Client 未初始化")
		}
		dirItem, err := a.c139.EnsureFolder(ctx, normDir)
		if err != nil {
			return nil, err
		}
		if err := a.c139.Move(ctx, []string{remoteFileID}, dirItem.FileID); err != nil {
			return nil, err
		}
		res := &chain.CloudUploadResult{
			RemoteFileID: remoteFileID,
		}
		// D1-04(d)：u139 云端移动后与 115 对齐，同步单点刷新或失效 cloud_file_cache，防止前端/后续查询命中陈旧旧路径
		var matchedItem *cloud139.FileItem
		if entries, lerr := a.c139.ListDir(ctx, dirItem.FileID, normDir); lerr == nil {
			for i := range entries {
				if strings.TrimSpace(entries[i].FileID) == strings.TrimSpace(remoteFileID) {
					matchedItem = &entries[i]
					break
				}
			}
		}
		if matchedItem != nil {
			res.FileSize = matchedItem.Size
			res.SHA1 = matchedItem.SHA256
			if strings.TrimSpace(matchedItem.Path) != "" {
				res.CloudPath = path.Clean("/" + strings.TrimLeft(strings.TrimSpace(matchedItem.Path), "/"))
			} else if strings.TrimSpace(matchedItem.Name) != "" {
				res.CloudPath = path.Join(normDir, strings.TrimSpace(matchedItem.Name))
			}
		}
		if ts := a.resolveTreeStore(); ts != nil {
			if matchedItem != nil && res.CloudPath != "" {
				_ = ts.UpsertNode(ctx, cloud115.CloudTreeNode{
					StorageSlug:  "u139",
					RemoteFileID: remoteFileID,
					ParentCID:    dirItem.FileID,
					CloudPath:    res.CloudPath,
					SHA1:         res.SHA1,
					FileSize:     res.FileSize,
					IsDir:        matchedItem.IsDir,
					UpdatedAt:    time.Now().UTC(),
				})
			} else {
				// 无法即时定位移动后文件名时兜底失效旧节点缓存，防止陈旧路径滞留
				_ = ts.DeleteNode(ctx, "u139", remoteFileID)
			}
		}
		return res, nil
	}
	if a == nil || a.client == nil {
		return nil, errors.New("cloud115.Client 未初始化")
	}
	dirItem, err := a.client.EnsureFolder(ctx, normDir)
	if err != nil {
		return nil, err
	}
	if err := a.client.Move(ctx, []string{remoteFileID}, dirItem.FileID); err != nil {
		return nil, err
	}
	res := &chain.CloudUploadResult{
		RemoteFileID: remoteFileID,
	}
	if info, ierr := a.client.GetInfoByID(ctx, domain.QoSP1Transfer, remoteFileID); ierr == nil && info != nil {
		res.PickCode = info.PickCode
		res.SHA1 = info.SHA1
		if sz := parseOfflineAnyInt64(info.SizeByte); sz > 0 {
			res.FileSize = sz
		} else if sz := parseOfflineAnyInt64(info.Size); sz > 0 {
			res.FileSize = sz
		}
		if strings.TrimSpace(info.FileName) != "" {
			res.CloudPath = path.Join(normDir, strings.TrimSpace(info.FileName))
		}
		// 移动成功后单点刷新 cloud_file_cache 至最终媒体库路径（零全盘扫树）
		if ts := a.resolveTreeStore(); ts != nil && res.CloudPath != "" {
			_ = ts.UpsertNode(ctx, cloud115.CloudTreeNode{
				StorageSlug:  "u115",
				RemoteFileID: remoteFileID,
				ParentCID:    dirItem.FileID,
				PickCode:     res.PickCode,
				CloudPath:    res.CloudPath,
				SHA1:         res.SHA1,
				FileSize:     res.FileSize,
				IsDir:        info.FileCategory.String() == "0",
				UpdatedAt:    time.Now().UTC(),
			})
		}
	}
	return res, nil
}

func (a *cloudExecAdapter) StatCloudPath(ctx context.Context, storageSlug, cloudPath string) (*chain.CloudFileStat, error) {
	if err := domain.AssertNotHTTPURL(cloudPath); err != nil {
		return nil, err
	}
	norm := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(cloudPath), "/"))
	if normalizeCloudStorageSlug(storageSlug) == "u139" {
		if a == nil || a.c139 == nil {
			return nil, errors.New("cloud139.Client 未初始化")
		}
		item, err := a.c139.GetItemStrict(ctx, norm)
		if err != nil || item == nil {
			return nil, err
		}
		stat := &chain.CloudFileStat{
			RemoteFileID: item.FileID,
			Size:         item.Size,
			ModifyTime:   item.ModifyTime,
			IsDir:        item.IsDir,
		}
		if item.IsDir && item.FileID != "" {
			stat.Size, stat.ModifyTime = a.calcCloud139DirStat(ctx, item.FileID, norm, item.ModifyTime)
		}
		return stat, nil
	}
	if a == nil || a.client == nil {
		return nil, errors.New("cloud115.Client 未初始化")
	}
	item, err := a.client.GetItemStrict(ctx, norm)
	if err != nil || item == nil {
		return nil, err
	}
	stat := &chain.CloudFileStat{
		RemoteFileID: item.FileID,
		Size:         item.Size,
		ModifyTime:   item.ModifyTime,
		IsDir:        item.IsDir,
	}
	if item.IsDir && item.FileID != "" {
		stat.Size, stat.ModifyTime = a.calcCloudDirStat(ctx, item.FileID, norm, item.ModifyTime)
	}
	return stat, nil
}

func (a *cloudExecAdapter) calcCloud139DirStat(ctx context.Context, dirID, dirPath string, fallbackMod int64) (int64, int64) {
	var totalSize int64
	latestMod := fallbackMod
	type dirNode struct {
		id   string
		path string
	}
	queue := []dirNode{{id: dirID, path: dirPath}}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		children, err := a.c139.ListDir(ctx, cur.id, cur.path)
		if err != nil {
			continue
		}
		for _, ch := range children {
			if ch.ModifyTime > latestMod {
				latestMod = ch.ModifyTime
			}
			if ch.IsDir && ch.FileID != "" {
				queue = append(queue, dirNode{id: ch.FileID, path: ch.Path})
			} else {
				totalSize += ch.Size
			}
		}
	}
	return totalSize, latestMod
}

func (a *cloudExecAdapter) calcCloudDirStat(ctx context.Context, dirID, dirPath string, fallbackMod int64) (int64, int64) {
	var totalSize int64
	latestMod := fallbackMod
	type dirNode struct {
		cid  string
		path string
	}
	queue := []dirNode{{cid: dirID, path: dirPath}}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		children, err := a.client.ListDir(ctx, domain.QoSP1Transfer, cur.cid, cur.path)
		if err != nil {
			continue
		}
		for _, ch := range children {
			if ch.ModifyTime > latestMod {
				latestMod = ch.ModifyTime
			}
			if ch.IsDir && ch.FileID != "" {
				queue = append(queue, dirNode{cid: ch.FileID, path: ch.Path})
			} else {
				totalSize += ch.Size
			}
		}
	}
	return totalSize, latestMod
}

func (a *cloudExecAdapter) ListCloudDir(ctx context.Context, storageSlug, cloudDirPath string) (string, []chain.CloudDirEntry, error) {
	if err := domain.AssertNotHTTPURL(cloudDirPath); err != nil {
		return "", nil, err
	}
	norm := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(cloudDirPath), "/"))
	if normalizeCloudStorageSlug(storageSlug) == "u139" {
		if a == nil || a.c139 == nil {
			return "", nil, errors.New("cloud139.Client 未初始化")
		}
		item, err := a.c139.GetItemStrict(ctx, norm)
		if err != nil || item == nil {
			return "", nil, err
		}
		if !item.IsDir {
			return "", nil, fmt.Errorf("cloud139 路径不是目录: %s", norm)
		}
		children, lerr := a.c139.ListDir(ctx, item.FileID, norm)
		if lerr != nil {
			return "", nil, lerr
		}
		out := make([]chain.CloudDirEntry, 0, len(children))
		for _, ch := range children {
			out = append(out, chain.CloudDirEntry{
				Name:         ch.Name,
				Path:         ch.Path,
				RemoteFileID: ch.FileID,
				IsDir:        ch.IsDir,
			})
		}
		return item.FileID, out, nil
	}
	if a == nil || a.client == nil {
		return "", nil, errors.New("cloud115.Client 未初始化")
	}
	item, err := a.client.GetItemStrict(ctx, norm)
	if err != nil || item == nil {
		return "", nil, err
	}
	if !item.IsDir {
		return "", nil, fmt.Errorf("cloud115 路径不是目录: %s", norm)
	}
	children, lerr := a.client.ListDir(ctx, domain.QoSP1Transfer, item.FileID, norm)
	if lerr != nil {
		return "", nil, lerr
	}
	out := make([]chain.CloudDirEntry, 0, len(children))
	for _, ch := range children {
		out = append(out, chain.CloudDirEntry{
			Name:         ch.Name,
			Path:         ch.Path,
			RemoteFileID: ch.FileID,
			IsDir:        ch.IsDir,
		})
	}
	return item.FileID, out, nil
}

func isCloudTransferNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, cloud115.ErrNotFound) || errors.Is(err, cloud139.ErrNotFound) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "code=430004") ||
		strings.Contains(low, "code=50003") ||
		strings.Contains(low, "code=990009") ||
		strings.Contains(low, "不存在") ||
		strings.Contains(low, "not found")
}

// DeleteCloudFile 按 Fail-Closed 铁律清理洗版/重整替旧的旧云端目标（防线 1 V-3）：
// 1. 检查是否存在指向同 (storage_slug, remote_file_id) 且云端路径不同的其他活跃 strm_record 引用；
// 2. 传入 cloudPath 时无论 u115 或 u139 均强制先调 GetItemStrict(cloudPath) 核验存在性与 FileID 归属；
// 3. 旧路径已移走返回 NotFound 时安全幂等返回 nil（严禁按旧 remoteFileID 误删已迁移文件）；非 NotFound 错误直接 Fail-Closed 返回。
func (a *cloudExecAdapter) DeleteCloudFile(ctx context.Context, storageSlug, remoteFileID, cloudPath string, isDir bool) error {
	slug := normalizeCloudStorageSlug(storageSlug)
	if slug == "" {
		slug = "u115"
	}
	fid := strings.TrimSpace(remoteFileID)
	normTarget := normalizeAuditCloudPath(cloudPath)

	if fid != "" && a != nil && a.database != nil {
		if recs, err := a.database.ListStrmsByRemoteFileID(ctx, slug, fid); err == nil && len(recs) > 0 {
			for _, rec := range recs {
				if strings.TrimSpace(rec.ShareCode) != "" {
					continue
				}
				recCloud := normalizeAuditCloudPath(rec.CloudPath)
				if normTarget != "" && recCloud != "" && recCloud != normTarget {
					return fmt.Errorf("云端文件 %s 已被新路径 %s 引用，拒绝按旧路径 %s 误删", fid, rec.CloudPath, cloudPath)
				}
			}
		}
	}

	cleanupTreeCache := func(targetSlug, targetFID, targetCloud string, targetIsDir bool) {
		if ts := a.resolveTreeStore(); ts != nil {
			if targetIsDir && strings.TrimSpace(targetCloud) != "" {
				if sub, ok := ts.(interface {
					DeleteSubtree(context.Context, string, string) error
				}); ok {
					_ = sub.DeleteSubtree(ctx, targetSlug, path.Clean("/"+strings.TrimLeft(strings.TrimSpace(targetCloud), "/")))
				}
			}
			if a.database != nil && strings.TrimSpace(targetCloud) != "" {
				_ = a.database.DeleteCloudFileCacheIfPathMatches(ctx, targetSlug, targetFID, targetCloud)
			} else {
				_ = ts.DeleteNode(ctx, targetSlug, targetFID)
			}
		}
	}

	if slug == "u139" {
		if a == nil || a.c139 == nil {
			return errors.New("cloud139.Client 未初始化")
		}
		if normTarget != "" {
			item, err := a.c139.GetItemStrict(ctx, normTarget)
			if err != nil {
				if isCloudTransferNotFoundErr(err) {
					return nil
				}
				return err
			}
			if item == nil {
				return nil
			}
			if fid != "" && strings.TrimSpace(item.FileID) != "" && strings.TrimSpace(item.FileID) != fid {
				return fmt.Errorf("移动云盘旧路径 %s 当前文件 ID(%s) 与期望(%s) 不一致，已拒绝删除", normTarget, item.FileID, fid)
			}
			if strings.TrimSpace(item.FileID) != "" {
				fid = strings.TrimSpace(item.FileID)
			}
			isDir = item.IsDir
		}
		if fid == "" {
			return nil
		}
		if err := a.c139.Trash(ctx, []string{fid}, isDir); err != nil && !isCloudTransferNotFoundErr(err) {
			return err
		}
		cleanupTreeCache("u139", fid, cloudPath, isDir)
		return nil
	}

	if a == nil || a.client == nil {
		return errors.New("cloud115.Client 未初始化")
	}
	if normTarget != "" {
		item, err := a.client.GetItemStrict(ctx, normTarget)
		if err != nil {
			if isCloudTransferNotFoundErr(err) {
				return nil
			}
			return err
		}
		if item == nil {
			return nil
		}
		if fid != "" && strings.TrimSpace(item.FileID) != "" && strings.TrimSpace(item.FileID) != fid {
			return fmt.Errorf("115 旧路径 %s 当前文件 ID(%s) 与期望(%s) 不一致，已拒绝删除", normTarget, item.FileID, fid)
		}
		if err := a.client.Delete(ctx, *item); err != nil && !isCloudTransferNotFoundErr(err) {
			return err
		}
		delID := strings.TrimSpace(item.FileID)
		if delID == "" {
			delID = fid
		}
		cleanupTreeCache("u115", delID, cloudPath, item.IsDir)
		return nil
	}
	if fid == "" {
		return nil
	}
	if err := a.client.Delete(ctx, cloud115.FileItem{
		Storage: "u115",
		FileID:  fid,
		Path:    cloudPath,
		IsDir:   isDir,
	}); err != nil && !isCloudTransferNotFoundErr(err) {
		return err
	}
	cleanupTreeCache("u115", fid, cloudPath, isDir)
	return nil
}

var _ chain.CloudOverwriteHelper = (*cloudExecAdapter)(nil)

// ==================== 5. Directories 动态配置解析 ====================

type resolvedDirectoryPolicy struct {
	DestStorage    string
	DestRoot       string
	SourceRoot     string
	Mode           chain.TransferMode
	DeleteSource   bool
	Scraping       bool
	OverwriteMode  string
	UseTypeFolder  bool
	UseCatFolder   bool
	HasFolderFlags bool
}

func parseDirectoryBoolField(entry map[string]any, key string, defaultVal bool) bool {
	if entry == nil {
		return defaultVal
	}
	raw, exists := entry[key]
	if !exists || raw == nil {
		return defaultVal
	}
	switch v := raw.(type) {
	case bool:
		return v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "yes", "on":
			return true
		case "false", "0", "no", "off":
			return false
		}
	case float64:
		return v != 0
	case int:
		return v != 0
	}
	return defaultVal
}

func normalizeDefaultTransferType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "move", "copy", "link", "hardlink", "softlink", "symlink":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return ""
	}
}

func resolveEnvDefaultTransferType(ctx context.Context, database *db.DB) string {
	if database != nil {
		for _, key := range []string{"Env:TRANSFER_TYPE", "TRANSFER_TYPE"} {
			if raw, ok, err := database.GetConfig(ctx, key); err == nil && ok && raw != nil {
				if norm := normalizeDefaultTransferType(fmt.Sprint(raw)); norm != "" {
					return norm
				}
			}
		}
	}
	return normalizeDefaultTransferType(os.Getenv("TRANSFER_TYPE"))
}

func transferModeFromType(transferType string, fallback chain.TransferMode) chain.TransferMode {
	switch strings.ToLower(strings.TrimSpace(transferType)) {
	case "copy":
		return chain.TransferModeLocalCopy
	case "move":
		return chain.TransferModeLocalMove
	case "softlink", "symlink":
		return chain.TransferModeLocalSoftlink
	case "link", "hardlink":
		return chain.TransferModeLocalLink
	default:
		return fallback
	}
}

func parseDirectoryEntryPolicy(entry map[string]any, fallbackRoot string) resolvedDirectoryPolicy {
	return parseDirectoryEntryPolicyWithDefault(entry, fallbackRoot, resolveEnvDefaultTransferType(context.Background(), nil))
}

func parseDirectoryEntryPolicyWithDefault(entry map[string]any, fallbackRoot, defaultTransferType string) resolvedDirectoryPolicy {
	destStorage := normalizeCloudStorageSlug(firstMapString(entry, "library_storage", "dir_dest_storage"))
	if destStorage == "" {
		destStorage = "local"
	}
	destRoot := strings.TrimSpace(firstMapString(entry, "library_path", "dir_dest_path"))
	if destRoot == "" && destStorage == "local" {
		destRoot = fallbackRoot
	}
	sourceRoot := strings.TrimSpace(firstMapString(entry, "download_path", "dir_src_path"))
	transferType := strings.ToLower(strings.TrimSpace(firstMapString(entry, "transfer_type", "dir_transfer_type")))
	if transferType == "" {
		transferType = defaultTransferType
	}
	overwriteMode := strings.ToLower(strings.TrimSpace(firstMapString(entry, "overwrite_mode")))

	var mode chain.TransferMode
	deleteSource := false
	if isCloudStorageLabel(destStorage) {
		mode = chain.TransferModeLocalUpload115
		deleteSource = transferType == "move"
	} else {
		mode = transferModeFromType(transferType, chain.TransferModeLocalLink)
	}

	useType := false
	useCat := true
	hasFlags := false
	if v, exists := entry["library_type_folder"]; exists {
		if b, isB := v.(bool); isB {
			useType = b
			hasFlags = true
		}
	}
	if v, exists := entry["library_category_folder"]; exists {
		if b, isB := v.(bool); isB {
			useCat = b
			hasFlags = true
		}
	}
	scraping := parseDirectoryBoolField(entry, "scraping", true)
	return resolvedDirectoryPolicy{
		DestStorage:    destStorage,
		DestRoot:       destRoot,
		SourceRoot:     sourceRoot,
		Mode:           mode,
		DeleteSource:   deleteSource,
		Scraping:       scraping,
		OverwriteMode:  overwriteMode,
		UseTypeFolder:  useType,
		UseCatFolder:   useCat,
		HasFolderFlags: hasFlags,
	}
}

func toIntDirectoryPriority(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	}
	return 0
}

// resolveDirectoryRuleForSource 根据下载源路径按最长 download_path 前缀优先匹配 Directories 规则（精确子目录优先于父目录）。
func resolveDirectoryRuleForSource(ctx context.Context, database *db.DB, srcPath, fallbackLocalRoot string) resolvedDirectoryPolicy {
	return resolveDirectoryRuleForMediaSource(ctx, database, srcPath, "", "", fallbackLocalRoot)
}

func directoryRuleMatchesMedia(m map[string]any, mediaType domain.MediaType, mediaCategory string) (ok bool, specScore int) {
	ruleType := strings.TrimSpace(firstMapString(m, "media_type"))
	ruleCat := strings.TrimSpace(firstMapString(m, "media_category"))
	mt := strings.TrimSpace(string(mediaType))
	mc := strings.TrimSpace(mediaCategory)

	if ruleType != "" {
		if mt != "" {
			normRule := domain.NormalizeMediaType(ruleType)
			normMT := domain.NormalizeMediaType(mt)
			matched := false
			if normRule != domain.MediaTypeUnknown && normMT != domain.MediaTypeUnknown {
				matched = normRule == normMT
			} else {
				matched = strings.EqualFold(ruleType, mt)
			}
			if !matched {
				return false, 0
			}
			specScore += 2
		}
	}
	if ruleCat != "" {
		if mc != "" && !strings.EqualFold(ruleCat, mc) {
			return false, 0
		}
		if mc != "" {
			specScore += 4
		}
	}
	return true, specScore
}

// resolveDirectoryRuleForMediaSource 综合 download_path 最长前缀与 media_type / media_category 精确匹配 Directories 规则。
// 当多条规则共享同一 download_path（如日番/国漫/欧美漫共用 /media/Raw/Anime，或 BT-Anime/BT-Movie 共用 /Seed/BT）时，
// 优先命中媒体类型与二级分类匹配的规则，杜绝全落入 priority=0 第一条目录。
func resolveDirectoryRuleForMediaSource(ctx context.Context, database *db.DB, srcPath string, mediaType domain.MediaType, mediaCategory, fallbackLocalRoot string) resolvedDirectoryPolicy {
	defaultMode, defaultStorage, defaultOverwrite, defaultDeleteSource := resolveTransferPolicyDetailForDest(ctx, database, fallbackLocalRoot)
	useType, useCat := resolveDirFolderFlagsFromDB(ctx, database)
	fallback := resolvedDirectoryPolicy{
		DestStorage:    defaultStorage,
		DestRoot:       fallbackLocalRoot,
		Mode:           defaultMode,
		DeleteSource:   defaultDeleteSource,
		OverwriteMode:  defaultOverwrite,
		UseTypeFolder:  useType,
		UseCatFolder:   useCat,
		HasFolderFlags: true,
	}
	if database == nil {
		return fallback
	}
	raw, ok, err := database.GetConfig(ctx, "Directories")
	if err != nil || !ok || raw == nil {
		return fallback
	}
	arr, ok := raw.([]any)
	if !ok {
		return fallback
	}
	cleanSrc := filepath.Clean(strings.TrimSpace(srcPath))
	if cleanSrc == "" || cleanSrc == "." {
		return fallback
	}

	var (
		bestEntry map[string]any
		bestLen   = -1
		bestSpec  = -1
		bestPrio  = 0

		mediaFallbackEntry map[string]any
		mediaFallbackSpec  = -1
		mediaFallbackPrio  = 0

		genericFallbackEntry map[string]any
		genericFallbackPrio  = 0
	)
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if en, exists := m["enabled"]; exists {
			if b, isB := en.(bool); isB && !b {
				continue
			}
		}
		if !domain.IsDirectoryRuleEnabledForTransfer(firstMapString(m, "monitor_type")) {
			continue
		}
		mediaOK, spec := directoryRuleMatchesMedia(m, mediaType, mediaCategory)
		if !mediaOK {
			continue
		}
		prio := toIntDirectoryPriority(m["priority"])
		if spec > 0 {
			if mediaFallbackEntry == nil || spec > mediaFallbackSpec || (spec == mediaFallbackSpec && prio < mediaFallbackPrio) {
				mediaFallbackEntry = m
				mediaFallbackSpec = spec
				mediaFallbackPrio = prio
			}
		}

		dlRaw := strings.TrimSpace(firstMapString(m, "download_path", "dir_src_path"))
		if dlRaw == "" {
			if genericFallbackEntry == nil || prio < genericFallbackPrio {
				genericFallbackEntry = m
				genericFallbackPrio = prio
			}
			continue
		}
		cleanDL := filepath.Clean(dlRaw)
		if cleanDL == "" || cleanDL == "." {
			continue
		}
		matched := cleanSrc == cleanDL || (cleanDL == "/" && strings.HasPrefix(cleanSrc, "/")) || strings.HasPrefix(cleanSrc, cleanDL+string(filepath.Separator))
		if !matched {
			continue
		}
		if len(cleanDL) > bestLen ||
			(len(cleanDL) == bestLen && spec > bestSpec) ||
			(len(cleanDL) == bestLen && spec == bestSpec && prio < bestPrio) {
			bestEntry = m
			bestLen = len(cleanDL)
			bestSpec = spec
			bestPrio = prio
		}
	}
	if bestEntry == nil {
		bestEntry = mediaFallbackEntry
	}
	if bestEntry == nil {
		bestEntry = genericFallbackEntry
	}
	if bestEntry == nil {
		return fallback
	}
	pol := parseDirectoryEntryPolicyWithDefault(bestEntry, fallbackLocalRoot, resolveEnvDefaultTransferType(ctx, database))
	if !pol.HasFolderFlags {
		pol.UseTypeFolder = useType
		pol.UseCatFolder = useCat
		pol.HasFolderFlags = true
	}
	return pol
}

// resolveDownloadDirForMedia 按媒体类型与二级分类从 Directories 中解析最匹配的 download_path（供订阅/搜索未指定 save_path 时回填）。
func resolveDownloadDirForMedia(ctx context.Context, database *db.DB, mediaType domain.MediaType, mediaCategory string) string {
	if database == nil {
		return ""
	}
	raw, ok, err := database.GetConfig(ctx, "Directories")
	if err != nil || !ok || raw == nil {
		return ""
	}
	arr, ok := raw.([]any)
	if !ok {
		return ""
	}
	var (
		bestPath string
		bestSpec = -1
		bestPrio = 0
	)
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if en, exists := m["enabled"]; exists {
			if b, isB := en.(bool); isB && !b {
				continue
			}
		}
		if !domain.IsDownloaderMonitorType(firstMapString(m, "monitor_type")) {
			continue
		}
		dlPath := strings.TrimSpace(firstMapString(m, "download_path", "dir_src_path"))
		if dlPath == "" {
			continue
		}
		mediaOK, spec := directoryRuleMatchesMedia(m, mediaType, mediaCategory)
		if !mediaOK {
			continue
		}
		prio := toIntDirectoryPriority(m["priority"])
		if bestPath == "" || spec > bestSpec || (spec == bestSpec && prio < bestPrio) {
			bestPath = dlPath
			bestSpec = spec
			bestPrio = prio
		}
	}
	return bestPath
}

// resolveLocalLibraryRoot 动态读取 systemconfig("Directories") 解析默认本地媒体库 LocalRoot，
// 优先采用 library_path（首选本地存储条目），无配置回退 fallbackRoot（如 <CONFIG_DIR>/media）。
func resolveLocalLibraryRoot(ctx context.Context, database *db.DB, fallbackRoot string) string {
	if database != nil {
		if raw, ok, err := database.GetConfig(ctx, "Directories"); err == nil && ok && raw != nil {
			if p := extractLibraryPathFromDirectories(raw); p != "" {
				return p
			}
		}
	}
	return fallbackRoot
}

func extractLibraryPathFromDirectories(raw any) string {
	switch v := raw.(type) {
	case []any:
		var firstAny string
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			lp := strings.TrimSpace(firstMapString(m, "library_path", "dir_dest_path"))
			if lp == "" {
				continue
			}
			if firstAny == "" {
				firstAny = lp
			}
			storage := strings.ToLower(strings.TrimSpace(firstMapString(m, "library_storage", "dir_dest_storage")))
			if storage == "" || storage == "local" {
				return lp
			}
		}
		return firstAny
	case map[string]any:
		return strings.TrimSpace(firstMapString(v, "library_path", "dir_dest_path"))
	}
	return ""
}

func resolveDefaultTransferPolicy(ctx context.Context, database *db.DB) (chain.TransferMode, string) {
	mode, destStorage, _ := resolveTransferPolicyForDest(ctx, database, "")
	return mode, destStorage
}

func resolveTransferPolicyForDest(ctx context.Context, database *db.DB, destRoot string) (chain.TransferMode, string, string) {
	mode, storage, overwrite, _ := resolveTransferPolicyDetailForDest(ctx, database, destRoot)
	return mode, storage, overwrite
}

func resolveTransferPolicyDetailForDest(ctx context.Context, database *db.DB, destRoot string) (chain.TransferMode, string, string, bool) {
	envDefaultType := resolveEnvDefaultTransferType(ctx, database)
	defaultMode := transferModeFromType(envDefaultType, chain.TransferModeLocalLink)
	if database == nil {
		return defaultMode, "local", "", false
	}
	raw, ok, err := database.GetConfig(ctx, "Directories")
	if err != nil || !ok || raw == nil {
		return defaultMode, "local", "", false
	}
	var entry map[string]any
	normDest := strings.TrimRight(strings.TrimSpace(destRoot), "/")
	switch v := raw.(type) {
	case []any:
		var first map[string]any
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if first == nil {
				first = m
			}
			lp := strings.TrimRight(strings.TrimSpace(firstMapString(m, "library_path", "dir_dest_path")), "/")
			if normDest != "" && lp == normDest {
				entry = m
				break
			}
		}
		if entry == nil {
			entry = first
		}
	case map[string]any:
		entry = v
	}
	if entry == nil {
		return defaultMode, "local", "", false
	}
	destStorage := normalizeCloudStorageSlug(firstMapString(entry, "library_storage", "dir_dest_storage"))
	transferType := strings.ToLower(strings.TrimSpace(firstMapString(entry, "transfer_type", "dir_transfer_type")))
	if transferType == "" {
		transferType = envDefaultType
	}
	overwriteMode := strings.ToLower(strings.TrimSpace(firstMapString(entry, "overwrite_mode")))
	if isCloudStorageLabel(destStorage) {
		return chain.TransferModeLocalUpload115, destStorage, overwriteMode, transferType == "move"
	}
	return transferModeFromType(transferType, defaultMode), "local", overwriteMode, false
}

// ==================== 6. JobTransfer 下载自动整理闭环 ====================

// maxCloudGuardAutoRetries 限制同一文件因 115 风控/限流失败后自动重新整理的最大重试次数，防止极端异常账号死循环。
const maxCloudGuardAutoRetries = 5

type transferCloudGuardChecker interface {
	TransferGuardStatus() (cooling bool, until time.Time, reason string)
}

type transferJobDeps struct {
	DB                *db.DB
	Config            *config.Manager
	Downloader        *downloader.MultiManager
	MediaChain        *chain.MediaChain
	Recognizer        domain.MediaRecognizer
	CategoryMatcher   *metainfo.CategoryMatcher
	TransferChain     *chain.TransferChain
	SubscribeChain    *chain.SubscribeChain
	SubscribeRepo     *chain.DBSubscribeRepository
	RenameHooks       domain.TransferRenameHookInvoker
	EpisodeRemapHooks domain.EpisodeRemapHookInvoker
	CloudGuardChecker transferCloudGuardChecker
	EventBus          interface{ WaitIdle(context.Context) error }
	DefaultMediaRoot  string
	Logger            interface {
		DebugContext(context.Context, string, ...any)
		InfoContext(context.Context, string, ...any)
		WarnContext(context.Context, string, ...any)
	}
}

func checkTransferCloudGuard(deps transferJobDeps) (cooling bool, until time.Time, reason string) {
	if deps.CloudGuardChecker == nil {
		return false, time.Time{}, ""
	}
	return deps.CloudGuardChecker.TransferGuardStatus()
}

// runTransferJob 执行完整的 JobTransfer 下载自动整理闭环：
// 1. 清理 6h 死种并记入 downloadfailure；
// 2. 扫描各下载器已完成待整理种子，按 transferhistory.download_hash 查重跳过已整理种子；
// 3. MapToLocal 定位单文件或文件夹内全部视频文件；
// 4. MediaChain.Recognize + CategoryMatcher 二级分类 + RenderRenamePath 算出规范 MediaRelPath；
// 5. 从 ActiveLeasesSnapshot 按 download_hash 反查订阅上下文（未命中则按识别出的 TMDBID/Season/Episodes 回填）；
// 6. 调用 TransferChain.Execute 真实执行整理、探头落库、写历史并广播 EventTransferComplete 触发订阅回消。
func runTransferJob(ctx context.Context, deps transferJobDeps, report scheduler.ProgressReporter) error {
	// Step 1: 清理 6h 停滞死种并拉黑至 downloadfailure
	reapedCount := 0
	if deps.SubscribeChain != nil {
		if reaped, err := deps.SubscribeChain.ReapStalledDownloads(ctx); err != nil && deps.Logger != nil {
			deps.Logger.WarnContext(ctx, "自动整理巡检清理死种告警", "error", err.Error())
		} else if len(reaped) > 0 {
			reapedCount = len(reaped)
			if deps.Logger != nil {
				deps.Logger.InfoContext(ctx, fmt.Sprintf("自动整理巡检已清理 %d 个停滞死种", reapedCount), "count", reapedCount)
			}
		}
	}

	if deps.Downloader == nil || deps.TransferChain == nil {
		scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
			Changed: reapedCount > 0,
			Summary: "未配置可用下载器，跳过自动整理",
			Metrics: map[string]any{"reaped": reapedCount, "count": 0},
		})
		if report != nil {
			report(100, "下载文件整理巡检完成", nil)
		}
		return nil
	}

	// 动态刷新本地媒体库根目录、默认整理策略、整理屏蔽词与下载器标签过滤策略（确保修改配置后零重启生效）
	localRoot := deps.DefaultMediaRoot
	if deps.DB != nil {
		loadDownloaderTagPoliciesFromDB(ctx, deps.DB, deps.Config, deps.Downloader, deps.Logger)
		curProj := deps.TransferChain.Projector()
		localRoot = resolveLocalLibraryRoot(ctx, deps.DB, deps.DefaultMediaRoot)
		if localRoot != "" && localRoot != curProj.LocalRoot {
			curProj.LocalRoot = localRoot
			deps.TransferChain.SetProjector(curProj)
		}
	}
	excludeMatcher := chain.LoadTransferExcludeMatcher(ctx, deps.DB, asSlogLogger(deps.Logger))

	// 快照当前活跃在途租约，按 download_hash 建索引供精准反查 SubscribeID / Season / Episodes / VersionID
	leasesByHash := make(map[string][]chain.InFlightEpisodeLease)
	if deps.SubscribeChain != nil {
		for _, l := range deps.SubscribeChain.ActiveLeasesSnapshot() {
			h := strings.ToLower(strings.TrimSpace(l.DownloadHash))
			if h != "" {
				leasesByHash[h] = append(leasesByHash[h], l)
			}
		}
	}

	type pendingTorrent struct {
		dlName string
		tor    downloader.TorrentItem
	}
	var queue []pendingTorrent
	for _, dlName := range deps.Downloader.ListNames() {
		items, err := deps.Downloader.ListTransferableTorrents(ctx, dlName)
		if err != nil {
			if deps.Logger != nil {
				deps.Logger.WarnContext(ctx, "扫描下载器待整理种子失败", "downloader", dlName, "error", err.Error())
			}
			continue
		}
		for _, tor := range items {
			queue = append(queue, pendingTorrent{dlName: dlName, tor: tor})
		}
	}

	if len(queue) > 0 && deps.Logger != nil {
		deps.Logger.DebugContext(ctx, fmt.Sprintf("自动整理巡检扫描到 %d 个待整理种子", len(queue)),
			"pending_torrents", len(queue),
			"required_tags", deps.Downloader.RequiredTags(),
			"global_exclude_tags", deps.Downloader.GlobalExcludeTags(),
		)
	}

	var (
		transferredFilesAtomic atomic.Int64
		queuedFilesAtomic      atomic.Int64
		failedFilesAtomic      atomic.Int64
		guardDeferredAtomic    atomic.Int64
		guardRetriedAtomic     atomic.Int64
		completedTorrents      atomic.Int64
	)
	// 批量预加载全部待整理种子的 transferhistory 查重状态与 downloadhistory 映射（2N 次全表扫 -> 2 次批量索引查）
	var (
		batchTransferStates map[string]db.TransferHashState
		batchDownloadHist   map[string]db.DownloadHistoryRow
	)
	if len(queue) > 0 && deps.DB != nil {
		allHashes := make([]string, 0, len(queue))
		for _, it := range queue {
			if h := strings.ToLower(strings.TrimSpace(it.tor.Hash)); h != "" {
				allHashes = append(allHashes, h)
			}
		}
		if len(allHashes) > 0 {
			if stMap, err := deps.DB.BatchGetTransferHashStates(ctx, allHashes); err == nil {
				batchTransferStates = stMap
			}
			if hm, err := deps.DB.GetDownloadHistoryByHashes(ctx, allHashes); err == nil {
				batchDownloadHist = hm
			}
		}
	}
	// 跨种子内存正缓存：同批次相同 (type, tmdbid) 复用已刮削完整的 MediaInfo（绝不缓存 nil 失败结果）
	var boundMediaMu sync.RWMutex
	boundMediaCache := make(map[string]*domain.MediaInfo)
	// 同批次同步删种共享下载器全量种子内存快照，消除批量 move 删种时的 O(N×M) ListTorrents RPC 放大
	batchMoveSnapshot := chain.NewMoveCleanupSnapshot()
	transferThreads := resolveTransferThreads(ctx, deps.Config)

	processTorrent := func(item pendingTorrent) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		torHash := strings.ToLower(strings.TrimSpace(item.tor.Hash))

		// 若该种子当前仍有文件在 115 延迟秒传或后台分片上传队列中，跳过防定时巡检重复入队
		if torHash != "" && deps.TransferChain.HasActiveDownloadHash(torHash) {
			return nil
		}

		// Step 3: 按 download_hash 查重：
		// - 上下文取消与 115 风控/限流失败不视为永久致命失败：
		//   * 若存在仅因 115 风控失败的未完成文件且当前仍在风控冷却中 -> 安静跳过，等待风控结束自动拉起；
		//   * 若风控冷却已结束且未超重试上限 -> 自动放行重新整理（跳过该种子下已成功或致命失败的文件，并在成功后清理旧风控失败历史）；
		// - 单文件或整包已处理完的种子在 Step 4 直接补标跳过；
		// - 多文件种子若因服务重启仅部分集数已入库、其余集数曾处于后台排队态，则只跳过已处理文件并继续补齐剩余集数。
		var (
			hashState                db.TransferHashState
			hashHandled              bool
			hashSucceeded            bool
			hashHandledSrcs          map[string]struct{}
			isCloudGuardRetryTorrent bool
		)
		if torHash != "" && deps.DB != nil {
			if batchTransferStates != nil {
				hashState = batchTransferStates[torHash]
			} else {
				hashState, _ = deps.DB.GetTransferHashState(ctx, torHash)
			}
			hashHandled = hashState.Handled
			hashSucceeded = hashState.Succeeded
			hashHandledSrcs = hashState.HandledSrcs
			if hashState.HasPendingCloudGuard {
				if hashState.MaxCloudGuardFailCount >= maxCloudGuardAutoRetries {
					if deps.Logger != nil {
						deps.Logger.WarnContext(ctx, "种子因 115 风控自动重整已达最大重试上限，转为人工重新整理",
							"downloader", item.dlName,
							"hash", torHash,
							"name", item.tor.Name,
							"fail_count", hashState.MaxCloudGuardFailCount,
							"max_retries", maxCloudGuardAutoRetries,
						)
					}
					if !hashState.Succeeded && deps.SubscribeChain != nil {
						deps.SubscribeChain.ReleaseLeasesByHash(torHash)
					}
					return nil
				}
				if cooling, until, reason := checkTransferCloudGuard(deps); cooling {
					guardDeferredAtomic.Add(1)
					if deps.Logger != nil {
						deps.Logger.DebugContext(ctx, "115 风控冷却中，暂缓自动重整此前受阻种子",
							"downloader", item.dlName,
							"hash", torHash,
							"name", item.tor.Name,
							"cooldown_until", until.Format("15:04:05"),
							"reason", reason,
						)
					}
					return nil
				}
				isCloudGuardRetryTorrent = true
				guardRetriedAtomic.Add(1)
				if deps.Logger != nil {
					deps.Logger.InfoContext(ctx, fmt.Sprintf("115 风控冷却已结束，自动重新整理此前受阻种子：%s", item.tor.Name),
						"downloader", item.dlName,
						"hash", torHash,
						"name", item.tor.Name,
						"prev_fail_count", hashState.MaxCloudGuardFailCount,
					)
				}
			}
		}

		// 若 downloadhistory 存在该种子的历史记录，先读取副标题与已绑定的 TMDBID/类型/SubscribeID，协助 BDMV/DVD 多集与多碟精确识别
		var dlHistRow *db.DownloadHistoryRow
		if torHash != "" && deps.DB != nil {
			if batchDownloadHist != nil {
				if row, ok := batchDownloadHist[torHash]; ok {
					rCopy := row
					dlHistRow = &rCopy
				}
			} else if hm, herr := deps.DB.GetDownloadHistoryByHashes(ctx, []string{torHash}); herr == nil {
				if row, ok := hm[torHash]; ok {
					rCopy := row
					dlHistRow = &rCopy
				}
			}
		}

		matchedLeases := leasesByHash[torHash]
		var leaseSub *chain.SubscribeRecord
		if deps.SubscribeRepo != nil {
			var targetSubID int64
			if dlHistRow != nil && dlHistRow.SubscribeID != nil && *dlHistRow.SubscribeID > 0 {
				targetSubID = *dlHistRow.SubscribeID
			} else if len(matchedLeases) > 0 {
				targetSubID = matchedLeases[0].Key.SubscribeID
			}
			if targetSubID > 0 {
				if lr, ok := any(deps.SubscribeRepo).(interface {
					GetSubscribeLite(context.Context, int64) (*chain.SubscribeRecord, error)
				}); ok {
					leaseSub, _ = lr.GetSubscribeLite(ctx, targetSubID)
				} else {
					leaseSub, _ = deps.SubscribeRepo.GetSubscribe(ctx, targetSubID)
				}
			}
		}

		// 计算种子级绑定 TMDBID（优先订阅记录，次选下载历史）与媒体类型
		var (
			boundTMDBID int
			boundType   domain.MediaType
		)
		if leaseSub != nil && leaseSub.TMDBID > 0 {
			boundTMDBID = leaseSub.TMDBID
			boundType = leaseSub.Type
		} else if dlHistRow != nil && dlHistRow.TMDBID > 0 {
			boundTMDBID = dlHistRow.TMDBID
			boundType = domain.NormalizeMediaType(dlHistRow.Type)
		}
		if boundType == "" || boundType == domain.MediaTypeUnknown {
			if leaseSub != nil && leaseSub.Type != "" && leaseSub.Type != domain.MediaTypeUnknown {
				boundType = leaseSub.Type
			} else if dlHistRow != nil {
				boundType = domain.NormalizeMediaType(dlHistRow.Type)
			}
		}

		// Step 4: 通过 MapToLocal 定位本地文件或目录，提取全部合法视频文件（含 .iso 光盘镜像、剧集多集 BDMV，过滤菜单/NCOP/NCED/Sample 噪音）
		rawPath := strings.TrimSpace(item.tor.ContentPath)
		if rawPath == "" {
			rawPath = filepath.Join(strings.TrimSpace(item.tor.SavePath), strings.TrimSpace(item.tor.Name))
		}
		localTarget := deps.Downloader.MapToLocal(item.dlName, rawPath)

		isSrcHandled := func(src string) bool {
			if len(hashHandledSrcs) == 0 {
				return false
			}
			if _, ok := hashHandledSrcs[src]; ok {
				return true
			}
			clean := filepath.Clean(src)
			if _, ok := hashHandledSrcs[clean]; ok {
				return true
			}
			return false
		}

		// 快速短路：若已处理且非多文件目录（或目录本身已记录处理），直接沿用原整包跳过逻辑，避免无谓遍历目录
		var videoFiles []string
		skipWholeTorrent := false
		localStat, localStatErr := os.Stat(localTarget)
		localIsDir := localStatErr == nil && localStat.IsDir()
		if !isCloudGuardRetryTorrent && hashHandled {
			if !localIsDir || len(hashHandledSrcs) == 0 || isSrcHandled(localTarget) {
				skipWholeTorrent = true
			} else {
				rawVideos := chain.CollectLocalVideoFilesForMedia(localTarget, boundType)
				allRawHandled := true
				for _, vf := range rawVideos {
					if !isSrcHandled(vf) {
						allRawHandled = false
						break
					}
				}
				if len(rawVideos) == 0 || allRawHandled {
					skipWholeTorrent = true
				} else {
					filtered, ferr := filterUnwantedTorrentVideoFiles(ctx, deps.Downloader, item.dlName, torHash, localTarget, rawVideos)
					if ferr != nil {
						if deps.Logger != nil {
							deps.Logger.WarnContext(ctx, "查询下载器种子文件清单失败，延后至下一轮整理以防误转移未勾选残留文件",
								"downloader", item.dlName, "hash", torHash, "name", item.tor.Name, "error", ferr.Error())
						}
						return nil
					}
					videoFiles = filtered
					if !excludeMatcher.IsEmpty() && len(videoFiles) > 0 {
						videoFiles, _ = excludeMatcher.FilterPaths(videoFiles, localTarget)
					}
					if len(videoFiles) == 0 {
						skipWholeTorrent = true
					} else {
						allHandled := true
						for _, vf := range videoFiles {
							if !isSrcHandled(vf) {
								allHandled = false
								break
							}
						}
						skipWholeTorrent = allHandled
					}
				}
			}
		}
		settleMatchedLeases := func(allowWholeTorrent bool, succeededSrcs map[string]bool, succeededEps map[int]bool) {
			if deps.SubscribeChain == nil {
				return
			}
			if matched := leasesByHash[torHash]; len(matched) > 0 {
				var allowedEpSet map[int]bool
				if !allowWholeTorrent {
					// 存在致命失败文件时严禁批量结算整包租约（亦绝不结算电影 ep=0 租约），
					// 仅按已确认成功记录的集号精准回消，防止致命失败集被误标入库触发自动归档。
					allowedEpSet = make(map[int]bool, len(succeededEps)+len(succeededSrcs))
					for ep, ok := range succeededEps {
						if ok && ep > 0 {
							allowedEpSet[ep] = true
						}
					}
					for srcPath, ok := range succeededSrcs {
						if !ok || strings.TrimSpace(srcPath) == "" {
							continue
						}
						if pm := metainfo.ParsePath(srcPath); pm != nil {
							for _, ep := range extractEpisodesFromParsed(pm) {
								if ep > 0 {
									allowedEpSet[ep] = true
								}
							}
						}
					}
					if len(allowedEpSet) == 0 {
						return
					}
				}
				type subVerKey struct {
					subID     int64
					season    int
					versionID string
					variant   string
				}
				grouped := make(map[subVerKey][]int)
				seenEp := make(map[subVerKey]map[int]struct{})
				for _, ml := range matched {
					ep := ml.Key.Episode
					if ep < 0 {
						continue
					}
					if !allowWholeTorrent {
						if ep <= 0 || !allowedEpSet[ep] {
							continue
						}
					}
					k := subVerKey{subID: ml.Key.SubscribeID, season: ml.Key.Season, versionID: ml.Key.VersionID, variant: ml.Key.Variant}
					if seenEp[k] == nil {
						seenEp[k] = make(map[int]struct{})
					}
					if _, dup := seenEp[k][ep]; dup {
						continue
					}
					seenEp[k][ep] = struct{}{}
					grouped[k] = append(grouped[k], ep)
				}
				for k, eps := range grouped {
					sort.Ints(eps)
					_ = deps.SubscribeChain.HandleIngestEvent(ctx, chain.TransferCompleteEventPayload{
						SubscribeID:    k.subID,
						Season:         k.season,
						Episodes:       eps,
						VersionID:      k.versionID,
						ContentVariant: domain.ContentVariant(k.variant),
						DownloadHash:   torHash,
					})
				}
			}
		}
		tagTransferredAndRelease := func(tagCtx context.Context) {
			if drv, derr := deps.Downloader.Get(item.dlName); derr == nil && drv != nil {
				targetTagHash := torHash
				if _, matchedHash, found, ferr := downloader.FindTorrentInDriver(tagCtx, drv, torHash); ferr == nil && found && matchedHash != "" {
					targetTagHash = matchedHash
				}
				_ = drv.SetTorrentTags(tagCtx, []string{targetTagHash}, []string{"已整理"}, true)
			}
			if deps.SubscribeChain != nil {
				releaseSubscribeLeasesForMovedTorrent(deps.SubscribeChain, torHash, "", item.tor)
			}
		}
		if skipWholeTorrent {
			if hashSucceeded {
				settleMatchedLeases(len(hashState.FatalFailedSrcs) == 0, hashState.SucceededSrcs, hashState.SucceededEpisodes)
				// 若历史成功记录属于 move 整理（如上轮删种因 qB 瞬时超时或重启中断），优先尝试补删原下载任务；
				// 仍受完整 Fail-Closed 磁盘核验与同路径辅种安全锁约束，未删种时平滑回退补打「已整理」标签。
				shouldRetryMoveAutoDelete := false
				var retrySourceRoots []string
				if len(hashState.FatalFailedSrcs) == 0 {
					if hashState.SucceededModes["move"] && !hashState.HasNonMoveLocal {
						shouldRetryMoveAutoDelete = true
						if r := resolveDirectoryRuleForMediaSource(ctx, deps.DB, localTarget, boundType, "", localRoot); strings.TrimSpace(r.SourceRoot) != "" {
							retrySourceRoots = append(retrySourceRoots, r.SourceRoot)
						}
					} else if hashState.SucceededCloudCount > 0 {
						if r := resolveDirectoryRuleForMediaSource(ctx, deps.DB, localTarget, boundType, "", localRoot); r.DeleteSource {
							shouldRetryMoveAutoDelete = true
							if strings.TrimSpace(r.SourceRoot) != "" {
								retrySourceRoots = append(retrySourceRoots, r.SourceRoot)
							}
						}
					}
				}
				if shouldRetryMoveAutoDelete && tryAutoDeleteMovedTorrent(ctx, deps, autoDeleteMovedTorrentInput{
					DownloaderName:    item.dlName,
					TorHash:           torHash,
					Torrent:           item.tor,
					LocalTarget:       localTarget,
					LocalRoot:         localRoot,
					BoundType:         boundType,
					DestLocalPaths:    hashState.SucceededDestLocals,
					CloudSuccessCount: hashState.SucceededCloudCount,
					SourceRoots:       retrySourceRoots,
					Snapshot:          batchMoveSnapshot,
				}) {
					return nil
				}
				tagTransferredAndRelease(ctx)
				if deps.Logger != nil {
					deps.Logger.InfoContext(ctx, "种子已存在成功整理历史，已补打「已整理」标签并跳过重复整理",
						"downloader", item.dlName,
						"hash", torHash,
						"name", item.tor.Name,
					)
				}
			} else if deps.SubscribeChain != nil {
				deps.SubscribeChain.ReleaseLeasesByHash(torHash)
			}
			return nil
		}

		var excludedByWords []chain.ExcludedTransferPath
		if videoFiles == nil {
			rawVideos := chain.CollectLocalVideoFilesForMedia(localTarget, boundType)
			if localIsDir && len(rawVideos) > 0 {
				filtered, ferr := filterUnwantedTorrentVideoFiles(ctx, deps.Downloader, item.dlName, torHash, localTarget, rawVideos)
				if ferr != nil {
					if deps.Logger != nil {
						deps.Logger.WarnContext(ctx, "查询下载器种子文件清单失败，延后至下一轮整理以防误转移未勾选残留文件",
							"downloader", item.dlName, "hash", torHash, "name", item.tor.Name, "error", ferr.Error())
					}
					return nil
				}
				videoFiles = filtered
			} else {
				videoFiles = rawVideos
			}
			if !excludeMatcher.IsEmpty() && len(videoFiles) > 0 {
				videoFiles, excludedByWords = excludeMatcher.FilterPaths(videoFiles, localTarget)
				if len(excludedByWords) > 0 && deps.Logger != nil {
					for _, ex := range excludedByWords {
						deps.Logger.InfoContext(ctx, "下载器自动整理命中整理屏蔽词，已跳过文件",
							"downloader", item.dlName, "hash", torHash, "file", filepath.Base(ex.Path), "path", ex.Path, "rule", ex.Rule)
					}
				}
			}
		}
		if len(videoFiles) == 0 {
			// 若源文件已被目录监控或手动 move 整理成功入库，绝不误记「下载目录未发现可整理视频文件」失败历史；
			// 优先复用安全删种闭环清理遗留任务，存在辅种或非 move 时平滑补打「已整理」标签。
			if len(excludedByWords) == 0 && strings.TrimSpace(localTarget) != "" && deps.DB != nil && ctx.Err() == nil {
				if sum, serr := deps.DB.FindSucceededTransfersForSrcPrefix(ctx, localTarget); serr == nil && sum.Count > 0 {
					settleMatchedLeases(true, nil, nil)
					dirRule := resolveDirectoryRuleForMediaSource(ctx, deps.DB, localTarget, boundType, "", localRoot)
					var srcRoots []string
					if strings.TrimSpace(dirRule.SourceRoot) != "" {
						srcRoots = append(srcRoots, dirRule.SourceRoot)
					}
					isMoved := (sum.HasLocalMove && !sum.HasNonMoveLocal) || (sum.CloudCount > 0 && dirRule.DeleteSource)
					if isMoved && tryAutoDeleteMovedTorrent(ctx, deps, autoDeleteMovedTorrentInput{
						DownloaderName:    item.dlName,
						TorHash:           torHash,
						Torrent:           item.tor,
						LocalTarget:       localTarget,
						LocalRoot:         localRoot,
						BoundType:         boundType,
						DestLocalPaths:    sum.DestLocalPaths,
						CloudSuccessCount: sum.CloudCount,
						SourceRoots:       srcRoots,
						Snapshot:          batchMoveSnapshot,
					}) {
						return nil
					}
					tagTransferredAndRelease(ctx)
					if deps.Logger != nil {
						deps.Logger.InfoContext(ctx, "种子源文件已由目录监控或手动整理成功入库，已补打「已整理」标签并跳过失败记录",
							"downloader", item.dlName,
							"hash", torHash,
							"name", item.tor.Name,
							"target", localTarget,
						)
					}
					return nil
				}
			}
			noVideoReason := "下载目录未发现可整理视频文件"
			if len(excludedByWords) > 0 {
				noVideoReason = fmt.Sprintf("整理屏蔽词已过滤全部 %d 个视频文件", len(excludedByWords))
			}
			if torHash != "" && deps.DB != nil && ctx.Err() == nil {
				_, _ = chain.NewDBTransferHistoryStore(deps.DB).InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
					Src:          localTarget,
					SrcStorage:   "local",
					DestStorage:  "local",
					Mode:         "organize",
					DownloadHash: torHash,
					Status:       false,
					ErrMsg:       noVideoReason,
					Date:         time.Now().Format("2006-01-02 15:04:05"),
				})
			}
			// 完成队列中若无任何合法视频文件且持有活跃在途租约，严禁静默锁死，立即记录失败并释放租约换源
			if len(matchedLeases) > 0 && deps.SubscribeChain != nil {
				seenSub := make(map[int64]bool)
				for _, ml := range matchedLeases {
					if seenSub[ml.Key.SubscribeID] {
						continue
					}
					seenSub[ml.Key.SubscribeID] = true
					_ = deps.SubscribeChain.HandleTransferFailed(ctx, chain.TransferFailedEventPayload{
						SubscribeID:    ml.Key.SubscribeID,
						Title:          item.tor.Name,
						Season:         ml.Key.Season,
						VersionID:      ml.Key.VersionID,
						ContentVariant: domain.ContentVariant(ml.Key.Variant),
						DownloadHash:   torHash,
						SrcPath:        localTarget,
						Reason:         noVideoReason,
					})
				}
				deps.SubscribeChain.ReleaseLeasesByHash(torHash)
				if deps.Logger != nil {
					deps.Logger.WarnContext(ctx, "已完成种子无可用视频文件（已释放租约）", "hash", torHash, "name", item.tor.Name, "target", localTarget, "reason", noVideoReason)
				}
			}
			return nil
		}

		// 信任绑定 TMDBID：覆盖「电视剧」「单文件电影」以及「多碟单电影原盘（DVD1..4/Disc1..3）」；
		// 仅保留「多电影合集包（如无间道三部曲）」的逐文件独立识别分拆能力。
		isMultiMoviePack := isMultiMovieCollectionPackage(videoFiles, localTarget, dlHistRow)
		trustBoundTMDB := boundTMDBID > 0 && (boundType == domain.MediaTypeTV || (boundType == domain.MediaTypeMovie && (len(videoFiles) == 1 || (!isMultiMoviePack && isMultiDiscSingleMoviePackage(videoFiles, localTarget)))))

		var (
			cachedTorParsed   *domain.ParsedMedia
			torNameParsedDone bool
		)
		boundCacheKey := ""
		if boundTMDBID > 0 {
			bt := string(boundType)
			if bt == "" {
				bt = "unknown"
			}
			boundCacheKey = bt + ":" + strconv.Itoa(boundTMDBID)
		}
		fetchBoundMedia := func() *domain.MediaInfo {
			if boundTMDBID <= 0 || deps.MediaChain == nil {
				return nil
			}
			boundMediaMu.RLock()
			cached, ok := boundMediaCache[boundCacheKey]
			boundMediaMu.RUnlock()
			if ok && cached != nil {
				cp := *cached
				return &cp
			}
			var det *domain.MediaInfo
			for attempt := 0; attempt < 2; attempt++ {
				if got, derr := deps.MediaChain.GetDetail(ctx, "tmdb", strconv.Itoa(boundTMDBID), boundType); derr == nil && got != nil {
					det = got
					break
				}
			}
			if det == nil {
				// 失败绝不负缓存，留待下次重试或交由受信任本地兜底锁定 TMDBID
				return nil
			}
			if boundTMDBID > 0 && det.TMDBID <= 0 {
				det.TMDBID = boundTMDBID
			}
			if boundType != "" && boundType != domain.MediaTypeUnknown {
				det.Type = boundType
			}
			boundMediaMu.Lock()
			boundMediaCache[boundCacheKey] = det
			boundMediaMu.Unlock()
			cp := *det
			return &cp
		}
		parseBoundTorrentName := func(subHint string) *domain.ParsedMedia {
			if dlHistRow == nil || strings.TrimSpace(dlHistRow.TorrentName) == "" {
				return nil
			}
			if !torNameParsedDone {
				torNameParsedDone = true
				if deps.Recognizer != nil {
					cachedTorParsed, _ = deps.Recognizer.Parse(ctx, dlHistRow.TorrentName, subHint, nil, false)
				} else {
					cachedTorParsed = metainfo.ParseTitle(dlHistRow.TorrentName, subHint)
				}
			}
			return cachedTorParsed
		}

		discTotal := countDiscVideoEntities(videoFiles)
		discSeq := 0
		usedBatchRelPaths := make(map[string]int, len(videoFiles))
		usedBatchCompanions := make(map[string]bool, len(videoFiles)*2)
		var (
			torrentSucceeded     atomic.Int64
			torrentPending       atomic.Int64
			torrentGuardDeferred atomic.Int64
			torrentSkippedActive atomic.Int64
			torrentFailedAtomic  atomic.Int64
			torrentSkippedAtomic atomic.Int64
			torrentMoveSucceeded atomic.Int64
			torrentHasNonMove    atomic.Bool
			moveMetaMu           sync.Mutex
			moveDestLocalPaths   []string
			moveCloudSuccessCnt  int
			moveSourceRoots      []string
			finalizeTagOnce      sync.Once
		)
		recordMoveMeta := func(taskMode chain.TransferMode, deleteSrc bool, srcRoot string, out *chain.TransferOutcome) {
			if out == nil || !out.Status {
				return
			}
			if out.Skipped {
				torrentSkippedAtomic.Add(1)
				return
			}
			actualMove := false
			if deleteSrc {
				actualMove = true
			} else if taskMode == chain.TransferModeLocalMove && (out.ActualMode == "" || out.ActualMode == chain.TransferModeLocalMove) {
				actualMove = true
			}
			if !actualMove {
				torrentHasNonMove.Store(true)
				return
			}
			torrentMoveSucceeded.Add(1)
			moveMetaMu.Lock()
			if sr := strings.TrimSpace(srcRoot); sr != "" {
				moveSourceRoots = append(moveSourceRoots, sr)
			}
			destStor := strings.ToLower(strings.TrimSpace(out.DestStorage))
			if isCloudStorageLabel(destStor) || out.CloudUploaded || strings.TrimSpace(out.CloudPath) != "" {
				if out.TransferID > 0 || strings.TrimSpace(out.CloudPath) != "" || out.CloudUploaded {
					moveCloudSuccessCnt++
				}
			} else if dp := strings.TrimSpace(out.DestPath); dp != "" {
				moveDestLocalPaths = append(moveDestLocalPaths, dp)
			}
			moveMetaMu.Unlock()
		}
		if hashSucceeded {
			// 多文件重启续跑场景：历史上已有部分文件成功，后续剩余文件完成后允许统一贴「已整理」标签
			torrentSucceeded.Store(1)
		}
		// 初始引用计数为 1，代表主循环尚未扫完该种子；每有异步排队项 +1，每完成一项或扫完循环 -1，归零且无风控暂缓/跳过在途项且有真实入库时统一收尾
		torrentPending.Store(1)
		finalizeTorrentIfReady := func(cbCtx context.Context, moveSnap *chain.MoveCleanupSnapshot) {
			if torrentPending.Add(-1) != 0 {
				return
			}
			if torrentGuardDeferred.Load() > 0 || torrentSkippedActive.Load() > 0 {
				return
			}
			if torrentSucceeded.Load() <= 0 || torHash == "" {
				return
			}
			if deps.TransferChain != nil && deps.TransferChain.HasActiveDownloadHash(torHash) {
				return
			}
			finalizeTagOnce.Do(func() {
				moveMetaMu.Lock()
				destLocals := append([]string(nil), moveDestLocalPaths...)
				cloudSuccess := moveCloudSuccessCnt
				srcRoots := append([]string(nil), moveSourceRoots...)
				moveMetaMu.Unlock()

				canTryAutoDelete := torrentMoveSucceeded.Load() > 0 &&
					!torrentHasNonMove.Load() &&
					torrentFailedAtomic.Load() == 0 &&
					torrentSkippedAtomic.Load() == 0

				if canTryAutoDelete {
					if autoDeleted := tryAutoDeleteMovedTorrent(cbCtx, deps, autoDeleteMovedTorrentInput{
						DownloaderName:    item.dlName,
						TorHash:           torHash,
						Torrent:           item.tor,
						LocalTarget:       localTarget,
						LocalRoot:         localRoot,
						BoundType:         boundType,
						DestLocalPaths:    destLocals,
						CloudSuccessCount: cloudSuccess,
						SourceRoots:       srcRoots,
						Snapshot:          moveSnap,
					}); autoDeleted {
						return
					}
				}

				if drv, derr := deps.Downloader.Get(item.dlName); derr == nil && drv != nil {
					targetTagHash := torHash
					if _, matchedHash, found, ferr := downloader.FindTorrentInDriver(cbCtx, drv, torHash); ferr == nil && found && matchedHash != "" {
						targetTagHash = matchedHash
					}
					_ = drv.SetTorrentTags(cbCtx, []string{targetTagHash}, []string{"已整理"}, true)
				}
				if deps.SubscribeChain != nil {
					releaseSubscribeLeasesForMovedTorrent(deps.SubscribeChain, torHash, "", item.tor)
				}
			})
		}
		torrentQueued := false
		skippedReason := ""
		var endBatchScope func()
		if len(videoFiles) > 1 && deps.TransferChain != nil {
			endBatchScope = deps.TransferChain.BeginBatchScope()
		}
		for _, vf := range videoFiles {
			if err := ctx.Err(); err != nil {
				if endBatchScope != nil {
					endBatchScope()
				}
				return err
			}
			srcKey := db.NormalizeTransferSrcKey(vf)
			if isCloudGuardRetryTorrent {
				if hashState.SucceededSrcs[srcKey] {
					torrentSucceeded.Add(1)
					continue
				}
				if hashState.FatalFailedSrcs[srcKey] {
					continue
				}
			} else if isSrcHandled(vf) {
				continue
			}
			dirChain := buildDirChainForFile(vf, localTarget)
			subHint := ""
			if dlHistRow != nil && strings.TrimSpace(dlHistRow.TorrentDescription) != "" {
				subHint = strings.TrimSpace(dlHistRow.TorrentDescription)
			}
			var (
				parsed *domain.ParsedMedia
				media  *domain.MediaInfo
			)
			// Step 5: 识别 + 二级分类 + 重命名路径渲染
			if trustBoundTMDB {
				if deps.Recognizer != nil {
					parsed, _ = deps.Recognizer.Parse(ctx, filepath.Base(vf), subHint, dirChain, true)
				}
				media = fetchBoundMedia()
				// 严禁在 boundTMDBID 锁定模式下退回裸 MediaChain.Recognize(filepath.Base(vf)) 覆写 TMDBID 与媒体类型
			} else if deps.MediaChain != nil {
				parsed, media, _ = deps.MediaChain.Recognize(ctx, filepath.Base(vf), subHint, dirChain, true)
			} else if deps.Recognizer != nil {
				parsed, _ = deps.Recognizer.Parse(ctx, filepath.Base(vf), subHint, dirChain, true)
			}
			if parsed == nil {
				parsed = metainfo.ParsePath(vf)
			}
			if parsed == nil {
				skippedReason = "无法解析视频文件名"
				torrentSkippedAtomic.Add(1)
				continue
			}

			cp := *parsed
			parsed = &cp
			domain.SnapshotMediaCorrection(parsed)
			isBlurayDir := chain.IsLocalBlurayDir(vf)
			isDiscFile := isDiscVideoFilePath(vf)
			if isDiscFile {
				discSeq++
				if strings.TrimSpace(parsed.Part) == "" {
					if part := extractDiscPartFromRelPath(vf, localTarget); part != "" {
						parsed.Part = part
					} else if discTotal > 1 {
						parsed.Part = fmt.Sprintf("Disc%d", discSeq)
					}
				}
			}
			isSpecialExtra := !isBlurayDir && isBonusOrSpecialRelFile(vf, localTarget, parsed)
			if boundType == domain.MediaTypeTV && isSpecialExtra {
				// 明确位于 SPs/OVA/特典 目录下且无标准正片季集号时，归一到 Season 00 防误顶正片缺集
				if parsed.BeginSeason == nil || *parsed.BeginSeason == 0 {
					z := 0
					parsed.BeginSeason = &z
					parsed.OriginalExplicitSeason = true
				}
			}

			// 若文件裸解析缺少分辨率/来源/制作组，或文件名像 sim_xxx / BDMV 纯分卷名（Vol1/Disc1）无作品信息，使用 downloadhistory.torrent_name 补充
			baseName := filepath.Base(vf)
			isBareDiscDirName := isBlurayDir && chain.NormalizeBlurayDiscFolder(baseName) != "" && len(baseName) <= 16
			isSimOrBare := strings.HasPrefix(strings.ToLower(baseName), "sim_") || strings.TrimSpace(parsed.Title) == "" || isBareDiscDirName
			if dlHistRow != nil && strings.TrimSpace(dlHistRow.TorrentName) != "" &&
				(isSimOrBare || parsed.ResourcePix == "" || parsed.ResourceType == "" || parsed.ResourceTeam == "") {
				if torParsed := parseBoundTorrentName(subHint); torParsed != nil {
					enrichParsedFromTorrentName(parsed, torParsed, isSimOrBare, len(videoFiles) == 1)
				}
			}
			if media == nil && boundTMDBID > 0 && (trustBoundTMDB || !isMultiMoviePack) && deps.MediaChain != nil {
				media = fetchBoundMedia()
			}
			if media == nil {
				media = buildFallbackMediaInfo(parsed, leaseSub, dlHistRow, boundTMDBID, boundType)
			} else {
				if trustBoundTMDB && boundTMDBID > 0 {
					media.TMDBID = boundTMDBID
					if boundType != "" && boundType != domain.MediaTypeUnknown {
						media.Type = boundType
					}
				}
				if strings.TrimSpace(media.Title) == "" {
					media.Title = strings.TrimSpace(parsed.Title)
				}
				if media.Type == "" || media.Type == domain.MediaTypeUnknown {
					media.Type = parsed.Type
				}
				if media.Year == "" {
					media.Year = parsed.Year
				}
				if media.Category == "" && leaseSub != nil && strings.TrimSpace(leaseSub.MediaCategory) != "" {
					media.Category = strings.TrimSpace(leaseSub.MediaCategory)
				}
				if leaseSub != nil && media.TMDBID <= 0 && leaseSub.TMDBID > 0 {
					media.TMDBID = leaseSub.TMDBID
				}
			}

			// 绑定剧集模式下，裸数字集文件名（如 62.mp4）若漏提集号且非特典，直接提取纯数字集号
			if boundType == domain.MediaTypeTV && !isDiscFile && !isSpecialExtra && parsed.BeginEpisode == nil {
				stemNoExt := strings.TrimSpace(strings.TrimSuffix(baseName, filepath.Ext(baseName)))
				if len(stemNoExt) >= 1 && len(stemNoExt) <= 4 && isAllDigitsStr(stemNoExt) {
					if epNum, convErr := strconv.Atoi(stemNoExt); convErr == nil && epNum >= 1 && epNum < 1900 && !isPixInt(epNum) {
						parsed.BeginEpisode = &epNum
						parsed.TotalEpisode = 1
					}
				}
			}

			if inv, ok := deps.RenameHooks.(domain.MediaCorrectionHookInvoker); ok {
				var history *domain.CorrectionDownloadHistory
				publishDate := ""
				if dlHistRow != nil && media != nil && dlHistRow.TMDBID == media.TMDBID {
					history = domain.NewCorrectionDownloadHistory(metainfo.ParseTitle(dlHistRow.TorrentName, ""), metainfo.ParseTitle(dlHistRow.Seasons+dlHistRow.Episodes, ""), metainfo.ParseTitle(filepath.Base(vf), ""))
					publishDate = dlHistRow.TorrentPublishDate
				}
				domain.ApplyMediaCorrection(ctx, inv, parsed, media, "transfer", filepath.Base(vf), subHint, publishDate, history)
			}

			// Step 5.5: 在提取季集、渲染标准入库路径与订阅回消之前统一触发 episode.remap 插件季集修正
			remapInvoker := deps.EpisodeRemapHooks
			if remapInvoker == nil && deps.TransferChain != nil {
				remapInvoker = deps.TransferChain.EpisodeRemapHook()
			}
			var remapSubID int64
			var remapTargetSeason *int
			var remapEpGroup string
			if leaseSub != nil {
				remapSubID = leaseSub.ID
				if leaseSub.Type == domain.MediaTypeTV && leaseSub.Season > 0 {
					ts := leaseSub.Season
					remapTargetSeason = &ts
				}
				if leaseSub.EpisodeGroup != nil {
					remapEpGroup = strings.TrimSpace(*leaseSub.EpisodeGroup)
				}
			} else if dlHistRow != nil && dlHistRow.SubscribeID != nil && *dlHistRow.SubscribeID > 0 {
				remapSubID = *dlHistRow.SubscribeID
			}
			if remapEpGroup == "" {
				remapEpGroup = strings.TrimSpace(parsed.EpisodeGroup)
			}
			episodeRemappedByPlugin := false
			if remapInvoker != nil && !isSpecialExtra {
				parsed, episodeRemappedByPlugin = chain.ApplyTransferEpisodeRemap(
					ctx,
					remapInvoker,
					vf,
					subHint,
					parsed,
					media,
					remapSubID,
					remapTargetSeason,
					remapEpGroup,
				)
			}

			// Step 6: 合并租约或识别结果构造订阅回消上下文
			var (
				subID     int64
				season    int
				hasSeason bool
				episodes  []int
				versionID string
			)
			if parsed.BeginSeason != nil {
				season = *parsed.BeginSeason
				hasSeason = true
			} else if boundType == domain.MediaTypeTV && !isSpecialExtra {
				if leaseSub != nil && leaseSub.Season > 0 {
					season = leaseSub.Season
					hasSeason = true
				} else if dlHistRow != nil {
					if hs := parseSeasonNumFromHistStr(dlHistRow.Seasons); hs > 0 {
						season = hs
						hasSeason = true
					}
				}
			}
			episodes = extractEpisodesFromParsed(parsed)

			// 若该种子绑定了配置「集数偏移（EpisodeOffset）」的剧集订阅（典型如 S02+ 番剧延续绝对集数 - 11 / - 25），
			// 在渲染标准入库路径与回消订阅前自动应用偏移，避免落盘成 S02E11 导致命名错位与缺集无法回消。
			if boundType == domain.MediaTypeTV && !isSpecialExtra && !episodeRemappedByPlugin && leaseSub != nil &&
				strings.TrimSpace(leaseSub.EpisodeOffset) != "" && len(episodes) > 0 {
				alreadySeasonLocal := parsed.BeginSeason != nil &&
					leaseSub.Season > 0 &&
					*parsed.BeginSeason == leaseSub.Season &&
					leaseSub.TotalEpisode > 0 &&
					episodes[len(episodes)-1] <= leaseSub.TotalEpisode
				if !alreadySeasonLocal {
					if mapped := chain.ApplyEpisodeOffset(leaseSub.EpisodeOffset, episodes); len(mapped) > 0 {
						episodes = mapped
						bEp := mapped[0]
						parsed.BeginEpisode = &bEp
						if len(mapped) > 1 {
							eEp := mapped[len(mapped)-1]
							parsed.EndEpisode = &eEp
						} else {
							parsed.EndEpisode = nil
						}
						parsed.EpisodeList = append([]int(nil), mapped...)
						parsed.TotalEpisode = len(mapped)
						if leaseSub.Season > 0 {
							season = leaseSub.Season
							hasSeason = true
							sn := season
							parsed.BeginSeason = &sn
						}
					}
				}
			}

			if len(matchedLeases) > 0 {
				subID = matchedLeases[0].Key.SubscribeID
				versionID = matchedLeases[0].Key.VersionID
				// 若文件解析未识别出衍生变体，但关联租约具有唯一非空 Variant，自动回填防按正片命名/误删
				if parsed.ContentVariant == "" || parsed.ContentVariant == domain.VariantMain {
					uniqueLeaseVariant := ""
					conflict := false
					for _, ml := range matchedLeases {
						lv := normalizeTransferVariant(domain.ContentVariant(ml.Key.Variant))
						if lv == "" {
							continue
						}
						if uniqueLeaseVariant == "" {
							uniqueLeaseVariant = lv
						} else if !strings.EqualFold(uniqueLeaseVariant, lv) {
							conflict = true
							break
						}
					}
					if !conflict && uniqueLeaseVariant != "" {
						parsed.ContentVariant = domain.ContentVariant(uniqueLeaseVariant)
					}
				}
				if !hasSeason && season <= 0 && !isSpecialExtra && matchedLeases[0].Key.Season > 0 {
					season = matchedLeases[0].Key.Season
					hasSeason = true
				}
				if len(episodes) == 0 && !isSpecialExtra {
					if media.Type == domain.MediaTypeMovie {
						episodes = []int{0}
					} else {
						for _, ml := range matchedLeases {
							if ml.Key.Episode > 0 {
								episodes = appendUniqueIntVal(episodes, ml.Key.Episode)
							}
						}
						sort.Ints(episodes)
					}
				}
			} else if media.Type == domain.MediaTypeMovie && len(episodes) == 0 {
				episodes = []int{0}
			}
			// 服务重启后内存租约已释放，从 downloadhistory 恢复 SubscribeID 与 VersionRuleID，保障洗版替旧与多版本隔离不失效
			if subID == 0 && dlHistRow != nil && dlHistRow.SubscribeID != nil && *dlHistRow.SubscribeID > 0 {
				subID = *dlHistRow.SubscribeID
			}
			if versionID == "" && dlHistRow != nil && strings.TrimSpace(dlHistRow.VersionRuleID) != "" {
				versionID = strings.TrimSpace(dlHistRow.VersionRuleID)
			}

			if season > 0 && parsed.BeginSeason == nil {
				sn := season
				parsed.BeginSeason = &sn
			}

			mediaCat := ""
			if media != nil {
				mediaCat = strings.TrimSpace(media.Category)
				if mediaCat == "" && deps.CategoryMatcher != nil {
					mediaCat = strings.TrimSpace(deps.CategoryMatcher.MatchMediaInfo(media))
				}
			}
			dirRule := resolveDirectoryRuleForMediaSource(ctx, deps.DB, vf, media.Type, mediaCat, localRoot)
			relPath, rerr := buildStandardMediaRelPathWithFlags(ctx, deps.DB, deps.CategoryMatcher, parsed, media, vf, dirRule.HasFolderFlags, dirRule.UseTypeFolder, dirRule.UseCatFolder, deps.RenameHooks)
			if rerr != nil {
				skippedReason = fmt.Sprintf("渲染标准整理路径失败: %v", rerr)
				torrentSkippedAtomic.Add(1)
				if deps.Logger != nil {
					deps.Logger.WarnContext(ctx, "渲染标准整理路径失败，跳过文件", "file", filepath.Base(vf), "error", rerr.Error())
				}
				continue
			}
			if isBlurayDir {
				bdRel, berr := chain.BuildBlurayTargetRelPath(relPath, media.Type, parsed.Part, discTotal, vf)
				if berr != nil {
					skippedReason = fmt.Sprintf("构建 BDMV 原盘目标目录失败: %v", berr)
					torrentSkippedAtomic.Add(1)
					if deps.Logger != nil {
						deps.Logger.WarnContext(ctx, "构建 BDMV 原盘目标目录失败，跳过", "dir", filepath.Base(vf), "error", berr.Error())
					}
					continue
				}
				relPath = bdRel
			}
			relPath = ensureUniqueBatchRelPath(relPath, usedBatchRelPaths, vf, localTarget)

			var fileSize int64
			if isBlurayDir {
				fileSize = chain.CalcBlurayDirSize(vf)
			} else if st, serr := os.Stat(vf); serr == nil {
				fileSize = st.Size()
			}
			var companions []chain.CompanionFile
			if !isBlurayDir {
				companions = chain.CollectLocalCompanionFiles(vf, localTarget, relPath.Base(), usedBatchCompanions)
			}

			if deps.TransferChain.HasActiveSrcPath(vf) {
				torrentSkippedActive.Add(1)
				torrentQueued = true
				continue
			}

			// 115 整理通道当前若处于风控冷却中，温和暂缓而不撞接口写假失败历史/发告警，待冷却结束自动拉起重新整理
			if strings.EqualFold(strings.TrimSpace(dirRule.DestStorage), "u115") {
				if cooling, until, reason := checkTransferCloudGuard(deps); cooling {
					torrentGuardDeferred.Add(1)
					guardDeferredAtomic.Add(1)
					// 若该多文件种子前面已有部分文件成功入库，记录一条静默风控暂缓占位，防止下轮巡检或重启后因已存在成功行而误判整包完成漏整剩余集；
					// 风控解除自动补整成功后，该占位行会通过 ReplaceLogIDs 自动清理。
					if len(videoFiles) > 1 && torrentSucceeded.Load() > 0 && torHash != "" && deps.DB != nil && ctx.Err() == nil && len(hashState.CloudGuardLogIDsBySrc[srcKey]) == 0 {
						_, _ = chain.NewDBTransferHistoryStore(deps.DB).InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
							Src:          vf,
							SrcStorage:   "local",
							DestStorage:  dirRule.DestStorage,
							Mode:         string(dirRule.Mode),
							DownloadHash: torHash,
							Status:       false,
							ErrMsg:       "cloud115: CloudGuard 风控冷却中，待冷却结束后自动重新整理",
							Date:         time.Now().Format("2006-01-02 15:04:05"),
						})
					}
					if deps.Logger != nil {
						deps.Logger.InfoContext(ctx, fmt.Sprintf("115 风控冷却中（预计 %s 恢复），暂缓整理：%s，冷却结束后将自动重新整理", until.Format("15:04:05"), filepath.Base(vf)),
							"file", filepath.Base(vf),
							"src", vf,
							"hash", torHash,
							"cooldown_until", until.Format("15:04:05"),
							"reason", reason,
						)
					}
					continue
				}
			}

			// Step 6.5: 若关联订阅启用了「洗版 + 自动替旧」，按严格单集/单电影与多版本隔离护栏收集旧同集目标快照
			// 注意：严禁将旧历史 ID 写入 ReplaceLogIDs（同源风控失败行在成功写入时已由 InsertTransferHistory 按 src 自动清理，避免并发 ROWID 复用误删）。
			targetSub := leaseSub
			if targetSub == nil && subID > 0 && deps.SubscribeRepo != nil {
				if lr, ok := any(deps.SubscribeRepo).(interface {
					GetSubscribeLite(context.Context, int64) (*chain.SubscribeRecord, error)
				}); ok {
					targetSub, _ = lr.GetSubscribeLite(ctx, subID)
				} else {
					targetSub, _ = deps.SubscribeRepo.GetSubscribe(ctx, subID)
				}
			}
			if subID == 0 && targetSub != nil {
				subID = targetSub.ID
			}
			replaceOldTargets := collectUpgradeReplaceOldTargets(
				ctx, deps, targetSub, media, parsed, dirRule, relPath, vf,
				season, episodes, versionID, len(videoFiles), isMultiMoviePack, isDiscFile, isBlurayDir, isSpecialExtra,
			)
			replaceReason := ""
			if len(replaceOldTargets) > 0 {
				replaceReason = "upgrade"
			}

			// Step 7: 调用 TransferChain.Execute 执行整理 + MediaInfo 落库 + transferhistory + EventTransferComplete
			// 注意：先预增 torrentPending 以防异步协程在 Execute 返回前瞬间完成导致计数错位；若未走异步或命中去重则立即减回
			torrentPending.Add(1)
			targetSlug := normalizeCloudStorageSlug(dirRule.DestStorage)
			if !isCloudStorageLabel(targetSlug) {
				targetSlug = "u115"
			}
			taskMode := dirRule.Mode
			taskDeleteSrc := dirRule.DeleteSource
			taskSourceRoot := dirRule.SourceRoot
			episodeGroup := ""
			if targetSub != nil && targetSub.EpisodeGroup != nil && strings.TrimSpace(*targetSub.EpisodeGroup) != "" {
				episodeGroup = strings.TrimSpace(*targetSub.EpisodeGroup)
			} else if parsed != nil && strings.TrimSpace(parsed.EpisodeGroup) != "" {
				episodeGroup = strings.TrimSpace(parsed.EpisodeGroup)
			}
			out, terr := deps.TransferChain.Execute(ctx, chain.TransferTask{
				SrcStorage:               "local",
				SrcPath:                  vf,
				DestStorage:              dirRule.DestStorage,
				DestRoot:                 dirRule.DestRoot,
				StorageSlug:              targetSlug,
				MediaRelPath:             relPath,
				Mode:                     taskMode,
				DeleteSource:             taskDeleteSrc,
				SourceRoot:               taskSourceRoot,
				Scraping:                 dirRule.Scraping,
				OverwriteMode:            dirRule.OverwriteMode,
				CompanionFiles:           companions,
				Media:                    media,
				Parsed:                   parsed,
				DownloadHash:             torHash,
				SubscribeID:              subID,
				Season:                   season,
				HasSeason:                hasSeason,
				Episodes:                 episodes,
				EpisodeGroup:             episodeGroup,
				VersionID:                versionID,
				FileSize:                 fileSize,
				TransferSource:           "organize",
				AsyncUpload:              true,
				ReplaceOldTargets:        replaceOldTargets,
				ReplaceReason:            replaceReason,
				SkipLatestSiblingCleanup: isMultiVersionCoexistSubscribe(targetSub),
				OnAsyncComplete: func(cbCtx context.Context, asyncOut *chain.TransferOutcome, asyncErr error) {
					if asyncErr == nil && asyncOut != nil && asyncOut.Status {
						torrentSucceeded.Add(1)
						recordMoveMeta(taskMode, taskDeleteSrc, taskSourceRoot, asyncOut)
					} else {
						torrentFailedAtomic.Add(1)
						if asyncErr != nil && db.IsCloudGuardTransferError(asyncErr.Error()) {
							torrentGuardDeferred.Add(1)
						}
					}
					finalizeTorrentIfReady(cbCtx, nil)
				},
			})
			if terr != nil {
				torrentPending.Add(-1)
				torrentFailedAtomic.Add(1)
				failedFilesAtomic.Add(1)
				if db.IsCloudGuardTransferError(terr.Error()) {
					torrentGuardDeferred.Add(1)
				}
				if deps.Logger != nil {
					deps.Logger.WarnContext(ctx, "自动整理文件失败", "file", filepath.Base(vf), "hash", torHash, "error", terr.Error())
				}
				continue
			}
			if out != nil && out.Queued {
				// 延迟秒传或后台分片上传任务尚未真正入库：严禁提前贴「已整理」标签，交由 OnAsyncComplete 在真实落盘后打标
				if out.Deduplicated {
					// 命中去重不会触发本次 OnAsyncComplete，立即回退预增计数并阻止提前打标
					torrentPending.Add(-1)
					torrentSkippedActive.Add(1)
				} else {
					queuedFilesAtomic.Add(1)
				}
				torrentQueued = true
				continue
			}
			torrentPending.Add(-1)
			transferredFilesAtomic.Add(1)
			torrentSucceeded.Add(1)
			recordMoveMeta(taskMode, taskDeleteSrc, taskSourceRoot, out)
		}
		if endBatchScope != nil {
			endBatchScope()
		}

		// 若整个种子未成功、未入队、未因风控暂缓且仅在解析/路径阶段全部跳过（未走 Execute 落失败历史），补充失败历史防下轮巡检重复重试
		if torrentSucceeded.Load() == 0 && !torrentQueued && torrentGuardDeferred.Load() == 0 && torrentFailedAtomic.Load() == 0 && skippedReason != "" && torHash != "" && deps.DB != nil && ctx.Err() == nil {
			failedFilesAtomic.Add(1)
			_, _ = chain.NewDBTransferHistoryStore(deps.DB).InsertTransferHistory(ctx, &chain.TransferHistoryRecord{
				Src:          localTarget,
				SrcStorage:   "local",
				DestStorage:  "local",
				Mode:         "organize",
				DownloadHash: torHash,
				Status:       false,
				ErrMsg:       skippedReason,
				Date:         time.Now().Format("2006-01-02 15:04:05"),
			})
			if deps.SubscribeChain != nil {
				deps.SubscribeChain.ReleaseLeasesByHash(torHash)
			}
		}

		// 释放主循环引用计数：仅当本种子全部同步完成（无未完结的延迟秒传/后台上传项）且至少有 1 项真实入库时才贴「已整理」标签并释放租约
		finalizeTorrentIfReady(ctx, batchMoveSnapshot)

		done := completedTorrents.Add(1)
		if report != nil && len(queue) > 0 {
			report(float64(done)*100/float64(len(queue)), fmt.Sprintf("自动整理巡检中（已入库 %d 个文件）", transferredFilesAtomic.Load()), nil)
		}
		return nil
	}

	if transferThreads <= 1 || len(queue) <= 1 {
		for _, item := range queue {
			if err := processTorrent(item); err != nil {
				return err
			}
		}
	} else {
		workers := transferThreads
		if workers > len(queue) {
			workers = len(queue)
		}
		taskCh := make(chan pendingTorrent, len(queue))
		for _, item := range queue {
			taskCh <- item
		}
		close(taskCh)

		var (
			wg       sync.WaitGroup
			firstErr atomic.Pointer[error]
		)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for item := range taskCh {
					if ctx.Err() != nil {
						return
					}
					if err := processTorrent(item); err != nil {
						e := err
						firstErr.CompareAndSwap(nil, &e)
						return
					}
				}
			}()
		}
		wg.Wait()
		if ep := firstErr.Load(); ep != nil {
			return *ep
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	transferredFiles := int(transferredFilesAtomic.Load())
	queuedFiles := int(queuedFilesAtomic.Load())
	failedFiles := int(failedFilesAtomic.Load())
	guardDeferred := int(guardDeferredAtomic.Load())
	guardRetried := int(guardRetriedAtomic.Load())

	// 等待异步 EventTransferComplete 触发的订阅回消与归档全部落盘完成，杜绝紧随其后的订阅状态读到未收敛窗口
	if deps.EventBus != nil && transferredFiles > 0 {
		waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		_ = deps.EventBus.WaitIdle(waitCtx)
		cancel()
	}

	var summaryParts []string
	if reapedCount > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("清理 %d 个死种", reapedCount))
	}
	if transferredFiles > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("入库 %d 个文件", transferredFiles))
	}
	if queuedFiles > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("进入延迟秒传/后台上传队列 %d 个文件", queuedFiles))
	}
	if guardDeferred > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("115 风控暂缓 %d 项待自动重整", guardDeferred))
	}
	if failedFiles > 0 {
		summaryParts = append(summaryParts, fmt.Sprintf("失败 %d 个文件", failedFiles))
	}
	changed := reapedCount > 0 || transferredFiles > 0 || queuedFiles > 0 || failedFiles > 0 || guardDeferred > 0 || guardRetried > 0
	summary := fmt.Sprintf("扫描 %d 个已完成种子，无新增待整理文件", len(queue))
	if len(summaryParts) > 0 {
		summary = strings.Join(summaryParts, "，")
	}
	scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
		Changed: changed,
		Summary: summary,
		Metrics: map[string]any{
			"scanned":        len(queue),
			"succeeded":      transferredFiles,
			"queued":         queuedFiles,
			"failed":         failedFiles,
			"guard_deferred": guardDeferred,
			"guard_retried":  guardRetried,
			"reaped":         reapedCount,
		},
	})

	if report != nil {
		report(100, summary, nil)
	}
	return nil
}

// isMultiVersionCoexistSubscribe 判断订阅是否处于多版本并存模式（>=2 条启用版本规则且非 any 任选其一），
// 用于保护 overwrite_mode=latest 不在同目录误删另一共存版本的视频文件。
func isMultiVersionCoexistSubscribe(sub *chain.SubscribeRecord) bool {
	if sub == nil || len(sub.VersionRules) < 2 {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(sub.VersionMode), "any") {
		return false
	}
	enabled := 0
	for _, vr := range sub.VersionRules {
		if vr.IsEnabled() {
			enabled++
		}
	}
	return enabled >= 2
}

// collectUpgradeReplaceOldTargets 为开启「洗版 / 完结洗版待机 / 单条多版本洗版规则 + 自动替旧」的活跃订阅构建待替换旧目标快照。
// 严格遵循：先新后旧、单集/单电影精确匹配、多版本绝不跨版本互删、同存储域过滤、跳过同路径与保种源文件。
func collectUpgradeReplaceOldTargets(
	ctx context.Context,
	deps transferJobDeps,
	sub *chain.SubscribeRecord,
	media *domain.MediaInfo,
	parsed *domain.ParsedMedia,
	dirRule resolvedDirectoryPolicy,
	relPath domain.MediaRelPath,
	srcPath string,
	season int,
	episodes []int,
	versionID string,
	videoCount int,
	isMultiMoviePack bool,
	isDiscFile bool,
	isBlurayDir bool,
	isSpecialExtra bool,
) []chain.ReplacedTargetSnapshot {
	if sub == nil || !sub.ReplaceOldOnUpgrade || deps.DB == nil || deps.TransferChain == nil || media == nil {
		return nil
	}

	subLevelUpgrade := sub.BestVersion || sub.State == chain.SubscribeStateHold || sub.HoldForBestVersion
	vid := strings.TrimSpace(versionID)
	enabledVersionRules := 0
	var (
		onlyEnabledRule *chain.VersionRule
		matchedRule     *chain.VersionRule
	)
	for idx := range sub.VersionRules {
		vr := &sub.VersionRules[idx]
		if !vr.IsEnabled() {
			continue
		}
		enabledVersionRules++
		if enabledVersionRules == 1 {
			onlyEnabledRule = vr
		}
		if vid != "" && vr.ResolvedID(idx) == vid {
			matchedRule = vr
		}
	}

	if enabledVersionRules >= 2 {
		// 多版本订阅：必须明确归属某条版本规则，且该版本规则或主订阅启用了洗版/洗版待机；绝不跨版本误删
		if vid == "" || matchedRule == nil {
			return nil
		}
		if !subLevelUpgrade && !matchedRule.IsBestVersionEnabled() && !matchedRule.HoldForBest {
			return nil
		}
	} else if enabledVersionRules == 1 {
		if !subLevelUpgrade && !onlyEnabledRule.IsBestVersionEnabled() && !onlyEnabledRule.HoldForBest {
			return nil
		}
	} else {
		if !subLevelUpgrade {
			return nil
		}
	}

	tmdbID := media.TMDBID
	if tmdbID <= 0 {
		tmdbID = sub.TMDBID
	}
	if tmdbID <= 0 {
		return nil
	}

	// 单集 / 单电影精确保护
	var (
		seasonStr string
		epStr     string
		epKey     int
	)
	switch media.Type {
	case domain.MediaTypeTV:
		if isSpecialExtra || len(episodes) != 1 || episodes[0] <= 0 || season < 0 {
			return nil
		}
		// 若季号为 0，仅允许明确解析出第 0 季（S00），避免未解析季号的默认零值误匹配
		if season == 0 && (parsed == nil || parsed.BeginSeason == nil || *parsed.BeginSeason != 0) {
			return nil
		}
		seasonStr = fmt.Sprintf("S%02d", season)
		epStr = fmt.Sprintf("E%02d", episodes[0])
		epKey = episodes[0]
	case domain.MediaTypeMovie:
		if videoCount != 1 || isMultiMoviePack || isDiscFile || isBlurayDir {
			return nil
		}
		if parsed != nil && strings.TrimSpace(parsed.Part) != "" {
			return nil
		}
		epKey = 0
	default:
		return nil
	}

	destIsCloud := isCloudDestPolicy(dirRule)
	proj := deps.TransferChain.Projector()
	if dr := strings.TrimSpace(dirRule.DestRoot); dr != "" {
		if destIsCloud {
			proj.CloudRoot = dr
		} else {
			proj.LocalRoot = dr
		}
	}

	newCloudPath := ""
	newLocalPath := ""
	newStrmPath := ""
	if destIsCloud {
		if cp, err := proj.CloudPath(relPath); err == nil {
			newCloudPath = normalizeWiringCloudPath(cp)
			newStrmPath = strings.TrimSpace(deps.TransferChain.ResolveStrmPath(newCloudPath, relPath, proj))
		}
	} else {
		newLocalPath = proj.LocalPath(relPath)
	}

	// 多版本隔离红线：启用 >= 2 个 VersionRules 时严禁跨版本互删，仅允许清理当前 versionID 对应的旧路径；
	// 变体隔离红线：无论单版本或多版本，均严格禁止正片与 Pure/Plus/Special 等衍生变体互相删旧。
	var curVariant string
	if parsed != nil {
		curVariant = normalizeTransferVariant(parsed.ContentVariant)
	}
	variantMatcher := loadContentVariantMatcherFromDB(ctx, deps.DB)

	if enabledVersionRules >= 2 {
		if vid == "" || sub.VersionProgress == nil {
			return nil
		}
		vp, ok := sub.VersionProgress[vid]
		if !ok || vp.ExistingRelPaths == nil {
			return nil
		}
		oldRelRaw := strings.TrimSpace(vp.ExistingRelPaths[epKey])
		if oldRelRaw == "" {
			return nil
		}
		oldRel, err := domain.NewMediaRelPath(oldRelRaw)
		if err != nil || strings.EqualFold(oldRel.String(), relPath.String()) {
			return nil
		}
		// 保护其他共存版本正在引用的同一相对路径，绝不在 VersionMode=="all" 共存时误删另一版本文件
		for otherVID, otherVP := range sub.VersionProgress {
			if otherVID == vid || otherVP.ExistingRelPaths == nil {
				continue
			}
			if otherRelRaw := strings.TrimSpace(otherVP.ExistingRelPaths[epKey]); otherRelRaw != "" {
				if otherRel, oerr := domain.NewMediaRelPath(otherRelRaw); oerr == nil && strings.EqualFold(otherRel.String(), oldRel.String()) {
					return nil
				}
			}
		}
		oldVariant := detectPathVariantBase(variantMatcher, oldRel.String())
		if !strings.EqualFold(oldVariant, curVariant) {
			return nil
		}
		if destIsCloud {
			destCloudSlug := normalizeCloudStorageSlug(dirRule.DestStorage)
			if !isCloudStorageLabel(destCloudSlug) {
				destCloudSlug = "u115"
			}
			oldCloud := ""
			if cp, cerr := proj.CloudPath(oldRel); cerr == nil {
				oldCloud = normalizeWiringCloudPath(cp)
			}
			oldFID := ""
			oldStrm := ""
			oldDestStorage := ""
			oldIsDir := false
			if strmRec, serr := deps.DB.GetStrmByRelPath(ctx, oldRel.String()); serr == nil && strmRec != nil {
				if cp := normalizeWiringCloudPath(strmRec.CloudPath); cp != "" {
					oldCloud = cp
				}
				oldFID = strings.TrimSpace(strmRec.RemoteFileID)
				oldStrm = strings.TrimSpace(strmRec.StrmPath)
				if s := normalizeCloudStorageSlug(strmRec.StorageSlug); isCloudStorageLabel(s) {
					oldDestStorage = s
				}
			}
			if oldFID == "" || oldStrm == "" || oldDestStorage == "" {
				if strmRec, serr := deps.DB.GetStrmByCloudPath(ctx, oldCloud); serr == nil && strmRec != nil {
					if oldFID == "" {
						oldFID = strings.TrimSpace(strmRec.RemoteFileID)
					}
					if oldStrm == "" {
						oldStrm = strings.TrimSpace(strmRec.StrmPath)
					}
					if oldDestStorage == "" {
						if s := normalizeCloudStorageSlug(strmRec.StorageSlug); isCloudStorageLabel(s) {
							oldDestStorage = s
						}
					}
				}
			}
			if oldFID == "" || oldDestStorage == "" {
				if rows, herr := deps.DB.FindSuccessfulTransferHistoryByMediaEpisode(ctx, tmdbID, string(media.Type), seasonStr, epStr, 20); herr == nil {
					for _, h := range rows {
						hCloud := normalizeWiringCloudPath(firstNonEmptyWiring(h.CloudPath, h.Dest))
						if hCloud == oldCloud {
							if oldFID == "" {
								if fid := extractFileIDFromHistoryItem(h.DestFileItem); fid != "" {
									oldFID = fid
								}
							}
							if oldStrm == "" && strings.TrimSpace(h.StrmPath) != "" {
								oldStrm = strings.TrimSpace(h.StrmPath)
							}
							if oldDestStorage == "" {
								if s := normalizeCloudStorageSlug(h.DestStorage); isCloudStorageLabel(s) {
									oldDestStorage = s
								}
							}
							if isDirHistoryTarget(h.DestFileItem, h.Mode) {
								oldIsDir = true
							}
							break
						}
					}
				}
			}
			if oldDestStorage == "" {
				oldDestStorage = destCloudSlug
			}
			// 仅在同一云存储域且云路径完全相同时跳过（跨云 u115 <-> u139 同路径仍须返回以便清理旧云）
			if oldCloud == "" || (oldCloud == newCloudPath && oldDestStorage == destCloudSlug) {
				return nil
			}
			if oldStrm == "" {
				oldStrm = strings.TrimSpace(deps.TransferChain.ResolveStrmPath(oldCloud, oldRel, proj))
			}
			if oldStrm != "" && (sameWiringLocalPath(oldStrm, srcPath) || sameWiringLocalPath(oldStrm, newStrmPath)) {
				oldStrm = ""
			}
			return []chain.ReplacedTargetSnapshot{{
				Dest:         oldCloud,
				DestStorage:  oldDestStorage,
				RemoteFileID: oldFID,
				CloudPath:    oldCloud,
				StrmPath:     oldStrm,
				IsDir:        oldIsDir,
			}}
		}
		oldLocal := proj.LocalPath(oldRel)
		if oldLocal == "" || sameWiringLocalPath(oldLocal, newLocalPath) || sameWiringLocalPath(oldLocal, srcPath) {
			return nil
		}
		return []chain.ReplacedTargetSnapshot{{
			Dest:        oldLocal,
			DestStorage: "local",
		}}
	}

	// 单版本订阅（天然兼容工作流先入库的 CR 文件）：查全库同剧同季同单集成功记录
	histRows, err := deps.DB.FindSuccessfulTransferHistoryByMediaEpisode(ctx, tmdbID, string(media.Type), seasonStr, epStr, 20)
	if err != nil || len(histRows) == 0 {
		return nil
	}

	destCloudSlug := normalizeCloudStorageSlug(dirRule.DestStorage)
	if destIsCloud && !isCloudStorageLabel(destCloudSlug) {
		destCloudSlug = "u115"
	}

	seen := make(map[string]bool, len(histRows))
	out := make([]chain.ReplacedTargetSnapshot, 0, len(histRows))
	for _, h := range histRows {
		// 严格按 ContentVariant 隔离：优先校验 dest/cloud_path basename，未命中再回退 src basename，
		// 绝不允许正片与 Pure/Plus/Special 等衍生变体互相删旧。
		oldVariant := detectHistoryRowVariant(variantMatcher, firstNonEmptyWiring(h.CloudPath, h.Dest), h.Src)
		if !strings.EqualFold(oldVariant, curVariant) {
			continue
		}
		oldIsCloud := isCloudStorageLabel(h.DestStorage) || strings.TrimSpace(h.CloudPath) != ""
		if oldIsCloud != destIsCloud {
			continue
		}
		if destIsCloud {
			oldCloud := normalizeWiringCloudPath(firstNonEmptyWiring(h.CloudPath, h.Dest))
			if oldCloud == "" {
				continue
			}
			oldFID := extractFileIDFromHistoryItem(h.DestFileItem)
			oldStrm := strings.TrimSpace(h.StrmPath)
			snapDestStorage := normalizeCloudStorageSlug(h.DestStorage)
			if !isCloudStorageLabel(snapDestStorage) {
				snapDestStorage = ""
			}
			if (oldFID == "" || oldStrm == "" || snapDestStorage == "") && h.ID > 0 {
				if strmRec, serr := deps.DB.GetMatchedStrmForTransferHistory(ctx, db.TransferHistoryStrmKey{
					ID:           h.ID,
					Status:       h.Status,
					Dest:         firstNonEmptyWiring(h.CloudPath, h.Dest),
					DestStorage:  h.DestStorage,
					DestFileItem: h.DestFileItem,
					Src:          h.Src,
				}); serr == nil && strmRec != nil {
					if oldFID == "" {
						oldFID = strings.TrimSpace(strmRec.RemoteFileID)
					}
					if oldStrm == "" {
						oldStrm = strings.TrimSpace(strmRec.StrmPath)
					}
					if snapDestStorage == "" {
						if s := normalizeCloudStorageSlug(strmRec.StorageSlug); isCloudStorageLabel(s) {
							snapDestStorage = s
						}
					}
				}
			}
			if oldFID == "" || oldStrm == "" || snapDestStorage == "" {
				if strmRec, serr := deps.DB.GetStrmByCloudPath(ctx, oldCloud); serr == nil && strmRec != nil {
					if oldFID == "" {
						oldFID = strings.TrimSpace(strmRec.RemoteFileID)
					}
					if oldStrm == "" {
						oldStrm = strings.TrimSpace(strmRec.StrmPath)
					}
					if snapDestStorage == "" {
						if s := normalizeCloudStorageSlug(strmRec.StorageSlug); isCloudStorageLabel(s) {
							snapDestStorage = s
						}
					}
				}
			}
			if snapDestStorage == "" {
				snapDestStorage = "u115"
			}
			// 隔离不同云存储域（u115 vs u139）：仅同云且同路径才跳过
			if oldCloud == newCloudPath && snapDestStorage == destCloudSlug {
				continue
			}
			if oldStrm == "" {
				if oldRel, rerr := proj.FromCloud(oldCloud); rerr == nil {
					oldStrm = strings.TrimSpace(deps.TransferChain.ResolveStrmPath(oldCloud, oldRel, proj))
				}
			}
			if oldStrm != "" && (sameWiringLocalPath(oldStrm, srcPath) || sameWiringLocalPath(oldStrm, newStrmPath)) {
				oldStrm = ""
			}
			dedupKey := "cloud:" + snapDestStorage + "|" + oldCloud + "|" + oldFID
			if seen[dedupKey] {
				continue
			}
			seen[dedupKey] = true
			out = append(out, chain.ReplacedTargetSnapshot{
				LogID:        h.ID,
				Dest:         h.Dest,
				DestStorage:  snapDestStorage,
				RemoteFileID: oldFID,
				CloudPath:    oldCloud,
				StrmPath:     oldStrm,
				IsDir:        isDirHistoryTarget(h.DestFileItem, h.Mode),
			})
			continue
		}

		oldDest := strings.TrimSpace(h.Dest)
		if oldDest == "" || sameWiringLocalPath(oldDest, newLocalPath) || sameWiringLocalPath(oldDest, srcPath) {
			continue
		}
		dedupKey := "local:" + filepath.Clean(oldDest)
		if seen[dedupKey] {
			continue
		}
		seen[dedupKey] = true
		out = append(out, chain.ReplacedTargetSnapshot{
			LogID:       h.ID,
			Dest:        oldDest,
			DestStorage: "local",
		})
	}
	return out
}

func isCloudDestPolicy(pol resolvedDirectoryPolicy) bool {
	if isCloudStorageLabel(pol.DestStorage) {
		return true
	}
	return pol.Mode == chain.TransferModeLocalUpload115 ||
		pol.Mode == chain.TransferModeLocalRapid115 ||
		pol.Mode == chain.TransferModeCloud115Move
}

func isCloudStorageLabel(s string) bool {
	low := normalizeCloudStorageSlug(s)
	return low == "u115" || low == "u139"
}

func normalizeWiringCloudPath(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	cleaned := path.Clean("/" + strings.TrimLeft(strings.ReplaceAll(trimmed, "\\", "/"), "/"))
	if cleaned == "/" || cleaned == "." {
		return ""
	}
	return cleaned
}

func firstNonEmptyWiring(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

func sameWiringLocalPath(a, b string) bool {
	ta := strings.TrimSpace(a)
	tb := strings.TrimSpace(b)
	if ta == "" || tb == "" {
		return false
	}
	absA, err1 := filepath.Abs(ta)
	absB, err2 := filepath.Abs(tb)
	if err1 == nil && err2 == nil {
		return filepath.Clean(absA) == filepath.Clean(absB)
	}
	return filepath.Clean(ta) == filepath.Clean(tb)
}

func isDirHistoryTarget(destFileItem any, mode string) bool {
	if m, ok := destFileItem.(map[string]any); ok && m != nil {
		if b, ok := m["is_dir"].(bool); ok && b {
			return true
		}
		if t, ok := m["type"].(string); ok && strings.EqualFold(strings.TrimSpace(t), "dir") {
			return true
		}
	}
	lowMode := strings.ToLower(strings.TrimSpace(mode))
	return strings.Contains(lowMode, "bluray") || strings.Contains(lowMode, "bdmv")
}

func extractFileIDFromHistoryItem(v any) string {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return ""
	}
	for _, key := range []string{"fileid", "file_id", "remote_file_id"} {
		if raw, exists := m[key]; exists && raw != nil {
			switch x := raw.(type) {
			case string:
				if t := strings.TrimSpace(x); t != "" {
					return t
				}
			case float64:
				if x > 0 {
					return strconv.FormatInt(int64(x), 10)
				}
			case int64:
				if x > 0 {
					return strconv.FormatInt(x, 10)
				}
			case int:
				if x > 0 {
					return strconv.Itoa(x)
				}
			}
		}
	}
	return ""
}

// resolveTransferThreads 读取运行期 TRANSFER_THREADS 并发整理协程数（范围 1-16，默认 2）。
func resolveTransferThreads(ctx context.Context, cfgMgr *config.Manager) int {
	const defaultThreads = 2
	if cfgMgr == nil {
		return defaultThreads
	}
	raw, ok := cfgMgr.GetRuntimeEnv(ctx, "TRANSFER_THREADS")
	if !ok || raw == nil {
		return defaultThreads
	}
	var n int
	switch v := raw.(type) {
	case int:
		n = v
	case int64:
		n = int(v)
	case float64:
		n = int(v)
	case string:
		if parsed, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			n = parsed
		}
	}
	if n < 1 {
		return 1
	}
	if n > 16 {
		return 16
	}
	return n
}

func collectLocalVideoFiles(localPath string) []string {
	return chain.CollectLocalVideoFilesForMedia(localPath, domain.MediaTypeUnknown)
}

// filterUnwantedTorrentVideoFiles 结合下载器文件清单的 Wanted 标志，过滤掉因关闭 qB .unwanted 目录或
// Transmission 跨片边界产生的未勾选残留文件，避免将其误整理覆盖媒体库中的完整剧集。
// 当下载器 GetTorrentFiles 返回瞬时错误时向上返回 error，由调用方延后到下一轮重试（fail-closed）。
func filterUnwantedTorrentVideoFiles(
	ctx context.Context,
	dlMgr *downloader.MultiManager,
	dlName, torHash, localTarget string,
	videoFiles []string,
) ([]string, error) {
	if len(videoFiles) == 0 || dlMgr == nil || strings.TrimSpace(torHash) == "" {
		return videoFiles, nil
	}
	drv, err := dlMgr.Get(dlName)
	if err != nil || drv == nil {
		return videoFiles, nil
	}
	dlFiles, err := drv.GetTorrentFiles(ctx, torHash)
	if err != nil {
		return nil, err
	}
	if len(dlFiles) == 0 {
		return videoFiles, nil
	}
	return filterVideoFilesByTorrentWanted(localTarget, videoFiles, dlFiles), nil
}

func filterVideoFilesByTorrentWanted(localTarget string, videoFiles []string, dlFiles []downloader.TorrentFile) []string {
	if len(videoFiles) == 0 || len(dlFiles) == 0 {
		return videoFiles
	}
	cleanTarget := filepath.Clean(localTarget)
	targetBase := filepath.Base(cleanTarget)

	// 计算 dlFiles 是否共享同一个顶层目录前缀（例如用户重命名根目录时 localTarget 的 basename 与 dlFiles 首段不同）
	commonRoot := ""
	commonRootValid := true
	normNames := make([]string, len(dlFiles))
	for i, f := range dlFiles {
		norm := strings.TrimPrefix(path.Clean(strings.ReplaceAll(strings.TrimSpace(f.Name), "\\", "/")), "/")
		normNames[i] = norm
		if !commonRootValid {
			continue
		}
		slashIdx := strings.IndexByte(norm, '/')
		if slashIdx <= 0 {
			commonRootValid = false
			continue
		}
		seg := norm[:slashIdx]
		if commonRoot == "" {
			commonRoot = seg
		} else if commonRoot != seg {
			commonRootValid = false
		}
	}
	if !commonRootValid {
		commonRoot = ""
	}

	unwantedRel := make(map[string]struct{})
	hasAnyWanted := false
	for i, f := range dlFiles {
		if f.Wanted {
			hasAnyWanted = true
			continue
		}
		norm := normNames[i]
		if norm == "" || norm == "." {
			continue
		}
		unwantedRel[norm] = struct{}{}
		if targetBase != "" && targetBase != "." && targetBase != "/" {
			prefix := targetBase + "/"
			if strings.HasPrefix(norm, prefix) {
				unwantedRel[strings.TrimPrefix(norm, prefix)] = struct{}{}
			}
		}
		if commonRoot != "" {
			prefix := commonRoot + "/"
			if strings.HasPrefix(norm, prefix) {
				unwantedRel[strings.TrimPrefix(norm, prefix)] = struct{}{}
			}
		}
	}
	// 无未勾选文件，或异常情况下全量 Wanted=false（防御性不清空），均原样返回
	if len(unwantedRel) == 0 || !hasAnyWanted {
		return videoFiles
	}
	filtered := make([]string, 0, len(videoFiles))
	for _, vf := range videoFiles {
		rel, rerr := filepath.Rel(cleanTarget, vf)
		if rerr == nil && rel != "" && !strings.HasPrefix(rel, "..") {
			relSlash := filepath.ToSlash(rel)
			if relSlash == "." {
				if _, skip := unwantedRel[targetBase]; skip {
					continue
				}
			} else {
				if _, skip := unwantedRel[relSlash]; skip {
					continue
				}
				if targetBase != "" && targetBase != "." && targetBase != "/" {
					if _, skip := unwantedRel[targetBase+"/"+relSlash]; skip {
						continue
					}
				}
				if commonRoot != "" {
					if _, skip := unwantedRel[commonRoot+"/"+relSlash]; skip {
						continue
					}
				}
			}
		}
		filtered = append(filtered, vf)
	}
	return filtered
}

var (
	reDiscPartInPath        = regexp.MustCompile(`(?i)(?:^|[/\\._\-\s\[【(（])(Disc|Disk|Vol(?:ume)?|CD|DVD|BD[\s._\-]?Box|BD|Part|Pt)[\s._\-]*0*(\d{1,3}|[IVX]{1,4})(?:$|[/\\._\-\s\]】)）])`)
	reSpecialStemHint       = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(【（])(SP|OVA|OAD|OAV|Tokuten|特典|Bonus|Special|Extra)[\s._\-]*0*(\d{0,3})(?:$|[\s._\-\]\)】）])`)
	reStandardSECheck       = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])S\d{1,4}[\s._\-]*EP?\d{1,4}`)
	reMultiMoviePackKeyword = regexp.MustCompile(`(?i)(?:trilogy|tetralogy|collection|anthology|complete[\s._\-]*(?:series|collection)|合集|三部曲|四部曲|五部曲|系列|\d+[\s._\-]*movies)`)
)

func isMultiMovieCollectionPackage(videoFiles []string, rootPath string, dlHist *db.DownloadHistoryRow) bool {
	if len(videoFiles) <= 1 {
		return false
	}
	if reMultiMoviePackKeyword.MatchString(rootPath) {
		return true
	}
	if dlHist != nil && reMultiMoviePackKeyword.MatchString(dlHist.TorrentName) {
		return true
	}
	// 非光盘镜像的普通电影多文件（如 3 个不同年份/片名 .mkv），通常是合集包而非多碟单片
	if countDiscVideoEntities(videoFiles) < len(videoFiles) {
		return true
	}
	return false
}

func isMultiDiscSingleMoviePackage(videoFiles []string, rootPath string) bool {
	if len(videoFiles) <= 1 || countDiscVideoEntities(videoFiles) != len(videoFiles) {
		return false
	}
	for _, vf := range videoFiles {
		if extractDiscPartFromRelPath(vf, rootPath) != "" {
			return true
		}
	}
	return false
}

func isDiscVideoFilePath(p string) bool {
	if chain.IsLocalBlurayDir(p) {
		return true
	}
	ext := strings.ToLower(filepath.Ext(p))
	if ext == ".iso" || ext == ".m2ts" || ext == ".vob" {
		return true
	}
	up := strings.ToUpper(filepath.ToSlash(p))
	return strings.Contains(up, "/BDMV/") || strings.Contains(up, "/VIDEO_TS/")
}

func countDiscVideoEntities(files []string) int {
	n := 0
	for _, f := range files {
		if isDiscVideoFilePath(f) {
			n++
		}
	}
	return n
}

func extractDiscPartFromRelPath(filePath, rootPath string) string {
	rel := filepath.Base(filePath)
	if rootPath != "" {
		if r, err := filepath.Rel(rootPath, filePath); err == nil && r != "" && !strings.HasPrefix(r, "..") {
			rel = r
		}
	}
	relSlash := filepath.ToSlash(rel)
	// 从左往右检查子目录段 + 文件名主干（跳过 STREAM/BDMV/VIDEO_TS）
	parts := strings.Split(relSlash, "/")
	for idx, seg := range parts {
		if strings.EqualFold(seg, "STREAM") || strings.EqualFold(seg, "BDMV") || strings.EqualFold(seg, "VIDEO_TS") {
			continue
		}
		target := seg
		if idx == len(parts)-1 {
			target = strings.TrimSuffix(seg, filepath.Ext(seg))
		}
		if m := reDiscPartInPath.FindStringSubmatch(target); m != nil {
			kind := strings.ToLower(strings.TrimSpace(m[1]))
			num := strings.TrimSpace(m[2])
			switch {
			case strings.HasPrefix(kind, "vol"):
				return "Vol" + num
			case strings.HasPrefix(kind, "disc"), strings.HasPrefix(kind, "disk"):
				return "Disc" + num
			case strings.HasPrefix(kind, "cd"):
				return "CD" + num
			case strings.HasPrefix(kind, "dvd"):
				return "DVD" + num
			case strings.HasPrefix(kind, "part"), strings.HasPrefix(kind, "pt"):
				return "Part" + num
			case strings.HasPrefix(kind, "bd"):
				return "BD" + num
			}
		}
	}
	return ""
}

func isBonusOrSpecialRelFile(filePath, rootPath string, parsed *domain.ParsedMedia) bool {
	if parsed != nil && parsed.BeginSeason != nil && *parsed.BeginSeason == 0 {
		return true
	}
	rel := filepath.Base(filePath)
	if rootPath != "" {
		if r, err := filepath.Rel(rootPath, filePath); err == nil && r != "" && !strings.HasPrefix(r, "..") {
			rel = r
		}
	}
	if reStandardSECheck.MatchString(filepath.Base(filePath)) {
		return false
	}
	for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
		low := strings.ToLower(strings.TrimSpace(seg))
		switch low {
		case "sps", "sp", "ova", "oad", "oav", "extras", "extra", "bonus", "specials", "special", "tokuten", "特典":
			return true
		}
	}
	stem := strings.TrimSuffix(filepath.Base(filePath), filepath.Ext(filePath))
	return reSpecialStemHint.MatchString(stem)
}

func isAllDigitsStr(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func isPixInt(n int) bool {
	switch n {
	case 480, 576, 720, 1080, 1440, 2160, 4320:
		return true
	default:
		return false
	}
}

func parseSeasonNumFromHistStr(seasons string) int {
	s := strings.TrimSpace(strings.ToUpper(seasons))
	s = strings.TrimPrefix(s, "S")
	if idx := strings.IndexAny(s, "-, "); idx > 0 {
		s = s[:idx]
	}
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err == nil && n > 0 {
		return n
	}
	return 0
}

// ensureUniqueBatchRelPath 保证同一种子内多个无集号特典/多碟/衍生文件绝不因渲染路径重名相互覆盖。
func ensureUniqueBatchRelPath(rel domain.MediaRelPath, used map[string]int, vf, rootPath string) domain.MediaRelPath {
	raw := rel.String()
	key := strings.ToLower(raw)
	if used[key] == 0 {
		used[key] = 1
		return rel
	}
	// 先尝试提取相对路径里的特典/碟号标记（如 SP01 / OVA02 / Menu01 / Extra01 / Disc2）插在扩展名前；
	// 注意 BDMV 原盘目标目录无视频扩展名，避免 path.Ext 误把含点号的目录名（如 S.H.I.E.L.D. / Vol.1）截断。
	ext := path.Ext(raw)
	if !chain.IsSupportedLocalVideoExt(ext) {
		ext = ""
	}
	stem := strings.TrimSuffix(raw, ext)
	suffixTag := ""
	baseStem := strings.TrimSuffix(filepath.Base(vf), filepath.Ext(vf))
	if m := reSpecialStemHint.FindStringSubmatch(baseStem); m != nil {
		label := strings.TrimSpace(m[1])
		num := strings.TrimSpace(m[2])
		if num != "" {
			suffixTag = "-" + label + num
		} else {
			suffixTag = "-" + label
		}
	} else if part := extractDiscPartFromRelPath(vf, rootPath); part != "" && !strings.Contains(strings.ToLower(stem), strings.ToLower(part)) {
		suffixTag = "-" + part
	}

	if suffixTag != "" {
		cand := stem + suffixTag + ext
		if used[strings.ToLower(cand)] == 0 {
			if nextRel, err := domain.NewMediaRelPath(cand); err == nil {
				used[strings.ToLower(cand)] = 1
				return nextRel
			}
		}
	}
	for n := 2; n < 1000; n++ {
		cand := fmt.Sprintf("%s%s-part%d%s", stem, suffixTag, n, ext)
		if used[strings.ToLower(cand)] == 0 {
			if nextRel, err := domain.NewMediaRelPath(cand); err == nil {
				used[strings.ToLower(cand)] = 1
				return nextRel
			}
		}
	}
	return rel
}

func enrichParsedFromTorrentName(dst, src *domain.ParsedMedia, isSimOrBare, isSingleFile bool) {
	if dst == nil || src == nil {
		return
	}
	if isSimOrBare {
		if src.Title != "" {
			dst.Title = src.Title
		}
		if dst.CNName == "" && src.CNName != "" {
			dst.CNName = src.CNName
		}
		if dst.ENName == "" && src.ENName != "" {
			dst.ENName = src.ENName
		}
		if dst.SubtitleCNName == "" && src.SubtitleCNName != "" {
			dst.SubtitleCNName = src.SubtitleCNName
		}
	}
	if dst.Type == "" || dst.Type == domain.MediaTypeUnknown {
		dst.Type = src.Type
	}
	if dst.Year == "" {
		dst.Year = src.Year
	}
	if dst.BeginSeason == nil && src.BeginSeason != nil {
		s := *src.BeginSeason
		dst.BeginSeason = &s
	}
	if isSingleFile && dst.BeginEpisode == nil && src.BeginEpisode != nil {
		e := *src.BeginEpisode
		dst.BeginEpisode = &e
		if dst.EndEpisode == nil && src.EndEpisode != nil {
			e2 := *src.EndEpisode
			dst.EndEpisode = &e2
		}
	}
	if (isSingleFile || isSimOrBare) &&
		(dst.ContentVariant == "" || dst.ContentVariant == domain.VariantMain) &&
		src.ContentVariant != "" && src.ContentVariant != domain.VariantMain {
		dst.ContentVariant = src.ContentVariant
	}
	if dst.ResourcePix == "" {
		dst.ResourcePix = src.ResourcePix
	}
	if dst.ResourceType == "" {
		dst.ResourceType = src.ResourceType
	}
	if dst.ResourceEffect == "" {
		dst.ResourceEffect = src.ResourceEffect
	}
	if dst.DynamicRange == "" {
		dst.DynamicRange = src.DynamicRange
	}
	if dst.DVProfile == "" {
		dst.DVProfile = src.DVProfile
	}
	if dst.VideoEncode == "" {
		dst.VideoEncode = src.VideoEncode
	}
	if dst.VideoBit == "" {
		dst.VideoBit = src.VideoBit
	}
	if dst.AudioEncode == "" {
		dst.AudioEncode = src.AudioEncode
	}
	if dst.AudioChannels == "" {
		dst.AudioChannels = src.AudioChannels
	}
	if dst.WebSource == "" {
		dst.WebSource = src.WebSource
	}
	if dst.Edition == "" {
		dst.Edition = src.Edition
	}
	if dst.ResourceTeam == "" {
		dst.ResourceTeam = src.ResourceTeam
	}
	if dst.ReleaseGroupSource == "" {
		dst.ReleaseGroupSource = src.ReleaseGroupSource
	}
	if len(dst.SubtitleTags) == 0 && len(src.SubtitleTags) > 0 {
		dst.SubtitleTags = append([]string(nil), src.SubtitleTags...)
	}
	if len(dst.AudioTags) == 0 && len(src.AudioTags) > 0 {
		dst.AudioTags = append([]string(nil), src.AudioTags...)
	}
}

func asSlogLogger(v any) *slog.Logger {
	if l, ok := v.(*slog.Logger); ok {
		return l
	}
	return nil
}

func isSupportedVideoFile(p string) bool {
	base := filepath.Base(p)
	if strings.HasPrefix(base, ".") {
		return false
	}
	return chain.IsSupportedLocalVideoExt(filepath.Ext(base))
}

func buildDirChainForFile(filePath, rootPath string) []string {
	slash := strings.ToUpper(filepath.ToSlash(filePath))
	rBase := ""
	if rootPath != "" {
		if rb := strings.TrimSpace(filepath.Base(rootPath)); rb != "" && rb != "." && rb != "/" {
			rBase = rb
		}
	}
	if chain.IsLocalBlurayDir(filePath) {
		cleanFile := filepath.Clean(filePath)
		cleanRoot := filepath.Clean(rootPath)
		var chainDirs []string
		if rootPath != "" && cleanFile != cleanRoot {
			dir := filepath.Dir(cleanFile)
			if base := strings.TrimSpace(filepath.Base(dir)); base != "" && base != "." && base != "/" {
				chainDirs = append(chainDirs, base)
			}
			if rBase != "" && (len(chainDirs) == 0 || chainDirs[0] != rBase) {
				chainDirs = append(chainDirs, rBase)
			}
		}
		return chainDirs
	}
	if strings.Contains(slash, "/BDMV/") || strings.HasSuffix(slash, "/BDMV") {
		return extractDiscDirChainForFile(filePath, "BDMV", rBase)
	}
	if strings.Contains(slash, "/VIDEO_TS/") || strings.HasSuffix(slash, "/VIDEO_TS") {
		return extractDiscDirChainForFile(filePath, "VIDEO_TS", rBase)
	}
	dir := filepath.Dir(filePath)
	var chainDirs []string
	if base := strings.TrimSpace(filepath.Base(dir)); base != "" && base != "." && base != "/" {
		chainDirs = append(chainDirs, base)
	}
	if rBase != "" && (len(chainDirs) == 0 || chainDirs[0] != rBase) {
		chainDirs = append(chainDirs, rBase)
	}
	return chainDirs
}

// extractDiscDirChainForFile 在路径包含 /BDMV/ 或 /VIDEO_TS/ 时，沿路径向上越过光盘内部结构目录
// （STREAM / PLAYLIST / CLIPINF / BDMV / VIDEO_TS / CERTIFICATE）提取真实作品目录名，
// 绝不丢弃真实作品父目录去盲用 rootPath 基名（防止监控根目录名如 Movie 污染识别）。
func extractDiscDirChainForFile(filePath, marker, fallbackRootBase string) []string {
	clean := filepath.Clean(strings.TrimSpace(filePath))
	parts := strings.Split(filepath.ToSlash(clean), "/")
	markerIdx := -1
	for i := len(parts) - 1; i >= 0; i-- {
		if strings.EqualFold(strings.TrimSpace(parts[i]), marker) {
			markerIdx = i
			break
		}
	}
	var out []string
	if markerIdx > 0 {
		workBase := strings.TrimSpace(parts[markerIdx-1])
		// 若原盘直接父目录仅为纯分碟名（如 Disc 1 / Vol 2），再向上提取一层真实合集/作品名放到更内侧供优先识别
		if workBase != "" && workBase != "." && workBase != "/" {
			isBareDisc := chain.NormalizeBlurayDiscFolder(workBase) != "" && len(workBase) <= 16
			if isBareDisc && markerIdx >= 2 {
				grandBase := strings.TrimSpace(parts[markerIdx-2])
				if grandBase != "" && grandBase != "." && grandBase != "/" {
					out = append(out, workBase, grandBase, marker)
					return out
				}
			}
			out = append(out, workBase, marker)
			return out
		}
	}
	if fallbackRootBase != "" {
		return []string{fallbackRootBase, marker}
	}
	return []string{marker}
}

// buildDirChainUnderMonitorRoot 专为目录监控构造相对父目录链：
// 严格仅截取 scanRoot 之下（不含 filepath.Base(scanRoot)）的相对路径段，
// 彻底杜绝监控根目录名（如 Movie / TV / Downloads）泄漏进识别器 DirChain。
func buildDirChainUnderMonitorRoot(filePath, scanRoot string) []string {
	cleanFile := filepath.Clean(strings.TrimSpace(filePath))
	cleanRoot := filepath.Clean(strings.TrimSpace(scanRoot))
	if cleanFile == "" || cleanFile == "." || cleanFile == "/" {
		return nil
	}
	if cleanRoot != "" && cleanRoot != "." && cleanFile == cleanRoot {
		return nil
	}
	parentDir := filepath.Dir(cleanFile)
	if cleanRoot == "" || cleanRoot == "." {
		base := strings.TrimSpace(filepath.Base(parentDir))
		if base == "" || base == "." || base == "/" {
			return nil
		}
		return []string{base}
	}
	rel, err := filepath.Rel(cleanRoot, parentDir)
	if err != nil || rel == "" || rel == "." || strings.HasPrefix(rel, "..") {
		return nil
	}
	rawSegs := strings.Split(filepath.ToSlash(rel), "/")
	out := make([]string, 0, len(rawSegs))
	for _, seg := range rawSegs {
		s := strings.TrimSpace(seg)
		if s == "" || s == "." {
			continue
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func buildFallbackMediaInfo(
	parsed *domain.ParsedMedia,
	sub *chain.SubscribeRecord,
	dlHist *db.DownloadHistoryRow,
	boundTMDBID int,
	boundType domain.MediaType,
) *domain.MediaInfo {
	mType := boundType
	if mType == "" || mType == domain.MediaTypeUnknown {
		mType = parsed.Type
	}
	if mType == "" || mType == domain.MediaTypeUnknown {
		if sub != nil && sub.Type != "" {
			mType = sub.Type
		} else if dlHist != nil && domain.NormalizeMediaType(dlHist.Type) != domain.MediaTypeUnknown {
			mType = domain.NormalizeMediaType(dlHist.Type)
		} else if parsed.BeginSeason != nil || parsed.BeginEpisode != nil || len(parsed.EpisodeList) > 0 {
			mType = domain.MediaTypeTV
		} else {
			mType = domain.MediaTypeMovie
		}
	}
	title := ""
	year := ""
	tmdbID := boundTMDBID
	imdbID := ""
	cat := ""
	if sub != nil {
		title = strings.TrimSpace(sub.Name)
		year = strings.TrimSpace(sub.Year)
		if tmdbID <= 0 {
			tmdbID = sub.TMDBID
		}
		imdbID = strings.TrimSpace(sub.IMDBID)
		cat = strings.TrimSpace(sub.MediaCategory)
	}
	if dlHist != nil {
		if title == "" {
			title = strings.TrimSpace(dlHist.Title)
		}
		if year == "" {
			year = strings.TrimSpace(dlHist.Year)
		}
		if tmdbID <= 0 {
			tmdbID = dlHist.TMDBID
		}
	}
	if title == "" {
		title = strings.TrimSpace(parsed.Title)
	}
	if year == "" {
		year = strings.TrimSpace(parsed.Year)
	}
	if tmdbID <= 0 && parsed.ExplicitTMDBID != nil && *parsed.ExplicitTMDBID > 0 {
		tmdbID = *parsed.ExplicitTMDBID
	}
	if title == "" {
		title = strings.TrimSuffix(filepath.Base(parsed.OrgString), filepath.Ext(parsed.OrgString))
	}
	if year != "" {
		for _, suffix := range []string{" (" + year + ")", "（" + year + "）", " [" + year + "]", " " + year} {
			if strings.HasSuffix(title, suffix) {
				title = strings.TrimSpace(strings.TrimSuffix(title, suffix))
				break
			}
		}
	}
	info := &domain.MediaInfo{
		Type:     mType,
		Title:    title,
		Year:     year,
		TMDBID:   tmdbID,
		IMDBID:   imdbID,
		Category: cat,
	}
	// 当离线或元数据源临时不可用且订阅无预设二级分类时，利用词法/假名特征安全兜底日番，防止错落欧美剧
	if info.Category == "" && (parsed.Dialect == domain.DialectAnime || parsed.JPName != "") {
		info.GenreIDs = []int{16}
		info.OriginCountry = []string{"JP"}
		info.OriginalLanguage = "ja"
	}
	return info
}

func extractEpisodesFromParsed(parsed *domain.ParsedMedia) []int {
	if parsed == nil {
		return nil
	}
	if len(parsed.EpisodeList) > 0 {
		out := make([]int, 0, len(parsed.EpisodeList))
		for _, ep := range parsed.EpisodeList {
			if ep >= 0 {
				out = append(out, ep)
			}
		}
		if len(out) > 0 {
			sort.Ints(out)
			return out
		}
	}
	if parsed.BeginEpisode != nil && *parsed.BeginEpisode >= 0 {
		start := *parsed.BeginEpisode
		end := start
		if parsed.EndEpisode != nil && *parsed.EndEpisode >= start {
			end = *parsed.EndEpisode
		}
		out := make([]int, 0, end-start+1)
		for ep := start; ep <= end; ep++ {
			out = append(out, ep)
		}
		return out
	}
	return nil
}

func buildStandardMediaRelPath(
	ctx context.Context,
	database *db.DB,
	catMatcher *metainfo.CategoryMatcher,
	parsed *domain.ParsedMedia,
	media *domain.MediaInfo,
	filePath string,
	renameHooks ...domain.TransferRenameHookInvoker,
) (domain.MediaRelPath, error) {
	var inv domain.TransferRenameHookInvoker
	if len(renameHooks) > 0 {
		inv = renameHooks[0]
	}
	return buildStandardMediaRelPathWithFlags(ctx, database, catMatcher, parsed, media, filePath, false, false, true, inv)
}

func buildStandardMediaRelPathWithFlags(
	ctx context.Context,
	database *db.DB,
	catMatcher *metainfo.CategoryMatcher,
	parsed *domain.ParsedMedia,
	media *domain.MediaInfo,
	filePath string,
	overrideFlags bool,
	overrideTypeFolder bool,
	overrideCatFolder bool,
	renameHooks ...domain.TransferRenameHookInvoker,
) (domain.MediaRelPath, error) {
	ext := filepath.Ext(filePath)
	if ext == "" {
		ext = ".mkv"
	}
	if len(renameHooks) > 0 && parsed != nil && parsed.CorrectionStage != "transfer" {
		if inv, ok := renameHooks[0].(domain.MediaCorrectionHookInvoker); ok {
			domain.ApplyMediaCorrection(ctx, inv, parsed, media, "transfer", filepath.Base(filePath), "", "", nil)
		}
	}
	mType := domain.MediaTypeMovie
	if media != nil && media.Type != "" && media.Type != domain.MediaTypeUnknown {
		mType = media.Type
	} else if parsed != nil && parsed.Type != "" && parsed.Type != domain.MediaTypeUnknown {
		mType = parsed.Type
	}

	// 预先补齐二级分类，使模板 {{category}} 与 transfer.rename 插件（如 SmartRename）均能准确命中分类模板组
	cat := ""
	if catMatcher != nil && media != nil {
		cat = strings.TrimSpace(media.Category)
		if cat == "" {
			cat = strings.TrimSpace(catMatcher.MatchMediaInfo(media))
			if cat != "" {
				media.Category = cat
			}
		}
	} else if media != nil {
		cat = strings.TrimSpace(media.Category)
	}

	tpl := ""
	if database != nil {
		key := "MOVIE_RENAME_FORMAT"
		if mType == domain.MediaTypeTV {
			key = "TV_RENAME_FORMAT"
		}
		for _, dbKey := range []string{"Env:" + key, key} {
			if v, ok, _ := database.GetConfig(ctx, dbKey); ok {
				if str, isStr := v.(string); isStr && strings.TrimSpace(str) != "" {
					tpl = strings.TrimSpace(str)
					break
				}
			}
		}
	}
	if tpl == "" {
		if mType == domain.MediaTypeTV {
			tpl = metainfo.TVLibraryFormat
		} else {
			tpl = metainfo.MovieLibraryFormat
		}
	}

	ctxMap := metainfo.BuildRenameContext(parsed, media, ext)
	usedTpl := tpl
	rendered, err := metainfo.RenderRenamePath(tpl, ctxMap, "")
	if err != nil || strings.TrimSpace(rendered) == "" {
		// 渲染异常时回退默认库格式再试一次
		fallbackTpl := metainfo.MovieLibraryFormat
		if mType == domain.MediaTypeTV {
			fallbackTpl = metainfo.TVLibraryFormat
		}
		if fallbackTpl != tpl {
			usedTpl = fallbackTpl
			rendered, err = metainfo.RenderRenamePath(fallbackTpl, ctxMap, "")
		}
		if err != nil || strings.TrimSpace(rendered) == "" {
			return domain.NewMediaRelPath(filepath.Base(filePath))
		}
	}
	if len(renameHooks) > 0 && renameHooks[0] != nil {
		rendered = metainfo.ApplyTransferRenameHook(ctx, renameHooks[0], usedTpl, ctxMap, media, rendered, "")
	}
	useTypeFolder, useCatFolder := overrideTypeFolder, overrideCatFolder
	if !overrideFlags {
		useTypeFolder, useCatFolder = resolveDirFolderFlagsFromDB(ctx, database)
	}
	var prefixes []string
	if useTypeFolder {
		if mType == domain.MediaTypeTV {
			prefixes = append(prefixes, "电视剧")
		} else {
			prefixes = append(prefixes, "电影")
		}
	}
	if useCatFolder && cat != "" {
		prefixes = append(prefixes, cat)
	}
	if len(prefixes) > 0 {
		return domain.NewMediaRelPath(strings.Join(prefixes, "/") + "/" + strings.TrimLeft(rendered, "/"))
	}
	return domain.NewMediaRelPath(rendered)
}

func resolveDirFolderFlagsFromDB(ctx context.Context, database *db.DB) (useTypeFolder bool, useCatFolder bool) {
	useTypeFolder = false
	useCatFolder = true
	if database == nil {
		return useTypeFolder, useCatFolder
	}
	if raw, ok, _ := database.GetConfig(ctx, "Directories"); ok {
		if arr, ok := raw.([]any); ok {
			for _, item := range arr {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if v, exists := m["library_type_folder"]; exists {
					if b, isB := v.(bool); isB {
						useTypeFolder = b
					}
				}
				if v, exists := m["library_category_folder"]; exists {
					if b, isB := v.(bool); isB {
						useCatFolder = b
					}
				}
				break
			}
		}
	}
	return useTypeFolder, useCatFolder
}

func firstMapString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k]; ok && v != nil {
			switch x := v.(type) {
			case string:
				if s := strings.TrimSpace(x); s != "" {
					return s
				}
			case float64:
				if x != 0 {
					return fmt.Sprintf("%.0f", x)
				}
			case int:
				if x != 0 {
					return fmt.Sprintf("%d", x)
				}
			case int64:
				if x != 0 {
					return fmt.Sprintf("%d", x)
				}
			}
		}
	}
	return ""
}

func appendUniqueIntVal(slice []int, v int) []int {
	for _, x := range slice {
		if x == v {
			return slice
		}
	}
	return append(slice, v)
}

func normalizeTransferVariant(v domain.ContentVariant) string {
	s := strings.TrimSpace(string(v))
	if s == "" || strings.EqualFold(s, string(domain.VariantMain)) || strings.EqualFold(s, "Main") {
		return ""
	}
	return s
}

func loadContentVariantRulesFromDB(ctx context.Context, database *db.DB) []string {
	if database == nil {
		return nil
	}
	raw, ok, err := database.GetConfig(ctx, "ContentVariantRules")
	if err != nil || !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, s := range v {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, it := range v {
			if s, ok := it.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	default:
		return nil
	}
}

func loadContentVariantMatcherFromDB(ctx context.Context, database *db.DB) *metainfo.ContentVariantMatcher {
	return metainfo.GetContentVariantMatcher(loadContentVariantRulesFromDB(ctx, database))
}

func detectPathVariantBase(matcher *metainfo.ContentVariantMatcher, rawPath string) string {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return ""
	}
	base := trimmed
	if idx := strings.LastIndexAny(base, `/\`); idx >= 0 {
		base = base[idx+1:]
	}
	base = strings.TrimSpace(base)
	if base == "" {
		return ""
	}
	if matcher == nil {
		matcher = metainfo.GetContentVariantMatcher(nil)
	}
	return normalizeTransferVariant(matcher.Match(base))
}

func detectHistoryRowVariant(matcher *metainfo.ContentVariantMatcher, destOrCloudPath, srcPath string) string {
	if v := detectPathVariantBase(matcher, destOrCloudPath); v != "" {
		return v
	}
	return detectPathVariantBase(matcher, srcPath)
}
