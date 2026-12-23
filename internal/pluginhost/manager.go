package pluginhost

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// 编译期断言：Manager 完整实现 L0 domain.PluginHostGateway 窄接口。
var _ domain.PluginHostGateway = (*Manager)(nil)

// 插件 UDS 调用分级超时与响应上限常量（替代原 http.Client 35s 一刀切硬超时）。
const (
	DefaultActionTimeout       = 60 * time.Second
	LongActionTimeout          = 10 * time.Minute
	DefaultCronTimeout         = 10 * time.Minute
	DefaultInternalCallTimeout = 30 * time.Second
	MaxActionResponseBytes     = 16 << 20
)

var (
	// ErrManagerClosed 标识插件宿主已经关停，拒绝新的启停/安装/重载/卸载操作（BUG-250）。
	ErrManagerClosed = errors.New("插件宿主已关闭")
	// ErrCronJobRunning 标识目标插件定时任务正在执行中，单飞跳过本次重入（BUG-256）。
	ErrCronJobRunning = errors.New("插件定时任务正在执行中，跳过重入")
)

func actionTimeoutFor(cleanAction string) time.Duration {
	a := strings.ToLower(strings.TrimSpace(cleanAction))
	switch {
	case a == "/run" || strings.HasPrefix(a, "/run/"),
		a == "/dry-run" || strings.HasPrefix(a, "/dry-run/"),
		strings.HasPrefix(a, "/workflow/"),
		a == "/scan" || strings.HasPrefix(a, "/scan/"),
		a == "/sync" || strings.HasPrefix(a, "/sync/"),
		a == "/backfill" || strings.HasPrefix(a, "/backfill/"),
		a == "/refresh" || strings.HasPrefix(a, "/refresh/"),
		a == "/execute" || strings.HasPrefix(a, "/execute/"),
		a == "/test" || strings.HasPrefix(a, "/test/"):
		return LongActionTimeout
	default:
		return DefaultActionTimeout
	}
}

func withDefaultTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline || d <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, d)
}

// PluginDetail 是面向管理端与前端工作台的完整插件运行状态视图（覆盖阶段 A/B/C/D 全量字段）。
type PluginDetail struct {
	domain.PluginInfo
	APIVersion         int                            `json:"api_version"`
	Runtime            string                         `json:"runtime"`
	Author             string                         `json:"author,omitempty"`
	AuthorURL          string                         `json:"author_url,omitempty"`
	Icon               string                         `json:"icon,omitempty"`
	Label              string                         `json:"label,omitempty"`
	Order              int                            `json:"order"`
	AuthLevel          int                            `json:"auth_level"`
	Enabled            bool                           `json:"enabled"`
	RenderMode         string                         `json:"render_mode"`
	ESMCSS             string                         `json:"esm_css,omitempty"`
	IframeEntry        string                         `json:"iframe_entry,omitempty"`
	MountProtocol      string                         `json:"mount_protocol,omitempty"`
	UIESMAuthorized    bool                           `json:"ui_esm_authorized"`
	UIESMBlocked       bool                           `json:"ui_esm_blocked,omitempty"`
	AssetsVersion      string                         `json:"assets_version,omitempty"`
	TrustLevel         string                         `json:"trust_level"` // official | verified | community
	Publisher          string                         `json:"publisher,omitempty"`
	RegistryID         string                         `json:"registry_id,omitempty"`
	GrantStatus        string                         `json:"grant_status"` // granted | pending_grant
	GrantedPermissions []string                       `json:"granted_permissions,omitempty"`
	PendingPermissions []string                       `json:"pending_permissions,omitempty"`
	MissingBinaries    []string                       `json:"missing_binaries,omitempty"`
	BackupVersions     []string                       `json:"backup_versions,omitempty"`
	CanRollback        bool                           `json:"can_rollback"`
	Backups            []PluginBackupInfo             `json:"backups,omitempty"`
	WorkflowRefs       []WorkflowReference            `json:"workflow_refs,omitempty"`
	HTTPProxy          pluginsdk.HTTPProxySpec        `json:"http_proxy"`
	Hooks              []string                       `json:"hooks,omitempty"`
	Events             []string                       `json:"events,omitempty"`
	Exports            []string                       `json:"exports,omitempty"`
	WorkflowActions    []pluginsdk.WorkflowActionSpec `json:"workflow_actions,omitempty"`
	MCPTools           []pluginsdk.MCPToolSpec        `json:"mcp_tools,omitempty"`
	SidebarNav         []pluginsdk.SidebarNavItem     `json:"sidebar_nav,omitempty"`
	CronJobs           []pluginsdk.CronJobSpec        `json:"cron_jobs,omitempty"`
	ConsecutiveCrashes int                            `json:"consecutive_crashes"`
	LastError          string                         `json:"last_error,omitempty"`
}

// RegisteredWorkflowAction 描述插件注册给 L3 工作流引擎的自定义节点（类型名：plugin.<ID>.<ActionID>）。
type RegisteredWorkflowAction struct {
	Type       string                       `json:"type"` // plugin.<PluginID>.<ActionID>
	PluginID   string                       `json:"plugin_id"`
	PluginName string                       `json:"plugin_name"`
	Running    bool                         `json:"running"`
	Enabled    bool                         `json:"enabled"`
	Spec       pluginsdk.WorkflowActionSpec `json:"spec"`
}

// RegisteredMCPTool 描述插件注册给 L4 MCP Server 的动态工具（名称：plugin_<id>_<tool>，≤64 字符）。
type RegisteredMCPTool struct {
	FullName       string                `json:"full_name"` // plugin_<id>_<tool>
	PluginID       string                `json:"plugin_id"`
	PluginName     string                `json:"plugin_name"`
	Running        bool                  `json:"running"`
	Enabled        bool                  `json:"enabled"`
	ReadOnly       bool                  `json:"read_only"`
	AllowedForUser bool                  `json:"allowed_for_user"` // 仅当 read_only=true 且插件权限已授权时为 true
	Spec           pluginsdk.MCPToolSpec `json:"spec"`
}

// SidebarNavEntry 是聚合后提供给前端主界面的侧栏插件入口。
type SidebarNavEntry struct {
	PluginID string `json:"plugin_id"`
	pluginsdk.SidebarNavItem
}

// ActionContext 携带发起插件动作的当前操作者、角色、跨插件调用方与链路追踪信息。
type ActionContext struct {
	Actor        string
	Role         string // admin | user | plugin
	IsSuperuser  bool
	TraceID      string
	CallerPlugin string
	CallDepth    int
}

type actionContextKey struct{}

// WithActionContext 在 ctx 中附带当前操作者身份（供 L4 API 路由与跨插件 RPC 调用 InvokeAction 时透传）。
func WithActionContext(ctx context.Context, ac ActionContext) context.Context {
	return context.WithValue(ctx, actionContextKey{}, ac)
}

func actionContextFrom(ctx context.Context) ActionContext {
	if ctx == nil {
		return ActionContext{}
	}
	if v, ok := ctx.Value(actionContextKey{}).(ActionContext); ok {
		return v
	}
	return ActionContext{}
}

// Manager 是 Go 外挂插件宿主内核，管理插件发现、授权快照、孤儿回收、子进程与内存看门狗、透明代理、
// /host/v1/* 海拉鲁级能力桥、L1 事件扇出与去中心化源分发引擎。
type Manager struct {
	cfg             Config
	caps            Capabilities
	memStore        *memoryKVConfigStore
	registryCacheMu sync.Mutex
	runDir          string
	pidDir          string
	hostSocketPath  string
	hostListener    net.Listener
	hostServer      *http.Server
	proxySignKey    []byte

	mu                sync.RWMutex
	plugins           map[string]*managedPlugin // key: canonical Manifest.ID
	namespaceOwners   map[string]string         // key: lower(storage_namespace) -> canonical plugin ID（BUG-245）
	tokenIndex        map[string]*managedPlugin // key: active scoped token
	installLocks      map[string]*sync.Mutex    // key: canonical plugin ID 或 cfg:<ns>
	opLocks           map[string]*sync.Mutex    // key: lower(pluginID) 每插件生命周期互斥锁（BUG-212/249）
	inFlightInstalls  map[string]struct{}       // key: lower(pluginID) 单飞安装标记（冲突返回 409）
	lifecycleListener func(pluginID, event string)
	closed            bool
	shutdownDone      chan struct{}
	inFlightOps       sync.WaitGroup // 追踪在途生命周期操作，供 Shutdown 同步收尾（BUG-250）

	eventSeq      atomic.Uint64
	eventBusUnsub func()

	cronCancel       context.CancelFunc
	cronDone         chan struct{}
	cronTickInterval time.Duration // 默认 30s，测试可覆写
	cronInFlightMu   sync.Mutex
	cronInFlightSeq  uint64
	cronInFlight     map[string]cronFlightEntry // key: lower(pluginID)+":"+jobID 单飞表（BUG-256 / LOOP1-06）

	safetySnapshots *transferSafetySnapshotStore

	httpClientMu       sync.Mutex
	cachedHTTPClient   *http.Client
	cachedHTTPTrans    *http.Transport
	cachedHTTPProxyKey string
}

// NewManager 创建插件宿主，启动宿主侧 /host/v1/* UDS 能力桥，回收上次残留孤儿进程组并清理过期临时文件。
func NewManager(cfg Config, caps Capabilities) (*Manager, error) {
	cfg.applyDefaults()
	runDir, pidDir, err := prepareRunAndPIDDirs(cfg.RunDir, cfg.PluginsDir)
	if err != nil {
		return nil, err
	}

	signKey := cfg.ProxySignSecret
	if len(signKey) == 0 {
		signKey = make([]byte, 32)
		if _, rErr := rand.Read(signKey); rErr != nil {
			return nil, fmt.Errorf("生成代理签名密钥失败: %w", rErr)
		}
	}

	m := &Manager{
		cfg:              cfg,
		caps:             caps,
		memStore:         newMemoryKVConfigStore(),
		runDir:           runDir,
		pidDir:           pidDir,
		proxySignKey:     signKey,
		plugins:          make(map[string]*managedPlugin),
		namespaceOwners:  make(map[string]string),
		tokenIndex:       make(map[string]*managedPlugin),
		installLocks:     make(map[string]*sync.Mutex),
		opLocks:          make(map[string]*sync.Mutex),
		inFlightInstalls: make(map[string]struct{}),
		cronTickInterval: 30 * time.Second,
		cronInFlight:     make(map[string]cronFlightEntry),
		safetySnapshots:  newTransferSafetySnapshotStore(),
	}

	// A5 启动时安全回收前次崩溃残留的孤儿插件进程组
	ReapOrphanProcesses(m.pidDir, m.logHost)

	// B3 启动时清理 24 小时前的插件临时文件
	if cfgDir := m.configDir(); cfgDir != "" {
		cleanupStaleTempFiles(filepath.Join(cfgDir, "plugin_tmp"), 24*time.Hour)
	}

	m.hostSocketPath = filepath.Join(runDir, "host.sock")
	_ = os.Remove(m.hostSocketPath)
	ln, err := net.Listen("unix", m.hostSocketPath)
	if err != nil {
		return nil, fmt.Errorf("监听宿主插件能力桥 Socket 失败 (%s): %w", m.hostSocketPath, err)
	}
	_ = os.Chmod(m.hostSocketPath, 0o600)
	m.hostListener = ln
	m.hostServer = &http.Server{
		Handler:           m.buildHostBridgeHandler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		_ = m.hostServer.Serve(ln)
	}()

	// B1 自动订阅 L1 EventBus 并按白名单有界队列扇出到插件
	bus := caps.EventBus
	if bus == nil && caps.Events != nil {
		if eb, ok := caps.Events.(domain.EventBus); ok {
			bus = eb
		}
	}
	if bus != nil {
		m.eventBusUnsub = m.BindEventBus(bus)
	}

	if cfg.EnableInternalCron {
		cronCtx, cancel := context.WithCancel(context.Background())
		m.cronCancel = cancel
		m.cronDone = make(chan struct{})
		go m.runCronLoop(cronCtx)
	}

	return m, nil
}

// SetLifecycleListener 注册插件生命周期事件回调（供 L4 MCP Server 在插件启停/安装/授权变更时推送 tools/list_changed）。
func (m *Manager) SetLifecycleListener(fn func(pluginID, event string)) {
	m.mu.Lock()
	m.lifecycleListener = fn
	m.mu.Unlock()
}

func (m *Manager) notifyLifecycle(pluginID, event string) {
	m.mu.RLock()
	fn := m.lifecycleListener
	m.mu.RUnlock()
	if fn != nil {
		fn(pluginID, event)
	}
}

// PIDDir 返回当前宿主存放孤儿回收 pidfile 的目录路径。
func (m *Manager) PIDDir() string {
	return m.pidDir
}

func (m *Manager) configDir() string {
	if strings.TrimSpace(m.cfg.ConfigDir) != "" {
		return m.cfg.ConfigDir
	}
	if strings.TrimSpace(m.cfg.PluginsDir) != "" {
		return filepath.Dir(m.cfg.PluginsDir)
	}
	return m.runDir
}

func (m *Manager) pluginInstallLock(pluginID string) *sync.Mutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	if lk, ok := m.installLocks[pluginID]; ok {
		return lk
	}
	lk := &sync.Mutex{}
	m.installLocks[pluginID] = lk
	return lk
}

// pluginOpLock 返回单个插件专属的生命周期串行互斥锁（大小写归一化，绝不持有 Manager.mu 跨网络或阻塞操作）。
func (m *Manager) pluginOpLock(pluginID string) *sync.Mutex {
	key := strings.ToLower(strings.TrimSpace(pluginID))
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.opLocks == nil {
		m.opLocks = make(map[string]*sync.Mutex)
	}
	if lk, ok := m.opLocks[key]; ok {
		return lk
	}
	lk := &sync.Mutex{}
	m.opLocks[key] = lk
	return lk
}

func (m *Manager) isClosed() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.closed
}

// beginLifecycleOp 在 Manager.mu 读锁内原子检查 closed 并登记在途操作，保证与 Shutdown 的 closed=true 严格互斥。
func (m *Manager) beginLifecycleOp() error {
	m.mu.RLock()
	if m.closed {
		m.mu.RUnlock()
		return ErrManagerClosed
	}
	m.inFlightOps.Add(1)
	m.mu.RUnlock()
	return nil
}

func (m *Manager) endLifecycleOp() {
	m.inFlightOps.Done()
}

func (m *Manager) cancelPluginStarting(mp *managedPlugin) {
	if mp == nil {
		return
	}
	mp.mu.Lock()
	mp.wantRunning = false
	mp.launchAborted = true
	cancel := mp.launchCancel
	mp.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func normalizeNamespaceKey(ns string) string {
	return strings.ToLower(strings.TrimSpace(ns))
}

func (m *Manager) checkNamespaceConflictLocked(pluginID, ns string) error {
	nsKey := normalizeNamespaceKey(ns)
	if nsKey == "" {
		return fmt.Errorf("插件 %s 声明了空的 storage_namespace", pluginID)
	}
	if owner, exists := m.namespaceOwners[nsKey]; exists && !strings.EqualFold(owner, pluginID) {
		return fmt.Errorf("storage_namespace %q 已被插件 %s 占用，拒绝插件 %s 复用", ns, owner, pluginID)
	}
	for id, existing := range m.plugins {
		if strings.EqualFold(id, pluginID) {
			continue
		}
		if normalizeNamespaceKey(existing.getManifest().StorageNamespace) == nsKey {
			return fmt.Errorf("storage_namespace %q 已被插件 %s 占用，拒绝插件 %s 复用", ns, id, pluginID)
		}
	}
	return nil
}

func (m *Manager) checkNamespaceConflict(pluginID, ns string) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.checkNamespaceConflictLocked(pluginID, ns)
}

func (m *Manager) claimNamespaceLocked(pluginID, ns string) error {
	if err := m.checkNamespaceConflictLocked(pluginID, ns); err != nil {
		return err
	}
	if m.namespaceOwners == nil {
		m.namespaceOwners = make(map[string]string)
	}
	nsKey := normalizeNamespaceKey(ns)
	for k, owner := range m.namespaceOwners {
		if strings.EqualFold(owner, pluginID) && k != nsKey {
			delete(m.namespaceOwners, k)
		}
	}
	m.namespaceOwners[nsKey] = pluginID
	return nil
}

func (m *Manager) releaseNamespaceLocked(pluginID string) {
	for k, owner := range m.namespaceOwners {
		if strings.EqualFold(owner, pluginID) {
			delete(m.namespaceOwners, k)
		}
	}
}

func (m *Manager) isNamespaceOwnedBy(ns, pluginID string) bool {
	nsKey := normalizeNamespaceKey(ns)
	if nsKey == "" || strings.TrimSpace(pluginID) == "" {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	owner, ok := m.namespaceOwners[nsKey]
	return ok && strings.EqualFold(owner, pluginID)
}

func normalizeInstallFlightKey(pluginID string) string {
	return strings.ToLower(strings.TrimSpace(pluginID))
}

func (m *Manager) tryAcquireInstallFlight(pluginID string) (string, bool) {
	key := normalizeInstallFlightKey(pluginID)
	if key == "" {
		return "", true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.inFlightInstalls == nil {
		m.inFlightInstalls = make(map[string]struct{})
	}
	if _, busy := m.inFlightInstalls[key]; busy {
		return key, false
	}
	m.inFlightInstalls[key] = struct{}{}
	return key, true
}

func (m *Manager) releaseInstallFlight(key string) {
	if key == "" {
		return
	}
	m.mu.Lock()
	delete(m.inFlightInstalls, key)
	m.mu.Unlock()
}

// prepareRunAndPIDDirs 确保 UDS Socket 目录符合 macOS 104 字节上限，同时让 pids 目录保持跨重启确定性以便孤儿回收。
func prepareRunAndPIDDirs(preferredRunDir, pluginsDir string) (runDir, pidDir string, err error) {
	pref := strings.TrimSpace(preferredRunDir)
	if pref != "" {
		pidDir = filepath.Join(pref, "pids")
		if len(pref) <= 64 {
			runDir = pref
		} else {
			h := sha256.Sum256([]byte(pref))
			runDir = filepath.Join("/tmp", "mp-ph-"+hex.EncodeToString(h[:6]))
		}
	} else {
		h := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%d", pluginsDir, os.Getpid(), time.Now().UnixNano())))
		runDir = filepath.Join("/tmp", "mp-ph-"+hex.EncodeToString(h[:6]))
		if strings.TrimSpace(pluginsDir) != "" {
			pidDir = filepath.Join(filepath.Dir(pluginsDir), "run", "plugin_pids")
		} else {
			pidDir = filepath.Join(runDir, "pids")
		}
	}
	if err = os.MkdirAll(runDir, 0o700); err != nil {
		return "", "", fmt.Errorf("创建插件运行时 Socket 目录失败 (%s): %w", runDir, err)
	}
	if err = os.MkdirAll(pidDir, 0o700); err != nil {
		return "", "", fmt.Errorf("创建插件 PID 目录失败 (%s): %w", pidDir, err)
	}
	return runDir, pidDir, nil
}

// Discover 扫描 <CONFIG_DIR>/plugins/<dir>/manifest.yaml 并注册全部合法外挂插件（同时加载授权快照、校验命名空间唯一归属与探测外部依赖）。
func (m *Manager) Discover(ctx context.Context) ([]pluginsdk.Manifest, error) {
	if err := m.beginLifecycleOp(); err != nil {
		return nil, err
	}
	defer m.endLifecycleOp()

	if strings.TrimSpace(m.cfg.PluginsDir) == "" {
		return nil, nil
	}
	entries, err := os.ReadDir(m.cfg.PluginsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("扫描插件目录失败 (%s): %w", m.cfg.PluginsDir, err)
	}

	var discovered []pluginsdk.Manifest
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		pluginDir := filepath.Join(m.cfg.PluginsDir, entry.Name())
		manifestPath := filepath.Join(pluginDir, "manifest.yaml")
		if _, err := os.Stat(manifestPath); err != nil {
			continue
		}
		manifest, err := pluginsdk.LoadManifestFile(manifestPath)
		if err != nil {
			m.logHost("ERROR", "plugin", "忽略非法插件清单", map[string]any{
				"dir":   entry.Name(),
				"error": err.Error(),
			})
			continue
		}

		var mp *managedPlugin
		var nsErr error
		m.mu.Lock()
		if err := m.claimNamespaceLocked(manifest.ID, manifest.StorageNamespace); err != nil {
			nsErr = err
		} else if existing, ok := m.plugins[manifest.ID]; ok {
			existing.mu.Lock()
			existing.dir = pluginDir
			existing.manifest = *manifest
			existing.uninstalled = false
			existing.invalidateAssetsCacheLocked()
			existing.mu.Unlock()
			mp = existing
		} else {
			mp = newManagedPlugin(pluginDir, *manifest)
			m.plugins[manifest.ID] = mp
		}
		m.mu.Unlock()

		if nsErr != nil {
			m.logHost("ERROR", "plugin:"+manifest.ID, "拒绝加载 storage_namespace 冲突的插件", map[string]any{
				"dir":               entry.Name(),
				"storage_namespace": manifest.StorageNamespace,
				"error":             nsErr.Error(),
			})
			continue
		}

		// 加载或迁移授权快照与信任元数据
		m.ensureInitialGrantsAndMeta(ctx, mp)

		// 预探测外部二进制依赖，使未启动前列表即可感知依赖缺失
		resolvedBins, missingBins := probeRequiredBinaries(pluginDir, manifest.Requires.Binaries)
		mp.mu.Lock()
		mp.resolvedBins = resolvedBins
		mp.missingBinaries = missingBins
		if len(missingBins) > 0 && mp.state != StateRunning {
			mp.state = StateMissingDeps
			mp.lastError = "依赖缺失：" + strings.Join(missingBins, ", ")
		}
		mp.mu.Unlock()

		discovered = append(discovered, *manifest)
	}
	sort.Slice(discovered, func(i, j int) bool {
		if discovered[i].Order != discovered[j].Order {
			return discovered[i].Order < discovered[j].Order
		}
		return discovered[i].ID < discovered[j].ID
	})
	return discovered, nil
}

func (m *Manager) registerOrUpdateManagedPlugin(dir string, manifest pluginsdk.Manifest, grantRec *PluginGrantRecord, meta InstalledPluginMeta) (*managedPlugin, error) {
	m.mu.Lock()
	if err := m.claimNamespaceLocked(manifest.ID, manifest.StorageNamespace); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	mp, ok := m.plugins[manifest.ID]
	if !ok {
		mp = newManagedPlugin(dir, manifest)
		m.plugins[manifest.ID] = mp
	}
	m.mu.Unlock()

	resolvedBins, missingBins := probeRequiredBinaries(dir, manifest.Requires.Binaries)

	mp.mu.Lock()
	mp.dir = dir
	mp.manifest = manifest
	mp.uninstalled = false
	mp.invalidateAssetsCacheLocked()
	mp.sidebarNav = append([]pluginsdk.SidebarNavItem(nil), manifest.SidebarNav...)
	mp.cronJobs = append([]pluginsdk.CronJobSpec(nil), manifest.CronJobs...)
	mp.proxySem = make(chan struct{}, manifest.EffectiveMaxConcurrency())
	mp.meta = meta
	if grantRec != nil {
		cp := *grantRec
		cp.Granted = append([]string(nil), grantRec.Granted...)
		mp.grants = &cp
	} else {
		mp.grants = nil
	}
	mp.resolvedBins = resolvedBins
	mp.missingBinaries = missingBins
	mp.mu.Unlock()
	return mp, nil
}

func (m *Manager) removePluginFromMemory(pluginID string) {
	m.mu.Lock()
	if mp, ok := m.plugins[pluginID]; ok {
		mp.mu.Lock()
		mp.uninstalled = true
		mp.wantRunning = false
		mp.mu.Unlock()
		delete(m.plugins, pluginID)
	}
	m.releaseNamespaceLocked(pluginID)
	m.mu.Unlock()
}

// StartAll 启动所有已发现的插件（单插件启动失败仅标错不拖死其他插件）。
func (m *Manager) StartAll(ctx context.Context) error {
	if err := m.beginLifecycleOp(); err != nil {
		return err
	}
	defer m.endLifecycleOp()

	if _, err := m.Discover(ctx); err != nil {
		return err
	}
	m.mu.RLock()
	ids := make([]string, 0, len(m.plugins))
	for id := range m.plugins {
		ids = append(ids, id)
	}
	m.mu.RUnlock()
	sort.Strings(ids)

	for _, id := range ids {
		if m.isClosed() {
			return ErrManagerClosed
		}
		if err := m.StartPlugin(ctx, id); err != nil {
			if errors.Is(err, ErrManagerClosed) {
				return err
			}
			m.logHost("ERROR", "plugin:"+id, "自动启动插件失败", map[string]any{"error": err.Error()})
		}
	}
	return nil
}

// StartPlugin 启动单个插件（每插件串行锁保证幂等不重复拉起进程，若先前触发连崩熔断则复位熔断计数）。
func (m *Manager) StartPlugin(ctx context.Context, pluginID string) error {
	if err := m.beginLifecycleOp(); err != nil {
		return err
	}
	defer m.endLifecycleOp()

	mp := m.findPlugin(pluginID)
	if mp == nil {
		return fmt.Errorf("未找到插件: %s", pluginID)
	}
	canonicalID := mp.getManifest().ID

	opLock := m.pluginOpLock(canonicalID)
	opLock.Lock()
	defer opLock.Unlock()

	if m.isClosed() {
		return ErrManagerClosed
	}
	// 拿到锁后重新确认插件仍在内存注册且未被卸载（防止并发 Uninstall 后复活登记）
	current := m.findPlugin(canonicalID)
	if current == nil || current != mp {
		return fmt.Errorf("未找到插件: %s", pluginID)
	}
	return m.startPluginLocked(ctx, current)
}

// startPluginLocked 假定调用方已持有 canonicalID 对应的 pluginOpLock 与生命周期计数。
func (m *Manager) startPluginLocked(ctx context.Context, mp *managedPlugin) error {
	if m.isClosed() {
		return ErrManagerClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}

	mp.mu.Lock()
	if mp.uninstalled {
		mp.mu.Unlock()
		return fmt.Errorf("插件 %s 已被卸载", mp.manifest.ID)
	}
	if mp.state == StateRunning && mp.runtime != nil {
		mp.mu.Unlock()
		return nil
	}
	oldCancel := mp.watchdogCancel
	oldDone := mp.watchdogDone
	mp.watchdogCancel = nil
	mp.watchdogDone = nil
	mp.consecutiveCrashes = 0
	mp.wantRunning = true
	mp.launchAborted = false
	mp.state = StateStarting
	mp.lastError = ""
	launchCtx, launchCancel := context.WithCancel(ctx)
	mp.launchCancel = launchCancel
	mp.mu.Unlock()

	defer func() {
		launchCancel()
		mp.mu.Lock()
		mp.launchCancel = nil
		mp.mu.Unlock()
	}()

	if oldCancel != nil {
		oldCancel()
		if oldDone != nil {
			<-oldDone
		}
	}

	wdCtx, wdCancel := context.WithCancel(context.Background())
	wdDone := make(chan struct{})

	waitCh, err := m.launchOnce(launchCtx, mp)
	if err != nil {
		wdCancel()
		mp.mu.Lock()
		aborted := mp.launchAborted || mp.uninstalled || m.isClosed()
		if aborted {
			mp.state = StateStopped
			mp.wantRunning = false
			mp.lastError = ""
		} else if !errors.Is(err, ErrMissingDependencies) {
			mp.state = StateCrashed
			mp.wantRunning = false
			mp.lastError = err.Error()
		} else {
			mp.wantRunning = false
		}
		mp.mu.Unlock()
		return err
	}

	mp.mu.Lock()
	if mp.launchAborted || mp.uninstalled || m.isClosed() || launchCtx.Err() != nil {
		mp.mu.Unlock()
		wdCancel()
		m.stopChildProcess(mp, waitCh)
		if m.isClosed() {
			return ErrManagerClosed
		}
		return context.Canceled
	}
	mp.watchdogCancel = wdCancel
	mp.watchdogDone = wdDone
	pid := mp.manifest.ID
	mp.mu.Unlock()

	go m.runWatchdog(wdCtx, mp, waitCh, wdDone)
	m.notifyLifecycle(pid, "started")
	return nil
}

// StopPlugin 优雅停止单个插件子进程（若正处于启动握手中则立即取消并回收子进程，不触发 Watchdog 自动重启）。
func (m *Manager) StopPlugin(ctx context.Context, pluginID string) error {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return fmt.Errorf("未找到插件: %s", pluginID)
	}
	canonicalID := mp.getManifest().ID

	// 先中断可能正在 /health 或 /init 阻塞中的 launchOnce，避免等待 opLock 卡死（BUG-249）
	m.cancelPluginStarting(mp)

	opLock := m.pluginOpLock(canonicalID)
	opLock.Lock()
	defer opLock.Unlock()

	// 若期间已被卸载，仍对捕获到的旧 mp 执行防御性停止确保无残留子进程
	target := m.findPlugin(canonicalID)
	if target == nil {
		m.stopPluginLocked(ctx, mp)
		return nil
	}
	m.stopPluginLocked(ctx, target)
	return nil
}

// stopPluginLocked 假定调用方已持有 pluginOpLock；彻底取消 Watchdog/在途启动并回收子进程与 Cron 单飞态。
func (m *Manager) stopPluginLocked(_ context.Context, mp *managedPlugin) {
	if mp == nil {
		return
	}
	mp.mu.Lock()
	mp.wantRunning = false
	mp.launchAborted = true
	lCancel := mp.launchCancel
	cancel := mp.watchdogCancel
	done := mp.watchdogDone
	mp.watchdogCancel = nil
	mp.watchdogDone = nil
	pid := mp.manifest.ID
	mp.mu.Unlock()

	if lCancel != nil {
		lCancel()
	}
	if cancel != nil {
		cancel()
		if done != nil {
			<-done
		}
	} else {
		m.stopChildProcess(mp, nil)
	}
	m.clearPluginCronInFlight(pid)
	m.notifyLifecycle(pid, "stopped")
}

// ReloadPlugin 热重载单个插件：先解析并校验磁盘新 manifest.yaml（含 ID 不变性与 storage_namespace 归属），
// 校验失败时保持原运行进程不动且不发布 plugin.reloaded；校验通过后再重启加载新清单。
func (m *Manager) ReloadPlugin(ctx context.Context, pluginID string) error {
	if err := m.beginLifecycleOp(); err != nil {
		return err
	}
	defer m.endLifecycleOp()

	mp := m.findPlugin(pluginID)
	if mp == nil {
		if _, err := m.Discover(ctx); err != nil {
			return err
		}
		mp = m.findPlugin(pluginID)
		if mp == nil {
			return fmt.Errorf("未找到插件: %s", pluginID)
		}
	}
	canonicalID := mp.getManifest().ID

	opLock := m.pluginOpLock(canonicalID)
	opLock.Lock()
	defer opLock.Unlock()

	if m.isClosed() {
		return ErrManagerClosed
	}
	mp = m.findPlugin(canonicalID)
	if mp == nil {
		return fmt.Errorf("未找到插件: %s", pluginID)
	}

	// BUG-254：在停止旧进程前先解析并完整校验新 manifest.yaml，失败直接返回并保持旧进程运行。
	mp.mu.RLock()
	manifestPath := filepath.Join(mp.dir, "manifest.yaml")
	mp.mu.RUnlock()

	updated, err := pluginsdk.LoadManifestFile(manifestPath)
	if err != nil {
		return fmt.Errorf("重新加载插件 %s 清单失败: %w", canonicalID, err)
	}
	if updated.ID != canonicalID {
		return fmt.Errorf("重新加载插件 %s 失败：manifest.id 不允许变更 (%s -> %s)", canonicalID, canonicalID, updated.ID)
	}
	if err := m.checkNamespaceConflict(canonicalID, updated.StorageNamespace); err != nil {
		return fmt.Errorf("重新加载插件 %s 失败: %w", canonicalID, err)
	}
	if ok, reason := pluginsdk.IsCoreVersionCompatible(m.cfg.CoreVersion, updated.MinCoreVersion, updated.MaxCoreVersion); !ok {
		return fmt.Errorf("重新加载插件 %s 失败：%s", canonicalID, reason)
	}

	m.stopPluginLocked(ctx, mp)

	// 原子更新命名空间归属与内存 manifest
	m.mu.Lock()
	if err := m.claimNamespaceLocked(canonicalID, updated.StorageNamespace); err != nil {
		m.mu.Unlock()
		return fmt.Errorf("重新加载插件 %s 命名空间冲突: %w", canonicalID, err)
	}
	m.mu.Unlock()

	mp.mu.Lock()
	mp.manifest = *updated
	mp.sidebarNav = append([]pluginsdk.SidebarNavItem(nil), updated.SidebarNav...)
	mp.cronJobs = append([]pluginsdk.CronJobSpec(nil), updated.CronJobs...)
	mp.proxySem = make(chan struct{}, updated.EffectiveMaxConcurrency())
	mp.invalidateAssetsCacheLocked()
	mp.mu.Unlock()

	m.ensureInitialGrantsAndMeta(ctx, mp)

	if err := m.startPluginLocked(ctx, mp); err != nil {
		return err
	}
	if m.caps.Events != nil {
		m.caps.Events.Publish(ctx, domain.EventPluginReloaded, map[string]any{"plugin_id": canonicalID})
	}
	return nil
}

// ResetPlugin 清空单个插件配置与命名空间 KV 数据并重启；任意删除失败均返回明确错误，绝不静默吞错重启。
func (m *Manager) ResetPlugin(ctx context.Context, pluginID string) error {
	if err := m.beginLifecycleOp(); err != nil {
		return err
	}
	defer m.endLifecycleOp()

	mp := m.findPlugin(pluginID)
	if mp == nil {
		return fmt.Errorf("未找到插件: %s", pluginID)
	}
	canonicalID := mp.getManifest().ID
	m.cancelPluginStarting(mp)

	opLock := m.pluginOpLock(canonicalID)
	opLock.Lock()
	defer opLock.Unlock()

	if m.isClosed() {
		return ErrManagerClosed
	}
	mp = m.findPlugin(canonicalID)
	if mp == nil {
		return fmt.Errorf("未找到插件: %s", pluginID)
	}
	manifest := mp.getManifest()
	m.stopPluginLocked(ctx, mp)

	// BUG-251：收集 Config 与 KV 清理错误，任一失败立即返回错误而不假装重启成功
	var delErrs []error
	if err := m.deleteConfig(ctx, manifest.StorageNamespace); err != nil {
		delErrs = append(delErrs, fmt.Errorf("清理插件配置失败: %w", err))
	}
	if err := m.deleteAllKV(ctx, manifest.StorageNamespace); err != nil {
		delErrs = append(delErrs, fmt.Errorf("清理插件 KV 数据失败: %w", err))
	}
	if len(delErrs) > 0 {
		return fmt.Errorf("重置插件 %s 数据失败: %w", manifest.ID, errors.Join(delErrs...))
	}
	return m.startPluginLocked(ctx, mp)
}

// Shutdown 优雅收割全部插件子进程、解绑事件总线并关闭宿主能力桥（关停后拒绝所有新启动并等待在途生命周期操作退出）。
func (m *Manager) Shutdown(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	if m.closed {
		done := m.shutdownDone
		m.mu.Unlock()
		if done != nil {
			select {
			case <-done:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	}
	m.closed = true
	done := make(chan struct{})
	m.shutdownDone = done
	initialList := make([]*managedPlugin, 0, len(m.plugins))
	for _, mp := range m.plugins {
		initialList = append(initialList, mp)
	}
	unsub := m.eventBusUnsub
	m.eventBusUnsub = nil
	m.mu.Unlock()
	defer close(done)

	// 1. 立即取消全部处于 starting 阶段的启动协程，解除在途操作阻塞
	for _, mp := range initialList {
		m.cancelPluginStarting(mp)
	}

	if unsub != nil {
		unsub()
	}
	if m.cronCancel != nil {
		m.cronCancel()
		if m.cronDone != nil {
			<-m.cronDone
		}
	}

	// 2. 等待所有在途生命周期操作退出（带上限超时保护防外部调用方死等）
	opsDone := make(chan struct{})
	go func() {
		m.inFlightOps.Wait()
		close(opsDone)
	}()
	waitLimit := time.NewTimer(10 * time.Second)
	defer waitLimit.Stop()
	select {
	case <-opsDone:
	case <-ctx.Done():
	case <-waitLimit.C:
		m.logHost("WARN", "plugin", "等待在途插件生命周期操作退出超时，继续强制收割全部子进程", nil)
	}

	// 3. 在 m.closed=true 且在途操作退出后，重新快照 m.plugins 确保覆盖关停窗口刚登记的插件
	m.mu.RLock()
	finalList := make([]*managedPlugin, 0, len(m.plugins))
	seen := make(map[*managedPlugin]struct{}, len(m.plugins)+len(initialList))
	for _, mp := range m.plugins {
		finalList = append(finalList, mp)
		seen[mp] = struct{}{}
	}
	for _, mp := range initialList {
		if _, ok := seen[mp]; !ok {
			finalList = append(finalList, mp)
		}
	}
	m.mu.RUnlock()

	var wg sync.WaitGroup
	for _, mp := range finalList {
		wg.Add(1)
		go func(target *managedPlugin) {
			defer wg.Done()
			m.cancelPluginStarting(target)
			opLock := m.pluginOpLock(target.getManifest().ID)
			opLock.Lock()
			defer opLock.Unlock()
			m.stopPluginLocked(ctx, target)
		}(mp)
	}
	wg.Wait()

	if m.hostServer != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = m.hostServer.Shutdown(shutCtx)
		cancel()
	}
	if m.hostSocketPath != "" {
		_ = os.Remove(m.hostSocketPath)
	}
	m.RefreshProxyConfig()
	return nil
}

// pluginRuntimeSnapshot 是纯内存轻快照，供 Cron 调度、侧栏导航、工作流动作与 MCP 工具发现使用，零 DB、零磁盘 I/O。
type pluginRuntimeSnapshot struct {
	id              string
	name            string
	version         string
	description     string
	order           int
	state           string
	enabled         bool
	storageNS       string
	permissions     []string
	hasESM          bool
	esmEntry        string
	grantStatus     string
	workflowActions []pluginsdk.WorkflowActionSpec
	mcpTools        []pluginsdk.MCPToolSpec
	sidebarNav      []pluginsdk.SidebarNavItem
	cronJobs        []pluginsdk.CronJobSpec
}

// resolvePluginAssetsCached 懒探测并缓存插件静态 UI 资源与版本哈希，避免高频读取重复 os.Stat 与 SHA-256。
// 通过 assetsGen 代数守卫防止并发 Reload/Install/Rollback 时旧 I/O 结果回写毒化缓存。
func resolvePluginAssetsCached(mp *managedPlugin) (hasESM bool, esmEntry, esmCSS, iframeEntry, assetsVer, icon string) {
	mp.mu.RLock()
	if mp.assetsCached {
		hasESM = mp.cachedHasESM
		esmEntry = mp.cachedESMEntry
		esmCSS = mp.cachedESMCSS
		iframeEntry = mp.cachedIframeEntry
		assetsVer = mp.cachedAssetsV
		icon = mp.cachedIcon
		mp.mu.RUnlock()
		return
	}
	gen := mp.assetsGen
	manifest := mp.manifest
	pluginDir := mp.dir
	mp.mu.RUnlock()

	if manifest.UI.ESMEntry != "" {
		if info, err := os.Stat(filepath.Join(pluginDir, filepath.FromSlash(manifest.UI.ESMEntry))); err == nil && info.Mode().IsRegular() {
			hasESM = true
			esmEntry = "/api/v1/plugin/assets/" + manifest.ID + "/" + manifest.UI.ESMEntry
		}
	}
	effectiveESMCSS := strings.TrimSpace(manifest.UI.ESMCSS)
	if effectiveESMCSS == "" && hasESM {
		// 约定优于配置：若插件包内自带 ui/dist/style.css，自动暴露给宿主加载，无需强制手写 manifest.ui.esm_css
		const defaultESMCSS = "ui/dist/style.css"
		if info, err := os.Stat(filepath.Join(pluginDir, filepath.FromSlash(defaultESMCSS))); err == nil && info.Mode().IsRegular() {
			effectiveESMCSS = defaultESMCSS
			esmCSS = "/api/v1/plugin/assets/" + manifest.ID + "/" + defaultESMCSS
		}
	} else if effectiveESMCSS != "" {
		if info, err := os.Stat(filepath.Join(pluginDir, filepath.FromSlash(effectiveESMCSS))); err == nil && info.Mode().IsRegular() {
			esmCSS = "/api/v1/plugin/assets/" + manifest.ID + "/" + effectiveESMCSS
		}
	}
	if manifest.UI.IframeEntry != "" {
		cleanRel := strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+manifest.UI.IframeEntry)), "/")
		if cleanRel != "" && cleanRel != "." && !strings.HasPrefix(cleanRel, "..") {
			if info, err := os.Stat(filepath.Join(pluginDir, filepath.FromSlash(cleanRel))); err == nil && info.Mode().IsRegular() {
				iframeEntry = "/api/v1/plugin/assets/" + manifest.ID + "/" + cleanRel
			}
		}
	} else {
		if info, err := os.Stat(filepath.Join(pluginDir, "ui", "index.html")); err == nil && info.Mode().IsRegular() {
			iframeEntry = "/api/v1/plugin/assets/" + manifest.ID + "/ui/index.html"
		}
	}
	assetsVer = ComputePluginAssetsVersion(pluginDir, manifest.Version, manifest.UI.ESMEntry, effectiveESMCSS, manifest.UI.IframeEntry)
	icon = resolvePluginIcon(pluginDir, manifest.Icon)

	mp.mu.Lock()
	if mp.assetsGen == gen {
		mp.cachedHasESM = hasESM
		mp.cachedESMEntry = esmEntry
		mp.cachedESMCSS = esmCSS
		mp.cachedIframeEntry = iframeEntry
		mp.cachedAssetsV = assetsVer
		mp.cachedIcon = icon
		mp.assetsCached = true
	}
	mp.mu.Unlock()
	return
}

func (m *Manager) listPluginRuntimeSnapshots() []pluginRuntimeSnapshot {
	m.mu.RLock()
	list := make([]*managedPlugin, 0, len(m.plugins))
	for _, mp := range m.plugins {
		list = append(list, mp)
	}
	m.mu.RUnlock()

	out := make([]pluginRuntimeSnapshot, 0, len(list))
	for _, mp := range list {
		mp.mu.RLock()
		manifest := mp.manifest
		state := mp.state
		enabled := mp.enabled
		grants := mp.grants
		sidebarNav := append([]pluginsdk.SidebarNavItem(nil), mp.sidebarNav...)
		cronJobs := append([]pluginsdk.CronJobSpec(nil), mp.cronJobs...)
		cachedHasESM := mp.cachedHasESM
		cachedESMEntry := mp.cachedESMEntry
		assetsCached := mp.assetsCached
		mp.mu.RUnlock()

		hasESM, esmEntry := cachedHasESM, cachedESMEntry
		if !assetsCached {
			hasESM, esmEntry, _, _, _, _ = resolvePluginAssetsCached(mp)
		}
		uiESMAuthorized := manifest.HasPermission(pluginsdk.PermUIESM) && isPermissionInRecord(grants, pluginsdk.PermUIESM)
		if !uiESMAuthorized {
			hasESM = false
			esmEntry = ""
		}
		grantStatus, _, _ := computeGrantState(manifest, grants)
		out = append(out, pluginRuntimeSnapshot{
			id:              manifest.ID,
			name:            manifest.Name,
			version:         manifest.Version,
			description:     manifest.Description,
			order:           manifest.Order,
			state:           state,
			enabled:         enabled,
			storageNS:       manifest.StorageNamespace,
			permissions:     append([]string(nil), manifest.Permissions...),
			hasESM:          hasESM,
			esmEntry:        esmEntry,
			grantStatus:     grantStatus,
			workflowActions: append([]pluginsdk.WorkflowActionSpec(nil), manifest.WorkflowActions...),
			mcpTools:        append([]pluginsdk.MCPToolSpec(nil), manifest.MCPTools...),
			sidebarNav:      sidebarNav,
			cronJobs:        cronJobs,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].order != out[j].order {
			return out[i].order < out[j].order
		}
		return out[i].id < out[j].id
	})
	return out
}

// ListPlugins 实现 domain.PluginHostGateway，返回全部插件运行态摘要（纯内存零 DB/磁盘开销）。
func (m *Manager) ListPlugins(_ context.Context) []domain.PluginInfo {
	snaps := m.listPluginRuntimeSnapshots()
	out := make([]domain.PluginInfo, 0, len(snaps))
	for _, s := range snaps {
		out = append(out, domain.PluginInfo{
			ID:               s.id,
			Name:             s.name,
			Version:          s.version,
			Description:      s.description,
			State:            s.state,
			Permissions:      s.permissions,
			HasESMUI:         s.hasESM,
			ESMEntry:         s.esmEntry,
			StorageNamespace: s.storageNS,
		})
	}
	return out
}

// GetPluginDetail 返回单个插件的完整运行态详情（大小写不敏感匹配 ID）。
func (m *Manager) GetPluginDetail(pluginID string) *PluginDetail {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return nil
	}
	d := m.buildPluginDetail(mp)
	return &d
}

// PluginMemberView 是面向普通登录成员（sidebar_nav 声明 permission=="user"）的最小只读前端挂载元数据，
// 物理剥离备份版本、崩溃堆栈、工作流引用、完整权限清单与运维字段。
type PluginMemberView struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Description     string   `json:"description,omitempty"`
	Version         string   `json:"version"`
	Enabled         bool     `json:"enabled"`
	Running         bool     `json:"running"`
	Health          string   `json:"health"`
	State           string   `json:"state"`
	RenderMode      string   `json:"render_mode"`
	ESMEntry        string   `json:"esm_entry,omitempty"`
	ESMCSS          string   `json:"esm_css,omitempty"`
	IframeEntry     string   `json:"iframe_entry,omitempty"`
	MountProtocol   string   `json:"mount_protocol,omitempty"`
	UIESMAuthorized bool     `json:"ui_esm_authorized"`
	AssetsVersion   string   `json:"assets_version,omitempty"`
	TrustLevel      string   `json:"trust_level"`
	GrantStatus     string   `json:"grant_status"`
	Permissions     []string `json:"permissions"`
	GrantedPerms    []string `json:"granted_permissions"`
}

// GetPluginMemberView 严格按 Fail-Closed 校验目标插件是否允许普通成员挂载前端界面：
// 必须同时满足 StateRunning && enabled、已声明并获授 ui:esm、且当前运行态 sidebarNav 含 permission=="user"（非 system 分组）。
func (m *Manager) GetPluginMemberView(pluginID string) *PluginMemberView {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return nil
	}
	mp.mu.RLock()
	state := mp.state
	enabled := mp.enabled
	sidebarNav := append([]pluginsdk.SidebarNavItem(nil), mp.sidebarNav...)
	mp.mu.RUnlock()

	if state != StateRunning || !enabled {
		return nil
	}
	allowsMember := false
	for _, nav := range sidebarNav {
		if strings.EqualFold(strings.TrimSpace(nav.Permission), "user") &&
			!strings.EqualFold(strings.TrimSpace(nav.Section), "system") {
			allowsMember = true
			break
		}
	}
	if !allowsMember {
		return nil
	}

	d := m.buildPluginDetail(mp)
	if !d.UIESMAuthorized || (d.ESMEntry == "" && d.IframeEntry == "") {
		return nil
	}
	return &PluginMemberView{
		ID:              d.ID,
		Name:            d.Name,
		Description:     d.Description,
		Version:         d.Version,
		Enabled:         true,
		Running:         true,
		Health:          "healthy",
		State:           string(StateRunning),
		RenderMode:      d.RenderMode,
		ESMEntry:        d.ESMEntry,
		ESMCSS:          d.ESMCSS,
		IframeEntry:     d.IframeEntry,
		MountProtocol:   d.MountProtocol,
		UIESMAuthorized: true,
		AssetsVersion:   d.AssetsVersion,
		TrustLevel:      d.TrustLevel,
		GrantStatus:     "granted",
		Permissions:     []string{pluginsdk.PermUIESM},
		GrantedPerms:    []string{pluginsdk.PermUIESM},
	}
}

// ListPluginDetails 返回包含信任等级、授权状态、依赖缺失、资产版本指纹、工作流/MCP 声明与备份在内的完整详情列表。
func (m *Manager) ListPluginDetails() []PluginDetail {
	m.mu.RLock()
	list := make([]*managedPlugin, 0, len(m.plugins))
	for _, mp := range m.plugins {
		list = append(list, mp)
	}
	m.mu.RUnlock()

	out := make([]PluginDetail, 0, len(list))
	for _, mp := range list {
		out = append(out, m.buildPluginDetail(mp))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Order != out[j].Order {
			return out[i].Order < out[j].Order
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// resolvePluginIcon 只对外暴露真实可用的插件图标：远程/data URI 原样返回；本地相对路径仅在插件目录内确有该文件时返回，
// 否则回退到约定的 icon.png（存在时）或空串，避免前端为 manifest 声明但未随包分发的图标发起必然 404 的请求。
func resolvePluginIcon(pluginDir, icon string) string {
	icon = strings.TrimSpace(icon)
	lower := strings.ToLower(icon)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "data:image/") {
		return icon
	}
	localAssetExists := func(rel string) bool {
		clean := strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+rel)), "/")
		if clean == "" || clean == "." || strings.HasPrefix(clean, "..") {
			return false
		}
		st, err := os.Stat(filepath.Join(pluginDir, filepath.FromSlash(clean)))
		return err == nil && !st.IsDir()
	}
	if icon != "" && localAssetExists(icon) {
		return icon
	}
	if localAssetExists("icon.png") {
		return "icon.png"
	}
	return ""
}

// isSafeUnprivilegedIconAsset 判断目标文件是否精确为该插件在未获 ui:esm 授权时仍可只读展示的卡片光栅图标。
// 严格白名单纯光栅图片格式（排除 SVG/HTML/JS/CSS 等一切主动内容），且必须精确匹配 resolvePluginIcon 结果。
func isSafeUnprivilegedIconAsset(baseReal, manifestIcon, realFile string) bool {
	switch strings.ToLower(filepath.Ext(realFile)) {
	case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".ico":
	default:
		return false
	}
	resolved := strings.TrimSpace(resolvePluginIcon(baseReal, manifestIcon))
	if resolved == "" {
		return false
	}
	lower := strings.ToLower(resolved)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "data:") {
		return false
	}
	cleanIcon := strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+resolved)), "/")
	if cleanIcon == "" || cleanIcon == "." || strings.HasPrefix(cleanIcon, "..") {
		return false
	}
	iconReal, err := filepath.EvalSymlinks(filepath.Join(baseReal, filepath.FromSlash(cleanIcon)))
	if err != nil {
		return false
	}
	return iconReal == realFile
}

func (m *Manager) buildPluginDetail(mp *managedPlugin) PluginDetail {
	mp.mu.RLock()
	manifest := mp.manifest
	state := mp.state
	enabled := mp.enabled
	grants := mp.grants
	meta := mp.meta
	missingBins := append([]string(nil), mp.missingBinaries...)
	sidebarNav := append([]pluginsdk.SidebarNavItem(nil), mp.sidebarNav...)
	cronJobs := append([]pluginsdk.CronJobSpec(nil), mp.cronJobs...)
	crashes := mp.consecutiveCrashes
	lastErr := mp.lastError
	mp.mu.RUnlock()

	hasESM, esmEntry, esmCSS, iframeEntry, assetsVer, icon := resolvePluginAssetsCached(mp)
	uiESMAuthorized := manifest.HasPermission(pluginsdk.PermUIESM) && isPermissionInRecord(grants, pluginsdk.PermUIESM)
	rawHasCustomUI := (hasESM || iframeEntry != "") && manifest.UI.Mode != pluginsdk.RenderModeJSONSchema
	uiESMBlocked := false
	if !uiESMAuthorized {
		hasESM = false
		esmEntry = ""
		esmCSS = ""
		iframeEntry = ""
		uiESMBlocked = rawHasCustomUI
	}
	trustLevel := meta.TrustLevel
	if shouldPromoteBuiltinOfficialMeta(manifest.ID, &meta) {
		trustLevel = pluginsdk.TrustLevelOfficial
	} else if trustLevel == "" {
		if isBuiltinOfficialPlugin(manifest.ID) {
			trustLevel = pluginsdk.TrustLevelOfficial
		} else {
			trustLevel = pluginsdk.TrustLevelCommunity
		}
	}
	mountProtocol := manifest.UI.MountProtocol
	if mountProtocol == "" {
		if trustLevel == pluginsdk.TrustLevelCommunity {
			mountProtocol = pluginsdk.MountProtocolIframe
		} else if isBuiltinOfficialPlugin(manifest.ID) {
			mountProtocol = pluginsdk.MountProtocolLegacyReact
		} else {
			mountProtocol = pluginsdk.MountProtocolMount
		}
	}

	grantStatus, grantedPerms, pendingPerms := computeGrantState(manifest, grants)
	backups, _ := m.ListBackups(manifest.ID)
	backupVersions := make([]string, 0, len(backups))
	for _, b := range backups {
		backupVersions = append(backupVersions, b.Version)
	}
	var wfRefs []WorkflowReference
	if m.caps.WorkflowRefs != nil {
		wfRefs, _ = m.caps.WorkflowRefs.FindPluginWorkflowRefs(context.Background(), manifest.ID)
	}

	return PluginDetail{
		PluginInfo: domain.PluginInfo{
			ID:               manifest.ID,
			Name:             manifest.Name,
			Version:          manifest.Version,
			Description:      manifest.Description,
			State:            state,
			Permissions:      append([]string(nil), manifest.Permissions...),
			HasESMUI:         hasESM,
			ESMEntry:         esmEntry,
			StorageNamespace: manifest.StorageNamespace,
		},
		APIVersion:         manifest.APIVersion,
		Runtime:            manifest.Runtime,
		Author:             manifest.Author,
		AuthorURL:          manifest.AuthorURL,
		Icon:               icon,
		Label:              manifest.Label,
		Order:              manifest.Order,
		AuthLevel:          manifest.AuthLevel,
		Enabled:            enabled,
		RenderMode:         manifest.UI.Mode,
		ESMCSS:             esmCSS,
		IframeEntry:        iframeEntry,
		MountProtocol:      mountProtocol,
		UIESMAuthorized:    uiESMAuthorized,
		UIESMBlocked:       uiESMBlocked,
		AssetsVersion:      assetsVer,
		TrustLevel:         trustLevel,
		Publisher:          meta.Publisher,
		RegistryID:         meta.RegistryID,
		GrantStatus:        grantStatus,
		GrantedPermissions: grantedPerms,
		PendingPermissions: pendingPerms,
		MissingBinaries:    missingBins,
		BackupVersions:     backupVersions,
		CanRollback:        len(backups) > 0,
		Backups:            backups,
		WorkflowRefs:       wfRefs,
		HTTPProxy:          manifest.HTTPProxy,
		Hooks:              append([]string(nil), manifest.Hooks...),
		Events:             append([]string(nil), manifest.Events...),
		Exports:            append([]string(nil), manifest.Exports...),
		WorkflowActions:    append([]pluginsdk.WorkflowActionSpec(nil), manifest.WorkflowActions...),
		MCPTools:           append([]pluginsdk.MCPToolSpec(nil), manifest.MCPTools...),
		SidebarNav:         sidebarNav,
		CronJobs:           cronJobs,
		ConsecutiveCrashes: crashes,
		LastError:          lastErr,
	}
}

// GetSidebarNav 聚合已启用运行中插件声明的侧栏导航项（纯内存读取，非超管自动过滤 admin/manage 与 system 分组）。
func (m *Manager) GetSidebarNav(isSuperuser bool) []SidebarNavEntry {
	snaps := m.listPluginRuntimeSnapshots()
	var items []SidebarNavEntry
	for _, s := range snaps {
		if s.state != StateRunning || !s.enabled {
			continue
		}
		for _, nav := range s.sidebarNav {
			if !isSuperuser && (nav.Permission == "admin" || nav.Permission == "manage" || nav.Section == "system") {
				continue
			}
			items = append(items, SidebarNavEntry{
				PluginID:       s.id,
				SidebarNavItem: nav,
			})
		}
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Order != items[j].Order {
			return items[i].Order < items[j].Order
		}
		return items[i].PluginID < items[j].PluginID
	})
	return items
}

// ---------------- L3 工作流与 L4 MCP 生态挂点 ----------------

// ListWorkflowActions 返回全部已安装插件声明的工作流自定义动作（纯内存读取，节点类型：plugin.<ID>.<ActionID>）。
func (m *Manager) ListWorkflowActions() []RegisteredWorkflowAction {
	snaps := m.listPluginRuntimeSnapshots()
	var out []RegisteredWorkflowAction
	for _, s := range snaps {
		for _, spec := range s.workflowActions {
			out = append(out, RegisteredWorkflowAction{
				Type:       "plugin." + s.id + "." + spec.ID,
				PluginID:   s.id,
				PluginName: s.name,
				Running:    s.state == StateRunning,
				Enabled:    s.state == StateRunning && s.enabled,
				Spec:       spec,
			})
		}
	}
	return out
}

// InvokeWorkflowAction 执行插件声明的工作流动作；若插件未安装或未启用，返回明确错误「插件 X 未启用」。
func (m *Manager) InvokeWorkflowAction(ctx context.Context, pluginID, actionID string, params map[string]any, wfCtx map[string]any) (map[string]any, error) {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return nil, fmt.Errorf("插件 %s 未启用", pluginID)
	}
	mp.mu.RLock()
	manifest := mp.manifest
	state := mp.state
	enabled := mp.enabled
	mp.mu.RUnlock()

	if state != StateRunning || !enabled {
		return nil, fmt.Errorf("插件 %s 未启用", manifest.ID)
	}
	var matched *pluginsdk.WorkflowActionSpec
	for i := range manifest.WorkflowActions {
		if manifest.WorkflowActions[i].ID == actionID {
			matched = &manifest.WorkflowActions[i]
			break
		}
	}
	if matched == nil {
		return nil, fmt.Errorf("插件 %s 未注册工作流动作 %s", manifest.ID, actionID)
	}
	body, err := json.Marshal(map[string]any{
		"action_id": actionID,
		"params":    params,
		"context":   wfCtx,
	})
	if err != nil {
		return nil, err
	}
	status, respRaw, _, err := m.InvokeAction(ctx, manifest.ID, matched.Action, http.MethodPost, body, nil)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("插件工作流动作返回 HTTP %d: %s", status, strings.TrimSpace(string(respRaw)))
	}
	var out map[string]any
	if len(respRaw) > 0 && json.Unmarshal(respRaw, &out) == nil {
		if okVal, exists := out["success"]; exists {
			if okBool, isBool := okVal.(bool); isBool && !okBool {
				msg, _ := out["message"].(string)
				if msg == "" {
					msg = "插件工作流动作执行失败"
				}
				return out, errors.New(msg)
			}
		}
		return out, nil
	}
	return map[string]any{"raw": string(respRaw)}, nil
}

// ListMCPTools 返回全部已运行插件声明的 MCP 工具列表（纯内存读取，名称严格符合 [a-zA-Z0-9_-] 且 ≤ 64 字符）。
func (m *Manager) ListMCPTools() []RegisteredMCPTool {
	snaps := m.listPluginRuntimeSnapshots()
	var out []RegisteredMCPTool
	for _, s := range snaps {
		if s.state != StateRunning || !s.enabled {
			continue
		}
		fullyGranted := s.grantStatus == GrantStatusGranted
		for _, spec := range s.mcpTools {
			out = append(out, RegisteredMCPTool{
				FullName:       pluginsdk.FormatMCPToolName(s.id, spec.Name),
				PluginID:       s.id,
				PluginName:     s.name,
				Running:        true,
				Enabled:        true,
				ReadOnly:       spec.ReadOnly,
				AllowedForUser: spec.ReadOnly && fullyGranted,
				Spec:           spec,
			})
		}
	}
	return out
}

// InvokeMCPTool 执行插件声明的 MCP 工具。
func (m *Manager) InvokeMCPTool(ctx context.Context, pluginID, toolName string, args map[string]any, actor ProxyActor) (any, error) {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return nil, fmt.Errorf("插件 %s 未运行", pluginID)
	}
	mp.mu.RLock()
	manifest := mp.manifest
	state := mp.state
	enabled := mp.enabled
	mp.mu.RUnlock()

	if state != StateRunning || !enabled {
		return nil, fmt.Errorf("插件 %s 未启用", manifest.ID)
	}
	var matched *pluginsdk.MCPToolSpec
	for i := range manifest.MCPTools {
		if manifest.MCPTools[i].Name == toolName {
			matched = &manifest.MCPTools[i]
			break
		}
	}
	if matched == nil {
		return nil, fmt.Errorf("插件 %s 未声明 MCP 工具 %s", manifest.ID, toolName)
	}
	body, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	callCtx := WithActionContext(ctx, ActionContext{
		Actor:       actor.Username,
		Role:        actor.Role,
		IsSuperuser: actor.IsSuperuser,
		TraceID:     actor.TraceID,
	})
	status, respRaw, _, err := m.InvokeAction(callCtx, manifest.ID, matched.Action, http.MethodPost, body, nil)
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, fmt.Errorf("插件 MCP 工具返回 HTTP %d: %s", status, strings.TrimSpace(string(respRaw)))
	}
	var parsed any
	if len(respRaw) > 0 && json.Unmarshal(respRaw, &parsed) == nil {
		return parsed, nil
	}
	return string(respRaw), nil
}

// ---------------- 同步拦截 Hook（800ms 硬超时熔断）与事件同步派发 ----------------

// InvokeAuthIntercept 实现 domain.PluginHookInvoker：超管无条件跳过，800ms 硬超时自动放行。
func (m *Manager) InvokeAuthIntercept(ctx context.Context, username string, isSuperuser bool, clientIP string, extra map[string]any) domain.HookDecision {
	if isSuperuser || strings.TrimSpace(username) == m.cfg.Superuser {
		return domain.HookDecision{Allow: true}
	}

	targets := m.runningHookPlugins(pluginsdk.HookAuthIntercept)
	channel := ""
	service := ""
	if extra != nil {
		if v, ok := extra["channel"].(string); ok {
			channel = v
		}
		if v, ok := extra["service"].(string); ok {
			service = v
		}
	}

	req := pluginsdk.AuthInterceptRequest{
		Username:    username,
		Channel:     channel,
		Service:     service,
		ClientIP:    clientIP,
		IsSuperuser: false,
		Extra:       extra,
	}

	for _, mp := range targets {
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}

		hCtx, cancel := context.WithTimeout(ctx, m.cfg.HookTimeout)
		var resp pluginsdk.HookResponse
		err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/auth", req, &resp)
		cancel()

		if err != nil {
			timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(hCtx.Err(), context.DeadlineExceeded)
			m.logHost("WARN", "plugin:"+pid, "AuthIntercept Hook 超时或异常，熔断自动放行", map[string]any{
				"timed_out": timedOut,
				"error":     err.Error(),
			})
			if timedOut {
				return domain.HookDecision{Allow: true, TimedOut: true, PluginID: pid}
			}
			continue
		}
		if !resp.Allow {
			return domain.HookDecision{
				Allow:           false,
				Reason:          resp.Reason,
				ModifiedPayload: resp.ModifiedPayload,
				PluginID:        pid,
			}
		}
	}
	return domain.HookDecision{Allow: true}
}

// InvokeSubscribeIntercept 实现 domain.PluginHookInvoker：超管无条件跳过，800ms 硬超时自动放行。
func (m *Manager) InvokeSubscribeIntercept(ctx context.Context, username string, isSuperuser bool, payload map[string]any) domain.HookDecision {
	if isSuperuser || strings.TrimSpace(username) == m.cfg.Superuser {
		return domain.HookDecision{Allow: true}
	}

	targets := m.runningHookPlugins(pluginsdk.HookSubscribeIntercept)
	req := pluginsdk.SubscribeInterceptRequest{
		Username:    username,
		IsSuperuser: false,
		Payload:     payload,
	}
	if payload != nil {
		if mi, ok := payload["mediainfo"].(map[string]any); ok {
			req.MediaInfo = mi
		}
		if eg, ok := payload["episode_group"].(string); ok {
			req.EpisodeGrp = eg
		}
		switch sv := payload["season"].(type) {
		case int:
			s := sv
			req.Season = &s
		case float64:
			s := int(sv)
			req.Season = &s
		}
	}

	for _, mp := range targets {
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}

		hCtx, cancel := context.WithTimeout(ctx, m.cfg.HookTimeout)
		var resp pluginsdk.HookResponse
		err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/subscribe", req, &resp)
		cancel()

		if err != nil {
			timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(hCtx.Err(), context.DeadlineExceeded)
			m.logHost("WARN", "plugin:"+pid, "SubscribeIntercept Hook 超时或异常，熔断自动放行", map[string]any{
				"timed_out": timedOut,
				"error":     err.Error(),
			})
			if timedOut {
				return domain.HookDecision{Allow: true, TimedOut: true, PluginID: pid}
			}
			continue
		}
		if !resp.Allow {
			return domain.HookDecision{
				Allow:           false,
				Reason:          resp.Reason,
				ModifiedPayload: resp.ModifiedPayload,
				PluginID:        pid,
			}
		}
	}
	return domain.HookDecision{Allow: true}
}

// InvokeTransferRename 实现 domain.TransferRenameHookInvoker：按 manifest.Order 升序依次调用
// 全部声明了 transfer.rename Hook 的运行中插件，支持链式叠加 updated_str/rename_dict，单插件 800ms 硬超时自动熔断跳过。
func (m *Manager) InvokeTransferRename(ctx context.Context, in domain.TransferRenameHookInput) domain.TransferRenameHookResult {
	if m == nil || strings.TrimSpace(in.RenderStr) == "" {
		return domain.TransferRenameHookResult{}
	}
	targets := m.runningHookPlugins(pluginsdk.HookTransferRename)
	if len(targets) == 0 {
		return domain.TransferRenameHookResult{}
	}
	// 按 manifest.Order 升序、同序按 ID 稳定排序，确保多插件链式执行确定性
	sort.SliceStable(targets, func(i, j int) bool {
		mi := targets[i].getManifest()
		mj := targets[j].getManifest()
		if mi.Order != mj.Order {
			return mi.Order < mj.Order
		}
		return mi.ID < mj.ID
	})

	curDict := make(map[string]any, len(in.RenameDict))
	for k, v := range in.RenameDict {
		if strings.HasPrefix(k, "_") {
			continue
		}
		curDict[k] = v
	}
	state := domain.TransferRenameHookResult{}
	for _, mp := range targets {
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}
		req := pluginsdk.TransferRenameRequest{
			TemplateString: in.TemplateString,
			RenameDict:     curDict,
			RenderStr:      in.RenderStr,
			Updated:        state.Updated,
			UpdatedStr:     state.UpdatedStr,
			Source:         state.Source,
			Category:       in.Category,
			TMDBID:         in.TMDBID,
			MediaType:      in.MediaType,
			DryRun:         in.DryRun,
			Stage:          in.Stage,
		}
		hCtx, cancel := context.WithTimeout(ctx, m.cfg.HookTimeout)
		var resp pluginsdk.TransferRenameResponse
		err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/transfer-rename", req, &resp)
		cancel()
		if err != nil {
			var httpErr *pluginHTTPStatusError
			if errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusMethodNotAllowed) {
				m.logHost("WARN", "plugin:"+pid, "插件未实现 /_internal/hook/transfer-rename 端点（请检查插件 SDK 版本或路由注册）", map[string]any{
					"status_code": httpErr.StatusCode,
					"error":       err.Error(),
				})
				continue
			}
			timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(hCtx.Err(), context.DeadlineExceeded)
			m.logHost("WARN", "plugin:"+pid, "TransferRename Hook 超时或异常，熔断跳过该插件", map[string]any{
				"timed_out": timedOut,
				"error":     err.Error(),
			})
			continue
		}
		if len(resp.RenameDict) > 0 {
			for k, v := range resp.RenameDict {
				if !strings.HasPrefix(k, "_") {
					curDict[k] = v
				}
			}
		}
		if resp.Updated && strings.TrimSpace(resp.UpdatedStr) != "" {
			state.Updated = true
			state.UpdatedStr = strings.TrimSpace(resp.UpdatedStr)
			if strings.TrimSpace(resp.Source) != "" {
				state.Source = strings.TrimSpace(resp.Source)
			} else {
				state.Source = pid
			}
		}
	}
	return state
}

const (
	episodeRemapBatchLimit      = 200
	episodeRemapMinBatchTimeout = 2 * time.Second
)

var _ domain.EpisodeRemapHookInvoker = (*Manager)(nil)

// InvokeEpisodeRemap 实现 domain.EpisodeRemapHookInvoker：
// - 无运行中声明 episode.remap 的插件时 O(1) 零开销返回；
// - 按 manifest.Order 升序、同序按 ID 稳定排序依次链式执行，上游插件修正后的季集自动透传给下一插件；
// - 单次请求最多 200 条自动分片，单批执行 max(HookTimeout, 2s) 且尊重上游 ctx 的超时熔断，单插件异常或 404 绝不阻塞主流程。
func (m *Manager) InvokeEpisodeRemap(ctx context.Context, in domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
	if m == nil || len(in.Items) == 0 {
		return domain.EpisodeRemapHookResult{}
	}
	targets := m.runningHookPlugins(pluginsdk.HookEpisodeRemap)
	if len(targets) == 0 {
		return domain.EpisodeRemapHookResult{}
	}
	if ctx == nil {
		ctx = context.Background()
	}

	sort.SliceStable(targets, func(i, j int) bool {
		mi := targets[i].getManifest()
		mj := targets[j].getManifest()
		if mi.Order != mj.Order {
			return mi.Order < mj.Order
		}
		return mi.ID < mj.ID
	})

	curItems := make([]domain.EpisodeRemapItemInput, len(in.Items))
	indexToPos := make(map[int]int, len(in.Items))
	for i, it := range in.Items {
		curItems[i] = cloneDomainEpisodeRemapInput(it)
		indexToPos[it.Index] = i
	}

	batchTimeout := m.cfg.HookTimeout
	if batchTimeout < episodeRemapMinBatchTimeout {
		batchTimeout = episodeRemapMinBatchTimeout
	}
	scene := strings.TrimSpace(in.Scene)
	if scene == "" {
		scene = "search"
	}

	resultsByPos := make(map[int]domain.EpisodeRemapItemResult)
	for _, mp := range targets {
		if ctx.Err() != nil {
			break
		}
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}

		for start := 0; start < len(curItems); start += episodeRemapBatchLimit {
			if ctx.Err() != nil {
				break
			}
			end := start + episodeRemapBatchLimit
			if end > len(curItems) {
				end = len(curItems)
			}
			sdkItems := make([]pluginsdk.EpisodeRemapItem, 0, end-start)
			for _, it := range curItems[start:end] {
				sdkItems = append(sdkItems, toSDKEpisodeRemapItem(it))
			}
			req := pluginsdk.EpisodeRemapRequest{
				Scene: scene,
				Items: sdkItems,
			}

			hCtx, cancel := context.WithTimeout(ctx, batchTimeout)
			var resp pluginsdk.EpisodeRemapResponse
			err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/hook/episode-remap", req, &resp)
			cancel()

			if err != nil {
				var httpErr *pluginHTTPStatusError
				if errors.As(err, &httpErr) && (httpErr.StatusCode == http.StatusNotFound || httpErr.StatusCode == http.StatusMethodNotAllowed) {
					m.logHost("WARN", "plugin:"+pid, "插件未实现 /_internal/hook/episode-remap 端点（请检查插件 SDK 版本或路由注册）", map[string]any{
						"scene":       scene,
						"batch_size":  len(sdkItems),
						"status_code": httpErr.StatusCode,
						"error":       err.Error(),
					})
					break
				}
				timedOut := errors.Is(err, context.DeadlineExceeded) || errors.Is(hCtx.Err(), context.DeadlineExceeded)
				m.logHost("WARN", "plugin:"+pid, "EpisodeRemap Hook 超时或异常，熔断跳过该插件", map[string]any{
					"scene":      scene,
					"batch_size": len(sdkItems),
					"timed_out":  timedOut,
					"error":      err.Error(),
				})
				break
			}

			for _, r := range resp.Results {
				pos, ok := indexToPos[r.Index]
				if !ok || !r.Updated {
					continue
				}
				domRes := fromSDKEpisodeRemapResult(r, pid)
				norm, valid := domain.NormalizeEpisodeRemapResult(domRes)
				if !valid {
					continue
				}
				if prev, has := resultsByPos[pos]; has {
					norm = domain.MergeEpisodeRemapResult(prev, norm)
				}
				resultsByPos[pos] = norm
				curItems[pos] = domain.ApplyEpisodeRemapResultToInput(curItems[pos], norm)
			}
		}
	}

	if len(resultsByPos) == 0 {
		return domain.EpisodeRemapHookResult{}
	}
	out := make([]domain.EpisodeRemapItemResult, 0, len(resultsByPos))
	for i := range curItems {
		if res, ok := resultsByPos[i]; ok {
			out = append(out, res)
		}
	}
	return domain.EpisodeRemapHookResult{Results: out}
}

func cloneDomainEpisodeRemapInput(in domain.EpisodeRemapItemInput) domain.EpisodeRemapItemInput {
	out := in
	if in.TargetSeason != nil {
		v := *in.TargetSeason
		out.TargetSeason = &v
	}
	if in.BeginSeason != nil {
		v := *in.BeginSeason
		out.BeginSeason = &v
	}
	if in.EndSeason != nil {
		v := *in.EndSeason
		out.EndSeason = &v
	}
	if len(in.SeasonList) > 0 {
		out.SeasonList = append([]int(nil), in.SeasonList...)
	}
	if in.BeginEpisode != nil {
		v := *in.BeginEpisode
		out.BeginEpisode = &v
	}
	if in.EndEpisode != nil {
		v := *in.EndEpisode
		out.EndEpisode = &v
	}
	if len(in.EpisodeList) > 0 {
		out.EpisodeList = append([]int(nil), in.EpisodeList...)
	}
	return out
}

func toSDKEpisodeRemapItem(in domain.EpisodeRemapItemInput) pluginsdk.EpisodeRemapItem {
	return pluginsdk.EpisodeRemapItem{
		Index:        in.Index,
		Title:        in.Title,
		Subtitle:     in.Subtitle,
		Path:         in.Path,
		MediaType:    in.MediaType,
		TMDBID:       in.TMDBID,
		TVDBID:       in.TVDBID,
		IMDBID:       in.IMDBID,
		DoubanID:     in.DoubanID,
		BangumiID:    in.BangumiID,
		MediaTitle:   in.MediaTitle,
		Year:         in.Year,
		SubscribeID:  in.SubscribeID,
		TargetSeason: in.TargetSeason,
		EpisodeGroup: in.EpisodeGroup,
		PublishTime:  in.PublishTime,
		BeginSeason:  in.BeginSeason,
		EndSeason:    in.EndSeason,
		SeasonList:   in.SeasonList,
		BeginEpisode: in.BeginEpisode,
		EndEpisode:   in.EndEpisode,
		EpisodeList:  in.EpisodeList,
		TotalEpisode: in.TotalEpisode,
	}
}

func fromSDKEpisodeRemapResult(in pluginsdk.EpisodeRemapResult, pluginID string) domain.EpisodeRemapItemResult {
	src := strings.TrimSpace(in.Source)
	if src == "" {
		src = pluginID
	}
	var segs []domain.EpisodeRemapSegment
	if len(in.Segments) > 0 {
		segs = make([]domain.EpisodeRemapSegment, 0, len(in.Segments))
		for _, s := range in.Segments {
			segs = append(segs, domain.EpisodeRemapSegment{
				Season:   s.Season,
				Episodes: append([]int(nil), s.Episodes...),
			})
		}
	}
	return domain.EpisodeRemapItemResult{
		Index:        in.Index,
		Updated:      in.Updated,
		Source:       src,
		BeginSeason:  in.BeginSeason,
		EndSeason:    in.EndSeason,
		SeasonList:   append([]int(nil), in.SeasonList...),
		BeginEpisode: in.BeginEpisode,
		EndEpisode:   in.EndEpisode,
		EpisodeList:  append([]int(nil), in.EpisodeList...),
		TotalEpisode: in.TotalEpisode,
		Segments:     segs,
		Skip:         in.Skip,
	}
}

// DispatchEvent 向声明订阅了对应事件（hooks 或 events）的运行中插件同步投递事件（带单调 seq 与 2s 超时）。
func (m *Manager) DispatchEvent(ctx context.Context, ev pluginsdk.PluginEvent) {
	if ev.Seq == 0 {
		ev.Seq = m.eventSeq.Add(1)
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}
	targets := m.runningEventPlugins(ev.Type)
	for _, mp := range targets {
		mp.mu.RLock()
		rt := mp.runtime
		enabled := mp.enabled
		pid := mp.manifest.ID
		mp.mu.RUnlock()
		if !enabled || rt == nil {
			continue
		}

		evCtx, cancel := context.WithTimeout(ctx, EventDeliveryTimeout)
		err := callPluginJSON(evCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/event", ev, nil)
		cancel()
		if err != nil {
			m.logHost("WARN", "plugin:"+pid, "派发插件事件失败", map[string]any{
				"event_type": ev.Type,
				"error":      err.Error(),
			})
		}
	}
}

// GetPluginUISchema 实现 domain.PluginHostGateway，拉取插件最新声明式 JSON UI Schema。
func (m *Manager) GetPluginUISchema(ctx context.Context, pluginID string) (map[string]any, error) {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return nil, fmt.Errorf("未找到插件: %s", pluginID)
	}
	mp.mu.RLock()
	rt := mp.runtime
	state := mp.state
	manifest := mp.manifest
	mp.mu.RUnlock()

	uiESMAuthorized := m.hasUIESMAccess(mp)
	if state != StateRunning || rt == nil || rt.Client() == nil {
		renderMode := manifest.UI.Mode
		if !uiESMAuthorized && renderMode != pluginsdk.RenderModeJSONSchema {
			renderMode = pluginsdk.RenderModeJSONSchema
		}
		return map[string]any{
			"schema_version":    pluginsdk.UISchemaVersion,
			"plugin_id":         manifest.ID,
			"title":             manifest.Name,
			"subtitle":          manifest.Description,
			"render_mode":       renderMode,
			"ui_esm_authorized": uiESMAuthorized,
			"state":             state,
		}, nil
	}

	callCtx, cancel := withDefaultTimeout(ctx, DefaultInternalCallTimeout)
	defer cancel()
	var schema map[string]any
	if err := callPluginJSON(callCtx, rt.Client(), rt.Token(), http.MethodGet, "/_internal/ui-schema", nil, &schema); err != nil {
		return nil, err
	}
	if schema != nil && !uiESMAuthorized {
		// Fail-Closed：未获 ui:esm 授权时剥离插件在声明式 Schema 中私自注入的任何前端脚本/iframe 入口
		delete(schema, "esm_entry")
		delete(schema, "esm_css")
		delete(schema, "iframe_entry")
		delete(schema, "mount_protocol")
		if rm, ok := schema["render_mode"].(string); ok {
			switch strings.ToLower(strings.TrimSpace(rm)) {
			case pluginsdk.RenderModeESM, pluginsdk.RenderModeHybrid:
				schema["render_mode"] = pluginsdk.RenderModeJSONSchema
			}
		}
		schema["ui_esm_authorized"] = false
	}
	return schema, nil
}

// SanitizePluginActionPath 严格规范化并校验插件动作路径，彻底阻断 ..、编码斜杠/反斜杠及 _internal/_proxy 穿越。
func SanitizePluginActionPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "/" {
		return "/", nil
	}
	if strings.ContainsAny(trimmed, "\\?#\x00\r\n") {
		return "", errors.New("非法的插件动作路径：包含禁止字符")
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] < 0x20 || trimmed[i] == 0x7f {
			return "", errors.New("非法的插件动作路径：包含控制字符")
		}
	}
	lowRaw := strings.ToLower(trimmed)
	if strings.Contains(lowRaw, "%2e") || strings.Contains(lowRaw, "%2f") || strings.Contains(lowRaw, "%5c") {
		return "", errors.New("非法的插件动作路径：禁止编码穿越或编码分隔符")
	}
	if unescaped, err := url.PathUnescape(trimmed); err == nil {
		if strings.ContainsAny(unescaped, "\\?#\x00\r\n") {
			return "", errors.New("非法的插件动作路径：解码后包含禁止字符")
		}
		for _, seg := range strings.Split(unescaped, "/") {
			if seg == "." || seg == ".." {
				return "", errors.New("非法的插件动作路径：禁止路径穿越段")
			}
		}
	}
	for _, seg := range strings.Split(trimmed, "/") {
		if seg == "." || seg == ".." {
			return "", errors.New("非法的插件动作路径：禁止路径穿越段")
		}
	}
	clean := path.Clean("/" + strings.TrimLeft(trimmed, "/"))
	if !strings.HasPrefix(clean, "/") || strings.Contains(clean, "..") {
		return "", errors.New("非法的插件动作路径")
	}
	firstSeg := strings.TrimPrefix(clean, "/")
	if idx := strings.IndexByte(firstSeg, '/'); idx >= 0 {
		firstSeg = firstSeg[:idx]
	}
	lowFirst := strings.ToLower(firstSeg)
	if lowFirst == "_internal" || lowFirst == "_proxy" {
		return "", errors.New("禁止通过动作代理访问插件内部端点")
	}
	return clean, nil
}

// InvokeAction 实现 domain.PluginHostGateway，将 /api/v1/plugin/{id}/action/* 或跨插件 RPC 透传至插件 UDS。
func (m *Manager) InvokeAction(ctx context.Context, pluginID, action string, method string, body []byte, query map[string]string) (int, []byte, string, error) {
	cleanAction, aerr := SanitizePluginActionPath(action)
	if aerr != nil {
		return http.StatusBadRequest, []byte(`{"success":false,"message":"非法的插件动作路径"}`), "application/json; charset=utf-8", aerr
	}
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return http.StatusNotFound, []byte(`{"success":false,"message":"插件不存在"}`), "application/json; charset=utf-8", fmt.Errorf("插件不存在: %s", pluginID)
	}
	mp.mu.RLock()
	rt := mp.runtime
	state := mp.state
	pid := mp.manifest.ID
	mp.mu.RUnlock()

	if state != StateRunning || rt == nil || rt.Client() == nil {
		return http.StatusServiceUnavailable, []byte(`{"success":false,"message":"插件未运行"}`), "application/json; charset=utf-8", fmt.Errorf("插件 %s 当前未运行 (%s)", pid, state)
	}

	targetPath := "/action" + cleanAction
	if cleanedTarget := path.Clean(targetPath); cleanedTarget != "/action" && !strings.HasPrefix(cleanedTarget, "/action/") {
		return http.StatusBadRequest, []byte(`{"success":false,"message":"非法的插件动作路径"}`), "application/json; charset=utf-8", errors.New("动作路径越界拦截")
	}
	targetURL := "http://plugin" + targetPath
	if len(query) > 0 {
		qv := url.Values{}
		for k, v := range query {
			qv.Set(k, v)
		}
		targetURL += "?" + qv.Encode()
	}

	if method == "" {
		method = http.MethodGet
	}
	callCtx, cancel := withDefaultTimeout(ctx, actionTimeoutFor(cleanAction))
	defer cancel()

	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(callCtx, method, targetURL, bodyReader)
	if err != nil {
		return http.StatusInternalServerError, nil, "", err
	}
	req.Header.Set(pluginsdk.HeaderPluginToken, rt.Token())
	req.Header.Set(pluginsdk.HeaderMPPluginToken, rt.Token())
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	ac := actionContextFrom(ctx)
	if ac.Actor != "" {
		req.Header.Set(pluginsdk.HeaderActor, ac.Actor)
	}
	if ac.Role != "" {
		req.Header.Set(pluginsdk.HeaderRole, ac.Role)
	}
	if ac.IsSuperuser {
		req.Header.Set(pluginsdk.HeaderIsSuperuser, "true")
	}
	if ac.TraceID != "" {
		req.Header.Set(pluginsdk.HeaderTraceID, ac.TraceID)
	}
	if ac.CallerPlugin != "" {
		req.Header.Set(pluginsdk.HeaderCallerPlugin, ac.CallerPlugin)
	}
	if ac.CallDepth > 0 {
		req.Header.Set(pluginsdk.HeaderCallDepth, strconv.Itoa(ac.CallDepth))
	}

	resp, err := rt.Client().Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			return http.StatusGatewayTimeout, []byte(`{"success":false,"message":"插件动作执行超时"}`), "application/json; charset=utf-8", fmt.Errorf("插件 %s 动作 %s 执行超时: %w", pid, cleanAction, err)
		}
		return http.StatusBadGateway, []byte(`{"success":false,"message":"插件进程通信失败"}`), "application/json; charset=utf-8", err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, MaxActionResponseBytes+1))
	if err != nil {
		return http.StatusBadGateway, nil, "", err
	}
	if int64(len(respBody)) > MaxActionResponseBytes {
		limitErr := fmt.Errorf("插件 %s 动作 %s 响应体超过上限 (%d bytes)", pid, cleanAction, MaxActionResponseBytes)
		return http.StatusBadGateway, []byte(`{"success":false,"message":"插件动作响应体超过 16MiB 上限"}`), "application/json; charset=utf-8", limitErr
	}
	if resp.StatusCode < 400 && mp.runtimeStatusDirty.Swap(false) {
		m.syncPluginRuntimeStatus(callCtx, mp, rt)
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "application/json; charset=utf-8"
	}
	return resp.StatusCode, respBody, ct, nil
}

// syncPluginRuntimeStatus 在插件通过能力桥更新配置后即时拉取 /_internal/health 同步 enabled / sidebar_nav / cron_jobs，
// 避免宿主需等待下一轮 15s 健康心跳才感知启用态变更。
func (m *Manager) syncPluginRuntimeStatus(ctx context.Context, mp *managedPlugin, rt pluginRuntime) {
	if mp == nil || rt == nil || rt.Client() == nil {
		return
	}
	hCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var hResp pluginsdk.HealthResponse
	if err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodGet, "/_internal/health", nil, &hResp); err != nil || !hResp.OK {
		return
	}
	mp.mu.Lock()
	changed := mp.enabled != hResp.Enabled
	mp.enabled = hResp.Enabled
	if hResp.SidebarNav != nil {
		mp.sidebarNav = hResp.SidebarNav
	}
	if hResp.CronJobs != nil {
		mp.cronJobs = hResp.CronJobs
	}
	pid := mp.manifest.ID
	mp.mu.Unlock()
	if changed {
		m.notifyLifecycle(pid, "config_updated")
	}
}

// ServeAsset 安全托管插件静态资产（/api/v1/plugin/assets/{id}/{relPath...}），支持 ?v=<version>-<sha8> 强缓存。
func (m *Manager) ServeAsset(w http.ResponseWriter, r *http.Request, pluginID, relPath string) {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		http.Error(w, "plugin not found", http.StatusNotFound)
		return
	}
	if strings.Contains(relPath, "..") || strings.Contains(pluginID, "..") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	mp.mu.RLock()
	pluginDir := mp.dir
	manifest := mp.manifest
	mp.mu.RUnlock()

	cleanRel := filepath.Clean("/" + relPath)
	cleanRel = strings.TrimPrefix(cleanRel, "/")
	if cleanRel == "" || cleanRel == "." || strings.HasPrefix(cleanRel, "..") {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	// 严禁对外暴露插件二进制与 manifest 清单本身
	if cleanRel == "manifest.yaml" || cleanRel == filepath.ToSlash(manifest.Binary) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}

	baseReal, err := filepath.EvalSymlinks(pluginDir)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	fullPath := filepath.Join(baseReal, filepath.FromSlash(cleanRel))
	realFile, err := filepath.EvalSymlinks(fullPath)
	if err != nil {
		http.Error(w, "asset not found", http.StatusNotFound)
		return
	}
	relCheck, err := filepath.Rel(baseReal, realFile)
	if err != nil || strings.HasPrefix(relCheck, "..") || filepath.IsAbs(relCheck) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	asset, err := os.Open(realFile)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer asset.Close()
	info, err := asset.Stat()
	if err != nil || info.IsDir() {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}

	// 高危权限 ui:esm 强校验（Fail-Closed）：
	// 除精确匹配 manifest.Icon 的纯光栅卡片图标（不含 SVG/HTML/脚本等主动内容）外，
	// 其余所有自定义前端资产（JS/MJS/CSS/HTML/SVG/JSON/WASM 等）必须同时在 manifest 中声明并获授 ui:esm 权限。
	if !isSafeUnprivilegedIconAsset(baseReal, manifest.Icon, realFile) && !m.hasUIESMAccess(mp) {
		m.logHost("WARN", "plugin:"+manifest.ID, "拦截未获 ui:esm 授权的插件自定义前端资产访问", map[string]any{
			"path":     cleanRel,
			"declared": manifest.HasPermission(pluginsdk.PermUIESM),
		})
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set(pluginsdk.HeaderHostRejectReason, pluginsdk.HostRejectReasonAuth)
		http.Error(w, "plugin lacks ui:esm permission", http.StatusForbidden)
		return
	}

	ext := strings.ToLower(filepath.Ext(realFile))
	ct := mime.TypeByExtension(ext)
	isHTML := false
	isActiveContent := false
	switch ext {
	case ".js", ".mjs":
		ct = "application/javascript; charset=utf-8"
	case ".css":
		ct = "text/css; charset=utf-8"
	case ".html", ".htm", ".xhtml", ".shtml":
		ct = "text/html; charset=utf-8"
		isHTML = true
	case ".json", ".map":
		ct = "application/json; charset=utf-8"
	case ".svg", ".svgz":
		ct = "image/svg+xml"
		isActiveContent = true
	case ".xml", ".mht", ".mhtml", ".swf":
		isActiveContent = true
		if ct == "" {
			ct = "application/octet-stream"
		}
	default:
		if ct == "" {
			ct = "application/octet-stream"
		}
	}

	_, _, _, _, assetsVer, _ := resolvePluginAssetsCached(mp)
	etag := fmt.Sprintf(`W/"%s-%d-%d"`, assetsVer, info.Size(), info.ModTime().Unix())
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
	if w.Header().Get("Access-Control-Allow-Origin") == "" {
		// 仅允许匿名跨域读取只读静态资产，严禁设置 Access-Control-Allow-Credentials: true
		w.Header().Set("Access-Control-Allow-Origin", "*")
	}
	// BUG-091：HTML 允许 inline 供沙箱 iframe 渲染并运行 bridge 脚本，但严格保持无 allow-same-origin 的 opaque origin CSP（即使直接新标签打开也无法执行主站同源脚本）；
	// SVG/XML 等其他主动内容仍强制隔离沙盒与附件下载；正常 .mjs/.js/.css/图片不受影响。
	if isHTML {
		w.Header().Set("Content-Security-Policy", "sandbox allow-scripts allow-forms")
		w.Header().Set("Content-Disposition", "inline")
	} else if isActiveContent {
		w.Header().Set("Content-Security-Policy", "sandbox")
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filepath.Base(realFile)))
	}
	w.Header().Set("ETag", etag)
	qv := r.URL.Query().Get("v")
	if qv != "" && (qv == assetsVer || qv == manifest.Version) {
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "private, no-cache")
	}
	// ServeFile canonicalizes URLs ending in /index.html to ./, but plugin
	// asset URLs identify individual files and do not expose directory indexes.
	// ServeContent keeps the URL intact and handles conditional/range requests.
	http.ServeContent(w, r, info.Name(), info.ModTime(), asset)
}

type cronFlightEntry struct {
	token  uint64
	cancel context.CancelFunc
}

func cronFlightKey(pluginID, jobID string) string {
	return strings.ToLower(strings.TrimSpace(pluginID)) + ":" + strings.TrimSpace(jobID)
}

func (m *Manager) tryAcquireCronFlight(pluginID, jobID string, cancel context.CancelFunc) (string, uint64, bool) {
	key := cronFlightKey(pluginID, jobID)
	m.cronInFlightMu.Lock()
	defer m.cronInFlightMu.Unlock()
	if m.cronInFlight == nil {
		m.cronInFlight = make(map[string]cronFlightEntry)
	}
	if _, busy := m.cronInFlight[key]; busy {
		return key, 0, false
	}
	m.cronInFlightSeq++
	tok := m.cronInFlightSeq
	m.cronInFlight[key] = cronFlightEntry{
		token:  tok,
		cancel: cancel,
	}
	return key, tok, true
}

func (m *Manager) releaseCronFlight(key string, token uint64) {
	m.cronInFlightMu.Lock()
	if entry, ok := m.cronInFlight[key]; ok && entry.token == token {
		delete(m.cronInFlight, key)
	}
	m.cronInFlightMu.Unlock()
}

func (m *Manager) clearPluginCronInFlight(pluginID string) {
	prefix := strings.ToLower(strings.TrimSpace(pluginID)) + ":"
	if prefix == ":" {
		return
	}
	var cancels []context.CancelFunc
	m.cronInFlightMu.Lock()
	for k, entry := range m.cronInFlight {
		if strings.HasPrefix(k, prefix) {
			if entry.cancel != nil {
				cancels = append(cancels, entry.cancel)
			}
			delete(m.cronInFlight, k)
		}
	}
	m.cronInFlightMu.Unlock()
	for _, c := range cancels {
		c()
	}
}

// TriggerCron 立即触发指定插件的某个定时任务（按 pluginID+jobID 单飞互斥，运行中跳过重入）。
func (m *Manager) TriggerCron(ctx context.Context, pluginID, jobID string) error {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return fmt.Errorf("未找到插件: %s", pluginID)
	}
	mp.mu.RLock()
	rt := mp.runtime
	state := mp.state
	canonicalID := mp.manifest.ID
	mp.mu.RUnlock()
	if state != StateRunning || rt == nil || rt.Client() == nil {
		return fmt.Errorf("插件 %s 未运行", pluginID)
	}
	callCtx, cancel := withDefaultTimeout(ctx, DefaultCronTimeout)
	flightKey, flightToken, acquired := m.tryAcquireCronFlight(canonicalID, jobID, cancel)
	if !acquired {
		cancel()
		m.logHost("WARN", "plugin:"+canonicalID, "定时任务正在执行中，跳过并发重入", map[string]any{
			"job_id":  jobID,
			"skipped": true,
		})
		return fmt.Errorf("%w: %s/%s", ErrCronJobRunning, canonicalID, jobID)
	}
	defer func() {
		cancel()
		m.releaseCronFlight(flightKey, flightToken)
	}()
	return callPluginJSON(callCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/cron/"+url.PathEscape(jobID), pluginsdk.CronTriggerRequest{
		JobID:     jobID,
		Triggered: time.Now().Format(time.RFC3339),
	}, nil)
}

func (m *Manager) runCronLoop(ctx context.Context) {
	defer close(m.cronDone)
	interval := m.cronTickInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	lastFiredMinute := make(map[string]string)
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			m.tickCronOnce(ctx, now, lastFiredMinute)
		}
	}
}

// tickCronOnce 执行单次 Cron 调度扫描（按分钟去重并按 (pluginID, jobID) 单飞防跨分钟重入）。
func (m *Manager) tickCronOnce(ctx context.Context, now time.Time, lastFiredMinute map[string]string) {
	minuteKey := now.Format("200601021504")
	snaps := m.listPluginRuntimeSnapshots()
	for _, s := range snaps {
		if s.state != StateRunning || !s.enabled {
			continue
		}
		for _, job := range s.cronJobs {
			if strings.TrimSpace(job.Expr) == "" {
				continue
			}
			sched, err := parseCronExpr(job.Expr)
			if err != nil || !sched.Matches(now) {
				continue
			}
			fireKey := s.id + ":" + job.ID
			if lastFiredMinute[fireKey] == minuteKey {
				continue
			}

			mp := m.findPlugin(s.id)
			if mp == nil {
				continue
			}
			mp.mu.RLock()
			rt := mp.runtime
			state := mp.state
			enabled := mp.enabled
			canonicalID := mp.manifest.ID
			mp.mu.RUnlock()
			if state != StateRunning || !enabled || rt == nil || rt.Client() == nil {
				continue
			}

			cCtx, cancel := context.WithTimeout(ctx, DefaultCronTimeout)
			flightKey, flightToken, acquired := m.tryAcquireCronFlight(canonicalID, job.ID, cancel)
			lastFiredMinute[fireKey] = minuteKey
			if !acquired {
				cancel()
				m.logHost("WARN", "plugin:"+canonicalID, "定时任务上一轮仍在执行中，跳过本次跨分钟触发", map[string]any{
					"job_id":  job.ID,
					"minute":  minuteKey,
					"skipped": true,
				})
				continue
			}
			go func(pid, jid, fKey string, fTok uint64, runRT pluginRuntime, runCtx context.Context, runCancel context.CancelFunc) {
				defer func() {
					runCancel()
					m.releaseCronFlight(fKey, fTok)
				}()
				if err := callPluginJSON(runCtx, runRT.Client(), runRT.Token(), http.MethodPost, "/_internal/cron/"+url.PathEscape(jid), pluginsdk.CronTriggerRequest{
					JobID:     jid,
					Triggered: now.Format(time.RFC3339),
				}, nil); err != nil {
					if ctx.Err() == nil {
						m.logHost("ERROR", "plugin:"+pid, "定时任务执行失败", map[string]any{
							"job_id": jid,
							"error":  err.Error(),
						})
					}
				}
			}(canonicalID, job.ID, flightKey, flightToken, rt, cCtx, cancel)
		}
	}
}

// GetPluginConfig 读取指定插件配置（供 L4 /api/v1/plugin/{id} GET 兼容使用）。
func (m *Manager) GetPluginConfig(ctx context.Context, pluginID string) (map[string]any, error) {
	ns := pluginID
	if mp := m.findPlugin(pluginID); mp != nil {
		ns = mp.getManifest().StorageNamespace
	}
	return m.getConfig(ctx, ns)
}

// SavePluginConfig 保存配置并实时向运行中插件重发 Init 热生效；若 Init 失败自动回滚至旧配置与旧内存快照。
// B-12：加持 pluginOpLock 与 Start/Stop/Restart/Uninstall 严格串行，并校验 runtime 实例代际，
// 杜绝并发重启/卸载导致误回滚或旧 Init 响应污染新实例。
func (m *Manager) SavePluginConfig(ctx context.Context, pluginID string, cfg map[string]any) error {
	canonicalID := strings.TrimSpace(pluginID)
	if initial := m.findPlugin(pluginID); initial != nil {
		canonicalID = initial.getManifest().ID
	}
	opLock := m.pluginOpLock(canonicalID)
	opLock.Lock()
	defer opLock.Unlock()

	mp := m.findPlugin(canonicalID)
	ns := canonicalID
	if mp != nil {
		ns = mp.getManifest().StorageNamespace
	}
	cfgLock := m.pluginInstallLock("cfg:" + strings.ToLower(strings.TrimSpace(ns)))
	cfgLock.Lock()
	defer cfgLock.Unlock()

	// BUG-252：读取旧配置快照失败时必须 fail-closed 立即中止保存，严禁以空 map 作为回滚快照覆盖持久化旧配置。
	oldCfg, oldErr := m.getConfig(ctx, ns)
	if oldErr != nil {
		return fmt.Errorf("读取插件 %s 旧配置快照失败，中止保存: %w", pluginID, oldErr)
	}
	if oldCfg == nil {
		oldCfg = map[string]any{}
	}
	oldSnapshot := deepCloneJSONMap(oldCfg)

	if err := m.saveConfig(ctx, ns, cfg); err != nil {
		return err
	}
	if mp == nil {
		return nil
	}
	mp.mu.RLock()
	rt := mp.runtime
	gen := mp.runtimeGen
	state := mp.state
	manifest := mp.manifest
	uninstalled := mp.uninstalled
	mp.mu.RUnlock()
	if uninstalled {
		return nil
	}
	if state == StateRunning && rt != nil && rt.Client() != nil {
		dataDir, tempDir, _ := ensurePluginPrivateDirs(m.configDir(), manifest.ID)
		initCtx, initCancel := withDefaultTimeout(ctx, DefaultInternalCallTimeout)
		defer initCancel()
		var initResp pluginsdk.InitResponse
		var initFailErr error
		if err := callPluginJSON(initCtx, rt.Client(), rt.Token(), http.MethodPost, "/_internal/init", pluginsdk.InitRequest{
			PluginID:         manifest.ID,
			StorageNamespace: manifest.StorageNamespace,
			Superuser:        m.cfg.Superuser,
			CoreVersion:      m.cfg.CoreVersion,
			HostHooks:        pluginsdk.SupportedHooks(),
			DataDir:          dataDir,
			TempDir:          tempDir,
			Config:           cfg,
			HostFeatures:     m.HostFeatures(),
		}, &initResp); err != nil {
			initFailErr = err
		} else if !initResp.OK {
			// BUG-255：热更新 InitResponse.OK == false 明确视为拒绝配置并回滚
			msg := strings.TrimSpace(initResp.Message)
			if msg == "" {
				msg = "插件拒绝应用新配置 (ok=false)"
			}
			initFailErr = fmt.Errorf("插件 %s 配置热更新被拒绝: %s", manifest.ID, msg)
		}

		// 校验 runtime 实例指针与代际是否仍为同一运行实例，防并发退出/替换/卸载误回滚或污染新实例
		mp.mu.Lock()
		sameRuntime := !mp.uninstalled && mp.runtime == rt && mp.runtimeGen == gen && mp.state == StateRunning
		if initFailErr != nil {
			mp.mu.Unlock()
			if !sameRuntime {
				return initFailErr
			}
			// BUG-106 / BUG-252：init 失败立即回滚持久化配置与内存快照；回滚失败合并报错告警，不静默吞错
			if rbErr := m.saveConfig(context.Background(), ns, oldSnapshot); rbErr != nil {
				m.logHost("ERROR", "plugin:"+manifest.ID, "热更新配置失败且回滚旧配置失败", map[string]any{
					"init_error":     initFailErr.Error(),
					"rollback_error": rbErr.Error(),
				})
				return fmt.Errorf("%w（且回滚旧配置失败: %v）", initFailErr, rbErr)
			}
			return initFailErr
		}
		if sameRuntime {
			mp.enabled = initResp.Enabled
			if initResp.SidebarNav != nil {
				mp.sidebarNav = initResp.SidebarNav
			}
			if initResp.CronJobs != nil {
				mp.cronJobs = initResp.CronJobs
			}
		}
		mp.mu.Unlock()
		if sameRuntime {
			m.notifyLifecycle(manifest.ID, "config_updated")
		}
	}
	return nil
}

func deepCloneJSONMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return map[string]any{}
	}
	raw, err := json.Marshal(src)
	if err != nil {
		cp := make(map[string]any, len(src))
		for k, v := range src {
			cp[k] = v
		}
		return cp
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

// ---------------- 内部辅助方法 ----------------

func (m *Manager) findPlugin(id string) *managedPlugin {
	clean := strings.TrimSpace(id)
	if clean == "" {
		return nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if mp, ok := m.plugins[clean]; ok {
		return mp
	}
	for k, mp := range m.plugins {
		if strings.EqualFold(k, clean) {
			return mp
		}
	}
	return nil
}

func (m *Manager) runningHookPlugins(hook string) []*managedPlugin {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var targets []*managedPlugin
	for _, mp := range m.plugins {
		mp.mu.RLock()
		ok := mp.state == StateRunning && mp.enabled && mp.runtime != nil && mp.manifest.HasHook(hook)
		mp.mu.RUnlock()
		if ok && (hook == pluginsdk.HookTMDBMetadata || hook == pluginsdk.HookMediaCorrection) {
			ok = m.isPermissionGranted(mp, pluginsdk.PermMetadataRead)
		}
		if ok {
			targets = append(targets, mp)
		}
	}
	sort.Slice(targets, func(i, j int) bool {
		mi := targets[i].getManifest()
		mj := targets[j].getManifest()
		if mi.Order != mj.Order {
			return mi.Order < mj.Order
		}
		return mi.ID < mj.ID
	})
	return targets
}

func (m *Manager) registerPluginToken(mp *managedPlugin, token string) {
	m.mu.Lock()
	m.tokenIndex[token] = mp
	m.mu.Unlock()
}

func (m *Manager) unregisterPluginToken(token string) {
	m.mu.Lock()
	delete(m.tokenIndex, token)
	m.mu.Unlock()
}

func (m *Manager) logHost(level, scope, msg string, fields map[string]any) {
	if m.caps.LogSink != nil {
		m.caps.LogSink.WritePluginLog(scope, level, SanitizeLogText(msg), sanitizeFields(fields))
	}
}

func (m *Manager) getKV(ctx context.Context, ns, key string) (any, bool, error) {
	if m.caps.KV != nil {
		return m.caps.KV.GetPluginData(ctx, ns, key)
	}
	v, ok := m.memStore.GetPluginData(ns, key)
	return v, ok, nil
}

func (m *Manager) setKV(ctx context.Context, ns, key string, val any) error {
	if m.caps.KV != nil {
		return m.caps.KV.SetPluginData(ctx, ns, key, val)
	}
	m.memStore.SetPluginData(ns, key, val)
	return nil
}

func (m *Manager) deleteKV(ctx context.Context, ns, key string) error {
	if m.caps.KV != nil {
		return m.caps.KV.DeletePluginData(ctx, ns, key)
	}
	m.memStore.DeletePluginData(ns, key)
	return nil
}

func (m *Manager) deleteAllKV(ctx context.Context, ns string) error {
	if m.caps.KV != nil {
		return m.caps.KV.DeleteAllPluginData(ctx, ns)
	}
	m.memStore.DeleteAllPluginData(ns)
	return nil
}

func (m *Manager) getConfig(ctx context.Context, ns string) (map[string]any, error) {
	if m.caps.Config != nil {
		cfg, err := m.caps.Config.GetPluginConfig(ctx, ns)
		if err != nil {
			return nil, err
		}
		if cfg == nil {
			return map[string]any{}, nil
		}
		return cfg, nil
	}
	return m.memStore.GetPluginConfig(ns), nil
}

func (m *Manager) saveConfig(ctx context.Context, ns string, cfg map[string]any) error {
	if m.caps.Config != nil {
		return m.caps.Config.SavePluginConfig(ctx, ns, cfg)
	}
	m.memStore.SavePluginConfig(ns, cfg)
	return nil
}

func (m *Manager) deleteConfig(ctx context.Context, ns string) error {
	if m.caps.Config != nil {
		return m.caps.Config.DeletePluginConfig(ctx, ns)
	}
	m.memStore.DeletePluginConfig(ns)
	return nil
}
