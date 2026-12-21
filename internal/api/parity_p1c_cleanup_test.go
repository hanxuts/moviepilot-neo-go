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
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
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

func TestParityP1C_D202_HistoryDeleteCloudStrmSidecarsAndCloudSubs(t *testing.T) {
	ctx := context.Background()
	srv, database, _, st, _, _, cleanup := newIssue165Env(t, "")
	defer cleanup()

	tmpDir := t.TempDir()
	strmRoot := filepath.Join(tmpDir, "strm")
	typeDir := filepath.Join(strmRoot, "电视剧")
	catDir := filepath.Join(typeDir, "国产剧")
	showDir := filepath.Join(catDir, "Example Show (2025)", "Season 1")
	if err := os.MkdirAll(showDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// 准备 u115 云端目录缓存与子项：包含 E01 主视频、E01 严格同主干字幕、E01.Special 长主干视频与字幕、以及相邻集 E02 字幕
	_ = database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
		StorageSlug:  "u115",
		RemoteFileID: "500",
		ParentCID:    "100",
		CloudPath:    "/Media/TV/Example Show/Season 1",
		IsDir:        true,
	})
	st.mu.Lock()
	st.u115Children["100"] = append(st.u115Children["100"], map[string]any{"fid": "498", "fn": "TV", "fc": "0", "fs": 0})
	st.u115Children["498"] = []map[string]any{{"fid": "499", "fn": "Example Show", "fc": "0", "fs": 0}}
	st.u115Children["499"] = []map[string]any{{"fid": "500", "fn": "Season 1", "fc": "0", "fs": 0}}
	st.u115ByPath["/Media/TV"] = map[string]any{"file_id": "498", "file_name": "TV", "file_category": "0"}
	st.u115ByPath["/Media/TV/Example Show"] = map[string]any{"file_id": "499", "file_name": "Example Show", "file_category": "0"}
	st.u115ByPath["/Media/TV/Example Show/Season 1"] = map[string]any{"file_id": "500", "file_name": "Season 1", "file_category": "0"}
	st.u115ByPath["/Media/TV/Example Show/Season 1/Show.S01E01.mkv"] = map[string]any{"file_id": "501", "file_name": "Show.S01E01.mkv", "file_category": "1"}
	st.u115Children["500"] = []map[string]any{
		{"fid": "501", "fn": "Show.S01E01.mkv", "fc": "1", "fs": 1000},
		{"fid": "502", "fn": "Show.S01E01.zh.ass", "fc": "1", "fs": 100},
		{"fid": "503", "fn": "Show.S01E01.srt", "fc": "1", "fs": 100},
		{"fid": "504", "fn": "Show.S01E01.Special.mkv", "fc": "1", "fs": 500},
		{"fid": "505", "fn": "Show.S01E01.Special.zh.ass", "fc": "1", "fs": 100},
		{"fid": "506", "fn": "Show.S01E02.zh.ass", "fc": "1", "fs": 100},
	}
	st.mu.Unlock()

	catMatcher, cerr := metainfo.NewCategoryMatcherFromYAML("movie:\n  华语电影:\ntv:\n  国产剧:\n")
	if cerr != nil {
		t.Fatalf("NewCategoryMatcherFromYAML failed: %v", cerr)
	}
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       domain.PathProjector{CloudRoot: "/Media", StrmRoot: strmRoot},
		RedirectBaseURL: "http://example.com/redirect",
		SigningSecret:   "p1c-d202-secret",
		Store:           database,
	})
	srv.deps.StrmWriter = writer
	srv.deps.DefaultStrmRoot = strmRoot
	srv.deps.CategoryMatcher = catMatcher

	strmPath := filepath.Join(showDir, "Show.S01E01.strm")
	_ = os.WriteFile(strmPath, []byte("http://example.com/redirect/1"), 0o644)
	subLocal := filepath.Join(showDir, "Show.S01E01.zh.ass")
	nfoLocal := filepath.Join(showDir, "Show.S01E01.nfo")
	thumbLocal := filepath.Join(showDir, "Show.S01E01-thumb.jpg")
	_ = os.WriteFile(subLocal, []byte("ass"), 0o644)
	_ = os.WriteFile(nfoLocal, []byte("<episodedetails/>"), 0o644)
	_ = os.WriteFile(thumbLocal, []byte("jpg"), 0o644)
	_ = os.WriteFile(filepath.Join(filepath.Dir(showDir), "tvshow.nfo"), []byte("<tvshow/>"), 0o644)

	cloudMain := "/Media/TV/Example Show/Season 1/Show.S01E01.mkv"
	res, err := database.Exec(ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, dest_fileitem, status, type, title)
		VALUES (?, 'local', ?, 'u115', ?, 1, '电视剧', 'Example Show')`,
		"/downloads/Show.S01E01.mkv", cloudMain, `{"fileid":"501"}`)
	if err != nil {
		t.Fatal(err)
	}
	histID, _ := res.LastInsertId()
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     strmPath,
		MediaRelPath: "电视剧/国产剧/Example Show (2025)/Season 1/Show.S01E01.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "501",
		CloudPath:    cloudMain,
		TransferID:   &histID,
		UpdatedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodDelete, "/api/v1/history/transfer?id="+itoa64(histID)+"&deletedest=true", nil)
	rec := httptest.NewRecorder()
	srv.handleHistoryTransferDelete(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"success":true`) {
		t.Fatalf("删除云盘+STRM 历史失败: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 1. 本地 .strm、同主干外挂伴生与空剧集目录应全部清理，但分类根「国产剧」与「电视剧」必须保留
	for _, p := range []string{strmPath, subLocal, nfoLocal, thumbLocal, filepath.Dir(showDir)} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("本地 STRM/伴生/空剧集目录应已清理，实际仍存在: %s", p)
		}
	}
	if _, err := os.Stat(catDir); err != nil {
		t.Fatalf("STRM 二级分类目录「国产剧」不得被误删: %v", err)
	}

	// 2. 云端应删除主文件 501 以及严格同主干字幕 502/503，绝不得误删 504/505（更长主干）或 506（相邻集）
	st.mu.Lock()
	deletedIDs := make(map[string]bool)
	for _, batch := range st.u115DeleteCalls {
		for _, id := range batch {
			deletedIDs[id] = true
		}
	}
	st.mu.Unlock()
	for _, want := range []string{"501", "502", "503"} {
		if !deletedIDs[want] {
			t.Fatalf("期望云端删除 ID %s，实际删除集合=%v", want, deletedIDs)
		}
	}
	for _, forbid := range []string{"504", "505", "506"} {
		if deletedIDs[forbid] {
			t.Fatalf("严禁误删其他视频或相邻集伴生 %s，实际删除集合=%v", forbid, deletedIDs)
		}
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

func TestParityP1C_D802_StorageOpsCloudCacheAndStrmSync(t *testing.T) {
	ctx := context.Background()
	srv, database, ts, st, _, adminToken, cleanup := newIssue165Env(t, "")
	defer cleanup()

	tmpDir := t.TempDir()
	strmRoot := filepath.Join(tmpDir, "strm")
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// 配置 u139 与 u115 映射
	_ = database.SetConfig(ctx, "U115StrmConfig", map[string]any{
		"strm_output_dir":       strmRoot,
		"strm_follow_subtitles": true,
		"custom_mappings": []map[string]any{
			{"storage_slug": "u115", "cloud_dir": "/Inbox", "strm_dir": filepath.Join(strmRoot, "u115"), "enabled": true, "auto_sync": true},
			{"storage_slug": "u139", "cloud_dir": "/Inbox", "strm_dir": filepath.Join(strmRoot, "u139"), "enabled": true, "auto_sync": true},
			{"storage_slug": "u139", "cloud_dir": "/Dest", "strm_dir": filepath.Join(strmRoot, "u139_dest"), "enabled": true, "auto_sync": true},
		},
	})
	writer := strm.NewWriter(strm.WriterConfig{
		Projector:       domain.PathProjector{CloudRoot: "/Inbox", StrmRoot: strmRoot},
		RedirectBaseURL: "http://example.com/redirect",
		SigningSecret:   "p1c-d802-secret",
		Store:           database,
	})
	writer.SetPathGuard([]string{strmRoot, filepath.Join(strmRoot, "u115"), filepath.Join(strmRoot, "u139"), filepath.Join(strmRoot, "u139_dest")}, nil, nil)
	srv.deps.StrmWriter = writer
	srv.deps.DefaultStrmRoot = strmRoot

	// 1. 删除 u115 非空目录 /Inbox/NonEmptyDir -> 清子树 cloud_file_cache + 删本地 .strm 与同主干伴生 + 删 strm_record + 回收空目录
	u115Strm := filepath.Join(strmRoot, "u115", "NonEmptyDir", "child.strm")
	u115Sub := filepath.Join(strmRoot, "u115", "NonEmptyDir", "child.zh.ass")
	if err := os.MkdirAll(filepath.Dir(u115Strm), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(u115Strm, []byte("http://example.com/redirect/u115"), 0o644)
	_ = os.WriteFile(u115Sub, []byte("sub"), 0o644)
	_ = database.UpsertCloudFileCacheBatch(ctx, []db.CloudFileCacheRecord{
		{StorageSlug: "u115", RemoteFileID: "204", ParentCID: "200", CloudPath: "/Inbox/NonEmptyDir", IsDir: true},
		{StorageSlug: "u115", RemoteFileID: "2041", ParentCID: "204", CloudPath: "/Inbox/NonEmptyDir/child.mkv", IsDir: false},
	})
	_ = database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     u115Strm,
		MediaRelPath: "NonEmptyDir/child.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "2041",
		CloudPath:    "/Inbox/NonEmptyDir/child.mkv",
		UpdatedAt:    time.Now().UTC(),
	})

	// 同步放一条越界 strm_record 验证单条安全拦截失败绝不中断同目录合法 .strm 清理
	_ = database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     filepath.Join(tmpDir, "outside", "bad.strm"),
		MediaRelPath: "NonEmptyDir/bad.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "2042",
		CloudPath:    "/Inbox/NonEmptyDir/bad.mkv",
		UpdatedAt:    time.Now().UTC(),
	})

	code, body := doIssue165Req(t, ts.URL, "/api/v1/storage/delete", map[string]any{
		"storage": "u115",
		"fileid":  "204",
		"path":    "/Inbox/NonEmptyDir",
		"type":    "dir",
	}, "jwt", adminToken)
	if code != http.StatusOK || !strings.Contains(string(body), `"success":true`) {
		t.Fatalf("删除 u115 目录失败: code=%d body=%s", code, string(body))
	}
	if rec, _ := database.GetCloudFileCacheByID(ctx, "u115", "2041"); rec != nil {
		t.Fatalf("删除 u115 目录后子孙缓存 2041 必须被清空: %+v", rec)
	}
	if _, err := os.Stat(u115Strm); !os.IsNotExist(err) {
		t.Fatalf("删除 u115 目录后本地 .strm 必须联动删除: %s", u115Strm)
	}
	if _, err := os.Stat(u115Sub); !os.IsNotExist(err) {
		t.Fatalf("删除 u115 目录后同主干伴生字幕必须联动删除: %s", u115Sub)
	}
	if rec, _ := database.GetStrmByPath(ctx, u115Strm); rec != nil {
		t.Fatalf("删除 u115 目录后 strm_record 必须删除: %+v", rec)
	}

	// 2. 重命名 u139 目录 /Inbox/Full139 -> /Inbox/Renamed139 -> 联动迁移本地 .strm 与同主干伴生字幕
	u139OldStrm := filepath.Join(strmRoot, "u139", "Full139", "nested.strm")
	u139OldSub := filepath.Join(strmRoot, "u139", "Full139", "nested.zh.srt")
	if err := os.MkdirAll(filepath.Dir(u139OldStrm), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(u139OldStrm, []byte("http://example.com/redirect/u139"), 0o644)
	_ = os.WriteFile(u139OldSub, []byte("srt"), 0o644)
	_ = database.UpsertCloudFileCacheBatch(ctx, []db.CloudFileCacheRecord{
		{StorageSlug: "u139", RemoteFileID: "d139-full", ParentCID: "d139-inbox", CloudPath: "/Inbox/Full139", IsDir: true},
		{StorageSlug: "u139", RemoteFileID: "f139-sub", ParentCID: "d139-full", CloudPath: "/Inbox/Full139/nested.mkv", IsDir: false},
	})
	_ = database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     u139OldStrm,
		MediaRelPath: "Full139/nested.mkv",
		StorageSlug:  "u139",
		RemoteFileID: "f139-sub",
		CloudPath:    "/Inbox/Full139/nested.mkv",
		UpdatedAt:    time.Now().UTC(),
	})

	code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/rename", map[string]any{
		"storage":  "u139",
		"fileid":   "d139-full",
		"path":     "/Inbox/Full139",
		"type":     "dir",
		"new_name": "Renamed139",
	}, "jwt", adminToken)
	if code != http.StatusOK || !strings.Contains(string(body), `"success":true`) {
		t.Fatalf("重命名 u139 目录失败: code=%d body=%s", code, string(body))
	}
	u139NewStrm := filepath.Join(strmRoot, "u139", "Renamed139", "nested.strm")
	u139NewSub := filepath.Join(strmRoot, "u139", "Renamed139", "nested.zh.srt")
	if _, err := os.Stat(u139NewStrm); err != nil {
		t.Fatalf("重命名 u139 目录后新 .strm 必须生成: %s err=%v", u139NewStrm, err)
	}
	if _, err := os.Stat(u139NewSub); err != nil {
		t.Fatalf("重命名 u139 目录后同主干伴生字幕必须跟随迁移: %s err=%v", u139NewSub, err)
	}
	if _, err := os.Stat(u139OldStrm); !os.IsNotExist(err) {
		t.Fatalf("旧 .strm 必须已清理: %s", u139OldStrm)
	}

	// 3. 移动 u139 文件 /Inbox/b.mkv -> /Dest/b.mkv -> 联动迁移本地 .strm 到 u139_dest
	st.mu.Lock()
	st.u139Children["d139-inbox"] = append(st.u139Children["d139-inbox"], map[string]any{"fileId": "f139-b", "name": "b.mkv", "type": "file", "size": 200})
	st.mu.Unlock()
	u139MoveOld := filepath.Join(strmRoot, "u139", "b.strm")
	if err := os.MkdirAll(filepath.Dir(u139MoveOld), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(u139MoveOld, []byte("http://example.com/redirect/u139-b"), 0o644)
	_ = database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
		StorageSlug: "u139", RemoteFileID: "f139-b", ParentCID: "d139-inbox", CloudPath: "/Inbox/b.mkv", IsDir: false,
	})
	_ = database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     u139MoveOld,
		MediaRelPath: "b.mkv",
		StorageSlug:  "u139",
		RemoteFileID: "f139-b",
		CloudPath:    "/Inbox/b.mkv",
		UpdatedAt:    time.Now().UTC(),
	})

	code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/move", map[string]any{
		"storage":        "u139",
		"fileid":         "f139-b",
		"path":           "/Inbox/b.mkv",
		"type":           "file",
		"target_path":    "/Dest",
		"target_fileid":  "d139-dest",
	}, "jwt", adminToken)
	if code != http.StatusOK || !strings.Contains(string(body), `"success":true`) {
		t.Fatalf("移动 u139 文件失败: code=%d body=%s", code, string(body))
	}
	u139MoveNew := filepath.Join(strmRoot, "u139_dest", "b.strm")
	if _, err := os.Stat(u139MoveNew); err != nil {
		t.Fatalf("移动 u139 文件后新位置 .strm 必须生成: %s err=%v", u139MoveNew, err)
	}
	if _, err := os.Stat(u139MoveOld); !os.IsNotExist(err) {
		t.Fatalf("移动 u139 文件后旧位置 .strm 必须清理: %s", u139MoveOld)
	}
	newRec, err := database.GetStrmByPath(ctx, u139MoveNew)
	if err != nil || newRec == nil || newRec.CloudPath != "/Dest/b.mkv" {
		t.Fatalf("移动后新 strm_record 异常: rec=%+v err=%v", newRec, err)
	}
}

func itoa64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
