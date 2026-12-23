package api

import (
	"context"
	"errors"
	"fmt"
	"html"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/metadata"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/internal/scheduler"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	tgSubscribePageSize   = 5
	tgSubFilterTTL        = 24 * time.Hour
	tgSubFilterMaxEntries = 256
	tgTMDBEnrichTimeout   = 4 * time.Second
)

// reTelegramExplicitSeason 仅匹配明确的季号表达（第N季 / S02 / Season 2），
// 防止将《沙丘2》《哪吒2》等片名末尾数字误判为季号或剧集类型。
var reTelegramExplicitSeason = regexp.MustCompile(`(?i)(?:第\s*[0-9一二三四五六七八九十百零两]+\s*季|(?:^|[^A-Za-z0-9])S\d{1,2}(?:E\d{1,3})?(?:$|[^A-Za-z0-9])|(?:^|[^A-Za-z0-9])Season\s*\d{1,2}(?:$|[^A-Za-z0-9]))`)

// DefaultTelegramCommands 返回需通过 Bot API setMyCommands 注册的内置斜杠命令菜单。
func DefaultTelegramCommands() []notify.TelegramBotCommand {
	return []notify.TelegramBotCommand{
		{Command: "subscribes", Description: "查看与管理当前订阅列表"},
		{Command: "downloading", Description: "查看正在下载的任务与速率"},
		{Command: "sites", Description: "查看站点启用状态与概览"},
		{Command: "cookiecloud", Description: "触发 CookieCloud 站点同步"},
		{Command: "mediaserver_sync", Description: "触发媒体服务器数据同步"},
		{Command: "transfer", Description: "触发下载文件立即整理"},
		{Command: "clear_cache", Description: "清理系统运行缓存"},
		{Command: "version", Description: "查看版本与运行状态"},
		{Command: "help", Description: "查看交互命令帮助"},
	}
}

// TelegramBotDeps 汇总 Telegram Bot 双向交互与命令管理所需的运行时依赖。
type TelegramBotDeps struct {
	ClientProvider       func() *notify.TelegramClient
	DB                   *db.DB
	Config               *config.Manager
	Logs                 *logging.Manager
	Cache                *cache.ShardedLRU
	Bus                  domain.EventPublisher
	PluginMgr            *pluginhost.Manager
	Downloader           *downloader.MultiManager
	MediaServer          *mediaserver.Manager
	Metadata             *metadata.Aggregator
	Recognizer           domain.MediaRecognizer
	MediaChain           *chain.MediaChain
	SubscribeRepo        *chain.DBSubscribeRepository
	SubscribeChain       *chain.SubscribeChain
	SiteChain            *chain.SiteChain
	Scheduler            *scheduler.Scheduler
	TriggerMediaSync     func()
	RetryTransferHistory func(ctx context.Context, historyID int64) (string, error)
	OnClearCache         func() int
	Superuser            string
}

type tgSubFilterEntry struct {
	keyword   string
	expiresAt time.Time
}

type tgBotRuntime struct {
	deps         TelegramBotDeps
	subFilterMu  sync.Mutex
	subFilters   map[string]tgSubFilterEntry
	subFilterRev map[string]string
	subFilterSeq uint64
	nowFn        func() time.Time
}

// NewTelegramBotHandler 构建完整的 Telegram Bot 双向交互分发器：
// - 支持内置斜杠命令（/subscribes /downloading /sites /cookiecloud /mediaserver_sync /transfer /clear_cache /version /help /start）
// - 支持自然文字直接搜片并展示内联一键订阅按钮
// - 支持订阅翻页/暂停/恢复/搜索/删除与下载任务暂停/恢复内联回调
// - 完整保留磁力/ed2k 入库链接、求片审批与插件事件回调
func NewTelegramBotHandler(deps TelegramBotDeps) *notify.TelegramInteractionHandler {
	rt := &tgBotRuntime{deps: deps}
	return &notify.TelegramInteractionHandler{
		OnIngestLink:      rt.handleIngestLink,
		OnRequestApproval: rt.handleRequestApproval,
		OnTextMessage:     rt.handleTextMessage,
		OnCallback:        rt.handleCallback,
	}
}

func (rt *tgBotRuntime) client() *notify.TelegramClient {
	if rt.deps.ClientProvider != nil {
		return rt.deps.ClientProvider()
	}
	return nil
}

func (rt *tgBotRuntime) isAdmin(from *notify.TelegramUser) bool {
	cli := rt.client()
	if cli == nil || from == nil {
		return false
	}
	return cli.IsAdminUser(from)
}

func (rt *tgBotRuntime) isAdminUserID(userID, username string) bool {
	id, err := strconv.ParseInt(strings.TrimSpace(userID), 10, 64)
	if err != nil || id == 0 {
		return false
	}
	return rt.isAdmin(&notify.TelegramUser{ID: id, Username: username})
}

func (rt *tgBotRuntime) now() time.Time {
	if rt.nowFn != nil {
		return rt.nowFn()
	}
	return time.Now()
}

// storeSubFilterKey 为订阅筛选关键词分配 <= 10 字节的短键，避免 Telegram callback_data 超出 64 字节上限，
// 并带 TTL 与容量上限淘汰防止内存泄漏。
func (rt *tgBotRuntime) storeSubFilterKey(keyword string) string {
	kw := strings.TrimSpace(keyword)
	if kw == "" {
		return ""
	}
	now := rt.now()
	rt.subFilterMu.Lock()
	defer rt.subFilterMu.Unlock()
	if rt.subFilters == nil {
		rt.subFilters = make(map[string]tgSubFilterEntry)
		rt.subFilterRev = make(map[string]string)
	}
	for k, ent := range rt.subFilters {
		if now.After(ent.expiresAt) {
			delete(rt.subFilters, k)
			if rt.subFilterRev[ent.keyword] == k {
				delete(rt.subFilterRev, ent.keyword)
			}
		}
	}
	if existingKey, ok := rt.subFilterRev[kw]; ok {
		if ent, exists := rt.subFilters[existingKey]; exists {
			ent.expiresAt = now.Add(tgSubFilterTTL)
			rt.subFilters[existingKey] = ent
			return existingKey
		}
		delete(rt.subFilterRev, kw)
	}
	for len(rt.subFilters) >= tgSubFilterMaxEntries {
		var oldestKey string
		var oldestExp time.Time
		for k, ent := range rt.subFilters {
			if oldestKey == "" || ent.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = ent.expiresAt
			}
		}
		if oldestKey == "" {
			break
		}
		evicted := rt.subFilters[oldestKey]
		delete(rt.subFilters, oldestKey)
		if rt.subFilterRev[evicted.keyword] == oldestKey {
			delete(rt.subFilterRev, evicted.keyword)
		}
	}
	rt.subFilterSeq++
	key := "f" + strconv.FormatUint(rt.subFilterSeq, 36)
	rt.subFilters[key] = tgSubFilterEntry{
		keyword:   kw,
		expiresAt: now.Add(tgSubFilterTTL),
	}
	rt.subFilterRev[kw] = key
	return key
}

func (rt *tgBotRuntime) lookupSubFilterKey(key string) string {
	k := strings.TrimSpace(key)
	if k == "" {
		return ""
	}
	now := rt.now()
	rt.subFilterMu.Lock()
	defer rt.subFilterMu.Unlock()
	ent, ok := rt.subFilters[k]
	if !ok {
		return ""
	}
	if now.After(ent.expiresAt) {
		delete(rt.subFilters, k)
		if rt.subFilterRev[ent.keyword] == k {
			delete(rt.subFilterRev, ent.keyword)
		}
		return ""
	}
	return ent.keyword
}

func tgSubPageCallback(page int, kwKey string) string {
	p := maxInt(page, 1)
	if kwKey != "" {
		return fmt.Sprintf("tg_sub:page:%d:%s", p, kwKey)
	}
	return fmt.Sprintf("tg_sub:page:%d", p)
}

func tgSubDetailCallback(subID int64, page int, kwKey string) string {
	p := maxInt(page, 1)
	if kwKey != "" {
		return fmt.Sprintf("tg_sub:detail:%d:%d:%s", subID, p, kwKey)
	}
	return fmt.Sprintf("tg_sub:detail:%d:%d", subID, p)
}

func tgSubToggleDetailCallback(subID int64, page int, kwKey string) string {
	p := maxInt(page, 1)
	if kwKey != "" {
		return fmt.Sprintf("tg_sub:toggle:%d:%d:d:%s", subID, p, kwKey)
	}
	return fmt.Sprintf("tg_sub:toggle:%d:%d:d", subID, p)
}

func tgSubDeleteCallback(subID int64, page int, kwKey string) string {
	p := maxInt(page, 1)
	if kwKey != "" {
		return fmt.Sprintf("tg_sub:del:%d:%d:%s", subID, p, kwKey)
	}
	return fmt.Sprintf("tg_sub:del:%d:%d", subID, p)
}

type tgBotView struct {
	Title    string
	Text     string
	RichHTML string
	Buttons  [][]domain.ActionButton
}

func (v tgBotView) toCallbackResponse(toast string) *notify.CallbackResponse {
	return &notify.CallbackResponse{
		ToastText:       toast,
		UpdateCard:      true,
		UpdatedTitle:    v.Title,
		UpdatedText:     v.Text,
		UpdatedRichHTML: v.RichHTML,
		Buttons:         v.Buttons,
	}
}

// buildSimpleRichCard 生成与旧版 Neo 一致的紧凑型 Telegram Rich HTML 卡片（<table bordered striped compact> 双栏键-值表 + 轻段落 + 页脚）。
func buildSimpleRichCard(title string, kvRows [][2]string, paragraphs []string, footer string) string {
	var b strings.Builder
	if t := strings.TrimSpace(title); t != "" {
		b.WriteString("<p><b>")
		b.WriteString(html.EscapeString(t))
		b.WriteString("</b></p>\n")
	}
	if len(kvRows) > 0 {
		b.WriteString(renderCompactKVTable(kvRows))
		b.WriteByte('\n')
	}
	if len(kvRows) > 0 && len(paragraphs) > 0 {
		b.WriteString("<hr/>\n")
	}
	for _, p := range paragraphs {
		if strings.TrimSpace(p) == "" {
			continue
		}
		b.WriteString("<p>")
		b.WriteString(p)
		b.WriteString("</p>\n")
	}
	if f := strings.TrimSpace(footer); f != "" {
		b.WriteString("<footer><sub>")
		b.WriteString(html.EscapeString(f))
		b.WriteString("</sub></footer>")
	}
	return strings.TrimSpace(b.String())
}

// renderCompactKVTable 按旧版 Neo 紧凑表规范渲染键值对：
// 当键值对 >= 4 且短值 >= 2 时自动成对排布为 4 列 <table bordered striped compact>，宽项自动 colspan="3" 跨列。
func renderCompactKVTable(rows [][2]string) string {
	var shortRows, wideRows [][2]string
	for _, r := range rows {
		plainVal := stripSimpleHTMLTags(r[1])
		if len([]rune(r[0])) <= 6 && len([]rune(plainVal)) <= 16 {
			shortRows = append(shortRows, r)
		} else {
			wideRows = append(wideRows, r)
		}
	}
	var sb strings.Builder
	if len(rows) >= 4 && len(shortRows) >= 2 {
		sb.WriteString("<table bordered striped compact>\n")
		pairEnd := (len(shortRows) / 2) * 2
		for i := 0; i < pairEnd; i += 2 {
			r1, r2 := shortRows[i], shortRows[i+1]
			sb.WriteString("<tr><td>")
			sb.WriteString(html.EscapeString(r1[0]))
			sb.WriteString("</td><td>")
			sb.WriteString(r1[1])
			sb.WriteString("</td><td>")
			sb.WriteString(html.EscapeString(r2[0]))
			sb.WriteString("</td><td>")
			sb.WriteString(r2[1])
			sb.WriteString("</td></tr>\n")
		}
		for _, w := range wideRows {
			sb.WriteString(`<tr><td>`)
			sb.WriteString(html.EscapeString(w[0]))
			sb.WriteString(`</td><td colspan="3">`)
			sb.WriteString(w[1])
			sb.WriteString("</td></tr>\n")
		}
		if pairEnd < len(shortRows) {
			rem := shortRows[len(shortRows)-1]
			sb.WriteString(`<tr><td>`)
			sb.WriteString(html.EscapeString(rem[0]))
			sb.WriteString(`</td><td colspan="3">`)
			sb.WriteString(rem[1])
			sb.WriteString("</td></tr>\n")
		}
		sb.WriteString("</table>")
		return sb.String()
	}
	sb.WriteString("<table bordered striped compact>\n")
	for _, r := range rows {
		sb.WriteString("<tr><td>")
		sb.WriteString(html.EscapeString(r[0]))
		sb.WriteString("</td><td>")
		sb.WriteString(r[1])
		sb.WriteString("</td></tr>\n")
	}
	sb.WriteString("</table>")
	return sb.String()
}

func stripSimpleHTMLTags(s string) string {
	var b strings.Builder
	inTag := false
	for _, r := range s {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
		case !inTag:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(html.UnescapeString(b.String()))
}

func (rt *tgBotRuntime) reply(ctx context.Context, chatID, title, text string, buttons [][]domain.ActionButton) error {
	return rt.replyView(ctx, chatID, tgBotView{
		Title:    title,
		Text:     text,
		RichHTML: buildSimpleRichCard(title, nil, []string{strings.ReplaceAll(html.EscapeString(text), "\n", "<br/>")}, ""),
		Buttons:  buttons,
	})
}

func (rt *tgBotRuntime) replyView(ctx context.Context, chatID string, view tgBotView) error {
	cli := rt.client()
	if cli == nil {
		return nil
	}
	_, err := cli.Send(ctx, domain.NotificationMessage{
		Channel:  cli.Name(),
		UserID:   chatID,
		Title:    view.Title,
		Text:     view.Text,
		RichHTML: view.RichHTML,
		Buttons:  view.Buttons,
	})
	return err
}

func (rt *tgBotRuntime) handleIngestLink(ctx context.Context, ev notify.IngestEvent) error {
	if rt.deps.Logs != nil {
		rt.deps.Logs.Logger(domain.ScopeNotification).InfoContext(ctx, "收到 Telegram 入库链接指令", "link_count", len(ev.Links))
	}
	if rt.deps.Bus != nil {
		rt.deps.Bus.Publish(ctx, domain.EventMessageAction, map[string]any{"source": "telegram_ingest", "count": len(ev.Links)})
	}
	if ev.ChatID != "" && rt.client() != nil {
		_ = rt.reply(ctx, ev.ChatID, "🔗 入库链接已接收", fmt.Sprintf("识别到 %d 条链接。\n已广播入库链接事件，等待关联处理器接管。", len(ev.Links)), nil)
	}
	return nil
}

func (rt *tgBotRuntime) handleRequestApproval(ctx context.Context, ev notify.RequestApprovalEvent) (*notify.CallbackResponse, error) {
	if !rt.isAdminUserID(ev.UserID, ev.Username) {
		return &notify.CallbackResponse{ToastText: "仅管理员可执行求片审批操作", ShowAlert: true}, nil
	}
	action := "reject"
	if ev.Approved {
		action = "approve"
	}
	payload := map[string]any{
		"channel":       "telegram",
		"callback_data": fmt.Sprintf("req_approve:%s:%s", ev.RequestID, action),
		"request_id":    ev.RequestID,
		"action":        action,
		"chat_id":       ev.ChatID,
		"message_id":    ev.MessageID,
		"userid":        ev.UserID,
		"username":      ev.Username,
	}
	if rt.deps.Bus != nil {
		rt.deps.Bus.Publish(ctx, domain.EventMessageAction, payload)
	}
	if rt.deps.PluginMgr != nil {
		rt.deps.PluginMgr.DispatchEvent(ctx, pluginsdk.PluginEvent{
			Type:    string(domain.EventMessageAction),
			Source:  "telegram",
			Payload: payload,
		})
	}
	return &notify.CallbackResponse{
		ToastText:    "已提交审批动作: " + action,
		UpdateCard:   true,
		UpdatedTitle: "求片审批已处理",
		UpdatedText:  fmt.Sprintf("求片审批单 %s 已由 %s 处理（动作：%s）", ev.RequestID, ev.Username, action),
	}, nil
}

// parseTelegramNaturalAction 解析 Telegram 自然语言消息中的动作前缀（订阅/洗版/搜索/下载）。
func parseTelegramNaturalAction(raw string) (action string, query string, bestVersion bool) {
	action, query, bestVersion, _ = parseTelegramNaturalActionWithSep(raw)
	return action, query, bestVersion
}

func parseTelegramNaturalActionWithSep(raw string) (action string, query string, bestVersion bool, hadSep bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", false, false
	}
	prefixes := []string{"订阅", "洗版", "搜索", "下载"}
	for _, p := range prefixes {
		if !strings.HasPrefix(trimmed, p) {
			continue
		}
		rest := trimmed[len(p):]
		if rest == "" {
			return p, "", p == "洗版", true
		}
		r0, _ := utf8.DecodeRuneInString(rest)
		if unicode.IsSpace(r0) || r0 == ':' || r0 == '：' {
			hadSep = true
		}
		cleaned := strings.TrimSpace(rest)
		if strings.HasPrefix(cleaned, "：") {
			cleaned = strings.TrimSpace(strings.TrimPrefix(cleaned, "："))
		} else if strings.HasPrefix(cleaned, ":") {
			cleaned = strings.TrimSpace(strings.TrimPrefix(cleaned, ":"))
		}
		return p, cleaned, p == "洗版", hadSep
	}
	return "", trimmed, false, false
}

// parseTelegramCommand 解析 /cmd@botname arg1 arg2 格式命令。
func parseTelegramCommand(text string) (cmd string, args string, isCmd bool) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "/") {
		return "", "", false
	}
	head := trimmed
	if idx := strings.IndexAny(trimmed, " \t\r\n"); idx >= 0 {
		head = trimmed[:idx]
		args = strings.TrimSpace(trimmed[idx+1:])
	}
	head = strings.TrimPrefix(head, "/")
	if at := strings.IndexByte(head, '@'); at >= 0 {
		head = head[:at]
	}
	cmd = strings.ToLower(strings.TrimSpace(head))
	if cmd == "" {
		return "", "", false
	}
	return cmd, args, true
}

func (rt *tgBotRuntime) handleTextMessage(ctx context.Context, msg *notify.TelegramMessage) error {
	if msg == nil {
		return nil
	}
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		text = strings.TrimSpace(msg.Caption)
	}
	if text == "" {
		return nil
	}
	chatID := strconv.FormatInt(msg.Chat.ID, 10)
	if rt.deps.Logs != nil {
		var fromID int64
		if msg.From != nil {
			fromID = msg.From.ID
		}
		rt.deps.Logs.Logger(domain.ScopeNotification).InfoContext(ctx, "收到 Telegram 交互消息",
			"chat_id", chatID,
			"from_id", fromID,
			"is_command", strings.HasPrefix(text, "/"),
		)
	}

	if cmd, args, isCmd := parseTelegramCommand(text); isCmd {
		switch cmd {
		case "start", "help":
			return rt.replyView(ctx, chatID, rt.buildHelpView())
		case "version":
			return rt.replyView(ctx, chatID, rt.buildVersionView(ctx))
		case "subscribes", "subscribe", "subs":
			return rt.replyView(ctx, chatID, rt.buildSubscribesView(ctx, 1, args, rt.isAdmin(msg.From)))
		case "downloading", "download", "dl":
			return rt.replyView(ctx, chatID, rt.buildDownloadingView(ctx))
		case "sites", "site":
			return rt.replyView(ctx, chatID, rt.buildSitesView(ctx))
		case "cookiecloud":
			if !rt.isAdmin(msg.From) {
				return rt.reply(ctx, chatID, "🔒 权限不足", "仅管理员可执行 CookieCloud 同步命令。", nil)
			}
			return rt.replyView(ctx, chatID, rt.triggerSchedulerJob(ctx, scheduler.JobCookieCloud, "CookieCloud 站点同步"))
		case "mediaserver_sync":
			if !rt.isAdmin(msg.From) {
				return rt.reply(ctx, chatID, "🔒 权限不足", "仅管理员可执行媒体服务器同步命令。", nil)
			}
			return rt.replyView(ctx, chatID, rt.triggerMediaServerSync(ctx))
		case "transfer":
			if !rt.isAdmin(msg.From) {
				return rt.reply(ctx, chatID, "🔒 权限不足", "仅管理员可执行下载文件整理命令。", nil)
			}
			return rt.replyView(ctx, chatID, rt.triggerSchedulerJob(ctx, scheduler.JobTransfer, "下载文件整理"))
		case "clear_cache":
			if !rt.isAdmin(msg.From) {
				return rt.reply(ctx, chatID, "🔒 权限不足", "仅管理员可执行清理缓存命令。", nil)
			}
			removed := rt.performClearCache()
			plain := fmt.Sprintf("已清理 %d 条运行内存缓存、识别缓存与订阅日历缓存。", removed)
			rich := buildSimpleRichCard(
				"缓存清理完成",
				[][2]string{
					{"清理条目", fmt.Sprintf("<code>%d</code> 条", removed)},
					{"清理范围", "内存缓存 · 识别缓存 · 订阅日历"},
				},
				nil,
				"",
			)
			return rt.replyView(ctx, chatID, tgBotView{
				Title:    "缓存清理完成",
				Text:     plain,
				RichHTML: rich,
				Buttons:  nil,
			})
		default:
			plain := fmt.Sprintf("未识别的命令 /%s，可点击下方按钮或发送 /help 查看可用指令。", cmd)
			rich := buildSimpleRichCard(
				"未知命令",
				nil,
				[]string{fmt.Sprintf("未识别的命令 <code>/%s</code>，请从命令菜单选择或查看帮助。", html.EscapeString(cmd))},
				"",
			)
			return rt.replyView(ctx, chatID, tgBotView{
				Title:    "未知命令",
				Text:     plain,
				RichHTML: rich,
				Buttons: [][]domain.ActionButton{
					{{Text: "查看帮助", CallbackData: "tg_nav:help"}},
				},
			})
		}
	}

	// 非斜杠自然文字：先解析自然语言动作前缀，再执行影视搜索并提供一键订阅内联按钮
	action, query, bestVersion, hadSep := parseTelegramNaturalActionWithSep(text)
	if action != "" && query == "" {
		if action == "订阅" {
			return rt.replyView(ctx, chatID, rt.buildSubscribesView(ctx, 1, "", rt.isAdmin(msg.From)))
		}
		return rt.reply(ctx, chatID, "🔍 影视搜索", "请附带片名，如：订阅 沙丘2 或 洗版 庆余年 第2季", nil)
	}
	searchQuery := query
	if searchQuery == "" {
		searchQuery = text
	}
	rawFallback := ""
	if action != "" && !hadSep && searchQuery != text {
		rawFallback = text
	}
	return rt.handleSearchTextWithOptions(ctx, chatID, searchQuery, tgSearchOptions{
		bestVersion: bestVersion,
		rawFallback: rawFallback,
	})
}

func (rt *tgBotRuntime) handleCallback(ctx context.Context, cb *notify.TelegramCallbackQuery) (*notify.CallbackResponse, error) {
	if cb == nil {
		return nil, nil
	}
	data := strings.TrimSpace(cb.Data)
	fromCopy := cb.From

	// 2. 快捷导航按钮
	if strings.HasPrefix(data, "tg_nav:") {
		target := strings.TrimPrefix(data, "tg_nav:")
		switch target {
		case "help":
			return rt.buildHelpView().toCallbackResponse("已打开帮助"), nil
		case "sub":
			return rt.buildSubscribesView(ctx, 1, "", rt.isAdmin(&fromCopy)).toCallbackResponse("已刷新订阅列表"), nil
		case "dl":
			return rt.buildDownloadingView(ctx).toCallbackResponse("已刷新下载队列"), nil
		case "sites":
			return rt.buildSitesView(ctx).toCallbackResponse("已刷新站点概览"), nil
		case "ver":
			return rt.buildVersionView(ctx).toCallbackResponse("已刷新系统状态"), nil
		}
	}

	// 3. 订阅分页与内联控制
	if strings.HasPrefix(data, "tg_sub:") {
		return rt.handleSubscribeCallback(ctx, data, &fromCopy)
	}

	// 4. 下载任务实时控制
	if strings.HasPrefix(data, "tg_dl:") {
		return rt.handleDownloadCallback(ctx, data, &fromCopy)
	}

	// 5. 搜片结果一键订阅
	if strings.HasPrefix(data, "tg_add:") {
		return rt.handleQuickSubscribeCallback(ctx, data, &fromCopy)
	}

	// 6. 整理失败通知一键重试
	if strings.HasPrefix(data, "tg_retry:") {
		return rt.handleTransferRetryCallback(ctx, cb, data, &fromCopy)
	}

	// 7. 其余回调透传给 EventBus / PluginHost（完整兼容 [PLUGIN]<PluginID>|<ActionText> 插件按钮协议）
	actionText := data
	pluginID := ""
	if strings.HasPrefix(data, "[PLUGIN]") {
		rest := strings.TrimPrefix(data, "[PLUGIN]")
		if sep := strings.IndexByte(rest, '|'); sep > 0 {
			pluginID = strings.TrimSpace(rest[:sep])
			actionText = strings.TrimSpace(rest[sep+1:])
		}
	}
	sourceName := "telegram"
	if cli := rt.client(); cli != nil && strings.TrimSpace(cli.Name()) != "" {
		sourceName = strings.TrimSpace(cli.Name())
	}
	payload := map[string]any{
		"channel":       "telegram",
		"source":        sourceName,
		"callback_id":   cb.ID,
		"callback_data": data,
		"text":          actionText,
		"userid":        strconv.FormatInt(cb.From.ID, 10),
		"username":      cb.From.Username,
	}
	if pluginID != "" {
		payload["plugin_id"] = pluginID
	}
	if cb.Message != nil {
		msgIDStr := strconv.FormatInt(cb.Message.MessageID, 10)
		chatIDStr := strconv.FormatInt(cb.Message.Chat.ID, 10)
		payload["message_id"] = msgIDStr
		payload["original_message_id"] = msgIDStr
		payload["chat_id"] = chatIDStr
		payload["original_chat_id"] = chatIDStr
	}
	if rt.deps.Bus != nil {
		// PluginMgr.BindEventBus 已订阅 L1 EventBus 并异步扇出至目标插件，避免 Bus + DispatchEvent 双重投递
		rt.deps.Bus.Publish(ctx, domain.EventMessageAction, payload)
	} else if rt.deps.PluginMgr != nil {
		rt.deps.PluginMgr.DispatchEvent(ctx, pluginsdk.PluginEvent{
			Type:    string(domain.EventMessageAction),
			Source:  sourceName,
			Payload: payload,
		})
	}
	if pluginID != "" {
		return &notify.CallbackResponse{ToastText: "正在处理操作…"}, nil
	}
	return &notify.CallbackResponse{ToastText: "指令已接收"}, nil
}

func (rt *tgBotRuntime) buildHelpView() tgBotView {
	lines := []string{
		"可用斜杠命令：",
		"• /subscribes [关键词] — 查看与管理订阅（暂停/恢复/搜索）",
		"• /downloading — 查看正在下载的任务与实时速率",
		"• /sites — 查看站点启用状态概览",
		"• /cookiecloud — 立即触发 CookieCloud 同步（管理员）",
		"• /mediaserver_sync — 触发媒体服务器数据同步（管理员）",
		"• /transfer — 触发下载文件立即整理（管理员）",
		"• /clear_cache — 清理系统运行缓存（管理员）",
		"• /version — 查看当前版本与系统运行概览",
		"",
		"快捷交互：",
		"• 直接发送片名，或发送 订阅/洗版 片名 [年份/第N季] 一键搜片订阅",
		"• 直接发送磁力 / ed2k 链接将自动提交入库",
	}
	var rich strings.Builder
	rich.WriteString("<p><b>MoviePilot-Neo-Go</b> · 交互指南</p>\n")
	rich.WriteString("<table bordered striped compact>\n")
	rich.WriteString("<tr><td><code>/subscribes</code></td><td>查看与管理当前订阅（支持关键词）</td></tr>\n")
	rich.WriteString("<tr><td><code>/downloading</code></td><td>查看下载任务、速率与批量启停</td></tr>\n")
	rich.WriteString("<tr><td><code>/sites</code></td><td>查看已启用站点状态</td></tr>\n")
	rich.WriteString("<tr><td><code>/version</code></td><td>查看版本、运行环境与模块概览</td></tr>\n")
	rich.WriteString("<tr><td><code>/cookiecloud</code></td><td>触发 CookieCloud 同步（管理员）</td></tr>\n")
	rich.WriteString("<tr><td><code>/mediaserver_sync</code></td><td>触发媒体库快照同步（管理员）</td></tr>\n")
	rich.WriteString("<tr><td><code>/transfer</code></td><td>触发下载文件立即整理（管理员）</td></tr>\n")
	rich.WriteString("<tr><td><code>/clear_cache</code></td><td>清理内存与识别缓存（管理员）</td></tr>\n")
	rich.WriteString("</table>\n<hr/>\n")
	rich.WriteString("<p><b>快捷交互</b><br/>直接发送片名，或发送 <code>订阅/洗版 片名 [年份/第N季]</code> 一键搜片订阅；发送磁力 / ed2k 链接自动入库。</p>")
	btns := [][]domain.ActionButton{
		{
			{Text: "订阅列表", CallbackData: "tg_nav:sub"},
			{Text: "正在下载", CallbackData: "tg_nav:dl"},
		},
		{
			{Text: "站点状态", CallbackData: "tg_nav:sites"},
			{Text: "系统状态", CallbackData: "tg_nav:ver"},
		},
	}
	return tgBotView{
		Title:    "MoviePilot-Neo-Go 交互指南",
		Text:     strings.Join(lines, "\n"),
		RichHTML: rich.String(),
		Buttons:  btns,
	}
}

func (rt *tgBotRuntime) buildVersionView(ctx context.Context) tgBotView {
	ver := strings.TrimSpace(config.AppVersion)
	if ver == "" {
		ver = "dev"
	}
	sha := strings.TrimSpace(config.BuildSHA)
	if len(sha) > 8 {
		sha = sha[:8]
	}
	subCount := 0
	if rt.deps.SubscribeRepo != nil {
		if subs, err := rt.deps.SubscribeRepo.ListActiveSubscribes(ctx); err == nil {
			subCount = len(subs)
		}
	}
	dlCount := 0
	if rt.deps.Downloader != nil {
		dlCount = len(rt.deps.Downloader.ListNames())
	}
	msCount := 0
	if rt.deps.MediaServer != nil {
		msCount = len(rt.deps.MediaServer.ListClients())
	}
	siteCount := 0
	if rt.deps.DB != nil {
		if sites, err := rt.deps.DB.ListSites(ctx); err == nil {
			for _, st := range sites {
				if st.IsActive {
					siteCount++
				}
			}
		}
	}
	cacheSize := 0
	if rt.deps.Cache != nil {
		cacheSize = rt.deps.Cache.Stats().Size
	}
	lines := []string{
		fmt.Sprintf("版本：%s", ver),
	}
	var kvRows [][2]string
	if sha != "" && sha != "dev" {
		lines = append(lines, fmt.Sprintf("构建：%s", sha))
		kvRows = append(kvRows, [2]string{"构建版本", fmt.Sprintf("<code>%s</code>", html.EscapeString(sha))})
	}
	if bt := strings.TrimSpace(config.BuildTime); bt != "" && bt != "unknown" {
		lines = append(lines, fmt.Sprintf("时间：%s", bt))
		kvRows = append(kvRows, [2]string{"构建时间", fmt.Sprintf("<code>%s</code>", html.EscapeString(bt))})
	}
	envStr := fmt.Sprintf("%s · %s/%s", runtime.Version(), runtime.GOOS, runtime.GOARCH)
	lines = append(lines,
		"运行环境："+envStr,
		fmt.Sprintf("活跃订阅：%d · 启用站点：%d", subCount, siteCount),
		fmt.Sprintf("下载器：%d · 媒体服务器：%d · 缓存条目：%d", dlCount, msCount, cacheSize),
	)
	kvRows = append(kvRows,
		[2]string{"活跃订阅", fmt.Sprintf("<b>%d</b> 条", subCount)},
		[2]string{"启用站点", fmt.Sprintf("<b>%d</b> 个", siteCount)},
		[2]string{"下载器", fmt.Sprintf("<b>%d</b> 台", dlCount)},
		[2]string{"媒体服", fmt.Sprintf("<b>%d</b> 台", msCount)},
		[2]string{"运行缓存", fmt.Sprintf("<code>%d</code> 条", cacheSize)},
		[2]string{"架构", fmt.Sprintf("<code>%s/%s</code>", html.EscapeString(runtime.GOOS), html.EscapeString(runtime.GOARCH))},
		[2]string{"运行环境", fmt.Sprintf("<code>%s</code>", html.EscapeString(envStr))},
	)
	var rich strings.Builder
	rich.WriteString(fmt.Sprintf("<p><b>系统状态</b> · <code>%s</code></p>\n", html.EscapeString(ver)))
	rich.WriteString(renderCompactKVTable(kvRows))
	// Issue #32：/version 仅保留与系统状态强相关的「刷新」按钮，减少重复入口
	btns := [][]domain.ActionButton{
		{{Text: "刷新", CallbackData: "tg_nav:ver"}},
	}
	return tgBotView{
		Title:    "系统状态",
		Text:     strings.Join(lines, "\n"),
		RichHTML: rich.String(),
		Buttons:  btns,
	}
}

func tgSubStateBadge(state string) string {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "R":
		return "运行中"
	case "N":
		return "新建"
	case "P":
		return "等待中"
	case "S":
		return "已暂停"
	case "H":
		return "洗版待机"
	default:
		return strings.TrimSpace(state)
	}
}

func tgSubStateHTML(state string) string {
	s := strings.ToUpper(strings.TrimSpace(state))
	label := html.EscapeString(tgSubStateBadge(s))
	switch s {
	case "S":
		return "<i>" + label + "</i>"
	case "H":
		return "<b>" + label + "</b>"
	default:
		return label
	}
}

func tgSubProgressText(sub *chain.SubscribeRecord) string {
	if sub == nil {
		return ""
	}
	if sub.Type == domain.MediaTypeMovie {
		if sub.BestVersion {
			return "电影 · 洗版"
		}
		return "电影"
	}
	seasonStr := ""
	if sub.Season > 0 {
		seasonStr = fmt.Sprintf("S%02d", sub.Season)
	}
	if sub.TotalEpisode > 0 {
		lack := sub.LackEpisode
		if lack < 0 {
			lack = 0
		}
		completed := sub.TotalEpisode - lack
		if completed < 0 {
			completed = 0
		}
		if len(sub.CompletedEpisodes) > completed {
			completed = len(sub.CompletedEpisodes)
		}
		if seasonStr != "" {
			return fmt.Sprintf("%s · %d/%d集", seasonStr, completed, sub.TotalEpisode)
		}
		return fmt.Sprintf("%d/%d集", completed, sub.TotalEpisode)
	}
	if seasonStr != "" {
		return seasonStr
	}
	return "剧集"
}

func (rt *tgBotRuntime) loadSubscribesSorted(ctx context.Context, keyword string) ([]*chain.SubscribeRecord, error) {
	if rt.deps.SubscribeRepo == nil {
		return nil, nil
	}
	subs, err := rt.deps.SubscribeRepo.ListAllSubscribes(ctx)
	if err != nil {
		return nil, err
	}
	kw := strings.ToLower(strings.TrimSpace(keyword))
	filtered := make([]*chain.SubscribeRecord, 0, len(subs))
	for _, s := range subs {
		if s == nil {
			continue
		}
		if kw != "" {
			nameLow := strings.ToLower(s.Name)
			kwLow := strings.ToLower(s.Keyword)
			if !strings.Contains(nameLow, kw) && !strings.Contains(kwLow, kw) && strconv.FormatInt(s.ID, 10) != kw {
				continue
			}
		}
		filtered = append(filtered, s)
	}
	sort.SliceStable(filtered, func(i, j int) bool {
		return filtered[i].ID > filtered[j].ID
	})
	return filtered, nil
}

func (rt *tgBotRuntime) buildSubscribesView(ctx context.Context, page int, keyword string, isAdmin bool) tgBotView {
	if rt.deps.SubscribeRepo == nil {
		return tgBotView{
			Title:    "订阅列表",
			Text:     "订阅仓库未就绪。",
			RichHTML: buildSimpleRichCard("订阅列表", nil, []string{"订阅仓库未就绪。"}, ""),
		}
	}
	subs, err := rt.loadSubscribesSorted(ctx, keyword)
	if err != nil {
		msg := "读取订阅失败：" + err.Error()
		return tgBotView{
			Title:    "订阅列表",
			Text:     msg,
			RichHTML: buildSimpleRichCard("订阅列表", nil, []string{html.EscapeString(msg)}, ""),
		}
	}
	kwKey := rt.storeSubFilterKey(keyword)
	total := len(subs)
	if total == 0 {
		msg := "当前暂无订阅记录，直接发送片名即可快速搜索并订阅。"
		if kw := strings.TrimSpace(keyword); kw != "" {
			msg = fmt.Sprintf("未找到匹配「%s」的订阅。如需新增订阅，请直接发送：订阅 %s", kw, kw)
		}
		return tgBotView{
			Title:    "订阅列表",
			Text:     msg,
			RichHTML: buildSimpleRichCard("订阅列表", nil, []string{html.EscapeString(msg)}, ""),
			Buttons: [][]domain.ActionButton{
				{{Text: "刷新", CallbackData: tgSubPageCallback(1, kwKey)}},
			},
		}
	}
	totalPages := (total + tgSubscribePageSize - 1) / tgSubscribePageSize
	if page < 1 {
		page = 1
	}
	if page > totalPages {
		page = totalPages
	}
	start := (page - 1) * tgSubscribePageSize
	end := start + tgSubscribePageSize
	if end > total {
		end = total
	}
	pageItems := subs[start:end]

	var lines []string
	var headerMeta string
	if strings.TrimSpace(keyword) != "" {
		headerMeta = fmt.Sprintf("筛选「%s」 · %d 条", strings.TrimSpace(keyword), total)
	} else {
		headerMeta = fmt.Sprintf("%d 条", total)
	}
	lines = append(lines, fmt.Sprintf("%s · 第 %d/%d 页", headerMeta, page, totalPages), "")

	// 紧凑单行表格（对齐旧版 Neo <table bordered striped compact> 无灰表头风格）+ 底部两行极简按钮
	var rich strings.Builder
	richHeader := headerMeta
	if totalPages > 1 {
		richHeader = fmt.Sprintf("%s · 第 %d/%d 页", headerMeta, page, totalPages)
	}
	rich.WriteString(fmt.Sprintf("<p><b>订阅列表</b> · %s</p>\n<table bordered striped compact>\n", html.EscapeString(richHeader)))

	pickRow := make([]domain.ActionButton, 0, len(pageItems))
	for idx, sub := range pageItems {
		seq := start + idx + 1
		yearPart := ""
		if strings.TrimSpace(sub.Year) != "" {
			yearPart = " (" + strings.TrimSpace(sub.Year) + ")"
		}
		badge := tgSubStateBadge(sub.State)
		prog := tgSubProgressText(sub)
		lines = append(lines, fmt.Sprintf("%d. %s%s  #%d\n   %s · %s",
			seq,
			sub.Name,
			yearPart,
			sub.ID,
			badge,
			prog,
		))
		displayTitle := truncateRunes(sub.Name, 16)
		compactProg := strings.ReplaceAll(prog, " · ", " ")
		rich.WriteString(fmt.Sprintf("<tr><td><code>%d</code></td><td><b>%s</b>%s</td><td><code>%s</code></td><td>%s</td></tr>\n",
			seq,
			html.EscapeString(displayTitle),
			html.EscapeString(yearPart),
			html.EscapeString(compactProg),
			tgSubStateHTML(sub.State),
		))
		pickRow = append(pickRow, domain.ActionButton{
			Text:         strconv.Itoa(seq),
			CallbackData: tgSubDetailCallback(sub.ID, page, kwKey),
		})
	}
	rich.WriteString("</table>")

	navRow := make([]domain.ActionButton, 0, 3)
	if page > 1 {
		navRow = append(navRow, domain.ActionButton{Text: "‹ 上一页", CallbackData: tgSubPageCallback(page-1, kwKey)})
	}
	navRow = append(navRow, domain.ActionButton{Text: "刷新", CallbackData: tgSubPageCallback(page, kwKey)})
	if page < totalPages {
		navRow = append(navRow, domain.ActionButton{Text: "下一页 ›", CallbackData: tgSubPageCallback(page+1, kwKey)})
	}

	buttons := [][]domain.ActionButton{pickRow, navRow}
	return tgBotView{
		Title:    fmt.Sprintf("订阅列表（%d）", total),
		Text:     strings.Join(lines, "\n"),
		RichHTML: rich.String(),
		Buttons:  buttons,
	}
}

func (rt *tgBotRuntime) buildSubscribeDetailView(sub *chain.SubscribeRecord, page int, keyword string, isAdmin bool) tgBotView {
	kwKey := rt.storeSubFilterKey(keyword)
	if sub == nil {
		return tgBotView{
			Title:    "订阅详情",
			Text:     "订阅不存在或已归档。",
			RichHTML: buildSimpleRichCard("订阅详情", nil, []string{"订阅不存在或已归档。"}, ""),
			Buttons: [][]domain.ActionButton{
				{{Text: "‹ 返回列表", CallbackData: tgSubPageCallback(page, kwKey)}},
			},
		}
	}
	yearPart := ""
	if strings.TrimSpace(sub.Year) != "" {
		yearPart = " (" + strings.TrimSpace(sub.Year) + ")"
	}
	title := sub.Name + yearPart
	badge := tgSubStateBadge(sub.State)
	prog := tgSubProgressText(sub)

	kvRows := [][2]string{
		{"状态", "<b>" + tgSubStateHTML(sub.State) + "</b>"},
		{"进度", fmt.Sprintf("<code>%s</code>", html.EscapeString(prog))},
		{"编号", fmt.Sprintf("<code>#%d</code>", sub.ID)},
	}
	if sub.TMDBID > 0 {
		tmdbPath := "movie"
		if sub.Type == domain.MediaTypeTV {
			tmdbPath = "tv"
		}
		kvRows = append(kvRows, [2]string{
			"TMDB",
			fmt.Sprintf(`<a href="https://www.themoviedb.org/%s/%d">#%d</a>`, tmdbPath, sub.TMDBID, sub.TMDBID),
		})
	}
	if q := strings.TrimSpace(sub.Quality); q != "" {
		kvRows = append(kvRows, [2]string{"质量", fmt.Sprintf("<code>%s</code>", html.EscapeString(q))})
	}
	if res := strings.TrimSpace(sub.Resolution); res != "" {
		kvRows = append(kvRows, [2]string{"分辨率", fmt.Sprintf("<code>%s</code>", html.EscapeString(res))})
	}

	plain := fmt.Sprintf("状态：%s\n进度：%s\n编号：#%d", badge, prog, sub.ID)
	rich := buildSimpleRichCard(title, kvRows, nil, "")

	toggleBtn := domain.ActionButton{
		Text:         "暂停",
		CallbackData: tgSubToggleDetailCallback(sub.ID, page, kwKey),
	}
	if strings.EqualFold(sub.State, "S") {
		toggleBtn.Text = "恢复"
		toggleBtn.Style = "primary"
	}
	actionRow := []domain.ActionButton{
		toggleBtn,
		{Text: "立即搜片", CallbackData: fmt.Sprintf("tg_sub:search:%d:%d", sub.ID, maxInt(page, 1))},
	}
	if isAdmin {
		actionRow = append(actionRow, domain.ActionButton{
			Text:         "删除",
			CallbackData: tgSubDeleteCallback(sub.ID, page, kwKey),
			Style:        "danger",
		})
	}
	backRow := []domain.ActionButton{
		{Text: "‹ 返回列表", CallbackData: tgSubPageCallback(page, kwKey)},
	}
	return tgBotView{
		Title:    title,
		Text:     plain,
		RichHTML: rich,
		Buttons:  [][]domain.ActionButton{actionRow, backRow},
	}
}

func (rt *tgBotRuntime) handleSubscribeCallback(ctx context.Context, data string, from *notify.TelegramUser) (*notify.CallbackResponse, error) {
	parts := strings.Split(data, ":")
	if len(parts) < 3 {
		return &notify.CallbackResponse{ToastText: "无效的订阅指令"}, nil
	}
	action := parts[1]
	isAdmin := rt.isAdmin(from)
	switch action {
	case "page":
		page, _ := strconv.Atoi(parts[2])
		kw := ""
		if len(parts) >= 4 {
			kw = rt.lookupSubFilterKey(parts[3])
		}
		return rt.buildSubscribesView(ctx, page, kw, isAdmin).toCallbackResponse(fmt.Sprintf("第 %d 页", maxInt(page, 1))), nil
	case "detail":
		if len(parts) < 4 || rt.deps.SubscribeRepo == nil {
			return &notify.CallbackResponse{ToastText: "订阅服务未就绪"}, nil
		}
		id, err := strconv.ParseInt(parts[2], 10, 64)
		page, _ := strconv.Atoi(parts[3])
		kw := ""
		if len(parts) >= 5 {
			kw = rt.lookupSubFilterKey(parts[4])
		}
		if err != nil || id <= 0 {
			return &notify.CallbackResponse{ToastText: "无效的订阅 ID"}, nil
		}
		sub, err := rt.deps.SubscribeRepo.GetSubscribe(ctx, id)
		if err != nil || sub == nil {
			return rt.buildSubscribesView(ctx, page, kw, isAdmin).toCallbackResponse("订阅不存在或已归档"), nil
		}
		return rt.buildSubscribeDetailView(sub, page, kw, isAdmin).toCallbackResponse(truncateRunes(sub.Name, 16)), nil
	case "toggle":
		if !isAdmin {
			return &notify.CallbackResponse{ToastText: "仅管理员可修改订阅状态", ShowAlert: true}, nil
		}
		if len(parts) < 4 || rt.deps.SubscribeRepo == nil {
			return &notify.CallbackResponse{ToastText: "订阅服务未就绪"}, nil
		}
		id, err := strconv.ParseInt(parts[2], 10, 64)
		page, _ := strconv.Atoi(parts[3])
		if err != nil || id <= 0 {
			return &notify.CallbackResponse{ToastText: "无效的订阅 ID"}, nil
		}
		sub, err := rt.deps.SubscribeRepo.GetSubscribe(ctx, id)
		if err != nil || sub == nil {
			return &notify.CallbackResponse{ToastText: "订阅不存在"}, nil
		}
		toast := "已暂停订阅"
		if strings.EqualFold(sub.State, "S") {
			sub.State = "R"
			toast = "已恢复订阅：" + truncateRunes(sub.Name, 14)
		} else {
			sub.State = "S"
			toast = "已暂停订阅：" + truncateRunes(sub.Name, 14)
		}
		if err := rt.deps.SubscribeRepo.SaveSubscribe(ctx, sub); err != nil {
			return &notify.CallbackResponse{ToastText: "状态更新失败: " + err.Error(), ShowAlert: true}, nil
		}
		if len(parts) >= 5 && parts[4] == "d" {
			kw := ""
			if len(parts) >= 6 {
				kw = rt.lookupSubFilterKey(parts[5])
			}
			return rt.buildSubscribeDetailView(sub, page, kw, isAdmin).toCallbackResponse(toast), nil
		}
		kw := ""
		if len(parts) >= 5 {
			kw = rt.lookupSubFilterKey(parts[4])
		}
		return rt.buildSubscribesView(ctx, page, kw, isAdmin).toCallbackResponse(toast), nil
	case "search":
		if !isAdmin {
			return &notify.CallbackResponse{ToastText: "仅管理员可触发订阅搜索", ShowAlert: true}, nil
		}
		if len(parts) < 4 || rt.deps.SubscribeChain == nil || rt.deps.SubscribeRepo == nil {
			return &notify.CallbackResponse{ToastText: "订阅搜索引擎未就绪"}, nil
		}
		id, err := strconv.ParseInt(parts[2], 10, 64)
		if err != nil || id <= 0 {
			return &notify.CallbackResponse{ToastText: "无效的订阅 ID"}, nil
		}
		sub, err := rt.deps.SubscribeRepo.GetSubscribe(ctx, id)
		if err != nil || sub == nil {
			return &notify.CallbackResponse{ToastText: "订阅不存在"}, nil
		}
		go func(subID int64) {
			sctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			_, _ = rt.deps.SubscribeChain.ExecuteSubscribeSearch(sctx, subID, "manual", nil)
		}(id)
		return &notify.CallbackResponse{ToastText: "已在后台触发搜索：" + truncateRunes(sub.Name, 14)}, nil
	case "del":
		if !isAdmin {
			return &notify.CallbackResponse{ToastText: "仅管理员可删除订阅", ShowAlert: true}, nil
		}
		if len(parts) < 4 || rt.deps.SubscribeRepo == nil {
			return &notify.CallbackResponse{ToastText: "订阅服务未就绪"}, nil
		}
		id, err := strconv.ParseInt(parts[2], 10, 64)
		page, _ := strconv.Atoi(parts[3])
		kw := ""
		if len(parts) >= 5 {
			kw = rt.lookupSubFilterKey(parts[4])
		}
		if err != nil || id <= 0 {
			return &notify.CallbackResponse{ToastText: "无效的订阅 ID"}, nil
		}
		sub, err := rt.deps.SubscribeRepo.GetSubscribe(ctx, id)
		if err != nil || sub == nil {
			return &notify.CallbackResponse{ToastText: "订阅不存在"}, nil
		}
		if rt.deps.SubscribeChain != nil {
			rt.deps.SubscribeChain.ReleaseLeasesBySubscribeID(id)
		}
		if err := rt.deps.SubscribeRepo.ArchiveSubscribe(ctx, sub); err != nil {
			return &notify.CallbackResponse{ToastText: "删除订阅失败: " + err.Error(), ShowAlert: true}, nil
		}
		return rt.buildSubscribesView(ctx, page, kw, isAdmin).toCallbackResponse("已删除订阅：" + truncateRunes(sub.Name, 14)), nil
	default:
		return &notify.CallbackResponse{ToastText: "未知订阅操作"}, nil
	}
}

type tgDownloadingItem struct {
	DLName string
	DLIdx  int
	Item   downloader.TorrentItem
}

func (rt *tgBotRuntime) collectDownloadingItems(ctx context.Context) ([]string, []tgDownloadingItem, int64, int64) {
	if rt.deps.Downloader == nil {
		return nil, nil, 0, 0
	}
	names := rt.deps.Downloader.ListNames()
	sort.Strings(names)
	var items []tgDownloadingItem
	var totalDown, totalUp int64
	for idx, name := range names {
		drv, err := rt.deps.Downloader.Get(name)
		if err != nil || drv == nil {
			continue
		}
		if stats, serr := drv.GetTransferStats(ctx); serr == nil && stats != nil {
			totalDown += stats.DownloadSpeed
			totalUp += stats.UploadSpeed
		}
		torrents, terr := rt.deps.Downloader.ListTorrents(ctx, name, downloader.ListFilter{})
		if terr != nil {
			continue
		}
		for _, tor := range torrents {
			if tor.IsCompleted && tor.Progress >= 99.9 {
				continue
			}
			items = append(items, tgDownloadingItem{
				DLName: name,
				DLIdx:  idx,
				Item:   tor,
			})
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Item.DownloadSpeed != items[j].Item.DownloadSpeed {
			return items[i].Item.DownloadSpeed > items[j].Item.DownloadSpeed
		}
		return items[i].Item.Progress > items[j].Item.Progress
	})
	return names, items, totalDown, totalUp
}

func (rt *tgBotRuntime) buildDownloadingView(ctx context.Context) tgBotView {
	if rt.deps.Downloader == nil {
		return tgBotView{
			Title:    "正在下载",
			Text:     "未配置下载器管理器。",
			RichHTML: buildSimpleRichCard("正在下载", nil, []string{"未配置下载器管理器。"}, ""),
		}
	}
	names, items, totalDown, totalUp := rt.collectDownloadingItems(ctx)
	if len(names) == 0 {
		return tgBotView{
			Title:    "正在下载",
			Text:     "当前未配置任何已启用的下载器。",
			RichHTML: buildSimpleRichCard("正在下载", nil, []string{"当前未配置任何已启用的下载器。"}, ""),
		}
	}
	downStr := formatBytesHuman(totalDown) + "/s"
	upStr := formatBytesHuman(totalUp) + "/s"
	header := fmt.Sprintf("全局速率：↓ %s · ↑ %s（下载器 %d 台）", downStr, upStr, len(names))
	summaryRows := [][2]string{
		{"下载速率", fmt.Sprintf("<code>↓ %s</code>", html.EscapeString(downStr))},
		{"上传速率", fmt.Sprintf("<code>↑ %s</code>", html.EscapeString(upStr))},
		{"下载器", fmt.Sprintf("<b>%d</b> 台", len(names))},
		{"进行中", fmt.Sprintf("<b>%d</b> 项", len(items))},
	}
	// Issue #32：无进行中下载任务时仅显示「刷新」按钮
	if len(items) == 0 {
		title := "正在下载（0）"
		return tgBotView{
			Title:    title,
			Text:     header + "\n\n当前没有进行中的下载任务。",
			RichHTML: buildSimpleRichCard("正在下载 · 0 项", summaryRows, []string{"当前没有进行中的下载任务。"}, ""),
			Buttons: [][]domain.ActionButton{
				{{Text: "刷新", CallbackData: "tg_dl:refresh"}},
			},
		}
	}
	limit := len(items)
	if limit > 6 {
		limit = 6
	}
	lines := []string{header, ""}
	title := fmt.Sprintf("正在下载（%d）", len(items))

	var rich strings.Builder
	rich.WriteString(fmt.Sprintf("<p><b>正在下载</b> · %d 项</p>\n", len(items)))
	rich.WriteString(renderCompactKVTable(summaryRows))
	rich.WriteString("\n<hr/>\n<table bordered striped compact>\n")

	var (
		taskBtns  []domain.ActionButton
		hasActive bool
		hasPaused bool
	)
	for _, entry := range items {
		if entry.Item.IsPaused {
			hasPaused = true
		} else {
			hasActive = true
		}
	}
	for i := 0; i < limit; i++ {
		entry := items[i]
		tor := entry.Item
		statusText := "下载中"
		if tor.IsPaused {
			statusText = "已暂停"
		} else if tor.IsStalled {
			statusText = "等待连接"
		}
		lines = append(lines, fmt.Sprintf("%d. %s\n   [%s] %.1f%% · %s · ↓ %s/s · %s",
			i+1,
			truncateRunes(tor.Name, 36),
			entry.DLName,
			tor.Progress,
			formatBytesHuman(tor.Size),
			formatBytesHuman(tor.DownloadSpeed),
			statusText,
		))
		speedCell := fmt.Sprintf("<code>↓ %s/s</code>", html.EscapeString(formatBytesHuman(tor.DownloadSpeed)))
		if tor.IsPaused {
			speedCell = "<i>已暂停</i>"
		} else if tor.IsStalled {
			speedCell = "<i>等待</i>"
		}
		rich.WriteString(fmt.Sprintf("<tr><td><code>%d</code></td><td><b>%s</b></td><td><code>%.1f%%</code> · %s</td><td>%s</td></tr>\n",
			i+1,
			html.EscapeString(truncateRunes(tor.Name, 22)),
			tor.Progress,
			html.EscapeString(formatBytesHuman(tor.Size)),
			speedCell,
		))
		hashKey := strings.ToLower(strings.TrimSpace(tor.Hash))
		if len(hashKey) > 12 {
			hashKey = hashKey[:12]
		}
		if hashKey != "" {
			if tor.IsPaused {
				taskBtns = append(taskBtns, domain.ActionButton{
					Text:         fmt.Sprintf("恢复 #%d", i+1),
					CallbackData: fmt.Sprintf("tg_dl:resume:%d:%s", entry.DLIdx, hashKey),
				})
			} else {
				taskBtns = append(taskBtns, domain.ActionButton{
					Text:         fmt.Sprintf("暂停 #%d", i+1),
					CallbackData: fmt.Sprintf("tg_dl:pause:%d:%s", entry.DLIdx, hashKey),
				})
			}
		}
	}
	rich.WriteString("</table>")
	if len(items) > limit {
		moreMsg := fmt.Sprintf("其余 %d 条请前往 Web 下载页查看。", len(items)-limit)
		lines = append(lines, "\n…"+moreMsg)
		rich.WriteString("\n<p>")
		rich.WriteString(html.EscapeString("…" + moreMsg))
		rich.WriteString("</p>")
	}

	// 移动端每行最多 3 枚极短按钮，保持紧凑不截断
	var buttons [][]domain.ActionButton
	for i := 0; i < len(taskBtns); i += 3 {
		end := i + 3
		if end > len(taskBtns) {
			end = len(taskBtns)
		}
		buttons = append(buttons, taskBtns[i:end])
	}
	// Issue #32：底部仅放与下载队列直接相关的操作（刷新 / 暂停全部 / 恢复全部），去除无关「订阅列表」
	bottomRow := []domain.ActionButton{
		{Text: "刷新", CallbackData: "tg_dl:refresh"},
	}
	if hasActive {
		bottomRow = append(bottomRow, domain.ActionButton{Text: "暂停全部", CallbackData: "tg_dl:pause_all"})
	}
	if hasPaused {
		bottomRow = append(bottomRow, domain.ActionButton{Text: "恢复全部", CallbackData: "tg_dl:resume_all", Style: "primary"})
	}
	buttons = append(buttons, bottomRow)

	return tgBotView{
		Title:    title,
		Text:     strings.Join(lines, "\n"),
		RichHTML: rich.String(),
		Buttons:  buttons,
	}
}

func (rt *tgBotRuntime) handleDownloadCallback(ctx context.Context, data string, from *notify.TelegramUser) (*notify.CallbackResponse, error) {
	if data == "tg_dl:refresh" {
		return rt.buildDownloadingView(ctx).toCallbackResponse("已刷新下载任务"), nil
	}
	if !rt.isAdmin(from) {
		return &notify.CallbackResponse{ToastText: "仅管理员可控制下载任务", ShowAlert: true}, nil
	}
	if data == "tg_dl:pause_all" || data == "tg_dl:resume_all" {
		if rt.deps.Downloader == nil {
			return &notify.CallbackResponse{ToastText: "下载器管理器未就绪"}, nil
		}
		pauseAll := data == "tg_dl:pause_all"
		_, items, _, _ := rt.collectDownloadingItems(ctx)
		byDL := make(map[string][]string)
		for _, entry := range items {
			h := strings.TrimSpace(entry.Item.Hash)
			if h == "" {
				continue
			}
			if pauseAll && !entry.Item.IsPaused {
				byDL[entry.DLName] = append(byDL[entry.DLName], h)
			} else if !pauseAll && entry.Item.IsPaused {
				byDL[entry.DLName] = append(byDL[entry.DLName], h)
			}
		}
		if len(byDL) == 0 {
			msg := "当前没有可暂停的下载任务"
			if !pauseAll {
				msg = "当前没有可恢复的暂停任务"
			}
			return rt.buildDownloadingView(ctx).toCallbackResponse(msg), nil
		}
		var affected, failed int
		for dlName, hashes := range byDL {
			drv, err := rt.deps.Downloader.Get(dlName)
			if err != nil || drv == nil {
				failed += len(hashes)
				continue
			}
			var opErr error
			if pauseAll {
				opErr = drv.StopTorrents(ctx, hashes)
			} else {
				opErr = drv.StartTorrents(ctx, hashes)
			}
			if opErr != nil {
				failed += len(hashes)
			} else {
				affected += len(hashes)
			}
		}
		verb := "暂停"
		if !pauseAll {
			verb = "恢复"
		}
		toast := fmt.Sprintf("已%s %d 个下载任务", verb, affected)
		if failed > 0 {
			toast = fmt.Sprintf("已%s %d 个，失败 %d 个", verb, affected, failed)
		}
		resp := rt.buildDownloadingView(ctx).toCallbackResponse(toast)
		resp.ShowAlert = failed > 0 && affected == 0
		return resp, nil
	}
	parts := strings.Split(data, ":")
	if len(parts) < 4 || rt.deps.Downloader == nil {
		return &notify.CallbackResponse{ToastText: "无效的下载控制指令"}, nil
	}
	action := parts[1]
	dlIdx, err := strconv.Atoi(parts[2])
	hashPrefix := strings.ToLower(strings.TrimSpace(parts[3]))
	if err != nil || hashPrefix == "" {
		return &notify.CallbackResponse{ToastText: "无效的任务参数"}, nil
	}
	names := rt.deps.Downloader.ListNames()
	sort.Strings(names)
	if dlIdx < 0 || dlIdx >= len(names) {
		return &notify.CallbackResponse{ToastText: "下载器索引已过期，请刷新"}, nil
	}
	dlName := names[dlIdx]
	drv, err := rt.deps.Downloader.Get(dlName)
	if err != nil || drv == nil {
		return &notify.CallbackResponse{ToastText: "下载器不可用"}, nil
	}
	torrents, err := rt.deps.Downloader.ListTorrents(ctx, dlName, downloader.ListFilter{})
	if err != nil {
		return &notify.CallbackResponse{ToastText: "读取任务失败: " + err.Error(), ShowAlert: true}, nil
	}
	fullHash := ""
	torName := ""
	for _, tor := range torrents {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(tor.Hash)), hashPrefix) {
			fullHash = tor.Hash
			torName = tor.Name
			break
		}
	}
	if fullHash == "" {
		return rt.buildDownloadingView(ctx).toCallbackResponse("任务已不存在或已完成"), nil
	}
	switch action {
	case "pause":
		if err := drv.StopTorrents(ctx, []string{fullHash}); err != nil {
			return &notify.CallbackResponse{ToastText: "暂停失败: " + err.Error(), ShowAlert: true}, nil
		}
		return rt.buildDownloadingView(ctx).toCallbackResponse("已暂停：" + truncateRunes(torName, 14)), nil
	case "resume":
		if err := drv.StartTorrents(ctx, []string{fullHash}); err != nil {
			return &notify.CallbackResponse{ToastText: "恢复失败: " + err.Error(), ShowAlert: true}, nil
		}
		return rt.buildDownloadingView(ctx).toCallbackResponse("已恢复：" + truncateRunes(torName, 14)), nil
	default:
		return &notify.CallbackResponse{ToastText: "未知下载动作"}, nil
	}
}

func (rt *tgBotRuntime) buildSitesView(ctx context.Context) tgBotView {
	if rt.deps.DB == nil {
		return tgBotView{
			Title:    "站点概览",
			Text:     "数据库未就绪。",
			RichHTML: buildSimpleRichCard("站点概览", nil, []string{"数据库未就绪。"}, ""),
		}
	}
	sites, err := rt.deps.DB.ListSites(ctx)
	if err != nil {
		msg := "读取站点列表失败：" + err.Error()
		return tgBotView{
			Title:    "站点概览",
			Text:     msg,
			RichHTML: buildSimpleRichCard("站点概览", nil, []string{html.EscapeString(msg)}, ""),
		}
	}
	active := make([]db.SiteRow, 0, len(sites))
	for _, st := range sites {
		if st.IsActive {
			active = append(active, st)
		}
	}
	sort.SliceStable(active, func(i, j int) bool {
		if active[i].Pri != active[j].Pri {
			return active[i].Pri < active[j].Pri
		}
		return active[i].ID < active[j].ID
	})
	title := "站点状态概览"
	lines := []string{
		fmt.Sprintf("站点总数：%d · 已启用：%d", len(sites), len(active)),
	}
	var rich strings.Builder
	rich.WriteString(fmt.Sprintf("<p><b>站点状态</b> · 已启用 %d / 共 %d</p>\n", len(active), len(sites)))
	if len(active) > 0 {
		lines = append(lines, "")
		limit := len(active)
		if limit > 15 {
			limit = 15
		}
		rich.WriteString("<table bordered striped compact>\n")
		for i := 0; i < limit; i++ {
			st := active[i]
			tag := "PT"
			if st.Public != 0 {
				tag = "公开"
			} else if strings.TrimSpace(st.RSS) != "" {
				tag = "RSS"
			}
			lines = append(lines, fmt.Sprintf("%d. %s [%s] (%s)", i+1, st.Name, tag, st.Domain))
			rich.WriteString(fmt.Sprintf("<tr><td><code>%d</code></td><td><b>%s</b></td><td><code>%s</code></td><td><code>%s</code></td></tr>\n",
				i+1,
				html.EscapeString(st.Name),
				html.EscapeString(st.Domain),
				html.EscapeString(tag),
			))
		}
		rich.WriteString("</table>")
		if len(active) > limit {
			lines = append(lines, fmt.Sprintf("…其余 %d 个已启用站点已折叠", len(active)-limit))
			rich.WriteString(fmt.Sprintf("\n<details><summary>展开其余 %d 个站点</summary><table bordered striped compact>\n", len(active)-limit))
			for i := limit; i < len(active); i++ {
				st := active[i]
				rich.WriteString(fmt.Sprintf("<tr><td><code>%d</code></td><td>%s</td><td><code>%s</code></td></tr>\n",
					i+1, html.EscapeString(st.Name), html.EscapeString(st.Domain)))
			}
			rich.WriteString("</table></details>")
		}
	}
	// Issue #32：/sites 仅保留与站点视图相关的「刷新」按钮
	btns := [][]domain.ActionButton{
		{{Text: "刷新", CallbackData: "tg_nav:sites"}},
	}
	return tgBotView{
		Title:    title,
		Text:     strings.Join(lines, "\n"),
		RichHTML: rich.String(),
		Buttons:  btns,
	}
}

func (rt *tgBotRuntime) triggerSchedulerJob(_ context.Context, jobID, label string) tgBotView {
	if rt.deps.Scheduler == nil {
		plain := fmt.Sprintf("无法触发「%s」：系统定时调度器未初始化。", label)
		return tgBotView{
			Title:    "⚠️ 调度器未就绪",
			Text:     plain,
			RichHTML: buildSimpleRichCard("⚠️ 调度器未就绪", nil, []string{html.EscapeString(plain)}, ""),
		}
	}
	if err := rt.deps.Scheduler.TriggerAsync(jobID); err != nil {
		plain := fmt.Sprintf("触发「%s」失败：%s", label, err.Error())
		return tgBotView{
			Title:    "⚠️ 触发失败",
			Text:     plain,
			RichHTML: buildSimpleRichCard("⚠️ 触发失败", [][2]string{{"任务", html.EscapeString(label)}, {"原因", html.EscapeString(err.Error())}}, nil, ""),
		}
	}
	plain := fmt.Sprintf("已在后台启动「%s」，执行进度与详情可在 Web 控制台或日志查看。", label)
	return tgBotView{
		Title: "✅ 任务已触发",
		Text:  plain,
		RichHTML: buildSimpleRichCard(
			"✅ 任务已触发",
			[][2]string{
				{"任务名称", "<b>" + html.EscapeString(label) + "</b>"},
				{"运行状态", "已转入后台异步执行"},
			},
			[]string{"执行进度与详情可在 Web 控制台或日志查看。"},
			"",
		),
	}
}

func (rt *tgBotRuntime) triggerMediaServerSync(ctx context.Context) tgBotView {
	if rt.deps.TriggerMediaSync != nil {
		rt.deps.TriggerMediaSync()
		plain := "已在后台触发全量媒体服务器快照同步。"
		return tgBotView{
			Title: "✅ 媒体库同步已触发",
			Text:  plain,
			RichHTML: buildSimpleRichCard(
				"✅ 媒体库同步已触发",
				[][2]string{{"同步模式", "全量媒体服务器快照同步"}},
				nil,
				"",
			),
		}
	}
	if rt.deps.MediaServer == nil || len(rt.deps.MediaServer.ListClients()) == 0 {
		plain := "当前未配置任何已启用的媒体服务器。"
		return tgBotView{
			Title:    "⚠️ 未配置媒体服务器",
			Text:     plain,
			RichHTML: buildSimpleRichCard("⚠️ 未配置媒体服务器", nil, []string{plain}, ""),
		}
	}
	cnt := len(rt.deps.MediaServer.ListClients())
	go func() {
		rctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		for _, cli := range rt.deps.MediaServer.ListClients() {
			if cli != nil {
				_ = cli.RefreshRoot(rctx)
			}
		}
	}()
	plain := fmt.Sprintf("已向 %d 台媒体服务器发起刷新请求。", cnt)
	return tgBotView{
		Title: "✅ 媒体库同步已触发",
		Text:  plain,
		RichHTML: buildSimpleRichCard(
			"✅ 媒体库同步已触发",
			[][2]string{{"目标媒体服", fmt.Sprintf("<b>%d</b> 台", cnt)}},
			nil,
			"",
		),
	}
}

func (rt *tgBotRuntime) performClearCache() int {
	removed := 0
	if rt.deps.Cache != nil {
		removed += rt.deps.Cache.Stats().Size
		rt.deps.Cache.Clear()
	}
	if rt.deps.Metadata != nil {
		rt.deps.Metadata.ClearRecognizeCache()
	}
	if rt.deps.OnClearCache != nil {
		removed += rt.deps.OnClearCache()
	}
	return removed
}

type tgSearchOptions struct {
	bestVersion bool
	rawFallback string
}

type tgParsedSearchQuery struct {
	cleanTitle string
	hintYear   string
	hintType   domain.MediaType
	hintSeason int
}

func (rt *tgBotRuntime) parseSearchQueryHints(ctx context.Context, query string) tgParsedSearchQuery {
	trimmed := strings.TrimSpace(query)
	out := tgParsedSearchQuery{
		cleanTitle: trimmed,
		hintType:   domain.MediaTypeUnknown,
	}
	if trimmed == "" {
		return out
	}
	var parsed *domain.ParsedMedia
	if rt.deps.Recognizer != nil {
		parsed, _ = rt.deps.Recognizer.Parse(ctx, trimmed, "", nil, false)
	}
	if parsed == nil {
		parsed = metainfo.ParseTitle(trimmed, "")
	}
	if parsed == nil {
		return out
	}
	for _, cand := range []string{parsed.Title, parsed.CNName, parsed.ENName} {
		if s := strings.TrimSpace(cand); isMeaningfulSearchKeyword(s) {
			out.cleanTitle = s
			break
		}
	}
	if y := strings.TrimSpace(parsed.Year); len(y) == 4 {
		out.hintYear = y
	}
	// 仅当明确出现 第N季 / S02 / Season 2 时才提取目标季号并锁定 TV 类型，
	// 防止《沙丘2》《哪吒2》等片名末尾数字被误判为季号。
	if parsed.BeginSeason != nil && *parsed.BeginSeason > 0 && reTelegramExplicitSeason.MatchString(trimmed) {
		out.hintSeason = *parsed.BeginSeason
		out.hintType = domain.MediaTypeTV
	} else if parsed.Type == domain.MediaTypeTV && parsed.BeginEpisode != nil && *parsed.BeginEpisode > 0 {
		out.hintType = domain.MediaTypeTV
	}
	return out
}

func (rt *tgBotRuntime) searchMediaOnce(ctx context.Context, source, keyword string, hintType domain.MediaType) ([]domain.MediaInfo, error) {
	kw := strings.TrimSpace(keyword)
	if kw == "" {
		return nil, nil
	}
	var lastErr error
	// 1. 优先按配置的 RECOGNIZE_SOURCE 检索
	if source != "" && rt.deps.Metadata != nil {
		items, err := rt.deps.Metadata.SearchBySource(ctx, source, kw, hintType, 1)
		if errors.Is(err, metadata.ErrNoMetadataResult) {
			err = nil
		}
		if (err != nil || len(items) == 0) && hintType != domain.MediaTypeUnknown {
			wideItems, wideErr := rt.deps.Metadata.SearchBySource(ctx, source, kw, domain.MediaTypeUnknown, 1)
			if errors.Is(wideErr, metadata.ErrNoMetadataResult) {
				wideErr = nil
			}
			if wideErr == nil && len(wideItems) > 0 {
				return wideItems, nil
			}
			if err == nil && wideErr != nil {
				err = wideErr
			}
		}
		if err == nil && len(items) > 0 {
			return items, nil
		}
		lastErr = err
	}

	// 2. 未配置主源或主源失败/无果：优先复用 MediaChain.Search（含回退词与排序），否则直连 Metadata 默认源
	if rt.deps.MediaChain != nil {
		items, err := rt.deps.MediaChain.Search(ctx, kw, hintType, 1)
		if errors.Is(err, metadata.ErrNoMetadataResult) {
			err = nil
		}
		if (err != nil || len(items) == 0) && hintType != domain.MediaTypeUnknown {
			wideItems, wideErr := rt.deps.MediaChain.Search(ctx, kw, domain.MediaTypeUnknown, 1)
			if errors.Is(wideErr, metadata.ErrNoMetadataResult) {
				wideErr = nil
			}
			if wideErr == nil && len(wideItems) > 0 {
				return wideItems, nil
			}
			if err == nil && wideErr != nil {
				err = wideErr
			}
		}
		if err == nil && len(items) > 0 {
			return items, nil
		}
		if err != nil {
			lastErr = err
		}
		return nil, lastErr
	}

	if rt.deps.Metadata != nil {
		items, err := rt.deps.Metadata.SearchBySource(ctx, "", kw, hintType, 1)
		if errors.Is(err, metadata.ErrNoMetadataResult) {
			err = nil
		}
		if (err != nil || len(items) == 0) && hintType != domain.MediaTypeUnknown {
			wideItems, wideErr := rt.deps.Metadata.SearchBySource(ctx, "", kw, domain.MediaTypeUnknown, 1)
			if errors.Is(wideErr, metadata.ErrNoMetadataResult) {
				wideErr = nil
			}
			if wideErr == nil && len(wideItems) > 0 {
				return wideItems, nil
			}
			if err == nil && wideErr != nil {
				err = wideErr
			}
		}
		if err == nil && len(items) > 0 {
			return items, nil
		}
		if err != nil {
			lastErr = err
		}
	}
	return nil, lastErr
}

func pickBestTMDBMatch(target domain.MediaInfo, candidates []domain.MediaInfo) *domain.MediaInfo {
	targetTitle := strings.ToLower(strings.TrimSpace(target.Title))
	targetOrig := strings.ToLower(strings.TrimSpace(target.OriginalTitle))
	targetYear := strings.TrimSpace(target.Year)
	var best *domain.MediaInfo
	bestScore := -1
	for i := range candidates {
		c := &candidates[i]
		if c.TMDBID <= 0 {
			continue
		}
		score := 0
		if target.Type != "" && target.Type != domain.MediaTypeUnknown && c.Type == target.Type {
			score += 40
		}
		if targetYear != "" && strings.TrimSpace(c.Year) == targetYear {
			score += 30
		}
		ct := strings.ToLower(strings.TrimSpace(c.Title))
		co := strings.ToLower(strings.TrimSpace(c.OriginalTitle))
		if (targetTitle != "" && (ct == targetTitle || co == targetTitle)) ||
			(targetOrig != "" && (ct == targetOrig || co == targetOrig)) {
			score += 20
		}
		if best == nil || score > bestScore {
			best = c
			bestScore = score
		}
	}
	return best
}

// enrichSearchItemsTMDBID 为非 TMDB 主源返回但缺失 TMDBID 的展示条目在有界超时内补齐 TMDB 映射，
// 确保豆瓣等主源的搜索结果同样具备可点击的一键订阅按钮与 TMDB 链接。
func (rt *tgBotRuntime) enrichSearchItemsTMDBID(ctx context.Context, items []domain.MediaInfo) {
	if rt.deps.Metadata == nil || len(items) == 0 {
		return
	}
	needEnrich := false
	for i := range items {
		if items[i].TMDBID <= 0 && strings.TrimSpace(items[i].Title) != "" {
			needEnrich = true
			break
		}
	}
	if !needEnrich {
		return
	}

	enrichCtx, cancel := context.WithTimeout(metadata.WithSearchMode(ctx), tgTMDBEnrichTimeout)
	defer cancel()

	var wg sync.WaitGroup
	for i := range items {
		if items[i].TMDBID > 0 || strings.TrimSpace(items[i].Title) == "" {
			continue
		}
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			it := items[idx]
			if scraped, err := rt.deps.Metadata.Scrape(enrichCtx, metadata.ScrapeQuery{
				Title:       it.Title,
				Year:        it.Year,
				MediaType:   it.Type,
				DoubanID:    it.DoubanID,
				IMDBID:      it.IMDBID,
				SearchMode:  true,
				Lightweight: true,
			}); err == nil && scraped != nil && scraped.Media != nil && scraped.Media.TMDBID > 0 {
				items[idx].TMDBID = scraped.Media.TMDBID
				if (items[idx].Type == "" || items[idx].Type == domain.MediaTypeUnknown) &&
					scraped.Media.Type != "" && scraped.Media.Type != domain.MediaTypeUnknown {
					items[idx].Type = scraped.Media.Type
				}
				return
			}
			cands, err := rt.deps.Metadata.SearchBySource(enrichCtx, "themoviedb", it.Title, it.Type, 1)
			if (err != nil || len(cands) == 0) && it.Type != domain.MediaTypeUnknown {
				cands, err = rt.deps.Metadata.SearchBySource(enrichCtx, "themoviedb", it.Title, domain.MediaTypeUnknown, 1)
			}
			if err == nil && len(cands) > 0 {
				if best := pickBestTMDBMatch(it, cands); best != nil {
					items[idx].TMDBID = best.TMDBID
					if (items[idx].Type == "" || items[idx].Type == domain.MediaTypeUnknown) &&
						best.Type != "" && best.Type != domain.MediaTypeUnknown {
						items[idx].Type = best.Type
					}
				}
			}
		}(i)
	}
	wg.Wait()
}

func (rt *tgBotRuntime) handleSearchText(ctx context.Context, chatID, query string) error {
	return rt.handleSearchTextWithOptions(ctx, chatID, query, tgSearchOptions{})
}

func (rt *tgBotRuntime) handleSearchTextWithOptions(ctx context.Context, chatID, query string, opts tgSearchOptions) error {
	if rt.deps.Metadata == nil && rt.deps.MediaChain == nil {
		return rt.reply(ctx, chatID, "🔍 影视搜索", "元数据搜索引擎未就绪，请先检查 TMDB / 豆瓣配置。", nil)
	}
	source := ""
	if rt.deps.Config != nil {
		source = strings.TrimSpace(rt.deps.Config.GetString(ctx, "RECOGNIZE_SOURCE", ""))
	}
	searchCtx := metadata.WithSearchMode(ctx)
	hints := rt.parseSearchQueryHints(ctx, query)
	searchKw := hints.cleanTitle
	if searchKw == "" {
		searchKw = strings.TrimSpace(query)
	}

	displayQuery := strings.TrimSpace(query)
	bestVersion := opts.bestVersion

	items, err := rt.searchMediaOnce(searchCtx, source, searchKw, hints.hintType)
	if len(items) == 0 && !strings.EqualFold(searchKw, displayQuery) {
		fbItems, fbErr := rt.searchMediaOnce(searchCtx, source, displayQuery, domain.MediaTypeUnknown)
		if len(fbItems) > 0 {
			items, err = fbItems, nil
		} else if err == nil && fbErr != nil {
			err = fbErr
		}
	}
	if len(items) == 0 && opts.rawFallback != "" && !strings.EqualFold(opts.rawFallback, displayQuery) {
		fbItems, fbErr := rt.searchMediaOnce(searchCtx, source, opts.rawFallback, domain.MediaTypeUnknown)
		if len(fbItems) > 0 {
			items, err = fbItems, nil
			displayQuery = opts.rawFallback
			bestVersion = false
			hints = rt.parseSearchQueryHints(ctx, opts.rawFallback)
		} else if err == nil && fbErr != nil {
			err = fbErr
		}
	}

	if err != nil && len(items) == 0 {
		return rt.reply(ctx, chatID, "🔍 影视搜索失败", fmt.Sprintf("搜索「%s」失败：%s", displayQuery, err.Error()), nil)
	}
	if len(items) == 0 {
		return rt.reply(ctx, chatID, "🔍 未找到匹配影视", fmt.Sprintf("未搜索到与「%s」相关的电影或剧集，请尝试更精确的片名或年份。", displayQuery), nil)
	}

	// 偏好排序：优先保留命中用户显式类型与年份的条目，不丢弃其他候选
	if hints.hintType != domain.MediaTypeUnknown && len(items) > 1 {
		sort.SliceStable(items, func(i, j int) bool {
			return items[i].Type == hints.hintType && items[j].Type != hints.hintType
		})
	}
	if hints.hintYear != "" && len(items) > 1 {
		sort.SliceStable(items, func(i, j int) bool {
			iMatch := strings.TrimSpace(items[i].Year) == hints.hintYear
			jMatch := strings.TrimSpace(items[j].Year) == hints.hintYear
			return iMatch && !jMatch
		})
	}

	limit := len(items)
	if limit > 5 {
		limit = 5
	}
	displayItems := make([]domain.MediaInfo, limit)
	copy(displayItems, items[:limit])
	rt.enrichSearchItemsTMDBID(ctx, displayItems)

	cardTitle := "影视搜索结果"
	leadLine := fmt.Sprintf("关键词「%s」匹配前 %d 条结果，点击下方按钮一键添加订阅：", displayQuery, limit)
	richHeader := fmt.Sprintf("<p><b>影视搜索</b> · %s</p>\n<table bordered striped compact>\n", html.EscapeString(displayQuery))
	if bestVersion {
		cardTitle = "影视搜索结果（洗版订阅）"
		leadLine = fmt.Sprintf("关键词「%s」匹配前 %d 条结果，点击下方按钮一键添加洗版订阅：", displayQuery, limit)
		richHeader = fmt.Sprintf("<p><b>洗版订阅 · 影视搜索</b> · %s</p>\n<table bordered striped compact>\n", html.EscapeString(displayQuery))
	}

	lines := []string{leadLine, ""}
	var rich strings.Builder
	rich.WriteString(richHeader)

	var addRow []domain.ActionButton
	for i := 0; i < limit; i++ {
		m := displayItems[i]
		typeTag := "电影"
		typeCode := "m"
		tmdbPath := "movie"
		season := 0
		if m.Type == domain.MediaTypeTV {
			typeTag = "剧集"
			typeCode = "t"
			tmdbPath = "tv"
			season = 1
			if hints.hintSeason > 0 {
				season = hints.hintSeason
				typeTag = fmt.Sprintf("剧集 S%02d", season)
			}
		}
		yearPart := ""
		if strings.TrimSpace(m.Year) != "" {
			yearPart = " (" + strings.TrimSpace(m.Year) + ")"
		}
		votePart := ""
		richVote := "-"
		if m.VoteAverage > 0 {
			votePart = fmt.Sprintf(" · 评分 %.1f", m.VoteAverage)
			richVote = fmt.Sprintf("<b>%.1f</b>", m.VoteAverage)
		}
		idPart := ""
		titleHTML := "<b>" + html.EscapeString(truncateRunes(m.Title, 18)) + "</b>" + html.EscapeString(yearPart)
		if m.TMDBID > 0 {
			idPart = fmt.Sprintf(" · TMDB#%d", m.TMDBID)
			titleHTML = fmt.Sprintf(`<a href="https://www.themoviedb.org/%s/%d"><b>%s</b></a>%s`,
				tmdbPath, m.TMDBID, html.EscapeString(truncateRunes(m.Title, 18)), html.EscapeString(yearPart))
		}
		lines = append(lines, fmt.Sprintf("%d. %s%s\n   %s%s%s", i+1, m.Title, yearPart, typeTag, votePart, idPart))
		rich.WriteString(fmt.Sprintf("<tr><td><code>%d</code></td><td>%s</td><td><code>%s</code></td><td>%s</td></tr>\n",
			i+1, titleHTML, html.EscapeString(typeTag), richVote))
		if m.TMDBID > 0 {
			cbData := fmt.Sprintf("tg_add:%s:%d:%d", typeCode, m.TMDBID, season)
			if bestVersion {
				cbData += ":1"
			}
			addRow = append(addRow, domain.ActionButton{
				Text:         fmt.Sprintf("+ %d", i+1),
				CallbackData: cbData,
			})
		}
	}
	rich.WriteString("</table>")
	var buttons [][]domain.ActionButton
	if len(addRow) > 0 {
		buttons = append(buttons, addRow)
	}
	return rt.replyView(ctx, chatID, tgBotView{
		Title:    cardTitle,
		Text:     strings.Join(lines, "\n"),
		RichHTML: rich.String(),
		Buttons:  buttons,
	})
}

func (rt *tgBotRuntime) handleQuickSubscribeCallback(ctx context.Context, data string, from *notify.TelegramUser) (*notify.CallbackResponse, error) {
	if !rt.isAdmin(from) {
		return &notify.CallbackResponse{ToastText: "仅管理员可添加订阅", ShowAlert: true}, nil
	}
	parts := strings.Split(data, ":")
	if len(parts) < 4 {
		return &notify.CallbackResponse{ToastText: "无效的订阅参数"}, nil
	}
	if rt.deps.SubscribeChain == nil {
		return &notify.CallbackResponse{ToastText: "订阅引擎未就绪", ShowAlert: true}, nil
	}
	mtype := domain.MediaTypeMovie
	if parts[1] == "t" {
		mtype = domain.MediaTypeTV
	}
	tmdbID, err := strconv.Atoi(parts[2])
	season, _ := strconv.Atoi(parts[3])
	bestVersion := len(parts) >= 5 && strings.TrimSpace(parts[4]) == "1"
	if err != nil || tmdbID <= 0 {
		return &notify.CallbackResponse{ToastText: "无效的 TMDB ID"}, nil
	}
	if mtype == domain.MediaTypeTV && season <= 0 {
		season = 1
	}

	title := fmt.Sprintf("TMDB#%d", tmdbID)
	year := ""
	poster := ""
	backdrop := ""
	overview := ""
	vote := 0.0
	imdbID := ""
	if rt.deps.Metadata != nil {
		if scraped, derr := rt.deps.Metadata.Scrape(ctx, metadata.ScrapeQuery{
			TMDBID:    tmdbID,
			MediaType: mtype,
		}); derr == nil && scraped != nil && scraped.Media != nil {
			detail := scraped.Media
			if strings.TrimSpace(detail.Title) != "" {
				title = detail.Title
			}
			year = detail.Year
			poster = detail.PosterPath
			backdrop = detail.BackdropPath
			overview = detail.Overview
			vote = detail.VoteAverage
			imdbID = detail.IMDBID
		}
	}
	username := strings.TrimSpace(rt.deps.Superuser)
	if username == "" {
		username = "admin"
	}
	if from != nil && strings.TrimSpace(from.Username) != "" {
		username = strings.TrimSpace(from.Username)
	}
	rec := &chain.SubscribeRecord{
		Name:        title,
		Year:        year,
		Type:        mtype,
		TMDBID:      tmdbID,
		IMDBID:      imdbID,
		Season:      season,
		BestVersion: bestVersion,
		Poster:      poster,
		Backdrop:    backdrop,
		Description: overview,
		Vote:        vote,
		State:       "N",
		Username:    username,
	}
	isAdmin := rt.isAdmin(from)
	subID, err := rt.deps.SubscribeChain.AddSubscribe(ctx, rec, isAdmin, true)
	if err != nil {
		return &notify.CallbackResponse{ToastText: "添加订阅失败: " + truncateRunes(err.Error(), 60), ShowAlert: true}, nil
	}
	seasonDesc := ""
	if mtype == domain.MediaTypeTV && season > 0 {
		seasonDesc = fmt.Sprintf(" S%02d", season)
	}
	cleanTitle := html.UnescapeString(title)
	cardTitle := "订阅添加成功"
	modePart := ""
	typeCell := fmt.Sprintf("<code>%s</code> · <code>TMDB #%d</code>", html.EscapeString(string(mtype)), tmdbID)
	toastText := fmt.Sprintf("已添加订阅：%s%s (#%d)", truncateRunes(title, 16), seasonDesc, subID)
	if bestVersion {
		cardTitle = "订阅添加成功（洗版）"
		modePart = " · 洗版"
		typeCell = fmt.Sprintf("<code>%s · 洗版</code> · <code>TMDB #%d</code>", html.EscapeString(string(mtype)), tmdbID)
		toastText = fmt.Sprintf("已添加洗版订阅：%s%s (#%d)", truncateRunes(title, 14), seasonDesc, subID)
	}
	plain := fmt.Sprintf("片名：%s%s\n类型：%s%s · TMDB #%d\n订阅编号：#%d\n\n已加入订阅队列并触发首次搜索。", cleanTitle, seasonDesc, mtype, modePart, tmdbID, subID)
	rich := buildSimpleRichCard(
		cardTitle,
		[][2]string{
			{"片名", "<b>" + html.EscapeString(cleanTitle+seasonDesc) + "</b>"},
			{"类型", typeCell},
			{"订阅编号", fmt.Sprintf("<code>#%d</code>", subID)},
		},
		[]string{"已加入订阅队列并触发首次搜索。"},
		"",
	)
	return &notify.CallbackResponse{
		ToastText:       toastText,
		UpdateCard:      true,
		UpdatedTitle:    cardTitle,
		UpdatedText:     plain,
		UpdatedRichHTML: rich,
		Buttons: [][]domain.ActionButton{
			{{Text: "查看订阅", CallbackData: "tg_nav:sub"}},
		},
	}, nil
}

func (rt *tgBotRuntime) handleTransferRetryCallback(ctx context.Context, cb *notify.TelegramCallbackQuery, data string, from *notify.TelegramUser) (*notify.CallbackResponse, error) {
	if !rt.isAdmin(from) {
		return &notify.CallbackResponse{ToastText: "仅管理员可执行整理重试", ShowAlert: true}, nil
	}
	spec := strings.TrimSpace(strings.TrimPrefix(data, "tg_retry:"))
	nowStr := time.Now().Format("15:04:05")

	if spec == "" || spec == "job" || spec == "all" {
		if rt.deps.Scheduler == nil {
			return &notify.CallbackResponse{ToastText: "调度器未就绪，无法触发重新整理", ShowAlert: true}, nil
		}
		if err := rt.deps.Scheduler.TriggerAsync(scheduler.JobTransfer); err != nil {
			return &notify.CallbackResponse{ToastText: "触发失败: " + truncateRunes(err.Error(), 60), ShowAlert: true}, nil
		}
		return &notify.CallbackResponse{
			ToastText:    "已触发后台重新整理任务",
			UpdateCard:   true,
			UpdatedTitle: "🔄 已触发重新整理",
			UpdatedText:  fmt.Sprintf("已于 %s 触发后台下载文件整理任务，请留意最新入库通知。", nowStr),
			Buttons: [][]domain.ActionButton{
				{{Text: "🔄 再次触发整理", CallbackData: "tg_retry:job"}},
			},
		}, nil
	}

	if rt.deps.RetryTransferHistory == nil {
		return &notify.CallbackResponse{ToastText: "整理重试服务未就绪", ShowAlert: true}, nil
	}
	rawIDs := strings.Split(spec, ",")
	ids := make([]int64, 0, len(rawIDs))
	for _, tok := range rawIDs {
		if id, err := strconv.ParseInt(strings.TrimSpace(tok), 10, 64); err == nil && id > 0 {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return &notify.CallbackResponse{ToastText: "无效的整理历史编号"}, nil
	}

	var (
		queued    int
		skipped   int
		failed    int
		details   []string
		retryBtns [][]domain.ActionButton
	)
	for _, id := range ids {
		msg, err := rt.deps.RetryTransferHistory(ctx, id)
		if err != nil {
			failed++
			details = append(details, fmt.Sprintf("• #%d 失败：%s", id, err.Error()))
			continue
		}
		if strings.Contains(msg, "无需重试") {
			skipped++
			details = append(details, "• "+msg)
			continue
		}
		queued++
		details = append(details, "• "+msg)
	}
	if failed > 0 || queued > 0 {
		btnLabel := "🔄 再次重试"
		if len(ids) > 1 {
			btnLabel = fmt.Sprintf("🔄 再次重试 (%d)", len(ids))
		}
		retryBtns = [][]domain.ActionButton{
			{{Text: btnLabel, CallbackData: data}},
		}
	}

	toastMsg := fmt.Sprintf("已提交重试 %d 条", queued)
	if queued == 0 && skipped > 0 && failed == 0 {
		toastMsg = "对应记录已整理成功，无需重试"
	} else if failed > 0 {
		toastMsg = fmt.Sprintf("重试完成：成功入队 %d 条，失败 %d 条", queued, failed)
	}

	origText := ""
	if cb != nil && cb.Message != nil {
		origText = strings.TrimSpace(cb.Message.Text)
	}
	var cardLines []string
	if origText != "" {
		// 保留原失败卡片摘要（剔除之前附加的重试状态段避免重复堆叠）
		if idx := strings.Index(origText, "\n\n─── 重试状态"); idx >= 0 {
			origText = strings.TrimSpace(origText[:idx])
		}
		cardLines = append(cardLines, origText, "")
	}
	cardLines = append(cardLines, fmt.Sprintf("─── 重试状态 (%s) ───", nowStr))
	cardLines = append(cardLines, details...)

	title := "🔄 已发起整理重试"
	if queued == 0 && failed > 0 {
		title = "⚠️ 整理重试失败"
	} else if queued == 0 && skipped > 0 {
		title = "✅ 整理已完成"
	}
	return &notify.CallbackResponse{
		ToastText:    toastMsg,
		ShowAlert:    failed > 0 && queued == 0,
		UpdateCard:   true,
		UpdatedTitle: title,
		UpdatedText:  strings.Join(cardLines, "\n"),
		Buttons:      retryBtns,
	}, nil
}

func truncateRunes(s string, max int) string {
	s = strings.TrimSpace(s)
	if max <= 0 {
		return ""
	}
	rs := []rune(s)
	if len(rs) <= max {
		return s
	}
	if max <= 1 {
		return string(rs[:max])
	}
	return string(rs[:max-1]) + "…"
}

func formatBytesHuman(b int64) string {
	if b <= 0 {
		return "0 B"
	}
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit && exp < 4; n /= unit {
		div *= unit
		exp++
	}
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	return fmt.Sprintf("%.1f %s", float64(b)/float64(div), units[exp])
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
