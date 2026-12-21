package chain

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

func TestDBAdaptersRealSQLiteIntegration(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "user.db")
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: dbPath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试 SQLite 失败: %v", err)
	}
	defer database.Close()

	// 1. 验证 DBSiteRepository + siteuserdata
	_, err = database.Exec(ctx, `INSERT INTO site (name, domain, url, pri, cookie, is_active) VALUES (?, ?, ?, ?, ?, ?)`,
		"Audiences", "audiences.me", "https://audiences.me/", 1, "c_uid=100", true)
	if err != nil {
		t.Fatal(err)
	}
	siteRepo := NewDBSiteRepository(database)
	sites, err := siteRepo.ListActiveSites(ctx)
	if err != nil || len(sites) != 1 || sites[0].Domain != "audiences.me" {
		t.Fatalf("ListActiveSites 失败: sites=%+v err=%v", sites, err)
	}
	if err := siteRepo.UpdateSiteCredentials(ctx, sites[0].ID, "c_uid=200; cf_clearance=abc", "CustomUA"); err != nil {
		t.Fatal(err)
	}
	if err := siteRepo.SaveSiteUserData(ctx, &indexer.SiteUserData{
		Domain:      "audiences.me",
		SiteName:    "Audiences",
		Username:    "nest",
		Upload:      1024 * 1024 * 1024,
		SeedingInfo: [][]float64{{5, 100000}},
		UpdatedAt:   time.Now(),
	}); err != nil {
		t.Fatalf("SaveSiteUserData 失败: %v", err)
	}

	// 2. 验证 DBSubscribeRepository（三态 episode_group + decision_summary + downloadfailure + archive）
	subRepo := NewDBSubscribeRepository(database)
	emptyEG := ""
	subID, err := subRepo.CreateSubscribe(ctx, &SubscribeRecord{
		Name:               "三体",
		Type:               domain.MediaTypeTV,
		TMDBID:             108545,
		Season:             1,
		TotalEpisode:       30,
		StartEpisode:       1,
		LackEpisode:        30,
		State:              SubscribeStateRunning,
		HoldForBestVersion: true,
		EpisodeGroup:       &emptyEG, // 显式清空态 ""
		MissingEpisodes:    map[string][]int{"1": {1, 2, 3}},
		DecisionSummary: &SubscribeDecisionHistory{
			HoldMode: true,
			Rounds:   []DecisionRoundSummary{{RoundID: "r1", Trigger: "manual", TotalFound: 5}},
		},
	})
	if err != nil || subID <= 0 {
		t.Fatalf("CreateSubscribe 失败: id=%d err=%v", subID, err)
	}
	loaded, err := subRepo.GetSubscribe(ctx, subID)
	if err != nil || loaded == nil {
		t.Fatalf("GetSubscribe 失败: %v", err)
	}
	if loaded.Type != domain.MediaTypeTV || loaded.EpisodeGroup == nil || *loaded.EpisodeGroup != "" || !loaded.HoldForBestVersion || loaded.Date == "" {
		t.Fatalf("Subscribe 三态与字段回读不匹配: %+v", loaded)
	}
	if loaded.DecisionSummary == nil || len(loaded.DecisionSummary.Rounds) != 1 || !loaded.DecisionSummary.HoldMode {
		t.Fatalf("decision_summary 持久化回读不匹配: %+v", loaded.DecisionSummary)
	}

	now := time.Now().UTC()
	if err := subRepo.RecordDownloadFailure(ctx, DownloadFailureRecord{
		Fingerprint: "deadhash001",
		InfoHash:    "deadhash001",
		Title:       "Dead Torrent",
		Reason:      "6h zero progress",
		FailedAt:    now,
		CooldownEnd: now.Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("RecordDownloadFailure 失败: %v", err)
	}
	blocked, err := subRepo.IsDownloadBlacklisted(ctx, "deadhash001", now.Add(time.Hour))
	if err != nil || !blocked {
		t.Fatalf("期望在冷却期内命中黑名单，实际 blocked=%v err=%v", blocked, err)
	}
	if err := subRepo.ArchiveSubscribe(ctx, loaded); err != nil {
		t.Fatalf("ArchiveSubscribe 失败: %v", err)
	}

}

func TestPublicSiteLivenessWhenDBPublicIsFalse(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy_sites.db")
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: dbPath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试 SQLite 失败: %v", err)
	}
	defer database.Close()

	// 模拟存量 user.db：公开站 dmhy.org / mikanani.me / anibt.net 在 site 表中 public 为 0 或 NULL
	_, err = database.Exec(ctx, `INSERT INTO site (name, domain, url, pri, public, is_active) VALUES (?, ?, ?, ?, ?, ?)`,
		"动漫花园", "dmhy.org", "https://dmhy.org/", 1, 0, true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = database.Exec(ctx, `INSERT INTO site (name, domain, url, pri, public, is_active) VALUES (?, ?, ?, ?, NULL, ?)`,
		"蜜柑计划", "mikanani.me", "https://mikanani.me/", 2, true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = database.Exec(ctx, `INSERT INTO site (name, domain, url, pri, public, is_active) VALUES (?, ?, ?, ?, ?, ?)`,
		"AniBT", "anibt.net", "https://anibt.net/", 3, 0, true)
	if err != nil {
		t.Fatal(err)
	}

	siteRepo := NewDBSiteRepository(database)
	sites, err := siteRepo.ListActiveSites(ctx)
	if err != nil || len(sites) != 3 {
		t.Fatalf("ListActiveSites 失败: len=%d err=%v", len(sites), err)
	}
	for _, s := range sites {
		if !s.Public {
			t.Fatalf("DBSiteRepository 应对内置 bundle 公开站 %s 回填 Public=true", s.Domain)
		}
	}

	// 模拟公开站：HEAD 返回 405，GET 返回 200（无任何私有站用户数据页面）
	pubOKSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html><body>Public RSS Index</body></html>"))
	}))
	defer pubOKSrv.Close()

	pubFailSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer pubFailSrv.Close()

	reg, err := indexer.NewBundleRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	sc := NewSiteChain(reg, nil, nil, indexer.NewUserDataEngine(pubOKSrv.Client()), siteRepo)
	sc.SetHTTPClient(pubOKSrv.Client())

	// 即使调用方传入的 RuntimeSiteConfig.Public == false（还原存量 DB public=0/NULL 场景），
	// ResolveSite 识别出 dmhy.org / mikanani.me / anibt.net 为公开站后应走只读 HTTP 探活返回 true！
	for _, dom := range []string{"dmhy.org", "mikanani.me", "anibt.net"} {
		ok := sc.TestSiteLiveness(ctx, indexer.RuntimeSiteConfig{
			Domain: dom,
			URL:    pubOKSrv.URL,
			Public: false,
		})
		if !ok {
			t.Fatalf("公开站 %s 在入参 Public=false 时应通过只读探活返回 true", dom)
		}
	}

	// 公开站返回 503 时应准确返回 false
	sc.SetHTTPClient(pubFailSrv.Client())
	if sc.TestSiteLiveness(ctx, indexer.RuntimeSiteConfig{Domain: "mikanani.me", URL: pubFailSrv.URL, Public: false}) {
		t.Fatal("公开站返回 503 时 TestSiteLiveness 应返回 false")
	}
}

type stubMetaDetailGateway struct {
	detail *domain.MediaInfo
	err    error
}

func (g *stubMetaDetailGateway) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (g *stubMetaDetailGateway) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}
func (g *stubMetaDetailGateway) GetMediaDetail(_ context.Context, _ string, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	if g.err != nil {
		return nil, g.err
	}
	return g.detail, nil
}
func (g *stubMetaDetailGateway) GetEpisodeAirDates(_ context.Context, _ int, _ int, _ int, _ string) ([]EpisodeAirDate, error) {
	return nil, nil
}
func (g *stubMetaDetailGateway) GetEpisodeGroups(_ context.Context, _ int) ([]EpisodeGroupSummary, error) {
	return nil, nil
}
func (g *stubMetaDetailGateway) Discover(_ context.Context, _ string, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestSubscribeChainAddAutoFillAndUpgradeMediaInfoRecalc(t *testing.T) {
	ctx := context.Background()
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: filepath.Join(t.TempDir(), "sub_upgrade.db"),
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开 SQLite 失败: %v", err)
	}
	defer database.Close()

	subRepo := NewDBSubscribeRepository(database)
	filterEng := filter.NewEngine([]domain.StructuredFilterProfile{
		{
			Name:    "4K洗版档",
			Enabled: true,
			L2Tiers: []domain.L2QualityTier{
				{Name: "4K REMUX", Resolutions: []string{"2160p"}, Sources: []string{"REMUX"}},
				{Name: "1080p WEB-DL", Resolutions: []string{"1080p"}, Sources: []string{"WEB-DL"}},
			},
			L3Weights: []domain.L3WeightRule{
				{Label: "中字", Feature: "chinese_sub", Weight: 20},
				{Label: "Atmos", Feature: "atmos", Weight: 15},
			},
		},
	})

	// 1. AddSubscribe 自动调用 MediaChain.GetDetail 回填 Poster/TotalEpisode/Year/Backdrop/Vote
	okGW := &stubMetaDetailGateway{
		detail: &domain.MediaInfo{
			Title:        "三体",
			Year:         "2024",
			Type:         domain.MediaTypeTV,
			TMDBID:       108545,
			PosterPath:   "https://image.tmdb.org/t/p/w500/3body.jpg",
			BackdropPath: "https://image.tmdb.org/t/p/original/3body_bg.jpg",
			Overview:     "纳米科学家汪淼...",
			VoteAverage:  8.5,
			Seasons:      map[int][]int{1: {1, 2, 3, 4}},
		},
	}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       subRepo,
		MediaChain: NewMediaChain(nil, okGW),
		Filter:     filterEng,
	})

	subID, err := sc.AddSubscribe(ctx, &SubscribeRecord{
		Name:               "三体",
		Type:               domain.MediaTypeTV,
		TMDBID:             108545,
		Season:             1,
		FilterGroups:       []string{"4K洗版档"},
		BestVersion:        true,
		HoldForBestVersion: true,
	}, true, false)
	if err != nil || subID <= 0 {
		t.Fatalf("AddSubscribe 失败: id=%d err=%v", subID, err)
	}
	loaded, err := subRepo.GetSubscribe(ctx, subID)
	if err != nil || loaded == nil {
		t.Fatalf("GetSubscribe 失败: %v", err)
	}
	if loaded.Poster != "https://image.tmdb.org/t/p/w500/3body.jpg" || loaded.Year != "2024" || loaded.TotalEpisode != 4 || loaded.LackEpisode != 4 {
		t.Fatalf("AddSubscribe 未自动回填详情基础字段: %+v", loaded)
	}

	// 1b. 详情接口报错时绝不阻断新建订阅
	failSC := NewSubscribeChain(SubscribeChainDeps{
		Repo:       subRepo,
		MediaChain: NewMediaChain(nil, &stubMetaDetailGateway{err: errors.New("tmdb timeout")}),
	})
	if failID, err := failSC.AddSubscribe(ctx, &SubscribeRecord{Name: "离线容错测试", Type: domain.MediaTypeMovie, TMDBID: 999}, true, false); err != nil || failID <= 0 {
		t.Fatalf("详情查询失败时不应阻断新建订阅: id=%d err=%v", failID, err)
	}

}
