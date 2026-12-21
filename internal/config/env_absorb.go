package config

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

var apiTokenMu sync.RWMutex

// GetAPIToken 并发安全地读取运行期全局 API_TOKEN。
func (b *BootstrapConfig) GetAPIToken() string {
	if b == nil {
		return ""
	}
	apiTokenMu.RLock()
	tok := b.APIToken
	apiTokenMu.RUnlock()
	return tok
}

// SetAPIToken 并发安全地更新运行期全局 API_TOKEN。
func (b *BootstrapConfig) SetAPIToken(tok string) {
	if b == nil {
		return
	}
	apiTokenMu.Lock()
	b.APIToken = strings.TrimSpace(tok)
	apiTokenMu.Unlock()
}

// IsMaskedPlaceholder 判断字符串是否为系统脱敏掩码占位符，避免回写时误覆盖真实凭据。
func IsMaskedPlaceholder(s string) bool {
	return isMaskedPlaceholder(s)
}

// lookupPersistedAPIToken 读取 DB 中显式保存过的 API_TOKEN（优先 Env:API_TOKEN，兼容历史裸键 API_TOKEN）。
// 只要 DB 中存在该键（包括显式清空写入的 "" 或 nil），即返回 found=true，以防重启后旧 env/dotenv 复活旧令牌。
func (m *Manager) lookupPersistedAPIToken(ctx context.Context) (string, bool) {
	if m == nil || m.Store == nil {
		return "", false
	}
	for _, key := range []string{EnvConfigKeyPrefix + "API_TOKEN", "API_TOKEN"} {
		rawTok, ok, err := m.Store.GetConfig(ctx, key)
		if err != nil || !ok {
			continue
		}
		if rawTok == nil {
			return "", true
		}
		if s, isStr := rawTok.(string); isStr {
			return strings.TrimSpace(s), true
		}
	}
	return "", false
}

// RestoreAPIToken 在启动阶段将 DB 中显式持久化的 API_TOKEN（含显式清空语义）同步至运行期 Bootstrap。
// 若 DB 中不存在任何持久化记录，则保留环境变量 / app.env 吸收的初始值。
func (m *Manager) RestoreAPIToken(ctx context.Context) {
	if m == nil || m.Bootstrap == nil || m.Store == nil {
		return
	}
	if tok, found := m.lookupPersistedAPIToken(ctx); found {
		m.Bootstrap.SetAPIToken(tok)
	}
}

const (
	// EnvConfigKeyPrefix 标识从旧 app.env 吸收或经 /api/v1/system/env 写入的运行期配置键前缀。
	EnvConfigKeyPrefix = "Env:"
	// EnvAbsorbMarkerKey 标记旧 app.env 首次只读吸收已完成，防止覆盖用户在 Web 修改过的值。
	EnvAbsorbMarkerKey = "__neo_go_env_absorbed_v1__"
)

// defaultRuntimeEnv 定义核心业务运行期默认值（兼容旧前端与 /api/v1/system/env 契约）。
var defaultRuntimeEnv = map[string]any{
	"TMDB_IMAGE_DOMAIN":         "image.tmdb.org",
	"TMDB_API_DOMAIN":           "api.themoviedb.org",
	"GLOBAL_IMAGE_CACHE":        false,
	"ADVANCED_MODE":             false,
	"RECOGNIZE_SOURCE":          "themoviedb",
	"SEARCH_SOURCE":             "themoviedb",
	"MOVIE_RENAME_FORMAT":       "{{title}}{% if year %} ({{year}}){% endif %}/{{title}}{% if year %} ({{year}}){% endif %}{% if part %}-{{part}}{% endif %}{% if videoFormat %} - {{videoFormat}}{% endif %}{{fileExt}}",
	"TV_RENAME_FORMAT":          "{{title}}{% if year %} ({{year}}){% endif %}/Season {{(season|string).zfill(2)}}/{{title}} - {{season_episode}}{% if variant %} [{{variant}}]{% endif %}{% if part %}-{{part}}{% endif %}{% if episode %} - 第 {{episode}} 集{% endif %}{{fileExt}}",
	"OCR_HOST":                  "https://movie-pilot.org",
	"COOKIECLOUD_HOST":          "https://movie-pilot.org/cookiecloud",
	"COOKIECLOUD_INTERVAL":      1440,
	"COOKIECLOUD_ENABLE_LOCAL":  false,
	"LOG_LEVEL":                 "INFO",
	"LOG_MAX_FILE_SIZE":         10,
	"TRANSFER_THREADS":          2,
	"PROXY_HOST":                "",
	"GITHUB_PROXY":              "",
	"SUBSCRIBE_MODE":            "rss",
	"SUBSCRIBE_SEARCH_INTERVAL": 24,
}

// AbsorbReport 记录启动时只读吸收 app.env 旧业务配置与清理废弃项的审计摘要。
type AbsorbReport struct {
	AbsorbedKeys      []string `json:"absorbed_keys"`
	SkippedExisting   []string `json:"skipped_existing"`
	IgnoredDeprecated []string `json:"ignored_deprecated"`
	AlreadyAbsorbed   bool     `json:"already_absorbed"`
}

// Manager 封装启动引导配置 + DB systemconfig 运行期配置投影（全部热生效免重启）。
type Manager struct {
	Bootstrap *BootstrapConfig
	Store     domain.SystemConfigStore
}

// NewManager 创建统一配置管理器。
func NewManager(bootstrap *BootstrapConfig, store domain.SystemConfigStore) *Manager {
	return &Manager{
		Bootstrap: bootstrap,
		Store:     store,
	}
}

// AbsorbLegacyEnv 首次启动时以「只读吸收、绝不改动原 app.env」方式将旧业务配置写入 systemconfig，
// 同时过滤并汇总 18+ 废弃配置项。
func (m *Manager) AbsorbLegacyEnv(ctx context.Context) (AbsorbReport, error) {
	var report AbsorbReport
	if m == nil || m.Bootstrap == nil || m.Store == nil {
		return report, nil
	}

	keys := make([]string, 0, len(m.Bootstrap.RawLegacyEnv))
	for k := range m.Bootstrap.RawLegacyEnv {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	// 先统计全部废弃项（无论是否首次吸收均上报清理提示）
	for _, k := range keys {
		if IsDeprecatedKey(k) {
			report.IgnoredDeprecated = append(report.IgnoredDeprecated, k)
		}
	}

	if _, done, err := m.Store.GetConfig(ctx, EnvAbsorbMarkerKey); err == nil && done {
		report.AlreadyAbsorbed = true
		return report, nil
	}

	var (
		hasLegacySearchFalse    bool
		hasLegacySearchInterval bool
	)
	for _, k := range keys {
		upper := strings.ToUpper(strings.TrimSpace(k))
		if upper == "" || IsBootstrapKey(upper) || IsDeprecatedKey(upper) {
			continue
		}
		rawVal := m.Bootstrap.RawLegacyEnv[k]
		typedVal := parseTypedEnvValue(rawVal)
		if upper == "SUBSCRIBE_SEARCH" {
			if b, ok := parseConfigBoolValue(typedVal); ok && !b {
				hasLegacySearchFalse = true
			}
		}
		if upper == "SUBSCRIBE_SEARCH_INTERVAL" && strings.TrimSpace(rawVal) != "" {
			hasLegacySearchInterval = true
		}
		storeKey := EnvConfigKeyPrefix + upper
		if _, exists, err := m.Store.GetConfig(ctx, storeKey); err == nil && exists {
			report.SkippedExisting = append(report.SkippedExisting, upper)
			continue
		}
		if err := m.Store.SetConfig(ctx, storeKey, typedVal); err != nil {
			return report, err
		}
		report.AbsorbedKeys = append(report.AbsorbedKeys, upper)
	}
	// 兼容旧版 app.env 中 SUBSCRIBE_SEARCH=false 且未设置 SUBSCRIBE_SEARCH_INTERVAL 的场景：
	// 自动落库 Env:SUBSCRIBE_SEARCH_INTERVAL=0，避免默认 24h 意外开启定时补搜
	if hasLegacySearchFalse && !hasLegacySearchInterval {
		intervalKey := EnvConfigKeyPrefix + "SUBSCRIBE_SEARCH_INTERVAL"
		if _, exists, err := m.Store.GetConfig(ctx, intervalKey); err == nil && !exists {
			if err := m.Store.SetConfig(ctx, intervalKey, int64(0)); err != nil {
				return report, err
			}
			report.AbsorbedKeys = append(report.AbsorbedKeys, "SUBSCRIBE_SEARCH_INTERVAL")
		}
	}

	_ = m.Store.SetConfig(ctx, EnvAbsorbMarkerKey, map[string]any{
		"absorbed_count":   len(report.AbsorbedKeys),
		"deprecated_count": len(report.IgnoredDeprecated),
	})
	return report, nil
}

func parseTypedEnvValue(raw string) any {
	s := strings.TrimSpace(raw)
	switch strings.ToLower(s) {
	case "true":
		return true
	case "false":
		return false
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil && !strings.HasPrefix(s, "0") || s == "0" {
		return n
	}
	return raw
}

// GetRuntimeEnv 读取单个运行期配置值（优先 systemconfig，其次默认值，绝不返回敏感阻断键与废弃键）。
func (m *Manager) GetRuntimeEnv(ctx context.Context, key string) (any, bool) {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if SensitiveReadBlocklist[upper] || IsDeprecatedKey(upper) {
		return nil, false
	}
	if upper == "API_TOKEN" {
		if tok, found := m.lookupPersistedAPIToken(ctx); found {
			return tok, true
		}
		if m.Bootstrap != nil {
			return m.Bootstrap.GetAPIToken(), true
		}
		return "", false
	}
	if m.Store != nil {
		if val, ok, err := m.Store.GetConfig(ctx, EnvConfigKeyPrefix+upper); err == nil && ok {
			return val, true
		}
		if val, ok, err := m.Store.GetConfig(ctx, key); err == nil && ok {
			return val, true
		}
	}
	if upper == "CORS_ALLOW_ORIGINS" {
		if envVal := strings.TrimSpace(os.Getenv("CORS_ALLOW_ORIGINS")); envVal != "" {
			return envVal, true
		}
	}
	if upper == "GITHUB_PROXY" {
		if envVal := strings.TrimSpace(os.Getenv("GITHUB_PROXY")); envVal != "" {
			return envVal, true
		}
	}
	if def, ok := defaultRuntimeEnv[upper]; ok {
		return def, true
	}
	return nil, false
}

// GetString 读取运行期字符串配置，缺失返回默认值。
func (m *Manager) GetString(ctx context.Context, key, def string) string {
	v, ok := m.GetRuntimeEnv(ctx, key)
	if !ok || v == nil {
		return def
	}
	if s, ok := v.(string); ok {
		return s
	}
	return def
}

// GetBool 读取运行期布尔配置，缺失返回默认值。
func (m *Manager) GetBool(ctx context.Context, key string, def bool) bool {
	v, ok := m.GetRuntimeEnv(ctx, key)
	if !ok || v == nil {
		return def
	}
	if b, ok := v.(bool); ok {
		return b
	}
	if s, ok := v.(string); ok {
		if strings.EqualFold(s, "true") || s == "1" {
			return true
		}
		if strings.EqualFold(s, "false") || s == "0" {
			return false
		}
	}
	return def
}

func isNonEmptyConfigValue(raw any) bool {
	if raw == nil {
		return false
	}
	if s, ok := raw.(string); ok {
		return strings.TrimSpace(s) != ""
	}
	return true
}

func isLegacySubscribeSearchFalse(allCfg map[string]any) bool {
	for _, k := range []string{EnvConfigKeyPrefix + "SUBSCRIBE_SEARCH", "SUBSCRIBE_SEARCH"} {
		if raw, exists := allCfg[k]; exists && raw != nil {
			if b, ok := parseConfigBoolValue(raw); ok && !b {
				return true
			}
		}
	}
	return false
}

func parseConfigBoolValue(raw any) (bool, bool) {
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
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "yes", "on":
			return true, true
		case "false", "0", "no", "off":
			return false, true
		}
	}
	return false, false
}

// parseSubscribeModeValue 校验并归一化订阅刷新模式值（仅接受 "rss" / "spider"）。
func parseSubscribeModeValue(raw any) (string, bool) {
	s, ok := raw.(string)
	if !ok {
		return "", false
	}
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "spider":
		return "spider", true
	case "rss":
		return "rss", true
	default:
		return "", false
	}
}

// ResolveSubscribeMode 统一解析当前生效的订阅刷新模式（"rss" 或 "spider"）。
// 优先级：store 显式保存的 Env:SUBSCRIBE_MODE / SUBSCRIBE_MODE -> FilterSubscribeStrategy.subscribe_mode -> cfgMgr 运行期配置 -> 默认 "rss"。
func ResolveSubscribeMode(ctx context.Context, cfgMgr *Manager, store domain.SystemConfigStore) string {
	if store == nil && cfgMgr != nil {
		store = cfgMgr.Store
	}
	if store != nil {
		for _, key := range []string{EnvConfigKeyPrefix + "SUBSCRIBE_MODE", "SUBSCRIBE_MODE"} {
			if raw, ok, err := store.GetConfig(ctx, key); err == nil && ok && raw != nil {
				if mode, valid := parseSubscribeModeValue(raw); valid {
					return mode
				}
			}
		}
		if raw, ok, err := store.GetConfig(ctx, "FilterSubscribeStrategy"); err == nil && ok && raw != nil {
			if m, isMap := raw.(map[string]any); isMap {
				if mode, valid := parseSubscribeModeValue(m["subscribe_mode"]); valid {
					return mode
				}
			}
		}
	}
	if cfgMgr != nil {
		if raw, ok := cfgMgr.GetRuntimeEnv(ctx, "SUBSCRIBE_MODE"); ok && raw != nil {
			if mode, valid := parseSubscribeModeValue(raw); valid {
				return mode
			}
		}
	}
	return "rss"
}

// EnvProjection 生成兼容 /api/v1/system/env 的全量配置投影：
// - 自动排除核心安全黑名单与 18+ 废弃键
// - 对包含凭据/密钥特征的业务字段统一做掩码脱敏回显（防前端/脚本明文泄漏）
func (m *Manager) EnvProjection(ctx context.Context, maskSecrets bool) (map[string]any, error) {
	out := make(map[string]any, len(defaultRuntimeEnv)+16)
	for k, v := range defaultRuntimeEnv {
		out[k] = v
	}

	// 只读投影非敏感引导元数据
	if m.Bootstrap != nil {
		out["PROJECT_NAME"] = m.Bootstrap.ProjectName
		out["HOST"] = m.Bootstrap.Host
		out["PORT"] = m.Bootstrap.Port
		out["DB_TYPE"] = m.Bootstrap.DBType
		out["DB_WAL_ENABLE"] = m.Bootstrap.DBWALEnable
		out["SUPERUSER"] = m.Bootstrap.Superuser
		apiTok := m.Bootstrap.GetAPIToken()
		if persistedTok, found := m.lookupPersistedAPIToken(ctx); found {
			apiTok = persistedTok
		}
		if maskSecrets {
			out["API_TOKEN"] = MaskSecretValue(apiTok)
		} else {
			out["API_TOKEN"] = apiTok
		}
	}

	if m.Store != nil {
		allCfg, err := m.Store.ListConfigs(ctx)
		if err != nil {
			return nil, err
		}
		hasExplicitSubscribeMode := false
		hasExplicitSearchInterval := false
		legacySearchDisabled := false
		for k, v := range allCfg {
			if !strings.HasPrefix(k, EnvConfigKeyPrefix) {
				continue
			}
			envKey := strings.TrimPrefix(k, EnvConfigKeyPrefix)
			if SensitiveReadBlocklist[envKey] || IsDeprecatedKey(envKey) {
				continue
			}
			if envKey == "SUBSCRIBE_SEARCH_INTERVAL" {
				if isNonEmptyConfigValue(v) {
					hasExplicitSearchInterval = true
				} else {
					// 空字符串/nil 不应视为显式间隔，避免覆盖默认值或 SUBSCRIBE_SEARCH=false 投影
					continue
				}
			}
			if envKey == "SUBSCRIBE_SEARCH" {
				if b, ok := parseConfigBoolValue(v); ok && !b {
					legacySearchDisabled = true
				}
			}
			if envKey == "SUBSCRIBE_MODE" {
				if mode, valid := parseSubscribeModeValue(v); valid {
					hasExplicitSubscribeMode = true
					out[envKey] = mode
					continue
				}
			}
			if maskSecrets && IsSensitiveBusinessKey(envKey) {
				out[envKey] = MaskAnyValue(envKey, v)
			} else {
				out[envKey] = v
			}
		}
		if !hasExplicitSubscribeMode {
			if mode, valid := parseSubscribeModeValue(allCfg["SUBSCRIBE_MODE"]); valid {
				out["SUBSCRIBE_MODE"] = mode
			} else if strat, ok := allCfg["FilterSubscribeStrategy"].(map[string]any); ok {
				if mode, valid := parseSubscribeModeValue(strat["subscribe_mode"]); valid {
					out["SUBSCRIBE_MODE"] = mode
				}
			}
		}
		if !hasExplicitSearchInterval {
			if plainIV, hasPlain := allCfg["SUBSCRIBE_SEARCH_INTERVAL"]; hasPlain && isNonEmptyConfigValue(plainIV) {
				out["SUBSCRIBE_SEARCH_INTERVAL"] = plainIV
				hasExplicitSearchInterval = true
			}
		}
		if strat, ok := allCfg["FilterSubscribeStrategy"].(map[string]any); ok {
			if b, ok2 := parseConfigBoolValue(strat["subscribe_search_schedule"]); ok2 && !b {
				out["SUBSCRIBE_SEARCH_INTERVAL"] = 0
			} else if !hasExplicitSearchInterval {
				if iv, hasIV := strat["subscribe_search_interval"]; hasIV && isNonEmptyConfigValue(iv) {
					out["SUBSCRIBE_SEARCH_INTERVAL"] = iv
				} else if legacySearchDisabled || isLegacySubscribeSearchFalse(allCfg) {
					out["SUBSCRIBE_SEARCH_INTERVAL"] = 0
				}
			}
		} else if !hasExplicitSearchInterval && (legacySearchDisabled || isLegacySubscribeSearchFalse(allCfg)) {
			out["SUBSCRIBE_SEARCH_INTERVAL"] = 0
		}
	}
	if _, exists := out["CORS_ALLOW_ORIGINS"]; !exists {
		hasBareCORS := false
		if m.Store != nil {
			if raw, ok, err := m.Store.GetConfig(ctx, "CORS_ALLOW_ORIGINS"); err == nil && ok {
				hasBareCORS = true
				out["CORS_ALLOW_ORIGINS"] = raw
			}
		}
		if !hasBareCORS {
			if envVal := strings.TrimSpace(os.Getenv("CORS_ALLOW_ORIGINS")); envVal != "" {
				out["CORS_ALLOW_ORIGINS"] = envVal
			}
		}
	}
	if m.Store != nil {
		_, hasEnvGH, _ := m.Store.GetConfig(ctx, EnvConfigKeyPrefix+"GITHUB_PROXY")
		if !hasEnvGH {
			if raw, ok, err := m.Store.GetConfig(ctx, "GITHUB_PROXY"); err == nil && ok {
				out["GITHUB_PROXY"] = raw
			} else if envVal := strings.TrimSpace(os.Getenv("GITHUB_PROXY")); envVal != "" {
				out["GITHUB_PROXY"] = envVal
			}
		}
	} else if envVal := strings.TrimSpace(os.Getenv("GITHUB_PROXY")); envVal != "" {
		out["GITHUB_PROXY"] = envVal
	}

	out["VERSION"] = AppVersion
	out["BACKEND_VERSION"] = AppVersion
	out["BACKEND_BUILD_SHA"] = BuildSHA
	out["BUILD_CHANNEL"] = BuildChannel
	out["BUILD_TIME"] = BuildTime
	return out, nil
}

// UpdateEnv 写入运行期业务配置至 systemconfig（拦截安全写黑名单与废弃键；遇到掩码占位符保持原值不误覆写）。
func (m *Manager) UpdateEnv(ctx context.Context, updates map[string]any) (succeeded map[string]string, blocked []string, ignoredDeprecated []string, err error) {
	succeeded = make(map[string]string)
	for rawKey := range updates {
		upper := strings.ToUpper(strings.TrimSpace(rawKey))
		if SensitiveWriteBlocklist[upper] {
			blocked = append(blocked, upper)
		}
	}
	if len(blocked) > 0 {
		sort.Strings(blocked)
		return nil, blocked, nil, nil
	}

	for rawKey, val := range updates {
		upper := strings.ToUpper(strings.TrimSpace(rawKey))
		if upper == "" {
			continue
		}
		if IsDeprecatedKey(upper) {
			ignoredDeprecated = append(ignoredDeprecated, upper)
			continue
		}
		// 若前端回传的是掩码值（如 "sk-***89" 或 "******"），跳过更新以防把真实密钥覆盖为星号
		if s, ok := val.(string); ok && isMaskedPlaceholder(s) {
			continue
		}
		storeVal := val
		if upper == "API_TOKEN" {
			if val == nil {
				storeVal = ""
			} else if s, ok := val.(string); ok {
				storeVal = strings.TrimSpace(s)
			}
		}
		if m.Store != nil {
			if err := m.Store.SetConfig(ctx, EnvConfigKeyPrefix+upper, storeVal); err != nil {
				return succeeded, nil, ignoredDeprecated, err
			}
			// 若历史上曾通过 /system/setting/API_TOKEN 写过裸键 API_TOKEN，同步覆写消除双键阴影
			if upper == "API_TOKEN" {
				if _, bareExists, berr := m.Store.GetConfig(ctx, "API_TOKEN"); berr == nil && bareExists {
					if err := m.Store.SetConfig(ctx, "API_TOKEN", storeVal); err != nil {
						return succeeded, nil, ignoredDeprecated, err
					}
				}
			}
		}
		if upper == "API_TOKEN" && m.Bootstrap != nil {
			if s, ok := storeVal.(string); ok {
				// 无论设置新值还是清空为 ""，均立即同步运行期 API_TOKEN，防止旧凭证残留生效
				m.Bootstrap.SetAPIToken(s)
			}
		}
		succeeded[upper] = "ok"
	}
	sort.Strings(ignoredDeprecated)
	return succeeded, nil, ignoredDeprecated, nil
}

// IsSensitiveBusinessKey 判断业务配置键（含嵌套 JSON 子键）是否携带密钥、令牌、密码、Cookie 或代理密码。
func IsSensitiveBusinessKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	// 排除明确非凭据的命名字段，避免误脱敏（如 COOKIECLOUD_HOST 是服务地址而非 Cookie 凭据）
	switch upper {
	case "MEDIA_KEY", "CONCURRENCY_KEY", "PRIMARY_KEY", "CACHE_KEY", "SORT_KEY",
		"AUTH_LEVEL", "AUTH_MODE", "AUTH_SITE", "AUTH_TYPE", "AUTH_STATUS",
		"COOKIECLOUD_HOST", "COOKIECLOUD_INTERVAL", "COOKIECLOUD_ENABLE_LOCAL",
		"COOKIECLOUD_BLACKLIST", "COOKIECLOUD_ONLY_ON_INVALID":
		return false
	}
	// 精确敏感短键名
	switch upper {
	case "UID", "CID", "KID", "SEID", "KEY", "PASS", "PWD", "AUTH", "APIKEY", "PASSKEY", "COOKIE", "COOKIES", "TOKEN", "SECRET", "PASSWORD":
		return true
	}
	// 敏感后缀匹配（如 AUDIENCES_UID, U115_SEID, TMDB_API_KEY, CLIENT_PASS）
	for _, sfx := range []string{"_UID", "_CID", "_KID", "_SEID", "_PASS", "_PWD", "_KEY"} {
		if strings.HasSuffix(upper, sfx) {
			return true
		}
	}
	// 敏感关键词子串匹配
	keywords := []string{
		"PASSWORD", "PASSWD", "PASSKEY", "APIKEY", "API_KEY",
		"SECRET", "TOKEN", "COOKIE", "CREDENTIAL", "AUTHORIZATION",
		"SEID", "PRIVATE_KEY", "PROXY_HOST",
	}
	for _, kw := range keywords {
		if strings.Contains(upper, kw) {
			return true
		}
	}
	return false
}

// MaskSecretValue 对敏感字符串做统一不可逆脱敏掩码（严禁暴露原始完整凭据）。
func MaskSecretValue(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if len(s) <= 8 {
		return "******"
	}
	return s[:2] + "******" + s[len(s)-2:]
}

// MaskProxyURL 仅脱敏代理 URL 中的账密部分，保留协议与主机端口。
func MaskProxyURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	u, err := url.Parse(s)
	if err != nil || u.User == nil {
		return s
	}
	user := u.User.Username()
	u.User = url.UserPassword(user, "MP_MASK_TOKEN")
	return strings.Replace(u.String(), ":MP_MASK_TOKEN@", ":******@", 1)
}

// MaskAnyValue 按键名语义对任意配置值（含嵌套 map/slice 结构）做递归深度脱敏投影。
func MaskAnyValue(key string, val any) any {
	return maskRecursive(key, val)
}

// MaskStructuredValue 对系统配置值执行递归脱敏：无论顶层键名是否敏感，
// 只要嵌套 map/slice 内包含密码/APIKey/Token/Passkey/Cookie/UID/SEID 等子键，一律掩码回显。
func MaskStructuredValue(topKey string, val any) any {
	return maskRecursive(topKey, val)
}

func maskRecursive(key string, val any) any {
	switch x := val.(type) {
	case nil:
		return nil
	case string:
		if !IsSensitiveBusinessKey(key) {
			return x
		}
		if strings.Contains(strings.ToUpper(key), "PROXY") {
			return MaskProxyURL(x)
		}
		return MaskSecretValue(x)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, v := range x {
			out[k] = maskRecursive(k, v)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = maskRecursive(key, item)
		}
		return out
	default:
		return val
	}
}

// PreserveMaskedSecrets 在写回结构化配置前，递归识别前端回传的掩码占位符（含 "******"），
// 从数据库既有值 existing 中安全合并保留真实密钥，防止修改其他字段时误把真实凭据覆盖为星号。
// 对于对象数组（如 Downloaders/MediaServers/Notifications/Storages），优先按 id/name 匹配合并，支持数组重排。
func PreserveMaskedSecrets(existing, incoming any) any {
	if existing == nil {
		return incoming
	}
	switch inc := incoming.(type) {
	case string:
		if isMaskedPlaceholder(inc) {
			if origStr, ok := existing.(string); ok && strings.TrimSpace(origStr) != "" {
				return origStr
			}
		}
		return inc
	case map[string]any:
		origMap, ok := existing.(map[string]any)
		if !ok {
			return inc
		}
		out := make(map[string]any, len(inc))
		for k, v := range inc {
			if origVal, exists := origMap[k]; exists {
				out[k] = PreserveMaskedSecrets(origVal, v)
			} else {
				out[k] = v
			}
		}
		return out
	case []any:
		origSlice, ok := existing.([]any)
		if !ok {
			return inc
		}
		byID := make(map[string]any)
		byName := make(map[string]any)
		for _, item := range origSlice {
			if m, ok := item.(map[string]any); ok {
				if idStr := stringField(m, "id"); idStr != "" {
					byID[idStr] = item
				}
				if nameStr := stringField(m, "name"); nameStr != "" {
					byName[nameStr] = item
				}
			}
		}
		out := make([]any, len(inc))
		for i, item := range inc {
			var matched any
			if m, isObj := item.(map[string]any); isObj {
				if idStr := stringField(m, "id"); idStr != "" {
					matched = byID[idStr]
				}
				if matched == nil {
					if nameStr := stringField(m, "name"); nameStr != "" {
						matched = byName[nameStr]
					}
				}
				// 对象数组按 id/name 匹配失败时严禁按数组下标回退继承旧项密钥
			} else if i < len(origSlice) {
				if _, origIsObj := origSlice[i].(map[string]any); !origIsObj {
					matched = origSlice[i]
				}
			}
			if matched != nil {
				out[i] = PreserveMaskedSecrets(matched, item)
			} else {
				out[i] = item
			}
		}
		return out
	default:
		return incoming
	}
}

func stringField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func isMaskedPlaceholder(s string) bool {
	trimmed := strings.TrimSpace(s)
	return trimmed == "******" || strings.Contains(trimmed, "******")
}

func isSecretFieldOrProxy(key string) bool {
	if IsSensitiveBusinessKey(key) {
		return true
	}
	return strings.Contains(strings.ToUpper(strings.TrimSpace(key)), "PROXY")
}

// IsStructuredArraySettingKey 判断配置键是否为需要稳定不可变项 ID 的结构化服务数组。
func IsStructuredArraySettingKey(key string) bool {
	upper := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(key)), "ENV:")
	switch upper {
	case "DOWNLOADERS", "MEDIASERVERS", "STORAGES", "NOTIFICATIONS":
		return true
	default:
		return false
	}
}

func generateStructuredItemID(used map[string]struct{}) string {
	var buf [8]byte
	for i := 0; i < 16; i++ {
		if _, err := rand.Read(buf[:]); err == nil {
			cand := "cfg_" + hex.EncodeToString(buf[:])
			if _, exists := used[cand]; !exists {
				return cand
			}
		}
	}
	return "cfg_fallback_" + strconv.Itoa(len(used)+1)
}

// EnsureStructuredItemIDs 为 Downloaders/MediaServers/Storages/Notifications 等结构化数组项
// 补齐不可变稳定 id（保留已有非空 id 不变），确保前端/客户端改名后仍可按 id 精确匹配保留原密钥（BUG-264）。
func EnsureStructuredItemIDs(key string, val any) (any, bool) {
	if !IsStructuredArraySettingKey(key) {
		return val, false
	}
	arr, ok := val.([]any)
	if !ok || len(arr) == 0 {
		return val, false
	}
	used := make(map[string]struct{}, len(arr))
	for _, item := range arr {
		if m, isObj := item.(map[string]any); isObj {
			if idStr := stringField(m, "id"); idStr != "" {
				used[idStr] = struct{}{}
			}
		}
	}
	changed := false
	out := make([]any, len(arr))
	for i, item := range arr {
		m, isObj := item.(map[string]any)
		if !isObj {
			out[i] = item
			continue
		}
		if idStr := stringField(m, "id"); idStr != "" {
			out[i] = item
			continue
		}
		cloned := make(map[string]any, len(m)+1)
		for k, v := range m {
			cloned[k] = v
		}
		newID := generateStructuredItemID(used)
		used[newID] = struct{}{}
		cloned["id"] = newID
		out[i] = cloned
		changed = true
	}
	if !changed {
		return val, false
	}
	return out, true
}

// HasUnresolvedMaskedSecrets 递归检查值中是否仍残留未匹配的掩码凭据占位符（含 "******"），
// 用于在 PreserveMaskedSecrets 后阻断将真实凭据覆写成星号掩码（BUG-264）。
func HasUnresolvedMaskedSecrets(v any) bool {
	switch x := v.(type) {
	case string:
		return isMaskedPlaceholder(x)
	case map[string]any:
		for k, val := range x {
			if hasUnresolvedMaskedUnderKey(k, val) {
				return true
			}
		}
		return false
	case []any:
		for _, item := range x {
			switch elem := item.(type) {
			case map[string]any, []any:
				if HasUnresolvedMaskedSecrets(elem) {
					return true
				}
			}
		}
		return false
	default:
		return false
	}
}

// HasUnresolvedMaskedSecretsForKey 结合顶层配置键检查是否残留未解析掩码占位符：
// 顶层纯字符串仅当配置键属于敏感凭据/代理键时检测，结构化对象/数组递归检查敏感子键。
func HasUnresolvedMaskedSecretsForKey(topKey string, v any) bool {
	if s, ok := v.(string); ok {
		return isSecretFieldOrProxy(topKey) && isMaskedPlaceholder(s)
	}
	return HasUnresolvedMaskedSecrets(v)
}

func hasUnresolvedMaskedUnderKey(key string, v any) bool {
	switch x := v.(type) {
	case string:
		return isSecretFieldOrProxy(key) && isMaskedPlaceholder(x)
	case map[string]any:
		for k, val := range x {
			if hasUnresolvedMaskedUnderKey(k, val) {
				return true
			}
		}
		return false
	case []any:
		for _, item := range x {
			switch elem := item.(type) {
			case string:
				if isSecretFieldOrProxy(key) && isMaskedPlaceholder(elem) {
					return true
				}
			case map[string]any, []any:
				if hasUnresolvedMaskedUnderKey(key, elem) {
					return true
				}
			}
		}
		return false
	default:
		return false
	}
}

// SettingModuleMeta 描述五域十五模块设置中心的一级域与二级模块结构。
type SettingModuleMeta struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	ConfigKeys  []string `json:"config_keys"`
}

// SettingDomainMeta 描述五域设置中心的一级业务域。
type SettingDomainMeta struct {
	ID      string              `json:"id"`
	Title   string              `json:"title"`
	Modules []SettingModuleMeta `json:"modules"`
}

// SettingsDomainsMeta 返回计划第 8.2 节定义的「5 大业务域 × 15 高内聚模块」完整目录。
func SettingsDomainsMeta() []SettingDomainMeta {
	return []SettingDomainMeta{
		{
			ID:    "connections",
			Title: "连接与节点",
			Modules: []SettingModuleMeta{
				{ID: "storage_115", Title: "115 与存储实例", Description: "115 PKCE + 多端 Cookie 双通道、QoS 限流与 CloudGuard 护盾、本地/WebDAV 存储", ConfigKeys: []string{"Storages", "Cloud115Config"}},
				{ID: "downloaders", Title: "下载器与路径映射", Description: "qBittorrent / Transmission / rTorrent 实例管理、容器路径映射与排除标签", ConfigKeys: []string{"Downloaders", "TransferExcludeTags"}},
				{ID: "mediaservers", Title: "媒体服务器", Description: "Emby / Jellyfin / Plex / 绿联影视多实例、防抖局部刷新策略与 Emby 删片二次确认总开关", ConfigKeys: []string{"MediaServers", "EmbyDeleteConfirmEnabled"}},
				{ID: "sites_network", Title: "站点认证、同步与网络代理", Description: "站点认证状态卡、CookieCloud、全局代理、GitHub 加速前缀与 SiteHealthSentinel 熔断阈值", ConfigKeys: []string{"UserSiteAuthParams", "COOKIECLOUD_HOST", "COOKIECLOUD_KEY", "PROXY_HOST", "GITHUB_PROXY"}},
			},
		},
		{
			ID:    "neowarp",
			Title: "直链与反代 (Neo-Warp)",
			Modules: []SettingModuleMeta{
				{ID: "neowarp_core", Title: "Emby/Jellyfin/绿联 302 反代总控", Description: "反代监听端口、/redirect 签名、PlaybackInfo 强制直连与 Web 跨域补丁（不含 Plex 反代）", ConfigKeys: []string{"NeoWarpConfig"}},
				{ID: "neowarp_prewarm", Title: "极速起播与预热缓存", Description: "直链缓存 TTL、UA/IP 分桶、详情页 T-3s 抢跑与片尾 T-180s 预解析、MediaStreams 持久化", ConfigKeys: []string{"NeoWarpPrewarmConfig"}},
				{ID: "neowarp_edge", Title: "字幕、图片缓存与客户端管控", Description: "海报/字幕热缓存、Emby SRT->ASS 安全转换模板与客户端 UA 黑白名单", ConfigKeys: []string{"NeoWarpEdgeConfig"}},
			},
		},
		{
			ID:    "recognition",
			Title: "识别与刮削",
			Modules: []SettingModuleMeta{
				{ID: "neolex_words", Title: "Go 词法 (NeoLex v2) 与词表", Description: "四类 CustomIdentifiers、集偏移、内容变体词、自定义制作组与远程词表同步", ConfigKeys: []string{"CustomIdentifiers", "CustomReleaseGroups", "WordsSyncSources"}},
				{ID: "extmodel_tslm", Title: "外置 TSLM 模型网关", Description: "extmodel Endpoint、5 档协同模式、置信度阈值、熔断与探活", ConfigKeys: []string{"ExtModelConfig"}},
				{ID: "metadata_category", Title: "元数据源与二级分类", Description: "TMDB / 豆瓣 / Bangumi / TVDB 优先级、刮削开关与内置可视化 category.yaml 编辑", ConfigKeys: []string{"RECOGNIZE_SOURCE", "TMDB_API_KEY", "TMDB_IMAGE_DOMAIN", "ScrapingSwitchs", "CategoryYAML"}},
			},
		},
		{
			ID:    "transfer_strm",
			Title: "整理与 STRM",
			Modules: []SettingModuleMeta{
				{ID: "directories", Title: "目录整理与入库流水线", Description: "源目录到目标存储映射、联动 STRM 输出目录与排除词", ConfigKeys: []string{"Directories", "TransferExcludeWords"}},
				{ID: "rename_templates", Title: "重命名模板与占位符", Description: "电影/剧集 Jinja2 (pongo2) 模板、一键预设与自定义占位符", ConfigKeys: []string{"MOVIE_RENAME_FORMAT", "TV_RENAME_FORMAT", "Customization"}},
				{ID: "strm_lifeevent", Title: "STRM 策略与 LifeEvent 同步", Description: "STRM URL 模板、伴生字幕跟随、115 生活事件游标轮询与 12 子库周期审计", ConfigKeys: []string{"StrmPolicyConfig"}},
			},
		},
		{
			ID:    "rules_system",
			Title: "规则、通知与系统",
			Modules: []SettingModuleMeta{
				{ID: "filter_subscribe", Title: "过滤洗版与订阅搜索策略", Description: "L1+L2+L3 三层规则组、同档分差、二级分类自动填充与跨站早停策略", ConfigKeys: []string{"StructuredFilterProfiles", "SubscribeCategoryRules", "SearchFilterRuleGroup", "SubscribeFilterRuleGroup"}},
				{ID: "notify_auth_sys", Title: "通知、权限外观与系统维护", Description: "Telegram / 企业微信 / AppPush、用户与 MFA/MCP 令牌、主题密度、定时任务与备份", ConfigKeys: []string{"Notifications", "NotificationTemplates", "ADVANCED_MODE", "LOG_LEVEL"}},
			},
		},
	}
}
