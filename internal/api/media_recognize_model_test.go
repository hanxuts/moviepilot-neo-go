package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo/extmodel"
)

func TestMediaRecognize_ExposesModelProvenanceAndCustomWordsUseExtModel(t *testing.T) {
	ctx := context.Background()

	tslmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/capabilities":
			_ = json.NewEncoder(w).Encode(extmodel.Capabilities{
				Version:    "v2.3.0-lite-6L",
				Protocol:   "v2",
				ModelHash:  "3a6ebf2e515a",
				SupportsV2: true,
			})
		case "/api/v2/predict/batch":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"model_hash": "3a6ebf2e515a",
				"items": []map[string]any{
					{
						"confidence": 0.97,
						"entities": []map[string]any{
							{"label": "TITLE_CN", "text": "模型纠偏片名", "confidence": 0.98, "source": "title"},
							{"label": "SEASON", "text": "S02", "confidence": 0.96, "source": "title"},
							{"label": "EPISODE", "text": "E05", "confidence": 0.96, "source": "title"},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer tslmSrv.Close()

	tmpDir := t.TempDir()
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: filepath.Join(tmpDir, "test.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3802,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "test.db"),
		DBWALEnable:                      true,
		SecretKey:                        "test_jwt_secret_recog_0123456789abcdef",
		ResourceSecretKey:                "test_resource_secret_recog_0123456789abcdef",
		APIToken:                         "test_api_token_recog_123456",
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
	bus := eventbus.New(32)
	defer bus.Close()

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	lexEngine := metainfo.NewEngine(metainfo.ParseOptions{})
	extClient := extmodel.NewClient(extmodel.Config{
		Endpoint:            tslmSrv.URL,
		Mode:                extmodel.ModeIngestAndFallback,
		ConfidenceThreshold: 0.85,
	})
	recog := extmodel.NewHybridRecognizer(lexEngine, extClient)
	mediaChain := chain.NewMediaChain(recog, nil)

	srv := api.NewServer(api.Dependencies{
		DB:             database,
		Config:         cfgMgr,
		Auth:           authSvc,
		Logs:           logMgr,
		Cache:          cache.NewShardedLRU(64, 4),
		Bus:            bus,
		LexEngine:      lexEngine,
		ExtModelClient: extClient,
		Recognizer:     recog,
		MediaChain:     mediaChain,
	})
	handler := srv.Handler()

	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/login/access-token", bytes.NewBufferString("username=admin&password=AdminPass123!"))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRR := httptest.NewRecorder()
	handler.ServeHTTP(loginRR, loginReq)
	if loginRR.Code != http.StatusOK {
		t.Fatalf("admin login failed: %d %s", loginRR.Code, loginRR.Body.String())
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(loginRR.Body.Bytes(), &tokResp); err != nil {
		t.Fatal(err)
	}
	tok := tokResp.AccessToken

	// 1. 高置信度常规标题：纯 NeoLex v2 直出，ext_model_mode=ingest_and_fallback，ext_model_used=false
	q1 := url.Values{"title": {"Breaking.Bad.S01E01.1080p.BluRay.x264-GROUP"}}
	req1 := httptest.NewRequest(http.MethodGet, "/api/v1/media/recognize?"+q1.Encode(), nil)
	req1.Header.Set("Authorization", "Bearer "+tok)
	rr1 := httptest.NewRecorder()
	handler.ServeHTTP(rr1, req1)
	if rr1.Code != http.StatusOK {
		t.Fatalf("recognize #1 returned %d: %s", rr1.Code, rr1.Body.String())
	}
	var resp1 struct {
		ExtModelMode string `json:"ext_model_mode"`
		MetaInfo     struct {
			SourceEngine string `json:"source_engine"`
			ExtModelUsed bool   `json:"ext_model_used"`
		} `json:"meta_info"`
	}
	if err := json.Unmarshal(rr1.Body.Bytes(), &resp1); err != nil {
		t.Fatal(err)
	}
	if resp1.ExtModelMode != "ingest_and_fallback" || resp1.MetaInfo.SourceEngine != "neolex_v2" || resp1.MetaInfo.ExtModelUsed {
		t.Fatalf("unexpected high-confidence response: %+v", resp1)
	}

	// 2. 携带临时 custom_words 识别低置信纯数字歧义标题：应同时叠加临时词表并触发外置 TSLM 兜底融合
	q2 := url.Values{
		"title":        {"[NoiseTag] 1917"},
		"custom_words": {"[NoiseTag]"},
	}
	req2 := httptest.NewRequest(http.MethodGet, "/api/v1/media/recognize?"+q2.Encode(), nil)
	req2.Header.Set("Authorization", "Bearer "+tok)
	rr2 := httptest.NewRecorder()
	handler.ServeHTTP(rr2, req2)
	if rr2.Code != http.StatusOK {
		t.Fatalf("recognize #2 returned %d: %s", rr2.Code, rr2.Body.String())
	}
	var resp2 struct {
		ExtModelMode string `json:"ext_model_mode"`
		MetaInfo     struct {
			Title            string `json:"title"`
			SourceEngine     string `json:"source_engine"`
			ExtModelUsed     bool   `json:"ext_model_used"`
			ExtModelApplied  bool   `json:"ext_model_applied"`
			ExtModelProtocol string `json:"ext_model_protocol"`
			ExtModelHash     string `json:"ext_model_hash"`
		} `json:"meta_info"`
	}
	if err := json.Unmarshal(rr2.Body.Bytes(), &resp2); err != nil {
		t.Fatal(err)
	}
	if !resp2.MetaInfo.ExtModelUsed || !resp2.MetaInfo.ExtModelApplied || resp2.MetaInfo.SourceEngine != "hybrid" ||
		resp2.MetaInfo.ExtModelProtocol != "tslm_v2" || resp2.MetaInfo.ExtModelHash != "3a6ebf2e515a" ||
		resp2.MetaInfo.Title != "模型纠偏片名" {
		t.Fatalf("expected custom_words recognize to fuse TSLM v2 result, got: %+v", resp2)
	}

	// 3. 回归验证：含多语斜杠 " / " 的字幕组合集标题在 GET /api/v1/transfer/name 预览中绝不能被 filepath.Base 误当作目录切丢 [VCB-Studio] 发布组
	extClient.UpdateConfig(extmodel.Config{Mode: extmodel.ModeOff})
	vcbTitle := "[VCB-Studio] 2.5次元的诱惑 / 2.5-jigen no Ririsa / 2.5次元的誘惑 10-bit 1080p HEVC BDRip [Fin]"
	collectorTpl := `{{title}}{% if year %} ({{year}}){% endif %}{% if tmdbid %} {tmdb-{{tmdbid}}}{% endif %}/Season {{(season|string).zfill(2)}}/{{title}} - {{season_episode}}{% if videoFormat or resourceType or videoCodec or videoBit or releaseGroup %} - {% endif %}{% if videoFormat %}[{{videoFormat}}]{% endif %}{% if resourceType %}.{{resourceType|replace(" ", ".")}}{% endif %}{% if videoCodec %}.{{videoCodec|replace(" ", ".")}}{% endif %}{% if videoBit %}.{{videoBit}}{% endif %}{% if releaseGroup %}-{{releaseGroup}}{% endif %}{{fileExt}}`
	q3 := url.Values{
		"filename": {vcbTitle},
		"filetype": {"电视剧"},
		"format":   {collectorTpl},
	}
	req3 := httptest.NewRequest(http.MethodGet, "/api/v1/transfer/name?"+q3.Encode(), nil)
	req3.Header.Set("Authorization", "Bearer "+tok)
	rr3 := httptest.NewRecorder()
	handler.ServeHTTP(rr3, req3)
	if rr3.Code != http.StatusOK {
		t.Fatalf("transfer/name returned %d: %s", rr3.Code, rr3.Body.String())
	}
	var resp3 struct {
		Success bool `json:"success"`
		Data    struct {
			Name   string `json:"name"`
			Parsed struct {
				ResourceTeam string `json:"resource_team"`
				VideoBit     string `json:"video_bit"`
			} `json:"parsed"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr3.Body.Bytes(), &resp3); err != nil {
		t.Fatal(err)
	}
	if !resp3.Success || resp3.Data.Parsed.ResourceTeam != "VCB-Studio" || !strings.HasSuffix(resp3.Data.Name, "-VCB-Studio.mkv") {
		t.Fatalf("expected VCB-Studio preserved in transfer/name preview, got name=%q team=%q", resp3.Data.Name, resp3.Data.Parsed.ResourceTeam)
	}
}
