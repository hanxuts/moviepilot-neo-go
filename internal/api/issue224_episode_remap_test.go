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
	"sync/atomic"
	"testing"
	"time"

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

type issue224LocalExec struct{}

func (issue224LocalExec) TransferLocal(_ context.Context, srcPath, destPath string, _ chain.TransferMode) error {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return err
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(destPath)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

type issue224StubPluginHost struct {
	remapCalls atomic.Int32
}

func (h *issue224StubPluginHost) InvokeAuthIntercept(context.Context, string, bool, string, map[string]any) domain.HookDecision {
	return domain.HookDecision{Allow: true}
}

func (h *issue224StubPluginHost) InvokeSubscribeIntercept(context.Context, string, bool, map[string]any) domain.HookDecision {
	return domain.HookDecision{Allow: true}
}

func (h *issue224StubPluginHost) ListPlugins(context.Context) []domain.PluginInfo { return nil }
func (h *issue224StubPluginHost) GetPluginUISchema(context.Context, string) (map[string]any, error) {
	return nil, nil
}
func (h *issue224StubPluginHost) InvokeAction(context.Context, string, string, string, []byte, map[string]string) (int, []byte, string, error) {
	return http.StatusNotFound, nil, "", nil
}
func (h *issue224StubPluginHost) StartPlugin(context.Context, string) error  { return nil }
func (h *issue224StubPluginHost) StopPlugin(context.Context, string) error   { return nil }
func (h *issue224StubPluginHost) ReloadPlugin(context.Context, string) error { return nil }

// InvokeEpisodeRemap 将虚拟动画 StarlightChronicle 的 S01E13 修正为 S02E01。
func (h *issue224StubPluginHost) InvokeEpisodeRemap(_ context.Context, in domain.EpisodeRemapHookInput) domain.EpisodeRemapHookResult {
	h.remapCalls.Add(1)
	var results []domain.EpisodeRemapItemResult
	for _, it := range in.Items {
		if strings.Contains(it.Title, "S01E13") || strings.Contains(it.Path, "S01E13") {
			s2, e1 := 2, 1
			results = append(results, domain.EpisodeRemapItemResult{
				Index:        it.Index,
				Updated:      true,
				Source:       "AnimeSplit12",
				BeginSeason:  &s2,
				BeginEpisode: &e1,
			})
		}
	}
	return domain.EpisodeRemapHookResult{Results: results}
}

func TestIssue224_TransferPreviewAndManualTransferRemapWithSubscribeBackfill(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()

	cfgDir := filepath.Join(tmpDir, "config")
	dlRoot := filepath.Join(tmpDir, "downloads")
	mediaRoot := filepath.Join(tmpDir, "media")
	for _, dir := range []string{cfgDir, dlRoot, mediaRoot} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	srcFile := filepath.Join(dlRoot, "StarlightChronicle.S01E13.1080p.WEB-DL.mkv")
	if err := os.WriteFile(srcFile, []byte("mock video payload"), 0o644); err != nil {
		t.Fatal(err)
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
		SecretKey:                        "issue224_secret_key_001",
		ResourceSecretKey:                "issue224_res_secret_001",
		APIToken:                         "issue224_api_token",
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

	_ = database.SetConfig(ctx, "Directories", []map[string]any{{
		"name":                    "默认",
		"download_path":           dlRoot,
		"library_path":            mediaRoot,
		"library_storage":         "local",
		"library_type_folder":     false,
		"library_category_folder": false,
	}})

	pluginHost := &issue224StubPluginHost{}
	recognizer := metainfo.NewEngine(metainfo.ParseOptions{})
	mediaChain := chain.NewMediaChain(recognizer, nil)
	subRepo := chain.NewDBSubscribeRepository(database)
	transferStore := chain.NewDBTransferHistoryStore(database)
	transferChain := chain.NewTransferChain(chain.TransferChainDeps{
		Projector:        domain.PathProjector{LocalRoot: mediaRoot},
		PathMutex:        keylock.NewPathMutex(),
		LocalExec:        issue224LocalExec{},
		HistoryStore:     transferStore,
		Events:           bus,
		EpisodeRemapHook: pluginHost,
	})
	subChain := chain.NewSubscribeChain(chain.SubscribeChainDeps{
		Repo:             subRepo,
		Recognizer:       recognizer,
		Events:           bus,
		SubLock:          keylock.NewSubscribeLock(),
		EpisodeRemapHook: pluginHost,
	})
	unbind := subChain.BindEvents(bus)
	t.Cleanup(unbind)

	// 创建目标季 S02（总 12 集、缺 12 集）的订阅
	subID, err := subRepo.CreateSubscribe(ctx, &chain.SubscribeRecord{
		Name:         "StarlightChronicle",
		Year:         "2026",
		Type:         domain.MediaTypeTV,
		TMDBID:       90224,
		Season:       2,
		TotalEpisode: 12,
		StartEpisode: 1,
		LackEpisode:  12,
		State:        chain.SubscribeStateRunning,
	})
	if err != nil {
		t.Fatalf("创建 S02 订阅失败: %v", err)
	}

	srv := api.NewServer(api.Dependencies{
		Config:         cfgMgr,
		DB:             database,
		Logs:           logMgr,
		Cache:          lru,
		Bus:            bus,
		Auth:           authSvc,
		Recognizer:     recognizer,
		MediaChain:     mediaChain,
		TransferChain:  transferChain,
		SubscribeChain: subChain,
		SubscribeRepo:  subRepo,
		PluginHost:     pluginHost,
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	adminToken := loginTestToken(t, ts.URL, "admin", "Admin@2026!")

	// 1. 整理预览：S01E13.mkv 经 episode.remap 映射为 Season 2 / S02E01
	q := url.Values{}
	q.Set("path", srcFile)
	q.Set("type", "电视剧")
	prevReq, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/transfer/name?"+q.Encode(), nil)
	prevReq.Header.Set("Authorization", "Bearer "+adminToken)
	prevResp, err := http.DefaultClient.Do(prevReq)
	if err != nil {
		t.Fatalf("请求整理预览失败: %v", err)
	}
	var prevBody struct {
		Success bool `json:"success"`
		Data    struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := json.NewDecoder(prevResp.Body).Decode(&prevBody); err != nil {
		_ = prevResp.Body.Close()
		t.Fatalf("解码预览响应失败: %v", err)
	}
	_ = prevResp.Body.Close()
	if !prevBody.Success || (!strings.Contains(prevBody.Data.Name, "Season 02") && !strings.Contains(prevBody.Data.Name, "Season 2")) || !strings.Contains(prevBody.Data.Name, "S02E01") {
		t.Fatalf("整理预览应输出 Season 02 / S02E01，实际=%+v", prevBody)
	}

	// 2. 手动整理真实落盘：输出到 Season 2/...S02E01.mkv 并通过 EventBus 回消 S02 缺集 E01
	manualPayload, _ := json.Marshal(map[string]any{
		"path":           srcFile,
		"target_storage": "local",
		"dest_root":      mediaRoot,
		"transfer_type":  "copy",
		"type":           "电视剧",
		"tmdbid":         90224,
		"subscribe_id":   subID,
	})
	manReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/transfer/manual", bytes.NewReader(manualPayload))
	manReq.Header.Set("Authorization", "Bearer "+adminToken)
	manReq.Header.Set("Content-Type", "application/json")
	manResp, err := http.DefaultClient.Do(manReq)
	if err != nil {
		t.Fatalf("请求手动整理失败: %v", err)
	}
	var manBody struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(manResp.Body).Decode(&manBody); err != nil {
		_ = manResp.Body.Close()
		t.Fatalf("解码手动整理响应失败: %v", err)
	}
	_ = manResp.Body.Close()
	if !manBody.Success {
		t.Fatalf("手动整理失败: %+v", manBody)
	}

	// 确认磁盘落盘文件确实位于 Season 2 且文件名含 S02E01
	foundRemappedFile := false
	_ = filepath.WalkDir(mediaRoot, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			slash := filepath.ToSlash(p)
			if (strings.Contains(slash, "Season 02") || strings.Contains(slash, "Season 2")) && strings.Contains(slash, "S02E01") {
				foundRemappedFile = true
			}
		}
		return nil
	})
	if !foundRemappedFile {
		t.Fatalf("媒体库未找到 Season 2 / S02E01 落盘文件")
	}

	// 等待 EventBus 异步消费完成并验证 S02 订阅 E01 已正确回消
	waitCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_ = bus.WaitIdle(waitCtx)

	updatedSub, err := subRepo.GetSubscribe(ctx, subID)
	if err != nil || updatedSub == nil {
		t.Fatalf("查询回消后订阅失败: err=%v sub=%v", err, updatedSub)
	}
	if updatedSub.LackEpisode != 11 {
		t.Fatalf("期望 S02 订阅缺集从 12 回消至 11，实际 lack=%d completed=%v", updatedSub.LackEpisode, updatedSub.CompletedEpisodes)
	}
	foundEp1 := false
	for _, ep := range updatedSub.CompletedEpisodes {
		if ep == 1 {
			foundEp1 = true
			break
		}
	}
	if !foundEp1 {
		t.Fatalf("期望 S02 订阅 CompletedEpisodes 包含 E01，实际=%v", updatedSub.CompletedEpisodes)
	}
	if pluginHost.remapCalls.Load() < 2 {
		t.Fatalf("预览与手动整理应均触发 episode.remap，实际调用=%d 次", pluginHost.remapCalls.Load())
	}
}
