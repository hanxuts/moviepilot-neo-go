package metadata

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// ScrapingPolicy 描述单类刮削资产的落盘策略。
type ScrapingPolicy string

const (
	ScrapingPolicySkip        ScrapingPolicy = "skip"
	ScrapingPolicyMissingOnly ScrapingPolicy = "missingOnly"
	ScrapingPolicyOverwrite   ScrapingPolicy = "overwrite"
)

// ScrapingSwitches 对齐前端系统设置「ScrapingSwitchs」全部 12 项刮削三态策略。
type ScrapingSwitches struct {
	MovieNFO      ScrapingPolicy `json:"movie_nfo"`
	MoviePoster   ScrapingPolicy `json:"movie_poster"`
	MovieBackdrop ScrapingPolicy `json:"movie_backdrop"`
	MovieLogo     ScrapingPolicy `json:"movie_logo"`
	MovieThumb    ScrapingPolicy `json:"movie_thumb"`

	TVNFO        ScrapingPolicy `json:"tv_nfo"`
	TVPoster     ScrapingPolicy `json:"tv_poster"`
	TVBackdrop   ScrapingPolicy `json:"tv_backdrop"`
	TVLogo       ScrapingPolicy `json:"tv_logo"`
	SeasonPoster ScrapingPolicy `json:"season_poster"`
	EpisodeNFO   ScrapingPolicy `json:"episode_nfo"`
	EpisodeThumb ScrapingPolicy `json:"episode_thumb"`
}

// DefaultScrapingSwitches 返回默认刮削三态（全部 missingOnly，与前端设置默认值完全一致）。
func DefaultScrapingSwitches() ScrapingSwitches {
	return ScrapingSwitches{
		MovieNFO:      ScrapingPolicyMissingOnly,
		MoviePoster:   ScrapingPolicyMissingOnly,
		MovieBackdrop: ScrapingPolicyMissingOnly,
		MovieLogo:     ScrapingPolicyMissingOnly,
		MovieThumb:    ScrapingPolicyMissingOnly,
		TVNFO:         ScrapingPolicyMissingOnly,
		TVPoster:      ScrapingPolicyMissingOnly,
		TVBackdrop:    ScrapingPolicyMissingOnly,
		TVLogo:        ScrapingPolicyMissingOnly,
		SeasonPoster:  ScrapingPolicyMissingOnly,
		EpisodeNFO:    ScrapingPolicyMissingOnly,
		EpisodeThumb:  ScrapingPolicyMissingOnly,
	}
}

// normalizeScrapingSwitches 仅对空字段补齐默认 missingOnly，严禁覆盖调用方已显式指定的单项策略。
func normalizeScrapingSwitches(sw ScrapingSwitches) ScrapingSwitches {
	if sw == (ScrapingSwitches{}) {
		return DefaultScrapingSwitches()
	}
	fill := func(p ScrapingPolicy) ScrapingPolicy {
		if strings.TrimSpace(string(p)) == "" {
			return ScrapingPolicyMissingOnly
		}
		return ParseScrapingPolicy(p)
	}
	return ScrapingSwitches{
		MovieNFO:      fill(sw.MovieNFO),
		MoviePoster:   fill(sw.MoviePoster),
		MovieBackdrop: fill(sw.MovieBackdrop),
		MovieLogo:     fill(sw.MovieLogo),
		MovieThumb:    fill(sw.MovieThumb),
		TVNFO:         fill(sw.TVNFO),
		TVPoster:      fill(sw.TVPoster),
		TVBackdrop:    fill(sw.TVBackdrop),
		TVLogo:        fill(sw.TVLogo),
		SeasonPoster:  fill(sw.SeasonPoster),
		EpisodeNFO:    fill(sw.EpisodeNFO),
		EpisodeThumb:  fill(sw.EpisodeThumb),
	}
}

// ParseScrapingPolicy 归一解析刮削三态枚举，兼容 missingOnly/missing_only/skip/never/overwrite/always 及布尔值。
func ParseScrapingPolicy(raw any) ScrapingPolicy {
	if raw == nil {
		return ScrapingPolicyMissingOnly
	}
	switch v := raw.(type) {
	case bool:
		if v {
			return ScrapingPolicyMissingOnly
		}
		return ScrapingPolicySkip
	case ScrapingPolicy:
		raw = string(v)
	}
	s := strings.ToLower(strings.TrimSpace(fmt.Sprint(raw)))
	switch s {
	case "skip", "never", "none", "off", "false", "0":
		return ScrapingPolicySkip
	case "overwrite", "always", "force", "all":
		return ScrapingPolicyOverwrite
	case "", "missingonly", "missing_only", "missing", "missing-only", "true", "1":
		return ScrapingPolicyMissingOnly
	default:
		return ScrapingPolicyMissingOnly
	}
}

// ParseScrapingSwitches 将 systemconfig 中存储的 ScrapingSwitchs（map / JSON 字符串 / bytes）解析为强类型策略。
func ParseScrapingSwitches(raw any) ScrapingSwitches {
	sw := DefaultScrapingSwitches()
	if raw == nil {
		return sw
	}
	var m map[string]any
	switch v := raw.(type) {
	case map[string]any:
		m = v
	case map[string]string:
		m = make(map[string]any, len(v))
		for k, val := range v {
			m[k] = val
		}
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed != "" {
			_ = json.Unmarshal([]byte(trimmed), &m)
		}
	case []byte:
		if len(bytes.TrimSpace(v)) > 0 {
			_ = json.Unmarshal(v, &m)
		}
	default:
		if b, err := json.Marshal(v); err == nil {
			_ = json.Unmarshal(b, &m)
		}
	}
	if len(m) == 0 {
		return sw
	}
	apply := func(key string, dst *ScrapingPolicy) {
		if val, ok := m[key]; ok && val != nil {
			*dst = ParseScrapingPolicy(val)
		}
	}
	apply("movie_nfo", &sw.MovieNFO)
	apply("movie_poster", &sw.MoviePoster)
	apply("movie_backdrop", &sw.MovieBackdrop)
	apply("movie_logo", &sw.MovieLogo)
	apply("movie_thumb", &sw.MovieThumb)
	apply("tv_nfo", &sw.TVNFO)
	apply("tv_poster", &sw.TVPoster)
	apply("tv_backdrop", &sw.TVBackdrop)
	apply("tv_logo", &sw.TVLogo)
	apply("season_poster", &sw.SeasonPoster)
	apply("episode_nfo", &sw.EpisodeNFO)
	apply("episode_thumb", &sw.EpisodeThumb)
	return sw
}

// WithoutOverwrite 返回将所有 overwrite 策略降级为 missingOnly 的副本（skip 保持 skip），
// 用于覆盖跳过场景下仅补齐缺失 NFO/图片而不覆写既有文件。
func (sw ScrapingSwitches) WithoutOverwrite() ScrapingSwitches {
	downgrade := func(p ScrapingPolicy) ScrapingPolicy {
		if ParseScrapingPolicy(p) == ScrapingPolicyOverwrite {
			return ScrapingPolicyMissingOnly
		}
		return p
	}
	return ScrapingSwitches{
		MovieNFO:      downgrade(sw.MovieNFO),
		MoviePoster:   downgrade(sw.MoviePoster),
		MovieBackdrop: downgrade(sw.MovieBackdrop),
		MovieLogo:     downgrade(sw.MovieLogo),
		MovieThumb:    downgrade(sw.MovieThumb),
		TVNFO:         downgrade(sw.TVNFO),
		TVPoster:      downgrade(sw.TVPoster),
		TVBackdrop:    downgrade(sw.TVBackdrop),
		TVLogo:        downgrade(sw.TVLogo),
		SeasonPoster:  downgrade(sw.SeasonPoster),
		EpisodeNFO:    downgrade(sw.EpisodeNFO),
		EpisodeThumb:  downgrade(sw.EpisodeThumb),
	}
}

// LocalScraperDeps 定义本地 NFO 与海报/单集剧照落盘刮削器依赖。
type LocalScraperDeps struct {
	Aggregator       *Aggregator
	TMDB             *TMDBClient
	HTTPClient       *http.Client
	HTTPClientGetter func(context.Context) *http.Client
	Logger           *slog.Logger
}

// LocalScraper 负责在整理入库或手动刮削后，按 ScrapingSwitchs 原子写入 Kodi/Emby 兼容 NFO 及封面图片。
type LocalScraper struct {
	deps LocalScraperDeps
}

// NewLocalScraper 创建本地元数据/图片落盘刮削器。
func NewLocalScraper(deps LocalScraperDeps) *LocalScraper {
	return &LocalScraper{deps: deps}
}

// LocalScrapeRequest 描述单个已落盘媒体文件（或 BDMV 目录）的刮削请求。
type LocalScrapeRequest struct {
	DestPath     string
	Media        *domain.MediaInfo
	Parsed       *domain.ParsedMedia
	Season       int
	HasSeason    bool
	Episodes     []int
	EpisodeGroup string
	Switches     ScrapingSwitches
	Logger       *slog.Logger
}

// LocalScrapeReport 汇总本次刮削生成、跳过及告警详情。
type LocalScrapeReport struct {
	WrittenFiles []string
	SkippedFiles []string
	Warnings     []string
}

type scrapeNFOUniqueID struct {
	Type    string `xml:"type,attr"`
	Default bool   `xml:"default,attr,omitempty"`
	Value   string `xml:",chardata"`
}

type scrapeNFOActor struct {
	Name  string `xml:"name"`
	Role  string `xml:"role,omitempty"`
	Thumb string `xml:"thumb,omitempty"`
	Order int    `xml:"order,omitempty"`
}

type scrapeNFOMovie struct {
	XMLName       xml.Name            `xml:"movie"`
	Title         string              `xml:"title"`
	OriginalTitle string              `xml:"originaltitle,omitempty"`
	Year          string              `xml:"year,omitempty"`
	TMDBID        int                 `xml:"tmdbid,omitempty"`
	IMDBID        string              `xml:"imdbid,omitempty"`
	UniqueIDs     []scrapeNFOUniqueID `xml:"uniqueid,omitempty"`
	Plot          string              `xml:"plot,omitempty"`
	MPAA          string              `xml:"mpaa,omitempty"`
	Rating        float64             `xml:"rating,omitempty"`
	Premiered     string              `xml:"premiered,omitempty"`
	Runtime       int                 `xml:"runtime,omitempty"`
	Genres        []string            `xml:"genre,omitempty"`
	Countries     []string            `xml:"country,omitempty"`
	Directors     []string            `xml:"director,omitempty"`
	Actors        []scrapeNFOActor    `xml:"actor,omitempty"`
}

type scrapeNFOTVShow struct {
	XMLName       xml.Name            `xml:"tvshow"`
	Title         string              `xml:"title"`
	OriginalTitle string              `xml:"originaltitle,omitempty"`
	Year          string              `xml:"year,omitempty"`
	TMDBID        int                 `xml:"tmdbid,omitempty"`
	IMDBID        string              `xml:"imdbid,omitempty"`
	TVDBID        string              `xml:"tvdbid,omitempty"`
	UniqueIDs     []scrapeNFOUniqueID `xml:"uniqueid,omitempty"`
	Plot          string              `xml:"plot,omitempty"`
	MPAA          string              `xml:"mpaa,omitempty"`
	Rating        float64             `xml:"rating,omitempty"`
	Premiered     string              `xml:"premiered,omitempty"`
	Genres        []string            `xml:"genre,omitempty"`
	Countries     []string            `xml:"country,omitempty"`
	Directors     []string            `xml:"director,omitempty"`
	Actors        []scrapeNFOActor    `xml:"actor,omitempty"`
}

type scrapeNFOSeason struct {
	XMLName      xml.Name `xml:"season"`
	Title        string   `xml:"title,omitempty"`
	SeasonNumber int      `xml:"seasonnumber"`
	Plot         string   `xml:"plot,omitempty"`
	Premiered    string   `xml:"premiered,omitempty"`
	Year         string   `xml:"year,omitempty"`
}

type scrapeNFOEpisode struct {
	XMLName   xml.Name            `xml:"episodedetails"`
	Title     string              `xml:"title"`
	ShowTitle string              `xml:"showtitle,omitempty"`
	Season    int                 `xml:"season"`
	Episode   int                 `xml:"episode"`
	Year      string              `xml:"year,omitempty"`
	TMDBID    int                 `xml:"tmdbid,omitempty"`
	IMDBID    string              `xml:"imdbid,omitempty"`
	UniqueIDs []scrapeNFOUniqueID `xml:"uniqueid,omitempty"`
	Plot      string              `xml:"plot,omitempty"`
	Rating    float64             `xml:"rating,omitempty"`
	Aired     string              `xml:"aired,omitempty"`
	Runtime   int                 `xml:"runtime,omitempty"`
}

var (
	reSeasonFolder     = regexp.MustCompile(`(?i)^(season\s*(\d+)|specials|第\s*(\d+)\s*季)$`)
	reFallbackSERange  = regexp.MustCompile(`(?i)S(\d{1,2})\s*E(\d{1,4})(?:\s*[-~]\s*E?(\d{1,4})|E(\d{1,4}))`)
	reFallbackSE       = regexp.MustCompile(`(?i)S(\d{1,2})\s*E(\d{1,4})`)
	reFallbackEp       = regexp.MustCompile(`(?i)(?:^|[\s._\-\[])(?:EP?|第)(\d{1,4})(?:[\s._\-\]集]|$)`)
)

// ScrapeLocalMedia 对已落盘的本地视频、STRM 或原盘目录执行 NFO 与封面图片刮削。
// 剧集场景下即使剧集根目录已存在旧 tvshow.nfo / poster.jpg，仍会独立检查并补齐当前新入库单集的 .nfo 与 -thumb.jpg。
func (s *LocalScraper) ScrapeLocalMedia(ctx context.Context, req LocalScrapeRequest) (*LocalScrapeReport, error) {
	report := &LocalScrapeReport{}
	if s == nil {
		return report, nil
	}
	logger := req.Logger
	if logger == nil {
		logger = s.deps.Logger
	}
	cleanDest := filepath.Clean(strings.TrimSpace(req.DestPath))
	if cleanDest == "" || cleanDest == "." || !filepath.IsAbs(cleanDest) {
		return report, errors.New("本地刮削目标路径无效")
	}
	st, err := os.Stat(cleanDest)
	if err != nil {
		return report, fmt.Errorf("本地刮削目标不存在: %w", err)
	}
	isDir := st.IsDir()

	if req.Media == nil {
		return report, errors.New("缺少媒体元数据，无法执行本地刮削")
	}
	mediaCopy := cloneMediaInfo(*req.Media)
	media := &mediaCopy
	sw := normalizeScrapingSwitches(req.Switches)

	mtype := domain.NormalizeMediaType(string(media.Type))
	if mtype == domain.MediaTypeUnknown && req.Parsed != nil {
		mtype = req.Parsed.Type
	}
	if mtype == domain.MediaTypeUnknown {
		mtype = domain.MediaTypeMovie
	}
	media.Type = mtype

	recordWarn := func(msg string, attrs ...any) {
		report.Warnings = append(report.Warnings, msg)
		if logger != nil {
			logger.WarnContext(ctx, msg, attrs...)
		}
	}

	// 整理识别默认走 Lightweight: true 会剥离 credits/certification/images；
	// 当本次刮削需要 NFO 或 Logo/Thumb 且缺少完整详情数据时，主动补拉完整 TMDB 详情（命中 detailCache 零 API 风暴）。
	if needsFullDetailForScrape(media, sw) {
		if enriched := s.enrichMediaDetail(ctx, media); enriched != nil {
			mergeMediaInfoForScrape(media, enriched)
		}
	}

	if media.Type == domain.MediaTypeTV {
		s.scrapeTVTarget(ctx, cleanDest, isDir, media, req, sw, report, logger, recordWarn)
	} else {
		s.scrapeMovieTarget(ctx, cleanDest, isDir, media, sw, report, logger, recordWarn)
	}

	if logger != nil && (len(report.WrittenFiles) > 0 || len(report.Warnings) > 0) {
		if len(report.Warnings) > 0 {
			logger.WarnContext(ctx, fmt.Sprintf("整理刮削完成（写入 %d 个文件，跳过 %d 个，警告 %d 条）：%s",
				len(report.WrittenFiles), len(report.SkippedFiles), len(report.Warnings), filepath.Base(cleanDest)),
				"dest", cleanDest,
				"tmdb_id", media.TMDBID,
				"written", len(report.WrittenFiles),
				"skipped", len(report.SkippedFiles),
				"warnings", strings.Join(report.Warnings, "; "),
			)
		} else {
			logger.InfoContext(ctx, fmt.Sprintf("整理刮削完成（写入 %d 个文件）：%s",
				len(report.WrittenFiles), filepath.Base(cleanDest)),
				"dest", cleanDest,
				"tmdb_id", media.TMDBID,
				"written_files", strings.Join(report.WrittenFiles, ", "),
			)
		}
	}
	return report, nil
}

func (s *LocalScraper) scrapeTVTarget(
	ctx context.Context,
	cleanDest string,
	isDir bool,
	media *domain.MediaInfo,
	req LocalScrapeRequest,
	sw ScrapingSwitches,
	report *LocalScrapeReport,
	logger *slog.Logger,
	recordWarn func(string, ...any),
) {
	destDir := cleanDest
	if !isDir {
		destDir = filepath.Dir(cleanDest)
	}
	tvShowDir := resolveTVShowRootDir(destDir)
	seasonDir := resolveTVSeasonDir(destDir, tvShowDir)
	season, episodes := resolveSeasonEpisodesForScrape(cleanDest, req)
	primaryEpisode := -1
	if len(episodes) > 0 {
		primaryEpisode = episodes[0]
	}

	// 1. 剧集根目录资产（tvshow.nfo / poster.jpg / fanart.jpg / clearlogo.png）：严格独立判定，绝不因 tvshow.nfo 已存在而跳过单集刮削
	tvNFOPath := filepath.Join(tvShowDir, "tvshow.nfo")
	if shouldWriteScrapeAsset(tvNFOPath, sw.TVNFO) {
		if xmlBytes, err := marshalScrapeNFOXML(scrapeNFOTVShow{
			Title:         media.Title,
			OriginalTitle: media.OriginalTitle,
			Year:          media.Year,
			TMDBID:        media.TMDBID,
			IMDBID:        media.IMDBID,
			TVDBID:        media.TVDBID,
			UniqueIDs:     buildScrapeNFOUniqueIDs(media),
			Plot:          media.Overview,
			MPAA:          mediaExtraString(media, "certification"),
			Rating:        media.VoteAverage,
			Premiered:     media.ReleaseDate,
			Genres:        media.Genres,
			Countries:     cleanStringSlice(media.OriginCountry),
			Directors:     extractScrapeNFODirectors(media),
			Actors:        extractScrapeNFOActors(media),
		}); err != nil {
			recordWarn("生成 tvshow.nfo 失败: "+err.Error(), "path", tvNFOPath, "tmdb_id", media.TMDBID)
		} else if err := atomicWriteScrapeFile(tvNFOPath, xmlBytes, 0o644); err != nil {
			recordWarn("写入 tvshow.nfo 失败: "+err.Error(), "path", tvNFOPath, "tmdb_id", media.TMDBID)
		} else {
			report.WrittenFiles = append(report.WrittenFiles, tvNFOPath)
		}
	} else {
		report.SkippedFiles = append(report.SkippedFiles, tvNFOPath)
	}

	s.maybeDownloadAsset(ctx, filepath.Join(tvShowDir, "poster.jpg"), media.PosterPath, sw.TVPoster, "剧集海报", report, logger, recordWarn)
	s.maybeDownloadAsset(ctx, filepath.Join(tvShowDir, "fanart.jpg"), media.BackdropPath, sw.TVBackdrop, "剧集背景图", report, logger, recordWarn)
	s.maybeDownloadAsset(ctx, filepath.Join(tvShowDir, "clearlogo.png"), mediaExtraString(media, "logo_path"), sw.TVLogo, "剧集 Logo", report, logger, recordWarn)

	// 2. 计算季级与单集级目标路径，仅在确有缺失/需覆写资产时拉取 TMDB 分季详情
	seasonPosterPath := ""
	if season >= 0 {
		seasonPosterPath = filepath.Join(tvShowDir, formatSeasonPosterFilename(season))
	}
	needSeasonPoster := seasonPosterPath != "" && shouldWriteScrapeAsset(seasonPosterPath, sw.SeasonPoster)

	seasonNFOPath := ""
	needSeasonNFO := false
	if seasonDir != "" && season >= 0 {
		seasonNFOPath = filepath.Join(seasonDir, "season.nfo")
		needSeasonNFO = shouldWriteScrapeAsset(seasonNFOPath, sw.TVNFO)
		if !needSeasonNFO {
			report.SkippedFiles = append(report.SkippedFiles, seasonNFOPath)
		}
	}

	stemPath := ""
	epNFOPath := ""
	epThumbPath := ""
	needEpNFO := false
	needEpThumb := false
	if !isDir && len(episodes) > 0 {
		stemPath = stripFileExt(cleanDest)
		epNFOPath = stemPath + ".nfo"
		epThumbPath = stemPath + "-thumb.jpg"
		needEpNFO = shouldWriteScrapeAsset(epNFOPath, sw.EpisodeNFO)
		needEpThumb = shouldWriteScrapeAsset(epThumbPath, sw.EpisodeThumb)
		if !needEpNFO {
			report.SkippedFiles = append(report.SkippedFiles, epNFOPath)
		}
		if !needEpThumb {
			report.SkippedFiles = append(report.SkippedFiles, epThumbPath)
		}
	} else if !isDir && len(episodes) == 0 && (ParseScrapingPolicy(sw.EpisodeNFO) != ScrapingPolicySkip || ParseScrapingPolicy(sw.EpisodeThumb) != ScrapingPolicySkip) {
		recordWarn("单集刮削跳过：未能从整理上下文或文件名解析出有效集号", "dest", cleanDest, "tmdb_id", media.TMDBID, "season", season)
	}

	var (
		seasonCal *SeasonAirCalendar
		epInfoMap map[int]*EpisodeAirInfo
		fetchErr  error
	)
	if (needSeasonPoster || needSeasonNFO || needEpNFO || needEpThumb) && media.TMDBID > 0 {
		seasonCal, epInfoMap, fetchErr = s.fetchSeasonAndEpisodesInfo(ctx, media.TMDBID, season, episodes, req.EpisodeGroup)
		if fetchErr != nil {
			epLabel := fmt.Sprintf("S%02d", season)
			if primaryEpisode >= 0 {
				epLabel = fmt.Sprintf("S%02dE%02d", season, primaryEpisode)
			}
			recordWarn(fmt.Sprintf("拉取 TMDB 分集元数据失败（TMDB=%d %s）: %v", media.TMDBID, epLabel, fetchErr),
				"tmdb_id", media.TMDBID, "season", season, "episode", primaryEpisode, "dest", cleanDest, "error", fetchErr.Error())
		}
	}

	// 3. 季海报
	if needSeasonPoster {
		if seasonCal != nil && strings.TrimSpace(seasonCal.PosterPath) != "" {
			s.maybeDownloadAsset(ctx, seasonPosterPath, seasonCal.PosterPath, sw.SeasonPoster, "季海报", report, logger, recordWarn)
		} else {
			report.SkippedFiles = append(report.SkippedFiles, seasonPosterPath)
			if logger != nil {
				logger.DebugContext(ctx, fmt.Sprintf("跳过季海报：TMDB 未返回第 %d 季海报地址", season),
					"path", seasonPosterPath, "tmdb_id", media.TMDBID, "season", season)
			}
		}
	} else if seasonPosterPath != "" {
		report.SkippedFiles = append(report.SkippedFiles, seasonPosterPath)
	}

	// 3.5 季 NFO（Season XX/season.nfo，复用已获取的 seasonCal 与 sw.TVNFO 策略）
	// 当 TMDB 分季元数据拉取因网络/超时失败且无可用季数据时，跳过落盘避免在 missingOnly 策略下永久锁死无法补刮。
	if needSeasonNFO {
		if seasonCal == nil && fetchErr != nil {
			report.SkippedFiles = append(report.SkippedFiles, seasonNFOPath)
			recordWarn(fmt.Sprintf("跳过写入 season.nfo：TMDB 第 %d 季元数据拉取失败，避免写入占位 NFO 锁死补刮", season),
				"path", seasonNFOPath, "tmdb_id", media.TMDBID, "season", season, "error", fetchErr.Error())
		} else {
			seasonTitle := fmt.Sprintf("第 %d 季", season)
			if season == 0 {
				seasonTitle = "Specials"
			}
			seasonPlot := ""
			seasonPremiered := ""
			if seasonCal != nil {
				if t := strings.TrimSpace(seasonCal.Name); t != "" {
					seasonTitle = t
				}
				seasonPlot = strings.TrimSpace(seasonCal.Overview)
				seasonPremiered = strings.TrimSpace(seasonCal.AirDate)
			}
			seasonXML, err := marshalScrapeNFOXML(scrapeNFOSeason{
				Title:        seasonTitle,
				SeasonNumber: season,
				Plot:         seasonPlot,
				Premiered:    seasonPremiered,
				Year:         extractYearStr(seasonPremiered),
			})
			if err != nil {
				recordWarn("生成 season.nfo 失败: "+err.Error(), "path", seasonNFOPath, "tmdb_id", media.TMDBID, "season", season)
			} else if err := atomicWriteScrapeFile(seasonNFOPath, seasonXML, 0o644); err != nil {
				recordWarn("写入 season.nfo 失败: "+err.Error(), "path", seasonNFOPath, "tmdb_id", media.TMDBID, "season", season)
			} else {
				report.WrittenFiles = append(report.WrittenFiles, seasonNFOPath)
			}
		}
	}

	// 4. 单集 / 多集 NFO（<video_stem>.nfo）
	// 严禁把剧集级 TMDBID/IMDBID/UniqueIDs 填入单集节点，仅在具备单集自身 TMDB ID 时写入；
	// <year> 优先取单集播出年份（air_date[:4]），避免跨年多季剧错写剧集首播年；
	// 当 TMDB 分集拉取失败导致目标集号元数据缺失时跳过落盘，避免写入占位残缺 NFO 永久锁死 missingOnly 补刮。
	if needEpNFO {
		missingFetchedEp := false
		if fetchErr != nil {
			for _, epNum := range episodes {
				if epInfoMap[epNum] == nil {
					missingFetchedEp = true
					break
				}
			}
		}
		if missingFetchedEp {
			report.SkippedFiles = append(report.SkippedFiles, epNFOPath)
			recordWarn(fmt.Sprintf("跳过写入单集 NFO：TMDB S%02dE%02d 元数据拉取失败，避免写入占位残缺 NFO 锁死补刮", season, primaryEpisode),
				"path", epNFOPath, "tmdb_id", media.TMDBID, "season", season, "episode", primaryEpisode, "error", fetchErr.Error())
		} else {
			epNodes := make([]scrapeNFOEpisode, 0, len(episodes))
			seasonYear := ""
			if seasonCal != nil {
				seasonYear = extractYearStr(seasonCal.AirDate)
			}
			fallbackShowYear := strings.TrimSpace(media.Year)
			if fallbackShowYear == "" {
				fallbackShowYear = extractYearStr(media.ReleaseDate)
			}
			for _, epNum := range episodes {
				epTitle := fmt.Sprintf("第 %d 集", epNum)
				epPlot := media.Overview
				epAired := ""
				epYear := ""
				epRating := media.VoteAverage
				epRuntime := 0
				epTMDBID := 0
				var epUniqueIDs []scrapeNFOUniqueID
				if epInfo := epInfoMap[epNum]; epInfo != nil {
					if strings.TrimSpace(epInfo.Name) != "" {
						epTitle = strings.TrimSpace(epInfo.Name)
					}
					if strings.TrimSpace(epInfo.Overview) != "" {
						epPlot = strings.TrimSpace(epInfo.Overview)
					}
					if strings.TrimSpace(epInfo.AirDate) != "" {
						epAired = strings.TrimSpace(epInfo.AirDate)
						epYear = extractYearStr(epAired)
					}
					if epInfo.VoteAverage > 0 {
						epRating = epInfo.VoteAverage
					}
					if epInfo.Runtime > 0 {
						epRuntime = epInfo.Runtime
					}
					if epInfo.TMDBID > 0 {
						epTMDBID = epInfo.TMDBID
						epUniqueIDs = []scrapeNFOUniqueID{{Type: "tmdb", Default: true, Value: strconv.Itoa(epInfo.TMDBID)}}
					}
				}
				if epYear == "" {
					if seasonYear != "" {
						epYear = seasonYear
					} else {
						epYear = fallbackShowYear
					}
				}
				epNodes = append(epNodes, scrapeNFOEpisode{
					Title:     epTitle,
					ShowTitle: media.Title,
					Season:    season,
					Episode:   epNum,
					Year:      epYear,
					TMDBID:    epTMDBID,
					UniqueIDs: epUniqueIDs,
					Plot:      epPlot,
					Rating:    epRating,
					Aired:     epAired,
					Runtime:   epRuntime,
				})
			}
			epXML, err := marshalScrapeMultiEpisodeNFOXML(epNodes)
			if err != nil {
				recordWarn("生成单集 NFO 失败: "+err.Error(), "path", epNFOPath, "tmdb_id", media.TMDBID, "season", season, "episode", primaryEpisode)
			} else if err := atomicWriteScrapeFile(epNFOPath, epXML, 0o644); err != nil {
				recordWarn("写入单集 NFO 失败: "+err.Error(), "path", epNFOPath, "tmdb_id", media.TMDBID, "season", season, "episode", primaryEpisode)
			} else {
				report.WrittenFiles = append(report.WrittenFiles, epNFOPath)
			}
		}
	}

	// 5. 单集缩略图封面（<video_stem>-thumb.jpg）
	if needEpThumb {
		stillURL := ""
		for _, epNum := range episodes {
			if epInfo := epInfoMap[epNum]; epInfo != nil && strings.TrimSpace(epInfo.StillPath) != "" {
				stillURL = strings.TrimSpace(epInfo.StillPath)
				break
			}
		}
		if stillURL == "" {
			recordWarn(fmt.Sprintf("单集暂无 TMDB 剧照（still_path 为空），未生成单集封面（TMDB=%d S%02dE%02d）", media.TMDBID, season, primaryEpisode),
				"path", epThumbPath, "tmdb_id", media.TMDBID, "season", season, "episode", primaryEpisode)
		} else {
			s.maybeDownloadAsset(ctx, epThumbPath, stillURL, sw.EpisodeThumb, "单集封面", report, logger, recordWarn)
		}
	}
}

func (s *LocalScraper) scrapeMovieTarget(
	ctx context.Context,
	cleanDest string,
	isDir bool,
	media *domain.MediaInfo,
	sw ScrapingSwitches,
	report *LocalScrapeReport,
	logger *slog.Logger,
	recordWarn func(string, ...any),
) {
	movieDir := cleanDest
	nfoPath := filepath.Join(cleanDest, "movie.nfo")
	if !isDir {
		movieDir = filepath.Dir(cleanDest)
		nfoPath = stripFileExt(cleanDest) + ".nfo"
	}

	if shouldWriteScrapeAsset(nfoPath, sw.MovieNFO) {
		movieXML, err := marshalScrapeNFOXML(scrapeNFOMovie{
			Title:         media.Title,
			OriginalTitle: media.OriginalTitle,
			Year:          media.Year,
			TMDBID:        media.TMDBID,
			IMDBID:        media.IMDBID,
			UniqueIDs:     buildScrapeNFOUniqueIDs(media),
			Plot:          media.Overview,
			MPAA:          mediaExtraString(media, "certification"),
			Rating:        media.VoteAverage,
			Premiered:     media.ReleaseDate,
			Runtime:       media.Runtime,
			Genres:        media.Genres,
			Countries:     cleanStringSlice(media.OriginCountry),
			Directors:     extractScrapeNFODirectors(media),
			Actors:        extractScrapeNFOActors(media),
		})
		if err != nil {
			recordWarn("生成电影 NFO 失败: "+err.Error(), "path", nfoPath, "tmdb_id", media.TMDBID)
		} else if err := atomicWriteScrapeFile(nfoPath, movieXML, 0o644); err != nil {
			recordWarn("写入电影 NFO 失败: "+err.Error(), "path", nfoPath, "tmdb_id", media.TMDBID)
		} else {
			report.WrittenFiles = append(report.WrittenFiles, nfoPath)
		}
	} else {
		report.SkippedFiles = append(report.SkippedFiles, nfoPath)
	}

	thumbURL := firstNonEmpty(mediaExtraString(media, "thumb_path"), media.BackdropPath)
	s.maybeDownloadAsset(ctx, filepath.Join(movieDir, "poster.jpg"), media.PosterPath, sw.MoviePoster, "电影海报", report, logger, recordWarn)
	s.maybeDownloadAsset(ctx, filepath.Join(movieDir, "fanart.jpg"), media.BackdropPath, sw.MovieBackdrop, "电影背景图", report, logger, recordWarn)
	s.maybeDownloadAsset(ctx, filepath.Join(movieDir, "clearlogo.png"), mediaExtraString(media, "logo_path"), sw.MovieLogo, "电影 Logo", report, logger, recordWarn)
	s.maybeDownloadAsset(ctx, filepath.Join(movieDir, "landscape.jpg"), thumbURL, sw.MovieThumb, "电影横版图", report, logger, recordWarn)
}

func (s *LocalScraper) maybeDownloadAsset(
	ctx context.Context,
	dstPath, imgURL string,
	policy ScrapingPolicy,
	label string,
	report *LocalScrapeReport,
	logger *slog.Logger,
	recordWarn func(string, ...any),
) {
	if !shouldWriteScrapeAsset(dstPath, policy) {
		report.SkippedFiles = append(report.SkippedFiles, dstPath)
		return
	}
	u := strings.TrimSpace(imgURL)
	if u == "" {
		report.SkippedFiles = append(report.SkippedFiles, dstPath)
		if logger != nil {
			logger.DebugContext(ctx, fmt.Sprintf("跳过%s：元数据未提供图片地址", label), "path", dstPath, "asset", label)
		}
		return
	}
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		recordWarn(fmt.Sprintf("跳过%s：图片地址协议无效（%s）", label, u), "path", dstPath, "url", u)
		return
	}
	if err := s.downloadImageAtomic(ctx, u, dstPath); err != nil {
		recordWarn(fmt.Sprintf("下载%s失败: %v", label, err), "path", dstPath, "url", u, "error", err.Error())
		return
	}
	report.WrittenFiles = append(report.WrittenFiles, dstPath)
}

func needsFullDetailForScrape(media *domain.MediaInfo, sw ScrapingSwitches) bool {
	if media == nil || media.TMDBID <= 0 {
		return false
	}
	if strings.TrimSpace(media.Overview) == "" || strings.TrimSpace(media.PosterPath) == "" || strings.TrimSpace(media.BackdropPath) == "" {
		return true
	}
	if mediaExtraBool(media, "detail_enriched") {
		return false
	}
	if media.Type == domain.MediaTypeTV {
		wantNFO := ParseScrapingPolicy(sw.TVNFO) != ScrapingPolicySkip
		wantLogo := ParseScrapingPolicy(sw.TVLogo) != ScrapingPolicySkip
		if wantNFO && !hasRichNFOExtra(media) {
			return true
		}
		if wantLogo && mediaExtraString(media, "logo_path") == "" {
			return true
		}
		return false
	}
	wantNFO := ParseScrapingPolicy(sw.MovieNFO) != ScrapingPolicySkip
	wantLogo := ParseScrapingPolicy(sw.MovieLogo) != ScrapingPolicySkip
	wantThumb := ParseScrapingPolicy(sw.MovieThumb) != ScrapingPolicySkip
	if wantNFO && !hasRichNFOExtra(media) {
		return true
	}
	if wantLogo && mediaExtraString(media, "logo_path") == "" {
		return true
	}
	if wantThumb && mediaExtraString(media, "thumb_path") == "" {
		return true
	}
	return false
}

func hasRichNFOExtra(media *domain.MediaInfo) bool {
	if media == nil || len(media.Extra) == 0 {
		return false
	}
	if mediaExtraString(media, "certification") != "" {
		return true
	}
	if len(extractScrapeNFODirectors(media)) > 0 {
		return true
	}
	if len(extractScrapeNFOActors(media)) > 0 {
		return true
	}
	return false
}

func (s *LocalScraper) enrichMediaDetail(ctx context.Context, media *domain.MediaInfo) *domain.MediaInfo {
	if media == nil || media.TMDBID <= 0 {
		return nil
	}
	qCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if s.deps.TMDB != nil {
		if det, err := s.deps.TMDB.GetDetail(qCtx, media.Type, media.TMDBID, 0, ""); err == nil && det != nil {
			cp := det.Media
			return &cp
		}
	}
	if s.deps.Aggregator != nil {
		if res, err := s.deps.Aggregator.Scrape(qCtx, ScrapeQuery{
			TMDBID:    media.TMDBID,
			MediaType: media.Type,
		}); err == nil && res != nil && res.Media != nil {
			return res.Media
		}
	}
	return nil
}

func mergeMediaInfoForScrape(dst, src *domain.MediaInfo) {
	if dst == nil || src == nil {
		return
	}
	if strings.TrimSpace(dst.Title) == "" {
		dst.Title = src.Title
	}
	if strings.TrimSpace(dst.OriginalTitle) == "" {
		dst.OriginalTitle = src.OriginalTitle
	}
	if strings.TrimSpace(dst.Year) == "" {
		dst.Year = src.Year
	}
	if strings.TrimSpace(dst.Overview) == "" {
		dst.Overview = src.Overview
	}
	if strings.TrimSpace(dst.PosterPath) == "" {
		dst.PosterPath = src.PosterPath
	}
	if strings.TrimSpace(dst.BackdropPath) == "" {
		dst.BackdropPath = src.BackdropPath
	}
	if strings.TrimSpace(dst.IMDBID) == "" {
		dst.IMDBID = src.IMDBID
	}
	if strings.TrimSpace(dst.TVDBID) == "" {
		dst.TVDBID = src.TVDBID
	}
	if strings.TrimSpace(dst.ReleaseDate) == "" {
		dst.ReleaseDate = src.ReleaseDate
	}
	if dst.VoteAverage == 0 {
		dst.VoteAverage = src.VoteAverage
	}
	if dst.Runtime == 0 {
		dst.Runtime = src.Runtime
	}
	if len(dst.Genres) == 0 && len(src.Genres) > 0 {
		dst.Genres = append([]string(nil), src.Genres...)
	}
	if len(dst.OriginCountry) == 0 && len(src.OriginCountry) > 0 {
		dst.OriginCountry = append([]string(nil), src.OriginCountry...)
	}
	if len(src.Extra) > 0 {
		if dst.Extra == nil {
			dst.Extra = make(map[string]any, len(src.Extra))
		}
		for k, v := range src.Extra {
			existing, exists := dst.Extra[k]
			if !exists || isEmptyExtraValue(existing) {
				dst.Extra[k] = cloneExtraValue(v)
			}
		}
	}
}

func (s *LocalScraper) fetchSeasonAndEpisodesInfo(
	ctx context.Context,
	tmdbID, season int,
	episodes []int,
	episodeGroup string,
) (*SeasonAirCalendar, map[int]*EpisodeAirInfo, error) {
	qCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	var (
		seasonCal *SeasonAirCalendar
		epMap     = make(map[int]*EpisodeAirInfo, len(episodes))
		lastErr   error
	)
	wantEp := make(map[int]bool, len(episodes))
	for _, ep := range episodes {
		if ep >= 0 {
			wantEp[ep] = true
		}
	}
	allWantedMatched := func() bool {
		for ep := range wantEp {
			if epMap[ep] == nil {
				return false
			}
		}
		return true
	}

	if s.deps.TMDB != nil {
		if strings.TrimSpace(episodeGroup) != "" {
			if groupEps, err := s.deps.TMDB.GetEpisodeGroupCalendar(qCtx, episodeGroup); err == nil {
				for i := range groupEps {
					if groupEps[i].Season == season && wantEp[groupEps[i].Episode] {
						cp := groupEps[i]
						epMap[cp.Episode] = &cp
					}
				}
			} else {
				lastErr = err
			}
		}
		if sc, err := s.deps.TMDB.GetSeasonCalendar(qCtx, tmdbID, season); err == nil && sc != nil {
			seasonCal = sc
			for i := range sc.Episodes {
				epNum := sc.Episodes[i].Episode
				if wantEp[epNum] && epMap[epNum] == nil {
					cp := sc.Episodes[i]
					epMap[epNum] = &cp
				}
			}
		} else if err != nil {
			lastErr = err
		}
	}

	if (seasonCal == nil || (len(wantEp) > 0 && !allWantedMatched())) && s.deps.Aggregator != nil {
		firstEp := 0
		if len(episodes) > 0 {
			firstEp = episodes[0]
		}
		res, err := s.deps.Aggregator.Scrape(qCtx, ScrapeQuery{
			TMDBID:          tmdbID,
			MediaType:       domain.MediaTypeTV,
			Season:          season,
			Episode:         firstEp,
			EpisodeGroup:    strings.TrimSpace(episodeGroup),
			IncludeCalendar: true,
		})
		if err != nil {
			lastErr = err
		} else if res != nil {
			if seasonCal == nil {
				for i := range res.Seasons {
					if res.Seasons[i].Season == season {
						cp := res.Seasons[i]
						seasonCal = &cp
						break
					}
				}
			}
			for i := range res.Calendar {
				if res.Calendar[i].Season == season && wantEp[res.Calendar[i].Episode] && epMap[res.Calendar[i].Episode] == nil {
					cp := res.Calendar[i]
					epMap[cp.Episode] = &cp
				}
			}
			if seasonCal != nil {
				for i := range seasonCal.Episodes {
					epNum := seasonCal.Episodes[i].Episode
					if wantEp[epNum] && epMap[epNum] == nil {
						cp := seasonCal.Episodes[i]
						epMap[epNum] = &cp
					}
				}
			}
		}
	}

	if lastErr != nil && (seasonCal == nil || (len(wantEp) > 0 && !allWantedMatched())) {
		return seasonCal, epMap, lastErr
	}
	return seasonCal, epMap, nil
}

func (s *LocalScraper) downloadImageAtomic(ctx context.Context, imgURL, dstPath string) error {
	dlCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	var cli *http.Client
	if s.deps.HTTPClientGetter != nil {
		cli = s.deps.HTTPClientGetter(dlCtx)
	}
	if cli == nil {
		cli = s.deps.HTTPClient
	}
	if cli == nil {
		cli = &http.Client{Timeout: 12 * time.Second}
	}

	req, err := http.NewRequestWithContext(dlCtx, http.MethodGet, imgURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; MoviePilot-Neo-Go/1.0)")
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	const maxImageBytes = int64(15 << 20)
	if resp.ContentLength > maxImageBytes {
		return fmt.Errorf("图片体积超过 %d MiB 限制", maxImageBytes>>20)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > maxImageBytes {
		return fmt.Errorf("图片体积超过 %d MiB 限制", maxImageBytes>>20)
	}
	if len(data) == 0 {
		return errors.New("图片内容为空")
	}
	ct := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Type")))
	if ct != "" && !strings.HasPrefix(ct, "image/") && !strings.HasPrefix(ct, "application/octet-stream") {
		return fmt.Errorf("非有效图片类型: %s", ct)
	}
	return atomicWriteScrapeFile(dstPath, data, 0o644)
}

func shouldWriteScrapeAsset(targetPath string, policy ScrapingPolicy) bool {
	if strings.TrimSpace(targetPath) == "" {
		return false
	}
	switch ParseScrapingPolicy(policy) {
	case ScrapingPolicySkip:
		return false
	case ScrapingPolicyOverwrite:
		return true
	default: // ScrapingPolicyMissingOnly
		st, err := os.Stat(targetPath)
		if err != nil {
			return os.IsNotExist(err)
		}
		return st.Size() == 0
	}
}

func resolveTVShowRootDir(dir string) string {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "." || clean == "/" {
		return clean
	}
	base := strings.TrimSpace(filepath.Base(clean))
	if reSeasonFolder.MatchString(base) {
		parent := filepath.Dir(clean)
		if parent != "" && parent != "." && parent != "/" && parent != clean {
			return parent
		}
	}
	// 支持穿透剧集 BDMV 两层结构：<Show>/Season XX/<DiscFolder> 准确回溯至 <Show> 根目录
	parent := filepath.Dir(clean)
	if parent != "" && parent != "." && parent != "/" && parent != clean {
		if reSeasonFolder.MatchString(strings.TrimSpace(filepath.Base(parent))) {
			grandParent := filepath.Dir(parent)
			if grandParent != "" && grandParent != "." && grandParent != "/" && grandParent != parent {
				return grandParent
			}
		}
	}
	return clean
}

func resolveTVSeasonDir(destDir, tvShowDir string) string {
	clean := filepath.Clean(strings.TrimSpace(destDir))
	if clean == "" || clean == "." || clean == "/" || clean == tvShowDir {
		return ""
	}
	if reSeasonFolder.MatchString(strings.TrimSpace(filepath.Base(clean))) {
		return clean
	}
	parent := filepath.Dir(clean)
	if parent != "" && parent != "." && parent != "/" && parent != tvShowDir {
		if reSeasonFolder.MatchString(strings.TrimSpace(filepath.Base(parent))) {
			return parent
		}
	}
	return ""
}

func parseSeasonNumFromFolderName(name string) (int, bool) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return 0, false
	}
	m := reSeasonFolder.FindStringSubmatch(trimmed)
	if len(m) == 0 {
		return 0, false
	}
	if strings.EqualFold(trimmed, "specials") {
		return 0, true
	}
	for _, g := range m[2:] {
		if strings.TrimSpace(g) != "" {
			if sn, err := strconv.Atoi(strings.TrimSpace(g)); err == nil && sn >= 0 {
				return sn, true
			}
		}
	}
	return 0, false
}

func extractSeasonFromAncestorDirs(destPath string) (int, bool) {
	cur := filepath.Clean(strings.TrimSpace(destPath))
	if cur == "" || cur == "." || cur == "/" {
		return 0, false
	}
	// 最多向上检查自身、父目录、祖父目录（覆盖 Season XX 目录、Season XX/ep.mkv 与 Season XX/<DiscFolder>）
	for i := 0; i < 3; i++ {
		if sn, ok := parseSeasonNumFromFolderName(filepath.Base(cur)); ok {
			return sn, true
		}
		parent := filepath.Dir(cur)
		if parent == "" || parent == "." || parent == "/" || parent == cur {
			break
		}
		cur = parent
	}
	return 0, false
}

func resolveSeasonEpisodeForScrape(destPath string, req LocalScrapeRequest) (season int, episode int) {
	season, eps := resolveSeasonEpisodesForScrape(destPath, req)
	if len(eps) > 0 {
		return season, eps[0]
	}
	return season, -1
}

func resolveSeasonEpisodesForScrape(destPath string, req LocalScrapeRequest) (season int, episodes []int) {
	season = -1
	if req.HasSeason || req.Season > 0 {
		season = req.Season
	} else if req.Parsed != nil && req.Parsed.BeginSeason != nil && *req.Parsed.BeginSeason >= 0 {
		season = *req.Parsed.BeginSeason
	} else if req.Media != nil && req.Media.Season != nil && *req.Media.Season >= 0 {
		season = *req.Media.Season
	}

	addEp := func(ep int) {
		if ep < 0 {
			return
		}
		for _, exist := range episodes {
			if exist == ep {
				return
			}
		}
		episodes = append(episodes, ep)
	}
	for _, ep := range req.Episodes {
		addEp(ep)
	}
	if len(episodes) == 0 && req.Parsed != nil {
		if len(req.Parsed.EpisodeList) > 0 {
			for _, ep := range req.Parsed.EpisodeList {
				addEp(ep)
			}
		} else if req.Parsed.BeginEpisode != nil && *req.Parsed.BeginEpisode >= 0 {
			startEp := *req.Parsed.BeginEpisode
			endEp := startEp
			if req.Parsed.EndEpisode != nil && *req.Parsed.EndEpisode > startEp && *req.Parsed.EndEpisode-startEp <= 20 {
				endEp = *req.Parsed.EndEpisode
			}
			for e := startEp; e <= endEp; e++ {
				addEp(e)
			}
		}
	}

	base := filepath.Base(destPath)
	if m := reFallbackSERange.FindStringSubmatch(base); len(m) == 5 {
		if season < 0 {
			if sn, err := strconv.Atoi(m[1]); err == nil && sn >= 0 {
				season = sn
			}
		}
		if len(episodes) == 0 {
			startEp, err1 := strconv.Atoi(m[2])
			endStr := m[3]
			if endStr == "" {
				endStr = m[4]
			}
			endEp, err2 := strconv.Atoi(endStr)
			if err1 == nil && err2 == nil && startEp >= 0 && endEp >= startEp && endEp-startEp <= 20 {
				for e := startEp; e <= endEp; e++ {
					addEp(e)
				}
			}
		}
	}
	if m := reFallbackSE.FindStringSubmatch(base); len(m) == 3 {
		if season < 0 {
			if sn, err := strconv.Atoi(m[1]); err == nil && sn >= 0 {
				season = sn
			}
		}
		if len(episodes) == 0 {
			if ep, err := strconv.Atoi(m[2]); err == nil && ep >= 0 {
				addEp(ep)
			}
		}
	}
	if len(episodes) == 0 {
		if m := reFallbackEp.FindStringSubmatch(base); len(m) == 2 {
			if ep, err := strconv.Atoi(m[1]); err == nil && ep >= 0 {
				addEp(ep)
			}
		}
	}
	if season < 0 {
		if dirSeason, ok := extractSeasonFromAncestorDirs(destPath); ok {
			season = dirSeason
		} else {
			season = 1
		}
	}
	sort.Ints(episodes)
	return season, episodes
}

func formatSeasonPosterFilename(season int) string {
	if season == 0 {
		return "season-specials-poster.jpg"
	}
	if season < 10 {
		return fmt.Sprintf("season0%d-poster.jpg", season)
	}
	return fmt.Sprintf("season%d-poster.jpg", season)
}

func stripFileExt(p string) string {
	ext := filepath.Ext(p)
	if ext == "" {
		return p
	}
	return strings.TrimSuffix(p, ext)
}

func buildScrapeNFOUniqueIDs(m *domain.MediaInfo) []scrapeNFOUniqueID {
	var ids []scrapeNFOUniqueID
	if m == nil {
		return ids
	}
	if m.TMDBID > 0 {
		ids = append(ids, scrapeNFOUniqueID{Type: "tmdb", Default: true, Value: strconv.Itoa(m.TMDBID)})
	}
	if strings.TrimSpace(m.IMDBID) != "" {
		ids = append(ids, scrapeNFOUniqueID{Type: "imdb", Default: len(ids) == 0, Value: strings.TrimSpace(m.IMDBID)})
	}
	if strings.TrimSpace(m.TVDBID) != "" {
		ids = append(ids, scrapeNFOUniqueID{Type: "tvdb", Value: strings.TrimSpace(m.TVDBID)})
	}
	return ids
}

func marshalScrapeNFOXML(v any) ([]byte, error) {
	body, err := xml.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	buf.Write(body)
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

func marshalScrapeMultiEpisodeNFOXML(nodes []scrapeNFOEpisode) ([]byte, error) {
	if len(nodes) == 0 {
		return nil, errors.New("单集 NFO 列表为空")
	}
	if len(nodes) == 1 {
		return marshalScrapeNFOXML(nodes[0])
	}
	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8" standalone="yes"?>` + "\n")
	for _, node := range nodes {
		body, err := xml.MarshalIndent(node, "", "  ")
		if err != nil {
			return nil, err
		}
		buf.Write(body)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

func mediaExtraString(m *domain.MediaInfo, key string) string {
	if m == nil || len(m.Extra) == 0 {
		return ""
	}
	raw, ok := m.Extra[key]
	if !ok || raw == nil {
		return ""
	}
	s := strings.TrimSpace(fmt.Sprint(raw))
	if s == "" || s == "<nil>" {
		return ""
	}
	return s
}

func mediaExtraBool(m *domain.MediaInfo, key string) bool {
	if m == nil || len(m.Extra) == 0 {
		return false
	}
	raw, ok := m.Extra[key]
	if !ok || raw == nil {
		return false
	}
	if b, ok := raw.(bool); ok {
		return b
	}
	return strings.EqualFold(strings.TrimSpace(fmt.Sprint(raw)), "true")
}

func cleanStringSlice(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, item := range in {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}

func extractScrapeNFODirectors(m *domain.MediaInfo) []string {
	if m == nil || len(m.Extra) == 0 {
		return nil
	}
	raw, ok := m.Extra["directors"]
	if !ok || raw == nil {
		return nil
	}
	var out []string
	switch v := raw.(type) {
	case []string:
		out = cleanStringSlice(v)
	case []any:
		tmp := make([]string, 0, len(v))
		for _, it := range v {
			if it != nil {
				tmp = append(tmp, fmt.Sprint(it))
			}
		}
		out = cleanStringSlice(tmp)
	}
	return out
}

func extractScrapeNFOActors(m *domain.MediaInfo) []scrapeNFOActor {
	if m == nil || len(m.Extra) == 0 {
		return nil
	}
	var out []scrapeNFOActor
	if raw, ok := m.Extra["actors"]; ok && raw != nil {
		switch v := raw.(type) {
		case []TMDBActor:
			for _, a := range v {
				name := strings.TrimSpace(a.Name)
				if name == "" {
					continue
				}
				out = append(out, scrapeNFOActor{
					Name:  name,
					Role:  strings.TrimSpace(a.Character),
					Thumb: strings.TrimSpace(a.ProfilePath),
					Order: a.Order,
				})
			}
		case []map[string]any:
			for _, item := range v {
				name := strings.TrimSpace(fmt.Sprint(item["name"]))
				if name == "" || name == "<nil>" {
					continue
				}
				role := strings.TrimSpace(fmt.Sprint(item["character"]))
				if role == "<nil>" {
					role = ""
				}
				thumb := strings.TrimSpace(fmt.Sprint(item["profile_path"]))
				if thumb == "<nil>" {
					thumb = ""
				}
				out = append(out, scrapeNFOActor{Name: name, Role: role, Thumb: thumb})
			}
		case []any:
			for _, elem := range v {
				item, isMap := elem.(map[string]any)
				if !isMap {
					continue
				}
				name := strings.TrimSpace(fmt.Sprint(item["name"]))
				if name == "" || name == "<nil>" {
					continue
				}
				role := strings.TrimSpace(fmt.Sprint(item["character"]))
				if role == "<nil>" {
					role = ""
				}
				thumb := strings.TrimSpace(fmt.Sprint(item["profile_path"]))
				if thumb == "<nil>" {
					thumb = ""
				}
				out = append(out, scrapeNFOActor{Name: name, Role: role, Thumb: thumb})
			}
		}
	}
	if len(out) == 0 {
		if rawCast, ok := m.Extra["cast"]; ok && rawCast != nil {
			switch v := rawCast.(type) {
			case []string:
				for _, name := range cleanStringSlice(v) {
					out = append(out, scrapeNFOActor{Name: name})
				}
			case []any:
				for _, it := range v {
					if it == nil {
						continue
					}
					if name := strings.TrimSpace(fmt.Sprint(it)); name != "" && name != "<nil>" {
						out = append(out, scrapeNFOActor{Name: name})
					}
				}
			}
		}
	}
	return out
}

func atomicWriteScrapeFile(targetPath string, content []byte, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	var rb [8]byte
	if _, err := rand.Read(rb[:]); err != nil {
		return err
	}
	tmpPath := filepath.Join(dir, ".mp-tmp-"+hex.EncodeToString(rb[:]))
	if err := os.WriteFile(tmpPath, content, perm); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
