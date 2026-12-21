// Package strm 实现 MoviePilot-Neo-Go 原子 .strm 读写、本地 5ms MediaInfo 探测与 zstd 压缩持久化、
// P2 后台云端补全、12 子库分区死链审计（StrmAudit）、ShareMount 分享直挂、
// StrmPlayHealth 播放故障自愈与通用 /redirect 302（支持 +/& 双候选无损解码）。
// 本包位于 L2，仅依赖 L0 internal/domain 窄接口，严禁导入其他 L2 兄弟包。
package strm

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var (
	ErrProtectedCompanion = errors.New("strm: 禁止删除受保护的伴生文件，仅允许操作 .strm 文件")
	ErrCompanionConflict  = errors.New("strm: 目标伴生文件已存在，拒绝静默覆盖")
	ErrInvalidRedirectReq = errors.New("strm: 缺少有效的 pick_code / path / share_code 参数")
	ErrInvalidSignature   = errors.New("strm: 重定向签名校验失败")
	ErrStrmRecordNotFound = errors.New("strm: 未找到对应的 STRM 索引记录")
	ErrInvalidURLTemplate = errors.New("strm: 非法的 STRM URL 模板")
)

// ValidURLTemplatePlaceholders 定义自定义 STRM URL 模板允许的全部占位符白名单。
var ValidURLTemplatePlaceholders = map[string]bool{
	"{{redirect_base}}":    true,
	"{{filename}}":         true,
	"{{encoded_filename}}": true,
	"{{raw_filename}}":     true,
	"{{storage}}":          true,
	"{{pick_code}}":        true,
	"{{pickcode}}":         true,
	"{{share_code}}":       true,
	"{{receive_code}}":     true,
	"{{file_id}}":          true,
	"{{path}}":             true,
	"{{cloud_path}}":       true,
	"{{sig}}":              true,
}

// HasControlChars 判断字符串是否包含任意 ASCII 控制字符（含 CR/LF/TAB/NUL），用于防止多行 .strm 注入。
func HasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func stripControlChars(s string) string {
	if !HasControlChars(s) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x20 && s[i] != 0x7f {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// ValidateURLTemplate 校验自定义 STRM URL 模板的安全性与与 RedirectHandler 验签契约的一致性：
// 1. 严禁包含 \r/\n 等任意控制字符；
// 2. 纯基址前缀必须为合法 HTTP(S) URL；
// 3. 含占位符的自定义模板仅允许白名单占位符，必须包含至少一个资源定位占位符，且开启签名模式时必须包含 {{sig}}。
func ValidateURLTemplate(rawTpl string, requireSig bool) error {
	if HasControlChars(rawTpl) {
		return fmt.Errorf("%w: 模板禁止包含换行或控制字符", ErrInvalidURLTemplate)
	}
	tpl := strings.TrimSpace(rawTpl)
	if tpl == "" {
		return nil
	}
	hasOpen := strings.Contains(tpl, "{{")
	hasClose := strings.Contains(tpl, "}}")
	if !hasOpen && !hasClose {
		low := strings.ToLower(tpl)
		if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
			return fmt.Errorf("%w: 非占位符模板必须为合法的 http:// 或 https:// 基址", ErrInvalidURLTemplate)
		}
		if strings.Contains(tpl, "#") {
			return fmt.Errorf("%w: 基址 URL 禁止包含未转义的 # fragment", ErrInvalidURLTemplate)
		}
		u, err := url.Parse(tpl)
		if err != nil || u.Host == "" {
			return fmt.Errorf("%w: 基址 URL 格式无效", ErrInvalidURLTemplate)
		}
		if u.Fragment != "" {
			return fmt.Errorf("%w: 基址 URL 禁止包含 fragment", ErrInvalidURLTemplate)
		}
		return nil
	}
	if hasOpen != hasClose {
		return fmt.Errorf("%w: 模板存在未闭合的占位符括号", ErrInvalidURLTemplate)
	}
	if strings.Contains(tpl, "#") {
		return fmt.Errorf("%w: 自定义模板禁止包含未转义的 #（URL fragment 不会被客户端发送到服务端）", ErrInvalidURLTemplate)
	}

	hasLocator := false
	hasSig := false
	rest := tpl
	for len(rest) > 0 {
		openIdx := strings.Index(rest, "{{")
		closeIdx := strings.Index(rest, "}}")
		if openIdx < 0 && closeIdx < 0 {
			break
		}
		if openIdx < 0 || closeIdx < 0 || closeIdx < openIdx {
			return fmt.Errorf("%w: 模板占位符括号不匹配", ErrInvalidURLTemplate)
		}
		token := rest[openIdx : closeIdx+2]
		if !ValidURLTemplatePlaceholders[token] {
			return fmt.Errorf("%w: 不支持的占位符 %s", ErrInvalidURLTemplate, token)
		}
		switch token {
		case "{{pick_code}}", "{{pickcode}}", "{{file_id}}", "{{share_code}}", "{{path}}", "{{cloud_path}}":
			hasLocator = true
		case "{{sig}}":
			hasSig = true
		}
		rest = rest[closeIdx+2:]
	}
	if !hasLocator {
		return fmt.Errorf("%w: 自定义模板至少需要包含一个资源定位占位符（{{pick_code}}/{{file_id}}/{{share_code}}/{{path}}/{{cloud_path}}）", ErrInvalidURLTemplate)
	}
	if requireSig && !hasSig {
		return fmt.Errorf("%w: 当前已启用重定向签名校验，自定义模板必须包含 {{sig}}", ErrInvalidURLTemplate)
	}

	// BUG-235：使用示例参数渲染并进行 URL 组件解析校验，确保生成的 URL 合法、无 fragment，且签名位于请求的 Path 或 RawQuery 中
	const sampleSigSentinel = "MPNEOSAMPLESIG0123456789"
	sampleRepls := map[string]string{
		"{{redirect_base}}":    "http://media.example/redirect",
		"{{filename}}":         "SampleMovie.mkv",
		"{{encoded_filename}}": "SampleMovie.mkv",
		"{{raw_filename}}":     "SampleMovie.mkv",
		"{{storage}}":          "u115",
		"{{pick_code}}":        "pc123456",
		"{{pickcode}}":         "pc123456",
		"{{share_code}}":       "sc123456",
		"{{receive_code}}":     "rc1234",
		"{{file_id}}":          "fid123456",
		"{{path}}":             "Movies/SampleMovie.mkv",
		"{{cloud_path}}":       "Media/Movies/SampleMovie.mkv",
		"{{sig}}":              sampleSigSentinel,
	}
	sampleURL := tpl
	for k, v := range sampleRepls {
		sampleURL = strings.ReplaceAll(sampleURL, k, v)
	}
	lowSample := strings.ToLower(sampleURL)
	if !strings.HasPrefix(lowSample, "http://") && !strings.HasPrefix(lowSample, "https://") {
		sampleURL = "http://media.example/" + strings.TrimLeft(sampleURL, "/")
	}
	parsedSample, parseErr := url.Parse(sampleURL)
	if parseErr != nil || parsedSample.Host == "" {
		return fmt.Errorf("%w: 模板渲染后不是合法的 HTTP(S) URL", ErrInvalidURLTemplate)
	}
	if parsedSample.Fragment != "" {
		return fmt.Errorf("%w: 模板渲染结果禁止包含 URL fragment", ErrInvalidURLTemplate)
	}
	if requireSig {
		inPath := strings.Contains(parsedSample.EscapedPath(), sampleSigSentinel)
		inQuery := strings.Contains(parsedSample.RawQuery, sampleSigSentinel)
		if !inPath && !inQuery {
			return fmt.Errorf("%w: 启用重定向签名时，{{sig}} 必须位于请求的 Path 或 Query 参数中，不能落入 Fragment", ErrInvalidURLTemplate)
		}
	}
	return nil
}

// ProtectedCompanionExts 列出同级目录下严禁被 STRM 清理逻辑误删的伴生文件扩展名与后缀。
var ProtectedCompanionExts = map[string]bool{
	".ass": true, ".srt": true, ".ssa": true, ".sub": true, ".idx": true,
	".vtt": true, ".sup": true, ".nfo": true, ".jpg": true, ".jpeg": true,
	".png": true, ".webp": true, ".tbn": true, ".svg": true, ".json": true,
}

// IsProtectedCompanionPath 判断目标路径是否属于受保护的伴生字幕/元数据/海报文件。
func IsProtectedCompanionPath(p string) bool {
	lower := strings.ToLower(strings.TrimSpace(p))
	if strings.HasSuffix(lower, "-mediainfo.json") {
		return true
	}
	ext := filepath.Ext(lower)
	if ext == ".strm" {
		return false
	}
	return ProtectedCompanionExts[ext]
}

// WriterConfig 配置原子 .strm 写入器。
type WriterConfig struct {
	Projector        domain.PathProjector
	RedirectBaseURL  string   // 完整可达 HTTP 基址，如 "http://192.168.2.110:3801/redirect"
	URLTemplate      string   // 可选自定义 STRM URL 模板（支持 {{filename}}/{{pick_code}}/{{path}}/{{storage}}/{{sig}}）
	SigningSecret    string   // 可选 HMAC 签名密钥，留空不附加 sig
	ServerName       string   // 可选默认刷新媒体服名称
	AllowedStrmRoots      []string // 允许写入与删除的合法 STRM 根目录列表（除 Projector.StrmRoot 外的映射目录）
	ProtectedBoundaryDirs []string // 额外受保护的空目录回收停止边界（如共享二级分类目录）
	ProtectedDirs         []string // 额外受保护敏感目录（如 Bootstrap.ConfigDir）
	ProtectedFiles        []string // 额外受保护敏感文件（如 Bootstrap.DBSQLitePath）
	Store                 domain.StrmMetaStore
	Refresher             domain.MediaServerRefresher
	Publisher             domain.EventPublisher
	OnBeforeSelfDelete    func(paths ...string)
	Logger                *slog.Logger
}

// StrmRemoteFileIDStore 可选窄接口：供 WriteAtomic 写入新路径前检索同 (storage_slug, remote_file_id) 的旧路径记录并自动收敛。
type StrmRemoteFileIDStore interface {
	ListStrmsByRemoteFileID(ctx context.Context, storageSlug, remoteFileID string) ([]domain.StrmRecord, error)
}

// WriteInput 表示一次原子写 .strm 与落盘 strm_record 的输入参数。
type WriteInput struct {
	MediaRelPath     domain.MediaRelPath
	TargetStrmPath   string // 可选：多目录映射场景直接指定本地 .strm 输出路径，留空使用 Projector.StrmPath
	StorageSlug      string
	RemoteFileID     string
	PickCode         string
	ShareCode        string
	ShareReceiveCode string
	CloudPath        string // 若留空则经 PathProjector.CloudPath 推导；强断言绝非 HTTP URL
	FileSize         int64
	SHA1             string
	Source           string // organize | life_event | share_mount | full_scan
	TransferID       *int64
	CloudUploaded    bool
	ForceOverwrite   bool // true 时即使内容一致也重新写入
	SkipFsync        bool // true 时跳过逐文件 f.Sync()（仍保持临时文件+rename 原子替换），供全量扫描避免数万次 fsync 风暴
	SkipDBWrite      bool // true 时不在 WriteAtomic 内逐行写 strm_record，由调用方收集 WriteResult.Record 批量单事务落盘
	MediaType        domain.MediaType
}

// WriteResult 返回本次原子写入结果。
type WriteResult struct {
	StrmPath  string             `json:"strm_path"`
	Content   string             `json:"content"`
	Unchanged bool               `json:"unchanged"` // 内容未变，已保留原 mtime
	Record    *domain.StrmRecord `json:"-"`
}

type pathLockEntry struct {
	mu   sync.Mutex
	refs int
}

// Writer 负责基于单一真相源 domain.PathProjector 原子生成、更新与安全清理 .strm 文件。
type Writer struct {
	mu  sync.RWMutex
	cfg WriterConfig

	pathLocksMu sync.Mutex
	pathLocks   map[string]*pathLockEntry

	pendingMu    sync.Mutex
	pendingPaths map[string]int
}

func (w *Writer) lockPath(strmPath string) func() {
	if w == nil {
		return func() {}
	}
	cleanPath := filepath.Clean(strings.TrimSpace(strmPath))
	w.pathLocksMu.Lock()
	if w.pathLocks == nil {
		w.pathLocks = make(map[string]*pathLockEntry)
	}
	entry := w.pathLocks[cleanPath]
	if entry == nil {
		entry = &pathLockEntry{}
		w.pathLocks[cleanPath] = entry
	}
	entry.refs++
	w.pathLocksMu.Unlock()

	entry.mu.Lock()
	return func() {
		entry.mu.Unlock()
		w.pathLocksMu.Lock()
		entry.refs--
		if entry.refs <= 0 {
			delete(w.pathLocks, cleanPath)
		}
		w.pathLocksMu.Unlock()
	}
}

// MarkPendingCommit 标记指定 STRM 路径正在批量写入但尚未提交 strm_record 索引，防止并发孤儿审计误删。
func (w *Writer) MarkPendingCommit(strmPath string) {
	if w == nil {
		return
	}
	cleanPath := filepath.Clean(strings.TrimSpace(strmPath))
	if cleanPath == "" || cleanPath == "." {
		return
	}
	w.pendingMu.Lock()
	if w.pendingPaths == nil {
		w.pendingPaths = make(map[string]int)
	}
	w.pendingPaths[cleanPath]++
	w.pendingMu.Unlock()
}

// UnmarkPendingCommit 解除指定 STRM 路径的批量待提交保护标记。
func (w *Writer) UnmarkPendingCommit(strmPath string) {
	if w == nil {
		return
	}
	cleanPath := filepath.Clean(strings.TrimSpace(strmPath))
	if cleanPath == "" || cleanPath == "." {
		return
	}
	w.pendingMu.Lock()
	if cur := w.pendingPaths[cleanPath]; cur <= 1 {
		delete(w.pendingPaths, cleanPath)
	} else {
		w.pendingPaths[cleanPath] = cur - 1
	}
	w.pendingMu.Unlock()
}

// IsPendingCommit 判断指定 STRM 路径是否处于已写盘待批量提交索引的窗口期。
func (w *Writer) IsPendingCommit(strmPath string) bool {
	if w == nil {
		return false
	}
	cleanPath := filepath.Clean(strings.TrimSpace(strmPath))
	if cleanPath == "" || cleanPath == "." {
		return false
	}
	w.pendingMu.Lock()
	pending := w.pendingPaths[cleanPath] > 0
	w.pendingMu.Unlock()
	return pending
}

func NewWriter(cfg WriterConfig) *Writer {
	if cfg.RedirectBaseURL == "" {
		cfg.RedirectBaseURL = "/redirect"
	}
	return &Writer{cfg: cfg}
}

// SetLogger 注入 STRM 写入器结构化日志记录器。
func (w *Writer) SetLogger(l *slog.Logger) {
	if w != nil {
		w.mu.Lock()
		w.cfg.Logger = l
		w.mu.Unlock()
	}
}

// SetOnBeforeSelfDelete 注入 MP 内部自删 .strm / 空目录前的抑制登记回调（由 L4 装配 SelfDeleteSuppressor.Record）。
func (w *Writer) SetOnBeforeSelfDelete(fn func(paths ...string)) {
	if w != nil {
		w.mu.Lock()
		w.cfg.OnBeforeSelfDelete = fn
		w.mu.Unlock()
	}
}

// RecordSelfDelete 触发内部自删抑制登记（供 Auditor 等内部清理路径在清理前调用）。
func (w *Writer) RecordSelfDelete(paths ...string) {
	if w == nil || len(paths) == 0 {
		return
	}
	w.mu.RLock()
	fn := w.cfg.OnBeforeSelfDelete
	w.mu.RUnlock()
	if fn != nil {
		fn(paths...)
	}
}

// UpdateConfig 线程安全热更新 STRM 投影器、完整可达 RedirectBaseURL 与自定义 URL 模板。
func (w *Writer) UpdateConfig(projector domain.PathProjector, redirectBaseURL, urlTemplate string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	if strings.TrimSpace(projector.LocalRoot) != "" {
		w.cfg.Projector.LocalRoot = projector.LocalRoot
	}
	if strings.TrimSpace(projector.CloudRoot) != "" {
		w.cfg.Projector.CloudRoot = projector.CloudRoot
	}
	if strings.TrimSpace(projector.StrmRoot) != "" {
		w.cfg.Projector.StrmRoot = projector.StrmRoot
	}
	if strings.TrimSpace(redirectBaseURL) != "" {
		w.cfg.RedirectBaseURL = strings.TrimSpace(redirectBaseURL)
	}
	w.cfg.URLTemplate = strings.TrimSpace(urlTemplate)
	w.mu.Unlock()
}

// SetPathGuard 热更新 STRM 允许根目录与受保护配置/数据库路径护栏。
func (w *Writer) SetPathGuard(allowedRoots, protectedDirs, protectedFiles []string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.cfg.AllowedStrmRoots = append([]string(nil), allowedRoots...)
	w.cfg.ProtectedDirs = append([]string(nil), protectedDirs...)
	w.cfg.ProtectedFiles = append([]string(nil), protectedFiles...)
	w.mu.Unlock()
}

// EnsureAllowedStrmRoots 以并集方式追加新的允许 STRM 根目录并更新受保护路径护栏，
// 严禁单目录临时生成任务缩小或覆写全局已有白名单（防止并发整理/同步任务被误判越界）。
func (w *Writer) EnsureAllowedStrmRoots(extraRoots, protectedDirs, protectedFiles []string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	seen := make(map[string]struct{}, len(w.cfg.AllowedStrmRoots)+len(extraRoots))
	merged := make([]string, 0, len(w.cfg.AllowedStrmRoots)+len(extraRoots))
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return
		}
		clean := filepath.Clean(trimmed)
		if _, exists := seen[clean]; exists {
			return
		}
		seen[clean] = struct{}{}
		merged = append(merged, clean)
	}
	for _, r := range w.cfg.AllowedStrmRoots {
		add(r)
	}
	for _, r := range extraRoots {
		add(r)
	}
	w.cfg.AllowedStrmRoots = merged
	if len(protectedDirs) > 0 {
		w.cfg.ProtectedDirs = append([]string(nil), protectedDirs...)
	}
	if len(protectedFiles) > 0 {
		w.cfg.ProtectedFiles = append([]string(nil), protectedFiles...)
	}
	w.mu.Unlock()
}

// AllowedStrmRoots 返回当前生效的允许 STRM 根目录白名单快照。
func (w *Writer) AllowedStrmRoots() []string {
	if w == nil {
		return nil
	}
	w.mu.RLock()
	out := append([]string(nil), w.cfg.AllowedStrmRoots...)
	w.mu.RUnlock()
	return out
}

// URLTemplateSnapshot 返回当前全局生效的 RedirectBaseURL 与 URLTemplate 快照。
func (w *Writer) URLTemplateSnapshot() (redirectBaseURL, urlTemplate string) {
	if w == nil {
		return "", ""
	}
	w.mu.RLock()
	redirectBaseURL = w.cfg.RedirectBaseURL
	urlTemplate = w.cfg.URLTemplate
	w.mu.RUnlock()
	return redirectBaseURL, urlTemplate
}

// SetProtectedBoundaryDirs 热更新空目录向上回收时的额外停止边界（如共享二级分类目录）。
func (w *Writer) SetProtectedBoundaryDirs(dirs []string) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.cfg.ProtectedBoundaryDirs = append([]string(nil), dirs...)
	w.mu.Unlock()
}

func (c WriterConfig) effectiveProtectedBoundaryDirs() []string {
	out := make([]string, 0, len(c.AllowedStrmRoots)+len(c.ProtectedBoundaryDirs)+1)
	if r := strings.TrimSpace(c.Projector.StrmRoot); r != "" {
		out = append(out, r)
	}
	out = append(out, c.AllowedStrmRoots...)
	out = append(out, c.ProtectedBoundaryDirs...)
	return out
}

// isSafeAllowedStrmSubtree 校验候选 STRM 根目录是否可安全豁免配置目录保护：
// 允许 /config/strm 等明确子目录，但严禁将 /config 本身、ProtectedDirs 本身或 /etc、/proc、/app 等系统敏感目录加入豁免。
func isSafeAllowedStrmSubtree(root string, protectedDirs, protectedFiles []string) bool {
	trimmed := strings.TrimSpace(root)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') || domain.HasDotDotSegment(trimmed) {
		return false
	}
	clean := filepath.Clean(trimmed)
	if !filepath.IsAbs(clean) || clean == "/" || clean == "." {
		return false
	}
	if strings.EqualFold(filepath.ToSlash(clean), "/config") {
		return false
	}
	for _, pd := range protectedDirs {
		cleanPD := filepath.Clean(strings.TrimSpace(pd))
		if cleanPD == "" || cleanPD == "." || cleanPD == "/" {
			continue
		}
		// 严禁将受保护配置目录本身或其祖先目录设为允许写入根
		if strings.EqualFold(clean, cleanPD) || domain.PathSameOrUnder(cleanPD, clean) {
			return false
		}
	}
	// 若该目录并不位于 /config 或 ProtectedDirs 子树内，则其本身必须不能命中 /etc、/proc、/app 等其他系统黑名单
	inConfigDir := domain.PathSameOrUnder(clean, "/config")
	if !inConfigDir {
		for _, pd := range protectedDirs {
			if domain.PathSameOrUnder(clean, pd) {
				inConfigDir = true
				break
			}
		}
	}
	if !inConfigDir {
		if domain.IsBlockedSensitivePath(clean, domain.PathGuardOptions{ProtectedFiles: protectedFiles}) {
			return false
		}
	} else {
		// 即使位于 /config 子树（如 /config/strm），也绝不能命中敏感文件名/数据库文件或 .git/.ssh 段
		base := strings.ToLower(filepath.Base(clean))
		if strings.HasSuffix(base, ".db") || strings.HasSuffix(base, ".sqlite") || strings.HasSuffix(base, ".sqlite3") {
			return false
		}
		for _, pf := range protectedFiles {
			if domain.PathSameOrUnder(clean, pf) {
				return false
			}
		}
	}
	return true
}

func (cfg WriterConfig) pathGuardOptions() domain.PathGuardOptions {
	var allowed []string
	seen := make(map[string]bool)
	addCandidate := func(r string) {
		if !isSafeAllowedStrmSubtree(r, cfg.ProtectedDirs, cfg.ProtectedFiles) {
			return
		}
		clean := filepath.Clean(strings.TrimSpace(r))
		if !seen[clean] {
			seen[clean] = true
			allowed = append(allowed, clean)
		}
	}
	addCandidate(cfg.Projector.StrmRoot)
	for _, r := range cfg.AllowedStrmRoots {
		addCandidate(r)
	}
	return domain.PathGuardOptions{
		ProtectedDirs:   cfg.ProtectedDirs,
		ProtectedFiles:  cfg.ProtectedFiles,
		AllowedSubtrees: allowed,
	}
}

func (cfg WriterConfig) effectiveStrmRoots() []string {
	opts := cfg.pathGuardOptions()
	return opts.AllowedSubtrees
}

// ValidateTargetDir 校验 STRM 目标输出目录是否安全合法（拒绝相对路径、..、/etc 及未授权的 /config 目录）。
func (w *Writer) ValidateTargetDir(dirPath string) (string, error) {
	var cfg WriterConfig
	if w != nil {
		w.mu.RLock()
		cfg = w.cfg
		w.mu.RUnlock()
	}
	opts := cfg.pathGuardOptions()
	clean, status, msg := domain.ValidateSafeLocalPath(dirPath, opts)
	if status != domain.PathStatusOK {
		return "", fmt.Errorf("strm: 非法的 STRM 输出目录 %q: %s", dirPath, msg)
	}
	if domain.IsProtectedOrAncestorPath(clean, opts) {
		return "", fmt.Errorf("strm: 禁止使用受保护目录或其上级目录作为 STRM 输出目录: %s", clean)
	}
	return clean, nil
}

// ValidateTargetPath 校验 STRM 目标文件路径是否安全合法。
func (w *Writer) ValidateTargetPath(strmPath string) (string, error) {
	var cfg WriterConfig
	if w != nil {
		w.mu.RLock()
		cfg = w.cfg
		w.mu.RUnlock()
	}
	opts := cfg.pathGuardOptions()
	clean, status, msg := domain.ValidateSafeLocalPath(strmPath, opts)
	if status != domain.PathStatusOK {
		return "", fmt.Errorf("strm: 非法的 STRM 文件路径 %q: %s", strmPath, msg)
	}
	return clean, nil
}

// Projector 返回当前生效的路径投影器快照。
func (w *Writer) Projector() domain.PathProjector {
	if w == nil {
		return domain.PathProjector{}
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.cfg.Projector
}

// RedirectBaseURL 返回当前生效的重定向基址。
func (w *Writer) RedirectBaseURL() string {
	if w == nil {
		return ""
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.cfg.RedirectBaseURL
}

// HasSigningSecret 返回当前是否开启了 STRM 重定向 HMAC 签名校验。
func (w *Writer) HasSigningSecret() bool {
	if w == nil {
		return false
	}
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.cfg.SigningSecret != ""
}

// PreviewRedirectURL 使用当前 SigningSecret 按指定覆盖模板与基址构建样例 URL（不修改全局状态，专供前端实时预览）。
func (w *Writer) PreviewRedirectURL(overrideBaseURL, overrideTemplate string, in WriteInput) string {
	if w == nil {
		return ""
	}
	w.mu.RLock()
	cfgCopy := w.cfg
	w.mu.RUnlock()
	if strings.TrimSpace(overrideBaseURL) != "" {
		cfgCopy.RedirectBaseURL = strings.TrimSpace(overrideBaseURL)
	}
	cfgCopy.URLTemplate = strings.TrimSpace(overrideTemplate)
	tmp := Writer{cfg: cfgCopy}
	return tmp.BuildRedirectURL(in)
}

// escapeCleanStrmFilename 构造类 Muvyo 的原味可读 STRM 尾部文件名：
// 完整保留汉字、空格、[]、{}、() 等可读字符（Emby 媒体信息面板直接呈现清爽文件名，告别 %20/%5B%5D 乱码），
// 仅转义会截断或破坏 HTTP 路径解析的极少数字符（%、?、#、/、\ 及控制字符）。
func escapeCleanStrmFilename(name string) string {
	var b strings.Builder
	b.Grow(len(name) + 8)
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c < 0x20 || c == 0x7f || c == '%' || c == '?' || c == '#' || c == '/' || c == '\\' {
			fmt.Fprintf(&b, "%%%02X", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// escapeReadablePathSegment 对文件名做严格路径编码（编码空格与括号，保留中文 UTF-8），供自定义模板 {{encoded_filename}} 选用。
func escapeReadablePathSegment(name string) string {
	var b strings.Builder
	b.Grow(len(name) + 16)
	for i := 0; i < len(name); {
		c := name[i]
		if c >= 0x80 {
			b.WriteByte(c)
			i++
			continue
		}
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' || c == '(' || c == ')' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
		i++
	}
	return b.String()
}

func escapeReadablePathSegments(relPath string) string {
	cleaned := strings.ReplaceAll(relPath, "\\", "/")
	parts := strings.Split(cleaned, "/")
	for i, seg := range parts {
		if seg == "" {
			continue
		}
		parts[i] = escapeCleanStrmFilename(seg)
	}
	return strings.Join(parts, "/")
}

func appendQueryParam(rawURL, key, escapedVal string) string {
	if strings.Contains(rawURL, "?") {
		if strings.HasSuffix(rawURL, "?") || strings.HasSuffix(rawURL, "&") {
			return rawURL + key + "=" + escapedVal
		}
		return rawURL + "&" + key + "=" + escapedVal
	}
	return rawURL + "?" + key + "=" + escapedVal
}

// BuildRedirectURL 生成清爽可读的 .strm HTTP 重定向 URL：
// 默认将 pick_code/sig 置于前导路径段，原味可读文件名置于路径最末尾（零 %20 编码与 ?pick_code=... 尾巴）：
//   http://<host>:<port>/redirect/p/<pick_code>[/<sig>]/<可读原味文件名>
func (w *Writer) BuildRedirectURL(in WriteInput) string {
	w.mu.RLock()
	base := strings.TrimRight(strings.TrimSpace(w.cfg.RedirectBaseURL), "/")
	tpl := strings.TrimSpace(w.cfg.URLTemplate)
	secret := w.cfg.SigningSecret
	w.mu.RUnlock()

	if base == "" {
		base = "/redirect"
	}
	base = stripControlChars(base)
	slug := stripControlChars(strings.TrimSpace(in.StorageSlug))
	if slug == "" {
		slug = "u115"
	}
	fileName := stripControlChars(strings.TrimSpace(in.MediaRelPath.Base()))
	if (fileName == "" || fileName == ".") && strings.TrimSpace(in.CloudPath) != "" {
		fileName = stripControlChars(strings.TrimSpace(path.Base(in.CloudPath)))
	}
	sigFileID := ""
	if in.ShareCode != "" {
		sigFileID = in.RemoteFileID
	} else if in.PickCode == "" && in.RemoteFileID != "" {
		sigFileID = in.RemoteFileID
	} else if strings.Contains(tpl, "{{") && strings.Contains(tpl, "{{file_id}}") {
		sigFileID = in.RemoteFileID
	}

	// 支持用户在设置页配置的自定义模板（含 {{...}} 占位符）或完整自定义基址前缀
	if tpl != "" {
		tpl = stripControlChars(tpl)
		if strings.Contains(tpl, "{{") {
			const sigSentinel = "0000000000000000"
			relStr := stripControlChars(in.MediaRelPath.String())
			cloudStr := stripControlChars(in.CloudPath)

			// 区分路径段（? 之前）与查询串（? 之后），确保 {{path}}/{{cloud_path}} 放在路径段时保留 '/' 且与 RedirectHandler 精确对齐
			pathTpl := tpl
			queryTpl := ""
			hasQuery := false
			if qIdx := strings.IndexByte(tpl, '?'); qIdx >= 0 {
				pathTpl = tpl[:qIdx]
				queryTpl = tpl[qIdx+1:]
				hasQuery = true
			}
			pathRepls := map[string]string{
				"{{redirect_base}}":    base,
				"{{filename}}":         escapeCleanStrmFilename(fileName),
				"{{encoded_filename}}": escapeReadablePathSegment(fileName),
				"{{raw_filename}}":     stripControlChars(fileName),
				"{{storage}}":          url.PathEscape(slug),
				"{{pick_code}}":        url.PathEscape(in.PickCode),
				"{{pickcode}}":         url.PathEscape(in.PickCode),
				"{{share_code}}":       url.PathEscape(in.ShareCode),
				"{{receive_code}}":     url.PathEscape(in.ShareReceiveCode),
				"{{file_id}}":          url.PathEscape(in.RemoteFileID),
				"{{path}}":             escapeReadablePathSegments(relStr),
				"{{cloud_path}}":       escapeReadablePathSegments(strings.TrimLeft(cloudStr, "/")),
				"{{sig}}":              sigSentinel,
			}
			queryRepls := map[string]string{
				"{{redirect_base}}":    base,
				"{{filename}}":         url.QueryEscape(fileName),
				"{{encoded_filename}}": escapeReadablePathSegment(fileName),
				"{{raw_filename}}":     stripControlChars(fileName),
				"{{storage}}":          url.QueryEscape(slug),
				"{{pick_code}}":        url.QueryEscape(in.PickCode),
				"{{pickcode}}":         url.QueryEscape(in.PickCode),
				"{{share_code}}":       url.QueryEscape(in.ShareCode),
				"{{receive_code}}":     url.QueryEscape(in.ShareReceiveCode),
				"{{file_id}}":          url.QueryEscape(in.RemoteFileID),
				"{{path}}":             url.QueryEscape(relStr),
				"{{cloud_path}}":       url.QueryEscape(cloudStr),
				"{{sig}}":              sigSentinel,
			}
			outPath := pathTpl
			for k, v := range pathRepls {
				outPath = strings.ReplaceAll(outPath, k, v)
			}
			out := outPath
			if hasQuery {
				outQuery := queryTpl
				for k, v := range queryRepls {
					outQuery = strings.ReplaceAll(outQuery, k, v)
				}
				out = outPath + "?" + outQuery
			}
			if !strings.HasPrefix(strings.ToLower(out), "http://") && !strings.HasPrefix(strings.ToLower(out), "https://") {
				if origin := extractOriginPrefix(base); origin != "" {
					out = origin + "/" + strings.TrimLeft(out, "/")
				}
			}

			// BUG-086：兼容 explicit_minimal / full_compat 等仅含 {{pick_code}} 的预设在 u139 等无 pick_code 云盘下的播放与验签：
			// 当 pick_code 为空且存在 RemoteFileID，而模板未显式输出 {{file_id}}（或非 u115 未输出 {{storage}}）时自动补全必要标识。
			if in.PickCode == "" && in.RemoteFileID != "" && (strings.Contains(tpl, "{{pick_code}}") || strings.Contains(tpl, "{{pickcode}}")) {
				if !strings.Contains(tpl, "{{file_id}}") {
					out = appendQueryParam(out, "file_id", url.QueryEscape(in.RemoteFileID))
				}
				if slug != "u115" && !strings.Contains(tpl, "{{storage}}") {
					out = appendQueryParam(out, "storage", url.QueryEscape(slug))
				}
			}

			// BUG-086 & BUG-180：复用 RedirectHandler 同一套 URL 参数提取逻辑计算签名，保证 Writer 与 RedirectHandler 契约 100% 一致
			sig := ""
			if secret != "" {
				parsed := parseRedirectFieldsFromRawURL(out, "u115")
				sigRelPath := ""
				if len(parsed.pathCands) > 0 {
					sigRelPath = parsed.pathCands[0]
				} else if len(parsed.cloudPathCands) > 0 && parsed.pickCode == "" && parsed.shareCode == "" && parsed.fileID == "" {
					sigRelPath = parsed.cloudPathCands[0]
				}
				sig = SignRedirectParams(secret, parsed.storage, parsed.pickCode, parsed.shareCode, parsed.fileID, sigRelPath)
			}
			out = strings.ReplaceAll(out, sigSentinel, url.QueryEscape(sig))
			return stripControlChars(out)
		}
		// 仅填写了 HTTP(S) 基址前缀时直接作为 base 使用
		lowTpl := strings.ToLower(tpl)
		if strings.HasPrefix(lowTpl, "http://") || strings.HasPrefix(lowTpl, "https://") {
			base = strings.TrimRight(tpl, "/")
		}
	}

	includePath := in.PickCode == "" && in.ShareCode == "" && in.RemoteFileID == "" && in.MediaRelPath != ""
	sigRelPath := ""
	if includePath {
		sigRelPath = in.MediaRelPath.String()
	}
	sig := ""
	if secret != "" {
		sig = SignRedirectParams(secret, slug, in.PickCode, in.ShareCode, sigFileID, sigRelPath)
	}

	cleanFile := ""
	if fileName != "" && fileName != "." && fileName != "/" {
		cleanFile = escapeCleanStrmFilename(fileName)
	}

	// 1. 主流场景：自有 115 / 云盘文件（有 pick_code）-> 路径前缀承载元数据，干净原味文件名居路径最末尾，零 query 尾巴
	if in.PickCode != "" && in.ShareCode == "" {
		var pb strings.Builder
		pb.WriteString(base)
		if slug != "u115" {
			pb.WriteString("/s/")
			pb.WriteString(url.PathEscape(slug))
		}
		pb.WriteString("/p/")
		pb.WriteString(url.PathEscape(in.PickCode))
		if sig != "" {
			pb.WriteByte('/')
			pb.WriteString(url.PathEscape(sig))
		}
		if cleanFile != "" {
			pb.WriteByte('/')
			pb.WriteString(cleanFile)
		}
		return pb.String()
	}

	// 1b. 非 pick_code 自有云盘（如移动云盘 u139，以 RemoteFileID 为主键）-> /redirect/s/<storage>/f/<file_id>[/<sig>]/<可读原味文件名>
	if in.PickCode == "" && in.ShareCode == "" && in.RemoteFileID != "" {
		var pb strings.Builder
		pb.WriteString(base)
		if slug != "u115" {
			pb.WriteString("/s/")
			pb.WriteString(url.PathEscape(slug))
		}
		pb.WriteString("/f/")
		pb.WriteString(url.PathEscape(in.RemoteFileID))
		if sig != "" {
			pb.WriteByte('/')
			pb.WriteString(url.PathEscape(sig))
		}
		if cleanFile != "" {
			pb.WriteByte('/')
			pb.WriteString(cleanFile)
		}
		return pb.String()
	}

	// 2. 分享直挂场景（有 share_code + file_id）：同样将文件名放最末尾
	if in.ShareCode != "" && in.RemoteFileID != "" {
		var pb strings.Builder
		pb.WriteString(base)
		if slug != "u115" {
			pb.WriteString("/s/")
			pb.WriteString(url.PathEscape(slug))
		}
		pb.WriteString("/share/")
		pb.WriteString(url.PathEscape(in.ShareCode))
		pb.WriteByte('/')
		pb.WriteString(url.PathEscape(in.RemoteFileID))
		if sig != "" {
			pb.WriteByte('/')
			pb.WriteString(url.PathEscape(sig))
		}
		if cleanFile != "" {
			pb.WriteByte('/')
			pb.WriteString(cleanFile)
		}
		if in.ShareReceiveCode != "" {
			pb.WriteString("?receive_code=")
			pb.WriteString(url.QueryEscape(in.ShareReceiveCode))
		}
		return pb.String()
	}

	// 3. 纯路径兜底（无 pick_code / share_code）
	q := url.Values{}
	if slug != "u115" {
		q.Set("storage", slug)
	}
	if includePath {
		q.Set("path", in.MediaRelPath.String())
	}
	if sig != "" {
		q.Set("sig", sig)
	}
	if cleanFile != "" {
		return base + "/" + cleanFile + "?" + q.Encode()
	}
	return base + "?" + q.Encode()
}

func extractOriginPrefix(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// WriteAtomic 原子写入 .strm（tmp + fsync + rename）：
// - 若目标文件已存在且内容完全一致（非 ForceOverwrite），直接跳过写入以保留 mtime，避免触发 Emby 无效重扫；
// - 严格断言 cloud_path 绝非 HTTP URL；
// - 同步更新 strm_record 并自动收敛同 (storage_slug, remote_file_id) 的过期旧路径 .strm，再可选触发媒体服局部刷新与事件广播。
func (w *Writer) WriteAtomic(ctx context.Context, in WriteInput) (*WriteResult, error) {
	return w.writeAtomicInternal(ctx, in, "")
}

func (w *Writer) writeAtomicInternal(ctx context.Context, in WriteInput, skipConvergePath string) (*WriteResult, error) {
	if in.MediaRelPath == "" {
		return nil, domain.ErrInvalidMediaRelPath
	}
	w.mu.RLock()
	cfg := w.cfg
	w.mu.RUnlock()

	cloudPath := strings.TrimSpace(in.CloudPath)
	if cloudPath == "" {
		var err error
		cloudPath, err = cfg.Projector.CloudPath(in.MediaRelPath)
		if err != nil {
			return nil, err
		}
	}
	// 强断言：strm_record.cloud_path 严禁写入 HTTP/HTTPS URL
	if err := domain.AssertNotHTTPURL(cloudPath); err != nil {
		return nil, err
	}

	rawTargetPath := strings.TrimSpace(in.TargetStrmPath)
	if rawTargetPath != "" {
		if domain.HasDotDotSegment(rawTargetPath) || !filepath.IsAbs(filepath.Clean(rawTargetPath)) {
			return nil, fmt.Errorf("strm: 非法的 STRM 目标路径 %q: 必须为不含 .. 的绝对路径", rawTargetPath)
		}
	} else {
		rawRoot := strings.TrimSpace(cfg.Projector.StrmRoot)
		if rawRoot == "" || domain.HasDotDotSegment(rawRoot) || !filepath.IsAbs(filepath.Clean(rawRoot)) {
			return nil, fmt.Errorf("strm: 非法的 STRM 根目录 %q: 必须为不含 .. 的绝对路径", rawRoot)
		}
	}
	strmPath := rawTargetPath
	if strmPath == "" {
		strmPath = cfg.Projector.StrmPath(in.MediaRelPath)
	}
	if IsProtectedCompanionPath(strmPath) || !strings.HasSuffix(strings.ToLower(strmPath), ".strm") {
		return nil, ErrProtectedCompanion
	}
	guardOpts := cfg.pathGuardOptions()
	cleanStrmPath, status, msg := domain.ValidateSafeLocalPath(strmPath, guardOpts)
	if status != domain.PathStatusOK {
		if cfg.Logger != nil {
			cfg.Logger.WarnContext(ctx, "拦截不安全的 STRM 写入路径",
				"strm_path", strmPath, "status", status, "reason", msg)
		}
		return nil, fmt.Errorf("strm: 拒绝写入受保护或非法路径 %q: %s", strmPath, msg)
	}
	strmPath = cleanStrmPath

	redirectURL := w.BuildRedirectURL(in)
	if HasControlChars(redirectURL) {
		return nil, fmt.Errorf("%w: 生成的 STRM URL 含有非法控制字符", ErrInvalidURLTemplate)
	}
	content := redirectURL + "\n"
	unchanged := false

	source := in.Source
	if source == "" {
		source = "organize"
	}
	slug := in.StorageSlug
	if slug == "" {
		slug = "u115"
	}

	// Issue #182/#184 防线 4：在 UpsertStrmRecord 淘汰同 (storage_slug, remote_file_id) 旧 DB 行之前，
	// 先快照其旧 .strm 路径；待新路径安全落库后再走 SafeDeleteStrm（含自删抑制）清理旧盘面 .strm。
	var staleOldStrmPaths []string
	cleanSkip := ""
	if strings.TrimSpace(skipConvergePath) != "" {
		cleanSkip = filepath.Clean(strings.TrimSpace(skipConvergePath))
	}
	if cfg.Store != nil && !in.SkipDBWrite && strings.TrimSpace(in.RemoteFileID) != "" && strings.TrimSpace(in.ShareCode) == "" {
		if remoteStore, ok := cfg.Store.(StrmRemoteFileIDStore); ok {
			if existingRecs, lerr := remoteStore.ListStrmsByRemoteFileID(ctx, slug, in.RemoteFileID); lerr == nil && len(existingRecs) > 0 {
				seenOld := make(map[string]struct{}, len(existingRecs))
				for _, old := range existingRecs {
					if strings.TrimSpace(old.ShareCode) != "" {
						continue
					}
					oldPath := filepath.Clean(strings.TrimSpace(old.StrmPath))
					if oldPath == "" || oldPath == "." || oldPath == strmPath || (cleanSkip != "" && oldPath == cleanSkip) {
						continue
					}
					if _, dup := seenOld[oldPath]; dup {
						continue
					}
					seenOld[oldPath] = struct{}{}
					staleOldStrmPaths = append(staleOldStrmPaths, oldPath)
				}
			}
		}
	}

	var rec *domain.StrmRecord
	if err := func() error {
		unlockPath := w.lockPath(strmPath)
		defer unlockPath()

		// BUG-233：写盘前捕获旧 .strm 备份快照，确保 UpsertStrmRecord 失败时可精确回滚（恢复旧文件或删除新建文件）
		var (
			prevContent []byte
			hadPrev     bool
			prevPerm    os.FileMode = 0o644
			prevMtime   time.Time
		)
		if existing, rerr := os.ReadFile(strmPath); rerr == nil {
			prevContent = existing
			hadPrev = true
			if st, serr := os.Stat(strmPath); serr == nil {
				prevPerm = st.Mode().Perm()
				if prevPerm == 0 {
					prevPerm = 0o644
				}
				prevMtime = st.ModTime()
			}
			if !in.ForceOverwrite && bytes.Equal(existing, []byte(content)) {
				unchanged = true
			}
		}

		if !unchanged {
			if err := atomicWriteFileOpts(strmPath, []byte(content), 0o644, time.Time{}, !in.SkipFsync); err != nil {
				if cfg.Logger != nil {
					cfg.Logger.WarnContext(ctx, "原子写入 STRM 文件失败",
						"strm_path", strmPath, "cloud_path", cloudPath, "error", err.Error())
				}
				return err
			}
		}

		rec = &domain.StrmRecord{
			StrmPath:         strmPath,
			MediaRelPath:     in.MediaRelPath.String(),
			StorageSlug:      slug,
			RemoteFileID:     in.RemoteFileID,
			PickCode:         in.PickCode,
			ShareCode:        in.ShareCode,
			ShareReceiveCode: in.ShareReceiveCode,
			CloudPath:        cloudPath,
			FileSize:         in.FileSize,
			SHA1:             in.SHA1,
			Source:           source,
			TransferID:       in.TransferID,
			CloudUploaded:    in.CloudUploaded,
			UpdatedAt:        time.Now(),
		}
		if cfg.Store != nil && !in.SkipDBWrite {
			if err := cfg.Store.UpsertStrmRecord(ctx, rec); err != nil {
				var rollbackErr error
				if !unchanged {
					if hadPrev {
						if rerr := atomicWriteFileOpts(strmPath, prevContent, prevPerm, prevMtime, !in.SkipFsync); rerr != nil {
							rollbackErr = fmt.Errorf("回滚恢复旧 STRM 文件失败(%s): %w", strmPath, rerr)
						}
					} else {
						if rerr := os.Remove(strmPath); rerr != nil && !os.IsNotExist(rerr) {
							rollbackErr = fmt.Errorf("回滚删除新建 STRM 文件失败(%s): %w", strmPath, rerr)
						}
					}
				}
				if cfg.Logger != nil {
					attrs := []any{"strm_path", strmPath, "cloud_path", cloudPath, "error", err.Error()}
					if rollbackErr != nil {
						attrs = append(attrs, "rollback_error", rollbackErr.Error())
					}
					cfg.Logger.WarnContext(ctx, "保存 STRM 索引记录失败，已回滚本地文件变更", attrs...)
				}
				if rollbackErr != nil {
					return errors.Join(err, rollbackErr)
				}
				return err
			}
		}
		return nil
	}(); err != nil {
		return nil, err
	}

	// 新路径已成功写盘并落库，安全收敛同 (storage_slug, remote_file_id) 的旧路径 .strm（先登记自删抑制再删盘，不删伴生）
	for _, oldPath := range staleOldStrmPaths {
		if cerr := w.SafeDeleteStrm(ctx, oldPath); cerr != nil && !os.IsNotExist(cerr) && cfg.Logger != nil {
			cfg.Logger.WarnContext(ctx, "收敛同 remote_file_id 旧 STRM 路径失败（旧 DB 行已淘汰）",
				"old_strm_path", oldPath, "new_strm_path", strmPath, "remote_file_id", in.RemoteFileID, "error", cerr.Error())
		}
	}

	if !unchanged {
		if cfg.Logger != nil {
			cfg.Logger.InfoContext(ctx, fmt.Sprintf("原子写入 STRM 完成：%s", filepath.Base(strmPath)),
				"mode", source, "storage", slug, "strm_path", strmPath, "cloud_path", cloudPath)
		}
		if !in.SkipDBWrite {
			if cfg.Publisher != nil {
				cfg.Publisher.Publish(ctx, domain.EventStrmUpdated, rec)
			}
			if cfg.Refresher != nil {
				_ = cfg.Refresher.ScheduleRefresh(ctx, cfg.ServerName, strmPath, in.MediaType)
			}
		}
	} else if cfg.Logger != nil {
		cfg.Logger.DebugContext(ctx, fmt.Sprintf("STRM 内容未变更，保留原文件：%s", filepath.Base(strmPath)),
			"mode", source, "strm_path", strmPath)
	}

	return &WriteResult{
		StrmPath:  strmPath,
		Content:   content,
		Unchanged: unchanged,
		Record:    rec,
	}, nil
}

// NotifyWritten 在调用方批量提交 strm_record 事务后补发 EventStrmUpdated 与媒体服务器刷新，确保落库先于外部读取。
func (w *Writer) NotifyWritten(ctx context.Context, rec *domain.StrmRecord, mediaType domain.MediaType) {
	if w == nil || rec == nil {
		return
	}
	w.mu.RLock()
	cfg := w.cfg
	w.mu.RUnlock()
	if cfg.Publisher != nil {
		cfg.Publisher.Publish(ctx, domain.EventStrmUpdated, rec)
	}
	if cfg.Refresher != nil && rec.StrmPath != "" {
		_ = cfg.Refresher.ScheduleRefresh(ctx, cfg.ServerName, rec.StrmPath, mediaType)
	}
}

// MoveOrRenameStrm 在云盘文件重命名或移动后原子生成新 .strm，按需同步迁移同主干本地伴生字幕/NFO，再安全清理旧 .strm。
func (w *Writer) MoveOrRenameStrm(ctx context.Context, oldStrmPath string, newIn WriteInput, followCompanions bool) (*WriteResult, error) {
	cleanOld := filepath.Clean(strings.TrimSpace(oldStrmPath))
	res, err := w.writeAtomicInternal(ctx, newIn, cleanOld)
	if err != nil {
		return nil, err
	}
	cleanNew := filepath.Clean(strings.TrimSpace(res.StrmPath))
	if cleanOld == "" || cleanOld == "." || cleanOld == cleanNew {
		return res, nil
	}
	var errs []error
	if followCompanions {
		if cerr := moveMatchingLocalCompanions(cleanOld, cleanNew); cerr != nil {
			errs = append(errs, cerr)
		}
	}
	if derr := w.SafeDeleteStrm(ctx, cleanOld); derr != nil {
		errs = append(errs, derr)
	}
	if len(errs) > 0 {
		return res, errors.Join(errs...)
	}
	return res, nil
}

func moveMatchingLocalCompanions(oldStrmPath, newStrmPath string) error {
	oldDir := filepath.Dir(oldStrmPath)
	newDir := filepath.Dir(newStrmPath)
	oldStem := strings.TrimSuffix(filepath.Base(oldStrmPath), filepath.Ext(oldStrmPath))
	newStem := strings.TrimSuffix(filepath.Base(newStrmPath), filepath.Ext(newStrmPath))
	if oldStem == "" || newStem == "" {
		return nil
	}
	entries, err := os.ReadDir(oldDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("读取旧伴生文件目录失败(%s): %w", oldDir, err)
	}
	type movePair struct {
		src string
		dst string
	}
	var pairs []movePair
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !IsProtectedCompanionPath(name) {
			continue
		}
		if len(name) <= len(oldStem) || !strings.EqualFold(name[:len(oldStem)], oldStem) {
			continue
		}
		rest := name[len(oldStem):]
		if !strings.HasPrefix(rest, ".") && !strings.HasPrefix(rest, "-") {
			continue
		}
		src := filepath.Join(oldDir, name)
		dst := filepath.Join(newDir, newStem+rest)
		if filepath.Clean(src) == filepath.Clean(dst) {
			continue
		}
		pairs = append(pairs, movePair{src: src, dst: dst})
	}
	if len(pairs) == 0 {
		return nil
	}

	// BUG-234：先全量检查目标是否已存在同名伴生文件，命中冲突直接拒绝静默覆盖并保留源/目标双方文件
	var conflictErrs []error
	for _, p := range pairs {
		_, statErr := os.Lstat(p.dst)
		if statErr == nil {
			conflictErrs = append(conflictErrs, fmt.Errorf("%w: %s (源: %s)", ErrCompanionConflict, p.dst, p.src))
		} else if !os.IsNotExist(statErr) {
			conflictErrs = append(conflictErrs, fmt.Errorf("检查目标伴生文件失败(%s): %w", p.dst, statErr))
		}
	}
	if len(conflictErrs) > 0 {
		return errors.Join(conflictErrs...)
	}

	if err := os.MkdirAll(newDir, 0o755); err != nil {
		return fmt.Errorf("创建目标伴生目录失败(%s): %w", newDir, err)
	}

	var renameErrs []error
	for _, p := range pairs {
		if _, statErr := os.Lstat(p.dst); statErr == nil {
			renameErrs = append(renameErrs, fmt.Errorf("%w: %s (源: %s)", ErrCompanionConflict, p.dst, p.src))
			continue
		} else if !os.IsNotExist(statErr) {
			renameErrs = append(renameErrs, fmt.Errorf("检查目标伴生文件失败(%s): %w", p.dst, statErr))
			continue
		}
		if rerr := os.Rename(p.src, p.dst); rerr != nil {
			renameErrs = append(renameErrs, fmt.Errorf("迁移伴生文件失败(%s -> %s): %w", p.src, p.dst, rerr))
		}
	}
	return errors.Join(renameErrs...)
}

func (w *Writer) validateDeleteTarget(ctx context.Context, cfg WriterConfig, strmPath string) (string, string, error) {
	if IsProtectedCompanionPath(strmPath) || !strings.HasSuffix(strings.ToLower(strmPath), ".strm") {
		if cfg.Logger != nil {
			cfg.Logger.WarnContext(ctx, "拦截非法 STRM 删除请求（命中伴生文件保护）",
				"strm_path", strmPath, "reason", "protected_companion")
		}
		return "", "", fmt.Errorf("%w: %s", ErrProtectedCompanion, strmPath)
	}
	if domain.HasDotDotSegment(strmPath) || !filepath.IsAbs(filepath.Clean(strings.TrimSpace(strmPath))) {
		return "", "", fmt.Errorf("strm: 非法的 STRM 删除路径 %q", strmPath)
	}
	guardOpts := cfg.pathGuardOptions()
	cleanStrmPath, status, msg := domain.ValidateSafeLocalPath(strmPath, guardOpts)
	if status != domain.PathStatusOK {
		if cfg.Logger != nil {
			cfg.Logger.WarnContext(ctx, "拦截受保护路径的 STRM 删除请求",
				"strm_path", strmPath, "status", status, "reason", msg)
		}
		return "", "", fmt.Errorf("strm: 拒绝删除受保护或非法路径 %q: %s", strmPath, msg)
	}
	roots := cfg.effectiveStrmRoots()
	stopRoot := cfg.Projector.StrmRoot
	if len(roots) > 0 {
		validPath, rErr := domain.ValidatePathStrictlyUnderRoots(cleanStrmPath, roots...)
		if rErr != nil {
			if cfg.Logger != nil {
				cfg.Logger.WarnContext(ctx, "拦截越界 STRM 删除请求（不在允许的 STRM 根目录内）",
					"strm_path", strmPath, "allowed_roots", roots, "reason", rErr.Error())
			}
			return "", "", fmt.Errorf("strm: 禁止删除 STRM 根目录范围外的文件 %q: %w", strmPath, rErr)
		}
		cleanStrmPath = validPath
		bestRoot := ""
		for _, r := range roots {
			if domain.PathSameOrUnder(cleanStrmPath, r) && len(r) > len(bestRoot) {
				bestRoot = r
			}
		}
		if bestRoot != "" {
			stopRoot = bestRoot
		}
	}
	return cleanStrmPath, stopRoot, nil
}

// SafeDeleteStrm 仅安全删除指定的 .strm 文件，严格保护同级 .ass/.srt/.nfo/-mediainfo.json 等伴生文件，并向上清理空目录。
func (w *Writer) SafeDeleteStrm(ctx context.Context, strmPath string) error {
	w.mu.RLock()
	cfg := w.cfg
	w.mu.RUnlock()

	cleanStrmPath, stopRoot, err := w.validateDeleteTarget(ctx, cfg, strmPath)
	if err != nil {
		return err
	}
	strmPath = cleanStrmPath

	if err := func() error {
		unlockPath := w.lockPath(strmPath)
		defer unlockPath()

		// BUG-233：删除本地 .strm 前记录旧快照，若 DeleteStrmByPath 失败则尽力恢复文件、返回明确错误且不发布 strm.deleted
		var (
			prevContent []byte
			hadPrev     bool
			prevPerm    os.FileMode = 0o644
			prevMtime   time.Time
		)
		if existing, rerr := os.ReadFile(strmPath); rerr == nil {
			prevContent = existing
			hadPrev = true
			if st, serr := os.Stat(strmPath); serr == nil {
				prevPerm = st.Mode().Perm()
				if prevPerm == 0 {
					prevPerm = 0o644
				}
				prevMtime = st.ModTime()
			}
		}
		// 防线 2：先登记内部自删抑制令牌，再执行 os.Remove，彻底阻断 Emby 实时监听回调 media_del 回环
		if cfg.OnBeforeSelfDelete != nil {
			cfg.OnBeforeSelfDelete(strmPath)
		}
		if err := os.Remove(strmPath); err != nil && !os.IsNotExist(err) {
			if cfg.Logger != nil {
				cfg.Logger.WarnContext(ctx, "删除 STRM 文件失败", "strm_path", strmPath, "error", err.Error())
			}
			return err
		}
		if cfg.Store != nil {
			if derr := cfg.Store.DeleteStrmByPath(ctx, strmPath); derr != nil {
				var rollbackErr error
				if hadPrev {
					if rerr := atomicWriteFileOpts(strmPath, prevContent, prevPerm, prevMtime, true); rerr != nil {
						rollbackErr = fmt.Errorf("回滚恢复已删除 STRM 文件失败(%s): %w", strmPath, rerr)
					}
				}
				if cfg.Logger != nil {
					attrs := []any{"strm_path", strmPath, "error", derr.Error()}
					if rollbackErr != nil {
						attrs = append(attrs, "rollback_error", rollbackErr.Error())
					}
					cfg.Logger.WarnContext(ctx, "删除 STRM 索引记录失败，已中止删除事件广播", attrs...)
				}
				if rollbackErr != nil {
					return errors.Join(derr, rollbackErr)
				}
				return derr
			}
		}
		cleanupEmptyParentDirs(filepath.Dir(strmPath), stopRoot, cfg.OnBeforeSelfDelete, cfg.effectiveProtectedBoundaryDirs())
		return nil
	}(); err != nil {
		return err
	}

	if cfg.Logger != nil {
		cfg.Logger.InfoContext(ctx, fmt.Sprintf("已安全清理 STRM 文件：%s", filepath.Base(strmPath)),
			"action", "delete_strm", "strm_path", strmPath)
	}
	if cfg.Publisher != nil {
		cfg.Publisher.Publish(ctx, domain.EventStrmDeleted, map[string]any{"strm_path": strmPath})
	}
	if cfg.Refresher != nil {
		if dr, ok := cfg.Refresher.(interface {
			ScheduleDeleteRefresh(context.Context, string, string, domain.MediaType) error
		}); ok {
			_ = dr.ScheduleDeleteRefresh(ctx, cfg.ServerName, strmPath, domain.MediaTypeUnknown)
		} else {
			_ = cfg.Refresher.ScheduleRefresh(ctx, cfg.ServerName, strmPath, domain.MediaTypeUnknown)
		}
	}
	return nil
}

// SafeDeleteOrphanStrm 在同路径互斥锁保护下复核并安全清理孤儿 .strm 文件：
// 1. 若路径处于批量写入待提交索引窗口，直接中止不删；
// 2. 若磁盘文件已被替换或身份与 expectedInfo 不一致，直接中止不删；
// 3. 实时复核数据库：若读库报错或已存在有效 strm_record，直接中止不删；
// 4. 仅删除确认无记录的孤儿 .strm 文件本身，绝不顺带删除任何有效 strm_record 或伴生文件。
func (w *Writer) SafeDeleteOrphanStrm(ctx context.Context, strmPath string, expectedInfo os.FileInfo) (bool, error) {
	w.mu.RLock()
	cfg := w.cfg
	w.mu.RUnlock()

	cleanStrmPath, stopRoot, err := w.validateDeleteTarget(ctx, cfg, strmPath)
	if err != nil {
		return false, err
	}
	strmPath = cleanStrmPath

	var deleted bool
	if err := func() error {
		unlockPath := w.lockPath(strmPath)
		defer unlockPath()

		if w.IsPendingCommit(strmPath) {
			return nil
		}

		curInfo, lerr := os.Lstat(strmPath)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				return nil
			}
			return lerr
		}
		if !curInfo.Mode().IsRegular() {
			return nil
		}
		if expectedInfo != nil {
			if !os.SameFile(expectedInfo, curInfo) ||
				expectedInfo.Size() != curInfo.Size() ||
				!expectedInfo.ModTime().Equal(curInfo.ModTime()) {
				return nil
			}
		}

		if cfg.Store != nil {
			rec, rerr := cfg.Store.GetStrmByPath(ctx, strmPath)
			if rerr != nil {
				return rerr
			}
			if rec != nil {
				return nil
			}
		}

		if cfg.OnBeforeSelfDelete != nil {
			cfg.OnBeforeSelfDelete(strmPath)
		}
		if rerr := os.Remove(strmPath); rerr != nil {
			if os.IsNotExist(rerr) {
				return nil
			}
			if cfg.Logger != nil {
				cfg.Logger.WarnContext(ctx, "清理孤儿 STRM 文件失败", "strm_path", strmPath, "error", rerr.Error())
			}
			return rerr
		}
		cleanupEmptyParentDirs(filepath.Dir(strmPath), stopRoot, cfg.OnBeforeSelfDelete, cfg.effectiveProtectedBoundaryDirs())
		deleted = true
		return nil
	}(); err != nil {
		return false, err
	}
	if !deleted {
		return false, nil
	}

	if cfg.Logger != nil {
		cfg.Logger.InfoContext(ctx, fmt.Sprintf("已安全清理孤儿 STRM 文件：%s", filepath.Base(strmPath)),
			"action", "delete_orphan_strm", "strm_path", strmPath)
	}
	if cfg.Publisher != nil {
		cfg.Publisher.Publish(ctx, domain.EventStrmDeleted, map[string]any{"strm_path": strmPath})
	}
	if cfg.Refresher != nil {
		if dr, ok := cfg.Refresher.(interface {
			ScheduleDeleteRefresh(context.Context, string, string, domain.MediaType) error
		}); ok {
			_ = dr.ScheduleDeleteRefresh(ctx, cfg.ServerName, strmPath, domain.MediaTypeUnknown)
		} else {
			_ = cfg.Refresher.ScheduleRefresh(ctx, cfg.ServerName, strmPath, domain.MediaTypeUnknown)
		}
	}
	return true, nil
}

// defaultProtectedStrmTypeDirs 定义 STRM 根下严禁在空目录回收时被连带删除的共享一级类型目录名（小写匹配）。
var defaultProtectedStrmTypeDirs = map[string]struct{}{
	"电影":            {},
	"电视剧":           {},
	"动漫":            {},
	"纪录片":           {},
	"综艺":            {},
	"儿童":            {},
	"其他":            {},
	"movies":        {},
	"movie":         {},
	"tv":            {},
	"shows":         {},
	"series":        {},
	"anime":         {},
	"documentaries": {},
	"variety":       {},
}

func pathMatchesAnyBoundaryDir(cur string, boundaries []string) bool {
	if len(boundaries) == 0 {
		return false
	}
	curVariants := domain.NormalizePathVariants(cur)
	if len(curVariants) == 0 {
		return false
	}
	for _, b := range boundaries {
		trimmed := strings.TrimSpace(b)
		if trimmed == "" || domain.HasDotDotSegment(trimmed) {
			continue
		}
		for _, bv := range domain.NormalizePathVariants(trimmed) {
			bNorm := strings.ToLower(filepath.ToSlash(filepath.Clean(bv)))
			for _, cv := range curVariants {
				if strings.ToLower(filepath.ToSlash(filepath.Clean(cv))) == bNorm {
					return true
				}
			}
		}
	}
	return false
}

func isProtectedStrmCategoryOrTypeDir(cur, cleanStop string, extraProtected []string) bool {
	if pathMatchesAnyBoundaryDir(cur, extraProtected) {
		return true
	}
	// 计算相对于 cleanStop（兼容符号链接变体）的相对路径，精准拦截一级类型目录与标准二级分类分区
	stopVariants := domain.NormalizePathVariants(cleanStop)
	curVariants := domain.NormalizePathVariants(cur)
	for _, cv := range curVariants {
		cleanC := filepath.Clean(cv)
		for _, sv := range stopVariants {
			cleanS := filepath.Clean(sv)
			rel, err := filepath.Rel(cleanS, cleanC)
			if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				continue
			}
			relSlash := strings.Trim(filepath.ToSlash(rel), "/")
			if relSlash == "" {
				return true
			}
			lowRel := strings.ToLower(relSlash)
			// 1. 直接一级子目录命中共享媒体类型目录名（如 电影 / 电视剧 / Movies / TV / Anime）
			if !strings.Contains(lowRel, "/") {
				if _, ok := defaultProtectedStrmTypeDirs[lowRel]; ok {
					return true
				}
			}
			// 2. 命中标准子库分类分区（如 电影/华语电影、电视剧/国产剧 等）
			for _, part := range DefaultLibraryPartitions {
				if strings.EqualFold(relSlash, strings.Trim(filepath.ToSlash(part), "/")) {
					return true
				}
			}
		}
	}
	return false
}

func cleanupEmptyParentDirs(dir, stopRoot string, onBeforeDelete func(paths ...string), extraProtected ...[]string) {
	if strings.TrimSpace(stopRoot) == "" {
		return
	}
	cleanStop := filepath.Clean(stopRoot)
	if cleanStop == "" || cleanStop == "." || cleanStop == "/" {
		return
	}
	var mergedExtra []string
	for _, grp := range extraProtected {
		mergedExtra = append(mergedExtra, grp...)
	}
	cur := filepath.Clean(dir)
	for depth := 0; depth < 6; depth++ {
		if cur == "" || cur == "." || cur == "/" {
			break
		}
		if !domain.PathSameOrUnder(cur, cleanStop) || strings.EqualFold(filepath.Clean(cur), cleanStop) {
			break
		}
		if isProtectedStrmCategoryOrTypeDir(cur, cleanStop, mergedExtra) {
			break
		}
		entries, err := os.ReadDir(cur)
		if err != nil || len(entries) > 0 {
			break
		}
		if onBeforeDelete != nil {
			onBeforeDelete(cur)
		}
		if err := os.Remove(cur); err != nil {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
}

// atomicWriteFile 在目标同目录创建临时文件 → 写入 → fsync → close → rename 原子替换。
func atomicWriteFile(dst string, data []byte, perm os.FileMode) error {
	return atomicWriteFileOpts(dst, data, perm, time.Time{}, true)
}

// atomicWriteFileKeepMtime 原子覆盖文件，并在 mtime 非零时严格恢复原始修改时间（避免触发 Emby/Jellyfin 重扫）。
func atomicWriteFileKeepMtime(dst string, data []byte, perm os.FileMode, mtime time.Time) error {
	return atomicWriteFileOpts(dst, data, perm, mtime, true)
}

// atomicWriteFileOpts 原子替换文件；doSync=false 时跳过逐文件 f.Sync() 供全量 STRM 扫描避免 3 万次磁盘 fsync 风暴。
func atomicWriteFileOpts(dst string, data []byte, perm os.FileMode, mtime time.Time, doSync bool) error {
	dir := filepath.Dir(dst)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	rnd := make([]byte, 8)
	_, _ = rand.Read(rnd)
	// LOOP8-05：使用固定短临时名（与目标文件名长度完全解耦，28B），避免 238–240B 合法文件名触发 ENAMETOOLONG
	tmpPath := filepath.Join(dir, ".mp-neo.tmp."+hex.EncodeToString(rnd))

	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if doSync {
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if !mtime.IsZero() {
		_ = os.Chtimes(tmpPath, mtime, mtime)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	if !mtime.IsZero() {
		_ = os.Chtimes(dst, mtime, mtime)
	}
	cleanup = false
	return nil
}

// StrmRecordCursorLister 为全库 STRM URL 格式化提供的游标分页读取窄接口。
type StrmRecordCursorLister interface {
	ListStrmRecordsAfterID(ctx context.Context, afterID int64, limit int) ([]domain.StrmRecord, error)
}

// RewriteStats 描述批量转换存量 STRM 文件的结果统计。
type RewriteStats struct {
	Total          int64  `json:"total"`
	Updated        int64  `json:"updated"`
	Unchanged      int64  `json:"unchanged"`
	SkippedMissing int64  `json:"skipped_missing"`
	Failed         int64  `json:"failed"`
	DurationMs     int64  `json:"duration_ms"`
	LastError      string `json:"last_error,omitempty"`
}

// RewriteExistingKeepMtime 按当前 Writer 配置全量重构存量 .strm URL（严格保留原文件 mtime 避免 Emby 重扫）。
func (w *Writer) RewriteExistingKeepMtime(ctx context.Context) (*RewriteStats, error) {
	if w == nil {
		return nil, errors.New("strm: Writer 未初始化")
	}
	w.mu.RLock()
	redirectBase := w.cfg.RedirectBaseURL
	urlTemplate := w.cfg.URLTemplate
	w.mu.RUnlock()
	return w.RewriteExistingKeepMtimeWithTemplate(ctx, redirectBase, urlTemplate)
}

// RewriteExistingKeepMtimeWithTemplate 使用请求局部的 RedirectBaseURL 与 URLTemplate 副本重构存量 .strm URL，
// 绝不修改 Writer 全局共享模板状态（杜绝 save_template=false 污染全局模板及并发请求互覆），
// 并对每个目标 .strm 文件加持 lockPath 并发互斥保护。
func (w *Writer) RewriteExistingKeepMtimeWithTemplate(ctx context.Context, overrideBaseURL, overrideTemplate string) (*RewriteStats, error) {
	if w == nil {
		return nil, errors.New("strm: Writer 未初始化")
	}
	w.mu.RLock()
	store := w.cfg.Store
	logger := w.cfg.Logger
	localCfg := w.cfg
	w.mu.RUnlock()
	if strings.TrimSpace(overrideBaseURL) != "" {
		localCfg.RedirectBaseURL = strings.TrimSpace(overrideBaseURL)
	}
	localCfg.URLTemplate = strings.TrimSpace(overrideTemplate)
	renderWriter := Writer{cfg: localCfg}
	allowedRoots := localCfg.effectiveStrmRoots()

	lister, ok := store.(StrmRecordCursorLister)
	if !ok || lister == nil {
		return nil, errors.New("strm: 当前存储不支持游标遍历 strm_record")
	}

	started := time.Now()
	var total, updated, unchanged, missing, failed atomic.Int64
	var errMu sync.Mutex
	var lastErr string

	const batchSize = 1000
	const workers = 12

	var afterID int64
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		batch, err := lister.ListStrmRecordsAfterID(ctx, afterID, batchSize)
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		afterID = batch[len(batch)-1].ID

		jobs := make(chan domain.StrmRecord, len(batch))
		var wg sync.WaitGroup
		workerN := workers
		if len(batch) < workerN {
			workerN = len(batch)
		}
		for i := 0; i < workerN; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for rec := range jobs {
					total.Add(1)
					p := strings.TrimSpace(rec.StrmPath)
					if p == "" || !strings.HasSuffix(strings.ToLower(p), ".strm") || IsProtectedCompanionPath(p) {
						missing.Add(1)
						continue
					}
					cleanTarget, verr := w.ValidateTargetPath(p)
					if verr == nil && len(allowedRoots) > 0 {
						cleanTarget, verr = domain.ValidatePathStrictlyUnderRoots(cleanTarget, allowedRoots...)
					}
					if verr != nil {
						failed.Add(1)
						errMu.Lock()
						lastErr = fmt.Sprintf("%s: %v", p, verr)
						errMu.Unlock()
						continue
					}
					func(targetPath string, r domain.StrmRecord) {
						unlockPath := w.lockPath(targetPath)
						defer unlockPath()

						info, serr := os.Lstat(targetPath)
						if serr != nil {
							if errors.Is(serr, os.ErrNotExist) {
								missing.Add(1)
								return
							}
							failed.Add(1)
							errMu.Lock()
							lastErr = fmt.Sprintf("%s: %v", targetPath, serr)
							errMu.Unlock()
							return
						}
						if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
							failed.Add(1)
							errMu.Lock()
							lastErr = fmt.Sprintf("%s: 拒绝重写软链接或非常规文件", targetPath)
							errMu.Unlock()
							return
						}
						rel := domain.MediaRelPath(r.MediaRelPath)
						wantURL := renderWriter.BuildRedirectURL(WriteInput{
							MediaRelPath:     rel,
							TargetStrmPath:   targetPath,
							StorageSlug:      r.StorageSlug,
							RemoteFileID:     r.RemoteFileID,
							PickCode:         r.PickCode,
							ShareCode:        r.ShareCode,
							ShareReceiveCode: r.ShareReceiveCode,
							CloudPath:        r.CloudPath,
						})
						wantBytes := []byte(wantURL + "\n")
						if oldBytes, rerr := os.ReadFile(targetPath); rerr == nil && bytes.Equal(oldBytes, wantBytes) {
							unchanged.Add(1)
							return
						}
						if werr := atomicWriteFileKeepMtime(targetPath, wantBytes, 0o644, info.ModTime()); werr != nil {
							failed.Add(1)
							errMu.Lock()
							lastErr = fmt.Sprintf("%s: %v", targetPath, werr)
							errMu.Unlock()
							return
						}
						updated.Add(1)
					}(cleanTarget, rec)
				}
			}()
		}
		for _, rec := range batch {
			jobs <- rec
		}
		close(jobs)
		wg.Wait()
	}

	stats := &RewriteStats{
		Total:          total.Load(),
		Updated:        updated.Load(),
		Unchanged:      unchanged.Load(),
		SkippedMissing: missing.Load(),
		Failed:         failed.Load(),
		DurationMs:     time.Since(started).Milliseconds(),
		LastError:      lastErr,
	}
	if logger != nil {
		logger.InfoContext(ctx, fmt.Sprintf("存量 STRM 格式转换完成（保 mtime）：更新 %d / 未变 %d / 缺失 %d / 失败 %d",
			stats.Updated, stats.Unchanged, stats.SkippedMissing, stats.Failed),
			"total", stats.Total,
			"updated", stats.Updated,
			"unchanged", stats.Unchanged,
			"missing", stats.SkippedMissing,
			"failed", stats.Failed,
			"duration_ms", stats.DurationMs,
		)
	}
	return stats, nil
}

// SignRedirectParams 计算重定向短 HMAC-SHA256 签名（截断 16 hex 字符）。
func SignRedirectParams(secret, storage, pickCode, shareCode, fileID, relPath string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(storage + "|" + pickCode + "|" + shareCode + "|" + fileID + "|" + relPath))
	return hex.EncodeToString(mac.Sum(nil))[:16]
}

// VerifyRedirectSignature 恒定时间校验重定向签名。
func VerifyRedirectSignature(secret, provided, storage, pickCode, shareCode, fileID, relPath string) bool {
	if secret == "" {
		return true
	}
	if provided == "" {
		return false
	}
	expected := SignRedirectParams(secret, storage, pickCode, shareCode, fileID, relPath)
	return hmac.Equal([]byte(expected), []byte(provided))
}
