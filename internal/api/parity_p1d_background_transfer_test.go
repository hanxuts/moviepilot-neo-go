package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/api"
	"github.com/4Nest/moviepilot-neo-go/internal/auth"
	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/config"
	"github.com/4Nest/moviepilot-neo-go/internal/db"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/logging"
	"github.com/4Nest/moviepilot-neo-go/internal/metainfo"
)

type parityP1DSlowLocalExec struct {
	mu           sync.Mutex
	firstStarted chan struct{}
	delay        time.Duration
	blockUntilCx bool
	completed    []string
	canceledCnt  atomic.Int32
}

func (e *parityP1DSlowLocalExec) TransferLocal(ctx context.Context, src, dst string, _ chain.TransferMode) error {
	e.mu.Lock()
	ch := e.firstStarted
	e.firstStarted = nil
	e.mu.Unlock()
	if ch != nil {
		close(ch)
	}
	if e.blockUntilCx {
		<-ctx.Done()
		e.canceledCnt.Add(1)
		return ctx.Err()
	}
	if e.delay > 0 {
		select {
		case <-time.After(e.delay):
		case <-ctx.Done():
			e.canceledCnt.Add(1)
			return ctx.Err()
		}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		return err
	}
	e.mu.Lock()
	e.completed = append(e.completed, filepath.Base(src))
	e.mu.Unlock()
	return nil
}

func (e *parityP1DSlowLocalExec) completedList() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, len(e.completed))
	copy(out, e.completed)
	return out
}

func setupParityP1DManualTransferServer(t *testing.T, localExec chain.LocalTransferExecutor, media *domain.MediaInfo) (*api.Server, *httptest.Server, string, *db.DB, string) {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	boot := &config.BootstrapConfig{
		ProjectName:              "MoviePilot",
		Host:                     "127.0.0.1",
		Port:                     3891,
		ConfigDir:                tmp,
		LogDir:                   filepath.Join(tmp, "logs"),
		DBType:                   "sqlite",
		DBSQLitePath:             filepath.Join(tmp, "p1d_bg_transfer.db"),
		DBWALEnable:              true,
		SecretKey:                "test_secret_p1d_001",
		ResourceSecretKey:        "test_res_p1d_001",
		APIToken:                 "test_api_token_p1d_001",
		Superuser:                "admin",
		SuperuserPassword:        "TestPass@2026!",
		AccessTokenExpireMinutes: 60,
	}
	database, err := db.Open(ctx, db.Config{Type: "sqlite", SQLitePath: boot.DBSQLitePath, WALEnable: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })

	mediaTmp := t.TempDir()
	dlRoot := filepath.Join(mediaTmp, "downloads")
	libRoot := filepath.Join(mediaTmp, "library")
	if err := os.MkdirAll(dlRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(libRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := database.SetConfig(ctx, "Directories", []any{
		map[string]any{
			"name":                    "ParityP1DLocal",
			"download_path":           dlRoot,
			"library_path":            libRoot,
			"library_storage":         "local",
			"transfer_type":           "copy",
			"scraping":                false,
			"library_category_folder": false,
		},
	}); err != nil {
		t.Fatal(err)
	}

	tc := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:    domain.PathProjector{LocalRoot: libRoot},
		LocalExec:    localExec,
		HistoryStore: chain.NewDBTransferHistoryStore(database),
	})
	t.Cleanup(func() { tc.Close() })

	cfgMgr := config.NewManager(boot, database)
	logMgr, err := logging.NewManager(logging.Config{LogDir: boot.LogDir, DefaultLevel: "INFO"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logMgr.Close(context.Background()) })

	authSvc := auth.NewService(boot, database, logMgr, nil, nil)
	if err := authSvc.EnsureDefaultAdmin(ctx); err != nil {
		t.Fatal(err)
	}

	lexEngine := metainfo.NewEngine(metainfo.ParseOptions{})
	mediaChain := chain.NewMediaChain(lexEngine, &guardStubMetaGateway{media: media})

	srv := api.NewServer(api.Dependencies{
		DB:            database,
		Config:        cfgMgr,
		Auth:          authSvc,
		Logs:          logMgr,
		Recognizer:    lexEngine,
		LexEngine:     lexEngine,
		MediaChain:    mediaChain,
		TransferChain: tc,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	token := loginTestToken(t, ts.URL, boot.Superuser, boot.SuperuserPassword)
	return srv, ts, token, database, dlRoot
}

func TestParityP1DBackgroundTransferGracefulDrainAndRejectNew(t *testing.T) {
	firstStarted := make(chan struct{})
	exec := &parityP1DSlowLocalExec{
		firstStarted: firstStarted,
		delay:        140 * time.Millisecond,
	}
	srv, ts, token, database, dlRoot := setupParityP1DManualTransferServer(t, exec, &domain.MediaInfo{
		Title:  "Demo Show",
		Year:   "2026",
		Type:   domain.MediaTypeTV,
		TMDBID: 90001,
	})

	files := make([]string, 3)
	for i, name := range []string{"Demo.Show.S01E01.mkv", "Demo.Show.S01E02.mkv", "Demo.Show.S01E03.mkv"} {
		p := filepath.Join(dlRoot, name)
		if err := os.WriteFile(p, []byte("episode-data"), 0o644); err != nil {
			t.Fatal(err)
		}
		files[i] = p
	}

	resp, raw := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", token, map[string]any{
		"background":     true,
		"src_storage":    "local",
		"target_storage": "local",
		"transfer_type":  "copy",
		"type_name":      "电视剧",
		"tmdbid":         90001,
		"season":         1,
		"fileitems": []map[string]any{
			{"storage": "local", "path": files[0], "name": filepath.Base(files[0])},
			{"storage": "local", "path": files[1], "name": filepath.Base(files[1])},
			{"storage": "local", "path": files[2], "name": filepath.Base(files[2])},
		},
	})
	var submitEnv api.APIResponse
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &submitEnv) != nil || !submitEnv.Success {
		t.Fatalf("提交后台整理应返回 200 且 success=true，实际 %d body=%s", resp.StatusCode, string(raw))
	}

	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("第 1 个后台整理项未按预期进入执行")
	}

	// 在第 1 项执行途中触发优雅停机排空：应等待第 1 项安全落盘并跳过未开始的第 2/3 项
	drainCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.CloseBackgroundTransfers(drainCtx); err != nil {
		t.Fatalf("CloseBackgroundTransfers 预期成功排空，实际错误: %v", err)
	}

	completed := exec.completedList()
	if len(completed) != 1 || completed[0] != "Demo.Show.S01E01.mkv" {
		t.Fatalf("停机宽限期应让在途第 1 项安全完成并跳过未开始项，实际 completed=%v", completed)
	}
	if exec.canceledCnt.Load() != 0 {
		t.Fatalf("在途第 1 项应在宽限期内优雅落盘而非被粗暴截断，canceled=%d", exec.canceledCnt.Load())
	}

	rows, _, err := database.ListTransferHistory(context.Background(), "", nil, 1, 10)
	if err != nil || len(rows) != 1 || !rows[0].Status {
		t.Fatalf("第 1 项整理历史应完整写入成功，rows=%+v err=%v", rows, err)
	}

	// 停机后再次提交新的 background=true 整理必须被 503 拒绝
	resp2, raw2 := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", token, map[string]any{
		"background":     true,
		"src_storage":    "local",
		"target_storage": "local",
		"transfer_type":  "copy",
		"type_name":      "电视剧",
		"tmdbid":         90001,
		"season":         1,
		"fileitems": []map[string]any{
			{"storage": "local", "path": files[1], "name": filepath.Base(files[1])},
		},
	})
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("停机后新提交 background=true 应返回 503，实际 %d body=%s", resp2.StatusCode, string(raw2))
	}
	var env api.APIResponse
	if err := json.Unmarshal(raw2, &env); err != nil || env.Success {
		t.Fatalf("停机拒收应返回 success=false，body=%s", string(raw2))
	}
}

func TestParityP1DBackgroundTransferGraceTimeoutCancelsStuckItem(t *testing.T) {
	firstStarted := make(chan struct{})
	exec := &parityP1DSlowLocalExec{
		firstStarted: firstStarted,
		blockUntilCx: true,
	}
	srv, ts, token, _, dlRoot := setupParityP1DManualTransferServer(t, exec, &domain.MediaInfo{
		Title:  "Slow Film",
		Year:   "2026",
		Type:   domain.MediaTypeMovie,
		TMDBID: 90002,
	})
	srv.SetBackgroundTransferGraceTimeout(70 * time.Millisecond)

	src := filepath.Join(dlRoot, "Slow.Film.2026.mkv")
	if err := os.WriteFile(src, []byte("slow-film"), 0o644); err != nil {
		t.Fatal(err)
	}

	resp, raw := doAuthedJSON(t, http.MethodPost, ts.URL+"/api/v1/transfer/manual", token, map[string]any{
		"background":     true,
		"src_storage":    "local",
		"target_storage": "local",
		"transfer_type":  "copy",
		"type_name":      "电影",
		"tmdbid":         90002,
		"fileitems": []map[string]any{
			{"storage": "local", "path": src, "name": filepath.Base(src)},
		},
	})
	var submitEnv api.APIResponse
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &submitEnv) != nil || !submitEnv.Success {
		t.Fatalf("提交后台整理应返回 200 且 success=true，实际 %d body=%s", resp.StatusCode, string(raw))
	}
	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatalf("慢整理任务未按预期进入执行")
	}

	start := time.Now()
	drainCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.CloseBackgroundTransfers(drainCtx); err != nil {
		t.Fatalf("宽限超时取消后应正常等待收尾退出，实际错误: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond || elapsed > 1500*time.Millisecond {
		t.Fatalf("应经历 ~70ms 宽限期后取消退出，实际耗时: %v", elapsed)
	}
	if exec.canceledCnt.Load() != 1 {
		t.Fatalf("宽限超时后应取消在途慢任务，canceled=%d", exec.canceledCnt.Load())
	}
}
