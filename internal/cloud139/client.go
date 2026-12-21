package cloud139

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type object = map[string]any

type dirCacheEntry struct {
	items     []FileItem
	expiresAt time.Time
}

// Client 封装中国移动云盘全部 API 能力并实现 domain.CloudLinkResolver。
type Client struct {
	storageSlug        string
	httpClient         *http.Client
	uploadHTTPClient   *http.Client
	logger             *slog.Logger
	minRequestInterval time.Duration
	onCredentialUpdate func(Credential)

	authRefreshURL string
	routePolicyURL string
	quotaURL       string
	legacyBaseURL  string
	allowAnyHost   bool

	mu               sync.RWMutex
	cred             Credential
	credGen          uint64
	lastRefreshAt    time.Time
	refreshFailUntil time.Time
	lastRequestAt    time.Time
	throttleMu     sync.Mutex
	readySF        singleflight.Group

	cacheMu   sync.RWMutex
	pathIndex map[string]FileItem
	dirCache  map[string]dirCacheEntry
}

var _ domain.CloudLinkResolver = (*Client)(nil)

// NewClient 构造移动云盘客户端。
func NewClient(cfg Config) *Client {
	slug := strings.TrimSpace(cfg.StorageSlug)
	if slug == "" {
		slug = DefaultStorageSlug
	}
	httpCli := cfg.HTTPClient
	if httpCli == nil {
		httpCli = &http.Client{
			Timeout: 40 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	uploadCli := cfg.UploadHTTPClient
	if uploadCli == nil {
		uploadCli = &http.Client{
			Timeout: 0, // 单片大文件上传由 context 与底层 Dialer 控制
		}
	}
	interval := cfg.MinRequestInterval
	if interval == 0 {
		interval = 180 * time.Millisecond
	}
	if interval < 0 {
		interval = 0
	}
	authURL := strings.TrimSpace(cfg.AuthRefreshURL)
	if authURL == "" {
		authURL = DefaultAuthRefreshURL
	}
	routeURL := strings.TrimSpace(cfg.RoutePolicyURL)
	if routeURL == "" {
		routeURL = DefaultRoutePolicyURL
	}
	quotaURL := strings.TrimSpace(cfg.QuotaURL)
	if quotaURL == "" {
		quotaURL = DefaultQuotaURL
	}
	legacyBase := strings.TrimRight(strings.TrimSpace(cfg.LegacyBaseURL), "/")
	if legacyBase == "" {
		legacyBase = DefaultLegacyBaseURL
	}
	return &Client{
		storageSlug:        slug,
		httpClient:         httpCli,
		uploadHTTPClient:   uploadCli,
		logger:             cfg.Logger,
		minRequestInterval: interval,
		onCredentialUpdate: cfg.OnCredentialUpdate,
		authRefreshURL:     authURL,
		routePolicyURL:     routeURL,
		quotaURL:           quotaURL,
		legacyBaseURL:      legacyBase,
		allowAnyHost:       cfg.AllowAnyHost,
		cred:               Credential{Mode: ModePersonalNew, RootID: RootIDPersonalNew},
		pathIndex:          make(map[string]FileItem),
		dirCache:           make(map[string]dirCacheEntry),
	}
}

// SyncCredential 线程安全热更新移动云盘凭据与运行配置。
func (c *Client) SyncCredential(cred Credential) {
	if c == nil {
		return
	}
	norm := Credential{
		Authorization: NormalizeAuthorization(cred.Authorization),
		Mode:          NormalizeMode(string(cred.Mode)),
		RootID:        strings.TrimSpace(cred.RootID),
		APIHost:       strings.TrimRight(strings.TrimSpace(cred.APIHost), "/"),
		Phone:         strings.TrimSpace(cred.Phone),
		ExpiresAt:     cred.ExpiresAt,
	}
	if norm.RootID == "" {
		norm.RootID = DefaultRootID(norm.Mode)
	}
	if norm.Authorization != "" {
		if _, phone, _, expMs, err := ParseAuthorization(norm.Authorization); err == nil {
			norm.Phone = phone
			if expMs > 0 {
				norm.ExpiresAt = expMs
			}
		}
	}
	c.mu.Lock()
	changedAuth := c.cred.Authorization != norm.Authorization || c.cred.Mode != norm.Mode
	if changedAuth && norm.APIHost == "" {
		// 切换账号或模式时清除旧路由缓存，重新探测
		norm.APIHost = ""
	} else if !changedAuth && norm.APIHost == "" {
		norm.APIHost = c.cred.APIHost
	}
	if changedAuth {
		c.lastRefreshAt = time.Time{}
		c.refreshFailUntil = time.Time{}
		c.credGen++
	} else if c.cred.APIHost != norm.APIHost || c.cred.RootID != norm.RootID {
		c.credGen++
	}
	c.cred = norm
	c.mu.Unlock()
	if changedAuth {
		c.InvalidateCache()
	}
}

// SnapshotCredential 返回当前运行期凭据副本。
func (c *Client) SnapshotCredential() Credential {
	if c == nil {
		return Credential{}
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cred
}

// HasAuth 返回是否已配置移动云盘 Authorization 凭据。
func (c *Client) HasAuth() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return strings.TrimSpace(c.cred.Authorization) != ""
}

// InvalidateCache 清空内存目录与路径索引缓存。
func (c *Client) InvalidateCache() {
	if c == nil {
		return
	}
	c.cacheMu.Lock()
	c.pathIndex = make(map[string]FileItem)
	c.dirCache = make(map[string]dirCacheEntry)
	c.cacheMu.Unlock()
}

func (c *Client) invalidatePathPrefix(cloudPath string) {
	norm := normalizeCloudPath(cloudPath)
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	parent := path.Dir(norm)
	for k := range c.dirCache {
		if k == norm || k == parent || strings.HasPrefix(k, norm+"/") {
			delete(c.dirCache, k)
		}
	}
	for k := range c.pathIndex {
		if k == norm || strings.HasPrefix(k, norm+"/") {
			delete(c.pathIndex, k)
		}
	}
}

func (c *Client) waitThrottle(ctx context.Context) error {
	if c.minRequestInterval <= 0 {
		return nil
	}
	c.throttleMu.Lock()
	wait := time.Until(c.lastRequestAt.Add(c.minRequestInterval))
	if wait <= 0 {
		c.lastRequestAt = time.Now()
		c.throttleMu.Unlock()
		return nil
	}
	c.lastRequestAt = c.lastRequestAt.Add(c.minRequestInterval)
	c.throttleMu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (c *Client) snapshotCredentialWithGen() (Credential, uint64) {
	if c == nil {
		return Credential{}, 0
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cred, c.credGen
}

func credentialReadyKey(cred Credential, gen uint64) string {
	sum := sha256.Sum256([]byte(cred.Authorization))
	return fmt.Sprintf("ready:%d:%s:%s", gen, cred.Mode, hex.EncodeToString(sum[:8]))
}

// ensureReady 校验当前凭据、在 15 天窗口自动续期并按需探测个人云 api_host。
func (c *Client) ensureReady(ctx context.Context) (Credential, error) {
	const maxReloadAttempts = 4
	for attempt := 0; attempt < maxReloadAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return Credential{}, err
		}
		cur, gen := c.snapshotCredentialWithGen()
		if cur.Authorization == "" {
			return cur, ErrNotConfigured
		}
		sfKey := credentialReadyKey(cur, gen)
		resVal, err, _ := c.readySF.Do(sfKey, func() (any, error) {
			snap, snapGen := c.snapshotCredentialWithGen()
			// 若在进入 flight 前凭据已被热切换，仍以本次 flight 绑定的 cur 快照或当前新快照做一次原子校验
			if snapGen != gen {
				snap = cur
			}
			opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			updated, changed, rerr := c.prepareCredential(opCtx, snap, true)
			if rerr != nil {
				return nil, rerr
			}
			if changed {
				shouldPersist := false
				c.mu.Lock()
				// 仅当期间未被 SyncCredential 热替换为新账号/新凭据时才回写，防止旧请求覆盖新配置
				if c.credGen == gen && c.cred.Authorization == snap.Authorization && c.cred.Mode == snap.Mode {
					c.cred = updated
					shouldPersist = true
				}
				c.mu.Unlock()
				if shouldPersist && c.onCredentialUpdate != nil {
					c.onCredentialUpdate(updated)
				}
			}
			return updated, nil
		})
		if err != nil {
			return Credential{}, err
		}
		if err := ctx.Err(); err != nil {
			return Credential{}, err
		}
		after, afterGen := c.snapshotCredentialWithGen()
		if afterGen != gen {
			// 在途期间发生凭据热切换：不得复用旧 flight 的未探测新凭据，针对新 generation 重新 prepare
			continue
		}
		if updated, ok := resVal.(Credential); ok && after.APIHost == "" && updated.APIHost != "" {
			return updated, nil
		}
		return after, nil
	}
	return Credential{}, fmt.Errorf("cloud139: 凭据频繁热切换导致就绪探测未收敛")
}

func (c *Client) prepareCredential(ctx context.Context, cred Credential, applyThrottle bool) (Credential, bool, error) {
	normAuth := NormalizeAuthorization(cred.Authorization)
	prefix, phone, token, expMs, err := ParseAuthorization(normAuth)
	if err != nil {
		return cred, false, err
	}
	changed := false
	if cred.Authorization != normAuth {
		cred.Authorization = normAuth
		changed = true
	}
	if cred.Mode == "" {
		cred.Mode = ModePersonalNew
		changed = true
	}
	if cred.RootID == "" {
		cred.RootID = DefaultRootID(cred.Mode)
		changed = true
	}
	if cred.Phone != phone {
		cred.Phone = phone
		changed = true
	}
	if expMs > 0 && cred.ExpiresAt != expMs {
		cred.ExpiresAt = expMs
		changed = true
	}

	now := time.Now()
	if expMs > 0 {
		if expMs < now.UnixMilli() {
			return cred, changed, ErrAuthExpired
		}
		if expMs < now.Add(15*24*time.Hour).UnixMilli() {
			shouldRefresh := true
			if applyThrottle {
				c.mu.RLock()
				inCooldown := !c.refreshFailUntil.IsZero() && now.Before(c.refreshFailUntil)
				shouldRefresh = !inCooldown && (c.lastRefreshAt.IsZero() || time.Since(c.lastRefreshAt) >= time.Hour)
				c.mu.RUnlock()
			}
			if shouldRefresh {
				newAuth, newExpMs, rerr := c.refreshAuthToken(ctx, prefix, phone, token)
				if rerr != nil {
					if c.logger != nil {
						c.logger.WarnContext(ctx, "移动云盘 Authorization 提前续期失败，暂继续使用未过期原凭据并进入 10 分钟退避",
							"phone", MaskPhone(phone), "error", rerr.Error())
					}
					if applyThrottle {
						c.mu.Lock()
						c.refreshFailUntil = time.Now().Add(10 * time.Minute)
						c.mu.Unlock()
						// 原凭据尚未过期，提前续期抖动不得阻断正常浏览、直链与上传业务
					} else {
						return cred, changed, rerr
					}
				} else {
					cred.Authorization = newAuth
					if newExpMs > 0 {
						cred.ExpiresAt = newExpMs
					}
					changed = true
					if applyThrottle {
						c.mu.Lock()
						c.lastRefreshAt = time.Now()
						c.refreshFailUntil = time.Time{}
						c.mu.Unlock()
					}
					if c.logger != nil {
						c.logger.InfoContext(ctx, "移动云盘 Authorization 已自动续期", "phone", MaskPhone(phone))
					}
				}
			}
		}
	}

	if cred.Mode == ModePersonalNew && strings.TrimSpace(cred.APIHost) == "" {
		apiHost, rerr := c.discoverAPIHost(ctx, cred)
		if rerr != nil {
			return cred, changed, rerr
		}
		cred.APIHost = apiHost
		changed = true
	}
	return cred, changed, nil
}

func (c *Client) refreshAuthToken(ctx context.Context, prefix, phone, token string) (string, int64, error) {
	var escToken, escPhone bytes.Buffer
	_ = xml.EscapeText(&escToken, []byte(token))
	_ = xml.EscapeText(&escPhone, []byte(phone))
	xmlBody := "<root><token>" + escToken.String() + "</token><account>" + escPhone.String() + "</account><clienttype>656</clienttype></root>"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.authRefreshURL, strings.NewReader(xmlBody))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/xml")
	req.Header.Set("User-Agent", "Mozilla/5.0")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", 0, wrapNetworkError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", 0, httpStatusError(resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	var parsed struct {
		Return string `xml:"return"`
		Token  string `xml:"token"`
	}
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return "", 0, &CloudError{Kind: "protocol", Code: "refresh_decode", Message: "移动云盘续期接口返回格式异常"}
	}
	if parsed.Return != "0" || strings.TrimSpace(parsed.Token) == "" {
		return "", 0, &CloudError{Kind: "credentials", Code: "refresh_rejected", Message: "移动云盘续期未成功，请重新从官网获取 Authorization"}
	}
	newToken := strings.TrimSpace(parsed.Token)
	var newExpMs int64
	if origParts := strings.Split(token, "|"); len(origParts) >= 4 {
		renewedParts := strings.Split(newToken, "|")
		if len(renewedParts) < 4 {
			return "", 0, &CloudError{Kind: "protocol", Code: "refresh_shape", Message: "移动云盘续期返回令牌格式异常，已保留原凭据"}
		}
		exp, perr := strconv.ParseInt(renewedParts[3], 10, 64)
		if perr != nil || exp <= 0 {
			return "", 0, &CloudError{Kind: "protocol", Code: "refresh_shape", Message: "移动云盘续期返回过期时间异常，已保留原凭据"}
		}
		newExpMs = exp
	}
	newAuth := base64.StdEncoding.EncodeToString([]byte(prefix + ":" + phone + ":" + newToken))
	return newAuth, newExpMs, nil
}

func (c *Client) discoverAPIHost(ctx context.Context, cred Credential) (string, error) {
	payload := object{
		"userInfo": object{
			"userType":    1,
			"accountType": 1,
			"accountName": cred.Phone,
		},
		"modAddrType": 1,
	}
	r, err := c.mobileDo(ctx, cred.Authorization, c.routePolicyURL, payload, true)
	if err != nil {
		return "", err
	}
	for _, v := range arrVal(objVal(r["data"])["routePolicyList"]) {
		entry := objVal(v)
		if strVal(entry["modName"]) == "personal" {
			u := strVal(entry["httpsUrl"])
			valid, verr := ValidateAPIHost(u, c.allowAnyHost)
			if verr == nil && valid != "" {
				return valid, nil
			}
		}
	}
	return "", &CloudError{Kind: "configuration", Code: "route_missing", Message: "移动云盘未返回个人云路由，请确认所选个人云版本"}
}

func (c *Client) mobileDo(ctx context.Context, authBase64, rawURL string, body any, retryRead bool) (object, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	attempts := 1
	if retryRead {
		attempts = 3
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			backoff := 300 * time.Millisecond << (attempt - 1)
			var ce *CloudError
			if errors.As(lastErr, &ce) && ce.RetryAfter > 0 {
				backoff = min(ce.RetryAfter, 5*time.Second)
			}
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		out, derr := c.mobileDoOnce(ctx, authBase64, rawURL, raw)
		if derr == nil {
			return out, nil
		}
		lastErr = derr
		var ce *CloudError
		if !retryRead || !errors.As(derr, &ce) || !ce.Retryable {
			return nil, derr
		}
	}
	return nil, lastErr
}

func (c *Client) mobileDoOnce(ctx context.Context, authBase64, rawURL string, rawBody []byte) (object, error) {
	if err := c.waitThrottle(ctx); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(rawBody))
	if err != nil {
		return nil, &CloudError{Kind: "configuration", Code: "invalid_url", Message: "无效的移动云盘接口地址"}
	}
	req.Header = buildMobileHeaders(authBase64, rawBody, time.Now())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, wrapNetworkError(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, httpStatusError(resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if err != nil {
		return nil, wrapNetworkError(err)
	}
	if len(b) > 4<<20 {
		return nil, &CloudError{Kind: "protocol", Code: "response_too_large", Message: "移动云盘响应体积过大"}
	}
	var out object
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if dec.Decode(&out) != nil || out == nil {
		return nil, &CloudError{Kind: "protocol", Code: "invalid_json", Message: "移动云盘响应格式异常"}
	}
	var trailing any
	if dec.Decode(&trailing) != io.EOF {
		return nil, &CloudError{Kind: "protocol", Code: "trailing_data", Message: "移动云盘响应包含非法尾随数据"}
	}
	if err := mobileResponseError(out); err != nil {
		return nil, err
	}
	return out, nil
}

func mobileResponseError(r object) error {
	success, ok := r["success"].(bool)
	if !ok {
		return &CloudError{Kind: "protocol", Code: "missing_success", Message: "移动云盘响应缺少明确的 success 状态"}
	}
	if success {
		return nil
	}
	code := safeBusinessCode(r["code"])
	if code == "" || code == "0" || code == "200" || code == "S_OK" {
		return &CloudError{Kind: "protocol", Code: "invalid_business_code", Message: "移动云盘失败响应缺少有效业务码"}
	}
	msg := strings.TrimSpace(strVal(r["message"]))
	if msg == "" {
		msg = fmt.Sprintf("移动云盘已拒绝请求（业务码 %s），请核对凭据、文件名或账号状态", code)
	} else {
		msg = fmt.Sprintf("移动云盘拒绝请求（%s）：%s", code, msg)
	}
	return &CloudError{
		Kind:          "other",
		Code:          code,
		WriteRejected: true,
		Message:       msg,
	}
}

// TestConnection 测试给定临时凭据（若 nil 则测当前运行期凭据）的连通性、路由与空间配额。
func (c *Client) TestConnection(ctx context.Context, override *Credential) (*QuotaInfo, error) {
	var cred Credential
	if override != nil && strings.TrimSpace(override.Authorization) != "" {
		cred = *override
		cred.Mode = NormalizeMode(string(cred.Mode))
		if cred.RootID == "" {
			cred.RootID = DefaultRootID(cred.Mode)
		}
		var err error
		cred, _, err = c.prepareCredential(ctx, cred, false)
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		cred, err = c.ensureReady(ctx)
		if err != nil {
			return nil, err
		}
	}

	info, err := c.fetchQuotaWithCred(ctx, cred)
	if err != nil {
		return nil, err
	}
	// 顺带验证根目录可读性（仅拉第一页）
	if _, lerr := c.listDirWithCred(ctx, cred, cred.RootID, "/", 1); lerr != nil {
		return nil, lerr
	}
	return info, nil
}

// Quota 查询当前移动云盘账号状态与存储配额。
func (c *Client) Quota(ctx context.Context) (*QuotaInfo, error) {
	if !c.HasAuth() {
		return &QuotaInfo{Configured: false, Mode: ModePersonalNew}, nil
	}
	cred, err := c.ensureReady(ctx)
	if err != nil {
		return nil, err
	}
	return c.fetchQuotaWithCred(ctx, cred)
}

func (c *Client) fetchQuotaWithCred(ctx context.Context, cred Credential) (*QuotaInfo, error) {
	info := &QuotaInfo{
		Configured:  true,
		Mode:        cred.Mode,
		Phone:       cred.Phone,
		PhoneMasked: MaskPhone(cred.Phone),
		APIHost:     cred.APIHost,
		ExpiresAt:   cred.ExpiresAt,
		RootID:      cred.RootID,
	}
	if cred.ExpiresAt > 0 {
		rem := time.Until(time.UnixMilli(cred.ExpiresAt))
		if rem > 0 {
			info.ExpiresInDays = int(rem.Hours() / 24)
		}
	}
	res, err := c.mobileDo(ctx, cred.Authorization, c.quotaURL, object{}, true)
	if err != nil {
		return nil, err
	}
	data := objVal(res["data"])
	totalMB := numVal(data["diskSize"])
	freeMB := numVal(data["freeDiskSize"])
	_, hasFree := data["freeDiskSize"]
	if totalMB > 0 && hasFree && freeMB >= 0 && freeMB <= totalMB && totalMB < (1<<42) {
		info.Total = totalMB * 1024 * 1024
		info.Available = freeMB * 1024 * 1024
		info.Used = info.Total - info.Available
		info.TotalFormat = FormatBytes(info.Total)
		info.UsedFormat = FormatBytes(info.Used)
		info.RemainFormat = FormatBytes(info.Available)
	}
	return info, nil
}

// ListDir 完整列举指定移动云盘目录的直接子项，并回写内存路径索引。
func (c *Client) ListDir(ctx context.Context, parentID, parentPath string) ([]FileItem, error) {
	cred, err := c.ensureReady(ctx)
	if err != nil {
		return nil, err
	}
	normPath := normalizeCloudPath(parentPath)
	pid := strings.TrimSpace(parentID)
	if pid == "" {
		if normPath == "/" {
			pid = cred.RootID
		} else {
			item, gerr := c.GetItemStrict(ctx, normPath)
			if gerr != nil {
				return nil, gerr
			}
			if !item.IsDir {
				return nil, fmt.Errorf("cloud139: 路径不是目录: %s", normPath)
			}
			pid = item.FileID
		}
	}
	items, err := c.listDirWithCred(ctx, cred, pid, normPath, 0)
	if err != nil {
		return nil, err
	}
	c.cacheDirListing(normPath, items)
	return items, nil
}

func (c *Client) listDirWithCred(ctx context.Context, cred Credential, parentID, parentPath string, maxPages int) ([]FileItem, error) {
	normParent := normalizeCloudPath(parentPath)
	if parentID == "" {
		parentID = cred.RootID
	}
	items := make([]FileItem, 0, 64)
	seenIDs := make(map[string]bool)
	seenCursors := make(map[string]bool)
	cursor := ""
	offset := 0
	expectedTotal := int64(-1)

	for page := 0; page < 10000; page++ {
		var (
			r           object
			err         error
			rows        []any
			nextCursor  string
			total       int64
			cursorBased bool
		)
		if cred.Mode == ModePersonalOld {
			r, err = c.mobileDo(ctx, cred.Authorization, c.legacyBaseURL+"/orchestration/personalCloud/catalog/v1.0/getDisk", object{
				"catalogID":       parentID,
				"sortDirection":   1,
				"startNumber":     offset + 1,
				"endNumber":       offset + 100,
				"filterType":      0,
				"catalogSortType": 0,
				"contentSortType": 0,
				"commonAccountInfo": object{
					"account":     cred.Phone,
					"accountType": 1,
				},
			}, true)
			if err != nil {
				return nil, err
			}
			data := objVal(objVal(r["data"])["getDiskResult"])
			dirs, dirOK := data["catalogList"].([]any)
			files, fileOK := data["contentList"].([]any)
			if !dirOK || !fileOK {
				return nil, &CloudError{Kind: "protocol", Code: "missing_disk_list", Message: "移动旧版个人云目录响应缺少有效列表"}
			}
			rows = append(dirs, files...)
			t, terr := strconv.ParseInt(strVal(data["nodeCount"]), 10, 64)
			if terr != nil || t < 0 {
				return nil, &CloudError{Kind: "protocol", Code: "missing_total", Message: "移动旧版个人云目录响应缺少有效总数"}
			}
			total = t
		} else {
			cursorBased = true
			r, err = c.mobileDo(ctx, cred.Authorization, cred.APIHost+"/file/list", object{
				"imageThumbnailStyleList": []string{"Small"},
				"orderBy":                 "updated_at",
				"orderDirection":          "DESC",
				"pageInfo": object{
					"pageCursor": cursor,
					"pageSize":   100,
				},
				"parentFileId": parentID,
			}, true)
			if err != nil {
				return nil, err
			}
			data := objVal(r["data"])
			var ok bool
			rows, ok = data["items"].([]any)
			if !ok {
				return nil, &CloudError{Kind: "protocol", Code: "missing_items", Message: "移动云盘目录响应缺少有效条目列表"}
			}
			rawCursor, present := data["nextPageCursor"]
			if !present {
				return nil, &CloudError{Kind: "protocol", Code: "missing_cursor", Message: "移动云盘目录响应缺少分页游标"}
			}
			if rawCursor == nil {
				nextCursor = ""
			} else if cs, isStr := rawCursor.(string); isStr {
				nextCursor = cs
			} else {
				return nil, &CloudError{Kind: "protocol", Code: "invalid_cursor", Message: "移动云盘目录响应分页游标类型无效"}
			}
		}

		for _, v := range rows {
			entry := objVal(v)
			var fi FileItem
			if cred.Mode == ModePersonalOld {
				if cid := strVal(entry["catalogID"]); cid != "" {
					fi = FileItem{
						Storage:    c.storageSlug,
						FileID:     cid,
						ParentID:   parentID,
						Name:       strVal(entry["catalogName"]),
						IsDir:      true,
						ModifyTime: parseMobileTime(strVal(entry["updateTime"])),
					}
				} else {
					name := strVal(entry["contentName"])
					fi = FileItem{
						Storage:    c.storageSlug,
						FileID:     strVal(entry["contentID"]),
						ParentID:   parentID,
						Name:       name,
						Size:       numVal(entry["contentSize"]),
						IsDir:      false,
						Extension:  strings.TrimPrefix(path.Ext(name), "."),
						ModifyTime: parseMobileTime(strVal(entry["updateTime"])),
					}
				}
			} else {
				name := strVal(entry["name"])
				isDir := strVal(entry["type"]) == "folder"
				ext := ""
				if !isDir {
					ext = strings.TrimPrefix(path.Ext(name), ".")
				}
				fi = FileItem{
					Storage:    c.storageSlug,
					FileID:     strVal(entry["fileId"]),
					ParentID:   parentID,
					Name:       name,
					Size:       numVal(entry["size"]),
					IsDir:      isDir,
					Extension:  ext,
					ModifyTime: parseMobileTime(strVal(entry["updatedAt"])),
					SHA256:     strVal(entry["contentHash"]),
				}
			}
			if fi.FileID == "" || fi.Name == "" {
				return nil, &CloudError{Kind: "protocol", Code: "incomplete_entry", Message: "移动云盘目录返回了缺少 ID 或名称的条目"}
			}
			if seenIDs[fi.FileID] {
				return nil, &CloudError{Kind: "protocol", Code: "duplicate_entry", Message: "移动云盘目录分页包含重复条目，请重试"}
			}
			seenIDs[fi.FileID] = true
			if normParent == "/" {
				fi.Path = "/" + fi.Name
			} else {
				fi.Path = normParent + "/" + fi.Name
			}
			items = append(items, fi)
		}

		offset += len(rows)
		if maxPages > 0 && page+1 >= maxPages {
			return items, nil
		}
		if cursorBased {
			if nextCursor == "" {
				return items, nil
			}
			if seenCursors[nextCursor] || len(rows) == 0 {
				return nil, &CloudError{Kind: "protocol", Code: "cursor_loop", Message: "移动云盘分页游标重复或无进展，已停止扫描"}
			}
			seenCursors[nextCursor] = true
			cursor = nextCursor
		} else {
			if expectedTotal >= 0 && expectedTotal != total {
				return nil, &CloudError{Kind: "protocol", Code: "total_changed", Message: "移动云盘目录总数在扫描期间发生变化，请重试"}
			}
			expectedTotal = total
			if int64(len(items)) == total {
				return items, nil
			}
			if int64(len(items)) > total || len(rows) == 0 {
				return nil, &CloudError{Kind: "protocol", Code: "pagination_mismatch", Message: "移动云盘目录分页提前结束或超出总数"}
			}
		}
	}
	return nil, &CloudError{Kind: "protocol", Code: "page_limit", Message: "移动云盘目录超过分页上限"}
}

func (c *Client) cacheDirListing(dirPath string, items []FileItem) {
	norm := normalizeCloudPath(dirPath)
	copied := make([]FileItem, len(items))
	copy(copied, items)
	c.cacheMu.Lock()
	c.dirCache[norm] = dirCacheEntry{
		items:     copied,
		expiresAt: time.Now().Add(45 * time.Second),
	}
	for _, it := range copied {
		c.pathIndex[normalizeCloudPath(it.Path)] = it
	}
	c.cacheMu.Unlock()
}

func (c *Client) cachedDirItems(dirPath string) ([]FileItem, bool) {
	norm := normalizeCloudPath(dirPath)
	c.cacheMu.RLock()
	entry, ok := c.dirCache[norm]
	c.cacheMu.RUnlock()
	if !ok || time.Now().After(entry.expiresAt) {
		return nil, false
	}
	out := make([]FileItem, len(entry.items))
	copy(out, entry.items)
	return out, true
}

// LookupCachedItemByID 从客户端内存目录/路径缓存中按 fileID 检索节点信息（含真实 IsDir 标记）。
func (c *Client) LookupCachedItemByID(fileID string) (*FileItem, bool) {
	if c == nil {
		return nil, false
	}
	fid := strings.TrimSpace(fileID)
	if fid == "" {
		return nil, false
	}
	c.cacheMu.RLock()
	defer c.cacheMu.RUnlock()
	for _, it := range c.pathIndex {
		if it.FileID == fid {
			cp := it
			return &cp, true
		}
	}
	for _, entry := range c.dirCache {
		for _, it := range entry.items {
			if it.FileID == fid {
				cp := it
				return &cp, true
			}
		}
	}
	return nil, false
}

// ProbeIsDirByID 在移动云盘旧版个人云模式下按 fileID 探测节点是否为目录：
// 先查本地缓存，未命中时调用 getDisk(catalogID=fileID) 确认目录合法性，避免对目录误调 content 接口产生假成功。
func (c *Client) ProbeIsDirByID(ctx context.Context, fileID string) (isDir bool, known bool) {
	if c == nil {
		return false, false
	}
	fid := strings.TrimSpace(fileID)
	if fid == "" {
		return false, false
	}
	if cached, ok := c.LookupCachedItemByID(fid); ok && cached != nil {
		return cached.IsDir, true
	}
	cred, err := c.ensureReady(ctx)
	if err != nil {
		return false, false
	}
	if cred.Mode != ModePersonalOld {
		return false, false
	}
	r, err := c.mobileDo(ctx, cred.Authorization, c.legacyBaseURL+"/orchestration/personalCloud/catalog/v1.0/getDisk", object{
		"catalogID":       fid,
		"sortDirection":   1,
		"startNumber":     1,
		"endNumber":       1,
		"filterType":      0,
		"catalogSortType": 0,
		"contentSortType": 0,
		"commonAccountInfo": object{
			"account":     cred.Phone,
			"accountType": 1,
		},
	}, true)
	if err != nil {
		return false, false
	}
	data := objVal(objVal(r["data"])["getDiskResult"])
	_, dirOK := data["catalogList"].([]any)
	_, fileOK := data["contentList"].([]any)
	if dirOK && fileOK {
		return true, true
	}
	return false, false
}

// GetItemStrict 按绝对云盘路径逐段精确定位文件或目录，不存在时返回 ErrNotFound。
func (c *Client) GetItemStrict(ctx context.Context, cloudPath string) (*FileItem, error) {
	cred, err := c.ensureReady(ctx)
	if err != nil {
		return nil, err
	}
	norm := normalizeCloudPath(cloudPath)
	if norm == "/" {
		return &FileItem{
			Storage: c.storageSlug,
			FileID:  cred.RootID,
			Name:    "/",
			Path:    "/",
			IsDir:   true,
		}, nil
	}

	segs := strings.Split(strings.TrimPrefix(norm, "/"), "/")
	curID := cred.RootID
	curPath := "/"

	for idx, seg := range segs {
		if seg == "" {
			continue
		}
		nextPath := "/" + seg
		if curPath != "/" {
			nextPath = curPath + "/" + seg
		}

		// 优先尝试当前目录的短时缓存
		items, hit := c.cachedDirItems(curPath)
		if !hit {
			var lerr error
			items, lerr = c.listDirWithCred(ctx, cred, curID, curPath, 0)
			if lerr != nil {
				return nil, lerr
			}
			c.cacheDirListing(curPath, items)
		}

		var matched *FileItem
		for i := range items {
			if items[i].Name == seg {
				cp := items[i]
				matched = &cp
				break
			}
		}
		if matched == nil && hit {
			// 缓存未命中时回源刷新一次确认真实不存在
			fresh, lerr := c.listDirWithCred(ctx, cred, curID, curPath, 0)
			if lerr != nil {
				return nil, lerr
			}
			c.cacheDirListing(curPath, fresh)
			for i := range fresh {
				if fresh[i].Name == seg {
					cp := fresh[i]
					matched = &cp
					break
				}
			}
		}
		if matched == nil {
			return nil, ErrNotFound
		}
		if idx < len(segs)-1 && !matched.IsDir {
			return nil, ErrNotFound
		}
		curID = matched.FileID
		curPath = nextPath
		if idx == len(segs)-1 {
			return matched, nil
		}
	}
	return nil, ErrNotFound
}

// EnsureFolder 逐级确保云端目录存在，缺失时按需创建并返回最终目录节点。
func (c *Client) EnsureFolder(ctx context.Context, cloudDir string) (*FileItem, error) {
	cred, err := c.ensureReady(ctx)
	if err != nil {
		return nil, err
	}
	norm := normalizeCloudPath(cloudDir)
	if norm == "/" {
		return &FileItem{
			Storage: c.storageSlug,
			FileID:  cred.RootID,
			Name:    "/",
			Path:    "/",
			IsDir:   true,
		}, nil
	}

	segs := strings.Split(strings.TrimPrefix(norm, "/"), "/")
	curID := cred.RootID
	curPath := "/"
	var curItem FileItem

	for _, seg := range segs {
		if seg == "" {
			continue
		}
		nextPath := "/" + seg
		if curPath != "/" {
			nextPath = curPath + "/" + seg
		}

		items, hit := c.cachedDirItems(curPath)
		if !hit {
			var lerr error
			items, lerr = c.listDirWithCred(ctx, cred, curID, curPath, 0)
			if lerr != nil {
				return nil, lerr
			}
			c.cacheDirListing(curPath, items)
		}

		var found *FileItem
		for i := range items {
			if items[i].Name == seg {
				if !items[i].IsDir {
					return nil, fmt.Errorf("cloud139: 路径 %s 已存在同名文件，无法创建目录", nextPath)
				}
				cp := items[i]
				found = &cp
				break
			}
		}
		if found == nil && hit {
			fresh, lerr := c.listDirWithCred(ctx, cred, curID, curPath, 0)
			if lerr != nil {
				return nil, lerr
			}
			c.cacheDirListing(curPath, fresh)
			for i := range fresh {
				if fresh[i].Name == seg {
					if !fresh[i].IsDir {
						return nil, fmt.Errorf("cloud139: 路径 %s 已存在同名文件，无法创建目录", nextPath)
					}
					cp := fresh[i]
					found = &cp
					break
				}
			}
		}

		if found == nil {
			created, cerr := c.createSingleFolder(ctx, cred, curID, curPath, seg)
			if cerr != nil {
				return nil, cerr
			}
			found = created
		}
		curID = found.FileID
		curPath = nextPath
		curItem = *found
	}
	return &curItem, nil
}

func (c *Client) createSingleFolder(ctx context.Context, cred Credential, parentID, parentPath, name string) (*FileItem, error) {
	if cred.Mode == ModePersonalOld {
		_, err := c.mobileDo(ctx, cred.Authorization, c.legacyBaseURL+"/orchestration/personalCloud/catalog/v1.0/createCatalogExt", object{
			"createCatalogExtReq": object{
				"parentCatalogID": parentID,
				"newCatalogName":  name,
				"commonAccountInfo": object{
					"account":     cred.Phone,
					"accountType": 1,
				},
			},
		}, false)
		if err != nil {
			return nil, err
		}
	} else {
		res, err := c.mobileDo(ctx, cred.Authorization, cred.APIHost+"/file/create", object{
			"parentFileId":   parentID,
			"name":           name,
			"description":    "",
			"type":           "folder",
			"fileRenameMode": "refuse",
		}, false)
		if err != nil {
			// 若并发创建导致同名冲突，下面重新列目录确认即可
			var ce *CloudError
			if !errors.As(err, &ce) || !ce.WriteRejected {
				return nil, err
			}
		} else {
			d := objVal(res["data"])
			if retName := strVal(d["name"]); retName != "" && retName != name {
				return nil, fmt.Errorf("cloud139: 移动云盘返回了改名目录 %q（期望 %q），已停止操作", retName, name)
			}
			if fid := strVal(d["fileId"]); fid != "" {
				c.invalidatePathPrefix(parentPath)
				nextPath := "/" + name
				if parentPath != "/" {
					nextPath = parentPath + "/" + name
				}
				return &FileItem{
					Storage:  c.storageSlug,
					FileID:   fid,
					ParentID: parentID,
					Name:     name,
					Path:     nextPath,
					IsDir:    true,
				}, nil
			}
		}
	}

	c.invalidatePathPrefix(parentPath)
	fresh, err := c.listDirWithCred(ctx, cred, parentID, parentPath, 0)
	if err != nil {
		return nil, err
	}
	c.cacheDirListing(parentPath, fresh)
	for i := range fresh {
		if fresh[i].Name == name && fresh[i].IsDir {
			cp := fresh[i]
			return &cp, nil
		}
	}
	return nil, fmt.Errorf("cloud139: 创建目录 %s 后未能确认结果", name)
}

// cloud139BatchOpChunkSize 限制移动云盘单次批量移动/回收站提交的 ID 上限。
const cloud139BatchOpChunkSize = 50

// isProtectedRootID 判断给定节点 ID 是否为移动云盘根目录（含空字符串、"/"、"0"、默认根常量及当前凭据 RootID）。
func isProtectedRootID(rawID string, cred Credential) bool {
	id := strings.TrimSpace(rawID)
	if id == "" || id == "/" || id == "0" || id == RootIDPersonalNew || id == RootIDPersonalOld {
		return true
	}
	if rootID := strings.TrimSpace(cred.RootID); rootID != "" && id == rootID {
		return true
	}
	return false
}

func sanitizeCloud139BatchIDs(fileIDs []string, cred Credential) ([]string, error) {
	if len(fileIDs) == 0 {
		return nil, errors.New("cloud139: 缺少云端文件 ID")
	}
	seen := make(map[string]struct{}, len(fileIDs))
	clean := make([]string, 0, len(fileIDs))
	for _, raw := range fileIDs {
		id := strings.TrimSpace(raw)
		if isProtectedRootID(id, cred) {
			return nil, errors.New("cloud139: 禁止对云盘根目录或空 fileID 执行该操作")
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		clean = append(clean, id)
	}
	if len(clean) == 0 {
		return nil, errors.New("cloud139: 缺少有效的云端文件 ID")
	}
	return clean, nil
}

// Rename 重命名移动云盘文件或目录（严格拦截根目录与非法名称）。
func (c *Client) Rename(ctx context.Context, fileID, newName string, isDir bool) error {
	fid := strings.TrimSpace(fileID)
	name := strings.TrimSpace(newName)
	if fid == "" || name == "" {
		return errors.New("cloud139: 重命名缺少 fileID 或目标名称")
	}
	if name == "." || name == ".." || strings.ContainsAny(name, `/\`) || strings.ContainsRune(name, '\x00') {
		return errors.New("cloud139: 目标文件名不合法")
	}
	if isProtectedRootID(fid, c.SnapshotCredential()) {
		return errors.New("cloud139: 禁止重命名移动云盘根目录")
	}
	cred, err := c.ensureReady(ctx)
	if err != nil {
		return err
	}
	if isProtectedRootID(fid, cred) {
		return errors.New("cloud139: 禁止重命名移动云盘根目录")
	}
	if cred.Mode == ModePersonalOld {
		if isDir {
			_, err = c.mobileDo(ctx, cred.Authorization, c.legacyBaseURL+"/orchestration/personalCloud/catalog/v1.0/updateCatalogInfo", object{
				"catalogID":   fid,
				"catalogName": name,
				"commonAccountInfo": object{
					"account":     cred.Phone,
					"accountType": 1,
				},
			}, false)
		} else {
			_, err = c.mobileDo(ctx, cred.Authorization, c.legacyBaseURL+"/orchestration/personalCloud/content/v1.0/updateContentInfo", object{
				"contentID":   fid,
				"contentName": name,
				"commonAccountInfo": object{
					"account":     cred.Phone,
					"accountType": 1,
				},
			}, false)
		}
	} else {
		_, err = c.mobileDo(ctx, cred.Authorization, cred.APIHost+"/file/update", object{
			"fileId":   fid,
			"fileName": name,
		}, false)
	}
	if err == nil {
		c.InvalidateCache()
	}
	return err
}

// Move 将移动云盘文件或目录移动到目标父目录（仅新版个人云支持，严格拦截根目录并按上限自动分块）。
func (c *Client) Move(ctx context.Context, fileIDs []string, targetDirID string) error {
	destID := strings.TrimSpace(targetDirID)
	if len(fileIDs) == 0 || destID == "" {
		return errors.New("cloud139: 移动缺少 fileIDs 或目标目录 ID")
	}
	if _, err := sanitizeCloud139BatchIDs(fileIDs, c.SnapshotCredential()); err != nil {
		return err
	}
	cred, err := c.ensureReady(ctx)
	if err != nil {
		return err
	}
	cleanIDs, err := sanitizeCloud139BatchIDs(fileIDs, cred)
	if err != nil {
		return err
	}
	if cred.Mode == ModePersonalOld {
		return ErrUnsupportedMode
	}
	anyMoved := false
	for start := 0; start < len(cleanIDs); start += cloud139BatchOpChunkSize {
		end := start + cloud139BatchOpChunkSize
		if end > len(cleanIDs) {
			end = len(cleanIDs)
		}
		chunk := cleanIDs[start:end]
		if _, err = c.mobileDo(ctx, cred.Authorization, cred.APIHost+"/file/batchMove", object{
			"fileIds":        chunk,
			"toParentFileId": destID,
		}, false); err != nil {
			if anyMoved {
				c.InvalidateCache()
			}
			return err
		}
		anyMoved = true
	}
	c.InvalidateCache()
	return nil
}

// Trash 将移动云盘文件或目录移入回收站（安全设计：绝不调用永久删除接口，严格拦截根目录并按上限自动分块）。
func (c *Client) Trash(ctx context.Context, fileIDs []string, isDir bool) error {
	if len(fileIDs) == 0 {
		return errors.New("cloud139: 删除缺少云端文件 ID")
	}
	if _, err := sanitizeCloud139BatchIDs(fileIDs, c.SnapshotCredential()); err != nil {
		return err
	}
	cred, err := c.ensureReady(ctx)
	if err != nil {
		return err
	}
	cleanIDs, err := sanitizeCloud139BatchIDs(fileIDs, cred)
	if err != nil {
		return err
	}
	anyTrashed := false
	for start := 0; start < len(cleanIDs); start += cloud139BatchOpChunkSize {
		end := start + cloud139BatchOpChunkSize
		if end > len(cleanIDs) {
			end = len(cleanIDs)
		}
		chunk := cleanIDs[start:end]
		if cred.Mode == ModePersonalOld {
			contentList := []string{}
			catalogList := []string{}
			if isDir {
				catalogList = chunk
			} else {
				contentList = chunk
			}
			_, err = c.mobileDo(ctx, cred.Authorization, c.legacyBaseURL+"/orchestration/personalCloud/batchOprTask/v1.0/createBatchOprTask", object{
				"createBatchOprTaskReq": object{
					"taskType":   2,
					"actionType": 201,
					"taskInfo": object{
						"newCatalogID":    "",
						"contentInfoList": contentList,
						"catalogInfoList": catalogList,
					},
					"commonAccountInfo": object{
						"account":     cred.Phone,
						"accountType": 1,
					},
				},
			}, false)
		} else {
			_, err = c.mobileDo(ctx, cred.Authorization, cred.APIHost+"/recyclebin/batchTrash", object{
				"fileIds": chunk,
			}, false)
		}
		if err != nil {
			if anyTrashed {
				c.InvalidateCache()
			}
			return err
		}
		anyTrashed = true
	}
	c.InvalidateCache()
	return nil
}

// ResolveDirectLink 实现 domain.CloudLinkResolver，签发移动云盘原文件 302 直链。
func (c *Client) ResolveDirectLink(ctx context.Context, req domain.CloudLinkRequest) (*domain.CloudDirectLink, error) {
	cred, err := c.ensureReady(ctx)
	if err != nil {
		return nil, err
	}
	fid := strings.TrimSpace(req.RemoteFileID)
	if fid == "" {
		fid = strings.TrimSpace(req.PickCode)
	}
	var resolvedItem *FileItem
	if fid == "" && strings.TrimSpace(req.CloudPath) != "" {
		it, gerr := c.GetItemStrict(ctx, req.CloudPath)
		if gerr != nil {
			return nil, gerr
		}
		resolvedItem = it
		fid = it.FileID
	}
	if fid == "" {
		return nil, errors.New("cloud139: 缺少 file_id 或有效云端路径，无法解析直链")
	}

	var dlURL string
	if cred.Mode == ModePersonalOld {
		res, derr := c.mobileDo(ctx, cred.Authorization, c.legacyBaseURL+"/orchestration/personalCloud/uploadAndDownload/v1.0/downloadRequest", object{
			"appName":   "",
			"contentID": fid,
			"commonAccountInfo": object{
				"account":     cred.Phone,
				"accountType": 1,
			},
		}, true)
		if derr != nil {
			return nil, derr
		}
		dlURL = strVal(objVal(res["data"])["downloadURL"])
	} else {
		res, derr := c.mobileDo(ctx, cred.Authorization, cred.APIHost+"/file/getDownloadUrl", object{
			"fileId": fid,
		}, true)
		if derr != nil {
			return nil, derr
		}
		d := objVal(res["data"])
		dlURL = strVal(d["url"])
		if cdnSwitch, ok := d["cdnSwitch"].(bool); ok && cdnSwitch {
			if cdnURL := strVal(d["cdnUrl"]); cdnURL != "" {
				dlURL = cdnURL
			}
		}
	}

	parsed, perr := url.Parse(strings.TrimSpace(dlURL))
	if perr != nil || parsed.Host == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, &CloudError{Kind: "protocol", Code: "invalid_download_url", Message: "移动云盘未返回有效的原文件下载地址"}
	}

	now := time.Now()
	expiresAt := inferDownloadURLExpiry(parsed, now)
	link := &domain.CloudDirectLink{
		URL:        parsed.String(),
		ExpiresAt:  expiresAt,
		Channel:    "cloud139_" + string(cred.Mode),
		ResolvedAt: now,
	}
	if resolvedItem != nil {
		link.FileName = resolvedItem.Name
		link.FileSize = resolvedItem.Size
	}
	return link, nil
}

// PrewarmDirectLink 预热移动云盘直链。
func (c *Client) PrewarmDirectLink(ctx context.Context, req domain.CloudLinkRequest) error {
	_, err := c.ResolveDirectLink(ctx, req)
	return err
}

// GuardState 返回移动云盘风控护盾状态（移动云盘当前无 115 式全局熔断，未配置时保持非熔断）。
func (c *Client) GuardState(_ context.Context, _ string) domain.CloudGuardState {
	return domain.CloudGuardState{}
}

func inferDownloadURLExpiry(u *url.URL, now time.Time) time.Time {
	q := u.Query()
	for _, key := range []string{"Expires", "expires", "e", "t"} {
		if raw := strings.TrimSpace(q.Get(key)); raw != "" {
			if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
				if n > 1e12 {
					n /= 1000
				}
				if ts := time.Unix(n, 0); ts.After(now.Add(30 * time.Second)) && ts.Before(now.Add(24*time.Hour)) {
					return ts
				}
			}
		}
	}
	return now.Add(15 * time.Minute)
}

func normalizeCloudPath(p string) string {
	s := strings.TrimSpace(strings.ReplaceAll(p, `\`, "/"))
	if s == "" {
		return "/"
	}
	return path.Clean("/" + strings.TrimLeft(s, "/"))
}

func parseMobileTime(raw string) int64 {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	for _, layout := range []string{
		time.RFC3339,
		time.RFC3339Nano,
		"2006-01-02 15:04:05",
		"20060102150405",
	} {
		if t, err := time.ParseInLocation(layout, s, cstZone); err == nil {
			return t.Unix()
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		if n > 1e12 {
			return n / 1000
		}
		return n
	}
	return 0
}

func wrapNetworkError(err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &CloudError{Kind: "network", Code: "timeout", Retryable: true, Message: "移动云盘请求超时，请稍后重试", Cause: err}
	}
	return &CloudError{Kind: "network", Code: "connection", Retryable: true, Message: "移动云盘连接失败，请检查网络或代理设置", Cause: err}
}

func httpStatusError(status int, retryHeader string) *CloudError {
	ce := &CloudError{
		Kind:          "other",
		Code:          strconv.Itoa(status),
		WriteRejected: status >= 400 && status < 500 && status != http.StatusRequestTimeout,
		Message:       fmt.Sprintf("移动云盘接口返回 HTTP %d", status),
	}
	switch {
	case status == http.StatusUnauthorized:
		ce.Kind = "credentials"
		ce.Message = "移动云盘凭据已失效（HTTP 401），请更新 Authorization"
	case status == http.StatusForbidden:
		ce.Kind = "permission"
		ce.Message = "移动云盘拒绝访问（HTTP 403），请检查账号权限或频控"
	case status == http.StatusNotFound:
		ce.Kind = "source"
		ce.Message = "移动云盘资源不存在（HTTP 404）"
	case status == http.StatusTooManyRequests:
		ce.Kind = "rate_limit"
		ce.Retryable = true
		ce.RetryAfter = parseRetryAfterHeader(retryHeader, 30*time.Second)
		ce.Message = "移动云盘请求频率受限（HTTP 429），请稍后重试"
	case status == http.StatusRequestTimeout || (status >= 500 && status <= 599):
		ce.Kind = "network"
		ce.Retryable = true
		ce.RetryAfter = parseRetryAfterHeader(retryHeader, 0)
		ce.Message = fmt.Sprintf("移动云盘服务暂时不可用（HTTP %d）", status)
	}
	return ce
}

func parseRetryAfterHeader(val string, minDur time.Duration) time.Duration {
	v := strings.TrimSpace(val)
	if sec, err := strconv.ParseInt(v, 10, 64); err == nil && sec > 0 {
		d := time.Duration(sec) * time.Second
		if d < minDur {
			return minDur
		}
		if d > 5*time.Minute {
			return 5 * time.Minute
		}
		return d
	}
	return minDur
}

func strVal(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return string(x)
	default:
		return fmt.Sprint(x)
	}
}

func numVal(v any) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(strVal(v)), 10, 64)
	return n
}

func objVal(v any) object {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return object{}
}

func arrVal(v any) []any {
	if a, ok := v.([]any); ok {
		return a
	}
	return nil
}

func safeBusinessCode(v any) string {
	s := strings.TrimSpace(strVal(v))
	if s == "" || len(s) > 64 {
		return ""
	}
	for _, r := range s {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-", r) {
			return ""
		}
	}
	return s
}
