package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
)

type manualEpStubMetaGW struct {
	detail *domain.MediaInfo
}

func (g manualEpStubMetaGW) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (g manualEpStubMetaGW) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}
func (g manualEpStubMetaGW) GetMediaDetail(_ context.Context, _, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	return g.detail, nil
}
func (g manualEpStubMetaGW) RefreshMediaDetail(_ context.Context, _, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	return g.detail, nil
}
func (g manualEpStubMetaGW) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (g manualEpStubMetaGW) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (g manualEpStubMetaGW) Discover(_ context.Context, _, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

func TestSubscribeAPI_ClearTotalEpisodeClearsManualLockAndRebuilds(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3801,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "sub_manual_ep_test_secret_001",
		ResourceSecretKey:                "sub_manual_ep_test_res_001",
		APIToken:                         "sub_manual_ep_test_token_001",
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
		t.Fatal(err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logMgr.Close(ctx) }()
	bus := eventbus.New(32)
	defer bus.Close()
	lru := cache.NewShardedLRU(64, 4)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	metaGW := manualEpStubMetaGW{
		detail: &domain.MediaInfo{
			Title:   "Manual Reset Show",
			Type:    domain.MediaTypeTV,
			TMDBID:  990051,
			Seasons: map[int][]int{
				1: {1, 2, 3, 4, 5, 6, 7, 8},
				2: {1, 2, 3, 4, 5, 6, 7, 8},
			},
		},
	}
	mediaChain := chain.NewMediaChain(nil, metaGW)
	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:       subRepo,
		MediaChain: mediaChain,
	})

	srv := api.NewServer(api.Dependencies{
		Config:         cfgMgr,
		DB:             database,
		Logs:           logMgr,
		Cache:          lru,
		Bus:            bus,
		Auth:           authSvc,
		SubscribeRepo:  subRepo,
		SubscribeChain: subChain,
		MediaChain:     mediaChain,
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "Admin@2026!")
	loginResp, err := http.PostForm(ts.URL+"/api/v1/login/access-token", form)
	if err != nil || loginResp.StatusCode != http.StatusOK {
		t.Fatalf("登录失败: resp=%v err=%v", loginResp, err)
	}
	var loginBody struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(loginResp.Body).Decode(&loginBody); err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()

	// 1. 先创建手动锁定 4 集的订阅
	subID, err := subChain.AddSubscribe(ctx, &chain.SubscribeRecord{
		Name:               "Manual Reset Show",
		Type:               domain.MediaTypeTV,
		TMDBID:             990051,
		Season:             1,
		TotalEpisode:       4,
		ManualTotalEpisode: true,
		State:              chain.SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe failed: %v", err)
	}

	// 2. 通过 PUT 清空总集数（total_episode: 0, manual_total_episode: false）
	reqBody, _ := json.Marshal(map[string]any{
		"id":                   subID,
		"total_episode":        0,
		"manual_total_episode": false,
	})
	req, err := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/subscribe/", bytes.NewReader(reqBody))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+loginBody.AccessToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /subscribe/ status=%d", resp.StatusCode)
	}

	// 3. 验证 ManualTotalEpisode 已清为 false，note.manual_total_episode 已删除，且 TotalEpisode 已从 TMDB 重算为 8
	updated, err := subRepo.GetSubscribe(ctx, subID)
	if err != nil || updated == nil {
		t.Fatalf("GetSubscribe failed: %v", err)
	}
	if updated.ManualTotalEpisode {
		t.Fatalf("expected ManualTotalEpisode=false after clearing total_episode")
	}
	if _, exists := updated.Note["manual_total_episode"]; exists {
		t.Fatalf("expected note.manual_total_episode deleted, got %+v", updated.Note)
	}
	if updated.TotalEpisode != 8 {
		t.Fatalf("expected TotalEpisode rebuilt from TMDB(8), got %d", updated.TotalEpisode)
	}

	// 4. 再测试：仅点击解锁按钮（保留 total_episode: 4 不清空，显式传 manual_total_episode: false），后端应立即解除锁定并从 TMDB 刷新至 8 集
	subID2, err := subChain.AddSubscribe(ctx, &chain.SubscribeRecord{
		Name:               "Manual Unlock Show",
		Type:               domain.MediaTypeTV,
		TMDBID:             990051,
		Season:             2,
		TotalEpisode:       4,
		ManualTotalEpisode: true,
		State:              chain.SubscribeStateRunning,
	}, true, false)
	if err != nil {
		t.Fatalf("AddSubscribe #2 failed: %v", err)
	}
	unlockBody, _ := json.Marshal(map[string]any{
		"id":                   subID2,
		"total_episode":        4,
		"manual_total_episode": false,
	})
	req2, err := http.NewRequest(http.MethodPut, ts.URL+"/api/v1/subscribe/", bytes.NewReader(unlockBody))
	if err != nil {
		t.Fatal(err)
	}
	req2.Header.Set("Authorization", "Bearer "+loginBody.AccessToken)
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("PUT unlock /subscribe/ status=%d", resp2.StatusCode)
	}
	unlocked, err := subRepo.GetSubscribe(ctx, subID2)
	if err != nil || unlocked == nil {
		t.Fatalf("GetSubscribe #2 failed: %v", err)
	}
	if unlocked.ManualTotalEpisode {
		t.Fatalf("expected ManualTotalEpisode=false after unlock")
	}
	if unlocked.TotalEpisode != 8 {
		t.Fatalf("expected TotalEpisode auto-refreshed to 8 on unlock, got %d", unlocked.TotalEpisode)
	}
}
