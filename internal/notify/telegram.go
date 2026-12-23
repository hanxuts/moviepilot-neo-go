package notify

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	defaultTelegramAPIBase = "https://api.telegram.org"
	defaultRichCooldown    = 10 * time.Minute
	coverFetchTimeout      = 8 * time.Second
	coverMaxBytes          = 10 << 20 // 10MB 封面拉取上限
)

// ErrUnauthorizedTelegramSender 表示收到来自白名单之外的 Telegram 会话或用户的交互请求。
var ErrUnauthorizedTelegramSender = errors.New("未授权的 Telegram 发送者或会话")

// TelegramConfig 配置 Telegram Bot 发送端与双向交互客户端。
type TelegramConfig struct {
	Name               string
	BotToken           string
	DefaultChatID      string
	AllowedChatIDs     []string // 允许交互的会话白名单（默认自动纳入 DefaultChatID）
	AllowedUserIDs     []string // 允许交互的用户白名单
	AdminUserIDs       []string // 管理员用户白名单（与 AllowedUserIDs 合并）
	APIBaseURL         string
	WebhookSecret      string
	RichMessageEnabled bool
	RichCooldown       time.Duration
	PollTimeoutSec     int
	DisablePolling     bool // 为 true 时禁用 getUpdates 长轮询（例如显式走 Webhook 模式）
	AllowPrivateCover  bool // 默认 false 严防封面抓取 SSRF；仅单元测试本地 httptest 显式放行
	HTTPClient         *http.Client
	Logger             *slog.Logger
}

// TelegramBotCommand 对应 Telegram Bot API BotCommand 结构，用于 setMyCommands 注册交互命令菜单。
type TelegramBotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

// IngestLink 表示从用户 Telegram 消息中自动识别出的磁力 / ed2k 链接。
type IngestLink struct {
	Kind   string `json:"kind"` // magnet | ed2k
	RawURL string `json:"raw_url"`
}

// IngestEvent 表示用户发送可入库链接时触发的回调事件。
type IngestEvent struct {
	ChatID    string       `json:"chat_id"`
	UserID    string       `json:"user_id"`
	Username  string       `json:"username,omitempty"`
	MessageID string       `json:"message_id"`
	Text      string       `json:"text"`
	Links     []IngestLink `json:"links"`
}

// RequestApprovalEvent 表示求片审批 inline callback 事件。
type RequestApprovalEvent struct {
	ChatID    string `json:"chat_id"`
	UserID    string `json:"user_id"`
	Username  string `json:"username,omitempty"`
	MessageID string `json:"message_id"`
	RequestID string `json:"request_id"`
	Approved  bool   `json:"approved"` // true=批准, false=拒绝
}

// CallbackResponse 定义业务回调处理后返回给 Telegram 引擎的原地卡片更新指令。
type CallbackResponse struct {
	ToastText       string
	ShowAlert       bool
	UpdateCard      bool
	UpdatedTitle    string
	UpdatedText     string
	UpdatedRichHTML string
	Buttons         [][]domain.ActionButton
}

// TelegramInteractionHandler 定义 Telegram 双向交互事件回调集合。
type TelegramInteractionHandler struct {
	OnIngestLink      func(ctx context.Context, ev IngestEvent) error
	OnRequestApproval func(ctx context.Context, ev RequestApprovalEvent) (*CallbackResponse, error)
	OnTextMessage     func(ctx context.Context, msg *TelegramMessage) error
	OnCallback        func(ctx context.Context, cb *TelegramCallbackQuery) (*CallbackResponse, error)
}

// TelegramUpdate 对应 Telegram Bot API Update JSON 结构。
type TelegramUpdate struct {
	UpdateID      int64                  `json:"update_id"`
	Message       *TelegramMessage       `json:"message,omitempty"`
	CallbackQuery *TelegramCallbackQuery `json:"callback_query,omitempty"`
}

// TelegramUser 对应 Telegram User 结构。
type TelegramUser struct {
	ID        int64  `json:"id"`
	Username  string `json:"username,omitempty"`
	FirstName string `json:"first_name,omitempty"`
}

// TelegramChat 对应 Telegram Chat 结构。
type TelegramChat struct {
	ID   int64  `json:"id"`
	Type string `json:"type,omitempty"`
}

// TelegramMessage 对应 Telegram Message 结构。
type TelegramMessage struct {
	MessageID int64         `json:"message_id"`
	From      *TelegramUser `json:"from,omitempty"`
	Chat      TelegramChat  `json:"chat"`
	Text      string        `json:"text,omitempty"`
	Caption   string        `json:"caption,omitempty"`
}

// TelegramCallbackQuery 对应 Telegram Inline Button CallbackQuery 结构。
type TelegramCallbackQuery struct {
	ID      string           `json:"id"`
	From    TelegramUser     `json:"from"`
	Message *TelegramMessage `json:"message,omitempty"`
	Data    string           `json:"data,omitempty"`
}

var (
	reMagnetLink = regexp.MustCompile(`(?i)magnet:\?xt=urn:(?:btih|btmh):[^\s<>"']+`)
	reED2KLink   = regexp.MustCompile(`(?i)ed2k://\|file\|[^\s<>"']+`)
)

// ExtractIngestLinks 从文本中提取全部磁力与 ed2k 链接。
func ExtractIngestLinks(text string) []IngestLink {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	seen := make(map[string]struct{})
	var out []IngestLink

	addUnique := func(link IngestLink) {
		key := link.Kind + "|" + strings.ToLower(link.RawURL)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, link)
	}

	for _, m := range reMagnetLink.FindAllString(text, -1) {
		addUnique(IngestLink{Kind: "magnet", RawURL: strings.TrimRight(m, ".,;)")})
	}
	for _, m := range reED2KLink.FindAllString(text, -1) {
		addUnique(IngestLink{Kind: "ed2k", RawURL: strings.TrimRight(m, ".,;)")})
	}
	return out
}

// BuildRequestApprovalButtons 生成求片审批标准 inline 按钮行。
func BuildRequestApprovalButtons(requestID string) [][]domain.ActionButton {
	return [][]domain.ActionButton{
		{
			{Text: "✅ 同意求片", CallbackData: "req:approve:" + strings.TrimSpace(requestID)},
			{Text: "🚫 拒绝", CallbackData: "req:reject:" + strings.TrimSpace(requestID)},
		},
	}
}

// TelegramClient 实现 Telegram Rich Message 发送、旧网关 404/501 熔断降级、原地编辑与双向交互。
type TelegramClient struct {
	name              string
	botToken          string
	defaultChatID     string
	allowedChats      map[string]bool
	allowedUsers      map[string]bool
	adminUsers        map[string]bool
	apiBaseURL        string
	webhookSecret     string
	richEnabled       bool
	richCooldown      time.Duration
	pollTimeout       int
	disablePolling    bool
	allowPrivateCover bool
	client            *http.Client
	pollClient        *http.Client
	logger            *slog.Logger

	mu                sync.RWMutex
	richDisabledUntil time.Time
	nowFn             func() time.Time
}

// 编译期断言 TelegramClient 同时实现 ChannelDriver 与 domain.NotificationSender。
var (
	_ ChannelDriver             = (*TelegramClient)(nil)
	_ domain.NotificationSender = (*TelegramClient)(nil)
)

// NewTelegramClient 构造 Telegram 客户端。
func NewTelegramClient(cfg TelegramConfig) *TelegramClient {
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 25 * time.Second}
	}
	name := strings.TrimSpace(cfg.Name)
	if name == "" {
		name = "telegram"
	}
	cooldown := cfg.RichCooldown
	if cooldown <= 0 {
		cooldown = defaultRichCooldown
	}
	pollSec := cfg.PollTimeoutSec
	if pollSec <= 0 {
		pollSec = 25
	}
	allowedChats := make(map[string]bool)
	allowedUsers := make(map[string]bool)
	adminUsers := make(map[string]bool)
	addIDTokens := func(dst map[string]bool, raw string) string {
		first := ""
		parts := strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
		})
		for _, p := range parts {
			if s := strings.TrimSpace(p); s != "" {
				if first == "" {
					first = s
				}
				dst[s] = true
			}
		}
		return first
	}
	defaultChat := addIDTokens(allowedChats, cfg.DefaultChatID)
	for _, cid := range cfg.AllowedChatIDs {
		addIDTokens(allowedChats, cid)
	}
	for _, uid := range cfg.AllowedUserIDs {
		addIDTokens(allowedUsers, uid)
	}
	for _, uid := range cfg.AdminUserIDs {
		addIDTokens(allowedUsers, uid)
		addIDTokens(adminUsers, uid)
	}
	pollTimeoutDur := time.Duration(pollSec+20) * time.Second
	pollHC := &http.Client{
		Transport:     hc.Transport,
		CheckRedirect: hc.CheckRedirect,
		Jar:           hc.Jar,
		Timeout:       pollTimeoutDur,
	}
	return &TelegramClient{
		name:              name,
		botToken:          strings.TrimSpace(cfg.BotToken),
		defaultChatID:     defaultChat,
		allowedChats:      allowedChats,
		allowedUsers:      allowedUsers,
		adminUsers:        adminUsers,
		apiBaseURL:        strings.TrimRight(firstNonEmpty(cfg.APIBaseURL, defaultTelegramAPIBase), "/"),
		webhookSecret:     strings.TrimSpace(cfg.WebhookSecret),
		richEnabled:       cfg.RichMessageEnabled,
		richCooldown:      cooldown,
		pollTimeout:       pollSec,
		disablePolling:    cfg.DisablePolling,
		allowPrivateCover: cfg.AllowPrivateCover,
		client:            hc,
		pollClient:        pollHC,
		logger:            cfg.Logger,
		nowFn:             time.Now,
	}
}

func (t *TelegramClient) Name() string { return t.name }

// IsRichCircuitOpen 返回当前是否处于旧网关 404/501 熔断降级冷却期。
func (t *TelegramClient) IsRichCircuitOpen() bool {
	t.mu.RLock()
	until := t.richDisabledUntil
	t.mu.RUnlock()
	return t.nowFn().Before(until)
}

func (t *TelegramClient) tripRichCircuit() {
	t.mu.Lock()
	t.richDisabledUntil = t.nowFn().Add(t.richCooldown)
	t.mu.Unlock()
}

func (t *TelegramClient) resolveChatID(userID string) (string, error) {
	chatID := strings.TrimSpace(userID)
	if chatID == "" {
		chatID = t.defaultChatID
	}
	if chatID == "" {
		return "", errors.New("Telegram chat_id 未配置")
	}
	return chatID, nil
}

func (t *TelegramClient) callAPI(ctx context.Context, method string, payload map[string]any) (json.RawMessage, error) {
	return t.callAPIWithClient(ctx, t.client, method, payload)
}

func unwrapSanitizedNetErr(err error, botToken string) error {
	if err == nil {
		return nil
	}
	for {
		var ue *url.Error
		if !errors.As(err, &ue) {
			break
		}
		if ue.Err == nil {
			return errors.New("transport error")
		}
		err = ue.Err
	}
	if botToken == "" {
		return err
	}
	msg := err.Error()
	sanitized := msg
	for _, secret := range []string{
		botToken,
		url.PathEscape(botToken),
		url.QueryEscape(botToken),
	} {
		if secret != "" {
			sanitized = strings.ReplaceAll(sanitized, secret, "***REDACTED***")
		}
	}
	if sanitized != msg {
		return errors.New(sanitized)
	}
	return err
}

func (t *TelegramClient) callAPIWithClient(ctx context.Context, hc *http.Client, method string, payload map[string]any) (json.RawMessage, error) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, errors.New("Telegram 请求序列化失败")
	}
	return t.doAPIRequest(ctx, hc, method, "application/json", encoded)
}

func (t *TelegramClient) callAPIMultipart(
	ctx context.Context,
	method string,
	fields map[string]string,
	fileField, fileName, mimeType string,
	fileBytes []byte,
) (json.RawMessage, error) {
	if t.botToken == "" {
		return nil, errors.New("Telegram bot_token 未配置")
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for k, v := range fields {
		if err := writer.WriteField(k, v); err != nil {
			return nil, errors.New("Telegram multipart 字段构造失败")
		}
	}
	if fileField != "" && len(fileBytes) > 0 {
		if fileName == "" {
			fileName = "cover.jpg"
		}
		if mimeType == "" {
			mimeType = "application/octet-stream"
		}
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="%s"; filename="%s"`, fileField, fileName))
		h.Set("Content-Type", mimeType)
		part, err := writer.CreatePart(h)
		if err != nil {
			return nil, errors.New("Telegram multipart 文件分片构造失败")
		}
		if _, err := part.Write(fileBytes); err != nil {
			return nil, errors.New("Telegram multipart 文件写入失败")
		}
	}
	if err := writer.Close(); err != nil {
		return nil, errors.New("Telegram multipart 封装失败")
	}

	return t.doAPIRequest(ctx, t.client, method, writer.FormDataContentType(), body.Bytes())
}

func (t *TelegramClient) doAPIRequest(ctx context.Context, hc *http.Client, method, contentType string, body []byte) (json.RawMessage, error) {
	if t.botToken == "" {
		return nil, errors.New("Telegram bot_token 未配置")
	}
	if hc == nil {
		hc = t.client
	}
	endpoint := fmt.Sprintf("%s/bot%s/%s", t.apiBaseURL, t.botToken, method)
	var wroteRequest atomic.Bool
	trace := &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				wroteRequest.Store(true)
			}
		},
	}
	tracedCtx := httptrace.WithClientTrace(ctx, trace)
	req, err := http.NewRequestWithContext(tracedCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errors.New("Telegram 请求构造失败")
	}
	req.Header.Set("Content-Type", contentType)

	resp, err := hc.Do(req)
	if err != nil {
		if wroteRequest.Load() {
			return nil, &AmbiguousDeliveryError{
				Channel: t.name,
				Method:  method,
				Err:     unwrapSanitizedNetErr(err, t.botToken),
			}
		}
		// 严禁直接包装 *url.Error，避免泄露 /bot<token>/
		return nil, fmt.Errorf("Telegram %s 网络请求失败", method)
	}
	defer resp.Body.Close()

	return t.parseAPIResponse(method, resp, wroteRequest.Load())
}

func (t *TelegramClient) parseAPIResponse(method string, resp *http.Response, wroteRequest bool) (json.RawMessage, error) {
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if rerr != nil {
		if wroteRequest && resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil, &AmbiguousDeliveryError{
				Channel: t.name,
				Method:  method,
				Err:     unwrapSanitizedNetErr(rerr, t.botToken),
			}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, &HTTPStatusError{
				Channel:    t.name,
				StatusCode: resp.StatusCode,
				Body:       fmt.Sprintf("读取响应失败: %v", unwrapSanitizedNetErr(rerr, t.botToken)),
				RetryAfter: ParseRetryAfter(resp.Header.Get("Retry-After"), t.nowFn()),
			}
		}
		return nil, fmt.Errorf("Telegram %s 读取响应失败", method)
	}

	var envelope struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	uerr := json.Unmarshal(raw, &envelope)

	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !envelope.OK {
		if resp.StatusCode >= 200 && resp.StatusCode < 300 && uerr != nil {
			if wroteRequest {
				return nil, &AmbiguousDeliveryError{
					Channel: t.name,
					Method:  method,
					Err:     fmt.Errorf("响应解析失败: %w", uerr),
				}
			}
			return nil, fmt.Errorf("Telegram %s 响应解析失败", method)
		}
		code := resp.StatusCode
		if uerr == nil && envelope.ErrorCode > 0 {
			code = envelope.ErrorCode
		}
		retryAfter := ParseRetryAfter(resp.Header.Get("Retry-After"), t.nowFn())
		if retryAfter == 0 && uerr == nil && envelope.Parameters.RetryAfter > 0 {
			retryAfter = time.Duration(envelope.Parameters.RetryAfter) * time.Second
		}
		var desc string
		if uerr == nil {
			desc = strings.TrimSpace(envelope.Description)
		}
		if desc == "" {
			desc = strings.TrimSpace(string(raw))
		}
		// 脱敏防止意外回显 token / chat_id
		if t.botToken != "" {
			desc = strings.ReplaceAll(desc, t.botToken, "***REDACTED***")
		}
		return nil, &HTTPStatusError{
			Channel:    t.name,
			StatusCode: code,
			Body:       desc,
			RetryAfter: retryAfter,
		}
	}
	return envelope.Result, nil
}

// fetchCoverImage 复用当前客户端代理/传输层，在 8s 超时与 10MB 上限内抓取合法图片字节；
// 失败或非图片时静默返回空字节，绝不阻塞消息发送。
func (t *TelegramClient) fetchCoverImage(ctx context.Context, imageURL string) ([]byte, string, string) {
	trimmed := strings.TrimSpace(imageURL)
	if !isSafeHTTPURL(trimmed) {
		return nil, "", ""
	}
	fetchCtx, cancel := context.WithTimeout(ctx, coverFetchTimeout)
	defer cancel()

	if err := ValidateExternalURL(fetchCtx, trimmed, t.allowPrivateCover); err != nil {
		return nil, "", ""
	}

	req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, trimmed, nil)
	if err != nil {
		return nil, "", ""
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; MoviePilot-Neo-Go/1.0)")

	var hc *http.Client
	if !t.allowPrivateCover && (t.client == nil || t.client.Transport == nil) {
		hc = NewSSRFSafeHTTPClient(coverFetchTimeout, false)
	} else {
		var tr http.RoundTripper
		if t.client != nil {
			tr = t.client.Transport
		}
		hc = &http.Client{
			Timeout:   coverFetchTimeout,
			Transport: tr,
			CheckRedirect: func(r *http.Request, via []*http.Request) error {
				if len(via) >= 5 {
					return errors.New("重定向次数过多")
				}
				return ValidateExternalURL(r.Context(), r.URL.String(), t.allowPrivateCover)
			},
		}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, "", ""
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", ""
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, coverMaxBytes+1))
	if err != nil || len(data) == 0 || len(data) > coverMaxBytes {
		return nil, "", ""
	}
	fileName, mimeType, ok := DetectImageMeta(data)
	if !ok {
		return nil, "", ""
	}
	return data, fileName, mimeType
}

func isRateLimitErr(err error) bool {
	var se *HTTPStatusError
	if errors.As(err, &se) {
		if se.StatusCode == http.StatusTooManyRequests {
			return true
		}
		low := strings.ToLower(se.Body)
		if strings.Contains(low, "too many requests") || (strings.Contains(low, "429") && strings.Contains(low, "retry after")) {
			return true
		}
	}
	return false
}

func isRichUnsupportedErr(err error) bool {
	var se *HTTPStatusError
	if errors.As(err, &se) {
		if se.StatusCode == http.StatusNotFound || se.StatusCode == http.StatusNotImplemented {
			return true
		}
		low := strings.ToLower(se.Body)
		for _, tok := range []string{
			"method not found",
			"unknown method",
			"not implemented",
			"bot_rich_messages",
		} {
			if strings.Contains(low, tok) {
				return true
			}
		}
		if strings.Contains(low, "rich_message") || strings.Contains(low, "sendrichmessage") || strings.Contains(low, "rich message") {
			for _, reason := range []string{"not supported", "unsupported", "not allowed", "disabled", "premium"} {
				if strings.Contains(low, reason) {
					return true
				}
			}
		}
	}
	return false
}

func isLegacyHTMLRejectedErr(err error) bool {
	var se *HTTPStatusError
	if errors.As(err, &se) && se.StatusCode == http.StatusBadRequest {
		low := strings.ToLower(se.Body)
		return strings.Contains(low, "can't parse entities") || strings.Contains(low, "unsupported start tag") || strings.Contains(low, "parse")
	}
	return false
}

func isExplicitTelegramClientRejection(err error) bool {
	var se *HTTPStatusError
	if !errors.As(err, &se) {
		return false
	}
	return se.StatusCode >= 400 &&
		se.StatusCode < 500 &&
		se.StatusCode != http.StatusTooManyRequests &&
		se.StatusCode != http.StatusNotFound
}

func isExtendedButtonRejectedErr(err error) bool {
	var se *HTTPStatusError
	if errors.As(err, &se) && se.StatusCode == http.StatusBadRequest {
		low := strings.ToLower(se.Body)
		return strings.Contains(low, "copy_text") ||
			strings.Contains(low, "button style") ||
			strings.Contains(low, "button_style") ||
			strings.Contains(low, `unknown field "style"`) ||
			strings.Contains(low, "style") && strings.Contains(low, "button") ||
			strings.Contains(low, "icon_custom_emoji_id") ||
			strings.Contains(low, "disabledbutton") ||
			strings.Contains(low, "disabled") && strings.Contains(low, "button") ||
			strings.Contains(low, "inline keyboard")
	}
	return false
}

func extractTelegramMessageID(result json.RawMessage) string {
	var msg struct {
		MessageID int64 `json:"message_id"`
	}
	if json.Unmarshal(result, &msg) == nil && msg.MessageID > 0 {
		return strconv.FormatInt(msg.MessageID, 10)
	}
	return ""
}

// Send 发送通知消息：
// - 支持自定义 RichHTML / RichMarkdown 优先路由与 ForcePlain 直走传统通道；
// - 支持 Bot API 10.1+ 封面图 multipart（tg://photo?id=cover + attach://cover）上传；
// - 三层无缝降级容错（扩展按钮剥离重试 -> 含图去图重试 -> 404/501/unsupported 10分钟熔断降级，非 429 兜底本条降级必达，429 绝不降级）；
// - 传统模式支持 sendPhoto 海报封面发送及超 1024 字符续段 sendMessage、sendPhoto 失败自动回退纯 sendMessage。
func (t *TelegramClient) Send(ctx context.Context, msg domain.NotificationMessage) (string, error) {
	chatID, err := t.resolveChatID(msg.UserID)
	if err != nil {
		return "", err
	}
	richButtons := ActionButtonsToRich(msg.Buttons)

	var (
		imgBytes []byte
		imgName  string
		imgMime  string
	)
	if len(msg.ImageData) > 0 && len(msg.ImageData) <= coverMaxBytes {
		if detectedName, detectedMime, ok := DetectImageMeta(msg.ImageData); ok {
			imgBytes = msg.ImageData
			imgName = strings.TrimSpace(msg.ImageName)
			if imgName == "" {
				imgName = detectedName
			}
			imgMime = detectedMime
		}
	}
	if len(imgBytes) == 0 && isSafeHTTPURL(msg.Image) {
		imgBytes, imgName, imgMime = t.fetchCoverImage(ctx, msg.Image)
	}

	// 纯图片直发模式：当携带有效图片字节且未提供任何标题/正文/富文本时，直接通过 sendPhoto 发送无字高清原图
	if len(imgBytes) > 0 &&
		strings.TrimSpace(msg.Title) == "" &&
		strings.TrimSpace(msg.Text) == "" &&
		strings.TrimSpace(msg.RichHTML) == "" &&
		strings.TrimSpace(msg.RichMarkdown) == "" {
		var kb map[string]any
		if len(richButtons) > 0 {
			kb = BuildInlineKeyboard(richButtons, false)
		}
		return t.sendLegacyPhoto(ctx, chatID, "", kb, "", imgBytes, imgName, imgMime)
	}

	var fallbackRichHTML string

	// 1. 若未强制普通模式、已启用 Rich Message（或显式 ForceRich）且未触发旧网关熔断，优先尝试 sendRichMessage
	if !msg.ForcePlain && (t.richEnabled || msg.ForceRich) && !t.IsRichCircuitOpen() {
		prepared := BuildRichMessageContent(msg, len(imgBytes) > 0, richButtons, true)
		fallbackRichHTML = prepared.FallbackHTML

		id, sentCount, totalSegments, rerr := t.sendRichSegments(ctx, chatID, prepared, richButtons, imgBytes, imgName, imgMime)
		if rerr == nil {
			return id, nil
		}
		// 若首段已成功发出，严禁吞错返回 nil，也不降级/不整条重放已送达首段
		if sentCount > 0 {
			tripped := false
			if isRichUnsupportedErr(rerr) {
				t.tripRichCircuit()
				tripped = true
			}
			if t.logger != nil {
				t.logger.WarnContext(ctx, "Telegram Rich Message 分段部分发送失败，已阻止重复降级与整条重发",
					"channel", t.name,
					"circuit_tripped", tripped,
					"sent_segments", sentCount,
					"total_segments", totalSegments,
					"reason", rerr.Error(),
				)
			}
			return id, &PartialSendError{
				Channel:       t.name,
				SentSegments:  sentCount,
				TotalSegments: totalSegments,
				LastMessageID: id,
				NoReplay:      true,
				Err:           rerr,
			}
		}
		// 429 限流绝不降级，避免重复轰炸
		if isRateLimitErr(rerr) {
			return "", rerr
		}
		// 请求已写出但响应丢失（结果不明）：严禁自动降级为传统 HTML，避免重复通知
		if isAmbiguousDeliveryError(rerr) {
			if t.logger != nil {
				t.logger.WarnContext(ctx, "Telegram Rich Message 请求已写出但响应丢失，为防重复通知已跳过降级",
					"channel", t.name,
					"sent_segments", sentCount,
					"total_segments", totalSegments,
					"reason", rerr.Error(),
				)
			}
			return "", rerr
		}
		// 404/501/不支持 Rich -> 触发 10 分钟熔断冷却
		tripped := false
		if isRichUnsupportedErr(rerr) {
			t.tripRichCircuit()
			tripped = true
		}
		if t.logger != nil {
			t.logger.WarnContext(ctx, "Telegram Rich Message 发送失败，自动降级为传统 HTML 消息",
				"channel", t.name,
				"circuit_tripped", tripped,
				"sent_segments", sentCount,
				"reason", rerr.Error(),
			)
		}
		// 首段未发出：无论是熔断还是单条非 429 错误，一律无缝降级到传统模式确保推送必达
	}

	// 2. 传统发送模式（支持 sendPhoto 封面海报 + 续段 sendMessage + 自动纯文本终极兜底）
	var legacyHTML string
	if msg.ForcePlain {
		legacyHTML = BuildPlainLegacyHTML(msg)
	} else {
		if fallbackRichHTML == "" {
			if strings.TrimSpace(msg.RichHTML) != "" {
				fallbackRichHTML = msg.RichHTML
			} else if strings.TrimSpace(msg.RichMarkdown) != "" {
				fallbackRichHTML = RenderMarkdownToSafeRichHTML(msg.RichMarkdown)
			} else {
				fallbackRichHTML = BuildRichHTMLCard(msg.Title, msg.Text, RichRenderOptions{
					TorrentLink:   msg.Link,
					ExplicitHTML:  strings.EqualFold(strings.TrimSpace(msg.ParseMode), "html"),
					AllowExtended: false,
				})
			}
		}
		legacyHTML = DowngradeRichHTMLToLegacyHTML(fallbackRichHTML)
	}
	return t.sendLegacySegments(ctx, chatID, legacyHTML, richButtons, false, msg.Image, imgBytes, imgName, imgMime)
}

func (t *TelegramClient) sendRichSegments(
	ctx context.Context,
	chatID string,
	prepared RichPreparedContent,
	buttons [][]RichButton,
	coverBytes []byte,
	coverName, coverMime string,
) (string, int, int, error) {
	var segments []string
	if prepared.IsMarkdown {
		segments = SplitRichMarkdownBalanced(prepared.Content, TelegramRichSafeChars)
	} else {
		segments = SplitRichHTMLBalanced(prepared.Content, TelegramRichSafeChars)
	}
	if len(segments) == 0 {
		return "", 0, 0, errors.New("Telegram Rich 消息正文为空")
	}

	allowExtended := true
	var (
		lastMsgID string
		sentCount int
	)

	for idx := 0; idx < len(segments); idx++ {
		segContent := segments[idx]
		strippedMedia := false

		for {
			richObj := map[string]any{}
			if prepared.IsMarkdown {
				richObj["markdown"] = segContent
			} else {
				richObj["html"] = segContent
			}

			useMultipart := false
			if !strippedMedia && len(coverBytes) > 0 && strings.Contains(segContent, "tg://photo?id=cover") {
				richObj["media"] = []map[string]any{
					{
						"id": "cover",
						"media": map[string]any{
							"type":  "photo",
							"media": "attach://cover",
						},
					},
				}
				useMultipart = true
			}

			var kb map[string]any
			if idx == len(segments)-1 && len(buttons) > 0 && (prepared.IsMarkdown || !strings.Contains(strings.ToLower(segContent), "<tg-button-row")) {
				kb = BuildInlineKeyboard(buttons, allowExtended)
			}

			var (
				res json.RawMessage
				err error
			)
			if useMultipart {
				rmJSON, merr := json.Marshal(richObj)
				if merr != nil {
					return lastMsgID, sentCount, len(segments), errors.New("Telegram Rich 消息序列化失败")
				}
				fields := map[string]string{
					"chat_id":      chatID,
					"rich_message": string(rmJSON),
				}
				if kb != nil {
					if kbJSON, kerr := json.Marshal(kb); kerr == nil {
						fields["reply_markup"] = string(kbJSON)
					}
				}
				res, err = t.callAPIMultipart(ctx, "sendRichMessage", fields, "cover", coverName, coverMime, coverBytes)
			} else {
				payload := map[string]any{
					"chat_id":      chatID,
					"rich_message": richObj,
				}
				if kb != nil {
					payload["reply_markup"] = kb
				}
				res, err = t.callAPI(ctx, "sendRichMessage", payload)
			}

			if err == nil {
				if id := extractTelegramMessageID(res); id != "" {
					lastMsgID = id
				}
				sentCount++
				break
			}

			// 429、明确不支持 sendRichMessage 或投递结果不明（请求已写出但响应丢失）直接上抛，严禁剥离重试
			if isRateLimitErr(err) || isRichUnsupportedErr(err) || isAmbiguousDeliveryError(err) {
				return lastMsgID, sentCount, len(segments), err
			}

			// 降级层 (a)：扩展按钮字段被拒 -> 剥离扩展按钮属性并同步后续分段重试
			hasButtons := len(buttons) > 0 || (!prepared.IsMarkdown && strings.Contains(strings.ToLower(segContent), "<tg-button"))
			if allowExtended && hasButtons && isExtendedButtonRejectedErr(err) {
				allowExtended = false
				if !prepared.IsMarkdown {
					segContent = DowngradeRichButtonsInHTML(segContent, buttons)
					segments[idx] = segContent
					for rem := idx + 1; rem < len(segments); rem++ {
						segments[rem] = DowngradeRichButtonsInHTML(segments[rem], buttons)
					}
				}
				continue
			}

			// 降级层 (b)：仅在 Telegram 明确客户端拒绝（非 404/429 的 4xx）时，剥离图片标签与 media 附件重试纯 Rich
			if !strippedMedia && isExplicitTelegramClientRejection(err) && (useMultipart || HasRichMediaContent(segContent, prepared.IsMarkdown)) {
				strippedMedia = true
				if prepared.IsMarkdown {
					segContent = StripRichMediaMarkdown(segContent)
				} else {
					segContent = StripRichMediaHTML(segContent)
				}
				if strings.TrimSpace(segContent) == "" {
					segContent = "<p>-</p>"
					if prepared.IsMarkdown {
						segContent = "-"
					}
				}
				segments[idx] = segContent
				continue
			}

			return lastMsgID, sentCount, len(segments), err
		}
	}
	return lastMsgID, sentCount, len(segments), nil
}

func (t *TelegramClient) sendLegacySegments(
	ctx context.Context,
	chatID, legacyHTML string,
	buttons [][]RichButton,
	allowExtended bool,
	imageURL string,
	imageBytes []byte,
	imageName, imageMime string,
) (string, error) {
	if strings.TrimSpace(legacyHTML) == "" {
		legacyHTML = "-"
	}

	hasImage := len(imageBytes) > 0 || isSafeHTTPURL(imageURL)
	if hasImage {
		photoSegs := SplitRichHTMLBalancedWithFirstLimit(legacyHTML, TelegramLegacyCaptionMaxChars, TelegramLegacyMaxChars)
		if len(photoSegs) > 0 && telegramUTF16Len(photoSegs[0]) <= 1024 {
			var kb map[string]any
			if len(photoSegs) == 1 && len(buttons) > 0 {
				kb = BuildInlineKeyboard(buttons, allowExtended)
			}
			photoID, photoErr := t.sendLegacyPhoto(ctx, chatID, photoSegs[0], kb, imageURL, imageBytes, imageName, imageMime)
			if photoErr == nil {
				lastMsgID := photoID
				if len(photoSegs) > 1 {
					tailID, tailErr := t.sendLegacyTextChunks(ctx, chatID, photoSegs[1:], buttons, allowExtended)
					if tailErr != nil {
						if tailID != "" {
							lastMsgID = tailID
						}
						var innerPartial *PartialSendError
						if errors.As(tailErr, &innerPartial) {
							return lastMsgID, &PartialSendError{
								Channel:       t.name,
								SentSegments:  1 + innerPartial.SentSegments,
								TotalSegments: len(photoSegs),
								LastMessageID: lastMsgID,
								NoReplay:      true,
								Err:           innerPartial.Err,
							}
						}
						return lastMsgID, &PartialSendError{
							Channel:       t.name,
							SentSegments:  1,
							TotalSegments: len(photoSegs),
							LastMessageID: lastMsgID,
							NoReplay:      true,
							Err:           tailErr,
						}
					}
					if tailID != "" {
						lastMsgID = tailID
					}
				}
				return lastMsgID, nil
			}
			// 429 限流或投递结果不明不回退，避免重复轰炸
			if isRateLimitErr(photoErr) || isAmbiguousDeliveryError(photoErr) {
				return "", photoErr
			}
			// sendPhoto 失败：自动回退纯 sendMessage 发送全部段落
		}
	}

	segments := SplitRichHTMLBalanced(legacyHTML, TelegramLegacyMaxChars)
	return t.sendLegacyTextChunks(ctx, chatID, segments, buttons, allowExtended)
}

func (t *TelegramClient) sendLegacyPhoto(
	ctx context.Context,
	chatID, caption string,
	kb map[string]any,
	imageURL string,
	imageBytes []byte,
	imageName, imageMime string,
) (string, error) {
	sendAttempt := func(capText, parseMode string) (json.RawMessage, error) {
		trimmedCap := strings.TrimSpace(capText)
		if len(imageBytes) > 0 {
			fields := map[string]string{
				"chat_id": chatID,
			}
			if trimmedCap != "" {
				fields["caption"] = capText
				if parseMode != "" {
					fields["parse_mode"] = parseMode
				}
			}
			if kb != nil {
				if kbJSON, err := json.Marshal(kb); err == nil {
					fields["reply_markup"] = string(kbJSON)
				}
			}
			return t.callAPIMultipart(ctx, "sendPhoto", fields, "photo", imageName, imageMime, imageBytes)
		}
		payload := map[string]any{
			"chat_id": chatID,
			"photo":   strings.TrimSpace(imageURL),
		}
		if trimmedCap != "" {
			payload["caption"] = capText
			if parseMode != "" {
				payload["parse_mode"] = parseMode
			}
		}
		if kb != nil {
			payload["reply_markup"] = kb
		}
		return t.callAPI(ctx, "sendPhoto", payload)
	}

	pm := "HTML"
	if strings.TrimSpace(caption) == "" {
		pm = ""
	}
	res, err := sendAttempt(caption, pm)
	if err != nil && pm != "" && isLegacyHTMLRejectedErr(err) {
		res, err = sendAttempt(StripHTMLToPlainText(caption), "")
	}
	if err != nil {
		return "", err
	}
	return extractTelegramMessageID(res), nil
}

func (t *TelegramClient) sendLegacyTextChunks(
	ctx context.Context,
	chatID string,
	segments []string,
	buttons [][]RichButton,
	allowExtended bool,
) (string, error) {
	var lastMsgID string
	for idx, seg := range segments {
		payload := map[string]any{
			"chat_id":                  chatID,
			"text":                     seg,
			"parse_mode":               "HTML",
			"disable_web_page_preview": true,
		}
		if idx == len(segments)-1 && len(buttons) > 0 {
			if kb := BuildInlineKeyboard(buttons, allowExtended); kb != nil {
				payload["reply_markup"] = kb
			}
		}
		res, err := t.callAPI(ctx, "sendMessage", payload)
		if err != nil && isLegacyHTMLRejectedErr(err) {
			// HTML 解析失败终极降级为纯文本
			plainPayload := map[string]any{
				"chat_id":                  chatID,
				"text":                     StripHTMLToPlainText(seg),
				"disable_web_page_preview": true,
			}
			if kb, ok := payload["reply_markup"]; ok {
				plainPayload["reply_markup"] = kb
			}
			res, err = t.callAPI(ctx, "sendMessage", plainPayload)
		}
		if err != nil {
			if idx > 0 {
				return lastMsgID, &PartialSendError{
					Channel:       t.name,
					SentSegments:  idx,
					TotalSegments: len(segments),
					LastMessageID: lastMsgID,
					NoReplay:      true,
					Err:           err,
				}
			}
			return "", err
		}
		if id := extractTelegramMessageID(res); id != "" {
			lastMsgID = id
		}
	}
	return lastMsgID, nil
}

// Edit 原地更新已有 Telegram 消息的正文卡片与 inline 按钮状态。
func (t *TelegramClient) Edit(ctx context.Context, msg domain.NotificationMessage) error {
	chatID, err := t.resolveChatID(msg.UserID)
	if err != nil {
		return err
	}
	msgID, err := strconv.ParseInt(strings.TrimSpace(msg.MessageID), 10, 64)
	if err != nil || msgID <= 0 {
		return errors.New("Edit 缺少有效的 message_id")
	}

	richButtons := ActionButtonsToRich(msg.Buttons)
	kb := BuildInlineKeyboard(richButtons, !t.IsRichCircuitOpen())

	// 若未提供正文、标题与 RichHTML，仅原地更新按钮状态
	if strings.TrimSpace(msg.Title) == "" && strings.TrimSpace(msg.Text) == "" && strings.TrimSpace(msg.RichHTML) == "" {
		payload := map[string]any{
			"chat_id":    chatID,
			"message_id": msgID,
		}
		if kb != nil {
			payload["reply_markup"] = kb
		} else {
			payload["reply_markup"] = map[string]any{"inline_keyboard": [][]any{}}
		}
		_, err := t.callAPI(ctx, "editMessageReplyMarkup", payload)
		return ignoreNotModifiedError(err)
	}

	allowExt := !t.IsRichCircuitOpen()
	prepared := BuildRichMessageContent(msg, false, richButtons, allowExt)
	richHTML := prepared.Content

	// 优先尝试 Bot API 10.1+ editMessageText(rich_message) 原地刷新 Rich 卡片，不兼容时自动降级传统 HTML
	if !msg.ForcePlain && (t.richEnabled || msg.ForceRich) && allowExt && strings.TrimSpace(richHTML) != "" {
		richPayload := map[string]any{
			"chat_id":      chatID,
			"message_id":   msgID,
			"rich_message": map[string]any{"html": richHTML},
		}
		if !strings.Contains(strings.ToLower(richHTML), "<tg-button-row") {
			if kb != nil {
				richPayload["reply_markup"] = kb
			} else {
				richPayload["reply_markup"] = map[string]any{"inline_keyboard": [][]any{}}
			}
		}
		_, rerr := t.callAPI(ctx, "editMessageText", richPayload)
		if rerr != nil && isExtendedButtonRejectedErr(rerr) {
			downgraded := DowngradeRichButtonsInHTML(richHTML, richButtons)
			richPayload["rich_message"] = map[string]any{"html": downgraded}
			if !strings.Contains(strings.ToLower(downgraded), "<tg-button-row") {
				if plainKB := BuildInlineKeyboard(richButtons, false); plainKB != nil {
					richPayload["reply_markup"] = plainKB
				} else {
					richPayload["reply_markup"] = map[string]any{"inline_keyboard": [][]any{}}
				}
			}
			_, rerr = t.callAPI(ctx, "editMessageText", richPayload)
		}
		if rerr == nil || ignoreNotModifiedError(rerr) == nil {
			return nil
		}
		if isRateLimitErr(rerr) {
			return rerr
		}
		if isRichUnsupportedErr(rerr) {
			t.tripRichCircuit()
		}
	}

	legacyHTML := DowngradeRichHTMLToLegacyHTML(prepared.FallbackHTML)
	if legacyHTML == "" {
		legacyHTML = "-"
	}
	payload := map[string]any{
		"chat_id":                  chatID,
		"message_id":               msgID,
		"text":                     legacyHTML,
		"parse_mode":               "HTML",
		"disable_web_page_preview": true,
	}
	if kb != nil {
		payload["reply_markup"] = kb
	} else {
		payload["reply_markup"] = map[string]any{"inline_keyboard": [][]any{}}
	}
	_, err = t.callAPI(ctx, "editMessageText", payload)
	if err != nil && isNoTextToEditErr(err) {
		// 原消息为带海报的 sendPhoto 媒体消息时，editMessageText 会报错，自动切换 editMessageCaption 原地更新图文并保留海报。
		// 必须按 Telegram UTF-16 码元上限（1024）且保持 HTML 标签闭合截断，避免含 Emoji 时超长或劈裂标签。
		captionHTML := formatSafeTelegramCaptionHTML(legacyHTML)
		captionPayload := map[string]any{
			"chat_id":      chatID,
			"message_id":   msgID,
			"caption":      captionHTML,
			"parse_mode":   "HTML",
			"reply_markup": payload["reply_markup"],
		}
		_, err = t.callAPI(ctx, "editMessageCaption", captionPayload)
		if err != nil && isExtendedButtonRejectedErr(err) {
			if plainKB := BuildInlineKeyboard(richButtons, false); plainKB != nil {
				captionPayload["reply_markup"] = plainKB
			} else {
				captionPayload["reply_markup"] = map[string]any{"inline_keyboard": [][]any{}}
			}
			_, err = t.callAPI(ctx, "editMessageCaption", captionPayload)
		}
		if err != nil && isLegacyHTMLRejectedErr(err) {
			delete(captionPayload, "parse_mode")
			captionPayload["caption"] = truncateUTF16Safe(StripHTMLToPlainText(legacyHTML), 1020)
			_, err = t.callAPI(ctx, "editMessageCaption", captionPayload)
		}
		return ignoreNotModifiedError(err)
	}
	if err != nil && isExtendedButtonRejectedErr(err) {
		if plainKB := BuildInlineKeyboard(richButtons, false); plainKB != nil {
			payload["reply_markup"] = plainKB
		} else {
			payload["reply_markup"] = map[string]any{"inline_keyboard": [][]any{}}
		}
		_, err = t.callAPI(ctx, "editMessageText", payload)
	}
	if err != nil && isLegacyHTMLRejectedErr(err) {
		delete(payload, "parse_mode")
		payload["text"] = StripHTMLToPlainText(legacyHTML)
		_, err = t.callAPI(ctx, "editMessageText", payload)
	}
	return ignoreNotModifiedError(err)
}

func formatSafeTelegramCaptionHTML(legacyHTML string) string {
	segs := SplitRichHTMLBalancedWithFirstLimit(legacyHTML, TelegramLegacyCaptionMaxChars, TelegramLegacyMaxChars)
	if len(segs) > 0 && strings.TrimSpace(segs[0]) != "" && telegramUTF16Len(segs[0]) <= 1024 {
		return segs[0]
	}
	return truncateUTF16Safe(StripHTMLToPlainText(legacyHTML), 1020)
}

func truncateUTF16Safe(s string, maxUnits int) string {
	if maxUnits <= 0 || s == "" {
		return ""
	}
	if telegramUTF16Len(s) <= maxUnits {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	units := 0
	for _, r := range s {
		step := 1
		if r > 0xFFFF {
			step = 2
		}
		if units+step > maxUnits {
			break
		}
		b.WriteRune(r)
		units += step
	}
	return b.String()
}

func isNoTextToEditErr(err error) bool {
	if err == nil {
		return false
	}
	var se *HTTPStatusError
	if errors.As(err, &se) {
		low := strings.ToLower(se.Body)
		return strings.Contains(low, "there is no text in the message to edit") ||
			strings.Contains(low, "message_not_text")
	}
	return false
}

func ignoreNotModifiedError(err error) error {
	if err == nil {
		return nil
	}
	var se *HTTPStatusError
	if errors.As(err, &se) && strings.Contains(strings.ToLower(se.Body), "message is not modified") {
		return nil
	}
	return err
}

// AnswerCallbackQuery 回复 inline 按钮点击事件，立即消除 Telegram 客户端转圈状态。
func (t *TelegramClient) AnswerCallbackQuery(ctx context.Context, callbackQueryID, text string, showAlert bool) error {
	payload := map[string]any{
		"callback_query_id": callbackQueryID,
	}
	if strings.TrimSpace(text) != "" {
		payload["text"] = strings.TrimSpace(text)
	}
	if showAlert {
		payload["show_alert"] = true
	}
	_, err := t.callAPI(ctx, "answerCallbackQuery", payload)
	return err
}

// HasWebhookSecret 返回当前 Telegram 客户端是否已配置非空 Webhook Secret。
func (t *TelegramClient) HasWebhookSecret() bool {
	return t != nil && t.webhookSecret != ""
}

// PollingEnabled 返回当前 Telegram 客户端是否应启用 getUpdates 长轮询。
func (t *TelegramClient) PollingEnabled() bool {
	return t != nil && t.botToken != "" && !t.disablePolling
}

// IsAdminUser 判断发送方用户是否具备 Telegram 管理员命令权限：
// - from 为空或 ID == 0 时严格 Fail-Closed 返回 false；
// - 显式配置了 TELEGRAM_ADMINS 时，仅管理员列表内用户返回 true；
// - 未配置管理员时，仅允许命中非负单聊 TELEGRAM_CHAT_ID 的拥有者返回 true（群聊负 ID 与 TELEGRAM_USERS 绝不回退放行）。
func (t *TelegramClient) IsAdminUser(from *TelegramUser) bool {
	if t == nil || from == nil || from.ID == 0 {
		return false
	}
	userStr := strconv.FormatInt(from.ID, 10)
	if len(t.adminUsers) > 0 {
		return t.adminUsers[userStr]
	}
	if len(t.allowedChats) == 0 || strings.HasPrefix(userStr, "-") {
		return false
	}
	return t.allowedChats[userStr]
}

// SetMyCommands 向 Telegram Bot API 注册机器人斜杠命令菜单。
func (t *TelegramClient) SetMyCommands(ctx context.Context, commands []TelegramBotCommand) error {
	if t == nil || t.botToken == "" {
		return errors.New("Telegram bot_token 未配置")
	}
	cleaned := make([]TelegramBotCommand, 0, len(commands))
	for _, cmd := range commands {
		c := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(cmd.Command)), "/")
		d := strings.TrimSpace(cmd.Description)
		if c == "" || d == "" {
			continue
		}
		cleaned = append(cleaned, TelegramBotCommand{Command: c, Description: d})
	}
	_, err := t.callAPI(ctx, "setMyCommands", map[string]any{
		"commands": cleaned,
	})
	return err
}

// DeleteWebhook 清除残留 Webhook 配置，避免长轮询 getUpdates 触发 409 Conflict。
func (t *TelegramClient) DeleteWebhook(ctx context.Context, dropPendingUpdates bool) error {
	if t == nil || t.botToken == "" {
		return errors.New("Telegram bot_token 未配置")
	}
	_, err := t.callAPI(ctx, "deleteWebhook", map[string]any{
		"drop_pending_updates": dropPendingUpdates,
	})
	return err
}

// VerifyWebhookSecret 使用常时间比较校验 Webhook 请求头 X-Telegram-Bot-Api-Secret-Token。
// 安全铁律：当 webhookSecret 未配置（为空）时一律返回 false，禁止无条件放行。
func (t *TelegramClient) VerifyWebhookSecret(gotSecret string) bool {
	if t == nil || t.webhookSecret == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(t.webhookSecret), []byte(strings.TrimSpace(gotSecret))) == 1
}

// HandleWebhookUpdate 校验 Secret 后解析并分发单条 Telegram Webhook Update JSON 载荷。
func (t *TelegramClient) HandleWebhookUpdate(ctx context.Context, rawBody []byte, secretHeader string, handler TelegramInteractionHandler) error {
	if !t.VerifyWebhookSecret(secretHeader) {
		return errors.New("Telegram Webhook Secret 校验失败")
	}
	return t.HandleVerifiedWebhookUpdate(ctx, rawBody, handler)
}

// HandleVerifiedWebhookUpdate 在调用方已完成外部鉴权（Webhook Secret 或 API_TOKEN）后，
// 解析并分发单条 Telegram Webhook Update JSON 载荷。
func (t *TelegramClient) HandleVerifiedWebhookUpdate(ctx context.Context, rawBody []byte, handler TelegramInteractionHandler) error {
	var upd TelegramUpdate
	if err := json.Unmarshal(rawBody, &upd); err != nil {
		return fmt.Errorf("解析 Telegram Update 失败: %w", err)
	}
	return t.DispatchUpdate(ctx, upd, handler)
}

// DispatchUpdate 分发单条 Update：自动识别磁力/ed2k 入库链接、删片确认与求片审批 inline 按钮回调并原地更新卡片。
func (t *TelegramClient) DispatchUpdate(ctx context.Context, upd TelegramUpdate, handler TelegramInteractionHandler) error {
	if upd.CallbackQuery != nil {
		return t.handleCallbackQuery(ctx, upd.CallbackQuery, handler)
	}
	if upd.Message != nil {
		return t.handleMessage(ctx, upd.Message, handler)
	}
	return nil
}

// isAuthorizedInteraction 强制校验入站消息/回调的 chat_id 与 from.id 是否命中白名单（未配置白名单时 fail-closed 拒绝）。
func (t *TelegramClient) isAuthorizedInteraction(chatID int64, chatType string, from *TelegramUser) bool {
	if t == nil {
		return false
	}
	if len(t.allowedChats) == 0 && len(t.allowedUsers) == 0 {
		return false
	}
	chatStr := ""
	if chatID != 0 {
		chatStr = strconv.FormatInt(chatID, 10)
	}
	userStr := ""
	if from != nil && from.ID != 0 {
		userStr = strconv.FormatInt(from.ID, 10)
	}
	if len(t.allowedUsers) > 0 {
		if userStr == "" || !t.allowedUsers[userStr] {
			return false
		}
		if len(t.allowedChats) > 0 && chatStr != "" {
			if !t.allowedChats[chatStr] && !t.allowedUsers[chatStr] {
				return false
			}
		}
		return true
	}
	// 仅配置了 chat_id 白名单（如 DefaultChatID）
	if chatStr == "" {
		return userStr != "" && t.allowedChats[userStr]
	}
	if !t.allowedChats[chatStr] {
		return false
	}
	// 私聊场景下 from.id 必须同属白名单，防止伪造 chat.id 绕过
	if strings.EqualFold(strings.TrimSpace(chatType), "private") && from != nil {
		if userStr == "" || !t.allowedChats[userStr] {
			return false
		}
	}
	return true
}

func (t *TelegramClient) handleMessage(ctx context.Context, msg *TelegramMessage, handler TelegramInteractionHandler) error {
	if msg == nil {
		return nil
	}
	if !t.isAuthorizedInteraction(msg.Chat.ID, msg.Chat.Type, msg.From) {
		if t.logger != nil {
			var fromID int64
			if msg.From != nil {
				fromID = msg.From.ID
			}
			t.logger.WarnContext(ctx, "拒绝未授权 Telegram 入站消息",
				"chat_id", msg.Chat.ID,
				"from_id", fromID,
				"reason", "unauthorized_sender",
			)
		}
		return ErrUnauthorizedTelegramSender
	}
	content := strings.TrimSpace(msg.Text)
	if content == "" {
		content = strings.TrimSpace(msg.Caption)
	}
	if links := ExtractIngestLinks(content); len(links) > 0 && handler.OnIngestLink != nil {
		ev := IngestEvent{
			ChatID:    strconv.FormatInt(msg.Chat.ID, 10),
			MessageID: strconv.FormatInt(msg.MessageID, 10),
			Text:      content,
			Links:     links,
		}
		if msg.From != nil {
			ev.UserID = strconv.FormatInt(msg.From.ID, 10)
			ev.Username = msg.From.Username
		}
		return handler.OnIngestLink(ctx, ev)
	}
	if handler.OnTextMessage != nil {
		return handler.OnTextMessage(ctx, msg)
	}
	return nil
}

func (t *TelegramClient) handleCallbackQuery(ctx context.Context, cb *TelegramCallbackQuery, handler TelegramInteractionHandler) error {
	if cb == nil {
		return nil
	}
	var (
		rawChatID int64
		chatType  string
	)
	chatID := ""
	msgID := ""
	if cb.Message != nil {
		rawChatID = cb.Message.Chat.ID
		chatType = cb.Message.Chat.Type
		chatID = strconv.FormatInt(cb.Message.Chat.ID, 10)
		msgID = strconv.FormatInt(cb.Message.MessageID, 10)
	}
	fromCopy := cb.From
	if !t.isAuthorizedInteraction(rawChatID, chatType, &fromCopy) {
		if t.logger != nil {
			t.logger.WarnContext(ctx, "拒绝未授权 Telegram 回调请求",
				"chat_id", rawChatID,
				"from_id", cb.From.ID,
				"reason", "unauthorized_sender",
			)
		}
		return ErrUnauthorizedTelegramSender
	}
	userID := strconv.FormatInt(cb.From.ID, 10)
	data := strings.TrimSpace(cb.Data)

	var (
		cbResp *CallbackResponse
		err    error
	)

	switch {
	case (strings.HasPrefix(data, "req:approve:") || strings.HasPrefix(data, "req:reject:")) && handler.OnRequestApproval != nil:
		approved := strings.HasPrefix(data, "req:approve:")
		reqID := strings.TrimPrefix(strings.TrimPrefix(data, "req:approve:"), "req:reject:")
		cbResp, err = handler.OnRequestApproval(ctx, RequestApprovalEvent{
			ChatID:    chatID,
			UserID:    userID,
			Username:  cb.From.Username,
			MessageID: msgID,
			RequestID: reqID,
			Approved:  approved,
		})
	default:
		if handler.OnCallback != nil {
			cbResp, err = handler.OnCallback(ctx, cb)
		}
	}

	toast := ""
	showAlert := false
	if cbResp != nil {
		toast = cbResp.ToastText
		showAlert = cbResp.ShowAlert
	}
	_ = t.AnswerCallbackQuery(ctx, cb.ID, toast, showAlert)
	if err != nil {
		return err
	}

	// 根据回调指令自动原地 Edit 更新卡片与按钮状态
	if cbResp != nil && cbResp.UpdateCard && chatID != "" && msgID != "" {
		return t.Edit(ctx, domain.NotificationMessage{
			Channel:   t.name,
			UserID:    chatID,
			MessageID: msgID,
			Title:     cbResp.UpdatedTitle,
			Text:      cbResp.UpdatedText,
			RichHTML:  cbResp.UpdatedRichHTML,
			Buttons:   cbResp.Buttons,
		})
	}
	return nil
}

// PollOnce 拉取一批最新 Update（返回下一次应传入的 nextOffset）。
func (t *TelegramClient) PollOnce(ctx context.Context, offset int64, handler TelegramInteractionHandler) (int64, error) {
	payload := map[string]any{
		"offset":          offset,
		"timeout":         t.pollTimeout,
		"allowed_updates": []string{"message", "callback_query"},
	}
	raw, err := t.callAPIWithClient(ctx, t.pollClient, "getUpdates", payload)
	if err != nil {
		return offset, err
	}
	var updates []TelegramUpdate
	if err := json.Unmarshal(raw, &updates); err != nil {
		return offset, fmt.Errorf("解析 getUpdates 列表失败: %w", err)
	}
	nextOffset := offset
	for _, upd := range updates {
		if upd.UpdateID >= nextOffset {
			nextOffset = upd.UpdateID + 1
		}
		if derr := t.DispatchUpdate(ctx, upd, handler); derr != nil && !errors.Is(derr, ErrUnauthorizedTelegramSender) && t.logger != nil {
			t.logger.WarnContext(ctx, "处理 Telegram 入站更新失败", "update_id", upd.UpdateID, "error", derr.Error())
		}
	}
	return nextOffset, nil
}

// StartPolling 启动长轮询循环，直至 ctx 被取消（带指数退避与 429 Retry-After 保护）。
func (t *TelegramClient) StartPolling(ctx context.Context, handler TelegramInteractionHandler) error {
	var offset int64
	backoff := 2 * time.Second
	const maxBackoff = 30 * time.Second
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		next, err := t.PollOnce(ctx, offset, handler)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			wait := backoff
			var se *HTTPStatusError
			if errors.As(err, &se) && se.RetryAfter > wait {
				wait = se.RetryAfter
			}
			if t.logger != nil {
				t.logger.WarnContext(ctx, "Telegram 长轮询 getUpdates 异常，稍后重试",
					"channel", t.name,
					"retry_in", wait.String(),
					"error", err.Error(),
				)
			}
			if serr := sleepWithContext(ctx, wait); serr != nil {
				return serr
			}
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
			continue
		}
		backoff = 2 * time.Second
		offset = next
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
