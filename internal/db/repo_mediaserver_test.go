package db

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestMediaServerItemUpsertAndPresenceQuery(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "ms.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = d.Close() }()

	if err := d.UpsertMediaServerItems(ctx, []MediaServerItemRow{
		{
			Server:   "Emby",
			Library:  "电影",
			ItemID:   "mv1",
			ItemType: "电影",
			Title:    "星际穿越",
			Year:     "2014",
			TMDBID:   157336,
			IMDBID:   "tt0816692",
		},
		{
			Server:     "Emby",
			Library:    "动漫",
			ItemID:     "tv1",
			ItemType:   "电视剧",
			Title:      "吞噬星空",
			Year:       "2020",
			TMDBID:     101172,
			SeasonInfo: map[int][]int{1: {1, 2, 3, 4, 5}},
		},
	}); err != nil {
		t.Fatalf("UpsertMediaServerItems 失败: %v", err)
	}

	mvPres, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 157336, "", "星际穿越", "2014")
	if err != nil || !mvPres.MovieExists {
		t.Fatalf("期望查询到电影已存在: pres=%+v err=%v", mvPres, err)
	}

	tvPres, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeTV, 101172, "", "吞噬星空", "2020")
	if err != nil || !reflect.DeepEqual(tvPres.SeasonEpisodes[1], []int{1, 2, 3, 4, 5}) {
		t.Fatalf("期望查询到剧集 S01 [1..5]: pres=%+v err=%v", tvPres, err)
	}

	// 验证同 (server, item_id) 覆盖更新
	if err := d.UpsertMediaServerItems(ctx, []MediaServerItemRow{
		{
			Server:     "Emby",
			Library:    "动漫",
			ItemID:     "tv1",
			ItemType:   "电视剧",
			Title:      "吞噬星空",
			Year:       "2020",
			TMDBID:     101172,
			SeasonInfo: map[int][]int{1: {1, 2, 3, 4, 5, 6}},
		},
	}); err != nil {
		t.Fatalf("UpsertMediaServerItems 更新失败: %v", err)
	}
	tvPres2, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeTV, 101172, "", "", "")
	if err != nil || !reflect.DeepEqual(tvPres2.SeasonEpisodes[1], []int{1, 2, 3, 4, 5, 6}) {
		t.Fatalf("期望 Upsert 后更新为 [1..6]: pres=%+v err=%v", tvPres2, err)
	}

	// 验证局部同步（如 GetLatestItems）未携带 SeasonInfo 或外部 ID 时绝不覆盖清空库里已有季集与 TMDBID
	if err := d.UpsertMediaServerItems(ctx, []MediaServerItemRow{
		{
			Server:   "Emby",
			Library:  "动漫",
			ItemID:   "tv1",
			ItemType: "电视剧",
			Title:    "吞噬星空",
			Year:     "2020",
			TMDBID:   0,
		},
	}); err != nil {
		t.Fatalf("空 SeasonInfo/TMDBID Upsert 失败: %v", err)
	}
	tvPresKeep, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeTV, 101172, "", "", "")
	if err != nil || !reflect.DeepEqual(tvPresKeep.SeasonEpisodes[1], []int{1, 2, 3, 4, 5, 6}) {
		t.Fatalf("空 SeasonInfo/TMDBID Upsert 不应清空已有季集与 TMDBID: pres=%+v err=%v", tvPresKeep, err)
	}

	// 验证 PruneMediaServerItemsForServer 与 PruneRemovedMediaServers 精准清理删片与停用服残留
	if err := d.UpsertMediaServerItems(ctx, []MediaServerItemRow{
		{Server: "Emby", Library: "电影", ItemID: "mv-deleted", ItemType: "电影", Title: "已删电影", TMDBID: 999001},
		{Server: "OldPlex", Library: "电影", ItemID: "p1", ItemType: "电影", Title: "旧服残留", TMDBID: 999002},
	}); err != nil {
		t.Fatal(err)
	}
	pruned, err := d.PruneMediaServerItemsForServer(ctx, "Emby", []string{"mv1", "tv1"})
	if err != nil || pruned != 1 {
		t.Fatalf("期望清理 Emby 已删条目 1 条，实际 pruned=%d err=%v", pruned, err)
	}
	prunedAgain, err := d.PruneMediaServerItemsForServer(ctx, "Emby", []string{"mv1", "tv1"})
	if err != nil || prunedAgain != 0 {
		t.Fatalf("二次清理应为 0（无多余写入），实际 pruned=%d err=%v", prunedAgain, err)
	}
	prunedSrv, err := d.PruneRemovedMediaServers(ctx, []string{"Emby"})
	if err != nil || prunedSrv != 1 {
		t.Fatalf("期望清理停用服 OldPlex 残留 1 条，实际 pruned=%d err=%v", prunedSrv, err)
	}
	stAfterPrune, err := d.CountMediaServerItemStats(ctx)
	if err != nil || stAfterPrune.MovieCount != 1 || stAfterPrune.TVCount != 1 || stAfterPrune.EpisodeCount != 6 {
		t.Fatalf("清理后统计异常: got %+v err=%v", stAfterPrune, err)
	}

	// 验证近期整理成功记录兜底解析 S01 / E07-E09
	_, err = d.Exec(ctx, `INSERT INTO transferhistory (src, dest, mode, type, title, year, tmdbid, seasons, episodes, status, date) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		"/src/ep.mkv", "/dest/ep.mkv", "copy", "电视剧", "吞噬星空", "2020", 101172, "S01", "E07-E09", true, time.Now().Format("2006-01-02 15:04:05"))
	if err != nil {
		t.Fatalf("插入 transferhistory 失败: %v", err)
	}
	tfPres, err := d.QueryRecentTransferPresence(ctx, domain.MediaTypeTV, 101172, time.Now().Add(-time.Hour))
	if err != nil || !reflect.DeepEqual(tfPres.SeasonEpisodes[1], []int{7, 8, 9}) {
		t.Fatalf("期望解析近期整理集号 [7,8,9]: pres=%+v err=%v", tfPres, err)
	}
}

func TestQueryVerifiedTransferPresenceVariantAndLocalIsolation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(tmp, "verified_tf.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer func() { _ = d.Close() }()

	ep1Local := filepath.Join(tmp, "Show.S01E01.mkv")
	ep2VariantLocal := filepath.Join(tmp, "Show.S01E02.加更版.mkv")
	ep6SrcVariantLocal := filepath.Join(tmp, "Show.S01E06.mkv")
	ep7StrmLocal := filepath.Join(tmp, "Show.S01E07.strm")
	if err := os.WriteFile(ep1Local, []byte("e1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ep2VariantLocal, []byte("e2-plus"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ep6SrcVariantLocal, []byte("e6-src-var"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ep7StrmLocal, []byte("http://115/strm"), 0o644); err != nil {
		t.Fatal(err)
	}

	rows := []struct {
		src, dest, storage, ep string
		ok                     bool
	}{
		{"/dl/e1.mkv", ep1Local, "local", "E01", true},
		{"/dl/e2_plus.mkv", ep2VariantLocal, "local", "E02", true},
		{"/dl/e3.mkv", filepath.Join(tmp, "Show.S01E03.deleted.mkv"), "local", "E03", true},
		{"/dl/e4.mkv", "/115/Show/S01E04.mkv", "u115", "E04", true},
		{"/dl/e5_pure.mkv", "/115/Show/S01E05.纯享版.mkv", "u115", "E05", true},
		{"/dl/Show.S01E06.纯享版.mkv", ep6SrcVariantLocal, "local", "E06", true},
		{"/dl/e7.mkv", ep7StrmLocal, "local", "E07", true},
		{"/dl/e8.mkv", ep1Local, "local", "E08", false},
	}
	for _, r := range rows {
		if _, err := d.Exec(ctx,
			`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, seasons, episodes, status, date) VALUES (?, 'local', ?, ?, 'copy', '电视剧', 'Show', 700101, 'S01', ?, ?, '2026-12-01 00:00:00')`,
			r.src, r.dest, r.storage, r.ep, r.ok,
		); err != nil {
			t.Fatal(err)
		}
	}

	// QueryVerifiedTransferPresence：含在盘本地 E01/E07(.strm) 与云端正片 E04，排除衍生变体 E02/E05/E06、已删本地 E03 及失败 E08
	allPres, err := d.QueryVerifiedTransferPresence(ctx, domain.MediaTypeTV, 700101)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(allPres.SeasonEpisodes[1], []int{1, 4, 7}) {
		t.Fatalf("QueryVerifiedTransferPresence 期望 [1 4 7]，实际=%v", allPres.SeasonEpisodes[1])
	}

	// QueryVerifiedLocalTransferPresence：仅含在盘本地实体正片 E01，排除云端 E04/E05、孤立 .strm E07、衍生变体 E02/E06、已删本地 E03 及失败 E08
	localPres, err := d.QueryVerifiedLocalTransferPresence(ctx, domain.MediaTypeTV, 700101)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(localPres.SeasonEpisodes[1], []int{1}) {
		t.Fatalf("QueryVerifiedLocalTransferPresence 期望 [1]，实际=%v", localPres.SeasonEpisodes[1])
	}

	// 电影场景：云端电影仅在 QueryVerifiedTransferPresence 命中，QueryVerifiedLocalTransferPresence 不得误复活
	if _, err := d.Exec(ctx,
		`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, status, date) VALUES ('/dl/m.mkv', 'local', '/115/Movie/M.mkv', 'u115', 'copy', '电影', 'Cloud Movie', 700102, ?, '2026-12-01 00:00:00')`,
		true,
	); err != nil {
		t.Fatal(err)
	}
	mvAll, err := d.QueryVerifiedTransferPresence(ctx, domain.MediaTypeMovie, 700102)
	if err != nil || !mvAll.MovieExists {
		t.Fatalf("云端电影 QueryVerifiedTransferPresence 应命中: pres=%+v err=%v", mvAll, err)
	}
	mvLocal, err := d.QueryVerifiedLocalTransferPresence(ctx, domain.MediaTypeMovie, 700102)
	if err != nil || mvLocal.MovieExists {
		t.Fatalf("云端电影 QueryVerifiedLocalTransferPresence 不应命中: pres=%+v err=%v", mvLocal, err)
	}
}
