package mediaserver

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ParseHTTPWebhook 解析 Emby / Jellyfin HTTP Webhook 请求：
// - POST application/json：直接解析 JSON 正文；
// - POST multipart/form-data 或 x-www-form-urlencoded：提取 data 字段 JSON；
// - GET 请求：按已知键名边界无损解析 RawQuery，绝不把片名/路径里的 '+' 变空格、绝不被 '&' 截断！
func ParseHTTPWebhook(r *http.Request) (*WebhookEvent, error) {
	source := strings.TrimSpace(r.URL.Query().Get("source"))
	if r.Method == http.MethodGet {
		ev, err := ParseEmbyGetRawQuery(r.URL.RawQuery)
		if err != nil {
			return nil, err
		}
		if ev != nil && source != "" {
			ev.ServerName = source
		}
		return ev, nil
	}

	ct := strings.ToLower(r.Header.Get("Content-Type"))

	// POST multipart/form-data：使用 MultipartReader 流式逐 part 读取，
	// 跳过 Plex >2MB thumb 等大二进制 part，同时兼容 Emby 4.8 带 filename 的文件型 data part。
	if strings.Contains(ct, "multipart/form-data") {
		mr, err := r.MultipartReader()
		if err != nil {
			return nil, err
		}
		const maxJSONPartBytes = 2 << 20
		for {
			part, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			name := strings.ToLower(strings.TrimSpace(part.FormName()))
			if name == "data" || name == "payload" {
				partData, rerr := io.ReadAll(io.LimitReader(part, maxJSONPartBytes+1))
				_ = part.Close()
				if rerr != nil {
					return nil, rerr
				}
				if len(partData) > maxJSONPartBytes {
					return nil, fmt.Errorf("webhook %s 字段超过 2MB 上限", name)
				}
				if len(strings.TrimSpace(string(partData))) > 0 {
					return parseWebhookJSON(partData, source)
				}
				continue
			}
			_, _ = io.Copy(io.Discard, part)
			_ = part.Close()
		}
		if r.URL.RawQuery != "" {
			ev, err := ParseEmbyGetRawQuery(r.URL.RawQuery)
			if err == nil && ev != nil && source != "" {
				ev.ServerName = source
			}
			return ev, err
		}
		return nil, nil
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
	if err != nil {
		return nil, err
	}

	// POST x-www-form-urlencoded 中的 data=<json> 或 payload=<json>
	if strings.Contains(ct, "application/x-www-form-urlencoded") {
		trimmed := strings.TrimSpace(string(body))
		if trimmed != "" {
			// 兼容误传 x-www-form-urlencoded Content-Type 但正文为原样 JSON 对象的请求
			if strings.HasPrefix(trimmed, "{") {
				return parseWebhookJSON([]byte(trimmed), source)
			}
			// 兼容 Emby ScripterX web:post 等直接拼接 <field>=<rawJSON>（未 URL 编码）的单字段表单
			if rawJSON, ok := extractUnencodedFormJSON(trimmed); ok {
				return parseWebhookJSON([]byte(rawJSON), source)
			}
			vals, err := url.ParseQuery(string(body))
			if err != nil {
				return nil, fmt.Errorf("解析 x-www-form-urlencoded webhook 表单失败: %w", err)
			}
			if data := vals.Get("data"); data != "" {
				return parseWebhookJSON([]byte(data), source)
			}
			if payload := vals.Get("payload"); payload != "" {
				return parseWebhookJSON([]byte(payload), source)
			}
			return nil, fmt.Errorf("webhook 表单缺少 data 或 payload 字段")
		}
	}
	// 默认按 POST JSON 解析
	if len(strings.TrimSpace(string(body))) > 0 {
		return parseWebhookJSON(body, source)
	}
	// 若 POST 空正文但携带 query 参数，兼容回退 GET 解析
	if r.URL.RawQuery != "" {
		ev, err := ParseEmbyGetRawQuery(r.URL.RawQuery)
		if err == nil && ev != nil && source != "" {
			ev.ServerName = source
		}
		return ev, err
	}
	return nil, nil
}

// extractUnencodedFormJSON 识别并提取未 URL 编码的单字段原样 JSON（如 Emby ScripterX web:post 的 data={...}）。
// 仅当表单为单个已知 JSON 字段（data 或 payload）且值以 '{' 开头并通过 json.Valid 校验时才原样提取，
// 以免破坏标准 URL 编码表单与多字段表单。
func extractUnencodedFormJSON(trimmedBody string) (string, bool) {
	eq := strings.IndexByte(trimmedBody, '=')
	if eq <= 0 {
		return "", false
	}
	field := strings.TrimSpace(trimmedBody[:eq])
	if field != "data" && field != "payload" {
		return "", false
	}
	candidate := strings.TrimSpace(trimmedBody[eq+1:])
	if !strings.HasPrefix(candidate, "{") || !json.Valid([]byte(candidate)) {
		return "", false
	}
	return candidate, true
}

// ParseEmbyGetRawQuery 无损解析 Emby GET Webhook RawQuery，
// 完整保留未编码 '+'（如 Disney+ / HDR10+）与路径/片名中的裸 '&'（如 Fast & Furious）。
func ParseEmbyGetRawQuery(rawQuery string) (*WebhookEvent, error) {
	if strings.TrimSpace(rawQuery) == "" {
		return nil, nil
	}
	knownKeys := map[string]bool{
		"token": true, "apikey": true, "source": true, "slug": true, "server": true,
		"event": true, "item_id": true, "itemid": true,
		"item_name": true, "itemname": true, "name": true,
		"item_path": true, "itempath": true, "path": true,
		"item_type": true, "itemtype": true, "media_type": true,
		"item_isvirtual": true, "year": true, "season_id": true, "episode_id": true, "mp_sync_del": true,
		"tmdb_id": true, "tmdbid": true, "user_name": true, "username": true,
		"server_name": true, "servername": true, "client": true,
		"device_name": true, "data": true,
	}

	rawMap := make(map[string]string)
	segments := strings.Split(rawQuery, "&")
	var currentKey string
	for _, seg := range segments {
		if eq := strings.IndexByte(seg, '='); eq > 0 {
			lk := strings.ToLower(seg[:eq])
			if knownKeys[lk] {
				currentKey = lk
				rawMap[currentKey] = seg[eq+1:]
				continue
			}
		}
		if currentKey != "" {
			rawMap[currentKey] += "&" + seg
		}
	}

	decodePreservingPlus := func(v string) string {
		if p, err := url.PathUnescape(v); err == nil {
			return p
		}
		return v
	}

	// 若 GET 携带 data=<json>
	if rawData, ok := rawMap["data"]; ok && strings.TrimSpace(rawData) != "" {
		decoded := decodePreservingPlus(rawData)
		return parseWebhookJSON([]byte(decoded), decodePreservingPlus(rawMap["source"]))
	}

	eventName := decodePreservingPlus(rawMap["event"])
	if eventName == "" {
		return nil, nil
	}
	itemName := firstNonEmpty(
		decodePreservingPlus(rawMap["item_name"]),
		decodePreservingPlus(rawMap["itemname"]),
		decodePreservingPlus(rawMap["name"]),
	)
	itemPath := firstNonEmpty(
		decodePreservingPlus(rawMap["item_path"]),
		decodePreservingPlus(rawMap["itempath"]),
		decodePreservingPlus(rawMap["path"]),
	)
	itemID := firstNonEmpty(
		decodePreservingPlus(rawMap["item_id"]),
		decodePreservingPlus(rawMap["itemid"]),
	)
	serverName := firstNonEmpty(
		decodePreservingPlus(rawMap["source"]),
		decodePreservingPlus(rawMap["server"]),
		decodePreservingPlus(rawMap["server_name"]),
		decodePreservingPlus(rawMap["servername"]),
		decodePreservingPlus(rawMap["slug"]),
	)

	rawAny := make(map[string]any, len(rawMap))
	for k, v := range rawMap {
		if k == "token" || k == "apikey" {
			continue // 绝不留存明文鉴权 token
		}
		rawAny[k] = decodePreservingPlus(v)
	}
	return &WebhookEvent{
		Channel:    ServerTypeEmby,
		ServerName: serverName,
		Event:      eventName,
		ItemID:     itemID,
		ItemName:   itemName,
		ItemPath:   itemPath,
		ItemType:   firstNonEmpty(decodePreservingPlus(rawMap["item_type"]), decodePreservingPlus(rawMap["itemtype"])),
		MediaType:  decodePreservingPlus(rawMap["media_type"]),
		TMDBID:     firstNonEmpty(decodePreservingPlus(rawMap["tmdb_id"]), decodePreservingPlus(rawMap["tmdbid"])),
		UserName:   firstNonEmpty(decodePreservingPlus(rawMap["user_name"]), decodePreservingPlus(rawMap["username"])),
		Client:     decodePreservingPlus(rawMap["client"]),
		DeviceName: decodePreservingPlus(rawMap["device_name"]),
		Raw:        rawAny,
	}, nil
}

func parseWebhookJSON(raw []byte, source string) (*WebhookEvent, error) {
	var msg map[string]any
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil, err
	}
	if len(msg) == 0 {
		return nil, nil
	}

	// Jellyfin 格式（NotificationType）
	if nt, ok := msg["NotificationType"].(string); ok && nt != "" {
		itemName := strFromMap(msg, "Name")
		seriesName := strFromMap(msg, "SeriesName")
		mediaType := strFromMap(msg, "ItemType")
		if seriesName != "" {
			if itemName == "" {
				itemName = seriesName
			} else if strings.EqualFold(mediaType, "Episode") && !strings.HasPrefix(itemName, seriesName) {
				itemName = fmt.Sprintf("%s %s", seriesName, itemName)
			}
		}
		ev := &WebhookEvent{
			Channel:    ServerTypeJellyfin,
			ServerName: firstNonEmpty(source, strFromMap(msg, "ServerName")),
			Event:      nt,
			ItemID:     strFromMap(msg, "ItemId"),
			ItemName:   itemName,
			MediaType:  mediaType,
			ItemPath:   firstNonEmpty(strFromMap(msg, "ItemPath"), strFromMap(msg, "Path"), strFromMap(msg, "FilePath")),
			TMDBID:     firstNonEmpty(lookupProviderIDAny(msg, "Provider_tmdb"), strFromMap(msg, "Provider_tmdb")),
			SeriesID:   firstNonEmpty(strFromMap(msg, "SeriesId"), strFromMap(msg, "SeriesID")),
			SeasonID:   firstNonEmpty(strFromMap(msg, "SeasonNumber"), strFromMap(msg, "SeasonNumber00"), strFromMap(msg, "SeasonId")),
			EpisodeID:  firstNonEmpty(strFromMap(msg, "EpisodeNumber"), strFromMap(msg, "EpisodeNumber00"), strFromMap(msg, "EpisodeId")),
			UserName:   strFromMap(msg, "NotificationUsername"),
			Client:     strFromMap(msg, "ClientName"),
			DeviceName: strFromMap(msg, "DeviceName"),
			Raw:        msg,
		}
		if ev.MediaType == "Episode" || ev.MediaType == "Series" || ev.MediaType == "Season" {
			ev.ItemType = "TV"
		} else {
			ev.ItemType = "MOV"
		}
		return ev, nil
	}

	// Emby 4.x 格式（Event + Item + Server + User + Session）
	if eventType, ok := msg["Event"].(string); ok && eventType != "" {
		ev := &WebhookEvent{
			Channel:    ServerTypeEmby,
			ServerName: source,
			Event:      eventType,
			Raw:        msg,
		}
		if srv, ok := msg["Server"].(map[string]any); ok && ev.ServerName == "" {
			ev.ServerName = strFromMap(srv, "Name")
		}
		if usr, ok := msg["User"].(map[string]any); ok {
			ev.UserName = strFromMap(usr, "Name")
		}
		if sess, ok := msg["Session"].(map[string]any); ok {
			ev.IP = strFromMap(sess, "RemoteEndPoint")
			ev.Client = strFromMap(sess, "Client")
			ev.DeviceName = strFromMap(sess, "DeviceName")
		}
		if item, ok := msg["Item"].(map[string]any); ok {
			ev.ItemID = strFromMap(item, "Id")
			ev.ItemPath = strFromMap(item, "Path")
			ev.MediaType = strFromMap(item, "Type")
			ev.SeriesID = strFromMap(item, "SeriesId")
			switch ev.MediaType {
			case "Episode", "Series", "Season":
				ev.ItemType = "TV"
				seriesName := strFromMap(item, "SeriesName")
				if seriesName != "" {
					ev.ItemName = fmt.Sprintf("%s %s", seriesName, strFromMap(item, "Name"))
				} else {
					ev.ItemName = strFromMap(item, "Name")
				}
			default:
				ev.ItemType = "MOV"
				ev.ItemName = strFromMap(item, "Name")
			}
			if pids, ok := item["ProviderIds"].(map[string]any); ok {
				ev.TMDBID = lookupProviderIDAny(pids, "Tmdb")
			}
		}
		return ev, nil
	}

	// Plex Webhook 格式（event + Metadata + Server + Account + Player）
	if eventType, ok := msg["event"].(string); ok && eventType != "" {
		ev := &WebhookEvent{
			Channel:    ServerTypePlex,
			ServerName: source,
			Event:      eventType,
			Raw:        msg,
		}
		if srv, ok := msg["Server"].(map[string]any); ok && ev.ServerName == "" {
			ev.ServerName = strFromMap(srv, "title")
		}
		if acc, ok := msg["Account"].(map[string]any); ok {
			ev.UserName = strFromMap(acc, "title")
		}
		if player, ok := msg["Player"].(map[string]any); ok {
			playerTitle := strFromMap(player, "title")
			ev.DeviceName = playerTitle
			ev.Client = playerTitle
			ev.IP = strFromMap(player, "publicAddress")
		}
		if md, ok := msg["Metadata"].(map[string]any); ok {
			ev.ItemID = strFromMap(md, "ratingKey")
			ev.ItemName = strFromMap(md, "title")
			ev.MediaType = strFromMap(md, "type")
			ev.SeasonID = strFromMap(md, "parentIndex")
			ev.EpisodeID = strFromMap(md, "index")
			switch strings.ToLower(strings.TrimSpace(ev.MediaType)) {
			case "episode", "show", "season":
				ev.ItemType = "TV"
				if gp := strFromMap(md, "grandparentTitle"); gp != "" && ev.ItemName != "" && !strings.HasPrefix(ev.ItemName, gp) {
					ev.ItemName = fmt.Sprintf("%s %s", gp, ev.ItemName)
				}
			case "track", "album", "artist":
				ev.ItemType = "AUD"
			default:
				if ev.MediaType != "" {
					ev.ItemType = "MOV"
				}
			}
			ev.TMDBID = extractPlexMetadataTMDB(md)
		}
		return ev, nil
	}
	return nil, nil
}

func extractPlexMetadataTMDB(md map[string]any) string {
	if md == nil {
		return ""
	}
	if guidList, ok := md["Guid"].([]any); ok {
		for _, g := range guidList {
			if gm, ok := g.(map[string]any); ok {
				if idStr := strFromMap(gm, "id"); idStr != "" {
					if m := rePlexGUIDTMDB.FindStringSubmatch(idStr); len(m) >= 2 {
						return m[1]
					}
				}
			}
		}
	}
	if primary := strFromMap(md, "guid"); primary != "" {
		if m := rePlexGUIDTMDB.FindStringSubmatch(primary); len(m) >= 2 {
			return m[1]
		}
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func strFromMap(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}
