package strm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type issue73BatchStore struct {
	*MemoryStore

	mu             sync.Mutex
	loadAllErr     error
	getByPathErr   error
	upsertBatchErr error
	onBatchUpsert  func(ctx context.Context, recs []*domain.StrmRecord)
}

func (s *issue73BatchStore) LoadAllStrmRecords(ctx context.Context) ([]domain.StrmRecord, error) {
	s.mu.Lock()
	err := s.loadAllErr
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.MemoryStore.mu.RLock()
	defer s.MemoryStore.mu.RUnlock()
	out := make([]domain.StrmRecord, 0, len(s.MemoryStore.byStrmPath))
	for _, r := range s.MemoryStore.byStrmPath {
		if r != nil {
			out = append(out, *r)
		}
	}
	return out, nil
}

func (s *issue73BatchStore) GetStrmByPath(ctx context.Context, strmPath string) (*domain.StrmRecord, error) {
	s.mu.Lock()
	err := s.getByPathErr
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return s.MemoryStore.GetStrmByPath(ctx, strmPath)
}

func (s *issue73BatchStore) UpsertStrmRecordsBatch(ctx context.Context, recs []*domain.StrmRecord) error {
	s.mu.Lock()
	hook := s.onBatchUpsert
	err := s.upsertBatchErr
	s.mu.Unlock()
	if hook != nil {
		hook(ctx, recs)
	}
	if err != nil {
		return err
	}
	for _, r := range recs {
		if uerr := s.MemoryStore.UpsertStrmRecord(ctx, r); uerr != nil {
			return uerr
		}
	}
	return nil
}

func TestIssue73_AuditSnapshotStaleAndReadErrorSafety(t *testing.T) {
	ctx := context.Background()

	t.Run("before_snapshot_healthy", func(t *testing.T) {
		strmRoot := t.TempDir()
		proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
		store := &issue73BatchStore{MemoryStore: NewMemoryStore()}
		writer := NewWriter(WriterConfig{Projector: proj, Store: store})
		rel, err := domain.NewMediaRelPath("电影/华语电影/Demo (2025)/Demo.mkv")
		if err != nil {
			t.Fatal(err)
		}
		res, err := writer.WriteAtomic(ctx, WriteInput{
			MediaRelPath: rel,
			StorageSlug:  "u115",
			RemoteFileID: "fid-1",
			PickCode:     "pc-1",
			CloudPath:    "/media/电影/华语电影/Demo (2025)/Demo.mkv",
		})
		if err != nil {
			t.Fatal(err)
		}
		auditor := NewAuditor(writer, store, proj, DefaultLibraryPartitions, nil)
		rep, err := auditor.Run(ctx, false)
		if err != nil {
			t.Fatalf("预期无错，实际: %v", err)
		}
		if rep.TotalStrm != 1 || rep.TotalDead != 0 || rep.TotalClean != 0 || rep.TotalErrors != 0 {
			t.Fatalf("审计统计不符合预期: %+v", rep)
		}
		if _, statErr := os.Stat(res.StrmPath); statErr != nil {
			t.Fatalf("STRM 文件应保留: %v", statErr)
		}
		if rec, _ := store.GetStrmByPath(ctx, res.StrmPath); rec == nil {
			t.Fatalf("strm_record 应保留")
		}
	})

	t.Run("after_snapshot_write_with_clean", func(t *testing.T) {
		strmRoot := t.TempDir()
		proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
		store := &issue73BatchStore{MemoryStore: NewMemoryStore()}
		writer := NewWriter(WriterConfig{Projector: proj, Store: store})
		auditor := NewAuditor(writer, store, proj, DefaultLibraryPartitions, nil)

		var writtenPath string
		// 在 LoadAllStrmRecords 快照返回之后、WalkDir 开始之前写入有效 .strm
		auditor.SetBatchCheckerFactory(func(fctx context.Context) CloudExistenceChecker {
			rel, err := domain.NewMediaRelPath("电影/华语电影/AfterSnap (2025)/AfterSnap.mkv")
			if err != nil {
				t.Fatalf("构造相对路径失败: %v", err)
			}
			res, err := writer.WriteAtomic(fctx, WriteInput{
				MediaRelPath: rel,
				StorageSlug:  "u115",
				RemoteFileID: "fid-after",
				PickCode:     "pc-after",
				CloudPath:    "/media/电影/华语电影/AfterSnap (2025)/AfterSnap.mkv",
			})
			if err != nil {
				t.Fatalf("快照后 WriteAtomic 失败: %v", err)
			}
			writtenPath = res.StrmPath
			return nil
		})

		rep, err := auditor.Run(ctx, false)
		if err != nil {
			t.Fatalf("快照后新增有效文件不应触发审计失败: %v", err)
		}
		if rep.TotalStrm != 1 || rep.TotalDead != 0 || rep.TotalClean != 0 || rep.TotalErrors != 0 {
			t.Fatalf("快照后新增有效文件被误判: %+v", rep)
		}
		if _, statErr := os.Stat(writtenPath); statErr != nil {
			t.Fatalf("快照后新增的有效 .strm 文件被误删: %v", statErr)
		}
		if rec, gerr := store.GetStrmByPath(ctx, writtenPath); gerr != nil || rec == nil {
			t.Fatalf("快照后新增的 strm_record 被误删: rec=%v err=%v", rec, gerr)
		}
	})

	t.Run("batch_and_single_read_error_with_clean", func(t *testing.T) {
		strmRoot := t.TempDir()
		proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
		store := &issue73BatchStore{MemoryStore: NewMemoryStore()}
		writer := NewWriter(WriterConfig{Projector: proj, Store: store})
		rel, err := domain.NewMediaRelPath("电视剧/国产剧/ReadErr (2025)/Season 01/ReadErr.S01E01.mkv")
		if err != nil {
			t.Fatal(err)
		}
		res, err := writer.WriteAtomic(ctx, WriteInput{
			MediaRelPath: rel,
			StorageSlug:  "u115",
			RemoteFileID: "fid-err",
			PickCode:     "pc-err",
			CloudPath:    "/media/电视剧/国产剧/ReadErr (2025)/Season 01/ReadErr.S01E01.mkv",
		})
		if err != nil {
			t.Fatal(err)
		}

		dbErr := errors.New("sqlite database is locked")
		store.mu.Lock()
		store.loadAllErr = dbErr
		store.getByPathErr = dbErr
		store.mu.Unlock()

		auditor := NewAuditor(writer, store, proj, DefaultLibraryPartitions, nil)
		rep, runErr := auditor.Run(ctx, false)
		if runErr == nil {
			t.Fatalf("读库失败时 Auditor.Run 必须返回可见异常")
		}
		if rep == nil || rep.TotalErrors != 1 || len(rep.Errors) == 0 {
			t.Fatalf("审计报告必须记录检查失败异常: %+v", rep)
		}
		if rep.TotalDead != 0 || rep.TotalClean != 0 {
			t.Fatalf("读库失败绝不能判为孤儿或清理: %+v", rep)
		}
		if _, statErr := os.Stat(res.StrmPath); statErr != nil {
			t.Fatalf("读库失败时有效 .strm 文件必须保留: %v", statErr)
		}
		store.mu.Lock()
		store.getByPathErr = nil
		store.mu.Unlock()
		if rec, gerr := store.GetStrmByPath(ctx, res.StrmPath); gerr != nil || rec == nil {
			t.Fatalf("读库失败时 strm_record 必须保留: rec=%v err=%v", rec, gerr)
		}
	})

	t.Run("true_orphan_cleaned_and_companion_protected", func(t *testing.T) {
		strmRoot := t.TempDir()
		proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
		store := &issue73BatchStore{MemoryStore: NewMemoryStore()}
		writer := NewWriter(WriterConfig{Projector: proj, Store: store})

		orphanDir := filepath.Join(strmRoot, "电影", "华语电影", "Orphan (2025)")
		if err := os.MkdirAll(orphanDir, 0o755); err != nil {
			t.Fatal(err)
		}
		orphanStrm := filepath.Join(orphanDir, "Orphan.strm")
		assPath := filepath.Join(orphanDir, "Orphan.chs.ass")
		nfoPath := filepath.Join(orphanDir, "Orphan.nfo")
		if err := os.WriteFile(orphanStrm, []byte("https://example.com/redirect?pick_code=orphan\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(assPath, []byte("[Script Info]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(nfoPath, []byte("<movie/>"), 0o644); err != nil {
			t.Fatal(err)
		}

		auditor := NewAuditor(writer, store, proj, DefaultLibraryPartitions, nil)
		rep, err := auditor.Run(ctx, false)
		if err != nil {
			t.Fatalf("清理真孤儿不应报错: %v", err)
		}
		if rep.TotalDead != 1 || rep.TotalClean != 1 {
			t.Fatalf("真孤儿应被清理: %+v", rep)
		}
		if _, statErr := os.Stat(orphanStrm); !os.IsNotExist(statErr) {
			t.Fatalf("真孤儿 .strm 应已被删除: %v", statErr)
		}
		if _, statErr := os.Stat(assPath); statErr != nil {
			t.Fatalf("伴生字幕 .ass 必须保留: %v", statErr)
		}
		if _, statErr := os.Stat(nfoPath); statErr != nil {
			t.Fatalf("伴生 .nfo 必须保留: %v", statErr)
		}
	})
}

func TestIssue73_GeneratorBatchPendingCommitProtectsFromOrphanAudit(t *testing.T) {
	ctx := context.Background()
	strmRoot := t.TempDir()
	proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}

	enteredBatch := make(chan struct{})
	releaseBatch := make(chan struct{})
	var once sync.Once

	store := &issue73BatchStore{
		MemoryStore: NewMemoryStore(),
		onBatchUpsert: func(_ context.Context, _ []*domain.StrmRecord) {
			once.Do(func() {
				close(enteredBatch)
				<-releaseBatch
			})
		},
	}
	writer := NewWriter(WriterConfig{Projector: proj, Store: store})
	auditor := NewAuditor(writer, store, proj, DefaultLibraryPartitions, nil)

	lister := func(_ context.Context, _ string, cid string, cloudPath string) ([]CloudEntry, error) {
		if cid == "0" || cloudPath == "/media" {
			return []CloudEntry{
				{
					FileID:   "fid-batch-1",
					PickCode: "pc-batch-1",
					Name:     "BatchMovie.mkv",
					Path:     "/media/电影/华语电影/BatchMovie (2025)/BatchMovie.mkv",
					Size:     1024 * 1024,
				},
			}, nil
		}
		return nil, nil
	}

	gen := NewGenerator(writer, store, lister, nil, nil, nil)
	genDone := make(chan error, 1)
	go func() {
		_, err := gen.RunSync(ctx, GenerateRequest{
			Mode: GenerateModeIncremental,
			Mappings: []SyncMapping{
				{StorageSlug: "u115", CloudDir: "/media", StrmDir: strmRoot},
			},
		})
		genDone <- err
	}()

	<-enteredBatch

	// 此时 .strm 已写入磁盘，但 UpsertStrmRecordsBatch 尚未提交；并发触发孤儿清理必须保护该文件
	expectedStrm := filepath.Join(strmRoot, "电影", "华语电影", "BatchMovie (2025)", "BatchMovie.strm")
	if _, statErr := os.Stat(expectedStrm); statErr != nil {
		close(releaseBatch)
		t.Fatalf("批量提交前 .strm 文件应已写盘: %v", statErr)
	}
	repDuring, auditErr := auditor.Run(ctx, false)
	if auditErr != nil {
		close(releaseBatch)
		t.Fatalf("窗口期并发审计不应报错: %v", auditErr)
	}
	if repDuring.TotalDead != 0 || repDuring.TotalClean != 0 {
		close(releaseBatch)
		t.Fatalf("在途批量写入文件绝不能被孤儿清理误判/误删: %+v", repDuring)
	}
	if _, statErr := os.Stat(expectedStrm); statErr != nil {
		close(releaseBatch)
		t.Fatalf("窗口期后 .strm 文件必须完好存在: %v", statErr)
	}

	close(releaseBatch)
	if gerr := <-genDone; gerr != nil {
		t.Fatalf("Generator.Generate 失败: %v", gerr)
	}
	if rec, gerr := store.GetStrmByPath(ctx, expectedStrm); gerr != nil || rec == nil {
		t.Fatalf("批量提交完成后 strm_record 必须存在: rec=%v err=%v", rec, gerr)
	}

	repAfter, auditErr := auditor.Run(ctx, false)
	if auditErr != nil {
		t.Fatalf("批量提交后审计不应报错: %v", auditErr)
	}
	if repAfter.TotalStrm != 1 || repAfter.TotalDead != 0 || repAfter.TotalClean != 0 {
		t.Fatalf("批量提交后审计应全健康: %+v", repAfter)
	}
}

func TestIssue73_SafeDeleteOrphanStrmGuardsConcurrentWriteAndReadError(t *testing.T) {
	ctx := context.Background()

	t.Run("abort_when_file_identity_changed", func(t *testing.T) {
		strmRoot := t.TempDir()
		proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
		store := &issue73BatchStore{MemoryStore: NewMemoryStore()}
		writer := NewWriter(WriterConfig{Projector: proj, Store: store})

		target := filepath.Join(strmRoot, "电影", "华语电影", "Identity (2025)", "Identity.strm")
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("old-orphan\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		oldInfo, err := os.Lstat(target)
		if err != nil {
			t.Fatal(err)
		}

		// 模拟扫描与删除间隙文件被新写入替换（内容长度和 mtime 均变化）
		if err := os.WriteFile(target, []byte("https://example.com/redirect?pick_code=new_valid\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		newTime := oldInfo.ModTime().Add(2 * time.Second)
		_ = os.Chtimes(target, newTime, newTime)

		deleted, derr := writer.SafeDeleteOrphanStrm(ctx, target, oldInfo)
		if derr != nil || deleted {
			t.Fatalf("文件身份变化时必须中止删除: deleted=%v err=%v", deleted, derr)
		}
		if _, statErr := os.Stat(target); statErr != nil {
			t.Fatalf("被替换的新文件必须保留: %v", statErr)
		}
	})

	t.Run("abort_when_record_now_exists_and_never_delete_record", func(t *testing.T) {
		strmRoot := t.TempDir()
		proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
		store := &issue73BatchStore{MemoryStore: NewMemoryStore()}
		writer := NewWriter(WriterConfig{Projector: proj, Store: store})

		rel, err := domain.NewMediaRelPath("电影/华语电影/Concurrent (2025)/Concurrent.mkv")
		if err != nil {
			t.Fatal(err)
		}
		res, err := writer.WriteAtomic(ctx, WriteInput{
			MediaRelPath: rel,
			StorageSlug:  "u115",
			RemoteFileID: "fid-c",
			PickCode:     "pc-c",
			CloudPath:    "/media/电影/华语电影/Concurrent (2025)/Concurrent.mkv",
		})
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(res.StrmPath)
		if err != nil {
			t.Fatal(err)
		}

		deleted, derr := writer.SafeDeleteOrphanStrm(ctx, res.StrmPath, info)
		if derr != nil || deleted {
			t.Fatalf("数据库已存在有效记录时必须中止删除: deleted=%v err=%v", deleted, derr)
		}
		if _, statErr := os.Stat(res.StrmPath); statErr != nil {
			t.Fatalf("有效 .strm 文件必须保留: %v", statErr)
		}
		if rec, gerr := store.GetStrmByPath(ctx, res.StrmPath); gerr != nil || rec == nil {
			t.Fatalf("有效 strm_record 绝不能被误删: rec=%v err=%v", rec, gerr)
		}
	})

	t.Run("abort_when_recheck_db_fails", func(t *testing.T) {
		strmRoot := t.TempDir()
		proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
		store := &issue73BatchStore{
			MemoryStore:  NewMemoryStore(),
			getByPathErr: errors.New("db connection refused"),
		}
		writer := NewWriter(WriterConfig{Projector: proj, Store: store})

		target := filepath.Join(strmRoot, "其他", "DbErr.strm")
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte("https://example.com/redirect?pick_code=1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(target)
		if err != nil {
			t.Fatal(err)
		}

		deleted, derr := writer.SafeDeleteOrphanStrm(ctx, target, info)
		if derr == nil || !strings.Contains(derr.Error(), "db connection refused") || deleted {
			t.Fatalf("复核读库报错时必须中止删除并返回错误: deleted=%v err=%v", deleted, derr)
		}
		if _, statErr := os.Stat(target); statErr != nil {
			t.Fatalf("读库报错时文件必须保留: %v", statErr)
		}
	})

	t.Run("orphan_delete_preserves_sibling_sidecars", func(t *testing.T) {
		strmRoot := t.TempDir()
		proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
		store := &issue73BatchStore{MemoryStore: NewMemoryStore()}
		writer := NewWriter(WriterConfig{Projector: proj, Store: store})

		dir := filepath.Join(strmRoot, "Drama", "OrphanShow (2025)", "Season 01")
		target := filepath.Join(dir, "OrphanShow - S01E01.strm")
		keepAss := filepath.Join(dir, "OrphanShow - S01E01.zh.ass")
		keepNFO := filepath.Join(dir, "OrphanShow - S01E01.nfo")
		keepThumb := filepath.Join(dir, "OrphanShow - S01E01-thumb.jpg")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for p, c := range map[string]string{
			target:    "http://127.0.0.1/orphan\n",
			keepAss:   "[Script Info]",
			keepNFO:   "<episodedetails/>",
			keepThumb: "thumb",
		} {
			if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		info, err := os.Lstat(target)
		if err != nil {
			t.Fatal(err)
		}
		deleted, derr := writer.SafeDeleteOrphanStrm(ctx, target, info)
		if derr != nil || !deleted {
			t.Fatalf("期望成功清理孤儿 .strm: deleted=%v err=%v", deleted, derr)
		}
		if _, statErr := os.Stat(target); !os.IsNotExist(statErr) {
			t.Fatalf("孤儿 .strm 应已删除")
		}
		for _, keep := range []string{keepAss, keepNFO, keepThumb} {
			if _, statErr := os.Stat(keep); statErr != nil {
				t.Fatalf("SafeDeleteOrphanStrm 必须保持原有伴生保护契约(%s): %v", keep, statErr)
			}
		}
	})
}
