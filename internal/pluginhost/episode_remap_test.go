package pluginhost

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func attachMockRemapPlugin(mgr *Manager, id string, order int, srv *httptest.Server) {
	mgr.mu.Lock()
	defer mgr.mu.Unlock()
	mgr.plugins[id] = &managedPlugin{
		manifest: pluginsdk.Manifest{
			ID:      id,
			Name:    id,
			Version: "1.0.0",
			Order:   order,
			Hooks:   []string{pluginsdk.HookEpisodeRemap},
		},
		state:   StateRunning,
		enabled: true,
		runtime: &mockPluginRuntime{
			client: &http.Client{
				Transport: rewriteHostTransport{target: srv.URL, base: srv.Client().Transport},
			},
			token: "test-tok",
		},
	}
}

func TestInvokeEpisodeRemap_ZeroCostWhenNoPlugins(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	_ = os.MkdirAll(pluginsDir, 0o755)

	mgr, err := NewManager(Config{
		PluginsDir: pluginsDir,
		ConfigDir:  tmpDir,
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	res := mgr.InvokeEpisodeRemap(ctx, domain.EpisodeRemapHookInput{
		Scene: "search",
		Items: []domain.EpisodeRemapItemInput{{Index: 0, Title: "StarlightChronicle S01E13"}},
	})
	if len(res.Results) != 0 {
		t.Fatalf("无插件时应零开销返回空结果，实际=%+v", res.Results)
	}
}

func TestInvokeEpisodeRemap_ChainedOrderAndBatchChunking(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	_ = os.MkdirAll(pluginsDir, 0o755)

	mgr, err := NewManager(Config{
		PluginsDir: pluginsDir,
		ConfigDir:  tmpDir,
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	var p1Batches atomic.Int32
	// 插件 1（Order=10）：把 S01E13 -> S02E01
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p1Batches.Add(1)
		var req pluginsdk.EpisodeRemapRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(req.Items) > episodeRemapBatchLimit {
			t.Errorf("单批条目数 %d 超过上限 %d", len(req.Items), episodeRemapBatchLimit)
		}
		results := make([]pluginsdk.EpisodeRemapResult, 0, len(req.Items))
		for _, it := range req.Items {
			s2 := 2
			ep := 1
			if it.BeginEpisode != nil && *it.BeginEpisode >= 13 {
				ep = *it.BeginEpisode - 12
			}
			results = append(results, pluginsdk.EpisodeRemapResult{
				Index:        it.Index,
				Updated:      true,
				BeginSeason:  &s2,
				BeginEpisode: &ep,
			})
		}
		_ = json.NewEncoder(w).Encode(pluginsdk.EpisodeRemapResponse{Results: results})
	}))
	defer srv1.Close()

	// 插件 2（Order=20）：验证收到上游已修正的 S02E01，并额外将其集号 +1 改为 S02E02（验证链式叠加）
	var p2SawSeason2 atomic.Bool
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.EpisodeRemapRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		results := make([]pluginsdk.EpisodeRemapResult, 0, 1)
		for _, it := range req.Items {
			if it.Index == 0 && it.BeginSeason != nil && *it.BeginSeason == 2 && it.BeginEpisode != nil && *it.BeginEpisode == 1 {
				p2SawSeason2.Store(true)
				s2 := 2
				e2 := 2
				results = append(results, pluginsdk.EpisodeRemapResult{
					Index:        it.Index,
					Updated:      true,
					Source:       "SecondPlug",
					BeginSeason:  &s2,
					BeginEpisode: &e2,
				})
			}
		}
		_ = json.NewEncoder(w).Encode(pluginsdk.EpisodeRemapResponse{Results: results})
	}))
	defer srv2.Close()

	// 故意先挂 Order=20 再挂 Order=10，验证按 Order 升序确定性执行
	attachMockRemapPlugin(mgr, "PlugB", 20, srv2)
	attachMockRemapPlugin(mgr, "PlugA", 10, srv1)

	const totalItems = 450
	items := make([]domain.EpisodeRemapItemInput, totalItems)
	s1 := 1
	for i := 0; i < totalItems; i++ {
		ep := 13 + (i % 12)
		items[i] = domain.EpisodeRemapItemInput{
			Index:        i,
			Title:        "StarlightChronicle S01E13",
			BeginSeason:  &s1,
			BeginEpisode: &ep,
		}
	}

	out := mgr.InvokeEpisodeRemap(ctx, domain.EpisodeRemapHookInput{
		Scene: "search",
		Items: items,
	})
	if p1Batches.Load() != 3 {
		t.Fatalf("450 条应按 200/批拆分为 3 批 IPC，实际=%d", p1Batches.Load())
	}
	if !p2SawSeason2.Load() {
		t.Fatalf("下游插件应观察到上游插件已修正后的 S02E01 季集状态")
	}
	if len(out.Results) != totalItems {
		t.Fatalf("期望返回 %d 条修正结果，实际=%d", totalItems, len(out.Results))
	}
	// Index 0 应由 PlugA(S02E01) -> PlugB(S02E02) 链式叠加
	if out.Results[0].Index != 0 || *out.Results[0].BeginSeason != 2 || *out.Results[0].BeginEpisode != 2 || out.Results[0].Source != "SecondPlug" {
		t.Fatalf("Index 0 链式叠加结果不符: %+v", out.Results[0])
	}
	// Index 449 应由 PlugA 映射且 Source 自动补为 PlugA
	last := out.Results[totalItems-1]
	if last.Index != totalItems-1 || *last.BeginSeason != 2 || last.Source != "PlugA" {
		t.Fatalf("末条分片结果不符: %+v", last)
	}
}

func TestInvokeEpisodeRemap_404AndTimeoutCircuitBreakDoNotBlockOthers(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	_ = os.MkdirAll(pluginsDir, 0o755)

	sink := &issue46LogSink{}
	mgr, err := NewManager(Config{
		PluginsDir:  pluginsDir,
		ConfigDir:   tmpDir,
		HookTimeout: 200 * time.Millisecond,
	}, Capabilities{
		LogSink: sink,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	// 1. 404 插件（Order=10）
	srv404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv404.Close()

	// 2. 超时慢插件（Order=20，等待请求取消或测试结束）
	slowDone := make(chan struct{})
	srvSlow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-slowDone:
		case <-time.After(5 * time.Second):
		}
	}))
	defer func() {
		close(slowDone)
		srvSlow.Close()
	}()

	// 3. 正常插件（Order=30）
	srvOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s2, e1 := 2, 1
		_ = json.NewEncoder(w).Encode(pluginsdk.EpisodeRemapResponse{
			Results: []pluginsdk.EpisodeRemapResult{{
				Index:        0,
				Updated:      true,
				BeginSeason:  &s2,
				BeginEpisode: &e1,
			}},
		})
	}))
	defer srvOK.Close()

	attachMockRemapPlugin(mgr, "Plug404", 10, srv404)
	attachMockRemapPlugin(mgr, "PlugSlow", 20, srvSlow)
	attachMockRemapPlugin(mgr, "PlugOK", 30, srvOK)

	s1, e13 := 1, 13
	start := time.Now()
	out := mgr.InvokeEpisodeRemap(ctx, domain.EpisodeRemapHookInput{
		Scene: "transfer",
		Items: []domain.EpisodeRemapItemInput{{
			Index:        0,
			Title:        "StarlightChronicle.S01E13.mkv",
			BeginSeason:  &s1,
			BeginEpisode: &e13,
		}},
	})
	elapsed := time.Since(start)
	if elapsed > 4*time.Second {
		t.Fatalf("慢插件熔断耗时过长: %v", elapsed)
	}
	if len(out.Results) != 1 || *out.Results[0].BeginSeason != 2 || *out.Results[0].BeginEpisode != 1 || out.Results[0].Source != "PlugOK" {
		t.Fatalf("前序插件 404/超时后，后续正常插件应继续生效，实际=%+v", out.Results)
	}

	sink.mu.Lock()
	joined := strings.Join(sink.logs, "\n")
	sink.mu.Unlock()
	if !strings.Contains(joined, "插件未实现 /_internal/hook/episode-remap 端点") {
		t.Fatalf("缺少 404 诊断 WARN 日志:\n%s", joined)
	}
	if !strings.Contains(joined, "EpisodeRemap Hook 超时或异常，熔断跳过该插件") {
		t.Fatalf("缺少超时熔断 WARN 日志:\n%s", joined)
	}
}

func TestInvokeEpisodeRemap_PartialFieldChainingPreservesUpstreamSeason(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	_ = os.MkdirAll(pluginsDir, 0o755)

	mgr, err := NewManager(Config{
		PluginsDir: pluginsDir,
		ConfigDir:  tmpDir,
	}, Capabilities{})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Shutdown(ctx)

	// 插件 A（Order=10）：仅修正季号为 BeginSeason=2，不修改集号
	srvSeasonOnly := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.EpisodeRemapRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s2 := 2
		_ = json.NewEncoder(w).Encode(pluginsdk.EpisodeRemapResponse{
			Results: []pluginsdk.EpisodeRemapResult{{
				Index:       req.Items[0].Index,
				Updated:     true,
				Source:      "SeasonPlugA",
				BeginSeason: &s2,
			}},
		})
	}))
	defer srvSeasonOnly.Close()

	// 插件 B（Order=20）：基于上游已更新的 BeginSeason=2，仅修正集号为 BeginEpisode=1（未重复填 BeginSeason）
	var sawUpstreamSeason2 atomic.Bool
	srvEpisodeOnly := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req pluginsdk.EpisodeRemapRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(req.Items) == 1 && req.Items[0].BeginSeason != nil && *req.Items[0].BeginSeason == 2 {
			sawUpstreamSeason2.Store(true)
		}
		e1 := 1
		_ = json.NewEncoder(w).Encode(pluginsdk.EpisodeRemapResponse{
			Results: []pluginsdk.EpisodeRemapResult{{
				Index:        req.Items[0].Index,
				Updated:      true,
				Source:       "EpisodePlugB",
				BeginEpisode: &e1,
			}},
		})
	}))
	defer srvEpisodeOnly.Close()

	attachMockRemapPlugin(mgr, "PlugB", 20, srvEpisodeOnly)
	attachMockRemapPlugin(mgr, "PlugA", 10, srvSeasonOnly)

	s1, e13, s2Target := 1, 13, 2
	orig := &domain.ParsedMedia{
		OrgString:    "StarlightChronicle S01E13 1080p",
		Type:         domain.MediaTypeTV,
		BeginSeason:  &s1,
		EndSeason:    &s1,
		BeginEpisode: &e13,
		EndEpisode:   &e13,
		EpisodeList:  []int{13},
		TotalEpisode: 1,
	}

	out := mgr.InvokeEpisodeRemap(ctx, domain.EpisodeRemapHookInput{
		Scene: "search",
		Items: []domain.EpisodeRemapItemInput{
			domain.BuildEpisodeRemapItemInput(0, orig.OrgString, "", "", orig, nil, 0, &s2Target, "", ""),
		},
	})
	if !sawUpstreamSeason2.Load() {
		t.Fatalf("下游插件 B 必须收到上游插件 A 修正后的 BeginSeason=2")
	}
	if len(out.Results) != 1 {
		t.Fatalf("期望返回 1 条合并结果，实际=%+v", out.Results)
	}
	finalParsed := domain.ApplyEpisodeRemap(orig, out.Results[0], &s2Target)
	if finalParsed.BeginSeason == nil || *finalParsed.BeginSeason != 2 ||
		finalParsed.BeginEpisode == nil || *finalParsed.BeginEpisode != 1 ||
		finalParsed.SeasonEpisode != "S02E01" {
		t.Fatalf("多插件 A改季+B改集 链式合并后必须得到 S02E01（绝不可退回 S01E01），实际 parsed=%+v res=%+v", finalParsed, out.Results[0])
	}
}
