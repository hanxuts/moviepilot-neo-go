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
	TransferModeLocalCopy      TransferMode = "copy"
	TransferModeLocalLink      TransferMode = "link"
	TransferModeLocalSoftlink  TransferMode = "softlink"
	TransferModeLocalMove      TransferMode = "move"
	TransferModeLocalRapid115  TransferMode = "rapid_115"         // 本地文件命中 115 秒传 + 5ms MediaInfo 缓存 + 原子 STRM
	TransferModeLocalUpload115 TransferMode = "upload_115"        // 本地文件 OSS 分片上传 115 + 5ms MediaInfo 缓存 + 原子 STRM
	TransferModeLocalRapid139  TransferMode = "rapid_139"         // 本地文件命中移动云盘秒传 + 5ms MediaInfo 缓存 + 原子 STRM
	TransferModeLocalUpload139 TransferMode = "upload_139"        // 本地文件分片上传移动云盘 + 5ms MediaInfo 缓存 + 原子 STRM
	TransferModeCloud115Move   TransferMode = "cloud_rename_move" // 云端中转目录：先云端改名(含伴生字幕) -> 后秒移 -> 原子 STRM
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
	case "rapid_115":
		return TransferModeLocalRapid115, true
	case "upload_115":
		return TransferModeLocalUpload115, true
	case "rapid_139":
		return TransferModeLocalRapid139, true
	case "upload_139":
		return TransferModeLocalUpload139, true
	case "cloud_rename_move":
		return TransferModeCloud115Move, true
	default:
		return "", false
	}
}

// IsSupportedTransferStorage 判断存储标识是否属于已支持的本地或云盘存储（local / u115 / u139 及官方别名）。
func IsSupportedTransferStorage(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" || s == "local" {
		return true
	}
	return isCloudStorageName(s)
}

func cloudUploadModesForStorage(storageSlug string) (uploadMode, rapidMode TransferMode) {
	if normalizeCloudStorageName(storageSlug) == "u139" {
		return TransferModeLocalUpload139, TransferModeLocalRapid139
	}
	return TransferModeLocalUpload115, TransferModeLocalRapid115
}

func isCloudUploadOrRapidMode(mode TransferMode) bool {
	switch mode {
	case TransferModeLocalUpload115, TransferModeLocalRapid115, TransferModeLocalUpload139, TransferModeLocalRapid139:
		return true
	default:
		return false
	}
}

func isCloudRapidMode(mode TransferMode) bool {
	return mode == TransferModeLocalRapid115 || mode == TransferModeLocalRapid139
}

func normalizeCloudTransferMode(mode TransferMode, storageSlug string) TransferMode {
	if !isCloudUploadOrRapidMode(mode) {
		return mode
	}
	upMode, rapidMode := cloudUploadModesForStorage(storageSlug)
	if isCloudRapidMode(mode) {
		return rapidMode
	}
	return upMode
}

// ErrRapidOnlyMiss 表示策略限定「仅允许秒传」且本次未命中云盘秒传。
var ErrRapidOnlyMiss = errors.New("未命中云盘秒传（当前策略：仅允许秒传，已跳过上传）")

// TransferTask 描述单条进入统一整理状态机的媒体文件整理请求。
type TransferTask struct {
	SrcStorage               string                   `json:"src_storage"` // local | u115
	SrcPath                  string                   `json:"src_path"`
	SrcRemoteFileID          string                   `json:"src_remote_file_id,omitempty"`
	SrcPickCode              string                   `json:"src_pick_code,omitempty"`
	DestStorage              string                   `json:"dest_storage"`        // local | u115
	DestRoot                 string                   `json:"dest_root,omitempty"` // 可选：单次手动整理覆盖默认本地媒体库根目录
	StorageSlug              string                   `json:"storage_slug"`        // 如 u115_main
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
	TransferSource           string                   `json:"transfer_source,omitempty"`    // organize | life_event | share_mount
	StagingPrefixes          []string                 `json:"staging_prefixes,omitempty"`   // 禁止对其生成 STRM 的中转源目录（默认 /BT, /AnimeBT）
	NonRapidStrategyOverride domain.NonRapidStrategy  `json:"non_rapid_strategy,omitempty"` // 可选：单次整理覆写 115 非秒传策略
	AsyncUpload              bool                     `json:"async_upload,omitempty"`       // 为 true 时未命中秒传即转后台异步队列并返回 Queued
	ReplaceLogIDs            []int64                  `json:"replace_log_ids,omitempty"`    // 重新整理完成后需额外清理的旧历史 ID
	ReplaceCloudFileID       string                   `json:"-"`                            // 覆盖洗版前云端旧文件 ID，新版本成功落盘后删除以防同名双份残留
	ReplaceOldTargets        []ReplacedTargetSnapshot `json:"-"`                            // 重新整理/洗版前记录的旧目标快照，仅在新目标成功落盘后按需安全清理
	ReplaceReason            string                   `json:"-"`                            // 替旧原因："upgrade"（洗版自动替旧）| "reorganize"（默认，手动重新整理）
	ForceStrmOverwrite       bool                     `json:"-"`                            // 同路径重新整理或覆写时强制重写 .strm 文件
	DeleteSource             bool                     `json:"delete_source,omitempty"`      // 跨存储移动模式：云盘上传成功后安全删除本地源文件及伴生文件
	SourceRoot               string                   `json:"source_root,omitempty"`        // 可选：来源下载根目录（仅用于移动模式安全清理空子目录时的边界保护）
	// OnAsyncComplete 在后台延迟秒传/异步上传真正结束（成功、失败或取消）且已移出活跃队列后触发（供调度器延迟打标与释放租约）。
	OnAsyncComplete func(ctx context.Context, outcome *TransferOutcome, err error) `json:"-"`
}

// ReplacedTargetSnapshot 描述重新整理前旧历史对应的物理/云端目标与 STRM 快照（先新后旧防丢片）。
type ReplacedTargetSnapshot struct {
	LogID        int64  `json:"log_id,omitempty"`
	Dest         string `json:"dest,omitempty"`
	DestStorage  string `json:"dest_storage,omitempty"`
	RemoteFileID string `json:"remote_file_id,omitempty"`
	CloudPath    string `json:"cloud_path,omitempty"`
	StrmPath     string `json:"strm_path,omitempty"`
	IsDir        bool   `json:"is_dir,omitempty"`
	AdoptedAsSrc bool   `json:"adopted_as_src,omitempty"` // 2A 降级接管：源文件已缺失，改用本旧目标作为本次上传源
}

// CompanionFile 表示需随主视频文件同步改名/移动的伴生字幕或元数据文件。
type CompanionFile struct {
	SrcPath      string `json:"src_path"`
	RemoteFileID string `json:"remote_file_id,omitempty"`
	TargetName   string `json:"target_name"`
}

// TransferOutcome 表示统一整理状态机的执行结果。
type TransferOutcome struct {
	TransferID      int64               `json:"transfer_id"`
	MediaRelPath    domain.MediaRelPath `json:"media_rel_path"`
	DestPath        string              `json:"dest_path"`
	DestStorage     string              `json:"dest_storage,omitempty"`
	CloudPath       string              `json:"cloud_path,omitempty"`
	StrmPath        string              `json:"strm_path,omitempty"`
	PickCode        string              `json:"pick_code,omitempty"`
	RemoteFileID    string              `json:"remote_file_id,omitempty"`
	CloudUploaded   bool                `json:"cloud_uploaded"`
	Rapid           bool                `json:"rapid"`
	ActualMode      TransferMode        `json:"mode,omitempty"`
	Queued          bool                `json:"queued,omitempty"`
	Deduplicated    bool                `json:"deduplicated,omitempty"`
	QueueKey        string              `json:"queue_key,omitempty"`
	QueueState      string              `json:"queue_state,omitempty"`
	MediaProbed     bool                `json:"media_probed"`
	Skipped         bool                `json:"skipped,omitempty"`
	Status          bool                `json:"status"`
	Error           string              `json:"error,omitempty"`
	CompanionErrors []string            `json:"companion_errors,omitempty"`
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
	Season         int                   `json:"season,omitempty"`
	Episodes       []int                 `json:"episodes,omitempty"`
	VersionID      string                `json:"version_id,omitempty"`
	ContentVariant domain.ContentVariant `json:"content_variant,omitempty"`
	DownloadHash   string                `json:"download_hash,omitempty"`
	MediaRelPath   domain.MediaRelPath   `json:"media_rel_path"`
	CloudPath      string                `json:"cloud_path,omitempty"`
	StrmPath       string                `json:"strm_path,omitempty"`
	CloudUploaded  bool                  `json:"cloud_uploaded"`
	Skipped        bool                  `json:"skipped,omitempty"`
	FileSize       int64                 `json:"file_size,omitempty"`
	TotalSize      int64                 `json:"total_size,omitempty"`
	ResourceTerm   string                `json:"resource_term,omitempty"`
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
	Season         int                   `json:"season,omitempty"`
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

// CloudUploadResult 描述本地文件上传/秒传 115 后的远端身份。
type CloudUploadResult struct {
	RemoteFileID string
	PickCode     string
	CloudPath    string
	FileSize     int64
	SHA1         string
	Rapid        bool // true=命中 115 秒传，false=实际走 OSS 上传
	NeedUpload   bool // RapidOnly=true 且未命中秒传时为 true
}

// UploadProgressSnapshot 描述实时字节级上传进度快照。
type UploadProgressSnapshot struct {
	Stage            string
	UploadedBytes    int64
	TotalBytes       int64
	Percent          float64
	SpeedBytesPerSec int64
	ETASeconds       int64
	PartNumber       int
	TotalParts       int
}

// CloudUploadOptions 控制秒传探测模式与实时进度上报。
type CloudUploadOptions struct {
	RapidOnly  bool
	OnProgress func(UploadProgressSnapshot)
}

// CloudTransferExecutor 抽象 115 上传、云端改名与秒移操作（由 L4 注入 internal/cloud115）。
type CloudTransferExecutor interface {
	UploadToCloud(ctx context.Context, storageSlug, localPath, targetCloudPath string) (*CloudUploadResult, error)
	RenameCloudFile(ctx context.Context, storageSlug, remoteFileID, newFileName string) error
	MoveCloudFile(ctx context.Context, storageSlug, remoteFileID, targetCloudDir string) (*CloudUploadResult, error)
}

// CloudProgressTransferExecutor 是 CloudTransferExecutor 的可选增强接口，支持仅探测秒传与流式字节进度。
type CloudProgressTransferExecutor interface {
	CloudTransferExecutor
	UploadToCloudWithOptions(ctx context.Context, storageSlug, localPath, targetCloudPath string, opts CloudUploadOptions) (*CloudUploadResult, error)
}

// CloudFolderEnsurer 是 CloudTransferExecutor 的可选增强接口，用于在云盘创建并补齐 BDMV 标准空目录。
type CloudFolderEnsurer interface {
	EnsureCloudFolder(ctx context.Context, storageSlug, cloudDir string) error
}

// CloudFileStat 描述云端已存在文件或目录的元数据，供 overwrite_mode 校验与覆盖清理使用。
type CloudFileStat struct {
	RemoteFileID string
	Size         int64
	ModifyTime   int64
	IsDir        bool
}

// CloudOverwriteHelper 是 CloudTransferExecutor 的可选增强接口，供 115 上传执行 overwrite_mode 校验与覆盖删旧。
type CloudOverwriteHelper interface {
	StatCloudPath(ctx context.Context, storageSlug, cloudPath string) (*CloudFileStat, error)
	DeleteCloudFile(ctx context.Context, storageSlug, remoteFileID, cloudPath string, isDir bool) error
}

// TransferHistoryDeleter 是 TransferHistoryStore 的可选增强接口，供异步重新整理完成后清理旧历史 ID。
type TransferHistoryDeleter interface {
	DeleteTransferHistoryByID(ctx context.Context, id int64) error
}

// StrmWriter 抽象原子 .strm 写入（由 L4 注入 internal/strm）。
type StrmWriter interface {
	WriteAtomicStrm(ctx context.Context, strmPath string, rec *domain.StrmRecord) error
}

// StrmForceWriter 是 StrmWriter 的可选增强接口，支持在同路径重新整理时透传 ForceOverwrite 强制覆写 .strm。
type StrmForceWriter interface {
	WriteAtomicStrmForce(ctx context.Context, strmPath string, rec *domain.StrmRecord, forceOverwrite bool) error
}

// StrmDeleter 是 StrmWriter 的可选增强接口，用于重新整理完成后安全删除旧 .strm 文件与关联索引（严格保护伴生字幕）。
type StrmDeleter interface {
	SafeDeleteStrm(ctx context.Context, strmPath string) error
}

// CloudFileCacheDeleter 是 StrmStore 的可选增强接口，删除 115 旧文件后同步清理 cloud_file_cache。
type CloudFileCacheDeleter interface {
	DeleteCloudFileCache(ctx context.Context, storageSlug, remoteFileID string) error
}

// LocalMediaProber 抽象本地 5ms 快速媒体头探测（由 L4 注入 internal/metainfo/probe.go）。
type LocalMediaProber interface {
	ProbeLocal(ctx context.Context, localPath string) (*domain.StrmMediaInfo, error)
}

// TransferHistoryStore 抽象存量 transferhistory 表读写（严禁改写原表列定义）。
type TransferHistoryStore interface {
	InsertTransferHistory(ctx context.Context, rec *TransferHistoryRecord) (int64, error)
}

// TransferChainDeps 汇总统一整理状态机的全部注入依赖。
type TransferChainDeps struct {
	Projector               domain.PathProjector
	PathMutex               *keylock.PathMutex
	LocalExec               LocalTransferExecutor
	CloudExec               CloudTransferExecutor
	StrmWriter              StrmWriter
	StrmPathResolver        func(cloudPath string, rel domain.MediaRelPath, proj domain.PathProjector) string
	StrmFollowSubtitles     func() bool
	StagingPrefixesResolver func() []string
	Prober                  LocalMediaProber
	StrmStore               domain.StrmMetaStore
	HistoryStore            TransferHistoryStore
	Refresher               domain.MediaServerRefresher
	Events                  domain.EventPublisher
	Logger                  *slog.Logger
	UploadPolicy            *domain.Cloud115UploadPolicy
}

// ActiveTransferTask 描述当前正在整理/上传/延迟等待秒传中的任务实时快照（供 /api/v1/transfer/queue 展示进度条）。
type ActiveTransferTask struct {
	Key            string  `json:"key"`
	Title          string  `json:"title"`
	Src            string  `json:"src"`
	Dest           string  `json:"dest"`
	Mode           string  `json:"mode"`
	State          string  `json:"state"` // hashing | rapid_checking | waiting_rapid | queued | uploading | completing | running
	StageLabel     string  `json:"stage_label,omitempty"`
	IsRapid        bool    `json:"is_rapid,omitempty"`
	UploadedBytes  int64   `json:"uploaded_bytes"`
	TotalBytes     int64   `json:"total_bytes"`
	Progress       float64 `json:"progress"`
	SpeedBPS       int64   `json:"speed_bps"`
	ETASeconds     int64   `json:"eta_seconds"`
	PartNum        int     `json:"part_num,omitempty"`
	TotalParts     int     `json:"total_parts,omitempty"`
	RetryCount     int     `json:"retry_count,omitempty"`
	MaxRetries     int     `json:"max_retries,omitempty"`
	NextRetryAt    string  `json:"next_retry_at,omitempty"`
	UploadAt       string  `json:"upload_at,omitempty"`
	LocalStrmReady bool    `json:"local_strm_ready,omitempty"`
	Strategy       string  `json:"strategy,omitempty"`
	CanForceUpload bool    `json:"can_force_upload,omitempty"`
	CanCancel      bool    `json:"can_cancel,omitempty"`
	StartedAt      string  `json:"started_at"`
	MediaType      string  `json:"type,omitempty"`
	Image          string  `json:"image,omitempty"`
	Seasons        string  `json:"seasons,omitempty"`
	Episodes       string  `json:"episodes,omitempty"`
	Category       string  `json:"category,omitempty"`
	Quality        string  `json:"quality,omitempty"`
	SrcStorage     string  `json:"src_storage,omitempty"`
	DestStorage    string  `json:"dest_storage,omitempty"`
	TMDBID         int     `json:"tmdb_id,omitempty"`
	SeasonNum      int     `json:"-"`
	DownloadHash   string  `json:"download_hash,omitempty"`
}

type activeTaskControl struct {
	cancel       context.CancelFunc
	forceUpload  chan struct{}
	silentCancel atomic.Bool
}

// TransferChain 统一本地上传、115 秒传/延迟秒传调度与云端先改名后秒移整理状态机。
type TransferChain struct {
	mu         sync.RWMutex
	deps       TransferChainDeps
	policy     domain.Cloud115UploadPolicy
	active     map[string]ActiveTransferTask
	controls   map[string]*activeTaskControl
	asyncPaths map[string]string // 异步/延迟秒传任务按 MediaRelPath 轻量去重表（避免长持 PathMutex）
	batchDepth int
	uploadSem  *keylock.DynamicSemaphore
	bgCtx      context.Context
	bgCancel   context.CancelFunc
}

// NewTransferChain 创建统一整理状态机。
func NewTransferChain(deps TransferChainDeps) *TransferChain {
	if deps.PathMutex == nil {
		deps.PathMutex = keylock.NewPathMutex()
	}
	pol := domain.DefaultCloud115UploadPolicy()
	if deps.UploadPolicy != nil {
		pol = deps.UploadPolicy.Normalized()
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &TransferChain{
		deps:       deps,
		policy:     pol,
		active:     make(map[string]ActiveTransferTask),
		controls:   make(map[string]*activeTaskControl),
		asyncPaths: make(map[string]string),
		uploadSem:  keylock.NewDynamicSemaphore(pol.MaxUploadTasks),
		bgCtx:      bgCtx,
		bgCancel:   bgCancel,
	}
}

// Close 取消全部后台异步上传与延迟秒传等待协程（供优雅停机调用）。
func (c *TransferChain) Close() {
	if c == nil {
		return
	}
	if c.bgCancel != nil {
		c.bgCancel()
	}
	c.mu.Lock()
	for _, ctrl := range c.controls {
		if ctrl != nil && ctrl.cancel != nil {
			ctrl.cancel()
		}
	}
	c.controls = make(map[string]*activeTaskControl)
	c.mu.Unlock()
}

// SetUploadPolicy 热更新 115 秒传与分片上传策略（零重启生效）。
func (c *TransferChain) SetUploadPolicy(p domain.Cloud115UploadPolicy) {
	if c == nil {
		return
	}
	norm := p.Normalized()
	c.mu.Lock()
	oldMax := c.policy.MaxUploadTasks
	c.policy = norm
	c.mu.Unlock()
	if oldMax != norm.MaxUploadTasks && c.uploadSem != nil {
		c.uploadSem.SetLimit(norm.MaxUploadTasks)
	}
}

// UploadPolicy 返回当前生效的 115 秒传与上传策略快照。
func (c *TransferChain) UploadPolicy() domain.Cloud115UploadPolicy {
	if c == nil {
		return domain.DefaultCloud115UploadPolicy()
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.policy
}

// ForceUploadNow 唤醒指定等待秒传中的任务，立即进入 115 OSS 分片上传。
func (c *TransferChain) ForceUploadNow(key string) bool {
	if c == nil || strings.TrimSpace(key) == "" {
		return false
	}
	c.mu.RLock()
	ctrl := c.controls[key]
	c.mu.RUnlock()
	if ctrl == nil || ctrl.forceUpload == nil {
		return false
	}
	select {
	case ctrl.forceUpload <- struct{}{}:
		return true
	default:
		return true
	}
}

// CancelTask 取消正在等待或上传中的整理任务（已传分片保留断点续传状态）。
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

// CancelByDownloadHashSilently 按 download_hash 静默取消正在延迟秒传或排队上传的旧任务（用于订阅洗版删旧种或超时清种）。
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
		c.deps.Logger.Info("检测到旧版种子被洗版替换或移除，已静默取消关联的后台延迟秒传/上传任务",
			"download_hash", want,
			"canceled_count", len(targets),
			"keys", strings.Join(keys, ","),
			"reason", strings.TrimSpace(reason),
		)
	}
	return len(targets)
}

func (c *TransferChain) acquireUploadSlot(ctx context.Context) (func(), error) {
	if c.uploadSem == nil {
		return func() {}, nil
	}
	if err := c.uploadSem.Acquire(ctx); err != nil {
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(c.uploadSem.Release)
	}, nil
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

// ActiveTasks 返回当前正在执行、上传或延迟等待秒传的整理任务队列快照（按开始时间与 Key 稳定排序）。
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

// HasActiveDownloadHash 返回指定 download_hash 是否仍有正在执行、延迟等待秒传或后台上传中的活跃任务。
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

// HasActiveSrcPath 返回指定源文件路径是否已在活跃整理/延迟秒传队列中。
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

func (c *TransferChain) trackStart(key string, task TransferTask) {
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
	c.mu.Lock()
	if c.active == nil {
		c.active = make(map[string]ActiveTransferTask)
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
	c.mu.Unlock()
}

// BeginBatchScope 标记多文件批量整理循环正在执行（防止本地跨盘拷贝/秒传衔接间隙过早拆分入库通知）；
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

// HasPendingTransferForGroup 判断当前是否仍有同作品同季或同种子的活跃整理/115 上传任务尚未完成
// （排除长时间休眠的 waiting_rapid 延迟秒传任务，避免阻断已入库批次的通知发送）。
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
		if at.State == "waiting_rapid" {
			continue
		}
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

func (c *TransferChain) registerControl(key string, ctrl *activeTaskControl) {
	c.mu.Lock()
	if c.controls == nil {
		c.controls = make(map[string]*activeTaskControl)
	}
	c.controls[key] = ctrl
	c.mu.Unlock()
}

func (c *TransferChain) trackEnd(key string) {
	c.mu.Lock()
	delete(c.active, key)
	delete(c.controls, key)
	delete(c.asyncPaths, key)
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

// SetStagingPrefixesResolver 注入 STRM 自定义中转目录前缀读取回调，确保整理链与 STRM 生成器共享中转目录判定。
func (c *TransferChain) SetStagingPrefixesResolver(fn func() []string) {
	c.mu.Lock()
	c.deps.StagingPrefixesResolver = fn
	c.mu.Unlock()
}

func (c *TransferChain) resolveStagingPrefixes(taskPrefixes []string) []string {
	if taskPrefixes != nil {
		return taskPrefixes
	}
	c.mu.RLock()
	resolver := c.deps.StagingPrefixesResolver
	c.mu.RUnlock()
	if resolver != nil {
		if resolved := resolver(); resolved != nil {
			return resolved
		}
	}
	return nil
}

// Execute 执行单条整理任务：
// 1. 强制校验 MediaRelPath、目标存储与整理模式，并获取 KeyedMutex(MediaRelPath) 排他锁；
// 2. 根据模式执行「本地整理」、「本地上传 115（5ms 探头写 strm_mediainfo_cache）」或「115 云端先改名(含伴生字幕)后秒移」；
// 3. 严禁对 /BT、/AnimeBT 等中转源路径生成 STRM，且强断言 cloud_path 绝非 HTTP URL；
// 4. 写存量 transferhistory（零改列）+ 写 strm_record(transfer_id, cloud_uploaded=true) 保种安全锁；
// 5. 原子写本地 .strm、触发媒体服局部刷新并广播 EventTransferComplete / EventTransferFailed。
func (c *TransferChain) Execute(ctx context.Context, task TransferTask) (*TransferOutcome, error) {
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

	// 严格按 MediaRelPath 互斥防并发冲突与重复写 STRM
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
	// 轻量去重校验：若同目标路径已在后台延迟秒传/异步上传队列中（未长持 PathMutex），避免覆写活跃状态或重复入队
	c.mu.RLock()
	existingSrc, hasAsync := c.asyncPaths[trackKey]
	existingState := ""
	existingMode := ""
	if hasAsync {
		if cur, ok := c.active[trackKey]; ok {
			existingState = cur.State
			existingMode = cur.Mode
		}
	}
	c.mu.RUnlock()
	if hasAsync {
		unlock()
		if strings.TrimSpace(existingSrc) == strings.TrimSpace(task.SrcPath) {
			actualMode := TransferMode(existingMode)
			if actualMode == "" {
				actualMode, _ = cloudUploadModesForStorage(normalizeCloudStorageName(firstNonEmptyStr(task.StorageSlug, task.DestStorage, "u115")))
			}
			return &TransferOutcome{
				MediaRelPath: rel,
				Status:       true,
				Queued:       true,
				Deduplicated: true,
				QueueKey:     trackKey,
				QueueState:   existingState,
				ActualMode:   actualMode,
			}, nil
		}
		return nil, fmt.Errorf("目标路径 %s 已有进行中的异步上传任务(%s)，跳过重复入队", trackKey, existingState)
	}

	c.trackStart(trackKey, task)
	handedOff := false
	defer func() {
		unlock()
		if !handedOff {
			c.trackEnd(trackKey)
		}
	}()

	outcome := &TransferOutcome{MediaRelPath: rel, DestStorage: firstNonEmptyStr(task.DestStorage, "local")}
	storageSlug := normalizeCloudStorageName(firstNonEmptyStr(task.StorageSlug, task.DestStorage, "u115"))
	if normalizedMode := normalizeCloudTransferMode(task.Mode, storageSlug); normalizedMode != task.Mode {
		task.Mode = normalizedMode
		c.updateActive(trackKey, func(at *ActiveTransferTask) {
			at.Mode = string(normalizedMode)
		})
	}
	transferSource := firstNonEmptyStr(task.TransferSource, "organize")
	proj := c.Projector()
	if destRoot := strings.TrimSpace(task.DestRoot); destRoot != "" {
		isCloudDest := isCloudStorageName(task.DestStorage) ||
			isCloudUploadOrRapidMode(task.Mode) ||
			task.Mode == TransferModeCloud115Move
		if isCloudDest {
			proj.CloudRoot = destRoot
		} else {
			proj.LocalRoot = destRoot
		}
	}

	mediaTitle := rel.Base()
	if task.Media != nil && strings.TrimSpace(task.Media.Title) != "" {
		mediaTitle = strings.TrimSpace(task.Media.Title)
	}
	if c.deps.Logger != nil {
		c.deps.Logger.InfoContext(ctx, fmt.Sprintf("开始整理：%s（%s → %s）", srcBase, formatTransferModeCN(task.Mode, storageSlug), rel.String()),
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
	case TransferModeLocalUpload115, TransferModeLocalRapid115, TransferModeLocalUpload139, TransferModeLocalRapid139:
		cloudPath, cerr := proj.CloudPath(rel)
		if cerr != nil {
			return c.failTask(ctx, task, outcome, cerr, startedAt)
		}
		if isStagingPath(cloudPath, c.resolveStagingPrefixes(task.StagingPrefixes)) {
			return c.failTask(ctx, task, outcome, fmt.Errorf("拒绝将中转目录作为最终整理目标: %s", cloudPath), startedAt)
		}

		// 115 上传覆盖策略校验（never | size | latest | always）与旧文件追踪（洗版/覆写后清理同名旧 fileid 防双份残留）
		var pendingCloudDelete *CloudFileStat
		if ovHelper, ok := c.deps.CloudExec.(CloudOverwriteHelper); ok {
			ovMode := strings.ToLower(strings.TrimSpace(task.OverwriteMode))
			if stat, serr := ovHelper.StatCloudPath(ctx, storageSlug, cloudPath); serr == nil && stat != nil {
				if ovMode != "" {
					skip, skipReason := shouldSkipCloudUploadByOverwriteMode(task.SrcPath, isBlurayDir, stat, ovMode)
					if skip {
						if c.deps.Logger != nil {
							c.deps.Logger.InfoContext(ctx, fmt.Sprintf("%s云端目标已存在，按覆盖策略跳过：%s（%s）", cloudStorageDisplayName(storageSlug), cloudPath, skipReason),
								"src", task.SrcPath, "cloud_path", cloudPath, "overwrite_mode", task.OverwriteMode)
						}
						tid, herr := c.recordHistory(ctx, task, cloudPath, storageSlug, true, "")
						if herr != nil {
							return c.failTask(ctx, task, outcome, herr, startedAt)
						}
						outcome.DestPath = cloudPath
						outcome.DestStorage = storageSlug
						outcome.CloudPath = cloudPath
						outcome.RemoteFileID = stat.RemoteFileID
						outcome.TransferID = tid
						outcome.Skipped = true
						outcome.Status = true
						return outcome, nil
					}
				}
				pendingCloudDelete = stat
				if !isBlurayDir && stat.RemoteFileID != "" {
					task.ReplaceCloudFileID = stat.RemoteFileID
				}
			}
		}
		// 若重新整理的新旧云存储与云路径均一致，补全 ReplaceCloudFileID 并强制覆写 .strm
		// 严格隔离存储域（u115 vs u139），避免跨云同路径时把旧云 file_id 错赋给新云删除
		normTargetCloud := normalizeCloudPathStr(cloudPath)
		for _, old := range task.ReplaceOldTargets {
			if !isCloudStorageName(old.DestStorage) && strings.TrimSpace(old.CloudPath) == "" {
				continue
			}
			oldStorage := normalizeCloudStorageName(old.DestStorage)
			if !isCloudStorageName(oldStorage) {
				oldStorage = "u115"
			}
			if oldStorage != storageSlug {
				continue
			}
			oldCloud := normalizeCloudPathStr(firstNonEmptyStr(old.CloudPath, old.Dest))
			if oldCloud != "" && oldCloud == normTargetCloud {
				if !isBlurayDir && task.ReplaceCloudFileID == "" && strings.TrimSpace(old.RemoteFileID) != "" {
					task.ReplaceCloudFileID = strings.TrimSpace(old.RemoteFileID)
				}
				task.ForceStrmOverwrite = true
				break
			}
		}

		if isBlurayDir {
			if task.AsyncUpload {
				bgCtx, bgCancel := context.WithCancel(context.WithoutCancel(ctx))
				if c.bgCtx != nil {
					go func() {
						select {
						case <-c.bgCtx.Done():
							bgCancel()
						case <-bgCtx.Done():
						}
					}()
				}
				c.registerControl(trackKey, &activeTaskControl{cancel: bgCancel})
				upModeForStorage, _ := cloudUploadModesForStorage(storageSlug)
				c.updateActive(trackKey, func(at *ActiveTransferTask) {
					at.Mode = string(upModeForStorage)
					at.State = "queued"
					at.StageLabel = fmt.Sprintf("已入队，等待后台整理 BDMV 原盘至 %s", cloudStorageDisplayName(storageSlug))
					at.CanCancel = true
				})
				c.mu.Lock()
				if c.asyncPaths == nil {
					c.asyncPaths = make(map[string]string)
				}
				c.asyncPaths[trackKey] = task.SrcPath
				c.mu.Unlock()

				handedOff = true
				go c.runAsyncCloud115BlurayDir(bgCtx, bgCancel, trackKey, task, rel, proj, storageSlug, transferSource, cloudPath, pendingCloudDelete, startedAt)

				outcome.Status = true
				outcome.Queued = true
				outcome.QueueKey = trackKey
				outcome.QueueState = "queued"
				outcome.DestPath = cloudPath
				outcome.DestStorage = storageSlug
				outcome.CloudPath = cloudPath
				outcome.ActualMode = upModeForStorage
				return outcome, nil
			}
			if pendingCloudDelete != nil {
				if ovHelper, ok := c.deps.CloudExec.(CloudOverwriteHelper); ok {
					if derr := ovHelper.DeleteCloudFile(ctx, storageSlug, pendingCloudDelete.RemoteFileID, cloudPath, pendingCloudDelete.IsDir); derr != nil {
						return c.failTask(ctx, task, outcome, fmt.Errorf("覆盖前清理%s旧原盘目录失败: %w", cloudStorageDisplayName(storageSlug), derr), startedAt)
					}
				}
			}
			return c.executeCloud115BlurayDir(ctx, task, rel, proj, storageSlug, transferSource, cloudPath, trackKey, outcome, startedAt)
		}

		// Step A: 本地先 5ms 探测媒体头（不阻塞 115 播放，供 Neo-Warp 0 次 ffprobe 秒开与真实 MediaInfo 洗版）
		var probedInfo *domain.StrmMediaInfo
		if c.deps.Prober != nil && strings.TrimSpace(task.SrcPath) != "" {
			if info, perr := c.deps.Prober.ProbeLocal(ctx, task.SrcPath); perr == nil && info != nil {
				probedInfo = info
			}
		}

		// Step B: 按 Muvyo 同款「115 秒传 / 延迟轮询秒传 / 分片实传」策略执行
		if c.deps.CloudExec == nil {
			return c.failTask(ctx, task, outcome, errors.New("未装配 CloudTransferExecutor"), startedAt)
		}

		policy := c.UploadPolicy()
		if task.NonRapidStrategyOverride != "" {
			policy.NonRapidStrategy = domain.NormalizeNonRapidStrategy(string(task.NonRapidStrategyOverride))
		}
		if isCloudRapidMode(task.Mode) && task.NonRapidStrategyOverride == "" {
			policy.NonRapidStrategy = domain.NonRapidRapidOnly
		}

		fileSize := task.FileSize
		if fileSize <= 0 && strings.TrimSpace(task.SrcPath) != "" {
			if fi, serr := os.Stat(task.SrcPath); serr == nil && !fi.IsDir() {
				fileSize = fi.Size()
			}
		}
		task.FileSize = fileSize

		progressExec, supportsOpts := c.deps.CloudExec.(CloudProgressTransferExecutor)
		shouldDelay := policy.NonRapidStrategy == domain.NonRapidDelayThenUpload &&
			policy.DelayUploadSeconds > 0 &&
			(policy.SmallFileThresholdMB <= 0 || fileSize >= int64(policy.SmallFileThresholdMB)*1024*1024)
		rapidOnly := policy.NonRapidStrategy == domain.NonRapidRapidOnly

		cloudName := cloudStorageDisplayName(storageSlug)
		cloudPrefix := cloudStorageLabelPrefix(storageSlug)
		progressCb := c.makeUploadProgressCallback(trackKey, storageSlug)

		// 支持秒传独立探测时：若配置了延迟上传、仅秒传或前端异步上传，则先同步极速检测秒传！
		if supportsOpts && (policy.CheckInstantUpload || rapidOnly || shouldDelay || task.AsyncUpload) {
			rapidStart := time.Now()
			if c.deps.Logger != nil {
				c.deps.Logger.InfoContext(ctx, fmt.Sprintf("开始校验%s秒传：%s → %s", cloudPrefix, srcBase, cloudPath),
					"src", task.SrcPath, "cloud_path", cloudPath, "storage", storageSlug, "strategy", string(policy.NonRapidStrategy), "size", fileSize)
			}
			probeRes, perr := progressExec.UploadToCloudWithOptions(ctx, storageSlug, task.SrcPath, cloudPath, CloudUploadOptions{
				RapidOnly:  true,
				OnProgress: progressCb,
			})
			if perr != nil {
				return c.failTask(ctx, task, outcome, perr, startedAt)
			}
			// 秒传命中：直接同步落盘完成（mode = rapid_115，旧 fileid 在 finalizeCloud115Upload 中安全删除）
			if probeRes != nil && probeRes.Rapid && !probeRes.NeedUpload {
				return c.finalizeCloud115Upload(ctx, task, rel, proj, storageSlug, transferSource, cloudPath, probedInfo, probeRes, outcome, startedAt, rapidStart)
			}

			// 未命中秒传！按三档方案分流处理
			if rapidOnly {
				if c.deps.Logger != nil {
					c.deps.Logger.WarnContext(ctx, fmt.Sprintf("未命中%s秒传（当前策略：仅允许秒传），已跳过上传：%s", cloudPrefix, srcBase),
						"src", task.SrcPath, "cloud_path", cloudPath, "storage", storageSlug, "size", fileSize, "span_ms", time.Since(rapidStart).Milliseconds())
				}
				return c.failTask(ctx, task, outcome, ErrRapidOnlyMiss, startedAt)
			}

			if shouldDelay || task.AsyncUpload {
				// 移交后台长生命周期协程：立即释放 HTTP 阻塞，并通过 /api/v1/transfer/queue 实时推送进度条/倒计时
				bgCtx, bgCancel := context.WithCancel(context.WithoutCancel(ctx))
				// 若全局管理器停机，联动取消后台任务
				go func() {
					select {
					case <-c.bgCtx.Done():
						bgCancel()
					case <-bgCtx.Done():
					}
				}()
				forceCh := make(chan struct{}, 1)
				c.registerControl(trackKey, &activeTaskControl{
					cancel:      bgCancel,
					forceUpload: forceCh,
				})

				localStrmReady := false
				if shouldDelay && policy.PreUploadLocalStrm {
					strmPath := c.resolveStrmPath(cloudPath, rel, proj)
					if err := writeTempLocalStrm(strmPath, task.SrcPath); err == nil {
						localStrmReady = true
						if c.deps.Refresher != nil {
							mtype := domain.MediaTypeUnknown
							if task.Media != nil {
								mtype = task.Media.Type
							}
							_ = c.deps.Refresher.ScheduleRefresh(ctx, task.ServerName, strmPath, mtype)
						}
						if c.deps.Logger != nil {
							c.deps.Logger.InfoContext(ctx, fmt.Sprintf("等待上传期间已生成本地临时 STRM（可提前播放）：%s", strmPath),
								"strm_path", strmPath, "src", task.SrcPath)
						}
					}
				}

				initState := "queued"
				initLabel := fmt.Sprintf("排队等待上传至%s", cloudName)
				uploadDeadline := time.Time{}
				if shouldDelay {
					initState = "waiting_rapid"
					initLabel = "未命中秒传，等待重试秒传"
					uploadDeadline = time.Now().Add(time.Duration(policy.DelayUploadSeconds) * time.Second)
				}
				upModeForStorage, _ := cloudUploadModesForStorage(storageSlug)
				c.updateActive(trackKey, func(at *ActiveTransferTask) {
					at.Mode = string(upModeForStorage)
					at.State = initState
					at.StageLabel = initLabel
					at.TotalBytes = fileSize
					at.Strategy = string(policy.NonRapidStrategy)
					at.MaxRetries = policy.InstantCheckCount
					at.LocalStrmReady = localStrmReady
					at.CanForceUpload = shouldDelay
					at.CanCancel = true
					if !uploadDeadline.IsZero() {
						at.UploadAt = uploadDeadline.Format("15:04:05")
					}
				})

				if c.deps.Logger != nil {
					if shouldDelay {
						c.deps.Logger.InfoContext(ctx, fmt.Sprintf("未命中%s秒传，已进入延迟秒传队列（等待 %ds，每 %ds 重试秒传，最多 %d 次）：%s",
							cloudPrefix, policy.DelayUploadSeconds, policy.InstantCheckInterval, policy.InstantCheckCount, srcBase),
							"src", task.SrcPath, "cloud_path", cloudPath, "storage", storageSlug, "delay_sec", policy.DelayUploadSeconds,
							"check_interval", policy.InstantCheckInterval, "check_count", policy.InstantCheckCount,
							"local_strm", localStrmReady)
					} else {
						c.deps.Logger.InfoContext(ctx, fmt.Sprintf("未命中%s秒传，已转入后台分片上传队列：%s → %s", cloudPrefix, srcBase, cloudPath),
							"src", task.SrcPath, "cloud_path", cloudPath, "storage", storageSlug, "size", fileSize)
					}
				}

				c.mu.Lock()
				if c.asyncPaths == nil {
					c.asyncPaths = make(map[string]string)
				}
				c.asyncPaths[trackKey] = task.SrcPath
				c.mu.Unlock()

				srcExistedAtEnqueue := false
				if strings.TrimSpace(task.SrcPath) != "" {
					if _, statErr := os.Stat(task.SrcPath); statErr == nil {
						srcExistedAtEnqueue = true
					}
				}
				handedOff = true
				go c.runAsyncCloud115Upload(bgCtx, bgCancel, trackKey, forceCh, shouldDelay, srcExistedAtEnqueue, policy,
					task, rel, proj, storageSlug, transferSource, cloudPath, probedInfo, progressExec, startedAt)

				outcome.Status = true
				outcome.Queued = true
				outcome.QueueKey = trackKey
				outcome.QueueState = initState
				outcome.DestPath = cloudPath
				outcome.DestStorage = storageSlug
				outcome.CloudPath = cloudPath
				outcome.ActualMode = upModeForStorage
				if localStrmReady {
					outcome.StrmPath = c.resolveStrmPath(cloudPath, rel, proj)
				}
				return outcome, nil
			}
		}

		// 同步直传路径（兼容自动整理直接模式或未实现扩展接口的 Mock Executor，旧 fileid 在 finalizeCloud115Upload 原子删除）
		_ = pendingCloudDelete
		uploadStart := time.Now()
		if c.deps.Logger != nil {
			c.deps.Logger.InfoContext(ctx, fmt.Sprintf("开始上传%s：%s → %s", cloudStorageTailLabel(storageSlug), srcBase, cloudPath),
				"src", task.SrcPath, "cloud_path", cloudPath, "storage", storageSlug)
		}
		var (
			upRes *CloudUploadResult
			uerr  error
		)
		if supportsOpts {
			releaseSlot, serr := c.acquireUploadSlot(ctx)
			if serr != nil {
				return c.failTask(ctx, task, outcome, serr, startedAt)
			}
			upRes, uerr = progressExec.UploadToCloudWithOptions(ctx, storageSlug, task.SrcPath, cloudPath, CloudUploadOptions{
				RapidOnly:  false,
				OnProgress: progressCb,
			})
			releaseSlot()
		} else {
			upRes, uerr = c.deps.CloudExec.UploadToCloud(ctx, storageSlug, task.SrcPath, cloudPath)
		}
		if uerr != nil {
			return c.failTask(ctx, task, outcome, uerr, startedAt)
		}
		return c.finalizeCloud115Upload(ctx, task, rel, proj, storageSlug, transferSource, cloudPath, probedInfo, upRes, outcome, startedAt, uploadStart)

	case TransferModeCloud115Move:
		// 115 离线/分享中转目录统一状态机：严禁先对中转源生成 STRM！
		// 严格执行：先云端改名（主文件 + 伴生字幕）-> 后云端秒移至目标目录 -> 写 transferhistory + strm_record(cloud_uploaded=true) -> 原子写 .strm
		cloudPath, cerr := proj.CloudPath(rel)
		if cerr != nil {
			return c.failTask(ctx, task, outcome, cerr, startedAt)
		}
		if isStagingPath(cloudPath, c.resolveStagingPrefixes(task.StagingPrefixes)) {
			return c.failTask(ctx, task, outcome, fmt.Errorf("严禁对中转源路径生成 STRM: %s", cloudPath), startedAt)
		}
		if c.deps.CloudExec == nil {
			return c.failTask(ctx, task, outcome, errors.New("未装配 CloudTransferExecutor"), startedAt)
		}

		targetBaseName := rel.Base()
		targetCloudDir := path.Dir(cloudPath)
		cloudOpStart := time.Now()
		normSrcCloud := normalizeCloudPathStr(task.SrcPath)
		normTargetCloud := normalizeCloudPathStr(cloudPath)
		sameCloudTarget := normSrcCloud != "" && normSrcCloud == normTargetCloud

		// 底线护栏：云端单文件改名移动严禁作用于云端文件夹（防止整季/剧集目录被误改名为 .mkv 并生成假 STRM）
		if !sameCloudTarget && normSrcCloud != "" {
			if ovHelper, ok := c.deps.CloudExec.(CloudOverwriteHelper); ok {
				if srcStat, serr := ovHelper.StatCloudPath(ctx, storageSlug, normSrcCloud); serr == nil && srcStat != nil && srcStat.IsDir {
					return c.failTask(ctx, task, outcome, fmt.Errorf("源云端路径是文件夹，禁止按单文件改名移动: %s", normSrcCloud), startedAt)
				}
			}
		}

		var (
			finalCloudPath = normTargetCloud
			compFailures   []string
			mvRes          = &CloudUploadResult{
				RemoteFileID: task.SrcRemoteFileID,
				PickCode:     task.SrcPickCode,
				CloudPath:    normTargetCloud,
				FileSize:     task.FileSize,
			}
		)
		if sameCloudTarget {
			// 2A 场景或同路径重整理：新旧云路径完全相同，跳过云端改名与移动，直接强制刷新 STRM 与历史
			task.ForceStrmOverwrite = true
			if c.deps.Logger != nil {
				c.deps.Logger.InfoContext(ctx, fmt.Sprintf("云端目标路径未变更，跳过移动并刷新 STRM：%s", finalCloudPath),
					"cloud_path", finalCloudPath, "remote_file_id", task.SrcRemoteFileID)
			}
		} else {
			// Step 1: 先云端改名主视频文件
			if err := c.deps.CloudExec.RenameCloudFile(ctx, storageSlug, task.SrcRemoteFileID, targetBaseName); err != nil {
				return c.failTask(ctx, task, outcome, fmt.Errorf("云端改名主文件失败: %w", err), startedAt)
			}
			// Step 2: 同步云端改名并秒移伴生字幕/NFO 文件（BUG-137：严禁吞错返回纯成功，记录每条失败伴生文件并在主片完成后上抛部分失败）
			for _, comp := range task.CompanionFiles {
				if comp.RemoteFileID == "" || comp.TargetName == "" {
					continue
				}
				if rerr := c.deps.CloudExec.RenameCloudFile(ctx, storageSlug, comp.RemoteFileID, comp.TargetName); rerr != nil {
					compFailures = append(compFailures, fmt.Sprintf("%s(改名失败: %v)", comp.TargetName, rerr))
					if c.deps.Logger != nil {
						c.deps.Logger.WarnContext(ctx, "云端整理伴生文件改名失败",
							"storage", storageSlug, "remote_file_id", comp.RemoteFileID, "target_name", comp.TargetName, "error", rerr.Error())
					}
					continue
				}
				if _, merr := c.deps.CloudExec.MoveCloudFile(ctx, storageSlug, comp.RemoteFileID, targetCloudDir); merr != nil {
					compFailures = append(compFailures, fmt.Sprintf("%s(移动失败: %v)", comp.TargetName, merr))
					if c.deps.Logger != nil {
						c.deps.Logger.WarnContext(ctx, "云端整理伴生文件移动失败",
							"storage", storageSlug, "remote_file_id", comp.RemoteFileID, "target_dir", targetCloudDir, "error", merr.Error())
					}
				}
			}
			// Step 3: 后执行云端秒移至最终媒体库目录
			moved, merr := c.deps.CloudExec.MoveCloudFile(ctx, storageSlug, task.SrcRemoteFileID, targetCloudDir)
			if merr != nil {
				return c.failTask(ctx, task, outcome, fmt.Errorf("云端秒移主文件失败: %w", merr), startedAt)
			}
			if moved != nil {
				mvRes = moved
			}
			finalCloudPath = firstNonEmptyStr(mvRes.CloudPath, cloudPath)
		}
		if err := domain.AssertNotHTTPURL(finalCloudPath); err != nil {
			return c.failTask(ctx, task, outcome, err, startedAt)
		}
		resolvedSize := maxInt64(mvRes.FileSize, task.FileSize)
		if resolvedSize <= 0 {
			if ovHelper, ok := c.deps.CloudExec.(CloudOverwriteHelper); ok {
				if stat, serr := ovHelper.StatCloudPath(ctx, storageSlug, finalCloudPath); serr == nil && stat != nil && stat.Size > 0 {
					resolvedSize = stat.Size
				}
			}
		}
		if resolvedSize > 0 {
			task.FileSize = resolvedSize
		}
		if c.deps.Logger != nil && !sameCloudTarget {
			c.deps.Logger.InfoContext(ctx, fmt.Sprintf("云端改名并移动完成：%s → %s", srcBase, finalCloudPath),
				"cloud_path", finalCloudPath,
				"pick_code", firstNonEmptyStr(mvRes.PickCode, task.SrcPickCode),
				"companions", len(task.CompanionFiles),
				"companion_errors", len(compFailures),
				"file_size", resolvedSize,
				"span_ms", time.Since(cloudOpStart).Milliseconds(),
			)
		}

		outcome.DestPath = finalCloudPath
		outcome.CloudPath = finalCloudPath
		outcome.PickCode = firstNonEmptyStr(mvRes.PickCode, task.SrcPickCode)
		outcome.RemoteFileID = firstNonEmptyStr(mvRes.RemoteFileID, task.SrcRemoteFileID)
		outcome.CloudUploaded = true
		outcome.CompanionErrors = compFailures

		compErrMsg := ""
		if len(compFailures) > 0 {
			compErrMsg = fmt.Sprintf("主视频已整理至 %s，但 %d 个伴生文件整理失败: %s", finalCloudPath, len(compFailures), strings.Join(compFailures, "; "))
		}
		tid, herr := c.recordHistory(ctx, task, finalCloudPath, storageSlug, len(compFailures) == 0, compErrMsg)
		if herr != nil {
			return c.failTask(ctx, task, outcome, herr, startedAt)
		}
		outcome.TransferID = tid
		c.deleteReplacedHistoryIDs(ctx, task.ReplaceLogIDs, tid)

		strmPath := c.resolveStrmPath(finalCloudPath, rel, proj)
		rec := &domain.StrmRecord{
			StrmPath:      strmPath,
			MediaRelPath:  rel.String(),
			StorageSlug:   storageSlug,
			RemoteFileID:  outcome.RemoteFileID,
			PickCode:      outcome.PickCode,
			CloudPath:     finalCloudPath,
			FileSize:      resolvedSize,
			SHA1:          mvRes.SHA1,
			Source:        transferSource,
			TransferID:    &tid,
			CloudUploaded: true,
			UpdatedAt:     time.Now().UTC(),
		}
		if c.deps.StrmStore != nil {
			if err := c.deps.StrmStore.UpsertStrmRecord(ctx, rec); err != nil {
				return c.failTask(ctx, task, outcome, err, startedAt)
			}
		}
		if c.deps.StrmWriter != nil {
			if err := c.writeAtomicStrm(ctx, strmPath, rec, task.ForceStrmOverwrite); err != nil {
				return c.failTask(ctx, task, outcome, err, startedAt)
			}
			if c.deps.Logger != nil {
				c.deps.Logger.InfoContext(ctx, fmt.Sprintf("已生成 STRM：%s", strmPath),
					"strm_path", strmPath, "cloud_path", finalCloudPath, "pick_code", outcome.PickCode, "transfer_id", tid)
			}
		}
		outcome.StrmPath = strmPath
		c.cleanupReplacedOldTargets(ctx, task, proj, storageSlug, finalCloudPath, finalCloudPath, outcome.RemoteFileID, strmPath)
		if len(compFailures) > 0 {
			outcome.Status = false
			outcome.Error = compErrMsg
			c.publishFailure(ctx, task, tid, compErrMsg)
			return outcome, errors.New(compErrMsg)
		}
		outcome.Status = true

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
		var compFailures []string
		if c.deps.LocalExec != nil && !sameLocalDest {
			// BDMV 原盘整目录覆盖前安全清理旧目标目录，防止新旧版本的 m2ts/mpls 混杂导致播放异常
			if isBlurayDir && !sameLocalPath(task.SrcPath, destPath) {
				if dstSt, serr := os.Stat(destPath); serr == nil && dstSt.IsDir() {
					if isSafeToCleanBlurayDest(destPath, proj.LocalRoot) {
						if rerr := os.RemoveAll(destPath); rerr != nil {
							return c.failTask(ctx, task, outcome, fmt.Errorf("覆盖前清理旧 BDMV 目录失败: %w", rerr), startedAt)
						}
					}
				}
			}
			requestedMode := task.Mode
			if awareExec, ok := c.deps.LocalExec.(LocalTransferModeAwareExecutor); ok {
				actualMode, fallbackWarn, err := awareExec.TransferLocalWithOutcome(ctx, task.SrcPath, destPath, task.Mode)
				if err != nil {
					return c.failTask(ctx, task, outcome, err, startedAt)
				}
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
		if c.deps.Prober != nil && c.deps.StrmStore != nil {
			probeTarget := destPath
			if isBlurayDir {
				probeTarget = FindBlurayMainStreamFile(destPath)
			}
			if strings.TrimSpace(probeTarget) != "" {
				if info, perr := c.deps.Prober.ProbeLocal(ctx, probeTarget); perr == nil && info != nil {
					info.StorageSlug = "local"
					info.MediaKey = rel.String()
					info.MediaRelPath = rel.String()
					info.ProbedSource = "local_ingest"
					info.ProbeStatus = "ready"
					info.UpdatedAt = time.Now().UTC()
					if c.deps.StrmStore.UpsertStrmMediaInfo(ctx, info) == nil {
						outcome.MediaProbed = true
					}
				}
			}
		}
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
		c.cleanupReplacedOldTargets(ctx, task, proj, storageSlug, destPath, "", "", "")
		if len(compFailures) > 0 {
			outcome.Status = false
			outcome.Error = compErrMsg
			c.publishFailure(ctx, task, tid, compErrMsg)
			return outcome, errors.New(compErrMsg)
		}
		outcome.Status = true
	}

	// 触发媒体服精准局部刷新（Emby 30s 防抖 / Plex 最长前缀）
	if c.deps.Refresher != nil {
		refreshTarget := firstNonEmptyStr(outcome.StrmPath, outcome.DestPath)
		mtype := domain.MediaTypeUnknown
		if task.Media != nil {
			mtype = task.Media.Type
		}
		if err := c.deps.Refresher.ScheduleRefresh(ctx, task.ServerName, refreshTarget, mtype); err == nil && c.deps.Logger != nil {
			c.deps.Logger.InfoContext(ctx, fmt.Sprintf("已提交媒体库局部刷新：%s", refreshTarget),
				"target", refreshTarget, "transfer_id", outcome.TransferID)
		}
	}

	if c.deps.Logger != nil {
		c.deps.Logger.InfoContext(ctx, fmt.Sprintf("整理入库完成：%s → %s", mediaTitle, outcome.DestPath),
			"title", mediaTitle,
			"mode", string(task.Mode),
			"src", task.SrcPath,
			"dest", outcome.DestPath,
			"strm_path", outcome.StrmPath,
			"pick_code", outcome.PickCode,
			"transfer_id", outcome.TransferID,
			"media_probed", outcome.MediaProbed,
			"span_ms", time.Since(startedAt).Milliseconds(),
		)
	}

	// 广播整理完成事件（供订阅链全通道自动回消缺集与释放占坑租约）
	if c.deps.Events != nil {
		payload := buildTransferCompletePayload(task, outcome, rel)
		c.deps.Events.Publish(ctx, domain.EventTransferComplete, payload)
		if outcome.CloudUploaded {
			c.deps.Events.Publish(ctx, domain.EventCloudUploaded, payload)
		}
	}
	return outcome, nil
}

func buildTransferCompletePayload(task TransferTask, outcome *TransferOutcome, rel domain.MediaRelPath) TransferCompleteEventPayload {
	var (
		destPath, cloudPath, strmPath string
		transferID                    int64
		cloudUploaded, skipped        bool
	)
	if outcome != nil {
		transferID = outcome.TransferID
		destPath = outcome.DestPath
		cloudPath = outcome.CloudPath
		strmPath = outcome.StrmPath
		cloudUploaded = outcome.CloudUploaded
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
		CloudPath:      cloudPath,
		StrmPath:       strmPath,
		CloudUploaded:  cloudUploaded,
		Skipped:        skipped,
		FileSize:       fileSize,
		TotalSize:      fileSize,
		ResourceTerm:   resTerm,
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

// RecordBlockedFailure 记录前置护栏拦截的整理失败历史（status=0）并广播失败事件，不执行任何文件迁移、上传或 STRM 写入。
func (c *TransferChain) RecordBlockedFailure(ctx context.Context, task TransferTask, reason string) int64 {
	if c == nil {
		return 0
	}
	msg := strings.TrimSpace(reason)
	if msg == "" {
		msg = "元数据识别失败或超时，已阻止未识别文件名入库"
	}
	destStorage := firstNonEmptyStr(task.DestStorage, "local")
	if isCloudStorageName(destStorage) {
		task.Mode = normalizeCloudTransferMode(task.Mode, destStorage)
	}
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

func cloudStorageDisplayName(storage string) string {
	switch normalizeCloudStorageName(storage) {
	case "u139":
		return "移动云盘"
	default:
		return "115"
	}
}

func cloudStorageLeadLabel(storage string) string {
	if normalizeCloudStorageName(storage) == "u139" {
		return "移动云盘"
	}
	return "115 "
}

func cloudStorageTailLabel(storage string) string {
	if normalizeCloudStorageName(storage) == "u139" {
		return "移动云盘"
	}
	return " 115"
}

func cloudStorageLabelPrefix(storage string) string {
	if normalizeCloudStorageName(storage) == "u139" {
		return "移动云盘"
	}
	return " 115 "
}

func formatTransferModeCN(mode TransferMode, storage ...string) string {
	s := ""
	if len(storage) > 0 {
		s = storage[0]
	}
	is139 := normalizeCloudStorageName(s) == "u139"
	switch mode {
	case TransferModeLocalLink:
		return "硬链接"
	case TransferModeLocalSoftlink:
		return "软链接"
	case TransferModeLocalMove:
		return "移动"
	case TransferModeLocalCopy:
		return "复制"
	case TransferModeLocalRapid139:
		return "移动云盘秒传"
	case TransferModeLocalUpload139:
		return "移动云盘上传"
	case TransferModeLocalRapid115:
		if is139 {
			return "移动云盘秒传"
		}
		return "115 秒传"
	case TransferModeLocalUpload115:
		if is139 {
			return "移动云盘上传"
		}
		return "115 上传"
	case TransferModeCloud115Move:
		if is139 {
			return "移动云盘整理"
		}
		return "115 云端整理"
	default:
		return string(mode)
	}
}

func (c *TransferChain) makeUploadProgressCallback(trackKey, storageSlug string) func(UploadProgressSnapshot) {
	is139 := normalizeCloudStorageName(storageSlug) == "u139"
	upMode, rapidMode := cloudUploadModesForStorage(storageSlug)
	cloudName := cloudStorageDisplayName(storageSlug)
	return func(ev UploadProgressSnapshot) {
		c.updateActive(trackKey, func(at *ActiveTransferTask) {
			switch ev.Stage {
			case "hashing":
				at.State = "hashing"
				if is139 {
					at.StageLabel = "计算 SHA256 摘要"
				} else {
					at.StageLabel = "计算 SHA1 摘要"
				}
			case "rapid_checking":
				at.State = "rapid_checking"
				if is139 {
					at.StageLabel = "校验移动云盘秒传"
				} else {
					at.StageLabel = "校验 115 秒传"
				}
			case "rapid_hit":
				at.State = "completing"
				if is139 {
					at.StageLabel = "移动云盘秒传命中"
				} else {
					at.StageLabel = "115 秒传命中"
				}
				at.IsRapid = true
				at.Mode = string(rapidMode)
			case "uploading":
				at.State = "uploading"
				if is139 {
					at.StageLabel = "正在上传至" + cloudName
				} else {
					at.StageLabel = "正在上传至 115"
				}
				at.Mode = string(upMode)
				at.CanForceUpload = false
			case "completing":
				at.State = "completing"
				at.StageLabel = "合并分片与生成 STRM"
				at.CanForceUpload = false
			}
			if ev.TotalBytes > 0 {
				at.TotalBytes = ev.TotalBytes
			}
			at.UploadedBytes = ev.UploadedBytes
			at.Progress = ev.Percent
			at.SpeedBPS = ev.SpeedBytesPerSec
			at.ETASeconds = ev.ETASeconds
			if ev.PartNumber > 0 {
				at.PartNum = ev.PartNumber
			}
			if ev.TotalParts > 0 {
				at.TotalParts = ev.TotalParts
			}
		})
	}
}

func (c *TransferChain) finalizeCloud115Upload(
	ctx context.Context,
	task TransferTask,
	rel domain.MediaRelPath,
	proj domain.PathProjector,
	storageSlug, transferSource, cloudPath string,
	probedInfo *domain.StrmMediaInfo,
	upRes *CloudUploadResult,
	outcome *TransferOutcome,
	startedAt, uploadStart time.Time,
) (*TransferOutcome, error) {
	finalCloudPath := firstNonEmptyStr(upRes.CloudPath, cloudPath)
	if err := domain.AssertNotHTTPURL(finalCloudPath); err != nil {
		return c.failTask(ctx, task, outcome, err, startedAt)
	}

	actualMode, rapidModeForStorage := cloudUploadModesForStorage(storageSlug)
	if upRes.Rapid {
		actualMode = rapidModeForStorage
	}
	task.Mode = actualMode

	srcBase := filepath.Base(strings.TrimSpace(task.SrcPath))
	if srcBase == "" || srcBase == "." {
		srcBase = rel.Base()
	}
	mediaTitle := rel.Base()
	if task.Media != nil && strings.TrimSpace(task.Media.Title) != "" {
		mediaTitle = strings.TrimSpace(task.Media.Title)
	}

	cloudLead := cloudStorageLeadLabel(storageSlug)
	cloudMid := cloudStorageLabelPrefix(storageSlug)
	if c.deps.Logger != nil {
		if upRes.Rapid {
			c.deps.Logger.InfoContext(ctx, fmt.Sprintf("%s秒传命中：%s → %s", cloudLead, srcBase, finalCloudPath),
				"mode", string(actualMode),
				"storage", storageSlug,
				"rapid", true,
				"cloud_path", finalCloudPath,
				"pick_code", upRes.PickCode,
				"file_id", upRes.RemoteFileID,
				"size", upRes.FileSize,
				"span_ms", time.Since(uploadStart).Milliseconds(),
			)
		} else {
			c.deps.Logger.InfoContext(ctx, fmt.Sprintf("%s分片上传完成：%s → %s", cloudLead, srcBase, finalCloudPath),
				"mode", string(actualMode),
				"storage", storageSlug,
				"rapid", false,
				"cloud_path", finalCloudPath,
				"pick_code", upRes.PickCode,
				"file_id", upRes.RemoteFileID,
				"size", upRes.FileSize,
				"span_ms", time.Since(uploadStart).Milliseconds(),
			)
		}
	}

	outcome.DestPath = finalCloudPath
	outcome.DestStorage = storageSlug
	outcome.CloudPath = finalCloudPath
	outcome.PickCode = upRes.PickCode
	outcome.RemoteFileID = upRes.RemoteFileID
	outcome.CloudUploaded = true
	outcome.Rapid = upRes.Rapid
	outcome.ActualMode = actualMode

	// 新版本成功落盘并拿到新 fileid 后，原子删除被覆盖的云端同名旧 fileid（避免云端同目录残留同名双文件）
	if task.ReplaceCloudFileID != "" && upRes.RemoteFileID != "" && upRes.RemoteFileID != task.ReplaceCloudFileID {
		if ovHelper, ok := c.deps.CloudExec.(CloudOverwriteHelper); ok {
			if derr := ovHelper.DeleteCloudFile(ctx, storageSlug, task.ReplaceCloudFileID, finalCloudPath, false); derr != nil && c.deps.Logger != nil {
				c.deps.Logger.WarnContext(ctx, fmt.Sprintf("清理%s被覆盖同名旧文件失败", cloudMid),
					"old_file_id", task.ReplaceCloudFileID, "new_file_id", upRes.RemoteFileID, "cloud_path", finalCloudPath, "error", derr.Error())
			} else if cacheDel, ok := c.deps.StrmStore.(CloudFileCacheDeleter); ok {
				_ = cacheDel.DeleteCloudFileCache(ctx, storageSlug, task.ReplaceCloudFileID)
			}
		}
	}

	// Step C: 写入 strm_mediainfo_cache
	if probedInfo != nil && c.deps.StrmStore != nil {
		probedInfo.StorageSlug = storageSlug
		mediaKey := strings.TrimSpace(upRes.PickCode)
		if mediaKey == "" && strings.TrimSpace(upRes.RemoteFileID) != "" {
			mediaKey = "file:" + strings.TrimSpace(upRes.RemoteFileID)
		}
		if mediaKey == "" {
			mediaKey = finalCloudPath
		}
		probedInfo.MediaKey = mediaKey
		probedInfo.MediaRelPath = rel.String()
		probedInfo.PickCode = upRes.PickCode
		if upRes.FileSize > 0 {
			probedInfo.FileSize = upRes.FileSize
		}
		probedInfo.ProbedSource = "local_ingest"
		probedInfo.ProbeStatus = "ready"
		probedInfo.UpdatedAt = time.Now().UTC()
		if err := c.deps.StrmStore.UpsertStrmMediaInfo(ctx, probedInfo); err == nil {
			outcome.MediaProbed = true
		}
	}

	// Step D: 写存量 transferhistory（精确区分 rapid_115 与 upload_115）并清理重新整理旧 ID
	tid, herr := c.recordHistory(ctx, task, finalCloudPath, storageSlug, true, "")
	if herr != nil {
		return c.failTask(ctx, task, outcome, herr, startedAt)
	}
	outcome.TransferID = tid
	c.deleteReplacedHistoryIDs(ctx, task.ReplaceLogIDs, tid)

	// Step E: 写 strm_record(transfer_id, cloud_uploaded=true) 并原子落盘最终 115 云盘 .strm（覆盖任何临时本地 STRM）
	strmPath := c.resolveStrmPath(finalCloudPath, rel, proj)
	rec := &domain.StrmRecord{
		StrmPath:      strmPath,
		MediaRelPath:  rel.String(),
		StorageSlug:   storageSlug,
		RemoteFileID:  upRes.RemoteFileID,
		PickCode:      upRes.PickCode,
		CloudPath:     finalCloudPath,
		FileSize:      maxInt64(upRes.FileSize, task.FileSize),
		SHA1:          upRes.SHA1,
		Source:        transferSource,
		TransferID:    &tid,
		CloudUploaded: true,
		UpdatedAt:     time.Now().UTC(),
	}
	if c.deps.StrmStore != nil {
		if err := c.deps.StrmStore.UpsertStrmRecord(ctx, rec); err != nil {
			return c.failTask(ctx, task, outcome, err, startedAt)
		}
	}
	if c.deps.StrmWriter != nil && !isStagingPath(finalCloudPath, c.resolveStagingPrefixes(task.StagingPrefixes)) {
		if err := c.writeAtomicStrm(ctx, strmPath, rec, task.ForceStrmOverwrite); err != nil {
			return c.failTask(ctx, task, outcome, err, startedAt)
		}
		if c.deps.Logger != nil {
			c.deps.Logger.InfoContext(ctx, fmt.Sprintf("已生成 STRM：%s", strmPath),
				"strm_path", strmPath, "cloud_path", finalCloudPath, "pick_code", upRes.PickCode, "transfer_id", tid)
		}
		// 本地上传 115 时免费将同目录外挂字幕硬链（跨盘自动复制）至 .strm 同级目录，Emby/Infuse 本地秒加载免走 115 接口
		followSubs := true
		if c.deps.StrmFollowSubtitles != nil {
			followSubs = c.deps.StrmFollowSubtitles()
		}
		if followSubs && c.deps.LocalExec != nil && len(task.CompanionFiles) > 0 && strings.EqualFold(firstNonEmptyStr(task.SrcStorage, "local"), "local") {
			strmDir := filepath.Dir(strmPath)
			syncedSubs := 0
			for _, comp := range task.CompanionFiles {
				if strings.TrimSpace(comp.SrcPath) == "" || strings.TrimSpace(comp.TargetName) == "" {
					continue
				}
				if !isLocalSubtitleExt(filepath.Ext(comp.SrcPath)) {
					continue
				}
				compDest := filepath.Join(strmDir, filepath.Base(comp.TargetName))
				if cerr := c.deps.LocalExec.TransferLocal(ctx, comp.SrcPath, compDest, TransferModeLocalLink); cerr != nil {
					if c.deps.Logger != nil {
						c.deps.Logger.WarnContext(ctx, "同步外挂字幕至 STRM 目录失败",
							"src", comp.SrcPath, "dest", compDest, "error", cerr.Error())
					}
					continue
				}
				syncedSubs++
			}
			if syncedSubs > 0 && c.deps.Logger != nil {
				c.deps.Logger.InfoContext(ctx, fmt.Sprintf("已同步 %d 个本地外挂字幕至 STRM 同目录：%s", syncedSubs, strmDir),
					"strm_dir", strmDir, "count", syncedSubs)
			}
		}
	}
	outcome.StrmPath = strmPath
	outcome.Status = true
	c.cleanupReplacedOldTargets(ctx, task, proj, storageSlug, finalCloudPath, finalCloudPath, outcome.RemoteFileID, strmPath)
	c.cleanupMovedLocalSource(ctx, task, proj, strmPath)

	// 触发媒体服精准局部刷新
	if c.deps.Refresher != nil {
		refreshTarget := firstNonEmptyStr(outcome.StrmPath, outcome.DestPath)
		mtype := domain.MediaTypeUnknown
		if task.Media != nil {
			mtype = task.Media.Type
		}
		if err := c.deps.Refresher.ScheduleRefresh(ctx, task.ServerName, refreshTarget, mtype); err == nil && c.deps.Logger != nil {
			c.deps.Logger.InfoContext(ctx, fmt.Sprintf("已提交媒体库局部刷新：%s", refreshTarget),
				"target", refreshTarget, "transfer_id", outcome.TransferID)
		}
	}

	if c.deps.Logger != nil {
		c.deps.Logger.InfoContext(ctx, fmt.Sprintf("整理入库完成（%s）：%s → %s", formatTransferModeCN(actualMode, storageSlug), mediaTitle, outcome.DestPath),
			"title", mediaTitle,
			"mode", string(actualMode),
			"rapid", upRes.Rapid,
			"src", task.SrcPath,
			"dest", outcome.DestPath,
			"strm_path", outcome.StrmPath,
			"pick_code", outcome.PickCode,
			"transfer_id", outcome.TransferID,
			"media_probed", outcome.MediaProbed,
			"span_ms", time.Since(startedAt).Milliseconds(),
		)
	}

	if c.deps.Events != nil {
		payload := buildTransferCompletePayload(task, outcome, rel)
		c.deps.Events.Publish(ctx, domain.EventTransferComplete, payload)
		c.deps.Events.Publish(ctx, domain.EventCloudUploaded, payload)
	}
	return outcome, nil
}

func (c *TransferChain) runAsyncCloud115Upload(
	bgCtx context.Context,
	bgCancel context.CancelFunc,
	trackKey string,
	forceCh <-chan struct{},
	shouldDelay bool,
	srcExistedAtEnqueue bool,
	policy domain.Cloud115UploadPolicy,
	task TransferTask,
	rel domain.MediaRelPath,
	proj domain.PathProjector,
	storageSlug, transferSource, cloudPath string,
	probedInfo *domain.StrmMediaInfo,
	progressExec CloudProgressTransferExecutor,
	startedAt time.Time,
) {
	var (
		finalOutcome *TransferOutcome
		finalErr     error
	)
	defer func() {
		bgCancel()
		c.trackEnd(trackKey)
		if task.OnAsyncComplete != nil {
			cbCtx, cbCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cbCancel()
			task.OnAsyncComplete(cbCtx, finalOutcome, finalErr)
		}
	}()

	outcome := &TransferOutcome{MediaRelPath: rel, DestStorage: storageSlug}
	cloudName := cloudStorageDisplayName(storageSlug)
	cloudPrefix := cloudStorageLabelPrefix(storageSlug)

	recordUserCanceled := func(reason string) {
		isShutdown := c.bgCtx != nil && c.bgCtx.Err() != nil
		if isShutdown {
			// 服务优雅停机/热更新重启时不写假失败历史，亦不提前贴「已整理」标签，重启后由自动整理巡检自动接管续跑
			finalErr = context.Canceled
			return
		}
		c.mu.RLock()
		ctrl := c.controls[trackKey]
		c.mu.RUnlock()
		if ctrl != nil && ctrl.silentCancel.Load() {
			// 洗版删旧种或源文件已被替换移除触发的静默取消：不写假失败历史、不推失败告警通知
			finalErr = context.Canceled
			return
		}
		cancelErr := errors.New(reason)
		histCtx, histCancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer histCancel()
		finalOutcome, finalErr = c.failTask(histCtx, task, outcome, cancelErr, startedAt)
	}

	srcBase := filepath.Base(strings.TrimSpace(task.SrcPath))
	if srcBase == "" || srcBase == "." {
		srcBase = rel.Base()
	}
	progressCb := c.makeUploadProgressCallback(trackKey, storageSlug)

	// 1. 延迟等待期（不持有 PathMutex 与上传槽位）：按间隔定期轮询秒传，期间命中秒传立即完成；支持随时 ForceUploadNow 跳出等待或 CancelTask 取消
	if shouldDelay {
		deadline := time.Now().Add(time.Duration(policy.DelayUploadSeconds) * time.Second)
		checkInterval := time.Duration(policy.InstantCheckInterval) * time.Second
		if checkInterval <= 0 {
			checkInterval = 5 * time.Minute
		}
		maxChecks := policy.InstantCheckCount
		checksDone := 0

		for {
			now := time.Now()
			if !now.Before(deadline) {
				break
			}
			waitDur := time.Until(deadline)
			willCheckRapid := maxChecks > 0 && checksDone < maxChecks
			if willCheckRapid && checkInterval < waitDur {
				waitDur = checkInterval
			}
			nextWake := now.Add(waitDur)
			c.updateActive(trackKey, func(at *ActiveTransferTask) {
				at.State = "waiting_rapid"
				at.StageLabel = fmt.Sprintf("等待重试秒传 (%d/%d)", checksDone, maxChecks)
				at.RetryCount = checksDone
				at.MaxRetries = maxChecks
				at.UploadAt = deadline.Format("15:04:05")
				if willCheckRapid {
					at.NextRetryAt = nextWake.Format("15:04:05")
				} else {
					at.NextRetryAt = ""
				}
				at.CanForceUpload = true
				at.CanCancel = true
			})

			timer := time.NewTimer(waitDur)
			forced := false
			select {
			case <-bgCtx.Done():
				timer.Stop()
				if c.deps.Logger != nil {
					c.deps.Logger.WarnContext(bgCtx, fmt.Sprintf("已取消延迟秒传等待任务：%s", srcBase), "src", task.SrcPath, "rel_path", rel.String())
				}
				recordUserCanceled("用户已取消延迟秒传等待任务")
				return
			case <-forceCh:
				timer.Stop()
				forced = true
				if c.deps.Logger != nil {
					c.deps.Logger.InfoContext(bgCtx, fmt.Sprintf("用户手动触发立即上传，跳过剩余延迟等待：%s", srcBase), "src", task.SrcPath)
				}
			case <-timer.C:
			}
			if forced {
				break
			}
			if willCheckRapid && time.Now().Before(deadline) {
				if srcExistedAtEnqueue && strings.TrimSpace(task.SrcPath) != "" {
					if _, statErr := os.Stat(task.SrcPath); errors.Is(statErr, os.ErrNotExist) {
						if c.deps.Logger != nil {
							c.deps.Logger.InfoContext(bgCtx, fmt.Sprintf("本地源文件已在延迟等待期间被移除（洗版删旧种或手动删除），自动终止过期延迟秒传任务：%s", srcBase),
								"src", task.SrcPath, "download_hash", task.DownloadHash)
						}
						finalErr = context.Canceled
						return
					}
				}
				checksDone++
				c.updateActive(trackKey, func(at *ActiveTransferTask) {
					at.State = "rapid_checking"
					at.StageLabel = fmt.Sprintf("第 %d/%d 次重试秒传", checksDone, maxChecks)
					at.RetryCount = checksDone
				})
				probeStart := time.Now()
				pathUnlock, lerr := c.deps.PathMutex.Acquire(bgCtx, rel)
				if lerr != nil {
					recordUserCanceled("用户已取消延迟秒传等待任务")
					return
				}
				res, perr := progressExec.UploadToCloudWithOptions(bgCtx, storageSlug, task.SrcPath, cloudPath, CloudUploadOptions{
					RapidOnly:  true,
					OnProgress: progressCb,
				})
				if perr == nil && res != nil && res.Rapid && !res.NeedUpload {
					finalOutcome, finalErr = c.finalizeCloud115Upload(bgCtx, task, rel, proj, storageSlug, transferSource, cloudPath, probedInfo, res, outcome, startedAt, probeStart)
					pathUnlock()
					return
				}
				pathUnlock()
				if c.deps.Logger != nil {
					c.deps.Logger.InfoContext(bgCtx, fmt.Sprintf("第 %d/%d 次重试%s秒传仍未命中：%s", checksDone, maxChecks, cloudPrefix, srcBase),
						"src", task.SrcPath, "storage", storageSlug, "checks_done", checksDone, "max_checks", maxChecks)
				}
			}
		}
	}

	// 延迟等待结束后准备实传前再做一次源文件存在性检查：若入队时文件存在但在等待期间已被洗版删旧种或人工清理，立即静默止损，避免无效 4 次重试与误报失败通知
	if shouldDelay && srcExistedAtEnqueue && strings.TrimSpace(task.SrcPath) != "" {
		if _, statErr := os.Stat(task.SrcPath); errors.Is(statErr, os.ErrNotExist) {
			if c.deps.Logger != nil {
				c.deps.Logger.InfoContext(bgCtx, fmt.Sprintf("本地源文件已在延迟等待期间被移除（洗版删旧种或手动删除），跳过过期实传：%s", srcBase),
					"src", task.SrcPath, "download_hash", task.DownloadHash)
			}
			finalErr = context.Canceled
			return
		}
	}

	// 2. 进入并发上传信号量控制 + 自动重试实传（分片断点续传，每次尝试内短持上传槽位与路径锁，重试休眠期立即释放槽位）
	maxAttempts := 1 + policy.UploadRetryCount
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	retryWait := time.Duration(policy.UploadRetryInterval) * time.Second
	if retryWait <= 0 {
		retryWait = 60 * time.Second
	}

	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if bgCtx.Err() != nil {
			if c.deps.Logger != nil {
				c.deps.Logger.WarnContext(bgCtx, fmt.Sprintf("已取消%s分片上传任务（已传分片已保留续传）：%s", cloudName, srcBase), "src", task.SrcPath)
			}
			recordUserCanceled(fmt.Sprintf("用户已取消%s分片上传任务", cloudName))
			return
		}

		c.updateActive(trackKey, func(at *ActiveTransferTask) {
			at.State = "queued"
			if attempt == 1 {
				at.StageLabel = "排队等待上传槽位"
			} else {
				at.StageLabel = fmt.Sprintf("排队等待第 %d 次重试上传槽位", attempt)
			}
			at.CanForceUpload = false
			at.CanCancel = true
			at.NextRetryAt = ""
		})
		releaseSlot, serr := c.acquireUploadSlot(bgCtx)
		if serr != nil {
			if c.deps.Logger != nil {
				c.deps.Logger.WarnContext(bgCtx, fmt.Sprintf("上传任务排队期间已取消：%s", srcBase), "src", task.SrcPath)
			}
			recordUserCanceled(fmt.Sprintf("用户已取消%s排队上传任务", cloudName))
			return
		}
		pathUnlock, lerr := c.deps.PathMutex.Acquire(bgCtx, rel)
		if lerr != nil {
			releaseSlot()
			recordUserCanceled(fmt.Sprintf("用户已取消%s排队上传任务", cloudName))
			return
		}

		uploadStart := time.Now()
		if c.deps.Logger != nil {
			c.deps.Logger.InfoContext(bgCtx, fmt.Sprintf("开始%s分片上传（第 %d/%d 次）：%s → %s", cloudName, attempt, maxAttempts, srcBase, cloudPath),
				"src", task.SrcPath, "cloud_path", cloudPath, "storage", storageSlug, "attempt", attempt, "max_attempts", maxAttempts)
		}
		c.updateActive(trackKey, func(at *ActiveTransferTask) {
			at.State = "uploading"
			if normalizeCloudStorageName(storageSlug) == "u139" {
				at.StageLabel = "正在上传至移动云盘"
			} else {
				at.StageLabel = "正在上传至 115"
			}
			at.RetryCount = attempt - 1
			at.MaxRetries = policy.UploadRetryCount
			at.CanForceUpload = false
			at.CanCancel = true
		})

		upRes, uerr := progressExec.UploadToCloudWithOptions(bgCtx, storageSlug, task.SrcPath, cloudPath, CloudUploadOptions{
			RapidOnly:  false,
			OnProgress: progressCb,
		})
		// 单次上传结束立即归还上传并发槽位，确保后续落盘或重试退避休眠绝不霸占槽位
		releaseSlot()
		if uerr == nil && upRes != nil {
			finalOutcome, finalErr = c.finalizeCloud115Upload(bgCtx, task, rel, proj, storageSlug, transferSource, cloudPath, probedInfo, upRes, outcome, startedAt, uploadStart)
			pathUnlock()
			return
		}
		pathUnlock()

		if errors.Is(uerr, context.Canceled) || bgCtx.Err() != nil {
			if c.deps.Logger != nil {
				c.deps.Logger.WarnContext(bgCtx, fmt.Sprintf("已取消%s分片上传任务（断点已保留）：%s", cloudName, srcBase), "src", task.SrcPath)
			}
			recordUserCanceled(fmt.Sprintf("用户已取消%s分片上传任务", cloudName))
			return
		}
		lastErr = uerr
		// 本地源文件已不存在属于永久性错误，绝不进入无意义的 60s 退避重试循环
		if errors.Is(uerr, os.ErrNotExist) {
			break
		}
		if attempt < maxAttempts {
			if c.deps.Logger != nil {
				c.deps.Logger.WarnContext(bgCtx, fmt.Sprintf("%s上传第 %d/%d 次失败，%ds 后自动续传重试：%s（%v）",
					cloudName, attempt, maxAttempts, int(retryWait.Seconds()), srcBase, uerr),
					"src", task.SrcPath, "storage", storageSlug, "error", uerr.Error())
			}
			c.updateActive(trackKey, func(at *ActiveTransferTask) {
				at.State = "queued"
				at.StageLabel = fmt.Sprintf("上传中断，等待第 %d 次重试", attempt+1)
				at.SpeedBPS = 0
				at.ETASeconds = 0
				at.NextRetryAt = time.Now().Add(retryWait).Format("15:04:05")
			})
			rt := time.NewTimer(retryWait)
			select {
			case <-bgCtx.Done():
				rt.Stop()
				recordUserCanceled(fmt.Sprintf("用户已取消%s上传重试任务", cloudName))
				return
			case <-rt.C:
			}
		}
	}

	if lastErr == nil {
		lastErr = fmt.Errorf("%s上传失败", cloudName)
	}
	finalOutcome, finalErr = c.failTask(bgCtx, task, outcome, lastErr, startedAt)
}

func (c *TransferChain) runAsyncCloud115BlurayDir(
	bgCtx context.Context,
	bgCancel context.CancelFunc,
	trackKey string,
	task TransferTask,
	rel domain.MediaRelPath,
	proj domain.PathProjector,
	storageSlug, transferSource, cloudPath string,
	pendingCloudDelete *CloudFileStat,
	startedAt time.Time,
) {
	outcome := &TransferOutcome{MediaRelPath: rel}
	var finalOutcome *TransferOutcome
	var finalErr error
	defer func() {
		bgCancel()
		c.trackEnd(trackKey)
		if task.OnAsyncComplete != nil {
			cbCtx, cbCancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cbCancel()
			task.OnAsyncComplete(cbCtx, finalOutcome, finalErr)
		}
	}()

	recordUserCanceled := func(reason string) {
		isShutdown := c.bgCtx != nil && c.bgCtx.Err() != nil
		if isShutdown {
			// 服务优雅停机/热更新重启时不写假失败历史，重启后由自动整理巡检接管续跑
			finalErr = context.Canceled
			return
		}
		c.mu.RLock()
		ctrl := c.controls[trackKey]
		c.mu.RUnlock()
		if ctrl != nil && ctrl.silentCancel.Load() {
			// 洗版删旧种或源文件已被替换移除触发的静默取消：不写假失败历史、不推失败告警通知
			finalErr = context.Canceled
			return
		}
		cancelErr := errors.New(reason)
		histCtx, histCancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer histCancel()
		finalOutcome, finalErr = c.failTask(histCtx, task, outcome, cancelErr, startedAt)
	}

	releaseSlot, serr := c.acquireUploadSlot(bgCtx)
	if serr != nil {
		if errors.Is(serr, context.Canceled) || bgCtx.Err() != nil {
			recordUserCanceled("用户已取消 115 原盘排队上传任务")
			return
		}
		finalOutcome, finalErr = c.failTask(bgCtx, task, outcome, serr, startedAt)
		return
	}
	defer releaseSlot()

	if c.deps.PathMutex != nil {
		pathUnlock, lerr := c.deps.PathMutex.Acquire(bgCtx, rel)
		if lerr != nil {
			if errors.Is(lerr, context.Canceled) || bgCtx.Err() != nil {
				recordUserCanceled("用户已取消 115 原盘上传任务")
				return
			}
			finalOutcome, finalErr = c.failTask(bgCtx, task, outcome, lerr, startedAt)
			return
		}
		defer pathUnlock()
	}

	if bgCtx.Err() != nil {
		recordUserCanceled("用户已取消 115 原盘上传任务")
		return
	}

	if pendingCloudDelete != nil {
		if ovHelper, ok := c.deps.CloudExec.(CloudOverwriteHelper); ok {
			if derr := ovHelper.DeleteCloudFile(bgCtx, storageSlug, pendingCloudDelete.RemoteFileID, cloudPath, pendingCloudDelete.IsDir); derr != nil {
				if bgCtx.Err() != nil {
					recordUserCanceled("用户已取消 115 原盘上传任务")
					return
				}
				finalOutcome, finalErr = c.failTask(bgCtx, task, outcome, fmt.Errorf("覆盖前清理 115 旧原盘目录失败: %w", derr), startedAt)
				return
			}
		}
	}

	finalOutcome, finalErr = c.executeCloud115BlurayDir(bgCtx, task, rel, proj, storageSlug, transferSource, cloudPath, trackKey, outcome, startedAt)
	if finalErr != nil && bgCtx.Err() != nil {
		// 若执行途中因用户取消/服务停机中断，确保按统一语义处理历史记录
		if c.bgCtx != nil && c.bgCtx.Err() != nil {
			finalOutcome = nil
			finalErr = context.Canceled
		} else if finalOutcome == nil || finalOutcome.TransferID == 0 {
			recordUserCanceled("用户已取消 115 原盘上传任务")
		}
	}
}

func (c *TransferChain) executeCloud115BlurayDir(
	ctx context.Context,
	task TransferTask,
	rel domain.MediaRelPath,
	proj domain.PathProjector,
	storageSlug, _ string,
	cloudPath, trackKey string,
	outcome *TransferOutcome,
	startedAt time.Time,
) (*TransferOutcome, error) {
	if c.deps.CloudExec == nil {
		return c.failTask(ctx, task, outcome, errors.New("未装配 CloudTransferExecutor"), startedAt)
	}
	if err := domain.AssertNotHTTPURL(cloudPath); err != nil {
		return c.failTask(ctx, task, outcome, err, startedAt)
	}

	// Step A: 本地 5ms 探测 BDMV 主正片流，供入库 MediaInfo 缓存
	var probedInfo *domain.StrmMediaInfo
	mainStreamLocal := FindBlurayMainStreamFile(task.SrcPath)
	if c.deps.Prober != nil && mainStreamLocal != "" {
		if info, perr := c.deps.Prober.ProbeLocal(ctx, mainStreamLocal); perr == nil && info != nil {
			probedInfo = info
		}
	}

	// Step B: 扫描整个 BDMV 原盘目录树（保留全部原有结构与子目录，仅跳过系统垃圾文件）
	type bdFileEntry struct {
		absPath string
		relPath string
		size    int64
	}
	var (
		subDirs    []string
		files      []bdFileEntry
		totalBytes int64
	)
	walkErr := filepath.WalkDir(task.SrcPath, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relRaw, rerr := filepath.Rel(task.SrcPath, p)
		if rerr != nil {
			return rerr
		}
		if relRaw == "." {
			return nil
		}
		if IsBlurayJunkFileName(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		relSlash := filepath.ToSlash(relRaw)
		if d.IsDir() {
			subDirs = append(subDirs, relSlash)
			return nil
		}
		var sz int64
		if info, ierr := d.Info(); ierr == nil {
			sz = info.Size()
		}
		totalBytes += sz
		files = append(files, bdFileEntry{absPath: p, relPath: relSlash, size: sz})
		return nil
	})
	if walkErr != nil {
		return c.failTask(ctx, task, outcome, fmt.Errorf("扫描 BDMV 目录失败: %w", walkErr), startedAt)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].relPath < files[j].relPath })

	policy := c.UploadPolicy()
	if task.NonRapidStrategyOverride != "" {
		policy.NonRapidStrategy = domain.NormalizeNonRapidStrategy(string(task.NonRapidStrategyOverride))
	}
	if isCloudRapidMode(task.Mode) && task.NonRapidStrategyOverride == "" {
		policy.NonRapidStrategy = domain.NonRapidRapidOnly
	}
	rapidOnly := policy.NonRapidStrategy == domain.NonRapidRapidOnly

	cloudName := cloudStorageDisplayName(storageSlug)
	task.FileSize = totalBytes
	c.updateActive(trackKey, func(at *ActiveTransferTask) {
		at.State = "uploading"
		at.StageLabel = fmt.Sprintf("正在整理 BDMV 原盘至%s（0/%d 文件）", cloudName, len(files))
		at.TotalBytes = totalBytes
	})

	// Step C: 先在云端建齐原有目录结构 + 全部 15 个 Blu-ray 标准目录
	if ensurer, ok := c.deps.CloudExec.(CloudFolderEnsurer); ok {
		dirSet := make(map[string]struct{}, len(subDirs)+len(StandardBluraySubdirs)+1)
		orderedDirs := make([]string, 0, len(subDirs)+len(StandardBluraySubdirs)+1)
		addCloudDir := func(sub string) {
			full := cloudPath
			if sub != "" {
				full = path.Join(cloudPath, sub)
			}
			if _, exists := dirSet[full]; exists {
				return
			}
			dirSet[full] = struct{}{}
			orderedDirs = append(orderedDirs, full)
		}
		addCloudDir("")
		for _, sd := range subDirs {
			addCloudDir(sd)
		}
		for _, std := range StandardBluraySubdirs {
			addCloudDir(std)
		}
		sort.Strings(orderedDirs)
		for _, dirPath := range orderedDirs {
			if err := ctx.Err(); err != nil {
				return c.failTask(ctx, task, outcome, err, startedAt)
			}
			if err := ensurer.EnsureCloudFolder(ctx, storageSlug, dirPath); err != nil {
				return c.failTask(ctx, task, outcome, fmt.Errorf("云端补齐 BDMV 目录失败(%s): %w", dirPath, err), startedAt)
			}
		}
	}

	// Step D: 保持原有相对结构逐文件秒传/上传全部原盘文件
	progressExec, supportsOpts := c.deps.CloudExec.(CloudProgressTransferExecutor)
	allRapid := len(files) > 0
	var (
		uploadedBytes int64
		mainRes       *CloudUploadResult
		mainResSize   int64
	)
	for idx, f := range files {
		if err := ctx.Err(); err != nil {
			return c.failTask(ctx, task, outcome, err, startedAt)
		}
		targetFileCloud := path.Join(cloudPath, f.relPath)
		var (
			upRes *CloudUploadResult
			uerr  error
		)
		if supportsOpts {
			upRes, uerr = progressExec.UploadToCloudWithOptions(ctx, storageSlug, f.absPath, targetFileCloud, CloudUploadOptions{
				RapidOnly: rapidOnly,
			})
			if uerr == nil && upRes != nil && upRes.NeedUpload && rapidOnly {
				return c.failTask(ctx, task, outcome, ErrRapidOnlyMiss, startedAt)
			}
		} else {
			upRes, uerr = c.deps.CloudExec.UploadToCloud(ctx, storageSlug, f.absPath, targetFileCloud)
		}
		if uerr != nil {
			return c.failTask(ctx, task, outcome, fmt.Errorf("上传 BDMV 文件失败(%s): %w", f.relPath, uerr), startedAt)
		}
		if upRes == nil || !upRes.Rapid {
			allRapid = false
		}
		if upRes != nil && (f.absPath == mainStreamLocal || (mainRes == nil) || f.size > mainResSize) {
			mainRes = upRes
			mainResSize = f.size
		}
		uploadedBytes += f.size
		pct := 100.0
		if totalBytes > 0 {
			pct = float64(uploadedBytes) * 100.0 / float64(totalBytes)
		}
		c.updateActive(trackKey, func(at *ActiveTransferTask) {
			at.UploadedBytes = uploadedBytes
			at.Progress = pct
			at.StageLabel = fmt.Sprintf("正在整理 BDMV 原盘至%s（%d/%d 文件）", cloudName, idx+1, len(files))
		})
	}

	actualMode, rapidModeForBluray := cloudUploadModesForStorage(storageSlug)
	if allRapid {
		actualMode = rapidModeForBluray
	}
	task.Mode = actualMode

	outcome.DestPath = cloudPath
	outcome.DestStorage = storageSlug
	outcome.CloudPath = cloudPath
	outcome.CloudUploaded = true
	outcome.Rapid = allRapid
	outcome.ActualMode = actualMode
	if mainRes != nil {
		outcome.PickCode = mainRes.PickCode
		outcome.RemoteFileID = mainRes.RemoteFileID
	}

	if probedInfo != nil && c.deps.StrmStore != nil {
		probedInfo.StorageSlug = storageSlug
		mediaKey := strings.TrimSpace(outcome.PickCode)
		if mediaKey == "" && strings.TrimSpace(outcome.RemoteFileID) != "" {
			mediaKey = "file:" + strings.TrimSpace(outcome.RemoteFileID)
		}
		if mediaKey == "" {
			mediaKey = cloudPath
		}
		probedInfo.MediaKey = mediaKey
		probedInfo.MediaRelPath = rel.String()
		probedInfo.PickCode = outcome.PickCode
		if totalBytes > 0 {
			probedInfo.FileSize = totalBytes
		}
		probedInfo.ProbedSource = "local_ingest"
		probedInfo.ProbeStatus = "ready"
		probedInfo.UpdatedAt = time.Now().UTC()
		if c.deps.StrmStore.UpsertStrmMediaInfo(ctx, probedInfo) == nil {
			outcome.MediaProbed = true
		}
	}

	tid, herr := c.recordHistory(ctx, task, cloudPath, storageSlug, true, "")
	if herr != nil {
		return c.failTask(ctx, task, outcome, herr, startedAt)
	}
	outcome.TransferID = tid
	c.deleteReplacedHistoryIDs(ctx, task.ReplaceLogIDs, tid)
	outcome.Status = true
	c.cleanupReplacedOldTargets(ctx, task, proj, storageSlug, cloudPath, cloudPath, outcome.RemoteFileID, outcome.StrmPath)
	c.cleanupMovedLocalSource(ctx, task, proj, outcome.StrmPath)

	if c.deps.Refresher != nil {
		// BDMV 上传 115 后仅传入本地 STRM 映射路径（若有），绝不把 115 云端虚拟路径直接传给媒体服
		refreshTarget := strings.TrimSpace(outcome.StrmPath)
		if refreshTarget == "" && !isStagingPath(cloudPath, c.resolveStagingPrefixes(task.StagingPrefixes)) {
			if c.deps.StrmPathResolver != nil {
				if resolved := strings.TrimSpace(c.deps.StrmPathResolver(cloudPath, rel, proj)); resolved != "" && resolved != cloudPath {
					refreshTarget = resolved
				}
			} else if strmRoot := strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(proj.StrmRoot), "\\", "/"), "/"); strmRoot != "" {
				refreshTarget = path.Join(strmRoot, rel.String())
			}
		}
		if refreshTarget != "" {
			mtype := domain.MediaTypeUnknown
			if task.Media != nil {
				mtype = task.Media.Type
			}
			_ = c.deps.Refresher.ScheduleRefresh(ctx, task.ServerName, refreshTarget, mtype)
		}
	}
	if c.deps.Logger != nil {
		c.deps.Logger.InfoContext(ctx, fmt.Sprintf("BDMV 原盘整目录整理至%s完成（%s，共 %d 文件，已补齐标准结构）：%s → %s",
			cloudName, formatTransferModeCN(actualMode, storageSlug), len(files), filepath.Base(task.SrcPath), cloudPath),
			"mode", string(actualMode), "rapid", allRapid, "files", len(files), "size", totalBytes,
			"cloud_path", cloudPath, "transfer_id", tid, "span_ms", time.Since(startedAt).Milliseconds())
	}
	if c.deps.Events != nil {
		payload := buildTransferCompletePayload(task, outcome, rel)
		c.deps.Events.Publish(ctx, domain.EventTransferComplete, payload)
		c.deps.Events.Publish(ctx, domain.EventCloudUploaded, payload)
	}
	return outcome, nil
}

// ResolveStrmPath 按已注入的 StrmPathResolver（或默认 Projector）推导云盘文件对应的本地 .strm 路径。
func (c *TransferChain) ResolveStrmPath(cloudPath string, rel domain.MediaRelPath, proj domain.PathProjector) string {
	return c.resolveStrmPath(cloudPath, rel, proj)
}

func (c *TransferChain) resolveStrmPath(cloudPath string, rel domain.MediaRelPath, proj domain.PathProjector) string {
	if c.deps.StrmPathResolver != nil {
		if p := strings.TrimSpace(c.deps.StrmPathResolver(cloudPath, rel, proj)); p != "" {
			return p
		}
	}
	return proj.StrmPath(rel)
}

func (c *TransferChain) writeAtomicStrm(ctx context.Context, strmPath string, rec *domain.StrmRecord, forceOverwrite bool) error {
	if c.deps.StrmWriter == nil {
		return nil
	}
	if forceOverwrite {
		if fw, ok := c.deps.StrmWriter.(StrmForceWriter); ok {
			return fw.WriteAtomicStrmForce(ctx, strmPath, rec, true)
		}
	}
	return c.deps.StrmWriter.WriteAtomicStrm(ctx, strmPath, rec)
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

func isCloudStorageName(storage string) bool {
	s := normalizeCloudStorageName(storage)
	return s == "u115" || s == "u139"
}

func normalizeCloudStorageName(storage string) string {
	s := strings.ToLower(strings.TrimSpace(storage))
	switch s {
	case "115", "u115":
		return "u115"
	case "139", "u139", "139yun", "cloud139", "mobile139":
		return "u139"
	default:
		return s
	}
}

func normalizeCloudPathStr(p string) string {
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

// cleanupReplacedOldTargets 在重新整理或洗版新目标确认落盘成功后，按快照安全清理旧目标文件、旧 STRM、旧同前缀伴生字幕与云端缓存；
// 失败、跳过或取消路径绝不调用本方法，保证先新后旧不丢片。
func (c *TransferChain) cleanupReplacedOldTargets(
	ctx context.Context,
	task TransferTask,
	proj domain.PathProjector,
	storageSlug, newDestPath, newCloudPath, newRemoteFileID, newStrmPath string,
) {
	if len(task.ReplaceOldTargets) == 0 {
		return
	}
	normNewCloud := normalizeCloudPathStr(newCloudPath)
	newFID := strings.TrimSpace(newRemoteFileID)
	mtype := domain.MediaTypeUnknown
	if task.Media != nil {
		mtype = task.Media.Type
	}
	isUpgrade := strings.EqualFold(strings.TrimSpace(task.ReplaceReason), "upgrade")
	reasonTag := "reorganize"
	actionPrefix := "重新整理"
	if isUpgrade {
		reasonTag = "upgrade"
		actionPrefix = "洗版替旧"
	}

	// 汇总本次新目标已同步的伴生字幕路径，清理旧伴生字幕时绝对保护新版字幕
	var protectedSubPaths []string
	if strings.TrimSpace(newStrmPath) != "" && len(task.CompanionFiles) > 0 {
		newStrmDir := filepath.Dir(filepath.Clean(strings.TrimSpace(newStrmPath)))
		for _, comp := range task.CompanionFiles {
			if strings.TrimSpace(comp.TargetName) != "" {
				protectedSubPaths = append(protectedSubPaths, filepath.Join(newStrmDir, filepath.Base(comp.TargetName)))
			}
		}
	}
	if strings.TrimSpace(newDestPath) != "" && !isCloudStorageName(task.DestStorage) && len(task.CompanionFiles) > 0 {
		newDestDir := filepath.Dir(filepath.Clean(strings.TrimSpace(newDestPath)))
		for _, comp := range task.CompanionFiles {
			if strings.TrimSpace(comp.TargetName) != "" {
				protectedSubPaths = append(protectedSubPaths, filepath.Join(newDestDir, filepath.Base(comp.TargetName)))
			}
		}
	}

	seenCloud := make(map[string]bool, len(task.ReplaceOldTargets))
	seenStrm := make(map[string]bool, len(task.ReplaceOldTargets))
	seenLocal := make(map[string]bool, len(task.ReplaceOldTargets))
	newIsCloud := isCloudStorageName(task.DestStorage) || normNewCloud != ""
	newStorage := normalizeCloudStorageName(storageSlug)

	for _, old := range task.ReplaceOldTargets {
		oldIsCloud := isCloudStorageName(old.DestStorage) || strings.TrimSpace(old.CloudPath) != ""
		oldCloudForLog := normalizeCloudPathStr(firstNonEmptyStr(old.CloudPath, old.Dest))
		// 1. 清理旧云端目标文件（按旧快照真实存储域 oldStorage 路由，仅同存储同路径/同ID 时跳过）
		if oldIsCloud {
			oldStorage := normalizeCloudStorageName(old.DestStorage)
			if !isCloudStorageName(oldStorage) {
				oldStorage = "u115"
			}
			oldCloud := oldCloudForLog
			oldFID := strings.TrimSpace(old.RemoteFileID)
			cloudKey := oldStorage + "|" + oldCloud + "|" + oldFID
			sameCloudTarget := newIsCloud && oldStorage == newStorage && (oldCloud == normNewCloud || (oldFID != "" && oldFID == newFID))
			if oldCloud != "" && !sameCloudTarget && !seenCloud[cloudKey] {
				seenCloud[cloudKey] = true
				if ovHelper, ok := c.deps.CloudExec.(CloudOverwriteHelper); ok {
					if derr := ovHelper.DeleteCloudFile(ctx, oldStorage, oldFID, oldCloud, old.IsDir); derr != nil {
						if c.deps.Logger != nil {
							c.deps.Logger.WarnContext(ctx, fmt.Sprintf("%s清理旧%s目标文件失败", actionPrefix, cloudStorageLabelPrefix(oldStorage)),
								"sub_id", task.SubscribeID,
								"reason", reasonTag,
								"old_storage", oldStorage,
								"old_cloud_path", oldCloud,
								"old_file_id", oldFID,
								"old_is_dir", old.IsDir,
								"old_strm_path", strings.TrimSpace(old.StrmPath),
								"new_storage", newStorage,
								"new_cloud_path", normNewCloud,
								"error", derr.Error())
						}
					} else {
						if oldFID != "" {
							if cacheDel, ok := c.deps.StrmStore.(CloudFileCacheDeleter); ok {
								_ = cacheDel.DeleteCloudFileCache(ctx, oldStorage, oldFID)
							}
						}
						if c.deps.Logger != nil {
							c.deps.Logger.InfoContext(ctx, fmt.Sprintf("%s已清理旧%s目标：%s", actionPrefix, cloudStorageLabelPrefix(oldStorage), oldCloud),
								"sub_id", task.SubscribeID,
								"reason", reasonTag,
								"old_storage", oldStorage,
								"old_cloud_path", oldCloud,
								"old_file_id", oldFID,
								"old_is_dir", old.IsDir,
								"old_strm_path", strings.TrimSpace(old.StrmPath),
								"new_storage", newStorage,
								"new_cloud_path", normNewCloud)
						}
					}
				}
			}
		}

		// 2. 清理旧 STRM 文件、旧同前缀伴生字幕与旧 strm_record，并触发旧路径媒体服局部刷新
		oldStrm := strings.TrimSpace(old.StrmPath)
		if oldStrm != "" && !sameLocalPathString(oldStrm, newStrmPath) && !sameLocalPathString(oldStrm, task.SrcPath) {
			cleanOldStrm := filepath.Clean(oldStrm)
			if !seenStrm[cleanOldStrm] {
				seenStrm[cleanOldStrm] = true
				var strmErr error
				if deleter, ok := c.deps.StrmWriter.(StrmDeleter); ok {
					strmErr = deleter.SafeDeleteStrm(ctx, cleanOldStrm)
				} else if strings.HasSuffix(strings.ToLower(cleanOldStrm), ".strm") {
					if err := os.Remove(cleanOldStrm); err != nil && !os.IsNotExist(err) {
						strmErr = err
					} else {
						cleanupEmptyLocalParents(filepath.Dir(cleanOldStrm), proj.StrmRoot)
						if c.deps.StrmStore != nil {
							_ = c.deps.StrmStore.DeleteStrmByPath(ctx, cleanOldStrm)
						}
					}
				}
				if strmErr != nil {
					if c.deps.Logger != nil {
						c.deps.Logger.WarnContext(ctx, fmt.Sprintf("%s清理旧 STRM 失败", actionPrefix),
							"sub_id", task.SubscribeID,
							"reason", reasonTag,
							"old_cloud_path", oldCloudForLog,
							"old_strm_path", cleanOldStrm,
							"new_cloud_path", normNewCloud,
							"error", strmErr.Error())
					}
				} else {
					if c.deps.Logger != nil {
						c.deps.Logger.InfoContext(ctx, fmt.Sprintf("%s已清理旧 STRM：%s", actionPrefix, cleanOldStrm),
							"sub_id", task.SubscribeID,
							"reason", reasonTag,
							"old_cloud_path", oldCloudForLog,
							"old_strm_path", cleanOldStrm,
							"new_cloud_path", normNewCloud)
					}
					if removedSubs := cleanupOldCompanionSubtitles(cleanOldStrm, newStrmPath, task.SrcPath, protectedSubPaths); removedSubs > 0 {
						cleanupEmptyLocalParents(filepath.Dir(cleanOldStrm), proj.StrmRoot)
						if c.deps.Logger != nil {
							c.deps.Logger.InfoContext(ctx, fmt.Sprintf("%s已清理 %d 个旧伴生字幕", actionPrefix, removedSubs),
								"sub_id", task.SubscribeID,
								"reason", reasonTag,
								"count", removedSubs,
								"old_cloud_path", oldCloudForLog,
								"old_strm_path", cleanOldStrm,
								"new_cloud_path", normNewCloud)
						}
					}
					if c.deps.Refresher != nil {
						if dr, ok := c.deps.Refresher.(interface {
							ScheduleDeleteRefresh(context.Context, string, string, domain.MediaType) error
						}); ok {
							_ = dr.ScheduleDeleteRefresh(ctx, task.ServerName, cleanOldStrm, mtype)
						} else {
							_ = c.deps.Refresher.ScheduleRefresh(ctx, task.ServerName, cleanOldStrm, mtype)
						}
					}
				}
			}
		}

		// 3. 清理旧本地目标文件/BDMV 目录及同前缀旧伴生字幕（不动下载保种源文件；2A 场景旧目标被接管为上传 115 源且目标已上云时允许清理）
		if !oldIsCloud && strings.TrimSpace(old.Dest) != "" {
			oldDest := filepath.Clean(strings.TrimSpace(old.Dest))
			if seenLocal[oldDest] {
				continue
			}
			// 若旧目标与新目标相同路径，绝不删除
			if newDestPath != "" && !isCloudStorageName(task.DestStorage) && sameLocalPathString(oldDest, newDestPath) {
				continue
			}
			// 保护源文件：仅当并非同一路径，或该旧目标本就是 2A 接管后上传到 115 的旧媒体库文件时才允许删除
			if sameLocalPathString(oldDest, task.SrcPath) && !(old.AdoptedAsSrc && isCloudStorageName(task.DestStorage)) {
				continue
			}
			seenLocal[oldDest] = true
			wasDir := false
			if fi, stErr := os.Lstat(oldDest); stErr == nil && fi.IsDir() {
				wasDir = true
			}
			if err := safeRemoveReplacedLocalTarget(oldDest, proj.LocalRoot); err != nil {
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
					if removedSubs := cleanupOldCompanionSubtitles(oldDest, newDestPath, task.SrcPath, protectedSubPaths); removedSubs > 0 {
						cleanupEmptyLocalParents(filepath.Dir(oldDest), proj.LocalRoot)
						if c.deps.Logger != nil {
							c.deps.Logger.InfoContext(ctx, fmt.Sprintf("%s已清理 %d 个旧伴生字幕", actionPrefix, removedSubs),
								"sub_id", task.SubscribeID,
								"reason", reasonTag,
								"count", removedSubs,
								"old_dest", oldDest,
								"new_dest", newDestPath)
						}
					}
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
}

// cleanupOldCompanionSubtitles 扫描旧目标（旧 .strm 或旧本地视频）所在目录，
// 安全清理严格以旧目标去后缀基础名为前缀（strings.HasPrefix(base, oldStem+".")）的旧伴生字幕文件，
// 绝不触碰新版伴生字幕、目录内其他集文件或下载保种源文件。
func cleanupOldCompanionSubtitles(oldTargetPath, newTargetPath, srcPath string, protectedPaths []string) int {
	cleanOld := filepath.Clean(strings.TrimSpace(oldTargetPath))
	if !filepath.IsAbs(cleanOld) || cleanOld == "/" || cleanOld == "." {
		return 0
	}
	dir := filepath.Dir(cleanOld)
	base := filepath.Base(cleanOld)
	ext := filepath.Ext(base)
	oldStem := strings.TrimSuffix(base, ext)
	if oldStem == "" || dir == "" || dir == "/" || dir == "." {
		return 0
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return 0
	}

	// 收集目录内其他存活主文件（视频 / .strm）基础名，防止旧基础名恰好是另一更长文件名的前缀时误删对方伴生字幕
	var otherPrimaryStems []string
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if name == base {
			continue
		}
		entExt := filepath.Ext(name)
		if strings.EqualFold(entExt, ".strm") || IsSupportedLocalVideoExt(entExt) {
			if st := strings.TrimSuffix(name, entExt); st != "" && st != oldStem {
				otherPrimaryStems = append(otherPrimaryStems, st)
			}
		}
	}
	if strings.TrimSpace(newTargetPath) != "" {
		cleanNew := filepath.Clean(strings.TrimSpace(newTargetPath))
		if sameLocalPathString(filepath.Dir(cleanNew), dir) {
			newBase := filepath.Base(cleanNew)
			if newStem := strings.TrimSuffix(newBase, filepath.Ext(newBase)); newStem != "" && newStem != oldStem {
				otherPrimaryStems = append(otherPrimaryStems, newStem)
			}
		}
	}

	prefix := oldStem + "."
	removed := 0
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if !isLocalSubtitleExt(filepath.Ext(name)) {
			continue
		}
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		candPath := filepath.Join(dir, name)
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
		belongsToOther := false
		for _, otherStem := range otherPrimaryStems {
			if len(otherStem) > len(oldStem) && strings.HasPrefix(name, otherStem+".") {
				belongsToOther = true
				break
			}
		}
		if belongsToOther {
			continue
		}
		if err := os.Remove(candPath); err == nil {
			removed++
		}
	}
	return removed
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
	if strings.TrimSpace(proj.StrmRoot) != "" && sameLocalPathString(cleanPath, proj.StrmRoot) {
		return false
	}
	return true
}

func cleanupMovedEmptySourceParents(dir, sourceRoot string, proj domain.PathProjector) {
	stopRoot := filepath.Clean(strings.TrimSpace(sourceRoot))
	if stopRoot == "" || !filepath.IsAbs(stopRoot) || stopRoot == "/" || stopRoot == "." {
		// 未明确指定来源下载根目录时，绝不向上清理父目录，防止误删用户下载挂载根目录
		return
	}
	cur := filepath.Clean(strings.TrimSpace(dir))
	for i := 0; i < 6; i++ {
		if !isSafeDeletableLocalSource(cur, proj) {
			return
		}
		if sameLocalPathString(cur, stopRoot) {
			return
		}
		rel, rerr := filepath.Rel(stopRoot, cur)
		if rerr != nil || rel == "." || strings.HasPrefix(rel, "..") {
			return
		}
		entries, err := os.ReadDir(cur)
		if err != nil || len(entries) > 0 {
			return
		}
		if err := os.Remove(cur); err != nil {
			return
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return
		}
		cur = parent
	}
}

// cleanupMovedLocalSource 在跨存储「移动模式」上传并落盘成功后，安全删除本地源文件及伴生文件。
func (c *TransferChain) cleanupMovedLocalSource(ctx context.Context, task TransferTask, proj domain.PathProjector, strmPath string) {
	if !task.DeleteSource {
		return
	}
	if !strings.EqualFold(firstNonEmptyStr(task.SrcStorage, "local"), "local") {
		return
	}
	cleanSrc := filepath.Clean(strings.TrimSpace(task.SrcPath))
	if strings.TrimSpace(strmPath) != "" && sameLocalPathString(cleanSrc, strmPath) {
		return
	}
	if !isSafeDeletableLocalSource(cleanSrc, proj) {
		if c.deps.Logger != nil && cleanSrc != "" && cleanSrc != "." {
			c.deps.Logger.WarnContext(ctx, "移动模式跳过不安全的本地源路径清理", "src", task.SrcPath)
		}
		return
	}
	fi, err := os.Lstat(cleanSrc)
	if err != nil {
		if !os.IsNotExist(err) && c.deps.Logger != nil {
			c.deps.Logger.WarnContext(ctx, "移动模式检查本地源文件失败", "src", cleanSrc, "error", err.Error())
		}
		return
	}
	if fi.IsDir() {
		if !IsLocalBlurayDir(cleanSrc) {
			if c.deps.Logger != nil {
				c.deps.Logger.WarnContext(ctx, "移动模式拒绝递归删除非 BDMV 本地目录", "src", cleanSrc)
			}
			return
		}
		if rerr := os.RemoveAll(cleanSrc); rerr != nil {
			if c.deps.Logger != nil {
				c.deps.Logger.WarnContext(ctx, "移动模式删除本地 BDMV 源目录失败", "src", cleanSrc, "error", rerr.Error())
			}
			return
		}
		cleanupMovedEmptySourceParents(filepath.Dir(cleanSrc), task.SourceRoot, proj)
		if c.deps.Logger != nil {
			c.deps.Logger.InfoContext(ctx, fmt.Sprintf("移动模式已清理本地 BDMV 源目录：%s", cleanSrc), "src", cleanSrc)
		}
		return
	}

	if rerr := os.Remove(cleanSrc); rerr != nil && !os.IsNotExist(rerr) {
		if c.deps.Logger != nil {
			c.deps.Logger.WarnContext(ctx, "移动模式删除本地源文件失败", "src", cleanSrc, "error", rerr.Error())
		}
		return
	}
	strmDir := ""
	if strings.TrimSpace(strmPath) != "" {
		strmDir = filepath.Dir(filepath.Clean(strmPath))
	}
	removedComps := 0
	for _, comp := range task.CompanionFiles {
		cleanComp := filepath.Clean(strings.TrimSpace(comp.SrcPath))
		if !isSafeDeletableLocalSource(cleanComp, proj) || sameLocalPathString(cleanComp, cleanSrc) {
			continue
		}
		if strmDir != "" && strings.TrimSpace(comp.TargetName) != "" {
			compDest := filepath.Join(strmDir, filepath.Base(comp.TargetName))
			if sameLocalPathString(cleanComp, compDest) {
				continue
			}
		}
		if cerr := os.Remove(cleanComp); cerr == nil {
			removedComps++
		}
	}
	cleanupMovedEmptySourceParents(filepath.Dir(cleanSrc), task.SourceRoot, proj)
	if c.deps.Logger != nil {
		c.deps.Logger.InfoContext(ctx, fmt.Sprintf("移动模式已清理本地源文件：%s", cleanSrc),
			"src", cleanSrc, "removed_companions", removedComps)
	}
}

func safeRemoveReplacedLocalTarget(oldDest, localRoot string) error {
	clean := filepath.Clean(strings.TrimSpace(oldDest))
	if !filepath.IsAbs(clean) || clean == "/" || clean == "." {
		return fmt.Errorf("拒绝清理非法路径: %s", oldDest)
	}
	parts := strings.Split(strings.Trim(filepath.ToSlash(clean), "/"), "/")
	if len(parts) < 2 {
		return fmt.Errorf("拒绝清理顶层目录: %s", clean)
	}
	if strings.TrimSpace(localRoot) != "" && sameLocalPathString(clean, localRoot) {
		return fmt.Errorf("拒绝清理媒体库根目录本身: %s", clean)
	}
	fi, err := os.Lstat(clean)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if fi.IsDir() {
		if !IsLocalBlurayDir(clean) || !isSafeToCleanBlurayDest(clean, localRoot) {
			return fmt.Errorf("拒绝递归删除非受控旧目录: %s", clean)
		}
		if err := os.RemoveAll(clean); err != nil {
			return err
		}
		cleanupEmptyLocalParents(filepath.Dir(clean), localRoot)
		return nil
	}
	if err := os.Remove(clean); err != nil && !os.IsNotExist(err) {
		return err
	}
	cleanupEmptyLocalParents(filepath.Dir(clean), localRoot)
	return nil
}

func cleanupEmptyLocalParents(dir, stopRoot string) {
	cur := filepath.Clean(strings.TrimSpace(dir))
	root := ""
	if strings.TrimSpace(stopRoot) != "" {
		root = filepath.Clean(strings.TrimSpace(stopRoot))
	}
	for i := 0; i < 6; i++ {
		if cur == "" || cur == "/" || cur == "." {
			return
		}
		if root != "" && sameLocalPathString(cur, root) {
			return
		}
		parts := strings.Split(strings.Trim(filepath.ToSlash(cur), "/"), "/")
		if len(parts) < 2 {
			return
		}
		entries, err := os.ReadDir(cur)
		if err != nil || len(entries) > 0 {
			return
		}
		if err := os.Remove(cur); err != nil {
			return
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return
		}
		cur = parent
	}
}

func isLocalSubtitleExt(ext string) bool {
	switch strings.ToLower(strings.TrimSpace(ext)) {
	case ".ass", ".srt", ".ssa", ".sup", ".vtt", ".sub", ".idx":
		return true
	default:
		return false
	}
}

func writeTempLocalStrm(strmPath, localSrcPath string) error {
	if strings.TrimSpace(strmPath) == "" || strings.TrimSpace(localSrcPath) == "" {
		return errors.New("临时本地 STRM 路径为空")
	}
	if err := os.MkdirAll(filepath.Dir(strmPath), 0o755); err != nil {
		return err
	}
	tmp := strmPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.TrimSpace(localSrcPath)+"\n"), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, strmPath)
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

func isStagingPath(cloudPath string, customPrefixes []string) bool {
	prefixes := customPrefixes
	if prefixes == nil {
		prefixes = []string{"/BT", "/AnimeBT", "/Offline", "/云下载", "/TempStream"}
	}
	clean := path.Clean("/" + strings.TrimLeft(cloudPath, "/"))
	for _, p := range prefixes {
		np := path.Clean("/" + strings.TrimLeft(strings.TrimSpace(p), "/"))
		if np == "/" {
			continue
		}
		if clean == np || strings.HasPrefix(clean, np+"/") {
			return true
		}
	}
	return false
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// shouldSkipCloudUploadByOverwriteMode 根据 overwrite_mode (never|size|latest|always) 判断 115 云端已存在目标时是否跳过覆盖。
func shouldSkipCloudUploadByOverwriteMode(srcPath string, isBlurayDir bool, stat *CloudFileStat, overwriteMode string) (bool, string) {
	if stat == nil {
		return false, ""
	}
	mode := strings.ToLower(strings.TrimSpace(overwriteMode))
	if mode == "" || mode == "always" {
		return false, ""
	}
	switch mode {
	case "never", "ignore", "skip":
		return true, "overwrite_mode=never"
	case "size":
		var srcSize int64
		if isBlurayDir {
			srcSize = CalcBlurayDirSize(srcPath)
		} else {
			fi, err := os.Stat(strings.TrimSpace(srcPath))
			if err != nil {
				return true, "overwrite_mode=size(源文件状态不可读)"
			}
			srcSize = fi.Size()
		}
		if srcSize > stat.Size {
			return false, ""
		}
		return true, fmt.Sprintf("overwrite_mode=size(src=%d <= dst=%d)", srcSize, stat.Size)
	case "latest":
		var srcMod time.Time
		if isBlurayDir {
			srcMod = latestModTimeInDir(srcPath)
		} else {
			fi, err := os.Stat(strings.TrimSpace(srcPath))
			if err != nil {
				return true, "overwrite_mode=latest(源文件状态不可读)"
			}
			srcMod = fi.ModTime()
		}
		if srcMod.Unix() > stat.ModifyTime {
			return false, ""
		}
		return true, "overwrite_mode=latest(源文件未更新于云端文件)"
	default:
		return false, ""
	}
}

// shouldSkipByOverwriteMode 根据 Directories.overwrite_mode (never|size|latest|always) 判断目标已存在时是否跳过覆写。
// 同时支持普通单文件与 BDMV 原盘目录的目录级覆盖校验。
func shouldSkipByOverwriteMode(srcPath, destPath, overwriteMode string) (bool, string) {
	mode := strings.ToLower(strings.TrimSpace(overwriteMode))
	if mode == "" || mode == "always" {
		return false, ""
	}
	dstInfo, err := os.Stat(strings.TrimSpace(destPath))
	if err != nil {
		return false, ""
	}
	if dstInfo.IsDir() {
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
		case "latest":
			srcMod := latestModTimeInDir(srcPath)
			dstMod := latestModTimeInDir(destPath)
			if srcMod.After(dstMod) {
				return false, ""
			}
			return true, "overwrite_mode=latest(源目录未更新于目标目录)"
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
	case "latest":
		srcInfo, serr := os.Stat(strings.TrimSpace(srcPath))
		if serr != nil {
			return true, "overwrite_mode=latest(源文件状态不可读)"
		}
		if srcInfo.ModTime().After(dstInfo.ModTime()) {
			return false, ""
		}
		return true, "overwrite_mode=latest(源文件未更新于目标文件)"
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

func latestModTimeInDir(root string) time.Time {
	var latest time.Time
	if st, err := os.Stat(root); err == nil {
		latest = st.ModTime()
	}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || IsBlurayJunkFileName(d.Name()) {
			return nil
		}
		if info, ierr := os.Stat(p); ierr == nil && !info.IsDir() && info.ModTime().After(latest) {
			latest = info.ModTime()
		}
		return nil
	})
	return latest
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

func isSafeToCleanBlurayDest(destPath, localRoot string) bool {
	absDest, err := filepath.Abs(strings.TrimSpace(destPath))
	if err != nil || absDest == "/" || absDest == "." {
		return false
	}
	parts := strings.Split(strings.Trim(filepath.ToSlash(absDest), "/"), "/")
	if len(parts) < 2 {
		return false
	}
	if strings.TrimSpace(localRoot) != "" {
		if absRoot, rerr := filepath.Abs(strings.TrimSpace(localRoot)); rerr == nil {
			if absDest == absRoot {
				return false
			}
			rel, relErr := filepath.Rel(absRoot, absDest)
			if relErr != nil || rel == "." || strings.HasPrefix(rel, "..") {
				return false
			}
		}
	}
	return true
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
// 复用 supportedCompanionExts 与 matchCompanionStemPrefix 规则，并排除属于同目录其他更长主视频/STRM 文件的伴生文件，
// 绝不误匹配诸如 Movie-part2.srt、Movie (Director Cut).srt 或其他集数的字幕文件。
func FindSiblingLocalCompanions(videoPath string) []string {
	cleanVideo := filepath.Clean(strings.TrimSpace(videoPath))
	if !filepath.IsAbs(cleanVideo) || cleanVideo == "/" || cleanVideo == "." {
		return nil
	}
	base := filepath.Base(cleanVideo)
	ext := filepath.Ext(base)
	if !IsSupportedLocalVideoExt(ext) {
		return nil
	}
	videoStem := strings.TrimSuffix(base, ext)
	if videoStem == "" {
		return nil
	}
	dir := filepath.Dir(cleanVideo)
	if dir == "" || dir == "/" || dir == "." {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return nil
	}

	// 收集同目录其他存活主文件（视频 / .strm）基础名，防止当前 stem 恰好是另一更长主文件名的前缀时误删对方伴生文件
	var otherPrimaryStems []string
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.EqualFold(name, base) || strings.HasPrefix(name, ".") {
			continue
		}
		entExt := filepath.Ext(name)
		if strings.EqualFold(entExt, ".strm") || IsSupportedLocalVideoExt(entExt) {
			if st := strings.TrimSuffix(name, entExt); st != "" && !strings.EqualFold(st, videoStem) {
				otherPrimaryStems = append(otherPrimaryStems, st)
			}
		}
	}

	var matched []string
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if !IsSupportedLocalCompanionExt(filepath.Ext(name)) {
			continue
		}
		if _, ok := matchCompanionStemPrefix(name, videoStem); !ok {
			continue
		}
		belongsToOther := false
		for _, otherStem := range otherPrimaryStems {
			if len(otherStem) > len(videoStem) {
				if _, ok := matchCompanionStemPrefix(name, otherStem); ok {
					belongsToOther = true
					break
				}
			}
		}
		if belongsToOther {
			continue
		}
		matched = append(matched, filepath.Join(dir, name))
	}
	sort.Strings(matched)
	return matched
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

// CloudCompanionEntry 描述 115 云端同目录候选文件条目。
type CloudCompanionEntry struct {
	Name         string
	Path         string
	RemoteFileID string
	Size         int64
	IsDir        bool
}

// CollectCloudCompanionFiles 从 115 云端同目录文件列表中匹配主视频的伴生外挂字幕/NFO/音轨，
// 复用与本地整理一致的主干匹配与防撞车规则，返回待云端改名并秒移的 CompanionFile 列表。
func CollectCloudCompanionFiles(videoCloudPath, destFileName string, dirItems []CloudCompanionEntry, usedTargets map[string]bool) []CompanionFile {
	trimmedSrc := strings.TrimSpace(videoCloudPath)
	if trimmedSrc == "" || strings.TrimSpace(destFileName) == "" || len(dirItems) == 0 {
		return nil
	}
	srcClean := path.Clean("/" + strings.TrimLeft(trimmedSrc, "/"))
	if srcClean == "/" {
		return nil
	}
	videoBase := path.Base(srcClean)
	videoStem := strings.TrimSuffix(videoBase, path.Ext(videoBase))
	if videoStem == "" {
		return nil
	}
	destStem := strings.TrimSuffix(destFileName, path.Ext(destFileName))
	if destStem == "" {
		return nil
	}
	type rawComp struct {
		entry  CloudCompanionEntry
		suffix string
	}
	var collected []rawComp
	seenID := make(map[string]bool)
	for _, ent := range dirItems {
		if ent.IsDir || strings.HasPrefix(ent.Name, ".") || strings.TrimSpace(ent.RemoteFileID) == "" {
			continue
		}
		if !supportedCompanionExts[strings.ToLower(path.Ext(ent.Name))] {
			continue
		}
		if seenID[ent.RemoteFileID] {
			continue
		}
		if sfx, ok := matchCompanionStemPrefix(ent.Name, videoStem); ok {
			seenID[ent.RemoteFileID] = true
			collected = append(collected, rawComp{entry: ent, suffix: sfx})
		}
	}
	if len(collected) == 0 {
		return nil
	}
	sort.Slice(collected, func(i, j int) bool {
		if collected[i].suffix != collected[j].suffix {
			return collected[i].suffix < collected[j].suffix
		}
		return collected[i].entry.Name < collected[j].entry.Name
	})
	out := make([]CompanionFile, 0, len(collected))
	for _, item := range collected {
		targetName := buildCompanionTargetFileName(destStem, item.suffix, usedTargets)
		if targetName != "" {
			p := strings.TrimSpace(item.entry.Path)
			if p == "" {
				p = path.Join(path.Dir(srcClean), item.entry.Name)
			}
			out = append(out, CompanionFile{
				SrcPath:      p,
				RemoteFileID: item.entry.RemoteFileID,
				TargetName:   targetName,
			})
		}
	}
	return out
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
