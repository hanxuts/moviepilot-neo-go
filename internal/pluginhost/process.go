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
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// 插件进程状态常量（对齐 domain.PluginInfo.State，新增 starting / missing_deps）。
const (
	StateStarting    = "starting"
	StateRunning     = "running"
	StateStopped     = "stopped"
	StateCrashed     = "crashed"
	StateCircuitOpen = "circuit_open"
	StateMissingDeps = "missing_deps"
)

// ErrMissingDependencies 标识插件缺少 manifest.requires.binaries 中声明的外部可执行依赖。
var ErrMissingDependencies = errors.New("缺少外部二进制依赖")

// ErrIncompatibleBinaryArch 标识插件二进制架构与当前宿主不匹配（如跨架构迁移 /config）。
var ErrIncompatibleBinaryArch = errors.New("插件二进制架构与当前宿主不匹配")

type managedPlugin struct {
	mu                 sync.RWMutex
	dir                string
	manifest           pluginsdk.Manifest
	state              string
	enabled            bool
	runtime            pluginRuntime
	runtimeGen         uint64
	startedAt          time.Time
	consecutiveCrashes int
	lastError          string
	sidebarNav         []pluginsdk.SidebarNavItem
	cronJobs           []pluginsdk.CronJobSpec
	wantRunning        bool
	watchdogCancel     context.CancelFunc
	watchdogDone       chan struct{}

	// 生命周期取消与卸载守卫（BUG-212 / BUG-249 / BUG-250）
	launchCancel       context.CancelFunc
	launchAborted      bool
	uninstalled        bool
	runtimeStatusDirty atomic.Bool

	// 阶段 A/B/C 新增状态字段
	grants          *PluginGrantRecord
	meta            InstalledPluginMeta
	missingBinaries []string
	resolvedBins    map[string]string
	proxySem        chan struct{}
	eventCh         chan pluginsdk.PluginEvent
	eventCancel     context.CancelFunc
	eventDone       chan struct{}

	// 静态资产探测缓存（避免高频详情/列表读取反复 os.Stat 与文件 SHA-256 哈希）
	assetsGen         uint64
	assetsCached      bool
	cachedHasESM      bool
	cachedESMEntry    string
	cachedESMCSS      string
	cachedIframeEntry string
	cachedAssetsV     string
	cachedIcon        string
}

func newManagedPlugin(dir string, m pluginsdk.Manifest) *managedPlugin {
	return &managedPlugin{
		dir:        dir,
		manifest:   m,
		state:      StateStopped,
		sidebarNav: append([]pluginsdk.SidebarNavItem(nil), m.SidebarNav...),
		cronJobs:   append([]pluginsdk.CronJobSpec(nil), m.CronJobs...),
		proxySem:   make(chan struct{}, m.EffectiveMaxConcurrency()),
	}
}

func (mp *managedPlugin) getManifest() pluginsdk.Manifest {
	mp.mu.RLock()
	defer mp.mu.RUnlock()
	return mp.manifest
}

func (mp *managedPlugin) invalidateAssetsCacheLocked() {
	mp.assetsGen++
	mp.assetsCached = false
	mp.cachedHasESM = false
	mp.cachedESMEntry = ""
	mp.cachedESMCSS = ""
	mp.cachedIframeEntry = ""
	mp.cachedAssetsV = ""
	mp.cachedIcon = ""
}

// allowedPluginHostEnvKeys 定义允许透传给插件子进程的最小安全基础环境变量白名单（严禁全量继承 os.Environ() 泄露宿主密钥）。
var allowedPluginHostEnvKeys = []string{
	"PATH",
	"HOME",
	"USER",
	"LOGNAME",
	"LANG",
	"LC_ALL",
	"LC_CTYPE",
	"TZ",
	"SSL_CERT_FILE",
	"SSL_CERT_DIR",
	"SYSTEMROOT",
	"COMSPEC",
}

// pluginSoftGoMemLimitMB 根据插件声明的进程组 RSS 看门狗上限推导保守的 Go 软内存上限（MiB），
// 防止轻量插件在宿主机大内存环境下无约束扩张堆导致多个插件子进程合计常驻过高。
func pluginSoftGoMemLimitMB(maxMemoryMB int) int {
	if maxMemoryMB <= 0 {
		maxMemoryMB = pluginsdk.DefaultMaxMemoryMB
	}
	soft := maxMemoryMB / 8
	if soft < 32 {
		soft = 32
	}
	if soft > 128 {
		soft = 128
	}
	// 当插件显式声明极小配额时，软上限不超过硬配额的 75%（下限 16MiB）。
	hardCap := (maxMemoryMB * 3) / 4
	if hardCap < 16 {
		hardCap = 16
	}
	if soft > hardCap {
		soft = hardCap
	}
	return soft
}

func buildPluginChildEnv(
	manifest pluginsdk.Manifest,
	sockPath, hostSocketPath, token, pluginDir, dataDir, tempDir, coreVersion string,
	resolvedBins map[string]string,
) []string {
	env := make([]string, 0, len(allowedPluginHostEnvKeys)+18+len(resolvedBins))
	for _, k := range allowedPluginHostEnvKeys {
		if v := os.Getenv(k); v != "" {
			env = append(env, k+"="+v)
		}
	}
	if tempDir != "" {
		env = append(env, "TMPDIR="+tempDir, "TEMP="+tempDir, "TMP="+tempDir)
	}
	softMemMB := pluginSoftGoMemLimitMB(manifest.EffectiveMaxMemoryMB())
	env = append(env,
		fmt.Sprintf("GOMEMLIMIT=%dMiB", softMemMB),
		"GOGC=50",
		pluginsdk.EnvPluginID+"="+manifest.ID,
		pluginsdk.EnvPluginSocket+"="+sockPath,
		pluginsdk.EnvHostSocket+"="+hostSocketPath,
		pluginsdk.EnvHostToken+"="+token,
		pluginsdk.EnvPluginDir+"="+pluginDir,
		pluginsdk.EnvParentWatch+"=stdin",
		pluginsdk.EnvPluginDataDir+"="+dataDir,
		pluginsdk.EnvPluginTempDir+"="+tempDir,
		pluginsdk.EnvCoreVersion+"="+coreVersion,
	)
	for binName, absBin := range resolvedBins {
		env = append(env, formatBinaryEnvVar(pluginsdk.EnvPluginBinPref, binName)+"="+absBin)
	}
	return env
}

func generateScopedToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func makeUnixHTTPClientAndTransport(socketPath string, timeout time.Duration) (*http.Client, *http.Transport) {
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     60 * time.Second,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
	}, tr
}

func resolvePluginSocketPath(runDir, pluginID string) string {
	// Unix Domain Socket 在 macOS 下最大路径 104 字节，使用短哈希文件名防超长失败。
	h := sha256.Sum256([]byte(pluginID + ":" + fmt.Sprintf("%d", time.Now().UnixNano())))
	short := hex.EncodeToString(h[:6])
	return filepath.Join(runDir, "p-"+short+".sock")
}

// launchOnce 探测外部二进制依赖、准备私有目录、写入 pidfile、拉起单次子进程并完成健康握手与 Init 下发。
func (m *Manager) launchOnce(ctx context.Context, mp *managedPlugin) (chan error, error) {
	mp.mu.RLock()
	manifest := mp.manifest
	pluginDir := mp.dir
	mp.mu.RUnlock()

	// B2：探测外部二进制依赖（优先插件 bin/，其次 PATH）
	resolvedBins, missingBins := probeRequiredBinaries(pluginDir, manifest.Requires.Binaries)
	mp.mu.Lock()
	mp.resolvedBins = resolvedBins
	mp.missingBinaries = missingBins
	mp.mu.Unlock()
	if len(missingBins) > 0 {
		msg := "依赖缺失：" + strings.Join(missingBins, ", ")
		mp.mu.Lock()
		mp.state = StateMissingDeps
		mp.lastError = msg
		mp.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrMissingDependencies, msg)
	}

	// 检查核心版本兼容性
	if ok, reason := pluginsdk.IsCoreVersionCompatible(m.cfg.CoreVersion, manifest.MinCoreVersion, manifest.MaxCoreVersion); !ok {
		return nil, fmt.Errorf("插件 %s 版本不兼容: %s", manifest.ID, reason)
	}

	binPath := filepath.Join(pluginDir, filepath.FromSlash(manifest.Binary))
	info, err := os.Stat(binPath)
	if err != nil {
		return nil, fmt.Errorf("插件二进制不存在 (%s): %w", binPath, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("插件二进制路径是目录: %s", binPath)
	}
	if err := VerifyBinaryArchHeader(binPath, runtime.GOOS, runtime.GOARCH); err != nil {
		return nil, fmt.Errorf("%w: 插件 %s 当前宿主平台为 %s/%s，请重新安装匹配架构版本 (%v)",
			ErrIncompatibleBinaryArch, manifest.ID, runtime.GOOS, runtime.GOARCH, err)
	}

	// B3：准备插件持久化数据目录与临时目录
	dataDir, tempDir, err := ensurePluginPrivateDirs(m.configDir(), manifest.ID)
	if err != nil {
		return nil, fmt.Errorf("准备插件私有目录失败: %w", err)
	}

	// BUG-252：严格区分未配置与读取失败；拉起前读取配置，若持久化失败立即 fail-closed 中止启动，绝不以空配置启动插件。
	storedCfg, err := m.getConfig(ctx, manifest.StorageNamespace)
	if err != nil {
		return nil, fmt.Errorf("读取插件 %s 持久化配置失败: %w", manifest.ID, err)
	}
	if storedCfg == nil {
		storedCfg = map[string]any{}
	}

	// 启动前再次检查是否已被停止/卸载/宿主关闭
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if m.isClosed() {
		return nil, ErrManagerClosed
	}
	mp.mu.RLock()
	abortedBeforeStart := mp.launchAborted || mp.uninstalled
	mp.mu.RUnlock()
	if abortedBeforeStart {
		return nil, context.Canceled
	}

	token, err := generateScopedToken()
	if err != nil {
		return nil, fmt.Errorf("生成 Scoped Token 失败: %w", err)
	}
	sockPath := resolvePluginSocketPath(m.runDir, manifest.ID)
	_ = os.Remove(sockPath)

	cmd := exec.Command(binPath)
	cmd.Dir = pluginDir
	configureCmdProcessGroup(cmd)

	cmd.Env = buildPluginChildEnv(manifest, sockPath, m.hostSocketPath, token, pluginDir, dataDir, tempDir, m.cfg.CoreVersion, resolvedBins)

	// A5 孤儿进程第一层保险：宿主持有 StdinPipe 写端，宿主被 kill -9 时内核自动关闭写端触发子进程 EOF 退出
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("创建 stdin 管道失败: %w", err)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return nil, fmt.Errorf("创建 stdout 管道失败: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return nil, fmt.Errorf("创建 stderr 管道失败: %w", err)
	}

	// 注册 token 索引，供子进程初始化阶段就能合法回查宿主
	m.registerPluginToken(mp, token)

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		m.unregisterPluginToken(token)
		return nil, fmt.Errorf("拉起插件子进程失败: %w", err)
	}

	pid := cmd.Process.Pid
	startTicks, _ := lookupProcessStartTicks(pid)
	// A5 孤儿进程第二层保险：写 <pidDir>/<id>.json（含 BootID 与 StartTicks 指纹）供宿主崩溃重启安全回收进程组
	_ = writePIDRecord(m.pidDir, pidRecord{
		PluginID:   manifest.ID,
		PID:        pid,
		PGID:       pid,
		ExePath:    binPath,
		StartedAt:  time.Now().UTC(),
		BootID:     currentHostBootID(),
		StartTicks: startTicks,
	})

	// 管道异步汇入 NeoLog v2 专属板块 plugin:<id>
	go pipePluginOutput(manifest.ID, "stdout", "INFO", stdoutPipe, m.caps.LogSink)
	go pipePluginOutput(manifest.ID, "stderr", "ERROR", stderrPipe, m.caps.LogSink)

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	// 不在 UDS 客户端设死总 Timeout（曾硬编码 35s 导致长耗时动作如榜单抓取 /run 与定时任务被 502 强断），
	// 统一由每次调用的 context.Context 分级控制截止时间（连接拨号保持 3s 超时）。
	client, transport := makeUnixHTTPClientAndTransport(sockPath, 0)

	cleanupFailedLaunch := func() {
		_ = stdinPipe.Close()
		killProcessGroup(cmd)
		<-waitCh
		removePIDRecord(m.pidDir, manifest.ID)
		m.unregisterPluginToken(token)
		_ = os.Remove(sockPath)
	}

	// 等待插件 socket 就绪并发起 /_internal/health 握手
	readyDeadline := time.NewTimer(m.cfg.StartTimeout)
	defer readyDeadline.Stop()
	ticker := time.NewTicker(30 * time.Millisecond)
	defer ticker.Stop()

	var healthResp pluginsdk.HealthResponse
	handshakeOK := false
	for !handshakeOK {
		select {
		case exitErr := <-waitCh:
			_ = stdinPipe.Close()
			removePIDRecord(m.pidDir, manifest.ID)
			m.unregisterPluginToken(token)
			_ = os.Remove(sockPath)
			return nil, fmt.Errorf("插件在握手就绪前提前退出: %v", exitErr)
		case <-ctx.Done():
			cleanupFailedLaunch()
			return nil, ctx.Err()
		case <-readyDeadline.C:
			cleanupFailedLaunch()
			return nil, fmt.Errorf("等待插件 %s 握手超时 (%s)", manifest.ID, m.cfg.StartTimeout)
		case <-ticker.C:
			hCtx, hCancel := context.WithTimeout(ctx, 500*time.Millisecond)
			err := callPluginJSON(hCtx, client, token, http.MethodGet, "/_internal/health", nil, &healthResp)
			hCancel()
			if err == nil && healthResp.OK {
				handshakeOK = true
			}
		}
	}

	// 向插件下发 /_internal/init（使用已严格读取的 storedCfg，遵守上层 launchCtx 取消语义）
	initCtx, initCancel := context.WithTimeout(ctx, 5*time.Second)
	var initResp pluginsdk.InitResponse
	initErr := callPluginJSON(initCtx, client, token, http.MethodPost, "/_internal/init", pluginsdk.InitRequest{
		PluginID:         manifest.ID,
		StorageNamespace: manifest.StorageNamespace,
		Superuser:        m.cfg.Superuser,
		CoreVersion:      m.cfg.CoreVersion,
		HostHooks:        pluginsdk.SupportedHooks(),
		DataDir:          dataDir,
		TempDir:          tempDir,
		Config:           storedCfg,
		HostFeatures:     m.HostFeatures(),
	}, &initResp)
	initCancel()
	if initErr != nil {
		cleanupFailedLaunch()
		return nil, fmt.Errorf("插件 %s 初始化失败: %w", manifest.ID, initErr)
	}
	// BUG-255：InitResponse.OK == false 明确视为初始化失败（与 OK=true, Enabled=false 合法禁用态区分）
	if !initResp.OK {
		cleanupFailedLaunch()
		msg := strings.TrimSpace(initResp.Message)
		if msg == "" {
			msg = "插件拒绝初始化 (ok=false)"
		}
		return nil, fmt.Errorf("插件 %s 初始化被拒绝: %s", manifest.ID, msg)
	}

	rt := &binaryRuntime{
		cmd:        cmd,
		stdinPipe:  stdinPipe,
		socketPath: sockPath,
		token:      token,
		client:     client,
		transport:  transport,
		pid:        pid,
		pgid:       pid,
	}

	// BUG-249 / BUG-250：登记 runtime 前做最终原子守卫；若期间已被 Stop/Uninstall/Shutdown 取消，则立即回收子进程且绝不标 running
	mp.mu.Lock()
	if ctx.Err() != nil || mp.launchAborted || mp.uninstalled || m.isClosed() {
		mp.mu.Unlock()
		cleanupFailedLaunch()
		if m.isClosed() {
			return nil, ErrManagerClosed
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, context.Canceled
	}
	evCh, evCancel, evDone := m.startPluginEventWorker(mp)
	oldEvCancel := mp.eventCancel
	oldEvDone := mp.eventDone
	mp.runtime = rt
	mp.runtimeGen++
	mp.startedAt = time.Now()
	mp.state = StateRunning
	mp.enabled = initResp.Enabled
	mp.lastError = ""
	mp.proxySem = make(chan struct{}, manifest.EffectiveMaxConcurrency())
	mp.eventCh = evCh
	mp.eventCancel = evCancel
	mp.eventDone = evDone
	if initResp.SidebarNav != nil {
		mp.sidebarNav = initResp.SidebarNav
	}
	if initResp.CronJobs != nil {
		mp.cronJobs = initResp.CronJobs
	}
	mp.mu.Unlock()

	if oldEvCancel != nil {
		oldEvCancel()
		if oldEvDone != nil {
			<-oldEvDone
		}
	}

	m.logHost("INFO", "plugin:"+manifest.ID, "插件子进程已就绪", map[string]any{
		"pid":     pid,
		"version": manifest.Version,
		"enabled": initResp.Enabled,
	})
	return waitCh, nil
}

// runWatchdog 监控单个插件的运行态、周期健康检查、进程组内存看门狗（A7）、崩溃指数退避重启与连崩 3 次熔断。
func (m *Manager) runWatchdog(wdCtx context.Context, mp *managedPlugin, initialWait chan error, wdDone chan struct{}) {
	defer close(wdDone)
	waitCh := initialWait

	for {
		if waitCh == nil {
			mp.mu.RLock()
			crashes := mp.consecutiveCrashes
			pid := mp.manifest.ID
			mp.mu.RUnlock()

			if crashes >= m.cfg.MaxConsecutiveCrashes {
				mp.mu.Lock()
				mp.state = StateCircuitOpen
				mp.wantRunning = false
				if mp.lastError == "" {
					mp.lastError = fmt.Sprintf("连续崩溃 %d 次，已触发熔断停止重启", crashes)
				}
				mp.mu.Unlock()
				m.logHost("ERROR", "plugin:"+pid, "插件连续崩溃触发熔断标红", map[string]any{
					"consecutive_crashes": crashes,
				})
				m.notifyLifecycle(pid, "circuit_open")
				return
			}

			backoff := m.cfg.RestartBaseBackoff
			for i := 1; i < crashes; i++ {
				backoff *= 2
				if backoff > m.cfg.RestartMaxBackoff {
					backoff = m.cfg.RestartMaxBackoff
					break
				}
			}
			m.logHost("WARN", "plugin:"+pid, "插件异常退出，指数退避后重启", map[string]any{
				"backoff_ms":          backoff.Milliseconds(),
				"consecutive_crashes": crashes,
			})

			timer := time.NewTimer(backoff)
			select {
			case <-wdCtx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}

			if m.isClosed() {
				return
			}
			var err error
			waitCh, err = m.launchOnce(wdCtx, mp)
			if err != nil {
				if wdCtx.Err() != nil || m.isClosed() {
					return
				}
				if errors.Is(err, ErrMissingDependencies) {
					return
				}
				if errors.Is(err, ErrIncompatibleBinaryArch) {
					mp.mu.Lock()
					mp.state = StateCrashed
					mp.wantRunning = false
					mp.lastError = err.Error()
					mp.mu.Unlock()
					m.logHost("ERROR", "plugin:"+pid, "插件二进制架构与当前宿主不匹配，已停止自动重启", map[string]any{
						"error": err.Error(),
					})
					return
				}
				mp.mu.Lock()
				mp.consecutiveCrashes++
				mp.state = StateCrashed
				mp.lastError = err.Error()
				crashesNow := mp.consecutiveCrashes
				mp.mu.Unlock()
				m.logHost("ERROR", "plugin:"+pid, "插件重启失败", map[string]any{
					"error":               err.Error(),
					"consecutive_crashes": crashesNow,
				})
				continue
			}
		}

		// 运行期健康心跳 + 进程组内存配额巡检
		healthTicker := time.NewTicker(m.cfg.HealthInterval)
		resTicker := time.NewTicker(m.cfg.ResourceCheckInterval)
		healthFails := 0
		rssExceedCount := 0
	monitorLoop:
		for {
			select {
			case <-wdCtx.Done():
				healthTicker.Stop()
				resTicker.Stop()
				m.stopChildProcess(mp, waitCh)
				return

			case exitErr := <-waitCh:
				healthTicker.Stop()
				resTicker.Stop()
				m.cleanupAfterExit(mp, exitErr)
				waitCh = nil
				break monitorLoop

			case <-resTicker.C:
				mp.mu.RLock()
				rt := mp.runtime
				manifest := mp.manifest
				mp.mu.RUnlock()
				if rt == nil || rt.PGID() <= 1 {
					continue
				}
				maxMB := manifest.EffectiveMaxMemoryMB()
				rssBytes, nextCnt, exceeded, sampleErr := checkMemoryQuota(rt.PGID(), maxMB, rssExceedCount)
				if sampleErr != nil {
					continue
				}
				rssExceedCount = nextCnt
				if rssExceedCount > 0 {
					m.logHost("WARN", "plugin:"+manifest.ID, "检测到插件进程组内存超过配额", map[string]any{
						"rss_mb":          fmt.Sprintf("%.1f", float64(rssBytes)/(1024*1024)),
						"limit_mb":        maxMB,
						"consecutive_hit": rssExceedCount,
					})
				}
				if exceeded {
					memErr := formatMemoryExceededError(rssBytes, maxMB)
					m.logHost("ERROR", "plugin:"+manifest.ID, memErr.Error(), map[string]any{
						"pgid":     rt.PGID(),
						"limit_mb": maxMB,
					})
					rt.Kill()
					<-waitCh
					healthTicker.Stop()
					resTicker.Stop()
					m.cleanupAfterExit(mp, memErr)
					waitCh = nil
					break monitorLoop
				}

			case <-healthTicker.C:
				mp.mu.RLock()
				rt := mp.runtime
				started := mp.startedAt
				pid := mp.manifest.ID
				mp.mu.RUnlock()
				if rt == nil {
					continue
				}

				hCtx, hCancel := context.WithTimeout(wdCtx, 2*time.Second)
				var hResp pluginsdk.HealthResponse
				err := callPluginJSON(hCtx, rt.Client(), rt.Token(), http.MethodGet, "/_internal/health", nil, &hResp)
				hCancel()
				if err != nil || !hResp.OK {
					healthFails++
					m.logHost("WARN", "plugin:"+pid, "插件健康心跳检查失败", map[string]any{
						"fail_count": healthFails,
						"error":      fmt.Sprintf("%v", err),
					})
					if healthFails >= m.cfg.HealthFailThreshold {
						m.logHost("ERROR", "plugin:"+pid, "插件心跳连续超时，强杀并触发重启", nil)
						rt.Kill()
						exitErr := <-waitCh
						healthTicker.Stop()
						resTicker.Stop()
						m.cleanupAfterExit(mp, fmt.Errorf("健康心跳连续失败: %v", exitErr))
						waitCh = nil
						break monitorLoop
					}
					continue
				}
				healthFails = 0
				mp.mu.Lock()
				mp.enabled = hResp.Enabled
				if hResp.SidebarNav != nil {
					mp.sidebarNav = hResp.SidebarNav
				}
				if hResp.CronJobs != nil {
					mp.cronJobs = hResp.CronJobs
				}
				if mp.consecutiveCrashes > 0 && time.Since(started) >= m.cfg.CrashResetWindow {
					mp.consecutiveCrashes = 0
				}
				mp.mu.Unlock()
			}
		}
	}
}

func (m *Manager) cleanupAfterExit(mp *managedPlugin, exitErr error) {
	mp.mu.Lock()
	rt := mp.runtime
	started := mp.startedAt
	wantRunning := mp.wantRunning
	pluginID := mp.manifest.ID
	evCancel := mp.eventCancel
	evDone := mp.eventDone
	mp.runtime = nil
	mp.eventCh = nil
	mp.eventCancel = nil
	mp.eventDone = nil
	if !wantRunning {
		mp.state = StateStopped
	} else {
		if time.Since(started) >= m.cfg.CrashResetWindow {
			mp.consecutiveCrashes = 1
		} else {
			mp.consecutiveCrashes++
		}
		if mp.consecutiveCrashes >= m.cfg.MaxConsecutiveCrashes {
			mp.state = StateCircuitOpen
		} else {
			mp.state = StateCrashed
		}
		if exitErr != nil {
			mp.lastError = exitErr.Error()
		} else {
			mp.lastError = "插件进程意外退出"
		}
	}
	mp.mu.Unlock()

	if evCancel != nil {
		evCancel()
		if evDone != nil {
			<-evDone
		}
	}
	m.clearPluginCronInFlight(pluginID)
	if rt != nil {
		if cli := rt.Client(); cli != nil {
			cli.CloseIdleConnections()
		}
		rt.CloseStdin()
		if tok := rt.Token(); tok != "" {
			m.unregisterPluginToken(tok)
		}
		if sock := rt.SocketPath(); sock != "" {
			_ = os.Remove(sock)
		}
	}
	removePIDRecord(m.pidDir, pluginID)
}

func (m *Manager) stopChildProcess(mp *managedPlugin, waitCh chan error) {
	mp.mu.Lock()
	rt := mp.runtime
	pluginID := mp.manifest.ID
	evCancel := mp.eventCancel
	evDone := mp.eventDone
	mp.eventCh = nil
	mp.eventCancel = nil
	mp.eventDone = nil
	mp.mu.Unlock()

	if evCancel != nil {
		evCancel()
		if evDone != nil {
			<-evDone
		}
	}
	m.clearPluginCronInFlight(pluginID)

	if rt != nil {
		rt.Stop(context.Background(), m.cfg.StopTimeout, waitCh)
	}

	mp.mu.Lock()
	mp.runtime = nil
	mp.state = StateStopped
	mp.mu.Unlock()

	if rt != nil {
		if tok := rt.Token(); tok != "" {
			m.unregisterPluginToken(tok)
		}
		if sock := rt.SocketPath(); sock != "" {
			_ = os.Remove(sock)
		}
	}
	removePIDRecord(m.pidDir, pluginID)
}

type pluginHTTPStatusError struct {
	StatusCode int
	Body       string
}

func (e *pluginHTTPStatusError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.StatusCode, e.Body)
}

func callPluginJSON(ctx context.Context, client *http.Client, token, method, path string, reqBody any, respOut any) error {
	if client == nil {
		return errors.New("插件客户端未就绪")
	}
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://plugin"+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set(pluginsdk.HeaderPluginToken, token)
	req.Header.Set(pluginsdk.HeaderMPPluginToken, token)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxActionResponseBytes+1))
	if err != nil {
		return err
	}
	if int64(len(raw)) > MaxActionResponseBytes {
		return fmt.Errorf("插件内部 RPC 响应体超过上限 (%d bytes)", MaxActionResponseBytes)
	}
	if resp.StatusCode >= 400 {
		return &pluginHTTPStatusError{
			StatusCode: resp.StatusCode,
			Body:       string(raw),
		}
	}
	if respOut != nil && len(raw) > 0 {
		return json.Unmarshal(raw, respOut)
	}
	return nil
}
