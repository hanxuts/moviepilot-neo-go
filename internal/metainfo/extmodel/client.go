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
	return c.cfg
}

func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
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
	if err := validateEndpoint(c.cfg.Endpoint); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.cfg.Endpoint+"/api/capabilities", nil)
	if err != nil {
		return nil, err
	}
	c.attachHeaders(req)

	resp, err := c.cfg.HTTPClient.Do(req)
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
	const sampleTitle = "The.Matrix.1999.1080p.BluRay.x264-GRP"
	body, _ := json.Marshal(v1PredictReq{
		Text:  sampleTitle,
		Title: sampleTitle,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Endpoint+"/api/predict", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.attachHeaders(req)

	resp, err := c.cfg.HTTPClient.Do(req)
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
	c.failures.Add(1)
	c.cbMu.Lock()
	c.consecFails++
	if c.consecFails >= c.cfg.CircuitThreshold {
		c.circuitOpenTo = c.nowFn().Add(c.cfg.CircuitCooldown)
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
		p := *elem.Value.(cacheEntry).pred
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
	elem := c.cacheList.PushBack(cacheEntry{key: key, pred: &copied})
	c.cacheMap[key] = elem
	for c.cacheList.Len() > c.cfg.CacheMaxEntries {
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
	if c.cfg.Endpoint == "" {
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
	if c.cfg.Endpoint == "" {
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
		batchSize := c.cfg.BatchSize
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
	req.Header.Set("Content-Type", "application/json")
	if c.cfg.BearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.BearerToken)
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
	c.reqs.Add(1)
	body, _ := json.Marshal(v1PredictReq{
		Text:     title,
		Title:    title,
		Subtitle: subtitle,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Endpoint+"/api/predict", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.attachHeaders(req)

	resp, err := c.cfg.HTTPClient.Do(req)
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
	c.reqs.Add(1)
	reqBody := v2BatchReq{Items: make([]v2BatchItem, len(items))}
	for i, it := range items {
		reqBody.Items[i] = v2BatchItem{Title: it.Title, Subtitle: it.Subtitle}
	}
	body, _ := json.Marshal(reqBody)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Endpoint+"/api/v2/predict/batch", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	c.attachHeaders(req)

	resp, err := c.cfg.HTTPClient.Do(req)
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

// alignRuneSpans 严格按 []rune 码点偏移切片提取并校验实体文本，杜绝 UTF-8 字节与 Python/Unicode 码点错位。
func alignRuneSpans(title, subtitle string, spans []EntitySpan) []EntitySpan {
	titleRunes := []rune(title)
	subRunes := []rune(subtitle)
	out := make([]EntitySpan, 0, len(spans))
	for _, sp := range spans {
		srcRunes := titleRunes
		if sp.Source == "subtitle" {
			srcRunes = subRunes
		}
		if sp.Start >= 0 && sp.End > sp.Start && sp.End <= len(srcRunes) {
			sliced := string(srcRunes[sp.Start:sp.End])
			sp.Text = sliced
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

func (h *HybridRecognizer) applyExtModel(ctx context.Context, title, subtitle string, isFile bool, base *domain.ParsedMedia, err error) (*domain.ParsedMedia, error) {
	if err != nil || h.client == nil || h.client.cfg.Mode == ModeOff || h.client.cfg.Endpoint == "" {
		return base, err
	}

	mode := h.client.cfg.Mode
	switch mode {
	case ModeShadowCompare:
		// 影子模式：有界异步比对记录 Diff 指标，严禁阻塞主链或改动线上返回结果
		h.dispatchShadowSingle(title, subtitle, base)
		return base, nil

	case ModeIngestAndFallback:
		needFallback := isFile ||
			base.OverallConfidence < h.client.cfg.ConfidenceThreshold ||
			len(base.AmbiguityFlags) > 0
		if !needFallback {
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
	if err != nil || h.client == nil || h.client.cfg.Mode == ModeOff || h.client.cfg.Endpoint == "" {
		return bases, err
	}

	mode := h.client.cfg.Mode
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
			if items[i].IsFile || pm.OverallConfidence < h.client.cfg.ConfidenceThreshold || len(pm.AmbiguityFlags) > 0 {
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

func intPtrEqual(a, b *int) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// mergePredictionIntoMedia 将 TSLM 34 类实体映射回 domain.ParsedMedia。
// preferModel=true 时模型高置信结果覆盖词法字段；false 时仅补全缺失/低置信字段。
func mergePredictionIntoMedia(pm *domain.ParsedMedia, pred *Prediction, preferModel bool) {
	if pm == nil || pred == nil || len(pred.Entities) == 0 {
		return
	}
	applied := false
	for _, ent := range pred.Entities {
		val := strings.TrimSpace(ent.Text)
		if val == "" {
			continue
		}
		label := strings.ToUpper(strings.TrimSpace(ent.Label))
		switch label {
		case "TITLE", "TITLE_EN", "EN_TITLE", "EN_NAME":
			if preferModel || pm.ENName == "" || pm.TitleConfidence < 0.85 {
				pm.ENName = val
				if pm.CNName == "" {
					pm.Title = val
				}
				applied = true
			}
		case "TITLE_CN", "CN_TITLE", "CN_NAME":
			if preferModel || pm.CNName == "" || pm.TitleConfidence < 0.85 {
				pm.CNName = val
				pm.Title = val
				applied = true
			}
		case "TITLE_JP", "JP_TITLE", "JP_NAME":
			if preferModel || pm.JPName == "" {
				pm.JPName = val
				applied = true
			}
		case "YEAR":
			if preferModel || pm.Year == "" {
				pm.Year = val
				applied = true
			}
		case "SEASON":
			if s, ok := extractFirstInt(val); ok && (preferModel || pm.BeginSeason == nil) {
				pm.BeginSeason = &s
				pm.TotalSeason = 1
				pm.Type = domain.MediaTypeTV
				applied = true
			}
		case "EPISODE":
			if e, ok := extractFirstInt(val); ok && (preferModel || pm.BeginEpisode == nil) {
				pm.BeginEpisode = &e
				pm.TotalEpisode = 1
				pm.Type = domain.MediaTypeTV
				applied = true
			}
		case "RESOLUTION", "PIX":
			if preferModel || pm.ResourcePix == "" {
				pm.ResourcePix = strings.ToLower(val)
				applied = true
			}
		case "SOURCE", "RESOURCE_TYPE":
			if preferModel || pm.ResourceType == "" {
				pm.ResourceType = val
				applied = true
			}
		case "VIDEO_CODEC":
			if preferModel || pm.VideoEncode == "" {
				pm.VideoEncode = val
				applied = true
			}
		case "AUDIO_CODEC":
			if preferModel || pm.AudioEncode == "" {
				pm.AudioEncode = val
				applied = true
			}
		case "RELEASE_GROUP", "TEAM":
			if preferModel || pm.ResourceTeam == "" {
				pm.ResourceTeam = val
				if pm.ReleaseGroupSource == "" {
					pm.ReleaseGroupSource = val
				}
				applied = true
			}
		case "WEB_SOURCE", "PLATFORM":
			if preferModel || pm.WebSource == "" {
				pm.WebSource = val
				applied = true
			}
		case "VARIANT", "CONTENT_VARIANT":
			if preferModel || pm.ContentVariant == "" {
				pm.ContentVariant = domain.ContentVariant(val)
				applied = true
			}
		}
	}
	if applied {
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

func extractFirstInt(s string) (int, bool) {
	start := -1
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			v, err := strconv.Atoi(s[start:i])
			return v, err == nil
		}
	}
	if start >= 0 {
		v, err := strconv.Atoi(s[start:])
		return v, err == nil
	}
	return 0, false
}
