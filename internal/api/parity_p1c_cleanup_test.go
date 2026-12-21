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
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestParityP1C_D201_HistoryDeleteCategoryBoundaryAndBDMV(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	libRoot := filepath.Join(tmpDir, "library")

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "p1c_d201.db")})
	if err != nil {
		t.Fatalf("Open db failed: %v", err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}

	_ = database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "main-lib",
			"storage":                 "local",
			"download_path":           filepath.Join(tmpDir, "downloads"),
			"library_storage":         "local",
			"library_path":            libRoot,
			"library_type_folder":     true,
			"library_category_folder": true,
		},
	})

	catMatcher, err := metainfo.NewCategoryMatcherFromYAML("movie:\n  华语电影:\n    original_language: zh\n  其他电影:\ntv:\n  国产剧:\n")
	if err != nil {
		t.Fatalf("NewCategoryMatcherFromYAML failed: %v", err)
	}
	srv := NewServer(Dependencies{
		DB:              database,
		CategoryMatcher: catMatcher,
	})

	// 场景 1：带 .nfo / poster.jpg / 空子目录的最后一部影片，删后回收影片目录，严格保护二级分类「华语电影」与一级类型「电影」
	typeDir := filepath.Join(libRoot, "电影")
	catDir := filepath.Join(typeDir, "华语电影")
	movieDir := filepath.Join(catDir, "Example Film (2024)")
	emptySub := filepath.Join(movieDir, "extrafanart")
	if err := os.MkdirAll(emptySub, 0o755); err != nil {
		t.Fatal(err)
	}
	movieFile := filepath.Join(movieDir, "Example Film (2024).mkv")
	_ = os.WriteFile(movieFile, []byte("video"), 0o644)
	_ = os.WriteFile(filepath.Join(movieDir, "movie.nfo"), []byte("<movie/>"), 0o644)
	_ = os.WriteFile(filepath.Join(movieDir, "poster.jpg"), []byte("img"), 0o644)
	_ = os.WriteFile(filepath.Join(movieDir, ".DS_Store"), []byte("junk"), 0o644)

	res, err := database.Exec(ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, status, type, title)
		VALUES (?, 'local', ?, 'local', 1, '电影', 'Example Film')`,
		filepath.Join(tmpDir, "downloads", "Example.Film.mkv"), movieFile)
	if err != nil {
		t.Fatal(err)
	}
	id1, _ := res.LastInsertId()

	req1 := httptest.NewRequest(http.MethodDelete, "/api/v1/history/transfer?id="+itoa64(id1)+"&deletedest=true", nil)
	rec1 := httptest.NewRecorder()
	srv.handleHistoryTransferDelete(rec1, req1)
	if rec1.Code != http.StatusOK || !strings.Contains(rec1.Body.String(), `"success":true`) {
		t.Fatalf("删除整理历史失败: code=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if _, err := os.Stat(movieDir); !os.IsNotExist(err) {
		t.Fatalf("影片目录含刮削残骸与空子目录应被彻底回收，实际仍存在: %s", movieDir)
	}
	if _, err := os.Stat(catDir); err != nil {
		t.Fatalf("共享二级分类目录绝不得被误删: %s err=%v", catDir, err)
	}
	if _, err := os.Stat(typeDir); err != nil {
		t.Fatalf("一级类型目录绝不得被误删: %s err=%v", typeDir, err)
	}

	// 场景 2：自定义未登记分类目录（无刮削图）+ BDMV 子目录删除后向上回收影片父目录，仍保护自定义分类目录
	customCatDir := filepath.Join(typeDir, "自定义精选")
	bdmvMovieDir := filepath.Join(customCatDir, "Example Disc (2025)")
	bdmvDir := filepath.Join(bdmvMovieDir, "BDMV")
	if err := os.MkdirAll(filepath.Join(bdmvDir, "STREAM"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(bdmvDir, "index.bdmv"), []byte("bdmv"), 0o644)
	_ = os.WriteFile(filepath.Join(bdmvMovieDir, "movie.nfo"), []byte("<movie/>"), 0o644)

	res2, err := database.Exec(ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, status, type, title)
		VALUES (?, 'local', ?, 'local', 1, '电影', 'Example Disc')`,
		filepath.Join(tmpDir, "downloads", "Example.Disc"), bdmvDir)
	if err != nil {
		t.Fatal(err)
	}
	id2, _ := res2.LastInsertId()

	req2 := httptest.NewRequest(http.MethodDelete, "/api/v1/history/transfer?id="+itoa64(id2)+"&deletedest=true", nil)
	rec2 := httptest.NewRecorder()
	srv.handleHistoryTransferDelete(rec2, req2)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `"success":true`) {
		t.Fatalf("删除 BDMV 整理历史失败: code=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if _, err := os.Stat(bdmvMovieDir); !os.IsNotExist(err) {
		t.Fatalf("BDMV 删完后其上层影片目录应被安全回收，实际仍存在: %s", bdmvMovieDir)
	}
	if _, err := os.Stat(customCatDir); err != nil {
		t.Fatalf("开启 library_category_folder 时的自定义二级分类目录不得被误删: %s err=%v", customCatDir, err)
	}
}
func TestParityP1C_D203_HistoryDeleteDownloadFilesAndEvent(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dlDir := filepath.Join(tmpDir, "downloads")
	if err := os.MkdirAll(dlDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(dlDir, "Example.Movie.2025.mkv")
	_ = os.WriteFile(srcFile, []byte("source"), 0o644)

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "p1c_d203_api.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	bus := eventbus.New(16)
	var (
		evMu   sync.Mutex
		events []domain.Event
	)
	unsub := bus.Subscribe(domain.EventDownloadFileDeleted, func(_ context.Context, ev domain.Event) {
		evMu.Lock()
		events = append(events, ev)
		evMu.Unlock()
	})
	defer unsub()

	srv := NewServer(Dependencies{DB: database, Bus: bus})

	// 1. handleHistoryTransferDelete (deletesrc=true) 实际删源 -> 清 downloadfiles + 发布 EventDownloadFileDeleted
	const h1 = "aaaa111122223333444455556666777788889999"
	_, _ = database.Exec(ctx, `INSERT INTO downloadfiles (downloader, download_hash, fullpath, state) VALUES ('qb', ?, ?, 1)`, h1, srcFile)
	res, err := database.Exec(ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, download_hash, status, type, title)
		VALUES (?, 'local', '/media/Example.mkv', 'local', ?, 1, '电影', 'Example')`, srcFile, h1)
	if err != nil {
		t.Fatal(err)
	}
	tid, _ := res.LastInsertId()

	req1 := httptest.NewRequest(http.MethodDelete, "/api/v1/history/transfer?id="+itoa64(tid)+"&deletesrc=true", nil)
	rec1 := httptest.NewRecorder()
	srv.handleHistoryTransferDelete(rec1, req1)
	if rec1.Code != http.StatusOK || !strings.Contains(rec1.Body.String(), `"success":true`) {
		t.Fatalf("deletesrc 失败: code=%d body=%s", rec1.Code, rec1.Body.String())
	}
	var cnt int64
	_ = database.QueryRow(ctx, `SELECT COUNT(*) FROM downloadfiles WHERE download_hash = ?`, h1).Scan(&cnt)
	if cnt != 0 {
		t.Fatalf("deletesrc 后关联 downloadfiles 应为 0，实际 %d", cnt)
	}

	// 2. handleHistoryDownloadDelete (JSON body 兼容) -> 清孤儿 downloadfiles + 发布 EventDownloadFileDeleted
	const h2 = "bbbb111122223333444455556666777788889999"
	dlHistID, err := database.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
		Path:         dlDir,
		Type:         "电影",
		Title:        "Example Two",
		Downloader:   "qb",
		DownloadHash: h2,
		TorrentName:  "Example.Two.2025",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = database.Exec(ctx, `INSERT INTO downloadfiles (downloader, download_hash, fullpath, state) VALUES ('qb', ?, ?, 1)`, h2, filepath.Join(dlDir, "two.mkv"))

	bodyBytes, _ := json.Marshal(map[string]any{"id": dlHistID})
	req2 := httptest.NewRequest(http.MethodDelete, "/api/v1/history/download", bytes.NewReader(bodyBytes))
	rec2 := httptest.NewRecorder()
	srv.handleHistoryDownloadDelete(rec2, req2)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), `"success":true`) {
		t.Fatalf("handleHistoryDownloadDelete 失败: code=%d body=%s", rec2.Code, rec2.Body.String())
	}
	_ = database.QueryRow(ctx, `SELECT COUNT(*) FROM downloadfiles WHERE download_hash = ?`, h2).Scan(&cnt)
	if cnt != 0 {
		t.Fatalf("删下载历史后孤儿 downloadfiles 应为 0，实际 %d", cnt)
	}

	_ = bus.WaitIdle(ctx)
	evMu.Lock()
	gotCount := len(events)
	evMu.Unlock()
	if gotCount != 2 {
		t.Fatalf("期望发布 2 条 EventDownloadFileDeleted 事件，实际 %d", gotCount)
	}
}

func itoa64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
