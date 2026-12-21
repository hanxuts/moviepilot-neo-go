package mediaserver

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	UgreenModeAuto         = "auto"
	UgreenModeInternal     = "internal"
	UgreenModeMediaService = "media_service"

	ugreenMediaServicePort = "9443"
	ugreenFolderPageLimit  = 200
	ugreenMaxWalkPaths     = 20000
	ugreenClientVersion    = "76363"
	ugreenAgent            = "PC/WEB"
	ugreenLanguage         = "zh-CN"
)

var (
	_ ServerClient        = (*UgreenClient)(nil)
	_ MediaPresenceFinder = (*UgreenClient)(nil)
	_ MediaLibrarySyncer  = (*UgreenClient)(nil)

	ugreenSeasonSuffixRe = regexp.MustCompile(`\s*(?:第\s*\d+\s*季|季\s*\d+)$`)
)

// UgreenClient 实现绿联影视（UGOS Pro）双协议纯 Go 客户端：
// 1. 内部加密接口模式（internal，常用 9999/HTTP/HTTPS）：完整支持 RSA+AES-GCM 登录、媒体库枚举、按路径最长前缀触发扫描刷新、查重与全库遍历；
// 2. 媒体库服务模式（media_service，常用 9443 HTTPS Emby 兼容端口）：独立 DeviceId 认证、视图/条目/季集查询、单条目元数据与图片拉取；
// 3. 自动模式（auto）：9443 端口优先尝试 media_service，收到 401/403/404 自动无缝回退 internal；
// 4. 构造期零网络 I/O（懒登录），绝不阻塞服务启动。
type UgreenClient struct {
	cfg          ServerConfig
	baseURL      string
	httpClient   *http.Client
	clientID     string
	deviceID     string
	explicitMode bool
	scanType     int
	verifySSL    bool

	authMu       sync.Mutex
	mu           sync.RWMutex
	activeMode   string // internal | media_service
	loggedIn     bool
	crypto       *UgreenCrypto
	staticToken  string
	isUGK        bool
	msToken      string
	msUserID     string
	msServerID   string
	libCache     []Library
	libPaths     map[string]string // libID -> path
	libCachedAt  time.Time
	imageURLHint map[string]string // itemID -> resolved image URL (internal mode)
}

// NewUgreenClient 创建绿联影视媒体服务器客户端（不发起阻塞网络请求）。
func NewUgreenClient(cfg ServerConfig) *UgreenClient {
	cfg.Type = ServerTypeUgreen
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	verifySSL := true
	if cfg.VerifySSL != nil {
		verifySSL = *cfg.VerifySSL
	}
	baseURL := normalizeUgreenBaseURL(cfg.Host)
	explicit, resolvedMode := resolveUgreenConnectionMode(baseURL, cfg.Mode)

	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 16
	if !verifySSL {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // 仅在用户显式关闭自签证书校验时启用
	}
	jar, _ := cookiejar.New(nil)
	cid := GenerateUgreenClientID()
	devSuffix := strings.ReplaceAll(cid, "-", "")
	if len(devSuffix) > 12 {
		devSuffix = devSuffix[:12]
	}

	return &UgreenClient{
		cfg:          cfg,
		baseURL:      baseURL,
		httpClient:   &http.Client{Timeout: timeout, Transport: tr, Jar: jar},
		clientID:     cid,
		deviceID:     "moviepilot-ugreen-" + devSuffix,
		explicitMode: explicit,
		scanType:     resolveUgreenScanType(cfg.ScanMode),
		verifySSL:    verifySSL,
		activeMode:   resolvedMode,
		libPaths:     make(map[string]string),
		imageURLHint: make(map[string]string),
	}
}

func (c *UgreenClient) Config() ServerConfig { return c.cfg }

// ActiveMode 返回当前生效协议模式（internal 或 media_service）。
func (c *UgreenClient) ActiveMode() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.activeMode
}

func normalizeUgreenBaseURL(host string) string {
	h := standardizeBaseURL(host)
	if h == "" {
		return ""
	}
	u, err := url.Parse(h)
	if err != nil || u.Host == "" {
		return strings.TrimRight(h, "/")
	}
	return strings.TrimRight(u.Scheme+"://"+u.Host, "/")
}

func resolveUgreenConnectionMode(baseURL, mode string) (explicit bool, resolved string) {
	m := strings.ToLower(strings.TrimSpace(mode))
	switch m {
	case UgreenModeMediaService, "media-server", "media_server", "emby":
		return true, UgreenModeMediaService
	case UgreenModeInternal, "ugreen":
		return true, UgreenModeInternal
	}
	if u, err := url.Parse(baseURL); err == nil && u.Port() == ugreenMediaServicePort {
		return false, UgreenModeMediaService
	}
	return false, UgreenModeInternal
}

func resolveUgreenScanType(scanMode string) int {
	m := strings.ToLower(strings.TrimSpace(scanMode))
	switch m {
	case "1", "new_and_modified", "new_modified", "add", "added", "new", "scan_new_modified":
		return 1
	case "3", "full_override", "override", "cover", "replace", "scan_override":
		return 3
	default:
		return 2 // 补充缺失（默认）
	}
}

func (c *UgreenClient) password() string {
	if strings.TrimSpace(c.cfg.Password) != "" {
		return c.cfg.Password
	}
	return c.cfg.APIKey
}

func (c *UgreenClient) commonInternalHeaders() map[string]string {
	return map[string]string{
		"Accept":             "application/json, text/plain, */*",
		"Client-Id":          c.clientID,
		"Client-Version":     ugreenClientVersion,
		"UG-Agent":           ugreenAgent,
		"UG-Client-Id":       c.clientID,
		"X-Specify-Language": ugreenLanguage,
	}
}

func (c *UgreenClient) mediaServiceAuthHeader(token string) string {
	h := fmt.Sprintf(`MediaBrowser Client="MoviePilot", Device="mp-neo-go", DeviceId="%s", Version="1.0.0"`, c.deviceID)
	if token != "" {
		h += fmt.Sprintf(`, Token="%s"`, token)
	}
	return h
}

func (c *UgreenClient) ensureAuthenticated(ctx context.Context, forceRelogin bool) error {
	c.mu.RLock()
	ok := c.loggedIn
	c.mu.RUnlock()
	if ok && !forceRelogin {
		return nil
	}

	c.authMu.Lock()
	defer c.authMu.Unlock()

	c.mu.RLock()
	ok = c.loggedIn
	mode := c.activeMode
	c.mu.RUnlock()
	if ok && !forceRelogin {
		return nil
	}

	if c.baseURL == "" || strings.TrimSpace(c.cfg.Username) == "" || strings.TrimSpace(c.password()) == "" {
		return errors.New("ugreen: 服务器地址、用户名或密码未配置完整")
	}

	if mode == UgreenModeMediaService {
		statusCode, err := c.loginMediaServiceLocked(ctx)
		if err == nil {
			return nil
		}
		// auto 模式下 9443 端口媒体库服务返回 401/403/404 时自动回退绿联内部接口
		if !c.explicitMode && (statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden || statusCode == http.StatusNotFound) {
			if ierr := c.loginInternalLocked(ctx); ierr == nil {
				return nil
			}
		}
		return err
	}
	return c.loginInternalLocked(ctx)
}

func (c *UgreenClient) invalidateSession() {
	c.mu.Lock()
	c.loggedIn = false
	c.crypto = nil
	c.msToken = ""
	c.mu.Unlock()
}

func (c *UgreenClient) loginMediaServiceLocked(ctx context.Context) (int, error) {
	payload, _ := json.Marshal(map[string]string{
		"Username": strings.TrimSpace(c.cfg.Username),
		"Pw":       c.password(),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/emby/Users/AuthenticateByName", bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Emby-Authorization", c.mediaServiceAuthHeader(""))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, formatUgreenNetErr(err, c.verifySSL)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("ugreen media_service 认证失败 HTTP %d", resp.StatusCode)
	}

	var authResp struct {
		AccessToken string `json:"AccessToken"`
		ServerID    string `json:"ServerId"`
		UserID      string `json:"UserId"`
		UserIDAlt   string `json:"UserID"`
		User        struct {
			ID   string `json:"Id"`
			Name string `json:"Name"`
		} `json:"User"`
	}
	if err := json.Unmarshal(body, &authResp); err != nil {
		return resp.StatusCode, fmt.Errorf("ugreen media_service 认证响应解析失败: %w", err)
	}
	uid := strings.TrimSpace(authResp.User.ID)
	if uid == "" {
		uid = strings.TrimSpace(authResp.UserID)
	}
	if uid == "" {
		uid = strings.TrimSpace(authResp.UserIDAlt)
	}
	tok := strings.TrimSpace(authResp.AccessToken)
	if tok == "" || uid == "" {
		return resp.StatusCode, errors.New("ugreen media_service 认证响应缺少 AccessToken 或用户 ID")
	}

	c.mu.Lock()
	c.activeMode = UgreenModeMediaService
	c.msToken = tok
	c.msUserID = uid
	c.msServerID = strings.TrimSpace(authResp.ServerID)
	c.loggedIn = true
	c.mu.Unlock()
	return resp.StatusCode, nil
}

type ugreenAPIResult struct {
	Code int             `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

func (r ugreenAPIResult) success() bool {
	return r.Code == 200
}

func (c *UgreenClient) loginInternalLocked(ctx context.Context) error {
	username := strings.TrimSpace(c.cfg.Username)
	checkBody, _ := json.Marshal(map[string]string{"username": username})
	checkReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/ugreen/v1/verify/check", bytes.NewReader(checkBody))
	if err != nil {
		return err
	}
	for k, v := range c.commonInternalHeaders() {
		checkReq.Header.Set(k, v)
	}
	checkReq.Header.Set("Content-Type", "application/json")

	checkResp, err := c.httpClient.Do(checkReq)
	if err != nil {
		return formatUgreenNetErr(err, c.verifySSL)
	}
	defer checkResp.Body.Close()
	checkRaw, err := io.ReadAll(io.LimitReader(checkResp.Body, 4<<20))
	if err != nil {
		return err
	}
	if checkResp.StatusCode < 200 || checkResp.StatusCode >= 300 {
		return fmt.Errorf("ugreen 获取登录公钥失败 HTTP %d", checkResp.StatusCode)
	}

	var checkEnvelope map[string]any
	if err := json.Unmarshal(checkRaw, &checkEnvelope); err != nil {
		return fmt.Errorf("ugreen 公钥预检响应格式错误: %w", err)
	}
	if code := parseAnyInt(checkEnvelope["code"]); code != 200 {
		return fmt.Errorf("ugreen 获取登录公钥失败: %s (code=%d)", fmt.Sprint(checkEnvelope["msg"]), code)
	}

	rsaToken := extractUgreenRSAToken(checkEnvelope, checkResp.Header)
	loginPubKey := DecodeUgreenPublicKey(rsaToken)
	if loginPubKey == "" {
		return errors.New("ugreen 获取登录公钥失败: 服务端未返回 x-rsa-token")
	}

	tmpCrypto, err := NewUgreenCrypto(loginPubKey, "", c.clientID, ugreenClientVersion, ugreenAgent, ugreenLanguage)
	if err != nil {
		return err
	}
	encPassword, err := tmpCrypto.RSAEncryptLong(c.password())
	if err != nil {
		return fmt.Errorf("ugreen 密码 RSA 加密失败: %w", err)
	}

	loginBody, _ := json.Marshal(map[string]any{
		"username":  username,
		"password":  encPassword,
		"keepalive": true,
		"otp":       true,
		"is_simple": true,
	})
	loginReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/ugreen/v1/verify/login", bytes.NewReader(loginBody))
	if err != nil {
		return err
	}
	for k, v := range c.commonInternalHeaders() {
		loginReq.Header.Set(k, v)
	}
	loginReq.Header.Set("Content-Type", "application/json")

	loginResp, err := c.httpClient.Do(loginReq)
	if err != nil {
		return formatUgreenNetErr(err, c.verifySSL)
	}
	defer loginResp.Body.Close()
	loginRaw, err := io.ReadAll(io.LimitReader(loginResp.Body, 4<<20))
	if err != nil {
		return err
	}
	if loginResp.StatusCode < 200 || loginResp.StatusCode >= 300 {
		return fmt.Errorf("ugreen 登录失败 HTTP %d", loginResp.StatusCode)
	}

	var loginEnvelope struct {
		Code int            `json:"code"`
		Msg  string         `json:"msg"`
		Data map[string]any `json:"data"`
	}
	if err := json.Unmarshal(loginRaw, &loginEnvelope); err != nil {
		return fmt.Errorf("ugreen 登录响应解析失败: %w", err)
	}
	if loginEnvelope.Code != 200 || loginEnvelope.Data == nil {
		return fmt.Errorf("ugreen 登录失败: %s (code=%d)", loginEnvelope.Msg, loginEnvelope.Code)
	}

	token := firstNonEmptyString(
		stringMapVal(loginEnvelope.Data, "token"),
		stringMapVal(loginEnvelope.Data, "token_id"),
		stringMapVal(loginEnvelope.Data, "tokenId"),
	)
	sessionPubRaw := firstNonEmptyString(
		stringMapVal(loginEnvelope.Data, "public_key"),
		stringMapVal(loginEnvelope.Data, "publicKey"),
	)
	sessionPubKey := DecodeUgreenPublicKey(sessionPubRaw)
	if sessionPubKey == "" {
		sessionPubKey = loginPubKey
	}
	if token == "" || sessionPubKey == "" {
		return errors.New("ugreen 登录失败: 未返回 token/token_id 或可用公钥")
	}
	staticToken := firstNonEmptyString(
		stringMapVal(loginEnvelope.Data, "static_token"),
		stringMapVal(loginEnvelope.Data, "staticToken"),
		token,
	)
	isUGK, _ := loginEnvelope.Data["is_ugk"].(bool)

	sessionCrypto, err := NewUgreenCrypto(sessionPubKey, token, c.clientID, ugreenClientVersion, ugreenAgent, ugreenLanguage)
	if err != nil {
		return err
	}

	c.mu.Lock()
	c.activeMode = UgreenModeInternal
	c.crypto = sessionCrypto
	c.staticToken = staticToken
	c.isUGK = isUGK
	c.loggedIn = true
	c.mu.Unlock()
	return nil
}

func extractUgreenRSAToken(body map[string]any, headers http.Header) string {
	if v := strings.TrimSpace(headers.Get("x-rsa-token")); v != "" {
		return v
	}
	if v := firstNonEmptyString(stringMapVal(body, "xRsaToken"), stringMapVal(body, "x-rsa-token")); v != "" {
		return v
	}
	if data, ok := body["data"].(map[string]any); ok {
		return firstNonEmptyString(stringMapVal(data, "xRsaToken"), stringMapVal(data, "x-rsa-token"))
	}
	return ""
}

func formatUgreenNetErr(err error, verifySSL bool) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if verifySSL && (strings.Contains(msg, "x509:") || strings.Contains(msg, "certificate")) {
		return fmt.Errorf("%w（如使用绿联自签名 HTTPS 证书，请关闭「校验 SSL 证书」）", err)
	}
	return err
}

// doInternalRequest 发送绿联加密内部请求并自动解密响应；遇到未认证/令牌过期自动重登重试一次。
func (c *UgreenClient) doInternalRequest(ctx context.Context, method, apiPath string, params map[string]any, body any) (ugreenAPIResult, error) {
	if err := c.ensureAuthenticated(ctx, false); err != nil {
		return ugreenAPIResult{}, err
	}
	res, status, err := c.doInternalRequestOnce(ctx, method, apiPath, params, body)
	if err == nil && (status == http.StatusUnauthorized || res.Code == 401 || res.Code == 1001 || res.Code == 1002) {
		c.invalidateSession()
		if rerr := c.ensureAuthenticated(ctx, true); rerr != nil {
			return res, rerr
		}
		res, _, err = c.doInternalRequestOnce(ctx, method, apiPath, params, body)
	}
	return res, err
}

func (c *UgreenClient) doInternalRequestOnce(ctx context.Context, method, apiPath string, params map[string]any, body any) (ugreenAPIResult, int, error) {
	c.mu.RLock()
	cr := c.crypto
	c.mu.RUnlock()
	if cr == nil {
		return ugreenAPIResult{}, 0, errors.New("ugreen: 内部加密会话未就绪")
	}

	upperMethod := strings.ToUpper(strings.TrimSpace(method))
	if upperMethod == "" {
		upperMethod = http.MethodGet
	}
	encryptBody := upperMethod == http.MethodPost || upperMethod == http.MethodPut || upperMethod == http.MethodPatch
	targetURL := c.baseURL + "/ugreen/" + strings.TrimLeft(apiPath, "/")
	encReq, err := cr.BuildEncryptedRequest(targetURL, upperMethod, params, body, encryptBody)
	if err != nil {
		return ugreenAPIResult{}, 0, err
	}

	fullURL := encReq.URL
	if len(encReq.Params) > 0 {
		fullURL += "?" + encReq.Params.Encode()
	}

	var reader io.Reader
	if encReq.Body != nil {
		b, merr := json.Marshal(encReq.Body)
		if merr != nil {
			return ugreenAPIResult{}, 0, merr
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, upperMethod, fullURL, reader)
	if err != nil {
		return ugreenAPIResult{}, 0, err
	}
	for k, v := range encReq.Headers {
		req.Header.Set(k, v)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ugreenAPIResult{}, 0, formatUgreenNetErr(err, c.verifySSL)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return ugreenAPIResult{}, resp.StatusCode, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return ugreenAPIResult{Code: 401, Msg: "HTTP 401"}, resp.StatusCode, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return ugreenAPIResult{}, resp.StatusCode, fmt.Errorf("ugreen %s HTTP %d", apiPath, resp.StatusCode)
	}

	decrypted, err := cr.DecryptResponse(raw, encReq.AESKey)
	if err != nil {
		return ugreenAPIResult{}, resp.StatusCode, fmt.Errorf("ugreen %s 响应解密失败: %w", apiPath, err)
	}
	var out ugreenAPIResult
	if err := json.Unmarshal(decrypted, &out); err != nil {
		return ugreenAPIResult{}, resp.StatusCode, fmt.Errorf("ugreen %s 响应解析失败: %w", apiPath, err)
	}
	return out, resp.StatusCode, nil
}

// doMediaServiceJSON 调用绿联 9443 Emby 兼容媒体库服务接口；遇到 401 自动重登重试一次。
func (c *UgreenClient) doMediaServiceJSON(ctx context.Context, method, relPath string, query url.Values, body any, out any) (int, error) {
	if err := c.ensureAuthenticated(ctx, false); err != nil {
		return 0, err
	}
	status, err := c.doMediaServiceJSONOnce(ctx, method, relPath, query, body, out)
	if status == http.StatusUnauthorized {
		c.invalidateSession()
		if rerr := c.ensureAuthenticated(ctx, true); rerr != nil {
			return status, rerr
		}
		return c.doMediaServiceJSONOnce(ctx, method, relPath, query, body, out)
	}
	return status, err
}

func (c *UgreenClient) doMediaServiceJSONOnce(ctx context.Context, method, relPath string, query url.Values, body any, out any) (int, error) {
	c.mu.RLock()
	tok := c.msToken
	c.mu.RUnlock()

	q := url.Values{}
	for k, vals := range query {
		for _, v := range vals {
			q.Add(k, v)
		}
	}
	if tok != "" {
		q.Set("api_key", tok)
	}
	fullURL := c.baseURL + "/" + strings.TrimLeft(relPath, "/")
	if len(q) > 0 {
		fullURL += "?" + q.Encode()
	}

	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, reader)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Emby-Authorization", c.mediaServiceAuthHeader(tok))
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return 0, formatUgreenNetErr(err, c.verifySSL)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("ugreen media_service %s HTTP %d", relPath, resp.StatusCode)
	}
	if out != nil && len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return resp.StatusCode, err
		}
	}
	return resp.StatusCode, nil
}

// TestConnection 检测绿联影视登录认证与当前用户会话可用性。
func (c *UgreenClient) TestConnection(ctx context.Context) error {
	if err := c.ensureAuthenticated(ctx, false); err != nil {
		return err
	}
	if c.ActiveMode() == UgreenModeMediaService {
		c.mu.RLock()
		uid := c.msUserID
		c.mu.RUnlock()
		var user map[string]any
		_, err := c.doMediaServiceJSON(ctx, http.MethodGet, "emby/Users/"+uid, nil, nil, &user)
		return err
	}
	res, err := c.doInternalRequest(ctx, http.MethodGet, "v1/user/current/user", nil, nil)
	if err != nil {
		return err
	}
	if !res.success() {
		return fmt.Errorf("ugreen 当前用户校验失败: %s (code=%d)", res.Msg, res.Code)
	}
	return nil
}

// BuildRootURL 返回不暴露凭据的绿联 NAS Web 根地址（避免不稳定的深链 404）。
func (c *UgreenClient) BuildRootURL() string {
	base := standardizeBaseURL(c.cfg.PlayHost)
	if base == "" {
		base = c.baseURL
	}
	if base == "" {
		return ""
	}
	return StripURLCredentials(strings.TrimRight(base, "/")) + "/"
}

// BuildPlayURL 返回绿联网页跳转地址。
func (c *UgreenClient) BuildPlayURL(_ string) string {
	return c.BuildRootURL()
}

// GetLibraries 获取绿联影视媒体库列表及其对应物理根目录路径。
func (c *UgreenClient) GetLibraries(ctx context.Context) ([]Library, error) {
	if err := c.ensureAuthenticated(ctx, false); err != nil {
		return nil, err
	}
	if c.ActiveMode() == UgreenModeMediaService {
		return c.getMediaServiceLibraries(ctx)
	}
	return c.getInternalLibraries(ctx)
}

func (c *UgreenClient) getMediaServiceLibraries(ctx context.Context) ([]Library, error) {
	c.mu.RLock()
	uid := c.msUserID
	srvID := c.msServerID
	c.mu.RUnlock()

	var resp struct {
		Items []struct {
			ID             string   `json:"Id"`
			ServerID       string   `json:"ServerId"`
			Name           string   `json:"Name"`
			CollectionType string   `json:"CollectionType"`
			Path           string   `json:"Path"`
			Locations      []string `json:"Locations"`
		} `json:"Items"`
	}
	if _, err := c.doMediaServiceJSON(ctx, http.MethodGet, "emby/Users/"+uid+"/Views", nil, nil, &resp); err != nil {
		return nil, err
	}

	libs := make([]Library, 0, len(resp.Items))
	pathsMap := make(map[string]string, len(resp.Items))
	rootLink := c.BuildRootURL()
	for _, it := range resp.Items {
		id := strings.TrimSpace(it.ID)
		if id == "" {
			continue
		}
		var paths []string
		if p := strings.TrimSpace(it.Path); p != "" {
			paths = append(paths, p)
		}
		for _, loc := range it.Locations {
			if lp := strings.TrimSpace(loc); lp != "" && !containsString(paths, lp) {
				paths = append(paths, lp)
			}
		}
		if len(paths) > 0 {
			pathsMap[id] = paths[0]
		}
		libType := mapUgreenCollectionType(it.CollectionType, it.Name, strings.Join(paths, " "))
		sid := strings.TrimSpace(it.ServerID)
		if sid == "" {
			sid = srvID
		}
		libs = append(libs, Library{
			Server:     c.cfg.Name,
			ServerType: ServerTypeUgreen,
			ServerID:   sid,
			ID:         id,
			Name:       it.Name,
			Type:       libType,
			Paths:      paths,
			Link:       rootLink,
		})
	}
	c.mu.Lock()
	c.libCache = libs
	c.libPaths = pathsMap
	c.libCachedAt = time.Now()
	c.mu.Unlock()
	return libs, nil
}

func (c *UgreenClient) getInternalLibraries(ctx context.Context) ([]Library, error) {
	res, err := c.doInternalRequest(ctx, http.MethodGet, "v1/video/homepage/media_list", nil, nil)
	if err != nil {
		return nil, err
	}
	if !res.success() {
		return nil, fmt.Errorf("ugreen 获取媒体库列表失败: %s (code=%d)", res.Msg, res.Code)
	}
	var payload struct {
		MediaLibInfoList []struct {
			MediaLibSetID any      `json:"media_lib_set_id"`
			MediaName     string   `json:"media_name"`
			VideoCount    int      `json:"video_count"`
			PosterPaths   []string `json:"poster_paths"`
			BackdropPaths []string `json:"backdrop_paths"`
		} `json:"media_lib_info_list"`
	}
	if err := json.Unmarshal(res.Data, &payload); err != nil {
		return nil, err
	}

	pathMap := c.loadInternalLibraryPaths(ctx)
	libs := make([]Library, 0, len(payload.MediaLibInfoList))
	rootLink := c.BuildRootURL()
	imgHints := make(map[string]string)

	for _, raw := range payload.MediaLibInfoList {
		libID := strings.TrimSpace(fmt.Sprint(raw.MediaLibSetID))
		if libID == "" || libID == "<nil>" {
			continue
		}
		var paths []string
		if p := strings.TrimSpace(pathMap[libID]); p != "" {
			paths = append(paths, p)
		}
		libType := inferUgreenLibraryType(raw.MediaName, pathMap[libID])
		for _, cand := range append(raw.PosterPaths, raw.BackdropPaths...) {
			if u := c.resolveInternalImageURL(cand); u != "" {
				imgHints[libID] = u
				break
			}
		}
		libs = append(libs, Library{
			Server:     c.cfg.Name,
			ServerType: ServerTypeUgreen,
			ID:         libID,
			Name:       raw.MediaName,
			Type:       libType,
			Paths:      paths,
			ItemCount:  raw.VideoCount,
			Link:       rootLink,
		})
	}

	c.mu.Lock()
	c.libCache = libs
	c.libPaths = pathMap
	c.libCachedAt = time.Now()
	for k, v := range imgHints {
		c.imageURLHint[k] = v
	}
	c.mu.Unlock()
	return libs, nil
}

func (c *UgreenClient) loadInternalLibraryPaths(ctx context.Context) map[string]string {
	out := make(map[string]string)
	for page := 1; page <= ugreenFolderPageLimit; page++ {
		if ctx.Err() != nil {
			break
		}
		res, err := c.doInternalRequest(ctx, http.MethodGet, "v1/video/poster_wall/media_lib/get_folder", map[string]any{
			"page":       page,
			"page_size":  100,
			"sort_type":  1,
			"order_type": 1,
		}, nil)
		if err != nil || !res.success() {
			break
		}
		var pageData struct {
			IsLastPage bool `json:"is_last_page"`
			FolderArr  []struct {
				MediaLibSetID any    `json:"media_lib_set_id"`
				Path          string `json:"path"`
			} `json:"folder_arr"`
		}
		if err := json.Unmarshal(res.Data, &pageData); err != nil {
			break
		}
		for _, f := range pageData.FolderArr {
			lid := strings.TrimSpace(fmt.Sprint(f.MediaLibSetID))
			p := strings.TrimSpace(f.Path)
			if lid != "" && lid != "<nil>" && p != "" {
				out[lid] = p
			}
		}
		if pageData.IsLastPage || len(pageData.FolderArr) == 0 {
			break
		}
	}
	return out
}

func (c *UgreenClient) cachedLibraries(ctx context.Context) ([]Library, error) {
	c.mu.RLock()
	if len(c.libCache) > 0 && time.Since(c.libCachedAt) < 2*time.Minute {
		cp := append([]Library(nil), c.libCache...)
		c.mu.RUnlock()
		return cp, nil
	}
	c.mu.RUnlock()
	return c.GetLibraries(ctx)
}

// ListUsers 获取绿联媒体库用户列表。
func (c *UgreenClient) ListUsers(ctx context.Context) ([]domain.MediaServerUser, error) {
	if err := c.ensureAuthenticated(ctx, false); err != nil {
		return nil, err
	}
	if c.ActiveMode() == UgreenModeMediaService {
		c.mu.RLock()
		uid := c.msUserID
		c.mu.RUnlock()
		return []domain.MediaServerUser{{
			ServerName: c.cfg.Name,
			UserID:     uid,
			Name:       strings.TrimSpace(c.cfg.Username),
			IsAdmin:    true,
		}}, nil
	}
	res, err := c.doInternalRequest(ctx, http.MethodGet, "v1/video/media_lib/get_user_list", nil, nil)
	if err != nil {
		return nil, err
	}
	if !res.success() {
		return nil, fmt.Errorf("ugreen 获取用户列表失败: %s (code=%d)", res.Msg, res.Code)
	}
	var payload struct {
		UserInfoArr []struct {
			UID      any    `json:"uid"`
			UserID   any    `json:"user_id"`
			Username string `json:"username"`
			Name     string `json:"name"`
			Role     string `json:"role"`
		} `json:"user_info_arr"`
	}
	if err := json.Unmarshal(res.Data, &payload); err != nil {
		return nil, err
	}
	out := make([]domain.MediaServerUser, 0, len(payload.UserInfoArr))
	for _, u := range payload.UserInfoArr {
		id := firstNonEmptyString(cleanAnyID(u.UID), cleanAnyID(u.UserID), u.Username, u.Name)
		name := firstNonEmptyString(u.Username, u.Name, id)
		out = append(out, domain.MediaServerUser{
			ServerName: c.cfg.Name,
			UserID:     id,
			Name:       name,
			IsAdmin:    strings.EqualFold(u.Role, "admin") || strings.EqualFold(name, c.cfg.Username),
		})
	}
	return out, nil
}

// GetItemMeta 获取绿联单个条目元数据（供 Neo-Warp 详情页/播控预热及 PlayURL 验证）。
func (c *UgreenClient) GetItemMeta(ctx context.Context, itemID string) (*domain.MediaServerItemMeta, error) {
	safeID, err := SanitizeItemID(itemID)
	if err != nil {
		return nil, err
	}
	if err := c.ensureAuthenticated(ctx, false); err != nil {
		return nil, err
	}
	if c.ActiveMode() == UgreenModeMediaService {
		c.mu.RLock()
		uid := c.msUserID
		c.mu.RUnlock()
		var raw struct {
			ID                string            `json:"Id"`
			Name              string            `json:"Name"`
			Type              string            `json:"Type"`
			Path              string            `json:"Path"`
			SeriesID          string            `json:"SeriesId"`
			SeasonID          string            `json:"SeasonId"`
			ParentIndexNumber int               `json:"ParentIndexNumber"`
			IndexNumber       int               `json:"IndexNumber"`
			ProviderIds       map[string]string `json:"ProviderIds"`
		}
		status, derr := c.doMediaServiceJSON(ctx, http.MethodGet, "emby/Users/"+uid+"/Items/"+safeID, nil, nil, &raw)
		if derr != nil && (status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented) {
			q := url.Values{}
			q.Set("Recursive", "true")
			q.Set("Ids", itemID)
			q.Set("Limit", "1")
			var listResp struct {
				Items []struct {
					ID                string            `json:"Id"`
					Name              string            `json:"Name"`
					Type              string            `json:"Type"`
					Path              string            `json:"Path"`
					SeriesID          string            `json:"SeriesId"`
					SeasonID          string            `json:"SeasonId"`
					ParentIndexNumber int               `json:"ParentIndexNumber"`
					IndexNumber       int               `json:"IndexNumber"`
					ProviderIds       map[string]string `json:"ProviderIds"`
				} `json:"Items"`
			}
			if _, ferr := c.doMediaServiceJSON(ctx, http.MethodGet, "emby/Users/"+uid+"/Items", q, nil, &listResp); ferr == nil && len(listResp.Items) > 0 {
				raw = listResp.Items[0]
				derr = nil
			}
		}
		if derr != nil {
			return nil, derr
		}
		if strings.TrimSpace(raw.ID) == "" {
			return nil, fmt.Errorf("ugreen 条目 %s 不存在", itemID)
		}
		extra := make(map[string]string, len(raw.ProviderIds)+1)
		for k, v := range raw.ProviderIds {
			extra[k] = v
		}
		if raw.Type != "" {
			extra["item_type"] = raw.Type
		}
		return &domain.MediaServerItemMeta{
			ServerName:    c.cfg.Name,
			ServerType:    ServerTypeUgreen,
			ItemID:        raw.ID,
			Name:          raw.Name,
			Path:          raw.Path,
			SeriesID:      raw.SeriesID,
			SeasonID:      raw.SeasonID,
			SeasonNumber:  raw.ParentIndexNumber,
			EpisodeNumber: raw.IndexNumber,
			Extra:         extra,
		}, nil
	}

	res, err := c.doInternalRequest(ctx, http.MethodGet, "v1/video/recently_played/info", map[string]any{
		"ug_video_info_id": itemID,
		"version_control":  "true",
	}, nil)
	if err != nil {
		return nil, err
	}
	if res.Code != 200 && res.Code != 1303 {
		return nil, fmt.Errorf("ugreen 查询条目详情失败: %s (code=%d)", res.Msg, res.Code)
	}
	var payload struct {
		VideoInfo *ugreenVideoInfo `json:"video_info"`
	}
	if err := json.Unmarshal(res.Data, &payload); err != nil || payload.VideoInfo == nil {
		return nil, fmt.Errorf("ugreen 条目 %s 不存在", itemID)
	}
	vi := payload.VideoInfo
	vid := cleanAnyID(vi.UGVideoInfoID)
	if vid == "" {
		return nil, fmt.Errorf("ugreen 条目 %s 无效", itemID)
	}
	extra := map[string]string{
		"item_type": mapUgreenInternalItemType(vi.Type),
	}
	if vi.TMDBID > 0 {
		extra["Tmdb"] = strconv.Itoa(vi.TMDBID)
	}
	return &domain.MediaServerItemMeta{
		ServerName: c.cfg.Name,
		ServerType: ServerTypeUgreen,
		ItemID:     vid,
		Name:       vi.Name,
		Path:       vi.Path,
		Extra:      extra,
	}, nil
}

// GetNextEpisodes 返回紧邻当前集之后的 count 集（支持 media_service 模式下 Neo-Warp 片尾 T-180s 智能预热）。
func (c *UgreenClient) GetNextEpisodes(ctx context.Context, itemID string, count int) ([]domain.MediaServerItemMeta, error) {
	if count <= 0 {
		count = 2
	}
	if err := c.ensureAuthenticated(ctx, false); err != nil {
		return nil, err
	}
	if c.ActiveMode() != UgreenModeMediaService {
		return nil, nil
	}
	cur, err := c.GetItemMeta(ctx, itemID)
	if err != nil || cur == nil || cur.SeriesID == "" {
		return nil, err
	}
	safeSeries, err := SanitizeItemID(cur.SeriesID)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("IsMissing", "false")
	q.Set("Fields", "Path,ProviderIds")
	if cur.SeasonNumber > 0 {
		q.Set("Season", strconv.Itoa(cur.SeasonNumber))
	}
	var resp struct {
		Items []struct {
			ID                string            `json:"Id"`
			Name              string            `json:"Name"`
			Type              string            `json:"Type"`
			Path              string            `json:"Path"`
			SeriesID          string            `json:"SeriesId"`
			SeasonID          string            `json:"SeasonId"`
			ParentIndexNumber int               `json:"ParentIndexNumber"`
			IndexNumber       int               `json:"IndexNumber"`
			ProviderIds       map[string]string `json:"ProviderIds"`
		} `json:"Items"`
	}
	if _, err := c.doMediaServiceJSON(ctx, http.MethodGet, "emby/Shows/"+safeSeries+"/Episodes", q, nil, &resp); err != nil {
		return nil, err
	}
	var out []domain.MediaServerItemMeta
	for _, ep := range resp.Items {
		if ep.ParentIndexNumber == cur.SeasonNumber && ep.IndexNumber > cur.EpisodeNumber {
			extra := make(map[string]string, len(ep.ProviderIds)+1)
			for k, v := range ep.ProviderIds {
				extra[k] = v
			}
			if ep.Type != "" {
				extra["item_type"] = ep.Type
			}
			out = append(out, domain.MediaServerItemMeta{
				ServerName:    c.cfg.Name,
				ServerType:    ServerTypeUgreen,
				ItemID:        ep.ID,
				Name:          ep.Name,
				Path:          ep.Path,
				SeriesID:      ep.SeriesID,
				SeasonID:      ep.SeasonID,
				SeasonNumber:  ep.ParentIndexNumber,
				EpisodeNumber: ep.IndexNumber,
				Extra:         extra,
			})
			if len(out) >= count {
				break
			}
		}
	}
	return out, nil
}

// RefreshByPaths 按最长前缀匹配路径定位绿联媒体库并精准触发扫描；任一路径未命中或局部扫描失败则回退全库刷新。
func (c *UgreenClient) RefreshByPaths(ctx context.Context, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	if err := c.ensureAuthenticated(ctx, false); err != nil {
		return err
	}
	if c.ActiveMode() == UgreenModeMediaService {
		// 绿联 9443 媒体库服务 Emby 兼容端口暂未开放扫描接口，静默成功不阻断整理/STRM 主链
		return nil
	}
	libs, err := c.cachedLibraries(ctx)
	if err != nil {
		return err
	}
	matchedIDs := make([]string, 0, len(paths))
	seen := make(map[string]struct{})
	needFallbackAll := false
	for _, rawPath := range paths {
		libID := matchUgreenLibraryByLongestPrefix(libs, rawPath)
		if libID == "" {
			needFallbackAll = true
			break
		}
		if _, dup := seen[libID]; !dup {
			seen[libID] = struct{}{}
			matchedIDs = append(matchedIDs, libID)
		}
	}
	if needFallbackAll || len(matchedIDs) == 0 {
		return c.RefreshRoot(ctx)
	}
	for _, libID := range matchedIDs {
		if err := c.scanInternalLibrary(ctx, libID); err != nil {
			return c.RefreshRoot(ctx)
		}
	}
	return nil
}

// RefreshRoot 触发绿联影视全部媒体库扫描刷新。
func (c *UgreenClient) RefreshRoot(ctx context.Context) error {
	if err := c.ensureAuthenticated(ctx, false); err != nil {
		return err
	}
	if c.ActiveMode() == UgreenModeMediaService {
		return nil
	}
	libs, err := c.cachedLibraries(ctx)
	if err != nil {
		return err
	}
	var firstErr error
	for _, lib := range libs {
		if lib.ID == "" {
			continue
		}
		if serr := c.scanInternalLibrary(ctx, lib.ID); serr != nil && firstErr == nil {
			firstErr = serr
		}
	}
	return firstErr
}

// InspectRefreshPaths 诊断刷新路径与已配置绿联媒体库根目录的匹配情况（供 Manager 日志诊断）。
func (c *UgreenClient) InspectRefreshPaths(ctx context.Context, paths []string) (matchedLibs, unmatchedPaths, libRoots []string) {
	libs, err := c.cachedLibraries(ctx)
	if err != nil || len(libs) == 0 {
		return nil, nil, nil
	}
	rootSeen := make(map[string]struct{})
	libNameByID := make(map[string]string, len(libs))
	for _, lib := range libs {
		libNameByID[lib.ID] = firstNonEmptyString(lib.Name, lib.ID)
		for _, p := range lib.Paths {
			np := normalizePosixPath(p)
			if np != "" {
				if _, ok := rootSeen[np]; !ok {
					rootSeen[np] = struct{}{}
					libRoots = append(libRoots, np)
				}
			}
		}
	}
	if len(libRoots) == 0 {
		return nil, nil, nil
	}
	matchedSeen := make(map[string]struct{})
	for _, raw := range paths {
		lid := matchUgreenLibraryByLongestPrefix(libs, raw)
		if lid == "" {
			unmatchedPaths = append(unmatchedPaths, raw)
			continue
		}
		name := libNameByID[lid]
		if _, ok := matchedSeen[name]; !ok {
			matchedSeen[name] = struct{}{}
			matchedLibs = append(matchedLibs, name)
		}
	}
	return matchedLibs, unmatchedPaths, libRoots
}

func (c *UgreenClient) scanInternalLibrary(ctx context.Context, libraryID string) error {
	res, err := c.doInternalRequest(ctx, http.MethodGet, "v1/video/media_lib/scan", map[string]any{
		"op_type":             2,
		"media_lib_set_id":    libraryID,
		"media_lib_scan_type": c.scanType,
	}, nil)
	if err != nil {
		return err
	}
	if !res.success() {
		return fmt.Errorf("ugreen 扫描媒体库 %s 失败: %s (code=%d)", libraryID, res.Msg, res.Code)
	}
	return nil
}

func matchUgreenLibraryByLongestPrefix(libs []Library, rawPath string) string {
	target := normalizePosixPath(rawPath)
	if target == "" {
		return ""
	}
	bestID := ""
	bestLen := -1
	for _, lib := range libs {
		for _, root := range lib.Paths {
			nr := normalizePosixPath(root)
			if nr == "" {
				continue
			}
			if target == nr || strings.HasPrefix(target, nr+"/") {
				if len(nr) > bestLen {
					bestLen = len(nr)
					bestID = lib.ID
				}
			}
		}
	}
	return bestID
}

// FindMediaPresence 实时查重：支持双协议（内部搜索 + getTV 季集 / 9443 Emby 兼容 Items + Shows/Episodes），兼容绿联季号后缀。
func (c *UgreenClient) FindMediaPresence(
	ctx context.Context,
	mtype domain.MediaType,
	tmdbID int,
	imdbID string,
	title string,
	year string,
) (MediaPresence, error) {
	if err := c.ensureAuthenticated(ctx, false); err != nil {
		return MediaPresence{}, err
	}
	if c.ActiveMode() == UgreenModeMediaService {
		return c.findMediaServicePresence(ctx, mtype, tmdbID, imdbID, title, year)
	}
	return c.findInternalPresence(ctx, mtype, tmdbID, imdbID, title, year)
}

func (c *UgreenClient) findMediaServicePresence(
	ctx context.Context,
	mtype domain.MediaType,
	tmdbID int,
	imdbID string,
	title string,
	year string,
) (MediaPresence, error) {
	c.mu.RLock()
	uid := c.msUserID
	c.mu.RUnlock()

	includeType := "Movie"
	if mtype == domain.MediaTypeTV {
		includeType = "Series"
	}

	queryItems := func(providerFilter, searchTerm string) ([]MediaItem, error) {
		q := url.Values{}
		q.Set("Recursive", "true")
		q.Set("IncludeItemTypes", includeType)
		q.Set("Fields", "ProviderIds,OriginalTitle,ProductionYear,Path,ParentId")
		q.Set("Limit", "20")
		if providerFilter != "" {
			q.Set("AnyProviderIdEquals", providerFilter)
		}
		if searchTerm != "" {
			q.Set("SearchTerm", searchTerm)
		}
		var resp struct {
			Items []struct {
				ID             string            `json:"Id"`
				ParentID       string            `json:"ParentId"`
				Type           string            `json:"Type"`
				Name           string            `json:"Name"`
				OriginalTitle  string            `json:"OriginalTitle"`
				ProductionYear int               `json:"ProductionYear"`
				Path           string            `json:"Path"`
				ProviderIds    map[string]string `json:"ProviderIds"`
			} `json:"Items"`
		}
		if _, derr := c.doMediaServiceJSON(ctx, http.MethodGet, "emby/Users/"+uid+"/Items", q, nil, &resp); derr != nil {
			return nil, derr
		}
		out := make([]MediaItem, 0, len(resp.Items))
		for _, it := range resp.Items {
			tid, _ := strconv.Atoi(lookupProviderID(it.ProviderIds, "Tmdb"))
			if tid <= 0 {
				tid = extractTMDBIDFromMediaPath(it.Path)
			}
			yr := ""
			if it.ProductionYear > 0 {
				yr = strconv.Itoa(it.ProductionYear)
			}
			out = append(out, MediaItem{
				Server:        c.cfg.Name,
				LibraryID:     it.ParentID,
				ItemID:        it.ID,
				ItemType:      normalizeCanonicalMediaItemType(it.Type, mtype),
				Title:         it.Name,
				OriginalTitle: it.OriginalTitle,
				Year:          yr,
				TMDBID:        tid,
				IMDBID:        lookupProviderID(it.ProviderIds, "Imdb"),
				TVDBID:        lookupProviderID(it.ProviderIds, "Tvdb"),
				Path:          it.Path,
			})
		}
		return out, nil
	}

	var matched []MediaItem
	if tmdbID > 0 {
		if items, err := queryItems("tmdb."+strconv.Itoa(tmdbID), ""); err == nil {
			for _, it := range items {
				if it.TMDBID == tmdbID {
					matched = append(matched, it)
				}
			}
		}
	}
	if len(matched) == 0 && strings.TrimSpace(title) != "" {
		items, err := queryItems("", strings.TrimSpace(title))
		if err != nil && tmdbID <= 0 {
			return MediaPresence{}, err
		}
		for _, it := range items {
			if matchesUgreenCandidate(it.Title, it.OriginalTitle, it.Year, it.TMDBID, it.IMDBID, title, year, tmdbID, imdbID) {
				matched = append(matched, it)
			}
		}
	}

	res := MediaPresence{
		QueriedAny:     true,
		SeasonEpisodes: make(map[int][]int),
	}
	if len(matched) == 0 {
		return res, nil
	}
	if mtype == domain.MediaTypeMovie {
		res.MovieExists = true
		res.MatchedItems = matched
		return res, nil
	}
	for i := range matched {
		eps, err := c.getMediaServiceSeriesEpisodes(ctx, matched[i].ItemID)
		if err != nil {
			return MediaPresence{}, err
		}
		matched[i].SeasonInfo = eps
		mergeSeasonEpisodesMap(res.SeasonEpisodes, eps)
	}
	res.MatchedItems = matched
	return res, nil
}

func (c *UgreenClient) getMediaServiceSeriesEpisodes(ctx context.Context, seriesID string) (map[int][]int, error) {
	safeID, err := SanitizeItemID(seriesID)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("IsMissing", "false")
	q.Set("Fields", "Path,MediaSources")
	var resp struct {
		Items []struct {
			ParentIndexNumber *int                  `json:"ParentIndexNumber"`
			IndexNumber       *int                  `json:"IndexNumber"`
			LocationType      string                `json:"LocationType"`
			Path              string                `json:"Path"`
			MediaSources      []mediaSourcePathItem `json:"MediaSources"`
		} `json:"Items"`
	}
	if _, err := c.doMediaServiceJSON(ctx, http.MethodGet, "emby/Shows/"+safeID+"/Episodes", q, nil, &resp); err != nil {
		return nil, err
	}
	sets := make(map[int]map[int]struct{})
	for _, ep := range resp.Items {
		if strings.EqualFold(strings.TrimSpace(ep.LocationType), "Virtual") {
			continue
		}
		if ep.IndexNumber == nil || *ep.IndexNumber <= 0 {
			continue
		}
		if isEpisodeOnlyDerivativeVariant(ep.Path, ep.MediaSources) {
			continue
		}
		s := 1
		if ep.ParentIndexNumber != nil && *ep.ParentIndexNumber >= 0 {
			s = *ep.ParentIndexNumber
		}
		if sets[s] == nil {
			sets[s] = make(map[int]struct{})
		}
		sets[s][*ep.IndexNumber] = struct{}{}
	}
	return sortedSeasonMapFromSets(sets), nil
}

func (c *UgreenClient) findInternalPresence(
	ctx context.Context,
	mtype domain.MediaType,
	tmdbID int,
	imdbID string,
	title string,
	year string,
) (MediaPresence, error) {
	res := MediaPresence{
		QueriedAny:     true,
		SeasonEpisodes: make(map[int][]int),
	}
	kw := strings.TrimSpace(title)
	if kw == "" {
		return res, nil
	}
	apiRes, err := c.doInternalRequest(ctx, http.MethodGet, "v1/video/search", map[string]any{
		"language":    ugreenLanguage,
		"search_type": 1,
		"offset":      0,
		"limit":       200,
		"keyword":     kw,
	}, nil)
	if err != nil {
		return MediaPresence{}, err
	}
	if !apiRes.success() {
		return MediaPresence{}, fmt.Errorf("ugreen 搜索失败: %s (code=%d)", apiRes.Msg, apiRes.Code)
	}
	var searchResp struct {
		MoviesList ugreenVideoBucket `json:"movies_list"`
		MovieList  ugreenVideoBucket `json:"movie_list"`
		TVList     ugreenVideoBucket `json:"tv_list"`
	}
	if err := json.Unmarshal(apiRes.Data, &searchResp); err != nil {
		return MediaPresence{}, err
	}

	var candidates []ugreenVideoInfo
	if mtype == domain.MediaTypeTV {
		candidates = extractBucketVideoInfos(searchResp.TVList)
	} else {
		candidates = append(extractBucketVideoInfos(searchResp.MoviesList), extractBucketVideoInfos(searchResp.MovieList)...)
	}

	var matched []MediaItem
	for _, vi := range candidates {
		item := c.buildInternalMediaItem(vi, mtype)
		if item.ItemID == "" {
			continue
		}
		if !matchesUgreenCandidate(item.Title, item.OriginalTitle, item.Year, item.TMDBID, item.IMDBID, title, year, tmdbID, imdbID) {
			continue
		}
		matched = append(matched, item)
	}
	if len(matched) == 0 {
		return res, nil
	}
	if mtype == domain.MediaTypeMovie {
		res.MovieExists = true
		res.MatchedItems = matched
		return res, nil
	}
	for i := range matched {
		eps, err := c.getInternalSeriesEpisodes(ctx, matched[i].ItemID)
		if err != nil {
			return MediaPresence{}, err
		}
		matched[i].SeasonInfo = eps
		mergeSeasonEpisodesMap(res.SeasonEpisodes, eps)
	}
	res.MatchedItems = matched
	return res, nil
}

func (c *UgreenClient) getInternalSeriesEpisodes(ctx context.Context, itemID string) (map[int][]int, error) {
	apiRes, err := c.doInternalRequest(ctx, http.MethodGet, "v2/video/details/getTV", map[string]any{
		"ug_video_info_id": itemID,
		"folder_path":      "ALL",
	}, nil)
	if err != nil {
		return nil, err
	}
	if !apiRes.success() {
		return nil, fmt.Errorf("ugreen 获取剧集分集失败: %s (code=%d)", apiRes.Msg, apiRes.Code)
	}
	var detail struct {
		SeasonInfo []struct {
			CategoryID any `json:"category_id"`
			SeasonNum  int `json:"season_num"`
		} `json:"season_info"`
		TVInfo []struct {
			CategoryID any    `json:"category_id"`
			Episode    int    `json:"episode"`
			Path       string `json:"path"`
			FileName   string `json:"file_name"`
		} `json:"tv_info"`
	}
	if err := json.Unmarshal(apiRes.Data, &detail); err != nil {
		return nil, err
	}
	catToSeason := make(map[string]int, len(detail.SeasonInfo))
	for _, s := range detail.SeasonInfo {
		cid := cleanAnyID(s.CategoryID)
		if cid != "" {
			catToSeason[cid] = s.SeasonNum
		}
	}
	sets := make(map[int]map[int]struct{})
	for _, ep := range detail.TVInfo {
		if ep.Episode <= 0 {
			continue
		}
		// 仅使用真实文件/路径字段判定衍生变体，绝不使用可能含“加更/纯享”的 TMDB 分集标题字段(Name/Title)
		epPath := strings.TrimSpace(ep.Path)
		if epPath == "" {
			epPath = strings.TrimSpace(ep.FileName)
		}
		if isDerivativeVariantEpisodePath(epPath) {
			continue
		}
		seasonNum := 1
		if s, ok := catToSeason[cleanAnyID(ep.CategoryID)]; ok && s >= 0 {
			seasonNum = s
		}
		if sets[seasonNum] == nil {
			sets[seasonNum] = make(map[int]struct{})
		}
		sets[seasonNum][ep.Episode] = struct{}{}
	}
	return sortedSeasonMapFromSets(sets), nil
}

// ListAllMediaItemsWithSeasons 拉取绿联同步范围内的全部电影与剧集（含季集映射）供定时快照同步写入 mediaserveritem。
func (c *UgreenClient) ListAllMediaItemsWithSeasons(ctx context.Context) ([]MediaItem, error) {
	if err := c.ensureAuthenticated(ctx, false); err != nil {
		return nil, err
	}
	libs, err := c.GetLibraries(ctx)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]struct{}, len(c.cfg.SyncLibraries))
	if !isSyncAllLibraries(c.cfg.SyncLibraries) {
		for _, id := range c.cfg.SyncLibraries {
			if trimmed := strings.TrimSpace(id); trimmed != "" {
				allowed[trimmed] = struct{}{}
			}
		}
	}
	isLibAllowed := func(lib Library) bool {
		if len(allowed) == 0 {
			return true
		}
		if _, ok := allowed[lib.ID]; ok {
			return true
		}
		_, ok := allowed[lib.Name]
		return ok
	}

	if c.ActiveMode() == UgreenModeMediaService {
		return c.listAllMediaServiceItems(ctx, libs, isLibAllowed)
	}
	return c.listAllInternalItems(ctx, libs, isLibAllowed)
}

func (c *UgreenClient) listAllMediaServiceItems(ctx context.Context, libs []Library, isAllowed func(Library) bool) ([]MediaItem, error) {
	c.mu.RLock()
	uid := c.msUserID
	c.mu.RUnlock()

	var all []MediaItem
	var seriesIndices []int
	seen := make(map[string]struct{})
	const pageSize = 100

	for _, lib := range libs {
		if !isAllowed(lib) {
			continue
		}
		for start := 0; ; start += pageSize {
			if ctx.Err() != nil {
				return all, ctx.Err()
			}
			q := url.Values{}
			q.Set("ParentId", lib.ID)
			q.Set("Recursive", "true")
			q.Set("IncludeItemTypes", "Movie,Series")
			q.Set("StartIndex", strconv.Itoa(start))
			q.Set("Limit", strconv.Itoa(pageSize))
			q.Set("Fields", "ProviderIds,OriginalTitle,ProductionYear,Path,ParentId")

			var resp struct {
				TotalRecordCount int `json:"TotalRecordCount"`
				Items            []struct {
					ID             string            `json:"Id"`
					ParentID       string            `json:"ParentId"`
					Type           string            `json:"Type"`
					Name           string            `json:"Name"`
					OriginalTitle  string            `json:"OriginalTitle"`
					ProductionYear int               `json:"ProductionYear"`
					Path           string            `json:"Path"`
					ProviderIds    map[string]string `json:"ProviderIds"`
				} `json:"Items"`
			}
			if _, err := c.doMediaServiceJSON(ctx, http.MethodGet, "emby/Users/"+uid+"/Items", q, nil, &resp); err != nil {
				return all, err
			}
			if len(resp.Items) == 0 {
				if resp.TotalRecordCount > 0 && start < resp.TotalRecordCount {
					return all, fmt.Errorf("ugreen 媒体服务分页返回空页（start=%d, total=%d），中止本次全量同步以防误删", start, resp.TotalRecordCount)
				}
				break
			}
			for _, it := range resp.Items {
				if it.ID == "" {
					continue
				}
				if _, dup := seen[it.ID]; dup {
					continue
				}
				seen[it.ID] = struct{}{}
				tid, _ := strconv.Atoi(lookupProviderID(it.ProviderIds, "Tmdb"))
				if tid <= 0 {
					tid = extractTMDBIDFromMediaPath(it.Path)
				}
				yr := ""
				if it.ProductionYear > 0 {
					yr = strconv.Itoa(it.ProductionYear)
				}
				itemType := string(domain.MediaTypeMovie)
				isSeries := strings.EqualFold(it.Type, "Series")
				if isSeries {
					itemType = string(domain.MediaTypeTV)
					seriesIndices = append(seriesIndices, len(all))
				}
				all = append(all, MediaItem{
					Server:        c.cfg.Name,
					LibraryID:     firstNonEmptyString(lib.Name, lib.ID),
					ItemID:        it.ID,
					ItemType:      itemType,
					Title:         it.Name,
					OriginalTitle: it.OriginalTitle,
					Year:          yr,
					TMDBID:        tid,
					IMDBID:        lookupProviderID(it.ProviderIds, "Imdb"),
					TVDBID:        lookupProviderID(it.ProviderIds, "Tvdb"),
					Path:          it.Path,
				})
			}
			if len(resp.Items) < pageSize || (resp.TotalRecordCount > 0 && start+len(resp.Items) >= resp.TotalRecordCount) {
				break
			}
		}
	}
	if err := c.fillSeriesSeasonsConcurrent(ctx, all, seriesIndices, c.getMediaServiceSeriesEpisodes); err != nil {
		return all, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return all, nil
}

func (c *UgreenClient) listAllInternalItems(ctx context.Context, libs []Library, isAllowed func(Library) bool) ([]MediaItem, error) {
	var all []MediaItem
	var seriesIndices []int
	seen := make(map[string]struct{})

	for _, lib := range libs {
		if !isAllowed(lib) {
			continue
		}
		if len(lib.Paths) == 0 {
			if lib.ItemCount > 0 {
				return nil, fmt.Errorf("绿联媒体库 %s 未解析到目录路径，跳过本次全量同步", firstNonEmptyString(lib.Name, lib.ID))
			}
			continue
		}
		rootPath := strings.TrimSpace(lib.Paths[0])
		if rootPath == "" {
			continue
		}
		videos, err := c.walkInternalFolderVideos(ctx, rootPath)
		if err != nil {
			return all, err
		}
		for _, vi := range videos {
			if vi.Type != 1 && vi.Type != 2 {
				continue
			}
			fb := domain.MediaTypeMovie
			if vi.Type == 2 {
				fb = domain.MediaTypeTV
			}
			item := c.buildInternalMediaItem(vi, fb)
			if item.ItemID == "" {
				continue
			}
			if _, dup := seen[item.ItemID]; dup {
				continue
			}
			seen[item.ItemID] = struct{}{}
			item.LibraryID = firstNonEmptyString(lib.Name, lib.ID)
			if vi.Type == 2 {
				item.ItemType = string(domain.MediaTypeTV)
				seriesIndices = append(seriesIndices, len(all))
			} else {
				item.ItemType = string(domain.MediaTypeMovie)
			}
			all = append(all, item)
		}
	}
	if err := c.fillSeriesSeasonsConcurrent(ctx, all, seriesIndices, c.getInternalSeriesEpisodes); err != nil {
		return all, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return all, nil
}

func (c *UgreenClient) walkInternalFolderVideos(ctx context.Context, rootPath string) ([]ugreenVideoInfo, error) {
	queue := []string{rootPath}
	visited := make(map[string]struct{})
	var out []ugreenVideoInfo

	for len(queue) > 0 && len(visited) < ugreenMaxWalkPaths {
		cur := queue[0]
		queue = queue[1:]
		if _, ok := visited[cur]; ok {
			continue
		}
		visited[cur] = struct{}{}

		for page := 1; page <= ugreenFolderPageLimit; page++ {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			res, err := c.doInternalRequest(ctx, http.MethodGet, "v1/video/poster_wall/media_lib/get_folder", map[string]any{
				"path":       cur,
				"page":       page,
				"page_size":  100,
				"sort_type":  1,
				"order_type": 1,
			}, nil)
			if err != nil {
				return out, err
			}
			if !res.success() {
				return out, fmt.Errorf("ugreen 读取海报墙目录失败: %s (code=%d)", res.Msg, res.Code)
			}
			var pageData struct {
				IsLastPage bool              `json:"is_last_page"`
				VideoArr   []ugreenVideoInfo `json:"video_arr"`
				FolderArr  []struct {
					Path string `json:"path"`
				} `json:"folder_arr"`
			}
			if err := json.Unmarshal(res.Data, &pageData); err != nil {
				return out, err
			}
			out = append(out, pageData.VideoArr...)
			for _, f := range pageData.FolderArr {
				sub := strings.TrimSpace(f.Path)
				if sub != "" {
					if _, seen := visited[sub]; !seen {
						queue = append(queue, sub)
					}
				}
			}
			if pageData.IsLastPage || (len(pageData.VideoArr) == 0 && len(pageData.FolderArr) == 0) {
				break
			}
			if page == ugreenFolderPageLimit {
				return out, fmt.Errorf("ugreen 目录 %s 达到单目录分页上限 (%d)，中止本次全量同步以防误删", cur, ugreenFolderPageLimit)
			}
		}
	}
	if len(queue) > 0 {
		return out, fmt.Errorf("ugreen 媒体库遍历达到目录上限 (%d)，仍有 %d 个待遍历目录，中止本次全量同步以防误删", ugreenMaxWalkPaths, len(queue))
	}
	return out, nil
}

func (c *UgreenClient) fillSeriesSeasonsConcurrent(
	ctx context.Context,
	all []MediaItem,
	indices []int,
	fetch func(context.Context, string) (map[int][]int, error),
) error {
	if len(indices) == 0 {
		return nil
	}
	workers := 8
	if len(indices) < workers {
		workers = len(indices)
	}
	ch := make(chan int, len(indices))
	for _, idx := range indices {
		ch <- idx
	}
	close(ch)
	var (
		wg         sync.WaitGroup
		errMu      sync.Mutex
		seasonErrs []error
	)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range ch {
				if cerr := ctx.Err(); cerr != nil {
					errMu.Lock()
					seasonErrs = append(seasonErrs, cerr)
					errMu.Unlock()
					return
				}
				eps, err := fetch(ctx, all[idx].ItemID)
				if err != nil {
					errMu.Lock()
					seasonErrs = append(seasonErrs, fmt.Errorf("series %s(%s): %w", all[idx].Title, all[idx].ItemID, err))
					errMu.Unlock()
					continue
				}
				all[idx].SeasonInfo = eps
			}
		}()
	}
	wg.Wait()
	if len(seasonErrs) > 0 {
		return fmt.Errorf("ugreen: 拉取剧集季集信息失败(%d/%d): %w", len(seasonErrs), len(indices), errors.Join(seasonErrs...))
	}
	return nil
}

// GetLatestItems 查询绿联最近入库的电影与剧集（供首页最近入库与快照兜底）。
func (c *UgreenClient) GetLatestItems(ctx context.Context, limit int) ([]MediaItem, error) {
	if limit <= 0 {
		limit = 20
	}
	if err := c.ensureAuthenticated(ctx, false); err != nil {
		return nil, err
	}
	if c.ActiveMode() == UgreenModeMediaService {
		c.mu.RLock()
		uid := c.msUserID
		c.mu.RUnlock()
		q := url.Values{}
		q.Set("Recursive", "true")
		q.Set("IncludeItemTypes", "Movie,Series")
		q.Set("Limit", strconv.Itoa(limit))
		q.Set("SortBy", "DateCreated")
		q.Set("SortOrder", "Descending")
		q.Set("Fields", "ProviderIds,OriginalTitle,ProductionYear,Path,ParentId")
		var resp struct {
			Items []struct {
				ID             string            `json:"Id"`
				ParentID       string            `json:"ParentId"`
				Type           string            `json:"Type"`
				Name           string            `json:"Name"`
				OriginalTitle  string            `json:"OriginalTitle"`
				ProductionYear int               `json:"ProductionYear"`
				Path           string            `json:"Path"`
				ProviderIds    map[string]string `json:"ProviderIds"`
			} `json:"Items"`
		}
		if _, err := c.doMediaServiceJSON(ctx, http.MethodGet, "emby/Users/"+uid+"/Items", q, nil, &resp); err != nil {
			return nil, err
		}
		out := make([]MediaItem, 0, len(resp.Items))
		for _, it := range resp.Items {
			tid, _ := strconv.Atoi(lookupProviderID(it.ProviderIds, "Tmdb"))
			yr := ""
			if it.ProductionYear > 0 {
				yr = strconv.Itoa(it.ProductionYear)
			}
			out = append(out, MediaItem{
				Server:        c.cfg.Name,
				LibraryID:     it.ParentID,
				ItemID:        it.ID,
				ItemType:      normalizeCanonicalMediaItemType(it.Type, domain.MediaTypeMovie),
				Title:         it.Name,
				OriginalTitle: it.OriginalTitle,
				Year:          yr,
				TMDBID:        tid,
				IMDBID:        lookupProviderID(it.ProviderIds, "Imdb"),
				Path:          it.Path,
			})
		}
		return out, nil
	}

	res, err := c.doInternalRequest(ctx, http.MethodGet, "v1/video/recently_update/get", map[string]any{
		"page":              1,
		"page_size":         limit,
		"language":          ugreenLanguage,
		"create_time_order": "false",
	}, nil)
	if err != nil {
		return nil, err
	}
	if !res.success() {
		return nil, fmt.Errorf("ugreen 获取最近入库失败: %s (code=%d)", res.Msg, res.Code)
	}
	var payload struct {
		VideoArr []ugreenVideoWrapper `json:"video_arr"`
	}
	if err := json.Unmarshal(res.Data, &payload); err != nil {
		return nil, err
	}
	out := make([]MediaItem, 0, len(payload.VideoArr))
	for _, w := range payload.VideoArr {
		vi := w.effectiveVideoInfo()
		fb := domain.MediaTypeMovie
		if vi.Type == 2 {
			fb = domain.MediaTypeTV
		}
		item := c.buildInternalMediaItem(vi, fb)
		if item.ItemID != "" {
			out = append(out, item)
		}
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// GetPlayingItems 获取绿联当前账号的继续观看条目。
func (c *UgreenClient) GetPlayingItems(ctx context.Context, limit int) ([]PlayingItem, error) {
	if limit <= 0 {
		limit = 12
	}
	if err := c.ensureAuthenticated(ctx, false); err != nil {
		return nil, err
	}
	rootLink := c.BuildRootURL()
	if c.ActiveMode() == UgreenModeMediaService {
		c.mu.RLock()
		uid := c.msUserID
		c.mu.RUnlock()
		q := url.Values{}
		q.Set("Limit", strconv.Itoa(limit))
		q.Set("MediaTypes", "Video")
		var resp struct {
			Items []struct {
				ID                string `json:"Id"`
				Type              string `json:"Type"`
				Name              string `json:"Name"`
				SeriesName        string `json:"SeriesName"`
				SeriesID          string `json:"SeriesId"`
				ProductionYear    int    `json:"ProductionYear"`
				ParentIndexNumber int    `json:"ParentIndexNumber"`
				IndexNumber       int    `json:"IndexNumber"`
				UserData          struct {
					PlayedPercentage float64 `json:"PlayedPercentage"`
				} `json:"UserData"`
			} `json:"Items"`
		}
		if _, err := c.doMediaServiceJSON(ctx, http.MethodGet, "emby/Users/"+uid+"/Items/Resume", q, nil, &resp); err != nil {
			return nil, err
		}
		out := make([]PlayingItem, 0, len(resp.Items))
		for _, it := range resp.Items {
			title := it.Name
			sub := ""
			if it.ProductionYear > 0 {
				sub = strconv.Itoa(it.ProductionYear)
			}
			imgID := it.ID
			tp := string(domain.MediaTypeMovie)
			if strings.EqualFold(it.Type, "Episode") {
				tp = string(domain.MediaTypeTV)
				if it.SeriesName != "" {
					title = it.SeriesName
				}
				sub = fmt.Sprintf("S%02dE%02d · %s", it.ParentIndexNumber, it.IndexNumber, it.Name)
				if it.SeriesID != "" {
					imgID = it.SeriesID
				}
			} else if strings.EqualFold(it.Type, "Series") {
				tp = string(domain.MediaTypeTV)
			}
			yr := ""
			if it.ProductionYear > 0 {
				yr = strconv.Itoa(it.ProductionYear)
			}
			out = append(out, PlayingItem{
				Server:   c.cfg.Name,
				ID:       it.ID,
				ImageID:  imgID,
				Type:     tp,
				Title:    title,
				Subtitle: sub,
				Year:     yr,
				Season:   it.ParentIndexNumber,
				Episode:  it.IndexNumber,
				Percent:  it.UserData.PlayedPercentage,
				PlayURL:  rootLink,
			})
		}
		return out, nil
	}

	res, err := c.doInternalRequest(ctx, http.MethodGet, "v1/video/recently_played/get", map[string]any{
		"page":              1,
		"page_size":         limit,
		"language":          ugreenLanguage,
		"create_time_order": "false",
	}, nil)
	if err != nil {
		return nil, err
	}
	if !res.success() {
		return nil, fmt.Errorf("ugreen 获取继续观看失败: %s (code=%d)", res.Msg, res.Code)
	}
	var payload struct {
		VideoArr []ugreenVideoWrapper `json:"video_arr"`
	}
	if err := json.Unmarshal(res.Data, &payload); err != nil {
		return nil, err
	}
	out := make([]PlayingItem, 0, len(payload.VideoArr))
	for _, w := range payload.VideoArr {
		vi := w.effectiveVideoInfo()
		id := cleanAnyID(vi.UGVideoInfoID)
		if id == "" {
			continue
		}
		c.rememberInternalImageHint(id, vi.PosterPath, vi.BackdropPath)
		tp := string(domain.MediaTypeMovie)
		sub := "电影"
		if vi.Type == 2 {
			tp = string(domain.MediaTypeTV)
			sub = firstNonEmptyString(w.PlayStatus.TVName, "剧集")
		}
		pct := w.PlayStatus.Progress * 100
		if pct < 0 {
			pct = 0
		} else if pct > 100 {
			pct = 100
		}
		out = append(out, PlayingItem{
			Server:   c.cfg.Name,
			ID:       id,
			ImageID:  id,
			Type:     tp,
			Title:    vi.Name,
			Subtitle: sub,
			Year:     parseUgreenVideoYear(vi),
			TMDBID:   vi.TMDBID,
			Percent:  pct,
			PlayURL:  rootLink,
		})
	}
	return out, nil
}

// FetchImage 拉取绿联影视条目海报/背景图（自动区分 media_service 9443 图片端点与 internal getImaStream 代理）。
func (c *UgreenClient) FetchImage(ctx context.Context, itemID, imgType string, maxWidth int) (body []byte, contentType string, statusCode int, err error) {
	safeID, err := SanitizeItemID(itemID)
	if err != nil {
		return nil, "", http.StatusBadRequest, err
	}
	if err := c.ensureAuthenticated(ctx, false); err != nil {
		return nil, "", http.StatusBadGateway, err
	}
	switch strings.TrimSpace(imgType) {
	case "Primary", "Backdrop", "Thumb", "Banner", "Logo":
		imgType = strings.TrimSpace(imgType)
	default:
		imgType = "Primary"
	}
	if maxWidth <= 0 {
		maxWidth = 400
	}

	var targetURL string
	if c.ActiveMode() == UgreenModeMediaService {
		c.mu.RLock()
		tok := c.msToken
		c.mu.RUnlock()
		q := url.Values{}
		q.Set("maxWidth", strconv.Itoa(maxWidth))
		q.Set("quality", "88")
		if tok != "" {
			q.Set("api_key", tok)
		}
		targetURL = c.baseURL + "/emby/Items/" + safeID + "/Images/" + imgType + "?" + q.Encode()
	} else {
		c.mu.RLock()
		targetURL = c.imageURLHint[itemID]
		c.mu.RUnlock()
		if targetURL == "" {
			// 尝试通过条目详情查询海报地址
			if res, rerr := c.doInternalRequest(ctx, http.MethodGet, "v1/video/recently_played/info", map[string]any{
				"ug_video_info_id": itemID,
				"version_control":  "true",
			}, nil); rerr == nil && (res.Code == 200 || res.Code == 1303) {
				var info struct {
					VideoInfo *ugreenVideoInfo `json:"video_info"`
				}
				if json.Unmarshal(res.Data, &info) == nil && info.VideoInfo != nil {
					if imgType == "Backdrop" {
						targetURL = firstNonEmptyString(c.resolveInternalImageURL(info.VideoInfo.BackdropPath), c.resolveInternalImageURL(info.VideoInfo.PosterPath))
					} else {
						targetURL = firstNonEmptyString(c.resolveInternalImageURL(info.VideoInfo.PosterPath), c.resolveInternalImageURL(info.VideoInfo.BackdropPath))
					}
					if targetURL != "" {
						c.mu.Lock()
						c.imageURLHint[itemID] = targetURL
						c.mu.Unlock()
					}
				}
			}
		}
		if targetURL == "" {
			return nil, "", http.StatusNotFound, errors.New("ugreen 未找到条目图片")
		}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, "", 0, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", 0, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, "", resp.StatusCode, err
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "image/jpeg"
	}
	if resp.StatusCode != http.StatusOK {
		return data, ct, resp.StatusCode, fmt.Errorf("ugreen image HTTP %d", resp.StatusCode)
	}
	return data, ct, resp.StatusCode, nil
}

func (c *UgreenClient) resolveInternalImageURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || (!strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://")) {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		return ""
	}
	if strings.EqualFold(u.Host, "scraper.ugnas.com") {
		c.mu.RLock()
		tok := c.staticToken
		isUGK := c.isUGK
		c.mu.RUnlock()
		if tok != "" {
			q := url.Values{}
			q.Set("app_name", "web")
			q.Set("name", s)
			q.Set("size", "1")
			if isUGK {
				q.Set("ugk", tok)
			} else {
				q.Set("token", tok)
			}
			return c.baseURL + "/ugreen/v2/video/getImaStream?" + q.Encode()
		}
	}
	return s
}

func (c *UgreenClient) rememberInternalImageHint(itemID, poster, backdrop string) {
	if itemID == "" {
		return
	}
	u := firstNonEmptyString(c.resolveInternalImageURL(poster), c.resolveInternalImageURL(backdrop))
	if u == "" {
		return
	}
	c.mu.Lock()
	c.imageURLHint[itemID] = u
	c.mu.Unlock()
}

type ugreenVideoInfo struct {
	UGVideoInfoID any     `json:"ug_video_info_id"`
	MediaLibSetID any     `json:"media_lib_set_id"`
	Type          int     `json:"type"` // 0 folder, 1 movie, 2 series, 3 collection
	Name          string  `json:"name"`
	OriginalName  string  `json:"original_name"`
	Year          int     `json:"year"`
	ReleaseDate   float64 `json:"release_date"`
	TMDBID        int     `json:"tmdb_id"`
	Path          string  `json:"path"`
	PosterPath    string  `json:"poster_path"`
	BackdropPath  string  `json:"backdrop_path"`
}

type ugreenPlayStatus struct {
	Progress    float64 `json:"progress"`
	WatchStatus int     `json:"watch_status"`
	TVName      string  `json:"tv_name"`
}

type ugreenVideoWrapper struct {
	VideoInfo  *ugreenVideoInfo `json:"video_info"`
	PlayStatus ugreenPlayStatus `json:"play_status"`
	ugreenVideoInfo
}

func (w ugreenVideoWrapper) effectiveVideoInfo() ugreenVideoInfo {
	if w.VideoInfo != nil {
		return *w.VideoInfo
	}
	return w.ugreenVideoInfo
}

type ugreenVideoBucket struct {
	VideoArr []ugreenVideoWrapper `json:"video_arr"`
}

func extractBucketVideoInfos(b ugreenVideoBucket) []ugreenVideoInfo {
	out := make([]ugreenVideoInfo, 0, len(b.VideoArr))
	for _, w := range b.VideoArr {
		vi := w.effectiveVideoInfo()
		if cleanAnyID(vi.UGVideoInfoID) != "" {
			out = append(out, vi)
		}
	}
	return out
}

func (c *UgreenClient) buildInternalMediaItem(vi ugreenVideoInfo, fallback domain.MediaType) MediaItem {
	id := cleanAnyID(vi.UGVideoInfoID)
	c.rememberInternalImageHint(id, vi.PosterPath, vi.BackdropPath)
	tid := vi.TMDBID
	if tid <= 0 {
		tid = extractTMDBIDFromMediaPath(vi.Path)
	}
	itemType := normalizeCanonicalMediaItemType(mapUgreenInternalItemType(vi.Type), fallback)
	return MediaItem{
		Server:        c.cfg.Name,
		LibraryID:     cleanAnyID(vi.MediaLibSetID),
		ItemID:        id,
		ItemType:      itemType,
		Title:         strings.TrimSpace(vi.Name),
		OriginalTitle: strings.TrimSpace(vi.OriginalName),
		Year:          parseUgreenVideoYear(vi),
		TMDBID:        tid,
		Path:          strings.TrimSpace(vi.Path),
	}
}

func mapUgreenInternalItemType(videoType int) string {
	switch videoType {
	case 1:
		return "Movie"
	case 2:
		return "Series"
	case 3:
		return "Collection"
	case 0:
		return "Folder"
	default:
		return "Video"
	}
}

func parseUgreenVideoYear(vi ugreenVideoInfo) string {
	if vi.Year > 0 {
		return strconv.Itoa(vi.Year)
	}
	if vi.ReleaseDate > 0 {
		return strconv.Itoa(time.Unix(int64(vi.ReleaseDate), 0).Year())
	}
	return ""
}

func mapUgreenCollectionType(collectionType, name, pathStr string) string {
	switch strings.ToLower(strings.TrimSpace(collectionType)) {
	case "movies":
		return string(domain.MediaTypeMovie)
	case "tvshows", "tv", "series":
		return string(domain.MediaTypeTV)
	default:
		return inferUgreenLibraryType(name, pathStr)
	}
}

func inferUgreenLibraryType(name, pathStr string) string {
	if strings.Contains(pathStr, "电视剧") ||
		strings.Contains(name, "剧") || strings.Contains(name, "综艺") ||
		strings.Contains(name, "动漫") || strings.Contains(name, "纪录片") {
		return string(domain.MediaTypeTV)
	}
	if strings.Contains(pathStr, "电影") || strings.Contains(name, "电影") {
		return string(domain.MediaTypeMovie)
	}
	return "未知"
}

func normalizeUgreenTitle(title string) string {
	s := strings.TrimSpace(title)
	if s == "" {
		return ""
	}
	base, _ := splitTrailingYearFromTitle(s)
	stripped := strings.TrimSpace(ugreenSeasonSuffixRe.ReplaceAllString(base, ""))
	if stripped != "" {
		return stripped
	}
	return base
}

func matchesUgreenCandidate(candTitle, candOrig, candYear string, candTMDB int, candIMDB string, wantTitle, wantYear string, wantTMDB int, wantIMDB string) bool {
	// 严防同名异片串台：双方均有明确外部 ID 且冲突时直接拒绝
	if wantTMDB > 0 && candTMDB > 0 && candTMDB != wantTMDB {
		return false
	}
	if strings.TrimSpace(wantIMDB) != "" && strings.TrimSpace(candIMDB) != "" && !strings.EqualFold(strings.TrimSpace(wantIMDB), strings.TrimSpace(candIMDB)) {
		return false
	}
	// 外部 ID 精确命中时直接通过（兼容绿联分季标题/年份差异）
	if wantTMDB > 0 && candTMDB == wantTMDB {
		return true
	}
	if strings.TrimSpace(wantIMDB) != "" && strings.EqualFold(strings.TrimSpace(wantIMDB), strings.TrimSpace(candIMDB)) {
		return true
	}

	wtRaw := strings.TrimSpace(wantTitle)
	wtNorm := normalizeUgreenTitle(wantTitle)
	if wtRaw == "" {
		return false
	}
	titleMatched := false
	for _, ct := range []string{candTitle, candOrig} {
		ct = strings.TrimSpace(ct)
		if ct == "" {
			continue
		}
		if strings.EqualFold(ct, wtRaw) || strings.EqualFold(normalizeUgreenTitle(ct), wtNorm) {
			titleMatched = true
			break
		}
	}
	if !titleMatched {
		return false
	}
	wy := strings.TrimSpace(wantYear)
	if len(wy) > 4 {
		wy = wy[:4]
	}
	cy := strings.TrimSpace(candYear)
	if len(cy) > 4 {
		cy = cy[:4]
	}
	if wy != "" && cy != "" && wy != cy {
		return false
	}
	return true
}

func sortedSeasonMapFromSets(sets map[int]map[int]struct{}) map[int][]int {
	out := make(map[int][]int, len(sets))
	for s, set := range sets {
		eps := make([]int, 0, len(set))
		for e := range set {
			eps = append(eps, e)
		}
		sort.Ints(eps)
		out[s] = eps
	}
	return out
}

func parseAnyInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	default:
		return -1
	}
}

func stringMapVal(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func cleanAnyID(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		return strconv.FormatInt(int64(x), 10)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		s := strings.TrimSpace(fmt.Sprint(v))
		if s == "<nil>" {
			return ""
		}
		return s
	}
}

func firstNonEmptyString(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func containsString(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}
