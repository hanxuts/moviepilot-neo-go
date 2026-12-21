package api

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/metrics"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
)

var (
	processStartedAt = time.Now()
)

// readProcessMemNoSTW 使用 Go runtime/metrics 无 STW 读取进程堆内存与总内存占用，彻底消除高频轮询 runtime.ReadMemStats 引发的全局停顿。
func readProcessMemNoSTW() (heapBytes uint64, sysBytes uint64) {
	samples := []metrics.Sample{
		{Name: "/memory/classes/heap/objects:bytes"},
		{Name: "/memory/classes/total:bytes"},
	}
	metrics.Read(samples)
	if samples[0].Value.Kind() == metrics.KindUint64 {
		heapBytes = samples[0].Value.Uint64()
	}
	if samples[1].Value.Kind() == metrics.KindUint64 {
		sysBytes = samples[1].Value.Uint64()
	}
	return heapBytes, sysBytes
}

func (s *Server) registerDashboardRoutes() {
	s.mux.HandleFunc("GET /api/v1/dashboard/statistic", s.RequireAdmin(s.handleDashboardStatistic))
	s.mux.HandleFunc("GET /api/v1/dashboard/statistic2", s.RequireAPITokenQuery(s.handleDashboardStatistic))

	s.mux.HandleFunc("GET /api/v1/dashboard/storage", s.RequireAdmin(s.handleDashboardStorage))
	s.mux.HandleFunc("GET /api/v1/dashboard/storage2", s.RequireAPITokenQuery(s.handleDashboardStorage))

	s.mux.HandleFunc("GET /api/v1/dashboard/system", s.RequireAdmin(s.handleDashboardSystem))
	s.mux.HandleFunc("GET /api/v1/dashboard/processes", s.RequireAdmin(s.handleDashboardProcesses))

	s.mux.HandleFunc("GET /api/v1/dashboard/downloader", s.RequireAdmin(s.handleDashboardDownloader))
	s.mux.HandleFunc("GET /api/v1/dashboard/downloader2", s.RequireAPITokenQuery(s.handleDashboardDownloader))

	s.mux.HandleFunc("GET /api/v1/dashboard/schedule", s.RequireAdmin(s.handleDashboardSchedule))
	s.mux.HandleFunc("GET /api/v1/dashboard/schedule2", s.RequireAPITokenQuery(s.handleDashboardSchedule))
	s.mux.HandleFunc("GET /api/v1/dashboard/schedule/history", s.RequireAdmin(s.handleDashboardScheduleHistory))

	s.mux.HandleFunc("GET /api/v1/dashboard/transfer", s.RequireAdmin(s.handleDashboardTransfer))

	s.mux.HandleFunc("GET /api/v1/dashboard/cpu", s.RequireAdmin(s.handleDashboardCPU))
	s.mux.HandleFunc("GET /api/v1/dashboard/cpu2", s.RequireAPITokenQuery(s.handleDashboardCPU))

	s.mux.HandleFunc("GET /api/v1/dashboard/memory", s.RequireAdmin(s.handleDashboardMemory))
	s.mux.HandleFunc("GET /api/v1/dashboard/memory2", s.RequireAPITokenQuery(s.handleDashboardMemory))

	s.mux.HandleFunc("GET /api/v1/dashboard/network", s.RequireAdmin(s.handleDashboardNetwork))
	s.mux.HandleFunc("GET /api/v1/dashboard/network2", s.RequireAPITokenQuery(s.handleDashboardNetwork))
}

const (
	dashStatCacheTTL         = 15 * time.Second
	dashMSLiveSuccessTTL     = 2 * time.Minute
	dashMSLiveFailureBackoff = 30 * time.Second
	dashMSLiveTimeout        = 1500 * time.Millisecond
)

type dashboardStatHTTPError struct {
	status  int
	message string
}

func (e *dashboardStatHTTPError) Error() string {
	return e.message
}

// InvalidateDashboardStatCache 供媒体库全量快照同步完成后主动失效仪表盘统计短缓存与媒体服实时元数据缓存。
func (s *Server) InvalidateDashboardStatCache() int {
	return s.invalidateDashboardStatCache()
}

func (s *Server) invalidateDashboardStatCache() int {
	if s == nil {
		return 0
	}
	// 先清理二级媒体服缓存再清主缓存、最后 Forget singleflight，防止失效间隙中并发请求将旧 dashMS* 写回新 dashStatData。
	removed := 0
	s.dashMSCacheMu.Lock()
	if s.dashMSHasResult {
		removed++
	}
	s.dashMSGen++
	s.dashMSUsers = 0
	s.dashMSStat = mediaserver.Statistic{}
	s.dashMSHasStat = false
	s.dashMSStatFetched = false
	s.dashMSHasResult = false
	s.dashMSExpiry = time.Time{}
	s.dashMSCacheMu.Unlock()

	s.dashStatMu.Lock()
	if s.dashStatData != nil {
		removed++
	}
	s.dashStatGen++
	s.dashStatData = nil
	s.dashStatExpiry = time.Time{}
	s.dashStatMu.Unlock()

	s.dashStatGroup.Forget("stat")
	return removed
}

func (s *Server) fetchAndStoreDashboardLiveMediaServer(ctx context.Context, needLiveCounts bool, expectedGen uint64) (mediaserver.Statistic, bool, int) {
	msCtx, cancel := context.WithTimeout(ctx, dashMSLiveTimeout)
	defer cancel()

	var (
		liveStat mediaserver.Statistic
		hasLive  bool
		msUsers  int
		wg       sync.WaitGroup
	)
	if needLiveCounts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			liveStat, hasLive = s.deps.MediaServer.GetStatistics(msCtx)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		msUsers = s.deps.MediaServer.CountUsers(msCtx)
	}()
	wg.Wait()

	now := time.Now()
	s.dashMSCacheMu.Lock()
	defer s.dashMSCacheMu.Unlock()
	if s.dashMSGen != expectedGen {
		return liveStat, hasLive, msUsers
	}

	if msUsers > 0 {
		s.dashMSUsers = msUsers
	}
	if needLiveCounts {
		if hasLive {
			s.dashMSStat = liveStat
			s.dashMSHasStat = true
			s.dashMSStatFetched = true
		}
	} else {
		// 本地库已完备不再需要实时 /Items/Counts 兜底时，释放旧实时快照，防止后续误覆盖本地统计。
		s.dashMSStat = mediaserver.Statistic{}
		s.dashMSHasStat = false
		s.dashMSStatFetched = false
	}

	s.dashMSHasResult = true
	gotFresh := msUsers > 0
	if needLiveCounts {
		gotFresh = hasLive
	}
	if gotFresh {
		s.dashMSExpiry = now.Add(dashMSLiveSuccessTTL)
	} else {
		s.dashMSExpiry = now.Add(dashMSLiveFailureBackoff)
	}
	if !needLiveCounts {
		return mediaserver.Statistic{}, false, s.dashMSUsers
	}
	return s.dashMSStat, s.dashMSHasStat, s.dashMSUsers
}

func (s *Server) resolveDashboardLiveMediaServer(ctx context.Context, needLiveCounts bool) (mediaserver.Statistic, bool, int) {
	if s == nil || s.deps.MediaServer == nil || len(s.deps.MediaServer.ListClients()) == 0 {
		return mediaserver.Statistic{}, false, 0
	}

	now := time.Now()
	s.dashMSCacheMu.RLock()
	gen := s.dashMSGen
	hasResult := s.dashMSHasResult
	statReady := !needLiveCounts || s.dashMSStatFetched
	fresh := hasResult && statReady && now.Before(s.dashMSExpiry)
	cachedStat := s.dashMSStat
	cachedHasStat := s.dashMSHasStat
	cachedUsers := s.dashMSUsers
	s.dashMSCacheMu.RUnlock()

	if fresh {
		if !needLiveCounts {
			return mediaserver.Statistic{}, false, cachedUsers
		}
		return cachedStat, cachedHasStat, cachedUsers
	}

	// 已有缓存且满足本次字段需求时采用 Stale-While-Revalidate：0ms 立即返回旧值，后台单协程异步刷新，杜绝离线/慢服阻塞首屏。
	if hasResult && statReady {
		s.dashMSCacheMu.Lock()
		if !s.dashMSRefreshing && s.dashMSGen == gen {
			s.dashMSRefreshing = true
			refreshGen := gen
			go func() {
				defer func() {
					s.dashMSCacheMu.Lock()
					s.dashMSRefreshing = false
					s.dashMSCacheMu.Unlock()
				}()
				_, _, _ = s.fetchAndStoreDashboardLiveMediaServer(context.Background(), needLiveCounts, refreshGen)
			}()
		}
		s.dashMSCacheMu.Unlock()
		if !needLiveCounts {
			return mediaserver.Statistic{}, false, cachedUsers
		}
		return cachedStat, cachedHasStat, cachedUsers
	}

	// 冷启动或首次需要补拉 /Items/Counts 时同步执行一次（受 1.5s 超时与外层 singleflight 并发合流保护）。
	return s.fetchAndStoreDashboardLiveMediaServer(ctx, needLiveCounts, gen)
}

func (s *Server) handleDashboardStatistic(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	s.dashStatMu.RLock()
	if s.dashStatData != nil && now.Before(s.dashStatExpiry) {
		cached := s.dashStatData
		s.dashStatMu.RUnlock()
		writeJSON(w, http.StatusOK, cached)
		return
	}
	s.dashStatMu.RUnlock()

	if s.deps.DB == nil {
		writeJSON(w, http.StatusServiceUnavailable, APIResponse{Success: false, Message: "数据库未初始化"})
		return
	}

	// 通过 singleflight 合并并发穿透请求，并使用独立有界上下文避免单个客户端断连取消影响其他合流请求。
	val, err, _ := s.dashStatGroup.Do("stat", func() (any, error) {
		nowInner := time.Now()
		s.dashStatMu.RLock()
		startGen := s.dashStatGen
		if s.dashStatData != nil && nowInner.Before(s.dashStatExpiry) {
			cached := s.dashStatData
			s.dashStatMu.RUnlock()
			return cached, nil
		}
		s.dashStatMu.RUnlock()

		queryCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// BUG-260: 严格检查三项数据库统计查询错误，任一失败返回 HTTP 500（success=false）且绝不写入 15 秒零值缓存。
		dbStats, err := s.deps.DB.CountMediaServerItemStats(queryCtx)
		if err != nil {
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(queryCtx, "查询仪表盘媒体库统计失败", "error", err.Error())
			}
			return nil, &dashboardStatHTTPError{status: http.StatusInternalServerError, message: "查询媒体库统计失败"}
		}
		userCount, err := s.deps.DB.CountUsers(queryCtx)
		if err != nil {
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(queryCtx, "查询仪表盘用户统计失败", "error", err.Error())
			}
			return nil, &dashboardStatHTTPError{status: http.StatusInternalServerError, message: "查询用户统计失败"}
		}
		monthly, err := s.deps.DB.GetMonthlyTransferStats(queryCtx)
		if err != nil {
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(queryCtx, "查询仪表盘本月整理统计失败", "error", err.Error())
			}
			return nil, &dashboardStatHTTPError{status: http.StatusInternalServerError, message: "查询本月整理统计失败"}
		}

		movies := dbStats.MovieCount
		tvs := dbStats.TVCount
		var episodeCount any
		if dbStats.HasSeasonStats {
			episodeCount = dbStats.EpisodeCount
		} else if tvs == 0 {
			episodeCount = 0
		}

		needLiveCounts := (movies == 0 && tvs == 0) ||
			(tvs > 0 && (!dbStats.HasSeasonStats || dbStats.TVWithSeasonCount*2 < tvs))
		liveStat, hasLive, msUsers := s.resolveDashboardLiveMediaServer(queryCtx, needLiveCounts)
		if needLiveCounts && hasLive {
			if movies == 0 && tvs == 0 {
				movies = liveStat.MovieCount
				tvs = liveStat.TVCount
				episodeCount = liveStat.EpisodeCount
			} else if tvs > 0 && (!dbStats.HasSeasonStats || liveStat.EpisodeCount > dbStats.EpisodeCount) {
				episodeCount = liveStat.EpisodeCount
			}
		}
		if msUsers > 0 {
			userCount = int64(msUsers)
		}

		payload := map[string]any{
			"movie_count":         movies,
			"tv_count":            tvs,
			"episode_count":       episodeCount,
			"user_count":          userCount,
			"movie_count_month":   monthly.MovieCount,
			"tv_count_month":      monthly.TVCount,
			"episode_count_month": monthly.EpisodeCount,
		}
		s.dashStatMu.Lock()
		if s.dashStatGen == startGen {
			s.dashStatData = payload
			s.dashStatExpiry = time.Now().Add(dashStatCacheTTL)
		}
		s.dashStatMu.Unlock()
		return payload, nil
	})
	if err != nil {
		status := http.StatusInternalServerError
		msg := err.Error()
		if he, ok := err.(*dashboardStatHTTPError); ok {
			status = he.status
			msg = he.message
		}
		writeJSON(w, status, APIResponse{Success: false, Message: msg})
		return
	}

	writeJSON(w, http.StatusOK, val)
}

func (s *Server) resolveLocalStorageUsagePath() string {
	if s.deps.Config != nil && s.deps.Config.Bootstrap != nil && s.deps.Config.Bootstrap.ConfigDir != "" {
		return s.deps.Config.Bootstrap.ConfigDir
	}
	return "/"
}

type fsUsageSample struct {
	fsKey string
	total uint64
	used  uint64
	avail uint64
}

// linuxDevMajorMinor 按 Linux gnu_dev_major / gnu_dev_minor 位布局解包设备号，供 mountinfo 匹配复用。
func linuxDevMajorMinor(dev uint64) (major uint64, minor uint64) {
	major = ((dev >> 8) & 0xfff) | ((dev >> 32) & ^uint64(0xfff))
	minor = (dev & 0xff) | ((dev >> 12) & ^uint64(0xff))
	return major, minor
}

// parseMountinfoSourceForDev 解析 Linux /proc/self/mountinfo，按 major:minor 匹配对应的文件系统类型与挂载源。
func parseMountinfoSourceForDev(content string, targetMajor, targetMinor uint64) (fsType, source string, ok bool) {
	wantDev := strconv.FormatUint(targetMajor, 10) + ":" + strconv.FormatUint(targetMinor, 10)
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 9 || fields[2] != wantDev {
			continue
		}
		sepIdx := -1
		for i := 6; i < len(fields); i++ {
			if fields[i] == "-" {
				sepIdx = i
				break
			}
		}
		if sepIdx < 0 || sepIdx+2 >= len(fields) {
			continue
		}
		return fields[sepIdx+1], fields[sepIdx+2], true
	}
	return "", "", false
}

func collectLocalDirectoryPaths(rawDirs []map[string]any) []string {
	seen := make(map[string]struct{}, len(rawDirs)*2)
	out := make([]string, 0, len(rawDirs)*2)
	addLocal := func(storageType, dirPath string) {
		st := strings.ToLower(strings.TrimSpace(storageType))
		if st != "" && st != "local" {
			return
		}
		p := strings.TrimSpace(dirPath)
		if p == "" {
			return
		}
		clean := filepath.Clean(p)
		if !filepath.IsAbs(clean) {
			return
		}
		if _, dup := seen[clean]; dup {
			return
		}
		seen[clean] = struct{}{}
		out = append(out, clean)
	}
	for _, item := range rawDirs {
		if item == nil {
			continue
		}
		if en, exists := item["enabled"]; exists {
			if b, ok := en.(bool); ok && !b {
				continue
			}
		}
		dlStorage := strings.ToLower(strings.TrimSpace(firstNonEmptyMapStr(item, "storage", "download_storage")))
		if dlStorage == "" {
			dlStorage = "local"
		}
		libStorage := strings.ToLower(strings.TrimSpace(firstNonEmptyMapStr(item, "library_storage", "dir_dest_storage")))
		if libStorage == "" {
			// 与目录配置规范对齐：未填 library_storage 时继承 storage
			libStorage = dlStorage
		}
		dlPath := firstNonEmptyMapStr(item, "download_path", "dir_src_path")
		libPath := firstNonEmptyMapStr(item, "library_path", "dir_dest_path")

		addLocal(dlStorage, dlPath)

		// monitor_type 显式为空字符串（"不整理"）时前端会隐藏目标目录栏，跳过残留默认 library_path
		skipLibrary := false
		if rawMon, exists := item["monitor_type"]; exists {
			if monStr, ok := rawMon.(string); ok && strings.TrimSpace(monStr) == "" {
				skipLibrary = true
			}
		}
		if !skipLibrary {
			addLocal(libStorage, libPath)
		}
	}
	return out
}

func aggregateLocalDiskUsage(
	paths []string,
	fallbackPath string,
	probe func(string) (fsUsageSample, bool),
) (total uint64, used uint64, avail uint64) {
	seenFS := make(map[string]struct{}, len(paths))
	matched := 0

	var (
		rootChecked bool
		rootSample  fsUsageSample
		hasRoot     bool
	)
	probeWithMountAncestor := func(p string) (fsUsageSample, bool) {
		if sample, ok := probe(p); ok {
			return sample, true
		}
		// 若配置的叶子目录尚未创建（如首次部署的 /media/movies），向上查找最近的已挂载非根祖先卷；
		// 严格止步于 "/" 之前，且拒绝落回与 "/" 相同文件系统的祖先（避免未挂载目录或误填路径误算根分区）。
		if !rootChecked {
			rootSample, hasRoot = probe("/")
			rootChecked = true
		}
		cur := p
		for {
			parent := filepath.Dir(cur)
			if parent == cur || parent == "/" || parent == "." {
				return fsUsageSample{}, false
			}
			if ps, pok := probe(parent); pok {
				if hasRoot && rootSample.fsKey != "" && ps.fsKey == rootSample.fsKey {
					return fsUsageSample{}, false
				}
				return ps, true
			}
			cur = parent
		}
	}

	for _, p := range paths {
		sample, ok := probeWithMountAncestor(p)
		if !ok {
			continue
		}
		if sample.fsKey != "" {
			if _, dup := seenFS[sample.fsKey]; dup {
				continue
			}
			seenFS[sample.fsKey] = struct{}{}
		}
		total += sample.total
		used += sample.used
		avail += sample.avail
		matched++
	}
	if matched == 0 && strings.TrimSpace(fallbackPath) != "" {
		if sample, ok := probe(fallbackPath); ok {
			return sample.total, sample.used, sample.avail
		}
	}
	return total, used, avail
}

func (s *Server) invalidateLocalStorageUsageCache() {
	if s == nil {
		return
	}
	s.localStorageMu.Lock()
	s.localStorageExpiresAt = time.Time{}
	s.localStorageMu.Unlock()
}

// resolveLocalStorageUsage 按目录设置（Directories）中已配置且存在的全部本地存储盘去重汇总容量，
// 仅在未配置任何有效本地目录时回退至 ConfigDir / "/"；结果按实例短缓存 15s，修改 Directories 时即时失效。
func (s *Server) resolveLocalStorageUsage(ctx context.Context) (total uint64, used uint64, avail uint64) {
	now := time.Now()
	s.localStorageMu.RLock()
	if now.Before(s.localStorageExpiresAt) {
		t, u, a := s.localStorageTotal, s.localStorageUsed, s.localStorageAvail
		s.localStorageMu.RUnlock()
		return t, u, a
	}
	s.localStorageMu.RUnlock()

	var rawDirs []map[string]any
	if s.deps.DB != nil {
		rawDirs = s.loadConfigMapSlice(ctx, "Directories")
	}
	localPaths := collectLocalDirectoryPaths(rawDirs)
	total, used, avail = aggregateLocalDiskUsage(localPaths, s.resolveLocalStorageUsagePath(), statFSUsage)

	s.localStorageMu.Lock()
	s.localStorageTotal = total
	s.localStorageUsed = used
	s.localStorageAvail = avail
	s.localStorageExpiresAt = now.Add(15 * time.Second)
	s.localStorageMu.Unlock()
	return total, used, avail
}

func (s *Server) handleDashboardStorage(w http.ResponseWriter, r *http.Request) {
	total, used, _ := s.resolveLocalStorageUsage(r.Context())
	resp := map[string]any{
		"total_storage": total,
		"used_storage":  used,
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDashboardSystem(w http.ResponseWriter, _ *http.Request) {
	heapBytes, _ := readProcessMemNoSTW()
	hostname, _ := os.Hostname()
	writeJSON(w, http.StatusOK, map[string]any{
		"version":        config.AppVersion,
		"go_version":     runtime.Version(),
		"os":             runtime.GOOS,
		"arch":           runtime.GOARCH,
		"hostname":       hostname,
		"cpu_count":      runtime.NumCPU(),
		"goroutines":     runtime.NumGoroutine(),
		"uptime_seconds": int64(time.Since(processStartedAt).Seconds()),
		"memory_alloc":   heapBytes,
	})
}

func (s *Server) handleDashboardProcesses(w http.ResponseWriter, _ *http.Request) {
	heapBytes, _ := readProcessMemNoSTW()
	snap := defaultSysMetrics.Snapshot()
	writeJSON(w, http.StatusOK, []map[string]any{
		{
			"pid":         os.Getpid(),
			"name":        "mp-neo",
			"status":      "running",
			"cpu":         snap.cpuPercent,
			"memory":      float64(heapBytes) / (1024 * 1024),
			"run_time":    int64(time.Since(processStartedAt).Seconds()),
			"create_time": processStartedAt.Unix(),
		},
	})
}

func (s *Server) handleDashboardDownloader(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	var dlSpeed, ulSpeed, dlSize, ulSize, freeSpace int64
	if s.deps.DashboardProvider != nil {
		dlSpeed, ulSpeed, dlSize, ulSize, freeSpace = s.deps.DashboardProvider.DownloaderSummary(r.Context(), name)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"download_speed": dlSpeed,
		"upload_speed":   ulSpeed,
		"download_size":  dlSize,
		"upload_size":    ulSize,
		"free_space":     freeSpace,
	})
}

func (s *Server) handleDashboardSchedule(w http.ResponseWriter, r *http.Request) {
	var list []map[string]any
	if s.deps.DashboardProvider != nil {
		list = s.deps.DashboardProvider.ScheduleList(r.Context())
	}
	if list == nil {
		list = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleDashboardScheduleHistory(w http.ResponseWriter, r *http.Request) {
	limit := parseIntQuery(r, "limit", 100)
	failedOnly := r.URL.Query().Get("failed_only") == "true" || r.URL.Query().Get("failed_only") == "1"
	list, err := s.deps.DB.ListSchedulerHistory(r.Context(), limit, failedOnly)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询调度历史失败")
		return
	}
	type schedulerHistoryAPIItem struct {
		db.SchedulerHistoryRecord
		StartedAtTS  int64 `json:"started_at_ts,omitempty"`
		FinishedAtTS int64 `json:"finished_at_ts,omitempty"`
		DateTS       int64 `json:"date_ts,omitempty"`
	}
	out := make([]schedulerHistoryAPIItem, len(list))
	for i, row := range list {
		startTS := parseServerDateToUnixMilli(row.StartedAt)
		finishTS := parseServerDateToUnixMilli(row.FinishedAt)
		dateTS := finishTS
		if dateTS == 0 {
			dateTS = startTS
		}
		out[i] = schedulerHistoryAPIItem{
			SchedulerHistoryRecord: row,
			StartedAtTS:            startTS,
			FinishedAtTS:           finishTS,
			DateTS:                 dateTS,
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleDashboardTransfer(w http.ResponseWriter, r *http.Request) {
	days := parseIntQuery(r, "days", 7)
	counts, err := s.deps.DB.GetTransferDailyCounts(r.Context(), days)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询整理统计失败")
		return
	}
	writeJSON(w, http.StatusOK, counts)
}

func (s *Server) handleDashboardCPU(w http.ResponseWriter, _ *http.Request) {
	snap := defaultSysMetrics.Snapshot()
	writeJSON(w, http.StatusOK, snap.cpuPercent)
}

func (s *Server) handleDashboardMemory(w http.ResponseWriter, _ *http.Request) {
	heapBytes, sysBytes := readProcessMemNoSTW()
	snap := defaultSysMetrics.Snapshot()
	total := snap.memTotalBytes
	if total == 0 {
		total = sysBytes
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"process_memory":   heapBytes,
		"process_sys":      sysBytes,
		"memory_usage":     snap.memUsedPercent,
		"memory_available": snap.memAvailBytes,
		"memory_total":     total,
	})
}

func (s *Server) handleDashboardNetwork(w http.ResponseWriter, _ *http.Request) {
	snap := defaultSysMetrics.Snapshot()
	writeJSON(w, http.StatusOK, []int64{snap.netUpBps, snap.netDownBps})
}

// Unused import guard for context if needed by future extensions.
var _ context.Context
