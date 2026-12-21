package mediaserver

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	defaultSelfDeleteSuppressTTL = 120 * time.Second
	defaultSelfDeleteMaxEntries  = 50000
)

// SelfDeleteSuppressor 维护 MP 内部主动清理本地 .strm / 空父目录时的短时抑制窗口，
// 用于切断「MP 自删 .strm → Emby EnableRealtimeMonitor / 局部刷新 → media_del 回调 → 追杀云端」的自删回环。
// 并发安全、零后台 goroutine，支持惰性过期淘汰与容量上限保护，并可供后续 P1-C (D8-01/D8-02) 直接复用。
type SelfDeleteSuppressor struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	nowFunc    func() time.Time
	exact      map[string]time.Time // 精确路径（规范化本地 .strm、被 MP 回收的空目录或云路径）-> 过期时间
	parentDirs map[string]time.Time // 近期发生过 MP 自删子项的父目录（向上登记 2 级，覆盖季目录/剧集目录）-> 过期时间
}

// NewSelfDeleteSuppressor 创建内部自删防回环抑制器（ttl<=0 时默认 120 秒）。
func NewSelfDeleteSuppressor(ttl time.Duration) *SelfDeleteSuppressor {
	if ttl <= 0 {
		ttl = defaultSelfDeleteSuppressTTL
	}
	return &SelfDeleteSuppressor{
		ttl:        ttl,
		maxEntries: defaultSelfDeleteMaxEntries,
		nowFunc:    time.Now,
		exact:      make(map[string]time.Time),
		parentDirs: make(map[string]time.Time),
	}
}

func (s *SelfDeleteSuppressor) now() time.Time {
	if s != nil && s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

func normalizeSuppressPath(raw string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	if trimmed == "" {
		return ""
	}
	clean := filepath.Clean(trimmed)
	if clean == "" || clean == "." || clean == "/" {
		return ""
	}
	return clean
}

// Record 登记一条或多条即将由 MP 内部主动删除的本地 .strm 路径、被回收的空目录路径或关联云路径。
// 调用方必须严格遵守「先登记、再 os.Remove」顺序，避免与 Emby 实时文件监听竞态。
func (s *SelfDeleteSuppressor) Record(paths ...string) {
	if s == nil || len(paths) == 0 {
		return
	}
	now := s.now()
	exp := now.Add(s.ttl)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exact == nil {
		s.exact = make(map[string]time.Time)
	}
	if s.parentDirs == nil {
		s.parentDirs = make(map[string]time.Time)
	}
	if len(s.exact) >= s.maxEntries {
		s.pruneLocked(now)
	}
	for _, raw := range paths {
		clean := normalizeSuppressPath(raw)
		if clean == "" {
			continue
		}
		s.exact[clean] = exp
		// 同步记录最多 2 级父目录（如 Season 01 与 Show 根目录），供目录级 media_del 事件在空目录场景安全抑制
		cur := filepath.Dir(clean)
		for depth := 0; depth < 2; depth++ {
			if cur == "" || cur == "." || cur == "/" {
				break
			}
			s.parentDirs[cur] = exp
			next := filepath.Dir(cur)
			if next == cur {
				break
			}
			cur = next
		}
	}
	if len(s.exact) > s.maxEntries {
		s.evictOldestLocked(s.exact, len(s.exact)-s.maxEntries)
	}
	if len(s.parentDirs) > s.maxEntries {
		s.evictOldestLocked(s.parentDirs, len(s.parentDirs)-s.maxEntries)
	}
}

// IsSuppressed 检查指定精确路径当前是否处于内部自删抑制窗口内。
func (s *SelfDeleteSuppressor) IsSuppressed(rawPath string) bool {
	if s == nil {
		return false
	}
	clean := normalizeSuppressPath(rawPath)
	if clean == "" {
		return false
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.isActiveLocked(s.exact, clean, now)
}

// MatchWebhookTarget 判断收到的 Emby media_del 事件是否源自 MP 内部主动清理：
// 1. mappedPath 或 strmPath 精确命中登记窗口；
// 2. cloudPath 精确命中登记窗口；
// 3. resolvedStrmPaths 非空且全部目标路径均命中登记窗口；
// 4. 目录级事件（mappedPath 非 .strm 且 resolvedStrmPaths 为空）命中近期自删父目录且该目录下已无任何存活 .strm 文件。
func (s *SelfDeleteSuppressor) MatchWebhookTarget(mappedPath, strmPath, cloudPath string, resolvedStrmPaths []string) (bool, string) {
	if s == nil {
		return false, ""
	}
	now := s.now()
	cleanMapped := normalizeSuppressPath(mappedPath)
	cleanStrm := normalizeSuppressPath(strmPath)
	cleanCloud := normalizeSuppressPath(cloudPath)

	s.mu.Lock()
	defer s.mu.Unlock()

	if cleanMapped != "" && s.isActiveLocked(s.exact, cleanMapped, now) {
		return true, "exact_mapped_path"
	}
	if cleanStrm != "" && s.isActiveLocked(s.exact, cleanStrm, now) {
		return true, "exact_strm_path"
	}
	if cleanCloud != "" && s.isActiveLocked(s.exact, cleanCloud, now) {
		return true, "exact_cloud_path"
	}
	if len(resolvedStrmPaths) > 0 {
		allMatched := true
		validCount := 0
		for _, p := range resolvedStrmPaths {
			cp := normalizeSuppressPath(p)
			if cp == "" {
				continue
			}
			validCount++
			if !s.isActiveLocked(s.exact, cp, now) {
				allMatched = false
				break
			}
		}
		if validCount > 0 && allMatched {
			return true, "all_targets_suppressed"
		}
	}

	// 目录级回调：仅当该目录（或其子项）处于近期 MP 自删父目录窗口内，且目录已不存在或不含任何存活 .strm 时才抑制，
	// 确保若目录里仍有其他用户保留的活 .strm 时绝不误吞用户主动删整季的操作。
	dirCand := cleanMapped
	if dirCand == "" {
		dirCand = cleanStrm
	}
	if dirCand != "" && !strings.HasSuffix(strings.ToLower(dirCand), ".strm") && len(resolvedStrmPaths) == 0 {
		if s.isActiveLocked(s.parentDirs, dirCand, now) && !dirHasAnyLivingStrm(dirCand) {
			return true, "parent_dir_self_deleted"
		}
	}
	return false, ""
}

func (s *SelfDeleteSuppressor) isActiveLocked(m map[string]time.Time, key string, now time.Time) bool {
	if len(m) == 0 {
		return false
	}
	exp, ok := m[key]
	if !ok {
		return false
	}
	if now.After(exp) {
		delete(m, key)
		return false
	}
	return true
}

func (s *SelfDeleteSuppressor) pruneLocked(now time.Time) {
	for k, exp := range s.exact {
		if now.After(exp) {
			delete(s.exact, k)
		}
	}
	for k, exp := range s.parentDirs {
		if now.After(exp) {
			delete(s.parentDirs, k)
		}
	}
}

func (s *SelfDeleteSuppressor) evictOldestLocked(m map[string]time.Time, excess int) {
	for i := 0; i < excess && len(m) > 0; i++ {
		var oldestKey string
		var oldestTime time.Time
		first := true
		for k, exp := range m {
			if first || exp.Before(oldestTime) {
				oldestKey = k
				oldestTime = exp
				first = false
			}
		}
		if oldestKey != "" {
			delete(m, oldestKey)
		}
	}
}

func dirHasAnyLivingStrm(dir string) bool {
	st, err := os.Lstat(dir)
	if err != nil {
		return false
	}
	if !st.IsDir() {
		return strings.HasSuffix(strings.ToLower(dir), ".strm")
	}
	found := false
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || d.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(d.Name()), ".strm") {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}
