package cloud115

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const defaultNatsortFilesURL = "https://aps.115.com/natsort/files.php"

// shouldFallbackToCookieRead 判断 OpenAPI 失败时是否应无缝回退至健康的多端 Cookie 通道执行只读列目录/查项。
func (c *Client) shouldFallbackToCookieRead(err error) bool {
	if err == nil || c.channelPriority() == PriorityOpenAPIOnly || !c.HasHealthyCookieChannel() {
		return false
	}
	if errors.Is(err, ErrNotAuthenticated) || errors.Is(err, ErrCloudGuardTripped) || errors.Is(err, ErrCloudGuardFrozen) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "40140125") ||
		strings.Contains(msg, "40140126") ||
		strings.Contains(msg, "40140123") ||
		strings.Contains(msg, "40140119") ||
		strings.Contains(msg, "40140120") ||
		strings.Contains(msg, "access_token") ||
		strings.Contains(msg, "refresh_token")
}

func (c *Client) cookieNatsortEndpoint() string {
	base := strings.TrimRight(strings.TrimSpace(c.cfg.WebAPIBaseURL), "/")
	if base == "" || strings.EqualFold(base, DefaultWebAPIBaseURL) {
		return defaultNatsortFilesURL
	}
	return base + "/natsort/files.php"
}

type cookieFilesResp struct {
	State   flexBool        `json:"state"`
	ErrNo   flexInt64       `json:"errNo"`
	Errno   flexInt64       `json:"errno"`
	Code    flexInt64       `json:"code"`
	Error   string          `json:"error"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (r *cookieFilesResp) errCode() int64 {
	if r.ErrNo != 0 {
		return int64(r.ErrNo)
	}
	if r.Errno != 0 {
		return int64(r.Errno)
	}
	return int64(r.Code)
}

func (r *cookieFilesResp) errMsg() string {
	return firstNonEmptyTip(r.Error, r.Message, "115 Cookie 列目录接口返回错误")
}

type cookieFileEntry struct {
	FID flexString `json:"fid"` // 文件 ID（目录为空）
	CID flexString `json:"cid"` // 目录时为自身 ID，文件时为父目录 ID
	PID flexString `json:"pid"` // 目录时为父目录 ID
	N   string     `json:"n"`   // 文件/目录名
	S   any        `json:"s"`   // 文件大小
	PC  string     `json:"pc"`  // pick_code
	SHA string     `json:"sha"` // sha1
	ICO string     `json:"ico"` // 扩展名
	TE  any        `json:"te"`  // 修改时间戳
	T   any        `json:"t"`   // 兼容时间戳
}

func (c *Client) fetchCookieDirPage(ctx context.Context, priority domain.QoSPriority, ck *CookieCredential, endpoint string, q url.Values) (*cookieFilesResp, error) {
	if err := c.qos.Acquire(ctx, priority, BucketAPI); err != nil {
		return nil, err
	}
	reqURL := endpoint
	if len(q) > 0 {
		reqURL += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Cookie", ck.Cookie)
	req.Header.Set("User-Agent", DefaultOpenAPIUA)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusTooManyRequests {
		c.qos.CoolChannel("cookie:"+ck.ID, c.cfg.GuardCooldown)
		return nil, ErrCloudGuardTripped
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cloud115 cookie files HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, err
	}
	var parsed cookieFilesResp
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("cloud115 cookie files 响应非 JSON: %w", err)
	}
	return &parsed, nil
}

// listDirCookieUncached 通过 115 多端 Cookie（含 TV/Web/Android/小程序）分页列出目录直属子项。
// 遇到 115 排序切换码 20130827 或非 Web 端受限码 99 时，自动透明切换至 aps.115.com/natsort/files.php。
func (c *Client) listDirCookieUncached(ctx context.Context, priority domain.QoSPriority, cid string, normDir string, maxItems int) ([]FileItem, error) {
	ck, ok := c.pickCookieHealthy()
	if !ok {
		return nil, ErrChannelUnavailable
	}
	base := strings.TrimRight(strings.TrimSpace(c.cfg.WebAPIBaseURL), "/")
	if base == "" {
		base = DefaultWebAPIBaseURL
	}
	primaryURL := base + "/files"
	natsortURL := c.cookieNatsortEndpoint()
	useNatsort := false

	var all []FileItem
	offset := 0
	for {
		pageLimit := 1000
		if maxItems > 0 {
			remain := maxItems - len(all)
			if remain <= 0 {
				break
			}
			if remain < pageLimit {
				pageLimit = remain
			}
		}

		buildQuery := func(natsort bool) url.Values {
			q := url.Values{}
			q.Set("aid", "1")
			q.Set("cid", cid)
			if natsort {
				q.Set("o", "file_name")
				q.Set("asc", "1")
			} else {
				q.Set("o", "user_ptime")
				q.Set("asc", "0")
			}
			q.Set("offset", strconv.Itoa(offset))
			q.Set("show_dir", "1")
			q.Set("limit", strconv.Itoa(pageLimit))
			q.Set("snap", "0")
			q.Set("record_open_time", "1")
			q.Set("format", "json")
			q.Set("fc_mix", "0")
			return q
		}

		endpoint := primaryURL
		if useNatsort {
			endpoint = natsortURL
		}
		parsed, err := c.fetchCookieDirPage(ctx, priority, ck, endpoint, buildQuery(useNatsort))
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrStorageQuery, err)
		}
		if !bool(parsed.State) {
			code := parsed.errCode()
			// 20130827：115 要求切换到 natsort/files.php；99：非 Web 端 Cookie 在 webapi 受限时回退 natsort
			if !useNatsort && (code == 20130827 || code == 99) {
				useNatsort = true
				parsed, err = c.fetchCookieDirPage(ctx, priority, ck, natsortURL, buildQuery(true))
				if err != nil {
					return nil, fmt.Errorf("%w: %v", ErrStorageQuery, err)
				}
			}
			if !bool(parsed.State) {
				finalCode := parsed.errCode()
				finalMsg := parsed.errMsg()
				codeStr := strconv.FormatInt(finalCode, 10)
				if isCookieAuthExpiredCode(codeStr, finalMsg) {
					c.RecordCookieAuthExpired(ctx, codeStr, finalMsg)
					return nil, fmt.Errorf("%w: %w (code=%d msg=%s)", ErrStorageQuery, ErrCookieAuthExpired, finalCode, finalMsg)
				}
				return nil, fmt.Errorf("%w: cloud115 cookie files 业务错误 code=%d msg=%s", ErrStorageQuery, finalCode, finalMsg)
			}
		}
		c.RecordCookieAuthSuccess()

		trimmed := strings.TrimSpace(string(parsed.Data))
		if trimmed == "" || trimmed == "null" || trimmed == "{}" || trimmed == "[]" {
			break
		}
		var entries []cookieFileEntry
		if err := json.Unmarshal(parsed.Data, &entries); err != nil {
			return nil, fmt.Errorf("%w: 解析 115 Cookie 目录条目失败: %v", ErrStorageQuery, err)
		}
		if len(entries) == 0 {
			break
		}

		for _, entry := range entries {
			name := strings.TrimSpace(entry.N)
			if name == "" {
				continue
			}
			fid := strings.TrimSpace(entry.FID.String())
			isDir := fid == ""
			fileID := fid
			parentID := cid
			if isDir {
				fileID = strings.TrimSpace(entry.CID.String())
				if p := strings.TrimSpace(entry.PID.String()); p != "" {
					parentID = p
				}
			}
			if fileID == "" {
				continue
			}
			childPath := path.Join(normDir, name)
			ext := strings.TrimSpace(entry.ICO)
			if !isDir && ext == "" {
				ext = strings.TrimPrefix(path.Ext(name), ".")
			}
			modTime := parseAnyInt64(entry.TE)
			if modTime <= 0 {
				modTime = parseAnyInt64(entry.T)
			}
			all = append(all, FileItem{
				Storage:    c.cfg.StorageSlug,
				FileID:     fileID,
				ParentCID:  parentID,
				PickCode:   strings.TrimSpace(entry.PC),
				Name:       name,
				Path:       normalizeCloudPath(childPath, isDir),
				Size:       parseAnyInt64(entry.S),
				SHA1:       strings.TrimSpace(entry.SHA),
				IsDir:      isDir,
				Extension:  ext,
				ModifyTime: modTime,
			})
		}

		if len(entries) < pageLimit {
			break
		}
		offset += len(entries)
	}
	return all, nil
}

// getItemStrictCookie 通过 Cookie 通道解析任意 115 云端路径（优先 /files/getid，未命中或文件场景自动逐层向下查项）。
func (c *Client) getItemStrictCookie(ctx context.Context, norm string) (*FileItem, error) {
	if norm == "/" || norm == "" {
		return &FileItem{
			Storage:    c.cfg.StorageSlug,
			FileID:     "0",
			ParentCID:  "0",
			Name:       "/",
			Path:       "/",
			IsDir:      true,
			ModifyTime: time.Now().Unix(),
		}, nil
	}
	ck, ok := c.pickCookieHealthy()
	if !ok {
		return nil, fmt.Errorf("%w: %v", ErrStorageQuery, ErrChannelUnavailable)
	}

	// 1. 优先尝试 /files/getid 快速解析目录 ID（单次请求，零逐层遍历）
	base := strings.TrimRight(strings.TrimSpace(c.cfg.WebAPIBaseURL), "/")
	if base == "" {
		base = DefaultWebAPIBaseURL
	}
	if err := c.qos.Acquire(ctx, domain.QoSP1Transfer, BucketAPI); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStorageQuery, err)
	}
	q := url.Values{}
	q.Set("path", norm)
	req, rerr := http.NewRequestWithContext(ctx, http.MethodGet, base+"/files/getid?"+q.Encode(), nil)
	if rerr == nil {
		req.Header.Set("Cookie", ck.Cookie)
		req.Header.Set("User-Agent", DefaultOpenAPIUA)
		if resp, derr := c.httpClient.Do(req); derr == nil {
			raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			switch resp.StatusCode {
			case http.StatusTooManyRequests:
				c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
				return nil, fmt.Errorf("%w: %w", ErrStorageQuery, ErrCloudGuardTripped)
			case http.StatusUnauthorized:
				c.RecordCookieAuthExpired(ctx, "401", "HTTP 401")
				return nil, fmt.Errorf("%w: %w", ErrStorageQuery, ErrCookieAuthExpired)
			case http.StatusForbidden:
				return nil, fmt.Errorf("%w: cloud115 /files/getid HTTP 403", ErrStorageQuery)
			case http.StatusOK:
				var parsed struct {
					State   flexBool   `json:"state"`
					ID      flexString `json:"id"`
					ErrNo   flexInt64  `json:"errNo"`
					Errno   flexInt64  `json:"errno"`
					Code    flexInt64  `json:"code"`
					Error   string     `json:"error"`
					Message string     `json:"message"`
				}
				if json.Unmarshal(raw, &parsed) == nil {
					if bool(parsed.State) {
						c.RecordCookieAuthSuccess()
						if id := strings.TrimSpace(parsed.ID.String()); id != "" && id != "0" {
							item := &FileItem{
								Storage: c.cfg.StorageSlug,
								FileID:  id,
								Name:    path.Base(norm),
								Path:    normalizeCloudPath(norm, true),
								IsDir:   true,
							}
							c.putCachedFolder(item)
							return item, nil
						}
					} else {
						code := int64(parsed.ErrNo)
						if code == 0 {
							code = int64(parsed.Errno)
						}
						if code == 0 {
							code = int64(parsed.Code)
						}
						codeStr := ""
						if code != 0 {
							codeStr = strconv.FormatInt(code, 10)
						}
						msg := firstNonEmptyTip(parsed.Error, parsed.Message, "")
						if isCookieAuthExpiredCode(codeStr, msg) {
							c.RecordCookieAuthExpired(ctx, codeStr, msg)
							return nil, fmt.Errorf("%w: %w (code=%d msg=%s)", ErrStorageQuery, ErrCookieAuthExpired, code, msg)
						}
						if isCookieRateLimitCode(codeStr, msg) {
							c.qos.CoolChannel("cookie:"+ck.ID, c.maxGuardCooldown())
							return nil, fmt.Errorf("%w: %w", ErrStorageQuery, ErrCloudGuardTripped)
						}
					}
				}
			}
		} else if ctx.Err() != nil {
			return nil, fmt.Errorf("%w: %w", ErrStorageQuery, ctx.Err())
		}
	}

	// 2. 回退按路径段逐级走 listDirCookieUncached 精确匹配（兼容文件与非 web 端 Cookie）
	segs := strings.Split(strings.Trim(norm, "/"), "/")
	curCID := "0"
	curPath := "/"
	for i, seg := range segs {
		if seg == "" {
			continue
		}
		children, err := c.listDirCookieUncached(ctx, domain.QoSP1Transfer, curCID, curPath, 0)
		if err != nil {
			return nil, err
		}
		var matched *FileItem
		for idx := range children {
			if children[idx].Name == seg {
				cp := children[idx]
				matched = &cp
				break
			}
		}
		if matched == nil {
			c.invalidateFolderCache(norm)
			return nil, nil
		}
		if matched.IsDir {
			c.putCachedFolder(matched)
		}
		if i == len(segs)-1 {
			return matched, nil
		}
		if !matched.IsDir {
			return nil, nil
		}
		curCID = matched.FileID
		curPath = matched.Path
	}
	return nil, nil
}
