package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func openPluginLibraryTestEnv(t *testing.T, extraEnv map[string]string) (*Server, *db.DB, *pluginLibraryAdapter, *pluginDirectoryAdapter) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3811,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "library_bridge.db"),
		DBWALEnable:                      true,
		SecretKey:                        "lib_test_secret_key_001",
		ResourceSecretKey:                "lib_test_res_secret_001",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: boot.DBSQLitePath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	for k, v := range extraEnv {
		if err := database.SetConfig(ctx, "Env:"+k, v); err != nil {
			t.Fatalf("写入 Env:%s 失败: %v", k, err)
		}
	}

	cfgMgr := config.NewManager(boot, database)
	msMgr := mediaserver.NewManager(time.Second, nil)
	t.Cleanup(func() { _ = msMgr.Close(context.Background()) })
	srv := NewServer(Dependencies{
		Config:      cfgMgr,
		DB:          database,
		MediaServer: msMgr,
	})
	dirAdapter := &pluginDirectoryAdapter{db: database}
	libAdapter := &pluginLibraryAdapter{
		db:         database,
		ms:         msMgr,
		cfg:        cfgMgr,
		signSecret: boot.ResourceSecretKey,
	}
	return srv, database, libAdapter, dirAdapter
}

func insertTransferHistoryRow(t *testing.T, database *db.DB, dest, destStorage, mtype, title, year string, tmdbID int, seasons, episodes, image, date string, size int64, pickCode string) int64 {
	t.Helper()
	ctx := context.Background()
	destItemMap := map[string]any{"path": dest, "size": size}
	if pickCode != "" {
		destItemMap["pickcode"] = pickCode
	}
	destItemJSON, _ := json.Marshal(destItemMap)
	res, err := database.Exec(ctx, `
		INSERT INTO transferhistory (
			src, src_storage, dest, dest_storage, dest_fileitem,
			type, title, year, tmdbid, seasons, episodes, image, status, date
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		"/downloads/"+filepath.Base(dest),
		"local",
		dest,
		destStorage,
		string(destItemJSON),
		mtype,
		title,
		year,
		tmdbID,
		seasons,
		episodes,
		image,
		true,
		date,
	)
	if err != nil {
		t.Fatalf("写入 transferhistory 失败: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("读取 transferhistory id 失败: %v", err)
	}
	return id
}

func TestPluginLibraryAggregationPagination60PlusWorksAndNoPathLeak(t *testing.T) {
	ctx := context.Background()
	_, database, libAdapter, dirAdapter := openPluginLibraryTestEnv(t, nil)

	// 故意使用本机并不存在的虚拟路径，证明完全基于宿主数据库记录聚合、绝不触发磁盘扫盘
	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{"name": "电影库", "storage": "local", "library_storage": "local", "library_path": "/virtual-lib/movies", "media_type": "电影", "enabled": true},
		{"name": "剧集库", "storage": "local", "library_storage": "local", "library_path": "/virtual-lib/tv", "media_type": "电视剧", "enabled": true},
	}); err != nil {
		t.Fatalf("写入 Directories 失败: %v", err)
	}

	// 写入 65 部电影（其中 5 部无 TMDB ID）+ 65 部剧集（每部含 2 集）
	for i := 1; i <= 65; i++ {
		tmdbID := 10000 + i
		if i > 60 {
			tmdbID = 0 // 无 TMDB ID，验证确定性稳定 ID 且不伪造元数据
		}
		year := fmt.Sprintf("%d", 2000+(i%25))
		// 故意制造部分并列时间戳以验证稳定次级排序
		ts := fmt.Sprintf("2026-12-%02d 10:00:00", 1+(i%10))
		insertTransferHistoryRow(t, database,
			fmt.Sprintf("/virtual-lib/movies/Movie_%03d (%s)/Movie_%03d.mkv", i, year, i),
			"local", "电影", fmt.Sprintf("星海电影 %03d", i), year, tmdbID, "", "",
			fmt.Sprintf("/mv_%03d.jpg", i), ts, 2_000_000+int64(i), "",
		)
	}
	for i := 1; i <= 65; i++ {
		tmdbID := 20000 + i
		if i > 60 {
			tmdbID = 0
		}
		year := fmt.Sprintf("%d", 2010+(i%15))
		ts := fmt.Sprintf("2026-12-%02d 11:00:00", 1+(i%10))
		for ep := 1; ep <= 2; ep++ {
			insertTransferHistoryRow(t, database,
				fmt.Sprintf("/virtual-lib/tv/Show_%03d (%s)/Season 01/S01E%02d.mkv", i, year, ep),
				"local", "电视剧", fmt.Sprintf("银河剧集 %03d", i), year, tmdbID, "S01", fmt.Sprintf("E%02d", ep),
				fmt.Sprintf("https://image.tmdb.org/t/p/w500/tv_%03d.jpg", i), ts, 1_000_000+int64(ep), "",
			)
		}
	}

	allowedDirs, err := dirAdapter.ListDirectories(ctx)
	if err != nil {
		t.Fatalf("读取授权目录失败: %v", err)
	}
	rctx := pluginhost.LibraryRequestContext{PluginID: "SubtitlePlug", AllowedDirs: allowedDirs}

	// 1. 全量 130 部作品按每页 30 项连续翻页：验证零重复、零漏项、零物理路径泄露
	seenIDs := make(map[string]struct{}, 130)
	for page := 1; page <= 5; page++ {
		res, err := libAdapter.ListLibraryMedia(ctx, rctx, pluginsdk.LibraryMediaQuery{
			Page:     page,
			PageSize: 30,
		})
		if err != nil {
			t.Fatalf("第 %d 页查询失败: %v", page, err)
		}
		if res.Total != 130 {
			t.Fatalf("期望总数 130，实际 %d", res.Total)
		}
		if res.Source != "transfer_history" {
			t.Fatalf("期望 Source=transfer_history，实际 %q", res.Source)
		}
		wantHasMore := page < 5
		if res.HasMore != wantHasMore {
			t.Fatalf("第 %d 页 HasMore=%v，期望 %v", page, res.HasMore, wantHasMore)
		}
		rawJSON, _ := json.Marshal(res)
		jsonStr := string(rawJSON)
		for _, forbidden := range []string{"/virtual-lib/", ".mkv", "/downloads/", "Movie_001.mkv"} {
			if strings.Contains(jsonStr, forbidden) {
				t.Fatalf("作品列表响应严禁泄露物理路径片段 %q: %s", forbidden, jsonStr)
			}
		}
		for _, item := range res.Items {
			if item.MediaID == "" {
				t.Fatalf("作品缺少 MediaID: %+v", item)
			}
			if _, dup := seenIDs[item.MediaID]; dup {
				t.Fatalf("跨页出现重复 MediaID: %s", item.MediaID)
			}
			seenIDs[item.MediaID] = struct{}{}
			if item.TMDBID == 0 && !strings.HasPrefix(item.MediaID, "work:") {
				t.Fatalf("无 TMDB ID 作品应使用确定性 work: ID 且不伪造 TMDB ID: %+v", item)
			}
			if item.TMDBID > 0 && !strings.HasPrefix(item.MediaID, "tmdb:") {
				t.Fatalf("有 TMDB ID 作品应优先使用 tmdb: ID: %+v", item)
			}
		}
	}
	if len(seenIDs) != 130 {
		t.Fatalf("连续翻页后去重总数应为 130，实际 %d", len(seenIDs))
	}

	// 2. 类型筛选 movie / tv 各自 65 部
	moviePage, err := libAdapter.ListLibraryMedia(ctx, rctx, pluginsdk.LibraryMediaQuery{Type: "movie", Page: 1, PageSize: 30})
	if err != nil || moviePage.Total != 65 || len(moviePage.Items) != 30 || !moviePage.HasMore {
		t.Fatalf("movie 类型筛选异常: %+v err=%v", moviePage, err)
	}
	tvPage, err := libAdapter.ListLibraryMedia(ctx, rctx, pluginsdk.LibraryMediaQuery{Type: "tv", Page: 3, PageSize: 30})
	if err != nil || tvPage.Total != 65 || len(tvPage.Items) != 5 || tvPage.HasMore {
		t.Fatalf("tv 类型第 3 页异常: %+v err=%v", tvPage, err)
	}

	// 3. 关键词与年份过滤
	kwPage, err := libAdapter.ListLibraryMedia(ctx, rctx, pluginsdk.LibraryMediaQuery{Query: "星海电影 062", Page: 1, PageSize: 30})
	if err != nil || kwPage.Total != 1 || len(kwPage.Items) != 1 || kwPage.Items[0].TMDBID != 0 {
		t.Fatalf("关键词搜索无 TMDB 作品异常: %+v err=%v", kwPage, err)
	}
	stableID1 := kwPage.Items[0].MediaID
	kwPage2, err := libAdapter.ListLibraryMedia(ctx, rctx, pluginsdk.LibraryMediaQuery{Query: "星海电影 062", Page: 1, PageSize: 30})
	if err != nil || len(kwPage2.Items) != 1 || kwPage2.Items[0].MediaID != stableID1 {
		t.Fatalf("无 TMDB 作品 MediaID 必须稳定一致: %q vs %+v", stableID1, kwPage2)
	}
}

func TestPluginLibraryTargetsMultiSeasonVersionsAndStorageTypes(t *testing.T) {
	ctx := context.Background()
	_, database, libAdapter, dirAdapter := openPluginLibraryTestEnv(t, nil)

	localRoot := filepath.Join(t.TempDir(), "local_tv")
	strmRoot := filepath.Join(t.TempDir(), "strm_tv")
	localFile := filepath.Join(localRoot, "DemoShow (2024)", "Season 01", "DemoShow.S01E01.1080p.mkv")
	strmFile := filepath.Join(strmRoot, "DemoShow (2024)", "Season 01", "DemoShow.S01E02.strm")
	if err := os.MkdirAll(filepath.Dir(localFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(strmFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localFile, []byte("LOCAL-MKV-PAYLOAD"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strmFile, []byte("http://example.invalid/stream/s01e02"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{"name": "本地剧集", "storage": "local", "library_storage": "local", "library_path": localRoot, "media_type": "电视剧", "enabled": true},
		{"name": "云盘剧集", "storage": "u115", "library_storage": "u115", "library_path": "/cloud/tv", "strm_dir": strmRoot, "media_type": "电视剧", "enabled": true},
	}); err != nil {
		t.Fatalf("写入 Directories 失败: %v", err)
	}

	// 同集多版本：S01E01 本地 1080p + S01E01 云盘 2160p
	insertTransferHistoryRow(t, database, localFile, "local", "电视剧", "多季测试剧", "2024", 99881, "S01", "E01", "/show.jpg", "2026-12-10 10:00:00", 1111, "")
	tidCloud1 := insertTransferHistoryRow(t, database, "/cloud/tv/DemoShow (2024)/Season 01/DemoShow.S01E01.2160p.mkv", "u115", "电视剧", "多季测试剧", "2024", 99881, "S01", "E01", "/show.jpg", "2026-12-10 11:00:00", 4444, "")
	if _, err := database.Exec(ctx, `
		INSERT INTO strm_record (strm_path, media_rel_path, storage_slug, remote_file_id, pick_code, cloud_path, file_size, source, transfer_id, cloud_uploaded)
		VALUES (?, ?, 'u115', 'fid_s01e01_4k', 'pc_safe_s01e01', ?, 4444, 'organize', ?, 1)
	`, filepath.Join(strmRoot, "DemoShow (2024)", "Season 01", "DemoShow.S01E01.2160p.strm"), "DemoShow (2024)/Season 01/DemoShow.S01E01.2160p.mkv", "/cloud/tv/DemoShow (2024)/Season 01/DemoShow.S01E01.2160p.mkv", tidCloud1); err != nil {
		t.Fatalf("写入 strm_record 失败: %v", err)
	}

	// S01E02 本地 STRM 目标
	insertTransferHistoryRow(t, database, strmFile, "local", "电视剧", "多季测试剧", "2024", 99881, "S01", "E02", "/show.jpg", "2026-12-10 12:00:00", 64, "pc_safe_s01e02")
	// S02E01 云盘目标（故意模拟带污染字样 pick_code 被清洗掉）
	insertTransferHistoryRow(t, database, "/cloud/tv/DemoShow (2024)/Season 02/DemoShow.S02E01.mkv", "u115", "电视剧", "多季测试剧", "2024", 99881, "S02", "E01", "/show.jpg", "2026-12-11 09:00:00", 3333, "https://evil.example/direct?cookie=secret")

	allowedDirs, err := dirAdapter.ListDirectories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rctx := pluginhost.LibraryRequestContext{PluginID: "SubtitlePlug", AllowedDirs: allowedDirs}

	mediaPage, err := libAdapter.ListLibraryMedia(ctx, rctx, pluginsdk.LibraryMediaQuery{Type: "tv"})
	if err != nil || len(mediaPage.Items) != 1 {
		t.Fatalf("剧集聚合结果异常: %+v err=%v", mediaPage, err)
	}
	work := mediaPage.Items[0]
	if work.MediaID != "tmdb:tv:99881" || work.FileCount != 4 || work.SeasonCount != 2 || len(work.Seasons) != 2 || work.Seasons[0] != 1 || work.Seasons[1] != 2 {
		t.Fatalf("多季聚合统计异常: %+v", work)
	}

	// 查询第 1 季目标：应含 S01E01 本地版、S01E01 云盘版与 S01E02 STRM 版共 3 项
	s1 := 1
	s1Page, err := libAdapter.ListLibraryTargets(ctx, rctx, pluginsdk.LibraryTargetQuery{
		MediaID:  work.MediaID,
		Season:   &s1,
		Page:     1,
		PageSize: 100,
	})
	if err != nil || s1Page.Total != 3 || len(s1Page.Items) != 3 {
		t.Fatalf("第 1 季 targets 异常: %+v err=%v", s1Page, err)
	}

	var sawLocal, sawCloud, sawStrm bool
	for _, item := range s1Page.Items {
		if item.FileID == "" {
			t.Fatalf("目标缺少 FileID: %+v", item)
		}
		if item.Storage == "local" && !item.IsSTRM && item.Path == filepath.ToSlash(localFile) {
			sawLocal = true
		}
		if item.Storage == "u115" && !item.IsSTRM && item.PickCode == "pc_safe_s01e01" {
			sawCloud = true
		}
		if item.Storage == "local" && item.IsSTRM && item.Path == filepath.ToSlash(strmFile) {
			sawStrm = true
		}
	}
	if !sawLocal || !sawCloud || !sawStrm {
		t.Fatalf("未同时包含本地/云盘/STRM 目标: local=%v cloud=%v strm=%v items=%+v", sawLocal, sawCloud, sawStrm, s1Page.Items)
	}

	// 查询第 2 季目标：验证污染的 URL/cookie 形态 pick_code 被彻底过滤为空
	s2 := 2
	s2Page, err := libAdapter.ListLibraryTargets(ctx, rctx, pluginsdk.LibraryTargetQuery{
		MediaID: work.MediaID,
		Season:  &s2,
	})
	if err != nil || s2Page.Total != 1 || len(s2Page.Items) != 1 {
		t.Fatalf("第 2 季 targets 异常: %+v err=%v", s2Page, err)
	}
	if s2Page.Items[0].PickCode != "" {
		t.Fatalf("绝不能在 PickCode 中泄露直链或 Cookie: %q", s2Page.Items[0].PickCode)
	}

	// 分页一致性（每页 2 项）
	p1, err := libAdapter.ListLibraryTargets(ctx, rctx, pluginsdk.LibraryTargetQuery{MediaID: work.MediaID, Page: 1, PageSize: 2})
	if err != nil || len(p1.Items) != 2 || !p1.HasMore {
		t.Fatalf("targets 第 1 页异常: %+v err=%v", p1, err)
	}
	p2, err := libAdapter.ListLibraryTargets(ctx, rctx, pluginsdk.LibraryTargetQuery{MediaID: work.MediaID, Page: 2, PageSize: 2})
	if err != nil || len(p2.Items) != 2 || p2.HasMore {
		t.Fatalf("targets 第 2 页异常: %+v err=%v", p2, err)
	}
	if p1.Items[0].FileID == p2.Items[0].FileID || p1.Items[1].FileID == p2.Items[0].FileID {
		t.Fatalf("targets 翻页出现重复项: p1=%+v p2=%+v", p1.Items, p2.Items)
	}

	// 验证返回的本地目标可直接透传给既有存储读取网关读取真实文件内容
	storageAdapter := &pluginStorageAdapter{db: database}
	var localTarget pluginsdk.LibraryTargetItem
	for _, it := range s1Page.Items {
		if it.Storage == "local" && !it.IsSTRM {
			localTarget = it
			break
		}
	}
	readRes, err := storageAdapter.OpenRead(ctx, pluginhost.StorageReadRequest{
		Storage:  localTarget.Storage,
		Path:     localTarget.Path,
		PickCode: localTarget.PickCode,
		Mode:     "stream",
	})
	if err != nil || readRes == nil || readRes.Stream == nil {
		t.Fatalf("使用 targets 字段调用 OpenRead 失败: res=%+v err=%v", readRes, err)
	}
	defer readRes.Stream.Close()
	gotBytes, err := io.ReadAll(readRes.Stream)
	if err != nil || string(gotBytes) != "LOCAL-MKV-PAYLOAD" {
		t.Fatalf("读取本地目标流内容不符: %q err=%v", string(gotBytes), err)
	}
}

func TestPluginLibraryDirectoryBoundaryAndImmediateRevocation(t *testing.T) {
	ctx := context.Background()
	_, database, libAdapter, dirAdapter := openPluginLibraryTestEnv(t, nil)

	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{"name": "已授权A", "storage": "local", "library_storage": "local", "library_path": "/media/allowed", "media_type": "电影", "enabled": true},
		{"name": "已授权B", "storage": "local", "library_storage": "local", "library_path": "/media/extra", "media_type": "电影", "enabled": true},
	}); err != nil {
		t.Fatal(err)
	}

	// 合法目录 A、B，以及同前缀越权目录 /media/allowed2、未授权目录 /media/secret、路径穿越 ../
	insertTransferHistoryRow(t, database, "/media/allowed/FilmA/FilmA.mkv", "local", "电影", "授权电影A", "2024", 501, "", "", "/a.jpg", "2026-12-10 10:00:00", 1000, "")
	insertTransferHistoryRow(t, database, "/media/extra/FilmB/FilmB.mkv", "local", "电影", "授权电影B", "2024", 502, "", "", "/b.jpg", "2026-12-10 11:00:00", 1000, "")
	insertTransferHistoryRow(t, database, "/media/allowed2/EvilPrefix/Evil.mkv", "local", "电影", "同前缀越权电影", "2024", 503, "", "", "/c.jpg", "2026-12-10 12:00:00", 1000, "")
	insertTransferHistoryRow(t, database, "/media/secret/Private/Private.mkv", "local", "电影", "私有越权电影", "2024", 504, "", "", "/d.jpg", "2026-12-10 13:00:00", 1000, "")
	insertTransferHistoryRow(t, database, "/media/allowed/../secret/Escape.mkv", "local", "电影", "路径穿越电影", "2024", 505, "", "", "/e.jpg", "2026-12-10 14:00:00", 1000, "")

	dirs1, err := dirAdapter.ListDirectories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rctx1 := pluginhost.LibraryRequestContext{PluginID: "PlugBoundary", AllowedDirs: dirs1}
	page1, err := libAdapter.ListLibraryMedia(ctx, rctx1, pluginsdk.LibraryMediaQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if page1.Total != 2 {
		t.Fatalf("仅应返回 2 部合法授权目录作品（排除同前缀/未授权/路径穿越），实际 total=%d items=%+v", page1.Total, page1.Items)
	}

	// 实时撤销目录 B（禁用 enabled=false），验证无需重启、无缓存残留，立即不可见
	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{"name": "已授权A", "storage": "local", "library_storage": "local", "library_path": "/media/allowed", "media_type": "电影", "enabled": true},
		{"name": "已授权B", "storage": "local", "library_storage": "local", "library_path": "/media/extra", "media_type": "电影", "enabled": false},
	}); err != nil {
		t.Fatal(err)
	}

	dirs2, err := dirAdapter.ListDirectories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rctx2 := pluginhost.LibraryRequestContext{PluginID: "PlugBoundary", AllowedDirs: dirs2}
	page2, err := libAdapter.ListLibraryMedia(ctx, rctx2, pluginsdk.LibraryMediaQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if page2.Total != 1 || page2.Items[0].MediaID != "tmdb:movie:501" {
		t.Fatalf("撤销目录 B 后应立刻只剩电影 A，实际: %+v", page2.Items)
	}
	revokedTargets, err := libAdapter.ListLibraryTargets(ctx, rctx2, pluginsdk.LibraryTargetQuery{MediaID: "tmdb:movie:502"})
	if err != nil {
		t.Fatal(err)
	}
	if revokedTargets.Total != 0 || len(revokedTargets.Items) != 0 {
		t.Fatalf("撤销目录 B 后查询其 targets 必须立刻返回空，实际: %+v", revokedTargets)
	}

	// 全部撤销授权目录：Fail-Closed 返回空
	rctxEmpty := pluginhost.LibraryRequestContext{PluginID: "PlugBoundary", AllowedDirs: nil}
	emptyPage, err := libAdapter.ListLibraryMedia(ctx, rctxEmpty, pluginsdk.LibraryMediaQuery{})
	if err != nil || emptyPage.Total != 0 || len(emptyPage.Items) != 0 {
		t.Fatalf("无授权目录时应 Fail-Closed 返回空，实际: %+v err=%v", emptyPage, err)
	}
}

func TestPluginArtworkResolveAndSandboxSignedProxySecurity(t *testing.T) {
	ctx := context.Background()

	var tmdbHits atomic.Int32
	tmdbUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tmdbHits.Add(1)
		switch r.URL.Path {
		case "/t/p/w500/valid_poster.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("PNG-TMDB-ARTWORK-DATA"))
		case "/t/p/w500/bad_svg.png":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = w.Write([]byte("<svg></svg>"))
		case "/t/p/w500/bad_html.jpg":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>xss</html>"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer tmdbUpstream.Close()

	embyUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Emby-Token") != "secret_emby_api_key_999" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if strings.Contains(r.URL.Path, "/Items/emby_item_77/Images/Primary") {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write([]byte("JPEG-EMBY-ARTWORK-DATA"))
			return
		}
		http.NotFound(w, r)
	}))
	defer embyUpstream.Close()

	srv, database, libAdapter, dirAdapter := openPluginLibraryTestEnv(t, map[string]string{
		"TMDB_IMAGE_DOMAIN":                  tmdbUpstream.URL,
		"IMAGE_PROXY_ALLOWED_PRIVATE_RANGES": `["127.0.0.1/32"]`,
	})
	t.Cleanup(func() { srv.ClearRuntimeCaches() })

	// 挂载测试 Emby 实例并写入 mediaserveritem
	if _, err := srv.deps.MediaServer.Register(mediaserver.ServerConfig{
		Name:    "TestEmby",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embyUpstream.URL,
		APIKey:  "secret_emby_api_key_999",
		Enabled: true,
	}); err != nil {
		t.Fatalf("注册测试 Emby 实例失败: %v", err)
	}
	if _, err := database.Exec(ctx, `
		INSERT INTO mediaserveritem (server, library, item_id, item_type, title, year, tmdbid, imdbid, path, note, lst_mod_date)
		VALUES ('TestEmby', 'Movies', 'emby_item_77', '电影', '媒体服电影', '2025', 88001, 'tt88001', '/lib/movies/Film.mkv', '{"primary_image_tag":"tag_ok_77"}', '2026-12-10 12:00:00')
	`); err != nil {
		t.Fatalf("写入 mediaserveritem 失败: %v", err)
	}
	if err := database.SetConfig(ctx, "Directories", []map[string]any{
		{"name": "电影库", "storage": "local", "library_storage": "local", "library_path": "/lib/movies", "media_type": "电影", "enabled": true},
	}); err != nil {
		t.Fatal(err)
	}
	insertTransferHistoryRow(t, database, "/lib/movies/Film.mkv", "local", "电影", "媒体服电影", "2025", 88001, "", "", "", "2026-12-10 12:00:00", 2048, "")

	dirs, err := dirAdapter.ListDirectories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rctx := pluginhost.LibraryRequestContext{PluginID: "CommunityIframePlug", AllowedDirs: dirs}

	// 0. 验证 mediaserveritem 补全受控封面引用（不含内网地址与 API Key）
	page, err := libAdapter.ListLibraryMedia(ctx, rctx, pluginsdk.LibraryMediaQuery{})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("mediaserver 补全查询异常: %+v err=%v", page, err)
	}
	if page.Source != "transfer_history+mediaserver" || page.Items[0].IMDBID != "tt88001" {
		t.Fatalf("应由 mediaserveritem 补全 Source 与 IMDBID: %+v", page)
	}
	msArtworkRef := page.Items[0].ArtworkRef
	if !strings.HasPrefix(msArtworkRef, "ms://TestEmby/emby_item_77?") ||
		strings.Contains(msArtworkRef, "secret_emby_api_key_999") ||
		strings.Contains(msArtworkRef, "127.0.0.1") {
		t.Fatalf("受控媒体服务器封面引用不安全或格式错误: %q", msArtworkRef)
	}

	// 1. TMDB 封面解析 + 无 Cookie / 无 Bearer 直接拉图 + 缓存复用 + 安全响应头断言
	tmdbResolved, err := libAdapter.ResolveLibraryArtwork(ctx, rctx, pluginsdk.ResolveLibraryArtworkRequest{
		ArtworkRef: "/valid_poster.png",
		Width:      500,
	})
	if err != nil || !strings.HasPrefix(tmdbResolved.URL, "/api/v1/plugin/artwork?token=") || tmdbResolved.ExpiresAt <= time.Now().Unix() {
		t.Fatalf("TMDB 封面解析异常: %+v err=%v", tmdbResolved, err)
	}

	req1 := httptest.NewRequest(http.MethodGet, tmdbResolved.URL, nil) // 无 Cookie、无 Authorization
	rec1 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK || rec1.Body.String() != "PNG-TMDB-ARTWORK-DATA" {
		t.Fatalf("无 Cookie 拉取 TMDB 封面失败: status=%d body=%q", rec1.Code, rec1.Body.String())
	}
	if rec1.Header().Get("Content-Type") != "image/png" ||
		rec1.Header().Get("X-Content-Type-Options") != "nosniff" ||
		rec1.Header().Get("Cross-Origin-Resource-Policy") != "cross-origin" ||
		!strings.HasPrefix(rec1.Header().Get("Cache-Control"), "private, max-age=") {
		t.Fatalf("封面安全响应头不符合要求: %+v", rec1.Header())
	}

	// 第二次拉图应命中宿主内存缓存，不再请求上游
	req2 := httptest.NewRequest(http.MethodGet, tmdbResolved.URL, nil)
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || tmdbHits.Load() != 1 {
		t.Fatalf("期望命中宿主缓存（hits=1），实际 status=%d hits=%d", rec2.Code, tmdbHits.Load())
	}

	// 2. 受控 mediaserveritem 封面解析 + 无 Cookie 直接拉图成功（且不泄露密钥）
	msResolved, err := libAdapter.ResolveLibraryArtwork(ctx, rctx, pluginsdk.ResolveLibraryArtworkRequest{
		ArtworkRef: msArtworkRef,
		Width:      480,
	})
	if err != nil || !strings.HasPrefix(msResolved.URL, "/api/v1/plugin/artwork?token=") {
		t.Fatalf("mediaserver 封面解析失败: %+v err=%v", msResolved, err)
	}
	msReq := httptest.NewRequest(http.MethodGet, msResolved.URL, nil)
	msRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(msRec, msReq)
	if msRec.Code != http.StatusOK || msRec.Body.String() != "JPEG-EMBY-ARTWORK-DATA" {
		t.Fatalf("无 Cookie 拉取媒体服务器封面失败: status=%d body=%q", msRec.Code, msRec.Body.String())
	}
	if msRec.Header().Get("X-Content-Type-Options") != "nosniff" || msRec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("媒体服务器封面响应头异常: %+v", msRec.Header())
	}

	// 不存在的 mediaserveritem / 空引用：安全返回空 URL
	missingMS, err := libAdapter.ResolveLibraryArtwork(ctx, rctx, pluginsdk.ResolveLibraryArtworkRequest{
		ArtworkRef: "ms://TestEmby/nonexistent_999?type=Primary",
	})
	if err != nil || missingMS.URL != "" {
		t.Fatalf("不存在的媒体服务器条目应安全返回空 URL: %+v err=%v", missingMS, err)
	}
	emptyRes, err := libAdapter.ResolveLibraryArtwork(ctx, rctx, pluginsdk.ResolveLibraryArtworkRequest{})
	if err != nil || emptyRes.URL != "" {
		t.Fatalf("空引用应返回空 URL: %+v err=%v", emptyRes, err)
	}

	// 3. 篡改签名、缺 token、过期签名、跨用途令牌均拒绝 401
	badCases := []struct {
		name string
		url  string
	}{
		{"缺少 token", "/api/v1/plugin/artwork"},
		{"篡改签名", tmdbResolved.URL + "tampered"},
	}
	expiredRawTok := buildSignedArtworkTokenForTest(srv.pluginArtworkSecret(), pluginArtworkClaims{
		Purpose: pluginArtworkPurpose,
		Kind:    "tmdb",
		Path:    "/valid_poster.png",
		Width:   500,
		Exp:     time.Now().Add(-2 * time.Minute).Unix(),
	})
	badCases = append(badCases, struct {
		name string
		url  string
	}{"过期签名", "/api/v1/plugin/artwork?token=" + url.QueryEscape(expiredRawTok)})

	storageStreamTok, _, _ := SignPluginStorageStreamToken(srv.pluginArtworkSecret(), "u115", "pc1", "/a.mkv", "a.mkv", time.Minute)
	badCases = append(badCases, struct {
		name string
		url  string
	}{"跨用途存储流令牌", "/api/v1/plugin/artwork?token=" + url.QueryEscape(storageStreamTok)})

	for _, tc := range badCases {
		req := httptest.NewRequest(http.MethodGet, tc.url, nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Fatalf("用例 %q 应拒绝 401/403，实际 %d body=%q", tc.name, rec.Code, rec.Body.String())
		}
	}

	// 4. 非法外链 / SSRF 目标 / 路径穿越 / 危险协议：ResolveLibraryArtwork 必须策略拒绝，绝不签发 URL
	dangerousRefs := []string{
		"https://evil.example.com/poster.jpg",
		"http://127.0.0.1:8080/internal.png",
		"http://169.254.169.254/latest/meta-data/",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"../../etc/passwd",
		"/../secret.jpg",
		"ms://TestEmby/..%2Fsecret?type=Primary",
	}
	for _, badRef := range dangerousRefs {
		res, err := libAdapter.ResolveLibraryArtwork(ctx, rctx, pluginsdk.ResolveLibraryArtworkRequest{ArtworkRef: badRef})
		if !errors.Is(err, pluginhost.ErrLibraryPolicyDenied) || (res != nil && res.URL != "") {
			t.Fatalf("危险/非法外链 %q 必须被安全策略拒绝且不签发 URL，实际 res=%+v err=%v", badRef, res, err)
		}
	}

	// 5. 纵深防御：即使直接构造非白名单 Kind 或非法路径的签名令牌，消费端点依然拒绝 403
	forgedTok := buildSignedArtworkTokenForTest(srv.pluginArtworkSecret(), pluginArtworkClaims{
		Purpose: pluginArtworkPurpose,
		Kind:    "external_url",
		Path:    "http://169.254.169.254/latest/meta-data/",
		Exp:     time.Now().Add(5 * time.Minute).Unix(),
	})
	forgedReq := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/artwork?token="+url.QueryEscape(forgedTok), nil)
	forgedRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(forgedRec, forgedReq)
	if forgedRec.Code != http.StatusForbidden {
		t.Fatalf("非法 Kind 令牌应被拒绝 403，实际 %d", forgedRec.Code)
	}

	// 6. 上游返回 SVG 或 HTML 必须被拒绝（502）
	for _, badImg := range []string{"/bad_svg.png", "/bad_html.jpg"} {
		resolved, err := libAdapter.ResolveLibraryArtwork(ctx, rctx, pluginsdk.ResolveLibraryArtworkRequest{ArtworkRef: badImg})
		if err != nil {
			t.Fatalf("签发测试路径 %s 失败: %v", badImg, err)
		}
		req := httptest.NewRequest(http.MethodGet, resolved.URL, nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("非安全图片响应 %s 应返回 502，实际 %d", badImg, rec.Code)
		}
	}
}

func buildSignedArtworkTokenForTest(secret string, claims pluginArtworkClaims) string {
	raw, _ := json.Marshal(claims)
	b64 := base64.RawURLEncoding.EncodeToString(raw)
	mac := computePluginArtworkHMAC(resolveEffectiveArtworkSecret(secret), b64)
	return b64 + "." + mac
}
