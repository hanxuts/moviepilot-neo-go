package indexer

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const maxRSSBodyBytes = 8 * 1024 * 1024

// ErrRSSBodyTooLarge 表示站点 RSS 响应体超过 8MiB 上限，禁止静默截断。
var ErrRSSBodyTooLarge = errors.New("RSS 响应体超过 8MiB 上限")

type rssConditionalEntry struct {
	etag         string
	lastModified string
	items        []domain.TorrentInfo
}

var (
	rssCondMu    sync.RWMutex
	rssCondCache = make(map[string]rssConditionalEntry)
)

func rssConditionalCacheKey(site *ResolvedSite, rssURL, ua string) string {
	cookieSum := sha256.Sum256([]byte(strings.TrimSpace(site.Runtime.Cookie)))
	raw := fmt.Sprintf("%d\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s",
		site.Runtime.ID,
		strings.TrimSpace(site.Runtime.Name),
		strings.ToLower(strings.TrimSpace(site.Runtime.Domain)),
		strings.TrimSpace(site.Runtime.URL),
		rssURL,
		ua,
		hex.EncodeToString(cookieSum[:]),
	)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func cloneTorrentItems(src []domain.TorrentInfo) []domain.TorrentInfo {
	cp := make([]domain.TorrentInfo, len(src))
	copy(cp, src)
	for i := range cp {
		if len(cp[i].Labels) > 0 {
			cp[i].Labels = append([]string(nil), cp[i].Labels...)
		}
	}
	return cp
}

// FetchSiteRSS 拉取并解析单个站点的 RSS/Atom 订阅源（自动携带站点 Cookie/UA/Referer，防御 HTML 登录页误解析）。
func FetchSiteRSS(ctx context.Context, client *http.Client, site *ResolvedSite) ([]domain.TorrentInfo, error) {
	if site == nil {
		return nil, fmt.Errorf("站点为空")
	}
	rssURL := strings.TrimSpace(site.Runtime.RSS)
	if rssURL == "" {
		return nil, nil
	}
	lowerURL := strings.ToLower(rssURL)
	if !strings.HasPrefix(lowerURL, "http://") && !strings.HasPrefix(lowerURL, "https://") {
		return nil, fmt.Errorf("站点 %s RSS 地址配置无效(%q)，请在站点编辑中填写完整 http(s):// RSS 链接或清空", site.Runtime.Name, rssURL)
	}
	if parsedURL, perr := url.Parse(rssURL); perr != nil || strings.TrimSpace(parsedURL.Host) == "" {
		return nil, fmt.Errorf("站点 %s RSS 地址配置无效(%q)，请在站点编辑中填写完整 http(s):// RSS 链接或清空", site.Runtime.Name, rssURL)
	}
	reqCtx, cancel := context.WithTimeout(ctx, SiteRequestTimeout(site))
	defer cancel()
	if client == nil {
		client = &http.Client{}
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rssURL, nil)
	if err != nil {
		return nil, err
	}
	ua := strings.TrimSpace(site.Runtime.UA)
	if ua == "" {
		ua = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "application/rss+xml, application/atom+xml, application/xml, text/xml;q=0.9, */*;q=0.8")
	if cookie := strings.TrimSpace(site.Runtime.Cookie); cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	if ref := strings.TrimSpace(site.Runtime.URL); ref != "" {
		req.Header.Set("Referer", ref)
	}
	// 条件请求（ETag / Last-Modified）：缓存键严格绑定 SiteID/Name/Domain/URL/Cookie 摘要/UA，严禁跨站点复用条目与凭据
	condKey := rssConditionalCacheKey(site, rssURL, ua)
	rssCondMu.RLock()
	condEnt, hasCond := rssCondCache[condKey]
	rssCondMu.RUnlock()
	if hasCond {
		if condEnt.etag != "" {
			req.Header.Set("If-None-Match", condEnt.etag)
		}
		if condEnt.lastModified != "" {
			req.Header.Set("If-Modified-Since", condEnt.lastModified)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified && hasCond {
		return cloneTorrentItems(condEnt.items), nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// 403/503 可能是 Cloudflare 防护质询页而非真实 Cookie/Passkey 鉴权失效，需先识别再分类
		if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusServiceUnavailable {
			errSnippet, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
			if IsCloudflareChallenge(resp.StatusCode, resp.Header, string(errSnippet)) {
				return nil, fmt.Errorf("站点 %s RSS 触发 Cloudflare 质询（HTTP %d）", site.Runtime.Name, resp.StatusCode)
			}
		}
		return nil, &HTTPStatusError{
			StatusCode: resp.StatusCode,
			Message:    fmt.Sprintf("站点 %s RSS 返回 HTTP %d", site.Runtime.Name, resp.StatusCode),
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxRSSBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxRSSBodyBytes {
		return nil, fmt.Errorf("站点 %s %w", site.Runtime.Name, ErrRSSBodyTooLarge)
	}
	body = decodeXMLBytesToUTF8(body, resp.Header.Get("Content-Type"), site.Def.Encoding)
	headLen := len(body)
	if headLen > 512 {
		headLen = 512
	}
	headLower := strings.ToLower(string(bytes.TrimSpace(body[:headLen])))
	isFeed := strings.Contains(headLower, "<rss") || strings.Contains(headLower, "<feed")
	if !isFeed {
		bodyStr := string(body)
		if resp.Request != nil && IsLoginRedirectURL(resp.Request.URL) {
			return nil, fmt.Errorf("站点 %s RSS 重定向至登录页，Cookie 可能已失效", site.Runtime.Name)
		}
		isHTML := strings.HasPrefix(headLower, "<!doctype html") || strings.HasPrefix(headLower, "<html")
		if isHTML {
			if hasCloudflareChallengeSignals(resp.Header, bodyStr) {
				return nil, fmt.Errorf("站点 %s RSS 触发 Cloudflare 质询页面", site.Runtime.Name)
			}
			if looksLikeLoginRedirect(bodyStr) {
				return nil, fmt.Errorf("站点 %s RSS 返回登录页，Cookie 可能已失效", site.Runtime.Name)
			}
			return nil, fmt.Errorf("站点 %s RSS 返回异常 HTML 页面（可能正在维护或被网关拦截）", site.Runtime.Name)
		}
		if looksLikeLoginRedirect(bodyStr) {
			return nil, fmt.Errorf("站点 %s RSS 返回登录页，Cookie 可能已失效", site.Runtime.Name)
		}
	}
	items, perr := ParseRSSStreamWithURL(bytes.NewReader(body), site, rssURL)
	if perr == nil {
		etag := strings.TrimSpace(resp.Header.Get("ETag"))
		lm := strings.TrimSpace(resp.Header.Get("Last-Modified"))
		if etag != "" || lm != "" {
			cp := cloneTorrentItems(items)
			rssCondMu.Lock()
			if len(rssCondCache) > 256 {
				clear(rssCondCache)
			}
			rssCondCache[condKey] = rssConditionalEntry{etag: etag, lastModified: lm, items: cp}
			rssCondMu.Unlock()
		}
	}
	return items, perr
}

// ParseRSSStream 流式解析 RSS 2.0 与 Atom 源，严格锁定条目直接子元素深度（depth == 2），
// 防止嵌套 <source><title> 或 <media:group><title> 污染主标题与链接，并按站点 RSS URL 开关执行标题/简介/标签/时间规范化。
func ParseRSSStream(r io.Reader, site *ResolvedSite) ([]domain.TorrentInfo, error) {
	rssURL := ""
	if site != nil {
		rssURL = strings.TrimSpace(site.Runtime.RSS)
	}
	return ParseRSSStreamWithURL(r, site, rssURL)
}

// ParseRSSStreamWithURL 流式解析 RSS 2.0 与 Atom 源，并结合传入 rssURL 查询参数规范化标题、简介、标签、体积与发布时间。
func ParseRSSStreamWithURL(r io.Reader, site *ResolvedSite, rssURL string) ([]domain.TorrentInfo, error) {
	flags := parseRSSURLFlags(rssURL)
	if site != nil && !flags.isTTG {
		dom := strings.ToLower(strings.TrimSpace(site.Runtime.Domain))
		if dom == "" {
			dom = strings.ToLower(strings.TrimSpace(site.Def.Domain))
		}
		if strings.Contains(dom, "totheglory") {
			flags.isTTG = true
		}
	}
	dec := xml.NewDecoder(r)
	dec.Strict = false
	dec.CharsetReader = xmlCharsetReader

	var (
		items             []domain.TorrentInfo
		inItem            bool
		itemDepth         int // 相对当前 <item>/<entry> 的嵌套深度：item 自身为 1，直接子元素为 2，嵌套子元素（如 <source>/<torrent>）>= 3
		currentTag        string
		currentParent     string
		captureNestedText bool
		tagStack          []string
		cur               domain.TorrentInfo
		promoState        rssPromoState
		textBuf           strings.Builder
	)

	resetItem := func() {
		promoState = rssPromoState{}
		if site != nil {
			cur = baseTorrentMeta(site)
			// RSS 源本身通常不含促销字段，初始化为「未知」避免在通知中把实际免费种误报为「普通」，
			// 同时保留保守系数 DownloadVolumeFactor=1.0 防止绕过免费过滤规则。
			cur.Freeleech = "未知"
		} else {
			cur = domain.TorrentInfo{
				DownloadVolumeFactor: 1.0,
				UploadVolumeFactor:   1.0,
				Freeleech:            "未知",
			}
		}
	}

	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return items, err
		}

		switch t := tok.(type) {
		case xml.StartElement:
			local := strings.ToLower(t.Name.Local)
			if !inItem && (local == "item" || local == "entry") {
				inItem = true
				itemDepth = 1
				tagStack = []string{local}
				resetItem()
				continue
			}
			if !inItem {
				continue
			}

			itemDepth++
			if len(tagStack) > 0 {
				currentParent = tagStack[len(tagStack)-1]
			}
			tagStack = append(tagStack, local)
			if itemDepth == 2 {
				currentTag = local
				textBuf.Reset()
				captureNestedText = local == "description" || local == "summary" || local == "title"
			} else if captureNestedText {
				// 处于 <description>/<summary>/<title> 嵌套 XHTML 内部：保留前文并不覆盖外层 currentTag
				if local == "br" || local == "p" || local == "div" || local == "li" {
					if curStr := textBuf.String(); len(curStr) > 0 && !strings.HasSuffix(curStr, " ") && !strings.HasSuffix(curStr, "\n") && !strings.HasSuffix(curStr, "\t") {
						textBuf.WriteByte(' ')
					}
				}
			} else {
				currentTag = local
				textBuf.Reset()
			}

			// 仅在直接子元素（depth == 2）处理 <enclosure> 与 Atom <link href="..."/>
			if itemDepth == 2 {
				switch local {
				case "enclosure":
					for _, attr := range t.Attr {
						switch strings.ToLower(attr.Name.Local) {
						case "url":
							if cur.Enclosure == "" {
								cur.Enclosure = strings.TrimSpace(attr.Value)
							}
						case "length":
							if sz := jsonInt64(attr.Value); sz > 0 && cur.Size == 0 {
								cur.Size = sz
							}
						}
					}
				case "link":
					var href, rel, typ string
					for _, attr := range t.Attr {
						switch strings.ToLower(attr.Name.Local) {
						case "href":
							href = strings.TrimSpace(attr.Value)
						case "rel":
							rel = strings.ToLower(strings.TrimSpace(attr.Value))
						case "type":
							typ = strings.ToLower(strings.TrimSpace(attr.Value))
						}
					}
					if href != "" {
						if rel == "enclosure" || strings.Contains(typ, "bittorrent") || strings.HasPrefix(href, "magnet:") {
							if cur.Enclosure == "" {
								cur.Enclosure = href
							}
						} else if cur.PageURL == "" {
							cur.PageURL = href
						}
					}
				case "attr":
					// 支持 Torznab / Newznab <torznab:attr name="..." value="..."/> 属性键值对
					var attrName, attrVal string
					for _, attr := range t.Attr {
						switch strings.ToLower(attr.Name.Local) {
						case "name":
							attrName = strings.ToLower(strings.TrimSpace(attr.Value))
						case "value":
							attrVal = strings.TrimSpace(attr.Value)
						}
					}
					applyTorznabAttr(&cur, &promoState, attrName, attrVal)
				}
			}

		case xml.CharData:
			if inItem {
				textBuf.Write(t)
			}

		case xml.EndElement:
			if !inItem {
				continue
			}
			local := strings.ToLower(t.Name.Local)
			if itemDepth > 2 && captureNestedText {
				if local == "p" || local == "div" || local == "li" {
					if curStr := textBuf.String(); len(curStr) > 0 && !strings.HasSuffix(curStr, " ") && !strings.HasSuffix(curStr, "\n") && !strings.HasSuffix(curStr, "\t") {
						textBuf.WriteByte(' ')
					}
				}
				itemDepth--
				if len(tagStack) > 0 {
					tagStack = tagStack[:len(tagStack)-1]
				}
				if len(tagStack) >= 2 {
					currentParent = tagStack[len(tagStack)-2]
				}
				continue
			}
			val := strings.TrimSpace(textBuf.String())

			if itemDepth == 2 && local == currentTag {
				// 严格只在 depth == 2 捕获条目级核心字段，免疫 <source><title> 等深层嵌套污染
				switch local {
				case "title":
					if cur.Title == "" && val != "" {
						cur.Title = val
					}
				case "description", "summary":
					if cur.Description == "" && val != "" {
						cur.Description = val
					}
				case "link":
					if val != "" {
						if strings.HasPrefix(val, "magnet:") || strings.HasSuffix(strings.ToLower(val), ".torrent") {
							if cur.Enclosure == "" {
								cur.Enclosure = val
							}
						} else if cur.PageURL == "" {
							cur.PageURL = val
						}
					}
				case "pubdate", "published", "updated":
					if cur.PubDate == "" && val != "" {
						cur.PubDate = val
					}
				case "seeders":
					cur.Seeders = parseFirstInt(val)
				case "leechers":
					cur.Peers = parseFirstInt(val)
				case "downloads":
					cur.Grabs = parseFirstInt(val)
				case "size":
					if cur.Size == 0 {
						cur.Size = ParseFileSizeBytes(val)
					}
				case "infohash":
					if cur.InfoHash == "" && val != "" {
						cur.InfoHash = strings.ToLower(val)
					}
				case "category":
					if cur.Category == "" && val != "" {
						cur.Category = val
					}
				case "imdb", "imdbid", "imdb_id":
					if cur.IMDBID == "" && val != "" {
						if extracted := ExtractIMDbFromText(val); extracted != "" {
							cur.IMDBID = extracted
						} else {
							v := strings.TrimSpace(val)
							if !strings.HasPrefix(strings.ToLower(v), "tt") {
								v = "tt" + v
							}
							cur.IMDBID = strings.ToLower(v)
						}
					}
				case "tmdb", "tmdbid", "tmdb_id", "tmdburl", "tmdb_url":
					if id, mt := ParseTMDBValue(val); id > 0 {
						ApplyTorrentTMDB(&cur, id, mt)
					}
				case "tmdbtype", "tmdb_type":
					if cur.TMDBMediaType == "" {
						if mt := NormalizeTMDBMediaType(val); mt != "" {
							cur.TMDBMediaType = mt
						}
					}
				case "promotion_until":
					if cur.FreeDate == "" && val != "" && !strings.HasPrefix(val, "0000-00-00") {
						cur.FreeDate = val
					}
				// AniBT 官方 RSS 命名空间字段 (<anibt:torrentUrl>, <anibt:fileSize>, <anibt:animeTitle>, ...)
				case "torrenturl":
					if val != "" && (cur.Enclosure == "" || strings.HasPrefix(val, "magnet:")) {
						cur.Enclosure = val
					}
				case "releasepageurl":
					if val != "" {
						cur.PageURL = val
					}
				case "filesize":
					if cur.Size == 0 {
						if sz := jsonInt64(val); sz > 0 {
							cur.Size = sz
						} else {
							cur.Size = ParseFileSizeBytes(val)
						}
					}
				case "animetitle":
					if cur.Description == "" && val != "" {
						cur.Description = val
					}
				case "groupname", "resolution", "subtitle", "language", "format", "customtag":
					if val != "" {
						cur.Labels = appendUniqueLabel(cur.Labels, val)
					}
				}
			} else if itemDepth == 3 && currentParent == "torrent" {
				// Mikan / 常见 RSS 扩展 <torrent><contentLength> / <pubDate>
				switch local {
				case "contentlength":
					if sz := jsonInt64(val); sz > 0 && cur.Size == 0 {
						cur.Size = sz
					}
				case "pubdate":
					if cur.PubDate == "" && val != "" {
						cur.PubDate = val
					}
				}
			}

			textBuf.Reset()
			if itemDepth <= 2 {
				captureNestedText = false
			}
			itemDepth--
			if len(tagStack) > 0 {
				tagStack = tagStack[:len(tagStack)-1]
			}
			if len(tagStack) >= 2 {
				currentParent = tagStack[len(tagStack)-2]
			} else {
				currentParent = ""
			}
			if itemDepth <= 0 {
				inItem = false
				captureNestedText = false
				if cur.Title != "" {
					if cur.Enclosure == "" && cur.PageURL != "" && strings.HasPrefix(cur.PageURL, "magnet:") {
						cur.Enclosure = cur.PageURL
					}
					normalizeRSSItem(&cur, flags, &promoState)
					if cur.Title != "" {
						items = append(items, cur)
					}
				}
			}
		}
	}
	return items, nil
}

// RSSItemFingerprint 计算 RSS 条目去重指纹（用于增量直推与工作流 only_new）。
func RSSItemFingerprint(t domain.TorrentInfo) string {
	raw := strings.ToLower(strings.TrimSpace(t.InfoHash))
	if raw == "" {
		raw = strings.TrimSpace(t.Enclosure) + "|" + strings.TrimSpace(t.PageURL) + "|" + strings.TrimSpace(t.Title)
	}
	sum := sha1.Sum([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func appendUniqueLabel(xs []string, val string) []string {
	for _, x := range xs {
		if strings.EqualFold(x, val) {
			return xs
		}
	}
	return append(xs, val)
}

type rssPromoState struct {
	hasTorznabDL  bool
	hasTorznabUL  bool
	hasTitlePromo bool
}

func applyTorznabAttr(cur *domain.TorrentInfo, state *rssPromoState, name, val string) {
	if cur == nil || name == "" || val == "" {
		return
	}
	switch name {
	case "seeders":
		cur.Seeders = parseFirstInt(val)
	case "peers", "leechers":
		cur.Peers = parseFirstInt(val)
	case "grabs", "downloads":
		cur.Grabs = parseFirstInt(val)
	case "size":
		if sz := jsonInt64(val); sz > 0 && cur.Size == 0 {
			cur.Size = sz
		} else if cur.Size == 0 {
			cur.Size = ParseFileSizeBytes(val)
		}
	case "infohash":
		if cur.InfoHash == "" {
			cur.InfoHash = strings.ToLower(val)
		}
	case "magneturl":
		if cur.Enclosure == "" || strings.HasPrefix(strings.ToLower(val), "magnet:") {
			cur.Enclosure = val
		}
	case "downloadvolumefactor":
		if f, err := strconv.ParseFloat(val, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 {
			cur.DownloadVolumeFactor = f
			if state != nil {
				state.hasTorznabDL = true
			}
			cur.Freeleech = formatRSSVolumeFactorLabel(cur.DownloadVolumeFactor, cur.UploadVolumeFactor)
		}
	case "uploadvolumefactor":
		if f, err := strconv.ParseFloat(val, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 {
			cur.UploadVolumeFactor = f
			hasDL := false
			if state != nil {
				state.hasTorznabUL = true
				hasDL = state.hasTorznabDL
			}
			if hasDL || f > 1 {
				cur.Freeleech = formatRSSVolumeFactorLabel(cur.DownloadVolumeFactor, cur.UploadVolumeFactor)
			} else {
				cur.Freeleech = "未知"
			}
		}
	case "imdb", "imdbid":
		if cur.IMDBID == "" {
			v := strings.TrimSpace(val)
			if !strings.HasPrefix(strings.ToLower(v), "tt") {
				v = "tt" + v
			}
			cur.IMDBID = v
		}
	case "tmdb", "tmdbid", "tmdb_id":
		if id, mt := ParseTMDBValue(val); id > 0 {
			ApplyTorrentTMDB(cur, id, mt)
		}
	case "tmdbtype", "tmdb_type":
		if cur.TMDBMediaType == "" {
			if mt := NormalizeTMDBMediaType(val); mt != "" {
				cur.TMDBMediaType = mt
			}
		}
	case "category":
		if cur.Category == "" {
			cur.Category = val
		}
	}
}

func formatRSSVolumeFactorLabel(dl, ul float64) string {
	switch {
	case dl <= 0 && ul >= 2:
		return "2X免费"
	case dl <= 0:
		return "免费"
	case dl <= 0.35 && ul >= 2:
		return "2X 30%"
	case dl <= 0.35:
		return "30%"
	case dl <= 0.55 && ul >= 2:
		return "2X 50%"
	case dl <= 0.55:
		return "50%"
	case dl < 1:
		pct := int(math.Round(dl * 100))
		if ul >= 2 {
			return fmt.Sprintf("2X %d%%", pct)
		}
		return fmt.Sprintf("%d%%", pct)
	case ul >= 2:
		return "2X"
	case ul > 1:
		return strconv.FormatFloat(ul, 'f', -1, 64) + "X"
	default:
		return "普通"
	}
}
