package db

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestIssue182_MigrateDedupeAndUniqueRemoteFileIDIndex 验证防线 4：
// 1. 存量重复 (storage_slug, remote_file_id) 非分享记录在 Migrate 时优先保留与 cloud_file_cache.cloud_path 匹配的权威活记录；
// 2. 分享直链（share_code != ''）不受部分唯一索引影响，允许多条共存；
// 3. 部分唯一索引 ux_strm_record_storage_remote_file 阻止裸 INSERT 重复非分享 remote_file_id；
// 4. 并发 UpsertStrmRecord / UpsertStrmRecordsBatch 迁移同一 remote_file_id 至新路径零唯一约束报错且最终严格收敛为 1 行。
func TestIssue182_MigrateDedupeAndUniqueRemoteFileIDIndex(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{SQLitePath: filepath.Join(t.TempDir(), "issue182-dedupe.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// 模拟历史旧库：先删除部分唯一索引再插入重复行
	if _, err := d.Exec(ctx, `DROP INDEX IF EXISTS ux_strm_record_storage_remote_file`); err != nil {
		t.Fatal(err)
	}

	// 写入权威 cloud_file_cache：fid-shared 已迁至新路径 /media/NewDir/Sample.S01E01.mkv
	if err := d.UpsertCloudFileCache(ctx, CloudFileCacheRecord{
		StorageSlug:  "u115",
		RemoteFileID: "fid-shared",
		PickCode:     "pc-shared",
		CloudPath:    "/media/NewDir/Sample.S01E01.mkv",
		IsDir:        false,
		UpdatedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	// 依次插入：1) 匹配权威路径的较早行（应胜出）；2) 旧路径但 id 更大/时间更新的脏行（应被淘汰）；3) 另一旧路径行（应被淘汰）
	early := time.Now().UTC().Add(-2 * time.Hour)
	late := time.Now().UTC().Add(-5 * time.Minute)
	insertRaw := func(strmPath, rel, slug, fid, shareCode, cloudPath string, ts time.Time) {
		t.Helper()
		_, err := d.Exec(ctx, `
			INSERT INTO strm_record (
				strm_path, media_rel_path, storage_slug, remote_file_id, pick_code,
				share_code, cloud_path, source, updated_at
			) VALUES (?, ?, ?, ?, 'pc1', ?, ?, 'organize', ?)
		`, strmPath, rel, slug, fid, shareCode, cloudPath, ts)
		if err != nil {
			t.Fatalf("insertRaw(%s) failed: %v", strmPath, err)
		}
	}
	insertRaw("/strm/NewDir/Sample.S01E01.strm", "NewDir/Sample.S01E01.mkv", "u115", "fid-shared", "", "/media/NewDir/Sample.S01E01.mkv", early)
	insertRaw("/strm/OldDir1/Sample.S01E01.strm", "OldDir1/Sample.S01E01.mkv", "u115", "fid-shared", "", "/media/OldDir1/Sample.S01E01.mkv", late)
	insertRaw("/strm/OldDir2/Sample.S01E01.strm", "OldDir2/Sample.S01E01.mkv", "u115", "fid-shared", "", "/media/OldDir2/Sample.S01E01.mkv", late)

	// 分享直链（share_code 非空）同 remote_file_id 多条记录必须完整保留
	insertRaw("/strm/ShareA/Movie.strm", "ShareA/Movie.mkv", "u115", "fid-share-1", "sc-alpha", "/share/A/Movie.mkv", early)
	insertRaw("/strm/ShareB/Movie.strm", "ShareB/Movie.mkv", "u115", "fid-share-1", "sc-beta", "/share/B/Movie.mkv", late)

	// 无缓存匹配时优先保留磁盘仍存活的 .strm
	aliveDir := t.TempDir()
	aliveStrm := filepath.Join(aliveDir, "Alive.S01E01.strm")
	if err := os.WriteFile(aliveStrm, []byte("https://example.com/redirect/p/pc1/Alive.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	insertRaw(aliveStrm, "Alive/Alive.S01E01.mkv", "u139", "fid-139-dup", "", "/cloud/Alive/Alive.S01E01.mkv", early)
	insertRaw(filepath.Join(aliveDir, "Missing.S01E01.strm"), "Old/Missing.S01E01.mkv", "u139", "fid-139-dup", "", "/cloud/Old/Missing.S01E01.mkv", late)

	// 重新执行 Migrate 幂等去重 + 建部分唯一索引
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}

	got115, err := d.ListStrmsByRemoteFileID(ctx, "u115", "fid-shared")
	if err != nil {
		t.Fatal(err)
	}
	if len(got115) != 1 || got115[0].StrmPath != "/strm/NewDir/Sample.S01E01.strm" {
		t.Fatalf("预期仅保留匹配 cloud_file_cache 权威路径的行，实际=%+v", got115)
	}

	got139, err := d.ListStrmsByRemoteFileID(ctx, "u139", "fid-139-dup")
	if err != nil {
		t.Fatal(err)
	}
	if len(got139) != 1 || got139[0].StrmPath != aliveStrm {
		t.Fatalf("无缓存匹配时预期保留磁盘存活 .strm 对应行，实际=%+v", got139)
	}

	gotShare, err := d.ListStrmsByRemoteFileID(ctx, "u115", "fid-share-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(gotShare) != 2 {
		t.Fatalf("分享直链记录（share_code 非空）不应被唯一索引去重，实际=%d", len(gotShare))
	}

	// 验证部分唯一索引已生效：原生 INSERT 重复非分享 (u115, fid-shared) 必须报错
	_, dupErr := d.Exec(ctx, `
		INSERT INTO strm_record (
			strm_path, media_rel_path, storage_slug, remote_file_id, share_code, cloud_path, source
		) VALUES ('/strm/Conflict/Sample.strm', 'Conflict/Sample.mkv', 'u115', 'fid-shared', '', '/media/Conflict/Sample.mkv', 'organize')
	`)
	if dupErr == nil {
		t.Fatalf("部分唯一索引 ux_strm_record_storage_remote_file 应阻止重复非分享 (storage_slug, remote_file_id) 插入")
	}

	// 验证并发 UpsertStrmRecord 迁移同一 remote_file_id 至不同新路径不触发唯一约束报错
	var wg sync.WaitGroup
	errCh := make(chan error, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
				StrmPath:     fmt.Sprintf("/strm/Concurrent/Path_%02d/Sample.strm", idx),
				MediaRelPath: fmt.Sprintf("Concurrent/Path_%02d/Sample.mkv", idx),
				StorageSlug:  "u115",
				RemoteFileID: "fid-shared",
				PickCode:     "pc-shared",
				CloudPath:    fmt.Sprintf("/media/Concurrent/Path_%02d/Sample.mkv", idx),
				Source:       "life_event",
			})
			if err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for uerr := range errCh {
		t.Fatalf("并发 UpsertStrmRecord 不应报错: %v", uerr)
	}
	afterConcurrent, err := d.ListStrmsByRemoteFileID(ctx, "u115", "fid-shared")
	if err != nil || len(afterConcurrent) != 1 {
		t.Fatalf("并发迁移后同 remote_file_id 应严格收敛为 1 行，实际=%d err=%v", len(afterConcurrent), err)
	}

	// 验证 UpsertStrmRecordsBatch 也能无冲突收敛同 remote_file_id 新路径
	batchErr := d.UpsertStrmRecordsBatch(ctx, []*domain.StrmRecord{
		{
			StrmPath:     "/strm/BatchFinal/Sample.strm",
			MediaRelPath: "BatchFinal/Sample.mkv",
			StorageSlug:  "u115",
			RemoteFileID: "fid-shared",
			PickCode:     "pc-shared",
			CloudPath:    "/media/BatchFinal/Sample.mkv",
			Source:       "full_scan",
		},
	})
	if batchErr != nil {
		t.Fatalf("UpsertStrmRecordsBatch 收敛写入失败: %v", batchErr)
	}
	afterBatch, err := d.ListStrmsByRemoteFileID(ctx, "u115", "fid-shared")
	if err != nil || len(afterBatch) != 1 || afterBatch[0].StrmPath != "/strm/BatchFinal/Sample.strm" {
		t.Fatalf("批量写入后应仅保留最新路径，实际=%+v err=%v", afterBatch, err)
	}
}

// TestIssue182_ListStrmByPathPrefixOver500AndDeleteCacheByPath 验证解除 500 条硬截断与按路径匹配安全清缓存。
func TestIssue182_ListStrmByPathPrefixOver500AndDeleteCacheByPath(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{SQLitePath: filepath.Join(t.TempDir(), "issue182-prefix.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	recs := make([]*domain.StrmRecord, 520)
	for i := 0; i < 520; i++ {
		recs[i] = &domain.StrmRecord{
			StrmPath:     fmt.Sprintf("/strm/LongShow/Season 01/LongShow.S01E%04d.strm", i+1),
			MediaRelPath: fmt.Sprintf("LongShow/Season 01/LongShow.S01E%04d.mkv", i+1),
			StorageSlug:  "u115",
			RemoteFileID: fmt.Sprintf("fid-ep-%04d", i+1),
			CloudPath:    fmt.Sprintf("/media/LongShow/Season 01/LongShow.S01E%04d.mkv", i+1),
			Source:       "organize",
		}
	}
	if err := d.UpsertStrmRecordsBatch(ctx, recs); err != nil {
		t.Fatal(err)
	}
	got, err := d.ListStrmByPathPrefix(ctx, "/strm/LongShow/Season 01")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 520 {
		t.Fatalf("ListStrmByPathPrefix 应解除 500 条硬截断返回全部 520 条，实际=%d", len(got))
	}

	// 验证 DeleteCloudFileCacheIfPathMatches 不误删新路径缓存
	if err := d.UpsertCloudFileCache(ctx, CloudFileCacheRecord{
		StorageSlug:  "u115",
		RemoteFileID: "fid-moved-cache",
		CloudPath:    "/media/New/Show.mkv",
		UpdatedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteCloudFileCacheIfPathMatches(ctx, "u115", "fid-moved-cache", "/media/Old/Show.mkv"); err != nil {
		t.Fatal(err)
	}
	if stillThere, err := d.GetCloudFileCacheByID(ctx, "u115", "fid-moved-cache"); err != nil || stillThere == nil {
		t.Fatalf("路径不匹配时严禁误删新路径 cloud_file_cache，实际=%+v err=%v", stillThere, err)
	}
	if err := d.DeleteCloudFileCacheIfPathMatches(ctx, "u115", "fid-moved-cache", "/media/New/Show.mkv"); err != nil {
		t.Fatal(err)
	}
	if gone, err := d.GetCloudFileCacheByID(ctx, "u115", "fid-moved-cache"); err != nil || gone != nil {
		t.Fatalf("路径匹配时应删除对应 cloud_file_cache，实际=%+v err=%v", gone, err)
	}
}

// TestIssue184_EmbyDeleteConfirmExecutingAtLastErrorAndPersistFailedProtection 验证防线 5：
// 1. executing_at 作为超时判定优先基准；
// 2. ResetStaleExecutingEmbyDeleteConfirms 解除 LIMIT 200 截断；
// 3. [persist_failed] 保护标记在启动自愈与超期自愈中均不被复活为 pending。
func TestIssue184_EmbyDeleteConfirmExecutingAtLastErrorAndPersistFailedProtection(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{SQLitePath: filepath.Join(t.TempDir(), "issue184-confirm.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// 1. 插入 215 条超期 executing 记录，验证解除 LIMIT 200 截断
	oldTime := time.Now().UTC().Add(-2 * time.Hour)
	for i := 0; i < 215; i++ {
		id, err := d.CreateEmbyDeleteConfirm(ctx, &EmbyDeleteConfirmRecord{
			ServerName: "Emby-Test",
			ItemID:     fmt.Sprintf("stale-%03d", i),
			ItemName:   fmt.Sprintf("Stale Item %03d", i),
			Status:     "pending",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(ctx, `UPDATE emby_delete_confirm SET status = 'executing', executing_at = ? WHERE id = ?`, oldTime, id); err != nil {
			t.Fatal(err)
		}
	}

	// 2. 插入一条 created_at 很早、但刚刚 Claim 进入 executing（executing_at 为当前时间）的记录：不应被超期自愈误复位
	freshExecID, err := d.CreateEmbyDeleteConfirm(ctx, &EmbyDeleteConfirmRecord{
		ServerName: "Emby-Test",
		ItemID:     "fresh-exec",
		ItemName:   "Fresh Executing Item",
		Status:     "pending",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `UPDATE emby_delete_confirm SET created_at = ? WHERE id = ?`, oldTime, freshExecID); err != nil {
		t.Fatal(err)
	}
	claimed, err := d.ClaimEmbyDeleteConfirm(ctx, freshExecID, "pending", "executing")
	if err != nil || !claimed {
		t.Fatalf("ClaimEmbyDeleteConfirm 失败: claimed=%v err=%v", claimed, err)
	}
	freshRec, err := d.GetEmbyDeleteConfirmByID(ctx, freshExecID)
	if err != nil || freshRec == nil || freshRec.ExecutingAt == nil {
		t.Fatalf("进入 executing 时必须写入 executing_at，实际=%+v err=%v", freshRec, err)
	}

	// 3. 插入一条 [persist_failed] 保护记录（云端已删但写终态失败）：无论超期自愈还是重启自愈都严禁复活为 pending
	pfID, err := d.CreateEmbyDeleteConfirm(ctx, &EmbyDeleteConfirmRecord{
		ServerName: "Emby-Test",
		ItemID:     "persist-failed",
		ItemName:   "Persist Failed Protected",
		Status:     "pending",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(ctx, `UPDATE emby_delete_confirm SET status = 'executing', executing_at = ? WHERE id = ?`, oldTime, pfID); err != nil {
		t.Fatal(err)
	}
	if err := d.UpdateEmbyDeleteConfirmLastError(ctx, pfID, EmbyDeletePersistFailedPrefix+" db disk full"); err != nil {
		t.Fatal(err)
	}

	// 运行超期自愈（cutoff = now - 15m）
	resetCount, err := d.ResetStaleExecutingEmbyDeleteConfirms(ctx, time.Now().UTC().Add(-15*time.Minute), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resetCount != 215 {
		t.Fatalf("超期自愈应精确复位 215 条（解除 LIMIT 200 且保护刚启动与 persist_failed 记录），实际=%d", resetCount)
	}

	afterFresh, _ := d.GetEmbyDeleteConfirmByID(ctx, freshExecID)
	if afterFresh == nil || afterFresh.Status != "executing" {
		t.Fatalf("executing_at 未超期的记录不应被误复位，实际=%+v", afterFresh)
	}
	afterPF, _ := d.GetEmbyDeleteConfirmByID(ctx, pfID)
	if afterPF == nil || afterPF.Status != "executing" {
		t.Fatalf("[persist_failed] 保护记录不应被超期自愈复活，实际=%+v", afterPF)
	}

	// 运行启动全量自愈：freshExecID 应复位为 pending，但 pfID 必须仍保持 executing 防止重启二次误删！
	startupReset, err := d.ResetExecutingEmbyDeleteConfirms(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if startupReset != 1 {
		t.Fatalf("启动自愈应仅复位 1 条普通 executing 记录，实际=%d", startupReset)
	}
	afterPFStartup, _ := d.GetEmbyDeleteConfirmByID(ctx, pfID)
	if afterPFStartup == nil || afterPFStartup.Status != "executing" {
		t.Fatalf("[persist_failed] 保护记录在启动自愈后仍必须保持 executing，实际=%+v", afterPFStartup)
	}
}
