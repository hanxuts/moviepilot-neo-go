package db

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBatchH05_LOOP2_01_UpsertStrmRecordsBatchNormalizesStorageSlug 验证 LOOP2-01：
// UpsertStrmRecordsBatch 必须统一调用 normalizeStorageSlug，避免大小写/前后空白 StorageSlug 破坏联合索引命中与同远端文件收敛。
func TestBatchH05_LOOP2_01_UpsertStrmRecordsBatchNormalizesStorageSlug(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{SQLitePath: filepath.Join(t.TempDir(), "loop2-01-slug.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// 先写入规范小写 u115 记录
	if err := d.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     "/strm/Movies/OldPath.strm",
		MediaRelPath: "Movies/OldPath.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "fid-norm-1",
		PickCode:     "pc-norm-1",
		CloudPath:    "/media/Movies/OldPath.mkv",
	}); err != nil {
		t.Fatalf("初始写入失败: %v", err)
	}

	// 再通过 Batch 写入未规范化的大写/空白 StorageSlug，迁移至新路径 + 新增第二条云盘记录
	recs := []*domain.StrmRecord{
		{
			StrmPath:     "/strm/Movies/NewPath.strm",
			MediaRelPath: "Movies/NewPath.mkv",
			StorageSlug:  "  U115 ",
			RemoteFileID: "fid-norm-1",
			PickCode:     "pc-norm-1",
			CloudPath:    "/media/Movies/NewPath.mkv",
		},
		{
			StrmPath:     "/strm/Shows/Ep01.strm",
			MediaRelPath: "Shows/Ep01.mkv",
			StorageSlug:  " Cloud139\t",
			RemoteFileID: "fid-139-1",
			CloudPath:    "/cloud139/Shows/Ep01.mkv",
		},
	}
	if err := d.UpsertStrmRecordsBatch(ctx, recs); err != nil {
		t.Fatalf("UpsertStrmRecordsBatch 失败: %v", err)
	}

	if recs[0].StorageSlug != "u115" || recs[1].StorageSlug != "cloud139" {
		t.Fatalf("Batch 未规范化 StorageSlug: got=%q, %q", recs[0].StorageSlug, recs[1].StorageSlug)
	}

	list, err := d.ListStrmsByRemoteFileID(ctx, "u115", "fid-norm-1")
	if err != nil {
		t.Fatalf("ListStrmsByRemoteFileID 失败: %v", err)
	}
	if len(list) != 1 || list[0].StrmPath != "/strm/Movies/NewPath.strm" || list[0].StorageSlug != "u115" {
		t.Fatalf("同远端文件应收敛为单条规范化新路径记录，实际=%+v", list)
	}

	rec139, err := d.GetStrmByRemoteFileID(ctx, "cloud139", "fid-139-1")
	if err != nil || rec139 == nil || rec139.StorageSlug != "cloud139" {
		t.Fatalf("cloud139 记录应命中规范化查询，实际 rec=%+v err=%v", rec139, err)
	}
}

// TestBatchH05_LOOP2_01_RetryClassifierAndConcurrentUpsertConvergence 验证 LOOP2-01：
// 1. 准确识别 PostgreSQL 23505/40P01 与 SQLite 唯一索引冲突并有界重试，不误重试普通 SQL 错误；
// 2. strmRemoteFileLockKey 稳定且隔离；
// 3. 并发 UpsertStrmRecord 与 UpsertStrmRecordsBatch 对同一 (storage_slug, remote_file_id) 不同路径写入零错误并严格收敛为 1 行。
func TestBatchH05_LOOP2_01_RetryClassifierAndConcurrentUpsertConvergence(t *testing.T) {
	if !isStrmUpsertRetryable(&pgconn.PgError{Code: "23505", ConstraintName: "ux_strm_record_storage_remote_file"}) {
		t.Fatal("应识别 pgconn 23505 为可重试错误")
	}
	if !isStrmUpsertRetryable(&pgconn.PgError{Code: "40P01"}) {
		t.Fatal("应识别 pgconn 40P01 死锁为可重试错误")
	}
	if !isStrmUpsertRetryable(fmt.Errorf("wrapped: %w", &pgconn.PgError{Code: "23505"})) {
		t.Fatal("应识别包装后的 23505 为可重试错误")
	}
	if isStrmUpsertRetryable(&pgconn.PgError{Code: "42601"}) {
		t.Fatal("不应将语法错误 42601 判定为可重试错误")
	}
	if isStrmUpsertRetryable(errors.New("permission denied")) {
		t.Fatal("不应将普通错误判定为可重试错误")
	}

	var attempts atomic.Int32
	if err := withStrmUpsertRetry(context.Background(), func() error {
		if attempts.Add(1) < 3 {
			return &pgconn.PgError{Code: "23505"}
		}
		return nil
	}); err != nil {
		t.Fatalf("withStrmUpsertRetry 应在 23505 后重试成功，实际 err=%v", err)
	}
	if attempts.Load() != 3 {
		t.Fatalf("期望尝试 3 次，实际=%d", attempts.Load())
	}

	k1 := strmRemoteFileLockKey("u115", "fid-1")
	k2 := strmRemoteFileLockKey("u115", "fid-1")
	k3 := strmRemoteFileLockKey("cloud139", "fid-1")
	if k1 != k2 || k1 == k3 {
		t.Fatalf("strmRemoteFileLockKey 应稳定且按 storageSlug 隔离: k1=%d k2=%d k3=%d", k1, k2, k3)
	}

	ctx := context.Background()
	d, err := Open(ctx, Config{SQLitePath: filepath.Join(t.TempDir(), "loop2-01-race.db"), WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				p := fmt.Sprintf("/strm/Race/W%d_I%d.strm", worker, i)
				rec := &domain.StrmRecord{
					StrmPath:     p,
					MediaRelPath: fmt.Sprintf("Race/W%d_I%d.mkv", worker, i),
					StorageSlug:  "U115",
					RemoteFileID: "fid-shared-race",
					PickCode:     "pc-shared-race",
					CloudPath:    fmt.Sprintf("/media/Race/W%d_I%d.mkv", worker, i),
				}
				var uerr error
				if (worker+i)%2 == 0 {
					uerr = d.UpsertStrmRecord(ctx, rec)
				} else {
					uerr = d.UpsertStrmRecordsBatch(ctx, []*domain.StrmRecord{rec})
				}
				if uerr != nil {
					errCh <- uerr
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for uerr := range errCh {
		t.Fatalf("并发 Upsert 不应触发唯一约束冲突: %v", uerr)
	}

	rows, err := d.ListStrmsByRemoteFileID(ctx, "u115", "fid-shared-race")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("并发迁移后同 (storage_slug, remote_file_id) 必须严格收敛为 1 行，实际=%d (%+v)", len(rows), rows)
	}
}
