package chain

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

type issue137ChainPGState struct {
	mu           sync.Mutex
	userIDType   string
	lastExecSQL  string
	lastExecArgs []driver.NamedValue
}

type issue137ChainPGDriver struct {
	mu     sync.Mutex
	states map[string]*issue137ChainPGState
}

var (
	issue137ChainPGOnce sync.Once
	issue137ChainPGDrv  = &issue137ChainPGDriver{states: make(map[string]*issue137ChainPGState)}
)

func openIssue137ChainStubPGDB(t *testing.T, userIDType string) (*db.DB, *issue137ChainPGState) {
	t.Helper()
	issue137ChainPGOnce.Do(func() {
		sql.Register("issue137_chain_stub_pg", issue137ChainPGDrv)
	})
	st := &issue137ChainPGState{userIDType: userIDType}
	dsn := t.Name()
	issue137ChainPGDrv.mu.Lock()
	issue137ChainPGDrv.states[dsn] = st
	issue137ChainPGDrv.mu.Unlock()
	t.Cleanup(func() {
		issue137ChainPGDrv.mu.Lock()
		delete(issue137ChainPGDrv.states, dsn)
		issue137ChainPGDrv.mu.Unlock()
	})
	pool, err := sql.Open("issue137_chain_stub_pg", dsn)
	if err != nil {
		t.Fatalf("打开 stub PG 连接池失败: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return &db.DB{
		Dialect:   db.DialectPostgres,
		WritePool: pool,
		ReadPool:  pool,
	}, st
}

func (d *issue137ChainPGDriver) Open(name string) (driver.Conn, error) {
	d.mu.Lock()
	st := d.states[name]
	d.mu.Unlock()
	if st == nil {
		return nil, errors.New("unknown stub state")
	}
	return &issue137ChainPGConn{state: st}, nil
}

type issue137ChainPGConn struct {
	state *issue137ChainPGState
}

func (c *issue137ChainPGConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unsupported")
}
func (c *issue137ChainPGConn) Close() error              { return nil }
func (c *issue137ChainPGConn) Begin() (driver.Tx, error) { return nil, errors.New("unsupported") }

func (c *issue137ChainPGConn) QueryContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(strings.ToLower(query), "information_schema.columns") {
		c.state.mu.Lock()
		dt := c.state.userIDType
		c.state.mu.Unlock()
		return &issue137ChainRows{cols: []string{"data_type"}, data: [][]driver.Value{{dt}}}, nil
	}
	return &issue137ChainRows{cols: []string{"col"}}, nil
}

func (c *issue137ChainPGConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.state.mu.Lock()
	c.state.lastExecSQL = query
	c.state.lastExecArgs = append([]driver.NamedValue(nil), args...)
	c.state.mu.Unlock()
	return driver.RowsAffected(1), nil
}

type issue137ChainRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *issue137ChainRows) Columns() []string { return r.cols }
func (r *issue137ChainRows) Close() error      { return nil }
func (r *issue137ChainRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	copy(dest, r.data[r.idx])
	r.idx++
	return nil
}

func TestIssue137_SaveSiteUserData_PostgresBigIntAndVarcharCompat(t *testing.T) {
	ctx := context.Background()
	ts := time.Date(2026, 12, 19, 12, 30, 0, 0, time.UTC)

	t.Run("pg_bigint_userid_adapts_empty_non_numeric_and_numeric", func(t *testing.T) {
		pgDB, st := openIssue137ChainStubPGDB(t, "bigint")
		repo := NewDBSiteRepository(pgDB)

		cases := []struct {
			name    string
			userID  string
			wantArg any
		}{
			{name: "empty_to_null", userID: "", wantArg: nil},
			{name: "non_numeric_to_null", userID: "alpha-user", wantArg: nil},
			{name: "numeric_to_int64", userID: "9876543210", wantArg: int64(9876543210)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				err := repo.SaveSiteUserData(ctx, &indexer.SiteUserData{
					Domain:    "site1.example.com",
					SiteName:  "TestSite1",
					Username:  "alice",
					UserID:    tc.userID,
					UpdatedAt: ts,
				})
				if err != nil {
					t.Fatalf("SaveSiteUserData 失败: %v", err)
				}
				// userid 是 INSERT 第 4 列（下标 3）
				if len(st.lastExecArgs) != 20 {
					t.Fatalf("期望 20 个绑定参数，实际=%d", len(st.lastExecArgs))
				}
				if got := st.lastExecArgs[3].Value; got != tc.wantArg {
					t.Fatalf("PG bigint userid 绑定参数不匹配: want=%#v got=%#v", tc.wantArg, got)
				}
				if !strings.Contains(st.lastExecSQL, "$4") {
					t.Fatalf("PG INSERT 应已重绑占位符 $4，实际 SQL:\n%s", st.lastExecSQL)
				}
			})
		}
	})

	t.Run("pg_varchar_userid_preserves_string", func(t *testing.T) {
		pgDB, st := openIssue137ChainStubPGDB(t, "character varying")
		repo := NewDBSiteRepository(pgDB)

		for _, raw := range []string{"", "alpha-user", "9876543210"} {
			if err := repo.SaveSiteUserData(ctx, &indexer.SiteUserData{
				Domain:    "site2.example.com",
				SiteName:  "TestSite2",
				Username:  "bob",
				UserID:    raw,
				UpdatedAt: ts,
			}); err != nil {
				t.Fatalf("SaveSiteUserData 失败: %v", err)
			}
			if got := st.lastExecArgs[3].Value; got != raw {
				t.Fatalf("PG varchar userid 应原样写入 %q，实际=%#v", raw, got)
			}
		}
	})

	t.Run("sqlite_roundtrip_save_and_list_latest", func(t *testing.T) {
		sqliteDB, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: ":memory:"})
		if err != nil {
			t.Fatalf("打开 SQLite 失败: %v", err)
		}
		defer sqliteDB.Close()

		repo := NewDBSiteRepository(sqliteDB)
		if err := repo.SaveSiteUserData(ctx, &indexer.SiteUserData{
			Domain:      "site1.example.com",
			SiteName:    "TestSite1",
			Username:    "alice",
			UserID:      "102030",
			Upload:      2048,
			SeedingInfo: [][]float64{{4, 8192}},
			UpdatedAt:   ts,
		}); err != nil {
			t.Fatalf("写入数字 userid 失败: %v", err)
		}
		if err := repo.SaveSiteUserData(ctx, &indexer.SiteUserData{
			Domain:    "site2.example.com",
			SiteName:  "TestSite2",
			Username:  "bob",
			UserID:    "",
			Upload:    512,
			UpdatedAt: ts,
		}); err != nil {
			t.Fatalf("写入空 userid 失败: %v", err)
		}

		rows, err := sqliteDB.ListLatestSiteUserData(ctx)
		if err != nil {
			t.Fatalf("ListLatestSiteUserData 失败: %v", err)
		}
		if len(rows) != 2 {
			t.Fatalf("期望 2 条快照，实际=%d", len(rows))
		}
		byDom := map[string]db.SiteUserDataRow{}
		for _, r := range rows {
			byDom[r.Domain] = r
		}
		if byDom["site1.example.com"].UserID != "102030" || len(byDom["site1.example.com"].SeedingInfo) != 1 {
			t.Fatalf("site1 回读不符: %+v", byDom["site1.example.com"])
		}
		if byDom["site2.example.com"].UserID != "" {
			t.Fatalf("site2 空 userid 回读不符: %+v", byDom["site2.example.com"])
		}
	})
}
