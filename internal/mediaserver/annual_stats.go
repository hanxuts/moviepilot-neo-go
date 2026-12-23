package mediaserver

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const (
	// VerifiedArtworkScheme 是 mediaserver 包返回给 L4 API 层的受控内部图片引用前缀，
	// 仅在宿主刚刚从对应 Emby/Plex 实例亲手核实该条目 ID 后生成，由 L4 统一签发为同源 /api/v1/plugin/artwork?token=...。
	VerifiedArtworkScheme = "ms-verified://"
)

var (
	reStrictISO8601Date = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	reSafeEmbyUserID    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	reEpisodeTitleSplit = regexp.MustCompile(`\s+-\s+[sS]\d+[eE]\d+`)
)

func buildVerifiedArtworkRef(serverName, itemID, imgType string) string {
	cleanID := strings.TrimSpace(itemID)
	if cleanID == "" {
		return ""
	}
	if _, err := SanitizeItemID(cleanID); err != nil {
		return ""
	}
	if imgType != "Backdrop" {
		imgType = "Primary"
	}
	return VerifiedArtworkScheme + url.PathEscape(serverName) + "/" + url.PathEscape(cleanID) + "/" + imgType
}

func normalizeQueryWindow(startDate, endDate string) (sd, ed string, startUnix, endUnix int64) {
	sd = strings.TrimSpace(startDate)
	ed = strings.TrimSpace(endDate)
	if len(sd) >= 10 {
		sd = sd[:10]
	}
	if len(ed) >= 10 {
		ed = ed[:10]
	}
	if !reStrictISO8601Date.MatchString(sd) {
		sd = "2000-01-01"
	}
	if !reStrictISO8601Date.MatchString(ed) {
		ed = time.Now().Format("2006-01-02")
	}
	loc := time.Local
	st, err1 := time.ParseInLocation("2006-01-02 15:04:05", sd+" 00:00:00", loc)
	et, err2 := time.ParseInLocation("2006-01-02 15:04:05", ed+" 23:59:59", loc)
	if err1 != nil {
		st = time.Date(2000, 1, 1, 0, 0, 0, 0, loc)
	}
	if err2 != nil {
		et = time.Now()
	}
	return sd, ed, st.Unix(), et.Unix()
}

func computeStreakFromDaySet(daySet map[string]struct{}) int {
	if len(daySet) == 0 {
		return 0
	}
	days := make([]string, 0, len(daySet))
	for d := range daySet {
		if len(d) == 10 {
			days = append(days, d)
		}
	}
	if len(days) == 0 {
		return 0
	}
	sort.Strings(days)
	best, cur := 1, 1
	prev, prevErr := time.Parse("2006-01-02", days[0])
	for i := 1; i < len(days); i++ {
		t, err := time.Parse("2006-01-02", days[i])
		if err == nil && prevErr == nil {
			diff := int(math.Round(t.Sub(prev).Hours() / 24))
			if diff == 1 {
				cur++
				if cur > best {
					best = cur
				}
			} else if diff > 1 {
				cur = 1
			}
		} else {
			cur = 1
		}
		prev, prevErr = t, err
	}
	return best
}

func rankNamedCounts(counts map[string]int, secs map[string]int64, total int, limit int) []pluginsdk.AnnualNamedCount {
	if len(counts) == 0 {
		return nil
	}
	out := make([]pluginsdk.AnnualNamedCount, 0, len(counts))
	for k, c := range counts {
		name := strings.TrimSpace(k)
		if name == "" || c <= 0 {
			continue
		}
		var s int64
		if secs != nil {
			s = secs[k]
		}
		pct := 0.0
		if total > 0 {
			pct = math.Round(float64(c)*1000.0/float64(total)) / 10.0
		}
		out = append(out, pluginsdk.AnnualNamedCount{
			Name:     name,
			Count:    c,
			Seconds:  s,
			SharePct: pct,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Seconds != out[j].Seconds {
			return out[i].Seconds > out[j].Seconds
		}
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Name < out[j].Name
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func decadeBucket(year int) string {
	if year < 1920 || year > 2100 {
		return ""
	}
	return fmt.Sprintf("%ds", (year/10)*10)
}

func parseEmbyLocalTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	// 兼容 PlaybackActivity "2026-12-20 23:23:44.5772992" 与 ISO8601 "2026-12-20T15:23:44.0000000Z"
	if strings.Contains(s, "T") {
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05"} {
			if t, err := time.Parse(layout, s); err == nil {
				return t.In(time.Local), true
			}
		}
	}
	clean := s
	if dot := strings.IndexByte(clean, '.'); dot >= 0 {
		clean = clean[:dot]
	}
	if len(clean) >= 19 {
		if t, err := time.ParseInLocation("2006-01-02 15:04:05", clean[:19], time.Local); err == nil {
			return t, true
		}
	}
	if len(clean) >= 10 {
		if t, err := time.ParseInLocation("2006-01-02", clean[:10], time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func extractShowNameFromActivityItem(itemName string) string {
	s := strings.TrimSpace(itemName)
	if loc := reEpisodeTitleSplit.FindStringIndex(s); len(loc) == 2 && loc[0] > 0 {
		return strings.TrimSpace(s[:loc[0]])
	}
	if parts := strings.Split(s, " - "); len(parts) >= 2 && strings.TrimSpace(parts[0]) != "" {
		return strings.TrimSpace(parts[0])
	}
	return s
}

var (
	reTrailingParenYear = regexp.MustCompile(`\s*[\(（](?:19|20)\d{2}[\)）]\s*$`)
	reTrailingSeasonTag = regexp.MustCompile(`(?i)[\s·•:：\-_—(（\[【]*(?:第\s*[一二三四五六七八九十百零〇两0-9]+\s*[季部期篇]|season\s*\d{1,2}|s0?\d{1,2}|part\s*\d{1,2})[)）\]】]*\s*$`)
	reTitleNoiseRunes   = regexp.MustCompile(`[\s·•:：\-_—~～!！?？,，.。/\\'"“”‘’\[\]【】()（）]+`)
)

// NormalizeWorkTitleKey 将影视作品标题归一化为跨源匹配键（去首尾年份括注、标点与大小写差异）。
func NormalizeWorkTitleKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reTrailingParenYear.ReplaceAllString(s, "")
	s = strings.ToLower(strings.TrimSpace(s))
	norm := reTitleNoiseRunes.ReplaceAllString(s, "")
	if norm != "" {
		return norm
	}
	return s
}

// NormalizeWorkBaseTitleKey 在 NormalizeWorkTitleKey 基础上额外剥离末尾季号（如「第三季」「Season 2」），
// 用于精确剧名未命中时的跨源基名回退匹配。
func NormalizeWorkBaseTitleKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reTrailingParenYear.ReplaceAllString(s, "")
	if stripped := strings.TrimSpace(reTrailingSeasonTag.ReplaceAllString(s, "")); stripped != "" {
		s = stripped
	}
	return NormalizeWorkTitleKey(s)
}

func embyMetaHasPrimaryPoster(m *embyRichItemMeta) bool {
	if m == nil || strings.EqualFold(m.Type, "Episode") {
		return false
	}
	return len(m.ImageTags) > 0 && strings.TrimSpace(m.ImageTags["Primary"]) != ""
}

func embyMetaBackdropItemID(m *embyRichItemMeta) string {
	if m == nil {
		return ""
	}
	if len(m.BackdropImageTags) > 0 && strings.TrimSpace(m.ID) != "" {
		return strings.TrimSpace(m.ID)
	}
	if len(m.ParentBackdropImgTags) > 0 && strings.TrimSpace(m.ParentBackdropItemID) != "" {
		return strings.TrimSpace(m.ParentBackdropItemID)
	}
	return ""
}

// ==================== 1. Emby / Jellyfin 双擎年度报告采集器 ====================

type embyRichItemMeta struct {
	ID                    string `json:"Id"`
	Name                  string `json:"Name"`
	OriginalTitle         string `json:"OriginalTitle"`
	Type                  string `json:"Type"`
	SeriesID              string `json:"SeriesId"`
	SeriesName            string `json:"SeriesName"`
	ProductionYear        int    `json:"ProductionYear"`
	CommunityRating       float64 `json:"CommunityRating"`
	RunTimeTicks          int64  `json:"RunTimeTicks"`
	Genres                []string `json:"Genres"`
	ImageTags             map[string]string `json:"ImageTags"`
	BackdropImageTags     []string `json:"BackdropImageTags"`
	ParentBackdropItemID  string `json:"ParentBackdropItemId"`
	ParentBackdropImgTags []string `json:"ParentBackdropImageTags"`
	Studios               []struct {
		Name string `json:"Name"`
	} `json:"Studios"`
	People []struct {
		Name string `json:"Name"`
		Type string `json:"Type"`
	} `json:"People"`
	MediaSources []struct {
		Bitrate     int64 `json:"Bitrate"`
		MediaStreams []struct {
			Type         string `json:"Type"`
			Codec        string `json:"Codec"`
			Width        int    `json:"Width"`
			Height       int    `json:"Height"`
			VideoRange   string `json:"VideoRange"`
			DisplayTitle string `json:"DisplayTitle"`
		} `json:"MediaStreams"`
	} `json:"MediaSources"`
	UserData struct {
		PlayCount      int    `json:"PlayCount"`
		Played         bool   `json:"Played"`
		LastPlayedDate string `json:"LastPlayedDate"`
	} `json:"UserData"`
}

func extractEmbySpecs(meta *embyRichItemMeta) []string {
	if meta == nil || len(meta.MediaSources) == 0 {
		return nil
	}
	var specs []string
	seen := make(map[string]struct{})
	add := func(label string) {
		if label == "" {
			return
		}
		if _, dup := seen[label]; !dup {
			seen[label] = struct{}{}
			specs = append(specs, label)
		}
	}
	ms := meta.MediaSources[0]
	for _, st := range ms.MediaStreams {
		switch strings.ToLower(st.Type) {
		case "video":
			if st.Width >= 3800 || st.Height >= 2000 {
				add("4K UHD")
			} else if st.Width >= 1900 || st.Height >= 1000 {
				add("1080p")
			}
			vr := strings.ToLower(st.VideoRange + " " + st.DisplayTitle)
			if strings.Contains(vr, "dolby") || strings.Contains(vr, "dovi") || strings.Contains(vr, "dv") {
				add("Dolby Vision")
			} else if strings.Contains(vr, "hdr") {
				add("HDR10")
			}
		case "audio":
			dt := strings.ToLower(st.Codec + " " + st.DisplayTitle)
			if strings.Contains(dt, "atmos") {
				add("Dolby Atmos")
			} else if strings.Contains(dt, "truehd") {
				add("TrueHD")
			} else if strings.Contains(dt, "dts") {
				add("DTS-HD")
			} else if strings.Contains(dt, "flac") {
				add("FLAC")
			}
		}
	}
	if ms.Bitrate >= 1_000_000 {
		add(fmt.Sprintf("%.1f Mbps", float64(ms.Bitrate)/1_000_000.0))
	}
	if len(specs) > 3 {
		specs = specs[:3]
	}
	return specs
}

// CollectAnnualStats 采集单个 Emby / Jellyfin 实例的年度报告统计（PlaybackActivity + 原生 Items 双擎自动回退）。
func (c *EmbyJellyfinClient) CollectAnnualStats(ctx context.Context, q pluginsdk.EmbyAnnualStatsQuery) (*pluginsdk.EmbyAnnualStatsResponse, error) {
	if c == nil {
		return &pluginsdk.EmbyAnnualStatsResponse{Configured: false}, nil
	}
	qCtx, cancel := context.WithTimeout(ctx, 18*time.Second)
	defer cancel()

	sd, ed, _, _ := normalizeQueryWindow(q.StartDate, q.EndDate)
	resp := &pluginsdk.EmbyAnnualStatsResponse{
		Configured:     true,
		ServerName:     c.cfg.Name,
		ServerType:     c.cfg.Type,
		AvailableYears: []int{time.Now().Year()},
	}
	resp.WatchOverview.DailySeconds = make(map[string]int64)
	monthly := make([]pluginsdk.AnnualMonthlyPoint, 12)
	for i := 0; i < 12; i++ {
		monthly[i] = pluginsdk.AnnualMonthlyPoint{Month: fmt.Sprintf("%02d", i+1)}
	}

	users, err := c.ListUsers(qCtx)
	if err != nil {
		return nil, err
	}
	userNameByID := make(map[string]string, len(users))
	var adminUID string
	for _, u := range users {
		userNameByID[u.UserID] = u.Name
		if u.IsAdmin && adminUID == "" {
			adminUID = u.UserID
		}
	}
	if adminUID == "" && len(users) > 0 {
		adminUID = users[0].UserID
	}

	targetUID := strings.TrimSpace(q.UserID)
	targetUName := strings.TrimSpace(q.Username)
	userUnmatched := false
	if targetUID != "" {
		if !reSafeEmbyUserID.MatchString(targetUID) {
			return nil, fmt.Errorf("非法的 Emby user_id 格式")
		}
		resp.TargetUserID = targetUID
		resp.TargetUserName = userNameByID[targetUID]
	} else if targetUName != "" {
		for _, u := range users {
			if strings.EqualFold(strings.TrimSpace(u.Name), targetUName) {
				targetUID = u.UserID
				resp.TargetUserID = u.UserID
				resp.TargetUserName = u.Name
				break
			}
		}
		if targetUID == "" {
			// 指定了用户名但媒体服无同名成员：Fail-Closed 返回空个人观影，绝不越权回退全服汇总！
			userUnmatched = true
			resp.TargetUserName = targetUName
		}
	}

	// 馆藏统计
	if st, serr := c.GetStatistic(qCtx); serr == nil {
		resp.LibrarySummary.MovieTotal = st.MovieCount
		resp.LibrarySummary.SeriesTotal = st.TVCount
		resp.LibrarySummary.EpisodeTotal = st.EpisodeCount
	}
	if libs, lerr := c.GetLibraries(qCtx); lerr == nil {
		resp.LibrarySummary.LibraryCount = len(libs)
		libItems := make([]pluginsdk.AnnualNamedCount, 0, len(libs))
		for _, l := range libs {
			libItems = append(libItems, pluginsdk.AnnualNamedCount{Name: l.Name, Count: 1})
		}
		resp.LibrarySummary.Libraries = libItems
	}

	if userUnmatched {
		resp.EngineUsed = "unmatched_user"
		resp.WatchOverview.Monthly = monthly
		return resp, nil
	}

	yearsSet := map[int]struct{}{time.Now().Year(): {}}

	type workAgg struct {
		rawItemID     string
		canonicalID   string
		mediaType     string // movie | tv
		title         string
		originalTitle string
		year          int
		rating        float64
		genres        []string
		specs         []string
		posterID      string
		backdropID    string
		watchSeconds  int64
		sessions      int
		directCount   int
		episodesSeen  map[string]struct{}
	}
	worksByRaw := make(map[string]*workAgg)
	clientCounts := make(map[string]int)
	clientSecs := make(map[string]int64)
	deviceCounts := make(map[string]int)
	deviceSecs := make(map[string]int64)
	daySet := make(map[string]struct{})
	monthTopSec := make([]int64, 12)
	monthWorkSec := make([]map[string]int64, 12)
	for i := 0; i < 12; i++ {
		monthWorkSec[i] = make(map[string]int64)
	}

	type userRankAcc struct {
		uid      string
		sec      int64
		sessions int
		days     map[string]struct{}
		topTitle string
		topSec   int64
		workSec  map[string]int64
	}
	userAccMap := make(map[string]*userRankAcc)

	usedActivity := false
	// 引擎 1：尝试 Emby Playback Reporting 插件只读 SQL（严格静态参数校验）
	if c.cfg.Type == ServerTypeEmby {
		var yearRes struct {
			Results [][]any `json:"results"`
		}
		_, yerr := c.doJSON(qCtx, http.MethodPost, "/user_usage_stats/submit_custom_query", nil, map[string]string{
			"CustomQueryString": "SELECT DISTINCT substr(DateCreated, 1, 4) FROM PlaybackActivity WHERE DateCreated IS NOT NULL",
		}, &yearRes)
		if yerr == nil {
			for _, row := range yearRes.Results {
				if len(row) > 0 {
					if yr, err := strconv.Atoi(strings.TrimSpace(fmt.Sprint(row[0]))); err == nil && yr >= 2015 && yr <= 2100 {
						yearsSet[yr] = struct{}{}
					}
				}
			}
			// 构造严格参数化的只读查询（sd/ed 已通过 ^\d{4}-\d{2}-\d{2}$ 正则校验，targetUID 已通过 ^[A-Za-z0-9_-]{1,64}$ 校验）
			sqlStr := fmt.Sprintf(
				"SELECT DateCreated, UserId, ItemId, ItemType, ItemName, PlaybackMethod, ClientName, DeviceName, PlayDuration FROM PlaybackActivity WHERE DateCreated >= '%s 00:00:00' AND DateCreated <= '%s 23:59:59'",
				sd, ed,
			)
			if targetUID != "" {
				sqlStr += fmt.Sprintf(" AND LOWER(REPLACE(UserId, '-', '')) = LOWER(REPLACE('%s', '-', ''))", targetUID)
			}
			sqlStr += " ORDER BY DateCreated ASC LIMIT 25000"

			var actRes struct {
				Results [][]any `json:"results"`
			}
			if _, qerr := c.doJSON(qCtx, http.MethodPost, "/user_usage_stats/submit_custom_query", nil, map[string]string{
				"CustomQueryString": sqlStr,
			}, &actRes); qerr == nil {
				usedActivity = true
				resp.EngineUsed = "playback_reporting"

				var nightSessions int
				var latestNightScore int = -1

				for _, row := range actRes.Results {
					if len(row) < 9 {
						continue
					}
					dtRaw := fmt.Sprint(row[0])
					uidRaw := strings.TrimSpace(fmt.Sprint(row[1]))
					itemID := strings.TrimSpace(fmt.Sprint(row[2]))
					itemType := strings.TrimSpace(fmt.Sprint(row[3]))
					itemName := strings.TrimSpace(fmt.Sprint(row[4]))
					method := strings.TrimSpace(fmt.Sprint(row[5]))
					clientName := strings.TrimSpace(fmt.Sprint(row[6]))
					deviceName := strings.TrimSpace(fmt.Sprint(row[7]))
					durSec, _ := strconv.ParseInt(strings.TrimSpace(fmt.Sprint(row[8])), 10, 64)

					// 过滤音乐/图片及低于 20 秒的瞬时误触；单次封顶 12 小时防挂机脏值
					lowType := strings.ToLower(itemType)
					if lowType == "audio" || lowType == "photo" || durSec < 20 {
						continue
					}
					if durSec > 12*3600 {
						durSec = 12 * 3600
					}

					t, ok := parseEmbyLocalTimestamp(dtRaw)
					if !ok {
						continue
					}
					dayStr := t.Format("2006-01-02")
					clockStr := t.Format("15:04")
					hr := t.Hour()
					wd := (int(t.Weekday()) + 6) % 7 // 0=周一 .. 6=周日
					mIdx := int(t.Month()) - 1

					resp.WatchOverview.TotalSessions++
					resp.WatchOverview.TotalWatchSeconds += durSec
					resp.WatchOverview.DailySeconds[dayStr] += durSec
					if resp.WatchOverview.DailySeconds[dayStr] > resp.WatchOverview.PeakDaySeconds {
						resp.WatchOverview.PeakDaySeconds = resp.WatchOverview.DailySeconds[dayStr]
						resp.WatchOverview.PeakDay = dayStr
					}
					daySet[dayStr] = struct{}{}

					monthly[mIdx].Count++
					monthly[mIdx].Seconds += durSec

					resp.Circadian.HourlySessions[hr]++
					resp.Circadian.HourlySeconds[hr] += durSec
					resp.Circadian.WeekdaySessions[wd]++
					resp.Circadian.WeekdaySeconds[wd] += durSec
					if hr >= 23 || hr < 5 {
						nightSessions++
					}

					lowMethod := strings.ToLower(method)
					isDirect := false
					switch {
					case strings.Contains(lowMethod, "directplay"):
						resp.PlaybackTech.DirectPlayCount++
						isDirect = true
					case strings.Contains(lowMethod, "directstream"):
						resp.PlaybackTech.DirectStreamCount++
						isDirect = true
					case lowMethod != "":
						resp.PlaybackTech.TranscodeCount++
					default:
						resp.PlaybackTech.DirectPlayCount++
						isDirect = true
					}

					if clientName != "" {
						clientCounts[clientName]++
						clientSecs[clientName] += durSec
					}
					if deviceName != "" {
						deviceCounts[deviceName]++
						deviceSecs[deviceName] += durSec
					}

					mType := "movie"
					displayTitle := itemName
					if lowType == "episode" || lowType == "series" {
						mType = "tv"
						displayTitle = extractShowNameFromActivityItem(itemName)
						resp.WatchOverview.WatchedEpisodes++
					}

					if itemID != "" {
						wa, exists := worksByRaw[itemID]
						if !exists {
							wa = &workAgg{
								rawItemID:    itemID,
								canonicalID:  itemID,
								mediaType:    mType,
								title:        displayTitle,
								posterID:     itemID,
								backdropID:   itemID,
								episodesSeen: make(map[string]struct{}),
							}
							worksByRaw[itemID] = wa
						}
						wa.watchSeconds += durSec
						wa.sessions++
						if isDirect {
							wa.directCount++
						}
						if lowType == "episode" {
							wa.episodesSeen[itemID] = struct{}{}
						}
						monthWorkSec[mIdx][itemID] += durSec
						if monthWorkSec[mIdx][itemID] > monthTopSec[mIdx] {
							monthTopSec[mIdx] = monthWorkSec[mIdx][itemID]
							monthly[mIdx].TopTitle = displayTitle
							monthly[mIdx].TopPosterURL = itemID // 稍后归并为剧集海报引用
						}
					}

					// 首尾与最晚深夜票根（00:00 ~ 05:29 按距离零点越深评分越高）
					ticket := &pluginsdk.AnnualTicketMilestone{
						Date:        dayStr,
						Clock:       clockStr,
						Title:       displayTitle,
						Subtitle:    itemName,
						MediaType:   mType,
						Client:      clientName,
						PosterURL:   itemID,
						DurationMin: int(math.Max(1, math.Round(float64(durSec)/60.0))),
					}
					if resp.Circadian.FirstWatchTicket == nil {
						first := *ticket
						first.Label = "年度银幕初遇"
						resp.Circadian.FirstWatchTicket = &first
					}
					last := *ticket
					last.Label = "年度收官放映"
					resp.Circadian.LastWatchTicket = &last

					if hr < 5 || (hr == 5 && t.Minute() <= 30) {
						score := hr*60 + t.Minute()
						if score > latestNightScore && durSec >= 300 {
							latestNightScore = score
							nightT := *ticket
							nightT.Label = "年度最晚不眠散场"
							resp.Circadian.LatestNightTicket = &nightT
						}
					}

					if targetUID == "" && uidRaw != "" {
						ua := userAccMap[uidRaw]
						if ua == nil {
							ua = &userRankAcc{
								uid:     uidRaw,
								days:    make(map[string]struct{}),
								workSec: make(map[string]int64),
							}
							userAccMap[uidRaw] = ua
						}
						ua.sec += durSec
						ua.sessions++
						ua.days[dayStr] = struct{}{}
						ua.workSec[displayTitle] += durSec
						if ua.workSec[displayTitle] > ua.topSec {
							ua.topSec = ua.workSec[displayTitle]
							ua.topTitle = displayTitle
						}
					}
				}

				if resp.WatchOverview.TotalSessions > 0 {
					resp.Circadian.NightOwlPct = math.Round(float64(nightSessions)*1000.0/float64(resp.WatchOverview.TotalSessions)) / 10.0
				}
			}
		}
	}

	// 引擎 2：若未安装 Playback Reporting（或该服是 Jellyfin），自动降级至原生 UserData 已播条目聚合
	if !usedActivity {
		resp.EngineUsed = "userdata_fallback"
		targetUsers := users
		if targetUID != "" {
			targetUsers = nil
			for _, u := range users {
				if strings.EqualFold(strings.ReplaceAll(u.UserID, "-", ""), strings.ReplaceAll(targetUID, "-", "")) {
					targetUsers = append(targetUsers, u)
				}
			}
		}
		var nightSessions int
		for _, u := range targetUsers {
			qVals := url.Values{
				"Recursive":        {"true"},
				"Filters":          {"IsPlayed"},
				"IncludeItemTypes": {"Movie,Episode"},
				"Fields":           {"SeriesId,SeriesName,ProductionYear,CommunityRating,RunTimeTicks,Genres,People,Studios,OriginalTitle,MediaSources"},
				"Limit":            {"5000"},
			}
			var itemsRes struct {
				Items []embyRichItemMeta `json:"Items"`
			}
			if _, ierr := c.doJSON(qCtx, http.MethodGet, "/Users/"+url.PathEscape(u.UserID)+"/Items", qVals, nil, &itemsRes); ierr != nil {
				continue
			}
			for i := range itemsRes.Items {
				it := &itemsRes.Items[i]
				lp := strings.TrimSpace(it.UserData.LastPlayedDate)
				if lp != "" {
					if t, ok := parseEmbyLocalTimestamp(lp); ok {
						yearsSet[t.Year()] = struct{}{}
						dStr := t.Format("2006-01-02")
						if dStr < sd || dStr > ed {
							continue
						}
						playCnt := it.UserData.PlayCount
						if playCnt <= 0 {
							playCnt = 1
						}
						durSec := (it.RunTimeTicks / 10_000_000) * int64(playCnt)
						if durSec <= 0 {
							durSec = 2400 * int64(playCnt)
						}
						resp.WatchOverview.TotalSessions += playCnt
						resp.WatchOverview.TotalWatchSeconds += durSec
						resp.WatchOverview.DailySeconds[dStr] += durSec
						daySet[dStr] = struct{}{}
						hr := t.Hour()
						wd := (int(t.Weekday()) + 6) % 7
						mIdx := int(t.Month()) - 1
						monthly[mIdx].Count += playCnt
						monthly[mIdx].Seconds += durSec
						resp.Circadian.HourlySessions[hr] += playCnt
						resp.Circadian.HourlySeconds[hr] += durSec
						resp.Circadian.WeekdaySessions[wd] += playCnt
						resp.Circadian.WeekdaySeconds[wd] += durSec
						if hr >= 23 || hr < 5 {
							nightSessions += playCnt
						}

						mType := "movie"
						canonID := it.ID
						title := it.Name
						if strings.EqualFold(it.Type, "Episode") {
							mType = "tv"
							resp.WatchOverview.WatchedEpisodes += playCnt
							if it.SeriesID != "" {
								canonID = it.SeriesID
							}
							if it.SeriesName != "" {
								title = it.SeriesName
							}
						}
						wa, exists := worksByRaw[canonID]
						if !exists {
							wa = &workAgg{
								rawItemID:     canonID,
								canonicalID:   canonID,
								mediaType:     mType,
								title:         title,
								originalTitle: it.OriginalTitle,
								year:          it.ProductionYear,
								rating:        it.CommunityRating,
								genres:        it.Genres,
								specs:         extractEmbySpecs(it),
								posterID:      canonID,
								backdropID:    canonID,
								episodesSeen:  make(map[string]struct{}),
							}
							worksByRaw[canonID] = wa
						}
						wa.watchSeconds += durSec
						wa.sessions += playCnt
						wa.directCount += playCnt
						if mType == "tv" {
							wa.episodesSeen[it.ID] = struct{}{}
						}
					}
				}
			}
		}
		resp.PlaybackTech.DirectPlayCount = resp.WatchOverview.TotalSessions
		if resp.WatchOverview.TotalSessions > 0 {
			resp.Circadian.NightOwlPct = math.Round(float64(nightSessions)*1000.0/float64(resp.WatchOverview.TotalSessions)) / 10.0
		}
	}

	// ==================== 批量富化播放条目元数据并将所有单集 100% 归并到父剧集 Series ====================
	lookupUID := targetUID
	if lookupUID == "" {
		lookupUID = adminUID
	}

	rawToMeta := make(map[string]*embyRichItemMeta, 256)
	seriesByTitleKey := make(map[string]*embyRichItemMeta, 256)
	movieByTitleKey := make(map[string]*embyRichItemMeta, 256)

	indexSeriesMeta := func(it *embyRichItemMeta) {
		if it == nil || it.ID == "" {
			return
		}
		rawToMeta[it.ID] = it
		for _, cand := range []string{it.Name, it.OriginalTitle} {
			if k := NormalizeWorkTitleKey(cand); k != "" {
				if existing := seriesByTitleKey[k]; existing == nil || (!embyMetaHasPrimaryPoster(existing) && embyMetaHasPrimaryPoster(it)) {
					seriesByTitleKey[k] = it
				}
			}
			if bk := NormalizeWorkBaseTitleKey(cand); bk != "" {
				if existing := seriesByTitleKey[bk]; existing == nil {
					seriesByTitleKey[bk] = it
				}
			}
		}
	}
	indexMovieMeta := func(it *embyRichItemMeta) {
		if it == nil || it.ID == "" {
			return
		}
		rawToMeta[it.ID] = it
		for _, cand := range []string{it.Name, it.OriginalTitle} {
			if k := NormalizeWorkTitleKey(cand); k != "" {
				if existing := movieByTitleKey[k]; existing == nil || (!embyMetaHasPrimaryPoster(existing) && embyMetaHasPrimaryPoster(it)) {
					movieByTitleKey[k] = it
				}
			}
		}
	}

	if lookupUID != "" && len(worksByRaw) > 0 {
		// 1) 一次性拉取存活的 Series 目录索引（通常仅数十~数百部，轻量高速）：
		//    彻底解决长篇番剧单集未进前 N 批次、或历史播放单集因洗版替旧导致旧 Episode ID 失效（404 / 误拿单集 16:9 横版截图）的问题。
		seriesQ := url.Values{
			"Recursive":        {"true"},
			"IncludeItemTypes": {"Series"},
			"Fields":           {"ProductionYear,CommunityRating,Genres,People,Studios,OriginalTitle,ImageTags,BackdropImageTags"},
			"Limit":            {"5000"},
		}
		var allSeriesRes struct {
			Items []embyRichItemMeta `json:"Items"`
		}
		if _, serr := c.doJSON(qCtx, http.MethodGet, "/Users/"+url.PathEscape(lookupUID)+"/Items", seriesQ, nil, &allSeriesRes); serr == nil {
			for i := range allSeriesRes.Items {
				it := allSeriesRes.Items[i]
				indexSeriesMeta(&it)
			}
		}

		// 2) 汇总高优待查 ItemId：票根、月度代表作、全部电影条目以及剧名未直接命中 Series 索引的条目优先，其余按观看时长补齐至 250 个
		priorityIDs := make([]string, 0, 250)
		seenQueryID := make(map[string]struct{}, 256)
		enqueueID := func(id string) {
			clean := strings.TrimSpace(id)
			if clean == "" || len(priorityIDs) >= 250 {
				return
			}
			if _, ok := rawToMeta[clean]; ok {
				return
			}
			if _, dup := seenQueryID[clean]; dup {
				return
			}
			if _, err := SanitizeItemID(clean); err != nil {
				return
			}
			seenQueryID[clean] = struct{}{}
			priorityIDs = append(priorityIDs, clean)
		}

		for _, tk := range []*pluginsdk.AnnualTicketMilestone{
			resp.Circadian.FirstWatchTicket,
			resp.Circadian.LastWatchTicket,
			resp.Circadian.LatestNightTicket,
		} {
			if tk != nil {
				enqueueID(tk.PosterURL)
			}
		}
		for i := range monthly {
			enqueueID(monthly[i].TopPosterURL)
		}

		rawList := make([]*workAgg, 0, len(worksByRaw))
		for _, w := range worksByRaw {
			rawList = append(rawList, w)
		}
		sort.Slice(rawList, func(i, j int) bool {
			return rawList[i].watchSeconds > rawList[j].watchSeconds
		})
		// 第一遍优先放入电影及剧名未直接命中 Series 索引的单集
		for _, w := range rawList {
			if w.mediaType == "movie" || seriesByTitleKey[NormalizeWorkTitleKey(w.title)] == nil {
				enqueueID(w.rawItemID)
			}
		}
		// 第二遍按时长补充其余单集（供提取视频流 4K/DoVi/Atmos 规格）
		for _, w := range rawList {
			enqueueID(w.rawItemID)
		}

		seriesIDsToFetch := make(map[string]struct{})
		for start := 0; start < len(priorityIDs); start += 50 {
			end := start + 50
			if end > len(priorityIDs) {
				end = len(priorityIDs)
			}
			qVals := url.Values{
				"Ids":    {strings.Join(priorityIDs[start:end], ",")},
				"Fields": {"SeriesId,SeriesName,ProductionYear,CommunityRating,Genres,People,Studios,OriginalTitle,ImageTags,BackdropImageTags,ParentBackdropItemId,ParentBackdropImageTags,MediaSources"},
			}
			var batchRes struct {
				Items []embyRichItemMeta `json:"Items"`
			}
			if _, berr := c.doJSON(qCtx, http.MethodGet, "/Users/"+url.PathEscape(lookupUID)+"/Items", qVals, nil, &batchRes); berr == nil {
				for i := range batchRes.Items {
					it := batchRes.Items[i]
					rawToMeta[it.ID] = &it
					if strings.EqualFold(it.Type, "Series") {
						indexSeriesMeta(&it)
					} else if strings.EqualFold(it.Type, "Movie") {
						indexMovieMeta(&it)
					} else if strings.EqualFold(it.Type, "Episode") && strings.TrimSpace(it.SeriesID) != "" {
						sid := strings.TrimSpace(it.SeriesID)
						if _, ok := rawToMeta[sid]; !ok {
							seriesIDsToFetch[sid] = struct{}{}
						}
					}
				}
			}
		}

		// 补拉尚未在索引中的父剧集 Series 元数据
		if len(seriesIDsToFetch) > 0 {
			sids := make([]string, 0, len(seriesIDsToFetch))
			for sid := range seriesIDsToFetch {
				if _, err := SanitizeItemID(sid); err == nil {
					sids = append(sids, sid)
				}
			}
			for start := 0; start < len(sids); start += 50 {
				end := start + 50
				if end > len(sids) {
					end = len(sids)
				}
				qVals := url.Values{
					"Ids":    {strings.Join(sids[start:end], ",")},
					"Fields": {"ProductionYear,CommunityRating,Genres,People,Studios,OriginalTitle,ImageTags,BackdropImageTags"},
				}
				var sRes struct {
					Items []embyRichItemMeta `json:"Items"`
				}
				if _, serr := c.doJSON(qCtx, http.MethodGet, "/Users/"+url.PathEscape(lookupUID)+"/Items", qVals, nil, &sRes); serr == nil {
					for i := range sRes.Items {
						it := sRes.Items[i]
						indexSeriesMeta(&it)
					}
				}
			}
		}

		// 若存在因洗版替旧导致旧 Movie ID 404 的电影，按名称搜索存活 Movie 条目补齐海报
		missingMovieCount := 0
		for _, w := range rawList {
			if w.mediaType == "movie" && rawToMeta[w.rawItemID] == nil && movieByTitleKey[NormalizeWorkTitleKey(w.title)] == nil && strings.TrimSpace(w.title) != "" {
				if missingMovieCount >= 12 {
					break
				}
				missingMovieCount++
				sq := url.Values{
					"Recursive":        {"true"},
					"IncludeItemTypes": {"Movie"},
					"SearchTerm":       {strings.TrimSpace(w.title)},
					"Fields":           {"ProductionYear,CommunityRating,Genres,People,Studios,OriginalTitle,ImageTags,BackdropImageTags,MediaSources"},
					"Limit":            {"5"},
				}
				var mRes struct {
					Items []embyRichItemMeta `json:"Items"`
				}
				if _, merr := c.doJSON(qCtx, http.MethodGet, "/Users/"+url.PathEscape(lookupUID)+"/Items", sq, nil, &mRes); merr == nil {
					for i := range mRes.Items {
						it := mRes.Items[i]
						indexMovieMeta(&it)
					}
				}
			}
		}
	}

	// 按作品级（Movie ID 或 Series ID / 剧名）归并统计；
	// 严格保证 2:3 竖版 PosterURL 只指向确认含 ImageTags.Primary 的 Series/Movie（严禁指向单集 Episode 的 16:9 截图或已失效 ID）。
	mergedWorks := make(map[string]*workAgg)
	rawIDToPosterRef := make(map[string]string)
	rawIDToBackdropRef := make(map[string]string)
	titleKeyToPosterRef := make(map[string]string)
	titleKeyToBackdropRef := make(map[string]string)
	genreCounts := make(map[string]int)
	genreSecs := make(map[string]int64)
	decadeCounts := make(map[string]int)
	decadeSecs := make(map[string]int64)
	actorCounts := make(map[string]int)
	actorSecs := make(map[string]int64)
	directorCounts := make(map[string]int)
	directorSecs := make(map[string]int64)
	studioCounts := make(map[string]int)
	tasteCreditedWork := make(map[string]bool)

	for _, rw := range worksByRaw {
		meta := rawToMeta[rw.rawItemID]
		titleKey := NormalizeWorkTitleKey(rw.title)
		canonKey := rw.mediaType + ":" + titleKey
		canonicalID := rw.rawItemID
		var (
			primaryPosterItemID string
			backdropItemID      string
			seriesMeta          *embyRichItemMeta
		)

		isTV := rw.mediaType == "tv" || (meta != nil && (strings.EqualFold(meta.Type, "Episode") || strings.EqualFold(meta.Type, "Series")))
		if isTV {
			rw.mediaType = "tv"
			if meta != nil && strings.EqualFold(meta.Type, "Series") {
				seriesMeta = meta
			} else if meta != nil && strings.TrimSpace(meta.SeriesID) != "" {
				seriesMeta = rawToMeta[strings.TrimSpace(meta.SeriesID)]
				if seriesMeta == nil && meta.SeriesName != "" {
					seriesMeta = seriesByTitleKey[NormalizeWorkTitleKey(meta.SeriesName)]
				}
			}
			if seriesMeta == nil && titleKey != "" {
				seriesMeta = seriesByTitleKey[titleKey]
			}
			if seriesMeta == nil {
				if baseKey := NormalizeWorkBaseTitleKey(rw.title); baseKey != "" {
					seriesMeta = seriesByTitleKey[baseKey]
				}
			}
			if seriesMeta != nil {
				canonicalID = seriesMeta.ID
				canonKey = "tv:id:" + seriesMeta.ID
				if seriesMeta.Name != "" {
					rw.title = seriesMeta.Name
				}
				if embyMetaHasPrimaryPoster(seriesMeta) {
					primaryPosterItemID = seriesMeta.ID
				}
				backdropItemID = embyMetaBackdropItemID(seriesMeta)
			} else if meta != nil && strings.TrimSpace(meta.SeriesID) != "" {
				// 父剧集 SeriesID 未在存活库返回：仅用作集数归并键，不盲签 Primary 以免 404 阻断本地 TMDB 回补
				sid := strings.TrimSpace(meta.SeriesID)
				canonicalID = sid
				canonKey = "tv:id:" + sid
				if meta.SeriesName != "" {
					rw.title = meta.SeriesName
				}
			}
			if backdropItemID == "" && meta != nil {
				backdropItemID = embyMetaBackdropItemID(meta)
			}
		} else {
			movieMeta := meta
			if movieMeta == nil && titleKey != "" {
				movieMeta = movieByTitleKey[titleKey]
			}
			if movieMeta != nil {
				canonicalID = movieMeta.ID
				canonKey = "movie:id:" + movieMeta.ID
				if movieMeta.Name != "" {
					rw.title = movieMeta.Name
				}
				if embyMetaHasPrimaryPoster(movieMeta) {
					primaryPosterItemID = movieMeta.ID
				}
				backdropItemID = embyMetaBackdropItemID(movieMeta)
				meta = movieMeta
			}
		}

		var pRef, bRef string
		if primaryPosterItemID != "" {
			pRef = buildVerifiedArtworkRef(c.cfg.Name, primaryPosterItemID, "Primary")
		}
		if backdropItemID != "" {
			bRef = buildVerifiedArtworkRef(c.cfg.Name, backdropItemID, "Backdrop")
		}
		if pRef != "" {
			rawIDToPosterRef[rw.rawItemID] = pRef
			if nk := NormalizeWorkTitleKey(rw.title); nk != "" {
				titleKeyToPosterRef[nk] = pRef
			}
			if titleKey != "" {
				titleKeyToPosterRef[titleKey] = pRef
			}
		}
		if bRef != "" {
			rawIDToBackdropRef[rw.rawItemID] = bRef
			if nk := NormalizeWorkTitleKey(rw.title); nk != "" {
				titleKeyToBackdropRef[nk] = bRef
			}
			if titleKey != "" {
				titleKeyToBackdropRef[titleKey] = bRef
			}
		}

		mw, exists := mergedWorks[canonKey]
		if !exists {
			mw = &workAgg{
				rawItemID:     canonicalID,
				canonicalID:   canonicalID,
				mediaType:     rw.mediaType,
				title:         rw.title,
				originalTitle: rw.originalTitle,
				year:          rw.year,
				rating:        rw.rating,
				genres:        rw.genres,
				specs:         rw.specs,
				posterID:      pRef,
				backdropID:    bRef,
				episodesSeen:  make(map[string]struct{}),
			}
			mergedWorks[canonKey] = mw
		} else {
			if mw.posterID == "" && pRef != "" {
				mw.posterID = pRef
			}
			if mw.backdropID == "" && bRef != "" {
				mw.backdropID = bRef
			}
		}
		mw.watchSeconds += rw.watchSeconds
		mw.sessions += rw.sessions
		mw.directCount += rw.directCount
		for ep := range rw.episodesSeen {
			mw.episodesSeen[ep] = struct{}{}
		}
		if len(mw.specs) == 0 && meta != nil {
			mw.specs = extractEmbySpecs(meta)
		}

		// 提取审美元数据（流派、年代、影人、厂牌）
		tasteSrc := meta
		if seriesMeta != nil {
			tasteSrc = seriesMeta
		}
		if tasteSrc != nil {
			if mw.originalTitle == "" && tasteSrc.OriginalTitle != "" {
				mw.originalTitle = tasteSrc.OriginalTitle
			}
			if mw.year == 0 && tasteSrc.ProductionYear > 0 {
				mw.year = tasteSrc.ProductionYear
			}
			if mw.rating == 0 && tasteSrc.CommunityRating > 0 {
				mw.rating = math.Round(tasteSrc.CommunityRating*10) / 10
			}
			if len(mw.genres) == 0 && len(tasteSrc.Genres) > 0 {
				mw.genres = tasteSrc.Genres
			}
			if !tasteCreditedWork[canonKey] {
				tasteCreditedWork[canonKey] = true
				for _, g := range tasteSrc.Genres {
					genreCounts[g]++
					genreSecs[g] += rw.watchSeconds
				}
				if yr := tasteSrc.ProductionYear; yr >= 1900 && yr <= 2100 {
					if dec := decadeBucket(yr); dec != "" {
						decadeCounts[dec]++
						decadeSecs[dec] += rw.watchSeconds
					}
					if resp.Taste.OldestYear == 0 || yr < resp.Taste.OldestYear {
						resp.Taste.OldestYear = yr
						resp.Taste.OldestTitle = mw.title
					}
					if yr > resp.Taste.NewestYear {
						resp.Taste.NewestYear = yr
						resp.Taste.NewestTitle = mw.title
					}
				}
				for _, st := range tasteSrc.Studios {
					if st.Name != "" {
						studioCounts[st.Name]++
					}
				}
				actorAdded := 0
				for _, p := range tasteSrc.People {
					switch strings.ToLower(p.Type) {
					case "actor":
						if actorAdded < 6 && p.Name != "" {
							actorCounts[p.Name]++
							actorSecs[p.Name] += rw.watchSeconds
							actorAdded++
						}
					case "director":
						if p.Name != "" {
							directorCounts[p.Name]++
							directorSecs[p.Name] += rw.watchSeconds
						}
					}
				}
			}
		} else if tasteCreditedWork[canonKey] && tasteSrc != nil {
			for _, g := range tasteSrc.Genres {
				genreSecs[g] += rw.watchSeconds
			}
		}
	}

	// 替换票根与月度封面的 rawItemID 为已核实的剧集/电影 2:3 竖版海报引用（绝不回退单集 Episode 的 16:9 截图或已失效 ID）
	resolvePoster := func(rawID, title string) string {
		if ref := rawIDToPosterRef[rawID]; ref != "" {
			return ref
		}
		if nk := NormalizeWorkTitleKey(title); nk != "" {
			if ref := titleKeyToPosterRef[nk]; ref != "" {
				return ref
			}
		}
		if bk := NormalizeWorkBaseTitleKey(title); bk != "" {
			if ref := titleKeyToPosterRef[bk]; ref != "" {
				return ref
			}
		}
		return ""
	}
	resolveBackdrop := func(rawID, title string) string {
		if ref := rawIDToBackdropRef[rawID]; ref != "" {
			return ref
		}
		if nk := NormalizeWorkTitleKey(title); nk != "" {
			if ref := titleKeyToBackdropRef[nk]; ref != "" {
				return ref
			}
		}
		if bk := NormalizeWorkBaseTitleKey(title); bk != "" {
			if ref := titleKeyToBackdropRef[bk]; ref != "" {
				return ref
			}
		}
		return ""
	}
	for i := range monthly {
		if monthly[i].TopPosterURL != "" || monthly[i].TopTitle != "" {
			monthly[i].TopPosterURL = resolvePoster(monthly[i].TopPosterURL, monthly[i].TopTitle)
		}
	}
	for _, tk := range []*pluginsdk.AnnualTicketMilestone{
		resp.Circadian.FirstWatchTicket,
		resp.Circadian.LastWatchTicket,
		resp.Circadian.LatestNightTicket,
	} {
		if tk != nil {
			rawID := tk.PosterURL
			tk.PosterURL = resolvePoster(rawID, tk.Title)
			tk.BackdropURL = resolveBackdrop(rawID, tk.Title)
		}
	}

	// 统计唯一电影/剧集与黄金时段
	allMerged := make([]*workAgg, 0, len(mergedWorks))
	for _, mw := range mergedWorks {
		if mw.mediaType == "movie" {
			resp.WatchOverview.UniqueMovies++
		} else {
			resp.WatchOverview.UniqueSeries++
		}
		allMerged = append(allMerged, mw)
	}
	sort.Slice(allMerged, func(i, j int) bool {
		if allMerged[i].watchSeconds != allMerged[j].watchSeconds {
			return allMerged[i].watchSeconds > allMerged[j].watchSeconds
		}
		return allMerged[i].sessions > allMerged[j].sessions
	})

	toPosterItem := func(mw *workAgg) pluginsdk.AnnualMediaPosterItem {
		yr := ""
		if mw.year > 0 {
			yr = strconv.Itoa(mw.year)
		}
		dpPct := 100.0
		if mw.sessions > 0 {
			dpPct = math.Round(float64(mw.directCount)*1000.0/float64(mw.sessions)) / 10.0
		}
		return pluginsdk.AnnualMediaPosterItem{
			ItemID:        mw.canonicalID,
			MediaType:     mw.mediaType,
			Title:         mw.title,
			OriginalTitle: mw.originalTitle,
			Year:          yr,
			Rating:        mw.rating,
			Genres:        mw.genres,
			PosterURL:     mw.posterID,
			BackdropURL:   mw.backdropID,
			WatchSeconds:  mw.watchSeconds,
			PlayCount:     mw.sessions,
			EpisodeCount:  len(mw.episodesSeen),
			DirectPlayPct: dpPct,
			Specs:         mw.specs,
		}
	}

	for _, mw := range allMerged {
		it := toPosterItem(mw)
		if len(resp.TopWorks) < 12 {
			resp.TopWorks = append(resp.TopWorks, it)
		}
		if mw.mediaType == "movie" && len(resp.TopMovies) < 8 {
			resp.TopMovies = append(resp.TopMovies, it)
		} else if mw.mediaType == "tv" && len(resp.TopSeries) < 8 {
			resp.TopSeries = append(resp.TopSeries, it)
		}
	}

	resp.WatchOverview.ActiveDays = len(daySet)
	resp.WatchOverview.MaxStreakDays = computeStreakFromDaySet(daySet)
	resp.WatchOverview.Monthly = monthly

	var bestHr int
	var bestHrSec int64
	for h := 0; h < 24; h++ {
		if resp.Circadian.HourlySeconds[h] > bestHrSec {
			bestHrSec = resp.Circadian.HourlySeconds[h]
			bestHr = h
		}
	}
	resp.Circadian.PrimeHour = bestHr

	totalTech := resp.PlaybackTech.DirectPlayCount + resp.PlaybackTech.DirectStreamCount + resp.PlaybackTech.TranscodeCount
	if totalTech > 0 {
		resp.PlaybackTech.DirectRatePct = math.Round(float64(resp.PlaybackTech.DirectPlayCount+resp.PlaybackTech.DirectStreamCount)*1000.0/float64(totalTech)) / 10.0
	}
	resp.PlaybackTech.TopClients = rankNamedCounts(clientCounts, clientSecs, resp.WatchOverview.TotalSessions, 6)
	resp.PlaybackTech.TopDevices = rankNamedCounts(deviceCounts, deviceSecs, resp.WatchOverview.TotalSessions, 6)

	totalTasteWorks := len(tasteCreditedWork)
	resp.Taste.TopGenres = rankNamedCounts(genreCounts, genreSecs, totalTasteWorks, 8)
	resp.Taste.Decades = rankNamedCounts(decadeCounts, decadeSecs, totalTasteWorks, 8)
	resp.Taste.TopStudios = rankNamedCounts(studioCounts, nil, totalTasteWorks, 6)
	resp.Taste.TopActors = rankNamedCounts(actorCounts, actorSecs, totalTasteWorks, 6)
	resp.Taste.TopDirectors = rankNamedCounts(directorCounts, directorSecs, totalTasteWorks, 6)
	if resp.Taste.OldestYear > 0 && resp.Taste.NewestYear >= resp.Taste.OldestYear {
		resp.Taste.SpanYears = resp.Taste.NewestYear - resp.Taste.OldestYear
	}

	if targetUID == "" && len(userAccMap) > 0 {
		lb := make([]pluginsdk.AnnualUserRankItem, 0, len(userAccMap))
		for uid, ua := range userAccMap {
			uname := uid
			for idKey, nVal := range userNameByID {
				if strings.EqualFold(strings.ReplaceAll(idKey, "-", ""), strings.ReplaceAll(uid, "-", "")) {
					uname = nVal
					break
				}
			}
			pct := 0.0
			if resp.WatchOverview.TotalWatchSeconds > 0 {
				pct = math.Round(float64(ua.sec)*1000.0/float64(resp.WatchOverview.TotalWatchSeconds)) / 10.0
			}
			lb = append(lb, pluginsdk.AnnualUserRankItem{
				UserID:       uid,
				UserName:     uname,
				WatchSeconds: ua.sec,
				Sessions:     ua.sessions,
				ActiveDays:   len(ua.days),
				TopTitle:     ua.topTitle,
				SharePct:     pct,
			})
		}
		sort.Slice(lb, func(i, j int) bool {
			return lb[i].WatchSeconds > lb[j].WatchSeconds
		})
		if len(lb) > 12 {
			lb = lb[:12]
		}
		resp.UserLeaderboard = lb
	}

	years := make([]int, 0, len(yearsSet))
	for yr := range yearsSet {
		years = append(years, yr)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(years)))
	resp.AvailableYears = years
	return resp, nil
}

// ==================== 2. Plex 年度播放与 12 分区母带策展采集器 ====================

type plexSectionRichItem struct {
	RatingKey      string  `json:"ratingKey"`
	Type           string  `json:"type"` // movie | show
	Title          string  `json:"title"`
	OriginalTitle  string  `json:"originalTitle"`
	Year           int     `json:"year"`
	AudienceRating float64 `json:"audienceRating"`
	Rating         float64 `json:"rating"`
	Duration       int64   `json:"duration"` // 毫秒
	AddedAt        int64   `json:"addedAt"`
	LastViewedAt   int64   `json:"lastViewedAt"`
	ViewCount      int     `json:"viewCount"`
	LeafCount      int     `json:"leafCount"`
	ViewedLeafCnt  int     `json:"viewedLeafCount"`
	Studio         string  `json:"studio"`
	Thumb          string  `json:"thumb"`
	Art            string  `json:"art"`
	Genre          []struct {
		Tag string `json:"tag"`
	} `json:"Genre"`
	Country []struct {
		Tag string `json:"tag"`
	} `json:"Country"`
	Director []struct {
		Tag string `json:"tag"`
	} `json:"Director"`
	Role []struct {
		Tag string `json:"tag"`
	} `json:"Role"`
	Media []struct {
		VideoResolution string `json:"videoResolution"`
		VideoCodec      string `json:"videoCodec"`
		AudioCodec      string `json:"audioCodec"`
		AudioChannels   int    `json:"audioChannels"`
		Bitrate         int64  `json:"bitrate"` // kbps
		Container       string `json:"container"`
	} `json:"Media"`
}

// ListAccounts 读取 Plex /accounts 脱敏账户清单（过滤无名称占位槽位）。
func (c *PlexClient) ListAccounts(ctx context.Context) ([]pluginsdk.AnnualServerUser, error) {
	var resp struct {
		MediaContainer struct {
			Account []struct {
				ID   int    `json:"id"`
				Name string `json:"name"`
			} `json:"Account"`
		} `json:"MediaContainer"`
	}
	if err := c.doRequest(ctx, http.MethodGet, "/accounts", &resp); err != nil {
		return nil, err
	}
	var out []pluginsdk.AnnualServerUser
	for _, a := range resp.MediaContainer.Account {
		name := strings.TrimSpace(a.Name)
		if name == "" || a.ID <= 0 {
			continue
		}
		out = append(out, pluginsdk.AnnualServerUser{
			ID:      strconv.Itoa(a.ID),
			Name:    name,
			IsAdmin: a.ID == 1,
		})
	}
	return out, nil
}

// CollectAnnualStats 采集单个 Plex 实例的年度播放历史与全分区视听母带策展报告。
func (c *PlexClient) CollectAnnualStats(ctx context.Context, q pluginsdk.PlexAnnualStatsQuery) (*pluginsdk.PlexAnnualStatsResponse, error) {
	if c == nil {
		return &pluginsdk.PlexAnnualStatsResponse{Configured: false}, nil
	}
	qCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	_, _, startUnix, endUnix := normalizeQueryWindow(q.StartDate, q.EndDate)
	resp := &pluginsdk.PlexAnnualStatsResponse{
		Configured:     true,
		ServerName:     c.cfg.Name,
		AvailableYears: []int{time.Now().Year()},
	}
	resp.WatchOverview.DailySessions = make(map[string]int)

	monthlyAdded := make([]pluginsdk.AnnualMonthlyPoint, 12)
	monthlyWatch := make([]pluginsdk.AnnualMonthlyPoint, 12)
	for i := 0; i < 12; i++ {
		mLabel := fmt.Sprintf("%02d", i+1)
		monthlyAdded[i] = pluginsdk.AnnualMonthlyPoint{Month: mLabel}
		monthlyWatch[i] = pluginsdk.AnnualMonthlyPoint{Month: mLabel}
	}

	yearsSet := map[int]struct{}{time.Now().Year(): {}}

	// 1. 解析 Plex 账户与设备映射
	accounts, _ := c.ListAccounts(qCtx)
	accNameByID := make(map[int]string, len(accounts))
	for _, a := range accounts {
		idNum, _ := strconv.Atoi(a.ID)
		accNameByID[idNum] = a.Name
	}

	var targetAccID int
	accountUnmatched := false
	if rawAcc := strings.TrimSpace(q.AccountID); rawAcc != "" {
		if idNum, err := strconv.Atoi(rawAcc); err == nil && idNum > 0 {
			targetAccID = idNum
			resp.TargetAccountID = rawAcc
			resp.TargetUserName = accNameByID[idNum]
		}
	} else if uname := strings.TrimSpace(q.Username); uname != "" {
		for _, a := range accounts {
			if strings.EqualFold(strings.TrimSpace(a.Name), uname) {
				targetAccID, _ = strconv.Atoi(a.ID)
				resp.TargetAccountID = a.ID
				resp.TargetUserName = a.Name
				break
			}
		}
		if targetAccID == 0 {
			accountUnmatched = true
			resp.TargetUserName = uname
		}
	}

	type devInfo struct {
		name     string
		platform string
	}
	devMap := make(map[int]devInfo)
	var devResp struct {
		MediaContainer struct {
			Device []struct {
				ID       int    `json:"id"`
				Name     string `json:"name"`
				Platform string `json:"platform"`
			} `json:"Device"`
		} `json:"MediaContainer"`
	}
	if err := c.doRequest(qCtx, http.MethodGet, "/devices", &devResp); err == nil {
		for _, d := range devResp.MediaContainer.Device {
			devMap[d.ID] = devInfo{name: strings.TrimSpace(d.Name), platform: strings.TrimSpace(d.Platform)}
		}
	}

	// 2. 遍历全部影视分区采集馆藏、编解码规格矩阵、品味版图与高口碑殿堂榜
	secs, err := c.FetchSections(qCtx)
	if err != nil {
		return nil, err
	}

	itemByKey := make(map[string]*plexSectionRichItem)
	itemByTitleKey := make(map[string]*plexSectionRichItem)
	itemSectionByKey := make(map[string]string)

	resCounts := make(map[string]int)
	vCodecCounts := make(map[string]int)
	aCodecCounts := make(map[string]int)
	genreCounts := make(map[string]int)
	countryCounts := make(map[string]int)
	studioCounts := make(map[string]int)
	decadeCounts := make(map[string]int)
	actorCounts := make(map[string]int)
	directorCounts := make(map[string]int)
	secBreakdown := make([]pluginsdk.AnnualNamedCount, 0, len(secs))

	var (
		totalMediaItems  int
		fourKItems       int
		hevcAv1Items     int
		losslessAudItems int
		bitrateSumKbps   int64
		bitrateCnt       int
		peakBitrateKbps  int64
		peakBitrateTitle string
		totalDurationMS  int64
	)
	monthAddedTopRating := make([]float64, 12)

	var allItems []*plexSectionRichItem
	for _, sec := range secs {
		sType := strings.ToLower(strings.TrimSpace(sec.Type))
		if sType != "movie" && sType != "show" {
			continue
		}
		resp.LibrarySummary.SectionCount++

		var secResp struct {
			MediaContainer struct {
				Metadata []plexSectionRichItem `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		endpoint := fmt.Sprintf("/library/sections/%s/all?X-Plex-Container-Start=0&X-Plex-Container-Size=5000", url.PathEscape(sec.Key))
		if err := c.doRequest(qCtx, http.MethodGet, endpoint, &secResp); err != nil {
			continue
		}
		secCount := len(secResp.MediaContainer.Metadata)
		secBreakdown = append(secBreakdown, pluginsdk.AnnualNamedCount{
			Name:  sec.Title,
			Count: secCount,
		})

		for i := range secResp.MediaContainer.Metadata {
			it := secResp.MediaContainer.Metadata[i]
			rk := PlexRatingKey(it.RatingKey)
			if rk == "" {
				continue
			}
			it.RatingKey = rk
			itemCopy := it
			itemByKey[rk] = &itemCopy
			itemSectionByKey[rk] = sec.Title
			allItems = append(allItems, &itemCopy)
			for _, cand := range []string{it.Title, it.OriginalTitle} {
				if tk := NormalizeWorkTitleKey(cand); tk != "" {
					if cur := itemByTitleKey[tk]; cur == nil || (cur.Thumb == "" && it.Thumb != "") {
						itemByTitleKey[tk] = &itemCopy
					}
				}
				if bk := NormalizeWorkBaseTitleKey(cand); bk != "" {
					if cur := itemByTitleKey[bk]; cur == nil {
						itemByTitleKey[bk] = &itemCopy
					}
				}
			}

			if sType == "movie" {
				resp.LibrarySummary.MovieTotal++
				if it.Duration > 0 {
					totalDurationMS += it.Duration
				}
			} else {
				resp.LibrarySummary.SeriesTotal++
				if it.LeafCount > 0 {
					resp.LibrarySummary.EpisodeTotal += it.LeafCount
					if it.Duration > 0 {
						totalDurationMS += it.Duration * int64(it.LeafCount)
					}
				}
			}

			if it.AddedAt > 0 {
				at := time.Unix(it.AddedAt, 0).In(time.Local)
				yearsSet[at.Year()] = struct{}{}
				if it.AddedAt >= startUnix && it.AddedAt <= endUnix {
					resp.LibrarySummary.AddedInPeriod++
					mIdx := int(at.Month()) - 1
					monthlyAdded[mIdx].Count++
					rt := it.AudienceRating
					if rt <= 0 {
						rt = it.Rating
					}
					if rt >= monthAddedTopRating[mIdx] && it.Thumb != "" {
						monthAddedTopRating[mIdx] = rt
						monthlyAdded[mIdx].TopTitle = it.Title
						monthlyAdded[mIdx].TopPosterURL = buildVerifiedArtworkRef(c.cfg.Name, rk, "Primary")
					}
				}
			}

			for _, g := range it.Genre {
				if g.Tag != "" {
					genreCounts[g.Tag]++
				}
			}
			for _, ct := range it.Country {
				if ct.Tag != "" {
					countryCounts[ct.Tag]++
				}
			}
			if strings.TrimSpace(it.Studio) != "" {
				studioCounts[strings.TrimSpace(it.Studio)]++
			}
			if it.Year >= 1900 && it.Year <= 2100 {
				if dec := decadeBucket(it.Year); dec != "" {
					decadeCounts[dec]++
				}
				if resp.Taste.OldestYear == 0 || it.Year < resp.Taste.OldestYear {
					resp.Taste.OldestYear = it.Year
					resp.Taste.OldestTitle = it.Title
				}
				if it.Year > resp.Taste.NewestYear {
					resp.Taste.NewestYear = it.Year
					resp.Taste.NewestTitle = it.Title
				}
			}
			for idx, d := range it.Director {
				if idx < 3 && d.Tag != "" {
					directorCounts[d.Tag]++
				}
			}
			for idx, r := range it.Role {
				if idx < 5 && r.Tag != "" {
					actorCounts[r.Tag]++
				}
			}

			if len(it.Media) > 0 {
				m0 := it.Media[0]
				totalMediaItems++
				vr := strings.ToLower(strings.TrimSpace(m0.VideoResolution))
				switch vr {
				case "4k", "2160", "2160p":
					resCounts["4K Ultra HD"]++
					fourKItems++
				case "1080", "1080p":
					resCounts["1080p FHD"]++
				case "720", "720p":
					resCounts["720p HD"]++
				default:
					if vr != "" {
						resCounts[strings.ToUpper(vr)]++
					} else {
						resCounts["Other"]++
					}
				}

				vc := strings.ToUpper(strings.TrimSpace(m0.VideoCodec))
				if vc == "HEVC" || vc == "H265" {
					vc = "HEVC"
					hevcAv1Items++
				} else if vc == "AV1" {
					hevcAv1Items++
				} else if vc == "H264" || vc == "AVC" {
					vc = "H.264"
				}
				if vc != "" {
					vCodecCounts[vc]++
				}

				ac := strings.ToUpper(strings.TrimSpace(m0.AudioCodec))
				switch ac {
				case "TRUEHD":
					ac = "TrueHD"
					losslessAudItems++
				case "DCA", "DTS", "DTS-HD":
					ac = "DTS / DTS-HD"
					losslessAudItems++
				case "FLAC", "ALAC", "PCM":
					losslessAudItems++
				case "EAC3":
					ac = "Dolby DDP (E-AC3)"
				case "AC3":
					ac = "Dolby AC3"
				}
				if ac != "" {
					aCodecCounts[ac]++
				}

				if m0.Bitrate > 0 {
					bitrateSumKbps += m0.Bitrate
					bitrateCnt++
					if m0.Bitrate > peakBitrateKbps {
						peakBitrateKbps = m0.Bitrate
						peakBitrateTitle = it.Title
					}
				}
			}
		}
	}

	sort.Slice(secBreakdown, func(i, j int) bool {
		return secBreakdown[i].Count > secBreakdown[j].Count
	})
	totalWorks := resp.LibrarySummary.MovieTotal + resp.LibrarySummary.SeriesTotal
	for i := range secBreakdown {
		if totalWorks > 0 {
			secBreakdown[i].SharePct = math.Round(float64(secBreakdown[i].Count)*1000.0/float64(totalWorks)) / 10.0
		}
	}
	resp.LibrarySummary.SectionBreakdown = secBreakdown
	resp.LibrarySummary.MonthlyAdded = monthlyAdded
	if totalDurationMS > 0 {
		resp.LibrarySummary.TotalDurationHours = math.Round((float64(totalDurationMS)/3_600_000.0)*10) / 10
	}

	if totalMediaItems > 0 {
		resp.CodecMatrix.FourKPct = math.Round(float64(fourKItems)*1000.0/float64(totalMediaItems)) / 10.0
		resp.CodecMatrix.HEVCOrAV1Pct = math.Round(float64(hevcAv1Items)*1000.0/float64(totalMediaItems)) / 10.0
		resp.CodecMatrix.LosslessAudioPct = math.Round(float64(losslessAudItems)*1000.0/float64(totalMediaItems)) / 10.0
	}
	if bitrateCnt > 0 {
		resp.CodecMatrix.AvgBitrateMbps = math.Round((float64(bitrateSumKbps)/float64(bitrateCnt)/1000.0)*10) / 10
		resp.CodecMatrix.PeakBitrateMbps = math.Round((float64(peakBitrateKbps)/1000.0)*10) / 10
		resp.CodecMatrix.PeakBitrateTitle = peakBitrateTitle
	}
	resp.CodecMatrix.Resolutions = rankNamedCounts(resCounts, nil, totalMediaItems, 6)
	resp.CodecMatrix.VideoCodecs = rankNamedCounts(vCodecCounts, nil, totalMediaItems, 6)
	resp.CodecMatrix.AudioCodecs = rankNamedCounts(aCodecCounts, nil, totalMediaItems, 6)

	buildPlexSpecs := func(it *plexSectionRichItem) []string {
		if it == nil || len(it.Media) == 0 {
			return nil
		}
		m0 := it.Media[0]
		var out []string
		vr := strings.ToLower(m0.VideoResolution)
		if vr == "4k" || vr == "2160" {
			out = append(out, "4K UHD")
		} else if vr == "1080" {
			out = append(out, "1080p")
		}
		if vc := strings.ToUpper(m0.VideoCodec); vc != "" {
			out = append(out, vc)
		}
		if ac := strings.ToUpper(m0.AudioCodec); ac != "" {
			out = append(out, ac)
		}
		if m0.Bitrate >= 1000 {
			out = append(out, fmt.Sprintf("%.1f Mbps", float64(m0.Bitrate)/1000.0))
		}
		if len(out) > 3 {
			out = out[:3]
		}
		return out
	}

	toPlexPosterItem := func(it *plexSectionRichItem, watchSec int64, playCnt, epCnt int) pluginsdk.AnnualMediaPosterItem {
		rt := it.AudienceRating
		if rt <= 0 {
			rt = it.Rating
		}
		rt = math.Round(rt*10) / 10
		mType := "movie"
		if strings.EqualFold(it.Type, "show") {
			mType = "tv"
		}
		yr := ""
		if it.Year > 0 {
			yr = strconv.Itoa(it.Year)
		}
		var genres []string
		for idx, g := range it.Genre {
			if idx < 3 && g.Tag != "" {
				genres = append(genres, g.Tag)
			}
		}
		var br float64
		if len(it.Media) > 0 && it.Media[0].Bitrate > 0 {
			br = math.Round(float64(it.Media[0].Bitrate)/100.0) / 10.0
		}
		addedStr := ""
		if it.AddedAt > 0 {
			addedStr = time.Unix(it.AddedAt, 0).In(time.Local).Format("2006-01-02")
		}
		var pRef, bRef string
		if strings.TrimSpace(it.Thumb) != "" {
			pRef = buildVerifiedArtworkRef(c.cfg.Name, it.RatingKey, "Primary")
		}
		if strings.TrimSpace(it.Art) != "" {
			bRef = buildVerifiedArtworkRef(c.cfg.Name, it.RatingKey, "Backdrop")
		}
		return pluginsdk.AnnualMediaPosterItem{
			ItemID:        it.RatingKey,
			MediaType:     mType,
			Title:         it.Title,
			OriginalTitle: it.OriginalTitle,
			Year:          yr,
			Rating:        rt,
			Genres:        genres,
			PosterURL:     pRef,
			BackdropURL:   bRef,
			WatchSeconds:  watchSec,
			PlayCount:     playCnt,
			EpisodeCount:  epCnt,
			BitrateMbps:   br,
			LibraryName:   itemSectionByKey[it.RatingKey],
			AddedDate:     addedStr,
			Specs:         buildPlexSpecs(it),
		}
	}

	// 高口碑馆藏殿堂榜（优先带封面且评分最高的馆藏作品）
	curatedPool := make([]*plexSectionRichItem, len(allItems))
	copy(curatedPool, allItems)
	sort.Slice(curatedPool, func(i, j int) bool {
		iHasThumb := curatedPool[i].Thumb != ""
		jHasThumb := curatedPool[j].Thumb != ""
		if iHasThumb != jHasThumb {
			return iHasThumb
		}
		ri := curatedPool[i].AudienceRating
		if ri <= 0 {
			ri = curatedPool[i].Rating
		}
		rj := curatedPool[j].AudienceRating
		if rj <= 0 {
			rj = curatedPool[j].Rating
		}
		if ri != rj {
			return ri > rj
		}
		return curatedPool[i].AddedAt > curatedPool[j].AddedAt
	})
	maxCurated := 12
	if len(curatedPool) < maxCurated {
		maxCurated = len(curatedPool)
	}
	for i := 0; i < maxCurated; i++ {
		it := curatedPool[i]
		durSec := it.Duration / 1000
		resp.TopCurated = append(resp.TopCurated, toPlexPosterItem(it, durSec, it.ViewCount, it.LeafCount))
	}

	// 3. 采集 Plex 播放历史（/status/sessions/history/all + 条目级 lastViewedAt 回退补全）
	if !accountUnmatched {
		type plexHistEntry struct {
			HistoryKey           string `json:"historyKey"`
			RatingKey            string `json:"ratingKey"`
			ParentRatingKey      string `json:"parentRatingKey"`
			GrandparentRatingKey string `json:"grandparentRatingKey"`
			Title                string `json:"title"`
			GrandparentTitle     string `json:"grandparentTitle"`
			Type                 string `json:"type"`
			ViewedAt             int64  `json:"viewedAt"`
			AccountID            int    `json:"accountID"`
			DeviceID             int    `json:"deviceID"`
		}

		type watchedAcc struct {
			key      string
			mType    string
			title    string
			sessions int
			seconds  int64
			episodes map[string]struct{}
		}
		watchedMap := make(map[string]*watchedAcc)
		daySet := make(map[string]struct{})
		devCounts := make(map[string]int)
		platCounts := make(map[string]int)
		accSessions := make(map[int]int)
		accSeconds := make(map[int]int64)
		accDays := make(map[int]map[string]struct{})
		accTopTitle := make(map[int]string)
		accTopCnt := make(map[int]int)
		accWorkCnt := make(map[int]map[string]int)

		var histList []plexHistEntry
		for start := 0; start < 5000; start += 200 {
			var hResp struct {
				MediaContainer struct {
					Metadata []plexHistEntry `json:"Metadata"`
				} `json:"MediaContainer"`
			}
			ep := fmt.Sprintf("/status/sessions/history/all?sort=viewedAt:desc&X-Plex-Container-Start=%d&X-Plex-Container-Size=200", start)
			if targetAccID > 0 {
				ep += fmt.Sprintf("&accountID=%d", targetAccID)
			}
			if herr := c.doRequest(qCtx, http.MethodGet, ep, &hResp); herr != nil || len(hResp.MediaContainer.Metadata) == 0 {
				break
			}
			stopPaging := false
			for _, h := range hResp.MediaContainer.Metadata {
				if h.ViewedAt > 0 {
					yearsSet[time.Unix(h.ViewedAt, 0).In(time.Local).Year()] = struct{}{}
				}
				if h.ViewedAt < startUnix {
					stopPaging = true
					continue
				}
				if h.ViewedAt > endUnix {
					continue
				}
				if targetAccID > 0 && h.AccountID != targetAccID {
					continue
				}
				histList = append(histList, h)
			}
			if stopPaging || len(hResp.MediaContainer.Metadata) < 200 {
				break
			}
		}

		// 按时间正序处理历史会话以便准确生成初遇与收官票根
		sort.Slice(histList, func(i, j int) bool {
			return histList[i].ViewedAt < histList[j].ViewedAt
		})

		var nightCnt int
		latestNightScore := -1
		monthWatchTopCnt := make([]int, 12)
		monthWatchWorkCnt := make([]map[string]int, 12)
		for i := 0; i < 12; i++ {
			monthWatchWorkCnt[i] = make(map[string]int)
		}

		resolvePlexRich := func(canonKey, title string) *plexSectionRichItem {
			if rich := itemByKey[canonKey]; rich != nil {
				return rich
			}
			if tk := NormalizeWorkTitleKey(title); tk != "" {
				if rich := itemByTitleKey[tk]; rich != nil {
					return rich
				}
			}
			if bk := NormalizeWorkBaseTitleKey(title); bk != "" {
				if rich := itemByTitleKey[bk]; rich != nil {
					return rich
				}
			}
			return nil
		}
		resolvePlexArtwork := func(canonKey, title string) (pRef, bRef string) {
			rich := resolvePlexRich(canonKey, title)
			if rich == nil {
				return "", ""
			}
			if strings.TrimSpace(rich.Thumb) != "" {
				pRef = buildVerifiedArtworkRef(c.cfg.Name, rich.RatingKey, "Primary")
			}
			if strings.TrimSpace(rich.Art) != "" {
				bRef = buildVerifiedArtworkRef(c.cfg.Name, rich.RatingKey, "Backdrop")
			}
			return pRef, bRef
		}

		for _, h := range histList {
			ht := strings.ToLower(strings.TrimSpace(h.Type))
			if ht != "movie" && ht != "episode" && ht != "show" {
				continue
			}
			canonKey := PlexRatingKey(h.RatingKey)
			mType := "movie"
			displayTitle := strings.TrimSpace(h.Title)
			if ht == "episode" {
				mType = "tv"
				resp.WatchOverview.WatchedEpisodes++
				if gk := PlexRatingKey(h.GrandparentRatingKey); gk != "" {
					canonKey = gk
				}
				if strings.TrimSpace(h.GrandparentTitle) != "" {
					displayTitle = strings.TrimSpace(h.GrandparentTitle)
				}
			} else if ht == "show" {
				mType = "tv"
			}
			if canonKey == "" {
				continue
			}

			estSec := int64(2400)
			if rich := resolvePlexRich(canonKey, displayTitle); rich != nil {
				if rich.Title != "" {
					displayTitle = rich.Title
				}
				if rich.Duration > 0 {
					estSec = rich.Duration / 1000
				}
			} else if mType == "movie" {
				estSec = 6600
			}

			t := time.Unix(h.ViewedAt, 0).In(time.Local)
			dStr := t.Format("2006-01-02")
			cStr := t.Format("15:04")
			hr := t.Hour()
			wd := (int(t.Weekday()) + 6) % 7
			mIdx := int(t.Month()) - 1

			resp.WatchOverview.TotalSessions++
			resp.WatchOverview.TotalWatchSeconds += estSec
			resp.WatchOverview.DailySessions[dStr]++
			if resp.WatchOverview.DailySessions[dStr] > resp.WatchOverview.PeakDaySessions {
				resp.WatchOverview.PeakDaySessions = resp.WatchOverview.DailySessions[dStr]
				resp.WatchOverview.PeakDay = dStr
			}
			daySet[dStr] = struct{}{}

			pRef, bRef := resolvePlexArtwork(canonKey, displayTitle)

			monthlyWatch[mIdx].Count++
			monthlyWatch[mIdx].Seconds += estSec
			monthWatchWorkCnt[mIdx][canonKey]++
			if monthWatchWorkCnt[mIdx][canonKey] > monthWatchTopCnt[mIdx] {
				monthWatchTopCnt[mIdx] = monthWatchWorkCnt[mIdx][canonKey]
				monthlyWatch[mIdx].TopTitle = displayTitle
				monthlyWatch[mIdx].TopPosterURL = pRef
			}

			resp.Circadian.HourlySessions[hr]++
			resp.Circadian.HourlySeconds[hr] += estSec
			resp.Circadian.WeekdaySessions[wd]++
			resp.Circadian.WeekdaySeconds[wd] += estSec
			if hr >= 23 || hr < 5 {
				nightCnt++
			}

			devLabel := ""
			if di, ok := devMap[h.DeviceID]; ok {
				if di.name != "" {
					devCounts[di.name]++
					devLabel = di.name
				}
				if di.platform != "" {
					platCounts[di.platform]++
					if devLabel == "" {
						devLabel = di.platform
					}
				}
			}

			wa := watchedMap[canonKey]
			if wa == nil {
				wa = &watchedAcc{
					key:      canonKey,
					mType:    mType,
					title:    displayTitle,
					episodes: make(map[string]struct{}),
				}
				watchedMap[canonKey] = wa
			}
			wa.sessions++
			wa.seconds += estSec
			if ht == "episode" && h.RatingKey != "" {
				wa.episodes[h.RatingKey] = struct{}{}
			}

			tk := &pluginsdk.AnnualTicketMilestone{
				Date:        dStr,
				Clock:       cStr,
				Title:       displayTitle,
				Subtitle:    h.Title,
				MediaType:   mType,
				Client:      devLabel,
				PosterURL:   pRef,
				BackdropURL: bRef,
				DurationMin: int(math.Max(1, math.Round(float64(estSec)/60.0))),
			}
			if resp.Circadian.FirstWatchTicket == nil {
				first := *tk
				first.Label = "Plex 年度首映票根"
				resp.Circadian.FirstWatchTicket = &first
			}
			last := *tk
			last.Label = "Plex 年度收官票根"
			resp.Circadian.LastWatchTicket = &last
			if hr < 5 || (hr == 5 && t.Minute() <= 30) {
				sc := hr*60 + t.Minute()
				if sc > latestNightScore {
					latestNightScore = sc
					nt := *tk
					nt.Label = "Plex 最晚深夜散场"
					resp.Circadian.LatestNightTicket = &nt
				}
			}

			if targetAccID == 0 && h.AccountID > 0 {
				accSessions[h.AccountID]++
				accSeconds[h.AccountID] += estSec
				if accDays[h.AccountID] == nil {
					accDays[h.AccountID] = make(map[string]struct{})
					accWorkCnt[h.AccountID] = make(map[string]int)
				}
				accDays[h.AccountID][dStr] = struct{}{}
				accWorkCnt[h.AccountID][displayTitle]++
				if accWorkCnt[h.AccountID][displayTitle] > accTopCnt[h.AccountID] {
					accTopCnt[h.AccountID] = accWorkCnt[h.AccountID][displayTitle]
					accTopTitle[h.AccountID] = displayTitle
				}
			}
		}

		// 若 /status/sessions/history/all 为空且为主账号/全服视角，回退检查分区条目级 viewCount + lastViewedAt
		if len(histList) == 0 && (targetAccID == 0 || targetAccID == 1) {
			for _, it := range allItems {
				hasViewed := it.ViewCount > 0 || it.ViewedLeafCnt > 0
				if !hasViewed || it.LastViewedAt < startUnix || it.LastViewedAt > endUnix {
					continue
				}
				t := time.Unix(it.LastViewedAt, 0).In(time.Local)
				yearsSet[t.Year()] = struct{}{}
				dStr := t.Format("2006-01-02")
				mIdx := int(t.Month()) - 1
				daySet[dStr] = struct{}{}

				mType := "movie"
				cnt := it.ViewCount
				if strings.EqualFold(it.Type, "show") {
					mType = "tv"
					if it.ViewedLeafCnt > cnt {
						cnt = it.ViewedLeafCnt
					}
					resp.WatchOverview.WatchedEpisodes += it.ViewedLeafCnt
				}
				if cnt <= 0 {
					cnt = 1
				}
				durSec := (it.Duration / 1000) * int64(cnt)
				if durSec <= 0 {
					durSec = 2400 * int64(cnt)
				}
				resp.WatchOverview.TotalSessions += cnt
				resp.WatchOverview.TotalWatchSeconds += durSec
				resp.WatchOverview.DailySessions[dStr] += cnt
				monthlyWatch[mIdx].Count += cnt
				monthlyWatch[mIdx].Seconds += durSec

				wa := &watchedAcc{
					key:      it.RatingKey,
					mType:    mType,
					title:    it.Title,
					sessions: cnt,
					seconds:  durSec,
				}
				watchedMap[it.RatingKey] = wa
			}
		}

		if resp.WatchOverview.TotalSessions > 0 {
			resp.Circadian.NightOwlPct = math.Round(float64(nightCnt)*1000.0/float64(resp.WatchOverview.TotalSessions)) / 10.0
		}
		var bestHr, bestCnt int
		for h := 0; h < 24; h++ {
			if resp.Circadian.HourlySessions[h] > bestCnt {
				bestCnt = resp.Circadian.HourlySessions[h]
				bestHr = h
			}
		}
		resp.Circadian.PrimeHour = bestHr

		resp.WatchOverview.ActiveDays = len(daySet)
		resp.WatchOverview.MaxStreakDays = computeStreakFromDaySet(daySet)
		resp.CodecMatrix.TopDevices = rankNamedCounts(devCounts, nil, resp.WatchOverview.TotalSessions, 6)
		resp.CodecMatrix.TopPlatforms = rankNamedCounts(platCounts, nil, resp.WatchOverview.TotalSessions, 6)

		wList := make([]*watchedAcc, 0, len(watchedMap))
		for _, wa := range watchedMap {
			if wa.mType == "movie" {
				resp.WatchOverview.UniqueMovies++
			} else {
				resp.WatchOverview.UniqueSeries++
			}
			wList = append(wList, wa)
		}
		sort.Slice(wList, func(i, j int) bool {
			if wList[i].seconds != wList[j].seconds {
				return wList[i].seconds > wList[j].seconds
			}
			return wList[i].sessions > wList[j].sessions
		})
		for i, wa := range wList {
			if i >= 12 {
				break
			}
			if rich := resolvePlexRich(wa.key, wa.title); rich != nil {
				resp.TopWatched = append(resp.TopWatched, toPlexPosterItem(rich, wa.seconds, wa.sessions, len(wa.episodes)))
			} else {
				// 已删库条目不盲签无效 RatingKey，留空 PosterURL/BackdropURL 由 L4 本地 TMDB 库自动回补
				resp.TopWatched = append(resp.TopWatched, pluginsdk.AnnualMediaPosterItem{
					ItemID:       wa.key,
					MediaType:    wa.mType,
					Title:        wa.title,
					WatchSeconds: wa.seconds,
					PlayCount:    wa.sessions,
					EpisodeCount: len(wa.episodes),
				})
			}
		}

		if targetAccID == 0 && len(accSessions) > 0 {
			for aid, sess := range accSessions {
				uname := accNameByID[aid]
				if uname == "" {
					uname = fmt.Sprintf("Account #%d", aid)
				}
				sec := accSeconds[aid]
				pct := 0.0
				if resp.WatchOverview.TotalWatchSeconds > 0 {
					pct = math.Round(float64(sec)*1000.0/float64(resp.WatchOverview.TotalWatchSeconds)) / 10.0
				}
				resp.UserLeaderboard = append(resp.UserLeaderboard, pluginsdk.AnnualUserRankItem{
					UserID:       strconv.Itoa(aid),
					UserName:     uname,
					WatchSeconds: sec,
					Sessions:     sess,
					ActiveDays:   len(accDays[aid]),
					TopTitle:     accTopTitle[aid],
					SharePct:     pct,
				})
			}
			sort.Slice(resp.UserLeaderboard, func(i, j int) bool {
				return resp.UserLeaderboard[i].WatchSeconds > resp.UserLeaderboard[j].WatchSeconds
			})
		}
	}

	resp.WatchOverview.MonthlyWatch = monthlyWatch
	if len(resp.TopWatched) > 0 {
		resp.EngineUsed = "history_and_library"
		resp.TopWorks = resp.TopWatched
	} else {
		resp.EngineUsed = "library_curation"
		resp.TopWorks = resp.TopCurated
	}

	resp.Taste.TopGenres = rankNamedCounts(genreCounts, nil, totalWorks, 8)
	resp.Taste.TopCountries = rankNamedCounts(countryCounts, nil, totalWorks, 8)
	resp.Taste.TopStudios = rankNamedCounts(studioCounts, nil, totalWorks, 6)
	resp.Taste.Decades = rankNamedCounts(decadeCounts, nil, totalWorks, 8)
	resp.Taste.TopActors = rankNamedCounts(actorCounts, nil, totalWorks, 6)
	resp.Taste.TopDirectors = rankNamedCounts(directorCounts, nil, totalWorks, 6)
	if resp.Taste.OldestYear > 0 && resp.Taste.NewestYear >= resp.Taste.OldestYear {
		resp.Taste.SpanYears = resp.Taste.NewestYear - resp.Taste.OldestYear
	}

	years := make([]int, 0, len(yearsSet))
	for yr := range yearsSet {
		years = append(years, yr)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(years)))
	resp.AvailableYears = years
	return resp, nil
}
