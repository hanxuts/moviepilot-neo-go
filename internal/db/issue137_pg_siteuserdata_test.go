package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
)

// issue137StubPGState 仅用于测试 PostgreSQL 方言下的 SQL 下发文本、information_schema 探测与绑定参数适配（零外部依赖）。
type issue137StubPGState struct {
	mu            sync.Mutex
	colDataTypes  map[string]string // key: "table.column" -> PG data_type
	probeErr      error
	probeCount    int
	lastQuery     string
	lastQueryArgs []driver.NamedValue
	lastExec      string
	lastExecArgs  []driver.NamedValue
	queryHandler  func(query string, args []driver.NamedValue) (driver.Rows, error)
}

type issue137StubPGDriver struct {
	mu     sync.Mutex
	states map[string]*issue137StubPGState
}

var (
	issue137PGDriverOnce sync.Once
	issue137PGDriverInst = &issue137StubPGDriver{
		states: make(map[string]*issue137StubPGState),
	}
)

func openIssue137StubPGDB(t *testing.T, state *issue137StubPGState) *DB {
	t.Helper()
	issue137PGDriverOnce.Do(func() {
		sql.Register("issue137_stub_pg", issue137PGDriverInst)
	})
	dsn := t.Name()
	issue137PGDriverInst.mu.Lock()
	issue137PGDriverInst.states[dsn] = state
	issue137PGDriverInst.mu.Unlock()
	t.Cleanup(func() {
		issue137PGDriverInst.mu.Lock()
		delete(issue137PGDriverInst.states, dsn)
		issue137PGDriverInst.mu.Unlock()
	})
	pool, err := sql.Open("issue137_stub_pg", dsn)
	if err != nil {
		t.Fatalf("打开 stub PG 连接池失败: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return &DB{
		Dialect:   DialectPostgres,
		WritePool: pool,
		ReadPool:  pool,
	}
}

func (drv *issue137StubPGDriver) Open(name string) (driver.Conn, error) {
	drv.mu.Lock()
	st := drv.states[name]
	drv.mu.Unlock()
	if st == nil {
		return nil, errors.New("unknown stub pg state")
	}
	return &issue137StubPGConn{state: st}, nil
}

type issue137StubPGConn struct {
	state *issue137StubPGState
}

func (c *issue137StubPGConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not supported")
}
func (c *issue137StubPGConn) Close() error              { return nil }
func (c *issue137StubPGConn) Begin() (driver.Tx, error) { return nil, errors.New("not supported") }

func (c *issue137StubPGConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.state.mu.Lock()
	c.state.lastQuery = query
	c.state.lastQueryArgs = append([]driver.NamedValue(nil), args...)
	handler := c.state.queryHandler
	isInfoSchema := strings.Contains(strings.ToLower(query), "information_schema.columns")
	if isInfoSchema {
		c.state.probeCount++
		probeErr := c.state.probeErr
		var tableName, colName string
		if len(args) >= 2 {
			tableName, _ = args[0].Value.(string)
			colName, _ = args[1].Value.(string)
		}
		dt, ok := c.state.colDataTypes[tableName+"."+colName]
		c.state.mu.Unlock()
		if probeErr != nil {
			return nil, probeErr
		}
		if !ok {
			return &issue137StubRows{cols: []string{"data_type"}}, nil
		}
		return &issue137StubRows{
			cols: []string{"data_type"},
			data: [][]driver.Value{{dt}},
		}, nil
	}
	c.state.mu.Unlock()
	if handler != nil {
		return handler(query, args)
	}
	return &issue137StubRows{cols: []string{"col"}}, nil
}

func (c *issue137StubPGConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	c.state.lastExec = query
	c.state.lastExecArgs = append([]driver.NamedValue(nil), args...)
	c.state.mu.Unlock()
	return driver.RowsAffected(1), nil
}

type issue137StubRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *issue137StubRows) Columns() []string { return r.cols }
func (r *issue137StubRows) Close() error      { return nil }
func (r *issue137StubRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func TestIssue137_ListLatestSiteUserData_SQLiteVariousUserIDTypes(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer d.Close()

	// 1. 空表应返回非 nil 空切片
	empty, err := d.ListLatestSiteUserData(ctx)
	if err != nil {
		t.Fatalf("空表查询 ListLatestSiteUserData 失败: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("期望空表返回非 nil 空切片，实际=%#v", empty)
	}

	// 2. 写入整型 userid（模拟存量数值行）、空字符串 userid、NULL userid、非数字 userid 及同日失败覆盖行
	inserts := []struct {
		sql  string
		args []any
	}{
		{
			`INSERT INTO siteuserdata (domain, name, username, userid, user_level, join_at, bonus, upload, download, ratio, seeding, leeching, seeding_size, leeching_size, seeding_info, message_unread, message_unread_contents, err_msg, updated_day, updated_time)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{"site1.example.com", "TestSite1", "alice", int64(123456789012), "Power User", "2024-01-02", 88.5, 2048.0, 512.0, 4.0, 10.0, 1.0, 100000.0, 2000.0, `{"0":[3,5000]}`, 2, `[["Notice","Hello"]]`, "", "2026-12-19", "09:00:00"},
		},
		{
			`INSERT INTO siteuserdata (domain, name, username, userid, user_level, join_at, upload, download, ratio, err_msg, updated_day, updated_time)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{"site1.example.com", "TestSite1", "alice", "", "", "", 0.0, 0.0, 0.0, "timeout", "2026-12-19", "10:00:00"},
		},
		{
			`INSERT INTO siteuserdata (domain, name, username, userid, user_level, join_at, upload, download, ratio, err_msg, updated_day, updated_time)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			[]any{"site2.example.com", "TestSite2", "bob", "", "User", "", 1024.0, 256.0, 4.0, "", "2026-12-19", "08:30:00"},
		},
		{
			`INSERT INTO siteuserdata (domain, name, username, userid, user_level, join_at, upload, download, ratio, err_msg, updated_day, updated_time)
			 VALUES (?, ?, ?, NULL, ?, NULL, ?, ?, ?, NULL, ?, ?)`,
			[]any{"site3.example.com", "TestSite3", "carol", "VIP", 4096.0, 1024.0, 4.0, "2026-12-19", "08:00:00"},
		},
	}
	for i, ins := range inserts {
		if _, err := d.Exec(ctx, ins.sql, ins.args...); err != nil {
			t.Fatalf("插入第 %d 条测试数据失败: %v", i+1, err)
		}
	}

	rows, err := d.ListLatestSiteUserData(ctx)
	if err != nil {
		t.Fatalf("ListLatestSiteUserData 失败: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("期望返回 3 个站点快照，实际=%d (%+v)", len(rows), rows)
	}
	byDomain := make(map[string]SiteUserDataRow, len(rows))
	for _, r := range rows {
		byDomain[r.Domain] = r
	}
	if got := byDomain["site1.example.com"]; got.UserID != "123456789012" || got.JoinAt != "2024-01-02" || len(got.SeedingInfo) != 1 || got.UpdatedTime != "09:00:00" {
		t.Fatalf("site1.example.com 读取异常: %+v", got)
	}
	if got := byDomain["site2.example.com"]; got.UserID != "" || got.Username != "bob" {
		t.Fatalf("site2.example.com 空 userid 读取异常: %+v", got)
	}
	if got := byDomain["site3.example.com"]; got.UserID != "" || got.JoinAt != "" || got.ErrMsg != "" {
		t.Fatalf("site3.example.com NULL userid 读取异常: %+v", got)
	}

	// 3. SQLite 下不应触发 PG 列类型探测，也不污染原子缓存
	if got := d.SiteUserDataUserIDArg(ctx, ""); got != "" {
		t.Fatalf("SQLite 下空 userid 应原样返回空串，实际=%#v", got)
	}
	if got := d.SiteUserDataUserIDArg(ctx, "12345"); got != "12345" {
		t.Fatalf("SQLite 下数字 userid 应原样返回字符串，实际=%#v", got)
	}
	if d.pgSiteUserIDColKind.Load() != pgColKindUnknown {
		t.Fatalf("SQLite 下不应写入 pgSiteUserIDColKind 缓存，实际=%d", d.pgSiteUserIDColKind.Load())
	}
}

func TestIssue137_ListLatestSiteUserData_PostgresSQLCastAndScan(t *testing.T) {
	ctx := context.Background()
	st := &issue137StubPGState{
		queryHandler: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			if strings.Contains(query, "COALESCE(u.userid") {
				t.Errorf("PG 查询严禁包含裸 COALESCE(u.userid, '')，实际 SQL:\n%s", query)
			}
			for _, want := range []string{
				"COALESCE(CAST(u.userid AS TEXT),'')",
				"COALESCE(CAST(u.join_at AS TEXT),'')",
				"COALESCE(CAST(u.updated_day AS TEXT),'')",
				"COALESCE(CAST(u.updated_time AS TEXT),'')",
				"CAST(u.seeding_info AS TEXT)",
				"CAST(u.message_unread_contents AS TEXT)",
			} {
				if !strings.Contains(query, want) {
					t.Errorf("PG 查询缺少 %s，实际 SQL:\n%s", want, query)
				}
			}
			return &issue137StubRows{
				cols: []string{
					"id", "domain", "name", "username", "userid",
					"user_level", "join_at", "bonus", "upload",
					"download", "ratio", "seeding", "leeching",
					"seeding_size", "leeching_size", "seeding_info",
					"message_unread", "message_unread_contents", "err_msg",
					"updated_day", "updated_time",
				},
				data: [][]driver.Value{
					{
						int64(1), "site1.example.com", "TestSite1", "alice", "900719925474099",
						"Elite", "2023-05-01", 100.0, 5000.0,
						1000.0, 5.0, 20.0, 0.0,
						80000.0, 0.0, `{"0":[2,4096]}`,
						1, nil, "",
						"2026-12-19", "12:00:00",
					},
					{
						int64(2), "site2.example.com", "TestSite2", "bob", "",
						"User", "", 0.0, 100.0,
						50.0, 2.0, 1.0, 0.0,
						1024.0, 0.0, nil,
						0, nil, "",
						"2026-12-19", "11:00:00",
					},
				},
			}, nil
		},
	}
	pgDB := openIssue137StubPGDB(t, st)
	rows, err := pgDB.ListLatestSiteUserData(ctx)
	if err != nil {
		t.Fatalf("PG stub ListLatestSiteUserData 失败: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("期望 2 条记录，实际=%d", len(rows))
	}
	if rows[0].UserID != "900719925474099" || len(rows[0].SeedingInfo) != 1 {
		t.Fatalf("第 1 条扫描结果不符: %+v", rows[0])
	}
	if rows[1].UserID != "" || len(rows[1].SeedingInfo) != 0 {
		t.Fatalf("第 2 条扫描结果不符: %+v", rows[1])
	}
}

func TestIssue137_PGColumnProbeAndUserIDArgAdaptation(t *testing.T) {
	ctx := context.Background()

	t.Run("bigint_column_converts_numeric_and_nullifies_empty_or_invalid", func(t *testing.T) {
		st := &issue137StubPGState{
			colDataTypes: map[string]string{"siteuserdata.userid": "bigint"},
		}
		pgDB := openIssue137StubPGDB(t, st)

		if got := pgDB.SiteUserDataUserIDArg(ctx, ""); got != nil {
			t.Fatalf("bigint 列空串应转为 nil(NULL)，实际=%#v", got)
		}
		if got := pgDB.SiteUserDataUserIDArg(ctx, "   "); got != nil {
			t.Fatalf("bigint 列空白串应转为 nil(NULL)，实际=%#v", got)
		}
		if got := pgDB.SiteUserDataUserIDArg(ctx, "user-abc"); got != nil {
			t.Fatalf("bigint 列非数字应转为 nil(NULL)，实际=%#v", got)
		}
		if got := pgDB.SiteUserDataUserIDArg(ctx, " 900719925474099 "); got != int64(900719925474099) {
			t.Fatalf("bigint 列纯数字应转为 int64，实际=%#v", got)
		}
		if st.probeCount != 1 {
			t.Fatalf("探测结果应缓存，期望仅查询 information_schema 1 次，实际=%d", st.probeCount)
		}
	})

	t.Run("integer_and_smallint_overflow_guard", func(t *testing.T) {
		stInt := &issue137StubPGState{
			colDataTypes: map[string]string{"siteuserdata.userid": "integer"},
		}
		pgInt := openIssue137StubPGDB(t, stInt)
		if got := pgInt.SiteUserDataUserIDArg(ctx, "12345"); got != int64(12345) {
			t.Fatalf("integer 列合法值应转为 int64(12345)，实际=%#v", got)
		}
		if got := pgInt.SiteUserDataUserIDArg(ctx, "3000000000"); got != nil {
			t.Fatalf("integer 列超出 int32 范围应降级为 nil(NULL)，实际=%#v", got)
		}

		stSmall := &issue137StubPGState{
			colDataTypes: map[string]string{"siteuserdata.userid": "smallint"},
		}
		pgSmall := openIssue137StubPGDB(t, stSmall)
		if got := pgSmall.SiteUserDataUserIDArg(ctx, "32767"); got != int64(32767) {
			t.Fatalf("smallint 列边界值应转为 int64(32767)，实际=%#v", got)
		}
		if got := pgSmall.SiteUserDataUserIDArg(ctx, "40000"); got != nil {
			t.Fatalf("smallint 列超出 int16 范围应降级为 nil(NULL)，实际=%#v", got)
		}
	})

	t.Run("varchar_and_text_keep_raw_strings", func(t *testing.T) {
		st := &issue137StubPGState{
			colDataTypes: map[string]string{"siteuserdata.userid": "character varying"},
		}
		pgDB := openIssue137StubPGDB(t, st)
		for _, in := range []string{"", "12345", "uid-alpha"} {
			if got := pgDB.SiteUserDataUserIDArg(ctx, in); got != in {
				t.Fatalf("varchar 列应原样写入 %q，实际=%#v", in, got)
			}
		}
	})

	t.Run("transient_probe_error_does_not_poison_cache", func(t *testing.T) {
		st := &issue137StubPGState{
			colDataTypes: map[string]string{"siteuserdata.userid": "bigint"},
			probeErr:     errors.New("temporary pg disconnect"),
		}
		pgDB := openIssue137StubPGDB(t, st)
		if got := pgDB.SiteUserDataUserIDArg(ctx, "12345"); got != "12345" {
			t.Fatalf("瞬态失败时应保守回退原串，实际=%#v", got)
		}
		if pgDB.pgSiteUserIDColKind.Load() != pgColKindUnknown {
			t.Fatalf("瞬态失败不应锁死缓存，实际=%d", pgDB.pgSiteUserIDColKind.Load())
		}
		st.mu.Lock()
		st.probeErr = nil
		st.mu.Unlock()
		if got := pgDB.SiteUserDataUserIDArg(ctx, ""); got != nil {
			t.Fatalf("恢复后重新探测 bigint 应将空串转为 nil，实际=%#v", got)
		}
		if st.probeCount != 2 {
			t.Fatalf("恢复后应重新探测共 2 次，实际=%d", st.probeCount)
		}
	})
}

func TestIssue137_MessageUserIDPostgresCompatAndSQLite(t *testing.T) {
	ctx := context.Background()

	// 1. SQLite 端到端验证 message 读写与按用户过滤
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer d.Close()

	if err := d.InsertMessage(ctx, &MessageRow{Channel: "web", Title: "broadcast", Text: "all", UserID: "", Action: 1}); err != nil {
		t.Fatalf("插入广播消息失败: %v", err)
	}
	if err := d.InsertMessage(ctx, &MessageRow{Channel: "web", Title: "num-uid", Text: "u1", UserID: "10001", Action: 1}); err != nil {
		t.Fatalf("插入数字 userid 消息失败: %v", err)
	}
	if err := d.InsertMessage(ctx, &MessageRow{Channel: "web", Title: "other", Text: "u2", UserID: "bob", Action: 1}); err != nil {
		t.Fatalf("插入其他用户消息失败: %v", err)
	}

	allMsgs, err := d.ListMessages(ctx, 1, 20)
	if err != nil || len(allMsgs) != 3 {
		t.Fatalf("ListMessages 异常: len=%d err=%v", len(allMsgs), err)
	}
	userMsgs, err := d.ListMessagesForUser(ctx, "alice", "10001", 1, 20)
	if err != nil || len(userMsgs) != 2 {
		t.Fatalf("ListMessagesForUser 异常: len=%d err=%v (%+v)", len(userMsgs), err, userMsgs)
	}
	maxID, err := d.MaxMessageIDForUser(ctx, "alice", "10001")
	if err != nil || maxID <= 0 {
		t.Fatalf("MaxMessageIDForUser 异常: maxID=%d err=%v", maxID, err)
	}

	// 2. PG 方言核查 SQL 使用 CAST(userid AS TEXT) 且 bigint 列空串写入转 nil
	var capturedQueries []string
	st := &issue137StubPGState{
		colDataTypes: map[string]string{"message.userid": "bigint"},
		queryHandler: func(query string, _ []driver.NamedValue) (driver.Rows, error) {
			capturedQueries = append(capturedQueries, query)
			if strings.Contains(query, "MAX(id)") {
				return &issue137StubRows{cols: []string{"max"}, data: [][]driver.Value{{int64(7)}}}, nil
			}
			return &issue137StubRows{
				cols: []string{"id", "channel", "source", "mtype", "title", "text", "image", "link", "userid", "reg_time", "action", "note"},
			}, nil
		},
	}
	pgDB := openIssue137StubPGDB(t, st)
	if _, err := pgDB.ListMessages(ctx, 1, 10); err != nil {
		t.Fatalf("PG ListMessages 失败: %v", err)
	}
	if _, err := pgDB.ListMessagesForUser(ctx, "alice", "10001", 1, 10); err != nil {
		t.Fatalf("PG ListMessagesForUser 失败: %v", err)
	}
	if _, err := pgDB.MaxMessageIDForUser(ctx, "alice", "10001"); err != nil {
		t.Fatalf("PG MaxMessageIDForUser 失败: %v", err)
	}
	for _, q := range capturedQueries {
		if strings.Contains(q, "COALESCE(userid") {
			t.Fatalf("message 查询不应包含裸 COALESCE(userid,''):\n%s", q)
		}
		if !strings.Contains(q, "COALESCE(CAST(userid AS TEXT),'')") {
			t.Fatalf("message 查询缺少 COALESCE(CAST(userid AS TEXT),''):\n%s", q)
		}
	}
	if err := pgDB.InsertMessage(ctx, &MessageRow{Channel: "web", Title: "bc", Text: "msg", UserID: "", Action: 1}); err != nil {
		t.Fatalf("PG InsertMessage 失败: %v", err)
	}
	// userid 是第 8 个参数（下标 7）
	if len(st.lastExecArgs) != 11 || st.lastExecArgs[7].Value != nil {
		t.Fatalf("PG bigint message.userid 写入空串应绑定 nil，实际 args=%+v", st.lastExecArgs)
	}
}
