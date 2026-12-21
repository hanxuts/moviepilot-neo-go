package logging

import (
	"archive/zip"
	"bufio"
	"bytes"
	"container/heap"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var zstdDecoderPool = sync.Pool{
	New: func() any {
		dec, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil
		}
		return dec
	},
}

// initDiskAndSeedSeq 在 Manager 启动时单次遍历日志目录：
// 清理残余临时压缩文件、初始化磁盘字节账本、续压异常残留的轮转文件，
// 并从 seq_state.json、活跃/轮转尾块以及必要时的最新 .jsonl.zst 归档中恢复最大 Seq，确保重启绝不归零。
func (m *Manager) initDiskAndSeedSeq() {
	if m.scopesDir == "" {
		return
	}
	stateSeq := m.loadSeqState()
	maxSeq := stateSeq

	entries, err := os.ReadDir(m.scopesDir)
	if err != nil {
		if maxSeq > m.nextSeq.Load() {
			m.nextSeq.Store(maxSeq)
		}
		if stateSeq > 0 {
			m.persistedSeq.Store(stateSeq)
		}
		return
	}

	var pendingRotates []*archiveFileMeta
	activeSeqByScope := make(map[string]int64, 16)
	latestArchiveByScope := make(map[string]*archiveFileMeta, 16)

	isNewerArchive := func(cand, cur *archiveFileMeta) bool {
		if cur == nil {
			return true
		}
		if cand.orderKey != "" && cur.orderKey != "" && cand.orderKey != cur.orderKey {
			return cand.orderKey > cur.orderKey
		}
		if !cand.modTime.Equal(cur.modTime) {
			return cand.modTime.After(cur.modTime)
		}
		return cand.path > cur.path
	}

	m.diskMu.Lock()
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		scope, kind, orderKey, ok := parseScopeFileName(name)
		if !ok {
			continue
		}
		fp := filepath.Join(m.scopesDir, name)
		if kind == logFileArchiveTmp {
			_ = os.Remove(fp)
			continue
		}

		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		sz := info.Size()
		m.hadPreExisting = true
		actC, archC := m.getScopeCountersLocked(scope)

		switch kind {
		case logFileActive:
			actC.Add(sz)
			if seq := seedSeqFromFileTail(fp, seedTailChunkSize); seq > 0 {
				if seq > activeSeqByScope[scope] {
					activeSeqByScope[scope] = seq
				}
				if seq > maxSeq {
					maxSeq = seq
				}
			}
		case logFileRotating:
			archC.Add(sz)
			if seq := seedSeqFromFileTail(fp, seedTailChunkSize); seq > 0 {
				if seq > activeSeqByScope[scope] {
					activeSeqByScope[scope] = seq
				}
				if seq > maxSeq {
					maxSeq = seq
				}
			}
			meta := &archiveFileMeta{
				path:     fp,
				scope:    scope,
				kind:     logFileRotating,
				orderKey: orderKey,
				size:     sz,
				modTime:  info.ModTime(),
			}
			m.archives[fp] = meta
			pendingRotates = append(pendingRotates, meta)
		case logFileArchive:
			archC.Add(sz)
			meta := &archiveFileMeta{
				path:     fp,
				scope:    scope,
				kind:     logFileArchive,
				orderKey: orderKey,
				size:     sz,
				modTime:  info.ModTime(),
			}
			m.archives[fp] = meta
			if isNewerArchive(meta, latestArchiveByScope[scope]) {
				latestArchiveByScope[scope] = meta
			}
		}
	}
	m.diskMu.Unlock()

	// 若某板块活跃/轮转文件为空（例如刚轮转截断完）或无 seq_state.json，回退解码其最新 .jsonl.zst 归档恢复最大 Seq
	for sc, meta := range latestArchiveByScope {
		if activeSeqByScope[sc] > 0 && stateSeq > 0 {
			continue
		}
		minSeq, aMaxSeq, minTsMs, maxTsMs := seedMetaFromZstArchive(meta.path)
		if aMaxSeq > 0 {
			m.updateArchiveMeta(meta.path, minSeq, aMaxSeq, minTsMs, maxTsMs)
			if aMaxSeq > maxSeq {
				maxSeq = aMaxSeq
			}
		}
	}

	if maxSeq > m.nextSeq.Load() {
		m.nextSeq.Store(maxSeq)
	}
	if stateSeq > 0 {
		m.persistedSeq.Store(stateSeq)
	}

	// 启动自愈：将上次崩溃尚未压缩完成的 .rotating.jsonl 异步压为 .jsonl.zst
	for _, meta := range pendingRotates {
		base := strings.TrimSuffix(meta.path, rotatingFileSuffix)
		zstPath := base + ".jsonl.zst"
		m.rotateWg.Add(1)
		go m.compressRotatedArchiveAsync(meta.scope, meta.path, zstPath, meta.orderKey, meta.size, 0, 0, 0, 0, false)
	}
}

// seedMetaFromZstArchive 轻量流式扫描单个 .jsonl.zst 归档提取最小/最大 Seq 与时间戳（不计入查询解码指标）。
func seedMetaFromZstArchive(path string) (minSeq, maxSeq, minTsMs, maxTsMs int64) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, 0, 0
	}
	defer f.Close()

	dec := acquireZstdDecoder(f)
	if dec == nil {
		return 0, 0, 0, 0
	}
	defer releaseZstdDecoder(dec)

	scanner := bufio.NewScanner(dec)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		seq, tsMs, ok := extractRecordSeqAndTs(line)
		if !ok {
			var rec domain.LogRecord
			if json.Unmarshal(line, &rec) != nil {
				continue
			}
			seq, tsMs = rec.Seq, rec.TimestampMs
		}
		if seq > 0 {
			if minSeq == 0 || seq < minSeq {
				minSeq = seq
			}
			if seq > maxSeq {
				maxSeq = seq
			}
		}
		if tsMs > 0 {
			if minTsMs == 0 || tsMs < minTsMs {
				minTsMs = tsMs
			}
			if tsMs > maxTsMs {
				maxTsMs = tsMs
			}
		}
	}
	return minSeq, maxSeq, minTsMs, maxTsMs
}

// DiskUsage 统计日志目录（活跃 .jsonl + 归档 .jsonl.zst）的总磁盘占用与各板块分项占用。
func (m *Manager) DiskUsage() (totalBytes int64, quotaMB int64, perScope map[string]int64) {
	perScope = make(map[string]int64)
	if m == nil {
		return 0, 200, perScope
	}
	quotaMB = m.cfg.MaxTotalBytes / (1024 * 1024)
	if quotaMB <= 0 {
		quotaMB = 200
	}
	if m.scopesDir == "" {
		return 0, quotaMB, perScope
	}

	// 低频状态查询前先刷盘，保证原子计数与磁盘实际体积严格一致
	_ = m.Flush()

	m.diskMu.RLock()
	for sc, c := range m.activeCounters {
		if v := c.Load(); v > 0 {
			perScope[sc] += v
			totalBytes += v
		}
	}
	for sc, c := range m.archiveCounters {
		if v := c.Load(); v > 0 {
			perScope[sc] += v
			totalBytes += v
		}
	}
	m.diskMu.RUnlock()

	return totalBytes, quotaMB, perScope
}

// ScopesStatus 返回全部 13 核心板块及已注册插件板块的状态、当前级别、磁盘体积与 1h 红黄告警计数。
func (m *Manager) ScopesStatus() []domain.LogScopeStatus {
	nowMs := time.Now().UTC().UnixMilli()
	_, _, perScopeBytes := m.DiskUsage()
	seen := make(map[string]bool)
	ordered := make([]string, 0, 16)
	for _, sc := range domain.CoreLogScopes() {
		seen[sc] = true
		ordered = append(ordered, sc)
	}

	m.ringsMu.RLock()
	var extras []string
	for sc := range m.rings {
		if !seen[sc] {
			seen[sc] = true
			extras = append(extras, sc)
		}
	}
	m.ringsMu.RUnlock()
	// 合并仅存在于磁盘的历史插件板块（重启后尚未产生新内存日志前仍可在侧栏展示）
	for sc, sz := range perScopeBytes {
		if sz > 0 && !seen[sc] {
			seen[sc] = true
			extras = append(extras, sc)
		}
	}
	sort.Strings(extras)
	ordered = append(ordered, extras...)

	out := make([]domain.LogScopeStatus, 0, len(ordered))
	for _, sc := range ordered {
		lvl, until := m.EffectiveLevel(sc)
		ring := m.getOrCreateRing(sc)
		ack := m.ackUntil(sc)
		warnCnt, errCnt, total := ring.counts1h(nowMs, ack.seq, ack.ms)
		label := scopeLabels[sc]
		if label == "" {
			if strings.HasPrefix(sc, "plugin:") {
				label = strings.TrimSpace(strings.TrimPrefix(sc, "plugin:"))
				if label == "" {
					label = scopeLabels[domain.ScopePlugin]
				}
			} else {
				label = sc
			}
		}
		out = append(out, domain.LogScopeStatus{
			Scope:          sc,
			Label:          label,
			Level:          levelToString(lvl),
			DefaultLevel:   levelToString(m.defaultLevel),
			OverrideUntil:  until,
			ErrorCount1h:   errCnt,
			WarningCount1h: warnCnt,
			TotalBuffered:  total,
			FileSize:       perScopeBytes[sc],
		})
	}
	return out
}

// MatchRecord 判断单条日志是否符合结构化查询过滤条件。
func MatchRecord(rec domain.LogRecord, params domain.LogQueryParams) bool {
	if params.Level != "" {
		reqLvl, err := ParseSlogLevel(params.Level)
		recLvl, _ := ParseSlogLevel(rec.Level)
		if err == nil && recLvl < reqLvl {
			return false
		}
	}
	if params.TraceID != "" && rec.TraceID != params.TraceID {
		return false
	}
	if params.Keyword != "" {
		kw := strings.ToLower(params.Keyword)
		matched := strings.Contains(strings.ToLower(rec.Message), kw) ||
			strings.Contains(strings.ToLower(rec.TraceID), kw)
		if !matched && len(rec.Fields) > 0 {
			if raw, err := json.Marshal(rec.Fields); err == nil {
				matched = strings.Contains(strings.ToLower(string(raw)), kw)
			}
		}
		if !matched {
			return false
		}
	}
	if !matchField(rec.Fields, "site", params.Site) {
		return false
	}
	if !matchField(rec.Fields, "sub_id", params.SubID) {
		return false
	}
	if !matchField(rec.Fields, "wf_id", params.WorkflowID) {
		return false
	}
	if !matchField(rec.Fields, "transfer_id", params.TransferID) {
		return false
	}
	if !matchField(rec.Fields, "pick_code", params.PickCode) {
		return false
	}
	return true
}

func matchField(fields map[string]any, key, want string) bool {
	if want == "" {
		return true
	}
	if len(fields) == 0 {
		return false
	}
	v, ok := fields[key]
	if !ok {
		return false
	}
	return strings.EqualFold(fmt.Sprint(v), want)
}

// QueryOptions 封装支持复合倒序游标 (BeforeTsMs, BeforeSeq) 的结构化查询参数。
type QueryOptions struct {
	domain.LogQueryParams
	BeforeTsMs int64 `json:"before_ts_ms,omitempty"`
}

// QueryResult 表示倒序游标分页查询结果（提供复合游标 NextCursorTsMs + NextCursor 防止时钟倒挂跳页）。
type QueryResult struct {
	Items          []domain.LogRecord `json:"items"`
	HasMore        bool               `json:"has_more"`
	NextCursor     int64              `json:"next_cursor,omitempty"`
	NextCursorTsMs int64              `json:"next_cursor_ts_ms,omitempty"`
	Scope          string             `json:"scope"`
}

type recDedupKey struct {
	tsMs int64
	seq  int64
}

type scopeDiskFile struct {
	path     string
	kind     logFileKind
	orderKey string
	modTime  time.Time
	minSeq   int64
	maxSeq   int64
	minTsMs  int64
	maxTsMs  int64
	hasMeta  bool
}

// beforeCursorMatches 严格判定记录 (tsMs, seq) 是否早于复合游标 (beforeTsMs, beforeSeq)。
func beforeCursorMatches(recTsMs, recSeq, beforeTsMs, beforeSeq int64) bool {
	if beforeTsMs > 0 {
		if recTsMs < beforeTsMs {
			return true
		}
		if recTsMs > beforeTsMs {
			return false
		}
		if beforeSeq > 0 {
			return recSeq < beforeSeq
		}
		return false
	}
	if beforeSeq > 0 {
		return recSeq < beforeSeq
	}
	return true
}

// Query 按板块与结构化字段执行倒序毫秒游标分页查询（兼容旧版仅传 BeforeSeq 客户端，自动解析锚点时间戳防止时钟倒挂跳过记录）。
func (m *Manager) Query(params domain.LogQueryParams) (QueryResult, error) {
	return m.QueryWithCursor(QueryOptions{LogQueryParams: params})
}

// QueryWithCursor 使用复合游标 (BeforeTsMs, BeforeSeq) 执行倒序分页查询（优先内存环缓冲，不足时结合逆向尾读与严格早停回溯活跃及 .zst 归档）。
func (m *Manager) QueryWithCursor(opts QueryOptions) (QueryResult, error) {
	params := opts.LogQueryParams
	normScope, err := NormalizeScope(params.Scope)
	if err != nil {
		return QueryResult{}, err
	}
	limit := params.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}

	ring := m.getOrCreateRing(normScope)
	memDesc := ring.snapshotDesc()

	beforeTsMs := opts.BeforeTsMs
	beforeSeq := params.BeforeSeq

	var diskFiles []scopeDiskFile
	diskFilesLoaded := false
	loadDiskFiles := func() []scopeDiskFile {
		if !diskFilesLoaded && m.scopesDir != "" {
			_ = m.Flush()
			diskFiles = m.listScopeDiskFilesNewestFirst(normScope)
			diskFilesLoaded = true
		}
		return diskFiles
	}

	// 兼容仅传 BeforeSeq（BeforeTsMs == 0）的旧客户端：先解析锚点记录时间戳升级为复合游标，
	// 避免时钟回拨或并发倒挂导致跳过所有更早记录；同次查询内缓存命中的归档记录避免二次解压。
	var anchorCachedPath string
	var anchorCachedRecs []domain.LogRecord
	var anchorCachedMeta [4]int64 // minSeq, maxSeq, minTsMs, maxTsMs
	if beforeSeq > 0 && beforeTsMs <= 0 {
		for _, rec := range memDesc {
			if rec.Seq == beforeSeq && rec.TimestampMs > 0 {
				beforeTsMs = rec.TimestampMs
				break
			}
		}
		if beforeTsMs <= 0 && m.scopesDir != "" {
			files := loadDiskFiles()
			for _, df := range files {
				if df.hasMeta && (df.maxSeq < beforeSeq || df.minSeq > beforeSeq) {
					continue
				}
				if df.kind == logFileArchive {
					var buf []domain.LogRecord
					var foundTs int64
					minS, maxS, minT, maxT := m.scanArchiveLines(df.path, false, nil, nil, func(rec domain.LogRecord) {
						if rec.Seq == beforeSeq && rec.TimestampMs > 0 {
							foundTs = rec.TimestampMs
						}
						buf = append(buf, rec)
					})
					if foundTs > 0 {
						beforeTsMs = foundTs
						anchorCachedPath = df.path
						anchorCachedRecs = buf
						anchorCachedMeta = [4]int64{minS, maxS, minT, maxT}
						break
					}
				} else {
					var foundTs int64
					_ = readJSONLReverse(df.path, reverseChunkSize, func(line []byte) bool {
						seq, tsMs, ok := extractRecordSeqAndTs(line)
						if !ok {
							var rec domain.LogRecord
							if json.Unmarshal(line, &rec) == nil {
								seq, tsMs = rec.Seq, rec.TimestampMs
							}
						}
						if seq == beforeSeq && tsMs > 0 {
							foundTs = tsMs
							return false
						}
						return true
					})
					if foundTs > 0 {
						beforeTsMs = foundTs
						break
					}
				}
			}
		}
	}

	seenKey := make(map[recDedupKey]bool, limit+16)
	results := make([]domain.LogRecord, 0, limit+1)

	tryAdd := func(rec domain.LogRecord) {
		dk := recDedupKey{tsMs: rec.TimestampMs, seq: rec.Seq}
		if seenKey[dk] {
			return
		}
		if !beforeCursorMatches(rec.TimestampMs, rec.Seq, beforeTsMs, beforeSeq) {
			return
		}
		if params.AfterSeq > 0 && rec.Seq <= params.AfterSeq {
			return
		}
		if !MatchRecord(rec, params) {
			return
		}
		seenKey[dk] = true
		results = append(results, rec)
	}

	full := false
	for _, rec := range memDesc {
		tryAdd(rec)
		if len(results) > limit {
			full = true
			break
		}
	}

	// 检查内存环是否已完整涵盖 AfterSeq 窗口或全系统最大 Seq 未超过 AfterSeq
	skipDiskForAfterSeq := false
	if !full && params.AfterSeq > 0 {
		if m.nextSeq.Load() <= params.AfterSeq {
			skipDiskForAfterSeq = true
		} else if len(memDesc) > 0 && memDesc[len(memDesc)-1].Seq > 0 && memDesc[len(memDesc)-1].Seq <= params.AfterSeq {
			skipDiskForAfterSeq = true
		}
	}

	if !full && !skipDiskForAfterSeq && m.scopesDir != "" {
		files := loadDiskFiles()
		for idx, df := range files {
			// 基于归档文件元数据做严格早停与新文件跳过，避免无效解压历史 .zst
			if df.hasMeta {
				if params.AfterSeq > 0 && df.maxSeq > 0 && df.maxSeq <= params.AfterSeq {
					break
				}
				if beforeTsMs > 0 {
					if df.minTsMs > 0 && (df.minTsMs > beforeTsMs || (df.minTsMs == beforeTsMs && beforeSeq > 0 && df.minSeq >= beforeSeq)) {
						continue
					}
				} else if beforeSeq > 0 && df.minSeq > 0 && df.minSeq >= beforeSeq {
					continue
				}
				if len(results) > limit {
					cutoffTs, _ := nthCutoffTsAndSeq(results, limit)
					if df.maxTsMs > 0 && df.maxTsMs < cutoffTs {
						break
					}
				}
			}

			var fileMinSeq, fileMaxSeq, fileMinTsMs int64
			var leAfterSeqCount int
			var stoppedEarly bool

			if df.kind == logFileArchive {
				if anchorCachedPath != "" && df.path == anchorCachedPath {
					fileMinSeq, fileMaxSeq, fileMinTsMs = anchorCachedMeta[0], anchorCachedMeta[1], anchorCachedMeta[2]
					for _, rec := range anchorCachedRecs {
						if params.AfterSeq > 0 && rec.Seq <= params.AfterSeq {
							leAfterSeqCount++
							continue
						}
						tryAdd(rec)
					}
				} else {
					var recs []domain.LogRecord
					recs, fileMinSeq, fileMaxSeq, fileMinTsMs, _, leAfterSeqCount = m.readArchiveFilteredDesc(df.path, params, beforeTsMs, beforeSeq, limit+1, seenKey)
					for _, rec := range recs {
						tryAdd(rec)
					}
				}
			} else {
				fileMinSeq, fileMaxSeq, fileMinTsMs, leAfterSeqCount, stoppedEarly = m.readPlainFileReverseFiltered(df.path, params, beforeTsMs, beforeSeq, limit, seenKey, &results, tryAdd)
			}

			// 基于刚扫出的文件边界严格早停更旧的 .zst 归档
			if params.AfterSeq > 0 {
				if fileMaxSeq > 0 && fileMaxSeq <= params.AfterSeq {
					break
				}
				if leAfterSeqCount >= 8 || (fileMinSeq > 0 && fileMinSeq <= params.AfterSeq-64) {
					break
				}
			}

			if len(results) > limit {
				// 若当前文件已经因尾读收集满且越过足够时间缓冲而早停，更旧文件必无法超越
				if stoppedEarly {
					break
				}
				if idx+1 < len(files) {
					nextDf := files[idx+1]
					cutoffTs, _ := nthCutoffTsAndSeq(results, limit)
					if nextDf.hasMeta && nextDf.maxTsMs > 0 && nextDf.maxTsMs < cutoffTs {
						break
					}
					if !nextDf.hasMeta && fileMinTsMs > 0 && fileMinTsMs <= cutoffTs &&
						(nextDf.modTime.IsZero() || nextDf.modTime.UnixMilli() < cutoffTs-2000) {
						break
					}
				}
			}
		}
	}

	// 严格按时间戳倒序（同毫秒按 Seq 倒序）排列，彻底消除跨重启或多文件段拼接造成的时间倒挂
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].TimestampMs != results[j].TimestampMs {
			return results[i].TimestampMs > results[j].TimestampMs
		}
		return results[i].Seq > results[j].Seq
	})

	hasMore := false
	if len(results) > limit {
		hasMore = true
		results = results[:limit]
	}
	var nextCursor, nextCursorTsMs int64
	if len(results) > 0 {
		last := results[len(results)-1]
		nextCursor = last.Seq
		nextCursorTsMs = last.TimestampMs
	}
	return QueryResult{
		Items:          results,
		HasMore:        hasMore,
		NextCursor:     nextCursor,
		NextCursorTsMs: nextCursorTsMs,
		Scope:          normScope,
	}, nil
}

// nthCutoffTsAndSeq 返回当前结果集若按倒序裁剪前 limit 条时的第 limit 条时间戳与 Seq 门槛。
func nthCutoffTsAndSeq(results []domain.LogRecord, limit int) (int64, int64) {
	if len(results) <= limit {
		return 0, 0
	}
	sort.SliceStable(results, func(i, j int) bool {
		if results[i].TimestampMs != results[j].TimestampMs {
			return results[i].TimestampMs > results[j].TimestampMs
		}
		return results[i].Seq > results[j].Seq
	})
	nth := results[limit-1]
	return nth.TimestampMs, nth.Seq
}

// StreamInitial 为 SSE 连接补发初始记录（支持 Last-Event-ID / after_seq 断点续传，返回正序列表）。
func (m *Manager) StreamInitial(params domain.LogQueryParams, afterSeq int64, initialLimit int) ([]domain.LogRecord, error) {
	if initialLimit <= 0 && afterSeq <= 0 {
		return nil, nil
	}
	if initialLimit <= 0 {
		initialLimit = 200
	}
	params.AfterSeq = afterSeq
	params.Limit = initialLimit
	res, err := m.Query(params)
	if err != nil {
		return nil, err
	}
	// Query 返回倒序，SSE 推流按 seq 正序发出
	items := res.Items
	for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
		items[i], items[j] = items[j], items[i]
	}
	return items, nil
}

// QueryByTraceID 跨全部板块聚合同一 trace_id 的完整链路日志（按 seq 正序返回，供任务树折叠展示）。
// 优先通过内存环形 Trace 索引精准定位命中的板块，避免每次查询全盘解压 13 个板块的历史归档。
func (m *Manager) QueryByTraceID(traceID string, limit int) []domain.LogRecord {
	if strings.TrimSpace(traceID) == "" {
		return nil
	}
	if limit <= 0 || limit > 2000 {
		limit = 500
	}

	seen := make(map[int64]bool)
	memCountByScope := make(map[string]int, 4)
	var matched []domain.LogRecord
	var minMatchedSeq int64

	recordMatch := func(rec domain.LogRecord, fromMem bool) {
		if rec.TraceID != traceID || seen[rec.Seq] {
			return
		}
		seen[rec.Seq] = true
		matched = append(matched, rec)
		if fromMem {
			memCountByScope[rec.Scope]++
		}
		if rec.Seq > 0 && (minMatchedSeq == 0 || rec.Seq < minMatchedSeq) {
			minMatchedSeq = rec.Seq
		}
	}

	m.ringsMu.RLock()
	rings := make([]*scopeRing, 0, len(m.rings))
	for _, r := range m.rings {
		rings = append(rings, r)
	}
	m.ringsMu.RUnlock()

	for _, r := range rings {
		for _, rec := range r.snapshotDesc() {
			recordMatch(rec, true)
		}
	}

	if len(matched) < limit && m.scopesDir != "" {
		scopeCounts, oldestIndexedSeq, evicted := m.traceIdx.lookup(traceID)
		traceBytes := []byte(traceID)
		canRawContains := !strings.ContainsAny(traceID, `\"<>&`)

		scanScopeFiles := func(sc string) {
			files := m.listScopeDiskFilesNewestFirst(sc)
			for _, df := range files {
				if df.kind == logFileArchive {
					recs, _, _, _, _ := m.readArchiveByTrace(df.path, traceID, traceBytes, canRawContains)
					for _, rec := range recs {
						recordMatch(rec, false)
					}
				} else {
					m.testMetrics.diskReadCount.Add(1)
					_ = readJSONLReverse(df.path, reverseChunkSize, func(line []byte) bool {
						if canRawContains && !bytes.Contains(line, traceBytes) {
							return true
						}
						var rec domain.LogRecord
						if err := json.Unmarshal(line, &rec); err == nil {
							recordMatch(rec, false)
						}
						return true
					})
				}
			}
		}

		if len(scopeCounts) > 0 {
			// 仅在必要时刷盘并扫描索引命中的板块
			var needScopes []string
			for sc, expectedCnt := range scopeCounts {
				if m.hadPreExisting || evicted || memCountByScope[sc] < expectedCnt {
					needScopes = append(needScopes, sc)
				}
			}
			if len(needScopes) > 0 {
				sort.Strings(needScopes)
				_ = m.Flush()
				for _, sc := range needScopes {
					scanScopeFiles(sc)
				}
			}

			// 若命中结果完整落于索引覆盖窗口内（非跨启动且非窗口前遗留），绝不回退其余板块
			withinWindow := !m.hadPreExisting && !evicted
			if !withinWindow && oldestIndexedSeq > 0 && minMatchedSeq > oldestIndexedSeq+64 {
				withinWindow = true
			}
			if !withinWindow {
				_ = m.Flush()
				for _, sc := range m.allDiskScopesOrdered() {
					if _, hit := scopeCounts[sc]; hit {
						continue
					}
					scanScopeFiles(sc)
				}
			}
		} else {
			// 索引未命中：仅当存在启动前旧文件或索引发生过环形淘汰时，才按需回退扫盘
			if m.hadPreExisting || evicted {
				_ = m.Flush()
				for _, sc := range m.allDiskScopesOrdered() {
					scanScopeFiles(sc)
				}
			}
		}
	}

	sort.Slice(matched, func(i, j int) bool {
		if matched[i].Seq != matched[j].Seq {
			return matched[i].Seq < matched[j].Seq
		}
		return matched[i].TimestampMs < matched[j].TimestampMs
	})
	if len(matched) > limit {
		matched = matched[:limit]
	}
	return matched
}

func (m *Manager) allDiskScopesOrdered() []string {
	if m.scopesDir == "" {
		return nil
	}
	entries, err := os.ReadDir(m.scopesDir)
	if err != nil {
		return nil
	}
	seen := make(map[string]bool, 16)
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		sc, kind, _, ok := parseScopeFileName(e.Name())
		if !ok || kind == logFileArchiveTmp {
			continue
		}
		if !seen[sc] {
			seen[sc] = true
			out = append(out, sc)
		}
	}
	sort.Strings(out)
	return out
}

// WritePlainTextLog 导出指定板块最近纯文本 .log 视图（兼容旧 /system/logging 与纯文本下载）。
func (m *Manager) WritePlainTextLog(w io.Writer, scope string, limit int) error {
	res, err := m.Query(domain.LogQueryParams{Scope: scope, Limit: limit})
	if err != nil {
		return err
	}
	for i := len(res.Items) - 1; i >= 0; i-- {
		rec := res.Items[i]
		line := formatPlainLogLine(rec)
		if _, err := io.WriteString(w, line+"\n"); err != nil {
			return err
		}
	}
	return nil
}

func formatPlainLogLine(rec domain.LogRecord) string {
	ts := time.UnixMilli(rec.TimestampMs).Local().Format("2006-01-02 15:04:05")
	extra := ""
	if rec.TraceID != "" {
		extra += " trace=" + rec.TraceID
	}
	if rec.SpanMs > 0 {
		extra += " span=" + strconv.FormatInt(rec.SpanMs, 10) + "ms"
	}
	if rec.SuppressedCount > 0 {
		extra += fmt.Sprintf(" (折叠重复 %d 条)", rec.SuppressedCount)
	}
	return fmt.Sprintf("%s | %-5s | %-11s | %s%s", ts, rec.Level, rec.Scope, rec.Message, extra)
}

// ResolveDiagnosticScope 严格校验并解析诊断包导出目标板块；未知/非法 target 返回错误，绝不静默回退全量 ScopeAll。
func (m *Manager) ResolveDiagnosticScope(target string) (string, error) {
	raw := strings.TrimSpace(target)
	low := strings.ToLower(raw)
	isBundleAlias := raw == "" || low == "moviepilot" || low == "all" ||
		low == "diagnostic-bundle" || low == "diagnostic_bundle" || low == "bundle"
	if isBundleAlias {
		return domain.ScopeAll, nil
	}
	if norm, err := NormalizeScope(raw); err == nil {
		return norm, nil
	}
	if m != nil && m.scopesDir != "" && !strings.HasPrefix(low, "plugin:") {
		// 仅当磁盘中确实存在对应插件日志时兼容旧格式 `<plugin_id>`
		if norm2, err2 := NormalizeScope("plugin:" + raw); err2 == nil {
			if len(m.listScopeFilesNewestFirst(norm2)) > 0 {
				return norm2, nil
			}
		}
	}
	return "", fmt.Errorf("未知日志板块: %q", target)
}

// WriteDiagnosticZip 将目标板块（或全量诊断包 diagnostic-bundle）的活跃 JSONL、已归档 .zst（解压后）、
// 板块健康摘要与纯文本 .log 打包为标准 .zip 诊断包。
func (m *Manager) WriteDiagnosticZip(w io.Writer, target string) error {
	if m.scopesDir != "" {
		_ = m.Flush()
	}

	raw := strings.TrimSpace(target)
	scope, err := m.ResolveDiagnosticScope(raw)
	if err != nil {
		return err
	}

	zw := zip.NewWriter(w)
	defer zw.Close()

	// 1. 写入脱敏人类可读纯文本 .log
	txtLimit := 2000
	if scope == domain.ScopeAll {
		txtLimit = 5000
	}
	txtEntry, err := zw.Create(safeScopeFileStem(scope) + ".log")
	if err != nil {
		return err
	}
	if err := m.WritePlainTextLog(txtEntry, scope, txtLimit); err != nil {
		return err
	}

	// 2. 写入脱敏诊断摘要 diagnostic_summary.json（各板块活跃状态、磁盘占用与配额）
	totalSize, quotaMB, perScope := m.DiskUsage()
	summaryPayload := map[string]any{
		"generated_at":   time.Now().Format(time.RFC3339),
		"target":         raw,
		"resolved_scope": scope,
		"total_bytes":    totalSize,
		"quota_mb":       quotaMB,
		"per_scope_size": perScope,
		"scopes":         m.ScopesStatus(),
	}
	if sumBytes, merr := json.MarshalIndent(summaryPayload, "", "  "); merr == nil {
		if sumEntry, cerr := zw.Create("diagnostic_summary.json"); cerr == nil {
			_, _ = sumEntry.Write(sumBytes)
		}
	}

	// 3. 写入磁盘活跃 .jsonl 与已归档 .jsonl.zst（自动解压为 .jsonl 便于排障直接打开）
	if m.scopesDir != "" {
		const maxBytesPerEntry = 4 * 1024 * 1024
		var files []string
		if scope == domain.ScopeAll {
			files = m.listAllDiagnosticFilesNewestFirst()
		} else {
			files = m.listScopeFilesNewestFirst(scope)
		}
		written := make(map[string]bool)
		for _, fp := range files {
			base := filepath.Base(fp)
			if strings.HasSuffix(base, ".zst") {
				entryName := strings.TrimSuffix(base, ".zst")
				if written[entryName] {
					continue
				}
				written[entryName] = true
				ze, err := zw.Create(entryName)
				if err != nil {
					return err
				}
				f, err := os.Open(fp)
				if err != nil {
					continue
				}
				dec := acquireZstdDecoder(f)
				if dec != nil {
					if cerr := copyStreamAlignedJSONL(ze, dec, maxBytesPerEntry); cerr != nil {
						releaseZstdDecoder(dec)
						_ = f.Close()
						return cerr
					}
					releaseZstdDecoder(dec)
				}
				_ = f.Close()
			} else {
				entryName := base
				if strings.HasSuffix(base, rotatingFileSuffix) {
					entryName = strings.TrimSuffix(base, rotatingFileSuffix) + ".jsonl"
				}
				if written[entryName] {
					continue
				}
				written[entryName] = true
				ze, err := zw.Create(entryName)
				if err != nil {
					return err
				}
				f, err := os.Open(fp)
				if err == nil {
					cerr := copyFileTailAlignedJSONL(ze, f, maxBytesPerEntry)
					_ = f.Close()
					if cerr != nil {
						return cerr
					}
				}
			}
		}
	}
	return nil
}

// copyFileTailAlignedJSONL 从文件尾部按严格换行边界复制最多 maxBytes 字节完整 JSONL 行，
// 避免在行中截断导致导出的首行或尾行出现损坏 JSON。
func copyFileTailAlignedJSONL(dst io.Writer, f *os.File, maxBytes int64) error {
	st, err := f.Stat()
	if err != nil {
		return nil
	}
	size := st.Size()
	if size <= 0 {
		return nil
	}
	if size <= maxBytes {
		return copyStreamAlignedJSONL(dst, f, maxBytes)
	}

	// 多回退 1 字节探测截断点前一个字符是否为 '\n'，避免恰好对齐行首时误丢第一行
	start := size - maxBytes
	probeStart := start - 1
	if _, err := f.Seek(probeStart, io.SeekStart); err != nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil || len(raw) <= 1 {
		return nil
	}
	var payload []byte
	if raw[0] == '\n' {
		payload = raw[1:]
	} else {
		payload = raw[1:]
		firstNL := bytes.IndexByte(payload, '\n')
		if firstNL < 0 {
			// 整个 4MiB 窗口内不存在换行符（单行超大），绝不输出残缺半行
			return nil
		}
		payload = payload[firstNL+1:]
	}

	// 确保末尾不残留未闭合半行
	lastNL := bytes.LastIndexByte(payload, '\n')
	if lastNL >= 0 {
		tail := bytes.TrimSpace(payload[lastNL+1:])
		if len(tail) > 0 && json.Valid(tail) {
			if _, err := dst.Write(payload[:lastNL+1]); err != nil {
				return err
			}
			if _, err := dst.Write(tail); err != nil {
				return err
			}
			_, err := dst.Write([]byte{'\n'})
			return err
		}
		payload = payload[:lastNL+1]
	} else {
		trimmed := bytes.TrimSpace(payload)
		if len(trimmed) == 0 || !json.Valid(trimmed) {
			return nil
		}
		if _, err := dst.Write(trimmed); err != nil {
			return err
		}
		_, err := dst.Write([]byte{'\n'})
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	_, err = dst.Write(payload)
	return err
}

// copyStreamAlignedJSONL 按完整行边界从流式 JSONL（如解压后的 .zst）复制最多 maxBytes 字节，保证每行皆为合法完整 JSONL。
func copyStreamAlignedJSONL(dst io.Writer, r io.Reader, maxBytes int64) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var written int64
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			hasNL := line[len(line)-1] == '\n'
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				if !hasNL && !json.Valid(trimmed) {
					// 丢弃文件尾未落盘完整的残缺 JSON 行
					if err != nil {
						break
					}
					continue
				}
				need := int64(len(trimmed) + 1)
				if written+need > maxBytes {
					break
				}
				if _, werr := dst.Write(trimmed); werr != nil {
					return werr
				}
				if _, werr := dst.Write([]byte{'\n'}); werr != nil {
					return werr
				}
				written += need
			}
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			return nil
		}
	}
	return nil
}

func (m *Manager) listAllDiagnosticFilesNewestFirst() []string {
	if m.scopesDir == "" {
		return nil
	}
	entries, err := os.ReadDir(m.scopesDir)
	if err != nil {
		return nil
	}
	type fileMeta struct {
		path     string
		modTime  time.Time
		orderKey string
		active   bool
	}
	var actives []fileMeta
	var archives []fileMeta
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		_, kind, orderKey, ok := parseScopeFileName(name)
		if !ok || kind == logFileArchiveTmp {
			continue
		}
		info, _ := e.Info()
		var mt time.Time
		if info != nil {
			mt = info.ModTime()
		}
		if kind == logFileActive {
			actives = append(actives, fileMeta{path: filepath.Join(m.scopesDir, name), modTime: mt, active: true})
		} else {
			archives = append(archives, fileMeta{path: filepath.Join(m.scopesDir, name), modTime: mt, orderKey: orderKey})
		}
	}
	sort.Slice(actives, func(i, j int) bool { return actives[i].modTime.After(actives[j].modTime) })
	sort.Slice(archives, func(i, j int) bool {
		if !archives[i].modTime.Equal(archives[j].modTime) {
			return archives[i].modTime.After(archives[j].modTime)
		}
		if archives[i].orderKey != archives[j].orderKey {
			return archives[i].orderKey > archives[j].orderKey
		}
		return archives[i].path > archives[j].path
	})
	// 活跃板块全部打包 + 最多附带最近 8 份归档，保证诊断包全面且体积可控
	if len(archives) > 8 {
		archives = archives[:8]
	}
	out := make([]string, 0, len(actives)+len(archives))
	for _, item := range actives {
		out = append(out, item.path)
	}
	for _, item := range archives {
		out = append(out, item.path)
	}
	return out
}

func (m *Manager) listScopeFilesNewestFirst(scope string) []string {
	list := m.listScopeDiskFilesNewestFirst(scope)
	out := make([]string, len(list))
	for i, item := range list {
		out[i] = item.path
	}
	return out
}

func (m *Manager) listScopeDiskFilesNewestFirst(scope string) []scopeDiskFile {
	if m.scopesDir == "" {
		return nil
	}
	entries, err := os.ReadDir(m.scopesDir)
	if err != nil {
		return nil
	}

	m.diskMu.RLock()
	metaSnap := make(map[string]archiveFileMeta, len(m.archives))
	for p, meta := range m.archives {
		if meta.scope == scope {
			metaSnap[p] = *meta
		}
	}
	m.diskMu.RUnlock()

	var list []scopeDiskFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		fileScope, kind, orderKey, ok := parseScopeFileName(name)
		if !ok || kind == logFileArchiveTmp || fileScope != scope {
			continue
		}
		fp := filepath.Join(m.scopesDir, name)
		info, _ := e.Info()
		var mt time.Time
		if info != nil {
			mt = info.ModTime()
		}
		df := scopeDiskFile{
			path:     fp,
			kind:     kind,
			orderKey: orderKey,
			modTime:  mt,
		}
		if meta, exists := metaSnap[fp]; exists && meta.hasMeta {
			df.minSeq = meta.minSeq
			df.maxSeq = meta.maxSeq
			df.minTsMs = meta.minTsMs
			df.maxTsMs = meta.maxTsMs
			df.hasMeta = true
		}
		list = append(list, df)
	}

	sort.Slice(list, func(i, j int) bool {
		// 1. 活跃 .jsonl 永远排最前
		if (list[i].kind == logFileActive) != (list[j].kind == logFileActive) {
			return list[i].kind == logFileActive
		}
		// 2. 正在后台压缩的 .rotating.jsonl 排在 .zst 之前
		if (list[i].kind == logFileRotating) != (list[j].kind == logFileRotating) {
			return list[i].kind == logFileRotating
		}
		// 3. 若双方均有精确 maxTsMs/maxSeq，优先按 maxTsMs 降序（同毫秒按 maxSeq 降序），对齐时间倒序早停语义
		if list[i].hasMeta && list[j].hasMeta {
			if list[i].maxTsMs != list[j].maxTsMs {
				return list[i].maxTsMs > list[j].maxTsMs
			}
			if list[i].maxSeq != list[j].maxSeq {
				return list[i].maxSeq > list[j].maxSeq
			}
		}
		// 4. 若有确定性时间戳_序号排序键，按 orderKey 降序
		if list[i].orderKey != "" && list[j].orderKey != "" && list[i].orderKey != list[j].orderKey {
			return list[i].orderKey > list[j].orderKey
		}
		// 5. 兜底按修改时间降序
		if !list[i].modTime.Equal(list[j].modTime) {
			return list[i].modTime.After(list[j].modTime)
		}
		return list[i].path > list[j].path
	})
	return list
}

func (m *Manager) updateArchiveMeta(path string, minSeq, maxSeq, minTsMs, maxTsMs int64) {
	if minSeq <= 0 && maxSeq <= 0 {
		return
	}
	m.diskMu.Lock()
	if meta, ok := m.archives[path]; ok {
		meta.minSeq = minSeq
		meta.maxSeq = maxSeq
		meta.minTsMs = minTsMs
		meta.maxTsMs = maxTsMs
		meta.hasMeta = true
	}
	m.diskMu.Unlock()
}

// ==================== 逆向分块尾读与流式过滤解码 ====================

// readJSONLReverse 按 chunkSize 分块从未压缩 JSONL 文件末尾逆向逐行扫描（跳过空白行）。
// 当回调 fn 返回 false 时立即中止读取并返回 nil，从而避免把整个大文件读入内存。
func readJSONLReverse(path string, chunkSize int64, fn func(line []byte) bool) error {
	if chunkSize <= 0 {
		chunkSize = reverseChunkSize
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return err
	}
	offset := st.Size()
	if offset <= 0 {
		return nil
	}

	const maxLineBytes = 8 * 1024 * 1024
	buf := make([]byte, chunkSize)
	var carry []byte

	for offset > 0 {
		start := offset - chunkSize
		if start < 0 {
			start = 0
		}
		n := int(offset - start)
		readSlice := buf[:n]
		if _, err := io.ReadFull(io.NewSectionReader(f, start, int64(n)), readSlice); err != nil {
			return err
		}

		lastNL := bytes.LastIndexByte(readSlice, '\n')
		if lastNL < 0 {
			// 本块无换行符（单行跨多块）：整块并入 carry 继续往前读
			if len(readSlice)+len(carry) > maxLineBytes {
				carry = nil
			} else {
				nextCarry := make([]byte, len(readSlice)+len(carry))
				copy(nextCarry, readSlice)
				copy(nextCarry[len(readSlice):], carry)
				carry = nextCarry
			}
			offset = start
			if offset == 0 && len(carry) > 0 {
				trimmed := bytes.TrimSpace(carry)
				if len(trimmed) > 0 && !fn(trimmed) {
					return nil
				}
			}
			continue
		}

		// 1. 拼接处理最靠文件尾的一行：readSlice[lastNL+1:] + carry
		tailPart := readSlice[lastNL+1:]
		if len(carry) > 0 {
			combined := make([]byte, len(tailPart)+len(carry))
			copy(combined, tailPart)
			copy(combined[len(tailPart):], carry)
			carry = nil
			trimmed := bytes.TrimSpace(combined)
			if len(trimmed) > 0 && !fn(trimmed) {
				return nil
			}
		} else if len(tailPart) > 0 {
			trimmed := bytes.TrimSpace(tailPart)
			if len(trimmed) > 0 && !fn(trimmed) {
				return nil
			}
		}

		// 2. 零拷贝逆向切分本块内的完整行
		pos := lastNL
		for pos > 0 {
			prevNL := bytes.LastIndexByte(readSlice[:pos], '\n')
			var line []byte
			if prevNL >= 0 {
				line = readSlice[prevNL+1 : pos]
				trimmed := bytes.TrimSpace(line)
				if len(trimmed) > 0 && !fn(trimmed) {
					return nil
				}
				pos = prevNL
			} else {
				break
			}
		}

		// 3. 处理本块起始截断片段 readSlice[:pos]
		headPart := readSlice[:pos]
		if start == 0 {
			trimmed := bytes.TrimSpace(headPart)
			if len(trimmed) > 0 && !fn(trimmed) {
				return nil
			}
		} else if len(headPart) > 0 {
			carry = make([]byte, len(headPart))
			copy(carry, headPart)
		}

		offset = start
	}
	return nil
}

// seedSeqFromFileTail 仅从文件末尾分块逆向扫描最大 Seq（若最后一块为空白或损坏行自动前移回退）。
func seedSeqFromFileTail(path string, chunkSize int64) int64 {
	var maxSeq int64
	var validSeen int
	_ = readJSONLReverse(path, chunkSize, func(line []byte) bool {
		if seq, _, ok := extractRecordSeqAndTs(line); ok && seq > 0 {
			if seq > maxSeq {
				maxSeq = seq
			}
			validSeen++
			return validSeen < 32
		}
		var rec domain.LogRecord
		if err := json.Unmarshal(line, &rec); err == nil && rec.Seq > 0 {
			if rec.Seq > maxSeq {
				maxSeq = rec.Seq
			}
			validSeen++
			return validSeen < 32
		}
		return true
	})
	return maxSeq
}

func (m *Manager) readPlainFileReverseFiltered(
	path string,
	params domain.LogQueryParams,
	beforeTsMs, beforeSeq int64,
	limit int,
	seenKey map[recDedupKey]bool,
	results *[]domain.LogRecord,
	tryAdd func(domain.LogRecord),
) (fileMinSeq, fileMaxSeq, fileMinTsMs int64, leAfterSeqCount int, stoppedEarly bool) {
	m.testMetrics.diskReadCount.Add(1)

	traceBytes := []byte(params.TraceID)
	canTracePrecheck := params.TraceID != "" && !strings.ContainsAny(params.TraceID, `\"<>&`)
	extraAfterFull := 0
	var cutoffTs int64

	_ = readJSONLReverse(path, reverseChunkSize, func(line []byte) bool {
		seq, tsMs, fastOK := extractRecordSeqAndTs(line)
		if fastOK {
			if fileMinSeq == 0 || seq < fileMinSeq {
				fileMinSeq = seq
			}
			if seq > fileMaxSeq {
				fileMaxSeq = seq
			}
			if fileMinTsMs == 0 || tsMs < fileMinTsMs {
				fileMinTsMs = tsMs
			}
			if params.AfterSeq > 0 && seq <= params.AfterSeq {
				leAfterSeqCount++
				if leAfterSeqCount >= 8 {
					stoppedEarly = true
					return false
				}
				return true
			}
			if !beforeCursorMatches(tsMs, seq, beforeTsMs, beforeSeq) {
				return true
			}
		}
		if canTracePrecheck && !bytes.Contains(line, traceBytes) {
			return true
		}

		var rec domain.LogRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			return true
		}
		if !fastOK {
			if fileMinSeq == 0 || rec.Seq < fileMinSeq {
				fileMinSeq = rec.Seq
			}
			if rec.Seq > fileMaxSeq {
				fileMaxSeq = rec.Seq
			}
			if fileMinTsMs == 0 || rec.TimestampMs < fileMinTsMs {
				fileMinTsMs = rec.TimestampMs
			}
			if params.AfterSeq > 0 && rec.Seq <= params.AfterSeq {
				leAfterSeqCount++
			}
		}

		if params.AfterSeq > 0 && rec.Seq > 0 && rec.Seq <= params.AfterSeq && leAfterSeqCount >= 8 {
			stoppedEarly = true
			return false
		}

		dk := recDedupKey{tsMs: rec.TimestampMs, seq: rec.Seq}
		if !seenKey[dk] {
			tryAdd(rec)
		}

		if len(*results) > limit {
			if cutoffTs == 0 {
				cutoffTs, _ = nthCutoffTsAndSeq(*results, limit)
			}
			extraAfterFull++
			if extraAfterFull >= 32 && rec.TimestampMs < cutoffTs-2000 {
				stoppedEarly = true
				return false
			}
		}
		return true
	})

	return fileMinSeq, fileMaxSeq, fileMinTsMs, leAfterSeqCount, stoppedEarly
}

// recordMinHeap 用于流式正序读取 .zst 时以 O(N log K) 固定内存选出最新的 K 条匹配记录。
type recordMinHeap []domain.LogRecord

func (h recordMinHeap) Len() int { return len(h) }
func (h recordMinHeap) Less(i, j int) bool {
	if h[i].TimestampMs != h[j].TimestampMs {
		return h[i].TimestampMs < h[j].TimestampMs
	}
	return h[i].Seq < h[j].Seq
}
func (h recordMinHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *recordMinHeap) Push(x any)   { *h = append(*h, x.(domain.LogRecord)) }
func (h *recordMinHeap) Pop() any     { old := *h; n := len(old); x := old[n-1]; *h = old[:n-1]; return x }

func acquireZstdDecoder(r io.Reader) *zstd.Decoder {
	if v := zstdDecoderPool.Get(); v != nil {
		dec := v.(*zstd.Decoder)
		if err := dec.Reset(r); err == nil {
			return dec
		}
	}
	dec, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1))
	if err != nil {
		return nil
	}
	return dec
}

func releaseZstdDecoder(dec *zstd.Decoder) {
	if dec == nil {
		return
	}
	_ = dec.Reset(nil)
	zstdDecoderPool.Put(dec)
}

func (m *Manager) scanArchiveLines(
	path string,
	canTracePrecheck bool,
	traceBytes []byte,
	preFilter func(seq, tsMs int64, fastOK bool) bool,
	fn func(rec domain.LogRecord),
) (minSeq, maxSeq, minTsMs, maxTsMs int64) {
	m.testMetrics.zstDecodeCount.Add(1)
	m.testMetrics.diskReadCount.Add(1)

	f, err := os.Open(path)
	if err != nil {
		return 0, 0, 0, 0
	}
	defer f.Close()

	dec := acquireZstdDecoder(f)
	if dec == nil {
		return 0, 0, 0, 0
	}
	defer releaseZstdDecoder(dec)

	scanner := bufio.NewScanner(dec)
	scanner.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		seq, tsMs, fastOK := extractRecordSeqAndTs(line)
		if fastOK {
			if minSeq == 0 || seq < minSeq {
				minSeq = seq
			}
			if seq > maxSeq {
				maxSeq = seq
			}
			if minTsMs == 0 || tsMs < minTsMs {
				minTsMs = tsMs
			}
			if tsMs > maxTsMs {
				maxTsMs = tsMs
			}
			if preFilter != nil && !preFilter(seq, tsMs, true) {
				continue
			}
		}
		if canTracePrecheck && !bytes.Contains(line, traceBytes) {
			continue
		}
		var rec domain.LogRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			continue
		}
		if !fastOK {
			if minSeq == 0 || rec.Seq < minSeq {
				minSeq = rec.Seq
			}
			if rec.Seq > maxSeq {
				maxSeq = rec.Seq
			}
			if minTsMs == 0 || rec.TimestampMs < minTsMs {
				minTsMs = rec.TimestampMs
			}
			if rec.TimestampMs > maxTsMs {
				maxTsMs = rec.TimestampMs
			}
			if preFilter != nil && !preFilter(rec.Seq, rec.TimestampMs, false) {
				continue
			}
		}
		fn(rec)
	}
	m.updateArchiveMeta(path, minSeq, maxSeq, minTsMs, maxTsMs)
	return minSeq, maxSeq, minTsMs, maxTsMs
}

func (m *Manager) readArchiveFilteredDesc(
	path string,
	params domain.LogQueryParams,
	beforeTsMs, beforeSeq int64,
	needCount int,
	seenKey map[recDedupKey]bool,
) (recs []domain.LogRecord, minSeq, maxSeq, minTsMs, maxTsMs int64, leAfterSeqCount int) {
	keepCap := needCount + 32
	if keepCap < 64 {
		keepCap = 64
	}
	h := make(recordMinHeap, 0, keepCap)

	traceBytes := []byte(params.TraceID)
	canTracePrecheck := params.TraceID != "" && !strings.ContainsAny(params.TraceID, `\"<>&`)

	minSeq, maxSeq, minTsMs, maxTsMs = m.scanArchiveLines(
		path,
		canTracePrecheck,
		traceBytes,
		func(seq, tsMs int64, _ bool) bool {
			if params.AfterSeq > 0 && seq <= params.AfterSeq {
				leAfterSeqCount++
				return false
			}
			if !beforeCursorMatches(tsMs, seq, beforeTsMs, beforeSeq) {
				return false
			}
			return true
		},
		func(rec domain.LogRecord) {
			if seenKey[recDedupKey{tsMs: rec.TimestampMs, seq: rec.Seq}] {
				return
			}
			if !MatchRecord(rec, params) {
				return
			}
			if len(h) < keepCap {
				heap.Push(&h, rec)
			} else if h[0].TimestampMs < rec.TimestampMs || (h[0].TimestampMs == rec.TimestampMs && h[0].Seq < rec.Seq) {
				h[0] = rec
				heap.Fix(&h, 0)
			}
		},
	)

	out := make([]domain.LogRecord, len(h))
	for i := len(out) - 1; i >= 0; i-- {
		out[i] = heap.Pop(&h).(domain.LogRecord)
	}
	return out, minSeq, maxSeq, minTsMs, maxTsMs, leAfterSeqCount
}

func (m *Manager) readArchiveByTrace(path, traceID string, traceBytes []byte, canRawContains bool) (recs []domain.LogRecord, minSeq, maxSeq, minTsMs, maxTsMs int64) {
	minSeq, maxSeq, minTsMs, maxTsMs = m.scanArchiveLines(path, canRawContains, traceBytes, nil, func(rec domain.LogRecord) {
		if rec.TraceID == traceID {
			recs = append(recs, rec)
		}
	})
	return recs, minSeq, maxSeq, minTsMs, maxTsMs
}

// extractRecordSeqAndTs 零分配提取 JSONL 行头部顶层 "seq" 与 "ts_ms" 整型字段，异常格式返回 false 交由 json.Unmarshal 兜底。
func extractRecordSeqAndTs(line []byte) (seq int64, tsMs int64, ok bool) {
	// 限定在头部 160 字节内搜索顶层字段，避免误匹配 msg 正文文本
	head := line
	if len(head) > 160 {
		head = head[:160]
	}
	seq, hasSeq := extractJSONIntField(head, `"seq"`)
	tsMs, hasTs := extractJSONIntField(head, `"ts_ms"`)
	return seq, tsMs, hasSeq && hasTs
}

func extractJSONIntField(buf []byte, quotedKey string) (int64, bool) {
	idx := bytes.Index(buf, []byte(quotedKey))
	if idx < 0 {
		return 0, false
	}
	// 确认字段前面是 '{' 或 ','（排除普通字符串嵌套）
	if idx > 0 {
		j := idx - 1
		for j >= 0 && (buf[j] == ' ' || buf[j] == '\t') {
			j--
		}
		if j < 0 || (buf[j] != '{' && buf[j] != ',') {
			return 0, false
		}
	}
	p := idx + len(quotedKey)
	for p < len(buf) && (buf[p] == ' ' || buf[p] == '\t') {
		p++
	}
	if p >= len(buf) || buf[p] != ':' {
		return 0, false
	}
	p++
	for p < len(buf) && (buf[p] == ' ' || buf[p] == '\t') {
		p++
	}
	if p >= len(buf) {
		return 0, false
	}
	start := p
	if buf[p] == '-' {
		p++
	}
	if p >= len(buf) || buf[p] < '0' || buf[p] > '9' {
		return 0, false
	}
	for p < len(buf) && buf[p] >= '0' && buf[p] <= '9' {
		p++
	}
	// 确认数字后面是合法 JSON 分隔符
	if p < len(buf) && buf[p] != ',' && buf[p] != '}' && buf[p] != ' ' && buf[p] != '\t' {
		return 0, false
	}
	val, err := strconv.ParseInt(string(buf[start:p]), 10, 64)
	if err != nil {
		return 0, false
	}
	return val, true
}
