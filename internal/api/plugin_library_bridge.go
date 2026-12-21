package api

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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

	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	defaultPluginArtworkTTL = 20 * time.Minute
	maxPluginArtworkTTL     = 30 * time.Minute
	pluginArtworkPurpose    = "plugin_artwork"
	pluginArtworkHMACDomain = "mp-plugin-artwork-v1:"
)

var (
	pluginArtworkFallbackOnce   sync.Once
	pluginArtworkFallbackSecret string

	safeTMDBArtworkPathRe = regexp.MustCompile(`^/[A-Za-z0-9][A-Za-z0-9_.-]{0,127}\.(jpg|jpeg|png|webp)$`)
	safeTMDBSizeSegmentRe = regexp.MustCompile(`^(original|w\d{2,4})$`)
	seasonNumberRe        = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])s(?:eason)?\s*0*(\d{1,3})\b`)
	episodeNumberRe       = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])e(?:p|pisode)?\s*0*(\d{1,4})\b`)
	pureNumberRe          = regexp.MustCompile(`\d+`)
)

func getFallbackPluginArtworkSecret() string {
	pluginArtworkFallbackOnce.Do(func() {
		var buf [32]byte
		if _, err := rand.Read(buf[:]); err == nil {
			pluginArtworkFallbackSecret = hex.EncodeToString(buf[:])
		} else {
			pluginArtworkFallbackSecret = strconv.FormatInt(time.Now().UnixNano(), 16)
		}
	})
	return pluginArtworkFallbackSecret
}

func resolveEffectiveArtworkSecret(configured string) string {
	if s := strings.TrimSpace(configured); s != "" {
		return s
	}
	return getFallbackPluginArtworkSecret()
}

// pluginArtworkClaims 是社区隔离 iframe 短时封面签名令牌的载荷（严禁包含任何上游密钥或内网地址）。
type pluginArtworkClaims struct {
	Purpose string `json:"pur"`
	Kind    string `json:"k"`             // tmdb | mediaserver
	Path    string `json:"p,omitempty"`   // Kind=="tmdb" 时为规范化 /<file>.<ext>
	Server  string `json:"srv,omitempty"` // Kind=="mediaserver" 时为已配置媒体服务器名称
	ItemID  string `json:"iid,omitempty"` // Kind=="mediaserver" 时为已校验 item_id
	ImgType string `json:"it,omitempty"`  // Primary | Backdrop
	Tag     string `json:"tag,omitempty"` // 已校验 image tag
	Width   int    `json:"w,omitempty"`   // 安全宽度档位
	Exp     int64  `json:"exp"`           // Unix 秒
}

func computePluginArtworkHMAC(secret, payload string) string {
	h := hmac.New(sha256.New, []byte(secret))
	_, _ = h.Write([]byte(pluginArtworkHMACDomain))
	_, _ = h.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}

// SignPluginArtworkToken 为社区隔离 iframe 签发受控封面短时只读令牌（HMAC-SHA256，默认 20 分钟过期）。
func SignPluginArtworkToken(secret string, claims pluginArtworkClaims, ttl time.Duration) (string, int64, error) {
	effSecret := resolveEffectiveArtworkSecret(secret)
	if ttl <= 0 {
		ttl = defaultPluginArtworkTTL
	}
	if ttl > maxPluginArtworkTTL {
		ttl = maxPluginArtworkTTL
	}
	exp := time.Now().Add(ttl).Unix()
	claims.Purpose = pluginArtworkPurpose
	claims.Exp = exp
	raw, err := json.Marshal(claims)
	if err != nil {
		return "", 0, err
	}
	b64 := base64.RawURLEncoding.EncodeToString(raw)
	mac := computePluginArtworkHMAC(effSecret, b64)
	return b64 + "." + mac, exp, nil
}

// VerifyPluginArtworkToken 校验封面签名令牌的完整性、用途与过期时间。
func VerifyPluginArtworkToken(secret, token string, now time.Time) (*pluginArtworkClaims, bool) {
	effSecret := resolveEffectiveArtworkSecret(secret)
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, false
	}
	expected := computePluginArtworkHMAC(effSecret, parts[0])
	if !hmac.Equal([]byte(expected), []byte(parts[1])) {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, false
	}
	var claims pluginArtworkClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, false
	}
	if claims.Purpose != pluginArtworkPurpose {
		return nil, false
	}
	if now.Unix() > claims.Exp {
		return nil, false
	}
	return &claims, true
}

// ==================== 宿主只读媒体库桥接适配器 ====================

type pluginLibraryAdapter struct {
	db         *db.DB
	ms         *mediaserver.Manager
	cfg        *config.Manager
	signSecret string
}

type authorizedLibraryRoot struct {
	Storage    string
	RootPath   string
	MediaType  domain.MediaType
	IsStrmRoot bool
}

type aggregatedLibraryWork struct {
	item          pluginsdk.LibraryMediaItem
	originalTitle string
	seasonsSet    map[int]struct{}
	targetsByKey  map[string]pluginsdk.LibraryTargetItem
}

func buildAuthorizedLibraryRoots(dirs []pluginsdk.DirectoryMapping) []authorizedLibraryRoot {
	if len(dirs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(dirs)*2)
	roots := make([]authorizedLibraryRoot, 0, len(dirs)*2)
	addRoot := func(storage, rawPath string, mt domain.MediaType, isStrm bool) {
		normPath, ok := normalizeLibraryPath(rawPath)
		if !ok {
			return
		}
		normStorage := normalizeLibraryStorage(storage)
		key := normStorage + "\x00" + normPath + "\x00" + strconv.FormatBool(isStrm)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		roots = append(roots, authorizedLibraryRoot{
			Storage:    normStorage,
			RootPath:   normPath,
			MediaType:  mt,
			IsStrmRoot: isStrm,
		})
	}
	for _, d := range dirs {
		mt := domain.NormalizeMediaType(d.MediaType)
		libStorage := strings.TrimSpace(d.LibraryStorage)
		if libStorage == "" {
			libStorage = strings.TrimSpace(d.Storage)
		}
		if strings.TrimSpace(d.LibraryPath) != "" {
			addRoot(libStorage, d.LibraryPath, mt, false)
		}
		if strings.TrimSpace(d.StrmPath) != "" {
			addRoot("local", d.StrmPath, mt, true)
		}
	}
	return roots
}

func matchAuthorizedRoot(roots []authorizedLibraryRoot, storage, rawPath string, wantStrmOnly bool) (authorizedLibraryRoot, string, bool) {
	normPath, ok := normalizeLibraryPath(rawPath)
	if !ok {
		return authorizedLibraryRoot{}, "", false
	}
	normStorage := normalizeLibraryStorage(storage)
	var best authorizedLibraryRoot
	bestLen := -1
	for _, r := range roots {
		if wantStrmOnly && !r.IsStrmRoot {
			continue
		}
		if r.Storage != normStorage {
			continue
		}
		if !isPathWithinLibraryRoot(normPath, r.RootPath) {
			continue
		}
		if len(r.RootPath) > bestLen {
			best = r
			bestLen = len(r.RootPath)
		}
	}
	if bestLen < 0 {
		return authorizedLibraryRoot{}, "", false
	}
	return best, normPath, true
}

func sanitizePluginPickCode(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > 128 {
		return ""
	}
	low := strings.ToLower(s)
	if strings.Contains(low, "://") || strings.Contains(low, "cookie") || strings.Contains(low, "token=") || strings.ContainsAny(s, " \t\r\n;?") {
		return ""
	}
	return s
}

func resolveAuthorizedTarget(roots []authorizedLibraryRoot, rec db.TransferLibraryFileRecord) (storage, normPath, pickCode string, isStrm bool, dirType domain.MediaType, ok bool) {
	destStorage := normalizeLibraryStorage(rec.DestStorage)
	strmStorage := normalizeLibraryStorage(rec.StrmStorageSlug)
	safePick := sanitizePluginPickCode(rec.PickCode)

	isCloudDest := destStorage != "local"
	isCloudStrm := rec.StrmStorageSlug != "" && strmStorage != "local"

	// 1. 云盘记录：优先匹配已授权云盘媒体库目录，若未授权云盘目录则回落检查已授权 STRM 目录
	if isCloudDest || isCloudStrm {
		cloudStorage := destStorage
		if !isCloudDest && isCloudStrm {
			cloudStorage = strmStorage
		}
		cloudPath := strings.TrimSpace(rec.CloudPath)
		if cloudPath == "" {
			cloudPath = strings.TrimSpace(rec.Dest)
		}
		if root, matchedPath, matched := matchAuthorizedRoot(roots, cloudStorage, cloudPath, false); matched {
			return cloudStorage, matchedPath, safePick, strings.EqualFold(path.Ext(matchedPath), ".strm"), root.MediaType, true
		}
		if strings.TrimSpace(rec.StrmPath) != "" {
			if root, matchedStrm, matched := matchAuthorizedRoot(roots, "local", rec.StrmPath, true); matched {
				return "local", matchedStrm, safePick, true, root.MediaType, true
			}
		}
		return "", "", "", false, domain.MediaTypeUnknown, false
	}

	// 2. 本地记录：严格检查 dest 落在本地授权目录或 STRM 目录内
	if strings.TrimSpace(rec.Dest) != "" {
		destIsStrm := strings.EqualFold(path.Ext(strings.TrimSpace(rec.Dest)), ".strm")
		if root, matchedPath, matched := matchAuthorizedRoot(roots, "local", rec.Dest, false); matched {
			if destIsStrm || !root.IsStrmRoot {
				return "local", matchedPath, safePick, destIsStrm, root.MediaType, true
			}
		}
	}
	if strings.TrimSpace(rec.StrmPath) != "" {
		if root, matchedStrm, matched := matchAuthorizedRoot(roots, "local", rec.StrmPath, true); matched {
			return "local", matchedStrm, safePick, true, root.MediaType, true
		}
	}
	return "", "", "", false, domain.MediaTypeUnknown, false
}

func buildStableLibraryMediaID(typeKey string, tmdbID int, title, year string) string {
	if tmdbID > 0 {
		return fmt.Sprintf("tmdb:%s:%d", typeKey, tmdbID)
	}
	normTitle := normalizeWorkTitleKey(title)
	if normTitle == "" {
		normTitle = strings.ToLower(strings.TrimSpace(title))
	}
	sum := sha256.Sum256([]byte(typeKey + "\x00" + normTitle + "\x00" + normalizeWorkYear(year)))
	return fmt.Sprintf("work:%s:%s", typeKey, hex.EncodeToString(sum[:8]))
}

func buildStableLibraryFileID(storage, normPath string) string {
	sum := sha256.Sum256([]byte(normalizeLibraryStorage(storage) + "\x00" + normPath))
	return "file:" + hex.EncodeToString(sum[:8])
}

func parseLibrarySeasonNumber(rawSeason, filePath string) *int {
	if n, ok := extractFirstSeasonInt(rawSeason); ok {
		return &n
	}
	if filePath != "" {
		if n, ok := extractFirstSeasonInt(filePath); ok {
			return &n
		}
	}
	return nil
}

func extractFirstSeasonInt(raw string) (int, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	if m := seasonNumberRe.FindStringSubmatch(s); len(m) == 2 {
		if v, err := strconv.Atoi(m[1]); err == nil && v >= 0 {
			return v, true
		}
	}
	// 纯数字或 "01" / "1-2" 形态仅在非路径短串时解析
	if !strings.Contains(s, "/") && len(s) <= 16 {
		if m := pureNumberRe.FindString(s); m != "" {
			if v, err := strconv.Atoi(m); err == nil && v >= 0 && v < 1000 {
				return v, true
			}
		}
	}
	return 0, false
}

func parseLibraryEpisodeNumber(rawEpisode, filePath string, isMovie bool) *int {
	if isMovie {
		return nil
	}
	if n, ok := extractFirstEpisodeInt(rawEpisode); ok {
		return &n
	}
	if filePath != "" {
		if n, ok := extractFirstEpisodeInt(path.Base(filePath)); ok {
			return &n
		}
	}
	return nil
}

func extractFirstEpisodeInt(raw string) (int, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	if m := episodeNumberRe.FindStringSubmatch(s); len(m) == 2 {
		if v, err := strconv.Atoi(m[1]); err == nil && v >= 0 {
			return v, true
		}
	}
	if !strings.Contains(s, "/") && len(s) <= 16 {
		if m := pureNumberRe.FindString(s); m != "" {
			if v, err := strconv.Atoi(m); err == nil && v >= 0 && v < 100000 {
				return v, true
			}
		}
	}
	return 0, false
}

func normalizeSafeArtworkRefForItem(raw string, cfg *config.Manager, ctx context.Context) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if tmdbPath, ok := extractSafeTMDBArtworkPath(ctx, trimmed, cfg); ok {
		return tmdbPath
	}
	if _, ok := parseControlledMediaServerArtworkRef(trimmed); ok {
		return trimmed
	}
	return ""
}

func buildControlledMediaServerArtworkRef(server, itemID, imgType, tag string) string {
	srv := strings.TrimSpace(server)
	if srv == "" {
		return ""
	}
	safeID, err := mediaserver.SanitizeItemID(itemID)
	if err != nil || safeID == "" {
		return ""
	}
	if imgType != "Backdrop" {
		imgType = "Primary"
	}
	q := url.Values{}
	q.Set("type", imgType)
	if cleanTag, err := mediaserver.SanitizeImageTag(tag); err == nil && cleanTag != "" {
		q.Set("tag", cleanTag)
	}
	return fmt.Sprintf("ms://%s/%s?%s", url.PathEscape(srv), safeID, q.Encode())
}

func (a *pluginLibraryAdapter) buildAuthorizedWorks(ctx context.Context, allowedDirs []pluginsdk.DirectoryMapping) ([]*aggregatedLibraryWork, string, error) {
	roots := buildAuthorizedLibraryRoots(allowedDirs)
	if a.db == nil || len(roots) == 0 {
		return nil, "transfer_history", nil
	}

	transfers, err := a.db.ListSuccessfulTransferLibraryFiles(ctx, 0)
	if err != nil {
		return nil, "transfer_history", err
	}

	works := make([]*aggregatedLibraryWork, 0, len(transfers)/2+1)
	byTMDB := make(map[string]*aggregatedLibraryWork)
	byTitle := make(map[string]*aggregatedLibraryWork)

	for _, tr := range transfers {
		storage, normPath, pickCode, isStrm, dirType, allowed := resolveAuthorizedTarget(roots, tr)
		if !allowed {
			continue
		}
		title := strings.TrimSpace(tr.Title)
		if title == "" {
			continue
		}
		mt := resolveCandidateMediaType(tr.Type, dirType)
		typeKey := normalizeWorkTypeKey(mt)
		if typeKey != "tv" {
			typeKey = "movie"
		}
		year := normalizeWorkYear(tr.Year)
		normTitle := normalizeWorkTitleKey(title)
		titleKey := ""
		if normTitle != "" {
			titleKey = typeKey + ":" + normTitle + ":" + year
		}
		tmdbKey := ""
		if tr.TMDBID > 0 {
			tmdbKey = fmt.Sprintf("%s:%d", typeKey, tr.TMDBID)
		}

		var work *aggregatedLibraryWork
		if tmdbKey != "" {
			work = byTMDB[tmdbKey]
		}
		if work == nil && titleKey != "" {
			if existing := byTitle[titleKey]; existing != nil {
				if existing.item.TMDBID == 0 || tr.TMDBID == 0 || existing.item.TMDBID == tr.TMDBID {
					work = existing
				}
			}
		}

		posterRef := normalizeSafeArtworkRefForItem(tr.Image, a.cfg, ctx)
		if work == nil {
			work = &aggregatedLibraryWork{
				item: pluginsdk.LibraryMediaItem{
					Type:       typeKey,
					Title:      title,
					Year:       year,
					TMDBID:     tr.TMDBID,
					IMDBID:     strings.TrimSpace(tr.IMDBID),
					PosterURL:  posterRef,
					ArtworkRef: posterRef,
					UpdatedAt:  strings.TrimSpace(tr.Date),
				},
				seasonsSet:   make(map[int]struct{}),
				targetsByKey: make(map[string]pluginsdk.LibraryTargetItem),
			}
			works = append(works, work)
		} else {
			if work.item.TMDBID <= 0 && tr.TMDBID > 0 {
				work.item.TMDBID = tr.TMDBID
			}
			if work.item.IMDBID == "" && strings.TrimSpace(tr.IMDBID) != "" {
				work.item.IMDBID = strings.TrimSpace(tr.IMDBID)
			}
			if work.item.Year == "" && year != "" {
				work.item.Year = year
			}
			if work.item.PosterURL == "" && posterRef != "" {
				work.item.PosterURL = posterRef
			}
			if tr.Date != "" && (work.item.UpdatedAt == "" || tr.Date > work.item.UpdatedAt) {
				work.item.UpdatedAt = tr.Date
			}
		}
		if tmdbKey != "" && byTMDB[tmdbKey] == nil {
			byTMDB[tmdbKey] = work
		}
		if titleKey != "" && byTitle[titleKey] == nil {
			byTitle[titleKey] = work
		}

		var seasonPtr *int
		var epPtr *int
		if typeKey == "tv" {
			seasonPtr = parseLibrarySeasonNumber(tr.Seasons, normPath)
			epPtr = parseLibraryEpisodeNumber(tr.Episodes, normPath, false)
			if seasonPtr != nil {
				work.seasonsSet[*seasonPtr] = struct{}{}
			}
		}

		targetKey := storage + "\x00" + normPath
		targetItem := pluginsdk.LibraryTargetItem{
			FileID:     buildStableLibraryFileID(storage, normPath),
			Storage:    storage,
			Path:       normPath,
			PickCode:   pickCode,
			FileName:   path.Base(normPath),
			Size:       tr.Size,
			Season:     seasonPtr,
			Episode:    epPtr,
			TransferID: tr.ID,
			IsSTRM:     isStrm,
			UpdatedAt:  strings.TrimSpace(tr.Date),
		}
		if prev, exists := work.targetsByKey[targetKey]; !exists ||
			targetItem.UpdatedAt > prev.UpdatedAt ||
			(targetItem.UpdatedAt == prev.UpdatedAt && targetItem.TransferID > prev.TransferID) {
			work.targetsByKey[targetKey] = targetItem
		}
	}

	source := "transfer_history"
	// 可选使用既有 mediaserveritem 为已授权作品补全元数据与受控封面引用（纯数据库读取，零扫盘、零远程刮削）
	if len(works) > 0 {
		if msItems, msErr := a.db.ListMediaServerLibraryCandidates(ctx, 0); msErr == nil && len(msItems) > 0 {
			enriched := false
			for _, ms := range msItems {
				mt := resolveCandidateMediaType(ms.ItemType, domain.MediaTypeUnknown)
				typeKey := normalizeWorkTypeKey(mt)
				if typeKey != "tv" {
					typeKey = "movie"
				}
				var work *aggregatedLibraryWork
				if ms.TMDBID > 0 {
					work = byTMDB[fmt.Sprintf("%s:%d", typeKey, ms.TMDBID)]
				}
				if work == nil {
					normTitle := normalizeWorkTitleKey(ms.Title)
					if normTitle != "" {
						cand := byTitle[typeKey+":"+normTitle+":"+normalizeWorkYear(ms.Year)]
						if cand != nil && (cand.item.TMDBID == 0 || ms.TMDBID == 0 || cand.item.TMDBID == ms.TMDBID) {
							work = cand
						}
					}
				}
				if work == nil {
					continue
				}
				enriched = true
				if work.originalTitle == "" && strings.TrimSpace(ms.OriginalTitle) != "" {
					work.originalTitle = strings.TrimSpace(ms.OriginalTitle)
				}
				if work.item.IMDBID == "" && strings.TrimSpace(ms.IMDBID) != "" {
					work.item.IMDBID = strings.TrimSpace(ms.IMDBID)
				}
				noteMeta := extractMediaServerNoteMeta(ms.Note)
				if work.item.PosterURL == "" {
					if ref := normalizeSafeArtworkRefForItem(noteMeta.PosterPath, a.cfg, ctx); ref != "" {
						work.item.PosterURL = ref
					} else if msRef := buildControlledMediaServerArtworkRef(ms.Server, ms.ItemID, "Primary", noteMeta.PrimaryImageTag); msRef != "" {
						work.item.PosterURL = msRef
					}
				}
				if work.item.BackdropURL == "" {
					if ref := normalizeSafeArtworkRefForItem(noteMeta.BackdropPath, a.cfg, ctx); ref != "" {
						work.item.BackdropURL = ref
					} else if len(noteMeta.BackdropImageTags) > 0 {
						if msRef := buildControlledMediaServerArtworkRef(ms.Server, ms.ItemID, "Backdrop", noteMeta.BackdropImageTags[0]); msRef != "" {
							work.item.BackdropURL = msRef
						}
					}
				}
			}
			if enriched {
				source = "transfer_history+mediaserver"
			}
		}
	}

	// 收尾：计算确定性 MediaID、FileCount、Seasons 与首选 ArtworkRef
	for _, w := range works {
		w.item.MediaID = buildStableLibraryMediaID(w.item.Type, w.item.TMDBID, w.item.Title, w.item.Year)
		w.item.FileCount = len(w.targetsByKey)
		if len(w.seasonsSet) > 0 {
			seasons := make([]int, 0, len(w.seasonsSet))
			for s := range w.seasonsSet {
				seasons = append(seasons, s)
			}
			sort.Ints(seasons)
			w.item.Seasons = seasons
			w.item.SeasonCount = len(seasons)
		}
		if w.item.ArtworkRef == "" {
			if w.item.PosterURL != "" {
				w.item.ArtworkRef = w.item.PosterURL
			} else if w.item.BackdropURL != "" {
				w.item.ArtworkRef = w.item.BackdropURL
			}
		}
	}

	// 确定性全序排列：UpdatedAt 降序 -> Title 升序 -> Year 升序 -> MediaID 升序（保证跨页零重复/零漏项）
	sort.SliceStable(works, func(i, j int) bool {
		aItem, bItem := works[i].item, works[j].item
		if aItem.UpdatedAt != bItem.UpdatedAt {
			return aItem.UpdatedAt > bItem.UpdatedAt
		}
		at, bt := strings.ToLower(aItem.Title), strings.ToLower(bItem.Title)
		if at != bt {
			return at < bt
		}
		if aItem.Year != bItem.Year {
			return aItem.Year < bItem.Year
		}
		return aItem.MediaID < bItem.MediaID
	})

	return works, source, nil
}

func normalizeLibraryQueryType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "movie", "电影":
		return "movie"
	case "tv", "电视剧":
		return "tv"
	default:
		return ""
	}
}

func matchesLibraryWorkQuery(w *aggregatedLibraryWork, rawQuery string) bool {
	kw := strings.TrimSpace(rawQuery)
	if kw == "" {
		return true
	}
	haystack := strings.ToLower(strings.TrimSpace(w.item.Title + " " + w.originalTitle + " " + w.item.Year))
	for _, tok := range strings.Fields(strings.ToLower(kw)) {
		if !strings.Contains(haystack, tok) {
			return false
		}
	}
	return true
}

func (a *pluginLibraryAdapter) ListLibraryMedia(ctx context.Context, rctx pluginhost.LibraryRequestContext, query pluginsdk.LibraryMediaQuery) (*pluginsdk.LibraryMediaPage, error) {
	page := query.Page
	if page < 1 {
		page = 1
	}
	pageSize := query.PageSize
	if pageSize <= 0 {
		pageSize = 30
	}
	if pageSize > 100 {
		pageSize = 100
	}
	wantType := normalizeLibraryQueryType(query.Type)

	works, source, err := a.buildAuthorizedWorks(ctx, rctx.AllowedDirs)
	if err != nil {
		return nil, err
	}

	filtered := make([]pluginsdk.LibraryMediaItem, 0, len(works))
	for _, w := range works {
		if wantType != "" && w.item.Type != wantType {
			continue
		}
		if !matchesLibraryWorkQuery(w, query.Query) {
			continue
		}
		filtered = append(filtered, w.item)
	}

	total := len(filtered)
	start := (page - 1) * pageSize
	if start >= total {
		return &pluginsdk.LibraryMediaPage{
			Items:    []pluginsdk.LibraryMediaItem{},
			Total:    total,
			Page:     page,
			PageSize: pageSize,
			HasMore:  false,
			Source:   source,
		}, nil
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	items := make([]pluginsdk.LibraryMediaItem, end-start)
	copy(items, filtered[start:end])

	return &pluginsdk.LibraryMediaPage{
		Items:    items,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
		HasMore:  end < total,
		Source:   source,
	}, nil
}

func (a *pluginLibraryAdapter) ListLibraryTargets(ctx context.Context, rctx pluginhost.LibraryRequestContext, query pluginsdk.LibraryTargetQuery) (*pluginsdk.LibraryTargetPage, error) {
	page := query.Page
	if page < 1 {
		page = 1
	}
	pageSize := query.PageSize
	if pageSize <= 0 {
		pageSize = 100
	}
	if pageSize > 200 {
		pageSize = 200
	}
	targetMediaID := strings.TrimSpace(query.MediaID)
	if targetMediaID == "" {
		return &pluginsdk.LibraryTargetPage{
			Items:    []pluginsdk.LibraryTargetItem{},
			Page:     page,
			PageSize: pageSize,
		}, nil
	}

	works, _, err := a.buildAuthorizedWorks(ctx, rctx.AllowedDirs)
	if err != nil {
		return nil, err
	}

	var matched *aggregatedLibraryWork
	for _, w := range works {
		if w.item.MediaID == targetMediaID {
			matched = w
			break
		}
	}
	if matched == nil {
		return &pluginsdk.LibraryTargetPage{
			MediaID:  targetMediaID,
			Items:    []pluginsdk.LibraryTargetItem{},
			Total:    0,
			Page:     page,
			PageSize: pageSize,
			HasMore:  false,
		}, nil
	}

	targets := make([]pluginsdk.LibraryTargetItem, 0, len(matched.targetsByKey))
	for _, item := range matched.targetsByKey {
		if query.Season != nil {
			if item.Season == nil || *item.Season != *query.Season {
				continue
			}
		}
		targets = append(targets, item)
	}

	// 稳定排序：Season -> Episode -> FileName -> Storage -> Path -> FileID
	sort.SliceStable(targets, func(i, j int) bool {
		aT, bT := targets[i], targets[j]
		aHasS, bHasS := aT.Season != nil, bT.Season != nil
		if aHasS != bHasS {
			return aHasS
		}
		if aHasS && *aT.Season != *bT.Season {
			return *aT.Season < *bT.Season
		}
		aHasE, bHasE := aT.Episode != nil, bT.Episode != nil
		if aHasE != bHasE {
			return aHasE
		}
		if aHasE && *aT.Episode != *bT.Episode {
			return *aT.Episode < *bT.Episode
		}
		af, bf := strings.ToLower(aT.FileName), strings.ToLower(bT.FileName)
		if af != bf {
			return af < bf
		}
		if aT.Storage != bT.Storage {
			return aT.Storage < bT.Storage
		}
		if aT.Path != bT.Path {
			return aT.Path < bT.Path
		}
		return aT.FileID < bT.FileID
	})

	total := len(targets)
	start := (page - 1) * pageSize
	if start >= total {
		return &pluginsdk.LibraryTargetPage{
			MediaID:  targetMediaID,
			Items:    []pluginsdk.LibraryTargetItem{},
			Total:    total,
			Page:     page,
			PageSize: pageSize,
			HasMore:  false,
		}, nil
	}
	end := start + pageSize
	if end > total {
		end = total
	}
	pageItems := make([]pluginsdk.LibraryTargetItem, end-start)
	copy(pageItems, targets[start:end])

	return &pluginsdk.LibraryTargetPage{
		MediaID:  targetMediaID,
		Items:    pageItems,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
		HasMore:  end < total,
	}, nil
}

// ==================== 沙箱安全封面引用校验、签发与代理 ====================

type parsedMediaServerArtworkRef struct {
	Server  string
	ItemID  string
	ImgType string
	Tag     string
}

func isValidSafeTMDBArtworkPath(p string) bool {
	if p == "" || strings.Contains(p, "..") || strings.ContainsAny(p, "\\?#@%\x00") {
		return false
	}
	return safeTMDBArtworkPathRe.MatchString(strings.ToLower(p))
}

func resolveConfiguredTMDBImageHost(ctx context.Context, cfg *config.Manager) string {
	host := "image.tmdb.org"
	if cfg != nil {
		raw := strings.TrimSpace(cfg.GetString(ctx, "TMDB_IMAGE_DOMAIN", ""))
		raw = strings.TrimPrefix(raw, "https://")
		raw = strings.TrimPrefix(raw, "http://")
		if idx := strings.IndexByte(raw, '/'); idx >= 0 {
			raw = raw[:idx]
		}
		raw = strings.TrimSpace(raw)
		if raw != "" {
			host = raw
		}
	}
	return host
}

func extractSafeTMDBArtworkPath(ctx context.Context, raw string, cfg *config.Manager) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "//") {
		if isValidSafeTMDBArtworkPath(s) {
			return s, true
		}
		return "", false
	}
	u, err := url.Parse(s)
	if err != nil || u.User != nil {
		return "", false
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	allowedHost := strings.ToLower(strings.TrimSpace(resolveConfiguredTMDBImageHost(ctx, cfg)))
	if idx := strings.IndexByte(allowedHost, ':'); idx >= 0 {
		allowedHost = allowedHost[:idx]
	}
	if host != "image.tmdb.org" && (allowedHost == "" || host != allowedHost) {
		return "", false
	}
	// 仅允许标准 /t/p/<size>/<file>.<ext>
	cleanPath := strings.TrimPrefix(u.Path, "/t/p/")
	if cleanPath == u.Path {
		return "", false
	}
	parts := strings.Split(cleanPath, "/")
	if len(parts) != 2 || !safeTMDBSizeSegmentRe.MatchString(parts[0]) {
		return "", false
	}
	cand := "/" + parts[1]
	if !isValidSafeTMDBArtworkPath(cand) {
		return "", false
	}
	return cand, true
}

func parseControlledMediaServerArtworkRef(raw string) (parsedMediaServerArtworkRef, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return parsedMediaServerArtworkRef{}, false
	}
	if strings.HasPrefix(s, "ms://") {
		u, err := url.Parse(s)
		if err != nil || u.User != nil {
			return parsedMediaServerArtworkRef{}, false
		}
		server, uerr := url.PathUnescape(strings.TrimSpace(u.Host))
		if uerr != nil || strings.TrimSpace(server) == "" {
			return parsedMediaServerArtworkRef{}, false
		}
		rawID := strings.TrimPrefix(u.Path, "/")
		if rawID == "" || strings.Contains(rawID, "/") {
			return parsedMediaServerArtworkRef{}, false
		}
		itemID, ierr := url.PathUnescape(rawID)
		if ierr != nil {
			return parsedMediaServerArtworkRef{}, false
		}
		safeID, serr := mediaserver.SanitizeItemID(itemID)
		if serr != nil || safeID == "" {
			return parsedMediaServerArtworkRef{}, false
		}
		imgType := strings.TrimSpace(u.Query().Get("type"))
		if imgType == "" {
			imgType = "Primary"
		}
		if imgType != "Primary" && imgType != "Backdrop" {
			return parsedMediaServerArtworkRef{}, false
		}
		safeTag, terr := mediaserver.SanitizeImageTag(u.Query().Get("tag"))
		if terr != nil {
			return parsedMediaServerArtworkRef{}, false
		}
		return parsedMediaServerArtworkRef{
			Server:  strings.TrimSpace(server),
			ItemID:  itemID,
			ImgType: imgType,
			Tag:     safeTag,
		}, true
	}

	// 兼容宿主内部生成的 /api/v1/mediaserver/image/{item_id}?server=...&type=...&tag=...
	if strings.HasPrefix(s, "/api/v1/mediaserver/image/") {
		u, err := url.Parse(s)
		if err != nil {
			return parsedMediaServerArtworkRef{}, false
		}
		rawID := strings.TrimPrefix(u.Path, "/api/v1/mediaserver/image/")
		if rawID == "" || strings.Contains(rawID, "/") {
			return parsedMediaServerArtworkRef{}, false
		}
		itemID, ierr := url.PathUnescape(rawID)
		if ierr != nil {
			return parsedMediaServerArtworkRef{}, false
		}
		safeID, serr := mediaserver.SanitizeItemID(itemID)
		if serr != nil || safeID == "" {
			return parsedMediaServerArtworkRef{}, false
		}
		server := strings.TrimSpace(u.Query().Get("server"))
		if server == "" {
			return parsedMediaServerArtworkRef{}, false
		}
		imgType := strings.TrimSpace(u.Query().Get("type"))
		if imgType == "" {
			imgType = "Primary"
		}
		if imgType != "Primary" && imgType != "Backdrop" {
			return parsedMediaServerArtworkRef{}, false
		}
		safeTag, terr := mediaserver.SanitizeImageTag(u.Query().Get("tag"))
		if terr != nil {
			return parsedMediaServerArtworkRef{}, false
		}
		return parsedMediaServerArtworkRef{
			Server:  server,
			ItemID:  itemID,
			ImgType: imgType,
			Tag:     safeTag,
		}, true
	}
	return parsedMediaServerArtworkRef{}, false
}

func isDangerousOrExternalArtworkRef(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if strings.ContainsAny(s, "\x00\r\n\\") || strings.Contains(s, "..") {
		return true
	}
	if strings.HasPrefix(s, "//") {
		return true
	}
	low := strings.ToLower(s)
	if strings.HasPrefix(low, "http://") ||
		strings.HasPrefix(low, "https://") ||
		strings.HasPrefix(low, "file:") ||
		strings.HasPrefix(low, "ftp:") ||
		strings.HasPrefix(low, "javascript:") ||
		strings.HasPrefix(low, "data:") ||
		strings.HasPrefix(low, "gopher:") {
		return true
	}
	return false
}

func clampArtworkWidth(width int, imgType string) int {
	if width <= 0 {
		if imgType == "Backdrop" {
			return 1280
		}
		return 500
	}
	switch {
	case width <= 340:
		return 300
	case width <= 600:
		return 500
	case width <= 960:
		return 780
	default:
		return 1280
	}
}

func tmdbSizeSegmentForWidth(width int) string {
	switch clampArtworkWidth(width, "Primary") {
	case 300:
		return "w300"
	case 500:
		return "w500"
	case 780:
		return "w780"
	default:
		return "w1280"
	}
}

func (a *pluginLibraryAdapter) ResolveLibraryArtwork(ctx context.Context, _ pluginhost.LibraryRequestContext, req pluginsdk.ResolveLibraryArtworkRequest) (*pluginsdk.ResolveLibraryArtworkResponse, error) {
	ref := strings.TrimSpace(req.ArtworkRef)
	if ref == "" {
		ref = strings.TrimSpace(req.PosterURL)
	}
	if ref == "" {
		return &pluginsdk.ResolveLibraryArtworkResponse{URL: ""}, nil
	}

	kindHint := "Primary"
	if strings.EqualFold(strings.TrimSpace(req.Kind), "backdrop") {
		kindHint = "Backdrop"
	}

	// 1. 合法 TMDB 图片路径或官方 TMDB 图片 URL
	if tmdbPath, ok := extractSafeTMDBArtworkPath(ctx, ref, a.cfg); ok {
		width := clampArtworkWidth(req.Width, kindHint)
		tok, exp, err := SignPluginArtworkToken(a.signSecret, pluginArtworkClaims{
			Kind:    "tmdb",
			Path:    tmdbPath,
			ImgType: kindHint,
			Width:   width,
		}, defaultPluginArtworkTTL)
		if err != nil {
			return nil, err
		}
		return &pluginsdk.ResolveLibraryArtworkResponse{
			URL:       "/api/v1/plugin/artwork?token=" + url.QueryEscape(tok),
			ExpiresAt: exp,
		}, nil
	}

	// 2. 宿主受控媒体服务器图片引用（必须真实存在于 mediaserveritem 且服务器已配置）
	if msRef, ok := parseControlledMediaServerArtworkRef(ref); ok {
		if a.db == nil {
			return &pluginsdk.ResolveLibraryArtworkResponse{URL: ""}, nil
		}
		exists, err := a.db.MediaServerItemExists(ctx, msRef.Server, msRef.ItemID)
		if err != nil {
			return nil, err
		}
		if !exists {
			return &pluginsdk.ResolveLibraryArtworkResponse{URL: ""}, nil
		}
		if a.ms != nil {
			if cli, cerr := a.ms.GetClient(msRef.Server); cerr != nil || cli == nil {
				return &pluginsdk.ResolveLibraryArtworkResponse{URL: ""}, nil
			}
		}
		imgType := msRef.ImgType
		if strings.EqualFold(strings.TrimSpace(req.Kind), "backdrop") {
			imgType = "Backdrop"
		}
		width := clampArtworkWidth(req.Width, imgType)
		tok, exp, err := SignPluginArtworkToken(a.signSecret, pluginArtworkClaims{
			Kind:    "mediaserver",
			Server:  msRef.Server,
			ItemID:  msRef.ItemID,
			ImgType: imgType,
			Tag:     msRef.Tag,
			Width:   width,
		}, defaultPluginArtworkTTL)
		if err != nil {
			return nil, err
		}
		return &pluginsdk.ResolveLibraryArtworkResponse{
			URL:       "/api/v1/plugin/artwork?token=" + url.QueryEscape(tok),
			ExpiresAt: exp,
		}, nil
	}

	// 3. 拦截任意非法外部 URL、SSRF 目标、危险协议与路径穿越（严禁成为开放图片代理）
	if isDangerousOrExternalArtworkRef(ref) || strings.HasPrefix(ref, "ms://") || strings.HasPrefix(ref, "/api/v1/mediaserver/image/") {
		return nil, fmt.Errorf("%w: 不允许代理非法或非受控封面地址", pluginhost.ErrLibraryPolicyDenied)
	}

	// 4. 其他无害未知来源（如空图/未支持标识）安全返回空 URL
	return &pluginsdk.ResolveLibraryArtworkResponse{URL: ""}, nil
}

// ==================== 面向社区沙箱 iframe 的短时签名只读封面代理端点 ====================

func (s *Server) pluginArtworkSecret() string {
	if s != nil && s.deps.Config != nil && s.deps.Config.Bootstrap != nil {
		if sec := strings.TrimSpace(s.deps.Config.Bootstrap.ResourceSecretKey); sec != "" {
			return sec
		}
	}
	return resolveEffectiveArtworkSecret("")
}

func writePluginArtworkHeaders(w http.ResponseWriter, safeCT string, remainingSec int64, etag string) {
	if remainingSec < 60 {
		remainingSec = 60
	}
	if remainingSec > int64(maxPluginArtworkTTL/time.Second) {
		remainingSec = int64(maxPluginArtworkTTL / time.Second)
	}
	w.Header().Set("Content-Type", safeCT)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
	w.Header().Set("Cache-Control", fmt.Sprintf("private, max-age=%d", remainingSec))
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
}

// handlePluginArtwork 响应 GET /api/v1/plugin/artwork?token=...，供无 allow-same-origin、无 Cookie 社区 iframe 直接加载封面。
func (s *Server) handlePluginArtwork(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	claims, ok := VerifyPluginArtworkToken(s.pluginArtworkSecret(), r.URL.Query().Get("token"), now)
	if !ok {
		writeDetailError(w, http.StatusUnauthorized, "无效或已过期的插件封面签名令牌")
		return
	}
	remainingSec := claims.Exp - now.Unix()

	switch claims.Kind {
	case "tmdb":
		s.serveSignedTMDBArtwork(w, r, claims, remainingSec)
	case "mediaserver":
		s.serveSignedMediaServerArtwork(w, r, claims, remainingSec)
	default:
		writeDetailError(w, http.StatusForbidden, "不支持的封面代理目标类型")
	}
}

func (s *Server) serveSignedTMDBArtwork(w http.ResponseWriter, r *http.Request, claims *pluginArtworkClaims, remainingSec int64) {
	if claims == nil || !isValidSafeTMDBArtworkPath(claims.Path) {
		writeDetailError(w, http.StatusForbidden, "非法的 TMDB 封面路径")
		return
	}
	host := resolveConfiguredTMDBImageHost(r.Context(), s.deps.Config)
	if strings.ContainsAny(host, "/\\?#\x00 ") {
		host = "image.tmdb.org"
	}
	scheme := "https"
	if s.deps.Config != nil {
		rawCfg := strings.TrimSpace(s.deps.Config.GetString(r.Context(), "TMDB_IMAGE_DOMAIN", ""))
		if strings.HasPrefix(strings.ToLower(rawCfg), "http://") {
			scheme = "http"
		}
	}
	sizeSeg := tmdbSizeSegmentForWidth(claims.Width)
	imgURL := fmt.Sprintf("%s://%s/t/p/%s%s", scheme, host, sizeSeg, claims.Path)

	parsedImgURL, parseErr := url.Parse(imgURL)
	if parseErr != nil || parsedImgURL.User != nil || strings.TrimSpace(parsedImgURL.Hostname()) == "" {
		writeDetailError(w, http.StatusForbidden, "目标封面地址被安全策略拦截")
		return
	}

	needsPreCacheValidate := isLocalOrNonCanonicalIPHost(parsedImgURL.Hostname())
	if needsPreCacheValidate {
		if err := notify.ValidateExternalURL(r.Context(), imgURL, false); err != nil {
			writeDetailError(w, http.StatusForbidden, "目标封面地址被 SSRF 安全策略拦截")
			return
		}
	}

	proxyStr := strings.TrimSpace(s.resolveProxyURL(r.Context()))
	cacheKey := proxyStr + "\x00" + imgURL

	// 复用宿主海报热缓存（与 /api/v1/system/img 共用 32MB 有界内存缓存）
	now := time.Now()
	imgMemCacheMu.RLock()
	startGen := imgMemCacheGen
	cached, hit := imgMemCache[cacheKey]
	imgMemCacheMu.RUnlock()
	if hit && now.Before(cached.expiresAt) {
		safeCT, validCT := validateSafeProxyImageContentType(cached.contentType)
		if validCT {
			writePluginArtworkHeaders(w, safeCT, remainingSec, cached.etag)
			if cached.etag != "" && r.Header.Get("If-None-Match") == cached.etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write(cached.body)
			}
			return
		}
	}

	if !needsPreCacheValidate {
		if err := notify.ValidateExternalURL(r.Context(), imgURL, false); err != nil {
			writeDetailError(w, http.StatusForbidden, "目标封面地址被 SSRF 安全策略拦截")
			return
		}
	}

	sfKey := fmt.Sprintf("plugin-art\x00%d\x00%s", startGen, cacheKey)
	sfCh := imgProxyFetchSF.DoChan(sfKey, func() (any, error) {
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 12*time.Second)
		defer cancel()

		cli := s.getImageProxyClientWithPolicy(fetchCtx, false)
		req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, imgURL, nil)
		if err != nil {
			return &imgProxyFetchResult{errStatus: http.StatusBadRequest, errMsg: "构造封面请求失败"}, nil
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
		req.Header.Set("Accept", "image/avif,image/webp,image/apng,image/*,*/*;q=0.8")

		resp, err := cli.Do(req)
		if err != nil {
			if errors.Is(err, notify.ErrSSRFBlocked) {
				return &imgProxyFetchResult{errStatus: http.StatusForbidden, errMsg: "目标封面地址被 SSRF 安全策略拦截"}, nil
			}
			return &imgProxyFetchResult{errStatus: http.StatusBadGateway, errMsg: "获取封面失败"}, nil
		}
		defer resp.Body.Close()

		if resp.StatusCode == http.StatusNotFound {
			return &imgProxyFetchResult{errStatus: http.StatusNotFound, errMsg: "封面不存在"}, nil
		}
		safeCT, validCT := validateSafeProxyImageContentType(resp.Header.Get("Content-Type"))
		if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices || !validCT {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			return &imgProxyFetchResult{errStatus: http.StatusBadGateway, errMsg: "目标响应非有效安全图片"}, nil
		}
		data, rerr := io.ReadAll(io.LimitReader(resp.Body, 15*1024*1024))
		if rerr != nil || len(data) == 0 {
			return &imgProxyFetchResult{errStatus: http.StatusBadGateway, errMsg: "读取封面数据失败"}, nil
		}
		etag := fmt.Sprintf(`"%x-%d"`, fnv32aBytes(data), len(data))
		if len(data) <= imgMemCacheMaxItem {
			imgMemCacheMu.Lock()
			if imgMemCacheGen == startGen {
				if imgMemCacheBytes+int64(len(data)) > imgMemCacheMaxBytes {
					for k, v := range imgMemCache {
						delete(imgMemCache, k)
						imgMemCacheBytes -= int64(len(v.body))
						if imgMemCacheBytes+int64(len(data)) <= imgMemCacheMaxBytes/2 {
							break
						}
					}
					if imgMemCacheBytes < 0 {
						imgMemCacheBytes = 0
					}
				}
				if old, exists := imgMemCache[cacheKey]; exists {
					imgMemCacheBytes -= int64(len(old.body))
				}
				imgMemCache[cacheKey] = cachedImageEntry{
					contentType: safeCT,
					etag:        etag,
					body:        data,
					expiresAt:   time.Now().Add(imgMemCacheTTL),
				}
				imgMemCacheBytes += int64(len(data))
			}
			imgMemCacheMu.Unlock()
		}
		return &imgProxyFetchResult{
			contentType: safeCT,
			etag:        etag,
			body:        data,
			statusCode:  http.StatusOK,
		}, nil
	})

	select {
	case <-r.Context().Done():
		return
	case sfRes := <-sfCh:
		res, ok := sfRes.Val.(*imgProxyFetchResult)
		if !ok || res == nil || len(res.body) == 0 {
			status := http.StatusBadGateway
			msg := "获取封面失败"
			if res != nil && res.errStatus != 0 {
				status = res.errStatus
				msg = res.errMsg
			}
			writeDetailError(w, status, msg)
			return
		}
		writePluginArtworkHeaders(w, res.contentType, remainingSec, res.etag)
		if res.etag != "" && r.Header.Get("If-None-Match") == res.etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(res.body)
		}
	}
}

func (s *Server) serveSignedMediaServerArtwork(w http.ResponseWriter, r *http.Request, claims *pluginArtworkClaims, remainingSec int64) {
	if claims == nil || s.deps.MediaServer == nil || s.deps.DB == nil {
		writeDetailError(w, http.StatusNotFound, "媒体服务器封面不可用")
		return
	}
	if _, err := mediaserver.SanitizeItemID(claims.ItemID); err != nil {
		writeDetailError(w, http.StatusForbidden, "非法的媒体服务器条目 ID")
		return
	}
	imgType := claims.ImgType
	if imgType == "" {
		imgType = "Primary"
	}
	if imgType != "Primary" && imgType != "Backdrop" {
		writeDetailError(w, http.StatusForbidden, "非法的媒体服务器封面类型")
		return
	}
	safeTag, err := mediaserver.SanitizeImageTag(claims.Tag)
	if err != nil {
		writeDetailError(w, http.StatusForbidden, "非法的媒体服务器封面标签")
		return
	}
	exists, err := s.deps.DB.MediaServerItemExists(r.Context(), claims.Server, claims.ItemID)
	if err != nil || !exists {
		writeDetailError(w, http.StatusNotFound, "媒体服务器条目不存在")
		return
	}
	cli := s.resolveMediaServerImageClient(claims.Server)
	if cli == nil {
		writeDetailError(w, http.StatusNotFound, "媒体服务器实例不存在")
		return
	}
	maxWidth := clampArtworkWidth(claims.Width, imgType)
	proxyCtx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()

	var (
		data []byte
		ct   string
	)
	switch c := cli.(type) {
	case *mediaserver.PlexClient:
		body, rawCT, ferr := c.FetchImage(proxyCtx, claims.ItemID, imgType, maxWidth, false)
		if ferr != nil {
			writeDetailError(w, http.StatusNotFound, "媒体服务器封面不存在")
			return
		}
		defer body.Close()
		ct = rawCT
		data, err = io.ReadAll(io.LimitReader(body, 8<<20))
		if err != nil || len(data) == 0 {
			writeDetailError(w, http.StatusBadGateway, "读取媒体服务器封面失败")
			return
		}
	case *mediaserver.UgreenClient:
		body, rawCT, statusCode, ferr := c.FetchImage(proxyCtx, claims.ItemID, imgType, maxWidth)
		if ferr != nil || statusCode != http.StatusOK {
			writeDetailError(w, http.StatusNotFound, "媒体服务器封面不存在")
			return
		}
		ct = rawCT
		data = body
	case *mediaserver.EmbyJellyfinClient:
		body, rawCT, statusCode, ferr := c.FetchImageWithTag(proxyCtx, claims.ItemID, imgType, safeTag, maxWidth)
		if ferr != nil || statusCode != http.StatusOK {
			if statusCode == http.StatusBadGateway {
				writeDetailError(w, http.StatusBadGateway, "媒体服务器返回非安全图片响应")
				return
			}
			writeDetailError(w, http.StatusNotFound, "媒体服务器封面不存在")
			return
		}
		ct = rawCT
		data = body
	default:
		writeDetailError(w, http.StatusNotFound, "不支持的媒体服务器类型")
		return
	}

	safeCT, validCT := validateSafeProxyImageContentType(ct)
	if !validCT {
		writeDetailError(w, http.StatusBadGateway, "上游响应非有效安全图片")
		return
	}
	etag := fmt.Sprintf(`"%x-%d"`, fnv32aBytes(data), len(data))
	writePluginArtworkHeaders(w, safeCT, remainingSec, etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}
