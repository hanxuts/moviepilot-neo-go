package domain

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// HTTP 状态码语义常量（保持 L0 零 net/http 导入依赖）。
const (
	PathStatusOK          = 0
	PathStatusBadRequest  = 400
	PathStatusForbidden   = 403
	PathStatusNotFound    = 404
)

var (
	blockedSystemPrefixes = []string{
		"/etc", "/private/etc", "/proc", "/sys", "/dev", "/boot",
		"/sbin", "/usr/sbin", "/usr/bin", "/bin", "/lib", "/lib64",
		"/var/run", "/run", "/var/log", "/var/lib", "/root", "/app",
		"/config",
	}
	blockedPathSegments = map[string]bool{
		".ssh": true, ".gnupg": true, ".aws": true, ".kube": true, ".git": true,
	}
	blockedFileNames = map[string]bool{
		"user.db": true, "user.db-wal": true, "user.db-shm": true,
		"app.env": true, ".env": true, ".initial_admin_password": true,
		".htpasswd": true, ".netrc": true, "passwd": true, "shadow": true,
		"sudoers": true, "id_rsa": true, "id_ed25519": true, "id_ecdsa": true,
		"authorized_keys": true, "known_hosts": true, "credentials": true,
	}
)

// PathGuardOptions 配置本地路径安全校验的动态保护目录、保护文件与豁免子目录（如默认 STRM 子目录）。
type PathGuardOptions struct {
	AllowRootList   bool
	MustExist       bool
	ProtectedDirs   []string
	ProtectedFiles  []string
	AllowedSubtrees []string
}

// HasDotDotSegment 检查原始路径是否包含 ".." 穿越段（兼容正反斜杠）。
func HasDotDotSegment(raw string) bool {
	replaced := strings.ReplaceAll(raw, `\`, "/")
	for _, seg := range strings.Split(replaced, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

const maxSymlinkEvalHops = 40

// EvalNearestExistingSymlinks 解析路径或其最近已存在祖先目录的符号链接真实路径。
// 遇到悬空符号链接（dangling symlink，指向不存在的目标文件或目录）时，仍沿 os.Readlink 逐跳展开真实目标并拼接剩余后缀；
// 遇到符号链接循环或不可解析错误时 Fail-Closed 返回 error。
func EvalNearestExistingSymlinks(clean string) (string, error) {
	trimmed := strings.TrimSpace(clean)
	if trimmed == "" {
		return "", nil
	}
	curPath := filepath.Clean(trimmed)
	if !filepath.IsAbs(curPath) {
		if resolved, err := filepath.EvalSymlinks(curPath); err == nil {
			return filepath.Clean(resolved), nil
		}
		absPath, err := filepath.Abs(curPath)
		if err != nil {
			return "", err
		}
		curPath = filepath.Clean(absPath)
	}

	hops := 0
	for {
		vol := filepath.VolumeName(curPath)
		rest := strings.TrimPrefix(curPath, vol)
		sep := string(os.PathSeparator)
		prefix := vol + sep
		rawSegs := strings.Split(strings.TrimPrefix(rest, sep), sep)
		segs := make([]string, 0, len(rawSegs))
		for _, s := range rawSegs {
			if s != "" && s != "." {
				segs = append(segs, s)
			}
		}

		resolved := prefix
		restarted := false
		for i, seg := range segs {
			next := filepath.Join(resolved, seg)
			info, err := os.Lstat(next)
			if err != nil {
				if os.IsNotExist(err) {
					tail := append([]string{resolved}, segs[i:]...)
					return filepath.Clean(filepath.Join(tail...)), nil
				}
				return "", err
			}
			if info.Mode()&os.ModeSymlink != 0 {
				hops++
				if hops > maxSymlinkEvalHops {
					return "", fmt.Errorf("符号链接层级过深或存在循环: %s", clean)
				}
				target, rerr := os.Readlink(next)
				if rerr != nil {
					return "", rerr
				}
				var baseTarget string
				if filepath.IsAbs(target) {
					baseTarget = filepath.Clean(target)
				} else {
					baseTarget = filepath.Clean(filepath.Join(resolved, target))
				}
				if i+1 < len(segs) {
					parts := append([]string{baseTarget}, segs[i+1:]...)
					curPath = filepath.Clean(filepath.Join(parts...))
				} else {
					curPath = baseTarget
				}
				restarted = true
				break
			}
			resolved = next
		}
		if !restarted {
			return filepath.Clean(resolved), nil
		}
	}
}

func normalizePathVariantsStrict(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	absPath, err := filepath.Abs(trimmed)
	if err != nil {
		absPath = filepath.Clean(trimmed)
	}
	absClean := filepath.Clean(absPath)
	out := []string{absClean}
	realPath, rerr := EvalNearestExistingSymlinks(absClean)
	if rerr != nil {
		return out, rerr
	}
	realClean := filepath.Clean(realPath)
	if realClean != "" && realClean != absClean {
		out = append(out, realClean)
	}
	return out, nil
}

// NormalizePathVariants 返回目标路径的绝对 Clean 形式与符号链接解析后的真实路径变体。
func NormalizePathVariants(raw string) []string {
	out, _ := normalizePathVariantsStrict(raw)
	return out
}

// PathSameOrUnder 判断 candidate 是否等于 root 或位于 root 子目录内（大小写不敏感、规范化斜杠）。
func PathSameOrUnder(candidate, root string) bool {
	c := strings.ToLower(filepath.ToSlash(filepath.Clean(candidate)))
	p := strings.ToLower(filepath.ToSlash(filepath.Clean(root)))
	if p == "" || p == "/" || p == "." {
		return false
	}
	return c == p || strings.HasPrefix(c, p+"/")
}

func isWithinAllowedSubtrees(candVariants []string, allowedSubtrees []string) bool {
	if len(allowedSubtrees) == 0 || len(candVariants) == 0 {
		return false
	}
	var allowedVariants []string
	for _, sub := range allowedSubtrees {
		allowedVariants = append(allowedVariants, NormalizePathVariants(sub)...)
	}
	if len(allowedVariants) == 0 {
		return false
	}
	// 所有候选变体（含符号链接目标）均必须落在允许豁免的子树之内，且不得命中敏感文件名或隐藏凭证段
	for _, cand := range candVariants {
		matched := false
		for _, allow := range allowedVariants {
			if PathSameOrUnder(cand, allow) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// IsBlockedSensitivePath 判断目标路径是否命中系统敏感目录、敏感文件名或动态配置的 ConfigDir / DB 文件。
func IsBlockedSensitivePath(p string, opts PathGuardOptions) bool {
	clean := filepath.Clean(p)
	low := strings.ToLower(filepath.ToSlash(clean))
	if clean == "/" || clean == "." {
		return true
	}
	for _, seg := range strings.Split(low, "/") {
		if blockedPathSegments[seg] {
			return true
		}
	}
	base := strings.ToLower(filepath.Base(clean))
	if blockedFileNames[base] ||
		strings.HasSuffix(base, ".db") ||
		strings.HasSuffix(base, ".sqlite") ||
		strings.HasSuffix(base, ".sqlite3") ||
		strings.HasSuffix(base, ".pem") ||
		strings.HasSuffix(base, ".key") {
		return true
	}

	candVariants, verr := normalizePathVariantsStrict(clean)
	if verr != nil {
		return true
	}
	if isWithinAllowedSubtrees(candVariants, opts.AllowedSubtrees) {
		return false
	}

	for _, cand := range candVariants {
		candLow := strings.ToLower(filepath.ToSlash(cand))
		for _, pref := range blockedSystemPrefixes {
			if candLow == pref || strings.HasPrefix(candLow, pref+"/") {
				return true
			}
		}
	}

	var cfgDirs, dbFiles []string
	for _, d := range opts.ProtectedDirs {
		cfgDirs = append(cfgDirs, NormalizePathVariants(d)...)
	}
	for _, f := range opts.ProtectedFiles {
		dbFiles = append(dbFiles, NormalizePathVariants(f)...)
	}
	for _, cand := range candVariants {
		for _, dir := range cfgDirs {
			if PathSameOrUnder(cand, dir) {
				return true
			}
		}
		for _, f := range dbFiles {
			if PathSameOrUnder(cand, f) {
				return true
			}
		}
	}
	return false
}

// IsProtectedOrAncestorPath 判断目标路径本身或其子树是否包含任何系统敏感目录、ConfigDir 或数据库文件。
func IsProtectedOrAncestorPath(rawPath string, opts PathGuardOptions) bool {
	clean := filepath.Clean(rawPath)
	if clean == "/" || clean == "." {
		return true
	}
	if IsBlockedSensitivePath(clean, opts) {
		return true
	}
	candVariants, verr := normalizePathVariantsStrict(clean)
	if verr != nil {
		return true
	}
	if isWithinAllowedSubtrees(candVariants, opts.AllowedSubtrees) {
		return false
	}
	protected := make([]string, 0, len(blockedSystemPrefixes)+len(opts.ProtectedDirs)+len(opts.ProtectedFiles))
	protected = append(protected, blockedSystemPrefixes...)
	for _, d := range opts.ProtectedDirs {
		protected = append(protected, NormalizePathVariants(d)...)
	}
	for _, f := range opts.ProtectedFiles {
		protected = append(protected, NormalizePathVariants(f)...)
	}
	for _, cand := range candVariants {
		for _, prot := range protected {
			if PathSameOrUnder(cand, prot) || PathSameOrUnder(prot, cand) {
				return true
			}
		}
	}
	return false
}

// ValidateSafeLocalPath 校验本地路径：必须是绝对路径、无 NUL/.. 路径穿越、不命中敏感目录（含符号链接真实目标）。
func ValidateSafeLocalPath(rawPath string, opts PathGuardOptions) (string, int, string) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		if opts.AllowRootList {
			return "/", PathStatusOK, ""
		}
		return "", PathStatusBadRequest, "缺少有效路径"
	}
	if strings.ContainsRune(trimmed, '\x00') {
		return "", PathStatusBadRequest, "非法路径"
	}
	if HasDotDotSegment(trimmed) {
		return "", PathStatusForbidden, "非法路径：禁止路径穿越"
	}
	clean := filepath.Clean(trimmed)
	if !filepath.IsAbs(clean) {
		return "", PathStatusBadRequest, "仅支持绝对路径"
	}
	if clean == "/" {
		if opts.AllowRootList {
			return "/", PathStatusOK, ""
		}
		return "", PathStatusBadRequest, "禁止对根目录执行写删改操作"
	}
	if IsBlockedSensitivePath(clean, opts) {
		return "", PathStatusForbidden, "禁止访问或操作敏感路径"
	}
	if opts.MustExist {
		if _, lerr := os.Lstat(clean); lerr != nil {
			if os.IsNotExist(lerr) {
				return "", PathStatusNotFound, "路径不存在"
			}
			return "", PathStatusForbidden, "无法访问目标路径"
		}
	}
	realTarget, err := EvalNearestExistingSymlinks(clean)
	if err != nil {
		return "", PathStatusForbidden, "无法解析符号链接目标路径"
	}
	if realTarget != "/" && IsBlockedSensitivePath(realTarget, opts) {
		return "", PathStatusForbidden, "禁止通过符号链接操作敏感路径"
	}
	return clean, PathStatusOK, ""
}

// ValidatePathStrictlyUnderRoots 校验 targetPath 为合法绝对路径（不含 ..），且（解析符号链接后）严格位于至少一个允许根目录的子路径下（不等于根目录本身）。
func ValidatePathStrictlyUnderRoots(targetPath string, allowedRoots ...string) (string, error) {
	trimmed := strings.TrimSpace(targetPath)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') {
		return "", errors.New("目标路径为空或包含非法字符")
	}
	if HasDotDotSegment(trimmed) {
		return "", errors.New("目标路径禁止包含路径穿越段(..)")
	}
	cleanTarget := filepath.Clean(trimmed)
	if !filepath.IsAbs(cleanTarget) {
		return "", errors.New("目标路径必须为绝对路径")
	}
	realTarget, err := EvalNearestExistingSymlinks(cleanTarget)
	if err != nil {
		return "", fmt.Errorf("解析目标路径符号链接失败: %w", err)
	}
	realTarget = filepath.Clean(realTarget)

	matched := false
	for _, rawRoot := range allowedRoots {
		rTrim := strings.TrimSpace(rawRoot)
		if rTrim == "" || HasDotDotSegment(rTrim) {
			continue
		}
		cleanRoot := filepath.Clean(rTrim)
		if !filepath.IsAbs(cleanRoot) || cleanRoot == "/" {
			continue
		}
		realRoot, rerr := EvalNearestExistingSymlinks(cleanRoot)
		if rerr != nil {
			continue
		}
		realRoot = filepath.Clean(realRoot)

		// 必须严格位于根目录内部（不等于根目录自身）
		if isStrictlyUnder(cleanTarget, cleanRoot) && isStrictlyUnder(realTarget, realRoot) {
			matched = true
			break
		}
	}
	if !matched {
		return "", fmt.Errorf("目标路径 %s 不在允许的根目录范围内", cleanTarget)
	}
	return cleanTarget, nil
}

func isStrictlyUnder(child, root string) bool {
	c := strings.ToLower(filepath.ToSlash(filepath.Clean(child)))
	r := strings.ToLower(filepath.ToSlash(filepath.Clean(root)))
	if r == "" || r == "/" || r == "." {
		return false
	}
	return c != r && strings.HasPrefix(c, r+"/")
}
