package pluginhost

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
	"golang.org/x/net/http/httpproxy"
)

const (
	sysCfgPluginRegistries    = "PluginRegistries"
	sysCfgPluginDownloadProxy = "PluginDownloadProxy"

	officialRegistryID   = "official"
	maxBackupVersions    = 2
	registryCacheDirName = "plugin_registry_cache"
)

// ErrPluginInstallInProgress 标识目标插件已有正在进行的安装或升级操作（对应 HTTP 409）。
var ErrPluginInstallInProgress = errors.New("该插件正在安装或升级中，请勿重复提交")

// RegistrySource 表示用户在 PluginRegistries 中配置的单个去中心化插件源。
type RegistrySource struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	URL             string `json:"url"`
	Builtin         bool   `json:"builtin,omitempty"`
	Enabled         bool   `json:"enabled"`
	EnabledOverride *bool  `json:"-"`                    // 显式区分未提供（默认 true）与显式 enabled=false
	PublicKey       string `json:"public_key,omitempty"` // 仅内置 official 或由官方 verified_publishers 动态匹配
}

// CatalogPluginItem 是聚合后的插件目录项（带信任等级、经代理拉取标注、核心版本兼容性与可升级状态）。
type CatalogPluginItem struct {
	pluginsdk.RegistryPlugin
	RegistryID        string                         `json:"registry_id"`
	RegistryName      string                         `json:"registry_name"`
	TrustLevel        string                         `json:"trust_level"` // official | verified | community
	Publisher         string                         `json:"publisher,omitempty"`
	FetchedViaProxy   bool                           `json:"fetched_via_proxy"`
	Compatible        bool                           `json:"compatible"`
	CompatReason      string                         `json:"compat_reason,omitempty"`
	PlatformSupported bool                           `json:"platform_supported"`
	Installed         bool                           `json:"installed"`
	InstalledVersion  string                         `json:"installed_version,omitempty"`
	Upgradable        bool                           `json:"upgradable"`
	PermissionRisks   []pluginsdk.PermissionRiskInfo `json:"permission_risks,omitempty"`
}

// RegistryFetchStatus 汇报每个源的拉取状态与是否降级走了加速代理。
type RegistryFetchStatus struct {
	RegistryID      string `json:"registry_id"`
	RegistryName    string `json:"registry_name"`
	URL             string `json:"url"`
	TrustLevel      string `json:"trust_level"`
	FetchedViaProxy bool   `json:"fetched_via_proxy"`
	Verified        bool   `json:"verified"`
	PluginCount     int    `json:"plugin_count"`
	Error           string `json:"error,omitempty"`
}

// CatalogResponse 是 GET /api/v1/plugin/registries/catalog 的完整响应。
type CatalogResponse struct {
	Platform      string                `json:"platform"`
	CoreVersion   string                `json:"core_version"`
	DownloadProxy string                `json:"download_proxy,omitempty"`
	Registries    []RegistryFetchStatus `json:"registries"`
	Plugins       []CatalogPluginItem   `json:"plugins"`
}

// InspectInstallRequest 是 POST /api/v1/plugin/install/inspect 的请求入参。
type InspectInstallRequest struct {
	RegistryID string `json:"registry_id"`
	PluginID   string `json:"plugin_id"`
}

// InstallInspection 是安装/升级/本地导入前的完整预检与权限差异报告（驱动前端权限审批弹窗）。
type InstallInspection struct {
	PluginID           string                         `json:"plugin_id"`
	Name               string                         `json:"name"`
	Version            string                         `json:"version"`
	APIVersion         int                            `json:"api_version"`
	Runtime            string                         `json:"runtime"`
	Description        string                         `json:"description,omitempty"`
	Author             string                         `json:"author,omitempty"`
	TrustLevel         string                         `json:"trust_level"` // official | verified | community
	Publisher          string                         `json:"publisher,omitempty"`
	RegistryID         string                         `json:"registry_id,omitempty"`
	FetchedViaProxy    bool                           `json:"fetched_via_proxy"`
	Compatible         bool                           `json:"compatible"`
	CompatReason       string                         `json:"compat_reason,omitempty"`
	IsUpgrade          bool                           `json:"is_upgrade"`
	InstalledVersion   string                         `json:"installed_version,omitempty"`
	Permissions        []string                       `json:"permissions"`
	PermissionRisks    []pluginsdk.PermissionRiskInfo `json:"permission_risks"`
	AddedPermissions   []string                       `json:"added_permissions,omitempty"`
	AddedRisks         []pluginsdk.PermissionRiskInfo `json:"added_risks,omitempty"`
	RemovedPermissions []string                       `json:"removed_permissions,omitempty"`
	CurrentGranted     []string                       `json:"current_granted,omitempty"`
	RequiresBinaries   []string                       `json:"requires_binaries,omitempty"`
	MissingBinaries    []string                       `json:"missing_binaries,omitempty"`
	Platform           string                         `json:"platform"`
	PlatformSupported  bool                           `json:"platform_supported"`
	ArtifactSHA256     string                         `json:"artifact_sha256,omitempty"`
	ArtifactSize       int64                          `json:"artifact_size,omitempty"`
}

// InstallRequest 是 POST /api/v1/plugin/install 的请求入参。
type InstallRequest struct {
	RegistryID           string   `json:"registry_id"`
	PluginID             string   `json:"plugin_id"`
	ConfirmedPermissions []string `json:"confirmed_permissions"`
	Actor                string   `json:"actor,omitempty"`
}

// PluginBackupInfo 描述 <CONFIG_DIR>/plugin_backups/<id>/<ver>/ 中的单个历史版本备份。
type PluginBackupInfo struct {
	Version   string `json:"version"`
	CreatedAt string `json:"created_at,omitempty"`
}

// UninstallResult 描述卸载插件的结果及卸载前检出的引用工作流。
type UninstallResult struct {
	PluginID            string              `json:"plugin_id"`
	PurgedData          bool                `json:"purged_data"`
	ReferencedWorkflows []WorkflowReference `json:"referenced_workflows,omitempty"`
}

type fetchedRegistry struct {
	source          RegistrySource
	index           *pluginsdk.RegistryIndex
	trustLevel      string
	publisher       string
	verified        bool
	fetchedViaProxy bool
}

// ---------------- 源列表与下载加速代理配置 ----------------

func (m *Manager) defaultOfficialRegistry() RegistrySource {
	return RegistrySource{
		ID:        officialRegistryID,
		Name:      "MoviePilot 官方插件源",
		URL:       m.cfg.OfficialRegistryURL,
		Builtin:   true,
		Enabled:   true,
		PublicKey: m.cfg.OfficialPublicKey,
	}
}

// ListRegistries 返回全部插件源（内置官方源恒排首位）与当前 GitHub 下载加速前缀。
// BUG-252：严格区分未配置与存储读取失败，读取异常时 fail-closed 返回错误。
func (m *Manager) ListRegistries(ctx context.Context) ([]RegistrySource, string, error) {
	var saved []RegistrySource
	if _, err := m.getSystemConfigJSON(ctx, sysCfgPluginRegistries, &saved); err != nil {
		return nil, "", fmt.Errorf("读取插件源列表失败: %w", err)
	}

	proxy, err := m.getDownloadProxyStrict(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("读取下载加速代理配置失败: %w", err)
	}
	official := m.defaultOfficialRegistry()
	out := []RegistrySource{official}
	seen := map[string]struct{}{official.ID: {}}
	for _, s := range saved {
		id := strings.TrimSpace(s.ID)
		if id == "" || id == officialRegistryID {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		s.Builtin = false
		out = append(out, s)
	}
	return out, proxy, nil
}

// ValidateRegistrySource 校验并归一化单个自定义插件源配置（不写存储）。
func (m *Manager) ValidateRegistrySource(ctx context.Context, src RegistrySource) (RegistrySource, error) {
	src.ID = strings.TrimSpace(src.ID)
	src.Name = strings.TrimSpace(src.Name)
	src.URL = strings.TrimSpace(src.URL)
	if src.URL == "" {
		return RegistrySource{}, errors.New("插件源 URL 不能为空")
	}
	parsed, err := url.Parse(src.URL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return RegistrySource{}, fmt.Errorf("无效的插件源 URL: %q", src.URL)
	}
	if m.shouldEnforceExternalSSRF() {
		if err := validateExternalFetchURL(ctx, src.URL); err != nil {
			return RegistrySource{}, fmt.Errorf("插件源 URL 未通过安全校验: %w", err)
		}
	}
	if src.ID == "" {
		// 按 host + path 末段生成简洁 ID
		base := strings.TrimSuffix(filepath.Base(parsed.Path), ".json")
		if base == "" || base == "." || base == "/" || base == "registry" {
			base = parsed.Hostname()
		}
		src.ID = sanitizeRegistryID(base)
	}
	if src.ID == officialRegistryID {
		return RegistrySource{}, errors.New("不允许覆盖内置官方插件源 ID 'official'")
	}
	if src.Name == "" {
		src.Name = src.ID
	}
	src.Builtin = false
	if src.EnabledOverride != nil {
		src.Enabled = *src.EnabledOverride
	} else {
		src.Enabled = true
	}
	src.EnabledOverride = nil
	return src, nil
}

// ValidateDownloadProxy 校验并归一化 GitHub 下载加速代理前缀（不写存储）。
func (m *Manager) ValidateDownloadProxy(ctx context.Context, proxyPrefix string) (string, error) {
	clean := strings.TrimSpace(proxyPrefix)
	if clean == "" {
		return "", nil
	}
	u, err := url.Parse(clean)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("无效的下载加速代理前缀: %q", clean)
	}
	if u.User != nil {
		return "", errors.New("下载加速代理前缀禁止包含用户名或密码凭据")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("下载加速代理前缀禁止包含查询参数或锚点片段")
	}
	if m.shouldEnforceExternalSSRF() {
		if err := validateExternalFetchURL(ctx, clean); err != nil {
			return "", fmt.Errorf("下载加速代理地址未通过安全校验: %w", err)
		}
	}
	if !strings.HasSuffix(clean, "/") {
		clean += "/"
	}
	return clean, nil
}

// AddRegistry 添加或更新一个自定义插件源（读取现有源列表失败时 fail-closed，严禁以空列表覆盖持久化源）。
func (m *Manager) AddRegistry(ctx context.Context, src RegistrySource) (*RegistrySource, error) {
	validated, err := m.ValidateRegistrySource(ctx, src)
	if err != nil {
		return nil, err
	}
	var saved []RegistrySource
	if _, err := m.getSystemConfigJSON(ctx, sysCfgPluginRegistries, &saved); err != nil {
		return nil, fmt.Errorf("读取现有插件源列表失败，中止写入以防覆盖: %w", err)
	}
	updated := false
	for i := range saved {
		if saved[i].ID == validated.ID {
			saved[i] = validated
			updated = true
			break
		}
	}
	if !updated {
		saved = append(saved, validated)
	}
	if err := m.setSystemConfigValue(ctx, sysCfgPluginRegistries, saved); err != nil {
		return nil, err
	}
	return &validated, nil
}

// SaveRegistryAndProxy 原子校验插件源与下载加速代理后统一持久化，任一校验或读取失败均不产生部分落库或覆盖。
func (m *Manager) SaveRegistryAndProxy(ctx context.Context, src *RegistrySource, downloadProxy *string) (*RegistrySource, error) {
	var (
		validatedSrc   *RegistrySource
		validatedProxy string
	)
	if src != nil {
		v, err := m.ValidateRegistrySource(ctx, *src)
		if err != nil {
			return nil, err
		}
		validatedSrc = &v
	}
	if downloadProxy != nil {
		p, err := m.ValidateDownloadProxy(ctx, *downloadProxy)
		if err != nil {
			return nil, err
		}
		validatedProxy = p
	}
	var prevSaved []RegistrySource
	if validatedSrc != nil {
		if _, err := m.getSystemConfigJSON(ctx, sysCfgPluginRegistries, &prevSaved); err != nil {
			return nil, fmt.Errorf("读取现有插件源列表失败，中止写入以防覆盖: %w", err)
		}
		nextSaved := make([]RegistrySource, len(prevSaved))
		copy(nextSaved, prevSaved)
		updated := false
		for i := range nextSaved {
			if nextSaved[i].ID == validatedSrc.ID {
				nextSaved[i] = *validatedSrc
				updated = true
				break
			}
		}
		if !updated {
			nextSaved = append(nextSaved, *validatedSrc)
		}
		if err := m.setSystemConfigValue(ctx, sysCfgPluginRegistries, nextSaved); err != nil {
			return nil, err
		}
	}
	if downloadProxy != nil {
		if err := m.setSystemConfigValue(ctx, sysCfgPluginDownloadProxy, validatedProxy); err != nil {
			if validatedSrc != nil {
				if rbErr := m.setSystemConfigValue(ctx, sysCfgPluginRegistries, prevSaved); rbErr != nil {
					return nil, fmt.Errorf("保存下载加速代理失败: %w（且回滚插件源列表失败: %v）", err, rbErr)
				}
			}
			return nil, err
		}
	}
	return validatedSrc, nil
}

// RemoveRegistry 删除一个自定义插件源（内置官方源不可删除；读取持久化列表失败时 fail-closed）。
func (m *Manager) RemoveRegistry(ctx context.Context, registryID string) error {
	id := strings.TrimSpace(registryID)
	if id == "" {
		return errors.New("插件源 ID 不能为空")
	}
	if id == officialRegistryID {
		return errors.New("内置官方插件源不可删除")
	}
	var saved []RegistrySource
	if _, err := m.getSystemConfigJSON(ctx, sysCfgPluginRegistries, &saved); err != nil {
		return fmt.Errorf("读取现有插件源列表失败: %w", err)
	}
	kept := make([]RegistrySource, 0, len(saved))
	found := false
	for _, s := range saved {
		if s.ID == id {
			found = true
			continue
		}
		kept = append(kept, s)
	}
	if !found {
		return fmt.Errorf("插件源不存在: %s", id)
	}
	return m.setSystemConfigValue(ctx, sysCfgPluginRegistries, kept)
}

func (m *Manager) getDownloadProxyStrict(ctx context.Context) (string, error) {
	var proxy string
	ok, err := m.getSystemConfigJSON(ctx, sysCfgPluginDownloadProxy, &proxy)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	return strings.TrimSpace(proxy), nil
}

func (m *Manager) getSystemGitHubProxyRaw(ctx context.Context) string {
	if m.cfg.GitHubProxyProvider != nil {
		return strings.TrimSpace(m.cfg.GitHubProxyProvider(ctx))
	}
	for _, key := range []string{"Env:GITHUB_PROXY", "GITHUB_PROXY"} {
		var val string
		ok, err := m.getSystemConfigJSON(ctx, key, &val)
		if err != nil {
			continue
		}
		if ok {
			return strings.TrimSpace(val)
		}
	}
	return strings.TrimSpace(os.Getenv("GITHUB_PROXY"))
}

func (m *Manager) resolveEffectiveDownloadProxy(ctx context.Context, explicit string) (string, string) {
	if cleanExplicit := strings.TrimSpace(explicit); cleanExplicit != "" {
		validated, err := m.ValidateDownloadProxy(ctx, cleanExplicit)
		if err != nil {
			m.logHost("WARN", "plugin", "插件下载加速前缀未通过安全校验，已忽略", map[string]any{"error": err.Error()})
		} else if validated != "" {
			return validated, "plugin"
		}
	}
	fallbackRaw := m.getSystemGitHubProxyRaw(ctx)
	if fallbackRaw == "" {
		return "", ""
	}
	validatedFallback, err := m.ValidateDownloadProxy(ctx, fallbackRaw)
	if err != nil {
		m.logHost("WARN", "plugin", "系统 GITHUB_PROXY 未通过安全校验，已忽略回退", map[string]any{"error": err.Error()})
		return "", ""
	}
	if validatedFallback == "" {
		return "", ""
	}
	return validatedFallback, "github_proxy"
}

// GetEffectiveDownloadProxy 读取当前实际生效的 GitHub 下载加速前缀及其来源：
// 1. 优先使用插件页单独配置的 PluginDownloadProxy（source="plugin"）；
// 2. 留空时自动回退读取系统设置 GITHUB_PROXY（source="github_proxy"），经严格安全校验后生效；
// 3. 均为空或回退值非法时返回 "", ""。
func (m *Manager) GetEffectiveDownloadProxy(ctx context.Context) (string, string) {
	explicit, err := m.getDownloadProxyStrict(ctx)
	if err != nil {
		m.logHost("WARN", "plugin", "读取下载加速代理配置失败", map[string]any{"error": err.Error()})
		explicit = ""
	}
	return m.resolveEffectiveDownloadProxy(ctx, explicit)
}

// GetDownloadProxy 读取当前实际生效的 GitHub 下载加速前缀（PluginDownloadProxy 优先，留空自动回退 GITHUB_PROXY）。
func (m *Manager) GetDownloadProxy(ctx context.Context) string {
	proxy, _ := m.GetEffectiveDownloadProxy(ctx)
	return proxy
}

// SetDownloadProxy 设置或清空 GitHub 下载加速前缀。
func (m *Manager) SetDownloadProxy(ctx context.Context, proxyPrefix string) error {
	clean, err := m.ValidateDownloadProxy(ctx, proxyPrefix)
	if err != nil {
		return err
	}
	return m.setSystemConfigValue(ctx, sysCfgPluginDownloadProxy, clean)
}

func sanitizeRegistryID(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" || s == officialRegistryID {
		return "custom-registry"
	}
	return s
}

// ---------------- 索引拉取（直连优先，失败才回退代理并标注）与 ed25519 验签 ----------------

func (m *Manager) shouldEnforceExternalSSRF() bool {
	return !m.cfg.AllowLocalRegistryForTest && m.cfg.HTTPClient == nil
}

type resolvedHostProxy struct {
	cacheKey          string
	proxyFn           func(*http.Request) (*url.URL, error)
	allowedProxyAddrs map[string]struct{}
}

// RefreshProxyConfig 清空并关闭缓存的插件宿主外网 HTTP 客户端空闲连接，使新代理配置立刻生效。
func (m *Manager) RefreshProxyConfig() {
	m.httpClientMu.Lock()
	oldTrans := m.cachedHTTPTrans
	m.cachedHTTPClient = nil
	m.cachedHTTPTrans = nil
	m.cachedHTTPProxyKey = ""
	m.httpClientMu.Unlock()
	if oldTrans != nil {
		oldTrans.CloseIdleConnections()
	}
}

func (m *Manager) resolveHostProxy(ctx context.Context) resolvedHostProxy {
	envCfg := httpproxy.FromEnvironment()
	noProxy := strings.TrimSpace(envCfg.NoProxy)

	rawExplicit := ""
	if m.cfg.ProxyURLProvider != nil {
		rawExplicit = strings.TrimSpace(m.cfg.ProxyURLProvider(ctx))
	}
	if rawExplicit != "" {
		pu, err := normalizeHostProxyURL(rawExplicit)
		if err == nil && pu != nil {
			allowed := map[string]struct{}{
				strings.ToLower(canonicalHostProxyAddr(pu)): {},
			}
			var proxyFn func(*http.Request) (*url.URL, error)
			if noProxy == "" {
				proxyFn = http.ProxyURL(pu)
			} else {
				cfg := &httpproxy.Config{
					HTTPProxy:  pu.String(),
					HTTPSProxy: pu.String(),
					NoProxy:    noProxy,
				}
				pf := cfg.ProxyFunc()
				proxyFn = func(req *http.Request) (*url.URL, error) {
					if req == nil || req.URL == nil {
						return nil, nil
					}
					return pf(req.URL)
				}
			}
			return resolvedHostProxy{
				cacheKey:          fmt.Sprintf("explicit|%t|%s|np=%s", m.cfg.AllowLocalRegistryForTest, pu.String(), noProxy),
				proxyFn:           proxyFn,
				allowedProxyAddrs: allowed,
			}
		}
		m.logHost("WARN", "plugin", "插件宿主忽略无效的全局网络代理配置，回退环境变量/直连", map[string]any{"error": err.Error()})
	}

	var (
		normHTTP  string
		normHTTPS string
		allowed   map[string]struct{}
	)
	if s := strings.TrimSpace(envCfg.HTTPProxy); s != "" {
		if pu, err := normalizeHostProxyURL(s); err == nil && pu != nil {
			normHTTP = pu.String()
			if allowed == nil {
				allowed = make(map[string]struct{}, 2)
			}
			allowed[strings.ToLower(canonicalHostProxyAddr(pu))] = struct{}{}
		}
	}
	if s := strings.TrimSpace(envCfg.HTTPSProxy); s != "" {
		if pu, err := normalizeHostProxyURL(s); err == nil && pu != nil {
			normHTTPS = pu.String()
			if allowed == nil {
				allowed = make(map[string]struct{}, 2)
			}
			allowed[strings.ToLower(canonicalHostProxyAddr(pu))] = struct{}{}
		}
	}
	if normHTTP == "" && normHTTPS == "" {
		return resolvedHostProxy{
			cacheKey: fmt.Sprintf("direct|%t", m.cfg.AllowLocalRegistryForTest),
		}
	}
	cleanEnvCfg := &httpproxy.Config{
		HTTPProxy:  normHTTP,
		HTTPSProxy: normHTTPS,
		NoProxy:    noProxy,
	}
	pf := cleanEnvCfg.ProxyFunc()
	return resolvedHostProxy{
		cacheKey: fmt.Sprintf("env|%t|http=%s|https=%s|np=%s", m.cfg.AllowLocalRegistryForTest, normHTTP, normHTTPS, noProxy),
		proxyFn: func(req *http.Request) (*url.URL, error) {
			if req == nil || req.URL == nil {
				return nil, nil
			}
			return pf(req.URL)
		},
		allowedProxyAddrs: allowed,
	}
}

func (m *Manager) httpClient(ctx context.Context) *http.Client {
	if m.cfg.HTTPClient != nil {
		return m.cfg.HTTPClient
	}
	if ctx == nil {
		ctx = context.Background()
	}
	resolved := m.resolveHostProxy(ctx)

	m.httpClientMu.Lock()
	if m.cachedHTTPClient != nil && m.cachedHTTPProxyKey == resolved.cacheKey {
		cli := m.cachedHTTPClient
		m.httpClientMu.Unlock()
		return cli
	}
	var (
		cli *http.Client
		tr  *http.Transport
	)
	if m.cfg.AllowLocalRegistryForTest {
		tr = &http.Transport{
			Proxy:                 resolved.proxyFn,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          32,
			IdleConnTimeout:       60 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		}
		cli = &http.Client{
			Timeout:   30 * time.Second,
			Transport: tr,
		}
	} else {
		cli, tr = newSSRFSafeHTTPClientWithProxy(30*time.Second, resolved.proxyFn, resolved.allowedProxyAddrs)
	}
	oldTrans := m.cachedHTTPTrans
	m.cachedHTTPClient = cli
	m.cachedHTTPTrans = tr
	m.cachedHTTPProxyKey = resolved.cacheKey
	m.httpClientMu.Unlock()

	if oldTrans != nil {
		oldTrans.CloseIdleConnections()
	}
	return cli
}

func applyDownloadProxy(proxyPrefix, rawURL string) string {
	if proxyPrefix == "" {
		return rawURL
	}
	return strings.TrimRight(proxyPrefix, "/") + "/" + strings.TrimLeft(rawURL, "/")
}

func (m *Manager) fetchBytesDirect(ctx context.Context, targetURL string, maxSize int64) ([]byte, error) {
	if m.shouldEnforceExternalSSRF() {
		if err := validateExternalFetchURL(ctx, targetURL); err != nil {
			return nil, fmt.Errorf("安全拦截: %w", err)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "MoviePilot-Neo-Go/"+m.cfg.CoreVersion)
	resp, err := m.httpClient(ctx).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d (%s)", resp.StatusCode, targetURL)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxSize {
		return nil, fmt.Errorf("响应体超过上限 (%d bytes)", maxSize)
	}
	return raw, nil
}

// fetchRegistryBytes 实现 C1 核心安全原则：registry.json 默认只直连拉取；
// 仅在直连失败且配置了 PluginDownloadProxy 时才回退代理拉取，并返回 viaProxy=true 供 UI 明确标注。
func (m *Manager) fetchRegistryBytes(ctx context.Context, targetURL, proxyPrefix string) (data []byte, viaProxy bool, err error) {
	data, directErr := m.fetchBytesDirect(ctx, targetURL, 8<<20)
	if directErr == nil {
		return data, false, nil
	}
	if proxyPrefix == "" {
		return nil, false, directErr
	}
	proxiedURL := applyDownloadProxy(proxyPrefix, targetURL)
	data, proxyErr := m.fetchBytesDirect(ctx, proxiedURL, 8<<20)
	if proxyErr != nil {
		return nil, false, fmt.Errorf("直连失败 (%v)，回退代理亦失败 (%v)", directErr, proxyErr)
	}
	return data, true, nil
}

type cachedRegistryEnvelope struct {
	URL      string `json:"url"`
	RawJSON  []byte `json:"raw_json"`
	RawSig   []byte `json:"raw_sig"`
	CachedAt string `json:"cached_at"`
}

func (m *Manager) officialRegistryCachePath(srcURL string) string {
	cfgDir := strings.TrimSpace(m.configDir())
	if cfgDir == "" {
		return ""
	}
	norm := normalizeRegistryURL(srcURL)
	cacheDir := filepath.Join(cfgDir, registryCacheDirName)
	if norm == normalizeRegistryURL(DefaultOfficialRegistryURL) {
		return filepath.Join(cacheDir, "official.cache.json")
	}
	sum := sha256.Sum256([]byte(norm))
	return filepath.Join(cacheDir, fmt.Sprintf("official-%x.cache.json", sum[:8]))
}

func (m *Manager) verifyOfficialRegistrySignature(pubKey string, rawIndex, sigRaw []byte) error {
	key := strings.TrimSpace(pubKey)
	if key == "" {
		key = strings.TrimSpace(m.cfg.OfficialPublicKey)
	}
	if key == "" || strings.EqualFold(key, OfficialRegistryPublicKeyHex) {
		return VerifyEd25519SignatureMulti(OfficialRegistryTrustedPublicKeys, rawIndex, sigRaw)
	}
	return VerifyEd25519Signature(key, rawIndex, sigRaw)
}

const maxOfficialRegistryCacheBytes int64 = 16 << 20

func (m *Manager) saveVerifiedOfficialRegistryCache(srcURL, pubKey string, incoming *pluginsdk.RegistryIndex, rawIndex, sigRaw []byte) {
	cachePath := m.officialRegistryCachePath(srcURL)
	if cachePath == "" || len(rawIndex) == 0 || len(sigRaw) == 0 {
		return
	}
	m.registryCacheMu.Lock()
	defer m.registryCacheMu.Unlock()

	// 并发防回退：若本地已存在合法验签且 updated_at 严格更新的磁盘缓存，不让较旧并发响应覆盖
	if incoming != nil {
		incomingTime := parseRegistryUpdatedAt(incoming.UpdatedAt)
		if !incomingTime.IsZero() {
			if existingIdx, ok := m.loadVerifiedOfficialDiskCache(srcURL, pubKey); ok {
				existingTime := parseRegistryUpdatedAt(existingIdx.UpdatedAt)
				if !existingTime.IsZero() && existingTime.After(incomingTime) {
					return
				}
			}
		}
	}

	cacheDir := filepath.Dir(cachePath)
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		m.logHost("WARN", "plugin", "创建官方插件索引缓存目录失败", map[string]any{"error": err.Error()})
		return
	}
	payload, err := json.Marshal(cachedRegistryEnvelope{
		URL:      normalizeRegistryURL(srcURL),
		RawJSON:  rawIndex,
		RawSig:   sigRaw,
		CachedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return
	}
	tmpF, err := os.CreateTemp(cacheDir, ".official-cache-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmpF.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmpF.Write(payload); err != nil {
		_ = tmpF.Close()
		return
	}
	if err := tmpF.Close(); err != nil {
		return
	}
	_ = os.Chmod(tmpPath, 0o644)
	if err := os.Rename(tmpPath, cachePath); err != nil {
		m.logHost("WARN", "plugin", "写入官方插件索引本地缓存失败", map[string]any{"error": err.Error()})
		return
	}
	cleanupTmp = false
}

func parseRegistryUpdatedAt(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	return time.Time{}
}

func (m *Manager) loadVerifiedOfficialDiskCache(srcURL, pubKey string) (*pluginsdk.RegistryIndex, bool) {
	cachePath := m.officialRegistryCachePath(srcURL)
	if cachePath == "" {
		return nil, false
	}
	st, err := os.Lstat(cachePath)
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > maxOfficialRegistryCacheBytes {
		return nil, false
	}
	f, err := os.Open(cachePath)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxOfficialRegistryCacheBytes+1))
	if err != nil || len(raw) == 0 || int64(len(raw)) > maxOfficialRegistryCacheBytes {
		return nil, false
	}
	var env cachedRegistryEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, false
	}
	if normalizeRegistryURL(env.URL) != normalizeRegistryURL(srcURL) || len(env.RawJSON) == 0 || len(env.RawSig) == 0 {
		return nil, false
	}
	if err := m.verifyOfficialRegistrySignature(pubKey, env.RawJSON, env.RawSig); err != nil {
		m.logHost("WARN", "plugin", "官方插件索引本地缓存验签失败，已忽略", map[string]any{"error": err.Error()})
		return nil, false
	}
	var idx pluginsdk.RegistryIndex
	if err := json.Unmarshal(env.RawJSON, &idx); err != nil {
		return nil, false
	}
	return &idx, true
}

func (m *Manager) loadBestOfficialFallback(src RegistrySource, pubKey string, isDefaultOfficial bool) (*pluginsdk.RegistryIndex, string, bool) {
	diskIdx, hasDisk := m.loadVerifiedOfficialDiskCache(src.URL, pubKey)

	var builtinIdx *pluginsdk.RegistryIndex
	hasBuiltin := false
	if isDefaultOfficial && len(builtinOfficialRegistryJSON) > 0 && len(builtinOfficialRegistrySig) > 0 {
		if err := m.verifyOfficialRegistrySignature(pubKey, builtinOfficialRegistryJSON, builtinOfficialRegistrySig); err == nil {
			var parsed pluginsdk.RegistryIndex
			if uErr := json.Unmarshal(builtinOfficialRegistryJSON, &parsed); uErr == nil {
				builtinIdx = &parsed
				hasBuiltin = true
			}
		}
	}

	if hasDisk && hasBuiltin {
		diskTime := parseRegistryUpdatedAt(diskIdx.UpdatedAt)
		builtinTime := parseRegistryUpdatedAt(builtinIdx.UpdatedAt)
		if !builtinTime.IsZero() && (diskTime.IsZero() || builtinTime.After(diskTime)) {
			return builtinIdx, "builtin_snapshot", true
		}
		return diskIdx, "disk_cache", true
	}
	if hasDisk {
		return diskIdx, "disk_cache", true
	}
	if hasBuiltin {
		return builtinIdx, "builtin_snapshot", true
	}
	return nil, "", false
}

func (m *Manager) fetchVerifiedRegistry(ctx context.Context, src RegistrySource, proxyPrefix string, verifiedMap map[string]pluginsdk.VerifiedPublisher) (*fetchedRegistry, error) {
	isOfficial := src.ID == officialRegistryID || src.Builtin
	isDefaultOfficial := isOfficial &&
		normalizeRegistryURL(src.URL) == normalizeRegistryURL(DefaultOfficialRegistryURL)

	pubKey := strings.TrimSpace(src.PublicKey)
	if pubKey == "" {
		pubKey = strings.TrimSpace(m.cfg.OfficialPublicKey)
	}

	rawIndex, viaProxy, err := m.fetchRegistryBytes(ctx, src.URL, proxyPrefix)
	if err != nil {
		if isOfficial {
			if fallbackIdx, fallbackSrc, ok := m.loadBestOfficialFallback(src, pubKey, isDefaultOfficial); ok {
				m.logHost("WARN", "plugin", "远端拉取官方插件索引失败，已回退本地验签快照", map[string]any{
					"fallback_source": fallbackSrc,
					"updated_at":      fallbackIdx.UpdatedAt,
					"error":           err.Error(),
				})
				return &fetchedRegistry{
					source:          src,
					index:           fallbackIdx,
					trustLevel:      pluginsdk.TrustLevelOfficial,
					publisher:       "MoviePilot Official",
					verified:        true,
					fetchedViaProxy: false,
				}, nil
			}
		}
		return nil, fmt.Errorf("拉取插件源 %s 失败: %w", src.ID, err)
	}

	var idx pluginsdk.RegistryIndex
	if err := json.Unmarshal(rawIndex, &idx); err != nil {
		if isOfficial {
			if fallbackIdx, fallbackSrc, ok := m.loadBestOfficialFallback(src, pubKey, isDefaultOfficial); ok {
				m.logHost("WARN", "plugin", "远端官方插件索引响应非法 JSON（可能被代理或门户拦截），已回退本地验签快照", map[string]any{
					"fallback_source": fallbackSrc,
					"updated_at":      fallbackIdx.UpdatedAt,
					"error":           err.Error(),
				})
				return &fetchedRegistry{
					source:          src,
					index:           fallbackIdx,
					trustLevel:      pluginsdk.TrustLevelOfficial,
					publisher:       "MoviePilot Official",
					verified:        true,
					fetchedViaProxy: false,
				}, nil
			}
		}
		return nil, fmt.Errorf("解析插件源 %s registry.json 失败: %w", src.ID, err)
	}

	res := &fetchedRegistry{
		source:          src,
		index:           &idx,
		trustLevel:      pluginsdk.TrustLevelCommunity,
		fetchedViaProxy: viaProxy,
	}

	// 判断是否需要 ed25519 验签（official 强制使用内置公钥，命中 verified_publishers 强制使用对应作者公钥）
	if isOfficial {
		sigURL := src.URL + ".sig"
		sigRaw, sigViaProxy, sigErr := m.fetchRegistryBytes(ctx, sigURL, proxyPrefix)
		if sigErr != nil {
			if fallbackIdx, fallbackSrc, ok := m.loadBestOfficialFallback(src, pubKey, isDefaultOfficial); ok {
				m.logHost("WARN", "plugin", "远端拉取官方插件索引签名失败，已回退本地验签快照", map[string]any{
					"fallback_source": fallbackSrc,
					"updated_at":      fallbackIdx.UpdatedAt,
					"error":           sigErr.Error(),
				})
				return &fetchedRegistry{
					source:          src,
					index:           fallbackIdx,
					trustLevel:      pluginsdk.TrustLevelOfficial,
					publisher:       "MoviePilot Official",
					verified:        true,
					fetchedViaProxy: false,
				}, nil
			}
			return nil, fmt.Errorf("官方源缺少签名文件 registry.json.sig: %w", sigErr)
		}
		if sigViaProxy {
			res.fetchedViaProxy = true
		}
		if verifyErr := m.verifyOfficialRegistrySignature(pubKey, rawIndex, sigRaw); verifyErr != nil {
			return nil, fmt.Errorf("官方源签名校验失败: %w", verifyErr)
		}
		// 仅在远端索引与签名均验签通过后，原子落盘持久化缓存，确保离线/受限网络优先回退最新已验签索引
		m.saveVerifiedOfficialRegistryCache(src.URL, pubKey, &idx, rawIndex, sigRaw)
		res.trustLevel = pluginsdk.TrustLevelOfficial
		res.publisher = "MoviePilot Official"
		res.verified = true
		return res, nil
	}

	normURL := normalizeRegistryURL(src.URL)
	if pub, ok := verifiedMap[normURL]; ok {
		sigURL := src.URL + ".sig"
		sigRaw, sigViaProxy, sigErr := m.fetchRegistryBytes(ctx, sigURL, proxyPrefix)
		if sigErr != nil {
			return nil, fmt.Errorf("认证作者源 %s 缺少签名文件 registry.json.sig: %w", pub.Name, sigErr)
		}
		if sigViaProxy {
			res.fetchedViaProxy = true
		}
		if err := VerifyEd25519Signature(pub.PublicKey, rawIndex, sigRaw); err != nil {
			return nil, fmt.Errorf("认证作者源 %s 签名校验失败: %w", pub.Name, err)
		}
		res.trustLevel = pluginsdk.TrustLevelVerified
		res.publisher = pub.Name
		res.verified = true
		return res, nil
	}

	return res, nil
}

func normalizeRegistryURL(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

func (m *Manager) loadAllRegistriesWithVerifiedMap(ctx context.Context) (sources []RegistrySource, proxyPrefix string, verifiedMap map[string]pluginsdk.VerifiedPublisher, officialFetched *fetchedRegistry, officialErr error, listErr error) {
	var explicitProxy string
	sources, explicitProxy, listErr = m.ListRegistries(ctx)
	if listErr != nil {
		return nil, "", nil, nil, nil, listErr
	}
	proxyPrefix, _ = m.resolveEffectiveDownloadProxy(ctx, explicitProxy)
	verifiedMap = make(map[string]pluginsdk.VerifiedPublisher)
	for _, src := range sources {
		if src.ID == officialRegistryID && src.Enabled {
			officialFetched, officialErr = m.fetchVerifiedRegistry(ctx, src, proxyPrefix, nil)
			if officialErr == nil && officialFetched != nil && officialFetched.index != nil {
				for _, vp := range officialFetched.index.VerifiedPublishers {
					if vp.RegistryURL != "" && vp.PublicKey != "" {
						verifiedMap[normalizeRegistryURL(vp.RegistryURL)] = vp
					}
				}
			}
			break
		}
	}
	return sources, proxyPrefix, verifiedMap, officialFetched, officialErr, nil
}

// FetchCatalog 聚合拉取全部已启用插件源目录，判定信任等级、核心版本兼容性与可升级标记。
func (m *Manager) FetchCatalog(ctx context.Context) (*CatalogResponse, error) {
	platformKey, platErr := CurrentPlatformKey()
	if platErr != nil {
		platformKey = runtime.GOOS + "/" + runtime.GOARCH
	}

	sources, proxyPrefix, verifiedMap, officialFetched, officialErr, listErr := m.loadAllRegistriesWithVerifiedMap(ctx)
	if listErr != nil {
		return nil, listErr
	}

	installed := make(map[string]PluginDetail)
	for _, d := range m.ListPluginDetails() {
		installed[d.ID] = d
	}

	resp := &CatalogResponse{
		Platform:      platformKey,
		CoreVersion:   m.cfg.CoreVersion,
		DownloadProxy: proxyPrefix,
		Registries:    make([]RegistryFetchStatus, 0, len(sources)),
		Plugins:       make([]CatalogPluginItem, 0),
	}

	for _, src := range sources {
		if !src.Enabled {
			continue
		}
		var fetched *fetchedRegistry
		var err error
		if src.ID == officialRegistryID {
			fetched, err = officialFetched, officialErr
		} else {
			fetched, err = m.fetchVerifiedRegistry(ctx, src, proxyPrefix, verifiedMap)
		}
		if err != nil {
			trust := pluginsdk.TrustLevelCommunity
			if src.ID == officialRegistryID {
				trust = pluginsdk.TrustLevelOfficial
			}
			resp.Registries = append(resp.Registries, RegistryFetchStatus{
				RegistryID:   src.ID,
				RegistryName: src.Name,
				URL:          src.URL,
				TrustLevel:   trust,
				Error:        err.Error(),
			})
			continue
		}

		resp.Registries = append(resp.Registries, RegistryFetchStatus{
			RegistryID:      src.ID,
			RegistryName:    src.Name,
			URL:             src.URL,
			TrustLevel:      fetched.trustLevel,
			FetchedViaProxy: fetched.fetchedViaProxy,
			Verified:        fetched.verified,
			PluginCount:     len(fetched.index.Plugins),
		})

		for _, rp := range fetched.index.Plugins {
			compat, compatReason := checkRegistryPluginCompat(rp, m.cfg.CoreVersion)
			_, platOK := rp.Artifacts[platformKey]
			inst, hasInst := installed[rp.ID]
			upgradable := false
			instVer := ""
			if hasInst {
				instVer = inst.Version
				cmp, cErr := pluginsdk.CompareSemver(rp.Version, inst.Version)
				if cErr != nil {
					m.logHost("WARN", "plugin:"+rp.ID, "插件版本号 SemVer 解析或比较失败，无法判定升级状态", map[string]any{
						"registry_id":       src.ID,
						"remote_version":    rp.Version,
						"installed_version": inst.Version,
						"error":             cErr.Error(),
					})
					if compat {
						compat = false
						compatReason = fmt.Sprintf("版本号非法无法比较: %v", cErr)
					}
				} else if cmp > 0 {
					upgradable = true
				}
			}
			resp.Plugins = append(resp.Plugins, CatalogPluginItem{
				RegistryPlugin:    rp,
				RegistryID:        src.ID,
				RegistryName:      src.Name,
				TrustLevel:        fetched.trustLevel,
				Publisher:         fetched.publisher,
				FetchedViaProxy:   fetched.fetchedViaProxy,
				Compatible:        compat,
				CompatReason:      compatReason,
				PlatformSupported: platOK,
				Installed:         hasInst,
				InstalledVersion:  instVer,
				Upgradable:        upgradable,
				PermissionRisks:   pluginsdk.DescribePermissions(rp.Permissions),
			})
		}
	}

	return resp, nil
}

func checkRegistryPluginCompat(rp pluginsdk.RegistryPlugin, coreVersion string) (bool, string) {
	if rp.APIVersion != pluginsdk.CurrentAPIVersion {
		return false, fmt.Sprintf("不支持的 api_version: %d（仅支持 %d）", rp.APIVersion, pluginsdk.CurrentAPIVersion)
	}
	if _, err := pluginsdk.ParseSemver(rp.Version); err != nil {
		return false, fmt.Sprintf("插件版本号不是合法 SemVer (%q): %v", rp.Version, err)
	}
	rt := strings.ToLower(strings.TrimSpace(rp.Runtime))
	if rt != "" && rt != pluginsdk.RuntimeBinary {
		return false, fmt.Sprintf("不支持的 runtime: %s", rp.Runtime)
	}
	for _, h := range rp.Hooks {
		h = strings.TrimSpace(h)
		if h != "" && !pluginsdk.IsKnownHook(h) {
			return false, fmt.Sprintf("当前核心版本暂不支持插件声明的 Hook %q，请先升级核心后再安装", h)
		}
	}
	return pluginsdk.IsCoreVersionCompatible(coreVersion, rp.MinCoreVersion, rp.MaxCoreVersion)
}

// ---------------- C2: 预检、安装、升级、本地导入、回滚、卸载 ----------------

// InspectInstall 在真正下载安装前检查源内目标插件的 API 版本、核心兼容性、平台产物、缺失依赖与权限新增差异。
func (m *Manager) InspectInstall(ctx context.Context, req InspectInstallRequest) (*InstallInspection, error) {
	platformKey, err := CurrentPlatformKey()
	if err != nil {
		return nil, err
	}
	fetched, rp, err := m.resolveRegistryPlugin(ctx, req.RegistryID, req.PluginID)
	if err != nil {
		return nil, err
	}
	return m.buildInspection(ctx, fetched.source.ID, fetched.trustLevel, fetched.publisher, fetched.fetchedViaProxy, rp, platformKey), nil
}

// InspectArchive 预检本地上传的 .tar.gz / .zip 插件包（安全解压至临时目录并做全部校验，信任等级固定为 community）。
func (m *Manager) InspectArchive(ctx context.Context, archivePath, origFilename string) (*InstallInspection, error) {
	platformKey, err := CurrentPlatformKey()
	if err != nil {
		return nil, err
	}
	stageDir, err := os.MkdirTemp("", "mp-plugin-inspect-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stageDir)

	if err := SafeExtractArchive(archivePath, origFilename, stageDir, MaxArchiveExtractBytes, MaxArchiveExtractFiles); err != nil {
		return nil, err
	}
	manifest, err := pluginsdk.LoadManifestFile(filepath.Join(stageDir, "manifest.yaml"))
	if err != nil {
		return nil, err
	}
	binPath := filepath.Join(stageDir, filepath.FromSlash(manifest.Binary))
	if err := VerifyBinaryArchHeader(binPath, runtime.GOOS, runtime.GOARCH); err != nil {
		return nil, err
	}
	sha, _ := ComputeFileSHA256(archivePath)
	var size int64
	if st, sErr := os.Stat(archivePath); sErr == nil {
		size = st.Size()
	}

	rp := pluginsdk.RegistryPlugin{
		ID:             manifest.ID,
		Name:           manifest.Name,
		Version:        manifest.Version,
		APIVersion:     manifest.APIVersion,
		Runtime:        manifest.Runtime,
		Description:    manifest.Description,
		Author:         manifest.Author,
		MinCoreVersion: manifest.MinCoreVersion,
		MaxCoreVersion: manifest.MaxCoreVersion,
		Permissions:    manifest.Permissions,
		Hooks:          manifest.Hooks,
		Requires:       manifest.Requires,
		Artifacts: map[string]pluginsdk.RegistryArtifact{
			platformKey: {SHA256: sha, Size: size},
		},
	}
	return m.buildInspection(ctx, "local-upload", pluginsdk.TrustLevelCommunity, manifest.Author, false, rp, platformKey), nil
}

func (m *Manager) buildInspection(
	ctx context.Context,
	registryID, trustLevel, publisher string,
	viaProxy bool,
	rp pluginsdk.RegistryPlugin,
	platformKey string,
) *InstallInspection {
	compat, compatReason := checkRegistryPluginCompat(rp, m.cfg.CoreVersion)
	art, platOK := rp.Artifacts[platformKey]
	if !platOK && compat {
		compat = false
		compatReason = fmt.Sprintf("该插件未提供当前平台 (%s) 的构建产物", platformKey)
	}

	existing := m.findPlugin(rp.ID)
	isUpgrade := existing != nil
	installedVer := ""
	if existing != nil {
		installedVer = existing.getManifest().Version
	}

	added, removed, currentGranted := m.ComputePermissionDiff(ctx, rp.ID, rp.Permissions)
	_, missingBins := probeRequiredBinaries("", rp.Requires.Binaries)

	rt := rp.Runtime
	if rt == "" {
		rt = pluginsdk.RuntimeBinary
	}

	return &InstallInspection{
		PluginID:           rp.ID,
		Name:               rp.Name,
		Version:            rp.Version,
		APIVersion:         rp.APIVersion,
		Runtime:            rt,
		Description:        rp.Description,
		Author:             rp.Author,
		TrustLevel:         trustLevel,
		Publisher:          publisher,
		RegistryID:         registryID,
		FetchedViaProxy:    viaProxy,
		Compatible:         compat,
		CompatReason:       compatReason,
		IsUpgrade:          isUpgrade,
		InstalledVersion:   installedVer,
		Permissions:        append([]string(nil), rp.Permissions...),
		PermissionRisks:    pluginsdk.DescribePermissions(rp.Permissions),
		AddedPermissions:   added,
		AddedRisks:         pluginsdk.DescribePermissions(added),
		RemovedPermissions: removed,
		CurrentGranted:     currentGranted,
		RequiresBinaries:   append([]string(nil), rp.Requires.Binaries...),
		MissingBinaries:    missingBins,
		Platform:           platformKey,
		PlatformSupported:  platOK,
		ArtifactSHA256:     art.SHA256,
		ArtifactSize:       art.Size,
	}
}

func (m *Manager) resolveRegistryPlugin(ctx context.Context, registryID, pluginID string) (*fetchedRegistry, pluginsdk.RegistryPlugin, error) {
	regID := strings.TrimSpace(registryID)
	if regID == "" {
		regID = officialRegistryID
	}
	pid := strings.TrimSpace(pluginID)
	if pid == "" {
		return nil, pluginsdk.RegistryPlugin{}, errors.New("plugin_id 不能为空")
	}
	sources, proxyPrefix, verifiedMap, officialFetched, officialErr, listErr := m.loadAllRegistriesWithVerifiedMap(ctx)
	if listErr != nil {
		return nil, pluginsdk.RegistryPlugin{}, listErr
	}
	var targetSrc *RegistrySource
	for i := range sources {
		if sources[i].ID == regID {
			targetSrc = &sources[i]
			break
		}
	}
	if targetSrc == nil {
		return nil, pluginsdk.RegistryPlugin{}, fmt.Errorf("未找到插件源: %s", regID)
	}
	var fetched *fetchedRegistry
	var err error
	if targetSrc.ID == officialRegistryID {
		fetched, err = officialFetched, officialErr
	} else {
		fetched, err = m.fetchVerifiedRegistry(ctx, *targetSrc, proxyPrefix, verifiedMap)
	}
	if err != nil {
		return nil, pluginsdk.RegistryPlugin{}, err
	}
	for _, rp := range fetched.index.Plugins {
		if rp.ID == pid {
			return fetched, rp, nil
		}
	}
	return nil, pluginsdk.RegistryPlugin{}, fmt.Errorf("插件源 %s 中未找到插件 %s", regID, pid)
}

// Install 从去中心化源下载、校验并原子安装或升级插件：
// 权限确认完整覆盖 -> 按 GOOS/GOARCH 下载 -> sha256 校验 -> 安全解压 -> manifest 一致性复核 ->
// ELF/Mach-O 架构头校验 -> 停旧版并备份最近 2 版 -> 原子替换 -> 握手启动（失败自动回滚）-> 写入授权快照。
func (m *Manager) Install(ctx context.Context, req InstallRequest) (*PluginDetail, error) {
	if err := m.beginLifecycleOp(); err != nil {
		return nil, err
	}
	defer m.endLifecycleOp()

	if pid := strings.TrimSpace(req.PluginID); pid != "" {
		flightKey, ok := m.tryAcquireInstallFlight(pid)
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrPluginInstallInProgress, pid)
		}
		defer m.releaseInstallFlight(flightKey)
	}
	platformKey, err := CurrentPlatformKey()
	if err != nil {
		return nil, err
	}
	fetched, rp, err := m.resolveRegistryPlugin(ctx, req.RegistryID, req.PluginID)
	if err != nil {
		return nil, err
	}
	compat, reason := checkRegistryPluginCompat(rp, m.cfg.CoreVersion)
	if !compat {
		return nil, fmt.Errorf("插件不兼容: %s", reason)
	}
	art, ok := rp.Artifacts[platformKey]
	if !ok || strings.TrimSpace(art.URL) == "" {
		return nil, fmt.Errorf("插件 %s 未提供当前平台 %s 的安装包", rp.ID, platformKey)
	}
	if err := ensurePermissionsCovered(rp.Permissions, req.ConfirmedPermissions); err != nil {
		return nil, err
	}

	// 下载安装包（安装包允许走 PluginDownloadProxy，下载后严格按索引中的 sha256 验真）
	proxyPrefix := m.GetDownloadProxy(ctx)
	dlURL := art.URL
	if proxyPrefix != "" {
		dlURL = applyDownloadProxy(proxyPrefix, art.URL)
	}
	tmpArchive, err := m.downloadArtifactToTemp(ctx, dlURL, art.URL)
	if err != nil {
		return nil, fmt.Errorf("下载插件包失败: %w", err)
	}
	defer os.Remove(tmpArchive)

	if err := VerifyFileSHA256(tmpArchive, art.SHA256); err != nil {
		return nil, err
	}

	meta := InstalledPluginMeta{
		PluginID:        rp.ID,
		TrustLevel:      fetched.trustLevel,
		RegistryID:      fetched.source.ID,
		RegistryURL:     fetched.source.URL,
		Publisher:       fetched.publisher,
		FetchedViaProxy: fetched.fetchedViaProxy,
		InstalledAt:     time.Now().UTC().Format(time.RFC3339),
		InstalledBy:     nonEmptyStr(req.Actor, m.cfg.Superuser),
	}
	return m.installExtractedArchive(ctx, tmpArchive, art.URL, rp.ID, rp.Version, req.ConfirmedPermissions, meta, true)
}

// InstallFromArchive 从本地上传的 .tar.gz / .zip 归档安装插件（信任等级固定为 community）。
func (m *Manager) InstallFromArchive(ctx context.Context, archivePath, origFilename string, confirmedPerms []string, actor string) (*PluginDetail, error) {
	if err := m.beginLifecycleOp(); err != nil {
		return nil, err
	}
	defer m.endLifecycleOp()

	if _, err := CurrentPlatformKey(); err != nil {
		return nil, err
	}
	meta := InstalledPluginMeta{
		TrustLevel:  pluginsdk.TrustLevelCommunity,
		RegistryID:  "local-upload",
		InstalledAt: time.Now().UTC().Format(time.RFC3339),
		InstalledBy: nonEmptyStr(actor, m.cfg.Superuser),
	}
	return m.installExtractedArchive(ctx, archivePath, origFilename, "", "", confirmedPerms, meta, false)
}

func (m *Manager) downloadArtifactToTemp(ctx context.Context, primaryURL, fallbackURL string) (string, error) {
	tryDownload := func(u string) (string, error) {
		if m.shouldEnforceExternalSSRF() {
			if err := validateExternalFetchURL(ctx, u); err != nil {
				return "", fmt.Errorf("安全拦截: %w", err)
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("User-Agent", "MoviePilot-Neo-Go/"+m.cfg.CoreVersion)
		resp, err := m.httpClient(ctx).Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		tmpF, err := os.CreateTemp("", "mp-plugin-dl-*")
		if err != nil {
			return "", err
		}
		tmpPath := tmpF.Name()
		n, err := io.Copy(tmpF, io.LimitReader(resp.Body, MaxArchiveExtractBytes+1))
		closeErr := tmpF.Close()
		if err != nil || closeErr != nil {
			_ = os.Remove(tmpPath)
			if err != nil {
				return "", err
			}
			return "", closeErr
		}
		if n > MaxArchiveExtractBytes {
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("安装包大小超过上限 (%d MB)", MaxArchiveExtractBytes/(1024*1024))
		}
		return tmpPath, nil
	}

	p, err := tryDownload(primaryURL)
	if err == nil {
		return p, nil
	}
	if fallbackURL != "" && fallbackURL != primaryURL {
		if p2, err2 := tryDownload(fallbackURL); err2 == nil {
			return p2, nil
		}
	}
	return "", err
}

func (m *Manager) installExtractedArchive(
	ctx context.Context,
	archivePath, origName string,
	expectedID, expectedVersion string,
	confirmedPerms []string,
	meta InstalledPluginMeta,
	flightPreAcquired bool,
) (*PluginDetail, error) {
	if strings.TrimSpace(m.cfg.PluginsDir) == "" {
		return nil, errors.New("未配置 PluginsDir，无法安装插件")
	}
	if err := os.MkdirAll(m.cfg.PluginsDir, 0o755); err != nil {
		return nil, err
	}

	// 1. 先在 PluginsDir 同分区创建 staging 目录，保证后续 os.Rename 原子替换
	stageDir, err := os.MkdirTemp(m.cfg.PluginsDir, ".staging-*")
	if err != nil {
		return nil, fmt.Errorf("创建插件安装临时目录失败: %w", err)
	}
	cleanupStage := true
	defer func() {
		if cleanupStage {
			_ = os.RemoveAll(stageDir)
		}
	}()

	if err := SafeExtractArchive(archivePath, origName, stageDir, MaxArchiveExtractBytes, MaxArchiveExtractFiles); err != nil {
		return nil, err
	}

	manifest, err := pluginsdk.LoadManifestFile(filepath.Join(stageDir, "manifest.yaml"))
	if err != nil {
		return nil, fmt.Errorf("安装包内 manifest.yaml 校验失败: %w", err)
	}
	if expectedID != "" && manifest.ID != expectedID {
		return nil, fmt.Errorf("安全拦截：包内 manifest.id (%s) 与源索引 (%s) 不一致", manifest.ID, expectedID)
	}
	if expectedVersion != "" && manifest.Version != expectedVersion {
		return nil, fmt.Errorf("安全拦截：包内 manifest.version (%s) 与源索引 (%s) 不一致", manifest.Version, expectedVersion)
	}
	if ok, reason := pluginsdk.IsCoreVersionCompatible(m.cfg.CoreVersion, manifest.MinCoreVersion, manifest.MaxCoreVersion); !ok {
		return nil, fmt.Errorf("插件核心版本不兼容: %s", reason)
	}
	// 用户确认的权限集合必须完整覆盖包内真实 manifest.yaml 声明的全部权限
	if err := ensurePermissionsCovered(manifest.Permissions, confirmedPerms); err != nil {
		return nil, err
	}

	binPath := filepath.Join(stageDir, filepath.FromSlash(manifest.Binary))
	if err := VerifyBinaryArchHeader(binPath, runtime.GOOS, runtime.GOARCH); err != nil {
		return nil, err
	}
	if err := os.Chmod(binPath, 0o755); err != nil {
		return nil, fmt.Errorf("设置插件二进制可执行权限失败: %w", err)
	}

	meta.PluginID = manifest.ID
	if meta.Publisher == "" {
		meta.Publisher = manifest.Author
	}

	// BUG-245：安装前校验 storage_namespace 唯一归属，禁止不同插件声明相同命名空间
	if err := m.checkNamespaceConflict(manifest.ID, manifest.StorageNamespace); err != nil {
		return nil, err
	}

	// 2. 单飞与每插件统一生命周期锁：防止并发安装/升级/启停/卸载同一插件发生竞态
	if !flightPreAcquired {
		flightKey, ok := m.tryAcquireInstallFlight(manifest.ID)
		if !ok {
			return nil, fmt.Errorf("%w: %s", ErrPluginInstallInProgress, manifest.ID)
		}
		defer m.releaseInstallFlight(flightKey)
	}
	if prev := m.findPlugin(manifest.ID); prev != nil {
		m.cancelPluginStarting(prev)
	}
	opLock := m.pluginOpLock(manifest.ID)
	opLock.Lock()
	defer opLock.Unlock()

	if m.isClosed() {
		return nil, ErrManagerClosed
	}
	// 拿到锁后再次复核 storage_namespace 冲突
	if err := m.checkNamespaceConflict(manifest.ID, manifest.StorageNamespace); err != nil {
		return nil, err
	}

	targetDir := filepath.Join(m.cfg.PluginsDir, manifest.ID)
	var (
		oldDir            string
		oldVersion        string
		oldBackupPath     string
		oldGrantRec       *PluginGrantRecord
		hadOldGrant       bool
		oldMetaRec        *InstalledPluginMeta
		hadOldMeta        bool
		oldMemGrant       *PluginGrantRecord
		oldMemMeta        InstalledPluginMeta
		oldManifest       pluginsdk.Manifest
		hasOldManifest    bool
		oldWasRunning     bool
		hadExisting       bool
		backupMovedOldDir bool
		dirSwapped        bool
		grantWritten      bool
		metaWritten       bool
		memUpdated        bool
		updatedMP         *managedPlugin
	)

	if existing := m.findPlugin(manifest.ID); existing != nil {
		hadExisting = true
		existing.mu.RLock()
		oldDir = existing.dir
		oldManifest = existing.manifest
		hasOldManifest = true
		oldVersion = existing.manifest.Version
		oldWasRunning = existing.state == StateRunning && existing.runtime != nil
		if existing.grants != nil {
			cp := *existing.grants
			cp.Granted = append([]string(nil), existing.grants.Granted...)
			oldMemGrant = &cp
		}
		oldMemMeta = existing.meta
		existing.mu.RUnlock()

		var gErr, mErr error
		oldGrantRec, hadOldGrant, gErr = m.loadGrantRecord(ctx, manifest.ID)
		if gErr != nil {
			return nil, fmt.Errorf("升级前读取旧授权记录失败，中止升级: %w", gErr)
		}
		oldMetaRec, hadOldMeta, mErr = m.loadPluginMeta(ctx, manifest.ID)
		if mErr != nil {
			return nil, fmt.Errorf("升级前读取旧元数据失败，中止升级: %w", mErr)
		}
		m.stopPluginLocked(ctx, existing)
	} else if st, sErr := os.Stat(targetDir); sErr == nil && st.IsDir() {
		hadExisting = true
		oldDir = targetDir
		if oldM, mErr := pluginsdk.LoadManifestFile(filepath.Join(targetDir, "manifest.yaml")); mErr == nil {
			oldManifest = *oldM
			hasOldManifest = true
			oldVersion = oldM.Version
		}
		var gErr, mErr error
		oldGrantRec, hadOldGrant, gErr = m.loadGrantRecord(ctx, manifest.ID)
		if gErr != nil {
			return nil, fmt.Errorf("升级前读取旧授权记录失败，中止升级: %w", gErr)
		}
		oldMetaRec, hadOldMeta, mErr = m.loadPluginMeta(ctx, manifest.ID)
		if mErr != nil {
			return nil, fmt.Errorf("升级前读取旧元数据失败，中止升级: %w", mErr)
		}
	}

	// BUG-213：统一幂等安装/升级事务补偿函数，确保目录替换、授权/元数据写、内存更新与启动任一失败均完整回滚。
	compensated := false
	compensate := func(cause error) error {
		if compensated {
			return cause
		}
		compensated = true
		var compErrs []error

		if memUpdated && updatedMP != nil {
			m.stopPluginLocked(ctx, updatedMP)
		}
		if dirSwapped {
			if err := os.RemoveAll(targetDir); err != nil {
				compErrs = append(compErrs, fmt.Errorf("清理失败的新版目录失败: %w", err))
			}
		}

		if hadExisting {
			restoreDir := oldDir
			if restoreDir == "" {
				restoreDir = targetDir
			}
			if (backupMovedOldDir || dirSwapped) && oldBackupPath != "" {
				if err := copyOrMoveDir(oldBackupPath, restoreDir); err != nil {
					compErrs = append(compErrs, fmt.Errorf("恢复旧版插件目录失败: %w", err))
				}
			}
			if grantWritten {
				if hadOldGrant && oldGrantRec != nil {
					if err := m.saveGrantRecord(context.Background(), oldGrantRec); err != nil {
						compErrs = append(compErrs, fmt.Errorf("恢复旧版授权记录失败: %w", err))
					}
				} else {
					if err := m.deleteGrantRecord(context.Background(), manifest.ID); err != nil {
						compErrs = append(compErrs, fmt.Errorf("清理部分写入的新版授权记录失败: %w", err))
					}
				}
			}
			if metaWritten {
				if hadOldMeta && oldMetaRec != nil {
					if err := m.savePluginMeta(context.Background(), oldMetaRec); err != nil {
						compErrs = append(compErrs, fmt.Errorf("恢复旧版元数据失败: %w", err))
					}
				} else {
					if err := m.deletePluginMeta(context.Background(), manifest.ID); err != nil {
						compErrs = append(compErrs, fmt.Errorf("清理部分写入的新版元数据失败: %w", err))
					}
				}
			}
			var restoredManifest pluginsdk.Manifest
			manifestOK := false
			if restoredM, mErr := pluginsdk.LoadManifestFile(filepath.Join(restoreDir, "manifest.yaml")); mErr == nil {
				restoredManifest = *restoredM
				manifestOK = true
			} else if hasOldManifest {
				restoredManifest = oldManifest
				manifestOK = true
			}
			if manifestOK {
				restoreGrant := oldGrantRec
				if restoreGrant == nil {
					restoreGrant = oldMemGrant
				}
				restoreMeta := oldMemMeta
				if oldMetaRec != nil {
					restoreMeta = *oldMetaRec
				}
				restoredMP, rErr := m.registerOrUpdateManagedPlugin(restoreDir, restoredManifest, restoreGrant, restoreMeta)
				if rErr != nil {
					compErrs = append(compErrs, fmt.Errorf("恢复旧版内存状态失败: %w", rErr))
				} else if oldWasRunning {
					if sErr := m.startPluginLocked(context.Background(), restoredMP); sErr != nil && !errors.Is(sErr, ErrMissingDependencies) {
						compErrs = append(compErrs, fmt.Errorf("重启旧版插件失败: %w", sErr))
					}
				}
			}
		} else {
			m.removePluginFromMemory(manifest.ID)
			if grantWritten {
				if err := m.deleteGrantRecord(context.Background(), manifest.ID); err != nil {
					compErrs = append(compErrs, fmt.Errorf("清理首次安装残留授权记录失败: %w", err))
				}
			}
			if metaWritten {
				if err := m.deletePluginMeta(context.Background(), manifest.ID); err != nil {
					compErrs = append(compErrs, fmt.Errorf("清理首次安装残留元数据失败: %w", err))
				}
			}
		}

		if len(compErrs) > 0 {
			m.logHost("ERROR", "plugin:"+manifest.ID, "安装/升级失败且回滚补偿出现部分错误", map[string]any{
				"cause":      cause.Error(),
				"comp_error": errors.Join(compErrs...).Error(),
			})
			return fmt.Errorf("%w（补偿恢复部分失败: %v）", cause, errors.Join(compErrs...))
		}
		return cause
	}

	// 3. 若存在旧版，移入 <CONFIG_DIR>/plugin_backups/<id>/<oldVer>/（保留最近 2 版）
	if hadExisting && oldDir != "" {
		if oldVersion == "" {
			oldVersion = "prev-" + time.Now().Format("20060102150405")
		}
		backupDir, bErr := m.backupPluginDir(manifest.ID, oldVersion, oldDir)
		if bErr != nil {
			if oldWasRunning {
				if cur := m.findPlugin(manifest.ID); cur != nil {
					_ = m.startPluginLocked(context.Background(), cur)
				}
			}
			return nil, fmt.Errorf("备份旧版插件失败: %w", bErr)
		}
		oldBackupPath = backupDir
		backupMovedOldDir = true
	}

	// 若旧目录与标准目标目录不同名且 targetDir 仍存在，清理残留
	if targetDir != oldDir {
		_ = os.RemoveAll(targetDir)
	}

	// 4. 原子替换目标目录
	if err := os.Rename(stageDir, targetDir); err != nil {
		return nil, compensate(fmt.Errorf("原子替换插件目录失败: %w", err))
	}
	cleanupStage = false
	dirSwapped = true

	// 5. 写入新授权快照与信任元数据（任一失败均自动事务补偿）
	newGrant := &PluginGrantRecord{
		PluginID:  manifest.ID,
		Version:   manifest.Version,
		Granted:   append([]string(nil), manifest.Permissions...),
		GrantedAt: time.Now().UTC().Format(time.RFC3339),
		GrantedBy: meta.InstalledBy,
	}
	if err := m.saveGrantRecord(ctx, newGrant); err != nil {
		return nil, compensate(fmt.Errorf("写入插件授权记录失败: %w", err))
	}
	grantWritten = true

	if err := m.savePluginMeta(ctx, &meta); err != nil {
		return nil, compensate(fmt.Errorf("写入插件元数据失败: %w", err))
	}
	metaWritten = true

	// 6. 注册/更新内存对象并执行真实拉起握手验证
	mpNew, regErr := m.registerOrUpdateManagedPlugin(targetDir, *manifest, newGrant, meta)
	if regErr != nil {
		return nil, compensate(fmt.Errorf("注册插件内存状态失败: %w", regErr))
	}
	updatedMP = mpNew
	memUpdated = true

	startErr := m.startPluginLocked(ctx, mpNew)
	if startErr != nil && !errors.Is(startErr, ErrMissingDependencies) {
		m.logHost("ERROR", "plugin:"+manifest.ID, "新版插件握手启动失败，触发自动回滚", map[string]any{
			"version": manifest.Version,
			"error":   startErr.Error(),
		})
		return nil, compensate(fmt.Errorf("插件 %s v%s 启动握手失败，已自动回滚: %w", manifest.ID, manifest.Version, startErr))
	}

	m.pruneBackups(manifest.ID, maxBackupVersions)
	m.notifyLifecycle(manifest.ID, "installed")

	detail := m.GetPluginDetail(manifest.ID)
	if detail == nil {
		return nil, fmt.Errorf("插件 %s 安装后状态异常", manifest.ID)
	}
	return detail, nil
}

// Rollback 将指定插件回滚到 <CONFIG_DIR>/plugin_backups/<id>/ 中的指定版本或最近上一版本。
// BUG-248：保留当前版本临时回退点至回滚版本成功启动，任意环节失败自动恢复当前版本目录、内存与运行态。
func (m *Manager) Rollback(ctx context.Context, pluginID, targetVersion string) (*PluginDetail, error) {
	if err := m.beginLifecycleOp(); err != nil {
		return nil, err
	}
	defer m.endLifecycleOp()

	rawID := strings.TrimSpace(pluginID)
	if err := ValidatePluginID(rawID); err != nil {
		return nil, err
	}
	mp := m.findPlugin(rawID)
	if mp == nil {
		return nil, fmt.Errorf("未找到已安装插件: %s", rawID)
	}
	canonicalID := mp.getManifest().ID
	if err := ValidatePluginID(canonicalID); err != nil {
		return nil, err
	}

	m.cancelPluginStarting(mp)
	opLock := m.pluginOpLock(canonicalID)
	opLock.Lock()
	defer opLock.Unlock()

	if m.isClosed() {
		return nil, ErrManagerClosed
	}
	mp = m.findPlugin(canonicalID)
	if mp == nil {
		return nil, fmt.Errorf("未找到已安装插件: %s", rawID)
	}

	backups, err := m.ListBackups(canonicalID)
	if err != nil || len(backups) == 0 {
		return nil, fmt.Errorf("插件 %s 没有可回滚的历史备份版本", canonicalID)
	}
	chosen := backups[0].Version
	if tv := strings.TrimSpace(targetVersion); tv != "" {
		if strings.Contains(tv, "/") || strings.Contains(tv, "\\") || domain.HasDotDotSegment(tv) || tv == "." || tv == ".." {
			return nil, errors.New("非法的备份版本号")
		}
		found := false
		for _, b := range backups {
			if b.Version == tv {
				chosen = b.Version
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("未找到插件 %s 的备份版本 %s", canonicalID, tv)
		}
	}

	backupsRoot, err := filepath.Abs(filepath.Join(m.configDir(), "plugin_backups"))
	if err != nil {
		return nil, err
	}
	pluginBackupDir, err := filepath.Abs(m.backupsDir(canonicalID))
	if err != nil {
		return nil, err
	}
	if _, err := domain.ValidatePathStrictlyUnderRoots(pluginBackupDir, backupsRoot); err != nil {
		return nil, fmt.Errorf("插件备份目录越界拦截: %w", err)
	}
	backupPath, err := filepath.Abs(filepath.Join(pluginBackupDir, chosen))
	if err != nil {
		return nil, err
	}
	if _, err := domain.ValidatePathStrictlyUnderRoots(backupPath, pluginBackupDir); err != nil {
		return nil, fmt.Errorf("插件备份版本路径越界拦截: %w", err)
	}

	backupManifest, err := pluginsdk.LoadManifestFile(filepath.Join(backupPath, "manifest.yaml"))
	if err != nil {
		return nil, fmt.Errorf("备份版本 %s 的 manifest 损坏: %w", chosen, err)
	}
	if backupManifest.ID != canonicalID {
		return nil, fmt.Errorf("备份版本 %s 的 manifest.id (%s) 与目标插件 (%s) 不一致", chosen, backupManifest.ID, canonicalID)
	}
	if err := m.checkNamespaceConflict(canonicalID, backupManifest.StorageNamespace); err != nil {
		return nil, fmt.Errorf("备份版本 %s 命名空间冲突: %w", chosen, err)
	}

	grantRec, _, gErr := m.loadGrantRecord(ctx, canonicalID)
	if gErr != nil {
		return nil, fmt.Errorf("回滚前读取插件授权记录失败: %w", gErr)
	}
	metaRec, _, mErr := m.loadPluginMeta(ctx, canonicalID)
	if mErr != nil {
		return nil, fmt.Errorf("回滚前读取插件元数据失败: %w", mErr)
	}

	// 保存当前版本完整快照以便失败时自动恢复
	mp.mu.RLock()
	oldManifest := mp.manifest
	oldDir := mp.dir
	oldWasRunning := mp.state == StateRunning && mp.runtime != nil
	var oldMemGrant *PluginGrantRecord
	if mp.grants != nil {
		cp := *mp.grants
		cp.Granted = append([]string(nil), mp.grants.Granted...)
		oldMemGrant = &cp
	}
	oldMemMeta := mp.meta
	mp.mu.RUnlock()

	pluginsRoot, err := filepath.Abs(m.cfg.PluginsDir)
	if err != nil {
		return nil, err
	}
	targetDir := filepath.Join(pluginsRoot, canonicalID)
	if oldDir != "" {
		if absMPDir, aErr := filepath.Abs(oldDir); aErr == nil {
			targetDir = absMPDir
		}
	}
	if _, err := domain.ValidatePathStrictlyUnderRoots(targetDir, pluginsRoot); err != nil {
		return nil, fmt.Errorf("插件目标目录越界拦截: %w", err)
	}

	m.stopPluginLocked(ctx, mp)

	// 将当前版本移出至临时回退点并一直保留到回滚版本成功启动
	tmpCurrent, err := os.MkdirTemp(m.cfg.PluginsDir, ".rollback-prev-*")
	if err != nil {
		if oldWasRunning {
			_ = m.startPluginLocked(context.Background(), mp)
		}
		return nil, err
	}
	_ = os.RemoveAll(tmpCurrent)
	hadCurrent := false
	if _, sErr := os.Stat(targetDir); sErr == nil {
		if err := os.Rename(targetDir, tmpCurrent); err != nil {
			if oldWasRunning {
				_ = m.startPluginLocked(context.Background(), mp)
			}
			return nil, fmt.Errorf("切换当前版本目录失败: %w", err)
		}
		hadCurrent = true
	}

	keepTmpCurrent := hadCurrent
	defer func() {
		if !keepTmpCurrent && hadCurrent {
			_ = os.RemoveAll(tmpCurrent)
		}
	}()

	restoredCurrent := false
	restoreCurrent := func(cause error) error {
		if restoredCurrent {
			return cause
		}
		restoredCurrent = true
		var compErrs []error

		m.stopPluginLocked(ctx, mp)
		if err := os.RemoveAll(targetDir); err != nil {
			compErrs = append(compErrs, fmt.Errorf("清理失败的回滚目录失败: %w", err))
		}
		if hadCurrent {
			if rErr := os.Rename(tmpCurrent, targetDir); rErr != nil {
				if cErr := copyOrMoveDir(tmpCurrent, targetDir); cErr != nil {
					compErrs = append(compErrs, fmt.Errorf("恢复当前版本目录失败: %w", cErr))
				} else {
					keepTmpCurrent = false
				}
			} else {
				keepTmpCurrent = false
			}
		}
		restoreGrant := oldMemGrant
		if restoreGrant == nil {
			restoreGrant = grantRec
		}
		restoredMP, regErr := m.registerOrUpdateManagedPlugin(targetDir, oldManifest, restoreGrant, oldMemMeta)
		if regErr != nil {
			compErrs = append(compErrs, fmt.Errorf("恢复当前版本内存状态失败: %w", regErr))
		} else if oldWasRunning {
			if sErr := m.startPluginLocked(context.Background(), restoredMP); sErr != nil && !errors.Is(sErr, ErrMissingDependencies) {
				compErrs = append(compErrs, fmt.Errorf("重启当前版本插件失败: %w", sErr))
			}
		}
		if len(compErrs) > 0 {
			m.logHost("ERROR", "plugin:"+canonicalID, "手动回滚失败且恢复当前版本出现部分错误", map[string]any{
				"target_version": chosen,
				"cause":          cause.Error(),
				"comp_error":     errors.Join(compErrs...).Error(),
			})
			return fmt.Errorf("%w（恢复当前版本部分失败: %v）", cause, errors.Join(compErrs...))
		}
		return cause
	}

	if err := copyOrMoveDir(backupPath, targetDir); err != nil {
		return nil, restoreCurrent(fmt.Errorf("恢复备份目录失败: %w", err))
	}

	var meta InstalledPluginMeta
	if metaRec != nil {
		meta = *metaRec
	} else {
		meta = InstalledPluginMeta{PluginID: canonicalID, TrustLevel: pluginsdk.TrustLevelCommunity}
	}
	mpUpdated, regErr := m.registerOrUpdateManagedPlugin(targetDir, *backupManifest, grantRec, meta)
	if regErr != nil {
		return nil, restoreCurrent(fmt.Errorf("更新回滚版本内存状态失败: %w", regErr))
	}
	if err := m.startPluginLocked(ctx, mpUpdated); err != nil && !errors.Is(err, ErrMissingDependencies) {
		m.logHost("ERROR", "plugin:"+canonicalID, "手动回滚版本启动失败，自动恢复原版本", map[string]any{
			"target_version": chosen,
			"restore_ver":    oldManifest.Version,
			"error":          err.Error(),
		})
		return nil, restoreCurrent(fmt.Errorf("回滚版本 %s 启动失败: %w", chosen, err))
	}

	// 回滚版本已成功启动，允许 defer 删除临时当前版本备份
	keepTmpCurrent = false

	m.logHost("INFO", "plugin:"+canonicalID, "已回滚插件到历史版本", map[string]any{"version": chosen})
	m.notifyLifecycle(canonicalID, "rolled_back")
	return m.GetPluginDetail(canonicalID), nil
}

// FindWorkflowRefs 查询引用指定插件的工作流节点列表（卸载前预警使用）。
func (m *Manager) FindWorkflowRefs(ctx context.Context, pluginID string) ([]WorkflowReference, error) {
	if m.caps.WorkflowRefs == nil {
		return nil, nil
	}
	canonicalID := strings.TrimSpace(pluginID)
	if mp := m.findPlugin(pluginID); mp != nil {
		canonicalID = mp.getManifest().ID
	}
	return m.caps.WorkflowRefs.FindPluginWorkflowRefs(ctx, canonicalID)
}

// Uninstall 卸载指定插件：先预检工作流引用（预检失败立即中止），再停止进程、删除插件目录与授权元数据；
// purgeData 默认 false 保留插件 KV/Config/私有目录数据，仅显式传 true 时彻底清除。
// BUG-249 / BUG-251：取消在途启动并串行持有插件生命周期锁，不吞掉预检或任意删除错误。
func (m *Manager) Uninstall(ctx context.Context, pluginID string, purgeData bool) (*UninstallResult, error) {
	if err := m.beginLifecycleOp(); err != nil {
		return nil, err
	}
	defer m.endLifecycleOp()

	if err := ValidatePluginID(pluginID); err != nil {
		return nil, err
	}
	mp := m.findPlugin(pluginID)
	if mp == nil {
		return nil, fmt.Errorf("未找到插件: %s", pluginID)
	}
	canonicalID := mp.getManifest().ID

	// 先取消可能正在进行中的启动，防止 opLock 被慢 /init 阻塞（BUG-249）
	m.cancelPluginStarting(mp)

	opLock := m.pluginOpLock(canonicalID)
	opLock.Lock()
	defer opLock.Unlock()

	if m.isClosed() {
		return nil, ErrManagerClosed
	}
	mp = m.findPlugin(canonicalID)
	if mp == nil {
		return nil, fmt.Errorf("未找到插件: %s", pluginID)
	}
	manifest := mp.getManifest()

	// BUG-251：预检工作流引用失败必须立即中止卸载，不停止插件也不删文件/数据
	refs, refErr := m.FindWorkflowRefs(ctx, canonicalID)
	if refErr != nil {
		return nil, fmt.Errorf("卸载前查询插件 %s 工作流引用失败: %w", canonicalID, refErr)
	}

	m.stopPluginLocked(ctx, mp)

	mp.mu.RLock()
	pluginDir := mp.dir
	mp.mu.RUnlock()

	var errs []error
	if pluginDir != "" {
		if err := os.RemoveAll(pluginDir); err != nil {
			errs = append(errs, fmt.Errorf("删除插件目录失败 (%s): %w", pluginDir, err))
		}
	}
	if err := m.deleteGrantRecord(ctx, canonicalID); err != nil {
		errs = append(errs, fmt.Errorf("删除插件授权记录失败: %w", err))
	}
	if err := m.deletePluginMeta(ctx, canonicalID); err != nil {
		errs = append(errs, fmt.Errorf("删除插件元数据失败: %w", err))
	}

	var purgeErrs []error
	if purgeData {
		ns := manifest.StorageNamespace
		if err := m.deleteAllKV(ctx, ns); err != nil {
			purgeErrs = append(purgeErrs, fmt.Errorf("清理插件 KV 失败: %w", err))
		}
		if err := m.deleteConfig(ctx, ns); err != nil {
			purgeErrs = append(purgeErrs, fmt.Errorf("清理插件配置失败: %w", err))
		}
		if err := os.RemoveAll(filepath.Join(m.configDir(), "plugin_data", canonicalID)); err != nil {
			purgeErrs = append(purgeErrs, fmt.Errorf("清理插件数据目录失败: %w", err))
		}
		if err := os.RemoveAll(filepath.Join(m.configDir(), "plugin_tmp", canonicalID)); err != nil {
			purgeErrs = append(purgeErrs, fmt.Errorf("清理插件临时目录失败: %w", err))
		}
		if err := os.RemoveAll(m.backupsDir(canonicalID)); err != nil {
			purgeErrs = append(purgeErrs, fmt.Errorf("清理插件备份目录失败: %w", err))
		}
		errs = append(errs, purgeErrs...)
	}

	purgedOK := purgeData && len(purgeErrs) == 0
	res := &UninstallResult{
		PluginID:            canonicalID,
		PurgedData:          purgedOK,
		ReferencedWorkflows: refs,
	}

	if len(errs) > 0 {
		m.logHost("ERROR", "plugin:"+canonicalID, "卸载插件过程中出现部分删除失败", map[string]any{
			"purge_data": purgeData,
			"purged_ok":  purgedOK,
			"error":      errors.Join(errs...).Error(),
		})
		return res, fmt.Errorf("卸载插件 %s 未完全完成: %w", canonicalID, errors.Join(errs...))
	}

	m.removePluginFromMemory(canonicalID)
	m.logHost("INFO", "plugin:"+canonicalID, "插件已卸载", map[string]any{
		"purge_data":    purgeData,
		"workflow_refs": len(refs),
	})
	m.notifyLifecycle(canonicalID, "uninstalled")
	return res, nil
}

// ListBackups 列出某个插件可回滚的备份版本列表（按时间倒序，最多 2 版）。
func (m *Manager) ListBackups(pluginID string) ([]PluginBackupInfo, error) {
	cleanID := strings.TrimSpace(pluginID)
	if err := ValidatePluginID(cleanID); err != nil {
		return nil, err
	}
	backupsRoot, err := filepath.Abs(filepath.Join(m.configDir(), "plugin_backups"))
	if err != nil {
		return nil, err
	}
	dir, err := filepath.Abs(m.backupsDir(cleanID))
	if err != nil {
		return nil, err
	}
	if _, err := domain.ValidatePathStrictlyUnderRoots(dir, backupsRoot); err != nil {
		return nil, fmt.Errorf("插件备份目录越界拦截: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	type item struct {
		info    PluginBackupInfo
		modTime time.Time
	}
	var list []item
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		list = append(list, item{
			info: PluginBackupInfo{
				Version:   e.Name(),
				CreatedAt: fi.ModTime().UTC().Format(time.RFC3339),
			},
			modTime: fi.ModTime(),
		})
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].modTime.After(list[j].modTime)
	})
	out := make([]PluginBackupInfo, 0, len(list))
	for _, it := range list {
		out = append(out, it.info)
	}
	return out, nil
}

func (m *Manager) backupsDir(pluginID string) string {
	return filepath.Join(m.configDir(), "plugin_backups", pluginID)
}

func (m *Manager) backupPluginDir(pluginID, version, srcDir string) (string, error) {
	base := m.backupsDir(pluginID)
	if err := os.MkdirAll(base, 0o755); err != nil {
		return "", err
	}
	safeVer := strings.ReplaceAll(strings.TrimSpace(version), "/", "_")
	if safeVer == "" || safeVer == "." || safeVer == ".." {
		safeVer = "backup-" + time.Now().Format("20060102150405")
	}
	dst := filepath.Join(base, safeVer)
	_ = os.RemoveAll(dst)
	if err := os.Rename(srcDir, dst); err != nil {
		// 跨设备时回退拷贝+删除
		if cErr := copyDirRecursive(srcDir, dst); cErr != nil {
			return "", cErr
		}
		_ = os.RemoveAll(srcDir)
	}
	now := time.Now()
	_ = os.Chtimes(dst, now, now)
	return dst, nil
}

func (m *Manager) pruneBackups(pluginID string, keep int) {
	backups, err := m.ListBackups(pluginID)
	if err != nil || len(backups) <= keep {
		return
	}
	base := m.backupsDir(pluginID)
	for _, b := range backups[keep:] {
		_ = os.RemoveAll(filepath.Join(base, b.Version))
	}
}

func copyOrMoveDir(src, dst string) error {
	_ = os.RemoveAll(dst)
	if err := copyDirRecursive(src, dst); err != nil {
		return err
	}
	return nil
}

func copyDirRecursive(src, dst string) error {
	srcInfo, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if srcInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("安全策略禁止拷贝符号链接插件目录: %q", src)
	}
	if !srcInfo.IsDir() {
		return fmt.Errorf("源插件路径不是目录: %q", src)
	}

	return filepath.WalkDir(src, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("安全策略禁止插件目录路径穿越: %q", rel)
		}
		// 显式通过 os.Lstat 拦截所有符号链接（含目录符号链接与文件符号链接），防逃逸读取或覆写宿主机文件
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("安全策略禁止插件目录包含符号链接: %q", rel)
		}
		linfo, err := os.Lstat(p)
		if err != nil {
			return err
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("安全策略禁止插件目录包含符号链接: %q", rel)
		}
		target := filepath.Join(dst, rel)
		if linfo.IsDir() {
			return os.MkdirAll(target, linfo.Mode()&0o755|0o700)
		}
		if !linfo.Mode().IsRegular() {
			return fmt.Errorf("安全策略禁止插件目录包含非常规文件: %q", rel)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if tinfo, tErr := os.Lstat(target); tErr == nil && tinfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("安全策略禁止向符号链接目标写入文件: %q", rel)
		}
		inF, err := os.Open(p)
		if err != nil {
			return err
		}
		defer inF.Close()
		finfo, err := inF.Stat()
		if err != nil {
			return err
		}
		if !finfo.Mode().IsRegular() || !os.SameFile(linfo, finfo) {
			return fmt.Errorf("安全策略拦截插件目录文件在拷贝期间被替换: %q", rel)
		}
		outF, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, linfo.Mode()&0o755)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(outF, inF)
		closeErr := outF.Close()
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	})
}

func ensurePermissionsCovered(required, confirmed []string) error {
	if len(required) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(confirmed))
	for _, p := range confirmed {
		set[strings.TrimSpace(p)] = struct{}{}
	}
	var missing []string
	for _, req := range required {
		if _, ok := set[req]; !ok {
			missing = append(missing, req)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("用户未完整确认插件声明的全部权限，缺少: %s", strings.Join(missing, ", "))
	}
	return nil
}

func nonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
