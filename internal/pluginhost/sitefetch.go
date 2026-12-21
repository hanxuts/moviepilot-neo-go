package pluginhost

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	defaultSiteFetchUA      = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	defaultSiteFetchTimeout = 18 * time.Second
	maxSiteFetchTimeout     = 30 * time.Second
	maxSiteFetchBodyBytes   = 8 << 20 // 8 MiB
)

// siteFetchAllowLoopbackForTest 仅用于包内单元测试连接 httptest.NewServer，生产路径始终为 false。
var siteFetchAllowLoopbackForTest bool

type siteFetchError struct {
	status int
	msg    string
}

func (e *siteFetchError) Error() string {
	return e.msg
}

func executeSiteFetch(ctx context.Context, provider SiteProfileProvider, req pluginsdk.SiteFetchRequest) (*pluginsdk.SiteFetchResponse, error) {
	if provider == nil {
		return nil, &siteFetchError{status: http.StatusServiceUnavailable, msg: "站点代发网关未配置"}
	}
	if req.SiteID <= 0 {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: "site_id 必须为正整数"}
	}

	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	if method != http.MethodGet && method != http.MethodPost {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: fmt.Sprintf("仅支持 GET/POST 方法，拒绝 %s", method)}
	}

	targetMode := strings.ToLower(strings.TrimSpace(req.Target))
	if targetMode == "" {
		targetMode = pluginsdk.SiteFetchTargetWeb
	}
	if targetMode != pluginsdk.SiteFetchTargetWeb && targetMode != pluginsdk.SiteFetchTargetAPI {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: fmt.Sprintf("仅支持 web/api 目标通道，拒绝 %q", req.Target)}
	}

	profile, err := provider.GetSiteFetchProfile(ctx, req.SiteID)
	if err != nil {
		return nil, &siteFetchError{status: http.StatusInternalServerError, msg: fmt.Sprintf("查询站点配置失败: %v", err)}
	}
	if profile == nil {
		return nil, &siteFetchError{status: http.StatusNotFound, msg: fmt.Sprintf("站点 %d 不存在", req.SiteID)}
	}

	var apiAuthHeader, apiAuthValue string
	if targetMode == pluginsdk.SiteFetchTargetAPI {
		var ok bool
		apiAuthHeader, apiAuthValue, ok = resolveSiteAPIAuth(profile)
		if !ok {
			return nil, &siteFetchError{status: http.StatusBadRequest, msg: "站点未配置 API Key，请在站点设置中填写"}
		}
	}

	baseParsed, targetParsed, apiPathPrefix, err := resolveAndValidateSiteURL(ctx, profile, targetMode, req.URL)
	if err != nil {
		return nil, err
	}

	timeout := time.Duration(req.TimeoutSeconds) * time.Second
	if timeout <= 0 && profile.Timeout > 0 {
		timeout = time.Duration(profile.Timeout) * time.Second
	}
	if timeout <= 0 {
		timeout = defaultSiteFetchTimeout
	}
	if timeout > maxSiteFetchTimeout {
		timeout = maxSiteFetchTimeout
	}

	ua := strings.TrimSpace(profile.UA)
	if ua == "" {
		ua = defaultSiteFetchUA
	}

	cookie := strings.TrimSpace(profile.Cookie)

	checkRedirect := func(r *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("超过最大允许重定向次数 (5)")
		}
		if err := validateSameSiteTarget(baseParsed, r.URL); err != nil {
			return err
		}
		if targetMode == pluginsdk.SiteFetchTargetAPI {
			if err := rejectSuspiciousAPIPath(r.URL.EscapedPath(), r.URL); err != nil {
				return err
			}
			if apiPathPrefix != "" {
				if err := validateAPIPathPrefix(apiPathPrefix, r.URL); err != nil {
					return err
				}
			}
		}
		if !siteFetchAllowLoopbackForTest {
			if err := validateExternalFetchURL(r.Context(), r.URL.String()); err != nil {
				return err
			}
		}
		r.Header.Set("User-Agent", ua)
		if targetMode == pluginsdk.SiteFetchTargetAPI {
			r.Header.Del("Cookie")
			r.Header.Del("Authorization")
			r.Header.Del("X-API-Key")
			r.Header.Set(apiAuthHeader, apiAuthValue)
		} else {
			r.Header.Del("X-API-Key")
			if cookie != "" {
				r.Header.Set("Cookie", cookie)
			} else {
				r.Header.Del("Cookie")
			}
		}
		return nil
	}

	cli, closeIdle := buildSiteFetchHTTPClient(timeout, profile, checkRedirect)
	if closeIdle != nil {
		defer closeIdle()
	}

	var bodyReader io.Reader
	if method == http.MethodPost && req.Body != "" {
		bodyReader = strings.NewReader(req.Body)
	}
	hreq, err := http.NewRequestWithContext(ctx, method, targetParsed.String(), bodyReader)
	if err != nil {
		return nil, &siteFetchError{status: http.StatusBadRequest, msg: sanitizeSiteFetchErrMsg(err.Error(), profile)}
	}

	// 严格过滤自定义请求头：API 通道仅允许白名单非敏感头，Web 通道屏蔽凭据、逐跳与路径/方法覆写头
	for k, v := range req.Headers {
		tk := strings.TrimSpace(k)
		kl := strings.ToLower(tk)
		if tk == "" {
			continue
		}
		if targetMode == pluginsdk.SiteFetchTargetAPI {
			if !isAllowedAPISiteFetchHeader(kl) {
				continue
			}
		} else if isBlockedWebSiteFetchHeader(kl) {
			continue
		}
		hreq.Header.Set(tk, v)
	}
	hreq.Header.Set("User-Agent", ua)
	if targetMode == pluginsdk.SiteFetchTargetAPI {
		if hreq.Header.Get("Accept") == "" {
			hreq.Header.Set("Accept", "application/json")
		}
		hreq.Header.Del("Cookie")
		hreq.Header.Del("Authorization")
		hreq.Header.Del("X-API-Key")
		hreq.Header.Set(apiAuthHeader, apiAuthValue)
	} else if cookie != "" {
		hreq.Header.Set("Cookie", cookie)
	}

	resp, err := cli.Do(hreq)
	if err != nil {
		status := http.StatusBadGateway
		if isSameSiteOrSSRFError(err) {
			status = http.StatusForbidden
		}
		return nil, &siteFetchError{status: status, msg: sanitizeSiteFetchErrMsg(err.Error(), profile)}
	}
	defer resp.Body.Close()

	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxSiteFetchBodyBytes+1))
	if rerr != nil {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: sanitizeSiteFetchErrMsg(fmt.Sprintf("读取站点响应失败: %v", rerr), profile)}
	}
	if len(raw) > maxSiteFetchBodyBytes {
		return nil, &siteFetchError{status: http.StatusBadGateway, msg: fmt.Sprintf("站点响应体超过最大限制 (%d MiB)", maxSiteFetchBodyBytes>>20)}
	}

	// 严格响应头白名单投影：剥离 Set-Cookie / Set-Cookie2 等敏感响应头
	outHeaders := make(map[string]string)
	for _, k := range []string{"Content-Type", "Content-Length", "ETag", "Last-Modified", "Retry-After", "Cache-Control"} {
		if v := resp.Header.Get(k); v != "" {
			outHeaders[k] = v
		}
	}

	finalURL := ""
	if resp.Request != nil && resp.Request.URL != nil {
		u := *resp.Request.URL
		u.User = nil
		u.RawQuery = ""
		u.Fragment = ""
		finalURL = u.String()
	}

	return &pluginsdk.SiteFetchResponse{
		StatusCode:  resp.StatusCode,
		FinalURL:    finalURL,
		ContentType: resp.Header.Get("Content-Type"),
		Headers:     outHeaders,
		Body:        string(raw),
	}, nil
}

func isAllowedAPISiteFetchHeader(kl string) bool {
	switch kl {
	case "accept", "accept-language", "content-type", "if-none-match", "if-modified-since", "x-requested-with":
		return true
	default:
		return false
	}
}

func isBlockedWebSiteFetchHeader(kl string) bool {
	switch kl {
	case "host", "content-length", "cookie", "cookie2", "user-agent",
		"authorization", "proxy-authorization", "x-api-key",
		"connection", "proxy-connection", "keep-alive", "transfer-encoding", "te", "trailer", "upgrade",
		"x-original-url", "x-rewrite-url", "x-forwarded-host", "x-forwarded-for", "x-forwarded-proto", "x-forwarded-prefix", "forwarded",
		"x-http-method-override", "x-method-override", "x-http-method":
		return true
	}
	return strings.HasPrefix(kl, "x-mp-")
}

func resolveSiteAPIAuth(profile *SiteFetchProfile) (headerName string, headerValue string, ok bool) {
	if profile == nil {
		return "", "", false
	}
	apiKey := strings.TrimSpace(profile.APIKey)
	token := strings.TrimSpace(profile.Token)
	switch strings.ToLower(strings.TrimSpace(profile.Schema)) {
	case "sunnypt":
		// SunnyPT API 严格要求仅使用站点设置的 API Key 通过 X-API-Key 传输，不得混用 JWT/Token 或发送 Authorization。
		if apiKey == "" {
			return "", "", false
		}
		return "X-API-Key", apiKey, true
	case "mtorrent", "hddolby":
		val := apiKey
		if val == "" {
			val = token
		}
		if val == "" {
			return "", "", false
		}
		return "x-api-key", val, true
	case "piggo", "unit3d":
		val := apiKey
		if val == "" {
			val = token
		}
		if val == "" {
			return "", "", false
		}
		return "Authorization", "Bearer " + val, true
	case "rousipro", "hdarea", "fluxtorrent", "colapt":
		val := token
		if val == "" {
			val = apiKey
		}
		if val == "" {
			return "", "", false
		}
		return "Authorization", "Bearer " + val, true
	case "gazelle":
		val := apiKey
		if val == "" {
			val = token
		}
		if val == "" {
			return "", "", false
		}
		return "Authorization", val, true
	default:
		// 仅允许显式声明的 API 协议架构，未知或纯网页站点 Fail-Closed 拒绝
		return "", "", false
	}
}

func resolveAndValidateSiteURL(ctx context.Context, profile *SiteFetchProfile, targetMode string, rawTarget string) (baseParsed *url.URL, targetParsed *url.URL, apiPathPrefix string, err error) {
	baseRaw := ""
	if targetMode == pluginsdk.SiteFetchTargetAPI {
		baseRaw = strings.TrimSpace(profile.APIURL)
		if baseRaw == "" {
			return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: "同域校验拦截：该站点未配置可信 API 基址，禁止使用 api 通道"}
		}
	} else {
		baseRaw = strings.TrimSpace(profile.URL)
		if baseRaw == "" && strings.TrimSpace(profile.Domain) != "" {
			dom := strings.TrimSpace(profile.Domain)
			if strings.Contains(dom, "://") {
				baseRaw = dom
			} else {
				baseRaw = "https://" + dom
			}
		}
	}
	if baseRaw == "" {
		return nil, nil, "", &siteFetchError{status: http.StatusBadRequest, msg: "站点未配置有效地址"}
	}

	baseParsed, err = url.Parse(baseRaw)
	if err != nil || baseParsed.Hostname() == "" {
		return nil, nil, "", &siteFetchError{status: http.StatusBadRequest, msg: "站点主地址配置无效"}
	}
	baseScheme := strings.ToLower(strings.TrimSpace(baseParsed.Scheme))
	if baseScheme != "http" && baseScheme != "https" {
		return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: fmt.Sprintf("站点主地址协议不受支持: %q", baseParsed.Scheme)}
	}
	if targetMode == pluginsdk.SiteFetchTargetAPI && !siteFetchAllowLoopbackForTest && baseScheme != "https" {
		return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: "同域校验拦截：API 通道仅允许使用 HTTPS 协议"}
	}
	if baseParsed.User != nil {
		return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: "禁止站点 URL 内嵌用户名/密码凭据"}
	}

	if targetMode == pluginsdk.SiteFetchTargetAPI {
		apiPathPrefix = normalizeAPIPathPrefix(baseParsed.Path)
	}

	trimmedTarget := strings.TrimSpace(rawTarget)
	if trimmedTarget == "" {
		cp := *baseParsed
		targetParsed = &cp
	} else {
		parsed, perr := url.Parse(trimmedTarget)
		if perr != nil {
			return nil, nil, "", &siteFetchError{status: http.StatusBadRequest, msg: fmt.Sprintf("无效目标 URL: %v", perr)}
		}
		if parsed.Scheme == "" {
			if parsed.Host != "" || parsed.User != nil || strings.HasPrefix(trimmedTarget, "//") {
				return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: "禁止使用协议相对 URL 跨站访问"}
			}
			if targetMode == pluginsdk.SiteFetchTargetAPI {
				if err := rejectSuspiciousAPIPath(trimmedTarget, parsed); err != nil {
					return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: err.Error()}
				}
				if apiPathPrefix != "" {
					relPath := parsed.Path
					if relPath != "" && !strings.HasPrefix(relPath, "/") {
						relPath = "/" + relPath
					}
					joinedPath := apiPathPrefix
					if relPath != "" && relPath != "/" {
						if relPath == apiPathPrefix || strings.HasPrefix(relPath, apiPathPrefix+"/") {
							joinedPath = relPath
						} else {
							joinedPath = apiPathPrefix + "/" + strings.TrimLeft(relPath, "/")
						}
					}
					cp := *baseParsed
					cp.Path = joinedPath
					cp.RawPath = ""
					cp.RawQuery = parsed.RawQuery
					cp.Fragment = ""
					targetParsed = &cp
				} else {
					targetParsed = baseParsed.ResolveReference(parsed)
				}
			} else {
				targetParsed = baseParsed.ResolveReference(parsed)
			}
		} else {
			if targetMode == pluginsdk.SiteFetchTargetAPI {
				if err := rejectSuspiciousAPIPath(parsed.EscapedPath(), parsed); err != nil {
					return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: err.Error()}
				}
			}
			targetParsed = parsed
		}
	}

	if err := validateSameSiteTarget(baseParsed, targetParsed); err != nil {
		return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: err.Error()}
	}
	if targetMode == pluginsdk.SiteFetchTargetAPI {
		if err := rejectSuspiciousAPIPath(targetParsed.EscapedPath(), targetParsed); err != nil {
			return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: err.Error()}
		}
		if apiPathPrefix != "" {
			if err := validateAPIPathPrefix(apiPathPrefix, targetParsed); err != nil {
				return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: err.Error()}
			}
			targetParsed.Path = path.Clean("/" + targetParsed.Path)
			targetParsed.RawPath = ""
		}
	}
	if !siteFetchAllowLoopbackForTest {
		if err := validateExternalFetchURL(ctx, targetParsed.String()); err != nil {
			return nil, nil, "", &siteFetchError{status: http.StatusForbidden, msg: err.Error()}
		}
	}
	return baseParsed, targetParsed, apiPathPrefix, nil
}

func normalizeAPIPathPrefix(rawPath string) string {
	p := strings.TrimSpace(rawPath)
	if p == "" || p == "/" {
		return ""
	}
	cleaned := path.Clean("/" + p)
	if cleaned == "/" || cleaned == "." {
		return ""
	}
	return strings.TrimRight(cleaned, "/")
}

func rejectSuspiciousAPIPath(rawTarget string, parsed *url.URL) error {
	rawPathPart := rawTarget
	if idx := strings.IndexAny(rawPathPart, "?#"); idx >= 0 {
		rawPathPart = rawPathPart[:idx]
	}
	rawLower := strings.ToLower(rawPathPart)
	if strings.Contains(rawLower, "\\") ||
		strings.Contains(rawLower, ";") ||
		strings.Contains(rawLower, "//") ||
		strings.Contains(rawLower, "%2f") ||
		strings.Contains(rawLower, "%5c") ||
		strings.Contains(rawLower, "%2e") ||
		strings.Contains(rawLower, "%3b") ||
		strings.Contains(rawLower, "%25") ||
		strings.Contains(rawLower, "%00") {
		return errors.New("同域校验拦截：API 路径包含禁止的编码、矩阵参数或穿越字符")
	}
	if parsed != nil {
		if strings.Contains(parsed.Path, "//") || strings.Contains(parsed.Path, ";") || strings.Contains(parsed.Path, "\\") {
			return errors.New("同域校验拦截：API 路径包含禁止的分隔或穿越字符")
		}
		for _, seg := range strings.Split(parsed.Path, "/") {
			if seg == "." || seg == ".." {
				return errors.New("同域校验拦截：禁止 API 路径穿越")
			}
		}
	}
	return nil
}

func validateAPIPathPrefix(apiPathPrefix string, targetParsed *url.URL) error {
	if apiPathPrefix == "" {
		return nil
	}
	if targetParsed == nil {
		return errors.New("同域校验拦截：API 目标路径不能为空")
	}
	if err := rejectSuspiciousAPIPath(targetParsed.EscapedPath(), targetParsed); err != nil {
		return err
	}
	cleaned := path.Clean("/" + targetParsed.Path)
	if cleaned != apiPathPrefix && !strings.HasPrefix(cleaned, apiPathPrefix+"/") {
		return fmt.Errorf("同域校验拦截：目标路径 %q 超出站点 API 前缀 %q 边界", cleaned, apiPathPrefix)
	}
	return nil
}

func validateSameSiteTarget(baseParsed, targetParsed *url.URL) error {
	if targetParsed == nil {
		return errors.New("目标 URL 不能为空")
	}
	scheme := strings.ToLower(strings.TrimSpace(targetParsed.Scheme))
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("仅允许 http/https 协议，拒绝 %q", targetParsed.Scheme)
	}
	if targetParsed.User != nil {
		return errors.New("禁止 URL 内嵌用户名/密码凭据")
	}
	baseScheme := strings.ToLower(strings.TrimSpace(baseParsed.Scheme))
	if baseScheme == "https" && scheme != "https" {
		return errors.New("同域校验拦截：禁止从 HTTPS 站点降级为明文 HTTP")
	}
	baseHost := normalizeSiteHost(baseParsed.Hostname())
	targetHost := normalizeSiteHost(targetParsed.Hostname())
	if baseHost == "" || targetHost == "" || baseHost != targetHost {
		return fmt.Errorf("同域校验拦截：目标域名 %q 与站点配置域名 %q 不一致", targetHost, baseHost)
	}
	if effectivePort(baseParsed) != effectivePort(targetParsed) {
		return fmt.Errorf("同域校验拦截：目标端口与站点配置端口不一致")
	}
	return nil
}

func normalizeSiteHost(host string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

func buildSiteFetchHTTPClient(timeout time.Duration, profile *SiteFetchProfile, checkRedirect func(*http.Request, []*http.Request) error) (*http.Client, func()) {
	if profile.Proxy && strings.TrimSpace(profile.ProxyURL) != "" {
		rawProxy := strings.TrimSpace(profile.ProxyURL)
		if !strings.Contains(rawProxy, "://") {
			rawProxy = "http://" + rawProxy
		}
		if pu, err := url.Parse(rawProxy); err == nil && pu.Host != "" {
			tr := &http.Transport{
				Proxy:                 http.ProxyURL(pu),
				ForceAttemptHTTP2:     true,
				MaxIdleConns:          10,
				IdleConnTimeout:       30 * time.Second,
				TLSHandshakeTimeout:   10 * time.Second,
				ResponseHeaderTimeout: timeout,
			}
			return &http.Client{
				Transport:     tr,
				Timeout:       timeout,
				CheckRedirect: checkRedirect,
			}, tr.CloseIdleConnections
		}
	}

	if siteFetchAllowLoopbackForTest {
		tr := &http.Transport{
			Proxy:                 nil,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: timeout,
		}
		return &http.Client{
			Transport:     tr,
			Timeout:       timeout,
			CheckRedirect: checkRedirect,
		}, tr.CloseIdleConnections
	}

	cli := newSSRFSafeHTTPClient(timeout)
	cli.CheckRedirect = checkRedirect
	var closeIdle func()
	if tr, ok := cli.Transport.(*http.Transport); ok && tr != nil {
		closeIdle = tr.CloseIdleConnections
	}
	return cli, closeIdle
}

func isSameSiteOrSSRFError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "同域校验拦截") ||
		strings.Contains(msg, "仅允许 http/https 协议") ||
		strings.Contains(msg, "SSRF") ||
		strings.Contains(msg, "禁止") ||
		strings.Contains(msg, "拦截跨站")
}

func sanitizeSiteFetchErrMsg(msg string, profile *SiteFetchProfile) string {
	out := msg
	if profile != nil {
		for _, secret := range []string{
			profile.Cookie, strings.TrimSpace(profile.Cookie),
			profile.APIKey, strings.TrimSpace(profile.APIKey),
			profile.Token, strings.TrimSpace(profile.Token),
		} {
			if secret != "" && strings.Contains(out, secret) {
				out = strings.ReplaceAll(out, secret, "[REDACTED]")
			}
		}
		if profile.ProxyURL != "" {
			if strings.Contains(out, profile.ProxyURL) {
				out = strings.ReplaceAll(out, profile.ProxyURL, "[REDACTED_PROXY]")
			}
			if trimmedProxy := strings.TrimSpace(profile.ProxyURL); trimmedProxy != "" && strings.Contains(out, trimmedProxy) {
				out = strings.ReplaceAll(out, trimmedProxy, "[REDACTED_PROXY]")
			}
		}
	}
	return out
}
