package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type recomputeInspectLibraryChecker struct {
	byTMDB      map[int]chain.LibraryPresence
	calls       atomic.Int32
	freshCalls  atomic.Int32
	lastWasLive atomic.Bool
}

func (c *recomputeInspectLibraryChecker) CheckLibraryPresence(ctx context.Context, sub *chain.SubscribeRecord) (chain.LibraryPresence, error) {
	c.calls.Add(1)
	if chain.IsFreshLibraryCheck(ctx) {
		c.freshCalls.Add(1)
	}
	if sub == nil {
		return chain.LibraryPresence{}, nil
	}
	if p, ok := c.byTMDB[sub.TMDBID]; ok {
		c.lastWasLive.Store(p.LiveQueried)
		return p, nil
	}
	return chain.LibraryPresence{}, nil
}

type recomputeStubMetaGW struct {
	detailByID map[string]*domain.MediaInfo
}

func (g *recomputeStubMetaGW) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (g *recomputeStubMetaGW) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}
func (g *recomputeStubMetaGW) GetMediaDetail(_ context.Context, _, id string, _ domain.MediaType) (*domain.MediaInfo, error) {
	if d := g.detailByID[id]; d != nil {
		cp := *d
		return &cp, nil
	}
	return nil, nil
}
func (g *recomputeStubMetaGW) RefreshMediaDetail(ctx context.Context, source, id string, mtype domain.MediaType) (*domain.MediaInfo, error) {
	return g.GetMediaDetail(ctx, source, id, mtype)
}
func (g *recomputeStubMetaGW) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (g *recomputeStubMetaGW) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (g *recomputeStubMetaGW) Discover(_ context.Context, _, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func boolPtrRecompute(v bool) *bool { return &v }

func TestSubscribeRecomputeProgress_CloudDeleteVariantBestVersionMultiVersionAndSeasonRefresh(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3899,
		ConfigDir:                        tmp,
		LogDir:                           filepath.Join(tmp, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmp, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "recompute_test_secret_key_01234567",
		ResourceSecretKey:                "recompute_test_res_secret_01234567",
		APIToken:                         "recompute_api_token_0123456789",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	cfg := config.NewManager(boot, database)
	bus := eventbus.New(64)
	logs, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logs.Close(ctx)
	authSvc := auth.NewService(boot, database, logs, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	libChecker := &recomputeInspectLibraryChecker{
		byTMDB: map[int]chain.LibraryPresence{
			910001: {LiveQueried: true, SeasonEpisodes: map[int][]int{1: {1, 3}}},
			910002: {LiveQueried: true, SeasonEpisodes: map[int][]int{1: {1, 2, 3}}},
			910003: {LiveQueried: true, SeasonEpisodes: map[int][]int{1: {1, 2, 3}}},
			910004: {LiveQueried: true, SeasonEpisodes: map[int][]int{1: {1, 2}}},
			910005: {LiveQueried: true, SeasonEpisodes: map[int][]int{1: {1, 2}}},
			910006: {LiveQueried: true, SeasonEpisodes: map[int][]int{1: {1, 2}}},
			910007: {LiveQueried: true, SeasonEpisodes: map[int][]int{0: {1}}},
			910008: {LiveQueried: true, SeasonEpisodes: map[int][]int{1: {1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}}},
			910009: {LiveQueried: true, MovieExists: true},
		},
	}

	metaGW := &recomputeStubMetaGW{
		detailByID: map[string]*domain.MediaInfo{
			"910005": {
				TMDBID: 910005,
				Title:  "Ongoing Expand Show",
				Type:   domain.MediaTypeTV,
				Seasons: map[int][]int{
					1: {1, 2, 3, 4, 5, 6, 7, 8},
				},
				Extra: map[string]any{"status": "Returning Series"},
			},
		},
	}
	mediaChain := chain.NewMediaChain(nil, metaGW)

	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:           subRepo,
		LibraryChecker: libChecker,
		MediaChain:     mediaChain,
	})
	srv := api.NewServer(api.Dependencies{
		Config:         cfg,
		DB:             database,
		Bus:            bus,
		Logs:           logs,
		Auth:           authSvc,
		FilterEngine:   filter.NewEngine(nil),
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
		MediaChain:     mediaChain,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	jwtToken := loginTestToken(t, ts.URL, boot.Superuser, boot.SuperuserPassword)

	// 场景 1：实时媒体服务器在线（LiveQueried=true）时：
	// - Emby 实时返回 [1, 3]（E02 已从 115/Emby 删除）
	// - transferhistory 中有 u115 E01/E02/E03（不得复活已删的云盘 E02）、本地在盘 E04（应恢复）、本地已删 E05（不得恢复）、本地在盘衍生变体 E06 纯享版（不得计为正片）
	ep4Local := filepath.Join(tmp, "media", "Show910001.S01E04.mkv")
	ep6Variant := filepath.Join(tmp, "media", "Show910001.S01E06.纯享版.mkv")
	if err := os.MkdirAll(filepath.Dir(ep4Local), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ep4Local, []byte("ep4"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ep6Variant, []byte("ep6-variant"), 0o644); err != nil {
		t.Fatal(err)
	}
	ep5Deleted := filepath.Join(tmp, "media", "Show910001.S01E05.deleted.mkv")

	for _, row := range []struct {
		src, dest, storage, ep string
	}{
		{"/dl/e1.mkv", "/115/Show/S01E01.mkv", "u115", "E01"},
		{"/dl/e2.mkv", "/115/Show/S01E02.mkv", "u115", "E02"},
		{"/dl/e3.mkv", "/115/Show/S01E03.mkv", "u115", "E03"},
		{"/dl/e4.mkv", ep4Local, "local", "E04"},
		{"/dl/e5.mkv", ep5Deleted, "local", "E05"},
		{"/dl/e6_pure.mkv", ep6Variant, "local", "E06"},
	} {
		if _, err := database.Exec(ctx,
			`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, seasons, episodes, status, date) VALUES (?, 'local', ?, ?, 'copy', '电视剧', '12 12 12', 910001, 'S01', ?, ?, '2026-12-01 10:00:00')`,
			row.src, row.dest, row.storage, row.ep, true,
		); err != nil {
			t.Fatal(err)
		}
	}

	sub1ID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:              "12 12 12",
		Type:              domain.MediaTypeTV,
		TMDBID:            910001,
		Season:            1,
		TotalEpisode:      8,
		StartEpisode:      1,
		LackEpisode:       5,
		CompletedEpisodes: []int{1, 2, 3},
		State:             chain.SubscribeStateHold,
		LastUpdate:        "2026-12-01 00:00:00",
		DecisionSummary: &chain.SubscribeDecisionHistory{
			HoldMode: true,
			Rounds:   []chain.DecisionRoundSummary{{RoundID: "r-hold-1", Trigger: "schedule"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 清空进度 -> 重算进度
	respClr, bodyClr := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub1ID, 10)+"/clear-progress", jwtToken, nil)
	if respClr.StatusCode != http.StatusOK {
		t.Fatalf("clear-progress status=%d body=%s", respClr.StatusCode, string(bodyClr))
	}
	prevFresh := libChecker.freshCalls.Load()
	respRec, bodyRec := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub1ID, 10)+"/recompute-progress", jwtToken, nil)
	if respRec.StatusCode != http.StatusOK {
		t.Fatalf("recompute-progress status=%d body=%s", respRec.StatusCode, string(bodyRec))
	}
	if libChecker.freshCalls.Load() != prevFresh+1 {
		t.Fatalf("recompute-progress 必须携带 WithFreshLibraryCheck 绕过 90s 缓存")
	}
	var rec1Resp struct {
		Success bool                  `json:"success"`
		Message string                `json:"message"`
		Data    chain.SubscribeRecord `json:"data"`
	}
	if err := json.Unmarshal(bodyRec, &rec1Resp); err != nil || !rec1Resp.Success {
		t.Fatalf("场景 1 响应解析失败: err=%v body=%s", err, string(bodyRec))
	}
	if !strings.Contains(rec1Resp.Message, "已完成 3 / 8 集") {
		t.Fatalf("场景 1 提示文案异常: %q", rec1Resp.Message)
	}
	if rec1Resp.Data.DecisionSummary == nil || rec1Resp.Data.DecisionSummary.HoldMode || len(rec1Resp.Data.DecisionSummary.Rounds) != 1 {
		t.Fatalf("场景 1 退出 H 态后响应中的 DecisionSummary 必须清理 HoldMode 且保留 Rounds: %+v", rec1Resp.Data.DecisionSummary)
	}

	sub1After, err := subRepo.GetSubscribe(ctx, sub1ID)
	if err != nil || sub1After == nil {
		t.Fatalf("GetSubscribe(sub1) failed: %v", err)
	}
	wantComp1 := []int{1, 3, 4}
	if !reflect.DeepEqual(sub1After.CompletedEpisodes, wantComp1) {
		t.Fatalf("场景 1 期望 CompletedEpisodes=%v（不得复活已删云盘 E02、已删本地 E05 及纯享变体 E06），实际=%v", wantComp1, sub1After.CompletedEpisodes)
	}
	if sub1After.LackEpisode != 5 || !reflect.DeepEqual(sub1After.MissingEpisodes["1"], []int{2, 5, 6, 7, 8}) {
		t.Fatalf("场景 1 缺集异常: lack=%d missing=%v", sub1After.LackEpisode, sub1After.MissingEpisodes)
	}
	if sub1After.State != chain.SubscribeStateRunning {
		t.Fatalf("场景 1 Hold 态重算发现缺集后应切回 R，实际 state=%q", sub1After.State)
	}
	if sub1After.DecisionSummary == nil || sub1After.DecisionSummary.HoldMode || len(sub1After.DecisionSummary.Rounds) != 1 {
		t.Fatalf("场景 1 DB 中的 DecisionSummary 必须清理 HoldMode 且保留历史轮次: %+v", sub1After.DecisionSummary)
	}
	if sub1After.LastUpdate == "" || sub1After.LastUpdate == "2026-12-01 00:00:00" {
		t.Fatalf("场景 1 重算后应刷新 LastUpdate，实际=%q", sub1After.LastUpdate)
	}

	// 场景 2：单条启用版本规则 + BestVersion=true：清空进度 -> 重算进度后 VersionProgress 同步恢复，后续 SyncActiveSubscribesWithLibrary 不得倒退回 0/8
	sub2ID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:         "Single BestVersion Rule",
		Type:         domain.MediaTypeTV,
		TMDBID:       910002,
		Season:       1,
		TotalEpisode: 8,
		StartEpisode: 1,
		LackEpisode:  8,
		BestVersion:  true,
		State:        chain.SubscribeStateRunning,
		VersionMode:  "all",
		VersionRules: []chain.VersionRule{
			{ID: "v-4k", Name: "4K洗版", Enabled: boolPtrRecompute(true), BestVersion: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub2ID, 10)+"/clear-progress", jwtToken, nil)
	respRec2, bodyRec2 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub2ID, 10)+"/recompute-progress", jwtToken, nil)
	if respRec2.StatusCode != http.StatusOK {
		t.Fatalf("场景 2 recompute 失败: status=%d body=%s", respRec2.StatusCode, string(bodyRec2))
	}
	sub2After, _ := subRepo.GetSubscribe(ctx, sub2ID)
	wantComp2 := []int{1, 2, 3}
	if !reflect.DeepEqual(sub2After.CompletedEpisodes, wantComp2) || !reflect.DeepEqual(sub2After.VersionProgress["v-4k"].CompletedEpisodes, wantComp2) || sub2After.LackEpisode != 5 {
		t.Fatalf("场景 2 单版本洗版重算进度未同步 VersionProgress: completed=%v vp=%+v lack=%d",
			sub2After.CompletedEpisodes, sub2After.VersionProgress["v-4k"], sub2After.LackEpisode)
	}
	// 随后执行定时库对齐，LackEpisode 与 VersionProgress 必须保持 3/8（lack=5）
	subChain.SyncActiveSubscribesWithLibrary(ctx)
	sub2Sync, _ := subRepo.GetSubscribe(ctx, sub2ID)
	if sub2Sync.LackEpisode != 5 || !reflect.DeepEqual(sub2Sync.VersionProgress["v-4k"].CompletedEpisodes, wantComp2) {
		t.Fatalf("场景 2 SyncActiveSubscribesWithLibrary 后进度倒退: lack=%d vp=%+v", sub2Sync.LackEpisode, sub2Sync.VersionProgress["v-4k"])
	}

	// 场景 3：双版本订阅（VersionMode=all）：v1 完成 [1,2]，v2 完成 [1]，重算必须按多版本口径收敛，不可用库 [1,2,3] 误覆写掉 v2 缺集
	sub3ID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:              "Dual Version Recompute",
		Type:              domain.MediaTypeTV,
		TMDBID:            910003,
		Season:            1,
		TotalEpisode:      4,
		StartEpisode:      1,
		LackEpisode:       4,
		CompletedEpisodes: []int{1, 2, 3},
		MissingEpisodes:   map[string][]int{"1": {1, 2, 3, 4}},
		State:             chain.SubscribeStatePaused,
		VersionMode:       "all",
		VersionRules: []chain.VersionRule{
			{ID: "v-1", Name: "4K", Enabled: boolPtrRecompute(true)},
			{ID: "v-2", Name: "1080p", Enabled: boolPtrRecompute(true)},
		},
		VersionProgress: map[string]chain.VersionProgress{
			"v-1": {CompletedEpisodes: []int{1, 2}},
			"v-2": {CompletedEpisodes: []int{1}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	respRec3, bodyRec3 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub3ID, 10)+"/recompute-progress", jwtToken, nil)
	if respRec3.StatusCode != http.StatusOK {
		t.Fatalf("场景 3 recompute 失败: status=%d body=%s", respRec3.StatusCode, string(bodyRec3))
	}
	sub3After, _ := subRepo.GetSubscribe(ctx, sub3ID)
	if !reflect.DeepEqual(sub3After.CompletedEpisodes, []int{1}) || sub3After.LackEpisode != 3 || !reflect.DeepEqual(sub3After.MissingEpisodes["1"], []int{2, 3, 4}) {
		t.Fatalf("场景 3 多版本重算口径异常: completed=%v lack=%d missing=%v vp=%+v",
			sub3After.CompletedEpisodes, sub3After.LackEpisode, sub3After.MissingEpisodes, sub3After.VersionProgress)
	}
	if sub3After.State != chain.SubscribeStatePaused {
		t.Fatalf("场景 3 暂停态 S 重算后必须保持 S，实际=%q", sub3After.State)
	}

	// 场景 4：SkipLibraryCheck=true 时不得查媒体库也不得从 transferhistory 回填
	sub4ID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:             "Skip Library Check Show",
		Type:             domain.MediaTypeTV,
		TMDBID:           910004,
		Season:           1,
		TotalEpisode:     4,
		StartEpisode:     1,
		LackEpisode:      4,
		SkipLibraryCheck: true,
		State:            chain.SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Exec(ctx,
		`INSERT INTO transferhistory (src, src_storage, dest, dest_storage, mode, type, title, tmdbid, seasons, episodes, status, date) VALUES ('/dl/s4.mkv', 'local', '/115/s4.mkv', 'u115', 'copy', '电视剧', 'Skip Library Check Show', 910004, 'S01', 'E01', ?, '2026-12-01 10:00:00')`,
		true,
	); err != nil {
		t.Fatal(err)
	}
	callsBeforeSkip := libChecker.calls.Load()
	respRec4, bodyRec4 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub4ID, 10)+"/recompute-progress", jwtToken, nil)
	if respRec4.StatusCode != http.StatusOK {
		t.Fatalf("场景 4 recompute 失败: status=%d body=%s", respRec4.StatusCode, string(bodyRec4))
	}
	if libChecker.calls.Load() != callsBeforeSkip {
		t.Fatalf("场景 4 SkipLibraryCheck=true 时不应调用 LibraryChecker")
	}
	sub4After, _ := subRepo.GetSubscribe(ctx, sub4ID)
	if len(sub4After.CompletedEpisodes) != 0 || sub4After.LackEpisode != 4 {
		t.Fatalf("场景 4 SkipLibraryCheck=true 不得从媒体库/整理历史回填: completed=%v lack=%d", sub4After.CompletedEpisodes, sub4After.LackEpisode)
	}

	// 场景 5：连载剧未手动锁定总集数时，重算应同步刷新 TMDB 新增集数（6 -> 8）并合并库内 [1,2]
	sub5ID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:         "Ongoing Expand Show",
		Type:         domain.MediaTypeTV,
		TMDBID:       910005,
		Season:       1,
		TotalEpisode: 6,
		StartEpisode: 1,
		LackEpisode:  6,
		State:        chain.SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	respRec5, bodyRec5 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub5ID, 10)+"/recompute-progress", jwtToken, nil)
	if respRec5.StatusCode != http.StatusOK {
		t.Fatalf("场景 5 recompute 失败: status=%d body=%s", respRec5.StatusCode, string(bodyRec5))
	}
	var rec5Resp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(bodyRec5, &rec5Resp); err != nil || !rec5Resp.Success {
		t.Fatalf("场景 5 响应解析失败: err=%v body=%s", err, string(bodyRec5))
	}
	sub5After, _ := subRepo.GetSubscribe(ctx, sub5ID)
	if sub5After.TotalEpisode != 8 || !reflect.DeepEqual(sub5After.CompletedEpisodes, []int{1, 2}) || sub5After.LackEpisode != 6 {
		t.Fatalf("场景 5 连载扩集重算异常: total=%d completed=%v lack=%d", sub5After.TotalEpisode, sub5After.CompletedEpisodes, sub5After.LackEpisode)
	}

	// 场景 6：ManualTotalEpisode=true 锁定总集数时，重算不得被 TMDB 自动扩集
	sub6ID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:               "Manual Locked Show",
		Type:               domain.MediaTypeTV,
		TMDBID:             910005,
		Season:             1,
		TotalEpisode:       6,
		ManualTotalEpisode: true,
		StartEpisode:       1,
		LackEpisode:        6,
		State:              chain.SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	respRec6, bodyRec6 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub6ID, 10)+"/recompute-progress", jwtToken, nil)
	if respRec6.StatusCode != http.StatusOK {
		t.Fatalf("场景 6 recompute 失败: status=%d body=%s", respRec6.StatusCode, string(bodyRec6))
	}
	sub6After, _ := subRepo.GetSubscribe(ctx, sub6ID)
	if sub6After.TotalEpisode != 6 || sub6After.LackEpisode != 4 {
		t.Fatalf("场景 6 ManualTotalEpisode=true 不得扩集: total=%d lack=%d", sub6After.TotalEpisode, sub6After.LackEpisode)
	}

	// 场景 7：多版本 VersionMode=any 清空进度 -> 重算应从媒体库恢复进度，不得把主完成集洗回 0
	sub7ID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:         "Any Mode MultiVersion",
		Type:         domain.MediaTypeTV,
		TMDBID:       910006,
		Season:       1,
		TotalEpisode: 4,
		StartEpisode: 1,
		LackEpisode:  4,
		State:        chain.SubscribeStateRunning,
		VersionMode:  "any",
		VersionRules: []chain.VersionRule{
			{ID: "v-a", Name: "版本A", Enabled: boolPtrRecompute(true)},
			{ID: "v-b", Name: "版本B", Enabled: boolPtrRecompute(true)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub7ID, 10)+"/clear-progress", jwtToken, nil)
	respRec7, bodyRec7 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub7ID, 10)+"/recompute-progress", jwtToken, nil)
	if respRec7.StatusCode != http.StatusOK {
		t.Fatalf("场景 7 recompute 失败: status=%d body=%s", respRec7.StatusCode, string(bodyRec7))
	}
	sub7After, _ := subRepo.GetSubscribe(ctx, sub7ID)
	if !reflect.DeepEqual(sub7After.CompletedEpisodes, []int{1, 2}) || sub7After.LackEpisode != 2 {
		t.Fatalf("场景 7 any 模式多版本重算应恢复库内 [1,2]: completed=%v lack=%d vp=%+v", sub7After.CompletedEpisodes, sub7After.LackEpisode, sub7After.VersionProgress)
	}

	// 场景 8：Season=0 特别季（仅通过 MissingEpisodes["0"] 标记）清空进度 -> 重算必须保留 Season=0 与 key "0"
	sub8ID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:            "Special Season 0",
		Type:            domain.MediaTypeTV,
		TMDBID:          910007,
		Season:          0,
		TotalEpisode:    3,
		StartEpisode:    1,
		LackEpisode:     3,
		MissingEpisodes: map[string][]int{"0": {1, 2, 3}},
		State:           chain.SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	respClr8, bodyClr8 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub8ID, 10)+"/clear-progress", jwtToken, nil)
	if respClr8.StatusCode != http.StatusOK {
		t.Fatalf("场景 8 clear-progress 失败: status=%d body=%s", respClr8.StatusCode, string(bodyClr8))
	}
	respRec8, bodyRec8 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub8ID, 10)+"/recompute-progress", jwtToken, nil)
	if respRec8.StatusCode != http.StatusOK {
		t.Fatalf("场景 8 recompute 失败: status=%d body=%s", respRec8.StatusCode, string(bodyRec8))
	}
	sub8After, _ := subRepo.GetSubscribe(ctx, sub8ID)
	if sub8After.Season != 0 || !reflect.DeepEqual(sub8After.CompletedEpisodes, []int{1}) || !reflect.DeepEqual(sub8After.MissingEpisodes["0"], []int{2, 3}) {
		t.Fatalf("场景 8 特别季 S00 被误篡改: season=%d completed=%v missing=%v", sub8After.Season, sub8After.CompletedEpisodes, sub8After.MissingEpisodes)
	}

	// 场景 9：TotalEpisode < StartEpisode（如第 13 集起追但总集数暂报 12）：不得标记 vp.Completed=true，提示不得误报已完成 12/12
	sub9ID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:         "Cour2 Future Start",
		Type:         domain.MediaTypeTV,
		TMDBID:       910008,
		Season:       1,
		TotalEpisode: 12,
		StartEpisode: 13,
		LackEpisode:  0,
		State:        chain.SubscribeStateRunning,
		VersionMode:  "all",
		VersionRules: []chain.VersionRule{
			{ID: "v-c2", Name: "默认", Enabled: boolPtrRecompute(true)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	respRec9, bodyRec9 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub9ID, 10)+"/recompute-progress", jwtToken, nil)
	if respRec9.StatusCode != http.StatusOK {
		t.Fatalf("场景 9 recompute 失败: status=%d body=%s", respRec9.StatusCode, string(bodyRec9))
	}
	var rec9Resp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(bodyRec9, &rec9Resp); err != nil || !rec9Resp.Success || !strings.Contains(rec9Resp.Message, "超出当前总集数") {
		t.Fatalf("场景 9 提示应标明起追集超出当前总集数，实际=%s", string(bodyRec9))
	}
	sub9After, _ := subRepo.GetSubscribe(ctx, sub9ID)
	if sub9After.VersionProgress["v-c2"].Completed {
		t.Fatalf("场景 9 TotalEpisode < StartEpisode 不得误判版本已完成: %+v", sub9After.VersionProgress["v-c2"])
	}

	// 场景 10：电影订阅清空进度（LackEpisode=1）-> 重算进度（在库恢复 CompletedEpisodes=[0], LackEpisode=0）
	sub10ID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:              "In Library Movie",
		Type:              domain.MediaTypeMovie,
		TMDBID:            910009,
		CompletedEpisodes: []int{0},
		LackEpisode:       0,
		State:             chain.SubscribeStateRunning,
	})
	if err != nil {
		t.Fatal(err)
	}
	respClr10, bodyClr10 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub10ID, 10)+"/clear-progress", jwtToken, nil)
	if respClr10.StatusCode != http.StatusOK {
		t.Fatalf("场景 10 clear-progress 失败: status=%d body=%s", respClr10.StatusCode, string(bodyClr10))
	}
	sub10Cleared, _ := subRepo.GetSubscribe(ctx, sub10ID)
	if len(sub10Cleared.CompletedEpisodes) != 0 || sub10Cleared.LackEpisode != 1 {
		t.Fatalf("场景 10 电影清空进度后期望 completed=[] lack=1，实际 completed=%v lack=%d", sub10Cleared.CompletedEpisodes, sub10Cleared.LackEpisode)
	}
	respRec10, bodyRec10 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub10ID, 10)+"/recompute-progress", jwtToken, nil)
	if respRec10.StatusCode != http.StatusOK {
		t.Fatalf("场景 10 recompute 失败: status=%d body=%s", respRec10.StatusCode, string(bodyRec10))
	}
	var rec10Resp struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(bodyRec10, &rec10Resp); err != nil || !rec10Resp.Success || !strings.Contains(rec10Resp.Message, "媒体库已存在") {
		t.Fatalf("场景 10 电影在库重算提示异常: %s", string(bodyRec10))
	}
	sub10After, _ := subRepo.GetSubscribe(ctx, sub10ID)
	if !reflect.DeepEqual(sub10After.CompletedEpisodes, []int{0}) || sub10After.LackEpisode != 0 {
		t.Fatalf("场景 10 电影重算后期望 completed=[0] lack=0，实际 completed=%v lack=%d", sub10After.CompletedEpisodes, sub10After.LackEpisode)
	}

	// 场景 11：普通用户越权调用他人订阅 clear-progress 与 recompute-progress 均返回 403
	pwHash, err := auth.HashPassword("Normal@2026!")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.CreateUser(ctx, &db.User{
		Name:           "otheruser",
		HashedPassword: pwHash,
		IsActive:       true,
		IsSuperuser:    false,
	}); err != nil {
		t.Fatal(err)
	}
	otherTok := loginTestToken(t, ts.URL, "otheruser", "Normal@2026!")
	rForbidClr, _ := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub1ID, 10)+"/clear-progress", otherTok, nil)
	if rForbidClr.StatusCode != http.StatusForbidden {
		t.Fatalf("场景 11 非管理员清空他人订阅应返回 403，实际=%d", rForbidClr.StatusCode)
	}
	rForbidRec, _ := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/subscribe/"+strconv.FormatInt(sub1ID, 10)+"/recompute-progress", otherTok, nil)
	if rForbidRec.StatusCode != http.StatusForbidden {
		t.Fatalf("场景 11 非管理员重算他人订阅应返回 403，实际=%d", rForbidRec.StatusCode)
	}
}
