package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func mustDecodeRecommendItems(t *testing.T, rec *http.Response, body []byte) []LibraryRecommendItem {
	t.Helper()
	if rec.StatusCode != http.StatusOK {
		t.Fatalf("unexpected status=%d body=%s", rec.StatusCode, string(body))
	}
	var items []LibraryRecommendItem
	if err := json.Unmarshal(body, &items); err != nil {
		t.Fatalf("unmarshal recommend items failed: %v body=%s", err, string(body))
	}
	return items
}

func TestIssue202RecommendLibraryMovedDestCorrectedToTarget(t *testing.T) {
	env := newLibraryRecommendTestEnv(t)

	rootDir := t.TempDir()
	libADir := filepath.Join(rootDir, "LibraryA")
	libBDir := filepath.Join(rootDir, "LibraryB")
	if err := os.MkdirAll(libADir, 0o755); err != nil {
		t.Fatalf("mkdir LibraryA: %v", err)
	}
	movedDestDir := filepath.Join(libBDir, "TestShowMoved (2026)")
	if err := os.MkdirAll(movedDestDir, 0o755); err != nil {
		t.Fatalf("mkdir LibraryB show dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(movedDestDir, "S01E01.mkv"), []byte("video"), 0o644); err != nil {
		t.Fatalf("write moved media file: %v", err)
	}

	if err := env.db.SetConfig(env.ctx, "Directories", []map[string]any{
		{
			"name":            "LibraryA",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    libADir,
			"media_type":      "电视剧",
		},
		{
			"name":            "LibraryB",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    libBDir,
			"media_type":      "电视剧",
		},
	}); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	// transferhistory 仍残留指向旧库 LibraryA 的历史路径（磁盘文件已迁走至 LibraryB）
	staleDest := filepath.Join(libADir, "TestShowMoved (2026)", "S01E01.mkv")
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES (?, 'local', ?, 'local', '电视剧', 'TestShowMoved', '2026', 701001, '/poster_moved.jpg', ?, '2026-12-18 10:00:00')
	`, "/virtual/dl/moved.mkv", staleDest, true); err != nil {
		t.Fatalf("insert stale transferhistory: %v", err)
	}

	// 媒体服务器中该作品已归属 LibraryB（模拟容器视角路径不同，通过 library 名称匹配）
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO mediaserveritem (server, library, item_id, item_type, title, original_title, year, tmdbid, path, note, lst_mod_date)
		VALUES ('MockEmby', 'LibraryB', 'ms-moved-1', '电视剧', 'TestShowMoved', 'Test Show Moved', '2026', 701001, '/emby_mount/LibraryB/TestShowMoved (2026)', '{}', '2026-12-17 09:00:00')
	`); err != nil {
		t.Fatalf("insert mediaserveritem: %v", err)
	}

	// 1. 筛选旧库 LibraryA：已迁走的作品绝不出现
	recA := env.doGET("/api/v1/recommend/library?library=LibraryA&with_backdrop=0")
	itemsA := mustDecodeRecommendItems(t, recA.Result(), recA.Body.Bytes())
	if len(itemsA) != 0 {
		t.Fatalf("expected 0 items in stale source LibraryA, got %+v", itemsA)
	}

	// 2. 筛选目标库 LibraryB：正常出现且 library_name=LibraryB
	recB := env.doGET("/api/v1/recommend/library?library=LibraryB&with_backdrop=0")
	itemsB := mustDecodeRecommendItems(t, recB.Result(), recB.Body.Bytes())
	if len(itemsB) != 1 || itemsB[0].Title != "TestShowMoved" || itemsB[0].LibraryName != "LibraryB" {
		t.Fatalf("expected TestShowMoved in LibraryB, got %+v", itemsB)
	}

	// 3. 筛选全部库：仅 1 条且归属为 LibraryB（即使 tr.Date 晚于 ms.LstModDate 也不错标为 LibraryA）
	recAll := env.doGET("/api/v1/recommend/library?with_backdrop=0")
	itemsAll := mustDecodeRecommendItems(t, recAll.Result(), recAll.Body.Bytes())
	if len(itemsAll) != 1 || itemsAll[0].Title != "TestShowMoved" || itemsAll[0].LibraryName != "LibraryB" {
		t.Fatalf("expected single TestShowMoved attributed to LibraryB in all view, got %+v", itemsAll)
	}
}

func TestIssue202RecommendLibraryDiskOnlyStaleDestFiltered(t *testing.T) {
	env := newLibraryRecommendTestEnv(t)

	rootDir := t.TempDir()
	libADir := filepath.Join(rootDir, "LibraryA")
	if err := os.MkdirAll(libADir, 0o755); err != nil {
		t.Fatalf("mkdir LibraryA: %v", err)
	}

	if err := env.db.SetConfig(env.ctx, "Directories", []map[string]any{
		{
			"name":            "LibraryA",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    libADir,
			"media_type":      "电视剧",
		},
	}); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	// 无任何 mediaserveritem 记录，但本地库根目录存在而目标文件已删除
	deletedDest := filepath.Join(libADir, "TestShowDeleted (2025)", "S01E01.mkv")
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES ('/virtual/dl/deleted.mkv', 'local', ?, 'local', '电视剧', 'TestShowDeleted', '2025', 701002, '/deleted.jpg', ?, '2026-12-16 10:00:00')
	`, deletedDest, true); err != nil {
		t.Fatalf("insert deleted transferhistory: %v", err)
	}

	recA := env.doGET("/api/v1/recommend/library?library=LibraryA&with_backdrop=0")
	itemsA := mustDecodeRecommendItems(t, recA.Result(), recA.Body.Bytes())
	if len(itemsA) != 0 {
		t.Fatalf("expected stale disk-missing transfer to be filtered out, got %+v", itemsA)
	}

	recAll := env.doGET("/api/v1/recommend/library?with_backdrop=0")
	itemsAll := mustDecodeRecommendItems(t, recAll.Result(), recAll.Body.Bytes())
	if len(itemsAll) != 0 {
		t.Fatalf("expected stale disk-missing transfer filtered in all view, got %+v", itemsAll)
	}
}

func TestIssue202RecommendLibraryMediaServerAuthorityWhenRootUnmounted(t *testing.T) {
	env := newLibraryRecommendTestEnv(t)

	// 故意使用本机不存在的虚拟根目录，模拟容器外挂盘未就绪或纯内存环境，验证方案 2 媒体服务器权威归属兜底
	if err := env.db.SetConfig(env.ctx, "Directories", []map[string]any{
		{
			"name":            "LibraryA",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/virtual/unmounted/LibraryA",
			"media_type":      "电视剧",
		},
		{
			"name":            "LibraryB",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/virtual/unmounted/LibraryB",
			"media_type":      "电视剧",
		},
	}); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	// 作品 1：按 TMDBID 匹配；作品 2：无 TMDBID 按片名+年份匹配
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES
		('/virtual/dl/a.mkv', 'local', '/virtual/unmounted/LibraryA/TestShowByTMDB/S01E01.mkv', 'local', '电视剧', 'TestShowByTMDB', '2026', 701003, '/tmdb.jpg', ?, '2026-12-19 12:00:00'),
		('/virtual/dl/b.mkv', 'local', '/virtual/unmounted/LibraryA/TestShowByTitle/S01E01.mkv', 'local', '电视剧', 'TestShowByTitle', '2025', 0, '/title.jpg', ?, '2026-12-19 11:00:00')
	`, true, true); err != nil {
		t.Fatalf("insert transferhistory: %v", err)
	}

	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO mediaserveritem (server, library, item_id, item_type, title, original_title, year, tmdbid, path, note, lst_mod_date)
		VALUES
		('MockEmby', 'LibraryB', 'ms-auth-1', '电视剧', 'TestShowByTMDB AltName', '', '2026', 701003, '/emby_mount/LibraryB/TestShowByTMDB', '{}', '2026-12-10 08:00:00'),
		('MockEmby', 'LibraryB', 'ms-auth-2', '电视剧', 'TestShowByTitle', '', '2025', 0, '/emby_mount/LibraryB/TestShowByTitle', '{}', '2026-12-10 07:00:00')
	`); err != nil {
		t.Fatalf("insert mediaserveritem: %v", err)
	}

	// 1. 筛选 LibraryA：两部作品均被媒体服务器权威归属纠正并剔除
	recA := env.doGET("/api/v1/recommend/library?library=LibraryA&with_backdrop=0")
	itemsA := mustDecodeRecommendItems(t, recA.Result(), recA.Body.Bytes())
	if len(itemsA) != 0 {
		t.Fatalf("expected 0 items in LibraryA after authority correction, got %+v", itemsA)
	}

	// 2. 筛选 LibraryB：两部作品均正常展示且 library_name=LibraryB
	recB := env.doGET("/api/v1/recommend/library?library=LibraryB&with_backdrop=0")
	itemsB := mustDecodeRecommendItems(t, recB.Result(), recB.Body.Bytes())
	if len(itemsB) != 2 {
		t.Fatalf("expected 2 items in LibraryB, got %+v", itemsB)
	}
	for _, it := range itemsB {
		if it.LibraryName != "LibraryB" {
			t.Fatalf("expected LibraryName=LibraryB, got %+v", it)
		}
	}

	// 3. 筛选全部库：即使 tr.Date 晚于 ms.LstModDate，也应归属 LibraryB
	recAll := env.doGET("/api/v1/recommend/library?with_backdrop=0")
	itemsAll := mustDecodeRecommendItems(t, recAll.Result(), recAll.Body.Bytes())
	if len(itemsAll) != 2 {
		t.Fatalf("expected 2 items in all view, got %+v", itemsAll)
	}
	for _, it := range itemsAll {
		if it.LibraryName != "LibraryB" {
			t.Fatalf("expected all-view item corrected to LibraryB, got %+v", it)
		}
	}
}

func TestIssue202RecommendLibraryUnmovedLocalDestPreserved(t *testing.T) {
	env := newLibraryRecommendTestEnv(t)

	rootDir := t.TempDir()
	libADir := filepath.Join(rootDir, "LibraryA")
	show1Dir := filepath.Join(libADir, "TestShowActive1 (2026)")
	show2Dir := filepath.Join(libADir, "TestShowActive2 (2025)")
	for _, d := range []string{show1Dir, show2Dir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	dest1 := filepath.Join(show1Dir, "S01E01.mkv")
	dest2 := filepath.Join(show2Dir, "S01E01.mkv")
	for _, f := range []string{dest1, dest2} {
		if err := os.WriteFile(f, []byte("ok"), 0o644); err != nil {
			t.Fatalf("write %s: %v", f, err)
		}
	}

	if err := env.db.SetConfig(env.ctx, "Directories", []map[string]any{
		{
			"name":            "LibraryA",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    libADir,
			"media_type":      "电视剧",
		},
	}); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	// 同时验证 dest_storage='local' 与存量 dest_storage='' 均正常保留
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES
		('/virtual/dl/ok1.mkv', 'local', ?, 'local', '电视剧', 'TestShowActive1', '2026', 701004, '/ok1.jpg', ?, '2026-12-18 10:00:00'),
		('/virtual/dl/ok2.mkv', '', ?, '', '电视剧', 'TestShowActive2', '2025', 701005, '/ok2.jpg', ?, '2026-12-17 10:00:00')
	`, dest1, true, dest2, true); err != nil {
		t.Fatalf("insert active transfers: %v", err)
	}

	recA := env.doGET("/api/v1/recommend/library?library=LibraryA&with_backdrop=0")
	itemsA := mustDecodeRecommendItems(t, recA.Result(), recA.Body.Bytes())
	if len(itemsA) != 2 {
		t.Fatalf("expected 2 unmoved local items, got %+v", itemsA)
	}
	if itemsA[0].Title != "TestShowActive1" || itemsA[0].LibraryName != "LibraryA" ||
		itemsA[1].Title != "TestShowActive2" || itemsA[1].LibraryName != "LibraryA" {
		t.Fatalf("unexpected unmoved items: %+v", itemsA)
	}
}

func TestIssue202RecommendLibraryMultiLibraryCoexistencePreserved(t *testing.T) {
	env := newLibraryRecommendTestEnv(t)

	rootDir := t.TempDir()
	libADir := filepath.Join(rootDir, "LibraryA")
	libBDir := filepath.Join(rootDir, "LibraryB")
	showADir := filepath.Join(libADir, "TestShowDual (2026)")
	showBDir := filepath.Join(libBDir, "TestShowDual (2026)")
	for _, d := range []string{showADir, showBDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	destA := filepath.Join(showADir, "S01E01.mkv")
	if err := os.WriteFile(destA, []byte("ok"), 0o644); err != nil {
		t.Fatalf("write destA: %v", err)
	}

	if err := env.db.SetConfig(env.ctx, "Directories", []map[string]any{
		{
			"name":            "LibraryA",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    libADir,
			"media_type":      "电视剧",
		},
		{
			"name":            "LibraryB",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    libBDir,
			"media_type":      "电视剧",
		},
	}); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES ('/virtual/dl/dual.mkv', 'local', ?, 'local', '电视剧', 'TestShowDual', '2026', 701006, '/dual.jpg', ?, '2026-12-18 10:00:00')
	`, destA, true); err != nil {
		t.Fatalf("insert transferhistory: %v", err)
	}

	// 媒体服务器中两库同时存在该作品
	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO mediaserveritem (server, library, item_id, item_type, title, original_title, year, tmdbid, path, note, lst_mod_date)
		VALUES
		('MockEmby', 'LibraryA', 'ms-dual-a', '电视剧', 'TestShowDual', '', '2026', 701006, '/emby_mount/LibraryA/TestShowDual (2026)', '{}', '2026-12-18 11:00:00'),
		('MockEmby', 'LibraryB', 'ms-dual-b', '电视剧', 'TestShowDual', '', '2026', 701006, '/emby_mount/LibraryB/TestShowDual (2026)', '{}', '2026-12-18 12:00:00')
	`); err != nil {
		t.Fatalf("insert mediaserveritem: %v", err)
	}

	recA := env.doGET("/api/v1/recommend/library?library=LibraryA&with_backdrop=0")
	itemsA := mustDecodeRecommendItems(t, recA.Result(), recA.Body.Bytes())
	if len(itemsA) != 1 || itemsA[0].Title != "TestShowDual" || itemsA[0].LibraryName != "LibraryA" {
		t.Fatalf("expected TestShowDual preserved in LibraryA, got %+v", itemsA)
	}

	recB := env.doGET("/api/v1/recommend/library?library=LibraryB&with_backdrop=0")
	itemsB := mustDecodeRecommendItems(t, recB.Result(), recB.Body.Bytes())
	if len(itemsB) != 1 || itemsB[0].Title != "TestShowDual" || itemsB[0].LibraryName != "LibraryB" {
		t.Fatalf("expected TestShowDual preserved in LibraryB, got %+v", itemsB)
	}
}

func TestIssue202RecommendLibraryCloudStorageNeverCallsLocalStatAndCacheWorks(t *testing.T) {
	// 1. 端到端验证：即便云盘配置的 library_path 恰好指向本机已存在的目录（且目标文件在本地不存在），
	// 也绝不能对 u115/u139/alipan 调用本地 os.Stat 导致误过滤。
	env := newLibraryRecommendTestEnv(t)
	existingLocalDir := t.TempDir()

	if err := env.db.SetConfig(env.ctx, "Directories", []map[string]any{
		{
			"name":            "CloudLib115",
			"storage":         "u115",
			"library_storage": "u115",
			"library_path":    existingLocalDir,
			"media_type":      "电视剧",
		},
		{
			"name":            "CloudLib139",
			"storage":         "u139",
			"library_storage": "u139",
			"library_path":    existingLocalDir,
			"media_type":      "电影",
		},
		{
			"name":            "CloudLibAli",
			"storage":         "alipan",
			"library_storage": "alipan",
			"library_path":    existingLocalDir,
			"media_type":      "电影",
		},
	}); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES
		('/cloud/dl/c1.mkv', 'u115', ?, 'u115', '电视剧', 'TestCloud115Show', '2026', 701007, '/c1.jpg', ?, '2026-12-18 10:00:00'),
		('/cloud/dl/c2.mkv', 'u139', ?, 'u139', '电影', 'TestCloud139Movie', '2026', 701008, '/c2.jpg', ?, '2026-12-18 09:00:00'),
		('/cloud/dl/c3.mkv', 'alipan', ?, 'alipan', '电影', 'TestCloudAliMovie', '2026', 701009, '/c3.jpg', ?, '2026-12-18 08:00:00')
	`,
		filepath.Join(existingLocalDir, "TestCloud115Show", "S01E01.mkv"), true,
		filepath.Join(existingLocalDir, "TestCloud139Movie", "movie.mkv"), true,
		filepath.Join(existingLocalDir, "TestCloudAliMovie", "movie.mkv"), true,
	); err != nil {
		t.Fatalf("insert cloud transfers: %v", err)
	}

	rec := env.doGET("/api/v1/recommend/library?with_backdrop=0")
	items := mustDecodeRecommendItems(t, rec.Result(), rec.Body.Bytes())
	if len(items) != 3 {
		t.Fatalf("expected all 3 cloud items preserved without local stat filtering, got %+v", items)
	}

	// 2. 精确验证云盘路径 0 次 statFn 调用
	var cloudStatCalls atomic.Int32
	cloudDirs := []configuredLibrarySource{
		{ID: "lib-u115", Name: "CloudLib115", Storage: "u115", LibraryPath: existingLocalDir, MediaType: domain.MediaTypeTV},
		{ID: "lib-u139", Name: "CloudLib139", Storage: "u139", LibraryPath: existingLocalDir, MediaType: domain.MediaTypeMovie},
		{ID: "lib-ali", Name: "CloudLibAli", Storage: "alipan", LibraryPath: existingLocalDir, MediaType: domain.MediaTypeMovie},
	}
	cloudSelected := map[string]struct{}{
		"lib-u115": {},
		"lib-u139": {},
		"lib-ali":  {},
	}
	cloudTransfers := []db.TransferLibraryCandidate{
		{Dest: filepath.Join(existingLocalDir, "TestCloud115Show", "S01E01.mkv"), DestStorage: "u115", Type: "电视剧", Title: "TestCloud115Show", Year: "2026", TMDBID: 701007, Date: "2026-12-18 10:00:00"},
		{Dest: filepath.Join(existingLocalDir, "TestCloud139Movie", "movie.mkv"), DestStorage: "u139", Type: "电影", Title: "TestCloud139Movie", Year: "2026", TMDBID: 701008, Date: "2026-12-18 09:00:00"},
		{Dest: filepath.Join(existingLocalDir, "TestCloudAliMovie", "movie.mkv"), DestStorage: "alipan", Type: "电影", Title: "TestCloudAliMovie", Year: "2026", TMDBID: 701009, Date: "2026-12-18 08:00:00"},
	}
	gotCloud := aggregateLibraryRecommendItemsWithStat(cloudDirs, cloudSelected, cloudTransfers, nil, func(p string) (os.FileInfo, error) {
		cloudStatCalls.Add(1)
		return os.Stat(p)
	})
	if cloudStatCalls.Load() != 0 {
		t.Fatalf("expected 0 local stat calls for cloud storages, got %d", cloudStatCalls.Load())
	}
	if len(gotCloud) != 3 {
		t.Fatalf("expected 3 cloud items, got %d", len(gotCloud))
	}

	// 3. 验证本地多集失效记录触发请求内根目录与缺失父目录 stat 缓存（12 集仅需 3 次 stat：根目录 1 + 首集 1 + 缺失父目录 1）
	var localStatCalls atomic.Int32
	localDirs := []configuredLibrarySource{
		{ID: "lib-local", Name: "LibraryA", Storage: "local", LibraryPath: existingLocalDir, MediaType: domain.MediaTypeTV},
	}
	localSelected := map[string]struct{}{"lib-local": {}}
	localTransfers := make([]db.TransferLibraryCandidate, 0, 12)
	for ep := 1; ep <= 12; ep++ {
		localTransfers = append(localTransfers, db.TransferLibraryCandidate{
			Dest:        filepath.Join(existingLocalDir, "MovedSeasonDir", fmt.Sprintf("S01E%02d.mkv", ep)),
			DestStorage: "local",
			Type:        "电视剧",
			Title:       "TestShowBatchMoved",
			Year:        "2026",
			TMDBID:      701010,
			Date:        fmt.Sprintf("2026-12-18 10:%02d:00", ep),
		})
	}
	gotLocal := aggregateLibraryRecommendItemsWithStat(localDirs, localSelected, localTransfers, nil, func(p string) (os.FileInfo, error) {
		localStatCalls.Add(1)
		return os.Stat(p)
	})
	if len(gotLocal) != 0 {
		t.Fatalf("expected 0 items for moved 12-ep show, got %+v", gotLocal)
	}
	if localStatCalls.Load() != 3 {
		t.Fatalf("expected 3 cached stat calls (root + first ep + missing parent dir), got %d", localStatCalls.Load())
	}
}

func TestIssue202RecommendLibrarySameTitleDifferentTMDBIDNoFalseCorrection(t *testing.T) {
	env := newLibraryRecommendTestEnv(t)

	// 两部同名同年但不同 TMDBID 的作品：不得互相误触发媒体服务器权威纠正
	if err := env.db.SetConfig(env.ctx, "Directories", []map[string]any{
		{
			"name":            "LibraryA",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/virtual/unmounted/LibraryA",
			"media_type":      "电视剧",
		},
		{
			"name":            "LibraryB",
			"storage":         "local",
			"library_storage": "local",
			"library_path":    "/virtual/unmounted/LibraryB",
			"media_type":      "电视剧",
		},
	}); err != nil {
		t.Fatalf("set Directories: %v", err)
	}

	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO transferhistory (src, src_storage, dest, dest_storage, type, title, year, tmdbid, image, status, date)
		VALUES ('/virtual/dl/same1.mkv', 'local', '/virtual/unmounted/LibraryA/SameTitle/S01E01.mkv', 'local', '电视剧', 'SameTitle', '2026', 801001, '/s1.jpg', ?, '2026-12-18 10:00:00')
	`, true); err != nil {
		t.Fatalf("insert transferhistory: %v", err)
	}

	if _, err := env.db.Exec(env.ctx, `
		INSERT INTO mediaserveritem (server, library, item_id, item_type, title, original_title, year, tmdbid, path, note, lst_mod_date)
		VALUES ('MockEmby', 'LibraryB', 'ms-diff-tmdb', '电视剧', 'SameTitle', '', '2026', 802002, '/emby_mount/LibraryB/SameTitle', '{}', '2026-12-18 11:00:00')
	`); err != nil {
		t.Fatalf("insert mediaserveritem: %v", err)
	}

	recA := env.doGET("/api/v1/recommend/library?library=LibraryA&with_backdrop=0")
	itemsA := mustDecodeRecommendItems(t, recA.Result(), recA.Body.Bytes())
	if len(itemsA) != 1 || itemsA[0].TMDBID != 801001 || itemsA[0].LibraryName != "LibraryA" {
		t.Fatalf("expected TMDBID=801001 in LibraryA unaffected by TMDBID=802002 in LibraryB, got %+v", itemsA)
	}
}
