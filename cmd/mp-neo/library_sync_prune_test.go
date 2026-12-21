package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
)

func TestSyncAllMediaServersToDBPrunesDeletedAndProtectsOnTimeout(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "sync_prune.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()

	// 预埋已停用旧服的孤儿残留数据
	if err := database.UpsertMediaServerItems(ctx, []db.MediaServerItemRow{
		{Server: "DeprecatedEmby", ItemID: "old-1", ItemType: "电影", Title: "旧服电影", TMDBID: 777001},
	}); err != nil {
		t.Fatal(err)
	}

	var phase atomic.Int32
	embyMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_, _ = w.Write([]byte(`[{"Id":"u1","Name":"admin","Policy":{"IsAdministrator":true}}]`))
		case "/emby/Users/u1/Views":
			_, _ = w.Write([]byte(`{"Items":[{"Id":"lib1","Name":"媒体库","CollectionType":"mixed"}]}`))
		case "/emby/Library/VirtualFolders/Query", "/emby/Library/VirtualFolders":
			_, _ = w.Write([]byte(`{"Items":[]}`))
		case "/emby/Users/u1/Items":
			if phase.Load() == 0 {
				_, _ = w.Write([]byte(`{"TotalRecordCount":2,"Items":[
					{"Id":"m1","Type":"Movie","Name":"电影一","ProductionYear":2024,"ProviderIds":{"Tmdb":"101"}},
					{"Id":"tv1","Type":"Series","Name":"剧集一","ProductionYear":2026,"ProviderIds":{"Tmdb":"201"}}
				]}`))
			} else {
				// 阶段 1/2：电影一已从 Emby 删除，仅剩剧集一
				_, _ = w.Write([]byte(`{"TotalRecordCount":1,"Items":[
					{"Id":"tv1","Type":"Series","Name":"剧集一","ProductionYear":2026,"ProviderIds":{"Tmdb":"201"}}
				]}`))
			}
		case "/emby/Shows/tv1/Episodes":
			if phase.Load() == 2 {
				// 模拟大库拉取季集时触发超时
				select {
				case <-r.Context().Done():
					return
				case <-time.After(2 * time.Second):
				}
			}
			_, _ = w.Write([]byte(`{"Items":[{"ParentIndexNumber":1,"IndexNumber":1},{"ParentIndexNumber":1,"IndexNumber":2},{"ParentIndexNumber":1,"IndexNumber":3}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer embyMock.Close()

	msMgr := mediaserver.NewManager(50*time.Millisecond, nil)
	defer func() { _ = msMgr.Close(context.Background()) }()
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    "ActiveEmby",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embyMock.URL,
		APIKey:  "k1",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. 首次全量同步：写入 1 电影 + 1 剧集（3 集），并自动清除已停用服 DeprecatedEmby 的孤儿行
	if synced := syncAllMediaServersToDB(ctx, msMgr, database, nil); synced != 2 {
		t.Fatalf("首次同步条数异常: got %d, want 2", synced)
	}
	st1, err := database.CountMediaServerItemStats(ctx)
	if err != nil || st1.MovieCount != 1 || st1.TVCount != 1 || st1.EpisodeCount != 3 {
		t.Fatalf("首次同步统计异常: got %+v err=%v", st1, err)
	}

	// 2. 删片后再次同步：已删电影 m1 被清理，不再虚高
	phase.Store(1)
	if synced := syncAllMediaServersToDB(ctx, msMgr, database, nil); synced != 1 {
		t.Fatalf("二次同步条数异常: got %d, want 1", synced)
	}
	st2, err := database.CountMediaServerItemStats(ctx)
	if err != nil || st2.MovieCount != 0 || st2.TVCount != 1 || st2.EpisodeCount != 3 {
		t.Fatalf("删片后应实时回落电影数为 0 且保留剧集 3 集: got %+v err=%v", st2, err)
	}

	// 3. 季集拉取超时：ListAllMediaItemsWithSeasons 必须返回错误，绝不写入空季集也不误删存量条目
	phase.Store(2)
	shortCtx, cancel := context.WithTimeout(ctx, 120*time.Millisecond)
	defer cancel()
	if synced := syncAllMediaServersToDB(shortCtx, msMgr, database, nil); synced != 0 {
		t.Fatalf("超时同步不应计为成功写入: got %d", synced)
	}
	st3, err := database.CountMediaServerItemStats(ctx)
	if err != nil || st3.TVCount != 1 || st3.EpisodeCount != 3 {
		t.Fatalf("超时后不应丢失原有 3 集季集数据: got %+v err=%v", st3, err)
	}
}

func TestLibraryCheckerLivePresenceCacheSingleflightAndInvalidation(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "presence_cache.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()

	var itemQueries atomic.Int32
	embyMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_, _ = w.Write([]byte(`[{"Id":"u1","Name":"admin","Policy":{"IsAdministrator":true}}]`))
		case "/emby/Users/u1/Items":
			time.Sleep(25 * time.Millisecond)
			itemQueries.Add(1)
			_, _ = w.Write([]byte(`{"TotalRecordCount":1,"Items":[{"Id":"m1","Type":"Movie","Name":"Dune","ProductionYear":2024,"ProviderIds":{"Tmdb":"693134"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer embyMock.Close()

	msMgr := mediaserver.NewManager(50*time.Millisecond, nil)
	defer func() { _ = msMgr.Close(context.Background()) }()
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    "CacheEmby",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embyMock.URL,
		APIKey:  "k1",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	checker := &dbAndMediaServerLibraryChecker{
		database: database,
		msMgr:    msMgr,
		cacheTTL: 2 * time.Minute,
	}
	sub := &chain.SubscribeRecord{
		Type:   domain.MediaTypeMovie,
		TMDBID: 693134,
		Name:   "Dune",
		Year:   "2024",
	}

	// 6 路并发查询同一电影：singleflight 应合并为 1 次 Emby HTTP 请求
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pres, cerr := checker.CheckLibraryPresence(ctx, sub)
			if cerr != nil || !pres.MovieExists {
				t.Errorf("CheckLibraryPresence 异常: pres=%+v err=%v", pres, cerr)
			}
		}()
	}
	wg.Wait()
	if got := itemQueries.Load(); got != 1 {
		t.Fatalf("6 路并发查重应合并为 1 次 Emby 请求，实际=%d", got)
	}

	// 再次串行查重应直接命中短 TTL 缓存
	pres2, err := checker.CheckLibraryPresence(ctx, sub)
	if err != nil || !pres2.MovieExists || itemQueries.Load() != 1 {
		t.Fatalf("缓存期内再次查重不应打 Emby: pres=%+v err=%v hits=%d", pres2, err, itemQueries.Load())
	}

	// 触发失效后应重新实时查库
	checker.InvalidatePresenceCache()
	pres3, err := checker.CheckLibraryPresence(ctx, sub)
	if err != nil || !pres3.MovieExists || itemQueries.Load() != 2 {
		t.Fatalf("失效缓存后应重新实时查询 Emby: pres=%+v err=%v hits=%d", pres3, err, itemQueries.Load())
	}

	// 携带 WithFreshLibraryCheck 时应直接穿透 90s 缓存并刷新实时查询结果
	pres4, err := checker.CheckLibraryPresence(chain.WithFreshLibraryCheck(ctx), sub)
	if err != nil || !pres4.MovieExists || !pres4.LiveQueried || itemQueries.Load() != 3 {
		t.Fatalf("WithFreshLibraryCheck 应穿透短缓存实时查询 Emby: pres=%+v err=%v hits=%d", pres4, err, itemQueries.Load())
	}
}

func TestLibraryCheckerFreshCheckSkipsRecentTransferAndPreventsStaleOverwrite(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "fresh_race.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()

	// 写入一条 5 分钟前的 u115 云盘整理成功记录（位于 2h 近期缓冲窗内）
	if _, err := database.Exec(ctx,
		`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date) VALUES ('/dl/dune.mkv', 'local', '/115/Dune.mkv', 'u115', 'copy', '电影', 'Dune', 693134, ?, ?)`,
		true, time.Now().Add(-5*time.Minute).Format("2006-01-02 15:04:05"),
	); err != nil {
		t.Fatal(err)
	}

	var (
		deleted         atomic.Bool
		staleEntered    = make(chan struct{})
		releaseStale    = make(chan struct{})
		staleBlockedRun atomic.Bool
	)
	embyMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/emby/Users":
			_, _ = w.Write([]byte(`[{"Id":"u1","Name":"admin","Policy":{"IsAdministrator":true}}]`))
		case "/emby/Users/u1/Items":
			if !deleted.Load() && staleBlockedRun.CompareAndSwap(false, true) {
				close(staleEntered)
				<-releaseStale
				_, _ = w.Write([]byte(`{"TotalRecordCount":1,"Items":[{"Id":"m1","Type":"Movie","Name":"Dune","ProductionYear":2024,"ProviderIds":{"Tmdb":"693134"}}]}`))
				return
			}
			if deleted.Load() {
				_, _ = w.Write([]byte(`{"TotalRecordCount":0,"Items":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"TotalRecordCount":1,"Items":[{"Id":"m1","Type":"Movie","Name":"Dune","ProductionYear":2024,"ProviderIds":{"Tmdb":"693134"}}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer embyMock.Close()

	msMgr := mediaserver.NewManager(50*time.Millisecond, nil)
	defer func() { _ = msMgr.Close(context.Background()) }()
	if _, err := msMgr.Register(mediaserver.ServerConfig{
		Name:    "FreshEmby",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embyMock.URL,
		APIKey:  "k1",
		Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}

	checker := &dbAndMediaServerLibraryChecker{
		database: database,
		msMgr:    msMgr,
		cacheTTL: 2 * time.Minute,
	}
	sub := &chain.SubscribeRecord{
		Type:   domain.MediaTypeMovie,
		TMDBID: 693134,
		Name:   "Dune",
		Year:   "2024",
	}

	// 1. 先发起一个在途普通请求（读取删片前状态）
	staleDone := make(chan chain.LibraryPresence, 1)
	go func() {
		p, _ := checker.CheckLibraryPresence(ctx, sub)
		staleDone <- p
	}()
	<-staleEntered

	// 2. 期间用户从 Emby/115 删片并触发 fresh 重算：不得命中 2h 云盘近期记录，且返回 MovieExists=false
	deleted.Store(true)
	freshPres, err := checker.CheckLibraryPresence(chain.WithFreshLibraryCheck(ctx), sub)
	if err != nil {
		t.Fatal(err)
	}
	if !freshPres.LiveQueried || freshPres.MovieExists {
		t.Fatalf("fresh 核验在 Emby 已删片时不得被 2h 云盘整理记录复活: pres=%+v", freshPres)
	}

	// 3. 放行较早启动的旧请求：旧请求回写不得覆盖更新鲜的 MovieExists=false 缓存
	close(releaseStale)
	<-staleDone

	// 再次通过仅查本地缓存的常规调用确认 liveCache 未被旧请求污染（传 withLocalLibrarySnapshotOnly=false 验证 liveCache）
	cachedLive := checker.queryLiveMediaPresenceCached(ctx, sub)
	if !cachedLive.QueriedAny || cachedLive.MovieExists {
		t.Fatalf("旧在途请求不得覆盖 fresh 刷新后的 liveCache: got=%+v", cachedLive)
	}
}

func TestSiteStatFlusherBatchedPersist(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "stat_flush.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()

	flusher := newSiteStatFlusher(database, time.Hour)
	flusher.Record("alpha.pt", true, "")
	flusher.Record("alpha.pt", true, "")
	flusher.Record("alpha.pt", false, "timeout")
	flusher.Record("beta.pt", true, "")
	flusher.Close()

	rows, err := database.ListSiteStatistics(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("批量刷盘后统计行数异常: len=%d err=%v", len(rows), err)
	}
	byDom := make(map[string]db.SiteStatisticRow, len(rows))
	for _, r := range rows {
		byDom[r.Domain] = r
	}
	if byDom["alpha.pt"].Success != 2 || byDom["alpha.pt"].Fail != 1 || byDom["alpha.pt"].LstState != 1 {
		t.Fatalf("alpha.pt 聚合统计不符: %+v", byDom["alpha.pt"])
	}
	if byDom["beta.pt"].Success != 1 || byDom["beta.pt"].Fail != 0 || byDom["beta.pt"].LstState != 0 {
		t.Fatalf("beta.pt 聚合统计不符: %+v", byDom["beta.pt"])
	}

	// 并发压力测试：极短周期下高频并发 Record / Discard / Flush / Close 不得触发 WaitGroup 竞态或 panic
	flusher2 := newSiteStatFlusher(database, 2*time.Millisecond)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				flusher2.Record("race.pt", j%2 == 0, "err")
				if j%5 == 0 {
					flusher2.Discard("race.pt")
				}
				if j%7 == 0 {
					flusher2.Flush(ctx)
				}
			}
		}(i)
	}
	time.Sleep(5 * time.Millisecond)
	flusher2.Close()
	wg.Wait()
}
