package mediaproxy

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

type linkCacheEntry struct {
	link      domain.CloudDirectLink
	refreshAt time.Time
}

const defaultSingleflightTimeout = 30 * time.Second

type resolveFlight struct {
	key       string
	clearGen  uint64
	done      chan struct{}
	cancel    context.CancelFunc
	waiters   int
	coalesced bool
	finished  bool
	link      *domain.CloudDirectLink
	err       error
}

// LinkCache 实现 UA/IP 亲和直链缓存、按 URL t=/x-oss-expires 提前 120s 续期与 singleflight 并发 Range 折叠。
type LinkCache struct {
	resolver       domain.CloudLinkResolver
	ipBucketMode   IPBucketMode
	trustedProxies []*net.IPNet
	refreshAhead   time.Duration
	fallbackTTL    time.Duration
	metrics        *metricsCollector

	mu          sync.RWMutex
	entries     map[string]linkCacheEntry
	flightMu    sync.Mutex
	flights     map[string]*resolveFlight
	bgRefreshSF singleflight.Group

	clearGen  atomic.Uint64
	hits      atomic.Int64
	misses    atomic.Int64
	evictions atomic.Int64
}

func NewLinkCache(
	resolver domain.CloudLinkResolver,
	mode IPBucketMode,
	trusted []*net.IPNet,
	refreshAhead, fallbackTTL time.Duration,
	metrics *metricsCollector,
) *LinkCache {
	if mode == "" {
		mode = IPBucketServerEgress
	}
	if refreshAhead <= 0 {
		refreshAhead = 120 * time.Second
	}
	if fallbackTTL <= 0 {
		fallbackTTL = 10 * time.Minute
	}
	return &LinkCache{
		resolver:       resolver,
		ipBucketMode:   mode,
		trustedProxies: trusted,
		refreshAhead:   refreshAhead,
		fallbackTTL:    fallbackTTL,
		metrics:        metrics,
		entries:        make(map[string]linkCacheEntry),
		flights:        make(map[string]*resolveFlight),
	}
}

// ResolveIPBucket 根据 ip_bucket_mode 提取缓存分桶 IP：
// - server_egress（默认）返回固定 "egress"，同宿主机统一出口全设备共享；
// - client_ip 按 trusted_proxies 安全提取客户端真实 IP。
func (c *LinkCache) ResolveIPBucket(r *http.Request) string {
	if c.ipBucketMode != IPBucketClientIP || r == nil {
		return "egress"
	}
	return ExtractClientIP(r, c.trustedProxies)
}

// ExtractClientIP 仅在直连 Peer 位于 trusted_proxies 内时才信任 X-Forwarded-For / X-Real-IP。
func ExtractClientIP(r *http.Request, trusted []*net.IPNet) string {
	remoteHost := r.RemoteAddr
	if h, _, err := net.SplitHostPort(remoteHost); err == nil {
		remoteHost = h
	}
	peerIP := net.ParseIP(strings.TrimSpace(remoteHost))
	if peerIP != nil && isTrustedIP(peerIP, trusted) {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			// 从右向左跳过受信任代理，取第一个不可信的真实客户端 IP
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				cand := strings.TrimSpace(parts[i])
				if ip := net.ParseIP(cand); ip != nil && !isTrustedIP(ip, trusted) {
					return ip.String()
				}
			}
			if first := strings.TrimSpace(parts[0]); first != "" {
				return first
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			if ip := net.ParseIP(xri); ip != nil {
				return ip.String()
			}
		}
	}
	return remoteHost
}

func isTrustedIP(ip net.IP, nets []*net.IPNet) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func (c *LinkCache) multiPlaybackActive() bool {
	if c == nil || c.resolver == nil {
		return false
	}
	if mp, ok := c.resolver.(interface{ MultiPlaybackEnabled() bool }); ok {
		return mp.MultiPlaybackEnabled()
	}
	return false
}

// ResolvePlaybackClientIP 提取用于多端播放身份隔离的客户端 IP（在 trusted_proxies 与常见本机/私网反代下优先读 X-Forwarded-For / X-Real-IP）。
func (c *LinkCache) ResolvePlaybackClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if c.ipBucketMode == IPBucketClientIP {
		return ExtractClientIP(r, c.trustedProxies)
	}
	remoteHost := r.RemoteAddr
	if h, _, err := net.SplitHostPort(remoteHost); err == nil {
		remoteHost = h
	}
	peerIP := net.ParseIP(strings.TrimSpace(remoteHost))
	trustHeaders := peerIP != nil && (isTrustedIP(peerIP, c.trustedProxies) || peerIP.IsLoopback() || peerIP.IsPrivate())
	if trustHeaders {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				cand := strings.TrimSpace(parts[i])
				if ip := net.ParseIP(cand); ip != nil && !isTrustedIP(ip, c.trustedProxies) && !ip.IsLoopback() && !ip.IsPrivate() {
					return ip.String()
				}
			}
			if first := strings.TrimSpace(parts[0]); first != "" {
				return first
			}
		}
		if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
			if ip := net.ParseIP(xri); ip != nil {
				return ip.String()
			}
		}
	}
	return remoteHost
}

// ExtractEmbyDeviceID 从 Query 或 Emby Authorization 头中提取播放端 DeviceId，用于区分同出口 IP 下的多台局域网设备。
func ExtractEmbyDeviceID(r *http.Request) string {
	if r == nil {
		return ""
	}
	q := r.URL.Query()
	for _, k := range []string{"DeviceId", "device_id", "X-Emby-Device-Id"} {
		if v := strings.TrimSpace(queryGetFold(q, k)); v != "" {
			return v
		}
	}
	if v := strings.TrimSpace(r.Header.Get("X-Emby-Device-Id")); v != "" {
		return v
	}
	for _, hdr := range []string{r.Header.Get("X-Emby-Authorization"), r.Header.Get("Authorization")} {
		lower := strings.ToLower(hdr)
		idx := strings.Index(lower, "deviceid=")
		if idx < 0 {
			continue
		}
		rest := strings.TrimSpace(hdr[idx+len("deviceid="):])
		if strings.HasPrefix(rest, `"`) {
			rest = rest[1:]
			if end := strings.IndexByte(rest, '"'); end >= 0 {
				return strings.TrimSpace(rest[:end])
			}
		} else if end := strings.IndexAny(rest, ", "); end >= 0 {
			return strings.TrimSpace(rest[:end])
		} else if rest != "" {
			return rest
		}
	}
	return ""
}

func (c *LinkCache) cacheKey(req domain.CloudLinkRequest, ipBucket string) string {
	target := req.PickCode
	if target == "" && req.ShareCode != "" {
		target = "share:" + req.ShareCode + ":" + req.RemoteFileID
	}
	if target == "" && req.RemoteFileID != "" {
		target = "file:" + req.RemoteFileID
	}
	if target == "" {
		target = "path:" + req.CloudPath
	}
	ua := normalizeUA(req.UserAgent)
	bucket := ipBucket
	// 开启多端独立直链时，仅对 115 按真实客户端 IP + DeviceId 分桶，避免异端误命中同一条缓存直链；
	// 预热请求若携带了触发设备的 ClientIP / DeviceID，同样写入该设备桶以保证详情页/片尾预热可被后续播放命中。
	isU115 := req.StorageSlug == "" || strings.EqualFold(req.StorageSlug, "u115") || strings.EqualFold(req.StorageSlug, "115")
	if c.multiPlaybackActive() && isU115 {
		clientIP := strings.TrimSpace(req.ClientIP)
		dev := strings.TrimSpace(req.DeviceID)
		if !req.IsPrewarm || clientIP != "" || dev != "" {
			clientID := clientIP
			if clientID == "" {
				clientID = bucket
			}
			if dev != "" {
				clientID = clientID + "|dev:" + dev
			}
			bucket = clientID
		}
	}
	return req.StorageSlug + "|" + target + "|" + ua + "|" + bucket
}

func normalizeUA(ua string) string {
	ua = strings.TrimSpace(ua)
	if ua == "" {
		return "default"
	}
	return ua
}

// GetOrResolve 极速命中缓存或 via singleflight 折叠并发 Range 风暴获取直链（提前 120s 续期）。
func (c *LinkCache) GetOrResolve(ctx context.Context, req domain.CloudLinkRequest, ipBucket string) (*domain.CloudDirectLink, bool, error) {
	key := c.cacheKey(req, ipBucket)
	now := time.Now()

	if !req.ForceRefresh {
		if hit, needBgRefresh, ok := c.lookup(key, now); ok {
			c.hits.Add(1)
			if c.metrics != nil {
				c.metrics.cacheHits.Add(1)
			}
			// 进入提前 120s 续期窗口：立刻先返回当前仍有效的缓存（0 延迟），后台走 singleflight 折叠静默续期！
			if needBgRefresh && c.resolver != nil {
				gen := c.clearGen.Load()
				go func(rCopy domain.CloudLinkRequest, expectedGen uint64) {
					_, _, _ = c.bgRefreshSF.Do(key, func() (any, error) {
						if c.clearGen.Load() != expectedGen {
							return nil, nil
						}
						if _, stillNeed, ok := c.lookup(key, time.Now()); !ok || !stillNeed {
							return nil, nil
						}
						rCopy.ForceRefresh = true
						rCopy.Priority = domain.QoSP0Realtime
						bgCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
						defer cancel()
						return c.fetchAndStore(bgCtx, key, rCopy, expectedGen, true)
					})
				}(req, gen)
			}
			return hit, true, nil
		}
	}

	if c.resolver == nil {
		return nil, false, ErrInvalidUpstreamURL
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	c.misses.Add(1)
	if c.metrics != nil {
		c.metrics.cacheMisses.Add(1)
	}

	c.flightMu.Lock()
	if c.flights == nil {
		c.flights = make(map[string]*resolveFlight)
	}
	curGen := c.clearGen.Load()
	fl, exists := c.flights[key]
	if !exists || fl.clearGen != curGen {
		timeout := defaultSingleflightTimeout
		if dl, ok := ctx.Deadline(); ok {
			if rem := time.Until(dl); rem > timeout {
				timeout = rem
			}
		}
		flightCtx, flightCancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
		fl = &resolveFlight{
			key:      key,
			clearGen: curGen,
			done:     make(chan struct{}),
			cancel:   flightCancel,
			waiters:  1,
		}
		c.flights[key] = fl
		c.flightMu.Unlock()

		go c.runResolveFlight(flightCtx, fl, req)
	} else {
		fl.waiters++
		fl.coalesced = true
		c.flightMu.Unlock()
		if c.metrics != nil {
			c.metrics.singleflightCoalesce.Add(1)
		}
	}

	select {
	case <-fl.done:
		if fl.err != nil {
			return nil, false, fl.err
		}
		if fl.link == nil {
			return nil, false, ErrInvalidUpstreamURL
		}
		c.flightMu.Lock()
		coalesced := fl.coalesced
		c.flightMu.Unlock()
		link := *fl.link
		return &link, coalesced, nil
	case <-ctx.Done():
		c.flightMu.Lock()
		fl.waiters--
		shouldCancel := !fl.finished && fl.waiters == 0
		if shouldCancel && c.flights[fl.key] == fl {
			delete(c.flights, fl.key)
		}
		c.flightMu.Unlock()
		if shouldCancel {
			fl.cancel()
		}
		return nil, false, ctx.Err()
	}
}

func (c *LinkCache) runResolveFlight(flightCtx context.Context, fl *resolveFlight, req domain.CloudLinkRequest) {
	var (
		link *domain.CloudDirectLink
		err  error
	)
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("mediaproxy resolve panic: %v", r)
		}
		fl.cancel()

		c.flightMu.Lock()
		fl.link = link
		fl.err = err
		fl.finished = true
		if c.flights[fl.key] == fl {
			delete(c.flights, fl.key)
		}
		close(fl.done)
		c.flightMu.Unlock()
	}()

	if !req.ForceRefresh {
		if hit, _, ok := c.lookup(fl.key, time.Now()); ok {
			link = hit
			return
		}
	}
	if err = flightCtx.Err(); err != nil {
		return
	}
	// HUNT2-08：开启 checkGen=true，确保 Clear() 之前发起的前台解析在代数变更后仅返回当次调用方而不复活旧直链
	link, err = c.fetchAndStore(flightCtx, fl.key, req, fl.clearGen, true)
}

func (c *LinkCache) lookup(key string, now time.Time) (*domain.CloudDirectLink, bool, bool) {
	c.mu.RLock()
	ent, ok := c.entries[key]
	c.mu.RUnlock()
	if !ok {
		return nil, false, false
	}
	if !ent.link.ExpiresAt.IsZero() && now.After(ent.link.ExpiresAt) {
		return nil, false, false
	}
	needRefresh := !ent.refreshAt.IsZero() && now.After(ent.refreshAt)
	cp := ent.link
	cp.FromCache = true
	return &cp, needRefresh, true
}

const maxLinkCacheEntries = 4096

func (c *LinkCache) fetchAndStore(ctx context.Context, key string, req domain.CloudLinkRequest, expectedGen uint64, checkGen bool) (*domain.CloudDirectLink, error) {
	link, err := c.resolver.ResolveDirectLink(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now()
	exp := link.ExpiresAt
	if exp.IsZero() {
		exp = extractDirectLinkExpiry(link.URL, now, c.fallbackTTL)
		link.ExpiresAt = exp
	}
	refreshAt := exp.Add(-c.refreshAhead)
	if refreshAt.Before(now) {
		refreshAt = now.Add(15 * time.Second)
	}
	c.mu.Lock()
	if checkGen && c.clearGen.Load() != expectedGen {
		c.mu.Unlock()
		return link, nil
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= maxLinkCacheEntries {
		for k, v := range c.entries {
			if !v.link.ExpiresAt.IsZero() && now.After(v.link.ExpiresAt) {
				delete(c.entries, k)
				c.evictions.Add(1)
			}
		}
		for len(c.entries) >= maxLinkCacheEntries {
			var oldestKey string
			var oldestExp time.Time
			first := true
			for k, v := range c.entries {
				if first || v.link.ExpiresAt.Before(oldestExp) {
					oldestKey = k
					oldestExp = v.link.ExpiresAt
					first = false
				}
			}
			if oldestKey == "" {
				break
			}
			delete(c.entries, oldestKey)
			c.evictions.Add(1)
		}
	}
	c.entries[key] = linkCacheEntry{
		link:      *link,
		refreshAt: refreshAt,
	}
	c.mu.Unlock()
	return link, nil
}

// CleanUp 主动清扫所有已过期的云盘直链条目，释放堆内存。
func (c *LinkCache) CleanUp() {
	if c == nil {
		return
	}
	now := time.Now()
	c.mu.Lock()
	for k, v := range c.entries {
		if !v.link.ExpiresAt.IsZero() && now.After(v.link.ExpiresAt) {
			delete(c.entries, k)
			c.evictions.Add(1)
		}
	}
	c.mu.Unlock()
}

// Clear 清空全部直链缓存条目并返回清除数量（按固定锁序 flightMu -> mu 同步解绑在途 singleflight 映射并递增代际号，
// 既阻止在途旧请求写回复活旧项，又防止 Clear 后的新请求折叠复用到 Clear 前的旧在途 flight）。
func (c *LinkCache) Clear() int {
	if c == nil {
		return 0
	}
	c.flightMu.Lock()
	c.mu.Lock()
	c.clearGen.Add(1)
	n := len(c.entries)
	clear(c.entries)
	clear(c.flights)
	c.mu.Unlock()
	c.flightMu.Unlock()
	return n
}

// AsBucket 将直链缓存适配为统一观测注册表的 Bucket（纯 RLock 只读统计，不持写锁争抢 302 播放热路径）。
func (c *LinkCache) AsBucket(name, label string) cache.Bucket {
	return &cache.FuncBucket{
		BucketName:  name,
		BucketLabel: label,
		StatsFn: func() cache.BucketStats {
			if c == nil {
				return cache.NewMemoryBucketStats(name, label, 0, maxLinkCacheEntries, 0, 0, 0)
			}
			now := time.Now()
			sz := 0
			c.mu.RLock()
			for _, v := range c.entries {
				if v.link.ExpiresAt.IsZero() || !now.After(v.link.ExpiresAt) {
					sz++
				}
			}
			c.mu.RUnlock()
			return cache.NewMemoryBucketStats(name, label, sz, maxLinkCacheEntries, c.hits.Load(), c.misses.Load(), c.evictions.Load())
		},
		CleanUpFn: c.CleanUp,
		ClearFn:   c.Clear,
	}
}

func extractDirectLinkExpiry(rawURL string, now time.Time, fallback time.Duration) time.Time {
	u, err := url.Parse(rawURL)
	if err == nil {
		q := u.Query()
		for _, k := range []string{"t", "x-oss-expires", "X-OSS-Expires", "Expires"} {
			v := strings.TrimSpace(q.Get(k))
			if v == "" {
				continue
			}
			var ts int64
			for i := 0; i < len(v); i++ {
				if v[i] < '0' || v[i] > '9' {
					ts = 0
					break
				}
				ts = ts*10 + int64(v[i]-'0')
			}
			if ts > 1577836800 && ts < 4102444800 {
				return time.Unix(ts, 0)
			}
		}
	}
	return now.Add(fallback)
}

// ============================
// 归一化边缘缓存键 & LRU 内存缓存（ImageCache / SubtitleCache）
// ============================

var dynamicQueryStripKeys = map[string]bool{
	"api_key":               true,
	"apikey":                true,
	"playsessionid":         true,
	"starttimeticks":        true,
	"x-playback-session-id": true,
	"tag":                   true,
	"x-emby-token":          true,
}

// NormalizedCacheKey 剥离动态鉴权与会话参数并归一化排序剩余参数，保证图片与字幕高缓存命中率。
func NormalizedCacheKey(u *url.URL) string {
	if u == nil {
		return ""
	}
	p := u.Path
	if len(p) >= 5 && strings.EqualFold(p[:5], "/emby") && (len(p) == 5 || p[5] == '/') {
		p = p[5:]
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	p = strings.ToLower(p)
	q := u.Query()
	keys := make([]string, 0, len(q))
	for k := range q {
		if dynamicQueryStripKeys[strings.ToLower(k)] {
			continue
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		return p
	}
	var sb strings.Builder
	sb.WriteString(p)
	sb.WriteByte('?')
	for i, k := range keys {
		if i > 0 {
			sb.WriteByte('&')
		}
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		sb.WriteString(strings.ToLower(k))
		sb.WriteByte('=')
		sb.WriteString(strings.Join(vals, ","))
	}
	return sb.String()
}

type edgeCacheValue struct {
	body        []byte
	contentType string
	etag        string
}

// EdgeCache 基于 L1 cache.WeightedCache（otter/v2 W-TinyLFU + 按字节权重淘汰 + 自动过期清扫），
// 支撑 Neo-Warp 的 ImageCache 与 SubtitleCache。
type EdgeCache struct {
	maxBytes int64
	ttl      time.Duration
	inner    *cache.WeightedCache[string, *edgeCacheValue]
}

func edgeEntryWeight(key string, bodyLen int, contentType, etag string) int64 {
	return int64(len(key)) + int64(bodyLen) + int64(len(contentType)) + int64(len(etag)) + 64
}

func NewEdgeCache(maxBytes int64, ttl time.Duration) *EdgeCache {
	if maxBytes <= 0 {
		maxBytes = 32 * 1024 * 1024
	}
	if ttl <= 0 {
		ttl = 2 * time.Hour
	}
	inner := cache.NewWeightedCache[string, *edgeCacheValue](maxBytes, func(k string, v *edgeCacheValue) uint32 {
		if v == nil {
			return 1
		}
		return cache.ClampWeight(edgeEntryWeight(k, len(v.body), v.contentType, v.etag))
	})
	return &EdgeCache{
		maxBytes: inner.MaxBytes(),
		ttl:      ttl,
		inner:    inner,
	}
}

func (c *EdgeCache) Get(key string) (body []byte, contentType, etag string, ok bool) {
	if c == nil || c.inner == nil {
		return nil, "", "", false
	}
	val, exists := c.inner.Get(key)
	if !exists || val == nil {
		return nil, "", "", false
	}
	cp := make([]byte, len(val.body))
	copy(cp, val.body)
	return cp, val.contentType, val.etag, true
}

func (c *EdgeCache) Set(key string, body []byte, contentType, etag string) {
	if c == nil || c.inner == nil {
		return
	}
	if len(body) == 0 || edgeEntryWeight(key, len(body), contentType, etag) > c.maxBytes/4 {
		return
	}
	cp := make([]byte, len(body))
	copy(cp, body)
	c.inner.Set(key, &edgeCacheValue{
		body:        cp,
		contentType: contentType,
		etag:        etag,
	}, c.ttl)
}

// CleanUp 立即触发挂起淘汰与过期项清扫。
func (c *EdgeCache) CleanUp() {
	if c != nil && c.inner != nil {
		c.inner.CleanUp()
	}
}

// Clear 清空边缘缓存并返回清除前的估算条目数。
func (c *EdgeCache) Clear() int {
	if c == nil || c.inner == nil {
		return 0
	}
	return c.inner.Clear()
}

// Close 停止底层 otter/v2 过期清理协程。
func (c *EdgeCache) Close() {
	if c != nil && c.inner != nil {
		c.inner.Close()
	}
}

// AsBucket 将边缘缓存适配为统一观测注册表的加权 Bucket。
func (c *EdgeCache) AsBucket(name, label string) cache.Bucket {
	if c == nil || c.inner == nil {
		return nil
	}
	return c.inner.AsBucket(name, label)
}
