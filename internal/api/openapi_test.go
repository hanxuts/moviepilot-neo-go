package api

import (
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mcp"
	"github.com/4Nest/moviepilot-neo-go/internal/strm"
)

type openAPITestEnv struct {
	srv         *Server
	authSvc     *auth.Service
	database    *db.DB
	adminJWT    string
	userJWT     string
	apiToken    string
	secretKey   string
	resSecret   string
	adminPass   string
	tmpDir      string
	cleanupFunc func()
}

func newOpenAPITestEnv(t *testing.T, withOptionalHandlers bool) *openAPITestEnv {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()

	secretKey := "sentinel_secret_key_never_expose_01"
	resSecret := "sentinel_resource_key_never_expose_02"
	apiToken := "sentinel_api_token_never_expose_03"
	adminPass := "SentinelAdminPass#2026!"

	boot := &config.BootstrapConfig{
		ProjectName:                      "MoviePilot",
		Host:                             "127.0.0.1",
		Port:                             3899,
		ConfigDir:                        tmpDir,
		LogDir:                           filepath.Join(tmpDir, "logs"),
		DBType:                           "sqlite",
		DBSQLitePath:                     filepath.Join(tmpDir, "user.db"),
		DBWALEnable:                      true,
		SecretKey:                        secretKey,
		ResourceSecretKey:                resSecret,
		APIToken:                         apiToken,
		Superuser:                        "admin",
		SuperuserPassword:                adminPass,
		AccessTokenExpireMinutes:         60,
		ResourceAccessTokenExpireSeconds: 1800,
	}
	database, err := db.Open(ctx, db.Config{
		Type:       "sqlite",
		SQLitePath: boot.DBSQLitePath,
		WALEnable:  true,
	})
	if err != nil {
		t.Fatalf("打开测试 SQLite 失败: %v", err)
	}
	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{
		LogDir:       boot.LogDir,
		DefaultLevel: "INFO",
	})
	if err != nil {
		_ = database.Close()
		t.Fatalf("初始化日志管理器失败: %v", err)
	}
	bus := eventbus.New(64)
	lru := cache.NewShardedLRU(128, 4)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatalf("初始化默认管理员失败: %v", err)
	}

	// 创建普通非管理员活跃用户，用于验证 user vs admin 权限边界
	normalHash, err := auth.HashPassword("NormalUserPass#2026!")
	if err != nil {
		t.Fatalf("生成普通用户密码哈希失败: %v", err)
	}
	normalUser, err := database.CreateUser(ctx, &db.User{
		Name:           "normaluser",
		HashedPassword: normalHash,
		IsActive:       true,
		IsSuperuser:    false,
	})
	if err != nil {
		t.Fatalf("创建普通用户失败: %v", err)
	}

	adminUser, err := database.GetUserByName(ctx, "admin")
	if err != nil || adminUser == nil {
		t.Fatalf("查询管理员失败: %v", err)
	}

	adminPwdVer := auth.ComputePasswordFingerprint(boot.SecretKey, adminUser.HashedPassword)
	adminJWT, err := authSvc.CreateToken(adminUser.ID, adminUser.Name, true, 2, auth.PurposeAuthentication, adminPwdVer, time.Hour)
	if err != nil {
		t.Fatalf("签发超管 JWT 失败: %v", err)
	}
	userPwdVer := auth.ComputePasswordFingerprint(boot.SecretKey, normalUser.HashedPassword)
	userJWT, err := authSvc.CreateToken(normalUser.ID, normalUser.Name, false, 2, auth.PurposeAuthentication, userPwdVer, time.Hour)
	if err != nil {
		t.Fatalf("签发普通用户 JWT 失败: %v", err)
	}

	deps := Dependencies{
		Config: cfgMgr,
		DB:     database,
		Logs:   logMgr,
		Cache:  lru,
		Bus:    bus,
		Auth:   authSvc,
	}
	if withOptionalHandlers {
		deps.MCPServer = mcp.NewServer(nil, nil)
		deps.RedirectHandler = strm.NewRedirectHandler(nil, nil, nil, resSecret)
	}

	srv := NewServer(deps)
	return &openAPITestEnv{
		srv:       srv,
		authSvc:   authSvc,
		database:  database,
		adminJWT:  adminJWT,
		userJWT:   userJWT,
		apiToken:  apiToken,
		secretKey: secretKey,
		resSecret: resSecret,
		adminPass: adminPass,
		tmpDir:    tmpDir,
		cleanupFunc: func() {
			bus.Close()
			_ = logMgr.Close(context.Background())
			_ = database.Close()
		},
	}
}

func fetchOpenAPIDoc(t *testing.T, srv *Server, path, bearer, apiKeyHeader, apiKeyQuery string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	target := path
	if apiKeyQuery != "" {
		target += "?apikey=" + apiKeyQuery
	}
	req := httptest.NewRequest(http.MethodGet, target, nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if apiKeyHeader != "" {
		req.Header.Set("X-API-KEY", apiKeyHeader)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		return rec, nil
	}
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("解析 OpenAPI JSON 失败: %v\nbody=%s", err, rec.Body.String())
	}
	return rec, doc
}

// TestOpenAPIRouteDriftGuard 验证运行时注册路由、OpenAPI paths 与源码路由声明三方零漂移。
func TestOpenAPIRouteDriftGuard(t *testing.T) {
	for _, withOpt := range []bool{false, true} {
		name := "core"
		if withOpt {
			name = "with_mcp_and_redirect"
		}
		t.Run(name, func(t *testing.T) {
			env := newOpenAPITestEnv(t, withOpt)
			defer env.cleanupFunc()

			rec, doc := fetchOpenAPIDoc(t, env.srv, "/api/v1/openapi.json", "", env.apiToken, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("获取 /api/v1/openapi.json 失败: status=%d body=%s", rec.Code, rec.Body.String())
			}

			rawPaths, ok := doc["paths"].(map[string]any)
			if !ok || len(rawPaths) == 0 {
				t.Fatalf("OpenAPI paths 为空")
			}

			// 1. 枚举实际注册路由，验证每条均出现在 paths 中且无 unknown 鉴权分类
			expected := make(map[string]struct{})
			for _, r := range env.srv.RegisteredRoutes() {
				if isSkippedFromOpenAPI(r.Path) {
					continue
				}
				normPath := normalizeOpenAPIPath(r.Path)
				if normPath == "" || normPath == "/" {
					continue
				}
				for _, m := range expandRouteMethods(normPath, r.Method) {
					key := m + " " + normPath
					expected[key] = struct{}{}

					pathItem, exists := rawPaths[normPath].(map[string]any)
					if !exists {
						t.Errorf("实际已注册路由缺失于 OpenAPI paths: %s", key)
						continue
					}
					op, okOp := pathItem[strings.ToLower(m)].(map[string]any)
					if !okOp {
						t.Errorf("实际已注册方法缺失于 OpenAPI paths: %s", key)
						continue
					}
					authLevel, _ := op["x-auth-level"].(string)
					if authLevel == "" || authLevel == "unknown" {
						t.Errorf("路由缺少明确 x-auth-level 分类: %s (got=%q)", key, authLevel)
					}
					if _, hasSec := op["security"]; !hasSec {
						t.Errorf("路由缺少 OpenAPI security 字段: %s", key)
					}
				}
			}

			// 2. 反向校验：paths 中不允许存在未注册的幽灵路由或 SPA 根路由
			if _, hasRoot := rawPaths["/"]; hasRoot {
				t.Errorf("OpenAPI paths 不应包含 SPA 通配根路由 /")
			}
			for p, item := range rawPaths {
				mMap, ok := item.(map[string]any)
				if !ok {
					t.Errorf("paths[%s] 不是对象", p)
					continue
				}
				for lowerM := range mMap {
					key := strings.ToUpper(lowerM) + " " + p
					if _, exists := expected[key]; !exists {
						t.Errorf("OpenAPI paths 出现未注册的幽灵路由: %s", key)
					}
				}
			}

			// 3. 确认可选挂载路由按实际实例状态精准同步（绝不产生幽灵）
			_, hasMCP := rawPaths["/api/v1/mcp"]
			_, hasRedirect := rawPaths["/redirect"]
			if withOpt && (!hasMCP || !hasRedirect) {
				t.Errorf("启用 MCP/Redirect 后应自动收录，实际 hasMCP=%v hasRedirect=%v", hasMCP, hasRedirect)
			}
			if !withOpt && (hasMCP || hasRedirect) {
				t.Errorf("未启用 MCP/Redirect 时不应出现幽灵路径，实际 hasMCP=%v hasRedirect=%v", hasMCP, hasRedirect)
			}
		})
	}

	// 4. AST 静态扫描：确保 server.go 与全部 routes_*.go 中的常量路由注册均被 trackedServeMux 捕获
	t.Run("ast_static_routes_covered", func(t *testing.T) {
		env := newOpenAPITestEnv(t, true)
		defer env.cleanupFunc()

		registered := make(map[string]struct{})
		for _, r := range env.srv.RegisteredRoutes() {
			if isSkippedFromOpenAPI(r.Path) {
				continue
			}
			norm := normalizeOpenAPIPath(r.Path)
			for _, m := range expandRouteMethods(norm, r.Method) {
				registered[m+" "+norm] = struct{}{}
			}
		}

		files, err := filepath.Glob("routes_*.go")
		if err != nil {
			t.Fatalf("枚举 routes_*.go 失败: %v", err)
		}
		files = append(files, "server.go")

		fset := token.NewFileSet()
		literalCount := 0
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			node, err := parser.ParseFile(fset, file, nil, 0)
			if err != nil {
				t.Fatalf("解析 %s 失败: %v", file, err)
			}
			ast.Inspect(node, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) < 2 {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") {
					return true
				}
				lit, ok := call.Args[0].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				pattern := strings.Trim(lit.Value, `"`)
				method, rawPath := splitServeMuxPattern(pattern)
				if isSkippedFromOpenAPI(rawPath) {
					return true
				}
				literalCount++
				norm := normalizeOpenAPIPath(rawPath)
				for _, m := range expandRouteMethods(norm, method) {
					if _, exists := registered[m+" "+norm]; !exists {
						t.Errorf("源码 %s 中声明的路由 %q 未被 trackedServeMux 捕获", file, pattern)
					}
				}
				return true
			})
		}
		if literalCount < 150 {
			t.Fatalf("AST 扫描捕获的常量路由数过少 (%d)，请检查扫描逻辑", literalCount)
		}
	})
}

// TestOpenAPIAuthAndSPAFallback 验证鉴权保护、不回退 SPA HTML、双路径一致、OpenAPI 3.0.3 结构及并发确定性。
func TestOpenAPIAuthAndSPAFallback(t *testing.T) {
	env := newOpenAPITestEnv(t, true)
	defer env.cleanupFunc()

	// 1. 匿名访问 /api/v1/openapi.json 与 /openapi.json 必须返回 401 JSON（严禁 SPA HTML）
	for _, p := range []string{"/api/v1/openapi.json", "/openapi.json"} {
		rec, _ := fetchOpenAPIDoc(t, env.srv, p, "", "", "")
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("匿名访问 %s 期望 401，实际 %d body=%s", p, rec.Code, rec.Body.String())
		}
		ct := strings.ToLower(rec.Header().Get("Content-Type"))
		if !strings.Contains(ct, "application/json") || strings.Contains(ct, "text/html") {
			t.Errorf("匿名访问 %s 必须返回 JSON 错误而非 HTML，实际 Content-Type=%q", p, ct)
		}
	}

	// 2. 非 GET 方法访问 /openapi.json 严禁回退 SPA index.html
	postReq := httptest.NewRequest(http.MethodPost, "/openapi.json", nil)
	postRec := httptest.NewRecorder()
	env.srv.Handler().ServeHTTP(postRec, postReq)
	if postRec.Code == http.StatusOK || strings.Contains(strings.ToLower(postRec.Header().Get("Content-Type")), "text/html") {
		t.Fatalf("POST /openapi.json 不得回退 SPA HTML: status=%d ct=%q", postRec.Code, postRec.Header().Get("Content-Type"))
	}

	// 3. mpm_ 个人 MCP 密钥（Bearer 与 X-API-KEY）严禁读取 /api/v1/openapi.json 与 /openapi.json，均须硬拦截返回 403 JSON
	mpmCases := []struct {
		name         string
		bearer       string
		apiKeyHeader string
	}{
		{name: "bearer", bearer: "mpm_personal_token_sample"},
		{name: "x_api_key", apiKeyHeader: "mpm_personal_token_sample"},
	}
	for _, mc := range mpmCases {
		for _, p := range []string{"/api/v1/openapi.json", "/openapi.json"} {
			mpmRec, _ := fetchOpenAPIDoc(t, env.srv, p, mc.bearer, mc.apiKeyHeader, "")
			if mpmRec.Code != http.StatusForbidden {
				t.Errorf("mpm_ 令牌(%s)访问 %s 期望 403，实际 %d body=%s", mc.name, p, mpmRec.Code, mpmRec.Body.String())
			}
			ct := strings.ToLower(mpmRec.Header().Get("Content-Type"))
			if !strings.Contains(ct, "application/json") || strings.Contains(ct, "text/html") {
				t.Errorf("mpm_ 令牌(%s)访问 %s 必须返回 JSON 错误，实际 Content-Type=%q", mc.name, p, ct)
			}
			var errBody map[string]any
			if err := json.Unmarshal(mpmRec.Body.Bytes(), &errBody); err != nil {
				t.Errorf("mpm_ 令牌(%s)访问 %s 响应不是合法 JSON: %v body=%s", mc.name, p, err, mpmRec.Body.String())
			}
		}
	}

	// 4. 四种合法凭据（普通用户 JWT / 超管 JWT / X-API-KEY Header / ?apikey= Query）访问双路径均返回 200 且逐字节一致
	creds := []struct {
		name         string
		bearer       string
		apiKeyHeader string
		apiKeyQuery  string
	}{
		{name: "user_jwt", bearer: env.userJWT},
		{name: "admin_jwt", bearer: env.adminJWT},
		{name: "api_key_header", apiKeyHeader: env.apiToken},
		{name: "api_key_query", apiKeyQuery: env.apiToken},
	}

	var baseline []byte
	var baselineDoc map[string]any
	for _, c := range creds {
		for _, p := range []string{"/api/v1/openapi.json", "/openapi.json"} {
			rec, doc := fetchOpenAPIDoc(t, env.srv, p, c.bearer, c.apiKeyHeader, c.apiKeyQuery)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s 访问 %s 期望 200，实际 %d body=%s", c.name, p, rec.Code, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
				t.Errorf("%s 访问 %s Content-Type 期望 application/json; charset=utf-8，实际 %q", c.name, p, ct)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
				t.Errorf("%s 访问 %s Cache-Control 期望 no-store，实际 %q", c.name, p, cc)
			}
			if baseline == nil {
				baseline = append([]byte(nil), rec.Body.Bytes()...)
				baselineDoc = doc
			} else if !bytes.Equal(baseline, rec.Body.Bytes()) {
				t.Errorf("%s 访问 %s 响应与基线文档不一致", c.name, p)
			}
		}
	}

	// 5. OpenAPI 3.0.3 结构完整性与有序性断言
	if baselineDoc["openapi"] != "3.0.3" {
		t.Fatalf("openapi 字段期望 3.0.3，实际 %v", baselineDoc["openapi"])
	}
	info, _ := baselineDoc["info"].(map[string]any)
	if info == nil || info["version"] != currentOpenAPIVersion() || strings.TrimSpace(info["version"].(string)) == "" {
		t.Fatalf("info.version 未与运行版本同步: got=%v want=%q", info["version"], currentOpenAPIVersion())
	}
	components, _ := baselineDoc["components"].(map[string]any)
	secSchemes, _ := components["securitySchemes"].(map[string]any)
	for _, schemeName := range []string{"BearerAuth", "ApiKeyHeader", "ApiKeyQuery"} {
		if _, ok := secSchemes[schemeName]; !ok {
			t.Errorf("components.securitySchemes 缺失 %s", schemeName)
		}
	}
	rawTags, _ := baselineDoc["tags"].([]any)
	tagNames := make([]string, 0, len(rawTags))
	for _, item := range rawTags {
		if m, ok := item.(map[string]any); ok {
			tagNames = append(tagNames, m["name"].(string))
		}
	}
	if !sort.StringsAreSorted(tagNames) {
		t.Errorf("OpenAPI tags 未按字母序稳定排序: %v", tagNames)
	}

	// 6. 并发 16 协程同时拉取，验证 -race 无竞态且逐字节一致
	const workers = 16
	var wg sync.WaitGroup
	errCh := make(chan string, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/api/v1/openapi.json", nil)
			req.Header.Set("X-API-KEY", env.apiToken)
			rec := httptest.NewRecorder()
			env.srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				errCh <- "status != 200"
				return
			}
			if !bytes.Equal(baseline, rec.Body.Bytes()) {
				errCh <- "concurrent payload mismatch"
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatalf("并发拉取 OpenAPI 异常: %s", msg)
	}
}

// TestOpenAPIAuthLevelMatchesRuntimeBehavior 实测各鉴权级别代表性路由的真实 HTTP 状态码与 OpenAPI 标注 100% 吻合。
func TestOpenAPIAuthLevelMatchesRuntimeBehavior(t *testing.T) {
	env := newOpenAPITestEnv(t, false)
	defer env.cleanupFunc()

	_, doc := fetchOpenAPIDoc(t, env.srv, "/api/v1/openapi.json", env.adminJWT, "", "")
	rawPaths := doc["paths"].(map[string]any)

	type authExpect struct {
		anonPass   bool
		userPass   bool
		apiKeyPass bool
		adminPass  bool
	}
	matrix := []struct {
		method      string
		specPath    string
		reqPath     string
		body        string
		wantLevel   string
		wantSchemes []string // 必须出现在 security 中（为空表示 public []）
		expect      authExpect
	}{
		{
			method:    http.MethodGet,
			specPath:  "/healthz",
			reqPath:   "/healthz",
			wantLevel: string(authLevelPublic),
			expect:    authExpect{anonPass: true, userPass: true, apiKeyPass: true, adminPass: true},
		},
		{
			method:    http.MethodGet,
			specPath:  "/api/v1/auth/providers",
			reqPath:   "/api/v1/auth/providers",
			wantLevel: string(authLevelPublic),
			expect:    authExpect{anonPass: true, userPass: true, apiKeyPass: true, adminPass: true},
		},
		{
			method:      http.MethodGet,
			specPath:    "/api/v1/openapi.json",
			reqPath:     "/api/v1/openapi.json",
			wantLevel:   string(authLevelUserOrAPIKey),
			wantSchemes: []string{"BearerAuth", "ApiKeyHeader", "ApiKeyQuery"},
			expect:      authExpect{anonPass: false, userPass: true, apiKeyPass: true, adminPass: true},
		},
		{
			method:      http.MethodGet,
			specPath:    "/api/v1/system/ping",
			reqPath:     "/api/v1/system/ping",
			wantLevel:   string(authLevelUserOrAPIKey),
			wantSchemes: []string{"BearerAuth", "ApiKeyHeader", "ApiKeyQuery"},
			expect:      authExpect{anonPass: false, userPass: true, apiKeyPass: true, adminPass: true},
		},
		{
			method:      http.MethodGet,
			specPath:    "/api/v1/mcp/keys",
			reqPath:     "/api/v1/mcp/keys",
			wantLevel:   string(authLevelInteractiveUserOnly),
			wantSchemes: []string{"BearerAuth"},
			expect:      authExpect{anonPass: false, userPass: true, apiKeyPass: false, adminPass: true},
		},
		{
			method:      http.MethodGet,
			specPath:    "/api/v1/download",
			reqPath:     "/api/v1/download",
			wantLevel:   string(authLevelAdminOrAPIKey),
			wantSchemes: []string{"BearerAuth", "ApiKeyHeader", "ApiKeyQuery"},
			expect:      authExpect{anonPass: false, userPass: false, apiKeyPass: true, adminPass: true},
		},
		{
			method:      http.MethodPost,
			specPath:    "/api/v1/storage/delete",
			reqPath:     "/api/v1/storage/delete",
			body:        `{"storage":"u115"}`, // 缺 path 参数，鉴权通过后应落入 400 而非 401/403
			wantLevel:   string(authLevelAdminOrAPIKey),
			wantSchemes: []string{"BearerAuth", "ApiKeyHeader", "ApiKeyQuery"},
			expect:      authExpect{anonPass: false, userPass: false, apiKeyPass: true, adminPass: true},
		},
		{
			method:      http.MethodGet,
			specPath:    "/api/v1/system/env",
			reqPath:     "/api/v1/system/env",
			wantLevel:   string(authLevelInteractiveAdminOnly),
			wantSchemes: []string{"BearerAuth"},
			expect:      authExpect{anonPass: false, userPass: false, apiKeyPass: false, adminPass: true},
		},
		{
			method:      http.MethodPost,
			specPath:    "/api/v1/site",
			reqPath:     "/api/v1/site",
			body:        `{}`, // 鉴权通过后应进入业务校验 400
			wantLevel:   string(authLevelInteractiveAdminOnly),
			wantSchemes: []string{"BearerAuth"},
			expect:      authExpect{anonPass: false, userPass: false, apiKeyPass: false, adminPass: true},
		},
		{
			method:      http.MethodGet,
			specPath:    "/api/v1/system/logging/scopes",
			reqPath:     "/api/v1/system/logging/scopes",
			wantLevel:   string(authLevelResourceAdmin),
			wantSchemes: []string{"BearerAuth", "ResourceCookie"},
			expect:      authExpect{anonPass: false, userPass: false, apiKeyPass: false, adminPass: true},
		},
		{
			method:      http.MethodGet,
			specPath:    "/api/v1/dashboard/cpu2",
			reqPath:     "/api/v1/dashboard/cpu2",
			wantLevel:   string(authLevelAPITokenQuery),
			wantSchemes: []string{"ApiTokenQuery"},
			expect:      authExpect{anonPass: false, userPass: false, apiKeyPass: false, adminPass: false},
		},
		{
			method:      http.MethodPost,
			specPath:    "/api/v1/webhook",
			reqPath:     "/api/v1/webhook",
			body:        `{}`,
			wantLevel:   string(authLevelSignedOrWebhook),
			wantSchemes: []string{"ApiTokenQuery", "ApiKeyHeader", "ApiKeyQuery"},
			expect:      authExpect{anonPass: false, userPass: false, apiKeyPass: true, adminPass: false},
		},
	}

	isAuthPassed := func(status int) bool {
		return status != http.StatusUnauthorized && status != http.StatusForbidden
	}

	for _, tc := range matrix {
		t.Run(tc.method+"_"+tc.specPath, func(t *testing.T) {
			pathItem, ok := rawPaths[tc.specPath].(map[string]any)
			if !ok {
				t.Fatalf("OpenAPI 缺失路径 %s", tc.specPath)
			}
			op, ok := pathItem[strings.ToLower(tc.method)].(map[string]any)
			if !ok {
				t.Fatalf("OpenAPI 缺失方法 %s %s", tc.method, tc.specPath)
			}
			if got := op["x-auth-level"]; got != tc.wantLevel {
				t.Errorf("x-auth-level 不匹配: got=%v want=%s", got, tc.wantLevel)
			}
			rawSec, _ := op["security"].([]any)
			if len(tc.wantSchemes) == 0 {
				if len(rawSec) != 0 {
					t.Errorf("公开接口 security 必须为空数组 []，实际=%v", rawSec)
				}
			} else {
				foundSchemes := make(map[string]bool)
				for _, entry := range rawSec {
					if m, ok := entry.(map[string]any); ok {
						for k := range m {
							foundSchemes[k] = true
						}
					}
				}
				for _, want := range tc.wantSchemes {
					if !foundSchemes[want] {
						t.Errorf("%s %s security 缺失 %s，实际=%v", tc.method, tc.specPath, want, rawSec)
					}
				}
				if tc.wantLevel == string(authLevelInteractiveAdminOnly) || tc.wantLevel == string(authLevelInteractiveUserOnly) {
					if foundSchemes["ApiKeyHeader"] || foundSchemes["ApiKeyQuery"] {
						t.Errorf("仅交互式会话端点不应在 security 中声明 API Key: %v", rawSec)
					}
				}
			}

			runReq := func(bearer, apiKey string) int {
				var bodyReader *bytes.Reader
				if tc.body != "" {
					bodyReader = bytes.NewReader([]byte(tc.body))
				} else {
					bodyReader = bytes.NewReader(nil)
				}
				req := httptest.NewRequest(tc.method, tc.reqPath, bodyReader)
				if tc.body != "" {
					req.Header.Set("Content-Type", "application/json")
				}
				if bearer != "" {
					req.Header.Set("Authorization", "Bearer "+bearer)
				}
				if apiKey != "" {
					req.Header.Set("X-API-KEY", apiKey)
				}
				rec := httptest.NewRecorder()
				env.srv.Handler().ServeHTTP(rec, req)
				return rec.Code
			}

			if got := isAuthPassed(runReq("", "")); got != tc.expect.anonPass {
				t.Errorf("匿名请求结果不符: passed=%v want=%v", got, tc.expect.anonPass)
			}
			if got := isAuthPassed(runReq(env.userJWT, "")); got != tc.expect.userPass {
				t.Errorf("普通用户 JWT 结果不符: passed=%v want=%v", got, tc.expect.userPass)
			}
			if got := isAuthPassed(runReq("", env.apiToken)); got != tc.expect.apiKeyPass {
				t.Errorf("X-API-KEY 结果不符: passed=%v want=%v", got, tc.expect.apiKeyPass)
			}
			if got := isAuthPassed(runReq(env.adminJWT, "")); got != tc.expect.adminPass {
				t.Errorf("超管 JWT 结果不符: passed=%v want=%v", got, tc.expect.adminPass)
			}
		})
	}

	// 实测 /dashboard/cpu2 携带 ?token=<API_TOKEN> 放行
	cpu2Req := httptest.NewRequest(http.MethodGet, "/api/v1/dashboard/cpu2?token="+env.apiToken, nil)
	cpu2Rec := httptest.NewRecorder()
	env.srv.Handler().ServeHTTP(cpu2Rec, cpu2Req)
	if cpu2Rec.Code != http.StatusOK {
		t.Errorf("GET /api/v1/dashboard/cpu2?token= 期望 200，实际 %d", cpu2Rec.Code)
	}

	// 实测 storage/delete 在 X-API-KEY 模式下操作 local 被安全护栏拦截 403，且文档 x-auth-notes 明确标注
	delLocalReq := httptest.NewRequest(http.MethodPost, "/api/v1/storage/delete", bytes.NewBufferString(`{"storage":"local","path":"/tmp/sample.mkv"}`))
	delLocalReq.Header.Set("Content-Type", "application/json")
	delLocalReq.Header.Set("X-API-KEY", env.apiToken)
	delLocalRec := httptest.NewRecorder()
	env.srv.Handler().ServeHTTP(delLocalRec, delLocalReq)
	if delLocalRec.Code != http.StatusForbidden {
		t.Errorf("API_TOKEN 删除 local 存储期望 403，实际 %d body=%s", delLocalRec.Code, delLocalRec.Body.String())
	}
	delOp := rawPaths["/api/v1/storage/delete"].(map[string]any)["post"].(map[string]any)
	delNotes, _ := delOp["x-auth-notes"].(string)
	if !strings.Contains(delNotes, "local") || !strings.Contains(delNotes, "only_empty_dir") {
		t.Errorf("storage/delete x-auth-notes 应明确说明 local 与 only_empty_dir 护栏，实际=%q", delNotes)
	}
}

// TestOpenAPICoreEndpointSchemas 验证高频接口 Schema 字段完整性以及 reflect 循环引用保护。
func TestOpenAPICoreEndpointSchemas(t *testing.T) {
	env := newOpenAPITestEnv(t, true)
	defer env.cleanupFunc()

	_, doc := fetchOpenAPIDoc(t, env.srv, "/api/v1/openapi.json", env.adminJWT, "", "")
	paths := doc["paths"].(map[string]any)
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)

	resolveSchemaProps := func(schema map[string]any) map[string]any {
		if ref, ok := schema["$ref"].(string); ok {
			name := strings.TrimPrefix(ref, "#/components/schemas/")
			target, exists := schemas[name].(map[string]any)
			if !exists {
				t.Fatalf("未找到 $ref 指向的 schema 组件: %s", ref)
			}
			props, _ := target["properties"].(map[string]any)
			return props
		}
		props, _ := schema["properties"].(map[string]any)
		return props
	}

	bodyChecks := []struct {
		method     string
		path       string
		wantFields []string
	}{
		{http.MethodPost, "/api/v1/storage/list", []string{"storage", "path", "fileid"}},
		{http.MethodPost, "/api/v1/storage/mkdir", []string{"storage", "path", "name"}},
		{http.MethodPost, "/api/v1/storage/delete", []string{"storage", "path", "items", "only_empty_dir"}},
		{http.MethodPost, "/api/v1/storage/rename", []string{"storage", "path", "new_name", "recursive"}},
		{http.MethodPost, "/api/v1/storage/move", []string{"storage", "items", "target_path", "on_conflict"}},
		{http.MethodPost, "/api/v1/transfer/manual", []string{"path", "fileitems", "transfer_type", "tmdbid", "dry_run", "reorganize"}},
		{http.MethodPost, "/api/v1/subscribe", []string{"name", "type", "tmdbid", "skip_notify", "best_version", "episode_group"}},
		{http.MethodPut, "/api/v1/subscribe", []string{"id", "name", "best_version", "episode_group"}},
		{http.MethodPut, "/api/v1/subscribe/{id}", []string{"name", "best_version"}},
		{http.MethodPost, "/api/v1/download", []string{"downloader", "magnet", "save_path", "torrent_in", "media_in"}},
		{http.MethodPost, "/api/v1/media/scrape/{storage}", []string{"path", "tmdbid", "episode_group"}},
		{http.MethodPost, "/api/v1/site", []string{"name", "domain", "url"}},
		{http.MethodPost, "/api/v1/workflow", []string{"name", "trigger_type", "actions", "flows"}},
		{http.MethodPost, "/api/v1/workflow/simulate", []string{"workflow_id", "actions", "flows"}},
		{http.MethodPost, "/api/v1/login/access-token", []string{"username", "password", "otp_password"}},
		{http.MethodPost, "/api/v1/mcp/keys", []string{"name", "scopes", "expires_in_days"}},
	}

	for _, tc := range bodyChecks {
		pathItem, ok := paths[tc.path].(map[string]any)
		if !ok {
			t.Fatalf("缺失路径 %s", tc.path)
		}
		op, ok := pathItem[strings.ToLower(tc.method)].(map[string]any)
		if !ok {
			t.Fatalf("缺失方法 %s %s", tc.method, tc.path)
		}
		rb, ok := op["requestBody"].(map[string]any)
		if !ok {
			t.Fatalf("%s %s 缺少 requestBody", tc.method, tc.path)
		}
		content := rb["content"].(map[string]any)
		appJSON := content["application/json"].(map[string]any)
		props := resolveSchemaProps(appJSON["schema"].(map[string]any))
		for _, f := range tc.wantFields {
			if _, exists := props[f]; !exists {
				t.Errorf("%s %s requestBody schema 缺失字段 %q", tc.method, tc.path, f)
			}
		}
	}

	paramChecks := []struct {
		method     string
		path       string
		wantParams map[string]string // name -> in
	}{
		{http.MethodGet, "/api/v1/history/transfer", map[string]string{"title": "query", "status": "query", "page": "query", "count": "query"}},
		{http.MethodGet, "/api/v1/download", map[string]string{"name": "query", "status": "query", "include_all_tags": "query"}},
		{http.MethodGet, "/api/v1/search/title", map[string]string{"keyword": "query", "sites": "query", "rule_group": "query"}},
		{http.MethodGet, "/api/v1/media/recognize", map[string]string{"title": "query", "path": "query", "custom_words": "query"}},
		{http.MethodGet, "/api/v1/system/runscheduler2", map[string]string{"jobid": "query"}},
		{http.MethodPut, "/api/v1/subscribe/{id}", map[string]string{"id": "path"}},
		{http.MethodGet, "/api/v1/system/setting/{key}", map[string]string{"key": "path", "reveal": "query"}},
	}

	for _, tc := range paramChecks {
		op := paths[tc.path].(map[string]any)[strings.ToLower(tc.method)].(map[string]any)
		rawParams, _ := op["parameters"].([]any)
		got := make(map[string]string, len(rawParams))
		for _, item := range rawParams {
			pm := item.(map[string]any)
			got[pm["name"].(string)] = pm["in"].(string)
		}
		for name, in := range tc.wantParams {
			if got[name] != in {
				t.Errorf("%s %s 参数 %q 期望 in=%q，实际=%q", tc.method, tc.path, name, in, got[name])
			}
		}
	}

	// 验证 reflect schema 生成器面对循环引用不会递归溢出
	type cyclicNode struct {
		ID       string        `json:"id"`
		Parent   *cyclicNode   `json:"parent,omitempty"`
		Children []*cyclicNode `json:"children,omitempty"`
	}
	sb := newOpenAPISchemaBuilder()
	ref := sb.Ref(cyclicNode{})
	if ref["$ref"] != "#/components/schemas/CyclicNode" {
		t.Fatalf("自引用结构体期望返回 $ref，实际=%v", ref)
	}
	nodeDef := sb.defs["CyclicNode"]
	nodeProps := nodeDef["properties"].(map[string]any)
	parentSchema := nodeProps["parent"].(openAPISchema)
	if parentSchema["$ref"] != "#/components/schemas/CyclicNode" {
		t.Fatalf("自引用字段 parent 期望 $ref，实际=%v", parentSchema)
	}
}

// TestOpenAPISpecSanitization 断言生成的 OpenAPI 文档绝不泄露任何运行时密钥、凭据或本机目录路径。
func TestOpenAPISpecSanitization(t *testing.T) {
	env := newOpenAPITestEnv(t, true)
	defer env.cleanupFunc()

	rec, _ := fetchOpenAPIDoc(t, env.srv, "/api/v1/openapi.json", env.adminJWT, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("获取 OpenAPI 失败: %d", rec.Code)
	}
	body := rec.Body.String()

	forbidden := []string{
		env.secretKey,
		env.resSecret,
		env.apiToken,
		env.adminPass,
		env.tmpDir,
		filepath.Join(env.tmpDir, "user.db"),
	}
	for _, secret := range forbidden {
		if secret != "" && strings.Contains(body, secret) {
			t.Errorf("OpenAPI 规范输出中泄露了敏感信息或路径: %q", secret)
		}
	}
}
