package pluginsdk

// 宿主向插件子进程注入的标准环境变量。
const (
	EnvPluginID      = "MP_PLUGIN_ID"
	EnvPluginSocket  = "MP_PLUGIN_SOCKET"
	EnvHostSocket    = "MP_HOST_SOCKET"
	EnvHostToken     = "MP_HOST_TOKEN"
	EnvPluginDir     = "MP_PLUGIN_DIR"
	EnvParentWatch   = "MP_PARENT_WATCH"   // 宿主设为 "stdin" 时，SDK 监听 stdin EOF 自动优雅退出
	EnvPluginDataDir = "MP_PLUGIN_DATA_DIR" // 插件持久化私有目录 <CONFIG_DIR>/plugin_data/<id>
	EnvPluginTempDir = "MP_PLUGIN_TEMP_DIR" // 插件临时工作目录 <CONFIG_DIR>/plugin_tmp/<id>（启动时清 24h 前文件）
	EnvCoreVersion   = "MP_CORE_VERSION"    // 当前宿主核心版本号（如 v2.0.0-go）
	EnvPluginBinPref = "MP_PLUGIN_BIN_"     // 探测到的外部依赖二进制路径环境变量前缀（如 MP_PLUGIN_BIN_FFMPEG）
)

// 内部 HTTP 头名称（所有入站 X-MP-* 与 Authorization/Cookie 均由宿主透明代理清洗后重新注入）。
const (
	HeaderPluginToken   = "X-Plugin-Token"
	HeaderMPPluginToken = "X-MP-Plugin-Token"
	HeaderActor         = "X-MP-Actor"
	HeaderRole          = "X-MP-Role" // admin | user
	HeaderIsSuperuser   = "X-MP-Is-Superuser"
	HeaderTraceID       = "X-MP-Trace-ID"
	HeaderCallerPlugin     = "X-MP-Caller-Plugin"
	HeaderCallDepth        = "X-MP-Call-Depth"
	HeaderHostRejectReason = "X-MP-Host-Reject-Reason" // 区分宿主 403 拒绝类型：auth（权限/令牌）| policy（SSRF/安全策略）
)

// 宿主能力桥 403 拒绝原因标准枚举（写入 HeaderHostRejectReason）。
const (
	HostRejectReasonAuth   = "auth"
	HostRejectReasonPolicy = "policy"
)

// APIResponse 是 MoviePilot 插件动作标准响应信封。
type APIResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message,omitempty"`
	Data    any    `json:"data,omitempty"`
}

// InitRequest 由宿主在握手后下发给插件，包含当前持久化配置与运行环境上下文。
type InitRequest struct {
	PluginID         string         `json:"plugin_id"`
	StorageNamespace string         `json:"storage_namespace"`
	Superuser        string         `json:"superuser"`
	CoreVersion      string         `json:"core_version,omitempty"`
	HostHooks        []string       `json:"host_hooks,omitempty"`
	DataDir          string         `json:"data_dir,omitempty"`
	TempDir          string         `json:"temp_dir,omitempty"`
	Config           map[string]any `json:"config,omitempty"`
}

// InitResponse 是插件初始化响应。
// 语义约定：
//   - OK=false 表示初始化失败（宿主将中止启动并清理进程，或回滚热更新配置），Message 用于说明失败原因；
//   - OK=true 且 Enabled=false 表示初始化成功但插件处于合法禁用态（不执行自动 Hook/事件/Cron，保留配置管理接口以便重新启用）。
type InitResponse struct {
	OK         bool             `json:"ok"`
	Enabled    bool             `json:"enabled"`
	Message    string           `json:"message,omitempty"`
	SidebarNav []SidebarNavItem `json:"sidebar_nav,omitempty"`
	CronJobs   []CronJobSpec    `json:"cron_jobs,omitempty"`
}

// HealthResponse 是插件健康心跳响应。
type HealthResponse struct {
	OK         bool             `json:"ok"`
	PluginID   string           `json:"plugin_id"`
	Version    string           `json:"version"`
	APIVersion int              `json:"api_version,omitempty"`
	Enabled    bool             `json:"enabled"`
	UptimeSec  int64            `json:"uptime_sec"`
	SidebarNav []SidebarNavItem `json:"sidebar_nav,omitempty"`
	CronJobs   []CronJobSpec    `json:"cron_jobs,omitempty"`
}

// AuthInterceptRequest 是宿主派发给插件的同步登录拦截入参（超管已由宿主无条件豁免）。
type AuthInterceptRequest struct {
	Username    string         `json:"username"`
	Channel     string         `json:"channel"` // Emby | Local | ...
	Service     string         `json:"service,omitempty"`
	ClientIP    string         `json:"client_ip,omitempty"`
	IsSuperuser bool           `json:"is_superuser,omitempty"`
	Extra       map[string]any `json:"extra,omitempty"`
}

// HookResponse 是同步拦截 Hook（AuthIntercept / SubscribeIntercept）的统一响应。
type HookResponse struct {
	Allow           bool           `json:"allow"`
	Reason          string         `json:"reason,omitempty"`
	Source          string         `json:"source,omitempty"`
	ModifiedPayload map[string]any `json:"modified_payload,omitempty"`
}

// SubscribeInterceptRequest 是宿主派发给插件的同步订阅拦截入参。
type SubscribeInterceptRequest struct {
	Username    string         `json:"username"`
	IsSuperuser bool           `json:"is_superuser,omitempty"`
	Season      *int           `json:"season,omitempty"`
	EpisodeGrp  string         `json:"episode_group,omitempty"`
	MediaInfo   map[string]any `json:"mediainfo,omitempty"`
	Payload     map[string]any `json:"payload,omitempty"`
}

// TransferRenameRequest 是宿主派发给插件的同步链式重命名 Hook 入参（对齐旧版 ChainEventType.TransferRename）。
type TransferRenameRequest struct {
	TemplateString string         `json:"template_string"`
	RenameDict     map[string]any `json:"rename_dict"`
	RenderStr      string         `json:"render_str"`
	Updated        bool           `json:"updated,omitempty"`
	UpdatedStr     string         `json:"updated_str,omitempty"`
	Source         string         `json:"source,omitempty"`
	Category       string         `json:"category,omitempty"`
	TMDBID         int            `json:"tmdb_id,omitempty"`
	MediaType      string         `json:"media_type,omitempty"`
	DryRun         bool           `json:"dry_run,omitempty"`
	Stage          string         `json:"stage,omitempty"` // "preview" | "dry_run" | "execute"
}

// TransferRenameResponse 是同步链式重命名 Hook 的单插件返回结果。
type TransferRenameResponse struct {
	Updated    bool           `json:"updated"`
	UpdatedStr string         `json:"updated_str,omitempty"`
	Source     string         `json:"source,omitempty"`
	RenameDict map[string]any `json:"rename_dict,omitempty"`
}

// CronTriggerRequest 是宿主触发插件声明的定时任务时传入的载荷。
type CronTriggerRequest struct {
	JobID     string `json:"job_id"`
	Triggered string `json:"triggered"`
}

// ---------------- 宿主受权能力 DTO（/host/v1/*） ----------------

// KVEntry 表示 plugindata 命名空间中的一条键值记录。
type KVEntry struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
	Found bool   `json:"found"`
}

// DownloaderSnapshot 表示单个下载器实例的实时种子与磁盘空间快照。
type DownloaderSnapshot struct {
	Name          string           `json:"name"`
	Type          string           `json:"type"` // qbittorrent | transmission
	FreeSpace     *float64         `json:"free_space,omitempty"`
	TotalSpace    *float64         `json:"total_space,omitempty"`
	DownloadSpeed float64          `json:"download_speed"`
	UploadSpeed   float64          `json:"upload_speed"`
	Torrents      []map[string]any `json:"torrents"`
	Error         string           `json:"error,omitempty"`
}

// DeleteTorrentRequest 表示请求宿主通过下载器删除单个种子。
type DeleteTorrentRequest struct {
	Downloader  string `json:"downloader"`
	Hash        string `json:"hash"`
	DeleteFiles bool   `json:"delete_files"`
}

// DeleteTorrentResponse 是删种结果。
type DeleteTorrentResponse struct {
	Deleted bool   `json:"deleted"`
	Message string `json:"message,omitempty"`
}

// TransferSafetyItem 表示宿主单次 SQL（transferhistory LEFT JOIN strm_record）返回的已整理安全记录。
type TransferSafetyItem struct {
	TransferID    int64  `json:"transfer_id"`
	DownloadHash  string `json:"download_hash,omitempty"`
	SrcPath       string `json:"src_path"`
	DestPath      string `json:"dest_path,omitempty"`
	DestStorage   string `json:"dest_storage"`
	CloudUploaded bool   `json:"cloud_uploaded"`
	CloudPath     string `json:"cloud_path,omitempty"`
	StrmPath      string `json:"strm_path,omitempty"`
	Status        bool   `json:"status"`
}

// TransferSafetyPage 表示 /host/v1/transfer/safety-index 分页与一致快照响应。
// 保留 items 字段名以兼容历史单次响应解析逻辑。
type TransferSafetyPage struct {
	Items      []TransferSafetyItem `json:"items"`
	SnapshotID string               `json:"snapshot_id,omitempty"`
	NextCursor string               `json:"next_cursor,omitempty"`
	HasMore    bool                 `json:"has_more"`
	Total      int                  `json:"total,omitempty"`
}

// EmbyFolder 表示 Emby 媒体库文件夹信息。
type EmbyFolder struct {
	ID    string `json:"id"`
	RawID string `json:"raw_id,omitempty"`
	Name  string `json:"name"`
}

// EmbyUserSummary 表示 Emby 用户详细或摘要视图。
type EmbyUserSummary struct {
	ID                      string         `json:"id"`
	Name                    string         `json:"name"`
	HasPassword             bool           `json:"has_password"`
	IsAdmin                 bool           `json:"is_admin"`
	IsDisabled              bool           `json:"is_disabled"`
	IsHidden                bool           `json:"is_hidden"`
	EnableAllFolders        bool           `json:"enable_all_folders"`
	EnabledFolders          []string       `json:"enabled_folders"`
	EnableRemoteAccess      bool           `json:"enable_remote_access"`
	EnableDownloading       bool           `json:"enable_downloading"`
	EnableVideoTranscoding  bool           `json:"enable_video_transcoding"`
	EnableAudioTranscoding  bool           `json:"enable_audio_transcoding"`
	SimultaneousStreamLimit int            `json:"simultaneous_stream_limit"`
	LastLoginDate           *string        `json:"last_login_date,omitempty"`
	LastActivityDate        *string        `json:"last_activity_date,omitempty"`
	RawPolicy               map[string]any `json:"raw_policy,omitempty"`
}

// EmbyServerInfo 表示单个 Emby 服务器的用户与媒体库快照。
type EmbyServerInfo struct {
	Name    string            `json:"name"`
	Users   []EmbyUserSummary `json:"users"`
	Folders []EmbyFolder      `json:"folders"`
}

// CreateEmbyUserRequest 请求宿主在 Emby 上新建用户。
type CreateEmbyUserRequest struct {
	Server         string         `json:"server,omitempty"`
	Name           string         `json:"name"`
	Password       string         `json:"password,omitempty"`
	CopyFromUserID string         `json:"copy_from_user_id,omitempty"`
	PolicyUpdates  map[string]any `json:"policy_updates,omitempty"`
}

// CreateEmbyUserResponse 创建 Emby 用户返回。
type CreateEmbyUserResponse struct {
	Success bool             `json:"success"`
	Message string           `json:"message,omitempty"`
	Server  string           `json:"server,omitempty"`
	User    *EmbyUserSummary `json:"user,omitempty"`
}

// UpdateEmbyUserRequest 请求宿主更新 Emby 用户的名称、密码或策略。
type UpdateEmbyUserRequest struct {
	Server         string         `json:"server,omitempty"`
	UserID         string         `json:"user_id"`
	NewName        string         `json:"new_name,omitempty"`
	ChangePassword bool           `json:"change_password,omitempty"`
	NewPassword    string         `json:"new_password,omitempty"`
	PolicyUpdates  map[string]any `json:"policy_updates,omitempty"`
}

// DeleteEmbyUserRequest 请求宿主从 Emby 删除指定用户。
type DeleteEmbyUserRequest struct {
	Server string `json:"server"`
	UserID string `json:"user_id"`
}

// MPUserSummary 表示本地 MoviePilot 用户摘要（不含密码哈希）。
type MPUserSummary struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	IsActive    bool   `json:"is_active"`
	IsSuperuser bool   `json:"is_superuser"`
}

// SetMPUserStatusRequest 启用或禁用本地用户。
type SetMPUserStatusRequest struct {
	Username string `json:"username"`
	IsActive bool   `json:"is_active"`
}

// RenameMPUserRequest 改名全表级联迁移请求。
type RenameMPUserRequest struct {
	OldUsername string `json:"old_username"`
	NewUsername string `json:"new_username"`
}

// DeleteMPUserRequest 删除本地用户请求。
type DeleteMPUserRequest struct {
	Username string `json:"username"`
}

// SubscribeItem 表示订阅记录摘要。
type SubscribeItem struct {
	ID                  int64   `json:"id"`
	Name                string  `json:"name"`
	Year                string  `json:"year,omitempty"`
	Type                string  `json:"type"` // 电影 | 电视剧
	TMDBID              int     `json:"tmdbid,omitempty"`
	DoubanID            string  `json:"doubanid,omitempty"`
	BangumiID           int     `json:"bangumiid,omitempty"`
	Season              *int    `json:"season,omitempty"`
	EpisodeGroup        string  `json:"episode_group,omitempty"`
	Poster              string  `json:"poster,omitempty"`
	Vote                float64 `json:"vote,omitempty"`
	State               string  `json:"state,omitempty"`
	TotalEpisode        *int    `json:"total_episode,omitempty"`
	LackEpisode         *int    `json:"lack_episode,omitempty"`
	BestVersion         bool    `json:"best_version,omitempty"`
	BestVersionFull     bool    `json:"best_version_full,omitempty"`
	ReplaceOldOnUpgrade bool    `json:"replace_old_on_upgrade,omitempty"`
	HoldForBestVersion  bool    `json:"hold_for_best_version,omitempty"`
	UserNote            string  `json:"user_note,omitempty"`
	Date                string  `json:"date,omitempty"`
	LastUpdate          string  `json:"last_update,omitempty"`
	Username            string  `json:"username,omitempty"`
}

// SubscribeHistoryItem 表示已归档完成的订阅历史摘要（含海报/背景图与订阅用户）。
type SubscribeHistoryItem struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Year         string `json:"year,omitempty"`
	Type         string `json:"type"`
	TMDBID       int    `json:"tmdbid,omitempty"`
	Season       int    `json:"season,omitempty"`
	Poster       string `json:"poster,omitempty"`
	Backdrop     string `json:"backdrop,omitempty"`
	Date         string `json:"date,omitempty"`
	Username     string `json:"username,omitempty"`
	EpisodeGroup string `json:"episode_group,omitempty"`
	TotalEpisode int    `json:"total_episode,omitempty"`
}

// SubscribeExistsRequest 校验用户是否已存在同媒体订阅。
type SubscribeExistsRequest struct {
	Username     string `json:"username"`
	Type         string `json:"type"`
	TMDBID       *int   `json:"tmdbid,omitempty"`
	DoubanID     string `json:"doubanid,omitempty"`
	BangumiID    *int   `json:"bangumiid,omitempty"`
	AniListID    *int   `json:"anilistid,omitempty"`
	MediaSource  string `json:"media_source,omitempty"`
	MediaID      string `json:"media_id,omitempty"`
	Season       *int   `json:"season,omitempty"`
	EpisodeGroup string `json:"episode_group,omitempty"`
}

// AddSubscribeRequest 请求宿主正式提交订阅（带 skip_intercept 防止递归审批，带 skip_notify 可跳过核心 subscribeAdded 默认通知）。
type AddSubscribeRequest struct {
	Title               string   `json:"title"`
	Year                string   `json:"year,omitempty"`
	Type                string   `json:"type"`
	Keyword             string   `json:"keyword,omitempty"`
	TMDBID              *int     `json:"tmdbid,omitempty"`
	IMDBID              string   `json:"imdbid,omitempty"`
	TVDBID              *int     `json:"tvdbid,omitempty"`
	DoubanID            string   `json:"doubanid,omitempty"`
	BangumiID           *int     `json:"bangumiid,omitempty"`
	AniListID           *int     `json:"anilistid,omitempty"`
	MediaIDRaw          string   `json:"mediaid,omitempty"`
	MediaSource         string   `json:"media_source,omitempty"`
	MediaID             string   `json:"media_id,omitempty"`
	EpisodeGroup        string   `json:"episode_group,omitempty"`
	Season              *int     `json:"season,omitempty"`
	Poster              string   `json:"poster,omitempty"`
	Backdrop            string   `json:"backdrop,omitempty"`
	Vote                *float64 `json:"vote,omitempty"`
	Description         string   `json:"description,omitempty"`
	TotalEpisode        *int     `json:"total_episode,omitempty"`
	StartEpisode        *int     `json:"start_episode,omitempty"`
	Sites               []int64  `json:"sites,omitempty"`
	FilterGroups        []string `json:"filter_groups,omitempty"`
	Downloader          string   `json:"downloader,omitempty"`
	SavePath            string   `json:"save_path,omitempty"`
	TargetStorage       string   `json:"target_storage,omitempty"`
	Quality             string   `json:"quality,omitempty"`
	Resolution          string   `json:"resolution,omitempty"`
	Effect              string   `json:"effect,omitempty"`
	ReleaseGroup        string   `json:"release_group,omitempty"`
	Include             string   `json:"include,omitempty"`
	Exclude             string   `json:"exclude,omitempty"`
	CustomWords         string   `json:"custom_words,omitempty"`
	BestVersion         int      `json:"best_version,omitempty"`
	BestVersionFull     bool     `json:"best_version_full,omitempty"`
	HoldForBestVersion  bool     `json:"hold_for_best_version,omitempty"`
	ReplaceOldOnUpgrade bool     `json:"replace_old_on_upgrade,omitempty"`
	SearchIMDBID        bool     `json:"search_imdbid,omitempty"`
	SkipLibraryCheck    bool     `json:"skip_library_check,omitempty"`
	UserNote            string   `json:"user_note,omitempty"`
	Username            string   `json:"username"`
	ExistOK             bool     `json:"exist_ok"`
	OwnerScope          bool     `json:"owner_scope"`
	SkipIntercept       bool     `json:"skip_intercept"`
	SkipNotify          bool     `json:"skip_notify,omitempty"`
}

// SetSubscribeStateRequest 批量暂停或恢复指定订阅 ID。
type SetSubscribeStateRequest struct {
	IDs   []int64 `json:"ids"`
	State string  `json:"state"` // R | S
}

// SetSubscribeStateResponse 返回状态更新结果。
type SetSubscribeStateResponse struct {
	UpdatedIDs []int64          `json:"updated_ids,omitempty"`
	FailedIDs  map[int64]string `json:"failed_ids,omitempty"`
}

// RemoveSubscribesRequest 按订阅 ID 批量取消订阅。
type RemoveSubscribesRequest struct {
	IDs []int64 `json:"ids"`
}

// RemoveSubscribesResponse 返回按 ID 删除订阅结果。
type RemoveSubscribesResponse struct {
	DeletedIDs []int64          `json:"deleted_ids,omitempty"`
	FailedIDs  map[int64]string `json:"failed_ids,omitempty"`
}

// MediaLibraryExistsRequest 请求宿主核验某影视或指定季是否已在媒体库存在。
type MediaLibraryExistsRequest struct {
	Type         string `json:"type"` // 电影 | 电视剧
	Title        string `json:"title,omitempty"`
	Year         string `json:"year,omitempty"`
	TMDBID       int    `json:"tmdb_id,omitempty"`
	IMDBID       string `json:"imdb_id,omitempty"`
	DoubanID     string `json:"douban_id,omitempty"`
	BangumiID    int    `json:"bangumi_id,omitempty"`
	Season       *int   `json:"season,omitempty"`
	TotalEpisode int    `json:"total_episode,omitempty"`
}

// MediaLibraryExistsResponse 返回媒体库存在性详情。
type MediaLibraryExistsResponse struct {
	Exists           bool   `json:"exists"`                     // 电影已存在，或剧集目标季已有至少 1 集入库
	Complete         bool   `json:"complete"`                   // 电影已存在，或剧集目标季已完整覆盖 total_episode
	ExistingEpisodes []int  `json:"existing_episodes,omitempty"`
	Verified         bool   `json:"verified"`                   // 本次是否真正完成了可信媒体库核验（实时媒体服可达或本地快照非空）
	LibrarySource    string `json:"library_source,omitempty"`   // mediaserver_live | mediaserver_cache | transfer_history | unavailable
	Reason           string `json:"reason,omitempty"`           // 核验结果或不可用原因说明
}

// MetadataOptionsResponse 返回插件配置弹窗所需的宿主只读选项（不含任何凭据）。
type MetadataOptionsResponse struct {
	FilterGroups     []string `json:"filter_groups,omitempty"`
	Downloaders      []string `json:"downloaders,omitempty"`
	TargetStorages   []string `json:"target_storages,omitempty"`
	ProxyEnabled     bool     `json:"proxy_enabled"`
	LibraryReady     bool     `json:"library_ready"`
	LibraryItemCount int64    `json:"library_item_count"`
	MediaServerCount int      `json:"media_server_count"`
}

// MediaSearchRequest 请求宿主复用内置元数据通道搜索或按外部 ID 解析详情。
type MediaSearchRequest struct {
	Source    string `json:"source,omitempty"` // ""(自动) | tmdb | douban | bangumi
	MediaID   string `json:"media_id,omitempty"`
	Keyword   string `json:"keyword,omitempty"`
	Type      string `json:"type,omitempty"` // 电影 | 电视剧
	Year      string `json:"year,omitempty"`
	TMDBID    int    `json:"tmdb_id,omitempty"`
	DoubanID  string `json:"douban_id,omitempty"`
	BangumiID int    `json:"bangumi_id,omitempty"`
	Limit     int    `json:"limit,omitempty"`
}

// MediaCandidate 描述标准化影视识别/搜索候选条目。
type MediaCandidate struct {
	Title         string         `json:"title"`
	OriginalTitle string         `json:"original_title,omitempty"`
	Year          string         `json:"year,omitempty"`
	Type          string         `json:"type"` // 电影 | 电视剧
	TMDBID        int            `json:"tmdb_id,omitempty"`
	IMDBID        string         `json:"imdb_id,omitempty"`
	DoubanID      string         `json:"douban_id,omitempty"`
	BangumiID     int            `json:"bangumi_id,omitempty"`
	Poster        string         `json:"poster,omitempty"`
	Backdrop      string         `json:"backdrop,omitempty"`
	Overview      string         `json:"overview,omitempty"`
	Vote          float64        `json:"vote,omitempty"`
	Genres        []string       `json:"genres,omitempty"`
	Seasons       map[int][]int  `json:"seasons,omitempty"`
	Extra         map[string]any `json:"extra,omitempty"`
}

// MediaSearchResponse 返回候选列表。
type MediaSearchResponse struct {
	Items []MediaCandidate `json:"items"`
}

// NetFetchRequest 请求宿主代发受控外网 HTTP 请求（SSRF 护栏，可选复用宿主全局代理，凭据不出宿主）。
type NetFetchRequest struct {
	Method         string            `json:"method,omitempty"` // GET | POST
	URL            string            `json:"url"`
	Headers        map[string]string `json:"headers,omitempty"`
	Body           string            `json:"body,omitempty"`
	UseProxy       bool              `json:"use_proxy,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
}

// NetFetchResponse 返回外网代发响应。
type NetFetchResponse struct {
	StatusCode  int               `json:"status_code"`
	ContentType string            `json:"content_type,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Body        string            `json:"body"`
}

// AddSubscribeResponse 正式提交订阅返回。
type AddSubscribeResponse struct {
	Success     bool   `json:"success"`
	SubscribeID int64  `json:"subscribe_id,omitempty"`
	Message     string `json:"message,omitempty"`
}

// DeleteUserSubscribesRequest 删除指定用户的全部个人订阅并广播 SubscribeDeleted。
type DeleteUserSubscribesRequest struct {
	Username string `json:"username"`
}

// DeleteUserSubscribesResponse 返回清理条数与已删 ID 列表。
type DeleteUserSubscribesResponse struct {
	DeletedCount int     `json:"deleted_count"`
	DeletedIDs   []int64 `json:"deleted_ids,omitempty"`
}

// NotifyButton 描述消息交互内联按钮。
type NotifyButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
	URL          string `json:"url,omitempty"`
}

// NotifyMessageRequest 发送或原地编辑通知请求。
type NotifyMessageRequest struct {
	Channel   string           `json:"channel,omitempty"` // telegram | wechat | apppush | webhook
	Source    string           `json:"source,omitempty"`
	MType     string           `json:"mtype,omitempty"`
	Title     string           `json:"title"`
	Text      string           `json:"text"`
	Image     string           `json:"image,omitempty"`
	Link      string           `json:"link,omitempty"`
	UserID    string           `json:"userid,omitempty"`
	ChatID    string           `json:"chat_id,omitempty"`
	MessageID string           `json:"message_id,omitempty"`
	Buttons   [][]NotifyButton `json:"buttons,omitempty"`
}

// NotifySendResponse 返回发信渠道与用于后续原地编辑的 message_id。
type NotifySendResponse struct {
	Success   bool   `json:"success"`
	Source    string `json:"source,omitempty"`
	ChatID    string `json:"chat_id,omitempty"`
	MessageID string `json:"message_id,omitempty"`
	Message   string `json:"message,omitempty"`
}

// CheckTGApproverRequest 请求宿主判定某个 Telegram 点击者是否具备审批管理员权限。
type CheckTGApproverRequest struct {
	UserID       string `json:"userid"`
	Username     string `json:"username,omitempty"`
	Source       string `json:"source,omitempty"`
	PluginChatID string `json:"plugin_chat_id,omitempty"`
}

// CheckTGApproverResponse 审批权限核验结果。
type CheckTGApproverResponse struct {
	Authorized bool `json:"authorized"`
}

// ---------------- 阶段 B：海拉鲁级能力桥 DTO ----------------

// DirectoryMapping 表示宿主已配置的下载/媒体库/STRM 目录映射（只含路径与存储类型，不含任何凭据）。
type DirectoryMapping struct {
	Name            string `json:"name"`
	Storage         string `json:"storage"`                   // local | u115 | ...
	LibraryStorage  string `json:"library_storage,omitempty"` // local | u115 | ...
	DownloadPath    string `json:"download_path,omitempty"`
	LibraryPath     string `json:"library_path,omitempty"`
	StrmPath        string `json:"strm_path,omitempty"`
	MediaType       string `json:"media_type,omitempty"`
	MediaCategory   string `json:"media_category,omitempty"`
	MonitorType     string `json:"monitor_type,omitempty"`
	TransferType    string `json:"transfer_type,omitempty"`
}

// StorageEntry 表示媒体库/存储目录中的单个文件或目录条目。
type StorageEntry struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	IsDir    bool   `json:"is_dir"`
	Size     int64  `json:"size,omitempty"`
	ModTime  int64  `json:"mod_time,omitempty"` // Unix 秒
	Storage  string `json:"storage,omitempty"`
	FileID   string `json:"file_id,omitempty"`
	PickCode string `json:"pick_code,omitempty"`
}

// StorageReadURLResponse 表示 115 等云端存储由宿主签发的短时 Range 流 URL（有效期 ≤ 5 分钟，经 Neo-Warp 转发，不含 Cookie）。
type StorageReadURLResponse struct {
	URL         string `json:"url"`
	ExpiresAt   int64  `json:"expires_at"` // Unix 秒
	ContentType string `json:"content_type,omitempty"`
	Size        int64  `json:"size,omitempty"`
	Storage     string `json:"storage,omitempty"`
}

// StorageWriteTarget 枚举。
const (
	StorageWriteTargetLibraryLocal = "library_local"
	StorageWriteTargetStrmDir      = "strm_dir"
	StorageWriteTargetCloud        = "cloud"
)

// StorageWriteRequest 表示向媒体库根目录写入字幕、封面或 NFO 的请求（扩展名白名单 + ≤20MB + 根内校验）。
type StorageWriteRequest struct {
	Target        string `json:"target"`                   // library_local | strm_dir | cloud
	Storage       string `json:"storage,omitempty"`        // cloud 写入时可选存储 slug（如 u115）
	Path          string `json:"path"`                     // 目标绝对路径（必须位于已配置对应根内且禁止 ..）
	ContentBase64 string `json:"content_base64,omitempty"` // JSON 模式传入内容
	Overwrite     bool   `json:"overwrite,omitempty"`
}

// StorageWriteResponse 写回结果。
type StorageWriteResponse struct {
	Success bool   `json:"success"`
	Path    string `json:"path"`
	Target  string `json:"target"`
	Size    int64  `json:"size"`
	Message string `json:"message,omitempty"`
}

// MediaRecognizeRequest 请求宿主调用 NeoLex v2 识别文件名或路径（可选补充年份/类型/TMDBID/豆瓣ID/季数）。
type MediaRecognizeRequest struct {
	Title     string   `json:"title"`
	Subtitle  string   `json:"subtitle,omitempty"`
	Path      string   `json:"path,omitempty"`
	DirChain  []string `json:"dir_chain,omitempty"`
	IsFile    bool     `json:"is_file,omitempty"`
	Year      string   `json:"year,omitempty"`
	MediaType string   `json:"media_type,omitempty"` // 电影 | 电视剧 | movie | tv
	TMDBID    int      `json:"tmdb_id,omitempty"`
	DoubanID  string   `json:"douban_id,omitempty"`
	Season    *int     `json:"season,omitempty"`
}

// MediaRecognizeResponse 返回 NeoLex v2 识别后的结构化媒体信息。
type MediaRecognizeResponse struct {
	Title           string           `json:"title,omitempty"`
	EnTitle         string           `json:"en_title,omitempty"`
	OriginalTitle   string           `json:"original_title,omitempty"`
	Year            string           `json:"year,omitempty"`
	Type            string           `json:"type,omitempty"` // 电影 | 电视剧
	Season          *int             `json:"season,omitempty"`
	Episode         *int             `json:"episode,omitempty"`
	EpisodeEnd      *int             `json:"episode_end,omitempty"`
	Resolution      string           `json:"resolution,omitempty"`
	VideoCodec      string           `json:"video_codec,omitempty"`
	AudioCodec      string           `json:"audio_codec,omitempty"`
	ReleaseGroup    string           `json:"release_group,omitempty"`
	TMDBID          int              `json:"tmdb_id,omitempty"`
	IMDBID          string           `json:"imdb_id,omitempty"`
	DoubanID        string           `json:"douban_id,omitempty"`
	Poster          string           `json:"poster,omitempty"`
	Backdrop        string           `json:"backdrop,omitempty"`
	Overview        string           `json:"overview,omitempty"`
	VoteAverage     float64          `json:"vote_average,omitempty"`
	NumberOfSeasons int              `json:"number_of_seasons,omitempty"`
	Seasons         []map[string]any `json:"seasons,omitempty"`
	Genres          []string         `json:"genres,omitempty"`
	GenreIDs        []int            `json:"genre_ids,omitempty"`
	Category        string           `json:"category,omitempty"`
	Extra           map[string]any   `json:"extra,omitempty"`
}

// TMDBMetadataResponse 返回复用宿主 TMDB 缓存与代理查得的元数据（严禁包含 API Key）。
type TMDBMetadataResponse struct {
	MediaType       string           `json:"media_type"` // movie | tv
	TMDBID          int              `json:"tmdb_id"`
	Title           string           `json:"title"`
	OriginalTitle   string           `json:"original_title,omitempty"`
	Year            string           `json:"year,omitempty"`
	Overview        string           `json:"overview,omitempty"`
	PosterPath      string           `json:"poster_path,omitempty"`
	BackdropPath    string           `json:"backdrop_path,omitempty"`
	VoteAverage     float64          `json:"vote_average,omitempty"`
	IMDBID          string           `json:"imdb_id,omitempty"`
	Genres          []string         `json:"genres,omitempty"`
	GenreIDs        []int            `json:"genre_ids,omitempty"`
	NumberOfSeasons int              `json:"number_of_seasons,omitempty"`
	Seasons         []map[string]any `json:"seasons,omitempty"`
	Raw             map[string]any   `json:"raw,omitempty"`
}

// MediaExistsRequest 查询媒体库（Emby/Jellyfin/本地快照/近期整理）是否已存在影片或缺失集数。
type MediaExistsRequest struct {
	Type   string `json:"type"` // 电影 | 电视剧 | movie | tv
	Title  string `json:"title,omitempty"`
	Year   string `json:"year,omitempty"`
	TMDBID int    `json:"tmdb_id,omitempty"`
	IMDBID string `json:"imdb_id,omitempty"`
	Season *int   `json:"season,omitempty"`
}

// MediaExistsResponse 返回媒体库存在性快照（电影存在标识及剧集每季已有集号列表）。
type MediaExistsResponse struct {
	MovieExists    bool          `json:"movie_exists"`
	SeasonEpisodes map[int][]int `json:"season_episodes,omitempty"`
	QueriedLive    bool          `json:"queried_live,omitempty"`
}

// DoubanMetadataResponse 返回复用宿主 DoubanClient 查得的豆瓣条目详情与限流信号。
type DoubanMetadataResponse struct {
	DoubanID      string   `json:"douban_id"`
	Title         string   `json:"title,omitempty"`
	OriginalTitle string   `json:"original_title,omitempty"`
	Year          string   `json:"year,omitempty"`
	MediaType     string   `json:"media_type,omitempty"` // movie | tv
	PosterPath    string   `json:"poster_path,omitempty"`
	Overview      string   `json:"overview,omitempty"`
	VoteAverage   float64  `json:"vote_average,omitempty"`
	IMDBID        string   `json:"imdb_id,omitempty"`
	Genres        []string `json:"genres,omitempty"`
	RateLimited   bool     `json:"rate_limited,omitempty"`
	Error         string   `json:"error,omitempty"`
}

// TMDBMatchRequest 按标题、年份、媒体类型与季数在宿主 TMDB 侧匹配最佳条目详情。
type TMDBMatchRequest struct {
	Name      string `json:"name"`
	Year      string `json:"year,omitempty"`
	MediaType string `json:"media_type,omitempty"` // movie | tv | 电影 | 电视剧
	Season    *int   `json:"season,omitempty"`
}

// RSSFetchRequest 请求宿主抓取 RSS XML（use_proxy=true 时复用系统 PROXY_HOST，凭据不出宿主）。
type RSSFetchRequest struct {
	URL        string `json:"url"`
	UseProxy   bool   `json:"use_proxy,omitempty"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
}

// RSSFetchResponse 返回抓取到的 RSS 原始文本内容。
type RSSFetchResponse struct {
	StatusCode  int    `json:"status_code"`
	ContentType string `json:"content_type,omitempty"`
	Body        string `json:"body"`
}

// TransferHistoryEntry 表示整理历史游标分页的单条记录（供事件丢失补偿）。
type TransferHistoryEntry struct {
	ID            int64  `json:"id"`
	SrcPath       string `json:"src_path"`
	SrcStorage    string `json:"src_storage,omitempty"`
	DestPath      string `json:"dest_path,omitempty"`
	DestStorage   string `json:"dest_storage,omitempty"`
	Mode          string `json:"mode,omitempty"`
	Type          string `json:"type,omitempty"`
	Title         string `json:"title,omitempty"`
	Year          string `json:"year,omitempty"`
	TMDBID        int    `json:"tmdb_id,omitempty"`
	IMDBID        string `json:"imdb_id,omitempty"`
	Season        string `json:"season,omitempty"`
	Episode       string `json:"episode,omitempty"`
	Status        bool   `json:"status"`
	ErrMsg        string `json:"errmsg,omitempty"`
	Date          string `json:"date,omitempty"`
	DownloadHash  string `json:"download_hash,omitempty"`
	StrmPath      string `json:"strm_path,omitempty"`
	CloudPath     string `json:"cloud_path,omitempty"`
	CloudUploaded bool   `json:"cloud_uploaded,omitempty"`
}

// TransferHistoryPage 是 GET /host/v1/transfer/history?since_id= 的分页响应。
type TransferHistoryPage struct {
	Items   []TransferHistoryEntry `json:"items"`
	LastID  int64                  `json:"last_id"`
	HasMore bool                   `json:"has_more"`
}

// SiteSummary 是脱敏后的站点摘要（强类型白名单投影：严禁包含 Cookie、UA、Token、Proxy、Passkey）。
type SiteSummary struct {
	ID      int64  `json:"id"`
	Name    string `json:"name"`
	Domain  string `json:"domain"`
	Enabled bool   `json:"enabled"`
	Public  bool   `json:"public,omitempty"`
	RSS     bool   `json:"rss,omitempty"`
}

// SiteFetchRequest 请求宿主代表指定站点发起受控 HTTP 请求（自动注入站点 Cookie、UA 与代理，凭据永不出宿主）。
type SiteFetchRequest struct {
	SiteID         int64             `json:"site_id"`
	Method         string            `json:"method,omitempty"` // GET | POST（默认 GET）
	URL            string            `json:"url,omitempty"`    // 相对路径或同域完整 URL；空值默认站点主地址
	Headers        map[string]string `json:"headers,omitempty"`
	Body           string            `json:"body,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
}

// SiteFetchResponse 返回站点代发响应（已剥离 Set-Cookie 等敏感响应头；FinalURL 仅含脱敏后的 scheme://host/path）。
type SiteFetchResponse struct {
	StatusCode  int               `json:"status_code"`
	FinalURL    string            `json:"final_url,omitempty"`
	ContentType string            `json:"content_type,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Body        string            `json:"body"`
}

// 媒体服刷新模式常量。
const (
	RefreshModeByPath        = "by_path"
	RefreshModeItem          = "item"
	RefreshModeLibrary       = "library"
	RefreshModeScheduledTask = "scheduled_task"
)

// MediaServerRefreshRequest 请求宿主刷新 Emby / Jellyfin / Plex（API Key 留在宿主）。
type MediaServerRefreshRequest struct {
	Server    string `json:"server,omitempty"`
	Mode      string `json:"mode"` // by_path | item | library | scheduled_task
	Path      string `json:"path,omitempty"`
	ItemID    string `json:"item_id,omitempty"`
	LibraryID string `json:"library_id,omitempty"`
	TaskName  string `json:"task_name,omitempty"` // 如 ScanExternalTrackTask
	MediaType string `json:"media_type,omitempty"`
}

// MediaServerRefreshResponse 媒体服刷新执行结果。
type MediaServerRefreshResponse struct {
	Success bool   `json:"success"`
	Server  string `json:"server,omitempty"`
	Mode    string `json:"mode,omitempty"`
	Message string `json:"message,omitempty"`
}
