package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/filter"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type group2StubMetaGateway struct{}

func (group2StubMetaGateway) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (group2StubMetaGateway) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}
func (group2StubMetaGateway) GetMediaDetail(_ context.Context, _, mediaID string, mtype domain.MediaType) (*domain.MediaInfo, error) {
	switch mediaID {
	case "550":
		return &domain.MediaInfo{
			Title:       "搏击俱乐部",
			Year:        "1999",
			Type:        domain.MediaTypeMovie,
			TMDBID:      550,
			IMDBID:      "tt0137523",
			PosterPath:  "/fight_club.jpg",
			Overview:    "Fight Club overview",
			VoteAverage: 8.4,
		}, nil
	case "551":
		return &domain.MediaInfo{
			Title:        "波塞冬历险",
			Year:         "1972",
			Type:         domain.MediaTypeMovie,
			TMDBID:       551,
			IMDBID:       "tt0069113",
			PosterPath:   "/poseidon.jpg",
			BackdropPath: "/poseidon_bg.jpg",
			Overview:     "The Poseidon Adventure overview",
			VoteAverage:  7.1,
		}, nil
	case "100088":
		return &domain.MediaInfo{
			Title:            "最后生还者",
			Year:             "2023",
			Type:             mtype,
			TMDBID:           100088,
			NumberOfSeasons:  2,
			NumberOfEpisodes: 16,
			Seasons: map[int][]int{
				1: {1, 2, 3, 4, 5, 6, 7, 8, 9},
				2: {1, 2, 3, 4, 5, 6, 7},
			},
		}, nil
	default:
		return nil, fmt.Errorf("media %s not found", mediaID)
	}
}
func (group2StubMetaGateway) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]chain.EpisodeAirDate, error) {
	return nil, nil
}
func (group2StubMetaGateway) GetEpisodeGroups(_ context.Context, _ int) ([]chain.EpisodeGroupSummary, error) {
	return nil, nil
}
func (group2StubMetaGateway) Discover(_ context.Context, _, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

type group2TestEnv struct {
	ts         *httptest.Server
	token      string
	db         *db.DB
	bus        *eventbus.Bus
	filterEng  *filter.Engine
	catMatcher *metainfo.CategoryMatcher
	subRepo    *chain.DBSubscribeRepository
	configDir  string
	cleanup    func()
}

func newGroup2TestEnv(t *testing.T) *group2TestEnv {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3802,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "group2_test_secret_key_0123456789",
		ResourceSecretKey:                "group2_test_res_secret_0123456789",
		APIToken:                         "group2_api_token_0123456789",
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
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{
		LogDir:       boot.LogDir,
		DefaultLevel: "INFO",
	})
	if err != nil {
		t.Fatal(err)
	}
	bus := eventbus.New(64)
	lru := cache.NewShardedLRU(256, 4)
	filterEng := filter.NewEngine([]domain.StructuredFilterProfile{
		filter.DefaultStructuredProfile(),
		{Name: "4K优选", Enabled: true},
	})
	catMatcher, err := metainfo.NewCategoryMatcherFromFile(filepath.Join(tmpDir, "category.yaml"), api.DefaultCategoryYAML)
	if err != nil {
		t.Fatal(err)
	}
	dlMgr := downloader.NewMultiManager(nil)
	_, _ = dlMgr.Register(downloader.InstanceConfig{
		Name:    "qB-Main",
		Type:    downloader.TypeQBittorrent,
		Host:    "http://127.0.0.1:18080",
		Default: true,
		Enabled: true,
	})
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	lexEng := metainfo.NewEngine(metainfo.ParseOptions{})
	mediaChain := chain.NewMediaChain(lexEng, group2StubMetaGateway{})
	subRepo := chain.NewDBSubscribeRepository(database)
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:       subRepo,
		MediaChain: mediaChain,
		Recognizer: lexEng,
		Filter:     filterEng,
		Events:     bus,
	})
	srv := api.NewServer(api.Dependencies{
		Config:          cfgMgr,
		DB:              database,
		Logs:            logMgr,
		Cache:           lru,
		Bus:             bus,
		Auth:            authSvc,
		Recognizer:      lexEng,
		Filter:          filterEng,
		LexEngine:       lexEng,
		FilterEngine:    filterEng,
		CategoryMatcher: catMatcher,
		Downloader:      dlMgr,
		MediaChain:      mediaChain,
		SubscribeChain:  subChain,
		SubscribeRepo:   subRepo,
	})
	ts := httptest.NewServer(srv.Handler())
	tok := loginTestToken(t, ts.URL, "admin", "Admin@2026!")

	return &group2TestEnv{
		ts:         ts,
		token:      tok,
		db:         database,
		bus:        bus,
		filterEng:  filterEng,
		catMatcher: catMatcher,
		subRepo:    subRepo,
		configDir:  tmpDir,
		cleanup: func() {
			ts.Close()
			bus.Close()
			_ = logMgr.Close(context.Background())
			_ = database.Close()
		},
	}
}

func doRawAuthed(t *testing.T, method, targetURL, token, contentType string, rawBody []byte) (*http.Response, []byte) {
	t.Helper()
	var reader io.Reader
	if rawBody != nil {
		reader = bytes.NewReader(rawBody)
	}
	req, err := http.NewRequest(method, targetURL, reader)
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, data
}

func TestGroup2_SubscribeValidationConcurrencyAndUpdateConsistency(t *testing.T) {
	env := newGroup2TestEnv(t)
	defer env.cleanup()
	ctx := context.Background()

	// 1. BUG-006 & BUG-028: 非法媒体类型、负数 ID/季/集、不存在站点/下载器/规则组、非法保存路径全部返回 400/403
	safeSaveDir := filepath.Join(t.TempDir(), "downloads")
	invalidSubPayloads := []struct {
		name string
		body map[string]any
	}{
		{"empty_type", map[string]any{"name": "t", "type": "", "tmdbid": 550}},
		{"unknown_type", map[string]any{"name": "t", "type": "xxx", "tmdbid": 550}},
		{"neg_tmdbid", map[string]any{"name": "t", "type": "电影", "tmdbid": -1}},
		{"neg_season", map[string]any{"name": "t", "type": "电视剧", "tmdbid": 100088, "season": -5}},
		{"huge_season", map[string]any{"name": "t", "type": "电视剧", "tmdbid": 100088, "season": 999}},
		{"out_of_tmdb_season", map[string]any{"name": "t", "type": "电视剧", "tmdbid": 100088, "season": 25}},
		{"neg_start_episode", map[string]any{"name": "t", "type": "电视剧", "tmdbid": 100088, "season": 1, "start_episode": -5}},
		{"nonexistent_site", map[string]any{"name": "t", "type": "电影", "tmdbid": 550, "sites": []int64{999999}}},
		{"nonexistent_downloader", map[string]any{"name": "t", "type": "电影", "tmdbid": 550, "downloader": "nonexistent"}},
		{"nonexistent_filter_group", map[string]any{"name": "t", "type": "电影", "tmdbid": 550, "filter_groups": []string{"no_such_profile"}}},
		{"traversal_save_path", map[string]any{"name": "t", "type": "电影", "tmdbid": 550, "save_path": "/../etc"}},
		{"relative_save_path", map[string]any{"name": "t", "type": "电影", "tmdbid": 550, "save_path": "relative/path"}},
		{"protected_config_save_path", map[string]any{"name": "t", "type": "电影", "tmdbid": 550, "save_path": "/config"}},
		{"protected_instance_cfg_dir", map[string]any{"name": "t", "type": "电影", "tmdbid": 550, "save_path": env.configDir}},
	}
	for _, tc := range invalidSubPayloads {
		resp, body := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/subscribe", env.token, tc.body)
		if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s: 期望 400/403 拒绝落库，实际 status=%d body=%s", tc.name, resp.StatusCode, string(body))
		}
	}

	// 2. BUG-017: 10 线程 HTTP 并发创建同一 tmdbid=603 订阅，仅 1 条创建成功
	const conc = 10
	var (
		wg      sync.WaitGroup
		gate    = make(chan struct{})
		succCnt atomic.Int32
	)
	for i := 0; i < conc; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-gate
			resp, body := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/subscribe", env.token, map[string]any{
				"name":      "黑客帝国",
				"type":      "电影",
				"tmdbid":    603,
				"state":     "S",
				"save_path": safeSaveDir,
			})
			var out struct {
				Success bool `json:"success"`
			}
			_ = json.Unmarshal(body, &out)
			if resp.StatusCode == http.StatusOK && out.Success {
				succCnt.Add(1)
			}
		}()
	}
	close(gate)
	wg.Wait()
	if succCnt.Load() != 1 {
		t.Fatalf("10 线程并发 POST /api/v1/subscribe 应仅 1 条成功，实际=%d", succCnt.Load())
	}

	// 3. BUG-028 (3 & 4): 创建 Fight Club (tmdbid=550)，测试 PUT /api/v1/subscribe/{id} 修改 tmdbid 与防篡改 username / 回读一致性
	addResp, addBody := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/subscribe", env.token, map[string]any{
		"name":   "搏击俱乐部",
		"type":   "电影",
		"tmdbid": 550,
		"state":  "S",
	})
	var addOut struct {
		Success bool `json:"success"`
		Data    struct {
			ID int64 `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(addBody, &addOut); err != nil || addResp.StatusCode != http.StatusOK || !addOut.Success {
		t.Fatalf("创建 Fight Club 订阅失败: %d %s", addResp.StatusCode, string(addBody))
	}
	subID := addOut.Data.ID

	// 修改为不存在元数据的 tmdbid=999999 -> 必须 400 拒绝
	badTMDBResp, _ := doAuthedJSON(t, http.MethodPut, fmt.Sprintf("%s/api/v1/subscribe/%d", env.ts.URL, subID), env.token, map[string]any{
		"tmdbid": 999999,
	})
	if badTMDBResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("更新为无法验证的 tmdbid 应返回 400，实际=%d", badTMDBResp.StatusCode)
	}

	// 修改为有效 tmdbid=551，同时携带 username:"someone_else" 与未映射字段 team:"team"
	putResp, putBody := doAuthedJSON(t, http.MethodPut, fmt.Sprintf("%s/api/v1/subscribe/%d", env.ts.URL, subID), env.token, map[string]any{
		"tmdbid":   551,
		"year":     2000,
		"username": "someone_else",
		"team":     "team",
	})
	if putResp.StatusCode != http.StatusOK {
		t.Fatalf("更新为有效 tmdbid=551 应成功，实际=%d body=%s", putResp.StatusCode, string(putBody))
	}
	var putOut struct {
		Success bool                  `json:"success"`
		Data    chain.SubscribeRecord `json:"data"`
	}
	if err := json.Unmarshal(putBody, &putOut); err != nil || !putOut.Success {
		t.Fatalf("解析 PUT 响应失败: %v %s", err, string(putBody))
	}
	if putOut.Data.Username != "admin" {
		t.Fatalf("通用 PUT 严禁篡改或回显伪造的 username: got=%q", putOut.Data.Username)
	}
	if putOut.Data.IMDBID != "tt0069113" || putOut.Data.Poster != "/poseidon.jpg" || putOut.Data.Year != "1972" || putOut.Data.Name != "波塞冬历险" {
		t.Fatalf("修改 tmdbid 后必须同步刷新权威元数据，实际: %+v", putOut.Data)
	}
	persisted, _ := env.subRepo.GetSubscribe(ctx, subID)
	if persisted.Username != putOut.Data.Username || persisted.IMDBID != putOut.Data.IMDBID || persisted.Poster != putOut.Data.Poster {
		t.Fatalf("PUT 响应与 DB 持久化记录不一致: put=%+v db=%+v", putOut.Data, persisted)
	}

	// 4. BUG-012 & BUG-025 (订阅部分): 非法 state -> 400；不存在 ID 的 status/delete/history -> 404
	stBadResp, _ := doAuthedJSON(t, http.MethodPut, fmt.Sprintf("%s/api/v1/subscribe/status/%d", env.ts.URL, subID), env.token, map[string]any{
		"state": "INVALID_STATE",
	})
	if stBadResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法 state 应返回 400，实际=%d", stBadResp.StatusCode)
	}
	st404Resp, _ := doAuthedJSON(t, http.MethodPut, env.ts.URL+"/api/v1/subscribe/status/999999", env.token, map[string]any{
		"state": "S",
	})
	if st404Resp.StatusCode != http.StatusNotFound {
		t.Fatalf("不存在订阅切换状态应返回 404，实际=%d", st404Resp.StatusCode)
	}
	del404Resp, _ := doAuthedJSON(t, http.MethodDelete, env.ts.URL+"/api/v1/subscribe/999999", env.token, nil)
	if del404Resp.StatusCode != http.StatusNotFound {
		t.Fatalf("删除不存在订阅应返回 404，实际=%d", del404Resp.StatusCode)
	}
	hist404Resp, _ := doAuthedJSON(t, http.MethodDelete, env.ts.URL+"/api/v1/subscribe/history/999999", env.token, nil)
	if hist404Resp.StatusCode != http.StatusNotFound {
		t.Fatalf("删除不存在订阅历史应返回 404，实际=%d", hist404Resp.StatusCode)
	}
}

func TestGroup2_FilterRuleTestAndSystemSettingsValidation(t *testing.T) {
	env := newGroup2TestEnv(t)
	defer env.cleanup()
	ctx := context.Background()

	// 1. BUG-013: ruletest 对不存在规则组返回 400，而非 passed=true
	rtResp, rtBody := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/system/ruletest?title=Fight+Club+1999+1080p&rulegroup_name=no_such_profile", env.token, nil)
	if rtResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("ruletest 不存在规则组应返回 400，实际=%d body=%s", rtResp.StatusCode, string(rtBody))
	}

	// ruletest/pk inline 非法正则与不存在规则组名均返回 400
	pkBadRegexResp, _ := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/system/ruletest/pk", env.token, map[string]any{
		"profile": map[string]any{
			"name":    "bad_inline",
			"enabled": true,
			"l1":      map[string]any{"exclude_patterns": []string{"[("}},
		},
		"candidates": []map[string]any{{"title": "Fight.Club.1999.1080p.BluRay.x264", "seeders": 20}},
	})
	if pkBadRegexResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("ruletest/pk 含非法正则应返回 400，实际=%d", pkBadRegexResp.StatusCode)
	}

	pkMissingResp, _ := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/system/ruletest/pk", env.token, map[string]any{
		"profile_name": "no_such_profile",
		"candidates":   []map[string]any{{"title": "Fight.Club.1999.1080p.BluRay.x264", "seeders": 20}},
	})
	if pkMissingResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("ruletest/pk 不存在规则组应返回 400，实际=%d", pkMissingResp.StatusCode)
	}

	// 2. BUG-026: handleSetSetting 严格校验类型与语法，非法值不写库
	badSettings := []struct {
		key string
		raw string
	}{
		{"StructuredFilterProfiles", `"not-an-array"`},
		{"StructuredFilterProfiles", `[{"name":"","enabled":true}]`},
		{"StructuredFilterProfiles", `[{"name":"bad","enabled":true,"l1":{"exclude_patterns":["[("]}}]`},
		{"CustomFilterRules", `"not-an-array"`},
		{"CustomFilterRules", `[{"id":"r1","name":"bad","include":"[("}]`},
		{"SearchFilterRuleGroups", `"not-an-array"`},
		{"SubscribeFilterRuleGroups", `[123]`},
		{"BestVersionFilterRuleGroups", `{"bad":1}`},
		{"MOVIE_RENAME_FORMAT", `"{{title"`},
		{"TV_RENAME_FORMAT", `[1,2,3]`},
	}
	for _, tc := range badSettings {
		resp, body := doRawAuthed(t, http.MethodPost, env.ts.URL+"/api/v1/system/setting/"+tc.key, env.token, "application/json", []byte(tc.raw))
		if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusUnprocessableEntity {
			t.Fatalf("setting %s=%s 期望 400/422 拒绝，实际=%d body=%s", tc.key, tc.raw, resp.StatusCode, string(body))
		}
		if _, found, _ := env.db.GetConfig(ctx, tc.key); found {
			t.Fatalf("非法配置 %s 不应落库！", tc.key)
		}
	}

	// 验证合法重命名模板与合法规则组正常保存
	okTplResp, _ := doRawAuthed(t, http.MethodPost, env.ts.URL+"/api/v1/system/setting/MOVIE_RENAME_FORMAT", env.token, "application/json", []byte(`"{{title}} ({{year}})/{{title}}{{fileExt}}"`))
	if okTplResp.StatusCode != http.StatusOK {
		t.Fatalf("合法重命名模板保存失败: %d", okTplResp.StatusCode)
	}
}

func TestGroup2_CategoryDualEndpointSyncAndLoggingDisposition(t *testing.T) {
	env := newGroup2TestEnv(t)
	defer env.cleanup()

	// 1. BUG-023: /api/v1/system/category 保存后，/api/v1/media/category/config/raw 必须返回完全一致的新内容
	updatedYAML := strings.TrimSpace(api.DefaultCategoryYAML) + "\n# sync-probe-comment-2026\n"
	putSysResp, putSysBody := doAuthedJSON(t, http.MethodPut, env.ts.URL+"/api/v1/system/category", env.token, map[string]any{
		"yaml": updatedYAML,
	})
	if putSysResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /system/category 失败: %d %s", putSysResp.StatusCode, string(putSysBody))
	}

	_, rawBody := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/media/category/config/raw", env.token, nil)
	if !strings.Contains(string(rawBody), "# sync-probe-comment-2026") {
		t.Fatalf("/media/category/config/raw 未与 /system/category 同步: %s", string(rawBody))
	}

	// 反向通过 /media/category/config/raw 保存，再从 /system/category 读取同样一致
	updatedYAML2 := strings.TrimSpace(api.DefaultCategoryYAML) + "\n# reverse-sync-comment\n"
	putMediaResp, _ := doAuthedJSON(t, http.MethodPut, env.ts.URL+"/api/v1/media/category/config/raw", env.token, map[string]any{
		"content": updatedYAML2,
	})
	if putMediaResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /media/category/config/raw 失败: %d", putMediaResp.StatusCode)
	}
	_, sysGetBody := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/system/category", env.token, nil)
	if !strings.Contains(string(sysGetBody), "# reverse-sync-comment") {
		t.Fatalf("/system/category 未同步最新内容: %s", string(sysGetBody))
	}

	// 2. BUG-024: 畸形或空 YAML 在双入口均返回 400 且不破坏已有分类
	for _, bad := range []string{"", "movie: 123", ":::invalid:::"} {
		r1, _ := doAuthedJSON(t, http.MethodPut, env.ts.URL+"/api/v1/media/category/config/raw", env.token, map[string]any{"content": bad})
		if r1.StatusCode != http.StatusBadRequest {
			t.Fatalf("PUT /media/category/config/raw (%q) 应返回 400，实际=%d", bad, r1.StatusCode)
		}
		r2, _ := doAuthedJSON(t, http.MethodPut, env.ts.URL+"/api/v1/system/category", env.token, map[string]any{"yaml": bad})
		if r2.StatusCode != http.StatusBadRequest {
			t.Fatalf("PUT /system/category (%q) 应返回 400，实际=%d", bad, r2.StatusCode)
		}
	}
	if len(env.catMatcher.Config().Movie) == 0 || len(env.catMatcher.Config().TV) == 0 {
		t.Fatalf("拒绝非法分类 YAML 后原有分类不应丢失: %+v", env.catMatcher.Config())
	}

	// 3. BUG-027 / BUG-196: 日志下载文件名含双引号等非法字符必须被拒绝(400)，合法日志文件通过 mime.FormatMediaType 输出标准 Content-Disposition
	dlBadResp, _ := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/system/logging/download/weird%22name.log", env.token, nil)
	if dlBadResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("含双引号的非法日志文件名应返回 400，实际=%d", dlBadResp.StatusCode)
	}
	dlResp, _ := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/system/logging/download/system.log", env.token, nil)
	if dlResp.StatusCode != http.StatusOK {
		t.Fatalf("合法日志下载失败: %d", dlResp.StatusCode)
	}
	cd := dlResp.Header.Get("Content-Disposition")
	dispType, params, perr := mime.ParseMediaType(cd)
	if perr != nil || dispType != "attachment" || params["filename"] != "system.log" {
		t.Fatalf("Content-Disposition 解析异常: header=%q err=%v params=%v", cd, perr, params)
	}
}

func TestGroup2_NeoWarpAtomicReloadTMDBTypeAndUserValidation(t *testing.T) {
	env := newGroup2TestEnv(t)
	defer env.cleanup()

	// 1. BUG-035: TMDB credits/recommend/similar 及 media 详情对非法媒体类型返回 400
	for _, badPath := range []string{
		"/api/v1/tmdb/credits/550/bogus",
		"/api/v1/tmdb/recommend/550/bogus",
		"/api/v1/tmdb/similar/550/bogus",
		"/api/v1/media/550?type=bad",
		"/api/v1/media/search?title=Fight&type=bogus",
	} {
		resp, _ := doAuthedJSON(t, http.MethodGet, env.ts.URL+badPath, env.token, nil)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("GET %s 应返回 400，实际=%d", badPath, resp.StatusCode)
		}
	}
	for _, okPath := range []string{
		"/api/v1/tmdb/credits/550/movie",
		"/api/v1/tmdb/recommend/550/tv",
		"/api/v1/tmdb/similar/550/电影",
	} {
		resp, _ := doAuthedJSON(t, http.MethodGet, env.ts.URL+okPath, env.token, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s 合法类型应返回 200，实际=%d", okPath, resp.StatusCode)
		}
	}

	// 3. BUG-018: 用户非法邮箱 400、空站内消息 400、>2MB 头像 413 准确提示
	badEmailResp, _ := doAuthedJSON(t, http.MethodPut, env.ts.URL+"/api/v1/user/current", env.token, map[string]any{
		"email": "not-an-email",
	})
	if badEmailResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法邮箱应返回 400，实际=%d", badEmailResp.StatusCode)
	}
	okEmailResp, _ := doAuthedJSON(t, http.MethodPut, env.ts.URL+"/api/v1/user/current", env.token, map[string]any{
		"email": "admin@example.com",
	})
	if okEmailResp.StatusCode != http.StatusOK {
		t.Fatalf("合法邮箱应返回 200，实际=%d", okEmailResp.StatusCode)
	}

	for _, emptyMsg := range []map[string]any{
		{},
		{"title": "  ", "content": "  "},
		{"text": "\t\n"},
	} {
		msgResp, _ := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/message/web", env.token, emptyMsg)
		if msgResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("空站内消息 %+v 应返回 400，实际=%d", emptyMsg, msgResp.StatusCode)
		}
	}
	validMsgResp, _ := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/message/web", env.token, map[string]any{
		"title":   "测试标题",
		"content": "测试正文",
	})
	if validMsgResp.StatusCode != http.StatusOK {
		t.Fatalf("合法站内消息应返回 200，实际=%d", validMsgResp.StatusCode)
	}

	// 构造 >2MB (2.2MB) multipart 头像上传请求，验证返回 413 且 message 包含 "头像文件大小不能超过 2MB"
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	fw, err := mw.CreateFormFile("file", "oversize.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(bytes.Repeat([]byte("A"), (2<<20)+256*1024))
	_ = mw.Close()

	avResp, avBody := doRawAuthed(t, http.MethodPost, env.ts.URL+"/api/v1/user/current/avatar", env.token, mw.FormDataContentType(), mpBuf.Bytes())
	if avResp.StatusCode != http.StatusRequestEntityTooLarge || !strings.Contains(string(avBody), "头像文件大小不能超过 2MB") {
		t.Fatalf(">2MB 头像应返回 413 与准确大小超限提示，实际 status=%d body=%s", avResp.StatusCode, string(avBody))
	}

	// 4. BUG-037: 用户配置非法 JSON -> 400，>2MB -> 413，且绝不清空原值
	setOKResp, _ := doAuthedJSON(t, http.MethodPost, env.ts.URL+"/api/v1/user/config/BT_TEST_KEY", env.token, map[string]any{
		"theme": "velvet",
	})
	if setOKResp.StatusCode != http.StatusOK {
		t.Fatalf("保存合法用户配置失败: %d", setOKResp.StatusCode)
	}

	badJSONResp, _ := doRawAuthed(t, http.MethodPost, env.ts.URL+"/api/v1/user/config/BT_TEST_KEY", env.token, "application/json", []byte(`{bad-json`))
	if badJSONResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("非法 JSON 用户配置应返回 400，实际=%d", badJSONResp.StatusCode)
	}
	emptyBodyResp, _ := doRawAuthed(t, http.MethodPost, env.ts.URL+"/api/v1/user/config/BT_TEST_KEY", env.token, "application/json", []byte(`   `))
	if emptyBodyResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("空用户配置请求体应返回 400，实际=%d", emptyBodyResp.StatusCode)
	}
	largePayload := []byte(`{"blob":"` + strings.Repeat("x", (2<<20)+1024) + `"}`)
	tooLargeResp, _ := doRawAuthed(t, http.MethodPost, env.ts.URL+"/api/v1/user/config/BT_TEST_KEY", env.token, "application/json", largePayload)
	if tooLargeResp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf(">2MB 用户配置应返回 413，实际=%d", tooLargeResp.StatusCode)
	}

	// 回读验证原值 {"theme":"velvet"} 毫发无损
	_, getUCBody := doAuthedJSON(t, http.MethodGet, env.ts.URL+"/api/v1/user/config/BT_TEST_KEY", env.token, nil)
	if !strings.Contains(string(getUCBody), `"velvet"`) {
		t.Fatalf("非法/超限写入后原用户配置被破坏: %s", string(getUCBody))
	}
}
