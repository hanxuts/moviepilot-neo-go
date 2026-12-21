package metainfo

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/flosch/pongo2/v6"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	// MaxPathComponentBytes POSIX 常见文件系统单段上限 255B，预留 15B 给临时扩展后缀防 Errno 63。
	MaxPathComponentBytes = 240
	// SubtitleSuffixReserveBytes 为伴生字幕复合语言后缀（如 .2.default.chi.zh-cn.ass）预留 32B。
	SubtitleSuffixReserveBytes = 32
	// MaxFilenameStemBytes 主视频文件名干上限 = 240 - 32 = 208B，保证视频与伴生字幕截断主干 100% 对齐。
	MaxFilenameStemBytes = MaxPathComponentBytes - SubtitleSuffixReserveBytes
)

// 内置标准/媒体库/收藏版重命名模板预设。
const (
	MovieStandardFormat  = "{{title}}{% if year %} ({{year}}){% endif %}/{{title}}{% if year %} ({{year}}){% endif %}{% if videoFormat %} - {{videoFormat}}{% endif %}{% if part %}-{{part}}{% endif %}{{fileExt}}"
	MovieLibraryFormat   = "{{title}}{% if year %} ({{year}}){% endif %}{% if tmdbid %} {tmdb-{{tmdbid}}}{% endif %}/{{title}}{% if year %} ({{year}}){% endif %}{% if videoFormat %} - {{videoFormat}}{% endif %}{% if part %}-{{part}}{% endif %}{{fileExt}}"
	MovieCollectorFormat = "{{title}}{% if year %} ({{year}}){% endif %}{% if tmdbid %} {tmdb-{{tmdbid}}}{% endif %}/{{title}}{% if year %} ({{year}}){% endif %}{% if videoFormat %} - [{{videoFormat}}]{% endif %}{% if webSource %}.{{webSource}}{% endif %}{% if resourceType %}.{{resourceType|replace:' =>.'}}{% endif %}{% if videoCodec %}.{{videoCodec|replace:' =>.'}}{% endif %}{% if videoBit %}.{{videoBit}}{% endif %}{% if effect %}.{{effect|replace:' =>.'}}{% endif %}{% if audioCodec %}.{{audioCodec|replace:' =>.'}}{% endif %}{% if customization %}.{{customization}}{% endif %}{% if releaseGroup %}-{{releaseGroup}}{% endif %}{% if part %}-{{part}}{% endif %}{{fileExt}}"

	TVStandardFormat  = "{{title}}{% if year %} ({{year}}){% endif %}/Season {{season|zfill:2}}/{{title}} - {{season_episode}}{% if variant %} [{{variant}}]{% endif %}{% if part %}-{{part}}{% endif %}{{fileExt}}"
	TVLibraryFormat   = "{{title}}{% if year %} ({{year}}){% endif %}{% if tmdbid %} {tmdb-{{tmdbid}}}{% endif %}/Season {{season|zfill:2}}/{{title}} - {{season_episode}}{% if videoFormat %} - {{videoFormat}}{% endif %}{% if variant %} [{{variant}}]{% endif %}{% if part %}-{{part}}{% endif %}{{fileExt}}"
	TVCollectorFormat = "{{title}}{% if year %} ({{year}}){% endif %}{% if tmdbid %} {tmdb-{{tmdbid}}}{% endif %}/Season {{season|zfill:2}}/{{title}} - {{season_episode}}{% if videoFormat %} - [{{videoFormat}}]{% endif %}{% if variant %} [{{variant}}]{% endif %}{% if webSource %}.{{webSource}}{% endif %}{% if resourceType %}.{{resourceType|replace:' =>.'}}{% endif %}{% if videoCodec %}.{{videoCodec|replace:' =>.'}}{% endif %}{% if videoBit %}.{{videoBit}}{% endif %}{% if effect %}.{{effect|replace:' =>.'}}{% endif %}{% if audioCodec %}.{{audioCodec|replace:' =>.'}}{% endif %}{% if customization %}.{{customization}}{% endif %}{% if releaseGroup %}-{{releaseGroup}}{% endif %}{% if part %}-{{part}}{% endif %}{{fileExt}}"
)

// RenameContextOptions 控制重命名渲染的平台与安全策略。
type RenameContextOptions struct {
	WindowsMode bool   // 显式指定 Windows 盘符与冒号清洗策略（默认按 runtime.GOOS）
	DryRun      bool   // 预览或试跑模式（不作为真实整理计入插件审计）
	Stage       string // 调用阶段："preview" | "dry_run" | "execute"
}

var (
	pongoSetOnce sync.Once
	pongoSet     *pongo2.TemplateSet

	rePureDots           = regexp.MustCompile(`^\.+$`)
	reBareDrivePart      = regexp.MustCompile(`^[A-Za-z]:$`)
	reDriveTraversalPart = regexp.MustCompile(`^[A-Za-z]:\.\.`)
	reWinDrivePrefix     = regexp.MustCompile(`^[A-Za-z]:`)
	reWinDrivePathStart  = regexp.MustCompile(`^[A-Za-z]:[/\\]`)
	reDoubleDashGap      = regexp.MustCompile(`\s+-(?:\s+-)+\s+`)
	reTrailingDashChain  = regexp.MustCompile(`(?:\s+-)+\s*$`)
	reTrailingDashGap    = regexp.MustCompile(`\s+-\s*$`)
	reLeadingDashGap     = regexp.MustCompile(`^\s*-\s+`)
	reDashBeforeDot      = regexp.MustCompile(`\s+-\s+\.([^\s.])`)
	reDashBeforeHyphen   = regexp.MustCompile(`\s+-\s+-([^\s-])`)

	dirTrailingTagCore = `(?:\((?:18|19|20)\d{2}\)|\{(?:tmdb|tmdbid|imdb|imdbid|tvdb|tvdbid|douban|doubanid|bangumi|bangumiid|anilist|anilistid|edition)[-=][^}]+\}|\[(?:tmdb|tmdbid|imdb|imdbid|tvdb|tvdbid|douban|doubanid|bangumi|bangumiid|anilist|anilistid|edition)[-=][^\]]+\])`
	reDirTrailingMeta  = regexp.MustCompile(`(?i)((?:\s*` + dirTrailingTagCore + `)+)$`)
	reFileDashSEAnchor = regexp.MustCompile(`(?i)(\s+-\s+S\d{1,4}(?:E\d{1,4}(?:\s*-\s*E?\d{1,4})?)?)(?:$|[\s.\-_\[【(（])`)
	reFilePlainSE      = regexp.MustCompile(`(?i)((?:^|[\s._])S\d{1,4}E\d{1,4}(?:\s*-\s*E?\d{1,4})?)(?:$|[\s.\-_\[【(（])`)
	reFileMovieTagGrp  = regexp.MustCompile(`(?i)(?:[\s.]*` + dirTrailingTagCore + `)+`)
	reFileTrailingQual = regexp.MustCompile(`(?i)((?:\s+-\s+(?:\[[^\]]+\]|(?:2160|1080|720|480|4320|1440)[pi]|[248]K)[^\n]*)|(?:\s+\[[^\]]+\](?:-(?:Part|CD|Disc|Disk|DVD)\s*\d+)?)|(?:-(?:Part|CD|Disc|Disk|DVD)\s*\d+))$`)

	reJinjaReplaceCall  = regexp.MustCompile(`\|replace\(\s*['"]([^'"]*)['"]\s*,\s*['"]([^'"]*)['"]\s*\)`)
	rePongoReplacePair  = regexp.MustCompile(`\|replace:\s*['"]([^'"]*)['"]\s*,\s*['"]([^'"]*)['"]`)
	reJinjaZfillCall    = regexp.MustCompile(`\(\s*([A-Za-z0-9_]+)\s*\|\s*string\s*\)\.zfill\((\d+)\)`)
)

type denyAllLoader struct{}

func (denyAllLoader) Abs(base, name string) string { return name }
func (denyAllLoader) Get(path string) (io.Reader, error) {
	return nil, fmt.Errorf("sandbox forbids template file access: %s", path)
}

func getRestrictedPongoSet() *pongo2.TemplateSet {
	pongoSetOnce.Do(func() {
		const maxPongoZfillWidth = 128
		// 注册兼容 Jinja2 的基础安全过滤器
		_ = pongo2.RegisterFilter("zfill", func(in *pongo2.Value, param *pongo2.Value) (*pongo2.Value, *pongo2.Error) {
			s := in.String()
			width := param.Integer()
			if width <= 0 {
				return pongo2.AsValue(s), nil
			}
			if width > maxPongoZfillWidth {
				width = maxPongoZfillWidth
			}
			if len(s) >= width {
				return pongo2.AsValue(s), nil
			}
			return pongo2.AsValue(strings.Repeat("0", width-len(s)) + s), nil
		})
		_ = pongo2.RegisterFilter("replace", func(in *pongo2.Value, param *pongo2.Value) (*pongo2.Value, *pongo2.Error) {
			s := in.String()
			spec := param.String()
			// 支持 'old=>new'（首选）及 'old,new'
			var parts []string
			if strings.Contains(spec, "=>") {
				parts = strings.SplitN(spec, "=>", 2)
			} else {
				parts = strings.SplitN(spec, ",", 2)
			}
			if len(parts) != 2 {
				return pongo2.AsValue(s), nil
			}
			oldStr := parts[0]
			newStr := parts[1]
			return pongo2.AsValue(strings.ReplaceAll(s, oldStr, newStr)), nil
		})
		_ = pongo2.RegisterFilter("string", func(in *pongo2.Value, _ *pongo2.Value) (*pongo2.Value, *pongo2.Error) {
			return pongo2.AsValue(in.String()), nil
		})

		set := pongo2.NewSet("neolex-rename-sandbox", denyAllLoader{})
		// 禁用所有文件读取/模板逃逸标签，构建受限沙盒
		for _, tag := range []string{"include", "extends", "import", "ssi", "macro", "from"} {
			_ = set.BanTag(tag)
		}
		pongoSet = set
	})
	return pongoSet
}

// BuildRenameContext 根据 ParsedMedia + MediaInfo 构造兼容 MoviePilot Jinja2/Pongo2 的渲染上下文。
func BuildRenameContext(pm *domain.ParsedMedia, media *domain.MediaInfo, fileExt string) map[string]any {
	ctx := make(map[string]any, 24)
	title := ""
	enTitle := ""
	origTitle := ""
	year := ""
	tmdbid := ""
	if media != nil {
		title = sanitizeControlChars(media.Title)
		enTitle = sanitizeControlChars(media.EnTitle)
		origTitle = sanitizeControlChars(media.OriginalTitle)
		year = strings.TrimSpace(media.Year)
		if media.TMDBID > 0 {
			tmdbid = strconv.Itoa(media.TMDBID)
		}
	}
	if pm != nil {
		if title == "" {
			title = sanitizeControlChars(pm.Title)
		}
		if enTitle == "" {
			enTitle = sanitizeControlChars(pm.ENName)
		}
		if year == "" {
			year = strings.TrimSpace(pm.Year)
		}
		if tmdbid == "" && pm.ExplicitTMDBID != nil && *pm.ExplicitTMDBID > 0 {
			tmdbid = strconv.Itoa(*pm.ExplicitTMDBID)
		}
	}

	ctx["title"] = title
	ctx["en_title"] = enTitle
	ctx["original_title"] = origTitle
	ctx["original_name"] = resolveOriginalFilename(pm)
	ctx["year"] = year
	if year != "" {
		ctx["title_year"] = fmt.Sprintf("%s (%s)", title, year)
	} else {
		ctx["title_year"] = title
	}
	ctx["tmdbid"] = tmdbid
	if media != nil {
		ctx["imdbid"] = strings.TrimSpace(media.IMDBID)
		ctx["doubanid"] = strings.TrimSpace(media.DoubanID)
		ctx["category"] = strings.TrimSpace(media.Category)
	}
	if fileExt != "" && !strings.HasPrefix(fileExt, ".") {
		fileExt = "." + fileExt
	}
	ctx["fileExt"] = fileExt

	resolvedType := domain.MediaTypeUnknown
	if media != nil && media.Type != domain.MediaTypeUnknown && media.Type != "" {
		resolvedType = domain.NormalizeMediaType(string(media.Type))
	}
	if resolvedType == domain.MediaTypeUnknown && pm != nil && pm.Type != domain.MediaTypeUnknown && pm.Type != "" {
		resolvedType = domain.NormalizeMediaType(string(pm.Type))
	}
	hasTVSeasonEpSignal := (pm != nil && (pm.BeginSeason != nil || pm.BeginEpisode != nil || len(pm.EpisodeList) > 0)) ||
		(media != nil && media.Season != nil)
	isTVContext := resolvedType == domain.MediaTypeTV || (resolvedType == domain.MediaTypeUnknown && hasTVSeasonEpSignal)

	if isTVContext {
		var seasonStr, seasonFmt string
		if pm != nil && pm.BeginSeason != nil {
			seasonStr = formatSeasonValue(pm.BeginSeason, pm.EndSeason)
			seasonFmt = FormatSeasonString(pm)
			if seasonFmt == "" {
				seasonFmt = formatSNum(*pm.BeginSeason)
			}
		} else if media != nil && media.Season != nil {
			seasonStr = strconv.Itoa(*media.Season)
			seasonFmt = formatSNum(*media.Season)
		} else {
			seasonStr = "1"
			seasonFmt = "S01"
		}
		ctx["season"] = seasonStr
		ctx["season_format"] = seasonFmt
		ctx["season_fmt"] = seasonFmt

		if pm != nil {
			if epStr := formatEpisodeValue(pm); epStr != "" {
				ctx["episode"] = epStr
			}
			epFmt := FormatEpisodeString(pm)
			ctx["episode_format"] = epFmt
			se := FormatSeasonEpisode(pm)
			if pm.BeginSeason == nil && media != nil && media.Season != nil && epFmt != "" {
				se = formatSNum(*media.Season) + epFmt
			}
			ctx["season_episode"] = se
		}
	}

	if pm != nil {
		ctx["name"] = pm.Title
		ctx["en_name"] = pm.ENName
		ctx["org_string"] = pm.OrgString

		rewrittenRaw, rewrittenClean := resolveWordRewrittenText(pm)
		videoFormat := pm.ResourcePix
		resourceType := pm.ResourceType
		videoCodec := pm.VideoEncode
		videoBit := pm.VideoBit
		effect := pm.ResourceEffect
		audioCodec := pm.AudioEncode
		webSource := pm.WebSource
		releaseGroup := pm.ReleaseGroupSource
		if releaseGroup == "" {
			releaseGroup = pm.ResourceTeam
		}
		// 词替换生效后，若上游传入的 ParsedMedia 仍有未填充的技术字段，基于词替换后的最新文本补齐（不覆写已有值）
		if len(pm.ApplyWords) > 0 && rewrittenRaw != "" &&
			(videoCodec == "" || audioCodec == "" || resourceType == "" || videoFormat == "" || releaseGroup == "") {
			reTree := ScanLexTree(rewrittenRaw, pm.DirChain, pm.IsFile)
			reEv := parseTitleWithDialectCfg(reTree, rewrittenRaw, dialectParseCfg{})
			if videoFormat == "" {
				videoFormat = reEv.ResourcePix
			}
			if resourceType == "" {
				resourceType = reEv.ResourceType
			}
			if videoCodec == "" {
				videoCodec = reEv.VideoEncode
			}
			if videoBit == "" {
				videoBit = reEv.VideoBit
			}
			if effect == "" {
				effect = reEv.ResourceEffect
			}
			if audioCodec == "" {
				audioCodec = reEv.AudioEncode
			}
			if webSource == "" {
				webSource = reEv.WebSource
			}
			if releaseGroup == "" {
				if reEv.ReleaseGroupSource != "" {
					releaseGroup = reEv.ReleaseGroupSource
				} else {
					releaseGroup = reEv.ResourceTeam
				}
			}
		}

		edition := FormatEditionCombined(pm)
		if edition == "" {
			if resourceType != "" && effect != "" {
				edition = resourceType + " " + effect
			} else if resourceType != "" {
				edition = resourceType
			} else {
				edition = effect
			}
		}

		ctx["videoFormat"] = videoFormat
		ctx["resourceType"] = resourceType
		ctx["edition"] = edition
		ctx["videoCodec"] = videoCodec
		ctx["videoBit"] = videoBit
		ctx["effect"] = effect
		ctx["audioCodec"] = audioCodec
		ctx["webSource"] = webSource
		ctx["part"] = pm.Part
		ctx["customization"] = pm.Customization
		ctx["variant"] = string(pm.ContentVariant)
		ctx["releaseGroup"] = releaseGroup
		ctx["wordRewrittenName"] = rewrittenClean
	}
	return ctx
}

// resolveOriginalFilename 从 ParsedMedia.OrgString 提取清洗后的原始文件名（去路径、去安全媒体扩展名、去危险路径字符），
// 供模板变量 {{original_name}} 使用（原语种片名由 {{original_title}} 独立承载）。
func resolveOriginalFilename(pm *domain.ParsedMedia) string {
	if pm == nil {
		return ""
	}
	raw := strings.TrimSpace(pm.OrgString)
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "{@}") {
		raw = unescapeTTGDotToken(raw)
	}
	seg := strings.TrimSpace(raw)
	if idx := strings.LastIndexAny(seg, `/\`); idx >= 0 && idx+1 < len(seg) {
		seg = seg[idx+1:]
	}
	if ext := ExtractSafeMediaExt(seg); ext != "" && len(seg) > len(ext) {
		seg = seg[:len(seg)-len(ext)]
	}
	seg = pluginsdk.SanitizeSingleSegment(seg)
	seg = strings.ReplaceAll(seg, "..", "")
	seg = collapseSpaces(seg)
	if seg == "" || rePureDots.MatchString(seg) {
		return ""
	}
	return seg
}

// formatSeasonValue 将季号或季范围格式化为模板字符串（如 "0"、"1"、"1-2"），
// 确保 S00 特别篇以非空字符串 "0" 传入 Jinja/Pongo2 时条件判断 {% if season %} 为真。
func formatSeasonValue(beginSeason, endSeason *int) string {
	if beginSeason == nil {
		return ""
	}
	b := *beginSeason
	if endSeason != nil && *endSeason > b {
		return fmt.Sprintf("%d-%d", b, *endSeason)
	}
	return strconv.Itoa(b)
}

// formatEpisodeValue 将单集或多集范围格式化为模板字符串（如 "0"、"1"、"1-2"），
// 与 episode_format / season_episode 完整对齐。
func formatEpisodeValue(pm *domain.ParsedMedia) string {
	if pm == nil {
		return ""
	}
	if pm.BeginEpisode != nil {
		b := *pm.BeginEpisode
		if pm.EndEpisode != nil && *pm.EndEpisode > b {
			return fmt.Sprintf("%d-%d", b, *pm.EndEpisode)
		}
		return strconv.Itoa(b)
	}
	if len(pm.EpisodeList) > 0 {
		first := pm.EpisodeList[0]
		last := pm.EpisodeList[len(pm.EpisodeList)-1]
		if last > first {
			return fmt.Sprintf("%d-%d", first, last)
		}
		return strconv.Itoa(first)
	}
	return ""
}

// resolveWordRewrittenText 还原 Stage 0 词表改写后的文本及其去路径/去扩展名清洗版（供模板 wordRewrittenName 使用）。
// 当未触发任何自定义识别词时，返回清洗后的原始输入名，保证模板始终可用且行为一致。
func resolveWordRewrittenText(pm *domain.ParsedMedia) (rawRewritten string, cleanName string) {
	if pm == nil {
		return "", ""
	}
	raw := strings.TrimSpace(pm.OrgString)
	if raw == "" {
		return "", ""
	}
	if strings.Contains(raw, "{@}") {
		raw = unescapeTTGDotToken(raw)
	}
	if len(pm.ApplyWords) > 0 {
		rawRewritten = ApplyOverlay(raw, pm.ApplyWords, nil).PreparedText
	} else if hasExplicitAnchorDelimiter(raw) && explicitAnchorHintAC.ContainsAny(raw) {
		rawRewritten, _ = ExtractExplicitAnchor(raw)
	} else {
		rawRewritten = raw
	}

	seg := strings.TrimSpace(rawRewritten)
	if idx := strings.LastIndexAny(seg, `/\`); idx >= 0 && idx+1 < len(seg) {
		seg = seg[idx+1:]
	}
	if ext := ExtractSafeMediaExt(seg); ext != "" && len(seg) > len(ext) {
		seg = seg[:len(seg)-len(ext)]
	}
	cleanName = collapseSpaces(sanitizeControlChars(seg))
	return rawRewritten, cleanName
}

var knownSafeMediaExts = map[string]bool{
	".mkv": true, ".mp4": true, ".avi": true, ".mov": true, ".wmv": true, ".flv": true,
	".webm": true, ".ts": true, ".m2ts": true, ".rmvb": true, ".m4v": true, ".mpg": true,
	".mpeg": true, ".vob": true, ".iso": true, ".strm": true, ".bdmv": true,
	".ass": true, ".ssa": true, ".srt": true, ".sup": true, ".vtt": true, ".sub": true, ".idx": true, ".nfo": true,
}

// ExtractSafeMediaExt 仅提取合法的媒体或字幕扩展名（避免把 `DTS-HD MA 5.1-Kibo@ADE` 中的 `.1-Kibo@ADE` 误判为文件后缀）。
func ExtractSafeMediaExt(name string) string {
	ext := strings.ToLower(strings.TrimSpace(filepath.Ext(strings.TrimSpace(name))))
	if knownSafeMediaExts[ext] {
		return ext
	}
	return ""
}

// RenderRenamePath 使用 Pongo2 受限沙盒渲染目标相对路径，并强制执行：
// 1. 禁止下划线内部属性、清洗 variant/customization/part 中的斜杠与 `..`；
// 2. 拦截盘符与路径穿越 `..`（但允许单字母+冒号合法片名如 `L: Change the World`）；
// 3. 单级目录 `<= 240B` 保 `(year) {tmdb-xxx}` 尾缀截断；
// 4. 主文件名干 `<= 208B`（预留 32B 给伴生外挂字幕后缀）智能保尾截断（保 SxxExx / [Variant] / (Year) {tmdb-xxx} / -PartN）。
func RenderRenamePath(templateStr string, renameDict map[string]any, baseDir string, opts ...RenameContextOptions) (string, error) {
	isWindows := runtime.GOOS == "windows"
	if len(opts) > 0 && opts[0].WindowsMode {
		isWindows = true
	}

	// 过滤下划线内部键并清洗单段字段
	safeCtx := sanitizeRenameDict(renameDict, isWindows)
	// 若模板同时引用 videoCodec 和 videoBit，且 videoCodec 已含 "10bit" 则去重
	dedupeVideoCodecBit(templateStr, safeCtx)

	// 优先使用原生安全沙盒 Jinja2 引擎（完整支持 {% set %}, 三元 if/else, [list]|select|join, ~, .isdigit() 等老 Neo 全部模板语法）
	rendered, err := RenderJinjaTemplate(templateStr, safeCtx)
	if err != nil {
		// 兼容极少数 Pongo2 专有过滤器回退
		pongoTplStr := normalizeJinjaToPongo(unescapeLegacyTemplateQuotes(templateStr))
		if tpl, perr := getRestrictedPongoSet().FromString(pongoTplStr); perr == nil {
			if out, eerr := tpl.Execute(pongo2.Context(safeCtx)); eerr == nil {
				rendered = out
				err = nil
			}
		}
		if err != nil {
			return "", fmt.Errorf("重命名模板渲染失败: %w", err)
		}
	}

	// 硬兜底：当 ParsedMedia 携带非正片变体且模板未引用 variant（渲染结果也未包含该变体后缀）时，
	// 自动在扩展名前追加 " [<Variant>]"，彻底杜绝正片与 Pure/Plus/Special 落盘同名覆盖或跳过。
	rendered = ensureVariantSuffixInRendered(rendered, safeCtx, templateStr)

	return SanitizeRenderedPath(rendered, baseDir, opts...)
}

func ensureVariantSuffixInRendered(rendered string, safeCtx map[string]any, templateStr string) string {
	if safeCtx == nil || strings.Contains(strings.ToLower(templateStr), "variant") {
		return rendered
	}
	rawVar, ok := safeCtx["variant"]
	if !ok || rawVar == nil {
		return rendered
	}
	variant := strings.TrimSpace(fmt.Sprint(rawVar))
	if variant == "" || strings.EqualFold(variant, "Main") {
		return rendered
	}
	// 先去除可能影响路径分段的危险字符，仅用于文件名后缀
	variant = sanitizeControlChars(variant)
	variant = strings.NewReplacer("/", "-", "\\", "-", "[", "(", "]", ")").Replace(variant)
	variant = strings.TrimSpace(variant)
	if variant == "" || strings.EqualFold(variant, "Main") {
		return rendered
	}
	trimmed := strings.TrimSpace(rendered)
	if trimmed == "" {
		return rendered
	}
	// 仅检查与改写最后一段（文件名），避免误判剧名目录
	lastSep := strings.LastIndexAny(trimmed, `/\`)
	dirPrefix := ""
	fileName := trimmed
	if lastSep >= 0 {
		dirPrefix = trimmed[:lastSep+1]
		fileName = trimmed[lastSep+1:]
	}
	if fileName == "" {
		return rendered
	}
	tag := "[" + variant + "]"
	// 拆分扩展名（仅认安全媒体/字幕扩展名，避免误拆带点号剧名或制作组）
	stem := fileName
	ext := ""
	if safeExt := ExtractSafeMediaExt(fileName); safeExt != "" && len(fileName) > len(safeExt) {
		ext = fileName[len(fileName)-len(safeExt):]
		stem = fileName[:len(fileName)-len(safeExt)]
	}
	lowStem := strings.ToLower(stem)
	if strings.Contains(lowStem, strings.ToLower(tag)) {
		return rendered
	}
	// 若主干（剧集优先检查 SxxExx 锚点之后尾段，避免把剧名自带词误认作后缀）
	// 已以独立分隔 token 形式包含该变体词（如 "-Bonus" / " - Bonus"），不再重复追加。
	checkScope := stem
	if seLoc := reVariantSEAnchor.FindStringIndex(stem); seLoc != nil && seLoc[1] <= len(stem) {
		checkScope = stem[seLoc[1]:]
	}
	if hasDelimitedVariantToken(checkScope, variant) {
		return rendered
	}
	return dirPrefix + strings.TrimRight(stem, " ") + " " + tag + ext
}

func hasDelimitedVariantToken(text, variant string) bool {
	lowText := strings.ToLower(text)
	lowVar := strings.ToLower(variant)
	if lowText == "" || lowVar == "" {
		return false
	}
	isDelim := func(r rune) bool {
		switch r {
		case ' ', '\t', '.', '-', '_', '[', ']', '(', ')', '【', '】', '（', '）':
			return true
		default:
			return false
		}
	}
	offset := 0
	for {
		idx := strings.Index(lowText[offset:], lowVar)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(lowVar)
		leftOK := start == 0
		if !leftOK {
			r, _ := utf8.DecodeLastRuneInString(lowText[:start])
			leftOK = isDelim(r)
		}
		rightOK := end == len(lowText)
		if !rightOK {
			r, _ := utf8.DecodeRuneInString(lowText[end:])
			rightOK = isDelim(r)
		}
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

// SanitizeRenderedPath 对模板或插件重命名 Hook 产出的原始相对路径执行统一安全清洗、防穿越、防盘符与保尾截断校验。
func SanitizeRenderedPath(rendered string, baseDir string, opts ...RenameContextOptions) (string, error) {
	isWindows := runtime.GOOS == "windows"
	if len(opts) > 0 && opts[0].WindowsMode {
		isWindows = true
	}

	rawRender := strings.TrimSpace(rendered)
	if rawRender == "" {
		return "", fmt.Errorf("重命名模板渲染结果为空")
	}

	// 盘符前缀检查（先于反斜杠归一化检查真实盘符路径如 C:/Windows 或 D:\System32 或 C:../escape）
	if reWinDrivePathStart.MatchString(rawRender) || reDriveTraversalPart.MatchString(rawRender) {
		return "", fmt.Errorf("重命名路径禁止包含盘符前缀: %s", rawRender)
	}
	if isWindows && reWinDrivePrefix.MatchString(rawRender) {
		// Windows 模式下任何未清洗的盘符前缀均拦截
		return "", fmt.Errorf("Windows 模式下禁止盘符相对路径: %s", rawRender)
	}

	normalized := strings.ReplaceAll(rawRender, `\`, "/")
	normalized = strings.TrimLeft(normalized, "/")
	rawParts := strings.Split(normalized, "/")

	var cleanParts []string
	for idx, seg := range rawParts {
		isFile := idx == len(rawParts)-1
		trimmed := strings.TrimSpace(seg)
		if trimmed == "" || trimmed == "." {
			continue
		}
		if trimmed == ".." {
			return "", fmt.Errorf("重命名路径禁止包含 '..' 穿越段: %s", rawRender)
		}
		if reBareDrivePart.MatchString(trimmed) || reDriveTraversalPart.MatchString(trimmed) {
			return "", fmt.Errorf("重命名路径禁止包含盘符段: %s", seg)
		}
		normSeg := normalizeRenderedSegment(seg, isFile, isWindows)
		if normSeg == ".." {
			return "", fmt.Errorf("重命名路径禁止包含 '..' 穿越段: %s", rawRender)
		}
		if isFile {
			normSeg = TruncatePathComponent(normSeg, MaxPathComponentBytes, true, MaxFilenameStemBytes)
		} else {
			normSeg = TruncatePathComponent(normSeg, MaxPathComponentBytes, false, 0)
		}
		if normSeg != "" {
			cleanParts = append(cleanParts, normSeg)
		}
	}
	if len(cleanParts) == 0 {
		return "", fmt.Errorf("重命名模板渲染结果无效")
	}

	relPath := filepath.Join(cleanParts...)
	if baseDir == "" {
		return filepath.ToSlash(relPath), nil
	}
	baseClean := filepath.Clean(baseDir)
	finalPath := filepath.Join(baseClean, relPath)
	relCheck, err := filepath.Rel(baseClean, finalPath)
	if err != nil || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("重命名路径超出目标媒体库目录范围: %s", rawRender)
	}
	return finalPath, nil
}

// ApplyTransferRenameHook 在主程序渲染出初始相对路径后，同步调用所有已启用 transfer.rename 插件链（如 SmartRename），
// 并对插件改写结果重新执行 SanitizeRenderedPath 安全清洗；插件未启用、未改动或结果不合法时无损回退原 rendered。
func ApplyTransferRenameHook(
	ctx context.Context,
	invoker domain.TransferRenameHookInvoker,
	templateStr string,
	renameDict map[string]any,
	media *domain.MediaInfo,
	rendered string,
	baseDir string,
	opts ...RenameContextOptions,
) string {
	if invoker == nil || strings.TrimSpace(rendered) == "" {
		return rendered
	}
	in := domain.TransferRenameHookInput{
		TemplateString: templateStr,
		RenameDict:     renameDict,
		RenderStr:      rendered,
	}
	if len(opts) > 0 {
		in.DryRun = opts[0].DryRun
		in.Stage = strings.TrimSpace(opts[0].Stage)
	}
	if in.Stage == "" {
		if in.DryRun {
			in.Stage = "dry_run"
		} else {
			in.Stage = "execute"
		}
	}
	if media != nil {
		in.Category = strings.TrimSpace(media.Category)
		in.TMDBID = media.TMDBID
		in.MediaType = string(media.Type)
	}
	if in.Category == "" && renameDict != nil {
		if c, ok := renameDict["category"].(string); ok {
			in.Category = strings.TrimSpace(c)
		}
	}
	if in.TMDBID == 0 && renameDict != nil {
		if rawID, ok := renameDict["tmdbid"].(string); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(rawID)); err == nil && n > 0 {
				in.TMDBID = n
			}
		}
	}
	res := invoker.InvokeTransferRename(ctx, in)
	if !res.Updated || strings.TrimSpace(res.UpdatedStr) == "" || res.UpdatedStr == rendered {
		return rendered
	}
	sanitized, err := SanitizeRenderedPath(res.UpdatedStr, baseDir, opts...)
	if err != nil || strings.TrimSpace(sanitized) == "" {
		slog.Warn("重命名插件输出路径未通过安全清洗，已回退原渲染路径",
			"source", res.Source,
			"stage", in.Stage,
			"rejected_path", res.UpdatedStr,
			"fallback_path", rendered,
			"error", err,
		)
		return rendered
	}
	return sanitized
}

func normalizeJinjaToPongo(tpl string) string {
	// (season|string).zfill(2) -> season|zfill:2
	out := reJinjaZfillCall.ReplaceAllString(tpl, "$1|zfill:$2")
	// |replace(' ', '.') 与 |replace:' ','.' 统一转译为合法 Pongo2 单参数 |replace:' =>.'
	out = reJinjaReplaceCall.ReplaceAllString(out, "|replace:'$1=>$2'")
	out = rePongoReplacePair.ReplaceAllString(out, "|replace:'$1=>$2'")
	return out
}

func sanitizeControlChars(s string) string {
	return pluginsdk.SanitizeControlChars(s)
}

func sanitizeRenameDict(dict map[string]any, _ bool) map[string]any {
	return pluginsdk.SanitizeRenameDict(dict)
}

func dedupeVideoCodecBit(tpl string, ctx map[string]any) {
	if !strings.Contains(tpl, "videoBit") {
		return
	}
	codec, _ := ctx["videoCodec"].(string)
	bit, _ := ctx["videoBit"].(string)
	if codec != "" && bit != "" && strings.Contains(strings.ToLower(codec), strings.ToLower(bit)) {
		ctx["videoBit"] = ""
	}
}

func sanitizeIllegalColon(s string) string {
	return pluginsdk.SanitizeIllegalColon(s)
}

func normalizeRenderedSegment(seg string, isFile, _ bool) string {
	cleaned := sanitizeControlChars(seg)
	if cleaned == "" || cleaned == ".." {
		return cleaned
	}
	cleaned = pluginsdk.SanitizeIllegalFilenameChars(cleaned)
	if cleaned == "" {
		if !isFile {
			return "．"
		}
		return "media"
	}
	if rePureDots.MatchString(cleaned) {
		return strings.Repeat("．", len(cleaned))
	}
	if !isFile {
		cleaned = strings.TrimRight(cleaned, " .")
		if cleaned == "" {
			return "．"
		}
		return cleaned
	}

	// 文件名：仅对主干做空洞规整，绝不改动扩展名
	dot := strings.LastIndexByte(cleaned, '.')
	stem := cleaned
	ext := ""
	if dot > 0 && !strings.HasSuffix(cleaned[dot:], " ") {
		stem = cleaned[:dot]
		ext = strings.TrimRight(cleaned[dot:], " .")
		if ext == "." {
			ext = ""
		}
	}
	for {
		next := reDoubleDashGap.ReplaceAllString(stem, " - ")
		if next == stem {
			break
		}
		stem = next
	}
	stem = reDashBeforeDot.ReplaceAllString(stem, ".$1")
	stem = reDashBeforeHyphen.ReplaceAllString(stem, "-$1")
	stem = reTrailingDashChain.ReplaceAllString(stem, "")
	for {
		next := strings.TrimSpace(reTrailingDashGap.ReplaceAllString(stem, ""))
		next = strings.TrimSpace(reLeadingDashGap.ReplaceAllString(next, ""))
		if next == stem {
			break
		}
		stem = next
	}
	stem = strings.TrimRight(strings.TrimSpace(stem), " .")
	if stem == "" {
		stem = "media"
	}
	return stem + ext
}

// TruncatePathComponent 对单级目录或文件名执行 UTF-8 字节上限安全智能保尾截断。
func TruncatePathComponent(component string, maxBytes int, preserveExt bool, maxStemBytes int) string {
	if component == "" || maxBytes <= 0 {
		return component
	}
	if preserveExt {
		body, suffix := splitSubtitleCompoundSuffix(component)
		if suffix == "" {
			if dot := strings.LastIndexByte(component, '.'); dot > 0 {
				body = component[:dot]
				suffix = component[dot:]
			}
		}
		suffixBytes := len(suffix)
		stemBudget := maxBytes
		if suffix != "" && suffixBytes < maxBytes {
			stemBudget = maxBytes - suffixBytes
		}
		if maxStemBytes > 0 && maxStemBytes < stemBudget {
			stemBudget = maxStemBytes
		}
		if len(component) <= maxBytes && len(body) <= stemBudget {
			return component
		}
		if suffix != "" && suffixBytes < maxBytes && stemBudget > 0 {
			trimmed := strings.TrimRight(TruncateFilenameStem(body, stemBudget), " .")
			if trimmed != "" {
				return trimmed + suffix
			}
		}
		fb := strings.TrimRight(truncateUTF8Bytes(component, maxBytes), " .")
		if fb != "" {
			return fb
		}
		return truncateUTF8Bytes(component, maxBytes)
	}

	if len(component) <= maxBytes {
		return component
	}
	// 目录截断：优先保留尾部 (Year) / {tmdb-xxx} 等标签
	if m := reDirTrailingMeta.FindStringSubmatchIndex(component); m != nil && m[0] > 0 {
		suffix := component[m[0]:]
		body := component[:m[0]]
		if len(suffix) < maxBytes {
			trimmed := strings.TrimRight(truncateUTF8Bytes(body, maxBytes-len(suffix)), " .")
			if trimmed != "" {
				return trimmed + suffix
			}
		}
	}
	fb := strings.TrimRight(truncateUTF8Bytes(component, maxBytes), " .")
	if fb != "" {
		return fb
	}
	return truncateUTF8Bytes(component, maxBytes)
}

// TruncateFilenameStem 对超长文件名主干（默认上限 208B）执行智能保尾截断：
// 剧集保 `SxxExx` + `[Variant]`/`[2160p]`/`-PartN`；电影保 `(Year) {tmdb-xxx}` + 版本后缀。
func TruncateFilenameStem(stem string, budget int) string {
	if budget <= 0 || stem == "" || len(stem) <= budget {
		return stem
	}

	// 1. 剧集场景：定位标准季集锚点
	seLoc := reFileDashSEAnchor.FindStringSubmatchIndex(stem)
	if seLoc == nil {
		seLoc = reFilePlainSE.FindStringSubmatchIndex(stem)
	}
	if seLoc != nil && seLoc[2] > 0 {
		head := stem[:seLoc[2]]
		seAnchor := stem[seLoc[2]:seLoc[3]]
		afterSE := stem[seLoc[3]:]
		fullTail := seAnchor + afterSE
		minHead := min(len(head), 30)
		if len(fullTail)+minHead <= budget {
			trimmedHead := strings.TrimRight(truncateUTF8Bytes(head, budget-len(fullTail)), " .-")
			if trimmedHead != "" {
				return trimmedHead + fullTail
			}
		}
		// 尾部也过长时，保住片名前缀 + SxxExx + 末尾核心标签
		endTag := ""
		middle := afterSE
		if em := reFileTrailingQual.FindStringSubmatchIndex(afterSE); em != nil {
			cand := afterSE[em[2]:em[3]]
			if len(cand)+len(seAnchor)+minHead <= budget {
				endTag = cand
				middle = afterSE[:em[2]]
			}
		}
		fixed := len(seAnchor) + len(endTag)
		if fixed < budget {
			rem := budget - fixed
			if middle != "" {
				headBudget := min(len(head), max(minHead, rem/2))
				midBudget := rem - headBudget
				th := strings.TrimRight(truncateUTF8Bytes(head, headBudget), " .-")
				tm := strings.TrimRight(truncateUTF8Bytes(middle, midBudget), " .-")
				if th != "" {
					return th + seAnchor + tm + endTag
				}
			} else {
				th := strings.TrimRight(truncateUTF8Bytes(head, rem), " .-")
				if th != "" {
					return th + seAnchor + endTag
				}
			}
		}
	}

	// 2. 电影场景：优先保留 (Year) / {tmdb-ID} 与版本尾缀
	allTags := reFileMovieTagGrp.FindAllStringIndex(stem, -1)
	var movieHead, movieTail string
	for i := len(allTags) - 1; i >= 0; i-- {
		m := allTags[i]
		if m[0] > 0 && (m[1] == len(stem) || strings.ContainsRune(" .-_", rune(stem[m[1]]))) {
			movieHead = stem[:m[0]]
			movieTail = stem[m[0]:]
			break
		}
	}
	if movieTail == "" {
		if m := reFileTrailingQual.FindStringSubmatchIndex(stem); m != nil && m[2] > 0 {
			movieHead = stem[:m[2]]
			movieTail = stem[m[2]:m[3]]
		}
	}
	if movieHead != "" && movieTail != "" {
		minHead := min(len(movieHead), 30)
		if len(movieTail)+minHead <= budget {
			th := strings.TrimRight(truncateUTF8Bytes(movieHead, budget-len(movieTail)), " .-")
			if th != "" {
				return th + movieTail
			}
		}
	}

	trimmed := strings.TrimRight(truncateUTF8Bytes(stem, budget), " .")
	if trimmed != "" {
		return trimmed
	}
	return truncateUTF8Bytes(stem, budget)
}

func splitSubtitleCompoundSuffix(component string) (string, string) {
	dot := strings.LastIndexByte(component, '.')
	if dot <= 0 {
		return component, ""
	}
	ext := component[dot:]
	if _, isSub := subtitleFileExtensions[strings.ToLower(ext)]; !isSub {
		return component, ""
	}
	body := component[:dot]
	parts := []string{ext}
	for {
		prevDot := strings.LastIndexByte(body, '.')
		if prevDot <= 0 {
			break
		}
		tok := body[prevDot+1:]
		low := strings.ToLower(tok)
		if _, ok := subtitleLangTailTokens[low]; ok || (len(tok) >= 1 && len(tok) <= 2 && isAllASCIIDigits(tok)) {
			parts = append(parts, "."+tok)
			body = body[:prevDot]
		} else {
			break
		}
	}
	// 反转拼接
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return body, strings.Join(parts, "")
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 || s == "" {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	used := 0
	for i, r := range s {
		rLen := utf8.RuneLen(r)
		if used+rLen > maxBytes {
			return s[:i]
		}
		used += rLen
	}
	return s
}
