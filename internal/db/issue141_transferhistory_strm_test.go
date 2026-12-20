package db_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue141_ClearTransferHistoryUnbindsStrmAndPreventsIDReuse(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue141_clear.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer d.Close()

	// 1. 写入两条整理历史 A1、A2 及关联 strm_record
	res1, err := d.Exec(ctx,
		`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, year, tmdbid, status, date)
		 VALUES (?, 'local', ?, 'u115', 'upload_115', '电影', 'Alpha', '2025', 910001, ?, '2026-12-18 10:00:00')`,
		"/downloads/Alpha.2025.mkv", "/cloud/movies/Alpha (2025)/Alpha (2025).mkv", true,
	)
	if err != nil {
		t.Fatalf("写入历史 A1 失败: %v", err)
	}
	id1, _ := res1.LastInsertId()

	res2, err := d.Exec(ctx,
		`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, year, tmdbid, status, date)
		 VALUES (?, 'local', ?, 'u115', 'upload_115', '电影', 'Beta', '2025', 910002, ?, '2026-12-18 10:05:00')`,
		"/downloads/Beta.2025.mkv", "/cloud/movies/Beta (2025)/Beta (2025).mkv", true,
	)
	if err != nil {
		t.Fatalf("写入历史 A2 失败: %v", err)
	}
	id2, _ := res2.LastInsertId()

	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm/movies/Alpha (2025)/Alpha (2025).strm",
		MediaRelPath:  "movies/Alpha (2025)/Alpha (2025).mkv",
		StorageSlug:   "u115",
		RemoteFileID:  "fid_alpha_1",
		CloudPath:     "/cloud/movies/Alpha (2025)/Alpha (2025).mkv",
		FileSize:      1024000,
		TransferID:    &id1,
		CloudUploaded: true,
	}); err != nil {
		t.Fatalf("写入 strm_record A1 失败: %v", err)
	}
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:      "/strm/movies/Beta (2025)/Beta (2025).strm",
		MediaRelPath:  "movies/Beta (2025)/Beta (2025).mkv",
		StorageSlug:   "u115",
		RemoteFileID:  "fid_beta_2",
		CloudPath:     "/cloud/movies/Beta (2025)/Beta (2025).mkv",
		FileSize:      2048000,
		TransferID:    &id2,
		CloudUploaded: true,
	}); err != nil {
		t.Fatalf("写入 strm_record A2 失败: %v", err)
	}

	// 2. 执行清空全部整理历史
	deleted, err := d.ClearTransferHistory(ctx)
	if err != nil || deleted != 2 {
		t.Fatalf("ClearTransferHistory 期望删除 2 条，实际 deleted=%d err=%v", deleted, err)
	}

	// 3. 验证 strm_record 本体保留但 transfer_id 均已解绑置 NULL
	cnt, err := d.CountStrmRecords(ctx)
	if err != nil || cnt != 2 {
		t.Fatalf("清空历史严禁误删 strm_record 本体，期望 2 条，实际 cnt=%d err=%v", cnt, err)
	}
	for _, sp := range []string{
		"/strm/movies/Alpha (2025)/Alpha (2025).strm",
		"/strm/movies/Beta (2025)/Beta (2025).strm",
	} {
		rec, err := d.GetStrmByPath(ctx, sp)
		if err != nil || rec == nil {
			t.Fatalf("strm_record %s 应保留: rec=%+v err=%v", sp, rec, err)
		}
		if rec.TransferID != nil {
			t.Fatalf("strm_record %s 的 transfer_id 应已解绑为 nil，实际=%d", sp, *rec.TransferID)
		}
	}

	// 4. 清空后重新插入新整理历史 C，验证新 ID 严格单调递增不复用旧 ID，且查询不串号、不重复
	res3, err := d.Exec(ctx,
		`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, year, tmdbid, status, date)
		 VALUES (?, 'local', ?, 'local', 'link', '电影', 'Gamma', '2026', 910003, ?, '2026-12-18 11:00:00')`,
		"/downloads/Gamma.2026.mkv", "/local/movies/Gamma (2026)/Gamma (2026).mkv", true,
	)
	if err != nil {
		t.Fatalf("写入新历史 Gamma 失败: %v", err)
	}
	id3, _ := res3.LastInsertId()
	if id3 <= id2 {
		t.Fatalf("清空全表后新插入 ID 严禁复用旧 ID: old_max=%d new_id=%d", id2, id3)
	}

	list, total, err := d.ListTransferHistory(ctx, "", nil, 1, 20)
	if err != nil {
		t.Fatalf("ListTransferHistory 失败: %v", err)
	}
	if total != 1 || len(list) != 1 {
		t.Fatalf("清空后插入 1 条新历史应返回 1 条无重复，实际 total=%d len=%d", total, len(list))
	}
	if list[0].ID != id3 || list[0].Title != "Gamma" || list[0].CloudPath != "" || list[0].StrmPath != "" || list[0].CloudUploaded {
		t.Fatalf("新记录不应串号挂出旧 STRM 路径: %+v", list[0])
	}
}

func TestIssue141_SingleBatchAndPurgeDeleteUnbindOnlyTargetStrm(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue141_partial_del.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	insertPair := func(title, date string) (int64, string) {
		t.Helper()
		cloudPath := "/cloud/movies/" + title + " (2025)/" + title + ".mkv"
		strmPath := "/strm/movies/" + title + " (2025)/" + title + ".strm"
		res, err := d.Exec(ctx,
			`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, status, date)
			 VALUES (?, 'local', ?, 'u115', 'upload_115', '电影', ?, ?, ?)`,
			"/downloads/"+title+".mkv", cloudPath, title, true, date,
		)
		if err != nil {
			t.Fatalf("插入历史 %s 失败: %v", title, err)
		}
		id, _ := res.LastInsertId()
		if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
			StrmPath:      strmPath,
			MediaRelPath:  "movies/" + title + " (2025)/" + title + ".mkv",
			StorageSlug:   "u115",
			CloudPath:     cloudPath,
			TransferID:    &id,
			CloudUploaded: true,
		}); err != nil {
			t.Fatalf("插入 strm %s 失败: %v", title, err)
		}
		return id, strmPath
	}

	id1, sp1 := insertPair("One", "2026-12-10 10:00:00")
	id2, sp2 := insertPair("Two", "2026-12-11 10:00:00")
	id3, sp3 := insertPair("Three", "2026-12-12 10:00:00")
	id4, sp4 := insertPair("Four", "2026-01-01 10:00:00")

	// 1. 单条删除 id1
	ok, err := d.DeleteTransferHistoryChecked(ctx, id1)
	if err != nil || !ok {
		t.Fatalf("单条删除 id1 失败: ok=%v err=%v", ok, err)
	}
	r1, _ := d.GetStrmByPath(ctx, sp1)
	r2, _ := d.GetStrmByPath(ctx, sp2)
	if r1 == nil || r1.TransferID != nil {
		t.Fatalf("单删 id1 后 sp1 应保留且 transfer_id=nil，实际=%+v", r1)
	}
	if r2 == nil || r2.TransferID == nil || *r2.TransferID != id2 {
		t.Fatalf("单删 id1 不应影响 sp2，实际=%+v", r2)
	}

	// 2. 批量删除 id2, id3
	batchDel, err := d.DeleteTransferHistories(ctx, []int64{id2, id3, id2})
	if err != nil || batchDel != 2 {
		t.Fatalf("批量删除期望 2 条，实际 deleted=%d err=%v", batchDel, err)
	}
	for _, sp := range []string{sp2, sp3} {
		rec, _ := d.GetStrmByPath(ctx, sp)
		if rec == nil || rec.TransferID != nil {
			t.Fatalf("批删后 %s 应保留且 transfer_id=nil，实际=%+v", sp, rec)
		}
	}
	r4, _ := d.GetStrmByPath(ctx, sp4)
	if r4 == nil || r4.TransferID == nil || *r4.TransferID != id4 {
		t.Fatalf("批删不应影响未选中的 sp4，实际=%+v", r4)
	}

	// 3. 按日期过期清理删除 id4
	purged, err := d.PurgeTransferHistoryBefore(ctx, "2026-06-01 00:00:00")
	if err != nil || purged != 1 {
		t.Fatalf("过期清理期望删除 1 条，实际 purged=%d err=%v", purged, err)
	}
	r4After, _ := d.GetStrmByPath(ctx, sp4)
	if r4After == nil || r4After.TransferID != nil {
		t.Fatalf("过期清理后 sp4 应保留且 transfer_id=nil，实际=%+v", r4After)
	}
	cnt, _ := d.CountStrmRecords(ctx)
	if cnt != 4 {
		t.Fatalf("全部 4 条 strm_record 本体均应保留，实际=%d", cnt)
	}
}

func TestIssue141_LegacyNonAutoIncSchemaMigrationAndOrphanHeal(t *testing.T) {
	ctx := context.Background()

	t.Run("GoLegacyClearedTableWithOrphanStrmHighWater", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "legacy_go_cleared.db")
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		// 构造旧版无 AUTOINCREMENT 的 transferhistory（已清空全表）+ 残留 transfer_id=1220 的 strm_record
		stmts := []string{
			`CREATE TABLE transferhistory (
				id INTEGER PRIMARY KEY,
				src VARCHAR,
				src_storage VARCHAR,
				src_fileitem TEXT,
				dest VARCHAR,
				dest_storage VARCHAR,
				dest_fileitem TEXT,
				mode VARCHAR,
				type VARCHAR,
				category VARCHAR,
				title VARCHAR,
				year VARCHAR,
				tmdbid INTEGER,
				imdbid VARCHAR,
				tvdbid INTEGER,
				doubanid VARCHAR,
				bangumiid INTEGER,
				anilistid INTEGER,
				media_source VARCHAR,
				media_id VARCHAR,
				seasons VARCHAR,
				episodes VARCHAR,
				image VARCHAR,
				downloader VARCHAR,
				download_hash VARCHAR,
				status BOOLEAN DEFAULT 1,
				errmsg VARCHAR,
				date VARCHAR,
				files TEXT,
				episode_group VARCHAR
			)`,
			`CREATE INDEX ix_transferhistory_src ON transferhistory (src)`,
			`CREATE TABLE strm_record (
				id INTEGER PRIMARY KEY,
				strm_path TEXT NOT NULL UNIQUE,
				media_rel_path TEXT NOT NULL,
				storage_slug TEXT NOT NULL DEFAULT 'u115',
				remote_file_id TEXT DEFAULT '',
				pick_code TEXT DEFAULT '',
				share_code TEXT DEFAULT '',
				share_receive_code TEXT DEFAULT '',
				cloud_path TEXT NOT NULL,
				file_size INTEGER DEFAULT 0,
				sha1 TEXT DEFAULT '',
				source TEXT NOT NULL DEFAULT 'organize',
				transfer_id INTEGER,
				cloud_uploaded BOOLEAN NOT NULL DEFAULT 0,
				play_ok_count INTEGER NOT NULL DEFAULT 0,
				play_fail_count INTEGER NOT NULL DEFAULT 0,
				last_play_at TIMESTAMP,
				updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
			)`,
			`INSERT INTO strm_record (strm_path, media_rel_path, storage_slug, cloud_path, transfer_id, cloud_uploaded)
			 VALUES ('/strm/movies/OldShow (2024)/OldShow.strm', 'movies/OldShow (2024)/OldShow.mkv', 'u115', '/cloud/movies/OldShow (2024)/OldShow.mkv', 1220, 1)`,
		}
		for _, s := range stmts {
			if _, err := raw.Exec(s); err != nil {
				_ = raw.Close()
				t.Fatalf("准备旧库失败: %v\nSQL: %s", err, s)
			}
		}
		_ = raw.Close()

		// 使用 db.Open 触发 Migrate 自动升级与自愈
		d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
		if err != nil {
			t.Fatalf("Migrate 升级旧库失败: %v", err)
		}
		defer d.Close()

		// 1. 确认已升级为 AUTOINCREMENT 且索引完整
		var ddl string
		if err := d.QueryRow(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name='transferhistory'`).Scan(&ddl); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.ToUpper(ddl), "AUTOINCREMENT") {
			t.Fatalf("存量表应已升级为 AUTOINCREMENT，实际 DDL=%s", ddl)
		}
		var idxCnt int
		if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND tbl_name='transferhistory' AND name='ix_transferhistory_src'`).Scan(&idxCnt); err != nil || idxCnt != 1 {
			t.Fatalf("原有索引 ix_transferhistory_src 必须保留: cnt=%d err=%v", idxCnt, err)
		}

		// 2. 确认悬空孤儿 strm_record.transfer_id 已自愈置 NULL（记录本体保留）
		oldRec, err := d.GetStrmByPath(ctx, "/strm/movies/OldShow (2024)/OldShow.strm")
		if err != nil || oldRec == nil {
			t.Fatalf("旧 strm_record 本体应保留: rec=%+v err=%v", oldRec, err)
		}
		if oldRec.TransferID != nil {
			t.Fatalf("悬空孤儿 transfer_id=1220 应在 Migrate 时置 NULL，实际=%d", *oldRec.TransferID)
		}

		// 3. 新插入记录必须跳过 1..1220（从 >=1221 开始）
		res, err := d.Exec(ctx,
			`INSERT INTO transferhistory (src, dest, dest_storage, type, title, status, date) VALUES (?, ?, 'u115', '电影', 'FreshFilm', ?, '2026-12-19 10:00:00')`,
			"/downloads/FreshFilm.mkv", "/cloud/movies/FreshFilm (2026)/FreshFilm.mkv", true,
		)
		if err != nil {
			t.Fatalf("升级后插入新历史失败: %v", err)
		}
		newID, _ := res.LastInsertId()
		if newID <= 1220 {
			t.Fatalf("升级后新插入 ID 应跳过历史高水位 1220，实际 newID=%d", newID)
		}
	})

	t.Run("PythonSQLAlchemyTableLevelPrimaryKeyUpgrade", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "legacy_py_sqlalchemy.db")
		raw, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		// 构造 Python SQLAlchemy 风格的表级 PRIMARY KEY (id) 及存量数据
		stmts := []string{
			`CREATE TABLE transferhistory (
				id INTEGER NOT NULL,
				src VARCHAR,
				src_storage VARCHAR,
				src_fileitem TEXT,
				dest VARCHAR,
				dest_storage VARCHAR,
				dest_fileitem TEXT,
				mode VARCHAR,
				type VARCHAR,
				category VARCHAR,
				title VARCHAR,
				year VARCHAR,
				tmdbid INTEGER,
				imdbid VARCHAR,
				tvdbid INTEGER,
				doubanid VARCHAR,
				bangumiid INTEGER,
				anilistid INTEGER,
				media_source VARCHAR,
				media_id VARCHAR,
				seasons VARCHAR,
				episodes VARCHAR,
				image VARCHAR,
				downloader VARCHAR,
				download_hash VARCHAR,
				status BOOLEAN DEFAULT 1,
				errmsg VARCHAR,
				date VARCHAR,
				files TEXT,
				episode_group VARCHAR,
				PRIMARY KEY (id)
			)`,
			`INSERT INTO transferhistory (id, src, dest, dest_storage, type, title, status, date)
			 VALUES (10, '/downloads/KeepA.mkv', '/cloud/movies/KeepA/KeepA.mkv', 'u115', '电影', 'KeepA', 1, '2026-12-10 10:00:00')`,
			`INSERT INTO transferhistory (id, src, dest, dest_storage, type, title, status, date)
			 VALUES (20, '/downloads/KeepB.mkv', '/cloud/movies/KeepB/KeepB.mkv', 'u115', '电影', 'KeepB', 1, '2026-12-11 10:00:00')`,
			`CREATE TABLE strm_record (
				id INTEGER PRIMARY KEY,
				strm_path TEXT NOT NULL UNIQUE,
				media_rel_path TEXT NOT NULL,
				storage_slug TEXT NOT NULL DEFAULT 'u115',
				remote_file_id TEXT DEFAULT '',
				pick_code TEXT DEFAULT '',
				share_code TEXT DEFAULT '',
				share_receive_code TEXT DEFAULT '',
				cloud_path TEXT NOT NULL,
				file_size INTEGER DEFAULT 0,
				sha1 TEXT DEFAULT '',
				source TEXT NOT NULL DEFAULT 'organize',
				transfer_id INTEGER,
				cloud_uploaded BOOLEAN NOT NULL DEFAULT 0,
				play_ok_count INTEGER NOT NULL DEFAULT 0,
				play_fail_count INTEGER NOT NULL DEFAULT 0,
				last_play_at TIMESTAMP,
				updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
			)`,
			`INSERT INTO strm_record (strm_path, media_rel_path, storage_slug, cloud_path, transfer_id, cloud_uploaded)
			 VALUES ('/strm/movies/KeepB/KeepB.strm', 'movies/KeepB/KeepB.mkv', 'u115', '/cloud/movies/KeepB/KeepB.mkv', 20, 1)`,
			`INSERT INTO strm_record (strm_path, media_rel_path, storage_slug, cloud_path, transfer_id, cloud_uploaded)
			 VALUES ('/strm/movies/Orphan/Orphan.strm', 'movies/Orphan/Orphan.mkv', 'u115', '/cloud/movies/Orphan/Orphan.mkv', 50, 1)`,
		}
		for _, s := range stmts {
			if _, err := raw.Exec(s); err != nil {
				_ = raw.Close()
				t.Fatalf("准备 Python 风格旧库失败: %v", err)
			}
		}
		_ = raw.Close()

		d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
		if err != nil {
			t.Fatalf("Migrate 升级 Python 风格旧库失败: %v", err)
		}
		defer d.Close()

		// 存量行完整保留
		v10, err := d.GetTransferHistoryByID(ctx, 10)
		if err != nil || v10 == nil || v10.Title != "KeepA" {
			t.Fatalf("存量行 id=10 应完整保留: %+v err=%v", v10, err)
		}
		v20, err := d.GetTransferHistoryByID(ctx, 20)
		if err != nil || v20 == nil || v20.Title != "KeepB" || v20.StrmPath != "/strm/movies/KeepB/KeepB.strm" {
			t.Fatalf("存量行 id=20 及其有效 STRM 关联应完整保留: %+v err=%v", v20, err)
		}
		// 悬空 50 已解绑
		orphanRec, _ := d.GetStrmByPath(ctx, "/strm/movies/Orphan/Orphan.strm")
		if orphanRec == nil || orphanRec.TransferID != nil {
			t.Fatalf("悬空 transfer_id=50 应置 NULL: %+v", orphanRec)
		}
		// 清空后再插入新行，ID 必须 >= 51
		if _, err := d.ClearTransferHistory(ctx); err != nil {
			t.Fatal(err)
		}
		res, err := d.Exec(ctx,
			`INSERT INTO transferhistory (src, dest, dest_storage, type, title, status, date) VALUES (?, ?, 'local', '电影', 'AfterClear', ?, '2026-12-19 12:00:00')`,
			"/downloads/AfterClear.mkv", "/local/movies/AfterClear/AfterClear.mkv", true,
		)
		if err != nil {
			t.Fatal(err)
		}
		nextID, _ := res.LastInsertId()
		if nextID <= 50 {
			t.Fatalf("清空后新 ID 应大于历史高水位 50，实际=%d", nextID)
		}
	})
}

func TestIssue141_DirtyCollidingDatabaseNoDuplicatesAndNoCrossTalk(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "issue141_dirty.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// 人工构造升级前已撞车的存量脏库状态：
	// id=1: 新电影 Beta (u115)，同时被 2 条无关旧 strm_record 和 1 条自身正常 strm_record 指向 transfer_id=1
	// id=2: 新本地剧集 ShowTwo/Season 01/01.mkv (local 未上云)，被同季同数字文件名旧剧 OtherShow/Season 01/01.mkv 撞车 transfer_id=2
	// id=3: 整理失败记录（dest 为空），被旧电影 Ghost 撞车 transfer_id=3
	// id=4: 挂载前缀不同但路径后缀一致的合法记录（验证零误杀）
	inserts := []string{
		`INSERT INTO transferhistory (id, src, src_storage, dest, dest_storage, mode, type, title, year, tmdbid, download_hash, status, date)
		 VALUES (1, '/downloads/Beta.mkv', 'local', '/cloud/movies/Beta (2025)/Beta (2025).mkv', 'u115', 'upload_115', '电影', 'Beta', '2025', 920001, 'hash_beta', 1, '2026-12-19 10:00:00')`,
		`INSERT INTO transferhistory (id, src, src_storage, dest, dest_storage, mode, type, title, year, tmdbid, seasons, episodes, download_hash, status, date)
		 VALUES (2, '/downloads/ShowTwo.S01E01.mkv', 'local', '/local/tv/ShowTwo (2025)/Season 01/01.mkv', 'local', 'link', '电视剧', 'ShowTwo', '2025', 920002, 'S01', 'E01', 'hash_showtwo', 1, '2026-12-19 10:05:00')`,
		`INSERT INTO transferhistory (id, src, src_storage, dest, dest_storage, mode, type, title, year, tmdbid, download_hash, status, errmsg, date)
		 VALUES (3, '/downloads/Failed.mkv', 'local', '', 'local', 'move', '电影', 'FailedFilm', '2025', 920003, 'hash_fail', 0, 'recognize failed', '2026-12-19 10:10:00')`,
		`INSERT INTO transferhistory (id, src, src_storage, dest, dest_storage, mode, type, title, year, tmdbid, download_hash, status, date)
		 VALUES (4, '/downloads/MountFilm.mkv', 'local', '/media/link/movies/MountFilm (2025)/MountFilm (2025).mkv', 'local', 'link', '电影', 'MountFilm', '2025', 920004, 'hash_mount', 1, '2026-12-19 10:15:00')`,
	}
	for _, s := range inserts {
		if _, err := d.Exec(ctx, s); err != nil {
			t.Fatalf("构造脏库历史失败: %v", err)
		}
	}

	tid1, tid2, tid3, tid4 := int64(1), int64(2), int64(3), int64(4)
	strmSeeds := []*domain.StrmRecord{
		{
			StrmPath:      "/strm/tv/OldShowOne (2023)/Season 01/OldShowOne - S01E01.strm",
			MediaRelPath:  "tv/OldShowOne (2023)/Season 01/OldShowOne - S01E01.mkv",
			StorageSlug:   "u115",
			CloudPath:     "/cloud/tv/OldShowOne (2023)/Season 01/OldShowOne - S01E01.mkv",
			FileSize:      111111,
			TransferID:    &tid1,
			CloudUploaded: true,
		},
		{
			StrmPath:      "/strm/movies/OldMovieOne (2022)/OldMovieOne.strm",
			MediaRelPath:  "movies/OldMovieOne (2022)/OldMovieOne.mkv",
			StorageSlug:   "u115",
			CloudPath:     "/cloud/movies/OldMovieOne (2022)/OldMovieOne.mkv",
			FileSize:      222222,
			TransferID:    &tid1,
			CloudUploaded: true,
		},
		{
			StrmPath:      "/strm/movies/Beta (2025)/Beta (2025).strm",
			MediaRelPath:  "movies/Beta (2025)/Beta (2025).mkv",
			StorageSlug:   "u115",
			RemoteFileID:  "fid_beta_ok",
			CloudPath:     "/cloud/movies/Beta (2025)/Beta (2025).mkv",
			FileSize:      333333,
			TransferID:    &tid1,
			CloudUploaded: true,
		},
		{
			StrmPath:      "/strm/tv/OtherShow (2024)/Season 01/01.strm",
			MediaRelPath:  "tv/OtherShow (2024)/Season 01/01.mkv",
			StorageSlug:   "u115",
			CloudPath:     "/cloud/tv/OtherShow (2024)/Season 01/01.mkv",
			FileSize:      444444,
			TransferID:    &tid2,
			CloudUploaded: true,
		},
		{
			StrmPath:      "/strm/movies/Ghost (2020)/Ghost.strm",
			MediaRelPath:  "movies/Ghost (2020)/Ghost.mkv",
			StorageSlug:   "u115",
			CloudPath:     "/cloud/movies/Ghost (2020)/Ghost.mkv",
			FileSize:      555555,
			TransferID:    &tid3,
			CloudUploaded: true,
		},
		{
			StrmPath:      "/strm/movies/MountFilm (2025)/MountFilm (2025).strm",
			MediaRelPath:  "movies/MountFilm (2025)/MountFilm (2025).mkv",
			StorageSlug:   "u115",
			CloudPath:     "/115/movies/MountFilm (2025)/MountFilm (2025).mkv",
			FileSize:      666666,
			TransferID:    &tid4,
			CloudUploaded: true,
		},
	}
	for _, rec := range strmSeeds {
		if err := d.UpsertStrmRecord(ctx, rec); err != nil {
			t.Fatalf("写入 strm_record 失败: %v", err)
		}
	}

	// 1. ListTransferHistory：严禁 1:N 重复行，且精准匹配路径一致项、拦截串号脏记录
	list, total, err := d.ListTransferHistory(ctx, "", nil, 1, 50)
	if err != nil {
		t.Fatalf("ListTransferHistory 失败: %v", err)
	}
	if total != 4 || len(list) != 4 {
		t.Fatalf("脏库下 ListTransferHistory 严禁返回重复行，期望 total=4 len=4，实际 total=%d len=%d", total, len(list))
	}
	byID := make(map[int64]db.TransferHistoryView, len(list))
	for _, item := range list {
		byID[item.ID] = item
	}
	if got := byID[1]; got.StrmPath != "/strm/movies/Beta (2025)/Beta (2025).strm" || got.CloudPath != "/cloud/movies/Beta (2025)/Beta (2025).mkv" || !got.CloudUploaded || got.Size != 333333 {
		t.Fatalf("id=1 应精准匹配自身 Beta STRM 并忽略两条旧脏记录，实际=%+v", got)
	}
	if got := byID[2]; got.StrmPath != "" || got.CloudPath != "" || got.CloudUploaded {
		t.Fatalf("id=2 (ShowTwo/Season 01/01.mkv) 严禁串号挂出 OtherShow/Season 01/01.strm，实际=%+v", got)
	}
	if got := byID[3]; got.StrmPath != "" || got.CloudPath != "" || got.CloudUploaded {
		t.Fatalf("id=3 失败空 dest 记录严禁串号挂出 Ghost.strm，实际=%+v", got)
	}
	if got := byID[4]; got.StrmPath != "/strm/movies/MountFilm (2025)/MountFilm (2025).strm" || !got.CloudUploaded {
		t.Fatalf("id=4 不同挂载前缀但相对路径一致的合法记录不应被误杀，实际=%+v", got)
	}

	// 2. GetTransferHistoryByID：逐条校验与列表一致
	v1, err := d.GetTransferHistoryByID(ctx, 1)
	if err != nil || v1 == nil || v1.StrmPath != "/strm/movies/Beta (2025)/Beta (2025).strm" {
		t.Fatalf("GetTransferHistoryByID(1) 异常: %+v err=%v", v1, err)
	}
	v2, err := d.GetTransferHistoryByID(ctx, 2)
	if err != nil || v2 == nil || v2.StrmPath != "" || v2.CloudUploaded {
		t.Fatalf("GetTransferHistoryByID(2) 不应串号: %+v err=%v", v2, err)
	}

	// 3. FindSuccessfulTransferHistoryByMediaEpisode：不重复、不串号
	epHits, err := d.FindSuccessfulTransferHistoryByMediaEpisode(ctx, 920001, "电影", "", "", 10)
	if err != nil || len(epHits) != 1 || epHits[0].StrmPath != "/strm/movies/Beta (2025)/Beta (2025).strm" {
		t.Fatalf("FindSuccessfulTransferHistoryByMediaEpisode(Beta) 异常: %+v err=%v", epHits, err)
	}
	showHits, err := d.FindSuccessfulTransferHistoryByMediaEpisode(ctx, 920002, "电视剧", "S01", "E01", 10)
	if err != nil || len(showHits) != 1 || showHits[0].StrmPath != "" || showHits[0].CloudUploaded {
		t.Fatalf("FindSuccessfulTransferHistoryByMediaEpisode(ShowTwo) 严禁串号: %+v err=%v", showHits, err)
	}

	// 4. ListSafeTransferredItems（SeedCleaner 保种安全锁）：严禁因撞车把纯本地未上云种子误判为已上云
	safeItems, err := d.ListSafeTransferredItems(ctx)
	if err != nil {
		t.Fatalf("ListSafeTransferredItems 失败: %v", err)
	}
	safeByHash := make(map[string]domain.TransferSafetyItem, len(safeItems))
	for _, it := range safeItems {
		safeByHash[it.DownloadHash] = it
	}
	if !safeByHash["hash_beta"].CloudUploaded || safeByHash["hash_beta"].StrmPath != "/strm/movies/Beta (2025)/Beta (2025).strm" {
		t.Fatalf("Beta 应精确判定已上云并关联自身 STRM: %+v", safeByHash["hash_beta"])
	}
	if safeByHash["hash_showtwo"].CloudUploaded || safeByHash["hash_showtwo"].StrmPath != "" {
		t.Fatalf("纯本地未上云 ShowTwo 严禁因 transfer_id 撞车被保种锁误放行: %+v", safeByHash["hash_showtwo"])
	}
	if !safeByHash["hash_mount"].CloudUploaded || safeByHash["hash_mount"].StrmPath != "/strm/movies/MountFilm (2025)/MountFilm (2025).strm" {
		t.Fatalf("合法不同挂载前缀记录 MountFilm 应正常通过保种锁: %+v", safeByHash["hash_mount"])
	}
}
