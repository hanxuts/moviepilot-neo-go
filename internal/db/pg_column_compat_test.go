package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// compatPGState 是一个仅用于验证 PG 存量整型 message.userid 适配与消息可见性的内存假实现，
// 不依赖外部 PostgreSQL 实例，同时能覆盖用户解析、写入参数与消费端 ListMessagesForUser 过滤。
type compatPGState struct {
	mu            sync.Mutex
	colDataTypes  map[string]string
	users         []compatPGUser
	messages      []compatPGMessage
	execCount     int
	queryCount    int
	lastExecArgs  []driver.NamedValue
	lastQueryArgs []driver.NamedValue
}

type compatPGUser struct {
	ID   int64
	Name string
}

type compatPGMessage struct {
	ID      int64
	Channel string
	Source  string
	MType   string
	Title   string
	Text    string
	Image   string
	Link    string
	UserID  any
	RegTime string
	Action  int64
	Note    any
}

type compatPGDriver struct {
	mu     sync.Mutex
	states map[string]*compatPGState
}

var (
	compatPGDriverOnce sync.Once
	compatPGDriverInst = &compatPGDriver{states: make(map[string]*compatPGState)}
	compatPGSeq        atomic.Uint64
)

func openCompatPGDB(t *testing.T, state *compatPGState) *DB {
	t.Helper()
	compatPGDriverOnce.Do(func() {
		sql.Register("compat_pg_stub", compatPGDriverInst)
	})
	dsn := fmt.Sprintf("%s#%d", t.Name(), compatPGSeq.Add(1))
	compatPGDriverInst.mu.Lock()
	compatPGDriverInst.states[dsn] = state
	compatPGDriverInst.mu.Unlock()
	t.Cleanup(func() {
		compatPGDriverInst.mu.Lock()
		delete(compatPGDriverInst.states, dsn)
		compatPGDriverInst.mu.Unlock()
	})
	pool, err := sql.Open("compat_pg_stub", dsn)
	if err != nil {
		t.Fatalf("打开 compat PG stub 失败: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return &DB{
		Dialect:   DialectPostgres,
		WritePool: pool,
		ReadPool:  pool,
	}
}

func (drv *compatPGDriver) Open(name string) (driver.Conn, error) {
	drv.mu.Lock()
	st := drv.states[name]
	drv.mu.Unlock()
	if st == nil {
		return nil, errors.New("unknown compat pg stub state")
	}
	return &compatPGConn{state: st}, nil
}

type compatPGConn struct {
	state *compatPGState
}

func (c *compatPGConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("not supported")
}
func (c *compatPGConn) Close() error              { return nil }
func (c *compatPGConn) Begin() (driver.Tx, error) { return nil, errors.New("not supported") }

func (c *compatPGConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	low := strings.ToLower(query)
	st := c.state
	st.mu.Lock()
	defer st.mu.Unlock()
	st.queryCount++
	st.lastQueryArgs = append([]driver.NamedValue(nil), args...)

	if strings.Contains(low, "information_schema.columns") {
		var tableName, colName string
		if len(args) >= 2 {
			tableName, _ = args[0].Value.(string)
			colName, _ = args[1].Value.(string)
		}
		dt, ok := st.colDataTypes[tableName+"."+colName]
		if !ok {
			return &compatPGRows{cols: []string{"data_type"}}, nil
		}
		return &compatPGRows{
			cols: []string{"data_type"},
			data: [][]driver.Value{{dt}},
		}, nil
	}

	if strings.Contains(low, `from "user"`) {
		cols := []string{
			"id", "name", "email", "hashed_password", "is_active", "is_superuser",
			"avatar", "is_otp", "otp_secret", "settings", "notification_identity",
		}
		users := append([]compatPGUser(nil), st.users...)
		sort.Slice(users, func(i, j int) bool { return users[i].ID < users[j].ID })
		data := make([][]driver.Value, 0, len(users))
		for _, u := range users {
			data = append(data, []driver.Value{
				u.ID, u.Name, "", "", true, false, "", false, "", "{}", "compat-ident-" + strconv.FormatInt(u.ID, 10),
			})
		}
		return &compatPGRows{cols: cols, data: data}, nil
	}

	if strings.Contains(low, "from message") {
		filtered := make([]compatPGMessage, 0, len(st.messages))
		whereUser := strings.Contains(low, "where coalesce(cast(userid")
		var username, userIDStr string
		if whereUser && len(args) >= 2 {
			username = compatPGString(args[0].Value)
			userIDStr = compatPGString(args[1].Value)
		}
		for _, m := range st.messages {
			if whereUser {
				uid := compatPGMessageUserIDText(m.UserID)
				if uid != "" && uid != username && uid != userIDStr {
					continue
				}
			}
			filtered = append(filtered, m)
		}
		sort.Slice(filtered, func(i, j int) bool {
			if filtered[i].RegTime != filtered[j].RegTime {
				return filtered[i].RegTime > filtered[j].RegTime
			}
			return filtered[i].ID > filtered[j].ID
		})

		if strings.Contains(low, "max(id)") {
			var maxID int64
			for _, m := range filtered {
				if m.ID > maxID {
					maxID = m.ID
				}
			}
			return &compatPGRows{cols: []string{"max_id"}, data: [][]driver.Value{{maxID}}}, nil
		}

		if len(args) >= 4 && strings.Contains(low, "limit") {
			limit := int(compatPGInt(args[2].Value))
			offset := int(compatPGInt(args[3].Value))
			if offset < 0 {
				offset = 0
			}
			if offset > len(filtered) {
				filtered = nil
			} else {
				filtered = filtered[offset:]
			}
			if limit >= 0 && limit < len(filtered) {
				filtered = filtered[:limit]
			}
		}

		cols := []string{
			"id", "channel", "source", "mtype", "title", "text", "image", "link",
			"userid", "reg_time", "action", "note",
		}
		data := make([][]driver.Value, 0, len(filtered))
		for _, m := range filtered {
			var note any
			if m.Note != nil {
				note = m.Note
			}
			data = append(data, []driver.Value{
				m.ID, m.Channel, m.Source, m.MType, m.Title, m.Text, m.Image, m.Link,
				compatPGMessageUserIDText(m.UserID), m.RegTime, m.Action, note,
			})
		}
		return &compatPGRows{cols: cols, data: data}, nil
	}

	return &compatPGRows{cols: []string{"col"}}, nil
}

func (c *compatPGConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	st := c.state
	st.mu.Lock()
	defer st.mu.Unlock()
	st.execCount++
	st.lastExecArgs = append([]driver.NamedValue(nil), args...)
	if strings.Contains(strings.ToLower(query), "insert into message") {
		if len(args) < 11 {
			return nil, fmt.Errorf("message INSERT 参数数量不足: %d", len(args))
		}
		var note any
		if args[10].Value != nil {
			note = compatPGString(args[10].Value)
		}
		msg := compatPGMessage{
			ID:      int64(len(st.messages) + 1),
			Channel: compatPGString(args[0].Value),
			Source:  compatPGString(args[1].Value),
			MType:   compatPGString(args[2].Value),
			Title:   compatPGString(args[3].Value),
			Text:    compatPGString(args[4].Value),
			Image:   compatPGString(args[5].Value),
			Link:    compatPGString(args[6].Value),
			UserID:  compatPGUserIDValue(args[7].Value),
			RegTime: compatPGString(args[8].Value),
			Action:  compatPGInt(args[9].Value),
			Note:    note,
		}
		st.messages = append(st.messages, msg)
	}
	return driver.RowsAffected(1), nil
}

type compatPGRows struct {
	cols []string
	data [][]driver.Value
	idx  int
}

func (r *compatPGRows) Columns() []string { return r.cols }
func (r *compatPGRows) Close() error      { return nil }
func (r *compatPGRows) Next(dest []driver.Value) error {
	if r.idx >= len(r.data) {
		return io.EOF
	}
	row := r.data[r.idx]
	r.idx++
	for i := range dest {
		if i < len(row) {
			dest[i] = row[i]
		} else {
			dest[i] = nil
		}
	}
	return nil
}

func compatPGString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	default:
		return fmt.Sprint(x)
	}
}

func compatPGInt(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case int32:
		return int64(x)
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n
	default:
		n, _ := strconv.ParseInt(compatPGString(x), 10, 64)
		return n
	}
}

func compatPGUserIDValue(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case int64:
		return x
	case string:
		return x
	case []byte:
		return string(x)
	default:
		return fmt.Sprint(x)
	}
}

func compatPGMessageUserIDText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case int64:
		return strconv.FormatInt(x, 10)
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

func compatPGMessageTitles(t *testing.T, messages []MessageRow) map[string]bool {
	t.Helper()
	out := make(map[string]bool, len(messages))
	for _, m := range messages {
		if out[m.Title] {
			t.Fatalf("ListMessagesForUser 返回重复标题 %q", m.Title)
		}
		out[m.Title] = true
	}
	return out
}

func TestPGMessageUserIDIntegerResolutionAndVisibility(t *testing.T) {
	ctx := context.Background()
	state := &compatPGState{
		colDataTypes: map[string]string{"message.userid": "bigint"},
		users: []compatPGUser{
			{ID: 101, Name: "compat_alice"},
			{ID: 202, Name: "compat_bob"},
			{ID: 303, Name: "70001"}, // 数字用户名必须解析为本地用户 ID 303，而非直接当作 userid=70001。
		},
	}
	d := openCompatPGDB(t, state)

	broadcast := &MessageRow{Channel: "web", Title: "broadcast", Text: "all", UserID: "", Action: 1}
	alicePrivate := &MessageRow{Channel: "web", Title: "private-alice", Text: "only alice", UserID: "compat_alice", Action: 1}
	bobPrivate := &MessageRow{Channel: "web", Title: "private-bob", Text: "only bob", UserID: "compat_bob", Action: 1}
	numericUsername := &MessageRow{Channel: "web", Title: "private-numeric-name", Text: "named 70001", UserID: "70001", Action: 1}
	numericID := &MessageRow{Channel: "web", Title: "private-numeric-id-bob", Text: "numeric 202", UserID: "202", Action: 1}
	for _, msg := range []*MessageRow{broadcast, alicePrivate, bobPrivate, numericUsername, numericID} {
		if err := d.InsertMessage(ctx, msg); err != nil {
			t.Fatalf("InsertMessage(%s) 失败: %v", msg.Title, err)
		}
	}

	state.mu.Lock()
	stored := append([]compatPGMessage(nil), state.messages...)
	state.mu.Unlock()
	if len(stored) != 5 {
		t.Fatalf("期望写入 5 条消息，实际=%d", len(stored))
	}
	byTitle := make(map[string]compatPGMessage, len(stored))
	for _, m := range stored {
		byTitle[m.Title] = m
	}
	if got := byTitle["broadcast"].UserID; got != nil {
		t.Fatalf("空接收者广播应写入 NULL，实际=%#v", got)
	}
	for _, title := range []string{"private-alice", "private-bob", "private-numeric-name", "private-numeric-id-bob"} {
		if got := byTitle[title].UserID; got == nil {
			t.Fatalf("非空接收者 %q 不得被写成 NULL/广播", title)
		}
	}
	if got := byTitle["private-alice"].UserID; got != int64(101) {
		t.Fatalf("用户名 compat_alice 应解析为本地 ID 101，实际=%#v", got)
	}
	if got := byTitle["private-bob"].UserID; got != int64(202) {
		t.Fatalf("用户名 compat_bob 应解析为本地 ID 202，实际=%#v", got)
	}
	if got := byTitle["private-numeric-name"].UserID; got != int64(303) {
		t.Fatalf("数字用户名 70001 应解析为本地 ID 303 而非按数字解析，实际=%#v", got)
	}
	if got := byTitle["private-numeric-id-bob"].UserID; got != int64(202) {
		t.Fatalf("数字接收者 202 应保留为数字 ID 202，实际=%#v", got)
	}

	aliceMsgs, err := d.ListMessagesForUser(ctx, "compat_alice", "101", 1, 50)
	if err != nil {
		t.Fatalf("ListMessagesForUser(alice) 失败: %v", err)
	}
	aliceTitles := compatPGMessageTitles(t, aliceMsgs)
	if !aliceTitles["broadcast"] || !aliceTitles["private-alice"] || len(aliceTitles) != 2 {
		t.Fatalf("用户 A 应且仅应看到广播与自己的私信，实际=%v", aliceTitles)
	}

	bobMsgs, err := d.ListMessagesForUser(ctx, "compat_bob", "202", 1, 50)
	if err != nil {
		t.Fatalf("ListMessagesForUser(bob) 失败: %v", err)
	}
	bobTitles := compatPGMessageTitles(t, bobMsgs)
	if !bobTitles["broadcast"] || !bobTitles["private-bob"] || !bobTitles["private-numeric-id-bob"] || len(bobTitles) != 3 {
		t.Fatalf("用户 B 应看到广播与归属 B 的私信，但不得看到 A 的私信，实际=%v", bobTitles)
	}
	if bobTitles["private-alice"] || bobTitles["private-numeric-name"] {
		t.Fatalf("用户 B 不得看到用户 A/数字用户名用户的私信，实际=%v", bobTitles)
	}

	numericNameMsgs, err := d.ListMessagesForUser(ctx, "70001", "303", 1, 50)
	if err != nil {
		t.Fatalf("ListMessagesForUser(70001) 失败: %v", err)
	}
	numericTitles := compatPGMessageTitles(t, numericNameMsgs)
	if !numericTitles["broadcast"] || !numericTitles["private-numeric-name"] || len(numericTitles) != 2 {
		t.Fatalf("数字用户名用户应看到广播与自己的私信，实际=%v", numericTitles)
	}

	maxAlice, err := d.MaxMessageIDForUser(ctx, "compat_alice", "101")
	if err != nil || maxAlice <= 0 {
		t.Fatalf("MaxMessageIDForUser(alice) 异常: max=%d err=%v", maxAlice, err)
	}
}

func TestPGMessageUserIDIntegerRejectsInvalidRecipientsWithoutBroadcast(t *testing.T) {
	ctx := context.Background()

	t.Run("unresolved_malformed_and_out_of_range_create_no_broadcast", func(t *testing.T) {
		state := &compatPGState{
			colDataTypes: map[string]string{"message.userid": "integer"},
			users: []compatPGUser{
				{ID: 11, Name: "alice"},
				{ID: 12, Name: "bob"},
			},
		}
		d := openCompatPGDB(t, state)
		if err := d.InsertMessage(ctx, &MessageRow{Title: "broadcast", Text: "all", UserID: ""}); err != nil {
			t.Fatalf("空接收者广播写入失败: %v", err)
		}

		state.mu.Lock()
		beforeMsgs := len(state.messages)
		beforeExec := state.execCount
		state.mu.Unlock()

		for _, recipient := range []string{
			"ghost_user",
			"alice-extra",
			"2147483648",
			"-2147483649",
			"   ",
		} {
			err := d.InsertMessage(ctx, &MessageRow{Title: "rejected-" + recipient, Text: "must not write", UserID: recipient})
			if err == nil {
				t.Fatalf("无效接收者 %q 在 integer 列上必须返回错误", recipient)
			}
		}

		state.mu.Lock()
		afterMsgs := len(state.messages)
		afterExec := state.execCount
		state.mu.Unlock()
		if afterMsgs != beforeMsgs || afterExec != beforeExec {
			t.Fatalf("被拒绝接收者不得执行写入，before=(msgs=%d exec=%d) after=(msgs=%d exec=%d)", beforeMsgs, beforeExec, afterMsgs, afterExec)
		}

		for _, u := range []struct{ name, id string }{{"alice", "11"}, {"bob", "12"}} {
			msgs, err := d.ListMessagesForUser(ctx, u.name, u.id, 1, 50)
			if err != nil {
				t.Fatalf("ListMessagesForUser(%s) 失败: %v", u.name, err)
			}
			titles := compatPGMessageTitles(t, msgs)
			if len(titles) != 1 || !titles["broadcast"] {
				t.Fatalf("拒绝写入后用户 %s 只应看到原有广播，实际=%v", u.name, titles)
			}
		}
	})

	t.Run("integer_column_bounds", func(t *testing.T) {
		state := &compatPGState{
			colDataTypes: map[string]string{"message.userid": "smallint"},
			users: []compatPGUser{
				{ID: 5, Name: "99999"}, // 数字用户名即使原始数值超出 smallint，也应按本地 ID=5 成功解析。
			},
		}
		d := openCompatPGDB(t, state)

		if err := d.InsertMessage(ctx, &MessageRow{Title: "numeric-name-in-smallint", UserID: "99999"}); err != nil {
			t.Fatalf("smallint 列上的数字用户名 99999 应解析为本地 ID 5 成功: %v", err)
		}
		if err := d.InsertMessage(ctx, &MessageRow{Title: "smallint-max", UserID: "32767"}); err != nil {
			t.Fatalf("smallint 上界 32767 应写入成功: %v", err)
		}
		if err := d.InsertMessage(ctx, &MessageRow{Title: "smallint-min", UserID: "-32768"}); err != nil {
			t.Fatalf("smallint 下界 -32768 应写入成功: %v", err)
		}
		for _, recipient := range []string{"32768", "-32769"} {
			if err := d.InsertMessage(ctx, &MessageRow{Title: "overflow", UserID: recipient}); err == nil {
				t.Fatalf("smallint 列超界接收者 %q 必须返回错误", recipient)
			}
		}

		state.mu.Lock()
		stored := append([]compatPGMessage(nil), state.messages...)
		state.mu.Unlock()
		if len(stored) != 3 {
			t.Fatalf("smallint 列应只写入 3 条合法消息，实际=%d (%+v)", len(stored), stored)
		}
		byTitle := make(map[string]compatPGMessage, len(stored))
		for _, m := range stored {
			byTitle[m.Title] = m
		}
		if got := byTitle["numeric-name-in-smallint"].UserID; got != int64(5) {
			t.Fatalf("数字用户名应解析为本地 ID 5，实际=%#v", got)
		}
		if got := byTitle["smallint-max"].UserID; got != int64(32767) {
			t.Fatalf("smallint 上界应保留 32767，实际=%#v", got)
		}
		if got := byTitle["smallint-min"].UserID; got != int64(-32768) {
			t.Fatalf("smallint 下界应保留 -32768，实际=%#v", got)
		}
	})

	t.Run("bigint_and_integer_overflow", func(t *testing.T) {
		for _, tc := range []struct {
			colKind string
			accept  []string
			reject  []string
		}{
			{
				colKind: "bigint",
				accept:  []string{"9223372036854775807", "-9223372036854775808"},
				reject:  []string{"9223372036854775808", "-9223372036854775809"},
			},
			{
				colKind: "integer",
				accept:  []string{"2147483647", "-2147483648"},
				reject:  []string{"2147483648", "-2147483649"},
			},
		} {
			state := &compatPGState{colDataTypes: map[string]string{"message.userid": tc.colKind}}
			d := openCompatPGDB(t, state)
			for _, recipient := range tc.accept {
				if err := d.InsertMessage(ctx, &MessageRow{Title: "ok-" + recipient, UserID: recipient}); err != nil {
					t.Fatalf("%s 列边界值 %q 应写入成功: %v", tc.colKind, recipient, err)
				}
			}
			for _, recipient := range tc.reject {
				if err := d.InsertMessage(ctx, &MessageRow{Title: "bad-" + recipient, UserID: recipient}); err == nil {
					t.Fatalf("%s 列超界值 %q 必须返回错误", tc.colKind, recipient)
				}
			}
			state.mu.Lock()
			got := len(state.messages)
			state.mu.Unlock()
			if got != len(tc.accept) {
				t.Fatalf("%s 列应仅写入 %d 条边界消息，实际=%d", tc.colKind, len(tc.accept), got)
			}
		}
	})
}

func TestPGMessageUserIDTextColumnKeepsRawSemantics(t *testing.T) {
	ctx := context.Background()
	state := &compatPGState{
		colDataTypes: map[string]string{"message.userid": "character varying"},
		users: []compatPGUser{
			{ID: 101, Name: "alice"},
			{ID: 202, Name: "bob"},
		},
	}
	d := openCompatPGDB(t, state)

	inputs := []string{"", "alice", "bob", "70001", "unknown-user", "9223372036854775808", "   "}
	for i, raw := range inputs {
		if err := d.InsertMessage(ctx, &MessageRow{Title: fmt.Sprintf("text-%d", i), Text: raw, UserID: raw}); err != nil {
			t.Fatalf("文本列应原样接受 %q: %v", raw, err)
		}
	}
	state.mu.Lock()
	stored := append([]compatPGMessage(nil), state.messages...)
	state.mu.Unlock()
	if len(stored) != len(inputs) {
		t.Fatalf("文本列应写入 %d 条消息，实际=%d", len(inputs), len(stored))
	}
	for i, raw := range inputs {
		got := stored[i].UserID
		if raw == "" {
			if got != "" {
				t.Fatalf("文本列空接收者应保持空串，实际=%#v", got)
			}
			continue
		}
		if got != raw {
			t.Fatalf("文本列接收者应原样保留 %q，实际=%#v", raw, got)
		}
	}

	aliceMsgs, err := d.ListMessagesForUser(ctx, "alice", "101", 1, 50)
	if err != nil {
		t.Fatalf("文本列 ListMessagesForUser(alice) 失败: %v", err)
	}
	aliceTitles := compatPGMessageTitles(t, aliceMsgs)
	if !aliceTitles["text-0"] || !aliceTitles["text-1"] || len(aliceTitles) != 2 {
		t.Fatalf("文本列用户 A 应看到广播与自己的私信，实际=%v", aliceTitles)
	}
	bobMsgs, err := d.ListMessagesForUser(ctx, "bob", "202", 1, 50)
	if err != nil {
		t.Fatalf("文本列 ListMessagesForUser(bob) 失败: %v", err)
	}
	bobTitles := compatPGMessageTitles(t, bobMsgs)
	if !bobTitles["text-0"] || !bobTitles["text-2"] || len(bobTitles) != 2 {
		t.Fatalf("文本列用户 B 应看到广播与自己的私信，实际=%v", bobTitles)
	}
	if bobTitles["text-1"] {
		t.Fatalf("文本列用户 B 不得看到用户 A 的私信")
	}
}

func TestSQLiteMessagePrivateVisibilityAndBroadcast(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: ":memory:"})
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer d.Close()

	for _, msg := range []*MessageRow{
		{Channel: "web", Title: "broadcast", Text: "all", UserID: "", Action: 1},
		{Channel: "web", Title: "private-alice", Text: "only alice", UserID: "alice", Action: 1},
		{Channel: "web", Title: "private-bob", Text: "only bob", UserID: "bob", Action: 1},
		{Channel: "web", Title: "private-numeric", Text: "numeric id", UserID: "101", Action: 1},
	} {
		if err := d.InsertMessage(ctx, msg); err != nil {
			t.Fatalf("SQLite InsertMessage(%s) 失败: %v", msg.Title, err)
		}
	}

	aliceMsgs, err := d.ListMessagesForUser(ctx, "alice", "101", 1, 50)
	if err != nil {
		t.Fatalf("SQLite ListMessagesForUser(alice) 失败: %v", err)
	}
	aliceTitles := compatPGMessageTitles(t, aliceMsgs)
	if !aliceTitles["broadcast"] || !aliceTitles["private-alice"] || !aliceTitles["private-numeric"] || len(aliceTitles) != 3 {
		t.Fatalf("SQLite 用户 A 应看到广播、用户名私信与数字 ID 私信，实际=%v", aliceTitles)
	}
	bobMsgs, err := d.ListMessagesForUser(ctx, "bob", "202", 1, 50)
	if err != nil {
		t.Fatalf("SQLite ListMessagesForUser(bob) 失败: %v", err)
	}
	bobTitles := compatPGMessageTitles(t, bobMsgs)
	if !bobTitles["broadcast"] || !bobTitles["private-bob"] || len(bobTitles) != 2 {
		t.Fatalf("SQLite 用户 B 应只看到广播与自己的私信，实际=%v", bobTitles)
	}
	if bobTitles["private-alice"] || bobTitles["private-numeric"] {
		t.Fatalf("SQLite 用户 B 不得看到用户 A 的私信，实际=%v", bobTitles)
	}
}
