package indexer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	xhtml "golang.org/x/net/html"
)

const (
	// MaxSiteMessageContentRunes 单条站内信详情正文最大保留字符数（防通知超长）。
	MaxSiteMessageContentRunes = 600
	// MaxSiteMessageListPerSite 单站单次巡检最多解析的未读消息条数。
	MaxSiteMessageListPerSite = 50
)

// SiteMessage 表示从站点收件箱提取的一条未读站内信。
type SiteMessage struct {
	ID       string    `json:"id,omitempty"`
	Domain   string    `json:"domain"`
	SiteName string    `json:"site_name"`
	Title    string    `json:"title"`
	Sender   string    `json:"sender,omitempty"`
	Time     string    `json:"time,omitempty"`
	Content  string    `json:"content,omitempty"`
	URL      string    `json:"url,omitempty"`
	SentAt   time.Time `json:"-"`
}

// Fingerprint 返回用于去重持久化的稳定指纹：优先站点原生消息 ID，无 ID 时按规范化标题与时间哈希。
func (m SiteMessage) Fingerprint() string {
	dom := NormalizeDomain(m.Domain)
	if id := strings.TrimSpace(m.ID); id != "" {
		return "id:" + dom + ":" + id
	}
	sum := sha256.Sum256([]byte(
		dom + "\x00" +
			strings.TrimSpace(m.Title) + "\x00" +
			strings.TrimSpace(m.Sender) + "\x00" +
			strings.TrimSpace(m.Time),
	))
	return "hash:" + dom + ":" + hex.EncodeToString(sum[:8])
}

// SiteMessageFetchResult 表示单站未读站内信列表只读抓取结果。
type SiteMessageFetchResult struct {
	Messages    []SiteMessage `json:"messages"`
	TotalUnread int           `json:"total_unread"`
	AuthFailed  bool          `json:"auth_failed,omitempty"`
	Unsupported bool          `json:"unsupported,omitempty"`
	SkipReason  string        `json:"skip_reason,omitempty"`
	InboxURL    string        `json:"inbox_url,omitempty"`
}

var (
	rePMQueryID            = regexp.MustCompile(`(?i)[?&](?:id|pmid|convid)=(\d+)`)
	reHTMLUnreadMarker     = regexp.MustCompile(`(?i)(?:unreadpm|pm_unread|mail_new|new_pm|unread\.(?:gif|png|jpg|svg|webp)|class=["'][^"']*\bunread\b[^"']*["']|(?:title|alt)=["'][^"']*(?:未读|未讀|unread|new\s*message)[^"']*["'])`)
	reHTMLReadMarker       = regexp.MustCompile(`(?i)(?:readpm|pm_read|\bread\.(?:gif|png|jpg|svg|webp)|(?:title|alt)=["'][^"']*(?:已读|已讀|\bread\b)[^"']*["'])`)
	reHTMLDateTime         = regexp.MustCompile(`\b(20\d{2}[-/]\d{1,2}[-/]\d{1,2}(?:[T\s]\d{1,2}:\d{2}(?::\d{2})?)?)\b`)
	reSiteMsgBlockBreak    = regexp.MustCompile(`(?is)</?(?:br|p|div|li|tr|h[1-6]|blockquote|hr)\b[^>]*>`)
	reLikelyHTMLTag        = regexp.MustCompile(`(?i)</?(?:br|p|div|span|a|b|strong|i|em|u|ul|ol|li|table|thead|tbody|tr|td|th|h[1-6]|blockquote|pre|code|hr|img|font|center|fieldset|legend|section|article|script|style)\b[^>]*>`)
	reBBCodeURLWithLabel   = regexp.MustCompile(`(?is)\[url=([^\]]+)\](.*?)\[/url\]`)
	reBBCodeSimpleTag      = regexp.MustCompile(`(?is)\[/?(?:b|i|u|s|color|size|font|center|left|right|quote|code|spoiler|img|url)(?:=[^\]]*)?\]`)
	reMultiBlankLines      = regexp.MustCompile(`\n{3,}`)
	reInlineSpaces         = regexp.MustCompile(`[ \t\f\v]+`)
	reSensitiveQueryKV     = regexp.MustCompile(`(?i)([?&](?:passkey|authkey|token|apikey|api_key|cookie|sign|secret|key|torrent_pass|rsskey|downhash)=)[^&\s"'<>]+`)
	reSensitiveHeaderLine  = regexp.MustCompile(`(?i)\b(cookie|authorization|x-api-key)\s*[:=]\s*[^\r\n,;]+`)
	reNoUnreadMessagesHint = regexp.MustCompile(`(?i)(?:没有短讯|沒有短訊|没有未读|沒有未讀|暂无消息|暫無消息|no\s+unread\s+messages?|no\s+messages?\s+found|收件箱为空|收件箱為空)`)
)

// SanitizeSiteURL 脱敏站点链接中的敏感查询参数（如 passkey / token / apikey）。
func SanitizeSiteURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return reSensitiveQueryKV.ReplaceAllString(s, "$1***")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	q := u.Query()
	changed := false
	for k := range q {
		lk := strings.ToLower(strings.TrimSpace(k))
		switch lk {
		case "passkey", "authkey", "token", "apikey", "api_key", "cookie", "sign", "secret", "key", "torrent_pass", "rsskey", "downhash":
			q.Del(k)
			changed = true
		}
	}
	if changed {
		u.RawQuery = q.Encode()
	}
	return u.String()
}

// SanitizeSiteAlertText 脱敏站点错误原因或消息文本中的敏感 URL 参数与凭据头。
func SanitizeSiteAlertText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reSensitiveQueryKV.ReplaceAllString(s, "$1***")
	s = reSensitiveHeaderLine.ReplaceAllString(s, "$1: ***")
	return s
}

// FetchUnreadMessages 以只读方式抓取单个站点的未读站内信列表（绝不在此阶段请求 viewmessage 标已读）。
func (e *UserDataEngine) FetchUnreadMessages(ctx context.Context, cli *http.Client, site *ResolvedSite) (*SiteMessageFetchResult, error) {
	if site == nil {
		return nil, fmt.Errorf("站点配置为空")
	}
	if site.Def.Public {
		return &SiteMessageFetchResult{}, nil
	}
	if strings.TrimSpace(site.Runtime.Cookie) == "" &&
		strings.TrimSpace(site.Runtime.APIKey) == "" &&
		strings.TrimSpace(site.Runtime.Token) == "" {
		return &SiteMessageFetchResult{}, nil
	}
	cli = e.resolveClient(ctx, cli, site)
	reqCtx, cancel := context.WithTimeout(ctx, SiteRequestTimeout(site))
	defer cancel()

	schema := strings.ToLower(strings.TrimSpace(firstNonEmpty(site.Def.Schema, "NexusPhp")))
	switch schema {
	case "mtorrent":
		return e.fetchMTeamUnreadMessages(reqCtx, cli, site)
	case "sunnypt":
		return e.fetchSunnyPTUnreadMessages(reqCtx, cli, site)
	case "gazelle":
		return e.fetchGazelleUnreadMessages(reqCtx, cli, site)
	case "unit3d":
		return e.fetchUnit3DUnreadMessages(reqCtx, cli, site)
	case "rousipro", "hdarea", "piggo", "fluxtorrent", "colapt":
		if res, ok, err := e.tryFetchJSONAPIUnreadMessages(reqCtx, cli, site); ok {
			return res, err
		}
		if strings.TrimSpace(site.Runtime.Cookie) == "" {
			return &SiteMessageFetchResult{}, nil
		}
		return e.fetchNexusPHPUnreadMessages(reqCtx, cli, site)
	default:
		return e.fetchNexusPHPUnreadMessages(reqCtx, cli, site)
	}
}

// FetchMessageDetail 拉取单条站内信的正文详情（仅应对确认要推送的新增未读消息调用）。
func (e *UserDataEngine) FetchMessageDetail(ctx context.Context, cli *http.Client, site *ResolvedSite, msg SiteMessage) (string, error) {
	if strings.TrimSpace(msg.Content) != "" {
		return sanitizeMessageContent(msg.Content), nil
	}
	if site == nil || strings.TrimSpace(msg.URL) == "" {
		return "", nil
	}
	cli = e.resolveClient(ctx, cli, site)
	reqCtx, cancel := context.WithTimeout(ctx, SiteRequestTimeout(site))
	defer cancel()

	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	base := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	schema := strings.ToLower(strings.TrimSpace(firstNonEmpty(site.Def.Schema, "NexusPhp")))

	if schema == "gazelle" && strings.TrimSpace(msg.ID) != "" && base != "" {
		convURL := base + "/ajax.php?action=inbox&type=viewconv&id=" + url.QueryEscape(strings.TrimSpace(msg.ID))
		return e.fetchGazelleConvDetail(reqCtx, cli, site, convURL)
	}

	if !isSameSiteMessageURL(base, dom, msg.URL) {
		return "", fmt.Errorf("站内信详情链接与站点域名不匹配，已拒绝访问")
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, msg.URL, nil)
	if err != nil {
		return "", err
	}
	applySiteMessageHeaders(req, site, false)
	resp, err := cli.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if rerr != nil {
		return "", rerr
	}
	body = decodeHTMLBytesToUTF8(body, resp.Header.Get("Content-Type"), site.Def.Encoding)
	if resp.StatusCode != http.StatusOK ||
		(resp.Request != nil && IsLoginRedirectURL(resp.Request.URL)) ||
		looksLikeLoginRedirect(string(body)) {
		return "", nil
	}
	if resp.Request != nil && resp.Request.URL != nil {
		finalURLStr := resp.Request.URL.String()
		if !isSameSiteMessageURL(base, dom, finalURLStr) {
			return "", nil
		}
		if isRedirectedToSiteHome(msg.URL, resp.Request.URL) {
			return "", nil
		}
	}
	return extractNexusPHPMessageDetailDecoded(body), nil
}

func (e *UserDataEngine) fetchMTeamUnreadMessages(ctx context.Context, cli *http.Client, site *ResolvedSite) (*SiteMessageFetchResult, error) {
	apiKey := strings.TrimSpace(firstNonEmpty(site.Runtime.APIKey, site.Runtime.Token))
	if apiKey == "" {
		return &SiteMessageFetchResult{}, nil
	}
	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	siteName := firstNonEmpty(site.Runtime.Name, site.Def.Name, dom)
	siteBase := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	apiBase := strings.TrimRight(firstNonEmpty(site.Def.APIURL, "https://api."+dom+"/api"), "/")
	endpoint := apiBase + "/msg/search"
	inboxURL := ""
	if siteBase != "" {
		inboxURL = siteBase + "/message"
	}

	payloads := []map[string]any{
		{"pageNumber": 1, "pageSize": 20, "type": "INBOX"},
		{"pageNumber": 1, "pageSize": 20},
	}
	var lastErr error
	for _, pl := range payloads {
		rawBody, _ := json.Marshal(pl)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(rawBody))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("x-api-key", apiKey)
		req.Header.Set("User-Agent", firstNonEmpty(site.Runtime.UA, "MoviePilot-Neo-Go/2.0"))

		resp, err := cli.Do(req)
		if err != nil {
			return nil, err
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		_ = resp.Body.Close()
		if rerr != nil {
			return nil, rerr
		}
		body = decodeHTMLBytesToUTF8(body, resp.Header.Get("Content-Type"), site.Def.Encoding)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			if e.verifyMTeamAPIKeyHealthy(ctx, cli, site, apiBase, apiKey) {
				return &SiteMessageFetchResult{
					Unsupported: true,
					SkipReason:  "M-Team API Key 无站内信接口权限，已跳过",
					InboxURL:    inboxURL,
				}, nil
			}
			return &SiteMessageFetchResult{AuthFailed: true, InboxURL: inboxURL}, fmt.Errorf("M-Team 鉴权失效（HTTP %d）", resp.StatusCode)
		}
		if resp.StatusCode == http.StatusNotFound {
			return &SiteMessageFetchResult{
				Unsupported: true,
				SkipReason:  "站点未开放站内信接口",
				InboxURL:    inboxURL,
			}, nil
		}
		if resp.StatusCode >= 400 {
			lastErr = fmt.Errorf("M-Team 站内信接口返回 HTTP %d", resp.StatusCode)
			continue
		}
		msgs, code, perr := ParseMTeamMessagesJSON(body, dom, siteName, inboxURL)
		if perr != nil {
			lastErr = perr
			continue
		}
		if code != "" && code != "0" {
			if code == "401" || code == "403" {
				// M-Team 开放 API Key 默认仅授权种子与个人资料接口，调用 /msg/search 会返回 code=401 Access Denied；
				// 交叉探测 /member/profile 确认 API Key 有效时视为接口不支持而非凭据失效，严防误熔断！
				if e.verifyMTeamAPIKeyHealthy(ctx, cli, site, apiBase, apiKey) {
					return &SiteMessageFetchResult{
						Unsupported: true,
						SkipReason:  "M-Team API Key 无站内信接口权限，已跳过",
						InboxURL:    inboxURL,
					}, nil
				}
				return &SiteMessageFetchResult{AuthFailed: true, InboxURL: inboxURL}, fmt.Errorf("M-Team 返回鉴权错误码 %s", code)
			}
			lastErr = fmt.Errorf("M-Team 返回业务码 %s", code)
			continue
		}
		return &SiteMessageFetchResult{
			Messages:    msgs,
			TotalUnread: len(msgs),
			InboxURL:    inboxURL,
		}, nil
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return &SiteMessageFetchResult{InboxURL: inboxURL}, nil
}

// verifyMTeamAPIKeyHealthy 通过 /member/profile 交叉验证 M-Team API Key 是否仍然有效，
// 用于区分「开放 API Key 不支持 /msg/search」与「API Key 真失效」，避免误熔断。
func (e *UserDataEngine) verifyMTeamAPIKeyHealthy(ctx context.Context, cli *http.Client, site *ResolvedSite, apiBase, apiKey string) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/member/profile", nil)
	if err != nil {
		return false
	}
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", firstNonEmpty(site.Runtime.UA, "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"))
	resp, err := cli.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if rerr != nil {
		return false
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return false
	}
	return jsonStr(root, "code") == "0"
}

// ParseMTeamMessagesJSON 解析 M-Team /api/msg/search 返回 JSON 并仅筛选未读消息。
func ParseMTeamMessagesJSON(body []byte, dom, siteName, inboxURL string) ([]SiteMessage, string, error) {
	var root map[string]any
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, "", err
	}
	code := jsonStr(root, "code")
	if code != "" && code != "0" {
		return nil, code, nil
	}
	var items []any
	switch d := root["data"].(type) {
	case map[string]any:
		if arr, ok := d["data"].([]any); ok {
			items = arr
		} else if arr, ok := d["list"].([]any); ok {
			items = arr
		} else if arr, ok := d["records"].([]any); ok {
			items = arr
		}
	case []any:
		items = d
	}
	out := make([]SiteMessage, 0)
	for _, it := range items {
		row, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if !isJSONMessageUnread(row) {
			continue
		}
		title := strings.TrimSpace(html.UnescapeString(jsonStr(row, "title", "subject")))
		content := sanitizeMessageContent(jsonStr(row, "context", "content", "body", "message"))
		if title == "" && content == "" {
			continue
		}
		if title == "" {
			title = truncateRunes(content, 40)
		}
		timeStr := strings.TrimSpace(jsonStr(row, "createdDate", "created_at", "added", "time"))
		sender := strings.TrimSpace(jsonStr(row, "senderUsername", "senderName", "sender", "from"))
		if sender == "0" {
			sender = "系统"
		}
		id := strings.TrimSpace(jsonStr(row, "id", "msgId"))
		out = append(out, SiteMessage{
			ID:       id,
			Domain:   NormalizeDomain(dom),
			SiteName: siteName,
			Title:    title,
			Sender:   sender,
			Time:     timeStr,
			Content:  content,
			URL:      SanitizeSiteURL(inboxURL),
			SentAt:   parseSiteMessageTime(timeStr),
		})
		if len(out) >= MaxSiteMessageListPerSite {
			break
		}
	}
	return out, code, nil
}

func (e *UserDataEngine) fetchGazelleUnreadMessages(ctx context.Context, cli *http.Client, site *ResolvedSite) (*SiteMessageFetchResult, error) {
	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	siteName := firstNonEmpty(site.Runtime.Name, site.Def.Name, dom)
	base := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	if base == "" {
		return &SiteMessageFetchResult{}, nil
	}
	inboxURL := base + "/inbox.php"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/ajax.php?action=inbox&type=inbox&sort=unread", nil)
	if err != nil {
		return nil, err
	}
	applySiteMessageHeaders(req, site, true)
	if site.Runtime.APIKey != "" {
		req.Header.Set("Authorization", site.Runtime.APIKey)
	}
	resp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if rerr != nil {
		return nil, rerr
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return &SiteMessageFetchResult{AuthFailed: true, InboxURL: inboxURL}, fmt.Errorf("站点鉴权失效（HTTP %d）", resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("Gazelle 站内信接口返回 HTTP %d", resp.StatusCode)
	}
	var root struct {
		Status   string `json:"status"`
		Response struct {
			Messages []map[string]any `json:"messages"`
		} `json:"response"`
	}
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, err
	}
	out := make([]SiteMessage, 0)
	for _, row := range root.Response.Messages {
		if !isJSONMessageUnread(row) {
			continue
		}
		convID := strings.TrimSpace(jsonStr(row, "convId", "id"))
		title := strings.TrimSpace(html.UnescapeString(jsonStr(row, "subject", "title")))
		sender := strings.TrimSpace(jsonStr(row, "username", "sender"))
		timeStr := strings.TrimSpace(jsonStr(row, "date", "created_at"))
		msgURL := inboxURL
		if convID != "" {
			msgURL = base + "/inbox.php?action=viewconv&id=" + url.QueryEscape(convID)
		}
		if title == "" {
			title = "新站内信"
		}
		out = append(out, SiteMessage{
			ID:       convID,
			Domain:   NormalizeDomain(dom),
			SiteName: siteName,
			Title:    title,
			Sender:   sender,
			Time:     timeStr,
			URL:      SanitizeSiteURL(msgURL),
			SentAt:   parseSiteMessageTime(timeStr),
		})
		if len(out) >= MaxSiteMessageListPerSite {
			break
		}
	}
	return &SiteMessageFetchResult{
		Messages:    out,
		TotalUnread: len(out),
		InboxURL:    inboxURL,
	}, nil
}

func (e *UserDataEngine) fetchGazelleConvDetail(ctx context.Context, cli *http.Client, site *ResolvedSite, convURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, convURL, nil)
	if err != nil {
		return "", err
	}
	applySiteMessageHeaders(req, site, true)
	if site.Runtime.APIKey != "" {
		req.Header.Set("Authorization", site.Runtime.APIKey)
	}
	resp, err := cli.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if rerr != nil || resp.StatusCode != http.StatusOK {
		return "", rerr
	}
	if resp.Request != nil && IsLoginRedirectURL(resp.Request.URL) {
		return "", nil
	}
	var root struct {
		Response struct {
			Messages []map[string]any `json:"messages"`
		} `json:"response"`
	}
	if err := json.Unmarshal(body, &root); err != nil || len(root.Response.Messages) == 0 {
		return "", nil
	}
	last := root.Response.Messages[len(root.Response.Messages)-1]
	return sanitizeMessageContent(jsonStr(last, "body", "bbBody", "content")), nil
}

func (e *UserDataEngine) fetchUnit3DUnreadMessages(ctx context.Context, cli *http.Client, site *ResolvedSite) (*SiteMessageFetchResult, error) {
	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	siteName := firstNonEmpty(site.Runtime.Name, site.Def.Name, dom)
	base := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	if base == "" {
		return &SiteMessageFetchResult{}, nil
	}
	inboxURL := base + "/notifications"
	tok := strings.TrimSpace(firstNonEmpty(site.Runtime.APIKey, site.Runtime.Token))
	if tok != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/notifications", nil)
		if err == nil {
			applySiteMessageHeaders(req, site, true)
			req.Header.Set("Authorization", "Bearer "+tok)
			resp, err := cli.Do(req)
			if err == nil {
				body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
					return &SiteMessageFetchResult{AuthFailed: true, InboxURL: inboxURL}, fmt.Errorf("站点鉴权失效（HTTP %d）", resp.StatusCode)
				}
				if rerr == nil && resp.StatusCode == http.StatusOK && strings.HasPrefix(strings.TrimSpace(string(body)), "{") {
					msgs := parseGenericJSONMessages(body, dom, siteName, inboxURL)
					return &SiteMessageFetchResult{Messages: msgs, TotalUnread: len(msgs), InboxURL: inboxURL}, nil
				}
			}
		}
	}
	return &SiteMessageFetchResult{InboxURL: inboxURL}, nil
}

func (e *UserDataEngine) fetchSunnyPTUnreadMessages(ctx context.Context, cli *http.Client, site *ResolvedSite) (*SiteMessageFetchResult, error) {
	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	siteName := firstNonEmpty(site.Runtime.Name, site.Def.Name, dom)
	base := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	apiKey := strings.TrimSpace(site.Runtime.APIKey)
	if apiKey == "" {
		return &SiteMessageFetchResult{InboxURL: base}, nil
	}
	sunnyBase := resolveSunnyPTAPIBase(site)
	if sunnyBase == "" {
		return &SiteMessageFetchResult{InboxURL: base}, fmt.Errorf("SunnyPT 站点缺少有效 API 地址")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sunnyBase+"/messages?unread_only=true&page=1&page_size=100", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", firstNonEmpty(site.Runtime.UA, "MoviePilot-Neo-Go/2.0"))
	req.Header.Set("X-API-Key", apiKey)
	resp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	_ = resp.Body.Close()
	if rerr != nil {
		return nil, rerr
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return &SiteMessageFetchResult{AuthFailed: true, InboxURL: base}, fmt.Errorf("站点鉴权失效（HTTP %d）", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return &SiteMessageFetchResult{InboxURL: base}, fmt.Errorf("SunnyPT 消息接口返回异常（HTTP %d）", resp.StatusCode)
	}
	if authFailed, envErr := checkSunnyPTEnvelope(body); envErr != nil {
		return &SiteMessageFetchResult{AuthFailed: authFailed, InboxURL: base}, envErr
	}
	msgs := parseGenericJSONMessages(body, dom, siteName, base)
	totalUnread := len(msgs)
	var envelope struct {
		Data struct {
			UnreadCount int `json:"unread_count"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &envelope) == nil && envelope.Data.UnreadCount > totalUnread {
		totalUnread = envelope.Data.UnreadCount
	}
	return &SiteMessageFetchResult{Messages: msgs, TotalUnread: totalUnread, InboxURL: base}, nil
}

func (e *UserDataEngine) tryFetchJSONAPIUnreadMessages(ctx context.Context, cli *http.Client, site *ResolvedSite) (*SiteMessageFetchResult, bool, error) {
	tok := strings.TrimSpace(firstNonEmpty(site.Runtime.Token, site.Runtime.APIKey))
	if tok == "" {
		return nil, false, nil
	}
	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	siteName := firstNonEmpty(site.Runtime.Name, site.Def.Name, dom)
	base := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	apiBase := strings.TrimRight(firstNonEmpty(site.Def.APIURL, base), "/")
	if apiBase == "" {
		return nil, false, nil
	}
	endpoint := apiBase + "/api/v1/messages"
	if strings.HasSuffix(apiBase, "/api/v1") || strings.HasSuffix(apiBase, "/v1/api") {
		endpoint = apiBase + "/messages"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?unread=1", nil)
	if err != nil {
		return nil, false, nil
	}
	applySiteMessageHeaders(req, site, true)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("X-API-Key", tok)
	resp, err := cli.Do(req)
	if err != nil {
		return nil, false, nil
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	_ = resp.Body.Close()
	if rerr != nil {
		return nil, false, nil
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return &SiteMessageFetchResult{AuthFailed: true, InboxURL: base}, true, fmt.Errorf("站点鉴权失效（HTTP %d）", resp.StatusCode)
	}
	trimmed := strings.TrimSpace(string(body))
	if resp.StatusCode != http.StatusOK || (!strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[")) {
		return nil, false, nil
	}
	msgs := parseGenericJSONMessages(body, dom, siteName, base)
	return &SiteMessageFetchResult{Messages: msgs, TotalUnread: len(msgs), InboxURL: base}, true, nil
}

func parseGenericJSONMessages(body []byte, dom, siteName, inboxURL string) []SiteMessage {
	var raw any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil
	}
	var items []any
	switch x := raw.(type) {
	case []any:
		items = x
	case map[string]any:
		for _, k := range []string{"data", "messages", "notifications", "items", "list"} {
			if arr, ok := x[k].([]any); ok {
				items = arr
				break
			}
			if sub, ok := x[k].(map[string]any); ok {
				for _, sk := range []string{"data", "items", "list", "messages"} {
					if arr, ok2 := sub[sk].([]any); ok2 {
						items = arr
						break
					}
				}
			}
		}
	}
	out := make([]SiteMessage, 0)
	for _, it := range items {
		row, ok := it.(map[string]any)
		if !ok {
			continue
		}
		if !isJSONMessageUnread(row) {
			continue
		}
		dataNode := row
		if nested, ok := row["data"].(map[string]any); ok {
			dataNode = nested
		}
		title := strings.TrimSpace(html.UnescapeString(firstNonEmpty(
			jsonStr(row, "title", "subject"),
			jsonStr(dataNode, "title", "subject", "heading"),
		)))
		content := sanitizeMessageContent(firstNonEmpty(
			jsonStr(row, "content", "body", "message", "context"),
			jsonStr(dataNode, "body", "message", "content", "text"),
		))
		if title == "" && content == "" {
			continue
		}
		if title == "" {
			title = truncateRunes(content, 40)
		}
		timeStr := strings.TrimSpace(jsonStr(row, "created_at", "createdDate", "time", "date"))
		sender := strings.TrimSpace(firstNonEmpty(
			jsonStr(row, "sender", "sender_name", "from", "username"),
			jsonStr(dataNode, "sender", "from"),
		))
		rawMsgURL := strings.TrimSpace(firstNonEmpty(jsonStr(row, "url", "link"), jsonStr(dataNode, "url", "link")))
		msgURL := inboxURL
		if rawMsgURL != "" {
			if resolved := resolveRelativeSiteURL(inboxURL, rawMsgURL); resolved != "" {
				msgURL = resolved
			} else {
				msgURL = rawMsgURL
			}
		}
		out = append(out, SiteMessage{
			ID:       strings.TrimSpace(jsonStr(row, "id", "uuid")),
			Domain:   NormalizeDomain(dom),
			SiteName: siteName,
			Title:    title,
			Sender:   sender,
			Time:     timeStr,
			Content:  content,
			URL:      SanitizeSiteURL(msgURL),
			SentAt:   parseSiteMessageTime(timeStr),
		})
		if len(out) >= MaxSiteMessageListPerSite {
			break
		}
	}
	return out
}

func (e *UserDataEngine) fetchNexusPHPUnreadMessages(ctx context.Context, cli *http.Client, site *ResolvedSite) (*SiteMessageFetchResult, error) {
	dom := firstNonEmpty(site.Def.Domain, site.Runtime.Domain)
	siteName := firstNonEmpty(site.Runtime.Name, site.Def.Name, dom)
	base := normalizeSiteBaseURL(firstNonEmpty(site.Runtime.URL, site.Def.URL), dom)
	if base == "" {
		return &SiteMessageFetchResult{}, nil
	}
	if strings.TrimSpace(site.Runtime.Cookie) == "" {
		return &SiteMessageFetchResult{}, nil
	}

	inboxURL := base + "/messages.php"
	candidates := []struct {
		url            string
		strictOnlyMark bool
	}{
		{url: base + "/messages.php?action=viewmailbox&box=1&unread=yes", strictOnlyMark: false},
		{url: base + "/messages.php", strictOnlyMark: true},
	}

	var lastErr error
	for idx, cand := range candidates {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, cand.url, nil)
		if err != nil {
			return nil, err
		}
		applySiteMessageHeaders(req, site, false)
		resp, err := cli.Do(req)
		if err != nil {
			return nil, err
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		finalURL := resp.Request.URL
		_ = resp.Body.Close()
		if rerr != nil {
			return nil, rerr
		}
		body = decodeHTMLBytesToUTF8(body, resp.Header.Get("Content-Type"), site.Def.Encoding)
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return &SiteMessageFetchResult{AuthFailed: true, InboxURL: inboxURL}, fmt.Errorf("站点鉴权失效（HTTP %d）", resp.StatusCode)
		}
		if resp.StatusCode == http.StatusNotFound {
			if idx == 0 {
				continue
			}
			return &SiteMessageFetchResult{
				Unsupported: true,
				SkipReason:  "站点未提供标准 messages.php 站内信页",
				InboxURL:    inboxURL,
			}, nil
		}
		if resp.StatusCode >= 400 {
			lastErr = fmt.Errorf("站点站内信页面返回 HTTP %d", resp.StatusCode)
			continue
		}
		if IsLoginRedirectURL(finalURL) || looksLikeLoginRedirect(string(body)) {
			return &SiteMessageFetchResult{AuthFailed: true, InboxURL: inboxURL}, fmt.Errorf("站点返回登录页，Cookie 可能已失效")
		}
		msgs := parseNexusPHPUnreadMessagesHTMLDecoded(body, base, dom, siteName, cand.strictOnlyMark)
		if len(msgs) > 0 || idx == len(candidates)-1 || reNoUnreadMessagesHint.Match(body) || strings.Contains(strings.ToLower(string(body)), "viewmailbox") {
			return &SiteMessageFetchResult{
				Messages:    msgs,
				TotalUnread: len(msgs),
				InboxURL:    inboxURL,
			}, nil
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return &SiteMessageFetchResult{InboxURL: inboxURL}, nil
}

// ParseNexusPHPUnreadMessagesHTML 解析 NexusPHP/TTG/U2 等收件箱 HTML，提取未读站内信列表。
// 当页面混杂已读标记（站点忽略 unread=yes 参数）或 strictOnlyMark=true 时，严格仅保留带未读标记的行，避免误推历史已读消息。
func ParseNexusPHPUnreadMessagesHTML(body []byte, baseURL, dom, siteName string, strictOnlyMark bool) []SiteMessage {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	decoded := decodeHTMLBytesToUTF8(body, "", "")
	return parseNexusPHPUnreadMessagesHTMLDecoded(decoded, baseURL, dom, siteName, strictOnlyMark)
}

func parseNexusPHPUnreadMessagesHTMLDecoded(body []byte, baseURL, dom, siteName string, strictOnlyMark bool) []SiteMessage {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	doc, err := xhtml.Parse(bytes.NewReader(body))
	if err != nil {
		return nil
	}

	type parsedRow struct {
		msg        SiteMessage
		hasUnread  bool
		hasRead    bool
		boldAnchor bool
	}
	var candidates []parsedRow
	anyReadMark := false
	anyUnreadMark := false

	var walkRows func(*xhtml.Node)
	walkRows = func(n *xhtml.Node) {
		if n == nil {
			return
		}
		if n.Type == xhtml.ElementNode {
			if isSiteMessageNoiseNode(n) {
				return
			}
			if strings.EqualFold(n.Data, "tr") {
				cells := directTableRowCells(n)
				// 跳过外层布局行（如包含子 <table> 的 mainouter 行），只处理真正包含消息单元格的数据行
				if len(cells) >= 2 && !rowContainsNestedMessageTable(n) {
					if pr, ok := parseNexusPHPMessageRow(n, cells, baseURL, dom, siteName); ok {
						if pr.hasRead {
							anyReadMark = true
						}
						if pr.hasUnread {
							anyUnreadMark = true
						}
						candidates = append(candidates, parsedRow{
							msg:        pr.msg,
							hasUnread:  pr.hasUnread,
							hasRead:    pr.hasRead,
							boldAnchor: pr.boldAnchor,
						})
					}
					return
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walkRows(c)
		}
	}
	walkRows(doc)

	requireExplicitUnread := strictOnlyMark || anyReadMark || anyUnreadMark
	out := make([]SiteMessage, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		if c.hasRead {
			continue
		}
		if requireExplicitUnread && !c.hasUnread {
			continue
		}
		fp := c.msg.Fingerprint()
		if seen[fp] {
			continue
		}
		seen[fp] = true
		out = append(out, c.msg)
		if len(out) >= MaxSiteMessageListPerSite {
			break
		}
	}
	return out
}

type parsedMessageRowResult struct {
	msg        SiteMessage
	hasUnread  bool
	hasRead    bool
	boldAnchor bool
}

func parseNexusPHPMessageRow(tr *xhtml.Node, cells []*xhtml.Node, baseURL, dom, siteName string) (parsedMessageRowResult, bool) {
	var (
		msgID      string
		title      string
		href       string
		boldAnchor bool
	)

	// 1. 在行内查找站内信详情链接（viewmessage / action=viewconv）
	for _, cell := range cells {
		var findAnchor func(*xhtml.Node) bool
		findAnchor = func(cur *xhtml.Node) bool {
			if cur == nil {
				return false
			}
			if cur.Type == xhtml.ElementNode && strings.EqualFold(cur.Data, "a") {
				rawHref := decodeMessageHref(xhtmlAttr(cur, "href"))
				hl := strings.ToLower(rawHref)
				if strings.Contains(hl, "viewmessage") || strings.Contains(hl, "action=viewconv") {
					txt := strings.TrimSpace(renderInlineReadableText(cur))
					if txt != "" {
						href = rawHref
						title = txt
						boldAnchor = anchorLooksBold(cur)
						if pm := rePMQueryID.FindStringSubmatch(rawHref); len(pm) > 1 {
							msgID = pm[1]
						}
						return true
					}
				}
			}
			for c := cur.FirstChild; c != nil; c = c.NextSibling {
				if findAnchor(c) {
					return true
				}
			}
			return false
		}
		if findAnchor(cell) {
			break
		}
	}
	if title == "" {
		return parsedMessageRowResult{}, false
	}

	// 2. 回退从行内 checkbox 提取消息 ID
	if msgID == "" {
		msgID = findCheckboxNumericID(tr)
	}

	// 3. 判定未读/已读标记
	rowHTML := renderRawNodeHTML(tr)
	rowLower := strings.ToLower(rowHTML)
	hasUnread := reHTMLUnreadMarker.MatchString(rowHTML)
	hasRead := !hasUnread && reHTMLReadMarker.MatchString(rowHTML)
	// 部分站用 <tr class="unread"> 或标题 <b> 且无 read 图标标记未读
	if !hasUnread && !hasRead && (strings.Contains(rowLower, "font-weight:bold") || strings.Contains(rowLower, "font-weight: bold") || boldAnchor) {
		hasUnread = true
	}

	// 4. 提取发件人与时间
	var sender, timeStr string
	for _, cell := range cells {
		cellPlain := strings.TrimSpace(renderInlineReadableText(cell))
		if cellPlain == "" || cellPlain == title || strings.Contains(cellPlain, title) {
			continue
		}
		if timeStr == "" {
			if dt := findDateTimeInNode(cell, cellPlain); dt != "" {
				timeStr = dt
				continue
			}
		}
		if sender == "" && len([]rune(cellPlain)) <= 40 &&
			!strings.EqualFold(cellPlain, "unread") &&
			!strings.EqualFold(cellPlain, "read") &&
			cellPlain != "未读" && cellPlain != "未讀" && cellPlain != "已读" && cellPlain != "已讀" {
			if nodeContainsHrefSubstr(cell, "userdetails.php") ||
				strings.Contains(cellPlain, "系统") || strings.Contains(cellPlain, "系統") ||
				strings.EqualFold(cellPlain, "system") {
				sender = cellPlain
			}
		}
	}

	fullURL := resolveSiteMessageHref(baseURL, href)
	return parsedMessageRowResult{
		msg: SiteMessage{
			ID:       msgID,
			Domain:   NormalizeDomain(dom),
			SiteName: siteName,
			Title:    title,
			Sender:   sender,
			Time:     timeStr,
			URL:      SanitizeSiteURL(fullURL),
			SentAt:   parseSiteMessageTime(timeStr),
		},
		hasUnread:  hasUnread,
		hasRead:    hasRead,
		boldAnchor: boldAnchor,
	}, true
}

// ExtractNexusPHPMessageDetail 从 NexusPHP 站内信详情页 HTML 提取清洗后的纯文本正文。
// 使用 DOM 树按优先级定位正文容器并严格屏蔽顶部导航栏（含经典 <td id="nav_block" class="text">）、
// 页眉/页脚/用户信息栏/登录与回复表单，绝不回退抓整页 <body> 文本。
func ExtractNexusPHPMessageDetail(body []byte) string {
	if len(bytes.TrimSpace(body)) == 0 {
		return ""
	}
	return extractNexusPHPMessageDetailDecoded(decodeHTMLBytesToUTF8(body, "", ""))
}

func extractNexusPHPMessageDetailDecoded(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return ""
	}
	if looksLikeLoginRedirect(string(trimmed)) {
		return ""
	}
	doc, err := xhtml.Parse(bytes.NewReader(trimmed))
	if err != nil {
		return ""
	}
	// 页面呈现登录表单（即使顶部导航包含 torrents.php 链接导致 looksLikeLoginRedirect 未触发）时直接安全降级为空
	if docContainsLoginForm(doc) {
		return ""
	}

	// Priority 1: 显式语义站内信正文容器（div/td/section/article，支持嵌套子元素不截断）
	if picked := extractExplicitMessageBody(doc); picked != "" {
		return cleanMessagePlainText(picked)
	}

	// 定位主内容作用域（如 NexusPHP #outer / .outer 或 <main>），天然隔离顶栏 <td id="nav_block"> 与页脚
	scope, inMainScope := findMessageMainScope(doc)

	// Priority 2: 经典与改版 NexusPHP 站内信详情表格（含键值行与 td.text / td.rowfollow / td[colspan] 变体）
	if picked := extractTableMessageBody(scope, inMainScope); picked != "" {
		return cleanMessagePlainText(picked)
	}

	// Priority 3: 现代改版主题内容卡片（Bootstrap/Tailwind/Laravel 皮肤 card-body / panel-body / article 等）
	if picked := extractModernCardMessageBody(scope); picked != "" {
		return cleanMessagePlainText(picked)
	}

	// Priority 4: 无法定位有效正文容器时安全降级为空正文，严禁回退抓取整页 <body> 或导航栏
	return ""
}

type detailCandidate struct {
	node      *xhtml.Node
	text      string
	score     int
	runeCount int
}

var (
	explicitBodyTokens = map[string]struct{}{
		"message-body":    {},
		"message_body":    {},
		"messagebody":     {},
		"message-content": {},
		"message_content": {},
		"messagecontent":  {},
		"pm-body":         {},
		"pm_body":         {},
		"pmbody":          {},
		"pm-content":      {},
		"pm_content":      {},
		"pmcontent":       {},
		"pm-text":         {},
		"pm_text":         {},
		"msg-body":        {},
		"msg_body":        {},
		"msg-content":     {},
		"msg_content":     {},
		"msg-text":        {},
		"msg_text":        {},
		"mail-body":       {},
		"mail_body":       {},
		"mail-content":    {},
		"mail_content":    {},
		"letter-body":     {},
		"letter_body":     {},
		"letter-content":  {},
		"letter_content":  {},
		"notice-body":     {},
		"notice-content":  {},
	}

	modernCardTokens = map[string]struct{}{
		"card-body":       {},
		"panel-body":      {},
		"box-body":        {},
		"post-content":    {},
		"entry-content":   {},
		"article-content": {},
		"bbcode":          {},
		"markdown-body":   {},
		"rich-text":       {},
	}

	noiseExactIDs = map[string]struct{}{
		"nav":          {},
		"nav_block":    {},
		"navblock":     {},
		"navbar":       {},
		"navigation":   {},
		"mainmenu":     {},
		"menu":         {},
		"topmenu":      {},
		"menubar":      {},
		"subnav":       {},
		"breadcrumb":   {},
		"breadcrumbs":  {},
		"info_block":   {},
		"infoblock":    {},
		"header":       {},
		"head":         {},
		"top":          {},
		"topbar":       {},
		"site-header":  {},
		"site_header":  {},
		"logo":         {},
		"banner":       {},
		"userbar":      {},
		"user_info":    {},
		"userinfo":     {},
		"status_bar":   {},
		"statusbar":    {},
		"footer":       {},
		"foot":         {},
		"copyright":    {},
		"bottom":       {},
		"site-footer":  {},
		"site_footer":  {},
		"sidebar":      {},
		"side":         {},
		"shoutbox":     {},
		"chatbox":      {},
		"pagination":   {},
		"pager":        {},
		"searchbox":    {},
		"search_bar":   {},
		"announcement": {},
		"marquee":      {},
	}

	noiseClassTokens = map[string]struct{}{
		"menu":            {},
		"mainmenu":        {},
		"nav":             {},
		"navbar":          {},
		"navigation":      {},
		"nav-bar":         {},
		"nav-menu":        {},
		"nav-list":        {},
		"nav-tabs":        {},
		"nav-pills":       {},
		"topbar":          {},
		"header":          {},
		"head":            {},
		"site-header":     {},
		"footer":          {},
		"site-footer":     {},
		"copyright":       {},
		"sidebar":         {},
		"breadcrumb":      {},
		"breadcrumbs":     {},
		"pagination":      {},
		"pager":           {},
		"info_block":      {},
		"infoblock":       {},
		"userbar":         {},
		"userinfo":        {},
		"shoutbox":        {},
		"chatbox":         {},
		"toolbar":         {},
		"btn-group":       {},
		"btn-toolbar":     {},
		"sr-only":         {},
		"visually-hidden": {},
		"hidden":          {},
		"d-none":          {},
	}

	// PT 站点顶部主导航常见入口路径（用于 DOM 链接结构识别导航栏）
	siteMainNavPaths = []string{
		"index.php",
		"forums.php",
		"torrents.php",
		"offers.php",
		"upload.php",
		"subtitles.php",
		"usercp.php",
		"users.php",
		"topten.php",
		"log.php",
		"rules.php",
		"faq.php",
		"staff.php",
		"mybonus.php",
		"attendance.php",
		"donate.php",
		"viewsnatches.php",
		"shoutbox.php",
		"chat.php",
		"fun.php",
		"polls.php",
		"requests.php",
	}

	// 顶部导航菜单常见词条（去除内部空格后匹配，如 "首 页" -> "首页"）
	siteMainNavWords = map[string]struct{}{
		"首页":        {},
		"首頁":        {},
		"论坛":        {},
		"論壇":        {},
		"种子":        {},
		"種子":        {},
		"候选":        {},
		"候選":        {},
		"发布":        {},
		"發布":        {},
		"上传":        {},
		"上傳":        {},
		"字幕":        {},
		"控制面板":      {},
		"个人中心":      {},
		"會員":        {},
		"会员":        {},
		"排行榜":       {},
		"日志":        {},
		"日誌":        {},
		"聊天":        {},
		"聊天室":       {},
		"规则":        {},
		"規則":        {},
		"常见问题":      {},
		"常見問題":      {},
		"管理组":       {},
		"管理組":       {},
		"魔力":        {},
		"魔力值":       {},
		"签到":        {},
		"簽到":        {},
		"求种":        {},
		"求種":        {},
		"捐赠":        {},
		"捐贈":        {},
		"特别区":       {},
		"特別區":       {},
		"兴趣组":       {},
		"home":      {},
		"forums":    {},
		"forum":     {},
		"torrents":  {},
		"offers":    {},
		"upload":    {},
		"subtitles": {},
		"usercp":    {},
		"users":     {},
		"topten":    {},
		"top10":     {},
		"log":       {},
		"logs":      {},
		"chat":      {},
		"rules":     {},
		"faq":       {},
		"staff":     {},
		"bonus":     {},
		"requests":  {},
		"donate":    {},
	}

	bodyRowHeadLabels = map[string]struct{}{
		"内容":      {},
		"內容":      {},
		"正文":      {},
		"短讯内容":    {},
		"短訊內容":    {},
		"消息内容":    {},
		"訊息內容":    {},
		"站内信内容":   {},
		"信件内容":    {},
		"message": {},
		"content": {},
		"body":    {},
		"text":    {},
		"pm":      {},
	}

	metaRowHeadLabels = map[string]struct{}{
		"发件人":     {},
		"發件人":     {},
		"来自":      {},
		"來自":      {},
		"收件人":     {},
		"主题":      {},
		"主題":      {},
		"标题":      {},
		"標題":      {},
		"时间":      {},
		"時間":      {},
		"发送时间":    {},
		"發送時間":    {},
		"日期":      {},
		"状态":      {},
		"狀態":      {},
		"操作":      {},
		"from":    {},
		"sender":  {},
		"to":      {},
		"subject": {},
		"title":   {},
		"sent":    {},
		"date":    {},
		"time":    {},
		"status":  {},
		"action":  {},
	}

	actionBarWords = map[string]struct{}{
		"回复":         {},
		"回覆":         {},
		"删除":         {},
		"刪除":         {},
		"转发":         {},
		"轉發":         {},
		"标记未读":       {},
		"标为未读":       {},
		"标记为未读":      {},
		"標記未讀":       {},
		"举报":         {},
		"舉報":         {},
		"返回":         {},
		"返回收件箱":      {},
		"收件箱":        {},
		"发件箱":        {},
		"上一封":        {},
		"下一封":        {},
		"下一条":        {},
		"上一条":        {},
		"关闭":         {},
		"reply":      {},
		"delete":     {},
		"forward":    {},
		"unread":     {},
		"markunread": {},
		"report":     {},
		"back":       {},
		"inbox":      {},
		"outbox":     {},
		"prev":       {},
		"next":       {},
		"close":      {},
	}
)

func extractExplicitMessageBody(doc *xhtml.Node) string {
	var best detailCandidate
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n == nil {
			return
		}
		if n.Type == xhtml.ElementNode {
			if isSiteMessageNoiseNode(n) {
				return
			}
			if isExplicitBodyElement(n) && !hasDescendantMatch(n, isExplicitBodyElement) && !containsInteractiveTextInput(n) {
				txt := renderMessageNodeText(n)
				if !isRejectedDetailCandidate(n, txt) {
					rc := len([]rune(txt))
					score := 100
					if hasClassToken(n, "message-body", "message_body", "message-content", "message_content", "pm-content", "pm-body") {
						score += 10
					}
					if score > best.score || (score == best.score && rc > best.runeCount) {
						best = detailCandidate{node: n, text: txt, score: score, runeCount: rc}
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return best.text
}

func isExplicitBodyElement(n *xhtml.Node) bool {
	if n == nil || n.Type != xhtml.ElementNode {
		return false
	}
	switch strings.ToLower(n.Data) {
	case "div", "td", "section", "article", "p", "dd":
	default:
		return false
	}
	if id := strings.ToLower(strings.TrimSpace(xhtmlAttr(n, "id"))); id != "" {
		if _, ok := explicitBodyTokens[id]; ok {
			return true
		}
	}
	for _, tok := range nodeClassTokens(n) {
		if _, ok := explicitBodyTokens[tok]; ok {
			return true
		}
	}
	return false
}

func findMessageMainScope(doc *xhtml.Node) (*xhtml.Node, bool) {
	// 1. 优先经典 NexusPHP 主内容区 #outer / .outer（与 #nav_block 平级分离）
	if n := findFirstNonNoiseNode(doc, func(cur *xhtml.Node) bool {
		id := strings.ToLower(strings.TrimSpace(xhtmlAttr(cur, "id")))
		return id == "outer" || hasClassToken(cur, "outer")
	}); n != nil {
		return n, true
	}
	// 2. HTML5 <main>
	if n := findFirstNonNoiseNode(doc, func(cur *xhtml.Node) bool {
		return strings.EqualFold(cur.Data, "main")
	}); n != nil {
		return n, true
	}
	// 3. 常见主内容容器 ID
	if n := findFirstNonNoiseNode(doc, func(cur *xhtml.Node) bool {
		id := strings.ToLower(strings.TrimSpace(xhtmlAttr(cur, "id")))
		switch id {
		case "main", "content", "main-content", "main_content", "page-content", "page_content":
			return !containsDirectNavList(cur)
		}
		return false
	}); n != nil {
		return n, true
	}
	// 4. 回退 <body>
	if n := findFirstElementByTag(doc, "body"); n != nil {
		return n, false
	}
	return doc, false
}

func extractTableMessageBody(scope *xhtml.Node, inMainScope bool) string {
	var best detailCandidate

	var walkTables func(*xhtml.Node)
	walkTables = func(n *xhtml.Node) {
		if n == nil {
			return
		}
		if n.Type == xhtml.ElementNode {
			if isSiteMessageNoiseNode(n) {
				return
			}
			if strings.EqualFold(n.Data, "table") {
				evaluateMessageTable(n, inMainScope, &best)
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walkTables(c)
		}
	}
	walkTables(scope)
	return best.text
}

func evaluateMessageTable(tbl *xhtml.Node, inMainScope bool, best *detailCandidate) {
	rows := directTableRows(tbl)
	if len(rows) == 0 {
		return
	}

	hasMsgCtx := tableHasMessageDetailContext(tbl, rows)
	seenMetaOrHeaderRow := false

	for _, tr := range rows {
		if isSiteMessageNoiseNode(tr) {
			continue
		}
		cells := directTableRowCells(tr)
		if len(cells) == 0 {
			continue
		}

		// P2a: 键值对行（例如 <tr><td class="rowhead">内容</td><td class="rowfollow">正文...</td></tr>）
		if len(cells) >= 2 {
			label := normalizeFieldLabel(renderInlineReadableText(cells[0]))
			if _, isBodyLabel := bodyRowHeadLabels[label]; isBodyLabel {
				valCell := cells[1]
				if !isSiteMessageNoiseNode(valCell) && !containsInteractiveTextInput(valCell) {
					txt := renderMessageNodeText(valCell)
					if !isRejectedDetailCandidate(valCell, txt) {
						score := 150
						if inMainScope {
							score += 20
						}
						if hasMsgCtx {
							score += 20
						}
						if hasClassToken(valCell, "text", "rowfollow") {
							score += 10
						}
						updateBestCandidate(best, valCell, txt, score)
					}
				}
				continue
			}
			if _, isMetaLabel := metaRowHeadLabels[label]; isMetaLabel {
				seenMetaOrHeaderRow = true
				continue
			}
		}

		// 判定该行是否为 colhead / 标题元信息行
		rowIsHeader := false
		for _, cell := range cells {
			if strings.EqualFold(cell.Data, "th") || hasClassToken(cell, "colhead") {
				rowIsHeader = true
				break
			}
		}
		if rowIsHeader {
			seenMetaOrHeaderRow = true
			continue
		}

		// P2b: 评估该行直接 <td> 候选
		for _, td := range cells {
			if !strings.EqualFold(td.Data, "td") {
				continue
			}
			if isSiteMessageNoiseNode(td) || containsInteractiveTextInput(td) {
				continue
			}
			// 跳过包裹了更内层 <td class="text"> 或完整导航结构的布局壳子
			if hasDescendantMatch(td, func(sub *xhtml.Node) bool {
				return strings.EqualFold(sub.Data, "td") && hasClassToken(sub, "text") && !isSiteMessageNoiseNode(sub)
			}) {
				continue
			}

			isTextClass := hasClassToken(td, "text")
			isRowFollow := hasClassToken(td, "rowfollow")
			isContentHintClass := hasClassToken(td, "content", "message", "pm", "embedded")
			colspan := parseIntAttr(td, "colspan")

			// 若不具备 td.text，则必须位于具备站内信详情上下文的表格中，防止误抓普通排版/公告单元格
			if !isTextClass {
				if !hasMsgCtx {
					continue
				}
				if !isRowFollow && !isContentHintClass && colspan < 2 && !seenMetaOrHeaderRow {
					continue
				}
			}

			// 若某单元格自身包着一个带站内信上下文的内层 <table>（说明当前 td 是外层 layout td.embedded 等），跳过外层壳
			if !isTextClass && hasDescendantMatch(td, func(sub *xhtml.Node) bool {
				return strings.EqualFold(sub.Data, "table") && tableHasMessageDetailContext(sub, directTableRows(sub))
			}) {
				continue
			}

			txt := renderMessageNodeText(td)
			if isRejectedDetailCandidate(td, txt) {
				continue
			}
			// 跳过单行短元信息（如 "发件人：系统" 或纯时间戳）
			if looksLikeSingleMetaLine(txt) {
				seenMetaOrHeaderRow = true
				continue
			}

			score := 0
			if inMainScope {
				score += 30
			}
			if isTextClass {
				score += 45
			}
			if hasMsgCtx {
				score += 35
			}
			if seenMetaOrHeaderRow {
				score += 25
			}
			if colspan >= 2 {
				score += 15
			}
			if isRowFollow {
				score += 15
			}
			updateBestCandidate(best, td, txt, score)
		}
	}
}

func extractModernCardMessageBody(scope *xhtml.Node) string {
	var best detailCandidate
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n == nil {
			return
		}
		if n.Type == xhtml.ElementNode {
			if isSiteMessageNoiseNode(n) {
				return
			}
			if isModernCardElement(n) && !hasDescendantMatch(n, isModernCardElement) && !containsInteractiveTextInput(n) {
				txt := renderMessageNodeText(n)
				if !isRejectedDetailCandidate(n, txt) && !looksLikeSingleMetaLine(txt) {
					score := 60
					if strings.EqualFold(n.Data, "article") || hasClassToken(n, "post-content", "entry-content", "article-content", "bbcode", "markdown-body") {
						score += 15
					}
					if nodeHasMessageSiblingHeader(n) {
						score += 25
					}
					updateBestCandidate(&best, n, txt, score)
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(scope)
	return best.text
}

func isModernCardElement(n *xhtml.Node) bool {
	if n == nil || n.Type != xhtml.ElementNode {
		return false
	}
	tag := strings.ToLower(n.Data)
	if tag == "article" {
		return true
	}
	if tag != "div" && tag != "section" {
		return false
	}
	for _, tok := range nodeClassTokens(n) {
		if _, ok := modernCardTokens[tok]; ok {
			return true
		}
	}
	return false
}

func nodeHasMessageSiblingHeader(n *xhtml.Node) bool {
	if n == nil || n.Parent == nil {
		return false
	}
	for s := n.PrevSibling; s != nil; s = s.PrevSibling {
		if s.Type != xhtml.ElementNode {
			continue
		}
		if hasClassToken(s, "card-header", "panel-heading", "box-header", "message-header", "pm-header") ||
			strings.EqualFold(s.Data, "h1") || strings.EqualFold(s.Data, "h2") || strings.EqualFold(s.Data, "h3") {
			txt := renderInlineReadableText(s)
			if reHTMLDateTime.MatchString(txt) ||
				strings.Contains(txt, "发件人") || strings.Contains(txt, "發件人") ||
				strings.Contains(txt, "主题") || strings.Contains(txt, "短讯") ||
				strings.Contains(strings.ToLower(txt), "from") || strings.Contains(strings.ToLower(txt), "subject") {
				return true
			}
		}
	}
	return false
}

func updateBestCandidate(best *detailCandidate, n *xhtml.Node, text string, score int) {
	rc := len([]rune(text))
	if score > best.score || (score == best.score && rc > best.runeCount) {
		*best = detailCandidate{
			node:      n,
			text:      text,
			score:     score,
			runeCount: rc,
		}
	}
}

func tableHasMessageDetailContext(tbl *xhtml.Node, rows []*xhtml.Node) bool {
	if tbl == nil {
		return false
	}
	// 检查表内是否存在 colhead / 键值元信息 / 日期时间 / 发件人链接 / 回复删除操作
	for _, tr := range rows {
		cells := directTableRowCells(tr)
		if len(cells) >= 2 {
			lbl := normalizeFieldLabel(renderInlineReadableText(cells[0]))
			if _, ok := bodyRowHeadLabels[lbl]; ok {
				return true
			}
			if _, ok := metaRowHeadLabels[lbl]; ok {
				return true
			}
		}
		for _, cell := range cells {
			if hasClassToken(cell, "colhead") {
				return true
			}
			if nodeContainsHrefSubstr(cell, "userdetails.php") ||
				nodeContainsHrefSubstr(cell, "action=reply") ||
				nodeContainsHrefSubstr(cell, "deletemessage") ||
				nodeContainsHrefSubstr(cell, "action=forward") ||
				nodeContainsHrefSubstr(cell, "action=delete") {
				return true
			}
			plain := renderInlineReadableText(cell)
			if reHTMLDateTime.MatchString(plain) && (strings.Contains(plain, "发送") || strings.Contains(plain, "發送") || strings.Contains(plain, "由") || strings.Contains(plain, "发件人") || strings.Contains(strings.ToLower(plain), "sent")) {
				return true
			}
		}
		if rowHasMessageActionSubmit(tr) {
			return true
		}
	}
	return false
}

func rowHasMessageActionSubmit(tr *xhtml.Node) bool {
	found := false
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n == nil || found {
			return
		}
		if n.Type == xhtml.ElementNode {
			tag := strings.ToLower(n.Data)
			if tag == "input" || tag == "button" {
				val := strings.ToLower(strings.TrimSpace(firstNonEmpty(xhtmlAttr(n, "value"), renderInlineReadableText(n))))
				for _, kw := range []string{"回复", "回覆", "删除", "刪除", "转发", "轉發", "reply", "delete", "forward"} {
					if strings.Contains(val, kw) {
						found = true
						return
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(tr)
	return found
}

// isSiteMessageNoiseNode 判断 DOM 节点及其子树是否属于明确的页面非正文噪声（导航栏/页眉/页脚/用户信息栏/纯登录或回复表单）。
func isSiteMessageNoiseNode(n *xhtml.Node) bool {
	if n == nil || n.Type != xhtml.ElementNode {
		return false
	}
	tag := strings.ToLower(n.Data)
	switch tag {
	case "script", "style", "noscript", "template", "iframe", "svg", "canvas",
		"head", "title", "meta", "link",
		"nav", "header", "footer", "aside",
		"textarea", "select", "option", "button", "input", "datalist":
		return true
	}

	role := strings.ToLower(strings.TrimSpace(xhtmlAttr(n, "role")))
	switch role {
	case "navigation", "banner", "contentinfo", "menubar", "menu", "search", "complementary":
		return true
	}

	style := strings.ToLower(strings.ReplaceAll(xhtmlAttr(n, "style"), " ", ""))
	if strings.Contains(style, "display:none") || strings.Contains(style, "visibility:hidden") {
		return true
	}

	if id := strings.ToLower(strings.TrimSpace(xhtmlAttr(n, "id"))); id != "" {
		if _, ok := noiseExactIDs[id]; ok {
			return true
		}
		for _, sub := range []string{"nav_block", "mainmenu", "info_block", "navbar", "site-header", "site-footer", "breadcrumb", "shoutbox"} {
			if strings.Contains(id, sub) {
				return true
			}
		}
	}

	for _, tok := range nodeClassTokens(n) {
		if _, ok := noiseClassTokens[tok]; ok {
			return true
		}
	}

	// 纯登录 / 搜索 / 独立回复表单整块剥离；但保留包裹站内信详情表格的 <form> 容器（仅跳过其内部交互控件）
	if tag == "form" {
		action := strings.ToLower(strings.TrimSpace(xhtmlAttr(n, "action")))
		if strings.Contains(action, "takelogin") ||
			strings.Contains(action, "login") ||
			strings.Contains(action, "logout") ||
			strings.Contains(action, "torrents.php") ||
			strings.Contains(action, "search") {
			return true
		}
		if hasDescendantMatch(n, func(sub *xhtml.Node) bool {
			return strings.EqualFold(sub.Data, "input") && strings.EqualFold(xhtmlAttr(sub, "type"), "password")
		}) {
			return true
		}
		// 独立快速回复表单（含 textarea 但内部不包含展示型消息表格单元格）整块跳过
		if hasDescendantMatch(n, func(sub *xhtml.Node) bool {
			return strings.EqualFold(sub.Data, "textarea")
		}) && !formWrapsMessageDisplayTable(n) {
			return true
		}
	}

	return false
}

func formWrapsMessageDisplayTable(form *xhtml.Node) bool {
	return hasDescendantMatch(form, func(sub *xhtml.Node) bool {
		if !strings.EqualFold(sub.Data, "td") {
			return false
		}
		if containsInteractiveTextInput(sub) {
			return false
		}
		return hasClassToken(sub, "text", "colhead", "rowfollow")
	})
}

func containsInteractiveTextInput(n *xhtml.Node) bool {
	return hasDescendantMatch(n, func(sub *xhtml.Node) bool {
		tag := strings.ToLower(sub.Data)
		if tag == "textarea" {
			return true
		}
		if tag == "input" {
			tp := strings.ToLower(strings.TrimSpace(xhtmlAttr(sub, "type")))
			return tp == "" || tp == "text" || tp == "password" || tp == "email" || tp == "search"
		}
		return false
	})
}

func containsDirectNavList(n *xhtml.Node) bool {
	return hasDescendantMatch(n, func(sub *xhtml.Node) bool {
		if strings.EqualFold(sub.Data, "nav") {
			return true
		}
		id := strings.ToLower(strings.TrimSpace(xhtmlAttr(sub, "id")))
		return id == "mainmenu" || id == "nav_block" || hasClassToken(sub, "mainmenu")
	})
}

func isRejectedDetailCandidate(n *xhtml.Node, text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return true
	}
	if containsDirectNavList(n) {
		return true
	}
	if looksLikeNavigationNode(n, trimmed) {
		return true
	}
	if looksLikeActionBarText(trimmed) {
		return true
	}
	if looksLikeUserInfoBar(trimmed) {
		return true
	}
	if looksLikeUnreadBanner(n, trimmed) {
		return true
	}
	if looksLikeFooterOrCopyright(trimmed) {
		return true
	}
	return false
}

func docContainsLoginForm(doc *xhtml.Node) bool {
	return hasDescendantMatch(doc, func(n *xhtml.Node) bool {
		if !strings.EqualFold(n.Data, "form") {
			return false
		}
		action := strings.ToLower(strings.TrimSpace(xhtmlAttr(n, "action")))
		hasPassword := hasDescendantMatch(n, func(sub *xhtml.Node) bool {
			return strings.EqualFold(sub.Data, "input") && strings.EqualFold(xhtmlAttr(sub, "type"), "password")
		})
		if hasPassword {
			return true
		}
		return strings.Contains(action, "takelogin") || strings.HasSuffix(action, "/login") || action == "login.php"
	})
}

func looksLikeFooterOrCopyright(plain string) bool {
	if len([]rune(plain)) > 160 {
		return false
	}
	lower := strings.ToLower(plain)
	for _, kw := range []string{"all rights reserved", "powered by nexusphp", "powered by ", "copyright ©", "版权所有", "版權所有", "icp备", "icp備"} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

// looksLikeNavigationNode 双重识别站点导航栏（即使无 id="nav_block" / <nav> 也能拦截）：
// 1. DOM 链接特征：命中 >= 4 个不同 PT 主导航路径且链接文字占容器文本比例高；
// 2. 纯文本特征：按分隔符拆词后命中 >= 5 个导航词条且占比 >= 55%。
func looksLikeNavigationNode(n *xhtml.Node, plain string) bool {
	totalNoSpace := countNonSpaceRunes(plain)
	if totalNoSpace == 0 {
		return true
	}

	// 检测 1: DOM 导航链接密度
	if n != nil {
		matchedNavPaths := make(map[string]struct{})
		linkChars := 0
		var walkLinks func(*xhtml.Node)
		walkLinks = func(cur *xhtml.Node) {
			if cur == nil {
				return
			}
			if cur.Type == xhtml.ElementNode {
				if isSiteMessageNoiseNode(cur) {
					return
				}
				if strings.EqualFold(cur.Data, "a") {
					href := strings.ToLower(strings.TrimSpace(xhtmlAttr(cur, "href")))
					linkText := renderInlineReadableText(cur)
					linkChars += countNonSpaceRunes(linkText)
					for _, p := range siteMainNavPaths {
						if strings.Contains(href, p) {
							matchedNavPaths[p] = struct{}{}
							break
						}
					}
					return
				}
			}
			for c := cur.FirstChild; c != nil; c = c.NextSibling {
				walkLinks(c)
			}
		}
		walkLinks(n)
		if len(matchedNavPaths) >= 4 && float64(linkChars)/float64(totalNoSpace) >= 0.55 {
			return true
		}
	}

	// 检测 2: 纯文本导航词条密度（兼容 "首 页 / 论坛 / 种子 / ..." 中间插空格写法）
	tokens := splitNavTokens(plain)
	if len(tokens) >= 5 {
		navTokenCount := 0
		navChars := 0
		for _, tok := range tokens {
			compact := compactTokenForNavMatch(tok)
			if compact == "" {
				continue
			}
			if _, ok := siteMainNavWords[compact]; ok {
				navTokenCount++
				navChars += len([]rune(compact))
			}
		}
		if navTokenCount >= 5 && float64(navChars)/float64(totalNoSpace) >= 0.50 {
			return true
		}
	}

	return false
}

func splitNavTokens(s string) []string {
	// 先按行与明显导航分隔符拆分；若单行内无分隔符，再按 2+ 空格或单空格合并拆词（把 "首 页" 这类单字空格先合起来）
	replaced := strings.NewReplacer("/", "\n", "|", "\n", "·", "\n", "•", "\n", "｜", "\n", "\t", "\n").Replace(s)
	lines := strings.Split(replaced, "\n")
	var out []string
	for _, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		// 若一行中含多个以空白分隔的短词（例如 "首 页 论坛 种子 候选 发布 字幕 控制面板"）
		parts := strings.Fields(ln)
		if len(parts) <= 1 {
			out = append(out, ln)
			continue
		}
		// 合并相邻的单个 CJK 字符（如 "首" + "页" -> "首页", "论" + "坛" -> "论坛"）
		for i := 0; i < len(parts); i++ {
			cur := parts[i]
			if i+1 < len(parts) && len([]rune(cur)) == 1 && len([]rune(parts[i+1])) == 1 {
				merged := strings.ToLower(cur + parts[i+1])
				if _, ok := siteMainNavWords[merged]; ok {
					out = append(out, merged)
					i++
					continue
				}
			}
			out = append(out, cur)
		}
	}
	return out
}

func compactTokenForNavMatch(tok string) string {
	s := strings.ToLower(strings.TrimSpace(tok))
	s = strings.Trim(s, "[]()（）【】<>·•-|/:：,，。")
	s = strings.ReplaceAll(s, " ", "")
	return s
}

func looksLikeActionBarText(plain string) bool {
	if len([]rune(plain)) > 60 {
		return false
	}
	tokens := splitNavTokens(plain)
	if len(tokens) == 0 {
		return true
	}
	matched := 0
	for _, tok := range tokens {
		c := compactTokenForNavMatch(tok)
		if c == "" {
			continue
		}
		if _, ok := actionBarWords[c]; ok {
			matched++
		} else {
			return false
		}
	}
	return matched > 0
}

func looksLikeUserInfoBar(plain string) bool {
	if len([]rune(plain)) > 260 {
		return false
	}
	hits := 0
	for _, kw := range []string{"欢迎回来", "歡迎回來", "分享率", "上传量", "上傳量", "下载量", "下載量", "当前做种", "當前做種", "魔力值", "退出", "收件箱"} {
		if strings.Contains(plain, kw) {
			hits++
		}
	}
	return hits >= 3
}

func looksLikeUnreadBanner(n *xhtml.Node, plain string) bool {
	if len([]rune(plain)) > 60 {
		return false
	}
	lower := strings.ToLower(plain)
	if (strings.Contains(plain, "新短讯") || strings.Contains(plain, "新短訊") || strings.Contains(plain, "新消息") || strings.Contains(lower, "new message")) &&
		(strings.Contains(plain, "点击查看") || strings.Contains(plain, "點擊查看") || strings.Contains(plain, "你有") || strings.Contains(lower, "click here")) {
		if n == nil || nodeContainsHrefSubstr(n, "messages.php") {
			return true
		}
	}
	return false
}

func looksLikeSingleMetaLine(plain string) bool {
	if strings.Contains(plain, "\n") || len([]rune(plain)) > 100 {
		return false
	}
	t := strings.TrimSpace(plain)
	if reHTMLDateTime.MatchString(t) {
		if len([]rune(t)) <= 25 {
			return true
		}
		lower := strings.ToLower(t)
		if (strings.Contains(t, "由") && (strings.Contains(t, "发送") || strings.Contains(t, "發送"))) ||
			strings.Contains(t, "来自") || strings.Contains(t, "來自") ||
			strings.Contains(t, "发件人") || strings.Contains(t, "發件人") ||
			strings.Contains(t, "发送于") || strings.Contains(t, "發送於") ||
			strings.Contains(lower, "from:") || strings.Contains(lower, "sent:") {
			return true
		}
	}
	if len([]rune(t)) <= 50 {
		for _, prefix := range []string{"发件人：", "发件人:", "發件人：", "主题：", "主题:", "标题：", "标题:", "时间：", "时间:", "发送时间：", "From:", "Subject:", "Sent:", "Date:"} {
			if strings.HasPrefix(t, prefix) {
				return true
			}
		}
	}
	return false
}

func renderMessageNodeText(root *xhtml.Node) string {
	if root == nil {
		return ""
	}
	var b strings.Builder
	inPre := false

	writeBreak := func() {
		cur := b.String()
		if len(cur) == 0 || strings.HasSuffix(cur, "\n") {
			return
		}
		b.WriteByte('\n')
	}

	var walk func(*xhtml.Node, bool)
	walk = func(n *xhtml.Node, isRoot bool) {
		if n == nil {
			return
		}
		switch n.Type {
		case xhtml.TextNode:
			txt := strings.ReplaceAll(n.Data, "\u00a0", " ")
			if inPre {
				b.WriteString(txt)
				return
			}
			txt = strings.ReplaceAll(txt, "\r\n", " ")
			txt = strings.ReplaceAll(txt, "\r", " ")
			txt = strings.ReplaceAll(txt, "\n", " ")
			txt = reInlineSpaces.ReplaceAllString(txt, " ")
			if strings.TrimSpace(txt) == "" {
				// 仅在前后已有非换行字符时保留单个空格，防英文/标签间粘连
				cur := b.String()
				if len(cur) > 0 && !strings.HasSuffix(cur, " ") && !strings.HasSuffix(cur, "\n") {
					b.WriteByte(' ')
				}
				return
			}
			b.WriteString(txt)
		case xhtml.ElementNode:
			if !isRoot && isSiteMessageNoiseNode(n) {
				return
			}
			tag := strings.ToLower(n.Data)
			if tag == "br" || tag == "hr" {
				writeBreak()
				return
			}
			isBlock := isMessageBlockTag(tag)
			isQuote := tag == "blockquote" || tag == "fieldset" || hasClassToken(n, "quote", "bbcode-quote")
			if !isRoot && (isBlock || isQuote) {
				writeBreak()
			}
			if !isRoot && (tag == "td" || tag == "th") {
				cur := b.String()
				if len(cur) > 0 && !strings.HasSuffix(cur, " ") && !strings.HasSuffix(cur, "\n") {
					b.WriteByte(' ')
				}
			}
			prevPre := inPre
			if tag == "pre" {
				inPre = true
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c, false)
			}
			inPre = prevPre
			if !isRoot && (isBlock || isQuote) {
				writeBreak()
			}
		case xhtml.DocumentNode:
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c, false)
			}
		}
	}

	walk(root, true)
	return normalizeRenderedLines(b.String())
}

func isMessageBlockTag(tag string) bool {
	switch tag {
	case "p", "div", "li", "tr", "h1", "h2", "h3", "h4", "h5", "h6", "blockquote", "pre", "fieldset", "legend", "dt", "dd", "section", "article", "ul", "ol":
		return true
	default:
		return false
	}
}

func normalizeRenderedLines(raw string) string {
	s := strings.ReplaceAll(raw, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, ln := range lines {
		t := strings.TrimSpace(reInlineSpaces.ReplaceAllString(ln, " "))
		if t != "" {
			cleaned = append(cleaned, t)
		}
	}
	return strings.Join(cleaned, "\n")
}

func renderInlineReadableText(n *xhtml.Node) string {
	if n == nil {
		return ""
	}
	var b strings.Builder
	var walk func(*xhtml.Node)
	walk = func(cur *xhtml.Node) {
		if cur == nil {
			return
		}
		switch cur.Type {
		case xhtml.TextNode:
			txt := strings.ReplaceAll(cur.Data, "\u00a0", " ")
			b.WriteString(txt)
		case xhtml.ElementNode:
			tag := strings.ToLower(cur.Data)
			if tag == "script" || tag == "style" || tag == "noscript" {
				return
			}
			if tag == "br" {
				b.WriteByte(' ')
				return
			}
			for c := cur.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
		}
	}
	walk(n)
	return strings.TrimSpace(reInlineSpaces.ReplaceAllString(strings.ReplaceAll(strings.ReplaceAll(b.String(), "\r", " "), "\n", " "), " "))
}

func renderRawNodeHTML(n *xhtml.Node) string {
	if n == nil {
		return ""
	}
	var buf bytes.Buffer
	_ = xhtml.Render(&buf, n)
	return buf.String()
}

func xhtmlAttr(n *xhtml.Node, key string) string {
	if n == nil {
		return ""
	}
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func nodeClassTokens(n *xhtml.Node) []string {
	raw := strings.TrimSpace(xhtmlAttr(n, "class"))
	if raw == "" {
		return nil
	}
	fields := strings.Fields(strings.ToLower(raw))
	return fields
}

func hasClassToken(n *xhtml.Node, want ...string) bool {
	tokens := nodeClassTokens(n)
	if len(tokens) == 0 {
		return false
	}
	for _, tok := range tokens {
		for _, w := range want {
			if tok == w {
				return true
			}
		}
	}
	return false
}

func parseIntAttr(n *xhtml.Node, key string) int {
	v := strings.TrimSpace(xhtmlAttr(n, key))
	if v == "" {
		return 0
	}
	i, err := strconv.Atoi(v)
	if err != nil {
		return 0
	}
	return i
}

func directTableRows(tbl *xhtml.Node) []*xhtml.Node {
	var rows []*xhtml.Node
	for c := tbl.FirstChild; c != nil; c = c.NextSibling {
		if c.Type != xhtml.ElementNode {
			continue
		}
		tag := strings.ToLower(c.Data)
		switch tag {
		case "tr":
			rows = append(rows, c)
		case "tbody", "thead", "tfoot":
			for sub := c.FirstChild; sub != nil; sub = sub.NextSibling {
				if sub.Type == xhtml.ElementNode && strings.EqualFold(sub.Data, "tr") {
					rows = append(rows, sub)
				}
			}
		}
	}
	return rows
}

func directTableRowCells(tr *xhtml.Node) []*xhtml.Node {
	var cells []*xhtml.Node
	for c := tr.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == xhtml.ElementNode && (strings.EqualFold(c.Data, "td") || strings.EqualFold(c.Data, "th")) {
			cells = append(cells, c)
		}
	}
	return cells
}

func rowContainsNestedMessageTable(tr *xhtml.Node) bool {
	return hasDescendantMatch(tr, func(sub *xhtml.Node) bool {
		if !strings.EqualFold(sub.Data, "tr") {
			return false
		}
		return nodeContainsHrefSubstr(sub, "viewmessage") || nodeContainsHrefSubstr(sub, "action=viewconv")
	})
}

func findFirstNonNoiseNode(root *xhtml.Node, pred func(*xhtml.Node) bool) *xhtml.Node {
	var found *xhtml.Node
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n == nil || found != nil {
			return
		}
		if n.Type == xhtml.ElementNode {
			if isSiteMessageNoiseNode(n) {
				return
			}
			if pred(n) {
				found = n
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return found
}

func findFirstElementByTag(root *xhtml.Node, tag string) *xhtml.Node {
	var found *xhtml.Node
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n == nil || found != nil {
			return
		}
		if n.Type == xhtml.ElementNode && strings.EqualFold(n.Data, tag) {
			found = n
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(root)
	return found
}

func hasDescendantMatch(root *xhtml.Node, pred func(*xhtml.Node) bool) bool {
	if root == nil {
		return false
	}
	found := false
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n == nil || found {
			return
		}
		if n.Type == xhtml.ElementNode && pred(n) {
			found = true
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	for c := root.FirstChild; c != nil; c = c.NextSibling {
		walk(c)
	}
	return found
}

func nodeContainsHrefSubstr(root *xhtml.Node, substr string) bool {
	target := strings.ToLower(substr)
	return hasDescendantMatch(root, func(sub *xhtml.Node) bool {
		if !strings.EqualFold(sub.Data, "a") {
			return false
		}
		return strings.Contains(strings.ToLower(xhtmlAttr(sub, "href")), target)
	})
}

func anchorLooksBold(a *xhtml.Node) bool {
	if a == nil {
		return false
	}
	style := strings.ToLower(strings.ReplaceAll(xhtmlAttr(a, "style"), " ", ""))
	if strings.Contains(style, "font-weight:bold") || strings.Contains(style, "font-weight:700") {
		return true
	}
	return hasDescendantMatch(a, func(sub *xhtml.Node) bool {
		return strings.EqualFold(sub.Data, "b") || strings.EqualFold(sub.Data, "strong")
	})
}

func findCheckboxNumericID(tr *xhtml.Node) string {
	var id string
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n == nil || id != "" {
			return
		}
		if n.Type == xhtml.ElementNode && strings.EqualFold(n.Data, "input") && strings.EqualFold(xhtmlAttr(n, "type"), "checkbox") {
			val := strings.TrimSpace(xhtmlAttr(n, "value"))
			if val != "" {
				allDigit := true
				for _, r := range val {
					if r < '0' || r > '9' {
						allDigit = false
						break
					}
				}
				if allDigit {
					id = val
					return
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(tr)
	return id
}

func findDateTimeInNode(cell *xhtml.Node, cellPlain string) string {
	var found string
	var walk func(*xhtml.Node)
	walk = func(n *xhtml.Node) {
		if n == nil || found != "" {
			return
		}
		if n.Type == xhtml.ElementNode {
			for _, attrKey := range []string{"title", "datetime", "data-time"} {
				if v := xhtmlAttr(n, attrKey); v != "" {
					if dm := reHTMLDateTime.FindStringSubmatch(v); len(dm) > 1 {
						found = strings.TrimSpace(dm[1])
						return
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(cell)
	if found != "" {
		return found
	}
	if dm := reHTMLDateTime.FindStringSubmatch(cellPlain); len(dm) > 1 {
		return strings.TrimSpace(dm[1])
	}
	return ""
}

func normalizeFieldLabel(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimRight(s, ":：")
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "\u00a0", "")
	return s
}

func countNonSpaceRunes(s string) int {
	n := 0
	for _, r := range s {
		if r != ' ' && r != '\t' && r != '\n' && r != '\r' && r != '\u00a0' {
			n++
		}
	}
	return n
}

func decodeMessageHref(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	// xhtml.Parse 已解码标准实体；若站点二次转义（如 &amp;id=），最多补解一次
	if strings.Contains(s, "&amp;") || strings.Contains(s, "&#") {
		s = html.UnescapeString(s)
	}
	return strings.TrimSpace(s)
}

func resolveSiteMessageHref(baseURL, href string) string {
	h := decodeMessageHref(href)
	if h == "" {
		return ""
	}
	if strings.HasPrefix(h, "?") {
		if bu, err := url.Parse(strings.TrimSpace(baseURL)); err == nil && bu.Scheme != "" && bu.Host != "" {
			if bu.Path == "" || bu.Path == "/" {
				if strings.Contains(strings.ToLower(h), "viewconv") {
					h = "/inbox.php" + h
				} else {
					h = "/messages.php" + h
				}
			}
		}
	}
	return resolveRelativeSiteURL(baseURL, h)
}

func isRedirectedToSiteHome(origURL string, finalURL *url.URL) bool {
	if finalURL == nil {
		return false
	}
	ou, err := url.Parse(strings.TrimSpace(origURL))
	if err != nil {
		return false
	}
	origPath := strings.ToLower(strings.TrimSpace(ou.Path))
	finalPath := strings.ToLower(strings.TrimSpace(finalURL.Path))
	if origPath == "" || origPath == "/" || origPath == "/index.php" {
		return false
	}
	if (finalPath == "" || finalPath == "/" || finalPath == "/index.php") &&
		!strings.Contains(strings.ToLower(finalURL.RawQuery), "viewmessage") &&
		!strings.Contains(strings.ToLower(finalURL.RawQuery), "viewconv") {
		return true
	}
	return false
}

func htmlBlockToReadableText(fragment string) string {
	s := reScriptStyle.ReplaceAllString(fragment, " ")
	s = reSiteMsgBlockBreak.ReplaceAllString(s, "\n")
	s = reHTMLTags.ReplaceAllString(s, "")
	s = html.UnescapeString(s)
	s = strings.ReplaceAll(s, "\u00a0", " ")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	cleaned := make([]string, 0, len(lines))
	for _, ln := range lines {
		t := strings.TrimSpace(ln)
		if t != "" {
			cleaned = append(cleaned, t)
		}
	}
	return strings.Join(cleaned, "\n")
}

func sanitizeMessageContent(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if reLikelyHTMLTag.MatchString(s) {
		s = htmlBlockToReadableText(s)
	} else {
		s = html.UnescapeString(s)
	}
	return cleanMessagePlainText(s)
}

func cleanMessagePlainText(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reBBCodeURLWithLabel.ReplaceAllString(s, "$2")
	s = reBBCodeSimpleTag.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = reMultiBlankLines.ReplaceAllString(s, "\n\n")
	s = SanitizeSiteAlertText(s)
	return truncateRunes(strings.TrimSpace(s), MaxSiteMessageContentRunes)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= maxRunes {
		return s
	}
	return strings.TrimSpace(string(rs[:maxRunes])) + "…"
}

func isJSONMessageUnread(row map[string]any) bool {
	if v, ok := row["unread"]; ok && v != nil {
		return parseJSONTruth(v)
	}
	if v, ok := row["isUnread"]; ok && v != nil {
		return parseJSONTruth(v)
	}
	if v, ok := row["read_at"]; ok {
		return v == nil || strings.TrimSpace(fmt.Sprintf("%v", v)) == ""
	}
	if v, ok := row["readAt"]; ok {
		return v == nil || strings.TrimSpace(fmt.Sprintf("%v", v)) == ""
	}
	if v, ok := row["isRead"]; ok && v != nil {
		return !parseJSONTruth(v)
	}
	if v, ok := row["read"]; ok && v != nil {
		return !parseJSONTruth(v)
	}
	if v, ok := row["status"]; ok && v != nil {
		st := strings.ToLower(strings.TrimSpace(fmt.Sprintf("%v", v)))
		if st == "unread" || st == "new" || st == "0" {
			return true
		}
		if st == "read" || st == "1" {
			return false
		}
	}
	// 无明确已读字段时默认视为未读（上游已按 unread 过滤）
	return true
}

func parseJSONTruth(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case string:
		s := strings.ToLower(strings.TrimSpace(x))
		return s == "true" || s == "1" || s == "yes" || s == "unread"
	default:
		return false
	}
}

func parseSiteMessageTime(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	s = strings.ReplaceAll(s, "/", "-")
	layouts := []string{
		time.RFC3339,
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02T15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t
		}
	}
	return time.Time{}
}

func applySiteMessageHeaders(req *http.Request, site *ResolvedSite, preferJSON bool) {
	ua := firstNonEmpty(site.Runtime.UA, "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("User-Agent", ua)
	if preferJSON {
		req.Header.Set("Accept", "application/json,text/plain,*/*")
	} else {
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	}
	if ck := strings.TrimSpace(site.Runtime.Cookie); ck != "" {
		req.Header.Set("Cookie", ck)
	}
}

func resolveRelativeSiteURL(baseURL, href string) string {
	h := strings.TrimSpace(href)
	if h == "" {
		return ""
	}
	if strings.HasPrefix(h, "http://") || strings.HasPrefix(h, "https://") {
		return h
	}
	base, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return ""
	}
	ref, err := url.Parse(h)
	if err != nil {
		return ""
	}
	return base.ResolveReference(ref).String()
}

func isSameSiteMessageURL(baseURL, domainHint, targetURL string) bool {
	tu, err := url.Parse(strings.TrimSpace(targetURL))
	if err != nil || tu.Host == "" {
		return false
	}
	scheme := strings.ToLower(tu.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	targetNorm := NormalizeDomain(tu.Hostname())
	if targetNorm == "" {
		return false
	}
	if domNorm := NormalizeDomain(domainHint); domNorm != "" && (targetNorm == domNorm || strings.HasSuffix(targetNorm, "."+domNorm)) {
		return true
	}
	if bu, err := url.Parse(strings.TrimSpace(baseURL)); err == nil && bu.Host != "" {
		baseNorm := NormalizeDomain(bu.Hostname())
		if baseNorm != "" && (targetNorm == baseNorm || strings.HasSuffix(targetNorm, "."+baseNorm)) {
			return true
		}
	}
	return false
}
