package chain

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

const (
	// maxSiteMessageSeenPerDomain 每个站点最多保留最近 500 条已处理站内信指纹（防状态表无限膨胀）。
	maxSiteMessageSeenPerDomain = 500
	// maxSiteMessageDetailFetchPerSite 单站单轮最多拉取详情页的条数（保护站点防限流，超出部分仅推标题）。
	maxSiteMessageDetailFetchPerSite = 5
	// maxSiteMessageBaselineNotify 首轮冷启动建基线时单站最多推送的最新消息条数（防老账号积压炸屏）。
	maxSiteMessageBaselineNotify = 3
	// baselineRecentWindow 首轮建基线时仅对最近 24 小时内的新消息放行推送，历史旧信静默入基线。
	baselineRecentWindow = 24 * time.Hour
)

// SiteDomainMessageState 记录单个站点的站内信去重基线状态。
type SiteDomainMessageState struct {
	Initialized   bool             `json:"initialized"`
	Seen          map[string]int64 `json:"seen"`
	LastCheckedAt int64            `json:"last_checked_at,omitempty"`
}

// SiteMessageState 为持久化至 systemconfig 的全站站内信去重状态集合。
type SiteMessageState struct {
	Version int                                `json:"version"`
	Domains map[string]*SiteDomainMessageState `json:"domains"`
}

func newEmptySiteMessageState() *SiteMessageState {
	return &SiteMessageState{
		Version: 1,
		Domains: make(map[string]*SiteDomainMessageState),
	}
}

// SiteMessageStateStore 抽象站内信去重基线的持久化存储。
type SiteMessageStateStore interface {
	LoadSiteMessageState(ctx context.Context) (*SiteMessageState, error)
	SaveSiteMessageState(ctx context.Context, state *SiteMessageState) error
}

// SiteMessageEventPayload 作为 EventSiteMessageReceived 事件的载荷，供通知模块投递。
type SiteMessageEventPayload struct {
	Domain      string                `json:"domain"`
	SiteName    string                `json:"site_name"`
	InboxURL    string                `json:"inbox_url,omitempty"`
	TotalUnread int                   `json:"total_unread"`
	Messages    []indexer.SiteMessage `json:"messages"`
}

// SiteMessageSiteResult 记录单站一次巡检的执行结果。
type SiteMessageSiteResult struct {
	Domain         string                `json:"domain"`
	SiteName       string                `json:"site_name"`
	TotalUnread    int                   `json:"total_unread"`
	NewCount       int                   `json:"new_count"`
	BaselinedCount int                   `json:"baselined_count,omitempty"`
	AuthFailed     bool                  `json:"auth_failed,omitempty"`
	SkippedReason  string                `json:"skipped_reason,omitempty"`
	Error          string                `json:"error,omitempty"`
	NewMessages    []indexer.SiteMessage `json:"new_messages,omitempty"`
}

// SiteMessageCheckReport 汇总全站或单站一次站内信巡检报告。
type SiteMessageCheckReport struct {
	CheckedSites   int                     `json:"checked_sites"`
	NotifiedSites  int                     `json:"notified_sites"`
	NewMessages    int                     `json:"new_messages"`
	BaselinedCount int                     `json:"baselined_count"`
	FailedSites    int                     `json:"failed_sites"`
	SkippedSites   int                     `json:"skipped_sites"`
	Details        []SiteMessageSiteResult `json:"details"`
}

// buildFailClosedProxyTransport 构造严格阻断（fail-closed）的代理传输层，
// 当显式配置的代理 URL 无法解析、含未转义 '#' 或缺少主机名时直接报错，绝不静默降级直连泄露真实 IP。
func buildFailClosedProxyTransport(base *http.Client, proxyErr error) *http.Transport {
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
	tr.Proxy = func(*http.Request) (*url.URL, error) {
		return nil, proxyErr
	}
	return tr
}

// buildSiteProxyTransport 构造单站代理（site.proxy=1）专用 http.Transport。
// 与 CookieCloud 探测专用传输不同，此处遵循用户显式单站代理配置，不跳过 loopback，从而兼容本地代理网关与离线测试代理。
// 当 rawProxy 非空但解析非法（如含未转义 '#' 截断或空 Host）时返回 fail-closed transport，严禁退回直连。
func buildSiteProxyTransport(base *http.Client, rawProxy string) *http.Transport {
	proxyStr := strings.TrimSpace(rawProxy)
	if proxyStr == "" {
		return nil
	}
	pu, err := domain.ParseStrictProxyURL(proxyStr)
	if err != nil {
		return buildFailClosedProxyTransport(base, err)
	}
	if pu == nil {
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
	tr.Proxy = http.ProxyURL(pu)
	return tr
}

func (c *SiteChain) directSiteClient(timeout time.Duration) *http.Client {
	if c != nil && c.httpClient != nil {
		if c.httpClient.Transport != nil {
			if _, isStd := c.httpClient.Transport.(*http.Transport); !isStd {
				// 尊重单测注入的非 *http.Transport 自定义 RoundTripper
				if timeout > 0 && c.httpClient.Timeout != timeout {
					return &http.Client{Timeout: timeout, Transport: c.httpClient.Transport}
				}
				return c.httpClient
			}
		}
	}
	c.proxyPoolMu.Lock()
	if c.directTransport == nil {
		var tr *http.Transport
		if c != nil && c.httpClient != nil {
			if bt, ok := c.httpClient.Transport.(*http.Transport); ok && bt != nil {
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
		// site.proxy=false 必须强制直连，不受宿主机 HTTP_PROXY 环境变量干扰
		tr.Proxy = nil
		c.directTransport = tr
	}
	tr := c.directTransport
	c.proxyPoolMu.Unlock()
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}
}

func (c *SiteChain) siteClientSelector(timeout time.Duration) indexer.HTTPClientSelector {
	return func(ctx context.Context, useProxy bool) *http.Client {
		if !useProxy || c == nil || c.proxyURLFn == nil {
			return c.directSiteClient(timeout)
		}
		rawProxy := strings.TrimSpace(c.proxyURLFn(ctx))
		c.proxyPoolMu.Lock()
		defer c.proxyPoolMu.Unlock()

		if rawProxy == "" {
			if ctx.Err() == nil && c.proxyTransport != nil {
				c.proxyTransport.CloseIdleConnections()
				c.proxyTransport = nil
				c.proxyTransURL = ""
			}
			if c.directTransport == nil {
				tr := http.DefaultTransport.(*http.Transport).Clone()
				tr.Proxy = nil
				c.directTransport = tr
			}
			return &http.Client{Timeout: timeout, Transport: c.directTransport}
		}
		if c.proxyTransport != nil && c.proxyTransURL == rawProxy {
			return &http.Client{Timeout: timeout, Transport: c.proxyTransport}
		}
		tr := buildSiteProxyTransport(c.httpClient, rawProxy)
		if tr == nil {
			tr = buildFailClosedProxyTransport(c.httpClient, domain.ErrInvalidProxyURL)
		}
		if c.proxyTransport != nil {
			c.proxyTransport.CloseIdleConnections()
		}
		c.proxyTransport = tr
		c.proxyTransURL = rawProxy
		return &http.Client{Timeout: timeout, Transport: tr}
	}
}

func (c *SiteChain) buildSharedProxyClient(ctx context.Context, timeout time.Duration) (*http.Client, func()) {
	if c == nil || c.proxyURLFn == nil {
		return nil, nil
	}
	rawProxy := strings.TrimSpace(c.proxyURLFn(ctx))
	if rawProxy == "" {
		return nil, nil
	}
	tr := buildSiteProxyTransport(c.httpClient, rawProxy)
	if tr == nil {
		tr = buildFailClosedProxyTransport(c.httpClient, domain.ErrInvalidProxyURL)
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
	}, tr.CloseIdleConnections
}

func (c *SiteChain) selectSiteClient(site *indexer.ResolvedSite, proxyCli *http.Client) *http.Client {
	if site != nil && site.Runtime.Proxy && proxyCli != nil {
		return proxyCli
	}
	return nil
}

func (c *SiteChain) selectSiteClientOrDefault(site *indexer.ResolvedSite, proxyCli *http.Client) *http.Client {
	if site != nil && site.Runtime.Proxy && proxyCli != nil {
		return proxyCli
	}
	if c != nil && c.httpClient != nil {
		return c.httpClient
	}
	return c.directSiteClient(0)
}

// CheckUnreadMessages 巡检已启用私有站点的未读站内信，完成去重、防历史炸屏基线建档、按需详情拉取并触发通知事件。
// targetDomainOrID 为空时巡检全部启用私有站；非空时按站点 ID / 域名 / 站名精确匹配单站。
func (c *SiteChain) CheckUnreadMessages(ctx context.Context, targetDomainOrID string, maxConcurrency int) (*SiteMessageCheckReport, error) {
	if c == nil || c.userdata == nil {
		return nil, fmt.Errorf("UserDataEngine 未装配")
	}
	if maxConcurrency <= 0 {
		maxConcurrency = 4
	}

	c.msgCheckMu.Lock()
	defer c.msgCheckMu.Unlock()

	sites, err := c.ResolveActiveSites(ctx, nil)
	if err != nil {
		return nil, err
	}

	target := strings.TrimSpace(targetDomainOrID)
	normTarget := indexer.NormalizeDomain(target)
	var selected []*indexer.ResolvedSite
	for _, st := range sites {
		if st == nil || st.Def.Public {
			continue
		}
		if strings.TrimSpace(st.Runtime.Cookie) == "" &&
			strings.TrimSpace(st.Runtime.APIKey) == "" &&
			strings.TrimSpace(st.Runtime.Token) == "" {
			continue
		}
		if target != "" {
			if fmt.Sprintf("%d", st.Runtime.ID) != target &&
				!strings.EqualFold(st.Def.Domain, target) &&
				!strings.EqualFold(st.Def.Domain, normTarget) &&
				!strings.EqualFold(st.Runtime.Name, target) {
				continue
			}
		}
		selected = append(selected, st)
	}
	if target != "" && len(selected) == 0 {
		return nil, fmt.Errorf("未找到匹配的已启用私有站点: %s", target)
	}

	state := newEmptySiteMessageState()
	if c.msgStateStore != nil {
		if loaded, lerr := c.msgStateStore.LoadSiteMessageState(ctx); lerr == nil && loaded != nil {
			state = loaded
		}
	}

	proxyCli, closeProxy := c.buildSharedProxyClient(ctx, 0)
	if closeProxy != nil {
		defer closeProxy()
	}

	startAt := time.Now()
	now := time.Now()
	report := &SiteMessageCheckReport{
		Details: make([]SiteMessageSiteResult, 0, len(selected)),
	}

	var (
		mu          sync.Mutex
		stateDirty  bool
		sem         = make(chan struct{}, maxConcurrency)
		wg          sync.WaitGroup
		failedNames []string
	)

	for _, st := range selected {
		dom := indexer.NormalizeDomain(firstNonEmptyStr(st.Def.Domain, st.Runtime.Domain))
		siteLabel := firstNonEmptyStr(st.Runtime.Name, st.Def.Name, dom)
		if dom == "" {
			continue
		}
		if c.sentinel != nil {
			if open, _ := c.sentinel.IsCircuitOpen(dom, false); open {
				report.SkippedSites++
				report.Details = append(report.Details, SiteMessageSiteResult{
					Domain:        dom,
					SiteName:      siteLabel,
					SkippedReason: "站点处于健康熔断冷却期",
				})
				continue
			}
		}

		wg.Add(1)
		go func(site *indexer.ResolvedSite, domainKey, label string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}

			if c.sentinel != nil && (site.Runtime.LimitInterval > 0 || site.Runtime.LimitSeconds > 0) {
				if limited, limReason := c.sentinel.WaitRateLimit(
					ctx, domainKey,
					site.Runtime.LimitInterval, site.Runtime.LimitCount, site.Runtime.LimitSeconds,
					2*time.Second,
				); limited {
					mu.Lock()
					report.SkippedSites++
					report.Details = append(report.Details, SiteMessageSiteResult{
						Domain:        domainKey,
						SiteName:      label,
						SkippedReason: limReason,
					})
					mu.Unlock()
					return
				}
			}

			cli := c.selectSiteClient(site, proxyCli)
			fetchRes, ferr := c.userdata.FetchUnreadMessages(ctx, cli, site)
			if ferr != nil || (fetchRes != nil && fetchRes.AuthFailed) {
				authFailed := fetchRes != nil && fetchRes.AuthFailed
				errMsg := "站内信抓取失败"
				if ferr != nil {
					errMsg = indexer.SanitizeSiteAlertText(ferr.Error())
				} else if authFailed {
					errMsg = "站点鉴权失效，Cookie 可能已过期"
				}
				if c.sentinel != nil {
					c.sentinel.RecordFailure(ctx, domainKey, errMsg, authFailed)
				}
				mu.Lock()
				report.CheckedSites++
				report.FailedSites++
				failedNames = append(failedNames, label)
				report.Details = append(report.Details, SiteMessageSiteResult{
					Domain:     domainKey,
					SiteName:   label,
					AuthFailed: authFailed,
					Error:      errMsg,
				})
				mu.Unlock()
				return
			}

			if c.sentinel != nil {
				c.sentinel.RecordSuccess(domainKey)
			}

			if fetchRes != nil && fetchRes.Unsupported {
				mu.Lock()
				report.SkippedSites++
				report.Details = append(report.Details, SiteMessageSiteResult{
					Domain:        domainKey,
					SiteName:      label,
					SkippedReason: firstNonEmptyStr(fetchRes.SkipReason, "站点不支持站内信巡检"),
				})
				mu.Unlock()
				return
			}

			msgs := fetchRes.Messages
			// 在锁内快照该站点去重基线，判定待推清单与静默归档基线
			mu.Lock()
			domState := state.Domains[domainKey]
			if domState == nil {
				domState = &SiteDomainMessageState{
					Seen: make(map[string]int64),
				}
				state.Domains[domainKey] = domState
			}
			if domState.Seen == nil {
				domState.Seen = make(map[string]int64)
			}
			toNotify, baselined := selectMessagesToNotify(domState, msgs, now)
			nowUnix := now.Unix()
			for _, m := range msgs {
				domState.Seen[m.Fingerprint()] = nowUnix
			}
			domState.Initialized = true
			domState.LastCheckedAt = nowUnix
			trimSiteMessageSeen(domState.Seen, maxSiteMessageSeenPerDomain)
			stateDirty = true
			mu.Unlock()

			// 仅对确认需要推送的新消息拉取详情正文（受限于 maxSiteMessageDetailFetchPerSite，绝不碰静默基线老信）
			for i := range toNotify {
				if i >= maxSiteMessageDetailFetchPerSite {
					break
				}
				if strings.TrimSpace(toNotify[i].Content) != "" {
					continue
				}
				dCtx, cancel := context.WithTimeout(ctx, indexer.SiteRequestTimeout(site))
				content, derr := c.userdata.FetchMessageDetail(dCtx, cli, site, toNotify[i])
				cancel()
				if derr == nil && strings.TrimSpace(content) != "" {
					toNotify[i].Content = content
				}
			}

			mu.Lock()
			report.CheckedSites++
			report.BaselinedCount += baselined
			if len(toNotify) > 0 {
				report.NotifiedSites++
				report.NewMessages += len(toNotify)
			}
			report.Details = append(report.Details, SiteMessageSiteResult{
				Domain:         domainKey,
				SiteName:       label,
				TotalUnread:    fetchRes.TotalUnread,
				NewCount:       len(toNotify),
				BaselinedCount: baselined,
				NewMessages:    toNotify,
			})
			mu.Unlock()

			if len(toNotify) > 0 && c.events != nil {
				c.events.Publish(ctx, domain.EventSiteMessageReceived, SiteMessageEventPayload{
					Domain:      domainKey,
					SiteName:    label,
					InboxURL:    fetchRes.InboxURL,
					TotalUnread: fetchRes.TotalUnread,
					Messages:    toNotify,
				})
			}
		}(st, dom, siteLabel)
	}

	wg.Wait()

	if stateDirty && c.msgStateStore != nil {
		if serr := c.msgStateStore.SaveSiteMessageState(ctx, state); serr != nil && c.logger != nil {
			c.logger.WarnContext(ctx, "保存站点站内信去重基线失败", "error", serr.Error())
		}
	}

	sort.Slice(report.Details, func(i, j int) bool {
		return report.Details[i].Domain < report.Details[j].Domain
	})
	sort.Strings(failedNames)

	if c.logger != nil && (report.CheckedSites > 0 || report.FailedSites > 0 || report.SkippedSites > 0) {
		attrs := []any{
			"checked", report.CheckedSites,
			"new_messages", report.NewMessages,
			"notified_sites", report.NotifiedSites,
			"baselined", report.BaselinedCount,
			"failed", report.FailedSites,
			"skipped", report.SkippedSites,
			"span_ms", time.Since(startAt).Milliseconds(),
		}
		if len(failedNames) > 0 {
			attrs = append(attrs, "failed_sites", failedNames)
		}
		summary := fmt.Sprintf("站点站内信巡检完成：巡检 %d 站，新消息 %d 条（%d 站）", report.CheckedSites, report.NewMessages, report.NotifiedSites)
		if report.BaselinedCount > 0 {
			summary += fmt.Sprintf("，首次建基线静默归档 %d 条历史未读", report.BaselinedCount)
		}
		if report.FailedSites > 0 {
			summary += fmt.Sprintf("，失败 %d 站[%s]", report.FailedSites, strings.Join(failedNames, ","))
		}
		switch {
		case report.FailedSites > 0:
			c.logger.WarnContext(ctx, summary, attrs...)
		case report.NewMessages > 0 || report.BaselinedCount > 0:
			c.logger.InfoContext(ctx, summary, attrs...)
		default:
			c.logger.DebugContext(ctx, summary, attrs...)
		}
	}

	return report, nil
}

// selectMessagesToNotify 基于站点去重状态挑选本次应推送的新站内信，并执行首轮冷启动防炸屏保护：
// - 已初始化站点：凡是不在 Seen 中的未读全部推送；
// - 未初始化站点（首次巡检）：
//   1. 若未读总量 <= maxSiteMessageBaselineNotify（3 条）且全为近期或无时间戳，则直接推送（不漏新号刚到的信）；
//   2. 若存在大量历史积压（> 3 条），仅推送发信时间明确在 24 小时内的最新 3 条，其余全部静默记入基线防轰炸。
func selectMessagesToNotify(st *SiteDomainMessageState, unread []indexer.SiteMessage, now time.Time) (toNotify []indexer.SiteMessage, baselined int) {
	if len(unread) == 0 {
		return nil, 0
	}
	var unseen []indexer.SiteMessage
	for _, m := range unread {
		if _, exists := st.Seen[m.Fingerprint()]; !exists {
			unseen = append(unseen, m)
		}
	}
	if len(unseen) == 0 {
		return nil, 0
	}
	if st.Initialized {
		return unseen, 0
	}

	// 首次初始化：若未读数 <= 3 条，过滤掉明确早于 24 小时的陈旧消息后推送
	if len(unseen) <= maxSiteMessageBaselineNotify {
		for _, m := range unseen {
			if !m.SentAt.IsZero() && now.Sub(m.SentAt) > baselineRecentWindow {
				baselined++
				continue
			}
			toNotify = append(toNotify, m)
		}
		return toNotify, baselined
	}

	// 首次初始化且存在大量历史积压（> 3 条）：仅推送明确在 24 小时内的最新 3 条，其余静默归档基线
	for _, m := range unseen {
		if !m.SentAt.IsZero() && now.Sub(m.SentAt) <= baselineRecentWindow && len(toNotify) < maxSiteMessageBaselineNotify {
			toNotify = append(toNotify, m)
			continue
		}
		baselined++
	}
	return toNotify, baselined
}

func trimSiteMessageSeen(seen map[string]int64, limit int) {
	if limit <= 0 || len(seen) <= limit {
		return
	}
	type pair struct {
		fp string
		ts int64
	}
	items := make([]pair, 0, len(seen))
	for fp, ts := range seen {
		items = append(items, pair{fp: fp, ts: ts})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].ts == items[j].ts {
			return items[i].fp < items[j].fp
		}
		return items[i].ts < items[j].ts
	})
	drop := len(items) - limit
	for i := 0; i < drop; i++ {
		delete(seen, items[i].fp)
	}
}
