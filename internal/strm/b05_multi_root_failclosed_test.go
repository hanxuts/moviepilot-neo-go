package strm

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestB05_MultiRootFailClosed_SingleDroppedOrEmptyRootProtectsItsRecords 验证 B-05：
// 多 STRM 卷场景下，当卷 A 健康、卷 B 空盘（疑似掉盘）、卷 C 不存在（os.Stat 失败）时：
// 1. 卷 B / 卷 C 各自独立触发 Fail-Closed，绝不因卷 A 扫到文件而误删卷 B / 卷 C 的 strm_record；
// 2. 卷 A 作为健康卷不受影响，其自身已缺失的僵尸 strm_record 正常清理。
func TestB05_MultiRootFailClosed_SingleDroppedOrEmptyRootProtectsItsRecords(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	healthyRoot := filepath.Join(tmp, "vol-healthy")
	emptyDroppedRoot := filepath.Join(tmp, "vol-empty-dropped")
	missingDroppedRoot := filepath.Join(tmp, "vol-missing-dropped")

	if err := os.MkdirAll(filepath.Join(healthyRoot, "电影", "华语电影", "LiveMovie (2025)"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(emptyDroppedRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	// missingDroppedRoot 故意不创建，模拟挂载点彻底掉盘 os.Stat 失败

	liveStrm := filepath.Join(healthyRoot, "电影", "华语电影", "LiveMovie (2025)", "LiveMovie.strm")
	if err := os.WriteFile(liveStrm, []byte("http://example.com/redirect/live"), 0o644); err != nil {
		t.Fatal(err)
	}
	healthyZombie := filepath.Join(healthyRoot, "电影", "华语电影", "DeletedMovie (2025)", "DeletedMovie.strm")
	emptyVolRec := filepath.Join(emptyDroppedRoot, "电视剧", "国产剧", "ShowB (2025)", "ShowB.S01E01.strm")
	missingVolRec := filepath.Join(missingDroppedRoot, "电视剧", "欧美剧", "ShowC (2025)", "ShowC.S01E01.strm")

	store := newMemoryAuditStrmStore()
	for _, rec := range []*domain.StrmRecord{
		{StrmPath: liveStrm, MediaRelPath: "电影/华语电影/LiveMovie (2025)/LiveMovie.mkv", StorageSlug: "u115", RemoteFileID: "fid-live", CloudPath: "/media/LiveMovie.mkv"},
		{StrmPath: healthyZombie, MediaRelPath: "电影/华语电影/DeletedMovie (2025)/DeletedMovie.mkv", StorageSlug: "u115", RemoteFileID: "fid-zombie", CloudPath: "/media/DeletedMovie.mkv"},
		{StrmPath: emptyVolRec, MediaRelPath: "电视剧/国产剧/ShowB (2025)/ShowB.S01E01.mkv", StorageSlug: "u115", RemoteFileID: "fid-vol-b", CloudPath: "/media/ShowB.S01E01.mkv"},
		{StrmPath: missingVolRec, MediaRelPath: "电视剧/欧美剧/ShowC (2025)/ShowC.S01E01.mkv", StorageSlug: "u115", RemoteFileID: "fid-vol-c", CloudPath: "/media/ShowC.S01E01.mkv"},
	} {
		if err := store.UpsertStrmRecord(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	proj := domain.PathProjector{CloudRoot: "/media", StrmRoot: healthyRoot}
	auditor := NewAuditor(nil, store, proj, DefaultLibraryPartitions, nil)
	auditor.UpdateConfig(proj, []string{emptyDroppedRoot, missingDroppedRoot}, DefaultLibraryPartitions)

	rep, err := auditor.Run(ctx, false)
	if err == nil {
		t.Fatalf("存在不可访问根目录 missingDroppedRoot 时应返回校验异常错误，实际 err=nil rep=%+v", rep)
	}

	// 健康卷：存活记录保留，真正缺失的僵尸记录被清理
	if rec, _ := store.GetStrmByPath(ctx, liveStrm); rec == nil {
		t.Fatalf("健康卷存活 STRM 记录不应被删")
	}
	if rec, _ := store.GetStrmByPath(ctx, healthyZombie); rec != nil {
		t.Fatalf("健康卷真实僵尸 DB 记录应被清理，实际残留=%+v", rec)
	}

	// 空盘掉盘卷 & 不存在掉盘卷：严格 Fail-Closed，绝不误删 DB 记录
	if rec, _ := store.GetStrmByPath(ctx, emptyVolRec); rec == nil {
		t.Fatalf("空盘掉盘卷的 strm_record 被误删（多盘共享 seenAnyDiskEntry 击穿 Fail-Closed）")
	}
	if rec, _ := store.GetStrmByPath(ctx, missingVolRec); rec == nil {
		t.Fatalf("os.Stat 失败掉盘卷的 strm_record 被误删")
	}
}

// TestB05_MultiRootFailClosed_WalkDirIOErrorProtectsAffectedRootOnly 验证 B-05：
// 当卷 B 内部分子目录在 WalkDir 阶段触发 I/O（如权限 EACCES）错误时：
// 1. 即使卷 B 其他子目录扫到了有效条目，仍必须对卷 B 触发 Fail-Closed，绝不清理卷 B 的任何 strm_record；
// 2. 同批次的健康卷 A 不受影响，正常完成其僵尸 DB 记录清理。
func TestB05_MultiRootFailClosed_WalkDirIOErrorProtectsAffectedRootOnly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 用户可绕过 chmod 0000 权限检查，跳过 WalkDir EACCES 构造")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	healthyRoot := filepath.Join(tmp, "vol-a-healthy")
	ioErrRoot := filepath.Join(tmp, "vol-b-ioerr")

	// 卷 A（健康）：1 条活 .strm + 1 条僵尸 DB 行
	liveA := filepath.Join(healthyRoot, "电影", "华语电影", "MovieA (2025)", "MovieA.strm")
	if err := os.MkdirAll(filepath.Dir(liveA), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(liveA, []byte("http://example.com/redirect/a"), 0o644); err != nil {
		t.Fatal(err)
	}
	zombieA := filepath.Join(healthyRoot, "电影", "华语电影", "ZombieA (2025)", "ZombieA.strm")

	// 卷 B（部分 WalkDir I/O 报错）：可见目录有 1 条活 .strm + 不可读子目录（0000）+ 1 条待保护 DB 记录
	liveB := filepath.Join(ioErrRoot, "电视剧", "国产剧", "VisibleB (2025)", "VisibleB.S01E01.strm")
	if err := os.MkdirAll(filepath.Dir(liveB), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(liveB, []byte("http://example.com/redirect/b"), 0o644); err != nil {
		t.Fatal(err)
	}
	unreadableDir := filepath.Join(ioErrRoot, "电视剧", "国产剧", "LockedDir")
	if err := os.MkdirAll(unreadableDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(unreadableDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadableDir, 0o755) })

	protectedB := filepath.Join(ioErrRoot, "电视剧", "国产剧", "LockedDir", "HiddenB.S01E01.strm")
	alsoProtectedB := filepath.Join(ioErrRoot, "电视剧", "国产剧", "OtherMissingB (2025)", "OtherMissingB.S01E01.strm")

	store := newMemoryAuditStrmStore()
	for _, rec := range []*domain.StrmRecord{
		{StrmPath: liveA, MediaRelPath: "电影/华语电影/MovieA (2025)/MovieA.mkv", StorageSlug: "u115", RemoteFileID: "fid-a-live", CloudPath: "/media/MovieA.mkv"},
		{StrmPath: zombieA, MediaRelPath: "电影/华语电影/ZombieA (2025)/ZombieA.mkv", StorageSlug: "u115", RemoteFileID: "fid-a-zombie", CloudPath: "/media/ZombieA.mkv"},
		{StrmPath: liveB, MediaRelPath: "电视剧/国产剧/VisibleB (2025)/VisibleB.S01E01.mkv", StorageSlug: "u115", RemoteFileID: "fid-b-live", CloudPath: "/media/VisibleB.S01E01.mkv"},
		{StrmPath: protectedB, MediaRelPath: "电视剧/国产剧/LockedDir/HiddenB.S01E01.mkv", StorageSlug: "u115", RemoteFileID: "fid-b-hidden", CloudPath: "/media/HiddenB.S01E01.mkv"},
		{StrmPath: alsoProtectedB, MediaRelPath: "电视剧/国产剧/OtherMissingB (2025)/OtherMissingB.S01E01.mkv", StorageSlug: "u115", RemoteFileID: "fid-b-other", CloudPath: "/media/OtherMissingB.S01E01.mkv"},
	} {
		if err := store.UpsertStrmRecord(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}

	proj := domain.PathProjector{CloudRoot: "/media", StrmRoot: healthyRoot}
	auditor := NewAuditor(nil, store, proj, DefaultLibraryPartitions, nil)
	auditor.UpdateConfig(proj, []string{ioErrRoot}, DefaultLibraryPartitions)

	rep, err := auditor.Run(ctx, false)
	if err == nil {
		t.Fatalf("WalkDir 出现 I/O 错误时必须上报错误，实际 err=nil rep=%+v", rep)
	}
	if rep.TotalErrors == 0 {
		t.Fatalf("期望 TotalErrors > 0，实际=%d", rep.TotalErrors)
	}

	// 健康卷 A 正常清理僵尸记录
	if rec, _ := store.GetStrmByPath(ctx, zombieA); rec != nil {
		t.Fatalf("健康卷 A 僵尸记录应正常清理，实际残留=%+v", rec)
	}
	if rec, _ := store.GetStrmByPath(ctx, liveA); rec == nil {
		t.Fatalf("健康卷 A 活记录应保留")
	}

	// 发生 WalkDir I/O 错误的卷 B：全部 DB 记录必须 Fail-Closed 完好保留
	for _, p := range []string{liveB, protectedB, alsoProtectedB} {
		if rec, _ := store.GetStrmByPath(ctx, p); rec == nil {
			t.Fatalf("WalkDir I/O 异常卷的 strm_record(%s) 绝不可被误删", p)
		}
	}
}
