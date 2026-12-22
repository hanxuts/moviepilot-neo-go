// Package db 提供 MoviePilot-Neo-Go L1 数据持久层：
// - SQLite WAL 读写分离双连接池（WritePool=1 + _txlock=immediate, ReadPool=max(4,NumCPU) + query_only=1）
// - PostgreSQL pgx/v5 原生连接池（含引号安全的 ? -> $N 占位符重绑）
// - 存量 21 张表零改列接管 + 首次接管自动在线快照备份（滚动留 3 份）+ 5 张内聚扩展表增量建表
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

// Dialect 标识底层 SQL 方言。
type Dialect string

const (
	DialectSQLite   Dialect = "sqlite"
	DialectPostgres Dialect = "postgres"
)

// Config 定义数据库连接池的纯启动参数（不依赖 internal/config，严守 L1 仅导入 L0 门禁）。
type Config struct {
	Type           string // sqlite | postgresql
	SQLitePath     string // 如 /config/user.db 或 :memory:
	WALEnable      bool
	PGHost         string
	PGPort         int
	PGDatabase     string
	PGUsername     string
	PGPassword     string
	PGSSLMode      string
	PoolSize       int
	MaxOverflow    int
	PoolRecycleSec int
	AutoBackupKeep int // 存量 user.db 首次接管自动快照滚动保留份数，默认 3
}

// Queryer 统一 *sql.DB 与 *sql.Tx 的查询执行接口。
type Queryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type siteCacheSnapshot struct {
	list []SiteRow
	byID map[int64]int
}

type userCacheSnapshot struct {
	byID        map[int64]*User
	byName      map[string]*User
	byLowerName map[string]*User
	count       int64
}

type configCacheSnapshot struct {
	values map[string]any
}

// DB 封装 SQLite 读写分离双池或 PostgreSQL 连接池，并内置高频小表（site/user/systemconfig）写穿失效原子快照缓存。
type DB struct {
	Dialect        Dialect
	WritePool      *sql.DB
	ReadPool       *sql.DB
	SQLitePath     string
	LastBackupPath string

	siteCache           atomic.Pointer[siteCacheSnapshot]
	siteCacheGen        atomic.Uint64
	siteCacheMu         sync.Mutex
	userCache           atomic.Pointer[userCacheSnapshot]
	userCacheGen        atomic.Uint64
	userCacheMu         sync.Mutex
	configCache         atomic.Pointer[configCacheSnapshot]
	configCacheGen      atomic.Uint64
	configCacheMu       sync.Mutex
	schedWrites         atomic.Int64
	pgTVDBIsIntState    atomic.Int32 // 0=未探测，1=非整型(VARCHAR)，2=整型(存量 Python PG INTEGER)
	pgSiteUserIDColKind atomic.Int32 // 0=未探测，1=非整型(VARCHAR/TEXT)，2=bigint，3=integer，4=smallint
	pgMsgUserIDColKind  atomic.Int32 // 0=未探测，1=非整型(VARCHAR/TEXT)，2=bigint，3=integer，4=smallint
}

const (
	pgColKindUnknown  int32 = 0
	pgColKindText     int32 = 1
	pgColKindBigInt   int32 = 2
	pgColKindInteger  int32 = 3
	pgColKindSmallInt int32 = 4
)

// nextSQLToken 从 lowSQL[pos:] 读取下一个轻量 SQL 词元（保留引号剥离与 '.' 分隔符），用于精确识别 DML/DDL 目标表名。
func nextSQLToken(s string, pos int) (tok string, nextPos int, ok bool) {
	n := len(s)
	for pos < n {
		ch := s[pos]
		if ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' {
			pos++
			continue
		}
		if ch == '-' && pos+1 < n && s[pos+1] == '-' {
			pos += 2
			for pos < n && s[pos] != '\n' {
				pos++
			}
			continue
		}
		if ch == '/' && pos+1 < n && s[pos+1] == '*' {
			pos += 2
			for pos+1 < n && !(s[pos] == '*' && s[pos+1] == '/') {
				pos++
			}
			if pos+1 < n {
				pos += 2
			} else {
				pos = n
			}
			continue
		}
		break
	}
	if pos >= n {
		return "", pos, false
	}
	ch := s[pos]
	// 引号/方括号包裹的标识符
	if ch == '"' || ch == '`' || ch == '[' {
		closeCh := ch
		if ch == '[' {
			closeCh = ']'
		}
		start := pos + 1
		pos++
		for pos < n && s[pos] != closeCh {
			pos++
		}
		ident := s[start:pos]
		if pos < n {
			pos++
		}
		return ident, pos, true
	}
	// 单引号字符串字面量整体跳过
	if ch == '\'' {
		pos++
		for pos < n {
			if s[pos] == '\'' {
				pos++
				if pos < n && s[pos] == '\'' {
					pos++
					continue
				}
				break
			}
			pos++
		}
		return "'", pos, true
	}
	if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_' {
		start := pos
		pos++
		for pos < n {
			c := s[pos]
			if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' {
				pos++
			} else {
				break
			}
		}
		return s[start:pos], pos, true
	}
	return s[pos : pos+1], pos + 1, true
}

// touchesSQLTable 判断小写 SQL 写语句是否实际作用于指定表（词法级边界匹配：兼容换行多空格、UPDATE OR ...、ONLY、schema 前缀及引号/反引号/方括号，避免 siteuserdata 等误伤 siteCache）。
func touchesSQLTable(lowSQL, table string) bool {
	pos := 0
	for {
		tok, next, ok := nextSQLToken(lowSQL, pos)
		if !ok {
			return false
		}
		pos = next
		switch tok {
		case "into", "update", "from", "table", "truncate":
			cand, p2, ok2 := nextSQLToken(lowSQL, pos)
			if !ok2 {
				return false
			}
			if tok == "update" && cand == "or" {
				// 跳过 SQLite UPDATE OR IGNORE/REPLACE/ABORT/FAIL/ROLLBACK
				_, pSkip, okSkip := nextSQLToken(lowSQL, p2)
				if !okSkip {
					return false
				}
				cand, p2, ok2 = nextSQLToken(lowSQL, pSkip)
				if !ok2 {
					return false
				}
			}
			if cand == "only" {
				cand, p2, ok2 = nextSQLToken(lowSQL, p2)
				if !ok2 {
					return false
				}
			}
			if tok == "table" && cand == "if" {
				cand, p2, ok2 = nextSQLToken(lowSQL, p2)
				if ok2 && cand == "not" {
					cand, p2, ok2 = nextSQLToken(lowSQL, p2)
				}
				if ok2 && cand == "exists" {
					cand, p2, ok2 = nextSQLToken(lowSQL, p2)
				}
				if !ok2 {
					return false
				}
			}
			// 兼容 schema.table（如 main.site / public."user"）
			if dot, p3, ok3 := nextSQLToken(lowSQL, p2); ok3 && dot == "." {
				if sub, p4, ok4 := nextSQLToken(lowSQL, p3); ok4 {
					cand = sub
					p2 = p4
				}
			}
			if cand == table {
				return true
			}
			pos = p2
		}
	}
}

func (d *DB) invalidateSiteCache() {
	d.siteCacheMu.Lock()
	d.siteCacheGen.Add(1)
	d.siteCache.Store(nil)
	d.siteCacheMu.Unlock()
}

func (d *DB) invalidateConfigCache() {
	d.configCacheMu.Lock()
	d.configCacheGen.Add(1)
	d.configCache.Store(nil)
	d.configCacheMu.Unlock()
}

func (d *DB) invalidateUserCache() {
	d.userCacheMu.Lock()
	d.userCacheGen.Add(1)
	d.userCache.Store(nil)
	d.userCacheMu.Unlock()
}

// invalidateSmallTableCaches 根据写 SQL 涉及的目标表自动递增缓存代数并失效对应小表内存快照，
// 保证裸 SQL 与仓储接口 100% 写穿一致性，杜绝并发读把旧快照永久写回。
func (d *DB) invalidateSmallTableCaches(query string) {
	if d == nil || query == "" {
		return
	}
	low := strings.ToLower(query)
	if touchesSQLTable(low, "site") {
		d.invalidateSiteCache()
	}
	if touchesSQLTable(low, "systemconfig") {
		d.invalidateConfigCache()
	}
	if touchesSQLTable(low, "user") {
		d.invalidateUserCache()
	}
}

// Open 根据 Config 建立连接池、执行存量库首次接管自动在线备份及幂等 Schema 初始化。
func Open(ctx context.Context, cfg Config) (*DB, error) {
	dbType := strings.ToLower(strings.TrimSpace(cfg.Type))
	if dbType == "" {
		dbType = "sqlite"
	}
	if cfg.AutoBackupKeep <= 0 {
		cfg.AutoBackupKeep = 3
	}

	switch dbType {
	case "sqlite", "sqlite3":
		sqlitePath := strings.TrimSpace(cfg.SQLitePath)
		if sqlitePath == "" {
			sqlitePath = ":memory:"
		}
		existedBefore := false
		if sqlitePath != ":memory:" {
			if err := os.MkdirAll(filepath.Dir(sqlitePath), 0o755); err != nil {
				return nil, fmt.Errorf("创建 SQLite 数据目录失败: %w", err)
			}
			if st, err := os.Stat(sqlitePath); err == nil && st.Size() > 0 {
				existedBefore = true
			}
		}

		walEnable := cfg.WALEnable
		writeDSN := buildSQLiteDSN(sqlitePath, false, walEnable)
		writeDB, err := sql.Open("sqlite", writeDSN)
		if err != nil {
			return nil, fmt.Errorf("打开 SQLite 写连接池失败: %w", err)
		}
		writeDB.SetMaxOpenConns(1)
		writeDB.SetMaxIdleConns(1)
		writeDB.SetConnMaxLifetime(0)

		var readDB *sql.DB
		if sqlitePath == ":memory:" {
			readDB = writeDB
		} else {
			readDSN := buildSQLiteDSN(sqlitePath, true, walEnable)
			readDB, err = sql.Open("sqlite", readDSN)
			if err != nil {
				_ = writeDB.Close()
				return nil, fmt.Errorf("打开 SQLite 读连接池失败: %w", err)
			}
			readers := min(max(4, runtime.NumCPU()), 8)
			readDB.SetMaxOpenConns(readers)
			readDB.SetMaxIdleConns(min(readers, 2))
			readDB.SetConnMaxLifetime(10 * time.Minute)
			readDB.SetConnMaxIdleTime(2 * time.Minute)
		}

		d := &DB{
			Dialect:    DialectSQLite,
			WritePool:  writeDB,
			ReadPool:   readDB,
			SQLitePath: sqlitePath,
		}
		if err := d.Ping(ctx); err != nil {
			_ = d.Close()
			return nil, err
		}

		// 若检测到存量 user.db 尚不含 5 张新表，立即在建表前执行在线一致性快照备份并滚动保留 3 份
		if existedBefore && sqlitePath != ":memory:" {
			needBackup, err := d.needsLegacyMigrationBackup(ctx)
			if err != nil {
				_ = d.Close()
				return nil, err
			}
			if needBackup {
				bakPath, err := d.BackupSQLiteOnline(ctx, cfg.AutoBackupKeep)
				if err != nil {
					_ = d.Close()
					return nil, fmt.Errorf("首次接管存量 SQLite 自动备份失败: %w", err)
				}
				d.LastBackupPath = bakPath
			}
		}

		if err := d.Migrate(ctx); err != nil {
			_ = d.Close()
			return nil, err
		}
		return d, nil

	case "postgres", "postgresql", "pg":
		dsn := buildPostgresDSN(cfg)
		pool, err := sql.Open("pgx", dsn)
		if err != nil {
			return nil, fmt.Errorf("打开 PostgreSQL 连接池失败: %w", err)
		}
		poolSize := cfg.PoolSize
		if poolSize < 2 {
			poolSize = 10
		}
		maxOpen := poolSize + cfg.MaxOverflow
		if maxOpen < poolSize {
			maxOpen = poolSize
		}
		pool.SetMaxOpenConns(maxOpen)
		pool.SetMaxIdleConns(poolSize)
		pool.SetConnMaxIdleTime(5 * time.Minute)
		if cfg.PoolRecycleSec > 0 {
			pool.SetConnMaxLifetime(time.Duration(cfg.PoolRecycleSec) * time.Second)
		} else {
			pool.SetConnMaxLifetime(30 * time.Minute)
		}

		d := &DB{
			Dialect:   DialectPostgres,
			WritePool: pool,
			ReadPool:  pool,
		}
		if err := d.Ping(ctx); err != nil {
			_ = d.Close()
			return nil, err
		}
		if err := d.Migrate(ctx); err != nil {
			_ = d.Close()
			return nil, err
		}
		return d, nil

	default:
		return nil, fmt.Errorf("不支持的数据库类型: %s", cfg.Type)
	}
}

func buildSQLiteDSN(path string, readOnly bool, walEnable bool) string {
	if path == ":memory:" {
		return "file::memory:?cache=shared&_pragma=foreign_keys(1)&_pragma=busy_timeout(30000)&_pragma=cache_size(-16000)&_pragma=temp_store(MEMORY)"
	}
	pragmas := []string{
		"_pragma=busy_timeout(30000)",
		"_pragma=cache_size(-16000)",
		"_pragma=temp_store(MEMORY)",
	}
	if readOnly {
		pragmas = append(pragmas, "_pragma=query_only(1)")
	} else {
		pragmas = append(pragmas, "_pragma=synchronous(NORMAL)", "_pragma=foreign_keys(1)", "_txlock=immediate")
		if walEnable {
			pragmas = append([]string{"_pragma=journal_mode(WAL)"}, pragmas...)
		}
	}
	return "file:" + filepath.ToSlash(path) + "?" + strings.Join(pragmas, "&")
}

func buildPostgresDSN(cfg Config) string {
	host := strings.TrimSpace(cfg.PGHost)
	if host == "" {
		host = "localhost"
	}
	port := cfg.PGPort
	if port <= 0 {
		port = 5432
	}
	database := strings.TrimSpace(cfg.PGDatabase)
	if database == "" {
		database = "moviepilot"
	}
	user := strings.TrimSpace(cfg.PGUsername)
	if user == "" {
		user = "moviepilot"
	}
	sslMode := strings.TrimSpace(cfg.PGSSLMode)
	if sslMode == "" {
		sslMode = "disable"
	}
	u := &url.URL{
		Scheme:   "postgresql",
		User:     url.UserPassword(user, cfg.PGPassword),
		Host:     fmt.Sprintf("%s:%d", host, port),
		Path:     "/" + database,
		RawQuery: "sslmode=" + url.QueryEscape(sslMode),
	}
	return u.String()
}

// Ping 测试读写连接池可用性。
func (d *DB) Ping(ctx context.Context) error {
	if d == nil || d.WritePool == nil {
		return errors.New("数据库未初始化")
	}
	if err := d.WritePool.PingContext(ctx); err != nil {
		return fmt.Errorf("数据库写连接不可用: %w", err)
	}
	if d.ReadPool != nil && d.ReadPool != d.WritePool {
		if err := d.ReadPool.PingContext(ctx); err != nil {
			return fmt.Errorf("数据库读连接不可用: %w", err)
		}
	}
	return nil
}

// WALTruncate 执行 SQLite WAL 截断落盘（供运行期调用；停机路径请使用 TruncateAndClose 先释放只读连接池）。
func (d *DB) WALTruncate(ctx context.Context) error {
	if d == nil || d.Dialect != DialectSQLite || d.WritePool == nil {
		return nil
	}
	_, err := d.WritePool.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	return err
}

// TruncateAndClose 先关闭只读连接池释放 WAL 读快照，再执行 WAL 截断落盘，最后关闭写连接池，避免双连接池自锁超时。
func (d *DB) TruncateAndClose(ctx context.Context) error {
	if d == nil {
		return nil
	}
	var errs []error
	if d.ReadPool != nil && d.ReadPool != d.WritePool {
		if err := d.ReadPool.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if d.Dialect == DialectSQLite && d.WritePool != nil {
		if _, err := d.WritePool.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			errs = append(errs, err)
		}
	}
	if d.WritePool != nil {
		if err := d.WritePool.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Close 执行安全关闭连接池（建议停机时先调用 WALTruncate）。
func (d *DB) Close() error {
	if d == nil {
		return nil
	}
	var errs []error
	if d.ReadPool != nil && d.ReadPool != d.WritePool {
		if err := d.ReadPool.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if d.WritePool != nil {
		if err := d.WritePool.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Rebind 将 SQL 中的 ? 占位符按方言转换（PostgreSQL 转为 $1, $2...；SQLite 原样返回），
// 自动跳过单引号字符串、双引号标识符、SQL 行/块注释、PG 美元符字面量及 JSONB 操作符（?/?|/?&）。
func (d *DB) Rebind(query string) string {
	return RebindForDialect(d.Dialect, query)
}

type rebindTokenKind uint8

const (
	rebindTokOther rebindTokenKind = iota
	rebindTokOperandEnd
)

var rebindSQLKeywords = map[string]struct{}{
	"ALL": {}, "AND": {}, "ANY": {}, "AS": {}, "AT": {},
	"BETWEEN": {}, "BY": {},
	"CASE": {}, "COLLATE": {}, "CROSS": {}, "CURRENT": {},
	"DEFAULT": {}, "DELETE": {}, "DISTINCT": {}, "DO": {},
	"ELSE": {}, "ESCAPE": {}, "EXCEPT": {}, "EXISTS": {},
	"FETCH": {}, "FILTER": {}, "FIRST": {}, "FOLLOWING": {}, "FOR": {}, "FROM": {}, "FULL": {},
	"GLOB": {}, "GROUP": {}, "GROUPS": {},
	"HAVING": {},
	"ILIKE":  {}, "IN": {}, "INNER": {}, "INSERT": {}, "INTERSECT": {}, "INTERVAL": {}, "INTO": {}, "IS": {},
	"JOIN": {},
	"LEFT": {}, "LIKE": {}, "LIMIT": {},
	"MATCH":   {},
	"NATURAL": {}, "NEXT": {}, "NOT": {},
	"OF": {}, "OFFSET": {}, "ON": {}, "ONLY": {}, "OR": {}, "ORDER": {}, "OUTER": {}, "OVER": {},
	"PARTITION": {}, "PRECEDING": {},
	"RANGE": {}, "RECURSIVE": {}, "REGEXP": {}, "RETURNING": {}, "RIGHT": {}, "ROW": {}, "ROWS": {},
	"SELECT": {}, "SET": {}, "SIMILAR": {}, "SOME": {},
	"THEN": {}, "TIME": {}, "TO": {}, "TOP": {},
	"UNION": {}, "UPDATE": {}, "USING": {},
	"VALUES": {},
	"WHEN":   {}, "WHERE": {}, "WINDOW": {}, "WITH": {}, "WITHIN": {},
	"ZONE": {},
}

func isRebindIdentStart(ch byte) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || ch == '_' || ch >= 0x80
}

func isRebindIdentCont(ch byte) bool {
	return isRebindIdentStart(ch) || (ch >= '0' && ch <= '9')
}

func isRebindSpace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r' || ch == '\f' || ch == '\v'
}

// matchDollarQuoteTag 检查 query[pos:] 是否以合法 PostgreSQL 美元符定界标签（$$ 或 $tag$）开头。
func matchDollarQuoteTag(query string, pos int) (string, bool) {
	if pos >= len(query) || query[pos] != '$' {
		return "", false
	}
	if pos+1 < len(query) && query[pos+1] == '$' {
		return "$$", true
	}
	if pos+1 >= len(query) || !isRebindIdentStart(query[pos+1]) {
		return "", false
	}
	j := pos + 2
	for j < len(query) && isRebindIdentCont(query[j]) {
		j++
	}
	if j < len(query) && query[j] == '$' {
		return query[pos : j+1], true
	}
	return "", false
}

// nextNonSpaceIsOperandStart 向前跳过空白与 SQL 注释，判断下一个有意义词元是否可作为二元操作符（如 JSONB ?）的右操作数起点。
func nextNonSpaceIsOperandStart(query string, pos int) bool {
	i := pos
	for i < len(query) {
		ch := query[i]
		if isRebindSpace(ch) {
			i++
			continue
		}
		if ch == '-' && i+1 < len(query) && query[i+1] == '-' {
			i += 2
			for i < len(query) && query[i] != '\n' {
				i++
			}
			continue
		}
		if ch == '/' && i+1 < len(query) && query[i+1] == '*' {
			depth := 1
			i += 2
			for i < len(query) && depth > 0 {
				if query[i] == '/' && i+1 < len(query) && query[i+1] == '*' {
					depth++
					i += 2
				} else if query[i] == '*' && i+1 < len(query) && query[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			continue
		}
		return ch == '\'' || ch == '"' || ch == '(' || ch == '$' || ch == '?' ||
			isRebindIdentStart(ch) || (ch >= '0' && ch <= '9')
	}
	return false
}

// RebindForDialect 纯函数版方言占位符重绑（便于单测与无句柄场景调用）。
// 采用词法状态机精准跳过单引号字面量、双引号标识符、行/块注释、PG 美元符字面量与 JSONB ?/?|/?& 操作符。
func RebindForDialect(dialect Dialect, query string) string {
	if dialect != DialectPostgres {
		return query
	}
	var b strings.Builder
	b.Grow(len(query) + 16)
	argIdx := 1
	lastTok := rebindTokOther
	justSawTypeCast := false

	writeSingleQuoted := func(start int, escapeBackslash bool) int {
		b.WriteByte('\'')
		i := start + 1
		for i < len(query) {
			c := query[i]
			b.WriteByte(c)
			if escapeBackslash && c == '\\' && i+1 < len(query) {
				i++
				b.WriteByte(query[i])
				i++
				continue
			}
			if c == '\'' {
				if i+1 < len(query) && query[i+1] == '\'' {
					i++
					b.WriteByte('\'')
					i++
					continue
				}
				return i + 1
			}
			i++
		}
		return i
	}

	for i := 0; i < len(query); {
		ch := query[i]

		// 1. 空白字符不改变前驱词元状态
		if isRebindSpace(ch) {
			b.WriteByte(ch)
			i++
			continue
		}

		// 2. 单行注释 -- ... \n
		if ch == '-' && i+1 < len(query) && query[i+1] == '-' {
			start := i
			i += 2
			for i < len(query) && query[i] != '\n' {
				i++
			}
			if i < len(query) && query[i] == '\n' {
				i++
			}
			b.WriteString(query[start:i])
			continue
		}

		// 3. 块注释 /* ... */（支持 PostgreSQL 嵌套块注释）
		if ch == '/' && i+1 < len(query) && query[i+1] == '*' {
			start := i
			depth := 1
			i += 2
			for i < len(query) && depth > 0 {
				if query[i] == '/' && i+1 < len(query) && query[i+1] == '*' {
					depth++
					i += 2
				} else if query[i] == '*' && i+1 < len(query) && query[i+1] == '/' {
					depth--
					i += 2
				} else {
					i++
				}
			}
			b.WriteString(query[start:i])
			continue
		}

		// 4. 单引号字符串字面量 '...'
		if ch == '\'' {
			i = writeSingleQuoted(i, false)
			lastTok = rebindTokOperandEnd
			justSawTypeCast = false
			continue
		}

		// 5. 双引号标识符 "..."（含 "" 转义）
		if ch == '"' {
			start := i
			i++
			for i < len(query) {
				if query[i] == '"' {
					if i+1 < len(query) && query[i+1] == '"' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			b.WriteString(query[start:i])
			lastTok = rebindTokOperandEnd
			justSawTypeCast = false
			continue
		}

		// 6. PostgreSQL Dollar-quoted 字符串 $$...$$ / $tag$...$tag$
		if ch == '$' {
			if tag, ok := matchDollarQuoteTag(query, i); ok {
				b.WriteString(tag)
				i += len(tag)
				if endRel := strings.Index(query[i:], tag); endRel >= 0 {
					b.WriteString(query[i : i+endRel+len(tag)])
					i += endRel + len(tag)
				} else {
					b.WriteString(query[i:])
					i = len(query)
				}
				lastTok = rebindTokOperandEnd
				justSawTypeCast = false
				continue
			}
			// 已是 $1/$2 风格位置参数，原样保留并视为操作数结尾
			if i+1 < len(query) && query[i+1] >= '0' && query[i+1] <= '9' {
				start := i
				i++
				for i < len(query) && query[i] >= '0' && query[i] <= '9' {
					i++
				}
				b.WriteString(query[start:i])
				lastTok = rebindTokOperandEnd
				justSawTypeCast = false
				continue
			}
			b.WriteByte(ch)
			i++
			lastTok = rebindTokOther
			justSawTypeCast = false
			continue
		}

		// 7. 显式转义的 \? 字面问号操作符
		if ch == '\\' && i+1 < len(query) && query[i+1] == '?' {
			b.WriteByte('?')
			i += 2
			lastTok = rebindTokOther
			justSawTypeCast = false
			continue
		}

		// 8. 问号：区分 PG JSONB 操作符（?| / ?& / 二元 ?）与 SQL 绑定占位符
		if ch == '?' {
			if i+1 < len(query) && (query[i+1] == '|' || query[i+1] == '&') {
				b.WriteString(query[i : i+2])
				i += 2
				lastTok = rebindTokOther
				justSawTypeCast = false
				continue
			}
			if lastTok == rebindTokOperandEnd && nextNonSpaceIsOperandStart(query, i+1) {
				b.WriteByte('?')
				i++
				lastTok = rebindTokOther
				justSawTypeCast = false
				continue
			}
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(argIdx))
			argIdx++
			i++
			lastTok = rebindTokOperandEnd
			justSawTypeCast = false
			continue
		}

		// 9. PostgreSQL 类型转换操作符 ::
		if ch == ':' && i+1 < len(query) && query[i+1] == ':' {
			b.WriteString("::")
			i += 2
			lastTok = rebindTokOther
			justSawTypeCast = true
			continue
		}

		// 10. 标识符 / SQL 关键字（含 PG E'...' 逃逸字符串前缀）
		if isRebindIdentStart(ch) {
			start := i
			i++
			for i < len(query) && (isRebindIdentCont(query[i]) || query[i] == '$') {
				i++
			}
			word := query[start:i]
			if len(word) == 1 && (word[0] == 'E' || word[0] == 'e') && i < len(query) && query[i] == '\'' {
				b.WriteString(word)
				i = writeSingleQuoted(i, true)
				lastTok = rebindTokOperandEnd
				justSawTypeCast = false
				continue
			}
			b.WriteString(word)
			if justSawTypeCast {
				lastTok = rebindTokOperandEnd
			} else if _, isKW := rebindSQLKeywords[strings.ToUpper(word)]; isKW {
				lastTok = rebindTokOther
			} else {
				lastTok = rebindTokOperandEnd
			}
			justSawTypeCast = false
			continue
		}

		// 11. 数字字面量
		if ch >= '0' && ch <= '9' {
			start := i
			i++
			for i < len(query) && ((query[i] >= '0' && query[i] <= '9') || query[i] == '.') {
				i++
			}
			b.WriteString(query[start:i])
			lastTok = rebindTokOperandEnd
			justSawTypeCast = false
			continue
		}

		// 12. 其它单字符标点与操作符
		b.WriteByte(ch)
		if ch == ')' || ch == ']' {
			lastTok = rebindTokOperandEnd
		} else {
			lastTok = rebindTokOther
		}
		justSawTypeCast = false
		i++
	}
	return b.String()
}

// Exec 在写连接池上执行写语句，并自动失效受影响的高频小表内存缓存。
func (d *DB) Exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	res, err := d.WritePool.ExecContext(ctx, d.Rebind(query), args...)
	if err == nil {
		d.invalidateSmallTableCaches(query)
	}
	return res, err
}

// Query 在只读连接池上执行并发读查询。
func (d *DB) Query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return d.ReadPool.QueryContext(ctx, d.Rebind(query), args...)
}

// QueryRow 在只读连接池上执行单行查询。
func (d *DB) QueryRow(ctx context.Context, query string, args ...any) *sql.Row {
	return d.ReadPool.QueryRowContext(ctx, d.Rebind(query), args...)
}

// WriteRow 封装写连接池上带 RETURNING 的单行结果，确保在 SQL 执行与 Scan 完成后推进缓存代数并失效受影响小表缓存。
type WriteRow struct {
	row   *sql.Row
	db    *DB
	query string
}

// Scan 读取 RETURNING 单行结果并在写入提交可见后失效对应小表缓存。
func (r *WriteRow) Scan(dest ...any) error {
	err := r.row.Scan(dest...)
	if r.db != nil {
		r.db.invalidateSmallTableCaches(r.query)
	}
	return err
}

// Err 返回底层查询错误。
func (r *WriteRow) Err() error {
	return r.row.Err()
}

// QueryRowWrite 在写连接池上执行带 RETURNING 的写查询，并在执行完成与 Scan 后推进缓存代数并失效小表缓存。
func (d *DB) QueryRowWrite(ctx context.Context, query string, args ...any) *WriteRow {
	row := d.WritePool.QueryRowContext(ctx, d.Rebind(query), args...)
	// 严禁在 QueryRowContext 之前清缓存；在写语句返回后再推进代数并失效缓存，Scan 完成后还会再次失效兜底
	d.invalidateSmallTableCaches(query)
	return &WriteRow{row: row, db: d, query: query}
}

// isLikelyWriteQuery 判断 SQL 是否为可能修改数据的写语句（用于 Tx.QueryRow 带 RETURNING 场景）。
func isLikelyWriteQuery(query string) bool {
	tok, _, ok := nextSQLToken(strings.ToLower(query), 0)
	if !ok {
		return false
	}
	switch tok {
	case "insert", "update", "delete", "replace", "truncate", "create", "alter", "drop", "with":
		return true
	default:
		return false
	}
}

// Tx 封装带方言自动重绑的写事务句柄。
type Tx struct {
	dialect       Dialect
	raw           *sql.Tx
	db            *DB
	touchedTables []string
}

func (t *Tx) Exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	res, err := t.raw.ExecContext(ctx, t.db.Rebind(query), args...)
	if err == nil {
		t.touchedTables = append(t.touchedTables, query)
	}
	return res, err
}

func (t *Tx) Query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return t.raw.QueryContext(ctx, t.db.Rebind(query), args...)
}

func (t *Tx) QueryRow(ctx context.Context, query string, args ...any) *sql.Row {
	if isLikelyWriteQuery(query) {
		t.touchedTables = append(t.touchedTables, query)
	}
	return t.raw.QueryRowContext(ctx, t.db.Rebind(query), args...)
}

// WithTx 在写连接池上执行原子事务（成功 Commit，报错或 panic 自动 Rollback）。
func (d *DB) WithTx(ctx context.Context, fn func(tx *Tx) error) error {
	rawTx, err := d.WritePool.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = rawTx.Rollback()
		}
	}()
	wrapped := &Tx{dialect: d.Dialect, raw: rawTx, db: d}
	if err := fn(wrapped); err != nil {
		return err
	}
	if err := rawTx.Commit(); err != nil {
		return err
	}
	committed = true
	for _, q := range wrapped.touchedTables {
		d.invalidateSmallTableCaches(q)
	}
	return nil
}
