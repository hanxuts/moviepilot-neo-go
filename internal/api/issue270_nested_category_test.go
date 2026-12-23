package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestIssue270_NestedCategoryBoundaryAndHistoryDelete(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	libRoot := filepath.Join(tmpDir, "library")

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "issue270.db")})
	if err != nil {
		t.Fatalf("Open db failed: %v", err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}

	_ = database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "v2-nested-lib",
			"storage":                 "local",
			"download_path":           filepath.Join(tmpDir, "downloads"),
			"library_storage":         "local",
			"library_path":            libRoot,
			"library_type_folder":     false,
			"library_category_folder": true,
			"media_category":          "动漫/日韩动漫",
		},
	})

	v2YAML := `movie:
  电影/华语电影:
    original_language: zh
tv:
  剧集/华语剧集:
    origin_country: CN
  剧集/亚洲/华语剧集:
    origin_country: TW
`
	catMatcher, err := metainfo.NewCategoryMatcherFromYAML(v2YAML)
	if err != nil {
		t.Fatalf("NewCategoryMatcherFromYAML failed: %v", err)
	}

	srv := NewServer(Dependencies{
		DB:              database,
		CategoryMatcher: catMatcher,
	})

	// 1. 验证 collectProtectedLibraryRoots（addCat）登记每一级多级分类目录边界（中间级 + 末级）
	protected := srv.collectProtectedLibraryRoots(ctx)
	protSet := make(map[string]bool, len(protected))
	for _, p := range protected {
		protSet[filepath.Clean(p)] = true
	}
	for _, want := range []string{
		filepath.Join(libRoot, "剧集"),
		filepath.Join(libRoot, "剧集", "华语剧集"),
		filepath.Join(libRoot, "剧集", "亚洲"),
		filepath.Join(libRoot, "剧集", "亚洲", "华语剧集"),
		filepath.Join(libRoot, "动漫"),
		filepath.Join(libRoot, "动漫", "日韩动漫"),
		filepath.Join(libRoot, "电视剧", "剧集"),
		filepath.Join(libRoot, "电视剧", "剧集", "华语剧集"),
	} {
		if !protSet[filepath.Clean(want)] {
			t.Fatalf("期望受保护目录边界包含 %s，实际列表=%v", want, protected)
		}
	}

	// 2. 删除多级分类下最后一部剧：回收 Season 1 与剧集目录，严禁误删「剧集/华语剧集」与中间级「剧集」
	parentCatDir := filepath.Join(libRoot, "剧集")
	leafCatDir := filepath.Join(parentCatDir, "华语剧集")
	showDir := filepath.Join(leafCatDir, "Example Show (2025)")
	seasonDir := filepath.Join(showDir, "Season 1")
	epFile := filepath.Join(seasonDir, "Example Show - S01E01.mkv")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(epFile, []byte("video"), 0o644)
	_ = os.WriteFile(filepath.Join(showDir, "tvshow.nfo"), []byte("<tvshow/>"), 0o644)

	res, err := database.Exec(ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, status, type, title)
		VALUES (?, 'local', ?, 'local', 1, '电视剧', 'Example Show')`,
		filepath.Join(tmpDir, "downloads", "Example.Show.S01E01.mkv"), epFile)
	if err != nil {
		t.Fatal(err)
	}
	histID, _ := res.LastInsertId()

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/history/transfer?id="+itoa64(histID)+"&deletedest=true", nil)
	rec := httptest.NewRecorder()
	srv.handleHistoryTransferDelete(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"success":true`) {
		t.Fatalf("删除整理历史失败: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(showDir); !os.IsNotExist(err) {
		t.Fatalf("空剧集目录应被安全回收: %s", showDir)
	}
	if _, err := os.Stat(leafCatDir); err != nil {
		t.Fatalf("末级二级分类目录「剧集/华语剧集」绝不可被误删: %v", err)
	}
	if _, err := os.Stat(parentCatDir); err != nil {
		t.Fatalf("中间级分类目录「剧集」绝不可被误删: %v", err)
	}

	// 3. 验证 API 保存多级 category.yaml 成功，非法分类名返回 400
	saveBody, _ := json.Marshal(map[string]string{
		"content": "movie:\n  电影/华语电影:\n    original_language: zh\ntv:\n  剧集/华语剧集:\n    origin_country: CN\n",
	})
	saveReq := httptest.NewRequest(http.MethodPut, "/api/v1/media/category/config/raw", bytes.NewReader(saveBody))
	saveRec := httptest.NewRecorder()
	srv.handleMediaCategorySaveRaw(saveRec, saveReq)
	if saveRec.Code != http.StatusOK || !strings.Contains(saveRec.Body.String(), `"success":true`) {
		t.Fatalf("保存 V2 多级 category.yaml 应成功: code=%d body=%s", saveRec.Code, saveRec.Body.String())
	}

	// 非法路径必须被 API 返回 400 拦截
	for _, bad := range []string{"../电影", `电影\华语`, "电影//华语", "/电影/华语"} {
		badBody, _ := json.Marshal(map[string]string{
			"yaml": "movie:\n  " + `"` + bad + `"` + ":\n    original_language: zh\n",
		})
		badReq := httptest.NewRequest(http.MethodPut, "/api/v1/system/category", bytes.NewReader(badBody))
		badRec := httptest.NewRecorder()
		srv.handleSaveCategoryYAML(badRec, badReq)
		if badRec.Code != http.StatusBadRequest {
			t.Fatalf("非法分类名 %q 应返回 400，实际 code=%d body=%s", bad, badRec.Code, badRec.Body.String())
		}
	}

	// 4. 验证 applyFolderPrefixes 对多级分类与非法分类的处理
	if got := applyFolderPrefixes("Example Show (2025)/Season 1/E01.mkv", domain.MediaTypeTV, "剧集/华语剧集", false, true); got != "剧集/华语剧集/Example Show (2025)/Season 1/E01.mkv" {
		t.Fatalf("applyFolderPrefixes 多级分类输出偏差: got %q", got)
	}
	if got := applyFolderPrefixes("Example Show (2025)/Season 1/E01.mkv", domain.MediaTypeTV, "../escape", false, true); got != "Example Show (2025)/Season 1/E01.mkv" {
		t.Fatalf("applyFolderPrefixes 应忽略非法穿越分类，实际 got %q", got)
	}
}
