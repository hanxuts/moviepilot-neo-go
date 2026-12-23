package domain

import (
	"context"
)

// SystemConfigStore 是 L0 配置读写窄接口（让 internal/config、auth 等无需直接耦合 internal/db）。
type SystemConfigStore interface {
	GetConfig(ctx context.Context, key string) (any, bool, error)
	SetConfig(ctx context.Context, key string, value any) error
	ListConfigs(ctx context.Context) (map[string]any, error)
}

// MediaServerItemMeta 表示媒体服条目的精简只读信息。
type MediaServerItemMeta struct {
	ServerName    string            `json:"server_name"`
	ServerType    string            `json:"server_type"` // emby | jellyfin | plex | ugreen
	ItemID        string            `json:"item_id"`
	MediaSourceID string            `json:"media_source_id,omitempty"`
	Name          string            `json:"name"`
	Path          string            `json:"path"`
	SeriesID      string            `json:"series_id,omitempty"`
	SeasonID      string            `json:"season_id,omitempty"`
	SeasonNumber  int               `json:"season_number,omitempty"`
	EpisodeNumber int               `json:"episode_number,omitempty"`
	Container     string            `json:"container,omitempty"`
	Size          int64             `json:"size,omitempty"`
	RuntimeTicks  int64             `json:"runtime_ticks,omitempty"`
	IsLiveTV      bool              `json:"is_live_tv,omitempty"`
	Extra         map[string]string `json:"extra,omitempty"`
}

// MediaServerUser 表示媒体服用户摘要（供 EmbyUserManager 插件与宿主通信）。
type MediaServerUser struct {
	ServerName string         `json:"server_name"`
	UserID     string         `json:"user_id"`
	Name       string         `json:"name"`
	IsAdmin    bool           `json:"is_admin"`
	IsDisabled bool           `json:"is_disabled"`
	Policy     map[string]any `json:"policy,omitempty"`
}

// MediaServerReader 跨 L2 窄接口：供媒体服只读查询 Emby/Jellyfin 条目与相邻剧集。
type MediaServerReader interface {
	GetItemMeta(ctx context.Context, serverName, itemID string) (*MediaServerItemMeta, error)
	GetNextEpisodes(ctx context.Context, serverName, itemID string, count int) ([]MediaServerItemMeta, error)
	ListUsers(ctx context.Context, serverName string) ([]MediaServerUser, error)
}

// MediaServerRefresher 跨 L2 窄接口：供整理触发媒体服局部刷新（Emby 30s 防抖 / Plex 最长前缀局部刷新）。
type MediaServerRefresher interface {
	ScheduleRefresh(ctx context.Context, serverName string, targetPath string, mediaType MediaType) error
}

// MediaRecognizer 跨 L2 窄接口：统一封装 NeoLex v2 + 外置 TSLM 识别能力。
type MediaRecognizer interface {
	Parse(ctx context.Context, title string, subtitle string, dirChain []string, isFile bool) (*ParsedMedia, error)
	ParseBatch(ctx context.Context, items []RecognizeInput) ([]*ParsedMedia, error)
}

// ExtraWordsFullRecognizer 可选扩展接口：在保留 dirChain / isFile / labels 的同时叠加额外自定义识别词（如订阅级 CustomWords）。
type ExtraWordsFullRecognizer interface {
	ParseWithExtraFull(ctx context.Context, title string, subtitle string, dirChain []string, isFile bool, labels []string, extraCustomWords []string) (*ParsedMedia, error)
}

// RecognizeInput 批量识别输入项。
type RecognizeInput struct {
	Title            string   `json:"title"`
	Subtitle         string   `json:"subtitle,omitempty"`
	DirChain         []string `json:"dir_chain,omitempty"`
	IsFile           bool     `json:"isfile,omitempty"`
	Labels           []string `json:"labels,omitempty"`
	ExtraCustomWords []string `json:"extra_custom_words,omitempty"`
}

// TorrentFilter 跨 L2 窄接口：封装 L1+L2+L3 三层过滤与洗版裁决。
type TorrentFilter interface {
	Evaluate(ctx context.Context, profileName string, parsed *ParsedMedia, torrent *TorrentInfo) (*FilterDecision, error)
}

// MediaAwareTorrentFilter 为支持「全局前置串联叠加 + 按媒体类型与二级分类自动路由」的增强型过滤接口。
type MediaAwareTorrentFilter interface {
	TorrentFilter
	EvaluateForMedia(ctx context.Context, profileName string, mediaCtx FilterMediaContext, parsed *ParsedMedia, torrent *TorrentInfo) (*FilterDecision, error)
}

// NotificationMessage 表示待发送或待编辑的通知消息。
type NotificationMessage struct {
	Channel          string           `json:"channel,omitempty"` // telegram | wechat | apppush | webhook
	MType            string           `json:"mtype,omitempty"`   // 中文分类枚举兼容存量 message 表
	Title            string           `json:"title"`
	Text             string           `json:"text"`
	Image            string           `json:"image,omitempty"`
	ImageData        []byte           `json:"image_data,omitempty"` // 可选：直接随消息上传的二进制图片（用于本地生成的海报/卡片）
	ImageName        string           `json:"image_name,omitempty"`
	Link             string           `json:"link,omitempty"`
	UserID           string           `json:"userid,omitempty"`
	Username         string           `json:"username,omitempty"`
	Buttons          [][]ActionButton `json:"buttons,omitempty"`
	MessageID        string           `json:"message_id,omitempty"`    // 原地编辑时传入
	ParseMode        string           `json:"parse_mode,omitempty"`    // 可选：HTML / MarkdownV2
	RichHTML         string           `json:"rich_html,omitempty"`     // 可选：Telegram Bot API 10.1+ 自定义 Rich HTML
	RichMarkdown     string           `json:"rich_markdown,omitempty"` // 可选：Telegram Bot API 10.1+ 自定义 Rich Markdown
	ForcePlain       bool             `json:"force_plain,omitempty"`   // 为 true 时跳过 sendRichMessage 直接走传统渠道
	ForceRich        bool             `json:"force_rich,omitempty"`    // 为 true 时优先走 sendRichMessage（用于未保存草稿测试）
	SkipDispatchHook bool             `json:"-"`                       // 内部防环/测试标记：为 true 时不触发 OnDispatch 通知观察回调
}

// ActionButton 表示交互式卡片按钮（如 TG 删片确认 / 求片审批）。
type ActionButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
	URL          string `json:"url,omitempty"`
	Style        string `json:"style,omitempty"` // 可选语义色：primary | success | danger
}

// NotificationSender 跨 L2 窄接口：供各业务模块异步发信与回调原地更新。
type NotificationSender interface {
	Send(ctx context.Context, msg NotificationMessage) (string, error)
	Edit(ctx context.Context, msg NotificationMessage) error
}

// HookDecision 表示外挂插件同步拦截 Hook（800ms 硬超时熔断）的决策结果。
type HookDecision struct {
	Allow           bool           `json:"allow"`
	Reason          string         `json:"reason,omitempty"`
	ModifiedPayload map[string]any `json:"modified_payload,omitempty"`
	TimedOut        bool           `json:"timed_out,omitempty"`
	PluginID        string         `json:"plugin_id,omitempty"`
}

// PluginHookInvoker 跨 L2 窄接口：供 auth 与 chain/subscribe 触发插件同步 Hook。
// 架构铁律：is_superuser == true 的用户登录自动绕过 AuthIntercept。
type PluginHookInvoker interface {
	InvokeAuthIntercept(ctx context.Context, username string, isSuperuser bool, clientIP string, extra map[string]any) HookDecision
	InvokeSubscribeIntercept(ctx context.Context, username string, isSuperuser bool, payload map[string]any) HookDecision
}

// MediaServerAuthResult 表示一次媒体服务器（Emby / Jellyfin）辅助认证的成功身份结果。
type MediaServerAuthResult struct {
	ServerName    string `json:"server_name"`
	ServerType    string `json:"server_type"` // "emby" | "jellyfin"
	Channel       string `json:"channel"`     // "Emby" | "Jellyfin"
	UserID        string `json:"user_id"`
	CanonicalName string `json:"canonical_name"`
}

// MediaServerAuthenticator 跨 L2 窄接口：供 auth 在本地密码未命中时尝试媒体服务器辅助认证。
type MediaServerAuthenticator interface {
	AuthenticateUser(ctx context.Context, username, password string) (*MediaServerAuthResult, error)
}

// TransferRenameHookInput 是宿主触发 transfer.rename 同步链式 Hook 的标准入参。
type TransferRenameHookInput struct {
	TemplateString string         `json:"template_string"`
	RenameDict     map[string]any `json:"rename_dict"`
	RenderStr      string         `json:"render_str"`
	Category       string         `json:"category,omitempty"`
	TMDBID         int            `json:"tmdb_id,omitempty"`
	MediaType      string         `json:"media_type,omitempty"`
	DryRun         bool           `json:"dry_run,omitempty"`
	Stage          string         `json:"stage,omitempty"` // "preview" | "dry_run" | "execute"
}

// TransferRenameHookResult 是 transfer.rename 同步链式 Hook 经全部已启用插件叠加后的最终结果。
type TransferRenameHookResult struct {
	Updated    bool   `json:"updated"`
	UpdatedStr string `json:"updated_str,omitempty"`
	Source     string `json:"source,omitempty"`
}

// TransferRenameHookInvoker 跨层窄接口：供重命名渲染管线同步触发 transfer.rename 插件链。
type TransferRenameHookInvoker interface {
	InvokeTransferRename(ctx context.Context, in TransferRenameHookInput) TransferRenameHookResult
}

// PluginInfo 描述已加载外挂插件的摘要状态。
type PluginInfo struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Version          string   `json:"version"`
	Description      string   `json:"description,omitempty"`
	State            string   `json:"state"` // running | stopped | crashed | circuit_open
	Permissions      []string `json:"permissions,omitempty"`
	HasESMUI         bool     `json:"has_esm_ui"`
	ESMEntry         string   `json:"esm_entry,omitempty"`
	StorageNamespace string   `json:"storage_namespace"`
}

// PluginHostGateway 跨 L2 窄接口：供 L4 API 与 MCP 管理插件与转发子路由。
type PluginHostGateway interface {
	PluginHookInvoker
	ListPlugins(ctx context.Context) []PluginInfo
	GetPluginUISchema(ctx context.Context, pluginID string) (map[string]any, error)
	InvokeAction(ctx context.Context, pluginID, action string, method string, body []byte, query map[string]string) (int, []byte, string, error)
	StartPlugin(ctx context.Context, pluginID string) error
	StopPlugin(ctx context.Context, pluginID string) error
	ReloadPlugin(ctx context.Context, pluginID string) error
}

// SiteAuthProvider 跨 L2 窄接口：提供当前站点认证等级（替代旧 SitesHelper().auth_level）。
type SiteAuthProvider interface {
	AuthLevel(ctx context.Context) int
}

// TransferSafetyItem 表示供 SeedCleaner 校验的已整理安全记录。
type TransferSafetyItem struct {
	TransferID   int64  `json:"transfer_id"`
	DownloadHash string `json:"download_hash,omitempty"`
	SrcPath      string `json:"src_path"`
	DestPath     string `json:"dest_path"`
	DestStorage  string `json:"dest_storage"`
	Status       bool   `json:"status"`
}

// TransferSafetyChecker 跨层窄接口：供 pluginhost 为 SeedCleaner 提供单次 SQL 整理安全锁校验。
type TransferSafetyChecker interface {
	ListSafeTransferredItems(ctx context.Context) ([]TransferSafetyItem, error)
}

// ShutdownHook 定义可注册到 6 步确定性 SIGTERM 优雅停机流程中的具名钩子。
type ShutdownHook struct {
	Name string
	Fn   func(ctx context.Context) error
}
