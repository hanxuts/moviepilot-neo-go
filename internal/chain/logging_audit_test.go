package chain

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type memSiteRepoForLog struct {
	sites []indexer.RuntimeSiteConfig
}

func (m *memSiteRepoForLog) ListActiveSites(_ context.Context) ([]indexer.RuntimeSiteConfig, error) {
	return m.sites, nil
}
func (m *memSiteRepoForLog) UpdateSiteCredentials(_ context.Context, _ int64, _, _ string) error {
	return nil
}
func (m *memSiteRepoForLog) SaveSiteUserData(_ context.Context, _ *indexer.SiteUserData) error {
	return nil
}

type alreadyExistsDriver struct {
	name string
}

func (d *alreadyExistsDriver) Name() string                           { return d.name }
func (d *alreadyExistsDriver) Type() string                           { return downloader.TypeQBittorrent }
func (d *alreadyExistsDriver) Ping(_ context.Context) (string, error) { return "5.0.0", nil }
func (d *alreadyExistsDriver) ListTorrents(_ context.Context, _ downloader.ListFilter) ([]downloader.TorrentItem, error) {
	return []downloader.TorrentItem{
		{
			Hash: "abcdef0123456789abcdef0123456789abcdef01",
			Name: "Test.Movie.2025.2160p.REMUX",
			Tags: []string{"MOVIEPILOT"},
		},
	}, nil
}
func (d *alreadyExistsDriver) AddTorrent(_ context.Context, _ downloader.AddOptions) (*downloader.AddResult, error) {
	return &downloader.AddResult{
		Hash:          "abcdef0123456789abcdef0123456789abcdef01",
		Name:          "Test.Movie.2025.2160p.REMUX",
		AlreadyExists: true,
	}, nil
}
func (d *alreadyExistsDriver) StartTorrents(_ context.Context, _ []string) error { return nil }
func (d *alreadyExistsDriver) StopTorrents(_ context.Context, _ []string) error  { return nil }
func (d *alreadyExistsDriver) RemoveTorrents(_ context.Context, _ []string, _ bool) (*downloader.DeleteResult, error) {
	return &downloader.DeleteResult{}, nil
}
func (d *alreadyExistsDriver) SetTorrentTags(_ context.Context, _ []string, _ []string, _ bool) error {
	return nil
}
func (d *alreadyExistsDriver) SetTorrentCategory(_ context.Context, _ []string, _ string) error {
	return nil
}
func (d *alreadyExistsDriver) SetSpeedLimit(_ context.Context, _ downloader.SpeedLimit) error {
	return nil
}
func (d *alreadyExistsDriver) GetTransferStats(_ context.Context) (*downloader.TransferStats, error) {
	return &downloader.TransferStats{}, nil
}
func (d *alreadyExistsDriver) GetTorrentFiles(_ context.Context, _ string) ([]downloader.TorrentFile, error) {
	return nil, nil
}
func (d *alreadyExistsDriver) SetWantedFiles(_ context.Context, _ string, _ []int, _ []int) error {
	return nil
}
func (d *alreadyExistsDriver) Reannounce(_ context.Context, _ []string) error { return nil }

func TestSubscribeChainManualAndRejectedCandidatesInfoLogging(t *testing.T) {
	ctx := context.Background()
	sb := newSubscribeSandbox(t)
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)
	sb.chain.deps.Logger = logMgr.Logger(domain.ScopeSubscribe)

	subID, err := sb.chain.AddSubscribe(ctx, &SubscribeRecord{
		Name: "日志排查剧", Type: domain.MediaTypeTV, TMDBID: 778899, Season: 1, TotalEpisode: 12, StartEpisode: 1,
		State: SubscribeStateRunning, Exclude: "CAM|TC",
	}, true, false)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 后台定时触发拿到了候选但全部被规则淘汰 -> 必须输出 INFO 汇总与原因分布
	_, err = sb.chain.ExecuteSubscribeSearch(ctx, subID, "schedule", []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{
				Title:    "日志排查剧 S01E01 1080p CAM",
				InfoHash: "hash_cam_001",
				SiteName: "TestPT",
			},
			Decision: &domain.FilterDecision{Passed: false, RejectReason: "命中排除规则 CAM"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 2. 手动触发搜索（即使 0 候选）-> 开始与汇总均输出 INFO
	_, err = sb.chain.ExecuteSubscribeSearch(ctx, subID, "manual", nil)
	if err != nil {
		t.Fatal(err)
	}

	qRes, err := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSubscribe, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var hasRejectedInfo, hasManualStartInfo, hasManualZeroInfo bool
	for _, rec := range qRes.Items {
		if rec.Level == "INFO" &&
			strings.Contains(rec.Message, "订阅[日志排查剧]搜索匹配完成（无新增下载）：候选 1 条，原因分布：规则淘汰 1") &&
			rec.Fields["trigger"] == "schedule" {
			hasRejectedInfo = true
		}
		if rec.Level == "INFO" && strings.Contains(rec.Message, "订阅[日志排查剧]开始搜索匹配") && rec.Fields["trigger"] == "manual" {
			hasManualStartInfo = true
		}
		if rec.Level == "INFO" && strings.Contains(rec.Message, "订阅[日志排查剧]搜索匹配完成（无新增下载）：候选 0 条") && rec.Fields["trigger"] == "manual" {
			hasManualZeroInfo = true
		}
	}
	if !hasRejectedInfo || !hasManualStartInfo || !hasManualZeroInfo {
		t.Fatalf("订阅链 INFO 日志补齐不全: rejected=%v manualStart=%v manualZero=%v items=%+v",
			hasRejectedInfo, hasManualStartInfo, hasManualZeroInfo, qRes.Items)
	}
}

func TestSiteChainCookieCloudRSSAndUserDataLogging(t *testing.T) {
	ctx := context.Background()
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	// 1. 构造本地 CookieCloud 测试服务（返回健康站点 Cookie，不应泄露任何明文）
	uuid := "test-cc-uuid"
	pass := "test-cc-pass"
	sum := md5.Sum([]byte(uuid + "-" + pass))
	key := []byte(hex.EncodeToString(sum[:])[:16])
	plainPayload, _ := json.Marshal(map[string]any{
		"cookie_data": map[string]any{
			"healthy.test": []map[string]string{
				{"domain": ".healthy.test", "name": "c_secure_uid", "value": "SECRET_CC_VALUE_999"},
			},
		},
		"user_agent": "Mozilla/5.0 Test",
	})
	enc, err := indexer.EncryptCryptoJSAESCBC(plainPayload, key, []byte("12345678"))
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/get/"):
			_ = json.NewEncoder(w).Encode(map[string]string{"encrypted": enc})
		case r.URL.Path == "/rss/ok":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><item><title>Test.Show.S01E01.1080p</title><enclosure url="https://example.com/1.torrent" length="1048576"/></item></channel></rss>`))
		case r.URL.Path == "/rss/fail":
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/index.php":
			_, _ = w.Write([]byte(`<html><body><div id="info_block"><a href="userdetails.php?id=1001">tester</a> 上传量: 100 GB 下载量: 10 GB 做种数: 5</div></body></html>`))
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	sentinel := indexer.NewSiteHealthSentinel(nil)
	sentinel.Configure(true, 2, 5*time.Minute)
	sentinel.RecordFailure(ctx, "broken.test", "502", false)
	sentinel.RecordFailure(ctx, "broken.test", "502", false)

	udEng := indexer.NewUserDataEngine(srv.Client())
	authMgr := indexer.NewSiteAuthManager(indexer.SiteAuthOptions{
		Registry:  reg,
		SecretKey: "test-site-auth-key",
		Verifier: func(_ context.Context, _ string, _ indexer.AuthSiteSpec, _ map[string]string) (indexer.AuthDiagCode, string) {
			return indexer.DiagOK, "ok"
		},
	})
	if res := authMgr.Authenticate(ctx, indexer.UserSiteAuthParams{
		Site:   "mteam",
		Params: indexer.FlexStringMap{"apikey": "test-auth-apikey"},
	}); !res.Success {
		t.Fatalf("测试预认证应成功: %+v", res)
	}
	repo := &memSiteRepoForLog{
		sites: []indexer.RuntimeSiteConfig{
			{ID: 1, Name: "HealthySite", Domain: "healthy.test", URL: srv.URL, Cookie: "c_secure_uid=EXISTING_SECRET", UA: "Mozilla/5.0 Test", IsActive: true, Public: false},
			{ID: 2, Name: "BlacklistedSite", Domain: "black.test", URL: srv.URL, Cookie: "c_secure_uid=BLK", IsActive: true, Public: false},
			{ID: 3, Name: "OKRSS", Domain: "okrss.test", URL: srv.URL, RSS: srv.URL + "/rss/ok", IsActive: true, Public: true},
			{ID: 4, Name: "FailRSS", Domain: "failrss.test", URL: srv.URL, RSS: srv.URL + "/rss/fail?passkey=TOP_SECRET_PK", IsActive: true, Public: true},
		},
	}
	sc := NewSiteChain(reg, authMgr, sentinel, udEng, repo)
	sc.SetHTTPClient(srv.Client())
	sc.SetLogger(logMgr.Logger(domain.ScopeSearch))

	// A. CookieCloud 全健康无需覆盖 -> 仍应记 INFO（含检查/更新0/黑名单数）
	_, err = sc.SyncCookieCloudWithOptions(ctx, indexer.CookieCloudConfig{
		ServerURL: srv.URL,
		UUID:      uuid,
		Password:  pass,
	}, CookieCloudSyncOptions{
		OnlyOnInvalid: true,
		Blacklist:     []string{"black.test"},
	})
	if err != nil {
		t.Fatalf("CookieCloud 同步不应失败: %v", err)
	}

	// B. RSS 抓取（1 站成功 + 1 站失败）-> 失败站逐站 WARN + 汇总带 per_site；全失败 0 条 -> WARN
	rssItems, err := sc.FetchRSSFeeds(ctx, []int64{3, 4}, 2)
	if err != nil || len(rssItems) != 1 {
		t.Fatalf("RSS 抓取应返回 1 条，实际 len=%d err=%v", len(rssItems), err)
	}
	_, _ = sc.FetchRSSFeeds(ctx, []int64{4}, 1)

	// C. 批量刷新用户数据（含成功站）
	_, err = sc.RefreshAllUserData(ctx, 2)
	if err != nil {
		t.Fatalf("RefreshAllUserData 失败: %v", err)
	}

	qRes, err := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeSearch, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var hasCCInfo, hasRSSFailWarn, hasRSSSummaryPerSite, hasRSSAllFailWarn, hasUDInfo bool
	for _, rec := range qRes.Items {
		if strings.Contains(rec.Message, "SECRET_CC_VALUE_999") ||
			strings.Contains(rec.Message, "EXISTING_SECRET") ||
			strings.Contains(rec.Message, "TOP_SECRET_PK") {
			t.Fatalf("日志严禁泄露 Cookie 或 Passkey 明文: %+v", rec)
		}
		if rec.Level == "INFO" && strings.Contains(rec.Message, "CookieCloud 同步完成：检查 3 站，更新 0 站，跳过黑名单 1 站") {
			hasCCInfo = true
		}
		if rec.Level == "WARN" && strings.Contains(rec.Message, "站点[FailRSS] RSS 抓取失败") {
			hasRSSFailWarn = true
		}
		if rec.Level == "INFO" && strings.Contains(rec.Message, "站点 RSS 抓取完成：共获取 1 条种子") {
			if _, ok := rec.Fields["per_site"]; ok {
				hasRSSSummaryPerSite = true
			}
		}
		if rec.Level == "WARN" && strings.Contains(rec.Message, "站点 RSS 抓取未获取到种子") && strings.Contains(rec.Message, "FailRSS") {
			hasRSSAllFailWarn = true
		}
		if (rec.Level == "INFO" || rec.Level == "WARN") && strings.Contains(rec.Message, "批量刷新站点用户数据完成") {
			hasUDInfo = true
		}
	}
	if !hasCCInfo || !hasRSSFailWarn || !hasRSSSummaryPerSite || !hasRSSAllFailWarn || !hasUDInfo {
		t.Fatalf("站点链日志补齐不全: cc=%v rssFailWarn=%v rssPerSite=%v rssAllFailWarn=%v ud=%v items=%+v",
			hasCCInfo, hasRSSFailWarn, hasRSSSummaryPerSite, hasRSSAllFailWarn, hasUDInfo, qRes.Items)
	}
}

func TestL2AdapterAlreadyInDownloaderInfoLogging(t *testing.T) {
	ctx := context.Background()
	logMgr, err := logging.NewManager(logging.Config{LogDir: t.TempDir(), DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(ctx)

	mgr := downloader.NewMultiManager(nil)
	mgr.RegisterDriver(downloader.InstanceConfig{Name: "qb-main", Type: downloader.TypeQBittorrent, Default: true, Enabled: true}, &alreadyExistsDriver{name: "qb-main"})
	adapter := NewDownloaderDispatcherAdapter(mgr).WithLogger(logMgr.Logger(domain.ScopeDownload))

	sub := &SubscribeRecord{ID: 88, Name: "重复推种测试片", Type: domain.MediaTypeMovie}
	tor := domain.TorrentInfo{
		SiteName:  "Audiences",
		Title:     "Test.Movie.2025.2160p.REMUX",
		Enclosure: "magnet:?xt=urn:btih:abcdef0123456789abcdef0123456789abcdef01",
		InfoHash:  "abcdef0123456789abcdef0123456789abcdef01",
	}
	_, derr := adapter.DispatchDownload(ctx, sub, tor, "v1")
	if !errors.Is(derr, ErrTorrentAlreadyInDownloader) {
		t.Fatalf("期望返回 ErrTorrentAlreadyInDownloader，实际=%v", derr)
	}

	qRes, err := logMgr.Query(domain.LogQueryParams{Scope: domain.ScopeDownload, Limit: 20})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, rec := range qRes.Items {
		if rec.Level == "INFO" &&
			strings.Contains(rec.Message, "种子已存在于下载器（跳过重复推送）") &&
			rec.Fields["title"] == tor.Title &&
			rec.Fields["hash"] == tor.InfoHash &&
			rec.Fields["downloader"] == "qb-main" {
			found = true
		}
	}
	if !found {
		t.Fatalf("未找到已存在下载器 INFO 日志: items=%+v", qRes.Items)
	}
}
