package chain

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

// SiteRepository 抽象站点配置与用户数据的持久化读写（由 L4 绑定 internal/db）。
type SiteRepository interface {
	ListActiveSites(ctx context.Context) ([]indexer.RuntimeSiteConfig, error)
	UpdateSiteCredentials(ctx context.Context, siteID int64, cookie, ua string) error
	SaveSiteUserData(ctx context.Context, data *indexer.SiteUserData) error
}

// SiteAutoSyncRepository 扩展站点仓库能力，供 CookieCloud 自动识别新增站点及更新停用站点凭据使用。
type SiteAutoSyncRepository interface {
	ListAllSites(ctx context.Context) ([]indexer.RuntimeSiteConfig, error)
	CreateSiteFromCookieCloud(ctx context.Context, site indexer.RuntimeSiteConfig) (int64, error)
	UpdateSiteFromCookieCloud(ctx context.Context, siteID int64, cookie, ua string, proxy bool) error
}

// SiteRSSUpdateRepository 可选扩展接口，支持在 CookieCloud 同步期间为缺失/无效 RSS 的站点写回按规范生成的全资源 RSS 链接。
type SiteRSSUpdateRepository interface {
	UpdateSiteRSS(ctx context.Context, siteID int64, rss string) error
}

// SiteChain 编排站点认证、CookieCloud 安全增量同步、24 解析器数据刷新与健康熔断。
type SiteChain struct {
	registry        *indexer.BundleRegistry
	auth            *indexer.SiteAuthManager
	sentinel        *indexer.SiteHealthSentinel
	userdata        *indexer.UserDataEngine
	spiders         *indexer.SpiderRegistry
	repo            SiteRepository
	events          domain.EventPublisher
	msgStateStore   SiteMessageStateStore
	proxyURLFn      func(context.Context) string
	httpClient      *http.Client
	logger          *slog.Logger
	ccSyncMu        sync.Mutex
	msgCheckMu      sync.Mutex
	proxyPoolMu     sync.Mutex
	directTransport *http.Transport
	proxyTransport  *http.Transport
	proxyTransURL   string
}

// SetLogger 注入站点与 RSS 抓取日志记录器，并透传至用户数据引擎；
// 若认证管理器已配置独立日志器（如系统核心 ScopeSystem），则保留其归属不被覆盖。
func (c *SiteChain) SetLogger(l *slog.Logger) {
	c.logger = l
	if c.auth != nil && !c.auth.HasLogger() {
		c.auth.SetLogger(l)
	}
	if c.userdata != nil {
		c.userdata.SetLogger(l)
	}
}

// NewSiteChain 创建 SiteChain 实例。
func NewSiteChain(
	registry *indexer.BundleRegistry,
	auth *indexer.SiteAuthManager,
	sentinel *indexer.SiteHealthSentinel,
	userdata *indexer.UserDataEngine,
	repo SiteRepository,
) *SiteChain {
	return &SiteChain{
		registry: registry,
		auth:     auth,
		sentinel: sentinel,
		userdata: userdata,
		repo:     repo,
	}
}

// SetHTTPClient 自定义用于公开站探活与直连兜底的 HTTP 客户端（便于代理注入与单测）。
func (c *SiteChain) SetHTTPClient(cli *http.Client) {
	if cli != nil {
		c.httpClient = cli
		c.proxyPoolMu.Lock()
		c.directTransport = nil
		if c.proxyTransport != nil {
			c.proxyTransport.CloseIdleConnections()
			c.proxyTransport = nil
			c.proxyTransURL = ""
		}
		c.proxyPoolMu.Unlock()
	}
}

// SetSpiders 注入站点爬虫注册表，供 SUBSCRIBE_MODE=spider 站点列表页增量抓取复用。
func (c *SiteChain) SetSpiders(r *indexer.SpiderRegistry) {
	c.spiders = r
	if c.proxyURLFn != nil && c.spiders != nil && !c.spiders.HasClientSelector() {
		c.spiders.SetClientSelector(c.siteClientSelector(0))
	}
}

// SetEventPublisher 注入事件总线发布器，用于广播站内信新到达事件。
func (c *SiteChain) SetEventPublisher(pub domain.EventPublisher) {
	c.events = pub
}

// SetMessageStateStore 注入站内信去重持久化存储（L4 通常直接注入 DBSiteRepository）。
func (c *SiteChain) SetMessageStateStore(store SiteMessageStateStore) {
	c.msgStateStore = store
}

// SetProxyURLResolver 注入系统全局代理地址读取回调，使启用单站代理（site.Proxy=true）的站点自动走代理。
func (c *SiteChain) SetProxyURLResolver(fn func(context.Context) string) {
	c.proxyURLFn = fn
	if fn != nil {
		if c.spiders != nil && !c.spiders.HasClientSelector() {
			c.spiders.SetClientSelector(c.siteClientSelector(0))
		}
		if c.userdata != nil && !c.userdata.HasClientSelector() {
			c.userdata.SetClientSelector(c.siteClientSelector(0))
		}
	}
}

// GetAuthSites 对应 GET /api/v1/site/auth。
func (c *SiteChain) GetAuthSites() map[string]indexer.AuthSiteSpec {
	if c.auth != nil {
		return c.auth.GetAuthSites()
	}
	if c.registry != nil {
		return c.registry.GetAuthSites()
	}
	return map[string]indexer.AuthSiteSpec{}
}

// Authenticate 对应 POST /api/v1/site/auth。
func (c *SiteChain) Authenticate(ctx context.Context, params indexer.UserSiteAuthParams) indexer.AuthResult {
	if c.auth == nil {
		return indexer.AuthResult{Success: false, AuthLevel: 1, DiagCode: indexer.DiagInvalidCredentials, Message: "认证管理器未初始化"}
	}
	return c.auth.Authenticate(ctx, params)
}

// AuthStatus 返回认证状态卡快照（供设置中心 ④ 展示宽限状态、主备站与诊断码）。
func (c *SiteChain) AuthStatus() indexer.SiteAuthStatus {
	if c.auth == nil {
		return indexer.SiteAuthStatus{AuthLevel: 1}
	}
	return c.auth.Status()
}

// HasAuthManager 报告当前 SiteChain 是否装配了站点认证管理器。
func (c *SiteChain) HasAuthManager() bool {
	return c != nil && c.auth != nil
}

// IsSitePublic 判定站点是否为公开站（runtime 显式标记或内置目录标记 public=true）。
func (c *SiteChain) IsSitePublic(domain, rawURL string, runtimePublic bool) bool {
	if runtimePublic {
		return true
	}
	if c == nil || c.registry == nil {
		return false
	}
	key := firstNonEmptyStr(domain, rawURL)
	if key == "" {
		return false
	}
	return c.registry.IsCatalogSitePublic(key)
}

// CountAuthSkippedSites 统计因 authLevel < 2 未通过站点认证而被跳过的已启用私有站点数量。
func (c *SiteChain) CountAuthSkippedSites(ctx context.Context, filterSiteIDs []int64, requireRSS bool) int {
	return c.countAuthSkippedSites(ctx, filterSiteIDs, requireRSS)
}

// ReverifyAuth 立即触发手动强制认证复验（对应 POST /api/v1/site/auth/reverify）。
func (c *SiteChain) ReverifyAuth(ctx context.Context) (indexer.AuthResult, error) {
	if c.auth == nil {
		return indexer.AuthResult{Success: false, AuthLevel: 1}, fmt.Errorf("认证管理器未初始化")
	}
	return c.auth.Reverify(ctx)
}

// ReverifyAuthIfStale 执行非强制后台例行复验：票据新鲜期内短路跳过实网请求，避免高频打点。
func (c *SiteChain) ReverifyAuthIfStale(ctx context.Context) (indexer.AuthResult, error) {
	return c.ReverifyAuthWithOptions(ctx, indexer.ReverifyOptions{Force: false})
}

// ReverifyAuthWithOptions 按指定新鲜度/退避策略触发认证复验。
func (c *SiteChain) ReverifyAuthWithOptions(ctx context.Context, opts indexer.ReverifyOptions) (indexer.AuthResult, error) {
	if c.auth == nil {
		return indexer.AuthResult{Success: false, AuthLevel: 1}, fmt.Errorf("认证管理器未初始化")
	}
	return c.auth.ReverifyWithOptions(ctx, opts)
}

// ResolveActiveSites 返回当前认证等级下全部可用的已激活站点（按优先级排序、深拷贝防污染）。
func (c *SiteChain) ResolveActiveSites(ctx context.Context, filterSiteIDs []int64) ([]*indexer.ResolvedSite, error) {
	if c.repo == nil || c.registry == nil {
		return nil, nil
	}
	authLevel := 1
	if c.auth != nil {
		authLevel = c.auth.AuthLevel(ctx)
	}
	sites, err := c.repo.ListActiveSites(ctx)
	if err != nil {
		return nil, err
	}
	allowSet := make(map[int64]struct{}, len(filterSiteIDs))
	for _, id := range filterSiteIDs {
		allowSet[id] = struct{}{}
	}
	out := make([]*indexer.ResolvedSite, 0, len(sites))
	for i := range sites {
		st := sites[i]
		if !st.IsActive {
			continue
		}
		if len(allowSet) > 0 {
			if _, ok := allowSet[st.ID]; !ok {
				continue
			}
		}
		if resolved, ok := c.registry.ResolveSite(firstNonEmptyStr(st.Domain, st.URL), authLevel, &st); ok {
			if resolved.Def.Public {
				resolved.Runtime.Public = true
			}
			out = append(out, resolved)
		}
	}
	return out, nil
}

// HasAnyActiveSite 轻量探测 filterSiteIDs 中是否至少存在 1 个当前认证等级下可用的活跃站点，
// 命中首条即返回，避免为判空而把全部站点完整解析并深拷贝一遍 SiteDefinition。
func (c *SiteChain) HasAnyActiveSite(ctx context.Context, filterSiteIDs []int64) bool {
	if c == nil || c.repo == nil || c.registry == nil {
		return false
	}
	authLevel := 1
	if c.auth != nil {
		authLevel = c.auth.AuthLevel(ctx)
	}
	sites, err := c.repo.ListActiveSites(ctx)
	if err != nil {
		return false
	}
	var allowSet map[int64]struct{}
	if len(filterSiteIDs) > 0 {
		allowSet = make(map[int64]struct{}, len(filterSiteIDs))
		for _, id := range filterSiteIDs {
			allowSet[id] = struct{}{}
		}
	}
	for i := range sites {
		st := sites[i]
		if !st.IsActive {
			continue
		}
		if allowSet != nil {
			if _, ok := allowSet[st.ID]; !ok {
				continue
			}
		}
		key := firstNonEmptyStr(st.Domain, st.URL)
		if authLevel < 2 && !st.Public && !c.registry.IsCatalogSitePublic(key) {
			continue
		}
		if _, ok := c.registry.ResolveSite(key, authLevel, &st); ok {
			return true
		}
	}
	return false
}

// CookieCloudSyncOptions 控制 CookieCloud 同步的域名黑名单、仅失效覆盖与自动建站代理回退策略。
type CookieCloudSyncOptions struct {
	// Blacklist 需要跳过同步的站点域名列表（支持大小写无关与子域名匹配）。
	Blacklist []string
	// OnlyOnInvalid 为 true 时仅在站点当前 Cookie 为空、存在熔断/错误记录或测活失效时覆盖更新；
	// 为 false 时对非黑名单站点直接用 CookieCloud 凭据覆盖更新。
	OnlyOnInvalid bool
	// ProxyURL 可选系统代理地址（例如 PROXY_HOST）；自动识别建站或更新停用站直连失败时自动切代理重试。
	ProxyURL string
}

// SyncCookieCloud 使用「仅测活失效才覆盖」策略同步 CookieCloud 并透传 UA 与 cf_clearance。
func (c *SiteChain) SyncCookieCloud(ctx context.Context, cfg indexer.CookieCloudConfig) (indexer.CookieCloudSyncReport, error) {
	return c.SyncCookieCloudWithOptions(ctx, cfg, CookieCloudSyncOptions{OnlyOnInvalid: true})
}

func buildCookieCloudBlacklistSet(raw []string) map[string]struct{} {
	if len(raw) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		for _, tok := range strings.FieldsFunc(entry, func(r rune) bool {
			return r == ',' || r == ';' || r == '\n' || r == '\r' || r == ' ' || r == '\t'
		}) {
			if norm := indexer.NormalizeDomain(tok); norm != "" {
				set[norm] = struct{}{}
			}
		}
	}
	if len(set) == 0 {
		return nil
	}
	return set
}

func isDomainInCookieCloudBlacklist(domain string, bl map[string]struct{}) bool {
	if len(bl) == 0 || domain == "" {
		return false
	}
	if _, ok := bl[domain]; ok {
		return true
	}
	for b := range bl {
		if strings.HasSuffix(domain, "."+b) {
			return true
		}
	}
	return false
}

// SyncCookieCloudWithOptions 按黑名单过滤与仅失效覆盖开关同步 CookieCloud，透传 UA 与 cf_clearance，
// 并在站点尚未添加到库时自动匹配内置/热更站点目录、验证登录态（含代理回退）后自动建站或更新停用站。
func (c *SiteChain) SyncCookieCloudWithOptions(ctx context.Context, cfg indexer.CookieCloudConfig, opts CookieCloudSyncOptions) (indexer.CookieCloudSyncReport, error) {
	// 串行化互斥，防止手动点击与定时任务并发执行导致重复建站与优先级冲突
	c.ccSyncMu.Lock()
	defer c.ccSyncMu.Unlock()

	startAt := time.Now()
	if c.repo == nil {
		return indexer.CookieCloudSyncReport{}, fmt.Errorf("SiteRepository 未装配")
	}

	autoRepo, supportsAutoCreate := c.repo.(SiteAutoSyncRepository)
	var (
		allSites      []indexer.RuntimeSiteConfig
		activeSites   []indexer.RuntimeSiteConfig
		inactiveSites []indexer.RuntimeSiteConfig
		err           error
	)
	if supportsAutoCreate {
		allSites, err = autoRepo.ListAllSites(ctx)
		if err != nil {
			return indexer.CookieCloudSyncReport{}, err
		}
		for _, s := range allSites {
			if s.IsActive {
				activeSites = append(activeSites, s)
			} else {
				inactiveSites = append(inactiveSites, s)
			}
		}
	} else {
		activeSites, err = c.repo.ListActiveSites(ctx)
		if err != nil {
			return indexer.CookieCloudSyncReport{}, err
		}
		allSites = activeSites
	}

	// 构建并按同站目录别名组展开黑名单（如拉黑 hdsky.me 自动覆盖 hdsky.my）
	blacklistSet := c.expandCookieCloudBlacklist(buildCookieCloudBlacklistSet(opts.Blacklist))
	filteredActive := activeSites
	blacklistedSet := make(map[string]struct{})
	if len(blacklistSet) > 0 {
		filteredActive = make([]indexer.RuntimeSiteConfig, 0, len(activeSites))
		for _, s := range activeSites {
			dom := indexer.NormalizeDomain(firstNonEmptyStr(s.Domain, s.URL))
			urlDom := indexer.NormalizeDomain(s.URL)
			if isDomainInCookieCloudBlacklist(dom, blacklistSet) || isDomainInCookieCloudBlacklist(urlDom, blacklistSet) {
				if dom != "" {
					blacklistedSet[dom] = struct{}{}
				}
				continue
			}
			filteredActive = append(filteredActive, s)
		}
	}

	// 整次同步仅创建一次共享代理与直连 SSRF 传输层，结束后统一回收空闲连接
	sharedProxyTransport := buildCookieCloudProxyTransport(c.httpClient, opts.ProxyURL)
	if sharedProxyTransport != nil {
		defer sharedProxyTransport.CloseIdleConnections()
	}
	var proxyLivenessCli *http.Client
	if sharedProxyTransport != nil {
		proxyLivenessCli = &http.Client{
			Transport: sharedProxyTransport,
		}
	}

	var checker indexer.SiteLivenessChecker
	if opts.OnlyOnInvalid {
		checker = func(checkCtx context.Context, site indexer.RuntimeSiteConfig) bool {
			if c.sentinel != nil {
				st := c.sentinel.GetStatus(firstNonEmptyStr(site.Domain, site.URL))
				if st.CircuitOpen || st.AuthFailed || st.ConsecutiveFails > 0 {
					return false
				}
			}
			if site.Proxy && proxyLivenessCli != nil {
				return c.testSiteLivenessWithClient(checkCtx, site, proxyLivenessCli, true)
			}
			return c.testSiteLivenessWithClient(checkCtx, site, nil, true)
		}
	}

	client := indexer.NewCookieCloudClient(cfg, c.httpClient)
	downloaded, syncErr := client.Download(ctx)
	if syncErr != nil {
		report := indexer.CookieCloudSyncReport{Error: syncErr.Error()}
		if c.logger != nil {
			c.logger.WarnContext(ctx, "CookieCloud 站点同步失败",
				"checked", len(filteredActive),
				"blacklisted", len(blacklistedSet),
				"span_ms", time.Since(startAt).Milliseconds(),
				"error", syncErr.Error(),
			)
		}
		return report, syncErr
	}

	// 1. 同步已有启用站点（支持二级根域、子域主机与同站多别名自动映射 + 异站隔离）
	siteMatcher := func(dl map[string]indexer.CookieCloudDomainData, site indexer.RuntimeSiteConfig) (indexer.CookieCloudDomainData, bool) {
		var catPtr *indexer.SiteDefinition
		var siteGroupKey string
		var extraAliases []string
		if c.registry != nil {
			if def, ok := c.registry.MatchCatalogSite(firstNonEmptyStr(site.Domain, site.URL)); ok {
				catPtr = &def
				siteGroupKey = indexer.CatalogGroupKey(def)
				extraAliases = c.registry.CatalogAliasDomains(def.Domain)
			} else if site.URL != "" {
				if def, ok := c.registry.MatchCatalogSite(site.URL); ok {
					catPtr = &def
					siteGroupKey = indexer.CatalogGroupKey(def)
					extraAliases = c.registry.CatalogAliasDomains(def.Domain)
				}
			}
		}
		isOtherCatalog := func(ccDom string) bool {
			if c.registry == nil {
				return false
			}
			otherDef, ok := c.registry.MatchCatalogSite(ccDom)
			if !ok {
				return false
			}
			if siteGroupKey != "" {
				return indexer.CatalogGroupKey(otherDef) != siteGroupKey
			}
			siteDom := indexer.NormalizeDomain(firstNonEmptyStr(site.Domain, site.URL))
			otherKey := indexer.NormalizeDomain(otherDef.Domain)
			return otherKey != siteDom && indexer.NormalizeDomain(otherDef.URL) != siteDom
		}
		return indexer.LookupCookieCloudForSite(dl, site.Domain, site.URL, catPtr, isOtherCatalog, extraAliases...)
	}

	updatedCreds := make(map[int64]struct{ cookie, ua string })
	report := indexer.SyncDownloadedSites(
		ctx,
		downloaded,
		filteredActive,
		checker,
		func(updCtx context.Context, siteID int64, cookie, ua string) error {
			err := c.repo.UpdateSiteCredentials(updCtx, siteID, cookie, ua)
			if err == nil {
				updatedCreds[siteID] = struct{ cookie, ua string }{cookie: cookie, ua: ua}
				if c.sentinel != nil {
					for _, s := range filteredActive {
						if s.ID == siteID {
							c.sentinel.RecordSuccess(s.Domain)
							break
						}
					}
				}
			}
			return err
		},
		siteMatcher,
	)

	// 将本轮同步后的最新 Cookie/UA 写回内存快照，确保后续 RSS 自动补齐使用最新凭据
	if len(updatedCreds) > 0 {
		for i := range filteredActive {
			if upd, ok := updatedCreds[filteredActive[i].ID]; ok {
				filteredActive[i].Cookie = upd.cookie
				if upd.ua != "" {
					filteredActive[i].UA = upd.ua
				}
			}
		}
	}

	// 2. 自动识别新增站点与更新停用站点（需已挂载站点目录且仓库实现 SiteAutoSyncRepository）
	var updatedInactiveSites []indexer.RuntimeSiteConfig
	if supportsAutoCreate && c.registry != nil && len(downloaded) > 0 {
		updatedInactiveSites = c.syncMissingAndInactiveCookieCloudSites(
			ctx,
			autoRepo,
			downloaded,
			activeSites,
			inactiveSites,
			blacklistSet,
			blacklistedSet,
			sharedProxyTransport,
			&report,
		)
	}

	// 3. 自动为缺失或明显无效（如误填 attendance.php）RSS 的启用站点按站点规范生成全资源默认 RSS
	// （停用站点不参与后台 RSS 轮询，保持停用站幂等最小探测，不额外发起 getrss.php 请求）
	_ = updatedInactiveSites
	if rssRepo, supportsRSSUpdate := c.repo.(SiteRSSUpdateRepository); supportsRSSUpdate {
		rssCandidates := make([]indexer.RuntimeSiteConfig, 0, len(filteredActive))
		for _, s := range filteredActive {
			if indexer.NeedsAutoRSSDiscovery(s.RSS) {
				rssCandidates = append(rssCandidates, s)
			}
		}
		if len(rssCandidates) > 0 {
			c.autoBackfillMissingSiteRSS(ctx, rssRepo, rssCandidates, sharedProxyTransport, &report)
		}
	}

	if len(report.RSSUpdatedDomains) > 1 {
		sort.Strings(report.RSSUpdatedDomains)
	}

	if len(blacklistedSet) > 0 {
		report.SkippedBlacklisted = make([]string, 0, len(blacklistedSet))
		for dom := range blacklistedSet {
			report.SkippedBlacklisted = append(report.SkippedBlacklisted, dom)
		}
		sort.Strings(report.SkippedBlacklisted)
	}

	if c.logger != nil {
		elapsedMs := time.Since(startAt).Milliseconds()
		createdCnt := len(report.CreatedDomains)
		updatedCnt := len(report.UpdatedDomains)
		rssCnt := len(report.RSSUpdatedDomains)
		cfCnt := len(report.PatchedCFOnly)
		skippedCnt := len(report.SkippedHealthy)
		failedCnt := len(report.FailedDomains)
		unauthCnt := len(report.SkippedUnauthDomains)
		blacklistedCnt := len(blacklistedSet)
		attrs := []any{
			"checked", len(filteredActive),
			"created", createdCnt,
			"succeeded", updatedCnt,
			"rss_updated", rssCnt,
			"cf_patched", cfCnt,
			"skipped", skippedCnt,
			"failed", failedCnt,
			"skipped_unauth", unauthCnt,
			"blacklisted", blacklistedCnt,
			"total_domains", report.TotalDomains,
			"span_ms", elapsedMs,
		}
		if len(report.CreatedDomains) > 0 {
			attrs = append(attrs, "created_domains", report.CreatedDomains)
		}
		if len(report.UpdatedDomains) > 0 {
			attrs = append(attrs, "updated_domains", report.UpdatedDomains)
		}
		if len(report.RSSUpdatedDomains) > 0 {
			attrs = append(attrs, "rss_updated_domains", report.RSSUpdatedDomains)
		}
		if len(report.PatchedCFOnly) > 0 {
			attrs = append(attrs, "cf_domains", report.PatchedCFOnly)
		}
		if len(report.FailedDomains) > 0 {
			attrs = append(attrs, "failed_domains", report.FailedDomains)
		}
		if len(report.SkippedUnauthDomains) > 0 {
			attrs = append(attrs, "skipped_unauth_domains", report.SkippedUnauthDomains)
		}
		rssHint := ""
		if rssCnt > 0 {
			rssHint = fmt.Sprintf("，补齐 RSS %d 站", rssCnt)
		}
		switch {
		case failedCnt > 0:
			if createdCnt > 0 {
				c.logger.WarnContext(ctx, fmt.Sprintf("CookieCloud 同步完成（部分失败）：检查 %d 站，新增 %d 站，更新 %d 站%s，补齐 CF %d 站，失败 %d 站，跳过黑名单 %d 站",
					len(filteredActive), createdCnt, updatedCnt, rssHint, cfCnt, failedCnt, blacklistedCnt), attrs...)
			} else {
				c.logger.WarnContext(ctx, fmt.Sprintf("CookieCloud 同步完成（部分失败）：检查 %d 站，更新 %d 站%s，补齐 CF %d 站，失败 %d 站，跳过黑名单 %d 站",
					len(filteredActive), updatedCnt, rssHint, cfCnt, failedCnt, blacklistedCnt), attrs...)
			}
		case createdCnt > 0:
			c.logger.InfoContext(ctx, fmt.Sprintf("CookieCloud 同步完成：检查 %d 站，新增 %d 站，更新 %d 站%s，补齐 CF %d 站，跳过健康 %d 站，跳过黑名单 %d 站",
				len(filteredActive), createdCnt, updatedCnt, rssHint, cfCnt, skippedCnt, blacklistedCnt), attrs...)
		case updatedCnt > 0 || cfCnt > 0 || rssCnt > 0:
			c.logger.InfoContext(ctx, fmt.Sprintf("CookieCloud 同步完成：检查 %d 站，更新 %d 站%s，补齐 CF %d 站，跳过健康 %d 站，跳过黑名单 %d 站",
				len(filteredActive), updatedCnt, rssHint, cfCnt, skippedCnt, blacklistedCnt), attrs...)
		case unauthCnt > 0:
			c.logger.WarnContext(ctx, fmt.Sprintf("CookieCloud 同步完成：检查 %d 站，新增 0 站，更新 0 站，跳过未认证私有站 %d 站（请先完成站点认证），跳过黑名单 %d 站",
				len(filteredActive), unauthCnt, blacklistedCnt), attrs...)
		default:
			c.logger.InfoContext(ctx, fmt.Sprintf("CookieCloud 同步完成：检查 %d 站，更新 0 站，跳过黑名单 %d 站",
				len(filteredActive), blacklistedCnt), attrs...)
		}
	}
	return report, nil
}

func (c *SiteChain) expandCookieCloudBlacklist(base map[string]struct{}) map[string]struct{} {
	if len(base) == 0 || c.registry == nil {
		return base
	}
	expanded := make(map[string]struct{}, len(base)*2)
	for dom := range base {
		expanded[dom] = struct{}{}
		for _, alias := range c.registry.CatalogAliasDomains(dom) {
			if norm := indexer.NormalizeDomain(alias); norm != "" {
				expanded[norm] = struct{}{}
			}
		}
	}
	return expanded
}

type cookieCloudAutoCandidate struct {
	dedupKey   string
	def        indexer.SiteDefinition
	ccData     indexer.CookieCloudDomainData
	existing   *indexer.RuntimeSiteConfig
	defRank    int
	cookieRank int
}

func catalogDefSpecificityRank(def indexer.SiteDefinition) int {
	canonDomain := indexer.NormalizeDomain(def.Domain)
	canonURLHost := indexer.NormalizeDomain(def.URL)
	if canonURLHost != "" && canonDomain == canonURLHost {
		return 3
	}
	if canonURLHost != "" && strings.HasSuffix(canonURLHost, "."+canonDomain) {
		return 2
	}
	if strings.TrimSpace(def.AliasOf) == "" {
		return 1
	}
	return 0
}

func cookieHostSpecificityRank(ccDom string, def indexer.SiteDefinition) int {
	canonDomain := indexer.NormalizeDomain(def.Domain)
	canonURLHost := indexer.NormalizeDomain(def.URL)
	if canonURLHost != "" && ccDom == canonURLHost {
		return 3
	}
	if canonURLHost != "" && strings.HasSuffix(canonURLHost, "."+ccDom) {
		return 2
	}
	if ccDom == canonDomain && strings.TrimSpace(def.AliasOf) == "" {
		return 1
	}
	return 0
}

func (c *SiteChain) syncMissingAndInactiveCookieCloudSites(
	ctx context.Context,
	autoRepo SiteAutoSyncRepository,
	downloaded map[string]indexer.CookieCloudDomainData,
	activeSites []indexer.RuntimeSiteConfig,
	inactiveSites []indexer.RuntimeSiteConfig,
	blacklistSet map[string]struct{},
	blacklistedSet map[string]struct{},
	sharedProxyTransport *http.Transport,
	report *indexer.CookieCloudSyncReport,
) []indexer.RuntimeSiteConfig {
	authLevel := 1
	if c.auth != nil {
		authLevel = c.auth.AuthLevel(ctx)
	}

	// 建立已有启用站点与停用站点的多重身份索引（域名 / URL 主机 / 规范组标识 / 同组全部别名）
	activeIdentity := make(map[string]struct{}, len(activeSites)*6)
	registerIdentity := func(dst map[string]struct{}, s indexer.RuntimeSiteConfig) {
		dom := indexer.NormalizeDomain(s.Domain)
		urlHost := indexer.NormalizeDomain(s.URL)
		if dom != "" {
			dst[dom] = struct{}{}
		}
		if urlHost != "" {
			dst[urlHost] = struct{}{}
		}
		addCatalogGroup := func(probe string) {
			if probe == "" {
				return
			}
			def, ok := c.registry.MatchCatalogSite(probe)
			if !ok {
				return
			}
			if gk := indexer.CatalogGroupKey(def); gk != "" {
				dst[gk] = struct{}{}
			}
			if cd := indexer.NormalizeDomain(def.Domain); cd != "" {
				dst[cd] = struct{}{}
			}
			if cu := indexer.NormalizeDomain(def.URL); cu != "" {
				dst[cu] = struct{}{}
			}
			for _, alias := range c.registry.CatalogAliasDomains(def.Domain) {
				if norm := indexer.NormalizeDomain(alias); norm != "" {
					dst[norm] = struct{}{}
				}
			}
		}
		addCatalogGroup(dom)
		if urlHost != "" && urlHost != dom {
			addCatalogGroup(urlHost)
		}
	}
	for _, s := range activeSites {
		registerIdentity(activeIdentity, s)
	}

	inactiveByIdentity := make(map[string]*indexer.RuntimeSiteConfig, len(inactiveSites)*6)
	for i := range inactiveSites {
		s := &inactiveSites[i]
		keys := make(map[string]struct{}, 6)
		registerIdentity(keys, *s)
		for k := range keys {
			if _, exists := inactiveByIdentity[k]; !exists {
				inactiveByIdentity[k] = s
			}
		}
	}

	// 汇总并按规范站点组去重候选（确保 hdsky.me/hdsky.my、m-team.cc/m-team.io、hddolby.com/uhddolby.com 仅建一个规范站点）
	ccDomains := make([]string, 0, len(downloaded))
	for d := range downloaded {
		ccDomains = append(ccDomains, d)
	}
	sort.Strings(ccDomains)

	candidatesByKey := make(map[string]*cookieCloudAutoCandidate)
	candidateOrder := make([]string, 0)
	unauthSeen := make(map[string]struct{})

	for _, ccDom := range ccDomains {
		def, matched := c.registry.MatchCatalogSite(ccDom)
		if !matched {
			continue
		}
		canonDomain := indexer.NormalizeDomain(def.Domain)
		canonURLHost := indexer.NormalizeDomain(def.URL)
		groupKey := indexer.CatalogGroupKey(def)
		dedupKey := firstNonEmptyStr(groupKey, canonURLHost, canonDomain)
		if dedupKey == "" {
			continue
		}

		// 已存在启用站点（含已拉黑的启用站点与同组别名站）直接跳过
		if _, exists := activeIdentity[groupKey]; groupKey != "" && exists {
			continue
		}
		if _, exists := activeIdentity[ccDom]; exists {
			continue
		}
		if _, exists := activeIdentity[canonDomain]; exists {
			continue
		}
		if canonURLHost != "" {
			if _, exists := activeIdentity[canonURLHost]; exists {
				continue
			}
		}

		// 检查全局/站点黑名单（含同站别名）
		if isDomainInCookieCloudBlacklist(ccDom, blacklistSet) ||
			isDomainInCookieCloudBlacklist(canonDomain, blacklistSet) ||
			isDomainInCookieCloudBlacklist(canonURLHost, blacklistSet) {
			blacklistedSet[firstNonEmptyStr(canonDomain, ccDom)] = struct{}{}
			continue
		}

		// 查找是否对应已有停用站点
		var existingInactive *indexer.RuntimeSiteConfig
		for _, k := range []string{groupKey, ccDom, canonDomain, canonURLHost} {
			if k == "" {
				continue
			}
			if found, ok := inactiveByIdentity[k]; ok {
				existingInactive = found
				break
			}
		}
		// 复检已有停用站点自身的 Domain 与 URL 是否命中黑名单，严防别名绕过覆写已拉黑停用站
		if existingInactive != nil {
			exDom := indexer.NormalizeDomain(existingInactive.Domain)
			exURL := indexer.NormalizeDomain(existingInactive.URL)
			if isDomainInCookieCloudBlacklist(exDom, blacklistSet) || isDomainInCookieCloudBlacklist(exURL, blacklistSet) {
				blacklistedSet[firstNonEmptyStr(exDom, canonDomain, ccDom)] = struct{}{}
				continue
			}
			// 停用公开站无需 Cookie 同步
			if def.Public || existingInactive.Public {
				continue
			}
		}

		// 私有站点门禁：未通过站点认证 (authLevel < 2) 时跳过自动建站与停用私有站同步，记录提示
		if !def.Public && authLevel < 2 {
			unauthKey := firstNonEmptyStr(canonDomain, ccDom)
			if _, seen := unauthSeen[unauthKey]; !seen {
				unauthSeen[unauthKey] = struct{}{}
				report.SkippedUnauthDomains = append(report.SkippedUnauthDomains, unauthKey)
			}
			continue
		}

		defRank := catalogDefSpecificityRank(def)
		ckRank := cookieHostSpecificityRank(ccDom, def)
		ccData := downloaded[ccDom]
		if cur, exists := candidatesByKey[dedupKey]; exists {
			if defRank > cur.defRank {
				cur.def = def
				cur.defRank = defRank
			}
			if ckRank >= cur.cookieRank {
				cur.ccData = indexer.MergeCookieCloudData(cur.ccData, ccData)
				cur.cookieRank = ckRank
			} else {
				cur.ccData = indexer.MergeCookieCloudData(ccData, cur.ccData)
			}
			if cur.existing == nil && existingInactive != nil {
				cur.existing = existingInactive
			}
		} else {
			candidatesByKey[dedupKey] = &cookieCloudAutoCandidate{
				dedupKey:   dedupKey,
				def:        def,
				ccData:     ccData,
				existing:   existingInactive,
				defRank:    defRank,
				cookieRank: ckRank,
			}
			candidateOrder = append(candidateOrder, dedupKey)
		}
	}

	if len(candidateOrder) == 0 {
		return nil
	}

	// 构建整轮复用的直连 SSRF 传输层（若 c.httpClient 注入了非 *http.Transport 的测试桩则保持该桩以便离线单测）
	sharedDirectTransport, ownsDirectTransport := buildCookieCloudDirectTransport(c.httpClient)
	if ownsDirectTransport {
		if dt, ok := sharedDirectTransport.(*http.Transport); ok && dt != nil {
			defer dt.CloseIdleConnections()
		}
	}

	type probeTask struct {
		cand          *cookieCloudAutoCandidate
		targetURL     string
		cookie        string
		ua            string
		existingProxy bool
		allowedHosts  map[string]struct{}
	}
	tasks := make([]probeTask, 0, len(candidateOrder))
	for _, key := range candidateOrder {
		cand := candidatesByKey[key]
		canonDomain := indexer.NormalizeDomain(cand.def.Domain)
		targetURL := firstNonEmptyStr(cand.def.URL, "https://"+canonDomain+"/")
		cookie := indexer.SanitizeCookieHeader(cand.ccData.Cookie)
		ua := indexer.SanitizeHTTPHeaderValue(cand.ccData.UserAgent)
		existingProxy := false
		if cand.existing != nil {
			if strings.TrimSpace(cand.existing.URL) != "" {
				targetURL = strings.TrimSpace(cand.existing.URL)
			}
			if ua == "" {
				ua = indexer.SanitizeHTTPHeaderValue(cand.existing.UA)
			}
			existingProxy = cand.existing.Proxy
			// 停用站幂等跳过：Cookie 与 UA 与库中完全一致时不重复探测、不刷库
			if !cand.def.Public && cookie != "" &&
				cookie == strings.TrimSpace(cand.existing.Cookie) &&
				ua == strings.TrimSpace(cand.existing.UA) {
				continue
			}
		}
		// 私有站清洗后 Cookie 为空，直接记失败且不发无效 HTTP 请求
		if !cand.def.Public && cookie == "" {
			report.FailedDomains = append(report.FailedDomains, canonDomain)
			continue
		}

		allowedHosts := make(map[string]struct{}, 6)
		for _, h := range []string{canonDomain, indexer.NormalizeDomain(cand.def.URL), indexer.NormalizeDomain(targetURL)} {
			if h != "" {
				allowedHosts[h] = struct{}{}
			}
		}
		for _, alias := range c.registry.CatalogAliasDomains(canonDomain) {
			if h := indexer.NormalizeDomain(alias); h != "" {
				allowedHosts[h] = struct{}{}
			}
		}

		tasks = append(tasks, probeTask{
			cand:          cand,
			targetURL:     targetURL,
			cookie:        cookie,
			ua:            ua,
			existingProxy: existingProxy,
			allowedHosts:  allowedHosts,
		})
	}

	if len(tasks) == 0 {
		return nil
	}

	// 并发验证候选站点登录态（有界并发 4，单次尝试独立超时，直连超时后代理仍享有完整独立超时预算）
	type probeOutcome struct {
		task      probeTask
		verified  bool
		usedProxy bool
		reason    string
	}

	outcomes := make([]probeOutcome, len(tasks))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for idx, tk := range tasks {
		wg.Add(1)
		go func(i int, item probeTask) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				outcomes[i] = probeOutcome{task: item, verified: false, reason: ctx.Err().Error()}
				return
			}
			ok, usedProxy, reason := c.verifyCookieCloudCandidate(
				ctx,
				item.cand.def,
				item.targetURL,
				item.cookie,
				item.ua,
				item.existingProxy,
				item.allowedHosts,
				sharedDirectTransport,
				sharedProxyTransport,
			)
			outcomes[i] = probeOutcome{
				task:      item,
				verified:  ok,
				usedProxy: usedProxy,
				reason:    reason,
			}
		}(idx, tk)
	}
	wg.Wait()

	// 按确定顺序落库（先更新已有停用站点，再新增未入库站点）
	var updatedInactive []indexer.RuntimeSiteConfig
	for _, out := range outcomes {
		cand := out.task.cand
		canonDomain := indexer.NormalizeDomain(cand.def.Domain)
		siteName := firstNonEmptyStr(cand.def.Name, canonDomain)
		if !out.verified {
			report.FailedDomains = append(report.FailedDomains, canonDomain)
			if c.logger != nil {
				c.logger.WarnContext(ctx, fmt.Sprintf("CookieCloud 自动识别站点[%s]校验失败，暂不添加：%s", siteName, out.reason),
					"site", siteName,
					"domain", canonDomain,
					"reason", out.reason,
				)
			}
			continue
		}

		if cand.existing != nil {
			finalProxy := cand.existing.Proxy || out.usedProxy
			if err := autoRepo.UpdateSiteFromCookieCloud(ctx, cand.existing.ID, out.task.cookie, out.task.ua, finalProxy); err != nil {
				report.FailedDomains = append(report.FailedDomains, canonDomain)
				if c.logger != nil {
					c.logger.WarnContext(ctx, fmt.Sprintf("CookieCloud 更新停用站点[%s]失败", siteName),
						"site", siteName, "domain", canonDomain, "error", err.Error())
				}
				continue
			}
			if c.sentinel != nil {
				c.sentinel.RecordSuccess(firstNonEmptyStr(cand.existing.Domain, canonDomain))
			}
			report.UpdatedDomains = append(report.UpdatedDomains, firstNonEmptyStr(indexer.NormalizeDomain(cand.existing.Domain), canonDomain))
			cp := *cand.existing
			cp.Cookie = out.task.cookie
			if out.task.ua != "" {
				cp.UA = out.task.ua
			}
			cp.Proxy = finalProxy
			updatedInactive = append(updatedInactive, cp)
			if c.logger != nil {
				c.logger.InfoContext(ctx, fmt.Sprintf("CookieCloud 已更新停用站点[%s]凭据", siteName),
					"site", siteName, "domain", canonDomain, "proxy", finalProxy)
			}
			continue
		}

		newSite := indexer.RuntimeSiteConfig{
			Name:     siteName,
			Domain:   canonDomain,
			URL:      out.task.targetURL,
			Cookie:   out.task.cookie,
			UA:       out.task.ua,
			Proxy:    out.usedProxy,
			Public:   cand.def.Public,
			Timeout:  15,
			IsActive: true,
		}
		rssRes := c.discoverSiteRSSWithTransport(ctx, newSite, &cand.def, sharedDirectTransport, sharedProxyTransport)
		if rssRes.RSSURL != "" {
			newSite.RSS = rssRes.RSSURL
		}
		if _, err := autoRepo.CreateSiteFromCookieCloud(ctx, newSite); err != nil {
			report.FailedDomains = append(report.FailedDomains, canonDomain)
			if c.logger != nil {
				c.logger.WarnContext(ctx, fmt.Sprintf("CookieCloud 自动新增站点[%s]写入失败", siteName),
					"site", siteName, "domain", canonDomain, "error", err.Error())
			}
			continue
		}
		if c.sentinel != nil {
			c.sentinel.RecordSuccess(canonDomain)
		}
		report.CreatedDomains = append(report.CreatedDomains, canonDomain)
		if newSite.RSS != "" {
			report.RSSUpdatedDomains = append(report.RSSUpdatedDomains, canonDomain)
		}
		if c.logger != nil {
			c.logger.InfoContext(ctx, fmt.Sprintf("CookieCloud 自动识别并新增站点[%s]", siteName),
				"site", siteName, "domain", canonDomain, "public", cand.def.Public, "proxy", out.usedProxy,
				"rss_discovered", newSite.RSS != "", "rss_strategy", rssRes.Strategy)
		}
	}
	return updatedInactive
}

// DiscoverSiteRSS 按站点真实规范自动获取覆盖所有资源的默认 RSS 链接（含代理回退与 SSRF 边界保护）。
func (c *SiteChain) DiscoverSiteRSS(ctx context.Context, site indexer.RuntimeSiteConfig, proxyURL string) indexer.RSSDiscoverResult {
	directTr, ownsDirect := buildCookieCloudDirectTransport(c.httpClient)
	if ownsDirect {
		if dt, ok := directTr.(*http.Transport); ok && dt != nil {
			defer dt.CloseIdleConnections()
		}
	}
	effProxy := strings.TrimSpace(proxyURL)
	if effProxy == "" && c.proxyURLFn != nil {
		effProxy = strings.TrimSpace(c.proxyURLFn(ctx))
	}
	proxyTr := buildCookieCloudProxyTransport(c.httpClient, effProxy)
	if proxyTr != nil {
		defer proxyTr.CloseIdleConnections()
	}
	return c.discoverSiteRSSWithTransport(ctx, site, nil, directTr, proxyTr)
}

func (c *SiteChain) autoBackfillMissingSiteRSS(
	ctx context.Context,
	rssRepo SiteRSSUpdateRepository,
	sites []indexer.RuntimeSiteConfig,
	sharedProxyTransport *http.Transport,
	report *indexer.CookieCloudSyncReport,
) {
	if len(sites) == 0 {
		return
	}
	sharedDirectTransport, ownsDirectTransport := buildCookieCloudDirectTransport(c.httpClient)
	if ownsDirectTransport {
		if dt, ok := sharedDirectTransport.(*http.Transport); ok && dt != nil {
			defer dt.CloseIdleConnections()
		}
	}

	type rssOutcome struct {
		site indexer.RuntimeSiteConfig
		res  indexer.RSSDiscoverResult
	}
	outcomes := make([]rssOutcome, len(sites))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for idx, st := range sites {
		wg.Add(1)
		go func(i int, item indexer.RuntimeSiteConfig) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				outcomes[i] = rssOutcome{site: item, res: indexer.RSSDiscoverResult{Reason: ctx.Err().Error()}}
				return
			}
			outcomes[i] = rssOutcome{
				site: item,
				res:  c.discoverSiteRSSWithTransport(ctx, item, nil, sharedDirectTransport, sharedProxyTransport),
			}
		}(idx, st)
	}
	wg.Wait()

	for _, out := range outcomes {
		dom := firstNonEmptyStr(indexer.NormalizeDomain(out.site.Domain), indexer.NormalizeDomain(out.site.URL))
		siteName := firstNonEmptyStr(out.site.Name, dom)
		if out.res.RSSURL == "" {
			if c.logger != nil && out.res.Reason != "" {
				c.logger.InfoContext(ctx, fmt.Sprintf("站点[%s]跳过自动生成 RSS：%s", siteName, out.res.Reason),
					"site", siteName, "domain", dom, "reason", out.res.Reason)
			}
			continue
		}
		if err := rssRepo.UpdateSiteRSS(ctx, out.site.ID, out.res.RSSURL); err != nil {
			if c.logger != nil {
				c.logger.WarnContext(ctx, fmt.Sprintf("站点[%s]写回自动生成的 RSS 失败", siteName),
					"site", siteName, "domain", dom, "error", err.Error())
			}
			continue
		}
		if dom != "" {
			report.RSSUpdatedDomains = append(report.RSSUpdatedDomains, dom)
		}
		if c.logger != nil {
			c.logger.InfoContext(ctx, fmt.Sprintf("站点[%s]已按站点规范自动生成并写入全资源 RSS", siteName),
				"site", siteName, "domain", dom, "strategy", out.res.Strategy, "verified_xml", out.res.VerifiedXML)
		}
	}
}

func (c *SiteChain) discoverSiteRSSWithTransport(
	ctx context.Context,
	site indexer.RuntimeSiteConfig,
	knownDef *indexer.SiteDefinition,
	directTransport http.RoundTripper,
	proxyTransport *http.Transport,
) indexer.RSSDiscoverResult {
	var defPtr *indexer.SiteDefinition
	if knownDef != nil {
		cp := *knownDef
		defPtr = &cp
	} else if c.registry != nil {
		if d, ok := c.registry.MatchCatalogSite(firstNonEmptyStr(site.Domain, site.URL)); ok {
			defPtr = &d
		} else if site.URL != "" {
			if d, ok := c.registry.MatchCatalogSite(site.URL); ok {
				defPtr = &d
			}
		}
	}

	dom := firstNonEmptyStr(indexer.NormalizeDomain(site.Domain), indexer.NormalizeDomain(site.URL))
	if dom == "" && defPtr != nil {
		dom = firstNonEmptyStr(indexer.NormalizeDomain(defPtr.Domain), indexer.NormalizeDomain(defPtr.URL))
	}

	allowedHosts := make(map[string]struct{}, 8)
	for _, h := range []string{dom, indexer.NormalizeDomain(site.URL)} {
		if h != "" {
			allowedHosts[h] = struct{}{}
		}
	}
	if defPtr != nil {
		for _, h := range []string{indexer.NormalizeDomain(defPtr.Domain), indexer.NormalizeDomain(defPtr.URL), indexer.NormalizeDomain(defPtr.APIURL)} {
			if h != "" {
				allowedHosts[h] = struct{}{}
			}
		}
	}
	if c.registry != nil && dom != "" {
		for _, alias := range c.registry.CatalogAliasDomains(dom) {
			if h := indexer.NormalizeDomain(alias); h != "" {
				allowedHosts[h] = struct{}{}
			}
		}
	}

	var rssConf map[string]any
	var apiKeyTpl string
	if c.registry != nil && dom != "" {
		if cfg, ok := c.registry.GetRSSLinkConf(dom); ok {
			rssConf = cfg
		}
		if tpl, ok := c.registry.GetAPIKeyRSSTemplate(dom); ok {
			apiKeyTpl = tpl
		}
	}

	in := indexer.RSSDiscoverInput{
		Site:              site,
		Def:               defPtr,
		RSSLinkConf:       rssConf,
		APIKeyRSSTemplate: apiKeyTpl,
		AllowedHosts:      allowedHosts,
	}

	// 公开站无需发网络请求即可得到规范默认 RSS
	if site.Public || (defPtr != nil && defPtr.Public) {
		return indexer.DiscoverSiteRSS(ctx, nil, in)
	}

	baseTimeout := 12 * time.Second
	if c.httpClient != nil && c.httpClient.Timeout > 0 {
		baseTimeout = c.httpClient.Timeout
	}
	directTimeout := baseTimeout
	if proxyTransport != nil && directTimeout > 10*time.Second {
		directTimeout = 10 * time.Second
	}
	proxyTimeout := baseTimeout
	if proxyTimeout < 12*time.Second {
		proxyTimeout = 12 * time.Second
	}

	type attempt struct {
		tr      http.RoundTripper
		timeout time.Duration
		isProxy bool
	}
	var attempts []attempt
	if site.Proxy && proxyTransport != nil {
		attempts = append(attempts,
			attempt{tr: proxyTransport, timeout: proxyTimeout, isProxy: true},
			attempt{tr: directTransport, timeout: directTimeout, isProxy: false},
		)
	} else {
		attempts = append(attempts, attempt{tr: directTransport, timeout: directTimeout, isProxy: false})
		if proxyTransport != nil {
			attempts = append(attempts, attempt{tr: proxyTransport, timeout: proxyTimeout, isProxy: true})
		}
	}

	var lastRes indexer.RSSDiscoverResult
	for idx, att := range attempts {
		if ctx.Err() != nil {
			return indexer.RSSDiscoverResult{Reason: ctx.Err().Error()}
		}
		attemptCtx, cancel := context.WithTimeout(ctx, att.timeout)
		cli := buildCandidateProbeClient(att.tr, att.timeout, allowedHosts)
		res := indexer.DiscoverSiteRSS(attemptCtx, cli, in)
		cancel()
		if res.RSSURL != "" {
			return res
		}
		lastRes = res
		// 仅在网络异常/超时（或首轮走代理失败）时回退另一连接方式，避免明确凭据不足/不支持架构重复请求
		if !isRetryableRSSDiscoverReason(res.Reason) && !(idx == 0 && att.isProxy) {
			break
		}
	}
	return lastRes
}

func isRetryableRSSDiscoverReason(reason string) bool {
	if reason == "" {
		return false
	}
	low := strings.ToLower(reason)
	return strings.Contains(low, "timeout") ||
		strings.Contains(low, "deadline") ||
		strings.Contains(low, "connection") ||
		strings.Contains(low, "eof") ||
		strings.Contains(low, "reset") ||
		strings.Contains(low, "tls") ||
		strings.Contains(low, "失败")
}

var errCandidateSSRFOrRedirectBlocked = errors.New("候选站点地址或重定向被安全策略拦截")

func isRestrictedSSRFIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	// RFC 6598 CGNAT 100.64.0.0/10
	if len(ip) == 4 && ip[0] == 100 && ip[1] >= 64 && ip[1] <= 127 {
		return true
	}
	return false
}

func isHostAllowedForCandidate(host string, allowedHosts map[string]struct{}) bool {
	if len(allowedHosts) == 0 {
		return true
	}
	norm := indexer.NormalizeDomain(host)
	if norm == "" {
		return false
	}
	if _, ok := allowedHosts[norm]; ok {
		return true
	}
	for allowed := range allowedHosts {
		if strings.HasSuffix(norm, "."+allowed) || strings.HasSuffix(allowed, "."+norm) {
			return true
		}
	}
	return false
}

func validateCandidateProbeURL(rawURL string, allowedHosts map[string]struct{}) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return nil, fmt.Errorf("%w: 非法 URL", errCandidateSSRFOrRedirectBlocked)
	}
	host := strings.ToLower(strings.Trim(strings.TrimSpace(u.Hostname()), "."))
	if host == "" || host == "localhost" ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".localdomain") ||
		host == "metadata.google.internal" ||
		host == "metadata.goog" {
		return nil, fmt.Errorf("%w: 禁止访问本机或内网域名", errCandidateSSRFOrRedirectBlocked)
	}
	if ip := net.ParseIP(host); ip != nil && isRestrictedSSRFIP(ip) {
		return nil, fmt.Errorf("%w: 禁止访问受限 IP", errCandidateSSRFOrRedirectBlocked)
	}
	if len(allowedHosts) > 0 && !isHostAllowedForCandidate(host, allowedHosts) {
		return nil, fmt.Errorf("%w: 禁止跨域重定向至非本站点域名", errCandidateSSRFOrRedirectBlocked)
	}
	return u, nil
}

func buildCandidateProbeClient(tr http.RoundTripper, timeout time.Duration, allowedHosts map[string]struct{}) *http.Client {
	if timeout <= 0 {
		timeout = 12 * time.Second
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("%w: 重定向次数过多", errCandidateSSRFOrRedirectBlocked)
			}
			if _, err := validateCandidateProbeURL(req.URL.String(), allowedHosts); err != nil {
				return err
			}
			return nil
		},
	}
}

func buildCookieCloudDirectTransport(base *http.Client) (http.RoundTripper, bool) {
	// 若单测显式注入了非 *http.Transport 的自定义 RoundTripper，则直接复用以便纯离线拦截测试
	if base != nil && base.Transport != nil {
		if _, isStd := base.Transport.(*http.Transport); !isStd {
			return base.Transport, false
		}
	}
	var tr *http.Transport
	if base != nil {
		if bt, ok := base.Transport.(*http.Transport); ok && bt != nil {
			tr = bt.Clone()
		}
	}
	if tr == nil {
		if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
			tr = dt.Clone()
		} else {
			tr = &http.Transport{}
		}
	}
	// 直连 transport 严禁继承宿主机 HTTP_PROXY / HTTPS_PROXY 环境变量，避免代理地址触发下方 SSRF 校验误拦截
	tr.Proxy = nil
	dialer := &net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if ip := net.ParseIP(host); ip != nil {
			if isRestrictedSSRFIP(ip) {
				return nil, fmt.Errorf("%w: 拒绝连接受限 IP", errCandidateSSRFOrRedirectBlocked)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		var safeIP net.IP
		for _, item := range ips {
			if isRestrictedSSRFIP(item.IP) {
				return nil, fmt.Errorf("%w: 域名解析包含受限地址", errCandidateSSRFOrRedirectBlocked)
			}
			if safeIP == nil {
				safeIP = item.IP
			}
		}
		if safeIP == nil {
			return nil, fmt.Errorf("%w: 无可用公网 IP", errCandidateSSRFOrRedirectBlocked)
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort(safeIP.String(), port))
	}
	return tr, true
}

func buildCookieCloudProxyTransport(base *http.Client, rawProxy string) *http.Transport {
	proxyStr := strings.TrimSpace(rawProxy)
	if proxyStr == "" {
		return nil
	}
	pu, err := domain.ParseStrictProxyURL(proxyStr)
	if err != nil || pu == nil {
		return nil
	}
	var tr *http.Transport
	if base != nil {
		if bt, ok := base.Transport.(*http.Transport); ok && bt != nil {
			tr = bt.Clone()
		}
	}
	if tr == nil {
		if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
			tr = dt.Clone()
		} else {
			tr = &http.Transport{}
		}
	}
	tr.Proxy = func(req *http.Request) (*url.URL, error) {
		if req != nil && req.URL != nil {
			h := strings.ToLower(strings.TrimSpace(req.URL.Hostname()))
			if h == "localhost" {
				return nil, nil
			}
			if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
				return nil, nil
			}
		}
		return pu, nil
	}
	return tr
}

func isAPIKeyOnlySchema(schema string) bool {
	switch strings.ToLower(strings.TrimSpace(schema)) {
	case "mtorrent", "rousipro", "sunnypt", "hdarea", "piggo", "fluxtorrent", "colapt":
		return true
	default:
		return false
	}
}

func (c *SiteChain) verifyCookieCloudCandidate(
	ctx context.Context,
	def indexer.SiteDefinition,
	targetURL, cookie, ua string,
	preferProxy bool,
	allowedHosts map[string]struct{},
	directTransport http.RoundTripper,
	proxyTransport *http.Transport,
) (verified bool, usedProxy bool, reason string) {
	if _, err := validateCandidateProbeURL(targetURL, allowedHosts); err != nil {
		return false, false, err.Error()
	}

	baseTimeout := 12 * time.Second
	if c.httpClient != nil && c.httpClient.Timeout > 0 {
		baseTimeout = c.httpClient.Timeout
	}
	directTimeout := baseTimeout
	if proxyTransport != nil && directTimeout > 8*time.Second {
		// 存在代理回退时适当收敛直连超时，避免被墙站点长时间阻塞
		directTimeout = 8 * time.Second
	}
	proxyTimeout := baseTimeout
	if proxyTimeout < 10*time.Second {
		proxyTimeout = 10 * time.Second
	}

	type attempt struct {
		tr      http.RoundTripper
		timeout time.Duration
		isProxy bool
	}
	var attempts []attempt
	if preferProxy && proxyTransport != nil {
		attempts = append(attempts,
			attempt{tr: proxyTransport, timeout: proxyTimeout, isProxy: true},
			attempt{tr: directTransport, timeout: directTimeout, isProxy: false},
		)
	} else {
		attempts = append(attempts, attempt{tr: directTransport, timeout: directTimeout, isProxy: false})
		if proxyTransport != nil {
			attempts = append(attempts, attempt{tr: proxyTransport, timeout: proxyTimeout, isProxy: true})
		}
	}

	var lastReason string
	for idx, att := range attempts {
		// 父 ctx 已取消时立即中止，不再继续重试
		if ctx.Err() != nil {
			return false, false, ctx.Err().Error()
		}
		// 每次尝试独立派生超时上下文，确保直连超时不会耗尽代理回退预算
		attemptCtx, cancel := context.WithTimeout(ctx, att.timeout)
		cli := buildCandidateProbeClient(att.tr, att.timeout, allowedHosts)
		ok, isNetErr, r := c.probeCookieCloudCandidateOnce(attemptCtx, cli, def, targetURL, cookie, ua)
		cancel()
		if ok {
			return true, att.isProxy, ""
		}
		lastReason = r
		// 仅在网络连接/超时异常（或首轮使用代理失败）时回退另一种连接方式；明确返回登录失效/CF 盾/SSRF 拦截不再重试
		if !isNetErr && !(idx == 0 && att.isProxy) {
			break
		}
	}
	return false, false, lastReason
}

func (c *SiteChain) probeCookieCloudCandidateOnce(
	ctx context.Context,
	cli *http.Client,
	def indexer.SiteDefinition,
	targetURL, cookie, ua string,
) (verified bool, isNetErr bool, reason string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return false, false, "构造请求失败"
	}
	effUA := firstNonEmptyStr(ua, "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("User-Agent", effUA)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	if !def.Public && cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := cli.Do(req)
	if err != nil {
		if errors.Is(err, errCandidateSSRFOrRedirectBlocked) {
			return false, false, err.Error()
		}
		return false, true, "连接站点失败"
	}
	defer resp.Body.Close()

	bodyBytes, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if rerr != nil {
		return false, true, "读取响应失败"
	}
	body := string(bodyBytes)

	if indexer.IsUnderChallengeHTML(resp.StatusCode, resp.Header, body) {
		return false, false, "被 Cloudflare/人机验证防护拦截"
	}

	if def.Public {
		if resp.StatusCode >= 200 && resp.StatusCode < 400 {
			return true, false, ""
		}
		return false, false, fmt.Sprintf("公开站返回 HTTP %d", resp.StatusCode)
	}

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusInternalServerError {
		if resp.Request != nil && indexer.IsLoginRedirectURL(resp.Request.URL) {
			return false, false, "未检测到已登录状态（页面已跳转至登录页）"
		}
		switch indexer.DetectSiteLoginStateHTML(body) {
		case indexer.SiteLoginLoggedIn:
			return true, false, ""
		case indexer.SiteLoginFormDetected:
			// 明确命中密码登录表单，直接判定未登录，绝不回退 UserDataEngine
			return false, false, "未检测到已登录状态（页面返回登录表单）"
		}
	}

	// 仅对支持 Cookie 鉴权且首页既无密码框也无明显 HTML 标记的站点（如 Gazelle ajax.php 或需跳转 /index.php）静默复核
	if c.userdata != nil && resp.StatusCode == http.StatusOK && !isAPIKeyOnlySchema(def.Schema) {
		resolved := &indexer.ResolvedSite{
			Def: def,
			Runtime: indexer.RuntimeSiteConfig{
				Name:     def.Name,
				Domain:   indexer.NormalizeDomain(def.Domain),
				URL:      targetURL,
				Cookie:   cookie,
				UA:       effUA,
				Public:   false,
				Timeout:  12,
				IsActive: true,
			},
		}
		if ud, uerr := c.userdata.FetchAndParseSilent(ctx, cli, resolved); uerr == nil && ud != nil && ud.ErrMsg == "" {
			if ud.Username != "" || ud.UserID != "" {
				return true, false, ""
			}
		}
	}

	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusInternalServerError {
		return false, false, "未检测到已登录状态（没有该站点账号或 Cookie 已失效）"
	}
	return false, false, fmt.Sprintf("站点返回 HTTP %d", resp.StatusCode)
}

// TestSiteLiveness 探测单个站点是否连通/存活：
//   - 公开站（含存量 DB site.public=0/NULL 但内置 bundle 标记 public=true 的公开站如 dmhy/mikan/anibt）：
//     执行只读 HTTP 连通性探活（2xx/3xx），不误走私有站用户资料解析；
//   - 私有站：通过对应 schema 用户数据解析器校验登录态/APIKey 有效性。
func (c *SiteChain) TestSiteLiveness(ctx context.Context, site indexer.RuntimeSiteConfig) bool {
	ok, _ := c.testSiteLivenessDetailedWithClient(ctx, site, nil, false)
	return ok
}

// TestSiteLivenessDetailed 探测单个站点是否连通/存活，并在失败时返回经凭据脱敏与长度收敛后的具体原因。
func (c *SiteChain) TestSiteLivenessDetailed(ctx context.Context, site indexer.RuntimeSiteConfig) (bool, string) {
	return c.testSiteLivenessDetailedWithClient(ctx, site, nil, false)
}

func (c *SiteChain) testSiteLivenessWithClient(ctx context.Context, site indexer.RuntimeSiteConfig, overrideCli *http.Client, quiet bool) bool {
	ok, _ := c.testSiteLivenessDetailedWithClient(ctx, site, overrideCli, quiet)
	return ok
}

func (c *SiteChain) testSiteLivenessDetailedWithClient(ctx context.Context, site indexer.RuntimeSiteConfig, overrideCli *http.Client, quiet bool) (bool, string) {
	authLevel := 2
	if c.auth != nil {
		authLevel = c.auth.AuthLevel(ctx)
	}
	var resolved *indexer.ResolvedSite
	if c.registry != nil {
		if r, ok := c.registry.ResolveSite(firstNonEmptyStr(site.Domain, site.URL), authLevel, &site); ok {
			resolved = r
		}
	}

	if overrideCli == nil && site.Proxy {
		proxyCli, closeProxy := c.buildSharedProxyClient(ctx, 0)
		if closeProxy != nil {
			defer closeProxy()
		}
		if proxyCli != nil {
			overrideCli = proxyCli
		}
	}

	secrets := []string{site.APIKey, site.Token, site.Passkey, site.Cookie}
	isPublic := site.Public || (resolved != nil && resolved.Def.Public)
	if isPublic {
		ok, reason := c.probePublicSiteDetailed(ctx, site, resolved, overrideCli)
		if ok {
			return true, ""
		}
		return false, sanitizeLivenessDetail(reason, secrets...)
	}

	if c.registry == nil || c.userdata == nil {
		if site.Cookie != "" || site.APIKey != "" || site.Token != "" {
			return true, ""
		}
		return false, "未配置站点 Cookie 或 API 密钥"
	}
	if resolved == nil {
		if authLevel < 2 && !site.Public {
			return false, "尚未完成站点认证，无法解析私有站点"
		}
		return false, "无法解析站点域名或地址配置"
	}
	ud, err := c.userdata.FetchAndParseProbeWithClient(ctx, overrideCli, resolved, quiet)
	if ud != nil && strings.TrimSpace(ud.ErrMsg) != "" {
		return false, sanitizeLivenessDetail(ud.ErrMsg, secrets...)
	}
	if err != nil {
		return false, sanitizeLivenessDetail(formatLivenessError(err), secrets...)
	}
	if ud == nil {
		return false, "未提取到有效用户信息（请确认 Cookie 或 API 密钥有效）"
	}
	if ud.Username != "" || ud.UserID != "" || ud.Upload > 0 || ud.Download > 0 || ud.Bonus > 0 || ud.Seeding > 0 {
		return true, ""
	}
	return false, "未提取到有效用户信息（请确认 Cookie 或 API 密钥有效）"
}

func (c *SiteChain) probePublicSiteDetailed(ctx context.Context, site indexer.RuntimeSiteConfig, resolved *indexer.ResolvedSite, overrideCli *http.Client) (bool, string) {
	var targetURL string
	if strings.TrimSpace(site.URL) != "" {
		targetURL = strings.TrimSpace(site.URL)
	} else if resolved != nil && strings.TrimSpace(resolved.Def.URL) != "" {
		targetURL = strings.TrimSpace(resolved.Def.URL)
	} else if resolved != nil && strings.TrimSpace(resolved.Def.RSSSearchURL) != "" {
		targetURL = strings.ReplaceAll(resolved.Def.RSSSearchURL, "{keyword}", "")
	} else if strings.TrimSpace(site.Domain) != "" {
		targetURL = "https://" + strings.TrimLeft(strings.TrimSpace(site.Domain), "/") + "/"
	}
	if targetURL == "" {
		return false, "站点地址无效"
	}
	if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
		targetURL = "https://" + targetURL
	}

	cli := overrideCli
	if cli == nil && site.Proxy {
		proxyCli, closeProxy := c.buildSharedProxyClient(ctx, 0)
		if closeProxy != nil {
			defer closeProxy()
		}
		if proxyCli != nil {
			cli = proxyCli
		}
	}
	if cli == nil {
		cli = c.httpClient
	}
	if cli == nil {
		cli = c.directSiteClient(0)
	}
	ua := firstNonEmptyStr(site.UA, "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")

	// 优先执行轻量 HEAD 探活，若远端不支持 HEAD (405/403/501) 自动降级为只读 GET
	probeTimeout := indexer.SiteTimeoutDuration(site.Timeout)
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
		req, err := http.NewRequestWithContext(probeCtx, method, targetURL, nil)
		if err != nil {
			cancel()
			return false, "站点地址无效"
		}
		req.Header.Set("User-Agent", ua)
		req.Header.Set("Accept", "text/html,application/xml,application/rss+xml,*/*")

		resp, err := cli.Do(req)
		if err != nil {
			cancel()
			if method == http.MethodHead {
				continue
			}
			return false, formatLivenessError(err)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		cancel()

		if resp.StatusCode >= 200 && resp.StatusCode < 400 {
			return true, ""
		}
		if method == http.MethodHead && (resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented || resp.StatusCode == http.StatusForbidden) {
			continue
		}
		return false, fmt.Sprintf("站点返回 HTTP %d", resp.StatusCode)
	}
	return false, "网络请求超时或无法连通"
}

const maxLivenessDetailRunes = 160

var (
	reLivenessSensitiveKV = regexp.MustCompile(`(?i)\b(passkey|authkey|rsskey|api_?key|x-api-key|access_token|token|cookie|authorization|secret|pwd|password)\s*([:=])\s*([^\s"'&,;\)\]]+)`)
	reLivenessBearer      = regexp.MustCompile(`(?i)\b(bearer)\s+([A-Za-z0-9._~+/=-]{4,})`)
)

func formatLivenessError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "网络请求超时或无法连通"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "网络请求超时或无法连通"
	}
	var httpErr *indexer.HTTPStatusError
	if errors.As(err, &httpErr) && httpErr != nil {
		if msg := strings.TrimSpace(httpErr.Message); msg != "" {
			return msg
		}
		return fmt.Sprintf("站点返回 HTTP %d", httpErr.StatusCode)
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr != nil && urlErr.Err != nil {
		return "网络无法连通：" + urlErr.Err.Error()
	}
	return err.Error()
}

func sanitizeLivenessDetail(raw string, secrets ...string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, sec := range secrets {
		trimmed := strings.TrimSpace(sec)
		if len(trimmed) >= 4 {
			s = strings.ReplaceAll(s, trimmed, "***")
		}
	}
	s = redactErrorQueryParams(s)
	s = indexer.SanitizeSiteAlertText(s)
	s = reLivenessSensitiveKV.ReplaceAllString(s, "$1$2***")
	s = reLivenessBearer.ReplaceAllString(s, "$1 ***")
	s = strings.Join(strings.Fields(s), " ")
	runes := []rune(s)
	if len(runes) > maxLivenessDetailRunes {
		return string(runes[:maxLivenessDetailRunes-3]) + "..."
	}
	return s
}

// RefreshAllUserData 并发刷新所有已激活站点的用户数据并维护熔断哨兵状态。
func (c *SiteChain) RefreshAllUserData(ctx context.Context, maxConcurrency int) ([]*indexer.SiteUserData, error) {
	if maxConcurrency <= 0 {
		maxConcurrency = 4
	}
	sites, err := c.ResolveActiveSites(ctx, nil)
	if err != nil {
		return nil, err
	}
	if c.userdata == nil {
		return nil, fmt.Errorf("UserDataEngine 未装配")
	}

	startAt := time.Now()
	var (
		mu             sync.Mutex
		results        []*indexer.SiteUserData
		failedCount    int
		failedNames    []string
		circuitSkipped []string
		sem            = make(chan struct{}, maxConcurrency)
		wg             sync.WaitGroup
	)
	proxyCli, closeProxy := c.buildSharedProxyClient(ctx, 0)
	if closeProxy != nil {
		defer closeProxy()
	}
	for _, st := range sites {
		if st.Def.Public {
			continue
		}
		siteLabel := firstNonEmptyStr(st.Runtime.Name, st.Def.Name, st.Def.Domain)
		if c.sentinel != nil {
			if open, _ := c.sentinel.IsCircuitOpen(st.Def.Domain, true); open {
				circuitSkipped = append(circuitSkipped, siteLabel)
				continue
			}
		}
		wg.Add(1)
		go func(site *indexer.ResolvedSite, label string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			cli := c.selectSiteClient(site, proxyCli)
			ud, uerr := c.userdata.FetchAndParseWithClient(ctx, cli, site)
			if uerr == nil && ud != nil && (ud.AuthFailed || strings.TrimSpace(ud.ErrMsg) != "") {
				msg := strings.TrimSpace(ud.ErrMsg)
				if msg == "" {
					msg = "站点鉴权失效"
				}
				uerr = errors.New(msg)
			}
			if uerr != nil {
				if c.sentinel != nil {
					authFailed := (ud != nil && ud.AuthFailed) || indexer.IsAuthFailedError(uerr)
					c.sentinel.RecordFailure(ctx, site.Def.Domain, redactErrorQueryParams(uerr.Error()), authFailed)
				}
				if c.logger != nil && !c.userdata.HasLogger() {
					c.logger.WarnContext(ctx, fmt.Sprintf("刷新站点[%s]用户数据失败", label),
						"site", label, "domain", site.Def.Domain, "error", uerr.Error())
				}
				mu.Lock()
				failedCount++
				failedNames = append(failedNames, label)
				mu.Unlock()
				return
			}
			if c.sentinel != nil {
				c.sentinel.RecordSuccess(site.Def.Domain)
			}
			if c.repo != nil && ud != nil {
				_ = c.repo.SaveSiteUserData(ctx, ud)
			}
			mu.Lock()
			results = append(results, ud)
			mu.Unlock()
		}(st, siteLabel)
	}
	wg.Wait()
	if c.logger != nil && (len(results) > 0 || failedCount > 0 || len(circuitSkipped) > 0) {
		sort.Strings(failedNames)
		sort.Strings(circuitSkipped)
		msg := fmt.Sprintf("批量刷新站点用户数据完成：成功 %d 站，失败 %d 站", len(results), failedCount)
		if len(failedNames) > 0 {
			msg += fmt.Sprintf("（失败：%s）", strings.Join(failedNames, ","))
		}
		if len(circuitSkipped) > 0 {
			msg += fmt.Sprintf("，熔断跳过 %d 站[%s]", len(circuitSkipped), strings.Join(circuitSkipped, ","))
		}
		attrs := []any{
			"succeeded", len(results),
			"failed", failedCount,
			"span_ms", time.Since(startAt).Milliseconds(),
		}
		if len(failedNames) > 0 {
			attrs = append(attrs, "failed_sites", failedNames)
		}
		if len(circuitSkipped) > 0 {
			attrs = append(attrs, "circuit_skipped", circuitSkipped)
		}
		if len(results) == 0 && (failedCount > 0 || len(circuitSkipped) > 0) {
			c.logger.WarnContext(ctx, msg, attrs...)
		} else {
			c.logger.InfoContext(ctx, msg, attrs...)
		}
	}
	return results, nil
}

// RefreshSingleUserData 按站点域名或 ID 刷新单个站点的用户数据并持久化至 siteuserdata。
func (c *SiteChain) RefreshSingleUserData(ctx context.Context, domainOrID string) (*indexer.SiteUserData, error) {
	if c.userdata == nil {
		return nil, fmt.Errorf("UserDataEngine 未装配")
	}
	target := strings.TrimSpace(domainOrID)
	if target == "" {
		return nil, fmt.Errorf("缺少站点标识")
	}
	sites, err := c.ResolveActiveSites(ctx, nil)
	if err != nil {
		return nil, err
	}
	normTarget := indexer.NormalizeDomain(target)
	var matched *indexer.ResolvedSite
	for _, st := range sites {
		if fmt.Sprintf("%d", st.Runtime.ID) == target ||
			strings.EqualFold(st.Def.Domain, target) ||
			strings.EqualFold(st.Def.Domain, normTarget) ||
			strings.EqualFold(st.Runtime.Domain, target) ||
			(normTarget != "" && strings.EqualFold(indexer.NormalizeDomain(st.Runtime.Domain), normTarget)) ||
			strings.EqualFold(st.Runtime.Name, target) {
			matched = st
			break
		}
	}
	if matched == nil {
		return nil, fmt.Errorf("未找到匹配的已启用站点: %s", target)
	}
	if matched.Def.Public {
		return nil, fmt.Errorf("公开站点 %s 无个人做种数据", matched.Runtime.Name)
	}
	startAt := time.Now()
	siteLabel := firstNonEmptyStr(matched.Runtime.Name, matched.Def.Name, matched.Def.Domain)
	proxyCli, closeProxy := c.buildSharedProxyClient(ctx, 0)
	if closeProxy != nil {
		defer closeProxy()
	}
	ud, uerr := c.userdata.FetchAndParseWithClient(ctx, c.selectSiteClient(matched, proxyCli), matched)
	if uerr == nil && ud != nil && (ud.AuthFailed || strings.TrimSpace(ud.ErrMsg) != "") {
		msg := strings.TrimSpace(ud.ErrMsg)
		if msg == "" {
			msg = "站点鉴权失效"
		}
		uerr = errors.New(msg)
	}
	if uerr != nil {
		if c.sentinel != nil {
			authFailed := (ud != nil && ud.AuthFailed) || indexer.IsAuthFailedError(uerr)
			c.sentinel.RecordFailure(ctx, matched.Def.Domain, redactErrorQueryParams(uerr.Error()), authFailed)
		}
		if c.logger != nil && !c.userdata.HasLogger() {
			c.logger.WarnContext(ctx, fmt.Sprintf("刷新站点[%s]用户数据失败", siteLabel),
				"site", siteLabel, "domain", matched.Def.Domain, "span_ms", time.Since(startAt).Milliseconds(), "error", uerr.Error())
		}
		return nil, uerr
	}
	if c.sentinel != nil {
		c.sentinel.RecordSuccess(matched.Def.Domain)
	}
	if c.repo != nil && ud != nil {
		_ = c.repo.SaveSiteUserData(ctx, ud)
	}
	if c.logger != nil && ud != nil {
		c.logger.InfoContext(ctx, fmt.Sprintf("刷新站点[%s]用户数据成功", siteLabel),
			"site", siteLabel, "domain", matched.Def.Domain, "schema", ud.Schema,
			"seeding", ud.Seeding, "span_ms", time.Since(startAt).Milliseconds())
	}
	return ud, nil
}

// FetchRSSFeeds 并发拉取指定（或全部已配置 RSS 的启用）站点的 RSS 种子条目，供 SubscribeChain 增量匹配直推。
func (c *SiteChain) FetchRSSFeeds(ctx context.Context, siteIDs []int64, maxConcurrency int) ([]domain.TorrentInfo, error) {
	startAt := time.Now()
	sites, err := c.ResolveActiveSites(ctx, siteIDs)
	if err != nil {
		return nil, err
	}
	var targets []*indexer.ResolvedSite
	var circuitSkipped []string
	for _, st := range sites {
		if st == nil {
			continue
		}
		effectiveSite := st
		if strings.TrimSpace(st.Runtime.RSS) == "" {
			if defRSS := defaultPublicSiteRSS(st); defRSS != "" {
				cp := *st
				cp.Runtime.RSS = defRSS
				effectiveSite = &cp
			} else {
				continue
			}
		}
		if c.sentinel != nil {
			if open, _ := c.sentinel.IsCircuitOpen(effectiveSite.Def.Domain, false); open {
				circuitSkipped = append(circuitSkipped, firstNonEmptyStr(effectiveSite.Runtime.Name, effectiveSite.Def.Name, effectiveSite.Def.Domain))
				continue
			}
		}
		targets = append(targets, effectiveSite)
	}
	if len(targets) == 0 {
		if c.logger != nil {
			skippedPrivate := c.countAuthSkippedRSSSites(ctx, siteIDs)
			if skippedPrivate > 0 {
				c.logger.WarnContext(ctx,
					fmt.Sprintf("已配置 %d 个 RSS 私有站点，因尚未完成站点认证被跳过（若为公开 BT/RSS 站点，请在站点编辑中开启「公开站点」）", skippedPrivate),
					"skipped_private_sites", skippedPrivate,
				)
			} else if len(circuitSkipped) > 0 {
				sort.Strings(circuitSkipped)
				c.logger.WarnContext(ctx,
					fmt.Sprintf("站点 RSS 抓取跳过：全部 %d 个站点处于熔断冷却期[%s]", len(circuitSkipped), strings.Join(circuitSkipped, ",")),
					"circuit_skipped", circuitSkipped,
				)
			} else {
				c.logger.DebugContext(ctx, "无可用的 RSS 订阅站点，跳过抓取")
			}
		}
		return nil, nil
	}
	if c.logger != nil {
		names := make([]string, 0, len(targets))
		for _, st := range targets {
			names = append(names, st.Runtime.Name)
		}
		c.logger.DebugContext(ctx, "开始抓取站点 RSS", "site_count", len(targets), "sites", strings.Join(names, ", "))
	}
	if maxConcurrency <= 0 {
		maxConcurrency = 4
	}
	sem := make(chan struct{}, maxConcurrency)
	var (
		mu             sync.Mutex
		wg             sync.WaitGroup
		all            []domain.TorrentInfo
		succeededSites int
		failedSites    int
		failedNames    []string
		perSite        = make(map[string]int, len(targets))
	)
	proxyCli, closeProxy := c.buildSharedProxyClient(ctx, 0)
	if closeProxy != nil {
		defer closeProxy()
	}
	for _, st := range targets {
		wg.Add(1)
		go func(site *indexer.ResolvedSite) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			siteStart := time.Now()
			siteLabel := firstNonEmptyStr(site.Runtime.Name, site.Def.Name, site.Def.Domain)
			items, ferr := indexer.FetchSiteRSS(ctx, c.selectSiteClientOrDefault(site, proxyCli), site)
			if ferr != nil {
				safeErr := redactErrorQueryParams(ferr.Error())
				mu.Lock()
				failedSites++
				failedNames = append(failedNames, siteLabel)
				mu.Unlock()
				if c.sentinel != nil && ctx.Err() == nil {
					authFailed := indexer.IsAuthFailedError(ferr)
					c.sentinel.RecordFailure(ctx, site.Def.Domain, safeErr, authFailed)
				}
				if c.logger != nil {
					c.logger.WarnContext(ctx, fmt.Sprintf("站点[%s] RSS 抓取失败：%s", siteLabel, safeErr),
						"site", siteLabel, "domain", site.Def.Domain,
						"span_ms", time.Since(siteStart).Milliseconds(), "error", safeErr)
				}
				return
			}
			if c.logger != nil {
				c.logger.DebugContext(ctx, fmt.Sprintf("站点[%s] RSS 抓取明细", siteLabel),
					"site", siteLabel, "count", len(items), "span_ms", time.Since(siteStart).Milliseconds())
			}
			if c.sentinel != nil {
				c.sentinel.RecordSuccess(site.Def.Domain)
			}
			mu.Lock()
			succeededSites++
			perSite[siteLabel] = len(items)
			all = append(all, items...)
			mu.Unlock()
		}(st)
	}
	wg.Wait()
	if c.logger != nil {
		elapsedMs := time.Since(startAt).Milliseconds()
		sort.Strings(failedNames)
		sort.Strings(circuitSkipped)
		attrs := []any{
			"count", len(all),
			"succeeded", succeededSites,
			"failed", failedSites,
			"site_count", len(targets),
			"per_site", perSite,
			"span_ms", elapsedMs,
		}
		if len(failedNames) > 0 {
			attrs = append(attrs, "failed_sites", failedNames)
		}
		if len(circuitSkipped) > 0 {
			attrs = append(attrs, "circuit_skipped", circuitSkipped)
		}
		switch {
		case len(all) > 0:
			msg := fmt.Sprintf("站点 RSS 抓取完成：共获取 %d 条种子（成功 %d/%d 站）", len(all), succeededSites, len(targets))
			if len(failedNames) > 0 {
				msg += fmt.Sprintf("，失败 %d 站[%s]", len(failedNames), strings.Join(failedNames, ","))
			}
			if len(circuitSkipped) > 0 {
				msg += fmt.Sprintf("，熔断跳过 %d 站[%s]", len(circuitSkipped), strings.Join(circuitSkipped, ","))
			}
			c.logger.InfoContext(ctx, msg, attrs...)
		case failedSites > 0:
			msg := fmt.Sprintf("站点 RSS 抓取未获取到种子（失败 %d/%d 站[%s]）", failedSites, len(targets), strings.Join(failedNames, ","))
			c.logger.WarnContext(ctx, msg, attrs...)
		default:
			c.logger.DebugContext(ctx, "站点 RSS 抓取无新条目", attrs...)
		}
	}
	return all, nil
}

// FetchSpiderFeeds 并发抓取指定（或全部已启用）站点的列表页最新种子（SUBSCRIBE_MODE=spider），
// 保留网页/API 级促销、做种数、H&R 与站点标签，同时覆盖未配置 RSS 链接的 API/网页站点。
// 若单站非鉴权原因抓取失败且配置了可用 RSS 源，则自动降级拉取该站 RSS 并记录告警日志。
func (c *SiteChain) FetchSpiderFeeds(ctx context.Context, siteIDs []int64, maxConcurrency int) ([]domain.TorrentInfo, error) {
	startAt := time.Now()
	sites, err := c.ResolveActiveSites(ctx, siteIDs)
	if err != nil {
		return nil, err
	}
	var targets []*indexer.ResolvedSite
	var circuitSkipped []string
	for _, st := range sites {
		if st == nil {
			continue
		}
		if c.sentinel != nil {
			if open, _ := c.sentinel.IsCircuitOpen(st.Def.Domain, false); open {
				circuitSkipped = append(circuitSkipped, firstNonEmptyStr(st.Runtime.Name, st.Def.Name, st.Def.Domain))
				continue
			}
		}
		targets = append(targets, st)
	}
	if len(targets) == 0 {
		if c.logger != nil {
			skippedPrivate := c.countAuthSkippedSites(ctx, siteIDs, false)
			if skippedPrivate > 0 {
				c.logger.WarnContext(ctx,
					fmt.Sprintf("已启用 %d 个私有站点，因尚未完成站点认证被跳过（若为公开站点，请在站点编辑中开启「公开站点」）", skippedPrivate),
					"skipped_private_sites", skippedPrivate,
				)
			} else if len(circuitSkipped) > 0 {
				sort.Strings(circuitSkipped)
				c.logger.WarnContext(ctx,
					fmt.Sprintf("站点 Spider 抓取跳过：全部 %d 个站点处于熔断冷却期[%s]", len(circuitSkipped), strings.Join(circuitSkipped, ",")),
					"circuit_skipped", circuitSkipped,
				)
			} else {
				c.logger.DebugContext(ctx, "无可用的 Spider 订阅站点，跳过抓取")
			}
		}
		return nil, nil
	}
	proxyCli, closeProxy := c.buildSharedProxyClient(ctx, 0)
	if closeProxy != nil {
		defer closeProxy()
	}
	spiders := c.spiders
	if spiders == nil {
		spiders = indexer.NewSpiderRegistry(c.httpClient, nil)
		if c.proxyURLFn != nil {
			spiders.SetClientSelector(c.siteClientSelector(0))
		}
	}
	if c.logger != nil {
		names := make([]string, 0, len(targets))
		for _, st := range targets {
			names = append(names, firstNonEmptyStr(st.Runtime.Name, st.Def.Name, st.Def.Domain))
		}
		c.logger.DebugContext(ctx, "开始抓取站点列表页 (Spider)", "site_count", len(targets), "sites", strings.Join(names, ", "))
	}
	if maxConcurrency <= 0 {
		maxConcurrency = 4
	}
	sem := make(chan struct{}, maxConcurrency)
	var (
		mu             sync.Mutex
		wg             sync.WaitGroup
		all            []domain.TorrentInfo
		succeededSites int
		fallbackSites  int
		failedSites    int
		failedNames    []string
		perSite        = make(map[string]int, len(targets))
	)
	for _, st := range targets {
		wg.Add(1)
		go func(site *indexer.ResolvedSite) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			siteStart := time.Now()
			siteLabel := firstNonEmptyStr(site.Runtime.Name, site.Def.Name, site.Def.Domain)
			if c.sentinel != nil {
				// 消费半开试探令牌防并发惊群，并遵守站点滑动窗口流控（与 SearchEngine 对齐）
				if open, _ := c.sentinel.IsCircuitOpen(site.Def.Domain, true); open {
					mu.Lock()
					circuitSkipped = append(circuitSkipped, siteLabel)
					mu.Unlock()
					return
				}
				if limited, limReason := c.sentinel.WaitRateLimit(
					ctx,
					site.Def.Domain,
					site.Runtime.LimitInterval,
					site.Runtime.LimitCount,
					site.Runtime.LimitSeconds,
					5*time.Second,
				); limited {
					c.sentinel.ReleaseHalfOpen(site.Def.Domain)
					if c.logger != nil {
						c.logger.DebugContext(ctx, fmt.Sprintf("站点[%s]触发流控跳过 Spider 抓取", siteLabel),
							"site", siteLabel, "domain", site.Def.Domain, "reason", limReason)
					}
					return
				}
			}
			tryFallbackRSS := func(reason string) bool {
				fallbackRSS := strings.TrimSpace(site.Runtime.RSS)
				if fallbackRSS == "" {
					fallbackRSS = defaultPublicSiteRSS(site)
				}
				if fallbackRSS == "" {
					return false
				}
				rssSite := *site
				rssSite.Runtime.RSS = fallbackRSS
				rssItems, rerr := indexer.FetchSiteRSS(ctx, c.selectSiteClientOrDefault(&rssSite, proxyCli), &rssSite)
				if rerr != nil {
					if c.logger != nil {
						safeRErr := redactErrorQueryParams(rerr.Error())
						c.logger.WarnContext(ctx, fmt.Sprintf("站点[%s] Spider 降级 RSS 也失败：%s", siteLabel, safeRErr),
							"site", siteLabel, "domain", site.Def.Domain,
							"spider_reason", reason, "error", safeRErr)
					}
					return false
				}
				if c.sentinel != nil {
					c.sentinel.RecordSuccess(site.Def.Domain)
				}
				if c.logger != nil {
					c.logger.WarnContext(ctx, fmt.Sprintf("站点[%s] Spider %s，已自动降级 RSS（%d 条）", siteLabel, reason, len(rssItems)),
						"site", siteLabel, "domain", site.Def.Domain,
						"count", len(rssItems), "fallback_rss", true,
						"span_ms", time.Since(siteStart).Milliseconds())
				}
				mu.Lock()
				succeededSites++
				fallbackSites++
				perSite[siteLabel] = len(rssItems)
				all = append(all, rssItems...)
				mu.Unlock()
				return true
			}

			res, serr := spiders.SearchSite(ctx, site, "", "", "", 0)
			if ctx.Err() != nil {
				if c.sentinel != nil {
					c.sentinel.ReleaseHalfOpen(site.Def.Domain)
				}
				return
			}
			isPublic := site.Def.Public || site.Runtime.Public
			hasCreds := strings.TrimSpace(site.Runtime.Cookie) != "" ||
				strings.TrimSpace(site.Runtime.APIKey) != "" ||
				strings.TrimSpace(site.Runtime.Token) != ""
			// 无凭据的公开 BT 站遇 403 属于 WAF/限流而非登录态过期，不应标记 AuthFailed 阻断降级
			authFailed := res.AuthFailed && (!isPublic || hasCreds)
			if serr == nil && authFailed {
				serr = errors.New("站点登录态已失效")
			}
			if serr != nil {
				lowErr := strings.ToLower(serr.Error())
				// 避免将 Cloudflare 质询 403 或无凭据公开站 WAF 403 误判为私有站 Cookie 失效
				isCFChallenge := strings.Contains(lowErr, "cloudflare") || strings.Contains(lowErr, "质询") || strings.Contains(lowErr, "challenge")
				if !authFailed && (!isPublic || hasCreds) && !isCFChallenge &&
					indexer.IsAuthFailedError(serr) {
					authFailed = true
				}
				safeErr := redactErrorQueryParams(serr.Error())
				// 非鉴权失败且站点存在可用 RSS 源时，自动降级至 RSS 抓取保证订阅不中断
				if !authFailed && tryFallbackRSS("抓取失败（"+safeErr+"）") {
					return
				}
				mu.Lock()
				failedSites++
				failedNames = append(failedNames, siteLabel)
				mu.Unlock()
				if c.sentinel != nil {
					c.sentinel.RecordFailure(ctx, site.Def.Domain, safeErr, authFailed)
				}
				if c.logger != nil {
					c.logger.WarnContext(ctx, fmt.Sprintf("站点[%s] Spider 抓取失败：%s", siteLabel, safeErr),
						"site", siteLabel, "domain", site.Def.Domain,
						"auth_failed", authFailed,
						"span_ms", time.Since(siteStart).Milliseconds(), "error", safeErr)
				}
				return
			}
			// 列表页无报错但静默返回 0 条（如站点无 HTML 选择器或专站解析空结果）时，若有可用 RSS 源则尝试降级补拉
			if len(res.Torrents) == 0 && tryFallbackRSS("列表页返回 0 条种子") {
				return
			}
			if c.logger != nil {
				c.logger.DebugContext(ctx, fmt.Sprintf("站点[%s] Spider 抓取明细", siteLabel),
					"site", siteLabel, "count", len(res.Torrents), "span_ms", time.Since(siteStart).Milliseconds())
			}
			if c.sentinel != nil {
				c.sentinel.RecordSuccess(site.Def.Domain)
			}
			mu.Lock()
			succeededSites++
			perSite[siteLabel] = len(res.Torrents)
			all = append(all, res.Torrents...)
			mu.Unlock()
		}(st)
	}
	wg.Wait()
	if c.logger != nil {
		elapsedMs := time.Since(startAt).Milliseconds()
		sort.Strings(failedNames)
		sort.Strings(circuitSkipped)
		attrs := []any{
			"mode", "spider",
			"count", len(all),
			"succeeded", succeededSites,
			"fallback_rss", fallbackSites,
			"failed", failedSites,
			"site_count", len(targets),
			"per_site", perSite,
			"span_ms", elapsedMs,
		}
		if len(failedNames) > 0 {
			attrs = append(attrs, "failed_sites", failedNames)
		}
		if len(circuitSkipped) > 0 {
			attrs = append(attrs, "circuit_skipped", circuitSkipped)
		}
		switch {
		case len(all) > 0:
			msg := fmt.Sprintf("站点 Spider 抓取完成：共获取 %d 条种子（成功 %d/%d 站）", len(all), succeededSites, len(targets))
			if fallbackSites > 0 {
				msg += fmt.Sprintf("，RSS 降级 %d 站", fallbackSites)
			}
			if len(failedNames) > 0 {
				msg += fmt.Sprintf("，失败 %d 站[%s]", len(failedNames), strings.Join(failedNames, ","))
			}
			if len(circuitSkipped) > 0 {
				msg += fmt.Sprintf("，熔断跳过 %d 站[%s]", len(circuitSkipped), strings.Join(circuitSkipped, ","))
			}
			c.logger.InfoContext(ctx, msg, attrs...)
		case failedSites > 0:
			msg := fmt.Sprintf("站点 Spider 抓取未获取到种子（失败 %d/%d 站[%s]）", failedSites, len(targets), strings.Join(failedNames, ","))
			c.logger.WarnContext(ctx, msg, attrs...)
		default:
			c.logger.DebugContext(ctx, "站点 Spider 抓取无新条目", attrs...)
		}
	}
	return all, nil
}

// redactErrorQueryParams 脱敏错误文本中可能携带的 URL 查询参数（如 passkey / rsskey / token），防止凭据泄露进日志。
func redactErrorQueryParams(raw string) string {
	if !strings.Contains(raw, "?") {
		return raw
	}
	parts := strings.Fields(raw)
	changed := false
	for i, p := range parts {
		if !strings.Contains(p, "http://") && !strings.Contains(p, "https://") {
			continue
		}
		trimmed := strings.Trim(p, `"'():;,`)
		u, err := url.Parse(trimmed)
		if err != nil || u.RawQuery == "" {
			continue
		}
		u.User = nil
		u.RawQuery = "REDACTED"
		parts[i] = strings.Replace(p, trimmed, u.String(), 1)
		changed = true
	}
	if !changed {
		return raw
	}
	return strings.Join(parts, " ")
}

// countAuthSkippedRSSSites 统计因 authLevel < 2 未通过认证而被跳过、但实际已启用且配置了 RSS 的私有站点数量。
func (c *SiteChain) countAuthSkippedRSSSites(ctx context.Context, filterSiteIDs []int64) int {
	return c.countAuthSkippedSites(ctx, filterSiteIDs, true)
}

// countAuthSkippedSites 统计因 authLevel < 2 未通过认证而被跳过的私有站点数量。
func (c *SiteChain) countAuthSkippedSites(ctx context.Context, filterSiteIDs []int64, requireRSS bool) int {
	if c.repo == nil {
		return 0
	}
	authLevel := 1
	if c.auth != nil {
		authLevel = c.auth.AuthLevel(ctx)
	}
	if authLevel >= 2 {
		return 0
	}
	sites, err := c.repo.ListActiveSites(ctx)
	if err != nil {
		return 0
	}
	allowSet := make(map[int64]struct{}, len(filterSiteIDs))
	for _, id := range filterSiteIDs {
		allowSet[id] = struct{}{}
	}
	skipped := 0
	for _, st := range sites {
		if !st.IsActive || st.Public {
			continue
		}
		if requireRSS && strings.TrimSpace(st.RSS) == "" {
			continue
		}
		if len(allowSet) > 0 {
			if _, ok := allowSet[st.ID]; !ok {
				continue
			}
		}
		skipped++
	}
	return skipped
}

// defaultPublicSiteRSS 为未手工填写 Runtime.RSS 的已知公开 BT 站返回默认公共 RSS 订阅源，
// 确保后台 RSS 刷新与新入库检测开箱可用。
func defaultPublicSiteRSS(st *indexer.ResolvedSite) string {
	if st == nil || !st.Def.Public {
		return ""
	}
	dom := strings.ToLower(strings.TrimSpace(firstNonEmptyStr(st.Runtime.Domain, st.Def.Domain)))
	base := strings.TrimRight(strings.TrimSpace(firstNonEmptyStr(st.Runtime.URL, st.Def.URL)), "/")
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
	raw := strings.TrimSpace(st.Def.RSSSearchURL)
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
