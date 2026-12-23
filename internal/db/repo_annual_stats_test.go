package db

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestAggregateMPAnnualStats_FullAndMemberIsolation(t *testing.T) {
	ctx := context.Background()
	database, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: ":memory:",
	})
	if err != nil {
		t.Fatalf("open sqlite memory db: %v", err)
	}
	defer database.Close()

	if err := database.Migrate(ctx); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	// 1. 写入两条下载记录（分属 alice 与 admin，检验制作组提取与伪组过滤）
	_, err = database.Exec(ctx, `
		INSERT INTO downloadhistory (path, type, title, year, tmdbid, poster, download_hash, torrent_name, torrent_site, username, channel, date, version_rule_id)
		VALUES
		('/dl/1', '电视剧', '机智的医生生活', '2020', 99001, 'https://image.tmdb.org/t/p/w500/hospital_playlist.jpg', 'hash_alice_1', 'Hospital.Playlist.S01E01.2020.2160p.WEB-DL.H265.DV-ADWeb.mkv', '观众', 'alice', 'Subscribe', '2026-05-10 21:00:00', ''),
		('/dl/2', '电影', '蜘蛛侠：崭新之日', '2026', 99002, '/spiderman_poster.jpg', 'hash_admin_1', '[LoliHouse] Spider-Man Brand New Day [2160p]', '馒头', 'admin', 'Manual', '2026-08-15 22:30:00', 'wash_4k_dv')
	`)
	if err != nil {
		t.Fatalf("insert downloadhistory: %v", err)
	}

	// 2. 写入订阅与整理历史（连续两天，检验 streak 与字节提取）
	_, err = database.Exec(ctx, `
		INSERT INTO subscribe (name, year, type, tmdbid, poster, vote, best_version, state, date, username)
		VALUES ('机智的医生生活', '2020', '电视剧', 99001, '/hospital_playlist.jpg', 8.8, 1, 'R', '2026-05-09 10:00:00', 'alice')
	`)
	if err != nil {
		t.Fatalf("insert subscribe: %v", err)
	}

	_, err = database.Exec(ctx, `
		INSERT INTO transferhistory (src, dest, dest_storage, dest_fileitem, mode, type, title, year, tmdbid, image, download_hash, status, date)
		VALUES
		('/src/1.mkv', '/dst/1.mkv', 'u115', '{"size":4294967296}', 'move', '电视剧', '机智的医生生活', '2020', 99001, 'https://image.tmdb.org/t/p/w500/hospital_playlist.jpg', 'hash_alice_1', 1, '2026-05-10 21:15:00'),
		('/src/2.mkv', '/dst/2.mkv', 'u115', '{"size":21474836480}', 'move', '电影', '蜘蛛侠：崭新之日', '2026', 99002, 'https://image.tmdb.org/t/p/w500/spiderman_poster.jpg', 'hash_admin_1', 1, '2026-05-11 23:40:00')
	`)
	if err != nil {
		t.Fatalf("insert transferhistory: %v", err)
	}

	// 3. 写入 siteuserdata（中间含一天异常归零毛刺，验证净增不会因 0->2000 暴涨双倍）
	_, err = database.Exec(ctx, `
		INSERT INTO siteuserdata (domain, name, upload, download, bonus, seeding, seeding_size, updated_day)
		VALUES
		('audiences.me', '观众', 1000000000000, 100000000000, 1000, 50, 500000000000, '2026-01-05'),
		('audiences.me', '观众', 0, 0, 0, 0, 0, '2026-04-01'),
		('audiences.me', '观众', 1500000000000, 120000000000, 2500, 80, 900000000000, '2026-12-20')
	`)
	if err != nil {
		t.Fatalf("insert siteuserdata: %v", err)
	}

	// A. 超管全站聚合验证
	globalRes, err := database.AggregateMPAnnualStats(ctx, pluginsdk.MPAnnualStatsQuery{
		StartDate: "2026-01-01",
		EndDate:   "2026-12-31",
	}, MPAnnualScopeOptions{
		AllowTransfer:  true,
		AllowSubscribe: true,
		AllowSite:      true,
	})
	if err != nil {
		t.Fatalf("AggregateMPAnnualStats global: %v", err)
	}
	if globalRes.Transfer == nil || globalRes.Transfer.SuccessCount != 2 || globalRes.Transfer.MaxStreakDays != 2 {
		t.Fatalf("unexpected transfer stats: %+v", globalRes.Transfer)
	}
	if globalRes.Sites == nil || globalRes.Sites.NetUploadBytes != 500_000_000_000 {
		t.Fatalf("expected anti-spike net upload 500GB, got: %+v", globalRes.Sites)
	}
	if globalRes.Download == nil || len(globalRes.Download.TopGroups) != 2 {
		t.Fatalf("expected 2 release groups (ADWeb, LoliHouse), got: %+v", globalRes.Download)
	}

	// B. 家庭成员 alice 物理隔离验证
	aliceRes, err := database.AggregateMPAnnualStats(ctx, pluginsdk.MPAnnualStatsQuery{
		StartDate: "2026-01-01",
		EndDate:   "2026-12-31",
		Username:  "alice",
	}, MPAnnualScopeOptions{
		AllowTransfer:  true,
		AllowSubscribe: true,
		AllowSite:      true,
	})
	if err != nil {
		t.Fatalf("AggregateMPAnnualStats alice: %v", err)
	}
	if aliceRes.Sites != nil {
		t.Fatalf("member scope MUST omit global Sites, got sites=%v", aliceRes.Sites)
	}
	if aliceRes.Download == nil || aliceRes.Download.TotalGrabs != 1 || len(aliceRes.Download.TopSites) != 0 {
		t.Fatalf("member download isolation failed: %+v", aliceRes.Download)
	}
	if aliceRes.Transfer == nil || aliceRes.Transfer.SuccessCount != 1 {
		t.Fatalf("member transfer should only include alice's item (1), got: %+v", aliceRes.Transfer)
	}
	if len(aliceRes.TopWorks) != 1 || !strings.Contains(aliceRes.TopWorks[0].Title, "机智的医生生活") {
		t.Fatalf("member top works leaked admin item: %+v", aliceRes.TopWorks)
	}
}
