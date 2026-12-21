package db_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func TestCountMediaServerItemsDedupAcrossServers(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "ms_dedup.db")
	d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	rows := []struct {
		server   string
		itemID   string
		itemType string
		title    string
		tmdbID   any
	}{
		// 同一部电影同时存在于 Emby 与 PLEX（且 item_type 与译名写法不同），必须只计 1 部
		{"Emby", "e-m1", "电影", "搏击俱乐部", 550},
		{"PLEX", "p-m1", "Movie", "Fight Club", 550},
		// 另一部仅有单边存在的电影
		{"Emby", "e-m2", "电影", "盗梦空间", 27205},
		// 同一部电视剧同时存在于 Emby 与 PLEX（且同 tmdbid=100 与电影不冲突场景：电影 tmdbid=100 vs 剧集 tmdbid=100）
		{"Emby", "e-tv1", "电视剧", "权力的游戏", 1399},
		{"PLEX", "p-tv1", "Series", "Game of Thrones", 1399},
		{"Emby", "e-m-sameid", "Movie", "Movie 100", 100},
		{"Emby", "e-tv-sameid", "TV", "TV 100", 100},
		// 无 TMDBID（NULL / 0 / 空串）场景：不同片名不应被折叠为 tmdb:0，双服同片名应去重
		{"Emby", "e-no1", "电影", "独立短片A", nil},
		{"PLEX", "p-no1", "电影", "独立短片A", 0},
		{"Emby", "e-no2", "电影", "独立短片B", ""},
		// Episode 单集记录不应计入电影或剧集总数
		{"Emby", "e-ep1", "Episode", "S01E01", 9999},
	}
	for _, r := range rows {
		if _, err := d.Exec(ctx,
			`INSERT INTO mediaserveritem (server, item_id, item_type, title, tmdbid) VALUES (?, ?, ?, ?, ?)`,
			r.server, r.itemID, r.itemType, r.title, r.tmdbID,
		); err != nil {
			t.Fatal(err)
		}
	}

	movies, tvs, err := d.CountMediaServerItems(ctx)
	if err != nil {
		t.Fatalf("CountMediaServerItems 失败: %v", err)
	}
	// 期望电影：550(1) + 27205(1) + 100(1) + 独立短片A(1) + 独立短片B(1) = 5
	// 期望剧集：1399(1) + 100(1) = 2
	if movies != 5 || tvs != 2 {
		t.Fatalf("双媒体服去重统计结果异常: got movies=%d tvs=%d, want movies=5 tvs=2", movies, tvs)
	}
}

func TestCountMediaServerItemStatsEpisodeDedup(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "ms_ep_stats.db")
	d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	// 1. 尚无 seasoninfo 时 HasSeasonStats 应为 false，避免把缺季集快照误判为 0 集
	if _, err := d.Exec(ctx,
		`INSERT INTO mediaserveritem (server, item_id, item_type, title, tmdbid, seasoninfo) VALUES ('Emby', 'tv-empty', '电视剧', '空季集剧', 1001, '{}')`,
	); err != nil {
		t.Fatal(err)
	}
	st0, err := d.CountMediaServerItemStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st0.TVCount != 1 || st0.HasSeasonStats || st0.EpisodeCount != 0 || st0.TVWithSeasonCount != 0 {
		t.Fatalf("空 seasoninfo 统计异常: %+v", st0)
	}

	// 2. 双服同步同一部剧（tmdbid=1399）时合并季集并集去重，且同季内重复集号也去重
	// Emby: S1=[1,2,2,3], S2=[1,2] -> 5 集
	// Plex: S1=[2,3,4], S0=[1]     -> 与 Emby 合并后共 S0(1) + S1(1..4=4) + S2(1..2=2) = 7 集
	// 另一部单服剧（tmdbid=2002）：S1=[1..12] -> 12 集
	// 电影（tmdbid=550，双服去重）-> 1 部
	inserts := []struct {
		server, itemID, itemType, title string
		tmdbID                          int
		seasonInfo                      string
	}{
		{"Emby", "m1", "电影", "搏击俱乐部", 550, "{}"},
		{"Plex", "p-m1", "Movie", "Fight Club", 550, "{}"},
		{"Emby", "e-tv1", "电视剧", "权力的游戏", 1399, `{"1":[1,2,2,3],"2":[1,2]}`},
		{"Plex", "p-tv1", "Series", "Game of Thrones", 1399, `{"0":[1],"1":[2,3,4]}`},
		{"Emby", "e-tv2", "电视剧", "雪中悍刀行", 2002, `{"1":[1,2,3,4,5,6,7,8,9,10,11,12]}`},
	}
	for _, r := range inserts {
		if _, err := d.Exec(ctx,
			`INSERT INTO mediaserveritem (server, item_id, item_type, title, tmdbid, seasoninfo) VALUES (?, ?, ?, ?, ?, ?)`,
			r.server, r.itemID, r.itemType, r.title, r.tmdbID, r.seasonInfo,
		); err != nil {
			t.Fatal(err)
		}
	}

	st, err := d.CountMediaServerItemStats(ctx)
	if err != nil {
		t.Fatalf("CountMediaServerItemStats 失败: %v", err)
	}
	// 电影=1，剧集=3（1001 + 1399 + 2002），有效季集剧=2，总集数=7+12=19
	if st.MovieCount != 1 || st.TVCount != 3 || st.TVWithSeasonCount != 2 || !st.HasSeasonStats || st.EpisodeCount != 19 {
		t.Fatalf("剧集集数去重统计异常: got %+v, want movie=1 tv=3 withSeason=2 hasSeason=true ep=19", st)
	}

	// 3. 无 TMDBID 且同名不同年的翻拍片（1984 vs 2021）应计为 2 部，而非错误折叠为 1 部
	if _, err := d.Exec(ctx,
		`INSERT INTO mediaserveritem (server, item_id, item_type, title, year, tmdbid) VALUES
		 ('Emby', 'remake-84', '电影', '沙丘', '1984', NULL),
		 ('Emby', 'remake-21', '电影', '沙丘', '2021', NULL),
		 ('Plex', 'remake-21-dup', 'Movie', '沙丘', '2021', 0)`,
	); err != nil {
		t.Fatal(err)
	}
	stRemake, err := d.CountMediaServerItemStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stRemake.MovieCount != 3 {
		t.Fatalf("同名不同年无 TMDBID 电影去重异常: got movies=%d, want 3 (550 + 沙丘1984 + 沙丘2021)", stRemake.MovieCount)
	}
}

func TestGetMonthlyTransferStatsDedupAndMultiEpisode(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "monthly_stats.db")
	d, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	nowDate := time.Now().Format("2006-01-02 15:04:05")
	inserts := []struct {
		dest, mtype, title, year string
		tmdbID                   int
		seasons, episodes        string
		status                   bool
	}{
		// 同一部电影本月洗版两次 -> 只计 1 部
		{"/m/dune-1080p.mkv", "电影", "沙丘", "2021", 438631, "", "", true},
		{"/m/dune-4k.mkv", "Movie", "Dune", "2021", 438631, "", "", true},
		// 另一部失败记录不计入
		{"/m/fail.mkv", "电影", "失败片", "2024", 999, "", "", false},
		// 同一部剧（tmdbid=20001）不同译名 + 双集文件 E01-E03 + 重叠洗版 E02 + 单独 E05（洗版两次）
		// 期望：剧集部数=1，唯一集数=4（E01, E02, E03, E05）
		{"/tv/s01e01-e03.mkv", "电视剧", "雪中悍刀行", "2026", 20001, "S01", "E01-E03", true},
		{"/tv/s01e02-4k.mkv", "tv", "Sword Snow Stride", "2026", 20001, "S01", "E02", true},
		{"/tv/s01e05-v1.mkv", "电视剧", "雪中悍刀行", "2026", 20001, "S01", "E05", true},
		{"/tv/s01e05-v2.mkv", "电视剧", "雪中悍刀行", "2026", 20001, "S01", "E05", true},
		// 另一部 show 别名剧带 E00-E02 范围：应展开 E01、E02 计 2 集而不整段丢弃
		{"/tv/show2-e00-e02.mkv", "show", "特别篇剧集", "2026", 20002, "S01", "E00-E02", true},
	}
	for _, r := range inserts {
		if _, err := d.Exec(ctx,
			`INSERT INTO transferhistory (src, dest, type, title, year, tmdbid, seasons, episodes, status, date) VALUES ('/src', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			r.dest, r.mtype, r.title, r.year, r.tmdbID, r.seasons, r.episodes, r.status, nowDate,
		); err != nil {
			t.Fatal(err)
		}
	}
	// 下月/未来日期的异常记录不得计入本月
	nextMonthDate := time.Date(time.Now().Year(), time.Now().Month()+1, 5, 10, 0, 0, 0, time.Now().Location()).Format("2006-01-02 15:04:05")
	if _, err := d.Exec(ctx,
		`INSERT INTO transferhistory (src, dest, type, title, year, tmdbid, status, date) VALUES ('/src', '/m/future.mkv', '电影', '未来片', '2099', 888888, 1, ?)`,
		nextMonthDate,
	); err != nil {
		t.Fatal(err)
	}

	got, err := d.GetMonthlyTransferStats(ctx)
	if err != nil {
		t.Fatalf("GetMonthlyTransferStats 失败: %v", err)
	}
	if got.MovieCount != 1 || got.TVCount != 2 || got.EpisodeCount != 6 {
		t.Fatalf("本月入库去重统计异常: got %+v, want movie=1 tv=2 episode=6", got)
	}
}

func BenchmarkCountMediaServerItemStats2400TV(b *testing.B) {
	ctx := context.Background()
	d, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(b.TempDir(), "bench_ms_stats.db"),
		WALEnable:  true,
	})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = d.Close() }()

	rows := make([]db.MediaServerItemRow, 0, 3600)
	for i := 1; i <= 1200; i++ {
		rows = append(rows, db.MediaServerItemRow{
			Server:   "Emby",
			Library:  "电影",
			ItemID:   fmt.Sprintf("m-%d", i),
			ItemType: "电影",
			Title:    fmt.Sprintf("Movie %d", i),
			Year:     "2024",
			TMDBID:   100000 + i,
		})
	}
	season20 := map[int][]int{
		1: {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12},
		2: {1, 2, 3, 4, 5, 6, 7, 8},
	}
	for i := 1; i <= 2400; i++ {
		rows = append(rows, db.MediaServerItemRow{
			Server:     "Emby",
			Library:    "剧集",
			ItemID:     fmt.Sprintf("tv-%d", i),
			ItemType:   "电视剧",
			Title:      fmt.Sprintf("Show %d", i),
			Year:       "2025",
			TMDBID:     200000 + i,
			SeasonInfo: season20,
		})
	}
	if err := d.UpsertMediaServerItems(ctx, rows); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st, err := d.CountMediaServerItemStats(ctx)
		if err != nil || st.MovieCount != 1200 || st.TVCount != 2400 || st.EpisodeCount != 48000 {
			b.Fatalf("统计异常: got %+v err=%v", st, err)
		}
	}
}
