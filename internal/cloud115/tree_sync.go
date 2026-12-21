package cloud115

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var errTreeStorePersist = errors.New("cloud115: tree store persistence failed")

// TreeChangeKind 描述目录树增量事件类型。
type TreeChangeKind string

const (
	TreeChangeAdd    TreeChangeKind = "add"
	TreeChangeMove   TreeChangeKind = "move"
	TreeChangeRename TreeChangeKind = "rename"
	TreeChangeDelete TreeChangeKind = "delete"
)

// TreeChangeEvent 描述一次目录树变更（由 LifeEvent 游标或 OpenAPI 低频巡检产生）。
type TreeChangeEvent struct {
	Kind         TreeChangeKind `json:"kind"`
	StorageSlug  string         `json:"storage_slug"`
	RemoteFileID string         `json:"remote_file_id"`
	ParentCID    string         `json:"parent_cid,omitempty"`
	PickCode     string         `json:"pick_code,omitempty"`
	CloudPath    string         `json:"cloud_path"`
	OldCloudPath string         `json:"old_cloud_path,omitempty"`
	FileSize     int64          `json:"file_size,omitempty"`
	SHA1         string         `json:"sha1,omitempty"`
	IsDir        bool           `json:"is_dir"`
	EventTime    int64          `json:"event_time"`
}

// SyncResult 返回一次目录树同步的模式与变更统计。
type SyncResult struct {
	Mode      string            `json:"mode"` // cold_start | life_event | openapi_poll | cid_heal
	Cursor    int64             `json:"cursor"`
	HealedCID []string          `json:"healed_cids,omitempty"`
	Changes   []TreeChangeEvent `json:"changes,omitempty"`
}

// TreeSynchronizer 实现计划 7.1 三层同步目录树：
// 1. 冷启动建树（P2 限速 BFS 分页写 cloud_file_cache）；
// 2. 日常增量双模自适应：Cookie 通道优先拉取 LifeEvent 游标，仅 OpenAPI 自动优雅降级为指定监控目录 P2 低频巡检；
// 3. 游标断层或父路径缺失时仅按受影响单 cid 局部回查自愈，绝不触发全盘扫盘风暴。
type TreeSynchronizer struct {
	mu              sync.RWMutex
	client          *Client
	watchRoots      []WatchRoot // OpenAPI 降级模式下巡检的指定监控根目录
	maxCursorGapSec int64       // 超过该断层秒数视为游标断层并做受影响 cid 局部自愈
	logger          *slog.Logger
	nowFunc         func() time.Time

	seenMu               sync.Mutex
	seenCursorTS         int64
	seenEventIDs         map[string]struct{}
	pendingTruncated     bool
	pendingCursor        int64
	pendingOffset        int
	pendingDateFilter    string
	pendingCapturedMaxTS int64
	pendingEvents        []lifeEventItem
}

const maxPendingLifeEvents = 10000

func (s *TreeSynchronizer) nowTime() time.Time {
	if s != nil && s.nowFunc != nil {
		return s.nowFunc()
	}
	return time.Now()
}

// resolveWatchRootCID 严格解析监控目录的真实 CID（Fail-Closed）：
// 仅当目标路径明确为网盘根目录 "/" 时才允许使用 "0"；任何子目录缺失 CID 或解析失败一律报错中止，
// 严禁静默回退 "0" 导致根目录内容覆写子目录前缀污染 cloud_file_cache 与 STRM。
func (s *TreeSynchronizer) resolveWatchRootCID(ctx context.Context, root WatchRoot) (string, string, error) {
	normDir := normalizeCloudPath(root.CloudPath, true)
	cid := strings.TrimSpace(root.CID)
	if cid == "0" && normDir != "/" {
		err := fmt.Errorf("115 目录同步拒绝将根目录 CID(0) 映射到子目录(%s)", normDir)
		if logger := s.activeLogger(); logger != nil {
			logger.ErrorContext(ctx, "115 WatchRoot 配置非法：子目录禁止使用根目录 CID 0", "cloud_path", normDir, "cid", cid)
		}
		return "", normDir, err
	}
	if cid != "" {
		return cid, normDir, nil
	}
	if normDir == "/" {
		return "0", "/", nil
	}
	item, err := s.client.GetItemStrict(ctx, normDir)
	if err != nil {
		if logger := s.activeLogger(); logger != nil {
			logger.WarnContext(ctx, "115 解析监控目录 CID 失败，已按 Fail-Closed 中止同步（拒绝回退根目录 0）",
				"cloud_path", normDir, "error", err.Error())
		}
		return "", normDir, fmt.Errorf("解析 115 目录(%s) CID 失败: %w", normDir, err)
	}
	if item == nil || strings.TrimSpace(item.FileID) == "" || strings.TrimSpace(item.FileID) == "0" {
		if logger := s.activeLogger(); logger != nil {
			logger.WarnContext(ctx, "115 解析监控目录返回空或根目录 CID，已按 Fail-Closed 中止同步",
				"cloud_path", normDir)
		}
		return "", normDir, fmt.Errorf("解析 115 目录(%s) CID 失败: 返回空或无效 CID", normDir)
	}
	return strings.TrimSpace(item.FileID), normDir, nil
}

// SetWatchRoots 线程安全更新监控同步的 115 云端根目录列表（供 OpenAPI 降级巡检及热重载使用）。
func (s *TreeSynchronizer) SetWatchRoots(roots []WatchRoot) {
	if s == nil {
		return
	}
	cp := make([]WatchRoot, len(roots))
	copy(cp, roots)
	s.mu.Lock()
	s.watchRoots = cp
	s.mu.Unlock()
}

// WatchRoots 返回当前生效的监控根目录快照。
func (s *TreeSynchronizer) WatchRoots() []WatchRoot {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := make([]WatchRoot, len(s.watchRoots))
	copy(cp, s.watchRoots)
	return cp
}

// SetLogger 注入 115 目录树同步日志记录器。
func (s *TreeSynchronizer) SetLogger(l *slog.Logger) {
	if s != nil {
		s.logger = l
	}
}

func (s *TreeSynchronizer) activeLogger() *slog.Logger {
	if s == nil {
		return nil
	}
	if s.logger != nil {
		return s.logger
	}
	if s.client != nil {
		return s.client.Logger()
	}
	return nil
}

// WatchRoot 指定监控同步的云端目录。
type WatchRoot struct {
	CID       string `json:"cid"`
	CloudPath string `json:"cloud_path"`
}

func NewTreeSynchronizer(client *Client, watchRoots []WatchRoot) *TreeSynchronizer {
	return &TreeSynchronizer{
		client:          client,
		watchRoots:      watchRoots,
		maxCursorGapSec: 7 * 24 * 3600,
	}
}

// ColdStartBuild Layer 1：冷启动 P2 限速 BFS 遍历指定根路径建立 cloud_file_cache 基准。
func (s *TreeSynchronizer) ColdStartBuild(ctx context.Context, rootCID, rootPath string) (*SyncResult, error) {
	startAt := time.Now()
	logger := s.activeLogger()
	if rootCID == "" {
		rootCID = "0"
	}
	normRoot := normalizeCloudPath(rootPath, true)
	store := s.client.treeStore
	slug := s.client.cfg.StorageSlug

	if err := store.UpsertNode(ctx, CloudTreeNode{
		StorageSlug:  slug,
		RemoteFileID: rootCID,
		ParentCID:    "",
		CloudPath:    normRoot,
		IsDir:        true,
		UpdatedAt:    time.Now(),
	}); err != nil {
		return nil, fmt.Errorf("%w: 写入冷启动根目录节点失败: %w", errTreeStorePersist, err)
	}

	type queueItem struct {
		cid  string
		path string
	}
	queue := []queueItem{{cid: rootCID, path: normRoot}}
	var changes []TreeChangeEvent
	pendingNodes := make([]CloudTreeNode, 0, 512)
	flushNodes := func() error {
		if len(pendingNodes) == 0 {
			return nil
		}
		if err := upsertCloudTreeNodesBatch(ctx, store, pendingNodes); err != nil {
			return err
		}
		pendingNodes = pendingNodes[:0]
		return nil
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		children, err := s.client.ListDir(ctx, domain.QoSP2Backfill, cur.cid, cur.path)
		if err != nil {
			return nil, err
		}
		now := time.Now()
		for _, ch := range children {
			pendingNodes = append(pendingNodes, CloudTreeNode{
				StorageSlug:  slug,
				RemoteFileID: ch.FileID,
				ParentCID:    cur.cid,
				PickCode:     ch.PickCode,
				CloudPath:    ch.Path,
				SHA1:         ch.SHA1,
				FileSize:     ch.Size,
				IsDir:        ch.IsDir,
				UpdatedAt:    now,
			})
			if len(pendingNodes) >= 500 {
				if err := flushNodes(); err != nil {
					return nil, err
				}
			}
			changes = append(changes, TreeChangeEvent{
				Kind:         TreeChangeAdd,
				StorageSlug:  slug,
				RemoteFileID: ch.FileID,
				ParentCID:    cur.cid,
				PickCode:     ch.PickCode,
				CloudPath:    ch.Path,
				FileSize:     ch.Size,
				SHA1:         ch.SHA1,
				IsDir:        ch.IsDir,
				EventTime:    ch.ModifyTime,
			})
			if ch.IsDir {
				queue = append(queue, queueItem{cid: ch.FileID, path: ch.Path})
			}
		}
	}
	if err := flushNodes(); err != nil {
		return nil, err
	}

	nowCursor := time.Now().Unix()
	if err := store.SetCursor(ctx, slug, nowCursor); err != nil {
		return nil, fmt.Errorf("%w: 写入冷启动同步游标失败: %w", errTreeStorePersist, err)
	}
	if logger != nil {
		logger.InfoContext(ctx, fmt.Sprintf("115 目录树冷启动建树完成：共扫描 %d 项", len(changes)),
			"mode", "cold_start", "root", normRoot, "count", len(changes), "cursor", nowCursor,
			"span_ms", time.Since(startAt).Milliseconds())
	}
	return &SyncResult{
		Mode:    "cold_start",
		Cursor:  nowCursor,
		Changes: changes,
	}, nil
}

// SyncIncremental Layer 2：双模自适应增量同步。
// - 有健康 Cookie 通道 → 走 LifeEvent 游标增量同步；
// - Cookie 确定性认证失效且处于退避窗口内：有 OpenAPI 则静默降级巡检，无 OpenAPI 则记 DEBUG 安静跳过；
// - 纯 OpenAPI（无 Cookie 通道）→ 自动优雅降级为指定监控目录 P2 低频巡检。
func (s *TreeSynchronizer) SyncIncremental(ctx context.Context) (*SyncResult, error) {
	return s.syncIncremental(ctx, false)
}

// SyncIncrementalForce 绕过 Cookie 认证失效退避窗口执行显式探活同步（供用户手动点击「立即同步 / 手动执行」使用）。
func (s *TreeSynchronizer) SyncIncrementalForce(ctx context.Context) (*SyncResult, error) {
	return s.syncIncremental(ctx, true)
}

func (s *TreeSynchronizer) syncIncremental(ctx context.Context, force bool) (*SyncResult, error) {
	startAt := time.Now()
	logger := s.activeLogger()
	if s.client.HasCookieChannel() {
		if !force && s.client.IsCookieAuthInBackoff() {
			if !s.client.HasOpenAPIChannel() {
				if logger != nil {
					logger.DebugContext(ctx, "115 LifeEvent 目录树增量同步因 Cookie 会话已过期处于退避窗口而跳过",
						"mode", "life_event", "reason", "cookie_auth_expired_backoff")
				}
				return nil, ErrCookieAuthExpired
			}
			if logger != nil {
				logger.DebugContext(ctx, "115 Cookie 会话已过期处于退避窗口，跳过 LifeEvent 直接走 OpenAPI 监控目录巡检",
					"mode", "openapi_poll", "reason", "cookie_auth_expired_fallback")
			}
		} else {
			var (
				ck *CookieCredential
				ok bool
			)
			if force || s.client.IsCookieAuthExpired() {
				ck, ok = s.client.pickCookieAllowExpired()
			} else {
				ck, ok = s.client.pickCookieHealthy()
			}
			if ok {
				res, err := s.syncViaLifeEvent(ctx, ck)
				if err == nil {
					s.client.RecordCookieAuthSuccess()
					s.publishEvents(ctx, res.Changes)
					s.logSyncOutcome(ctx, logger, res, time.Since(startAt).Milliseconds())
					return res, nil
				}
				// 确定性 Cookie 认证失效（如 errno=990001）：首次转入失效态记 1 条 WARN 并进入长退避，后续静默跳过不刷 WARN
				var authErr *cookieAuthExpiredError
				if errors.As(err, &authErr) {
					firstTransition := s.client.RecordCookieAuthExpired(ctx, authErr.Code, authErr.Message)
					if !s.client.HasOpenAPIChannel() {
						if logger != nil {
							if firstTransition {
								logger.WarnContext(ctx, "115 Cookie 会话已失效，已暂停自动 LifeEvent 轮询并进入退避，请重新登录 115 Cookie",
									"mode", "life_event", "reason", "cookie_auth_expired",
									"backoff_sec", int(s.client.cookieAuthBackoffDuration().Seconds()),
									"span_ms", time.Since(startAt).Milliseconds(), "error", err.Error())
							} else {
								logger.DebugContext(ctx, "115 Cookie 探活仍返回登录失效，继续维持退避窗口",
									"mode", "life_event", "reason", "cookie_auth_expired_backoff",
									"span_ms", time.Since(startAt).Milliseconds(), "error", err.Error())
							}
						}
						return nil, err
					}
					if logger != nil {
						if firstTransition {
							logger.WarnContext(ctx, "115 Cookie 会话已失效，LifeEvent 暂停并自动降级为 OpenAPI 监控目录巡检",
								"mode", "openapi_poll", "reason", "cookie_auth_expired_fallback", "error", err.Error())
						} else {
							logger.DebugContext(ctx, "115 Cookie 探活仍失效，继续降级为 OpenAPI 监控目录巡检",
								"mode", "openapi_poll", "reason", "cookie_auth_expired_fallback", "error", err.Error())
						}
					}
				} else {
					// 若为风控冻结或本地缓存持久化失败直接返回，否则若存在 OpenAPI 则降级巡检
					if !s.client.HasOpenAPIChannel() || errorsIsGuard(err) || errors.Is(err, errTreeStorePersist) {
						if logger != nil {
							if errorsIsGuard(err) {
								logger.DebugContext(ctx, "115 目录树增量同步因 CloudGuard 冷却暂停", "mode", "life_event", "reason", "guard_frozen")
							} else {
								logger.WarnContext(ctx, "115 LifeEvent 目录树增量同步失败",
									"mode", "life_event", "span_ms", time.Since(startAt).Milliseconds(), "error", err.Error())
							}
						}
						return nil, err
					}
					if logger != nil {
						logger.WarnContext(ctx, "115 LifeEvent 增量同步失败，自动降级为 OpenAPI 监控目录巡检",
							"mode", "openapi_poll", "reason", "life_event_fallback", "error", err.Error())
					}
				}
			}
		}
	}
	res, err := s.syncViaOpenAPIPoll(ctx)
	if err != nil {
		if logger != nil {
			if errorsIsGuard(err) {
				logger.DebugContext(ctx, "115 OpenAPI 目录树巡检因 CloudGuard 冷却暂停", "mode", "openapi_poll", "reason", "guard_frozen")
			} else {
				logger.WarnContext(ctx, "115 OpenAPI 目录树巡检失败",
					"mode", "openapi_poll", "span_ms", time.Since(startAt).Milliseconds(), "error", err.Error())
			}
		}
		return nil, err
	}
	s.publishEvents(ctx, res.Changes)
	s.logSyncOutcome(ctx, logger, res, time.Since(startAt).Milliseconds())
	return res, nil
}

func (s *TreeSynchronizer) logSyncOutcome(ctx context.Context, logger *slog.Logger, res *SyncResult, elapsedMs int64) {
	if logger == nil || res == nil {
		return
	}
	if len(res.Changes) > 0 || len(res.HealedCID) > 0 {
		logger.InfoContext(ctx, fmt.Sprintf("115 目录树增量同步完成（%s）：变更 %d 项，局部自愈 %d 个目录", res.Mode, len(res.Changes), len(res.HealedCID)),
			"mode", res.Mode,
			"count", len(res.Changes),
			"healed", len(res.HealedCID),
			"cursor", res.Cursor,
			"span_ms", elapsedMs,
		)
		return
	}
	logger.DebugContext(ctx, fmt.Sprintf("115 目录树增量同步无变更（%s）", res.Mode),
		"mode", res.Mode, "count", 0, "cursor", res.Cursor, "span_ms", elapsedMs)
}

func errorsIsGuard(err error) bool {
	return err == ErrCloudGuardFrozen || err == ErrCloudGuardTripped
}

// 115 生活事件（/behavior/detail）真实操作类型码，对齐 115 服务端协议与 p115client。
const (
	lifeTypeUploadImage  = 1  // upload_image_file: 上传图片
	lifeTypeUploadFile   = 2  // upload_file: 上传文件或目录
	lifeTypeStarImage    = 3  // star_image: 图片星标（非目录树变更，忽略）
	lifeTypeStarFile     = 4  // star_file: 文件星标（非目录树变更，忽略）
	lifeTypeMoveImage    = 5  // move_image_file: 移动图片
	lifeTypeMoveFile     = 6  // move_file: 移动文件或目录
	lifeTypeBrowseImage  = 7  // browse_image: 浏览图片（非目录树变更，忽略）
	lifeTypeBrowseVideo  = 8  // browse_video: 浏览视频（非目录树变更，忽略）
	lifeTypeBrowseAudio  = 9  // browse_audio: 浏览音频（非目录树变更，忽略）
	lifeTypeBrowseDoc    = 10 // browse_document: 浏览文档（非目录树变更，忽略）
	lifeTypeReceiveFiles = 14 // receive_files: 接收文件（分享转存等）
	lifeTypeNewFolder    = 17 // new_folder: 新增目录
	lifeTypeCopyFolder   = 18 // copy_folder: 复制目录
	lifeTypeFolderLabel  = 19 // folder_label: 目录标签（非目录树变更，忽略）
	lifeTypeFolderRename = 20 // folder_rename: 目录改名
	lifeTypeDeleteFile   = 22 // delete_file: 删除文件或目录
	lifeTypeCopyFile     = 23 // copy_file: 复制文件
	lifeTypeFileRename   = 24 // file_rename: 文件改名

	lifeEventFirstPageSize = 64
	lifeEventNextPageSize  = 200
	lifeEventMaxPages      = 10
)

var cloud115CST = time.FixedZone("CST", 8*3600)

func isIgnoredLifeEventType(t int) bool {
	switch t {
	case lifeTypeStarImage, lifeTypeStarFile,
		lifeTypeBrowseImage, lifeTypeBrowseVideo, lifeTypeBrowseAudio, lifeTypeBrowseDoc,
		lifeTypeFolderLabel:
		return true
	default:
		return false
	}
}

type lifeEventItem struct {
	ID         flexString `json:"id"`
	Type       int        `json:"type"`
	FileID     flexString `json:"file_id"`
	ParentID   flexString `json:"parent_id"`
	FileName   string     `json:"file_name"`
	PickCode   string     `json:"pick_code"`
	SHA1       string     `json:"sha1"`
	FileSize   any        `json:"file_size"`
	IsDir      int        `json:"file_category"` // 0=dir, 1=file
	UpdateTime int64      `json:"update_time"`
}

type lifeBehaviorDetailResp struct {
	State   bool   `json:"state"`
	Code    any    `json:"code"`
	Errno   any    `json:"errno"`
	ErrNo   any    `json:"errNo"`
	Error   string `json:"error"`
	Message string `json:"message"`
	Data    struct {
		Count    int             `json:"count"`
		NextPage bool            `json:"next_page"`
		List     []lifeEventItem `json:"list"`
	} `json:"data"`
}

func (r *lifeBehaviorDetailResp) errorCode() string {
	for _, v := range []any{r.Errno, r.ErrNo, r.Code} {
		if v == nil {
			continue
		}
		s := strings.TrimSpace(fmt.Sprintf("%v", v))
		if s != "" && s != "0" && s != "<nil>" {
			return s
		}
	}
	return "0"
}

func (r *lifeBehaviorDetailResp) errorMessage() string {
	if msg := strings.TrimSpace(r.Error); msg != "" {
		return msg
	}
	if msg := strings.TrimSpace(r.Message); msg != "" {
		return msg
	}
	return "接口未返回成功状态"
}

func (s *TreeSynchronizer) fetchBehaviorDetailPage(ctx context.Context, ck *CookieCredential, offset, limit int, dateStr string) (*lifeBehaviorDetailResp, error) {
	doFetch := func(endpoint string) (*lifeBehaviorDetailResp, int, error) {
		q := url.Values{}
		q.Set("limit", strconv.Itoa(limit))
		q.Set("offset", strconv.Itoa(offset))
		if dateStr != "" {
			q.Set("date", dateStr)
		}
		u := endpoint + "?" + q.Encode()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, 0, err
		}
		ua := strings.TrimSpace(ck.UserAgent)
		if ua == "" {
			ua = DefaultOpenAPIUA
		}
		req.Header.Set("Cookie", ck.Cookie)
		req.Header.Set("User-Agent", ua)

		resp, err := s.client.httpClient.Do(req)
		if err != nil {
			return nil, 0, err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			s.client.qos.CoolChannel("cookie:"+ck.ID, s.client.cfg.GuardCooldown)
			return nil, resp.StatusCode, ErrCloudGuardTripped
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		if err != nil {
			return nil, resp.StatusCode, err
		}
		var parsed lifeBehaviorDetailResp
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, resp.StatusCode, fmt.Errorf("cloud115 LifeEvent 响应解析失败 (http=%d): %w", resp.StatusCode, err)
		}
		return &parsed, resp.StatusCode, nil
	}

	webEndpoint := strings.TrimRight(s.client.cfg.WebAPIBaseURL, "/") + "/behavior/detail"
	parsed, statusCode, err := doFetch(webEndpoint)
	if err != nil {
		return nil, err
	}
	// 非 web 端 Cookie 若在 webapi 上返回 errno=99，自动回退到对应 proapi/{app}/behavior/detail
	if !parsed.State && parsed.errorCode() == "99" && ck.App != "" && ck.App != AppWeb {
		appEndpoint := fmt.Sprintf("%s/%s/behavior/detail", strings.TrimRight(s.client.cfg.OpenAPIBaseURL, "/"), url.PathEscape(string(ck.App)))
		if alt, altStatus, altErr := doFetch(appEndpoint); altErr == nil && alt.State {
			return alt, nil
		} else if altErr == nil {
			parsed, statusCode = alt, altStatus
		}
	}
	if statusCode != http.StatusOK || !parsed.State {
		code := parsed.errorCode()
		msg := parsed.errorMessage()
		detail := fmt.Sprintf("cloud115 LifeEvent 接口失败 (http=%d, errno=%s): %s", statusCode, code, msg)
		if isCookieAuthExpiredCode(code, msg) {
			return nil, &cookieAuthExpiredError{
				Code:    code,
				Message: msg,
				Detail:  detail,
			}
		}
		return nil, errors.New(detail)
	}
	s.client.RecordCookieAuthSuccess()
	return parsed, nil
}

func (s *TreeSynchronizer) isEventSeen(cursorTS int64, eventID string) bool {
	if eventID == "" {
		return false
	}
	s.seenMu.Lock()
	defer s.seenMu.Unlock()
	if s.seenCursorTS != cursorTS || len(s.seenEventIDs) == 0 {
		return false
	}
	_, ok := s.seenEventIDs[eventID]
	return ok
}

func (s *TreeSynchronizer) recordSeenAtCursor(ts int64, ids []string) {
	s.seenMu.Lock()
	defer s.seenMu.Unlock()
	if ts != s.seenCursorTS {
		s.seenCursorTS = ts
		s.seenEventIDs = make(map[string]struct{}, len(ids))
	} else if s.seenEventIDs == nil {
		s.seenEventIDs = make(map[string]struct{}, len(ids))
	}
	for _, id := range ids {
		if id != "" {
			s.seenEventIDs[id] = struct{}{}
		}
	}
}

func (s *TreeSynchronizer) syncViaLifeEvent(ctx context.Context, ck *CookieCredential) (*SyncResult, error) {
	if err := s.client.qos.Acquire(ctx, domain.QoSP2Backfill, BucketAPI); err != nil {
		return nil, err
	}
	slug := s.client.cfg.StorageSlug
	store := s.client.treeStore
	cursor, err := store.GetCursor(ctx, slug)
	if err != nil {
		return nil, fmt.Errorf("%w: 读取云盘同步游标失败: %w", errTreeStorePersist, err)
	}
	now := s.nowTime().Unix()

	// 游标断层检测：若 cursor 非 0 且已超过断层阈值，只对已知监控根 cid 做局部自愈而非全盘扫描
	var healed []string
	if cursor > 0 && now-cursor > s.maxCursorGapSec {
		var changes []TreeChangeEvent
		for _, wr := range s.WatchRoots() {
			cid, normDir, rerr := s.resolveWatchRootCID(ctx, wr)
			if rerr != nil {
				return nil, rerr
			}
			evs, err := s.HealSingleCID(ctx, cid, normDir)
			if err != nil {
				return nil, err
			}
			healed = append(healed, cid)
			changes = append(changes, evs...)
		}
		if err := store.SetCursor(ctx, slug, now); err != nil {
			return nil, fmt.Errorf("%w: 更新断层自愈游标失败: %w", errTreeStorePersist, err)
		}
		return &SyncResult{
			Mode:      "cid_heal",
			Cursor:    now,
			HealedCID: healed,
			Changes:   changes,
		}, nil
	}

	// 当 cursor 与当前时间在 115 服务端（东八区）属于同一天时，携带 date=YYYY-MM-DD 走当日分表极速查询
	nowDay := time.Unix(now, 0).In(cloud115CST).Format("2006-01-02")
	dateFilter := ""
	if cursor > 0 {
		cursorDay := time.Unix(cursor, 0).In(cloud115CST).Format("2006-01-02")
		if cursorDay == nowDay {
			dateFilter = nowDay
		}
	}

	// 检查是否存在上轮分页截断遗留的续传上下文（仅当游标未被外部改写时继续从断层 offset 补拉旧事件）
	// 注意：/behavior/detail 按时间严格倒序返回，截断时绝不能先回放新事件再下轮回放旧事件（会复活已删/改名文件），
	// 必须暂存新事件缓冲，待翻页追平至 cursor 边界后再将全量事件按时间严格正序一次性回放。
	s.seenMu.Lock()
	resuming := s.pendingTruncated && s.pendingCursor == cursor && s.pendingOffset > 0
	startOffset := 0
	var carriedEvents []lifeEventItem
	capturedMaxTS := int64(0)
	if resuming {
		startOffset = s.pendingOffset
		dateFilter = s.pendingDateFilter
		capturedMaxTS = s.pendingCapturedMaxTS
		carriedEvents = append([]lifeEventItem(nil), s.pendingEvents...)
	} else if s.pendingTruncated {
		s.pendingTruncated = false
		s.pendingCursor = 0
		s.pendingOffset = 0
		s.pendingDateFilter = ""
		s.pendingCapturedMaxTS = 0
		s.pendingEvents = nil
	}
	s.seenMu.Unlock()

	// /behavior/detail 按 update_time 严格倒序分页返回：收集所有 >= cursor 且未处理的新事件
	var collected []lifeEventItem
	pageSeenID := make(map[string]struct{}, len(carriedEvents)+64)
	for _, ev := range carriedEvents {
		if eid := ev.ID.String(); eid != "" {
			pageSeenID[eid] = struct{}{}
		}
	}
	offset := startOffset
	limit := lifeEventFirstPageSize
	if resuming {
		limit = lifeEventNextPageSize
	}
	completed := false

	for page := 0; page < lifeEventMaxPages; page++ {
		if page > 0 {
			if err := s.client.qos.Acquire(ctx, domain.QoSP2Backfill, BucketAPI); err != nil {
				return nil, err
			}
		}
		parsed, err := s.fetchBehaviorDetailPage(ctx, ck, offset, limit, dateFilter)
		if err != nil {
			return nil, err
		}
		list := parsed.Data.List
		if len(list) == 0 {
			completed = true
			break
		}

		reachedCursor := false
		for _, item := range list {
			if cursor > 0 && item.UpdateTime > 0 && item.UpdateTime < cursor {
				reachedCursor = true
				break
			}
			eid := item.ID.String()
			if eid != "" {
				if _, dup := pageSeenID[eid]; dup {
					continue
				}
				pageSeenID[eid] = struct{}{}
				if cursor > 0 && item.UpdateTime == cursor && s.isEventSeen(cursor, eid) {
					continue
				}
			}
			collected = append(collected, item)
		}
		if reachedCursor || !parsed.Data.NextPage {
			completed = true
			break
		}
		offset += len(list)
		if parsed.Data.Count > 0 && offset >= parsed.Data.Count {
			completed = true
			break
		}
		limit = lifeEventNextPageSize
	}
	truncated := !completed
	allReverse := carriedEvents
	if len(collected) > 0 {
		allReverse = append(allReverse, collected...)
	}

	// B-04 / BUG-186：达到分页上限发生截断时，尚未追到 cursor 边界（仍有更旧的事件未拉取）。
	// 此时严禁提前回放新事件（否则下轮补拉旧事件后会倒序覆写，复活已删/改名文件），
	// 也绝不得推进游标；暂存倒序缓冲并保持旧游标，待后续轮次完整追平至 cursor 边界后再统一按正序回放。
	if truncated {
		if len(allReverse) > maxPendingLifeEvents {
			s.seenMu.Lock()
			s.pendingTruncated = false
			s.pendingCursor = 0
			s.pendingOffset = 0
			s.pendingDateFilter = ""
			s.pendingCapturedMaxTS = 0
			s.pendingEvents = nil
			s.seenMu.Unlock()
			return nil, fmt.Errorf("115 LifeEvent 续传暂存事件超过上限(%d)，已中止以防乱序回放", maxPendingLifeEvents)
		}
		nextCapturedMaxTS := capturedMaxTS
		for _, ev := range allReverse {
			if ev.UpdateTime > nextCapturedMaxTS {
				nextCapturedMaxTS = ev.UpdateTime
			}
		}
		s.seenMu.Lock()
		s.pendingTruncated = true
		s.pendingCursor = cursor
		s.pendingOffset = offset
		s.pendingDateFilter = dateFilter
		s.pendingCapturedMaxTS = nextCapturedMaxTS
		s.pendingEvents = allReverse
		s.seenMu.Unlock()
		if logger := s.activeLogger(); logger != nil {
			logger.WarnContext(ctx, "115 LifeEvent 同步达到分页上限发生截断，已暂存事件并保持旧游标等待下轮续传追平后正序回放",
				"cursor", cursor, "next_offset", offset, "buffered", len(allReverse))
		}
		return &SyncResult{
			Mode:      "life_event",
			Cursor:    cursor,
			HealedCID: healed,
		}, nil
	}

	// 已完整追平至游标边界：将全部倒序事件反转为时间正序（旧 -> 新），并用稳定排序按 UpdateTime 升序兜底，
	// 确保先建父目录再传子文件、先上传后改名/删除的因果顺序跨页严格一致。
	ordered := allReverse
	for i, j := 0, len(ordered)-1; i < j; i, j = i+1, j-1 {
		ordered[i], ordered[j] = ordered[j], ordered[i]
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].UpdateTime < ordered[j].UpdateTime
	})

	maxTS := cursor
	var changes []TreeChangeEvent
	// 批内内存态覆盖层（fid -> 最新节点，nil 表示批内已删除），既保证同批内“先建目录再传文件/先传再改名再删除”的因果可见性，
	// 又将所有新增/变更节点合并为末尾单次批量事务落盘。
	batchOverlay := make(map[string]*CloudTreeNode)
	dirtyOrder := make([]string, 0)
	dirtySeen := make(map[string]bool)
	lookupNode := func(fid string) *CloudTreeNode {
		if ov, ok := batchOverlay[fid]; ok {
			return ov
		}
		n, _ := store.GetByFileID(ctx, slug, fid)
		return n
	}
	healedSet := make(map[string]bool)

	for _, item := range ordered {
		if item.UpdateTime > maxTS {
			maxTS = item.UpdateTime
		}
		if isIgnoredLifeEventType(item.Type) {
			continue
		}
		fid := item.FileID.String()
		if fid == "" {
			continue
		}
		pid := item.ParentID.String()
		isDir := item.IsDir == 0

		switch item.Type {
		case lifeTypeDeleteFile:
			oldNode := lookupNode(fid)
			oldPath := ""
			if oldNode != nil {
				oldPath = oldNode.CloudPath
				if oldNode.IsDir {
					isDir = true
				}
			}
			// 兜底：若被删节点本身未命中缓存，但父目录在缓存中且事件携带文件名，则拼接权威旧路径，供下游目录级 STRM 联动清理
			if oldPath == "" && strings.TrimSpace(item.FileName) != "" {
				if pid == "" || pid == "0" {
					oldPath = normalizeCloudPath(path.Join("/", item.FileName), isDir)
				} else if pNode := lookupNode(pid); pNode != nil && pNode.CloudPath != "" {
					oldPath = normalizeCloudPath(path.Join(pNode.CloudPath, item.FileName), isDir)
				}
			}
			if isDir {
				if err := deleteTreeSubtree(ctx, store, slug, fid, oldPath); err != nil {
					return nil, fmt.Errorf("%w: 删除云盘目录子树缓存失败(%s): %w", errTreeStorePersist, fid, err)
				}
				markOverlaySubtreeDeleted(batchOverlay, oldPath)
				if oldPath != "" {
					s.client.invalidateFolderCache(oldPath)
				}
				s.client.invalidateFolderCacheByIDs(oldPath == "", fid)
			} else {
				if err := store.DeleteNode(ctx, slug, fid); err != nil {
					return nil, fmt.Errorf("%w: 删除云盘文件缓存节点失败(%s): %w", errTreeStorePersist, fid, err)
				}
			}
			batchOverlay[fid] = nil
			changes = append(changes, TreeChangeEvent{
				Kind:         TreeChangeDelete,
				StorageSlug:  slug,
				RemoteFileID: fid,
				ParentCID:    pid,
				CloudPath:    oldPath,
				OldCloudPath: oldPath,
				IsDir:        isDir,
				EventTime:    item.UpdateTime,
			})
		default:
			var parentPath string
			var err error
			if pid == "" || pid == "0" {
				parentPath = "/"
			} else if pNode := lookupNode(pid); pNode != nil && pNode.CloudPath != "" {
				parentPath = pNode.CloudPath
			} else {
				parentPath, err = s.resolveParentPathWithHeal(ctx, pid, &healed, healedSet)
				if err != nil {
					continue
				}
			}
			newPath := normalizeCloudPath(path.Join(parentPath, item.FileName), isDir)
			oldNode := lookupNode(fid)
			oldPath := ""
			if oldNode != nil {
				oldPath = oldNode.CloudPath
			}
			fileSize := parseAnyInt64(item.FileSize)

			kind := TreeChangeAdd
			switch item.Type {
			case lifeTypeMoveImage, lifeTypeMoveFile:
				kind = TreeChangeMove
			case lifeTypeFolderRename, lifeTypeFileRename:
				kind = TreeChangeRename
			default:
				if oldNode != nil && oldPath != "" && oldPath != newPath {
					if oldNode.ParentCID == pid {
						kind = TreeChangeRename
					} else {
						kind = TreeChangeMove
					}
				}
			}

			unchanged := oldNode != nil &&
				oldNode.CloudPath == newPath &&
				oldNode.ParentCID == pid &&
				oldNode.PickCode == item.PickCode &&
				oldNode.FileSize == fileSize &&
				oldNode.IsDir == isDir &&
				kind == TreeChangeAdd
			if unchanged {
				continue
			}

			nextNode := CloudTreeNode{
				StorageSlug:  slug,
				RemoteFileID: fid,
				ParentCID:    pid,
				PickCode:     item.PickCode,
				CloudPath:    newPath,
				SHA1:         item.SHA1,
				FileSize:     fileSize,
				IsDir:        isDir,
				UpdatedAt:    time.Now(),
			}
			batchOverlay[fid] = &nextNode
			if !dirtySeen[fid] {
				dirtySeen[fid] = true
				dirtyOrder = append(dirtyOrder, fid)
			}
			if isDir && (kind == TreeChangeMove || kind == TreeChangeRename) {
				if oldPath != "" && newPath != "" && oldPath != newPath {
					if err := renameTreeSubtree(ctx, store, slug, fid, oldPath, newPath); err != nil {
						return nil, fmt.Errorf("%w: 迁移云盘目录子树缓存失败(%s): %w", errTreeStorePersist, fid, err)
					}
					renameOverlaySubtree(batchOverlay, fid, oldPath, newPath, dirtySeen, &dirtyOrder)
				}
				if oldPath != "" {
					s.client.invalidateFolderCache(oldPath)
				}
				if newPath != "" {
					s.client.invalidateFolderCache(newPath)
				}
				s.client.invalidateFolderCacheByIDs(oldPath == "", fid)
			}
			changes = append(changes, TreeChangeEvent{
				Kind:         kind,
				StorageSlug:  slug,
				RemoteFileID: fid,
				ParentCID:    pid,
				PickCode:     item.PickCode,
				CloudPath:    newPath,
				OldCloudPath: oldPath,
				FileSize:     fileSize,
				SHA1:         item.SHA1,
				IsDir:        isDir,
				EventTime:    item.UpdateTime,
			})
		}
	}
	if len(dirtyOrder) > 0 {
		finalNodes := make([]CloudTreeNode, 0, len(dirtyOrder))
		for _, fid := range dirtyOrder {
			if n := batchOverlay[fid]; n != nil {
				finalNodes = append(finalNodes, *n)
			}
		}
		if len(finalNodes) > 0 {
			if err := upsertCloudTreeNodesBatch(ctx, store, finalNodes); err != nil {
				return nil, fmt.Errorf("%w: 批量写入云盘目录树缓存失败: %w", errTreeStorePersist, err)
			}
		}
	}

	// 汇总本轮（含续传合并后的完整批次）最大事件时间戳与同秒边界事件 ID
	effectiveMaxTS := maxTS
	var boundaryIDs []string
	if maxTS > 0 {
		for _, item := range ordered {
			if item.UpdateTime == maxTS {
				if eid := item.ID.String(); eid != "" {
					boundaryIDs = append(boundaryIDs, eid)
				}
			}
		}
	}

	// 已完整消费到游标边界，清空续传状态
	s.seenMu.Lock()
	s.pendingTruncated = false
	s.pendingCursor = 0
	s.pendingOffset = 0
	s.pendingDateFilter = ""
	s.pendingCapturedMaxTS = 0
	s.pendingEvents = nil
	s.seenMu.Unlock()

	// 记录 effectiveMaxTS 同秒内已消费事件 ID，防止下一轮重复处理同秒事件
	if effectiveMaxTS > 0 && len(boundaryIDs) > 0 {
		s.recordSeenAtCursor(effectiveMaxTS, boundaryIDs)
	}

	// 跨午夜与同日续传安全护栏（B-04 / LOOP8-01）：
	// 1. 若本次查询携带的 dateFilter 是过去的某一天（如 23:59 截断后在次日 00:02 完成续传），
	//    本次结果仅覆盖 dateFilter 当天而未包含次日 00:00:00 起的新事件，严禁将游标推进至 now-60 越过午夜丢失当日事件！
	// 2. 若本轮是分页截断续传追平（resuming == true），本轮仅从 pendingOffset 向旧事件翻页而未重拉 offset=0 顶部区间，
	//    Round 1 开始到本轮结束之间到达的新事件尚未消费，同样严禁用 now-60 越过已捕获顶部上限 effectiveMaxTS / capturedMaxTS，
	//    仅推进至实际已消费的 effectiveMaxTS（保留同秒 boundaryIDs 去重），让下一轮从 offset=0 自然补拉截断期间新增事件。
	crossedMidnightFiltered := dateFilter != "" && dateFilter != nowDay
	if crossedMidnightFiltered {
		if dayStart, perr := time.ParseInLocation("2006-01-02", dateFilter, cloud115CST); perr == nil {
			dayEndInclusive := dayStart.Add(24*time.Hour).Unix() - 1
			if effectiveMaxTS > dayEndInclusive {
				effectiveMaxTS = dayEndInclusive
			}
		}
		if effectiveMaxTS <= 0 {
			effectiveMaxTS = cursor
		}
	} else if resuming {
		if capturedMaxTS > 0 && effectiveMaxTS > capturedMaxTS {
			effectiveMaxTS = capturedMaxTS
		}
		if effectiveMaxTS <= 0 {
			effectiveMaxTS = cursor
		}
	} else {
		// 非续传且未跨午夜（或已做跨日无 dateFilter 查询）：安全推进游标至 now-60（留出 60s 服务端写入/时钟余量），避免闲置多天后误触断层自愈
		if effectiveMaxTS == 0 {
			effectiveMaxTS = now
		} else if safeAdvance := now - 60; safeAdvance > effectiveMaxTS {
			effectiveMaxTS = safeAdvance
		}
	}
	if err := store.SetCursor(ctx, slug, effectiveMaxTS); err != nil {
		return nil, fmt.Errorf("%w: 更新云盘同步游标失败: %w", errTreeStorePersist, err)
	}
	return &SyncResult{
		Mode:      "life_event",
		Cursor:    effectiveMaxTS,
		HealedCID: healed,
		Changes:   changes,
	}, nil
}

// resolveParentPathWithHeal 当生活事件引用的 parent_cid 不在本地缓存树中时，触发单 cid 局部自愈。
func (s *TreeSynchronizer) resolveParentPathWithHeal(ctx context.Context, pid string, healed *[]string, healedSet map[string]bool) (string, error) {
	if pid == "" || pid == "0" {
		return "/", nil
	}
	slug := s.client.cfg.StorageSlug
	if node, _ := s.client.treeStore.GetByFileID(ctx, slug, pid); node != nil && node.CloudPath != "" {
		return node.CloudPath, nil
	}
	// 单点回查该 cid 祖先路径并局部自愈
	info, err := s.client.GetInfoByID(ctx, domain.QoSP2Backfill, pid)
	if err != nil || info == nil {
		return "", fmt.Errorf("单点自愈回查 cid=%s 失败", pid)
	}
	var segs []string
	for _, p := range info.Paths {
		if p.Name != "" && p.FileID.String() != "0" {
			segs = append(segs, p.Name)
		}
	}
	if info.FileName != "" {
		segs = append(segs, info.FileName)
	}
	fullPath := normalizeCloudPath("/"+strings.Join(segs, "/"), true)
	if err := s.client.treeStore.UpsertNode(ctx, CloudTreeNode{
		StorageSlug:  slug,
		RemoteFileID: pid,
		CloudPath:    fullPath,
		IsDir:        true,
		UpdatedAt:    time.Now(),
	}); err != nil {
		return "", fmt.Errorf("%w: 写入单点自愈父目录缓存失败(%s): %w", errTreeStorePersist, pid, err)
	}
	if !healedSet[pid] {
		healedSet[pid] = true
		*healed = append(*healed, pid)
		// 顺带同步该单 cid 直属子项（绝不全盘扫盘）
		_, _ = s.HealSingleCID(ctx, pid, fullPath)
	}
	return fullPath, nil
}

// HealSingleCID Layer 3：仅刷新单个受影响 cid 的直属子项，计算与缓存树的差异，绝不触发全盘扫描。
// 遵循 Fail-Closed 原则：仅当 dirPath 明确为 "/" 时才允许空 CID 回退 "0"；任何子目录缺失 CID 或误传 "0" 一律拒绝中止。
func (s *TreeSynchronizer) HealSingleCID(ctx context.Context, cid, dirPath string) ([]TreeChangeEvent, error) {
	normDir := normalizeCloudPath(dirPath, true)
	cid = strings.TrimSpace(cid)
	if cid == "" {
		if normDir != "/" {
			if logger := s.activeLogger(); logger != nil {
				logger.ErrorContext(ctx, "115 HealSingleCID 拒绝空 CID 回退根目录 0（防止根目录内容污染子目录缓存与 STRM）",
					"dir_path", normDir)
			}
			return nil, fmt.Errorf("115 目录自愈拒绝空 CID 回退根目录: dir=%s", normDir)
		}
		cid = "0"
	} else if cid == "0" && normDir != "/" {
		if logger := s.activeLogger(); logger != nil {
			logger.ErrorContext(ctx, "115 HealSingleCID 拒绝使用根目录 CID 0 同步子目录",
				"dir_path", normDir, "cid", cid)
		}
		return nil, fmt.Errorf("115 目录自愈拒绝将根目录 CID(0) 映射到子目录: dir=%s", normDir)
	}
	slug := s.client.cfg.StorageSlug
	store := s.client.treeStore

	existingList, err := store.ListChildren(ctx, slug, cid)
	if err != nil {
		return nil, err
	}
	existingByID := make(map[string]CloudTreeNode, len(existingList))
	for _, n := range existingList {
		existingByID[n.RemoteFileID] = n
	}

	remoteList, err := s.client.ListDir(ctx, domain.QoSP2Backfill, cid, normDir)
	if err != nil {
		return nil, err
	}
	seenRemote := make(map[string]bool, len(remoteList))
	var changes []TreeChangeEvent
	dirtyNodes := make([]CloudTreeNode, 0, len(remoteList))
	now := time.Now()

	for _, item := range remoteList {
		seenRemote[item.FileID] = true
		old, existed := existingByID[item.FileID]
		unchanged := existed &&
			old.ParentCID == cid &&
			old.PickCode == item.PickCode &&
			old.CloudPath == item.Path &&
			old.SHA1 == item.SHA1 &&
			old.FileSize == item.Size &&
			old.IsDir == item.IsDir
		if !unchanged {
			dirtyNodes = append(dirtyNodes, CloudTreeNode{
				StorageSlug:  slug,
				RemoteFileID: item.FileID,
				ParentCID:    cid,
				PickCode:     item.PickCode,
				CloudPath:    item.Path,
				SHA1:         item.SHA1,
				FileSize:     item.Size,
				IsDir:        item.IsDir,
				UpdatedAt:    now,
			})
		}

		if !existed {
			changes = append(changes, TreeChangeEvent{
				Kind:         TreeChangeAdd,
				StorageSlug:  slug,
				RemoteFileID: item.FileID,
				ParentCID:    cid,
				PickCode:     item.PickCode,
				CloudPath:    item.Path,
				FileSize:     item.Size,
				SHA1:         item.SHA1,
				IsDir:        item.IsDir,
				EventTime:    item.ModifyTime,
			})
		} else if old.CloudPath != item.Path {
			changes = append(changes, TreeChangeEvent{
				Kind:         TreeChangeRename,
				StorageSlug:  slug,
				RemoteFileID: item.FileID,
				ParentCID:    cid,
				PickCode:     item.PickCode,
				CloudPath:    item.Path,
				OldCloudPath: old.CloudPath,
				FileSize:     item.Size,
				SHA1:         item.SHA1,
				IsDir:        item.IsDir,
				EventTime:    item.ModifyTime,
			})
		}
	}
	if len(dirtyNodes) > 0 {
		if err := upsertCloudTreeNodesBatch(ctx, store, dirtyNodes); err != nil {
			return nil, fmt.Errorf("%w: 单目录自愈批量写入缓存失败: %w", errTreeStorePersist, err)
		}
	}

	for _, ch := range changes {
		if ch.IsDir && ch.Kind == TreeChangeRename {
			if ch.OldCloudPath != "" && ch.CloudPath != "" && ch.OldCloudPath != ch.CloudPath {
				if err := renameTreeSubtree(ctx, store, slug, ch.RemoteFileID, ch.OldCloudPath, ch.CloudPath); err != nil {
					return nil, fmt.Errorf("%w: 单目录自愈迁移子树缓存失败(%s): %w", errTreeStorePersist, ch.RemoteFileID, err)
				}
			}
			if ch.OldCloudPath != "" {
				s.client.invalidateFolderCache(ch.OldCloudPath)
			}
			if ch.CloudPath != "" {
				s.client.invalidateFolderCache(ch.CloudPath)
			}
			s.client.invalidateFolderCacheByIDs(ch.OldCloudPath == "", ch.RemoteFileID)
		}
	}

	for id, old := range existingByID {
		if !seenRemote[id] {
			if old.IsDir {
				if err := deleteTreeSubtree(ctx, store, slug, id, old.CloudPath); err != nil {
					return nil, fmt.Errorf("%w: 单目录自愈删除子树缓存失败(%s): %w", errTreeStorePersist, id, err)
				}
				if old.CloudPath != "" {
					s.client.invalidateFolderCache(old.CloudPath)
				}
				s.client.invalidateFolderCacheByIDs(old.CloudPath == "", id)
			} else {
				if err := store.DeleteNode(ctx, slug, id); err != nil {
					return nil, fmt.Errorf("%w: 单目录自愈删除缓存节点失败(%s): %w", errTreeStorePersist, id, err)
				}
			}
			changes = append(changes, TreeChangeEvent{
				Kind:         TreeChangeDelete,
				StorageSlug:  slug,
				RemoteFileID: id,
				ParentCID:    cid,
				CloudPath:    old.CloudPath,
				OldCloudPath: old.CloudPath,
				IsDir:        old.IsDir,
				EventTime:    time.Now().Unix(),
			})
		}
	}
	return changes, nil
}

type cloudTreeBatchUpserter interface {
	UpsertNodesBatch(ctx context.Context, nodes []CloudTreeNode) error
}

func upsertCloudTreeNodesBatch(ctx context.Context, store CloudTreeStore, nodes []CloudTreeNode) error {
	if store == nil || len(nodes) == 0 {
		return nil
	}
	if b, ok := store.(cloudTreeBatchUpserter); ok {
		return b.UpsertNodesBatch(ctx, nodes)
	}
	for _, n := range nodes {
		if err := store.UpsertNode(ctx, n); err != nil {
			return err
		}
	}
	return nil
}

// markOverlaySubtreeDeleted 在批内内存覆盖层中将指定目录下的后代节点一并标记为已删除，避免末尾 flush 复活幽灵记录。
func markOverlaySubtreeDeleted(overlay map[string]*CloudTreeNode, dirPath string) {
	if dirPath == "" {
		return
	}
	prefix := normalizeCloudPath(dirPath, true)
	if prefix == "/" {
		return
	}
	for id, n := range overlay {
		if n == nil {
			continue
		}
		if n.CloudPath == prefix || strings.HasPrefix(n.CloudPath, prefix) {
			overlay[id] = nil
		}
	}
}

// renameOverlaySubtree 在批内内存覆盖层中同步重写指定目录下全部后代节点的路径前缀。
func renameOverlaySubtree(overlay map[string]*CloudTreeNode, selfID, oldPath, newPath string, dirtySeen map[string]bool, dirtyOrder *[]string) {
	oldPrefix := normalizeCloudPath(oldPath, true)
	newPrefix := normalizeCloudPath(newPath, true)
	if oldPrefix == "/" || newPrefix == "/" || oldPrefix == newPrefix {
		return
	}
	for id, n := range overlay {
		if n == nil || id == selfID {
			continue
		}
		if strings.HasPrefix(n.CloudPath, oldPrefix) {
			cp := *n
			rest := strings.TrimPrefix(cp.CloudPath, oldPrefix)
			cp.CloudPath = normalizeCloudPath(newPrefix+rest, cp.IsDir)
			overlay[id] = &cp
			if !dirtySeen[id] {
				dirtySeen[id] = true
				*dirtyOrder = append(*dirtyOrder, id)
			}
		}
	}
}

// deleteTreeSubtree 级联删除目录节点及其所有后代节点：优先走可选 TreeSubtreeStore，缺失时按 ListChildren BFS 兜底。
func deleteTreeSubtree(ctx context.Context, store CloudTreeStore, slug, fid, dirPath string) error {
	if store == nil {
		return nil
	}
	if sub, ok := store.(TreeSubtreeStore); ok && strings.TrimSpace(dirPath) != "" {
		if err := sub.DeleteSubtree(ctx, slug, dirPath); err != nil {
			return err
		}
		return store.DeleteNode(ctx, slug, fid)
	}
	queue := []string{fid}
	visited := map[string]bool{fid: true}
	var toDelete []string
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		toDelete = append(toDelete, cur)
		children, err := store.ListChildren(ctx, slug, cur)
		if err != nil {
			return err
		}
		for _, ch := range children {
			if ch.RemoteFileID == "" || visited[ch.RemoteFileID] {
				continue
			}
			visited[ch.RemoteFileID] = true
			if ch.IsDir {
				queue = append(queue, ch.RemoteFileID)
			} else {
				toDelete = append(toDelete, ch.RemoteFileID)
			}
		}
	}
	for _, id := range toDelete {
		if err := store.DeleteNode(ctx, slug, id); err != nil {
			return err
		}
	}
	return nil
}

// renameTreeSubtree 级联迁移目录下所有后代节点的路径前缀：优先走可选 TreeSubtreeStore，缺失时按 ListChildren BFS 兜底。
func renameTreeSubtree(ctx context.Context, store CloudTreeStore, slug, fid, oldPrefix, newPrefix string) error {
	if store == nil {
		return nil
	}
	oldDir := normalizeCloudPath(oldPrefix, true)
	newDir := normalizeCloudPath(newPrefix, true)
	if oldDir == "/" || newDir == "/" || oldDir == newDir {
		return nil
	}
	if sub, ok := store.(TreeSubtreeStore); ok {
		return sub.RenamePathPrefix(ctx, slug, oldDir, newDir)
	}
	type pair struct {
		cid     string
		dirPath string
	}
	queue := []pair{{cid: fid, dirPath: newDir}}
	visited := map[string]bool{fid: true}
	var updated []CloudTreeNode
	now := time.Now()
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		children, err := store.ListChildren(ctx, slug, cur.cid)
		if err != nil {
			return err
		}
		for _, ch := range children {
			if ch.RemoteFileID == "" || visited[ch.RemoteFileID] {
				continue
			}
			visited[ch.RemoteFileID] = true
			var nextPath string
			if strings.HasPrefix(ch.CloudPath, oldDir) {
				nextPath = normalizeCloudPath(newDir+strings.TrimPrefix(ch.CloudPath, oldDir), ch.IsDir)
			} else {
				baseName := path.Base(strings.TrimSuffix(ch.CloudPath, "/"))
				nextPath = normalizeCloudPath(path.Join(cur.dirPath, baseName), ch.IsDir)
			}
			if ch.CloudPath != nextPath {
				ch.CloudPath = nextPath
				ch.UpdatedAt = now
				updated = append(updated, ch)
			}
			if ch.IsDir {
				queue = append(queue, pair{cid: ch.RemoteFileID, dirPath: nextPath})
			}
		}
	}
	if len(updated) > 0 {
		return upsertCloudTreeNodesBatch(ctx, store, updated)
	}
	return nil
}

// syncViaOpenAPIPoll 纯 OpenAPI 模式降级：仅对用户指定的监控目录执行低频 P2 巡检 diff。
func (s *TreeSynchronizer) syncViaOpenAPIPoll(ctx context.Context) (*SyncResult, error) {
	var allChanges []TreeChangeEvent
	for _, root := range s.WatchRoots() {
		cid, normDir, rerr := s.resolveWatchRootCID(ctx, root)
		if rerr != nil {
			return nil, rerr
		}
		evs, err := s.HealSingleCID(ctx, cid, normDir)
		if err != nil {
			return nil, err
		}
		allChanges = append(allChanges, evs...)
	}
	now := s.nowTime().Unix()
	if err := s.client.treeStore.SetCursor(ctx, s.client.cfg.StorageSlug, now); err != nil {
		return nil, fmt.Errorf("%w: 更新 OpenAPI 巡检游标失败: %w", errTreeStorePersist, err)
	}
	return &SyncResult{
		Mode:    "openapi_poll",
		Cursor:  now,
		Changes: allChanges,
	}, nil
}

func (s *TreeSynchronizer) publishEvents(ctx context.Context, changes []TreeChangeEvent) {
	if s.client.cfg.EventPublisher == nil || len(changes) == 0 {
		return
	}
	for _, ev := range changes {
		s.client.cfg.EventPublisher.Publish(ctx, domain.EventCloudLifeEvent, ev)
	}
}
