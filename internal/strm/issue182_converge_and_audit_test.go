package strm

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type memoryAuditStrmStore struct {
	mu     sync.Mutex
	nextID int64
	byPath map[string]*domain.StrmRecord
}

func newMemoryAuditStrmStore() *memoryAuditStrmStore {
	return &memoryAuditStrmStore{byPath: make(map[string]*domain.StrmRecord)}
}

func (m *memoryAuditStrmStore) GetStrmByPath(_ context.Context, strmPath string) (*domain.StrmRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.byPath[strmPath]
	if r == nil {
		return nil, nil
	}
	cp := *r
	return &cp, nil
}

func (m *memoryAuditStrmStore) GetStrmByRelPath(_ context.Context, mediaRelPath string) (*domain.StrmRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.byPath {
		if r.MediaRelPath == mediaRelPath {
			cp := *r
			return &cp, nil
		}
	}
	return nil, nil
}

func (m *memoryAuditStrmStore) GetStrmByPickCode(_ context.Context, storageSlug, pickCode string) (*domain.StrmRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.byPath {
		if r.StorageSlug == storageSlug && r.PickCode == pickCode {
			cp := *r
			return &cp, nil
		}
	}
	return nil, nil
}

func (m *memoryAuditStrmStore) GetStrmByTransferID(_ context.Context, _ int64) (*domain.StrmRecord, error) {
	return nil, nil
}

func (m *memoryAuditStrmStore) UpsertStrmRecord(_ context.Context, rec *domain.StrmRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	// 模拟 DB 部分唯一索引收敛行为（非分享且有 remote_file_id 时淘汰旧不同路径）
	if rec.RemoteFileID != "" && rec.ShareCode == "" {
		for k, v := range m.byPath {
			if k != rec.StrmPath && v.StorageSlug == rec.StorageSlug && v.RemoteFileID == rec.RemoteFileID && v.ShareCode == "" {
				delete(m.byPath, k)
			}
		}
	}
	cp := *rec
	if existing, ok := m.byPath[rec.StrmPath]; ok {
		cp.ID = existing.ID
	} else {
		m.nextID++
		cp.ID = m.nextID
	}
	m.byPath[rec.StrmPath] = &cp
	return nil
}

func (m *memoryAuditStrmStore) DeleteStrmByPath(_ context.Context, strmPath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.byPath, strmPath)
	return nil
}

func (m *memoryAuditStrmStore) RecordStrmPlayOutcome(_ context.Context, _ string, _ bool) error {
	return nil
}

func (m *memoryAuditStrmStore) GetStrmMediaInfo(_ context.Context, _, _ string) (*domain.StrmMediaInfo, error) {
	return nil, nil
}

func (m *memoryAuditStrmStore) GetStrmMediaInfoByRelPath(_ context.Context, _ string) (*domain.StrmMediaInfo, error) {
	return nil, nil
}

func (m *memoryAuditStrmStore) UpsertStrmMediaInfo(_ context.Context, _ *domain.StrmMediaInfo) error {
	return nil
}

func (m *memoryAuditStrmStore) ListStrmsByRemoteFileID(_ context.Context, storageSlug, remoteFileID string) ([]domain.StrmRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []domain.StrmRecord
	for _, r := range m.byPath {
		if r.StorageSlug == storageSlug && r.RemoteFileID == remoteFileID {
			out = append(out, *r)
		}
	}
	return out, nil
}

func (m *memoryAuditStrmStore) ListStrmRecordsAfterID(_ context.Context, afterID int64, limit int) ([]domain.StrmRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var all []domain.StrmRecord
	for _, r := range m.byPath {
		if r.ID > afterID {
			all = append(all, *r)
		}
	}
	// 简单冒泡按 ID 升序
	for i := 0; i < len(all); i++ {
		for j := i + 1; j < len(all); j++ {
			if all[j].ID < all[i].ID {
				all[i], all[j] = all[j], all[i]
			}
		}
	}
	if limit > 0 && len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

// TestIssue182_WriteAtomicConvergesOldRemoteFileIDAndRecordsSelfDelete 验证防线 2 & 4：
// WriteAtomic 为相同 (storage_slug, remote_file_id) 写入新路径时：
// 1. 先向 OnBeforeSelfDelete 登记旧 .strm 路径，再安全删除旧 .strm；
// 2. 保护旧同级 .ass 伴生字幕不被误删；
// 3. DB 仅保留最新路径记录。
func TestIssue182_WriteAtomicConvergesOldRemoteFileIDAndRecordsSelfDelete(t *testing.T) {
	ctx := context.Background()
	strmRoot := t.TempDir()
	store := newMemoryAuditStrmStore()

	var suppressedMu sync.Mutex
	suppressed := make(map[string]bool)

	writer := NewWriter(WriterConfig{
		Projector:       domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"},
		RedirectBaseURL: "https://example.com/redirect",
		Store:           store,
		OnBeforeSelfDelete: func(paths ...string) {
			suppressedMu.Lock()
			for _, p := range paths {
				suppressed[filepath.Clean(p)] = true
			}
			suppressedMu.Unlock()
		},
	})

	oldRel, _ := domain.NewMediaRelPath("电视剧/动漫番剧/OldTitle/Season 01/OldTitle.S01E01.mkv")
	oldRes, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath: oldRel,
		StorageSlug:  "u115",
		RemoteFileID: "fid-converge-01",
		PickCode:     "pc001",
		CloudPath:    "/media/OldTitle/Season 01/OldTitle.S01E01.mkv",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 在旧目录放置受保护同级 .ass 字幕
	oldSub := filepath.Join(filepath.Dir(oldRes.StrmPath), "OldTitle.S01E01.zh.ass")
	if err := os.WriteFile(oldSub, []byte("[Script Info]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 同 (u115, fid-converge-01) 迁至新路径写入
	newRel, _ := domain.NewMediaRelPath("电视剧/动漫番剧/NewTitle/Season 01/NewTitle.S01E01.mkv")
	newRes, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath: newRel,
		StorageSlug:  "u115",
		RemoteFileID: "fid-converge-01",
		PickCode:     "pc001",
		CloudPath:    "/media/NewTitle/Season 01/NewTitle.S01E01.mkv",
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(oldRes.StrmPath); !os.IsNotExist(err) {
		t.Fatalf("旧路径 .strm 应被自动收敛删除，err=%v", err)
	}
	if _, err := os.Stat(newRes.StrmPath); err != nil {
		t.Fatalf("新路径 .strm 必须完整保留，err=%v", err)
	}
	if _, err := os.Stat(oldSub); err != nil {
		t.Fatalf("旧目录受保护伴生字幕 .ass 不应被误删，err=%v", err)
	}

	suppressedMu.Lock()
	wasSuppressed := suppressed[filepath.Clean(oldRes.StrmPath)]
	suppressedMu.Unlock()
	if !wasSuppressed {
		t.Fatalf("自动收敛删除旧 .strm 前必须先登记 OnBeforeSelfDelete")
	}

	recs, _ := store.ListStrmsByRemoteFileID(ctx, "u115", "fid-converge-01")
	if len(recs) != 1 || recs[0].StrmPath != newRes.StrmPath {
		t.Fatalf("DB 应仅保留新路径记录，实际=%+v", recs)
	}
}

// TestIssue182_AuditorDetectsDiskMissingZombieAndStaleMoved 验证防线 3：
// 1. Auditor.Run 在 dryRun=true 时准确检出纯 DB 僵尸行（disk_missing）与路径漂移死链（stale_moved）且不删文件/DB；
// 2. Auditor.Run 在 dryRun=false 时安全清理僵尸 DB 行与漂移旧 .strm，登记自删抑制，保留健康新 .strm；
// 3. 空挂载点目录（Fail-Closed）不误清 DB 僵尸行。
func TestIssue182_AuditorDetectsDiskMissingZombieAndStaleMoved(t *testing.T) {
	ctx := context.Background()
	strmRoot := t.TempDir()
	store := newMemoryAuditStrmStore()

	var suppressedMu sync.Mutex
	suppressed := make(map[string]bool)

	proj := domain.PathProjector{StrmRoot: strmRoot, CloudRoot: "/media"}
	writer := NewWriter(WriterConfig{
		Projector:       proj,
		RedirectBaseURL: "https://example.com/redirect",
		Store:           store,
		OnBeforeSelfDelete: func(paths ...string) {
			suppressedMu.Lock()
			for _, p := range paths {
				suppressed[filepath.Clean(p)] = true
			}
			suppressedMu.Unlock()
		},
	})

	// 1. 健康存活 .strm
	liveRel, _ := domain.NewMediaRelPath("电视剧/动漫番剧/ShowA/Season 01/ShowA.S01E01.mkv")
	liveRes, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath: liveRel,
		StorageSlug:  "u115",
		RemoteFileID: "fid-live",
		PickCode:     "pc-live",
		CloudPath:    "/media/New/ShowA.S01E01.mkv",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. 磁盘上残留的旧漂移 .strm（batchChecker 返回 Exists=false, Reason="stale_moved"）
	driftedRel, _ := domain.NewMediaRelPath("电视剧/动漫番剧/ShowOld/Season 01/ShowOld.S01E01.mkv")
	driftedRes, err := writer.WriteAtomic(ctx, WriteInput{
		MediaRelPath: driftedRel,
		StorageSlug:  "u115",
		RemoteFileID: "fid-drifted",
		PickCode:     "pc-drifted",
		CloudPath:    "/media/Old/ShowOld.S01E01.mkv",
	})
	if err != nil {
		t.Fatal(err)
	}

	// 3. 纯 DB 僵尸行（磁盘上无对应 .strm）
	zombiePath := filepath.Join(strmRoot, "电视剧", "动漫番剧", "ShowZombie", "ShowZombie.S01E01.strm")
	if err := store.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     zombiePath,
		MediaRelPath: "电视剧/动漫番剧/ShowZombie/ShowZombie.S01E01.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "fid-zombie",
		CloudPath:    "/media/Zombie/ShowZombie.S01E01.mkv",
	}); err != nil {
		t.Fatal(err)
	}

	auditor := NewAuditor(writer, store, proj, DefaultLibraryPartitions, nil)
	auditor.SetCloudBatchChecker(func(_ context.Context, entries []domain.StrmAuditEntry) ([]CloudBatchCheckResult, error) {
		out := make([]CloudBatchCheckResult, len(entries))
		for i, e := range entries {
			if e.RemoteFileID == "fid-drifted" {
				out[i] = CloudBatchCheckResult{Exists: false, Reason: "stale_moved"}
			} else {
				out[i] = CloudBatchCheckResult{Exists: true, NewPickCode: e.PickCode}
			}
		}
		return out, nil
	})

	// DryRun=true：只汇报不清理
	dryRep, err := auditor.Run(ctx, true)
	if err != nil {
		t.Fatalf("dryRun audit failed: %v", err)
	}
	if dryRep.TotalDead != 2 || dryRep.TotalClean != 0 {
		t.Fatalf("dryRun 应检出 2 条死链/僵尸且清理 0 条，实际=%+v", dryRep)
	}
	reasons := map[string]bool{}
	for _, p := range dryRep.Partitions {
		for _, f := range p.Findings {
			reasons[f.Reason] = true
		}
	}
	if !reasons["stale_moved"] || !reasons["disk_missing"] {
		t.Fatalf("dryRun 应同时汇报 stale_moved 与 disk_missing，实际=%+v", reasons)
	}

	// DryRun=false：安全清理漂移旧 .strm 与 DB 僵尸行，保留健康新 .strm
	cleanRep, err := auditor.Run(ctx, false)
	if err != nil {
		t.Fatalf("clean audit failed: %v", err)
	}
	if cleanRep.TotalDead != 2 || cleanRep.TotalClean != 2 {
		t.Fatalf("clean_orphans=true 应检出并清理 2 条，实际=%+v", cleanRep)
	}
	if _, err := os.Stat(liveRes.StrmPath); err != nil {
		t.Fatalf("健康 .strm 不应被误删: %v", err)
	}
	if _, err := os.Stat(driftedRes.StrmPath); !os.IsNotExist(err) {
		t.Fatalf("漂移死链 .strm 应被清理: %v", err)
	}
	if gotZombie, _ := store.GetStrmByPath(ctx, zombiePath); gotZombie != nil {
		t.Fatalf("DB 僵尸行应被清理，实际=%+v", gotZombie)
	}

	suppressedMu.Lock()
	supDrifted := suppressed[filepath.Clean(driftedRes.StrmPath)]
	supZombie := suppressed[filepath.Clean(zombiePath)]
	suppressedMu.Unlock()
	if !supDrifted || !supZombie {
		t.Fatalf("清理漂移 .strm 与 DB 僵尸行前均应登记自删抑制: drifted=%v zombie=%v", supDrifted, supZombie)
	}

	// 空挂载点保护：空目录扫描绝不误清 DB
	emptyRoot := t.TempDir()
	emptyStore := newMemoryAuditStrmStore()
	_ = emptyStore.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     filepath.Join(emptyRoot, "其他", "Protected.strm"),
		MediaRelPath: "其他/Protected.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "fid-prot",
		CloudPath:    "/media/Protected.mkv",
	})
	emptyAuditor := NewAuditor(nil, emptyStore, domain.PathProjector{StrmRoot: emptyRoot}, DefaultLibraryPartitions, nil)
	emptyRep, err := emptyAuditor.Run(ctx, false)
	if err != nil {
		t.Fatalf("empty root audit failed: %v", err)
	}
	if emptyRep.TotalClean != 0 {
		t.Fatalf("空挂载点目录 Fail-Closed 严禁误清 DB，实际 cleaned=%d", emptyRep.TotalClean)
	}
	if rec, _ := emptyStore.GetStrmByPath(ctx, filepath.Join(emptyRoot, "其他", "Protected.strm")); rec == nil {
		t.Fatalf("空挂载点目录 Fail-Closed 应保留 DB 记录")
	}
}
