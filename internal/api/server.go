// Package api 提供 MoviePilot-Neo-Go L4 HTTP 接入网关、鉴权中间件、
// 全部 30 组核心路由（既有 28 组全覆盖 + /cloud + /mediaproxy + /redirect）、
// NeoLog v2 全量端点、MCP 2.0 Streamable HTTP、go:embed SPA 静态托管与全量 L2/L3 引擎装配。
// 严守架构红线：零 Cirvel 兼容路由、零 Plex 反代、mpm_ 令牌调用普通 REST 硬拦截 403。
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaproxy"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo/extmodel"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
	"github.com/4Nest/moviepilot-neo-go/internal/workflow"
)

// RouteRegistrar 允许外部无侵入挂载额外路由至主 ServeMux。
type RouteRegistrar func(mux *http.ServeMux, s *Server)

// DashboardProvider 定义仪表盘实时指标提供方（下载器汇总 + 调度器任务清单）。
type DashboardProvider interface {
	DownloaderSummary(ctx context.Context, name string) (downloadSpeed, uploadSpeed, downloadSize, uploadSize, freeSpace int64)
	ScheduleList(ctx context.Context) []map[string]any
}

// MediaProxyController 允许 API 层控制独立端口运行的 Neo-Warp Emby/Jellyfin 302 反代实例（严禁 Plex）。
type MediaProxyController interface {
	Status() map[string]any
	Metrics() mediaproxy.MetricsSnapshot
	Start(ctx context.Context, cfg mediaproxy.Config) error
	Stop(ctx context.Context) error
}

// Dependencies 汇总 L4 Server 所需的全部基础设施与 L2/L3/L4 引擎依赖。
type Dependencies struct {
	Config *config.Manager
	DB     *db.DB
	Logs          *logging.Manager
	Cache         cache.Store
	CacheRegistry *cache.Registry
	Bus           *eventbus.Bus
	Auth   *auth.Service

	// Phase 2 (NeoLex v2 识别引擎 + 外置 TSLM 网关 + 三层过滤洗版引擎 + 二级分类 + 本地探测)
	Recognizer      domain.MediaRecognizer
	Filter          domain.TorrentFilter
	LexEngine       *metainfo.Engine
	FilterEngine    *filter.Engine
	ExtModelClient  *extmodel.Client
	CategoryMatcher *metainfo.CategoryMatcher
	LocalProber     *metainfo.LocalProber

	// Phase 3 (站点 / 下载器 / 元数据 / 通知 / 编排链 / 工作流 / 调度器)
	SiteRegistry    *indexer.BundleRegistry
	SiteAuthMgr     *indexer.SiteAuthManager
	SiteSentinel    *indexer.SiteHealthSentinel
	SearchEngine    *indexer.SearchEngine
	Downloader      *downloader.MultiManager
	Metadata        *metadata.Aggregator
	LocalScraper    *metadata.LocalScraper
	Notifier        *notify.Dispatcher
	TemplateSandbox *notify.TemplateSandbox
	TelegramClient  *notify.TelegramClient
	TelegramHandler *notify.TelegramInteractionHandler

	SiteChain      *chain.SiteChain
	MediaChain     *chain.MediaChain
	SearchChain    *chain.SearchChain
	TransferChain  *chain.TransferChain
	SubscribeChain *chain.SubscribeChain
	SubscribeRepo  *chain.DBSubscribeRepository

	WorkflowEngine *workflow.Engine
	WorkflowSim    *workflow.Simulator
	Scheduler      *scheduler.Scheduler

	// Phase 4 (115 / 139 / STRM / Neo-Warp / MediaServer)
	Cloud115               *cloud115.Client
	Cloud139               *cloud139.Client
	TreeSync               *cloud115.TreeSynchronizer
	StrmWriter             *strm.Writer
	StrmAuditor            *strm.Auditor
	StrmProber             *strm.MediaInfoProber
	StrmGenerator          *strm.Generator
	PlayHealth             *strm.PlayHealthMonitor
	ShareMounter           *strm.ShareMounter
	RedirectHandler        *strm.RedirectHandler
	DefaultStrmRoot        string
	DefaultRedirectBaseURL string
	MediaProxy             *mediaproxy.Proxy
	MediaProxyCtrl         MediaProxyController
	MediaServer            *mediaserver.Manager
	WebhookProc            *mediaserver.WebhookProcessor

	// Phase 5 (Go 插件宿主 + MCP 2.0)
	PluginManager *pluginhost.Manager
	PluginHost    domain.PluginHostGateway
	SiteAuth      domain.SiteAuthProvider
	MCPServer     *mcp.Server

	DashboardProvider DashboardProvider
	ExtraRegistrars   []RouteRegistrar
	OnConfigSaved     func(ctx context.Context, key string)
	OnRestart         func() error
}

type userLastSearchEntry struct {
	items     []indexer.SearchResultItem
	updatedAt time.Time
}

// Server 封装 L4 HTTP 路由树、中间件链与按用户隔离的最近搜索结果缓存。
type Server struct {
	deps Dependencies
	mux  *trackedServeMux
	root http.Handler

	registeringRoutes bool
	pendingAuthLevel  routeAuthLevel
	pendingAuthSet    bool

	openAPIMu            sync.RWMutex
	openAPICachedVersion string
	openAPICachedBytes   []byte

	tgMu sync.RWMutex

	lastSearchMu     sync.RWMutex
	lastSearchByUser map[string]userLastSearchEntry

	subCalMu        sync.RWMutex
	subCalItems     []map[string]any
	subCalExpiresAt time.Time

	localStorageMu        sync.RWMutex
	localStorageTotal     uint64
	localStorageUsed      uint64
	localStorageAvail     uint64
	localStorageExpiresAt time.Time

	libRecommendMu    sync.RWMutex
	libRecommendCache map[string]libraryRecommendCacheEntry
	libRecommendTTL   time.Duration

	dashStatGroup     singleflight.Group
	dashStatMu        sync.RWMutex
	dashStatData      map[string]any
	dashStatExpiry    time.Time
	dashStatGen       uint64
	dashMSCacheMu     sync.RWMutex
	dashMSUsers       int
	dashMSStat        mediaserver.Statistic
	dashMSHasStat     bool
	dashMSStatFetched bool
	dashMSHasResult   bool
	dashMSExpiry      time.Time
	dashMSRefreshing  bool
	dashMSGen         uint64

	logDownloadWriteErrors atomic.Int64

	tplSaveMu         sync.Mutex
	tplImgMu          sync.Mutex
	notifyReadMu      sync.Mutex
	tplLastImg        map[string]string
	imgProxyClient    *http.Client
	httpPoolMu        sync.Mutex
	directTransport   *http.Transport
	envProxyTransport *http.Transport
	proxyTransport    *http.Transport
	proxyTransURL     string
	restartInFlight   atomic.Bool
	restartDelay      time.Duration

	dlPosterGroup       singleflight.Group
	dlRecogGroup        singleflight.Group
	dlBackfillInitOnce  sync.Once
	dlBackfillCloseOnce sync.Once
	dlBackfillSem       chan struct{}
	dlBackfillDone      chan struct{}

	workflowLifeMu    sync.Mutex
	workflowLifeLocks map[int64]*workflowLifeLockEntry
	dlBackfillMu        sync.Mutex
	dlBackfillQueued    map[string]struct{}
	dlBackfillWG        sync.WaitGroup
	dlBackfillClosed    atomic.Bool
	dlFallbackCacheMu   sync.RWMutex
	dlFallbackCache     map[string]dlFallbackCacheItem

	bgTransferInitOnce sync.Once
	bgTransferMu       sync.Mutex
	bgTransferClosed   bool
	bgTransferDrainCh  chan struct{}
	bgTransferCtx      context.Context
	bgTransferCancel   context.CancelFunc
	bgTransferWG       sync.WaitGroup
	bgTransferGrace    time.Duration

	offlineSyncMu         sync.Mutex
	offlineLastSyncAt     time.Time
	offlineSyncCooldown   time.Duration
	offlineSyncGroup      singleflight.Group
	offlineDelayedTimerMu sync.Mutex
	offlineDelayedTimer   *time.Timer
}

type dlFallbackCacheItem struct {
	val       any
	expiresAt time.Time
}

// NewServer 构造并装配完整 HTTP 服务处理器。
func NewServer(deps Dependencies) *Server {
	if deps.PluginHost == nil && deps.PluginManager != nil {
		deps.PluginHost = deps.PluginManager
	}
	if deps.SiteAuth == nil && deps.SiteAuthMgr != nil {
		deps.SiteAuth = deps.SiteAuthMgr
	}
	if deps.TemplateSandbox == nil {
		deps.TemplateSandbox = notify.NewTemplateSandbox()
	}

	s := &Server{
		deps:           deps,
		imgProxyClient: notify.NewSSRFSafeHTTPClient(10*time.Second, false),
		restartDelay:   250 * time.Millisecond,
	}
	s.mux = newTrackedServeMux(s)
	s.registeringRoutes = true
	s.registerCoreRoutes()
	s.registeringRoutes = false
	for _, reg := range deps.ExtraRegistrars {
		if reg != nil {
			reg(s.mux.ServeMux, s)
		}
	}
	s.registerSPAFallback()

	// 外层全局中间件链（外 -> 内）：Trace/Recover -> CORS -> Gzip -> MCP mpm_ REST 403 硬隔离
	h := http.Handler(s.mux)
	h = s.mcpRESTGuardMiddleware(h)
	h = s.gzipMiddleware(h)
	h = s.corsMiddleware(h)
	h = s.traceAndRecoverMiddleware(h)
	s.root = h
	return s
}

// Handler 返回最终可交给 http.Server 的顶层 http.Handler。
func (s *Server) Handler() http.Handler {
	return s.root
}

// Deps 供外部挂载器读取基础设施句柄。
func (s *Server) Deps() Dependencies {
	return s.deps
}

// SetTelegramClient 并发安全地热更新运行期 Telegram Webhook 客户端。
func (s *Server) SetTelegramClient(cli *notify.TelegramClient) {
	s.tgMu.Lock()
	s.deps.TelegramClient = cli
	s.tgMu.Unlock()
}

// TelegramClient 并发安全地返回当前运行期 Telegram 客户端。
func (s *Server) TelegramClient() *notify.TelegramClient {
	return s.telegramClient()
}

func (s *Server) telegramClient() *notify.TelegramClient {
	s.tgMu.RLock()
	defer s.tgMu.RUnlock()
	return s.deps.TelegramClient
}

// sharedHTTPTransport 返回可复用的直连或代理 http.Transport（按代理 URL 缓存并在代理变更时回收旧空闲连接），
// 消除每次请求 Clone DefaultTransport 造成的连接无法复用与空闲 socket 泄漏。
func (s *Server) sharedHTTPTransport(ctx context.Context, useProxy bool) *http.Transport {
	s.httpPoolMu.Lock()
	if !useProxy {
		if s.directTransport == nil {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.MaxIdleConnsPerHost = 16
			// 显式直连（useProxy=false）严禁继承宿主机 HTTP_PROXY / HTTPS_PROXY 环境变量
			tr.Proxy = nil
			s.directTransport = tr
		}
		tr := s.directTransport
		s.httpPoolMu.Unlock()
		return tr
	}
	s.httpPoolMu.Unlock()

	proxyStr := strings.TrimSpace(s.resolveProxyURL(ctx))

	s.httpPoolMu.Lock()
	defer s.httpPoolMu.Unlock()

	if proxyStr == "" {
		if ctx.Err() == nil && s.proxyTransport != nil {
			s.proxyTransport.CloseIdleConnections()
			s.proxyTransport = nil
			s.proxyTransURL = ""
		}
		if s.envProxyTransport == nil {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.MaxIdleConnsPerHost = 16
			tr.Proxy = http.ProxyFromEnvironment
			s.envProxyTransport = tr
		}
		return s.envProxyTransport
	}
	if s.proxyTransport != nil && s.proxyTransURL == proxyStr {
		return s.proxyTransport
	}
	pu, err := url.Parse(proxyStr)
	if err != nil || pu.Host == "" {
		if s.envProxyTransport == nil {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.MaxIdleConnsPerHost = 16
			tr.Proxy = http.ProxyFromEnvironment
			s.envProxyTransport = tr
		}
		return s.envProxyTransport
	}
	if s.proxyTransport != nil {
		s.proxyTransport.CloseIdleConnections()
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 16
	tr.Proxy = http.ProxyURL(pu)
	s.proxyTransport = tr
	s.proxyTransURL = proxyStr
	return tr
}

// ClearRuntimeCaches 清理订阅日历、最近一次搜索快照以及全局缓存注册表中的运行时缓存，返回清理条目数。
func (s *Server) ClearRuntimeCaches() int {
	if s == nil {
		return 0
	}
	removed := s.invalidateSubscribeCalendarCache()
	removed += s.clearLastSearch()
	removed += s.invalidateDashboardStatCache()
	removed += clearImageProxyMemCache()
	if s.deps.SubscribeRepo != nil {
		s.deps.SubscribeRepo.ClearCompactDecisionCache()
	}
	if s.deps.CacheRegistry != nil {
		removed += s.deps.CacheRegistry.ClearAll()
	}
	return removed
}

// transferRenameHooks 返回实现了 domain.TransferRenameHookInvoker 的运行期插件宿主（未启用时返回 nil）。
func (s *Server) transferRenameHooks() domain.TransferRenameHookInvoker {
	if s == nil {
		return nil
	}
	if s.deps.PluginManager != nil {
		return s.deps.PluginManager
	}
	if inv, ok := s.deps.PluginHost.(domain.TransferRenameHookInvoker); ok {
		return inv
	}
	return nil
}

// episodeRemapHooks 返回实现了 domain.EpisodeRemapHookInvoker 的运行期插件宿主（未启用时返回 nil）。
func (s *Server) episodeRemapHooks() domain.EpisodeRemapHookInvoker {
	if s == nil {
		return nil
	}
	if s.deps.PluginManager != nil {
		return s.deps.PluginManager
	}
	if inv, ok := s.deps.PluginHost.(domain.EpisodeRemapHookInvoker); ok {
		return inv
	}
	if s.deps.TransferChain != nil {
		return s.deps.TransferChain.EpisodeRemapHook()
	}
	return nil
}

// SetOnConfigSaved 注册系统配置写库后的同步热重载回调（消除通知渠道等配置保存后的异步竞态窗口）。
func (s *Server) SetOnConfigSaved(fn func(ctx context.Context, key string)) {
	s.tgMu.Lock()
	s.deps.OnConfigSaved = fn
	s.tgMu.Unlock()
}

func (s *Server) invokeOnConfigSaved(ctx context.Context, key string) {
	norm := normalizeSettingKey(key)
	if norm == "IMAGE_PROXY_ALLOWED_PRIVATE_RANGES" || norm == "SECURITY_IMAGE_DOMAINS" || norm == "PROXY_HOST" {
		clearImageProxyMemCache()
	}
	s.tgMu.RLock()
	fn := s.deps.OnConfigSaved
	s.tgMu.RUnlock()
	if fn != nil {
		fn(ctx, key)
	}
}

// SetOnRestart 注册交互式管理员触发系统重启时的优雅重启回调。
func (s *Server) SetOnRestart(fn func() error) {
	s.tgMu.Lock()
	s.deps.OnRestart = fn
	s.tgMu.Unlock()
}

func (s *Server) onRestartFunc() func() error {
	s.tgMu.RLock()
	fn := s.deps.OnRestart
	s.tgMu.RUnlock()
	return fn
}

func (s *Server) registerCoreRoutes() {
	// 容器探活端点（轻量无鉴权，不暴露任何敏感信息）
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":  "ok",
			"version": config.AppVersion,
		})
	})

	// Phase 1 核心路由（6 组）
	s.registerAuthRoutes()      // /login, /auth
	s.registerUserRoutes()      // /user
	s.registerMFARoutes()       // /mfa
	s.registerSystemRoutes()    // /system (+ NeoLog v2 全量端点)
	s.registerDashboardRoutes() // /dashboard

	// Phase 2~5 全量业务路由（补齐至完整 30 组 + /redirect + 内置本地 /cookiecloud，零 Cirvel / 零 Plex 反代）
	s.registerSiteAndSearchRoutes()      // /site, /search, /torrent
	s.registerLocalCookieCloudRoutes()   // /cookiecloud, /api/v1/cookiecloud 内置本地 CookieCloud 服务器
	s.registerMediaAndDiscoverRoutes()   // /media, /tmdb, /douban, /bangumi, /anilist, /discover, /recommend
	s.registerSubscribeRoutes()          // /subscribe
	s.registerTransferAndDownloadRoutes() // /download, /transfer, /history, /storage, /mediaserver
	s.registerWorkflowPluginMCPRoutes()  // /workflow, /plugin, /mcp
	s.registerCloudWarpNotifyRoutes()    // /cloud, /mediaproxy, /redirect, /message, /notification, /webhook
	s.registerLegacyParityRoutes()       // 老 Neo 1:1 复刻补齐端点
	s.registerOpenAPIRoutes()            // /api/v1/openapi.json, /openapi.json 内置 OpenAPI 3.0.3 规范
}

// APIResponse 100% 对齐存量 schemas.Response 信封结构。
type APIResponse struct {
	Success bool   `json:"success"`
	Message string `json:"message,omitempty"`
	Data    any    `json:"data,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeDetailError(w http.ResponseWriter, status int, detail string) {
	recordResponseErrorDetail(w, detail)
	writeJSON(w, status, map[string]any{
		"success": false,
		"detail":  detail,
		"message": detail,
	})
}

func decodeJSONBody(r *http.Request, dst any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4*1024*1024))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("请求体仅允许包含单个 JSON 值")
		}
		return err
	}
	return nil
}

func clientIPFromRequest(r *http.Request) string {
	if r == nil {
		return "unknown"
	}
	host := strings.TrimSpace(r.RemoteAddr)
	if host == "" {
		return "unknown"
	}
	if idx := strings.LastIndex(host, ":"); idx > 0 {
		host = host[:idx]
	}
	return strings.Trim(host, "[]")
}
