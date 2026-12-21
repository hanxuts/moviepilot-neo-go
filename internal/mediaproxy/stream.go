package mediaproxy

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// handleVideoStream 处理 GET/HEAD (/emby)?/Videos/{id}/stream(\.\w+)? 与 original / Download：
// 1. 优先验签 query 中的 neo_sig，0 次回查 Emby API 直取 pick_code / file_size / container；
// 2. HEAD 命中精确 file_size 时按配置直接秒回 200 OK (精确 Content-Length + Accept-Ranges) 或 302；
// 3. GET 走 LinkCache (UA/IP 亲和) + singleflight 折叠并发 Range 风暴，<0.2ms 返回 302 Found。
func (p *Proxy) handleVideoStream(w http.ResponseWriter, r *http.Request, itemID string) {
	start := time.Now()
	q := r.URL.Query()
	neoSig := strings.TrimSpace(queryGetFold(q, "neo_sig"))
	reqMSID := NormalizeMediaSourceID(queryGetFold(q, "MediaSourceId"))

	var (
		storageSlug      string
		pickCode         string
		shareCode        string
		shareReceiveCode string
		remoteFileID     string
		cloudPath        string
		fileSize         int64
		container        string
		resolved         bool
	)

	// 极速通道 1：无状态 neo_sig 直通（0 次 Emby API 调用！）
	// 若客户端显式携带了 neo_sig 但验签失败或 item_id/media_source_id 绑定不匹配，
	// 严禁落入通道 2 内存缓存或通道 3 管理员代查，必须立即回源上游 Emby 鉴权。
	var fallbackErr string
	neoSigInvalid := false
	if neoSig != "" {
		if payload, err := VerifyNeoSig(p.cfg.SigningSecret, neoSig, time.Now()); err == nil {
			payloadMSID := NormalizeMediaSourceID(payload.MediaSourceID)
			switch {
			case payload.ItemID == "" || payload.ItemID != itemID:
				fallbackErr = fmt.Sprintf("neo_sig item_id mismatch: token=%q req=%q", payload.ItemID, itemID)
				neoSigInvalid = true
			case reqMSID != "" && payloadMSID != "" && payloadMSID != reqMSID:
				fallbackErr = fmt.Sprintf("neo_sig media_source_id mismatch: token=%q req=%q", payloadMSID, reqMSID)
				neoSigInvalid = true
			default:
				storageSlug = payload.StorageSlug
				pickCode = payload.PickCode
				shareCode = payload.ShareCode
				shareReceiveCode = payload.ShareReceiveCode
				remoteFileID = payload.RemoteFileID
				cloudPath = payload.CloudPath
				fileSize = payload.FileSize
				container = payload.Container
				resolved = true
				p.metrics.neoSigFastPath.Add(1)
			}
		} else {
			fallbackErr = err.Error()
			neoSigInvalid = true
		}
	}

	// 无 neo_sig 时仅允许已通过上游 Emby 鉴权的授权上下文使用通道 2（内存映射）与通道 3（服务端 MediaReader 代查）；
	// 未携带 Emby token 或 token 未经上游验证的请求直接回源上游 Emby 鉴权，杜绝匿名/伪造凭据绕过权限直取 302 或 HEAD 文件大小。
	authOK := false
	if !resolved && !neoSigInvalid {
		if reqTok := extractEmbyAuthToken(r); reqTok != "" && p.isVerifiedEmbyToken(reqTok) {
			authOK = true
		}
	}

	// 通道 2：命中内存 item/MediaSource 映射（依然 0 次 Emby API 调用）
	if !resolved && authOK {
		if m, ok := p.lookupSourceMapping(itemID, reqMSID); ok && !m.IsLiveTV {
			storageSlug = m.StorageSlug
			pickCode = m.PickCode
			shareCode = m.ShareCode
			shareReceiveCode = m.ShareReceiveCode
			remoteFileID = m.RemoteFileID
			cloudPath = m.CloudPath
			fileSize = m.FileSize
			container = m.Container
			resolved = true
		}
	}

	// 通道 3：极端兜底（第三方客户端跳过 PlaybackInfo 直接硬拼 stream URL），经 L0 MediaServerReader 查一次并缓存
	if !resolved && authOK && p.cfg.MediaReader != nil {
		meta, err := p.cfg.MediaReader.GetItemMeta(r.Context(), p.cfg.ServerName, itemID)
		if err != nil {
			if fallbackErr == "" {
				fallbackErr = err.Error()
			}
		} else if meta != nil && !meta.IsLiveTV && isStrmPath(meta.Path) {
			metaMSID := NormalizeMediaSourceID(meta.MediaSourceID)
			// 显式指定了 MediaSourceId 且与上游返回版本不一致时，禁止串播其他版本
			if reqMSID != "" && metaMSID != "" && metaMSID != reqMSID {
				fallbackErr = fmt.Sprintf("media_source_id mismatch: meta=%q req=%q", metaMSID, reqMSID)
			} else if rec, mi := p.resolveStrmAndMediaInfo(r.Context(), meta.Path); rec != nil {
				storageSlug = rec.StorageSlug
				pickCode = rec.PickCode
				shareCode = rec.ShareCode
				shareReceiveCode = rec.ShareReceiveCode
				remoteFileID = rec.RemoteFileID
				cloudPath = rec.CloudPath
				fileSize = rec.FileSize
				if mi != nil {
					if mi.FileSize > 0 {
						fileSize = mi.FileSize
					}
					container = mi.Container
				}
				resolved = true
				p.saveSourceMapping(itemSourceMapping{
					ItemID:           itemID,
					MediaSourceID:    NormalizeMediaSourceID(meta.MediaSourceID),
					StorageSlug:      storageSlug,
					PickCode:         pickCode,
					ShareCode:        shareCode,
					ShareReceiveCode: shareReceiveCode,
					RemoteFileID:     remoteFileID,
					CloudPath:        cloudPath,
					StrmPath:         rec.StrmPath,
					MediaRelPath:     rec.MediaRelPath,
					FileSize:         fileSize,
					Container:        container,
					UpdatedAt:        time.Now(),
				})
			}
		}
	}

	// 非 STRM 或无法解析为云盘文件 -> 透明透传给上游 Emby/Jellyfin（如本地直盘视频或 LiveTV）
	if !resolved || (pickCode == "" && remoteFileID == "" && cloudPath == "") {
		if p.cfg.Logger != nil && fallbackErr != "" {
			p.cfg.Logger.WarnContext(r.Context(), "Neo-Warp 302 令牌或媒体信息解析失败，已回源降级透传至上游媒体服",
				"item_id", itemID, "reason", "fallback_upstream", "error", fallbackErr)
		}
		p.reverseProxy.ServeHTTP(w, r)
		return
	}
	if storageSlug == "" {
		storageSlug = p.cfg.DefaultStorage
	}

	// HEAD 探头优化：命中精确 file_size 且配置 HeadDirect302=false 时直接秒回 200 OK，零击穿 115 与 Emby
	if r.Method == http.MethodHead && fileSize > 0 && !p.cfg.HeadDirect302 {
		p.metrics.headFastHandled.Add(1)
		w.Header().Set("Content-Type", mimeForContainer(container))
		w.Header().Set("Content-Length", strconv.FormatInt(fileSize, 10))
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Neo-Warp-Head", "FAST-200")
		w.WriteHeader(http.StatusOK)
		return
	}

	ipBucket := p.linkCache.ResolveIPBucket(r)
	clientIP := p.linkCache.ResolvePlaybackClientIP(r)
	deviceID := ExtractEmbyDeviceID(r)
	link, fromCache, err := p.linkCache.GetOrResolve(r.Context(), domain.CloudLinkRequest{
		StorageSlug:      storageSlug,
		PickCode:         pickCode,
		CloudPath:        cloudPath,
		ShareCode:        shareCode,
		ShareReceiveCode: shareReceiveCode,
		RemoteFileID:     remoteFileID,
		UserAgent:        r.Header.Get("User-Agent"),
		ClientIP:         clientIP,
		DeviceID:         deviceID,
		Priority:         domain.QoSP0Realtime,
	}, ipBucket)
	if err != nil {
		if p.cfg.Logger != nil {
			p.cfg.Logger.WarnContext(r.Context(), "Neo-Warp 302 重定向解析云端直链失败",
				"item_id", itemID, "storage", storageSlug, "pick_code", pickCode,
				"reason", "resolve_failed", "span_ms", time.Since(start).Milliseconds(), "error", err.Error())
		}
		http.Error(w, "failed to resolve cloud direct link", http.StatusBadGateway)
		return
	}

	if r.Method == http.MethodHead {
		p.metrics.headFastHandled.Add(1)
	}
	latencyUs := time.Since(start).Microseconds()
	p.metrics.redirect302Total.Add(1)
	p.metrics.redirectLatencyUsSum.Add(latencyUs)

	if fromCache {
		w.Header().Set("X-Neo-Warp-Cache", "HIT")
		if p.cfg.Logger != nil {
			p.cfg.Logger.DebugContext(r.Context(), "Neo-Warp 302 直链缓存命中",
				"item_id", itemID, "storage", storageSlug, "pick_code", pickCode, "cache", "HIT", "span_ms", latencyUs/1000)
		}
	} else {
		w.Header().Set("X-Neo-Warp-Cache", "MISS")
		if p.cfg.Logger != nil {
			// 记录 302 直链回源签发日志（按 NeoLog 规则同步写入 mediaproxy 与 all）
			p.cfg.Logger.InfoContext(r.Context(), "Neo-Warp 302 直链回源签发成功",
				"item_id", itemID, "storage", storageSlug, "pick_code", pickCode, "cache", "MISS", "span_ms", latencyUs/1000)
		}
	}
	if link.MultiPlaybackCopy {
		w.Header().Set("X-Neo-Warp-MultiPlayback", "COPY")
	}
	w.Header().Set("X-Neo-Warp-Latency-Us", fmt.Sprintf("%d", latencyUs))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", link.URL)
	w.WriteHeader(http.StatusFound)
}

func mimeForContainer(container string) string {
	switch strings.ToLower(strings.TrimPrefix(container, ".")) {
	case "mp4", "m4v":
		return "video/mp4"
	case "webm":
		return "video/webm"
	case "ts", "m2ts":
		return "video/mp2t"
	default:
		return "video/x-matroska"
	}
}

// ============================
// 两级智能预热（详情页 T-3s + 播放进度 T-180s）
// ============================

func (p *Proxy) triggerPrewarmRecord(rec *domain.StrmRecord, ua, ipBucket, clientIP, deviceID, stage string) {
	if rec == nil || p.cfg.CloudResolver == nil {
		return
	}
	dedupKey := stage + "|" + rec.StorageSlug + "|" + rec.PickCode + "|" + rec.ShareCode + ":" + rec.RemoteFileID + "|" + normalizeUA(ua) + "|" + strings.TrimSpace(clientIP) + "|" + strings.TrimSpace(deviceID)
	if !p.allowPrewarm(dedupKey) {
		return
	}
	if stage == "detail" {
		p.metrics.prewarmDetailCount.Add(1)
	} else {
		p.metrics.prewarmProgressCount.Add(1)
	}

	effClientIP := strings.TrimSpace(clientIP)
	if effClientIP == "" {
		effClientIP = ipBucket
	}
	effDeviceID := strings.TrimSpace(deviceID)
	go func(rc domain.StrmRecord) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _, err := p.linkCache.GetOrResolve(ctx, domain.CloudLinkRequest{
			StorageSlug:      rc.StorageSlug,
			PickCode:         rc.PickCode,
			CloudPath:        rc.CloudPath,
			ShareCode:        rc.ShareCode,
			ShareReceiveCode: rc.ShareReceiveCode,
			RemoteFileID:     rc.RemoteFileID,
			UserAgent:        ua,
			ClientIP:         effClientIP,
			DeviceID:         effDeviceID,
			Priority:         domain.QoSP0Realtime,
			IsPrewarm:        true,
		}, ipBucket)
		if err != nil && p.cfg.Logger != nil {
			p.cfg.Logger.WarnContext(ctx, "Neo-Warp 智能预热解析直链失败",
				"mode", stage, "storage", rc.StorageSlug, "pick_code", rc.PickCode,
				"reason", "prewarm_failed", "error", err.Error())
		}
	}(*rec)
}

func (p *Proxy) triggerPrewarmNextEpisodes(itemID, ua, ipBucket, clientIP, deviceID, stage string, knownSeries bool) {
	if p.cfg.MediaReader == nil || p.cfg.CloudResolver == nil || itemID == "" {
		return
	}
	dedupKey := "next|" + stage + "|" + itemID + "|" + normalizeUA(ua) + "|" + strings.TrimSpace(clientIP) + "|" + strings.TrimSpace(deviceID)
	if !p.allowPrewarm(dedupKey) {
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		// 非剧集详情页（如播放进度上报）先核验条目是否属于剧集（具备 SeriesID），
		// 避免对电影等非剧集条目调用 Emby /Shows/{id}/Episodes 触发 404 WARN。
		if !knownSeries {
			if meta, merr := p.cfg.MediaReader.GetItemMeta(ctx, p.cfg.ServerName, itemID); merr == nil && meta != nil {
				if strings.TrimSpace(meta.SeriesID) == "" {
					return
				}
			}
		}
		nextEps, err := p.cfg.MediaReader.GetNextEpisodes(ctx, p.cfg.ServerName, itemID, p.cfg.PrewarmEpisodesAhead)
		if err != nil {
			if p.cfg.Logger != nil {
				if strings.Contains(err.Error(), "HTTP 404") {
					p.cfg.Logger.DebugContext(ctx, "Neo-Warp 预热跳过无后续剧集条目（上游返回 404）",
						"mode", stage, "item_id", itemID, "error", err.Error())
				} else {
					p.cfg.Logger.WarnContext(ctx, "Neo-Warp 预热拉取后续剧集失败",
						"mode", stage, "item_id", itemID, "reason", "prewarm_next_failed", "error", err.Error())
				}
			}
			return
		}
		if len(nextEps) == 0 {
			return
		}
		for _, ep := range nextEps {
			if !isStrmPath(ep.Path) {
				continue
			}
			rec, _ := p.resolveStrmAndMediaInfo(ctx, ep.Path)
			if rec == nil {
				continue
			}
			p.saveSourceMapping(itemSourceMapping{
				ItemID:           ep.ItemID,
				MediaSourceID:    NormalizeMediaSourceID(ep.MediaSourceID),
				ItemType:         "Episode",
				SeriesID:         ep.SeriesID,
				StorageSlug:      rec.StorageSlug,
				PickCode:         rec.PickCode,
				ShareCode:        rec.ShareCode,
				ShareReceiveCode: rec.ShareReceiveCode,
				RemoteFileID:     rec.RemoteFileID,
				CloudPath:        rec.CloudPath,
				StrmPath:         rec.StrmPath,
				MediaRelPath:     rec.MediaRelPath,
				FileSize:         rec.FileSize,
				Container:        ep.Container,
				RuntimeTicks:     ep.RuntimeTicks,
				UpdatedAt:        time.Now(),
			})
			p.triggerPrewarmRecord(rec, ua, ipBucket, clientIP, deviceID, stage)
		}
	}()
}

// allowPrewarm 执行 5 分钟去重窗口（自动过期清理 + 有界上限防长跑内存泄漏）+ 每分钟最大预热配额护栏。
func (p *Proxy) allowPrewarm(key string) bool {
	now := time.Now()
	p.prewarmMu.Lock()
	defer p.prewarmMu.Unlock()

	if last, ok := p.prewarmSeen[key]; ok && now.Sub(last) < 5*time.Minute {
		return false
	}
	// 清理已超过 5 分钟去重窗口的条目，并强制有界上限
	seenCutoff := now.Add(-5 * time.Minute)
	if len(p.prewarmSeen) >= maxPrewarmSeen/2 {
		for k, ts := range p.prewarmSeen {
			if ts.Before(seenCutoff) {
				delete(p.prewarmSeen, k)
			}
		}
	}
	for len(p.prewarmSeen) >= maxPrewarmSeen {
		var oldestKey string
		var oldestTS time.Time
		first := true
		for k, ts := range p.prewarmSeen {
			if first || ts.Before(oldestTS) {
				oldestKey = k
				oldestTS = ts
				first = false
			}
		}
		if oldestKey == "" {
			break
		}
		delete(p.prewarmSeen, oldestKey)
	}

	// 滑动 1 分钟窗口限流
	cutoff := now.Add(-1 * time.Minute)
	kept := p.prewarmTimes[:0]
	for _, ts := range p.prewarmTimes {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	p.prewarmTimes = kept
	if len(p.prewarmTimes) >= p.cfg.PrewarmMaxPerMinute {
		return false
	}
	p.prewarmSeen[key] = now
	p.prewarmTimes = append(p.prewarmTimes, now)
	return true
}
