package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type bug041StubMetaGateway struct{}

func (bug041StubMetaGateway) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (bug041StubMetaGateway) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}
func (bug041StubMetaGateway) GetMediaDetail(_ context.Context, _, mediaID string, mtype domain.MediaType) (*domain.MediaInfo, error) {
	switch mediaID {
	case "550":
		return &domain.MediaInfo{
			Title:  "搏击俱乐部",
			Year:   "1999",
			Type:   domain.MediaTypeMovie,
			TMDBID: 550,
			IMDBID: "tt0137523",
		}, nil
	case "603":
		return &domain.MediaInfo{
			Title:  "黑客帝国",
			Year:   "1999",
			Type:   domain.MediaTypeMovie,
			TMDBID: 603,
			IMDBID: "tt0133093",
		}, nil
	case "100088":
		return &domain.MediaInfo{
			Title:            "最后生还者",
			Year:             "2023",
			Type:             mtype,
			TMDBID:           100088,
			NumberOfSeasons:  1,
			NumberOfEpisodes: 9,
			Seasons:          map[int][]int{1: {1, 2, 3, 4, 5, 6, 7, 8, 9}},
		}, nil
	case "1399":
		return &domain.MediaInfo{
			Title:            "权力的游戏",
			Year:             "2011",
			Type:             mtype,
			TMDBID:           1399,
			IMDBID:           "tt0944947",
			NumberOfSeasons:  8,
			NumberOfEpisodes: 10,
			Seasons:          map[int][]int{1: {1, 2, 3, 4, 5, 6, 7, 8, 9, 10}},
		}, nil
	default:
		return nil, fmt.Errorf("media %s not found", mediaID)
	}
}
func (bug041StubMetaGateway) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (bug041StubMetaGateway) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (bug041StubMetaGateway) Discover(_ context.Context, _, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func setupBug041Env(t *testing.T) (http.Handler, *db.DB, string, string) {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3841,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "bug041.db"),
		DBWALEnable:                      true,
		SecretKey:                        "bug041_test_secret_key_0123456789",
		ResourceSecretKey:                "bug041_test_res_secret_0123456789",
		APIToken:                         "bug041_api_token_0123456789",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: boot.DBSQLitePath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{
		LogDir:       boot.LogDir,
		DefaultLevel: "INFO",
	})
	if err != nil {
		t.Fatalf("new log mgr: %v", err)
	}
	t.Cleanup(func() { _ = logMgr.Close(context.Background()) })

	bus := eventbus.New(64)
	t.Cleanup(func() { bus.Close() })

	lru := cache.NewShardedLRU(256, 4)
	filterEng := filter.NewEngine([]domain.StructuredFilterProfile{
		filter.DefaultStructuredProfile(),
	})
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("ensure admin: %v", err)
	}

	lexEng := metainfo.NewEngine(metainfo.ParseOptions{})
	mediaChain := chain.NewMediaChain(lexEng, bug041StubMetaGateway{})
	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:       subRepo,
		MediaChain: mediaChain,
		Recognizer: lexEng,
		Filter:     filterEng,
		Events:     bus,
	})
	srv := api.NewServer(api.Dependencies{
		Config:         cfgMgr,
		DB:             database,
		Logs:           logMgr,
		Cache:          lru,
		Bus:            bus,
		Auth:           authSvc,
		Recognizer:     lexEng,
		Filter:         filterEng,
		LexEngine:      lexEng,
		FilterEngine:   filterEng,
		MediaChain:     mediaChain,
		SubscribeChain: subChain,
		SubscribeRepo:  subRepo,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	adminTok := loginTestToken(t, ts.URL, "admin", "Admin@2026!")

	normalHash, err := auth.HashPassword("User@2026!")
	if err != nil {
		t.Fatalf("hash normal user password: %v", err)
	}
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "normal_user",
		Email:          "normal@example.com",
		HashedPassword: normalHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatalf("create normal_user failed: %v", err)
	}
	normalTok := loginTestToken(t, ts.URL, "normal_user", "User@2026!")
	return srv.Handler(), database, adminTok, normalTok
}

func doBug041Req(t *testing.T, h http.Handler, method, path, token, body string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	if body != "" {
		reader = bytes.NewReader([]byte(body))
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestBUG041_057_RegressionSuite(t *testing.T) {
	h, database, adminTok, normalTok := setupBug041Env(t)

	t.Run("BUG041_043_SiteBoundsAndNotFound", func(t *testing.T) {
		testBUG041_043_SiteBoundsAndNotFound(t, h, adminTok)
	})
	t.Run("BUG042_046_LoggingTTLAndStrictJSONDecode", func(t *testing.T) {
		testBUG042_046_LoggingTTLAndStrictJSONDecode(t, h, adminTok)
	})
	t.Run("BUG044_045_050_051_052_057_SubscribeGuards", func(t *testing.T) {
		testBUG044_045_050_051_052_057_SubscribeGuards(t, h, adminTok, normalTok)
	})
	t.Run("BUG049_053_054_055_EnvWorkflowAndFilter", func(t *testing.T) {
		testBUG049_053_054_055_EnvWorkflowAndFilter(t, h, adminTok)
	})
	t.Run("BUG056_MessageWebUserIsolation", func(t *testing.T) {
		testBUG056_MessageWebUserIsolation(t, h, database, adminTok, normalTok)
	})
}

func testBUG041_043_SiteBoundsAndNotFound(t *testing.T, h http.Handler, adminTok string) {

	// BUG-043: 负数限流/超时拒绝 400
	rec := doBug041Req(t, h, http.MethodPost, "/api/v1/site", adminTok,
		`{"name":"neg-limit","url":"https://neg.example.com","limit_interval":-2,"limit_count":-3,"limit_seconds":-4}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("BUG-043: 负数限流应返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// 创建正常站点
	rec = doBug041Req(t, h, http.MethodPost, "/api/v1/site", adminTok,
		`{"name":"good-site","url":"https://good.example.com","pri":10}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("创建正常站点失败: %d %s", rec.Code, rec.Body.String())
	}
	var createResp struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &createResp)
	siteID := createResp.Data.ID

	// BUG-043: PUT 增量更新负数限流返回 400
	rec = doBug041Req(t, h, http.MethodPut, "/api/v1/site", adminTok,
		fmt.Sprintf(`{"id":%d,"limit_seconds":-5}`, siteID))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("BUG-043: PUT 负数限流应返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// BUG-041: 负优先级返回 400
	rec = doBug041Req(t, h, http.MethodPost, "/api/v1/site/priorities", adminTok,
		fmt.Sprintf(`[{"id":%d,"pri":-10}]`, siteID))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("BUG-041: 负优先级应返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// BUG-041: 超大整数优先级返回 400（而非 500）
	rec = doBug041Req(t, h, http.MethodPost, "/api/v1/site/priorities", adminTok,
		fmt.Sprintf(`[{"id":%d,"pri":2147483648}]`, siteID))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("BUG-041: 超大整数优先级应返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// BUG-041: 未知 ID 更新优先级/删除/熔断重置均返回 404
	rec = doBug041Req(t, h, http.MethodPost, "/api/v1/site/priorities", adminTok, `[{"id":999999,"pri":5}]`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("BUG-041: 未知站点优先级更新应返回 404，实际 %d: %s", rec.Code, rec.Body.String())
	}
	rec = doBug041Req(t, h, http.MethodDelete, "/api/v1/site/999999", adminTok, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("BUG-041: 删除未知站点应返回 404，实际 %d: %s", rec.Code, rec.Body.String())
	}
	rec = doBug041Req(t, h, http.MethodPost, "/api/v1/site/circuit/reset", adminTok, `{"id":999999}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("BUG-041: 未知站点熔断重置应返回 404，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

func testBUG042_046_LoggingTTLAndStrictJSONDecode(t *testing.T, h http.Handler, adminTok string) {

	// BUG-042: 负数 ttl_minutes 返回 400
	rec := doBug041Req(t, h, http.MethodPut, "/api/v1/system/logging/level", adminTok,
		`{"scope":"system","level":"INFO","ttl_minutes":-1}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("BUG-042: 负数 ttl_minutes 应返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// BUG-046: 尾随垃圾文本返回 400
	rec = doBug041Req(t, h, http.MethodPut, "/api/v1/system/logging/level", adminTok,
		`{"scope":"system","level":"INFO"} garbage`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("BUG-046: 尾随垃圾 JSON 应返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// BUG-046: 第二个 JSON 对象返回 400
	rec = doBug041Req(t, h, http.MethodPut, "/api/v1/system/logging/level", adminTok,
		`{"scope":"system","level":"INFO"} {"scope":"system","level":"DEBUG"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("BUG-046: 多个 JSON 对象应返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

func testBUG044_045_050_051_052_057_SubscribeGuards(t *testing.T, h http.Handler, adminTok, normalTok string) {

	// BUG-044: 未知 target_storage 返回 400
	rec := doBug041Req(t, h, http.MethodPost, "/api/v1/subscribe", adminTok,
		`{"name":"Fight Club","type":"movie","tmdbid":550,"state":"P","target_storage":"bt-nonexistent-storage"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("BUG-044: 未知 target_storage 应返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// BUG-050: 创建时注入空 missing_episodes/completed_episodes/lack_episode=0，后端忽略并重建 1..12 缺集
	rec = doBug041Req(t, h, http.MethodPost, "/api/v1/subscribe", adminTok,
		`{"name":"The Last of Us","type":"tv","tmdbid":100088,"season":1,"total_episode":12,"missing_episodes":{"1":[]},"completed_episodes":[1,2],"lack_episode":0,"state":"P"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("BUG-050: 创建订阅失败 %d: %s", rec.Code, rec.Body.String())
	}
	var subAddResp struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &subAddResp)
	tlouID := subAddResp.Data.ID

	getRec := doBug041Req(t, h, http.MethodGet, fmt.Sprintf("/api/v1/subscribe/%d", tlouID), adminTok, "")
	var subDetail chain.SubscribeRecord
	_ = json.Unmarshal(getRec.Body.Bytes(), &subDetail)
	if subDetail.LackEpisode != 12 || len(subDetail.MissingEpisodes["1"]) != 12 || len(subDetail.CompletedEpisodes) != 0 {
		t.Fatalf("BUG-050: 未忽略客户端注入运行态，got lack=%d missing=%v completed=%v",
			subDetail.LackEpisode, subDetail.MissingEpisodes, subDetail.CompletedEpisodes)
	}

	// BUG-045: PUT 矛盾集数 start_episode > total_episode 返回 400
	rec = doBug041Req(t, h, http.MethodPut, fmt.Sprintf("/api/v1/subscribe/%d", tlouID), adminTok,
		`{"start_episode":99,"total_episode":3,"lack_episode":7}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("BUG-045: 矛盾集数应返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// BUG-045: 合法修改 total_episode=5 同步重建缺集映射为 1..5
	rec = doBug041Req(t, h, http.MethodPut, fmt.Sprintf("/api/v1/subscribe/%d", tlouID), adminTok,
		`{"total_episode":5}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("BUG-045: 合法缩减 total_episode 失败 %d: %s", rec.Code, rec.Body.String())
	}
	getRec = doBug041Req(t, h, http.MethodGet, fmt.Sprintf("/api/v1/subscribe/%d", tlouID), adminTok, "")
	subDetail = chain.SubscribeRecord{}
	_ = json.Unmarshal(getRec.Body.Bytes(), &subDetail)
	if subDetail.TotalEpisode != 5 || subDetail.LackEpisode != 5 || len(subDetail.MissingEpisodes["1"]) != 5 {
		t.Fatalf("BUG-045: 修改 total_episode 后缺集未重建，got total=%d lack=%d missing=%v",
			subDetail.TotalEpisode, subDetail.LackEpisode, subDetail.MissingEpisodes)
	}

	// BUG-052: PUT 切换电视剧 TMDBID 100088 -> 1399，必须清空旧进度并按新剧(10集)重建
	rec = doBug041Req(t, h, http.MethodPut, fmt.Sprintf("/api/v1/subscribe/%d", tlouID), adminTok,
		`{"tmdbid":1399}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("BUG-052: 切换电视剧 tmdbid 失败 %d: %s", rec.Code, rec.Body.String())
	}
	getRec = doBug041Req(t, h, http.MethodGet, fmt.Sprintf("/api/v1/subscribe/%d", tlouID), adminTok, "")
	subDetail = chain.SubscribeRecord{}
	_ = json.Unmarshal(getRec.Body.Bytes(), &subDetail)
	if subDetail.TMDBID != 1399 || subDetail.TotalEpisode != 10 || subDetail.LackEpisode != 10 || len(subDetail.MissingEpisodes["1"]) != 10 {
		t.Fatalf("BUG-052: 切换 tmdbid 后剧集进度未按新剧重建，got tmdbid=%d total=%d lack=%d missing=%v",
			subDetail.TMDBID, subDetail.TotalEpisode, subDetail.LackEpisode, subDetail.MissingEpisodes)
	}

	// BUG-051: PUT 修改媒体标识为已存在订阅的 TMDBID 必须返回 409
	rec1 := doBug041Req(t, h, http.MethodPost, "/api/v1/subscribe", adminTok,
		`{"name":"Fight Club","type":"movie","tmdbid":550,"state":"P"}`)
	rec2 := doBug041Req(t, h, http.MethodPost, "/api/v1/subscribe", adminTok,
		`{"name":"The Matrix","type":"movie","tmdbid":603,"state":"P"}`)
	if rec1.Code != http.StatusOK || rec2.Code != http.StatusOK {
		t.Fatalf("BUG-051: 创建对比电影失败 %d / %d", rec1.Code, rec2.Code)
	}
	var add2 struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &add2)
	recDup := doBug041Req(t, h, http.MethodPut, fmt.Sprintf("/api/v1/subscribe/%d", add2.Data.ID), adminTok,
		`{"tmdbid":550}`)
	if recDup.Code != http.StatusConflict {
		t.Fatalf("BUG-051: PUT 修改为重复 TMDBID 应返回 409，实际 %d: %s", recDup.Code, recDup.Body.String())
	}

	// BUG-057: 普通用户创建订阅时伪造 username:"admin" 必须被强制归属 normal_user 且可自行删除
	recUserSub := doBug041Req(t, h, http.MethodPost, "/api/v1/subscribe", normalTok,
		`{"name":"User Own Movie","type":"movie","username":"admin","state":"P"}`)
	if recUserSub.Code != http.StatusOK {
		t.Fatalf("BUG-057: 普通用户创建订阅失败 %d: %s", recUserSub.Code, recUserSub.Body.String())
	}
	var userAdd struct {
		Data struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(recUserSub.Body.Bytes(), &userAdd)
	getUserSub := doBug041Req(t, h, http.MethodGet, fmt.Sprintf("/api/v1/subscribe/%d", userAdd.Data.ID), normalTok, "")
	var userSubDetail chain.SubscribeRecord
	_ = json.Unmarshal(getUserSub.Body.Bytes(), &userSubDetail)
	if userSubDetail.Username != "normal_user" {
		t.Fatalf("BUG-057: 普通用户伪造 username 未被强制覆盖，got=%q", userSubDetail.Username)
	}
	delUserSub := doBug041Req(t, h, http.MethodDelete, fmt.Sprintf("/api/v1/subscribe/%d", userAdd.Data.ID), normalTok, "")
	if delUserSub.Code != http.StatusOK {
		t.Fatalf("BUG-057: 创建者应能自行删除订阅，实际 %d: %s", delUserSub.Code, delUserSub.Body.String())
	}
}
func testBUG049_053_054_055_EnvWorkflowAndFilter(t *testing.T, h http.Handler, adminTok string) {

	// BUG-049: /system/env 小写 movie_rename_format 非法模板不可绕过校验
	rec := doBug041Req(t, h, http.MethodPost, "/api/v1/system/env", adminTok,
		`{"movie_rename_format":"{{title"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("BUG-049: 小写非法重命名模板应返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// BUG-053: 事件工作流缺 event_type 创建应返回 400
	rec = doBug041Req(t, h, http.MethodPost, "/api/v1/workflow", adminTok,
		`{"name":"bad-event-wf","trigger_type":"event","event_type":"","state":"W","actions":[{"id":"n1","type":"NoteAction","name":"备注","data":{}}],"flows":[]}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("BUG-053: 缺 event_type 的事件工作流应返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// BUG-054: 保存引用不存在自定义规则 ID 的 StructuredFilterProfiles 应返回 400
	rec = doBug041Req(t, h, http.MethodPost, "/api/v1/system/setting/StructuredFilterProfiles", adminTok,
		`[{"name":"bad-ref","enabled":true,"l1":{"include_rule_ids":["missing-custom-rule"]},"l2_tiers":[{"name":"T0","custom_rule_ids":["missing-custom-rule"]}]}]`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("BUG-054: 引用不存在自定义规则应返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}

	// BUG-054 / BUG-082 运行时 fail-closed 验证（缺失引用规则须返回配置错误或拒绝通过）
	eng := filter.NewEngine([]domain.StructuredFilterProfile{{
		Name:    "runtime-missing-ref",
		Enabled: true,
		L1:      domain.L1HardGates{IncludeRuleIDs: []string{"missing-custom-rule"}},
	}})
	dec, err := eng.Evaluate(context.Background(), "runtime-missing-ref", &domain.ParsedMedia{Title: "Test"}, &domain.TorrentInfo{Title: "Test 1080p"})
	if err == nil && (dec == nil || dec.Passed) {
		t.Fatalf("BUG-054/BUG-082: 运行时遇到缺失自定义规则必须 fail-closed 拦截或报错，实际 err=%v dec=%+v", err, dec)
	}

	// BUG-055: 同名结构化过滤规则组保存应返回 400
	rec = doBug041Req(t, h, http.MethodPost, "/api/v1/system/setting/StructuredFilterProfiles", adminTok,
		`[{"name":"bt2-dup","enabled":true,"l1":{"min_seeders":999}},{"name":"BT2-DUP","enabled":true,"l1":{"min_seeders":1}}]`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("BUG-055: 同名规则组应返回 400，实际 %d: %s", rec.Code, rec.Body.String())
	}
}

func testBUG056_MessageWebUserIsolation(t *testing.T, h http.Handler, database *db.DB, adminTok, normalTok string) {
	ctx := context.Background()

	_ = database.InsertMessage(ctx, &db.MessageRow{
		Channel: "Web",
		Title:   "Admin Private Secret",
		Text:    "only for admin",
		UserID:  "admin",
	})
	_ = database.InsertMessage(ctx, &db.MessageRow{
		Channel: "Web",
		Title:   "Broadcast Notice",
		Text:    "for everyone",
		UserID:  "",
	})
	_ = database.InsertMessage(ctx, &db.MessageRow{
		Channel: "Web",
		Title:   "Normal Own Msg",
		Text:    "for normal_user",
		UserID:  "normal_user",
	})

	// 普通用户查 /message/web 不得看到 Admin Private Secret
	rec := doBug041Req(t, h, http.MethodGet, "/api/v1/message/web?page=1&count=200", normalTok, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("BUG-056: 普通用户查 /message/web 失败 %d: %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "Admin Private Secret") {
		t.Fatalf("BUG-056: 普通用户越权读取了管理员私有消息: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Normal Own Msg") || !strings.Contains(rec.Body.String(), "Broadcast Notice") {
		t.Fatalf("BUG-056: 普通用户应能看到自身与广播消息: %s", rec.Body.String())
	}

	// 管理员可以看到全部消息
	recAdmin := doBug041Req(t, h, http.MethodGet, "/api/v1/message/web?page=1&count=200", adminTok, "")
	if !strings.Contains(recAdmin.Body.String(), "Admin Private Secret") {
		t.Fatalf("BUG-056: 管理员应能看到全部消息: %s", recAdmin.Body.String())
	}
}
