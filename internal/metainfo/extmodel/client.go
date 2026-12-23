// Package extmodel 实现外置 TSLM (v1/v2) HTTP 模型网关与 NeoLex v2 混合识别编排器。
// 遵循架构铁律：主二进制零内嵌模型权重或 Python/ONNX 进程，按 []rune 码点偏移精确对齐实体，
// 内置 singleflight 并发去重、(sha1, model_hash) 缓存与 3 次失败 60s 熔断无感降级回 NeoLex v2。
package extmodel

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

// Mode 定义外置 TSLM 协同的 5 档运行模式。
type Mode string

const (
	ModeOff               Mode = "off"                 // 纯 Go NeoLex v2 毫秒解析
	ModeIngestAndFallback Mode = "ingest_and_fallback" // 默认：入库整理或低置信/歧义时触发外置模型兜底
	ModeBatchAll          Mode = "batch_all"           // 搜种结果 MicroBatch 批量请求
	ModePreferModel       Mode = "prefer_model"        // 外置模型高优仲裁
	ModeShadowCompare     Mode = "shadow_compare"      // 影子模式：仅异步比对记录 Diff 指标，不改变线上结果
)

// Config 控制外置 TSLM HTTP 网关配置。
type Config struct {
	Endpoint            string        `json:"endpoint"`
	BearerToken         string        `json:"bearer_token,omitempty"`
	Mode                Mode          `json:"mode"`
	ConfidenceThreshold float64       `json:"confidence_threshold"` // 默认 0.85
	Timeout             time.Duration `json:"timeout"`              // 默认 3s
	BatchSize           int           `json:"batch_size"`           // 默认 32
	CacheMaxEntries     int           `json:"cache_max_entries"`    // 默认 4096
	CircuitThreshold    int           `json:"circuit_threshold"`    // 默认 3 次连续失败
	CircuitCooldown     time.Duration `json:"circuit_cooldown"`     // 默认 60s
	HTTPClient          *http.Client  `json:"-"`
}

func (c *Config) withDefaults() Config {
	out := *c
	out.Endpoint = strings.TrimRight(strings.TrimSpace(out.Endpoint), "/")
	if out.Mode == "" {
		out.Mode = ModeIngestAndFallback
	}
	if out.ConfidenceThreshold <= 0 || out.ConfidenceThreshold > 1 {
		out.ConfidenceThreshold = 0.85
	}
	if out.Timeout <= 0 {
		out.Timeout = 3 * time.Second
	}
	if out.BatchSize <= 0 {
		out.BatchSize = 32
	}
	if out.CacheMaxEntries <= 0 {
		out.CacheMaxEntries = 4096
	}
	if out.CircuitThreshold <= 0 {
		out.CircuitThreshold = 3
	}
	if out.CircuitCooldown <= 0 {
		out.CircuitCooldown = 60 * time.Second
	}
	if out.HTTPClient == nil {
		out.HTTPClient = &http.Client{
			Timeout: out.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return out
}

// Capabilities 表示 GET /api/capabilities 返回的 TSLM v2 能力探测响应。
type Capabilities struct {
	Version      string   `json:"version"`
	Protocol     string   `json:"protocol"` // v1 | v2
	ModelHash    string   `json:"model_hash"`
	SupportsV2   bool     `json:"supports_v2"`
	MaxBatchSize int      `json:"max_batch_size,omitempty"`
	Entities     []string `json:"entities,omitempty"`
}

// EntitySpan 表示模型返回的单条基于 []rune 码点偏移的实体标注（覆盖 34 类 PT/0day 实体）。
type EntitySpan struct {
	Label      string  `json:"label"`
	Start      int     `json:"start"`      // rune 起点（含）
	End        int     `json:"end"`        // rune 终点（不含）
	Text       string  `json:"text"`       // 可选原文，用于校验对齐
	Confidence float64 `json:"confidence"` // [0, 1]
	Source     string  `json:"source"`     // title | subtitle
}

// Prediction 表示单条输入的模型预测结果。
type Prediction struct {
	Protocol   string       `json:"protocol"` // tslm_v1 | tslm_v2
	ModelHash  string       `json:"model_hash"`
	Entities   []EntitySpan `json:"entities"`
	Confidence float64      `json:"confidence"`
	FromCache  bool         `json:"from_cache,omitempty"`
}

// ShadowDiffRecord 记录 shadow_compare 模式下的 NeoLex v2 vs TSLM 差异样本（不干扰线上结果）。
type ShadowDiffRecord struct {
	Timestamp     time.Time `json:"timestamp"`
	Title         string    `json:"title"`
	Subtitle      string    `json:"subtitle,omitempty"`
	NeoLexTitle   string    `json:"neolex_title"`
	ModelTitle    string    `json:"model_title"`
	NeoLexSeason  *int      `json:"neolex_season,omitempty"`
	ModelSeason   *int      `json:"model_season,omitempty"`
	NeoLexEpisode *int      `json:"neolex_episode,omitempty"`
	ModelEpisode  *int      `json:"model_episode,omitempty"`
	ModelHash     string    `json:"model_hash,omitempty"`
}

// Metrics 快照模型网关运行指标（缓存命中、熔断状态、影子对比差异计数）。
type Metrics struct {
	Requests       int64  `json:"requests"`
	CacheHits      int64  `json:"cache_hits"`
	Failures       int64  `json:"failures"`
	CircuitOpen    bool   `json:"circuit_open"`
	ModelHash      string `json:"model_hash"`
	Protocol       string `json:"protocol"`
	ShadowCompared int64  `json:"shadow_compared"`
	ShadowDiffs    int64  `json:"shadow_diffs"`
}

// CircuitOpenError 在熔断器处于开启冷却态时返回，调用方应无感退回 NeoLex v2。
var ErrCircuitOpen = errors.New("extmodel: circuit breaker open")

type cacheEntry struct {
	key  string
	pred *Prediction
}

// Client 封装 TSLM v1/v2 HTTP 通信、能力探测、LRU 缓存、singleflight 去重与 3 次失败 60s 熔断器。
type Client struct {
	cfgMu sync.RWMutex
	cfg   Config
	sf    singleflight.Group
	capSF singleflight.Group

	capMu    sync.RWMutex
	caps     *Capabilities
	capsDone bool

	cbMu          sync.Mutex
	consecFails   int
	circuitOpenTo time.Time

	cacheMu   sync.Mutex
	cacheList *list.List
	cacheMap  map[string]*list.Element

	reqs       atomic.Int64
	cacheHits  atomic.Int64
	failures   atomic.Int64
	shadowCnt  atomic.Int64
	shadowDiff atomic.Int64

	diffMu    sync.Mutex
	shadowLog []ShadowDiffRecord
	nowFn     func() time.Time
}

// NewClient 创建外置 TSLM HTTP 网关客户端。
func NewClient(cfg Config) *Client {
	c := cfg.withDefaults()
	return &Client{
		cfg:       c,
		cacheList: list.New(),
		cacheMap:  make(map[string]*list.Element, min(c.CacheMaxEntries, 256)),
		nowFn:     time.Now,
	}
}

// Config 返回当前客户端配置快照。
func (c *Client) Config() Config {
	c.cfgMu.RLock()
	cfg := c.cfg
	c.cfgMu.RUnlock()
	return cfg
}

// UpdateConfig 线程安全地热更新外置 TSLM 网关配置；当网关地址或令牌变化时自动重置能力探测缓存与熔断器。
func (c *Client) UpdateConfig(cfg Config) {
	if c == nil {
		return
	}
	next := cfg.withDefaults()
	c.cfgMu.Lock()
	prev := c.cfg
	c.cfg = next
	c.cfgMu.Unlock()

	if prev.Endpoint != next.Endpoint || prev.BearerToken != next.BearerToken {
		c.capMu.Lock()
		c.caps = nil
		c.capsDone = false
		c.capMu.Unlock()
	}
	c.cbMu.Lock()
	c.consecFails = 0
	c.circuitOpenTo = time.Time{}
	c.cbMu.Unlock()
}

func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 256<<10))
	_ = body.Close()
}

func validateEndpoint(endpoint string) error {
	if endpoint == "" {
		return errors.New("extmodel: endpoint is empty")
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("extmodel: 网关地址无效: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return errors.New("extmodel: 网关地址仅支持 http:// 或 https://")
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return errors.New("extmodel: 网关地址缺少主机名")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("extmodel: 网关地址不允许包含认证信息、查询参数或锚点")
	}
	lowerHost := strings.ToLower(strings.TrimSuffix(host, "."))
	if lowerHost == "metadata.google.internal" || lowerHost == "metadata.goog" {
		return errors.New("extmodel: 禁止访问云元数据地址")
	}
	if addr, err := netip.ParseAddr(lowerHost); err == nil {
		addr = addr.Unmap()
		if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsUnspecified() || addr.IsMulticast() {
			return errors.New("extmodel: 禁止访问链路本地、未指定或组播地址")
		}
	}
	return nil
}

func truncateRunes(s string, maxLen int) string {
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen]) + "..."
}

// ProbeCapabilities 探测远端模型服务能力（GET /api/capabilities）；
// 若返回 404，会继续以 POST /api/predict 实测校验是否为有效 TSLM v1 服务，避免任意 404 路由被误判为连通。
func (c *Client) ProbeCapabilities(ctx context.Context) (*Capabilities, error) {
	cfg := c.Config()
	if err := validateEndpoint(cfg.Endpoint); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.Endpoint+"/api/capabilities", nil)
	if err != nil {
		return nil, err
	}
	c.attachHeadersWith(req, cfg.BearerToken)

	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		c.recordFailure()
		return nil, err
	}

	if resp.StatusCode == http.StatusNotFound {
		drainAndClose(resp.Body)
		caps, perr := c.probeV1Predict(ctx)
		if perr != nil {
			c.recordFailure()
			return nil, perr
		}
		c.setCapabilities(caps)
		c.recordSuccess()
		return caps, nil
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		c.recordFailure()
		return nil, fmt.Errorf("extmodel: /api/capabilities 鉴权失败 (HTTP %d)，请检查访问令牌", resp.StatusCode)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		c.recordFailure()
		return nil, fmt.Errorf("extmodel: /api/capabilities 返回重定向 (HTTP %d)，请填写最终直连网关地址", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.recordFailure()
		return nil, fmt.Errorf("extmodel: capabilities HTTP %d", resp.StatusCode)
	}
	var caps Capabilities
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&caps); err != nil {
		c.recordFailure()
		return nil, err
	}
	caps.Protocol = strings.ToLower(strings.TrimSpace(caps.Protocol))
	caps.Version = strings.TrimSpace(caps.Version)
	caps.ModelHash = strings.TrimSpace(caps.ModelHash)
	if caps.Protocol != "" && caps.Protocol != "v1" && caps.Protocol != "v2" {
		c.recordFailure()
		return nil, fmt.Errorf("extmodel: capabilities 协议版本无效: %q", truncateRunes(caps.Protocol, 32))
	}
	hasSignal := caps.Protocol != "" || caps.SupportsV2 || caps.ModelHash != "" || caps.MaxBatchSize > 0 || len(caps.Entities) > 0
	if !hasSignal {
		c.recordFailure()
		return nil, errors.New("extmodel: /api/capabilities 响应缺少有效 TSLM 能力字段，目标地址不是有效的 TSLM 服务")
	}
	if caps.Protocol == "" {
		trimmedVer := strings.TrimPrefix(strings.ToLower(caps.Version), "v")
		if caps.SupportsV2 || strings.HasPrefix(trimmedVer, "2") {
			caps.Protocol = "v2"
			caps.SupportsV2 = true
		} else {
			caps.Protocol = "v1"
			caps.SupportsV2 = false
		}
	} else if caps.Protocol == "v2" {
		caps.SupportsV2 = true
	} else if caps.Protocol == "v1" {
		caps.SupportsV2 = false
	}
	if caps.Version == "" {
		caps.Version = caps.Protocol
	}
	if caps.ModelHash == "" {
		caps.ModelHash = caps.Protocol + "-default"
	}
	c.setCapabilities(capsPtr(caps))
	c.recordSuccess()
	return &caps, nil
}

type v1ProbeResp struct {
	Entities  *[]EntitySpan `json:"entities"`
	Results   *[]EntitySpan `json:"results"`
	ModelHash string        `json:"model_hash"`
}

func hasValidProbeEntity(spans []EntitySpan) bool {
	if len(spans) == 0 {
		return true
	}
	for _, sp := range spans {
		if strings.TrimSpace(sp.Label) != "" && (strings.TrimSpace(sp.Text) != "" || sp.End > sp.Start) {
			return true
		}
	}
	return false
}

func (c *Client) probeV1Predict(ctx context.Context) (*Capabilities, error) {
	cfg := c.Config()
	const sampleTitle = "The.Matrix.1999.1080p.BluRay.x264-GRP"
	body, _ := json.Marshal(v1PredictReq{
		Text:  sampleTitle,
		Title: sampleTitle,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.Endpoint+"/api/predict", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.attachHeadersWith(req, cfg.BearerToken)

	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("extmodel: /api/capabilities 返回 404，降级探测 /api/predict 失败: %w", err)
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("extmodel: /api/predict 鉴权失败 (HTTP %d)，请检查访问令牌", resp.StatusCode)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, fmt.Errorf("extmodel: /api/predict 返回重定向 (HTTP %d)，请填写最终直连网关地址", resp.StatusCode)
	}
	if resp.StatusCode >= 500 {
		return nil, fmt.Errorf("extmodel: /api/predict 上游服务异常 (HTTP %d)", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("extmodel: /api/capabilities 返回 404，降级探测 /api/predict 失败 (HTTP %d)，目标地址不是有效的 TSLM 服务", resp.StatusCode)
	}
	var out v1ProbeResp
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return nil, fmt.Errorf("extmodel: /api/predict 响应非有效 JSON: %w", err)
	}
	var spans []EntitySpan
	switch {
	case out.Entities != nil:
		spans = *out.Entities
	case out.Results != nil:
		spans = *out.Results
	default:
		return nil, errors.New("extmodel: /api/predict 响应缺少 entities/results 字段，目标地址不是有效的 TSLM 服务")
	}
	if !hasValidProbeEntity(spans) {
		return nil, errors.New("extmodel: /api/predict 实体结构不符合 TSLM 协议，目标地址不是有效的 TSLM 服务")
	}
	modelHash := strings.TrimSpace(out.ModelHash)
	if modelHash == "" {
		modelHash = "v1-default"
	}
	return &Capabilities{
		Version:    "v1",
		Protocol:   "v1",
		ModelHash:  modelHash,
		SupportsV2: false,
	}, nil
}

func capsPtr(c Capabilities) *Capabilities { return &c }

func (c *Client) setCapabilities(caps *Capabilities) {
	c.capMu.Lock()
	c.caps = caps
	c.capsDone = true
	c.capMu.Unlock()
}

func (c *Client) ensureCapabilities(ctx context.Context) (*Capabilities, error) {
	c.capMu.RLock()
	if c.capsDone && c.caps != nil {
		cp := *c.caps
		c.capMu.RUnlock()
		return &cp, nil
	}
	c.capMu.RUnlock()

	v, err, _ := c.capSF.Do("caps", func() (any, error) {
		c.capMu.RLock()
		if c.capsDone && c.caps != nil {
			cp := *c.caps
			c.capMu.RUnlock()
			return &cp, nil
		}
		c.capMu.RUnlock()
		return c.ProbeCapabilities(ctx)
	})
	if err != nil {
		return nil, err
	}
	cp := *(v.(*Capabilities))
	return &cp, nil
}

func (c *Client) isCircuitOpen() bool {
	c.cbMu.Lock()
	defer c.cbMu.Unlock()
	if c.circuitOpenTo.IsZero() {
		return false
	}
	if c.nowFn().Before(c.circuitOpenTo) {
		return true
	}
	// 冷却期结束，进入半开探测
	c.circuitOpenTo = time.Time{}
	c.consecFails = 0
	return false
}

func (c *Client) recordFailure() {
	cfg := c.Config()
	c.failures.Add(1)
	c.cbMu.Lock()
	c.consecFails++
	if c.consecFails >= cfg.CircuitThreshold {
		c.circuitOpenTo = c.nowFn().Add(cfg.CircuitCooldown)
	}
	c.cbMu.Unlock()
}

func (c *Client) recordSuccess() {
	c.cbMu.Lock()
	c.consecFails = 0
	c.circuitOpenTo = time.Time{}
	c.cbMu.Unlock()
}

func (c *Client) makeCacheKey(title, subtitle, modelHash string) string {
	h := sha1.New()
	_, _ = io.WriteString(h, title)
	_, _ = io.WriteString(h, "\x00")
	_, _ = io.WriteString(h, subtitle)
	return hex.EncodeToString(h.Sum(nil)) + ":" + modelHash
}

func (c *Client) getCache(key string) *Prediction {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if elem, ok := c.cacheMap[key]; ok {
		c.cacheList.MoveToBack(elem)
		cached := elem.Value.(cacheEntry).pred
		p := *cached
		p.Entities = append([]EntitySpan(nil), cached.Entities...)
		p.FromCache = true
		c.cacheHits.Add(1)
		return &p
	}
	return nil
}

func (c *Client) putCache(key string, pred *Prediction) {
	if pred == nil {
		return
	}
	copied := *pred
	copied.Entities = append([]EntitySpan(nil), pred.Entities...)
	copied.FromCache = false

	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if elem, ok := c.cacheMap[key]; ok {
		elem.Value = cacheEntry{key: key, pred: &copied}
		c.cacheList.MoveToBack(elem)
		return
	}
	maxEntries := c.Config().CacheMaxEntries
	elem := c.cacheList.PushBack(cacheEntry{key: key, pred: &copied})
	c.cacheMap[key] = elem
	for c.cacheList.Len() > maxEntries {
		front := c.cacheList.Front()
		if front == nil {
			break
		}
		ev := front.Value.(cacheEntry)
		delete(c.cacheMap, ev.key)
		c.cacheList.Remove(front)
	}
}

// Predict 单条预测（自动走缓存 + singleflight 去重 + 熔断保护）。
func (c *Client) Predict(ctx context.Context, title, subtitle string) (*Prediction, error) {
	if c.Config().Endpoint == "" {
		return nil, errors.New("extmodel: endpoint not configured")
	}
	if c.isCircuitOpen() {
		return nil, ErrCircuitOpen
	}
	caps, err := c.ensureCapabilities(ctx)
	if err != nil {
		return nil, err
	}
	return c.predictWithCaps(ctx, title, subtitle, caps)
}

func (c *Client) predictWithCaps(ctx context.Context, title, subtitle string, caps *Capabilities) (*Prediction, error) {
	cacheKey := c.makeCacheKey(title, subtitle, caps.ModelHash)
	if hit := c.getCache(cacheKey); hit != nil {
		return hit, nil
	}

	v, err, _ := c.sf.Do(cacheKey, func() (any, error) {
		if hit := c.getCache(cacheKey); hit != nil {
			return hit, nil
		}
		if c.isCircuitOpen() {
			return nil, ErrCircuitOpen
		}
		var pred *Prediction
		var err error
		if caps.SupportsV2 {
			batch, berr := c.callV2Batch(ctx, []domain.RecognizeInput{{Title: title, Subtitle: subtitle}}, caps.ModelHash)
			if berr == nil && len(batch) == 1 {
				pred = batch[0]
			} else {
				err = berr
			}
		} else {
			pred, err = c.callV1Single(ctx, title, subtitle, caps.ModelHash)
		}
		if err != nil {
			return nil, err
		}
		c.putCache(cacheKey, pred)
		return pred, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*Prediction), nil
}

// PredictBatch 批量 MicroBatch 预测（v2 直发 /api/v2/predict/batch，v1 自动逐条回退，命中缓存项跳过请求）。
func (c *Client) PredictBatch(ctx context.Context, items []domain.RecognizeInput) ([]*Prediction, error) {
	if len(items) == 0 {
		return nil, nil
	}
	cfg := c.Config()
	if cfg.Endpoint == "" {
		return nil, errors.New("extmodel: endpoint not configured")
	}
	if c.isCircuitOpen() {
		return nil, ErrCircuitOpen
	}
	caps, err := c.ensureCapabilities(ctx)
	if err != nil {
		return nil, err
	}
	results := make([]*Prediction, len(items))
	var missIdx []int
	var missItems []domain.RecognizeInput

	for i, it := range items {
		ck := c.makeCacheKey(it.Title, it.Subtitle, caps.ModelHash)
		if hit := c.getCache(ck); hit != nil {
			results[i] = hit
		} else {
			missIdx = append(missIdx, i)
			missItems = append(missItems, it)
		}
	}
	if len(missItems) == 0 {
		return results, nil
	}

	if caps.SupportsV2 {
		batchSize := cfg.BatchSize
		if caps.MaxBatchSize > 0 && caps.MaxBatchSize < batchSize {
			batchSize = caps.MaxBatchSize
		}
		for start := 0; start < len(missItems); start += batchSize {
			end := min(start+batchSize, len(missItems))
			preds, err := c.callV2Batch(ctx, missItems[start:end], caps.ModelHash)
			if err != nil {
				return nil, err
			}
			for k, p := range preds {
				origIdx := missIdx[start+k]
				results[origIdx] = p
				ck := c.makeCacheKey(missItems[start+k].Title, missItems[start+k].Subtitle, caps.ModelHash)
				c.putCache(ck, p)
			}
		}
		return results, nil
	}

	// v1 兼容逐条预测（复用已探测的 caps，避免重复探活）
	for k, it := range missItems {
		p, err := c.predictWithCaps(ctx, it.Title, it.Subtitle, caps)
		if err != nil {
			return nil, err
		}
		results[missIdx[k]] = p
	}
	return results, nil
}

func (c *Client) attachHeaders(req *http.Request) {
	c.attachHeadersWith(req, c.Config().BearerToken)
}

func (c *Client) attachHeadersWith(req *http.Request, token string) {
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

type v1PredictReq struct {
	Text     string `json:"text"`
	Title    string `json:"title,omitempty"`
	Subtitle string `json:"subtitle,omitempty"`
}

type v1PredictResp struct {
	Entities   []EntitySpan `json:"entities"`
	Results    []EntitySpan `json:"results"`
	ModelHash  string       `json:"model_hash"`
	Confidence float64      `json:"confidence"`
}

func (c *Client) callV1Single(ctx context.Context, title, subtitle, modelHash string) (*Prediction, error) {
	cfg := c.Config()
	c.reqs.Add(1)
	body, _ := json.Marshal(v1PredictReq{
		Text:     title,
		Title:    title,
		Subtitle: subtitle,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.Endpoint+"/api/predict", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.attachHeadersWith(req, cfg.BearerToken)

	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		c.recordFailure()
		return nil, err
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.recordFailure()
		return nil, fmt.Errorf("extmodel v1 HTTP %d", resp.StatusCode)
	}
	var out v1PredictResp
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&out); err != nil {
		c.recordFailure()
		return nil, err
	}
	c.recordSuccess()
	ents := out.Entities
	if len(ents) == 0 {
		ents = out.Results
	}
	mh := out.ModelHash
	if mh == "" {
		mh = modelHash
	}
	conf := out.Confidence
	if conf <= 0 {
		conf = averageEntityConfidence(ents)
	}
	return &Prediction{
		Protocol:   "tslm_v1",
		ModelHash:  mh,
		Entities:   alignRuneSpans(title, subtitle, ents),
		Confidence: conf,
	}, nil
}

type v2BatchReq struct {
	Items []v2BatchItem `json:"items"`
}

type v2BatchItem struct {
	Title    string `json:"title"`
	Subtitle string `json:"subtitle,omitempty"`
}

type v2BatchResp struct {
	ModelHash string `json:"model_hash"`
	Items     []struct {
		Entities   []EntitySpan `json:"entities"`
		Confidence float64      `json:"confidence"`
	} `json:"items"`
}

func (c *Client) callV2Batch(ctx context.Context, items []domain.RecognizeInput, modelHash string) ([]*Prediction, error) {
	cfg := c.Config()
	c.reqs.Add(1)
	reqBody := v2BatchReq{Items: make([]v2BatchItem, len(items))}
	for i, it := range items {
		reqBody.Items[i] = v2BatchItem{Title: it.Title, Subtitle: it.Subtitle}
	}
	body, _ := json.Marshal(reqBody)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.Endpoint+"/api/v2/predict/batch", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.attachHeadersWith(req, cfg.BearerToken)

	resp, err := cfg.HTTPClient.Do(req)
	if err != nil {
		c.recordFailure()
		return nil, err
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		c.recordFailure()
		return nil, fmt.Errorf("extmodel v2 HTTP %d", resp.StatusCode)
	}
	var out v2BatchResp
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		c.recordFailure()
		return nil, err
	}
	if len(out.Items) != len(items) {
		c.recordFailure()
		return nil, fmt.Errorf("extmodel v2 响应条目数不匹配: want %d got %d", len(items), len(out.Items))
	}
	c.recordSuccess()

	mh := out.ModelHash
	if mh == "" {
		mh = modelHash
	}
	preds := make([]*Prediction, len(items))
	for i, item := range out.Items {
		conf := item.Confidence
		if conf <= 0 {
			conf = averageEntityConfidence(item.Entities)
		}
		preds[i] = &Prediction{
			Protocol:   "tslm_v2",
			ModelHash:  mh,
			Entities:   alignRuneSpans(items[i].Title, items[i].Subtitle, item.Entities),
			Confidence: conf,
		}
	}
	return preds, nil
}

// alignRuneSpans 严格按 []rune 码点偏移切片提取并校验实体文本，杜绝 UTF-8 字节与 Python/Unicode 码点错位或前导空白静默篡改。
func alignRuneSpans(title, subtitle string, spans []EntitySpan) []EntitySpan {
	titleRunes := []rune(title)
	subRunes := []rune(subtitle)
	out := make([]EntitySpan, 0, len(spans))
	for _, sp := range spans {
		srcRunes := titleRunes
		srcStr := title
		if sp.Source == "subtitle" {
			srcRunes = subRunes
			srcStr = subtitle
		}
		if sp.Start >= 0 && sp.End > sp.Start && sp.End <= len(srcRunes) {
			sliced := string(srcRunes[sp.Start:sp.End])
			if sp.Text == "" || sliced == sp.Text {
				sp.Text = sliced
			} else if sp.Text != "" {
				// 偏移与服务端原文不一致时（例如历史服务误 .strip()），尝试精确子串回退定位；无法定位则丢弃损坏 span
				idx := strings.Index(srcStr, sp.Text)
				if idx < 0 {
					continue
				}
				startRune := len([]rune(srcStr[:idx]))
				endRune := startRune + len([]rune(sp.Text))
				sp.Start = startRune
				sp.End = endRune
			}
		}
		if sp.Text != "" {
			out = append(out, sp)
		}
	}
	return out
}

func averageEntityConfidence(spans []EntitySpan) float64 {
	if len(spans) == 0 {
		return 0
	}
	sum := 0.0
	cnt := 0
	for _, s := range spans {
		if s.Confidence > 0 {
			sum += s.Confidence
			cnt++
		}
	}
	if cnt == 0 {
		return 0.88
	}
	return sum / float64(cnt)
}

// Metrics 返回当前网关指标快照。
func (c *Client) Metrics() Metrics {
	c.capMu.RLock()
	mh, proto := "", ""
	if c.caps != nil {
		mh = c.caps.ModelHash
		proto = c.caps.Protocol
	}
	c.capMu.RUnlock()
	return Metrics{
		Requests:       c.reqs.Load(),
		CacheHits:      c.cacheHits.Load(),
		Failures:       c.failures.Load(),
		CircuitOpen:    c.isCircuitOpen(),
		ModelHash:      mh,
		Protocol:       proto,
		ShadowCompared: c.shadowCnt.Load(),
		ShadowDiffs:    c.shadowDiff.Load(),
	}
}

// ShadowDiffs 返回影子对比模式下收集的差异记录快照。
func (c *Client) ShadowDiffs() []ShadowDiffRecord {
	c.diffMu.Lock()
	defer c.diffMu.Unlock()
	return append([]ShadowDiffRecord(nil), c.shadowLog...)
}

// =========================================================================
// HybridRecognizer：将 NeoLex v2 与 extmodel 按 5 档模式无缝组合为统一 domain.MediaRecognizer
// =========================================================================

// HybridRecognizer 实现 domain.MediaRecognizer，按配置的 5 档模式协调 NeoLex v2 与外置 TSLM。
type HybridRecognizer struct {
	neolex    *metainfo.Engine
	client    *Client
	shadowSem chan struct{}
}

// NewHybridRecognizer 创建混合识别器（client 为 nil 或模式为 off 时纯走 NeoLex v2）。
func NewHybridRecognizer(neolex *metainfo.Engine, client *Client) *HybridRecognizer {
	if neolex == nil {
		neolex = metainfo.NewEngine(metainfo.ParseOptions{})
	}
	return &HybridRecognizer{
		neolex:    neolex,
		client:    client,
		shadowSem: make(chan struct{}, 4),
	}
}

func snapshotParsedForShadow(base *domain.ParsedMedia) domain.ParsedMedia {
	if base == nil {
		return domain.ParsedMedia{}
	}
	cp := *base
	if base.BeginSeason != nil {
		v := *base.BeginSeason
		cp.BeginSeason = &v
	}
	if base.EndSeason != nil {
		v := *base.EndSeason
		cp.EndSeason = &v
	}
	if base.BeginEpisode != nil {
		v := *base.BeginEpisode
		cp.BeginEpisode = &v
	}
	if base.EndEpisode != nil {
		v := *base.EndEpisode
		cp.EndEpisode = &v
	}
	cp.Tokens = nil
	cp.SpanMaps = nil
	return cp
}

func (h *HybridRecognizer) dispatchShadowSingle(title, subtitle string, base *domain.ParsedMedia) {
	if h == nil || h.client == nil || base == nil || h.client.isCircuitOpen() {
		return
	}
	sem := h.shadowSem
	if sem != nil {
		select {
		case sem <- struct{}{}:
		default:
			// 影子流量超限时主动丢弃，绝不阻塞主链或堆积协程
			return
		}
	}
	snap := snapshotParsedForShadow(base)
	go func() {
		if sem != nil {
			defer func() { <-sem }()
		}
		defer func() { _ = recover() }()
		shadowCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if pred, perr := h.client.Predict(shadowCtx, title, subtitle); perr == nil && pred != nil {
			h.recordShadowDiff(title, subtitle, &snap, pred)
		}
	}()
}

func (h *HybridRecognizer) dispatchShadowBatch(items []domain.RecognizeInput, bases []*domain.ParsedMedia) {
	if h == nil || h.client == nil || len(items) == 0 || len(bases) != len(items) || h.client.isCircuitOpen() {
		return
	}
	sem := h.shadowSem
	if sem != nil {
		select {
		case sem <- struct{}{}:
		default:
			return
		}
	}
	itemsCopy := append([]domain.RecognizeInput(nil), items...)
	snaps := make([]domain.ParsedMedia, len(bases))
	for i, b := range bases {
		snaps[i] = snapshotParsedForShadow(b)
	}
	go func() {
		if sem != nil {
			defer func() { <-sem }()
		}
		defer func() { _ = recover() }()
		shadowCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if preds, perr := h.client.PredictBatch(shadowCtx, itemsCopy); perr == nil {
			for i, pred := range preds {
				if pred != nil && i < len(snaps) {
					h.recordShadowDiff(itemsCopy[i].Title, itemsCopy[i].Subtitle, &snaps[i], pred)
				}
			}
		}
	}()
}

// Parse 实现 domain.MediaRecognizer。
func (h *HybridRecognizer) Parse(ctx context.Context, title, subtitle string, dirChain []string, isFile bool) (*domain.ParsedMedia, error) {
	base, err := h.neolex.Parse(ctx, title, subtitle, dirChain, isFile)
	return h.applyExtModel(ctx, title, subtitle, isFile, base, err)
}

// ParseWithLabels 透传站点标签给底层 NeoLex v2 引擎，并按需融合外置模型结果。
func (h *HybridRecognizer) ParseWithLabels(ctx context.Context, title, subtitle string, labels []string) (*domain.ParsedMedia, error) {
	base, err := h.neolex.ParseWithLabels(ctx, title, subtitle, labels)
	return h.applyExtModel(ctx, title, subtitle, false, base, err)
}

// ParseWithExtra 透传站点标签与订阅级自定义识别词给底层 NeoLex v2 引擎，并按需融合外置模型结果。
func (h *HybridRecognizer) ParseWithExtra(ctx context.Context, title, subtitle string, labels []string, extraCustomWords []string) (*domain.ParsedMedia, error) {
	base, err := h.neolex.ParseWithExtra(ctx, title, subtitle, labels, extraCustomWords)
	return h.applyExtModel(ctx, title, subtitle, false, base, err)
}

// ParseWithExtraFull 在保留 dirChain / isFile / labels 的同时叠加额外自定义识别词，供 .torrent 预检与自动整理链路调用。
func (h *HybridRecognizer) ParseWithExtraFull(ctx context.Context, title, subtitle string, dirChain []string, isFile bool, labels []string, extraCustomWords []string) (*domain.ParsedMedia, error) {
	base, err := h.neolex.ParseWithExtraFull(ctx, title, subtitle, dirChain, isFile, labels, extraCustomWords)
	return h.applyExtModel(ctx, title, subtitle, isFile, base, err)
}

func (h *HybridRecognizer) applyExtModel(ctx context.Context, title, subtitle string, isFile bool, base *domain.ParsedMedia, err error) (*domain.ParsedMedia, error) {
	if err != nil || h.client == nil {
		return base, err
	}
	cfg := h.client.Config()
	if cfg.Mode == ModeOff || cfg.Endpoint == "" {
		return base, err
	}

	mode := cfg.Mode
	switch mode {
	case ModeShadowCompare:
		// 影子模式：有界异步比对记录 Diff 指标，严禁阻塞主链或改动线上返回结果
		h.dispatchShadowSingle(title, subtitle, base)
		return base, nil

	case ModeIngestAndFallback:
		if !shouldFallbackToExtModel(title, subtitle, isFile, base, cfg.ConfidenceThreshold) {
			return base, nil
		}
		if pred, perr := h.client.Predict(ctx, title, subtitle); perr == nil && pred != nil {
			mergePredictionIntoMedia(base, pred, false)
		}
		return base, nil

	case ModeBatchAll, ModePreferModel:
		if pred, perr := h.client.Predict(ctx, title, subtitle); perr == nil && pred != nil {
			mergePredictionIntoMedia(base, pred, mode == ModePreferModel)
		}
		return base, nil

	default:
		return base, nil
	}
}

// ParseBatch 实现 domain.MediaRecognizer：在 batch_all / prefer_model 模式下启用 MicroBatch 批量外置模型预测。
func (h *HybridRecognizer) ParseBatch(ctx context.Context, items []domain.RecognizeInput) ([]*domain.ParsedMedia, error) {
	bases, err := h.neolex.ParseBatch(ctx, items)
	if err != nil || h.client == nil {
		return bases, err
	}
	cfg := h.client.Config()
	if cfg.Mode == ModeOff || cfg.Endpoint == "" {
		return bases, err
	}

	mode := cfg.Mode
	switch mode {
	case ModeBatchAll, ModePreferModel:
		preds, perr := h.client.PredictBatch(ctx, items)
		if perr != nil {
			// 熔断或网络异常时无感降级返回 NeoLex v2 结果
			return bases, nil
		}
		for i, pred := range preds {
			if pred != nil {
				mergePredictionIntoMedia(bases[i], pred, mode == ModePreferModel)
			}
		}
		return bases, nil

	case ModeShadowCompare:
		h.dispatchShadowBatch(items, bases)
		return bases, nil

	case ModeIngestAndFallback:
		var needIdx []int
		var needItems []domain.RecognizeInput
		for i, pm := range bases {
			if shouldFallbackToExtModel(items[i].Title, items[i].Subtitle, items[i].IsFile, pm, cfg.ConfidenceThreshold) {
				needIdx = append(needIdx, i)
				needItems = append(needItems, items[i])
			}
		}
		if len(needItems) > 0 {
			if preds, perr := h.client.PredictBatch(ctx, needItems); perr == nil {
				for k, pred := range preds {
					if pred != nil {
						mergePredictionIntoMedia(bases[needIdx[k]], pred, false)
					}
				}
			}
		}
		return bases, nil

	default:
		return bases, nil
	}
}

func (h *HybridRecognizer) recordShadowDiff(title, subtitle string, base *domain.ParsedMedia, pred *Prediction) {
	h.client.shadowCnt.Add(1)
	clone := *base
	mergePredictionIntoMedia(&clone, pred, true)
	diff := clone.Title != base.Title ||
		!intPtrEqual(clone.BeginSeason, base.BeginSeason) ||
		!intPtrEqual(clone.BeginEpisode, base.BeginEpisode)
	if !diff {
		return
	}
	h.client.shadowDiff.Add(1)
	h.client.diffMu.Lock()
	if len(h.client.shadowLog) >= 500 {
		h.client.shadowLog = h.client.shadowLog[1:]
	}
	h.client.shadowLog = append(h.client.shadowLog, ShadowDiffRecord{
		Timestamp:     h.client.nowFn().UTC(),
		Title:         title,
		Subtitle:      subtitle,
		NeoLexTitle:   base.Title,
		ModelTitle:    clone.Title,
		NeoLexSeason:  base.BeginSeason,
		ModelSeason:   clone.BeginSeason,
		NeoLexEpisode: base.BeginEpisode,
		ModelEpisode:  clone.BeginEpisode,
		ModelHash:     pred.ModelHash,
	})
	h.client.diffMu.Unlock()
}

// shouldFallbackToExtModel 零正则线性判断 ModeIngestAndFallback 是否应将样本路由至外置 TSLM 兜底。
// 兼顾两项目标：
//  1. 90%+ 常规高置信 PT/BT 种子直接短路走 10µs NeoLex v2，纯 CPU NAS 空载几乎零开销；
//  2. 精准捕获 NeoLex 过度自信但实际存在缺失/歧义的长尾难例（未知类型、粘连规格漏抽、
//     数字歧义片名、长中文副标题缺失中文片名、非标动漫方括号漏抽季集）。
func shouldFallbackToExtModel(title, subtitle string, _ bool, pm *domain.ParsedMedia, threshold float64) bool {
	if pm == nil {
		return true
	}
	if pm.ExplicitTMDBID != nil && pm.Title != "" {
		return false
	}
	if pm.OverallConfidence < threshold || len(pm.AmbiguityFlags) > 0 {
		return true
	}
	// 1. 缺核心片名
	if pm.Title == "" && pm.CNName == "" && pm.ENName == "" {
		return true
	}
	// 2. 纯数字/数字连字符歧义片名（如 1917、1883、24、9-1-1、22/7）
	if isNumericAmbiguousTitle(pm.Title) || isNumericAmbiguousTitle(pm.ENName) || isNumericAmbiguousTitle(pm.CNName) {
		return true
	}
	// 3. 片名或副标题片名异常超长疑似未切分干净（>=16 汉字 / 48 字节 或 EN >=56 字节）
	if len(pm.ENName) >= 56 || len(pm.CNName) >= 48 || len(pm.SubtitleCNName) >= 48 {
		return true
	}
	// 4. 方括号动漫/压制标题存在明显分辨率/片源词却未抽出，或双语斜杠动漫未抽出季集
	if strings.IndexByte(title, '[') >= 0 {
		if pm.ResourcePix == "" && containsAnyFold(title, "2160p", "1080p", "720p", "4k") {
			return true
		}
		if pm.ResourceType == "" && containsAnyFold(title, "bdrip", "web-dl", "webrip", "bluray", "remux") {
			return true
		}
		if pm.BeginEpisode == nil && pm.BeginSeason == nil && strings.Contains(title, " / ") {
			return true
		}
	}
	// 5. 未抽出任何季集但标题包含典型无括号番剧/剧集合集特征（如 "TV 01-24"、"01-12 Fin"、"+SP"、"+OVA"、"+OAD"）
	if pm.BeginEpisode == nil && pm.BeginSeason == nil && hasMissedPackEpisodeHint(title) {
		return true
	}
	return false
}

func hasMissedPackEpisodeHint(title string) bool {
	if containsAnyFold(title, " tv ", " fin+", " fin ", "+sp", "+ova", "+oad") {
		return true
	}
	// 零正则扫描独立两位集数区间（如 " 01-24 " / "[01-12]"），排除 4 位年份与常见声道/日期
	n := len(title)
	for i := 0; i+4 < n; i++ {
		if title[i] < '0' || title[i] > '9' || title[i+1] < '0' || title[i+1] > '9' {
			continue
		}
		if title[i+2] != '-' && title[i+2] != '~' {
			continue
		}
		if title[i+3] < '0' || title[i+3] > '9' || title[i+4] < '0' || title[i+4] > '9' {
			continue
		}
		leftBound := i == 0 || !(title[i-1] >= '0' && title[i-1] <= '9')
		rightBound := i+5 == n || !(title[i+5] >= '0' && title[i+5] <= '9' || title[i+5] == '-')
		if leftBound && rightBound && title[i] <= '3' {
			return true
		}
	}
	return false
}

func isNumericAmbiguousTitle(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 12 {
		return false
	}
	hasDigit := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			hasDigit = true
			continue
		}
		if c == '-' || c == '/' || c == '.' || c == ' ' {
			continue
		}
		return false
	}
	return hasDigit
}

func hasNonASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

func containsAnyFold(s string, subs ...string) bool {
	low := strings.ToLower(s)
	for _, sub := range subs {
		if strings.Contains(low, sub) {
			return true
		}
	}
	return false
}

func intPtrEqual(a, b *int) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// mergePredictionIntoMedia 将 TSLM 实体映射回 domain.ParsedMedia。
// 策略：
// 1. 按 source=="title" 优先、同源按 start 升序稳定排序，防止副标题标签反噬覆写主标题参数；
// 2. 单值字段在同一轮合并内遵循先到先得，防止碎片或次段无条件覆写首段正名；
// 3. 同源多段 SEASON 聚合为 [min, max]（如 S01 + S03 -> S01-S03）；
// 4. "全N集"/"共N集" 仅写入 TotalEpisode，绝不误判为单集 BeginEpisode=N；
// 5. TITLE_ALT 在 ENName 为空时兜底写入；LANG_TAG 归入 SubtitleTags/AudioTags（去重）。
func mergePredictionIntoMedia(pm *domain.ParsedMedia, pred *Prediction, preferModel bool) {
	if pm == nil || pred == nil {
		return
	}
	pm.ExtModelUsed = true
	if pred.Protocol != "" {
		pm.ExtModelProtocol = pred.Protocol
	}
	if pred.ModelHash != "" {
		pm.ExtModelHash = pred.ModelHash
	}
	if len(pred.Entities) == 0 {
		return
	}
	ordered := make([]EntitySpan, len(pred.Entities))
	copy(ordered, pred.Entities)
	for i := 1; i < len(ordered); i++ {
		cur := ordered[i]
		curRank := spanSourceRank(cur.Source)
		j := i - 1
		for j >= 0 {
			prevRank := spanSourceRank(ordered[j].Source)
			if prevRank < curRank || (prevRank == curRank && ordered[j].Start <= cur.Start) {
				break
			}
			ordered[j+1] = ordered[j]
			j--
		}
		ordered[j+1] = cur
	}

	applied := false
	origTitleLowConf := pm.TitleConfidence < 0.85 || len(pm.AmbiguityFlags) > 0
	origNumAmbiguous := isNumericAmbiguousTitle(pm.Title) || isNumericAmbiguousTitle(pm.ENName)
	highConfPred := pred.Confidence >= 0.88
	isHighConfEnt := func(ent EntitySpan) bool {
		return ent.Confidence >= 0.88 || (ent.Confidence <= 0 && highConfPred)
	}
	var (
		hasTitleEN, hasTitleCN, hasTitleJP, hasTitleAlt bool
		hasYear, hasSeason, hasEpisode, hasTotalEp      bool
		hasPix, hasSource, hasHDR, hasVideo, hasAudio   bool
		hasTeam, hasWeb, hasVariant, hasEdition         bool
		seasonMin, seasonMax                            int
		seasonSrc                                       string
		altFallbackEN                                   string
	)

	setStr := func(dst *string, seen *bool, val string, allowOverwrite bool) {
		if *seen {
			return
		}
		if allowOverwrite || *dst == "" {
			*dst = val
			*seen = true
			applied = true
		}
	}

	for _, ent := range ordered {
		val := strings.TrimSpace(ent.Text)
		if val == "" {
			continue
		}
		src := strings.ToLower(strings.TrimSpace(ent.Source))
		if src == "" {
			src = "title"
		}
		label := strings.ToUpper(strings.TrimSpace(ent.Label))
		switch label {
		case "TITLE", "TITLE_EN", "EN_TITLE", "EN_NAME":
			allowCorrectEN := isHighConfEnt(ent) && (origNumAmbiguous || (len(pm.ENName) >= 56 && len(val) < len(pm.ENName)))
			if !hasTitleEN && (preferModel || pm.ENName == "" || origTitleLowConf || allowCorrectEN) {
				pm.ENName = val
				hasTitleEN = true
				if pm.CNName == "" || origNumAmbiguous {
					pm.Title = val
				}
				applied = true
			}
		case "TITLE_ALT", "ALT_TITLE", "AKA":
			if !hasTitleAlt && altFallbackEN == "" && src == "title" {
				altFallbackEN = val
				hasTitleAlt = true
			}
		case "TITLE_CN", "CN_TITLE", "CN_NAME":
			allowCorrectCN := isHighConfEnt(ent) && len(pm.CNName) >= 48 && len(val) < len(pm.CNName)
			if !hasTitleCN && (preferModel || pm.CNName == "" || origTitleLowConf || allowCorrectCN) {
				pm.CNName = val
				pm.Title = val
				if len(pm.SubtitleCNName) >= 48 && len(val) < len(pm.SubtitleCNName) {
					pm.SubtitleCNName = val
				}
				hasTitleCN = true
				applied = true
			} else if !hasTitleCN && isHighConfEnt(ent) && len(pm.SubtitleCNName) >= 48 && len(val) < len(pm.SubtitleCNName) {
				pm.SubtitleCNName = val
				applied = true
			}
		case "TITLE_JP", "JP_TITLE", "JP_NAME":
			setStr(&pm.JPName, &hasTitleJP, val, preferModel)
		case "YEAR":
			if !hasYear {
				if yr, ok := extractValidYear(val); ok && (preferModel || pm.Year == "" || (isHighConfEnt(ent) && (origNumAmbiguous || origTitleLowConf))) {
					pm.Year = yr
					hasYear = true
					applied = true
				}
			}
		case "SEASON":
			if s1, s2, ok := extractSeasonRange(val); ok {
				if !hasSeason {
					if preferModel || pm.BeginSeason == nil {
						seasonMin, seasonMax = s1, s2
						seasonSrc = src
						hasSeason = true
						pm.BeginSeason = &s1
						if s2 > s1 {
							e := s2
							pm.EndSeason = &e
							pm.TotalSeason = s2 - s1 + 1
						} else {
							pm.EndSeason = nil
							pm.TotalSeason = 1
						}
						pm.Type = domain.MediaTypeTV
						applied = true
					}
				} else if src == seasonSrc && s1 >= 0 && s2 >= s1 && s2-seasonMin <= 50 {
					// 同源多段 SEASON 聚合为区间（例如 The.Bear.S01-S03 被拆成 S01 + S03）
					if s1 < seasonMin {
						seasonMin = s1
					}
					if s2 > seasonMax {
						seasonMax = s2
					}
					lo, hi := seasonMin, seasonMax
					pm.BeginSeason = &lo
					if hi > lo {
						pm.EndSeason = &hi
						pm.TotalSeason = hi - lo + 1
					}
					applied = true
				}
			}
		case "EPISODE":
			if total, isTotal := extractTotalEpisode(val); isTotal {
				if !hasTotalEp && (preferModel || pm.TotalEpisode <= 1) {
					pm.TotalEpisode = total
					hasTotalEp = true
					pm.Type = domain.MediaTypeTV
					applied = true
				}
				continue
			}
			if !hasEpisode {
				if e1, e2, ok := extractIntRange(val); ok && (preferModel || pm.BeginEpisode == nil) {
					pm.BeginEpisode = &e1
					hasEpisode = true
					if e2 > e1 {
						pm.EndEpisode = &e2
						pm.TotalEpisode = e2 - e1 + 1
					} else {
						pm.EndEpisode = nil
						if !hasTotalEp && pm.TotalEpisode <= 1 {
							pm.TotalEpisode = 1
						}
					}
					pm.Type = domain.MediaTypeTV
					applied = true
				}
			}
		case "RESOLUTION", "PIX":
			setStr(&pm.ResourcePix, &hasPix, strings.ToLower(val), preferModel)
		case "SOURCE", "RESOURCE_TYPE":
			setStr(&pm.ResourceType, &hasSource, val, preferModel)
		case "HDR_EFFECT", "HDR", "EFFECT":
			setStr(&pm.ResourceEffect, &hasHDR, val, preferModel)
		case "VIDEO_CODEC":
			setStr(&pm.VideoEncode, &hasVideo, val, preferModel)
		case "AUDIO_CODEC":
			setStr(&pm.AudioEncode, &hasAudio, val, preferModel)
		case "RELEASE_GROUP", "TEAM":
			if !hasTeam && (preferModel || pm.ResourceTeam == "") {
				pm.ResourceTeam = val
				hasTeam = true
				if pm.ReleaseGroupSource == "" {
					pm.ReleaseGroupSource = val
				}
				applied = true
			}
		case "WEB_SOURCE", "PLATFORM":
			setStr(&pm.WebSource, &hasWeb, val, preferModel)
		case "VARIANT", "CONTENT_VARIANT":
			if !hasVariant && (preferModel || pm.ContentVariant == "") {
				pm.ContentVariant = domain.ContentVariant(val)
				hasVariant = true
				applied = true
			}
		case "EDITION_FLAG", "EDITION":
			setStr(&pm.Edition, &hasEdition, val, preferModel)
		case "LANG_TAG", "LANGUAGE", "SUBTITLE_LANG", "AUDIO_LANG":
			appendUniqueTag(&pm.SubtitleTags, val)
			applied = true
		}
	}

	// TITLE_ALT 在模型未给出 TITLE_EN 时兜底写入（preferModel 或宿主 ENName 为空），防止丢失罗马音/英文正名
	if !hasTitleEN && altFallbackEN != "" && (preferModel || pm.ENName == "") {
		pm.ENName = altFallbackEN
		if pm.CNName == "" && (preferModel || pm.Title == "") {
			pm.Title = altFallbackEN
		}
		applied = true
	}

	// 高置信模型优先冲突消解：若模型未标 YEAR/SEASON，而 NeoLex 抽出的年份已被模型吸收进片名实体、或模型明确标为衍生变体(OVA/OAD/SP)，清除假阳性残留
	if preferModel && pred.Confidence >= 0.90 {
		if !hasYear && pm.Year != "" && (strings.Contains(pm.ENName, pm.Year) || strings.Contains(pm.CNName, pm.Year) || strings.Contains(pm.Title, pm.Year)) {
			pm.Year = ""
			applied = true
		}
		if !hasSeason && pm.BeginSeason != nil && hasVariant {
			pm.BeginSeason = nil
			pm.EndSeason = nil
			pm.TotalSeason = 0
			applied = true
		}
	}

	if applied {
		pm.ExtModelApplied = true
		if preferModel {
			pm.SourceEngine = pred.Protocol
		} else {
			pm.SourceEngine = "hybrid"
		}
		if pred.Confidence > pm.OverallConfidence {
			pm.OverallConfidence = pred.Confidence
		}
	}
}

func spanSourceRank(source string) int {
	if strings.EqualFold(strings.TrimSpace(source), "subtitle") {
		return 1
	}
	return 0
}

func appendUniqueTag(dst *[]string, tag string) {
	t := strings.TrimSpace(tag)
	if t == "" {
		return
	}
	for _, existing := range *dst {
		if strings.EqualFold(existing, t) {
			return
		}
	}
	*dst = append(*dst, t)
}

func extractValidYear(s string) (string, bool) {
	for i := 0; i+4 <= len(s); i++ {
		if s[i] < '1' || s[i] > '2' {
			continue
		}
		part := s[i : i+4]
		if part[0] == '1' && part[1] != '9' {
			continue
		}
		if part[0] == '2' && part[1] != '0' {
			continue
		}
		if part[2] < '0' || part[2] > '9' || part[3] < '0' || part[3] > '9' {
			continue
		}
		prevDigit := i > 0 && s[i-1] >= '0' && s[i-1] <= '9'
		nextDigit := i+4 < len(s) && s[i+4] >= '0' && s[i+4] <= '9'
		if !prevDigit && !nextDigit {
			return part, true
		}
	}
	return "", false
}

func extractTotalEpisode(s string) (int, bool) {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "全") && !strings.HasPrefix(trimmed, "共") {
		return 0, false
	}
	if !strings.Contains(trimmed, "集") && !strings.Contains(trimmed, "话") && !strings.Contains(trimmed, "話") {
		return 0, false
	}
	n1, n2, ok := extractIntRange(trimmed)
	if !ok || n1 <= 0 || n1 != n2 {
		return 0, false
	}
	return n1, true
}

func extractSeasonRange(s string) (int, int, bool) {
	if s1, s2, ok := extractIntRange(s); ok {
		return s1, s2, true
	}
	if n, ok := parseChineseSeasonNumber(s); ok {
		return n, n, true
	}
	return 0, 0, false
}

func parseChineseSeasonNumber(s string) (int, bool) {
	// 解析 "第一季" ~ "第二十九季" / "第十二季" 等常见中文季标
	idx := strings.Index(s, "第")
	end := strings.Index(s, "季")
	if idx < 0 || end <= idx+len("第") {
		return 0, false
	}
	mid := strings.TrimSpace(s[idx+len("第") : end])
	if mid == "" {
		return 0, false
	}
	digits := map[rune]int{
		'零': 0, '一': 1, '二': 2, '两': 2, '三': 3, '四': 4,
		'五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
	}
	runes := []rune(mid)
	if len(runes) == 1 {
		if runes[0] == '十' {
			return 10, true
		}
		if v, ok := digits[runes[0]]; ok {
			return v, true
		}
		return 0, false
	}
	if runes[0] == '十' && len(runes) == 2 {
		if v, ok := digits[runes[1]]; ok {
			return 10 + v, true
		}
		return 0, false
	}
	if len(runes) == 2 && runes[1] == '十' {
		if v, ok := digits[runes[0]]; ok {
			return v * 10, true
		}
		return 0, false
	}
	if len(runes) == 3 && runes[1] == '十' {
		v1, ok1 := digits[runes[0]]
		v2, ok2 := digits[runes[2]]
		if ok1 && ok2 {
			return v1*10 + v2, true
		}
	}
	return 0, false
}

func extractIntRange(s string) (int, int, bool) {
	var nums []int
	start := -1
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			if v, err := strconv.Atoi(s[start:i]); err == nil {
				nums = append(nums, v)
			}
			start = -1
		}
	}
	if start >= 0 {
		if v, err := strconv.Atoi(s[start:]); err == nil {
			nums = append(nums, v)
		}
	}
	if len(nums) == 0 {
		return 0, 0, false
	}
	if len(nums) >= 2 && nums[1] >= nums[0] && nums[1]-nums[0] <= 2000 {
		return nums[0], nums[1], true
	}
	return nums[0], nums[0], true
}
