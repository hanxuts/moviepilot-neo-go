package mediaserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// PlexSection 表示 Plex 媒体库分区及其全部物理根目录。
type PlexSection struct {
	Key       string   `json:"key"`
	Title     string   `json:"title"`
	Type      string   `json:"type"` // movie | show
	Locations []string `json:"locations"`
}

// PlexClient 是纯 Go Plex REST 客户端：仅提供媒体库查询与最长前缀匹配精准局部刷新，严禁提供任何反代能力！
type PlexClient struct {
	cfg        ServerConfig
	baseURL    string
	httpClient *http.Client

	mu           sync.RWMutex
	sections     []PlexSection
	sectionsExp  time.Time
	machineID    string
	sectionCache map[string]*plexSectionCacheEntry

	flightMu       sync.Mutex
	sectionsFlight *plexSectionsFlight
	sectionFlights map[string]*plexSectionFlight
}

type plexSectionCacheEntry struct {
	items     []MediaItem
	byTMDB    map[int][]int
	byIMDB    map[string][]int
	expiresAt time.Time
}

type plexSectionsFlight struct {
	done chan struct{}
	secs []PlexSection
	err  error
}

type plexSectionFlight struct {
	done chan struct{}
	ent  *plexSectionCacheEntry
	err  error
}

const (
	plexSectionsCacheTTL = 5 * time.Minute
	plexSectionItemsTTL  = 60 * time.Second
)

func buildPlexSectionEntry(items []MediaItem, expiresAt time.Time) *plexSectionCacheEntry {
	byTMDB := make(map[int][]int, len(items))
	byIMDB := make(map[string][]int, len(items))
	for i, it := range items {
		if it.TMDBID > 0 {
			byTMDB[it.TMDBID] = append(byTMDB[it.TMDBID], i)
		}
		if imdb := strings.ToLower(strings.TrimSpace(it.IMDBID)); imdb != "" {
			byIMDB[imdb] = append(byIMDB[imdb], i)
		}
	}
	return &plexSectionCacheEntry{
		items:     items,
		byTMDB:    byTMDB,
		byIMDB:    byIMDB,
		expiresAt: expiresAt,
	}
}

func NewPlexClient(cfg ServerConfig) *PlexClient {
	cfg.Type = ServerTypePlex
	timeout := cfg.RequestTimeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 16
	return &PlexClient{
		cfg:     cfg,
		baseURL: standardizeBaseURL(cfg.Host),
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: tr,
		},
	}
}

func (c *PlexClient) Config() ServerConfig { return c.cfg }

func (c *PlexClient) doRequest(ctx context.Context, method, reqPath string, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+reqPath, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Plex-Token", c.cfg.APIKey)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("plex %s HTTP %d", reqPath, resp.StatusCode)
	}
	if out != nil && len(body) > 0 {
		return json.Unmarshal(body, out)
	}
	return nil
}

func (c *PlexClient) TestConnection(ctx context.Context) error {
	_, err := c.FetchSections(ctx)
	return err
}

// FetchSections 从 GET /library/sections 刷新并缓存 Plex 分区及其全部 Location 物理路径。
func (c *PlexClient) FetchSections(ctx context.Context) ([]PlexSection, error) {
	var resp struct {
		MediaContainer struct {
			Directory []struct {
				Key      string `json:"key"`
				Title    string `json:"title"`
				Type     string `json:"type"`
				Location []struct {
					Path string `json:"path"`
				} `json:"Location"`
			} `json:"Directory"`
		} `json:"MediaContainer"`
	}
	if err := c.doRequest(ctx, http.MethodGet, "/library/sections", &resp); err != nil {
		return nil, err
	}
	secs := make([]PlexSection, 0, len(resp.MediaContainer.Directory))
	for _, d := range resp.MediaContainer.Directory {
		locs := make([]string, 0, len(d.Location))
		for _, loc := range d.Location {
			if strings.TrimSpace(loc.Path) != "" {
				locs = append(locs, loc.Path)
			}
		}
		secs = append(secs, PlexSection{
			Key:       d.Key,
			Title:     d.Title,
			Type:      d.Type,
			Locations: locs,
		})
	}
	c.mu.Lock()
	c.sections = secs
	c.sectionsExp = time.Now().Add(plexSectionsCacheTTL)
	c.mu.Unlock()
	return secs, nil
}

// getSectionsCached 带 5 分钟 TTL 缓存与 singleflight 合并获取 Plex 分区列表，供高频 FindMediaPresence 复用。
func (c *PlexClient) getSectionsCached(ctx context.Context) ([]PlexSection, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now()
	c.mu.RLock()
	if len(c.sections) > 0 && now.Before(c.sectionsExp) {
		secs := c.sections
		c.mu.RUnlock()
		return secs, nil
	}
	c.mu.RUnlock()

	c.flightMu.Lock()
	c.mu.RLock()
	if len(c.sections) > 0 && time.Now().Before(c.sectionsExp) {
		secs := c.sections
		c.mu.RUnlock()
		c.flightMu.Unlock()
		return secs, nil
	}
	c.mu.RUnlock()
	if fl := c.sectionsFlight; fl != nil {
		c.flightMu.Unlock()
		select {
		case <-fl.done:
			return fl.secs, fl.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	fl := &plexSectionsFlight{done: make(chan struct{})}
	c.sectionsFlight = fl
	c.flightMu.Unlock()

	flightCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				fl.err = fmt.Errorf("plex sections singleflight panic: %v", r)
			}
			c.flightMu.Lock()
			if c.sectionsFlight == fl {
				c.sectionsFlight = nil
			}
			c.flightMu.Unlock()
			close(fl.done)
			cancel()
		}()
		fl.secs, fl.err = c.FetchSections(flightCtx)
	}()

	select {
	case <-fl.done:
		return fl.secs, fl.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *PlexClient) ensureMachineID(ctx context.Context) string {
	c.mu.RLock()
	cached := c.machineID
	c.mu.RUnlock()
	if cached != "" {
		return cached
	}
	var resp struct {
		MediaContainer struct {
			MachineIdentifier string `json:"machineIdentifier"`
		} `json:"MediaContainer"`
	}
	if err := c.doRequest(ctx, http.MethodGet, "/identity", &resp); err == nil {
		mid := strings.TrimSpace(resp.MediaContainer.MachineIdentifier)
		if mid != "" {
			c.mu.Lock()
			c.machineID = mid
			c.mu.Unlock()
			return mid
		}
	}
	return ""
}

// BuildLibraryURL 返回指向 Plex 媒体库页面的安全 Web 链接。
func (c *PlexClient) BuildLibraryURL(sectionKey, machineID string) string {
	safeKey, err := SanitizeItemID(sectionKey)
	if err != nil {
		return ""
	}
	base := standardizeBaseURL(c.cfg.PlayHost)
	if base == "" {
		base = standardizeBaseURL(c.cfg.Host)
	}
	if base == "" {
		return ""
	}
	base = StripURLCredentials(base)
	if mid := strings.TrimSpace(machineID); mid != "" {
		return base + "/web/index.html#!/media/" + url.PathEscape(mid) + "/com.plexapp.plugins.library?source=" + url.QueryEscape(safeKey)
	}
	return base + "/web/index.html"
}

// BuildPlayURL 返回指向 Plex 条目详情页的安全 Web 链接。
func (c *PlexClient) BuildPlayURL(ctx context.Context, itemID string) string {
	if key := PlexRatingKey(itemID); key != "" {
		itemID = key
	}
	safeID, err := SanitizeItemID(itemID)
	if err != nil {
		return ""
	}
	base := standardizeBaseURL(c.cfg.PlayHost)
	if base == "" {
		base = standardizeBaseURL(c.cfg.Host)
	}
	if base == "" {
		return ""
	}
	base = StripURLCredentials(base)
	if mid := c.ensureMachineID(ctx); mid != "" {
		key := url.QueryEscape("/library/metadata/" + safeID)
		return base + "/web/index.html#!/server/" + url.PathEscape(mid) + "/details?key=" + key
	}
	return base + "/web/index.html"
}

// PlexRatingKey 把存量 mediaserveritem.item_id 的 "/library/metadata/123" 形态或纯 "123" 归一化为纯数字 ratingKey，非法输入返回空串。
func PlexRatingKey(raw string) string {
	s := strings.Trim(strings.TrimPrefix(strings.TrimSpace(raw), "/library/metadata/"), "/")
	if s == "" || len(s) > 20 {
		return ""
	}
	for _, ch := range s {
		if ch < '0' || ch > '9' {
			return ""
		}
	}
	return s
}

// FetchImage 拉取 Plex 条目海报/背景图（librarySection=true 时取该媒体库最新入库条目的背景图），
// 经 Plex 自带 /photo/:/transcode 按 maxWidth 缩放后返回图片流与 Content-Type；调用方负责关闭 body。
// imgType 取值同 Emby（Backdrop/Banner 走 art，其余走 thumb）。
func (c *PlexClient) FetchImage(ctx context.Context, key, imgType string, maxWidth int, librarySection bool) (io.ReadCloser, string, error) {
	key = PlexRatingKey(key)
	if key == "" || c.baseURL == "" {
		return nil, "", ErrInvalidItemID
	}
	wide := imgType == "Backdrop" || imgType == "Banner"
	var imgPath string
	if librarySection {
		var resp struct {
			MediaContainer struct {
				Metadata []struct {
					Thumb string `json:"thumb"`
					Art   string `json:"art"`
				} `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		q := "/library/sections/" + key + "/all?sort=addedAt:desc&X-Plex-Container-Start=0&X-Plex-Container-Size=1"
		if err := c.doRequest(ctx, http.MethodGet, q, &resp); err != nil {
			return nil, "", err
		}
		if len(resp.MediaContainer.Metadata) == 0 {
			return nil, "", fmt.Errorf("plex 媒体库 %s 暂无条目", key)
		}
		md := resp.MediaContainer.Metadata[0]
		// 媒体库卡片为横幅比例，优先背景图
		imgPath = md.Art
		if imgPath == "" {
			imgPath = md.Thumb
		}
		wide = true
	} else if wide {
		imgPath = "/library/metadata/" + key + "/art"
	} else {
		imgPath = "/library/metadata/" + key + "/thumb"
	}
	if !strings.HasPrefix(imgPath, "/") {
		return nil, "", fmt.Errorf("plex 条目 %s 无可用图片", key)
	}
	height := maxWidth * 3 / 2
	if wide {
		height = maxWidth * 9 / 16
	}
	transcode := c.baseURL + "/photo/:/transcode?" + url.Values{
		"width":   {fmt.Sprint(maxWidth)},
		"height":  {fmt.Sprint(height)},
		"minSize": {"1"},
		"upscale": {"1"},
		"url":     {imgPath},
	}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, transcode, nil)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("X-Plex-Token", c.cfg.APIKey)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, "", fmt.Errorf("plex 图片 HTTP %d", resp.StatusCode)
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "image/jpeg"
	}
	return resp.Body, ct, nil
}

func (c *PlexClient) GetLibraries(ctx context.Context) ([]Library, error) {
	secs, err := c.FetchSections(ctx)
	if err != nil {
		return nil, err
	}
	machineID := c.ensureMachineID(ctx)
	out := make([]Library, 0, len(secs))
	for _, s := range secs {
		mType := string(domain.MediaTypeUnknown)
		switch s.Type {
		case "movie":
			mType = string(domain.MediaTypeMovie)
		case "show":
			mType = string(domain.MediaTypeTV)
		}
		out = append(out, Library{
			Server:     c.cfg.Name,
			ServerType: ServerTypePlex,
			ServerID:   machineID,
			ID:         s.Key,
			Name:       s.Title,
			Type:       mType,
			Paths:      s.Locations,
			Link:       c.BuildLibraryURL(s.Key, machineID),
		})
	}
	return out, nil
}

func (c *PlexClient) GetItemMeta(ctx context.Context, itemID string) (*domain.MediaServerItemMeta, error) {
	safeID, err := SanitizeItemID(itemID)
	if err != nil {
		return nil, err
	}
	var resp struct {
		MediaContainer struct {
			Metadata []struct {
				RatingKey   string `json:"ratingKey"`
				Title       string `json:"title"`
				Type        string `json:"type"`
				ParentIndex int    `json:"parentIndex"`
				Index       int    `json:"index"`
				Duration    int64  `json:"duration"`
				Media       []struct {
					Container string `json:"container"`
					Part      []struct {
						File string `json:"file"`
						Size int64  `json:"size"`
					} `json:"Part"`
				} `json:"Media"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	if err := c.doRequest(ctx, http.MethodGet, "/library/metadata/"+safeID, &resp); err != nil {
		return nil, err
	}
	if len(resp.MediaContainer.Metadata) == 0 {
		return nil, fmt.Errorf("plex 条目不存在: %s", itemID)
	}
	md := resp.MediaContainer.Metadata[0]
	meta := &domain.MediaServerItemMeta{
		ServerName:    c.cfg.Name,
		ServerType:    ServerTypePlex,
		ItemID:        md.RatingKey,
		Name:          md.Title,
		SeasonNumber:  md.ParentIndex,
		EpisodeNumber: md.Index,
		RuntimeTicks:  md.Duration * 10_000,
	}
	if len(md.Media) > 0 {
		meta.Container = md.Media[0].Container
		if len(md.Media[0].Part) > 0 {
			meta.Path = md.Media[0].Part[0].File
			meta.Size = md.Media[0].Part[0].Size
		}
	}
	return meta, nil
}

func (c *PlexClient) GetNextEpisodes(_ context.Context, _ string, _ int) ([]domain.MediaServerItemMeta, error) {
	// Plex 严禁反代，不参与 Neo-Warp 预热
	return nil, nil
}

func (c *PlexClient) ListUsers(_ context.Context) ([]domain.MediaServerUser, error) {
	return nil, nil
}

// MatchLongestPrefixSection 在全部 Plex Section Locations 中按完整路径段边界执行最长前缀匹配，
// 防止 /media/movies 误匹配 /media/movies_4k，同时精准落入最深子库分区。
func MatchLongestPrefixSection(targetPath string, sections []PlexSection) (sectionID string, refreshDir string, ok bool) {
	normTarget := normalizePosixPath(targetPath)
	if normTarget == "" {
		return "", "", false
	}

	bestLen := -1
	bestSec := ""
	bestLoc := ""

	for _, sec := range sections {
		for _, loc := range sec.Locations {
			normLoc := normalizePosixPath(loc)
			if normLoc == "" {
				continue
			}
			matched := false
			if normLoc == "/" {
				matched = strings.HasPrefix(normTarget, "/")
			} else if normTarget == normLoc || strings.HasPrefix(normTarget, normLoc+"/") {
				matched = true
			}
			if matched && len(normLoc) > bestLen {
				bestLen = len(normLoc)
				bestSec = sec.Key
				bestLoc = normLoc
			}
		}
	}
	if bestSec == "" {
		return "", "", false
	}

	// 若传入的是具体媒体/STRM 文件（已知媒体扩展名），刷新其父目录；若本身就是目录（含带点号片名目录）或恰好等于库根，刷新该目录
	dir := normTarget
	if normTarget != bestLoc && hasKnownMediaFileExt(normTarget) {
		dir = path.Dir(normTarget)
	}
	return bestSec, dir, true
}

func normalizePosixPath(p string) string {
	s := strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if s == "" {
		return ""
	}
	cleaned := path.Clean(s)
	if cleaned != "/" {
		cleaned = strings.TrimSuffix(cleaned, "/")
	}
	return cleaned
}

// RefreshByPaths 执行 Plex 最长前缀匹配 `/library/sections/{id}/refresh?path=...` 精准局部刷新，自动去重。
// 分区列表复用 getSectionsCached（5 分钟 TTL + singleflight）；当存在未命中路径时先按需刷新分区缓存重试匹配，
// 若仍有未命中路径则保留必要的全库回退刷新（RefreshRoot），不因局部命中而静默丢弃未命中路径。
func (c *PlexClient) RefreshByPaths(ctx context.Context, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.RLock()
	hadFreshCache := len(c.sections) > 0 && time.Now().Before(c.sectionsExp)
	c.mu.RUnlock()

	secs, err := c.getSectionsCached(ctx)
	if err != nil {
		return err
	}

	type refreshKey struct {
		sectionID string
		dir       string
	}
	matchPaths := func(sectionList []PlexSection) ([]refreshKey, bool) {
		dedup := make(map[refreshKey]bool, len(paths))
		ordered := make([]refreshKey, 0, len(paths))
		needFallback := false
		for _, p := range paths {
			secID, dir, ok := MatchLongestPrefixSection(p, sectionList)
			if !ok {
				needFallback = true
				continue
			}
			rk := refreshKey{sectionID: secID, dir: dir}
			if !dedup[rk] {
				dedup[rk] = true
				ordered = append(ordered, rk)
			}
		}
		return ordered, needFallback
	}

	ordered, needFullFallback := matchPaths(secs)
	if needFullFallback && hadFreshCache {
		// 缓存分区未覆盖新路径时，刷新一次最新分区列表重试精准匹配
		if refreshedSecs, ferr := c.FetchSections(ctx); ferr == nil {
			ordered, needFullFallback = matchPaths(refreshedSecs)
		}
	}

	if len(ordered) == 0 {
		if needFullFallback {
			return c.RefreshRoot(ctx)
		}
		return nil
	}
	var firstErr error
	if len(ordered) == 1 {
		rk := ordered[0]
		endpoint := fmt.Sprintf("/library/sections/%s/refresh?path=%s", url.PathEscape(rk.sectionID), url.QueryEscape(rk.dir))
		firstErr = c.doRequest(ctx, http.MethodGet, endpoint, nil)
	} else {
		const maxWorkers = 4
		workers := maxWorkers
		if len(ordered) < workers {
			workers = len(ordered)
		}
		jobs := make(chan refreshKey, len(ordered))
		for _, rk := range ordered {
			jobs <- rk
		}
		close(jobs)

		var (
			errMu sync.Mutex
			wg    sync.WaitGroup
		)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for rk := range jobs {
					if err := ctx.Err(); err != nil {
						errMu.Lock()
						if firstErr == nil {
							firstErr = err
						}
						errMu.Unlock()
						return
					}
					endpoint := fmt.Sprintf("/library/sections/%s/refresh?path=%s", url.PathEscape(rk.sectionID), url.QueryEscape(rk.dir))
					if err := c.doRequest(ctx, http.MethodGet, endpoint, nil); err != nil {
						errMu.Lock()
						if firstErr == nil {
							firstErr = err
						}
						errMu.Unlock()
					}
				}
			}()
		}
		wg.Wait()
	}

	if needFullFallback {
		if rootErr := c.RefreshRoot(ctx); rootErr != nil && firstErr == nil {
			firstErr = rootErr
		}
	}
	return firstErr
}

// RefreshRoot 兜底刷新所有 Plex 媒体库。
func (c *PlexClient) RefreshRoot(ctx context.Context) error {
	return c.doRequest(ctx, http.MethodGet, "/library/sections/all/refresh", nil)
}

var (
	rePlexGUIDTMDB = regexp.MustCompile(`(?i)(?:tmdb|themoviedb)://(\d+)`)
	rePlexGUIDIMDB = regexp.MustCompile(`(?i)imdb://(tt\d+)`)
	rePlexGUIDTVDB = regexp.MustCompile(`(?i)(?:tvdb|thetvdb)://(\d+)`)
)

func parsePlexProviderIDs(primaryGUID string, guids []struct {
	ID string `json:"id"`
}) (tmdbID int, imdbID string, tvdbID string) {
	scan := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		if tmdbID == 0 {
			if m := rePlexGUIDTMDB.FindStringSubmatch(raw); len(m) >= 2 {
				tmdbID, _ = strconv.Atoi(m[1])
			}
		}
		if imdbID == "" {
			if m := rePlexGUIDIMDB.FindStringSubmatch(raw); len(m) >= 2 {
				imdbID = m[1]
			}
		}
		if tvdbID == "" {
			if m := rePlexGUIDTVDB.FindStringSubmatch(raw); len(m) >= 2 {
				tvdbID = m[1]
			}
		}
	}
	for _, g := range guids {
		scan(g.ID)
	}
	scan(primaryGUID)
	return tmdbID, imdbID, tvdbID
}

func parsePlexSectionID(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var n json.Number
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&n); err == nil {
		return strings.TrimSpace(n.String())
	}
	return strings.Trim(trimmed, `"`)
}

// GetLatestItems 调用 Plex 原生轻量端点 /library/recentlyAdded 获取最近入库条目（避免全库扫描）。
func (c *PlexClient) GetLatestItems(ctx context.Context, limit int) ([]MediaItem, error) {
	if limit <= 0 {
		limit = 20
	}
	var resp struct {
		MediaContainer struct {
			Metadata []struct {
				RatingKey            string          `json:"ratingKey"`
				ParentRatingKey      string          `json:"parentRatingKey"`
				GrandparentRatingKey string          `json:"grandparentRatingKey"`
				Type                 string          `json:"type"`
				Title                string          `json:"title"`
				ParentTitle          string          `json:"parentTitle"`
				GrandparentTitle     string          `json:"grandparentTitle"`
				OriginalTitle        string          `json:"originalTitle"`
				Year                 int             `json:"year"`
				ParentYear           int             `json:"parentYear"`
				GrandparentYear      int             `json:"grandparentYear"`
				GUID                 string          `json:"guid"`
				Guid                 []struct {
					ID string `json:"id"`
				} `json:"Guid"`
				LibrarySectionTitle string          `json:"librarySectionTitle"`
				LibrarySectionID    json.RawMessage `json:"librarySectionID"`
				Media               []struct {
					Part []struct {
						File string `json:"file"`
					} `json:"Part"`
				} `json:"Media"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	// 请求适度余量以补偿同剧多集去重和非视频媒体库过滤
	fetchSize := limit * 2
	if fetchSize < 20 {
		fetchSize = 20
	}
	q := fmt.Sprintf("/library/recentlyAdded?includeGuids=1&X-Plex-Container-Start=0&X-Plex-Container-Size=%d", fetchSize)
	if err := c.doRequest(ctx, http.MethodGet, q, &resp); err != nil {
		return nil, err
	}

	restrictLibs := !isSyncAllLibraries(c.cfg.SyncLibraries)
	var allowedLibs map[string]struct{}
	if restrictLibs {
		allowedLibs = make(map[string]struct{}, len(c.cfg.SyncLibraries))
		for _, id := range c.cfg.SyncLibraries {
			if t := strings.TrimSpace(id); t != "" {
				allowedLibs[t] = struct{}{}
			}
		}
		if len(allowedLibs) == 0 {
			restrictLibs = false
		}
	}

	out := make([]MediaItem, 0, min(limit, len(resp.MediaContainer.Metadata)))
	seenIDs := make(map[string]struct{}, limit)
	for _, md := range resp.MediaContainer.Metadata {
		itemType := strings.ToLower(strings.TrimSpace(md.Type))
		// 仅接受影视类条目，过滤音乐专辑/音轨/相册等非视频媒体库条目
		if itemType != "movie" && itemType != "show" && itemType != "season" && itemType != "episode" {
			continue
		}
		libTitle := strings.TrimSpace(md.LibrarySectionTitle)
		libID := parsePlexSectionID(md.LibrarySectionID)
		if restrictLibs {
			_, okTitle := allowedLibs[libTitle]
			_, okID := allowedLibs[libID]
			if !okTitle && !okID {
				continue
			}
		}

		itemID := strings.TrimSpace(md.RatingKey)
		title := strings.TrimSpace(md.Title)
		originalTitle := md.OriginalTitle
		yearNum := md.Year
		fallbackType := domain.MediaTypeMovie
		isShowLevelGUID := true
		switch itemType {
		case "show":
			fallbackType = domain.MediaTypeTV
		case "episode":
			fallbackType = domain.MediaTypeTV
			isShowLevelGUID = false
			// episode 必须归并到父剧集 ratingKey，缺失 grandparentRatingKey 时跳过避免向 mediaserveritem 写入单集脏主键
			itemID = strings.TrimSpace(md.GrandparentRatingKey)
			if strings.TrimSpace(md.GrandparentTitle) != "" {
				title = strings.TrimSpace(md.GrandparentTitle)
				originalTitle = ""
			}
			if md.GrandparentYear > 0 {
				yearNum = md.GrandparentYear
			} else if md.ParentYear > 0 {
				yearNum = md.ParentYear
			}
		case "season":
			fallbackType = domain.MediaTypeTV
			isShowLevelGUID = false
			// season 必须归并到父剧集 ratingKey，缺失 parentRatingKey 时跳过避免写入季级脏主键
			itemID = strings.TrimSpace(md.ParentRatingKey)
			if strings.TrimSpace(md.ParentTitle) != "" {
				title = strings.TrimSpace(md.ParentTitle)
				originalTitle = ""
			}
			if md.ParentYear > 0 {
				yearNum = md.ParentYear
			}
		}
		if itemID == "" {
			continue
		}
		if _, dup := seenIDs[itemID]; dup {
			continue
		}
		seenIDs[itemID] = struct{}{}

		// 仅 movie/show 本身的 Guid 属于作品级外部 ID；episode/season 的 Guid 是分集级命名空间，严禁污染剧集级 TMDBID/IMDBID/TVDBID
		var tmdbID int
		var imdbID, tvdbID string
		if isShowLevelGUID {
			tmdbID, imdbID, tvdbID = parsePlexProviderIDs(md.GUID, md.Guid)
		}
		yr := ""
		if yearNum > 0 {
			yr = strconv.Itoa(yearNum)
		}
		itemPath := ""
		if len(md.Media) > 0 && len(md.Media[0].Part) > 0 {
			itemPath = md.Media[0].Part[0].File
		}
		libName := libTitle
		if libName == "" {
			libName = libID
		}
		out = append(out, MediaItem{
			Server:        c.cfg.Name,
			LibraryID:     libName,
			ItemID:        itemID,
			ItemType:      normalizeCanonicalMediaItemType(itemType, fallbackType),
			Title:         title,
			OriginalTitle: originalTitle,
			Year:          yr,
			TMDBID:        tmdbID,
			IMDBID:        imdbID,
			TVDBID:        tvdbID,
			Path:          itemPath,
		})
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// listSectionItems 拉取单个 Plex 分区的全部顶级条目（带 includeGuids=1 以识别 TMDB/IMDb/TVDB）。
func (c *PlexClient) listSectionItems(ctx context.Context, sec PlexSection, useCache bool) ([]MediaItem, error) {
	ent, err := c.listSectionEntry(ctx, sec, useCache)
	if err != nil || ent == nil {
		return nil, err
	}
	cp := make([]MediaItem, len(ent.items))
	copy(cp, ent.items)
	return cp, nil
}

// listSectionEntry 返回带 TMDB/IMDb 只读索引的分区快照；useCache=true 时复用 60s 缓存并通过 singleflight 阻断并发全库分页惊群。
func (c *PlexClient) listSectionEntry(ctx context.Context, sec PlexSection, useCache bool) (*plexSectionCacheEntry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now()
	if useCache {
		c.mu.RLock()
		if ent, ok := c.sectionCache[sec.Key]; ok && ent != nil && now.Before(ent.expiresAt) {
			c.mu.RUnlock()
			return ent, nil
		}
		c.mu.RUnlock()

		c.flightMu.Lock()
		c.mu.RLock()
		if ent, ok := c.sectionCache[sec.Key]; ok && ent != nil && time.Now().Before(ent.expiresAt) {
			c.mu.RUnlock()
			c.flightMu.Unlock()
			return ent, nil
		}
		c.mu.RUnlock()
		if c.sectionFlights == nil {
			c.sectionFlights = make(map[string]*plexSectionFlight)
		}
		if fl, ok := c.sectionFlights[sec.Key]; ok {
			c.flightMu.Unlock()
			select {
			case <-fl.done:
				return fl.ent, fl.err
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		fl := &plexSectionFlight{done: make(chan struct{})}
		c.sectionFlights[sec.Key] = fl
		c.flightMu.Unlock()

		flightCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					fl.err = fmt.Errorf("plex section singleflight panic: %v", r)
				}
				c.flightMu.Lock()
				if c.sectionFlights[sec.Key] == fl {
					delete(c.sectionFlights, sec.Key)
				}
				c.flightMu.Unlock()
				close(fl.done)
				cancel()
			}()
			fl.ent, fl.err = c.fetchSectionEntryUncached(flightCtx, sec)
		}()

		select {
		case <-fl.done:
			return fl.ent, fl.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return c.fetchSectionEntryUncached(ctx, sec)
}

func (c *PlexClient) fetchSectionEntryUncached(ctx context.Context, sec PlexSection) (*plexSectionCacheEntry, error) {
	const pageSize = 200
	var all []MediaItem
	for start := 0; ; start += pageSize {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var resp struct {
			MediaContainer struct {
				TotalSize int `json:"totalSize"`
				Size      int `json:"size"`
				Metadata  []struct {
					RatingKey     string `json:"ratingKey"`
					Type          string `json:"type"`
					Title         string `json:"title"`
					OriginalTitle string `json:"originalTitle"`
					Year          int    `json:"year"`
					GUID          string `json:"guid"`
					Guid          []struct {
						ID string `json:"id"`
					} `json:"Guid"`
					Media []struct {
						Part []struct {
							File string `json:"file"`
						} `json:"Part"`
					} `json:"Media"`
					Location []struct {
						Path string `json:"path"`
					} `json:"Location"`
				} `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		q := fmt.Sprintf("/library/sections/%s/all?includeGuids=1&X-Plex-Container-Start=%d&X-Plex-Container-Size=%d",
			url.PathEscape(sec.Key), start, pageSize)
		if err := c.doRequest(ctx, http.MethodGet, q, &resp); err != nil {
			return nil, err
		}
		for _, md := range resp.MediaContainer.Metadata {
			if strings.TrimSpace(md.RatingKey) == "" {
				continue
			}
			tmdbID, imdbID, tvdbID := parsePlexProviderIDs(md.GUID, md.Guid)
			yr := ""
			if md.Year > 0 {
				yr = strconv.Itoa(md.Year)
			}
			itemPath := ""
			if len(md.Media) > 0 && len(md.Media[0].Part) > 0 {
				itemPath = md.Media[0].Part[0].File
			} else if len(md.Location) > 0 {
				itemPath = md.Location[0].Path
			}
			fallbackType := domain.MediaTypeMovie
			if sec.Type == "show" || strings.EqualFold(md.Type, "show") {
				fallbackType = domain.MediaTypeTV
			}
			libName := strings.TrimSpace(sec.Title)
			if libName == "" {
				libName = sec.Key
			}
			all = append(all, MediaItem{
				Server:        c.cfg.Name,
				LibraryID:     libName,
				ItemID:        md.RatingKey,
				ItemType:      normalizeCanonicalMediaItemType(md.Type, fallbackType),
				Title:         md.Title,
				OriginalTitle: md.OriginalTitle,
				Year:          yr,
				TMDBID:        tmdbID,
				IMDBID:        imdbID,
				TVDBID:        tvdbID,
				Path:          itemPath,
			})
		}
		got := len(resp.MediaContainer.Metadata)
		if got == 0 && resp.MediaContainer.TotalSize > 0 && start < resp.MediaContainer.TotalSize {
			return nil, fmt.Errorf("plex 分区 %s 分页返回空页（start=%d, total=%d），中止本次全量同步以防误删", sec.Key, start, resp.MediaContainer.TotalSize)
		}
		if got < pageSize || (resp.MediaContainer.TotalSize > 0 && start+got >= resp.MediaContainer.TotalSize) {
			break
		}
	}

	ent := buildPlexSectionEntry(all, time.Now().Add(plexSectionItemsTTL))
	c.mu.Lock()
	if c.sectionCache == nil {
		c.sectionCache = make(map[string]*plexSectionCacheEntry)
	}
	c.sectionCache[sec.Key] = ent
	c.mu.Unlock()
	return ent, nil
}

// GetShowSeasonEpisodes 实时拉取 Plex 指定剧集的全部已入库单集，返回季号 -> 升序去重集号映射。
func (c *PlexClient) GetShowSeasonEpisodes(ctx context.Context, ratingKey string) (map[int][]int, error) {
	key := PlexRatingKey(ratingKey)
	if key == "" {
		safeID, err := SanitizeItemID(ratingKey)
		if err != nil {
			return nil, err
		}
		key = safeID
	}
	var resp struct {
		MediaContainer struct {
			Metadata []struct {
				Type        string `json:"type"`
				ParentIndex *int   `json:"parentIndex"`
				Index       *int   `json:"index"`
				Media       []struct {
					Part []struct {
						File string `json:"file"`
					} `json:"Part"`
				} `json:"Media"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	if err := c.doRequest(ctx, http.MethodGet, "/library/metadata/"+key+"/allLeaves", &resp); err != nil {
		return nil, err
	}
	seasonSets := make(map[int]map[int]struct{})
	for _, ep := range resp.MediaContainer.Metadata {
		if ep.Index == nil || *ep.Index <= 0 {
			continue
		}
		// 若返回了媒体文件路径列表，仅当全部文件均为衍生变体时排除该集（同集存在正片+变体时必须保留）
		hasAnyFile := false
		hasMainFile := false
		for _, m := range ep.Media {
			for _, pt := range m.Part {
				if fp := strings.TrimSpace(pt.File); fp != "" {
					hasAnyFile = true
					if !isDerivativeVariantEpisodePath(fp) {
						hasMainFile = true
						break
					}
				}
			}
			if hasMainFile {
				break
			}
		}
		if hasAnyFile && !hasMainFile {
			continue
		}
		season := 1
		if ep.ParentIndex != nil && *ep.ParentIndex >= 0 {
			season = *ep.ParentIndex
		}
		set := seasonSets[season]
		if set == nil {
			set = make(map[int]struct{})
			seasonSets[season] = set
		}
		set[*ep.Index] = struct{}{}
	}
	out := make(map[int][]int, len(seasonSets))
	for s, set := range seasonSets {
		list := make([]int, 0, len(set))
		for e := range set {
			list = append(list, e)
		}
		sort.Ints(list)
		out[s] = list
	}
	return out, nil
}

func (c *PlexClient) allowedSyncSections(secs []PlexSection) []PlexSection {
	if isSyncAllLibraries(c.cfg.SyncLibraries) {
		return secs
	}
	allowed := make(map[string]struct{}, len(c.cfg.SyncLibraries))
	for _, id := range c.cfg.SyncLibraries {
		if t := strings.TrimSpace(id); t != "" {
			allowed[t] = struct{}{}
		}
	}
	if len(allowed) == 0 {
		return secs
	}
	out := make([]PlexSection, 0, len(secs))
	for _, sec := range secs {
		if _, okKey := allowed[sec.Key]; okKey {
			out = append(out, sec)
			continue
		}
		if _, okTitle := allowed[sec.Title]; okTitle {
			out = append(out, sec)
		}
	}
	return out
}

// FindMediaPresence 按 TMDBID / IMDbID（无外部 ID 时回退精确标题+年份）实时查询 Plex 媒体库存在状态。
func (c *PlexClient) FindMediaPresence(
	ctx context.Context,
	mtype domain.MediaType,
	tmdbID int,
	imdbID string,
	title string,
	year string,
) (MediaPresence, error) {
	secs, err := c.getSectionsCached(ctx)
	if err != nil {
		return MediaPresence{}, err
	}
	wantSecType := "movie"
	if mtype == domain.MediaTypeTV {
		wantSecType = "show"
	}
	wantIMDB := strings.ToLower(strings.TrimSpace(imdbID))
	wantTitle := strings.ToLower(strings.TrimSpace(title))
	wantYear := strings.TrimSpace(year)
	if len(wantYear) > 4 {
		wantYear = wantYear[:4]
	}

	res := MediaPresence{
		QueriedAny:     true,
		SeasonEpisodes: make(map[int][]int),
	}
	var matched []MediaItem
	seen := make(map[string]struct{})
	addMatch := func(it MediaItem) {
		if _, dup := seen[it.ItemID]; dup {
			return
		}
		seen[it.ItemID] = struct{}{}
		matched = append(matched, it)
	}
	var firstErr error
	for _, sec := range c.allowedSyncSections(secs) {
		if sec.Type != wantSecType {
			continue
		}
		ent, lerr := c.listSectionEntry(ctx, sec, true)
		if lerr != nil {
			if firstErr == nil {
				firstErr = lerr
			}
			continue
		}
		if ent == nil {
			continue
		}
		// 优先使用 O(1) TMDB / IMDb 倒排索引，避免对整库切片深拷贝与线性扫描
		if tmdbID > 0 {
			for _, idx := range ent.byTMDB[tmdbID] {
				addMatch(ent.items[idx])
			}
		}
		if wantIMDB != "" {
			for _, idx := range ent.byIMDB[wantIMDB] {
				addMatch(ent.items[idx])
			}
		}
		if tmdbID <= 0 && wantTitle != "" {
			for _, it := range ent.items {
				if (strings.EqualFold(strings.TrimSpace(it.Title), wantTitle) ||
					strings.EqualFold(strings.TrimSpace(it.OriginalTitle), wantTitle)) &&
					(wantYear == "" || it.Year == "" || it.Year == wantYear) {
					addMatch(it)
				}
			}
		}
	}
	if len(matched) == 0 {
		if firstErr != nil {
			return MediaPresence{}, firstErr
		}
		return res, nil
	}
	if mtype == domain.MediaTypeMovie {
		res.MovieExists = true
		res.MatchedItems = matched
		return res, nil
	}
	for i := range matched {
		eps, eerr := c.GetShowSeasonEpisodes(ctx, matched[i].ItemID)
		if eerr != nil {
			return MediaPresence{}, eerr
		}
		matched[i].SeasonInfo = eps
		mergeSeasonEpisodesMap(res.SeasonEpisodes, eps)
	}
	res.MatchedItems = matched
	return res, nil
}

// ListAllMediaItemsWithSeasons 拉取 Plex 全部启用同步库的电影与剧集季集快照，写入 mediaserveritem。
func (c *PlexClient) ListAllMediaItemsWithSeasons(ctx context.Context) ([]MediaItem, error) {
	secs, err := c.FetchSections(ctx)
	if err != nil {
		return nil, err
	}
	var all []MediaItem
	var showIndices []int
	seen := make(map[string]struct{})
	for _, sec := range c.allowedSyncSections(secs) {
		if sec.Type != "movie" && sec.Type != "show" {
			continue
		}
		items, lerr := c.listSectionItems(ctx, sec, false)
		if lerr != nil {
			return all, lerr
		}
		for _, it := range items {
			if _, dup := seen[it.ItemID]; dup {
				continue
			}
			seen[it.ItemID] = struct{}{}
			if sec.Type == "show" || it.ItemType == string(domain.MediaTypeTV) {
				it.ItemType = string(domain.MediaTypeTV)
				showIndices = append(showIndices, len(all))
			} else {
				it.ItemType = string(domain.MediaTypeMovie)
			}
			all = append(all, it)
		}
	}
	// 12 路有界并发拉取剧集季集信息（替代上千次串行 HTTP，将 Plex 全库同步从 172-718s 压降至数秒）
	if len(showIndices) > 0 {
		workers := 12
		if len(showIndices) < workers {
			workers = len(showIndices)
		}
		ch := make(chan int, len(showIndices))
		for _, idx := range showIndices {
			ch <- idx
		}
		close(ch)
		var (
			wg         sync.WaitGroup
			errMu      sync.Mutex
			seasonErrs []error
		)
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range ch {
					if cerr := ctx.Err(); cerr != nil {
						errMu.Lock()
						seasonErrs = append(seasonErrs, cerr)
						errMu.Unlock()
						return
					}
					eps, eerr := c.GetShowSeasonEpisodes(ctx, all[idx].ItemID)
					if eerr != nil {
						errMu.Lock()
						seasonErrs = append(seasonErrs, fmt.Errorf("show %s(%s): %w", all[idx].Title, all[idx].ItemID, eerr))
						errMu.Unlock()
						continue
					}
					all[idx].SeasonInfo = eps
				}
			}()
		}
		wg.Wait()
		if len(seasonErrs) > 0 {
			return all, fmt.Errorf("plex: 拉取剧集季集信息失败(%d/%d): %w", len(seasonErrs), len(showIndices), errors.Join(seasonErrs...))
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return all, nil
}
