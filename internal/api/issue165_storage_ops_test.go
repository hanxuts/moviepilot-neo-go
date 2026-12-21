package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
)

type issue165MockCloudState struct {
	mu sync.Mutex

	// u115: cid -> children
	u115Children map[string][]map[string]any
	// u115: fid -> info response
	u115Info map[string]map[string]any
	// u115: path -> info response
	u115ByPath map[string]map[string]any

	u115MoveCalls   [][]string
	u115DeleteCalls [][]string
	u115RenameCalls [][2]string

	// u139: parentID -> items
	u139Children    map[string][]map[string]any
	u139MoveCalls   [][]string
	u139TrashCalls  [][]string
	u139RenameCalls [][2]string

	u115FailListCID string
}

func newIssue165Env(t *testing.T, apiToken string) (*Server, *db.DB, *httptest.Server, *issue165MockCloudState, string, string, func()) {
	t.Helper()
	st := &issue165MockCloudState{
		u115Children: map[string][]map[string]any{
			"0": {
				{"fid": "100", "fn": "Media", "fc": "0", "fs": 0},
				{"fid": "200", "fn": "Inbox", "fc": "0", "fs": 0},
				{"fid": "300", "fn": "Archive", "fc": "0", "fs": 0},
			},
			"100": {
				{"fid": "101", "fn": "Movies", "fc": "0", "fs": 0},
			},
			"200": {
				{"fid": "201", "fn": "alpha.mkv", "fc": "1", "fs": 1024},
				{"fid": "202", "fn": "beta.mkv", "fc": "1", "fs": 2048},
				{"fid": "203", "fn": "EmptyDir", "fc": "0", "fs": 0},
				{"fid": "204", "fn": "NonEmptyDir", "fc": "0", "fs": 0},
			},
			"203": {},
			"204": {
				{"fid": "2041", "fn": "child.mkv", "fc": "1", "fs": 512},
			},
			"300": {
				{"fid": "301", "fn": "alpha.mkv", "fc": "1", "fs": 1024},
			},
		},
		u115Info: map[string]map[string]any{
			"100": {"file_id": "100", "file_name": "Media", "file_category": "0", "paths": []map[string]any{{"file_id": "0", "file_name": "根目录"}}},
			"101": {"file_id": "101", "file_name": "Movies", "file_category": "0", "paths": []map[string]any{{"file_id": "0", "file_name": "根目录"}, {"file_id": "100", "file_name": "Media"}}},
			"200": {"file_id": "200", "file_name": "Inbox", "file_category": "0", "paths": []map[string]any{{"file_id": "0", "file_name": "根目录"}}},
			"201": {"file_id": "201", "file_name": "alpha.mkv", "file_category": "1", "paths": []map[string]any{{"file_id": "0", "file_name": "根目录"}, {"file_id": "200", "file_name": "Inbox"}}},
			"202": {"file_id": "202", "file_name": "beta.mkv", "file_category": "1", "paths": []map[string]any{{"file_id": "0", "file_name": "根目录"}, {"file_id": "200", "file_name": "Inbox"}}},
			"203": {"file_id": "203", "file_name": "EmptyDir", "file_category": "0", "paths": []map[string]any{{"file_id": "0", "file_name": "根目录"}, {"file_id": "200", "file_name": "Inbox"}}},
			"204": {"file_id": "204", "file_name": "NonEmptyDir", "file_category": "0", "paths": []map[string]any{{"file_id": "0", "file_name": "根目录"}, {"file_id": "200", "file_name": "Inbox"}}},
			"300": {"file_id": "300", "file_name": "Archive", "file_category": "0", "paths": []map[string]any{{"file_id": "0", "file_name": "根目录"}}},
		},
		u115ByPath: map[string]map[string]any{
			"/Media":             {"file_id": "100", "file_name": "Media", "file_category": "0"},
			"/Media/Movies":      {"file_id": "101", "file_name": "Movies", "file_category": "0"},
			"/Inbox":             {"file_id": "200", "file_name": "Inbox", "file_category": "0"},
			"/Inbox/alpha.mkv":   {"file_id": "201", "file_name": "alpha.mkv", "file_category": "1"},
			"/Inbox/beta.mkv":    {"file_id": "202", "file_name": "beta.mkv", "file_category": "1"},
			"/Inbox/EmptyDir":    {"file_id": "203", "file_name": "EmptyDir", "file_category": "0"},
			"/Inbox/NonEmptyDir": {"file_id": "204", "file_name": "NonEmptyDir", "file_category": "0"},
			"/Archive":           {"file_id": "300", "file_name": "Archive", "file_category": "0"},
		},
		u139Children: map[string][]map[string]any{
			"/": {
				{"fileId": "d139-media", "name": "CloudMedia", "type": "folder"},
				{"fileId": "d139-inbox", "name": "Inbox", "type": "folder"},
				{"fileId": "d139-dest", "name": "Dest", "type": "folder"},
			},
			"d139-media": {
				{"fileId": "d139-tv", "name": "TV", "type": "folder"},
			},
			"d139-inbox": {
				{"fileId": "f139-a", "name": "a.mkv", "type": "file", "size": 100},
				{"fileId": "f139-b", "name": "b.mkv", "type": "file", "size": 200},
				{"fileId": "d139-empty", "name": "Empty139", "type": "folder"},
				{"fileId": "d139-full", "name": "Full139", "type": "folder"},
			},
			"d139-empty": {},
			"d139-full": {
				{"fileId": "f139-sub", "name": "nested.mkv", "type": "file", "size": 50},
			},
			"d139-dest": {
				{"fileId": "f139-conflict", "name": "a.mkv", "type": "file", "size": 100},
			},
		},
	}

	u115Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		st.mu.Lock()
		defer st.mu.Unlock()
		switch r.URL.Path {
		case "/open/ufile/files":
			cid := r.URL.Query().Get("cid")
			if st.u115FailListCID != "" && cid == st.u115FailListCID {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"state": false, "code": 500, "message": "upstream list error"})
				return
			}
			rows := st.u115Children[cid]
			if rows == nil {
				rows = []map[string]any{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0, "data": rows})
		case "/open/folder/get_info":
			if fid := r.URL.Query().Get("file_id"); fid != "" {
				if info, ok := st.u115Info[fid]; ok {
					_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0, "data": info})
					return
				}
			}
			if p := r.FormValue("path"); p != "" {
				if info, ok := st.u115ByPath[p]; ok {
					_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0, "data": info})
					return
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0, "data": map[string]any{}})
		case "/open/ufile/move":
			ids := strings.Split(r.FormValue("file_ids"), ",")
			st.u115MoveCalls = append(st.u115MoveCalls, ids)
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0})
		case "/open/ufile/delete":
			ids := strings.Split(r.FormValue("file_ids"), ",")
			st.u115DeleteCalls = append(st.u115DeleteCalls, ids)
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0})
		case "/open/ufile/update":
			st.u115RenameCalls = append(st.u115RenameCalls, [2]string{r.FormValue("file_id"), r.FormValue("file_name")})
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0})
		default:
			http.NotFound(w, r)
		}
	}))

	var u139Srv *httptest.Server
	u139Srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		st.mu.Lock()
		defer st.mu.Unlock()
		switch r.URL.Path {
		case "/route":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"routePolicyList": []map[string]any{
						{"modName": "personal", "httpsUrl": u139Srv.URL + "/hcy"},
					},
				},
			})
		case "/hcy/file/list":
			pid, _ := body["parentFileId"].(string)
			rows := st.u139Children[pid]
			if rows == nil {
				rows = []map[string]any{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"items":          rows,
					"nextPageCursor": nil,
				},
			})
		case "/hcy/file/batchMove":
			arr, _ := body["fileIds"].([]any)
			ids := make([]string, 0, len(arr))
			for _, v := range arr {
				ids = append(ids, fmt.Sprint(v))
			}
			st.u139MoveCalls = append(st.u139MoveCalls, ids)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		case "/hcy/recyclebin/batchTrash":
			arr, _ := body["fileIds"].([]any)
			ids := make([]string, 0, len(arr))
			for _, v := range arr {
				ids = append(ids, fmt.Sprint(v))
			}
			st.u139TrashCalls = append(st.u139TrashCalls, ids)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		case "/hcy/file/update":
			st.u139RenameCalls = append(st.u139RenameCalls, [2]string{fmt.Sprint(body["fileId"]), fmt.Sprint(body["fileName"])})
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))

	c115 := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: u115Srv.URL,
		APIQPS:         1000,
		DownURLQPS:     1000,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken: "test-u115-token",
			ExpiresIn:   7200,
			RefreshTime: time.Now().Unix(),
		},
	})
	c139 := cloud139.NewClient(cloud139.Config{
		MinRequestInterval: -1,
		RoutePolicyURL:     u139Srv.URL + "/route",
		AllowAnyHost:       true,
	})
	expMs := time.Now().Add(30 * 24 * time.Hour).UnixMilli()
	c139Auth := base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("web:13800138000:tokA|tokB|tokC|%d", expMs)))
	c139.SyncCredential(cloud139.Credential{
		Authorization: c139Auth,
		Mode:          cloud139.ModePersonalNew,
	})

	srv, database, _, _, baseCleanup := newStage2SecurityServer(t, apiToken, nil)
	srv.deps.Cloud115 = c115
	srv.deps.Cloud139 = c139

	workRoot := t.TempDir()
	// 配置受保护目录：本地媒体库根 + 115 媒体库根 + 139 媒体库根
	protectedLocalLib := filepath.Join(workRoot, "ProtectedRoot", "Library")
	if err := os.MkdirAll(protectedLocalLib, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = database.SetConfig(context.Background(), "Directories", []map[string]any{
		{
			"name":            "LocalLib",
			"storage":         "local",
			"download_path":   filepath.Join(workRoot, "ProtectedRoot", "Downloads"),
			"library_storage": "local",
			"library_path":    protectedLocalLib,
		},
		{
			"name":            "Cloud115Lib",
			"storage":         "u115",
			"download_path":   "/Media/Movies",
			"library_storage": "u115",
			"library_path":    "/Media/Movies",
		},
		{
			"name":            "Cloud139Lib",
			"storage":         "u139",
			"download_path":   "/CloudMedia/TV",
			"library_storage": "u139",
			"library_path":    "/CloudMedia/TV",
		},
	})

	ts := httptest.NewServer(srv.Handler())
	adminJWT, _ := loginUserTokens(t, ts.URL, "admin", "AdminPass123!")

	cleanup := func() {
		ts.Close()
		u115Srv.Close()
		u139Srv.Close()
		baseCleanup()
	}
	return srv, database, ts, st, workRoot, adminJWT, cleanup
}

func doIssue165Req(t *testing.T, baseURL, path string, payload any, authMode, secret string) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	reqURL := baseURL + path
	if authMode == "query_apikey" {
		sep := "?"
		if strings.Contains(reqURL, "?") {
			sep = "&"
		}
		reqURL += sep + "apikey=" + url.QueryEscape(secret)
	}
	req, err := http.NewRequest(http.MethodPost, reqURL, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	switch authMode {
	case "jwt":
		req.Header.Set("Authorization", "Bearer "+secret)
	case "header_apikey":
		req.Header.Set("X-API-KEY", secret)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, body
}

func TestIssue165_APITokenGuards_LocalForbiddenAndEmptyDirOnly(t *testing.T) {
	const apiToken = "test-api-token-issue165"
	_, _, ts, st, workRoot, adminJWT, cleanup := newIssue165Env(t, apiToken)
	defer cleanup()

	srcDir := filepath.Join(workRoot, "sandbox_src")
	dstDir := filepath.Join(workRoot, "sandbox_dst")
	_ = os.MkdirAll(srcDir, 0o755)
	_ = os.MkdirAll(dstDir, 0o755)
	sampleFile := filepath.Join(srcDir, "clip.mkv")
	_ = os.WriteFile(sampleFile, []byte("video"), 0o644)

	// 1. API_TOKEN（X-API-KEY 与 ?apikey=）对 local 执行 delete/rename/move 均必须返回 403
	for _, mode := range []string{"header_apikey", "query_apikey"} {
		for _, tc := range []struct {
			ep   string
			body map[string]any
		}{
			{"/api/v1/storage/delete", map[string]any{"storage": "local", "path": sampleFile}},
			{"/api/v1/storage/rename", map[string]any{"storage": "local", "path": sampleFile, "new_name": "renamed.mkv"}},
			{"/api/v1/storage/move", map[string]any{"storage": "local", "path": sampleFile, "target_path": dstDir}},
		} {
			code, body := doIssue165Req(t, ts.URL, tc.ep, tc.body, mode, apiToken)
			if code != http.StatusForbidden {
				t.Fatalf("API_TOKEN (%s) 调用 %s 操作 local 应返回 403，实际=%d body=%s", mode, tc.ep, code, string(body))
			}
		}
	}
	if _, err := os.Stat(sampleFile); err != nil {
		t.Fatalf("被拦截后本地文件必须保持完好: %v", err)
	}

	// 2. API_TOKEN 删云盘非空目录被拒（403），删云盘文件与空目录成功（u115 与 u139）
	code, body := doIssue165Req(t, ts.URL, "/api/v1/storage/delete", map[string]any{
		"storage": "u115",
		"fileid":  "204",
		"path":    "/Inbox/NonEmptyDir",
		"type":    "dir",
	}, "header_apikey", apiToken)
	if code != http.StatusForbidden {
		t.Fatalf("API_TOKEN 删除 115 非空目录应返回 403，实际=%d body=%s", code, string(body))
	}

	code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/delete", map[string]any{
		"storage": "u139",
		"fileid":  "d139-full",
		"path":    "/Inbox/Full139",
		"type":    "dir",
	}, "query_apikey", apiToken)
	if code != http.StatusForbidden {
		t.Fatalf("API_TOKEN 删除 139 非空目录应返回 403，实际=%d body=%s", code, string(body))
	}

	// API_TOKEN 删云盘空目录与普通文件成功
	for _, tc := range []map[string]any{
		{"storage": "u115", "fileid": "203", "path": "/Inbox/EmptyDir", "type": "dir"},
		{"storage": "u115", "fileid": "201", "path": "/Inbox/alpha.mkv", "type": "file"},
		{"storage": "u139", "fileid": "d139-empty", "path": "/Inbox/Empty139", "type": "dir"},
		{"storage": "u139", "fileid": "f139-a", "path": "/Inbox/a.mkv", "type": "file"},
	} {
		code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/delete", tc, "header_apikey", apiToken)
		if code != http.StatusOK || !strings.Contains(string(body), `"success":true`) {
			t.Fatalf("API_TOKEN 删除云盘文件/空目录 %+v 应成功，实际=%d body=%s", tc, code, string(body))
		}
	}

	// 3. 交互式管理员 JWT 可以删除云盘非空目录、删除本地非空目录与移动本地文件；显式传 only_empty_dir=true 时也拦截非空目录
	code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/delete", map[string]any{
		"storage":        "u115",
		"fileid":         "204",
		"path":           "/Inbox/NonEmptyDir",
		"type":           "dir",
		"only_empty_dir": true,
	}, "jwt", adminJWT)
	if code != http.StatusForbidden {
		t.Fatalf("交互式管理员传 only_empty_dir=true 删非空目录应返回 403，实际=%d body=%s", code, string(body))
	}

	code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/delete", map[string]any{
		"storage": "u115",
		"fileid":  "204",
		"path":    "/Inbox/NonEmptyDir",
		"type":    "dir",
	}, "jwt", adminJWT)
	if code != http.StatusOK || !strings.Contains(string(body), `"success":true`) {
		t.Fatalf("交互式管理员删 115 非空目录应成功，实际=%d body=%s", code, string(body))
	}

	// 本地非空目录删除与本地文件移动
	localNonEmpty := filepath.Join(srcDir, "non_empty_dir")
	_ = os.MkdirAll(localNonEmpty, 0o755)
	_ = os.WriteFile(filepath.Join(localNonEmpty, "inside.txt"), []byte("1"), 0o644)

	code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/delete", map[string]any{
		"storage":        "local",
		"path":           localNonEmpty,
		"only_empty_dir": true,
	}, "jwt", adminJWT)
	if code != http.StatusForbidden {
		t.Fatalf("本地 only_empty_dir=true 删非空目录应返回 403，实际=%d body=%s", code, string(body))
	}

	code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/delete", map[string]any{
		"storage": "local",
		"path":    localNonEmpty,
	}, "jwt", adminJWT)
	if code != http.StatusOK {
		t.Fatalf("交互式管理员删除本地非空目录应成功，实际=%d body=%s", code, string(body))
	}
	if _, err := os.Stat(localNonEmpty); !os.IsNotExist(err) {
		t.Fatalf("本地非空目录未被删除")
	}

	// 本地移动成功
	code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/move", map[string]any{
		"storage":     "local",
		"path":        sampleFile,
		"target_path": dstDir,
	}, "jwt", adminJWT)
	if code != http.StatusOK || !strings.Contains(string(body), `"success":true`) {
		t.Fatalf("交互式管理员本地移动应成功，实际=%d body=%s", code, string(body))
	}
	if _, err := os.Stat(filepath.Join(dstDir, "clip.mkv")); err != nil {
		t.Fatalf("移动后目标文件不存在: %v", err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.u115DeleteCalls) < 3 || len(st.u139TrashCalls) < 2 {
		t.Fatalf("云盘删除调用次数异常: u115=%d u139=%d", len(st.u115DeleteCalls), len(st.u139TrashCalls))
	}
}

func TestIssue165_ProtectedRootsBlockedAcrossDeleteRenameMove(t *testing.T) {
	_, _, ts, _, workRoot, adminJWT, cleanup := newIssue165Env(t, "tok-protected")
	defer cleanup()

	protectedAncestor := filepath.Join(workRoot, "ProtectedRoot")
	protectedLib := filepath.Join(protectedAncestor, "Library")
	safeDest := filepath.Join(workRoot, "SafeDest")
	_ = os.MkdirAll(safeDest, 0o755)

	cases := []struct {
		name string
		ep   string
		body map[string]any
	}{
		{"u115_root_slash_delete", "/api/v1/storage/delete", map[string]any{"storage": "u115", "path": "/"}},
		{"u115_root_zero_delete", "/api/v1/storage/delete", map[string]any{"storage": "u115", "fileid": "0"}},
		{"u115_config_root_delete", "/api/v1/storage/delete", map[string]any{"storage": "u115", "fileid": "101", "path": "/Media/Movies"}},
		{"u115_config_ancestor_by_fid_only", "/api/v1/storage/delete", map[string]any{"storage": "u115", "fileid": "100"}},
		{"u115_config_ancestor_rename", "/api/v1/storage/rename", map[string]any{"storage": "u115", "fileid": "100", "new_name": "Hacked"}},
		{"u115_config_root_move", "/api/v1/storage/move", map[string]any{"storage": "u115", "fileid": "101", "target_path": "/Archive"}},
		{"u139_root_delete", "/api/v1/storage/delete", map[string]any{"storage": "u139", "fileid": cloud139.RootIDPersonalOld}},
		{"u139_config_ancestor_delete", "/api/v1/storage/delete", map[string]any{"storage": "u139", "path": "/CloudMedia"}},
		{"u139_config_root_move", "/api/v1/storage/move", map[string]any{"storage": "u139", "path": "/CloudMedia/TV", "target_path": "/Dest"}},
		{"local_config_root_delete", "/api/v1/storage/delete", map[string]any{"storage": "local", "path": protectedLib}},
		{"local_config_ancestor_delete", "/api/v1/storage/delete", map[string]any{"storage": "local", "path": protectedAncestor}},
		{"local_config_ancestor_rename", "/api/v1/storage/rename", map[string]any{"storage": "local", "path": protectedAncestor, "new_name": "Other"}},
		{"local_config_root_move", "/api/v1/storage/move", map[string]any{"storage": "local", "path": protectedLib, "target_path": safeDest}},
	}

	for _, tc := range cases {
		code, body := doIssue165Req(t, ts.URL, tc.ep, tc.body, "jwt", adminJWT)
		if code != http.StatusForbidden {
			t.Fatalf("%s 应返回 403，实际=%d body=%s", tc.name, code, string(body))
		}
	}
}

func TestIssue165_MoveValidationConflictSkipAndRename409(t *testing.T) {
	_, _, ts, st, workRoot, adminJWT, cleanup := newIssue165Env(t, "tok-move")
	defer cleanup()

	// 1. 超过 50 项返回 400
	over50 := make([]map[string]any, 0, 51)
	for i := 0; i < 51; i++ {
		over50 = append(over50, map[string]any{"path": fmt.Sprintf("/Inbox/f%d.mkv", i), "fileid": fmt.Sprintf("%d", 5000+i)})
	}
	code, _ := doIssue165Req(t, ts.URL, "/api/v1/storage/move", map[string]any{
		"storage":     "u115",
		"items":       over50,
		"target_path": "/Archive",
	}, "jwt", adminJWT)
	if code != http.StatusBadRequest {
		t.Fatalf("move 超过 50 项应返回 400，实际=%d", code)
	}
	code, _ = doIssue165Req(t, ts.URL, "/api/v1/storage/delete", map[string]any{
		"storage": "u115",
		"items":   over50,
	}, "jwt", adminJWT)
	if code != http.StatusBadRequest {
		t.Fatalf("delete 超过 50 项应返回 400，实际=%d", code)
	}

	// 2. 禁止跨存储、非法 on_conflict、自移入自身/子目录、源目标同目录
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{
			"cross_storage",
			map[string]any{"storage": "u115", "fileid": "201", "path": "/Inbox/alpha.mkv", "target": map[string]any{"storage": "u139", "path": "/Dest"}},
		},
		{
			"invalid_on_conflict",
			map[string]any{"storage": "u115", "fileid": "201", "path": "/Inbox/alpha.mkv", "target_path": "/Archive", "on_conflict": "overwrite"},
		},
		{
			"move_dir_into_self",
			map[string]any{"storage": "u115", "fileid": "200", "path": "/Inbox", "target_path": "/Inbox", "target_fileid": "200"},
		},
		{
			"move_dir_into_child",
			map[string]any{"storage": "u115", "fileid": "200", "path": "/Inbox", "target_path": "/Inbox/EmptyDir", "target_fileid": "203"},
		},
		{
			"move_same_parent",
			map[string]any{"storage": "u115", "fileid": "201", "path": "/Inbox/alpha.mkv", "target_path": "/Inbox", "target_fileid": "200"},
		},
	} {
		code, body := doIssue165Req(t, ts.URL, "/api/v1/storage/move", tc.body, "jwt", adminJWT)
		if code != http.StatusBadRequest {
			t.Fatalf("%s 应返回 400，实际=%d body=%s", tc.name, code, string(body))
		}
	}

	// 3. u115 批量移动：alpha.mkv 在 /Archive 已存在同名项，默认 on_conflict="error" 返回 409 且不执行任何移动
	batchMovePayload := map[string]any{
		"storage": "u115",
		"items": []map[string]any{
			{"fileid": "201", "path": "/Inbox/alpha.mkv", "name": "alpha.mkv", "type": "file"},
			{"fileid": "202", "path": "/Inbox/beta.mkv", "name": "beta.mkv", "type": "file"},
		},
		"target_path":   "/Archive",
		"target_fileid": "300",
	}
	code, body := doIssue165Req(t, ts.URL, "/api/v1/storage/move", batchMovePayload, "jwt", adminJWT)
	if code != http.StatusConflict {
		t.Fatalf("115 同名冲突默认应返回 409，实际=%d body=%s", code, string(body))
	}
	var conflictResp storageBatchResponse
	if err := json.Unmarshal(body, &conflictResp); err != nil {
		t.Fatal(err)
	}
	if len(conflictResp.Conflicts) != 1 || conflictResp.Conflicts[0] != "alpha.mkv" {
		t.Fatalf("冲突列表不符合预期: %+v", conflictResp)
	}
	st.mu.Lock()
	if len(st.u115MoveCalls) != 0 {
		t.Fatalf("默认 409 冲突时不应执行任何移动，实际=%v", st.u115MoveCalls)
	}
	st.mu.Unlock()

	// 4. u115 批量移动 on_conflict="skip"：跳过 alpha.mkv，移动 beta.mkv，并返回逐项结果
	batchMovePayload["on_conflict"] = "skip"
	code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/move", batchMovePayload, "jwt", adminJWT)
	if code != http.StatusOK {
		t.Fatalf("on_conflict=skip 应返回 200，实际=%d body=%s", code, string(body))
	}
	var skipResp storageBatchResponse
	if err := json.Unmarshal(body, &skipResp); err != nil {
		t.Fatal(err)
	}
	if !skipResp.Success || skipResp.Succeeded != 1 || skipResp.Skipped != 1 || skipResp.Failed != 0 || len(skipResp.Results) != 2 {
		t.Fatalf("on_conflict=skip 汇总不符合预期: %+v", skipResp)
	}
	if skipResp.Results[0].Status != "skipped" || skipResp.Results[1].Status != "moved" {
		t.Fatalf("逐项状态不符合预期: %+v", skipResp.Results)
	}
	st.mu.Lock()
	if len(st.u115MoveCalls) != 1 || len(st.u115MoveCalls[0]) != 1 || st.u115MoveCalls[0][0] != "202" {
		t.Fatalf("on_conflict=skip 应仅移动 fileid=202，实际=%v", st.u115MoveCalls)
	}
	st.mu.Unlock()

	// 5. u139 批量移动 on_conflict="error" 返回 409，on_conflict="skip" 跳过 a.mkv 移动 b.mkv
	u139MovePayload := map[string]any{
		"storage": "u139",
		"items": []map[string]any{
			{"fileid": "f139-a", "path": "/Inbox/a.mkv", "name": "a.mkv", "type": "file"},
			{"fileid": "f139-b", "path": "/Inbox/b.mkv", "name": "b.mkv", "type": "file"},
		},
		"target_path":   "/Dest",
		"target_fileid": "d139-dest",
	}
	code, _ = doIssue165Req(t, ts.URL, "/api/v1/storage/move", u139MovePayload, "jwt", adminJWT)
	if code != http.StatusConflict {
		t.Fatalf("u139 同名冲突默认应返回 409，实际=%d", code)
	}
	u139MovePayload["on_conflict"] = "skip"
	code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/move", u139MovePayload, "jwt", adminJWT)
	if code != http.StatusOK || !strings.Contains(string(body), `"skipped":1`) || !strings.Contains(string(body), `"succeeded":1`) {
		t.Fatalf("u139 skip 移动不符合预期: %d body=%s", code, string(body))
	}

	// 6. 云盘 rename 同父目录同名冲突返回 409（u115 & u139）
	code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/rename", map[string]any{
		"storage":  "u115",
		"fileid":   "202",
		"path":     "/Inbox/beta.mkv",
		"new_name": "alpha.mkv",
	}, "jwt", adminJWT)
	if code != http.StatusConflict {
		t.Fatalf("u115 rename 同名冲突应返回 409，实际=%d body=%s", code, string(body))
	}
	code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/rename", map[string]any{
		"storage":  "u139",
		"fileid":   "f139-b",
		"path":     "/Inbox/b.mkv",
		"new_name": "a.mkv",
	}, "jwt", adminJWT)
	if code != http.StatusConflict {
		t.Fatalf("u139 rename 同名冲突应返回 409，实际=%d body=%s", code, string(body))
	}
	// 非法名称含 .. 拒绝
	code, _ = doIssue165Req(t, ts.URL, "/api/v1/storage/rename", map[string]any{
		"storage":  "u115",
		"fileid":   "202",
		"path":     "/Inbox/beta.mkv",
		"new_name": "bad..name.mkv",
	}, "jwt", adminJWT)
	if code != http.StatusForbidden {
		t.Fatalf("rename 名称含 .. 应返回 403，实际=%d", code)
	}

	// 7. 本地批量移动：同名冲突默认 409，on_conflict=skip 跳过冲突项继续移动其余项
	lSrc := filepath.Join(workRoot, "lsrc")
	lDst := filepath.Join(workRoot, "ldst")
	_ = os.MkdirAll(lSrc, 0o755)
	_ = os.MkdirAll(lDst, 0o755)
	_ = os.WriteFile(filepath.Join(lSrc, "dup.mkv"), []byte("src-dup"), 0o644)
	_ = os.WriteFile(filepath.Join(lSrc, "ok.mkv"), []byte("src-ok"), 0o644)
	_ = os.WriteFile(filepath.Join(lDst, "dup.mkv"), []byte("dst-existing"), 0o644)

	localBatch := map[string]any{
		"storage": "local",
		"items": []map[string]any{
			{"path": filepath.Join(lSrc, "dup.mkv"), "name": "dup.mkv"},
			{"path": filepath.Join(lSrc, "ok.mkv"), "name": "ok.mkv"},
		},
		"target_path": lDst,
	}
	code, _ = doIssue165Req(t, ts.URL, "/api/v1/storage/move", localBatch, "jwt", adminJWT)
	if code != http.StatusConflict {
		t.Fatalf("本地 move 同名冲突应返回 409，实际=%d", code)
	}
	localBatch["on_conflict"] = "skip"
	code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/move", localBatch, "jwt", adminJWT)
	if code != http.StatusOK || !strings.Contains(string(body), `"succeeded":1`) || !strings.Contains(string(body), `"skipped":1`) {
		t.Fatalf("本地 move skip 失败: %d %s", code, string(body))
	}
	if got, _ := os.ReadFile(filepath.Join(lDst, "dup.mkv")); string(got) != "dst-existing" {
		t.Fatalf("本地目标已有文件被误覆盖: %q", string(got))
	}
	if got, _ := os.ReadFile(filepath.Join(lDst, "ok.mkv")); string(got) != "src-ok" {
		t.Fatalf("本地无冲突文件未成功移动: %q", string(got))
	}
}

func TestIssue165_CloudFileCacheInvalidationSubtreeOnDeleteRenameMove(t *testing.T) {
	_, database, ts, _, _, adminJWT, cleanup := newIssue165Env(t, "tok-cache")
	defer cleanup()
	ctx := context.Background()
	now := time.Now()

	// 预置目录及多层子树缓存
	seed := []db.CloudFileCacheRecord{
		{StorageSlug: "u115", RemoteFileID: "204", ParentCID: "200", CloudPath: "/Inbox/NonEmptyDir", IsDir: true, UpdatedAt: now},
		{StorageSlug: "u115", RemoteFileID: "2041", ParentCID: "204", CloudPath: "/Inbox/NonEmptyDir/child.mkv", IsDir: false, UpdatedAt: now},
		{StorageSlug: "u115", RemoteFileID: "203", ParentCID: "200", CloudPath: "/Inbox/EmptyDir", IsDir: true, UpdatedAt: now},
		{StorageSlug: "u115", RemoteFileID: "2031", ParentCID: "203", CloudPath: "/Inbox/EmptyDir/sub/nested.mkv", IsDir: false, UpdatedAt: now},
		{StorageSlug: "u115", RemoteFileID: "202", ParentCID: "200", CloudPath: "/Inbox/beta.mkv", IsDir: false, UpdatedAt: now},
	}
	if err := database.UpsertCloudFileCacheBatch(ctx, seed); err != nil {
		t.Fatal(err)
	}

	// 1. Delete 目录（204）必须清理目录自身与子文件 2041 缓存
	code, body := doIssue165Req(t, ts.URL, "/api/v1/storage/delete", map[string]any{
		"storage": "u115",
		"items": []map[string]any{
			{"fileid": "204", "path": "/Inbox/NonEmptyDir", "type": "dir"},
		},
	}, "jwt", adminJWT)
	if code != http.StatusOK || !strings.Contains(string(body), `"succeeded":1`) {
		t.Fatalf("批量删除目录失败: %d %s", code, string(body))
	}
	if rec, _ := database.GetCloudFileCacheByID(ctx, "u115", "204"); rec != nil {
		t.Fatalf("删除目录后 204 缓存仍残留: %+v", rec)
	}
	if rec, _ := database.GetCloudFileCacheByID(ctx, "u115", "2041"); rec != nil {
		t.Fatalf("删除目录后子树 2041 缓存仍残留: %+v", rec)
	}

	// 2. Rename 目录（203）必须清理旧路径自身与子树 2031 缓存
	code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/rename", map[string]any{
		"storage":  "u115",
		"fileid":   "203",
		"path":     "/Inbox/EmptyDir",
		"type":     "dir",
		"new_name": "RenamedEmptyDir",
	}, "jwt", adminJWT)
	if code != http.StatusOK || !strings.Contains(string(body), `"success":true`) {
		t.Fatalf("重命名目录失败: %d %s", code, string(body))
	}
	if rec, _ := database.GetCloudFileCacheByID(ctx, "u115", "203"); rec != nil {
		t.Fatalf("重命名目录后 203 缓存仍残留: %+v", rec)
	}
	if rec, _ := database.GetCloudFileCacheByPath(ctx, "u115", "/Inbox/EmptyDir/sub/nested.mkv"); rec != nil {
		t.Fatalf("重命名目录后旧子树缓存仍残留: %+v", rec)
	}

	// 3. Move 文件（202）必须清理原缓存节点
	code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/move", map[string]any{
		"storage":       "u115",
		"fileid":        "202",
		"path":          "/Inbox/beta.mkv",
		"target_path":   "/Archive",
		"target_fileid": "300",
	}, "jwt", adminJWT)
	if code != http.StatusOK || !strings.Contains(string(body), `"succeeded":1`) {
		t.Fatalf("移动文件失败: %d %s", code, string(body))
	}
	if rec, _ := database.GetCloudFileCacheByID(ctx, "u115", "202"); rec != nil {
		t.Fatalf("移动文件后 202 缓存仍残留: %+v", rec)
	}
}

func TestIssue165_SecurityBypassRegression_SpoofedTypeAndPathAndFailClosed(t *testing.T) {
	const apiToken = "test-api-token-bypass"
	_, _, ts, st, _, adminJWT, cleanup := newIssue165Env(t, apiToken)
	defer cleanup()

	// 用例 A：API_TOKEN 删除 u115 非空目录 204 与 u139 非空目录 d139-full 时故意伪造 "type": "file"，
	// 无论是否同时携带 path 或只传 fileid，都必须返回 403 且零上游删除调用
	spoofTypeCases := []struct {
		name string
		body map[string]any
	}{
		{
			"u115_nonempty_with_path_spoof_file",
			map[string]any{"storage": "u115", "fileid": "204", "path": "/Inbox/NonEmptyDir", "type": "file"},
		},
		{
			"u115_nonempty_fid_only_spoof_file",
			map[string]any{"storage": "u115", "fileid": "204", "type": "file"},
		},
		{
			"u139_nonempty_with_path_spoof_file",
			map[string]any{"storage": "u139", "fileid": "d139-full", "path": "/Inbox/Full139", "type": "file"},
		},
		{
			"u139_nonempty_fid_only_spoof_file",
			map[string]any{"storage": "u139", "fileid": "d139-full", "type": "file"},
		},
		{
			"u139_nonempty_fake_file_path_spoof_file",
			map[string]any{"storage": "u139", "fileid": "d139-full", "path": "/Inbox/a.mkv", "type": "file"},
		},
	}
	for _, tc := range spoofTypeCases {
		code, body := doIssue165Req(t, ts.URL, "/api/v1/storage/delete", tc.body, "header_apikey", apiToken)
		if code != http.StatusForbidden {
			t.Fatalf("用例 A [%s] 伪造 type=file 删非空目录必须返回 403，实际=%d body=%s", tc.name, code, string(body))
		}
	}

	// 用例 B：u139 未知类型且探测失败时，API_TOKEN 即使伪造 type="file" 删除必须 Fail-Closed 返回 403
	code, body := doIssue165Req(t, ts.URL, "/api/v1/storage/delete", map[string]any{
		"storage": "u139",
		"fileid":  "f139-unknown-node",
		"type":    "file",
	}, "header_apikey", apiToken)
	if code != http.StatusForbidden {
		t.Fatalf("用例 B u139 未知类型删除必须 Fail-Closed 返回 403，实际=%d body=%s", code, string(body))
	}

	// 用例 C：携带受保护目录 fileid（u115 "100"/"101" 与 u139 "d139-media"）但伪造无害 path: "/Inbox/fake.mkv"
	// 执行 delete / rename / move，全部必须返回 403 且零上游写调用
	spoofPathCases := []struct {
		name string
		ep   string
		body map[string]any
	}{
		{"u115_100_delete_fake_path", "/api/v1/storage/delete", map[string]any{"storage": "u115", "fileid": "100", "path": "/Inbox/fake.mkv", "type": "file"}},
		{"u115_100_rename_fake_path", "/api/v1/storage/rename", map[string]any{"storage": "u115", "fileid": "100", "path": "/Inbox/fake.mkv", "new_name": "Pwned"}},
		{"u115_100_move_fake_path", "/api/v1/storage/move", map[string]any{"storage": "u115", "fileid": "100", "path": "/Inbox/fake.mkv", "target_path": "/Archive", "target_fileid": "300"}},
		{"u115_101_delete_fake_path", "/api/v1/storage/delete", map[string]any{"storage": "u115", "fileid": "101", "path": "/Inbox/fake.mkv", "type": "file"}},
		{"u115_101_rename_fake_path", "/api/v1/storage/rename", map[string]any{"storage": "u115", "fileid": "101", "path": "/Inbox/fake.mkv", "new_name": "PwnedMovies"}},
		{"u115_101_move_fake_path", "/api/v1/storage/move", map[string]any{"storage": "u115", "fileid": "101", "path": "/Inbox/fake.mkv", "target_path": "/Archive", "target_fileid": "300"}},
		{"u139_media_delete_fake_path", "/api/v1/storage/delete", map[string]any{"storage": "u139", "fileid": "d139-media", "path": "/Inbox/fake.mkv", "type": "file"}},
		{"u139_media_rename_fake_path", "/api/v1/storage/rename", map[string]any{"storage": "u139", "fileid": "d139-media", "path": "/Inbox/fake.mkv", "new_name": "Pwned139"}},
		{"u139_media_move_fake_path", "/api/v1/storage/move", map[string]any{"storage": "u139", "fileid": "d139-media", "path": "/Inbox/fake.mkv", "target_path": "/Dest", "target_fileid": "d139-dest"}},
	}
	for _, tc := range spoofPathCases {
		code, body := doIssue165Req(t, ts.URL, tc.ep, tc.body, "jwt", adminJWT)
		if code != http.StatusForbidden {
			t.Fatalf("用例 C [%s] 伪造无害 path 搭配受保护 fileid 必须返回 403，实际=%d body=%s", tc.name, code, string(body))
		}
	}

	// 用例 D：rename 父目录列举上游异常时 Fail-Closed 返回 502，不得静默放行覆盖
	st.mu.Lock()
	st.u115FailListCID = "200"
	st.mu.Unlock()
	code, body = doIssue165Req(t, ts.URL, "/api/v1/storage/rename", map[string]any{
		"storage":  "u115",
		"fileid":   "202",
		"path":     "/Inbox/beta.mkv",
		"new_name": "gamma.mkv",
	}, "jwt", adminJWT)
	st.mu.Lock()
	st.u115FailListCID = ""
	if code != http.StatusBadGateway {
		st.mu.Unlock()
		t.Fatalf("用例 D rename 父目录列举失败应 Fail-Closed 返回 502，实际=%d body=%s", code, string(body))
	}
	// 全程零上游写调用（delete / trash / rename / move 均必须为 0）
	if len(st.u115DeleteCalls) != 0 || len(st.u115RenameCalls) != 0 || len(st.u115MoveCalls) != 0 ||
		len(st.u139TrashCalls) != 0 || len(st.u139RenameCalls) != 0 || len(st.u139MoveCalls) != 0 {
		st.mu.Unlock()
		t.Fatalf("所有拦截与 Fail-Closed 用例均必须零上游写调用: u115(del=%d ren=%d mov=%d) u139(trash=%d ren=%d mov=%d)",
			len(st.u115DeleteCalls), len(st.u115RenameCalls), len(st.u115MoveCalls),
			len(st.u139TrashCalls), len(st.u139RenameCalls), len(st.u139MoveCalls))
	}
	st.mu.Unlock()
}
