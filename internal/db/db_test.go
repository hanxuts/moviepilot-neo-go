package db_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

func TestLegacySQLiteTakeoverBackupAndRollingLimit(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "user.db")

	// 1. 构造模拟存量 Python user.db（仅有旧表、不含 5 张新表，且保留 mediaserveritem.tvdbid VARCHAR 与中文 MediaType）
	rawConn, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	legacySQL := []string{
		`CREATE TABLE "user" (id INTEGER PRIMARY KEY, name VARCHAR NOT NULL, hashed_password VARCHAR, is_active BOOLEAN, is_superuser BOOLEAN, is_otp BOOLEAN, otp_secret VARCHAR, settings TEXT, email VARCHAR, avatar VARCHAR, notification_identity VARCHAR(32) DEFAULT '')`,
		`INSERT INTO "user" (id, name, hashed_password, is_active, is_superuser, notification_identity) VALUES (1, 'admin', '$2b$12$dummyhash', 1, 1, 'ident001')`,
		`CREATE TABLE systemconfig (id INTEGER PRIMARY KEY, key VARCHAR, value TEXT)`,
		`INSERT INTO systemconfig (key, value) VALUES ('LegacyKey', '"keep_me"')`,
		`CREATE TABLE mediaserveritem (id INTEGER PRIMARY KEY, server VARCHAR, item_id VARCHAR, item_type VARCHAR, title VARCHAR, tvdbid VARCHAR)`,
		`INSERT INTO mediaserveritem (server, item_id, item_type, title, tvdbid) VALUES ('emby', 'it1', '电视剧', 'TestTV', 'tvdb-9981')`,
	}
	for _, stmt := range legacySQL {
		if _, err := rawConn.Exec(stmt); err != nil {
			t.Fatalf("构建存量测试库失败: %v", err)
		}
	}
	_ = rawConn.Close()

	// 2. 提前放置 3 份历史备份，验证首次接管新建第 4 份后自动滚动裁剪回 3 份
	for i := 1; i <= 3; i++ {
		oldBak := filepath.Join(tmpDir, "user.db.pre_neo_go.2025010"+string(rune('0'+i))+"_000000.bak")
		if err := os.WriteFile(oldBak, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		ts := time.Date(2025, 1, i, 0, 0, 0, 0, time.UTC)
		_ = os.Chtimes(oldBak, ts, ts)
	}

	// 3. 接管挂载存量 user.db
	d, err := db.Open(ctx, db.Config{
		Type:           "sqlite",
		SQLitePath:     dbPath,
		WALEnable:      true,
		AutoBackupKeep: 3,
	})
	if err != nil {
		t.Fatalf("接管存量 user.db 失败: %v", err)
	}
	defer d.Close()

	if d.LastBackupPath == "" {
		t.Fatalf("首次接管不含扩展表的存量 user.db 必须触发自动在线备份")
	}
	if _, err := os.Stat(d.LastBackupPath); err != nil {
		t.Fatalf("备份文件不存在: %s (%v)", d.LastBackupPath, err)
	}

	// 检查滚动保留份数 <= 3
	entries, _ := os.ReadDir(tmpDir)
	bakCount := 0
	for _, e := range entries {
		if strings.Contains(e.Name(), ".pre_neo_go.") && strings.HasSuffix(e.Name(), ".bak") {
			bakCount++
		}
	}
	if bakCount != 3 {
		t.Fatalf("滚动备份应严格保留 3 份，实际=%d", bakCount)
	}

	// 4. 校验既有数据与列定义 100% 完好
	u, err := d.GetUserByName(ctx, "admin")
	if err != nil || u == nil || u.HashedPassword != "$2b$12$dummyhash" {
		t.Fatalf("存量用户读取损坏: u=%+v err=%v", u, err)
	}
	var tvdb string
	if err := d.QueryRow(ctx, `SELECT tvdbid FROM mediaserveritem WHERE item_id = ?`, "it1").Scan(&tvdb); err != nil || tvdb != "tvdb-9981" {
		t.Fatalf("存量 mediaserveritem.tvdbid VARCHAR 读取异常: tvdb=%q err=%v", tvdb, err)
	}
	val, ok, err := d.GetConfig(ctx, "LegacyKey")
	if err != nil || !ok || val != "keep_me" {
		t.Fatalf("存量 systemconfig 读取异常: val=%v ok=%v err=%v", val, ok, err)
	}

	// 5. 校验 WAL 截断可执行
	if err := d.WALTruncate(ctx); err != nil {
		t.Fatalf("WALTruncate 失败: %v", err)
	}
}

func TestPostgresRebind(t *testing.T) {
	in := `SELECT * FROM systemconfig WHERE key = ? AND note != 'why? ''really?''' AND id > ?`
	got := db.RebindForDialect(db.DialectPostgres, in)
	want := `SELECT * FROM systemconfig WHERE key = $1 AND note != 'why? ''really?''' AND id > $2`
	if got != want {
		t.Fatalf("PostgreSQL Rebind 错位:\ngot:  %s\nwant: %s", got, want)
	}
	if db.RebindForDialect(db.DialectSQLite, in) != in {
		t.Fatalf("SQLite 方言不应改写占位符")
	}
}

func TestTransferHistoryWildcardStatusSizeAndMovieE00Sanitize(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "history.db")
	d, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: dbPath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	defer d.Close()

	// 创建真实本地文件用于验证 os.Stat 兜底回填体积
	realMovieDest := filepath.Join(tmpDir, "Your.Name.2016.mkv")
	movieBytes := make([]byte, 4096)
	if err := os.WriteFile(realMovieDest, movieBytes, 0o600); err != nil {
		t.Fatalf("写入测试视频文件失败: %v", err)
	}

	// 插入 3 条历史：1 条带脏 E00 且无 src_fileitem 的电影、1 条带 src_fileitem.size 的成功剧集、1 条失败记录
	if _, err := d.Exec(ctx,
		`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, category, title, year, episodes, status, date)
		 VALUES (?, 'local', ?, 'local', 'link', '电影', '动画电影', '你的名字。', '2016', 'E00', 1, '2026-12-10 15:51:00')`,
		"/downloads/Your.Name.2016.mkv", realMovieDest,
	); err != nil {
		t.Fatalf("插入电影历史失败: %v", err)
	}
	if _, err := d.Exec(ctx,
		`INSERT INTO transferhistory (src, src_storage, src_fileitem, dest, dest_storage, mode, type, category, title, year, seasons, episodes, status, date)
		 VALUES (?, 'local', ?, ?, 'local', 'link', '电视剧', '日番', '死神', '2004', 'S02', 'E42', 1, '2026-12-10 16:00:00')`,
		"/downloads/Bleach.S02E42.mkv", `{"size":941455769}`, "/media/日番/死神/S02E42.mkv",
	); err != nil {
		t.Fatalf("插入剧集历史失败: %v", err)
	}
	if _, err := d.Exec(ctx,
		`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, category, title, status, errmsg, date)
		 VALUES (?, 'local', '', 'local', 'move', '电视剧', '日韩剧', '政盗鲁邦', 0, '未匹配到媒体信息', '2026-12-10 16:05:00')`,
		"/downloads/Lupin.S01E09.mkv",
	); err != nil {
		t.Fatalf("插入失败历史失败: %v", err)
	}

	// 1. 全量查询：验证电影 E00 被清洗、本地文件 os.Stat 回填 4096、src_fileitem.size 回填 941455769
	list, total, err := d.ListTransferHistory(ctx, "", nil, 1, 1000)
	if err != nil {
		t.Fatalf("ListTransferHistory 失败: %v", err)
	}
	if total != 3 || len(list) != 3 {
		t.Fatalf("期望 3 条，实际 total=%d len=%d", total, len(list))
	}
	var movieRow, tvRow *db.TransferHistoryView
	for i := range list {
		switch list[i].Title {
		case "你的名字。":
			movieRow = &list[i]
		case "死神":
			tvRow = &list[i]
		}
	}
	if movieRow == nil || movieRow.Episodes != "" || movieRow.Size != 4096 || movieRow.Category != "动画电影" {
		t.Fatalf("电影历史记录清洗/回填异常: %+v", movieRow)
	}
	if tvRow == nil || tvRow.Size != 941455769 || tvRow.Seasons != "S02" || tvRow.Episodes != "E42" {
		t.Fatalf("剧集历史记录体积异常: %+v", tvRow)
	}

	// 2. 通配符搜索：*名字? 命中电影
	wildList, wildTotal, err := d.ListTransferHistory(ctx, "*名字?", nil, 1, 50)
	if err != nil {
		t.Fatalf("通配符查询失败: %v", err)
	}
	if wildTotal != 1 || len(wildList) != 1 || wildList[0].Title != "你的名字。" {
		t.Fatalf("通配符 *名字? 期望命中《你的名字。》，实际 total=%d list=%+v", wildTotal, wildList)
	}

	// 3. 中文快捷状态搜索：「失败」与「成功」
	failList, failTotal, err := d.ListTransferHistory(ctx, "失败", nil, 1, 50)
	if err != nil || failTotal != 1 || len(failList) != 1 || failList[0].Status {
		t.Fatalf("中文状态搜索「失败」异常: total=%d list=%+v err=%v", failTotal, failList, err)
	}
	okList, okTotal, err := d.ListTransferHistory(ctx, "成功", nil, 1, 50)
	if err != nil || okTotal != 2 || len(okList) != 2 {
		t.Fatalf("中文状态搜索「成功」异常: total=%d len=%d err=%v", okTotal, len(okList), err)
	}

	// 4. 清空全部记录
	deleted, err := d.ClearTransferHistory(ctx)
	if err != nil || deleted != 3 {
		t.Fatalf("ClearTransferHistory 期望删除 3 条，实际 deleted=%d err=%v", deleted, err)
	}
	afterList, afterTotal, err := d.ListTransferHistory(ctx, "", nil, 1, 50)
	if err != nil || afterTotal != 0 || len(afterList) != 0 {
		t.Fatalf("清空后应无记录: total=%d len=%d err=%v", afterTotal, len(afterList), err)
	}
}
