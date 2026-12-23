package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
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
	"github.com/4Nest/moviepilot-neo-go/internal/keylock"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

func TestOverlayAPIFixes_OV09_OVC06_TempCustomWordsAndManualTransferContract(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	cfgDir := filepath.Join(tmpDir, "config")
	dlRoot := filepath.Join(tmpDir, "downloads")
	mediaRoot := filepath.Join(tmpDir, "media")
	for _, d := range []string{cfgDir, dlRoot, mediaRoot} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	aliasFile := filepath.Join(dlRoot, "AliasShow.S01E01.1080p.WEB-DL.mkv")
	opaqueFile := filepath.Join(dlRoot, "OpaqueRelease.1080p.WEB-DL.mkv")
	for _, f := range []string{aliasFile, opaqueFile} {
		if err := os.WriteFile(f, []byte("mock video"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3826,
		ConfigDir:                        cfgDir,
		LogDir:                           filepath.Join(cfgDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(cfgDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        "overlay_api_fixes_secret_001",
		ResourceSecretKey:                "overlay_api_fixes_res_001",
		APIToken:                         "overlay_api_fixes_token",
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@2026!",
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}

	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logMgr.Close(ctx) })

	bus := eventbus.New(16)
	t.Cleanup(bus.Close)
	lru := cache.NewShardedLRU(64, 4)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	// 写入 WordsSyncSources（模拟远程同步识别词表）
	if err := database.SetConfig(ctx, "WordsSyncSources", []map[string]any{
		{
			"name":    "RemoteSync",
			"url":     "https://example.test/words.txt",
			"enabled": true,
			"tables":  []string{"identifiers"},
			"words": []string{
				"RawAlias => SyncedMid",
				"SyncLeakShow <> 1080p >> EP+12",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []map[string]any{{
		"name":                    "TVDir",
		"download_path":           dlRoot,
		"library_path":            mediaRoot,
		"library_storage":         "local",
		"library_type_folder":     false,
		"library_category_folder": false,
	}}); err != nil {
		t.Fatal(err)
	}

	neolexOpts := api.LoadNeoLexOptions(ctx, database)
	rec := metainfo.NewEngine(neolexOpts)
	mediaChain := chain.NewMediaChain(rec, nil)
	subRepo := chain.NewDBSubscribeRepository(database)
	transferStore := chain.NewDBTransferHistoryStore(database)
	transferChain := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:    domain.PathProjector{LocalRoot: mediaRoot},
		PathMutex:    keylock.NewPathMutex(),
		LocalExec:    issue224LocalExec{},
		HistoryStore: transferStore,
		Events:       bus,
	})

	srv := api.NewServer(api.Dependencies{
		Config:        cfgMgr,
		DB:            database,
		Logs:          logMgr,
		Cache:         lru,
		Bus:           bus,
		Auth:          authSvc,
		Recognizer:    rec,
		MediaChain:    mediaChain,
		TransferChain: transferChain,
		SubscribeRepo: subRepo,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	adminToken := loginTestToken(t, ts.URL, "admin", "Admin@2026!")

	doGET := func(pathAndQuery string) map[string]any {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, ts.URL+pathAndQuery, nil)
		req.Header.Set("Authorization", "Bearer "+adminToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s failed: %v", pathAndQuery, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status=%d body=%s", pathAndQuery, resp.StatusCode, string(raw))
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode %s: %v body=%s", pathAndQuery, err, string(raw))
		}
		return out
	}

	t.Run("OV09_临时词@global按原位展开WordsSyncSources且不传@global彻底隔离", func(t *testing.T) {
		q1 := url.Values{}
		q1.Set("title", "RawAlias.S01E01.1080p.mkv")
		q1.Set("custom_words", "@global\nSyncedMid => FinalTitle")
		out1 := doGET("/api/v1/media/recognize?" + q1.Encode())
		meta1, _ := out1["meta_info"].(map[string]any)
		if gotTitle, _ := meta1["title"].(string); !strings.EqualFold(gotTitle, "Finaltitle") {
			t.Fatalf("@global 顺序被 WordsSyncSources 打乱: got title=%q, want=Finaltitle (meta=%v)", gotTitle, meta1)
		}

		q2 := url.Values{}
		q2.Set("title", "RawAlias.S01E01.1080p.mkv")
		q2.Set("custom_words", "Unrelated => Other")
		out2 := doGET("/api/v1/media/recognize?" + q2.Encode())
		meta2, _ := out2["meta_info"].(map[string]any)
		if gotTitle, _ := meta2["title"].(string); !strings.EqualFold(gotTitle, "Rawalias") {
			t.Fatalf("未传 @global 却泄漏了 WordsSyncSources: got title=%q, want=Rawalias", gotTitle)
		}

		q3 := url.Values{}
		q3.Set("title", "SyncLeakShow.S01E01.1080p.mkv")
		q3.Set("custom_words", "Unrelated => Other")
		out3 := doGET("/api/v1/media/recognize?" + q3.Encode())
		meta3, _ := out3["meta_info"].(map[string]any)
		if ep, _ := meta3["begin_episode"].(float64); int(ep) != 1 {
			t.Fatalf("未传 @global 却泄漏了 WordsSyncSources 偏移: got ep=%v, want=1", meta3["begin_episode"])
		}
	})

	t.Run("OVC06C_transfer_name尊重显式isfile参数", func(t *testing.T) {
		qRec := url.Values{}
		qRec.Set("title", "Ep03.1080p")
		qRec.Set("isfile", "true")
		outRec := doGET("/api/v1/media/recognize?" + qRec.Encode())
		metaRec, _ := outRec["meta_info"].(map[string]any)

		qName := url.Values{}
		qName.Set("filename", "Ep03.1080p")
		qName.Set("isfile", "true")
		outName := doGET("/api/v1/transfer/name?" + qName.Encode())
		dataName, _ := outName["data"].(map[string]any)
		metaName, _ := dataName["parsed"].(map[string]any)

		if metaRec["begin_episode"] != metaName["begin_episode"] || metaName["begin_episode"] == nil {
			t.Fatalf("transfer/name 未尊重 isfile=true: recognize=%v, transfer/name=%v", metaRec["begin_episode"], metaName["begin_episode"])
		}
	})

	t.Run("OVC06A_transfer_manual透传custom_words与subtitle与transfer_name一致", func(t *testing.T) {
		doManualDryRun := func(payload map[string]any) string {
			t.Helper()
			raw, _ := json.Marshal(payload)
			req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/transfer/manual", bytes.NewReader(raw))
			req.Header.Set("Authorization", "Bearer "+adminToken)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("manual dry_run status=%d body=%s", resp.StatusCode, string(b))
			}
			return string(b)
		}

		body1 := doManualDryRun(map[string]any{
			"path":         aliasFile,
			"type_name":    "电视剧",
			"custom_words": "AliasShow => Frieren\nFrieren <> 1080p >> EP+12",
			"dry_run":      true,
		})
		if !strings.Contains(body1, "S01E13") || !strings.Contains(body1, "Frieren") {
			t.Fatalf("/transfer/manual 丢弃了 custom_words: body=%s", body1)
		}

		body2 := doManualDryRun(map[string]any{
			"path":      opaqueFile,
			"type_name": "电视剧",
			"subtitle":  "葬送的芙莉莲 | 第05集",
			"dry_run":   true,
		})
		if !strings.Contains(body2, "S01E05") {
			t.Fatalf("/transfer/manual 丢弃了 subtitle: body=%s", body2)
		}
	})
}
