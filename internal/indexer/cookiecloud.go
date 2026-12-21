package indexer

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"golang.org/x/net/html"
)

var ignoredCookieNames = map[string]struct{}{
	"CookieAutoDeleteBrowsingDataCleanup": {},
	"CookieAutoDeleteCleaningDiscarded":   {},
}

// CookieCloudConfig 定义 CookieCloud 远程或本地同步参数。
type CookieCloudConfig struct {
	ServerURL   string `json:"server_url"`
	UUID        string `json:"uuid"`
	Password    string `json:"-"` // 严禁序列化明文
	EnableLocal bool   `json:"enable_local"`
	LocalDir    string `json:"local_dir,omitempty"`
}

// CookieCloudDomainData 表示单个域名从 CookieCloud 解密得到的 Cookie、cf_clearance 与透传 UA。
type CookieCloudDomainData struct {
	Domain      string
	Cookie      string
	CFClearance string
	UserAgent   string
}

// CookieCloudSyncReport 汇总一次增量安全同步结果（严禁包含 Cookie 明文）。
type CookieCloudSyncReport struct {
	TotalDomains         int      `json:"total_domains"`
	CreatedDomains       []string `json:"created_domains,omitempty"`
	UpdatedDomains       []string `json:"updated_domains,omitempty"`
	RSSUpdatedDomains    []string `json:"rss_updated_domains,omitempty"`
	SkippedHealthy       []string `json:"skipped_healthy,omitempty"`
	PatchedCFOnly        []string `json:"patched_cf_only,omitempty"`
	SkippedBlacklisted   []string `json:"skipped_blacklisted,omitempty"`
	SkippedUnauthDomains []string `json:"skipped_unauth_domains,omitempty"`
	FailedDomains        []string `json:"failed_domains,omitempty"`
	Error                string   `json:"error,omitempty"`
}

// CookieCloudClient 实现 CookieCloud AES-CBC 解密与「仅失活覆盖 + UA/cf_clearance 透传」同步策略。
type CookieCloudClient struct {
	cfg        CookieCloudConfig
	httpClient *http.Client
}

// NewCookieCloudClient 创建 CookieCloud 客户端。
func NewCookieCloudClient(cfg CookieCloudConfig, cli *http.Client) *CookieCloudClient {
	if cli == nil {
		cli = &http.Client{Timeout: 20 * time.Second}
	}
	return &CookieCloudClient{cfg: cfg, httpClient: cli}
}

type ccEnvelope struct {
	Encrypted string `json:"encrypted"`
	UserAgent string `json:"user_agent,omitempty"`
	UA        string `json:"ua,omitempty"`
}

type ccCookieItem struct {
	Domain string `json:"domain"`
	Name   string `json:"name"`
	Value  string `json:"value"`
}

// Download 拉取并解密 CookieCloud 密文，返回按规范域名分组的 Cookie 与 UA 信息。
func (c *CookieCloudClient) Download(ctx context.Context) (map[string]CookieCloudDomainData, error) {
	uuid := strings.TrimSpace(c.cfg.UUID)
	pass := strings.TrimSpace(c.cfg.Password)
	if (!c.cfg.EnableLocal && strings.TrimSpace(c.cfg.ServerURL) == "") || uuid == "" || pass == "" {
		return nil, errors.New("CookieCloud 参数不完整")
	}

	var env ccEnvelope
	if c.cfg.EnableLocal {
		var err error
		env, err = c.loadLocal(uuid)
		if err != nil {
			return nil, err
		}
	} else {
		base := strings.TrimRight(strings.TrimSpace(c.cfg.ServerURL), "/")
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/get/"+uuid, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, fmt.Errorf("请求 CookieCloud 服务器失败: %w", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("CookieCloud 返回异常 HTTP 状态码: %d", resp.StatusCode)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("解析 CookieCloud 响应失败: %w", err)
		}
	}

	if strings.TrimSpace(env.Encrypted) == "" {
		return nil, errors.New("CookieCloud 响应缺少 encrypted 密文")
	}

	passphrase := deriveCookieCloudKey(uuid, pass)
	plaintext, err := DecryptCryptoJSAESCBC(env.Encrypted, passphrase)
	if err != nil {
		return nil, fmt.Errorf("CookieCloud AES-CBC 解密失败: %w", err)
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(plaintext, &payload); err != nil {
		return nil, fmt.Errorf("解析 CookieCloud 明文 JSON 失败: %w", err)
	}

	globalUA := SanitizeHTTPHeaderValue(firstNonEmpty(env.UserAgent, env.UA))
	if uaRaw, ok := payload["user_agent"]; ok {
		var s string
		if json.Unmarshal(uaRaw, &s) == nil {
			if clean := SanitizeHTTPHeaderValue(s); clean != "" {
				globalUA = clean
			}
		}
	} else if uaRaw, ok := payload["ua"]; ok {
		var s string
		if json.Unmarshal(uaRaw, &s) == nil {
			if clean := SanitizeHTTPHeaderValue(s); clean != "" {
				globalUA = clean
			}
		}
	}

	cookieMapRaw := payload
	if nested, ok := payload["cookie_data"]; ok {
		var inner map[string]json.RawMessage
		if json.Unmarshal(nested, &inner) == nil {
			cookieMapRaw = inner
		}
	}

	// 按字典序遍历 cookie_data 键，确保多组同域 Cookie 归并顺序 100% 确定
	rawKeys := make([]string, 0, len(cookieMapRaw))
	for k := range cookieMapRaw {
		rawKeys = append(rawKeys, k)
	}
	sort.Strings(rawKeys)

	domainItems := make(map[string][]ccCookieItem)
	domainCF := make(map[string]string)
	for _, rk := range rawKeys {
		var items []ccCookieItem
		if err := json.Unmarshal(cookieMapRaw[rk], &items); err != nil {
			continue
		}
		for _, item := range items {
			d := NormalizeDomain(item.Domain)
			name := strings.TrimSpace(item.Name)
			val := strings.TrimSpace(item.Value)
			// 逐条校验非法控制字符与 Cookie 分隔符，仅丢弃脏条目而非清空整站 Cookie
			if d == "" || name == "" || strings.ContainsAny(name, "=;") || !isValidHTTPHeaderValue(name) || !isValidHTTPHeaderValue(val) || strings.ContainsRune(val, ';') {
				continue
			}
			if _, ignored := ignoredCookieNames[name]; ignored {
				continue
			}
			if name == "cf_clearance" && val != "" {
				if domainCF[d] == "" {
					domainCF[d] = val
				}
			}
			domainItems[d] = append(domainItems[d], ccCookieItem{Domain: d, Name: name, Value: val})
		}
	}

	result := make(map[string]CookieCloudDomainData, len(domainItems))
	for dom, items := range domainItems {
		onlyCF := true
		order := make([]string, 0, len(items)+1)
		vals := make(map[string]string, len(items)+1)
		for _, it := range items {
			if it.Name != "cf_clearance" {
				onlyCF = false
			}
			if prev, dup := vals[it.Name]; dup {
				// 已有非空值则保持先见优先；若先前为空值而后续有非空值则补齐
				if prev == "" && it.Value != "" {
					vals[it.Name] = it.Value
				}
				continue
			}
			order = append(order, it.Name)
			vals[it.Name] = it.Value
		}
		if onlyCF || len(order) == 0 {
			continue
		}
		cfVal := vals["cf_clearance"]
		// 浏览器常将 cf_clearance 作用域挂在父域（如 .0ff.cc），而会话 Cookie 在子域（如 pt.0ff.cc）；
		// 按 RFC 6265 继承最近父域的 cf_clearance，防止子域站丢失过盾凭据。
		if cfVal == "" {
			for _, parent := range parentDomains(dom) {
				if pcf := domainCF[parent]; pcf != "" {
					cfVal = pcf
					if _, exists := vals["cf_clearance"]; !exists {
						order = append(order, "cf_clearance")
					}
					vals["cf_clearance"] = cfVal
					break
				}
			}
		}
		parts := make([]string, 0, len(order))
		for _, name := range order {
			parts = append(parts, name+"="+vals[name])
		}
		result[dom] = CookieCloudDomainData{
			Domain:      dom,
			Cookie:      strings.Join(parts, "; "),
			CFClearance: cfVal,
			UserAgent:   globalUA,
		}
	}
	return result, nil
}

func (c *CookieCloudClient) loadLocal(uuid string) (ccEnvelope, error) {
	if strings.ContainsAny(uuid, `/\`) || strings.Contains(uuid, "..") {
		return ccEnvelope{}, errors.New("拦截非法的本地 CookieCloud UUID")
	}
	baseDir, err := filepath.Abs(c.cfg.LocalDir)
	if err != nil || baseDir == "" {
		return ccEnvelope{}, errors.New("本地 CookieCloud 目录未配置")
	}
	targetPath, err := filepath.Abs(filepath.Join(baseDir, uuid+".json"))
	if err != nil || !strings.HasPrefix(targetPath, baseDir+string(os.PathSeparator)) {
		return ccEnvelope{}, errors.New("拦截越界的本地 CookieCloud 文件路径")
	}
	raw, err := os.ReadFile(targetPath)
	if err != nil {
		return ccEnvelope{}, fmt.Errorf("读取本地 CookieCloud 文件失败: %w", err)
	}
	var env ccEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return ccEnvelope{}, err
	}
	return env, nil
}

// SiteLivenessChecker 检测站点现有 Cookie 是否依然有效。
type SiteLivenessChecker func(ctx context.Context, site RuntimeSiteConfig) bool

// SiteCredentialUpdater 持久化更新站点 Cookie 与 UA。
type SiteCredentialUpdater func(ctx context.Context, siteID int64, cookie string, ua string) error

// SiteAutoCreator 对 CookieCloud 中命中内置站点目录但本地尚未建站的域名执行自动创建。
// 返回 created=true 表示成功新增站点；created=false 且 err==nil 表示非目标站或需静默跳过。
type SiteAutoCreator func(ctx context.Context, domain string, data CookieCloudDomainData) (created bool, err error)

// SyncOnlyWhenExpired 严格执行「仅现有 Cookie 测活失效才覆盖」策略，并透传 UA 与 cf_clearance。
func (c *CookieCloudClient) SyncOnlyWhenExpired(
	ctx context.Context,
	sites []RuntimeSiteConfig,
	checker SiteLivenessChecker,
	updater SiteCredentialUpdater,
) (CookieCloudSyncReport, error) {
	return c.SyncWithAutoCreate(ctx, sites, checker, updater, nil)
}

// MergeCookieCloudData 将同站多主机（如父域 .0ff.cc 与子域 pt.0ff.cc）的 Cookie 数据安全合并，
// 同名 Cookie 以 override（更具体主机）优先，并保留 cf_clearance 与透传 UA。
func MergeCookieCloudData(base, override CookieCloudDomainData) CookieCloudDomainData {
	if strings.TrimSpace(base.Cookie) == "" {
		return override
	}
	if strings.TrimSpace(override.Cookie) == "" {
		return base
	}
	order := make([]string, 0, 16)
	vals := make(map[string]string, 16)
	parseInto := func(raw string) {
		for _, part := range strings.Split(raw, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			idx := strings.IndexByte(part, '=')
			if idx <= 0 {
				continue
			}
			name := strings.TrimSpace(part[:idx])
			val := strings.TrimSpace(part[idx+1:])
			if name == "" {
				continue
			}
			if _, exists := vals[name]; !exists {
				order = append(order, name)
			}
			vals[name] = val
		}
	}
	parseInto(base.Cookie)
	parseInto(override.Cookie)

	parts := make([]string, 0, len(order))
	for _, name := range order {
		parts = append(parts, name+"="+vals[name])
	}
	cfVal := firstNonEmpty(override.CFClearance, base.CFClearance)
	if cfVal == "" {
		cfVal = vals["cf_clearance"]
	}
	return CookieCloudDomainData{
		Domain:      firstNonEmpty(override.Domain, base.Domain),
		Cookie:      strings.Join(parts, "; "),
		CFClearance: cfVal,
		UserAgent:   firstNonEmpty(override.UserAgent, base.UserAgent),
	}
}

// LookupCookieCloudForSite 从 CookieCloud 解密结果中为指定站点解析并合并匹配的 Cookie 数据：
// 兼容二级根域、子域主机与同站多别名组合（如 0ff.cc + pt.0ff.cc、m-team.cc + m-team.io），
// 同时通过 isOtherCatalogDomain 防止不同子站串用（如 u2.dmhy.org 与 dmhy.org）。
func LookupCookieCloudForSite(
	downloaded map[string]CookieCloudDomainData,
	siteDomain, siteURL string,
	catalogDef *SiteDefinition,
	isOtherCatalogDomain func(ccDomain string) bool,
	extraAliasHosts ...string,
) (CookieCloudDomainData, bool) {
	if len(downloaded) == 0 {
		return CookieCloudDomainData{}, false
	}
	domHost := NormalizeDomain(siteDomain)
	urlHost := NormalizeDomain(siteURL)
	var catDom, catURLHost string
	if catalogDef != nil {
		catDom = NormalizeDomain(catalogDef.Domain)
		catURLHost = NormalizeDomain(catalogDef.URL)
	}

	// 按从宽到窄顺序收集已命中的精确主机键，使新域/子域主机 Cookie 覆盖旧别名/父域同名 Cookie
	candidateKeys := make([]string, 0, 8+len(extraAliasHosts))
	seenKey := make(map[string]struct{}, 8+len(extraAliasHosts))
	addKey := func(k string) {
		k = NormalizeDomain(k)
		if k == "" {
			return
		}
		if _, ok := seenKey[k]; ok {
			return
		}
		seenKey[k] = struct{}{}
		candidateKeys = append(candidateKeys, k)
	}
	for _, alias := range extraAliasHosts {
		normAlias := NormalizeDomain(alias)
		if normAlias != "" && normAlias != catURLHost && normAlias != urlHost {
			addKey(normAlias)
		}
	}
	addKey(domHost)
	addKey(catDom)
	for _, alias := range extraAliasHosts {
		normAlias := NormalizeDomain(alias)
		if normAlias != "" && catURLHost != "" && strings.HasSuffix(catURLHost, "."+normAlias) {
			candidateKeys = append(candidateKeys, normAlias)
		}
	}
	addKey(catURLHost)
	addKey(urlHost)

	var merged CookieCloudDomainData
	found := false
	for _, k := range candidateKeys {
		if data, ok := downloaded[k]; ok {
			if !found {
				merged = data
				found = true
			} else {
				merged = MergeCookieCloudData(merged, data)
			}
		}
	}
	if found {
		return merged, true
	}

	// 回退 1：站点或目录 URL 为子域主机（如 pt.0ff.cc / xp.m-team.io）而 CookieCloud 仅存父域（0ff.cc / m-team.io）
	for _, host := range []string{urlHost, catURLHost, domHost} {
		for _, parent := range parentDomains(host) {
			if isOtherCatalogDomain != nil && isOtherCatalogDomain(parent) {
				continue
			}
			if data, ok := downloaded[parent]; ok {
				return data, true
			}
		}
	}

	// 回退 2：站点按二级根域登记（如 0ff.cc）而 CookieCloud 仅存子域（如 pt.0ff.cc）
	rootCandidates := make([]string, 0, 2+len(extraAliasHosts))
	seenRoot := make(map[string]struct{}, 4)
	addRoot := func(r string) {
		r = NormalizeDomain(r)
		if r == "" {
			return
		}
		if _, ok := seenRoot[r]; ok {
			return
		}
		seenRoot[r] = struct{}{}
		rootCandidates = append(rootCandidates, r)
	}
	addRoot(domHost)
	addRoot(catDom)
	for _, alias := range extraAliasHosts {
		addRoot(alias)
	}
	var subMatches []string
	for ccDom := range downloaded {
		if isOtherCatalogDomain != nil && isOtherCatalogDomain(ccDom) {
			continue
		}
		for _, root := range rootCandidates {
			if strings.HasSuffix(ccDom, "."+root) {
				subMatches = append(subMatches, ccDom)
				break
			}
		}
	}
	if len(subMatches) > 0 {
		sort.Strings(subMatches)
		for _, k := range subMatches {
			if !found {
				merged = downloaded[k]
				found = true
			} else {
				merged = MergeCookieCloudData(merged, downloaded[k])
			}
		}
		return merged, true
	}
	return CookieCloudDomainData{}, false
}

// CookieCloudSiteMatcher 为指定站点从已下载的 CookieCloud 数据中查找对应域名凭据。
type CookieCloudSiteMatcher func(downloaded map[string]CookieCloudDomainData, site RuntimeSiteConfig) (CookieCloudDomainData, bool)

// SyncDownloadedSites 使用已下载解密的 CookieCloud 数据，对已有站点执行「仅失活覆盖 + UA/cf_clearance 增量补全」。
func SyncDownloadedSites(
	ctx context.Context,
	downloaded map[string]CookieCloudDomainData,
	sites []RuntimeSiteConfig,
	checker SiteLivenessChecker,
	updater SiteCredentialUpdater,
	matcher CookieCloudSiteMatcher,
) CookieCloudSyncReport {
	report := CookieCloudSyncReport{TotalDomains: len(downloaded)}
	for _, site := range sites {
		if site.Public {
			continue
		}
		dom := NormalizeDomain(firstNonEmpty(site.Domain, site.URL))
		var (
			ccData CookieCloudDomainData
			ok     bool
		)
		if matcher != nil {
			ccData, ok = matcher(downloaded, site)
		} else {
			ccData, ok = LookupCookieCloudForSite(downloaded, site.Domain, site.URL, nil, nil)
		}
		if !ok {
			continue
		}

		cleanCookie := SanitizeCookieHeader(ccData.Cookie)
		cleanCF := SanitizeHTTPHeaderValue(ccData.CFClearance)
		cleanUA := SanitizeHTTPHeaderValue(ccData.UserAgent)
		if cleanCookie == "" {
			continue
		}

		// 若站点已有 Cookie 且测活仍健康，严禁盲目覆盖；仅在缺少 cf_clearance 或 UA 时无痛补全
		if strings.TrimSpace(site.Cookie) != "" && checker != nil && checker(ctx, site) {
			patchedCookie := mergeCFClearance(site.Cookie, cleanCF)
			patchedUA := site.UA
			if strings.TrimSpace(patchedUA) == "" && cleanUA != "" {
				patchedUA = cleanUA
			}
			if patchedCookie != site.Cookie || patchedUA != site.UA {
				if updater != nil {
					if uerr := updater(ctx, site.ID, patchedCookie, patchedUA); uerr != nil {
						report.FailedDomains = append(report.FailedDomains, dom)
						continue
					}
				}
				report.PatchedCFOnly = append(report.PatchedCFOnly, dom)
			} else {
				report.SkippedHealthy = append(report.SkippedHealthy, dom)
			}
			continue
		}

		// 现有站点为空或测活失效 -> 覆盖同步新 Cookie + 透传 UA
		newUA := firstNonEmpty(cleanUA, SanitizeHTTPHeaderValue(site.UA))
		if updater != nil {
			if uerr := updater(ctx, site.ID, cleanCookie, newUA); uerr != nil {
				report.FailedDomains = append(report.FailedDomains, dom)
				continue
			}
		}
		report.UpdatedDomains = append(report.UpdatedDomains, dom)
	}
	return report
}

// SyncWithAutoCreate 执行 CookieCloud 同步：先安全更新已有站点，再按可选 creator 对未建站的内置已知 PT 站点自动建站。
func (c *CookieCloudClient) SyncWithAutoCreate(
	ctx context.Context,
	sites []RuntimeSiteConfig,
	checker SiteLivenessChecker,
	updater SiteCredentialUpdater,
	creator SiteAutoCreator,
) (CookieCloudSyncReport, error) {
	downloaded, err := c.Download(ctx)
	if err != nil {
		return CookieCloudSyncReport{Error: err.Error()}, err
	}

	handledDomains := make(map[string]struct{}, len(sites))
	for _, site := range sites {
		if dom := NormalizeDomain(firstNonEmpty(site.Domain, site.URL)); dom != "" {
			handledDomains[dom] = struct{}{}
		}
	}
	report := SyncDownloadedSites(ctx, downloaded, sites, checker, updater, nil)

	if creator != nil && len(downloaded) > 0 {
		domains := make([]string, 0, len(downloaded))
		for dom := range downloaded {
			if _, exists := handledDomains[dom]; exists {
				continue
			}
			domains = append(domains, dom)
		}
		sort.Strings(domains)
		for _, dom := range domains {
			ccData := downloaded[dom]
			if SanitizeCookieHeader(ccData.Cookie) == "" {
				continue
			}
			created, cerr := creator(ctx, dom, ccData)
			if cerr != nil {
				report.FailedDomains = append(report.FailedDomains, dom)
				continue
			}
			if created {
				report.CreatedDomains = append(report.CreatedDomains, dom)
			}
		}
	}
	return report, nil
}

// SiteLoginState 描述对站点 HTML 页面执行登录态检测后的三态判定结果。
type SiteLoginState int

const (
	// SiteLoginUnknown 表示既未发现明确密码登录框，也未发现已登录标记（例如 SPA 外壳或未知页面）。
	SiteLoginUnknown SiteLoginState = iota
	// SiteLoginLoggedIn 表示页面无密码框且命中明确已登录特征（logout/mybonus/usercp/userdetails/data-uploader-stats 等）。
	SiteLoginLoggedIn
	// SiteLoginFormDetected 表示页面包含明确密码输入框（<input type="password">），可直接判定未登录。
	SiteLoginFormDetected
)

// DetectSiteLoginStateHTML 通过 DOM 解析判定站点 HTML 登录态，明确区分已登录、密码登录页与未知页面。
func DetectSiteLoginStateHTML(htmlBody string) SiteLoginState {
	if strings.TrimSpace(htmlBody) == "" {
		return SiteLoginUnknown
	}
	doc, err := html.Parse(strings.NewReader(htmlBody))
	if err != nil || doc == nil {
		return SiteLoginUnknown
	}
	hasPasswordInput := false
	hasLoggedInMarker := false

	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if hasPasswordInput {
			return
		}
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			switch tag {
			case "input":
				if strings.EqualFold(strings.TrimSpace(getHTMLAttr(n, "type")), "password") {
					hasPasswordInput = true
					return
				}
			case "a":
				href := strings.ToLower(getHTMLAttr(n, "href"))
				dataURL := strings.ToLower(getHTMLAttr(n, "data-url"))
				onclick := strings.ToLower(getHTMLAttr(n, "onclick"))
				layOn := strings.ToLower(getHTMLAttr(n, "lay-on"))
				idAttr := strings.ToLower(strings.TrimSpace(getHTMLAttr(n, "id")))
				if strings.Contains(href, "logout") ||
					strings.Contains(href, "mybonus") ||
					strings.Contains(href, "usercp") ||
					strings.Contains(href, "userdetails.php?id=") ||
					strings.Contains(dataURL, "logout") ||
					strings.Contains(onclick, "logout") ||
					strings.Contains(layOn, "logout") ||
					idAttr == "myitem" {
					hasLoggedInMarker = true
				}
			case "form":
				action := strings.ToLower(getHTMLAttr(n, "action"))
				if strings.Contains(action, "logout") {
					hasLoggedInMarker = true
				}
			case "div":
				cls := strings.ToLower(getHTMLAttr(n, "class"))
				for _, tok := range strings.Fields(cls) {
					if tok == "user-info-side" {
						hasLoggedInMarker = true
						break
					}
				}
			}
			if !hasLoggedInMarker && getHTMLAttr(n, "data-uploader-stats") != "" {
				hasLoggedInMarker = true
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
			if hasPasswordInput {
				return
			}
		}
	}
	walk(doc)
	if hasPasswordInput {
		return SiteLoginFormDetected
	}
	if hasLoggedInMarker {
		return SiteLoginLoggedIn
	}
	return SiteLoginUnknown
}

// IsSiteLoggedInHTML 通过 DOM 解析判断站点 HTML 页面是否处于已登录状态（对齐旧版 SiteUtils.is_logged_in 并兼容新版 NexusPHP 用户栏）。
func IsSiteLoggedInHTML(htmlBody string) bool {
	return DetectSiteLoginStateHTML(htmlBody) == SiteLoginLoggedIn
}

func getHTMLAttr(n *html.Node, name string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, name) {
			return a.Val
		}
	}
	return ""
}

// IsUnderChallengeHTML 判断站点响应是否命中 Cloudflare / DDoS-Guard 人机验证拦截页（支持 DOM title 文本与常见质询选择器）。
func IsUnderChallengeHTML(statusCode int, headers http.Header, htmlBody string) bool {
	if IsCloudflareChallenge(statusCode, headers, htmlBody) {
		return true
	}
	if strings.TrimSpace(htmlBody) == "" {
		return false
	}
	lower := strings.ToLower(htmlBody)
	if strings.Contains(lower, "cf-browser-verification") ||
		strings.Contains(lower, "_cf_chl_opt") {
		return true
	}
	doc, err := html.Parse(strings.NewReader(htmlBody))
	if err != nil || doc == nil {
		return false
	}
	challenged := false
	var walk func(n *html.Node)
	walk = func(n *html.Node) {
		if challenged {
			return
		}
		if n.Type == html.ElementNode {
			tag := strings.ToLower(n.Data)
			if tag == "title" {
				var b strings.Builder
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					if c.Type == html.TextNode {
						b.WriteString(c.Data)
					}
				}
				title := strings.ToLower(strings.TrimSpace(b.String()))
				if title == "just a moment..." || title == "请稍候…" || title == "请稍候..." || title == "ddos-guard" {
					challenged = true
					return
				}
			}
			idAttr := strings.ToLower(strings.TrimSpace(getHTMLAttr(n, "id")))
			switch idAttr {
			case "cf-challenge-running", "cf-please-wait", "challenge-spinner", "trk_jschal_js", "js_info":
				challenged = true
				return
			}
			cls := strings.ToLower(getHTMLAttr(n, "class"))
			for _, tok := range strings.Fields(cls) {
				if tok == "ray_id" || tok == "attack-box" {
					challenged = true
					return
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
			if challenged {
				return
			}
		}
	}
	walk(doc)
	return challenged
}

func isValidHTTPHeaderValue(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if (b < 0x20 && b != '\t') || b == 0x7f {
			return false
		}
	}
	return true
}

// SanitizeHTTPHeaderValue 清理 HTTP 请求头值中的首尾空白并拦截非法控制字符（防 CR/LF 注入与非法请求头错误）。
func SanitizeHTTPHeaderValue(val string) string {
	s := strings.TrimSpace(val)
	if s == "" || !isValidHTTPHeaderValue(s) {
		return ""
	}
	return s
}

// SanitizeCookieHeader 逐段清洗 Cookie 串，仅丢弃含非法控制字符或格式损坏的片段，保留有效键值对。
func SanitizeCookieHeader(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	parts := strings.Split(raw, ";")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		idx := strings.IndexByte(p, '=')
		if idx <= 0 {
			continue
		}
		name := strings.TrimSpace(p[:idx])
		val := strings.TrimSpace(p[idx+1:])
		if name == "" || !isValidHTTPHeaderValue(name) || !isValidHTTPHeaderValue(val) {
			continue
		}
		out = append(out, name+"="+val)
	}
	return strings.Join(out, "; ")
}

func mergeCFClearance(existingCookie, cfClearance string) string {
	if strings.TrimSpace(cfClearance) == "" {
		return existingCookie
	}
	parts := strings.Split(existingCookie, ";")
	out := make([]string, 0, len(parts)+1)
	replaced := false
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if strings.HasPrefix(p, "cf_clearance=") {
			out = append(out, "cf_clearance="+cfClearance)
			replaced = true
		} else {
			out = append(out, p)
		}
	}
	if !replaced {
		out = append(out, "cf_clearance="+cfClearance)
	}
	return strings.Join(out, "; ")
}

// DeriveCookieCloudKey 按官方 CookieCloud 协议派生 16 字节密钥（MD5(uuid + "-" + password) 前 16 位十六进制 ASCII）。
func DeriveCookieCloudKey(uuid, password string) []byte {
	return deriveCookieCloudKey(uuid, password)
}

func deriveCookieCloudKey(uuid, password string) []byte {
	sum := md5.Sum([]byte(uuid + "-" + password))
	return []byte(hex.EncodeToString(sum[:])[:16])
}

// DecryptCryptoJSAESCBC 纯 Go 解密 CryptoJS.AES.encrypt (OpenSSL "Salted__" + EVP_BytesToKey MD5 + AES-256-CBC PKCS7)。
func DecryptCryptoJSAESCBC(encryptedB64 string, passphrase []byte) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encryptedB64))
	if err != nil {
		return nil, err
	}
	if len(raw) < 16 || string(raw[:8]) != "Salted__" {
		return nil, errors.New("缺少 OpenSSL Salted__ 头部")
	}
	salt := raw[8:16]
	ciphertext := raw[16:]
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, errors.New("AES-CBC 密文长度不是分组整数倍")
	}

	key, iv := evpBytesToKeyMD5(passphrase, salt, 32, 16)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	plaintext := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plaintext, ciphertext)

	return pkcs7Unpad(plaintext, aes.BlockSize)
}

// EncryptCryptoJSAESCBC 提供与 CryptoJS 完全兼容的 AES-256-CBC 加密（便于单测与本地测试）。
func EncryptCryptoJSAESCBC(plaintext, passphrase, salt8 []byte) (string, error) {
	if len(salt8) != 8 {
		return "", errors.New("salt 必须为 8 字节")
	}
	key, iv := evpBytesToKeyMD5(passphrase, salt8, 32, 16)
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	padded := pkcs7Pad(plaintext, aes.BlockSize)
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, padded)

	var out bytes.Buffer
	out.WriteString("Salted__")
	out.Write(salt8)
	out.Write(ct)
	return base64.StdEncoding.EncodeToString(out.Bytes()), nil
}

func evpBytesToKeyMD5(password, salt []byte, keyLen, ivLen int) (key, iv []byte) {
	total := keyLen + ivLen
	derived := make([]byte, 0, total+16)
	var prev []byte
	for len(derived) < total {
		h := md5.New()
		h.Write(prev)
		h.Write(password)
		h.Write(salt)
		prev = h.Sum(nil)
		derived = append(derived, prev...)
	}
	return derived[:keyLen], derived[keyLen:total]
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	padLen := blockSize - (len(data) % blockSize)
	padding := bytes.Repeat([]byte{byte(padLen)}, padLen)
	return append(append([]byte(nil), data...), padding...)
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("PKCS7 填充长度非法")
	}
	padLen := int(data[len(data)-1])
	if padLen == 0 || padLen > blockSize || padLen > len(data) {
		return nil, errors.New("PKCS7 填充值非法")
	}
	for _, b := range data[len(data)-padLen:] {
		if int(b) != padLen {
			return nil, errors.New("PKCS7 填充校验失败")
		}
	}
	return data[:len(data)-padLen], nil
}
