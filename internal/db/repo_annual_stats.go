package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// MPAnnualScopeOptions 控制宿主在聚合 MoviePilot 年度统计时允许填充的受权数据域。
type MPAnnualScopeOptions struct {
	AllowTransfer  bool
	AllowSubscribe bool
	AllowSite      bool
}

var (
	reTorrentTailExt     = regexp.MustCompile(`(?i)\.(?:mkv|mp4|ts|iso|avi|m2ts|mov|strm)$`)
	reTorrentTailBracket = regexp.MustCompile(`(?:\s*\[[^\[\]]*\])+\s*$`)
	reTorrentTailGroup   = regexp.MustCompile(`-([A-Za-z0-9][A-Za-z0-9@_]{1,22})$`)
	reTorrentBracketHead = regexp.MustCompile(`^\s*\[([^\[\]]{2,24})\]`)
	reTMDBImageRelPath   = regexp.MustCompile(`(/[A-Za-z0-9][A-Za-z0-9_.-]{2,120}\.(?:jpg|jpeg|png|webp))`)
)

var ignoredPseudoGroups = map[string]struct{}{
	"1080p": {}, "2160p": {}, "720p": {}, "4k": {}, "8k": {},
	"h264": {}, "h265": {}, "x264": {}, "x265": {}, "hevc": {}, "avc": {}, "av1": {},
	"web-dl": {}, "webdl": {}, "webrip": {}, "bluray": {}, "bdrip": {}, "remux": {}, "hdtv": {}, "dl": {}, "web": {},
	"hdr": {}, "hdr10": {}, "hdr10+": {}, "dv": {}, "dovi": {}, "sdr": {}, "hlg": {},
	"aac": {}, "ddp": {}, "flac": {}, "truehd": {}, "atmos": {}, "dts": {}, "ac3": {}, "eac3": {}, "hd": {}, "ma": {},
	"8bit": {}, "10bit": {}, "12bit": {}, "bit": {},
	"mkv": {}, "mp4": {}, "ts": {}, "iso": {}, "chs": {}, "cht": {}, "eng": {}, "60fps": {}, "120fps": {}, "fin": {}, "end": {},
}

func extractReleaseGroupFromTorrent(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if m := reTorrentBracketHead.FindStringSubmatch(s); len(m) == 2 {
		cand := strings.TrimSpace(m[1])
		low := strings.ToLower(cand)
		if _, bad := ignoredPseudoGroups[low]; !bad && !strings.ContainsAny(cand, "/\\:") {
			return cand
		}
	}
	cleaned := strings.TrimSpace(reTorrentTailExt.ReplaceAllString(s, ""))
	cleaned = strings.TrimSpace(reTorrentTailBracket.ReplaceAllString(cleaned, ""))
	if m := reTorrentTailGroup.FindStringSubmatch(cleaned); len(m) == 2 {
		cand := strings.TrimSpace(m[1])
		low := strings.ToLower(cand)
		if _, bad := ignoredPseudoGroups[low]; !bad {
			return cand
		}
	}
	return ""
}

// ExtractTMDBPathFromImageRef 从存量 TMDB 完整 URL 或相对路径中提取规范 /<file>.<ext>。
func ExtractTMDBPathFromImageRef(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if m := reTMDBImageRelPath.FindStringSubmatch(s); len(m) == 2 {
		return "tmdb:" + m[1]
	}
	return ""
}

func normalizeAnnualDateBounds(startDate, endDate string) (startTS, endTS, startDay, endDay string) {
	sd := strings.TrimSpace(startDate)
	ed := strings.TrimSpace(endDate)
	if len(sd) >= 10 {
		sd = sd[:10]
	}
	if len(ed) >= 10 {
		ed = ed[:10]
	}
	if sd == "" {
		sd = "2000-01-01"
	}
	if ed == "" {
		ed = time.Now().Format("2006-01-02")
	}
	return sd + " 00:00:00", ed + " 23:59:59", sd, ed
}

func extractDateAndClock(raw string) (day, clock, month string) {
	s := strings.TrimSpace(raw)
	if len(s) >= 10 {
		day = s[:10]
		if len(day) >= 7 {
			month = day[5:7]
		}
	}
	if len(s) >= 16 {
		clock = s[11:16]
	}
	return day, clock, month
}

func extractDestFileItemSize(rawJSON string) int64 {
	s := strings.TrimSpace(rawJSON)
	if s == "" || s[0] != '{' {
		return 0
	}
	var obj struct {
		Size int64 `json:"size"`
	}
	if err := json.Unmarshal([]byte(s), &obj); err == nil && obj.Size > 0 {
		return obj.Size
	}
	return 0
}

func computeMaxDayStreak(days []string) int {
	if len(days) == 0 {
		return 0
	}
	sorted := make([]string, 0, len(days))
	seen := make(map[string]struct{}, len(days))
	for _, d := range days {
		if len(d) == 10 {
			if _, ok := seen[d]; !ok {
				seen[d] = struct{}{}
				sorted = append(sorted, d)
			}
		}
	}
	if len(sorted) == 0 {
		return 0
	}
	sort.Strings(sorted)
	maxStreak := 1
	cur := 1
	prev, prevErr := time.Parse("2006-01-02", sorted[0])
	for i := 1; i < len(sorted); i++ {
		t, err := time.Parse("2006-01-02", sorted[i])
		if err == nil && prevErr == nil {
			diff := int(math.Round(t.Sub(prev).Hours() / 24))
			if diff == 1 {
				cur++
				if cur > maxStreak {
					maxStreak = cur
				}
			} else if diff > 1 {
				cur = 1
			}
		} else {
			cur = 1
		}
		prev, prevErr = t, err
	}
	return maxStreak
}

func buildSortedNamedCounts(counts map[string]int, bytesMap map[string]int64, total int, limit int, privacy bool) []pluginsdk.AnnualNamedCount {
	if len(counts) == 0 {
		return nil
	}
	out := make([]pluginsdk.AnnualNamedCount, 0, len(counts))
	for name, cnt := range counts {
		if strings.TrimSpace(name) == "" || cnt <= 0 {
			continue
		}
		var b int64
		if bytesMap != nil {
			b = bytesMap[name]
		}
		pct := 0.0
		if total > 0 {
			pct = math.Round(float64(cnt)*1000.0/float64(total)) / 10.0
		}
		out = append(out, pluginsdk.AnnualNamedCount{
			Name:     name,
			Count:    cnt,
			Bytes:    b,
			SharePct: pct,
			Privacy:  privacy,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		if out[i].Bytes != out[j].Bytes {
			return out[i].Bytes > out[j].Bytes
		}
		return out[i].Name < out[j].Name
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

func isMovieMediaTypeStr(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	return s == "电影" || s == "movie" || s == "movies"
}

func canonicalWorkMediaType(raw string) string {
	if isMovieMediaTypeStr(raw) {
		return "movie"
	}
	return "tv"
}

// AggregateMPAnnualStats 在宿主数据库只读连接池上原地聚合 MoviePilot 年度统计。
// 兼容 PostgreSQL 17（含存量 JSON 列类型安全 CAST）与 SQLite 3，带 15 秒超时保护。
func (d *DB) AggregateMPAnnualStats(ctx context.Context, q pluginsdk.MPAnnualStatsQuery, opts MPAnnualScopeOptions) (*pluginsdk.MPAnnualStatsResponse, error) {
	if d == nil {
		return &pluginsdk.MPAnnualStatsResponse{AvailableYears: []int{time.Now().Year()}}, nil
	}
	qCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	startTS, endTS, startDay, endDay := normalizeAnnualDateBounds(q.StartDate, q.EndDate)
	targetUser := strings.TrimSpace(q.Username)
	isMemberScoped := targetUser != ""

	resp := &pluginsdk.MPAnnualStatsResponse{}
	yearsSet := map[int]struct{}{time.Now().Year(): {}}
	recordYear := func(raw string) {
		if len(raw) >= 4 {
			if yr, err := strconv.Atoi(raw[:4]); err == nil && yr >= 2015 && yr <= 2100 {
				yearsSet[yr] = struct{}{}
			}
		}
	}

	// 探测可用历史年份
	for _, tbl := range []string{"transferhistory", "downloadhistory", "subscribehistory"} {
		if tbl == "transferhistory" && !opts.AllowTransfer {
			continue
		}
		if tbl == "subscribehistory" && !opts.AllowSubscribe {
			continue
		}
		rows, err := d.Query(qCtx, "SELECT DISTINCT SUBSTR(COALESCE(date, ''), 1, 4) FROM "+tbl+" WHERE date IS NOT NULL AND date != ''")
		if err == nil {
			for rows.Next() {
				var y string
				if rows.Scan(&y) == nil {
					recordYear(y)
				}
			}
			rows.Close()
		}
	}

	type workAcc struct {
		key               string
		tmdbID            int
		mediaType         string
		title             string
		year              string
		posterRef         string
		posterConfirmed23 bool // 仅来自 subscribe/subscribehistory/downloadhistory.poster 的确信 2:3 竖版海报
		backdropRef       string
		rating            float64
		fileCount         int
		sizeBytes         int64
		grabCount         int
		washCount         int
		specsMap          map[string]struct{}
		latestDate        string
	}
	worksMap := make(map[string]*workAcc)
	getOrCreateWork := func(mType string, tmdbID int, title, year string) *workAcc {
		cleanTitle := strings.TrimSpace(title)
		if cleanTitle == "" {
			return nil
		}
		canonType := canonicalWorkMediaType(mType)
		var key string
		if tmdbID > 0 {
			key = canonType + ":tmdb:" + strconv.Itoa(tmdbID)
		} else {
			key = canonType + ":title:" + strings.ToLower(cleanTitle) + ":" + strings.TrimSpace(year)
		}
		w, ok := worksMap[key]
		if !ok {
			w = &workAcc{
				key:       key,
				tmdbID:    tmdbID,
				mediaType: canonType,
				title:     cleanTitle,
				year:      strings.TrimSpace(year),
				specsMap:  make(map[string]struct{}),
			}
			worksMap[key] = w
		}
		if w.year == "" && strings.TrimSpace(year) != "" {
			w.year = strings.TrimSpace(year)
		}
		return w
	}

	// 若为家庭成员模式，先收集该成员本人发起下载的 download_hash 与订阅作品键，用于安全过滤其专属入库记录
	memberHashes := make(map[string]struct{})
	memberTMDBs := make(map[int]struct{})

	// ==================== 1. DownloadHistory 聚合 ====================
	if opts.AllowTransfer || opts.AllowSubscribe {
		dlStats := &pluginsdk.MPAnnualDownloadStats{}
		dlSQL := `
			SELECT COALESCE(date, ''), COALESCE(type, ''), COALESCE(title, ''), COALESCE(year, ''),
			       COALESCE(tmdbid, 0), COALESCE(image, ''), COALESCE(poster, ''),
			       COALESCE(download_hash, ''), COALESCE(torrent_name, ''), COALESCE(torrent_site, ''),
			       COALESCE(channel, ''), COALESCE(username, ''), COALESCE(version_rule_id, ''),
			       COALESCE(downloader, '')
			FROM downloadhistory
			WHERE date >= ? AND date <= ?
		`
		dlArgs := []any{startTS, endTS}
		if isMemberScoped {
			dlSQL += ` AND LOWER(COALESCE(username, '')) = LOWER(?)`
			dlArgs = append(dlArgs, targetUser)
		}
		dlSQL += ` ORDER BY date ASC, id ASC`

		rows, err := d.Query(qCtx, dlSQL, dlArgs...)
		if err == nil {
			groupCounts := make(map[string]int)
			siteCounts := make(map[string]int)
			dlClientCounts := make(map[string]int)
			chanCounts := make(map[string]int)
			workGrabSeen := make(map[string]int)

			for rows.Next() {
				var dt, tp, title, yr, img, poster, dlHash, torName, torSite, ch, uname, verRule, dlClient string
				var tmdbID int
				if err := rows.Scan(&dt, &tp, &title, &yr, &tmdbID, &img, &poster, &dlHash, &torName, &torSite, &ch, &uname, &verRule, &dlClient); err != nil {
					continue
				}
				dlStats.TotalGrabs++
				if isMovieMediaTypeStr(tp) {
					dlStats.MovieGrabs++
				} else {
					dlStats.TVGrabs++
				}
				if _, clk, _ := extractDateAndClock(dt); len(clk) >= 2 {
					if hr, herr := strconv.Atoi(clk[:2]); herr == nil && hr >= 0 && hr < 24 {
						dlStats.HourlyCounts[hr]++
						if hr < 5 {
							dlStats.NightGrabs++
						}
					}
				}
				if h := strings.TrimSpace(dlHash); h != "" && isMemberScoped {
					memberHashes[h] = struct{}{}
				}
				if tmdbID > 0 && isMemberScoped {
					memberTMDBs[tmdbID] = struct{}{}
				}

				if grp := extractReleaseGroupFromTorrent(torName); grp != "" {
					groupCounts[grp]++
				}
				if !isMemberScoped && opts.AllowSite && strings.TrimSpace(torSite) != "" {
					siteCounts[strings.TrimSpace(torSite)]++
				}
				if strings.TrimSpace(dlClient) != "" {
					dlClientCounts[strings.TrimSpace(dlClient)]++
				}
				chLabel := strings.TrimSpace(ch)
				if chLabel == "" {
					chLabel = strings.TrimSpace(uname)
				}
				if chLabel != "" {
					chanCounts[chLabel]++
				}

				w := getOrCreateWork(tp, tmdbID, title, yr)
				if w != nil {
					w.grabCount++
					if p := ExtractTMDBPathFromImageRef(poster); p != "" && !w.posterConfirmed23 {
						w.posterRef = p
						w.posterConfirmed23 = true
					} else if w.posterRef == "" {
						if p := ExtractTMDBPathFromImageRef(img); p != "" {
							w.posterRef = p
						}
					}
					lowTor := strings.ToLower(torName)
					if strings.Contains(lowTor, "2160p") || strings.Contains(lowTor, "4k") {
						w.specsMap["4K 2160p"] = struct{}{}
					}
					if strings.Contains(lowTor, "dovi") || strings.Contains(lowTor, "dv") || strings.Contains(lowTor, "dolby vision") {
						w.specsMap["Dolby Vision"] = struct{}{}
					} else if strings.Contains(lowTor, "hdr") {
						w.specsMap["HDR10"] = struct{}{}
					}
					if strings.Contains(lowTor, "atmos") || strings.Contains(lowTor, "truehd") {
						w.specsMap["Atmos"] = struct{}{}
					}
					workGrabSeen[w.key]++
					if strings.TrimSpace(verRule) != "" || (w.mediaType == "movie" && workGrabSeen[w.key] > 1) {
						dlStats.WashGrabs++
						w.washCount++
					}
				}
			}
			rows.Close()

			dlStats.TopGroups = buildSortedNamedCounts(groupCounts, nil, dlStats.TotalGrabs, 10, false)
			if !isMemberScoped && opts.AllowSite {
				dlStats.TopSites = buildSortedNamedCounts(siteCounts, nil, dlStats.TotalGrabs, 10, true)
			}
			dlStats.TopDownloaders = buildSortedNamedCounts(dlClientCounts, nil, dlStats.TotalGrabs, 6, false)
			dlStats.ChannelRequests = buildSortedNamedCounts(chanCounts, nil, dlStats.TotalGrabs, 8, false)
		}
		resp.Download = dlStats
	}

	// ==================== 2. Subscribe & SubscribeHistory 聚合 ====================
	if opts.AllowSubscribe {
		subStats := &pluginsdk.MPAnnualSubscribeStats{}
		var voteSum float64
		var voteCnt int

		collectSubTable := func(table string, isHistory bool) {
			qStr := `
				SELECT COALESCE(name, ''), COALESCE(year, ''), COALESCE(type, ''), COALESCE(tmdbid, 0),
				       COALESCE(poster, ''), COALESCE(backdrop, ''), COALESCE(vote, 0),
				       COALESCE(best_version, 0), COALESCE(date, ''), COALESCE(total_episode, 0)
				FROM ` + table
			var args []any
			if isMemberScoped {
				qStr += ` WHERE LOWER(COALESCE(username, '')) = LOWER(?)`
				args = append(args, targetUser)
			}
			rows, err := d.Query(qCtx, qStr, args...)
			if err != nil {
				return
			}
			defer rows.Close()
			for rows.Next() {
				var name, yr, tp, poster, backdrop, dt string
				var tmdbID, bestVer, totalEp int
				var vote float64
				if err := rows.Scan(&name, &yr, &tp, &tmdbID, &poster, &backdrop, &vote, &bestVer, &dt, &totalEp); err != nil {
					continue
				}
				if !isHistory {
					subStats.ActiveCount++
				}
				inWindow := dt >= startTS && dt <= endTS
				if inWindow {
					if isHistory {
						subStats.ArchivedInPeriod++
					} else {
						subStats.CreatedInPeriod++
					}
				}
				if !isHistory || inWindow {
					if bestVer > 0 {
						subStats.BestVersionCount++
					}
					if vote > 0 {
						voteSum += vote
						voteCnt++
					}
					if tmdbID > 0 && isMemberScoped {
						memberTMDBs[tmdbID] = struct{}{}
					}
					if w := getOrCreateWork(tp, tmdbID, name, yr); w != nil {
						if vote > w.rating {
							w.rating = math.Round(vote*10) / 10
						}
						// subscribe.poster 严格为 TMDB 2:3 竖版海报，优先级高于 downloadhistory/transferhistory.image
						if p := ExtractTMDBPathFromImageRef(poster); p != "" {
							w.posterRef = p
							w.posterConfirmed23 = true
						}
						if b := ExtractTMDBPathFromImageRef(backdrop); b != "" {
							w.backdropRef = b
						}
						if bestVer > 0 {
							w.washCount++
							w.specsMap["洗版追踪"] = struct{}{}
						}
						if dt > w.latestDate {
							w.latestDate = dt
						}
					}
				}
			}
		}

		collectSubTable("subscribe", false)
		collectSubTable("subscribehistory", true)
		if voteCnt > 0 {
			subStats.AvgVote = math.Round((voteSum/float64(voteCnt))*10) / 10
		}
		resp.Subscribe = subStats
	}

	// ==================== 3. TransferHistory 整理入库聚合 ====================
	if opts.AllowTransfer {
		trStats := &pluginsdk.MPAnnualTransferStats{
			DailyCounts: make(map[string]int),
		}
		monthlyMap := make([]pluginsdk.AnnualMonthlyPoint, 12)
		monthBestWork := make([]int, 12)
		monthWorkCount := make([]map[string]int, 12)
		for i := 0; i < 12; i++ {
			monthlyMap[i] = pluginsdk.AnnualMonthlyPoint{
				Month: strconv.Itoa(i + 1),
			}
			if i+1 < 10 {
				monthlyMap[i].Month = "0" + strconv.Itoa(i+1)
			}
			monthWorkCount[i] = make(map[string]int)
		}

		// 注意：CAST(th.dest_fileitem AS TEXT) 兼容存量 PG17 JSON 列与 SQLite TEXT 列
		trSQL := `
			SELECT th.id, COALESCE(th.date, ''), COALESCE(th.type, ''), COALESCE(th.title, ''),
			       COALESCE(th.year, ''), COALESCE(th.tmdbid, 0), COALESCE(th.src_storage, ''),
			       COALESCE(th.dest_storage, ''), COALESCE(th.mode, ''), COALESCE(th.category, ''),
			       th.status, COALESCE(th.image, ''), COALESCE(CAST(th.dest_fileitem AS TEXT), ''),
			       COALESCE(th.download_hash, '')
			FROM transferhistory th
			WHERE th.date >= ? AND th.date <= ?
			ORDER BY th.date ASC, th.id ASC
		`
		rows, err := d.Query(qCtx, trSQL, startTS, endTS)
		if err == nil {
			storageCounts := make(map[string]int)
			storageBytes := make(map[string]int64)
			modeCounts := make(map[string]int)
			catCounts := make(map[string]int)
			uniqueWorks := make(map[string]struct{})
			latestNightScore := -1

			for rows.Next() {
				var id int64
				var dt, tp, title, yr, srcStorage, destStorage, mode, cat, img, destFileJSON, dlHash string
				var rowTMDBID int
				var st sql.NullBool
				if err := rows.Scan(&id, &dt, &tp, &title, &yr, &rowTMDBID, &srcStorage, &destStorage, &mode, &cat, &st, &img, &destFileJSON, &dlHash); err != nil {
					continue
				}
				tmdbID := rowTMDBID
				if isMemberScoped {
					_, hashOK := memberHashes[strings.TrimSpace(dlHash)]
					_, tmdbOK := memberTMDBs[tmdbID]
					if !hashOK && !(tmdbID > 0 && tmdbOK) {
						continue
					}
				}

				trStats.TotalCount++
				isOK := !st.Valid || st.Bool
				if !isOK {
					continue
				}
				trStats.SuccessCount++

				sz := extractDestFileItemSize(destFileJSON)
				trStats.TotalBytes += sz

				if isMovieMediaTypeStr(tp) {
					trStats.MovieCount++
				} else {
					trStats.TVFileCount++
				}

				day, clock, monStr := extractDateAndClock(dt)
				if day != "" {
					trStats.DailyCounts[day]++
					if trStats.DailyCounts[day] > trStats.PeakDayCount {
						trStats.PeakDayCount = trStats.DailyCounts[day]
						trStats.PeakDay = day
					}
				}
				hr, min := -1, 0
				if len(clock) >= 5 {
					if h, err1 := strconv.Atoi(clock[:2]); err1 == nil && h >= 0 && h < 24 {
						hr = h
						min, _ = strconv.Atoi(clock[3:5])
						trStats.HourlyCounts[hr]++
						if hr < 5 {
							trStats.NightTotal++
						}
					}
				}

				srcSt := strings.TrimSpace(srcStorage)
				if srcSt == "" {
					srcSt = "local"
				}
				stName := strings.TrimSpace(destStorage)
				if stName == "" {
					stName = "local"
				}
				if !isMemberScoped {
					flowKey := srcSt + " -> " + stName
					storageCounts[flowKey]++
					storageBytes[flowKey] += sz
				}
				if mClean := strings.TrimSpace(mode); mClean != "" {
					modeCounts[mClean]++
				}
				if cClean := strings.TrimSpace(cat); cClean != "" {
					catCounts[cClean]++
				}
				if yrNum, yerr := strconv.Atoi(strings.TrimSpace(yr)); yerr == nil && yrNum >= 1900 && yrNum <= 2100 {
					if trStats.OldestYear == 0 || yrNum < trStats.OldestYear {
						trStats.OldestYear = yrNum
						trStats.OldestTitle = strings.TrimSpace(title)
					}
					if yrNum > trStats.NewestYear {
						trStats.NewestYear = yrNum
						trStats.NewestTitle = strings.TrimSpace(title)
					}
				}

				posterRef := ExtractTMDBPathFromImageRef(img)
				w := getOrCreateWork(tp, tmdbID, title, yr)
				if w != nil {
					uniqueWorks[w.key] = struct{}{}
					w.fileCount++
					w.sizeBytes += sz
					// transferhistory.image 常存 16:9 backdrop_path，不覆盖已确认的 2:3 subscribe.poster，并同步作为 backdrop 候选
					if w.posterRef == "" && posterRef != "" {
						w.posterRef = posterRef
					}
					if w.backdropRef == "" && posterRef != "" && !w.posterConfirmed23 {
						w.backdropRef = posterRef
					}
					if dt > w.latestDate {
						w.latestDate = dt
					}
				}

				if monIdx, merr := strconv.Atoi(monStr); merr == nil && monIdx >= 1 && monIdx <= 12 {
					mp := &monthlyMap[monIdx-1]
					mp.Count++
					mp.Bytes += sz
					if w != nil && w.posterRef != "" {
						monthWorkCount[monIdx-1][w.key]++
						if monthWorkCount[monIdx-1][w.key] > monthBestWork[monIdx-1] {
							monthBestWork[monIdx-1] = monthWorkCount[monIdx-1][w.key]
							mp.TopTitle = w.title
							mp.TopPosterURL = w.posterRef
						}
					}
				}

				cleanTitle := strings.TrimSpace(title)
				if cleanTitle != "" {
					tkPoster := posterRef
					if w != nil && w.posterConfirmed23 && w.posterRef != "" {
						tkPoster = w.posterRef
					}
					ticket := &pluginsdk.AnnualTicketMilestone{
						Date:      day,
						Clock:     clock,
						Title:     cleanTitle,
						MediaType: canonicalWorkMediaType(tp),
						Client:    stName,
						PosterURL: tkPoster,
					}
					if trStats.FirstTransfer == nil {
						first := *ticket
						first.Label = "年度首笔自动化归档"
						trStats.FirstTransfer = &first
					}
					latest := *ticket
					latest.Label = "年度收官自动化归档"
					trStats.LatestTransfer = &latest
					if hr >= 0 && (hr < 5 || (hr == 5 && min <= 30)) {
						sc := hr*60 + min
						if sc >= latestNightScore {
							latestNightScore = sc
							nt := *ticket
							nt.Label = "最晚深夜静默值守"
							trStats.LatestNightTransfer = &nt
						}
					}
				}
			}
			rows.Close()

			trStats.UniqueWorks = len(uniqueWorks)
			trStats.ActiveDays = len(trStats.DailyCounts)
			if trStats.SuccessCount > 0 {
				trStats.NightRatio = math.Round(float64(trStats.NightTotal)*1000.0/float64(trStats.SuccessCount)) / 10.0
			}
			activeDaysSlice := make([]string, 0, len(trStats.DailyCounts))
			for k := range trStats.DailyCounts {
				activeDaysSlice = append(activeDaysSlice, k)
			}
			trStats.MaxStreakDays = computeMaxDayStreak(activeDaysSlice)
			if !isMemberScoped {
				trStats.StorageFlows = buildSortedNamedCounts(storageCounts, storageBytes, trStats.SuccessCount, 6, false)
			}
			trStats.TopModes = buildSortedNamedCounts(modeCounts, nil, trStats.SuccessCount, 6, false)
			trStats.TopCategories = buildSortedNamedCounts(catCounts, nil, trStats.SuccessCount, 8, false)
		}
		trStats.Monthly = monthlyMap
		resp.Transfer = trStats
	}

	// ==================== 4. SiteUserData 年度净增战绩（仅超管且获授 site:read） ====================
	if !isMemberScoped && opts.AllowSite {
		siteStats := &pluginsdk.MPAnnualSiteStats{
			MonthlyUploadBytes: make([]int64, 12),
		}
		rows, err := d.Query(qCtx, `
			SELECT COALESCE(domain, ''), COALESCE(name, ''), COALESCE(upload, 0), COALESCE(download, 0),
			       COALESCE(bonus, 0), COALESCE(seeding, 0), COALESCE(seeding_size, 0), COALESCE(updated_day, '')
			FROM siteuserdata
			WHERE updated_day >= ? AND updated_day <= ? AND domain IS NOT NULL AND domain != ''
			ORDER BY domain ASC, updated_day ASC, id ASC
		`, startDay, endDay)
		if err == nil {
			type daySnap struct {
				day         string
				name        string
				upload      float64
				download    float64
				bonus       float64
				seeding     float64
				seedingSize float64
			}
			byDomain := make(map[string][]daySnap)
			for rows.Next() {
				var dom, name, uDay string
				var up, down, bonus, seed, seedSz float64
				if err := rows.Scan(&dom, &name, &up, &down, &bonus, &seed, &seedSz, &uDay); err != nil {
					continue
				}
				dom = strings.ToLower(strings.TrimSpace(dom))
				if dom == "" || len(uDay) < 10 {
					continue
				}
				uDay = uDay[:10]
				list := byDomain[dom]
				snap := daySnap{day: uDay, name: strings.TrimSpace(name), upload: up, download: down, bonus: bonus, seeding: seed, seedingSize: seedSz}
				if len(list) > 0 && list[len(list)-1].day == uDay {
					// 同一天多条快照保留最新一条（若新快照异常全 0 则保留有效非零行）
					if up > 0 || down > 0 || seed > 0 {
						list[len(list)-1] = snap
					}
				} else {
					byDomain[dom] = append(list, snap)
				}
			}
			rows.Close()

			rankBytes := make(map[string]int64)
			rankCounts := make(map[string]int)
			for dom, snaps := range byDomain {
				var valid []daySnap
				for _, s := range snaps {
					if s.upload > 0 || s.download > 0 || s.seeding > 0 || s.bonus > 0 {
						valid = append(valid, s)
					}
				}
				if len(valid) == 0 {
					continue
				}
				siteStats.ActiveSiteCount++
				last := valid[len(valid)-1]
				siteStats.TotalSeedingCount += int(math.Round(last.seeding))
				siteStats.TotalSeedingBytes += int64(math.Max(0, last.seedingSize))

				displayName := last.name
				if displayName == "" {
					displayName = dom
				}

				var netUp, netDown, netBonus float64
				for i := 1; i < len(valid); i++ {
					du := valid[i].upload - valid[i-1].upload
					// 仅累加合理单调正增量，过滤站点临时返回 0 后恢复导致的双倍暴涨毛刺
					if du > 0 && valid[i-1].upload > 0 {
						netUp += du
						if len(valid[i].day) >= 7 {
							if mIdx, merr := strconv.Atoi(valid[i].day[5:7]); merr == nil && mIdx >= 1 && mIdx <= 12 {
								siteStats.MonthlyUploadBytes[mIdx-1] += int64(du)
							}
						}
					}
					dd := valid[i].download - valid[i-1].download
					if dd > 0 && valid[i-1].download > 0 {
						netDown += dd
					}
					dbon := valid[i].bonus - valid[i-1].bonus
					if dbon > 0 && valid[i-1].bonus > 0 {
						netBonus += dbon
					}
				}
				// 二次防毛刺夹逼：单站净增不应超过期末减去首条非零快照的正差值上界（除非站点发生重置）
				if first := valid[0]; last.upload >= first.upload && first.upload > 0 {
					spanUp := last.upload - first.upload
					if netUp > spanUp*1.05 {
						netUp = spanUp
					}
				}
				upBytes := int64(math.Max(0, netUp))
				siteStats.NetUploadBytes += upBytes
				siteStats.NetDownloadBytes += int64(math.Max(0, netDown))
				siteStats.NetBonus += math.Round(math.Max(0, netBonus)*10) / 10

				// 排行权重：若有年度上传净增按净增排，否则按期末总上传展示保底排行
				metricBytes := upBytes
				if metricBytes == 0 && last.upload > 0 {
					metricBytes = int64(last.upload)
				}
				if metricBytes > 0 {
					rankBytes[displayName] += metricBytes
					rankCounts[displayName] = int(math.Max(1, float64(metricBytes/(1<<30))))
				}
			}
			siteStats.SiteRankings = buildSortedNamedCounts(rankCounts, rankBytes, 0, 8, true)
			sort.Slice(siteStats.SiteRankings, func(i, j int) bool {
				return siteStats.SiteRankings[i].Bytes > siteStats.SiteRankings[j].Bytes
			})
		}
		resp.Sites = siteStats
	}

	// ==================== 5.5 生态与同行跨度统计（借鉴 mpv3 Companion + Workflow + MCP + 插件） ====================
	eco := &pluginsdk.MPAnnualEcosystemStats{}
	todayStr := time.Now().Format("2006-01-02")
	var earliestDay string
	for _, tbl := range []string{"transferhistory", "downloadhistory", "subscribehistory"} {
		if tbl == "transferhistory" && !opts.AllowTransfer {
			continue
		}
		if tbl == "subscribehistory" && !opts.AllowSubscribe {
			continue
		}
		var rawMin sql.NullString
		if err := d.QueryRow(qCtx, "SELECT MIN(date) FROM "+tbl+" WHERE date IS NOT NULL AND date >= '2022-01-01'").Scan(&rawMin); err == nil && rawMin.Valid {
			if dPart, _, _ := extractDateAndClock(rawMin.String); len(dPart) == 10 && dPart >= "2022-01-01" && dPart <= todayStr {
				if earliestDay == "" || dPart < earliestDay {
					earliestDay = dPart
				}
			}
		}
	}
	if earliestDay != "" {
		if st, err := time.ParseInLocation("2006-01-02", earliestDay, time.Local); err == nil {
			days := int(math.Floor(time.Since(st).Hours()/24.0)) + 1
			if days < 1 {
				days = 1
			}
			eco.CompanionSince = earliestDay
			eco.CompanionDays = days
		}
	}
	if !isMemberScoped {
		var wfRuns sql.NullInt64
		if err := d.QueryRow(qCtx, "SELECT COALESCE(SUM(run_count), 0) FROM workflow").Scan(&wfRuns); err == nil && wfRuns.Valid {
			eco.WorkflowRuns = int(wfRuns.Int64)
		}
		var mcpActive sql.NullInt64
		if err := d.QueryRow(qCtx, "SELECT COUNT(*) FROM mcpapikey WHERE last_used_at IS NOT NULL").Scan(&mcpActive); err == nil && mcpActive.Valid {
			eco.MCPActiveClients = int(mcpActive.Int64)
		}
		if rawPlugs, ok, err := d.GetConfig(qCtx, "UserInstalledPlugins"); err == nil && ok && rawPlugs != nil {
			switch v := rawPlugs.(type) {
			case []any:
				eco.EnabledPlugins = len(v)
				if len(v) > 0 {
					eco.OldestPluginName = strings.TrimSpace(fmt.Sprint(v[0]))
				}
			case []string:
				eco.EnabledPlugins = len(v)
				if len(v) > 0 {
					eco.OldestPluginName = strings.TrimSpace(v[0])
				}
			}
		}
	}
	resp.Ecosystem = eco

	// ==================== 6. 遴选综合代表作海报列表 ====================
	workList := make([]*workAcc, 0, len(worksMap))
	for _, w := range worksMap {
		workList = append(workList, w)
	}
	sort.Slice(workList, func(i, j int) bool {
		// 优先有真实海报的作品，确保三大视觉展厅封面饱满
		iHasArt := workList[i].posterRef != ""
		jHasArt := workList[j].posterRef != ""
		if iHasArt != jHasArt {
			return iHasArt
		}
		iScore := workList[i].washCount*8 + workList[i].fileCount*3 + workList[i].grabCount*2 + int(workList[i].rating)
		jScore := workList[j].washCount*8 + workList[j].fileCount*3 + workList[j].grabCount*2 + int(workList[j].rating)
		if iScore != jScore {
			return iScore > jScore
		}
		return workList[i].sizeBytes > workList[j].sizeBytes
	})

	maxWorks := 12
	if len(workList) < maxWorks {
		maxWorks = len(workList)
	}
	topWorks := make([]pluginsdk.AnnualMediaPosterItem, 0, maxWorks)
	for i := 0; i < maxWorks; i++ {
		w := workList[i]
		specs := make([]string, 0, len(w.specsMap))
		for sp := range w.specsMap {
			specs = append(specs, sp)
		}
		sort.Strings(specs)
		topWorks = append(topWorks, pluginsdk.AnnualMediaPosterItem{
			TMDBID:              w.tmdbID,
			MediaType:           w.mediaType,
			Title:               w.title,
			Year:                w.year,
			Rating:              w.rating,
			PosterURL:           w.posterRef,
			BackdropURL:         w.backdropRef,
			PlayCount:           w.grabCount,
			EpisodeCount:        w.fileCount,
			SizeBytes:           w.sizeBytes,
			WashCount:           w.washCount,
			AddedDate:           w.latestDate,
			Specs:               specs,
			PosterNeedsPortrait: !w.posterConfirmed23,
		})
	}
	resp.TopWorks = topWorks
	if resp.Subscribe != nil && len(topWorks) > 0 {
		subMax := 8
		if len(topWorks) < subMax {
			subMax = len(topWorks)
		}
		resp.Subscribe.TopWorks = topWorks[:subMax]
	}

	years := make([]int, 0, len(yearsSet))
	for yr := range yearsSet {
		years = append(years, yr)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(years)))
	resp.AvailableYears = years
	return resp, nil
}

// AnnualTMDBArtworkPair 保存从存量订阅/媒体服快照/整理历史中匹配到的标准 TMDB 竖版海报与横版背景图引用。
type AnnualTMDBArtworkPair struct {
	PosterRef   string // tmdb:/xxx.jpg (2:3 竖版)
	BackdropRef string // tmdb:/yyy.jpg (16:9 横版)
}

var (
	reNormTitleYear   = regexp.MustCompile(`\s*[\(（](?:19|20)\d{2}[\)）]\s*$`)
	reNormTitleSeason = regexp.MustCompile(`(?i)[\s·•:：\-_—(（\[【]*(?:第\s*[一二三四五六七八九十百零〇两0-9]+\s*[季部期篇]|season\s*\d{1,2}|s0?\d{1,2}|part\s*\d{1,2})[)）\]】]*\s*$`)
	reNormTitleNoise  = regexp.MustCompile(`[\s·•:：\-_—~～!！?？,，.。/\\'"“”‘’\[\]【】()（）]+`)
)

func normalizeDBArtworkTitleKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reNormTitleYear.ReplaceAllString(s, "")
	s = strings.ToLower(strings.TrimSpace(s))
	if norm := reNormTitleNoise.ReplaceAllString(s, ""); norm != "" {
		return norm
	}
	return s
}

func normalizeDBArtworkBaseTitleKey(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reNormTitleYear.ReplaceAllString(s, "")
	if stripped := strings.TrimSpace(reNormTitleSeason.ReplaceAllString(s, "")); stripped != "" {
		s = stripped
	}
	return normalizeDBArtworkTitleKey(s)
}

// LookupAnnualArtworkFallbacks 从本地 subscribe / subscribehistory / transferhistory / downloadhistory 中
// 为媒体服缺失封面的历史播放条目（如未刮出海报或已洗版删库条目）回补标准 TMDB 2:3 竖版海报与 16:9 横版背景。
func (d *DB) LookupAnnualArtworkFallbacks(ctx context.Context) map[string]AnnualTMDBArtworkPair {
	out := make(map[string]AnnualTMDBArtworkPair, 256)
	if d == nil {
		return out
	}
	qCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()

	putKey := func(k, p, b string, allowOverwritePoster bool) {
		if k == "" {
			return
		}
		cur := out[k]
		if p != "" && (cur.PosterRef == "" || allowOverwritePoster) {
			cur.PosterRef = p
		}
		if b != "" && cur.BackdropRef == "" {
			cur.BackdropRef = b
		}
		out[k] = cur
	}

	mergePair := func(title, posterRaw, backdropRaw string, highPriorityPoster bool) {
		p := ExtractTMDBPathFromImageRef(posterRaw)
		b := ExtractTMDBPathFromImageRef(backdropRaw)
		if p == "" && b == "" {
			return
		}
		exactKey := normalizeDBArtworkTitleKey(title)
		putKey(exactKey, p, b, highPriorityPoster)
		if baseKey := normalizeDBArtworkBaseTitleKey(title); baseKey != "" && baseKey != exactKey {
			putKey(baseKey, p, b, false)
		}
	}

	// 1. 优先读取 subscribe & subscribehistory（严格区分 2:3 poster 与 16:9 backdrop）
	for _, tbl := range []string{"subscribe", "subscribehistory"} {
		rows, err := d.Query(qCtx, "SELECT COALESCE(name, ''), COALESCE(poster, ''), COALESCE(backdrop, '') FROM "+tbl+" LIMIT 3000")
		if err != nil {
			continue
		}
		for rows.Next() {
			var name, poster, backdrop string
			if rows.Scan(&name, &poster, &backdrop) == nil {
				mergePair(name, poster, backdrop, true)
			}
		}
		rows.Close()
	}

	// 2. 补充 transferhistory（image 为 TMDB poster_path，不耦合 status 方言类型）
	if rows, err := d.Query(qCtx, "SELECT COALESCE(title, ''), COALESCE(image, '') FROM transferhistory WHERE image IS NOT NULL AND image != '' ORDER BY id DESC LIMIT 4000"); err == nil {
		for rows.Next() {
			var title, img string
			if rows.Scan(&title, &img) == nil {
				mergePair(title, img, "", false)
			}
		}
		rows.Close()
	}

	// 3. 补充 downloadhistory（poster 优先于 image）
	if rows, err := d.Query(qCtx, "SELECT COALESCE(title, ''), COALESCE(poster, ''), COALESCE(image, '') FROM downloadhistory WHERE (poster IS NOT NULL AND poster != '') OR (image IS NOT NULL AND image != '') ORDER BY id DESC LIMIT 3000"); err == nil {
		for rows.Next() {
			var title, poster, img string
			if rows.Scan(&title, &poster, &img) == nil {
				chosen := poster
				if strings.TrimSpace(chosen) == "" {
					chosen = img
				}
				mergePair(title, chosen, "", false)
			}
		}
		rows.Close()
	}
	return out
}
