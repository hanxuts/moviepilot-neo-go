package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	defaultTorrentFetchUA = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	maxTorrentBodyBytes   = 16 << 20
	maxMTorrentRespBytes  = 2 << 20
)

var (
	// ErrTorrentNotBencodeHTML 表示站点返回 HTML/XML 登录或风控拦截页而非 .torrent 文件。
	ErrTorrentNotBencodeHTML = errors.New("站点返回登录/拦截页而非种子文件，请检查站点 Cookie 或认证状态")
	// ErrTorrentInvalidContent 表示站点返回内容为空、JSON 错误或非合法 Bencode 种子文件。
	ErrTorrentInvalidContent = errors.New("站点返回内容不是有效的 .torrent 文件")
	// ErrMTorrentAuthFailed 表示 MTorrent 协议换票接口鉴权失败（HTTP 401/403 或业务鉴权码）。
	ErrMTorrentAuthFailed = errors.New("站点换取种子下载链接鉴权失败，请检查站点 API Key")
	// ErrTorrentRedirectBlocked 表示种子抓取或换票重定向命中 SSRF 防护或协议降级策略而被阻断。
	ErrTorrentRedirectBlocked = errors.New("种子重定向目标被安全策略拦截")

	errTorrentMagnetRedirect = errors.New("magnet redirect")
)

// TorrentFetchOptions 定义预拉取 .torrent 文件（含 MTorrent genDlToken 换票）的参数。
type TorrentFetchOptions struct {
	URL             string
	Cookie          string
	APIKey          string
	UA              string
	Referer         string
	SiteName        string
	ValidateTorrent func([]byte) error
}

// TorrentFetchResult 表示预拉取种子的结果（.torrent 字节或 magnet 链接）。
type TorrentFetchResult struct {
	TorrentBytes []byte
	Magnet       string
	Exchanged    bool
}

// FallbackBlockCheck 汇总预拉取失败后判断是否禁止按公开直链回退交由下载器直拉的上下文。
type FallbackBlockCheck struct {
	URL        string
	Cookie     string
	APIKey     string
	HasSite    bool
	SitePublic bool
	FetchErr   error
}

// IsMTorrentGenDlTokenURL 判断链接是否为 MTorrent 协议的 /torrent/genDlToken 换票接口地址。
func IsMTorrentGenDlTokenURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return false
	}
	cleanPath := strings.TrimRight(strings.ToLower(strings.TrimSpace(u.Path)), "/")
	return strings.HasSuffix(cleanPath, "/torrent/gendltoken")
}

// ShouldBlockDirectURLFallback 判断预拉取失败后是否严禁回退 opts.URL 交由下载器直拉。
// 只要满足以下任一条件均必须返回 true，直接向调用方暴露真实错误：
//   - 存在 Cookie 或 API Key 认证信息；
//   - 归属非公开私有站点；
//   - 链接为 MTorrent /torrent/genDlToken 换票接口；
//   - 失败原因为返回 HTML 登录页、非法 .torrent 内容或鉴权失效。
func ShouldBlockDirectURLFallback(c FallbackBlockCheck) bool {
	if strings.TrimSpace(c.Cookie) != "" {
		return true
	}
	if strings.TrimSpace(c.APIKey) != "" {
		return true
	}
	if c.HasSite && !c.SitePublic {
		return true
	}
	if IsMTorrentGenDlTokenURL(c.URL) {
		return true
	}
	if errors.Is(c.FetchErr, ErrTorrentNotBencodeHTML) ||
		errors.Is(c.FetchErr, ErrTorrentInvalidContent) ||
		errors.Is(c.FetchErr, ErrMTorrentAuthFailed) {
		return true
	}
	return false
}

// FetchTorrent 统一预拉取种子文件：
//   - 若目标为 MTorrent /torrent/genDlToken 接口，先以 POST + x-api-key 换取一次性真实下载链接，
//     再通过 GET 拉取 .torrent 字节（不向下载节点透传 x-api-key）；
//   - 校验响应体为有效 .torrent（拒绝 HTML/XML/JSON/空内容，且可执行严格 Bencode 校验）；
//   - 自动捕获 302 magnet: 跳转或明文 magnet: 响应体。
func FetchTorrent(ctx context.Context, baseClient *http.Client, opts TorrentFetchOptions) (*TorrentFetchResult, error) {
	rawURI := strings.TrimSpace(opts.URL)
	if rawURI == "" {
		return nil, errors.New("种子下载链接为空")
	}
	if strings.HasPrefix(strings.ToLower(rawURI), "magnet:") {
		return &TorrentFetchResult{Magnet: rawURI}, nil
	}

	label := strings.TrimSpace(opts.SiteName)
	if label == "" {
		label = "站点"
	}
	ua := strings.TrimSpace(opts.UA)
	if ua == "" {
		ua = defaultTorrentFetchUA
	}
	apiKey := strings.TrimSpace(opts.APIKey)
	cookie := strings.TrimSpace(opts.Cookie)
	referer := strings.TrimSpace(opts.Referer)

	targetURL := rawURI
	exchanged := false
	if IsMTorrentGenDlTokenURL(rawURI) {
		dlURL, err := ExchangeMTorrentDlToken(ctx, baseClient, rawURI, apiKey, ua, referer, label)
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(strings.ToLower(dlURL), "magnet:") {
			return &TorrentFetchResult{Magnet: dlURL, Exchanged: true}, nil
		}
		// 若原始换票源为外部地址，换票返回的一次性下载链接同样禁止指向回环/内网 SSRF 地址
		if initU, perr := url.Parse(rawURI); perr == nil && initU != nil && !isLoopbackOrRestrictedLiteralHost(ctx, initU.Hostname()) {
			if du, derr := url.Parse(dlURL); derr == nil && du != nil {
				if serr := validateTorrentHostSSRF(ctx, du.Hostname(), baseClient); serr != nil {
					return nil, fmt.Errorf("%s 换票下载地址被拦截: %w", label, serr)
				}
			}
		}
		targetURL = dlURL
		exchanged = true
	}

	var capturedMagnet string
	httpCli := cloneHTTPClientWithRedirect(baseClient, 25*time.Second, func(req *http.Request, via []*http.Request) error {
		if strings.HasPrefix(strings.ToLower(req.URL.Scheme), "magnet") || strings.HasPrefix(strings.ToLower(req.URL.String()), "magnet:") {
			capturedMagnet = req.URL.String()
			return errTorrentMagnetRedirect
		}
		if len(via) >= 6 {
			return errors.New("种子重定向次数过多")
		}
		if rerr := validateTorrentRedirectURL(req.Context(), req.URL, via, baseClient); rerr != nil {
			return rerr
		}
		// 始终剥离 x-api-key，仅在非换票直链且同协议同主机跳转时保留 Cookie
		req.Header.Del("x-api-key")
		if !exchanged && cookie != "" && len(via) > 0 &&
			strings.EqualFold(req.URL.Host, via[0].URL.Host) &&
			strings.EqualFold(req.URL.Scheme, via[0].URL.Scheme) {
			req.Header.Set("Cookie", cookie)
		} else {
			req.Header.Del("Cookie")
		}
		return nil
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("种子地址无效: %s", redactSensitiveText(err.Error(), apiKey, cookie))
	}
	req.Header.Set("User-Agent", ua)
	// 换票后的一次性下载链接自带签名参数，严禁向下载节点附带 x-api-key 或无关 Cookie
	if !exchanged {
		if cookie != "" {
			req.Header.Set("Cookie", cookie)
		}
		if referer != "" {
			req.Header.Set("Referer", referer)
		}
	}

	resp, err := httpCli.Do(req)
	if err != nil {
		if capturedMagnet != "" {
			return &TorrentFetchResult{Magnet: capturedMagnet, Exchanged: exchanged}, nil
		}
		return nil, fmt.Errorf("下载种子文件失败: %s", redactSensitiveText(err.Error(), apiKey, cookie))
	}
	defer resp.Body.Close()

	if loc := strings.TrimSpace(resp.Header.Get("Location")); strings.HasPrefix(strings.ToLower(loc), "magnet:") {
		return &TorrentFetchResult{Magnet: loc, Exchanged: exchanged}, nil
	}
	if capturedMagnet != "" {
		return &TorrentFetchResult{Magnet: capturedMagnet, Exchanged: exchanged}, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s 返回 HTTP %d，无法获取种子文件", label, resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTorrentBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取种子内容失败: %s", redactSensitiveText(err.Error(), apiKey, cookie))
	}
	if len(data) > maxTorrentBodyBytes {
		return nil, fmt.Errorf("%w (%s 种子文件体积超过 16MiB 上限)", ErrTorrentInvalidContent, label)
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("%w (%s 返回空内容)", ErrTorrentInvalidContent, label)
	}
	lowerPrefix := strings.ToLower(string(trimmed[:min(64, len(trimmed))]))
	if strings.HasPrefix(lowerPrefix, "magnet:") {
		return &TorrentFetchResult{Magnet: string(trimmed), Exchanged: exchanged}, nil
	}
	if strings.HasPrefix(lowerPrefix, "<!doctype") || strings.HasPrefix(lowerPrefix, "<html") || strings.HasPrefix(lowerPrefix, "<?xml") {
		return nil, fmt.Errorf("%w (%s)", ErrTorrentNotBencodeHTML, label)
	}
	if trimmed[0] == '{' || trimmed[0] == '[' {
		return nil, fmt.Errorf("%w (%s 返回 JSON 响应而非种子文件)", ErrTorrentInvalidContent, label)
	}
	if trimmed[0] != 'd' {
		return nil, fmt.Errorf("%w (%s)", ErrTorrentInvalidContent, label)
	}
	if opts.ValidateTorrent != nil {
		if verr := opts.ValidateTorrent(trimmed); verr != nil {
			return nil, fmt.Errorf("%w (%s: %s)", ErrTorrentInvalidContent, label, redactSensitiveText(verr.Error(), apiKey, cookie))
		}
	}
	return &TorrentFetchResult{
		TorrentBytes: trimmed,
		Exchanged:    exchanged,
	}, nil
}

// ExchangeMTorrentDlToken 按 MTorrent 协议向 /torrent/genDlToken 发起 POST 换票请求，返回一次性真实下载链接。
func ExchangeMTorrentDlToken(ctx context.Context, baseClient *http.Client, genURL, apiKey, ua, referer, siteName string) (string, error) {
	label := strings.TrimSpace(siteName)
	if label == "" {
		label = "站点"
	}
	u, err := url.Parse(strings.TrimSpace(genURL))
	if err != nil || u == nil || u.Host == "" {
		return "", fmt.Errorf("%s 换票链接无效", label)
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("%s 换票链接协议不受支持", label)
	}
	torrentID := strings.TrimSpace(u.Query().Get("id"))
	if torrentID == "" {
		for k, vals := range u.Query() {
			if strings.EqualFold(k, "id") && len(vals) > 0 && strings.TrimSpace(vals[0]) != "" {
				torrentID = strings.TrimSpace(vals[0])
				break
			}
		}
	}
	if torrentID == "" {
		return "", fmt.Errorf("%s 换票链接缺少种子 ID", label)
	}

	key := strings.TrimSpace(apiKey)
	if key == "" {
		return "", fmt.Errorf("%w (%s 未配置 API Key)", ErrMTorrentAuthFailed, label)
	}
	if strings.TrimSpace(ua) == "" {
		ua = defaultTorrentFetchUA
	}

	endpoint := (&url.URL{
		Scheme: u.Scheme,
		Host:   u.Host,
		Path:   u.Path,
	}).String()
	formBody := url.Values{"id": {torrentID}}.Encode()

	httpCli := cloneHTTPClientWithRedirect(baseClient, 20*time.Second, func(req *http.Request, via []*http.Request) error {
		if len(via) >= 6 {
			return errors.New("换票请求重定向次数过多")
		}
		if rerr := validateTorrentRedirectURL(req.Context(), req.URL, via, baseClient); rerr != nil {
			return rerr
		}
		if len(via) > 0 && (!strings.EqualFold(req.URL.Host, via[0].URL.Host) || !strings.EqualFold(req.URL.Scheme, via[0].URL.Scheme)) {
			req.Header.Del("x-api-key")
			req.Header.Del("Cookie")
		}
		return nil
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(formBody))
	if err != nil {
		return "", fmt.Errorf("%s 构造换票请求失败: %s", label, redactSensitiveText(err.Error(), key))
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("x-api-key", key)
	req.Header.Set("User-Agent", ua)
	if strings.TrimSpace(referer) != "" {
		req.Header.Set("Referer", strings.TrimSpace(referer))
	}

	resp, err := httpCli.Do(req)
	if err != nil {
		return "", fmt.Errorf("%s 换取种子下载链接失败: %s", label, redactSensitiveText(err.Error(), key))
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxMTorrentRespBytes+1))
	if err != nil {
		return "", fmt.Errorf("%s 读取换票响应失败: %s", label, redactSensitiveText(err.Error(), key))
	}
	if len(raw) > maxMTorrentRespBytes {
		return "", fmt.Errorf("%w (%s 换票响应体积超过 2MiB 上限)", ErrTorrentInvalidContent, label)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return "", fmt.Errorf("%w (%s, HTTP %d)", ErrMTorrentAuthFailed, label, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("%s 换取种子下载链接失败（HTTP %d）", label, resp.StatusCode)
	}

	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", fmt.Errorf("%w (%s 换票返回空响应)", ErrTorrentInvalidContent, label)
	}
	lowerPrefix := strings.ToLower(string(trimmed[:min(64, len(trimmed))]))
	if strings.HasPrefix(lowerPrefix, "<!doctype") || strings.HasPrefix(lowerPrefix, "<html") || strings.HasPrefix(lowerPrefix, "<?xml") {
		return "", fmt.Errorf("%w (%s 换票返回拦截页)", ErrTorrentNotBencodeHTML, label)
	}

	var parsed struct {
		Code    any             `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		return "", fmt.Errorf("%w (%s 换票响应不是合法 JSON)", ErrTorrentInvalidContent, label)
	}

	codeStr := normalizeMTorrentRespCode(parsed.Code)
	safeMsg := truncateSafeMessage(redactSensitiveText(parsed.Message, key), 120)
	if codeStr != "" && codeStr != "0" {
		if codeStr == "401" || codeStr == "403" {
			if safeMsg != "" {
				return "", fmt.Errorf("%w (%s, 业务码 %s: %s)", ErrMTorrentAuthFailed, label, codeStr, safeMsg)
			}
			return "", fmt.Errorf("%w (%s, 业务码 %s)", ErrMTorrentAuthFailed, label, codeStr)
		}
		if safeMsg != "" {
			return "", fmt.Errorf("%s 换取种子下载链接失败（业务码 %s: %s）", label, codeStr, safeMsg)
		}
		return "", fmt.Errorf("%s 换取种子下载链接失败（业务码 %s）", label, codeStr)
	}

	dlURL := extractMTorrentDlURL(parsed.Data)
	if dlURL == "" {
		if safeMsg != "" {
			return "", fmt.Errorf("%s 换取种子下载链接失败：未返回有效下载地址（%s）", label, safeMsg)
		}
		return "", fmt.Errorf("%s 换取种子下载链接失败：未返回有效下载地址", label)
	}
	if strings.HasPrefix(strings.ToLower(dlURL), "magnet:") {
		return dlURL, nil
	}
	du, err := url.Parse(dlURL)
	if err != nil || du == nil || du.Host == "" {
		return "", fmt.Errorf("%s 换取到的下载链接格式无效", label)
	}
	dlScheme := strings.ToLower(strings.TrimSpace(du.Scheme))
	if dlScheme != "http" && dlScheme != "https" {
		return "", fmt.Errorf("%s 换取到的下载链接协议不受支持", label)
	}
	if scheme == "https" && dlScheme == "http" {
		return "", fmt.Errorf("%w (%s 换票下载链接禁止从 HTTPS 降级为 HTTP)", ErrTorrentRedirectBlocked, label)
	}
	return dlURL, nil
}

func isLoopbackOrRestrictedLiteralHost(ctx context.Context, rawHost string) bool {
	lowHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rawHost), "."))
	if lowHost == "" || lowHost == "localhost" || strings.HasSuffix(lowHost, ".localhost") ||
		strings.HasSuffix(lowHost, ".local") || strings.HasSuffix(lowHost, ".internal") {
		return true
	}
	if ip := net.ParseIP(lowHost); ip != nil {
		return domain.IsBlockedExternalIP(ctx, ip)
	}
	return domain.IsNonCanonicalNumericIPv4Host(lowHost)
}

func hasExplicitProxyOrCustomTransport(baseClient *http.Client) (usesProxy bool, customRT bool) {
	if baseClient == nil || baseClient.Transport == nil {
		return false, false
	}
	tr, ok := baseClient.Transport.(*http.Transport)
	if !ok {
		return false, true
	}
	return tr.Proxy != nil, false
}

func validateTorrentHostSSRF(ctx context.Context, rawHost string, baseClient *http.Client) error {
	lowHost := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rawHost), "."))
	if lowHost == "" {
		return fmt.Errorf("%w: 重定向目标缺少有效主机名", ErrTorrentRedirectBlocked)
	}
	if lowHost == "localhost" || strings.HasSuffix(lowHost, ".localhost") ||
		strings.HasSuffix(lowHost, ".local") || strings.HasSuffix(lowHost, ".internal") {
		return fmt.Errorf("%w: 拒绝访问本地或内网保留主机名", ErrTorrentRedirectBlocked)
	}
	if ip := net.ParseIP(lowHost); ip != nil {
		if domain.IsBlockedExternalIP(ctx, ip) {
			return fmt.Errorf("%w: 拒绝访问回环或内网受限地址", ErrTorrentRedirectBlocked)
		}
		return nil
	}
	if domain.IsNonCanonicalNumericIPv4Host(lowHost) {
		return fmt.Errorf("%w: 拒绝访问非规范数字 IPv4 地址", ErrTorrentRedirectBlocked)
	}
	usesProxy, customRT := hasExplicitProxyOrCustomTransport(baseClient)
	if customRT {
		return nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, lowHost)
	if err != nil {
		if usesProxy {
			return nil
		}
		return fmt.Errorf("%w: 目标域名解析失败", ErrTorrentRedirectBlocked)
	}
	for _, item := range ips {
		if domain.IsBlockedExternalIP(ctx, item.IP) {
			return fmt.Errorf("%w: 重定向目标域名解析包含受限地址", ErrTorrentRedirectBlocked)
		}
	}
	return nil
}

func validateTorrentRedirectURL(ctx context.Context, target *url.URL, via []*http.Request, baseClient *http.Client) error {
	if target == nil {
		return fmt.Errorf("%w: 重定向目标为空", ErrTorrentRedirectBlocked)
	}
	scheme := strings.ToLower(strings.TrimSpace(target.Scheme))
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: 不支持的重定向协议 %q", ErrTorrentRedirectBlocked, scheme)
	}
	for _, prev := range via {
		if prev != nil && prev.URL != nil && strings.EqualFold(prev.URL.Scheme, "https") && scheme != "https" {
			return fmt.Errorf("%w: 禁止从 HTTPS 降级重定向至 HTTP", ErrTorrentRedirectBlocked)
		}
	}
	return validateTorrentHostSSRF(ctx, target.Hostname(), baseClient)
}

func cloneHTTPClientWithRedirect(base *http.Client, fallbackTimeout time.Duration, checkRedirect func(req *http.Request, via []*http.Request) error) *http.Client {
	cli := &http.Client{
		Timeout:       fallbackTimeout,
		CheckRedirect: checkRedirect,
	}
	if base != nil {
		cli.Transport = base.Transport
		if base.Timeout > 0 {
			cli.Timeout = base.Timeout
		}
	}
	return cli
}

func normalizeMTorrentRespCode(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", v))
	}
}

func extractMTorrentDlURL(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var direct string
	if err := json.Unmarshal(trimmed, &direct); err == nil {
		return strings.TrimSpace(direct)
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err == nil && obj != nil {
		return strings.TrimSpace(jsonStr(obj, "url", "dlUrl", "dl_url", "downloadUrl", "download_url"))
	}
	return ""
}

func redactSensitiveText(text string, secrets ...string) string {
	s := strings.TrimSpace(text)
	if s == "" {
		return ""
	}
	for _, sec := range secrets {
		sec = strings.TrimSpace(sec)
		if sec != "" {
			s = strings.ReplaceAll(s, sec, "***")
		}
	}
	s = reSensitiveQueryKV.ReplaceAllString(s, "$1***")
	s = reSensitiveHeaderLine.ReplaceAllString(s, "$1: ***")
	return s
}

func truncateSafeMessage(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(s, "\r", " "), "\n", " "))
	if maxRunes <= 0 {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}
