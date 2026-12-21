package db

import (
	"context"
	"database/sql"
	"strings"
)

// TransferLibraryFileRecord 表示插件只读媒体库聚合所需的已成功整理文件投影。
type TransferLibraryFileRecord struct {
	ID          int64
	Dest        string
	DestStorage string
	Type        string
	Category    string
	Title       string
	Year        string
	TMDBID      int
	IMDBID      string
	Seasons     string
	Episodes    string
	Image       string
	Date        string
	Size        int64
}

// ListSuccessfulTransferLibraryFiles 只读查询已成功入库的 transferhistory 记录，供插件媒体库聚合使用。
func (d *DB) ListSuccessfulTransferLibraryFiles(ctx context.Context, limit int) ([]TransferLibraryFileRecord, error) {
	if d == nil {
		return []TransferLibraryFileRecord{}, nil
	}
	if limit <= 0 || limit > defaultLibraryCandidateLimit {
		limit = defaultLibraryCandidateLimit
	}
	rows, err := d.Query(ctx, `
		SELECT id,
		       src_fileitem,
		       COALESCE(dest, ''),
		       COALESCE(dest_storage, ''),
		       dest_fileitem,
		       COALESCE(type, ''),
		       COALESCE(category, ''),
		       COALESCE(title, ''),
		       COALESCE(year, ''),
		       COALESCE(tmdbid, 0),
		       COALESCE(imdbid, ''),
		       COALESCE(seasons, ''),
		       COALESCE(episodes, ''),
		       COALESCE(image, ''),
		       COALESCE(date, '')
		FROM transferhistory
		WHERE status = ?
		ORDER BY COALESCE(date, '') DESC, id DESC
		LIMIT ?
	`, true, limit)
	if err != nil {
		return nil, err
	}

	out := make([]TransferLibraryFileRecord, 0, 128)
	for rows.Next() {
		var (
			rec         TransferLibraryFileRecord
			srcItemRaw  sql.NullString
			destItemRaw sql.NullString
		)
		if serr := rows.Scan(
			&rec.ID,
			&srcItemRaw,
			&rec.Dest,
			&rec.DestStorage,
			&destItemRaw,
			&rec.Type,
			&rec.Category,
			&rec.Title,
			&rec.Year,
			&rec.TMDBID,
			&rec.IMDBID,
			&rec.Seasons,
			&rec.Episodes,
			&rec.Image,
			&rec.Date,
		); serr != nil {
			continue
		}
		rec.Dest = strings.TrimSpace(rec.Dest)
		rec.Title = strings.TrimSpace(rec.Title)
		if rec.Dest == "" || rec.Title == "" {
			continue
		}
		rec.DestStorage = strings.TrimSpace(rec.DestStorage)
		rec.Type = strings.TrimSpace(rec.Type)
		rec.Category = strings.TrimSpace(rec.Category)
		rec.Year = strings.TrimSpace(rec.Year)
		rec.IMDBID = strings.TrimSpace(rec.IMDBID)
		rec.Seasons = strings.TrimSpace(rec.Seasons)
		rec.Episodes = strings.TrimSpace(rec.Episodes)
		rec.Image = strings.TrimSpace(rec.Image)
		rec.Date = strings.TrimSpace(rec.Date)

		srcItem := decodeJSONValue(srcItemRaw)
		destItem := decodeJSONValue(destItemRaw)
		rec.Size = extractSizeFromFileItem(destItem)
		if rec.Size <= 0 {
			rec.Size = extractSizeFromFileItem(srcItem)
		}
		out = append(out, rec)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return nil, rowsErr
	}
	return out, nil
}

// MediaServerItemExists 只读检查指定媒体服务器条目是否已存在于宿主 mediaserveritem 表中（用于封面代理目标合法性核验）。
func (d *DB) MediaServerItemExists(ctx context.Context, server, itemID string) (bool, error) {
	if d == nil {
		return false, nil
	}
	srv := strings.TrimSpace(server)
	iid := strings.TrimSpace(itemID)
	if iid == "" {
		return false, nil
	}
	var count int
	var err error
	if srv != "" {
		err = d.QueryRow(ctx, `SELECT COUNT(*) FROM mediaserveritem WHERE server = ? AND item_id = ?`, srv, iid).Scan(&count)
	} else {
		err = d.QueryRow(ctx, `SELECT COUNT(*) FROM mediaserveritem WHERE item_id = ?`, iid).Scan(&count)
	}
	if err != nil {
		return false, err
	}
	return count > 0, nil
}
