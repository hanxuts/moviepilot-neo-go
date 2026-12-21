package strm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBatchH05_LOOP8_05_AtomicWriteFileOptsLongFilenameNoENAMETOOLONG 验证 LOOP8-05：
// 目标 .strm 文件名处于合法上限 238–240B 时，atomicWriteFileOpts 使用固定短临时名，绝不触发 ENAMETOOLONG。
func TestBatchH05_LOOP8_05_AtomicWriteFileOptsLongFilenameNoENAMETOOLONG(t *testing.T) {
	dir := t.TempDir()
	wantMtime := time.Date(2025, 6, 15, 12, 30, 0, 0, time.UTC)

	for _, totalBytes := range []int{238, 240} {
		base := strings.Repeat("a", totalBytes-len(".strm")) + ".strm"
		if len(base) != totalBytes {
			t.Fatalf("构造文件名长度错误: got=%d want=%d", len(base), totalBytes)
		}
		dst := filepath.Join(dir, base)
		wantBody := []byte("http://media.example.test/redirect/p/pc_long/Demo.mkv\n")
		if err := atomicWriteFileKeepMtime(dst, wantBody, 0o644, wantMtime); err != nil {
			t.Fatalf("LOOP8-05: 合法 %dB 文件名写入不应失败（ENAMETOOLONG）: %v", totalBytes, err)
		}
		got, err := os.ReadFile(dst)
		if err != nil {
			t.Fatalf("读取写入后的 %dB 文件失败: %v", totalBytes, err)
		}
		if string(got) != string(wantBody) {
			t.Fatalf("文件内容不匹配: got=%q want=%q", string(got), string(wantBody))
		}
		info, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().UTC().Equal(wantMtime) {
			t.Fatalf("mtime 未保留: got=%v want=%v", info.ModTime().UTC(), wantMtime)
		}
	}
}

type loop807StubListerStore struct {
	domain.StrmMetaStore
	records []domain.StrmRecord
}

func (s *loop807StubListerStore) ListStrmRecordsAfterID(_ context.Context, afterID int64, limit int) ([]domain.StrmRecord, error) {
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

// TestBatchH05_LOOP8_07_RewriteExistingGuardsOutsidePathsAndSymlinks 验证 LOOP8-07：
// RewriteExistingKeepMtimeWithTemplate 必须经 ValidateTargetPath 拦截 StrmRoot 外路径，
// 并使用 os.Lstat 拒绝软链接，仅安全更新 StrmRoot 内的常规 .strm 文件。
func TestBatchH05_LOOP8_07_RewriteExistingGuardsOutsidePathsAndSymlinks(t *testing.T) {
	rootParent := t.TempDir()
	strmRoot := filepath.Join(rootParent, "strm_root")
	outsideDir := filepath.Join(rootParent, "outside")
	if err := os.MkdirAll(filepath.Join(strmRoot, "Movies"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outsideDir, 0o755); err != nil {
		t.Fatal(err)
	}

	insideFile := filepath.Join(strmRoot, "Movies", "Valid.strm")
	outsideDirect := filepath.Join(outsideDir, "Outside.strm")
	outsideSymTarget := filepath.Join(outsideDir, "Secret.strm")
	insideSymlink := filepath.Join(strmRoot, "Movies", "EscapeLink.strm")

	origMtime := time.Date(2024, 5, 1, 8, 0, 0, 0, time.UTC)
	for _, f := range []struct {
		path string
		body string
	}{
		{insideFile, "http://old.example.test/redirect?pick_code=pc_ok\n"},
		{outsideDirect, "ORIGINAL_OUTSIDE_DIRECT\n"},
		{outsideSymTarget, "ORIGINAL_SECRET_TARGET\n"},
	} {
		if err := os.WriteFile(f.path, []byte(f.body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(f.path, origMtime, origMtime); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outsideSymTarget, insideSymlink); err != nil {
		t.Fatal(err)
	}

	store := &loop807StubListerStore{
		records: []domain.StrmRecord{
			{ID: 1, StrmPath: insideFile, MediaRelPath: "Movies/Valid.mkv", StorageSlug: "u115", PickCode: "pc_ok"},
			{ID: 2, StrmPath: outsideDirect, MediaRelPath: "Movies/Outside.mkv", StorageSlug: "u115", PickCode: "pc_out"},
			{ID: 3, StrmPath: insideSymlink, MediaRelPath: "Movies/EscapeLink.mkv", StorageSlug: "u115", PickCode: "pc_sym"},
		},
	}
	w := NewWriter(WriterConfig{
		Projector:       domain.PathProjector{StrmRoot: strmRoot},
		RedirectBaseURL: "http://new.example.test/redirect",
		Store:           store,
	})

	stats, err := w.RewriteExistingKeepMtimeWithTemplate(context.Background(), "http://new.example.test/redirect", "")
	if err != nil {
		t.Fatalf("RewriteExistingKeepMtimeWithTemplate 报错: %v", err)
	}
	if stats.Updated != 1 || stats.Failed != 2 {
		t.Fatalf("期望仅更新 1 个根内常规文件且拒绝 2 个越界/软链文件，实际 stats=%+v", stats)
	}

	gotInside, _ := os.ReadFile(insideFile)
	if !strings.HasPrefix(string(gotInside), "http://new.example.test/redirect/") {
		t.Fatalf("根内常规文件未更新: %q", string(gotInside))
	}
	insideInfo, _ := os.Lstat(insideFile)
	if !insideInfo.ModTime().UTC().Equal(origMtime) {
		t.Fatalf("根内文件 mtime 未保留: got=%v want=%v", insideInfo.ModTime().UTC(), origMtime)
	}

	gotOutsideDirect, _ := os.ReadFile(outsideDirect)
	if string(gotOutsideDirect) != "ORIGINAL_OUTSIDE_DIRECT\n" {
		t.Fatalf("LOOP8-07: StrmRoot 外普通文件被非法覆写: %q", string(gotOutsideDirect))
	}

	gotOutsideTarget, _ := os.ReadFile(outsideSymTarget)
	if string(gotOutsideTarget) != "ORIGINAL_SECRET_TARGET\n" {
		t.Fatalf("LOOP8-07: 软链目标文件被非法修改: %q", string(gotOutsideTarget))
	}
	symInfo, err := os.Lstat(insideSymlink)
	if err != nil || symInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("LOOP8-07: 软链不应被替换成普通文件: err=%v mode=%v", err, symInfo.Mode())
	}
}

type loop808StubResolver struct {
	known map[string]string
	calls atomic.Int32
}

func (r *loop808StubResolver) GuardState(context.Context, string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

func (r *loop808StubResolver) PrewarmDirectLink(context.Context, domain.CloudLinkRequest) error {
	return nil
}

func (r *loop808StubResolver) ResolveDirectLink(_ context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	r.calls.Add(1)
	if u, ok := r.known[req.CloudPath]; ok {
		return &domain.CloudDirectLink{URL: u, ExpiresAt: time.Now().Add(time.Hour)}, nil
	}
	return nil, errors.New("cloud115: 远端文件或目录不存在")
}

// TestBatchH05_LOOP8_08_RedirectQueryPathFallbackPreservesPlusAndFixesSpaces 验证 LOOP8-08：
// 纯路径 ?path= 且 DB 未命中时，优先保留字面 '+'（保护 Disney+/HDR10+），
// 当首个候选返回未找到错误时自动回退至 QueryUnescape 候选（修复 QueryEscape 编码空格 '+'）。
func TestBatchH05_LOOP8_08_RedirectQueryPathFallbackPreservesPlusAndFixesSpaces(t *testing.T) {
	resolver := &loop808StubResolver{
		known: map[string]string{
			"Movies/My Movie.mkv":          "https://cdn.example.test/my-movie",
			"Shows/Disney+ Original.mkv":   "https://cdn.example.test/disney-plus",
			"Shows/Disney+/Episode 01.mkv": "https://cdn.example.test/disney-ep01",
		},
	}
	h := NewRedirectHandler(resolver, nil, nil, "")

	// 1. QueryEscape 编码的空格（Movies%2FMy+Movie.mkv）-> 首选 Movies/My+Movie.mkv 未命中，自动回退 Movies/My Movie.mkv 成功 302
	rw1 := httptest.NewRecorder()
	h.ServeHTTP(rw1, httptest.NewRequest(http.MethodGet, "/redirect?path=Movies%2FMy+Movie.mkv", nil))
	if rw1.Code != http.StatusFound || rw1.Header().Get("Location") != "https://cdn.example.test/my-movie" {
		t.Fatalf("LOOP8-08: QueryEscape 空格路径应回退候选 2 返回 302，实际 code=%d loc=%q", rw1.Code, rw1.Header().Get("Location"))
	}
	if resolver.calls.Load() != 2 {
		t.Fatalf("期望先试候选 1 再回退候选 2（共 2 次解析），实际 calls=%d", resolver.calls.Load())
	}

	// 2. 真实带字面 '+' 的 Disney+ 路径（%20 编码空格、裸 '+' 保留）-> 候选 1 直接 1 次命中，不被破坏
	resolver.calls.Store(0)
	rw2 := httptest.NewRecorder()
	h.ServeHTTP(rw2, httptest.NewRequest(http.MethodGet, "/redirect?path=Shows%2FDisney+%20Original.mkv", nil))
	if rw2.Code != http.StatusFound || rw2.Header().Get("Location") != "https://cdn.example.test/disney-plus" {
		t.Fatalf("Disney+ 路径应由候选 1 直接命中，实际 code=%d loc=%q", rw2.Code, rw2.Header().Get("Location"))
	}
	if resolver.calls.Load() != 1 {
		t.Fatalf("Disney+ 命中候选 1 应仅调用 1 次解析，实际 calls=%d", resolver.calls.Load())
	}

	// 3. cloud_path 参数同样支持候选回退
	resolver.calls.Store(0)
	rw3 := httptest.NewRecorder()
	h.ServeHTTP(rw3, httptest.NewRequest(http.MethodGet, "/redirect?cloud_path=Movies%2FMy+Movie.mkv", nil))
	if rw3.Code != http.StatusFound || rw3.Header().Get("Location") != "https://cdn.example.test/my-movie" {
		t.Fatalf("cloud_path QueryEscape 空格路径应回退候选 2 返回 302，实际 code=%d loc=%q", rw3.Code, rw3.Header().Get("Location"))
	}
}
