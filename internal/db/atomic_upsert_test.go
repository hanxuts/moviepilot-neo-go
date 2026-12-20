package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
)

// TestBugP1_02_MigrateDedupeLegacyDuplicates 验证存量无唯一索引的老库（含历史重复行与 sitestatistic 大小写不一致重复行）
// 经 db.Open 迁移后能够零报错幂等去重、正确合并统计并建立唯一索引，二次 Migrate 同样幂等成功。
func TestBugP1_02_MigrateDedupeLegacyDuplicates(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy_dups.db")

	// 1. 模拟旧版无 UNIQUE 约束的表结构并预置重复行
	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath, false, true))
	if err != nil {
		t.Fatalf("打开原始 SQLite 失败: %v", err)
	}
	legacyStmts := []string{
		`CREATE TABLE userconfig (id INTEGER PRIMARY KEY, username VARCHAR, key VARCHAR, value TEXT)`,
		`CREATE TABLE plugindata (id INTEGER PRIMARY KEY, plugin_id VARCHAR NOT NULL, key VARCHAR NOT NULL, value TEXT)`,
		`CREATE TABLE systemconfig (id INTEGER PRIMARY KEY, key VARCHAR, value TEXT)`,
		`CREATE TABLE sitestatistic (id INTEGER PRIMARY KEY, domain VARCHAR, success INTEGER, fail INTEGER, seconds INTEGER, lst_state INTEGER, lst_mod_date VARCHAR, note TEXT)`,

		`INSERT INTO userconfig (username, key, value) VALUES ('alice', 'prefs', '{"v":1}')`,
		`INSERT INTO userconfig (username, key, value) VALUES ('alice', 'prefs', '{"v":2}')`,
		`INSERT INTO userconfig (username, key, value) VALUES ('alice', 'prefs', '{"v":3}')`,
		`INSERT INTO userconfig (username, key, value) VALUES ('bob', 'prefs', '{"v":9}')`,

		`INSERT INTO plugindata (plugin_id, key, value) VALUES ('SamplePlugin', 'cursor', '{"n":1}')`,
		`INSERT INTO plugindata (plugin_id, key, value) VALUES ('SamplePlugin', 'cursor', '{"n":42}')`,

		`INSERT INTO systemconfig (key, value) VALUES ('DupSysKey', '"old"')`,
		`INSERT INTO systemconfig (key, value) VALUES ('DupSysKey', '"latest"')`,

		// sitestatistic 混合大小写、首尾空白与重复域名，最新行 seconds=0 应回退保留旧行有效 seconds=4
		`INSERT INTO sitestatistic (domain, success, fail, seconds, lst_state, lst_mod_date, note) VALUES ('Example.COM', 3, 1, 4, 1, '2026-12-17 08:00:00', '{"last_error":"timeout"}')`,
		`INSERT INTO sitestatistic (domain, success, fail, seconds, lst_state, lst_mod_date, note) VALUES (' example.com ', 5, 2, 0, 0, '2026-12-18 10:00:00', NULL)`,
		`INSERT INTO sitestatistic (domain, success, fail, seconds, lst_state, lst_mod_date, note) VALUES ('OTHER.example.org', 2, 0, 1, 0, '2026-12-18 09:00:00', NULL)`,
	}
	for _, stmt := range legacyStmts {
		if _, err := rawDB.ExecContext(ctx, stmt); err != nil {
			_ = rawDB.Close()
			t.Fatalf("预置旧库数据失败: %v\nSQL: %s", err, stmt)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("关闭原始 SQLite 失败: %v", err)
	}

	// 2. 使用 db.Open 接管并执行 Migrate
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("db.Open 接管含重复行旧库失败: %v", err)
	}
	defer func() { _ = d.Close() }()

	// 二次迁移必须完全幂等
	if err := d.Migrate(ctx); err != nil {
		t.Fatalf("二次幂等 Migrate 失败: %v", err)
	}

	// 3. 校验 userconfig 去重保留 MAX(id)
	var cnt int
	if err := d.QueryRow(ctx, `SELECT COUNT(1) FROM userconfig WHERE username = 'alice' AND key = 'prefs'`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("userconfig 去重后应为 1 行，实际 cnt=%d err=%v", cnt, err)
	}
	if val, ok, err := d.GetUserConfig(ctx, "alice", "prefs"); err != nil || !ok {
		t.Fatalf("GetUserConfig 失败: ok=%v err=%v", ok, err)
	} else if m, _ := val.(map[string]any); m["v"] != float64(3) {
		t.Fatalf("userconfig 应保留最新行 v=3，实际=%#v", val)
	}

	// 4. 校验 plugindata 去重保留 MAX(id)
	if err := d.QueryRow(ctx, `SELECT COUNT(1) FROM plugindata WHERE plugin_id = 'SamplePlugin' AND key = 'cursor'`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("plugindata 去重后应为 1 行，实际 cnt=%d err=%v", cnt, err)
	}
	if val, ok, err := d.GetPluginData(ctx, "SamplePlugin", "cursor"); err != nil || !ok {
		t.Fatalf("GetPluginData 失败: ok=%v err=%v", ok, err)
	} else if m, _ := val.(map[string]any); m["n"] != float64(42) {
		t.Fatalf("plugindata 应保留最新行 n=42，实际=%#v", val)
	}

	// 5. 校验 systemconfig 去重保留 MAX(id)
	if err := d.QueryRow(ctx, `SELECT COUNT(1) FROM systemconfig WHERE key = 'DupSysKey'`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("systemconfig 去重后应为 1 行，实际 cnt=%d err=%v", cnt, err)
	}
	if val, ok, err := d.GetConfig(ctx, "DupSysKey"); err != nil || !ok || val != "latest" {
		t.Fatalf("systemconfig 应保留最新值 latest，实际 ok=%v val=%#v err=%v", ok, val, err)
	}

	// 6. 校验 sitestatistic 归一化小写、统计合并与状态保留
	stats, err := d.ListSiteStatistics(ctx)
	if err != nil {
		t.Fatalf("ListSiteStatistics 失败: %v", err)
	}
	if len(stats) != 2 {
		t.Fatalf("sitestatistic 合并去重后应仅 2 行，实际=%d (%+v)", len(stats), stats)
	}
	byDom := make(map[string]SiteStatisticRow, len(stats))
	for _, st := range stats {
		byDom[st.Domain] = st
	}
	ex, ok := byDom["example.com"]
	if !ok {
		t.Fatalf("缺少归一化后的 example.com 行: %+v", stats)
	}
	if ex.Success != 8 || ex.Fail != 3 || ex.Seconds != 4 || ex.LstState != 0 || ex.LstModDate != "2026-12-18 10:00:00" || ex.Note != nil {
		t.Fatalf("example.com 合并结果不符合预期: %+v", ex)
	}
	if other, ok := byDom["other.example.org"]; !ok || other.Success != 2 {
		t.Fatalf("other.example.org 归一化结果异常: ok=%v row=%+v", ok, other)
	}
}

// TestBugP1_02_ConcurrentFirstWriteAtomicUpsert 验证 16 goroutine 并发首次写入同一 key 到
// SetUserConfig / SetPluginData / SetConfig / RecordSiteStatistic / BatchRecordSiteStatistics：
// 0 报错、每张表严格仅 1 行、统计计数严格准确，配合 -race 无数据竞态。
func TestBugP1_02_ConcurrentFirstWriteAtomicUpsert(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "concurrent_upsert.db")
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: dbPath, WALEnable: true})
	if err != nil {
		t.Fatalf("db.Open 失败: %v", err)
	}
	defer func() { _ = d.Close() }()

	const workers = 16
	runConcurrent := func(name string, fn func(i int) error) {
		t.Helper()
		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		start := make(chan struct{})
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				if err := fn(idx); err != nil {
					errCh <- err
				}
			}(i)
		}
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("%s 并发写入报错: %v", name, err)
		}
	}

	runConcurrent("SetUserConfig", func(i int) error {
		return d.SetUserConfig(ctx, "alice", "dashboard_layout", map[string]any{"worker": i})
	})
	runConcurrent("SetPluginData", func(i int) error {
		return d.SetPluginData(ctx, "SyncPlugin", "state_key", map[string]any{"worker": i})
	})
	runConcurrent("SetConfig", func(i int) error {
		return d.SetConfig(ctx, "ConcurrentSysKey", map[string]any{"worker": i})
	})
	runConcurrent("RecordSiteStatistic", func(i int) error {
		if i%2 == 0 {
			return d.RecordSiteStatistic(ctx, "Tracker.Example.ORG", true, 3, "")
		}
		return d.RecordSiteStatistic(ctx, "tracker.example.org", false, 0, "transient timeout")
	})
	runConcurrent("BatchRecordSiteStatistics", func(i int) error {
		return d.BatchRecordSiteStatistics(ctx, []SiteStatisticDelta{
			{
				Domain:       "Batch.Example.ORG",
				SuccessDelta: 2,
				FailDelta:    1,
				LastOK:       true,
				ElapsedSec:   2,
			},
		})
	})

	var cnt int
	if err := d.QueryRow(ctx, `SELECT COUNT(1) FROM userconfig WHERE username = 'alice' AND key = 'dashboard_layout'`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("userconfig 应严格仅 1 行，实际 cnt=%d err=%v", cnt, err)
	}
	if _, ok, err := d.GetUserConfig(ctx, "alice", "dashboard_layout"); err != nil || !ok {
		t.Fatalf("GetUserConfig 读回失败: ok=%v err=%v", ok, err)
	}

	if err := d.QueryRow(ctx, `SELECT COUNT(1) FROM plugindata WHERE plugin_id = 'SyncPlugin' AND key = 'state_key'`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("plugindata 应严格仅 1 行，实际 cnt=%d err=%v", cnt, err)
	}
	if _, ok, err := d.GetPluginData(ctx, "SyncPlugin", "state_key"); err != nil || !ok {
		t.Fatalf("GetPluginData 读回失败: ok=%v err=%v", ok, err)
	}

	if err := d.QueryRow(ctx, `SELECT COUNT(1) FROM systemconfig WHERE key = 'ConcurrentSysKey'`).Scan(&cnt); err != nil || cnt != 1 {
		t.Fatalf("systemconfig 应严格仅 1 行，实际 cnt=%d err=%v", cnt, err)
	}
	if _, ok, err := d.GetConfig(ctx, "ConcurrentSysKey"); err != nil || !ok {
		t.Fatalf("GetConfig 读回失败: ok=%v err=%v", ok, err)
	}

	var succ, fail, sec int
	if err := d.QueryRow(ctx, `SELECT COUNT(1), COALESCE(SUM(success),0), COALESCE(SUM(fail),0), COALESCE(MAX(seconds),0) FROM sitestatistic WHERE domain = 'tracker.example.org'`).Scan(&cnt, &succ, &fail, &sec); err != nil {
		t.Fatalf("查询 tracker.example.org 统计失败: %v", err)
	}
	if cnt != 1 || succ != 8 || fail != 8 || sec != 3 {
		t.Fatalf("RecordSiteStatistic 并发统计异常: cnt=%d succ=%d fail=%d sec=%d (want 1/8/8/3)", cnt, succ, fail, sec)
	}

	if err := d.QueryRow(ctx, `SELECT COUNT(1), COALESCE(SUM(success),0), COALESCE(SUM(fail),0), COALESCE(MAX(seconds),0) FROM sitestatistic WHERE domain = 'batch.example.org'`).Scan(&cnt, &succ, &fail, &sec); err != nil {
		t.Fatalf("查询 batch.example.org 统计失败: %v", err)
	}
	if cnt != 1 || succ != 32 || fail != 16 || sec != 2 {
		t.Fatalf("BatchRecordSiteStatistics 并发统计异常: cnt=%d succ=%d fail=%d sec=%d (want 1/32/16/2)", cnt, succ, fail, sec)
	}
}
