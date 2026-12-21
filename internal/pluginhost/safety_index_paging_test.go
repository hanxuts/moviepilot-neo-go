package pluginhost_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type mutableTransferSafety struct {
	mu    sync.RWMutex
	items []domain.TransferSafetyItem
	err   error
}

func (s *mutableTransferSafety) Set(items []domain.TransferSafetyItem, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items = items
	s.err = err
}

func (s *mutableTransferSafety) ListSafeTransferredItems(_ context.Context) ([]domain.TransferSafetyItem, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.err != nil {
		return nil, s.err
	}
	out := make([]domain.TransferSafetyItem, len(s.items))
	copy(out, s.items)
	return out, nil
}

func TestSafetyIndexPaging_EndToEndOverUDS(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	tmpDir := t.TempDir()
	pluginsDir := filepath.Join(tmpDir, "plugins")
	srcDir := filepath.Join(tmpDir, "probe_src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}

	probeSrc := `package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type safetyProbePlugin struct {
	host *pluginsdk.HostClient
}

func (p *safetyProbePlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		ID:               "SafetyProbe",
		Name:             "SafetyProbe",
		Version:          "1.0.0",
		APIVersion:       1,
		Runtime:          pluginsdk.RuntimeBinary,
		Binary:           "safetyprobe",
		StorageNamespace: "SafetyProbe",
		Permissions:      []string{pluginsdk.PermTransferRead},
	}
}

func (p *safetyProbePlugin) Init(_ context.Context, host *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	p.host = host
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}

func (p *safetyProbePlugin) Stop(_ context.Context) error { return nil }

func (p *safetyProbePlugin) HandleAction(ctx context.Context, req *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	switch req.Action {
	case "/probe/safety-all":
		items, err := p.host.ListTransferSafetyItems(ctx)
		if err != nil {
			// 模拟 SeedCleaner fail-closed：查询失败时绝不放行删种，返回 503 与 protected=true
			return pluginsdk.JSON(http.StatusServiceUnavailable, map[string]any{
				"ok":        false,
				"protected": true,
				"error":     err.Error(),
			})
		}
		seen := make(map[int64]struct{}, len(items))
		dup := 0
		var firstID, lastID int64
		for i, it := range items {
			if i == 0 {
				firstID = it.TransferID
			}
			lastID = it.TransferID
			if _, ok := seen[it.TransferID]; ok {
				dup++
			}
			seen[it.TransferID] = struct{}{}
		}
		return pluginsdk.JSON(http.StatusOK, map[string]any{
			"ok":       true,
			"count":    len(items),
			"dup":      dup,
			"first_id": firstID,
			"last_id":  lastID,
		})

	case "/probe/safety-legacy-unpaged":
		page, err := p.host.ListTransferSafetyPage(ctx, "", "", 0, 0)
		if err != nil {
			return pluginsdk.JSON(http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error()})
		}
		return pluginsdk.JSON(http.StatusOK, map[string]any{"ok": true, "count": len(page.Items)})

	case "/probe/safety-page":
		var params map[string]any
		if err := json.Unmarshal(req.Body, &params); err != nil {
			return pluginsdk.JSON(http.StatusBadRequest, map[string]any{"ok": false, "error": err.Error()})
		}
		str := func(k string) string {
			v, _ := params[k].(string)
			return v
		}
		num := func(k string) int64 {
			v, _ := params[k].(float64)
			return int64(v)
		}
		page, err := p.host.ListTransferSafetyPage(ctx, str("snapshot_id"), str("cursor"), int(num("limit")), num("max_bytes"))
		if err != nil {
			return pluginsdk.JSON(http.StatusConflict, map[string]any{"ok": false, "error": err.Error()})
		}
		return pluginsdk.JSON(http.StatusOK, page)

	case "/probe/safety-too-large":
		p.host.SetMaxResponseBytes(2048)
		defer p.host.SetMaxResponseBytes(0)
		_, err := p.host.ListTransferSafetyPage(ctx, "", "0", 100, 1<<20)
		return pluginsdk.JSON(http.StatusOK, map[string]any{
			"too_large": errors.Is(err, pluginsdk.ErrResponseTooLarge),
			"error":     fmt.Sprint(err),
			"has_eof":   err != nil && strings.Contains(err.Error(), "unexpected end of JSON input"),
		})
	}
	return pluginsdk.JSON(http.StatusNotFound, map[string]any{"error": "not found"})
}

func main() {
	if err := pluginsdk.Serve(&safetyProbePlugin{}); err != nil {
		log.Println(err)
		os.Exit(1)
	}
}
`
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(probeSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	probeDir := filepath.Join(pluginsDir, "safetyprobe")
	if err := os.MkdirAll(probeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `id: SafetyProbe
name: SafetyProbe
version: 1.0.0
api_version: 1
runtime: binary
binary: safetyprobe
storage_namespace: SafetyProbe
permissions:
  - transfer:read
`
	if err := os.WriteFile(filepath.Join(probeDir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	buildPluginBinary(t, repoRoot, filepath.Join(srcDir, "main.go"), filepath.Join(probeDir, "safetyprobe"))

	safety := &mutableTransferSafety{}
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:     pluginsDir,
		Superuser:      "admin",
		HookTimeout:    800 * time.Millisecond,
		HealthInterval: 1 * time.Second,
	}, pluginhost.Capabilities{
		TransferSafety: pluginhost.DomainTransferSafetyAdapter{Checker: safety},
	})
	if err != nil {
		t.Fatalf("启动插件宿主失败: %v", err)
	}
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mgr.Shutdown(shutCtx)
	}()

	ctx := context.Background()
	if err := mgr.StartAll(ctx); err != nil {
		t.Fatalf("StartAll 失败: %v", err)
	}
	if _, err := mgr.UpdatePluginGrants(ctx, "SafetyProbe", []string{pluginsdk.PermTransferRead}, "admin"); err != nil {
		t.Fatalf("授权失败: %v", err)
	}

	t.Run("小批量正常过滤与向后兼容无分页", func(t *testing.T) {
		safety.Set([]domain.TransferSafetyItem{
			{TransferID: 10, DownloadHash: "hash_ok_1", SrcPath: "/downloads/example/1.mkv", DestPath: "/media/example/1.mkv", DestStorage: "local", Status: true},
			{TransferID: 20, DownloadHash: "hash_ok_2", SrcPath: "/downloads/example/2.mkv", DestPath: "/media/example/2.mkv", DestStorage: "local", Status: true},
			{TransferID: 30, DownloadHash: "hash_ok_3", SrcPath: "/downloads/example/3.mkv", DestPath: "/media/example/3.mkv", DestStorage: "local", Status: true},
			{TransferID: 40, DownloadHash: "hash_bad_status", SrcPath: "/downloads/example/4.mkv", DestPath: "/media/example/4.mkv", DestStorage: "local", Status: false},
			{TransferID: 50, DownloadHash: "hash_ok_4", SrcPath: "/downloads/example/5.mkv", DestPath: "/media/example/5.mkv", DestStorage: "local", Status: true},
		}, nil)

		status, body, _, err := mgr.InvokeAction(ctx, "SafetyProbe", "/probe/safety-all", http.MethodGet, nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("小批量分页拉取失败: status=%d err=%v body=%s", status, err, string(body))
		}
		var res struct {
			OK      bool  `json:"ok"`
			Count   int   `json:"count"`
			Dup     int   `json:"dup"`
			FirstID int64 `json:"first_id"`
			LastID  int64 `json:"last_id"`
		}
		if err := json.Unmarshal(body, &res); err != nil {
			t.Fatal(err)
		}
		if !res.OK || res.Count != 4 || res.Dup != 0 || res.FirstID != 10 || res.LastID != 50 {
			t.Fatalf("小批量结果异常: %+v", res)
		}

		// 向后兼容无分页参数
		status, body, _, err = mgr.InvokeAction(ctx, "SafetyProbe", "/probe/safety-legacy-unpaged", http.MethodGet, nil, nil)
		if err != nil || status != http.StatusOK || !strings.Contains(string(body), `"count":4`) {
			t.Fatalf("向后兼容无分页请求失败: status=%d err=%v body=%s", status, err, string(body))
		}
	})

	t.Run("超大批量超过24MiB通过分页完整读回", func(t *testing.T) {
		const totalItems = 90000
		big := make([]domain.TransferSafetyItem, totalItems)
		var encodedBytes int
		for i := 0; i < totalItems; i++ {
			item := domain.TransferSafetyItem{
				TransferID:   int64(i + 1),
				DownloadHash: fmt.Sprintf("0123456789abcdef0123456789abcdef%08d", i),
				SrcPath:      fmt.Sprintf("/downloads/example/series/Season_01/Example.Show.S01E%05d.2160p.WEB-DL.mkv", i),
				DestPath:     fmt.Sprintf("/media/example/series/Season_01/Example.Show.S01E%05d.2160p.WEB-DL.mkv", i),
				DestStorage:  "local",
				Status:       true,
			}
			big[i] = item
			if i == 0 {
				raw, _ := json.Marshal(item)
				encodedBytes = (len(raw) + 1) * totalItems
			}
		}
		if encodedBytes <= 24<<20 {
			t.Fatalf("测试构造数据应大于 24 MiB，实际估算 %d 字节", encodedBytes)
		}
		safety.Set(big, nil)

		status, body, _, err := mgr.InvokeAction(ctx, "SafetyProbe", "/probe/safety-all", http.MethodGet, nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("超大批量分页拉取失败: status=%d err=%v body=%s", status, err, string(body))
		}
		var res struct {
			OK      bool  `json:"ok"`
			Count   int   `json:"count"`
			Dup     int   `json:"dup"`
			FirstID int64 `json:"first_id"`
			LastID  int64 `json:"last_id"`
		}
		if err := json.Unmarshal(body, &res); err != nil {
			t.Fatal(err)
		}
		if !res.OK || res.Count != totalItems || res.Dup != 0 || res.FirstID != 1 || res.LastID != totalItems {
			t.Fatalf("9万条分页拉取结果不完整: %+v", res)
		}

		// 未传分页参数的旧请求超过 8 MiB 限制应被显式拒绝（413），绝不静默截断
		status, body, _, err = mgr.InvokeAction(ctx, "SafetyProbe", "/probe/safety-legacy-unpaged", http.MethodGet, nil, nil)
		if err != nil || status != http.StatusBadGateway || !strings.Contains(string(body), `"ok":false`) {
			t.Fatalf("超大批量无分页请求应被明确拒绝: status=%d err=%v body=%s", status, err, string(body))
		}
	})

	t.Run("SDK单次读超限显式返回ErrResponseTooLarge", func(t *testing.T) {
		items := make([]domain.TransferSafetyItem, 30)
		for i := range items {
			items[i] = domain.TransferSafetyItem{
				TransferID:   int64(i + 1),
				DownloadHash: fmt.Sprintf("hash_large_%03d", i),
				SrcPath:      "/downloads/example/" + strings.Repeat("x", 120) + fmt.Sprintf("_%03d.mkv", i),
				DestStorage:  "local",
				Status:       true,
			}
		}
		safety.Set(items, nil)

		status, body, _, err := mgr.InvokeAction(ctx, "SafetyProbe", "/probe/safety-too-large", http.MethodGet, nil, nil)
		if err != nil || status != http.StatusOK {
			t.Fatalf("超限探测调用失败: status=%d err=%v body=%s", status, err, string(body))
		}
		var res struct {
			TooLarge bool   `json:"too_large"`
			Error    string `json:"error"`
			HasEOF   bool   `json:"has_eof"`
		}
		if err := json.Unmarshal(body, &res); err != nil {
			t.Fatal(err)
		}
		if !res.TooLarge || res.HasEOF {
			t.Fatalf("期望显式返回 ErrResponseTooLarge 且不包含 unexpected end of JSON input: %+v", res)
		}
	})

	t.Run("快照失效与后端查询失败时FailClosed保持保种保护", func(t *testing.T) {
		// 1. 构造 30 条记录，按 limit=5 创建第 1 个快照
		items := make([]domain.TransferSafetyItem, 30)
		for i := range items {
			items[i] = domain.TransferSafetyItem{
				TransferID: int64(i + 1), DownloadHash: fmt.Sprintf("hash_%02d", i),
				SrcPath: "/downloads/example/item.mkv", DestPath: "/media/example/item.mkv", DestStorage: "local", Status: true,
			}
		}
		safety.Set(items, nil)

		req1, _ := json.Marshal(map[string]any{"cursor": "0", "limit": 5})
		st1, b1, _, err := mgr.InvokeAction(ctx, "SafetyProbe", "/probe/safety-page", http.MethodPost, req1, nil)
		if err != nil || st1 != http.StatusOK {
			t.Fatalf("第 1 页建快照失败: st=%d err=%v body=%s", st1, err, string(b1))
		}
		var p1 pluginsdk.TransferSafetyPage
		if err := json.Unmarshal(b1, &p1); err != nil {
			t.Fatal(err)
		}
		if p1.SnapshotID == "" || !p1.HasMore {
			t.Fatalf("期望第 1 页返回有效 SnapshotID 与 HasMore=true: %+v", p1)
		}

		// 2. 连续创建 16 个新快照，淘汰首个快照
		for i := 0; i < 16; i++ {
			st, b, _, derr := mgr.InvokeAction(ctx, "SafetyProbe", "/probe/safety-page", http.MethodPost, req1, nil)
			if derr != nil || st != http.StatusOK {
				t.Fatalf("创建后续快照失败: st=%d err=%v body=%s", st, derr, string(b))
			}
		}

		// 3. 用已淘汰的 SnapshotID 续拉，必须 409 拒绝
		reqOld, _ := json.Marshal(map[string]any{
			"snapshot_id": p1.SnapshotID,
			"cursor":      p1.NextCursor,
			"limit":       5,
		})
		stOld, bOld, _, err := mgr.InvokeAction(ctx, "SafetyProbe", "/probe/safety-page", http.MethodPost, reqOld, nil)
		if err != nil || stOld != http.StatusConflict || !strings.Contains(string(bOld), "快照已过期或不存在") {
			t.Fatalf("期望已淘汰快照续拉被 409 拒绝，实际: st=%d err=%v body=%s", stOld, err, string(bOld))
		}

		// 4. 后端数据库查询报错时，/probe/safety-all 必须 fail-closed 保持保护
		safety.Set(nil, errors.New("模拟数据库查询超时"))
		stErr, bErr, _, err := mgr.InvokeAction(ctx, "SafetyProbe", "/probe/safety-all", http.MethodGet, nil, nil)
		if err != nil || stErr != http.StatusServiceUnavailable || !strings.Contains(string(bErr), `"protected":true`) {
			t.Fatalf("期望查询失败时 fail-closed 保持保种保护: st=%d err=%v body=%s", stErr, err, string(bErr))
		}
	})
}
