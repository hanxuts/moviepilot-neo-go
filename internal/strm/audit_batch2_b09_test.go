package strm

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type b09MemoryStrmStore struct {
	mu      sync.Mutex
	records []domain.StrmRecord
}

func (s *b09MemoryStrmStore) GetStrmByPath(_ context.Context, strmPath string) (*domain.StrmRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.records {
		if s.records[i].StrmPath == strmPath {
			cp := s.records[i]
			return &cp, nil
		}
	}
	return nil, nil
}

func (s *b09MemoryStrmStore) GetStrmByRelPath(_ context.Context, _ string) (*domain.StrmRecord, error) {
	return nil, nil
}

func (s *b09MemoryStrmStore) GetStrmByPickCode(_ context.Context, _, _ string) (*domain.StrmRecord, error) {
	return nil, nil
}

func (s *b09MemoryStrmStore) GetStrmByTransferID(_ context.Context, _ int64) (*domain.StrmRecord, error) {
	return nil, nil
}

func (s *b09MemoryStrmStore) UpsertStrmRecord(_ context.Context, rec *domain.StrmRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.records {
		if s.records[i].StrmPath == rec.StrmPath {
			s.records[i] = *rec
			return nil
		}
	}
	cp := *rec
	cp.ID = int64(len(s.records) + 1)
	s.records = append(s.records, cp)
	return nil
}

func (s *b09MemoryStrmStore) DeleteStrmByPath(_ context.Context, strmPath string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.records[:0]
	for _, r := range s.records {
		if r.StrmPath != strmPath {
			out = append(out, r)
		}
	}
	s.records = out
	return nil
}

func (s *b09MemoryStrmStore) RecordStrmPlayOutcome(_ context.Context, _ string, _ bool) error {
	return nil
}

func (s *b09MemoryStrmStore) GetStrmMediaInfo(_ context.Context, _, _ string) (*domain.StrmMediaInfo, error) {
	return nil, nil
}

func (s *b09MemoryStrmStore) GetStrmMediaInfoByRelPath(_ context.Context, _ string) (*domain.StrmMediaInfo, error) {
	return nil, nil
}

func (s *b09MemoryStrmStore) UpsertStrmMediaInfo(_ context.Context, _ *domain.StrmMediaInfo) error {
	return nil
}

func (s *b09MemoryStrmStore) ListStrmRecordsAfterID(_ context.Context, afterID int64, limit int) ([]domain.StrmRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []domain.StrmRecord
	for _, r := range s.records {
		if r.ID > afterID {
			out = append(out, r)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}

func TestB09_EnsureAllowedRootsLocalTemplateAndConcurrentLockPath(t *testing.T) {
	ctx := context.Background()
	baseDir := t.TempDir()
	rootA := filepath.Join(baseDir, "strm-a")
	rootB := filepath.Join(baseDir, "strm-b")
	rootAdhoc := filepath.Join(baseDir, "strm-adhoc")
	for _, d := range []string{rootA, rootB, rootAdhoc} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	store := &b09MemoryStrmStore{}
	w := NewWriter(WriterConfig{
		Projector: domain.PathProjector{
			CloudRoot: "/media",
			StrmRoot:  rootA,
		},
		RedirectBaseURL:  "http://127.0.0.1:3000/api/v1/redirect",
		URLTemplate:      "http://127.0.0.1:3000/global/{{pickcode}}",
		AllowedStrmRoots: []string{rootA, rootB},
		Store:            store,
	})

	// 1. EnsureAllowedStrmRoots 仅并集扩充，绝不覆写缩小原有全局白名单（rootA / rootB 必须保留）
	w.EnsureAllowedStrmRoots([]string{rootAdhoc}, nil, nil)
	roots := w.AllowedStrmRoots()
	has := make(map[string]bool, len(roots))
	for _, r := range roots {
		has[r] = true
	}
	if !has[rootA] || !has[rootB] || !has[rootAdhoc] {
		t.Fatalf("EnsureAllowedStrmRoots 应保留原有全部根目录并追加新目录，实际=%v", roots)
	}

	// 2. 写入一条测试 .strm 并冻结 mtime
	strmPath := filepath.Join(rootA, "Movies", "Sample (2025)", "Sample.strm")
	if err := os.MkdirAll(filepath.Dir(strmPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strmPath, []byte("http://127.0.0.1:3000/old\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fixedMtime := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(strmPath, fixedMtime, fixedMtime); err != nil {
		t.Fatal(err)
	}
	_ = store.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     strmPath,
		MediaRelPath: "Movies/Sample (2025)/Sample.mkv",
		StorageSlug:  "u115",
		PickCode:     "pc123456",
		CloudPath:    "/media/Movies/Sample (2025)/Sample.mkv",
	})

	// 3. RewriteExistingKeepMtimeWithTemplate 使用临时局部模板，不得污染全局 URLTemplateSnapshot
	stats, err := w.RewriteExistingKeepMtimeWithTemplate(ctx, "http://127.0.0.1:4000/custom", "http://127.0.0.1:4000/custom/file/{{pickcode}}")
	if err != nil {
		t.Fatalf("RewriteExistingKeepMtimeWithTemplate failed: %v", err)
	}
	if stats.Updated != 1 || stats.Failed != 0 {
		t.Fatalf("期望更新 1 条且无失败，实际=%+v", stats)
	}
	gotBase, gotTpl := w.URLTemplateSnapshot()
	if gotBase != "http://127.0.0.1:3000/api/v1/redirect" || gotTpl != "http://127.0.0.1:3000/global/{{pickcode}}" {
		t.Fatalf("局部模板重写绝不能修改全局模板快照，实际 base=%q tpl=%q", gotBase, gotTpl)
	}
	raw, err := os.ReadFile(strmPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(string(raw)) != "http://127.0.0.1:4000/custom/file/pc123456" {
		t.Fatalf("临时模板重写结果不符，实际=%q", string(raw))
	}
	info, err := os.Stat(strmPath)
	if err != nil {
		t.Fatal(err)
	}
	if !info.ModTime().UTC().Equal(fixedMtime) {
		t.Fatalf("重写后应保留原 mtime=%v，实际=%v", fixedMtime, info.ModTime().UTC())
	}

	// 4. -race 并发执行 RewriteExistingKeepMtimeWithTemplate 验证 lockPath 并发保护无数据竞争与损坏
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		tpl := "http://127.0.0.1:4000/custom/v1/{{pickcode}}"
		if i%2 == 1 {
			tpl = "http://127.0.0.1:4000/custom/v2/{{pickcode}}"
		}
		go func(tStr string) {
			defer wg.Done()
			if _, rerr := w.RewriteExistingKeepMtimeWithTemplate(ctx, "http://127.0.0.1:4000/custom", tStr); rerr != nil {
				t.Errorf("concurrent rewrite failed: %v", rerr)
			}
		}(tpl)
	}
	wg.Wait()

	finalRaw, err := os.ReadFile(strmPath)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(string(finalRaw))
	if line != "http://127.0.0.1:4000/custom/v1/pc123456" && line != "http://127.0.0.1:4000/custom/v2/pc123456" {
		t.Fatalf("并发 lockPath 保护下文件内容不应损坏或混写，实际=%q", line)
	}
}
