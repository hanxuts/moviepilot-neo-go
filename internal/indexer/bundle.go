// Package indexer 实现 MoviePilot-Neo-Go 全量站点索引器、脱离闭源 .so 的站点认证体系、
// 通用 CSS+模板爬虫、14 专站 API 适配器、RSS/Atom 流式解析、24 套站点用户数据解析器、
// CookieCloud AES-CBC 同步、SiteHealthSentinel 熔断、外置 FlareSolverr 网关及 SSE 聚合搜索。
package indexer

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/publicsuffix"
)

//go:embed assets/sites.bundle.enc
var embeddedSitesBundleEnc []byte

const (
	encMagic     = "MPNS"
	encVersion   = 1
	encDomainTag = "moviepilot-neo-go:sites-bundle:v1"
)

// AuthParamSpec 描述可认证站点的单个表单参数定义（完全兼容 GET /api/v1/site/auth）。
type AuthParamSpec struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Placeholder string `json:"placeholder,omitempty"`
	Convert     string `json:"convert,omitempty"`
	Tooltip     string `json:"tooltip,omitempty"`
}

// AuthSiteSpec 描述可认证站点的公开定义与纯 Go 校验协议规则。
type AuthSiteSpec struct {
	Name         string                   `json:"name"`
	Icon         string                   `json:"icon,omitempty"`
	Domain       string                   `json:"domain,omitempty"`
	BaseURL      string                   `json:"base_url,omitempty"`
	FallbackURLs []string                 `json:"fallback_urls,omitempty"`
	Protocol     string                   `json:"protocol,omitempty"`
	Endpoint     string                   `json:"endpoint,omitempty"`
	Params       map[string]AuthParamSpec `json:"params"`
}

// SiteDefinition 描述单个站点的完整声明式索引定义。
type SiteDefinition struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Domain       string          `json:"domain"`
	URL          string          `json:"url"`
	Public       bool            `json:"public"`
	Parser       string          `json:"parser,omitempty"`
	Schema       string          `json:"schema,omitempty"`
	Language     string          `json:"language,omitempty"`
	Encoding     string          `json:"encoding,omitempty"`
	Template     string          `json:"template,omitempty"`
	APIURL       string          `json:"api_url,omitempty"`
	RSSSearchURL string          `json:"rss_search_url,omitempty"`
	AliasOf      string          `json:"alias_of,omitempty"`
	ResultNum    int             `json:"result_num,omitempty"`
	Search       *SearchConfig   `json:"search,omitempty"`
	Batch        *BatchConfig    `json:"batch,omitempty"`
	Browse       *BrowseConfig   `json:"browse,omitempty"`
	Category     *CategoryConfig `json:"category,omitempty"`
	Torrents     *TorrentsConfig `json:"torrents,omitempty"`
	Subtitles    any             `json:"subtitles,omitempty"`
	Extra        map[string]any  `json:"extra,omitempty"`
}

// SearchPath 描述站点搜索路径与请求方法。
type SearchPath struct {
	Path   string `json:"path"`
	Method string `json:"method,omitempty"`
	Type   string `json:"type,omitempty"`
}

// BatchConfig 描述批量搜索关键字分隔符与空格替换策略。
type BatchConfig struct {
	Delimiter    string `json:"delimiter,omitempty"`
	SpaceReplace string `json:"space_replace,omitempty"`
}

// SearchConfig 描述声明式站点搜索 URL 与查询参数模板。
type SearchConfig struct {
	Paths      []SearchPath   `json:"paths,omitempty"`
	Params     map[string]any `json:"params,omitempty"`
	Batch      *BatchConfig   `json:"batch,omitempty"`
	IMDBFormat string         `json:"imdbid_format,omitempty"`
}

// BrowseConfig 描述无关键字浏览模式配置。
type BrowseConfig struct {
	Path   string                 `json:"path,omitempty"`
	Start  int                    `json:"start,omitempty"`
	List   *ListSelectorConfig    `json:"list,omitempty"`
	Fields map[string]FieldConfig `json:"fields,omitempty"`
}

// CategoryEntry 描述站点单个分类 ID 映射。
type CategoryEntry struct {
	ID   any    `json:"id"`
	Cat  string `json:"cat,omitempty"`
	Desc string `json:"desc,omitempty"`
}

// CategoryConfig 描述电影/剧集分类配置。
type CategoryConfig struct {
	Field     string          `json:"field,omitempty"`
	Delimiter string          `json:"delimiter,omitempty"`
	Movie     []CategoryEntry `json:"movie,omitempty"`
	TV        []CategoryEntry `json:"tv,omitempty"`
}

// ListSelectorConfig 描述种子列表行 CSS 选择器。
type ListSelectorConfig struct {
	Selector string `json:"selector,omitempty"`
}

// FieldFilterConfig 描述提取后的文本过滤器管道步骤。
type FieldFilterConfig struct {
	Name string `json:"name"`
	Args any    `json:"args,omitempty"`
}

// FieldConfig 描述单个种子字段的 CSS 选择器、属性、模板或促销 case 映射。
type FieldConfig struct {
	Selector  string              `json:"selector,omitempty"`
	Selectors string              `json:"selectors,omitempty"`
	Attribute string              `json:"attribute,omitempty"`
	Text      string              `json:"text,omitempty"`
	Optional  bool                `json:"optional,omitempty"`
	Default   any                 `json:"default,omitempty"`
	Remove    string              `json:"remove,omitempty"`
	Filters   []FieldFilterConfig `json:"filters,omitempty"`
	Case      map[string]any      `json:"case,omitempty"`
}

// TorrentsConfig 描述列表选择器与字段映射。
type TorrentsConfig struct {
	List   ListSelectorConfig     `json:"list"`
	Fields map[string]FieldConfig `json:"fields"`
}

// SiteTemplate 描述通用站点解析模板（NexusPhp / Unit3d / Gazelle / PublicRSS）。
type SiteTemplate struct {
	Encoding string          `json:"encoding,omitempty"`
	Language string          `json:"language,omitempty"`
	RSSMode  bool            `json:"rss_mode,omitempty"`
	Search   *SearchConfig   `json:"search,omitempty"`
	Category *CategoryConfig `json:"category,omitempty"`
	Torrents *TorrentsConfig `json:"torrents,omitempty"`
}

// SitesBundle 表示内嵌脱敏站点资产的顶层结构。
type SitesBundle struct {
	SchemaVersion          int                        `json:"schema_version"`
	BundleVersion          string                     `json:"bundle_version"`
	UpstreamAuthVersion    string                     `json:"upstream_auth_version"`
	UpstreamIndexerVersion string                     `json:"upstream_indexer_version"`
	GeneratedAt            string                     `json:"generated_at"`
	Templates              map[string]SiteTemplate    `json:"templates"`
	AuthSites              map[string]AuthSiteSpec    `json:"auth_sites"`
	Sites                  map[string]*SiteDefinition `json:"sites"`
	RSSLinkConf            map[string]map[string]any  `json:"rss_link_conf,omitempty"`
	APIKeyRSSTemplates     map[string]string          `json:"apikey_rss_templates,omitempty"`
	SpecialSiteTests       map[string]string          `json:"special_site_tests,omitempty"`
}

// HotOverlayConfig 对应 <CONFIG_DIR>/sites/neo.sites.json 热更文件格式。
type HotOverlayConfig struct {
	Version            string                     `json:"version"`
	Supplements        map[string]*SiteDefinition `json:"supplements,omitempty"`
	Overrides          map[string]*SiteDefinition `json:"overrides,omitempty"`
	RSSLinkConf        map[string]map[string]any  `json:"rss_link_conf,omitempty"`
	APIKeyRSSTemplates map[string]string          `json:"apikey_rss_templates,omitempty"`
	SpecialSiteTests   map[string]string          `json:"special_site_tests,omitempty"`
}

// HotManifest 对应 <CONFIG_DIR>/sites/manifest.json 校验清单。
type HotManifest struct {
	Version string            `json:"version"`
	Files   map[string]string `json:"files"`
}

// RuntimeSiteConfig 表示数据库中已激活站点的运行期配置（绝不写回共享模板）。
type RuntimeSiteConfig struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	Domain        string `json:"domain"`
	URL           string `json:"url"`
	Pri           int    `json:"pri"`
	RSS           string `json:"rss,omitempty"`
	Cookie        string `json:"-"` // 禁止日志/JSON 序列化泄漏
	UA            string `json:"ua,omitempty"`
	APIKey        string `json:"-"` // 禁止日志/JSON 序列化泄漏
	Token         string `json:"-"` // 禁止日志/JSON 序列化泄漏
	Passkey       string `json:"-"` // 禁止日志/JSON 序列化泄漏
	Proxy         bool   `json:"proxy"`
	ProxyURL      string `json:"-"`
	Filter        string `json:"filter,omitempty"`
	Render        bool   `json:"render"`
	Public        bool   `json:"public"`
	LimitInterval int    `json:"limit_interval,omitempty"`
	LimitCount    int    `json:"limit_count,omitempty"`
	LimitSeconds  int    `json:"limit_seconds,omitempty"`
	Timeout       int    `json:"timeout,omitempty"`
	IsActive      bool   `json:"is_active"`
	Downloader    string `json:"downloader,omitempty"`
}

// ResolvedSite 将站点声明式模板（深拷贝）与数据库运行期配置安全合并。
type ResolvedSite struct {
	Def     SiteDefinition
	Runtime RuntimeSiteConfig
}

const hotOverlayStatInterval = 2 * time.Second

type catalogLookupIndex struct {
	byDomain   map[string]SiteDefinition
	byURLHost  map[string][]string
	groupHosts map[string][]string
}

// BundleRegistry 管理内嵌站点包与 <CONFIG_DIR>/sites/neo.sites.json 校验热更新。
type BundleRegistry struct {
	mu            sync.RWMutex
	base          *SitesBundle
	configDir     string
	hotMtime      int64
	manifestTime  int64
	hotGen        uint64
	hot           *HotOverlayConfig
	lastStatNano  atomic.Int64
	resolvedCache map[string]SiteDefinition
	catalogIdx    *catalogLookupIndex
}

// DecodeEmbeddedBundle 解包并验证内置加密/混淆站点资产（MPNS 格式 + SHA-256 完整性校验）。
func DecodeEmbeddedBundle(raw []byte) (*SitesBundle, error) {
	// 最小头部: MAGIC(4) + VERSION(2) + FLAGS(2) + PLAIN_LEN(4) + SHA256(32) = 44 字节
	if len(raw) < 44 {
		return nil, errors.New("sites bundle 数据长度非法")
	}
	if string(raw[:4]) != encMagic {
		return nil, errors.New("sites bundle 魔数不匹配")
	}
	ver := binary.BigEndian.Uint16(raw[4:6])
	if ver != encVersion {
		return nil, fmt.Errorf("不支持的 sites bundle 版本: %d", ver)
	}
	plainLen := binary.BigEndian.Uint32(raw[8:12])
	expectedHash := raw[12:44]
	obfuscated := raw[44:]

	salt := expectedHash[:16]
	compressed := xorKeystream(obfuscated, salt)

	zr, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, fmt.Errorf("解压 sites bundle 失败: %w", err)
	}
	defer zr.Close()

	plainBytes, err := io.ReadAll(io.LimitReader(zr, int64(plainLen)+1024))
	if err != nil {
		return nil, fmt.Errorf("读取 sites bundle 内容失败: %w", err)
	}
	if uint32(len(plainBytes)) != plainLen {
		return nil, fmt.Errorf("sites bundle 长度校验失败: got=%d want=%d", len(plainBytes), plainLen)
	}
	actualHash := sha256.Sum256(plainBytes)
	if !bytes.Equal(actualHash[:], expectedHash) {
		return nil, errors.New("sites bundle SHA-256 完整性校验失败")
	}

	var bundle SitesBundle
	if err := json.Unmarshal(plainBytes, &bundle); err != nil {
		return nil, fmt.Errorf("解析 sites bundle JSON 失败: %w", err)
	}
	return &bundle, nil
}

func xorKeystream(data, salt []byte) []byte {
	out := make([]byte, len(data))
	var counter uint32
	pos := 0
	tagBytes := []byte(encDomainTag)
	buf := make([]byte, len(tagBytes)+len(salt)+4)
	copy(buf, tagBytes)
	copy(buf[len(tagBytes):], salt)

	for pos < len(data) {
		binary.BigEndian.PutUint32(buf[len(tagBytes)+len(salt):], counter)
		block := sha256.Sum256(buf)
		n := len(block)
		if rem := len(data) - pos; rem < n {
			n = rem
		}
		for i := 0; i < n; i++ {
			out[pos+i] = data[pos+i] ^ block[i]
		}
		pos += n
		counter++
	}
	return out
}

// NewBundleRegistry 使用内嵌站点资产初始化注册表，configDir 可选用于加载热更新 neo.sites.json。
func NewBundleRegistry(configDir string) (*BundleRegistry, error) {
	base, err := DecodeEmbeddedBundle(embeddedSitesBundleEnc)
	if err != nil {
		return nil, err
	}
	reg := &BundleRegistry{
		base:          base,
		configDir:     strings.TrimSpace(configDir),
		resolvedCache: make(map[string]SiteDefinition, 64),
	}
	reg.ReloadHotOverlay()
	return reg, nil
}

// NewBundleRegistryWithBundle 使用自定义 SitesBundle 构造注册表（适用于脱敏单测构造合成站点清单）。
func NewBundleRegistryWithBundle(base *SitesBundle) *BundleRegistry {
	if base == nil {
		base = &SitesBundle{}
	}
	return &BundleRegistry{
		base:          base,
		resolvedCache: make(map[string]SiteDefinition, 16),
	}
}

// NormalizeDomain 归一化 URL 或主机名为小写注册域名（去除首尾点号与 www. 前缀）。
func NormalizeDomain(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.Contains(s, "://") {
		s = strings.Trim(s, ".")
		if s == "" {
			return ""
		}
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Hostname() == "" {
		s = strings.ToLower(strings.Trim(strings.TrimSpace(raw), "."))
		s = strings.TrimPrefix(s, "www.")
		return strings.Trim(s, ".")
	}
	host := strings.ToLower(strings.Trim(u.Hostname(), "."))
	host = strings.TrimPrefix(host, "www.")
	return strings.Trim(host, ".")
}

// maybeReloadHotOverlay 节流版热更检测（每 2 秒最多 stat 一次），避免高频搜索/RSS 路径反复执行 os.Stat。
func (r *BundleRegistry) maybeReloadHotOverlay() {
	if r.configDir == "" {
		return
	}
	now := time.Now().UnixNano()
	last := r.lastStatNano.Load()
	if last > 0 && now-last < int64(hotOverlayStatInterval) {
		return
	}
	if !r.lastStatNano.CompareAndSwap(last, now) {
		return
	}
	r.ReloadHotOverlay()
}

// ReloadHotOverlay 检查并按 SHA-256 校验热加载 <CONFIG_DIR>/sites/neo.sites.json。
func (r *BundleRegistry) ReloadHotOverlay() {
	if r.configDir == "" {
		return
	}
	r.lastStatNano.Store(time.Now().UnixNano())
	sitesDir := filepath.Join(r.configDir, "sites")
	jsonPath := filepath.Join(sitesDir, "neo.sites.json")
	manifestPath := filepath.Join(sitesDir, "manifest.json")

	// 安全路径校验，防符号链接/穿越越界
	absBase, err := filepath.Abs(sitesDir)
	if err != nil {
		return
	}
	absJSON, err := filepath.Abs(jsonPath)
	if err != nil || !strings.HasPrefix(absJSON, absBase+string(os.PathSeparator)) {
		return
	}

	fi, err := os.Stat(jsonPath)
	if err != nil || fi.IsDir() {
		// 热更文件不存在且当前本就无热更覆盖时，直接读锁短路返回，避免每次搜索争用全局写锁
		r.mu.RLock()
		alreadyEmpty := r.hot == nil && r.hotMtime == 0
		r.mu.RUnlock()
		if alreadyEmpty {
			return
		}
		r.mu.Lock()
		r.hot = nil
		r.hotMtime = 0
		r.manifestTime = 0
		r.hotGen++
		r.resolvedCache = make(map[string]SiteDefinition, 64)
		r.catalogIdx = nil
		r.mu.Unlock()
		return
	}
	var mTime int64
	if mfi, merr := os.Stat(manifestPath); merr == nil && !mfi.IsDir() {
		mTime = mfi.ModTime().UnixNano()
	}

	r.mu.RLock()
	unchanged := r.hotMtime == fi.ModTime().UnixNano() && r.manifestTime == mTime
	r.mu.RUnlock()
	if unchanged {
		return
	}

	rawJSON, err := os.ReadFile(jsonPath)
	if err != nil {
		return
	}
	// 若存在 manifest.json，则强制校验 SHA-256 一致性；不匹配直接拒载回退内置包
	if mTime > 0 {
		rawManifest, merr := os.ReadFile(manifestPath)
		if merr != nil {
			return
		}
		var mf HotManifest
		if uerr := json.Unmarshal(rawManifest, &mf); uerr != nil {
			return
		}
		expected := strings.TrimSpace(mf.Files["neo.sites.json"])
		actual := sha256Hex(rawJSON)
		if expected == "" || !strings.EqualFold(expected, actual) {
			return
		}
	}

	var overlay HotOverlayConfig
	if err := json.Unmarshal(rawJSON, &overlay); err != nil {
		return
	}

	r.mu.Lock()
	r.hot = &overlay
	r.hotMtime = fi.ModTime().UnixNano()
	r.manifestTime = mTime
	r.hotGen++
	r.resolvedCache = make(map[string]SiteDefinition, 64)
	r.catalogIdx = nil
	r.mu.Unlock()
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// GetAuthSites 返回全部可认证站点规格清单的深拷贝（兼容 GET /api/v1/site/auth）。
func (r *BundleRegistry) GetAuthSites() map[string]AuthSiteSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]AuthSiteSpec, len(r.base.AuthSites))
	for k, v := range r.base.AuthSites {
		cp := v
		cp.Params = make(map[string]AuthParamSpec, len(v.Params))
		for pk, pv := range v.Params {
			cp.Params[pk] = pv
		}
		if len(v.FallbackURLs) > 0 {
			cp.FallbackURLs = append([]string(nil), v.FallbackURLs...)
		}
		out[k] = cp
	}
	return out
}

// GetIndexSites 返回全部可添加站点目录（含热更增补与覆盖）。
func (r *BundleRegistry) GetIndexSites() map[string]SiteDefinition {
	r.maybeReloadHotOverlay()
	r.mu.RLock()
	defer r.mu.RUnlock()

	out := make(map[string]SiteDefinition, len(r.base.Sites))
	for domain, def := range r.base.Sites {
		if def != nil {
			out[domain] = cloneSiteDef(*def)
		}
	}
	if r.hot != nil {
		for domain, def := range r.hot.Supplements {
			if def == nil {
				continue
			}
			norm := NormalizeDomain(domain)
			if norm == "" {
				continue
			}
			merged := cloneSiteDef(*def)
			merged.Domain = norm
			out[norm] = merged
		}
		for domain, def := range r.hot.Overrides {
			if def == nil {
				continue
			}
			norm := NormalizeDomain(domain)
			if norm == "" {
				continue
			}
			existing, ok := out[norm]
			if ok {
				out[norm] = applyOverride(existing, *def)
			} else {
				merged := cloneSiteDef(*def)
				merged.Domain = norm
				out[norm] = merged
			}
		}
	}
	return out
}

// extraMultiPartPublicSuffixes 补充 Mozilla PSL 之外常见的免费二级公共后缀（如 us.kg/dpdns.org 等），防止子域站点误合并。
var extraMultiPartPublicSuffixes = map[string]struct{}{
	"us.kg":       {},
	"pp.ua":       {},
	"eu.org":      {},
	"dpdns.org":   {},
	"duckdns.org": {},
	"github.io":   {},
	"pages.dev":   {},
	"workers.dev": {},
}

// parentDomains 返回域名从近到远的合法父域名列表（排除 IP、顶级域与 Mozilla PSL / 常见公共后缀）。
func parentDomains(norm string) []string {
	if norm == "" || !strings.Contains(norm, ".") || net.ParseIP(norm) != nil {
		return nil
	}
	ps, _ := publicsuffix.PublicSuffix(norm)
	var out []string
	cur := norm
	for {
		idx := strings.IndexByte(cur, '.')
		if idx <= 0 || idx >= len(cur)-1 {
			break
		}
		parent := cur[idx+1:]
		if !strings.Contains(parent, ".") {
			break
		}
		if ps != "" && parent == ps {
			break
		}
		if _, isExtra := extraMultiPartPublicSuffixes[parent]; isExtra {
			break
		}
		out = append(out, parent)
		cur = parent
	}
	return out
}

// CatalogGroupKey 返回站点目录条目的规范归属组标识，使同站新旧多别名（如 m-team.cc/m-team.io、hddolby.com/uhddolby.com）收口至同一站点。
func CatalogGroupKey(def SiteDefinition) string {
	if id := strings.ToLower(strings.TrimSpace(def.ID)); id != "" {
		return "id:" + id
	}
	if alias := NormalizeDomain(def.AliasOf); alias != "" {
		return "dom:" + alias
	}
	if dom := firstNonEmpty(NormalizeDomain(def.URL), NormalizeDomain(def.Domain)); dom != "" {
		return "dom:" + dom
	}
	return ""
}

func (r *BundleRegistry) getOrBuildCatalogIndex() *catalogLookupIndex {
	r.maybeReloadHotOverlay()
	r.mu.RLock()
	if r.catalogIdx != nil {
		idx := r.catalogIdx
		r.mu.RUnlock()
		return idx
	}
	r.mu.RUnlock()

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.catalogIdx != nil {
		return r.catalogIdx
	}

	// 直接基于 r.base + r.hot 构建只读轻量目录索引，避免 GetIndexSites 逐站 JSON 编解码与并发惊群
	byDomain := make(map[string]SiteDefinition, len(r.base.Sites)+8)
	for rawKey, def := range r.base.Sites {
		if def == nil {
			continue
		}
		normKey := NormalizeDomain(firstNonEmpty(rawKey, def.Domain))
		if normKey == "" {
			continue
		}
		cp := *def
		cp.Domain = normKey
		byDomain[normKey] = cp
	}
	if r.hot != nil {
		for rawKey, def := range r.hot.Supplements {
			if def == nil {
				continue
			}
			normKey := NormalizeDomain(firstNonEmpty(rawKey, def.Domain))
			if normKey == "" {
				continue
			}
			cp := *def
			cp.Domain = normKey
			byDomain[normKey] = cp
		}
		for rawKey, def := range r.hot.Overrides {
			if def == nil {
				continue
			}
			normKey := NormalizeDomain(firstNonEmpty(rawKey, def.Domain))
			if normKey == "" {
				continue
			}
			if existing, ok := byDomain[normKey]; ok {
				merged := applyOverride(existing, *def)
				merged.Domain = normKey
				byDomain[normKey] = merged
			} else {
				cp := *def
				cp.Domain = normKey
				byDomain[normKey] = cp
			}
		}
	}

	byURLHost := make(map[string][]string, len(byDomain))
	groupHostSet := make(map[string]map[string]struct{}, len(byDomain))
	for normKey, def := range byDomain {
		urlHost := NormalizeDomain(def.URL)
		if urlHost != "" {
			byURLHost[urlHost] = append(byURLHost[urlHost], normKey)
		}
		gkey := CatalogGroupKey(def)
		if gkey == "" {
			continue
		}
		set := groupHostSet[gkey]
		if set == nil {
			set = make(map[string]struct{}, 4)
			groupHostSet[gkey] = set
		}
		set[normKey] = struct{}{}
		if urlHost != "" {
			set[urlHost] = struct{}{}
		}
		if alias := NormalizeDomain(def.AliasOf); alias != "" {
			set[alias] = struct{}{}
		}
	}
	for host := range byURLHost {
		sort.Strings(byURLHost[host])
	}
	groupHosts := make(map[string][]string, len(groupHostSet))
	for gkey, set := range groupHostSet {
		list := make([]string, 0, len(set))
		for h := range set {
			list = append(list, h)
		}
		sort.Strings(list)
		groupHosts[gkey] = list
	}

	built := &catalogLookupIndex{
		byDomain:   byDomain,
		byURLHost:  byURLHost,
		groupHosts: groupHosts,
	}
	r.catalogIdx = built
	return built
}

func pickCatalogByURLHostRef(idx *catalogLookupIndex, host string) (SiteDefinition, bool) {
	keys := idx.byURLHost[host]
	if len(keys) == 0 {
		return SiteDefinition{}, false
	}
	// 优先命中与 URL 主机名完全一致或为其后缀的规范站点键（如 xp.m-team.io -> m-team.io，hdsky.my -> hdsky.my）
	for _, k := range keys {
		if k == host {
			return idx.byDomain[k], true
		}
	}
	for _, k := range keys {
		if strings.HasSuffix(host, "."+k) {
			return idx.byDomain[k], true
		}
	}
	for _, k := range keys {
		if strings.TrimSpace(idx.byDomain[k].AliasOf) == "" {
			return idx.byDomain[k], true
		}
	}
	return idx.byDomain[keys[0]], true
}

func (r *BundleRegistry) matchCatalogSiteNoClone(rawDomain string) (SiteDefinition, bool) {
	if r == nil {
		return SiteDefinition{}, false
	}
	norm := NormalizeDomain(rawDomain)
	if norm == "" {
		return SiteDefinition{}, false
	}
	idx := r.getOrBuildCatalogIndex()
	if def, ok := idx.byDomain[norm]; ok {
		return def, true
	}
	if def, ok := pickCatalogByURLHostRef(idx, norm); ok {
		return def, true
	}
	for _, parent := range parentDomains(norm) {
		if def, ok := idx.byDomain[parent]; ok {
			return def, true
		}
		if def, ok := pickCatalogByURLHostRef(idx, parent); ok {
			return def, true
		}
	}
	return SiteDefinition{}, false
}

// IsCatalogSitePublic 零拷贝只读判断给定域名或 URL 在站点目录中是否为公开站，
// 避免高频 ListActiveSites / ResolveActiveSites 为了读取单个布尔字段执行全量 SiteDefinition JSON 编解码。
func (r *BundleRegistry) IsCatalogSitePublic(rawDomain string) bool {
	def, ok := r.matchCatalogSiteNoClone(rawDomain)
	return ok && def.Public
}

// MatchCatalogSite 根据域名或主机名在内置与热更站点目录中匹配对应站点定义（支持子域与站点 URL 主机名映射）。
// 匹配优先级：1) 目录键精确匹配（如 u2.dmhy.org）；2) 站点 URL 主机名精确匹配（如 pt.0ff.cc -> 0ff.cc）；
// 3) 父域名回退匹配（如 share.dmhy.org -> dmhy.org）。
func (r *BundleRegistry) MatchCatalogSite(rawDomain string) (SiteDefinition, bool) {
	def, ok := r.matchCatalogSiteNoClone(rawDomain)
	if !ok {
		return SiteDefinition{}, false
	}
	return cloneSiteDef(def), true
}

// CatalogAliasDomains 返回与指定域名归属同一站点组的全部规范目录域与 URL 主机名（含自身、新旧别名域等）。
func (r *BundleRegistry) CatalogAliasDomains(rawDomain string) []string {
	if r == nil {
		return nil
	}
	def, ok := r.MatchCatalogSite(rawDomain)
	if !ok {
		return nil
	}
	gkey := CatalogGroupKey(def)
	if gkey == "" {
		return nil
	}
	idx := r.getOrBuildCatalogIndex()
	list := idx.groupHosts[gkey]
	if len(list) == 0 {
		return nil
	}
	out := make([]string, len(list))
	copy(out, list)
	return out
}

// GetRSSLinkConf 按域名或同站组别名查询内置与热更站点包中的专属 RSS 生成配置（深拷贝返回）。
func (r *BundleRegistry) GetRSSLinkConf(rawDomain string) (map[string]any, bool) {
	if r == nil {
		return nil, false
	}
	norm := NormalizeDomain(rawDomain)
	if norm == "" {
		return nil, false
	}
	r.maybeReloadHotOverlay()

	candidates := []string{norm}
	for _, alias := range r.CatalogAliasDomains(norm) {
		if a := NormalizeDomain(alias); a != "" && a != norm {
			candidates = append(candidates, a)
		}
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	var matched map[string]any
	for _, cand := range candidates {
		if r.hot != nil && len(r.hot.RSSLinkConf) > 0 {
			if cfg, ok := r.hot.RSSLinkConf[cand]; ok && len(cfg) > 0 {
				matched = cfg
				break
			}
		}
		if r.base != nil && len(r.base.RSSLinkConf) > 0 {
			if cfg, ok := r.base.RSSLinkConf[cand]; ok && len(cfg) > 0 {
				matched = cfg
				break
			}
		}
	}
	if len(matched) == 0 {
		return nil, false
	}
	raw, err := json.Marshal(matched)
	if err != nil {
		return nil, false
	}
	var cp map[string]any
	if err := json.Unmarshal(raw, &cp); err != nil {
		return nil, false
	}
	return cp, true
}

// GetAPIKeyRSSTemplate 按域名或同站组别名查询内置与热更站点包中的 APIKey RSS 模板。
func (r *BundleRegistry) GetAPIKeyRSSTemplate(rawDomain string) (string, bool) {
	if r == nil {
		return "", false
	}
	norm := NormalizeDomain(rawDomain)
	if norm == "" {
		return "", false
	}
	r.maybeReloadHotOverlay()

	candidates := []string{norm}
	for _, alias := range r.CatalogAliasDomains(norm) {
		if a := NormalizeDomain(alias); a != "" && a != norm {
			candidates = append(candidates, a)
		}
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	for _, cand := range candidates {
		if r.hot != nil && len(r.hot.APIKeyRSSTemplates) > 0 {
			if tpl := strings.TrimSpace(r.hot.APIKeyRSSTemplates[cand]); tpl != "" {
				return tpl, true
			}
		}
		if r.base != nil && len(r.base.APIKeyRSSTemplates) > 0 {
			if tpl := strings.TrimSpace(r.base.APIKeyRSSTemplates[cand]); tpl != "" {
				return tpl, true
			}
		}
	}
	return "", false
}

// ResolveSite 根据域名查找并展开站点定义（应用热更覆盖 + 通用模板继承 + 缓存复用，严禁污染共享模板）。
// 当精确目录键未命中时，自动复用站点目录匹配能力（byURLHost 与 parentDomains 父域回退；若仍未命中且 rt.URL 非空则回退匹配 rt.URL 主机名），
// 使 kp.m-team.cc / xp.m-team.io / pt.0ff.cc / share.dmhy.org 等子域或镜像站正确解析到规范站点定义。
// 注意：返回的 ResolvedSite.Def 嵌套字段（Search/Torrents/Browse/Category/Headers）由缓存只读共享，调用方严禁就地修改。
// 未通过站点认证（authLevel < 2）时仅允许访问 public == true 的公开站。
func (r *BundleRegistry) hasCatalogEntryLocked(norm string) bool {
	if r.base != nil && r.base.Sites != nil {
		if d, ok := r.base.Sites[norm]; ok && d != nil {
			return true
		}
	}
	if r.hot != nil {
		if sup, ok := r.hot.Supplements[norm]; ok && sup != nil {
			return true
		}
		if ov, ok := r.hot.Overrides[norm]; ok && ov != nil {
			return true
		}
	}
	return false
}

func (r *BundleRegistry) buildCatalogBaseDefLocked(canonicalNorm string) *SiteDefinition {
	var baseDef *SiteDefinition
	if r.base != nil && r.base.Sites != nil {
		if d, ok := r.base.Sites[canonicalNorm]; ok && d != nil {
			cp := cloneSiteDef(*d)
			cp.Domain = canonicalNorm
			baseDef = &cp
		}
	}
	if r.hot != nil {
		if sup, ok := r.hot.Supplements[canonicalNorm]; ok && sup != nil {
			if baseDef == nil {
				cp := cloneSiteDef(*sup)
				cp.Domain = canonicalNorm
				baseDef = &cp
			} else {
				merged := applyOverride(*baseDef, *sup)
				merged.Domain = canonicalNorm
				baseDef = &merged
			}
		}
		if ov, ok := r.hot.Overrides[canonicalNorm]; ok && ov != nil {
			if baseDef == nil {
				cp := cloneSiteDef(*ov)
				cp.Domain = canonicalNorm
				baseDef = &cp
			} else {
				merged := applyOverride(*baseDef, *ov)
				merged.Domain = canonicalNorm
				baseDef = &merged
			}
		}
	}
	return baseDef
}

func (r *BundleRegistry) ResolveSite(domain string, authLevel int, rt *RuntimeSiteConfig) (*ResolvedSite, bool) {
	r.maybeReloadHotOverlay()
	norm := NormalizeDomain(domain)
	if norm == "" && rt != nil {
		norm = NormalizeDomain(rt.URL)
	}
	if norm == "" {
		return nil, false
	}

	var resolvedDef SiteDefinition
	foundInCatalog := false

	r.mu.RLock()
	snapGen := r.hotGen
	if cached, ok := r.resolvedCache[norm]; ok {
		resolvedDef = cached
		foundInCatalog = true
		r.mu.RUnlock()
	} else {
		canonicalNorm := norm
		var fallbackMatched *SiteDefinition
		matchedViaURL := false
		hasExact := r.hasCatalogEntryLocked(norm)
		r.mu.RUnlock()

		if !hasExact {
			if matchedDef, ok := r.matchCatalogSiteNoClone(norm); ok {
				if c := NormalizeDomain(firstNonEmpty(matchedDef.Domain, matchedDef.URL)); c != "" {
					canonicalNorm = c
					fallbackMatched = &matchedDef
				}
			} else if rt != nil && strings.TrimSpace(rt.URL) != "" {
				if urlHost := NormalizeDomain(rt.URL); urlHost != "" && urlHost != norm {
					if matchedDef, ok := r.matchCatalogSiteNoClone(urlHost); ok {
						if c := NormalizeDomain(firstNonEmpty(matchedDef.Domain, matchedDef.URL)); c != "" {
							canonicalNorm = c
							fallbackMatched = &matchedDef
							matchedViaURL = true
						}
					}
				}
			}
		}

		if hasExact || fallbackMatched != nil {
			r.mu.RLock()
			snapGen = r.hotGen
			if cached, ok := r.resolvedCache[canonicalNorm]; ok {
				resolvedDef = cached
				foundInCatalog = true
			} else {
				baseDef := r.buildCatalogBaseDefLocked(canonicalNorm)
				if baseDef == nil && fallbackMatched != nil {
					cp := cloneSiteDef(*fallbackMatched)
					cp.Domain = canonicalNorm
					baseDef = &cp
				}
				if baseDef != nil {
					// 针对内置资产尚未覆盖搜索路径的特化站点注入声明式适配（热更覆盖优先级更高）
					applySpecialSiteDefaults(canonicalNorm, baseDef)
					tplName := baseDef.Template
					if tplName == "" {
						if _, ok := r.base.Templates[baseDef.Schema]; ok {
							tplName = baseDef.Schema
						} else if _, ok := r.base.Templates[baseDef.Parser]; ok {
							tplName = baseDef.Parser
						}
					}
					if tplName != "" {
						if tpl, ok := r.base.Templates[tplName]; ok {
							applyTemplate(baseDef, tpl)
						}
					}
					resolvedDef = *baseDef
					foundInCatalog = true
				}
			}
			r.mu.RUnlock()

			if foundInCatalog {
				r.mu.Lock()
				if r.hotGen == snapGen {
					if r.resolvedCache == nil {
						r.resolvedCache = make(map[string]SiteDefinition, 64)
					}
					r.resolvedCache[canonicalNorm] = resolvedDef
					// 仅当由 domain 自身命中（精确或子域/URL主机回退）时才按 norm 写入缓存，
					// 避免历史脏 domain 因 rt.URL 回退命中而误缓存并影响后续不同 URL 解析
					if norm != canonicalNorm && !matchedViaURL {
						r.resolvedCache[norm] = resolvedDef
					}
				}
				r.mu.Unlock()
			}
		}
	}

	// 若尚未收录但用户手动配置了站点：私有站严格要求 authLevel >= 2，公开站允许按标准模板兜底
	if !foundInCatalog {
		if rt == nil || (!rt.Public && authLevel < 2) {
			return nil, false
		}
		urlStr := rt.URL
		if urlStr == "" {
			urlStr = "https://" + norm + "/"
		}
		manualDef := SiteDefinition{
			ID:       norm,
			Name:     firstNonEmpty(rt.Name, norm),
			Domain:   norm,
			URL:      ensureTrailingSlash(urlStr),
			Public:   rt.Public,
			Parser:   "NexusPhp",
			Schema:   "NexusPhp",
			Language: "zh",
			Template: "NexusPhp",
		}
		applySpecialSiteDefaults(norm, &manualDef)
		r.mu.RLock()
		if tpl, ok := r.base.Templates[manualDef.Template]; ok {
			applyTemplate(&manualDef, tpl)
		}
		r.mu.RUnlock()
		resolvedDef = manualDef
	}

	// 权限门禁：私有站点需通过认证 (authLevel >= 2)
	if !resolvedDef.Public && authLevel < 2 {
		return nil, false
	}

	var runtimeCfg RuntimeSiteConfig
	if rt != nil {
		runtimeCfg = *rt
		if runtimeCfg.URL != "" {
			resolvedDef.URL = ensureTrailingSlash(runtimeCfg.URL)
		}
		if runtimeCfg.Name != "" {
			resolvedDef.Name = runtimeCfg.Name
		}
	} else {
		runtimeCfg = RuntimeSiteConfig{
			Name:     resolvedDef.Name,
			Domain:   resolvedDef.Domain,
			URL:      resolvedDef.URL,
			Public:   resolvedDef.Public,
			IsActive: true,
			Timeout:  15,
		}
	}
	if runtimeCfg.Timeout <= 0 {
		runtimeCfg.Timeout = 15
	}
	return &ResolvedSite{
		Def:     resolvedDef,
		Runtime: runtimeCfg,
	}, true
}

// BundleInfo 返回内嵌包与热更包的版本及站点数量摘要。
func (r *BundleRegistry) BundleInfo() map[string]any {
	r.maybeReloadHotOverlay()
	r.mu.RLock()
	defer r.mu.RUnlock()
	hotVer := ""
	if r.hot != nil {
		hotVer = r.hot.Version
	}
	pubCount := 0
	for _, s := range r.base.Sites {
		if s != nil && s.Public {
			pubCount++
		}
	}
	return map[string]any{
		"bundle_version":           r.base.BundleVersion,
		"hot_overlay_version":      hotVer,
		"upstream_auth_version":    r.base.UpstreamAuthVersion,
		"upstream_indexer_version": r.base.UpstreamIndexerVersion,
		"auth_sites_count":         len(r.base.AuthSites),
		"total_sites_count":        len(r.base.Sites),
		"public_sites_count":       pubCount,
	}
}

// SortedAuthSiteKeys 返回按字典序排列的可认证站点标识列表。
func (r *BundleRegistry) SortedAuthSiteKeys() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	keys := make([]string, 0, len(r.base.AuthSites))
	for k := range r.base.AuthSites {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func cloneSiteDef(in SiteDefinition) SiteDefinition {
	raw, _ := json.Marshal(in)
	var out SiteDefinition
	_ = json.Unmarshal(raw, &out)
	return out
}

func applyOverride(base SiteDefinition, ov SiteDefinition) SiteDefinition {
	out := cloneSiteDef(base)
	if ov.ID != "" {
		out.ID = ov.ID
	}
	if ov.Name != "" {
		out.Name = ov.Name
	}
	if ov.URL != "" {
		out.URL = ov.URL
	}
	if ov.Parser != "" {
		out.Parser = ov.Parser
	}
	if ov.Schema != "" {
		out.Schema = ov.Schema
	}
	if ov.Language != "" {
		out.Language = ov.Language
	}
	if ov.APIURL != "" {
		out.APIURL = ov.APIURL
	}
	if ov.RSSSearchURL != "" {
		out.RSSSearchURL = ov.RSSSearchURL
	}
	if ov.Encoding != "" {
		out.Encoding = ov.Encoding
	}
	if ov.Template != "" {
		out.Template = ov.Template
	}
	if ov.AliasOf != "" {
		out.AliasOf = ov.AliasOf
	}
	if ov.Search != nil {
		out.Search = ov.Search
	}
	if ov.Category != nil {
		out.Category = ov.Category
	}
	if ov.Torrents != nil {
		out.Torrents = ov.Torrents
	}
	if ov.ResultNum > 0 {
		out.ResultNum = ov.ResultNum
	}
	return out
}

func applyTemplate(def *SiteDefinition, tpl SiteTemplate) {
	if def.Encoding == "" && tpl.Encoding != "" {
		def.Encoding = tpl.Encoding
	}
	if def.Language == "" && tpl.Language != "" {
		def.Language = tpl.Language
	}
	if def.Search == nil && tpl.Search != nil {
		raw, _ := json.Marshal(tpl.Search)
		var sc SearchConfig
		if json.Unmarshal(raw, &sc) == nil {
			def.Search = &sc
		}
	}
	if def.Category == nil && tpl.Category != nil {
		raw, _ := json.Marshal(tpl.Category)
		var cc CategoryConfig
		if json.Unmarshal(raw, &cc) == nil {
			def.Category = &cc
		}
	}
	if def.Torrents == nil && tpl.Torrents != nil {
		raw, _ := json.Marshal(tpl.Torrents)
		var tc TorrentsConfig
		if json.Unmarshal(raw, &tc) == nil {
			def.Torrents = &tc
		}
	}
}

func ensureTrailingSlash(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if !strings.HasSuffix(s, "/") {
		return s + "/"
	}
	return s
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// applySpecialSiteDefaults 为内置站点包尚未覆盖专有搜索路径/列表结构的站点补全默认适配，
// 仅在缺失对应配置时注入，确保用户热更新 neo.sites.json 仍保持最高优先级。
func applySpecialSiteDefaults(domain string, def *SiteDefinition) {
	if def == nil {
		return
	}
	switch domain {
	case "tjupt.org", "pt.tju.edu.cn":
		// 北洋园 PT 真实分类：401 电影、402 剧集、403 综艺、405 动漫、411 纪录片（404 为非影视「资料」）
		if def.Category == nil {
			def.Category = &CategoryConfig{
				Movie: []CategoryEntry{
					{ID: 401, Cat: "Movies", Desc: "电影"},
					{ID: 411, Cat: "Documentary", Desc: "纪录片"},
				},
				TV: []CategoryEntry{
					{ID: 402, Cat: "TV", Desc: "剧集"},
					{ID: 403, Cat: "TV", Desc: "综艺"},
					{ID: 405, Cat: "Anime", Desc: "动漫"},
					{ID: 411, Cat: "Documentary", Desc: "纪录片"},
				},
			}
		}
	case "kamept.com":
		// kamept 使用自定义 cat410..423，清空 NexusPhp 默认 401/404/405 避免多页探测丢种；保留 Template="NexusPhp" 以自动补全 Search/Torrents
		if def.Category == nil {
			def.Category = &CategoryConfig{}
		}
	case "totheglory.im":
		// TTG 使用 browse.php?search_field=...&c=M 且不使用 NexusPhp 默认 cat401 分类参数
		if def.Search == nil || len(def.Search.Paths) == 0 {
			def.Search = &SearchConfig{
				Paths: []SearchPath{
					{Path: "browse.php", Method: "get"},
				},
				Params: map[string]any{
					"search_field": "{keyword}",
					"c":            "M",
				},
				IMDBFormat: "imdb{imdbid}",
			}
		}
		if def.Torrents == nil {
			def.Torrents = &TorrentsConfig{
				List: ListSelectorConfig{
					Selector: `table#torrent_table > tbody > tr:has(a[href*="/t/"]), table#torrent_table > tr:has(a[href*="/t/"]), table#torrent_table tr:has(a[href*="/dl/"])`,
				},
				Fields: map[string]FieldConfig{
					"title": {
						Selector: `div.name_left a[href*="/t/"] b, div.name_left a[href*="/t/"]`,
					},
					"title_fallback": {
						Selector: `a[href*="/t/"]`,
					},
					"description": {
						Selector: `div.name_left a[href*="/t/"] b span, div.name_left span[style], div.name_left`,
						Optional: true,
					},
					"details": {
						Selector:  `a[href*="/t/"]`,
						Attribute: "href",
					},
					"download": {
						Selector:  `a[href*="/dl/"], a.dl_a`,
						Attribute: "href",
					},
					"imdbid": {
						Selector:  `a[href*="imdb.com/title/tt"]`,
						Attribute: "href",
						Filters: []FieldFilterConfig{
							{Name: "re_search", Args: []any{`(tt\d+)`, 1}},
						},
						Optional: true,
					},
					"size": {
						Selector: `td:nth-last-child(6), td:nth-child(7)`,
						Optional: true,
					},
					"seeders": {
						Selector: `td:nth-last-child(4), td:nth-child(9)`,
						Optional: true,
					},
					"grabs": {
						Selector: `td:nth-last-child(3), td:nth-child(10)`,
						Optional: true,
					},
				},
			}
		}
		// 显式注入空 CategoryConfig，阻断 applyTemplate 回退 Schema="NexusPhp" 时套入不兼容的 cat401/cat402 分类参数
		if def.Category == nil {
			def.Category = &CategoryConfig{}
		}
		if def.Template == "NexusPhp" {
			def.Template = ""
		}
	}
}
