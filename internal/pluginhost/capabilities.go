package pluginhost

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// DefaultHookTimeout 是同步拦截 Hook（AuthIntercept / SubscribeIntercept）的硬超时熔断上限。
const DefaultHookTimeout = 800 * time.Millisecond

// KVStore 封装 plugindata 表的按 plugin_id 隔离读写（由 L4 装配 internal/db 实现）。
type KVStore interface {
	GetPluginData(ctx context.Context, pluginID, key string) (any, bool, error)
	SetPluginData(ctx context.Context, pluginID, key string, value any) error
	DeletePluginData(ctx context.Context, pluginID, key string) error
	DeleteAllPluginData(ctx context.Context, pluginID string) error
}

// ConfigStore 封装单个插件配置的持久化读写（对应存量 systemconfig 中 PluginConfig:<id>）。
type ConfigStore interface {
	GetPluginConfig(ctx context.Context, pluginID string) (map[string]any, error)
	SavePluginConfig(ctx context.Context, pluginID string, cfg map[string]any) error
	DeletePluginConfig(ctx context.Context, pluginID string) error
}

// DownloaderGateway 为 SeedCleaner 等插件提供下载器快照与删种能力。
type DownloaderGateway interface {
	ListDownloaders(ctx context.Context) ([]pluginsdk.DownloaderSnapshot, error)
	DeleteTorrent(ctx context.Context, req pluginsdk.DeleteTorrentRequest) (bool, string, error)
}

// TransferSafetyProvider 为 SeedCleaner 提供单次 SQL 整理安全锁记录（可由 domain.TransferSafetyChecker 适配）。
type TransferSafetyProvider interface {
	ListSafeTransferredItems(ctx context.Context) ([]pluginsdk.TransferSafetyItem, error)
}

// EmbyUserGateway 为 EmbyUserManager 提供多实例 Emby 用户与媒体库 CRUD 能力。
type EmbyUserGateway interface {
	ListEmbyServers(ctx context.Context) ([]pluginsdk.EmbyServerInfo, error)
	GetEmbyUser(ctx context.Context, server, userID string) (string, *pluginsdk.EmbyUserSummary, []pluginsdk.EmbyFolder, error)
	CreateEmbyUser(ctx context.Context, req pluginsdk.CreateEmbyUserRequest) (*pluginsdk.CreateEmbyUserResponse, error)
	UpdateEmbyUser(ctx context.Context, req pluginsdk.UpdateEmbyUserRequest) error
	DeleteEmbyUser(ctx context.Context, server, userID string) error
}

// LocalUserGateway 为 EmbyUserManager 提供本地非超管用户状态、改名全表级联迁移与删除能力。
type LocalUserGateway interface {
	ListMPUsers(ctx context.Context) ([]pluginsdk.MPUserSummary, error)
	SetMPUserStatus(ctx context.Context, username string, isActive bool) error
	RenameMPUserCascade(ctx context.Context, oldUsername, newUsername string) error
	DeleteMPUser(ctx context.Context, username string) error
}

// SubscribeGateway 为插件提供订阅查询、提交、手动入库历史与删除订阅能力。
type SubscribeGateway interface {
	ListSubscribes(ctx context.Context, username string) ([]pluginsdk.SubscribeItem, error)
	UserHasSubscribe(ctx context.Context, req pluginsdk.SubscribeExistsRequest) (bool, error)
	AddSubscribe(ctx context.Context, req pluginsdk.AddSubscribeRequest) (*pluginsdk.AddSubscribeResponse, error)
	AddSubscribeHistory(ctx context.Context, req pluginsdk.AddSubscribeRequest) error
	DeleteUserSubscribes(ctx context.Context, username string) (*pluginsdk.DeleteUserSubscribesResponse, error)
}

// SubscribeControlGateway 为 SubscribeGateway 的可选扩展子接口，提供按 ID 暂停/恢复与按 ID 批量取消订阅。
type SubscribeControlGateway interface {
	SetSubscribeState(ctx context.Context, req pluginsdk.SetSubscribeStateRequest) (*pluginsdk.SetSubscribeStateResponse, error)
	RemoveSubscribes(ctx context.Context, ids []int64) (*pluginsdk.RemoveSubscribesResponse, error)
}

// MediaLibraryExistsGateway 提供媒体库存在性检查能力（复用宿主 LibraryChecker 与 mediaserveritem 索引）。
type MediaLibraryExistsGateway interface {
	CheckMediaLibraryExists(ctx context.Context, req pluginsdk.MediaLibraryExistsRequest) (*pluginsdk.MediaLibraryExistsResponse, error)
}

// ErrLibraryPolicyDenied 表示插件媒体库或封面解析请求触发宿主安全策略拦截（如 SSRF/非法外链/越权路径）。
var ErrLibraryPolicyDenied = errors.New("媒体库安全策略拒绝访问")

// ErrMetadataNotFound 表示请求的 TMDB 剧集或指定季不存在（Host Bridge 映射为 HTTP 404）。
var ErrMetadataNotFound = errors.New("未找到对应元数据条目")

// ErrMetadataUnavailable 表示宿主未配置或暂不可用的元数据提供者（Host Bridge 映射为 HTTP 503）。
var ErrMetadataUnavailable = errors.New("元数据提供者未配置或暂不可用")

// ErrDownloadContextNotFound 表示指定 download_hash 在下载历史中无匹配记录（Host Bridge 映射为 HTTP 404）。
var ErrDownloadContextNotFound = errors.New("未找到对应下载上下文记录")

// ErrDownloadContextUnavailable 表示宿主下载上下文查询网关未配置（Host Bridge 映射为 HTTP 503）。
var ErrDownloadContextUnavailable = errors.New("下载上下文查询网关未配置")

// LibraryRequestContext 携带单次媒体库只读能力桥调用的实时插件身份与实时授权目录边界。
type LibraryRequestContext struct {
	PluginID    string
	AllowedDirs []pluginsdk.DirectoryMapping
}

// LibraryGateway 提供轻量只读媒体库聚合分页、授权文件目标查询与沙箱安全封面 URL 解析能力。
type LibraryGateway interface {
	ListLibraryMedia(ctx context.Context, rctx LibraryRequestContext, query pluginsdk.LibraryMediaQuery) (*pluginsdk.LibraryMediaPage, error)
	ListLibraryTargets(ctx context.Context, rctx LibraryRequestContext, query pluginsdk.LibraryTargetQuery) (*pluginsdk.LibraryTargetPage, error)
	ResolveLibraryArtwork(ctx context.Context, rctx LibraryRequestContext, req pluginsdk.ResolveLibraryArtworkRequest) (*pluginsdk.ResolveLibraryArtworkResponse, error)
}

// MetadataOptionsGateway 提供宿主只读下拉选项（过滤规则组、下载器、存储、代理开关，零凭据）。
type MetadataOptionsGateway interface {
	GetMetadataOptions(ctx context.Context) (*pluginsdk.MetadataOptionsResponse, error)
}

// MediaSearchGateway 复用宿主聚合元数据通道（TMDB/Douban/Bangumi）进行外部 ID 解析或关键词检索。
type MediaSearchGateway interface {
	SearchMedia(ctx context.Context, req pluginsdk.MediaSearchRequest) (*pluginsdk.MediaSearchResponse, error)
}

// NetFetchGateway 供插件委托宿主代发受控外网 HTTP 请求（可选复用宿主全局代理，凭据不出宿主）。
type NetFetchGateway interface {
	NetFetch(ctx context.Context, req pluginsdk.NetFetchRequest) (*pluginsdk.NetFetchResponse, error)
}

// SubscribeHistoryReader 可选窄接口：供微信消息转发等插件按 id 倒序只读查询已完成订阅历史。
type SubscribeHistoryReader interface {
	ListSubscribeHistory(ctx context.Context, limit int) ([]pluginsdk.SubscribeHistoryItem, error)
}

// NotifyGateway 封装发送与原地编辑通知（含 Telegram 海报 + 三按钮及审批人鉴权）。
type NotifyGateway interface {
	SendMessage(ctx context.Context, req pluginsdk.NotifyMessageRequest) (*pluginsdk.NotifySendResponse, error)
	EditMessage(ctx context.Context, req pluginsdk.NotifyMessageRequest) error
	CheckTGApprover(ctx context.Context, req pluginsdk.CheckTGApproverRequest) (bool, error)
}

// LogSink 接收宿主捕获的插件 stdout/stderr 日志并写入 NeoLog v2 独立板块 plugin:<id>。
type LogSink interface {
	WritePluginLog(scope string, level string, msg string, fields map[string]any)
}

// ---------------- 阶段 B：海拉鲁级能力桥窄接口 ----------------

// DirectoryGateway 提供宿主已配置的本地下载/媒体库目录映射（仅路径，无凭据）。
type DirectoryGateway interface {
	ListDirectories(ctx context.Context) ([]pluginsdk.DirectoryMapping, error)
}

// StorageReadRequest 描述宿主代读本地媒体库文件的入参。
type StorageReadRequest struct {
	Path        string
	RangeHeader string
}

// StorageReadResult 描述本地文件读取结果。
type StorageReadResult struct {
	Stream      io.ReadCloser // 若同时实现 io.ReadSeeker，host_bridge 自动用 http.ServeContent 支持 Range
	Name        string
	Size        int64
	ModTime     time.Time
	ContentType string
}

// StorageWriteFileRequest 描述校验通过后的文件写入请求（宿主已完成扩展名白名单、≤20MB 与媒体库根校验）。
type StorageWriteFileRequest struct {
	Target    string // library_local
	Path      string // 已规范化的目标绝对路径
	Size      int64
	Overwrite bool
}

// StorageGateway 为插件提供受控的本地媒体库目录列举、流式 Range 读取与附属文件写回能力。
type StorageGateway interface {
	ListFiles(ctx context.Context, dirPath string) ([]pluginsdk.StorageEntry, error)
	OpenRead(ctx context.Context, req StorageReadRequest) (*StorageReadResult, error)
	WriteFile(ctx context.Context, req StorageWriteFileRequest, content io.Reader) (*pluginsdk.StorageWriteResponse, error)
}

// MediaRecognizeGateway 封装 NeoLex v2 媒体名称识别能力。
type MediaRecognizeGateway interface {
	Recognize(ctx context.Context, req pluginsdk.MediaRecognizeRequest) (*pluginsdk.MediaRecognizeResponse, error)
}

// MetadataGateway 复用宿主 TMDB 缓存与代理（API Key 永不出宿主）。
type MetadataGateway interface {
	GetTMDB(ctx context.Context, mediaType string, tmdbID int, language string) (*pluginsdk.TMDBMetadataResponse, error)
}

// Raw/reference metadata stays credential-free; providers reuse host transports.
type TMDBRawGateway interface {
	GetTMDBRaw(context.Context, string, int, int, int) (map[string]any, error)
}

type TVDBReferenceGateway interface {
	GetTVDBReference(context.Context, int) (map[string]any, error)
}

type BangumiReferenceGateway interface {
	GetBangumiReference(context.Context, string) (map[string]any, error)
}

// DoubanMetadataGateway 可选元数据扩展接口：复用宿主 DoubanClient 查询豆瓣条目详情与限流状态。
type DoubanMetadataGateway interface {
	GetDouban(ctx context.Context, doubanID string, mediaType string) (*pluginsdk.DoubanMetadataResponse, error)
}

// TMDBMatchGateway 可选元数据扩展接口：按标题/年份/类型/季数匹配最佳 TMDB 条目详情。
type TMDBMatchGateway interface {
	MatchTMDB(ctx context.Context, req pluginsdk.TMDBMatchRequest) (*pluginsdk.TMDBMetadataResponse, error)
}

// TMDBEpisodesGateway 可选元数据扩展接口：复用宿主 TMDB 缓存与代理按剧集（可选指定季）查询逐集公开元数据。
type TMDBEpisodesGateway interface {
	GetTMDBTVEpisodes(ctx context.Context, tmdbID int, season *int, language string) (*pluginsdk.TMDBTVEpisodesResponse, error)
}

// DownloadContextGateway 为插件提供按 download_hash 查询严格脱敏只读下载上下文的能力。
type DownloadContextGateway interface {
	GetDownloadContext(ctx context.Context, hash string) (*pluginsdk.DownloadContextResponse, error)
}

// RSSFetchGateway 可选元数据扩展接口：通过宿主 HTTP 客户端（可选复用系统 PROXY_HOST）抓取 RSS XML。
type RSSFetchGateway interface {
	FetchRSS(ctx context.Context, req pluginsdk.RSSFetchRequest) (*pluginsdk.RSSFetchResponse, error)
}

// MediaPresenceGateway 封装媒体库存在性查询（组合实时 Emby/Jellyfin + 本地快照 + 近期整理缓冲）。
type MediaPresenceGateway interface {
	CheckMediaExists(ctx context.Context, req pluginsdk.MediaExistsRequest) (*pluginsdk.MediaExistsResponse, error)
}

// TransferHistoryGateway 为插件提供按 id 递增游标分页的整理历史查询（用于事件丢失补偿）。
type TransferHistoryGateway interface {
	ListTransferHistorySince(ctx context.Context, sinceID int64, limit int) ([]pluginsdk.TransferHistoryEntry, bool, error)
}

// SiteGateway 提供脱敏后的站点摘要列表（结构层面不含 Cookie/UA/Token/代理凭据）。
type SiteGateway interface {
	ListSites(ctx context.Context) ([]pluginsdk.SiteSummary, error)
}

// SiteFetchProfile 描述宿主内部用于站点代发的站点配置与凭据（严禁序列化或暴露给插件）。
type SiteFetchProfile struct {
	ID       int64
	Name     string
	Domain   string
	URL      string
	APIURL   string // 站点可信 API 基址（仅 target=api 时生效）
	Schema   string // 站点协议架构标识（如 SunnyPT / MTorrent / NexusPhp）
	UA       string
	Cookie   string
	APIKey   string
	Token    string
	Proxy    bool
	ProxyURL string
	Timeout  int
	Enabled  bool
}

// SiteProfileProvider 为 SiteGateway 的可选扩展接口，供宿主内部代发引擎按 site_id 读取站点配置与凭据。
type SiteProfileProvider interface {
	GetSiteFetchProfile(ctx context.Context, siteID int64) (*SiteFetchProfile, error)
}

// MediaServerRefreshGateway 封装 Emby / Jellyfin / Plex 刷新能力（API Key 永不出宿主）。
type MediaServerRefreshGateway interface {
	Refresh(ctx context.Context, req pluginsdk.MediaServerRefreshRequest) (*pluginsdk.MediaServerRefreshResponse, error)
}

// MPAnnualBridgeScope 传递当前插件对 MoviePilot 年度统计各数据分块的实时授权状态。
type MPAnnualBridgeScope struct {
	AllowTransfer    bool
	AllowSubscribe   bool
	AllowSite        bool
	AllowMediaServer bool
}

// AnnualStatsGateway 为 AnnualReport 等插件提供 MoviePilot / Emby / Plex 三源只读年度统计聚合能力（凭据与原始库连接永不出宿主）。
type AnnualStatsGateway interface {
	ListAnnualMediaServers(ctx context.Context) ([]pluginsdk.AnnualMediaServerOverview, error)
	GetMPAnnualStats(ctx context.Context, query pluginsdk.MPAnnualStatsQuery, scope MPAnnualBridgeScope) (*pluginsdk.MPAnnualStatsResponse, error)
	GetEmbyAnnualStats(ctx context.Context, query pluginsdk.EmbyAnnualStatsQuery) (*pluginsdk.EmbyAnnualStatsResponse, error)
	GetPlexAnnualStats(ctx context.Context, query pluginsdk.PlexAnnualStatsQuery) (*pluginsdk.PlexAnnualStatsResponse, error)
}

// WorkflowReference 表示引用某个插件节点的工作流摘要（卸载前展示预警）。
type WorkflowReference struct {
	WorkflowID   int64  `json:"workflow_id"`
	WorkflowName string `json:"workflow_name"`
	NodeID       string `json:"node_id,omitempty"`
	ActionType   string `json:"action_type"`
}

// WorkflowRefFinder 供卸载插件前查询哪些工作流引用了该插件的自定义节点。
type WorkflowRefFinder interface {
	FindPluginWorkflowRefs(ctx context.Context, pluginID string) ([]WorkflowReference, error)
}

// ---------------- L0 领域接口适配器 ----------------

// DomainTransferSafetyAdapter 将 L0 domain.TransferSafetyChecker 适配为 pluginhost.TransferSafetyProvider。
type DomainTransferSafetyAdapter struct {
	Checker domain.TransferSafetyChecker
}

// ListSafeTransferredItems 转换 domain.TransferSafetyItem 到 pluginsdk.TransferSafetyItem。
func (a DomainTransferSafetyAdapter) ListSafeTransferredItems(ctx context.Context) ([]pluginsdk.TransferSafetyItem, error) {
	if a.Checker == nil {
		return nil, nil
	}
	items, err := a.Checker.ListSafeTransferredItems(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]pluginsdk.TransferSafetyItem, 0, len(items))
	for _, it := range items {
		out = append(out, pluginsdk.TransferSafetyItem{
			TransferID:   it.TransferID,
			DownloadHash: it.DownloadHash,
			SrcPath:      it.SrcPath,
			DestPath:     it.DestPath,
			DestStorage:  it.DestStorage,
			Status:       it.Status,
		})
	}
	return out, nil
}

// DomainNotifyAdapter 将 L0 domain.NotificationSender 适配为 pluginhost.NotifyGateway。
type DomainNotifyAdapter struct {
	Sender       domain.NotificationSender
	ApproverFunc func(ctx context.Context, req pluginsdk.CheckTGApproverRequest) (bool, error)
}

type skipNotifyDispatchCtxKey struct{}

func withSkipNotifyDispatch(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipNotifyDispatchCtxKey{}, true)
}

func shouldSkipNotifyDispatch(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(skipNotifyDispatchCtxKey{}).(bool)
	return v
}

type externalNoticeForwarderCtxKey struct{}

func withExternalNoticeForwarder(ctx context.Context) context.Context {
	return context.WithValue(ctx, externalNoticeForwarderCtxKey{}, true)
}

func hasExternalNoticeForwarder(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(externalNoticeForwarderCtxKey{}).(bool)
	return v
}

type notificationStatsSender interface {
	SendWithStats(ctx context.Context, msg domain.NotificationMessage) (string, int, error)
}

// SendMessage 转换并发信。
func (a DomainNotifyAdapter) SendMessage(ctx context.Context, req pluginsdk.NotifyMessageRequest) (*pluginsdk.NotifySendResponse, error) {
	if a.Sender == nil {
		return &pluginsdk.NotifySendResponse{Success: false, Message: "通知网关未配置"}, nil
	}
	buttons := make([][]domain.ActionButton, 0, len(req.Buttons))
	for _, row := range req.Buttons {
		drow := make([]domain.ActionButton, 0, len(row))
		for _, b := range row {
			drow = append(drow, domain.ActionButton{
				Text:         b.Text,
				CallbackData: b.CallbackData,
				URL:          b.URL,
			})
		}
		buttons = append(buttons, drow)
	}
	targetUser := strings.TrimSpace(req.UserID)
	if targetUser == "" {
		targetUser = strings.TrimSpace(req.ChatID)
	}
	nmsg := domain.NotificationMessage{
		Channel:          req.Channel,
		MType:            req.MType,
		Title:            req.Title,
		Text:             req.Text,
		Image:            req.Image,
		ImageData:        req.ImageData,
		ImageName:        strings.TrimSpace(req.ImageName),
		ForcePlain:       req.ForcePlain,
		Link:             req.Link,
		UserID:           targetUser,
		Buttons:          buttons,
		SkipDispatchHook: shouldSkipNotifyDispatch(ctx),
	}
	var (
		msgID     string
		delivered int
		err       error
	)
	if statsSender, ok := a.Sender.(notificationStatsSender); ok {
		msgID, delivered, err = statsSender.SendWithStats(ctx, nmsg)
		if err != nil {
			return &pluginsdk.NotifySendResponse{Success: false, Message: err.Error()}, err
		}
		if delivered == 0 && !hasExternalNoticeForwarder(ctx) {
			return &pluginsdk.NotifySendResponse{
				Success: false,
				Source:  req.Source,
				ChatID:  targetUser,
				Message: "没有匹配的可发送通知渠道（目标渠道未启用或未勾选对应消息分类开关）",
			}, nil
		}
	} else {
		msgID, err = a.Sender.Send(ctx, nmsg)
		if err != nil {
			return &pluginsdk.NotifySendResponse{Success: false, Message: err.Error()}, err
		}
		delivered = 1
	}
	return &pluginsdk.NotifySendResponse{
		Success:   true,
		Source:    req.Source,
		ChatID:    targetUser,
		MessageID: msgID,
		Delivered: delivered,
	}, nil
}

// EditMessage 原地编辑消息。
func (a DomainNotifyAdapter) EditMessage(ctx context.Context, req pluginsdk.NotifyMessageRequest) error {
	if a.Sender == nil {
		return nil
	}
	targetUser := strings.TrimSpace(req.UserID)
	if targetUser == "" {
		targetUser = strings.TrimSpace(req.ChatID)
	}
	var buttons [][]domain.ActionButton
	if len(req.Buttons) > 0 {
		buttons = make([][]domain.ActionButton, 0, len(req.Buttons))
		for _, row := range req.Buttons {
			drow := make([]domain.ActionButton, 0, len(row))
			for _, b := range row {
				drow = append(drow, domain.ActionButton{
					Text:         b.Text,
					CallbackData: b.CallbackData,
					URL:          b.URL,
				})
			}
			buttons = append(buttons, drow)
		}
	}
	return a.Sender.Edit(ctx, domain.NotificationMessage{
		Channel:   req.Channel,
		MType:     req.MType,
		Title:     req.Title,
		Text:      req.Text,
		Image:     req.Image,
		UserID:    targetUser,
		MessageID: req.MessageID,
		Buttons:   buttons,
	})
}

// CheckTGApprover 校验 Telegram 审批管理员。
func (a DomainNotifyAdapter) CheckTGApprover(ctx context.Context, req pluginsdk.CheckTGApproverRequest) (bool, error) {
	if a.ApproverFunc == nil {
		return false, nil
	}
	return a.ApproverFunc(ctx, req)
}

// Capabilities 聚合宿主注入给插件内核的全部受权能力（均通过 L0/L2 窄接口解耦）。
type Capabilities struct {
	KV                 KVStore
	Config             ConfigStore
	SystemConfig       domain.SystemConfigStore // 存取 PluginGrants:<id>、PluginRegistries、PluginDownloadProxy、PluginMeta:<id>
	Downloader         DownloaderGateway
	DownloadContext    DownloadContextGateway
	TransferSafety     TransferSafetyProvider
	TransferHistory    TransferHistoryGateway
	EmbyUsers          EmbyUserGateway
	MediaServerRefresh MediaServerRefreshGateway
	LocalUsers         LocalUserGateway
	Subscribes         SubscribeGateway
	Notify             NotifyGateway
	Directories        DirectoryGateway
	Storage            StorageGateway
	MediaRecognize     MediaRecognizeGateway
	MediaPresence      MediaPresenceGateway
	Metadata           MetadataGateway
	MetadataOptions    MetadataOptionsGateway
	MediaSearch        MediaSearchGateway
	LibraryExists      MediaLibraryExistsGateway
	Library            LibraryGateway
	NetFetch           NetFetchGateway
	Sites              SiteGateway
	AnnualStats        AnnualStatsGateway
	WorkflowRefs       WorkflowRefFinder
	Events             domain.EventPublisher
	EventBus           domain.EventBus // 若为空且 Events 实现了 domain.EventBus，则自动复用
	LogSink            LogSink
}

// Config 定义插件宿主运行期参数。
type Config struct {
	PluginsDir                string                       // 扫描目录：<CONFIG_DIR>/plugins
	ConfigDir                 string                       // <CONFIG_DIR>，用于 plugin_data/、plugin_tmp/、plugin_backups/（空则取 PluginsDir 父目录）
	RunDir                    string                       // Unix Socket 与 pids 存放目录（Socket 路径过长自动回退到 /tmp 短路径）
	CoreVersion               string                       // 当前核心版本号（注入 MP_CORE_VERSION，默认 "v2.0.0-go"）
	Superuser                 string                       // 本地超级管理员用户名（默认 "admin"）
	HookTimeout               time.Duration                // 同步拦截 Hook 硬超时上限（默认 800ms）
	HealthInterval            time.Duration                // Watchdog 心跳间隔（默认 10s）
	ResourceCheckInterval     time.Duration                // 进程组 RSS 资源看门狗采样间隔（默认 15s）
	HealthFailThreshold       int                          // 连续健康检查失败触发重启次数（默认 3）
	RestartBaseBackoff        time.Duration                // 崩溃指数退避初始时长（默认 500ms）
	RestartMaxBackoff         time.Duration                // 崩溃退避上限（默认 10s）
	MaxConsecutiveCrashes     int                          // 连续秒崩触发熔断次数（默认 3）
	CrashResetWindow          time.Duration                // 稳定运行超过该时长后重置崩溃计数（默认 30s）
	StartTimeout              time.Duration                // 子进程启动就绪等待超时（默认 8s）
	StopTimeout               time.Duration                // 子进程优雅退出等待超时（默认 3s）
	EnableInternalCron        bool                         // 是否启用内置轻量 5 段 Cron 触发器
	OfficialRegistryURL       string                       // 内置官方源 registry.json URL（空则使用默认内置地址）
	OfficialPublicKey         string                       // 内置官方源 ed25519 公钥 hex（空则使用内置常量）
	ProxySignSecret           []byte                       // 短时代理 URL 签名 HMAC 密钥（空则每次启动随机生成 32 字节）
	HTTPClient                *http.Client                 // 拉取插件源与下载安装包的 HTTP 客户端（可选，供测试覆盖）
	ProxyURLProvider          func(context.Context) string // 动态全局网络代理提供函数（如 PROXY_HOST；空则回退环境变量 HTTP_PROXY/HTTPS_PROXY/NO_PROXY）
	GitHubProxyProvider       func(context.Context) string // 动态系统 GitHub 加速前缀提供函数（如 GITHUB_PROXY；PluginDownloadProxy 留空时自动回退）
	AllowLocalRegistryForTest bool                         // 仅单测使用：允许本地 httptest.NewServer 作为插件源与下载代理
}

func (c *Config) applyDefaults() {
	if c.Superuser == "" {
		c.Superuser = "admin"
	}
	if c.CoreVersion == "" {
		c.CoreVersion = "v2.0.0-go"
	}
	if c.HookTimeout <= 0 {
		c.HookTimeout = DefaultHookTimeout
	}
	if c.HealthInterval <= 0 {
		c.HealthInterval = 10 * time.Second
	}
	if c.ResourceCheckInterval <= 0 {
		c.ResourceCheckInterval = 15 * time.Second
	}
	if c.HealthFailThreshold <= 0 {
		c.HealthFailThreshold = 3
	}
	if c.RestartBaseBackoff <= 0 {
		c.RestartBaseBackoff = 500 * time.Millisecond
	}
	if c.RestartMaxBackoff <= 0 {
		c.RestartMaxBackoff = 10 * time.Second
	}
	if c.MaxConsecutiveCrashes <= 0 {
		c.MaxConsecutiveCrashes = 3
	}
	if c.CrashResetWindow <= 0 {
		c.CrashResetWindow = 30 * time.Second
	}
	if c.StartTimeout <= 0 {
		c.StartTimeout = 8 * time.Second
	}
	if c.StopTimeout <= 0 {
		c.StopTimeout = 3 * time.Second
	}
	if c.OfficialRegistryURL == "" {
		c.OfficialRegistryURL = DefaultOfficialRegistryURL
	}
	if c.OfficialPublicKey == "" {
		c.OfficialPublicKey = OfficialRegistryPublicKeyHex
	}
}
