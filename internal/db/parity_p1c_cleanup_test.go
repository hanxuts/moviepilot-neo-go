package db

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestParityP1C_D203_DownloadFilesOrphanCleanup(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "p1c_d203.db"),
	})
	if err != nil {
		t.Fatalf("Open db failed: %v", err)
	}
	defer d.Close()
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}

	// 1. 两条同 hash 下载历史（大小写混合）共用同一组 downloadfiles
	id1, err := d.InsertDownloadHistory(ctx, &DownloadHistoryRow{
		Path:         "/downloads/show/ep01.mkv",
		Type:         "电视剧",
		Title:        "Example Show",
		Downloader:   "qb",
		DownloadHash: "AaBbCc1122334455667788990011223344556677",
		TorrentName:  "Example.Show.S01.Pack",
	})
	if err != nil {
		t.Fatalf("InsertDownloadHistory #1 failed: %v", err)
	}
	id2, err := d.InsertDownloadHistory(ctx, &DownloadHistoryRow{
		Path:         "/downloads/show/ep02.mkv",
		Type:         "电视剧",
		Title:        "Example Show",
		Downloader:   "qb",
		DownloadHash: "aabbcc1122334455667788990011223344556677",
		TorrentName:  "Example.Show.S01.Pack",
	})
	if err != nil {
		t.Fatalf("InsertDownloadHistory #2 failed: %v", err)
	}
	_, err = d.Exec(ctx, `INSERT INTO downloadfiles (downloader, download_hash, fullpath, savepath, filepath, torrentname, state) VALUES (?, ?, ?, ?, ?, ?, 1)`,
		"qb", "aabbcc1122334455667788990011223344556677", "/downloads/show/ep01.mkv", "/downloads/show", "ep01.mkv", "Example.Show.S01.Pack")
	if err != nil {
		t.Fatalf("insert downloadfiles #1 failed: %v", err)
	}
	_, err = d.Exec(ctx, `INSERT INTO downloadfiles (downloader, download_hash, fullpath, savepath, filepath, torrentname, state) VALUES (?, ?, ?, ?, ?, ?, 1)`,
		"qb", "AABBCC1122334455667788990011223344556677", "/downloads/show/ep02.mkv", "/downloads/show", "ep02.mkv", "Example.Show.S01.Pack")
	if err != nil {
		t.Fatalf("insert downloadfiles #2 failed: %v", err)
	}

	// 删除第 1 条历史：仍存在同 hash 第 2 条历史，不得清掉 downloadfiles
	out1, err := d.DeleteDownloadHistoryWithOrphanCleanup(ctx, id1)
	if err != nil || !out1.Deleted || out1.RemovedOrphanFiles != 0 {
		t.Fatalf("仍有同 hash 历史时不应清理 downloadfiles，实际 out=%+v err=%v", out1, err)
	}
	var cnt int64
	_ = d.QueryRow(ctx, `SELECT COUNT(*) FROM downloadfiles`).Scan(&cnt)
	if cnt != 2 {
		t.Fatalf("期望残留 2 行 downloadfiles，实际 %d", cnt)
	}

	// 删除第 2 条历史：已无其他同 hash 历史，应事务级联清理全部 2 行孤儿 downloadfiles
	out2, err := d.DeleteDownloadHistoryWithOrphanCleanup(ctx, id2)
	if err != nil || !out2.Deleted || out2.RemovedOrphanFiles != 2 {
		t.Fatalf("删除最后一条同 hash 历史后应清理 2 行孤儿 downloadfiles，实际 out=%+v err=%v", out2, err)
	}
	_ = d.QueryRow(ctx, `SELECT COUNT(*) FROM downloadfiles`).Scan(&cnt)
	if cnt != 0 {
		t.Fatalf("期望孤儿 downloadfiles 为 0，实际 %d", cnt)
	}

	// 2. DeleteDownloadFilesBySrcOrHash：单文件精准删 + cleanAllForHash 整包删
	_, _ = d.InsertDownloadHistory(ctx, &DownloadHistoryRow{
		Path:         "/downloads/movie/a.mkv",
		Type:         "电影",
		Title:        "Example Movie",
		Downloader:   "qb",
		DownloadHash: "1122334455667788990011223344556677889900",
		TorrentName:  "Example.Movie.2025",
	})
	_, _ = d.Exec(ctx, `INSERT INTO downloadfiles (downloader, download_hash, fullpath, state) VALUES (?, ?, ?, 1)`,
		"qb", "1122334455667788990011223344556677889900", "/downloads/movie/a.mkv")
	_, _ = d.Exec(ctx, `INSERT INTO downloadfiles (downloader, download_hash, fullpath, state) VALUES (?, ?, ?, 1)`,
		"qb", "1122334455667788990011223344556677889900", "/downloads/movie/b.mkv")

	// cleanAllForHash=false 且 downloadhistory 仍存在：仅删匹配的 fullpath 行
	n, err := d.DeleteDownloadFilesBySrcOrHash(ctx, "/downloads/movie/a.mkv", "1122334455667788990011223344556677889900", false)
	if err != nil || n != 1 {
		t.Fatalf("仅按 fullpath 删除期望 1 行，实际 n=%d err=%v", n, err)
	}
	// cleanAllForHash=true（删种场景）：清理该 hash 剩余行
	n, err = d.DeleteDownloadFilesBySrcOrHash(ctx, "", "1122334455667788990011223344556677889900", true)
	if err != nil || n != 1 {
		t.Fatalf("按 hash 清理剩余行期望 1 行，实际 n=%d err=%v", n, err)
	}
}

func TestParityP1C_D801_ListStrmByCloudPathPrefix(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "p1c_d801.db"),
	})
	if err != nil {
		t.Fatalf("Open db failed: %v", err)
	}
	defer d.Close()
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}

	now := time.Now().UTC()
	recs := []*domain.StrmRecord{
		{StrmPath: "/strm/tv/ShowA/S01/E01.strm", MediaRelPath: "tv/ShowA/S01/E01.mkv", StorageSlug: "u115", RemoteFileID: "f1", CloudPath: "/media/tv/ShowA/S01/E01.mkv", UpdatedAt: now},
		{StrmPath: "/strm/tv/ShowA/S01/E02.strm", MediaRelPath: "tv/ShowA/S01/E02.mkv", StorageSlug: "115", RemoteFileID: "f2", CloudPath: "/media/tv/ShowA/S01/E02.mkv", UpdatedAt: now},
		{StrmPath: "/strm/tv/ShowA2/S01/E01.strm", MediaRelPath: "tv/ShowA2/S01/E01.mkv", StorageSlug: "u115", RemoteFileID: "f3", CloudPath: "/media/tv/ShowA2/S01/E01.mkv", UpdatedAt: now},
		{StrmPath: "/strm139/tv/ShowA/S01/E01.strm", MediaRelPath: "tv/ShowA/S01/E01.mkv", StorageSlug: "u139", RemoteFileID: "g1", CloudPath: "/media/tv/ShowA/S01/E01.mkv", UpdatedAt: now},
	}
	for _, r := range recs {
		if err := d.UpsertStrmRecord(ctx, r); err != nil {
			t.Fatalf("UpsertStrmRecord failed: %v", err)
		}
	}

	// u115 查询 /media/tv/ShowA 必须命中 u115 + 历史别名 115 共 2 条，不串 ShowA2 也不串 u139
	got115, err := d.ListStrmByCloudPathPrefix(ctx, "u115", "/media/tv/ShowA/")
	if err != nil {
		t.Fatalf("ListStrmByCloudPathPrefix u115 failed: %v", err)
	}
	if len(got115) != 2 {
		t.Fatalf("期望命中 2 条 u115 记录，实际 %d: %+v", len(got115), got115)
	}

	// u139 查询仅命中 1 条
	got139, err := d.ListStrmByCloudPathPrefix(ctx, "u139", "/media/tv/ShowA")
	if err != nil || len(got139) != 1 || got139[0].RemoteFileID != "g1" {
		t.Fatalf("u139 查询异常: got=%+v err=%v", got139, err)
	}

	// 严禁接受根目录 "/" 或空字符串
	if gotRoot, err := d.ListStrmByCloudPathPrefix(ctx, "u115", "/"); err != nil || len(gotRoot) != 0 {
		t.Fatalf("根目录前缀必须返回空，实际 got=%+v err=%v", gotRoot, err)
	}
}
