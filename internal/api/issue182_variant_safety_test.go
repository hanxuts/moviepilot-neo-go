package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/cache"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud115"
	"github.com/4Nest/moviepilot-neo-go/internal/cloud139"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/eventbus"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/mediaserver"
)

func makeSynthetic139Auth(phone string, exp time.Time) string {
	raw := fmt.Sprintf("web:%s:tokA|tokB|tokC|%d", phone, exp.UnixMilli())
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

// TestIssue182_HistoryTransferDelete_BlocksSharedRefAndPathMismatch 验证防线 1 (V-2)：
// 1. 删除转移历史勾选 deletedest=true 时，若同一 (u115, remote_file_id) 被其他活跃 strm_record 引用，硬拦截绝不删云端且保留缓存；
// 2. u115 GetItemStrict 返回非 NotFound 500 报错时，Fail-Closed 绝不穿透按旧 file_id 盲删；
// 3. u139 旧路径已移走返回 NotFound 时，绝不跳过路径检查直接按旧 file_id 调 Trash。
func TestIssue182_HistoryTransferDelete_BlocksSharedRefAndPathMismatch(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	strmRoot := filepath.Join(tmpDir, "strm")
	if err := os.MkdirAll(strmRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	var u115DeleteCalls atomic.Int32
	var u115Return500 atomic.Bool
	u115Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/open/folder/get_info":
			if u115Return500.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"state":false,"message":"rate limit 500"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": false, "code": 430004, "message": "not found", "data": []any{},
			})
		case "/open/ufile/delete":
			u115DeleteCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer u115Srv.Close()

	mock115 := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: u115Srv.URL,
		WebAPIBaseURL:  u115Srv.URL,
		APIQPS:         100,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken:  "synthetic_access_v2",
			RefreshToken: "synthetic_refresh_v2",
		},
	})
	defer mock115.Close()

	var u139TrashCalls atomic.Int32
	var u139Srv *httptest.Server
	u139Srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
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
			// 根目录只有新路径目录 NewDir，旧路径 OldDir 已移走 -> GetItemStrict("/media/OldDir/Ep.mkv") 返回 ErrNotFound
			_ = json.NewEncoder(w).Encode(map[string]any{
				"success": true,
				"data": map[string]any{
					"items":          []map[string]any{},
					"nextPageCursor": nil,
				},
			})
		case "/hcy/recyclebin/batchTrash":
			u139TrashCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer u139Srv.Close()

	mock139 := cloud139.NewClient(cloud139.Config{
		MinRequestInterval: -1,
		RoutePolicyURL:     u139Srv.URL + "/route",
		AllowAnyHost:       true,
	})
	mock139.SyncCredential(cloud139.Credential{
		Authorization: makeSynthetic139Auth("13800138000", time.Now().Add(30*24*time.Hour)),
		Mode:          cloud139.ModePersonalNew,
		RootID:        "/",
	})

	boot := &config.BootstrapConfig{
		ProjectName:       "MoviePilot",
		Host:              "127.0.0.1",
		Port:              3801,
		ConfigDir:         tmpDir,
		LogDir:            filepath.Join(tmpDir, "logs"),
		DBType:            "sqlite",
		DBSQLitePath:      filepath.Join(tmpDir, "v2.db"),
		DBWALEnable:       true,
		SecretKey:         "synthetic_secret_v2_0001",
		ResourceSecretKey: "synthetic_res_v2_0001",
		APIToken:          "synthetic_api_token_v2",
		Superuser:         "admin",
		SuperuserPassword: "SyntheticPass123!",
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	defer logMgr.Close(context.Background())
	bus := eventbus.New(16)
	defer bus.Close()
	cfgMgr := config.NewManager(boot, database)
	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	suppressor := mediaserver.NewSelfDeleteSuppressor(0)
	wp := &mediaserver.WebhookProcessor{SelfDeleteSuppressor: suppressor}

	srv := NewServer(Dependencies{
		Config:          cfgMgr,
		DB:              database,
		Logs:            logMgr,
		Cache:           cache.NewShardedLRU(64, 2),
		Bus:             bus,
		Auth:            authSvc,
		Cloud115:        mock115,
		Cloud139:        mock139,
		WebhookProc:     wp,
		DefaultStrmRoot: strmRoot,
	})

	// 场景 A：新路径活 strm_record 指向 fid-shared-115，删除指向旧路径但同 file_id 的历史记录 -> 绝不删云端与缓存
	activeNewStrm := filepath.Join(strmRoot, "NewShow", "Ep01.strm")
	if err := os.MkdirAll(filepath.Dir(activeNewStrm), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(activeNewStrm, []byte("https://example.com/redirect/p/pc1/Ep01.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertStrmRecord(ctx, &domain.StrmRecord{
		StrmPath:     activeNewStrm,
		MediaRelPath: "NewShow/Ep01.mkv",
		StorageSlug:  "u115",
		RemoteFileID: "fid-shared-115",
		PickCode:     "pc1",
		CloudPath:    "/media/NewShow/Ep01.mkv",
		Source:       "organize",
	}); err != nil {
		t.Fatal(err)
	}
	if err := database.UpsertCloudFileCache(ctx, db.CloudFileCacheRecord{
		StorageSlug:  "u115",
		RemoteFileID: "fid-shared-115",
		CloudPath:    "/media/NewShow/Ep01.mkv",
		UpdatedAt:    time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	destItemA, _ := json.Marshal(map[string]any{
		"storage": "u115",
		"path":    "/media/OldShow/Ep01.mkv",
		"fileid":  "fid-shared-115",
	})
	resA, err := database.Exec(ctx, `
		INSERT INTO transferhistory (src, dest, src_storage, dest_storage, dest_fileitem, status, title)
		VALUES ('/dl/Ep01.mkv', '/media/OldShow/Ep01.mkv', 'local', 'u115', ?, 1, 'Sample Show')
	`, string(destItemA))
	if err != nil {
		t.Fatal(err)
	}
	histIDA, _ := resA.LastInsertId()

	reqA := httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/history/transfer?deletedest=true&apikey=%s", boot.APIToken),
		strings.NewReader(fmt.Sprintf(`{"id":%d}`, histIDA)))
	reqA.Header.Set("Content-Type", "application/json")
	recA := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recA, reqA)
	if recA.Code != http.StatusOK {
		t.Fatalf("场景 A HTTP=%d body=%s", recA.Code, recA.Body.String())
	}
	if u115DeleteCalls.Load() != 0 {
		t.Fatalf("场景 A 存在新路径共享引用时严禁调用 115 Delete，实际调用=%d", u115DeleteCalls.Load())
	}
	if cached, _ := database.GetCloudFileCacheByID(ctx, "u115", "fid-shared-115"); cached == nil {
		t.Fatalf("场景 A 严禁误删新路径 cloud_file_cache")
	}

	// 场景 B：u115 GetItemStrict 返回 500 错误 -> Fail-Closed 绝不穿透按旧 fid 删云端
	u115Return500.Store(true)
	destItemB, _ := json.Marshal(map[string]any{
		"storage": "u115",
		"path":    "/media/ErrorShow/Ep02.mkv",
		"fileid":  "fid-err-115",
	})
	resB, err := database.Exec(ctx, `
		INSERT INTO transferhistory (src, dest, src_storage, dest_storage, dest_fileitem, status, title)
		VALUES ('/dl/Ep02.mkv', '/media/ErrorShow/Ep02.mkv', 'local', 'u115', ?, 1, 'Sample Show 2')
	`, string(destItemB))
	if err != nil {
		t.Fatal(err)
	}
	histIDB, _ := resB.LastInsertId()

	reqB := httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/history/transfer?deletedest=true&apikey=%s", boot.APIToken),
		strings.NewReader(fmt.Sprintf(`{"id":%d}`, histIDB)))
	reqB.Header.Set("Content-Type", "application/json")
	recB := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recB, reqB)
	if u115DeleteCalls.Load() != 0 {
		t.Fatalf("场景 B GetItemStrict 500 报错时严禁穿透按旧 fid 删 115 云端，实际调用=%d", u115DeleteCalls.Load())
	}

	// 场景 C：u139 旧路径已移走（GetItemStrict 返回 NotFound）但历史带旧 file_id -> 绝不盲调 Trash
	destItemC, _ := json.Marshal(map[string]any{
		"storage": "u139",
		"path":    "/media/OldDir/Ep03.mkv",
		"fileid":  "fid-moved-139",
	})
	resC, err := database.Exec(ctx, `
		INSERT INTO transferhistory (src, dest, src_storage, dest_storage, dest_fileitem, status, title)
		VALUES ('/dl/Ep03.mkv', '/media/OldDir/Ep03.mkv', 'local', 'u139', ?, 1, 'Sample Show 3')
	`, string(destItemC))
	if err != nil {
		t.Fatal(err)
	}
	histIDC, _ := resC.LastInsertId()

	reqC := httptest.NewRequest(http.MethodDelete, fmt.Sprintf("/api/v1/history/transfer?deletedest=true&apikey=%s", boot.APIToken),
		strings.NewReader(fmt.Sprintf(`{"id":%d}`, histIDC)))
	reqC.Header.Set("Content-Type", "application/json")
	recC := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recC, reqC)
	if u139TrashCalls.Load() != 0 {
		t.Fatalf("场景 C 移动云盘旧路径已移走时严禁跳过路径核验按旧 fid 调 Trash，实际调用=%d", u139TrashCalls.Load())
	}
}

// TestIssue182_MCPDeleteCloudFile_CrossChecksPathAndFileID 验证防线 1 (V-4)：
// MCP DeleteCloudFile 同时传入 fileID 与伪造/过期 cloudPath 时，经云端 GetInfoByID 交叉校验发现路径不符必须 Fail-Closed 拒绝删除。
func TestIssue182_MCPDeleteCloudFile_CrossChecksPathAndFileID(t *testing.T) {
	ctx := context.Background()
	var deleteCalls atomic.Int32
	u115Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open/folder/get_info":
			// 实际该 file_id 已经迁至 /media/ProtectedNew/Episode.mkv
			_ = json.NewEncoder(w).Encode(map[string]any{
				"state": true,
				"code":  0,
				"data": map[string]any{
					"file_id":       "fid-real-999",
					"file_name":     "Episode.mkv",
					"file_category": "1",
					"paths": []map[string]any{
						{"file_id": "0", "file_name": "根目录"},
						{"file_id": "10", "file_name": "media"},
						{"file_id": "20", "file_name": "ProtectedNew"},
					},
				},
			})
		case "/open/ufile/delete":
			deleteCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{"state": true, "code": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer u115Srv.Close()

	mock115 := cloud115.NewClient(cloud115.Config{
		StorageSlug:    "u115",
		OpenAPIBaseURL: u115Srv.URL,
		WebAPIBaseURL:  u115Srv.URL,
		APIQPS:         100,
		OpenAPI: cloud115.OpenAPICredential{
			AccessToken:  "synthetic_access_v4",
			RefreshToken: "synthetic_refresh_v4",
		},
	})
	defer mock115.Close()

	adapter := newMCPCloudAdapter(Dependencies{Cloud115: mock115})
	_, err := adapter.DeleteCloudFile(ctx, "tester", "k1", "u115", "fid-real-999", "/media/StaleOld/Episode.mkv", false)
	if err == nil {
		t.Fatalf("传入与云端权威路径不一致的 cloudPath 时必须 Fail-Closed 拒绝删除")
	}
	if deleteCalls.Load() != 0 {
		t.Fatalf("路径与 fileid 冲突时严禁调用 115 Delete，实际调用=%d", deleteCalls.Load())
	}
}
