package api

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
	"unicode"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
)

func (s *Server) registerSiteAndSearchRoutes() {
	// /api/v1/site/*
	s.mux.HandleFunc("GET /api/v1/site", s.RequireAdmin(s.handleListSites))
	s.mux.HandleFunc("GET /api/v1/site/{$}", s.RequireAdmin(s.handleListSites))
	s.mux.HandleFunc("POST /api/v1/site", s.RequireInteractiveAdmin(s.handleCreateSite))
	s.mux.HandleFunc("POST /api/v1/site/{$}", s.RequireInteractiveAdmin(s.handleCreateSite))
	s.mux.HandleFunc("PUT /api/v1/site", s.RequireInteractiveAdmin(s.handleUpdateSite))
	s.mux.HandleFunc("PUT /api/v1/site/{$}", s.RequireInteractiveAdmin(s.handleUpdateSite))
	s.mux.HandleFunc("DELETE /api/v1/site/{id}", s.RequireInteractiveAdmin(s.handleDeleteSite))
	s.mux.HandleFunc("GET /api/v1/site/auth", s.RequireAdmin(s.handleGetSiteAuth))
	s.mux.HandleFunc("POST /api/v1/site/auth", s.RequireInteractiveAdmin(s.handlePostSiteAuth))
	s.mux.HandleFunc("POST /api/v1/site/auth/reverify", s.RequireInteractiveAdmin(s.handleReverifySiteAuth))
	s.mux.HandleFunc("GET /api/v1/site/test/{id}", s.RequireAdmin(s.handleTestSite))
	s.mux.HandleFunc("GET /api/v1/site/statistic", s.RequireAdmin(s.handleSiteStatistics))
	s.mux.HandleFunc("GET /api/v1/site/rss", s.RequireAdmin(s.handleListRssSites))
	s.mux.HandleFunc("GET /api/v1/site/userdata/latest", s.RequireAdmin(s.handleSiteUserDataLatest))
	s.mux.HandleFunc("POST /api/v1/site/userdata/refresh", s.RequireAdmin(s.handleSiteUserDataRefresh))
	s.mux.HandleFunc("POST /api/v1/site/messages/check", s.RequireAdmin(s.handleSiteMessagesCheck))
	s.mux.HandleFunc("POST /api/v1/site/cookiecloud", s.RequireInteractiveAdmin(s.handleSiteCookieCloudSync))
	s.mux.HandleFunc("POST /api/v1/site/{id}/cookiecloud-blacklist", s.RequireInteractiveAdmin(s.handleSiteCookieCloudBlacklist))
	s.mux.HandleFunc("POST /api/v1/site/circuit/reset", s.RequireInteractiveAdmin(s.handleSiteCircuitReset))
	s.mux.HandleFunc("GET /api/v1/site/domain/{domain}", s.RequireAdmin(s.handleGetSiteByDomain))

	// /api/v1/search/*
	s.mux.HandleFunc("GET /api/v1/search/last", s.RequireUser(s.handleSearchLast))
	s.mux.HandleFunc("GET /api/v1/search/title", s.RequireUser(s.handleSearchTitle))
	s.mux.HandleFunc("GET /api/v1/search/title/stream", s.RequireUser(s.handleSearchTitleStream))
	s.mux.HandleFunc("GET /api/v1/search/media/{mediaid}", s.RequireUser(s.handleSearchMedia))
	s.mux.HandleFunc("GET /api/v1/search/media/{mediaid}/stream", s.RequireUser(s.handleSearchMediaStream))

	// /api/v1/torrent/*
	s.mux.HandleFunc("POST /api/v1/torrent/parse", s.RequireUser(s.handleTorrentParse))
}

func canRevealSiteSecrets(r *http.Request) bool {
	if !isRevealParam(r.URL.Query().Get("reveal")) {
		return false
	}
	p, ok := PrincipalFromContext(r.Context())
	return ok && p.Interactive && p.IsAdmin()
}

func maskSiteRow(r db.SiteRow) db.SiteRow {
	r.Cookie = config.MaskSecretValue(r.Cookie)
	r.APIKey = config.MaskSecretValue(r.APIKey)
	r.Token = config.MaskSecretValue(r.Token)
	r.RSS = maskSensitiveURLCredentials(r.RSS)
	return r
}

var exactSensitiveURLQueryKeys = map[string]struct{}{
	"rsskey":       {},
	"passkey":      {},
	"authkey":      {},
	"apikey":       {},
	"api_key":      {},
	"token":        {},
	"access_token": {},
	"secret":       {},
	"key":          {},
	"pwd":          {},
	"password":     {},
	"sign":         {},
	"signature":    {},
	"hash":         {},
	"credential":   {},
	"sid":          {},
}

func isSensitiveURLQueryKey(rawKey string) bool {
	k := strings.ToLower(strings.TrimSpace(rawKey))
	if k == "" {
		return false
	}
	if _, ok := exactSensitiveURLQueryKeys[k]; ok {
		return true
	}
	for _, sub := range []string{"key", "token", "pass", "secret", "auth", "pwd", "sign", "cred"} {
		if strings.Contains(k, sub) {
			return true
		}
	}
	return false
}

func isSafeURLMaskEdgeRune(ch rune) bool {
	return (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9')
}

func maskCredentialTokenForURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "******"
	}
	if isMaskedRSSURL(s) {
		return s
	}
	runes := []rune(s)
	if len(runes) <= 8 {
		return "******"
	}
	prefix := runes[:2]
	suffix := runes[len(runes)-2:]
	for _, ch := range prefix {
		if !isSafeURLMaskEdgeRune(ch) {
			return "******"
		}
	}
	for _, ch := range suffix {
		if !isSafeURLMaskEdgeRune(ch) {
			return "******"
		}
	}
	return string(prefix) + "******" + string(suffix)
}

func isHexTokenSegment(seg string) bool {
	if len(seg) < 24 {
		return false
	}
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func isMaskedRSSURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	low := strings.ToLower(s)
	return strings.Contains(s, "****") || strings.Contains(low, "%2a%2a%2a%2a")
}

// maskSensitiveURLCredentials 对 RSS 等 URL 中的敏感 query 参数（rsskey/passkey/token 等）、userinfo 与内嵌路径密钥统一脱敏。
func maskSensitiveURLCredentials(rawURL string) string {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil {
		if idx := strings.Index(s, "?"); idx >= 0 {
			return s[:idx+1] + "******"
		}
		if strings.Contains(s, "@") {
			return config.MaskSecretValue(s)
		}
		return s
	}

	userPlaceholder := ""
	if u.User != nil {
		username := u.User.Username()
		if _, hasPwd := u.User.Password(); hasPwd {
			u.User = url.UserPassword(username, "MP_URL_PWD_MASK")
			userPlaceholder = ":MP_URL_PWD_MASK@"
		} else if username != "" {
			maskedUser := maskCredentialTokenForURL(username)
			u.User = url.User("MP_URL_USER_MASK")
			userPlaceholder = "MP_URL_USER_MASK@" + maskedUser + "@"
		}
	}

	if u.Path != "" {
		parts := strings.Split(u.Path, "/")
		pathChanged := false
		for i, seg := range parts {
			if seg == "" {
				continue
			}
			prevKey := ""
			if i > 0 {
				prevKey = strings.ToLower(parts[i-1])
			}
			if prevKey == "passkey" || prevKey == "rsskey" || prevKey == "apikey" || prevKey == "api_key" || prevKey == "token" || prevKey == "secret" || prevKey == "authkey" || isHexTokenSegment(seg) {
				parts[i] = maskCredentialTokenForURL(seg)
				pathChanged = true
			}
		}
		if pathChanged {
			u.Path = strings.Join(parts, "/")
			u.RawPath = ""
		}
	}

	if u.RawQuery != "" {
		fields := strings.FieldsFunc(u.RawQuery, func(r rune) bool {
			return r == '&' || r == ';'
		})
		maskedFields := make([]string, 0, len(fields))
		for _, field := range fields {
			if field == "" {
				continue
			}
			rawK, rawV, hasEq := strings.Cut(field, "=")
			decK, kErr := url.QueryUnescape(rawK)
			if kErr != nil {
				decK = rawK
			}
			if hasEq && isSensitiveURLQueryKey(decK) {
				decV, vErr := url.QueryUnescape(rawV)
				if vErr != nil {
					decV = rawV
				}
				maskedFields = append(maskedFields, rawK+"="+maskCredentialTokenForURL(decV))
				continue
			}
			if hasEq && strings.EqualFold(strings.TrimSpace(decK), "tr") {
				decV, vErr := url.QueryUnescape(rawV)
				if vErr == nil && strings.Contains(decV, "://") {
					maskedTracker := maskSensitiveURLCredentials(decV)
					if maskedTracker != decV {
						maskedFields = append(maskedFields, rawK+"="+url.QueryEscape(maskedTracker))
						continue
					}
				}
			}
			if !hasEq && (isSensitiveURLQueryKey(decK) || isHexTokenSegment(decK) || len(strings.TrimSpace(decK)) >= 24) {
				maskedFields = append(maskedFields, maskCredentialTokenForURL(decK))
				continue
			}
			maskedFields = append(maskedFields, field)
		}
		u.RawQuery = strings.Join(maskedFields, "&")
	}

	out := u.String()
	if userPlaceholder == ":MP_URL_PWD_MASK@" {
		out = strings.Replace(out, ":MP_URL_PWD_MASK@", ":******@", 1)
	} else if strings.HasPrefix(userPlaceholder, "MP_URL_USER_MASK@") {
		replacement := strings.TrimPrefix(userPlaceholder, "MP_URL_USER_MASK@")
		out = strings.Replace(out, "MP_URL_USER_MASK@", replacement, 1)
	}
	return out
}

func formatSiteRowForRequest(r *http.Request, row db.SiteRow) db.SiteRow {
	if canRevealSiteSecrets(r) {
		return row
	}
	return maskSiteRow(row)
}

func (s *Server) handleListSites(w http.ResponseWriter, r *http.Request) {
	rows, err := s.deps.DB.ListSites(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询站点列表失败")
		return
	}
	reveal := canRevealSiteSecrets(r)
	out := make([]db.SiteRow, 0, len(rows))
	for _, row := range rows {
		if reveal {
			out = append(out, row)
		} else {
			out = append(out, maskSiteRow(row))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// decodeSiteRowFlexible 兼容前端对 proxy/render/public 传 boolean 或 int（0/1），避免保存站点报 400。
func decodeSiteRowFlexible(r *http.Request) (db.SiteRow, error) {
	row, _, err := decodeSiteRowFlexibleWithKeys(r)
	return row, err
}

func decodeSiteRowFlexibleWithKeys(r *http.Request) (db.SiteRow, map[string]json.RawMessage, error) {
	defer r.Body.Close()
	bodyBytes, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, 4*1024*1024))
	if err != nil {
		return db.SiteRow{}, nil, err
	}
	var rawKeys map[string]json.RawMessage
	if err := json.Unmarshal(bodyBytes, &rawKeys); err != nil {
		return db.SiteRow{}, nil, err
	}
	if rawKeys == nil {
		return db.SiteRow{}, nil, errors.New("请求体必须为 JSON 对象")
	}
	var raw map[string]any
	if err := json.Unmarshal(bodyBytes, &raw); err != nil {
		return db.SiteRow{}, nil, err
	}
	for _, key := range []string{"proxy", "render", "public"} {
		if v, ok := raw[key]; ok {
			switch x := v.(type) {
			case bool:
				if x {
					raw[key] = 1
				} else {
					raw[key] = 0
				}
			case string:
				low := strings.ToLower(strings.TrimSpace(x))
				if low == "true" || low == "1" {
					raw[key] = 1
				} else if low == "false" || low == "0" || low == "" {
					raw[key] = 0
				}
			}
		}
	}
	if v, ok := raw["is_active"]; ok {
		switch x := v.(type) {
		case float64:
			raw["is_active"] = x != 0
		case string:
			raw["is_active"] = x == "1" || strings.EqualFold(x, "true")
		}
	}
	if v, ok := raw["note"]; ok {
		switch x := v.(type) {
		case string:
			trimmed := strings.TrimSpace(x)
			if trimmed == "" || trimmed == "{}" {
				raw["note"] = map[string]any{}
			} else {
				var parsed map[string]any
				if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil && parsed != nil {
					raw["note"] = parsed
				} else {
					raw["note"] = map[string]any{"raw": trimmed}
				}
			}
		case nil:
			delete(raw, "note")
		}
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return db.SiteRow{}, nil, err
	}
	var row db.SiteRow
	if err := json.Unmarshal(b, &row); err != nil {
		return db.SiteRow{}, nil, err
	}
	return row, rawKeys, nil
}

func hasNonNullJSONKey(rawMap map[string]json.RawMessage, key string) bool {
	raw, ok := rawMap[key]
	if !ok {
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func isValidSiteHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	if ip := net.ParseIP(host); ip != nil {
		return true
	}
	if strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") {
		return false
	}
	labels := strings.Split(host, ".")
	allDigits := true
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			isDigit := c >= '0' && c <= '9'
			isLower := c >= 'a' && c <= 'z'
			if !isDigit {
				allDigits = false
			}
			if !isDigit && !isLower && c != '-' && c != '_' {
				return false
			}
		}
	}
	if allDigits {
		return false
	}
	return true
}

func validateSiteHTTPURL(raw string, fieldLabel string) (string, string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", fmt.Errorf("%s不能为空", fieldLabel)
	}
	for _, ch := range s {
		if unicode.IsControl(ch) || unicode.IsSpace(ch) {
			return "", "", fmt.Errorf("%s包含非法空白或控制字符", fieldLabel)
		}
	}
	low := strings.ToLower(s)
	if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
		return "", "", fmt.Errorf("%s仅允许 http 或 https 协议", fieldLabel)
	}
	parsed, err := url.Parse(s)
	if err != nil || parsed.Opaque != "" {
		return "", "", fmt.Errorf("%s格式无效", fieldLabel)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", fmt.Errorf("%s仅允许 http 或 https 协议", fieldLabel)
	}
	if parsed.Host == "" || strings.ContainsAny(parsed.Host, " \t\r\n/\\?#@") {
		return "", "", fmt.Errorf("%s缺少有效主机名", fieldLabel)
	}
	if port := parsed.Port(); port != "" {
		p, pErr := strconv.Atoi(port)
		if pErr != nil || p < 1 || p > 65535 {
			return "", "", fmt.Errorf("%s端口号无效", fieldLabel)
		}
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if !isValidSiteHostname(host) {
		return "", "", fmt.Errorf("%s主机名无效", fieldLabel)
	}
	return s, host, nil
}

func normalizeAndValidateSiteDomain(rawDomain string, fallbackHost string) (string, error) {
	d := strings.TrimSpace(rawDomain)
	if d == "" {
		norm := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(fallbackHost)), "www.")
		if !isValidSiteHostname(norm) {
			return "", errors.New("站点域名无效")
		}
		return norm, nil
	}
	for _, ch := range d {
		if unicode.IsControl(ch) || unicode.IsSpace(ch) {
			return "", errors.New("站点域名包含非法空白或控制字符")
		}
	}
	if strings.Contains(d, "://") {
		_, host, err := validateSiteHTTPURL(d, "站点域名")
		if err != nil {
			return "", err
		}
		return strings.TrimPrefix(host, "www."), nil
	}
	trimmed := strings.ToLower(strings.Trim(d, "/"))
	if trimmed == "" {
		norm := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(fallbackHost)), "www.")
		if !isValidSiteHostname(norm) {
			return "", errors.New("站点域名无效")
		}
		return norm, nil
	}
	if strings.ContainsAny(trimmed, "/\\?#@") || strings.Contains(trimmed, "..") {
		return "", errors.New("站点域名格式无效")
	}
	if strings.Contains(trimmed, ":") {
		unbracketed := strings.Trim(trimmed, "[]")
		if ip := net.ParseIP(unbracketed); ip != nil && strings.Count(unbracketed, ":") >= 2 {
			return strings.ToLower(ip.String()), nil
		}
		return "", errors.New("站点域名不能包含协议冒号或端口")
	}
	norm := strings.TrimPrefix(trimmed, "www.")
	if !isValidSiteHostname(norm) {
		return "", errors.New("站点域名格式无效")
	}
	return norm, nil
}

func normalizeExistingSiteRowDomain(row db.SiteRow) string {
	if d := strings.TrimSpace(row.Domain); d != "" {
		if norm, err := normalizeAndValidateSiteDomain(d, ""); err == nil && norm != "" {
			return norm
		}
		return indexer.NormalizeDomain(d)
	}
	if u := strings.TrimSpace(row.URL); u != "" {
		if _, host, err := validateSiteHTTPURL(u, "url"); err == nil && host != "" {
			return strings.TrimPrefix(host, "www.")
		}
		return indexer.NormalizeDomain(u)
	}
	return ""
}

func (s *Server) hasSiteDomainConflict(ctx context.Context, currentID int64, normDomain string) (bool, error) {
	if normDomain == "" || s.deps.DB == nil {
		return false, nil
	}
	rows, err := s.deps.DB.ListSites(ctx)
	if err != nil {
		return false, err
	}
	for _, other := range rows {
		if other.ID == currentID {
			continue
		}
		otherNorm := normalizeExistingSiteRowDomain(other)
		if otherNorm != "" && otherNorm == normDomain {
			return true, nil
		}
	}
	return false, nil
}

const (
	maxSitePriority      = 100000
	maxSiteLimitInterval = 86400
	maxSiteLimitCount    = 100000
	maxSiteLimitSeconds  = 86400
	maxSiteTimeoutSec    = 600
)

func validateSiteNumericBounds(row *db.SiteRow) string {
	if row == nil {
		return "站点参数无效"
	}
	if row.Pri < 0 || row.Pri > maxSitePriority {
		return fmt.Sprintf("站点优先级必须在 0 到 %d 之间", maxSitePriority)
	}
	if row.LimitInterval < 0 || row.LimitInterval > maxSiteLimitInterval {
		return fmt.Sprintf("限流间隔（limit_interval）必须在 0 到 %d 之间", maxSiteLimitInterval)
	}
	if row.LimitCount < 0 || row.LimitCount > maxSiteLimitCount {
		return fmt.Sprintf("限流次数（limit_count）必须在 0 到 %d 之间", maxSiteLimitCount)
	}
	if row.LimitSeconds < 0 || row.LimitSeconds > maxSiteLimitSeconds {
		return fmt.Sprintf("限流秒数（limit_seconds）必须在 0 到 %d 之间", maxSiteLimitSeconds)
	}
	if row.Timeout < 0 || row.Timeout > maxSiteTimeoutSec {
		return fmt.Sprintf("请求超时（timeout）必须在 0 到 %d 秒之间", maxSiteTimeoutSec)
	}
	return ""
}

func (s *Server) handleCreateSite(w http.ResponseWriter, r *http.Request) {
	row, err := decodeSiteRowFlexible(r)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, "站点参数无效: "+err.Error())
		return
	}
	row.Name = strings.TrimSpace(row.Name)
	if row.Name == "" {
		writeDetailError(w, http.StatusBadRequest, "站点名称不能为空")
		return
	}
	if errMsg := validateSiteNumericBounds(&row); errMsg != "" {
		writeDetailError(w, http.StatusBadRequest, errMsg)
		return
	}
	cleanURL, urlHost, err := validateSiteHTTPURL(row.URL, "站点地址")
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	row.URL = cleanURL
	if strings.TrimSpace(row.RSS) != "" {
		cleanRSS, _, rssErr := validateSiteHTTPURL(row.RSS, "站点 RSS 地址")
		if rssErr != nil {
			writeDetailError(w, http.StatusBadRequest, rssErr.Error())
			return
		}
		row.RSS = cleanRSS
	}
	normDomain, err := normalizeAndValidateSiteDomain(row.Domain, urlHost)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	row.Domain = normDomain
	row.ID = 0

	conflict, err := s.hasSiteDomainConflict(r.Context(), 0, row.Domain)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "校验站点域名失败")
		return
	}
	if conflict {
		writeDetailError(w, http.StatusConflict, fmt.Sprintf("站点域名 %s 已存在，请勿重复添加", row.Domain))
		return
	}

	saved, err := s.deps.DB.UpsertSite(r.Context(), &row)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSearch).WarnContext(r.Context(), "新增站点失败",
				"site", row.Domain,
				"name", row.Name,
				"actor", actorFromContext(r.Context()),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "新增站点失败")
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSearch).InfoContext(r.Context(), "已新增站点",
			"site_id", saved.ID,
			"site", saved.Domain,
			"name", saved.Name,
			"is_active", saved.IsActive,
			"proxy", saved.Proxy != 0,
			"actor", actorFromContext(r.Context()),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: formatSiteRowForRequest(r, *saved)})
}

func (s *Server) handleUpdateSite(w http.ResponseWriter, r *http.Request) {
	patch, rawKeys, err := decodeSiteRowFlexibleWithKeys(r)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, "站点更新参数无效: "+err.Error())
		return
	}
	if patch.ID <= 0 {
		writeDetailError(w, http.StatusBadRequest, "站点 ID 无效")
		return
	}
	existing, err := s.deps.DB.GetSiteByID(r.Context(), patch.ID)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询站点失败")
		return
	}
	if existing == nil {
		writeDetailError(w, http.StatusNotFound, "站点不存在")
		return
	}

	row := *existing
	row.LstModDate = ""
	if hasNonNullJSONKey(rawKeys, "name") {
		row.Name = patch.Name
	}
	if hasNonNullJSONKey(rawKeys, "url") {
		row.URL = patch.URL
	}
	if hasNonNullJSONKey(rawKeys, "domain") {
		row.Domain = patch.Domain
	}
	if hasNonNullJSONKey(rawKeys, "pri") {
		row.Pri = patch.Pri
	}
	if hasNonNullJSONKey(rawKeys, "rss") {
		if isMaskedRSSURL(patch.RSS) && existing.RSS != "" {
			row.RSS = existing.RSS
		} else {
			row.RSS = patch.RSS
		}
	}
	if hasNonNullJSONKey(rawKeys, "cookie") {
		if isMaskedSecretValue(patch.Cookie) {
			row.Cookie = existing.Cookie
		} else {
			row.Cookie = patch.Cookie
		}
	}
	if hasNonNullJSONKey(rawKeys, "ua") {
		row.UA = patch.UA
	}
	if hasNonNullJSONKey(rawKeys, "apikey") {
		if isMaskedSecretValue(patch.APIKey) {
			row.APIKey = existing.APIKey
		} else {
			row.APIKey = patch.APIKey
		}
	}
	if hasNonNullJSONKey(rawKeys, "token") {
		if isMaskedSecretValue(patch.Token) {
			row.Token = existing.Token
		} else {
			row.Token = patch.Token
		}
	}
	if hasNonNullJSONKey(rawKeys, "proxy") {
		row.Proxy = patch.Proxy
	}
	if hasNonNullJSONKey(rawKeys, "filter") {
		row.Filter = patch.Filter
	}
	if hasNonNullJSONKey(rawKeys, "render") {
		row.Render = patch.Render
	}
	if hasNonNullJSONKey(rawKeys, "public") {
		row.Public = patch.Public
	}
	if hasNonNullJSONKey(rawKeys, "note") && patch.Note != nil {
		row.Note = patch.Note
	}
	if hasNonNullJSONKey(rawKeys, "limit_interval") {
		row.LimitInterval = patch.LimitInterval
	}
	if hasNonNullJSONKey(rawKeys, "limit_count") {
		row.LimitCount = patch.LimitCount
	}
	if hasNonNullJSONKey(rawKeys, "limit_seconds") {
		row.LimitSeconds = patch.LimitSeconds
	}
	if hasNonNullJSONKey(rawKeys, "timeout") {
		row.Timeout = patch.Timeout
	}
	if hasNonNullJSONKey(rawKeys, "is_active") {
		row.IsActive = patch.IsActive
	}
	if hasNonNullJSONKey(rawKeys, "downloader") {
		row.Downloader = patch.Downloader
	}
	if hasNonNullJSONKey(rawKeys, "lst_mod_date") && strings.TrimSpace(patch.LstModDate) != "" {
		row.LstModDate = strings.TrimSpace(patch.LstModDate)
	}

	row.Name = strings.TrimSpace(row.Name)
	if row.Name == "" {
		writeDetailError(w, http.StatusBadRequest, "站点名称不能为空")
		return
	}
	if errMsg := validateSiteNumericBounds(&row); errMsg != "" {
		writeDetailError(w, http.StatusBadRequest, errMsg)
		return
	}
	cleanURL, urlHost, err := validateSiteHTTPURL(row.URL, "站点地址")
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	row.URL = cleanURL
	if strings.TrimSpace(row.RSS) != "" {
		cleanRSS, _, rssErr := validateSiteHTTPURL(row.RSS, "站点 RSS 地址")
		if rssErr != nil {
			writeDetailError(w, http.StatusBadRequest, rssErr.Error())
			return
		}
		row.RSS = cleanRSS
	}

	domainInput := row.Domain
	if !hasNonNullJSONKey(rawKeys, "domain") && hasNonNullJSONKey(rawKeys, "url") {
		if strings.TrimSpace(existing.Domain) == "" || indexer.NormalizeDomain(existing.Domain) == indexer.NormalizeDomain(existing.URL) {
			domainInput = ""
		}
	}
	normDomain, err := normalizeAndValidateSiteDomain(domainInput, urlHost)
	if err != nil {
		writeDetailError(w, http.StatusBadRequest, err.Error())
		return
	}
	row.Domain = normDomain

	conflict, err := s.hasSiteDomainConflict(r.Context(), row.ID, row.Domain)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "校验站点域名失败")
		return
	}
	if conflict {
		writeDetailError(w, http.StatusConflict, fmt.Sprintf("站点域名 %s 已存在，请勿重复添加", row.Domain))
		return
	}

	saved, err := s.deps.DB.UpsertSite(r.Context(), &row)
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSearch).WarnContext(r.Context(), "更新站点配置失败",
				"site_id", row.ID,
				"site", row.Domain,
				"name", row.Name,
				"actor", actorFromContext(r.Context()),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "更新站点失败")
		return
	}
	if s.deps.Cache != nil {
		s.deps.Cache.Delete(fmt.Sprintf("site_icon:%d", saved.ID))
		s.deps.Cache.DeleteByPrefix(fmt.Sprintf("site_icon:%d:", saved.ID))
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSearch).InfoContext(r.Context(), "已更新站点配置",
			"site_id", saved.ID,
			"site", saved.Domain,
			"name", saved.Name,
			"is_active", saved.IsActive,
			"proxy", saved.Proxy != 0,
			"actor", actorFromContext(r.Context()),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: formatSiteRowForRequest(r, *saved)})
}

func (s *Server) handleDeleteSite(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeDetailError(w, http.StatusBadRequest, "站点 ID 无效")
		return
	}
	existing, gerr := s.deps.DB.GetSiteByID(ctx, id)
	if gerr != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询站点失败")
		return
	}
	if existing == nil {
		writeDetailError(w, http.StatusNotFound, "站点不存在")
		return
	}
	siteName := existing.Name
	siteDomain := existing.Domain
	if err := s.deps.DB.DeleteSiteByID(ctx, id); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSearch).WarnContext(ctx, "删除站点失败",
				"site_id", id,
				"site", siteDomain,
				"name", siteName,
				"actor", actorFromContext(ctx),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "删除站点失败")
		return
	}
	if s.deps.Cache != nil {
		s.deps.Cache.Delete(fmt.Sprintf("site_icon:%d", id))
		s.deps.Cache.DeleteByPrefix(fmt.Sprintf("site_icon:%d:", id))
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSearch).InfoContext(ctx, "已删除站点",
			"site_id", id,
			"site", siteDomain,
			"name", siteName,
			"actor", actorFromContext(ctx),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true})
}

func (s *Server) handleGetSiteAuth(w http.ResponseWriter, _ *http.Request) {
	if s.deps.SiteChain == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"authenticated":   false,
			"auth_level":      1,
			"sites":           map[string]any{},
			"available_sites": []any{},
		})
		return
	}
	status := s.deps.SiteChain.AuthStatus()
	sites := s.deps.SiteChain.GetAuthSites()
	avail := make([]map[string]any, 0, len(sites))
	for key, spec := range sites {
		avail = append(avail, map[string]any{
			"key":   key,
			"name":  spec.Name,
			"label": spec.Name,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":           status,
		"authenticated":    status.Authenticated,
		"auth_level":       status.AuthLevel,
		"primary_site":     status.PrimarySite,
		"backup_site":      status.BackupSite,
		"in_grace_mode":    status.InGraceMode,
		"grace_until":      status.GraceUntil,
		"last_verified_at": status.LastVerifiedAt,
		"last_message":     status.LastMessage,
		"sites":            sites,
		"available_sites":  avail,
	})
}

func (s *Server) handlePostSiteAuth(w http.ResponseWriter, r *http.Request) {
	if s.deps.SiteChain == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "站点认证链未初始化"})
		return
	}
	var params indexer.UserSiteAuthParams
	if err := decodeJSONBody(r, &params); err != nil {
		writeDetailError(w, http.StatusBadRequest, "认证参数格式无效")
		return
	}
	res := s.deps.SiteChain.Authenticate(r.Context(), params)
	if s.deps.Logs != nil {
		siteKey := res.Site
		if siteKey == "" {
			siteKey = params.Site
		}
		if res.Success {
			s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(r.Context(), "站点认证提交成功",
				"site", siteKey,
				"auth_level", res.AuthLevel,
				"used_backup", res.UsedBackup,
				"elapsed_ms", res.ElapsedMs,
				"actor", actorFromContext(r.Context()),
			)
		} else {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(r.Context(), "站点认证提交失败",
				"site", siteKey,
				"diag_code", string(res.DiagCode),
				"elapsed_ms", res.ElapsedMs,
				"message", res.Message,
				"actor", actorFromContext(r.Context()),
			)
		}
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: res.Success,
		Message: res.Message,
		Data:    res,
	})
}

func (s *Server) handleReverifySiteAuth(w http.ResponseWriter, r *http.Request) {
	if s.deps.SiteChain == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "站点认证链未初始化"})
		return
	}
	res, err := s.deps.SiteChain.ReverifyAuth(r.Context())
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(r.Context(), "站点认证重新校验失败",
				"actor", actorFromContext(r.Context()),
				"error", err.Error(),
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	if s.deps.Logs != nil {
		if res.Success {
			s.deps.Logs.Logger(domain.ScopeSystem).InfoContext(r.Context(), "站点认证重新校验通过",
				"site", res.Site,
				"auth_level", res.AuthLevel,
				"used_backup", res.UsedBackup,
				"elapsed_ms", res.ElapsedMs,
				"actor", actorFromContext(r.Context()),
			)
		} else {
			s.deps.Logs.Logger(domain.ScopeSystem).WarnContext(r.Context(), "站点认证重新校验未通过",
				"site", res.Site,
				"diag_code", string(res.DiagCode),
				"elapsed_ms", res.ElapsedMs,
				"message", res.Message,
				"actor", actorFromContext(r.Context()),
			)
		}
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: res.Success, Message: res.Message, Data: res})
}

const (
	errCodeSiteAuthRequired = "site_auth_required"
)

func (s *Server) siteAuthRequiredData(skippedPrivate int) map[string]any {
	data := map[string]any{
		"code":               errCodeSiteAuthRequired,
		"site_authenticated": false,
	}
	if skippedPrivate > 0 {
		data["skipped_private_sites"] = skippedPrivate
	}
	return data
}

func (s *Server) isSiteAuthBlockedForSearch(ctx context.Context, siteIDs []int64) (bool, int, string) {
	authenticated, _, _, managed := s.siteAuthSummary(ctx)
	if !managed || authenticated {
		return false, 0, ""
	}
	if s.deps.SiteChain != nil && s.deps.SiteChain.HasAnyActiveSite(ctx, siteIDs) {
		return false, 0, ""
	}
	skipped := 0
	if s.deps.SiteChain != nil {
		skipped = s.deps.SiteChain.CountAuthSkippedSites(ctx, siteIDs, false)
	}
	if skipped > 0 {
		return true, skipped, fmt.Sprintf("尚未完成站点认证，已跳过 %d 个私有站点，请先前往「站点 → 站点配置」完成站点认证", skipped)
	}
	return true, 0, "尚未完成站点认证，私有站点检索暂不可用，请先前往「站点 → 站点配置」完成站点认证"
}

func (s *Server) isTargetSitePublic(ctx context.Context, target string) bool {
	if s.deps.DB == nil {
		return false
	}
	rows, err := s.deps.DB.ListSites(ctx)
	if err != nil {
		return false
	}
	normTarget := indexer.NormalizeDomain(target)
	for _, row := range rows {
		if fmt.Sprintf("%d", row.ID) == target ||
			strings.EqualFold(row.Domain, target) ||
			strings.EqualFold(indexer.NormalizeDomain(firstNonEmptyStr(row.Domain, row.URL)), normTarget) ||
			strings.EqualFold(row.Name, target) {
			if s.deps.SiteChain != nil {
				return s.deps.SiteChain.IsSitePublic(row.Domain, row.URL, row.Public != 0)
			}
			return row.Public != 0
		}
	}
	return false
}

func (s *Server) handleTestSite(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeDetailError(w, http.StatusBadRequest, "站点 ID 无效")
		return
	}
	site, err := s.deps.DB.GetSiteByID(r.Context(), id)
	if err != nil || site == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "站点不存在"})
		return
	}
	if s.deps.SiteChain == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "站点索引器未初始化"})
		return
	}
	isPublic := s.deps.SiteChain.IsSitePublic(site.Domain, site.URL, site.Public != 0)
	if authenticated, _, _, managed := s.siteAuthSummary(r.Context()); managed && !authenticated && !isPublic {
		writeJSON(w, http.StatusOK, APIResponse{
			Success: false,
			Message: "尚未完成站点认证，私有站点暂无法测活，请先前往「站点 → 站点配置」完成站点认证",
			Data:    s.siteAuthRequiredData(1),
		})
		return
	}
	start := time.Now()
	ok, detail := s.deps.SiteChain.TestSiteLivenessDetailed(r.Context(), indexer.RuntimeSiteConfig{
		ID: site.ID, Name: site.Name, Domain: site.Domain, URL: site.URL,
		RSS: site.RSS, Cookie: site.Cookie, UA: site.UA, APIKey: site.APIKey, Token: site.Token,
		Proxy: site.Proxy != 0, Render: site.Render != 0, Public: site.Public != 0,
		Timeout: site.Timeout, IsActive: site.IsActive,
	})
	elapsedMs := time.Since(start).Milliseconds()
	elapsedSec := int((elapsedMs + 500) / 1000)
	if elapsedSec < 1 {
		elapsedSec = 1
	}
	statDomain := strings.ToLower(strings.TrimSpace(site.Domain))
	normDomain := indexer.NormalizeDomain(firstNonEmptyStr(site.Domain, site.URL))
	if statDomain == "" {
		statDomain = normDomain
	}
	if ok {
		if s.deps.DB != nil && statDomain != "" {
			_ = s.deps.DB.RecordSiteStatistic(r.Context(), statDomain, true, elapsedSec, "")
			if normDomain != "" && normDomain != statDomain {
				_ = s.deps.DB.RecordSiteStatistic(r.Context(), normDomain, true, elapsedSec, "")
			}
		}
		if s.deps.SiteSentinel != nil {
			if statDomain != "" {
				s.deps.SiteSentinel.ClearState(statDomain)
			}
			if normDomain != "" && normDomain != statDomain {
				s.deps.SiteSentinel.ClearState(normDomain)
			}
		}
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSearch).InfoContext(r.Context(), "手动测活站点连接正常",
				"site_id", site.ID,
				"site", site.Domain,
				"name", site.Name,
				"elapsed_ms", elapsedMs,
				"actor", actorFromContext(r.Context()),
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "站点连接正常"})
		return
	}
	failMsg := "站点测活失败或凭证已失效"
	if detail != "" {
		failMsg = "站点测活失败或凭证已失效：" + detail
	}
	if s.deps.DB != nil && statDomain != "" {
		_ = s.deps.DB.RecordSiteStatistic(r.Context(), statDomain, false, elapsedSec, failMsg)
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSearch).WarnContext(r.Context(), "手动测活站点失败或凭证已失效",
			"site_id", site.ID,
			"site", site.Domain,
			"name", site.Name,
			"reason", detail,
			"elapsed_ms", elapsedMs,
			"actor", actorFromContext(r.Context()),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: failMsg})
}

type siteStatisticAPIItem struct {
	db.SiteStatisticRow
	ConsecutiveFails int        `json:"consecutive_fails,omitempty"`
	CircuitOpen      bool       `json:"circuit_open,omitempty"`
	CircuitUntil     *time.Time `json:"circuit_until,omitempty"`
	LastError        string     `json:"last_error,omitempty"`
}

func (s *Server) handleSiteStatistics(w http.ResponseWriter, r *http.Request) {
	list, err := s.deps.DB.ListSiteStatistics(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询站点统计失败")
		return
	}
	includeOrphans := parseBoolParam(r.URL.Query().Get("include_orphans"))
	activeDomains := make(map[string]string)
	if !includeOrphans {
		if sites, sErr := s.deps.DB.ListSites(r.Context()); sErr == nil {
			for _, st := range sites {
				dom := strings.ToLower(strings.TrimSpace(st.Domain))
				if dom != "" {
					activeDomains[dom] = dom
				}
				if norm := indexer.NormalizeDomain(firstNonEmptyStr(st.Domain, st.URL)); norm != "" {
					if _, exists := activeDomains[norm]; !exists {
						activeDomains[norm] = firstNonEmptyStr(dom, norm)
					}
				}
			}
		}
	}

	var sentinelSnap map[string]indexer.SentinelStatus
	if s.deps.SiteSentinel != nil {
		sentinelSnap = s.deps.SiteSentinel.Snapshot()
	}

	// 合并数据库统计与内存 Sentinel 熔断状态（同域名取最新记录，防止历史重复行残留红灯）
	byDomain := make(map[string]siteStatisticAPIItem, len(list))
	order := make([]string, 0, len(list))
	for _, row := range list {
		rawDom := strings.ToLower(strings.TrimSpace(row.Domain))
		if rawDom == "" {
			continue
		}
		if !includeOrphans && len(activeDomains) > 0 {
			if _, ok := activeDomains[rawDom]; !ok {
				continue
			}
		}
		item := siteStatisticAPIItem{SiteStatisticRow: row}
		if noteMap, ok := row.Note.(map[string]any); ok {
			if le, ok := noteMap["last_error"].(string); ok && strings.TrimSpace(le) != "" {
				item.LastError = strings.TrimSpace(le)
			}
		}
		if sentinelSnap != nil {
			if st, ok := sentinelSnap[rawDom]; ok {
				item.ConsecutiveFails = st.ConsecutiveFails
				item.CircuitOpen = st.CircuitOpen
				item.CircuitUntil = st.CircuitUntil
				if st.LastError != "" {
					item.LastError = st.LastError
				}
			} else if norm := indexer.NormalizeDomain(rawDom); norm != "" {
				if st, ok := sentinelSnap[norm]; ok {
					item.ConsecutiveFails = st.ConsecutiveFails
					item.CircuitOpen = st.CircuitOpen
					item.CircuitUntil = st.CircuitUntil
					if st.LastError != "" {
						item.LastError = st.LastError
					}
				}
			}
		}
		if _, exists := byDomain[rawDom]; !exists {
			order = append(order, rawDom)
		}
		byDomain[rawDom] = item
	}

	// 补齐仅在运行期 Sentinel 发生异常/熔断、尚无 sitestatistic 行的新站点
	for norm, st := range sentinelSnap {
		if st.ConsecutiveFails <= 0 && !st.CircuitOpen {
			continue
		}
		targetDom := norm
		if !includeOrphans && len(activeDomains) > 0 {
			mapped, ok := activeDomains[norm]
			if !ok {
				continue
			}
			targetDom = mapped
		}
		if _, exists := byDomain[targetDom]; exists {
			continue
		}
		lstState := 0
		if st.CircuitOpen || st.ConsecutiveFails > 0 {
			lstState = 1
		}
		byDomain[targetDom] = siteStatisticAPIItem{
			SiteStatisticRow: db.SiteStatisticRow{
				Domain:   targetDom,
				Fail:     st.ConsecutiveFails,
				LstState: lstState,
			},
			ConsecutiveFails: st.ConsecutiveFails,
			CircuitOpen:      st.CircuitOpen,
			CircuitUntil:     st.CircuitUntil,
			LastError:        st.LastError,
		}
		order = append(order, targetDom)
	}

	out := make([]siteStatisticAPIItem, 0, len(order))
	for _, dom := range order {
		out = append(out, byDomain[dom])
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSiteUserDataLatest(w http.ResponseWriter, r *http.Request) {
	list, err := s.deps.DB.ListLatestSiteUserData(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询站点数据快照失败")
		return
	}
	writeJSON(w, http.StatusOK, list)
}

// handleListRssSites 返回可用于订阅的站点列表（若全局配置了 RssSites 优先标注/返回，对齐老 Neo site/rss）。
func (s *Server) handleListRssSites(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rows, err := s.deps.DB.ListSites(ctx)
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询订阅站点失败")
		return
	}
	rssSet := make(map[int64]bool)
	if raw, ok, _ := s.deps.DB.GetConfig(ctx, "RssSites"); ok && raw != nil {
		if arr, ok := raw.([]any); ok {
			for _, it := range arr {
				switch v := it.(type) {
				case float64:
					if v > 0 {
						rssSet[int64(v)] = true
					}
				case int:
					if v > 0 {
						rssSet[int64(v)] = true
					}
				case string:
					if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil && n > 0 {
						rssSet[n] = true
					}
				}
			}
		}
	}
	out := make([]db.SiteRow, 0, len(rows))
	for _, row := range rows {
		if !row.IsActive {
			continue
		}
		if len(rssSet) > 0 && !rssSet[row.ID] {
			continue
		}
		out = append(out, formatSiteRowForRequest(r, row))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleSiteUserDataRefresh 刷新单个或全部站点的实时用户数据（替代误触发全量 CookieCloud）。
func (s *Server) handleSiteUserDataRefresh(w http.ResponseWriter, r *http.Request) {
	if s.deps.SiteChain == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "站点链未初始化"})
		return
	}
	var req struct {
		Domain string `json:"domain"`
		SiteID int64  `json:"site_id"`
	}
	_ = decodeJSONBody(r, &req)
	target := strings.TrimSpace(req.Domain)
	if target == "" && req.SiteID > 0 {
		target = strconv.FormatInt(req.SiteID, 10)
	}
	if authenticated, _, _, managed := s.siteAuthSummary(r.Context()); managed && !authenticated {
		if target == "" || !s.isTargetSitePublic(r.Context(), target) {
			skipped := s.deps.SiteChain.CountAuthSkippedSites(r.Context(), nil, false)
			writeJSON(w, http.StatusOK, APIResponse{
				Success: false,
				Message: "尚未完成站点认证，暂无法刷新私有站点用户数据，请先前往「站点 → 站点配置」完成站点认证",
				Data:    s.siteAuthRequiredData(skipped),
			})
			return
		}
	}
	start := time.Now()
	if target != "" {
		ud, err := s.deps.SiteChain.RefreshSingleUserData(r.Context(), target)
		elapsedMs := time.Since(start).Milliseconds()
		if err != nil {
			if s.deps.Logs != nil {
				s.deps.Logs.Logger(domain.ScopeSearch).WarnContext(r.Context(), "手动刷新站点用户数据失败",
					"site", target,
					"elapsed_ms", elapsedMs,
					"actor", actorFromContext(r.Context()),
					"error", err.Error(),
				)
			}
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSearch).InfoContext(r.Context(), "手动刷新站点用户数据完成",
				"site", target,
				"elapsed_ms", elapsedMs,
				"actor", actorFromContext(r.Context()),
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "站点数据已刷新", Data: ud})
		return
	}
	list, err := s.deps.SiteChain.RefreshAllUserData(r.Context(), 4)
	elapsedMs := time.Since(start).Milliseconds()
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSearch).WarnContext(r.Context(), "手动刷新全部站点用户数据失败",
				"elapsed_ms", elapsedMs,
				"actor", actorFromContext(r.Context()),
				"error", err.Error(),
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSearch).InfoContext(r.Context(), "手动刷新全部站点用户数据完成",
			"site_count", len(list),
			"elapsed_ms", elapsedMs,
			"actor", actorFromContext(r.Context()),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: fmt.Sprintf("已刷新 %d 个站点数据", len(list)), Data: list})
}

// handleSiteMessagesCheck 手动触发全部或单个站点的未读站内信巡检与增量推送。
func (s *Server) handleSiteMessagesCheck(w http.ResponseWriter, r *http.Request) {
	if s.deps.SiteChain == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "站点链未初始化"})
		return
	}
	var req struct {
		Domain string `json:"domain"`
		SiteID int64  `json:"site_id"`
	}
	_ = decodeJSONBody(r, &req)
	target := strings.TrimSpace(req.Domain)
	if target == "" && req.SiteID > 0 {
		target = strconv.FormatInt(req.SiteID, 10)
	}
	if authenticated, _, _, managed := s.siteAuthSummary(r.Context()); managed && !authenticated {
		skipped := s.deps.SiteChain.CountAuthSkippedSites(r.Context(), nil, false)
		writeJSON(w, http.StatusOK, APIResponse{
			Success: false,
			Message: "尚未完成站点认证，暂无法巡检私有站点站内信，请先前往「站点 → 站点配置」完成站点认证",
			Data:    s.siteAuthRequiredData(skipped),
		})
		return
	}
	start := time.Now()
	report, err := s.deps.SiteChain.CheckUnreadMessages(r.Context(), target, 4)
	elapsedMs := time.Since(start).Milliseconds()
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSearch).WarnContext(r.Context(), "手动巡检站点站内信失败",
				"site", target,
				"elapsed_ms", elapsedMs,
				"actor", actorFromContext(r.Context()),
				"error", err.Error(),
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	msg := fmt.Sprintf("已巡检 %d 个站点，发现 %d 条新站内信", report.CheckedSites, report.NewMessages)
	if report.BaselinedCount > 0 {
		msg += fmt.Sprintf("（首次建基线归档 %d 条历史未读）", report.BaselinedCount)
	}
	if report.FailedSites > 0 {
		msg += fmt.Sprintf("，异常 %d 站", report.FailedSites)
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSearch).InfoContext(r.Context(), "手动巡检站点站内信完成",
			"site", target,
			"checked", report.CheckedSites,
			"new_messages", report.NewMessages,
			"baselined", report.BaselinedCount,
			"failed", report.FailedSites,
			"elapsed_ms", elapsedMs,
			"actor", actorFromContext(r.Context()),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: msg, Data: report})
}

// handleSiteCookieCloudBlacklist 切换站点 CookieCloud 同步黑名单（对齐老 Neo site/{id}/cookiecloud-blacklist）。
func (s *Server) handleSiteCookieCloudBlacklist(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeDetailError(w, http.StatusBadRequest, "站点 ID 无效")
		return
	}
	site, err := s.deps.DB.GetSiteByID(r.Context(), id)
	if err != nil || site == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "站点不存在"})
		return
	}
	var req struct {
		Blacklist *bool `json:"blacklist"`
	}
	if r.Body != nil {
		rawBody, rerr := io.ReadAll(io.LimitReader(r.Body, 64*1024+1))
		_ = r.Body.Close()
		if rerr != nil {
			writeDetailError(w, http.StatusBadRequest, "读取请求体失败")
			return
		}
		if len(rawBody) > 64*1024 {
			writeDetailError(w, http.StatusRequestEntityTooLarge, "请求体过大")
			return
		}
		if len(bytes.TrimSpace(rawBody)) > 0 {
			dec := json.NewDecoder(bytes.NewReader(rawBody))
			if err := dec.Decode(&req); err != nil {
				writeDetailError(w, http.StatusBadRequest, "请求参数 JSON 格式无效")
				return
			}
			var extra any
			if err := dec.Decode(&extra); err != io.EOF {
				writeDetailError(w, http.StatusBadRequest, "请求体仅允许包含单个 JSON 对象")
				return
			}
		}
	}
	if site.Note == nil {
		site.Note = map[string]any{}
	}
	cur, _ := site.Note["cookiecloud_blacklist"].(bool)
	next := !cur
	if req.Blacklist != nil {
		next = *req.Blacklist
	}
	site.Note["cookiecloud_blacklist"] = next
	if _, err := s.deps.DB.UpsertSite(r.Context(), site); err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSearch).WarnContext(r.Context(), "切换站点 CookieCloud 黑名单失败",
				"site_id", id,
				"site", site.Domain,
				"name", site.Name,
				"blacklist", next,
				"actor", actorFromContext(r.Context()),
				"error", err.Error(),
			)
		}
		writeDetailError(w, http.StatusInternalServerError, "更新黑名单失败")
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSearch).InfoContext(r.Context(), "已切换站点 CookieCloud 黑名单",
			"site_id", id,
			"site", site.Domain,
			"name", site.Name,
			"blacklist", next,
			"actor", actorFromContext(r.Context()),
		)
	}
	msg := "已移出 CookieCloud 黑名单"
	if next {
		msg = "已加入 CookieCloud 黑名单"
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: msg, Data: map[string]any{"blacklist": next}})
}

func parseCookieCloudBlacklistValue(raw any) []string {
	var out []string
	appendTokens := func(s string) {
		for _, tok := range strings.FieldsFunc(s, func(r rune) bool {
			return r == ',' || r == ';' || r == '\n' || r == '\r' || r == ' ' || r == '\t'
		}) {
			if t := strings.TrimSpace(tok); t != "" {
				out = append(out, t)
			}
		}
	}
	switch v := raw.(type) {
	case string:
		appendTokens(v)
	case []string:
		for _, item := range v {
			appendTokens(item)
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				appendTokens(s)
			}
		}
	}
	return out
}

func (s *Server) handleSiteCookieCloudSync(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if s.deps.SiteChain == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: "站点链未初始化"})
		return
	}
	enableLocal := s.isLocalCookieCloudEnabled(ctx)
	cfg := indexer.CookieCloudConfig{
		ServerURL:   s.deps.Config.GetString(ctx, "COOKIECLOUD_HOST", ""),
		UUID:        s.deps.Config.GetString(ctx, "COOKIECLOUD_KEY", ""),
		Password:    s.deps.Config.GetString(ctx, "COOKIECLOUD_PASSWORD", ""),
		EnableLocal: enableLocal,
		LocalDir:    s.localCookieCloudDir(),
	}
	var blacklist []string
	if s.deps.Config != nil {
		if rawBL, ok := s.deps.Config.GetRuntimeEnv(ctx, "COOKIECLOUD_BLACKLIST"); ok {
			blacklist = append(blacklist, parseCookieCloudBlacklistValue(rawBL)...)
		}
	}
	if s.deps.DB != nil {
		if rows, err := s.deps.DB.ListSites(ctx); err == nil {
			for _, row := range rows {
				if row.Note != nil {
					if bl, ok := parseCookieCloudFlexBool(row.Note["cookiecloud_blacklist"]); ok && bl {
						if d := strings.TrimSpace(row.Domain); d != "" {
							blacklist = append(blacklist, d)
						}
						if u := strings.TrimSpace(row.URL); u != "" {
							blacklist = append(blacklist, u)
						}
					}
				}
			}
		}
	}
	onlyOnInvalid := true
	if s.deps.DB != nil {
		if rawSN, ok, err := s.deps.DB.GetConfig(ctx, "SiteNetwork"); err == nil && ok && rawSN != nil {
			if snMap, isMap := rawSN.(map[string]any); isMap {
				if b, ok2 := parseCookieCloudFlexBool(snMap["cookiecloud_only_on_invalid"]); ok2 {
					onlyOnInvalid = b
				}
			}
		}
	}
	if s.deps.Config != nil {
		if rawFlag, ok := s.deps.Config.GetRuntimeEnv(ctx, "COOKIECLOUD_ONLY_ON_INVALID"); ok && rawFlag != nil {
			if b, ok2 := parseCookieCloudFlexBool(rawFlag); ok2 {
				onlyOnInvalid = b
			}
		}
	}
	proxyURL := s.resolveProxyURL(ctx)
	start := time.Now()
	report, err := s.deps.SiteChain.SyncCookieCloudWithOptions(ctx, cfg, chain.CookieCloudSyncOptions{
		Blacklist:     blacklist,
		OnlyOnInvalid: onlyOnInvalid,
		ProxyURL:      proxyURL,
	})
	elapsedMs := time.Since(start).Milliseconds()
	if err != nil {
		if s.deps.Logs != nil {
			s.deps.Logs.Logger(domain.ScopeSearch).WarnContext(ctx, "手动触发 CookieCloud 同步失败",
				"only_on_invalid", onlyOnInvalid,
				"elapsed_ms", elapsedMs,
				"actor", actorFromContext(ctx),
				"error", err.Error(),
			)
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
		return
	}
	if s.deps.Logs != nil {
		s.deps.Logs.Logger(domain.ScopeSearch).InfoContext(ctx, "手动触发 CookieCloud 同步完成",
			"total_domains", report.TotalDomains,
			"created_count", len(report.CreatedDomains),
			"updated_count", len(report.UpdatedDomains),
			"rss_updated_count", len(report.RSSUpdatedDomains),
			"skipped_healthy_count", len(report.SkippedHealthy),
			"patched_cf_count", len(report.PatchedCFOnly),
			"failed_count", len(report.FailedDomains),
			"skipped_unauth_count", len(report.SkippedUnauthDomains),
			"only_on_invalid", onlyOnInvalid,
			"elapsed_ms", elapsedMs,
			"actor", actorFromContext(ctx),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: formatCookieCloudSyncMessage(report), Data: report})
}

func parseCookieCloudFlexBool(raw any) (bool, bool) {
	switch v := raw.(type) {
	case bool:
		return v, true
	case int:
		return v != 0, true
	case int64:
		return v != 0, true
	case float64:
		return v != 0, true
	case string:
		low := strings.ToLower(strings.TrimSpace(v))
		switch low {
		case "true", "1", "yes", "on":
			return true, true
		case "false", "0", "no", "off":
			return false, true
		}
	}
	return false, false
}

func formatCookieCloudSyncMessage(report indexer.CookieCloudSyncReport) string {
	if report.TotalDomains == 0 {
		return "CookieCloud 同步完成：未拉取到任何有效站点 Cookie（请确认浏览器扩展已上传数据）"
	}
	created := len(report.CreatedDomains)
	updated := len(report.UpdatedDomains)
	rssUpdated := len(report.RSSUpdatedDomains)
	cf := len(report.PatchedCFOnly)
	skipped := len(report.SkippedHealthy)
	failed := len(report.FailedDomains)
	unauth := len(report.SkippedUnauthDomains)

	if created == 0 && updated == 0 && rssUpdated == 0 && cf == 0 && unauth > 0 && failed == 0 {
		return fmt.Sprintf("CookieCloud 同步完成：未完成站点认证，已跳过 %d 个私有站点同步，请先完成站点认证", unauth)
	}
	var parts []string
	if created > 0 || updated > 0 {
		parts = append(parts, fmt.Sprintf("新增 %d 站，更新 %d 站", created, updated))
	}
	if rssUpdated > 0 {
		parts = append(parts, fmt.Sprintf("补齐 RSS %d 站", rssUpdated))
	}
	if cf > 0 {
		parts = append(parts, fmt.Sprintf("补齐 CF %d 站", cf))
	}
	if skipped > 0 {
		parts = append(parts, fmt.Sprintf("跳过健康 %d 站", skipped))
	}
	if unauth > 0 {
		parts = append(parts, fmt.Sprintf("未认证跳过 %d 站", unauth))
	}
	if failed > 0 {
		parts = append(parts, fmt.Sprintf("校验失败 %d 站", failed))
	}
	if len(parts) == 0 {
		return "CookieCloud 同步完成"
	}
	return "CookieCloud 同步完成：" + strings.Join(parts, "，")
}

func (s *Server) handleSiteCircuitReset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID     int64  `json:"id"`
		Domain string `json:"domain"`
	}
	if r.Body != nil {
		if err := decodeJSONBody(r, &req); err != nil && !errors.Is(err, io.EOF) {
			writeDetailError(w, http.StatusBadRequest, "请求体无效")
			return
		}
	}
	targetDomain := strings.TrimSpace(req.Domain)
	if req.ID < 0 {
		writeDetailError(w, http.StatusBadRequest, "站点 ID 无效")
		return
	}
	if req.ID > 0 {
		if s.deps.DB == nil {
			writeDetailError(w, http.StatusInternalServerError, "数据库未初始化")
			return
		}
		existing, gerr := s.deps.DB.GetSiteByID(r.Context(), req.ID)
		if gerr != nil {
			writeDetailError(w, http.StatusInternalServerError, "查询站点失败")
			return
		}
		if existing == nil {
			writeDetailError(w, http.StatusNotFound, "站点不存在")
			return
		}
		if targetDomain == "" {
			targetDomain = normalizeExistingSiteRowDomain(*existing)
		}
	}
	if s.deps.SiteSentinel != nil {
		if targetDomain != "" {
			s.deps.SiteSentinel.ClearState(targetDomain)
		} else {
			s.deps.SiteSentinel.ResetAll()
		}
	}
	if s.deps.DB != nil {
		_ = s.deps.DB.ResetSiteStatisticState(r.Context(), targetDomain)
	}
	if s.deps.Logs != nil {
		siteLabel := targetDomain
		if siteLabel == "" {
			siteLabel = "all"
		}
		s.deps.Logs.Logger(domain.ScopeSearch).InfoContext(r.Context(), "已手动解除站点熔断状态",
			"site", siteLabel,
			"actor", actorFromContext(r.Context()),
		)
	}
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Message: "站点熔断状态已重置"})
}

func (s *Server) handleGetSiteByDomain(w http.ResponseWriter, r *http.Request) {
	dom := indexer.NormalizeDomain(r.PathValue("domain"))
	rows, err := s.deps.DB.ListSites(r.Context())
	if err != nil {
		writeDetailError(w, http.StatusInternalServerError, "查询站点失败")
		return
	}
	for _, row := range rows {
		if indexer.NormalizeDomain(row.Domain) == dom || indexer.NormalizeDomain(row.URL) == dom {
			writeJSON(w, http.StatusOK, formatSiteRowForRequest(r, row))
			return
		}
	}
	// 精确未命中时兼容子域名匹配（例如 kp.m-team.cc 匹配 m-team.cc）
	for _, row := range rows {
		if hostMatchesSiteDomain(dom, indexer.NormalizeDomain(row.Domain)) ||
			hostMatchesSiteDomain(dom, indexer.NormalizeDomain(row.URL)) {
			writeJSON(w, http.StatusOK, formatSiteRowForRequest(r, row))
			return
		}
	}
	writeDetailError(w, http.StatusNotFound, "站点不存在")
}

// ==================== /api/v1/search/* ====================

const (
	lastSearchTTL      = 15 * time.Minute
	maxLastSearchItems = 1000
	maxLastSearchUsers = 32
)

func lastSearchUserKey(ctx context.Context) string {
	if p, ok := PrincipalFromContext(ctx); ok && p != nil {
		actor := ""
		if p.User != nil {
			actor = strings.ToLower(strings.TrimSpace(p.User.Name))
		}
		if p.AuthMethod == "api_token" {
			if actor == "" {
				return "api_token:_default"
			}
			return "api_token:" + actor
		}
		if actor != "" {
			return "user:" + actor
		}
	}
	return "_default"
}

func (s *Server) setLastSearch(ctx context.Context, items []indexer.SearchResultItem) {
	if len(items) > maxLastSearchItems {
		items = items[:maxLastSearchItems]
	}
	cp := make([]indexer.SearchResultItem, len(items))
	copy(cp, items)
	key := lastSearchUserKey(ctx)
	now := time.Now()
	s.lastSearchMu.Lock()
	if s.lastSearchByUser == nil {
		s.lastSearchByUser = make(map[string]userLastSearchEntry)
	}
	if _, exists := s.lastSearchByUser[key]; !exists && len(s.lastSearchByUser) >= maxLastSearchUsers {
		for k, ent := range s.lastSearchByUser {
			if now.Sub(ent.updatedAt) > lastSearchTTL {
				delete(s.lastSearchByUser, k)
			}
		}
		if len(s.lastSearchByUser) >= maxLastSearchUsers {
			oldestKey := ""
			var oldestAt time.Time
			for k, ent := range s.lastSearchByUser {
				if oldestKey == "" || ent.updatedAt.Before(oldestAt) {
					oldestKey = k
					oldestAt = ent.updatedAt
				}
			}
			if oldestKey != "" {
				delete(s.lastSearchByUser, oldestKey)
			}
		}
	}
	s.lastSearchByUser[key] = userLastSearchEntry{
		items:     cp,
		updatedAt: now,
	}
	s.lastSearchMu.Unlock()
}

func (s *Server) getLastSearch(ctx context.Context) []indexer.SearchResultItem {
	key := lastSearchUserKey(ctx)
	now := time.Now()
	s.lastSearchMu.RLock()
	ent, ok := s.lastSearchByUser[key]
	if !ok || len(ent.items) == 0 {
		s.lastSearchMu.RUnlock()
		return []indexer.SearchResultItem{}
	}
	if !ent.updatedAt.IsZero() && now.Sub(ent.updatedAt) > lastSearchTTL {
		s.lastSearchMu.RUnlock()
		s.lastSearchMu.Lock()
		if cur, exists := s.lastSearchByUser[key]; exists && !cur.updatedAt.IsZero() && now.Sub(cur.updatedAt) > lastSearchTTL {
			delete(s.lastSearchByUser, key)
		}
		s.lastSearchMu.Unlock()
		return []indexer.SearchResultItem{}
	}
	items := make([]indexer.SearchResultItem, len(ent.items))
	copy(items, ent.items)
	s.lastSearchMu.RUnlock()
	return items
}

func (s *Server) lastSearchCount() int {
	now := time.Now()
	s.lastSearchMu.RLock()
	total := 0
	for _, ent := range s.lastSearchByUser {
		if len(ent.items) == 0 || (!ent.updatedAt.IsZero() && now.Sub(ent.updatedAt) > lastSearchTTL) {
			continue
		}
		total += len(ent.items)
	}
	s.lastSearchMu.RUnlock()
	return total
}

func (s *Server) clearLastSearch() int {
	now := time.Now()
	s.lastSearchMu.Lock()
	total := 0
	for _, ent := range s.lastSearchByUser {
		if len(ent.items) == 0 || (!ent.updatedAt.IsZero() && now.Sub(ent.updatedAt) > lastSearchTTL) {
			continue
		}
		total += len(ent.items)
	}
	clear(s.lastSearchByUser)
	s.lastSearchMu.Unlock()
	return total
}

func isAdminSearchViewer(ctx context.Context) bool {
	p, ok := PrincipalFromContext(ctx)
	return ok && p != nil && p.IsAdmin()
}

// sanitizeSearchResultItem 深拷贝单条搜索结果并对非管理员脱敏种子链接与详情页中的敏感凭据，
// 绝不原地修改共享切片或影响管理员/后台下载链。
func sanitizeSearchResultItem(it indexer.SearchResultItem) indexer.SearchResultItem {
	cp := it
	if cp.Torrent.Enclosure != "" {
		cp.Torrent.Enclosure = maskSensitiveURLCredentials(cp.Torrent.Enclosure)
	}
	if cp.Torrent.PageURL != "" {
		cp.Torrent.PageURL = maskSensitiveURLCredentials(cp.Torrent.PageURL)
	}
	if len(it.Torrent.Labels) > 0 {
		cp.Torrent.Labels = append([]string(nil), it.Torrent.Labels...)
	}
	return cp
}

func sanitizeSearchItemsForViewer(ctx context.Context, items []indexer.SearchResultItem) []indexer.SearchResultItem {
	if isAdminSearchViewer(ctx) || len(items) == 0 {
		return items
	}
	out := make([]indexer.SearchResultItem, len(items))
	for i, it := range items {
		out[i] = sanitizeSearchResultItem(it)
	}
	return out
}

func sanitizeSearchSSEEventForViewer(ctx context.Context, ev indexer.SearchSSEEvent) indexer.SearchSSEEvent {
	if isAdminSearchViewer(ctx) || len(ev.Items) == 0 {
		return ev
	}
	cp := ev
	cp.Items = sanitizeSearchItemsForViewer(ctx, ev.Items)
	return cp
}

func (s *Server) handleSearchLast(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, sanitizeSearchItemsForViewer(r.Context(), s.getLastSearch(r.Context())))
}

func parseSiteIDsParam(raw string) []int64 {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []int64
	for _, part := range strings.Split(raw, ",") {
		if id, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

func looksLikeMediaIdentifier(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "themoviedb:") || strings.HasPrefix(s, "tmdb:") || strings.HasPrefix(s, "douban:") || strings.HasPrefix(s, "bangumi:") || strings.HasPrefix(s, "anilist:") {
		return true
	}
	if len(s) >= 7 && strings.HasPrefix(s, "tt") {
		for _, ch := range s[2:] {
			if ch < '0' || ch > '9' {
				return false
			}
		}
		return true
	}
	return false
}

func (s *Server) resolveSearchMedia(ctx context.Context, mediaID string, mtype domain.MediaType, titleHint, yearHint string) *domain.MediaInfo {
	if s.deps.Metadata == nil || strings.TrimSpace(mediaID) == "" {
		return nil
	}
	q := metadata.ScrapeQuery{
		MediaType:   mtype,
		Title:       strings.TrimSpace(titleHint),
		Year:        strings.TrimSpace(yearHint),
		Lightweight: true,
	}
	low := strings.ToLower(strings.TrimSpace(mediaID))
	switch {
	case strings.HasPrefix(low, "themoviedb:"):
		q.TMDBID, _ = strconv.Atoi(strings.TrimPrefix(low, "themoviedb:"))
	case strings.HasPrefix(low, "tmdb:"):
		q.TMDBID, _ = strconv.Atoi(strings.TrimPrefix(low, "tmdb:"))
	case strings.HasPrefix(low, "douban:"):
		q.DoubanID = strings.TrimPrefix(strings.TrimSpace(mediaID), "douban:")
	case strings.HasPrefix(low, "bangumi:"):
		q.BangumiID, _ = strconv.Atoi(strings.TrimPrefix(low, "bangumi:"))
	case strings.HasPrefix(low, "anilist:"):
		q.AniListID, _ = strconv.Atoi(strings.TrimPrefix(low, "anilist:"))
	case strings.HasPrefix(low, "tt"):
		q.IMDBID = low
	default:
		if n, err := strconv.Atoi(low); err == nil && n > 0 {
			q.TMDBID = n
		} else {
			q.Title = strings.TrimSpace(mediaID)
		}
	}
	res, err := s.deps.Metadata.Scrape(ctx, q)
	if err == nil && res != nil && res.Media != nil {
		return res.Media
	}
	if strings.TrimSpace(titleHint) != "" {
		return &domain.MediaInfo{
			Title:  strings.TrimSpace(titleHint),
			Year:   strings.TrimSpace(yearHint),
			Type:   mtype,
			TMDBID: q.TMDBID,
			IMDBID: q.IMDBID,
		}
	}
	return nil
}

func (s *Server) loadDefaultIndexerSiteIDs(ctx context.Context) []int64 {
	if s.deps.DB == nil {
		return nil
	}
	raw, ok, err := s.deps.DB.GetConfig(ctx, "IndexerSites")
	if err != nil || !ok || raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var ids []int64
	if json.Unmarshal(b, &ids) == nil && len(ids) > 0 {
		return ids
	}
	return nil
}

func (s *Server) buildSearchParams(r *http.Request, mediaID string) chain.SearchChainParams {
	ctx := r.Context()
	q := r.URL.Query()
	keyword := strings.TrimSpace(q.Get("keyword"))
	titleHint := strings.TrimSpace(q.Get("title"))
	yearHint := strings.TrimSpace(q.Get("year"))
	mtype := domain.NormalizeMediaType(q.Get("mtype"))
	if mtype == domain.MediaTypeUnknown {
		mtype = domain.NormalizeMediaType(q.Get("type"))
	}

	resolvedMediaID := strings.TrimSpace(mediaID)
	if resolvedMediaID == "" && looksLikeMediaIdentifier(keyword) {
		resolvedMediaID = keyword
		keyword = ""
	}

	var targetMedia *domain.MediaInfo
	if resolvedMediaID != "" {
		targetMedia = s.resolveSearchMedia(ctx, resolvedMediaID, mtype, titleHint, yearHint)
		if targetMedia != nil && mtype == domain.MediaTypeUnknown {
			mtype = targetMedia.Type
		}
	}

	var kws []string
	if keyword != "" {
		kws = append(kws, keyword)
	} else if targetMedia == nil && titleHint != "" {
		kws = append(kws, titleHint)
	} else if targetMedia == nil && resolvedMediaID != "" {
		kws = append(kws, resolvedMediaID)
	}

	var seasonPtr *int
	if sv := parseIntQuery(r, "season", -1); sv >= 0 {
		seasonPtr = &sv
	}

	rawSites := strings.TrimSpace(q.Get("sites"))
	siteIDs := parseSiteIDsParam(rawSites)
	if len(siteIDs) == 0 && !strings.EqualFold(rawSites, "all") {
		if defSites := s.loadDefaultIndexerSiteIDs(ctx); len(defSites) > 0 {
			// 仅当默认索引站点中至少有 1 个当前可用站点时才应用，避免启动瞬态认证未完成导致返回空列表
			if s.deps.SiteChain == nil || s.deps.SiteChain.HasAnyActiveSite(ctx, defSites) {
				siteIDs = defSites
			}
		}
	}

	rawRule := strings.TrimSpace(q.Get("rule_group"))
	if rawRule == "" {
		rawRule = strings.TrimSpace(q.Get("rule_groups"))
	}
	disableFilter := false
	var filterNames []string
	switch strings.ToLower(rawRule) {
	case "none", "__none__", "off", "false":
		disableFilter = true
		rawRule = ""
	default:
		if strings.Contains(rawRule, ",") {
			for _, part := range strings.Split(rawRule, ",") {
				if p := strings.TrimSpace(part); p != "" {
					filterNames = append(filterNames, p)
				}
			}
			rawRule = ""
		}
	}

	mediaCategory := ""
	if targetMedia != nil {
		mediaCategory = strings.TrimSpace(targetMedia.Category)
		if mediaCategory == "" && s.deps.CategoryMatcher != nil {
			mediaCategory = strings.TrimSpace(s.deps.CategoryMatcher.MatchMediaInfo(targetMedia))
			targetMedia.Category = mediaCategory
		}
	}

	epGroup := strings.TrimSpace(q.Get("episode_group"))
	if epGroup == "" && targetMedia != nil {
		epGroup = strings.TrimSpace(targetMedia.EpisodeGroup)
	}

	return chain.SearchChainParams{
		Keywords:           kws,
		Media:              targetMedia,
		MediaType:          mtype,
		MediaCategory:      mediaCategory,
		Season:             seasonPtr,
		SiteIDs:            siteIDs,
		FilterProfileName:  rawRule,
		FilterProfileNames: filterNames,
		DisableFilter:      disableFilter,
		EpisodeGroup:       epGroup,
		EpisodeRemapHook:   s.episodeRemapHooks(),
	}
}

func (s *Server) handleSearchTitle(w http.ResponseWriter, r *http.Request) {
	s.executeSyncSearch(w, r, "")
}

func (s *Server) handleSearchMedia(w http.ResponseWriter, r *http.Request) {
	s.executeSyncSearch(w, r, r.PathValue("mediaid"))
}

func (s *Server) executeSyncSearch(w http.ResponseWriter, r *http.Request, mediaID string) {
	if s.deps.SearchChain == nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: []any{}})
		return
	}
	params := s.buildSearchParams(r, mediaID)
	if blocked, skipped, msg := s.isSiteAuthBlockedForSearch(r.Context(), params.SiteIDs); blocked {
		writeJSON(w, http.StatusOK, APIResponse{
			Success: false,
			Message: msg,
			Data:    s.siteAuthRequiredData(skipped),
		})
		return
	}
	items, err := s.deps.SearchChain.SearchStream(r.Context(), params, nil)
	if err != nil {
		writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error(), Data: []any{}})
		return
	}
	viewItems := sanitizeSearchItemsForViewer(r.Context(), items)
	s.setLastSearch(r.Context(), viewItems)
	writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: viewItems})
}

func (s *Server) handleSearchTitleStream(w http.ResponseWriter, r *http.Request) {
	s.executeSSESearch(w, r, "")
}

func (s *Server) handleSearchMediaStream(w http.ResponseWriter, r *http.Request) {
	s.executeSSESearch(w, r, r.PathValue("mediaid"))
}

func (s *Server) executeSSESearch(w http.ResponseWriter, r *http.Request, mediaID string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeDetailError(w, http.StatusInternalServerError, "当前连接不支持 SSE 推流")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	emit := func(evName string, payload any) {
		raw, err := json.Marshal(payload)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", evName, raw)
		flusher.Flush()
	}

	if s.deps.SearchChain == nil {
		emit("done", map[string]any{"total": 0})
		return
	}
	params := s.buildSearchParams(r, mediaID)
	if blocked, skipped, msg := s.isSiteAuthBlockedForSearch(r.Context(), params.SiteIDs); blocked {
		errPayload := s.siteAuthRequiredData(skipped)
		errPayload["message"] = msg
		emit("error", errPayload)
		return
	}
	doneEmitted := false
	items, err := s.deps.SearchChain.SearchStream(r.Context(), params, func(ev indexer.SearchSSEEvent) {
		if ev.Event == indexer.SSEEventDone {
			doneEmitted = true
		}
		emit(string(ev.Event), sanitizeSearchSSEEventForViewer(r.Context(), ev))
	})
	if err != nil {
		emit("error", map[string]any{"message": err.Error()})
		return
	}
	s.setLastSearch(r.Context(), sanitizeSearchItemsForViewer(r.Context(), items))
	if !doneEmitted {
		emit("done", map[string]any{"total": len(items)})
	}
}

func (s *Server) handleTorrentParse(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title    string `json:"title"`
		Subtitle string `json:"subtitle"`
	}
	if err := decodeJSONBody(r, &req); err != nil {
		writeDetailError(w, http.StatusBadRequest, "请求体无效")
		return
	}
	if s.deps.Recognizer != nil {
		parsed, err := s.deps.Recognizer.Parse(r.Context(), req.Title, req.Subtitle, nil, false)
		if err != nil {
			writeJSON(w, http.StatusOK, APIResponse{Success: false, Message: err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, APIResponse{Success: true, Data: parsed})
		return
	}
	writeJSON(w, http.StatusOK, APIResponse{
		Success: true,
		Data:    &domain.ParsedMedia{OrgString: req.Title, Subtitle: req.Subtitle, Title: req.Title, Type: domain.MediaTypeUnknown},
	})
}
