package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// ==================== McpApiKey (个人 mpm_ 令牌持久化) ====================

var DefaultMcpScopes = []string{"read", "subscribe", "download", "admin"}

func encodeMcpScopes(scopes []string) string {
	if len(scopes) == 0 {
		b, _ := json.Marshal(DefaultMcpScopes)
		return string(b)
	}
	b, err := json.Marshal(scopes)
	if err != nil {
		b, _ = json.Marshal(DefaultMcpScopes)
	}
	return string(b)
}

func decodeMcpScopes(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return append([]string(nil), DefaultMcpScopes...)
	}
	var out []string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil || len(out) == 0 {
		return append([]string(nil), DefaultMcpScopes...)
	}
	return out
}

// CreateMcpApiKey 创建个人 MCP 令牌记录（仅保存 SHA-256 哈希与前缀，严禁存明文）。
func (d *DB) CreateMcpApiKey(ctx context.Context, k *McpApiKey) (*McpApiKey, error) {
	if k.CreatedAt.IsZero() {
		k.CreatedAt = time.Now().UTC()
	}
	scopesJSON := encodeMcpScopes(k.Scopes)
	k.Scopes = decodeMcpScopes(scopesJSON)
	if d.Dialect == DialectPostgres {
		err := d.QueryRowWrite(ctx,
			`INSERT INTO mcpapikey (user_id, owner_identity, key_id, key_hash, key_prefix, name, scopes, created_at, expires_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
			k.UserID, k.OwnerIdentity, k.KeyID, k.KeyHash, k.KeyPrefix, k.Name, scopesJSON, k.CreatedAt, k.ExpiresAt,
		).Scan(&k.ID)
		return k, err
	}
	res, err := d.Exec(ctx,
		`INSERT INTO mcpapikey (user_id, owner_identity, key_id, key_hash, key_prefix, name, scopes, created_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		k.UserID, k.OwnerIdentity, k.KeyID, k.KeyHash, k.KeyPrefix, k.Name, scopesJSON, k.CreatedAt, k.ExpiresAt,
	)
	if err != nil {
		return nil, err
	}
	k.ID, _ = res.LastInsertId()
	return k, nil
}

// ListMcpApiKeysByUser 按用户 ID（及可选 owner_identity）列出个人 MCP 令牌。
func (d *DB) ListMcpApiKeysByUser(ctx context.Context, userID int64, ownerIdentity string) ([]McpApiKey, error) {
	q := `SELECT id, user_id, owner_identity, key_id, key_hash, key_prefix, name, COALESCE(scopes,''), created_at, expires_at, last_used_at
		  FROM mcpapikey WHERE user_id = ?`
	args := []any{userID}
	if ownerIdentity != "" {
		q += ` AND owner_identity = ?`
		args = append(args, ownerIdentity)
	}
	q += ` ORDER BY created_at DESC, id DESC`
	rows, err := d.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]McpApiKey, 0)
	for rows.Next() {
		k, err := scanMcpApiKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *k)
	}
	return out, rows.Err()
}

// GetMcpApiKeyByHash 按 SHA-256 哈希查询个人 MCP 令牌记录。
func (d *DB) GetMcpApiKeyByHash(ctx context.Context, keyHash string) (*McpApiKey, error) {
	k, err := scanMcpApiKey(d.QueryRow(ctx,
		`SELECT id, user_id, owner_identity, key_id, key_hash, key_prefix, name, COALESCE(scopes,''), created_at, expires_at, last_used_at
		 FROM mcpapikey WHERE key_hash = ? LIMIT 1`, keyHash))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return k, err
}

// ListAllMcpApiKeys 供超级管理员列出全部个人 MCP 令牌元数据（严禁含明文）。
func (d *DB) ListAllMcpApiKeys(ctx context.Context) ([]McpApiKey, error) {
	rows, err := d.Query(ctx,
		`SELECT id, user_id, owner_identity, key_id, key_hash, key_prefix, name, COALESCE(scopes,''), created_at, expires_at, last_used_at
		 FROM mcpapikey ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]McpApiKey, 0)
	for rows.Next() {
		k, err := scanMcpApiKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *k)
	}
	return out, rows.Err()
}

// DeleteMcpApiKey 按用户与 key_id 删除吊销令牌。
func (d *DB) DeleteMcpApiKey(ctx context.Context, userID int64, keyID, ownerIdentity string) (bool, error) {
	q := `DELETE FROM mcpapikey WHERE user_id = ? AND key_id = ?`
	args := []any{userID, keyID}
	if ownerIdentity != "" {
		q += ` AND owner_identity = ?`
		args = append(args, ownerIdentity)
	}
	res, err := d.Exec(ctx, q, args...)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DeleteMcpApiKeyByKeyID 供超级管理员按 key_id 强制吊销任意用户的 MCP 个人令牌。
func (d *DB) DeleteMcpApiKeyByKeyID(ctx context.Context, keyID string) (bool, error) {
	res, err := d.Exec(ctx, `DELETE FROM mcpapikey WHERE key_id = ?`, keyID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// TouchMcpApiKeyLastUsed 更新个人 MCP 令牌最近使用时间。
func (d *DB) TouchMcpApiKeyLastUsed(ctx context.Context, keyID string, usedAt time.Time) error {
	_, err := d.Exec(ctx, `UPDATE mcpapikey SET last_used_at = ? WHERE key_id = ?`, usedAt.UTC(), keyID)
	return err
}

func scanMcpApiKey(row interface{ Scan(...any) error }) (*McpApiKey, error) {
	var k McpApiKey
	var rawScopes string
	var expiresAt, lastUsedAt sql.NullTime
	if err := row.Scan(
		&k.ID, &k.UserID, &k.OwnerIdentity, &k.KeyID, &k.KeyHash,
		&k.KeyPrefix, &k.Name, &rawScopes, &k.CreatedAt, &expiresAt, &lastUsedAt,
	); err != nil {
		return nil, err
	}
	k.Scopes = decodeMcpScopes(rawScopes)
	if expiresAt.Valid {
		t := expiresAt.Time
		k.ExpiresAt = &t
	}
	if lastUsedAt.Valid {
		t := lastUsedAt.Time
		k.LastUsedAt = &t
	}
	return &k, nil
}

// ==================== Site / SiteStatistic / SiteUserData ====================

// SiteRow 对应存量 site 表（安全投影：敏感 cookie/apikey/token 仅内部使用，API 层按需脱敏）。
type SiteRow struct {
	ID            int64          `json:"id"`
	Name          string         `json:"name"`
	Domain        string         `json:"domain"`
	URL           string         `json:"url"`
	Pri           int            `json:"pri"`
	RSS           string         `json:"rss,omitempty"`
	Cookie        string         `json:"cookie,omitempty"`
	UA            string         `json:"ua,omitempty"`
	APIKey        string         `json:"apikey,omitempty"`
	Token         string         `json:"token,omitempty"`
	Proxy         int            `json:"proxy"`
	Filter        string         `json:"filter,omitempty"`
	Render        int            `json:"render"`
	Public        int            `json:"public"`
	Note          map[string]any `json:"note,omitempty"`
	LimitInterval int            `json:"limit_interval"`
	LimitCount    int            `json:"limit_count"`
	LimitSeconds  int            `json:"limit_seconds"`
	Timeout       int            `json:"timeout"`
	IsActive      bool           `json:"is_active"`
	LstModDate    string         `json:"lst_mod_date,omitempty"`
	Downloader    string         `json:"downloader,omitempty"`
}

func cloneSiteRow(r SiteRow) SiteRow {
	if r.Note != nil {
		cp := make(map[string]any, len(r.Note))
		for k, v := range r.Note {
			cp[k] = cloneConfigValue(v)
		}
		r.Note = cp
	}
	return r
}

func (d *DB) loadSiteSnapshot(ctx context.Context) (*siteCacheSnapshot, error) {
	if snap := d.siteCache.Load(); snap != nil {
		return snap, nil
	}
	genBefore := d.siteCacheGen.Load()
	const q = `SELECT id, name, COALESCE(domain,''), url, COALESCE(pri,1), COALESCE(rss,''),
		COALESCE(cookie,''), COALESCE(ua,''), COALESCE(apikey,''), COALESCE(token,''),
		COALESCE(proxy,0), COALESCE(filter,''), COALESCE(render,0), COALESCE(public,0),
		note, COALESCE(limit_interval,0), COALESCE(limit_count,0), COALESCE(limit_seconds,0),
		COALESCE(timeout,15), is_active, COALESCE(lst_mod_date,''), COALESCE(downloader,'')
		FROM site ORDER BY pri ASC, id ASC`
	rows, err := d.Query(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SiteRow, 0, 32)
	byID := make(map[int64]int, 32)
	for rows.Next() {
		var r SiteRow
		var noteRaw sql.NullString
		var isActive sql.NullBool
		if err := rows.Scan(
			&r.ID, &r.Name, &r.Domain, &r.URL, &r.Pri, &r.RSS,
			&r.Cookie, &r.UA, &r.APIKey, &r.Token,
			&r.Proxy, &r.Filter, &r.Render, &r.Public,
			&noteRaw, &r.LimitInterval, &r.LimitCount, &r.LimitSeconds,
			&r.Timeout, &isActive, &r.LstModDate, &r.Downloader,
		); err != nil {
			return nil, err
		}
		r.IsActive = !isActive.Valid || isActive.Bool
		if v, ok := decodeJSONValue(noteRaw).(map[string]any); ok {
			r.Note = v
		}
		byID[r.ID] = len(out)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	snap := &siteCacheSnapshot{list: out, byID: byID}
	d.siteCacheMu.Lock()
	if d.siteCacheGen.Load() == genBefore {
		d.siteCache.Store(snap)
	}
	d.siteCacheMu.Unlock()
	return snap, nil
}

// ListSites 按优先级顺序列出全部站点（命中进程内原子快照缓存，写操作自动失效）。
func (d *DB) ListSites(ctx context.Context) ([]SiteRow, error) {
	snap, err := d.loadSiteSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]SiteRow, len(snap.list))
	for i := range snap.list {
		out[i] = cloneSiteRow(snap.list[i])
	}
	return out, nil
}

// GetSiteByID 按主键 O(1) 查询站点（命中进程内原子快照缓存，消除 170 万次全表扫描）。
func (d *DB) GetSiteByID(ctx context.Context, id int64) (*SiteRow, error) {
	snap, err := d.loadSiteSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	idx, ok := snap.byID[id]
	if !ok {
		return nil, nil
	}
	cp := cloneSiteRow(snap.list[idx])
	return &cp, nil
}

// UpsertSite 新增或更新站点记录。
func (d *DB) UpsertSite(ctx context.Context, s *SiteRow) (*SiteRow, error) {
	if s.LstModDate == "" {
		s.LstModDate = time.Now().Format("2006-01-02 15:04:05")
	}
	if s.Timeout <= 0 {
		s.Timeout = 15
	}
	noteEnc, _ := encodeJSONValue(s.Note)
	if s.ID > 0 {
		_, err := d.Exec(ctx,
			`UPDATE site SET name=?, domain=?, url=?, pri=?, rss=?, cookie=?, ua=?, apikey=?, token=?,
			 proxy=?, filter=?, render=?, public=?, note=?, limit_interval=?, limit_count=?, limit_seconds=?,
			 timeout=?, is_active=?, lst_mod_date=?, downloader=? WHERE id=?`,
			s.Name, s.Domain, s.URL, s.Pri, s.RSS, s.Cookie, s.UA, s.APIKey, s.Token,
			s.Proxy, s.Filter, s.Render, s.Public, noteEnc, s.LimitInterval, s.LimitCount, s.LimitSeconds,
			s.Timeout, s.IsActive, s.LstModDate, s.Downloader, s.ID,
		)
		return s, err
	}
	if d.Dialect == DialectPostgres {
		err := d.QueryRowWrite(ctx,
			`INSERT INTO site (name, domain, url, pri, rss, cookie, ua, apikey, token, proxy, filter, render, public, note, limit_interval, limit_count, limit_seconds, timeout, is_active, lst_mod_date, downloader)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) RETURNING id`,
			s.Name, s.Domain, s.URL, s.Pri, s.RSS, s.Cookie, s.UA, s.APIKey, s.Token,
			s.Proxy, s.Filter, s.Render, s.Public, noteEnc, s.LimitInterval, s.LimitCount, s.LimitSeconds,
			s.Timeout, s.IsActive, s.LstModDate, s.Downloader,
		).Scan(&s.ID)
		if err == nil {
			d.invalidateSiteCache()
		}
		return s, err
	}
	res, err := d.Exec(ctx,
		`INSERT INTO site (name, domain, url, pri, rss, cookie, ua, apikey, token, proxy, filter, render, public, note, limit_interval, limit_count, limit_seconds, timeout, is_active, lst_mod_date, downloader)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		s.Name, s.Domain, s.URL, s.Pri, s.RSS, s.Cookie, s.UA, s.APIKey, s.Token,
		s.Proxy, s.Filter, s.Render, s.Public, noteEnc, s.LimitInterval, s.LimitCount, s.LimitSeconds,
		s.Timeout, s.IsActive, s.LstModDate, s.Downloader,
	)
	if err != nil {
		return nil, err
	}
	s.ID, _ = res.LastInsertId()
	return s, nil
}

// DeleteSiteByID 删除站点，并同步从全局站点列表配置（RssSites / IndexerSites）剔除已删除站点 ID。
func (d *DB) DeleteSiteByID(ctx context.Context, id int64) error {
	if _, err := d.Exec(ctx, `DELETE FROM site WHERE id = ?`, id); err != nil {
		return err
	}
	return d.pruneSiteIDFromConfigLists(ctx, id, "RssSites", "IndexerSites")
}

func parseConfigSiteID(raw any) (int64, bool) {
	switch v := raw.(type) {
	case int64:
		return v, v > 0
	case int:
		return int64(v), v > 0
	case int32:
		return int64(v), v > 0
	case uint64:
		if v > 0 && v <= math.MaxInt64 {
			return int64(v), true
		}
	case float64:
		if v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v && v <= float64(math.MaxInt64) {
			return int64(v), true
		}
	case json.Number:
		s := strings.TrimSpace(v.String())
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
			return n, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 && !math.IsNaN(f) && !math.IsInf(f, 0) && math.Trunc(f) == f {
			return int64(f), true
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && n > 0 {
			return n, true
		}
	}
	return 0, false
}

func extractConfigSiteIDList(raw any) ([]int64, bool) {
	switch arr := raw.(type) {
	case []any:
		out := make([]int64, 0, len(arr))
		for _, item := range arr {
			if id, ok := parseConfigSiteID(item); ok {
				out = append(out, id)
			}
		}
		return out, true
	case []int64:
		out := make([]int64, 0, len(arr))
		for _, id := range arr {
			if id > 0 {
				out = append(out, id)
			}
		}
		return out, true
	case []int:
		out := make([]int64, 0, len(arr))
		for _, id := range arr {
			if id > 0 {
				out = append(out, int64(id))
			}
		}
		return out, true
	case []string:
		out := make([]int64, 0, len(arr))
		for _, s := range arr {
			if id, ok := parseConfigSiteID(s); ok {
				out = append(out, id)
			}
		}
		return out, true
	default:
		return nil, false
	}
}

func (d *DB) pruneSiteIDFromConfigLists(ctx context.Context, deletedID int64, keys ...string) error {
	if d == nil || deletedID <= 0 {
		return nil
	}
	for _, key := range keys {
		raw, ok, err := d.GetConfig(ctx, key)
		if err != nil {
			return err
		}
		// 未配置态直接跳过，绝不凭空写入 [] 破坏「未配置=全站」默认语义
		if !ok || raw == nil {
			continue
		}
		ids, isList := extractConfigSiteIDList(raw)
		if !isList || len(ids) == 0 {
			continue
		}
		filtered := make([]int64, 0, len(ids))
		seen := make(map[int64]struct{}, len(ids))
		removed := false
		for _, sid := range ids {
			if sid == deletedID {
				removed = true
				continue
			}
			if _, dup := seen[sid]; dup {
				continue
			}
			seen[sid] = struct{}{}
			filtered = append(filtered, sid)
		}
		if !removed {
			continue
		}
		if err := d.SetConfig(ctx, key, filtered); err != nil {
			return err
		}
	}
	return nil
}

// SiteStatisticRow 对应 sitestatistic 表。
type SiteStatisticRow struct {
	ID         int64  `json:"id"`
	Domain     string `json:"domain"`
	Success    int    `json:"success"`
	Fail       int    `json:"fail"`
	Seconds    int    `json:"seconds"`
	LstState   int    `json:"lst_state"`
	LstModDate string `json:"lst_mod_date,omitempty"`
	Note       any    `json:"note,omitempty"`
}

// ListSiteStatistics 查询全部站点统计记录。
func (d *DB) ListSiteStatistics(ctx context.Context) ([]SiteStatisticRow, error) {
	rows, err := d.Query(ctx, `SELECT id, COALESCE(domain,''), COALESCE(success,0), COALESCE(fail,0), COALESCE(seconds,0), COALESCE(lst_state,0), COALESCE(lst_mod_date,''), note FROM sitestatistic ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]SiteStatisticRow, 0)
	for rows.Next() {
		var r SiteStatisticRow
		var noteRaw sql.NullString
		if err := rows.Scan(&r.ID, &r.Domain, &r.Success, &r.Fail, &r.Seconds, &r.LstState, &r.LstModDate, &noteRaw); err != nil {
			return nil, err
		}
		r.Note = decodeJSONValue(noteRaw)
		out = append(out, r)
	}
	return out, rows.Err()
}

const upsertSiteStatisticSQL = `
INSERT INTO sitestatistic (domain, success, fail, seconds, lst_state, lst_mod_date, note)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (domain) DO UPDATE SET
	success = COALESCE(sitestatistic.success, 0) + excluded.success,
	fail = COALESCE(sitestatistic.fail, 0) + excluded.fail,
	seconds = CASE WHEN excluded.seconds > 0 THEN excluded.seconds ELSE COALESCE(sitestatistic.seconds, 0) END,
	lst_state = excluded.lst_state,
	lst_mod_date = excluded.lst_mod_date,
	note = excluded.note
`

// RecordSiteStatistic 记录一次站点访问/测活结果并持久化到 sitestatistic 表，
// 采用原子 ON CONFLICT (domain) DO UPDATE 累加成功/失败计数并更新最近延迟与状态，兼容 SQLite 3.24+ 与 PostgreSQL 17。
func (d *DB) RecordSiteStatistic(ctx context.Context, domainRaw string, ok bool, elapsedSec int, errNote string) error {
	if d == nil {
		return nil
	}
	dom := strings.ToLower(strings.TrimSpace(domainRaw))
	if dom == "" {
		return nil
	}
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	succ, fail, lstState := 1, 0, 0
	var noteVal sql.NullString
	if !ok {
		succ, fail, lstState = 0, 1, 1
		if trimmed := strings.TrimSpace(errNote); trimmed != "" {
			if encoded, err := encodeJSONValue(map[string]any{"last_error": trimmed}); err == nil {
				noteVal = encoded
			}
		}
	}
	sec := elapsedSec
	if sec < 0 {
		sec = 0
	}
	_, err := d.Exec(ctx, upsertSiteStatisticSQL, dom, succ, fail, sec, lstState, nowStr, noteVal)
	return err
}

// SiteStatisticDelta 表示内存聚合后的单站点统计增量，供批量单事务落盘。
type SiteStatisticDelta struct {
	Domain       string
	SuccessDelta int
	FailDelta    int
	LastOK       bool
	LastErr      string
	ElapsedSec   int
}

// BatchRecordSiteStatistics 在单事务内批量合并写入多个站点的成功/失败统计增量，
// 避免并发搜索或批量补搜对 SQLite 单写连接制造数百次同步写锁争用，并按域名升序加锁防止 PG 死锁。
func (d *DB) BatchRecordSiteStatistics(ctx context.Context, deltas []SiteStatisticDelta) error {
	if d == nil || len(deltas) == 0 {
		return nil
	}
	merged := make(map[string]*SiteStatisticDelta, len(deltas))
	for _, raw := range deltas {
		dom := strings.ToLower(strings.TrimSpace(raw.Domain))
		if dom == "" {
			continue
		}
		succ := raw.SuccessDelta
		if succ < 0 {
			succ = 0
		}
		fail := raw.FailDelta
		if fail < 0 {
			fail = 0
		}
		if succ == 0 && fail == 0 {
			continue
		}
		sec := raw.ElapsedSec
		if sec < 0 {
			sec = 0
		}
		ent := merged[dom]
		if ent == nil {
			ent = &SiteStatisticDelta{Domain: dom}
			merged[dom] = ent
		}
		ent.SuccessDelta += succ
		ent.FailDelta += fail
		if sec > 0 {
			ent.ElapsedSec = sec
		}
		ent.LastOK = raw.LastOK
		if raw.LastOK {
			ent.LastErr = ""
		} else if trimmed := strings.TrimSpace(raw.LastErr); trimmed != "" {
			ent.LastErr = trimmed
		}
	}
	if len(merged) == 0 {
		return nil
	}
	domains := make([]string, 0, len(merged))
	for dom := range merged {
		domains = append(domains, dom)
	}
	sort.Strings(domains)

	nowStr := time.Now().Format("2006-01-02 15:04:05")
	return d.WithTx(ctx, func(tx *Tx) error {
		for _, dom := range domains {
			item := merged[dom]
			lstState := 0
			if !item.LastOK {
				lstState = 1
			}
			var noteVal sql.NullString
			if !item.LastOK && strings.TrimSpace(item.LastErr) != "" {
				if encoded, err := encodeJSONValue(map[string]any{"last_error": strings.TrimSpace(item.LastErr)}); err == nil {
					noteVal = encoded
				}
			}
			if _, err := tx.Exec(ctx, upsertSiteStatisticSQL,
				dom, item.SuccessDelta, item.FailDelta, item.ElapsedSec, lstState, nowStr, noteVal,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

// ResetSiteStatisticState 将指定站点（或全部站点）的 sitestatistic 异常状态归零，供手动解除熔断后即时恢复正常视图。
func (d *DB) ResetSiteStatisticState(ctx context.Context, domainRaw string) error {
	if d == nil {
		return nil
	}
	nowStr := time.Now().Format("2006-01-02 15:04:05")
	dom := strings.ToLower(strings.TrimSpace(domainRaw))
	if dom != "" {
		_, err := d.Exec(ctx,
			`UPDATE sitestatistic SET lst_state = 0, fail = CASE WHEN COALESCE(success,0) = 0 THEN 0 ELSE COALESCE(fail,0) END, lst_mod_date = ?, note = NULL WHERE LOWER(domain) = ?`,
			nowStr, dom,
		)
		return err
	}
	_, err := d.Exec(ctx,
		`UPDATE sitestatistic SET lst_state = 0, fail = CASE WHEN COALESCE(success,0) = 0 THEN 0 ELSE COALESCE(fail,0) END, lst_mod_date = ?, note = NULL WHERE lst_state != 0 OR (COALESCE(success,0) = 0 AND COALESCE(fail,0) > 0)`,
		nowStr,
	)
	return err
}

// SiteUserDataRow 对应 siteuserdata 表（API 层自动将 seeding_info 投影为二维数组 [[seeders, size], ...]）。
type SiteUserDataRow struct {
	ID                    int64   `json:"id"`
	Domain                string  `json:"domain"`
	Name                  string  `json:"name"`
	Username              string  `json:"username"`
	UserID                string  `json:"userid"`
	UserLevel             string  `json:"user_level"`
	JoinAt                string  `json:"join_at"`
	Bonus                 float64 `json:"bonus"`
	Upload                float64 `json:"upload"`
	Download              float64 `json:"download"`
	Ratio                 float64 `json:"ratio"`
	Seeding               float64 `json:"seeding"`
	Leeching              float64 `json:"leeching"`
	SeedingSize           float64 `json:"seeding_size"`
	LeechingSize          float64 `json:"leeching_size"`
	SeedingInfo           [][]any `json:"seeding_info"`
	MessageUnread         int     `json:"message_unread"`
	MessageUnreadContents any     `json:"message_unread_contents,omitempty"`
	ErrMsg                string  `json:"err_msg,omitempty"`
	UpdatedDay            string  `json:"updated_day"`
	UpdatedTime           string  `json:"updated_time"`
}

// classifyPGIntColumnType 将 PostgreSQL information_schema.columns.data_type / format_type 归一化为整型宽窄或文本类型。
func classifyPGIntColumnType(dataType string) int32 {
	switch strings.ToLower(strings.TrimSpace(dataType)) {
	case "bigint", "int8":
		return pgColKindBigInt
	case "integer", "int", "int4":
		return pgColKindInteger
	case "smallint", "int2":
		return pgColKindSmallInt
	default:
		return pgColKindText
	}
}

// adaptPGIntOrTextArg 按已探测的 PG 列类型将字符串写入参数适配为安全 SQL 参数：
// - 目标列为 bigint/integer/smallint 时，空串/非数字/超界值转为 nil(SQL NULL)，合法数字转为 int64；
// - 目标列为文本或非 PG 方言时原样返回字符串。
// 仅用于 siteuserdata 等允许 NULL 语义的列；message.userid 的非空接收者必须走 messageUserIDArg 严格解析。
func adaptPGIntOrTextArg(colKind int32, raw string) any {
	switch colKind {
	case pgColKindBigInt, pgColKindInteger, pgColKindSmallInt:
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			return nil
		}
		n, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil {
			return nil
		}
		if colKind == pgColKindSmallInt && (n < math.MinInt16 || n > math.MaxInt16) {
			return nil
		}
		if colKind == pgColKindInteger && (n < math.MinInt32 || n > math.MaxInt32) {
			return nil
		}
		return n
	default:
		return raw
	}
}

// probePGColumnIntKind 探测 PostgreSQL 下指定表列是否为存量/迁移遗留的整型列。
// 仅在查询成功后写入无锁原子缓存，避免瞬态失败锁死错误结果；SQLite 下直接返回文本类型且不查库、不写缓存。
func (d *DB) probePGColumnIntKind(ctx context.Context, tableName, columnName string, state *atomic.Int32) int32 {
	if d == nil || d.Dialect != DialectPostgres {
		return pgColKindText
	}
	if cached := state.Load(); cached != pgColKindUnknown {
		return cached
	}
	if d.ReadPool == nil {
		return pgColKindUnknown
	}
	var dataType string
	err := d.QueryRow(
		ctx,
		`SELECT COALESCE(data_type, '')
		 FROM information_schema.columns
		 WHERE table_schema = ANY(current_schemas(false))
		   AND table_name = ?
		   AND column_name = ?
		 ORDER BY array_position(current_schemas(false), table_schema) ASC
		 LIMIT 1`,
		tableName, columnName,
	).Scan(&dataType)
	if err != nil {
		return pgColKindUnknown
	}
	kind := classifyPGIntColumnType(dataType)
	state.Store(kind)
	return kind
}

// SiteUserDataUserIDArg 将待写入 siteuserdata.userid 的字符串适配为兼容 PG 存量整型列（bigint/integer/smallint）
// 与标准 VARCHAR/TEXT 列的 SQL 绑定参数，避免空字符串或非数字触发 PostgreSQL SQLSTATE 22P02。
func (d *DB) SiteUserDataUserIDArg(ctx context.Context, raw string) any {
	if d == nil || d.Dialect != DialectPostgres {
		return raw
	}
	return adaptPGIntOrTextArg(d.probePGColumnIntKind(ctx, "siteuserdata", "userid", &d.pgSiteUserIDColKind), raw)
}

func validatePGIntColumnRange(colKind int32, n int64) error {
	switch colKind {
	case pgColKindSmallInt:
		if n < math.MinInt16 || n > math.MaxInt16 {
			return fmt.Errorf("超出 smallint 范围 [%d, %d]", math.MinInt16, math.MaxInt16)
		}
	case pgColKindInteger:
		if n < math.MinInt32 || n > math.MaxInt32 {
			return fmt.Errorf("超出 integer 范围 [%d, %d]", math.MinInt32, math.MaxInt32)
		}
	case pgColKindBigInt, pgColKindText, pgColKindUnknown:
	default:
		return fmt.Errorf("未知整数列类型 %d", colKind)
	}
	return nil
}

// messageUserIDArg 将待写入 message.userid 的字符串适配为兼容 PG 存量整型列与标准 VARCHAR/TEXT 列的 SQL 绑定参数。
// 文本列保持原样；整型列仅将空串保留为广播(NULL)，非空接收者必须先解析为本地用户 ID 或已支持的数字 ID，
// 无法解析或超出列范围时返回错误，绝不将非空接收者静默降级为 NULL 广播。
func (d *DB) messageUserIDArg(ctx context.Context, raw string) (any, error) {
	if d == nil || d.Dialect != DialectPostgres {
		return raw, nil
	}
	colKind := d.probePGColumnIntKind(ctx, "message", "userid", &d.pgMsgUserIDColKind)
	if colKind == pgColKindText || colKind == pgColKindUnknown {
		return raw, nil
	}
	if raw == "" {
		return nil, nil
	}
	recipient := strings.TrimSpace(raw)
	if recipient == "" {
		return nil, fmt.Errorf("消息接收用户 %q 无效: 接收者不能为空白", raw)
	}
	user, err := d.GetUserByName(ctx, recipient)
	if err != nil {
		return nil, fmt.Errorf("解析消息接收用户 %q 失败: %w", raw, err)
	}
	if user != nil {
		if err := validatePGIntColumnRange(colKind, user.ID); err != nil {
			return nil, fmt.Errorf("消息接收用户 %q 的本地用户 ID %d 无效: %w", raw, user.ID, err)
		}
		return user.ID, nil
	}
	n, err := strconv.ParseInt(recipient, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("消息接收用户 %q 无法解析为本地用户或数字 userid: %w", raw, err)
	}
	if err := validatePGIntColumnRange(colKind, n); err != nil {
		return nil, fmt.Errorf("消息接收用户 %q 的数字 userid 无效: %w", raw, err)
	}
	return n, nil
}

const listLatestSiteUserDataSQL = `
		SELECT u.id, COALESCE(u.domain,''), COALESCE(u.name,''), COALESCE(u.username,''), COALESCE(CAST(u.userid AS TEXT),''),
		       COALESCE(u.user_level,''), COALESCE(CAST(u.join_at AS TEXT),''), COALESCE(u.bonus,0), COALESCE(u.upload,0),
		       COALESCE(u.download,0), COALESCE(u.ratio,0), COALESCE(u.seeding,0), COALESCE(u.leeching,0),
		       COALESCE(u.seeding_size,0), COALESCE(u.leeching_size,0), CAST(u.seeding_info AS TEXT),
		       COALESCE(u.message_unread,0), CAST(u.message_unread_contents AS TEXT), COALESCE(u.err_msg,''),
		       COALESCE(CAST(u.updated_day AS TEXT),''), COALESCE(CAST(u.updated_time AS TEXT),'')
		FROM siteuserdata u
		INNER JOIN (
			SELECT domain, MAX(updated_day) AS latest_day
			FROM siteuserdata
			WHERE err_msg IS NULL OR err_msg = ''
			GROUP BY domain
		) sub ON u.domain = sub.domain AND u.updated_day = sub.latest_day
		WHERE u.err_msg IS NULL OR u.err_msg = ''
		ORDER BY u.updated_time DESC, u.id DESC
	`

// ListLatestSiteUserData 获取各站点最新一天的用户数据快照，并将 seeding_info 投影为二维数组契约。
func (d *DB) ListLatestSiteUserData(ctx context.Context) ([]SiteUserDataRow, error) {
	rows, err := d.Query(ctx, listLatestSiteUserDataSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := make(map[string]bool)
	out := make([]SiteUserDataRow, 0)
	for rows.Next() {
		var r SiteUserDataRow
		var seedInfoRaw, msgRaw sql.NullString
		if err := rows.Scan(
			&r.ID, &r.Domain, &r.Name, &r.Username, &r.UserID,
			&r.UserLevel, &r.JoinAt, &r.Bonus, &r.Upload,
			&r.Download, &r.Ratio, &r.Seeding, &r.Leeching,
			&r.SeedingSize, &r.LeechingSize, &seedInfoRaw,
			&r.MessageUnread, &msgRaw, &r.ErrMsg,
			&r.UpdatedDay, &r.UpdatedTime,
		); err != nil {
			return nil, err
		}
		if seen[r.Domain] {
			continue
		}
		seen[r.Domain] = true
		r.SeedingInfo = projectSeedingInfoMatrix(decodeJSONValue(seedInfoRaw))
		r.MessageUnreadContents = decodeJSONValue(msgRaw)
		out = append(out, r)
	}
	return out, rows.Err()
}

// projectSeedingInfoMatrix 按契约将数据库中的 seeding_info ({} / list) 统一投影为二维数组 [[seeders, size], ...]。
func projectSeedingInfoMatrix(v any) [][]any {
	out := make([][]any, 0)
	switch x := v.(type) {
	case []any:
		for _, item := range x {
			if pair, ok := item.([]any); ok {
				out = append(out, pair)
			}
		}
	case map[string]any:
		for _, item := range x {
			if pair, ok := item.([]any); ok {
				out = append(out, pair)
			}
		}
	}
	return out
}

// ==================== TransferHistory ====================

// TransferHistoryView 对应 /api/v1/history/transfer API 投影视图。
type TransferHistoryView struct {
	ID           int64  `json:"id"`
	Src          string `json:"src"`
	SrcStorage   string `json:"src_storage"`
	SrcFileItem  any    `json:"src_fileitem,omitempty"`
	Dest         string `json:"dest"`
	DestStorage  string `json:"dest_storage"`
	DestFileItem any    `json:"dest_fileitem,omitempty"`
	Size         int64  `json:"size,omitempty"`
	Mode         string `json:"mode"`
	Type         string `json:"type"`
	Category     string `json:"category,omitempty"`
	Title        string `json:"title"`
	Year         string `json:"year,omitempty"`
	TMDBID       int    `json:"tmdbid,omitempty"`
	IMDBID       string `json:"imdbid,omitempty"`
	Seasons      string `json:"seasons,omitempty"`
	Episodes     string `json:"episodes,omitempty"`
	Image        string `json:"image,omitempty"`
	Downloader   string `json:"downloader,omitempty"`
	DownloadHash string `json:"download_hash,omitempty"`
	Status       bool   `json:"status"`
	ErrMsg       string `json:"errmsg,omitempty"`
	Date         string `json:"date"`
	Files        any    `json:"files,omitempty"`
	EpisodeGroup string `json:"episode_group,omitempty"`
}

// buildWildcardLikePattern 将用户输入的搜索词转换为 SQL LIKE 模式（支持 * 与 ? 通配符，反斜杠转义）。
func buildWildcardLikePattern(raw string) string {
	var b strings.Builder
	hasWildcard := strings.ContainsAny(raw, "*?")
	if !hasWildcard {
		b.WriteByte('%')
	}
	for _, ch := range raw {
		switch ch {
		case '\\', '%', '_':
			b.WriteByte('\\')
			b.WriteRune(ch)
		case '*':
			b.WriteByte('%')
		case '?':
			b.WriteByte('_')
		default:
			b.WriteRune(ch)
		}
	}
	if !hasWildcard {
		b.WriteByte('%')
	}
	return b.String()
}

// extractSizeFromFileItem 从 transferhistory.src_fileitem / dest_fileitem JSON 中提取字节数。
func extractSizeFromFileItem(v any) int64 {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return 0
	}
	switch n := m["size"].(type) {
	case float64:
		if n > 0 {
			return int64(n)
		}
	case int64:
		if n > 0 {
			return n
		}
	case int:
		if n > 0 {
			return int64(n)
		}
	case json.Number:
		if iv, err := n.Int64(); err == nil && iv > 0 {
			return iv
		}
	}
	return 0
}

// isZeroEpisodePlaceholder 判断是否为早期电影记录误写入的占位集号（E00 / E0）。
func isZeroEpisodePlaceholder(ep string) bool {
	trimmed := strings.ToUpper(strings.TrimSpace(ep))
	return trimmed == "E00" || trimmed == "E0" || trimmed == "0"
}

// safePageOffset 安全计算分页 SQL OFFSET，检测 (page-1)*count 乘法溢出或超过合理上限。
// 当 page/count 溢出或超过上限时返回 (0, false)，调用方直接返回空结果集，绝不将负数/溢出偏移传入 SQL。
func safePageOffset(page, count int) (int, bool) {
	if page <= 1 {
		return 0, true
	}
	if count <= 0 {
		return 0, false
	}
	const maxPaginationOffset = 100_000_000
	if page-1 > math.MaxInt/count {
		return 0, false
	}
	offset := (page - 1) * count
	if offset < 0 || offset > maxPaginationOffset {
		return 0, false
	}
	return offset, true
}

// ListTransferHistory 分页查询整理历史。
func (d *DB) ListTransferHistory(ctx context.Context, title string, statusFilter *bool, page, count int) ([]TransferHistoryView, int, error) {
	if page < 1 {
		page = 1
	}
	if count <= 0 {
		count = 30
	}
	if count > 1000 {
		count = 1000
	}
	offset, offsetOK := safePageOffset(page, count)
	where := []string{"1=1"}
	args := []any{}
	trimmedTitle := strings.TrimSpace(title)
	if trimmedTitle != "" {
		switch trimmedTitle {
		case "成功":
			if statusFilter == nil {
				where = append(where, "t.status = ?")
				args = append(args, true)
			}
		case "失败":
			if statusFilter == nil {
				where = append(where, "t.status = ?")
				args = append(args, false)
			}
		default:
			like := buildWildcardLikePattern(trimmedTitle)
			op := d.caseInsensitiveLikeOp()
			where = append(where, fmt.Sprintf(`(t.title %s ? ESCAPE '\' OR t.src %s ? ESCAPE '\' OR t.dest %s ? ESCAPE '\' OR t.category %s ? ESCAPE '\')`, op, op, op, op))
			args = append(args, like, like, like, like)
		}
	}
	if statusFilter != nil {
		where = append(where, "t.status = ?")
		args = append(args, *statusFilter)
	}
	whereSQL := strings.Join(where, " AND ")

	var total int
	_ = d.QueryRow(ctx, `SELECT COUNT(*) FROM transferhistory t WHERE `+whereSQL, args...).Scan(&total)
	if !offsetOK {
		return make([]TransferHistoryView, 0), total, nil
	}

	q := `SELECT t.id, COALESCE(t.src,''), COALESCE(t.src_storage,''), t.src_fileitem,
		COALESCE(t.dest,''), COALESCE(t.dest_storage,''), t.dest_fileitem,
		COALESCE(t.mode,''), COALESCE(t.type,''), COALESCE(t.category,''), COALESCE(t.title,''), COALESCE(t.year,''),
		COALESCE(t.tmdbid,0), COALESCE(t.imdbid,''), COALESCE(t.seasons,''), COALESCE(t.episodes,''), COALESCE(t.image,''),
		COALESCE(t.downloader,''), COALESCE(t.download_hash,''), t.status, COALESCE(t.errmsg,''), COALESCE(t.date,''),
		t.files, COALESCE(t.episode_group,'')
		FROM transferhistory t
		WHERE ` + whereSQL + `
		ORDER BY t.date DESC, t.id DESC LIMIT ? OFFSET ?`
	queryArgs := append(append([]any{}, args...), count, offset)
	rows, err := d.Query(ctx, q, queryArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	out := make([]TransferHistoryView, 0)
	for rows.Next() {
		var r TransferHistoryView
		var statusBool sql.NullBool
		var srcItemRaw, destItemRaw, filesRaw sql.NullString
		if err := rows.Scan(
			&r.ID, &r.Src, &r.SrcStorage, &srcItemRaw,
			&r.Dest, &r.DestStorage, &destItemRaw,
			&r.Mode, &r.Type, &r.Category, &r.Title, &r.Year,
			&r.TMDBID, &r.IMDBID, &r.Seasons, &r.Episodes, &r.Image,
			&r.Downloader, &r.DownloadHash, &statusBool, &r.ErrMsg, &r.Date,
			&filesRaw, &r.EpisodeGroup,
		); err != nil {
			return nil, 0, err
		}
		r.Status = statusBool.Valid && statusBool.Bool
		r.SrcFileItem = decodeJSONValue(srcItemRaw)
		r.DestFileItem = decodeJSONValue(destItemRaw)
		r.Files = decodeJSONValue(filesRaw)
		// 清洗早期存量电影记录误写的 E00 占位集号
		if (r.Type == "电影" || strings.EqualFold(r.Type, "movie")) && isZeroEpisodePlaceholder(r.Episodes) {
			r.Episodes = ""
		}
		// 体积多级回填（游标内仅使用零 I/O 的库内字段，本地 os.Stat 延迟至 rows.Close() 之后执行以避免钉住 SQLite WAL 读快照与连接池）
		r.Size = extractSizeFromFileItem(r.SrcFileItem)
		if r.Size <= 0 {
			r.Size = extractSizeFromFileItem(r.DestFileItem)
		}
		out = append(out, r)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return nil, 0, rowsErr
	}

	for i := range out {
		r := &out[i]
		if r.Size > 0 {
			continue
		}
		if (r.DestStorage == "" || strings.EqualFold(r.DestStorage, "local")) && strings.TrimSpace(r.Dest) != "" {
			if fi, statErr := os.Stat(r.Dest); statErr == nil && !fi.IsDir() {
				r.Size = fi.Size()
			}
		}
		if r.Size <= 0 && (r.SrcStorage == "" || strings.EqualFold(r.SrcStorage, "local")) && strings.TrimSpace(r.Src) != "" {
			if fi, statErr := os.Stat(r.Src); statErr == nil && !fi.IsDir() {
				r.Size = fi.Size()
			}
		}
	}
	return out, total, nil
}

// GetTransferHistoryByID 按主键查询单条整理历史，不存在时返回 nil, nil。
func (d *DB) GetTransferHistoryByID(ctx context.Context, id int64) (*TransferHistoryView, error) {
	if id <= 0 {
		return nil, nil
	}
	q := `SELECT t.id, COALESCE(t.src,''), COALESCE(t.src_storage,''), t.src_fileitem,
		COALESCE(t.dest,''), COALESCE(t.dest_storage,''), t.dest_fileitem,
		COALESCE(t.mode,''), COALESCE(t.type,''), COALESCE(t.category,''), COALESCE(t.title,''), COALESCE(t.year,''),
		COALESCE(t.tmdbid,0), COALESCE(t.imdbid,''), COALESCE(t.seasons,''), COALESCE(t.episodes,''), COALESCE(t.image,''),
		COALESCE(t.downloader,''), COALESCE(t.download_hash,''), t.status, COALESCE(t.errmsg,''), COALESCE(t.date,''),
		t.files, COALESCE(t.episode_group,'')
		FROM transferhistory t
		WHERE t.id = ? LIMIT 1`
	rows, err := d.Query(ctx, q, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	var r TransferHistoryView
	var statusBool sql.NullBool
	var srcItemRaw, destItemRaw, filesRaw sql.NullString
	if err := rows.Scan(
		&r.ID, &r.Src, &r.SrcStorage, &srcItemRaw,
		&r.Dest, &r.DestStorage, &destItemRaw,
		&r.Mode, &r.Type, &r.Category, &r.Title, &r.Year,
		&r.TMDBID, &r.IMDBID, &r.Seasons, &r.Episodes, &r.Image,
		&r.Downloader, &r.DownloadHash, &statusBool, &r.ErrMsg, &r.Date,
		&filesRaw, &r.EpisodeGroup,
	); err != nil {
		return nil, err
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return nil, rowsErr
	}
	r.Status = statusBool.Valid && statusBool.Bool
	r.SrcFileItem = decodeJSONValue(srcItemRaw)
	r.DestFileItem = decodeJSONValue(destItemRaw)
	r.Files = decodeJSONValue(filesRaw)
	r.Size = extractSizeFromFileItem(r.SrcFileItem)
	if r.Size <= 0 {
		r.Size = extractSizeFromFileItem(r.DestFileItem)
	}
	return &r, nil
}

// ClearTransferHistory 清空全部整理历史记录（不删任何物理文件）。
func (d *DB) ClearTransferHistory(ctx context.Context) (int64, error) {
	res, err := d.Exec(ctx, `DELETE FROM transferhistory`)
	if err != nil {
		return 0, err
	}
	deleted, _ := res.RowsAffected()
	return deleted, nil
}

// FindSuccessfulTransferHistoryByMediaEpisode 精准查询同剧同季同单集（或同电影）的存量成功整理历史。
// 严格排除连集/多集记录（episodes 含 '-' 或 ',' 绝不匹配单集），按 id DESC 排序并限制返回条数（默认 20）。
func (d *DB) FindSuccessfulTransferHistoryByMediaEpisode(ctx context.Context, tmdbid int, mediaType, seasons, episodes string, limit int) ([]TransferHistoryView, error) {
	if d == nil || tmdbid <= 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 200 {
		limit = 200
	}
	normSeason := strings.ToUpper(strings.TrimSpace(seasons))
	normEp := strings.ToUpper(strings.TrimSpace(episodes))
	// 严格排除连集/多集入参
	if strings.ContainsAny(normEp, "-,") {
		return nil, nil
	}

	where := []string{"t.status = ?", "t.tmdbid = ?"}
	args := []any{true, tmdbid}

	if trimmed := strings.TrimSpace(mediaType); trimmed != "" {
		typeCond, typeArgs := mediaTypeSQLCondition("t.type", domain.MediaType(trimmed))
		where = append(where, typeCond)
		args = append(args, typeArgs...)
	}

	if normEp != "" {
		// 电视剧单集精确匹配：季号与单集号完全相等，天然排除 E01-E12 / E11,E12 等连集/多集记录
		where = append(where, "UPPER(TRIM(COALESCE(t.seasons, ''))) = ?")
		args = append(args, normSeason)
		where = append(where, "UPPER(TRIM(COALESCE(t.episodes, ''))) = ?")
		args = append(args, normEp)
	} else {
		// 电影单文件匹配：episodes 必须为空或历史遗留 E00/E0/0 占位符，排除任何集号或连集
		if normSeason != "" {
			where = append(where, "UPPER(TRIM(COALESCE(t.seasons, ''))) = ?")
			args = append(args, normSeason)
		} else {
			where = append(where, "TRIM(COALESCE(t.seasons, '')) = ''")
		}
		where = append(where, "UPPER(TRIM(COALESCE(t.episodes, ''))) IN ('', 'E00', 'E0', '0')")
	}

	q := `SELECT t.id, COALESCE(t.src,''), COALESCE(t.src_storage,''), t.src_fileitem,
		COALESCE(t.dest,''), COALESCE(t.dest_storage,''), t.dest_fileitem,
		COALESCE(t.mode,''), COALESCE(t.type,''), COALESCE(t.category,''), COALESCE(t.title,''), COALESCE(t.year,''),
		COALESCE(t.tmdbid,0), COALESCE(t.imdbid,''), COALESCE(t.seasons,''), COALESCE(t.episodes,''), COALESCE(t.image,''),
		COALESCE(t.downloader,''), COALESCE(t.download_hash,''), t.status, COALESCE(t.errmsg,''), COALESCE(t.date,''),
		t.files, COALESCE(t.episode_group,'')
		FROM transferhistory t
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY t.id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := d.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	seenID := make(map[int64]bool)
	out := make([]TransferHistoryView, 0)
	for rows.Next() {
		var r TransferHistoryView
		var statusBool sql.NullBool
		var srcItemRaw, destItemRaw, filesRaw sql.NullString
		if err := rows.Scan(
			&r.ID, &r.Src, &r.SrcStorage, &srcItemRaw,
			&r.Dest, &r.DestStorage, &destItemRaw,
			&r.Mode, &r.Type, &r.Category, &r.Title, &r.Year,
			&r.TMDBID, &r.IMDBID, &r.Seasons, &r.Episodes, &r.Image,
			&r.Downloader, &r.DownloadHash, &statusBool, &r.ErrMsg, &r.Date,
			&filesRaw, &r.EpisodeGroup,
		); err != nil {
			return nil, err
		}
		if seenID[r.ID] {
			continue
		}
		seenID[r.ID] = true
		r.Status = statusBool.Valid && statusBool.Bool
		if !r.Status {
			continue
		}
		// 双重护栏：绝不返回含连集/多集标记的记录
		if strings.ContainsAny(r.Episodes, "-,") {
			continue
		}
		r.SrcFileItem = decodeJSONValue(srcItemRaw)
		r.DestFileItem = decodeJSONValue(destItemRaw)
		r.Files = decodeJSONValue(filesRaw)
		if (r.Type == "电影" || strings.EqualFold(r.Type, "movie")) && isZeroEpisodePlaceholder(r.Episodes) {
			r.Episodes = ""
		}
		r.Size = extractSizeFromFileItem(r.SrcFileItem)
		if r.Size <= 0 {
			r.Size = extractSizeFromFileItem(r.DestFileItem)
		}
		out = append(out, r)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return nil, rowsErr
	}
	return out, nil
}

// DeleteTransferHistory 删除指定整理历史记录。
func (d *DB) DeleteTransferHistory(ctx context.Context, id int64) error {
	_, err := d.DeleteTransferHistoryChecked(ctx, id)
	return err
}

// DeleteTransferHistoryChecked 删除指定整理历史记录，返回是否实际存在并删除。
func (d *DB) DeleteTransferHistoryChecked(ctx context.Context, id int64) (bool, error) {
	if id <= 0 {
		return false, nil
	}
	res, err := d.Exec(ctx, `DELETE FROM transferhistory WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DeleteTransferHistories 批量删除多条整理历史记录。
func (d *DB) DeleteTransferHistories(ctx context.Context, ids []int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	seen := make(map[int64]struct{}, len(ids))
	uniq := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		uniq = append(uniq, id)
	}
	if len(uniq) == 0 {
		return 0, nil
	}
	var totalDeleted int64
	err := d.WithTx(ctx, func(tx *Tx) error {
		const chunkSize = 500
		for start := 0; start < len(uniq); start += chunkSize {
			end := start + chunkSize
			if end > len(uniq) {
				end = len(uniq)
			}
			chunk := uniq[start:end]
			placeholders := make([]string, len(chunk))
			args := make([]any, len(chunk))
			for i, id := range chunk {
				placeholders[i] = "?"
				args[i] = id
			}
			inClause := strings.Join(placeholders, ",")
			res, err := tx.Exec(ctx, `DELETE FROM transferhistory WHERE id IN (`+inClause+`)`, args...)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			totalDeleted += n
		}
		return nil
	})
	return totalDeleted, err
}

// PurgeTransferHistoryBefore 删除指定日期之前的整理历史记录。
func (d *DB) PurgeTransferHistoryBefore(ctx context.Context, cutoff string) (int64, error) {
	cutoff = strings.TrimSpace(cutoff)
	if cutoff == "" {
		return 0, nil
	}
	res, err := d.Exec(ctx, `DELETE FROM transferhistory WHERE date IS NOT NULL AND date <> '' AND date < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// isContextCancelTransferError 判断整理失败原因是否属于服务重启/上下文取消中断。
func isContextCancelTransferError(errMsg string) bool {
	low := strings.ToLower(strings.TrimSpace(errMsg))
	return strings.Contains(low, "context canceled") || strings.Contains(low, "context deadline exceeded")
}

// TransferHashState 描述单个种子 download_hash 在 transferhistory 中的汇总状态。
type TransferHashState struct {
	Handled             bool
	Succeeded           bool
	HandledSrcs         map[string]struct{} // 规范化 src -> 已终结处理（成功或致命失败，不含取消）
	SucceededSrcs       map[string]bool     // 规范化 src -> 已整理成功
	FatalFailedSrcs     map[string]bool     // 规范化 src -> 非取消类致命失败（严禁自动死循环重试）
	SucceededModes      map[string]bool     // 已成功记录的整理模式集合（小写，如 move / link / copy）
	SucceededDestLocals []string            // 已成功记录的本地目标路径列表（供重启/瞬时失败后补删种确认成品存在）
	HasNonMoveLocal     bool                // 是否存在非 move 的本地成功整理记录（link / copy / softlink），防止误删保种任务
	SucceededEpisodes   map[int]bool        // 已成功记录在 transferhistory.episodes 列中显式登记的集号集合
}

// parseTransferHistoryEpisodes 解析 transferhistory.episodes 字段（如 "E01"、"E01,E02"、"E01-E03"、"1,2"）。
func parseTransferHistoryEpisodes(raw string) []int {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	var out []int
	seen := make(map[int]struct{})
	addEp := func(n int) {
		if n <= 0 {
			return
		}
		if _, dup := seen[n]; dup {
			return
		}
		seen[n] = struct{}{}
		out = append(out, n)
	}
	for _, part := range strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == ',' || r == ' ' || r == ';' || r == '、'
	}) {
		tok := strings.TrimSpace(strings.ToUpper(part))
		if tok == "" {
			continue
		}
		if idx := strings.IndexByte(tok, '-'); idx > 0 {
			left := strings.TrimLeft(strings.TrimSpace(tok[:idx]), "EP")
			right := strings.TrimLeft(strings.TrimSpace(tok[idx+1:]), "EP")
			a, errA := strconv.Atoi(left)
			b, errB := strconv.Atoi(right)
			if errA == nil && errB == nil && a > 0 && b >= a && b-a <= 500 {
				for ep := a; ep <= b; ep++ {
					addEp(ep)
				}
				continue
			}
		}
		numStr := strings.TrimLeft(tok, "EP")
		if n, err := strconv.Atoi(numStr); err == nil && n > 0 {
			addEp(n)
		}
	}
	return out
}

// SucceededSrcTransferSummary 汇总某源路径（或目录下）已存在的成功整理记录，用于防目录监控/手动移动后下载器巡检误写失败历史。
type SucceededSrcTransferSummary struct {
	Count           int
	HasLocalMove    bool
	HasNonMoveLocal bool
	DestLocalPaths  []string
}

// NormalizeTransferSrcKey 规范化本地源路径作为同种子内文件匹配键。
func NormalizeTransferSrcKey(src string) string {
	return strings.TrimSpace(src)
}

// BatchGetTransferHashStates 一次索引查询批量获取多个 download_hash 的已处理/成功/失败状态。
func (d *DB) BatchGetTransferHashStates(ctx context.Context, hashes []string) (map[string]TransferHashState, error) {
	out := make(map[string]TransferHashState, len(hashes))
	uniq := make([]string, 0, len(hashes))
	seen := make(map[string]struct{}, len(hashes))
	for _, h := range hashes {
		norm := strings.ToLower(strings.TrimSpace(h))
		if norm == "" {
			continue
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		uniq = append(uniq, norm)
	}
	if len(uniq) == 0 {
		return out, nil
	}

	type srcAgg struct {
		succeeded    bool
		fatalFailed  bool
		succeededEps []int
	}
	byHashSrc := make(map[string]map[string]*srcAgg, len(uniq))

	const chunkSize = 500
	for start := 0; start < len(uniq); start += chunkSize {
		end := start + chunkSize
		if end > len(uniq) {
			end = len(uniq)
		}
		chunk := uniq[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, h := range chunk {
			placeholders[i] = "?"
			args[i] = h
		}
		q := `SELECT id, download_hash, COALESCE(src, ''), status, COALESCE(errmsg, ''), COALESCE(mode, ''), COALESCE(dest, ''), COALESCE(episodes, '') FROM transferhistory WHERE download_hash IN (` + strings.Join(placeholders, ",") + `)`
		rows, err := d.Query(ctx, q, args...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var id int64
			var dh, src, errMsg, mode, dest, episodes string
			var status bool
			if err := rows.Scan(&id, &dh, &src, &status, &errMsg, &mode, &dest, &episodes); err != nil {
				_ = rows.Close()
				return out, err
			}
			key := strings.ToLower(strings.TrimSpace(dh))
			srcKey := NormalizeTransferSrcKey(src)
			perSrc := byHashSrc[key]
			if perSrc == nil {
				perSrc = make(map[string]*srcAgg)
				byHashSrc[key] = perSrc
			}
			agg := perSrc[srcKey]
			if agg == nil {
				agg = &srcAgg{}
				perSrc[srcKey] = agg
			}

			st := out[key]
			rowHandled := false
			if status {
				st.Succeeded = true
				st.Handled = true
				agg.succeeded = true
				if eps := parseTransferHistoryEpisodes(episodes); len(eps) > 0 {
					agg.succeededEps = append(agg.succeededEps, eps...)
				}
				rowHandled = true
				normMode := strings.ToLower(strings.TrimSpace(mode))
				if normMode != "" {
					if st.SucceededModes == nil {
						st.SucceededModes = make(map[string]bool)
					}
					st.SucceededModes[normMode] = true
				}
				if normMode != "move" {
					st.HasNonMoveLocal = true
				}
				if cleanDest := strings.TrimSpace(dest); cleanDest != "" {
					st.SucceededDestLocals = append(st.SucceededDestLocals, cleanDest)
				}
			} else if isContextCancelTransferError(errMsg) {
				// 重启/上下文取消：不置 Handled，允许下轮恢复整理
			} else {
				st.Handled = true
				agg.fatalFailed = true
				rowHandled = true
			}
			if rowHandled && srcKey != "" {
				if st.HandledSrcs == nil {
					st.HandledSrcs = make(map[string]struct{})
				}
				st.HandledSrcs[srcKey] = struct{}{}
			}
			out[key] = st
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return out, err
		}
		_ = rows.Close()
	}

	for key, perSrc := range byHashSrc {
		st := out[key]
		for srcKey, agg := range perSrc {
			if agg.succeeded {
				if st.SucceededSrcs == nil {
					st.SucceededSrcs = make(map[string]bool)
				}
				st.SucceededSrcs[srcKey] = true
				if len(agg.succeededEps) > 0 {
					if st.SucceededEpisodes == nil {
						st.SucceededEpisodes = make(map[int]bool)
					}
					for _, ep := range agg.succeededEps {
						if ep > 0 {
							st.SucceededEpisodes[ep] = true
						}
					}
				}
				continue
			}
			if agg.fatalFailed {
				if st.FatalFailedSrcs == nil {
					st.FatalFailedSrcs = make(map[string]bool)
				}
				st.FatalFailedSrcs[srcKey] = true
			}
		}
		out[key] = st
	}
	return out, nil
}

// GetTransferHashState 获取单个 download_hash 的汇总整理状态（复用 BatchGetTransferHashStates 判定契约）。
func (d *DB) GetTransferHashState(ctx context.Context, downloadHash string) (TransferHashState, error) {
	norm := strings.ToLower(strings.TrimSpace(downloadHash))
	if norm == "" {
		return TransferHashState{}, nil
	}
	m, err := d.BatchGetTransferHashStates(ctx, []string{norm})
	if err != nil {
		return TransferHashState{}, err
	}
	return m[norm], nil
}

// FindSucceededTransfersForSrcPrefix 查询 src 等于 targetPath 或位于 targetPath 子目录下的成功整理记录，
// 用于在目录监控或手动 move 整理已移走视频后，避免下载器巡检重复扫描并误记失败历史。
func (d *DB) FindSucceededTransfersForSrcPrefix(ctx context.Context, targetPath string) (SucceededSrcTransferSummary, error) {
	var out SucceededSrcTransferSummary
	clean := strings.TrimRight(strings.TrimSpace(targetPath), "/")
	if clean == "" || clean == "." {
		return out, nil
	}
	var (
		rows *sql.Rows
		err  error
	)
	if d.Dialect == DialectSQLite {
		rows, err = d.Query(ctx,
			`SELECT COALESCE(mode, ''), COALESCE(dest, ''), COALESCE(dest_storage, '') FROM transferhistory WHERE status = ? AND (src = ? OR (src >= ? AND src < ?)) LIMIT 200`,
			true, clean, clean+"/", clean+"0",
		)
	} else {
		escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(clean)
		rows, err = d.Query(ctx,
			`SELECT COALESCE(mode, ''), COALESCE(dest, ''), COALESCE(dest_storage, '') FROM transferhistory WHERE status = ? AND (src = ? OR src LIKE ? ESCAPE '\') LIMIT 200`,
			true, clean, escaped+"/%",
		)
	}
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var mode, dest, destStorage string
		if err := rows.Scan(&mode, &dest, &destStorage); err != nil {
			return out, err
		}
		out.Count++
		normMode := strings.ToLower(strings.TrimSpace(mode))
		_ = destStorage
		if normMode == "move" {
			out.HasLocalMove = true
		} else {
			out.HasNonMoveLocal = true
		}
		if dTrim := strings.TrimSpace(dest); dTrim != "" {
			out.DestLocalPaths = append(out.DestLocalPaths, dTrim)
		}
	}
	return out, rows.Err()
}

// HasSuccessfulTransferByHash 检查指定种子 download_hash 是否已存在成功整理记录（直接命中 download_hash 索引，移除 LOWER() 全表扫）。
func (d *DB) HasSuccessfulTransferByHash(ctx context.Context, downloadHash string) (bool, error) {
	norm := strings.ToLower(strings.TrimSpace(downloadHash))
	if norm == "" {
		return false, nil
	}
	var exists int
	err := d.QueryRow(ctx, `SELECT 1 FROM transferhistory WHERE download_hash = ? AND status = ? LIMIT 1`, norm, true).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// HasHandledTransferByHash 检查指定种子 download_hash 是否已产生过整理记录（成功或非取消/非风控类失败，复用 BatchGetTransferHashStates 统一判定）。
func (d *DB) HasHandledTransferByHash(ctx context.Context, downloadHash string) (bool, error) {
	st, err := d.GetTransferHashState(ctx, downloadHash)
	if err != nil {
		return false, err
	}
	return st.Handled, nil
}

// FindSucceededTransferSrcs 批量查询 transferhistory 中 status=true 的源文件路径集合（key 为 NormalizeTransferSrcKey）。
func (d *DB) FindSucceededTransferSrcs(ctx context.Context, srcs []string) (map[string]bool, error) {
	out := make(map[string]bool)
	if len(srcs) == 0 {
		return out, nil
	}
	seen := make(map[string]struct{}, len(srcs)*2)
	uniq := make([]string, 0, len(srcs)*2)
	addCandidate := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		if _, dup := seen[s]; dup {
			return
		}
		seen[s] = struct{}{}
		uniq = append(uniq, s)
	}
	for _, raw := range srcs {
		addCandidate(raw)
		addCandidate(NormalizeTransferSrcKey(raw))
	}
	if len(uniq) == 0 {
		return out, nil
	}

	const chunkSize = 500
	for start := 0; start < len(uniq); start += chunkSize {
		end := start + chunkSize
		if end > len(uniq) {
			end = len(uniq)
		}
		chunk := uniq[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, 0, len(chunk)+1)
		args = append(args, true)
		for i, s := range chunk {
			placeholders[i] = "?"
			args = append(args, s)
		}
		q := `SELECT DISTINCT COALESCE(src, '') FROM transferhistory WHERE status = ? AND src IN (` + strings.Join(placeholders, ",") + `)`
		rows, err := d.Query(ctx, q, args...)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var src string
			if err := rows.Scan(&src); err != nil {
				_ = rows.Close()
				return out, err
			}
			if norm := NormalizeTransferSrcKey(src); norm != "" {
				out[norm] = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return out, err
		}
		_ = rows.Close()
	}
	return out, nil
}

// ==================== DownloadHistory ====================

// DownloadHistoryRow 对应 downloadhistory 表。
type DownloadHistoryRow struct {
	ID                 int64  `json:"id"`
	Path               string `json:"path"`
	Type               string `json:"type"`
	Title              string `json:"title"`
	Year               string `json:"year,omitempty"`
	TMDBID             int    `json:"tmdbid,omitempty"`
	Seasons            string `json:"seasons,omitempty"`
	Episodes           string `json:"episodes,omitempty"`
	Image              string `json:"image,omitempty"`
	Poster             string `json:"poster,omitempty"`
	Downloader         string `json:"downloader,omitempty"`
	DownloadHash       string `json:"download_hash,omitempty"`
	TorrentName        string `json:"torrent_name,omitempty"`
	TorrentDescription string `json:"torrent_description,omitempty"`
	TorrentPublishDate string `json:"torrent_publish_date,omitempty"`
	TorrentSite        string `json:"torrent_site,omitempty"`
	Username           string `json:"username,omitempty"`
	Channel            string `json:"channel,omitempty"`
	Date               string `json:"date,omitempty"`
	SubscribeID        *int64 `json:"subscribe_id,omitempty"`
	VersionRuleID      string `json:"version_rule_id,omitempty"`
}

// ListDownloadHistory 分页查询下载历史。
func (d *DB) ListDownloadHistory(ctx context.Context, page, count int) ([]DownloadHistoryRow, error) {
	if page < 1 {
		page = 1
	}
	if count <= 0 || count > 500 {
		count = 30
	}
	offset, ok := safePageOffset(page, count)
	if !ok {
		return make([]DownloadHistoryRow, 0), nil
	}
	rows, err := d.Query(ctx,
		`SELECT id, COALESCE(path,''), COALESCE(type,''), COALESCE(title,''), COALESCE(year,''), COALESCE(tmdbid,0),
		 COALESCE(seasons,''), COALESCE(episodes,''), COALESCE(image,''), COALESCE(poster,''),
		 COALESCE(downloader,''), COALESCE(download_hash,''),
		 COALESCE(torrent_name,''), COALESCE(torrent_description,''), COALESCE(torrent_publish_date,''), COALESCE(torrent_site,''),
		 COALESCE(username,''), COALESCE(channel,''), COALESCE(date,''), subscribe_id, COALESCE(version_rule_id,'')
		 FROM downloadhistory ORDER BY date DESC, id DESC LIMIT ? OFFSET ?`,
		count, offset,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DownloadHistoryRow, 0)
	for rows.Next() {
		var r DownloadHistoryRow
		var subID sql.NullInt64
		if err := rows.Scan(
			&r.ID, &r.Path, &r.Type, &r.Title, &r.Year, &r.TMDBID,
			&r.Seasons, &r.Episodes, &r.Image, &r.Poster,
			&r.Downloader, &r.DownloadHash,
			&r.TorrentName, &r.TorrentDescription, &r.TorrentPublishDate, &r.TorrentSite,
			&r.Username, &r.Channel, &r.Date, &subID, &r.VersionRuleID,
		); err != nil {
			return nil, err
		}
		if subID.Valid {
			v := subID.Int64
			r.SubscribeID = &v
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetDownloadHistoryByHash 按单个 download_hash（忽略大小写）查询最新一条下载历史记录，兼容 SQLite 与 PostgreSQL 17。
func (d *DB) GetDownloadHistoryByHash(ctx context.Context, hash string) (*DownloadHistoryRow, bool, error) {
	lh := strings.ToLower(strings.TrimSpace(hash))
	if lh == "" {
		return nil, false, nil
	}
	var r DownloadHistoryRow
	var subID sql.NullInt64
	err := d.QueryRow(ctx,
		`SELECT id, COALESCE(path,''), COALESCE(type,''), COALESCE(title,''), COALESCE(year,''), COALESCE(tmdbid,0),
		 COALESCE(seasons,''), COALESCE(episodes,''), COALESCE(image,''), COALESCE(poster,''),
		 COALESCE(downloader,''), COALESCE(download_hash,''),
		 COALESCE(torrent_name,''), COALESCE(torrent_description,''), COALESCE(torrent_site,''),
		 COALESCE(username,''), COALESCE(channel,''), COALESCE(date,''), subscribe_id, COALESCE(version_rule_id,'')
		 FROM downloadhistory
		 WHERE LOWER(COALESCE(download_hash,'')) = ?
		 ORDER BY id DESC
		 LIMIT 1`,
		lh,
	).Scan(
		&r.ID, &r.Path, &r.Type, &r.Title, &r.Year, &r.TMDBID,
		&r.Seasons, &r.Episodes, &r.Image, &r.Poster,
		&r.Downloader, &r.DownloadHash,
		&r.TorrentName, &r.TorrentDescription, &r.TorrentSite,
		&r.Username, &r.Channel, &r.Date, &subID, &r.VersionRuleID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if subID.Valid {
		v := subID.Int64
		r.SubscribeID = &v
	}
	return &r, true, nil
}

// GetDownloadHistoryByHashes 批量按 download_hash（忽略大小写）查询最新一条下载历史，用于下载队列任务媒体信息回填。
func (d *DB) GetDownloadHistoryByHashes(ctx context.Context, hashes []string) (map[string]DownloadHistoryRow, error) {
	result := make(map[string]DownloadHistoryRow)
	uniq := make([]string, 0, len(hashes))
	seen := make(map[string]bool, len(hashes))
	for _, h := range hashes {
		lh := strings.ToLower(strings.TrimSpace(h))
		if lh == "" || seen[lh] {
			continue
		}
		seen[lh] = true
		uniq = append(uniq, lh)
	}
	if len(uniq) == 0 {
		return result, nil
	}
	// 按每批 500 个 hash 分块查询，避免 SQLite 超出 SQLITE_MAX_VARIABLE_NUMBER 报错
	const chunkSize = 500
	for start := 0; start < len(uniq); start += chunkSize {
		end := start + chunkSize
		if end > len(uniq) {
			end = len(uniq)
		}
		chunk := uniq[start:end]
		placeholders := make([]string, len(chunk))
		args := make([]any, len(chunk))
		for i, h := range chunk {
			placeholders[i] = "?"
			args[i] = h
		}
		q := `SELECT id, COALESCE(path,''), COALESCE(type,''), COALESCE(title,''), COALESCE(year,''), COALESCE(tmdbid,0),
			 COALESCE(seasons,''), COALESCE(episodes,''), COALESCE(image,''), COALESCE(poster,''),
			 COALESCE(downloader,''), COALESCE(download_hash,''),
			 COALESCE(torrent_name,''), COALESCE(torrent_description,''), COALESCE(torrent_publish_date,''), COALESCE(torrent_site,''),
			 COALESCE(username,''), COALESCE(channel,''), COALESCE(date,''), subscribe_id, COALESCE(version_rule_id,'')
			 FROM downloadhistory WHERE download_hash IN (` + strings.Join(placeholders, ",") + `) ORDER BY id DESC`
		rows, err := d.Query(ctx, q, args...)
		if err != nil {
			return result, err
		}
		for rows.Next() {
			var r DownloadHistoryRow
			var subID sql.NullInt64
			if err := rows.Scan(
				&r.ID, &r.Path, &r.Type, &r.Title, &r.Year, &r.TMDBID,
				&r.Seasons, &r.Episodes, &r.Image, &r.Poster,
				&r.Downloader, &r.DownloadHash,
				&r.TorrentName, &r.TorrentDescription, &r.TorrentPublishDate, &r.TorrentSite,
				&r.Username, &r.Channel, &r.Date, &subID, &r.VersionRuleID,
			); err != nil {
				_ = rows.Close()
				return result, err
			}
			if subID.Valid {
				v := subID.Int64
				r.SubscribeID = &v
			}
			key := strings.ToLower(strings.TrimSpace(r.DownloadHash))
			if key != "" {
				if prev, exists := result[key]; !exists || r.ID > prev.ID {
					result[key] = r
				}
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return result, err
		}
		_ = rows.Close()
	}
	return result, nil
}

// UpdateDownloadHistoryImages 补填下载历史记录的背景图与竖版海报 URL。
func (d *DB) UpdateDownloadHistoryImages(ctx context.Context, id int64, image, poster string) error {
	if id <= 0 {
		return nil
	}
	_, err := d.Exec(ctx, `UPDATE downloadhistory SET image = ?, poster = ? WHERE id = ?`, image, poster, id)
	return err
}

// UpdateDownloadHistorySeasonEpisodes 补填或更新下载历史记录的季号与集数范围。
func (d *DB) UpdateDownloadHistorySeasonEpisodes(ctx context.Context, id int64, seasons, episodes string) error {
	if id <= 0 {
		return nil
	}
	_, err := d.Exec(ctx, `UPDATE downloadhistory SET seasons = ?, episodes = ? WHERE id = ?`, seasons, episodes, id)
	return err
}

// UpdateDownloadHistorySubscribeLink 补填存量下载历史记录缺失的 subscribe_id 与 version_rule_id。
func (d *DB) UpdateDownloadHistorySubscribeLink(ctx context.Context, id int64, subscribeID *int64, versionRuleID string) error {
	if id <= 0 {
		return nil
	}
	var verArg any
	if v := strings.TrimSpace(versionRuleID); v != "" {
		verArg = v
	}
	_, err := d.Exec(ctx, `UPDATE downloadhistory SET subscribe_id = COALESCE(subscribe_id, ?), version_rule_id = COALESCE(NULLIF(version_rule_id, ''), ?) WHERE id = ?`, subscribeID, verArg, id)
	return err
}

// InsertDownloadHistory 写入一条下载历史记录（严格对齐存量 downloadhistory 表列）。
func (d *DB) InsertDownloadHistory(ctx context.Context, r *DownloadHistoryRow) (int64, error) {
	if r == nil {
		return 0, errors.New("下载历史记录为空")
	}
	if strings.TrimSpace(r.Path) == "" {
		r.Path = "/"
	}
	if strings.TrimSpace(r.Type) == "" {
		r.Type = "未知"
	}
	if strings.TrimSpace(r.Title) == "" {
		r.Title = strings.TrimSpace(r.TorrentName)
	}
	if strings.TrimSpace(r.Date) == "" {
		r.Date = time.Now().Format("2006-01-02 15:04:05")
	}
	r.DownloadHash = strings.ToLower(strings.TrimSpace(r.DownloadHash))
	var verArg any
	if v := strings.TrimSpace(r.VersionRuleID); v != "" {
		verArg = v
	}
	const cols = `path, type, title, year, tmdbid, seasons, episodes, image, poster, downloader, download_hash,
		torrent_name, torrent_description, torrent_publish_date, torrent_site, username, channel, date, subscribe_id, version_rule_id`
	args := []any{
		r.Path, r.Type, r.Title, r.Year, r.TMDBID, r.Seasons, r.Episodes, r.Image, r.Poster, r.Downloader, r.DownloadHash,
		r.TorrentName, r.TorrentDescription, r.TorrentPublishDate, r.TorrentSite, r.Username, r.Channel, r.Date, r.SubscribeID, verArg,
	}
	if d.Dialect == DialectPostgres {
		if err := d.QueryRowWrite(ctx,
			`INSERT INTO downloadhistory (`+cols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) RETURNING id`,
			args...,
		).Scan(&r.ID); err != nil {
			return 0, err
		}
		return r.ID, nil
	}
	res, err := d.Exec(ctx,
		`INSERT INTO downloadhistory (`+cols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		args...,
	)
	if err != nil {
		return 0, err
	}
	r.ID, _ = res.LastInsertId()
	return r.ID, nil
}

// DeleteDownloadHistory 删除单条下载历史记录，并在事务内清理无其他下载历史引用的孤儿 downloadfiles 记录。
func (d *DB) DeleteDownloadHistory(ctx context.Context, id int64) error {
	_, err := d.DeleteDownloadHistoryChecked(ctx, id)
	return err
}

// DownloadHistoryDeleteOutcome 描述删除单条下载历史记录的结果及联动清理的孤儿 downloadfiles 数量。
type DownloadHistoryDeleteOutcome struct {
	Deleted            bool
	DownloadHash       string
	Downloader         string
	Path               string
	RemovedOrphanFiles int64
}

// DeleteDownloadHistoryWithOrphanCleanup 在事务内删除指定 downloadhistory 行，
// 若不存在其他同 hash 的下载历史记录，则同步清理关联的孤儿 downloadfiles 行（兼容 SQLite 与 PG17 强类型）。
func (d *DB) DeleteDownloadHistoryWithOrphanCleanup(ctx context.Context, id int64) (DownloadHistoryDeleteOutcome, error) {
	var out DownloadHistoryDeleteOutcome
	if id <= 0 {
		return out, nil
	}
	err := d.WithTx(ctx, func(tx *Tx) error {
		var dlHash, dlName, dlPath string
		qErr := tx.QueryRow(ctx,
			`SELECT COALESCE(download_hash, ''), COALESCE(downloader, ''), COALESCE(path, '') FROM downloadhistory WHERE id = ? LIMIT 1`,
			id,
		).Scan(&dlHash, &dlName, &dlPath)
		if errors.Is(qErr, sql.ErrNoRows) {
			return nil
		}
		if qErr != nil {
			return qErr
		}
		res, err := tx.Exec(ctx, `DELETE FROM downloadhistory WHERE id = ?`, id)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n <= 0 {
			return nil
		}
		out.Deleted = true
		out.DownloadHash = strings.TrimSpace(dlHash)
		out.Downloader = strings.TrimSpace(dlName)
		out.Path = strings.TrimSpace(dlPath)

		if out.DownloadHash != "" {
			var remain int64
			if err := tx.QueryRow(ctx,
				`SELECT COUNT(*) FROM downloadhistory WHERE LOWER(download_hash) = LOWER(?)`,
				out.DownloadHash,
			).Scan(&remain); err != nil {
				return err
			}
			if remain == 0 {
				fRes, fErr := tx.Exec(ctx,
					`DELETE FROM downloadfiles WHERE LOWER(download_hash) = LOWER(?)`,
					out.DownloadHash,
				)
				if fErr != nil {
					return fErr
				}
				out.RemovedOrphanFiles, _ = fRes.RowsAffected()
			}
		}
		return nil
	})
	return out, err
}

// DeleteDownloadHistoryChecked 删除单条下载历史记录（含孤儿 downloadfiles 清理）并返回是否实际命中。
func (d *DB) DeleteDownloadHistoryChecked(ctx context.Context, id int64) (bool, error) {
	out, err := d.DeleteDownloadHistoryWithOrphanCleanup(ctx, id)
	return out.Deleted, err
}

// DeleteDownloadFilesBySrcOrHash 在整理历史删除源文件后，精准清理关联的 downloadfiles 记录与孤儿行（兼容 SQLite 与 PG17 强类型）。
// - 若提供 srcPath，先按 fullpath 精确匹配（同时兼容 Clean/Slash 变体）删除对应记录；
// - 若提供 downloadHash：当 cleanAllForHash 为 true（如种子已删除或仅按 hash 清理）时直接清理该 hash 全部行；
//   否则当 downloadhistory 中已无该 hash 引用时清理残留孤儿行。
func (d *DB) DeleteDownloadFilesBySrcOrHash(ctx context.Context, srcPath, downloadHash string, cleanAllForHash bool) (int64, error) {
	trimmedSrc := strings.TrimSpace(srcPath)
	trimmedHash := strings.TrimSpace(downloadHash)
	if trimmedSrc == "" && trimmedHash == "" {
		return 0, nil
	}
	var totalRemoved int64
	err := d.WithTx(ctx, func(tx *Tx) error {
		if trimmedSrc != "" {
			variants := []string{trimmedSrc}
			cleanNative := filepath.Clean(trimmedSrc)
			if cleanNative != "" && cleanNative != "." && cleanNative != trimmedSrc {
				variants = append(variants, cleanNative)
			}
			cleanSlash := filepath.ToSlash(cleanNative)
			if cleanSlash != "" && cleanSlash != "." && cleanSlash != trimmedSrc && cleanSlash != cleanNative {
				variants = append(variants, cleanSlash)
			}
			placeholders := make([]string, len(variants))
			args := make([]any, len(variants))
			for i, v := range variants {
				placeholders[i] = "?"
				args[i] = v
			}
			res, err := tx.Exec(ctx,
				`DELETE FROM downloadfiles WHERE fullpath IN (`+strings.Join(placeholders, ",")+`)`,
				args...,
			)
			if err != nil {
				return err
			}
			n, _ := res.RowsAffected()
			totalRemoved += n
		}

		if trimmedHash != "" {
			shouldCleanHash := cleanAllForHash || trimmedSrc == ""
			if !shouldCleanHash {
				var remainHist int64
				if err := tx.QueryRow(ctx,
					`SELECT COUNT(*) FROM downloadhistory WHERE LOWER(download_hash) = LOWER(?)`,
					trimmedHash,
				).Scan(&remainHist); err != nil {
					return err
				}
				if remainHist == 0 {
					shouldCleanHash = true
				}
			}
			if shouldCleanHash {
				res, err := tx.Exec(ctx,
					`DELETE FROM downloadfiles WHERE LOWER(download_hash) = LOWER(?)`,
					trimmedHash,
				)
				if err != nil {
					return err
				}
				n, _ := res.RowsAffected()
				totalRemoved += n
			}
		}
		return nil
	})
	return totalRemoved, err
}

// ==================== Workflow (100% 保留 @vue-flow / React Flow JSON 与 execution_state) ====================

// WorkflowRow 对应存量 workflow 表。
type WorkflowRow struct {
	ID              int64          `json:"id"`
	Name            string         `json:"name"`
	Description     string         `json:"description,omitempty"`
	Timer           string         `json:"timer,omitempty"`
	TriggerType     string         `json:"trigger_type"`
	EventType       string         `json:"event_type,omitempty"`
	EventConditions map[string]any `json:"event_conditions,omitempty"`
	State           string         `json:"state"`
	CurrentAction   string         `json:"current_action,omitempty"`
	Result          string         `json:"result,omitempty"`
	RunCount        int            `json:"run_count"`
	Actions         []any          `json:"actions"`
	Flows           []any          `json:"flows"`
	Context         map[string]any `json:"context"`
	ExecutionConfig map[string]any `json:"execution_config"`
	ExecutionState  map[string]any `json:"execution_state"`
	AddTime         string         `json:"add_time,omitempty"`
	LastTime        string         `json:"last_time,omitempty"`
}

func scanWorkflowRow(row interface{ Scan(...any) error }) (*WorkflowRow, error) {
	var w WorkflowRow
	var desc, timer, evType, curAct, resStr, addTime, lastTime sql.NullString
	var evCondRaw, actionsRaw, flowsRaw, ctxRaw, cfgRaw, stateRaw sql.NullString
	if err := row.Scan(
		&w.ID, &w.Name, &desc, &timer, &w.TriggerType, &evType, &evCondRaw,
		&w.State, &curAct, &resStr, &w.RunCount, &actionsRaw, &flowsRaw,
		&ctxRaw, &cfgRaw, &stateRaw, &addTime, &lastTime,
	); err != nil {
		return nil, err
	}
	w.Description = desc.String
	w.Timer = timer.String
	w.EventType = evType.String
	w.CurrentAction = curAct.String
	w.Result = resStr.String
	w.AddTime = addTime.String
	w.LastTime = lastTime.String
	w.EventConditions = asMap(decodeJSONValue(evCondRaw))
	w.Actions = asSlice(decodeJSONValue(actionsRaw))
	w.Flows = asSlice(decodeJSONValue(flowsRaw))
	w.Context = asMap(decodeJSONValue(ctxRaw))
	w.ExecutionConfig = asMap(decodeJSONValue(cfgRaw))
	w.ExecutionState = asMap(decodeJSONValue(stateRaw))
	return &w, nil
}

const workflowSelectCols = `id, name, description, timer, COALESCE(trigger_type,'timer'), event_type, event_conditions,
	COALESCE(state,'W'), current_action, result, COALESCE(run_count,0), actions, flows, context, execution_config, execution_state, add_time, last_time`

// workflowSummaryCols 列表摘要查询列：严格排除 context 与 execution_state 两个 PostgreSQL TOAST 大字段，消除百兆级 I/O 读放大。
const workflowSummaryCols = `id, name, description, timer, COALESCE(trigger_type,'timer'), event_type, event_conditions,
	COALESCE(state,'W'), current_action, result, COALESCE(run_count,0), actions, flows, execution_config, add_time, last_time`

// ListWorkflowSummaries 查询工作流列表摘要（不读取 context/execution_state 大字段）。
func (d *DB) ListWorkflowSummaries(ctx context.Context) ([]WorkflowRow, error) {
	rows, err := d.Query(ctx, `SELECT `+workflowSummaryCols+` FROM workflow ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]WorkflowRow, 0)
	for rows.Next() {
		var w WorkflowRow
		var desc, timer, evType, curAct, res, addT, lastT sql.NullString
		var evCondRaw, actionsRaw, flowsRaw, cfgRaw sql.NullString
		if err := rows.Scan(
			&w.ID, &w.Name, &desc, &timer, &w.TriggerType, &evType, &evCondRaw,
			&w.State, &curAct, &res, &w.RunCount, &actionsRaw, &flowsRaw, &cfgRaw, &addT, &lastT,
		); err != nil {
			return nil, err
		}
		w.Description = desc.String
		w.Timer = timer.String
		w.EventType = evType.String
		w.CurrentAction = curAct.String
		w.Result = res.String
		w.AddTime = addT.String
		w.LastTime = lastT.String
		w.EventConditions = asMap(decodeJSONValue(evCondRaw))
		w.Actions = asSlice(decodeJSONValue(actionsRaw))
		w.Flows = asSlice(decodeJSONValue(flowsRaw))
		w.ExecutionConfig = asMap(decodeJSONValue(cfgRaw))
		out = append(out, w)
	}
	return out, rows.Err()
}

// WorkflowActionRef 表示工作流引用扫描所需的最小投影（仅 id/name/actions）。
type WorkflowActionRef struct {
	ID      int64
	Name    string
	Actions []any
}

// ListWorkflowActionRefs 仅查询工作流动作定义，供插件引用反查使用，避免触发 TOAST 全行拉取。
func (d *DB) ListWorkflowActionRefs(ctx context.Context) ([]WorkflowActionRef, error) {
	rows, err := d.Query(ctx, `SELECT id, name, actions FROM workflow ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]WorkflowActionRef, 0)
	for rows.Next() {
		var r WorkflowActionRef
		var actionsRaw sql.NullString
		if err := rows.Scan(&r.ID, &r.Name, &actionsRaw); err != nil {
			return nil, err
		}
		r.Actions = asSlice(decodeJSONValue(actionsRaw))
		out = append(out, r)
	}
	return out, rows.Err()
}

func (d *DB) ListWorkflows(ctx context.Context) ([]WorkflowRow, error) {
	rows, err := d.Query(ctx, `SELECT `+workflowSelectCols+` FROM workflow ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]WorkflowRow, 0)
	for rows.Next() {
		w, err := scanWorkflowRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *w)
	}
	return out, rows.Err()
}

func (d *DB) GetWorkflowByID(ctx context.Context, id int64) (*WorkflowRow, error) {
	w, err := scanWorkflowRow(d.QueryRow(ctx, `SELECT `+workflowSelectCols+` FROM workflow WHERE id = ? LIMIT 1`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return w, err
}

func (d *DB) CreateWorkflow(ctx context.Context, w *WorkflowRow) (*WorkflowRow, error) {
	if w.TriggerType == "" {
		w.TriggerType = "timer"
	}
	if w.State == "" {
		w.State = "W"
	}
	if w.AddTime == "" {
		w.AddTime = time.Now().Format("2006-01-02 15:04:05")
	}
	evCond, _ := encodeJSONValue(w.EventConditions)
	acts, _ := encodeJSONValue(w.Actions)
	flows, _ := encodeJSONValue(w.Flows)
	wctx, _ := encodeJSONValue(w.Context)
	ecfg, _ := encodeJSONValue(w.ExecutionConfig)
	estate, _ := encodeJSONValue(w.ExecutionState)
	if d.Dialect == DialectPostgres {
		err := d.QueryRowWrite(ctx,
			`INSERT INTO workflow (name, description, timer, trigger_type, event_type, event_conditions, state, actions, flows, context, execution_config, execution_state, add_time)
			 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?) RETURNING id`,
			w.Name, w.Description, w.Timer, w.TriggerType, w.EventType, evCond, w.State, acts, flows, wctx, ecfg, estate, w.AddTime,
		).Scan(&w.ID)
		return w, err
	}
	res, err := d.Exec(ctx,
		`INSERT INTO workflow (name, description, timer, trigger_type, event_type, event_conditions, state, actions, flows, context, execution_config, execution_state, add_time)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		w.Name, w.Description, w.Timer, w.TriggerType, w.EventType, evCond, w.State, acts, flows, wctx, ecfg, estate, w.AddTime,
	)
	if err != nil {
		return nil, err
	}
	w.ID, _ = res.LastInsertId()
	return w, nil
}

// UpdateWorkflowCanvas 更新工作流画布定义与配置，严格不覆盖 execution_state / run_count / last_time 运行态！
func (d *DB) UpdateWorkflowCanvas(ctx context.Context, w *WorkflowRow) error {
	evCond, _ := encodeJSONValue(w.EventConditions)
	acts, _ := encodeJSONValue(w.Actions)
	flows, _ := encodeJSONValue(w.Flows)
	ecfg, _ := encodeJSONValue(w.ExecutionConfig)
	_, err := d.Exec(ctx,
		`UPDATE workflow SET name=?, description=?, timer=?, trigger_type=?, event_type=?, event_conditions=?, actions=?, flows=?, execution_config=? WHERE id=?`,
		w.Name, w.Description, w.Timer, w.TriggerType, w.EventType, evCond, acts, flows, ecfg, w.ID,
	)
	return err
}

// UpdateWorkflowRuntimeState 更新工作流运行态字段（状态、执行结果、运行计数、execution_state、context）。
func (d *DB) UpdateWorkflowRuntimeState(ctx context.Context, id int64, state, curAction, result string, runCount int, wctx, estate map[string]any) error {
	ctxEnc, _ := encodeJSONValue(wctx)
	stEnc, _ := encodeJSONValue(estate)
	lastTime := time.Now().Format("2006-01-02 15:04:05")
	_, err := d.Exec(ctx,
		`UPDATE workflow SET state=?, current_action=?, result=?, run_count=?, context=?, execution_state=?, last_time=? WHERE id=?`,
		state, curAction, result, runCount, ctxEnc, stEnc, lastTime, id,
	)
	return err
}

func (d *DB) UpdateWorkflowStateOnly(ctx context.Context, id int64, state string) error {
	_, err := d.Exec(ctx, `UPDATE workflow SET state = ? WHERE id = ?`, state, id)
	return err
}

func (d *DB) UpdateWorkflowStateOnlyChecked(ctx context.Context, id int64, state string) (bool, error) {
	res, err := d.Exec(ctx, `UPDATE workflow SET state = ? WHERE id = ?`, state, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// UpdateWorkflowProgress 仅更新工作流运行状态与当前节点名称，避免运行中反复改写巨型 execution_state。
// UpdateWorkflowProgress 更新工作流当前执行节点进度；若 state 为空则仅更新未建索引的 current_action 以保留 PostgreSQL HOT Update。
func (d *DB) UpdateWorkflowProgress(ctx context.Context, id int64, state, curAction string) error {
	if strings.TrimSpace(state) == "" {
		_, err := d.Exec(ctx, `UPDATE workflow SET current_action = ? WHERE id = ?`, curAction, id)
		return err
	}
	_, err := d.Exec(ctx, `UPDATE workflow SET state = ?, current_action = ? WHERE id = ?`, state, curAction, id)
	return err
}

func (d *DB) DeleteWorkflow(ctx context.Context, id int64) error {
	_, err := d.Exec(ctx, `DELETE FROM workflow WHERE id = ?`, id)
	return err
}

func (d *DB) DeleteWorkflowChecked(ctx context.Context, id int64) (bool, error) {
	res, err := d.Exec(ctx, `DELETE FROM workflow WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ==================== Message ====================

type MessageRow struct {
	ID      int64  `json:"id"`
	Channel string `json:"channel,omitempty"`
	Source  string `json:"source,omitempty"`
	MType   string `json:"mtype,omitempty"`
	Title   string `json:"title,omitempty"`
	Text    string `json:"text,omitempty"`
	Image   string `json:"image,omitempty"`
	Link    string `json:"link,omitempty"`
	UserID  string `json:"userid,omitempty"`
	RegTime string `json:"reg_time,omitempty"`
	Action  int    `json:"action"`
	Note    any    `json:"note,omitempty"`
}

func (d *DB) ListMessages(ctx context.Context, page, count int) ([]MessageRow, error) {
	if page < 1 {
		page = 1
	}
	if count <= 0 || count > 200 {
		count = 30
	}
	offset, ok := safePageOffset(page, count)
	if !ok {
		return make([]MessageRow, 0), nil
	}
	rows, err := d.Query(ctx,
		`SELECT id, COALESCE(channel,''), COALESCE(source,''), COALESCE(mtype,''), COALESCE(title,''),
		 COALESCE(text,''), COALESCE(image,''), COALESCE(link,''), COALESCE(CAST(userid AS TEXT),''), COALESCE(reg_time,''),
		 COALESCE(action,1), note FROM message ORDER BY reg_time DESC, id DESC LIMIT ? OFFSET ?`,
		count, offset,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]MessageRow, 0)
	for rows.Next() {
		var r MessageRow
		var noteRaw sql.NullString
		if err := rows.Scan(&r.ID, &r.Channel, &r.Source, &r.MType, &r.Title, &r.Text, &r.Image, &r.Link, &r.UserID, &r.RegTime, &r.Action, &noteRaw); err != nil {
			return nil, err
		}
		r.Note = decodeJSONValue(noteRaw)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListMessagesForUser 按当前用户下推 SQL 过滤（仅返回无归属系统广播或归属于当前用户的消息），防止跨用户隐私泄露与分页截断。
func (d *DB) ListMessagesForUser(ctx context.Context, username, userIDStr string, page, count int) ([]MessageRow, error) {
	if page < 1 {
		page = 1
	}
	if count <= 0 || count > 200 {
		count = 30
	}
	offset, ok := safePageOffset(page, count)
	if !ok {
		return make([]MessageRow, 0), nil
	}
	rows, err := d.Query(ctx,
		`SELECT id, COALESCE(channel,''), COALESCE(source,''), COALESCE(mtype,''), COALESCE(title,''),
		 COALESCE(text,''), COALESCE(image,''), COALESCE(link,''), COALESCE(CAST(userid AS TEXT),''), COALESCE(reg_time,''),
		 COALESCE(action,1), note FROM message
		 WHERE COALESCE(CAST(userid AS TEXT),'') = '' OR CAST(userid AS TEXT) = ? OR CAST(userid AS TEXT) = ?
		 ORDER BY reg_time DESC, id DESC LIMIT ? OFFSET ?`,
		username, userIDStr, count, offset,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]MessageRow, 0)
	for rows.Next() {
		var r MessageRow
		var noteRaw sql.NullString
		if err := rows.Scan(&r.ID, &r.Channel, &r.Source, &r.MType, &r.Title, &r.Text, &r.Image, &r.Link, &r.UserID, &r.RegTime, &r.Action, &noteRaw); err != nil {
			return nil, err
		}
		r.Note = decodeJSONValue(noteRaw)
		out = append(out, r)
	}
	return out, rows.Err()
}

// MaxMessageID 返回 message 表当前最大自增主键 ID（无记录时返回 0），用于严格单调的已读水位线计算。
func (d *DB) MaxMessageID(ctx context.Context) (int64, error) {
	var maxID int64
	if err := d.QueryRow(ctx, `SELECT COALESCE(MAX(id), 0) FROM message`).Scan(&maxID); err != nil {
		return 0, err
	}
	return maxID, nil
}

// MaxMessageIDForUser 返回指定普通用户可见消息中的最大自增主键 ID（无记录时返回 0）。
func (d *DB) MaxMessageIDForUser(ctx context.Context, username, userIDStr string) (int64, error) {
	var maxID int64
	if err := d.QueryRow(ctx,
		`SELECT COALESCE(MAX(id), 0) FROM message WHERE COALESCE(CAST(userid AS TEXT),'') = '' OR CAST(userid AS TEXT) = ? OR CAST(userid AS TEXT) = ?`,
		username, userIDStr,
	).Scan(&maxID); err != nil {
		return 0, err
	}
	return maxID, nil
}

func (d *DB) InsertMessage(ctx context.Context, m *MessageRow) error {
	if m.RegTime == "" {
		m.RegTime = time.Now().Format("2006-01-02 15:04:05")
	}
	noteEnc, _ := encodeJSONValue(m.Note)
	userIDArg, err := d.messageUserIDArg(ctx, m.UserID)
	if err != nil {
		return err
	}
	_, err = d.Exec(ctx,
		`INSERT INTO message (channel, source, mtype, title, text, image, link, userid, reg_time, action, note)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		m.Channel, m.Source, m.MType, m.Title, m.Text, m.Image, m.Link, userIDArg, m.RegTime, m.Action, noteEnc,
	)
	return err
}

// caseInsensitiveLikeOp 返回适配当前数据库方言的大小写不敏感模糊匹配操作符（PostgreSQL 用 ILIKE，SQLite 用 LIKE）。
func (d *DB) caseInsensitiveLikeOp() string {
	if d != nil && d.Dialect == DialectPostgres {
		return "ILIKE"
	}
	return "LIKE"
}

// ==================== Subscribe 补充查询 ====================

func (d *DB) DeleteSubscribeByID(ctx context.Context, id int64) error {
	_, err := d.Exec(ctx, `DELETE FROM subscribe WHERE id = ?`, id)
	return err
}

func (d *DB) DeleteSubscribeByIDChecked(ctx context.Context, id int64) (bool, error) {
	res, err := d.Exec(ctx, `DELETE FROM subscribe WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (d *DB) UpdateSubscribeState(ctx context.Context, id int64, state string) error {
	_, err := d.Exec(ctx, `UPDATE subscribe SET state = ?, last_update = ? WHERE id = ?`, state, time.Now().Format("2006-01-02 15:04:05"), id)
	return err
}

func (d *DB) UpdateSubscribeStateChecked(ctx context.Context, id int64, state string) (bool, error) {
	res, err := d.Exec(ctx, `UPDATE subscribe SET state = ?, last_update = ? WHERE id = ?`, state, time.Now().Format("2006-01-02 15:04:05"), id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ListSubscribeHistory 按媒体类型分页查询订阅历史。
func (d *DB) ListSubscribeHistory(ctx context.Context, mtype string, page, count int) ([]map[string]any, error) {
	if page < 1 {
		page = 1
	}
	if count <= 0 {
		count = 100
	}
	if count > 500 {
		count = 500
	}
	offset, ok := safePageOffset(page, count)
	if !ok {
		return make([]map[string]any, 0), nil
	}
	normType := string(domain.NormalizeMediaType(mtype))
	q := `SELECT id, name, COALESCE(year,''), COALESCE(type,''), COALESCE(tmdbid,0), COALESCE(season,0),
		COALESCE(poster,''), COALESCE(date,''), COALESCE(username,''), COALESCE(episode_group,''), COALESCE(total_episode,0)
		FROM subscribehistory`
	args := []any{}
	if normType != "" && normType != string(domain.MediaTypeUnknown) {
		q += ` WHERE type = ?`
		args = append(args, normType)
	}
	q += ` ORDER BY date DESC, id DESC LIMIT ? OFFSET ?`
	args = append(args, count, offset)
	rows, err := d.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]map[string]any, 0)
	for rows.Next() {
		var id int64
		var tmdbid, season, totalEp int
		var name, year, tp, poster, dt, uname, eg string
		if err := rows.Scan(&id, &name, &year, &tp, &tmdbid, &season, &poster, &dt, &uname, &eg, &totalEp); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"id": id, "name": name, "year": year, "type": tp, "tmdbid": tmdbid,
			"season": season, "poster": poster, "date": dt, "username": uname,
			"episode_group": eg, "total_episode": totalEp,
		})
	}
	return out, rows.Err()
}

func (d *DB) DeleteSubscribeHistory(ctx context.Context, id int64) error {
	_, err := d.Exec(ctx, `DELETE FROM subscribehistory WHERE id = ?`, id)
	return err
}

func (d *DB) DeleteSubscribeHistoryChecked(ctx context.Context, id int64) (bool, error) {
	res, err := d.Exec(ctx, `DELETE FROM subscribehistory WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// UpdateUserNameCascade 供 EmbyUserManager 改名级联迁移使用（事务内原子迁移 user/subscribe/subscribehistory/userconfig）。
func (d *DB) UpdateUserNameCascade(ctx context.Context, oldName, newName string) error {
	if strings.TrimSpace(oldName) == "" || strings.TrimSpace(newName) == "" || oldName == newName {
		return errors.New("用户名变更参数无效")
	}
	return d.WithTx(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE "user" SET name = ? WHERE name = ?`, newName, oldName); err != nil {
			return err
		}
		_, _ = tx.Exec(ctx, `UPDATE subscribe SET username = ? WHERE username = ?`, newName, oldName)
		_, _ = tx.Exec(ctx, `UPDATE subscribehistory SET username = ? WHERE username = ?`, newName, oldName)
		_, _ = tx.Exec(ctx, `UPDATE userconfig SET username = ? WHERE username = ?`, newName, oldName)
		return nil
	})
}

// ListAllUsers 列出全部用户（供插件宿主 EmbyUserManager 同步本地账号状态）。
func (d *DB) ListAllUsers(ctx context.Context) ([]User, error) {
	rows, err := d.Query(ctx, `SELECT `+userSelectCols+` FROM "user" ORDER BY id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]User, 0)
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// SetUserActive 更新指定用户的启用状态。
func (d *DB) SetUserActive(ctx context.Context, username string, active bool) error {
	_, err := d.Exec(ctx, `UPDATE "user" SET is_active = ? WHERE name = ?`, active, username)
	return err
}

// DeleteUserByName 删除指定非超管用户。
func (d *DB) DeleteUserByName(ctx context.Context, username string) error {
	_, err := d.Exec(ctx, `DELETE FROM "user" WHERE name = ? AND is_superuser = ?`, username, false)
	return err
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func asSlice(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	return []any{}
}

// Unused json guard
var _ = fmt.Sprint
var _ = json.Marshal
