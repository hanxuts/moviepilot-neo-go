package db_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

// TestBatchH02_Loop2_05_RebindForDialectLexicalBoundaries 验证 LOOP2-05：
// RebindForDialect 在 PostgreSQL 方言下精准跳过单引号、PG E'...' 逃逸串、双引号标识符、
// 行/块（含嵌套）注释、PG 美元符字面量（$$ / $tag$）及 JSONB 操作符（? / ?| / ?& / \?），
// 同时保持标准 SQL 关键字/操作符后占位符 100% 兼容重绑。
func TestBatchH02_Loop2_05_RebindForDialectLexicalBoundaries(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  string
	}{
		{
			name:  "basic_placeholders_and_single_quotes",
			query: `SELECT 'a?b', 'it''s ? ok' FROM t WHERE a = ? AND b = ?`,
			want:  `SELECT 'a?b', 'it''s ? ok' FROM t WHERE a = $1 AND b = $2`,
		},
		{
			name:  "pg_escape_single_quoted_string",
			query: `SELECT E'escaped\'?quote' FROM t WHERE id = ?`,
			want:  `SELECT E'escaped\'?quote' FROM t WHERE id = $1`,
		},
		{
			name:  "double_quoted_ident_with_qmark",
			query: `SELECT "col?1", "a""?b" FROM t WHERE a = ?`,
			want:  `SELECT "col?1", "a""?b" FROM t WHERE a = $1`,
		},
		{
			name:  "line_comment_with_qmark",
			query: "SELECT * FROM t -- why?\nWHERE a = ?",
			want:  "SELECT * FROM t -- why?\nWHERE a = $1",
		},
		{
			name:  "block_comment_and_nested_block_comment",
			query: `SELECT /* what? */ /* outer /* inner ? */ still ? */ * FROM t WHERE a = ?`,
			want:  `SELECT /* what? */ /* outer /* inner ? */ still ? */ * FROM t WHERE a = $1`,
		},
		{
			name:  "dollar_quoted_pg_string_anonymous_and_tagged",
			query: `SELECT $$hello?world$$, $body$nested ? value$body$, * FROM t WHERE a = ?`,
			want:  `SELECT $$hello?world$$, $body$nested ? value$body$, * FROM t WHERE a = $1`,
		},
		{
			name:  "jsonb_exists_operator_with_typecast",
			query: `SELECT * FROM t WHERE payload::jsonb ? 'key' AND id = ?`,
			want:  `SELECT * FROM t WHERE payload::jsonb ? 'key' AND id = $1`,
		},
		{
			name:  "jsonb_exists_operator_plain_column_and_bound_rhs",
			query: `SELECT * FROM t WHERE payload ? 'key' AND meta ? ? AND id = ?`,
			want:  `SELECT * FROM t WHERE payload ? 'key' AND meta ? $1 AND id = $2`,
		},
		{
			name:  "jsonb_any_and_all_operators",
			query: `SELECT * FROM t WHERE payload ?| array['a','b'] AND payload ?& array['c'] AND id = ?`,
			want:  `SELECT * FROM t WHERE payload ?| array['a','b'] AND payload ?& array['c'] AND id = $1`,
		},
		{
			name:  "jsonb_paren_expr_and_escaped_qmark",
			query: `SELECT * FROM t WHERE (doc -> 'nested') ? 'k' AND extra \? 'x' AND id = ?`,
			want:  `SELECT * FROM t WHERE (doc -> 'nested') ? 'k' AND extra ? 'x' AND id = $1`,
		},
		{
			name:  "standard_sql_keywords_and_clauses_unregressed",
			query: `SELECT * FROM t WHERE name LIKE ? ESCAPE ? AND score BETWEEN ? AND ? AND kind IN (?, ?) AND flag = CASE WHEN ? THEN ? ELSE ? END LIMIT ? OFFSET ?`,
			want:  `SELECT * FROM t WHERE name LIKE $1 ESCAPE $2 AND score BETWEEN $3 AND $4 AND kind IN ($5, $6) AND flag = CASE WHEN $7 THEN $8 ELSE $9 END LIMIT $10 OFFSET $11`,
		},
		{
			name:  "placeholder_with_typecast_and_existing_dollar_param",
			query: `SELECT $1, ?::int FROM t WHERE id = ?`,
			want:  `SELECT $1, $1::int FROM t WHERE id = $2`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotPG := db.RebindForDialect(db.DialectPostgres, tc.query)
			if gotPG != tc.want {
				t.Fatalf("Postgres rebind 不匹配:\n got: %s\nwant: %s", gotPG, tc.want)
			}
			gotSQLite := db.RebindForDialect(db.DialectSQLite, tc.query)
			if gotSQLite != tc.query {
				t.Fatalf("SQLite 方言必须原样透传:\n got: %s\nwant: %s", gotSQLite, tc.query)
			}
		})
	}
}

// TestBatchH02_Loop2_06_GetDownloadHistoryByHashesChunked 验证 LOOP2-06：
// SQLite 下传入超过 SQLITE_MAX_VARIABLE_NUMBER (32,766) 的 hash 切片时按 500 分批查询不报错，
// 且多条同 hash 记录准确按最大 id 合并保留最新一条。
func TestBatchH02_Loop2_06_GetDownloadHistoryByHashesChunked(t *testing.T) {
	ctx := context.Background()
	d, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "batch_h02.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer d.Close()

	// 插入 3 条记录：hash-first 有旧/新两条验证最大 id 胜出，hash-tail 落在末尾分片验证全部分片合并
	oldID, err := d.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
		Path:         "/media/demo/old.mkv",
		Type:         "电影",
		Title:        "Old Title",
		DownloadHash: "hash_000000",
	})
	if err != nil {
		t.Fatalf("写入旧下载历史失败: %v", err)
	}
	newID, err := d.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
		Path:         "/media/demo/new.mkv",
		Type:         "电影",
		Title:        "Latest Title",
		DownloadHash: "hash_000000",
	})
	if err != nil {
		t.Fatalf("写入新下载历史失败: %v", err)
	}
	tailID, err := d.InsertDownloadHistory(ctx, &db.DownloadHistoryRow{
		Path:         "/media/demo/tail.mkv",
		Type:         "电视剧",
		Title:        "Tail Chunk Hit",
		DownloadHash: "hash_034999",
	})
	if err != nil {
		t.Fatalf("写入尾分片下载历史失败: %v", err)
	}
	if newID <= oldID {
		t.Fatalf("预期新记录 ID > 旧记录 ID: old=%d new=%d", oldID, newID)
	}

	const totalHashes = 35000
	hashes := make([]string, 0, totalHashes+2)
	for i := 0; i < totalHashes; i++ {
		hashes = append(hashes, fmt.Sprintf("HASH_%06d", i))
	}
	// 混入重复与大小写差异及空白，验证去重与规范化
	hashes = append(hashes, "  hash_000000  ", "")

	got, err := d.GetDownloadHistoryByHashes(ctx, hashes)
	if err != nil {
		t.Fatalf("GetDownloadHistoryByHashes(%d) 不应触发 SQLite 变量上限错误: %v", totalHashes, err)
	}
	if len(got) != 2 {
		t.Fatalf("预期命中 2 个 hash，实际=%d (%+v)", len(got), got)
	}
	if row := got["hash_000000"]; row.ID != newID || row.Title != "Latest Title" {
		t.Fatalf("hash_000000 必须保留最大 id=%d，实际=%+v", newID, row)
	}
	if row := got["hash_034999"]; row.ID != tailID || row.Title != "Tail Chunk Hit" {
		t.Fatalf("hash_034999 尾分片记录缺失或不匹配，实际=%+v", row)
	}
}
