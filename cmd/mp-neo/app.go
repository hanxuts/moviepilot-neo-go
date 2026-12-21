package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"net/url"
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

	"github.com/4Nest/moviepilot-neo-go/internal/api"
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
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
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

const (
	// 原版公开只读元数据 API Key 兜底（当 systemconfig 与环境未显式配置时自动启用）
	defaultTMDBAPIKey   = "db55323b8d3e4154498498a75642b381"
	defaultTVDBV4APIKey = "ed2aa66b-7899-4677-92a7-67bc9ce3d93a"
)

// App 持有 MoviePilot-Neo-Go 单二进制全部 L1~L4 运行期实例与优雅停机资源。
type App struct {
	Bootstrap            *config.BootstrapConfig
	Config               *config.Manager
	DB                   *db.DB
	Logs                 *logging.Manager
	Cache                cache.Store
	CacheRegistry        *cache.Registry
	Bus                  *eventbus.Bus
	Auth                 *auth.Service
	APIServer            *api.Server
	Scheduler            *scheduler.Scheduler
	Cloud115             *cloud115.Client
	UploadCache          *api.DBUploadCacheStore
	Cloud139             *cloud139.Client
	StrmWriter           *strm.Writer
	PlayHealth           *strm.PlayHealthMonitor
	PluginMgr            *pluginhost.Manager
	Notifier             *notify.Dispatcher
	TGHandler            *notify.TelegramInteractionHandler
	Downloader           *downloader.MultiManager
	MediaServer          *mediaserver.Manager
	WebhookProc          *mediaserver.WebhookProcessor
	SelfDeleteSuppressor *mediaserver.SelfDeleteSuppressor
	TMDBClient           *metadata.TMDBClient
	MetaAggregator       *metadata.Aggregator
	TransferChain        *chain.TransferChain
	SubscribeChain       *chain.SubscribeChain
	SubscribeRepo        *chain.DBSubscribeRepository
	NeoWarpCtrl          *neoWarpController
	TGPollCtrl           *telegramPollingController
	SubUnbind            func()
	EventUnsubs          []func()
	baseCancel           context.CancelFunc
}

// AppOptions 允许测试与后续扩展（如 Phase 2 NeoLex v2 / Filter 引擎）注入自定义依赖。
type AppOptions struct {
	ConfigDir               string
	EchoStderr              bool
	DisablePlugins          bool
	DisableTelegramPolling  bool
	Recognizer              domain.MediaRecognizer
	Filter                  domain.TorrentFilter
	NowFunc                 func() time.Time
	NewSubscribeCooldown    *time.Duration
	ScheduleSearchDelayFunc func(ctx context.Context) error
}

// BuildApp 完成 Phase 1/3/4/5 全量底座与业务引擎装配（同时预留 L0 MediaRecognizer / TorrentFilter 挂点）。
func BuildApp(ctx context.Context, opts AppOptions) (*App, error) {
	// 1. 加载纯引导配置（只读解析 app.env，绝不改写原文件）
	boot, err := config.LoadBootstrap(opts.ConfigDir)
	if err != nil {
		return nil, fmt.Errorf("加载启动配置失败: %w", err)
	}
	if err := os.MkdirAll(boot.ConfigDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建配置目录失败: %w", err)
	}

	// 2. 初始化 NeoLog v2（13 隔离板块 + JSONL + zstd 归档）
	logMgr, err := logging.NewManager(logging.Config{
		LogDir:       boot.LogDir,
		DefaultLevel: "INFO",
		EchoStderr:   opts.EchoStderr,
	})
	if err != nil {
		return nil, fmt.Errorf("初始化 NeoLog v2 失败: %w", err)
	}
	sysLog := logMgr.Logger(domain.ScopeSystem)
	if boot.SecretKeyPersistWarning != "" {
		sysLog.WarnContext(ctx, "SECRET_KEY 持久化落盘失败，本次将使用临时内存密钥（重启后登录态与 .strm 签名可能失效）", "reason", boot.SecretKeyPersistWarning)
	}

	// 3. 初始化数据库读写分离双池（存量 user.db 自动 VACUUM INTO 快照留 3 份）
	database, err := db.Open(ctx, db.Config{
		Type:           boot.DBType,
		SQLitePath:     boot.DBSQLitePath,
		WALEnable:      boot.DBWALEnable,
		PGHost:         boot.DBPGHost,
		PGPort:         boot.DBPGPort,
		PGDatabase:     boot.DBPGDatabase,
		PGUsername:     boot.DBPGUsername,
		PGPassword:     boot.DBPGPassword,
		PGSSLMode:      boot.DBPGSSLMode,
		PoolSize:       boot.DBPoolSize,
		MaxOverflow:    boot.DBMaxOverflow,
		PoolRecycleSec: boot.DBPoolRecycle,
		AutoBackupKeep: 3,
	})
	if err != nil {
		_ = logMgr.Close(context.Background())
		return nil, fmt.Errorf("初始化数据库失败: %w", err)
	}
	if database.LastBackupPath != "" {
		sysLog.InfoContext(ctx, "检测到存量 SQLite 数据库，已完成自动在线快照备份", "backup_path", database.LastBackupPath)
	}

	// 4. 首次启动只读吸收旧 app.env 业务配置进 systemconfig 并记录废弃项清理
	cfgMgr := config.NewManager(boot, database)
	if report, err := cfgMgr.AbsorbLegacyEnv(ctx); err != nil {
		sysLog.WarnContext(ctx, "只读吸收旧 app.env 遇到警告", "error", err.Error())
	} else {
		if len(report.AbsorbedKeys) > 0 {
			sysLog.InfoContext(ctx, "已完成旧 app.env 业务配置只读吸收至 systemconfig（原文件未修改）", "absorbed_count", len(report.AbsorbedKeys))
		}
		if len(report.IgnoredDeprecated) > 0 {
			sysLog.InfoContext(ctx, "已自动忽略历史废弃配置项", "deprecated_keys", report.IgnoredDeprecated)
		}
	}
	// 4a. 启动时将 LOG_MAX_FILE_SIZE（MB）应用至 NeoLog v2 单文件轮转阈值
	applyLogRotateSizeFromConfig(ctx, cfgMgr, logMgr)

	// 5. 初始化 L1 通用设施（基于 otter/v2 的 Cache + Registry / EventBus / KeyLock）与 Phase 2 识别/过滤/二级分类引擎
	lruCache := cache.NewShardedLRU(4096, 16)
	cacheReg := cache.NewRegistry()
	cacheReg.Register(lruCache.AsBucket("core", "通用业务缓存"))
	bus := eventbus.New(512)
	pathMutex := keylock.NewPathMutex()
	subLock := keylock.NewSubscribeLock()

	// 5a. 自动执行存量过滤规则无损迁移（CustomFilterRules/UserFilterRuleGroups -> StructuredFilterProfiles，二次幂等跳过）
	if migReport, migErr := filter.MigrateFromStore(ctx, database); migErr != nil {
		sysLog.WarnContext(ctx, "存量过滤规则迁移出现警告", "error", migErr.Error())
	} else if migReport != nil && !migReport.AlreadyMigrated && migReport.MigratedCount > 0 {
		sysLog.InfoContext(ctx, "已完成存量过滤规则组无损迁移", "migrated_count", migReport.MigratedCount)
	}

	lexEngine := metainfo.NewEngine(api.LoadNeoLexOptions(ctx, database))
	extClient := extmodel.NewClient(api.LoadExtModelConfig(ctx, database))
	var recognizer domain.MediaRecognizer = extmodel.NewHybridRecognizer(lexEngine, extClient)
	if opts.Recognizer != nil {
		recognizer = opts.Recognizer
	}
	filterEngine := filter.NewEngine(api.LoadStructuredFilterProfiles(ctx, database))
	filterEngine.SetCustomRules(api.LoadCustomFilterRules(ctx, database))
	api.SyncAllSceneFilterRuleGroups(ctx, database, filterEngine)
	var torrentFilter domain.TorrentFilter = filterEngine
	if opts.Filter != nil {
		torrentFilter = opts.Filter
	}
	catMatcher, catErr := metainfo.NewCategoryMatcherFromFile(filepath.Join(boot.ConfigDir, "category.yaml"), api.DefaultCategoryYAML)
	if catErr != nil {
		sysLog.WarnContext(ctx, "初始化二级分类 category.yaml 警告", "error", catErr.Error())
	}
	localProber := metainfo.NewLocalProber(metainfo.ProbeOptions{})

	// 6. 初始化 L2 站点包、离线宽限站点认证（零阻塞启动）与健康哨兵
	siteReg, err := indexer.NewBundleRegistry(boot.ConfigDir)
	if err != nil {
		sysLog.WarnContext(ctx, "加载站点资产包警告（将以空包继续）", "error", err.Error())
	}
	siteAuthMgr := indexer.NewSiteAuthManager(indexer.SiteAuthOptions{
		Registry:  siteReg,
		Store:     database,
		Events:    bus,
		SecretKey: boot.SecretKey,
		Logger:    sysLog,
		SiteCookieLookup: func(lookupCtx context.Context, dom string) (string, string) {
			rows, lerr := database.ListSites(lookupCtx)
			if lerr != nil {
				return "", ""
			}
			want := indexer.NormalizeDomain(dom)
			for _, row := range rows {
				if !row.IsActive {
					continue
				}
				if indexer.NormalizeDomain(row.Domain) == want || indexer.NormalizeDomain(row.URL) == want {
					if strings.TrimSpace(row.Cookie) != "" {
						return row.Cookie, row.UA
					}
				}
			}
			return "", ""
		},
	})
	// 零启动网络阻塞验签：命中 30 天 HMAC 宽限票据毫秒解锁 auth_level=2 并后台异步复验
	if st := siteAuthMgr.Bootstrap(ctx); st.AuthLevel >= 2 {
		sysLog.InfoContext(ctx, "站点认证启动验签通过", "auth_level", st.AuthLevel, "in_grace_mode", st.InGraceMode)
	}
	siteSentinel := indexer.NewSiteHealthSentinel(bus)
	siteSentinel.SetLogger(logMgr.Logger(domain.ScopeSearch))
	siteStatFlush := newSiteStatFlusher(database, 3*time.Second)
	siteSentinel.SetPersistHook(func(dom string, ok bool, errMsg string) {
		siteStatFlush.Record(dom, ok, errMsg)
	})
	siteSentinel.SetResetHook(siteStatFlush.Discard)
	applySiteNetworkConfig(ctx, database, cfgMgr, siteSentinel, nil)
	dlProxyPool := newDownloadProxyClientPool(cfgMgr, database)
	spiderReg := indexer.NewSpiderRegistry(nil, nil)
	spiderReg.SetClientSelector(func(rctx context.Context, useProxy bool) *http.Client {
		return dlProxyPool.newClientWithTimeout(rctx, useProxy, 0)
	})
	userDataEng := indexer.NewUserDataEngine(nil)
	userDataEng.SetClientSelector(func(rctx context.Context, useProxy bool) *http.Client {
		return dlProxyPool.newClientWithTimeout(rctx, useProxy, 0)
	})
	searchEng := indexer.NewSearchEngine(spiderReg, siteSentinel)
	searchEng.SetLogger(logMgr.Logger(domain.ScopeSearch))

	// 7. 初始化 L2 认证服务（接入 SiteAuthProvider；优先承接 Web 设置页保存过的 API_TOKEN，含显式清空语义）
	cfgMgr.RestoreAPIToken(ctx)
	authSvc := auth.NewService(boot, database, logMgr, nil, siteAuthMgr)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		_ = database.Close()
		_ = logMgr.Close(context.Background())
		return nil, fmt.Errorf("初始化超级管理员失败: %w", err)
	}

	// 8. 初始化 L2 通知中心（1000 容量有界异步队列；必须使用独立长生命周期 ctx，避免启动 startupCtx 取消提前杀死异步发送 Worker）
	notifLog := logMgr.Logger(domain.ScopeNotification)
	notifier := notify.NewDispatcher(notify.QueueOptions{
		Capacity: notify.DefaultQueueCapacity,
		Logger:   notifLog,
	})
	notifier.SetOnDispatch(func(msg domain.NotificationMessage) {
		if bus == nil {
			return
		}
		bus.Publish(context.Background(), domain.EventNoticeMessage, map[string]any{
			"channel":  msg.Channel,
			"mtype":    msg.MType,
			"title":    msg.Title,
			"text":     msg.Text,
			"image":    msg.Image,
			"link":     msg.Link,
			"userid":   msg.UserID,
			"username": msg.Username,
		})
	})
	var notifReloadMu sync.Mutex
	reloadNotifiersLocked := func(c context.Context) *notify.TelegramClient {
		notifReloadMu.Lock()
		defer notifReloadMu.Unlock()
		return loadNotifiersFromDB(c, database, notifier, sysLog, notifLog)
	}
	tgClient := reloadNotifiersLocked(ctx)
	notifier.Start(context.Background())
	tplSandbox := notify.NewTemplateSandbox()

	// 9. 初始化 L2 下载器、全源元数据聚合器（TMDB/Douban/Bangumi/AniList/TVDB）、媒体服务器管理器
	dlMgr := downloader.NewMultiManager(nil)
	dlMgr.SetLogger(logMgr.Logger(domain.ScopeDownload))
	loadDownloadersFromDB(ctx, database, dlMgr, sysLog)
	loadDownloaderTagPoliciesFromDB(ctx, database, cfgMgr, dlMgr, sysLog)

	tmdbKey := strings.TrimSpace(cfgMgr.GetString(ctx, "TMDB_API_KEY", ""))
	if tmdbKey == "" {
		tmdbKey = defaultTMDBAPIKey
	}
	tvdbKey := strings.TrimSpace(cfgMgr.GetString(ctx, "TVDB_V4_API_KEY", ""))
	if tvdbKey == "" {
		tvdbKey = defaultTVDBV4APIKey
	}
	tmdbCli := metadata.NewTMDBClient(metadata.TMDBConfig{APIKeyOrToken: tmdbKey})
	tvdbCli := metadata.NewTVDBClient(metadata.TVDBConfig{APIKey: tvdbKey})
	doubanCli := metadata.NewDoubanClient(metadata.DoubanConfig{})
	bangumiCli := metadata.NewBangumiClient(metadata.BangumiConfig{})
	anilistCli := metadata.NewAniListClient(metadata.AniListConfig{})
	var metaReloadMu sync.Mutex
	var metaAgg *metadata.Aggregator
	reloadMetadataLocked := func(c context.Context) {
		metaReloadMu.Lock()
		defer metaReloadMu.Unlock()
		applyMetadataHTTPAndDomainConfig(c, cfgMgr, database, tmdbCli, tvdbCli, doubanCli, bangumiCli, anilistCli)
		if metaAgg != nil {
			metaAgg.ClearDiscoverCache()
		}
	}
	reloadMetadataLocked(ctx)
	metaAgg = metadata.NewAggregator(metadata.AggregatorConfig{
		TMDB:    tmdbCli,
		TVDB:    tvdbCli,
		Douban:  doubanCli,
		Bangumi: bangumiCli,
		AniList: anilistCli,
		Logger:  logMgr.Logger(domain.ScopeMetadata),
	})
	unregMetaCaches := metaAgg.RegisterCaches(cacheReg)

	msMgr := mediaserver.NewManager(mediaserver.DefaultRefreshDebounce, bus)
	msMgr.SetLogger(logMgr.Logger(domain.ScopeMediaServer))
	loadMediaServersFromDB(ctx, database, msMgr, sysLog)

	// 10. 初始化 L2 115 客户端、目录树同步、STRM 套件与 Emby 删片二次确认处理器
	oauthServerURL := strings.TrimSpace(os.Getenv("U115_AUTH_SERVER"))
	if oauthServerURL == "" {
		if v, ok, _ := database.GetConfig(ctx, "U115_AUTH_SERVER"); ok {
			if s, isStr := v.(string); isStr && strings.TrimSpace(s) != "" {
				oauthServerURL = strings.TrimSpace(s)
			}
		}
	}
	cloud115Log := logMgr.Logger(domain.ScopeCloud115)
	uploadCache := api.NewDBUploadCacheStore(ctx, database, cloud115Log)
	cacheReg.Register(uploadCache.AsBucket("cloud115:upload", "115 上传哈希与续传缓存"))
	cloudClient := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OAuthServerURL: oauthServerURL,
		EventPublisher: bus,
		Notifier:       notifier,
		TreeStore:      api.NewDBCloudTreeStore(database),
		OfflineStore:   api.NewDBOfflineTaskStore(database),
		UploadCache:    uploadCache,
		Logger:         cloud115Log,
		OnOpenAPITokenUpdate: func(cred cloud115.OpenAPICredential) {
			api.PersistCloud115OpenAPIToDB(database, cred)
		},
		OnCookieUpdate: func(app cloud115.CookieChannelApp, cookie string) {
			api.PersistCloud115CookieToDB(database, app, cookie)
		},
	})
	api.LoadCloud115CredentialsFromDB(ctx, database, cloudClient)
	api.LoadCloud115GuardStateFromDB(ctx, database, cloudClient)
	if q := cloudClient.QoS(); q != nil {
		q.SetOnGuardChange(func(snap cloud115.PersistedGuardSnapshot) {
			api.PersistCloud115GuardStateToDB(database, snap)
		})
	}
	treeSync := cloud115.NewTreeSynchronizer(cloudClient, nil)
	treeSync.SetLogger(cloud115Log)

	cloud139Client := cloud139.NewClient(cloud139.Config{
		StorageSlug: "u139",
		Logger:      cloud115Log,
		OnCredentialUpdate: func(cred cloud139.Credential) {
			api.PersistCloud139CredentialToDB(database, cred)
		},
	})
	api.LoadCloud139CredentialsFromDB(ctx, database, cloud139Client)

	cloudLinkRouter := &multiCloudLinkResolver{
		c115: cloudClient,
		c139: cloud139Client,
	}

	defaultMediaRoot := filepath.Join(boot.ConfigDir, "media")
	localRoot := resolveLocalLibraryRoot(ctx, database, defaultMediaRoot)
	defaultStrmRoot := filepath.Join(boot.ConfigDir, "strm")
	defaultRedirectBaseURL := buildDefaultRedirectBaseURL(boot.Host, boot.Port)
	strmRtCfg := api.LoadStrmRuntimeConfig(ctx, database, defaultStrmRoot, defaultRedirectBaseURL)

	appBaseCtx, appBaseCancel := context.WithCancel(context.Background())
	selfDeleteSuppressor := mediaserver.NewSelfDeleteSuppressor(0)

	projector := domain.PathProjector{
		LocalRoot: localRoot,
		CloudRoot: "/media",
		StrmRoot:  strmRtCfg.StrmOutputDir,
	}
	strmWriter := strm.NewWriter(strm.WriterConfig{
		Projector:          projector,
		RedirectBaseURL:    strmRtCfg.EffectiveRedirectURL,
		URLTemplate:        strmRtCfg.StrmURLTemplate,
		SigningSecret:      boot.ResourceSecretKey,
		Store:              database,
		Refresher:          msMgr,
		Publisher:          bus,
		OnBeforeSelfDelete: selfDeleteSuppressor.Record,
		Logger:             cloud115Log,
	})
	strmProber := strm.NewMediaInfoProber(database, cloudLinkRouter)
	auditChecker := newCloudExistenceChecker(database, cloudClient, cloud139Client, true)
	healChecker := newCloudExistenceChecker(database, cloudClient, cloud139Client, false)
	strmAuditor := strm.NewAuditor(strmWriter, database, projector, strm.DefaultLibraryPartitions, auditChecker)
	strmAuditor.SetCloudBatchChecker(newBatchCloudExistenceChecker(database, cloudClient, cloud139Client))
	strmAuditor.SetLogger(cloud115Log)
	strmGenerator := newStrmGenerator(strmWriter, database, cloudClient, cloud139Client, cloud115Log)
	shareMounter := strm.NewShareMounter(strmWriter, database)
	playHealth := strm.NewPlayHealthMonitor(strmWriter, database, healChecker, 3)
	playHealth.SetLogger(cloud115Log)
	redirectHandler := strm.NewRedirectHandler(cloudLinkRouter, database, playHealth, boot.ResourceSecretKey)
	redirectHandler.SetLogger(cloud115Log)

	syncDelCfg := api.LoadSyncDeleteRuntimeConfig(ctx, database, defaultStrmRoot, defaultRedirectBaseURL)
	webhookProc := &mediaserver.WebhookProcessor{
		DeleteConfirmEnabled: syncDelCfg.Enabled,
		ExecTimeout:          10 * time.Minute,
		StatusUpdateTimeout:  10 * time.Second,
		AsyncAutoDelete:      true,
		AsyncAutoDeleteWait:  1500 * time.Millisecond,
		AsyncApproveWait:     10 * time.Second,
		ConfirmStore:         api.NewDBDeleteConfirmStore(database),
		StrmStore:            database,
		FindStrmsByPrefix:    database.ListStrmByPathPrefix,
		SelfDeleteSuppressor: selfDeleteSuppressor,
		Notifier:             notifier,
		Publisher:            bus,
		Logger:               logMgr.Logger(domain.ScopeMediaServer),
		OnExecuteDelete: buildSyncDeleteExecutor(
			database,
			cloudClient,
			cloud139Client,
			strmWriter,
			boot.ConfigDir,
			boot.DBSQLitePath,
			defaultStrmRoot,
			defaultRedirectBaseURL,
		),
	}
	webhookProc.SetBaseContext(appBaseCtx)
	syncStrmPathGuardsAndDeletePolicy(ctx, database, boot.ConfigDir, boot.DBSQLitePath, defaultStrmRoot, defaultRedirectBaseURL, strmWriter, webhookProc)
	// 服务启动自愈：将旧进程崩溃或异常遗留的 executing 僵尸同步删除记录全部复位为 pending
	_, _ = webhookProc.RecoverExecutingOnStartup(ctx)

	// 11. 初始化 Neo-Warp Emby/Jellyfin 302 反代控制器（若数据库或环境变量启用则自动拉起独立端口）
	neoWarpCtrl := newNeoWarpController(boot.ResourceSecretKey, cloudLinkRouter, database, msMgr, logMgr)
	neoWarpCtrl.SetCacheRegistry(cacheReg)
	autoStartNeoWarpIfConfigured(ctx, database, neoWarpCtrl, sysLog)

	// 12. 初始化 L3 业务编排链（Site / Media / Search / Transfer / Subscribe）
	siteRepo := chain.NewDBSiteRepository(database).WithBundleRegistry(siteReg)
	subRepo := chain.NewDBSubscribeRepository(database)
	transferStore := chain.NewDBTransferHistoryStore(database)

	siteChain := chain.NewSiteChain(siteReg, siteAuthMgr, siteSentinel, userDataEng, siteRepo)
	// siteAuthMgr 已在初始化时绑定 ScopeSystem，SiteChain.SetLogger 不会覆盖认证日志归属
	siteChain.SetLogger(logMgr.Logger(domain.ScopeSearch))
	siteChain.SetSpiders(spiderReg)
	siteChain.SetEventPublisher(bus)
	siteChain.SetMessageStateStore(siteRepo)
	siteChain.SetProxyURLResolver(func(rctx context.Context) string {
		return resolveEffectiveProxyURL(rctx, cfgMgr, database)
	})
	metaAdapter := chain.NewMetadataAggregatorAdapter(metaAgg, tmdbCli)
	mediaChain := chain.NewMediaChain(recognizer, metaAdapter)
	if catMatcher != nil {
		mediaChain.SetCategorizer(catMatcher.MatchMediaInfo)
	}
	dlAdapter := chain.NewDownloaderDispatcherAdapter(dlMgr).
		WithHistoryDB(database).
		WithRecognizer(recognizer).
		WithHTTPClientFactory(dlProxyPool.newClient).
		WithLogger(logMgr.Logger(domain.ScopeDownload)).
		WithDownloadDirResolver(func(rctx context.Context, sub *chain.SubscribeRecord, _ domain.TorrentInfo) string {
			if sub == nil {
				return ""
			}
			cat := ""
			if sub.TMDBID > 0 && mediaChain != nil {
				dctx, cancel := context.WithTimeout(rctx, 3*time.Second)
				detail, err := mediaChain.GetDetail(dctx, "tmdb", strconv.Itoa(sub.TMDBID), sub.Type)
				cancel()
				if err == nil && detail != nil {
					cat = strings.TrimSpace(detail.Category)
					if cat == "" && catMatcher != nil {
						cat = strings.TrimSpace(catMatcher.MatchMediaInfo(detail))
					}
				}
			}
			return resolveDownloadDirForMedia(rctx, database, sub.Type, cat)
		})
	searchChain := chain.NewSearchChain(siteChain, searchEng, recognizer, torrentFilter)
	searchChain.SetLogger(logMgr.Logger(domain.ScopeSearch))
	uploadPol := api.LoadCloud115UploadPolicy(ctx, database)
	localScraper := metadata.NewLocalScraper(metadata.LocalScraperDeps{
		Aggregator: metaAgg,
		TMDB:       tmdbCli,
		HTTPClientGetter: func(c context.Context) *http.Client {
			return dlProxyPool.newClient(c, true)
		},
		Logger: logMgr.Logger(domain.ScopeTransfer),
	})
	transferScraper := &transferScraperAdapter{
		scraper:  localScraper,
		database: database,
		logger:   logMgr.Logger(domain.ScopeTransfer),
	}
	transferChain := chain.NewTransferChain(chain.TransferChainDeps{
		Projector: projector,
		PathMutex: pathMutex,
		LocalExec: &localTransferExecutor{
			configDir: boot.ConfigDir,
			dbPath:    boot.DBSQLitePath,
			allowedSubDestDirs: func() []string {
				return collectAllowedStrmRoots(context.Background(), database, boot.ConfigDir, boot.DBSQLitePath, defaultStrmRoot, defaultRedirectBaseURL)
			},
		},
		CloudExec:  &cloudExecAdapter{client: cloudClient, c139: cloud139Client, treeStore: api.NewDBCloudTreeStore(database), database: database},
		StrmWriter: &strmWriterAdapter{writer: strmWriter},
		StrmPathResolver: func(cloudPath string, rel domain.MediaRelPath, proj domain.PathProjector) string {
			curCfg := api.LoadStrmRuntimeConfig(context.Background(), database, defaultStrmRoot, defaultRedirectBaseURL)
			return api.ResolveStrmPathForCloud(cloudPath, rel, curCfg, proj)
		},
		StrmFollowSubtitles: func() bool {
			return api.LoadStrmRuntimeConfig(context.Background(), database, defaultStrmRoot, defaultRedirectBaseURL).StrmFollowSubtitles
		},
		StagingPrefixesResolver: func() []string {
			return api.LoadStrmRuntimeConfig(context.Background(), database, defaultStrmRoot, defaultRedirectBaseURL).StagingPrefixes
		},
		SourceDirGuard: func(gCtx context.Context) func(string) bool {
			return chain.NewActiveTorrentDirGuard(gCtx, dlMgr)
		},
		Prober:             &localProberAdapter{prober: localProber},
		StrmStore:          database,
		HistoryStore:       transferStore,
		Refresher:          msMgr,
		Scraper:            transferScraper,
		Events:             bus,
		OnBeforeSelfDelete: selfDeleteSuppressor.Record,
		Logger:             logMgr.Logger(domain.ScopeTransfer),
		UploadPolicy:       &uploadPol,
	})
	dlAdapter.SetOnDownloadCanceled(func(hash string) {
		transferChain.CancelByDownloadHashSilently(hash, "订阅洗版替换或取消旧下载")
	})
	applyStrmRuntimeConfig(ctx, database, defaultStrmRoot, defaultRedirectBaseURL, localRoot, strmWriter, strmAuditor, treeSync, transferChain)

	// 13. 初始化 Go 插件宿主（扫描 <CONFIG_DIR>/plugins，注入阶段 A/B 全量能力桥与 EventBus，挂载 auth.SetPluginHooks，超管自动豁免）
	var pluginMgr *pluginhost.Manager
	var pluginCaps pluginhost.Capabilities
	if !opts.DisablePlugins {
		proxyURLProvider := func(c context.Context) string {
			return resolveEffectiveProxyURL(c, cfgMgr, database)
		}
		githubProxyProvider := func(c context.Context) string {
			return resolveEffectiveGitHubProxy(c, cfgMgr, database)
		}
		pluginCaps = api.NewFullPluginCapabilities(api.PluginCapabilitiesDeps{
			Config:                 cfgMgr,
			DB:                     database,
			Logs:                   logMgr,
			Bus:                    bus,
			Downloader:             dlMgr,
			MediaServer:            msMgr,
			SubscribeChain:         nil,
			SubscribeRepo:          subRepo,
			Notifier:               notifier,
			Cloud115:               cloudClient,
			StrmWriter:             strmWriter,
			Recognizer:             recognizer,
			MediaChain:             mediaChain,
			TMDB:                   tmdbCli,
			Douban:                 doubanCli,
			SiteRegistry:           siteReg,
			TVDB:                   tvdbCli,
			Bangumi:                bangumiCli,
			DefaultMediaRoot:       defaultMediaRoot,
			DefaultStrmRoot:        defaultStrmRoot,
			DefaultRedirectBaseURL: defaultRedirectBaseURL,
			StreamSignSecret:       boot.ResourceSecretKey,
			ProxyURLProvider:       proxyURLProvider,
		})
		pm, pmErr := pluginhost.NewManager(pluginhost.Config{
			PluginsDir:          filepath.Join(boot.ConfigDir, "plugins"),
			ConfigDir:           boot.ConfigDir,
			CoreVersion:         config.AppVersion,
			Superuser:           boot.Superuser,
			ProxySignSecret:     []byte(boot.ResourceSecretKey),
			EnableInternalCron:  true,
			ProxyURLProvider:    proxyURLProvider,
			GitHubProxyProvider: githubProxyProvider,
		}, pluginCaps)
		if pmErr != nil {
			sysLog.WarnContext(ctx, "初始化插件宿主警告", "error", pmErr.Error())
		} else {
			pluginMgr = pm
			tmdbCli.SetMetadataHooks(pm)
			metaAgg.SetMediaCorrectionHooks(pm)
			mediaChain.SetMediaCorrectionHooks(pm)
			searchChain.SetMediaCorrectionHooks(pm)
			authSvc.SetPluginHooks(pluginMgr)
			searchChain.SetEpisodeRemapHook(pluginMgr)
			transferChain.SetEpisodeRemapHook(pluginMgr)
			dlAdapter.WithEpisodeRemapHook(pluginMgr)
			if err := pluginMgr.StartAll(ctx); err != nil {
				sysLog.WarnContext(ctx, "启动外挂插件子进程存在警告", "error", err.Error())
			}
		}
	}

	// 14. 初始化 SubscribeChain（接通 EventBus 全通道入库自动回消，并回填插件宿主订阅能力）
	var pluginHooks domain.PluginHookInvoker
	var episodeRemapHooks domain.EpisodeRemapHookInvoker
	var transferRenameHooks domain.TransferRenameHookInvoker
	var mediaCorrectionHooks domain.MediaCorrectionHookInvoker
	if pluginMgr != nil {
		pluginHooks = pluginMgr
		episodeRemapHooks = pluginMgr
		transferRenameHooks = pluginMgr
		mediaCorrectionHooks = pluginMgr
	}
	subNowFunc := opts.NowFunc
	if subNowFunc == nil {
		subNowFunc = time.Now
	}
	newSubCooldown := chain.DefaultNewSubscribeCooldown
	if opts.NewSubscribeCooldown != nil {
		newSubCooldown = *opts.NewSubscribeCooldown
	}
	// 默认关闭 15–45s 全局串行硬睡（限速改由 SearchEngine 的 Per-Site 并发信号量与流控哨兵按域名精准执行），
	// 仅保留显式注入 opts.ScheduleSearchDelayFunc 供单测控制节流。
	scheduleSearchDelay := opts.ScheduleSearchDelayFunc

	libraryChecker := &dbAndMediaServerLibraryChecker{
		database: database,
		msMgr:    msMgr,
		logger:   logMgr.Logger(domain.ScopeSubscribe),
	}
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:                  subRepo,
		Dispatcher:            dlAdapter,
		SearchChain:           searchChain,
		MediaChain:            mediaChain,
		LibraryChecker:        libraryChecker,
		Recognizer:            recognizer,
		Filter:                torrentFilter,
		StrmStore:             database,
		PluginHooks:           pluginHooks,
		EpisodeRemapHook:      episodeRemapHooks,
		MediaCorrectionHooks:  mediaCorrectionHooks,
		Events:                bus,
		SubLock:               subLock,
		DetailSubtitleFetcher: spiderReg.FetchDetailSubtitle,
		NowFunc:               subNowFunc,
		Logger:                logMgr.Logger(domain.ScopeSubscribe),
		DefaultSiteIDs: func(c context.Context) []int64 {
			if ids, _ := loadRssSiteIDsFromDB(c, database, siteChain); len(ids) > 0 {
				return ids
			}
			return loadIndexerSiteIDsFromDB(c, database, siteChain)
		},
		CategoryRulesProvider: func(c context.Context) []chain.SubscribeCategoryRule {
			return loadSubscribeCategoryRulesFromDB(c, database)
		},
		BackfillFieldsProvider: func(c context.Context) []string {
			return loadSubscribeDownloadBackfillFromDB(c, database)
		},
	})
	api.BindPluginSubscribeChain(pluginCaps, subChain)
	api.BindPluginLibraryChecker(pluginCaps, libraryChecker)
	// 手动搜索后台池随整进程存活，由 ShutdownStepsFor.StopScheduler 优雅停机关闭；严禁绑定短超时启动 startupCtx
	subChain.StartManualSearchWorkers(context.Background(), chain.DefaultManualSearchWorkers)
	subUnbind := subChain.BindEvents(bus)

	// 15. 初始化工作流 DAG 执行器、Simulate 沙盒与 11 项内置防重入调度器
	wfReg := workflow.NewRegistry()
	wfDeps := &workflow.ActionDeps{
		ConfigStore:    database,
		Recognizer:     recognizer,
		TorrentFilter:  torrentFilter,
		PluginGateway:  pluginMgr,
		PluginActions:  api.NewWorkflowPluginActionAdapter(pluginMgr),
		EventPublisher: bus,
		Notifier:       notifier,
		Logger:         logMgr.Logger(domain.ScopeWorkflow),
		Media: &workflowMediaGateway{
			mediaChain:   mediaChain,
			metaAdapter:  metaAdapter,
			metaAgg:      metaAgg,
			database:     database,
			catMatcher:   catMatcher,
			libChecker:   libraryChecker,
			localScraper: localScraper,
			logger:       logMgr.Logger(domain.ScopeWorkflow),
		},
		Search: &workflowSearchGateway{
			searchChain: searchChain,
			database:    database,
			siteChain:   siteChain,
		},
		RSS: &workflowRSSGateway{
			database: database,
		},
		Download: &workflowDownloadGateway{
			dlMgr:      dlMgr,
			dlAdapter:  dlAdapter,
			bus:        bus,
			recognizer: recognizer,
		},
		Subscribe: &workflowSubscribeGateway{
			subChain: subChain,
			subRepo:  subRepo,
		},
		Superuser: boot.Superuser,
	}
	wfStorageGW := &workflowStorageGateway{
		cloudClient:    cloudClient,
		cloud139Client: cloud139Client,
		configDir:      boot.ConfigDir,
		dbPath:         boot.DBSQLitePath,
	}
	wfDeps.Storage = wfStorageGW
	wfDeps.Transfer = &workflowTransferGateway{
		database:          database,
		transferChain:     transferChain,
		mediaChain:        mediaChain,
		recognizer:        recognizer,
		catMatcher:        catMatcher,
		renameHooks:       transferRenameHooks,
		episodeRemapHooks: episodeRemapHooks,
		storageGW:         wfStorageGW,
		defaultMediaRoot:  defaultMediaRoot,
		configDir:         boot.ConfigDir,
		dbPath:            boot.DBSQLitePath,
	}
	wfEngine := workflow.NewEngine(wfReg, wfDeps)
	wfSim := workflow.NewSimulator(wfReg, wfDeps)

	sched := scheduler.New(scheduler.Options{
		HistoryStore:   api.NewDBSchedulerHistoryStore(database),
		KeepPerJob:     scheduler.DefaultHistoryKeepPerJob,
		EventPublisher: bus,
		Logger:         logMgr.Logger,
	})
	tfJobDeps := transferJobDeps{
		DB:                database,
		Config:            cfgMgr,
		Downloader:        dlMgr,
		MediaChain:        mediaChain,
		Recognizer:        recognizer,
		CategoryMatcher:   catMatcher,
		TransferChain:     transferChain,
		SubscribeChain:    subChain,
		SubscribeRepo:     subRepo,
		RenameHooks:       transferRenameHooks,
		EpisodeRemapHooks: episodeRemapHooks,
		CloudGuardChecker: cloudClient,
		EventBus:          bus,
		DefaultMediaRoot:  defaultMediaRoot,
		Logger:            logMgr.Logger(domain.ScopeTransfer),
	}
	var (
		apiServerRef atomic.Pointer[api.Server]
		tgPollCtrl   *telegramPollingController
	)
	onMediaServerSynced := func() {
		libraryChecker.InvalidatePresenceCache()
		if srv := apiServerRef.Load(); srv != nil {
			srv.InvalidateDashboardStatCache()
		}
	}
	registerBuiltinSchedulerJobs(sched, siteChain, subChain, subRepo, mediaChain, msMgr, treeSync, strmWriter, strmAuditor, strmProber, cloudClient, cloud139Client, transferChain, defaultMediaRoot, defaultStrmRoot, defaultRedirectBaseURL, cfgMgr, lruCache, cacheReg, bus, lexEngine, database, tfJobDeps, cloud115Log, subNowFunc, newSubCooldown, scheduleSearchDelay, onMediaServerSynced)
	wfTriggerUnsub := api.BootstrapWorkflowTriggers(ctx, database, sched, wfEngine, bus, logMgr.Logger(domain.ScopeWorkflow))
	sched.Start()
	if cloudClient != nil {
		transferLog := logMgr.Logger(domain.ScopeTransfer)
		cloudClient.SetOnTransferGuardRecovered(func(reason string) {
			if transferLog != nil {
				transferLog.Info("115 风控冷却已结束，自动触发下载文件整理与离线巡检以重整受阻任务",
					"reason", reason, "job_id", scheduler.JobTransfer, "offline_job_id", scheduler.JobCloud115OfflineSync)
			}
			// 交由调度器 TriggerAsync 纳入 baseCtx 与 inFlightWG，保证停机 Step 2 确定性排空且自动防重入合并
			_ = sched.TriggerAsync(scheduler.JobTransfer)
			_ = sched.TriggerAsync(scheduler.JobCloud115OfflineSync)
		})
	}

	msSnapshotSyncer := newMediaServerSnapshotSyncer(msMgr, database, logMgr.Logger(domain.ScopeMediaServer))

	// 16. 初始化 Telegram 双向交互与命令管理分发器（斜杠命令 + 搜片一键订阅 + 订阅/下载控制 + 删片/审批/入库链接）
	tgHandler := api.NewTelegramBotHandler(api.TelegramBotDeps{
		ClientProvider: func() *notify.TelegramClient {
			if srv := apiServerRef.Load(); srv != nil {
				return srv.TelegramClient()
			}
			return tgClient
		},
		DB:             database,
		Config:         cfgMgr,
		Logs:           logMgr,
		Cache:          lruCache,
		Bus:            bus,
		WebhookProc:    webhookProc,
		Cloud115:       cloudClient,
		PluginMgr:      pluginMgr,
		Downloader:     dlMgr,
		MediaServer:    msMgr,
		Metadata:       metaAgg,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
		SiteChain:      siteChain,
		Scheduler:      sched,
		TriggerMediaSync: func() {
			if msSnapshotSyncer != nil {
				msSnapshotSyncer.TriggerAsync(0)
			}
		},
		RetryTransferHistory: func(rctx context.Context, historyID int64) (string, error) {
			if srv := apiServerRef.Load(); srv != nil {
				return srv.RetryTransferHistoryByID(rctx, historyID)
			}
			return "", errors.New("API 服务尚未就绪")
		},
		OnClearCache: func() int {
			if srv := apiServerRef.Load(); srv != nil {
				return srv.ClearRuntimeCaches()
			}
			return 0
		},
		Superuser: boot.Superuser,
	})
	tgPollCtrl = newTelegramPollingController(tgHandler, notifLog, opts.DisableTelegramPolling)

	// 17. 初始化 MCP 2.0 Streamable HTTP 网关（mpm_ SHA-256 个人令牌实时权限裁剪）
	baseDeps := api.Dependencies{
		Config:                 cfgMgr,
		DB:                     database,
		Logs:                   logMgr,
		Cache:                  lruCache,
		CacheRegistry:          cacheReg,
		Bus:                    bus,
		Auth:                   authSvc,
		Recognizer:             recognizer,
		Filter:                 torrentFilter,
		LexEngine:              lexEngine,
		FilterEngine:           filterEngine,
		ExtModelClient:         extClient,
		CategoryMatcher:        catMatcher,
		LocalProber:            localProber,
		SiteRegistry:           siteReg,
		SiteAuthMgr:            siteAuthMgr,
		SiteSentinel:           siteSentinel,
		SearchEngine:           searchEng,
		Downloader:             dlMgr,
		Metadata:               metaAgg,
		LocalScraper:           localScraper,
		Notifier:               notifier,
		TemplateSandbox:        tplSandbox,
		TelegramClient:         tgClient,
		TelegramHandler:        tgHandler,
		SiteChain:              siteChain,
		MediaChain:             mediaChain,
		SearchChain:            searchChain,
		TransferChain:          transferChain,
		SubscribeChain:         subChain,
		SubscribeRepo:          subRepo,
		WorkflowEngine:         wfEngine,
		WorkflowSim:            wfSim,
		Scheduler:              sched,
		Cloud115:               cloudClient,
		Cloud139:               cloud139Client,
		TreeSync:               treeSync,
		StrmWriter:             strmWriter,
		StrmAuditor:            strmAuditor,
		StrmProber:             strmProber,
		StrmGenerator:          strmGenerator,
		PlayHealth:             playHealth,
		ShareMounter:           shareMounter,
		RedirectHandler:        redirectHandler,
		DefaultStrmRoot:        defaultStrmRoot,
		DefaultRedirectBaseURL: defaultRedirectBaseURL,
		MediaProxyCtrl:         neoWarpCtrl,
		MediaServer:            msMgr,
		WebhookProc:            webhookProc,
		PluginManager:          pluginMgr,
		PluginHost:             pluginMgr,
		SiteAuth:               siteAuthMgr,
		DashboardProvider:      api.NewDashboardProvider(dlMgr, sched),
	}

	mcpAuth := mcp.NewAuthenticator(mcp.AuthConfig{
		APITokenProvider: boot.GetAPIToken,
		Superuser:        boot.Superuser,
		KeyStore:         api.NewDBMCPKeyStore(database, boot.Superuser),
	})
	baseDeps.MCPServer = mcp.NewServer(mcpAuth, api.NewMCPBackend(baseDeps))
	if pluginMgr != nil {
		pluginMgr.SetLifecycleListener(func(_, _ string) {
			if baseDeps.MCPServer != nil {
				baseDeps.MCPServer.NotifyToolsListChanged()
			}
		})
	}

	apiServer := api.NewServer(baseDeps)
	apiServerRef.Store(apiServer)
	syncTelegramClient := func(tgCli *notify.TelegramClient) {
		apiServer.SetTelegramClient(tgCli)
		if tgPollCtrl != nil {
			tgPollCtrl.Sync(tgCli)
		}
	}
	// 通知渠道与代理/元数据配置保存后同步原子刷新驱动，彻底消除刚点保存立刻推消息或点自检命中旧客户端的竞态
	apiServer.SetOnConfigSaved(func(c context.Context, key string) {
		switch key {
		case "Notifications", "NotificationSwitchs":
			tgCli := reloadNotifiersLocked(c)
			syncTelegramClient(tgCli)
		case "PROXY_HOST", "Env:PROXY_HOST":
			tgCli := reloadNotifiersLocked(c)
			syncTelegramClient(tgCli)
			reloadMetadataLocked(c)
			if pluginMgr != nil {
				pluginMgr.RefreshProxyConfig()
			}
		case "TMDB_API_KEY", "Env:TMDB_API_KEY", "TMDB_API_DOMAIN", "Env:TMDB_API_DOMAIN",
			"TMDB_IMAGE_DOMAIN", "Env:TMDB_IMAGE_DOMAIN", "TVDB_V4_API_KEY", "Env:TVDB_V4_API_KEY":
			reloadMetadataLocked(c)
		case "LOG_MAX_FILE_SIZE", "Env:LOG_MAX_FILE_SIZE":
			applyLogRotateSizeFromConfig(c, cfgMgr, logMgr)
		case "COOKIECLOUD_INTERVAL", "Env:COOKIECLOUD_INTERVAL":
			applyBuiltinIntervalOverrideHot(c, cfgMgr, database, sched, scheduler.JobCookieCloud, "COOKIECLOUD_INTERVAL", "", "", time.Minute)
		case "SUBSCRIBE_RSS_INTERVAL", "Env:SUBSCRIBE_RSS_INTERVAL":
			applyBuiltinIntervalOverrideHot(c, cfgMgr, database, sched, scheduler.JobSubscribeRefresh, "SUBSCRIBE_RSS_INTERVAL", "subscribe_rss_schedule", "subscribe_rss_interval", time.Minute)
		case "SUBSCRIBE_SEARCH_INTERVAL", "Env:SUBSCRIBE_SEARCH_INTERVAL", "SUBSCRIBE_SEARCH", "Env:SUBSCRIBE_SEARCH":
			applyBuiltinIntervalOverrideHot(c, cfgMgr, database, sched, scheduler.JobSubscribeSearch, "SUBSCRIBE_SEARCH_INTERVAL", "subscribe_search_schedule", "subscribe_search_interval", time.Hour)
		case "FilterSubscribeStrategy":
			applyBuiltinIntervalOverrideHot(c, cfgMgr, database, sched, scheduler.JobSubscribeRefresh, "SUBSCRIBE_RSS_INTERVAL", "subscribe_rss_schedule", "subscribe_rss_interval", time.Minute)
			applyBuiltinIntervalOverrideHot(c, cfgMgr, database, sched, scheduler.JobSubscribeSearch, "SUBSCRIBE_SEARCH_INTERVAL", "subscribe_search_schedule", "subscribe_search_interval", time.Hour)
		case "NeoWarpConfig":
			syncNeoWarpFromConfig(c, database, neoWarpCtrl, sysLog)
		case "SiteNetwork", "SITE_MESSAGE_INTERVAL", "Env:SITE_MESSAGE_INTERVAL":
			applySiteNetworkConfig(c, database, cfgMgr, siteSentinel, sched)
		}
	})

	// 18. 绑定业务事件自动推送（订阅新增/完成、整理完成/失败、下载开始）、115 LifeEvent 增量 STRM 同步与配置变更零重启热更新监听
	var eventUnsubs []func()
	eventUnsubs = append(eventUnsubs, unregMetaCaches)
	if tgPollCtrl != nil {
		eventUnsubs = append(eventUnsubs, tgPollCtrl.Stop)
		tgPollCtrl.Sync(tgClient)
	}
	eventUnsubs = append(eventUnsubs, msSnapshotSyncer.Close)
	eventUnsubs = append(eventUnsubs, wfTriggerUnsub)
	eventUnsubs = append(eventUnsubs, bindNotificationEvents(bus, database, notifier, mediaChain, catMatcher, transferChain))
	eventUnsubs = append(eventUnsubs, bindSiteNotificationEvents(bus, database, notifier))
	eventUnsubs = append(eventUnsubs, bindCloudLifeEventToStrm(bus, database, defaultStrmRoot, defaultRedirectBaseURL, strmWriter, cloud115Log))
	if bus != nil {
		eventUnsubs = append(eventUnsubs, bus.Subscribe(domain.EventMediaServerRefresh, func(_ context.Context, _ domain.Event) {
			libraryChecker.InvalidatePresenceCache()
			// 入库高峰期合并全库快照拉取：至少防抖 5s 且距上次全库同步完成至少间隔 60s，避免连续多集入库反复全量拖垮媒体服
			msSnapshotSyncer.TriggerAsyncThrottled(5*time.Second, 60*time.Second)
		}))
		eventUnsubs = append(eventUnsubs, bus.Subscribe(domain.EventTransferComplete, func(_ context.Context, _ domain.Event) {
			libraryChecker.InvalidatePresenceCache()
		}))
		eventUnsubs = append(eventUnsubs, bus.Subscribe(domain.EventCloudUploaded, func(_ context.Context, _ domain.Event) {
			libraryChecker.InvalidatePresenceCache()
		}))
		eventUnsubs = append(eventUnsubs, bus.Subscribe(domain.EventConfigUpdated, func(_ context.Context, ev domain.Event) {
			if m, ok := ev.Payload.(map[string]any); ok {
				if key, _ := m["key"].(string); key == "MediaServers" {
					libraryChecker.InvalidatePresenceCache()
				}
			}
		}))
		eventUnsubs = append(eventUnsubs, bus.Subscribe(domain.EventSubscribeComplete, func(_ context.Context, _ domain.Event) {
			apiServer.InvalidateSubscribeCalendarCache()
		}))
	}
	eventUnsubs = append(eventUnsubs, bindConfigHotReload(
		bus,
		database,
		cfgMgr,
		dlMgr,
		msMgr,
		notifier,
		filterEngine,
		lexEngine,
		tmdbCli,
		tvdbCli,
		transferChain,
		strmWriter,
		strmAuditor,
		treeSync,
		webhookProc,
		apiServer,
		boot.ConfigDir,
		boot.DBSQLitePath,
		defaultMediaRoot,
		defaultStrmRoot,
		defaultRedirectBaseURL,
		sysLog,
		reloadNotifiersLocked,
		reloadMetadataLocked,
		msSnapshotSyncer,
		tgPollCtrl,
		pluginMgr,
	))
	// 置于事件解绑之后关闭，确保停机阶段不再涌入新统计并完成最后一次刷盘（早于 DB TruncateAndClose）
	eventUnsubs = append(eventUnsubs, siteStatFlush.Close)

	msSnapshotSyncer.SetOnSynced(func() {
		libraryChecker.InvalidatePresenceCache()
		apiServer.InvalidateDashboardStatCache()
	})

	// 启动完成后后台异步同步一次在线媒体服快照至 mediaserveritem（带超时与优雅停机保护，不阻塞启动）
	if msMgr != nil && len(msMgr.ListClients()) > 0 {
		msSnapshotSyncer.TriggerAsync(0)
	}

	return &App{
		Bootstrap:            boot,
		Config:               cfgMgr,
		DB:                   database,
		Logs:                 logMgr,
		Cache:                lruCache,
		CacheRegistry:        cacheReg,
		Bus:                  bus,
		Auth:                 authSvc,
		APIServer:            apiServer,
		Scheduler:            sched,
		Cloud115:             cloudClient,
		UploadCache:          uploadCache,
		Cloud139:             cloud139Client,
		StrmWriter:           strmWriter,
		PlayHealth:           playHealth,
		PluginMgr:            pluginMgr,
		Notifier:             notifier,
		TGHandler:            tgHandler,
		Downloader:           dlMgr,
		MediaServer:          msMgr,
		WebhookProc:          webhookProc,
		SelfDeleteSuppressor: selfDeleteSuppressor,
		TMDBClient:           tmdbCli,
		MetaAggregator:       metaAgg,
		TransferChain:        transferChain,
		SubscribeChain:       subChain,
		SubscribeRepo:        subRepo,
		NeoWarpCtrl:          neoWarpCtrl,
		TGPollCtrl:           tgPollCtrl,
		SubUnbind:            subUnbind,
		EventUnsubs:          eventUnsubs,
		baseCancel:           appBaseCancel,
	}, nil
}

// ShutdownStepsFor 构造严格遵循计划第 12 章的 6 步确定性优雅停机计划。
func (a *App) ShutdownStepsFor(httpServer *http.Server) ShutdownSteps {
	return ShutdownSteps{
		DrainHTTP: func(ctx context.Context) error {
			if a.baseCancel != nil {
				a.baseCancel()
			}
			if a.TGPollCtrl != nil {
				a.TGPollCtrl.Stop()
			}
			var err1, err2 error
			if httpServer != nil {
				err1 = httpServer.Shutdown(ctx)
			}
			if a.NeoWarpCtrl != nil {
				err2 = a.NeoWarpCtrl.Stop(ctx)
			}
			if err1 != nil {
				return err1
			}
			return err2
		},
		StopScheduler: func(ctx context.Context) error {
			var (
				wg       sync.WaitGroup
				schedErr error
				subErr   error
				whErr    error
			)
			if a.Scheduler != nil {
				wg.Add(1)
				go func() {
					defer wg.Done()
					schedErr = a.Scheduler.Stop(ctx)
				}()
			}
			if a.SubscribeChain != nil {
				wg.Add(1)
				go func() {
					defer wg.Done()
					subErr = a.SubscribeChain.CloseContext(ctx)
				}()
			}
			if a.WebhookProc != nil {
				wg.Add(1)
				go func() {
					defer wg.Done()
					whErr = a.WebhookProc.Shutdown(ctx)
				}()
			}
			wg.Wait()
			if schedErr != nil {
				return schedErr
			}
			if subErr != nil {
				return subErr
			}
			return whErr
		},
		Save115Resume: func(ctx context.Context) error {
			var errs []error

			// 3.1 先停止接收并排空 background=true 后台批量整理，避免截断正在写库/落盘的当前项
			if a.APIServer != nil {
				bgCtx, bgCancel := splitShutdownBudget(ctx, 0.4, 3*time.Second)
				if err := a.APIServer.CloseBackgroundTransfers(bgCtx); err != nil {
					errs = append(errs, fmt.Errorf("排空后台批量整理超时: %w", err))
				}
				bgCancel()
			}

			// 3.2 再停止接收并等待在途异步上传与整理收尾（含 OnAsyncComplete）优雅完成或超时后保存断点退出
			if a.TransferChain != nil {
				tfCtx, tfCancel := reserveTailShutdownBudget(ctx, 1500*time.Millisecond)
				if err := a.TransferChain.CloseContext(tfCtx); err != nil {
					errs = append(errs, fmt.Errorf("排空异步上传与整理收尾超时: %w", err))
				}
				tfCancel()
			}

			// 3.3 待全部在途上传协程退出并完成断点回写后，再执行 UploadCache 刷盘并立起关闭围栏
			cacheCtx := ctx
			var cacheCancel context.CancelFunc
			if cacheCtx.Err() != nil {
				cacheCtx, cacheCancel = context.WithTimeout(context.Background(), 2*time.Second)
			}
			if a.UploadCache != nil {
				if err := a.UploadCache.Close(cacheCtx); err != nil {
					errs = append(errs, err)
				}
			} else if a.Cloud115 != nil && a.DB != nil {
				resumes := a.Cloud115.SnapshotPendingResumes()
				if len(resumes) > 0 {
					if err := a.DB.SetConfig(cacheCtx, api.Cloud115PendingResumesConfigKey, resumes); err != nil {
						errs = append(errs, err)
					}
				} else {
					_ = a.DB.DeleteConfig(cacheCtx, api.Cloud115PendingResumesConfigKey)
				}
			}
			if cacheCancel != nil {
				cacheCancel()
			}
			if a.Cloud115 != nil {
				a.Cloud115.Close()
			}
			return errors.Join(errs...)
		},
		ReapPlugins: func(ctx context.Context) error {
			if a.PluginMgr != nil {
				return a.PluginMgr.Shutdown(ctx)
			}
			return nil
		},
		DrainLogsAndBus: func(ctx context.Context) error {
			var errs []error

			// 5.1 保持全部订阅者活跃，在超时预算内先调用 Bus.WaitIdle 等待已发布在途事件（含入库核销/通知/STRM 联动及链式派生事件）全部消费完毕
			if a.Bus != nil {
				busCtx, busCancel := reserveTailShutdownBudget(ctx, 2*time.Second)
				if err := a.Bus.WaitIdle(busCtx); err != nil {
					errs = append(errs, fmt.Errorf("排空事件总线超时: %w", err))
				}
				busCancel()
			}

			// 5.2 事件消费完毕（或超时兜底）后再解绑订阅、刷出通知聚合器并关闭下游组件
			for _, unsub := range a.EventUnsubs {
				if unsub != nil {
					unsub()
				}
			}
			if a.SubUnbind != nil {
				a.SubUnbind()
			}
			if a.PlayHealth != nil {
				_ = a.PlayHealth.Close(ctx)
			}
			if a.MediaServer != nil {
				_ = a.MediaServer.Close(ctx)
			}
			if a.Notifier != nil {
				notifyCtx := ctx
				var notifyCancel context.CancelFunc
				if notifyCtx.Err() != nil {
					notifyCtx, notifyCancel = context.WithTimeout(context.Background(), 2*time.Second)
				}
				if err := a.Notifier.Close(notifyCtx); err != nil {
					errs = append(errs, err)
				}
				if notifyCancel != nil {
					notifyCancel()
				}
			}
			if a.Bus != nil {
				a.Bus.Close()
			}
			if a.MetaAggregator != nil {
				a.MetaAggregator.Close()
			}
			if closer, ok := a.Cache.(interface{ Close() }); ok {
				closer.Close()
			}
			if a.Logs != nil {
				logCtx := ctx
				var logCancel context.CancelFunc
				if logCtx.Err() != nil {
					logCtx, logCancel = context.WithTimeout(context.Background(), 2*time.Second)
				}
				if err := a.Logs.Close(logCtx); err != nil {
					errs = append(errs, err)
				}
				if logCancel != nil {
					logCancel()
				}
			}
			return errors.Join(errs...)
		},
		TruncateAndClose: func(ctx context.Context) error {
			if a.DB == nil {
				return nil
			}
			return a.DB.TruncateAndClose(ctx)
		},
		OnStep: func(step int, name string, err error) {
			if err != nil {
				_, _ = fmt.Fprintf(os.Stderr, "[mp-neo] 停机步骤 %d (%s) 警告: %v\n", step, name, err)
			}
		},
	}
}

// splitShutdownBudget 从父停机上下文按比例切分出不超过 maxDur 的阶段预算。
func splitShutdownBudget(parent context.Context, ratio float64, maxDur time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	if deadline, ok := parent.Deadline(); ok {
		rem := time.Until(deadline)
		if rem <= 0 {
			return context.WithCancel(parent)
		}
		d := time.Duration(float64(rem) * ratio)
		if d <= 0 {
			d = rem / 2
		}
		if maxDur > 0 && d > maxDur {
			d = maxDur
		}
		return context.WithTimeout(parent, d)
	}
	if maxDur > 0 {
		return context.WithTimeout(parent, maxDur)
	}
	return context.WithCancel(parent)
}

// reserveTailShutdownBudget 从父停机上下文预留尾部收尾预算（用于 UploadCache 刷盘、通知关闭与日志落盘）。
func reserveTailShutdownBudget(parent context.Context, reserve time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	if deadline, ok := parent.Deadline(); ok {
		rem := time.Until(deadline)
		if rem <= 0 {
			return context.WithCancel(parent)
		}
		if rem > reserve+200*time.Millisecond {
			return context.WithTimeout(parent, rem-reserve)
		}
		return context.WithTimeout(parent, rem*60/100)
	}
	return context.WithCancel(parent)
}

func registerBuiltinSchedulerJobs(
	sched *scheduler.Scheduler,
	siteChain *chain.SiteChain,
	subChain *chain.SubscribeChain,
	subRepo *chain.DBSubscribeRepository,
	mediaChain *chain.MediaChain,
	msMgr *mediaserver.Manager,
	treeSync *cloud115.TreeSynchronizer,
	strmWriter *strm.Writer,
	auditor *strm.Auditor,
	strmProber *strm.MediaInfoProber,
	cloudClient *cloud115.Client,
	cloud139Client *cloud139.Client,
	transferChain *chain.TransferChain,
	defaultMediaRoot, defaultStrmRoot, defaultRedirectBaseURL string,
	cfgMgr *config.Manager,
	lruCache cache.Store,
	cacheReg *cache.Registry,
	bus *eventbus.Bus,
	lexEngine *metainfo.Engine,
	database *db.DB,
	tfDeps transferJobDeps,
	cloudLog *slog.Logger,
	subNowFunc func() time.Time,
	newSubCooldown time.Duration,
	scheduleSearchDelay func(context.Context) error,
	onMediaServerSynced func(),
) {
	handlers := map[string]scheduler.JobFunc{
		scheduler.JobCookieCloud: func(ctx context.Context, _ scheduler.ProgressReporter) error {
			if siteChain == nil || cfgMgr == nil {
				return nil
			}
			host := cfgMgr.GetString(ctx, "COOKIECLOUD_HOST", "")
			uuid := cfgMgr.GetString(ctx, "COOKIECLOUD_KEY", "")
			pwd := cfgMgr.GetString(ctx, "COOKIECLOUD_PASSWORD", "")
			enableLocal := cfgMgr.GetBool(ctx, "COOKIECLOUD_ENABLE_LOCAL", false)
			onlyOnInvalid := true
			if rawSN, ok, _ := database.GetConfig(ctx, "SiteNetwork"); ok {
				if snMap, isMap := rawSN.(map[string]any); isMap {
					if v, has := snMap["cookiecloud_only_on_invalid"]; has {
						if b, ok2 := parseFlexBool(v); ok2 {
							onlyOnInvalid = b
						}
					}
					if !enableLocal {
						if v, has := snMap["cookiecloud_enable_local"]; has {
							if b, ok2 := parseFlexBool(v); ok2 {
								enableLocal = b
							}
						}
					}
				}
			}
			if (!enableLocal && host == "") || uuid == "" || pwd == "" {
				scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
					Changed: false,
					Summary: "未配置 CookieCloud 参数，已跳过",
				})
				return nil
			}
			if rawFlag, ok := cfgMgr.GetRuntimeEnv(ctx, "COOKIECLOUD_ONLY_ON_INVALID"); ok && rawFlag != nil {
				if b, ok2 := parseFlexBool(rawFlag); ok2 {
					onlyOnInvalid = b
				}
			}
			var blacklist []string
			if rawBL, ok := cfgMgr.GetRuntimeEnv(ctx, "COOKIECLOUD_BLACKLIST"); ok && rawBL != nil {
				blacklist = extractStringSlice(rawBL)
			}
			if database != nil {
				if rows, lerr := database.ListSites(ctx); lerr == nil {
					for _, row := range rows {
						if row.Note != nil {
							if bl, ok := parseFlexBool(row.Note["cookiecloud_blacklist"]); ok && bl {
								if d := strings.TrimSpace(row.Domain); d != "" {
									blacklist = append(blacklist, d)
								}
								if u := strings.TrimSpace(row.URL); u != "" {
									blacklist = append(blacklist, u)
								}
							}
						}
					}
				}
			}
			localCCDir := "./config/cookies"
			if cfgMgr.Bootstrap != nil && strings.TrimSpace(cfgMgr.Bootstrap.ConfigDir) != "" {
				localCCDir = filepath.Join(strings.TrimSpace(cfgMgr.Bootstrap.ConfigDir), "cookies")
			}
			rep, err := siteChain.SyncCookieCloudWithOptions(ctx, indexer.CookieCloudConfig{
				ServerURL:   host,
				UUID:        uuid,
				Password:    pwd,
				EnableLocal: enableLocal,
				LocalDir:    localCCDir,
			}, chain.CookieCloudSyncOptions{
				Blacklist:     blacklist,
				OnlyOnInvalid: onlyOnInvalid,
				ProxyURL:      resolveEffectiveProxyURL(ctx, cfgMgr, database),
			})
			if err != nil {
				return err
			}
			created := len(rep.CreatedDomains)
			updated := len(rep.UpdatedDomains)
			rssUpdated := len(rep.RSSUpdatedDomains)
			cfPatched := len(rep.PatchedCFOnly)
			skipped := len(rep.SkippedHealthy)
			failed := len(rep.FailedDomains)
			unauth := len(rep.SkippedUnauthDomains)
			changed := created > 0 || updated > 0 || rssUpdated > 0 || cfPatched > 0
			var summary string
			if rep.TotalDomains == 0 {
				summary = "未拉取到任何有效站点 Cookie，已跳过"
			} else {
				var parts []string
				if created > 0 {
					parts = append(parts, fmt.Sprintf("新增 %d 个站点", created))
				}
				if updated > 0 {
					parts = append(parts, fmt.Sprintf("更新 %d 个站点 Cookie", updated))
				}
				if rssUpdated > 0 {
					parts = append(parts, fmt.Sprintf("补齐 RSS %d 个站点", rssUpdated))
				}
				if cfPatched > 0 {
					parts = append(parts, fmt.Sprintf("补齐 CF %d 个", cfPatched))
				}
				if unauth > 0 {
					parts = append(parts, fmt.Sprintf("未认证跳过 %d 个私有站", unauth))
				}
				if failed > 0 {
					parts = append(parts, fmt.Sprintf("校验失败 %d 个", failed))
				}
				if len(parts) == 0 {
					summary = fmt.Sprintf("检查 %d 个站点均有效，无需覆盖", skipped)
				} else {
					summary = strings.Join(parts, "，")
					if skipped > 0 {
						summary += fmt.Sprintf("（跳过健康 %d 个）", skipped)
					}
				}
			}
			scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
				Changed: changed,
				Summary: summary,
				Metrics: map[string]any{
					"created":        created,
					"succeeded":      updated,
					"cf_patched":     cfPatched,
					"skipped":        skipped,
					"failed":         failed,
					"skipped_unauth": unauth,
				},
			})
			return nil
		},
		scheduler.JobUserAuth: func(ctx context.Context, _ scheduler.ProgressReporter) error {
			if siteChain == nil {
				return nil
			}
			beforeLevel := siteChain.AuthStatus().AuthLevel
			opts := indexer.ReverifyOptions{Force: false}
			if userAuthInterval, custom := resolveUserAuthReverifyInterval(ctx, cfgMgr, database); custom && userAuthInterval < indexer.DefaultReverifyMinAge {
				minAge := userAuthInterval - time.Minute
				if minAge < 30*time.Minute {
					minAge = 30 * time.Minute
				}
				opts.MinAge = minAge
			}
			res, err := siteChain.ReverifyAuthWithOptions(ctx, opts)
			if err != nil {
				return err
			}
			changed := !res.Success || res.AuthLevel != beforeLevel
			summary := fmt.Sprintf("站点认证状态正常（auth_level=%d）", res.AuthLevel)
			if !res.Success {
				summary = fmt.Sprintf("站点认证复验异常：%s", res.Message)
			} else if res.AuthLevel != beforeLevel {
				summary = fmt.Sprintf("站点认证级别更新：%d → %d", beforeLevel, res.AuthLevel)
			}
			scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
				Changed: changed,
				Summary: summary,
				Metrics: map[string]any{
					"auth_level": res.AuthLevel,
					"succeeded":  res.Success,
				},
			})
			return nil
		},
		scheduler.JobSiteDataRefresh: func(ctx context.Context, _ scheduler.ProgressReporter) error {
			if siteChain == nil {
				return nil
			}
			res, err := siteChain.RefreshAllUserData(ctx, 4)
			if err != nil {
				return err
			}
			scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
				Changed: len(res) > 0,
				Summary: fmt.Sprintf("已刷新 %d 个站点用户数据", len(res)),
				Metrics: map[string]any{"count": len(res), "succeeded": len(res)},
			})
			return nil
		},
		scheduler.JobSiteMessageCheck: func(ctx context.Context, _ scheduler.ProgressReporter) error {
			if siteChain == nil {
				return nil
			}
			policy := loadSiteNotificationPolicy(ctx, database, cfgMgr)
			if !policy.SiteMessageEnabled {
				scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
					Changed: false,
					Summary: "站点站内信巡检已关闭，跳过本次检查",
				})
				return nil
			}
			rep, err := siteChain.CheckUnreadMessages(ctx, "", 4)
			if err != nil {
				return err
			}
			summary := fmt.Sprintf("巡检 %d 站，发现 %d 条新站内信", rep.CheckedSites, rep.NewMessages)
			if rep.BaselinedCount > 0 {
				summary += fmt.Sprintf("，建基线归档 %d 条历史未读", rep.BaselinedCount)
			}
			if rep.FailedSites > 0 {
				summary += fmt.Sprintf("，异常 %d 站", rep.FailedSites)
			}
			scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
				Changed: rep.NewMessages > 0 || rep.BaselinedCount > 0 || rep.FailedSites > 0,
				Summary: summary,
				Metrics: map[string]any{
					"checked":      rep.CheckedSites,
					"new_messages": rep.NewMessages,
					"baselined":    rep.BaselinedCount,
					"failed":       rep.FailedSites,
				},
			})
			return nil
		},
		scheduler.JobSubscribeRefresh: func(ctx context.Context, report scheduler.ProgressReporter) error {
			if subChain == nil {
				return nil
			}
			// 1. 巡检回收停滞 0 进度死种并拉黑换源
			reaped, reapErr := subChain.ReapStalledDownloads(ctx)
			// 2. 按活跃非暂停订阅实际用到的站点并集，根据 SUBSCRIBE_MODE 执行 RSS 或 Spider 站点页增量抓取
			var (
				activeSubs int
				rssFetched int
				dispatched int
			)
			subMode := resolveSubscribeMode(ctx, cfgMgr, database)
			modeLabel := "RSS"
			if subMode == "spider" {
				modeLabel = "Spider"
			}
			rssDisabled := isSubscribeRSSDisabled(ctx, cfgMgr, database)
			if siteChain != nil && subRepo != nil && !rssDisabled {
				subs, err := subRepo.ListActiveSubscribesLite(ctx)
				if err == nil {
					activeSubs = len(subs)
				}
				if err == nil && len(subs) > 0 {
					rssSiteIDs, explicitEmpty := loadRssSiteIDsFromDB(ctx, database, siteChain)
					if !explicitEmpty || len(rssSiteIDs) > 0 {
						targetSiteIDs, hasActive := chain.CollectSubscribedRSSSiteIDs(subs, rssSiteIDs)
						if hasActive {
							var (
								torrents []domain.TorrentInfo
								ferr     error
							)
							if subMode == "spider" {
								if report != nil {
									report(30, "正在抓取订阅站点列表页 (Spider) 增量源", nil)
								}
								torrents, ferr = siteChain.FetchSpiderFeeds(ctx, targetSiteIDs, 4)
							} else {
								if report != nil {
									report(30, "正在抓取订阅站点 RSS 增量源", nil)
								}
								torrents, ferr = siteChain.FetchRSSFeeds(ctx, targetSiteIDs, 4)
							}
							if ferr == nil && len(torrents) > 0 {
								rssFetched = len(torrents)
								if report != nil {
									report(70, fmt.Sprintf("正在匹配 %d 条 %s 种子", len(torrents), modeLabel), nil)
								}
								if matched, perr := subChain.ProcessRSSBatchWithSubs(ctx, torrents, subs); perr == nil {
									dispatched = matched
								}
							}
						}
					}
				}
			}
			changed := len(reaped) > 0 || dispatched > 0
			summary := fmt.Sprintf("扫描 %d 个订阅 / %d 条 %s，无新增命中", activeSubs, rssFetched, modeLabel)
			if changed {
				summary = fmt.Sprintf("%s 推送 %d 个，回收死种 %d 个（抓源 %d 条）", modeLabel, dispatched, len(reaped), rssFetched)
			}
			scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
				Changed: changed,
				Summary: summary,
				Metrics: map[string]any{
					"mode":        subMode,
					"active_subs": activeSubs,
					"rss_count":   rssFetched,
					"selected":    dispatched,
					"reaped":      len(reaped),
				},
			})
			return reapErr
		},
		scheduler.JobSubscribeSearch: func(ctx context.Context, report scheduler.ProgressReporter) error {
			if subChain == nil || subRepo == nil {
				return nil
			}
			// 检查是否已关闭定时补搜（SUBSCRIBE_SEARCH_INTERVAL == 0 / "off" 或 FilterSubscribeStrategy.subscribe_search_schedule == false）
			if isSubscribeSearchDisabled(ctx, cfgMgr, database) {
				scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
					Changed: false,
					Summary: "已关闭订阅定时补搜，跳过本次执行",
				})
				return nil
			}
			// 遍历 Running('R') 与完结洗版待机 Hold('H')，轻量查询省略巨型 decision_summary
			eligible, err := subRepo.ListSubscribesByStatesLite(ctx, chain.SubscribeStateRunning, chain.SubscribeStateHold)
			if err != nil {
				return err
			}
			var (
				checked  int
				selected int
				found    int
			)
			if scheduleSearchDelay != nil {
				// 显式注入自定义延迟（如单测）时保持串行按序执行
				for i, sub := range eligible {
					if i > 0 {
						if derr := scheduleSearchDelay(ctx); derr != nil {
							return derr
						}
					}
					checked++
					if round, rerr := subChain.ExecuteSubscribeSearch(ctx, sub.ID, "schedule", nil); rerr == nil && round != nil {
						found += round.TotalFound
						selected += round.SelectedCount
					}
					if report != nil && len(eligible) > 0 {
						report(float64(i+1)*100/float64(len(eligible)), fmt.Sprintf("已补搜 %d/%d 个订阅", i+1, len(eligible)), nil)
					}
				}
			} else if len(eligible) > 0 {
				// 生产默认：4 路有界并发 Worker 池 + Per-Site 信号量精准按站点限流（72 订阅补搜从 765s-2929s 压降至 ~15-35s）
				workers := 4
				if len(eligible) < workers {
					workers = len(eligible)
				}
				jobs := make(chan *chain.SubscribeRecord, len(eligible))
				for _, sub := range eligible {
					jobs <- sub
				}
				close(jobs)

				var (
					wg      sync.WaitGroup
					resMu   sync.Mutex
					doneCnt int
				)
				for w := 0; w < workers; w++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						for sub := range jobs {
							if ctx.Err() != nil {
								return
							}
							round, rerr := subChain.ExecuteSubscribeSearch(ctx, sub.ID, "schedule", nil)
							resMu.Lock()
							checked++
							doneCnt++
							curDone := doneCnt
							if rerr == nil && round != nil {
								found += round.TotalFound
								selected += round.SelectedCount
							}
							resMu.Unlock()
							if report != nil {
								report(float64(curDone)*100/float64(len(eligible)), fmt.Sprintf("已补搜 %d/%d 个订阅", curDone, len(eligible)), nil)
							}
						}
					}()
				}
				wg.Wait()
				if ctx.Err() != nil {
					return ctx.Err()
				}
			}
			summary := fmt.Sprintf("巡检 %d 个订阅，无新增推送", checked)
			if selected > 0 {
				summary = fmt.Sprintf("巡检 %d 个订阅，命中并推送 %d 个下载任务", checked, selected)
			}
			scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
				Changed: selected > 0,
				Summary: summary,
				Metrics: map[string]any{"checked": checked, "found": found, "selected": selected},
			})
			return nil
		},
		scheduler.JobNewSubscribeSearch: func(ctx context.Context, _ scheduler.ProgressReporter) error {
			if subChain == nil || subRepo == nil {
				return nil
			}
			// 仅轻量查询 state='N'，避免每 5 分钟全量加载并反序列化所有活跃订阅的 decision_summary
			subs, err := subRepo.ListSubscribesByStatesLite(ctx, chain.SubscribeStateNew)
			if err != nil {
				return err
			}
			now := subNowFunc()
			var newCount, delayedCount, selected, found int
			for _, sub := range subs {
				// 新建订阅 1 分钟编辑冷静期：留出修改规则/站点/起播集时间，避免误下
				if chain.ShouldDelayNewSubscribe(sub, now, newSubCooldown) {
					delayedCount++
					continue
				}
				newCount++
				if round, rerr := subChain.ExecuteSubscribeSearch(ctx, sub.ID, "new_sub", nil); rerr == nil && round != nil {
					found += round.TotalFound
					selected += round.SelectedCount
				}
			}
			summary := "无待首搜的新建订阅"
			if newCount > 0 {
				summary = fmt.Sprintf("首搜 %d 个新建订阅，命中 %d 条，推送 %d 个任务", newCount, found, selected)
			} else if delayedCount > 0 {
				summary = fmt.Sprintf("%d 个新建订阅处于 1 分钟编辑冷静期，下轮首搜", delayedCount)
			}
			scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
				Changed: newCount > 0,
				Summary: summary,
				Metrics: map[string]any{"count": newCount, "delayed": delayedCount, "found": found, "selected": selected},
			})
			return nil
		},
		scheduler.JobSubscribeTMDB: func(ctx context.Context, report scheduler.ProgressReporter) error {
			if subRepo == nil || mediaChain == nil {
				return nil
			}
			// 1. 先同步 Emby/Jellyfin 媒体服务器最新全库条目与季集至 mediaserveritem，确保库快照持续鲜活
			msSynced := syncAllMediaServersToDB(ctx, msMgr, database, nil)
			if msSynced > 0 && onMediaServerSynced != nil {
				onMediaServerSynced()
			}
			// 2. 将全部活跃订阅与媒体库对齐（刚同步完本地快照时直接查表，避免逐订阅重敲 Emby 实时 HTTP）
			libUpdated, libArchived := 0, 0
			if subChain != nil {
				syncCtx := ctx
				if msSynced > 0 {
					syncCtx = withLocalLibrarySnapshotOnly(ctx)
				}
				libUpdated, libArchived = subChain.SyncActiveSubscribesWithLibrary(syncCtx)
			}
			subs, err := subRepo.ListActiveSubscribesLite(ctx)
			if err != nil {
				return err
			}
			synced := 0
			for i, sub := range subs {
				// 电影订阅无分集播出日历，跳过避免向 TMDB 发起无效剧集日历 HTTP 请求
				if sub.TMDBID > 0 && sub.Type != domain.MediaTypeMovie {
					epGroup := ""
					if sub.EpisodeGroup != nil {
						epGroup = *sub.EpisodeGroup
					}
					if _, derr := mediaChain.GetEpisodeAirDates(ctx, sub.TMDBID, sub.BangumiID, sub.Season, epGroup); derr == nil {
						synced++
					}
				}
				if report != nil && len(subs) > 0 {
					report(float64(i+1)*100/float64(len(subs)), "同步订阅 TMDB 播出日历与媒体库缺集", nil)
				}
			}
			scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
				Changed: synced > 0 || msSynced > 0 || libUpdated > 0 || libArchived > 0,
				Summary: fmt.Sprintf("同步媒体库 %d 条、对齐订阅缺集 %d 个（自动完结 %d 个）、更新播出日历 %d 个", msSynced, libUpdated, libArchived, synced),
				Metrics: map[string]any{"count": synced, "mediaserver_synced": msSynced, "library_updated": libUpdated, "library_archived": libArchived},
			})
			return nil
		},
		scheduler.JobWordsSync: func(ctx context.Context, report scheduler.ProgressReporter) error {
			updatedSources, totalWords := 0, 0
			if database != nil {
				updatedSources, totalWords = syncRemoteWordsSources(ctx, database, report)
			}
			if lexEngine != nil && database != nil && updatedSources > 0 {
				lexEngine.UpdateOptions(api.LoadNeoLexOptions(ctx, database))
			}
			if bus != nil && updatedSources > 0 {
				bus.Publish(ctx, domain.EventType("words.sync"), map[string]any{
					"key":    "WordsSyncSources",
					"source": "scheduler.words_sync",
				})
			}
			summary := "无启用远程词表需更新"
			if updatedSources > 0 {
				summary = fmt.Sprintf("已同步 %d 个远程词表（共 %d 条）", updatedSources, totalWords)
			}
			scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
				Changed: updatedSources > 0,
				Summary: summary,
				Metrics: map[string]any{"succeeded": updatedSources, "count": totalWords},
			})
			return nil
		},
		scheduler.JobTransfer: func(ctx context.Context, report scheduler.ProgressReporter) error {
			return runTransferJob(ctx, tfDeps, report)
		},
		scheduler.JobDirectoryMonitor: func(ctx context.Context, report scheduler.ProgressReporter) error {
			return runDirectoryMonitorJob(ctx, tfDeps, report)
		},
		scheduler.JobCloud115OfflineSync: func(ctx context.Context, report scheduler.ProgressReporter) error {
			return runCloud115OfflineSyncJob(ctx, offlineSyncJobDeps{
				Transfer: tfDeps,
				Cloud115: cloudClient,
				StagingPrefixes: func() []string {
					return api.LoadStrmRuntimeConfig(ctx, database, defaultStrmRoot, defaultRedirectBaseURL).StagingPrefixes
				},
				Logger: cloudLog,
			}, report)
		},
		scheduler.JobStrmAuditAndLifeSync: func(ctx context.Context, _ scheduler.ProgressReporter) error {
			manual := scheduler.IsManualTrigger(ctx)
			has115Creds, hasU115Storage := check115AuditAvailability(ctx, database, cloudClient)
			has139Creds, hasU139Storage := check139AuditAvailability(ctx, database, cloud139Client)
			if !has115Creds && !has139Creds {
				summary := "未配置云盘存储，已安静跳过本次 STRM 与目录树巡检"
				if hasU115Storage || hasU139Storage {
					summary = "云盘存储未登录或缺少有效凭证，已安静跳过本次云盘巡检"
				}
				scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
					Changed: false,
					Summary: summary,
				})
				return nil
			}
			has115OpenAPI := cloudClient != nil && cloudClient.HasOpenAPIChannel()
			has115Cookie := cloudClient != nil && cloudClient.HasCookieChannel()
			cookieExpired := cloudClient != nil && cloudClient.IsCookieAuthExpired()
			cookieInBackoff := cloudClient != nil && cloudClient.IsCookieAuthInBackoff()

			// 仅配置了 115 Cookie（无 OpenAPI 且无 139），且 Cookie 已确定性过期处于退避窗口内：
			// 自动调度安静跳过（0 实网请求、0 WARN、记 DEBUG），彻底止血；用户手动触发时放行做显式探活。
			if !manual && !has139Creds && !has115OpenAPI && has115Cookie && cookieInBackoff {
				if cloudLog != nil {
					cloudLog.DebugContext(ctx, "115 Cookie 会话已过期且处于退避窗口，安静跳过本次 STRM 与目录树巡检",
						"reason", "cookie_auth_expired_backoff")
				}
				scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
					Changed: false,
					Summary: "115 Cookie 已过期且处于退避窗口，已安静跳过本次云盘巡检",
				})
				return nil
			}

			localRoot := resolveLocalLibraryRoot(ctx, database, defaultMediaRoot)
			rtCfg := applyStrmRuntimeConfig(ctx, database, defaultStrmRoot, defaultRedirectBaseURL, localRoot, strmWriter, auditor, treeSync, transferChain)

			// 若既未配置任何启用云盘目录/STRM 同步目标（且无启用云盘存储）又无有效活跃通道，按需安静跳过，绝不空转刷 WARN。
			hasEnabledMapping := false
			for _, m := range rtCfg.EffectiveMappings {
				if m.Enabled && strings.TrimSpace(m.CloudDir) != "" {
					hasEnabledMapping = true
					break
				}
			}
			hasActive115Channel := has115OpenAPI || (has115Cookie && !cookieExpired)
			if !manual && !hasEnabledMapping && !hasU115Storage && !hasU139Storage && !has139Creds && !hasActive115Channel {
				if cloudLog != nil {
					cloudLog.DebugContext(ctx, "未配置启用云盘目录/STRM 同步目标且无有效活跃通道，安静跳过本次巡检",
						"reason", "no_active_cloud_target")
				}
				scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
					Changed: false,
					Summary: "未配置云盘同步目标且无活跃通道，已安静跳过本次云盘巡检",
				})
				return nil
			}

			var syncChanges, healedCIDs, totalStrm, deadLinks, cleaned, miProbed, miFailed int
			if has115Creds && treeSync != nil {
				var (
					res  *cloud115.SyncResult
					serr error
				)
				if manual {
					res, serr = treeSync.SyncIncrementalForce(ctx)
				} else {
					res, serr = treeSync.SyncIncremental(ctx)
				}
				if serr == nil && res != nil {
					syncChanges = len(res.Changes)
					healedCIDs = len(res.HealedCID)
				} else if manual && serr != nil && !has139Creds {
					return serr
				}
			}
			// 若本轮触发了 115 Cookie 过期且无 OpenAPI/139 通道，后续不再无意义执行云端 MediaInfo 或 TempStream 清理
			hasActive115Channel = has115OpenAPI || (has115Cookie && (cloudClient == nil || !cloudClient.IsCookieAuthExpired()))
			if hasActive115Channel || has139Creds {
				// P2 低优云端 MediaInfo 后台补全（多云适配：115 受 CloudGuard 保护，u139 独立运行，每轮最多探测 20 条 pending）
				miProbed, miFailed = runPendingMediaInfoBackfill(ctx, database, strmProber, cloudClient, cloud139Client, 20, cloudLog)
			}
			// 兜底清理 /TempStream 下因重启遗留的超龄多端播放临时副本目录（仅 115 且存在活跃通道）
			if has115Creds && hasActive115Channel && cloudClient != nil {
				_, _ = cloudClient.CleanupExpiredTempStreams(ctx, 2*time.Hour)
			}
			if auditor != nil {
				if rep, aerr := auditor.Run(ctx, true); aerr == nil && rep != nil {
					totalStrm = rep.TotalStrm
					deadLinks = rep.TotalDead
					cleaned = rep.TotalClean
				}
			}
			changed := syncChanges > 0 || healedCIDs > 0 || deadLinks > 0 || cleaned > 0 || miProbed > 0
			summary := fmt.Sprintf("云盘 0 变更，STRM 健康（共 %d 条）", totalStrm)
			if changed {
				summary = fmt.Sprintf("云盘变更 %d 项，补全 MediaInfo %d 条，STRM 死链 %d 条 / 清理 %d 条（共 %d 条）",
					syncChanges, miProbed, deadLinks, cleaned, totalStrm)
			}
			scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
				Changed: changed,
				Summary: summary,
				Metrics: map[string]any{
					"count":      syncChanges,
					"healed":     healedCIDs,
					"mi_probed":  miProbed,
					"mi_failed":  miFailed,
					"dead":       deadLinks,
					"cleaned":    cleaned,
					"total_strm": totalStrm,
				},
			})
			return nil
		},
		scheduler.JobDataCleanup: func(ctx context.Context, _ scheduler.ProgressReporter) error {
			if lruCache != nil {
				lruCache.DeleteByPrefix("temp:")
			}
			if cacheReg != nil {
				cacheReg.CleanUpAll()
			}
			var msgDeleted, dlDeleted, trDeleted int64
			if cfgMgr != nil && database != nil && cfgMgr.GetBool(ctx, "DATA_CLEANUP_ENABLE", false) {
				msgDays := readRuntimeIntConfig(ctx, cfgMgr, "DATA_CLEANUP_MESSAGE_DAYS", 90)
				dlDays := readRuntimeIntConfig(ctx, cfgMgr, "DATA_CLEANUP_DOWNLOAD_HISTORY_DAYS", 180)
				trDays := readRuntimeIntConfig(ctx, cfgMgr, "DATA_CLEANUP_TRANSFER_HISTORY_DAYS", 1095)
				now := time.Now()
				if msgDays > 0 {
					cutoff := now.AddDate(0, 0, -msgDays).Format("2006-01-02 15:04:05")
					if res, err := database.Exec(ctx, `DELETE FROM message WHERE reg_time IS NOT NULL AND reg_time <> '' AND reg_time < ?`, cutoff); err == nil {
						if n, _ := res.RowsAffected(); n > 0 {
							msgDeleted = n
						}
					}
				}
				if dlDays > 0 {
					cutoff := now.AddDate(0, 0, -dlDays).Format("2006-01-02 15:04:05")
					if res, err := database.Exec(ctx, `DELETE FROM downloadhistory WHERE date IS NOT NULL AND date <> '' AND date < ?`, cutoff); err == nil {
						if n, _ := res.RowsAffected(); n > 0 {
							dlDeleted = n
						}
					}
				}
				if trDays > 0 {
					cutoff := now.AddDate(0, 0, -trDays).Format("2006-01-02 15:04:05")
					if n, err := database.PurgeTransferHistoryBefore(ctx, cutoff); err == nil && n > 0 {
						trDeleted = n
					}
				}
			}
			totalDeleted := msgDeleted + dlDeleted + trDeleted
			summary := "已完成临时前缀缓存清理"
			if totalDeleted > 0 {
				summary = fmt.Sprintf("已清理过期记录 %d 条（消息 %d / 下载 %d / 整理 %d）", totalDeleted, msgDeleted, dlDeleted, trDeleted)
			}
			scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
				Changed: totalDeleted > 0,
				Summary: summary,
				Metrics: map[string]any{
					"messages":  msgDeleted,
					"downloads": dlDeleted,
					"transfers": trDeleted,
				},
			})
			return nil
		},
	}
	overrides := make(map[string]scheduler.BuiltinOverride)
	if cfg, disabled, mins := resolveBuiltinIntervalSetting(context.Background(), cfgMgr, database, "SUBSCRIBE_RSS_INTERVAL", "subscribe_rss_schedule", "subscribe_rss_interval"); cfg {
		if disabled {
			overrides[scheduler.JobSubscribeRefresh] = scheduler.BuiltinOverride{Disabled: true}
		} else if mins > 0 {
			if trig, err := scheduler.NewIntervalTrigger(time.Duration(mins)*time.Minute, 0); err == nil {
				overrides[scheduler.JobSubscribeRefresh] = scheduler.BuiltinOverride{Trigger: trig}
			}
		}
	}
	if cfg, disabled, hours := resolveBuiltinIntervalSetting(context.Background(), cfgMgr, database, "SUBSCRIBE_SEARCH_INTERVAL", "subscribe_search_schedule", "subscribe_search_interval"); cfg {
		if disabled {
			overrides[scheduler.JobSubscribeSearch] = scheduler.BuiltinOverride{Disabled: true}
		} else if hours > 0 {
			if trig, err := scheduler.NewIntervalTrigger(time.Duration(hours)*time.Hour, 0); err == nil {
				overrides[scheduler.JobSubscribeSearch] = scheduler.BuiltinOverride{Trigger: trig}
			}
		}
	}
	if cfg, disabled, mins := resolveBuiltinIntervalSetting(context.Background(), cfgMgr, database, "COOKIECLOUD_INTERVAL", "", ""); cfg {
		if disabled {
			overrides[scheduler.JobCookieCloud] = scheduler.BuiltinOverride{Disabled: true}
		} else if mins > 0 {
			if mins < 5 {
				mins = 5
			}
			if trig, err := scheduler.NewIntervalTrigger(time.Duration(mins)*time.Minute, 0); err == nil {
				overrides[scheduler.JobCookieCloud] = scheduler.BuiltinOverride{Trigger: trig}
			}
		}
	}
	sitePolicy := loadSiteNotificationPolicy(context.Background(), database, cfgMgr)
	if !sitePolicy.SiteMessageEnabled {
		overrides[scheduler.JobSiteMessageCheck] = scheduler.BuiltinOverride{Disabled: true}
	} else if sitePolicy.SiteMessageInterval != defaultSiteMessageIntervalMinutes {
		if trig, err := scheduler.NewIntervalTrigger(time.Duration(sitePolicy.SiteMessageInterval)*time.Minute, 3*time.Minute); err == nil {
			overrides[scheduler.JobSiteMessageCheck] = scheduler.BuiltinOverride{Trigger: trig}
		}
	}
	if authInterval, configured := resolveUserAuthReverifyInterval(context.Background(), cfgMgr, database); configured {
		initDelay := 6 * time.Hour
		if initDelay > authInterval {
			initDelay = authInterval
		}
		if trig, err := scheduler.NewIntervalTrigger(authInterval, initDelay); err == nil {
			overrides[scheduler.JobUserAuth] = scheduler.BuiltinOverride{Trigger: trig}
		}
	}
	// 合并持久化的调度任务禁用态（含 strm_audit_and_life_event 等内置任务，支持用户按需暂停自动调度）
	for jobID, disabled := range api.LoadDisabledSchedulerJobs(context.Background(), database) {
		if !disabled {
			continue
		}
		ov := overrides[jobID]
		ov.Disabled = true
		overrides[jobID] = ov
	}
	_ = sched.RegisterBuiltins(handlers, overrides)
	if msTrig, err := scheduler.NewIntervalTrigger(30*time.Minute, 0); err == nil {
		_ = sched.Register(scheduler.JobConfig{
			ID:       "mediaserver_sync",
			Name:     "媒体库快照同步",
			Provider: "[系统]",
			LogScope: string(domain.ScopeMediaServer),
			Trigger:  msTrig,
			Fn: func(ctx context.Context, _ scheduler.ProgressReporter) error {
				if msMgr == nil || database == nil || len(msMgr.ListClients()) == 0 {
					scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
						Changed: false,
						Summary: "未配置启用的媒体服务器，已跳过本次快照同步",
					})
					return nil
				}
				synced := syncAllMediaServersToDB(ctx, msMgr, database, nil)
				if synced > 0 && onMediaServerSynced != nil {
					onMediaServerSynced()
				}
				scheduler.SetJobOutcome(ctx, scheduler.JobOutcome{
					Changed: synced > 0,
					Summary: fmt.Sprintf("已同步媒体服务器条目快照 %d 条", synced),
					Metrics: map[string]any{"count": synced},
				})
				return nil
			},
		})
	}
}

// resolveUserAuthReverifyInterval 解析 USER_AUTH_REVERIFY_INTERVAL（正数 time.Duration，如 12h / 24h），
// 并强制应用 >= 1h 安全下限防止误配置高频请求认证站点。
func resolveUserAuthReverifyInterval(ctx context.Context, cfgMgr *config.Manager, database *db.DB) (time.Duration, bool) {
	const (
		envKey      = "USER_AUTH_REVERIFY_INTERVAL"
		minInterval = time.Hour
	)
	var raw string
	if database != nil {
		for _, k := range []string{config.EnvConfigKeyPrefix + envKey, envKey} {
			if val, ok, err := database.GetConfig(ctx, k); err == nil && ok && val != nil {
				if s := strings.TrimSpace(fmt.Sprint(val)); s != "" {
					raw = s
					break
				}
			}
		}
	}
	if raw == "" && cfgMgr != nil {
		raw = strings.TrimSpace(cfgMgr.GetString(ctx, envKey, ""))
	}
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv(envKey))
	}
	if raw == "" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, false
	}
	if d < minInterval {
		d = minInterval
	}
	return d, true
}

// applyLogRotateSizeFromConfig 读取 LOG_MAX_FILE_SIZE（MB）并热应用到 NeoLog 管理器。
func applyLogRotateSizeFromConfig(ctx context.Context, cfgMgr *config.Manager, logMgr *logging.Manager) {
	if cfgMgr == nil || logMgr == nil {
		return
	}
	raw, ok := cfgMgr.GetRuntimeEnv(ctx, "LOG_MAX_FILE_SIZE")
	if !ok || raw == nil {
		return
	}
	var mb int64
	switch v := raw.(type) {
	case int:
		mb = int64(v)
	case int64:
		mb = v
	case float64:
		mb = int64(v)
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			mb = n
		}
	}
	if mb > 0 {
		logMgr.SetRotateMaxBytes(mb * 1024 * 1024)
	}
}

var builtinIntervalHotMu sync.Mutex

// applyBuiltinIntervalOverrideHot 根据运行期间隔配置热更新调度器中对应内置任务的触发器。
// unit 指定间隔值的单位（如 SUBSCRIBE_RSS_INTERVAL / COOKIECLOUD_INTERVAL 为 time.Minute，SUBSCRIBE_SEARCH_INTERVAL 为 time.Hour）。
func applyBuiltinIntervalOverrideHot(
	ctx context.Context,
	cfgMgr *config.Manager,
	database *db.DB,
	sched *scheduler.Scheduler,
	jobID, envKey, strategyScheduleKey, strategyIntervalKey string,
	unit time.Duration,
) {
	if sched == nil {
		return
	}
	builtinIntervalHotMu.Lock()
	defer builtinIntervalHotMu.Unlock()
	if unit <= 0 {
		unit = time.Minute
	}
	cfg, disabled, val := resolveBuiltinIntervalSetting(ctx, cfgMgr, database, envKey, strategyScheduleKey, strategyIntervalKey)
	if !cfg {
		return
	}
	if disabled {
		sched.UpdateJobTrigger(jobID, nil)
		return
	}
	if val > 0 {
		if jobID == scheduler.JobCookieCloud && unit == time.Minute && val < 5 {
			val = 5
		}
		if trig, err := scheduler.NewIntervalTrigger(time.Duration(val)*unit, 0); err == nil {
			sched.UpdateJobTrigger(jobID, trig)
		}
	}
}

func hasEnabledCloudStorageType(ctx context.Context, database *db.DB, targetSlug string) bool {
	if database == nil {
		return false
	}
	raw, ok, err := database.GetConfig(ctx, "Storages")
	if err != nil || !ok || raw == nil {
		return false
	}
	arr, ok := raw.([]any)
	if !ok {
		return false
	}
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if enRaw, has := m["enabled"]; has {
			if b, ok := parseFlexBool(enRaw); ok && !b {
				continue
			}
		}
		if normalizeCloudStorageSlug(firstMapString(m, "type")) == targetSlug {
			return true
		}
	}
	return false
}

func hasEnabledU115Storage(ctx context.Context, database *db.DB) bool {
	return hasEnabledCloudStorageType(ctx, database, "u115")
}

func check115AuditAvailability(ctx context.Context, database *db.DB, cloudClient *cloud115.Client) (hasCreds bool, hasStorage bool) {
	hasStorage = hasEnabledU115Storage(ctx, database)
	if cloudClient == nil {
		return false, hasStorage
	}
	if cloudClient.HasOpenAPIChannel() || cloudClient.HasCookieChannel() {
		return true, hasStorage
	}
	if hasStorage && database != nil {
		api.LoadCloud115CredentialsFromDB(ctx, database, cloudClient)
		if cloudClient.HasOpenAPIChannel() || cloudClient.HasCookieChannel() {
			return true, true
		}
	}
	return false, hasStorage
}

func check139AuditAvailability(ctx context.Context, database *db.DB, cloud139Client *cloud139.Client) (hasCreds bool, hasStorage bool) {
	hasStorage = hasEnabledCloudStorageType(ctx, database, "u139")
	if cloud139Client == nil {
		return false, hasStorage
	}
	if cloud139Client.HasAuth() {
		return true, hasStorage
	}
	if hasStorage && database != nil {
		api.LoadCloud139CredentialsFromDB(ctx, database, cloud139Client)
		if cloud139Client.HasAuth() {
			return true, true
		}
	}
	return false, hasStorage
}

func parsePositiveSiteIDs(raw any) []int64 {
	var ids []int64
	switch arr := raw.(type) {
	case []any:
		for _, it := range arr {
			switch v := it.(type) {
			case float64:
				if v > 0 {
					ids = append(ids, int64(v))
				}
			case int:
				if v > 0 {
					ids = append(ids, int64(v))
				}
			case int64:
				if v > 0 {
					ids = append(ids, v)
				}
			case string:
				if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && n > 0 {
					ids = append(ids, n)
				}
			}
		}
	case []int64:
		for _, id := range arr {
			if id > 0 {
				ids = append(ids, id)
			}
		}
	case string:
		for _, part := range strings.Split(arr, ",") {
			if n, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && n > 0 {
				ids = append(ids, n)
			}
		}
	}
	return ids
}

func loadSubscribeCategoryRulesFromDB(ctx context.Context, database *db.DB) []chain.SubscribeCategoryRule {
	if database == nil {
		return nil
	}
	raw, ok, _ := database.GetConfig(ctx, "SubscribeCategoryRules")
	if !ok || raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var rules []chain.SubscribeCategoryRule
	if err := json.Unmarshal(b, &rules); err != nil {
		return nil
	}
	return rules
}

func loadSubscribeDownloadBackfillFromDB(ctx context.Context, database *db.DB) []string {
	if database == nil {
		return nil
	}
	raw, ok, _ := database.GetConfig(ctx, "SubscribeDownloadBackfill")
	if !ok || raw == nil {
		return nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	seen := make(map[string]struct{}, len(arr))
	for _, item := range arr {
		s, ok := item.(string)
		if !ok {
			continue
		}
		f := strings.TrimSpace(s)
		if !chain.IsValidSubscribeBackfillField(f) {
			continue
		}
		if _, exists := seen[f]; exists {
			continue
		}
		seen[f] = struct{}{}
		out = append(out, f)
	}
	return out
}

func loadRssSiteIDsFromDB(ctx context.Context, database *db.DB, siteChain *chain.SiteChain) ([]int64, bool) {
	if database == nil {
		return nil, false
	}
	raw, ok, _ := database.GetConfig(ctx, "RssSites")
	if !ok || raw == nil {
		return nil, false
	}
	ids := parsePositiveSiteIDs(raw)
	if len(ids) == 0 {
		// 显式保存了空列表 []，应跳过 RSS 抓取而非回退扫描全部站点
		return nil, true
	}
	if siteChain != nil {
		if siteChain.HasAnyActiveSite(ctx, ids) {
			return ids, true
		}
		return nil, true
	}
	return ids, true
}

func loadIndexerSiteIDsFromDB(ctx context.Context, database *db.DB, siteChain *chain.SiteChain) []int64 {
	if database == nil {
		return nil
	}
	raw, ok, _ := database.GetConfig(ctx, "IndexerSites")
	if !ok || raw == nil {
		return nil
	}
	ids := parsePositiveSiteIDs(raw)
	if len(ids) == 0 {
		return nil
	}
	if siteChain != nil {
		if siteChain.HasAnyActiveSite(ctx, ids) {
			return ids
		}
		return nil
	}
	return ids
}

func loadDownloadersFromDB(ctx context.Context, database *db.DB, mgr *downloader.MultiManager, sysLog interface {
	WarnContext(context.Context, string, ...any)
}) {
	if database == nil || mgr == nil {
		return
	}
	activeNames := make(map[string]struct{})
	raw, ok, err := database.GetConfig(ctx, "Downloaders")
	if err == nil && ok && raw != nil {
		if arr, ok := raw.([]any); ok {
			for _, it := range arr {
				m, ok := it.(map[string]any)
				if !ok {
					continue
				}
				if enabled, ok := m["enabled"].(bool); ok && !enabled {
					continue
				}
				name, _ := m["name"].(string)
				name = strings.TrimSpace(name)
				tp, _ := m["type"].(string)
				cfgMap, _ := m["config"].(map[string]any)
				if cfgMap == nil {
					cfgMap = m
				}
				if name == "" || tp == "" {
					continue
				}
				host := firstMapString(cfgMap, "host", "base_url")
				if host == "" {
					continue
				}
				user := firstMapString(cfgMap, "username", "user")
				pwd := firstMapString(cfgMap, "password")
				apiKey := firstMapString(cfgMap, "apikey", "api_key", "token")
				if apiKey == "" {
					apiKey = firstMapString(m, "apikey", "api_key")
				}
				isDef, _ := m["default"].(bool)
				btDef, _ := m["bt_default"].(bool)
				if !btDef {
					btDef, _ = cfgMap["bt_default"].(bool)
				}
				btSavePath := firstMapString(m, "bt_save_path")
				if btSavePath == "" {
					btSavePath = firstMapString(cfgMap, "bt_save_path")
				}
				renamePartial, _ := cfgMap["incomplete_files_ext"].(bool)
				sequential, _ := cfgMap["sequential"].(bool)
				savePath := firstMapString(cfgMap, "save_path")
				category := firstMapString(cfgMap, "category")
				mappings := parseDownloaderPathMappings(m["path_mapping"])
				if len(mappings) == 0 {
					mappings = parseDownloaderPathMappings(cfgMap["path_mapping"])
				}
				if len(mappings) == 0 {
					mappings = parseDownloaderPathMappings(cfgMap["path_mappings"])
				}
				excludeTags := parseStringListAny(cfgMap["transfer_exclude_tags"])
				if len(excludeTags) == 0 {
					excludeTags = parseStringListAny(m["transfer_exclude_tags"])
				}
				downloadRoot := resolveDownloaderDownloadRoot(ctx, database, cfgMap, m, savePath, btSavePath, mappings)
				if _, err := mgr.Register(downloader.InstanceConfig{
					Name:                name,
					Type:                tp,
					Host:                host,
					Username:            user,
					Password:            pwd,
					APIKey:              apiKey,
					Default:             isDef,
					BTDefault:           btDef,
					BTSavePath:          btSavePath,
					Enabled:             true,
					SavePath:            savePath,
					DownloadRoot:        downloadRoot,
					Category:            category,
					PathMappings:        mappings,
					TransferExcludeTags: excludeTags,
					RenamePartialFiles:  renamePartial,
					Sequential:          sequential,
				}); err != nil {
					if sysLog != nil {
						sysLog.WarnContext(ctx, "注册下载器实例跳过", "name", name, "type", tp, "error", err.Error())
					}
					continue
				}
				activeNames[name] = struct{}{}
			}
		}
	}
	// 热重载安全清理：卸载已删除或已禁用的旧下载器实例
	for _, oldName := range mgr.ListNames() {
		if _, keep := activeNames[oldName]; !keep {
			mgr.Unregister(oldName)
		}
	}
}

// collectProtectedLibraryRootsForDownloader 收集所有已配置的本地媒体库根与 STRM 根路径，
// 用于阻止 DownloadRoot 被误设为媒体库根或其祖先目录。
func collectProtectedLibraryRootsForDownloader(ctx context.Context, database *db.DB) []string {
	if database == nil {
		return nil
	}
	seen := make(map[string]struct{}, 8)
	var roots []string
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || domain.HasDotDotSegment(trimmed) {
			return
		}
		if idx := strings.Index(trimmed, ":"); idx > 0 {
			prefix := strings.ToLower(strings.TrimSpace(trimmed[:idx]))
			if prefix == "local" {
				trimmed = strings.TrimSpace(trimmed[idx+1:])
			} else if prefix == "u115" || prefix == "115" || prefix == "u139" || prefix == "139" || prefix == "139yun" || prefix == "cloud139" {
				return
			}
		}
		clean := filepath.Clean(trimmed)
		if !filepath.IsAbs(clean) || clean == "/" || clean == "." {
			return
		}
		key := strings.ToLower(filepath.ToSlash(clean))
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		roots = append(roots, clean)
	}
	if raw, ok, err := database.GetConfig(ctx, "Directories"); err == nil && ok && raw != nil {
		if arr, ok := raw.([]any); ok {
			for _, it := range arr {
				m, ok := it.(map[string]any)
				if !ok {
					continue
				}
				dstStorage := strings.ToLower(strings.TrimSpace(firstMapString(m, "library_storage", "target_storage")))
				if dstStorage != "" && dstStorage != "local" {
					continue
				}
				add(firstMapString(m, "library_path", "dir_dest_path"))
			}
		}
	}
	rtCfg := api.LoadStrmRuntimeConfig(ctx, database, "", "")
	add(rtCfg.StrmOutputDir)
	for _, mp := range rtCfg.EffectiveMappings {
		if mp.Enabled {
			add(mp.StrmDir)
		}
	}
	return roots
}

// collectConfiguredLocalDownloadPaths 读取 Directories 配置中的本地下载目录路径：
// 优先仅采集 monitor_type="downloader" 的本地下载目录规则，避免目录监控（monitor_type="monitor"）等非下载器目录
// 与下载器目录混合求 LCA 时退化到包含媒体库的公共祖先目录；
// 仅当不存在任何 monitor_type="downloader" 的本地目录规则时，再退回读取其余非 disabled/非 monitor 的本地候选，
// 若仍为空再回退至其余本地候选（由调用方结合 isSafeDownloaderRoot 严格过滤媒体库祖先）。
func collectConfiguredLocalDownloadPaths(ctx context.Context, database *db.DB) []string {
	if database == nil {
		return nil
	}
	normalizeLocalPath := func(raw string) string {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || domain.HasDotDotSegment(trimmed) {
			return ""
		}
		if idx := strings.Index(trimmed, ":"); idx > 0 {
			prefix := strings.ToLower(strings.TrimSpace(trimmed[:idx]))
			if prefix == "local" {
				trimmed = strings.TrimSpace(trimmed[idx+1:])
			} else if prefix == "u115" || prefix == "115" || prefix == "u139" || prefix == "139" || prefix == "139yun" || prefix == "cloud139" {
				return ""
			}
		}
		clean := filepath.Clean(trimmed)
		if !filepath.IsAbs(clean) || clean == "/" || clean == "." {
			return ""
		}
		return clean
	}
	appendUnique := func(dst []string, seen map[string]struct{}, clean string) []string {
		if clean == "" {
			return dst
		}
		key := strings.ToLower(filepath.ToSlash(clean))
		if _, dup := seen[key]; dup {
			return dst
		}
		seen[key] = struct{}{}
		return append(dst, clean)
	}

	var (
		downloaderOnly []string
		otherNonMon    []string
		monitorOnly    []string
	)
	seenDL := make(map[string]struct{}, 8)
	seenOther := make(map[string]struct{}, 8)
	seenMon := make(map[string]struct{}, 8)

	if raw, ok, err := database.GetConfig(ctx, "Directories"); err == nil && ok && raw != nil {
		if arr, ok := raw.([]any); ok {
			for _, it := range arr {
				m, ok := it.(map[string]any)
				if !ok {
					continue
				}
				srcStorage := strings.ToLower(strings.TrimSpace(firstMapString(m, "storage", "src_storage")))
				if srcStorage != "" && srcStorage != "local" {
					continue
				}
				clean := normalizeLocalPath(firstMapString(m, "download_path", "dir_src_path"))
				if clean == "" {
					continue
				}
				monType := strings.ToLower(strings.TrimSpace(firstMapString(m, "monitor_type")))
				switch monType {
				case "downloader":
					downloaderOnly = appendUnique(downloaderOnly, seenDL, clean)
				case "disabled":
					continue
				case "monitor":
					monitorOnly = appendUnique(monitorOnly, seenMon, clean)
				default:
					// 兼容未显式填写 monitor_type 或设为 all/manual 的存量目录配置
					otherNonMon = appendUnique(otherNonMon, seenOther, clean)
				}
			}
		}
	}
	if len(downloaderOnly) > 0 {
		return downloaderOnly
	}
	if len(otherNonMon) > 0 {
		return otherNonMon
	}
	return monitorOnly
}

// isSafeDownloaderRoot 校验候选 DownloadRoot 严守安全边界：
// 拒绝空路径、相对路径、".."、根目录 "/"、系统敏感目录，以及与任一媒体库/STRM 根重合或互为包含的路径。
func isSafeDownloaderRoot(raw string, protectedLibRoots []string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || domain.HasDotDotSegment(trimmed) {
		return "", false
	}
	clean := filepath.Clean(trimmed)
	if !filepath.IsAbs(clean) || clean == "/" || clean == "." || clean == filepath.Dir(clean) {
		return "", false
	}
	if domain.IsBlockedSensitivePath(clean, domain.PathGuardOptions{}) ||
		domain.IsProtectedOrAncestorPath(clean, domain.PathGuardOptions{}) {
		return "", false
	}
	for _, libRoot := range protectedLibRoots {
		if domain.PathSameOrUnder(clean, libRoot) || domain.PathSameOrUnder(libRoot, clean) {
			return "", false
		}
	}
	return clean, true
}

// commonSafeParentDir 计算一组绝对路径的最近公共祖先目录。
func commonSafeParentDir(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	splitClean := func(p string) []string {
		s := strings.Trim(filepath.ToSlash(filepath.Clean(p)), "/")
		if s == "" {
			return nil
		}
		return strings.Split(s, "/")
	}
	common := splitClean(paths[0])
	for _, p := range paths[1:] {
		parts := splitClean(p)
		n := len(common)
		if len(parts) < n {
			n = len(parts)
		}
		i := 0
		for i < n && common[i] == parts[i] {
			i++
		}
		common = common[:i]
		if len(common) == 0 {
			return ""
		}
	}
	if len(common) == 0 {
		return ""
	}
	return "/" + strings.Join(common, "/")
}

// resolveDownloaderDownloadRoot 为下载器实例推导安全的本地 DownloadRoot，激活三大驱动内建的 CleanupEmptyDirTree：
// 1. 优先采纳显式配置的 download_root（兼容 path_mapping 本地化）；
// 2. 其次结合映射后的 save_path、path_mapping 本地侧与 Directories 本地 download_path 推导安全公共下载根；
// 3. 严格拦截 "/"、系统敏感路径及媒体库/STRM 根或其祖先目录。
func resolveDownloaderDownloadRoot(
	ctx context.Context,
	database *db.DB,
	cfgMap map[string]any,
	rawItem map[string]any,
	savePath string,
	btSavePath string,
	mappings []downloader.PathMapping,
) string {
	protectedLibRoots := collectProtectedLibraryRootsForDownloader(ctx, database)

	// 1. 显式 download_root 优先
	explicit := firstMapString(cfgMap, "download_root")
	if explicit == "" {
		explicit = firstMapString(rawItem, "download_root")
	}
	if explicit != "" {
		if clean, ok := isSafeDownloaderRoot(explicit, protectedLibRoots); ok {
			return clean
		}
		mapped := downloader.ApplyPathMappingsToLocal(explicit, mappings)
		if clean, ok := isSafeDownloaderRoot(mapped, protectedLibRoots); ok {
			return clean
		}
		return ""
	}

	// 2. 收集本下载器配置侧（save_path / bt_save_path / path_mapping 本地侧）与 Directories 本地 download_path 的安全候选
	var mappedSave string
	if strings.TrimSpace(savePath) != "" {
		cand := downloader.ApplyPathMappingsToLocal(savePath, mappings)
		if clean, ok := isSafeDownloaderRoot(cand, protectedLibRoots); ok {
			mappedSave = clean
		}
	}
	var mappedBTSave string
	if strings.TrimSpace(btSavePath) != "" {
		cand := downloader.ApplyPathMappingsToLocal(btSavePath, mappings)
		if clean, ok := isSafeDownloaderRoot(cand, protectedLibRoots); ok {
			mappedBTSave = clean
		}
	}
	var mappingLocalRoots []string
	for _, m := range mappings {
		if clean, ok := isSafeDownloaderRoot(m.LocalPrefix, protectedLibRoots); ok {
			mappingLocalRoots = append(mappingLocalRoots, clean)
		}
	}
	var safeDirDownloads []string
	for _, dp := range collectConfiguredLocalDownloadPaths(ctx, database) {
		if clean, ok := isSafeDownloaderRoot(dp, protectedLibRoots); ok {
			safeDirDownloads = append(safeDirDownloads, clean)
		}
	}

	// 优先组合当前下载器自身路径 + Directories 本地下载路径求更完整的安全公共下载根（覆盖多分类下载子目录）
	combined := make([]string, 0, len(safeDirDownloads)+len(mappingLocalRoots)+2)
	if mappedSave != "" {
		combined = append(combined, mappedSave)
	}
	if mappedBTSave != "" {
		combined = append(combined, mappedBTSave)
	}
	combined = append(combined, mappingLocalRoots...)
	combined = append(combined, safeDirDownloads...)
	if len(combined) > 0 {
		if lca := commonSafeParentDir(combined); lca != "" {
			if clean, ok := isSafeDownloaderRoot(lca, protectedLibRoots); ok {
				return clean
			}
		}
	}

	// 若合并后跨盘或混入不兼容根导致全集 LCA 不安全，按优先级逐组求安全根（优先锚定当前下载器自身路径）
	if mappedSave != "" {
		matchedSub := []string{mappedSave}
		for _, dp := range safeDirDownloads {
			if lca := commonSafeParentDir([]string{mappedSave, dp}); lca != "" {
				if _, ok := isSafeDownloaderRoot(lca, protectedLibRoots); ok {
					matchedSub = append(matchedSub, dp)
				}
			}
		}
		if lca := commonSafeParentDir(matchedSub); lca != "" {
			if clean, ok := isSafeDownloaderRoot(lca, protectedLibRoots); ok {
				return clean
			}
		}
		return mappedSave
	}
	if len(mappingLocalRoots) > 0 {
		if lca := commonSafeParentDir(mappingLocalRoots); lca != "" {
			if clean, ok := isSafeDownloaderRoot(lca, protectedLibRoots); ok {
				return clean
			}
		}
		if len(mappingLocalRoots) == 1 {
			return mappingLocalRoots[0]
		}
	}
	if len(safeDirDownloads) > 0 {
		if lca := commonSafeParentDir(safeDirDownloads); lca != "" {
			if clean, ok := isSafeDownloaderRoot(lca, protectedLibRoots); ok {
				return clean
			}
		}
		if len(safeDirDownloads) == 1 {
			return safeDirDownloads[0]
		}
		// 若存在多个下载器目录但全集 LCA 越界，尝试以 mappedBTSave 匹配或找最大安全公共子集，绝不返回媒体库祖先路径
		if mappedBTSave != "" {
			return mappedBTSave
		}
		bestRoot := ""
		bestCover := 0
		for i := range safeDirDownloads {
			group := []string{safeDirDownloads[i]}
			for j := range safeDirDownloads {
				if i == j {
					continue
				}
				if lca := commonSafeParentDir([]string{safeDirDownloads[i], safeDirDownloads[j]}); lca != "" {
					if _, ok := isSafeDownloaderRoot(lca, protectedLibRoots); ok {
						group = append(group, safeDirDownloads[j])
					}
				}
			}
			if lca := commonSafeParentDir(group); lca != "" {
				if clean, ok := isSafeDownloaderRoot(lca, protectedLibRoots); ok && len(group) > bestCover {
					bestCover = len(group)
					bestRoot = clean
				}
			}
		}
		if bestRoot != "" {
			return bestRoot
		}
	}
	if mappedBTSave != "" {
		return mappedBTSave
	}
	return ""
}

// loadDownloaderTagPoliciesFromDB 加载并同步 TORRENT_TAG（默认 MOVIEPILOT）与全局 TransferExcludeTags 至 MultiManager：
// - 若系统设置或环境变量从未显式配置 TORRENT_TAG，默认启用 MOVIEPILOT 标签隔离（兼容大小写），防止混用下载器时误整理其他系统任务；
// - 若用户显式将 TORRENT_TAG 置为空字符串 ""，则关闭标签隔离允许整理全部任务。
func loadDownloaderTagPoliciesFromDB(
	ctx context.Context,
	database *db.DB,
	_ *config.Manager,
	mgr *downloader.MultiManager,
	_ interface {
		WarnContext(context.Context, string, ...any)
	},
) {
	if mgr == nil {
		return
	}
	var (
		tagConfigured bool
		rawTorrentTag string
	)
	if database != nil {
		for _, k := range []string{"Env:TORRENT_TAG", "TORRENT_TAG"} {
			if val, ok, err := database.GetConfig(ctx, k); err == nil && ok {
				tagConfigured = true
				switch x := val.(type) {
				case string:
					rawTorrentTag = strings.TrimSpace(x)
				case []any:
					rawTorrentTag = strings.Join(parseStringListAny(x), ",")
				default:
					if val != nil {
						rawTorrentTag = strings.TrimSpace(fmt.Sprint(val))
					}
				}
				break
			}
		}
	}
	if !tagConfigured {
		if envVal, envOK := os.LookupEnv("TORRENT_TAG"); envOK {
			tagConfigured = true
			rawTorrentTag = strings.TrimSpace(envVal)
		}
	}
	if !tagConfigured {
		mgr.SetRequiredTags([]string{downloader.DefaultTorrentTag})
	} else {
		mgr.SetRequiredTags(downloader.NormalizeTags([]string{rawTorrentTag}))
	}

	var globalExclude []string
	if database != nil {
		for _, k := range []string{"TransferExcludeTags", "Env:TRANSFER_EXCLUDE_TAGS", "TRANSFER_EXCLUDE_TAGS"} {
			if val, ok, err := database.GetConfig(ctx, k); err == nil && ok && val != nil {
				globalExclude = append(globalExclude, parseStringListAny(val)...)
			}
		}
	}
	if envEx := strings.TrimSpace(os.Getenv("TRANSFER_EXCLUDE_TAGS")); envEx != "" {
		globalExclude = append(globalExclude, downloader.NormalizeTags([]string{envEx})...)
	}
	mgr.SetGlobalExcludeTags(globalExclude)
}

func loadMediaServersFromDB(ctx context.Context, database *db.DB, mgr *mediaserver.Manager, sysLog interface {
	WarnContext(context.Context, string, ...any)
}) {
	if database == nil || mgr == nil {
		return
	}
	// 读取 SyncDeleteConfig + StrmPolicyConfig 构造默认 STRM 本地 -> 媒体服路径映射兜底
	var fallbackMappings []mediaserver.PathMapping
	if rawSD, ok, _ := database.GetConfig(ctx, api.SyncDeleteConfigKey); ok {
		if sdMap, isMap := rawSD.(map[string]any); isMap {
			embyPrefix := strings.TrimRight(strings.TrimSpace(firstMapString(sdMap, "emby_path_prefix")), "/")
			if embyPrefix != "" {
				localStrm := ""
				if rawSP, spOK, _ := database.GetConfig(ctx, "StrmPolicyConfig"); spOK {
					if spMap, isSP := rawSP.(map[string]any); isSP {
						localStrm = strings.TrimRight(strings.TrimSpace(firstMapString(spMap, "strm_output_dir", "local_strm_root")), "/")
					}
				}
				if localStrm != "" && localStrm != embyPrefix {
					fallbackMappings = append(fallbackMappings, mediaserver.PathMapping{
						LocalPrefix:  localStrm,
						RemotePrefix: embyPrefix,
					})
				}
			}
		}
	}

	activeNames := make(map[string]struct{})
	raw, ok, err := database.GetConfig(ctx, "MediaServers")
	if err == nil && ok && raw != nil {
		if arr, ok := raw.([]any); ok {
			for _, it := range arr {
				m, ok := it.(map[string]any)
				if !ok {
					continue
				}
				if enabled, ok := m["enabled"].(bool); ok && !enabled {
					continue
				}
				name, _ := m["name"].(string)
				name = strings.TrimSpace(name)
				tp, _ := m["type"].(string)
				cfgMap, _ := m["config"].(map[string]any)
				if cfgMap == nil {
					cfgMap = m
				}
				if name == "" || tp == "" {
					continue
				}
				host := firstMapString(cfgMap, "host", "base_url")
				apiKey := firstMapString(cfgMap, "apikey", "api_key", "token")
				if host == "" {
					continue
				}
				playHost := firstMapString(cfgMap, "play_host", "playhost")
				if playHost == "" {
					playHost = firstMapString(m, "play_host", "playhost")
				}
				username := firstMapString(cfgMap, "username", "user")
				if username == "" {
					username = firstMapString(m, "username", "user")
				}
				password := firstMapString(cfgMap, "password")
				if password == "" {
					password = firstMapString(m, "password")
				}
				mode := firstMapString(cfgMap, "mode")
				if mode == "" {
					mode = firstMapString(m, "mode")
				}
				scanMode := firstMapString(cfgMap, "scan_mode", "scan_type")
				if scanMode == "" {
					scanMode = firstMapString(m, "scan_mode", "scan_type")
				}
				var verifySSL *bool
				if rawVerify, ok := cfgMap["verify_ssl"]; ok && rawVerify != nil {
					if b, okB := parseFlexBool(rawVerify); okB {
						verifySSL = &b
					}
				} else if rawVerify, ok := m["verify_ssl"]; ok && rawVerify != nil {
					if b, okB := parseFlexBool(rawVerify); okB {
						verifySSL = &b
					}
				}
				syncLibs := extractStringSlice(cfgMap["sync_libraries"])
				if len(syncLibs) == 0 {
					syncLibs = extractStringSlice(m["sync_libraries"])
				}
				pathMappings := parseMediaServerPathMappings(cfgMap["path_mappings"])
				if len(pathMappings) == 0 {
					pathMappings = parseMediaServerPathMappings(cfgMap["path_mapping"])
				}
				if len(pathMappings) == 0 {
					pathMappings = parseMediaServerPathMappings(m["path_mappings"])
				}
				if len(pathMappings) == 0 {
					pathMappings = parseMediaServerPathMappings(m["path_mapping"])
				}
				if len(pathMappings) == 0 && len(fallbackMappings) > 0 {
					pathMappings = append(pathMappings, fallbackMappings...)
				}
				if _, err := mgr.Register(mediaserver.ServerConfig{
					Name:          name,
					Type:          strings.ToLower(tp),
					Host:          host,
					PlayHost:      playHost,
					APIKey:        apiKey,
					Username:      username,
					Password:      password,
					Mode:          mode,
					ScanMode:      scanMode,
					VerifySSL:     verifySSL,
					SyncLibraries: syncLibs,
					PathMappings:  pathMappings,
					Enabled:       true,
				}); err != nil {
					if sysLog != nil {
						sysLog.WarnContext(ctx, "注册媒体服务器实例跳过", "name", name, "type", tp, "error", err.Error())
					}
					continue
				}
				activeNames[name] = struct{}{}
			}
		}
	}
	// 热重载安全清理：卸载已删除或已禁用的旧媒体服务器实例
	for _, oldName := range mgr.ListNames() {
		if _, keep := activeNames[oldName]; !keep {
			mgr.Unregister(oldName)
		}
	}
}

// resolveTelegramAPIURL 精确解析 Telegram 自定义 API 地址：
// 当 TELEGRAM_API_URL 或 API_URL 显式存在于配置中（即使为空字符串 ""）时立即采用该值，
// 绝不回退读取遗留隐藏的 api_url / api_base_url 脏键；仅当两者均不存在时才兼容回退。
func resolveTelegramAPIURL(cfgMap map[string]any) string {
	if cfgMap == nil {
		return ""
	}
	for _, explicitKey := range []string{"TELEGRAM_API_URL", "API_URL"} {
		if raw, exists := cfgMap[explicitKey]; exists {
			if s, ok := raw.(string); ok {
				return strings.TrimSpace(s)
			}
			if raw == nil {
				return ""
			}
			return strings.TrimSpace(fmt.Sprint(raw))
		}
	}
	return firstMapString(cfgMap, "api_url", "api_base_url")
}

// resolveProxyHostFromDB 从 systemconfig 读取全局 PROXY_HOST（兼容 Env:PROXY_HOST 与 PROXY_HOST）。
func resolveProxyHostFromDB(ctx context.Context, database *db.DB) string {
	if database == nil {
		return ""
	}
	for _, k := range []string{"Env:PROXY_HOST", "PROXY_HOST"} {
		if raw, ok, err := database.GetConfig(ctx, k); err == nil && ok && raw != nil {
			if s, isStr := raw.(string); isStr {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

// resolveEffectiveProxyURL 统一解析生效代理地址（配置管理器优先，兼容无 scheme 的 host:port，并支持显式置空回退环境代理）。
func resolveEffectiveProxyURL(ctx context.Context, cfgMgr *config.Manager, database *db.DB) string {
	raw := ""
	if cfgMgr != nil {
		raw = strings.TrimSpace(cfgMgr.GetString(ctx, "PROXY_HOST", ""))
	}
	if raw == "" && cfgMgr == nil {
		raw = resolveProxyHostFromDB(ctx, database)
	}
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	return raw
}

// resolveEffectiveGitHubProxy 统一解析系统设置中的 GitHub 加速前缀（GITHUB_PROXY），
// 优先读取配置管理器（DB Env:GITHUB_PROXY / GITHUB_PROXY / 进程环境变量，尊重 DB 显式清空）。
func resolveEffectiveGitHubProxy(ctx context.Context, cfgMgr *config.Manager, database *db.DB) string {
	if cfgMgr != nil {
		return strings.TrimSpace(cfgMgr.GetString(ctx, "GITHUB_PROXY", ""))
	}
	if database != nil {
		for _, k := range []string{"Env:GITHUB_PROXY", "GITHUB_PROXY"} {
			if raw, ok, err := database.GetConfig(ctx, k); err == nil && ok {
				if s, isStr := raw.(string); isStr {
					return strings.TrimSpace(s)
				}
				return ""
			}
		}
	}
	return strings.TrimSpace(os.Getenv("GITHUB_PROXY"))
}

func isLoopbackHostname(host string) bool {
	h := strings.ToLower(strings.TrimSpace(strings.Trim(host, "[]")))
	return h == "localhost" || h == "127.0.0.1" || h == "::1" || h == "0.0.0.0"
}

// buildMetadataHTTPClient 构造遵循系统 PROXY_HOST（回环直连防测试误伤）与环境变量 NO_PROXY 兜底的元数据 HTTP 客户端。
func buildMetadataHTTPClient(ctx context.Context, cfgMgr *config.Manager, database *db.DB, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	proxyStr := resolveEffectiveProxyURL(ctx, cfgMgr, database)
	if proxyStr != "" {
		pu, err := domain.ParseStrictProxyURL(proxyStr)
		if err != nil || pu == nil {
			if err == nil {
				err = domain.ErrInvalidProxyURL
			}
			tr.Proxy = func(req *http.Request) (*url.URL, error) {
				if req != nil && req.URL != nil && isLoopbackHostname(req.URL.Hostname()) {
					return nil, nil
				}
				return nil, err
			}
			return &http.Client{Timeout: timeout, Transport: tr}
		}
		tr.Proxy = func(req *http.Request) (*url.URL, error) {
			if req != nil && req.URL != nil && isLoopbackHostname(req.URL.Hostname()) {
				return nil, nil
			}
			return pu, nil
		}
		return &http.Client{Timeout: timeout, Transport: tr}
	}
	tr.Proxy = http.ProxyFromEnvironment
	return &http.Client{Timeout: timeout, Transport: tr}
}

// downloadProxyClientPool 按 PROXY_HOST 热更新缓存直连/代理 http.Transport，
// 供订阅自动下载与工作流 AddDownloadAction 预拉取站点种子（含 MTorrent genDlToken 换票）复用。
type downloadProxyClientPool struct {
	cfgMgr          *config.Manager
	db              *db.DB
	mu              sync.Mutex
	directTransport *http.Transport
	proxyTransport  *http.Transport
	proxyTransURL   string
}

func newDownloadProxyClientPool(cfgMgr *config.Manager, database *db.DB) *downloadProxyClientPool {
	return &downloadProxyClientPool{
		cfgMgr: cfgMgr,
		db:     database,
	}
}

func (p *downloadProxyClientPool) transport(ctx context.Context, useProxy bool) *http.Transport {
	p.mu.Lock()
	if !useProxy {
		if p.directTransport == nil {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.MaxIdleConnsPerHost = 16
			tr.Proxy = nil
			p.directTransport = tr
		}
		tr := p.directTransport
		p.mu.Unlock()
		return tr
	}
	p.mu.Unlock()

	proxyStr := strings.TrimSpace(resolveEffectiveProxyURL(ctx, p.cfgMgr, p.db))

	p.mu.Lock()
	defer p.mu.Unlock()

	if proxyStr == "" {
		if ctx.Err() == nil && p.proxyTransport != nil {
			p.proxyTransport.CloseIdleConnections()
			p.proxyTransport = nil
			p.proxyTransURL = ""
		}
		if p.directTransport == nil {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.MaxIdleConnsPerHost = 16
			tr.Proxy = nil
			p.directTransport = tr
		}
		return p.directTransport
	}
	if p.proxyTransport != nil && p.proxyTransURL == proxyStr {
		return p.proxyTransport
	}
	pu, err := domain.ParseStrictProxyURL(proxyStr)
	if err != nil || pu == nil {
		if p.proxyTransport != nil {
			p.proxyTransport.CloseIdleConnections()
		}
		if err == nil {
			err = domain.ErrInvalidProxyURL
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConnsPerHost = 16
		tr.Proxy = func(*http.Request) (*url.URL, error) {
			return nil, err
		}
		p.proxyTransport = tr
		p.proxyTransURL = proxyStr
		return tr
	}
	if p.proxyTransport != nil {
		p.proxyTransport.CloseIdleConnections()
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 16
	tr.Proxy = http.ProxyURL(pu)
	p.proxyTransport = tr
	p.proxyTransURL = proxyStr
	return tr
}

func (p *downloadProxyClientPool) newClient(ctx context.Context, useProxy bool) *http.Client {
	return p.newClientWithTimeout(ctx, useProxy, 25*time.Second)
}

func (p *downloadProxyClientPool) newClientWithTimeout(ctx context.Context, useProxy bool, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: p.transport(ctx, useProxy),
	}
}

func normalizeTMDBDomainBaseURL(raw, suffix string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
		trimmed = "https://" + trimmed
	}
	if suffix != "" && !strings.HasSuffix(trimmed, suffix) {
		trimmed += suffix
	}
	return trimmed
}

// applyMetadataHTTPAndDomainConfig 为全部 5 路元数据客户端统一装配 PROXY_HOST、TMDB_API_DOMAIN/TMDB_IMAGE_DOMAIN 与凭证。
func applyMetadataHTTPAndDomainConfig(
	ctx context.Context,
	cfgMgr *config.Manager,
	database *db.DB,
	tmdbCli *metadata.TMDBClient,
	tvdbCli *metadata.TVDBClient,
	doubanCli *metadata.DoubanClient,
	bangumiCli *metadata.BangumiClient,
	anilistCli *metadata.AniListClient,
) {
	cli20 := buildMetadataHTTPClient(ctx, cfgMgr, database, 20*time.Second)
	cli15 := buildMetadataHTTPClient(ctx, cfgMgr, database, 15*time.Second)

	if tmdbCli != nil {
		tmdbCli.SetHTTPClient(cli20)
		apiDomain := "api.themoviedb.org"
		imgDomain := "image.tmdb.org"
		if cfgMgr != nil {
			if k := strings.TrimSpace(cfgMgr.GetString(ctx, "TMDB_API_KEY", "")); k != "" {
				tmdbCli.SetAPIKey(k)
			} else {
				tmdbCli.SetAPIKey(defaultTMDBAPIKey)
			}
			if d := strings.TrimSpace(cfgMgr.GetString(ctx, "TMDB_API_DOMAIN", "")); d != "" {
				apiDomain = d
			}
			if d := strings.TrimSpace(cfgMgr.GetString(ctx, "TMDB_IMAGE_DOMAIN", "")); d != "" {
				imgDomain = d
			}
		}
		tmdbCli.SetDomains(
			normalizeTMDBDomainBaseURL(apiDomain, "/3"),
			normalizeTMDBDomainBaseURL(imgDomain, "/t/p/w500"),
			normalizeTMDBDomainBaseURL(imgDomain, "/t/p/original"),
		)
	}
	if tvdbCli != nil {
		tvdbCli.SetHTTPClient(cli20)
		if cfgMgr != nil {
			if k := strings.TrimSpace(cfgMgr.GetString(ctx, "TVDB_V4_API_KEY", "")); k != "" {
				tvdbCli.SetAPIKey(k)
			} else {
				tvdbCli.SetAPIKey(defaultTVDBV4APIKey)
			}
		}
	}
	if doubanCli != nil {
		doubanCli.SetHTTPClient(cli15)
	}
	if bangumiCli != nil {
		bangumiCli.SetHTTPClient(cli15)
	}
	if anilistCli != nil {
		anilistCli.SetHTTPClient(cli15)
	}
}

// buildTelegramHTTPClient 按 Telegram 接口地址构造 HTTP 客户端：
// - 自定义反代（apiURL != ""）：默认直连不走代理，避免被环境代理劫持内网反代；
// - 官方地址（apiURL == ""）：优先使用 DB 配置的 PROXY_HOST，否则兼容环境变量 http.ProxyFromEnvironment。
func buildTelegramHTTPClient(ctx context.Context, database *db.DB, apiURL string) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if strings.TrimSpace(apiURL) != "" {
		tr.Proxy = nil
		return &http.Client{
			Timeout:   25 * time.Second,
			Transport: tr,
		}
	}
	proxyStr := resolveProxyHostFromDB(ctx, database)
	if proxyStr != "" {
		pu, err := domain.ParseStrictProxyURL(proxyStr)
		if err != nil || pu == nil {
			if err == nil {
				err = domain.ErrInvalidProxyURL
			}
			tr.Proxy = func(*http.Request) (*url.URL, error) {
				return nil, err
			}
			return &http.Client{
				Timeout:   25 * time.Second,
				Transport: tr,
			}
		}
		tr.Proxy = http.ProxyURL(pu)
		return &http.Client{
			Timeout:   25 * time.Second,
			Transport: tr,
		}
	}
	tr.Proxy = http.ProxyFromEnvironment
	return &http.Client{
		Timeout:   25 * time.Second,
		Transport: tr,
	}
}

// loadGlobalDisabledSwitches 读取 NotificationSwitchs 中显式关闭的通知分类（缺省全部开启）。
func loadGlobalDisabledSwitches(ctx context.Context, database *db.DB) map[string]bool {
	disabled := make(map[string]bool)
	if database == nil {
		return disabled
	}
	raw, ok, err := database.GetConfig(ctx, "NotificationSwitchs")
	if err != nil || !ok || raw == nil {
		return disabled
	}
	arr, ok := raw.([]any)
	if !ok {
		return disabled
	}
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		tp := strings.TrimSpace(firstMapString(m, "type"))
		if tp == "" {
			continue
		}
		if enRaw, exists := m["enabled"]; exists {
			if b, ok := parseFlexBool(enRaw); ok && !b {
				disabled[tp] = true
				continue
			}
		}
		if actRaw, exists := m["action"]; exists {
			act := strings.ToLower(strings.TrimSpace(fmt.Sprint(actRaw)))
			if act == "" || act == "none" || act == "off" || act == "false" || act == "disabled" {
				disabled[tp] = true
			}
		}
	}
	return disabled
}

// loadNotifiersFromDB 从 systemconfig("Notifications") 加载全部已启用通知渠道并原子替换至 Dispatcher，
// 同时同步渠道 switchs、NotificationSwitchs 与官方直连代理，返回首个已启用 TelegramClient 供 /api/v1/webhook/telegram 使用。
func loadNotifiersFromDB(ctx context.Context, database *db.DB, dispatcher *notify.Dispatcher, sysLog interface {
	WarnContext(context.Context, string, ...any)
}, notifLog *slog.Logger) *notify.TelegramClient {
	if database == nil || dispatcher == nil {
		return nil
	}
	var (
		regs    []notify.ChannelRegistration
		firstTG *notify.TelegramClient
	)
	raw, ok, err := database.GetConfig(ctx, "Notifications")
	if err == nil && ok && raw != nil {
		if arr, ok := raw.([]any); ok {
			for _, it := range arr {
				m, ok := it.(map[string]any)
				if !ok {
					continue
				}
				if enabledRaw, exists := m["enabled"]; exists {
					if b, ok := parseFlexBool(enabledRaw); ok && !b {
						continue
					}
				}
				name := strings.TrimSpace(firstMapString(m, "name"))
				tp := strings.ToLower(strings.TrimSpace(firstMapString(m, "type")))
				switches := parseStringListAny(m["switchs"])
				cfgMap, _ := m["config"].(map[string]any)
				if cfgMap == nil {
					cfgMap = m
				}
				switch tp {
				case "telegram", "tg":
					tok := firstMapString(cfgMap, "TELEGRAM_TOKEN", "token", "bot_token")
					chatID := firstMapString(cfgMap, "TELEGRAM_CHAT_ID", "chat_id")
					allowedChats := append([]string{}, parseStringListAny(cfgMap["TELEGRAM_CHAT_ID"])...)
					allowedChats = append(allowedChats, parseStringListAny(cfgMap["chat_id"])...)
					allowedChats = append(allowedChats, parseStringListAny(cfgMap["allowed_chat_ids"])...)
					allowedUsers := append([]string{}, parseStringListAny(cfgMap["TELEGRAM_USERS"])...)
					allowedUsers = append(allowedUsers, parseStringListAny(cfgMap["allowed_user_ids"])...)
					adminUsers := append([]string{}, parseStringListAny(cfgMap["TELEGRAM_ADMINS"])...)
					adminUsers = append(adminUsers, parseStringListAny(cfgMap["admin_user_ids"])...)
					apiURL := resolveTelegramAPIURL(cfgMap)
					webhookSecret := firstMapString(cfgMap, "TELEGRAM_WEBHOOK_SECRET", "webhook_secret")
					// 长轮询默认启用（与旧版 MoviePilot 一致）；当用户显式配置 TELEGRAM_POLLING=false，
					// 或未显式配置 TELEGRAM_POLLING 但已配置 TELEGRAM_WEBHOOK_SECRET 时关闭长轮询避免 409 冲突。
					disablePolling := webhookSecret != ""
					if pv, exists := cfgMap["TELEGRAM_POLLING"]; exists && pv != nil {
						if b, ok := parseFlexBool(pv); ok {
							disablePolling = !b
						}
					} else if pv, exists := cfgMap["polling"]; exists && pv != nil {
						if b, ok := parseFlexBool(pv); ok {
							disablePolling = !b
						}
					}
					// 对齐老 Neo（TelegramNotificationConfig.TELEGRAM_RICH_MESSAGE 默认 True）及前端开关缺省展示：
					// 未显式配置时默认启用 Rich Message（旧网关 404/501 自动无缝熔断降级），仅显式配置 false 时关闭。
					rich := true
					if rv, exists := cfgMap["TELEGRAM_RICH_MESSAGE"]; exists && rv != nil {
						if b, ok := parseFlexBool(rv); ok {
							rich = b
						}
					} else if rv, exists := cfgMap["rich_message"]; exists && rv != nil {
						if b, ok := parseFlexBool(rv); ok {
							rich = b
						}
					}
					if tok == "" {
						continue
					}
					chName := name
					if chName == "" {
						chName = "telegram"
					}
					cli := notify.NewTelegramClient(notify.TelegramConfig{
						Name:               chName,
						BotToken:           tok,
						DefaultChatID:      chatID,
						AllowedChatIDs:     allowedChats,
						AllowedUserIDs:     allowedUsers,
						AdminUserIDs:       adminUsers,
						APIBaseURL:         apiURL,
						WebhookSecret:      webhookSecret,
						RichMessageEnabled: rich,
						DisablePolling:     disablePolling,
						HTTPClient:         buildTelegramHTTPClient(ctx, database, apiURL),
						Logger:             notifLog,
					})
					regs = append(regs, notify.ChannelRegistration{
						Driver:   cli,
						Type:     "telegram",
						Switches: switches,
					})
					if firstTG == nil {
						firstTG = cli
					}

				case "wechat", "wecom":
					corpID := firstMapString(cfgMap, "WECHAT_CORPID", "corpid", "corp_id")
					appSecret := firstMapString(cfgMap, "WECHAT_APP_SECRET", "app_secret", "secret")
					agentID := parseFlexInt(cfgMap["WECHAT_APP_ID"], cfgMap["agent_id"], cfgMap["agentid"])
					proxyURL := firstMapString(cfgMap, "WECHAT_PROXY", "proxy_url", "proxy")
					toUser := firstMapString(cfgMap, "WECHAT_ADMINS", "default_to_user", "to_user")
					msgType := firstMapString(cfgMap, "WECHAT_MSG_TYPE", "msg_type")
					if corpID == "" || appSecret == "" {
						continue
					}
					chName := name
					if chName == "" {
						chName = "wechat"
					}
					regs = append(regs, notify.ChannelRegistration{
						Driver: notify.NewWeComClient(notify.WeComConfig{
							Name:          chName,
							CorpID:        corpID,
							AppSecret:     appSecret,
							AgentID:       agentID,
							ProxyURL:      proxyURL,
							DefaultToUser: toUser,
							MsgType:       msgType,
						}),
						Type:     "wechat",
						Switches: switches,
					})

				case "apppush", "webhook", "bark", "gotify", "pushplus":
					provider := strings.ToLower(strings.TrimSpace(firstMapString(cfgMap, "provider")))
					if provider == "" {
						if tp == "apppush" {
							switch {
							case firstMapString(cfgMap, "WEBHOOK_URL", "webhook_url") != "":
								provider = notify.AppPushProviderWebhook
							case firstMapString(cfgMap, "BARK_SERVER", "BARK_KEY", "bark_key") != "":
								provider = notify.AppPushProviderBark
							case firstMapString(cfgMap, "GOTIFY_URL", "GOTIFY_TOKEN") != "":
								provider = notify.AppPushProviderGotify
							case firstMapString(cfgMap, "PUSHPLUS_TOKEN") != "":
								provider = notify.AppPushProviderPushPlus
							default:
								provider = notify.AppPushProviderWebhook
							}
						} else {
							provider = tp
						}
					}
					serverURL := firstMapString(cfgMap, "server_url", "url", "WEBHOOK_URL", "webhook_url", "BARK_SERVER", "GOTIFY_URL", "PUSHPLUS_URL")
					tok := firstMapString(cfgMap, "token", "key", "api_key", "PUSH_RELAY_KEY", "BARK_KEY", "bark_key", "GOTIFY_TOKEN", "PUSHPLUS_TOKEN", "bearer_token")
					if serverURL == "" && tok == "" {
						continue
					}
					allowPrivate := false
					if av, exists := cfgMap["allow_private_network"]; exists {
						if b, ok := parseFlexBool(av); ok {
							allowPrivate = b
						}
					} else if av, exists := cfgMap["allow_private"]; exists {
						if b, ok := parseFlexBool(av); ok {
							allowPrivate = b
						}
					}
					chName := name
					if chName == "" {
						chName = tp
					}
					regs = append(regs, notify.ChannelRegistration{
						Driver: notify.NewAppPushClient(notify.AppPushConfig{
							Name:                chName,
							Provider:            provider,
							ServerURL:           serverURL,
							TokenOrKey:          tok,
							Group:               firstMapString(cfgMap, "group"),
							Template:            firstMapString(cfgMap, "template"),
							Priority:            parseFlexInt(cfgMap["priority"]),
							AllowPrivateNetwork: allowPrivate,
						}),
						Type:     tp,
						Switches: switches,
					})
				default:
					if tp != "" && sysLog != nil {
						sysLog.WarnContext(ctx, "忽略暂不支持的通知渠道类型", "name", name, "type", tp)
					}
				}
			}
		}
	}
	dispatcher.ReplaceAllWithMeta(regs, loadGlobalDisabledSwitches(ctx, database))
	return firstTG
}

func loadTemplateForEvent(ctx context.Context, database *db.DB, templateType string) any {
	if database != nil {
		if raw, ok, err := database.GetConfig(ctx, "NotificationTemplates"); err == nil && ok && raw != nil {
			if m, isMap := raw.(map[string]any); isMap {
				repaired, _ := notify.RepairLegacyNotificationTemplates(m)
				if val, exists := repaired[templateType]; exists && val != nil {
					if s, isStr := val.(string); !isStr || strings.TrimSpace(s) != "" {
						return val
					}
				}
			}
		}
	}
	return notify.DefaultNotificationTemplate(templateType)
}

func applyRenderedTemplateToMsg(ctx context.Context, database *db.DB, templateType string, tplVars map[string]any, msg *domain.NotificationMessage) {
	if msg == nil {
		return
	}
	rawTpl := loadTemplateForEvent(ctx, database, templateType)
	if rawTpl == nil {
		return
	}
	rendered, err := notify.RenderNotificationTemplate(rawTpl, tplVars)
	if err != nil || rendered == nil {
		return
	}
	if rendered.Title != "" {
		msg.Title = rendered.Title
	}
	if rendered.Text != "" {
		msg.Text = rendered.Text
	}
	if rendered.RichHTML != "" {
		msg.RichHTML = rendered.RichHTML
	}
	if rendered.RichMarkdown != "" {
		msg.RichMarkdown = rendered.RichMarkdown
	}
	if rendered.ParseMode != "" {
		msg.ParseMode = rendered.ParseMode
	}
	if rendered.Image != "" {
		msg.Image = rendered.Image
	}
	if rendered.Link != "" {
		msg.Link = rendered.Link
	}
}

func formatCompactSeasonEpisode(season int, episodes []int) string {
	var sb strings.Builder
	if season > 0 {
		sb.WriteString(fmt.Sprintf("S%02d", season))
	}
	if epRange := chain.FormatEpisodesRange(episodes); epRange != "" {
		sb.WriteString(epRange)
	}
	return sb.String()
}

func buildTMDBWebURL(mtype domain.MediaType, tmdbID int, seasonHint ...int) string {
	if tmdbID <= 0 {
		return ""
	}
	norm := domain.NormalizeMediaType(string(mtype))
	kind := "movie"
	if norm == domain.MediaTypeTV {
		kind = "tv"
	} else if norm != domain.MediaTypeMovie {
		for _, s := range seasonHint {
			if s > 0 {
				kind = "tv"
				break
			}
		}
	}
	return fmt.Sprintf("https://www.themoviedb.org/%s/%d", kind, tmdbID)
}

func buildSubscribeNotifyContext(sub *chain.SubscribeRecord, titleYear, seasonFmt, category, img, tmdbURL string) map[string]any {
	var voteArg any = ""
	if sub.Vote > 0 {
		voteArg = sub.Vote
	}
	mtype := string(sub.Type)
	if norm := domain.NormalizeMediaType(mtype); norm != domain.MediaTypeUnknown {
		mtype = string(norm)
	}
	releaseGroup := strings.TrimSpace(sub.ReleaseGroup)
	ctxMap := map[string]any{
		"title":          sub.Name,
		"name":           sub.Name,
		"year":           sub.Year,
		"title_year":     titleYear,
		"season":         sub.Season,
		"season_fmt":     seasonFmt,
		"type":           mtype,
		"category":       category,
		"vote_average":   voteArg,
		"username":       sub.Username,
		"overview":       sub.Description,
		"poster":         sub.Poster,
		"backdrop":       sub.Backdrop,
		"image":          img,
		"total_episodes": sub.TotalEpisode,
		"lack_episode":   sub.LackEpisode,
		"releaseGroup":   releaseGroup,
		"resource_team":  releaseGroup,
		"release_group":  releaseGroup,
		"current_time":   time.Now().Format("2006-01-02 15:04:05"),
	}
	if sub.TMDBID > 0 {
		ctxMap["tmdbid"] = sub.TMDBID
		ctxMap["tmdb_id"] = sub.TMDBID
	}
	if tmdbURL != "" {
		ctxMap["tmdb_url"] = tmdbURL
		ctxMap["link"] = tmdbURL
		ctxMap["page_url"] = tmdbURL
	}
	if imdbID := strings.TrimSpace(sub.IMDBID); imdbID != "" {
		ctxMap["imdbid"] = imdbID
	}
	if doubanID := strings.TrimSpace(sub.DoubanID); doubanID != "" {
		ctxMap["doubanid"] = doubanID
		if tmdbURL == "" {
			doubanURL := "https://movie.douban.com/subject/" + doubanID + "/"
			ctxMap["link"] = doubanURL
			ctxMap["page_url"] = doubanURL
		}
	}
	if sub.BangumiID > 0 {
		ctxMap["bangumiid"] = sub.BangumiID
	}
	return ctxMap
}

func resolveNotifyCategory(
	ctx context.Context,
	mediaChain *chain.MediaChain,
	catMatcher *metainfo.CategoryMatcher,
	existing string,
	mtype domain.MediaType,
	tmdbID int,
) string {
	if cat := strings.TrimSpace(existing); cat != "" {
		return cat
	}
	// 严禁把缺乏 origin_country/original_language/genre_ids 的空壳 MediaInfo 喂给 catMatcher，
	// 否则国产剧/日番/华语电影会全部落入 category.yaml 末尾的「欧美剧 / 外语电影」兜底分类。
	if tmdbID <= 0 || mediaChain == nil {
		return ""
	}
	dCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	detail, err := mediaChain.GetDetail(dCtx, "tmdb", strconv.Itoa(tmdbID), mtype)
	if err != nil || detail == nil {
		return ""
	}
	if cat := strings.TrimSpace(detail.Category); cat != "" {
		return cat
	}
	if catMatcher != nil {
		return strings.TrimSpace(catMatcher.MatchMediaInfo(detail))
	}
	return ""
}

// bindNotificationEvents 订阅核心业务事件，读取 NotificationTemplates 渲染普通模板与 telegram_rich_html 并异步投递（绝不泄漏凭据）。
// 对整理入库事件启用「活跃上传/批量循环感知 + 滑动防抖」聚合器，根治整季/批量入库刷屏。
func bindNotificationEvents(bus *eventbus.Bus, database *db.DB, notifier *notify.Dispatcher, mediaChain *chain.MediaChain, catMatcher *metainfo.CategoryMatcher, transferChain *chain.TransferChain) func() {
	if bus == nil || notifier == nil {
		return func() {}
	}
	enqueue := func(msg domain.NotificationMessage) {
		_ = notifier.Enqueue(msg)
	}

	var pendingChecker func(tmdbID int, title string, season int, downloadHash string) bool
	if transferChain != nil {
		pendingChecker = transferChain.HasPendingTransferForGroup
	}
	transferFailAgg := newTransferFailNotifyAggregator(
		defaultTransferFailNotifyDebounce,
		defaultTransferFailNotifyMaxWait,
		func(_ context.Context, batch *aggregatedTransferFailBatch) {
			if batch == nil {
				return
			}
			msg := buildTransferFailedNotification(batch, time.Now())
			if strings.TrimSpace(msg.Title) == "" {
				return
			}
			enqueue(msg)
		},
	)

	transferAgg := newTransferNotifyAggregator(
		defaultTransferNotifyDebounce,
		defaultTransferNotifyRecheck,
		defaultTransferNotifyMaxWait,
		pendingChecker,
		func(ctx context.Context, batch *aggregatedTransferBatch) {
			if batch == nil {
				return
			}
			name := strings.TrimSpace(batch.Title)
			if name == "" {
				name = batch.FirstRelPath.Base()
			}
			year := strings.TrimSpace(batch.Year)
			titleYear := name
			if year != "" && !strings.Contains(name, "("+year+")") {
				titleYear = fmt.Sprintf("%s (%s)", name, year)
			}
			category := resolveNotifyCategory(ctx, mediaChain, catMatcher, batch.Category, batch.MediaType, batch.TMDBID)
			eps := batch.sortedEpisodes()
			resTerm := strings.TrimSpace(batch.ResourceTerm)
			totalSizeText := formatHumanBytes(batch.TotalSize)
			seCompact := formatCompactSeasonEpisode(batch.Season, eps)
			fallbackTitle := fmt.Sprintf("🎬 入库完成：%s", titleYear)
			var lines []string
			if se := formatSeasonEpisodesText(batch.Season, eps); se != "" {
				lines = append(lines, "季集："+se)
			}
			if category != "" {
				lines = append(lines, "分类："+category)
			}
			if resTerm != "" {
				lines = append(lines, "规格："+resTerm)
			}
			if totalSizeText != "-" {
				lines = append(lines, "大小："+totalSizeText)
			}
			switch {
			case batch.HasCloud && batch.HasLocal:
				lines = append(lines, "目标存储：本地媒体库 + 115 云端")
			case batch.HasCloud:
				lines = append(lines, "目标存储：115 云端 + STRM")
			default:
				lines = append(lines, "目标存储：本地媒体库")
			}
			fileCount := batch.FileCount
			if fileCount <= 0 {
				fileCount = len(eps)
				if fileCount <= 0 {
					fileCount = 1
				}
			}
			if fileCount > 1 {
				lines = append(lines, fmt.Sprintf("入库数量：共 %d 个文件", fileCount))
			} else if batch.FirstRelPath != "" {
				lines = append(lines, "入库路径："+batch.FirstRelPath.String())
			}
			img := strings.TrimSpace(batch.Image)
			tmdbURL := buildTMDBWebURL(batch.MediaType, batch.TMDBID, batch.Season, len(eps))
			seasonFmt := ""
			if (domain.NormalizeMediaType(string(batch.MediaType)) == domain.MediaTypeTV || batch.Season > 0) && batch.Season > 0 {
				seasonFmt = fmt.Sprintf("S%02d", batch.Season)
			}
			msg := domain.NotificationMessage{
				MType: "整理入库",
				Title: fallbackTitle,
				Text:  strings.Join(lines, "\n"),
				Image: img,
				Link:  tmdbURL,
			}
			var voteArg any = ""
			if batch.VoteAverage > 0 {
				voteArg = batch.VoteAverage
			}
			mtype := string(batch.MediaType)
			if norm := domain.NormalizeMediaType(mtype); norm != domain.MediaTypeUnknown {
				mtype = string(norm)
			}
			releaseGroup := strings.TrimSpace(batch.ReleaseGroup)
			tplVars := map[string]any{
				"title":          name,
				"name":           name,
				"original_title": batch.OriginalTitle,
				"en_title":       batch.OriginalTitle,
				"en_name":        batch.OriginalTitle,
				"year":           year,
				"title_year":     titleYear,
				"season":         batch.Season,
				"season_fmt":     seasonFmt,
				"episode":        chain.FormatEpisodesRange(eps),
				"season_episode": seCompact,
				"type":           mtype,
				"category":       category,
				"vote_average":   voteArg,
				"overview":       batch.Overview,
				"resource_term":  resTerm,
				"releaseGroup":   releaseGroup,
				"resource_team":  releaseGroup,
				"release_group":  releaseGroup,
				"team":           releaseGroup,
				"resourceType":   batch.ResourceType,
				"videoFormat":    batch.VideoFormat,
				"videoCodec":     batch.VideoCodec,
				"videoBit":       batch.VideoBit,
				"audioCodec":     batch.AudioCodec,
				"torrent_title":  batch.TorrentTitle,
				"file_count":     fileCount,
				"size":           totalSizeText,
				"total_size":     totalSizeText,
				"poster":         img,
				"backdrop":       img,
				"image":          img,
				"err_msg":        "",
				"current_time":   time.Now().Format("2006-01-02 15:04:05"),
			}
			if batch.TMDBID > 0 {
				tplVars["tmdbid"] = batch.TMDBID
				tplVars["tmdb_id"] = batch.TMDBID
			}
			if tmdbURL != "" {
				tplVars["tmdb_url"] = tmdbURL
				tplVars["link"] = tmdbURL
			}
			if batch.IMDBID != "" {
				tplVars["imdbid"] = batch.IMDBID
			}
			if batch.DoubanID != "" {
				tplVars["doubanid"] = batch.DoubanID
			}
			if batch.BangumiID > 0 {
				tplVars["bangumiid"] = batch.BangumiID
			}
			applyRenderedTemplateToMsg(ctx, database, notify.TemplateTypeOrganizeSuccess, tplVars, &msg)
			enqueue(msg)
		},
	)

	unsubs := []func(){
		bus.Subscribe(domain.EventSubscribeAdded, func(ctx context.Context, ev domain.Event) {
			sub := extractSubscribePayload(ev.Payload)
			if sub == nil || sub.SkipNotify {
				return
			}
			titleYear := formatSubTitle(sub)
			seasonFmt := ""
			if sub.Type == domain.MediaTypeTV && sub.Season > 0 {
				seasonFmt = fmt.Sprintf("S%02d", sub.Season)
			}
			category := resolveNotifyCategory(ctx, mediaChain, catMatcher, sub.MediaCategory, sub.Type, sub.TMDBID)
			fallbackTitle := fmt.Sprintf("📌 新增订阅：%s", titleYear)
			var lines []string
			lines = append(lines, fmt.Sprintf("类型：%s", sub.Type))
			if category != "" {
				lines = append(lines, fmt.Sprintf("分类：%s", category))
			}
			if seasonFmt != "" {
				lines = append(lines, fmt.Sprintf("季号：%s", seasonFmt))
			}
			if sub.TotalEpisode > 0 {
				lines = append(lines, fmt.Sprintf("总集数：%d 集（待播/缺集：%d）", sub.TotalEpisode, sub.LackEpisode))
			}
			if sub.BestVersion {
				lines = append(lines, "洗版模式：已开启")
			}
			img := strings.TrimSpace(sub.Backdrop)
			if img == "" {
				img = strings.TrimSpace(sub.Poster)
			}
			tmdbURL := buildTMDBWebURL(sub.Type, sub.TMDBID, sub.Season)
			msgLink := tmdbURL
			if msgLink == "" && strings.TrimSpace(sub.DoubanID) != "" {
				msgLink = "https://movie.douban.com/subject/" + strings.TrimSpace(sub.DoubanID) + "/"
			}
			msg := domain.NotificationMessage{
				MType:    "订阅",
				Title:    fallbackTitle,
				Text:     strings.Join(lines, "\n"),
				Image:    img,
				Link:     msgLink,
				Username: sub.Username,
			}
			tplVars := buildSubscribeNotifyContext(sub, titleYear, seasonFmt, category, img, tmdbURL)
			applyRenderedTemplateToMsg(ctx, database, notify.TemplateTypeSubscribeAdded, tplVars, &msg)
			enqueue(msg)
		}),
		bus.Subscribe(domain.EventSubscribeComplete, func(ctx context.Context, ev domain.Event) {
			sub := extractSubscribePayload(ev.Payload)
			if sub == nil {
				return
			}
			titleYear := formatSubTitle(sub)
			seasonFmt := ""
			if sub.Type == domain.MediaTypeTV && sub.Season > 0 {
				seasonFmt = fmt.Sprintf("S%02d", sub.Season)
			}
			category := resolveNotifyCategory(ctx, mediaChain, catMatcher, sub.MediaCategory, sub.Type, sub.TMDBID)
			fallbackTitle := fmt.Sprintf("✅ 订阅完成：%s", titleYear)
			var lines []string
			lines = append(lines, fmt.Sprintf("类型：%s", sub.Type))
			if seasonFmt != "" {
				lines = append(lines, fmt.Sprintf("季号：%s", seasonFmt))
			}
			if len(sub.CompletedEpisodes) > 0 {
				lines = append(lines, fmt.Sprintf("已集齐：%d 集，已自动归档完成", len(sub.CompletedEpisodes)))
			} else {
				lines = append(lines, "状态：已入库并归档完成")
			}
			img := strings.TrimSpace(sub.Backdrop)
			if img == "" {
				img = strings.TrimSpace(sub.Poster)
			}
			tmdbURL := buildTMDBWebURL(sub.Type, sub.TMDBID, sub.Season)
			msgLink := tmdbURL
			if msgLink == "" && strings.TrimSpace(sub.DoubanID) != "" {
				msgLink = "https://movie.douban.com/subject/" + strings.TrimSpace(sub.DoubanID) + "/"
			}
			msg := domain.NotificationMessage{
				MType:    "订阅",
				Title:    fallbackTitle,
				Text:     strings.Join(lines, "\n"),
				Image:    img,
				Link:     msgLink,
				Username: sub.Username,
			}
			tplVars := buildSubscribeNotifyContext(sub, titleYear, seasonFmt, category, img, tmdbURL)
			tplVars["msgstr"] = "订阅"
			applyRenderedTemplateToMsg(ctx, database, notify.TemplateTypeSubscribeComplete, tplVars, &msg)
			enqueue(msg)
		}),
		bus.Subscribe(domain.EventTransferComplete, func(_ context.Context, ev domain.Event) {
			p, ok := extractTransferCompletePayload(ev.Payload)
			if !ok || p.Skipped {
				return
			}
			transferAgg.Add(p)
		}),
		bus.Subscribe(domain.EventDownloadAdded, func(ctx context.Context, ev domain.Event) {
			m, ok := ev.Payload.(map[string]any)
			if !ok || m == nil {
				return
			}
			titleYear := firstMapString(m, "title_year", "title", "torrent_title")
			if titleYear == "" {
				titleYear = "新下载任务"
			}
			msg := domain.NotificationMessage{
				MType:    "资源下载",
				Title:    titleYear + " 开始下载",
				Text:     firstMapString(m, "description", "torrent_title"),
				Image:    firstMapString(m, "image", "backdrop", "poster"),
				Link:     firstMapString(m, "page_url", "link"),
				Username: firstMapString(m, "username"),
			}
			tplVars := make(map[string]any, len(m)+2)
			for k, v := range m {
				tplVars[k] = v
			}
			if _, has := tplVars["title_year"]; !has {
				tplVars["title_year"] = titleYear
			}
			if _, has := tplVars["current_time"]; !has {
				tplVars["current_time"] = time.Now().Format("2006-01-02 15:04:05")
			}
			applyRenderedTemplateToMsg(ctx, database, notify.TemplateTypeDownloadAdded, tplVars, &msg)
			enqueue(msg)
		}),
		bus.Subscribe(domain.EventTransferFailed, func(_ context.Context, ev domain.Event) {
			p, ok := extractTransferFailedPayload(ev.Payload)
			if !ok {
				return
			}
			transferFailAgg.Add(p)
		}),
		bus.Subscribe(domain.EventWebhookReceived, func(_ context.Context, ev domain.Event) {
			wh, ok := extractWebhookEventPayload(ev.Payload)
			if !ok {
				return
			}
			// 删片事件由同步删除专用通知发出，此处避免重复推送
			evLower := strings.ToLower(strings.TrimSpace(wh.Event))
			if strings.Contains(evLower, "delete") || strings.Contains(evLower, "remove") {
				return
			}
			var (
				mtype       string
				titlePrefix string
			)
			switch {
			case evLower == "playback.start" || evLower == "playbackstart" || evLower == "media.play":
				mtype = "媒体播放"
				titlePrefix = "▶️ 开始播放"
			case evLower == "playback.stop" || evLower == "playbackstop" || evLower == "media.stop":
				mtype = "媒体播放"
				titlePrefix = "⏹️ 停止播放"
			case evLower == "library.new" || evLower == "itemadded" || evLower == "media.added":
				mtype = "媒体入库"
				titlePrefix = "🎬 新媒体入库"
			default:
				return
			}
			itemName := strings.TrimSpace(wh.ItemName)
			if itemName == "" {
				return
			}
			title := fmt.Sprintf("%s：%s", titlePrefix, itemName)
			var lines []string
			if srv := strings.TrimSpace(wh.ServerName); srv != "" {
				lines = append(lines, "服务器："+srv)
			} else if ch := strings.TrimSpace(wh.Channel); ch != "" {
				lines = append(lines, "来源："+ch)
			}
			if u := strings.TrimSpace(wh.UserName); u != "" {
				lines = append(lines, "用户："+u)
			}
			if dev := strings.TrimSpace(wh.DeviceName); dev != "" {
				lines = append(lines, "设备："+dev)
			} else if cli := strings.TrimSpace(wh.Client); cli != "" {
				lines = append(lines, "客户端："+cli)
			}
			if sn, err1 := strconv.Atoi(strings.TrimSpace(wh.SeasonID)); err1 == nil && sn > 0 {
				if ep, err2 := strconv.Atoi(strings.TrimSpace(wh.EpisodeID)); err2 == nil && ep > 0 {
					lines = append(lines, fmt.Sprintf("季集：S%02dE%02d", sn, ep))
				} else {
					lines = append(lines, fmt.Sprintf("季号：S%02d", sn))
				}
			}
			enqueue(domain.NotificationMessage{
				MType:    mtype,
				Title:    title,
				Text:     strings.Join(lines, "\n"),
				Username: wh.UserName,
			})
		}),
	}

	return func() {
		for _, fn := range unsubs {
			if fn != nil {
				fn()
			}
		}
		transferAgg.CloseAndFlush()
		transferFailAgg.CloseAndFlush()
	}
}

// bindConfigHotReload 监听 EventConfigUpdated 事件，对核心运行期管理器实现零重启热重载。
func bindConfigHotReload(
	bus *eventbus.Bus,
	database *db.DB,
	cfgMgr *config.Manager,
	dlMgr *downloader.MultiManager,
	msMgr *mediaserver.Manager,
	notifier *notify.Dispatcher,
	filterEngine *filter.Engine,
	lexEngine *metainfo.Engine,
	tmdbCli *metadata.TMDBClient,
	tvdbCli *metadata.TVDBClient,
	transferChain *chain.TransferChain,
	strmWriter *strm.Writer,
	strmAuditor *strm.Auditor,
	treeSync *cloud115.TreeSynchronizer,
	webhookProc *mediaserver.WebhookProcessor,
	apiServer *api.Server,
	configDir, dbPath string,
	defaultMediaRoot, defaultStrmRoot, defaultRedirectBaseURL string,
	sysLog interface {
		InfoContext(context.Context, string, ...any)
		WarnContext(context.Context, string, ...any)
	},
	reloadNotifiersFn func(context.Context) *notify.TelegramClient,
	reloadMetadataFn func(context.Context),
	msSnapshotSyncer *mediaServerSnapshotSyncer,
	tgPollCtrl *telegramPollingController,
	pluginMgr *pluginhost.Manager,
) func() {
	if bus == nil {
		return func() {}
	}
	return bus.Subscribe(domain.EventConfigUpdated, func(ctx context.Context, ev domain.Event) {
		keys := extractUpdatedConfigKeys(ev.Payload)
		if len(keys) == 0 {
			return
		}
		reloadLex := false
		reloadNotifiers := false
		reloadMetadata := false
		reloadPluginProxy := false
		for _, key := range keys {
			switch key {
			case "Downloaders":
				loadDownloadersFromDB(ctx, database, dlMgr, sysLog)
				loadDownloaderTagPoliciesFromDB(ctx, database, cfgMgr, dlMgr, sysLog)
			case "TORRENT_TAG", "Env:TORRENT_TAG", "TransferExcludeTags", "TRANSFER_EXCLUDE_TAGS", "Env:TRANSFER_EXCLUDE_TAGS":
				loadDownloaderTagPoliciesFromDB(ctx, database, cfgMgr, dlMgr, sysLog)
			case "MediaServers":
				loadMediaServersFromDB(ctx, database, msMgr, sysLog)
				if msMgr != nil && len(msMgr.ListClients()) > 0 {
					if msSnapshotSyncer != nil {
						msSnapshotSyncer.TriggerAsync(0)
					}
				} else if database != nil {
					_, _ = database.ClearMediaServerItems(ctx)
				}
				if apiServer != nil {
					apiServer.InvalidateDashboardStatCache()
				}
			case "Notifications", "NotificationSwitchs":
				reloadNotifiers = true
			case "PROXY_HOST", "Env:PROXY_HOST":
				reloadNotifiers = true
				reloadMetadata = true
				reloadPluginProxy = true
			case "StructuredFilterProfiles":
				if filterEngine != nil && database != nil {
					filterEngine.SetProfiles(api.LoadStructuredFilterProfiles(ctx, database))
				}
			case "SearchFilterRuleGroups", "SubscribeFilterRuleGroups", "BestVersionFilterRuleGroups":
				if filterEngine != nil && database != nil {
					api.SyncAllSceneFilterRuleGroups(ctx, database, filterEngine)
				}
			case "CustomIdentifiers", "CustomReleaseGroups", "ContentVariantRules", "EpisodeFormatRules", "WordsSyncSources", "Customization", "CustomizationMarkers":
				reloadLex = true
			case "TMDB_API_KEY", "Env:TMDB_API_KEY", "TMDB_API_DOMAIN", "Env:TMDB_API_DOMAIN", "TMDB_IMAGE_DOMAIN", "Env:TMDB_IMAGE_DOMAIN", "TVDB_V4_API_KEY", "Env:TVDB_V4_API_KEY":
				reloadMetadata = true
			case "Directories", "U115StrmConfig", "MP_PUBLIC_URL", "Env:MP_PUBLIC_URL", "PUBLIC_URL", "Env:PUBLIC_URL":
				if database != nil {
					localRoot := resolveLocalLibraryRoot(ctx, database, defaultMediaRoot)
					applyStrmRuntimeConfig(ctx, database, defaultStrmRoot, defaultRedirectBaseURL, localRoot, strmWriter, strmAuditor, treeSync, transferChain)
					syncStrmPathGuardsAndDeletePolicy(ctx, database, configDir, dbPath, defaultStrmRoot, defaultRedirectBaseURL, strmWriter, webhookProc)
					if key == "Directories" && dlMgr != nil {
						loadDownloadersFromDB(ctx, database, dlMgr, sysLog)
						loadDownloaderTagPoliciesFromDB(ctx, database, cfgMgr, dlMgr, sysLog)
					}
				}
			case api.SyncDeleteConfigKey, "EmbyDeleteConfirmEnabled":
				if database != nil && webhookProc != nil {
					syncStrmPathGuardsAndDeletePolicy(ctx, database, configDir, dbPath, defaultStrmRoot, defaultRedirectBaseURL, strmWriter, webhookProc)
				}
			}
		}
		if reloadNotifiers {
			var tgCli *notify.TelegramClient
			if reloadNotifiersFn != nil {
				tgCli = reloadNotifiersFn(ctx)
			} else {
				tgCli = loadNotifiersFromDB(ctx, database, notifier, sysLog, nil)
			}
			if apiServer != nil {
				apiServer.SetTelegramClient(tgCli)
			}
			if tgPollCtrl != nil {
				tgPollCtrl.Sync(tgCli)
			}
		}
		if reloadMetadata && reloadMetadataFn != nil {
			reloadMetadataFn(ctx)
		}
		if reloadPluginProxy && pluginMgr != nil {
			pluginMgr.RefreshProxyConfig()
		}
		if reloadLex && lexEngine != nil && database != nil {
			lexEngine.UpdateOptions(api.LoadNeoLexOptions(ctx, database))
		}
	})
}

func extractUpdatedConfigKeys(payload any) []string {
	m, ok := payload.(map[string]any)
	if !ok || m == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []string
	add := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" {
			return
		}
		if _, dup := seen[k]; dup {
			return
		}
		seen[k] = struct{}{}
		out = append(out, k)
	}
	if s, ok := m["key"].(string); ok {
		add(s)
	}
	switch ks := m["keys"].(type) {
	case []string:
		for _, k := range ks {
			add(k)
		}
	case []any:
		for _, item := range ks {
			if s, ok := item.(string); ok {
				add(s)
			}
		}
	case map[string]string:
		for k := range ks {
			add(k)
		}
	case map[string]any:
		for k := range ks {
			add(k)
		}
	}
	return out
}

func extractSubscribePayload(payload any) *chain.SubscribeRecord {
	switch p := payload.(type) {
	case *chain.SubscribeRecord:
		return p
	case chain.SubscribeRecord:
		cp := p
		return &cp
	default:
		return nil
	}
}

func extractTransferCompletePayload(payload any) (chain.TransferCompleteEventPayload, bool) {
	switch p := payload.(type) {
	case chain.TransferCompleteEventPayload:
		return p, true
	case *chain.TransferCompleteEventPayload:
		if p != nil {
			return *p, true
		}
	}
	return chain.TransferCompleteEventPayload{}, false
}

func extractTransferFailedPayload(payload any) (chain.TransferFailedEventPayload, bool) {
	switch p := payload.(type) {
	case chain.TransferFailedEventPayload:
		return p, true
	case *chain.TransferFailedEventPayload:
		if p != nil {
			return *p, true
		}
	}
	return chain.TransferFailedEventPayload{}, false
}

func formatSubTitle(sub *chain.SubscribeRecord) string {
	if sub == nil {
		return ""
	}
	if strings.TrimSpace(sub.Year) != "" {
		return fmt.Sprintf("%s (%s)", sub.Name, strings.TrimSpace(sub.Year))
	}
	return sub.Name
}

func formatSeasonEpisodesText(season int, episodes []int) string {
	var parts []string
	if season > 0 {
		parts = append(parts, fmt.Sprintf("S%02d", season))
	}
	var epStrs []string
	for _, ep := range episodes {
		if ep > 0 {
			epStrs = append(epStrs, fmt.Sprintf("E%02d", ep))
		}
	}
	if len(epStrs) > 0 {
		parts = append(parts, strings.Join(epStrs, ","))
	}
	return strings.Join(parts, " ")
}

var reNotifySecretKV = regexp.MustCompile(`(?i)\b(token|api_?key|passkey|cookie|password|secret|authorization)\s*([=:])\s*([^\s&;,]+)`)

func sanitizeNotificationReason(reason string) string {
	s := strings.TrimSpace(reason)
	s = reNotifySecretKV.ReplaceAllString(s, "$1$2******")
	if len(s) > 240 {
		s = s[:240] + "..."
	}
	return s
}

func parseFlexBool(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case float64:
		return x != 0, true
	case int:
		return x != 0, true
	case int64:
		return x != 0, true
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "1", "true", "yes", "on":
			return true, true
		case "0", "false", "no", "off", "":
			return false, true
		}
	}
	return false, false
}

func parseFlexInt(vals ...any) int {
	for _, v := range vals {
		switch x := v.(type) {
		case int:
			if x != 0 {
				return x
			}
		case int64:
			if x != 0 {
				return int(x)
			}
		case float64:
			if x != 0 {
				return int(x)
			}
		case string:
			if n, err := strconv.Atoi(strings.TrimSpace(x)); err == nil && n != 0 {
				return n
			}
		}
	}
	return 0
}

func parseDownloaderPathMappings(raw any) []downloader.PathMapping {
	if raw == nil {
		return nil
	}
	var out []downloader.PathMapping
	switch v := raw.(type) {
	case []any:
		for _, item := range v {
			switch it := item.(type) {
			case []any:
				if len(it) >= 2 {
					r, _ := it[0].(string)
					l, _ := it[1].(string)
					if strings.TrimSpace(r) != "" && strings.TrimSpace(l) != "" {
						out = append(out, downloader.PathMapping{RemotePrefix: strings.TrimSpace(r), LocalPrefix: strings.TrimSpace(l)})
					}
				}
			case map[string]any:
				r := firstMapString(it, "remote_prefix", "remote", "from", "download_path")
				l := firstMapString(it, "local_prefix", "local", "to", "local_path")
				if r != "" && l != "" {
					out = append(out, downloader.PathMapping{RemotePrefix: r, LocalPrefix: l})
				}
			case string:
				if idx := strings.IndexByte(it, ':'); idx > 0 {
					r := strings.TrimSpace(it[:idx])
					l := strings.TrimSpace(it[idx+1:])
					if r != "" && l != "" {
						out = append(out, downloader.PathMapping{RemotePrefix: r, LocalPrefix: l})
					}
				}
			}
		}
	case string:
		for _, line := range strings.Split(v, "\n") {
			line = strings.TrimSpace(line)
			if idx := strings.IndexByte(line, ':'); idx > 0 {
				r := strings.TrimSpace(line[:idx])
				l := strings.TrimSpace(line[idx+1:])
				if r != "" && l != "" {
					out = append(out, downloader.PathMapping{RemotePrefix: r, LocalPrefix: l})
				}
			}
		}
	}
	return out
}

func parseStringListAny(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		var out []string
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case string:
		var out []string
		for _, part := range strings.Split(v, ",") {
			if s := strings.TrimSpace(part); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func autoStartNeoWarpIfConfigured(ctx context.Context, database *db.DB, ctrl *neoWarpController, sysLog interface {
	WarnContext(context.Context, string, ...any)
}) {
	cfg := loadNeoWarpConfigFromDB(ctx, database)
	if !cfg.Enabled || strings.TrimSpace(cfg.ListenAddr) == "" || strings.TrimSpace(cfg.UpstreamURL) == "" {
		return
	}
	if err := ctrl.Start(ctx, cfg); err != nil && sysLog != nil {
		sysLog.WarnContext(ctx, "自动启动 Neo-Warp 302 反代失败", "error", err.Error())
	}
}

func loadNeoWarpConfigFromDB(ctx context.Context, database *db.DB) mediaproxy.Config {
	cfg := api.DefaultMediaProxyConfig()
	if database != nil {
		if raw, ok, _ := database.GetConfig(ctx, "NeoWarpConfig"); ok && raw != nil {
			if b, err := json.Marshal(raw); err == nil {
				_ = json.Unmarshal(b, &cfg)
			}
		}
	}
	if envListen := strings.TrimSpace(os.Getenv("NEO_WARP_LISTEN")); envListen != "" {
		cfg.ListenAddr = envListen
	}
	return cfg
}

// syncNeoWarpFromConfig 根据最新持久化的 NeoWarpConfig 原子热启停 Neo-Warp 302 反代。
func syncNeoWarpFromConfig(ctx context.Context, database *db.DB, ctrl *neoWarpController, sysLog interface {
	WarnContext(context.Context, string, ...any)
}) {
	if ctrl == nil {
		return
	}
	cfg := loadNeoWarpConfigFromDB(ctx, database)
	if !cfg.Enabled {
		if err := ctrl.Stop(ctx); err != nil && sysLog != nil {
			sysLog.WarnContext(ctx, "热停止 Neo-Warp 302 反代失败", "error", err.Error())
		}
		return
	}
	if strings.TrimSpace(cfg.ListenAddr) == "" || strings.TrimSpace(cfg.UpstreamURL) == "" {
		return
	}
	if err := ctrl.Start(ctx, cfg); err != nil && sysLog != nil {
		sysLog.WarnContext(ctx, "热启动 Neo-Warp 302 反代失败", "error", err.Error())
	}
}

// syncRemoteWordsSources 从 WordsSyncSources 中启用的远程 HTTP 词表拉取词条并持久化回 systemconfig，返回更新源数与词条总数。
func syncRemoteWordsSources(ctx context.Context, database *db.DB, report scheduler.ProgressReporter) (int, int) {
	if database == nil {
		return 0, 0
	}
	raw, ok, err := database.GetConfig(ctx, "WordsSyncSources")
	if err != nil || !ok || raw == nil {
		return 0, 0
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return 0, 0
	}
	var sources []metainfo.WordsSyncSource
	if err := json.Unmarshal(b, &sources); err != nil || len(sources) == 0 {
		return 0, 0
	}
	cli := &http.Client{Timeout: 15 * time.Second}
	updatedSources := 0
	totalWords := 0
	for i := range sources {
		src := &sources[i]
		u := strings.TrimSpace(src.URL)
		if !src.Enabled || u == "" {
			continue
		}
		req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if rerr != nil {
			continue
		}
		resp, derr := cli.Do(req)
		if derr != nil {
			continue
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		_ = resp.Body.Close()
		if rerr != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
			continue
		}
		var words []string
		for _, line := range strings.Split(string(body), "\n") {
			ln := strings.TrimSpace(line)
			if ln == "" || strings.HasPrefix(ln, "#") {
				continue
			}
			words = append(words, ln)
		}
		src.Words = words
		updatedSources++
		totalWords += len(words)
		if report != nil {
			report(float64(i+1)*100/float64(len(sources)), "同步远程词表: "+src.Name, nil)
		}
	}
	if updatedSources > 0 {
		_ = database.SetConfig(ctx, "WordsSyncSources", sources)
	}
	return updatedSources, totalWords
}

func formatHumanBytes(b int64) string {
	if b <= 0 {
		return "-"
	}
	const gb = 1024.0 * 1024.0 * 1024.0
	const mb = 1024.0 * 1024.0
	const kb = 1024.0
	f := float64(b)
	switch {
	case f >= gb:
		return fmt.Sprintf("%.2f GB", f/gb)
	case f >= mb:
		return fmt.Sprintf("%.1f MB", f/mb)
	default:
		return fmt.Sprintf("%.0f KB", f/kb)
	}
}

func parseFlexScheduleIntervalVal(raw any) (configured bool, disabled bool, minutes int) {
	if raw == nil {
		return false, false, 0
	}
	switch v := raw.(type) {
	case bool:
		if !v {
			return true, true, 0
		}
		return false, false, 0
	case int:
		if v <= 0 {
			return true, true, 0
		}
		return true, false, v
	case int64:
		if v <= 0 {
			return true, true, 0
		}
		return true, false, int(v)
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false, false, 0
		}
		if v <= 0 || int(v) <= 0 {
			return true, true, 0
		}
		return true, false, int(v)
	case string:
		s := strings.ToLower(strings.TrimSpace(v))
		if s == "" {
			return false, false, 0
		}
		if s == "0" || s == "off" || s == "false" || s == "disabled" || s == "no" {
			return true, true, 0
		}
		if n, err := strconv.Atoi(s); err == nil {
			if n <= 0 {
				return true, true, 0
			}
			return true, false, n
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
			if f <= 0 || int(f) <= 0 {
				return true, true, 0
			}
			return true, false, int(f)
		}
	}
	return false, false, 0
}

func resolveBuiltinIntervalSetting(
	ctx context.Context,
	cfgMgr *config.Manager,
	database *db.DB,
	envKey, strategyScheduleKey, strategyIntervalKey string,
) (configured bool, disabled bool, interval int) {
	// 1. 优先读取 DB 显式保存的 Env:<KEY> / <KEY>，避免 defaultRuntimeEnv 默认值抢先遮蔽策略配置与旧开关
	if database != nil && envKey != "" {
		for _, k := range []string{config.EnvConfigKeyPrefix + envKey, envKey} {
			if raw, ok, err := database.GetConfig(ctx, k); err == nil && ok && raw != nil {
				if cfg, dis, v := parseFlexScheduleIntervalVal(raw); cfg {
					configured = true
					if dis {
						return true, true, 0
					}
					interval = v
					break
				}
			}
		}
	}
	// 2. 读取 FilterSubscribeStrategy 策略开关与间隔（保留 subscribe_*_schedule=false 显式关闭兼容）
	if database != nil {
		if raw, ok, err := database.GetConfig(ctx, "FilterSubscribeStrategy"); err == nil && ok {
			if m, isMap := raw.(map[string]any); isMap {
				if strategyScheduleKey != "" {
					if enabled, has := m[strategyScheduleKey]; has {
						if b, valid := parseFlexBool(enabled); valid && !b {
							return true, true, 0
						}
					}
				}
				if strategyIntervalKey != "" {
					if iv, has := m[strategyIntervalKey]; has && iv != nil {
						if cfg, dis, v := parseFlexScheduleIntervalVal(iv); cfg {
							if dis {
								return true, true, 0
							}
							if !configured {
								configured = true
								interval = v
							}
						}
					}
				}
			}
		}
	}
	// 3. 兼容旧版 app.env 迁移吸收的 Env:SUBSCRIBE_SEARCH = false：
	//    当用户未显式配置 SUBSCRIBE_SEARCH_INTERVAL 或策略间隔时，尊重旧开关保持定时补搜关闭
	if !configured && database != nil && envKey == "SUBSCRIBE_SEARCH_INTERVAL" {
		for _, k := range []string{config.EnvConfigKeyPrefix + "SUBSCRIBE_SEARCH", "SUBSCRIBE_SEARCH"} {
			if raw, ok, err := database.GetConfig(ctx, k); err == nil && ok && raw != nil {
				if b, valid := parseFlexBool(raw); valid && !b {
					return true, true, 0
				}
			}
		}
	}
	// 4. 最后回退 cfgMgr 运行期配置（含 defaultRuntimeEnv 默认值与无 DB 单测场景）
	if !configured && cfgMgr != nil && envKey != "" {
		if raw, ok := cfgMgr.GetRuntimeEnv(ctx, envKey); ok && raw != nil {
			if cfg, dis, v := parseFlexScheduleIntervalVal(raw); cfg {
				configured = true
				if dis {
					return true, true, 0
				}
				interval = v
			}
		}
	}
	return configured, false, interval
}

// isSubscribeRSSDisabled 判断定时 RSS 巡检是否已被用户显式关闭。
func isSubscribeRSSDisabled(ctx context.Context, cfgMgr *config.Manager, database *db.DB) bool {
	_, disabled, _ := resolveBuiltinIntervalSetting(ctx, cfgMgr, database, "SUBSCRIBE_RSS_INTERVAL", "subscribe_rss_schedule", "subscribe_rss_interval")
	return disabled
}

// resolveSubscribeMode 解析当前生效的订阅刷新模式（"rss" 或 "spider"），复用 internal/config 统一解析优先级。
func resolveSubscribeMode(ctx context.Context, cfgMgr *config.Manager, database *db.DB) string {
	return config.ResolveSubscribeMode(ctx, cfgMgr, database)
}

// isSubscribeSearchDisabled 判断定时补搜是否已被用户显式关闭（间隔为 0 / off 或开关置 false）。
func isSubscribeSearchDisabled(ctx context.Context, cfgMgr *config.Manager, database *db.DB) bool {
	_, disabled, _ := resolveBuiltinIntervalSetting(ctx, cfgMgr, database, "SUBSCRIBE_SEARCH_INTERVAL", "subscribe_search_schedule", "subscribe_search_interval")
	return disabled
}

// ==================== 工作流 L4 Gateway 业务适配器 ====================

type workflowSearchGateway struct {
	searchChain *chain.SearchChain
	database    *db.DB
	siteChain   *chain.SiteChain
}

var _ workflow.SearchGateway = (*workflowSearchGateway)(nil)

func (g *workflowSearchGateway) resolveSites(ctx context.Context, sites []int64) []int64 {
	if len(sites) > 0 {
		return sites
	}
	return loadIndexerSiteIDsFromDB(ctx, g.database, g.siteChain)
}

func convertSearchItemsToWorkflowTorrents(items []indexer.SearchResultItem) []workflow.TorrentContext {
	out := make([]workflow.TorrentContext, 0, len(items))
	for _, it := range items {
		tor := it.Torrent
		out = append(out, workflow.TorrentContext{
			MetaInfo:       it.Parsed,
			MediaInfo:      it.Media,
			TorrentInfo:    &tor,
			FilterDecision: it.Decision,
		})
	}
	return out
}

func (g *workflowSearchGateway) SearchByTitle(ctx context.Context, title string, sites []int64) ([]workflow.TorrentContext, error) {
	if g.searchChain == nil {
		return nil, errors.New("站源搜索链未初始化")
	}
	targetSites := g.resolveSites(ctx, sites)
	items, err := g.searchChain.SearchStream(ctx, chain.SearchChainParams{
		Keywords:      []string{strings.TrimSpace(title)},
		SiteIDs:       targetSites,
		DisableFilter: true,
	}, nil)
	if err != nil {
		return nil, err
	}
	return convertSearchItemsToWorkflowTorrents(items), nil
}

func (g *workflowSearchGateway) SearchByMedia(ctx context.Context, media domain.MediaInfo, sites []int64) ([]workflow.TorrentContext, error) {
	if g.searchChain == nil {
		return nil, errors.New("站源搜索链未初始化")
	}
	targetSites := g.resolveSites(ctx, sites)
	m := media
	items, err := g.searchChain.SearchStream(ctx, chain.SearchChainParams{
		Media:         &m,
		MediaType:     m.Type,
		Season:        m.Season,
		SiteIDs:       targetSites,
		DisableFilter: true,
	}, nil)
	if err != nil {
		return nil, err
	}
	return convertSearchItemsToWorkflowTorrents(items), nil
}

type workflowRSSGateway struct {
	database *db.DB

	trMu       sync.Mutex
	directTr   *http.Transport
	envProxyTr *http.Transport
	proxyTr    *http.Transport
	proxyTrKey string
}

var _ workflow.RSSGateway = (*workflowRSSGateway)(nil)

func (g *workflowRSSGateway) transportFor(ctx context.Context, useProxy bool) *http.Transport {
	proxyStr := ""
	if useProxy {
		proxyStr = strings.TrimSpace(resolveProxyHostFromDB(ctx, g.database))
	}
	g.trMu.Lock()
	defer g.trMu.Unlock()

	if !useProxy {
		if g.directTr == nil {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.Proxy = nil
			tr.MaxIdleConnsPerHost = 16
			g.directTr = tr
		}
		return g.directTr
	}
	if proxyStr == "" {
		if ctx.Err() == nil && g.proxyTr != nil {
			g.proxyTr.CloseIdleConnections()
			g.proxyTr = nil
			g.proxyTrKey = ""
		}
		if g.envProxyTr == nil {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.Proxy = http.ProxyFromEnvironment
			tr.MaxIdleConnsPerHost = 16
			g.envProxyTr = tr
		}
		return g.envProxyTr
	}
	cand := proxyStr
	if !strings.Contains(cand, "://") {
		cand = "http://" + cand
	}
	if g.proxyTr != nil && g.proxyTrKey == cand {
		return g.proxyTr
	}
	pu, err := domain.ParseStrictProxyURL(cand)
	if err != nil || pu == nil {
		if g.proxyTr != nil {
			g.proxyTr.CloseIdleConnections()
		}
		if err == nil {
			err = domain.ErrInvalidProxyURL
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = func(*http.Request) (*url.URL, error) {
			return nil, err
		}
		tr.MaxIdleConnsPerHost = 16
		g.proxyTr = tr
		g.proxyTrKey = cand
		return tr
	}
	if g.proxyTr != nil {
		g.proxyTr.CloseIdleConnections()
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = http.ProxyURL(pu)
	tr.MaxIdleConnsPerHost = 16
	g.proxyTr = tr
	g.proxyTrKey = cand
	return tr
}

func (g *workflowRSSGateway) FetchRSS(ctx context.Context, req workflow.RSSRequest) ([]workflow.RSSItem, error) {
	rssURL := strings.TrimSpace(req.URL)
	if rssURL == "" {
		return nil, errors.New("RSS 地址为空")
	}
	timeout := time.Duration(req.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	cli := &http.Client{Timeout: timeout, Transport: g.transportFor(ctx, req.Proxy)}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, rssURL, nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	for k, v := range req.Headers {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			httpReq.Header.Set(k, v)
		}
	}
	resp, err := cli.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	torrents, err := indexer.ParseRSSStreamWithURL(io.LimitReader(resp.Body, 8<<20), nil, rssURL)
	if err != nil {
		return nil, err
	}
	out := make([]workflow.RSSItem, 0, len(torrents))
	for _, t := range torrents {
		var pubPtr *time.Time
		if dt, ok := workflow.ParseTorrentPubDate(t.PubDate); ok {
			dtCopy := dt
			pubPtr = &dtCopy
		}
		out = append(out, workflow.RSSItem{
			Title:       t.Title,
			Description: t.Description,
			Enclosure:   t.Enclosure,
			Link:        t.PageURL,
			Size:        t.Size,
			Labels:      append([]string(nil), t.Labels...),
			PubDate:     pubPtr,
		})
	}
	return out, nil
}

type workflowDownloadGateway struct {
	dlMgr      *downloader.MultiManager
	dlAdapter  *chain.DownloaderDispatcherAdapter
	bus        domain.EventPublisher
	recognizer domain.MediaRecognizer
}

var _ workflow.DownloadGateway = (*workflowDownloadGateway)(nil)

func (g *workflowDownloadGateway) DownloadSingle(ctx context.Context, req workflow.DownloadAddRequest) (string, error) {
	if g.dlAdapter == nil || req.Torrent.TorrentInfo == nil {
		return "", errors.New("下载分发服务不可用或种子为空")
	}
	sub := &chain.SubscribeRecord{
		Downloader: strings.TrimSpace(req.Downloader),
		SavePath:   strings.TrimSpace(req.SavePath),
	}
	if req.Torrent.MediaInfo != nil {
		m := req.Torrent.MediaInfo
		sub.Name = m.Title
		sub.Year = m.Year
		sub.Type = m.Type
		sub.TMDBID = m.TMDBID
		sub.Poster = m.PosterPath
		sub.Backdrop = m.BackdropPath
		if m.Season != nil && *m.Season > 0 {
			sub.Season = *m.Season
		}
	}
	if sub.Season <= 0 && req.Torrent.MetaInfo != nil && req.Torrent.MetaInfo.BeginSeason != nil && *req.Torrent.MetaInfo.BeginSeason > 0 {
		sub.Season = *req.Torrent.MetaInfo.BeginSeason
	}
	if sub.Season <= 0 && sub.Type == domain.MediaTypeTV {
		sub.Season = 1
	}
	dispatchCtx := ctx
	if req.OnlyLack && len(req.ExistingEpisodes) > 0 {
		completedSet := make(map[int]bool, len(req.ExistingEpisodes))
		for _, ep := range req.ExistingEpisodes {
			if ep > 0 {
				completedSet[ep] = true
			}
		}
		if len(completedSet) > 0 {
			dispatchCtx = chain.WithSubscribeDispatchMeta(ctx, chain.SubscribeDispatchMeta{
				CompletedSet: completedSet,
			})
		}
	}
	hash, err := g.dlAdapter.DispatchDownload(dispatchCtx, sub, *req.Torrent.TorrentInfo, "")
	if hash != "" && strings.TrimSpace(req.Labels) != "" && g.dlMgr != nil && (err == nil || errors.Is(err, chain.ErrTorrentAlreadyInDownloader)) {
		tags := downloader.NormalizeTags([]string{req.Labels})
		if len(tags) > 0 {
			dlName, _ := g.dlMgr.ResolveTarget(sub.Downloader, req.Torrent.TorrentInfo.SiteDownloader, req.Torrent.TorrentInfo.SitePublic)
			if drv, derr := g.dlMgr.Get(dlName); derr == nil && drv != nil {
				_ = drv.SetTorrentTags(ctx, []string{hash}, tags, true)
			}
		}
	}
	if err != nil {
		return "", err
	}
	// 新推送成功（非下载器已存在/拦截跳过）时广播 EventDownloadAdded，与订阅/Web 手动下载通知链路保持一致
	if hash != "" && g.bus != nil {
		g.publishWorkflowDownloadAdded(ctx, req, sub, hash)
	}
	return hash, nil
}

func (g *workflowDownloadGateway) publishWorkflowDownloadAdded(ctx context.Context, req workflow.DownloadAddRequest, sub *chain.SubscribeRecord, _ string) {
	tor := req.Torrent.TorrentInfo
	if tor == nil {
		return
	}
	media := req.Torrent.MediaInfo
	meta := req.Torrent.MetaInfo
	cleanTitle := strings.TrimSpace(tor.Title)
	mediaName := cleanTitle
	mediaYear := ""
	mediaType := ""
	categoryText := strings.TrimSpace(tor.Category)
	imgURL := ""
	tmdbID := 0
	doubanID := ""
	bangumiID := 0
	if media != nil {
		if t := strings.TrimSpace(media.Title); t != "" {
			mediaName = t
		}
		mediaYear = strings.TrimSpace(media.Year)
		mediaType = string(media.Type)
		if c := strings.TrimSpace(media.Category); c != "" {
			categoryText = c
		}
		imgURL = strings.TrimSpace(media.BackdropPath)
		if imgURL == "" {
			imgURL = strings.TrimSpace(media.PosterPath)
		}
		tmdbID = media.TMDBID
		doubanID = strings.TrimSpace(media.DoubanID)
		bangumiID = media.BangumiID
	} else if sub != nil {
		if t := strings.TrimSpace(sub.Name); t != "" {
			mediaName = t
		}
		mediaYear = strings.TrimSpace(sub.Year)
		mediaType = string(sub.Type)
		imgURL = strings.TrimSpace(sub.Backdrop)
		if imgURL == "" {
			imgURL = strings.TrimSpace(sub.Poster)
		}
		tmdbID = sub.TMDBID
	}
	titleYear := mediaName
	if mediaYear != "" && !strings.Contains(titleYear, mediaYear) {
		titleYear = fmt.Sprintf("%s (%s)", mediaName, mediaYear)
	}
	if meta == nil && g.recognizer != nil && cleanTitle != "" {
		if parsed, perr := g.recognizer.Parse(ctx, cleanTitle, tor.Description, nil, false); perr == nil {
			meta = parsed
		}
	}
	seasonFmt := ""
	if sub != nil && sub.Type == domain.MediaTypeTV && sub.Season > 0 {
		seasonFmt = fmt.Sprintf("S%02d", sub.Season)
	} else if meta != nil && meta.BeginSeason != nil && *meta.BeginSeason > 0 {
		seasonFmt = fmt.Sprintf("S%02d", *meta.BeginSeason)
	}
	dlEps := ""
	if meta != nil {
		if eps := extractEpisodesFromParsed(meta); len(eps) > 0 {
			dlEps = chain.FormatEpisodesRange(eps)
		}
	}
	seasonEp := strings.TrimSpace(seasonFmt + dlEps)
	resTerm := ""
	webSource := ""
	if meta != nil {
		var parts []string
		for _, p := range []string{meta.ResourcePix, meta.ResourceType, meta.VideoEncode, meta.AudioEncode} {
			if t := strings.TrimSpace(p); t != "" {
				parts = append(parts, t)
			}
		}
		resTerm = strings.Join(parts, " ")
		webSource = strings.TrimSpace(meta.WebSource)
	}
	hrText := ""
	if tor.HitAndRun {
		hrText = "是"
	}
	payload := map[string]any{
		"title_year":        titleYear,
		"type":              mediaType,
		"category":          categoryText,
		"season_fmt":        seasonFmt,
		"season_episode":    seasonEp,
		"download_episodes": dlEps,
		"site_name":         strings.TrimSpace(tor.SiteName),
		"webSource":         webSource,
		"resource_term":     resTerm,
		"size":              indexer.FormatTorrentSizeForDisplay(tor.Size),
		"original_name":     cleanTitle,
		"torrent_title":     cleanTitle,
		"page_url":          strings.TrimSpace(tor.PageURL),
		"description":       indexer.CleanTorrentDescriptionForDisplay(tor.Description, cleanTitle, mediaName),
		"seeders":           tor.Seeders,
		"volume_factor":     strings.TrimSpace(tor.Freeleech),
		"hit_and_run":       hrText,
		"labels":            strings.Join(tor.Labels, ", "),
		"pubdate":           indexer.NormalizeRSSPubDate(tor.PubDate),
		"freedate":          indexer.NormalizeRSSPubDate(tor.FreeDate),
		"image":             imgURL,
		"username":          "工作流",
	}
	if tmdbID > 0 {
		payload["tmdbid"] = tmdbID
	}
	if doubanID != "" {
		payload["doubanid"] = doubanID
	}
	if bangumiID > 0 {
		payload["bangumiid"] = bangumiID
	}
	g.bus.Publish(ctx, domain.EventDownloadAdded, payload)
}

func (g *workflowDownloadGateway) ListTorrents(ctx context.Context, hashes []string, downloaderName string) ([]workflow.DownloadTask, error) {
	if g.dlMgr == nil {
		return nil, errors.New("下载器管理器未初始化")
	}
	items, err := g.dlMgr.ListTorrents(ctx, strings.TrimSpace(downloaderName), downloader.ListFilter{Hashes: hashes})
	if err != nil {
		return nil, err
	}
	out := make([]workflow.DownloadTask, 0, len(items))
	for _, it := range items {
		dlPath := strings.TrimSpace(it.MappedContentPath)
		if dlPath == "" {
			dlPath = strings.TrimSpace(it.ContentPath)
		}
		if dlPath == "" {
			dlPath = strings.TrimSpace(it.MappedSavePath)
		}
		if dlPath == "" {
			dlPath = strings.TrimSpace(it.SavePath)
		}
		out = append(out, workflow.DownloadTask{
			DownloadID: it.Hash,
			Downloader: it.Downloader,
			Path:       dlPath,
			Title:      it.Name,
			Completed:  it.IsCompleted || it.Progress >= 100,
			Progress:   it.Progress,
		})
	}
	return out, nil
}

type workflowSubscribeGateway struct {
	subChain *chain.SubscribeChain
	subRepo  *chain.DBSubscribeRepository
}

var _ workflow.SubscribeGateway = (*workflowSubscribeGateway)(nil)

func (g *workflowSubscribeGateway) Exists(ctx context.Context, media domain.MediaInfo) (bool, error) {
	if g.subRepo == nil {
		return false, nil
	}
	subs, err := g.subRepo.ListAllSubscribes(ctx)
	if err != nil {
		return false, err
	}
	wantSeason := 0
	if media.Type == domain.MediaTypeTV {
		wantSeason = 1
		if media.Season != nil && *media.Season > 0 {
			wantSeason = *media.Season
		}
	}
	for _, sub := range subs {
		if sub == nil {
			continue
		}
		if media.TMDBID > 0 && sub.TMDBID == media.TMDBID {
			if media.Type != domain.MediaTypeTV || sub.Season == wantSeason || sub.Season == 0 {
				return true, nil
			}
		}
		if media.DoubanID != "" && sub.DoubanID == media.DoubanID {
			return true, nil
		}
		if media.BangumiID > 0 && sub.BangumiID == media.BangumiID {
			return true, nil
		}
		if media.Title != "" && strings.EqualFold(strings.TrimSpace(sub.Name), strings.TrimSpace(media.Title)) &&
			(media.Year == "" || sub.Year == media.Year) &&
			(media.Type == "" || sub.Type == media.Type) {
			if media.Type != domain.MediaTypeTV || sub.Season == wantSeason {
				return true, nil
			}
		}
	}
	return false, nil
}

func (g *workflowSubscribeGateway) Add(ctx context.Context, req workflow.SubscribeAddRequest) (*workflow.SubscribeItem, error) {
	if g.subChain == nil {
		return nil, errors.New("订阅链未初始化")
	}
	m := req.Media
	rec := &chain.SubscribeRecord{
		Name:          m.Title,
		Year:          m.Year,
		Type:          domain.NormalizeMediaType(string(m.Type)),
		TMDBID:        m.TMDBID,
		IMDBID:        m.IMDBID,
		DoubanID:      m.DoubanID,
		BangumiID:     m.BangumiID,
		Poster:        m.PosterPath,
		Backdrop:      m.BackdropPath,
		Description:   m.Overview,
		Vote:          m.VoteAverage,
		MediaCategory: m.Category,
		Username:      req.Username,
		State:         chain.SubscribeStateNew,
	}
	if m.Season != nil {
		rec.Season = *m.Season
	} else if rec.Type == domain.MediaTypeTV {
		rec.Season = 1
	}
	if strings.TrimSpace(m.EpisodeGroup) != "" {
		eg := strings.TrimSpace(m.EpisodeGroup)
		rec.EpisodeGroup = &eg
	}
	id, err := g.subChain.AddSubscribe(ctx, rec, true, false)
	if err != nil {
		return nil, err
	}
	return &workflow.SubscribeItem{
		ID:     id,
		Name:   rec.Name,
		Year:   rec.Year,
		Type:   rec.Type,
		Season: m.Season,
		TMDBID: rec.TMDBID,
		State:  rec.State,
	}, nil
}

type transferScraperAdapter struct {
	scraper  *metadata.LocalScraper
	database *db.DB
	logger   *slog.Logger
}

var _ chain.TransferMetadataScraper = (*transferScraperAdapter)(nil)

func loadScrapingSwitchesFromDB(ctx context.Context, database *db.DB) metadata.ScrapingSwitches {
	if database == nil {
		return metadata.DefaultScrapingSwitches()
	}
	if raw, ok, err := database.GetConfig(ctx, "ScrapingSwitchs"); err == nil && ok {
		return metadata.ParseScrapingSwitches(raw)
	}
	return metadata.DefaultScrapingSwitches()
}

func (a *transferScraperAdapter) ScrapeAfterTransfer(ctx context.Context, task chain.TransferTask, outcome *chain.TransferOutcome) error {
	if a == nil || a.scraper == nil || !outcome.MainMediaLanded() {
		return nil
	}
	targetPath := strings.TrimSpace(outcome.StrmPath)
	if targetPath == "" {
		destStor := strings.ToLower(strings.TrimSpace(outcome.DestStorage))
		if destStor == "" || destStor == "local" {
			targetPath = strings.TrimSpace(outcome.DestPath)
		}
	}
	if targetPath == "" || !filepath.IsAbs(targetPath) {
		return nil
	}
	if _, err := os.Stat(targetPath); err != nil {
		if a.logger != nil {
			a.logger.WarnContext(ctx, fmt.Sprintf("整理后刮削跳过：目标路径不可访问（%s）: %v", targetPath, err),
				"dest", targetPath,
				"dest_storage", outcome.DestStorage,
				"skipped", outcome.Skipped,
				"error", err.Error(),
			)
		}
		return nil
	}
	switches := loadScrapingSwitchesFromDB(ctx, a.database)
	if outcome.Skipped {
		// 目标已存在跳过整理时，仅以 missingOnly 语义补齐缺失 NFO/图片，严禁覆写既有文件
		switches = switches.WithoutOverwrite()
	}
	_, err := a.scraper.ScrapeLocalMedia(ctx, metadata.LocalScrapeRequest{
		DestPath:     targetPath,
		Media:        task.Media,
		Parsed:       task.Parsed,
		Season:       task.Season,
		HasSeason:    task.HasSeason,
		Episodes:     task.Episodes,
		EpisodeGroup: task.EpisodeGroup,
		Switches:     switches,
		Logger:       a.logger,
	})
	return err
}

type workflowMediaGateway struct {
	mediaChain   *chain.MediaChain
	metaAdapter  *chain.MetadataAggregatorAdapter
	metaAgg      *metadata.Aggregator
	database     *db.DB
	catMatcher   *metainfo.CategoryMatcher
	libChecker   *dbAndMediaServerLibraryChecker
	localScraper *metadata.LocalScraper
	logger       *slog.Logger
}

var _ workflow.MediaGateway = (*workflowMediaGateway)(nil)

func (g *workflowMediaGateway) RecognizeByMeta(ctx context.Context, meta *domain.ParsedMedia) (*domain.MediaInfo, error) {
	if g.metaAdapter == nil || meta == nil {
		return nil, nil
	}
	info, err := g.metaAdapter.RecognizeMedia(ctx, meta)
	if err == nil && info != nil && info.Category == "" && g.catMatcher != nil {
		info.Category = g.catMatcher.MatchMediaInfo(info)
	}
	return info, err
}

func (g *workflowMediaGateway) RecognizeByPath(ctx context.Context, filePath string) (*domain.ParsedMedia, *domain.MediaInfo, error) {
	if g.mediaChain == nil {
		return nil, nil, errors.New("媒体识别链未初始化")
	}
	return g.mediaChain.Recognize(ctx, filepath.Base(filePath), "", buildDirChainForFile(filePath, ""), true)
}

func (g *workflowMediaGateway) ScrapeMetadata(ctx context.Context, file workflow.FileItem, meta *domain.ParsedMedia, media *domain.MediaInfo) error {
	if g == nil || g.localScraper == nil || strings.TrimSpace(file.Path) == "" || media == nil {
		return nil
	}
	if storage := strings.ToLower(strings.TrimSpace(file.Storage)); storage != "" && storage != "local" {
		return nil
	}
	season := 0
	hasSeason := false
	epGroup := ""
	if meta != nil {
		if meta.BeginSeason != nil && *meta.BeginSeason >= 0 {
			season = *meta.BeginSeason
			hasSeason = true
		}
		epGroup = strings.TrimSpace(meta.EpisodeGroup)
	}
	switches := loadScrapingSwitchesFromDB(ctx, g.database)
	report, err := g.localScraper.ScrapeLocalMedia(ctx, metadata.LocalScrapeRequest{
		DestPath:     file.Path,
		Media:        media,
		Parsed:       meta,
		Season:       season,
		HasSeason:    hasSeason,
		Episodes:     extractEpisodesFromParsed(meta),
		EpisodeGroup: epGroup,
		Switches:     switches,
		Logger:       g.logger,
	})
	if err != nil {
		if g.logger != nil {
			g.logger.WarnContext(ctx, fmt.Sprintf("工作流刮削失败：%s: %v", filepath.Base(file.Path), err),
				"path", file.Path, "error", err.Error())
		}
		return err
	}
	if report != nil && len(report.Warnings) > 0 && g.logger != nil {
		g.logger.WarnContext(ctx, fmt.Sprintf("工作流刮削存在 %d 条告警：%s", len(report.Warnings), filepath.Base(file.Path)),
			"path", file.Path,
			"written", len(report.WrittenFiles),
			"skipped", len(report.SkippedFiles),
			"warnings", strings.Join(report.Warnings, "; "),
		)
	}
	return nil
}

func (g *workflowMediaGateway) MediaExists(ctx context.Context, media *domain.MediaInfo) (*workflow.ExistMediaInfo, error) {
	if media == nil {
		return &workflow.ExistMediaInfo{Exists: false}, nil
	}
	mtype := domain.NormalizeMediaType(string(media.Type))
	// 优先走实时 Emby/Jellyfin + mediaserveritem + 近期整理窗口联合查重，确保完整返回剧集 Seasons 映射
	if g.libChecker != nil {
		sub := &chain.SubscribeRecord{
			Type:   mtype,
			TMDBID: media.TMDBID,
			IMDBID: media.IMDBID,
			Name:   strings.TrimSpace(media.Title),
			Year:   strings.TrimSpace(media.Year),
		}
		pres, err := g.libChecker.CheckLibraryPresence(ctx, sub)
		if err != nil {
			return &workflow.ExistMediaInfo{Exists: false, QueryFailed: true}, err
		}
		if mtype == domain.MediaTypeMovie {
			return &workflow.ExistMediaInfo{Exists: pres.MovieExists}, nil
		}
		if len(pres.SeasonEpisodes) > 0 {
			return &workflow.ExistMediaInfo{
				Exists:  true,
				Seasons: pres.SeasonEpisodes,
			}, nil
		}
		return &workflow.ExistMediaInfo{Exists: false}, nil
	}
	if g.database == nil {
		return &workflow.ExistMediaInfo{Exists: false}, nil
	}
	// 无实时查重器时降级查本地 mediaserveritem 快照（同样解析 seasoninfo 填充 Seasons）
	dbPres, err := g.database.QueryMediaServerPresence(ctx, mtype, media.TMDBID, media.IMDBID, strings.TrimSpace(media.Title), strings.TrimSpace(media.Year))
	if err != nil {
		return &workflow.ExistMediaInfo{Exists: false, QueryFailed: true}, err
	}
	if mtype == domain.MediaTypeMovie {
		return &workflow.ExistMediaInfo{Exists: dbPres.MovieExists}, nil
	}
	if len(dbPres.SeasonEpisodes) > 0 {
		return &workflow.ExistMediaInfo{
			Exists:  true,
			Seasons: dbPres.SeasonEpisodes,
		}, nil
	}
	return &workflow.ExistMediaInfo{Exists: false}, nil
}

func (g *workflowMediaGateway) FetchRanking(ctx context.Context, apiPath string) ([]domain.MediaInfo, error) {
	cleaned := strings.TrimSpace(apiPath)
	if !strings.HasPrefix(cleaned, "/api/v1/") {
		cleaned = "/api/v1/" + strings.TrimLeft(cleaned, "/")
	}
	return g.fetchMediaByCatalogPath(ctx, cleaned)
}

func (g *workflowMediaGateway) FetchCustomAPI(ctx context.Context, safeAPIPath string) ([]domain.MediaInfo, error) {
	return g.fetchMediaByCatalogPath(ctx, safeAPIPath)
}

func (g *workflowMediaGateway) fetchMediaByCatalogPath(ctx context.Context, rawPath string) ([]domain.MediaInfo, error) {
	if g.metaAgg == nil {
		return nil, errors.New("元数据聚合器未初始化")
	}
	u, err := url.Parse(strings.TrimSpace(rawPath))
	if err != nil {
		return nil, err
	}
	p := strings.TrimLeft(u.Path, "/")
	p = strings.TrimPrefix(p, "api/v1/")
	isRecommend := strings.HasPrefix(p, "recommend/")
	source := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(p, "recommend/"), "discover/")))
	q := u.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	if page <= 0 {
		page = 1
	}
	year, _ := strconv.Atoi(q.Get("year"))
	req := metadata.DiscoverRequest{
		Page:         page,
		Category:     source,
		SortBy:       firstNonEmptyStr(q.Get("sort_by"), q.Get("sort")),
		Genre:        q.Get("with_genres"),
		Networks:     strings.TrimSpace(q.Get("with_networks")),
		Tags:         strings.TrimSpace(q.Get("tags")),
		Language:     q.Get("with_original_language"),
		Year:         year,
		DateGte:      firstNonEmptyStr(q.Get("date_gte"), q.Get("primary_release_date.gte"), q.Get("first_air_date.gte")),
		DateLte:      firstNonEmptyStr(q.Get("date_lte"), q.Get("primary_release_date.lte"), q.Get("first_air_date.lte")),
		VoteAvgGte:   strings.TrimSpace(q.Get("vote_average.gte")),
		VoteCountGte: firstNonEmptyStr(q.Get("vote_count.gte"), q.Get("vote_count")),
		AnimeSeason:  strings.TrimSpace(q.Get("season")),
	}
	switch {
	case strings.HasPrefix(source, "tmdb"):
		req.Sources = []string{metadata.SourceTMDB}
		if strings.Contains(source, "tv") {
			req.MediaType = domain.MediaTypeTV
		} else if strings.Contains(source, "movie") {
			req.MediaType = domain.MediaTypeMovie
		}
		if strings.Contains(source, "trending") {
			req.Category = "trending"
		} else if !isRecommend {
			req.Category = "discover"
		} else {
			req.Category = "popular"
		}
	case strings.HasPrefix(source, "douban"):
		req.Sources = []string{metadata.SourceDouban}
		if strings.Contains(source, "tv") {
			req.MediaType = domain.MediaTypeTV
		} else if strings.Contains(source, "movie") {
			req.MediaType = domain.MediaTypeMovie
		}
		switch source {
		case "douban_showing", "douban_movie_showing":
			req.MediaType = domain.MediaTypeMovie
			req.Category = "movie_showing"
		case "douban_movie_hot":
			req.MediaType = domain.MediaTypeMovie
			req.Category = "movie_hot"
		case "douban_tv_hot":
			req.MediaType = domain.MediaTypeTV
			req.Category = "tv_hot"
		case "douban_tv_animation":
			req.MediaType = domain.MediaTypeTV
			req.Category = "tv_animation"
		case "douban_movie_top250":
			req.MediaType = domain.MediaTypeMovie
			req.Category = "movie_top250"
		default:
			if !isRecommend {
				req.Category = "discover"
			} else {
				req.Category = "popular"
			}
		}
	case strings.HasPrefix(source, "bangumi"):
		req.Sources = []string{metadata.SourceBangumi}
		req.Category = "calendar"
	case strings.HasPrefix(source, "anilist"):
		req.Sources = []string{metadata.SourceAniList}
		req.Category = "trending"
	default:
		if source != "" {
			req.Sources = []string{source}
		}
	}
	var items []metadata.DiscoverItem
	if isRecommend {
		items, err = g.metaAgg.Recommend(ctx, req)
	} else {
		items, err = g.metaAgg.Discover(ctx, req)
	}
	if err != nil {
		return nil, err
	}
	out := make([]domain.MediaInfo, 0, len(items))
	for _, it := range items {
		out = append(out, it.ToMediaInfo())
	}
	return out, nil
}

type workflowStorageGateway struct {
	cloudClient    *cloud115.Client
	cloud139Client *cloud139.Client
	configDir      string
	dbPath         string
}

var _ workflow.StorageGateway = (*workflowStorageGateway)(nil)

func (g *workflowStorageGateway) pathGuardOpts(mustExist bool) domain.PathGuardOptions {
	var opts domain.PathGuardOptions
	opts.MustExist = mustExist
	if g != nil {
		if cfg := strings.TrimSpace(g.configDir); cfg != "" {
			opts.ProtectedDirs = []string{cfg}
		}
		if dbp := strings.TrimSpace(g.dbPath); dbp != "" {
			opts.ProtectedFiles = []string{dbp}
		}
	}
	return opts
}

func (g *workflowStorageGateway) validateLocalPath(rawPath string, mustExist bool) (string, error) {
	opts := g.pathGuardOpts(mustExist)
	clean, status, msg := domain.ValidateSafeLocalPath(rawPath, opts)
	if status != domain.PathStatusOK {
		return "", fmt.Errorf("工作流存储本地路径安全校验未通过(%s): %s", rawPath, msg)
	}
	return clean, nil
}

func (g *workflowStorageGateway) GetFileItem(ctx context.Context, storage, dirPath string) (*workflow.FileItem, error) {
	st := normalizeCloudStorageSlug(storage)
	if st == "" || st == "local" {
		cleanPath, guardErr := g.validateLocalPath(dirPath, true)
		if guardErr != nil {
			return nil, guardErr
		}
		info, err := os.Stat(cleanPath)
		if err != nil {
			return nil, err
		}
		typ := "file"
		if info.IsDir() {
			typ = "dir"
		}
		name := info.Name()
		ext := strings.TrimPrefix(filepath.Ext(name), ".")
		return &workflow.FileItem{
			Storage:   "local",
			Type:      typ,
			Path:      cleanPath,
			Name:      name,
			Basename:  strings.TrimSuffix(name, filepath.Ext(name)),
			Extension: ext,
			Size:      info.Size(),
		}, nil
	}
	if st == "u115" && g.cloudClient != nil {
		it, err := g.cloudClient.GetItemStrict(ctx, dirPath)
		if err != nil || it == nil {
			return nil, err
		}
		typ := "file"
		if it.IsDir {
			typ = "dir"
		}
		return &workflow.FileItem{
			Storage:   "u115",
			Type:      typ,
			Path:      it.Path,
			Name:      it.Name,
			Basename:  strings.TrimSuffix(it.Name, path.Ext(it.Name)),
			Extension: strings.TrimPrefix(it.Extension, "."),
			Size:      it.Size,
			FileID:    it.FileID,
			PickCode:  it.PickCode,
		}, nil
	}
	if st == "u139" && g.cloud139Client != nil {
		it, err := g.cloud139Client.GetItemStrict(ctx, dirPath)
		if err != nil || it == nil {
			return nil, err
		}
		typ := "file"
		if it.IsDir {
			typ = "dir"
		}
		return &workflow.FileItem{
			Storage:   "u139",
			Type:      typ,
			Path:      it.Path,
			Name:      it.Name,
			Basename:  strings.TrimSuffix(it.Name, path.Ext(it.Name)),
			Extension: strings.TrimPrefix(it.Extension, "."),
			Size:      it.Size,
			FileID:    it.FileID,
		}, nil
	}
	return nil, fmt.Errorf("不支持的存储域: %s", storage)
}

func (g *workflowStorageGateway) ListFiles(ctx context.Context, item workflow.FileItem, recursive bool) ([]workflow.FileItem, error) {
	st := normalizeCloudStorageSlug(item.Storage)
	if st == "" || st == "local" {
		cleanRoot, guardErr := g.validateLocalPath(item.Path, true)
		if guardErr != nil {
			return nil, guardErr
		}
		guardOpts := g.pathGuardOpts(false)
		var out []workflow.FileItem
		err := filepath.WalkDir(cleanRoot, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if p == cleanRoot {
				if chain.IsLocalBlurayDir(cleanRoot) {
					name := filepath.Base(cleanRoot)
					out = append(out, workflow.FileItem{
						Storage:   "local",
						Type:      "file",
						Path:      cleanRoot,
						Name:      name,
						Basename:  name,
						Extension: "bdmv",
						Size:      chain.CalcBlurayDirSize(cleanRoot),
					})
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if domain.IsBlockedSensitivePath(p, guardOpts) {
					return filepath.SkipDir
				}
				if chain.IsLocalBlurayDir(p) {
					if _, stCode, _ := domain.ValidateSafeLocalPath(p, guardOpts); stCode == domain.PathStatusOK {
						name := d.Name()
						out = append(out, workflow.FileItem{
							Storage:   "local",
							Type:      "file",
							Path:      p,
							Name:      name,
							Basename:  name,
							Extension: "bdmv",
							Size:      chain.CalcBlurayDirSize(p),
						})
					}
					return filepath.SkipDir
				}
				if strings.EqualFold(d.Name(), "BDMV") || strings.EqualFold(d.Name(), "CERTIFICATE") {
					return filepath.SkipDir
				}
				if !recursive {
					return filepath.SkipDir
				}
				return nil
			}
			if _, stCode, _ := domain.ValidateSafeLocalPath(p, guardOpts); stCode != domain.PathStatusOK {
				return nil
			}
			info, _ := d.Info()
			var sz int64
			if info != nil {
				sz = info.Size()
			}
			name := d.Name()
			out = append(out, workflow.FileItem{
				Storage:   "local",
				Type:      "file",
				Path:      p,
				Name:      name,
				Basename:  strings.TrimSuffix(name, filepath.Ext(name)),
				Extension: strings.TrimPrefix(filepath.Ext(name), "."),
				Size:      sz,
			})
			return nil
		})
		return out, err
	}
	if st == "u115" && g.cloudClient != nil {
		var out []workflow.FileItem
		var walkCloud func(cid, dirPath string, depth int) error
		walkCloud = func(cid, dirPath string, depth int) error {
			if depth > 8 || ctx.Err() != nil {
				return ctx.Err()
			}
			entries, err := g.cloudClient.ListDir(ctx, domain.QoSP1Transfer, cid, dirPath)
			if err != nil {
				return err
			}
			for _, e := range entries {
				if e.IsDir {
					if recursive {
						_ = walkCloud(e.FileID, e.Path, depth+1)
					}
					continue
				}
				out = append(out, workflow.FileItem{
					Storage:   "u115",
					Type:      "file",
					Path:      e.Path,
					Name:      e.Name,
					Basename:  strings.TrimSuffix(e.Name, path.Ext(e.Name)),
					Extension: strings.TrimPrefix(e.Extension, "."),
					Size:      e.Size,
					FileID:    e.FileID,
					PickCode:  e.PickCode,
				})
			}
			return nil
		}
		if err := walkCloud(item.FileID, item.Path, 0); err != nil {
			return nil, err
		}
		return out, nil
	}
	if st == "u139" && g.cloud139Client != nil {
		var out []workflow.FileItem
		var walk139 func(fid, dirPath string, depth int) error
		walk139 = func(fid, dirPath string, depth int) error {
			if depth > 8 || ctx.Err() != nil {
				return ctx.Err()
			}
			entries, err := g.cloud139Client.ListDir(ctx, fid, dirPath)
			if err != nil {
				return err
			}
			for _, e := range entries {
				if e.IsDir {
					if recursive {
						_ = walk139(e.FileID, e.Path, depth+1)
					}
					continue
				}
				out = append(out, workflow.FileItem{
					Storage:   "u139",
					Type:      "file",
					Path:      e.Path,
					Name:      e.Name,
					Basename:  strings.TrimSuffix(e.Name, path.Ext(e.Name)),
					Extension: strings.TrimPrefix(e.Extension, "."),
					Size:      e.Size,
					FileID:    e.FileID,
				})
			}
			return nil
		}
		if err := walk139(item.FileID, item.Path, 0); err != nil {
			return nil, err
		}
		return out, nil
	}
	return nil, fmt.Errorf("不支持的存储域: %s", item.Storage)
}

func (g *workflowStorageGateway) Exists(ctx context.Context, item workflow.FileItem) (bool, error) {
	st := normalizeCloudStorageSlug(item.Storage)
	if st == "" || st == "local" {
		cleanPath, guardErr := g.validateLocalPath(item.Path, false)
		if guardErr != nil {
			return false, guardErr
		}
		_, err := os.Stat(cleanPath)
		if err == nil {
			return true, nil
		}
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if st == "u115" && g.cloudClient != nil {
		it, err := g.cloudClient.GetItemStrict(ctx, item.Path)
		return err == nil && it != nil, nil
	}
	if st == "u139" && g.cloud139Client != nil {
		it, err := g.cloud139Client.GetItemStrict(ctx, item.Path)
		return err == nil && it != nil, nil
	}
	return false, nil
}

type workflowTransferGateway struct {
	database          *db.DB
	transferChain     *chain.TransferChain
	mediaChain        *chain.MediaChain
	recognizer        domain.MediaRecognizer
	catMatcher        *metainfo.CategoryMatcher
	renameHooks       domain.TransferRenameHookInvoker
	episodeRemapHooks domain.EpisodeRemapHookInvoker
	storageGW         workflow.StorageGateway
	defaultMediaRoot  string
	configDir         string
	dbPath            string
}

var (
	_ workflow.TransferGateway        = (*workflowTransferGateway)(nil)
	_ workflow.TransferOutcomeGateway = (*workflowTransferGateway)(nil)
)

func (g *workflowTransferGateway) pathGuardOpts(mustExist bool) domain.PathGuardOptions {
	var opts domain.PathGuardOptions
	opts.MustExist = mustExist
	if g != nil {
		if cfg := strings.TrimSpace(g.configDir); cfg != "" {
			opts.ProtectedDirs = []string{cfg}
		}
		if dbp := strings.TrimSpace(g.dbPath); dbp != "" {
			opts.ProtectedFiles = []string{dbp}
		}
	}
	return opts
}

func (g *workflowTransferGateway) IsTransferred(ctx context.Context, filePath, storage string) (bool, error) {
	if g.database == nil || strings.TrimSpace(filePath) == "" {
		return false, nil
	}
	st := normalizeCloudStorageSlug(storage)
	if st == "" || st == "local" {
		clean, status, msg := domain.ValidateSafeLocalPath(filePath, g.pathGuardOpts(false))
		if status != domain.PathStatusOK {
			return false, fmt.Errorf("工作流本地路径安全校验未通过(%s): %s", filePath, msg)
		}
		filePath = clean
	}
	var cnt int
	err := g.database.QueryRow(ctx, `SELECT COUNT(1) FROM transferhistory WHERE src = ? AND status = ?`, filePath, true).Scan(&cnt)
	if err != nil {
		return false, nil
	}
	return cnt > 0, nil
}

func (g *workflowTransferGateway) Transfer(ctx context.Context, item workflow.FileItem) error {
	_, err := g.TransferWithOutcomes(ctx, item)
	return err
}

func (g *workflowTransferGateway) TransferWithOutcomes(ctx context.Context, item workflow.FileItem) ([]workflow.FileItem, error) {
	if g.transferChain == nil || g.mediaChain == nil {
		return nil, errors.New("整理链未初始化")
	}
	srcStorage := normalizeCloudStorageSlug(item.Storage)
	if srcStorage == "" {
		srcStorage = "local"
	}
	if srcStorage == "local" {
		cleanSrc, status, msg := domain.ValidateSafeLocalPath(item.Path, g.pathGuardOpts(true))
		if status != domain.PathStatusOK {
			return nil, fmt.Errorf("工作流整理源路径安全校验未通过(%s): %s", item.Path, msg)
		}
		item.Path = cleanSrc
		excludeMatcher := chain.LoadTransferExcludeMatcher(ctx, g.database)
		// 若传入的是蓝光 BDMV 原盘内部子目录/流文件（如 BDMV/STREAM/00006.m2ts），先归位到原盘根目录防拆散
		if bdRoot, ok := chain.ResolveBlurayRootDir(cleanSrc); ok {
			cleanSrc = filepath.Clean(bdRoot)
			item.Path = cleanSrc
			item.Name = filepath.Base(cleanSrc)
			item.Type = "dir"
			item.Size = chain.CalcBlurayDirSize(cleanSrc)
		}
		// 本地普通目录（非 BDMV 原盘）自动递归展开正片视频，严禁把目录当成单个 .mkv 文件整理
		if st, serr := os.Stat(cleanSrc); serr == nil && st.IsDir() && !chain.IsLocalBlurayDir(cleanSrc) {
			found := chain.CollectLocalVideoFilesForMedia(cleanSrc, domain.MediaTypeUnknown)
			if len(found) == 0 {
				return nil, fmt.Errorf("工作流整理目录内未发现可整理的正片视频文件: %s", cleanSrc)
			}
			kept, excluded := excludeMatcher.FilterPaths(found, cleanSrc)
			if len(kept) == 0 && len(excluded) > 0 {
				return nil, nil
			}
			var (
				outcomes []workflow.FileItem
				firstErr error
			)
			for _, fp := range kept {
				subItem := workflow.FileItem{
					Storage: "local",
					Type:    "file",
					Path:    fp,
					Name:    filepath.Base(fp),
				}
				if chain.IsLocalBlurayDir(fp) {
					subItem.Type = "dir"
					subItem.Size = chain.CalcBlurayDirSize(fp)
				} else if fi, ferr := os.Stat(fp); ferr == nil && !fi.IsDir() {
					subItem.Size = fi.Size()
				}
				outItem, terr := g.transferSingleFileWithOutcome(ctx, subItem)
				if terr != nil {
					if firstErr == nil {
						firstErr = terr
					}
					continue
				}
				if outItem != nil {
					outcomes = append(outcomes, *outItem)
				}
			}
			return outcomes, firstErr
		}
		if matched, _ := excludeMatcher.Match(cleanSrc, filepath.Dir(cleanSrc)); matched {
			return nil, nil
		}
		outItem, terr := g.transferSingleFileWithOutcome(ctx, item)
		if terr != nil {
			return nil, terr
		}
		if outItem != nil {
			return []workflow.FileItem{*outItem}, nil
		}
		return nil, nil
	}

	// 云端存储（u115 / u139）：严格区分文件与文件夹，文件夹递归展开正片视频，无法确认类型时阻断
	isDir := strings.EqualFold(strings.TrimSpace(item.Type), "dir")
	hasVideoExt := chain.IsSupportedLocalVideoExt(path.Ext(strings.TrimSpace(item.Path)))
	if g.storageGW != nil && (isDir || !hasVideoExt || strings.TrimSpace(item.FileID) == "") {
		if meta, merr := g.storageGW.GetFileItem(ctx, srcStorage, item.Path); merr == nil && meta != nil {
			isDir = strings.EqualFold(strings.TrimSpace(meta.Type), "dir")
			if strings.TrimSpace(item.FileID) == "" {
				item.FileID = meta.FileID
			}
			if strings.TrimSpace(item.PickCode) == "" {
				item.PickCode = meta.PickCode
			}
			if item.Size <= 0 {
				item.Size = meta.Size
			}
		} else if isDir || !hasVideoExt {
			return nil, fmt.Errorf("工作流无法确认云端路径类型（可能是文件夹，已阻止按单文件整理）: %s", item.Path)
		}
	} else if isDir || !hasVideoExt {
		return nil, fmt.Errorf("工作流云端存储网关未就绪，无法展开目录（已阻止按单文件整理）: %s", item.Path)
	}
	if isDir {
		if g.storageGW == nil {
			return nil, fmt.Errorf("工作流云端存储网关未就绪，无法展开目录: %s", item.Path)
		}
		dirItem := item
		dirItem.Storage = srcStorage
		dirItem.Type = "dir"
		listed, lerr := g.storageGW.ListFiles(ctx, dirItem, true)
		if lerr != nil {
			return nil, fmt.Errorf("工作流扫描云端目录失败(%s): %w", item.Path, lerr)
		}
		rawPaths := make([]string, 0, len(listed))
		byPath := make(map[string]workflow.FileItem, len(listed))
		for _, child := range listed {
			if strings.EqualFold(strings.TrimSpace(child.Type), "dir") {
				continue
			}
			if !chain.IsSupportedLocalVideoExt(path.Ext(strings.TrimSpace(child.Path))) {
				continue
			}
			if _, dup := byPath[child.Path]; dup {
				continue
			}
			byPath[child.Path] = child
			rawPaths = append(rawPaths, child.Path)
		}
		kept := chain.FilterFeatureVideoFiles(rawPaths, item.Path)
		if len(kept) == 0 {
			return nil, fmt.Errorf("工作流云端目录内未发现可整理的正片视频文件: %s", item.Path)
		}
		excludeMatcher := chain.LoadTransferExcludeMatcher(ctx, g.database)
		kept, excluded := excludeMatcher.FilterPaths(kept, item.Path)
		if len(kept) == 0 && len(excluded) > 0 {
			return nil, nil
		}
		var (
			outcomes []workflow.FileItem
			firstErr error
		)
		for _, kp := range kept {
			child := byPath[kp]
			child.Storage = srcStorage
			child.Type = "file"
			outItem, terr := g.transferSingleFileWithOutcome(ctx, child)
			if terr != nil {
				if firstErr == nil {
					firstErr = terr
				}
				continue
			}
			if outItem != nil {
				outcomes = append(outcomes, *outItem)
			}
		}
		return outcomes, firstErr
	}
	excludeMatcher := chain.LoadTransferExcludeMatcher(ctx, g.database)
	if matched, _ := excludeMatcher.Match(item.Path, path.Dir(item.Path)); matched {
		return nil, nil
	}
	outItem, terr := g.transferSingleFileWithOutcome(ctx, item)
	if terr != nil {
		return nil, terr
	}
	if outItem != nil {
		return []workflow.FileItem{*outItem}, nil
	}
	return nil, nil
}

func (g *workflowTransferGateway) transferSingleFile(ctx context.Context, item workflow.FileItem) error {
	_, err := g.transferSingleFileWithOutcome(ctx, item)
	return err
}

func (g *workflowTransferGateway) transferSingleFileWithOutcome(ctx context.Context, item workflow.FileItem) (*workflow.FileItem, error) {
	srcStorage := normalizeCloudStorageSlug(item.Storage)
	if srcStorage == "" {
		srcStorage = "local"
	}
	isBlurayDir := srcStorage == "local" && chain.IsLocalBlurayDir(item.Path)
	parsed, media, err := g.mediaChain.Recognize(ctx, filepath.Base(item.Path), "", buildDirChainForFile(item.Path, ""), !isBlurayDir)
	if err != nil && media == nil {
		reason := fmt.Sprintf("工作流整理识别媒体失败：%v", err)
		g.transferChain.RecordBlockedFailure(ctx, chain.TransferTask{
			SrcStorage:      srcStorage,
			SrcPath:         item.Path,
			SrcRemoteFileID: item.FileID,
			SrcPickCode:     item.PickCode,
			DestStorage:     "local",
			Parsed:          parsed,
			FileSize:        item.Size,
		}, reason)
		return nil, err
	}
	if media == nil {
		reason := fmt.Sprintf("无法识别媒体信息: %s", item.Path)
		g.transferChain.RecordBlockedFailure(ctx, chain.TransferTask{
			SrcStorage:      srcStorage,
			SrcPath:         item.Path,
			SrcRemoteFileID: item.FileID,
			SrcPickCode:     item.PickCode,
			DestStorage:     "local",
			Parsed:          parsed,
			FileSize:        item.Size,
		}, reason)
		return nil, errors.New(reason)
	}
	if media.Category == "" && g.catMatcher != nil {
		media.Category = g.catMatcher.MatchMediaInfo(media)
	}
	wfRemapInvoker := g.episodeRemapHooks
	if wfRemapInvoker == nil && g.transferChain != nil {
		wfRemapInvoker = g.transferChain.EpisodeRemapHook()
	}
	if wfRemapInvoker != nil && parsed != nil {
		parsed, _ = chain.ApplyTransferEpisodeRemap(ctx, wfRemapInvoker, item.Path, "", parsed, media, 0, nil, strings.TrimSpace(parsed.EpisodeGroup))
	}
	dirPol := resolveDirectoryRuleForMediaSource(ctx, g.database, item.Path, media.Type, media.Category, g.defaultMediaRoot)
	rel, relErr := buildStandardMediaRelPathWithFlags(ctx, g.database, g.catMatcher, parsed, media, item.Path, dirPol.HasFolderFlags, dirPol.UseTypeFolder, dirPol.UseCatFolder, g.renameHooks)
	if relErr == nil && isBlurayDir {
		partHint := ""
		if parsed != nil {
			partHint = strings.TrimSpace(parsed.Part)
		}
		if bdRel, berr := chain.BuildBlurayTargetRelPath(rel, media.Type, partHint, 1, item.Path); berr == nil {
			rel = bdRel
		}
	}
	if relErr != nil {
		g.transferChain.RecordBlockedFailure(ctx, chain.TransferTask{
			SrcStorage:      srcStorage,
			SrcPath:         item.Path,
			SrcRemoteFileID: item.FileID,
			SrcPickCode:     item.PickCode,
			DestStorage:     dirPol.DestStorage,
			DestRoot:        dirPol.DestRoot,
			Mode:            dirPol.Mode,
			Media:           media,
			Parsed:          parsed,
			FileSize:        item.Size,
		}, fmt.Sprintf("工作流整理路径校验失败：%v", relErr))
		return nil, relErr
	}
	if dirPol.DestStorage == "" || strings.EqualFold(dirPol.DestStorage, "local") {
		dstGuard := g.pathGuardOpts(false)
		cleanDestRoot, rStatus, rMsg := domain.ValidateSafeLocalPath(dirPol.DestRoot, dstGuard)
		if rStatus != domain.PathStatusOK || domain.IsProtectedOrAncestorPath(cleanDestRoot, dstGuard) {
			if rMsg == "" {
				rMsg = "禁止将文件整理写入受保护的系统或配置目录"
			}
			return nil, fmt.Errorf("工作流整理目标目录安全校验未通过(%s): %s", dirPol.DestRoot, rMsg)
		}
		dirPol.DestRoot = cleanDestRoot
		finalLocalDest := filepath.Join(cleanDestRoot, filepath.FromSlash(rel.String()))
		if _, fStatus, fMsg := domain.ValidateSafeLocalPath(finalLocalDest, dstGuard); fStatus != domain.PathStatusOK || domain.IsProtectedOrAncestorPath(finalLocalDest, dstGuard) {
			if fMsg == "" {
				fMsg = "禁止将文件整理写入受保护的系统或配置目录"
			}
			return nil, fmt.Errorf("工作流整理目标文件路径安全校验未通过(%s): %s", finalLocalDest, fMsg)
		}
	}
	season := 0
	hasSeason := false
	epGroup := ""
	if parsed != nil {
		if parsed.BeginSeason != nil {
			season = *parsed.BeginSeason
			hasSeason = true
		}
		epGroup = strings.TrimSpace(parsed.EpisodeGroup)
	}
	wfTargetSlug := normalizeCloudStorageSlug(dirPol.DestStorage)
	mode := dirPol.Mode
	if isCloudStorageLabel(srcStorage) && isCloudStorageLabel(wfTargetSlug) && srcStorage == wfTargetSlug {
		mode = chain.TransferModeCloud115Move
	}
	if !isCloudStorageLabel(wfTargetSlug) {
		wfTargetSlug = "u115"
	}
	out, err := g.transferChain.Execute(ctx, chain.TransferTask{
		SrcStorage:      srcStorage,
		SrcPath:         item.Path,
		SrcRemoteFileID: item.FileID,
		SrcPickCode:     item.PickCode,
		DestStorage:     dirPol.DestStorage,
		DestRoot:        dirPol.DestRoot,
		StorageSlug:     wfTargetSlug,
		MediaRelPath:    rel,
		Mode:            mode,
		DeleteSource:    dirPol.DeleteSource,
		SourceRoot:      dirPol.SourceRoot,
		Scraping:        dirPol.Scraping,
		OverwriteMode:   dirPol.OverwriteMode,
		Media:           media,
		Parsed:          parsed,
		Season:          season,
		HasSeason:       hasSeason,
		Episodes:        extractEpisodesFromParsed(parsed),
		EpisodeGroup:    epGroup,
		FileSize:        item.Size,
		TransferSource:  "organize",
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, nil
	}
	if strmPath := strings.TrimSpace(out.StrmPath); strmPath != "" {
		return &workflow.FileItem{
			Storage: "local",
			Type:    "file",
			Path:    strmPath,
			Name:    filepath.Base(strmPath),
			Size:    item.Size,
		}, nil
	}
	if destPath := strings.TrimSpace(out.DestPath); destPath != "" {
		destStorage := firstNonEmptyStr(out.DestStorage, dirPol.DestStorage, "local")
		itemType := "file"
		if strings.EqualFold(destStorage, "local") {
			if st, serr := os.Stat(destPath); serr == nil && st.IsDir() {
				itemType = "dir"
			}
		}
		return &workflow.FileItem{
			Storage:  destStorage,
			Type:     itemType,
			Path:     destPath,
			Name:     filepath.Base(destPath),
			Size:     item.Size,
			FileID:   out.RemoteFileID,
			PickCode: out.PickCode,
		}, nil
	}
	return nil, nil
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func readRuntimeIntConfig(ctx context.Context, cfgMgr *config.Manager, key string, def int) int {
	if cfgMgr == nil {
		return def
	}
	raw, ok := cfgMgr.GetRuntimeEnv(ctx, key)
	if !ok || raw == nil {
		return def
	}
	switch v := raw.(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return def
}

func extractStringSlice(raw any) []string {
	switch v := raw.(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
		return out
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" {
			return nil
		}
		parts := strings.FieldsFunc(trimmed, func(r rune) bool {
			return r == ',' || r == ';' || r == '\n' || r == '\r'
		})
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if s := strings.TrimSpace(p); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func parseMediaServerPathMappings(raw any) []mediaserver.PathMapping {
	if raw == nil {
		return nil
	}
	var out []mediaserver.PathMapping
	switch v := raw.(type) {
	case []any:
		for _, item := range v {
			switch elem := item.(type) {
			case map[string]any:
				local := firstMapString(elem, "local_prefix", "local", "src", "from")
				remote := firstMapString(elem, "remote_prefix", "remote", "dst", "to")
				if local != "" && remote != "" {
					out = append(out, mediaserver.PathMapping{LocalPrefix: local, RemotePrefix: remote})
				}
			case []any:
				if len(elem) >= 2 {
					lStr, okL := elem[0].(string)
					rStr, okR := elem[1].(string)
					if okL && okR {
						local := strings.TrimSpace(lStr)
						remote := strings.TrimSpace(rStr)
						if local != "" && remote != "" {
							out = append(out, mediaserver.PathMapping{LocalPrefix: local, RemotePrefix: remote})
						}
					}
				}
			case string:
				if pm, ok := splitColonPathMapping(elem); ok {
					out = append(out, pm)
				}
			}
		}
	case map[string]any:
		for k, val := range v {
			if remote, ok := val.(string); ok && strings.TrimSpace(k) != "" && strings.TrimSpace(remote) != "" {
				out = append(out, mediaserver.PathMapping{
					LocalPrefix:  strings.TrimSpace(k),
					RemotePrefix: strings.TrimSpace(remote),
				})
			}
		}
	case string:
		for _, line := range strings.FieldsFunc(v, func(r rune) bool { return r == '\n' || r == '\r' || r == ';' }) {
			if pm, ok := splitColonPathMapping(line); ok {
				out = append(out, pm)
			}
		}
	}
	return out
}

func splitColonPathMapping(line string) (mediaserver.PathMapping, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return mediaserver.PathMapping{}, false
	}
	for _, sep := range []string{"=>", "->"} {
		if idx := strings.Index(trimmed, sep); idx > 0 {
			local := strings.TrimSpace(trimmed[:idx])
			remote := strings.TrimSpace(trimmed[idx+len(sep):])
			if local != "" && remote != "" {
				return mediaserver.PathMapping{LocalPrefix: local, RemotePrefix: remote}, true
			}
		}
	}
	// 匹配冒号分隔符时跳过 Windows 盘符前缀（如 C:\video:/media），避免误切盘符冒号
	searchStart := 0
	if len(trimmed) >= 2 && ((trimmed[0] >= 'A' && trimmed[0] <= 'Z') || (trimmed[0] >= 'a' && trimmed[0] <= 'z')) && trimmed[1] == ':' {
		searchStart = 2
	}
	if relIdx := strings.Index(trimmed[searchStart:], ":"); relIdx >= 0 {
		idx := searchStart + relIdx
		if idx > 0 {
			local := strings.TrimSpace(trimmed[:idx])
			remote := strings.TrimSpace(trimmed[idx+1:])
			if local != "" && remote != "" {
				return mediaserver.PathMapping{LocalPrefix: local, RemotePrefix: remote}, true
			}
		}
	}
	return mediaserver.PathMapping{}, false
}

func extractWebhookEventPayload(payload any) (mediaserver.WebhookEvent, bool) {
	switch v := payload.(type) {
	case mediaserver.WebhookEvent:
		return v, true
	case *mediaserver.WebhookEvent:
		if v != nil {
			return *v, true
		}
	}
	return mediaserver.WebhookEvent{}, false
}

func nonEmptyStrings(vals ...string) []string {
	var out []string
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func isValidAllowedStrmRoot(candidate, configDir, dbPath, defaultStrmRoot string) bool {
	trimmed := strings.TrimSpace(candidate)
	if trimmed == "" || strings.ContainsRune(trimmed, '\x00') || domain.HasDotDotSegment(trimmed) {
		return false
	}
	clean := filepath.Clean(trimmed)
	if !filepath.IsAbs(clean) || clean == "/" || clean == "." {
		return false
	}
	var allowedDefault []string
	if ds := strings.TrimSpace(defaultStrmRoot); ds != "" && !domain.HasDotDotSegment(ds) && filepath.IsAbs(filepath.Clean(ds)) {
		allowedDefault = []string{filepath.Clean(ds)}
	}
	opts := domain.PathGuardOptions{
		ProtectedDirs:   nonEmptyStrings(configDir),
		ProtectedFiles:  nonEmptyStrings(dbPath),
		AllowedSubtrees: allowedDefault,
	}
	validClean, status, _ := domain.ValidateSafeLocalPath(clean, opts)
	if status != domain.PathStatusOK {
		return false
	}
	return !domain.IsProtectedOrAncestorPath(validClean, opts)
}

func collectAllowedStrmRoots(ctx context.Context, database *db.DB, configDir, dbPath, defaultStrmRoot, defaultRedirectBaseURL string) []string {
	var roots []string
	seen := make(map[string]bool)
	add := func(cand string) {
		if !isValidAllowedStrmRoot(cand, configDir, dbPath, defaultStrmRoot) {
			return
		}
		clean := filepath.Clean(strings.TrimSpace(cand))
		if !seen[clean] {
			seen[clean] = true
			roots = append(roots, clean)
		}
	}
	add(defaultStrmRoot)
	if database != nil {
		rtCfg := api.LoadStrmRuntimeConfig(ctx, database, defaultStrmRoot, defaultRedirectBaseURL)
		add(rtCfg.StrmOutputDir)
		for _, mp := range rtCfg.EffectiveMappings {
			if mp.Enabled {
				add(mp.StrmDir)
			}
		}
	}
	return roots
}

func syncStrmPathGuardsAndDeletePolicy(
	ctx context.Context,
	database *db.DB,
	configDir, dbPath string,
	defaultStrmRoot, defaultRedirectBaseURL string,
	strmWriter *strm.Writer,
	webhookProc *mediaserver.WebhookProcessor,
) {
	allowedRoots := collectAllowedStrmRoots(ctx, database, configDir, dbPath, defaultStrmRoot, defaultRedirectBaseURL)
	if strmWriter != nil {
		strmWriter.SetPathGuard(allowedRoots, nonEmptyStrings(configDir), nonEmptyStrings(dbPath))
	}
	if webhookProc != nil && database != nil {
		pol := api.LoadSyncDeleteRuntimeConfig(ctx, database, defaultStrmRoot, defaultRedirectBaseURL).ToPolicy()
		pol.AllowedStrmRoots = allowedRoots
		webhookProc.SetSyncDeletePolicy(pol)
	}
}

// cleanupStrmSidecarsInRoots 在允许的 STRM 根目录边界内清理单条 .strm 对应的同 stem 伴生文件。
// includeSubtitles=true（auto_both/审批删云端）清理全套字幕+刮削资产；false（auto_strm）仅清刮削资产以保护外挂字幕。
func cleanupStrmSidecarsInRoots(primaryPath string, allowedRoots []string, includeSubtitles bool) int {
	if len(allowedRoots) == 0 || strings.TrimSpace(primaryPath) == "" {
		return 0
	}
	var sidecars []string
	if includeSubtitles {
		sidecars = chain.FindSiblingMediaSidecars(primaryPath, true)
	} else {
		sidecars = chain.FindSiblingScrapeAssets(primaryPath)
	}
	removed := 0
	for _, sc := range sidecars {
		validPath, err := domain.ValidatePathStrictlyUnderRoots(sc, allowedRoots...)
		if err != nil {
			continue
		}
		fi, lerr := os.Lstat(validPath)
		if lerr != nil || fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if rerr := os.Remove(validPath); rerr == nil {
			removed++
		}
	}
	return removed
}

// buildSyncDeleteExecutor 构建 Emby 同步删除执行回调（支持单条 STRM 与整季目录前缀批量清理，
// 云端优先删除以保留失败条目的 strm_record 支撑断点续删，对已不存在的云端/本地条目完全幂等，
// 并在安全清理后联动回收同 stem 伴生资产与孤立父目录）。
func buildSyncDeleteExecutor(
	database *db.DB,
	cloudClient *cloud115.Client,
	cloud139Client *cloud139.Client,
	strmWriter *strm.Writer,
	configDir, dbSQLitePath, defaultStrmRoot, defaultRedirectBaseURL string,
) mediaserver.DeleteActionCallback {
	return func(delCtx context.Context, rec *mediaserver.DeleteConfirmRecord, deleteCloud bool) error {
		// 执行删除前同步刷新 STRM 写入器允许根目录，消除配置刚落库或异步 EventConfigUpdated 尚未执行完毕时的路径守卫竞态
		latestRoots := collectAllowedStrmRoots(delCtx, database, configDir, dbSQLitePath, defaultStrmRoot, defaultRedirectBaseURL)
		if strmWriter != nil {
			strmWriter.SetPathGuard(latestRoots, nonEmptyStrings(configDir), nonEmptyStrings(dbSQLitePath))
		}
		// 若历史确认单（如整剧/整季目录或迁移后空壳目录）未写入 StrmPath，按最新路径映射与白名单根目录兜底解析
		effectiveStrmPath := strings.TrimSpace(rec.StrmPath)
		if effectiveStrmPath == "" && strings.TrimSpace(rec.ItemPath) != "" && len(latestRoots) > 0 {
			pol := api.LoadSyncDeleteRuntimeConfig(delCtx, database, defaultStrmRoot, defaultRedirectBaseURL).ToPolicy()
			mapped := mediaserver.MapEmbyPathToLocal(rec.ItemPath, pol.EmbyPathPrefix, pol.LocalStrmRoot)
			if validPath, boundErr := domain.ValidatePathStrictlyUnderRoots(mapped, latestRoots...); boundErr == nil {
				effectiveStrmPath = validPath
			}
		}
		// 支持单条 .strm 以及整季/整剧/电影目录前缀批量同步删除（多云路由：115 / 移动云盘）
		var targets []domain.StrmRecord
		if effectiveStrmPath != "" {
			if list, err := database.ListStrmByPathPrefix(delCtx, effectiveStrmPath); err == nil && len(list) > 0 {
				targets = list
			}
		}
		isCloudNotFoundErr := func(err error) bool {
			if err == nil {
				return false
			}
			if errors.Is(err, cloud115.ErrNotFound) || errors.Is(err, cloud139.ErrNotFound) {
				return true
			}
			low := strings.ToLower(err.Error())
			return strings.Contains(low, "code=430004") ||
				strings.Contains(low, "code=50003") ||
				strings.Contains(low, "code=990009") ||
				strings.Contains(low, "不存在") ||
				strings.Contains(low, "not found")
		}
		hasOtherActiveRemoteRef := func(storageSlug, remoteFileID, curStrmPath, curCloudPath string, batchSet map[string]bool) (bool, string, string) {
			fid := strings.TrimSpace(remoteFileID)
			if fid == "" || database == nil {
				return false, "", ""
			}
			slug := normalizeCloudStorageSlug(storageSlug)
			if slug == "" {
				slug = "u115"
			}
			recs, err := database.ListStrmsByRemoteFileID(delCtx, slug, fid)
			if err != nil || len(recs) == 0 {
				return false, "", ""
			}
			cleanCurStrm := ""
			if strings.TrimSpace(curStrmPath) != "" {
				cleanCurStrm = filepath.Clean(strings.TrimSpace(curStrmPath))
			}
			normCurCloud := normalizeAuditCloudPath(curCloudPath)
			for _, other := range recs {
				if strings.TrimSpace(other.ShareCode) != "" {
					continue
				}
				otherStrm := filepath.Clean(strings.TrimSpace(other.StrmPath))
				if otherStrm == "" || otherStrm == "." {
					continue
				}
				if cleanCurStrm != "" && otherStrm == cleanCurStrm {
					continue
				}
				if batchSet != nil && batchSet[otherStrm] {
					continue
				}
				otherCloud := normalizeAuditCloudPath(other.CloudPath)
				_, stErr := os.Stat(otherStrm)
				if (normCurCloud != "" && otherCloud != "" && otherCloud != normCurCloud) || stErr == nil {
					return true, otherStrm, other.CloudPath
				}
			}
			return false, "", ""
		}

		// Issue #182/#184 防线 1：云端删除统一 Fail-Closed 铁律（u115 与 u139 一致）：
		// 1. 强制要求非空 targetPath，严禁凭裸 remote_file_id 删除云端；
		// 2. 强制先按 targetPath 调用 GetItemStrict 核验云端当前真实节点；
		// 3. NotFound 时安全跳过云删（仅按路径匹配清理缓存，严禁按旧 fid 兜底盲删或误删新路径缓存）；
		// 4. 非 NotFound 错误（流控/超时/网络报错）严格 Fail-Closed 返回错误，彻底消灭穿透盲删；
		// 5. 命中节点时强制核验 IsDir 约束、FileID 身份一致与云端权威路径一致，拒绝误删替换文件或目录。
		deleteCloudTarget := func(storageSlug, targetPath, knownFileID string, allowDir bool) error {
			if delCtx.Err() != nil {
				return delCtx.Err()
			}
			slug := normalizeCloudStorageSlug(storageSlug)
			if slug == "" {
				slug = "u115"
			}
			fid := strings.TrimSpace(knownFileID)
			normTarget := normalizeAuditCloudPath(targetPath)
			if normTarget == "" || normTarget == "/" {
				return fmt.Errorf("sync_delete: 缺少合法云端目标路径(%q)，Fail-Closed 拒绝仅凭 file_id=%q 删除云端文件", targetPath, fid)
			}

			if slug == "u139" {
				if cloud139Client == nil {
					return nil
				}
				cItem, err := cloud139Client.GetItemStrict(delCtx, normTarget)
				if err != nil {
					if isCloudNotFoundErr(err) {
						if fid != "" {
							_ = database.DeleteCloudFileCacheIfPathMatches(delCtx, "u139", fid, normTarget)
						}
						return nil
					}
					return err
				}
				if cItem == nil {
					if fid != "" {
						_ = database.DeleteCloudFileCacheIfPathMatches(delCtx, "u139", fid, normTarget)
					}
					return nil
				}
				if !allowDir && cItem.IsDir {
					return fmt.Errorf("sync_delete: 移动云盘目标 %q 为目录，Fail-Closed 拒绝目录级云端删除", normTarget)
				}
				actualFID := strings.TrimSpace(cItem.FileID)
				if fid != "" && actualFID != "" && actualFID != fid {
					return fmt.Errorf("sync_delete: 移动云盘路径 %q 当前文件 ID(%s) 与旧记录(%s) 不一致（可能已被替换），已拒绝删除", normTarget, actualFID, fid)
				}
				if cItem.Path != "" && normalizeAuditCloudPath(cItem.Path) != normTarget {
					return fmt.Errorf("sync_delete: 移动云盘真实路径(%s) 与预期(%s) 不一致，已拒绝删除", cItem.Path, normTarget)
				}
				delID := actualFID
				if delID == "" {
					delID = fid
				}
				if delID == "" {
					return nil
				}
				if derr := cloud139Client.Trash(delCtx, []string{delID}, cItem.IsDir); derr != nil && !isCloudNotFoundErr(derr) {
					return derr
				}
				_ = database.DeleteCloudFileCacheIfPathMatches(delCtx, "u139", delID, normTarget)
				return nil
			}

			if cloudClient == nil {
				return nil
			}
			cItem, err := cloudClient.GetItemStrict(delCtx, normTarget)
			if err != nil {
				if isCloudNotFoundErr(err) {
					if fid != "" {
						_ = database.DeleteCloudFileCacheIfPathMatches(delCtx, "u115", fid, normTarget)
					}
					return nil
				}
				// 非 NotFound 错误严格 Fail-Closed 返回，绝不穿透到按旧 fid 盲删！
				return err
			}
			if cItem == nil {
				// 云端旧路径已确认不存在（已移走/重命名或上次中断前已删），幂等跳过云删并仅按路径匹配清理缓存
				if fid != "" {
					_ = database.DeleteCloudFileCacheIfPathMatches(delCtx, "u115", fid, normTarget)
				}
				return nil
			}
			if !allowDir && cItem.IsDir {
				return fmt.Errorf("sync_delete: 115 目标 %q 为目录，Fail-Closed 拒绝目录级云端删除", normTarget)
			}
			actualFID := strings.TrimSpace(cItem.FileID)
			if fid != "" && actualFID != "" && actualFID != fid {
				return fmt.Errorf("sync_delete: 115 路径 %q 当前文件 ID(%s) 与旧记录(%s) 不一致（可能已被替换），已拒绝删除", normTarget, actualFID, fid)
			}
			if cItem.Path != "" && normalizeAuditCloudPath(cItem.Path) != normTarget {
				return fmt.Errorf("sync_delete: 115 云端权威路径(%s) 与预期(%s) 不一致，已拒绝删除", cItem.Path, normTarget)
			}
			if derr := cloudClient.Delete(delCtx, *cItem); derr != nil && !isCloudNotFoundErr(derr) {
				return derr
			}
			delID := actualFID
			if delID == "" {
				delID = fid
			}
			if delID != "" {
				_ = database.DeleteCloudFileCacheIfPathMatches(delCtx, "u115", delID, normTarget)
			}
			return nil
		}
		safeRemoveStrmOnly := func(target string) error {
			if strings.TrimSpace(target) == "" {
				return nil
			}
			if err := strmWriter.SafeDeleteStrm(delCtx, target); err != nil {
				if os.IsNotExist(err) {
					if derr := database.DeleteStrmByPath(delCtx, target); derr != nil {
						return derr
					}
					return nil
				}
				return err
			}
			return nil
		}
		resolveFallbackStorage := func(strmPath, cloudPath string) string {
			if strmPath != "" {
				if r, _ := database.GetStrmByPath(delCtx, strmPath); r != nil {
					if s := normalizeCloudStorageSlug(r.StorageSlug); s != "" {
						return s
					}
				}
			}
			if cloudPath != "" {
				if c139, _ := database.GetCloudFileCacheByPath(delCtx, "u139", cloudPath); c139 != nil {
					return "u139"
				}
				if c115, _ := database.GetCloudFileCacheByPath(delCtx, "u115", cloudPath); c115 != nil {
					return "u115"
				}
				if _, _, mp, ok := strm.MatchMappingForCloudPath(cloudPath, api.LoadStrmRuntimeConfig(delCtx, database, defaultStrmRoot, defaultRedirectBaseURL).EffectiveMappings, strmWriter.Projector()); ok && mp != nil {
					if s := normalizeCloudStorageSlug(mp.StorageSlug); s != "" {
						return s
					}
				}
			}
			if cloud139Client != nil && cloud139Client.HasAuth() && (cloudClient == nil || (!cloudClient.HasOpenAPIChannel() && !cloudClient.HasCookieChannel())) {
				return "u139"
			}
			return "u115"
		}
		if len(targets) > 0 {
			var firstErr error
			seenCloud := make(map[string]bool)
			seenCleanupDir := make(map[string]bool)
			var dirsToCleanup []string
			batchStrmSet := make(map[string]bool, len(targets))
			for _, item := range targets {
				if sp := strings.TrimSpace(item.StrmPath); sp != "" {
					batchStrmSet[filepath.Clean(sp)] = true
				}
			}
			for _, item := range targets {
				if delCtx.Err() != nil {
					if firstErr == nil {
						firstErr = delCtx.Err()
					}
					break
				}
				// 当需要同步删云端时，先核验 DB 共享引用与云端权威路径再删云端，随后再删本地 STRM 与 strm_record：
				// - 若存在其他活跃 strm_record 指向同一 (storage_slug, remote_file_id)，硬拦截云端删除与缓存清理，仅安全清理旧本地 .strm 与旧记录；
				// - 若云端因限流或临时错误失败，保留对应 strm_record，重试时可精准断点续删，绝不遗留云端孤儿文件。
				if deleteCloud && item.CloudPath != "" {
					slug := normalizeCloudStorageSlug(item.StorageSlug)
					if slug == "" {
						slug = "u115"
					}
					if shared, activeStrm, activeCloud := hasOtherActiveRemoteRef(slug, item.RemoteFileID, item.StrmPath, item.CloudPath, batchStrmSet); shared {
						slog.WarnContext(delCtx, "同步删除拦截：同一云端 file_id 仍被其他有效 STRM 路径引用，已跳过云端删除仅清理旧本地记录",
							"reason", "shared_remote_file_id_protected",
							"storage", slug,
							"remote_file_id", item.RemoteFileID,
							"old_strm_path", item.StrmPath,
							"old_cloud_path", item.CloudPath,
							"active_strm_path", activeStrm,
							"active_cloud_path", activeCloud,
						)
					} else {
						key := slug + "|" + normalizeAuditCloudPath(item.CloudPath)
						if !seenCloud[key] {
							seenCloud[key] = true
							if derr := deleteCloudTarget(slug, item.CloudPath, item.RemoteFileID, false); derr != nil {
								if firstErr == nil {
									firstErr = derr
								}
								continue
							}
						}
					}
				}
				if item.StrmPath != "" {
					if sErr := safeRemoveStrmOnly(item.StrmPath); sErr != nil {
						if firstErr == nil {
							firstErr = sErr
						}
					} else {
						cleanupStrmSidecarsInRoots(item.StrmPath, latestRoots, deleteCloud)
						cleanDir := filepath.Dir(filepath.Clean(item.StrmPath))
						if cleanDir != "" && !seenCleanupDir[cleanDir] {
							seenCleanupDir[cleanDir] = true
							dirsToCleanup = append(dirsToCleanup, cleanDir)
						}
					}
				}
			}
			// 仅当整批目标均无失败时才执行目录级残余清理，避免误删因云端失败保留的待重试 .strm / strm_record
			if firstErr == nil && effectiveStrmPath != "" && !strings.HasSuffix(strings.ToLower(effectiveStrmPath), ".strm") {
				if dErr := safeRemoveStrmDirectoryInRoots(delCtx, strmWriter, effectiveStrmPath, latestRoots, deleteCloud); dErr != nil {
					firstErr = dErr
				}
				chain.CleanupOrphanLibraryParents(filepath.Dir(filepath.Clean(effectiveStrmPath)), latestRoots)
			}
			// CleanupOrphanLibraryParents 对含 .strm/视频文件的目录 Fail-Closed 保护，可安全对已删条目父目录执行级联回收
			sort.Slice(dirsToCleanup, func(i, j int) bool {
				return len(dirsToCleanup[i]) > len(dirsToCleanup[j])
			})
			for _, d := range dirsToCleanup {
				chain.CleanupOrphanLibraryParents(d, latestRoots)
			}
			return firstErr
		}
		// Issue #182/#184 防线 1：当 targets 为空时，严禁按目录级路径兜底盲删云端整目录！
		// 仅在明确指向单个 .strm 文件（或单文件记录无本地目录映射）时，允许走单文件 allowDir=false 云端校验删除。
		isDirFallback := effectiveStrmPath != "" && !strings.HasSuffix(strings.ToLower(effectiveStrmPath), ".strm")
		if deleteCloud && rec.CloudPath != "" && !isDirFallback {
			fallbackSlug := resolveFallbackStorage(effectiveStrmPath, rec.CloudPath)
			if derr := deleteCloudTarget(fallbackSlug, rec.CloudPath, "", false); derr != nil {
				return derr
			}
		}
		if effectiveStrmPath != "" {
			if strings.HasSuffix(strings.ToLower(effectiveStrmPath), ".strm") {
				if sErr := safeRemoveStrmOnly(effectiveStrmPath); sErr != nil {
					return sErr
				}
				cleanupStrmSidecarsInRoots(effectiveStrmPath, latestRoots, deleteCloud)
				chain.CleanupOrphanLibraryParents(filepath.Dir(filepath.Clean(effectiveStrmPath)), latestRoots)
			} else {
				if dErr := safeRemoveStrmDirectoryInRoots(delCtx, strmWriter, effectiveStrmPath, latestRoots, deleteCloud); dErr != nil {
					return dErr
				}
				chain.CleanupOrphanLibraryParents(filepath.Dir(filepath.Clean(effectiveStrmPath)), latestRoots)
			}
		}
		if effectiveStrmPath == "" && (!deleteCloud || rec.CloudPath == "") {
			return errors.New("目标路径未映射到允许的本地 STRM 根目录内，请先核对路径映射后再执行删除")
		}
		return nil
	}
}

// safeRemoveStrmDirectoryInRoots 在严格白名单 STRM 根目录内安全清理剧集/电影残余目录：
// - 目录本身已不存在（例如 Emby 删片时已先行清理或已迁移至其他分类）时幂等返回 nil；
// - 严禁删除 STRM 根目录本身，且若目录内存在真实本地视频文件（.mkv/.mp4/.iso/BDMV 等）则拒绝删除防误伤；
// - 清理目录内的 .strm（及 removeSubtitles=true 时的外挂字幕/音轨）后，委托 CleanupOrphanLibraryParents
//   安全清理刮削元数据、系统垃圾并向上级联回收孤立空目录（遇未知文件 Fail-Closed 保护不动）。
func safeRemoveStrmDirectoryInRoots(ctx context.Context, strmWriter *strm.Writer, dirPath string, allowedRoots []string, removeSubtitles bool) error {
	validDir, err := domain.ValidatePathStrictlyUnderRoots(dirPath, allowedRoots...)
	if err != nil {
		return errors.New("目标路径未映射到允许的本地 STRM 根目录内，请先核对路径映射后再执行删除")
	}
	for _, root := range allowedRoots {
		if filepath.Clean(root) == filepath.Clean(validDir) {
			return errors.New("拒绝直接删除 STRM 根目录本身")
		}
	}
	st, statErr := os.Lstat(validDir)
	if statErr != nil {
		if os.IsNotExist(statErr) {
			return nil
		}
		return statErr
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return errors.New("拒绝删除符号链接目录")
	}
	if !st.IsDir() {
		if strings.HasSuffix(strings.ToLower(validDir), ".strm") {
			if strmWriter != nil {
				if err := strmWriter.SafeDeleteStrm(ctx, validDir); err != nil && !os.IsNotExist(err) {
					return err
				}
			} else if err := os.Remove(validDir); err != nil && !os.IsNotExist(err) {
				return err
			}
			cleanupStrmSidecarsInRoots(validDir, allowedRoots, removeSubtitles)
			chain.CleanupOrphanLibraryParents(filepath.Dir(validDir), allowedRoots)
			return nil
		}
		return errors.New("目标路径不是允许删除的 STRM 文件或目录")
	}

	var strmFiles []string
	var subtitleFiles []string
	var protectedVideo string
	walkErr := filepath.WalkDir(validDir, func(p string, d os.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			lowDir := strings.ToLower(strings.TrimSpace(d.Name()))
			if lowDir == "bdmv" || lowDir == "video_ts" || chain.IsLocalBlurayDir(p) {
				protectedVideo = d.Name()
				return filepath.SkipAll
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext == ".strm" {
			strmFiles = append(strmFiles, p)
			return nil
		}
		if chain.IsSupportedLocalVideoExt(ext) || ext == ".webm" || ext == ".vob" || ext == ".m4v" || ext == ".mpg" || ext == ".mpeg" {
			protectedVideo = p
			return filepath.SkipAll
		}
		if removeSubtitles && chain.IsSupportedLocalCompanionExt(ext) {
			subtitleFiles = append(subtitleFiles, p)
		}
		return nil
	})
	if walkErr != nil {
		return walkErr
	}
	if protectedVideo != "" {
		return fmt.Errorf("目录内包含本地视频文件（%s），已拒绝自动删除", filepath.Base(protectedVideo))
	}
	for _, sf := range strmFiles {
		if strmWriter != nil {
			if err := strmWriter.SafeDeleteStrm(ctx, sf); err != nil && !os.IsNotExist(err) {
				return err
			}
		} else if err := os.Remove(sf); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for _, sub := range subtitleFiles {
		_ = os.Remove(sub)
	}
	// 委托统一媒体库孤立元数据与空目录级联回收原语（遇未知文件自动 Fail-Closed 停住不删）
	chain.CleanupOrphanLibraryParents(validDir, allowedRoots)
	return nil
}

type mediaServerSnapshotSyncer struct {
	msMgr    *mediaserver.Manager
	database *db.DB
	logger   *slog.Logger

	mu             sync.Mutex
	timer          *time.Timer
	timerGen       uint64
	running        bool
	pending        bool
	pendingDelay   time.Duration
	pendingMinWait time.Duration
	lastFinishedAt time.Time
	closed         bool
	stopCtx        context.Context
	stopFn         context.CancelFunc
	onSynced       func()
	wg             sync.WaitGroup
}

func (s *mediaServerSnapshotSyncer) SetOnSynced(fn func()) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onSynced = fn
	s.mu.Unlock()
}

func newMediaServerSnapshotSyncer(msMgr *mediaserver.Manager, database *db.DB, logger *slog.Logger) *mediaServerSnapshotSyncer {
	stopCtx, stopFn := context.WithCancel(context.Background())
	return &mediaServerSnapshotSyncer{
		msMgr:    msMgr,
		database: database,
		logger:   logger,
		stopCtx:  stopCtx,
		stopFn:   stopFn,
	}
}

func (s *mediaServerSnapshotSyncer) TriggerAsync(delay time.Duration) {
	s.TriggerAsyncThrottled(delay, 0)
}

func (s *mediaServerSnapshotSyncer) armTimerLocked(wait time.Duration) {
	if s.timer != nil {
		s.timer.Stop()
	}
	s.timerGen++
	gen := s.timerGen
	s.timer = time.AfterFunc(wait, func() {
		s.fireTimer(gen)
	})
}

func (s *mediaServerSnapshotSyncer) fireTimer(gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || gen != s.timerGen {
		return
	}
	s.timer = nil
	if s.running {
		s.pending = true
		s.pendingDelay = 0
		s.pendingMinWait = 0
		return
	}
	s.running = true
	s.wg.Add(1)
	go s.runWorker()
}

// TriggerAsyncThrottled 在防抖 delay 基础上叠加最小冷却间隔 minInterval，
// 防止多集连续入库触发背靠背全量媒体库同步；更紧急的立即触发（minInterval=0）优先级高于后台节流等待。
func (s *mediaServerSnapshotSyncer) TriggerAsyncThrottled(delay, minInterval time.Duration) {
	if s == nil || s.msMgr == nil || s.database == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if s.running {
		if !s.pending {
			s.pending = true
			s.pendingDelay = delay
			s.pendingMinWait = minInterval
		} else {
			if minInterval < s.pendingMinWait {
				s.pendingMinWait = minInterval
			}
			if delay < s.pendingDelay {
				s.pendingDelay = delay
			}
		}
		return
	}
	effDelay := delay
	if minInterval > 0 && !s.lastFinishedAt.IsZero() {
		if remain := minInterval - time.Since(s.lastFinishedAt); remain > effDelay {
			effDelay = remain
		}
	}
	if effDelay > 0 {
		s.armTimerLocked(effDelay)
		return
	}
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.timerGen++
	s.running = true
	s.wg.Add(1)
	go s.runWorker()
}

func (s *mediaServerSnapshotSyncer) runWorker() {
	defer s.wg.Done()
	for {
		if s.stopCtx.Err() != nil {
			s.mu.Lock()
			s.running = false
			s.pending = false
			s.pendingDelay = 0
			s.pendingMinWait = 0
			s.mu.Unlock()
			return
		}
		didSync := false
		if len(s.msMgr.ListClients()) > 0 {
			syncCtx, cancel := context.WithTimeout(s.stopCtx, 5*time.Minute)
			synced := syncAllMediaServersToDB(syncCtx, s.msMgr, s.database, s.logger)
			syncOK := synced > 0 && syncCtx.Err() == nil && s.stopCtx.Err() == nil
			cancel()
			didSync = syncOK
		}
		var onSynced func()
		s.mu.Lock()
		if didSync && !s.closed {
			s.lastFinishedAt = time.Now()
			onSynced = s.onSynced
		}
		if onSynced != nil {
			s.mu.Unlock()
			onSynced()
			s.mu.Lock()
		}
		if !s.pending || s.closed {
			s.running = false
			s.pending = false
			s.pendingDelay = 0
			s.pendingMinWait = 0
			s.mu.Unlock()
			return
		}
		wait := s.pendingDelay
		if s.pendingMinWait > wait {
			wait = s.pendingMinWait
		}
		s.pending = false
		s.pendingDelay = 0
		s.pendingMinWait = 0
		if wait > 0 {
			s.running = false
			s.armTimerLocked(wait)
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
	}
}

func (s *mediaServerSnapshotSyncer) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	s.stopFn()
	s.mu.Unlock()
	s.wg.Wait()
}

// siteStatFlusher 在内存中聚合站点成功/失败统计增量并按短周期单事务批量刷盘，
// 避免并发搜索与批量补搜在 SQLite 单写连接上触发高频同步写锁竞争。
type siteStatFlusher struct {
	database *db.DB
	interval time.Duration

	flushMu  sync.Mutex // 严格在 mu 之外获取，串行化刷盘与 Discard 防止旧批回写覆盖手动重置
	mu       sync.Mutex
	pending  map[string]*db.SiteStatisticDelta
	timer    *time.Timer
	timerGen uint64
	closed   bool
	wg       sync.WaitGroup
}

func newSiteStatFlusher(database *db.DB, interval time.Duration) *siteStatFlusher {
	if interval <= 0 {
		interval = 3 * time.Second
	}
	return &siteStatFlusher{
		database: database,
		interval: interval,
		pending:  make(map[string]*db.SiteStatisticDelta),
	}
}

func (f *siteStatFlusher) Record(dom string, ok bool, errMsg string) {
	if f == nil || f.database == nil {
		return
	}
	norm := strings.ToLower(strings.TrimSpace(dom))
	if norm == "" {
		return
	}
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	ent := f.pending[norm]
	if ent == nil {
		ent = &db.SiteStatisticDelta{Domain: norm}
		f.pending[norm] = ent
	}
	if ok {
		ent.SuccessDelta++
		ent.LastOK = true
		ent.LastErr = ""
	} else {
		ent.FailDelta++
		ent.LastOK = false
		if strings.TrimSpace(errMsg) != "" {
			ent.LastErr = strings.TrimSpace(errMsg)
		}
	}
	if f.timer == nil {
		f.timerGen++
		gen := f.timerGen
		f.timer = time.AfterFunc(f.interval, func() {
			f.fireTimer(gen)
		})
	}
	f.mu.Unlock()
}

func (f *siteStatFlusher) fireTimer(gen uint64) {
	f.mu.Lock()
	if f.closed || gen != f.timerGen {
		f.mu.Unlock()
		return
	}
	f.timer = nil
	f.wg.Add(1)
	f.mu.Unlock()

	defer f.wg.Done()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	f.Flush(ctx)
}

// Discard 在手动解除熔断或站点测试成功后丢弃内存缓冲中尚未刷盘的旧统计增量，并等待在途刷盘结束，避免旧失败回写覆盖重置状态。
func (f *siteStatFlusher) Discard(dom string) {
	if f == nil {
		return
	}
	norm := strings.ToLower(strings.TrimSpace(dom))
	f.flushMu.Lock()
	defer f.flushMu.Unlock()
	f.mu.Lock()
	if norm == "" {
		clear(f.pending)
	} else {
		delete(f.pending, norm)
	}
	f.mu.Unlock()
}

func (f *siteStatFlusher) Flush(ctx context.Context) {
	if f == nil || f.database == nil {
		return
	}
	f.flushMu.Lock()
	defer f.flushMu.Unlock()

	f.mu.Lock()
	if f.timer != nil {
		f.timer.Stop()
		f.timer = nil
	}
	f.timerGen++
	if len(f.pending) == 0 {
		f.mu.Unlock()
		return
	}
	batch := make([]db.SiteStatisticDelta, 0, len(f.pending))
	for _, d := range f.pending {
		batch = append(batch, *d)
	}
	f.pending = make(map[string]*db.SiteStatisticDelta)
	f.mu.Unlock()

	_ = f.database.BatchRecordSiteStatistics(ctx, batch)
}

func (f *siteStatFlusher) Close() {
	if f == nil {
		return
	}
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return
	}
	f.closed = true
	f.timerGen++
	if f.timer != nil {
		f.timer.Stop()
		f.timer = nil
	}
	f.mu.Unlock()
	f.wg.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	f.Flush(ctx)
}
