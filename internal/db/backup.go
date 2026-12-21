package db

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const preNeoGoBackupInfix = ".pre_neo_go."

// needsLegacyMigrationBackup 判断当前 SQLite 是否为尚未完成增量列迁移的存量库，若是则在建表前执行在线备份。
func (d *DB) needsLegacyMigrationBackup(ctx context.Context) (bool, error) {
	if d.Dialect != DialectSQLite || d.SQLitePath == "" || d.SQLitePath == ":memory:" {
		return false, nil
	}
	tables, err := d.listSQLiteTables(ctx)
	if err != nil {
		return false, err
	}
	if len(tables) == 0 {
		return false, nil
	}
	hasLegacy := tables["user"] || tables["systemconfig"] || tables["subscribe"] || tables["transferhistory"]
	if !hasLegacy {
		return false, nil
	}
	if !tables["downloadhistory"] {
		return true, nil
	}
	rows, err := d.WritePool.QueryContext(ctx, `PRAGMA table_info(downloadhistory)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, pk int
		var name, colType string
		var dflt any
		if serr := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); serr != nil {
			return false, serr
		}
		if strings.EqualFold(name, "torrent_publish_date") {
			return false, nil
		}
	}
	return true, rows.Err()
}

func (d *DB) listSQLiteTables(ctx context.Context) (map[string]bool, error) {
	rows, err := d.WritePool.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[strings.ToLower(name)] = true
	}
	return out, rows.Err()
}

// BackupSQLiteOnline 使用 SQLite VACUUM INTO 生成事务一致性在线快照：
// 目标路径格式：<SQLitePath>.pre_neo_go.<YYYYMMDD_HHMMSS[.nnn]>.bak
// 并滚动仅保留最近 keep 份（默认 3 份）防撑爆 /config 目录。
func (d *DB) BackupSQLiteOnline(ctx context.Context, keep int) (string, error) {
	if d.Dialect != DialectSQLite || d.SQLitePath == "" || d.SQLitePath == ":memory:" {
		return "", nil
	}
	if keep <= 0 {
		keep = 3
	}

	ts := time.Now().UTC().Format("20060102_150405")
	bakPath := fmt.Sprintf("%s%s%s.bak", d.SQLitePath, preNeoGoBackupInfix, ts)
	// 若同秒连续触发备份，追加纳秒尾缀避免 VACUUM INTO 报目标文件已存在
	if _, err := os.Stat(bakPath); err == nil {
		ts = time.Now().UTC().Format("20060102_150405.000000000")
		bakPath = fmt.Sprintf("%s%s%s.bak", d.SQLitePath, preNeoGoBackupInfix, ts)
	}

	// 使用 SQLite 原生 VACUUM INTO 完成热一致性快照（含所有已提交 WAL 事务）
	escaped := strings.ReplaceAll(filepath.ToSlash(bakPath), "'", "''")
	if _, err := d.WritePool.ExecContext(ctx, "VACUUM INTO '"+escaped+"'"); err != nil {
		_ = os.Remove(bakPath)
		return "", fmt.Errorf("VACUUM INTO 备份失败: %w", err)
	}

	if err := pruneOldBackups(d.SQLitePath, keep); err != nil {
		// 裁剪旧备份失败不影响本次备份成功结果
		return bakPath, nil
	}
	return bakPath, nil
}

// pruneOldBackups 按修改时间/文件名倒序保留最近 keep 份 .pre_neo_go.*.bak 快照。
func pruneOldBackups(sqlitePath string, keep int) error {
	dir := filepath.Dir(sqlitePath)
	base := filepath.Base(sqlitePath)
	prefix := base + preNeoGoBackupInfix

	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	type bakItem struct {
		path    string
		name    string
		modTime time.Time
	}
	var backups []bakItem
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, prefix) && strings.HasSuffix(name, ".bak") {
			info, err := entry.Info()
			if err != nil {
				continue
			}
			backups = append(backups, bakItem{
				path:    filepath.Join(dir, name),
				name:    name,
				modTime: info.ModTime(),
			})
		}
	}
	if len(backups) <= keep {
		return nil
	}
	sort.Slice(backups, func(i, j int) bool {
		if !backups[i].modTime.Equal(backups[j].modTime) {
			return backups[i].modTime.After(backups[j].modTime)
		}
		return backups[i].name > backups[j].name
	})
	for _, stale := range backups[keep:] {
		_ = os.Remove(stale.path)
	}
	return nil
}
