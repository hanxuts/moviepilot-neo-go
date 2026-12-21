package strm

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// DefaultLibraryPartitions 定义 12 个标准子库分区，用于 StrmAudit 12 子库分区死链审计与清理。
var DefaultLibraryPartitions = []string{
	"电影/华语电影",
	"电影/外语电影",
	"电影/动画电影",
	"电影/4K原盘",
	"电视剧/国产剧",
	"电视剧/欧美剧",
	"电视剧/日韩剧",
	"电视剧/动漫番剧",
	"纪录片",
	"综艺",
	"儿童",
	"其他",
}

// CloudExistenceChecker 窄回调接口（由 L4 装配 cloud115 查询），避免 L2 兄弟包互导。
type CloudExistenceChecker func(ctx context.Context, rec *domain.StrmRecord) (exists bool, newPickCode string, err error)

// AuditFinding 表示死链审计发现的一条异常记录。
type AuditFinding struct {
	Partition string `json:"partition"`
	StrmPath  string `json:"strm_path"`
	CloudPath string `json:"cloud_path,omitempty"`
	Reason    string `json:"reason"` // missing_record | cloud_missing | stale_moved | disk_missing | duplicate_remote_file_id | invalid_content
	Cleaned   bool   `json:"cleaned"`
}

// PartitionAuditSummary 汇总单个子库分区的死链审计结果。
type PartitionAuditSummary struct {
	Partition   string         `json:"partition"`
	TotalStrm   int            `json:"total_strm"`
	Healthy     int            `json:"healthy"`
	DeadLinks   int            `json:"dead_links"`
	Cleaned     int            `json:"cleaned"`
	Protected   int            `json:"protected_companions"`
	CheckErrors int            `json:"check_errors,omitempty"`
	Findings    []AuditFinding `json:"findings,omitempty"`
}

// AuditReport 是完整 12 子库分区死链审计报告。
type AuditReport struct {
	StartedAt   time.Time               `json:"started_at"`
	FinishedAt  time.Time               `json:"finished_at"`
	DryRun      bool                    `json:"dry_run"`
	TotalStrm   int                     `json:"total_strm"`
	TotalDead   int                     `json:"total_dead"`
	TotalClean  int                     `json:"total_clean"`
	TotalHealed int                     `json:"total_healed,omitempty"`
	TotalErrors int                     `json:"total_errors,omitempty"`
	Errors      []string                `json:"errors,omitempty"`
	Partitions  []PartitionAuditSummary `json:"partitions"`
}

type manualAuditCtxKey struct{}

// WithManualAudit 标记本次 STRM 死链审计由用户手动触发（即便 0 死链健康也输出 INFO 汇总）。
func WithManualAudit(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, manualAuditCtxKey{}, true)
}

// IsManualAudit 判断上下文是否标记为手动触发的 STRM 巡检。
func IsManualAudit(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(manualAuditCtxKey{}).(bool)
	return v
}

// RunManual 以手动触发模式执行 STRM 死链审计（保证输出 INFO/WARN 汇总）。
func (a *Auditor) RunManual(ctx context.Context, dryRun bool) (*AuditReport, error) {
	return a.Run(WithManualAudit(ctx), dryRun)
}

// AuditBatchStrmLoader 可选批量预加载接口（已由 AuditStrmBatchStore 分批轻量查询替代，保留类型定义兼容旧引用）。
type AuditBatchStrmLoader interface {
	LoadAllStrmRecords(ctx context.Context) ([]domain.StrmRecord, error)
}

// AuditStrmBatchStore 可选按批次路径集合批量查询 STRM 轻量投影接口（由 internal/db.DB 实现），
// 仅加载审计所需最小字段且严格将内存占用限制在单批之内。
type AuditStrmBatchStore interface {
	LookupStrmAuditBatch(ctx context.Context, strmPaths []string) (map[string]domain.StrmAuditEntry, error)
}

// AuditStrmCursorStore 可选游标扫描接口（由 internal/db.DB 实现），用于反向审计 DB 僵尸行与共享 remote_file_id 重复行。
type AuditStrmCursorStore interface {
	ListStrmRecordsAfterID(ctx context.Context, afterID int64, limit int) ([]domain.StrmRecord, error)
	DeleteStrmByPath(ctx context.Context, strmPath string) error
}

// CloudBatchCheckResult 表示批量云端存在性校验的单条结果。
type CloudBatchCheckResult struct {
	Exists      bool
	NewPickCode string
	Reason      string // 可选细分原因（如 stale_moved）
	Err         error
}

// CloudBatchExistenceChecker 支持按批次核验一批 STRM 投影条目的云端存在性，避免全量预加载 cloud_file_cache。
type CloudBatchExistenceChecker func(ctx context.Context, entries []domain.StrmAuditEntry) ([]CloudBatchCheckResult, error)

// CloudExistenceCheckerFactory 为单次全盘审计动态构建云端存在性校验器（兼容旧钩子，新路径优先使用 CloudBatchExistenceChecker）。
type CloudExistenceCheckerFactory func(ctx context.Context) CloudExistenceChecker

// Auditor 实现多根目录 + 子库分区死链审计（StrmAudit）与漂移 pick_code 自愈。
type Auditor struct {
	mu             sync.RWMutex
	writer         *Writer
	store          domain.StrmMetaStore
	projector      domain.PathProjector
	extraRoots     []string
	partitions     []string
	checker        CloudExistenceChecker
	batchChecker   CloudBatchExistenceChecker
	checkerFactory CloudExistenceCheckerFactory
	logger         *slog.Logger
}

// SetBatchCheckerFactory 注入云端缓存校验工厂（兼容旧钩子；生产路径请优先使用 SetCloudBatchChecker 分批校验）。
func (a *Auditor) SetBatchCheckerFactory(fn CloudExistenceCheckerFactory) {
	if a != nil {
		a.mu.Lock()
		a.checkerFactory = fn
		a.mu.Unlock()
	}
}

// SetCloudBatchChecker 注入按批次查询 cloud_file_cache 的云端存在性校验器，彻底避免全量预加载十万级云文件映射。
func (a *Auditor) SetCloudBatchChecker(fn CloudBatchExistenceChecker) {
	if a != nil {
		a.mu.Lock()
		a.batchChecker = fn
		a.mu.Unlock()
	}
}

// SetLogger 注入 STRM 审计结构化日志记录器。
func (a *Auditor) SetLogger(l *slog.Logger) {
	if a != nil {
		a.mu.Lock()
		a.logger = l
		a.mu.Unlock()
	}
}

// UpdateConfig 线程安全热更新审计投影器、附加 STRM 扫描根目录与分区列表。
func (a *Auditor) UpdateConfig(projector domain.PathProjector, extraRoots, partitions []string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if strings.TrimSpace(projector.StrmRoot) != "" {
		a.projector.StrmRoot = projector.StrmRoot
	}
	if strings.TrimSpace(projector.CloudRoot) != "" {
		a.projector.CloudRoot = projector.CloudRoot
	}
	if strings.TrimSpace(projector.LocalRoot) != "" {
		a.projector.LocalRoot = projector.LocalRoot
	}
	a.extraRoots = append([]string(nil), extraRoots...)
	if len(partitions) > 0 {
		a.partitions = append([]string(nil), partitions...)
	}
	a.mu.Unlock()
}

func NewAuditor(writer *Writer, store domain.StrmMetaStore, projector domain.PathProjector, partitions []string, checker CloudExistenceChecker) *Auditor {
	parts := partitions
	if len(parts) == 0 {
		parts = DefaultLibraryPartitions
	}
	return &Auditor{
		writer:     writer,
		store:      store,
		projector:  projector,
		partitions: parts,
		checker:    checker,
	}
}

func (a *Auditor) classifyPartition(relPath string) string {
	norm := strings.TrimPrefix(filepath.ToSlash(relPath), "/")
	for _, p := range a.partitions {
		cleanP := strings.Trim(p, "/")
		if cleanP != "" && (norm == cleanP || strings.HasPrefix(norm, cleanP+"/")) {
			return cleanP
		}
	}
	return a.partitions[len(a.partitions)-1]
}

// Run 扫描主 STRM 根目录及附加映射根目录并按分区汇总死链审计，可选清理孤儿 .strm（严格保护所有伴生文件）并自动修正漂移 pick_code。
func (a *Auditor) Run(ctx context.Context, dryRun bool) (*AuditReport, error) {
	a.mu.RLock()
	partitions := append([]string(nil), a.partitions...)
	mainRoot := strings.TrimSpace(a.projector.StrmRoot)
	extraRoots := append([]string(nil), a.extraRoots...)
	checker := a.checker
	batchChecker := a.batchChecker
	factory := a.checkerFactory
	logger := a.logger
	a.mu.RUnlock()

	if len(partitions) == 0 {
		partitions = DefaultLibraryPartitions
	}
	report := &AuditReport{
		StartedAt:  time.Now(),
		DryRun:     dryRun,
		Partitions: make([]PartitionAuditSummary, len(partitions)),
	}
	indexByPart := make(map[string]int, len(partitions))
	for i, p := range partitions {
		cleanP := strings.Trim(p, "/")
		report.Partitions[i] = PartitionAuditSummary{Partition: cleanP}
		indexByPart[cleanP] = i
	}
	classify := func(relPath string) string {
		norm := strings.TrimPrefix(filepath.ToSlash(relPath), "/")
		for _, p := range partitions {
			cleanP := strings.Trim(p, "/")
			if cleanP != "" && (norm == cleanP || strings.HasPrefix(norm, cleanP+"/")) {
				return cleanP
			}
		}
		return strings.Trim(partitions[len(partitions)-1], "/")
	}

	// 去重合并主 STRM 根与附加映射 STRM 根（跳过互相嵌套的子目录防重复统计）
	scanRoots := make([]string, 0, 1+len(extraRoots))
	addRoot := func(r string) {
		c := filepath.Clean(strings.TrimSpace(r))
		if c == "" || c == "." || c == "/" {
			return
		}
		for _, exist := range scanRoots {
			if exist == c || strings.HasPrefix(c, exist+string(os.PathSeparator)) {
				return
			}
		}
		scanRoots = append(scanRoots, c)
	}
	addRoot(mainRoot)
	for _, er := range extraRoots {
		addRoot(er)
	}
	if len(scanRoots) == 0 {
		report.FinishedAt = time.Now()
		return report, nil
	}

	var walkErrFinal error
	var firstCheckErr error
	recordCheckError := func(pIdx int, strmPath string, cerr error) {
		if cerr == nil {
			return
		}
		report.TotalErrors++
		report.Partitions[pIdx].CheckErrors++
		if firstCheckErr == nil {
			firstCheckErr = cerr
		}
		if len(report.Errors) < 20 {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: %v", strmPath, cerr))
		}
		if logger != nil && report.TotalErrors <= 5 {
			logger.WarnContext(ctx, fmt.Sprintf("STRM 巡检校验异常（已保守保留文件）：%s", filepath.Base(strmPath)),
				"strm_path", strmPath, "error", cerr.Error())
		}
	}

	if factory != nil {
		if batchChk := factory(ctx); batchChk != nil {
			checker = batchChk
		}
	}

	const auditBatchSize = 500
	batchStore, hasBatchStore := a.store.(AuditStrmBatchStore)

	type auditPendingItem struct {
		rawPath      string
		cleanPath    string
		partName     string
		pIdx         int
		expectedInfo os.FileInfo
	}
	type auditResolvedItem struct {
		item    auditPendingItem
		entry   domain.StrmAuditEntry
		fullRec *domain.StrmRecord
	}

	batch := make([]auditPendingItem, 0, auditBatchSize)
	queryPaths := make([]string, 0, auditBatchSize)
	resolved := make([]auditResolvedItem, 0, auditBatchSize)
	checkEntries := make([]domain.StrmAuditEntry, 0, auditBatchSize)
	reportedDeadPaths := make(map[string]struct{})

	handleMissingRecord := func(item auditPendingItem) {
		if a.writer != nil && a.writer.IsPendingCommit(item.cleanPath) {
			report.Partitions[item.pIdx].Healthy++
			return
		}
		if !dryRun && a.writer != nil {
			deleted, derr := a.writer.SafeDeleteOrphanStrm(ctx, item.cleanPath, item.expectedInfo)
			if derr != nil {
				recordCheckError(item.pIdx, item.cleanPath, fmt.Errorf("清理孤儿 STRM 复核/删除失败: %w", derr))
				return
			}
			if !deleted {
				// 复核时发现已有新有效记录、文件已被替换、或处于在途提交窗口，已安全中止删除
				report.Partitions[item.pIdx].Healthy++
				return
			}
			finding := AuditFinding{Partition: item.partName, StrmPath: item.rawPath, Reason: "missing_record", Cleaned: true}
			report.TotalClean++
			report.Partitions[item.pIdx].Cleaned++
			report.TotalDead++
			report.Partitions[item.pIdx].DeadLinks++
			report.Partitions[item.pIdx].Findings = append(report.Partitions[item.pIdx].Findings, finding)
			return
		}
		finding := AuditFinding{Partition: item.partName, StrmPath: item.rawPath, Reason: "missing_record"}
		report.TotalDead++
		report.Partitions[item.pIdx].DeadLinks++
		report.Partitions[item.pIdx].Findings = append(report.Partitions[item.pIdx].Findings, finding)
	}

	applyCloudCheckResult := func(resItem auditResolvedItem, exists bool, newPickCode, reason string, chkErr error) {
		item := resItem.item
		entry := resItem.entry
		if chkErr != nil {
			recordCheckError(item.pIdx, item.cleanPath, fmt.Errorf("云端存在性校验失败: %w", chkErr))
			return
		}
		if !exists {
			if reason == "" {
				reason = "cloud_missing"
			}
			finding := AuditFinding{
				Partition: item.partName,
				StrmPath:  item.rawPath,
				CloudPath: entry.CloudPath,
				Reason:    reason,
			}
			if !dryRun && a.writer != nil {
				if err := a.writer.SafeDeleteStrm(ctx, item.rawPath); err == nil {
					finding.Cleaned = true
					report.TotalClean++
					report.Partitions[item.pIdx].Cleaned++
				}
			}
			reportedDeadPaths[item.cleanPath] = struct{}{}
			report.TotalDead++
			report.Partitions[item.pIdx].DeadLinks++
			report.Partitions[item.pIdx].Findings = append(report.Partitions[item.pIdx].Findings, finding)
			return
		}
		// 云端存在但 pick_code 发生漂移时，按需读取完整记录后原子重建 .strm 自愈
		if exists && newPickCode != "" && newPickCode != entry.PickCode && a.writer != nil {
			rec := resItem.fullRec
			if rec == nil && a.store != nil {
				var rerr error
				rec, rerr = a.store.GetStrmByPath(ctx, entry.StrmPath)
				if rerr != nil {
					recordCheckError(item.pIdx, item.cleanPath, fmt.Errorf("查询 STRM 自愈完整记录失败: %w", rerr))
					return
				}
			}
			if rec != nil {
				if mediaRel, merr := domain.NewMediaRelPath(rec.MediaRelPath); merr == nil {
					if _, werr := a.writer.WriteAtomic(ctx, WriteInput{
						MediaRelPath:     mediaRel,
						TargetStrmPath:   rec.StrmPath,
						StorageSlug:      rec.StorageSlug,
						RemoteFileID:     rec.RemoteFileID,
						PickCode:         newPickCode,
						ShareCode:        rec.ShareCode,
						ShareReceiveCode: rec.ShareReceiveCode,
						CloudPath:        rec.CloudPath,
						FileSize:         rec.FileSize,
						SHA1:             rec.SHA1,
						Source:           rec.Source,
						TransferID:       rec.TransferID,
						CloudUploaded:    rec.CloudUploaded,
					}); werr == nil {
						report.TotalHealed++
					} else if logger != nil {
						logger.WarnContext(ctx, fmt.Sprintf("STRM 巡检自愈重建失败：%s", filepath.Base(rec.StrmPath)),
							"strm_path", rec.StrmPath, "pick_code", newPickCode, "error", werr.Error())
					}
				}
			}
		}
		report.Partitions[item.pIdx].Healthy++
	}

	flushBatch := func() {
		if len(batch) == 0 {
			return
		}
		defer func() {
			batch = batch[:0]
			queryPaths = queryPaths[:0]
			resolved = resolved[:0]
			checkEntries = checkEntries[:0]
		}()

		var batchMap map[string]domain.StrmAuditEntry
		if hasBatchStore && batchStore != nil {
			queryPaths = queryPaths[:0]
			for _, it := range batch {
				queryPaths = append(queryPaths, it.cleanPath)
				if it.rawPath != it.cleanPath {
					queryPaths = append(queryPaths, it.rawPath)
				}
			}
			var berr error
			batchMap, berr = batchStore.LookupStrmAuditBatch(ctx, queryPaths)
			if berr != nil {
				batchMap = nil
				if logger != nil {
					logger.WarnContext(ctx, "STRM 审计分批查询索引失败，回退逐条实时复核", "error", berr.Error())
				}
			}
		}

		resolved = resolved[:0]
		checkEntries = checkEntries[:0]
		for _, item := range batch {
			var (
				entry   domain.StrmAuditEntry
				fullRec *domain.StrmRecord
				found   bool
			)
			if batchMap != nil {
				if e, ok := batchMap[item.cleanPath]; ok {
					entry = e
					found = true
				} else if item.rawPath != item.cleanPath {
					if e, ok := batchMap[item.rawPath]; ok {
						entry = e
						found = true
					}
				}
			}
			// 批量查询未命中或回退时，必须通过实时 GetStrmByPath 二次复核，且绝不忽略读库错误
			if !found && a.store != nil {
				rec, rerr := a.store.GetStrmByPath(ctx, item.cleanPath)
				if rerr != nil {
					recordCheckError(item.pIdx, item.cleanPath, fmt.Errorf("查询 STRM 索引失败: %w", rerr))
					continue
				}
				if rec == nil && item.rawPath != item.cleanPath {
					rec, rerr = a.store.GetStrmByPath(ctx, item.rawPath)
					if rerr != nil {
						recordCheckError(item.pIdx, item.cleanPath, fmt.Errorf("查询 STRM 索引失败: %w", rerr))
						continue
					}
				}
				if rec != nil {
					fullRec = rec
					entry = domain.StrmAuditEntry{
						StrmPath:     rec.StrmPath,
						StorageSlug:  rec.StorageSlug,
						RemoteFileID: rec.RemoteFileID,
						PickCode:     rec.PickCode,
						ShareCode:    rec.ShareCode,
						CloudPath:    rec.CloudPath,
					}
					found = true
				}
			}
			if !found {
				handleMissingRecord(item)
				continue
			}
			resolved = append(resolved, auditResolvedItem{
				item:    item,
				entry:   entry,
				fullRec: fullRec,
			})
			checkEntries = append(checkEntries, entry)
		}

		if len(resolved) == 0 {
			return
		}
		if batchChecker != nil {
			results, cerr := batchChecker(ctx, checkEntries)
			if cerr == nil && len(results) == len(resolved) {
				for i, r := range results {
					applyCloudCheckResult(resolved[i], r.Exists, r.NewPickCode, r.Reason, r.Err)
				}
				return
			}
			if cerr != nil && logger != nil {
				logger.WarnContext(ctx, "STRM 审计批量云端校验失败，回退逐条校验", "error", cerr.Error())
			}
		}
		if checker != nil {
			for _, resItem := range resolved {
				rec := resItem.fullRec
				if rec == nil {
					rec = &domain.StrmRecord{
						StrmPath:     resItem.entry.StrmPath,
						StorageSlug:  resItem.entry.StorageSlug,
						RemoteFileID: resItem.entry.RemoteFileID,
						PickCode:     resItem.entry.PickCode,
						ShareCode:    resItem.entry.ShareCode,
						CloudPath:    resItem.entry.CloudPath,
					}
				}
				exists, newPickCode, chkErr := checker(ctx, rec)
				applyCloudCheckResult(resItem, exists, newPickCode, "", chkErr)
			}
			return
		}
		for _, resItem := range resolved {
			report.Partitions[resItem.item.pIdx].Healthy++
		}
	}

	var seenPaths map[string]bool
	if len(scanRoots) > 1 {
		seenPaths = make(map[string]bool)
	}
	seenDiskStrms := make(map[string]struct{})
	type rootScanState struct {
		statOK         bool
		seenAnyEntry   bool
		walkIOErrors   int
		firstWalkError error
	}
	rootStates := make(map[string]*rootScanState, len(scanRoots))
	for _, root := range scanRoots {
		st := &rootScanState{}
		rootStates[root] = st

		fi, statErr := os.Stat(root)
		if statErr != nil {
			st.walkIOErrors++
			st.firstWalkError = statErr
			recordCheckError(len(report.Partitions)-1, root, fmt.Errorf("STRM 根目录不可访问（疑似掉盘，已触发 Fail-Closed 保护）: %w", statErr))
			continue
		}
		if !fi.IsDir() {
			notDirErr := fmt.Errorf("STRM 根路径不是目录: %s", root)
			st.walkIOErrors++
			st.firstWalkError = notDirErr
			recordCheckError(len(report.Partitions)-1, root, notDirErr)
			continue
		}
		st.statOK = true

		werr := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if walkErr != nil {
				st.walkIOErrors++
				if st.firstWalkError == nil {
					st.firstWalkError = walkErr
				}
				rel, rerr := filepath.Rel(root, p)
				pIdx := len(report.Partitions) - 1
				if rerr == nil {
					pIdx = indexByPart[classify(rel)]
				}
				recordCheckError(pIdx, filepath.Clean(p), fmt.Errorf("遍历 STRM 目录 I/O 失败（将对该根触发 Fail-Closed 保护）: %w", walkErr))
				return nil
			}
			cleanP := filepath.Clean(p)
			if cleanP != root {
				st.seenAnyEntry = true
			}
			if d.IsDir() {
				return nil
			}
			if seenPaths != nil {
				if seenPaths[cleanP] {
					return nil
				}
				seenPaths[cleanP] = true
			}

			rel, _ := filepath.Rel(root, p)
			partName := classify(rel)
			pIdx := indexByPart[partName]

			if IsProtectedCompanionPath(p) {
				report.Partitions[pIdx].Protected++
				return nil
			}
			if !strings.HasSuffix(strings.ToLower(p), ".strm") {
				return nil
			}

			seenDiskStrms[cleanP] = struct{}{}
			report.TotalStrm++
			report.Partitions[pIdx].TotalStrm++

			expectedInfo, statErr := os.Lstat(cleanP)
			if statErr != nil {
				if os.IsNotExist(statErr) {
					return nil
				}
				recordCheckError(pIdx, cleanP, fmt.Errorf("读取 STRM 文件信息失败: %w", statErr))
				return nil
			}
			if a.writer != nil && a.writer.IsPendingCommit(cleanP) {
				report.Partitions[pIdx].Healthy++
				return nil
			}

			batch = append(batch, auditPendingItem{
				rawPath:      p,
				cleanPath:    cleanP,
				partName:     partName,
				pIdx:         pIdx,
				expectedInfo: expectedInfo,
			})
			if len(batch) >= auditBatchSize {
				flushBatch()
			}
			return nil
		})
		flushBatch()
		if werr != nil {
			walkErrFinal = werr
			break
		}
	}

	isRootHealthyForReverseCleanup := func(root string) bool {
		st := rootStates[root]
		return st != nil && st.statOK && st.seenAnyEntry && st.walkIOErrors == 0
	}
	anyHealthyRoot := false
	for _, root := range scanRoots {
		if isRootHealthyForReverseCleanup(root) {
			anyHealthyRoot = true
			continue
		}
		if logger != nil {
			st := rootStates[root]
			reason := "empty_root"
			errDetail := ""
			if st != nil && !st.statOK {
				reason = "stat_failed"
				if st.firstWalkError != nil {
					errDetail = st.firstWalkError.Error()
				}
			} else if st != nil && st.walkIOErrors > 0 {
				reason = "walk_io_error"
				if st.firstWalkError != nil {
					errDetail = st.firstWalkError.Error()
				}
			}
			logger.WarnContext(ctx, "STRM 根目录异常或为空，已对该根触发 Fail-Closed 跳过反向 DB 清理",
				"root", root, "reason", reason, "io_errors", st.walkIOErrors, "error", errDetail)
		}
	}

	// Issue #182/#184 防线 3：反向游标审计 strm_record 表，检出并可选安全清理：
	// 1) 本地磁盘 .strm 已不存在的纯 DB 僵尸行（disk_missing，严禁调任何云端删除 API）；
	// 2) 共享同一 (storage_slug, remote_file_id) 的重复旧路径行（duplicate_remote_file_id，Fail-Closed 仅在确证唯一权威活记录后清理旧路径）。
	// 多根独立 Fail-Closed 保护：按各根目录独立追踪 os.Stat、WalkDir I/O 错误与非空状态，
	// 任意异常或空盘根严格跳过反向清理，绝不误删掉盘卷的 strm_record，同时不影响其他健康卷。
	if walkErrFinal == nil && anyHealthyRoot && ctx.Err() == nil {
		if cursorStore, ok := a.store.(AuditStrmCursorStore); ok && cursorStore != nil {
			resolveRootRel := func(cleanStrm string) (string, string, bool) {
				bestRoot := ""
				for _, r := range scanRoots {
					if domain.PathSameOrUnder(cleanStrm, r) && len(r) > len(bestRoot) {
						bestRoot = r
					}
				}
				if bestRoot == "" {
					return "", "", false
				}
				rel, rerr := filepath.Rel(bestRoot, cleanStrm)
				if rerr != nil {
					return "", "", false
				}
				return bestRoot, rel, true
			}

			type dupKey struct {
				slug string
				fid  string
			}
			firstByKey := make(map[dupKey]domain.StrmRecord)
			dupGroups := make(map[dupKey][]domain.StrmRecord)

			var afterID int64
			for {
				if ctx.Err() != nil {
					walkErrFinal = ctx.Err()
					break
				}
				recs, lerr := cursorStore.ListStrmRecordsAfterID(ctx, afterID, auditBatchSize)
				if lerr != nil {
					recordCheckError(len(report.Partitions)-1, "", fmt.Errorf("反向扫描 strm_record 失败: %w", lerr))
					break
				}
				if len(recs) == 0 {
					break
				}
				for _, rec := range recs {
					if rec.ID > afterID {
						afterID = rec.ID
					}
					cleanP := filepath.Clean(strings.TrimSpace(rec.StrmPath))
					if cleanP == "" || cleanP == "." {
						continue
					}
					matchedRoot, rel, inScope := resolveRootRel(cleanP)
					if !inScope || !isRootHealthyForReverseCleanup(matchedRoot) {
						continue
					}
					partName := classify(rel)
					pIdx := indexByPart[partName]

					if _, seen := seenDiskStrms[cleanP]; !seen {
						if a.writer != nil && a.writer.IsPendingCommit(cleanP) {
							continue
						}
						if _, statErr := os.Lstat(cleanP); os.IsNotExist(statErr) {
							finding := AuditFinding{
								Partition: partName,
								StrmPath:  rec.StrmPath,
								CloudPath: rec.CloudPath,
								Reason:    "disk_missing",
							}
							if !dryRun {
								if a.writer != nil {
									a.writer.RecordSelfDelete(cleanP)
								}
								if derr := cursorStore.DeleteStrmByPath(ctx, rec.StrmPath); derr != nil {
									recordCheckError(pIdx, cleanP, fmt.Errorf("清理 DB 僵尸 strm_record 失败: %w", derr))
									continue
								}
								finding.Cleaned = true
								report.TotalClean++
								report.Partitions[pIdx].Cleaned++
							}
							report.TotalDead++
							report.Partitions[pIdx].DeadLinks++
							report.Partitions[pIdx].Findings = append(report.Partitions[pIdx].Findings, finding)
							continue
						}
					}

					// 仍在磁盘上的非分享记录：按 (storage_slug, remote_file_id) 检测共享 ID 重复旧路径
					if strings.TrimSpace(rec.RemoteFileID) != "" && strings.TrimSpace(rec.ShareCode) == "" {
						slug := strings.ToLower(strings.TrimSpace(rec.StorageSlug))
						if slug == "" {
							slug = "u115"
						}
						dk := dupKey{slug: slug, fid: strings.TrimSpace(rec.RemoteFileID)}
						if grp, exists := dupGroups[dk]; exists {
							dupGroups[dk] = append(grp, rec)
						} else if first, seenFirst := firstByKey[dk]; seenFirst {
							dupGroups[dk] = []domain.StrmRecord{first, rec}
						} else {
							firstByKey[dk] = rec
						}
					}
				}
				if len(recs) < auditBatchSize {
					break
				}
			}

			// 对共享同一 (storage_slug, remote_file_id) 的重复组执行 Fail-Closed 权威路径核验：
			// 仅当无查云错误且精确确认有且仅有 1 条存活权威路径（winner）时，才清理其余过期旧路径记录（绝不删云端或 winner）。
			for dk, grp := range dupGroups {
				if len(grp) <= 1 || ctx.Err() != nil {
					continue
				}
				entries := make([]domain.StrmAuditEntry, len(grp))
				for i, r := range grp {
					entries[i] = domain.StrmAuditEntry{
						StrmPath:     r.StrmPath,
						StorageSlug:  r.StorageSlug,
						RemoteFileID: r.RemoteFileID,
						PickCode:     r.PickCode,
						ShareCode:    r.ShareCode,
						CloudPath:    r.CloudPath,
					}
				}
				var checkRes []CloudBatchCheckResult
				var grpErr error
				if batchChecker != nil {
					checkRes, grpErr = batchChecker(ctx, entries)
				} else if checker != nil {
					checkRes = make([]CloudBatchCheckResult, len(grp))
					for i := range grp {
						ex, pc, cerr := checker(ctx, &grp[i])
						checkRes[i] = CloudBatchCheckResult{Exists: ex, NewPickCode: pc, Err: cerr}
					}
				}
				if grpErr != nil || len(checkRes) != len(grp) {
					if logger != nil {
						logger.WarnContext(ctx, "重复 remote_file_id 分组核验异常，Fail-Closed 保守跳过清理",
							"storage", dk.slug, "remote_file_id", dk.fid, "count", len(grp))
					}
					continue
				}
				winnerIdx := -1
				aliveCount := 0
				hasErr := false
				for i, r := range checkRes {
					if r.Err != nil {
						hasErr = true
						break
					}
					if r.Exists {
						aliveCount++
						winnerIdx = i
					}
				}
				if hasErr || aliveCount != 1 || winnerIdx < 0 {
					if logger != nil {
						logger.WarnContext(ctx, "重复 remote_file_id 分组未能唯一确认权威活路径，Fail-Closed 保守保留全部记录",
							"storage", dk.slug, "remote_file_id", dk.fid, "count", len(grp), "alive_count", aliveCount, "has_err", hasErr)
					}
					continue
				}
				winnerClean := filepath.Clean(strings.TrimSpace(grp[winnerIdx].StrmPath))
				for i, stale := range grp {
					if i == winnerIdx {
						continue
					}
					staleClean := filepath.Clean(strings.TrimSpace(stale.StrmPath))
					if staleClean == "" || staleClean == winnerClean {
						continue
					}
					if _, alreadyReported := reportedDeadPaths[staleClean]; alreadyReported {
						continue
					}
					staleRoot, rel, ok := resolveRootRel(staleClean)
					if !ok || !isRootHealthyForReverseCleanup(staleRoot) {
						continue
					}
					partName := classify(rel)
					pIdx := indexByPart[partName]
					finding := AuditFinding{
						Partition: partName,
						StrmPath:  stale.StrmPath,
						CloudPath: stale.CloudPath,
						Reason:    "duplicate_remote_file_id",
					}
					if !dryRun {
						cleanedOK := false
						if a.writer != nil {
							if derr := a.writer.SafeDeleteStrm(ctx, stale.StrmPath); derr == nil || os.IsNotExist(derr) {
								if os.IsNotExist(derr) {
									_ = cursorStore.DeleteStrmByPath(ctx, stale.StrmPath)
								}
								cleanedOK = true
							} else {
								recordCheckError(pIdx, staleClean, fmt.Errorf("清理重复 remote_file_id 旧 STRM 失败: %w", derr))
							}
						} else if derr := cursorStore.DeleteStrmByPath(ctx, stale.StrmPath); derr == nil {
							cleanedOK = true
						} else {
							recordCheckError(pIdx, staleClean, fmt.Errorf("清理重复 remote_file_id 旧记录失败: %w", derr))
						}
						if cleanedOK {
							finding.Cleaned = true
							report.TotalClean++
							report.Partitions[pIdx].Cleaned++
						}
					}
					report.TotalDead++
					report.Partitions[pIdx].DeadLinks++
					report.Partitions[pIdx].Findings = append(report.Partitions[pIdx].Findings, finding)
				}
			}
		}
	}
	err := walkErrFinal
	if err == nil && firstCheckErr != nil {
		err = fmt.Errorf("STRM 审计存在 %d 处索引或文件校验异常: %w", report.TotalErrors, firstCheckErr)
	}
	report.FinishedAt = time.Now()
	if logger != nil {
		elapsedMs := report.FinishedAt.Sub(report.StartedAt).Milliseconds()
		manual := IsManualAudit(ctx)
		switch {
		case err != nil:
			logger.WarnContext(ctx, "STRM 死链审计巡检中断",
				"dry_run", dryRun, "manual", manual, "total", report.TotalStrm, "dead", report.TotalDead,
				"cleaned", report.TotalClean, "healed", report.TotalHealed, "span_ms", elapsedMs, "error", err.Error())
		case report.TotalDead > 0 || report.TotalClean > 0:
			logger.WarnContext(ctx, fmt.Sprintf("STRM 巡检完成：发现 %d 条死链/孤儿，已清理 %d 条，自愈 %d 条（共扫 %d 条）",
				report.TotalDead, report.TotalClean, report.TotalHealed, report.TotalStrm),
				"dry_run", dryRun, "manual", manual, "count", report.TotalStrm, "dead", report.TotalDead,
				"cleaned", report.TotalClean, "healed", report.TotalHealed, "span_ms", elapsedMs)
		case report.TotalHealed > 0:
			logger.InfoContext(ctx, fmt.Sprintf("STRM 巡检完成：已自动修复 %d 条漂移 pick_code（共扫 %d 条）",
				report.TotalHealed, report.TotalStrm),
				"dry_run", dryRun, "manual", manual, "count", report.TotalStrm, "dead", 0,
				"healed", report.TotalHealed, "span_ms", elapsedMs)
		case manual:
			logger.InfoContext(ctx, fmt.Sprintf("STRM 手动巡检完成：健康无死链（共扫 %d 条）", report.TotalStrm),
				"dry_run", dryRun, "manual", true, "count", report.TotalStrm, "dead", 0,
				"healed", 0, "span_ms", elapsedMs)
		default:
			logger.DebugContext(ctx, fmt.Sprintf("STRM 巡检健康无死链（共扫 %d 条）", report.TotalStrm),
				"dry_run", dryRun, "manual", false, "count", report.TotalStrm, "dead", 0, "span_ms", elapsedMs)
		}
	}
	return report, err
}

// ============================
// ShareMount 分享不落盘直挂 STRM
// ============================

// ShareMountFile 表示待直挂的单个分享视频条目。
type ShareMountFile struct {
	RemoteFileID     string `json:"remote_file_id"`
	RelPath          string `json:"rel_path"` // 在分享挂载根目录下的相对媒体路径
	FileSize         int64  `json:"file_size"`
	ShareCode        string `json:"share_code"`
	ShareReceiveCode string `json:"share_receive_code"`
}

// ShareMounter 实现 115 分享不落盘直挂 STRM（写入 share_code/share_receive_code 并标记 MediaInfo pending 待 P2 探测）。
type ShareMounter struct {
	writer *Writer
	store  domain.StrmMetaStore
}

func NewShareMounter(writer *Writer, store domain.StrmMetaStore) *ShareMounter {
	return &ShareMounter{writer: writer, store: store}
}

func (m *ShareMounter) MountFiles(ctx context.Context, mountPrefix string, storageSlug string, files []ShareMountFile) ([]WriteResult, error) {
	if storageSlug == "" {
		storageSlug = "u115"
	}
	var results []WriteResult
	for _, f := range files {
		if f.ShareCode == "" || f.RemoteFileID == "" || f.RelPath == "" {
			continue
		}
		rawRel := path.Join(strings.Trim(mountPrefix, "/"), strings.TrimPrefix(f.RelPath, "/"))
		mediaRel, err := domain.NewMediaRelPath(rawRel)
		if err != nil {
			return results, err
		}
		// 虚拟云路径（绝非 HTTP URL），满足 strm_record.cloud_path 强断言
		virtualCloudPath := "/share/" + f.ShareCode + "/" + strings.TrimPrefix(f.RelPath, "/")
		res, err := m.writer.WriteAtomic(ctx, WriteInput{
			MediaRelPath:     mediaRel,
			StorageSlug:      storageSlug,
			RemoteFileID:     f.RemoteFileID,
			ShareCode:        f.ShareCode,
			ShareReceiveCode: f.ShareReceiveCode,
			CloudPath:        virtualCloudPath,
			FileSize:         f.FileSize,
			Source:           "share_mount",
			CloudUploaded:    true,
		})
		if err != nil {
			return results, err
		}
		if m.store != nil {
			_ = m.store.UpsertStrmMediaInfo(ctx, &domain.StrmMediaInfo{
				StorageSlug:  storageSlug,
				MediaKey:     "share:" + f.ShareCode + ":" + f.RemoteFileID,
				MediaRelPath: mediaRel.String(),
				FileSize:     f.FileSize,
				ProbedSource: "cloud_head",
				ProbeStatus:  "pending",
				UpdatedAt:    time.Now(),
			})
		}
		results = append(results, *res)
	}
	return results, nil
}

// ============================
// StrmPlayHealth 播放故障自愈
// ============================

// PlayHealResult 描述一次播放故障自愈结果。
type PlayHealResult struct {
	StrmPath    string `json:"strm_path"`
	Action      string `json:"action"` // healthy | refreshed_pickcode | dead_link | skipped
	NewPickCode string `json:"new_pick_code,omitempty"`
}

type batchPlayOutcomeStore interface {
	RecordStrmPlayOutcomesBatch(ctx context.Context, deltas []domain.StrmPlayOutcomeDelta) error
}

// PlayHealthMonitor 实现 StrmPlayHealth 播放故障追踪与自动重刷 pick_code / 重建 .strm 自愈。
type PlayHealthMonitor struct {
	writer        *Writer
	store         domain.StrmMetaStore
	checker       CloudExistenceChecker
	failThreshold int
	logger        *slog.Logger
	flushInterval time.Duration

	mu              sync.Mutex
	consecutive     map[string]int
	pendingOutcomes map[string]domain.StrmPlayOutcomeDelta
	healing         map[string]bool
	flusherStarted  bool
	closed          bool

	flushCh   chan struct{}
	stopCh    chan struct{}
	bgCtx     context.Context
	bgCancel  context.CancelFunc
	closeOnce sync.Once
	wg        sync.WaitGroup
}

// SetLogger 注入 STRM 播放自愈结构化日志记录器。
func (h *PlayHealthMonitor) SetLogger(l *slog.Logger) {
	if h != nil {
		h.logger = l
	}
}

func NewPlayHealthMonitor(writer *Writer, store domain.StrmMetaStore, checker CloudExistenceChecker, failThreshold int) *PlayHealthMonitor {
	if failThreshold <= 0 {
		failThreshold = 2
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	return &PlayHealthMonitor{
		writer:          writer,
		store:           store,
		checker:         checker,
		failThreshold:   failThreshold,
		flushInterval:   3 * time.Second,
		consecutive:     make(map[string]int),
		pendingOutcomes: make(map[string]domain.StrmPlayOutcomeDelta),
		healing:         make(map[string]bool),
		flushCh:         make(chan struct{}, 1),
		stopCh:          make(chan struct{}),
		bgCtx:           bgCtx,
		bgCancel:        bgCancel,
	}
}

func (h *PlayHealthMonitor) ensureFlusherStartedLocked() {
	if h == nil || h.flusherStarted || h.closed {
		return
	}
	h.flusherStarted = true
	interval := h.flushInterval
	if interval <= 0 {
		interval = 3 * time.Second
	}
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-h.stopCh:
				return
			case <-h.flushCh:
				flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = h.Flush(flushCtx)
				cancel()
			case <-ticker.C:
				flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = h.Flush(flushCtx)
				cancel()
			}
		}
	}()
}

// RecordOutcomeAsync 非阻塞记录播放成功/失败统计：计数先入内存缓冲定时批量刷库，
// 失败达阈值时去重异步触发自愈，彻底避免在 P0 /redirect 响应前阻塞写 SQLite 或等待云端核验。
func (h *PlayHealthMonitor) RecordOutcomeAsync(strmPath string, ok bool) {
	if h == nil || strmPath == "" {
		return
	}
	now := time.Now().UTC()
	var (
		needFlush bool
		needHeal  bool
		fails     int
		isClosed  bool
	)
	h.mu.Lock()
	isClosed = h.closed
	if !isClosed {
		if h.pendingOutcomes == nil {
			h.pendingOutcomes = make(map[string]domain.StrmPlayOutcomeDelta)
		}
		d := h.pendingOutcomes[strmPath]
		d.StrmPath = strmPath
		if ok {
			d.OKDelta++
			delete(h.consecutive, strmPath)
		} else {
			d.FailDelta++
			h.consecutive[strmPath]++
			fails = h.consecutive[strmPath]
			if fails >= h.failThreshold && h.checker != nil && !h.healing[strmPath] {
				if h.healing == nil {
					h.healing = make(map[string]bool)
				}
				h.healing[strmPath] = true
				needHeal = true
			}
		}
		d.LastPlayAt = now
		h.pendingOutcomes[strmPath] = d
		needFlush = len(h.pendingOutcomes) >= 64
		h.ensureFlusherStartedLocked()
		if needHeal {
			h.wg.Add(1)
		}
	}
	h.mu.Unlock()

	if isClosed {
		return
	}
	if needFlush {
		select {
		case h.flushCh <- struct{}{}:
		default:
		}
	}
	if !ok && !needHeal && fails > 0 && fails < h.failThreshold && h.logger != nil {
		h.logger.Debug("记录 STRM 播放失败（未达自愈阈值）",
			"strm_path", strmPath, "fails", fails, "threshold", h.failThreshold)
	}
	if needHeal {
		go func(target string) {
			defer h.wg.Done()
			defer func() {
				h.mu.Lock()
				delete(h.healing, target)
				h.mu.Unlock()
			}()
			parent := h.bgCtx
			if parent == nil {
				parent = context.Background()
			}
			healCtx, cancel := context.WithTimeout(parent, 20*time.Second)
			defer cancel()
			_, _ = h.Heal(healCtx, target)
		}(strmPath)
	}
}

func (h *PlayHealthMonitor) restorePendingDeltas(deltas []domain.StrmPlayOutcomeDelta) {
	if len(deltas) == 0 {
		return
	}
	h.mu.Lock()
	if h.pendingOutcomes == nil {
		h.pendingOutcomes = make(map[string]domain.StrmPlayOutcomeDelta, len(deltas))
	}
	for _, d := range deltas {
		if d.StrmPath == "" || (d.OKDelta == 0 && d.FailDelta == 0) {
			continue
		}
		cur := h.pendingOutcomes[d.StrmPath]
		cur.StrmPath = d.StrmPath
		cur.OKDelta += d.OKDelta
		cur.FailDelta += d.FailDelta
		if d.LastPlayAt.After(cur.LastPlayAt) {
			cur.LastPlayAt = d.LastPlayAt
		}
		h.pendingOutcomes[d.StrmPath] = cur
	}
	h.mu.Unlock()
}

// Flush 将内存中累积的播放成功/失败计数批量落盘至存储层；若遇瞬时写库失败则回滚增量待下次重试。
func (h *PlayHealthMonitor) Flush(ctx context.Context) error {
	if h == nil || h.store == nil {
		return nil
	}
	h.mu.Lock()
	if len(h.pendingOutcomes) == 0 {
		h.mu.Unlock()
		return nil
	}
	deltas := make([]domain.StrmPlayOutcomeDelta, 0, len(h.pendingOutcomes))
	for _, d := range h.pendingOutcomes {
		deltas = append(deltas, d)
	}
	h.pendingOutcomes = make(map[string]domain.StrmPlayOutcomeDelta)
	h.mu.Unlock()

	if batchStore, ok := h.store.(batchPlayOutcomeStore); ok {
		if err := batchStore.RecordStrmPlayOutcomesBatch(ctx, deltas); err != nil {
			h.restorePendingDeltas(deltas)
			return err
		}
		return nil
	}
	var (
		firstErr error
		failed   []domain.StrmPlayOutcomeDelta
	)
	for _, d := range deltas {
		var rem domain.StrmPlayOutcomeDelta
		rem.StrmPath = d.StrmPath
		rem.LastPlayAt = d.LastPlayAt
		for i := int64(0); i < d.OKDelta; i++ {
			if err := h.store.RecordStrmPlayOutcome(ctx, d.StrmPath, true); err != nil {
				rem.OKDelta++
				if firstErr == nil {
					firstErr = err
				}
			}
		}
		for i := int64(0); i < d.FailDelta; i++ {
			if err := h.store.RecordStrmPlayOutcome(ctx, d.StrmPath, false); err != nil {
				rem.FailDelta++
				if firstErr == nil {
					firstErr = err
				}
			}
		}
		if rem.OKDelta > 0 || rem.FailDelta > 0 {
			failed = append(failed, rem)
		}
	}
	if len(failed) > 0 {
		h.restorePendingDeltas(failed)
	}
	return firstErr
}

// Close 停止后台刷盘与自愈协程并将剩余缓冲播放计数同步落盘。
func (h *PlayHealthMonitor) Close(ctx context.Context) error {
	if h == nil {
		return nil
	}
	var flushErr error
	h.closeOnce.Do(func() {
		h.mu.Lock()
		h.closed = true
		h.mu.Unlock()
		if h.bgCancel != nil {
			h.bgCancel()
		}
		if h.stopCh != nil {
			close(h.stopCh)
		}
		h.wg.Wait()
		if ctx == nil {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
		}
		flushErr = h.Flush(ctx)
	})
	return flushErr
}

// ReportOutcome 记录播放成功/失败；连续失败达阈值时自动执行重刷 pick_code 并原子重建 .strm。
func (h *PlayHealthMonitor) ReportOutcome(ctx context.Context, strmPath string, ok bool) (*PlayHealResult, error) {
	if h.store != nil && strmPath != "" {
		_ = h.store.RecordStrmPlayOutcome(ctx, strmPath, ok)
	}
	if ok {
		h.mu.Lock()
		delete(h.consecutive, strmPath)
		h.mu.Unlock()
		return &PlayHealResult{StrmPath: strmPath, Action: "healthy"}, nil
	}

	h.mu.Lock()
	h.consecutive[strmPath]++
	fails := h.consecutive[strmPath]
	h.mu.Unlock()

	if fails < h.failThreshold {
		if h.logger != nil {
			h.logger.DebugContext(ctx, "记录 STRM 播放失败（未达自愈阈值）",
				"strm_path", strmPath, "fails", fails, "threshold", h.failThreshold)
		}
		return &PlayHealResult{StrmPath: strmPath, Action: "skipped"}, nil
	}
	return h.Heal(ctx, strmPath)
}

// Heal 主动核验并尝试自愈指定 .strm 的 pick_code 或重建 .strm 文件。
func (h *PlayHealthMonitor) Heal(ctx context.Context, strmPath string) (*PlayHealResult, error) {
	startAt := time.Now()
	if h.store == nil || h.checker == nil {
		return nil, errors.New("strm: PlayHealthMonitor 缺少 store 或 checker")
	}
	rec, err := h.store.GetStrmByPath(ctx, strmPath)
	if err != nil || rec == nil {
		return nil, ErrStrmRecordNotFound
	}
	exists, newPickCode, err := h.checker(ctx, rec)
	if err != nil {
		if h.logger != nil {
			h.logger.WarnContext(ctx, fmt.Sprintf("STRM 播放自愈云端核验失败：%s", filepath.Base(strmPath)),
				"action", "heal_error", "strm_path", strmPath, "span_ms", time.Since(startAt).Milliseconds(), "error", err.Error())
		}
		return nil, err
	}
	if !exists {
		if h.logger != nil {
			h.logger.WarnContext(ctx, fmt.Sprintf("STRM 播放自愈判定远端死链：%s", filepath.Base(strmPath)),
				"action", "dead_link", "strm_path", strmPath, "cloud_path", rec.CloudPath, "span_ms", time.Since(startAt).Milliseconds())
		}
		return &PlayHealResult{StrmPath: strmPath, Action: "dead_link"}, nil
	}
	if newPickCode != "" && newPickCode != rec.PickCode {
		mediaRel, err := domain.NewMediaRelPath(rec.MediaRelPath)
		if err != nil {
			return nil, err
		}
		_, err = h.writer.WriteAtomic(ctx, WriteInput{
			MediaRelPath:     mediaRel,
			TargetStrmPath:   rec.StrmPath,
			StorageSlug:      rec.StorageSlug,
			RemoteFileID:     rec.RemoteFileID,
			PickCode:         newPickCode,
			ShareCode:        rec.ShareCode,
			ShareReceiveCode: rec.ShareReceiveCode,
			CloudPath:        rec.CloudPath,
			FileSize:         rec.FileSize,
			SHA1:             rec.SHA1,
			Source:           rec.Source,
			TransferID:       rec.TransferID,
			CloudUploaded:    rec.CloudUploaded,
		})
		if err != nil {
			if h.logger != nil {
				h.logger.WarnContext(ctx, fmt.Sprintf("STRM 播放自愈重建文件失败：%s", filepath.Base(strmPath)),
					"action", "heal_write_failed", "strm_path", strmPath, "error", err.Error())
			}
			return nil, err
		}
		h.mu.Lock()
		delete(h.consecutive, strmPath)
		h.mu.Unlock()
		if h.logger != nil {
			h.logger.InfoContext(ctx, fmt.Sprintf("STRM 播放自愈成功：已重刷 pick_code 并原子重建 %s", filepath.Base(strmPath)),
				"action", "refreshed_pickcode", "strm_path", strmPath, "pick_code", newPickCode,
				"span_ms", time.Since(startAt).Milliseconds())
		}
		return &PlayHealResult{
			StrmPath:    strmPath,
			Action:      "refreshed_pickcode",
			NewPickCode: newPickCode,
		}, nil
	}
	return &PlayHealResult{StrmPath: strmPath, Action: "healthy"}, nil
}
