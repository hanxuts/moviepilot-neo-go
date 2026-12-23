package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	stdhtml "html"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

// RSSDiscoverInput 描述一次站点规范全资源 RSS 自动发现的输入参数。
type RSSDiscoverInput struct {
	Site              RuntimeSiteConfig
	Def               *SiteDefinition
	RSSLinkConf       map[string]any
	APIKeyRSSTemplate string
	AllowedHosts      map[string]struct{}
}

// RSSDiscoverResult 描述站点 RSS 自动发现的结果（严禁含敏感凭据日志）。
type RSSDiscoverResult struct {
	RSSURL      string
	Strategy    string
	VerifiedXML bool
	Reason      string
}

var (
	reRSSURLInText = regexp.MustCompile(`https?://[^\s"'<>\\]+`)
	reTTGCatField  = regexp.MustCompile(`^c\d+$`)
	reNexusCatName = regexp.MustCompile(`^(?:cat\d+|cat\[\])$`)
)

// nonRSSPageBasenames 列出站点中明确属于非 RSS 业务页面的路径名，
// 既用于识别被旧版配置误填（如 attendance.php）的无效 RSS 字段，也用于拦截提取器误抓导航栏链接。
var nonRSSPageBasenames = map[string]struct{}{
	"attendance.php":  {},
	"login.php":       {},
	"takelogin.php":   {},
	"logout.php":      {},
	"index.php":       {},
	"torrents.php":    {},
	"browse.php":      {},
	"details.php":     {},
	"getrss.php":      {},
	"myrss.php":       {},
	"rsstools.php":    {},
	"usercp.php":      {},
	"userdetails.php": {},
	"messages.php":    {},
	"mybonus.php":     {},
	"faq.php":         {},
	"rules.php":       {},
	"forums.php":      {},
	"offers.php":      {},
	"requests.php":    {},
	"signup.php":      {},
	"recover.php":     {},
	"staff.php":       {},
}

// NeedsAutoRSSDiscovery 判断站点当前配置的 RSS 是否为空或明显属于无效/误填的非 RSS 页面链接。
// 任何用户手动配置的合法 RSS URL 都会返回 false，确保绝不覆盖自定义订阅源。
func NeedsAutoRSSDiscovery(rawRSS string) bool {
	s := strings.TrimSpace(rawRSS)
	if s == "" {
		return true
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return true
	}
	if isKnownNonRSSPageURL(u) {
		return true
	}
	return false
}

func isKnownNonRSSPageURL(u *url.URL) bool {
	if u == nil {
		return true
	}
	p := strings.ToLower(strings.TrimSpace(u.Path))
	base := p
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		base = p[idx+1:]
	}
	if _, bad := nonRSSPageBasenames[base]; bad {
		return true
	}
	// 首页根路径且无 RSS 查询特征（如 https://example.com/）不是 RSS 地址
	if (p == "" || p == "/") && !hasRSSQueryHint(u) {
		return true
	}
	return false
}

func hasRSSQueryHint(u *url.URL) bool {
	if u == nil {
		return false
	}
	q := strings.ToLower(u.RawQuery)
	if q == "" {
		return false
	}
	return strings.Contains(q, "page=rss") ||
		strings.Contains(q, "rsskey=") ||
		strings.Contains(q, "action=rss") ||
		strings.Contains(q, "type=rss") ||
		strings.Contains(q, "feed=")
}

func hasRSSURLHint(u *url.URL) bool {
	if u == nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	path := strings.ToLower(u.Path)
	if strings.Contains(path, "torrentrss") ||
		strings.Contains(path, "putrssde") ||
		strings.Contains(path, "/rss") ||
		strings.Contains(path, "rss.xml") ||
		strings.Contains(path, "rss.php") ||
		strings.Contains(path, "feed") ||
		strings.Contains(path, "magnets.xml") ||
		strings.HasPrefix(host, "rss.") {
		return true
	}
	return hasRSSQueryHint(u)
}

func isHostAllowedForRSS(host string, allowedHosts map[string]struct{}) bool {
	norm := NormalizeDomain(host)
	if norm == "" {
		return false
	}
	if len(allowedHosts) == 0 {
		return true
	}
	if _, ok := allowedHosts[norm]; ok {
		return true
	}
	for allowed := range allowedHosts {
		if allowed == "" {
			continue
		}
		if strings.HasSuffix(norm, "."+allowed) || strings.HasSuffix(allowed, "."+norm) {
			return true
		}
		// 同主域的跨子域允许（例如 sub-a.tracker.example / sub-b.tracker.example 与 rss.tracker.example、pt.site.example 与 site.example）
		for _, p := range parentDomains(norm) {
			if p == allowed {
				return true
			}
		}
		for _, p := range parentDomains(allowed) {
			if p == norm {
				return true
			}
			for _, p2 := range parentDomains(norm) {
				if p2 == p {
					return true
				}
			}
		}
	}
	return false
}

// IsValidDiscoveredRSSURL 校验自动发现/生成的 RSS 链接是否合法、安全且符合站点域边界，
// 严防写入登录页、签到页、跨站外链或内网 SSRF 地址。
func IsValidDiscoveredRSSURL(rawURL string, allowedHosts map[string]struct{}) bool {
	s := strings.TrimSpace(rawURL)
	if s == "" || len(s) > 2048 {
		return false
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return false
	}
	host := strings.ToLower(strings.Trim(strings.TrimSpace(u.Hostname()), "."))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return false
	}
	if ip := net.ParseIP(host); ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified()) {
		return false
	}
	if !isHostAllowedForRSS(host, allowedHosts) {
		return false
	}
	if isKnownNonRSSPageURL(u) {
		return false
	}
	return hasRSSURLHint(u)
}

// DefaultPublicSiteRSSForDef 为公开 BT 站返回基于站点规范的默认全资源公共 RSS 链接。
func DefaultPublicSiteRSSForDef(def *SiteDefinition, rt RuntimeSiteConfig) string {
	isPub := rt.Public || (def != nil && def.Public)
	if !isPub {
		return ""
	}
	defDom := ""
	defURL := ""
	rssSearch := ""
	if def != nil {
		defDom = def.Domain
		defURL = def.URL
		rssSearch = def.RSSSearchURL
	}
	dom := strings.ToLower(strings.TrimSpace(firstNonEmpty(rt.Domain, defDom)))
	base := strings.TrimRight(strings.TrimSpace(firstNonEmpty(rt.URL, defURL)), "/")
	switch dom {
	case "mikanani.me", "mikanime.tv":
		if base == "" {
			base = "https://" + dom
		}
		return base + "/RSS/Classic"
	case "anibt.net":
		if base == "" {
			base = "https://anibt.net"
		}
		return base + "/rss/magnets.xml"
	case "dmhy.org", "share.dmhy.org":
		return "https://share.dmhy.org/topics/rss/rss.xml"
	case "nyaa.si":
		return "https://nyaa.si/?page=rss"
	}
	raw := strings.TrimSpace(rssSearch)
	if raw == "" {
		return ""
	}
	if u, err := url.Parse(strings.ReplaceAll(raw, "{keyword}", "")); err == nil {
		q := u.Query()
		for k, vs := range q {
			allEmpty := true
			for _, v := range vs {
				if strings.TrimSpace(v) != "" {
					allEmpty = false
					break
				}
			}
			if allEmpty {
				q.Del(k)
			}
		}
		u.RawQuery = q.Encode()
		return u.String()
	}
	return ""
}

// DiscoverSiteRSS 严格按各站点真实架构与官方表单/API 规范自动获取或生成覆盖全部资源的标准 RSS 链接。
// 若站点凭据不足、触发风控或架构不支持自动生成，将安全返回空 RSSURL 与明确原因，绝不猜测拼接假链接。
func DiscoverSiteRSS(ctx context.Context, client *http.Client, in RSSDiscoverInput) RSSDiscoverResult {
	site := in.Site
	def := in.Def
	allowed := buildRSSAllowedHosts(in)

	// 1. 公开站默认公共全资源 RSS
	if site.Public || (def != nil && def.Public) {
		if pubRSS := DefaultPublicSiteRSSForDef(def, site); pubRSS != "" && IsValidDiscoveredRSSURL(pubRSS, allowed) {
			return RSSDiscoverResult{RSSURL: pubRSS, Strategy: "public_default"}
		}
		return RSSDiscoverResult{Reason: "公开站未声明默认 RSS 地址"}
	}

	if client == nil {
		client = &http.Client{Timeout: 12 * time.Second}
	}

	schema := ""
	parser := ""
	dom := NormalizeDomain(firstNonEmpty(site.Domain, site.URL))
	if def != nil {
		schema = strings.ToLower(strings.TrimSpace(def.Schema))
		parser = strings.ToLower(strings.TrimSpace(def.Parser))
		if dom == "" {
			dom = NormalizeDomain(firstNonEmpty(def.Domain, def.URL))
		}
	}

	// 2. M-Team (MTorrent 官方 JSON API: POST /api/rss/genlink)
	if schema == "mtorrent" || parser == "mtorrent" || dom == "m-team.cc" || dom == "m-team.io" || strings.HasSuffix(dom, ".m-team.cc") || strings.HasSuffix(dom, ".m-team.io") {
		return discoverMTeamRSS(ctx, client, in, allowed)
	}

	// 3. 站点包显式声明的 APIKey RSS 模板（如 hdarea.club），必须有真实 APIKey 并实测返回合法 RSS XML
	if tpl := strings.TrimSpace(in.APIKeyRSSTemplate); tpl != "" {
		apiKey := strings.TrimSpace(firstNonEmpty(site.APIKey, site.Token))
		if apiKey != "" {
			if res := discoverAPIKeyTemplateRSS(ctx, client, in, tpl, apiKey, allowed); res.RSSURL != "" {
				return res
			}
		}
		// 若同时拥有 Cookie，仍允许继续尝试表单获取；若为纯 APIKey 站且未命中则退出
		if strings.TrimSpace(site.Cookie) == "" {
			return RSSDiscoverResult{Reason: "缺少有效 API Key 或模板校验未通过"}
		}
	}

	// 4. 其它纯 API 专站（没有标准 NexusPHP getrss.php，绝不盲猜拼接）
	switch schema {
	case "rousipro", "sunnypt", "piggo", "fluxtorrent", "colapt":
		return RSSDiscoverResult{Reason: fmt.Sprintf("站点架构(%s)暂无官方自动生成 RSS 接口，请手工填写", schema)}
	}

	cookie := SanitizeCookieHeader(site.Cookie)
	if cookie == "" {
		return RSSDiscoverResult{Reason: "缺少有效 Cookie，无法访问站点 RSS 生成页"}
	}

	baseURL := resolveSiteBaseURL(site, def)
	if baseURL == "" {
		return RSSDiscoverResult{Reason: "站点 URL 为空"}
	}

	// 5. TTG (totheglory.im): /rsstools.php GET 全分类表单
	if dom == "totheglory.im" || strings.HasSuffix(dom, ".totheglory.im") {
		return discoverTTGRSS(ctx, client, baseURL, site, allowed)
	}

	// 6. 标准/魔改 NexusPHP（含 Audiences、OurBits、PTerClub、Azusa、UBits、SSD、HDWing、UHDDolby 等）
	// 仅在站点确实存在标准 getrss.php（或 RSSLinkConf 指定页面）并解析到真实 RSS 生成表单时执行，绝不盲拼。
	return discoverNexusPHPRSS(ctx, client, baseURL, in, allowed)
}

func buildRSSAllowedHosts(in RSSDiscoverInput) map[string]struct{} {
	out := make(map[string]struct{}, len(in.AllowedHosts)+6)
	for h := range in.AllowedHosts {
		if norm := NormalizeDomain(h); norm != "" {
			out[norm] = struct{}{}
		}
	}
	for _, raw := range []string{in.Site.Domain, in.Site.URL} {
		if norm := NormalizeDomain(raw); norm != "" {
			out[norm] = struct{}{}
		}
	}
	if in.Def != nil {
		for _, raw := range []string{in.Def.Domain, in.Def.URL, in.Def.APIURL} {
			if norm := NormalizeDomain(raw); norm != "" {
				out[norm] = struct{}{}
			}
		}
	}
	return out
}

func resolveSiteBaseURL(site RuntimeSiteConfig, def *SiteDefinition) string {
	raw := strings.TrimSpace(site.URL)
	if raw == "" && def != nil {
		raw = strings.TrimSpace(def.URL)
	}
	if raw == "" {
		dom := NormalizeDomain(site.Domain)
		if dom == "" && def != nil {
			dom = NormalizeDomain(def.Domain)
		}
		if dom != "" {
			raw = "https://" + dom + "/"
		}
	}
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	return strings.TrimRight(raw, "/")
}

func defaultDiscoverUA(ua string) string {
	s := SanitizeHTTPHeaderValue(ua)
	if s != "" {
		return s
	}
	return "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
}

func discoverMTeamRSS(ctx context.Context, client *http.Client, in RSSDiscoverInput, allowed map[string]struct{}) RSSDiscoverResult {
	apiKey := strings.TrimSpace(firstNonEmpty(in.Site.APIKey, in.Site.Token))
	if apiKey == "" {
		return RSSDiscoverResult{Reason: "M-Team 需要配置 API Key 才能自动生成 RSS"}
	}
	apiBase := "https://api.m-team.cc/api"
	if in.Def != nil && strings.TrimSpace(in.Def.APIURL) != "" {
		apiBase = strings.TrimRight(strings.TrimSpace(in.Def.APIURL), "/")
	}
	if u, err := url.Parse(apiBase); err == nil && u.Hostname() != "" {
		allowed[NormalizeDomain(u.Hostname())] = struct{}{}
	}
	endpoint := apiBase + "/rss/genlink"
	ua := defaultDiscoverUA(in.Site.UA)

	// 按 M-Team 官方接口规范优先请求 pageSize=50 全分类，若返回业务错则回退空对象默认参数
	payloads := []map[string]any{
		{"pageSize": 50},
		{},
	}
	var lastReason string
	for _, payload := range payloads {
		bodyBytes, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
		if err != nil {
			return RSSDiscoverResult{Reason: "构造 M-Team RSS 请求失败"}
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("User-Agent", ua)

		resp, err := client.Do(req)
		if err != nil {
			lastReason = fmt.Sprintf("请求 M-Team RSS 接口失败: %v", err)
			continue
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
		resp.Body.Close()
		if rerr != nil {
			lastReason = "读取 M-Team RSS 响应失败"
			continue
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return RSSDiscoverResult{Reason: fmt.Sprintf("M-Team API Key 无效或无权限（HTTP %d）", resp.StatusCode)}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			lastReason = fmt.Sprintf("M-Team RSS 接口返回 HTTP %d", resp.StatusCode)
			continue
		}
		var parsed struct {
			Code    any    `json:"code"`
			Message string `json:"message"`
			Data    struct {
				DLURL   string `json:"dlUrl"`
				ReadURL string `json:"readUrl"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			lastReason = "解析 M-Team RSS JSON 失败"
			continue
		}
		codeStr := strings.TrimSpace(fmt.Sprint(parsed.Code))
		if codeStr != "0" && codeStr != "200" && !strings.EqualFold(parsed.Message, "SUCCESS") {
			lastReason = fmt.Sprintf("M-Team RSS 接口返回业务码 %s", codeStr)
			continue
		}
		cand := strings.TrimSpace(firstNonEmpty(parsed.Data.DLURL, parsed.Data.ReadURL))
		if cand != "" && IsValidDiscoveredRSSURL(cand, allowed) {
			return RSSDiscoverResult{
				RSSURL:   cand,
				Strategy: "mtorrent_api",
			}
		}
		lastReason = "M-Team 未返回合法 RSS 链接"
	}
	return RSSDiscoverResult{Reason: firstNonEmpty(lastReason, "M-Team 自动生成 RSS 失败")}
}

func discoverAPIKeyTemplateRSS(ctx context.Context, client *http.Client, in RSSDiscoverInput, tpl, apiKey string, allowed map[string]struct{}) RSSDiscoverResult {
	baseURL := resolveSiteBaseURL(in.Site, in.Def)
	if baseURL == "" {
		return RSSDiscoverResult{Reason: "站点 URL 为空"}
	}
	filled := strings.ReplaceAll(tpl, "{apikey}", url.QueryEscape(apiKey))
	filled = strings.ReplaceAll(filled, "{token}", url.QueryEscape(apiKey))
	cand := filled
	if !strings.HasPrefix(strings.ToLower(cand), "http://") && !strings.HasPrefix(strings.ToLower(cand), "https://") {
		cand = baseURL + "/" + strings.TrimLeft(cand, "/")
	}
	if !IsValidDiscoveredRSSURL(cand, allowed) {
		return RSSDiscoverResult{Reason: "APIKey RSS 模板拼接结果未通过合法性校验"}
	}
	ok, reason := verifyRSSFeedEndpoint(ctx, client, cand, in.Site.Cookie, in.Site.UA, baseURL+"/")
	if !ok {
		return RSSDiscoverResult{Reason: "APIKey RSS 模板探测未通过: " + reason}
	}
	return RSSDiscoverResult{
		RSSURL:      cand,
		Strategy:    "apikey_template",
		VerifiedXML: true,
	}
}

// buildSessionHTTPClient 基于调用方传入的 client（保留其 SSRF Transport / Proxy / CheckRedirect / Timeout），
// 附加独立 cookiejar.Jar，使 GET → POST 之间的 CSRF Session Cookie 能透明回传。
func buildSessionHTTPClient(base *http.Client) *http.Client {
	jar, _ := cookiejar.New(nil)
	cp := *base
	cp.Jar = jar
	return &cp
}

func mergeCookieHeaderForURL(baseCookie string, jar http.CookieJar, target *url.URL) string {
	order := make([]string, 0, 16)
	kv := make(map[string]string, 16)
	addPair := func(name, val string) {
		n := strings.TrimSpace(name)
		v := strings.TrimSpace(val)
		if n == "" || !isValidHTTPHeaderValue(n) || !isValidHTTPHeaderValue(v) {
			return
		}
		if _, exists := kv[n]; !exists {
			order = append(order, n)
		}
		kv[n] = v
	}
	for _, part := range strings.Split(baseCookie, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		idx := strings.IndexByte(part, '=')
		if idx <= 0 {
			continue
		}
		addPair(part[:idx], part[idx+1:])
	}
	if jar != nil && target != nil {
		for _, ck := range jar.Cookies(target) {
			addPair(ck.Name, ck.Value)
		}
	}
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, k+"="+kv[k])
	}
	return strings.Join(out, "; ")
}

func doSitePageRequest(
	ctx context.Context,
	cli *http.Client,
	method string,
	targetURL string,
	baseCookie string,
	ua string,
	referer string,
	origin string,
	formBody url.Values,
) (int, http.Header, string, *url.URL, error) {
	var bodyReader io.Reader
	if formBody != nil {
		bodyReader = strings.NewReader(formBody.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return 0, nil, "", nil, err
	}
	req.Header.Set("User-Agent", defaultDiscoverUA(ua))
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	if formBody != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if mergedCookie := mergeCookieHeaderForURL(baseCookie, cli.Jar, req.URL); mergedCookie != "" {
		req.Header.Set("Cookie", mergedCookie)
	}
	resp, err := cli.Do(req)
	if err != nil {
		return 0, nil, "", nil, err
	}
	defer resp.Body.Close()
	finalURL := req.URL
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024))
	if err != nil {
		return resp.StatusCode, resp.Header, "", finalURL, err
	}
	return resp.StatusCode, resp.Header, string(raw), finalURL, nil
}

func verifyRSSFeedEndpoint(ctx context.Context, client *http.Client, rssURL, cookie, ua, referer string) (bool, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rssURL, nil)
	if err != nil {
		return false, "RSS URL 无效"
	}
	req.Header.Set("User-Agent", defaultDiscoverUA(ua))
	req.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/xml, text/xml;q=0.9, */*;q=0.8")
	if ck := SanitizeCookieHeader(cookie); ck != "" {
		req.Header.Set("Cookie", ck)
	}
	if referer != "" {
		req.Header.Set("Referer", referer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return false, err.Error()
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	headBytes, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return false, err.Error()
	}
	trimmed := strings.ToLower(strings.TrimSpace(string(headBytes)))
	if strings.Contains(trimmed, "<rss") || strings.Contains(trimmed, "<feed") || (strings.HasPrefix(trimmed, "<?xml") && (strings.Contains(trimmed, "<channel") || strings.Contains(trimmed, "<entry"))) {
		return true, ""
	}
	return false, "返回内容非合法 RSS/Atom XML"
}

// ---------- HTML 表单结构化解析 ----------

type parsedFormInput struct {
	Type     string
	Name     string
	Value    string
	Checked  bool
	Disabled bool
}

type parsedFormSelect struct {
	Name    string
	Options []parsedSelectOption
}

type parsedSelectOption struct {
	Value    string
	Selected bool
}

type parsedHTMLForm struct {
	ID         string
	Action     string
	Method     string
	Inputs     []parsedFormInput
	Selects    []parsedFormSelect
	HasSubmit  bool
	HasPasskey bool
	PasskeyVal string
}

func parseHTMLForms(htmlBody string) []parsedHTMLForm {
	doc, err := html.Parse(strings.NewReader(htmlBody))
	if err != nil || doc == nil {
		return nil
	}
	var forms []parsedHTMLForm
	var walk func(n *html.Node, cur *parsedHTMLForm, curSel *parsedFormSelect)
	walk = func(n *html.Node, cur *parsedHTMLForm, curSel *parsedFormSelect) {
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			switch tag {
			case "form":
				f := parsedHTMLForm{
					ID:     strings.TrimSpace(getHTMLAttr(n, "id")),
					Action: strings.TrimSpace(getHTMLAttr(n, "action")),
					Method: strings.ToLower(strings.TrimSpace(getHTMLAttr(n, "method"))),
				}
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					walk(c, &f, nil)
				}
				forms = append(forms, f)
				return
			case "input":
				if cur != nil {
					tp := strings.ToLower(strings.TrimSpace(getHTMLAttr(n, "type")))
					if tp == "" {
						tp = "text"
					}
					nm := strings.TrimSpace(getHTMLAttr(n, "name"))
					val := getHTMLAttr(n, "value")
					checked := hasHTMLAttr(n, "checked")
					disabled := hasHTMLAttr(n, "disabled")
					if tp == "submit" || tp == "image" {
						cur.HasSubmit = true
					}
					if strings.EqualFold(nm, "passkey") && strings.TrimSpace(val) != "" {
						cur.HasPasskey = true
						cur.PasskeyVal = strings.TrimSpace(val)
					}
					cur.Inputs = append(cur.Inputs, parsedFormInput{
						Type:     tp,
						Name:     nm,
						Value:    val,
						Checked:  checked,
						Disabled: disabled,
					})
				}
			case "button":
				if cur != nil {
					tp := strings.ToLower(strings.TrimSpace(getHTMLAttr(n, "type")))
					if tp == "" || tp == "submit" {
						cur.HasSubmit = true
					}
				}
			case "select":
				if cur != nil {
					sel := parsedFormSelect{
						Name: strings.TrimSpace(getHTMLAttr(n, "name")),
					}
					for c := n.FirstChild; c != nil; c = c.NextSibling {
						walk(c, cur, &sel)
					}
					cur.Selects = append(cur.Selects, sel)
					return
				}
			case "option":
				if curSel != nil {
					curSel.Options = append(curSel.Options, parsedSelectOption{
						Value:    getHTMLAttr(n, "value"),
						Selected: hasHTMLAttr(n, "selected"),
					})
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c, cur, curSel)
		}
	}
	walk(doc, nil, nil)
	return forms
}

func hasHTMLAttr(n *html.Node, name string) bool {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, name) {
			return true
		}
	}
	return false
}

func isNexusRSSForm(f parsedHTMLForm) bool {
	actLower := strings.ToLower(f.Action)
	if strings.Contains(actLower, "getrss") || strings.Contains(actLower, "rss") {
		return true
	}
	if strings.Contains(strings.ToLower(f.ID), "rss") {
		return true
	}
	rssFieldHits := 0
	for _, inp := range f.Inputs {
		low := strings.ToLower(inp.Name)
		switch low {
		case "inclbookmarked", "itemsmalldescr", "ismalldescr", "itemcategory", "icat", "showrows", "linktype", "rsscart":
			rssFieldHits++
		}
	}
	for _, sel := range f.Selects {
		low := strings.ToLower(sel.Name)
		if low == "showrows" || low == "rows" {
			rssFieldHits++
		}
	}
	return rssFieldHits >= 2
}

func pickPreferredShowRows(values []string) string {
	type opt struct {
		raw string
		num int
	}
	parsed := make([]opt, 0, len(values))
	for _, v := range values {
		s := strings.TrimSpace(v)
		n, err := strconv.Atoi(s)
		if err != nil || n <= 0 {
			continue
		}
		if n == 50 {
			return s
		}
		parsed = append(parsed, opt{raw: s, num: n})
	}
	if len(parsed) == 0 {
		return ""
	}
	sort.Slice(parsed, func(i, j int) bool { return parsed[i].num < parsed[j].num })
	// 优先取 <= 50 的最大合法值；若最小选项都大于 50 则取最小合法值
	bestUnder := ""
	for _, p := range parsed {
		if p.num <= 50 {
			bestUnder = p.raw
		}
	}
	if bestUnder != "" {
		return bestUnder
	}
	return parsed[0].raw
}

// buildNexusRSSFormValues 严格依据站点真实表单控件构造「覆盖全部资源」的提交参数。
func buildNexusRSSFormValues(f parsedHTMLForm, extraParams map[string]any, selectAllCats bool) url.Values {
	vals := url.Values{}

	// 1. 先按组收集 radio 选项
	radios := make(map[string][]parsedFormInput)
	radioOrder := make([]string, 0)
	for _, inp := range f.Inputs {
		if inp.Name == "" || inp.Disabled {
			continue
		}
		if inp.Type == "radio" {
			if _, ok := radios[inp.Name]; !ok {
				radioOrder = append(radioOrder, inp.Name)
			}
			radios[inp.Name] = append(radios[inp.Name], inp)
		}
	}

	// 2. 写入 hidden、默认/元信息 checkbox、passkey
	for _, inp := range f.Inputs {
		if inp.Name == "" || inp.Disabled {
			continue
		}
		low := strings.ToLower(inp.Name)
		switch inp.Type {
		case "hidden":
			vals.Set(inp.Name, inp.Value)
		case "checkbox":
			val := inp.Value
			if val == "" {
				val = "1"
			}
			// 元信息丰富字段：开启分类/副标题/体积/标签，便于订阅精准匹配
			switch low {
			case "itemcategory", "icat", "itemsmalldescr", "ismalldescr", "itemsize", "isize", "itemtags", "itags":
				vals.Set(inp.Name, val)
				continue
			case "freeleech", "refund", "fl", "legacy_http", "rsscart":
				// 不限制促销/降级协议/下载筐
				continue
			}
			// 若极端回退模式要求全选分类 checkbox（仅在站点拒绝空分类时启用）
			if selectAllCats && reNexusCatName.MatchString(low) {
				vals.Add(inp.Name, val)
				continue
			}
			// 保留站点表单本身默认勾选的选项（如 https=1、itemtitle），但排除任何分类/标签过滤器
			if inp.Checked && !reNexusCatName.MatchString(low) {
				vals.Set(inp.Name, val)
			}
		case "text", "":
			// 仅保留站点预填的 passkey 隐藏文本项，其余搜索关键词留空以覆盖全部资源
			if low == "passkey" && strings.TrimSpace(inp.Value) != "" {
				vals.Set(inp.Name, strings.TrimSpace(inp.Value))
			}
		}
	}

	// 3. 处理 radio 组：inclbookmarked=0（全部而非仅收藏）、torrent_type=0（全部种子）、showrows=50、其余保留默认 checked
	for _, name := range radioOrder {
		opts := radios[name]
		low := strings.ToLower(name)
		if low == "inclbookmarked" {
			picked := ""
			for _, o := range opts {
				if o.Value == "0" {
					picked = "0"
					break
				}
			}
			if picked == "" {
				for _, o := range opts {
					if o.Checked {
						picked = o.Value
						break
					}
				}
			}
			if picked != "" {
				vals.Set(name, picked)
			}
			continue
		}
		if low == "torrent_type" {
			picked := ""
			for _, o := range opts {
				if o.Value == "0" {
					picked = "0"
					break
				}
			}
			if picked == "" {
				for _, o := range opts {
					if o.Checked {
						picked = o.Value
						break
					}
				}
			}
			if picked != "" {
				vals.Set(name, picked)
			}
			continue
		}
		if low == "showrows" || low == "rows" {
			raws := make([]string, 0, len(opts))
			for _, o := range opts {
				raws = append(raws, o.Value)
			}
			if picked := pickPreferredShowRows(raws); picked != "" {
				vals.Set(name, picked)
			}
			continue
		}
		if low == "linktype" {
			picked := ""
			for _, o := range opts {
				if strings.EqualFold(o.Value, "dl") {
					picked = o.Value
					break
				}
			}
			if picked == "" {
				for _, o := range opts {
					if o.Checked {
						picked = o.Value
						break
					}
				}
			}
			if picked != "" {
				vals.Set(name, picked)
			}
			continue
		}
		for _, o := range opts {
			if o.Checked {
				vals.Set(name, o.Value)
				break
			}
		}
	}

	// 4. 处理 select：showrows/rows 选 50，其它仅保留默认选中且非空值（避免 tag* 筛掉非对应标签资源）
	for _, sel := range f.Selects {
		if sel.Name == "" {
			continue
		}
		low := strings.ToLower(sel.Name)
		if low == "showrows" || low == "rows" {
			raws := make([]string, 0, len(sel.Options))
			for _, o := range sel.Options {
				raws = append(raws, o.Value)
			}
			if picked := pickPreferredShowRows(raws); picked != "" {
				vals.Set(sel.Name, picked)
			}
			continue
		}
		for _, o := range sel.Options {
			if o.Selected && strings.TrimSpace(o.Value) != "" {
				vals.Set(sel.Name, o.Value)
				break
			}
		}
	}

	// 5. 合并站点包 RSSLinkConf 专属覆盖参数（仅覆盖明确配置项，保留 CSRF token）
	for k, v := range extraParams {
		key := strings.TrimSpace(k)
		if key == "" || v == nil {
			continue
		}
		vals.Set(key, strings.TrimSpace(fmt.Sprint(v)))
	}

	return vals
}

type rssURLQuality struct {
	narrowPreset  bool
	hasAllPreset  bool
	hasSingleCat  bool
	rows          int
	hasRuleID     bool
	paramCount    int
	isTorrentRSS  bool
	hasKey        bool
	paramlessRSS  bool
}

type rssCandidate struct {
	url          string
	score        int
	narrowPreset bool
	rows         int
	paramCount   int
}

func isAllPresetValue(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "all", "full", "default", "everything":
		return true
	default:
		return false
	}
}

func parsePositiveInt(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func analyzeRSSURLQuality(u *url.URL) rssURLQuality {
	var info rssURLQuality
	if u == nil {
		return info
	}
	pathLow := strings.ToLower(u.Path)
	info.isTorrentRSS = strings.Contains(pathLow, "torrentrss.php")
	if u.RawQuery == "" && strings.HasSuffix(pathLow, "torrentrss.php") {
		info.paramlessRSS = true
	}

	q := u.Query()
	info.paramCount = len(q)

	var (
		presetVal   string
		hasPreset   bool
		rowsVal     int
		showRowsVal int
		limitVal    int
		catCount    int
	)
	for k, vs := range q {
		lowK := strings.ToLower(strings.TrimSpace(k))
		firstVal := ""
		for _, v := range vs {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				firstVal = trimmed
				break
			}
		}
		switch lowK {
		case "preset":
			if firstVal != "" {
				hasPreset = true
				presetVal = firstVal
			}
		case "rows":
			if n := parsePositiveInt(firstVal); n > 0 {
				rowsVal = n
			}
		case "showrows":
			if n := parsePositiveInt(firstVal); n > 0 {
				showRowsVal = n
			}
		case "limit":
			if n := parsePositiveInt(firstVal); n > 0 {
				limitVal = n
			}
		case "rule_id":
			if firstVal != "" {
				info.hasRuleID = true
			}
		case "rsskey", "passkey":
			if firstVal != "" {
				info.hasKey = true
			}
		case "cat":
			for _, v := range vs {
				tv := strings.ToLower(strings.TrimSpace(v))
				if tv != "" && tv != "0" && tv != "all" {
					catCount++
				}
			}
		default:
			if reNexusCatName.MatchString(lowK) {
				for _, v := range vs {
					if strings.TrimSpace(v) != "" {
						catCount++
					}
				}
			}
		}
	}

	if rowsVal > 0 {
		info.rows = rowsVal
	} else if showRowsVal > 0 {
		info.rows = showRowsVal
	} else if limitVal > 0 {
		info.rows = limitVal
	}

	info.hasSingleCat = catCount == 1
	if hasPreset {
		if isAllPresetValue(presetVal) {
			info.hasAllPreset = !info.hasSingleCat
		} else {
			info.narrowPreset = true
		}
	} else {
		info.hasAllPreset = !info.hasSingleCat
	}
	return info
}

func isBetterRSSCandidate(cand, best rssCandidate) bool {
	if cand.score != best.score {
		return cand.score > best.score
	}
	if cand.narrowPreset != best.narrowPreset {
		return !cand.narrowPreset
	}
	if cand.rows != best.rows {
		return cand.rows > best.rows
	}
	if cand.paramCount != best.paramCount {
		return cand.paramCount < best.paramCount
	}
	return cand.url < best.url
}

func buildUpgradedFullRSSURL(directURL string, allowed map[string]struct{}) string {
	u, err := url.Parse(strings.TrimSpace(directURL))
	if err != nil || u == nil {
		return ""
	}
	info := analyzeRSSURLQuality(u)
	if !info.isTorrentRSS || !info.hasKey || info.hasRuleID {
		return ""
	}
	if !info.narrowPreset && !(info.rows > 0 && info.rows <= 20) {
		return ""
	}

	q := u.Query()
	var (
		hasRowsParam     bool
		hasShowRowsParam bool
		hasLimitParam    bool
	)
	for k := range q {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "preset":
			if info.narrowPreset {
				q.Del(k)
			}
		case "rows":
			hasRowsParam = true
			if n := parsePositiveInt(q.Get(k)); n > 0 && n <= 20 {
				q.Set(k, "50")
			}
		case "showrows":
			hasShowRowsParam = true
			if n := parsePositiveInt(q.Get(k)); n > 0 && n <= 20 {
				q.Set(k, "50")
			}
		case "limit":
			hasLimitParam = true
			if n := parsePositiveInt(q.Get(k)); n > 0 && n <= 20 {
				q.Set(k, "50")
			}
		}
	}
	if !hasRowsParam && !hasShowRowsParam && !hasLimitParam {
		q.Set("rows", "50")
	}

	u.RawQuery = q.Encode()
	upgraded := u.String()
	if upgraded == directURL || !IsValidDiscoveredRSSURL(upgraded, allowed) {
		return ""
	}
	return upgraded
}

func extractBestRSSURLFromHTML(htmlBody string, basePageURL *url.URL, allowed map[string]struct{}) string {
	seen := make(map[string]rssCandidate)
	addCand := func(raw string, baseScore int) {
		s := strings.TrimSpace(stdhtml.UnescapeString(raw))
		s = strings.TrimRight(s, ".,;)]}'\"")
		if s == "" {
			return
		}
		if !strings.HasPrefix(strings.ToLower(s), "http://") && !strings.HasPrefix(strings.ToLower(s), "https://") {
			if basePageURL == nil {
				return
			}
			rel, err := url.Parse(s)
			if err != nil {
				return
			}
			s = basePageURL.ResolveReference(rel).String()
		}
		if !IsValidDiscoveredRSSURL(s, allowed) {
			return
		}
		parsedURL, err := url.Parse(s)
		if err != nil {
			return
		}
		quality := analyzeRSSURLQuality(parsedURL)
		// 排除纯无参数的静态 <link rel="alternate" href="torrentrss.php">（私有站无 key 不可直接用）
		if quality.paramlessRSS {
			return
		}

		score := baseScore
		low := strings.ToLower(s)
		if strings.Contains(low, "linktype=dl") || strings.Contains(low, "&dl=1") || strings.Contains(low, "?dl=1") {
			score += 50
		}
		if strings.Contains(low, "passkey=") || strings.Contains(low, "rsskey=") || strings.Contains(low, "par=") || strings.Contains(low, "sign=") {
			score += 30
		}
		if strings.Contains(low, "torrentrss.php") || strings.Contains(low, "putrssde.php") {
			score += 10
		}

		// 通用查询参数质量评分：避免窄分类预设与过低条数反超全站大条数链接或用户自定义规则
		if quality.narrowPreset {
			score -= 80
		} else if quality.hasAllPreset {
			score += 20
		}
		switch {
		case quality.rows >= 100:
			score += 30
		case quality.rows >= 50:
			score += 25
		case quality.rows >= 30:
			score += 10
		case quality.rows >= 1 && quality.rows <= 20:
			score -= 30
		}
		if quality.hasRuleID && !quality.narrowPreset {
			score += 15
		}

		cand := rssCandidate{
			url:          s,
			score:        score,
			narrowPreset: quality.narrowPreset,
			rows:         quality.rows,
			paramCount:   quality.paramCount,
		}
		if prev, ok := seen[s]; !ok || cand.score > prev.score {
			seen[s] = cand
		}
	}

	if doc, err := html.Parse(strings.NewReader(htmlBody)); err == nil && doc != nil {
		var walk func(n *html.Node)
		walk = func(n *html.Node) {
			if n.Type == html.ElementNode {
				tag := strings.ToLower(n.Data)
				switch tag {
				case "input":
					if v := strings.TrimSpace(getHTMLAttr(n, "value")); strings.Contains(strings.ToLower(v), "http") {
						bonus := 40
						if getHTMLAttr(n, "data-rss-copy-url") != "" || hasHTMLAttr(n, "readonly") {
							bonus = 60
						}
						addCand(v, bonus)
					}
				case "textarea":
					var sb strings.Builder
					for c := n.FirstChild; c != nil; c = c.NextSibling {
						if c.Type == html.TextNode {
							sb.WriteString(c.Data)
						}
					}
					for _, m := range reRSSURLInText.FindAllString(sb.String(), -1) {
						addCand(m, 55)
					}
				case "a":
					if href := strings.TrimSpace(getHTMLAttr(n, "href")); href != "" && href != "#" {
						addCand(href, 35)
					}
				}
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
		}
		walk(doc)
	}

	// 兜底扫页面明文（部分旧版 NexusPHP 直接在 <td> 文本中输出 RSS URL 而不加 <a>）
	for _, m := range reRSSURLInText.FindAllString(htmlBody, -1) {
		addCand(m, 20)
	}

	var (
		hasBest bool
		best    rssCandidate
	)
	for _, cand := range seen {
		if !hasBest || isBetterRSSCandidate(cand, best) {
			best = cand
			hasBest = true
		}
	}
	if !hasBest {
		return ""
	}
	return best.url
}

func discoverNexusPHPRSS(ctx context.Context, client *http.Client, baseURL string, in RSSDiscoverInput, allowed map[string]struct{}) RSSDiscoverResult {
	rssPagePath := "getrss.php"
	var confParams map[string]any
	if len(in.RSSLinkConf) > 0 {
		if u, ok := in.RSSLinkConf["url"].(string); ok && strings.TrimSpace(u) != "" {
			rssPagePath = strings.TrimLeft(strings.TrimSpace(u), "/")
		}
		if pm, ok := in.RSSLinkConf["params"].(map[string]any); ok {
			confParams = pm
		}
	}
	getRSSURL := baseURL + "/" + rssPagePath
	if strings.HasPrefix(strings.ToLower(rssPagePath), "http://") || strings.HasPrefix(strings.ToLower(rssPagePath), "https://") {
		getRSSURL = rssPagePath
	}

	sessCli := buildSessionHTTPClient(client)
	cookie := SanitizeCookieHeader(in.Site.Cookie)
	ua := in.Site.UA

	code, hdrs, body, finalURL, err := doSitePageRequest(ctx, sessCli, http.MethodGet, getRSSURL, cookie, ua, baseURL+"/", "", nil)
	if err != nil {
		return RSSDiscoverResult{Reason: fmt.Sprintf("访问 %s 失败: %v", rssPagePath, err)}
	}
	if IsUnderChallengeHTML(code, hdrs, body) {
		return RSSDiscoverResult{Reason: "访问 RSS 生成页命中人机验证拦截"}
	}
	if code < 200 || code >= 300 {
		return RSSDiscoverResult{Reason: fmt.Sprintf("访问 %s 返回 HTTP %d", rssPagePath, code)}
	}
	if DetectSiteLoginStateHTML(body) == SiteLoginFormDetected {
		return RSSDiscoverResult{Reason: "站点 Cookie 已失效（跳转至登录页）"}
	}

	forms := parseHTMLForms(body)
	var rssForm *parsedHTMLForm
	for i := range forms {
		if isNexusRSSForm(forms[i]) {
			rssForm = &forms[i]
			break
		}
	}
	if rssForm == nil {
		// 若 GET 页面本身已直接展示带 key 的 RSS 链接则提取；否则不盲猜
		if direct := extractBestRSSURLFromHTML(body, finalURL, allowed); direct != "" {
			if upgraded := buildUpgradedFullRSSURL(direct, allowed); upgraded != "" {
				if ok, _ := verifyRSSFeedEndpoint(ctx, sessCli, upgraded, cookie, ua, getRSSURL); ok {
					return RSSDiscoverResult{
						RSSURL:      upgraded,
						Strategy:    "nexusphp_direct_upgraded",
						VerifiedXML: true,
					}
				}
			}
			return RSSDiscoverResult{RSSURL: direct, Strategy: "nexusphp_direct"}
		}
		return RSSDiscoverResult{Reason: "未在 RSS 页面识别到标准生成表单，已安全跳过"}
	}

	// 情况 A：客户端 JS 即时拼接型表单（如 OurBits：无 submit 按钮、含 passkey 控件且页面脚本拼 torrentrss.php）
	if rssForm.HasPasskey && !rssForm.HasSubmit && strings.Contains(strings.ToLower(body), "torrentrss.php") {
		formVals := buildNexusRSSFormValues(*rssForm, confParams, false)
		formVals.Set("passkey", rssForm.PasskeyVal)
		formVals.Set("linktype", "dl")
		origin := baseURL
		if finalURL != nil && finalURL.Scheme != "" && finalURL.Host != "" {
			origin = finalURL.Scheme + "://" + finalURL.Host
		}
		cand := origin + "/torrentrss.php?" + formVals.Encode()
		if IsValidDiscoveredRSSURL(cand, allowed) {
			ok, verifyReason := verifyRSSFeedEndpoint(ctx, sessCli, cand, cookie, ua, getRSSURL)
			if ok {
				return RSSDiscoverResult{
					RSSURL:      cand,
					Strategy:    "nexusphp_client_form",
					VerifiedXML: true,
				}
			}
			return RSSDiscoverResult{Reason: "表单拼接 RSS 实测未通过: " + verifyReason}
		}
		return RSSDiscoverResult{Reason: "表单拼接 RSS 未通过合法性校验"}
	}

	// 情况 B：服务端 POST 表单提交（覆盖绝大多数 NexusPHP 及魔改站，含 CSRF token 透传）
	postURL := getRSSURL
	if strings.TrimSpace(rssForm.Action) != "" && finalURL != nil {
		if rel, perr := url.Parse(strings.TrimSpace(rssForm.Action)); perr == nil {
			resolved := finalURL.ResolveReference(rel)
			if isHostAllowedForRSS(resolved.Hostname(), allowed) {
				postURL = resolved.String()
			}
		}
	}
	origin := baseURL
	if finalURL != nil && finalURL.Scheme != "" && finalURL.Host != "" {
		origin = finalURL.Scheme + "://" + finalURL.Host
	}
	ref := getRSSURL
	if finalURL != nil {
		ref = finalURL.String()
	}

	// 优先不勾选任何分类（按 NexusPHP 规范即订阅全站所有资源）；仅当响应未给出链接且表单存在 cat* 时重试全选分类
	attempts := []bool{false}
	hasCatFields := false
	for _, inp := range rssForm.Inputs {
		if inp.Type == "checkbox" && reNexusCatName.MatchString(strings.ToLower(inp.Name)) {
			hasCatFields = true
			break
		}
	}
	if hasCatFields {
		attempts = append(attempts, true)
	}

	var lastReason string
	for idx, selectAllCats := range attempts {
		// 第二次尝试若表单含 CSRF token，需要重新 GET 页面刷新一次性 token
		curForm := *rssForm
		if idx > 0 {
			for _, inp := range curForm.Inputs {
				if inp.Type == "hidden" && (strings.Contains(strings.ToLower(inp.Name), "token") || strings.Contains(strings.ToLower(inp.Name), "csrf")) {
					c2, h2, b2, _, e2 := doSitePageRequest(ctx, sessCli, http.MethodGet, getRSSURL, cookie, ua, baseURL+"/", "", nil)
					if e2 == nil && c2 >= 200 && c2 < 300 && !IsUnderChallengeHTML(c2, h2, b2) {
						for _, nf := range parseHTMLForms(b2) {
							if isNexusRSSForm(nf) {
								curForm = nf
								break
							}
						}
					}
					break
				}
			}
		}

		postVals := buildNexusRSSFormValues(curForm, confParams, selectAllCats)
		method := http.MethodPost
		if curForm.Method == "get" {
			method = http.MethodGet
		}
		var (
			pCode  int
			pHdrs  http.Header
			pBody  string
			pFinal *url.URL
			pErr   error
		)
		if method == http.MethodGet {
			u, _ := url.Parse(postURL)
			u.RawQuery = postVals.Encode()
			pCode, pHdrs, pBody, pFinal, pErr = doSitePageRequest(ctx, sessCli, http.MethodGet, u.String(), cookie, ua, ref, "", nil)
		} else {
			pCode, pHdrs, pBody, pFinal, pErr = doSitePageRequest(ctx, sessCli, http.MethodPost, postURL, cookie, ua, ref, origin, postVals)
		}
		if pErr != nil {
			lastReason = fmt.Sprintf("提交 RSS 表单失败: %v", pErr)
			break
		}
		if IsUnderChallengeHTML(pCode, pHdrs, pBody) {
			return RSSDiscoverResult{Reason: "提交 RSS 表单命中人机验证拦截"}
		}
		if pCode < 200 || pCode >= 300 {
			lastReason = fmt.Sprintf("提交 RSS 表单返回 HTTP %d", pCode)
			continue
		}
		if DetectSiteLoginStateHTML(pBody) == SiteLoginFormDetected {
			return RSSDiscoverResult{Reason: "提交 RSS 表单时登录态失效"}
		}
		if found := extractBestRSSURLFromHTML(pBody, pFinal, allowed); found != "" {
			strat := "nexusphp_post"
			if len(confParams) > 0 {
				strat = "rss_link_conf"
			}
			return RSSDiscoverResult{
				RSSURL:   found,
				Strategy: strat,
			}
		}
		lastReason = "站点未返回有效 RSS 链接"
	}

	return RSSDiscoverResult{Reason: firstNonEmpty(lastReason, "未能从站点获取标准 RSS 链接")}
}

func discoverTTGRSS(ctx context.Context, client *http.Client, baseURL string, site RuntimeSiteConfig, allowed map[string]struct{}) RSSDiscoverResult {
	sessCli := buildSessionHTTPClient(client)
	cookie := SanitizeCookieHeader(site.Cookie)
	ua := site.UA
	pageURL := baseURL + "/rsstools.php"

	code, hdrs, body, finalURL, err := doSitePageRequest(ctx, sessCli, http.MethodGet, pageURL, cookie, ua, baseURL+"/", "", nil)
	if err != nil {
		return RSSDiscoverResult{Reason: fmt.Sprintf("访问 TTG rsstools.php 失败: %v", err)}
	}
	if IsUnderChallengeHTML(code, hdrs, body) {
		return RSSDiscoverResult{Reason: "访问 TTG rsstools.php 命中人机验证"}
	}
	if code < 200 || code >= 300 {
		return RSSDiscoverResult{Reason: fmt.Sprintf("访问 TTG rsstools.php 返回 HTTP %d", code)}
	}
	if DetectSiteLoginStateHTML(body) == SiteLoginFormDetected {
		return RSSDiscoverResult{Reason: "TTG Cookie 已失效"}
	}

	forms := parseHTMLForms(body)
	var ttgForm *parsedHTMLForm
	for i := range forms {
		if strings.Contains(strings.ToLower(forms[i].Action), "rsstools") {
			ttgForm = &forms[i]
			break
		}
	}
	if ttgForm == nil {
		if direct := extractBestRSSURLFromHTML(body, finalURL, allowed); direct != "" {
			return RSSDiscoverResult{RSSURL: direct, Strategy: "ttg_rsstools"}
		}
		return RSSDiscoverResult{Reason: "未识别到 TTG RSS 生成表单"}
	}

	vals := url.Values{}
	for _, inp := range ttgForm.Inputs {
		if inp.Name == "" || inp.Disabled {
			continue
		}
		low := strings.ToLower(inp.Name)
		switch inp.Type {
		case "hidden":
			vals.Set(inp.Name, inp.Value)
		case "checkbox":
			// TTG rsstools.php 需勾选分类（勾选全部 c<id> 覆盖全资源）
			if reTTGCatField.MatchString(low) {
				v := inp.Value
				if v == "" {
					v = "1"
				}
				vals.Set(inp.Name, v)
			} else if inp.Checked {
				vals.Set(inp.Name, firstNonEmpty(inp.Value, "1"))
			}
		case "radio":
			if inp.Checked {
				vals.Set(inp.Name, inp.Value)
			}
		}
	}
	for _, sel := range ttgForm.Selects {
		if sel.Name == "" {
			continue
		}
		low := strings.ToLower(sel.Name)
		if low == "showrows" || low == "rows" || low == "num" {
			raws := make([]string, 0, len(sel.Options))
			for _, o := range sel.Options {
				raws = append(raws, o.Value)
			}
			if picked := pickPreferredShowRows(raws); picked != "" {
				vals.Set(sel.Name, picked)
				continue
			}
		}
		for _, o := range sel.Options {
			if o.Selected && strings.TrimSpace(o.Value) != "" {
				vals.Set(sel.Name, o.Value)
				break
			}
		}
	}

	target := pageURL
	if u, perr := url.Parse(pageURL); perr == nil {
		u.RawQuery = vals.Encode()
		target = u.String()
	}
	pCode, pHdrs, pBody, pFinal, pErr := doSitePageRequest(ctx, sessCli, http.MethodGet, target, cookie, ua, pageURL, "", nil)
	if pErr != nil {
		return RSSDiscoverResult{Reason: fmt.Sprintf("请求 TTG 生成 RSS 失败: %v", pErr)}
	}
	if IsUnderChallengeHTML(pCode, pHdrs, pBody) || pCode < 200 || pCode >= 300 {
		return RSSDiscoverResult{Reason: fmt.Sprintf("TTG 生成 RSS 返回 HTTP %d", pCode)}
	}
	if found := extractBestRSSURLFromHTML(pBody, pFinal, allowed); found != "" {
		return RSSDiscoverResult{RSSURL: found, Strategy: "ttg_rsstools"}
	}
	return RSSDiscoverResult{Reason: "TTG 未返回有效 putrssde.php 链接"}
}
