package cloud115

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// OfflineQuota 表示 115 离线下载配额。
type OfflineQuota struct {
	Total   int `json:"total"`
	Used    int `json:"used"`
	Surplus int `json:"surplus"`
}

// ParsedOfflineLink 表示解析后的磁力/ed2k/种子元数据。
type ParsedOfflineLink struct {
	Kind     string `json:"kind"` // magnet | ed2k | torrent
	InfoHash string `json:"info_hash"`
	Name     string `json:"name,omitempty"`
	RawURL   string `json:"raw_url"`
}

var (
	magnetBTIHRe = regexp.MustCompile(`(?i)xt=urn:btih:([0-9a-f]{40}|[a-z2-7]{32})(?:&|$)`)
	ed2kHashRe   = regexp.MustCompile(`(?i)^ed2k://\|file\|([^|]+)\|(\d+)\|([0-9a-f]{32})\|`)
	shareLinkRe  = regexp.MustCompile(`(?i)(?:115\.com|115cdn\.com|anxia\.com)/s/([a-z0-9]+)`)
	shareCodeRe  = regexp.MustCompile(`(?i)(?:password|receive_code|pwd|提取码|访问码)[=:：\s]*([a-z0-9]{4})`)
)

// ParseOfflineURL 解析磁力链接或 ed2k 链接并生成统一防重指纹（magnet 为小写 40 hex InfoHash，ed2k 为 ed2k:<md4>）。
func ParseOfflineURL(raw string) (*ParsedOfflineLink, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("离线链接为空")
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "magnet:?") {
		m := magnetBTIHRe.FindStringSubmatch(s)
		if len(m) < 2 {
			return nil, errors.New("无法从磁力链接提取 btih InfoHash")
		}
		hash := strings.ToLower(m[1])
		if len(hash) == 32 {
			decoded, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(hash))
			if err != nil || len(decoded) != 20 {
				return nil, errors.New("非法的 Base32 磁力 InfoHash")
			}
			hash = hex.EncodeToString(decoded)
		}
		name := ""
		if u, err := url.Parse(s); err == nil {
			name = u.Query().Get("dn")
		}
		return &ParsedOfflineLink{Kind: "magnet", InfoHash: hash, Name: name, RawURL: s}, nil
	}
	if strings.HasPrefix(lower, "ed2k://") {
		m := ed2kHashRe.FindStringSubmatch(s)
		if len(m) < 4 {
			return nil, errors.New("非法的 ed2k 链接格式")
		}
		name, _ := url.QueryUnescape(m[1])
		return &ParsedOfflineLink{
			Kind:     "ed2k",
			InfoHash: "ed2k:" + strings.ToLower(m[3]),
			Name:     name,
			RawURL:   s,
		}, nil
	}
	return nil, errors.New("不支持的离线链接协议（当前仅支持磁力链接 magnet 与电驴链接 ed2k）")
}

// ParseTorrentBytes 纯 Go 零依赖解析 .torrent Bencode 原始 info 字典字节，精确计算 40 hex InfoHash 并构造磁力链。
func ParseTorrentBytes(torrentBytes []byte) (*ParsedOfflineLink, error) {
	infoBytes, name, err := extractBencodeInfoBytes(torrentBytes)
	if err != nil {
		return nil, err
	}
	sum := sha1.Sum(infoBytes)
	hash := hex.EncodeToString(sum[:])
	magnet := "magnet:?xt=urn:btih:" + hash
	if name != "" {
		magnet += "&dn=" + url.QueryEscape(name)
	}
	return &ParsedOfflineLink{
		Kind:     "torrent",
		InfoHash: hash,
		Name:     name,
		RawURL:   magnet,
	}, nil
}

// extractBencodeInfoBytes 在零第三方库前提下精准定位顶层字典 "info" 值的原始切片与 "name"。
func extractBencodeInfoBytes(data []byte) ([]byte, string, error) {
	if len(data) < 2 || data[0] != 'd' {
		return nil, "", errors.New("无效的 torrent Bencode 根节点")
	}
	pos := 1
	var infoSlice []byte
	var name string

	for pos < len(data) && data[pos] != 'e' {
		k, nextPos, err := readBencodeBytes(data, pos)
		if err != nil {
			return nil, "", err
		}
		pos = nextPos
		valStart := pos
		valEnd, err := skipBencodeValue(data, pos)
		if err != nil {
			return nil, "", err
		}
		if string(k) == "info" {
			infoSlice = data[valStart:valEnd]
			name = extractInfoName(infoSlice)
			break
		}
		pos = valEnd
	}
	if len(infoSlice) == 0 {
		return nil, "", errors.New("torrent 缺少 info 字典")
	}
	return infoSlice, name, nil
}

const maxOfflineBencodeDepth = 64

func extractInfoName(info []byte) string {
	if len(info) < 2 || info[0] != 'd' {
		return ""
	}
	pos := 1
	fallbackName := ""
	for pos < len(info) && info[pos] != 'e' {
		k, nextPos, err := readBencodeBytes(info, pos)
		if err != nil {
			return fallbackName
		}
		pos = nextPos
		keyStr := string(k)
		if keyStr == "name.utf-8" || keyStr == "name" {
			v, endPos, err := readBencodeBytes(info, pos)
			if err == nil {
				if keyStr == "name.utf-8" {
					return string(v)
				}
				fallbackName = string(v)
				pos = endPos
				continue
			}
		}
		valEnd, err := skipBencodeValue(info, pos)
		if err != nil {
			return fallbackName
		}
		pos = valEnd
	}
	return fallbackName
}

func readBencodeBytes(data []byte, pos int) ([]byte, int, error) {
	colon := bytes.IndexByte(data[pos:], ':')
	if colon <= 0 {
		return nil, pos, errors.New("无效 Bencode 字符串长度")
	}
	n, err := strconv.Atoi(string(data[pos : pos+colon]))
	if err != nil || n < 0 {
		return nil, pos, errors.New("无效 Bencode 字节长度")
	}
	start := pos + colon + 1
	end := start + n
	if end > len(data) {
		return nil, pos, errors.New("Bencode 字符串越界")
	}
	return data[start:end], end, nil
}

func skipBencodeValue(data []byte, pos int) (int, error) {
	return skipBencodeValueDepth(data, pos, 0)
}

func skipBencodeValueDepth(data []byte, pos, depth int) (int, error) {
	if depth > maxOfflineBencodeDepth {
		return pos, errors.New("Bencode 嵌套深度超限")
	}
	if pos >= len(data) {
		return pos, errors.New("Bencode 意外结束")
	}
	switch data[pos] {
	case 'i':
		end := bytes.IndexByte(data[pos:], 'e')
		if end < 0 {
			return pos, errors.New("Bencode 整数缺少结束符")
		}
		return pos + end + 1, nil
	case 'l':
		p := pos + 1
		for p < len(data) && data[p] != 'e' {
			var err error
			p, err = skipBencodeValueDepth(data, p, depth+1)
			if err != nil {
				return p, err
			}
		}
		if p >= len(data) {
			return p, errors.New("Bencode 列表未闭合")
		}
		return p + 1, nil
	case 'd':
		p := pos + 1
		for p < len(data) && data[p] != 'e' {
			_, next, err := readBencodeBytes(data, p)
			if err != nil {
				return p, err
			}
			p, err = skipBencodeValueDepth(data, next, depth+1)
			if err != nil {
				return p, err
			}
		}
		if p >= len(data) {
			return p, errors.New("Bencode 字典未闭合")
		}
		return p + 1, nil
	default:
		if data[pos] >= '0' && data[pos] <= '9' {
			_, end, err := readBencodeBytes(data, pos)
			return end, err
		}
		return pos, fmt.Errorf("未知 Bencode 类型字节: %q", data[pos])
	}
}

// ============================
// 115 /BT 离线任务接口与防重状态机
// ============================

const (
	offlineQuotaCacheTTL       = 60 * time.Second
	offlinePollMaxPages        = 5
	defaultOfflineMissingGrace = 2 * time.Minute
	offlineTaskExistsCode      = 10008
)

// SetOfflineMissingGrace 调整远端消失离线任务收敛为 skipped 前的宽限期（默认 2m，供测试加速覆盖）。
func (c *Client) SetOfflineMissingGrace(d time.Duration) {
	if c == nil {
		return
	}
	c.offlineQuotaMu.Lock()
	c.offlineMissingGrace = d
	c.offlineQuotaMu.Unlock()
}

func (c *Client) getOfflineMissingGrace() time.Duration {
	c.offlineQuotaMu.RLock()
	d := c.offlineMissingGrace
	c.offlineQuotaMu.RUnlock()
	if d <= 0 {
		return defaultOfflineMissingGrace
	}
	return d
}

// GetOfflineQuota 查询 115 离线下载月配额（内置 60s 短 TTL 内存缓存降低批量提交 API 消耗）。
func (c *Client) GetOfflineQuota(ctx context.Context) (*OfflineQuota, error) {
	now := time.Now()
	c.offlineQuotaMu.RLock()
	if c.offlineQuotaCache != nil && now.Before(c.offlineQuotaValidTo) {
		cp := *c.offlineQuotaCache
		c.offlineQuotaMu.RUnlock()
		return &cp, nil
	}
	c.offlineQuotaMu.RUnlock()

	raw, err := c.doOpenAPIRequest(ctx, domain.QoSP1Transfer, BucketAPI, http.MethodGet, "/open/offline/get_quota_info", nil, nil, "", defaultAcceptedCodes)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Data struct {
			Count   any `json:"count"`
			Surplus any `json:"surplus"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	total := int(parseAnyInt64(parsed.Data.Count))
	surplus := int(parseAnyInt64(parsed.Data.Surplus))
	used := total - surplus
	if used < 0 {
		used = 0
	}
	q := OfflineQuota{
		Total:   total,
		Surplus: surplus,
		Used:    used,
	}
	c.offlineQuotaMu.Lock()
	c.offlineQuotaCache = &q
	c.offlineQuotaValidTo = time.Now().Add(offlineQuotaCacheTTL)
	c.offlineQuotaMu.Unlock()
	cp := q
	return &cp, nil
}

func (c *Client) consumeOfflineQuotaCache() {
	c.offlineQuotaMu.Lock()
	defer c.offlineQuotaMu.Unlock()
	if c.offlineQuotaCache == nil {
		return
	}
	if c.offlineQuotaCache.Surplus > 0 {
		c.offlineQuotaCache.Surplus--
		c.offlineQuotaCache.Used++
	} else {
		c.offlineQuotaCache = nil
		c.offlineQuotaValidTo = time.Time{}
	}
}

// AddOfflineTask 提交磁力/ed2k 离线任务：内置配额检查 + offline_task_track 防重状态机。
func (c *Client) AddOfflineTask(ctx context.Context, rawLink string, wpPathID string, targetCID string) (*OfflineTaskRecord, error) {
	parsed, err := ParseOfflineURL(rawLink)
	if err != nil {
		return nil, err
	}
	return c.submitParsedOffline(ctx, parsed, wpPathID, targetCID)
}

// AddOfflineTorrent 解析本地 .torrent 字节并以精确 InfoHash 提交防重离线任务。
func (c *Client) AddOfflineTorrent(ctx context.Context, torrentBytes []byte, wpPathID string, targetCID string) (*OfflineTaskRecord, error) {
	parsed, err := ParseTorrentBytes(torrentBytes)
	if err != nil {
		return nil, err
	}
	return c.submitParsedOffline(ctx, parsed, wpPathID, targetCID)
}

type addOfflineTaskDataItem struct {
	State    *flexBool  `json:"state"`
	Code     any        `json:"code"`
	ErrCode  any        `json:"errcode"`
	ErrNo    any        `json:"errno"`
	Message  string     `json:"message"`
	Error    string     `json:"error"`
	InfoHash flexString `json:"info_hash"`
	Name     string     `json:"name"`
	WPPathID flexString `json:"wp_path_id"`
	URL      string     `json:"url"`
}

type remoteOfflineTask struct {
	InfoHash   flexString `json:"info_hash"`
	Name       string     `json:"name"`
	Status     any        `json:"status"` // -1=失败, 0=排队/等待, 1=下载中, 2=完成
	Percent    any        `json:"percentDone"`
	PercentAlt any        `json:"percent"`
	FileID     flexString `json:"file_id"`
	WPPathID   flexString `json:"wp_path_id"`
	PathID     flexString `json:"path_id"`
	ErrCode    any        `json:"errcode"`
	ErrorMsg   string     `json:"error_msg"`
	Error      string     `json:"error"`
	URL        string     `json:"url"`
}

type remoteOfflineTaskListResp struct {
	Data struct {
		PageCount any                 `json:"page_count"`
		Count     any                 `json:"count"`
		PageSize  any                 `json:"page_size"`
		Tasks     []remoteOfflineTask `json:"tasks"`
	} `json:"data"`
}

func isOfflineTaskExistsErr(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *OpenAPIError
	return errors.As(err, &apiErr) && apiErr.Code == offlineTaskExistsCode
}

func isOfflineTaskExistsCode(codes ...any) bool {
	for _, v := range codes {
		if parseAnyInt64(v) == offlineTaskExistsCode {
			return true
		}
	}
	return false
}

func extractRemoteOfflineWPPathID(t remoteOfflineTask) string {
	if wp := strings.TrimSpace(t.WPPathID.String()); wp != "" && wp != "0" {
		return wp
	}
	if pid := strings.TrimSpace(t.PathID.String()); pid != "" && pid != "0" {
		return pid
	}
	return ""
}

func normalizeOfflineMatchURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	return strings.ToLower(s)
}

func matchRemoteOfflineTask(parsed *ParsedOfflineLink, hintHash string, t remoteOfflineTask) bool {
	if parsed == nil {
		return false
	}
	remoteHash := strings.ToLower(strings.TrimSpace(t.InfoHash.String()))
	wantHash := strings.ToLower(strings.TrimSpace(parsed.InfoHash))
	hintHash = strings.ToLower(strings.TrimSpace(hintHash))

	if remoteHash != "" {
		if wantHash != "" && remoteHash == wantHash {
			return true
		}
		if hintHash != "" && remoteHash == hintHash {
			return true
		}
		if parsed.Kind == "ed2k" {
			if rawMD4 := strings.TrimPrefix(wantHash, "ed2k:"); rawMD4 != "" && remoteHash == rawMD4 {
				return true
			}
		}
	}

	remoteURL := strings.TrimSpace(t.URL)
	if remoteURL != "" {
		if parsedRemote, err := ParseOfflineURL(remoteURL); err == nil && parsedRemote != nil {
			if wantHash != "" && strings.EqualFold(parsedRemote.InfoHash, wantHash) {
				return true
			}
		}
		if parsed.Kind != "magnet" && parsed.Kind != "torrent" {
			wantURL := normalizeOfflineMatchURL(parsed.RawURL)
			if wantURL != "" && wantURL == normalizeOfflineMatchURL(remoteURL) {
				return true
			}
		}
	}
	return false
}

func parseRemoteOfflinePercent(t remoteOfflineTask) float64 {
	pct := parseAnyFloat64(t.Percent)
	if t.Percent == nil && t.PercentAlt != nil {
		pct = parseAnyFloat64(t.PercentAlt)
	}
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

func parseRemoteOfflineErrorMsg(t remoteOfflineTask) string {
	errMsg := strings.TrimSpace(t.ErrorMsg)
	if errMsg == "" {
		errMsg = strings.TrimSpace(t.Error)
	}
	if errMsg == "" {
		if code := parseAnyInt64(t.ErrCode); code != 0 {
			errMsg = fmt.Sprintf("115 离线下载失败（errcode=%d）", code)
		} else {
			errMsg = "115 离线下载失败"
		}
	}
	return errMsg
}

func parseAddOfflineTaskData(raw json.RawMessage) *addOfflineTaskDataItem {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" || trimmed == "[]" {
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var list []addOfflineTaskDataItem
		if err := json.Unmarshal(raw, &list); err == nil && len(list) > 0 {
			return &list[0]
		}
		return nil
	}
	var item addOfflineTaskDataItem
	if err := json.Unmarshal(raw, &item); err == nil {
		return &item
	}
	return nil
}

func (c *Client) submitParsedOffline(ctx context.Context, parsed *ParsedOfflineLink, wpPathID, targetCID string) (*OfflineTaskRecord, error) {
	startAt := time.Now()
	logger := c.Logger()
	slug := c.cfg.StorageSlug
	wpPathID = strings.TrimSpace(wpPathID)
	targetCID = strings.TrimSpace(targetCID)
	if existing, err := c.offlineStore.GetByInfoHash(ctx, slug, parsed.InfoHash); err == nil && existing != nil {
		if existing.TransferState == "transferred" || existing.TransferState == "pending" {
			if logger != nil {
				logger.DebugContext(ctx, "115 离线任务重复跳过",
					"kind", parsed.Kind, "hash", parsed.InfoHash, "title", parsed.Name, "reason", "duplicated")
			}
			return existing, ErrOfflineDuplicated
		}
	}

	// 检查配额（若接口可用且配额为 0 则拒绝；60s 短缓存减耗）
	if quota, qerr := c.GetOfflineQuota(ctx); qerr == nil && quota != nil && quota.Total > 0 && quota.Surplus <= 0 {
		if logger != nil {
			logger.WarnContext(ctx, "115 离线下载配额已耗尽，拒绝提交任务",
				"kind", parsed.Kind, "hash", parsed.InfoHash, "title", parsed.Name, "reason", "quota_exhausted")
		}
		return nil, errors.New("cloud115 离线下载配额已耗尽")
	}

	form := url.Values{}
	form.Set("urls", parsed.RawURL)
	if wpPathID != "" {
		form.Set("wp_path_id", wpPathID)
	}
	raw, err := c.doOpenAPIRequest(ctx, domain.QoSP1Transfer, BucketAPI, http.MethodPost, "/open/offline/add_task_urls", nil, form, "", defaultAcceptedCodes)
	if err != nil {
		if isOfflineTaskExistsErr(err) {
			return c.adoptExistingRemoteOfflineTask(ctx, parsed, "", wpPathID, targetCID, startAt)
		}
		if logger != nil {
			logger.WarnContext(ctx, "提交 115 离线任务失败",
				"kind", parsed.Kind, "hash", parsed.InfoHash, "title", parsed.Name,
				"span_ms", time.Since(startAt).Milliseconds(), "error", err.Error())
		}
		return nil, err
	}
	var env struct {
		State   flexBool        `json:"state"`
		Code    any             `json:"code"`
		ErrCode any             `json:"errcode"`
		ErrNo   any             `json:"errno"`
		Message string          `json:"message"`
		Error   string          `json:"error"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, err
	}
	item := parseAddOfflineTaskData(env.Data)
	if !bool(env.State) {
		if isOfflineTaskExistsCode(env.Code, env.ErrCode, env.ErrNo) ||
			(item != nil && isOfflineTaskExistsCode(item.Code, item.ErrCode, item.ErrNo)) {
			hintHash := ""
			if item != nil {
				hintHash = item.InfoHash.String()
			}
			return c.adoptExistingRemoteOfflineTask(ctx, parsed, hintHash, wpPathID, targetCID, startAt)
		}
		errText := strings.TrimSpace(env.Error)
		if errText == "" {
			errText = strings.TrimSpace(env.Message)
		}
		if logger != nil {
			logger.WarnContext(ctx, "提交 115 离线任务被远端拒绝",
				"kind", parsed.Kind, "hash", parsed.InfoHash, "title", parsed.Name,
				"span_ms", time.Since(startAt).Milliseconds(), "error", errText)
		}
		return nil, fmt.Errorf("cloud115 提交离线任务失败: %s", errText)
	}

	finalHash := strings.ToLower(strings.TrimSpace(parsed.InfoHash))
	finalName := strings.TrimSpace(parsed.Name)
	finalWPPathID := wpPathID
	if item != nil {
		if (item.State == nil || !bool(*item.State)) && isOfflineTaskExistsCode(item.Code, item.ErrCode, item.ErrNo) {
			return c.adoptExistingRemoteOfflineTask(ctx, parsed, item.InfoHash.String(), wpPathID, targetCID, startAt)
		}
		if item.State != nil && !bool(*item.State) {
			itemErr := strings.TrimSpace(item.Error)
			if itemErr == "" {
				itemErr = strings.TrimSpace(item.Message)
			}
			if itemErr == "" {
				if code := parseAnyInt64(item.ErrCode); code != 0 {
					itemErr = fmt.Sprintf("errcode=%d", code)
				} else if code := parseAnyInt64(item.Code); code != 0 {
					itemErr = fmt.Sprintf("code=%d", code)
				} else {
					itemErr = "远端任务明细返回失败"
				}
			}
			if logger != nil {
				logger.WarnContext(ctx, "提交 115 离线任务明细被远端拒绝",
					"kind", parsed.Kind, "hash", finalHash, "title", finalName,
					"span_ms", time.Since(startAt).Milliseconds(), "error", itemErr)
			}
			return nil, fmt.Errorf("cloud115 提交离线任务失败: %s", itemErr)
		}
		if rh := strings.ToLower(strings.TrimSpace(item.InfoHash.String())); rh != "" {
			finalHash = rh
		}
		if rn := strings.TrimSpace(item.Name); rn != "" {
			finalName = rn
		}
		if rwp := strings.TrimSpace(item.WPPathID.String()); rwp != "" && rwp != "0" {
			finalWPPathID = rwp
		}
	}
	if finalHash != strings.ToLower(strings.TrimSpace(parsed.InfoHash)) {
		if existing, err := c.offlineStore.GetByInfoHash(ctx, slug, finalHash); err == nil && existing != nil {
			if existing.TransferState == "transferred" || existing.TransferState == "pending" {
				return existing, ErrOfflineDuplicated
			}
		}
	}

	c.consumeOfflineQuotaCache()

	rec := OfflineTaskRecord{
		StorageSlug:   slug,
		InfoHash:      finalHash,
		Name:          finalName,
		WPPathID:      finalWPPathID,
		TargetCID:     targetCID,
		Status:        0,
		Percent:       0,
		TransferState: "pending",
		Retries:       0,
		LastError:     "",
		UpdatedAt:     time.Now().UTC(),
	}
	if err := c.offlineStore.UpsertTask(ctx, rec); err != nil {
		return nil, fmt.Errorf("持久化 115 离线追踪记录失败: %w", err)
	}
	if logger != nil {
		logger.InfoContext(ctx, fmt.Sprintf("已提交 115 离线任务：%s", finalName),
			"mode", "offline_add", "kind", parsed.Kind, "hash", finalHash, "title", finalName,
			"wp_path_id", finalWPPathID, "span_ms", time.Since(startAt).Milliseconds())
	}
	return &rec, nil
}

// adoptExistingRemoteOfflineTask 在主动提交遇 115 code=10008（任务已存在）时按需核验远端列表：
// 严格执行 Fail-Closed 目录安全护栏——仅当本次目标子目录与远端保存目录均为有效非根目录且完全一致时，
// 才安全认领写入本地 offline_task_track；异目录、缺少目录或未找到任务一律拒绝写入并返回清晰脱敏提示。
func (c *Client) adoptExistingRemoteOfflineTask(
	ctx context.Context,
	parsed *ParsedOfflineLink,
	hintHash string,
	wpPathID string,
	targetCID string,
	startAt time.Time,
) (*OfflineTaskRecord, error) {
	logger := c.Logger()
	slug := c.cfg.StorageSlug
	wpPathID = strings.TrimSpace(wpPathID)
	targetCID = strings.TrimSpace(targetCID)

	if wpPathID == "" || wpPathID == "0" {
		if logger != nil {
			logger.WarnContext(ctx, "115 离线任务已存在（code=10008），本次未指定有效目标子目录，按 Fail-Closed 拒绝自动认领",
				"mode", "offline_adopt_reject", "kind", parsed.Kind, "hash", parsed.InfoHash,
				"reason", "missing_target_wp_path_id", "span_ms", time.Since(startAt).Milliseconds())
		}
		return nil, errors.New("115 远端已存在相同离线任务（code=10008），但本次未确定有效保存目录，为防误整理未自动纳管，请指定具体子目录或在 115 客户端确认")
	}

	var matched *remoteOfflineTask
	for page := 1; page <= offlinePollMaxPages; page++ {
		q := url.Values{}
		q.Set("page", strconv.Itoa(page))
		raw, err := c.doOpenAPIRequest(ctx, domain.QoSP1Transfer, BucketAPI, http.MethodGet, "/open/offline/get_task_list", q, nil, "", defaultAcceptedCodes)
		if err != nil {
			if logger != nil {
				logger.WarnContext(ctx, "115 离线任务已存在（code=10008），查询远端任务列表核验目录失败",
					"mode", "offline_adopt_reject", "kind", parsed.Kind, "hash", parsed.InfoHash,
					"page", page, "span_ms", time.Since(startAt).Milliseconds(), "error", err.Error())
			}
			return nil, fmt.Errorf("115 远端已存在相同离线任务（code=10008），核验远端目录失败: %w", err)
		}
		var listResp remoteOfflineTaskListResp
		if err := json.Unmarshal(raw, &listResp); err != nil {
			return nil, fmt.Errorf("115 远端已存在相同离线任务（code=10008），解析远端任务列表失败: %w", err)
		}
		for i := range listResp.Data.Tasks {
			if matchRemoteOfflineTask(parsed, hintHash, listResp.Data.Tasks[i]) {
				cp := listResp.Data.Tasks[i]
				matched = &cp
				break
			}
		}
		if matched != nil {
			break
		}
		pageCount := int(parseAnyInt64(listResp.Data.PageCount))
		totalCount := int(parseAnyInt64(listResp.Data.Count))
		pageSize := int(parseAnyInt64(listResp.Data.PageSize))
		if len(listResp.Data.Tasks) == 0 ||
			(pageCount > 0 && page >= pageCount) ||
			(totalCount > 0 && pageSize > 0 && page*pageSize >= totalCount) ||
			(pageCount == 0 && totalCount == 0 && len(listResp.Data.Tasks) < 30) {
			break
		}
	}

	if matched == nil {
		if logger != nil {
			logger.WarnContext(ctx, "115 离线任务已存在（code=10008），但远端列表分页内未找到匹配记录，拒绝盲目建表",
				"mode", "offline_adopt_reject", "kind", parsed.Kind, "hash", parsed.InfoHash,
				"reason", "remote_task_not_found", "max_pages", offlinePollMaxPages, "span_ms", time.Since(startAt).Milliseconds())
		}
		return nil, fmt.Errorf("115 远端返回任务已存在（code=%d），但在离线列表前 %d 页内未找到匹配任务，未自动纳管，请在 115 客户端排查或清理", offlineTaskExistsCode, offlinePollMaxPages)
	}

	remoteWPPathID := extractRemoteOfflineWPPathID(*matched)
	if remoteWPPathID == "" || remoteWPPathID == "0" {
		if logger != nil {
			logger.WarnContext(ctx, "115 离线任务已存在（code=10008），但远端未返回有效保存目录，按 Fail-Closed 拒绝自动认领",
				"mode", "offline_adopt_reject", "kind", parsed.Kind, "hash", parsed.InfoHash,
				"reason", "missing_remote_wp_path_id", "span_ms", time.Since(startAt).Milliseconds())
		}
		return nil, errors.New("115 远端已存在相同离线任务（code=10008），但远端未返回有效保存目录，为防误整理未自动纳管，请在 115 客户端确认或清理")
	}
	if remoteWPPathID != wpPathID {
		if logger != nil {
			logger.WarnContext(ctx, "115 离线任务已存在（code=10008），但远端保存目录与本次目标目录不一致，按 Fail-Closed 拒绝自动认领",
				"mode", "offline_adopt_reject", "kind", parsed.Kind, "hash", parsed.InfoHash,
				"reason", "wp_path_id_mismatch", "span_ms", time.Since(startAt).Milliseconds())
		}
		return nil, errors.New("115 远端已存在相同离线任务（保存目录与本次目标目录不一致），为防误整理未自动纳管，请在 115 客户端确认或清理")
	}

	finalHash := strings.ToLower(strings.TrimSpace(matched.InfoHash.String()))
	if finalHash == "" {
		finalHash = strings.ToLower(strings.TrimSpace(hintHash))
	}
	if finalHash == "" {
		finalHash = strings.ToLower(strings.TrimSpace(parsed.InfoHash))
	}
	if finalHash != strings.ToLower(strings.TrimSpace(parsed.InfoHash)) {
		if existing, err := c.offlineStore.GetByInfoHash(ctx, slug, finalHash); err == nil && existing != nil {
			if existing.TransferState == "transferred" || existing.TransferState == "pending" {
				return existing, ErrOfflineDuplicated
			}
		}
	}

	finalName := strings.TrimSpace(matched.Name)
	if finalName == "" {
		finalName = strings.TrimSpace(parsed.Name)
	}
	fileID := strings.TrimSpace(matched.FileID.String())
	if fileID == "0" {
		fileID = ""
	}
	st := int(parseAnyInt64(matched.Status))
	pct := parseRemoteOfflinePercent(*matched)

	rec := OfflineTaskRecord{
		StorageSlug: slug,
		InfoHash:    finalHash,
		Name:        finalName,
		FileID:      fileID,
		WPPathID:    remoteWPPathID,
		TargetCID:   targetCID,
		Retries:     0,
		UpdatedAt:   time.Now().UTC(),
	}
	switch {
	case st == -1:
		rec.Status = -1
		rec.Percent = pct
		rec.TransferState = "failed"
		rec.LastError = parseRemoteOfflineErrorMsg(*matched)
	case st == 2 || (pct >= 100 && rec.FileID != ""):
		rec.Status = 2
		rec.Percent = 100
		rec.TransferState = "pending"
	default:
		rec.Status = st
		rec.Percent = pct
		rec.TransferState = "pending"
	}

	if err := c.offlineStore.UpsertTask(ctx, rec); err != nil {
		return nil, fmt.Errorf("持久化认领的 115 离线追踪记录失败: %w", err)
	}
	if logger != nil {
		logger.InfoContext(ctx, fmt.Sprintf("已安全认领 115 远端同目录离线任务：%s", rec.Name),
			"mode", "offline_adopt", "kind", parsed.Kind, "hash", rec.InfoHash, "title", rec.Name,
			"wp_path_id", rec.WPPathID, "status", rec.Status, "percent", rec.Percent,
			"transfer_state", rec.TransferState, "span_ms", time.Since(startAt).Milliseconds())
	}
	return &rec, nil
}

func parseAnyFloat64(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case float32:
		return float64(x)
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	case string:
		s := strings.TrimSpace(strings.TrimSuffix(x, "%"))
		if s == "" {
			return 0
		}
		f, _ := strconv.ParseFloat(s, 64)
		return f
	default:
		return 0
	}
}

// PollOfflineTasks 同步远端离线任务进度至本地防重状态机，返回已完成但尚未秒移整理的待处理任务。
// 严格作用域隔离：无活跃 pending 任务时 0 次 115 API 调用；有活跃任务时仅更新本地已追踪记录，绝不导入外部任务。
func (c *Client) PollOfflineTasks(ctx context.Context) ([]OfflineTaskRecord, error) {
	slug := c.cfg.StorageSlug
	trackedList, err := c.offlineStore.ListTasks(ctx, slug)
	if err != nil {
		return nil, err
	}
	activeMap := make(map[string]OfflineTaskRecord)
	for _, r := range trackedList {
		if r.TransferState == "pending" {
			h := strings.ToLower(strings.TrimSpace(r.InfoHash))
			if h != "" {
				activeMap[h] = r
			}
		}
	}
	if len(activeMap) == 0 {
		return nil, nil
	}

	matchedHashes := make(map[string]bool, len(activeMap))
	readyToTransfer := make([]OfflineTaskRecord, 0)
	reachedEnd := false
	allMatched := false

	for page := 1; page <= offlinePollMaxPages; page++ {
		q := url.Values{}
		q.Set("page", strconv.Itoa(page))
		raw, err := c.doOpenAPIRequest(ctx, domain.QoSP1Transfer, BucketAPI, http.MethodGet, "/open/offline/get_task_list", q, nil, "", defaultAcceptedCodes)
		if err != nil {
			return nil, err
		}
		var parsed remoteOfflineTaskListResp
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, err
		}

		now := time.Now().UTC()
		for _, t := range parsed.Data.Tasks {
			hash := strings.ToLower(strings.TrimSpace(t.InfoHash.String()))
			if hash == "" {
				continue
			}
			existing, tracked := activeMap[hash]
			if !tracked {
				// 严禁把 115 外部手动添加的非追踪任务自动拉入整理队列
				continue
			}
			matchedHashes[hash] = true

			rec := existing
			if rn := strings.TrimSpace(t.Name); rn != "" {
				rec.Name = rn
			}
			if fid := strings.TrimSpace(t.FileID.String()); fid != "" && fid != "0" {
				rec.FileID = fid
			}
			if wp := extractRemoteOfflineWPPathID(t); wp != "" {
				rec.WPPathID = wp
			}

			st := int(parseAnyInt64(t.Status))
			pct := parseRemoteOfflinePercent(t)

			prevStatus := existing.Status
			prevPercent := existing.Percent
			prevFileID := existing.FileID

			switch {
			case st == -1:
				rec.Status = -1
				rec.Percent = pct
				rec.TransferState = "failed"
				rec.LastError = parseRemoteOfflineErrorMsg(t)
				rec.UpdatedAt = now
			case st == 2 || (pct >= 100 && rec.FileID != ""):
				rec.Status = 2
				rec.Percent = 100
				rec.TransferState = "pending"
				// 仅在状态/落地 file_id 发生实质推进时刷新 UpdatedAt，避免重置已有整理失败重试退避窗口
				if prevStatus != 2 || prevFileID != rec.FileID || existing.Retries == 0 {
					rec.UpdatedAt = now
				}
				readyToTransfer = append(readyToTransfer, rec)
			default:
				// st == 0 (排队/等待) 或 st == 1 (下载中)：保持 pending，绝不误判为失败
				rec.Status = st
				rec.Percent = pct
				rec.TransferState = "pending"
				if prevStatus != rec.Status || prevPercent != rec.Percent || prevFileID != rec.FileID {
					rec.UpdatedAt = now
				}
			}

			activeMap[hash] = rec
			_ = c.offlineStore.UpsertTask(ctx, rec)
		}

		if len(matchedHashes) >= len(activeMap) {
			allMatched = true
			break
		}

		pageCount := int(parseAnyInt64(parsed.Data.PageCount))
		totalCount := int(parseAnyInt64(parsed.Data.Count))
		pageSize := int(parseAnyInt64(parsed.Data.PageSize))
		if len(parsed.Data.Tasks) == 0 ||
			(pageCount > 0 && page >= pageCount) ||
			(totalCount > 0 && pageSize > 0 && page*pageSize >= totalCount) ||
			(pageCount == 0 && totalCount == 0 && len(parsed.Data.Tasks) < 30) {
			reachedEnd = true
			break
		}
	}

	// 远端列表完整拉完仍未匹配的本地 pending 记录：宽限期外核验落地或收敛为 skipped，防止僵尸轮询
	if !allMatched && reachedEnd {
		now := time.Now().UTC()
		grace := c.getOfflineMissingGrace()
		for hash, rec := range activeMap {
			if matchedHashes[hash] {
				continue
			}
			if rec.FileID != "" && (rec.Status == 2 || now.Sub(rec.UpdatedAt) >= grace) {
				info, ierr := c.GetInfoByID(ctx, domain.QoSP1Transfer, rec.FileID)
				if ierr == nil && info != nil {
					rec.Status = 2
					rec.Percent = 100
					rec.TransferState = "pending"
					if rec.Retries == 0 {
						rec.UpdatedAt = now
					}
					_ = c.offlineStore.UpsertTask(ctx, rec)
					readyToTransfer = append(readyToTransfer, rec)
					continue
				}
				if ierr == nil && info == nil {
					rec.TransferState = "skipped"
					rec.LastError = "115 离线列表与网盘中均已无该任务（可能已在远端删除）"
					rec.UpdatedAt = now
					_ = c.offlineStore.UpsertTask(ctx, rec)
				}
				continue
			}
			if !rec.UpdatedAt.IsZero() && now.Sub(rec.UpdatedAt) >= grace {
				rec.TransferState = "skipped"
				rec.LastError = "115 离线列表中已无该任务（可能已在远端删除或清理）"
				rec.UpdatedAt = now
				_ = c.offlineStore.UpsertTask(ctx, rec)
			}
		}
	}

	if logger := c.Logger(); logger != nil {
		if len(readyToTransfer) > 0 {
			logger.InfoContext(ctx, fmt.Sprintf("115 离线巡检发现 %d 个已完成待整理任务", len(readyToTransfer)),
				"mode", "offline_poll", "count", len(readyToTransfer))
		} else {
			logger.DebugContext(ctx, "115 离线巡检无新增已完成任务", "mode", "offline_poll", "count", 0)
		}
	}
	return readyToTransfer, nil
}

// MarkOfflineTransferred 标记离线任务已完成云端秒移整理（防重复触发）。
func (c *Client) MarkOfflineTransferred(ctx context.Context, infoHash string) error {
	_, err := c.UpdateOfflineTaskState(ctx, infoHash, "transferred", "", false)
	return err
}

// UpdateOfflineTaskState 更新离线任务整理状态（pending / transferred / skipped / failed / manual）、错误信息与可选重试自增。
func (c *Client) UpdateOfflineTaskState(ctx context.Context, infoHash, transferState, lastError string, incRetry bool) (*OfflineTaskRecord, error) {
	slug := c.cfg.StorageSlug
	rec, err := c.offlineStore.GetByInfoHash(ctx, slug, infoHash)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		return nil, ErrNotFound
	}
	if strings.TrimSpace(transferState) != "" {
		rec.TransferState = strings.TrimSpace(transferState)
	}
	rec.LastError = strings.TrimSpace(lastError)
	if incRetry {
		rec.Retries++
	}
	rec.UpdatedAt = time.Now().UTC()
	if err := c.offlineStore.UpsertTask(ctx, *rec); err != nil {
		return nil, err
	}
	cp := *rec
	return &cp, nil
}

// DeleteOfflineTask 调用 115 OpenAPI /open/offline/del_task 删除远端离线任务（deleteSourceFile=false 时严禁删除网盘文件）。
func (c *Client) DeleteOfflineTask(ctx context.Context, infoHash string, deleteSourceFile bool) error {
	hash := strings.ToLower(strings.TrimSpace(infoHash))
	if hash == "" {
		return ErrInvalidPath
	}
	form := url.Values{}
	form.Set("info_hash", hash)
	if deleteSourceFile {
		form.Set("del_source_file", "1")
	} else {
		form.Set("del_source_file", "0")
	}
	raw, err := c.doOpenAPIRequest(ctx, domain.QoSP1Transfer, BucketAPI, http.MethodPost, "/open/offline/del_task", nil, form, "", defaultAcceptedCodes)
	if err != nil {
		return err
	}
	var env struct {
		State   flexBool `json:"state"`
		Message string   `json:"message"`
		Error   string   `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}
	if !bool(env.State) {
		errText := strings.TrimSpace(env.Error)
		if errText == "" {
			errText = strings.TrimSpace(env.Message)
		}
		return fmt.Errorf("cloud115 删除离线任务失败: %s", errText)
	}
	return nil
}

// ============================
// 115 分享链接目录树解析与勾选转存
// ============================

// ShareLinkInfo 表示解析出的 115 分享码与访问码。
type ShareLinkInfo struct {
	ShareCode   string `json:"share_code"`
	ReceiveCode string `json:"receive_code"`
}

// ShareNode 表示 115 分享目录树中的一个节点。
type ShareNode struct {
	FileID      string      `json:"file_id"`
	ParentCID   string      `json:"parent_cid"`
	Name        string      `json:"name"`
	Path        string      `json:"path"`
	Size        int64       `json:"size"`
	IsDir       bool        `json:"is_dir"`
	ShareCode   string      `json:"share_code"`
	ReceiveCode string      `json:"receive_code"`
	Children    []ShareNode `json:"children,omitempty"`
}

// ParseShareLink 解析 115 分享 URL 与访问码（支持 115.com / 115cdn.com / anxia.com 及中文「提取码：xxxx」）。
func ParseShareLink(raw string) (*ShareLinkInfo, error) {
	m := shareLinkRe.FindStringSubmatch(raw)
	if len(m) < 2 {
		return nil, ErrInvalidShareLink
	}
	info := &ShareLinkInfo{ShareCode: m[1]}
	if cm := shareCodeRe.FindStringSubmatch(raw); len(cm) >= 2 {
		info.ReceiveCode = cm[1]
	}
	return info, nil
}

// SnapShareTree 递归拉取 115 分享目录树（供前端/TG 勾选转存或 ShareMount 不落盘直挂）。
func (c *Client) SnapShareTree(ctx context.Context, shareCode, receiveCode string, maxDepth int) ([]ShareNode, error) {
	if shareCode == "" {
		return nil, ErrInvalidShareLink
	}
	if maxDepth <= 0 {
		maxDepth = 5
	}
	visited := map[string]bool{"0": true}
	return c.snapShareLevel(ctx, shareCode, receiveCode, "0", "/", 0, maxDepth, visited)
}

func (c *Client) snapShareLevel(ctx context.Context, shareCode, receiveCode, cid, curPath string, depth, maxDepth int, visited map[string]bool) ([]ShareNode, error) {
	if depth > maxDepth {
		return nil, nil
	}
	ck, ok := c.pickCookieHealthy()
	if !ok {
		return nil, ErrChannelUnavailable
	}

	var nodes []ShareNode
	offset := 0
	for {
		// HUNT2-07：每页 HTTP 请求前均经过 QoS 限流与 CloudGuard 熔断校验，杜绝第 2 页起绕过限流
		if err := c.qos.Acquire(ctx, domain.QoSP1Transfer, BucketAPI); err != nil {
			return nil, err
		}
		u := fmt.Sprintf("%s/share/snap?share_code=%s&receive_code=%s&cid=%s&offset=%d&limit=200",
			strings.TrimRight(c.cfg.WebAPIBaseURL, "/"),
			url.QueryEscape(shareCode), url.QueryEscape(receiveCode), url.QueryEscape(cid), offset)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Cookie", ck.Cookie)
		req.Header.Set("User-Agent", DefaultOpenAPIUA)

		resp, err := c.httpClient.Do(req)
		if err != nil {
			return nil, err
		}
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if rerr != nil {
			return nil, rerr
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
			return nil, ErrCloudGuardTripped
		}
		if resp.StatusCode == http.StatusUnauthorized {
			c.RecordCookieAuthExpired(ctx, "401", "HTTP 401")
			return nil, ErrCookieAuthExpired
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("cloud115 读取分享目录 HTTP %d: share=%s", resp.StatusCode, shareCode)
		}
		var parsed struct {
			State   flexBool  `json:"state"`
			ErrNo   flexInt64 `json:"errNo"`
			Errno   flexInt64 `json:"errno"`
			Code    flexInt64 `json:"code"`
			Error   string    `json:"error"`
			Message string    `json:"message"`
			Data    struct {
				Count int `json:"count"`
				List  []struct {
					FID flexString `json:"fid"` // 文件存在 fid
					CID flexString `json:"cid"` // 目录存在 cid 且 fid 为空
					N   string     `json:"n"`
					S   any        `json:"s"`
				} `json:"list"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, err
		}
		if !bool(parsed.State) {
			code := int64(parsed.ErrNo)
			if code == 0 {
				code = int64(parsed.Errno)
			}
			if code == 0 {
				code = int64(parsed.Code)
			}
			codeStr := ""
			if code != 0 {
				codeStr = strconv.FormatInt(code, 10)
			}
			msg := firstNonEmptyTip(parsed.Error, parsed.Message, "")
			if isCookieAuthExpiredCode(codeStr, msg) {
				c.RecordCookieAuthExpired(ctx, codeStr, msg)
				return nil, fmt.Errorf("cloud115 读取分享目录失败: %w: share=%s", ErrCookieAuthExpired, shareCode)
			}
			if isCookieRateLimitCode(codeStr, msg) {
				c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
				return nil, fmt.Errorf("cloud115 读取分享目录失败: %w: share=%s", ErrCloudGuardTripped, shareCode)
			}
			if msg != "" {
				return nil, fmt.Errorf("cloud115 读取分享目录失败: share=%s (%s)", shareCode, msg)
			}
			return nil, fmt.Errorf("cloud115 读取分享目录失败: share=%s", shareCode)
		}
		c.RecordCookieAuthSuccess()
		if len(parsed.Data.List) == 0 {
			break
		}
		for _, entry := range parsed.Data.List {
			fid := strings.TrimSpace(entry.FID.String())
			entryCID := strings.TrimSpace(entry.CID.String())
			isDir := fid == ""
			id := fid
			if isDir {
				id = entryCID
			}
			nodePath := normalizeCloudPath(path.Join(curPath, entry.N), isDir)
			node := ShareNode{
				FileID:      id,
				ParentCID:   cid,
				Name:        entry.N,
				Path:        nodePath,
				Size:        parseAnyInt64(entry.S),
				IsDir:       isDir,
				ShareCode:   shareCode,
				ReceiveCode: receiveCode,
			}
			if isDir && id != "" && id != "0" && id != cid && !visited[id] && depth < maxDepth {
				visited[id] = true
				sub, err := c.snapShareLevel(ctx, shareCode, receiveCode, id, nodePath, depth+1, maxDepth, visited)
				delete(visited, id)
				if err != nil {
					return nil, err
				}
				node.Children = sub
			}
			nodes = append(nodes, node)
		}
		offset += len(parsed.Data.List)
		if offset >= parsed.Data.Count || len(parsed.Data.List) < 200 {
			break
		}
	}
	return nodes, nil
}

// ReceiveShareFiles 将勾选的分享文件/目录 ID 批量转存至指定目标目录 cid。
func (c *Client) ReceiveShareFiles(ctx context.Context, shareCode, receiveCode string, fileIDs []string, targetCID string) error {
	startAt := time.Now()
	logger := c.Logger()
	if shareCode == "" || len(fileIDs) == 0 || targetCID == "" {
		return ErrInvalidPath
	}
	ck, ok := c.pickCookieHealthy()
	if !ok {
		if logger != nil {
			logger.WarnContext(ctx, "115 分享转存失败：无健康 Cookie 通道",
				"mode", "share_receive", "share_code", shareCode, "count", len(fileIDs), "reason", "no_cookie_channel")
		}
		return ErrChannelUnavailable
	}
	if err := c.qos.Acquire(ctx, domain.QoSP1Transfer, BucketAPI); err != nil {
		return err
	}

	form := url.Values{}
	form.Set("share_code", shareCode)
	form.Set("receive_code", receiveCode)
	form.Set("file_id", strings.Join(fileIDs, ","))
	form.Set("cid", targetCID)

	u := strings.TrimRight(c.cfg.WebAPIBaseURL, "/") + "/share/receive"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Cookie", ck.Cookie)
	req.Header.Set("User-Agent", DefaultOpenAPIUA)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if logger != nil {
			logger.WarnContext(ctx, "115 分享转存请求失败",
				"mode", "share_receive", "share_code", shareCode, "count", len(fileIDs),
				"span_ms", time.Since(startAt).Milliseconds(), "error", err.Error())
		}
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
		return fmt.Errorf("cloud115 分享转存失败: %w (HTTP 429)", ErrCloudGuardTripped)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		c.RecordCookieAuthExpired(ctx, "401", "HTTP 401")
		return fmt.Errorf("cloud115 分享转存失败: %w (HTTP 401)", ErrCookieAuthExpired)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("cloud115 分享转存 HTTP %d", resp.StatusCode)
	}

	var parsed struct {
		State   flexBool  `json:"state"`
		ErrNo   flexInt64 `json:"errNo"`
		Errno   flexInt64 `json:"errno"`
		Code    flexInt64 `json:"code"`
		Error   string    `json:"error"`
		Message string    `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return err
	}
	if !bool(parsed.State) {
		code := int64(parsed.ErrNo)
		if code == 0 {
			code = int64(parsed.Errno)
		}
		if code == 0 {
			code = int64(parsed.Code)
		}
		codeStr := ""
		if code != 0 {
			codeStr = strconv.FormatInt(code, 10)
		}
		msg := firstNonEmptyTip(parsed.Error, parsed.Message, "")
		if isCookieAuthExpiredCode(codeStr, msg) {
			c.RecordCookieAuthExpired(ctx, codeStr, msg)
			return fmt.Errorf("cloud115 分享转存失败: %w: %s", ErrCookieAuthExpired, msg)
		}
		if isCookieRateLimitCode(codeStr, msg) {
			c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
			return fmt.Errorf("cloud115 分享转存失败: %w: %s", ErrCloudGuardTripped, msg)
		}
		if logger != nil {
			logger.WarnContext(ctx, "115 分享转存被远端拒绝",
				"mode", "share_receive", "share_code", shareCode, "count", len(fileIDs),
				"span_ms", time.Since(startAt).Milliseconds(), "error", msg)
		}
		return fmt.Errorf("cloud115 分享转存失败: %s", msg)
	}
	c.RecordCookieAuthSuccess()
	if logger != nil {
		logger.InfoContext(ctx, fmt.Sprintf("115 分享转存成功：共转存 %d 项", len(fileIDs)),
			"mode", "share_receive", "share_code", shareCode, "count", len(fileIDs),
			"target_cid", targetCID, "span_ms", time.Since(startAt).Milliseconds())
	}
	return nil
}
