// Package mediaserver 实现 Emby 4.10 / Jellyfin / Plex 媒体服务器客户端、
// Emby 30s 路径防抖批量局部刷新、Plex 最长前缀匹配精准局部刷新与
// Emby Webhook 删片二次确认（写入 emby_delete_confirm，支持 GET 未编码 +/& 兼容与 POST JSON）。
// 本包位于 L2，仅依赖 L0 internal/domain 窄接口，严禁导入其他 L2 兄弟包。
package mediaserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	ServerTypeEmby     = "emby"
	ServerTypeJellyfin = "jellyfin"
	ServerTypePlex     = "plex"
	ServerTypeUgreen   = "ugreen"

	DefaultRefreshDebounce = 3 * time.Second
)

var (
	ErrServerNotFound    = errors.New("mediaserver: 未找到指定的媒体服务器实例")
	ErrUnsupportedServer = errors.New("mediaserver: 不支持的媒体服务器类型")
	ErrInvalidItemID     = errors.New("mediaserver: 非法的媒体条目 ID")
	ErrDeleteNotPending  = errors.New("mediaserver: 该删片确认记录已处理或不存在")
)

// PathMapping 定义本地路径前缀与媒体服务器容器内路径前缀的映射规则。
type PathMapping struct {
	LocalPrefix  string `json:"local_prefix"`
	RemotePrefix string `json:"remote_prefix"`
}

// ServerConfig 定义单个媒体服务器实例配置（严禁将 APIKey/Token/Password 打印至日志）。
type ServerConfig struct {
	Name            string        `json:"name"`
	Type            string        `json:"type"` // emby | jellyfin | plex | ugreen
	Host            string        `json:"host"`
	PlayHost        string        `json:"play_host,omitempty"`
	APIKey          string        `json:"-"` // Emby/Jellyfin API Key 或 Plex Token
	Username        string        `json:"username,omitempty"`
	Password        string        `json:"-"` // 绿联影视登录密码（严禁明文外泄至日志/接口）
	Mode            string        `json:"mode,omitempty"`      // 绿联连接模式：auto | internal | media_service
	ScanMode        string        `json:"scan_mode,omitempty"` // 绿联扫描模式：1/new_and_modified | 2/supplement_missing | 3/full_override
	VerifySSL       *bool         `json:"verify_ssl,omitempty"`
	SyncLibraries   []string      `json:"sync_libraries,omitempty"`
	PathMappings    []PathMapping `json:"path_mappings,omitempty"`
	Enabled         bool          `json:"enabled"`
	RefreshDebounce time.Duration `json:"refresh_debounce,omitempty"` // 局部刷新防抖窗口，默认 3s
	RequestTimeout  time.Duration `json:"request_timeout,omitempty"`
}

// Library 描述媒体服务器的单个媒体库。
type Library struct {
	Server     string   `json:"server"`
	ServerType string   `json:"server_type"`
	ServerID   string   `json:"server_id,omitempty"`
	ID         string   `json:"id"`
	Name       string   `json:"name"`
	Type       string   `json:"type"` // 电影 | 电视剧 | 未知
	Paths      []string `json:"paths,omitempty"`
	ItemCount  int      `json:"item_count,omitempty"`
	Link       string   `json:"link,omitempty"`
}

// MediaItem 描述同步入本地 mediaserveritem 表的媒体条目（TVDBID 严格为 string 兼容 VARCHAR）。
type MediaItem struct {
	Server            string        `json:"server"`
	LibraryID         string        `json:"library"`
	ItemID            string        `json:"item_id"`
	ItemType          string        `json:"item_type"`
	Title             string        `json:"title"`
	OriginalTitle     string        `json:"original_title,omitempty"`
	Year              string        `json:"year,omitempty"`
	TMDBID            int           `json:"tmdbid,omitempty"`
	IMDBID            string        `json:"imdbid,omitempty"`
	TVDBID            string        `json:"tvdbid,omitempty"`
	Path              string        `json:"path,omitempty"`
	SeasonInfo        map[int][]int `json:"seasoninfo,omitempty"`
	Overview          string        `json:"overview,omitempty"`
	VoteAverage       float64       `json:"vote_average,omitempty"`
	PrimaryImageTag   string        `json:"primary_image_tag,omitempty"`
	BackdropImageTags []string      `json:"backdrop_image_tags,omitempty"`
	HasBackdropTags   bool          `json:"-"` // 上游显式返回 BackdropImageTags 字段（含空数组）时为 true
	SyncFingerprint   string        `json:"-"` // 仅用于增量全库同步比对，不落库序列化
}

// MediaPresence 描述单部作品在实时媒体服务器中的存在性快照。
type MediaPresence struct {
	QueriedAny     bool          // 至少成功查询了一个媒体服务器实例
	MovieExists    bool          // 电影已存在
	SeasonEpisodes map[int][]int // 剧集各季已存在集号（季号 -> 升序去重集号）
	MatchedItems   []MediaItem   // 本次实时命中的媒体条目（供回写 mediaserveritem 保持本地缓存鲜活）
	FailedServers  []string      // 本次实时查询失败/离线的媒体服务器实例名称（升序去重，供上层按实例回退本地快照）
}

// Statistic 描述媒体服务器统计数。
type Statistic struct {
	MovieCount   int `json:"movie_count"`
	TVCount      int `json:"tv_count"`
	EpisodeCount int `json:"episode_count"`
	UserCount    int `json:"user_count"`
}

// WebhookEvent 描述解析后的 Emby / Jellyfin / Plex Webhook 统一事件。
type WebhookEvent struct {
	Channel    string         `json:"channel"` // emby | jellyfin | plex
	ServerName string         `json:"server_name,omitempty"`
	Event      string         `json:"event"`
	ItemID     string         `json:"item_id,omitempty"`
	ItemName   string         `json:"item_name,omitempty"`
	ItemType   string         `json:"item_type,omitempty"` // MOV | TV | AUD
	MediaType  string         `json:"media_type,omitempty"`
	ItemPath   string         `json:"item_path,omitempty"`
	TMDBID     string         `json:"tmdb_id,omitempty"`
	SeriesID   string         `json:"series_id,omitempty"`
	SeasonID   string         `json:"season_id,omitempty"`
	EpisodeID  string         `json:"episode_id,omitempty"`
	UserName   string         `json:"user_name,omitempty"`
	Client     string         `json:"client,omitempty"`
	DeviceName string         `json:"device_name,omitempty"`
	IP         string         `json:"ip,omitempty"`
	Percentage float64        `json:"percentage,omitempty"`
	Raw        map[string]any `json:"raw,omitempty"`
}

// PersistFailedErrorPrefix 标记“删片已成功但终态 executed 落库失败”的持久化保护前缀（BUG-242）。
const PersistFailedErrorPrefix = "[persist_failed]"

// DeleteConfirmRecord 对应数据库 emby_delete_confirm 表。
type DeleteConfirmRecord struct {
	ID          int64      `json:"id"`
	ServerName  string     `json:"server_name"`
	ItemID      string     `json:"item_id"`
	ItemName    string     `json:"item_name"`
	ItemPath    string     `json:"item_path"`
	CloudPath   string     `json:"cloud_path,omitempty"`
	StrmPath    string     `json:"strm_path,omitempty"`
	EventRaw    string     `json:"event_raw,omitempty"`
	Status      string     `json:"status"` // pending | executing | executed | rejected
	TGMsgID     string     `json:"tg_msg_id,omitempty"`
	ExecutingAt *time.Time `json:"executing_at,omitempty"`
	LastError   string     `json:"last_error,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
}

// DeleteConfirmStore 窄存储接口：由 L4 装配 internal/db 的 emby_delete_confirm 表操作。
type DeleteConfirmStore interface {
	Create(ctx context.Context, rec *DeleteConfirmRecord) (int64, error)
	GetByID(ctx context.Context, id int64) (*DeleteConfirmRecord, error)
	ListPending(ctx context.Context) ([]DeleteConfirmRecord, error)
	UpdateStatus(ctx context.Context, id int64, status string, tgMsgID string) error
}

// DeleteConfirmErrorStore 可选扩展接口：支持持久化记录最近一次同步删除失败摘要或 [persist_failed] 保护标记。
type DeleteConfirmErrorStore interface {
	UpdateLastError(ctx context.Context, id int64, lastError string) error
}

// DeleteConfirmClaimer 可选扩展接口：支持原子 CAS 将 pending 记录占位为 executing/rejected，杜绝并发重复审批。
type DeleteConfirmClaimer interface {
	ClaimPending(ctx context.Context, id int64, toStatus string) (*DeleteConfirmRecord, error)
}

// DeleteConfirmRecoveryStore 可选扩展接口：支持启动期全量自愈与运行期超期僵尸 executing 记录复位回 pending。
type DeleteConfirmRecoveryStore interface {
	ResetAllExecuting(ctx context.Context) (int64, error)
	ResetStaleExecuting(ctx context.Context, olderThan time.Time, excludeIDs []int64) (int64, error)
}

// MemoryDeleteConfirmStore 是线程安全的内存 DeleteConfirmStore，供单测或无 DB 场景使用。
type MemoryDeleteConfirmStore struct {
	mu      sync.RWMutex
	nextID  int64
	records map[int64]*DeleteConfirmRecord
}

func NewMemoryDeleteConfirmStore() *MemoryDeleteConfirmStore {
	return &MemoryDeleteConfirmStore{records: make(map[int64]*DeleteConfirmRecord)}
}

func (s *MemoryDeleteConfirmStore) Create(_ context.Context, rec *DeleteConfirmRecord) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	cp := *rec
	cp.ID = s.nextID
	if cp.Status == "" {
		cp.Status = "pending"
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now()
	}
	s.records[cp.ID] = &cp
	rec.ID = cp.ID
	return cp.ID, nil
}

func (s *MemoryDeleteConfirmStore) GetByID(_ context.Context, id int64) (*DeleteConfirmRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r := s.records[id]
	if r == nil {
		return nil, nil
	}
	cp := *r
	return &cp, nil
}

func (s *MemoryDeleteConfirmStore) ListPending(_ context.Context) ([]DeleteConfirmRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []DeleteConfirmRecord
	for _, r := range s.records {
		if r.Status == "pending" {
			out = append(out, *r)
		}
	}
	return out, nil
}

func (s *MemoryDeleteConfirmStore) ClaimPending(_ context.Context, id int64, toStatus string) (*DeleteConfirmRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.records[id]
	if r == nil || r.Status != "pending" {
		return nil, ErrDeleteNotPending
	}
	r.Status = toStatus
	if toStatus == "executing" {
		now := time.Now().UTC()
		r.ExecutingAt = &now
		r.LastError = ""
	}
	cp := *r
	return &cp, nil
}

func (s *MemoryDeleteConfirmStore) UpdateStatus(_ context.Context, id int64, status, tgMsgID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.records[id]
	if r == nil {
		return ErrDeleteNotPending
	}
	if (status == "executing" || status == "rejected") && r.Status != "pending" {
		return ErrDeleteNotPending
	}
	if status != "" {
		r.Status = status
		if status == "executing" {
			now := time.Now().UTC()
			r.ExecutingAt = &now
			r.LastError = ""
		} else if status == "executed" || status == "rejected" {
			r.LastError = ""
		}
	}
	if tgMsgID != "" {
		r.TGMsgID = tgMsgID
	}
	return nil
}

func (s *MemoryDeleteConfirmStore) UpdateLastError(_ context.Context, id int64, lastError string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.records[id]
	if r == nil {
		return nil
	}
	r.LastError = strings.TrimSpace(lastError)
	return nil
}

func (s *MemoryDeleteConfirmStore) ResetAllExecuting(_ context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int64
	for _, r := range s.records {
		if r.Status == "executing" && !strings.HasPrefix(strings.TrimSpace(r.LastError), PersistFailedErrorPrefix) {
			r.Status = "pending"
			count++
		}
	}
	return count, nil
}

func (s *MemoryDeleteConfirmStore) ResetStaleExecuting(_ context.Context, olderThan time.Time, excludeIDs []int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	exclude := make(map[int64]bool, len(excludeIDs))
	for _, id := range excludeIDs {
		exclude[id] = true
	}
	cutoff := olderThan.UTC()
	var count int64
	for _, r := range s.records {
		if r.Status != "executing" || exclude[r.ID] {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(r.LastError), PersistFailedErrorPrefix) {
			continue
		}
		refTime := r.CreatedAt
		if r.ExecutingAt != nil && !r.ExecutingAt.IsZero() {
			refTime = *r.ExecutingAt
		}
		if !cutoff.IsZero() && !refTime.IsZero() && !refTime.UTC().Before(cutoff) {
			continue
		}
		r.Status = "pending"
		count++
	}
	return count, nil
}

// ServerClient 定义单实例媒体服务器统一内部接口。
type ServerClient interface {
	Config() ServerConfig
	TestConnection(ctx context.Context) error
	GetLibraries(ctx context.Context) ([]Library, error)
	GetItemMeta(ctx context.Context, itemID string) (*domain.MediaServerItemMeta, error)
	GetNextEpisodes(ctx context.Context, itemID string, count int) ([]domain.MediaServerItemMeta, error)
	ListUsers(ctx context.Context) ([]domain.MediaServerUser, error)
	RefreshByPaths(ctx context.Context, paths []string) error
	RefreshRoot(ctx context.Context) error
}

// MediaPresenceFinder 定义媒体服务器实时查重能力（Emby / Jellyfin / Plex 统一实现）。
type MediaPresenceFinder interface {
	FindMediaPresence(ctx context.Context, mtype domain.MediaType, tmdbID int, imdbID, title, year string) (MediaPresence, error)
}

// MediaLibrarySyncer 定义媒体服务器全库条目与剧集季集拉取能力（Emby / Jellyfin / Plex 统一实现）。
type MediaLibrarySyncer interface {
	ListAllMediaItemsWithSeasons(ctx context.Context) ([]MediaItem, error)
}

// MediaSeriesSnapshot 描述本地已缓存的剧集季集与变更指纹快照，供增量同步跳过未变化剧集的 Episodes 请求。
type MediaSeriesSnapshot struct {
	Fingerprint string
	SeasonInfo  map[int][]int
}

// IncrementalMediaLibrarySyncer 支持基于已知快照增量同步全库条目，未变化剧集直接复用本地 SeasonInfo。
type IncrementalMediaLibrarySyncer interface {
	ListAllMediaItemsIncremental(ctx context.Context, knownSeries map[string]MediaSeriesSnapshot, forceFullReconcile bool) ([]MediaItem, error)
}

// MediaStatisticProvider 定义媒体服务器轻量实时统计拉取能力（Emby / Jellyfin 等实现）。
type MediaStatisticProvider interface {
	GetStatistic(ctx context.Context) (Statistic, error)
}

var (
	safeItemIDRe   = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	safeImageTagRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	ErrInvalidImageTag = errors.New("mediaserver: 非法的图片标签")
)

// SanitizeItemID 校验单段媒体服条目 ID，阻断路径穿越与查询参数注入。
func SanitizeItemID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 128 || s == "." || s == ".." || strings.Contains(s, "..") || !safeItemIDRe.MatchString(s) {
		return "", ErrInvalidItemID
	}
	return url.PathEscape(s), nil
}

// SanitizeImageTag 校验媒体服图片 tag 参数，阻断路径穿越与查询参数注入；空串视为未传 tag。
func SanitizeImageTag(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if len(s) > 128 || s == "." || s == ".." || strings.Contains(s, "..") || !safeImageTagRe.MatchString(s) {
		return "", ErrInvalidImageTag
	}
	return s, nil
}

const (
	maxMediaItemNoteOverviewRunes = 500
	maxMediaItemNoteBackdropTags  = 2
)

// BuildMediaItemNoteJSON 将 MediaItem 的轻量元数据（裁剪后简介、评分与图片标签）序列化为紧凑 JSON，
// 供 mediaserveritem.note 持久化，兼顾查询体验与低存储膨胀；无任何有效字段时返回空串。
func BuildMediaItemNoteJSON(item MediaItem) string {
	note := make(map[string]any, 4)
	if ov := trimMediaItemOverview(item.Overview, maxMediaItemNoteOverviewRunes); ov != "" {
		note["overview"] = ov
	}
	if item.VoteAverage > 0 {
		note["vote_average"] = item.VoteAverage
	}
	if tag, err := SanitizeImageTag(item.PrimaryImageTag); err == nil && tag != "" {
		note["primary_image_tag"] = tag
	}
	if item.HasBackdropTags || len(item.BackdropImageTags) > 0 {
		cleanTags := make([]string, 0, min(len(item.BackdropImageTags), maxMediaItemNoteBackdropTags))
		for _, rawTag := range item.BackdropImageTags {
			if len(cleanTags) >= maxMediaItemNoteBackdropTags {
				break
			}
			if tag, err := SanitizeImageTag(rawTag); err == nil && tag != "" {
				cleanTags = append(cleanTags, tag)
			}
		}
		if len(cleanTags) > 0 || item.HasBackdropTags {
			note["backdrop_image_tags"] = cleanTags
		}
	}
	if len(note) == 0 {
		return ""
	}
	raw, err := json.Marshal(note)
	if err != nil {
		return ""
	}
	return string(raw)
}

func trimMediaItemOverview(raw string, maxRunes int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	trimmed = strings.Join(strings.Fields(trimmed), " ")
	if maxRunes <= 0 {
		return trimmed
	}
	runes := []rune(trimmed)
	if len(runes) <= maxRunes {
		return trimmed
	}
	return strings.TrimSpace(string(runes[:maxRunes]))
}

var sensitiveQueryKeys = map[string]bool{
	"api_key": true, "apikey": true, "x-plex-token": true, "x-emby-token": true,
	"accesstoken": true, "access_token": true, "token": true,
}

// StripURLCredentials 剥离媒体服务器 URL 中的凭据查询参数，严禁外泄至日志或前端。
func StripURLCredentials(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.RawQuery == "" {
		return raw
	}
	q := u.Query()
	for k := range q {
		if sensitiveQueryKeys[strings.ToLower(k)] {
			q.Del(k)
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func standardizeBaseURL(host string) string {
	h := strings.TrimSpace(host)
	if h == "" {
		return ""
	}
	if !strings.HasPrefix(h, "http://") && !strings.HasPrefix(h, "https://") {
		h = "http://" + h
	}
	return strings.TrimRight(h, "/")
}

// MapLocalPathToServer 按最长前缀匹配将本机路径转换为指定媒体服务器容器内可见路径。
// 未命中任何映射规则或 mappings 为空时，原样返回 localPath。
func MapLocalPathToServer(localPath string, mappings []PathMapping) string {
	trimmed := strings.TrimSpace(localPath)
	if trimmed == "" || len(mappings) == 0 {
		return localPath
	}
	normTarget := normalizeMappingPath(trimmed)
	var (
		bestLocal  string
		bestRemote string
	)
	for _, mp := range mappings {
		lp := normalizeMappingPath(mp.LocalPrefix)
		rp := normalizeMappingPath(mp.RemotePrefix)
		if lp == "" || rp == "" {
			continue
		}
		matched := false
		if lp == "/" {
			matched = strings.HasPrefix(normTarget, "/")
		} else if normTarget == lp || strings.HasPrefix(normTarget, lp+"/") {
			matched = true
		}
		if matched && len(lp) > len(bestLocal) {
			bestLocal = lp
			bestRemote = rp
		}
	}
	if bestLocal == "" {
		return localPath
	}
	if normTarget == bestLocal {
		return bestRemote
	}
	var suffix string
	if bestLocal == "/" {
		suffix = strings.TrimPrefix(normTarget, "/")
	} else {
		suffix = strings.TrimPrefix(normTarget, bestLocal+"/")
	}
	if bestRemote == "/" {
		return "/" + suffix
	}
	return bestRemote + "/" + suffix
}

func normalizeMappingPath(p string) string {
	s := strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if s == "" {
		return ""
	}
	cleaned := path.Clean(s)
	if cleaned != "/" {
		cleaned = strings.TrimSuffix(cleaned, "/")
	}
	return cleaned
}

// isSyncAllLibraries 判断 SyncLibraries 配置是否等价于「不限制分库（同步全部）」：
// 空列表或包含通配符 "all" / "*"（大小写不敏感）时返回 true。
func isSyncAllLibraries(syncLibraries []string) bool {
	if len(syncLibraries) == 0 {
		return true
	}
	hasValid := false
	for _, raw := range syncLibraries {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		if strings.EqualFold(t, "all") || t == "*" {
			return true
		}
		hasValid = true
	}
	return !hasValid
}

// lookupProviderID 大小写不敏感地从 ProviderIds 映射中提取外部 ID（如 Tmdb/Imdb/Tvdb）。
func lookupProviderID(ids map[string]string, want string) string {
	if len(ids) == 0 || want == "" {
		return ""
	}
	if v, ok := ids[want]; ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	for k, v := range ids {
		if strings.EqualFold(strings.TrimSpace(k), want) {
			if tv := strings.TrimSpace(v); tv != "" {
				return tv
			}
		}
	}
	return ""
}

// lookupProviderIDAny 大小写不敏感地从 map[string]any（如 Webhook JSON）提取外部 ID。
func lookupProviderIDAny(ids map[string]any, want string) string {
	if len(ids) == 0 || want == "" {
		return ""
	}
	if v, ok := ids[want]; ok && v != nil {
		if s := strings.TrimSpace(fmt.Sprint(v)); s != "" {
			return s
		}
	}
	for k, v := range ids {
		if strings.EqualFold(strings.TrimSpace(k), want) && v != nil {
			if s := strings.TrimSpace(fmt.Sprint(v)); s != "" {
				return s
			}
		}
	}
	return ""
}
