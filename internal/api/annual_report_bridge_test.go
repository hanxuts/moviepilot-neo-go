package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// miniJPEG 是合法 1x1 JPEG 光栅字节，供测试同源签名海报端点 /api/v1/plugin/artwork。
var miniJPEG = []byte{
	0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 0x4a, 0x46, 0x49, 0x46, 0x00, 0x01,
	0x01, 0x01, 0x00, 0x48, 0x00, 0x48, 0x00, 0x00, 0xff, 0xdb, 0x00, 0x43,
	0x00, 0x03, 0x02, 0x02, 0x02, 0x02, 0x02, 0x03, 0x02, 0x02, 0x02, 0x03,
	0x03, 0x03, 0x03, 0x04, 0x06, 0x04, 0x04, 0x04, 0x04, 0x04, 0x08, 0x06,
	0x06, 0x05, 0x06, 0x09, 0x08, 0x0a, 0x0a, 0x09, 0x08, 0x09, 0x09, 0x0a,
	0x0c, 0x0f, 0x0c, 0x0a, 0x0b, 0x0e, 0x0b, 0x09, 0x09, 0x0d, 0x11, 0x0d,
	0x0e, 0x0f, 0x10, 0x10, 0x11, 0x10, 0x0a, 0x0c, 0x12, 0x13, 0x12, 0x10,
	0x13, 0x0f, 0x10, 0x10, 0x10, 0xff, 0xc0, 0x00, 0x0b, 0x08, 0x00, 0x01,
	0x00, 0x01, 0x01, 0x01, 0x11, 0x00, 0xff, 0xc4, 0x00, 0x14, 0x00, 0x01,
	0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x09, 0xff, 0xc4, 0x00, 0x14, 0x10, 0x01, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x00, 0x00, 0xff, 0xda, 0x00, 0x08, 0x01, 0x01, 0x00, 0x00, 0x3f, 0x00,
	0x7f, 0xa0, 0xff, 0xd9,
}

func TestAnnualStatsBridge_EmbyPlexArtworkAndMemberViewGate(t *testing.T) {
	ctx := context.Background()

	// 1. 仿真 Emby 服务器（覆盖 PlaybackActivity "colums" 拼写与单集归并父剧集 SeriesId）
	embySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/Images/") {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(miniJPEG)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/Users"):
			_, _ = w.Write([]byte(`[{"Id":"u1","Name":"Nest","Policy":{"IsAdministrator":true}},{"Id":"u2","Name":"Alice","Policy":{"IsAdministrator":false}}]`))
		case strings.HasSuffix(r.URL.Path, "/Items/Counts"):
			_, _ = w.Write([]byte(`{"MovieCount":120,"SeriesCount":85,"EpisodeCount":2400}`))
		case strings.Contains(r.URL.Path, "/Views"):
			_, _ = w.Write([]byte(`{"Items":[{"Id":"lib1","Name":"4K 电影","CollectionType":"movies"}]}`))
		case strings.HasSuffix(r.URL.Path, "/user_usage_stats/submit_custom_query"):
			var body struct {
				CustomQueryString string `json:"CustomQueryString"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if strings.Contains(body.CustomQueryString, "DISTINCT") {
				_, _ = w.Write([]byte(`{"colums":["yr"],"results":[["2026"]]}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"colums":["DateCreated","UserId","ItemId","ItemType","ItemName","PlaybackMethod","ClientName","DeviceName","PlayDuration"],
				"results":[
					["2026-10-12 01:30:00","u1","ep901","Episode","机智的医生生活 - s01e01 - 第一集","DirectPlay","Infuse","Apple TV",4800],
					["2026-09-22 23:43:00","u1","ep_dead_404","Episode","关于我转生变成史莱姆这档事 - S03E12 - 开祭","DirectPlay","Emby for Android","Pixel",1800],
					["2026-11-05 21:00:00","u1","ep_gone_999","Episode","葬送的芙莉莲 第二季 - S02E01 - 启程","DirectPlay","Infuse","Apple TV",1500]
				]
			}`))
		case strings.Contains(r.URL.Path, "/Items"):
			incTypes := r.URL.Query().Get("IncludeItemTypes")
			ids := r.URL.Query().Get("Ids")
			if incTypes == "Series" {
				_, _ = w.Write([]byte(`{"Items":[
					{"Id":"ser500","Name":"机智的医生生活","Type":"Series","ProductionYear":2020,"CommunityRating":8.9,"Genres":["剧情","喜剧"],"ImageTags":{"Primary":"tag_500"},"BackdropImageTags":["bg_500"],"People":[{"Name":"申源浩","Type":"Director"},{"Name":"曹政奭","Type":"Actor"}]},
					{"Id":"ser_slime","Name":"关于我转生变成史莱姆这档事","Type":"Series","ProductionYear":2024,"CommunityRating":8.5,"Genres":["动画","奇幻"],"ImageTags":{"Primary":"tag_slime"},"BackdropImageTags":["bg_slime"]}
				]}`))
			} else if strings.Contains(ids, "ep901") {
				// ep_dead_404 模拟洗版删旧替新后旧单集 ID 已不存在，必须自动关联存活父剧集 ser_slime 的竖版海报
				_, _ = w.Write([]byte(`{"Items":[{"Id":"ep901","Name":"第一集","Type":"Episode","SeriesId":"ser500","SeriesName":"机智的医生生活"}]}`))
			} else {
				_, _ = w.Write([]byte(`{"Items":[]}`))
			}
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	defer embySrv.Close()

	// 2. 仿真 Plex 服务器（覆盖 /accounts, /library/sections, 母带编码提取与封面转码）
	plexSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/photo/:/transcode") {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(miniJPEG)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/accounts":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Account":[{"id":1,"name":"4NEST"},{"id":2,"name":""}]}}`))
		case r.URL.Path == "/devices":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Device":[{"id":2,"name":"Apple TV","platform":"tvOS"}]}}`))
		case r.URL.Path == "/library/sections":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Directory":[{"key":"1","title":"日番","type":"show","Location":[{"path":"/media/anime"}]}]}}`))
		case r.URL.Path == "/library/sections/1/all":
			_, _ = w.Write([]byte(`{"MediaContainer":{"Metadata":[{"ratingKey":"701","type":"show","title":"鬼灭之刃","year":2025,"audienceRating":8.8,"duration":1440000,"leafCount":24,"addedAt":1780000000,"thumb":"/library/metadata/701/thumb","Genre":[{"tag":"动画"}],"Country":[{"tag":"日本"}],"Media":[{"videoResolution":"4k","videoCodec":"hevc","audioCodec":"truehd","bitrate":42500,"container":"mkv"}]}]}}`))
		case strings.HasPrefix(r.URL.Path, "/status/sessions/history/all"):
			_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":0,"size":0,"Metadata":[]}}`))
		default:
			_, _ = w.Write([]byte(`{"MediaContainer":{}}`))
		}
	}))
	defer plexSrv.Close()

	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "test.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	_, err = database.Exec(ctx, `INSERT INTO subscribe (name, year, type, tmdbid, poster, backdrop, date) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		"葬送的芙莉莲", "2023", "电视剧", 209867,
		"https://image.tmdb.org/t/p/w500/frieren_2x3.jpg",
		"https://image.tmdb.org/t/p/w1280/frieren_16x9.jpg",
		"2026-01-10 10:00:00",
	)
	if err != nil {
		t.Fatalf("seed subscribe fallback artwork: %v", err)
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3801,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "test.db"),
		DBWALEnable:                      true,
		SecretKey:                        "test_jwt_secret_annual_0123456789abcdef",
		ResourceSecretKey:                "test_resource_secret_annual_0123456789abcdef",
		APIToken:                         "test_api_token_annual_123456",
		Superuser:                        "admin",
		SuperuserPassword:                "AdminPass123!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())
	bus := eventbus.New(64)
	defer bus.Close()

	msMgr := mediaserver.NewManager(100*time.Millisecond, bus)
	_, err = msMgr.Register(mediaserver.ServerConfig{
		Name:    "Emby",
		Type:    mediaserver.ServerTypeEmby,
		Host:    embySrv.URL,
		APIKey:  "emby_key",
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = msMgr.Register(mediaserver.ServerConfig{
		Name:    "PLEX",
		Type:    mediaserver.ServerTypePlex,
		Host:    plexSrv.URL,
		APIKey:  "plex_token",
		Enabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	caps := api.NewFullPluginCapabilities(api.PluginCapabilitiesDeps{
		Config:           cfgMgr,
		DB:               database,
		Logs:             logMgr,
		Bus:              bus,
		MediaServer:      msMgr,
		StreamSignSecret: boot.ResourceSecretKey,
	})

	// 直接检验 AnnualStats 适配器签发同源海报与双媒体服数据聚合
	embyStats, err := caps.AnnualStats.GetEmbyAnnualStats(ctx, pluginsdk.EmbyAnnualStatsQuery{
		StartDate: "2026-01-01",
		EndDate:   "2026-12-31",
	})
	if err != nil {
		t.Fatalf("GetEmbyAnnualStats: %v", err)
	}
	if !embyStats.Configured || len(embyStats.TopWorks) != 3 || embyStats.TopWorks[0].ItemID != "ser500" || embyStats.TopWorks[1].ItemID != "ser_slime" {
		t.Fatalf("expected ep901->ser500, ep_dead_404->ser_slime and ep_gone_999->local DB fallback, got: %+v", embyStats.TopWorks)
	}
	for idx, w := range embyStats.TopWorks {
		if !strings.HasPrefix(w.PosterURL, "/api/v1/plugin/artwork?token=") || !strings.HasPrefix(w.BackdropURL, "/api/v1/plugin/artwork?token=") {
			t.Fatalf("work[%d] (%s) expected signed 2:3 poster and 16:9 backdrop, got poster=%q backdrop=%q", idx, w.Title, w.PosterURL, w.BackdropURL)
		}
	}
	if embyStats.Circadian.FirstWatchTicket == nil || !strings.HasPrefix(embyStats.Circadian.FirstWatchTicket.PosterURL, "/api/v1/plugin/artwork?token=") {
		t.Fatalf("expected first watch ticket for dead episode to resolve to series poster, got: %+v", embyStats.Circadian.FirstWatchTicket)
	}

	plexStats, err := caps.AnnualStats.GetPlexAnnualStats(ctx, pluginsdk.PlexAnnualStatsQuery{
		StartDate: "2026-01-01",
		EndDate:   "2026-12-31",
	})
	if err != nil {
		t.Fatalf("GetPlexAnnualStats: %v", err)
	}
	if !plexStats.Configured || plexStats.EngineUsed != "library_curation" || len(plexStats.TopWorks) != 1 {
		t.Fatalf("expected plex curation fallback with 1 curated show, got: %+v", plexStats)
	}
	if plexStats.CodecMatrix.PeakBitrateMbps != 42.5 {
		t.Fatalf("expected peak bitrate 42.5 Mbps, got: %.1f", plexStats.CodecMatrix.PeakBitrateMbps)
	}

	// 3. 验证 /api/v1/plugin/artwork 同源签名图片拉取（含 CORS 头）与 /member-view Fail-Closed 403 门禁
	pluginsDir := filepath.Join(tmpDir, "plugins")
	adminPlugDir := filepath.Join(pluginsDir, "AdminOnlyPlug")
	if err := os.MkdirAll(adminPlugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(adminPlugDir, "manifest.yaml"), []byte(`api_version: 1
runtime: binary
id: AdminOnlyPlug
name: Admin Only
version: 1.0.0
binary: adminplug
sidebar_nav:
  - nav_key: main
    title: 管理工具
    icon: puzzle
    section: system
    permission: admin
`), 0o644)

	pm, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir: pluginsDir,
		ConfigDir:  tmpDir,
		Superuser:  "admin",
	}, caps)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pm.Shutdown(ctx) }()
	_, _ = pm.Discover(ctx)

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	memberHash, _ := auth.HashPassword("MemberPass123!")
	_, _ = database.CreateUser(ctx, &db.User{Name: "alice", HashedPassword: memberHash, IsActive: true, IsSuperuser: false})

	srv := api.NewServer(api.Dependencies{
		DB:            database,
		Config:        cfgMgr,
		Auth:          authSvc,
		Logs:          logMgr,
		Cache:         cache.NewShardedLRU(128, 4),
		Bus:           bus,
		MediaServer:   msMgr,
		PluginManager: pm,
	})
	handler := srv.Handler()

	// 3a. 无需 Cookie 请求已签名 Emby 与 Plex 封面，必须返回 200 image/jpeg 与 Access-Control-Allow-Origin: *
	for _, artURL := range []string{embyStats.TopWorks[0].PosterURL, plexStats.TopWorks[0].PosterURL} {
		req := httptest.NewRequest(http.MethodGet, artURL, nil)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("artwork %s returned %d: %s", artURL, rr.Code, rr.Body.String())
		}
		if rr.Header().Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("artwork missing CORS * header for sandbox canvas export")
		}
	}

	// 3b. 普通成员 alice 登录并请求未开放 permission:user 的插件 member-view，必须严格 403 Fail-Closed
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/login/access-token", bytes.NewBufferString("username=alice&password=MemberPass123!"))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRR := httptest.NewRecorder()
	handler.ServeHTTP(loginRR, loginReq)
	if loginRR.Code != http.StatusOK {
		t.Fatalf("member login failed: %d %s", loginRR.Code, loginRR.Body.String())
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(loginRR.Body.Bytes(), &tokResp)

	mvReq := httptest.NewRequest(http.MethodGet, "/api/v1/plugin/member-view/AdminOnlyPlug", nil)
	mvReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	mvRR := httptest.NewRecorder()
	handler.ServeHTTP(mvRR, mvReq)
	if mvRR.Code != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden on member-view for admin-only plugin, got %d", mvRR.Code)
	}
}
