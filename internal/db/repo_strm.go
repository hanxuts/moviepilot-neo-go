package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/klauspost/compress/zstd"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var (
	zstdOnce    sync.Once
	zstdEncoder *zstd.Encoder
	zstdDecoder *zstd.Decoder
)

func initZstd() {
	zstdOnce.Do(func() {
		zstdEncoder, _ = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
		zstdDecoder, _ = zstd.NewReader(nil)
	})
}

// CompressMediaStreams 将精简后的 MediaStream 列表序列化并以 zstd 压缩（单条典型 <400B）。
func CompressMediaStreams(streams []domain.MediaStream) ([]byte, error) {
	initZstd()
	if len(streams) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(streams)
	if err != nil {
		return nil, err
	}
	return zstdEncoder.EncodeAll(raw, make([]byte, 0, len(raw)/2)), nil
}

// DecompressMediaStreams 解压 strm_mediainfo_cache.media_streams_zst。
func DecompressMediaStreams(compressed []byte) ([]domain.MediaStream, error) {
	initZstd()
	if len(compressed) == 0 {
		return nil, nil
	}
	raw, err := zstdDecoder.DecodeAll(compressed, nil)
	if err != nil {
		return nil, err
	}
	var streams []domain.MediaStream
	if err := json.Unmarshal(raw, &streams); err != nil {
		return nil, err
	}
	return streams, nil
}

// ==================== StrmRecord (实现 domain.StrmMetaStore) ====================

const strmRecordCols = `id, strm_path, media_rel_path, storage_slug, remote_file_id, pick_code, share_code, share_receive_code, cloud_path, file_size, sha1, source, transfer_id, cloud_uploaded, play_ok_count, play_fail_count, last_play_at, updated_at`

func scanStrmRecord(row interface{ Scan(...any) error }) (*domain.StrmRecord, error) {
	var r domain.StrmRecord
	var remoteID, pickCode, shareCode, shareRecv, sha1, source sql.NullString
	var transferID sql.NullInt64
	var lastPlayAt sql.NullTime
	var updatedAt sql.NullTime
	err := row.Scan(
		&r.ID, &r.StrmPath, &r.MediaRelPath, &r.StorageSlug,
		&remoteID, &pickCode, &shareCode, &shareRecv, &r.CloudPath,
		&r.FileSize, &sha1, &source, &transferID, &r.CloudUploaded,
		&r.PlayOKCount, &r.PlayFailCount, &lastPlayAt, &updatedAt,
	)
	if err != nil {
		return nil, err
	}
	r.RemoteFileID = remoteID.String
	r.PickCode = pickCode.String
	r.ShareCode = shareCode.String
	r.ShareReceiveCode = shareRecv.String
	r.SHA1 = sha1.String
	r.Source = source.String
	if transferID.Valid {
		v := transferID.Int64
		r.TransferID = &v
	}
	if lastPlayAt.Valid {
		t := lastPlayAt.Time
		r.LastPlayAt = &t
	}
	if updatedAt.Valid {
		r.UpdatedAt = updatedAt.Time
	}
	return &r, nil
}

// GetStrmByPath 按 strm_path 精确查询 STRM 记录。
func (d *DB) GetStrmByPath(ctx context.Context, strmPath string) (*domain.StrmRecord, error) {
	r, err := scanStrmRecord(d.QueryRow(ctx, `SELECT `+strmRecordCols+` FROM strm_record WHERE strm_path = ? LIMIT 1`, strmPath))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// ListStrmByPathPrefix 查询路径本身或该目录下全部 STRM 记录（支持 Emby 整剧/整季/电影目录同步删除，解除 500 条截断）。
// SQLite 默认 BINARY 排序规则下使用严格前缀范围 (>= p+"/" AND < p+"0") 命中 strm_path 唯一索引；
// PostgreSQL 兼容任意 locale 排序规则，使用严格转义的 LIKE ESCAPE '\' 避免非 C 排序规则下 '0' 排在字母/中文之前导致返回 0 行。
func (d *DB) ListStrmByPathPrefix(ctx context.Context, pathPrefix string) ([]domain.StrmRecord, error) {
	p := strings.TrimRight(strings.TrimSpace(pathPrefix), "/")
	if p == "" {
		return nil, nil
	}
	var (
		rows *sql.Rows
		err  error
	)
	if d.Dialect == DialectSQLite {
		rows, err = d.Query(ctx,
			`SELECT `+strmRecordCols+` FROM strm_record WHERE strm_path = ? OR (strm_path >= ? AND strm_path < ?) ORDER BY id ASC`,
			p, p+"/", p+"0",
		)
	} else {
		escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(p)
		rows, err = d.Query(ctx,
			`SELECT `+strmRecordCols+` FROM strm_record WHERE strm_path = ? OR strm_path LIKE ? ESCAPE '\' ORDER BY id ASC`,
			p, escaped+"/%",
		)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.StrmRecord, 0)
	for rows.Next() {
		r, serr := scanStrmRecord(rows)
		if serr != nil {
			return nil, serr
		}
		if r != nil {
			out = append(out, *r)
		}
	}
	return out, rows.Err()
}

// normalizeStorageSlug 统一将云盘存储标识规范为小写去空白形式，确保写入与查询直接命中 (storage_slug, ...) 联合索引。
func normalizeStorageSlug(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

// expandCloudStorageSlugAliases 将云盘存储标识展开为历史兼容别名列表（用于多云精准查询隔离）。
func expandCloudStorageSlugAliases(storageSlug string) []string {
	low := normalizeStorageSlug(storageSlug)
	switch low {
	case "":
		return nil
	case "u115", "115", "cloud115":
		return []string{"u115", "115", "cloud115"}
	case "u139", "139", "139yun", "cloud139", "mobile139":
		return []string{"u139", "139", "139yun", "cloud139", "mobile139"}
	default:
		return []string{low}
	}
}

// ListStrmByCloudPathPrefix 按 (storage_slug, cloud_path 前缀) 查询精确匹配或该云端目录下全部 STRM 记录。
// 严禁接受空路径或根目录 "/"，防止误查全表；兼容 SQLite 与 PostgreSQL 任意 locale 排序规则。
func (d *DB) ListStrmByCloudPathPrefix(ctx context.Context, storageSlug, cloudPathPrefix string) ([]domain.StrmRecord, error) {
	p := strings.TrimRight(strings.TrimSpace(strings.ReplaceAll(cloudPathPrefix, `\`, "/")), "/")
	if p == "" || p == "/" {
		return nil, nil
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}

	var (
		whereParts []string
		args       []any
	)
	if aliases := expandCloudStorageSlugAliases(storageSlug); len(aliases) > 0 {
		phs := make([]string, len(aliases))
		for i, a := range aliases {
			phs[i] = "?"
			args = append(args, a)
		}
		whereParts = append(whereParts, `storage_slug IN (`+strings.Join(phs, ",")+`)`)
	}

	if d.Dialect == DialectSQLite {
		whereParts = append(whereParts, `(cloud_path = ? OR (cloud_path >= ? AND cloud_path < ?))`)
		args = append(args, p, p+"/", p+"0")
	} else {
		escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(p)
		whereParts = append(whereParts, `(cloud_path = ? OR cloud_path LIKE ? ESCAPE '\')`)
		args = append(args, p, escaped+"/%")
	}

	q := `SELECT ` + strmRecordCols + ` FROM strm_record WHERE ` + strings.Join(whereParts, " AND ") + ` ORDER BY id ASC`
	rows, err := d.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.StrmRecord, 0)
	for rows.Next() {
		r, serr := scanStrmRecord(rows)
		if serr != nil {
			return nil, serr
		}
		if r != nil {
			out = append(out, *r)
		}
	}
	return out, rows.Err()
}

// GetStrmByRelPath 按 media_rel_path 查询最新一条 STRM 记录。
func (d *DB) GetStrmByRelPath(ctx context.Context, mediaRelPath string) (*domain.StrmRecord, error) {
	return d.GetStrmByStorageAndRelPath(ctx, "", mediaRelPath)
}

// GetStrmByStorageAndRelPath 按 (storage_slug, media_rel_path) 查询最新一条 STRM 记录，支持多云隔离；
// storageSlug 为空时退化为跨云按 media_rel_path 查询。
func (d *DB) GetStrmByStorageAndRelPath(ctx context.Context, storageSlug, mediaRelPath string) (*domain.StrmRecord, error) {
	var row *sql.Row
	if s := normalizeStorageSlug(storageSlug); s != "" {
		row = d.QueryRow(ctx, `SELECT `+strmRecordCols+` FROM strm_record WHERE storage_slug = ? AND media_rel_path = ? ORDER BY id DESC LIMIT 1`, s, mediaRelPath)
	} else {
		row = d.QueryRow(ctx, `SELECT `+strmRecordCols+` FROM strm_record WHERE media_rel_path = ? ORDER BY id DESC LIMIT 1`, mediaRelPath)
	}
	r, err := scanStrmRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// GetStrmByPickCode 按 (storage_slug, pick_code) 查询 STRM 记录。
func (d *DB) GetStrmByPickCode(ctx context.Context, storageSlug, pickCode string) (*domain.StrmRecord, error) {
	r, err := scanStrmRecord(d.QueryRow(ctx, `SELECT `+strmRecordCols+` FROM strm_record WHERE storage_slug = ? AND pick_code = ? ORDER BY id DESC LIMIT 1`, normalizeStorageSlug(storageSlug), pickCode))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// GetStrmByRemoteFileID 按 (storage_slug, remote_file_id) 查询最新一条 STRM 记录（供移动云盘等非 pick_code 网盘反查）。
func (d *DB) GetStrmByRemoteFileID(ctx context.Context, storageSlug, remoteFileID string) (*domain.StrmRecord, error) {
	r, err := scanStrmRecord(d.QueryRow(ctx, `SELECT `+strmRecordCols+` FROM strm_record WHERE storage_slug = ? AND remote_file_id = ? ORDER BY id DESC LIMIT 1`, normalizeStorageSlug(storageSlug), remoteFileID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// ListStrmsByRemoteFileID 查询同一 (storage_slug, remote_file_id) 关联的全部 STRM 记录（按 updated_at DESC, id DESC 排序），
// 用于同步删除共享引用护栏、写入收敛与 LifeEvent 迁移兜底。
func (d *DB) ListStrmsByRemoteFileID(ctx context.Context, storageSlug, remoteFileID string) ([]domain.StrmRecord, error) {
	slug := normalizeStorageSlug(storageSlug)
	fid := strings.TrimSpace(remoteFileID)
	if slug == "" || fid == "" {
		return nil, nil
	}
	rows, err := d.Query(ctx,
		`SELECT `+strmRecordCols+` FROM strm_record WHERE storage_slug = ? AND remote_file_id = ? ORDER BY updated_at DESC, id DESC`,
		slug, fid,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.StrmRecord, 0, 2)
	for rows.Next() {
		r, serr := scanStrmRecord(rows)
		if serr != nil {
			return nil, serr
		}
		if r != nil {
			out = append(out, *r)
		}
	}
	return out, rows.Err()
}

// GetStrmByTransferID 按 transfer_id 查询关联的 STRM 记录。
func (d *DB) GetStrmByTransferID(ctx context.Context, transferID int64) (*domain.StrmRecord, error) {
	r, err := scanStrmRecord(d.QueryRow(ctx, `SELECT `+strmRecordCols+` FROM strm_record WHERE transfer_id = ? ORDER BY id DESC LIMIT 1`, transferID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

const upsertStrmRecordSQL = `
	INSERT INTO strm_record (
		strm_path, media_rel_path, storage_slug, remote_file_id, pick_code,
		share_code, share_receive_code, cloud_path, file_size, sha1,
		source, transfer_id, cloud_uploaded, mediainfo_status, updated_at
	) VALUES (
		?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
		COALESCE((
			SELECT c.probe_status FROM strm_mediainfo_cache c
			WHERE c.storage_slug = ? AND c.media_rel_path = ? AND ? != ''
			  AND (? = '' OR c.pick_code = '' OR c.pick_code = ?)
			ORDER BY CASE c.probe_status WHEN 'ready' THEN 0 WHEN 'pending' THEN 1 ELSE 2 END ASC, c.id DESC
			LIMIT 1
		), 'pending'),
		?
	)
	ON CONFLICT(strm_path) DO UPDATE SET
		media_rel_path = excluded.media_rel_path,
		storage_slug = excluded.storage_slug,
		remote_file_id = excluded.remote_file_id,
		pick_code = excluded.pick_code,
		share_code = excluded.share_code,
		share_receive_code = excluded.share_receive_code,
		cloud_path = excluded.cloud_path,
		file_size = excluded.file_size,
		sha1 = excluded.sha1,
		source = excluded.source,
		transfer_id = COALESCE(excluded.transfer_id, strm_record.transfer_id),
		cloud_uploaded = excluded.cloud_uploaded,
		mediainfo_status = excluded.mediainfo_status,
		updated_at = excluded.updated_at
	WHERE strm_record.media_rel_path IS DISTINCT FROM excluded.media_rel_path
	   OR strm_record.storage_slug IS DISTINCT FROM excluded.storage_slug
	   OR strm_record.remote_file_id IS DISTINCT FROM excluded.remote_file_id
	   OR strm_record.pick_code IS DISTINCT FROM excluded.pick_code
	   OR strm_record.share_code IS DISTINCT FROM excluded.share_code
	   OR strm_record.share_receive_code IS DISTINCT FROM excluded.share_receive_code
	   OR strm_record.cloud_path IS DISTINCT FROM excluded.cloud_path
	   OR strm_record.file_size IS DISTINCT FROM excluded.file_size
	   OR strm_record.sha1 IS DISTINCT FROM excluded.sha1
	   OR strm_record.source IS DISTINCT FROM excluded.source
	   OR strm_record.transfer_id IS DISTINCT FROM COALESCE(excluded.transfer_id, strm_record.transfer_id)
	   OR strm_record.cloud_uploaded IS DISTINCT FROM excluded.cloud_uploaded
	   OR strm_record.mediainfo_status IS DISTINCT FROM excluded.mediainfo_status
`

const deleteStaleSameRemoteFileSQL = `
	DELETE FROM strm_record
	WHERE storage_slug = ?
	  AND remote_file_id = ?
	  AND strm_path <> ?
	  AND (share_code IS NULL OR share_code = '')
`

const maxStrmUpsertRetries = 3

// strmRemoteFileLockKey 将 (storage_slug, remote_file_id) 映射为稳定的 64 位事务级咨询锁键，
// 用于在 PostgreSQL READ COMMITTED 下串行化同一远端文件的 DELETE + INSERT ON CONFLICT(strm_path) 收敛流程。
func strmRemoteFileLockKey(storageSlug, remoteFileID string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("strm_rf:"))
	_, _ = h.Write([]byte(storageSlug))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(remoteFileID))
	return int64(h.Sum64())
}

// isStrmUpsertRetryable 判断错误是否属于并发写入同一 (storage_slug, remote_file_id) 触发的可重试唯一约束/死锁冲突。
func isStrmUpsertRetryable(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if pgErr.Code == "23505" || pgErr.Code == "40P01" {
			return true
		}
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLSTATE 23505") ||
		strings.Contains(msg, "SQLSTATE 40P01") ||
		strings.Contains(msg, "ux_strm_record_storage_remote_file") ||
		strings.Contains(msg, "UNIQUE constraint failed: strm_record")
}

// withStrmUpsertRetry 对并发唯一约束/死锁错误执行有界退避重试。
func withStrmUpsertRetry(ctx context.Context, fn func() error) error {
	var lastErr error
	for attempt := 0; attempt <= maxStrmUpsertRetries; attempt++ {
		err := fn()
		if err == nil {
			return nil
		}
		lastErr = err
		if attempt == maxStrmUpsertRetries || !isStrmUpsertRetryable(err) {
			return err
		}
		backoff := time.Duration(attempt+1) * 5 * time.Millisecond
		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return lastErr
}

// lockStrmRemoteFileKeysPG 在 PostgreSQL 事务内按严格升序去重获取 pg_advisory_xact_lock，防止 23505 与多键交叉死锁。
func lockStrmRemoteFileKeysPG(ctx context.Context, tx *Tx, keys []int64) error {
	if tx == nil || tx.dialect != DialectPostgres || len(keys) == 0 {
		return nil
	}
	sorted := append([]int64(nil), keys...)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	for _, key := range sorted {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(?)`, key); err != nil {
			return err
		}
	}
	return nil
}

// UpsertStrmRecord 写入或更新 strm_record（强断言 cloud_path 严禁写入 HTTP/HTTPS URL）。
// 当写入非分享且含 remote_file_id 的记录时，在同一事务内（PG17 先持事务级咨询锁）先淘汰同 (storage_slug, remote_file_id) 的旧不同路径行，
// 并对极端并发冲突执行有界重试，保障 SQLite 与 PostgreSQL 17 均安全满足 ux_strm_record_storage_remote_file 部分唯一索引且不触发 23505 冲突。
func (d *DB) UpsertStrmRecord(ctx context.Context, rec *domain.StrmRecord) error {
	if rec == nil {
		return errors.New("strm_record 不能为空")
	}
	if err := domain.AssertNotHTTPURL(rec.CloudPath); err != nil {
		return err
	}
	rec.StorageSlug = normalizeStorageSlug(rec.StorageSlug)
	if rec.StorageSlug == "" {
		rec.StorageSlug = "u115"
	}
	if rec.Source == "" {
		rec.Source = "organize"
	}
	now := time.Now().UTC()
	rec.UpdatedAt = now

	var tid sql.NullInt64
	if rec.TransferID != nil {
		tid = sql.NullInt64{Int64: *rec.TransferID, Valid: true}
	}

	needConverge := strings.TrimSpace(rec.RemoteFileID) != "" && strings.TrimSpace(rec.ShareCode) == ""
	if !needConverge {
		_, err := d.Exec(ctx, upsertStrmRecordSQL,
			rec.StrmPath, rec.MediaRelPath, rec.StorageSlug, rec.RemoteFileID, rec.PickCode,
			rec.ShareCode, rec.ShareReceiveCode, rec.CloudPath, rec.FileSize, rec.SHA1,
			rec.Source, tid, rec.CloudUploaded,
			rec.StorageSlug, rec.MediaRelPath, rec.MediaRelPath, rec.PickCode, rec.PickCode,
			now,
		)
		return err
	}

	lockKeys := []int64{strmRemoteFileLockKey(rec.StorageSlug, rec.RemoteFileID)}
	return withStrmUpsertRetry(ctx, func() error {
		return d.WithTx(ctx, func(tx *Tx) error {
			if err := lockStrmRemoteFileKeysPG(ctx, tx, lockKeys); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, deleteStaleSameRemoteFileSQL, rec.StorageSlug, rec.RemoteFileID, rec.StrmPath); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, upsertStrmRecordSQL,
				rec.StrmPath, rec.MediaRelPath, rec.StorageSlug, rec.RemoteFileID, rec.PickCode,
				rec.ShareCode, rec.ShareReceiveCode, rec.CloudPath, rec.FileSize, rec.SHA1,
				rec.Source, tid, rec.CloudUploaded,
				rec.StorageSlug, rec.MediaRelPath, rec.MediaRelPath, rec.PickCode, rec.PickCode,
				now,
			)
			return err
		})
	})
}

// UpsertStrmRecordsBatch 分批（每批最多 500 行单事务）批量写入 strm_record，用于全量 STRM 扫描避免数万次单行事务。
func (d *DB) UpsertStrmRecordsBatch(ctx context.Context, recs []*domain.StrmRecord) error {
	if len(recs) == 0 {
		return nil
	}
	const chunkSize = 500
	now := time.Now().UTC()
	for start := 0; start < len(recs); start += chunkSize {
		end := start + chunkSize
		if end > len(recs) {
			end = len(recs)
		}
		batch := recs[start:end]
		var lockKeys []int64
		for _, rec := range batch {
			if rec == nil {
				continue
			}
			if err := domain.AssertNotHTTPURL(rec.CloudPath); err != nil {
				return err
			}
			rec.StorageSlug = normalizeStorageSlug(rec.StorageSlug)
			if rec.StorageSlug == "" {
				rec.StorageSlug = "u115"
			}
			if rec.Source == "" {
				rec.Source = "organize"
			}
			rec.UpdatedAt = now
			if strings.TrimSpace(rec.RemoteFileID) != "" && strings.TrimSpace(rec.ShareCode) == "" {
				lockKeys = append(lockKeys, strmRemoteFileLockKey(rec.StorageSlug, rec.RemoteFileID))
			}
		}
		if err := withStrmUpsertRetry(ctx, func() error {
			return d.WithTx(ctx, func(tx *Tx) error {
				if err := lockStrmRemoteFileKeysPG(ctx, tx, lockKeys); err != nil {
					return err
				}
				dedupeStmt, err := tx.raw.PrepareContext(ctx, d.Rebind(deleteStaleSameRemoteFileSQL))
				if err != nil {
					return err
				}
				defer dedupeStmt.Close()
				stmt, err := tx.raw.PrepareContext(ctx, d.Rebind(upsertStrmRecordSQL))
				if err != nil {
					return err
				}
				defer stmt.Close()
				for _, rec := range batch {
					if rec == nil {
						continue
					}
					var tid sql.NullInt64
					if rec.TransferID != nil {
						tid = sql.NullInt64{Int64: *rec.TransferID, Valid: true}
					}
					if strings.TrimSpace(rec.RemoteFileID) != "" && strings.TrimSpace(rec.ShareCode) == "" {
						if _, err := dedupeStmt.ExecContext(ctx, rec.StorageSlug, rec.RemoteFileID, rec.StrmPath); err != nil {
							return err
						}
					}
					if _, err := stmt.ExecContext(ctx,
						rec.StrmPath, rec.MediaRelPath, rec.StorageSlug, rec.RemoteFileID, rec.PickCode,
						rec.ShareCode, rec.ShareReceiveCode, rec.CloudPath, rec.FileSize, rec.SHA1,
						rec.Source, tid, rec.CloudUploaded,
						rec.StorageSlug, rec.MediaRelPath, rec.MediaRelPath, rec.PickCode, rec.PickCode,
						now,
					); err != nil {
						return err
					}
				}
				return nil
			})
		}); err != nil {
			return err
		}
	}
	return nil
}

// DeleteStrmByPath 删除指定 strm_path 记录。
func (d *DB) DeleteStrmByPath(ctx context.Context, strmPath string) error {
	_, err := d.Exec(ctx, `DELETE FROM strm_record WHERE strm_path = ?`, strmPath)
	return err
}

// RecordStrmPlayOutcome 更新 STRM 播放健康统计（供 StrmPlayHealth 巡检使用）。
func (d *DB) RecordStrmPlayOutcome(ctx context.Context, strmPath string, ok bool) error {
	now := time.Now().UTC()
	if ok {
		_, err := d.Exec(ctx, `UPDATE strm_record SET play_ok_count = play_ok_count + 1, last_play_at = ?, updated_at = ? WHERE strm_path = ?`, now, now, strmPath)
		return err
	}
	_, err := d.Exec(ctx, `UPDATE strm_record SET play_fail_count = play_fail_count + 1, last_play_at = ?, updated_at = ? WHERE strm_path = ?`, now, now, strmPath)
	return err
}

// RecordStrmPlayOutcomesBatch 在单个 SQLite 事务内批量落盘内存缓冲的播放成功/失败计数，避免 /redirect 同步写库阻塞。
func (d *DB) RecordStrmPlayOutcomesBatch(ctx context.Context, deltas []domain.StrmPlayOutcomeDelta) error {
	if len(deltas) == 0 {
		return nil
	}
	now := time.Now().UTC()
	return d.WithTx(ctx, func(tx *Tx) error {
		stmt, err := tx.raw.PrepareContext(ctx, d.Rebind(`UPDATE strm_record SET play_ok_count = play_ok_count + ?, play_fail_count = play_fail_count + ?, last_play_at = ?, updated_at = ? WHERE strm_path = ?`))
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, item := range deltas {
			if item.StrmPath == "" || (item.OKDelta == 0 && item.FailDelta == 0) {
				continue
			}
			ts := item.LastPlayAt
			if ts.IsZero() {
				ts = now
			}
			if _, err := stmt.ExecContext(ctx, item.OKDelta, item.FailDelta, ts, now, item.StrmPath); err != nil {
				return err
			}
		}
		return nil
	})
}

// ==================== StrmMediaInfoCache ====================

const strmMediaInfoCols = `id, storage_slug, media_key, media_rel_path, pick_code, file_size, container, runtime_ticks, video_range, dv_profile, media_streams_zst, probed_source, probe_status, last_error, updated_at`

func scanStrmMediaInfo(row interface{ Scan(...any) error }) (*domain.StrmMediaInfo, error) {
	var info domain.StrmMediaInfo
	var relPath, pickCode, container, videoRange, dvProfile, probedSource, probeStatus, lastErr sql.NullString
	var compressed []byte
	var updatedAt sql.NullTime
	err := row.Scan(
		&info.ID, &info.StorageSlug, &info.MediaKey, &relPath, &pickCode,
		&info.FileSize, &container, &info.RuntimeTicks, &videoRange, &dvProfile,
		&compressed, &probedSource, &probeStatus, &lastErr, &updatedAt,
	)
	if err != nil {
		return nil, err
	}
	info.MediaRelPath = relPath.String
	info.PickCode = pickCode.String
	info.Container = container.String
	info.VideoRange = videoRange.String
	info.DVProfile = dvProfile.String
	info.ProbedSource = probedSource.String
	info.ProbeStatus = probeStatus.String
	info.LastError = lastErr.String
	if updatedAt.Valid {
		info.UpdatedAt = updatedAt.Time
	}
	if len(compressed) > 0 {
		streams, err := DecompressMediaStreams(compressed)
		if err != nil {
			return nil, fmt.Errorf("解压 media_streams_zst 失败: %w", err)
		}
		info.Streams = streams
	}
	return &info, nil
}

// GetStrmMediaInfo 按 (storage_slug, media_key) 读取并解压 MediaInfo 缓存。
func (d *DB) GetStrmMediaInfo(ctx context.Context, storageSlug, mediaKey string) (*domain.StrmMediaInfo, error) {
	info, err := scanStrmMediaInfo(d.QueryRow(ctx,
		`SELECT `+strmMediaInfoCols+` FROM strm_mediainfo_cache WHERE storage_slug = ? AND media_key = ? LIMIT 1`,
		normalizeStorageSlug(storageSlug), mediaKey,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return info, err
}

// GetStrmMediaInfoByRelPath 按 media_rel_path 读取最新一条 MediaInfo 缓存。
func (d *DB) GetStrmMediaInfoByRelPath(ctx context.Context, mediaRelPath string) (*domain.StrmMediaInfo, error) {
	return d.GetStrmMediaInfoByStorageAndRelPath(ctx, "", mediaRelPath)
}

// GetStrmMediaInfoByStorageAndRelPath 按 (storage_slug, media_rel_path) 读取最新一条 MediaInfo 缓存，支持多云隔离；
// storageSlug 为空时退化为跨云按 media_rel_path 查询。
func (d *DB) GetStrmMediaInfoByStorageAndRelPath(ctx context.Context, storageSlug, mediaRelPath string) (*domain.StrmMediaInfo, error) {
	var row *sql.Row
	if s := normalizeStorageSlug(storageSlug); s != "" {
		row = d.QueryRow(ctx,
			`SELECT `+strmMediaInfoCols+` FROM strm_mediainfo_cache WHERE storage_slug = ? AND media_rel_path = ? ORDER BY id DESC LIMIT 1`,
			s, mediaRelPath,
		)
	} else {
		row = d.QueryRow(ctx,
			`SELECT `+strmMediaInfoCols+` FROM strm_mediainfo_cache WHERE media_rel_path = ? ORDER BY id DESC LIMIT 1`,
			mediaRelPath,
		)
	}
	info, err := scanStrmMediaInfo(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return info, err
}

// UpsertStrmMediaInfo 将 MediaStreams zstd 压缩后原子写入 strm_mediainfo_cache。
func (d *DB) UpsertStrmMediaInfo(ctx context.Context, info *domain.StrmMediaInfo) error {
	if info == nil {
		return errors.New("strm_mediainfo_cache 缺少 storage_slug 或 media_key")
	}
	info.StorageSlug = normalizeStorageSlug(info.StorageSlug)
	if info.StorageSlug == "" || info.MediaKey == "" {
		return errors.New("strm_mediainfo_cache 缺少 storage_slug 或 media_key")
	}
	compressed, err := CompressMediaStreams(info.Streams)
	if err != nil {
		return fmt.Errorf("压缩 MediaStreams 失败: %w", err)
	}
	if info.ProbedSource == "" {
		info.ProbedSource = "local_ingest"
	}
	if info.ProbeStatus == "" {
		info.ProbeStatus = "ready"
	}
	now := time.Now().UTC()
	info.UpdatedAt = now

	const q = `
		INSERT INTO strm_mediainfo_cache (
			storage_slug, media_key, media_rel_path, pick_code, file_size,
			container, runtime_ticks, video_range, dv_profile, media_streams_zst,
			probed_source, probe_status, last_error, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(storage_slug, media_key) DO UPDATE SET
			media_rel_path = excluded.media_rel_path,
			pick_code = excluded.pick_code,
			file_size = excluded.file_size,
			container = excluded.container,
			runtime_ticks = excluded.runtime_ticks,
			video_range = excluded.video_range,
			dv_profile = excluded.dv_profile,
			media_streams_zst = excluded.media_streams_zst,
			probed_source = excluded.probed_source,
			probe_status = excluded.probe_status,
			last_error = excluded.last_error,
			updated_at = excluded.updated_at
		WHERE strm_mediainfo_cache.media_rel_path IS DISTINCT FROM excluded.media_rel_path
		   OR strm_mediainfo_cache.pick_code IS DISTINCT FROM excluded.pick_code
		   OR strm_mediainfo_cache.file_size IS DISTINCT FROM excluded.file_size
		   OR strm_mediainfo_cache.container IS DISTINCT FROM excluded.container
		   OR strm_mediainfo_cache.runtime_ticks IS DISTINCT FROM excluded.runtime_ticks
		   OR strm_mediainfo_cache.video_range IS DISTINCT FROM excluded.video_range
		   OR strm_mediainfo_cache.dv_profile IS DISTINCT FROM excluded.dv_profile
		   OR strm_mediainfo_cache.media_streams_zst IS DISTINCT FROM excluded.media_streams_zst
		   OR strm_mediainfo_cache.probed_source IS DISTINCT FROM excluded.probed_source
		   OR strm_mediainfo_cache.probe_status IS DISTINCT FROM excluded.probe_status
		   OR strm_mediainfo_cache.last_error IS DISTINCT FROM excluded.last_error
	`
	_, err = d.Exec(ctx, q,
		info.StorageSlug, info.MediaKey, info.MediaRelPath, info.PickCode, info.FileSize,
		info.Container, info.RuntimeTicks, info.VideoRange, info.DVProfile, compressed,
		info.ProbedSource, info.ProbeStatus, info.LastError, now,
	)
	if err == nil && strings.TrimSpace(info.MediaRelPath) != "" {
		// 按 storage_slug 多云隔离并按 pick_code 精确对齐同步更新 strm_record.mediainfo_status（防止旧版本探测覆盖洗版新文件）
		if strings.TrimSpace(info.PickCode) != "" {
			_, _ = d.Exec(ctx, `UPDATE strm_record SET mediainfo_status = ? WHERE storage_slug = ? AND media_rel_path = ? AND (pick_code = '' OR pick_code = ?)`, info.ProbeStatus, info.StorageSlug, info.MediaRelPath, info.PickCode)
		} else {
			_, _ = d.Exec(ctx, `UPDATE strm_record SET mediainfo_status = ? WHERE storage_slug = ? AND media_rel_path = ?`, info.ProbeStatus, info.StorageSlug, info.MediaRelPath)
		}
	}
	return err
}

// EnsurePendingStrmMediaInfoBatch 在单事务内批量标记未就绪条目为 pending（绝不覆盖已 ready 缓存，按 storage_slug 多云隔离），消除全量 STRM 扫描的 N+1 查写风暴。
func (d *DB) EnsurePendingStrmMediaInfoBatch(ctx context.Context, items []*domain.StrmMediaInfo) error {
	if len(items) == 0 {
		return nil
	}
	const chunkSize = 500
	const q = `
		INSERT INTO strm_mediainfo_cache (
			storage_slug, media_key, media_rel_path, pick_code, file_size,
			container, runtime_ticks, video_range, dv_profile, media_streams_zst,
			probed_source, probe_status, last_error, updated_at
		) VALUES (?, ?, ?, ?, ?, '', 0, '', '', NULL, ?, 'pending', '', ?)
		ON CONFLICT(storage_slug, media_key) DO UPDATE SET
			media_rel_path = excluded.media_rel_path,
			pick_code = excluded.pick_code,
			file_size = excluded.file_size,
			probed_source = excluded.probed_source,
			probe_status = 'pending',
			updated_at = excluded.updated_at
		WHERE strm_mediainfo_cache.probe_status != 'ready'
		  AND (
		      strm_mediainfo_cache.probe_status IS DISTINCT FROM 'pending'
		      OR strm_mediainfo_cache.media_rel_path IS DISTINCT FROM excluded.media_rel_path
		      OR strm_mediainfo_cache.pick_code IS DISTINCT FROM excluded.pick_code
		      OR strm_mediainfo_cache.file_size IS DISTINCT FROM excluded.file_size
		      OR strm_mediainfo_cache.probed_source IS DISTINCT FROM excluded.probed_source
		  )
	`
	const qSyncStatus = `UPDATE strm_record SET mediainfo_status = 'pending' WHERE storage_slug = ? AND media_rel_path = ? AND (? = '' OR pick_code = '' OR pick_code = ?) AND mediainfo_status != 'ready' AND mediainfo_status != 'pending'`
	now := time.Now().UTC()
	for start := 0; start < len(items); start += chunkSize {
		end := start + chunkSize
		if end > len(items) {
			end = len(items)
		}
		batch := items[start:end]
		if err := d.WithTx(ctx, func(tx *Tx) error {
			stmt, err := tx.raw.PrepareContext(ctx, d.Rebind(q))
			if err != nil {
				return err
			}
			defer stmt.Close()
			syncStmt, err := tx.raw.PrepareContext(ctx, d.Rebind(qSyncStatus))
			if err != nil {
				return err
			}
			defer syncStmt.Close()
			for _, info := range batch {
				if info == nil {
					continue
				}
				info.StorageSlug = normalizeStorageSlug(info.StorageSlug)
				if info.StorageSlug == "" || info.MediaKey == "" {
					continue
				}
				src := info.ProbedSource
				if src == "" {
					src = "cloud_head"
				}
				if _, err := stmt.ExecContext(ctx,
					info.StorageSlug, info.MediaKey, info.MediaRelPath, info.PickCode, info.FileSize,
					src, now,
				); err != nil {
					return err
				}
				if strings.TrimSpace(info.MediaRelPath) != "" {
					_, _ = syncStmt.ExecContext(ctx, info.StorageSlug, info.MediaRelPath, info.PickCode, info.PickCode)
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// CountStrmMediaInfoStats 按现存 strm_record 同口径统计已就绪 MediaInfo 数与未就绪（待探测/失败）数，
// 排除 strm_mediainfo_cache 中已无对应 strm_record 的孤儿缓存记录，避免统计值大于 STRM 总数。
func (d *DB) CountStrmMediaInfoStats(ctx context.Context) (cached int64, pending int64, err error) {
	ready, pend, failed, err := d.CountStrmRecordMediaInfoStats(ctx)
	if err != nil {
		return 0, 0, err
	}
	return ready, pend + failed, nil
}

// CountStrmRecords 返回 strm_record 表中的总记录数。
func (d *DB) CountStrmRecords(ctx context.Context) (int64, error) {
	var total int64
	if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM strm_record`).Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

// CountStrmRecordMediaInfoStats 直接基于冗余维护的 strm_record.mediainfo_status 索引列聚合统计，消除全表 LEFT JOIN 子查询。
func (d *DB) CountStrmRecordMediaInfoStats(ctx context.Context) (ready int64, pending int64, failed int64, err error) {
	const q = `
		SELECT
			COALESCE(SUM(CASE WHEN mediainfo_status = 'ready' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN mediainfo_status = '' OR mediainfo_status = 'pending' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN mediainfo_status != '' AND mediainfo_status != 'ready' AND mediainfo_status != 'pending' THEN 1 ELSE 0 END), 0)
		FROM strm_record
	`
	if err = d.QueryRow(ctx, q).Scan(&ready, &pending, &failed); err != nil {
		return 0, 0, 0, err
	}
	return ready, pending, failed, nil
}

// GetStrmByID 按主键 ID 查询单条 STRM 索引记录。
func (d *DB) GetStrmByID(ctx context.Context, id int64) (*domain.StrmRecord, error) {
	if id <= 0 {
		return nil, nil
	}
	r, err := scanStrmRecord(d.QueryRow(ctx, `SELECT `+strmRecordCols+` FROM strm_record WHERE id = ? LIMIT 1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// ListPendingMediaInfoStrms 查询尚未探测或未就绪 MediaInfo 缓存的 STRM 记录（直接命中 strm_record 部分索引 ix_strm_record_pending_mi，消除 7 万行全表 Hash Join）。
func (d *DB) ListPendingMediaInfoStrms(ctx context.Context, limit int) ([]domain.StrmRecord, error) {
	return d.queryPendingMediaInfoStrms(ctx, "", nil, limit)
}

// ListPendingMediaInfoStrmsForStorages 按可用 storage_slug 列表筛选待探测 MediaInfo 的 STRM 记录，
// 先按可用网盘过滤再执行 ORDER BY updated_at DESC LIMIT，避免不可用或熔断网盘占满批次导致健康网盘饥饿；
// allowedSlugs 经空白与小写归一化去重后若为空，直接返回空切片且不查询数据库。
func (d *DB) ListPendingMediaInfoStrmsForStorages(ctx context.Context, allowedSlugs []string, limit int) ([]domain.StrmRecord, error) {
	seen := make(map[string]struct{}, len(allowedSlugs))
	placeholders := make([]string, 0, len(allowedSlugs))
	args := make([]any, 0, len(allowedSlugs)+1)
	for _, raw := range allowedSlugs {
		slug := strings.ToLower(strings.TrimSpace(raw))
		if slug == "" {
			continue
		}
		if _, ok := seen[slug]; ok {
			continue
		}
		seen[slug] = struct{}{}
		placeholders = append(placeholders, "?")
		args = append(args, slug)
	}
	if len(placeholders) == 0 {
		return []domain.StrmRecord{}, nil
	}
	extraWhere := `AND storage_slug IN (` + strings.Join(placeholders, ",") + `)`
	return d.queryPendingMediaInfoStrms(ctx, extraWhere, args, limit)
}

func (d *DB) queryPendingMediaInfoStrms(ctx context.Context, extraWhere string, args []any, limit int) ([]domain.StrmRecord, error) {
	if limit <= 0 || limit > 200 {
		limit = 20
	}
	queryArgs := make([]any, 0, len(args)+1)
	queryArgs = append(queryArgs, args...)
	queryArgs = append(queryArgs, limit)
	q := `
		SELECT id, strm_path, media_rel_path, storage_slug, remote_file_id, pick_code,
		       share_code, share_receive_code, cloud_path, file_size, sha1, source,
		       transfer_id, cloud_uploaded, play_ok_count, play_fail_count, last_play_at, updated_at
		FROM strm_record
		WHERE mediainfo_status = 'pending'
		  AND media_rel_path != ''
		  AND (pick_code != '' OR remote_file_id != '')
		  ` + extraWhere + `
		ORDER BY updated_at DESC
		LIMIT ?
	`
	rows, err := d.Query(ctx, q, queryArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.StrmRecord, 0, limit)
	for rows.Next() {
		r, serr := scanStrmRecord(rows)
		if serr != nil {
			return nil, serr
		}
		if r != nil {
			out = append(out, *r)
		}
	}
	return out, rows.Err()
}

// LoadAllStrmRecords 一次性批量加载全部 STRM 记录（已由分批轻量查询 LookupStrmAuditBatch 替代，保留兼容）。
func (d *DB) LoadAllStrmRecords(ctx context.Context) ([]domain.StrmRecord, error) {
	rows, err := d.Query(ctx, `SELECT `+strmRecordCols+` FROM strm_record`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]domain.StrmRecord, 0, 1024)
	for rows.Next() {
		r, serr := scanStrmRecord(rows)
		if serr != nil {
			return nil, serr
		}
		if r != nil {
			out = append(out, *r)
		}
	}
	return out, rows.Err()
}

// LookupStrmAuditBatch 按 strm_path 列表分片批量查询审计所需的最小投影字段，避免全量预加载放大内存分配。
func (d *DB) LookupStrmAuditBatch(ctx context.Context, strmPaths []string) (map[string]domain.StrmAuditEntry, error) {
	out := make(map[string]domain.StrmAuditEntry, len(strmPaths))
	if len(strmPaths) == 0 {
		return out, nil
	}
	const chunkSize = 500
	seen := make(map[string]struct{}, len(strmPaths))
	unique := make([]string, 0, len(strmPaths))
	for _, p := range strmPaths {
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		unique = append(unique, p)
	}
	for start := 0; start < len(unique); start += chunkSize {
		end := start + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, p := range chunk {
			placeholders[i] = "?"
			args[i] = p
		}
		q := `SELECT strm_path, storage_slug, remote_file_id, pick_code, share_code, cloud_path FROM strm_record WHERE strm_path IN (` + strings.Join(placeholders, ",") + `)`
		rows, err := d.Query(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var e domain.StrmAuditEntry
			var remoteID, pickCode, shareCode sql.NullString
			if serr := rows.Scan(&e.StrmPath, &e.StorageSlug, &remoteID, &pickCode, &shareCode, &e.CloudPath); serr != nil {
				rows.Close()
				return nil, serr
			}
			e.RemoteFileID = remoteID.String
			e.PickCode = pickCode.String
			e.ShareCode = shareCode.String
			out[e.StrmPath] = e
		}
		if rerr := rows.Err(); rerr != nil {
			rows.Close()
			return nil, rerr
		}
		rows.Close()
	}
	return out, nil
}

// CloudFileCacheAuditNode 是 STRM 审计按批次查询 cloud_file_cache 返回的最小节点投影，
// 同时携带 remote_file_id、pick_code 与 cloud_path，供核验共享 remote_file_id 是否已迁至新路径。
type CloudFileCacheAuditNode struct {
	RemoteFileID string
	PickCode     string
	CloudPath    string
}

// LookupCloudFileCacheBatch 按存储标识与当前批次涉及的 remote_file_id / cloud_path 分批查询最小字段，
// 避免全量加载十万级 cloud_file_cache 建大 map，同时补查 cloud_path 以识别路径漂移死链。
func (d *DB) LookupCloudFileCacheBatch(ctx context.Context, storageSlug string, remoteFileIDs, cloudPaths []string) (byID map[string]CloudFileCacheAuditNode, byPath map[string]CloudFileCacheAuditNode, err error) {
	slug := normalizeStorageSlug(storageSlug)
	if slug == "" || (len(remoteFileIDs) == 0 && len(cloudPaths) == 0) {
		return map[string]CloudFileCacheAuditNode{}, map[string]CloudFileCacheAuditNode{}, nil
	}
	byID, err = d.lookupCloudFileCacheColBatch(ctx, slug, "remote_file_id", remoteFileIDs)
	if err != nil {
		return nil, nil, err
	}
	byPath, err = d.lookupCloudFileCacheColBatch(ctx, slug, "cloud_path", cloudPaths)
	if err != nil {
		return nil, nil, err
	}
	return byID, byPath, nil
}

func (d *DB) lookupCloudFileCacheColBatch(ctx context.Context, slug, keyCol string, values []string) (map[string]CloudFileCacheAuditNode, error) {
	out := make(map[string]CloudFileCacheAuditNode)
	if len(values) == 0 {
		return out, nil
	}
	const chunkSize = 500
	seen := make(map[string]struct{}, len(values))
	unique := make([]string, 0, len(values))
	for _, v := range values {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		unique = append(unique, v)
	}
	for start := 0; start < len(unique); start += chunkSize {
		end := start + chunkSize
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, 0, 2+len(chunk))
		args = append(args, slug, false)
		for i, v := range chunk {
			placeholders[i] = "?"
			args = append(args, v)
		}
		q := `SELECT ` + keyCol + `, remote_file_id, pick_code, cloud_path FROM cloud_file_cache WHERE storage_slug = ? AND is_dir = ? AND ` + keyCol + ` IN (` + strings.Join(placeholders, ",") + `)`
		rows, err := d.Query(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var key string
			var fid, pc, cp sql.NullString
			if serr := rows.Scan(&key, &fid, &pc, &cp); serr != nil {
				rows.Close()
				return nil, serr
			}
			if key != "" {
				out[key] = CloudFileCacheAuditNode{
					RemoteFileID: fid.String,
					PickCode:     pc.String,
					CloudPath:    cp.String,
				}
			}
		}
		if rerr := rows.Err(); rerr != nil {
			rows.Close()
			return nil, rerr
		}
		rows.Close()
	}
	return out, nil
}

// LoadAllCloudFileCache 一次性批量加载指定存储（传空字符串表示全部云盘）全部非目录云盘文件缓存（供全盘审计内存 Map 比对）。
func (d *DB) LoadAllCloudFileCache(ctx context.Context, storageSlug string) ([]CloudFileCacheRecord, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if normSlug := normalizeStorageSlug(storageSlug); normSlug == "" {
		rows, err = d.Query(ctx, `
			SELECT `+cloudFileCacheCols+`
			FROM cloud_file_cache
			WHERE is_dir = ?
		`, false)
	} else {
		rows, err = d.Query(ctx, `
			SELECT `+cloudFileCacheCols+`
			FROM cloud_file_cache
			WHERE storage_slug = ? AND is_dir = ?
		`, normSlug, false)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]CloudFileCacheRecord, 0, 1024)
	for rows.Next() {
		c, serr := scanCloudFileCache(rows)
		if serr != nil {
			return nil, serr
		}
		if c != nil {
			out = append(out, *c)
		}
	}
	return out, rows.Err()
}

// StrmMediaInfoStatusDetail 描述单条 STRM 关联 MediaInfo 的合并状态与最近一次探测错误。
type StrmMediaInfoStatusDetail struct {
	Status    string
	LastError string
}

func mediaInfoStatusPriority(status string) int {
	switch status {
	case "ready":
		return 3
	case "pending":
		return 2
	case "":
		return 0
	default:
		return 1
	}
}

// ListStrmMediaInfoStatusDetailMap 批量查询一组 media_rel_path 的 MediaInfo 合并状态与错误详情（按 ready > pending > failed 优先级收敛，避免旧 key 覆写新 ready 状态）。
func (d *DB) ListStrmMediaInfoStatusDetailMap(ctx context.Context, relPaths []string) (map[string]StrmMediaInfoStatusDetail, error) {
	out := make(map[string]StrmMediaInfoStatusDetail, len(relPaths))
	if len(relPaths) == 0 {
		return out, nil
	}
	unique := make([]any, 0, len(relPaths))
	placeholders := make([]string, 0, len(relPaths))
	seen := make(map[string]bool, len(relPaths))
	for _, rp := range relPaths {
		if rp == "" || seen[rp] {
			continue
		}
		seen[rp] = true
		unique = append(unique, rp)
		placeholders = append(placeholders, "?")
	}
	if len(unique) == 0 {
		return out, nil
	}
	q := `SELECT storage_slug, media_rel_path, pick_code, probe_status, last_error FROM strm_mediainfo_cache WHERE media_rel_path IN (` + strings.Join(placeholders, ",") + `)`
	rows, err := d.Query(ctx, q, unique...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var slug, rp, pickCode, st string
		var lastErr sql.NullString
		if err := rows.Scan(&slug, &rp, &pickCode, &st, &lastErr); err != nil || rp == "" {
			continue
		}
		// 同时写入带 pick_code 的精确键，供 STRM 列表按版本精确匹配，防止洗版后旧缓存状态串轨。
		keys := []string{slug + "\x00" + rp + "\x00" + strings.TrimSpace(pickCode), slug + "\x00" + rp, rp}
		for _, key := range keys {
			cur, exists := out[key]
			newPrio := mediaInfoStatusPriority(st)
			curPrio := mediaInfoStatusPriority(cur.Status)
			if !exists || newPrio > curPrio || (newPrio == curPrio && cur.LastError == "" && strings.TrimSpace(lastErr.String) != "") {
				errText := strings.TrimSpace(lastErr.String)
				if st == "ready" {
					errText = ""
				}
				out[key] = StrmMediaInfoStatusDetail{Status: st, LastError: errText}
			}
		}
	}
	return out, rows.Err()
}

// ListStrmMediaInfoStatusMap 批量查询一组 media_rel_path 对应的 MediaInfo 探测状态（ready|pending|failed）。
func (d *DB) ListStrmMediaInfoStatusMap(ctx context.Context, relPaths []string) (map[string]string, error) {
	details, err := d.ListStrmMediaInfoStatusDetailMap(ctx, relPaths)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(relPaths))
	for _, rp := range relPaths {
		if rp == "" {
			continue
		}
		if d, ok := details[rp]; ok && d.Status != "" {
			out[rp] = d.Status
		}
	}
	return out, nil
}

// Cloud115UploadCacheRow 对应 cloud115_upload_cache 表的单条持久化记录。
type Cloud115UploadCacheRow struct {
	Key         string
	GroupName   string
	Payload     string
	ExpiresAtMS int64
}

// ListCloud115UploadCache 读取 cloud115_upload_cache 中全部记录（供启动恢复内存缓存）。
func (d *DB) ListCloud115UploadCache(ctx context.Context) ([]Cloud115UploadCacheRow, error) {
	rows, err := d.Query(ctx, `SELECT cache_key, group_name, payload, expires_at_ms FROM cloud115_upload_cache`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Cloud115UploadCacheRow, 0, 32)
	for rows.Next() {
		var r Cloud115UploadCacheRow
		if serr := rows.Scan(&r.Key, &r.GroupName, &r.Payload, &r.ExpiresAtMS); serr != nil {
			return nil, serr
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpsertCloud115UploadCache 单行原子写入/更新 115 上传缓存条目（不触碰 systemconfig 快照缓存）。
func (d *DB) UpsertCloud115UploadCache(ctx context.Context, row Cloud115UploadCacheRow) error {
	_, err := d.Exec(ctx, `
		INSERT INTO cloud115_upload_cache (cache_key, group_name, payload, expires_at_ms, updated_at)
		VALUES (?, ?, ?, ?, CURRENT_TIMESTAMP)
		ON CONFLICT(cache_key) DO UPDATE SET
			group_name = excluded.group_name,
			payload = excluded.payload,
			expires_at_ms = excluded.expires_at_ms,
			updated_at = CURRENT_TIMESTAMP
	`, row.Key, row.GroupName, row.Payload, row.ExpiresAtMS)
	return err
}

// DeleteCloud115UploadCache 删除单条 115 上传缓存记录。
func (d *DB) DeleteCloud115UploadCache(ctx context.Context, key string) error {
	_, err := d.Exec(ctx, `DELETE FROM cloud115_upload_cache WHERE cache_key = ?`, key)
	return err
}

// DeleteCloud115UploadCacheByGroup 按分组批量删除 115 上传缓存（如清理全部 hash 分组同时保留 resume 分组）。
func (d *DB) DeleteCloud115UploadCacheByGroup(ctx context.Context, groupName string) error {
	_, err := d.Exec(ctx, `DELETE FROM cloud115_upload_cache WHERE group_name = ?`, groupName)
	return err
}

// PurgeExpiredCloud115UploadCache 删除所有早于 nowMS 的过期记录。
func (d *DB) PurgeExpiredCloud115UploadCache(ctx context.Context, nowMS int64) (int64, error) {
	res, err := d.Exec(ctx, `DELETE FROM cloud115_upload_cache WHERE expires_at_ms > 0 AND expires_at_ms <= ?`, nowMS)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

var _ domain.StrmMetaStore = (*DB)(nil)
