package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const (
	defaultStreamingUA      = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	streamingItemCacheMax   = 3000
	streamingItemCacheTTL   = 12 * time.Hour
	tencentPageCtxCacheMax  = 256
	tencentPageCtxCacheTTL  = 30 * time.Minute
	defaultBilibiliBaseURL  = "https://api.bilibili.com"
	defaultTencentRPCURL    = "https://pbaccess.video.qq.com/trpc.universal_backend_service.page_server_rpc.PageServer/GetPageData?video_appid=1000005&vplatform=2"
	defaultTencentDetailURL = "https://node.video.qq.com/x/api/float_vinfo2"
	defaultMangguoBaseURL   = "https://pianku.api.mgtv.com"
)

// StreamingCachedItem 缓存内置流媒体探索条目元数据，供详情页自动绑定权威 TMDB/豆瓣信息与降级展示使用。
type StreamingCachedItem struct {
	Source     string
	MediaID    string
	Title      string
	CleanTitle string
	Year       string
	Type       domain.MediaType
	Season     int
	PosterPath string
	Overview   string
	Genres     []string
	DetailLink string
	VoteAvg    float64
}

type streamingChannelSpec struct {
	ID          string
	IntID       int
	MediaType   domain.MediaType
	IsAnimation bool
	Label       string
}

var (
	bilibiliChannels = map[string]streamingChannelSpec{
		"bangumi":     {IntID: 1, MediaType: domain.MediaTypeTV, IsAnimation: true, Label: "番剧"},
		"1":           {IntID: 1, MediaType: domain.MediaTypeTV, IsAnimation: true, Label: "番剧"},
		"movie":       {IntID: 2, MediaType: domain.MediaTypeMovie, IsAnimation: false, Label: "电影"},
		"2":           {IntID: 2, MediaType: domain.MediaTypeMovie, IsAnimation: false, Label: "电影"},
		"documentary": {IntID: 3, MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "纪录片"},
		"3":           {IntID: 3, MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "纪录片"},
		"guo":         {IntID: 4, MediaType: domain.MediaTypeTV, IsAnimation: true, Label: "国创"},
		"4":           {IntID: 4, MediaType: domain.MediaTypeTV, IsAnimation: true, Label: "国创"},
		"tv":          {IntID: 5, MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "电视剧"},
		"5":           {IntID: 5, MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "电视剧"},
		"variety":     {IntID: 7, MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "综艺"},
		"7":           {IntID: 7, MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "综艺"},
	}

	// 严禁接入腾讯视频 110755 短剧频道
	tencentBlockedChannels = map[string]struct{}{
		"110755":      {},
		"short_drama": {},
		"minidrama":   {},
	}

	tencentChannels = map[string]streamingChannelSpec{
		"tv":          {ID: "100113", MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "电视剧"},
		"100113":      {ID: "100113", MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "电视剧"},
		"movie":       {ID: "100173", MediaType: domain.MediaTypeMovie, IsAnimation: false, Label: "电影"},
		"100173":      {ID: "100173", MediaType: domain.MediaTypeMovie, IsAnimation: false, Label: "电影"},
		"anime":       {ID: "100119", MediaType: domain.MediaTypeTV, IsAnimation: true, Label: "动漫"},
		"100119":      {ID: "100119", MediaType: domain.MediaTypeTV, IsAnimation: true, Label: "动漫"},
		"variety":     {ID: "100109", MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "综艺"},
		"100109":      {ID: "100109", MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "综艺"},
		"documentary": {ID: "100105", MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "纪录片"},
		"100105":      {ID: "100105", MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "纪录片"},
		"children":    {ID: "100150", MediaType: domain.MediaTypeTV, IsAnimation: true, Label: "少儿"},
		"100150":      {ID: "100150", MediaType: domain.MediaTypeTV, IsAnimation: true, Label: "少儿"},
	}

	mangguoChannels = map[string]streamingChannelSpec{
		"variety":     {ID: "1", MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "综艺"},
		"1":           {ID: "1", MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "综艺"},
		"tv":          {ID: "2", MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "电视剧"},
		"2":           {ID: "2", MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "电视剧"},
		"movie":       {ID: "3", MediaType: domain.MediaTypeMovie, IsAnimation: false, Label: "电影"},
		"3":           {ID: "3", MediaType: domain.MediaTypeMovie, IsAnimation: false, Label: "电影"},
		"anime":       {ID: "50", MediaType: domain.MediaTypeTV, IsAnimation: true, Label: "动漫"},
		"50":          {ID: "50", MediaType: domain.MediaTypeTV, IsAnimation: true, Label: "动漫"},
		"documentary": {ID: "51", MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "纪录片"},
		"51":          {ID: "51", MediaType: domain.MediaTypeTV, IsAnimation: false, Label: "纪录片"},
		"children":    {ID: "10", MediaType: domain.MediaTypeTV, IsAnimation: true, Label: "少儿"},
		"10":          {ID: "10", MediaType: domain.MediaTypeTV, IsAnimation: true, Label: "少儿"},
	}

	aiComicShortMarkers  = []string{"动态漫", "漫剧", "沙雕动画", "ai漫"}
	animationTagMarkers  = []string{"动画", "番剧", "国创", "动漫", "少儿", "animation", "anime"}
	shortDramaTagMarkers = []string{
		"短剧", "微短剧", "竖屏短剧", "竖屏", "短片", "十分剧场", "动态漫", "漫剧", "short drama",
	}
	genericShortDramaMarkers = []string{
		"微短剧", "竖屏短剧", "抖音短剧", "快手短剧", "红果短剧", "小程序短剧",
		"精品短剧", "网络微短剧", "short drama", "micro-drama", "micro drama",
		"vertical drama", "短剧", "竖屏剧", "十分剧场",
	}
	reShortFilmToken = regexp.MustCompile(`(?:^|[\s/、，,|·])短片(?:$|[\s/、，,|·])`)
	reShortDramaPlot = regexp.MustCompile(
		`(?:霸总|霸道总裁|娇妻|甜妻|萌宝|奶爸|闪婚|替嫁|退婚|休夫|弃妃|毒妃|医妃|狂妃|世子妃|王妃又|` +
			`战神|龙王|神豪|赘婿|绑错系统|系统奖励|狂飙系统|签到系统|开局.{0,6}(?:奖励|无敌|觉醒|签到)|` +
			`炮灰|恶役女配|穿书|穿成.{0,6}(?:庶女|恶毒|炮灰|反派|后妈)|重生之|逆袭打脸|虐渣|团宠|真千金|假千金|` +
			`诱哄|偷吻|契约婚|年代当后妈|杀疯全|修仙归来|老祖归来|全族成帝|千古一帝|千古第[一二三]阳谋|` +
			`文盲修仙|突破炼气期|闯仙界|小孩哥.{0,6}拿捏|749局太子爷)`,
	)
	reStreamingLeadingBracketTag = regexp.MustCompile(`(?i)^\s*(?:[\[【(（]\s*(?:独播|自制|限免|VIP|会员|4K|超清|首播|热播|更新|出品)[^\]】)）]{0,8}[\]】)）]\s*)+`)
	rePlatformModifierBracket    = regexp.MustCompile(
		`(?i)\s*[\[【(（]\s*(?:` +
			`中配(?:版)?|国配(?:版)?|国语(?:版|配音)?|普通话(?:版)?|日语(?:版|配音)?|日配(?:版)?|` +
			`粤语(?:版|配音)?|英语(?:版|配音)?|原声(?:版)?|台配(?:版)?|闽南语(?:版)?|川渝(?:版|方言版)?|` +
			`方言(?:版)?|多语(?:版)?|双语(?:版)?|无修(?:版|改)?|未删减(?:版)?|纯享(?:版)?|精编(?:版)?|` +
			`加长(?:版)?|剪辑(?:版)?|特别剪辑(?:版)?|会员(?:版|Plus版|专享(?:版)?)?|竖屏(?:版)?|横屏(?:版)?|` +
			`动态漫(?:画)?|4K(?:版|修复(?:版)?|超清)?|超清(?:版)?|高清(?:版)?|合集(?:版)?|全集(?:版)?|限免|独播` +
			`)\s*[\]】)）]\s*`,
	)
	rePlatformTrailingModifier = regexp.MustCompile(
		`(?i)(?:[\s·\-—_:：]+|\b)(?:动态漫(?:画)?|精编版|纯享版|中配版|国配版|国语版|粤语版|日语版|普通话版|原声版|加长版|未删减版|合集版)\s*$`,
	)
	reExplicitCNSeason = regexp.MustCompile(`(?:[\s·\-—_:：]*|^)第\s*([0-9]{1,2}|[一二三四五六七八九十两]{1,3})\s*季`)
	reExplicitENSeason = regexp.MustCompile(`(?i)(?:[\s·\-—_:：]+)(?:Season\s*0?([1-9][0-9]?)|S0?([1-9][0-9]?))(?:\s|$)`)
	reTokenSplit       = regexp.MustCompile(`[,，、;/|\s]+`)
)

// StreamingDiscoverClient 封装国内三大内置流媒体探索源（哔哩哔哩、腾讯视频、芒果TV）。
// 国内官服接口默认直连（不走海外代理），避免版权锁区与额外转发延迟。
type StreamingDiscoverClient struct {
	httpClient       *http.Client
	bilibiliBaseURL  string
	tencentRPCURL    string
	tencentDetailURL string
	mangguoBaseURL   string

	itemCache      *ttlLRUCache[StreamingCachedItem]
	tencentCtxMu   sync.Mutex
	tencentPageCtx map[string]tencentPageCtxEntry
}

type tencentPageCtxEntry struct {
	ctx       map[string]any
	expiresAt time.Time
}

// NewStreamingDiscoverClient 创建内置流媒体探索客户端。
func NewStreamingDiscoverClient(httpClient *http.Client) *StreamingDiscoverClient {
	cli := httpClient
	if cli == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.Proxy = nil // 国内流媒体平台直连最稳，不经海外代理
		cli = &http.Client{
			Timeout:   15 * time.Second,
			Transport: tr,
		}
	}
	return &StreamingDiscoverClient{
		httpClient:       cli,
		bilibiliBaseURL:  defaultBilibiliBaseURL,
		tencentRPCURL:    defaultTencentRPCURL,
		tencentDetailURL: defaultTencentDetailURL,
		mangguoBaseURL:   defaultMangguoBaseURL,
		itemCache:        newTTLLRUCache[StreamingCachedItem](streamingItemCacheMax),
		tencentPageCtx:   make(map[string]tencentPageCtxEntry),
	}
}

// Close 停止底层 otter/v2 缓存的后台过期清理协程。
func (c *StreamingDiscoverClient) Close() {
	if c == nil {
		return
	}
	if c.itemCache != nil {
		c.itemCache.close()
	}
}

// IsShortDramaText 按标题、副标题/简介与标签判定是否为微短剧、动态漫或 AI 漫剧。
// 优先判定显式短剧标签/关键词（避免动漫频道标志绕过过滤），再应用动漫防误杀规则保护正规番剧/国创免受模糊剧情词误伤。
func IsShortDramaText(title, subtitle string, tags []string, isAnimation bool) bool {
	combined := strings.ToLower(strings.TrimSpace(title + " " + subtitle))
	for _, kw := range aiComicShortMarkers {
		if strings.Contains(combined, kw) {
			return true
		}
	}

	normTags := make([]string, 0, len(tags))
	for _, t := range tags {
		nt := strings.ToLower(strings.TrimSpace(t))
		if nt == "" {
			continue
		}
		normTags = append(normTags, nt)
		for _, kw := range aiComicShortMarkers {
			if strings.Contains(nt, kw) {
				return true
			}
		}
	}

	// 1. 显式短剧标签/关键词优先级最高：即使带动漫频道标志或动漫标签也必须拦截
	for _, nt := range normTags {
		for _, skw := range shortDramaTagMarkers {
			if skw == "短片" {
				continue
			}
			if nt == skw || strings.Contains(nt, skw) {
				return true
			}
		}
	}
	for _, kw := range genericShortDramaMarkers {
		if strings.Contains(combined, kw) {
			return true
		}
	}

	// 2. 动漫/番剧保护：阻断后续模糊规则（如“短片”标签与修仙/重生剧情词）误杀正规动漫
	hasAnimTag := isAnimation
	if !hasAnimTag {
		for _, nt := range normTags {
			for _, akw := range animationTagMarkers {
				if strings.Contains(nt, akw) {
					hasAnimTag = true
					break
				}
			}
			if hasAnimTag {
				break
			}
		}
	}
	if !hasAnimTag && strings.Contains(subtitle, "/") {
		segs := strings.Split(subtitle, "/")
		for i := 0; i < len(segs) && i < 4; i++ {
			lowSeg := strings.ToLower(strings.TrimSpace(segs[i]))
			for _, akw := range animationTagMarkers {
				if strings.Contains(lowSeg, akw) {
					hasAnimTag = true
					break
				}
			}
			if hasAnimTag {
				break
			}
		}
	}
	if hasAnimTag {
		return false
	}

	for _, nt := range normTags {
		if nt == "短片" {
			return true
		}
	}
	if reShortFilmToken.MatchString(subtitle) {
		return true
	}
	return reShortDramaPlot.MatchString(title + " " + subtitle)
}

// CleanStreamingDiscoverTitle 清洗流媒体平台修饰词（如「（中配）」「[独播]」「动态漫」）并提取显式季号。
func CleanStreamingDiscoverTitle(raw string) (cleanTitle string, season int) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", 0
	}
	s = reStreamingLeadingBracketTag.ReplaceAllString(s, "")
	s = rePlatformModifierBracket.ReplaceAllString(s, " ")
	s = rePlatformTrailingModifier.ReplaceAllString(s, "")
	s = strings.TrimSpace(s)

	if m := reExplicitCNSeason.FindStringSubmatchIndex(s); len(m) >= 4 {
		if parsed := parseSimpleCNNumber(s[m[2]:m[3]]); parsed > 0 {
			season = parsed
			s = strings.TrimSpace(s[:m[0]] + " " + s[m[1]:])
		}
	} else if m := reExplicitENSeason.FindStringSubmatchIndex(s); len(m) >= 6 {
		numStr := ""
		if m[2] >= 0 {
			numStr = s[m[2]:m[3]]
		} else if m[4] >= 0 {
			numStr = s[m[4]:m[5]]
		}
		if parsed, err := strconv.Atoi(numStr); err == nil && parsed > 0 {
			season = parsed
			s = strings.TrimSpace(s[:m[0]] + " " + s[m[1]:])
		}
	}
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return strings.TrimSpace(raw), season
	}
	return s, season
}

func parseSimpleCNNumber(raw string) int {
	raw = strings.TrimSpace(raw)
	if n, err := strconv.Atoi(raw); err == nil && n > 0 {
		return n
	}
	digitMap := map[rune]int{
		'一': 1, '二': 2, '两': 2, '三': 3, '四': 4, '五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
	}
	runes := []rune(raw)
	if len(runes) == 1 {
		if runes[0] == '十' {
			return 10
		}
		return digitMap[runes[0]]
	}
	if len(runes) == 2 && runes[0] == '十' {
		if v := digitMap[runes[1]]; v > 0 {
			return 10 + v
		}
	}
	if len(runes) == 2 && runes[1] == '十' {
		if v := digitMap[runes[0]]; v > 0 {
			return v * 10
		}
	}
	if len(runes) == 3 && runes[1] == '十' {
		a, b := digitMap[runes[0]], digitMap[runes[2]]
		if a > 0 && b > 0 {
			return a*10 + b
		}
	}
	return 0
}

func normalizeStreamingImageURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "//") {
		return "https:" + s
	}
	if strings.HasPrefix(s, "http://") {
		return "https://" + strings.TrimPrefix(s, "http://")
	}
	return s
}

func parseStreamingScore(raw any) float64 {
	switch v := raw.(type) {
	case float64:
		if v >= 0 && v <= 10 {
			return v
		}
	case int:
		f := float64(v)
		if f >= 0 && f <= 10 {
			return f
		}
	case string:
		s := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "分"))
		if f, err := strconv.ParseFloat(s, 64); err == nil && f >= 0 && f <= 10 {
			return f
		}
	}
	return 0
}

func cleanTokenList(raw any) []string {
	var rawParts []string
	switch v := raw.(type) {
	case []string:
		for _, item := range v {
			rawParts = append(rawParts, reTokenSplit.Split(strings.Trim(strings.TrimSpace(item), "[]（）()"), -1)...)
		}
	case []any:
		for _, item := range v {
			s := strings.TrimSpace(fmt.Sprint(item))
			if s == "" || s == "<nil>" {
				continue
			}
			rawParts = append(rawParts, reTokenSplit.Split(strings.Trim(s, "[]（）()"), -1)...)
		}
	case string:
		trimmed := strings.Trim(strings.TrimSpace(v), "[]（）()")
		if trimmed != "" {
			rawParts = reTokenSplit.Split(trimmed, -1)
		}
	}
	seen := make(map[string]struct{}, len(rawParts))
	out := make([]string, 0, len(rawParts))
	for _, p := range rawParts {
		tok := strings.Trim(strings.TrimSpace(p), "[]（）()\"'“”‘’")
		if tok == "" {
			continue
		}
		if _, dup := seen[tok]; dup {
			continue
		}
		seen[tok] = struct{}{}
		out = append(out, tok)
	}
	return out
}

func toString(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return strings.TrimSpace(x.String())
	default:
		s := strings.TrimSpace(fmt.Sprint(v))
		if s == "<nil>" {
			return ""
		}
		return s
	}
}

func (c *StreamingDiscoverClient) cacheItem(item StreamingCachedItem) {
	if c == nil || c.itemCache == nil || item.Source == "" || item.MediaID == "" {
		return
	}
	key := strings.ToLower(item.Source) + ":" + item.MediaID
	c.itemCache.set(key, item, streamingItemCacheTTL)
}

func (c *StreamingDiscoverClient) getCachedItem(source, mediaID string) (StreamingCachedItem, bool) {
	if c == nil || c.itemCache == nil {
		return StreamingCachedItem{}, false
	}
	key := strings.ToLower(strings.TrimSpace(source)) + ":" + strings.TrimSpace(mediaID)
	return c.itemCache.get(key)
}

func formatBilibiliYearParam(yearRaw string, seasonType int) (yearParam, releaseDateParam string) {
	raw := strings.TrimSpace(yearRaw)
	if raw == "" || raw == "-1" || strings.EqualFold(raw, "none") {
		return "-1", ""
	}
	if strings.HasPrefix(raw, "[") {
		if seasonType == 1 || seasonType == 4 {
			return raw, ""
		}
		return "-1", raw
	}
	if yr, err := strconv.Atoi(raw); err == nil && yr >= 1900 && yr <= 2199 {
		if seasonType == 1 || seasonType == 4 {
			return fmt.Sprintf("[%d,%d)", yr, yr+1), ""
		}
		return "-1", fmt.Sprintf("[%d-01-01 00:00:00,%d-12-31 23:59:59]", yr, yr)
	}
	return raw, ""
}

// DiscoverBilibili 拉取哔哩哔哩 PGC 索引榜单并转换为统一 DiscoverItem。
func (c *StreamingDiscoverClient) DiscoverBilibili(ctx context.Context, req DiscoverRequest) ([]DiscoverItem, error) {
	chKey := strings.ToLower(strings.TrimSpace(req.Channel))
	if chKey == "" {
		chKey = "bangumi"
	}
	spec, ok := bilibiliChannels[chKey]
	if !ok {
		spec = bilibiliChannels["bangumi"]
	}
	page := req.Page
	if page <= 0 {
		page = 1
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 30
	}
	if limit > 50 {
		limit = 50
	}
	order := strings.TrimSpace(req.SortBy)
	if order == "" {
		order = "2"
	}
	yearRaw := strings.TrimSpace(req.YearRaw)
	if yearRaw == "" && req.Year > 0 {
		yearRaw = strconv.Itoa(req.Year)
	}
	biliYear, biliReleaseDate := formatBilibiliYearParam(yearRaw, spec.IntID)

	q := url.Values{}
	q.Set("st", strconv.Itoa(spec.IntID))
	q.Set("season_type", strconv.Itoa(spec.IntID))
	q.Set("type", "1")
	q.Set("order", order)
	q.Set("area", defaultDashOne(req.Area))
	q.Set("style_id", defaultDashOne(req.StyleID))
	q.Set("season_version", defaultDashOne(req.SeasonVersion))
	q.Set("spoken_language_type", defaultDashOne(req.SpokenLanguage))
	q.Set("season_status", defaultDashOne(req.SeasonStatus))
	q.Set("is_finish", defaultDashOne(req.IsFinish))
	q.Set("copyright", defaultDashOne(req.Copyright))
	q.Set("sort", "0")
	q.Set("page", strconv.Itoa(page))
	q.Set("pagesize", strconv.Itoa(limit))
	q.Set("year", biliYear)
	if biliReleaseDate != "" {
		q.Set("release_date", biliReleaseDate)
	}

	endpoint := strings.TrimRight(c.bilibiliBaseURL, "/") + "/pgc/season/index/result?" + q.Encode()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("User-Agent", defaultStreamingUA)
	httpReq.Header.Set("Referer", "https://www.bilibili.com/")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("请求哔哩哔哩探索失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("哔哩哔哩返回异常状态 %d", resp.StatusCode)
	}

	var payload struct {
		Code    *int           `json:"code"`
		Message string         `json:"message"`
		Msg     string         `json:"msg"`
		Data    map[string]any `json:"data"`
		Result  map[string]any `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("解析哔哩哔哩响应失败: %w", err)
	}
	if err := validateStreamingBizCode("哔哩哔哩", payload.Code, []int{0}, payload.Message, payload.Msg); err != nil {
		return nil, err
	}
	container := payload.Data
	if container == nil {
		container = payload.Result
	}
	rawList, _ := container["list"].([]any)
	if len(rawList) == 0 {
		return []DiscoverItem{}, nil
	}

	items := make([]DiscoverItem, 0, len(rawList))
	for _, entry := range rawList {
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		itemID := toString(m["media_id"])
		if itemID == "" {
			itemID = toString(m["season_id"])
		}
		rawTitle := toString(m["title"])
		if itemID == "" || rawTitle == "" {
			continue
		}
		subTitle := toString(m["subTitle"])
		if subTitle == "" {
			subTitle = toString(m["subtitle"])
		}
		indexShow := toString(m["index_show"])
		var ovParts []string
		if subTitle != "" {
			ovParts = append(ovParts, subTitle)
		}
		if indexShow != "" {
			ovParts = append(ovParts, indexShow)
		}
		overview := SanitizePlainTextOverview(strings.Join(ovParts, " · "))

		if req.ExcludeShortDrama && IsShortDramaText(rawTitle, overview, nil, spec.IsAnimation) {
			continue
		}

		yearStr := extractYearStr(toString(m["release_date"]))
		if yearStr == "" {
			yearStr = extractYearStr(toString(m["pub_date"]))
		}
		if yearStr == "" {
			yearStr = extractYearStr(toString(m["first_ep_pub_time"]))
		}
		cleanTitle, season := CleanStreamingDiscoverTitle(rawTitle)
		if spec.MediaType != domain.MediaTypeTV {
			season = 0
		}
		poster := normalizeStreamingImageURL(toString(m["cover"]))
		score := parseStreamingScore(m["score"])
		link := toString(m["link"])
		if link == "" {
			link = fmt.Sprintf("https://www.bilibili.com/bangumi/media/md%s", itemID)
		}

		genres := []string{}
		if spec.Label != "" {
			genres = append(genres, spec.Label)
		}
		c.cacheItem(StreamingCachedItem{
			Source:     SourceBilibili,
			MediaID:    itemID,
			Title:      rawTitle,
			CleanTitle: cleanTitle,
			Year:       yearStr,
			Type:       spec.MediaType,
			Season:     season,
			PosterPath: poster,
			Overview:   overview,
			Genres:     genres,
			DetailLink: link,
			VoteAvg:    score,
		})

		items = append(items, DiscoverItem{
			Source:        SourceBilibili,
			Type:          spec.MediaType,
			Title:         rawTitle,
			Year:          yearStr,
			MediaID:       itemID,
			MediaIDPrefix: SourceBilibili,
			Season:        season,
			DetailLink:    link,
			CategoryLabel: spec.Label,
			PosterPath:    poster,
			Overview:      overview,
			VoteAverage:   score,
			Genres:        genres,
		})
	}
	return items, nil
}

func (c *StreamingDiscoverClient) getTencentPageContext(channelID, filterStr string, page int) map[string]any {
	if page <= 1 {
		return map[string]any{}
	}
	key := fmt.Sprintf("%s|%s|%d", channelID, filterStr, page)
	now := time.Now()
	c.tencentCtxMu.Lock()
	defer c.tencentCtxMu.Unlock()
	if entry, ok := c.tencentPageCtx[key]; ok && now.Before(entry.expiresAt) {
		cloned := make(map[string]any, len(entry.ctx))
		for k, v := range entry.ctx {
			cloned[k] = v
		}
		return cloned
	}
	return map[string]any{"page_index": strconv.Itoa(page - 1)}
}

func (c *StreamingDiscoverClient) saveTencentNextPageContext(channelID, filterStr string, nextPage int, nextCtx map[string]any) {
	if len(nextCtx) == 0 {
		return
	}
	key := fmt.Sprintf("%s|%s|%d", channelID, filterStr, nextPage)
	cloned := make(map[string]any, len(nextCtx))
	for k, v := range nextCtx {
		cloned[k] = v
	}
	now := time.Now()
	c.tencentCtxMu.Lock()
	defer c.tencentCtxMu.Unlock()
	if len(c.tencentPageCtx) >= tencentPageCtxCacheMax {
		for k, v := range c.tencentPageCtx {
			if now.After(v.expiresAt) || len(c.tencentPageCtx) >= tencentPageCtxCacheMax {
				delete(c.tencentPageCtx, k)
				if len(c.tencentPageCtx) < tencentPageCtxCacheMax/2 {
					break
				}
			}
		}
	}
	c.tencentPageCtx[key] = tencentPageCtxEntry{
		ctx:       cloned,
		expiresAt: now.Add(tencentPageCtxCacheTTL),
	}
}

// DiscoverTencentVideo 拉取腾讯视频频道页榜单（严禁短剧频道 110755）并转换为统一 DiscoverItem。
func (c *StreamingDiscoverClient) DiscoverTencentVideo(ctx context.Context, req DiscoverRequest) ([]DiscoverItem, error) {
	chKey := strings.ToLower(strings.TrimSpace(req.Channel))
	if chKey == "" {
		chKey = "tv"
	}
	if _, blocked := tencentBlockedChannels[chKey]; blocked {
		return []DiscoverItem{}, nil
	}
	spec, ok := tencentChannels[chKey]
	if !ok {
		return []DiscoverItem{}, nil
	}

	sortVal := strings.TrimSpace(req.SortBy)
	if sortVal == "" {
		sortVal = "75"
	}
	yearVal := strings.TrimSpace(req.YearRaw)
	if yearVal == "" && req.Year > 0 {
		yearVal = strconv.Itoa(req.Year)
	}
	filterStr := fmt.Sprintf(
		"sort=%s&itype=%s&iarea=%s&iyear=%s&ipay=%s",
		sortVal,
		defaultDashOne(req.Kind),
		defaultDashOne(req.Area),
		defaultDashOne(yearVal),
		defaultDashOne(req.PayType),
	)

	page := req.Page
	if page <= 0 {
		page = 1
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 30
	}

	bodyMap := map[string]any{
		"page_params": map[string]any{
			"channel_id":    spec.ID,
			"filter_params": filterStr,
			"page_type":     "channel_operation",
			"page_id":       "channel_list_second_page",
		},
		"page_context": c.getTencentPageContext(spec.ID, filterStr, page),
	}
	bodyBytes, _ := json.Marshal(bodyMap)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.tencentRPCURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("User-Agent", defaultStreamingUA)
	httpReq.Header.Set("Referer", "https://v.qq.com/")
	httpReq.Header.Set("Origin", "https://v.qq.com")
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("请求腾讯视频探索失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("腾讯视频返回异常状态 %d", resp.StatusCode)
	}

	var payload struct {
		Ret     *int   `json:"ret"`
		Code    *int   `json:"code"`
		ErrCode *int   `json:"errcode"`
		Msg     string `json:"msg"`
		Message string `json:"message"`
		Data    struct {
			NextPageContext map[string]any `json:"next_page_context"`
			ModuleListDatas []struct {
				ModuleDatas []struct {
					ItemDataLists struct {
						ItemDatas []struct {
							ItemID     any            `json:"item_id"`
							ItemType   any            `json:"item_type"`
							ItemParams map[string]any `json:"item_params"`
						} `json:"item_datas"`
					} `json:"item_data_lists"`
				} `json:"module_datas"`
			} `json:"module_list_datas"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 6*1024*1024)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("解析腾讯视频响应失败: %w", err)
	}
	if err := validateStreamingBizCode("腾讯视频", firstNonNilInt(payload.Ret, payload.Code, payload.ErrCode), []int{0}, payload.Msg, payload.Message); err != nil {
		return nil, err
	}
	if len(payload.Data.NextPageContext) > 0 {
		c.saveTencentNextPageContext(spec.ID, filterStr, page+1, payload.Data.NextPageContext)
	}

	items := make([]DiscoverItem, 0, limit)
	seen := make(map[string]struct{}, limit)
	for _, modList := range payload.Data.ModuleListDatas {
		for _, mod := range modList.ModuleDatas {
			for _, entry := range mod.ItemDataLists.ItemDatas {
				p := entry.ItemParams
				if p == nil {
					continue
				}
				cid := toString(p["cid"])
				if cid == "" {
					cid = toString(entry.ItemID)
				}
				rawTitle := toString(p["title"])
				if rawTitle == "" {
					rawTitle = toString(p["mz_title"])
				}
				if cid == "" || rawTitle == "" {
					continue
				}
				if _, dup := seen[cid]; dup {
					continue
				}
				seen[cid] = struct{}{}

				secondTitle := toString(p["second_title"])
				timelong := toString(p["timelong"])
				var ovParts []string
				if secondTitle != "" {
					ovParts = append(ovParts, secondTitle)
				}
				if timelong != "" {
					ovParts = append(ovParts, timelong)
				}
				overview := SanitizePlainTextOverview(strings.Join(ovParts, " · "))

				areaTag := toString(p["area_name"])
				if areaTag == "" {
					areaTag = toString(p["areaName"])
				}
				genreTags := cleanTokenList([]string{areaTag, toString(p["main_genre"]), toString(p["sub_genre"])})

				if req.ExcludeShortDrama && IsShortDramaText(rawTitle, overview, genreTags, spec.IsAnimation) {
					continue
				}

				yearStr := extractYearStr(toString(p["year"]))
				if yearStr == "" {
					yearStr = extractYearStr(toString(p["publish_date"]))
				}
				cleanTitle, season := CleanStreamingDiscoverTitle(rawTitle)
				if spec.MediaType != domain.MediaTypeTV {
					season = 0
				}
				poster := normalizeStreamingImageURL(firstNonEmptyStr(
					toString(p["new_pic_vt"]),
					toString(p["pic_vertial"]),
					toString(p["new_pic_hz"]),
				))
				score := parseStreamingScore(p["opinion_score"])
				if score == 0 {
					score = parseStreamingScore(p["uni_score"])
				}
				actorRaw := p["leading_actor"]
				if actorRaw == nil || toString(actorRaw) == "" {
					actorRaw = p["sub_title"]
				}
				actorNames := cleanTokenList(actorRaw)
				var actors []map[string]string
				for _, a := range actorNames {
					actors = append(actors, map[string]string{"name": a})
				}
				detailLink := fmt.Sprintf("https://v.qq.com/x/cover/%s.html", cid)

				c.cacheItem(StreamingCachedItem{
					Source:     SourceTencentVideo,
					MediaID:    cid,
					Title:      rawTitle,
					CleanTitle: cleanTitle,
					Year:       yearStr,
					Type:       spec.MediaType,
					Season:     season,
					PosterPath: poster,
					Overview:   overview,
					Genres:     genreTags,
					DetailLink: detailLink,
					VoteAvg:    score,
				})

				items = append(items, DiscoverItem{
					Source:        SourceTencentVideo,
					Type:          spec.MediaType,
					Title:         rawTitle,
					Year:          yearStr,
					MediaID:       cid,
					MediaIDPrefix: SourceTencentVideo,
					Season:        season,
					DetailLink:    detailLink,
					CategoryLabel: spec.Label,
					PosterPath:    poster,
					Overview:      overview,
					VoteAverage:   score,
					Genres:        genreTags,
					Actors:        actors,
				})
				if len(items) >= limit {
					return items, nil
				}
			}
		}
	}
	return items, nil
}

// DiscoverMangguo 拉取芒果TV片库榜单并转换为统一 DiscoverItem。
func (c *StreamingDiscoverClient) DiscoverMangguo(ctx context.Context, req DiscoverRequest) ([]DiscoverItem, error) {
	chKey := strings.ToLower(strings.TrimSpace(req.Channel))
	if chKey == "" {
		chKey = "tv"
	}
	spec, ok := mangguoChannels[chKey]
	if !ok {
		spec = mangguoChannels["tv"]
	}

	page := req.Page
	if page <= 0 {
		page = 1
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 30
	}
	if limit > 80 {
		limit = 80
	}
	sortVal := strings.TrimSpace(req.SortBy)
	if sortVal == "" {
		sortVal = "c2"
	}
	yearVal := strings.TrimSpace(req.YearRaw)
	if yearVal == "" && req.Year > 0 {
		yearVal = strconv.Itoa(req.Year)
	}
	if yearVal == "" {
		yearVal = "all"
	}

	q := url.Values{}
	q.Set("allowedRC", "1")
	q.Set("platform", "pcweb")
	q.Set("channelId", spec.ID)
	q.Set("pn", strconv.Itoa(page))
	q.Set("pc", strconv.Itoa(limit))
	q.Set("hudong", "1")
	q.Set("_support", "10000000")
	q.Set("kind", defaultOr(req.Kind, "a1"))
	q.Set("area", defaultOr(req.Area, "a1"))
	q.Set("year", yearVal)
	q.Set("chargeInfo", defaultOr(req.PayType, "a1"))
	q.Set("sort", sortVal)

	endpoint := strings.TrimRight(c.mangguoBaseURL, "/") + "/rider/list/pcweb/v3?" + q.Encode()
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("User-Agent", defaultStreamingUA)
	httpReq.Header.Set("Referer", "https://www.mgtv.com/")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("请求芒果TV探索失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("芒果TV返回异常状态 %d", resp.StatusCode)
	}

	var payload struct {
		Code    *int   `json:"code"`
		Msg     string `json:"msg"`
		Message string `json:"message"`
		Data    struct {
			HitDocs []map[string]any `json:"hitDocs"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4*1024*1024)).Decode(&payload); err != nil {
		return nil, fmt.Errorf("解析芒果TV响应失败: %w", err)
	}
	if err := validateStreamingBizCode("芒果TV", payload.Code, []int{200, 0}, payload.Msg, payload.Message); err != nil {
		return nil, err
	}

	items := make([]DiscoverItem, 0, len(payload.Data.HitDocs))
	for _, doc := range payload.Data.HitDocs {
		clipID := toString(doc["clipId"])
		if clipID == "" {
			clipID = toString(doc["playPartId"])
		}
		rawTitle := toString(doc["title"])
		if clipID == "" || rawTitle == "" {
			continue
		}
		story := toString(doc["story"])
		subtitle := toString(doc["subtitle"])
		updateInfo := toString(doc["updateInfo"])
		overview := SanitizePlainTextOverview(story)
		if overview == "" {
			var ovParts []string
			if subtitle != "" {
				ovParts = append(ovParts, subtitle)
			}
			if updateInfo != "" {
				ovParts = append(ovParts, updateInfo)
			}
			overview = SanitizePlainTextOverview(strings.Join(ovParts, " · "))
		}

		kindTags := cleanTokenList(doc["kind"])
		if req.ExcludeShortDrama {
			if IsShortDramaText(rawTitle, story+" "+subtitle, kindTags, spec.IsAnimation) {
				continue
			}
			// 芒果TV 电视剧频道买量微短剧通常缺失主演 subtitle 与 leader 字段，正剧与芒果自制保留
			_, hasSubtitleKey := doc["subtitle"]
			if spec.ID == "2" && hasSubtitleKey && subtitle == "" && toString(doc["leader"]) == "" && !containsStr(kindTags, "芒果出品") {
				continue
			}
		}

		yearStr := extractYearStr(toString(doc["year"]))
		if yearStr == "" {
			yearStr = extractYearStr(toString(doc["releaseTime"]))
		}
		cleanTitle, season := CleanStreamingDiscoverTitle(rawTitle)
		if spec.MediaType != domain.MediaTypeTV {
			season = 0
		}
		poster := normalizeStreamingImageURL(toString(doc["img"]))
		score := parseStreamingScore(doc["zhihuScore"])
		if score == 0 {
			score = parseStreamingScore(doc["score"])
		}
		actorNames := cleanTokenList(doc["leader"])
		if len(actorNames) == 0 && subtitle != "" && strings.ContainsAny(subtitle, ",，、") {
			actorNames = cleanTokenList(subtitle)
		}
		var actors []map[string]string
		for _, a := range actorNames {
			actors = append(actors, map[string]string{"name": a})
		}
		detailLink := fmt.Sprintf("https://www.mgtv.com/h/%s.html", clipID)

		c.cacheItem(StreamingCachedItem{
			Source:     SourceMangguo,
			MediaID:    clipID,
			Title:      rawTitle,
			CleanTitle: cleanTitle,
			Year:       yearStr,
			Type:       spec.MediaType,
			Season:     season,
			PosterPath: poster,
			Overview:   overview,
			Genres:     kindTags,
			DetailLink: detailLink,
			VoteAvg:    score,
		})

		items = append(items, DiscoverItem{
			Source:        SourceMangguo,
			Type:          spec.MediaType,
			Title:         rawTitle,
			Year:          yearStr,
			MediaID:       clipID,
			MediaIDPrefix: SourceMangguo,
			Season:        season,
			DetailLink:    detailLink,
			CategoryLabel: spec.Label,
			PosterPath:    poster,
			Overview:      overview,
			VoteAverage:   score,
			Genres:        kindTags,
			Actors:        actors,
		})
	}
	return items, nil
}

// ResolveItem 按 source + mediaID 查缓存，未命中时回查 B 站 / 腾讯视频详情接口。
func (c *StreamingDiscoverClient) ResolveItem(ctx context.Context, source, mediaID string) (StreamingCachedItem, bool) {
	src := strings.ToLower(strings.TrimSpace(source))
	id := strings.TrimSpace(mediaID)
	if src == "" || id == "" {
		return StreamingCachedItem{}, false
	}
	if cached, ok := c.getCachedItem(src, id); ok {
		return cached, true
	}

	switch src {
	case SourceBilibili:
		endpoint := strings.TrimRight(c.bilibiliBaseURL, "/") + "/pgc/review/user?media_id=" + url.QueryEscape(id)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return StreamingCachedItem{}, false
		}
		req.Header.Set("User-Agent", defaultStreamingUA)
		req.Header.Set("Referer", "https://www.bilibili.com/")
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return StreamingCachedItem{}, false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return StreamingCachedItem{}, false
		}
		var payload struct {
			Code   *int `json:"code"`
			Result struct {
				Media map[string]any `json:"media"`
			} `json:"result"`
			Data struct {
				Media map[string]any `json:"media"`
			} `json:"data"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1024*1024)).Decode(&payload); err != nil {
			return StreamingCachedItem{}, false
		}
		if payload.Code != nil && *payload.Code != 0 {
			return StreamingCachedItem{}, false
		}
		media := payload.Result.Media
		if media == nil {
			media = payload.Data.Media
		}
		if media == nil {
			return StreamingCachedItem{}, false
		}
		title := toString(media["title"])
		if title == "" {
			return StreamingCachedItem{}, false
		}
		mtype := domain.MediaTypeTV
		if toString(media["type"]) == "2" || strings.Contains(toString(media["type_name"]), "电影") {
			mtype = domain.MediaTypeMovie
		}
		yearStr := extractYearStr(toString(media["year"]))
		if pub, ok := media["publish"].(map[string]any); ok && yearStr == "" {
			yearStr = extractYearStr(firstNonEmptyStr(toString(pub["pub_date"]), toString(pub["release_date_show"])))
		}
		cleanTitle, season := CleanStreamingDiscoverTitle(title)
		if mtype != domain.MediaTypeTV {
			season = 0
		}
		item := StreamingCachedItem{
			Source:     SourceBilibili,
			MediaID:    id,
			Title:      title,
			CleanTitle: cleanTitle,
			Year:       yearStr,
			Type:       mtype,
			Season:     season,
			PosterPath: normalizeStreamingImageURL(toString(media["cover"])),
			DetailLink: fmt.Sprintf("https://www.bilibili.com/bangumi/media/md%s", id),
		}
		c.cacheItem(item)
		return item, true

	case SourceTencentVideo:
		endpoint := c.tencentDetailURL + "?cid=" + url.QueryEscape(id)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return StreamingCachedItem{}, false
		}
		req.Header.Set("User-Agent", defaultStreamingUA)
		req.Header.Set("Referer", "https://v.qq.com/")
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return StreamingCachedItem{}, false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return StreamingCachedItem{}, false
		}
		rawBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
		if err != nil {
			return StreamingCachedItem{}, false
		}
		cleaned := strings.TrimSpace(string(rawBytes))
		cleaned = strings.TrimPrefix(cleaned, "QZOutputJson=")
		cleaned = strings.TrimSpace(strings.TrimSuffix(cleaned, ";"))
		var parsed map[string]any
		if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil {
			return StreamingCachedItem{}, false
		}
		cover := parsed
		if cObj, ok := parsed["c"].(map[string]any); ok {
			cover = cObj
		}
		title := toString(cover["title"])
		if title == "" {
			return StreamingCachedItem{}, false
		}
		mtype := domain.MediaTypeTV
		if toString(cover["type"]) == "1" {
			mtype = domain.MediaTypeMovie
		}
		cleanTitle, season := CleanStreamingDiscoverTitle(title)
		if mtype != domain.MediaTypeTV {
			season = 0
		}
		item := StreamingCachedItem{
			Source:     SourceTencentVideo,
			MediaID:    id,
			Title:      title,
			CleanTitle: cleanTitle,
			Year:       extractYearStr(toString(cover["year"])),
			Type:       mtype,
			Season:     season,
			PosterPath: normalizeStreamingImageURL(toString(cover["pic"])),
			DetailLink: fmt.Sprintf("https://v.qq.com/x/cover/%s.html", id),
		}
		c.cacheItem(item)
		return item, true
	}
	return StreamingCachedItem{}, false
}

func defaultDashOne(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "-1"
	}
	return s
}

func defaultOr(raw, fallback string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return fallback
	}
	return s
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func containsStr(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}

func firstNonNilInt(ptrs ...*int) *int {
	for _, p := range ptrs {
		if p != nil {
			return p
		}
	}
	return nil
}

// validateStreamingBizCode 校验流媒体上游 JSON 业务状态码；
// codePtr 为 nil 时兼容未提供 code 字段的旧单测 fixture；非 nil 且不在 okCodes 中时返回含 code/message 的错误。
func validateStreamingBizCode(platform string, codePtr *int, okCodes []int, msgs ...string) error {
	if codePtr == nil {
		return nil
	}
	code := *codePtr
	for _, ok := range okCodes {
		if code == ok {
			return nil
		}
	}
	msg := firstNonEmptyStr(msgs...)
	if msg != "" {
		if runes := []rune(msg); len(runes) > 160 {
			msg = string(runes[:160]) + "..."
		}
		return fmt.Errorf("%s返回业务错误(code=%d): %s", platform, code, msg)
	}
	return fmt.Errorf("%s返回业务错误(code=%d)", platform, code)
}
