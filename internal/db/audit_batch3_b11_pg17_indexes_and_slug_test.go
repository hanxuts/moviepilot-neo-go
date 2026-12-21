package db

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestAuditBatch3_B11_PostgresPatternOpsIndexDDLs(t *testing.T) {
	varcharDDLs := postgresPatternOpsIndexDDLs(false)
	if len(varcharDDLs) != 5 {
		t.Fatalf("期望生成 5 条 PG17 前缀模式索引 DDL，实际=%d", len(varcharDDLs))
	}
	wantSubstrings := []string{
		"idx_strm_record_strm_path_pattern ON strm_record (strm_path text_pattern_ops)",
		"idx_strm_record_storage_cloud_path_pattern ON strm_record (storage_slug, cloud_path text_pattern_ops)",
		"idx_strm_record_cloud_path_pattern ON strm_record (cloud_path text_pattern_ops)",
		"idx_cloud_file_cache_storage_cloud_path_pattern ON cloud_file_cache (storage_slug, cloud_path text_pattern_ops)",
		"ix_transferhistory_src_pattern ON transferhistory (src varchar_pattern_ops)",
	}
	joined := strings.Join(varcharDDLs, "\n")
	for _, sub := range wantSubstrings {
		if !strings.Contains(joined, sub) {
			t.Fatalf("PG17 VARCHAR 模式 DDL 缺少预期索引片段 %q:\n%s", sub, joined)
		}
	}
	for _, ddl := range varcharDDLs {
		if !strings.HasPrefix(ddl, "CREATE INDEX IF NOT EXISTS ") {
			t.Fatalf("每条索引 DDL 必须具备幂等 IF NOT EXISTS: %s", ddl)
		}
	}

	textDDLs := postgresPatternOpsIndexDDLs(true)
	if !strings.Contains(strings.Join(textDDLs, "\n"), "ix_transferhistory_src_pattern ON transferhistory (src text_pattern_ops)") {
		t.Fatalf("PG17 TEXT 模式 DDL 应对 transferhistory.src 使用 text_pattern_ops: %v", textDDLs)
	}
}

func TestAuditBatch3_B11_StorageSlugNormalizationMigrationIdempotentAndIndexUsage(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "b11_slug_norm.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// 1. 注入存量脏数据（大小写、首尾空白、空串，以及归一化后会撞 UNIQUE 约束的重复行）
	dirtySQLs := []string{
		`INSERT INTO strm_record (strm_path, media_rel_path, storage_slug, remote_file_id, pick_code, cloud_path, mediainfo_status) VALUES ('/strm/old_dup.strm', 'Movies/Dup.mkv', ' U115 ', 'fid-dup', 'pc-dup', '/media/Dup.mkv', 'pending')`,
		`INSERT INTO strm_record (strm_path, media_rel_path, storage_slug, remote_file_id, pick_code, cloud_path, mediainfo_status) VALUES ('/strm/clean_keep.strm', 'Movies/Dup.mkv', 'u115', 'fid-dup', 'pc-dup', '/media/Dup.mkv', 'pending')`,
		`INSERT INTO strm_record (strm_path, media_rel_path, storage_slug, remote_file_id, pick_code, cloud_path, mediainfo_status) VALUES ('/strm/u139_dirty.strm', 'Movies/Cloud139.mkv', ' U139 ', 'fid-139', '', '/cloud139/Movies/Cloud139.mkv', 'pending')`,
		`INSERT INTO strm_record (strm_path, media_rel_path, storage_slug, remote_file_id, pick_code, cloud_path, mediainfo_status) VALUES ('/strm/blank_slug.strm', 'Movies/Blank.mkv', '   ', 'fid-blank', 'pc-blank', '/media/Blank.mkv', 'pending')`,

		`INSERT INTO strm_mediainfo_cache (storage_slug, media_key, media_rel_path, probe_status) VALUES (' U115 ', 'mk-1', 'Movies/Dup.mkv', 'pending')`,
		`INSERT INTO strm_mediainfo_cache (storage_slug, media_key, media_rel_path, probe_status) VALUES ('u115', 'mk-1', 'Movies/Dup.mkv', 'ready')`,
		`INSERT INTO strm_mediainfo_cache (storage_slug, media_key, media_rel_path, probe_status) VALUES (' U139 ', 'mk-2', 'Movies/Cloud139Cached.mkv', 'ready')`,

		`INSERT INTO cloud_file_cache (storage_slug, remote_file_id, parent_cid, cloud_path, is_dir) VALUES (' U115 ', 'cf-1', '0', '/media/Old.mkv', 0)`,
		`INSERT INTO cloud_file_cache (storage_slug, remote_file_id, parent_cid, cloud_path, is_dir) VALUES ('u115', 'cf-1', '0', '/media/New.mkv', 0)`,
		`INSERT INTO cloud_file_cache (storage_slug, remote_file_id, parent_cid, cloud_path, is_dir) VALUES (' U139 ', 'cf-2', '0', '/cloud139/Movies/A.mkv', 0)`,

		`INSERT INTO offline_task_track (storage_slug, info_hash, name, transfer_state) VALUES (' U115 ', 'abcd1234', 'Old', 'pending')`,
		`INSERT INTO offline_task_track (storage_slug, info_hash, name, transfer_state) VALUES ('u115', 'abcd1234', 'New', 'transferred')`,
		`INSERT INTO offline_task_track (storage_slug, info_hash, name, transfer_state) VALUES (' U139 ', 'efgh5678', 'Task139', 'pending')`,
	}
	for _, q := range dirtySQLs {
		if _, err := d.Exec(ctx, q); err != nil {
			t.Fatalf("注入脏数据失败 (%s): %v", q, err)
		}
	}

	// 2. 连续执行 2 次 Migrate，验证 SQLite 下零报错、零 UNIQUE 冲突、100% 幂等清洗
	for round := 1; round <= 2; round++ {
		if err := d.Migrate(ctx); err != nil {
			t.Fatalf("第 %d 次 Migrate 失败: %v", round, err)
		}
	}

	// 3. 验证 4 张表均已零脏 slug 残留
	for _, tbl := range []string{"strm_record", "strm_mediainfo_cache", "cloud_file_cache", "offline_task_track"} {
		var dirtyCnt int
		if err := d.QueryRow(ctx, `SELECT COUNT(*) FROM `+tbl+` WHERE storage_slug != LOWER(TRIM(storage_slug)) OR TRIM(storage_slug) = ''`).Scan(&dirtyCnt); err != nil {
			t.Fatalf("校验表 %s 脏 slug 失败: %v", tbl, err)
		}
		if dirtyCnt != 0 {
			t.Fatalf("表 %s 仍有 %d 条未规范化 storage_slug", tbl, dirtyCnt)
		}
	}

	// 4. 验证清洗后的存量数据可由去除了 LOWER(TRIM(storage_slug)) 的查询准确命中
	byPrefix, err := d.ListStrmByCloudPathPrefix(ctx, " U139 ", "/cloud139/Movies")
	if err != nil || len(byPrefix) != 1 || byPrefix[0].StorageSlug != "u139" {
		t.Fatalf("ListStrmByCloudPathPrefix 未命中清洗后的存量记录: list=%+v err=%v", byPrefix, err)
	}
	pending139, err := d.ListPendingMediaInfoStrmsForStorages(ctx, []string{" U139 "}, 10)
	if err != nil || len(pending139) != 1 || pending139[0].StorageSlug != "u139" {
		t.Fatalf("ListPendingMediaInfoStrmsForStorages 未命中清洗后的存量记录: list=%+v err=%v", pending139, err)
	}
	blankRec, err := d.GetStrmByPath(ctx, "/strm/blank_slug.strm")
	if err != nil || blankRec == nil || blankRec.StorageSlug != "u115" {
		t.Fatalf("空 storage_slug 应兜底清洗为 u115: rec=%+v err=%v", blankRec, err)
	}

	// 5. 验证写入路径自动规范化 storage_slug
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/write_norm.strm",
		MediaRelPath: "Movies/WriteNorm.mkv",
		StorageSlug:  "  U139  ",
		RemoteFileID: "fid-write-norm",
		CloudPath:    "/cloud139/Movies/WriteNorm.mkv",
	}); err != nil {
		t.Fatalf("UpsertStrmRecord 写入失败: %v", err)
	}
	gotWrite, err := d.GetStrmByRemoteFileID(ctx, "U139", "fid-write-norm")
	if err != nil || gotWrite == nil || gotWrite.StorageSlug != "u139" {
		t.Fatalf("写入后应落库为小写 u139 且大小写无关命中: rec=%+v err=%v", gotWrite, err)
	}

	if err := d.UpsertCloudFileCache(ctx, CloudFileCacheRecord{
		StorageSlug:  " U115 ",
		RemoteFileID: "cf-write-norm",
		ParentCID:    "0",
		CloudPath:    "/media/WriteNorm.mkv",
	}); err != nil {
		t.Fatalf("UpsertCloudFileCache 失败: %v", err)
	}
	gotCache, err := d.GetCloudFileCacheByID(ctx, "U115", "cf-write-norm")
	if err != nil || gotCache == nil || gotCache.StorageSlug != "u115" {
		t.Fatalf("cloud_file_cache 写入与查询应自动规范化 storage_slug: rec=%+v err=%v", gotCache, err)
	}

	// 6. 验证 SQLite EXPLAIN QUERY PLAN 确实命中联合索引（而非因 LOWER(TRIM(storage_slug)) 退化全表扫描）
	assertPlanUsesIndex := func(query string, args []any, wantIndex string) {
		t.Helper()
		rows, qerr := d.Query(ctx, "EXPLAIN QUERY PLAN "+query, args...)
		if qerr != nil {
			t.Fatalf("EXPLAIN QUERY PLAN 失败: %v", qerr)
		}
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if serr := rows.Scan(&id, &parent, &notused, &detail); serr != nil {
				t.Fatalf("扫描 EXPLAIN 行失败: %v", serr)
			}
			details = append(details, detail)
		}
		joinedPlan := strings.Join(details, " | ")
		if !strings.Contains(joinedPlan, wantIndex) {
			t.Fatalf("查询未命中预期索引 %s，实际执行计划: %s", wantIndex, joinedPlan)
		}
	}
	assertPlanUsesIndex(
		`SELECT id FROM strm_record WHERE storage_slug IN (?) AND (cloud_path = ? OR (cloud_path >= ? AND cloud_path < ?)) ORDER BY id ASC`,
		[]any{"u139", "/cloud139/Movies", "/cloud139/Movies/", "/cloud139/Movies0"},
		"idx_strm_record_storage_cloud_path",
	)
	assertPlanUsesIndex(
		`SELECT id FROM strm_record WHERE mediainfo_status = 'pending' AND media_rel_path != '' AND (pick_code != '' OR remote_file_id != '') AND storage_slug IN (?) ORDER BY updated_at DESC LIMIT ?`,
		[]any{"u139", 20},
		"ix_strm_record_pending_mi_slug",
	)

	// 7. 源码静态防回退断言：确保 repo_strm.go 查询不再包裹 LOWER(TRIM(storage_slug))
	rawRepoStrm, err := os.ReadFile("repo_strm.go")
	if err != nil {
		t.Fatalf("读取 repo_strm.go 失败: %v", err)
	}
	if strings.Contains(string(rawRepoStrm), "LOWER(TRIM(storage_slug))") {
		t.Fatalf("repo_strm.go 仍残留使联合索引失效的 LOWER(TRIM(storage_slug)) 查询")
	}
}
