package api_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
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
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
)

func randomHexForBatchH08(t *testing.T, nBytes int) string {
	t.Helper()
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("生成随机测试凭据失败: %v", err)
	}
	return hex.EncodeToString(b)
}

func TestBatchH08_LOOP7_06_HTTPPluginProxyQueryBinding(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	mediaRoot := filepath.Join(tmpDir, "media")
	strmRoot := filepath.Join(tmpDir, "strm")
	pluginsDir := filepath.Join(tmpDir, "plugins")
	_ = os.MkdirAll(mediaRoot, 0o755)
	_ = os.MkdirAll(strmRoot, 0o755)
	_ = os.MkdirAll(pluginsDir, 0o755)

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3801,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        randomHexForBatchH08(t, 16),
		ResourceSecretKey:                randomHexForBatchH08(t, 16),
		APIToken:                         randomHexForBatchH08(t, 16),
		Superuser:                        "admin",
		SuperuserPassword:                "Admin@" + randomHexForBatchH08(t, 6),
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())

	bus := eventbus.New(32)
	defer bus.Close()
	lru := cache.NewShardedLRU(64, 2)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	// 编译并启动仓库内最小示例插件 hyrule-starter（去除外部二进制依赖）
	starterPlugDir := filepath.Join(pluginsDir, "HyruleStarter")
	if err := os.MkdirAll(starterPlugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(starterPlugDir, "hyrule-starter")
	_ = buildHyruleStarterBinaryForTest(t, binPath)
	hyruleManifest := `api_version: 1
id: HyruleStarter
name: BatchH08ProxyDemo
version: 1.0.0
runtime: binary
binary: ./hyrule-starter
storage_namespace: HyruleStarter
permissions:
  - kv:read
  - kv:write
  - config:read
  - storage:read
  - storage:write
http_proxy:
  enabled: true
  max_body_mb: 16
  routes:
    - prefix: /ping
      min_role: user
    - prefix: /download
      min_role: user
    - prefix: /status
      min_role: admin
`
	if err := os.WriteFile(filepath.Join(starterPlugDir, "manifest.yaml"), []byte(hyruleManifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mediaRoot, "Sample.zh.srt"), []byte("1\n00:00:01,000 --> 00:00:02,000\nhello example.test\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = database.SetConfig(ctx, "Directories", []map[string]any{
		{
			"name":            "测试媒体库",
			"storage":         "local",
			"library_storage": "local",
			"download_path":   filepath.Join(tmpDir, "downloads"),
			"library_path":    mediaRoot,
			"strm_dir":        strmRoot,
			"media_type":      "电影",
		},
	})
	_ = database.SetConfig(ctx, "PluginGrants:HyruleStarter", map[string]any{
		"plugin_id":  "HyruleStarter",
		"version":    "1.0.0",
		"granted":    []string{"kv:read", "kv:write", "config:read", "storage:read", "storage:write"},
		"granted_by": "admin",
	})

	caps := api.NewFullPluginCapabilities(api.PluginCapabilitiesDeps{
		DB:                     database,
		Logs:                   logMgr,
		Bus:                    bus,
		DefaultMediaRoot:       mediaRoot,
		DefaultStrmRoot:        strmRoot,
		DefaultRedirectBaseURL: "http://127.0.0.1:3801/redirect",
		StreamSignSecret:       boot.ResourceSecretKey,
	})
	proxySecret := make([]byte, 32)
	if _, err := rand.Read(proxySecret); err != nil {
		t.Fatal(err)
	}
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:      pluginsDir,
		ConfigDir:       tmpDir,
		RunDir:          filepath.Join(tmpDir, "run"),
		ProxySignSecret: proxySecret,
		Superuser:       boot.Superuser,
		CoreVersion:     "test",
	}, caps)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Shutdown(context.Background()) }()

	if err := mgr.StartAll(ctx); err != nil {
		t.Fatalf("启动 HyruleStarter 失败: %v", err)
	}

	srv := api.NewServer(api.Dependencies{
		Config:        cfgMgr,
		DB:            database,
		Auth:          authSvc,
		Cache:         lru,
		Bus:           bus,
		Logs:          logMgr,
		PluginManager: mgr,
		PluginHost:    mgr,
	})
	handler := srv.Handler()

	adminUser, err := database.GetUserByName(ctx, boot.Superuser)
	if err != nil || adminUser == nil {
		t.Fatalf("读取管理员失败: %v", err)
	}
	adminJWT, err := authSvc.CreateToken(
		adminUser.ID,
		adminUser.Name,
		adminUser.IsSuperuser,
		2,
		auth.PurposeAuthentication,
		auth.ComputePasswordFingerprint(boot.SecretKey, adminUser.HashedPassword),
		time.Hour,
	)
	if err != nil {
		t.Fatal(err)
	}

	signURL := func(pathWithOptionalQuery string) pluginhost.ProxySignResult {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"plugin_id": "HyruleStarter",
			"path":      pathWithOptionalQuery,
		})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/plugin/proxy-sign", bytes.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+adminJWT)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /api/v1/plugin/proxy-sign(%q) 失败: status=%d body=%s", pathWithOptionalQuery, rec.Code, rec.Body.String())
		}
		var resp struct {
			Success bool                       `json:"success"`
			Data    pluginhost.ProxySignResult `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || !resp.Success || resp.Data.URL == "" {
			t.Fatalf("解析签名响应失败: err=%v body=%s", err, rec.Body.String())
		}
		return resp.Data
	}

	// 场景 1：签发无 query 路径后，原样 200；附加任意业务 query 必须 401
	signedPlain := signURL("/ping")
	recOK := httptest.NewRecorder()
	handler.ServeHTTP(recOK, httptest.NewRequest(http.MethodGet, signedPlain.URL, nil))
	if recOK.Code != http.StatusOK || !strings.Contains(recOK.Body.String(), `"message":"pong"`) {
		t.Fatalf("无 query 合法签名访问应返回 200，实际 %d body=%s", recOK.Code, recOK.Body.String())
	}

	recTamperAppend := httptest.NewRecorder()
	handler.ServeHTTP(recTamperAppend, httptest.NewRequest(http.MethodGet, signedPlain.URL+"&file=other.secret&admin_debug=1", nil))
	if recTamperAppend.Code != http.StatusUnauthorized {
		t.Fatalf("无 query 签名附加业务 query 必须返回 401，实际 %d body=%s", recTamperAppend.Code, recTamperAppend.Body.String())
	}

	// 场景 2：签发带 query 路径后，原样与等价重排均 200；篡改/追加/删减 query 全部 401
	signedWithQuery := signURL("/ping?lang=zh&fmt=srt")
	if !strings.Contains(signedWithQuery.URL, "fmt=srt&lang=zh&sig=") {
		t.Fatalf("带 query 签发 URL 应包含规范化 query: %s", signedWithQuery.URL)
	}

	recQueryOK := httptest.NewRecorder()
	handler.ServeHTTP(recQueryOK, httptest.NewRequest(http.MethodGet, signedWithQuery.URL, nil))
	if recQueryOK.Code != http.StatusOK {
		t.Fatalf("带 query 签名原样访问应 200，实际 %d body=%s", recQueryOK.Code, recQueryOK.Body.String())
	}

	reorderedURL := "/api/v1/plugin/proxy/HyruleStarter/ping?lang=zh&sig=" + url.QueryEscape(signedWithQuery.Sig) + "&fmt=srt"
	recReordered := httptest.NewRecorder()
	handler.ServeHTTP(recReordered, httptest.NewRequest(http.MethodGet, reorderedURL, nil))
	if recReordered.Code != http.StatusOK {
		t.Fatalf("等价重排 query 参数应 200，实际 %d body=%s", recReordered.Code, recReordered.Body.String())
	}

	tamperedURLs := []string{
		"/api/v1/plugin/proxy/HyruleStarter/ping?fmt=srt&lang=en&sig=" + url.QueryEscape(signedWithQuery.Sig),
		"/api/v1/plugin/proxy/HyruleStarter/ping?fmt=srt&lang=zh&extra=1&sig=" + url.QueryEscape(signedWithQuery.Sig),
		"/api/v1/plugin/proxy/HyruleStarter/ping?lang=zh&sig=" + url.QueryEscape(signedWithQuery.Sig),
		"/api/v1/plugin/proxy/HyruleStarter/ping?sig=" + url.QueryEscape(signedWithQuery.Sig),
	}
	for _, u := range tamperedURLs {
		recBad := httptest.NewRecorder()
		handler.ServeHTTP(recBad, httptest.NewRequest(http.MethodGet, u, nil))
		if recBad.Code != http.StatusUnauthorized {
			t.Fatalf("篡改 query URL=%s 必须返回 401，实际 %d body=%s", u, recBad.Code, recBad.Body.String())
		}
	}
}
