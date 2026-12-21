package pluginhost

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	// DefaultProxySignTTL 是短时代理签名 URL 的默认有效期（60 秒）。
	DefaultProxySignTTL = 60 * time.Second
	maxProxySignTTL     = 300 * time.Second
	// DefaultAssetSignTTL 是沙箱 iframe 静态资产作用域令牌的默认有效期（12 小时）。
	DefaultAssetSignTTL = 12 * time.Hour
	maxAssetSignTTL     = 24 * time.Hour
)

// ProxyActor 表示发起插件透明代理调用的已认证操作者身份（由 L4 API 鉴权层填充）。
type ProxyActor struct {
	Username    string `json:"username"`
	Role        string `json:"role"` // admin | user
	IsSuperuser bool   `json:"is_superuser"`
	TraceID     string `json:"trace_id,omitempty"`
}

// ProxySignResult 是 POST /api/v1/plugin/proxy-sign 的标准返回，供浏览器 <img> 与下载链接使用。
type ProxySignResult struct {
	Sig       string `json:"sig"`
	URL       string `json:"url"`
	ExpiresAt int64  `json:"expires_at"`
}

type proxySignClaims struct {
	PluginID  string `json:"p"`
	Path      string `json:"path"`
	QueryHash string `json:"qh"`
	Method    string `json:"m"`
	Actor     string `json:"a"`
	Role      string `json:"r"`
	Super     bool   `json:"s,omitempty"`
	Exp       int64  `json:"exp"`
}

func splitProxyPathAndQuery(rest string) (pathPart string, rawQuery string) {
	if idx := strings.IndexByte(rest, '?'); idx >= 0 {
		return rest[:idx], rest[idx+1:]
	}
	return rest, ""
}

// canonicalizeProxyQuery 规范化插件代理查询参数（剔除 sig，校验百分号编码，按键名与多值稳定排序）。
func canonicalizeProxyQuery(rawQuery string) (string, error) {
	rawQuery = strings.TrimSpace(rawQuery)
	if rawQuery == "" {
		return "", nil
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", fmt.Errorf("代理查询参数格式无效: %w", err)
	}
	vals.Del("sig")
	for k := range vals {
		sort.Strings(vals[k])
	}
	return vals.Encode(), nil
}

func hashCanonicalProxyQuery(canonicalQuery string) string {
	sum := sha256.Sum256([]byte(canonicalQuery))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func normalizeProxySignMethod(method string) string {
	m := strings.ToUpper(strings.TrimSpace(method))
	if m == http.MethodHead {
		// HEAD 与 GET 同属只读安全方法，兼容浏览器/下载器探测只读签名资源
		return http.MethodGet
	}
	return m
}

type assetSignClaims struct {
	PluginID string `json:"p"`
	Purpose  string `json:"purpose"`
	Exp      int64  `json:"exp"`
}

// normalizeProxyRestPath 校验并规范化透明代理子路径（禁止 ".." 路径穿越与空字节）。
func normalizeProxyRestPath(rest string) (string, error) {
	if strings.ContainsRune(rest, 0) || strings.Contains(rest, "\\") {
		return "", errors.New("代理路径包含非法字符")
	}
	for _, seg := range strings.Split(rest, "/") {
		if seg == ".." {
			return "", errors.New("代理路径禁止包含路径穿越段 '..'")
		}
	}
	cleaned := path.Clean("/" + strings.TrimSpace(rest))
	if strings.Contains(cleaned, "..") {
		return "", errors.New("代理路径不安全")
	}
	return cleaned, nil
}

// ResolveProxyMinRole 查询插件透明代理某路径前缀要求的最低角色（"admin" 或 "user"）。
// 若插件未启用 http_proxy，返回 enabled=false；未命中任何 route 前缀时默认返回 "admin"。
func (m *Manager) ResolveProxyMinRole(pluginID, restPath string) (minRole string, enabled bool, err error) {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return "admin", false, fmt.Errorf("未找到插件: %s", pluginID)
	}
	pathPart, _ := splitProxyPathAndQuery(restPath)
	normPath, pErr := normalizeProxyRestPath(pathPart)
	if pErr != nil {
		return "admin", false, pErr
	}
	manifest := mp.getManifest()
	if !manifest.HTTPProxy.Enabled {
		return "admin", false, nil
	}
	// 最长前缀匹配
	bestLen := -1
	role := "admin"
	for _, rt := range manifest.HTTPProxy.Routes {
		pref := path.Clean("/" + strings.TrimSpace(rt.Prefix))
		matched := normPath == pref ||
			pref == "/" ||
			strings.HasPrefix(normPath, strings.TrimRight(pref, "/")+"/")
		if matched && len(pref) > bestLen {
			bestLen = len(pref)
			if strings.EqualFold(rt.MinRole, "user") {
				role = "user"
			} else {
				role = "admin"
			}
		}
	}
	return role, true, nil
}

// SignProxyURL 为浏览器 <img>、下载链接等无法携带 Authorization 头的场景签发绑定 plugin+path+TTL 的短时签名令牌。
func (m *Manager) SignProxyURL(pluginID, restPath string, actor ProxyActor, ttl time.Duration) (ProxySignResult, error) {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return ProxySignResult{}, fmt.Errorf("未找到插件: %s", pluginID)
	}
	manifest := mp.getManifest()
	if !manifest.HTTPProxy.Enabled {
		return ProxySignResult{}, fmt.Errorf("插件 %s 未启用 HTTP 透明代理", manifest.ID)
	}
	pathPart, rawQuery := splitProxyPathAndQuery(restPath)
	normPath, err := normalizeProxyRestPath(pathPart)
	if err != nil {
		return ProxySignResult{}, err
	}
	canonicalQuery, err := canonicalizeProxyQuery(rawQuery)
	if err != nil {
		return ProxySignResult{}, err
	}
	queryHash := hashCanonicalProxyQuery(canonicalQuery)
	if ttl <= 0 {
		ttl = DefaultProxySignTTL
	}
	if ttl > maxProxySignTTL {
		ttl = maxProxySignTTL
	}
	role := strings.ToLower(strings.TrimSpace(actor.Role))
	if role != "user" && role != "admin" {
		if actor.IsSuperuser {
			role = "admin"
		} else {
			role = "user"
		}
	}
	exp := time.Now().Add(ttl).Unix()
	signedMethod := http.MethodGet
	claims := proxySignClaims{
		PluginID:  manifest.ID,
		Path:      normPath,
		QueryHash: queryHash,
		Method:    signedMethod,
		Actor:     actor.Username,
		Role:      role,
		Super:     actor.IsSuperuser,
		Exp:       exp,
	}
	payloadRaw, err := json.Marshal(claims)
	if err != nil {
		return ProxySignResult{}, err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadRaw)
	mac := computeProxyHMAC(m.proxySignKey, signedMethod+":"+payloadB64+":"+queryHash)
	sig := payloadB64 + "." + mac

	relTrimmed := strings.TrimPrefix(normPath, "/")
	var signedURL string
	if canonicalQuery != "" {
		signedURL = fmt.Sprintf("/api/v1/plugin/proxy/%s/%s?%s&sig=%s", url.PathEscape(manifest.ID), relTrimmed, canonicalQuery, url.QueryEscape(sig))
	} else {
		signedURL = fmt.Sprintf("/api/v1/plugin/proxy/%s/%s?sig=%s", url.PathEscape(manifest.ID), relTrimmed, url.QueryEscape(sig))
	}
	return ProxySignResult{
		Sig:       sig,
		URL:       signedURL,
		ExpiresAt: exp,
	}, nil
}

// VerifyProxySignature 校验 ?sig= 短时令牌是否合法、未过期且精确匹配 HTTP Method、pluginID、restPath 与其内嵌查询参数。
func (m *Manager) VerifyProxySignature(method, pluginID, restPath, sig string) (ProxyActor, bool) {
	pathPart, rawQuery := splitProxyPathAndQuery(restPath)
	return m.VerifyProxySignatureWithQuery(method, pluginID, pathPart, rawQuery, sig)
}

// VerifyProxySignatureWithQuery 校验 ?sig= 短时令牌是否合法、未过期且精确匹配 HTTP Method、pluginID、restPath 与规范化业务查询参数（排除 sig）。
func (m *Manager) VerifyProxySignatureWithQuery(method, pluginID, restPath, rawQuery, sig string) (ProxyActor, bool) {
	sig = strings.TrimSpace(sig)
	if sig == "" {
		return ProxyActor{}, false
	}
	reqMethod := normalizeProxySignMethod(method)
	if reqMethod != http.MethodGet {
		return ProxyActor{}, false
	}
	pathPart, embeddedQuery := splitProxyPathAndQuery(restPath)
	effectiveQuery := rawQuery
	if embeddedQuery != "" {
		if strings.TrimSpace(rawQuery) == "" {
			effectiveQuery = embeddedQuery
		} else {
			cEmb, err1 := canonicalizeProxyQuery(embeddedQuery)
			cRaw, err2 := canonicalizeProxyQuery(rawQuery)
			if err1 != nil || err2 != nil || cEmb != cRaw {
				return ProxyActor{}, false
			}
		}
	}
	if trimmed := strings.TrimSpace(effectiveQuery); trimmed != "" {
		rawVals, pErr := url.ParseQuery(trimmed)
		if pErr != nil {
			return ProxyActor{}, false
		}
		if len(rawVals["sig"]) > 1 {
			return ProxyActor{}, false
		}
	}
	canonicalQuery, err := canonicalizeProxyQuery(effectiveQuery)
	if err != nil {
		return ProxyActor{}, false
	}
	actualQueryHash := hashCanonicalProxyQuery(canonicalQuery)

	parts := strings.Split(sig, ".")
	if len(parts) != 2 {
		return ProxyActor{}, false
	}
	expectedMAC := computeProxyHMAC(m.proxySignKey, reqMethod+":"+parts[0]+":"+actualQueryHash)
	if !hmac.Equal([]byte(expectedMAC), []byte(parts[1])) {
		return ProxyActor{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return ProxyActor{}, false
	}
	var claims proxySignClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return ProxyActor{}, false
	}
	if time.Now().Unix() > claims.Exp {
		return ProxyActor{}, false
	}
	if normalizeProxySignMethod(claims.Method) != reqMethod {
		return ProxyActor{}, false
	}
	if claims.QueryHash == "" || !hmac.Equal([]byte(claims.QueryHash), []byte(actualQueryHash)) {
		return ProxyActor{}, false
	}
	mp := m.findPlugin(pluginID)
	canonicalID := strings.TrimSpace(pluginID)
	if mp != nil {
		canonicalID = mp.getManifest().ID
	}
	if claims.PluginID != canonicalID {
		return ProxyActor{}, false
	}
	normPath, err := normalizeProxyRestPath(pathPart)
	if err != nil || claims.Path != normPath {
		return ProxyActor{}, false
	}
	return ProxyActor{
		Username:    claims.Actor,
		Role:        claims.Role,
		IsSuperuser: claims.Super,
	}, true
}

// SignAssetToken 为无 allow-same-origin 沙箱 iframe 签发绑定单插件只读静态资产的短时 HMAC 令牌。
func (m *Manager) SignAssetToken(pluginID string, ttl time.Duration) (string, error) {
	if m == nil {
		return "", errors.New("插件宿主未启用")
	}
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return "", fmt.Errorf("未找到插件: %s", pluginID)
	}
	if !m.hasUIESMAccess(mp) {
		return "", fmt.Errorf("插件 %s 未声明或未获授权 %s 权限，拒绝签发前端资产令牌", mp.getManifest().ID, pluginsdk.PermUIESM)
	}
	if ttl <= 0 {
		ttl = DefaultAssetSignTTL
	}
	if ttl > maxAssetSignTTL {
		ttl = maxAssetSignTTL
	}
	claims := assetSignClaims{
		PluginID: mp.getManifest().ID,
		Purpose:  "asset",
		Exp:      time.Now().Add(ttl).Unix(),
	}
	payloadRaw, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadRaw)
	// 使用域分离前缀 "asset:"，确保资产令牌与透明代理令牌不可互用
	mac := computeProxyHMAC(m.proxySignKey, "asset:"+payloadB64)
	return payloadB64 + "." + mac, nil
}

// VerifyAssetToken 校验沙箱静态资产令牌是否合法、未过期且精确绑定目标 pluginID。
func (m *Manager) VerifyAssetToken(pluginID, token string) bool {
	if m == nil {
		return false
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	parts := strings.Split(token, ".")
	if len(parts) != 2 {
		return false
	}
	expectedMAC := computeProxyHMAC(m.proxySignKey, "asset:"+parts[0])
	if !hmac.Equal([]byte(expectedMAC), []byte(parts[1])) {
		return false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return false
	}
	var claims assetSignClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return false
	}
	if claims.Purpose != "asset" || time.Now().Unix() > claims.Exp {
		return false
	}
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return false
	}
	return claims.PluginID == mp.getManifest().ID
}

func computeProxyHMAC(secret []byte, payload string) string {
	h := hmac.New(sha256.New, secret)
	_, _ = h.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// limitedProxyBody 用于精准捕获流式上传超过 max_body_mb 限额的场景，确保稳定返回 413 Request Entity Too Large。
type limitedProxyBody struct {
	rc       io.ReadCloser
	maxBytes int64
	readN    int64
	exceeded atomic.Bool
}

func (b *limitedProxyBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.readN += int64(n)
		if b.readN > b.maxBytes {
			b.exceeded.Store(true)
			return 0, &http.MaxBytesError{Limit: b.maxBytes}
		}
	}
	return n, err
}

func (b *limitedProxyBody) Close() error {
	return b.rc.Close()
}

// ServeProxy 将外部 HTTP 请求（含 Multipart 流式上传与二进制下载）透明代理到插件 UDS /_proxy/{rest}。
// 安全防线：
// 1. 仅对 http_proxy.enabled=true 且运行中的插件放行；
// 2. 每插件并发信号量限流（默认 8），超出返回 429；
// 3. 请求体大小严格受限于 max_body_mb（默认 64MB，上限 256MB），超限返回 413；
// 4. 入站头强制清洗：删除 Authorization、Cookie、Proxy-Authorization、X-Plugin-Token 及全部 X-MP-*，再注入宿主权威身份头；
// 5. 响应头强制加固：删除 Set-Cookie，设置 X-Content-Type-Options: nosniff、Content-Security-Policy: sandbox，text/html 强制转附件下载。
func (m *Manager) ServeProxy(w http.ResponseWriter, r *http.Request, pluginID, restPath string, actor ProxyActor) {
	mp := m.findPlugin(pluginID)
	if mp == nil {
		writeBridgeJSON(w, http.StatusNotFound, pluginsdk.APIResponse{Success: false, Message: "插件不存在"})
		return
	}
	normPath, err := normalizeProxyRestPath(restPath)
	if err != nil {
		writeBridgeJSON(w, http.StatusBadRequest, pluginsdk.APIResponse{Success: false, Message: err.Error()})
		return
	}

	mp.mu.RLock()
	manifest := mp.manifest
	state := mp.state
	rt := mp.runtime
	sem := mp.proxySem
	mp.mu.RUnlock()

	if !manifest.HTTPProxy.Enabled {
		writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "插件未启用 HTTP 透明代理"})
		return
	}
	if state != StateRunning || rt == nil || rt.Transport() == nil {
		writeBridgeJSON(w, http.StatusServiceUnavailable, pluginsdk.APIResponse{Success: false, Message: "插件未运行"})
		return
	}

	// 每插件并发控制
	if sem != nil {
		select {
		case sem <- struct{}{}:
			defer func() { <-sem }()
		default:
			writeBridgeJSON(w, http.StatusTooManyRequests, pluginsdk.APIResponse{Success: false, Message: "插件代理并发数已达上限"})
			return
		}
	}

	maxBytes := manifest.EffectiveMaxBodyBytes()
	if r.ContentLength > maxBytes {
		writeBridgeJSON(w, http.StatusRequestEntityTooLarge, pluginsdk.APIResponse{
			Success: false,
			Message: fmt.Sprintf("请求体超过插件限制 (%d MB)", maxBytes/(1024*1024)),
		})
		return
	}

	var bodyTracker *limitedProxyBody
	if r.Body != nil {
		bodyTracker = &limitedProxyBody{
			rc:       http.MaxBytesReader(w, r.Body, maxBytes),
			maxBytes: maxBytes,
		}
		r.Body = bodyTracker
	}

	role := strings.ToLower(strings.TrimSpace(actor.Role))
	if role != "admin" && role != "user" {
		if actor.IsSuperuser {
			role = "admin"
		} else {
			role = "user"
		}
	}

	// 若请求携带 ?sig= 短时签名，在代理入口防御性复核查询参数绑定与方法约束，防止绕过上层直接调用 ServeProxy 时篡改 query
	if r.URL != nil && r.URL.RawQuery != "" {
		parsedQuery, qErr := url.ParseQuery(r.URL.RawQuery)
		if qErr != nil {
			if strings.Contains(r.URL.RawQuery, "sig=") {
				writeBridgeJSON(w, http.StatusUnauthorized, pluginsdk.APIResponse{Success: false, Message: "无效的插件代理签名查询参数"})
				return
			}
		} else if sigVals, hasSig := parsedQuery["sig"]; hasSig {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				writeBridgeJSON(w, http.StatusForbidden, pluginsdk.APIResponse{Success: false, Message: "插件代理短时签名仅允许 GET/HEAD 只读请求"})
				return
			}
			if len(sigVals) != 1 {
				writeBridgeJSON(w, http.StatusUnauthorized, pluginsdk.APIResponse{Success: false, Message: "无效或已过期的插件代理签名"})
				return
			}
			if _, ok := m.VerifyProxySignatureWithQuery(r.Method, pluginID, normPath, r.URL.RawQuery, sigVals[0]); !ok {
				writeBridgeJSON(w, http.StatusUnauthorized, pluginsdk.APIResponse{Success: false, Message: "无效或已过期的插件代理签名"})
				return
			}
		}
	}

	// 清洗查询参数中的 sig 令牌，避免签名凭据透传给插件
	cleanQuery := r.URL.Query()
	cleanQuery.Del("sig")
	encodedQuery := cleanQuery.Encode()

	token := rt.Token()
	targetPath := "/_proxy" + normPath

	proxy := &httputil.ReverseProxy{
		Transport: rt.Transport(),
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "plugin"
			pr.Out.URL.Path = targetPath
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = encodedQuery
			pr.Out.Host = "plugin"

			// 强制清洗所有敏感入站头与所有伪造的 X-MP-* / X-Plugin-Token 头
			scrubInboundProxyHeaders(pr.Out.Header)

			// 由宿主权威重新注入令牌与操作者身份头
			pr.Out.Header.Set(pluginsdk.HeaderMPPluginToken, token)
			pr.Out.Header.Set(pluginsdk.HeaderPluginToken, token)
			if actor.Username != "" {
				pr.Out.Header.Set(pluginsdk.HeaderActor, actor.Username)
			}
			pr.Out.Header.Set(pluginsdk.HeaderRole, role)
			if actor.IsSuperuser {
				pr.Out.Header.Set(pluginsdk.HeaderIsSuperuser, "true")
			} else {
				pr.Out.Header.Set(pluginsdk.HeaderIsSuperuser, "false")
			}
			if actor.TraceID != "" {
				pr.Out.Header.Set(pluginsdk.HeaderTraceID, actor.TraceID)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			if bodyTracker != nil && bodyTracker.exceeded.Load() {
				_ = resp.Body.Close()
				return &http.MaxBytesError{Limit: maxBytes}
			}
			hardenProxyResponseHeaders(resp.Header)
			return nil
		},
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, proxyErr error) {
			var maxErr *http.MaxBytesError
			if (bodyTracker != nil && bodyTracker.exceeded.Load()) || errors.As(proxyErr, &maxErr) {
				writeBridgeJSON(rw, http.StatusRequestEntityTooLarge, pluginsdk.APIResponse{
					Success: false,
					Message: fmt.Sprintf("请求体超过插件限制 (%d MB)", maxBytes/(1024*1024)),
				})
				return
			}
			writeBridgeJSON(rw, http.StatusBadGateway, pluginsdk.APIResponse{
				Success: false,
				Message: "插件代理转发失败: " + proxyErr.Error(),
			})
		},
	}

	proxy.ServeHTTP(w, r)
}

func scrubInboundProxyHeaders(h http.Header) {
	h.Del("Authorization")
	h.Del("Cookie")
	h.Del("Proxy-Authorization")
	h.Del("X-Plugin-Token")
	for k := range h {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-mp-") || lk == "x-plugin-token" {
			delete(h, k)
		}
	}
}

func hardenProxyResponseHeaders(h http.Header) {
	// 严禁插件通过代理响应向主站域写入 Cookie
	h.Del("Set-Cookie")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox")

	rawCT := strings.TrimSpace(h.Get("Content-Type"))
	if rawCT != "" {
		mediaType, _, err := mime.ParseMediaType(rawCT)
		if err != nil {
			mediaType = strings.ToLower(strings.TrimSpace(strings.Split(rawCT, ";")[0]))
		}
		switch strings.ToLower(mediaType) {
		case "text/html", "application/xhtml+xml":
			disp := strings.TrimSpace(h.Get("Content-Disposition"))
			if disp == "" || !strings.HasPrefix(strings.ToLower(disp), "attachment") {
				h.Set("Content-Disposition", `attachment; filename="plugin-response.html"`)
			}
		}
	}
}
