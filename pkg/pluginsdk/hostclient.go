package pluginsdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ErrForbidden 表示宿主拒绝了未声明或未获用户授权的能力调用。
var ErrForbidden = errors.New("宿主拒绝访问：插件未声明所需权限、尚未获用户授权或令牌无效")

// ErrPolicyBlocked 表示请求因宿主安全策略（如 SSRF 防护、同域校验或目标地址限制）被拒绝，而非插件权限或令牌问题。
var ErrPolicyBlocked = errors.New("宿主安全策略拒绝访问")

// hostPolicyBlockedError 在展示清晰安全策略拒绝文案的同时，兼容 errors.Is(..., ErrPolicyBlocked) 与 errors.Is(..., ErrForbidden)。
type hostPolicyBlockedError struct {
	detail string
}

func (e *hostPolicyBlockedError) Error() string {
	if e.detail != "" {
		return fmt.Sprintf("%s: %s", ErrPolicyBlocked.Error(), e.detail)
	}
	return ErrPolicyBlocked.Error()
}

func (e *hostPolicyBlockedError) Unwrap() []error {
	return []error{ErrPolicyBlocked, ErrForbidden}
}

func formatHostForbiddenError(resp *http.Response, rawResp []byte) error {
	detail := strings.TrimSpace(string(rawResp))
	var apiErr APIResponse
	if json.Unmarshal(rawResp, &apiErr) == nil && strings.TrimSpace(apiErr.Message) != "" {
		detail = strings.TrimSpace(apiErr.Message)
	}
	reason := ""
	if resp != nil {
		reason = strings.ToLower(strings.TrimSpace(resp.Header.Get(HeaderHostRejectReason)))
	}
	if resp != nil && resp.StatusCode == http.StatusForbidden && (reason == HostRejectReasonPolicy || reason == "ssrf") {
		return &hostPolicyBlockedError{detail: detail}
	}
	if detail != "" {
		return fmt.Errorf("%w: %s", ErrForbidden, detail)
	}
	return ErrForbidden
}

// DefaultMaxHostResponseBytes 为单次宿主 JSON 响应体的默认读取上限（24 MiB）。
const DefaultMaxHostResponseBytes int64 = 24 << 20

const (
	defaultTransferSafetyPageLimit    = 2000
	defaultTransferSafetyPageMaxBytes = 4 << 20
	maxTransferSafetyPages            = 10000
)

// ErrResponseTooLarge 表示宿主单次 JSON 响应体超过客户端安全读取上限。
var ErrResponseTooLarge = errors.New("宿主响应体超过单次读取上限")

// ErrUnsupportedCapability 表示较老版本宿主尚未实现对应能力探测或桥接端点（如 HTTP 404/501）。
var ErrUnsupportedCapability = errors.New("当前宿主版本不支持该能力端点")

type hostStatusError struct {
	statusCode int
	message    string
}

func (e *hostStatusError) Error() string {
	return fmt.Sprintf("宿主返回错误 (%d): %s", e.statusCode, e.message)
}

// HostClient 封装插件通过 Unix Domain Socket + Scoped Token 访问宿主 /host/v1/* 受权能力的客户端。
// 插件进程严禁直接连接 SQLite / PostgreSQL，必须经由本客户端调用受权 API。
type HostClient struct {
	socketPath       string
	token            string
	transport        *http.Transport
	httpClient       *http.Client
	streamClient     *http.Client // 流式大文件读取专用客户端：不设固定整请求 Timeout，由调用方 ctx 全权控制
	maxResponseBytes int64        // 可选单次 JSON 响应上限覆盖（<=0 时使用 DefaultMaxHostResponseBytes）
}

// NewHostClient 构造基于 Unix Domain Socket 的受权宿主客户端。
func NewHostClient(socketPath, token string) *HostClient {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		MaxIdleConns:        16,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     60 * time.Second,
	}
	return &HostClient{
		socketPath: socketPath,
		token:      token,
		transport:  transport,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   35 * time.Second,
		},
		streamClient: &http.Client{
			Transport: transport,
			Timeout:   0,
		},
	}
}

// SetMaxResponseBytes 设置单次 JSON 响应体的读取上限（字节）；传入 <=0 时恢复默认 24 MiB。
func (c *HostClient) SetMaxResponseBytes(limit int64) {
	if c == nil {
		return
	}
	c.maxResponseBytes = limit
}

func (c *HostClient) responseByteLimit() int64 {
	if c != nil && c.maxResponseBytes > 0 {
		return c.maxResponseBytes
	}
	return DefaultMaxHostResponseBytes
}

func (c *HostClient) doJSON(ctx context.Context, method, path string, reqBody any, respOut any) error {
	return c.doJSONWithHeaders(ctx, method, path, nil, reqBody, respOut)
}

func (c *HostClient) doJSONWithHeaders(ctx context.Context, method, path string, headers map[string]string, reqBody any, respOut any) error {
	return c.doJSONWithClient(ctx, c.httpClient, method, path, headers, reqBody, respOut)
}

func (c *HostClient) doJSONWithClient(ctx context.Context, cli *http.Client, method, path string, headers map[string]string, reqBody any, respOut any) error {
	if c == nil || c.socketPath == "" {
		return errors.New("宿主客户端未初始化")
	}
	if cli == nil {
		cli = c.httpClient
	}
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("编码请求体失败: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://plugin-host"+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set(HeaderPluginToken, c.token)
	req.Header.Set(HeaderMPPluginToken, c.token)
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := cli.Do(req)
	if err != nil {
		return fmt.Errorf("调用宿主 %s %s 失败: %w", method, path, err)
	}
	defer resp.Body.Close()

	limit := c.responseByteLimit()
	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return fmt.Errorf("读取宿主响应失败: %w", err)
	}
	if int64(len(rawResp)) > limit {
		return fmt.Errorf("%w: %s %s 响应体超过上限 %d 字节", ErrResponseTooLarge, method, path, limit)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return formatHostForbiddenError(resp, rawResp)
	}
	if resp.StatusCode >= 400 {
		var apiErr APIResponse
		if json.Unmarshal(rawResp, &apiErr) == nil && apiErr.Message != "" {
			return &hostStatusError{statusCode: resp.StatusCode, message: apiErr.Message}
		}
		return &hostStatusError{statusCode: resp.StatusCode, message: strings.TrimSpace(string(rawResp))}
	}
	if respOut == nil || len(rawResp) == 0 {
		return nil
	}
	if err := json.Unmarshal(rawResp, respOut); err != nil {
		return fmt.Errorf("解码宿主响应 %s 失败: %w", path, err)
	}
	return nil
}

// ---------------- KV（强制绑定插件自身 storage_namespace） ----------------

// KVGet 读取自身 plugindata 命名空间下指定 key 的值并反序列化到 dst；不存在返回 found=false。
func (c *HostClient) KVGet(ctx context.Context, key string, dst any) (bool, error) {
	var raw struct {
		Found bool            `json:"found"`
		Value json.RawMessage `json:"value"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/kv/"+url.PathEscape(key), nil, &raw); err != nil {
		return false, err
	}
	if !raw.Found || len(raw.Value) == 0 || string(raw.Value) == "null" {
		return raw.Found, nil
	}
	if dst != nil {
		if err := json.Unmarshal(raw.Value, dst); err != nil {
			return true, fmt.Errorf("反序列化 KV(%s) 失败: %w", key, err)
		}
	}
	return true, nil
}

// KVSet 写入自身 plugindata 命名空间下的键值。
func (c *HostClient) KVSet(ctx context.Context, key string, value any) error {
	return c.doJSON(ctx, http.MethodPut, "/host/v1/kv/"+url.PathEscape(key), map[string]any{"value": value}, nil)
}

// KVDelete 删除自身 plugindata 命名空间下的指定 key。
func (c *HostClient) KVDelete(ctx context.Context, key string) error {
	return c.doJSON(ctx, http.MethodDelete, "/host/v1/kv/"+url.PathEscape(key), nil, nil)
}

// ---------------- 插件自身配置 ----------------

// ConfigGet 读取宿主保存的插件配置字典。
func (c *HostClient) ConfigGet(ctx context.Context) (map[string]any, error) {
	var out map[string]any
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/config", nil, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

// ConfigSave 保存插件配置到宿主持久化存储。
func (c *HostClient) ConfigSave(ctx context.Context, cfg map[string]any) error {
	return c.doJSON(ctx, http.MethodPut, "/host/v1/config", cfg, nil)
}

// ---------------- 下载器受权能力 ----------------

// ListDownloaders 采集所有 qBittorrent / Transmission 下载器快照。
func (c *HostClient) ListDownloaders(ctx context.Context) ([]DownloaderSnapshot, error) {
	var out struct {
		Downloaders []DownloaderSnapshot `json:"downloaders"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/downloaders", nil, &out); err != nil {
		return nil, err
	}
	return out.Downloaders, nil
}

// DeleteTorrent 请求宿主删除指定下载器的指定种子。
func (c *HostClient) DeleteTorrent(ctx context.Context, req DeleteTorrentRequest) (bool, string, error) {
	var out DeleteTorrentResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/downloaders/delete", req, &out); err != nil {
		return false, "", err
	}
	return out.Deleted, out.Message, nil
}

// ---------------- 整理与上云安全锁 / 游标历史 ----------------

// ListTransferSafetyItems 通过宿主一致快照分页接口完整拉取已整理且已上云安全记录列表。
// 任一分页请求失败、响应超限或快照/总数不一致时 fail-closed 返回错误，绝不返回部分残缺列表。
func (c *HostClient) ListTransferSafetyItems(ctx context.Context) ([]TransferSafetyItem, error) {
	pageBytes := int64(defaultTransferSafetyPageMaxBytes)
	if respLimit := c.responseByteLimit(); respLimit/2 < pageBytes {
		pageBytes = respLimit / 2
		if pageBytes < 1024 {
			pageBytes = 1024
		}
	}

	var (
		all           []TransferSafetyItem
		snapshotID    string
		cursor        = "0"
		expectedTotal = -1
	)
	for pageNum := 0; pageNum < maxTransferSafetyPages; pageNum++ {
		page, err := c.ListTransferSafetyPage(ctx, snapshotID, cursor, defaultTransferSafetyPageLimit, pageBytes)
		if err != nil {
			return nil, err
		}
		if page == nil {
			return nil, errors.New("宿主返回空安全索引分页响应")
		}
		if pageNum == 0 {
			snapshotID = strings.TrimSpace(page.SnapshotID)
			if page.Total > 0 {
				expectedTotal = page.Total
			}
		} else if snapshotID != "" && strings.TrimSpace(page.SnapshotID) != "" && strings.TrimSpace(page.SnapshotID) != snapshotID {
			return nil, fmt.Errorf("安全索引分页快照不一致: 期望 %q, 实际 %q", snapshotID, page.SnapshotID)
		}

		if len(page.Items) > 0 {
			if all == nil && expectedTotal > 0 {
				all = make([]TransferSafetyItem, 0, expectedTotal)
			}
			all = append(all, page.Items...)
		}
		if expectedTotal > 0 && len(all) > expectedTotal {
			return nil, fmt.Errorf("安全索引分页条数异常: 已接收 %d 超过声明总数 %d", len(all), expectedTotal)
		}
		if !page.HasMore {
			if expectedTotal > 0 && len(all) != expectedTotal {
				return nil, fmt.Errorf("安全索引分页结果不完整: 已接收 %d, 期望总数 %d", len(all), expectedTotal)
			}
			if all == nil {
				return []TransferSafetyItem{}, nil
			}
			return all, nil
		}
		nextCursor := strings.TrimSpace(page.NextCursor)
		if len(page.Items) == 0 || nextCursor == "" || nextCursor == cursor {
			return nil, fmt.Errorf("安全索引分页游标未推进: cursor=%q next=%q items=%d", cursor, nextCursor, len(page.Items))
		}
		cursor = nextCursor
	}
	return nil, fmt.Errorf("安全索引分页超过最大页数限制 (%d)", maxTransferSafetyPages)
}

// ListTransferSafetyPage 按一致快照游标与条数/字节预算拉取单页安全索引记录。
func (c *HostClient) ListTransferSafetyPage(ctx context.Context, snapshotID, cursor string, limit int, maxBytes int64) (*TransferSafetyPage, error) {
	q := url.Values{}
	if strings.TrimSpace(snapshotID) != "" {
		q.Set("snapshot_id", strings.TrimSpace(snapshotID))
	}
	if strings.TrimSpace(cursor) != "" {
		q.Set("cursor", strings.TrimSpace(cursor))
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	if maxBytes > 0 {
		q.Set("max_bytes", strconv.FormatInt(maxBytes, 10))
	}
	path := "/host/v1/transfer/safety-index"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out TransferSafetyPage
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListTransferHistorySince 按 since_id 游标增量拉取整理历史（用于重启后补拉丢弃的 transfer.complete 事件）。
func (c *HostClient) ListTransferHistorySince(ctx context.Context, sinceID int64, limit int) (*TransferHistoryPage, error) {
	q := url.Values{}
	if sinceID > 0 {
		q.Set("since_id", strconv.FormatInt(sinceID, 10))
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	path := "/host/v1/transfer/history"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out TransferHistoryPage
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------------- Emby 媒体服用户与刷新受权能力 ----------------

// ListEmbyServers 获取全部已配置 Emby 实例的用户与媒体库文件夹列表。
func (c *HostClient) ListEmbyServers(ctx context.Context) ([]EmbyServerInfo, error) {
	var out struct {
		Servers []EmbyServerInfo `json:"servers"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/mediaserver/emby/servers", nil, &out); err != nil {
		return nil, err
	}
	return out.Servers, nil
}

// GetEmbyUser 查询指定 Emby 用户的完整详情与服务器媒体库列表。
func (c *HostClient) GetEmbyUser(ctx context.Context, server, userID string) (string, *EmbyUserSummary, []EmbyFolder, error) {
	q := url.Values{}
	q.Set("user_id", userID)
	if server != "" {
		q.Set("server", server)
	}
	var out struct {
		Server  string           `json:"server"`
		User    *EmbyUserSummary `json:"user"`
		Folders []EmbyFolder     `json:"folders"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/mediaserver/emby/user?"+q.Encode(), nil, &out); err != nil {
		return "", nil, nil, err
	}
	return out.Server, out.User, out.Folders, nil
}

// CreateEmbyUser 在 Emby 服务器新建账号。
func (c *HostClient) CreateEmbyUser(ctx context.Context, req CreateEmbyUserRequest) (*CreateEmbyUserResponse, error) {
	var out CreateEmbyUserResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/mediaserver/emby/user/create", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateEmbyUser 更新 Emby 用户（改名/改密/改 Policy）。
func (c *HostClient) UpdateEmbyUser(ctx context.Context, req UpdateEmbyUserRequest) (*APIResponse, error) {
	var out APIResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/mediaserver/emby/user/update", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteEmbyUser 从指定 Emby 服务器删除账号。
func (c *HostClient) DeleteEmbyUser(ctx context.Context, server, userID string) (*APIResponse, error) {
	var out APIResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/mediaserver/emby/user/delete", DeleteEmbyUserRequest{
		Server: server,
		UserID: userID,
	}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RefreshMediaServer 请求宿主刷新媒体服（by_path | item | library | scheduled_task）。
func (c *HostClient) RefreshMediaServer(ctx context.Context, req MediaServerRefreshRequest) (*MediaServerRefreshResponse, error) {
	var out MediaServerRefreshResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/mediaserver/refresh", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------------- 本地 MP 用户受权能力 ----------------

// ListMPUsers 获取本地 MoviePilot 用户摘要列表。
func (c *HostClient) ListMPUsers(ctx context.Context) ([]MPUserSummary, error) {
	var out struct {
		Users []MPUserSummary `json:"users"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/users", nil, &out); err != nil {
		return nil, err
	}
	return out.Users, nil
}

// SetMPUserStatus 启用或禁用本地非超管用户。
func (c *HostClient) SetMPUserStatus(ctx context.Context, username string, isActive bool) error {
	return c.doJSON(ctx, http.MethodPost, "/host/v1/users/status", SetMPUserStatusRequest{
		Username: username,
		IsActive: isActive,
	}, nil)
}

// RenameMPUserCascade 全表级联迁移本地用户名（user / subscribe / subscribehistory / userconfig）。
func (c *HostClient) RenameMPUserCascade(ctx context.Context, oldUsername, newUsername string) error {
	return c.doJSON(ctx, http.MethodPost, "/host/v1/users/rename", RenameMPUserRequest{
		OldUsername: oldUsername,
		NewUsername: newUsername,
	}, nil)
}

// DeleteMPUser 删除本地非超管用户及其 userconfig。
func (c *HostClient) DeleteMPUser(ctx context.Context, username string) error {
	return c.doJSON(ctx, http.MethodPost, "/host/v1/users/delete", DeleteMPUserRequest{
		Username: username,
	}, nil)
}

// ---------------- 订阅受权能力 ----------------

// ListSubscribes 查询全部或指定用户的订阅列表。
func (c *HostClient) ListSubscribes(ctx context.Context, username string) ([]SubscribeItem, error) {
	path := "/host/v1/subscribes"
	if username != "" {
		path += "?username=" + url.QueryEscape(username)
	}
	var out struct {
		Items []SubscribeItem `json:"items"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// UserHasSubscribe 检查指定用户是否已拥有同媒体/同季活跃订阅。
func (c *HostClient) UserHasSubscribe(ctx context.Context, req SubscribeExistsRequest) (bool, error) {
	var out struct {
		Exists bool `json:"exists"`
	}
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/exists", req, &out); err != nil {
		return false, err
	}
	return out.Exists, nil
}

// AddSubscribe 请求宿主提交正式订阅（带 skip_intercept 避免二次拦截，带 skip_notify 可跳过核心 subscribeAdded 默认通知）。
func (c *HostClient) AddSubscribe(ctx context.Context, req AddSubscribeRequest) (*AddSubscribeResponse, error) {
	var out AddSubscribeResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/add", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// AddSubscribeHistory 将手动入库的求片归档至订阅历史。
func (c *HostClient) AddSubscribeHistory(ctx context.Context, req AddSubscribeRequest) error {
	return c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/history", req, nil)
}

// ListSubscribeHistory 按 id 倒序分页查询已完成归档的订阅历史摘要（需要 subscribe:read 权限）。
func (c *HostClient) ListSubscribeHistory(ctx context.Context, limit int) ([]SubscribeHistoryItem, error) {
	path := "/host/v1/subscribes/history"
	if limit > 0 {
		path += "?limit=" + strconv.Itoa(limit)
	}
	var out struct {
		Items []SubscribeHistoryItem `json:"items"`
	}
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// DeleteUserSubscribes 加锁清理指定用户的全部订阅（宿主同时负责广播 SubscribeDeleted）。
func (c *HostClient) DeleteUserSubscribes(ctx context.Context, username string) (*DeleteUserSubscribesResponse, error) {
	var out DeleteUserSubscribesResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/delete", DeleteUserSubscribesRequest{
		Username: username,
	}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------------- 通知与事件 ----------------

// SendMessage 经由宿主发送通知（支持 Telegram 海报 + 内联按钮并返回 message_id）。
func (c *HostClient) SendMessage(ctx context.Context, req NotifyMessageRequest) (*NotifySendResponse, error) {
	var out NotifySendResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/notify/send", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// EditMessage 经由宿主原地编辑通知（如审批按钮点击后刷新状态并移除按钮）。
func (c *HostClient) EditMessage(ctx context.Context, req NotifyMessageRequest) error {
	return c.doJSON(ctx, http.MethodPost, "/host/v1/notify/edit", req, nil)
}

// CheckTGApprover 校验 Telegram 操作人是否具备管理员审批权限。
func (c *HostClient) CheckTGApprover(ctx context.Context, req CheckTGApproverRequest) (bool, error) {
	var out CheckTGApproverResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/notify/tg-approvers", req, &out); err != nil {
		return false, err
	}
	return out.Authorized, nil
}

// EmitEvent 向宿主事件总线广播标准事件（如 subscribe.deleted）。
func (c *HostClient) EmitEvent(ctx context.Context, eventType string, payload map[string]any) error {
	return c.doJSON(ctx, http.MethodPost, "/host/v1/events/emit", PluginEvent{
		Type:    eventType,
		Payload: payload,
	}, nil)
}

// ---------------- 阶段 B：海拉鲁级能力桥客户端 ----------------

// ListDirectories 获取宿主已配置的下载/媒体库目录映射。
func (c *HostClient) ListDirectories(ctx context.Context) ([]DirectoryMapping, error) {
	var out struct {
		Directories []DirectoryMapping `json:"directories"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/directories", nil, &out); err != nil {
		return nil, err
	}
	return out.Directories, nil
}

// ListStorageFiles 列出已配置本地媒体库根目录下的文件。
func (c *HostClient) ListStorageFiles(ctx context.Context, dirPath string) ([]StorageEntry, error) {
	q := url.Values{}
	if dirPath != "" {
		q.Set("path", dirPath)
	}
	var out struct {
		Entries []StorageEntry `json:"entries"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/storage/list?"+q.Encode(), nil, &out); err != nil {
		return nil, err
	}
	return out.Entries, nil
}

// ReadStorageStream 流式读取本地媒体库文件（支持 Range 头）；调用方须负责关闭返回的 ReadCloser。
func (c *HostClient) ReadStorageStream(ctx context.Context, filePath, rangeHeader string) (*http.Response, error) {
	if c == nil || c.socketPath == "" {
		return nil, errors.New("宿主客户端未初始化")
	}
	q := url.Values{}
	if filePath != "" {
		q.Set("path", filePath)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://plugin-host/host/v1/storage/read?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(HeaderPluginToken, c.token)
	req.Header.Set(HeaderMPPluginToken, c.token)
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	client := c.streamClient
	if client == nil {
		client = c.httpClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("读取存储流失败: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		return nil, formatHostForbiddenError(resp, raw)
	}
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		resp.Body.Close()
		return nil, fmt.Errorf("宿主返回错误 (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return resp, nil
}

// WriteStorageFile 向已配置本地媒体库根目录写回字幕、封面或 NFO（使用流式 Multipart 上传，避免 base64 膨胀；宿主强校验扩展名白名单、≤20MB 与根内路径）。
func (c *HostClient) WriteStorageFile(ctx context.Context, target, destPath string, content []byte, overwrite bool) (*StorageWriteResponse, error) {
	if c == nil || c.socketPath == "" {
		return nil, errors.New("宿主客户端未初始化")
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("target", target)
	_ = mw.WriteField("path", destPath)
	if overwrite {
		_ = mw.WriteField("overwrite", "true")
	}
	fw, err := mw.CreateFormFile("file", filepath.Base(destPath))
	if err != nil {
		return nil, err
	}
	if _, err := fw.Write(content); err != nil {
		return nil, err
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://plugin-host/host/v1/storage/write", bytes.NewReader(buf.Bytes()))
	if err != nil {
		return nil, err
	}
	req.Header.Set(HeaderPluginToken, c.token)
	req.Header.Set(HeaderMPPluginToken, c.token)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("调用宿主 POST /host/v1/storage/write 失败: %w", err)
	}
	defer resp.Body.Close()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("读取宿主响应失败: %w", err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, formatHostForbiddenError(resp, rawResp)
	}
	if resp.StatusCode >= 400 {
		var apiErr APIResponse
		if json.Unmarshal(rawResp, &apiErr) == nil && apiErr.Message != "" {
			return nil, fmt.Errorf("宿主返回错误 (%d): %s", resp.StatusCode, apiErr.Message)
		}
		return nil, fmt.Errorf("宿主返回错误 (%d): %s", resp.StatusCode, strings.TrimSpace(string(rawResp)))
	}
	var out StorageWriteResponse
	if err := json.Unmarshal(rawResp, &out); err != nil {
		return nil, fmt.Errorf("解码 storage/write 响应失败: %w", err)
	}
	return &out, nil
}

// RecognizeMedia 调用宿主 NeoLex v2 媒体识别引擎。
func (c *HostClient) RecognizeMedia(ctx context.Context, req MediaRecognizeRequest) (*MediaRecognizeResponse, error) {
	var out MediaRecognizeResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/media/recognize", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetTMDBMetadata 查询复用宿主缓存与代理的 TMDB 元数据（mediaType 为 "movie" 或 "tv"）。
func (c *HostClient) GetTMDBMetadata(ctx context.Context, mediaType string, tmdbID int, language string) (*TMDBMetadataResponse, error) {
	path := fmt.Sprintf("/host/v1/metadata/tmdb/%s/%d", url.PathEscape(strings.TrimSpace(mediaType)), tmdbID)
	if strings.TrimSpace(language) != "" {
		path += "?language=" + url.QueryEscape(strings.TrimSpace(language))
	}
	var out TMDBMetadataResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// TMDBRaw returns original upstream JSON without invoking metadata or correction hooks.
// Credentials and proxy configuration remain entirely on the host.
func (c *HostClient) TMDBRaw(ctx context.Context, resource string, tmdbID, season, episode int) (map[string]any, error) {
	if tmdbID <= 0 || season < 0 || episode < 0 {
		return nil, fmt.Errorf("invalid TMDB resource coordinates")
	}
	path := fmt.Sprintf("/host/v1/metadata/tmdb/tv/%d", tmdbID)
	switch resource {
	case "movie":
		path = fmt.Sprintf("/host/v1/metadata/tmdb/movie/%d", tmdbID)
	case "tv":
	case "season":
		path += fmt.Sprintf("/season/%d", season)
	case "episode":
		if episode <= 0 {
			return nil, fmt.Errorf("episode must be positive")
		}
		path += fmt.Sprintf("/season/%d/episode/%d", season, episode)
	default:
		return nil, fmt.Errorf("unsupported TMDB resource %q", resource)
	}
	var out map[string]any
	if err := c.doJSON(ctx, http.MethodGet, path+"/raw", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// TVDBReference returns normalized official seasons and episodes, never TVDB credentials.
func (c *HostClient) TVDBReference(ctx context.Context, tvdbID int) (map[string]any, error) {
	if tvdbID <= 0 {
		return nil, fmt.Errorf("TVDB ID must be positive")
	}
	var out map[string]any
	if err := c.doJSON(ctx, http.MethodGet, fmt.Sprintf("/host/v1/metadata/tvdb/%d/reference", tvdbID), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// BangumiReference uses the host-configured Bangumi endpoint and proxy. The host
// does not proxy arbitrary plugin-configured endpoints through this capability.
func (c *HostClient) BangumiReference(ctx context.Context, title string) (map[string]any, error) {
	if strings.TrimSpace(title) == "" {
		return nil, fmt.Errorf("Bangumi title is required")
	}
	var out map[string]any
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/metadata/bangumi/reference?title="+url.QueryEscape(title), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetTMDBTVEpisodes 查询 TMDB TV 逐集公开元数据（需要 metadata:read 权限）。
// season 为 nil 时返回全剧各季逐集；非 nil 时仅返回指定季（支持 season=0 特别篇）。
func (c *HostClient) GetTMDBTVEpisodes(ctx context.Context, tmdbID int, season *int) (*TMDBTVEpisodesResponse, error) {
	return c.GetTMDBTVEpisodesWithLanguage(ctx, tmdbID, season, "")
}

// GetTMDBTVEpisodesWithLanguage 查询 TMDB TV 逐集公开元数据并支持可选语言覆盖（需要 metadata:read 权限）。
func (c *HostClient) GetTMDBTVEpisodesWithLanguage(ctx context.Context, tmdbID int, season *int, language string) (*TMDBTVEpisodesResponse, error) {
	if tmdbID <= 0 {
		return nil, errors.New("tmdb_id 必须为正整数")
	}
	q := url.Values{}
	if season != nil {
		if *season < 0 {
			return nil, errors.New("season 必须为非负整数")
		}
		q.Set("season", strconv.Itoa(*season))
	}
	if lang := strings.TrimSpace(language); lang != "" {
		q.Set("language", lang)
	}
	path := fmt.Sprintf("/host/v1/metadata/tmdb/tv/%d/episodes", tmdbID)
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out TMDBTVEpisodesResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	if out.Seasons == nil {
		out.Seasons = []TMDBSeasonEpisodes{}
	}
	if out.Episodes == nil {
		out.Episodes = []TMDBEpisodeItem{}
	}
	return &out, nil
}

// GetDownloadContext 按 download_hash 查询严格脱敏后的只读下载上下文（需要 downloader:read 权限）。
func (c *HostClient) GetDownloadContext(ctx context.Context, hash string) (*DownloadContextResponse, error) {
	cleanHash := strings.TrimSpace(hash)
	if cleanHash == "" {
		return nil, errors.New("download_hash 不能为空")
	}
	path := "/host/v1/download/context?hash=" + url.QueryEscape(cleanHash)
	var out DownloadContextResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListSites 获取宿主脱敏站点列表（不含 Cookie、UA、Token、代理凭据）。
func (c *HostClient) ListSites(ctx context.Context) ([]SiteSummary, error) {
	var out struct {
		Sites []SiteSummary `json:"sites"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/sites", nil, &out); err != nil {
		return nil, err
	}
	return out.Sites, nil
}

// SiteFetch 请求宿主代表指定站点发起受控 HTTP GET/POST 请求（按 target=web|api 自动注入站点 Cookie 或 API Key、UA 与代理，严格同源/路径边界与 SSRF 校验，凭据永不出宿主）。
func (c *HostClient) SiteFetch(ctx context.Context, req SiteFetchRequest) (*SiteFetchResponse, error) {
	var out SiteFetchResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/sites/fetch", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CheckMediaExists 查询媒体库（Emby/Jellyfin/本地快照/近期整理）是否已存在指定影片或各季集数。
func (c *HostClient) CheckMediaExists(ctx context.Context, req MediaExistsRequest) (*MediaExistsResponse, error) {
	var out MediaExistsResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/media/exists", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetDoubanMetadata 通过宿主 DoubanClient（复用代理与缓存）查询豆瓣条目详情。
func (c *HostClient) GetDoubanMetadata(ctx context.Context, doubanID string, mediaType string) (*DoubanMetadataResponse, error) {
	path := fmt.Sprintf("/host/v1/metadata/douban/%s", url.PathEscape(strings.TrimSpace(doubanID)))
	if strings.TrimSpace(mediaType) != "" {
		path += "?type=" + url.QueryEscape(strings.TrimSpace(mediaType))
	}
	var out DoubanMetadataResponse
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// MatchTMDBMetadata 按名称、年份、类型与季数复用宿主 TMDB 凭据与缓存匹配最佳 TMDB 条目详情。
func (c *HostClient) MatchTMDBMetadata(ctx context.Context, req TMDBMatchRequest) (*TMDBMetadataResponse, error) {
	var out TMDBMetadataResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/metadata/tmdb/match", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// FetchRSSFeed 通过宿主网络客户端（可选复用系统 PROXY_HOST，凭据永不出宿主）抓取 RSS XML 内容。
func (c *HostClient) FetchRSSFeed(ctx context.Context, req RSSFetchRequest) (*RSSFetchResponse, error) {
	timeoutSec := req.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 60
	}
	if timeoutSec > 240 {
		timeoutSec = 240
	}
	cli := c.httpClient
	if c != nil && c.transport != nil {
		cli = &http.Client{
			Transport: c.transport,
			Timeout:   time.Duration(timeoutSec+10) * time.Second,
		}
	}
	var out RSSFetchResponse
	if err := c.doJSONWithClient(ctx, cli, http.MethodPost, "/host/v1/metadata/rss-fetch", nil, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CallPlugin 发起跨插件 RPC 调用（需声明并获授权 plugin:call:<target>，且目标插件 exports 导出该动作）。
// 若处于嵌套跨插件调用链路中，会自动沿用入站 CallDepth 以便宿主执行深度上限（4）拦截。
func (c *HostClient) CallPlugin(ctx context.Context, targetPluginID, action string, reqBody any, respOut any) error {
	cleanAction := strings.TrimPrefix(strings.TrimSpace(action), "/")
	path := fmt.Sprintf("/host/v1/plugins/%s/call/%s", url.PathEscape(strings.TrimSpace(targetPluginID)), cleanAction)
	headers := map[string]string{}
	if depth := CallDepthFromContext(ctx); depth > 0 {
		headers[HeaderCallDepth] = strconv.Itoa(depth)
	}
	return c.doJSONWithHeaders(ctx, http.MethodPost, path, headers, reqBody, respOut)
}

// SetSubscribeState 批量暂停或恢复指定订阅（state 为 "R" 或 "S"）。
func (c *HostClient) SetSubscribeState(ctx context.Context, req SetSubscribeStateRequest) (*SetSubscribeStateResponse, error) {
	var out SetSubscribeStateResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/state", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// RemoveSubscribes 按订阅 ID 批量取消订阅。
func (c *HostClient) RemoveSubscribes(ctx context.Context, ids []int64) (*RemoveSubscribesResponse, error) {
	var out RemoveSubscribesResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/subscribes/remove", RemoveSubscribesRequest{IDs: ids}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CheckMediaLibraryExists 查询指定电影或剧集季在媒体库中的存在与完整度。
func (c *HostClient) CheckMediaLibraryExists(ctx context.Context, req MediaLibraryExistsRequest) (*MediaLibraryExistsResponse, error) {
	var out MediaLibraryExistsResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/mediaserver/exists", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetMetadataOptions 获取宿主过滤规则组、下载器名称、存储枚举及代理启用状态（不含任何凭据）。
func (c *HostClient) GetMetadataOptions(ctx context.Context) (*MetadataOptionsResponse, error) {
	var out MetadataOptionsResponse
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/metadata/options", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SearchMedia 复用宿主元数据聚合器按来源/外部 ID/关键词检索标准化影视信息。
func (c *HostClient) SearchMedia(ctx context.Context, req MediaSearchRequest) (*MediaSearchResponse, error) {
	var out MediaSearchResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/metadata/search", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// NetFetch 委托宿主代发受 SSRF 防护保护的外网 HTTP GET/POST 请求（可选走宿主全局代理，代理凭据永不出宿主）。
func (c *HostClient) NetFetch(ctx context.Context, req NetFetchRequest) (*NetFetchResponse, error) {
	var out NetFetchResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/net/fetch", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------------- 轻量只读媒体库聚合、文件目标与沙箱安全封面 ----------------

// ListLibraryMedia 分页查询基于宿主现有记录聚合的只读媒体库作品列表（不触发扫盘，响应不含任何物理路径；需要 metadata:read 权限）。
func (c *HostClient) ListLibraryMedia(ctx context.Context, query LibraryMediaQuery) (*LibraryMediaPage, error) {
	q := url.Values{}
	if t := strings.TrimSpace(query.Type); t != "" {
		q.Set("type", t)
	}
	if kw := strings.TrimSpace(query.Query); kw != "" {
		q.Set("query", kw)
	}
	if query.Page > 0 {
		q.Set("page", strconv.Itoa(query.Page))
	}
	if query.PageSize > 0 {
		q.Set("page_size", strconv.Itoa(query.PageSize))
	}
	path := "/host/v1/library/media"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out LibraryMediaPage
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []LibraryMediaItem{}
	}
	return &out, nil
}

// ListLibraryTargets 分页查询指定作品位于当前授权目录内的文件目标清单（可直接传给 ReadStorageStream；需要 storage:read 权限）。
func (c *HostClient) ListLibraryTargets(ctx context.Context, query LibraryTargetQuery) (*LibraryTargetPage, error) {
	mediaID := strings.TrimSpace(query.MediaID)
	if mediaID == "" {
		return nil, errors.New("media_id 不能为空")
	}
	q := url.Values{}
	if query.Season != nil {
		q.Set("season", strconv.Itoa(*query.Season))
	}
	if query.Page > 0 {
		q.Set("page", strconv.Itoa(query.Page))
	}
	if query.PageSize > 0 {
		q.Set("page_size", strconv.Itoa(query.PageSize))
	}
	path := "/host/v1/library/media/" + url.PathEscape(mediaID) + "/targets"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out LibraryTargetPage
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	if out.Items == nil {
		out.Items = []LibraryTargetItem{}
	}
	return &out, nil
}

// ResolveLibraryArtwork 将受控封面引用解析为可供社区隔离 iframe 直接 <img src> 加载的短时安全只读 URL（需要 metadata:read 权限）。
func (c *HostClient) ResolveLibraryArtwork(ctx context.Context, req ResolveLibraryArtworkRequest) (*ResolveLibraryArtworkResponse, error) {
	var out ResolveLibraryArtworkResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/library/artwork/resolve", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ---------------- 宿主运行时能力探测（免提高 min_core_version 优雅降级） ----------------

// GetHostCapabilities 查询宿主当前版本、协议版本、已启用的特性清单与当前插件已获授权权限。
// 对不支持该端点的老版本宿主（HTTP 404/501），返回包装了 ErrUnsupportedCapability 的错误。
func (c *HostClient) GetHostCapabilities(ctx context.Context) (*HostCapabilitiesResponse, error) {
	var out HostCapabilitiesResponse
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/capabilities", nil, &out); err != nil {
		var stErr *hostStatusError
		if errors.As(err, &stErr) && (stErr.statusCode == http.StatusNotFound || stErr.statusCode == http.StatusNotImplemented) {
			return nil, fmt.Errorf("%w: %v", ErrUnsupportedCapability, err)
		}
		return nil, err
	}
	if out.Features == nil {
		out.Features = []string{}
	}
	return &out, nil
}

// HasHostFeature 便捷探测宿主是否支持指定能力特性；若宿主较老不支持探测端点或调用失败则安全降级返回 false。
func (c *HostClient) HasHostFeature(ctx context.Context, feature string) bool {
	caps, err := c.GetHostCapabilities(ctx)
	if err != nil {
		return false
	}
	return caps.HasFeature(feature)
}

// ---------------- 年度报告三源只读统计客户端（MoviePilot / Emby / Plex） ----------------

// ListAnnualMediaServers 查询宿主已配置的 Emby / Jellyfin / Plex 媒体服概览及脱敏用户列表（需要 mediaserver:read 权限）。
func (c *HostClient) ListAnnualMediaServers(ctx context.Context) ([]AnnualMediaServerOverview, error) {
	var out struct {
		Servers []AnnualMediaServerOverview `json:"servers"`
	}
	if err := c.doJSON(ctx, http.MethodGet, "/host/v1/stats/mediaservers", nil, &out); err != nil {
		return nil, err
	}
	if out.Servers == nil {
		out.Servers = []AnnualMediaServerOverview{}
	}
	return out.Servers, nil
}

// GetMPAnnualStats 请求宿主原地聚合 MoviePilot 年度自动化运维与多云馆藏报告数据。
func (c *HostClient) GetMPAnnualStats(ctx context.Context, query MPAnnualStatsQuery) (*MPAnnualStatsResponse, error) {
	var out MPAnnualStatsResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/stats/mp-annual", query, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetEmbyAnnualStats 请求宿主采集指定 Emby / Jellyfin 实例的年度观影与馆藏报告数据（需要 mediaserver:read 权限）。
func (c *HostClient) GetEmbyAnnualStats(ctx context.Context, query EmbyAnnualStatsQuery) (*EmbyAnnualStatsResponse, error) {
	var out EmbyAnnualStatsResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/mediaserver/emby/annual", query, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetPlexAnnualStats 请求宿主采集指定 Plex 实例的年度观影与 12 分区母带策展报告数据（需要 mediaserver:read 权限）。
func (c *HostClient) GetPlexAnnualStats(ctx context.Context, query PlexAnnualStatsQuery) (*PlexAnnualStatsResponse, error) {
	var out PlexAnnualStatsResponse
	if err := c.doJSON(ctx, http.MethodPost, "/host/v1/mediaserver/plex/annual", query, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
