package cloud115

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// TestBatchH05_LOOP2_03_CredentialChangesInvalidateAllDependentCaches 验证 LOOP2-03：
// UpdateCookies / UpdateOpenAPI / SyncCredentials(变更) / ClearCookie 均必须统一失效 accountCache、linkCache 与 folderCache；
// SyncCredentials 无凭据变更重复同步时不误清空 linkCache/folderCache。
func TestBatchH05_LOOP2_03_CredentialChangesInvalidateAllDependentCaches(t *testing.T) {
	cli := NewClient(Config{
		StorageSlug: "u115",
		Cookies:     []CookieCredential{{ID: "ck-1", App: AppWeb, Cookie: "UID=1001_A1_1700000000; CID=cid_old; SEID=seid_old"}},
		OpenAPI:     OpenAPICredential{AppID: "app-1", AccessToken: "tok-old", RefreshToken: "ref-old"},
	})
	defer cli.Close()

	seedCaches := func() {
		cli.usageMu.Lock()
		cli.accountCache = &AccountInfo{UserID: "1001", UserName: "demo-user"}
		cli.usageCache = &StorageUsage{Total: 1024}
		cli.usageCachedTo = time.Now().Add(10 * time.Minute)
		cli.usageMu.Unlock()

		cli.linkMu.Lock()
		cli.linkCache["pc_old|ua"] = cachedDirectLink{
			link:      domain.CloudDirectLink{URL: "https://cdn.example.test/old", ExpiresAt: time.Now().Add(time.Hour)},
			refreshAt: time.Now().Add(30 * time.Minute),
		}
		cli.linkMu.Unlock()

		cli.putCachedFolder(&FileItem{
			Storage: "u115",
			FileID:  "cid-old",
			Name:    "Movies",
			Path:    "/Movies/",
			IsDir:   true,
		})
	}

	assertAllCleared := func(step string) {
		t.Helper()
		cli.usageMu.RLock()
		hasAccount := cli.accountCache != nil || cli.usageCache != nil
		cli.usageMu.RUnlock()
		if hasAccount {
			t.Fatalf("%s 后 accountCache/usageCache 未清空", step)
		}
		cli.linkMu.RLock()
		linkN := len(cli.linkCache)
		cli.linkMu.RUnlock()
		if linkN != 0 {
			t.Fatalf("%s 后 linkCache 未清空: len=%d", step, linkN)
		}
		cli.folderMu.RLock()
		folderN := len(cli.folderCache)
		cli.folderMu.RUnlock()
		if folderN != 0 {
			t.Fatalf("%s 后 folderCache 未清空: len=%d", step, folderN)
		}
	}

	// 1. UpdateCookies（含修复漏调 invalidateAccountCache）
	seedCaches()
	cli.UpdateCookies([]CookieCredential{{ID: "ck-1", App: AppWeb, Cookie: "UID=2002_A1_1700000001; CID=cid_new; SEID=seid_new"}})
	assertAllCleared("UpdateCookies")

	// 2. UpdateOpenAPI
	seedCaches()
	cli.UpdateOpenAPI(OpenAPICredential{AppID: "app-1", AccessToken: "tok-new", RefreshToken: "ref-new"})
	assertAllCleared("UpdateOpenAPI")

	// 3. SyncCredentials 无变更时保留 linkCache / folderCache
	seedCaches()
	cli.SyncCredentials(
		[]CookieCredential{{ID: "ck-1", App: AppWeb, Cookie: "UID=2002_A1_1700000001; CID=cid_new; SEID=seid_new"}},
		&OpenAPICredential{AppID: "app-1", AccessToken: "tok-new", RefreshToken: "ref-new"},
	)
	cli.linkMu.RLock()
	keptLinkN := len(cli.linkCache)
	cli.linkMu.RUnlock()
	cli.folderMu.RLock()
	keptFolderN := len(cli.folderCache)
	cli.folderMu.RUnlock()
	if keptLinkN == 0 || keptFolderN == 0 {
		t.Fatalf("SyncCredentials 无凭据变更时不应误清 linkCache/folderCache: links=%d folders=%d", keptLinkN, keptFolderN)
	}

	// 4. SyncCredentials 发生凭据变更时全清
	seedCaches()
	cli.SyncCredentials(
		[]CookieCredential{{ID: "ck-1", App: AppWeb, Cookie: "UID=3003_A1_1700000002; CID=cid_3; SEID=seid_3"}},
		&OpenAPICredential{AppID: "app-1", AccessToken: "tok-3", RefreshToken: "ref-3"},
	)
	assertAllCleared("SyncCredentials(changed)")

	// 5. ClearCookie
	seedCaches()
	if _, err := cli.ClearCookie(AppWeb); err != nil {
		t.Fatalf("ClearCookie 失败: %v", err)
	}
	assertAllCleared("ClearCookie")
}

// TestBatchH05_LOOP8_01_LifeEventSameDayResumePreservesNewEvents 验证 LOOP8-01：
// 同日分页截断续传追平 cursor 时，严禁将游标用 now-60 越过 Round 1 捕获顶部时间 capturedMaxTS，
// 从而在 Round 3 完整补拉 Round 1..2 之间新产生的事件而不遗漏。
func TestBatchH05_LOOP8_01_LifeEventSameDayResumePreservesNewEvents(t *testing.T) {
	ctx := context.Background()
	dayBase := time.Date(2026, 12, 20, 10, 0, 0, 0, cloud115CST).Unix()
	initialCursor := dayBase
	const totalInitial = 1900 // 超过 lifeEventMaxPages(10) 首轮 1864 条，必然截断

	var (
		mu       sync.Mutex
		events   = make([]map[string]any, 0, totalInitial+1)
		curNowTS = dayBase + 3000
	)
	// 倒序排列：最新在下标 0（update_time 从 dayBase+1900 递减到 dayBase+1）
	for i := totalInitial; i >= 1; i-- {
		events = append(events, map[string]any{
			"id":          fmt.Sprintf("ev-%d", i),
			"type":        lifeTypeUploadFile,
			"file_id":     fmt.Sprintf("fid-%d", i),
			"parent_id":   "0",
			"file_name":   fmt.Sprintf("Movie.%04d.mkv", i),
			"pick_code":   fmt.Sprintf("pc-%d", i),
			"file_size":   1024,
			"is_dir":      1,
			"update_time": dayBase + int64(i),
		})
	}
	r1TopTS := dayBase + int64(totalInitial)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/behavior/detail" {
			http.NotFound(w, r)
			return
		}
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 64
		}
		mu.Lock()
		snap := append([]map[string]any(nil), events...)
		mu.Unlock()

		var page []map[string]any
		if offset < len(snap) {
			end := offset + limit
			if end > len(snap) {
				end = len(snap)
			}
			page = snap[offset:end]
		}
		nextPage := offset+len(page) < len(snap)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state": true,
			"data": map[string]any{
				"count":     len(snap),
				"next_page": nextPage,
				"list":      page,
			},
		})
	}))
	defer srv.Close()

	store := NewMemoryTreeStore()
	if err := store.SetCursor(ctx, "u115", initialCursor); err != nil {
		t.Fatal(err)
	}
	cli := NewClient(Config{
		StorageSlug:   "u115",
		WebAPIBaseURL: srv.URL,
		APIQPS:        1000,
		Cookies:       []CookieCredential{{ID: "ck-life", App: AppWeb, Cookie: "UID=1001_A1_1700000000; CID=cid_demo; SEID=seid_demo"}},
		TreeStore:     store,
	})
	defer cli.Close()

	syncer := NewTreeSynchronizer(cli, nil)
	syncer.nowFunc = func() time.Time {
		mu.Lock()
		ts := curNowTS
		mu.Unlock()
		return time.Unix(ts, 0).In(cloud115CST)
	}

	// Round 1：触发同日分页截断，暂存缓冲且保持旧游标
	res1, err := syncer.SyncIncremental(ctx)
	if err != nil {
		t.Fatalf("Round 1 失败: %v", err)
	}
	if res1.Cursor != initialCursor || len(res1.Changes) != 0 {
		t.Fatalf("Round 1 截断时应保持旧游标且不提前回放: cursor=%d changes=%d", res1.Cursor, len(res1.Changes))
	}

	// Round 1..2 之间：在顶部插入新事件，并将时钟推进使 newEventTS < now - 60（仍在同一天）
	newEventTS := r1TopTS + 120
	mu.Lock()
	newEv := map[string]any{
		"id":          "ev-new-between-r1-r2",
		"type":        lifeTypeUploadFile,
		"file_id":     "fid-new-between-r1-r2",
		"parent_id":   "0",
		"file_name":   "FreshUpload.2026.mkv",
		"pick_code":   "pc-fresh-new",
		"file_size":   4096,
		"is_dir":      1,
		"update_time": newEventTS,
	}
	events = append([]map[string]any{newEv}, events...)
	curNowTS = newEventTS + 300 // now - 60 = newEventTS + 240 > newEventTS
	mu.Unlock()

	// Round 2：同日续传追平至 cursor，必须止步于 r1TopTS，严禁跳过 newEventTS
	res2, err := syncer.SyncIncremental(ctx)
	if err != nil {
		t.Fatalf("Round 2 失败: %v", err)
	}
	if res2.Cursor != r1TopTS {
		t.Fatalf("LOOP8-01: 同日续传完成时游标应止步于 capturedMaxTS=%d，不得推进越过新事件(newEventTS=%d)，实际=%d",
			r1TopTS, newEventTS, res2.Cursor)
	}
	if len(res2.Changes) != totalInitial {
		t.Fatalf("Round 2 期望正序回放 %d 条事件，实际=%d", totalInitial, len(res2.Changes))
	}

	// Round 3：下一轮从 r1TopTS 拉取 offset=0，必须完整捕获 fid-new-between-r1-r2 且不重复回放旧事件
	res3, err := syncer.SyncIncremental(ctx)
	if err != nil {
		t.Fatalf("Round 3 失败: %v", err)
	}
	sawNew := false
	for _, ch := range res3.Changes {
		if ch.RemoteFileID == "fid-new-between-r1-r2" {
			sawNew = true
		}
		if ch.RemoteFileID == fmt.Sprintf("fid-%d", totalInitial) {
			t.Fatalf("Round 3 不应重复回放边界同秒已消费事件: %+v", ch)
		}
	}
	if !sawNew {
		t.Fatalf("LOOP8-01: Round 3 必须捕获截断期间新增事件 fid-new-between-r1-r2，实际 changes=%+v", res3.Changes)
	}
}

// TestBatchH05_LOOP8_02_CookieGetIDUsesPathParamAndStopsOn429OrAuthExpired 验证 LOOP8-02：
// 1. /files/getid 使用 path= 参数（非 file_name=）单次命中目录不回退 /files；
// 2. /files/getid 返回 HTTP 429 时立即冷却通道并返回 ErrCloudGuardTripped，不回退 /files；
// 3. /files/getid 返回登录失效（errno=990001 / HTTP 401）时标记 Cookie 失效并返回 ErrCookieAuthExpired，不回退 /files。
func TestBatchH05_LOOP8_02_CookieGetIDUsesPathParamAndStopsOn429OrAuthExpired(t *testing.T) {
	ctx := context.Background()
	var (
		mode       atomic.Int32 // 0=ok, 1=429, 2=json_expired, 3=http_401
		filesCalls atomic.Int32
		sawPath    atomic.Value
		sawOldKey  atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/files/getid":
			if r.URL.Query().Has("file_name") {
				sawOldKey.Store(true)
			}
			sawPath.Store(r.URL.Query().Get("path"))
			switch mode.Load() {
			case 0:
				_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "id": "34567"})
			case 1:
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"state":false,"error":"too many requests"}`))
			case 2:
				_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "errno": 990001, "error": "登录超时，请重新登录"})
			case 3:
				w.WriteHeader(http.StatusUnauthorized)
			}
		case "/files":
			filesCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "data": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	newTestCli := func() *Client {
		return NewClient(Config{
			StorageSlug:   "u115",
			WebAPIBaseURL: srv.URL,
			APIQPS:        1000,
			GuardCooldown: time.Minute,
			Cookies:       []CookieCredential{{ID: "ck-getid", App: AppWeb, Cookie: "UID=1001_A1_1700000000; CID=cid_demo; SEID=seid_demo"}},
		})
	}

	// Case 1: path= 正确传参且零回退
	mode.Store(0)
	cliOK := newTestCli()
	defer cliOK.Close()
	item, err := cliOK.GetItemStrict(ctx, "/Movies/Demo")
	if err != nil || item == nil || item.FileID != "34567" {
		t.Fatalf("期望 /files/getid 通过 path= 单次命中，实际 item=%+v err=%v", item, err)
	}
	if sawOldKey.Load() || sawPath.Load() != "/Movies/Demo" || filesCalls.Load() != 0 {
		t.Fatalf("参数或回退异常: oldKey=%v path=%v filesCalls=%d", sawOldKey.Load(), sawPath.Load(), filesCalls.Load())
	}

	// Case 2: HTTP 429 冷却且禁止回退 /files
	mode.Store(1)
	cli429 := newTestCli()
	defer cli429.Close()
	_, err = cli429.GetItemStrict(ctx, "/Movies/RateLimited")
	if !errors.Is(err, ErrCloudGuardTripped) {
		t.Fatalf("HTTP 429 应返回 ErrCloudGuardTripped，实际=%v", err)
	}
	if !cli429.qos.IsChannelCooling("cookie:ck-getid") {
		t.Fatal("HTTP 429 后应触发 cookie:ck-getid 冷却")
	}
	if filesCalls.Load() != 0 {
		t.Fatalf("HTTP 429 后绝不应回退遍历 /files，实际 filesCalls=%d", filesCalls.Load())
	}

	// Case 3: JSON 990001 登录失效标记过期且禁止回退 /files
	mode.Store(2)
	cliExp := newTestCli()
	defer cliExp.Close()
	_, err = cliExp.GetItemStrict(ctx, "/Movies/Expired")
	if !errors.Is(err, ErrCookieAuthExpired) || !cliExp.IsCookieAuthExpired() {
		t.Fatalf("登录失效态应标记 CookieAuthExpired 并返回 ErrCookieAuthExpired，实际 err=%v expired=%v", err, cliExp.IsCookieAuthExpired())
	}
	if filesCalls.Load() != 0 {
		t.Fatalf("登录失效后绝不应回退遍历 /files，实际 filesCalls=%d", filesCalls.Load())
	}

	// Case 4: HTTP 401 同样标记过期且禁止回退 /files
	mode.Store(3)
	cli401 := newTestCli()
	defer cli401.Close()
	_, err = cli401.GetItemStrict(ctx, "/Movies/HTTP401")
	if !errors.Is(err, ErrCookieAuthExpired) || !cli401.IsCookieAuthExpired() {
		t.Fatalf("HTTP 401 应标记 CookieAuthExpired 并返回 ErrCookieAuthExpired，实际 err=%v expired=%v", err, cli401.IsCookieAuthExpired())
	}
	if filesCalls.Load() != 0 {
		t.Fatalf("HTTP 401 后绝不应回退遍历 /files，实际 filesCalls=%d", filesCalls.Load())
	}
}

// TestBatchH05_LOOP8_03_ShareEndpointsRateLimitAuthAndEmptyCIDGuard 验证 LOOP8-03：
// 1. /share/downurl、/share/snap、/share/receive 遇 HTTP 429 均触发冷却并返回 ErrCloudGuardTripped（绝不误报 ErrNotFound）；
// 2. 三接口遇登录失效（HTTP 401 / errno=990001）均标记 IsCookieAuthExpired 并返回 ErrCookieAuthExpired；
// 3. /share/downurl 遇 HTTP 500 绝不误报 ErrNotFound；
// 4. snapShareLevel 遇空 FID/CID 异常项或回根/自环 CID 绝不递归放大。
func TestBatchH05_LOOP8_03_ShareEndpointsRateLimitAuthAndEmptyCIDGuard(t *testing.T) {
	ctx := context.Background()
	var (
		mode      atomic.Int32 // 0=429, 1=expired_json, 2=http_500, 3=empty_cid_and_cycle
		snapCalls atomic.Int32
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/share/downurl", "/share/snap", "/share/receive":
			if r.URL.Path == "/share/snap" {
				snapCalls.Add(1)
			}
			switch mode.Load() {
			case 0:
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "error": "too many requests"})
			case 1:
				_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "errno": 990001, "error": "登录超时，请重新登录"})
			case 2:
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("internal error"))
			case 3:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"state": true,
					"data": map[string]any{
						"count": 3,
						"list": []map[string]any{
							{"fid": "", "cid": "", "n": "BrokenEmptyEntry"},
							{"fid": "", "cid": "0", "n": "LoopToRootDir"},
							{"fid": "f-real-1", "cid": "0", "n": "RealMovie.mkv", "s": 2048},
						},
					},
				})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	newCli := func() *Client {
		return NewClient(Config{
			StorageSlug:   "u115",
			WebAPIBaseURL: srv.URL,
			APIQPS:        1000,
			DownURLQPS:    1000,
			GuardCooldown: time.Minute,
			Cookies:       []CookieCredential{{ID: "ck-share", App: AppWeb, Cookie: "UID=1001_A1_1700000000; CID=cid_demo; SEID=seid_demo"}},
		})
	}

	// 1. HTTP 429：三接口均触发冷却且返回 ErrCloudGuardTripped
	mode.Store(0)
	c1 := newCli()
	defer c1.Close()
	_, errDown := c1.resolveShareDirectLink(ctx, domain.CloudLinkRequest{ShareCode: "sc1", ShareReceiveCode: "rc1", RemoteFileID: "f1"})
	if !errors.Is(errDown, ErrCloudGuardTripped) || errors.Is(errDown, ErrNotFound) || !c1.qos.IsChannelCooling("cookie:ck-share") {
		t.Fatalf("resolveShareDirectLink 429 异常: err=%v cooling=%v", errDown, c1.qos.IsChannelCooling("cookie:ck-share"))
	}

	c2 := newCli()
	defer c2.Close()
	_, errSnap := c2.SnapShareTree(ctx, "sc1", "rc1", 3)
	if !errors.Is(errSnap, ErrCloudGuardTripped) || !c2.qos.IsChannelCooling("cookie:ck-share") {
		t.Fatalf("SnapShareTree 429 异常: err=%v cooling=%v", errSnap, c2.qos.IsChannelCooling("cookie:ck-share"))
	}

	c3 := newCli()
	defer c3.Close()
	errRecv := c3.ReceiveShareFiles(ctx, "sc1", "rc1", []string{"f1"}, "cid-target")
	if !errors.Is(errRecv, ErrCloudGuardTripped) || !c3.qos.IsChannelCooling("cookie:ck-share") {
		t.Fatalf("ReceiveShareFiles 429 异常: err=%v cooling=%v", errRecv, c3.qos.IsChannelCooling("cookie:ck-share"))
	}

	// 2. 登录失效（990001）：三接口均标记 IsCookieAuthExpired 且返回 ErrCookieAuthExpired
	mode.Store(1)
	c4 := newCli()
	defer c4.Close()
	_, errDown = c4.resolveShareDirectLink(ctx, domain.CloudLinkRequest{ShareCode: "sc1", ShareReceiveCode: "rc1", RemoteFileID: "f1"})
	if !errors.Is(errDown, ErrCookieAuthExpired) || errors.Is(errDown, ErrNotFound) || !c4.IsCookieAuthExpired() {
		t.Fatalf("resolveShareDirectLink 登录失效异常: err=%v expired=%v", errDown, c4.IsCookieAuthExpired())
	}

	c5 := newCli()
	defer c5.Close()
	_, errSnap = c5.SnapShareTree(ctx, "sc1", "rc1", 3)
	if !errors.Is(errSnap, ErrCookieAuthExpired) || !c5.IsCookieAuthExpired() {
		t.Fatalf("SnapShareTree 登录失效异常: err=%v expired=%v", errSnap, c5.IsCookieAuthExpired())
	}

	c6 := newCli()
	defer c6.Close()
	errRecv = c6.ReceiveShareFiles(ctx, "sc1", "rc1", []string{"f1"}, "cid-target")
	if !errors.Is(errRecv, ErrCookieAuthExpired) || !c6.IsCookieAuthExpired() {
		t.Fatalf("ReceiveShareFiles 登录失效异常: err=%v expired=%v", errRecv, c6.IsCookieAuthExpired())
	}

	// 3. HTTP 500 下 resolveShareDirectLink 绝不误报 ErrNotFound
	mode.Store(2)
	c7 := newCli()
	defer c7.Close()
	_, errDown = c7.resolveShareDirectLink(ctx, domain.CloudLinkRequest{ShareCode: "sc1", ShareReceiveCode: "rc1", RemoteFileID: "f1"})
	if errDown == nil || errors.Is(errDown, ErrNotFound) || !strings.Contains(errDown.Error(), "HTTP 500") {
		t.Fatalf("resolveShareDirectLink HTTP 500 不应误报 ErrNotFound，实际=%v", errDown)
	}

	// 4. 空 FID/CID 或回根 "0" 异常项绝不递归放大
	mode.Store(3)
	snapCalls.Store(0)
	c8 := newCli()
	defer c8.Close()
	nodes, err := c8.SnapShareTree(ctx, "sc1", "rc1", 5)
	if err != nil {
		t.Fatalf("SnapShareTree 遇到空 ID 项不应失败: %v", err)
	}
	if snapCalls.Load() != 1 {
		t.Fatalf("空 ID / 回根目录项绝不可触发递归请求，期望 snapCalls=1，实际=%d", snapCalls.Load())
	}
	if len(nodes) != 3 {
		t.Fatalf("期望保留 3 个顶层节点且无递归子节点，实际=%d", len(nodes))
	}
}

// TestBatchH05_LOOP8_04_OfflineTorrentParserPrefersNameUTF8AndLimitsDepth 验证 LOOP8-04：
// 1. 字典序先遇 "name" 时仍必须继续扫描并优先采用 "name.utf-8"；
// 2. 仅有 "name" 时正常回退；
// 3. skipBencodeValue / ParseTorrentBytes 对超深嵌套畸形输入立即报错拒绝。
func TestBatchH05_LOOP8_04_OfflineTorrentParserPrefersNameUTF8AndLimitsDepth(t *testing.T) {
	bstr := func(s string) string {
		return fmt.Sprintf("%d:%s", len(s), s)
	}
	// Bencode 字典键按字典序排列："name" 在 "name.utf-8" 之前
	wantUTF8 := "正确的中文片名.2026.mkv"
	infoDict := "d" +
		bstr("length") + "i1024e" +
		bstr("name") + bstr("legacy_ascii_name.mkv") +
		bstr("name.utf-8") + bstr(wantUTF8) +
		"e"
	torrentWithUTF8 := []byte("d" + bstr("info") + infoDict + "e")

	parsed, err := ParseTorrentBytes(torrentWithUTF8)
	if err != nil {
		t.Fatalf("解析合法 torrent 失败: %v", err)
	}
	if parsed.Name != wantUTF8 {
		t.Fatalf("LOOP8-04: 应优先返回 name.utf-8 (%q)，实际=%q", wantUTF8, parsed.Name)
	}

	// 仅有 "name" 时仍正常回退
	infoOnlyLegacy := "d" + bstr("name") + bstr("OnlyASCII.mkv") + "e"
	parsedLegacy, err := ParseTorrentBytes([]byte("d" + bstr("info") + infoOnlyLegacy + "e"))
	if err != nil || parsedLegacy.Name != "OnlyASCII.mkv" {
		t.Fatalf("仅含 name 时回退失败: parsed=%+v err=%v", parsedLegacy, err)
	}

	// 畸形深嵌套列表 -> 必须在 maxOfflineBencodeDepth 处立即拒止，杜绝栈溢出
	const evilDepth = 500
	var deep bytes.Buffer
	deep.WriteString("d" + bstr("a"))
	for i := 0; i < evilDepth; i++ {
		deep.WriteByte('l')
	}
	for i := 0; i < evilDepth; i++ {
		deep.WriteByte('e')
	}
	deep.WriteString(bstr("info") + infoOnlyLegacy + "e")

	if _, err := ParseTorrentBytes(deep.Bytes()); err == nil {
		t.Fatalf("LOOP8-04: %d 层嵌套 Bencode 应触发深度上限错误，却返回 nil", evilDepth)
	}
}
