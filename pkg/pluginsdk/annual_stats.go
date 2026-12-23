package pluginsdk

// ---------------- 年度报告三源只读统计能力契约（MoviePilot / Emby / Plex） ----------------

// AnnualServerUser 表示媒体服务器中的脱敏用户条目（用于超管视角切换与用户名自动映射）。
type AnnualServerUser struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	IsAdmin bool   `json:"is_admin,omitempty"`
}

// AnnualMediaServerOverview 表示宿主已配置的媒体服务器实例概览（零凭据、零内网地址）。
type AnnualMediaServerOverview struct {
	Name    string             `json:"name"`
	Type    string             `json:"type"` // emby | jellyfin | plex
	Enabled bool               `json:"enabled"`
	Users   []AnnualServerUser `json:"users,omitempty"`
}

// AnnualNamedCount 是通用的分组聚合统计项（流派、字幕组、客户端、存储、分区、编码等）。
type AnnualNamedCount struct {
	Name     string  `json:"name"`
	Count    int     `json:"count"`
	Seconds  int64   `json:"seconds,omitempty"`
	Bytes    int64   `json:"bytes,omitempty"`
	SharePct float64 `json:"share_pct,omitempty"`
	Privacy  bool    `json:"privacy,omitempty"` // 为 true 时前端在隐私模式下施加 .mp-privacy 模糊
}

// AnnualMonthlyPoint 表示 12 个月度序列中的单月聚合点（附当月代表作封面，驱动四季/月度胶片带）。
type AnnualMonthlyPoint struct {
	Month          string `json:"month"` // "01".."12" 或 "YYYY-MM"
	Count          int    `json:"count"`
	SecondaryCount int    `json:"secondary_count,omitempty"`
	Seconds        int64  `json:"seconds,omitempty"`
	Bytes          int64  `json:"bytes,omitempty"`
	TopTitle       string `json:"top_title,omitempty"`
	TopPosterURL   string `json:"top_poster_url,omitempty"`
}

// AnnualTicketMilestone 表示具有仪式感的时间锚点纪念票根（年度初遇、年度收官、最晚不眠散场、首笔入库）。
type AnnualTicketMilestone struct {
	Label       string `json:"label"`
	Date        string `json:"date"`                  // YYYY-MM-DD
	Clock       string `json:"clock,omitempty"`       // HH:MM
	Title       string `json:"title"`                 // 作品名称
	Subtitle    string `json:"subtitle,omitempty"`    // 集名或附加规格说明
	MediaType   string `json:"media_type,omitempty"`  // movie | tv
	Client      string `json:"client,omitempty"`      // 播放客户端或目标存储
	PosterURL   string `json:"poster_url,omitempty"`  // 宿主同源短时签名海报 URL
	BackdropURL string `json:"backdrop_url,omitempty"`
	DurationMin int    `json:"duration_min,omitempty"`
}

// AnnualMediaPosterItem 表示带宿主同源签名海报与剧照的核心代表作条目（驱动流光巨幕、珠光扇面与分享长海报）。
type AnnualMediaPosterItem struct {
	ItemID        string   `json:"item_id,omitempty"`
	TMDBID        int      `json:"tmdb_id,omitempty"`
	MediaType     string   `json:"media_type"` // movie | tv
	Title         string   `json:"title"`
	OriginalTitle string   `json:"original_title,omitempty"`
	Year          string   `json:"year,omitempty"`
	Rating        float64  `json:"rating,omitempty"`
	Genres        []string `json:"genres,omitempty"`
	PosterURL     string   `json:"poster_url,omitempty"`   // /api/v1/plugin/artwork?token=...
	BackdropURL   string   `json:"backdrop_url,omitempty"` // /api/v1/plugin/artwork?token=...
	WatchSeconds  int64    `json:"watch_seconds,omitempty"`
	PlayCount     int      `json:"play_count,omitempty"`
	EpisodeCount  int      `json:"episode_count,omitempty"`
	DirectPlayPct float64  `json:"direct_play_pct,omitempty"`
	BitrateMbps   float64  `json:"bitrate_mbps,omitempty"`
	SizeBytes     int64    `json:"size_bytes,omitempty"`
	WashCount     int      `json:"wash_count,omitempty"`
	LibraryName   string   `json:"library_name,omitempty"`
	AddedDate     string   `json:"added_date,omitempty"`
	Specs               []string `json:"specs,omitempty"`
	HighlightNote       string   `json:"highlight_note,omitempty"`
	PosterNeedsPortrait bool     `json:"-"` // 宿主内部标记：仅来自 transferhistory/downloadhistory.image（常为 16:9 backdrop），需由 TMDB 详情纠偏为 2:3 竖版海报
}

// AnnualUserRankItem 表示超管全服总览下的成员活跃度排行项（普通成员视角物理不返回）。
type AnnualUserRankItem struct {
	UserID       string  `json:"user_id"`
	UserName     string  `json:"user_name"`
	WatchSeconds int64   `json:"watch_seconds"`
	Sessions     int     `json:"sessions"`
	ActiveDays   int     `json:"active_days,omitempty"`
	TopGenre     string  `json:"top_genre,omitempty"`
	TopTitle     string  `json:"top_title,omitempty"`
	SharePct     float64 `json:"share_pct,omitempty"`
}

// AnnualTasteProfile 汇总流派、影史年代跨度、制片地区、厂牌及常驻影人画像。
type AnnualTasteProfile struct {
	TopGenres    []AnnualNamedCount `json:"top_genres,omitempty"`
	Decades      []AnnualNamedCount `json:"decades,omitempty"`
	TopCountries []AnnualNamedCount `json:"top_countries,omitempty"`
	TopStudios   []AnnualNamedCount `json:"top_studios,omitempty"`
	OldestYear   int                `json:"oldest_year,omitempty"`
	OldestTitle  string             `json:"oldest_title,omitempty"`
	NewestYear   int                `json:"newest_year,omitempty"`
	NewestTitle  string             `json:"newest_title,omitempty"`
	SpanYears    int                `json:"span_years,omitempty"`
	TopActors    []AnnualNamedCount `json:"top_actors,omitempty"`
	TopDirectors []AnnualNamedCount `json:"top_directors,omitempty"`
}

// AnnualCircadianProfile 汇总 24 小时昼夜作息、星期分布与最晚散场票根。
type AnnualCircadianProfile struct {
	HourlySessions    [24]int                `json:"hourly_sessions"`
	HourlySeconds     [24]int64              `json:"hourly_seconds,omitempty"`
	WeekdaySessions   [7]int                 `json:"weekday_sessions"` // 0=周一 .. 6=周日
	WeekdaySeconds    [7]int64               `json:"weekday_seconds,omitempty"`
	NightOwlPct       float64                `json:"night_owl_pct"` // 23:00-04:59 深夜占比
	PrimeHour         int                    `json:"prime_hour"`
	LatestNightTicket *AnnualTicketMilestone `json:"latest_night_ticket,omitempty"`
	FirstWatchTicket  *AnnualTicketMilestone `json:"first_watch_ticket,omitempty"`
	LastWatchTicket   *AnnualTicketMilestone `json:"last_watch_ticket,omitempty"`
}

// ==================== 1. MoviePilot 年度统计契约 ====================

// MPAnnualStatsQuery 请求宿主原地聚合 MoviePilot 年度自动化运维与云端馆藏统计。
type MPAnnualStatsQuery struct {
	StartDate string `json:"start_date"`         // YYYY-MM-DD（空表示不限起点）
	EndDate   string `json:"end_date"`           // YYYY-MM-DD（空表示至今日）
	Username  string `json:"username,omitempty"` // 非空时仅聚合该成员的订阅与求片记录，且物理剔除全站 PT/存储明细
}

// MPAnnualTransferStats 汇总 transferhistory 整理入库战报。
type MPAnnualTransferStats struct {
	TotalCount          int                    `json:"total_count"`
	SuccessCount        int                    `json:"success_count"`
	MovieCount          int                    `json:"movie_count"`
	TVFileCount         int                    `json:"tv_file_count"`
	UniqueWorks         int                    `json:"unique_works"`
	TotalBytes          int64                  `json:"total_bytes"`
	Monthly             []AnnualMonthlyPoint   `json:"monthly"`
	DailyCounts         map[string]int         `json:"daily_counts,omitempty"` // YYYY-MM-DD -> 入库次数（供 365 天热力图）
	HourlyCounts        [24]int                `json:"hourly_counts,omitempty"`
	NightTotal          int                    `json:"night_total,omitempty"`
	NightRatio          float64                `json:"night_ratio,omitempty"`
	ActiveDays          int                    `json:"active_days"`
	MaxStreakDays       int                    `json:"max_streak_days"`
	PeakDay             string                 `json:"peak_day,omitempty"`
	PeakDayCount        int                    `json:"peak_day_count,omitempty"`
	StorageFlows        []AnnualNamedCount     `json:"storage_flows,omitempty"`
	TopModes            []AnnualNamedCount     `json:"top_modes,omitempty"`
	TopCategories       []AnnualNamedCount     `json:"top_categories,omitempty"`
	OldestYear          int                    `json:"oldest_year,omitempty"`
	OldestTitle         string                 `json:"oldest_title,omitempty"`
	NewestYear          int                    `json:"newest_year,omitempty"`
	NewestTitle         string                 `json:"newest_title,omitempty"`
	FirstTransfer       *AnnualTicketMilestone `json:"first_transfer,omitempty"`
	LatestTransfer      *AnnualTicketMilestone `json:"latest_transfer,omitempty"`
	LatestNightTransfer *AnnualTicketMilestone `json:"latest_night_transfer,omitempty"`
}

// MPAnnualDownloadStats 汇总 downloadhistory 抓种、制作组致敬榜与渠道求片。
type MPAnnualDownloadStats struct {
	TotalGrabs      int                `json:"total_grabs"`
	MovieGrabs      int                `json:"movie_grabs"`
	TVGrabs         int                `json:"tv_grabs"`
	WashGrabs       int                `json:"wash_grabs"` // 同作品多次升级抓种或命中洗版规则次数
	HourlyCounts    [24]int            `json:"hourly_counts,omitempty"`
	NightGrabs      int                `json:"night_grabs,omitempty"`
	TopGroups       []AnnualNamedCount `json:"top_groups,omitempty"`
	TopSites        []AnnualNamedCount `json:"top_sites,omitempty"`
	TopDownloaders  []AnnualNamedCount `json:"top_downloaders,omitempty"`
	ChannelRequests []AnnualNamedCount `json:"channel_requests,omitempty"`
}

// MPAnnualEcosystemStats 汇总实例同行天数、工作流执行、MCP 外部智能体接入与插件生态。
type MPAnnualEcosystemStats struct {
	CompanionSince    string `json:"companion_since,omitempty"`
	CompanionDays     int    `json:"companion_days,omitempty"`
	WorkflowRuns      int    `json:"workflow_runs,omitempty"`
	MCPActiveClients  int    `json:"mcp_active_clients,omitempty"`
	EnabledPlugins    int    `json:"enabled_plugins,omitempty"`
	OldestPluginName  string `json:"oldest_plugin_name,omitempty"`
	OldestPluginSince string `json:"oldest_plugin_since,omitempty"`
}

// MPAnnualSubscribeStats 汇总 subscribe + subscribehistory 追更与洗版达成战绩。
type MPAnnualSubscribeStats struct {
	ActiveCount      int                     `json:"active_count"`
	CreatedInPeriod  int                     `json:"created_in_period"`
	ArchivedInPeriod int                     `json:"archived_in_period"`
	BestVersionCount int                     `json:"best_version_count"`
	AvgVote          float64                 `json:"avg_vote"`
	TopWorks         []AnnualMediaPosterItem `json:"top_works,omitempty"`
}

// MPAnnualSiteStats 汇总 siteuserdata 时间窗内净增上传、魔力与期末保种里程碑（仅超管且获授 site:read 可见）。
type MPAnnualSiteStats struct {
	ActiveSiteCount    int                `json:"active_site_count"`
	NetUploadBytes     int64              `json:"net_upload_bytes"`
	NetDownloadBytes   int64              `json:"net_download_bytes"`
	NetBonus           float64            `json:"net_bonus"`
	TotalSeedingCount  int                `json:"total_seeding_count"`
	TotalSeedingBytes  int64              `json:"total_seeding_bytes"`
	MonthlyUploadBytes []int64            `json:"monthly_upload_bytes,omitempty"`
	SiteRankings       []AnnualNamedCount `json:"site_rankings,omitempty"`
}

// MPAnnualStatsResponse 是 /host/v1/stats/mp-annual 的响应载荷。
type MPAnnualStatsResponse struct {
	AvailableYears []int                       `json:"available_years"`
	Servers        []AnnualMediaServerOverview `json:"servers,omitempty"`
	Transfer       *MPAnnualTransferStats      `json:"transfer,omitempty"`
	Download       *MPAnnualDownloadStats      `json:"download,omitempty"`
	Subscribe      *MPAnnualSubscribeStats     `json:"subscribe,omitempty"`
	Sites          *MPAnnualSiteStats          `json:"sites,omitempty"`
	Ecosystem      *MPAnnualEcosystemStats     `json:"ecosystem,omitempty"`
	TopWorks       []AnnualMediaPosterItem     `json:"top_works,omitempty"` // 综合自动化代表作海报墙
}

// ==================== 2. Emby / Jellyfin 年度统计契约 ====================

// EmbyAnnualStatsQuery 请求宿主采集指定 Emby / Jellyfin 实例的年度观影与馆藏统计。
type EmbyAnnualStatsQuery struct {
	Server    string `json:"server,omitempty"`
	UserID    string `json:"user_id,omitempty"`  // 空表示全服汇总；非空锁定单用户
	Username  string `json:"username,omitempty"` // UserID 为空且 Username 非空时按用户名不区分大小写匹配单用户
	StartDate string `json:"start_date"`         // YYYY-MM-DD
	EndDate   string `json:"end_date"`           // YYYY-MM-DD
}

// EmbyAnnualLibrarySummary 汇总 Emby 媒体服馆藏统计。
type EmbyAnnualLibrarySummary struct {
	MovieTotal   int                `json:"movie_total"`
	SeriesTotal  int                `json:"series_total"`
	EpisodeTotal int                `json:"episode_total"`
	LibraryCount int                `json:"library_count"`
	Libraries    []AnnualNamedCount `json:"libraries,omitempty"`
}

// EmbyAnnualWatchOverview 汇总 Emby 播放总览与打卡序列。
type EmbyAnnualWatchOverview struct {
	TotalWatchSeconds int64                `json:"total_watch_seconds"`
	TotalSessions     int                  `json:"total_sessions"`
	UniqueMovies      int                  `json:"unique_movies"`
	UniqueSeries      int                  `json:"unique_series"`
	WatchedEpisodes   int                  `json:"watched_episodes"`
	ActiveDays        int                  `json:"active_days"`
	MaxStreakDays     int                  `json:"max_streak_days"`
	PeakDay           string               `json:"peak_day,omitempty"`
	PeakDaySeconds    int64                `json:"peak_day_seconds,omitempty"`
	DailySeconds      map[string]int64     `json:"daily_seconds,omitempty"`
	Monthly           []AnnualMonthlyPoint `json:"monthly,omitempty"`
}

// EmbyAnnualPlaybackTech 汇总直放/转码比例、客户端与终端设备分布。
type EmbyAnnualPlaybackTech struct {
	DirectPlayCount   int                `json:"direct_play_count"`
	DirectStreamCount int                `json:"direct_stream_count"`
	TranscodeCount    int                `json:"transcode_count"`
	DirectRatePct     float64            `json:"direct_rate_pct"`
	TopClients        []AnnualNamedCount `json:"top_clients,omitempty"`
	TopDevices        []AnnualNamedCount `json:"top_devices,omitempty"`
}

// EmbyAnnualStatsResponse 是 /host/v1/mediaserver/emby/annual 的响应载荷。
type EmbyAnnualStatsResponse struct {
	Configured      bool                     `json:"configured"`
	ServerName      string                   `json:"server_name,omitempty"`
	ServerType      string                   `json:"server_type,omitempty"` // emby | jellyfin
	TargetUserID    string                   `json:"target_user_id,omitempty"`
	TargetUserName  string                   `json:"target_user_name,omitempty"`
	EngineUsed      string                   `json:"engine_used,omitempty"` // playback_reporting | userdata_fallback | hybrid
	AvailableYears  []int                    `json:"available_years,omitempty"`
	LibrarySummary  EmbyAnnualLibrarySummary `json:"library_summary"`
	WatchOverview   EmbyAnnualWatchOverview  `json:"watch_overview"`
	Circadian       AnnualCircadianProfile   `json:"circadian"`
	PlaybackTech    EmbyAnnualPlaybackTech   `json:"playback_tech"`
	TopWorks        []AnnualMediaPosterItem  `json:"top_works,omitempty"`
	TopMovies       []AnnualMediaPosterItem  `json:"top_movies,omitempty"`
	TopSeries       []AnnualMediaPosterItem  `json:"top_series,omitempty"`
	Taste           AnnualTasteProfile       `json:"taste"`
	UserLeaderboard []AnnualUserRankItem     `json:"user_leaderboard,omitempty"`
}

// ==================== 3. Plex 年度统计契约 ====================

// PlexAnnualStatsQuery 请求宿主采集指定 Plex 实例的年度播放与 12 分区母带策展统计。
type PlexAnnualStatsQuery struct {
	Server    string `json:"server,omitempty"`
	AccountID string `json:"account_id,omitempty"` // 空表示全服汇总；非空锁定指定 Plex Account ID
	Username  string `json:"username,omitempty"`   // AccountID 为空且 Username 非空时按账户名匹配
	StartDate string `json:"start_date"`           // YYYY-MM-DD
	EndDate   string `json:"end_date"`             // YYYY-MM-DD
}

// PlexAnnualLibrarySummary 汇总 Plex 分区馆藏体量、片长与入库节律。
type PlexAnnualLibrarySummary struct {
	MovieTotal         int                  `json:"movie_total"`
	SeriesTotal        int                  `json:"series_total"`
	EpisodeTotal       int                  `json:"episode_total"`
	AddedInPeriod      int                  `json:"added_in_period"`
	TotalDurationHours float64              `json:"total_duration_hours"`
	SectionCount       int                  `json:"section_count"`
	SectionBreakdown   []AnnualNamedCount   `json:"section_breakdown,omitempty"`
	MonthlyAdded       []AnnualMonthlyPoint `json:"monthly_added,omitempty"`
}

// PlexAnnualWatchOverview 汇总 Plex 播放会话与条目完播统计。
type PlexAnnualWatchOverview struct {
	TotalWatchSeconds int64                `json:"total_watch_seconds"`
	TotalSessions     int                  `json:"total_sessions"`
	UniqueMovies      int                  `json:"unique_movies"`
	UniqueSeries      int                  `json:"unique_series"`
	WatchedEpisodes   int                  `json:"watched_episodes"`
	ActiveDays        int                  `json:"active_days"`
	MaxStreakDays     int                  `json:"max_streak_days"`
	PeakDay           string               `json:"peak_day,omitempty"`
	PeakDaySessions   int                  `json:"peak_day_sessions,omitempty"`
	DailySessions     map[string]int       `json:"daily_sessions,omitempty"`
	MonthlyWatch      []AnnualMonthlyPoint `json:"monthly_watch,omitempty"`
}

// PlexAnnualCodecMatrix 汇总 Plex Media 原生探测的分辨率、视频编码、音轨规格、码率与设备平台。
type PlexAnnualCodecMatrix struct {
	FourKPct         float64            `json:"four_k_pct"`
	HEVCOrAV1Pct     float64            `json:"hevc_or_av1_pct"`
	LosslessAudioPct float64            `json:"lossless_audio_pct"`
	AvgBitrateMbps   float64            `json:"avg_bitrate_mbps"`
	PeakBitrateMbps  float64            `json:"peak_bitrate_mbps"`
	PeakBitrateTitle string             `json:"peak_bitrate_title,omitempty"`
	Resolutions      []AnnualNamedCount `json:"resolutions,omitempty"`
	VideoCodecs      []AnnualNamedCount `json:"video_codecs,omitempty"`
	AudioCodecs      []AnnualNamedCount `json:"audio_codecs,omitempty"`
	TopDevices       []AnnualNamedCount `json:"top_devices,omitempty"`
	TopPlatforms     []AnnualNamedCount `json:"top_platforms,omitempty"`
}

// PlexAnnualStatsResponse 是 /host/v1/mediaserver/plex/annual 的响应载荷。
type PlexAnnualStatsResponse struct {
	Configured      bool                     `json:"configured"`
	ServerName      string                   `json:"server_name,omitempty"`
	TargetAccountID string                   `json:"target_account_id,omitempty"`
	TargetUserName  string                   `json:"target_user_name,omitempty"`
	EngineUsed      string                   `json:"engine_used,omitempty"` // history_and_library | library_curation
	AvailableYears  []int                    `json:"available_years,omitempty"`
	LibrarySummary  PlexAnnualLibrarySummary `json:"library_summary"`
	WatchOverview   PlexAnnualWatchOverview  `json:"watch_overview"`
	Circadian       AnnualCircadianProfile   `json:"circadian"`
	CodecMatrix     PlexAnnualCodecMatrix    `json:"codec_matrix"`
	TopWorks        []AnnualMediaPosterItem  `json:"top_works,omitempty"`   // 优先观看榜，无观看历史时平滑展示高分典藏榜
	TopWatched      []AnnualMediaPosterItem  `json:"top_watched,omitempty"` // 真实观看作品榜
	TopCurated      []AnnualMediaPosterItem  `json:"top_curated,omitempty"` // 高口碑馆藏殿堂榜（audienceRating Top）
	Taste           AnnualTasteProfile       `json:"taste"`
	UserLeaderboard []AnnualUserRankItem     `json:"user_leaderboard,omitempty"`
}
