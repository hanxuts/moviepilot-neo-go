package db

import (
	"context"
	"encoding/json"
	"path"
	"strconv"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TransferHistoryStrmKey 封装一条整理历史记录用于与 strm_record 做路径/文件一致性校验的定位字段。
// 设计目标：即使历史库存在 ID 复用导致的陈旧 strm_record.transfer_id 脏关联，也能在读侧精准识别并拒绝无关作品，同时保障正常记录零误杀。
type TransferHistoryStrmKey struct {
	ID           int64
	Status       bool
	Dest         string
	DestStorage  string
	DestFileItem any // 支持 map[string]any、JSON string 或 nil
	Src          string
}

// MatchTransferHistoryStrm 判断指定 strm_record 是否与整理历史记录一致（非串号脏关联）。
func MatchTransferHistoryStrm(key TransferHistoryStrmKey, rec *domain.StrmRecord) bool {
	return ScoreTransferHistoryStrmMatch(key, rec) > 0
}

// PickBestTransferHistoryStrm 从同 transfer_id 的全部候选中择优挑出唯一一条路径/文件一致的 strm_record；
// 若全部候选均为无关作品的陈旧串号脏记录则返回 nil。
func PickBestTransferHistoryStrm(key TransferHistoryStrmKey, candidates []*domain.StrmRecord) *domain.StrmRecord {
	var best *domain.StrmRecord
	bestScore := 0
	for _, cand := range candidates {
		score := ScoreTransferHistoryStrmMatch(key, cand)
		if score <= 0 {
			continue
		}
		if best == nil ||
			score > bestScore ||
			(score == bestScore && cand.CloudUploaded && !best.CloudUploaded) ||
			(score == bestScore && cand.CloudUploaded == best.CloudUploaded && cand.ID > best.ID) {
			best = cand
			bestScore = score
		}
	}
	return best
}

// ScoreTransferHistoryStrmMatch 计算整理历史与候选 strm_record 的一致性分值（>0 表示合法匹配，0 表示判定为串号脏关联并忽略）。
func ScoreTransferHistoryStrmMatch(key TransferHistoryStrmKey, rec *domain.StrmRecord) int {
	if rec == nil {
		return 0
	}

	destPath := strings.TrimSpace(key.Dest)
	destItemPath, destFileID := extractPathAndFileIDFromFileItem(key.DestFileItem)
	if destPath == "" {
		destPath = destItemPath
	}

	// 失败且无目标落盘信息的记录绝不挂接任何 strm_record，防止失败记录撞上旧 ID 显示别的剧 STRM。
	if !key.Status && destPath == "" && destFileID == "" {
		return 0
	}
	if destPath == "" && destFileID == "" {
		return 0
	}

	// 跨云域冲突护栏：当整理历史明确指向某云盘（u115/u139）且 strm_record 明确属于另一云盘时直接拒绝；
	// 注意 local 或空存储不做跨云拦截，以兼容 Muvyo 迁移/本地路径挂载关联云端 STRM 的存量合法记录。
	histStor := normalizeTransferStorageSlug(key.DestStorage)
	strmStor := normalizeTransferStorageSlug(rec.StorageSlug)
	if isCloudTransferStorageSlug(histStor) && isCloudTransferStorageSlug(strmStor) && histStor != strmStor {
		return 0
	}

	score := 0

	// 1. 强信号：远端云文件 ID 精确一致
	if destFileID != "" {
		recFID := strings.TrimSpace(rec.RemoteFileID)
		if recFID != "" && recFID == destFileID {
			score = 100
		}
	}

	// 2. 强信号：规范化完整路径精确相等（涵盖所有正常云盘整理与本地同路径记录）
	normDest := normalizeTransferMatchPath(destPath)
	normCloud := normalizeTransferMatchPath(rec.CloudPath)
	normStrm := normalizeTransferMatchPath(rec.StrmPath)
	if normDest != "" {
		if (normCloud != "" && normDest == normCloud) || (normStrm != "" && normDest == normStrm) {
			if score >= 100 {
				return score + 10
			}
			return 90
		}
	}
	if score >= 100 {
		return score
	}
	if normDest == "" {
		return 0
	}

	destSegs := splitNormalizedPathSegments(normDest)
	if len(destSegs) == 0 {
		return 0
	}

	// 3. 相对路径精确后缀匹配（兼容不同挂载前缀：如 /media/link/<rel> 与 cloud_path /115/<rel>、media_rel_path <rel>）
	if relSegs := splitNormalizedPathSegments(normalizeTransferMatchPath(rec.MediaRelPath)); len(relSegs) >= 2 && hasExactPathSegmentSuffix(destSegs, relSegs) {
		return 85
	}
	if cloudSegs := splitNormalizedPathSegments(normCloud); len(cloudSegs) > 0 && shareSafeMediaPathSuffix(destSegs, cloudSegs) {
		return 80
	}

	// 4. 去除扩展名后的媒体路径与 .strm 路径安全后缀匹配
	if normStrm != "" {
		destStemSegs := stripLastSegmentExt(destSegs, false)
		strmStemSegs := stripLastSegmentExt(splitNormalizedPathSegments(normStrm), true)
		if len(destStemSegs) > 0 && len(strmStemSegs) > 0 && shareSafeMediaPathSuffix(destStemSegs, strmStemSegs) {
			return 75
		}
	}

	return 0
}

// BatchFindMatchedStrmByTransferHistory 按 transfer_id 批量查询 strm_record 并逐条做路径/文件一致性校验，
// 保证每条 transferhistory 最多返回 1 条合法 strm_record，彻底消除 1:N 重复行与陈旧串号脏关联。
func (d *DB) BatchFindMatchedStrmByTransferHistory(ctx context.Context, keys []TransferHistoryStrmKey) (map[int64]*domain.StrmRecord, error) {
	result := make(map[int64]*domain.StrmRecord)
	if d == nil || len(keys) == 0 {
		return result, nil
	}

	seen := make(map[int64]struct{}, len(keys))
	ids := make([]int64, 0, len(keys))
	for _, k := range keys {
		if k.ID <= 0 {
			continue
		}
		if _, ok := seen[k.ID]; ok {
			continue
		}
		seen[k.ID] = struct{}{}
		ids = append(ids, k.ID)
	}
	if len(ids) == 0 {
		return result, nil
	}

	candidatesByTID := make(map[int64][]*domain.StrmRecord, len(ids))
	const chunkSize = 500
	for start := 0; start < len(ids); start += chunkSize {
		end := start + chunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, id := range chunk {
			placeholders[i] = "?"
			args[i] = id
		}
		q := `SELECT ` + strmRecordCols + ` FROM strm_record WHERE transfer_id IN (` + strings.Join(placeholders, ",") + `) ORDER BY id DESC`
		rows, err := d.Query(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			rec, serr := scanStrmRecord(rows)
			if serr != nil {
				_ = rows.Close()
				return nil, serr
			}
			if rec != nil && rec.TransferID != nil && *rec.TransferID > 0 {
				tid := *rec.TransferID
				candidatesByTID[tid] = append(candidatesByTID[tid], rec)
			}
		}
		rowsErr := rows.Err()
		_ = rows.Close()
		if rowsErr != nil {
			return nil, rowsErr
		}
	}

	for _, k := range keys {
		if k.ID <= 0 {
			continue
		}
		if cands := candidatesByTID[k.ID]; len(cands) > 0 {
			if best := PickBestTransferHistoryStrm(k, cands); best != nil {
				result[k.ID] = best
			}
		}
	}
	return result, nil
}

// GetMatchedStrmForTransferHistory 按单条整理历史记录查询并校验唯一的匹配 strm_record。
func (d *DB) GetMatchedStrmForTransferHistory(ctx context.Context, key TransferHistoryStrmKey) (*domain.StrmRecord, error) {
	if d == nil || key.ID <= 0 {
		return nil, nil
	}
	matched, err := d.BatchFindMatchedStrmByTransferHistory(ctx, []TransferHistoryStrmKey{key})
	if err != nil {
		return nil, err
	}
	return matched[key.ID], nil
}

func normalizeTransferStorageSlug(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "local":
		return s
	case "115", "u115":
		return "u115"
	case "139", "u139", "139yun", "cloud139", "mobile139":
		return "u139"
	default:
		return s
	}
}

func isCloudTransferStorageSlug(slug string) bool {
	return slug == "u115" || slug == "u139"
}

func normalizeTransferMatchPath(raw string) string {
	s := strings.TrimSpace(strings.ReplaceAll(raw, "\\", "/"))
	if s == "" {
		return ""
	}
	for strings.Contains(s, "//") {
		s = strings.ReplaceAll(s, "//", "/")
	}
	if len(s) > 1 {
		s = strings.TrimRight(s, "/")
	}
	return strings.ToLower(s)
}

func splitNormalizedPathSegments(norm string) []string {
	if norm == "" {
		return nil
	}
	rawParts := strings.Split(norm, "/")
	segs := make([]string, 0, len(rawParts))
	for _, p := range rawParts {
		p = strings.TrimSpace(p)
		if p == "" || p == "." {
			continue
		}
		segs = append(segs, p)
	}
	return segs
}

func hasExactPathSegmentSuffix(full, suffix []string) bool {
	if len(suffix) == 0 || len(full) < len(suffix) {
		return false
	}
	offset := len(full) - len(suffix)
	for i := range suffix {
		if full[offset+i] != suffix[i] {
			return false
		}
	}
	return true
}

func stripLastSegmentExt(segs []string, onlyStrm bool) []string {
	if len(segs) == 0 {
		return nil
	}
	out := make([]string, len(segs))
	copy(out, segs)
	last := out[len(out)-1]
	ext := path.Ext(last)
	if ext != "" && (!onlyStrm || ext == ".strm") {
		stem := strings.TrimSuffix(last, ext)
		if stem != "" {
			out[len(out)-1] = stem
		}
	}
	return out
}

// isGenericMediaParentDir 判断倒数第二级目录名是否属于通用容器目录（如 Season 01 / BDMV / Movies），
// 命中时要求向上再校验一级作品目录，避免不同剧集的 Season 01/01.mkv 发生误匹配。
func isGenericMediaParentDir(seg string) bool {
	s := strings.ToLower(strings.TrimSpace(seg))
	if s == "" {
		return true
	}
	switch s {
	case "specials", "season", "bdmv", "stream", "movies", "movie", "tv", "anime", "series", "video", "电影", "电视剧", "动漫", "动画", "番剧", "剧集":
		return true
	}
	if strings.HasPrefix(s, "season ") || strings.HasPrefix(s, "season_") || strings.HasPrefix(s, "season-") || strings.HasPrefix(s, "第") {
		return true
	}
	if len(s) >= 2 && s[0] == 's' {
		allDigit := true
		for i := 1; i < len(s); i++ {
			if s[i] < '0' || s[i] > '9' {
				allDigit = false
				break
			}
		}
		if allDigit {
			return true
		}
	}
	return false
}

func shareSafeMediaPathSuffix(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if a[len(a)-1] != b[len(b)-1] {
		return false
	}
	minLen := len(a)
	if len(b) < minLen {
		minLen = len(b)
	}
	if minLen == 1 {
		return true
	}
	need := 2
	if minLen >= 3 && isGenericMediaParentDir(a[len(a)-2]) {
		need = 3
	}
	for i := 1; i <= need; i++ {
		if a[len(a)-i] != b[len(b)-i] {
			return false
		}
	}
	return true
}

func extractPathAndFileIDFromFileItem(v any) (string, string) {
	if v == nil {
		return "", ""
	}
	var m map[string]any
	switch x := v.(type) {
	case map[string]any:
		m = x
	case string:
		trimmed := strings.TrimSpace(x)
		if trimmed == "" {
			return "", ""
		}
		_ = json.Unmarshal([]byte(trimmed), &m)
	case []byte:
		trimmed := strings.TrimSpace(string(x))
		if trimmed == "" {
			return "", ""
		}
		_ = json.Unmarshal([]byte(trimmed), &m)
	}
	if len(m) == 0 {
		return "", ""
	}
	var p, fid string
	if rawPath, ok := m["path"]; ok {
		if s, ok := rawPath.(string); ok {
			p = strings.TrimSpace(s)
		}
	}
	for _, k := range []string{"fileid", "file_id", "remote_file_id"} {
		if raw, ok := m[k]; ok && raw != nil {
			switch val := raw.(type) {
			case string:
				if s := strings.TrimSpace(val); s != "" {
					fid = s
				}
			case json.Number:
				if s := strings.TrimSpace(val.String()); s != "" {
					fid = s
				}
			case float64:
				if val > 0 && val == float64(int64(val)) {
					fid = strconv.FormatInt(int64(val), 10)
				}
			case int64:
				if val > 0 {
					fid = strconv.FormatInt(val, 10)
				}
			case int:
				if val > 0 {
					fid = strconv.Itoa(val)
				}
			}
			if fid != "" {
				break
			}
		}
	}
	return p, fid
}
