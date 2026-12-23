package chain

import (
	"context"
	"errors"
	"fmt"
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

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

// TransferMode 标识整理任务执行的底层管线。
type TransferMode string

const (
	TransferModeLocalCopy     TransferMode = "copy"
	TransferModeLocalLink     TransferMode = "link"
	TransferModeLocalSoftlink TransferMode = "softlink"
	TransferModeLocalMove     TransferMode = "move"
)

// ParseTransferMode 严格解析并校验整理模式枚举，支持常见别名（hardlink -> link, symlink -> softlink），未知值返回 false。
func ParseTransferMode(raw string) (TransferMode, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "copy":
		return TransferModeLocalCopy, true
	case "link", "hardlink":
		return TransferModeLocalLink, true
	case "softlink", "symlink":
		return TransferModeLocalSoftlink, true
	case "move":
		return TransferModeLocalMove, true
	default:
		return "", false
	}
}

// IsSupportedTransferStorage 判断存储标识是否属于已支持的本地存储。
func IsSupportedTransferStorage(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	return s == "" || s == "local"
}

// TransferTask 描述单条进入统一整理状态机的媒体文件整理请求。
type TransferTask struct {
	SrcStorage               string                   `json:"src_storage"`
	SrcPath                  string                   `json:"src_path"`
	DestStorage              string                   `json:"dest_storage"`
	DestRoot                 string                   `json:"dest_root,omitempty"` // 可选：单次手动整理覆盖默认本地媒体库根目录
	MediaRelPath             domain.MediaRelPath      `json:"media_rel_path"`
	Mode                     TransferMode             `json:"mode"`
	OverwriteMode            string                   `json:"overwrite_mode,omitempty"`  // never | size | latest | always
	CompanionFiles           []CompanionFile          `json:"companion_files,omitempty"` // 伴生 .ass/.srt/.nfo/.mka
	Media                    *domain.MediaInfo        `json:"media,omitempty"`
	Parsed                   *domain.ParsedMedia      `json:"parsed,omitempty"`
	DownloadHash             string                   `json:"download_hash,omitempty"`
	SubscribeID              int64                    `json:"subscribe_id,omitempty"`
	Season                   int                      `json:"season,omitempty"`
	HasSeason                bool                     `json:"has_season,omitempty"` // 区分未设置季号与显式第 0 季 (S00)
	Episodes                 []int                    `json:"episodes,omitempty"`
	EpisodeGroup             string                   `json:"episode_group,omitempty"`
	VersionID                string                   `json:"version_id,omitempty"`
	FileSize                 int64                    `json:"file_size,omitempty"`
	ServerName               string                   `json:"server_name,omitempty"`
	ReplaceLogIDs            []int64                  `json:"replace_log_ids,omitempty"` // 重新整理完成后需额外清理的旧历史 ID
	ReplaceOldTargets        []ReplacedTargetSnapshot `json:"-"`                         // 重新整理/洗版前记录的旧目标快照，仅在新目标成功落盘后按需安全清理
	ReplaceReason            string                   `json:"-"`                         // 替旧原因："upgrade"（洗版自动替旧）| "latest"（overwrite_mode=latest 同集替旧）| "reorganize"（默认，手动重新整理）
	SkipLatestSiblingCleanup bool                     `json:"-"`                         // 多版本共存等场景禁止 overwrite_mode=latest 扫描删除同目录其他版本文件
	SourceRoot               string                   `json:"source_root,omitempty"`     // 可选：来源下载根目录（仅用于移动模式安全清理空子目录时的边界保护）
	Scraping                 bool                     `json:"scraping,omitempty"`        // 是否在整理成功后按目录策略与 ScrapingSwitchs 触发本地元数据/封面刮削落盘
}

// ReplacedTargetSnapshot 描述重新整理前旧历史对应的本地目标快照（先新后旧防丢片）。
type ReplacedTargetSnapshot struct {
	LogID       int64  `json:"log_id,omitempty"`
	Dest        string `json:"dest,omitempty"`
	DestStorage string `json:"dest_storage,omitempty"`
	IsDir       bool   `json:"is_dir,omitempty"`
}

// CompanionFile 表示需随主视频文件同步改名/移动的伴生字幕或元数据文件。
type CompanionFile struct {
	SrcPath    string `json:"src_path"`
	TargetName string `json:"target_name"`
}

// TransferOutcome 表示统一整理状态机的执行结果。
type TransferOutcome struct {
	TransferID      int64               `json:"transfer_id"`
	MediaRelPath    domain.MediaRelPath `json:"media_rel_path"`
	DestPath        string              `json:"dest_path"`
	DestStorage     string              `json:"dest_storage,omitempty"`
	ActualMode      TransferMode        `json:"mode,omitempty"`
	Skipped         bool                `json:"skipped,omitempty"`
	Status          bool                `json:"status"`
	Error           string              `json:"error,omitempty"`
	CompanionErrors []string            `json:"companion_errors,omitempty"`
}

// MainMediaLanded 返回主视频文件（或原盘目录）是否已成功落盘；
// 包含正常完成、覆盖跳过以及主视频已落盘但个别伴生字幕整理失败的部分成功场景。
func (o *TransferOutcome) MainMediaLanded() bool {
	if o == nil {
		return false
	}
	if o.Status {
		return true
	}
	return len(o.CompanionErrors) > 0 && strings.TrimSpace(o.DestPath) != ""
}

// TransferCompleteEventPayload 广播至 EventBus（供 SubscribeChain 全通道回消缺集）。
type TransferCompleteEventPayload struct {
	TransferID     int64                 `json:"transfer_id"`
	SubscribeID    int64                 `json:"subscribe_id,omitempty"`
	TMDBID         int                   `json:"tmdb_id,omitempty"`
	Title          string                `json:"title,omitempty"`
	Year           string                `json:"year,omitempty"`
	VoteAverage    float64               `json:"vote_average,omitempty"`
	Category       string                `json:"category,omitempty"`
	MediaType      domain.MediaType      `json:"media_type"`
	Season         int                   `json:"season"`
	Episodes       []int                 `json:"episodes,omitempty"`
	VersionID      string                `json:"version_id,omitempty"`
	ContentVariant domain.ContentVariant `json:"content_variant,omitempty"`
	DownloadHash   string                `json:"download_hash,omitempty"`
	MediaRelPath   domain.MediaRelPath   `json:"media_rel_path"`
	Skipped        bool                  `json:"skipped,omitempty"`
	FileSize       int64                 `json:"file_size,omitempty"`
	TotalSize      int64                 `json:"total_size,omitempty"`
	ResourceTerm   string                `json:"resource_term,omitempty"`
	WebSource      string                `json:"web_source,omitempty"`
	ReleaseGroup   string                `json:"release_group,omitempty"`
	ResourceType   string                `json:"resource_type,omitempty"`
	VideoFormat    string                `json:"video_format,omitempty"`
	VideoCodec     string                `json:"video_codec,omitempty"`
	VideoBit       string                `json:"video_bit,omitempty"`
	AudioCodec     string                `json:"audio_codec,omitempty"`
	TorrentTitle   string                `json:"torrent_title,omitempty"`
	OriginalTitle  string                `json:"original_title,omitempty"`
	Overview       string                `json:"overview,omitempty"`
	IMDBID         string                `json:"imdb_id,omitempty"`
	DoubanID       string                `json:"douban_id,omitempty"`
	BangumiID      int                   `json:"bangumi_id,omitempty"`
	Image          string                `json:"image,omitempty"`
}

// TransferFailedEventPayload 广播至 EventBus（供 SubscribeChain 撤回完成集并拉黑坏种）。
type TransferFailedEventPayload struct {
	TransferID     int64                 `json:"transfer_id,omitempty"`
	SubscribeID    int64                 `json:"subscribe_id,omitempty"`
	TMDBID         int                   `json:"tmdb_id,omitempty"`
	Title          string                `json:"title,omitempty"`
	MediaType      domain.MediaType      `json:"media_type"`
	Season         int                   `json:"season"`
	Episodes       []int                 `json:"episodes,omitempty"`
	VersionID      string                `json:"version_id,omitempty"`
	ContentVariant domain.ContentVariant `json:"content_variant,omitempty"`
	DownloadHash   string                `json:"download_hash,omitempty"`
	SrcPath        string                `json:"src_path"`
	Reason         string                `json:"reason"`
}

// TransferHistoryRecord 严格兼容存量 transferhistory 21 表原列（严禁新增/改写原列）。
type TransferHistoryRecord struct {
	ID           int64            `json:"id"`
	Src          string           `json:"src"`
	SrcStorage   string           `json:"src_storage"`
	SrcFileItem  map[string]any   `json:"src_fileitem,omitempty"`
	Dest         string           `json:"dest"`
	DestStorage  string           `json:"dest_storage"`
	DestFileItem map[string]any   `json:"dest_fileitem,omitempty"`
	Mode         string           `json:"mode"`
	Type         domain.MediaType `json:"type"`
	Category     string           `json:"category,omitempty"`
	Title        string           `json:"title"`
	Year         string           `json:"year"`
	TMDBID       int              `json:"tmdbid"`
	IMDBID       string           `json:"imdbid"`
	Seasons      string           `json:"seasons"`
	Episodes     string           `json:"episodes"`
	EpisodeGroup string           `json:"episode_group,omitempty"`
	Image        string           `json:"image,omitempty"`
	DownloadHash string           `json:"download_hash"`
	Status       bool             `json:"status"`
	ErrMsg       string           `json:"errmsg,omitempty"`
	Date         string           `json:"date"`
}

// LocalTransferExecutor 抽象本地文件硬链/复制/移动操作。
type LocalTransferExecutor interface {
	TransferLocal(ctx context.Context, srcPath, destPath string, mode TransferMode) error
}

// LocalTransferModeAwareExecutor 是 LocalTransferExecutor 的可选增强接口，
// 返回实际生效的传输模式（例如跨挂载点硬链接 EXDEV 自动降级为复制）与降级提示。
type LocalTransferModeAwareExecutor interface {
	TransferLocalWithOutcome(ctx context.Context, srcPath, destPath string, mode TransferMode) (actualMode TransferMode, fallbackWarning string, err error)
}

// LocalTransferProgress 描述本地文件复制或跨盘移动过程中的实时字节级进度。
type LocalTransferProgress struct {
	Stage            string // moving | copying | linking
	TransferredBytes int64
	TotalBytes       int64
	Percent          float64
	SpeedBytesPerSec int64
	ETASeconds       int64
}

// LocalTransferProgressExecutor 是 LocalTransferExecutor 的可选增强接口，
// 支持在跨盘移动或本地复制过程中实时上报字节进度与速率，供 /api/v1/transfer/queue 展示进度条。
type LocalTransferProgressExecutor interface {
	TransferLocalWithProgress(
		ctx context.Context,
		srcPath, destPath string,
		mode TransferMode,
		onProgress func(LocalTransferProgress),
	) (actualMode TransferMode, fallbackWarning string, err error)
}

// TransferHistoryDeleter 是 TransferHistoryStore 的可选增强接口，供异步重新整理完成后清理旧历史 ID。
type TransferHistoryDeleter interface {
	DeleteTransferHistoryByID(ctx context.Context, id int64) error
}

// TransferHistoryStore 抽象存量 transferhistory 表读写（严禁改写原表列定义）。
type TransferHistoryStore interface {
	InsertTransferHistory(ctx context.Context, rec *TransferHistoryRecord) (int64, error)
}

// TransferMetadataScraper 抽象整理成功后的本地 NFO 与海报/剧照刮削落盘钩子（由 L4 注入 metadata.LocalScraper）。
type TransferMetadataScraper interface {
	ScrapeAfterTransfer(ctx context.Context, task TransferTask, outcome *TransferOutcome) error
}

// TransferChainDeps 汇总统一整理状态机的全部注入依赖。
type TransferChainDeps struct {
	Projector          domain.PathProjector
	PathMutex          *keylock.PathMutex
	LocalExec          LocalTransferExecutor
	SourceDirGuard     func(ctx context.Context) func(dir string) bool
	HistoryStore       TransferHistoryStore
	Refresher          domain.MediaServerRefresher
	Scraper            TransferMetadataScraper
	Events             domain.EventPublisher
	EpisodeRemapHook   domain.EpisodeRemapHookInvoker
	OnBeforeSelfDelete func(paths ...string)
	Logger             *slog.Logger
	// ShutdownGraceTimeout 指定优雅停机等待在途整理收尾的最大宽限时长（零值按 ctx 剩余预算自动切分）。
	ShutdownGraceTimeout time.Duration
}

// ErrTransferChainClosed 表示整理链已进入停机排空阶段，拒绝接收新的整理或异步上传任务。
var ErrTransferChainClosed = errors.New("整理链正在关闭，暂不接受新任务")

// ActiveTransferTask 描述当前正在整理/上传/延迟等待秒传中的任务实时快照（供 /api/v1/transfer/queue 展示进度条）。
type ActiveTransferTask struct {
	Key           string  `json:"key"`
	Title         string  `json:"title"`
	Src           string  `json:"src"`
	Dest          string  `json:"dest"`
	Mode          string  `json:"mode"`
	State         string  `json:"state"` // copying | moving | completing | running
	StageLabel    string  `json:"stage_label,omitempty"`
	UploadedBytes int64   `json:"uploaded_bytes"`
	TotalBytes    int64   `json:"total_bytes"`
	Progress      float64 `json:"progress"`
	SpeedBPS      int64   `json:"speed_bps"`
	ETASeconds    int64   `json:"eta_seconds"`
	CanCancel     bool    `json:"can_cancel,omitempty"`
	StartedAt     string  `json:"started_at"`
	MediaType     string  `json:"type,omitempty"`
	Image         string  `json:"image,omitempty"`
	Seasons       string  `json:"seasons,omitempty"`
	Episodes      string  `json:"episodes,omitempty"`
	Category      string  `json:"category,omitempty"`
	Quality       string  `json:"quality,omitempty"`
	SrcStorage    string  `json:"src_storage,omitempty"`
	DestStorage   string  `json:"dest_storage,omitempty"`
	TMDBID        int     `json:"tmdb_id,omitempty"`
	SeasonNum     int     `json:"-"`
	DownloadHash  string  `json:"download_hash,omitempty"`
}

type activeTaskControl struct {
	cancel       context.CancelFunc
	silentCancel atomic.Bool
}

// TransferChain 统一本地硬链、复制、软链接与移动整理状态机。
type TransferChain struct {
	mu            sync.RWMutex
	deps          TransferChainDeps
	active        map[string]ActiveTransferTask
	controls      map[string]*activeTaskControl
	activeTokens  map[string]uint64 // 每个活跃 key 的所有权代际令牌，杜绝前序任务延迟清理误删同路径后继任务
	trackSeq      atomic.Uint64
	batchDepth    int
	bgCtx         context.Context
	bgCancel      context.CancelFunc
	closing       bool
	closingAtomic atomic.Bool
	drainCh       chan struct{}
	drainOnce     sync.Once
	bgWG          sync.WaitGroup
	graceTimeout  time.Duration
}

// NewTransferChain 创建统一整理状态机。
func NewTransferChain(deps TransferChainDeps) *TransferChain {
	if deps.PathMutex == nil {
		deps.PathMutex = keylock.NewPathMutex()
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &TransferChain{
		deps:         deps,
		active:       make(map[string]ActiveTransferTask),
		controls:     make(map[string]*activeTaskControl),
		activeTokens: make(map[string]uint64),
		bgCtx:        bgCtx,
		bgCancel:     bgCancel,
		drainCh:      make(chan struct{}),
		graceTimeout: deps.ShutdownGraceTimeout,
	}
}

// IsClosing 返回整理链是否已进入停机排空状态。
func (c *TransferChain) IsClosing() bool {
	if c == nil {
		return false
	}
	return c.closingAtomic.Load()
}

func (c *TransferChain) tryBeginTrackedTask() bool {
	c.mu.Lock()
	if c.closing {
		c.mu.Unlock()
		return false
	}
	c.bgWG.Add(1)
	c.mu.Unlock()
	return true
}

func (c *TransferChain) cancelAllBg() {
	if c.bgCancel != nil {
		c.bgCancel()
	}
	c.mu.RLock()
	cancels := make([]context.CancelFunc, 0, len(c.controls))
	for _, ctrl := range c.controls {
		if ctrl != nil && ctrl.cancel != nil {
			cancels = append(cancels, ctrl.cancel)
		}
	}
	c.mu.RUnlock()
	for _, cancelFn := range cancels {
		cancelFn()
	}
}

func computeShutdownGrace(ctx context.Context, limit time.Duration, fallback time.Duration) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		rem := time.Until(deadline)
		if rem <= 0 {
			return 0
		}
		// 60% 预算用于等待在途任务优雅完成，留 40% 给强制 cancel 后保存断点与回调收尾
		grace := rem * 60 / 100
		if grace <= 0 {
			grace = rem / 2
		}
		if limit > 0 && grace > limit {
			grace = limit
		}
		return grace
	}
	if limit > 0 {
		return limit
	}
	return fallback
}

// CloseContext 优雅关闭整理链：
// 1. 立即停止接收新任务；
// 2. 在可控宽限超时窗口内等待在途整理收尾任务优雅完成；
// 3. 若宽限超时仍有在途任务，强制取消其上下文并继续等待收尾退出直至 ctx 截止。
func (c *TransferChain) CloseContext(ctx context.Context) error {
	if c == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}

	c.mu.Lock()
	c.closing = true
	c.closingAtomic.Store(true)
	graceLimit := c.graceTimeout
	drainCh := c.drainCh
	c.mu.Unlock()

	if drainCh != nil {
		c.drainOnce.Do(func() {
			close(drainCh)
		})
	}

	done := make(chan struct{})
	go func() {
		c.bgWG.Wait()
		close(done)
	}()

	// 无在途任务时零延迟直接收尾退出
	select {
	case <-done:
		c.cancelAllBg()
		return nil
	default:
	}

	// 阶段 1：宽限期内等待在途整理收尾任务优雅完成，不立即 cancel
	grace := computeShutdownGrace(ctx, graceLimit, 2*time.Second)
	if grace > 0 {
		timer := time.NewTimer(grace)
		select {
		case <-done:
			timer.Stop()
			c.cancelAllBg()
			return nil
		case <-ctx.Done():
			timer.Stop()
			c.cancelAllBg()
			return ctx.Err()
		case <-timer.C:
		}
	}

	// 阶段 2：宽限超时，强制 cancel 并继续等待全部收尾退出
	c.cancelAllBg()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close 优雅关闭整理链（默认 5 秒停机预算，等待收尾退出）。
func (c *TransferChain) Close() {
	if c == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.CloseContext(ctx)
}

// CancelTask 取消正在执行的整理任务。
func (c *TransferChain) CancelTask(key string) bool {
	if c == nil || strings.TrimSpace(key) == "" {
		return false
	}
	c.mu.RLock()
	ctrl := c.controls[key]
	c.mu.RUnlock()
	if ctrl == nil || ctrl.cancel == nil {
		return false
	}
	ctrl.cancel()
	return true
}

// CancelByDownloadHashSilently 按 download_hash 静默取消活跃的旧整理任务（用于订阅洗版删旧种或超时清种）。
// 静默取消不写入假失败整理历史、不推送失败告警通知，仅记录 INFO 日志并立即释放队列占位。
func (c *TransferChain) CancelByDownloadHashSilently(hash string, reason string) int {
	if c == nil {
		return 0
	}
	want := strings.ToLower(strings.TrimSpace(hash))
	if want == "" {
		return 0
	}
	var targets []*activeTaskControl
	var keys []string
	c.mu.RLock()
	for key, task := range c.active {
		if strings.ToLower(strings.TrimSpace(task.DownloadHash)) != want {
			continue
		}
		if ctrl := c.controls[key]; ctrl != nil && ctrl.cancel != nil {
			targets = append(targets, ctrl)
			keys = append(keys, key)
		}
	}
	c.mu.RUnlock()

	for _, ctrl := range targets {
		ctrl.silentCancel.Store(true)
		ctrl.cancel()
	}
	if len(targets) > 0 && c.deps.Logger != nil {
		c.deps.Logger.Info("检测到旧版种子被洗版替换或移除，已静默取消关联的整理任务",
			"download_hash", want,
			"canceled_count", len(targets),
			"keys", strings.Join(keys, ","),
			"reason", strings.TrimSpace(reason),
		)
	}
	return len(targets)
}

// BackgroundContext 返回整理链长生命周期后台上下文（仅在服务优雅停机时取消，不受 HTTP 请求断开影响）。
func (c *TransferChain) BackgroundContext() context.Context {
	if c == nil || c.bgCtx == nil {
		return context.Background()
	}
	return c.bgCtx
}

// EnqueuePendingTask 将尚未进入 Execute 阶段的后台整理项预先注册到活跃整理队列中，便于前端实时展示排队状态并支持取消。
func (c *TransferChain) EnqueuePendingTask(key string, task ActiveTransferTask, cancel context.CancelFunc) {
	if c == nil || strings.TrimSpace(key) == "" {
		return
	}
	task.Key = key
	if strings.TrimSpace(task.State) == "" {
		task.State = "queued"
	}
	if strings.TrimSpace(task.StageLabel) == "" {
		task.StageLabel = "排队等待整理"
	}
	if strings.TrimSpace(task.StartedAt) == "" {
		task.StartedAt = time.Now().Format("2006-01-02 15:04:05")
	}
	c.mu.Lock()
	if c.active == nil {
		c.active = make(map[string]ActiveTransferTask)
	}
	if c.controls == nil {
		c.controls = make(map[string]*activeTaskControl)
	}
	c.active[key] = task
	if cancel != nil {
		c.controls[key] = &activeTaskControl{cancel: cancel}
	}
	c.mu.Unlock()
}

// UpdatePendingTask 更新已注册排队任务的状态与展示信息（如切换至识别元数据阶段）。
func (c *TransferChain) UpdatePendingTask(key string, fn func(*ActiveTransferTask)) {
	if c == nil || strings.TrimSpace(key) == "" || fn == nil {
		return
	}
	c.updateActive(key, fn)
}

// RemovePendingTask 从活跃整理队列移除预注册的排队占位任务（交由 Execute 接管或任务被取消/失败时调用）。
func (c *TransferChain) RemovePendingTask(key string) {
	if c == nil || strings.TrimSpace(key) == "" {
		return
	}
	c.trackEnd(key)
}

// ActiveTasks 返回当前正在执行的整理任务队列快照（按开始时间与 Key 稳定排序）。
func (c *TransferChain) ActiveTasks() []ActiveTransferTask {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	out := make([]ActiveTransferTask, 0, len(c.active))
	for _, t := range c.active {
		out = append(out, t)
	}
	c.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartedAt != out[j].StartedAt {
			return out[i].StartedAt < out[j].StartedAt
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// HasActiveDownloadHash 返回指定 download_hash 是否仍有正在执行的活跃任务。
func (c *TransferChain) HasActiveDownloadHash(hash string) bool {
	if c == nil {
		return false
	}
	want := strings.ToLower(strings.TrimSpace(hash))
	if want == "" {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, t := range c.active {
		if strings.ToLower(strings.TrimSpace(t.DownloadHash)) == want {
			return true
		}
	}
	return false
}

// HasActiveSrcPath 返回指定源文件路径是否已在活跃整理队列中。
func (c *TransferChain) HasActiveSrcPath(srcPath string) bool {
	if c == nil {
		return false
	}
	want := strings.TrimSpace(srcPath)
	if want == "" {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, t := range c.active {
		if strings.TrimSpace(t.Src) == want {
			return true
		}
	}
	return false
}

func (c *TransferChain) trackStart(key string, task TransferTask) uint64 {
	title := task.MediaRelPath.String()
	mtype := ""
	image := ""
	category := ""
	quality := ""
	if task.Media != nil {
		if strings.TrimSpace(task.Media.Title) != "" {
			title = strings.TrimSpace(task.Media.Title)
		}
		mtype = string(task.Media.Type)
		image = strings.TrimSpace(task.Media.PosterPath)
		if image == "" {
			image = strings.TrimSpace(task.Media.BackdropPath)
		}
		category = strings.TrimSpace(task.Media.Category)
	}
	if task.Parsed != nil {
		quality = strings.TrimSpace(task.Parsed.ResourcePix)
		if quality == "" {
			quality = strings.TrimSpace(task.Parsed.ResourceType)
		}
	}
	seasonsStr := ""
	if task.HasSeason || task.Season > 0 {
		seasonsStr = fmt.Sprintf("S%02d", task.Season)
	}
	episodesStr := formatEpisodesRangeTag(task.Episodes)
	totalBytes := task.FileSize
	if totalBytes <= 0 && strings.TrimSpace(task.SrcPath) != "" {
		if fi, err := os.Stat(task.SrcPath); err == nil && !fi.IsDir() {
			totalBytes = fi.Size()
		}
	}
	tmdbID := 0
	if task.Media != nil {
		tmdbID = task.Media.TMDBID
	}
	token := c.trackSeq.Add(1)
	c.mu.Lock()
	if c.active == nil {
		c.active = make(map[string]ActiveTransferTask)
	}
	if c.activeTokens == nil {
		c.activeTokens = make(map[string]uint64)
	}
	c.active[key] = ActiveTransferTask{
		Key:          key,
		Title:        title,
		Src:          task.SrcPath,
		Dest:         task.MediaRelPath.String(),
		Mode:         string(task.Mode),
		State:        "running",
		StageLabel:   "准备整理",
		TotalBytes:   totalBytes,
		StartedAt:    time.Now().Format("2006-01-02 15:04:05"),
		MediaType:    mtype,
		Image:        image,
		Seasons:      seasonsStr,
		Episodes:     episodesStr,
		Category:     category,
		Quality:      quality,
		SrcStorage:   task.SrcStorage,
		DestStorage:  task.DestStorage,
		TMDBID:       tmdbID,
		SeasonNum:    task.Season,
		DownloadHash: strings.ToLower(strings.TrimSpace(task.DownloadHash)),
	}
	c.activeTokens[key] = token
	c.mu.Unlock()
	return token
}

// BeginBatchScope 标记多文件批量整理循环正在执行（防止本地跨盘拷贝衔接间隙过早拆分入库通知）；
// 返回的 done 回调幂等，务必在批量循环结束后调用。
func (c *TransferChain) BeginBatchScope() func() {
	if c == nil {
		return func() {}
	}
	c.mu.Lock()
	c.batchDepth++
	c.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			if c.batchDepth > 0 {
				c.batchDepth--
			}
			c.mu.Unlock()
		})
	}
}

// HasPendingTransferForGroup 判断当前是否仍有同作品同季或同种子的活跃整理任务尚未完成。
func (c *TransferChain) HasPendingTransferForGroup(tmdbID int, title string, season int, downloadHash string) bool {
	if c == nil {
		return false
	}
	normHash := strings.ToLower(strings.TrimSpace(downloadHash))
	normTitle := strings.ToLower(strings.TrimSpace(title))
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.batchDepth > 0 {
		return true
	}
	for _, at := range c.active {
		if normHash != "" && at.DownloadHash != "" && strings.EqualFold(at.DownloadHash, normHash) {
			return true
		}
		if tmdbID > 0 && at.TMDBID == tmdbID {
			if season <= 0 || at.SeasonNum == season {
				return true
			}
		}
		if tmdbID <= 0 && normTitle != "" && strings.EqualFold(strings.TrimSpace(at.Title), normTitle) {
			if season <= 0 || at.SeasonNum == season {
				return true
			}
		}
	}
	return false
}

func formatEpisodesRangeTag(eps []int) string {
	if len(eps) == 0 {
		return ""
	}
	minEp, maxEp := eps[0], eps[0]
	for _, e := range eps[1:] {
		if e < minEp {
			minEp = e
		}
		if e > maxEp {
			maxEp = e
		}
	}
	if minEp <= 0 {
		return ""
	}
	if minEp == maxEp {
		return fmt.Sprintf("E%02d", minEp)
	}
	return fmt.Sprintf("E%02d-E%02d", minEp, maxEp)
}

func (c *TransferChain) updateActive(key string, fn func(*ActiveTransferTask)) {
	c.mu.Lock()
	if cur, ok := c.active[key]; ok {
		fn(&cur)
		c.active[key] = cur
	}
	c.mu.Unlock()
}

func (c *TransferChain) updateActiveToken(key string, token uint64, fn func(*ActiveTransferTask)) {
	c.mu.Lock()
	if cur, ok := c.active[key]; ok && (token == 0 || c.activeTokens[key] == token) {
		fn(&cur)
		c.active[key] = cur
	}
	c.mu.Unlock()
}

func (c *TransferChain) trackEnd(key string) {
	c.mu.Lock()
	delete(c.active, key)
	delete(c.controls, key)
	delete(c.activeTokens, key)
	c.mu.Unlock()
}

func (c *TransferChain) trackEndToken(key string, token uint64) {
	c.mu.Lock()
	if token == 0 || c.activeTokens[key] == token {
		delete(c.active, key)
		delete(c.controls, key)
		delete(c.activeTokens, key)
	}
	c.mu.Unlock()
}

// SetProjector 并发安全地热更新路径投影根目录（供系统 Directories 配置变更时免重启生效）。
func (c *TransferChain) SetProjector(p domain.PathProjector) {
	c.mu.Lock()
	c.deps.Projector = p
	c.mu.Unlock()
}

// Projector 返回当前路径投影配置快照。
func (c *TransferChain) Projector() domain.PathProjector {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.deps.Projector
}

// SetEpisodeRemapHook 注入或热更新 episode.remap 插件季集修正执行器。
func (c *TransferChain) SetEpisodeRemapHook(h domain.EpisodeRemapHookInvoker) {
	c.mu.Lock()
	c.deps.EpisodeRemapHook = h
	c.mu.Unlock()
}

// EpisodeRemapHook 返回当前装配的 episode.remap 插件执行器（未配置时返回 nil）。
func (c *TransferChain) EpisodeRemapHook() domain.EpisodeRemapHookInvoker {
	if c == nil {
		return nil
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.deps.EpisodeRemapHook
}

// Execute 执行单条整理任务：
// 1. 强制校验 MediaRelPath、本地存储与整理模式，并获取 KeyedMutex(MediaRelPath) 排他锁；
// 2. 执行本地硬链 / 复制 / 软链接 / 移动整理；
// 3. 写存量 transferhistory（零改列），触发媒体服局部刷新并广播 EventTransferComplete / EventTransferFailed。
func (c *TransferChain) Execute(ctx context.Context, task TransferTask) (*TransferOutcome, error) {
	if !c.tryBeginTrackedTask() {
		return nil, ErrTransferChainClosed
	}
	defer c.bgWG.Done()

	startedAt := time.Now()
	srcBase := filepath.Base(strings.TrimSpace(task.SrcPath))
	if srcBase == "" || srcBase == "." {
		srcBase = task.MediaRelPath.Base()
	}

	// BUG-066：严格校验目标存储与源存储白名单，未知存储一律拒绝，严禁静默回退本地写入或污染历史
	if rawDest := strings.TrimSpace(task.DestStorage); rawDest != "" && !IsSupportedTransferStorage(rawDest) {
		return nil, fmt.Errorf("不支持的目标存储类型: %s", rawDest)
	}
	if rawSrc := strings.TrimSpace(task.SrcStorage); rawSrc != "" && !IsSupportedTransferStorage(rawSrc) {
		return nil, fmt.Errorf("不支持的源存储类型: %s", rawSrc)
	}
	// BUG-067：严格校验整理模式枚举，禁止未知模式静默降级为 copy
	if rawMode := strings.TrimSpace(string(task.Mode)); rawMode != "" {
		parsedMode, ok := ParseTransferMode(rawMode)
		if !ok {
			return nil, fmt.Errorf("不支持的整理模式: %s", rawMode)
		}
		task.Mode = parsedMode
	} else {
		task.Mode = TransferModeLocalCopy
	}

	rel, err := domain.NewMediaRelPath(task.MediaRelPath.String())
	if err != nil {
		if c.deps.Logger != nil {
			c.deps.Logger.ErrorContext(ctx, fmt.Sprintf("整理失败：目标相对路径非法 (%s): %v", srcBase, err),
				"src", task.SrcPath, "mode", string(task.Mode), "error", err.Error())
		}
		c.publishFailure(ctx, task, 0, err.Error())
		return nil, err
	}

	// 严格按 MediaRelPath 互斥防并发冲突
	unlock, err := c.deps.PathMutex.Acquire(ctx, rel)
	if err != nil {
		if c.deps.Logger != nil {
			c.deps.Logger.ErrorContext(ctx, fmt.Sprintf("整理失败：获取路径锁失败 (%s): %v", srcBase, err),
				"src", task.SrcPath, "rel_path", rel.String(), "error", err.Error())
		}
		c.publishFailure(ctx, task, 0, fmt.Sprintf("获取路径锁失败: %v", err))
		return nil, err
	}

	trackKey := rel.String()
	trackToken := c.trackStart(trackKey, task)
	defer func() {
		// 严格先清理追踪状态再释放 PathMutex，杜绝阻塞在 PathMutex 的同路径后继任务醒来后被本 defer 误删
		c.trackEndToken(trackKey, trackToken)
		unlock()
	}()

	outcome := &TransferOutcome{MediaRelPath: rel, DestStorage: "local"}
	proj := c.Projector()
	if destRoot := strings.TrimSpace(task.DestRoot); destRoot != "" {
		proj.LocalRoot = destRoot
	}

	mediaTitle := rel.Base()
	if task.Media != nil && strings.TrimSpace(task.Media.Title) != "" {
		mediaTitle = strings.TrimSpace(task.Media.Title)
	}
	if c.deps.Logger != nil {
		c.deps.Logger.InfoContext(ctx, fmt.Sprintf("开始整理：%s（%s → %s）", srcBase, formatTransferModeCN(task.Mode), rel.String()),
			"title", mediaTitle,
			"mode", string(task.Mode),
			"src", task.SrcPath,
			"src_storage", firstNonEmptyStr(task.SrcStorage, "local"),
			"dest_storage", firstNonEmptyStr(task.DestStorage, "local"),
			"rel_path", rel.String(),
		)
	}

	srcIsLocal := strings.EqualFold(firstNonEmptyStr(task.SrcStorage, "local"), "local")
	isBlurayDir := srcIsLocal && IsLocalBlurayDir(task.SrcPath)
	// 底线护栏：本地普通文件夹（非 BDMV 蓝光原盘）严禁按单文件执行整理/上传，防止目录被当成 .mkv 重命名或移动失败
	if srcIsLocal && !isBlurayDir && strings.TrimSpace(task.SrcPath) != "" {
		if st, serr := os.Stat(task.SrcPath); serr == nil && st.IsDir() {
			return c.failTask(ctx, task, outcome, fmt.Errorf("源本地路径是普通目录（非蓝光原盘），禁止按单文件整理: %s", task.SrcPath), startedAt)
		}
		// 底线护栏：严禁将蓝光 BDMV 原盘内部单文件（如 BDMV/STREAM/00006.m2ts）拆散按单文件整理入库
		if bdRoot, ok := ResolveBlurayRootDir(task.SrcPath); ok {
			return c.failTask(ctx, task, outcome, fmt.Errorf("源本地路径属于蓝光原盘（BDMV）内部文件，禁止拆散按单文件整理（请整盘整理根目录 %s）: %s", bdRoot, task.SrcPath), startedAt)
		}
	}

	switch task.Mode {
	default:
		// 本地硬链 / 复制 / 移动整理（先校验覆盖策略，再整理主视频或整盘 BDMV 目录）
		destPath := proj.LocalPath(rel)
		sameLocalDest := sameLocalPathString(task.SrcPath, destPath)
		if !sameLocalDest {
			if skip, skipReason := shouldSkipByOverwriteMode(task.SrcPath, destPath, task.OverwriteMode); skip {
				if c.deps.Logger != nil {
					c.deps.Logger.InfoContext(ctx, fmt.Sprintf("目标路径已存在，按覆盖策略跳过：%s（%s）", destPath, skipReason),
						"src", task.SrcPath, "dest", destPath, "overwrite_mode", task.OverwriteMode)
				}
				tid, herr := c.recordHistory(ctx, task, destPath, "local", true, "")
				if herr != nil {
					return c.failTask(ctx, task, outcome, herr, startedAt)
				}
				outcome.DestPath = destPath
				outcome.TransferID = tid
				outcome.Skipped = true
				outcome.Status = true
				break
			}
		}
		outcome.ActualMode = task.Mode
		var (
			compFailures   []string
			preservedComps []string
		)
		if c.deps.LocalExec != nil && !sameLocalDest {
			// BDMV 原盘整目录覆盖前精确锚定清理旧 BDMV / CERTIFICATE 子目录，
			// 防止新旧版本 m2ts/mpls 混杂，同时绝不误删单碟电影同目录下的其他 mkv/字幕/刮削文件。
			if isBlurayDir && !sameLocalPath(task.SrcPath, destPath) {
				if dstSt, serr := os.Stat(destPath); serr == nil && dstSt.IsDir() {
					baseProj := c.Projector()
					localRoots := collectEffectiveLocalCleanupRoots(baseProj.LocalRoot, proj.LocalRoot, task.DestStorage, task.DestRoot)
					if isSafeToCleanBlurayDestUnderRoots(destPath, localRoots) {
						if rerr := cleanBlurayStructureDirsUnderRoots(destPath, localRoots); rerr != nil {
							return c.failTask(ctx, task, outcome, fmt.Errorf("覆盖前清理旧 BDMV 目录失败: %w", rerr), startedAt)
						}
					}
				}
			}
			requestedMode := task.Mode
			initLocalState, initLocalLabel := localTransferStageMeta(requestedMode)
			c.updateActive(trackKey, func(at *ActiveTransferTask) {
				at.State = initLocalState
				at.StageLabel = initLocalLabel
			})
			localProgressCb := func(ev LocalTransferProgress) {
				c.updateActive(trackKey, func(at *ActiveTransferTask) {
					switch strings.ToLower(strings.TrimSpace(ev.Stage)) {
					case "moving":
						at.State = "moving"
						at.StageLabel = "正在跨盘移动"
					case "copying":
						at.State = "copying"
						at.StageLabel = "正在复制文件"
					}
					if ev.TotalBytes > 0 {
						at.TotalBytes = ev.TotalBytes
					}
					at.UploadedBytes = ev.TransferredBytes
					at.Progress = ev.Percent
					at.SpeedBPS = ev.SpeedBytesPerSec
					at.ETASeconds = ev.ETASeconds
				})
			}
			applyLocalOutcome := func(actualMode TransferMode, fallbackWarn string) {
				if actualMode != "" {
					if actualMode != requestedMode && c.deps.Logger != nil {
						warnMsg := strings.TrimSpace(fallbackWarn)
						if warnMsg == "" {
							warnMsg = fmt.Sprintf("本地整理模式已由 %s 自动降级为 %s", requestedMode, actualMode)
						}
						c.deps.Logger.WarnContext(ctx, fmt.Sprintf("本地整理模式降级（%s → %s）：%s", requestedMode, actualMode, warnMsg),
							"requested_mode", string(requestedMode),
							"actual_mode", string(actualMode),
							"src", task.SrcPath,
							"dest", destPath,
						)
					}
					task.Mode = actualMode
					outcome.ActualMode = actualMode
					c.updateActive(trackKey, func(at *ActiveTransferTask) {
						at.Mode = string(actualMode)
					})
				} else if strings.TrimSpace(fallbackWarn) != "" && c.deps.Logger != nil {
					c.deps.Logger.WarnContext(ctx, fallbackWarn, "src", task.SrcPath, "dest", destPath)
				}
			}
			if progExec, ok := c.deps.LocalExec.(LocalTransferProgressExecutor); ok {
				actualMode, fallbackWarn, err := progExec.TransferLocalWithProgress(ctx, task.SrcPath, destPath, task.Mode, localProgressCb)
				if err != nil {
					return c.failTask(ctx, task, outcome, err, startedAt)
				}
				applyLocalOutcome(actualMode, fallbackWarn)
			} else if awareExec, ok := c.deps.LocalExec.(LocalTransferModeAwareExecutor); ok {
				actualMode, fallbackWarn, err := awareExec.TransferLocalWithOutcome(ctx, task.SrcPath, destPath, task.Mode)
				if err != nil {
					return c.failTask(ctx, task, outcome, err, startedAt)
				}
				applyLocalOutcome(actualMode, fallbackWarn)
			} else {
				if err := c.deps.LocalExec.TransferLocal(ctx, task.SrcPath, destPath, task.Mode); err != nil {
					return c.failTask(ctx, task, outcome, err, startedAt)
				}
			}
			if isBlurayDir {
				// 整理落盘后强制补齐全部 15 个 Blu-ray 标准目录，防止蓝光播放器因缺失空目录无法起播
				if dstSt, serr := os.Stat(destPath); serr == nil && dstSt.IsDir() {
					if eerr := EnsureBlurayStandardDirs(destPath); eerr != nil {
						return c.failTask(ctx, task, outcome, fmt.Errorf("补齐 BDMV 标准目录失败: %w", eerr), startedAt)
					}
				}
			} else {
				// 同步搬运同目录或 Subs/Subtitles/Audio 子目录下的伴生字幕与音轨（BUG-214：与云端 BUG-137 对齐，收集失败并在主片完成后上抛部分失败）
				destDir := filepath.Dir(destPath)
				for _, comp := range task.CompanionFiles {
					if strings.TrimSpace(comp.SrcPath) == "" || strings.TrimSpace(comp.TargetName) == "" {
						continue
					}
					compBase := filepath.Base(comp.TargetName)
					compDest := filepath.Join(destDir, compBase)
					if cSkip, _ := shouldSkipByOverwriteMode(comp.SrcPath, compDest, task.OverwriteMode); cSkip {
						preservedComps = append(preservedComps, filepath.Clean(strings.TrimSpace(comp.SrcPath)))
						continue
					}
					if cerr := c.deps.LocalExec.TransferLocal(ctx, comp.SrcPath, compDest, task.Mode); cerr != nil {
						compFailures = append(compFailures, fmt.Sprintf("%s(整理失败: %v)", compBase, cerr))
						if c.deps.Logger != nil {
							c.deps.Logger.WarnContext(ctx, "整理伴生字幕/音轨文件失败",
								"src", comp.SrcPath, "dest", compDest, "error", cerr.Error())
						}
					}
				}
			}
		}
		outcome.DestPath = destPath
		outcome.CompanionErrors = compFailures
		compErrMsg := ""
		if len(compFailures) > 0 {
			compErrMsg = fmt.Sprintf("主视频已整理至 %s，但 %d 个伴生文件整理失败: %s", destPath, len(compFailures), strings.Join(compFailures, "; "))
		}
		tid, herr := c.recordHistory(ctx, task, destPath, "local", len(compFailures) == 0, compErrMsg)
		if herr != nil {
			return c.failTask(ctx, task, outcome, herr, startedAt)
		}
		outcome.TransferID = tid
		c.deleteReplacedHistoryIDs(ctx, task.ReplaceLogIDs, tid)
		c.cleanupReplacedOldTargets(ctx, task, proj, destPath)
		c.cleanupLatestModeOldVersions(ctx, task, proj, destPath, isBlurayDir)
		if len(compFailures) > 0 {
			outcome.Status = false
			outcome.Error = compErrMsg
			c.runTransferScrape(ctx, task, outcome)
			c.scheduleMediaServerRefresh(ctx, task, outcome.DestPath, tid)
			c.publishFailure(ctx, task, tid, compErrMsg)
			return outcome, errors.New(compErrMsg)
		}
		if task.Mode == TransferModeLocalMove && !sameLocalDest {
			cleanSrc := filepath.Clean(strings.TrimSpace(task.SrcPath))
			preserveGuard := buildPreservedPathsDirGuard(preservedComps)
			for _, comp := range task.CompanionFiles {
				cleanComp := filepath.Clean(strings.TrimSpace(comp.SrcPath))
				if cleanComp != "" && cleanComp != "." && !sameLocalPathString(filepath.Dir(cleanComp), filepath.Dir(cleanSrc)) {
					c.cleanupMovedEmptySourceParentsWithGuard(ctx, filepath.Dir(cleanComp), task.SourceRoot, proj, preserveGuard)
				}
			}
			c.cleanupMovedEmptySourceParentsWithGuard(ctx, filepath.Dir(cleanSrc), task.SourceRoot, proj, preserveGuard)
		}
		outcome.Status = true
	}

	c.runTransferScrape(ctx, task, outcome)

	// 触发媒体服精准局部刷新（Emby 30s 防抖 / Plex 最长前缀）
	c.scheduleMediaServerRefresh(ctx, task, outcome.DestPath, outcome.TransferID)

	if c.deps.Logger != nil {
		c.deps.Logger.InfoContext(ctx, fmt.Sprintf("整理入库完成：%s → %s", mediaTitle, outcome.DestPath),
			"title", mediaTitle,
			"mode", string(task.Mode),
			"src", task.SrcPath,
			"dest", outcome.DestPath,
			"transfer_id", outcome.TransferID,
			"span_ms", time.Since(startedAt).Milliseconds(),
		)
	}

	// 广播整理完成事件（供订阅链全通道自动回消缺集与释放占坑租约）
	if c.deps.Events != nil {
		payload := buildTransferCompletePayload(task, outcome, rel)
		c.deps.Events.Publish(ctx, domain.EventTransferComplete, payload)
	}
	return outcome, nil
}

func buildTransferCompletePayload(task TransferTask, outcome *TransferOutcome, rel domain.MediaRelPath) TransferCompleteEventPayload {
	var (
		destPath   string
		transferID int64
		skipped    bool
	)
	if outcome != nil {
		transferID = outcome.TransferID
		destPath = outcome.DestPath
		skipped = outcome.Skipped
	}
	fileSize := task.FileSize
	if fileSize <= 0 && strings.EqualFold(firstNonEmptyStr(task.DestStorage, "local"), "local") && strings.TrimSpace(destPath) != "" {
		fileSize = calcLocalPathSize(destPath)
	}
	if fileSize <= 0 && strings.EqualFold(firstNonEmptyStr(task.SrcStorage, "local"), "local") && strings.TrimSpace(task.SrcPath) != "" {
		fileSize = calcLocalPathSize(task.SrcPath)
	}
	var (
		resTerm      string
		webSource    string
		releaseGroup string
		resourceType string
		videoFormat  string
		videoCodec   string
		videoBit     string
		audioCodec   string
		torrentTitle string
		variant      domain.ContentVariant
	)
	if task.Parsed != nil {
		var parts []string
		for _, p := range []string{task.Parsed.ResourcePix, task.Parsed.ResourceType, task.Parsed.VideoEncode, task.Parsed.AudioEncode} {
			if t := strings.TrimSpace(p); t != "" {
				parts = append(parts, t)
			}
		}
		resTerm = strings.Join(parts, " ")
		webSource = strings.TrimSpace(task.Parsed.WebSource)
		releaseGroup = firstNonEmptyStr(strings.TrimSpace(task.Parsed.ResourceTeam), strings.TrimSpace(task.Parsed.ReleaseGroupSource))
		resourceType = strings.TrimSpace(task.Parsed.ResourceType)
		videoFormat = strings.TrimSpace(task.Parsed.ResourcePix)
		videoCodec = strings.TrimSpace(task.Parsed.VideoEncode)
		videoBit = strings.TrimSpace(task.Parsed.VideoBit)
		audioCodec = strings.TrimSpace(task.Parsed.AudioEncode)
		torrentTitle = strings.TrimSpace(task.Parsed.OriginalName)
		if task.Parsed.ContentVariant != "" && task.Parsed.ContentVariant != domain.VariantMain {
			variant = task.Parsed.ContentVariant
		}
	}
	payload := TransferCompleteEventPayload{
		TransferID:     transferID,
		SubscribeID:    task.SubscribeID,
		Season:         task.Season,
		Episodes:       append([]int(nil), task.Episodes...),
		VersionID:      task.VersionID,
		ContentVariant: variant,
		DownloadHash:   strings.ToLower(strings.TrimSpace(task.DownloadHash)),
		MediaRelPath:   rel,
		Skipped:        skipped,
		FileSize:       fileSize,
		TotalSize:      fileSize,
		ResourceTerm:   resTerm,
		WebSource:      webSource,
		ReleaseGroup:   releaseGroup,
		ResourceType:   resourceType,
		VideoFormat:    videoFormat,
		VideoCodec:     videoCodec,
		VideoBit:       videoBit,
		AudioCodec:     audioCodec,
		TorrentTitle:   torrentTitle,
	}
	if task.Media != nil {
		payload.TMDBID = task.Media.TMDBID
		payload.Title = task.Media.Title
		payload.OriginalTitle = strings.TrimSpace(task.Media.OriginalTitle)
		payload.Year = strings.TrimSpace(task.Media.Year)
		payload.VoteAverage = task.Media.VoteAverage
		payload.Category = strings.TrimSpace(task.Media.Category)
		payload.MediaType = task.Media.Type
		payload.Overview = strings.TrimSpace(task.Media.Overview)
		payload.IMDBID = strings.TrimSpace(task.Media.IMDBID)
		payload.DoubanID = strings.TrimSpace(task.Media.DoubanID)
		payload.BangumiID = task.Media.BangumiID
		payload.Image = firstNonEmptyStr(task.Media.BackdropPath, task.Media.PosterPath)
	}
	return payload
}

// EvalManualEpisodeOffset 评估手动整理传入的集数偏移公式（复用订阅偏移引擎）。
func EvalManualEpisodeOffset(expr string, ep int) (int, bool) {
	return evalEpisodeOffsetFormula(expr, ep)
}

// BuildTransferHistoryRecord 根据整理任务与结果构造兼容存量 transferhistory 21 表的记录对象。
func BuildTransferHistoryRecord(task TransferTask, destPath, destStorage string, ok bool, errMsg string) *TransferHistoryRecord {
	srcStorage := firstNonEmptyStr(task.SrcStorage, "local")
	epGroup := strings.TrimSpace(task.EpisodeGroup)
	if epGroup == "" && task.Parsed != nil {
		epGroup = strings.TrimSpace(task.Parsed.EpisodeGroup)
	}
	rec := &TransferHistoryRecord{
		Src:          task.SrcPath,
		SrcStorage:   srcStorage,
		Dest:         destPath,
		DestStorage:  destStorage,
		Mode:         string(task.Mode),
		EpisodeGroup: epGroup,
		DownloadHash: strings.ToLower(strings.TrimSpace(task.DownloadHash)),
		Status:       ok,
		ErrMsg:       errMsg,
		Date:         time.Now().Format("2006-01-02 15:04:05"),
	}
	isMovie := false
	if task.Media != nil {
		rec.Type = task.Media.Type
		rec.Category = strings.TrimSpace(task.Media.Category)
		rec.Title = task.Media.Title
		rec.Year = task.Media.Year
		rec.TMDBID = task.Media.TMDBID
		rec.IMDBID = task.Media.IMDBID
		rec.Image = strings.TrimSpace(task.Media.PosterPath)
		isMovie = task.Media.Type == domain.MediaTypeMovie
	}
	if !isMovie {
		if task.Season > 0 || task.HasSeason {
			rec.Seasons = fmt.Sprintf("S%02d", task.Season)
		}
		if len(task.Episodes) > 0 {
			parts := make([]string, 0, len(task.Episodes))
			for _, e := range task.Episodes {
				if e >= 0 {
					parts = append(parts, fmt.Sprintf("E%02d", e))
				}
			}
			rec.Episodes = strings.Join(parts, ",")
		}
	}
	// 记录源文件与目标文件元数据（含真实文件/BDMV 原盘目录大小，供媒体整理页高密度展示）
	var srcSize, destSize int64
	srcItemType := "file"
	destItemType := "file"
	if strings.EqualFold(srcStorage, "local") && strings.TrimSpace(task.SrcPath) != "" {
		if fi, statErr := os.Stat(task.SrcPath); statErr == nil {
			if fi.IsDir() {
				srcItemType = "dir"
				destItemType = "dir"
				srcSize = CalcBlurayDirSize(task.SrcPath)
			} else {
				srcSize = fi.Size()
			}
		}
	}
	if strings.EqualFold(destStorage, "local") && strings.TrimSpace(destPath) != "" {
		if fi, statErr := os.Stat(destPath); statErr == nil {
			if fi.IsDir() {
				destItemType = "dir"
				srcItemType = "dir"
				destSize = CalcBlurayDirSize(destPath)
			} else {
				destSize = fi.Size()
			}
		}
	}
	if srcSize == 0 && task.FileSize > 0 {
		srcSize = task.FileSize
	}
	if srcSize == 0 && destSize > 0 {
		srcSize = destSize
	}
	if destSize == 0 && srcSize > 0 {
		destSize = srcSize
	}
	if strings.TrimSpace(task.SrcPath) != "" {
		rec.SrcFileItem = map[string]any{
			"storage": srcStorage,
			"type":    srcItemType,
			"path":    task.SrcPath,
			"name":    filepath.Base(task.SrcPath),
			"size":    srcSize,
		}
	}
	if strings.TrimSpace(destPath) != "" {
		rec.DestFileItem = map[string]any{
			"storage": destStorage,
			"type":    destItemType,
			"path":    destPath,
			"name":    filepath.Base(destPath),
			"size":    destSize,
		}
	}
	return rec
}

func (c *TransferChain) recordHistory(ctx context.Context, task TransferTask, destPath, destStorage string, ok bool, errMsg string) (int64, error) {
	if c.deps.HistoryStore == nil {
		return 0, nil
	}
	rec := BuildTransferHistoryRecord(task, destPath, destStorage, ok, errMsg)
	return c.deps.HistoryStore.InsertTransferHistory(ctx, rec)
}

func (c *TransferChain) failTask(ctx context.Context, task TransferTask, outcome *TransferOutcome, err error, startedAt time.Time) (*TransferOutcome, error) {
	outcome.Status = false
	outcome.Error = err.Error()
	tid, _ := c.recordHistory(ctx, task, outcome.DestPath, firstNonEmptyStr(task.DestStorage, "local"), false, err.Error())
	outcome.TransferID = tid
	if c.deps.Logger != nil {
		srcBase := filepath.Base(strings.TrimSpace(task.SrcPath))
		if srcBase == "" || srcBase == "." {
			srcBase = outcome.MediaRelPath.Base()
		}
		c.deps.Logger.ErrorContext(ctx, fmt.Sprintf("整理失败：%s（%s）", srcBase, err.Error()),
			"mode", string(task.Mode),
			"src", task.SrcPath,
			"dest_storage", firstNonEmptyStr(task.DestStorage, "local"),
			"transfer_id", tid,
			"error", err.Error(),
			"span_ms", time.Since(startedAt).Milliseconds(),
		)
	}
	c.publishFailure(ctx, task, tid, err.Error())
	return outcome, err
}

// RecordBlockedFailure 记录前置护栏拦截的整理失败历史（status=0）并广播失败事件，不执行任何文件迁移。
func (c *TransferChain) RecordBlockedFailure(ctx context.Context, task TransferTask, reason string) int64 {
	if c == nil {
		return 0
	}
	msg := strings.TrimSpace(reason)
	if msg == "" {
		msg = "元数据识别失败或超时，已阻止未识别文件名入库"
	}
	destStorage := firstNonEmptyStr(task.DestStorage, "local")
	tid, _ := c.recordHistory(ctx, task, "", destStorage, false, msg)
	if c.deps.Logger != nil {
		srcBase := filepath.Base(strings.TrimSpace(task.SrcPath))
		c.deps.Logger.ErrorContext(ctx, fmt.Sprintf("整理已拦截：%s（%s）", srcBase, msg),
			"mode", string(task.Mode),
			"src", task.SrcPath,
			"dest_storage", destStorage,
			"transfer_id", tid,
			"error", msg,
		)
	}
	c.publishFailure(ctx, task, tid, msg)
	return tid
}

func formatTransferModeCN(mode TransferMode) string {
	switch mode {
	case TransferModeLocalLink:
		return "硬链接"
	case TransferModeLocalSoftlink:
		return "软链接"
	case TransferModeLocalMove:
		return "移动"
	case TransferModeLocalCopy:
		return "复制"
	default:
		return string(mode)
	}
}

func (c *TransferChain) deleteReplacedHistoryIDs(ctx context.Context, replaceLogIDs []int64, newTransferID int64) {
	if len(replaceLogIDs) == 0 || c.deps.HistoryStore == nil {
		return
	}
	del, ok := c.deps.HistoryStore.(TransferHistoryDeleter)
	if !ok {
		return
	}
	for _, oldID := range replaceLogIDs {
		if oldID > 0 && oldID != newTransferID {
			_ = del.DeleteTransferHistoryByID(ctx, oldID)
		}
	}
}

// sameLocalPathString 仅比较归一化后的绝对文件路径（不使用 os.SameFile），
// 防止本地硬链接因与源文件/新目标共享同一 inode 而被误判为同一路径导致旧硬链残留。
func sameLocalPathString(a, b string) bool {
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

// cleanupReplacedOldTargets 在重新整理或洗版新目标确认落盘成功后，按快照安全清理旧本地目标文件与同前缀伴生字幕；
// 失败、跳过或取消路径绝不调用本方法，保证先新后旧不丢片。
func (c *TransferChain) cleanupReplacedOldTargets(
	ctx context.Context,
	task TransferTask,
	proj domain.PathProjector,
	newDestPath string,
) {
	if len(task.ReplaceOldTargets) == 0 {
		return
	}
	mtype := domain.MediaTypeUnknown
	if task.Media != nil {
		mtype = task.Media.Type
	}
	reasonTag := "reorganize"
	actionPrefix := "重新整理"
	switch strings.ToLower(strings.TrimSpace(task.ReplaceReason)) {
	case "upgrade":
		reasonTag = "upgrade"
		actionPrefix = "洗版替旧"
	case "latest":
		reasonTag = "latest"
		actionPrefix = "最新覆盖"
	}

	// 汇总本次新目标已同步的伴生字幕路径，清理旧伴生字幕时绝对保护新版字幕
	var protectedSubPaths []string
	if strings.TrimSpace(newDestPath) != "" && len(task.CompanionFiles) > 0 {
		newDestDir := filepath.Dir(filepath.Clean(strings.TrimSpace(newDestPath)))
		for _, comp := range task.CompanionFiles {
			if strings.TrimSpace(comp.TargetName) != "" {
				protectedSubPaths = append(protectedSubPaths, filepath.Join(newDestDir, filepath.Base(comp.TargetName)))
			}
		}
	}

	seenLocal := make(map[string]bool, len(task.ReplaceOldTargets))
	var extraCategories []string
	if task.Media != nil && strings.TrimSpace(task.Media.Category) != "" {
		extraCategories = append(extraCategories, strings.TrimSpace(task.Media.Category))
	}
	baseProj := c.Projector()
	localBaseRoots := collectEffectiveLocalCleanupRoots(baseProj.LocalRoot, proj.LocalRoot, task.DestStorage, task.DestRoot)

	for _, old := range task.ReplaceOldTargets {
		if strings.TrimSpace(old.Dest) == "" {
			continue
		}
		if old.DestStorage != "" && !strings.EqualFold(old.DestStorage, "local") {
			continue
		}
		oldDest := filepath.Clean(strings.TrimSpace(old.Dest))
		if seenLocal[oldDest] {
			continue
		}
		if newDestPath != "" && sameLocalPathString(oldDest, newDestPath) {
			continue
		}
		if sameLocalPathString(oldDest, task.SrcPath) {
			continue
		}
		seenLocal[oldDest] = true
		wasDir := false
		if fi, stErr := os.Lstat(oldDest); stErr == nil && fi.IsDir() {
			wasDir = true
		}
		protectedLocalRoots := expandProtectedLibraryCleanupRoots(localBaseRoots, []string{oldDest, newDestPath}, extraCategories)
		if err := safeRemoveReplacedLocalTarget(oldDest, localBaseRoots, protectedLocalRoots); err != nil {
			if c.deps.Logger != nil {
				c.deps.Logger.WarnContext(ctx, fmt.Sprintf("%s清理旧本地目标失败", actionPrefix),
					"sub_id", task.SubscribeID,
					"reason", reasonTag,
					"old_dest", oldDest,
					"new_dest", newDestPath,
					"error", err.Error())
			}
		} else {
			if c.deps.Logger != nil {
				c.deps.Logger.InfoContext(ctx, fmt.Sprintf("%s已清理旧本地目标：%s", actionPrefix, oldDest),
					"sub_id", task.SubscribeID,
					"reason", reasonTag,
					"old_dest", oldDest,
					"new_dest", newDestPath)
			}
			if !wasDir {
				removedSubs, removedAssets := cleanupOldMediaSidecars(oldDest, newDestPath, task.SrcPath, protectedSubPaths)
				if removedSubs > 0 && c.deps.Logger != nil {
					c.deps.Logger.InfoContext(ctx, fmt.Sprintf("%s已清理 %d 个旧伴生字幕", actionPrefix, removedSubs),
						"sub_id", task.SubscribeID,
						"reason", reasonTag,
						"count", removedSubs,
						"old_dest", oldDest,
						"new_dest", newDestPath)
				}
				if removedAssets > 0 && c.deps.Logger != nil {
					c.deps.Logger.InfoContext(ctx, fmt.Sprintf("%s已清理 %d 个旧刮削伴生文件", actionPrefix, removedAssets),
						"sub_id", task.SubscribeID,
						"reason", reasonTag,
						"count", removedAssets,
						"old_dest", oldDest,
						"new_dest", newDestPath)
				}
			}
			if len(protectedLocalRoots) > 0 {
				CleanupOrphanLibraryParents(filepath.Dir(oldDest), protectedLocalRoots)
			}
			if c.deps.Refresher != nil {
				if dr, ok := c.deps.Refresher.(interface {
					ScheduleDeleteRefresh(context.Context, string, string, domain.MediaType) error
				}); ok {
					_ = dr.ScheduleDeleteRefresh(ctx, task.ServerName, oldDest, mtype)
				} else {
					_ = c.deps.Refresher.ScheduleRefresh(ctx, task.ServerName, oldDest, mtype)
				}
			}
		}
	}
}

// cleanupOldMediaSidecars 扫描旧本地视频所在目录，
// 复用统一伴生原语安全清理同 stem 旧伴生字幕/音轨（含 .mka）及刮削/探测伴生（.nfo、-thumb.*、-mediainfo.json 等），
// 绝不触碰新版伴生文件、目录内其他更长主文件或下载保种源文件。
func cleanupOldMediaSidecars(oldTargetPath, newTargetPath, srcPath string, protectedPaths []string) (removedSubs int, removedAssets int) {
	candidates := findSiblingMediaSidecarsWithExtra(oldTargetPath, true, true, newTargetPath)
	if len(candidates) == 0 {
		return 0, 0
	}
	for _, candPath := range candidates {
		if sameLocalPathString(candPath, srcPath) || sameLocalPathString(candPath, newTargetPath) {
			continue
		}
		isProtected := false
		for _, pp := range protectedPaths {
			if sameLocalPathString(candPath, pp) {
				isProtected = true
				break
			}
		}
		if isProtected {
			continue
		}
		if err := os.Remove(candPath); err == nil {
			if IsSupportedLocalCompanionExt(filepath.Ext(candPath)) {
				removedSubs++
			} else {
				removedAssets++
			}
		}
	}
	return removedSubs, removedAssets
}

var (
	reLatestStrictSingleTV  = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])S(\d{1,2})E(\d{1,4})(?:$|[^A-Za-z0-9])`)
	reLatestMultiTVRange    = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])S\d{1,2}E\d{1,4}\s*(?:[-~]E?\d{1,4}|E\d{1,4})(?:$|[^A-Za-z0-9])`)
	reLatestPartToken       = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(CD|Part|Disc|Disk)[\s._-]*(\d{1,2})(?:$|[^A-Za-z0-9])`)
	reLatestYearParen       = regexp.MustCompile(`\((\d{4})\)`)
	reLatestDirMovieAnchor  = regexp.MustCompile(`(?i)(?:\((?:19|20)\d{2}\)|[\{\[]tmdb[-=]?\d+[\}\]])`)
	reLatestMovieTechCutoff = regexp.MustCompile(`(?i)(?:^|[\s._\-\(\[])(2160p|1080p|1080i|720p|480p|4k|uhd|web[\s._-]?dl|webrip|bluray|blu[\s._-]?ray|bdrip|remux|hdtv|dvdrip|x264|x265|h\.?264|h\.?265|hevc|avc|hdr\d*|dv|dovi|dolby|atmos|dts|truehd|flac|aac)(?:$|[\s._\-\)\]])`)
)

// cleanupLatestModeOldVersions 实现 overwrite_mode="latest" 的落盘后旧版本扫描清理：
// 在新文件已安全落盘后，按「同季同集/同电影 + 同分卷 + 同内容变体」严格隔离规则扫描目标目录，
// 复用 cleanupReplacedOldTargets 与 cleanupOldMediaSidecars 安全删除旧版视频及严格同主干伴生（字幕/.nfo/-thumb.*）。
func (c *TransferChain) cleanupLatestModeOldVersions(
	ctx context.Context,
	task TransferTask,
	proj domain.PathProjector,
	newDestPath string,
	isBlurayDir bool,
) {
	if isBlurayDir || task.SkipLatestSiblingCleanup || !strings.EqualFold(strings.TrimSpace(task.OverwriteMode), "latest") {
		return
	}

	targetLocalFile := strings.TrimSpace(newDestPath)
	protectedRoots := []string{proj.LocalRoot, task.DestRoot}
	if targetLocalFile == "" || !filepath.IsAbs(targetLocalFile) {
		return
	}
	cleanTarget := filepath.Clean(targetLocalFile)
	targetDir := filepath.Dir(cleanTarget)
	if targetDir == "" || targetDir == "/" || targetDir == "." {
		return
	}
	for _, r := range protectedRoots {
		cr := filepath.Clean(strings.TrimSpace(r))
		if cr != "" && cr != "." && sameLocalPathString(targetDir, cr) {
			return
		}
	}

	targetBase := filepath.Base(cleanTarget)
	mtype := domain.MediaTypeUnknown
	if task.Media != nil && task.Media.Type != "" && task.Media.Type != domain.MediaTypeUnknown {
		mtype = task.Media.Type
	} else if task.Parsed != nil && task.Parsed.Type != "" && task.Parsed.Type != domain.MediaTypeUnknown {
		mtype = task.Parsed.Type
	}

	targetSeason, targetEp, hasTargetTV := resolveLatestTargetTVIdentity(task, targetBase)
	if mtype == domain.MediaTypeUnknown && hasTargetTV {
		mtype = domain.MediaTypeTV
	}
	if mtype != domain.MediaTypeTV && mtype != domain.MediaTypeMovie {
		return
	}
	if mtype == domain.MediaTypeTV && !hasTargetTV {
		return
	}

	variantMatcher := metainfo.GetContentVariantMatcher(nil)
	targetVariant := ""
	if task.Parsed != nil {
		targetVariant = normalizeLatestVariant(task.Parsed.ContentVariant)
	}
	if targetVariant == "" {
		targetVariant = normalizeLatestVariant(variantMatcher.Match(targetBase))
	}

	targetPart := ""
	if task.Parsed != nil && strings.TrimSpace(task.Parsed.Part) != "" {
		targetPart = normalizeLatestPartToken(task.Parsed.Part)
	}
	if targetPart == "" {
		targetPart = extractLatestPartToken(targetBase)
	}

	var (
		targetMovieCore  string
		targetMovieYear  string
		dirIsMovieScoped bool
	)
	if mtype == domain.MediaTypeMovie {
		targetMovieCore = extractMovieCanonicalStem(targetBase)
		targetMovieYear = extractLatestYearToken(targetBase)
		dirIsMovieScoped = reLatestDirMovieAnchor.MatchString(filepath.Base(targetDir))
		if targetMovieCore == "" && !dirIsMovieScoped {
			return
		}
	}

	entries, err := os.ReadDir(targetDir)
	if err != nil || len(entries) == 0 {
		return
	}

	var snapshots []ReplacedTargetSnapshot
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		ext := strings.ToLower(filepath.Ext(name))
		if !isAnyVideoExt(ext) {
			continue
		}

		candPath := filepath.Join(targetDir, name)
		if sameLocalPathString(candPath, cleanTarget) || sameLocalPathString(candPath, task.SrcPath) {
			continue
		}

		candVariant := normalizeLatestVariant(variantMatcher.Match(name))
		if !strings.EqualFold(candVariant, targetVariant) {
			continue
		}

		candPart := extractLatestPartToken(name)
		if !strings.EqualFold(candPart, targetPart) {
			continue
		}

		if mtype == domain.MediaTypeTV {
			cSeason, cEp, okTV := parseStrictSingleTVFromName(name)
			if !okTV || cSeason != targetSeason || cEp != targetEp {
				continue
			}
		} else {
			if _, _, looksTV := parseStrictSingleTVFromName(name); looksTV || reLatestMultiTVRange.MatchString(name) {
				continue
			}
			candCore := extractMovieCanonicalStem(name)
			candYear := extractLatestYearToken(name)
			if targetMovieYear != "" && candYear != "" && targetMovieYear != candYear {
				continue
			}
			sameCore := targetMovieCore != "" && candCore != "" && targetMovieCore == candCore
			if !sameCore && !dirIsMovieScoped {
				continue
			}
		}

		snapshots = append(snapshots, ReplacedTargetSnapshot{
			Dest:        candPath,
			DestStorage: "local",
		})
	}

	if len(snapshots) == 0 {
		return
	}
	latestTask := task
	latestTask.ReplaceOldTargets = snapshots
	latestTask.ReplaceReason = "latest"
	c.cleanupReplacedOldTargets(ctx, latestTask, proj, newDestPath)
}

func resolveLatestTargetTVIdentity(task TransferTask, targetBase string) (season int, ep int, ok bool) {
	if len(task.Episodes) > 1 {
		return 0, 0, false
	}
	if len(task.Episodes) == 1 && task.Episodes[0] > 0 {
		if task.HasSeason || task.Season > 0 {
			return task.Season, task.Episodes[0], true
		}
		if task.Parsed != nil && task.Parsed.BeginSeason != nil {
			return *task.Parsed.BeginSeason, task.Episodes[0], true
		}
	}
	if task.Parsed != nil && task.Parsed.BeginSeason != nil && task.Parsed.BeginEpisode != nil && *task.Parsed.BeginEpisode > 0 {
		if task.Parsed.EndEpisode != nil && *task.Parsed.EndEpisode != *task.Parsed.BeginEpisode {
			return 0, 0, false
		}
		if len(task.Parsed.EpisodeList) > 1 {
			return 0, 0, false
		}
		return *task.Parsed.BeginSeason, *task.Parsed.BeginEpisode, true
	}
	return parseStrictSingleTVFromName(targetBase)
}

func parseStrictSingleTVFromName(name string) (season int, ep int, ok bool) {
	if reLatestMultiTVRange.MatchString(name) {
		return 0, 0, false
	}
	matches := reLatestStrictSingleTV.FindAllStringSubmatch(name, -1)
	if len(matches) != 1 || len(matches[0]) < 3 {
		return 0, 0, false
	}
	s, err1 := strconv.Atoi(matches[0][1])
	e, err2 := strconv.Atoi(matches[0][2])
	if err1 != nil || err2 != nil || s < 0 || e <= 0 {
		return 0, 0, false
	}
	return s, e, true
}

func normalizeLatestVariant(v domain.ContentVariant) string {
	s := strings.TrimSpace(string(v))
	if s == "" || strings.EqualFold(s, string(domain.VariantMain)) || strings.EqualFold(s, "Main") {
		return ""
	}
	return s
}

func normalizeLatestPartToken(raw string) string {
	if m := reLatestPartToken.FindStringSubmatch(raw); len(m) >= 3 {
		num, err := strconv.Atoi(m[2])
		if err == nil && num > 0 {
			return strings.ToLower(m[1]) + strconv.Itoa(num)
		}
	}
	return strings.ToLower(strings.TrimSpace(raw))
}

func extractLatestPartToken(name string) string {
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	if m := reLatestPartToken.FindStringSubmatch(stem); len(m) >= 3 {
		num, err := strconv.Atoi(m[2])
		if err == nil && num > 0 {
			return strings.ToLower(m[1]) + strconv.Itoa(num)
		}
	}
	return ""
}

func extractLatestYearToken(name string) string {
	if m := reLatestYearParen.FindStringSubmatch(name); len(m) >= 2 {
		return m[1]
	}
	return ""
}

func extractMovieCanonicalStem(name string) string {
	stem := strings.TrimSpace(strings.TrimSuffix(name, filepath.Ext(name)))
	if stem == "" {
		return ""
	}
	if idx := strings.Index(stem, " - "); idx > 0 {
		stem = strings.TrimSpace(stem[:idx])
	}
	if loc := reLatestMovieTechCutoff.FindStringIndex(stem); loc != nil && loc[0] > 0 {
		stem = strings.TrimSpace(stem[:loc[0]])
	}
	replacer := strings.NewReplacer(".", " ", "_", " ", "-", " ")
	fields := strings.Fields(strings.ToLower(replacer.Replace(stem)))
	return strings.Join(fields, " ")
}

func isSafeDeletableLocalSource(cleanPath string, proj domain.PathProjector) bool {
	if cleanPath == "" || !filepath.IsAbs(cleanPath) || cleanPath == "/" || cleanPath == "." {
		return false
	}
	parts := strings.Split(strings.Trim(filepath.ToSlash(cleanPath), "/"), "/")
	if len(parts) < 2 {
		return false
	}
	if strings.TrimSpace(proj.LocalRoot) != "" && sameLocalPathString(cleanPath, proj.LocalRoot) {
		return false
	}
	return true
}

// CleanupMovedEmptySourceParents 在移动整理或关联删种成功后，在严格 sourceRoot 边界内向上安全回收已变空的原下载子目录。
func CleanupMovedEmptySourceParents(dir, sourceRoot string, proj domain.PathProjector) {
	cleanupMovedEmptySourceParents(dir, sourceRoot, proj)
}

func localTransferStageMeta(mode TransferMode) (state string, label string) {
	switch mode {
	case TransferModeLocalMove:
		return "moving", "正在移动文件"
	case TransferModeLocalCopy:
		return "copying", "正在复制文件"
	case TransferModeLocalSoftlink:
		return "running", "正在创建软链接"
	case TransferModeLocalLink:
		return "running", "正在创建硬链接"
	default:
		return "running", "正在整理文件"
	}
}

func (c *TransferChain) runTransferScrape(ctx context.Context, task TransferTask, outcome *TransferOutcome) {
	if !task.Scraping || c.deps.Scraper == nil || !outcome.MainMediaLanded() {
		return
	}
	if key := strings.TrimSpace(outcome.MediaRelPath.String()); key != "" {
		c.updateActive(key, func(at *ActiveTransferTask) {
			at.State = "completing"
			at.StageLabel = "正在刮削元数据"
			at.Progress = 100
			at.SpeedBPS = 0
			at.ETASeconds = 0
		})
	}
	if err := c.deps.Scraper.ScrapeAfterTransfer(ctx, task, outcome); err != nil && c.deps.Logger != nil {
		c.deps.Logger.WarnContext(ctx, fmt.Sprintf("整理后自动刮削落盘异常：%v", err),
			"dest", outcome.DestPath,
			"transfer_id", outcome.TransferID,
			"error", err.Error(),
		)
	}
}

func (c *TransferChain) scheduleMediaServerRefresh(ctx context.Context, task TransferTask, refreshTarget string, transferID int64) {
	if c.deps.Refresher == nil || strings.TrimSpace(refreshTarget) == "" {
		return
	}
	mtype := domain.MediaTypeUnknown
	if task.Media != nil {
		mtype = task.Media.Type
	}
	if err := c.deps.Refresher.ScheduleRefresh(ctx, task.ServerName, refreshTarget, mtype); err == nil && c.deps.Logger != nil {
		c.deps.Logger.InfoContext(ctx, fmt.Sprintf("已提交媒体库局部刷新：%s", refreshTarget),
			"target", refreshTarget, "transfer_id", transferID)
	}
}

func buildPreservedPathsDirGuard(preservedFiles []string) func(dir string) bool {
	if len(preservedFiles) == 0 {
		return nil
	}
	normFiles := make([]string, 0, len(preservedFiles))
	seen := make(map[string]struct{}, len(preservedFiles))
	for _, raw := range preservedFiles {
		clean := filepath.Clean(strings.TrimSpace(raw))
		if clean == "" || clean == "." || !filepath.IsAbs(clean) {
			continue
		}
		if _, err := os.Lstat(clean); err != nil {
			continue
		}
		key := strings.TrimRight(strings.ToLower(filepath.ToSlash(clean)), "/")
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		normFiles = append(normFiles, key)
	}
	if len(normFiles) == 0 {
		return nil
	}
	return func(dir string) bool {
		normDir := strings.TrimRight(strings.ToLower(filepath.ToSlash(filepath.Clean(dir))), "/")
		if normDir == "" || normDir == "." {
			return false
		}
		prefix := normDir + "/"
		for _, f := range normFiles {
			if f == normDir || strings.HasPrefix(f, prefix) {
				return true
			}
		}
		return false
	}
}

func cleanupMovedEmptySourceParents(dir, sourceRoot string, proj domain.PathProjector) {
	cleanupMovedEmptySourceParentsWithGuard(dir, sourceRoot, proj, nil)
}

func cleanupMovedEmptySourceParentsWithGuard(dir, sourceRoot string, proj domain.PathProjector, extraGuard func(dir string) bool) {
	stopRoot := filepath.Clean(strings.TrimSpace(sourceRoot))
	if stopRoot == "" || !filepath.IsAbs(stopRoot) || stopRoot == "/" || stopRoot == "." {
		// 未明确指定来源下载根目录时，绝不向上清理父目录，防止误删用户下载挂载根目录
		return
	}
	guardProtectedRoots := func(cur string) bool {
		if !isSafeDeletableLocalSource(cur, proj) {
			return true
		}
		if extraGuard != nil && extraGuard(cur) {
			return true
		}
		return false
	}
	CleanupHarmlessSourceDirParents(dir, []string{stopRoot}, guardProtectedRoots)
}

func (c *TransferChain) cleanupMovedEmptySourceParentsWithGuard(
	ctx context.Context,
	dir, sourceRoot string,
	proj domain.PathProjector,
	extraGuard func(dir string) bool,
) {
	var dlGuard func(string) bool
	if c != nil && c.deps.SourceDirGuard != nil {
		dlGuard = c.deps.SourceDirGuard(ctx)
	}
	combined := func(cur string) bool {
		if extraGuard != nil && extraGuard(cur) {
			return true
		}
		if dlGuard != nil && dlGuard(cur) {
			return true
		}
		return false
	}
	cleanupMovedEmptySourceParentsWithGuard(dir, sourceRoot, proj, combined)
}

func isParentContainedInAnyRoot(dir string, allowedRoots []string) bool {
	if len(allowedRoots) == 0 {
		return false
	}
	cleanDir := filepath.Clean(strings.TrimSpace(dir))
	if !filepath.IsAbs(cleanDir) || cleanDir == "/" || cleanDir == "." || domain.HasDotDotSegment(cleanDir) {
		return false
	}
	if matchesAnyCleanupRoot(cleanDir, allowedRoots) {
		return true
	}
	_, ok := isStrictlyUnderAnyCleanupRoot(cleanDir, allowedRoots)
	return ok
}

func safeRemoveReplacedLocalTarget(oldDest string, allowedRoots []string, protectedParents []string) error {
	trimmed := strings.TrimSpace(oldDest)
	if trimmed == "" || domain.HasDotDotSegment(trimmed) {
		return fmt.Errorf("拒绝清理非法路径: %s", oldDest)
	}
	clean := filepath.Clean(trimmed)
	if !filepath.IsAbs(clean) || clean == "/" || clean == "." {
		return fmt.Errorf("拒绝清理非法路径: %s", oldDest)
	}
	parts := strings.Split(strings.Trim(filepath.ToSlash(clean), "/"), "/")
	if len(parts) < 2 {
		return fmt.Errorf("拒绝清理顶层目录: %s", clean)
	}
	roots := sanitizeAllowedCleanupRoots(allowedRoots)
	if len(roots) > 0 && matchesAnyCleanupRoot(clean, roots) {
		return fmt.Errorf("拒绝清理媒体库根目录本身: %s", clean)
	}
	fi, err := os.Lstat(clean)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	stopRoots := sanitizeAllowedCleanupRoots(append(append([]string(nil), roots...), protectedParents...))
	if fi.Mode()&os.ModeSymlink != 0 {
		// 软链接整理产物允许移除链接本身（绝不跟随删源文件），但要求其父目录严格受控于合法媒体库根内
		if len(roots) > 0 && !isParentContainedInAnyRoot(filepath.Dir(clean), roots) {
			return fmt.Errorf("拒绝清理受控媒体库根目录之外的旧目标: %s", clean)
		}
		if err := os.Remove(clean); err != nil && !os.IsNotExist(err) {
			return err
		}
		cleanupEmptyLocalParentsWithRoots(filepath.Dir(clean), stopRoots)
		return nil
	}
	if fi.IsDir() {
		if !IsLocalBlurayDir(clean) || !isSafeToCleanBlurayDestUnderRoots(clean, roots) {
			return fmt.Errorf("拒绝递归删除非受控旧目录: %s", clean)
		}
		if err := cleanBlurayStructureDirsUnderRoots(clean, roots); err != nil {
			return err
		}
		// 仅当旧原盘目录内无共存的其他非原盘文件（如单碟电影根目录内的 mkv/字幕/海报）时才回收该目录本身
		if isLocalDirEmpty(clean) {
			if err := os.RemoveAll(clean); err != nil {
				return err
			}
			cleanupEmptyLocalParentsWithRoots(filepath.Dir(clean), stopRoots)
		}
		return nil
	}
	if len(roots) > 0 {
		if _, ok := isStrictlyUnderAnyCleanupRoot(clean, roots); !ok {
			return fmt.Errorf("拒绝清理受控媒体库根目录之外的旧目标: %s", clean)
		}
	}
	if err := os.Remove(clean); err != nil && !os.IsNotExist(err) {
		return err
	}
	cleanupEmptyLocalParentsWithRoots(filepath.Dir(clean), stopRoots)
	return nil
}

// cleanupEmptyLocalParentsWithRoots 仅在受控根目录与受保护类型/分类边界目录的真子目录内向上回收空目录，
// 绝不越界删除自定义 DestRoot、媒体库根或共享分类边界目录。
func cleanupEmptyLocalParentsWithRoots(dir string, stopRoots []string) {
	cleanRoots := sanitizeAllowedCleanupRoots(stopRoots)
	if len(cleanRoots) == 0 {
		return
	}
	cur := filepath.Clean(strings.TrimSpace(dir))
	for i := 0; i < 6; i++ {
		validCur, ok := isStrictlyUnderAnyCleanupRoot(cur, cleanRoots)
		if !ok {
			return
		}
		fi, lerr := os.Lstat(validCur)
		if lerr != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			return
		}
		entries, err := os.ReadDir(validCur)
		if err != nil || len(entries) > 0 {
			return
		}
		if err := os.Remove(validCur); err != nil {
			return
		}
		parent := filepath.Dir(validCur)
		if parent == validCur {
			return
		}
		cur = parent
	}
}

func cleanupEmptyLocalParents(dir, stopRoot string) {
	cleanupEmptyLocalParentsWithRoots(dir, sanitizeAllowedCleanupRoots([]string{stopRoot}))
}

func isLocalSubtitleExt(ext string) bool {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".ass", ".srt", ".ssa", ".sup", ".vtt", ".sub", ".idx":
		return true
	default:
		return false
	}
}

func (c *TransferChain) publishFailure(ctx context.Context, task TransferTask, transferID int64, reason string) {
	if c.deps.Events == nil {
		return
	}
	var variant domain.ContentVariant
	if task.Parsed != nil && task.Parsed.ContentVariant != "" && task.Parsed.ContentVariant != domain.VariantMain {
		variant = task.Parsed.ContentVariant
	}
	payload := TransferFailedEventPayload{
		TransferID:     transferID,
		SubscribeID:    task.SubscribeID,
		Season:         task.Season,
		Episodes:       append([]int(nil), task.Episodes...),
		VersionID:      task.VersionID,
		ContentVariant: variant,
		DownloadHash:   strings.ToLower(strings.TrimSpace(task.DownloadHash)),
		SrcPath:        task.SrcPath,
		Reason:         reason,
	}
	if task.Media != nil {
		payload.TMDBID = task.Media.TMDBID
		payload.Title = task.Media.Title
		payload.MediaType = task.Media.Type
	}
	c.deps.Events.Publish(ctx, domain.EventTransferFailed, payload)
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// shouldSkipByOverwriteMode 根据 Directories.overwrite_mode (never|size|latest|always) 判断目标已存在时是否跳过覆写。
// 同时支持普通单文件与 BDMV 原盘目录的目录级覆盖校验。
func shouldSkipByOverwriteMode(srcPath, destPath, overwriteMode string) (bool, string) {
	mode := strings.ToLower(strings.TrimSpace(overwriteMode))
	if mode == "" || mode == "always" || mode == "latest" {
		return false, ""
	}
	dstInfo, err := os.Stat(strings.TrimSpace(destPath))
	if err != nil {
		return false, ""
	}
	if dstInfo.IsDir() {
		if IsLocalBlurayDir(srcPath) {
			if !hasLocalBlurayStructure(destPath) {
				return false, ""
			}
			switch mode {
			case "never", "ignore", "skip":
				return true, "overwrite_mode=never(目标原盘目录已存在)"
			case "size":
				srcSize := calcBlurayStructureSize(srcPath)
				dstSize := calcBlurayStructureSize(destPath)
				if srcSize > dstSize {
					return false, ""
				}
				return true, fmt.Sprintf("overwrite_mode=size(src=%d <= dst=%d)", srcSize, dstSize)
			default:
				return false, ""
			}
		}
		if isLocalDirEmpty(destPath) {
			return false, ""
		}
		switch mode {
		case "never", "ignore", "skip":
			return true, "overwrite_mode=never(目标原盘目录已存在)"
		case "size":
			srcSize := CalcBlurayDirSize(srcPath)
			dstSize := CalcBlurayDirSize(destPath)
			if srcSize > dstSize {
				return false, ""
			}
			return true, fmt.Sprintf("overwrite_mode=size(src=%d <= dst=%d)", srcSize, dstSize)
		default:
			return false, ""
		}
	}
	switch mode {
	case "never", "ignore", "skip":
		return true, "overwrite_mode=never"
	case "size":
		srcInfo, serr := os.Stat(strings.TrimSpace(srcPath))
		if serr != nil {
			return true, "overwrite_mode=size(源文件状态不可读)"
		}
		if srcInfo.Size() > dstInfo.Size() {
			return false, ""
		}
		return true, fmt.Sprintf("overwrite_mode=size(src=%d <= dst=%d)", srcInfo.Size(), dstInfo.Size())
	default:
		return false, ""
	}
}

func isLocalDirEmpty(dirPath string) bool {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return true
	}
	for _, ent := range entries {
		if !IsBlurayJunkFileName(ent.Name()) {
			return false
		}
	}
	return true
}

func sameLocalPath(a, b string) bool {
	absA, err1 := filepath.Abs(strings.TrimSpace(a))
	absB, err2 := filepath.Abs(strings.TrimSpace(b))
	if err1 == nil && err2 == nil && absA == absB {
		return true
	}
	if stA, e1 := os.Stat(a); e1 == nil {
		if stB, e2 := os.Stat(b); e2 == nil && os.SameFile(stA, stB) {
			return true
		}
	}
	return false
}

func isSafeToCleanBlurayDestUnderRoots(destPath string, allowedRoots []string) bool {
	trimmed := strings.TrimSpace(destPath)
	if trimmed == "" || domain.HasDotDotSegment(trimmed) {
		return false
	}
	absDest, err := filepath.Abs(trimmed)
	if err != nil || absDest == "/" || absDest == "." {
		return false
	}
	parts := strings.Split(strings.Trim(filepath.ToSlash(absDest), "/"), "/")
	if len(parts) < 2 {
		return false
	}
	cleanRoots := sanitizeAllowedCleanupRoots(allowedRoots)
	if len(cleanRoots) > 0 {
		_, ok := isStrictlyUnderAnyCleanupRoot(absDest, cleanRoots)
		return ok
	}
	return !domain.IsBlockedSensitivePath(absDest, domain.PathGuardOptions{})
}

func isSafeToCleanBlurayDest(destPath, localRoot string) bool {
	return isSafeToCleanBlurayDestUnderRoots(destPath, sanitizeAllowedCleanupRoots([]string{localRoot}))
}

// cleanBlurayStructureDirsUnderRoots 精确锚定清理目标目录下的 BDMV 与 CERTIFICATE 子目录（大小写不敏感），
// 绝不对目标根目录本身调用 os.RemoveAll，防止单碟电影 BDMV 覆盖时误删同目录下的其他 mkv/字幕/刮削文件。
func cleanBlurayStructureDirsUnderRoots(destPath string, allowedRoots []string) error {
	if !isSafeToCleanBlurayDestUnderRoots(destPath, allowedRoots) {
		return fmt.Errorf("拒绝清理受控根目录之外的 BDMV 目标目录: %s", destPath)
	}
	entries, err := os.ReadDir(destPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, ent := range entries {
		name := ent.Name()
		if !strings.EqualFold(name, "BDMV") && !strings.EqualFold(name, "CERTIFICATE") {
			continue
		}
		subPath := filepath.Join(destPath, name)
		fi, lerr := os.Lstat(subPath)
		if lerr != nil {
			if os.IsNotExist(lerr) {
				continue
			}
			return lerr
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			if rerr := os.Remove(subPath); rerr != nil && !os.IsNotExist(rerr) {
				return rerr
			}
			continue
		}
		if !fi.IsDir() {
			continue
		}
		if !isSafeToCleanBlurayDestUnderRoots(subPath, allowedRoots) {
			return fmt.Errorf("拒绝清理受控根目录之外的蓝光结构目录: %s", subPath)
		}
		if rerr := os.RemoveAll(subPath); rerr != nil {
			return rerr
		}
	}
	return nil
}

// hasLocalBlurayStructure 判断目标目录是否已包含真实的蓝光结构目录（BDMV 或非空 CERTIFICATE）。
func hasLocalBlurayStructure(destPath string) bool {
	if IsLocalBlurayDir(destPath) {
		return true
	}
	if bdmvDir := findChildDirCaseInsensitive(destPath, "BDMV"); bdmvDir != "" && !isLocalDirEmpty(bdmvDir) {
		return true
	}
	if certDir := findChildDirCaseInsensitive(destPath, "CERTIFICATE"); certDir != "" && !isLocalDirEmpty(certDir) {
		return true
	}
	return false
}

// calcBlurayStructureSize 仅统计蓝光结构目录（优先 BDMV/STREAM，否则 BDMV + CERTIFICATE）的总体积，
// 绝不将单碟电影同目录下共存的其他 mkv/字幕文件计入原盘体积。
func calcBlurayStructureSize(blurayRoot string) int64 {
	root := strings.TrimSpace(blurayRoot)
	if root == "" {
		return 0
	}
	sumDir := func(dir string) int64 {
		var total int64
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || IsBlurayJunkFileName(d.Name()) {
				return nil
			}
			if info, ierr := os.Stat(p); ierr == nil && !info.IsDir() {
				total += info.Size()
			}
			return nil
		})
		return total
	}
	bdmvDir := findChildDirCaseInsensitive(root, "BDMV")
	if bdmvDir != "" {
		if streamDir := findChildDirCaseInsensitive(bdmvDir, "STREAM"); streamDir != "" {
			if streamSize := sumDir(streamDir); streamSize > 0 {
				return streamSize
			}
		}
	}
	var total int64
	if bdmvDir != "" {
		total += sumDir(bdmvDir)
	}
	if certDir := findChildDirCaseInsensitive(root, "CERTIFICATE"); certDir != "" {
		total += sumDir(certDir)
	}
	return total
}

func calcLocalPathSize(p string) int64 {
	fi, err := os.Stat(strings.TrimSpace(p))
	if err != nil {
		return 0
	}
	if !fi.IsDir() {
		return fi.Size()
	}
	return CalcBlurayDirSize(p)
}

// ==================== 共享本地视频过滤与伴生字幕音轨收集 ====================

var (
	supportedLocalVideoExts = map[string]bool{
		".mkv":  true,
		".mp4":  true,
		".ts":   true,
		".m2ts": true,
		".avi":  true,
		".mov":  true,
		".wmv":  true,
		".flv":  true,
		".iso":  true,
		".rmvb": true,
	}
	supportedCompanionExts = map[string]bool{
		".ass": true,
		".srt": true,
		".ssa": true,
		".sup": true,
		".vtt": true,
		".sub": true,
		".idx": true,
		".mka": true,
	}
	companionTailLangTokens = map[string]bool{
		"chs": true, "cht": true, "sc": true, "tc": true, "chi": true, "zho": true, "zh": true,
		"zh-hans": true, "zh-hant": true, "zh-cn": true, "zh-tw": true, "zh-hk": true, "zh-sg": true,
		"zh_hans": true, "zh_hant": true, "zh_cn": true, "zh_tw": true, "zh_hk": true, "zh_sg": true,
		"en": true, "en-us": true, "en-gb": true, "en_us": true, "en_gb": true, "eng": true,
		"ja": true, "jpn": true, "ko": true, "kor": true,
		"forced": true, "default": true, "sdh": true, "commentary": true,
		"chs&eng": true, "cht&eng": true, "chs&jpn": true, "cht&jpn": true,
		"chs-eng": true, "cht-eng": true, "chs-jpn": true, "cht-jpn": true,
		"jpsc": true, "jptc": true, "scjp": true, "tcjp": true,
		"mandarin": true, "cantonese": true, "dts": true, "ac3": true, "eac3": true, "aac": true, "flac": true, "truehd": true, "atmos": true,
	}
	reChainNoiseVideoFile = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(【（])(?:NCOP|NCED|NC[\s._\-]?(?:Opening|Ending)(?:[\s._\-]*\d{0,2})?|Creditless|Non[\s._\-]?Credit|Menu|BD[\s._\-]?Menu|DVD[\s._\-]?Menu|CM|PV|Teaser|Trailer|Sample|Web[\s._\-]?Preview|Preview(?:[\s._\-]*(?:Final|\d+|PV))?|Spot|Promo)(?:v?\d{0,3})(?:$|[\s._\-\]\)】）])`)
	reChainStandardSE     = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])S\d{1,4}[\s._\-]*EP?\d{1,4}`)
	reChainDVDMenuVOB     = regexp.MustCompile(`(?i)^(?:VIDEO_TS|VTS_\d+_0)\.VOB$`)
	reChainTVHintInPath   = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(?:S\d{1,3}|Season[\s._\-]*\d+|EP?\d{1,4}|Vol(?:ume)?[\s._\-]*\d+)(?:$|[^A-Za-z0-9])`)
	reBlurayDiscFolder    = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(Disc|Disk|Vol(?:ume)?|DVD|CD|BD|Part|Pt)[\s._\-]*0*(\d{1,3}|[IVX]{1,4})(?:[^A-Za-z0-9]|$)`)
	reBluraySeasonDisc    = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])S\d{1,3}D0*(\d{1,3})(?:[^A-Za-z0-9]|$)`)
)

// StandardBluraySubdirs 定义蓝光原盘（BD-ROM/BDMV）规范的全部 15 个标准子目录。
// 整理 BDMV 原盘时必须保留原有结构不变并补齐缺失的标准空文件夹，防止蓝光播放机/播放器校验失败无法起播。
var StandardBluraySubdirs = []string{
	"BDMV",
	"BDMV/AUXDATA",
	"BDMV/BACKUP",
	"BDMV/BACKUP/BDJO",
	"BDMV/BACKUP/CLIPINF",
	"BDMV/BACKUP/JAR",
	"BDMV/BACKUP/PLAYLIST",
	"BDMV/BDJO",
	"BDMV/CLIPINF",
	"BDMV/JAR",
	"BDMV/META",
	"BDMV/PLAYLIST",
	"BDMV/STREAM",
	"CERTIFICATE",
	"CERTIFICATE/BACKUP",
}

// IsBlurayJunkFileName 判断文件名是否属于应跳过的操作系统临时垃圾文件（非蓝光原盘数据）。
func IsBlurayJunkFileName(name string) bool {
	base := strings.TrimSpace(name)
	if base == "" {
		return true
	}
	if strings.EqualFold(base, ".DS_Store") || strings.EqualFold(base, "Thumbs.db") || strings.HasPrefix(base, "._") {
		return true
	}
	if strings.Contains(base, ".mp-tmp-") {
		return true
	}
	return false
}

// IsLocalBlurayDir 判断本地目录是否为蓝光 BDMV 原盘根目录（直接包含 BDMV 子目录且具备有效蓝光目录/索引特征）。
func IsLocalBlurayDir(dirPath string) bool {
	target := strings.TrimSpace(dirPath)
	if target == "" {
		return false
	}
	st, err := os.Stat(target)
	if err != nil || !st.IsDir() {
		return false
	}
	bdmvDir := findChildDirCaseInsensitive(target, "BDMV")
	if bdmvDir == "" {
		return false
	}
	if findChildDirCaseInsensitive(bdmvDir, "STREAM") != "" ||
		findChildDirCaseInsensitive(bdmvDir, "PLAYLIST") != "" ||
		findChildDirCaseInsensitive(bdmvDir, "CLIPINF") != "" {
		return true
	}
	entries, rerr := os.ReadDir(bdmvDir)
	if rerr != nil {
		return false
	}
	for _, ent := range entries {
		if !ent.IsDir() && (strings.EqualFold(ent.Name(), "index.bdmv") || strings.EqualFold(ent.Name(), "MovieObject.bdmv")) {
			return true
		}
	}
	return false
}

// ResolveBlurayRootDir 将任意指向 BDMV 原盘根目录或其内部子目录/文件（如 BDMV、BDMV/STREAM、00001.m2ts、CERTIFICATE）的路径归位到原盘根目录。
func ResolveBlurayRootDir(p string) (string, bool) {
	target := filepath.Clean(strings.TrimSpace(p))
	if target == "" || target == "." || target == "/" {
		return "", false
	}
	st, err := os.Stat(target)
	if err != nil {
		return "", false
	}
	if st.IsDir() && IsLocalBlurayDir(target) {
		return target, true
	}
	cur := target
	if !st.IsDir() {
		cur = filepath.Dir(target)
	}
	for depth := 0; depth < 5; depth++ {
		if cur == "" || cur == "." || cur == "/" {
			break
		}
		base := filepath.Base(cur)
		if strings.EqualFold(base, "BDMV") || strings.EqualFold(base, "CERTIFICATE") {
			parent := filepath.Dir(cur)
			if IsLocalBlurayDir(parent) {
				return parent, true
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return "", false
}

// EnsureBlurayStandardDirs 在目标 BDMV 原盘根目录补齐全部 15 个 Blu-ray 规范标准子目录，绝不覆盖或修改已有文件。
func EnsureBlurayStandardDirs(blurayRoot string) error {
	root := strings.TrimSpace(blurayRoot)
	if root == "" {
		return errors.New("BDMV 原盘根目录为空")
	}
	for _, sub := range StandardBluraySubdirs {
		full := filepath.Join(root, filepath.FromSlash(sub))
		if err := os.MkdirAll(full, 0o755); err != nil {
			return fmt.Errorf("创建 BDMV 标准子目录失败(%s): %w", sub, err)
		}
	}
	return nil
}

// CalcBlurayDirSize 统计 BDMV 原盘目录（或任意目录）的真实媒体字节数；优先统计 BDMV/STREAM，空时回退统计整目录文件总大小。
func CalcBlurayDirSize(blurayRoot string) int64 {
	root := strings.TrimSpace(blurayRoot)
	if root == "" {
		return 0
	}
	sumDir := func(dir string) int64 {
		var total int64
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || IsBlurayJunkFileName(d.Name()) {
				return nil
			}
			// 使用 os.Stat 跟随符号链接（softlink 模式）获取真实视频流体积
			if info, ierr := os.Stat(p); ierr == nil && !info.IsDir() {
				total += info.Size()
			}
			return nil
		})
		return total
	}
	if bdmvDir := findChildDirCaseInsensitive(root, "BDMV"); bdmvDir != "" {
		if streamDir := findChildDirCaseInsensitive(bdmvDir, "STREAM"); streamDir != "" {
			if streamSize := sumDir(streamDir); streamSize > 0 {
				return streamSize
			}
		}
	}
	return sumDir(root)
}

// FindBlurayMainStreamFile 在 BDMV/STREAM 目录下定位体积最大的主正片流文件（用于 5ms MediaInfo 探测）。
func FindBlurayMainStreamFile(blurayRoot string) string {
	bdmvDir := findChildDirCaseInsensitive(strings.TrimSpace(blurayRoot), "BDMV")
	if bdmvDir == "" {
		return ""
	}
	streamDir := findChildDirCaseInsensitive(bdmvDir, "STREAM")
	if streamDir == "" {
		return ""
	}
	picked := pickDiscMainVideoFiles(streamDir, false, false)
	if len(picked) == 0 {
		return ""
	}
	return picked[0]
}

// NormalizeBlurayDiscFolder 将盘片标记（如 Vol1/Disc02/Part1/S01D03）规范化为统一的目录名（如 Vol 1 / Disc 2 / Part 1）。
func NormalizeBlurayDiscFolder(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if m := reBlurayDiscFolder.FindStringSubmatch(s); m != nil {
		kind := strings.ToLower(strings.TrimSpace(m[1]))
		numStr := strings.TrimSpace(m[2])
		if n, err := strconv.Atoi(numStr); err == nil {
			numStr = strconv.Itoa(n)
		} else {
			numStr = strings.ToUpper(numStr)
		}
		switch {
		case strings.HasPrefix(kind, "vol"):
			return "Vol " + numStr
		case strings.HasPrefix(kind, "disc"), strings.HasPrefix(kind, "disk"):
			return "Disc " + numStr
		case strings.HasPrefix(kind, "part"), strings.HasPrefix(kind, "pt"):
			return "Part " + numStr
		case strings.HasPrefix(kind, "cd"):
			return "CD " + numStr
		case strings.HasPrefix(kind, "dvd"):
			return "DVD " + numStr
		case strings.HasPrefix(kind, "bd"):
			return "BD " + numStr
		}
	}
	if m := reBluraySeasonDisc.FindStringSubmatch(s); m != nil {
		if n, err := strconv.Atoi(strings.TrimSpace(m[1])); err == nil {
			return fmt.Sprintf("Disc %d", n)
		}
	}
	return ""
}

// BuildBlurayTargetRelPath 将标准重命名渲染出的带扩展名文件路径转换为无扩展名的 BDMV 原盘目标目录路径：
// - 单碟电影：直接落影片根目录（其下直接为 BDMV/ 与 CERTIFICATE/）；
// - 多碟电影：影片根目录/Disc N（或 Vol N / Part N）；
// - 电视剧/番剧：保留季目录 Season XX 并追加盘片子目录（Vol N / Disc N / 源盘名），避免多碟碰撞。
func BuildBlurayTargetRelPath(
	renderedFileRel domain.MediaRelPath,
	mediaType domain.MediaType,
	discPart string,
	discTotal int,
	srcRootDir string,
) (domain.MediaRelPath, error) {
	baseDir := strings.TrimSpace(renderedFileRel.Dir())
	if baseDir == "" {
		// 单层自定义模板无父目录时，剥离伪扩展名作为原盘目录名
		b := renderedFileRel.Base()
		if ext := path.Ext(b); IsSupportedLocalVideoExt(ext) {
			b = strings.TrimSuffix(b, ext)
		}
		baseDir = strings.TrimSpace(b)
	}
	if baseDir == "" {
		baseDir = strings.TrimSpace(filepath.Base(srcRootDir))
	}
	if baseDir == "" || baseDir == "." || baseDir == "/" {
		return "", errors.New("无法推导 BDMV 原盘目标目录")
	}

	discFolder := NormalizeBlurayDiscFolder(discPart)
	if discFolder == "" && strings.TrimSpace(srcRootDir) != "" {
		discFolder = NormalizeBlurayDiscFolder(filepath.Base(srcRootDir))
	}

	if mediaType == domain.MediaTypeTV {
		if discFolder == "" {
			srcName := strings.TrimSpace(filepath.Base(srcRootDir))
			if srcName != "" && !strings.EqualFold(srcName, "BDMV") && srcName != "." && srcName != "/" {
				discFolder = srcName
			} else {
				discFolder = "Disc 1"
			}
		}
		return domain.NewMediaRelPath(baseDir + "/" + discFolder)
	}

	// 电影：多碟或显式带有盘片号时追加盘片子目录，单碟直落影片根目录
	if discTotal > 1 || discFolder != "" {
		if discFolder == "" {
			discFolder = "Disc 1"
		}
		return domain.NewMediaRelPath(baseDir + "/" + discFolder)
	}
	return domain.NewMediaRelPath(baseDir)
}

// IsSupportedLocalVideoExt 判断扩展名是否属于可整理的本地视频/光盘镜像文件。
func IsSupportedLocalVideoExt(ext string) bool {
	return supportedLocalVideoExts[strings.ToLower(strings.TrimSpace(ext))]
}

// IsSupportedLocalCompanionExt 判断扩展名是否属于本地视频伴生字幕/外挂音轨文件。
func IsSupportedLocalCompanionExt(ext string) bool {
	return supportedCompanionExts[strings.ToLower(strings.TrimSpace(ext))]
}

// FindSiblingLocalCompanions 扫描与单个本地视频文件同目录、严格同 stem 的伴生字幕/音轨文件。
// 内部委托统一原语 FindSiblingMediaSidecars（仅本地视频、不含刮削资产），保持向后兼容。
func FindSiblingLocalCompanions(videoPath string) []string {
	cleanVideo := filepath.Clean(strings.TrimSpace(videoPath))
	if !filepath.IsAbs(cleanVideo) || cleanVideo == "/" || cleanVideo == "." {
		return nil
	}
	if !IsSupportedLocalVideoExt(filepath.Ext(filepath.Base(cleanVideo))) {
		return nil
	}
	return FindSiblingMediaSidecars(cleanVideo, false)
}

// CollectLocalVideoFilesForMedia 安全扫描本地路径下待整理的正片视频/光盘实体：
// - BDMV 蓝光原盘（单碟或多碟）统一返回包含 BDMV/ 的原盘根目录，整文件夹原样迁移并补齐 15 个标准目录；
// - DVD (VIDEO_TS) 保持剔除菜单挑主正片，.iso 镜像原样保留；
// - 自动剔除纯 Sample/Menu/NCOP/NCED/Preview 噪音文件（全为噪音时返回空切片而非误放行）。
func CollectLocalVideoFilesForMedia(localPath string, hintType domain.MediaType) []string {
	target := strings.TrimSpace(localPath)
	if target == "" {
		return nil
	}
	// 若路径本身就是 BDMV 原盘根目录或其内部子目录/流文件（BDMV、BDMV/STREAM、00001.m2ts），统一归位为整盘根目录
	if bdRoot, ok := ResolveBlurayRootDir(target); ok {
		return []string{bdRoot}
	}
	st, err := os.Stat(target)
	if err != nil {
		return nil
	}
	if !st.IsDir() {
		if IsSupportedLocalVideoExt(filepath.Ext(target)) && !strings.HasPrefix(filepath.Base(target), ".") {
			return []string{target}
		}
		return nil
	}

	baseName := filepath.Base(target)
	if strings.EqualFold(baseName, "VIDEO_TS") {
		return pickDiscMainVideoFiles(target, true, false)
	}

	var files []string
	_ = filepath.WalkDir(target, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if strings.HasPrefix(name, ".") {
				return filepath.SkipDir
			}
			// 多碟目录内的任一子目录若直接构成 BDMV 原盘，整目录收纳并跳过内部全部扫描
			if p != target && IsLocalBlurayDir(p) {
				files = append(files, p)
				return filepath.SkipDir
			}
			if strings.EqualFold(name, "VIDEO_TS") {
				files = append(files, pickDiscMainVideoFiles(p, true, false)...)
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if strings.HasPrefix(name, ".") {
			return nil
		}
		if IsSupportedLocalVideoExt(filepath.Ext(name)) {
			files = append(files, p)
		}
		return nil
	})
	sort.Strings(files)
	return FilterFeatureVideoFiles(files, target)
}

// FilterFeatureVideoFiles 过滤 BDRip/BT 目录下的 NCOP/NCED/Menu/CM/PV/Preview/Sample 噪音文件；
// BDMV 整盘目录直接放行；若全部文件均为噪音（例如纯 Sample 目录），返回空切片以确保释放租约并阻止噪音入库。
func FilterFeatureVideoFiles(files []string, rootPath string) []string {
	if len(files) == 0 {
		return nil
	}
	kept := make([]string, 0, len(files))
	for _, f := range files {
		if IsLocalBlurayDir(f) {
			kept = append(kept, f)
			continue
		}
		if isLocalNoiseVideoFile(f, rootPath) {
			continue
		}
		kept = append(kept, f)
	}
	return kept
}

var reTorrentSampleRemnant = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(])(sample|trailer)(?:$|[\s._\-\]\)])`)

// IsIgnorableTorrentRemnantFile 判断种子内文件是否属于可安全忽略的无害非视频杂项或 Sample/Menu 等噪音文件。
// 返回 false 表示该文件属于正片视频或 BDMV/VIDEO_TS 原盘视频流，若仍在磁盘上存在则必须阻断自动/联动删种。
func IsIgnorableTorrentRemnantFile(relPath string) bool {
	trimmed := strings.TrimSpace(relPath)
	if trimmed == "" {
		return true
	}
	cleanSlash := filepath.ToSlash(filepath.Clean(trimmed))
	base := filepath.Base(cleanSlash)
	if base == "" || base == "." || base == "/" || base == ".DS_Store" || strings.HasPrefix(base, "._") {
		return true
	}
	ext := strings.ToLower(filepath.Ext(base))
	// 蓝光原盘流文件（BDMV/STREAM/*.m2ts）或 DVD 主流文件（VIDEO_TS/*.vob）：只有非菜单流才视为正片原盘文件
	parts := strings.Split(cleanSlash, "/")
	inBDMVStream := false
	inVideoTS := false
	for _, seg := range parts[:len(parts)-1] {
		low := strings.ToLower(strings.TrimSpace(seg))
		if low == "bdmv" || low == "stream" {
			inBDMVStream = true
		}
		if low == "video_ts" {
			inVideoTS = true
		}
	}
	if inBDMVStream && (ext == ".m2ts" || ext == ".mts") {
		return false
	}
	if inVideoTS && ext == ".vob" {
		return reChainDVDMenuVOB.MatchString(base)
	}
	if !IsSupportedLocalVideoExt(ext) {
		// 非视频杂项（.nfo/.txt/.jpg/.png/.sfv/.url/.srt/.ass/.mka/.torrent 等）均属无害残留
		return true
	}
	stem := strings.TrimSuffix(base, ext)
	if reTorrentSampleRemnant.MatchString(stem) {
		return true
	}
	// 视频扩展名文件：若属于 Sample / Menu / NCOP / NCED / Preview / Trailer 等噪音则可忽略，其余均视为正片视频
	return isLocalNoiseVideoFile(cleanSlash, "")
}

func isLocalNoiseVideoFile(filePath, rootPath string) bool {
	rel := filePath
	if rootPath != "" {
		if r, err := filepath.Rel(rootPath, filePath); err == nil && r != "" && !strings.HasPrefix(r, "..") {
			rel = r
		}
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) > 1 {
		for _, dirSeg := range parts[:len(parts)-1] {
			lowDir := strings.ToLower(strings.TrimSpace(dirSeg))
			switch lowDir {
			case "menu", "menus", "sample", "samples", "trailer", "trailers", "teaser", "teasers",
				"nc", "ncop", "nced", "cm", "pv", "preview", "previews", "fonts", "scans", "creditless", "op", "ed":
				return true
			}
			if strings.Contains(lowDir, "bd-menu") || strings.Contains(lowDir, "dvd-menu") || (strings.Contains(lowDir, "menu") && len(lowDir) <= 16) {
				return true
			}
		}
	}
	base := filepath.Base(filePath)
	if reChainDVDMenuVOB.MatchString(base) {
		return true
	}
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if reChainStandardSE.MatchString(stem) {
		return false
	}
	return reChainNoiseVideoFile.MatchString(stem)
}

func pickDiscMainVideoFiles(dir string, allowVOB, isTV bool) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	type cand struct {
		path string
		size int64
	}
	var cands []cand
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if allowVOB && reChainDVDMenuVOB.MatchString(name) {
			continue
		}
		full := filepath.Join(dir, name)
		ext := strings.ToLower(filepath.Ext(name))
		if !supportedLocalVideoExts[ext] && !(allowVOB && ext == ".vob") {
			continue
		}
		var sz int64
		if info, ierr := ent.Info(); ierr == nil {
			sz = info.Size()
		}
		cands = append(cands, cand{path: full, size: sz})
	}
	if len(cands) == 0 {
		return nil
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].size != cands[j].size {
			return cands[i].size > cands[j].size
		}
		return cands[i].path < cands[j].path
	})
	if allowVOB || !isTV {
		return []string{cands[0].path}
	}
	maxSz := cands[0].size
	if maxSz <= 0 {
		return []string{cands[0].path}
	}
	allEqual := len(cands) > 1
	for _, c := range cands[1:] {
		if c.size != maxSz {
			allEqual = false
			break
		}
	}
	if allEqual && len(cands) > 6 {
		return []string{cands[0].path}
	}
	threshold := maxSz * 45 / 100
	var out []string
	for _, c := range cands {
		if c.size >= threshold {
			out = append(out, c.path)
		}
	}
	if len(out) == 0 {
		return []string{cands[0].path}
	}
	sort.Strings(out)
	return out
}

func findChildDirCaseInsensitive(parent, wantName string) string {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return ""
	}
	for _, ent := range entries {
		if ent.IsDir() && strings.EqualFold(ent.Name(), wantName) {
			return filepath.Join(parent, ent.Name())
		}
	}
	return ""
}

// CollectLocalCompanionFiles 扫描同目录以及 Subs/Subtitles/Audio 子目录下的伴生外挂字幕与音轨文件，
// 精确保留复合语言/轨道后缀并对齐主视频截断主干，确保同目录多文件零撞车。
func CollectLocalCompanionFiles(videoSrcPath, searchRoot, destFileName string, usedTargets map[string]bool) []CompanionFile {
	srcClean := strings.TrimSpace(videoSrcPath)
	if srcClean == "" || strings.TrimSpace(destFileName) == "" {
		return nil
	}
	videoDir := filepath.Dir(srcClean)
	videoBase := filepath.Base(srcClean)
	videoStem := strings.TrimSuffix(videoBase, filepath.Ext(videoBase))
	if videoStem == "" {
		return nil
	}
	destExt := filepath.Ext(destFileName)
	destStem := strings.TrimSuffix(destFileName, destExt)
	if destStem == "" {
		return nil
	}

	type rawComp struct {
		srcPath string
		suffix  string
	}
	var collected []rawComp
	seenSrc := make(map[string]bool)

	addMatch := func(p, suffix string) {
		cleanP := filepath.Clean(p)
		if seenSrc[cleanP] {
			return
		}
		seenSrc[cleanP] = true
		collected = append(collected, rawComp{srcPath: cleanP, suffix: suffix})
	}

	// 检查同目录及根目录含多少个视频文件（仅单视频目录允许回落匹配不含主视频前缀的专属子目录字幕）
	singleVideoInDir := countVideosInSingleDir(videoDir) <= 1

	scanCompanionFlatDir := func(dir string, allowTailOnly bool) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		for _, ent := range entries {
			if ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
				continue
			}
			fname := ent.Name()
			if !supportedCompanionExts[strings.ToLower(filepath.Ext(fname))] {
				continue
			}
			if sfx, ok := matchCompanionStemPrefix(fname, videoStem); ok {
				addMatch(filepath.Join(dir, fname), sfx)
			} else if allowTailOnly {
				addMatch(filepath.Join(dir, fname), extractCompanionTailSuffix(fname))
			}
		}
	}

	// 1. 同目录：仅严格匹配与主视频主干同名或带点后缀的伴生文件（防多集目录互相错绑）
	scanCompanionFlatDir(videoDir, false)

	// 2. 检查 videoDir 以及 searchRoot 下的 Subs/Subtitles/Audio 子目录
	searchRoots := []string{videoDir}
	if sr := strings.TrimSpace(searchRoot); sr != "" && filepath.Clean(sr) != filepath.Clean(videoDir) {
		if st, err := os.Stat(sr); err == nil && st.IsDir() {
			searchRoots = append(searchRoots, filepath.Clean(sr))
		}
	}
	subDirNames := map[string]bool{
		"subs": true, "subtitles": true, "subtitle": true, "sub": true,
		"audio": true, "audios": true,
	}
	for _, root := range searchRoots {
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if !ent.IsDir() || !subDirNames[strings.ToLower(ent.Name())] {
				continue
			}
			subBaseDir := filepath.Join(root, ent.Name())
			scanCompanionFlatDir(subBaseDir, false)
			// 扫描 <Subs>/<videoStem>/ 专属字幕目录（或单视频包下的唯一字幕子目录）
			subEntries, serr := os.ReadDir(subBaseDir)
			if serr != nil {
				continue
			}
			for _, subEnt := range subEntries {
				if !subEnt.IsDir() {
					continue
				}
				if strings.EqualFold(subEnt.Name(), videoStem) || (singleVideoInDir && len(subEntries) == 1) {
					scanCompanionFlatDir(filepath.Join(subBaseDir, subEnt.Name()), true)
				}
			}
		}
	}

	sort.Slice(collected, func(i, j int) bool {
		if collected[i].suffix != collected[j].suffix {
			return collected[i].suffix < collected[j].suffix
		}
		return collected[i].srcPath < collected[j].srcPath
	})

	out := make([]CompanionFile, 0, len(collected))
	for _, item := range collected {
		targetName := buildCompanionTargetFileName(destStem, item.suffix, usedTargets)
		if targetName != "" {
			out = append(out, CompanionFile{
				SrcPath:    item.srcPath,
				TargetName: targetName,
			})
		}
	}
	return out
}

func countVideosInSingleDir(dir string) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	n := 0
	for _, ent := range entries {
		if !ent.IsDir() && !strings.HasPrefix(ent.Name(), ".") && supportedLocalVideoExts[strings.ToLower(filepath.Ext(ent.Name()))] {
			n++
		}
	}
	return n
}

func matchCompanionStemPrefix(fileName, videoStem string) (string, bool) {
	if len(fileName) <= len(videoStem) {
		return "", false
	}
	if !strings.EqualFold(fileName[:len(videoStem)], videoStem) {
		return "", false
	}
	rest := fileName[len(videoStem):]
	if !strings.HasPrefix(rest, ".") {
		return "", false
	}
	return rest, true
}

func extractCompanionTailSuffix(fileName string) string {
	dot := strings.LastIndexByte(fileName, '.')
	if dot <= 0 {
		return filepath.Ext(fileName)
	}
	ext := fileName[dot:]
	body := fileName[:dot]
	parts := []string{ext}
	for {
		prevDot := strings.LastIndexByte(body, '.')
		if prevDot < 0 {
			break
		}
		tok := body[prevDot+1:]
		low := strings.ToLower(tok)
		if companionTailLangTokens[low] {
			parts = append(parts, "."+tok)
			body = body[:prevDot]
		} else {
			break
		}
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return strings.Join(parts, "")
}

func buildCompanionTargetFileName(destStem, suffix string, usedTargets map[string]bool) string {
	if suffix == "" {
		return ""
	}
	compose := func(stem, sfx string) string {
		if len(stem)+len(sfx) <= metainfo.MaxPathComponentBytes {
			return stem + sfx
		}
		budget := metainfo.MaxPathComponentBytes - len(sfx)
		if budget <= 0 {
			return metainfo.TruncatePathComponent(stem+sfx, metainfo.MaxPathComponentBytes, true, 0)
		}
		trimmedStem := strings.TrimRight(metainfo.TruncateFilenameStem(stem, budget), " .")
		if trimmedStem == "" {
			return metainfo.TruncatePathComponent(stem+sfx, metainfo.MaxPathComponentBytes, true, 0)
		}
		return trimmedStem + sfx
	}

	cand := compose(destStem, suffix)
	if usedTargets == nil {
		return cand
	}
	if !usedTargets[strings.ToLower(cand)] {
		usedTargets[strings.ToLower(cand)] = true
		return cand
	}
	for n := 2; n < 100; n++ {
		alt := compose(destStem, fmt.Sprintf(".%d%s", n, suffix))
		if !usedTargets[strings.ToLower(alt)] {
			usedTargets[strings.ToLower(alt)] = true
			return alt
		}
	}
	return cand
}
