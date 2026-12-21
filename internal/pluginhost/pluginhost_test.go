package pluginhost_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/pluginhost"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

// ---------------- 测试用内存 Mock 宿主能力 ----------------

type mockLogRecord struct {
	Scope  string
	Level  string
	Msg    string
	Fields map[string]any
}

type mockLogSink struct {
	mu      sync.Mutex
	records []mockLogRecord
}

func (s *mockLogSink) WritePluginLog(scope, level, msg string, fields map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records = append(s.records, mockLogRecord{Scope: scope, Level: level, Msg: msg, Fields: fields})
}

func (s *mockLogSink) Snapshot() []mockLogRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]mockLogRecord, len(s.records))
	copy(out, s.records)
	return out
}

type mockDownloader struct {
	mu        sync.Mutex
	snapshots []pluginsdk.DownloaderSnapshot
	deleted   []pluginsdk.DeleteTorrentRequest
}

func (d *mockDownloader) ListDownloaders(_ context.Context) ([]pluginsdk.DownloaderSnapshot, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.snapshots, nil
}

func (d *mockDownloader) DeleteTorrent(_ context.Context, req pluginsdk.DeleteTorrentRequest) (bool, string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deleted = append(d.deleted, req)
	return true, "deleted", nil
}

type mockTransferSafety struct {
	items []domain.TransferSafetyItem
}

func (t *mockTransferSafety) ListSafeTransferredItems(_ context.Context) ([]domain.TransferSafetyItem, error) {
	return t.items, nil
}

type mockEmbyGateway struct {
	mu      sync.Mutex
	servers []pluginsdk.EmbyServerInfo
	created []pluginsdk.CreateEmbyUserRequest
	updated []pluginsdk.UpdateEmbyUserRequest
	deleted []pluginsdk.DeleteEmbyUserRequest
}

func (e *mockEmbyGateway) ListEmbyServers(_ context.Context) ([]pluginsdk.EmbyServerInfo, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.servers, nil
}

func (e *mockEmbyGateway) GetEmbyUser(_ context.Context, server, userID string) (string, *pluginsdk.EmbyUserSummary, []pluginsdk.EmbyFolder, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, srv := range e.servers {
		if server != "" && srv.Name != server {
			continue
		}
		for _, u := range srv.Users {
			if u.ID == userID {
				cp := u
				return srv.Name, &cp, srv.Folders, nil
			}
		}
	}
	return "", nil, nil, os.ErrNotExist
}

func (e *mockEmbyGateway) CreateEmbyUser(_ context.Context, req pluginsdk.CreateEmbyUserRequest) (*pluginsdk.CreateEmbyUserResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.created = append(e.created, req)
	srvName := req.Server
	if srvName == "" && len(e.servers) > 0 {
		srvName = e.servers[0].Name
	}
	u := pluginsdk.EmbyUserSummary{
		ID:          "emby-new-" + req.Name,
		Name:        req.Name,
		HasPassword: req.Password != "",
	}
	for i := range e.servers {
		if e.servers[i].Name == srvName {
			e.servers[i].Users = append(e.servers[i].Users, u)
		}
	}
	return &pluginsdk.CreateEmbyUserResponse{Success: true, Server: srvName, User: &u}, nil
}

func (e *mockEmbyGateway) UpdateEmbyUser(_ context.Context, req pluginsdk.UpdateEmbyUserRequest) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.updated = append(e.updated, req)
	if req.NewName != "" {
		for si := range e.servers {
			for ui := range e.servers[si].Users {
				if e.servers[si].Users[ui].ID == req.UserID {
					e.servers[si].Users[ui].Name = req.NewName
				}
			}
		}
	}
	return nil
}

func (e *mockEmbyGateway) DeleteEmbyUser(_ context.Context, server, userID string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.deleted = append(e.deleted, pluginsdk.DeleteEmbyUserRequest{Server: server, UserID: userID})
	return nil
}

type mockLocalUsers struct {
	mu      sync.Mutex
	users   []pluginsdk.MPUserSummary
	renamed [][2]string
	deleted []string
}

func (u *mockLocalUsers) ListMPUsers(_ context.Context) ([]pluginsdk.MPUserSummary, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.users, nil
}

func (u *mockLocalUsers) SetMPUserStatus(_ context.Context, username string, isActive bool) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	for i := range u.users {
		if u.users[i].Name == username {
			u.users[i].IsActive = isActive
			return nil
		}
	}
	u.users = append(u.users, pluginsdk.MPUserSummary{ID: int64(len(u.users) + 10), Name: username, IsActive: isActive})
	return nil
}

func (u *mockLocalUsers) RenameMPUserCascade(_ context.Context, oldName, newName string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.renamed = append(u.renamed, [2]string{oldName, newName})
	for i := range u.users {
		if u.users[i].Name == oldName {
			u.users[i].Name = newName
		}
	}
	return nil
}

func (u *mockLocalUsers) DeleteMPUser(_ context.Context, username string) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.deleted = append(u.deleted, username)
	return nil
}

type mockSubscribes struct {
	mu      sync.Mutex
	items   []pluginsdk.SubscribeItem
	added   []pluginsdk.AddSubscribeRequest
	history []pluginsdk.AddSubscribeRequest
}

func (s *mockSubscribes) ListSubscribes(_ context.Context, username string) ([]pluginsdk.SubscribeItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if username == "" {
		return s.items, nil
	}
	var out []pluginsdk.SubscribeItem
	for _, it := range s.items {
		if it.Username == username {
			out = append(out, it)
		}
	}
	return out, nil
}

func (s *mockSubscribes) UserHasSubscribe(_ context.Context, _ pluginsdk.SubscribeExistsRequest) (bool, error) {
	return false, nil
}

func (s *mockSubscribes) AddSubscribe(_ context.Context, req pluginsdk.AddSubscribeRequest) (*pluginsdk.AddSubscribeResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.added = append(s.added, req)
	sid := int64(100 + len(s.added))
	s.items = append(s.items, pluginsdk.SubscribeItem{ID: sid, Name: req.Title, Type: req.Type, Username: req.Username})
	return &pluginsdk.AddSubscribeResponse{Success: true, SubscribeID: sid}, nil
}

func (s *mockSubscribes) AddSubscribeHistory(_ context.Context, req pluginsdk.AddSubscribeRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.history = append(s.history, req)
	return nil
}

func (s *mockSubscribes) DeleteUserSubscribes(_ context.Context, username string) (*pluginsdk.DeleteUserSubscribesResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []int64
	var kept []pluginsdk.SubscribeItem
	for _, it := range s.items {
		if it.Username == username {
			ids = append(ids, it.ID)
		} else {
			kept = append(kept, it)
		}
	}
	s.items = kept
	return &pluginsdk.DeleteUserSubscribesResponse{DeletedCount: len(ids), DeletedIDs: ids}, nil
}

type mockNotify struct {
	mu        sync.Mutex
	sent      []pluginsdk.NotifyMessageRequest
	edited    []pluginsdk.NotifyMessageRequest
	approvers map[string]bool
}

func (n *mockNotify) SendMessage(_ context.Context, req pluginsdk.NotifyMessageRequest) (*pluginsdk.NotifySendResponse, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sent = append(n.sent, req)
	return &pluginsdk.NotifySendResponse{
		Success:   true,
		Source:    "Telegram",
		ChatID:    "999001",
		MessageID: "msg-42",
	}, nil
}

func (n *mockNotify) EditMessage(_ context.Context, req pluginsdk.NotifyMessageRequest) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.edited = append(n.edited, req)
	return nil
}

func (n *mockNotify) CheckTGApprover(_ context.Context, req pluginsdk.CheckTGApproverRequest) (bool, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.approvers[req.UserID] || n.approvers[req.Username], nil
}

type mockEventPub struct {
	mu     sync.Mutex
	events []domain.EventType
}

func (e *mockEventPub) Publish(_ context.Context, eventType domain.EventType, _ any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.events = append(e.events, eventType)
}

func (e *mockEventPub) DispatchChain(_ context.Context, eventType domain.EventType, payload any) (*domain.ChainEvent, error) {
	return &domain.ChainEvent{Event: domain.Event{Type: eventType, Payload: payload}}, nil
}

func buildPluginBinary(t *testing.T, repoRoot, pkgRel, outPath string) {
	t.Helper()
	cmd := exec.Command("go", "build", "-o", outPath, pkgRel)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("编译插件 %s 失败: %v\n%s", pkgRel, err, string(out))
	}
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("读取文件失败 (%s): %v", src, err)
	}
	if err := os.WriteFile(dst, raw, 0o644); err != nil {
		t.Fatalf("写入文件失败 (%s): %v", dst, err)
	}
}

// ---------------- 端到端集成测试 1：独立真实子进程全链路（能力桥 / 拦截器 / 事件 / ESM 资产 / 日志管道） ----------------

func TestRealSubprocessHostBridgeActionsEventsAndUIAssetsE2E(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("定位仓库根目录失败: %v", err)
	}

	pluginsDir := t.TempDir()
	srcDir := filepath.Join(t.TempDir(), "bridgeprobe")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	probeSrc := `package main

import (
	"context"
	"log"
	"os"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type probePlugin struct {
	host *pluginsdk.HostClient
}

func (p *probePlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion: 1,
		Runtime:    "binary",
		ID:         "BridgeProbe",
		Name:       "BridgeProbe",
		Version:    "1.0.0",
		Binary:     "bridgeprobe",
		Permissions: []string{
			pluginsdk.PermKVRead,
			pluginsdk.PermKVWrite,
			pluginsdk.PermDownloaderRead,
			pluginsdk.PermDownloaderWrite,
			pluginsdk.PermTransferRead,
			pluginsdk.PermUserWrite,
			pluginsdk.PermSubscribeWrite,
			pluginsdk.PermNotifySend,
			pluginsdk.PermEventEmit,
			pluginsdk.PermUIESM,
		},
		Hooks: []string{
			pluginsdk.HookAuthIntercept,
			pluginsdk.HookSubscribeIntercept,
			pluginsdk.HookMessageAction,
		},
	}
}

func (p *probePlugin) Init(_ context.Context, host *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	p.host = host
	pluginsdk.LogInfo("bridgeprobe initialized")
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}

func (p *probePlugin) Stop(_ context.Context) error { return nil }

func (p *probePlugin) UISchema(_ context.Context) (*pluginsdk.UISchema, error) {
	return &pluginsdk.UISchema{
		SchemaVersion: "1",
		PluginID:      "BridgeProbe",
		Title:         "BridgeProbe",
	}, nil
}

func (p *probePlugin) HandleAction(ctx context.Context, req *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	switch req.Action {
	case "/probe/bridge":
		snaps, err := p.host.ListDownloaders(ctx)
		if err != nil {
			return pluginsdk.Fail(err.Error())
		}
		safety, err := p.host.ListTransferSafetyItems(ctx)
		if err != nil {
			return pluginsdk.Fail(err.Error())
		}
		if len(snaps) > 0 && len(safety) > 0 && safety[0].Status {
			if _, _, err := p.host.DeleteTorrent(ctx, pluginsdk.DeleteTorrentRequest{
				Downloader:  snaps[0].Name,
				Hash:        "hash_safe_u115",
				DeleteFiles: true,
			}); err != nil {
				return pluginsdk.Fail(err.Error())
			}
		}
		if _, err := p.host.SendMessage(ctx, pluginsdk.NotifyMessageRequest{
			Title:   "BridgeProbe",
			Text:    "cleaned hash_safe_u115",
			Image:   "https://img.example.com/probe.jpg",
			Buttons: [][]pluginsdk.NotifyButton{{{Text: "OK", CallbackData: "ok"}}},
		}); err != nil {
			return pluginsdk.Fail(err.Error())
		}
		if err := p.host.KVSet(ctx, "last_hash", "hash_safe_u115"); err != nil {
			return pluginsdk.Fail(err.Error())
		}
		if err := p.host.EmitEvent(ctx, "subscribe.deleted", map[string]any{"source": "BridgeProbe"}); err != nil {
			return pluginsdk.Fail(err.Error())
		}
		pluginsdk.LogInfo("bridge probe action executed")
		return pluginsdk.OK(map[string]any{
			"downloaders": len(snaps),
			"safe_count":  len(safety),
		})
	case "/probe/kv":
		var val string
		if _, err := p.host.KVGet(ctx, "last_hash", &val); err != nil {
			return pluginsdk.Fail(err.Error())
		}
		return pluginsdk.OK(map[string]any{"last_hash": val})
	case "/probe/rename-user":
		var in struct {
			Old string ` + "`json:\"old\"`" + `
			New string ` + "`json:\"new\"`" + `
		}
		_ = req.DecodeJSON(&in)
		if err := p.host.RenameMPUserCascade(ctx, in.Old, in.New); err != nil {
			return pluginsdk.Fail(err.Error())
		}
		return pluginsdk.OK(map[string]any{"renamed": in.New})
	default:
		return pluginsdk.Fail("not found")
	}
}

func (p *probePlugin) OnEvent(ctx context.Context, ev pluginsdk.PluginEvent) error {
	if ev.Type == pluginsdk.HookMessageAction {
		uid, _ := ev.Payload["userid"].(string)
		ok, err := p.host.CheckTGApprover(ctx, pluginsdk.CheckTGApproverRequest{UserID: uid})
		if err != nil || !ok {
			return err
		}
		if _, err := p.host.AddSubscribe(ctx, pluginsdk.AddSubscribeRequest{
			Title:         "示例电影",
			Type:          "电影",
			Username:      "bob",
			SkipIntercept: true,
		}); err != nil {
			return err
		}
		msgID, _ := ev.Payload["original_message_id"].(string)
		chatID, _ := ev.Payload["original_chat_id"].(string)
		return p.host.EditMessage(ctx, pluginsdk.NotifyMessageRequest{
			Channel:   "Telegram",
			ChatID:    chatID,
			MessageID: msgID,
			Text:      "APPROVED",
		})
	}
	return nil
}

func (p *probePlugin) OnAuthIntercept(_ context.Context, req pluginsdk.AuthInterceptRequest) (pluginsdk.HookResponse, error) {
	if req.Username == "bob" {
		return pluginsdk.HookResponse{Allow: false, Reason: "用户命中黑名单"}, nil
	}
	return pluginsdk.HookResponse{Allow: true}, nil
}

func (p *probePlugin) OnSubscribeIntercept(_ context.Context, req pluginsdk.SubscribeInterceptRequest) (pluginsdk.HookResponse, error) {
	if req.Username == "bob" {
		return pluginsdk.HookResponse{
			Allow:           false,
			Reason:          "转入审批",
			ModifiedPayload: map[string]any{"pending_approval": true, "request_id": "req-1"},
		}, nil
	}
	return pluginsdk.HookResponse{Allow: true}, nil
}

func main() {
	if err := pluginsdk.Serve(&probePlugin{}); err != nil {
		log.Println(err)
		os.Exit(1)
	}
}
`
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(probeSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	probeDir := filepath.Join(pluginsDir, "bridgeprobe")
	if err := os.MkdirAll(filepath.Join(probeDir, "ui", "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `id: BridgeProbe
name: BridgeProbe
version: 1.0.0
api_version: 1
runtime: binary
binary: bridgeprobe
storage_namespace: BridgeProbe
permissions:
  - kv:read
  - kv:write
  - downloader:read
  - downloader:write
  - transfer:read
  - user:write
  - subscribe:write
  - notify:send
  - event:emit
  - ui:esm
hooks:
  - auth.intercept
  - subscribe.intercept
  - message.action
ui:
  mode: esm
  entry: ui/dist/index.mjs
`
	if err := os.WriteFile(filepath.Join(probeDir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(probeDir, "ui", "dist", "index.mjs"), []byte(`export default function(){return "BridgeProbeUI";}`), 0o644); err != nil {
		t.Fatal(err)
	}
	buildPluginBinary(t, repoRoot, filepath.Join(srcDir, "main.go"), filepath.Join(probeDir, "bridgeprobe"))

	freeSpace := float64(120 * 1024 * 1024 * 1024)
	dl := &mockDownloader{
		snapshots: []pluginsdk.DownloaderSnapshot{{
			Name:      "qB-Main",
			Type:      "qbittorrent",
			FreeSpace: &freeSpace,
			Torrents:  []map[string]any{{"hash": "hash_safe_u115", "name": "Sample.2024.1080p"}},
		}},
	}
	safety := &mockTransferSafety{
		items: []domain.TransferSafetyItem{{
			TransferID:   1,
			DownloadHash: "hash_safe_u115",
			SrcPath:      "/downloads/movies/Sample.mkv",
			DestPath:     "/media/movies/Sample.mkv",
			DestStorage:  "local",
			Status:       true,
		}},
	}
	localUsers := &mockLocalUsers{
		users: []pluginsdk.MPUserSummary{
			{ID: 1, Name: "admin", IsActive: true, IsSuperuser: true},
			{ID: 2, Name: "bob", IsActive: true, IsSuperuser: false},
		},
	}
	subs := &mockSubscribes{}
	notify := &mockNotify{approvers: map[string]bool{"10001": true}}
	evPub := &mockEventPub{}
	logSink := &mockLogSink{}

	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:     pluginsDir,
		Superuser:      "admin",
		HookTimeout:    800 * time.Millisecond,
		HealthInterval: 1 * time.Second,
	}, pluginhost.Capabilities{
		Downloader:     dl,
		TransferSafety: pluginhost.DomainTransferSafetyAdapter{Checker: safety},
		LocalUsers:     localUsers,
		Subscribes:     subs,
		Notify:         notify,
		Events:         evPub,
		LogSink:        logSink,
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

	// 1. 插件状态、大驼峰 ID 与命名空间一致，并为社区测试插件授予声明的权限
	list := mgr.ListPlugins(ctx)
	if len(list) != 1 || list[0].ID != "BridgeProbe" || list[0].State != pluginhost.StateRunning || list[0].StorageNamespace != "BridgeProbe" {
		t.Fatalf("插件注册状态异常: %+v", list)
	}
	if _, err := mgr.UpdatePluginGrants(ctx, "BridgeProbe", []string{
		pluginsdk.PermKVRead,
		pluginsdk.PermKVWrite,
		pluginsdk.PermDownloaderRead,
		pluginsdk.PermDownloaderWrite,
		pluginsdk.PermTransferRead,
		pluginsdk.PermUserWrite,
		pluginsdk.PermSubscribeWrite,
		pluginsdk.PermNotifySend,
		pluginsdk.PermEventEmit,
		pluginsdk.PermUIESM,
	}, "admin"); err != nil {
		t.Fatalf("授予测试插件权限失败: %v", err)
	}

	// 2. Action 经 UDS 能力桥读写 Downloader / TransferSafety / Notify / KV / Event
	status, body, _, err := mgr.InvokeAction(ctx, "BridgeProbe", "/probe/bridge", http.MethodPost, nil, nil)
	if err != nil || status != http.StatusOK || !strings.Contains(string(body), `"safe_count":1`) {
		t.Fatalf("能力桥 Action 执行失败: status=%d err=%v body=%s", status, err, string(body))
	}
	if len(dl.deleted) != 1 || dl.deleted[0].Hash != "hash_safe_u115" {
		t.Fatalf("下载器删种未通过能力桥生效: %+v", dl.deleted)
	}
	if len(notify.sent) != 1 || notify.sent[0].Title != "BridgeProbe" {
		t.Fatalf("通知发送未通过能力桥生效: %+v", notify.sent)
	}
	_, kvBody, _, err := mgr.InvokeAction(ctx, "BridgeProbe", "/probe/kv", http.MethodGet, nil, nil)
	if err != nil || !strings.Contains(string(kvBody), "hash_safe_u115") {
		t.Fatalf("KV 读写校验失败: err=%v body=%s", err, string(kvBody))
	}
	if len(evPub.events) != 1 || evPub.events[0] != domain.EventSubscribeDeleted {
		t.Fatalf("事件广播未通过能力桥生效: %+v", evPub.events)
	}

	// 3. UI Schema 与 ESM 静态资产托管 + 路径穿越 403 防护
	schema, err := mgr.GetPluginUISchema(ctx, "BridgeProbe")
	if err != nil || schema["plugin_id"] != "BridgeProbe" {
		t.Fatalf("UI Schema 拉取失败: %v %+v", err, schema)
	}
	recOK := httptest.NewRecorder()
	mgr.ServeAsset(recOK, httptest.NewRequest(http.MethodGet, "/api/v1/plugin/assets/BridgeProbe/ui/dist/index.mjs", nil), "BridgeProbe", "ui/dist/index.mjs")
	if recOK.Code != http.StatusOK || !strings.Contains(recOK.Header().Get("Content-Type"), "javascript") {
		t.Fatalf("ESM 资产响应异常: code=%d ct=%s", recOK.Code, recOK.Header().Get("Content-Type"))
	}
	recBad := httptest.NewRecorder()
	mgr.ServeAsset(recBad, httptest.NewRequest(http.MethodGet, "/", nil), "BridgeProbe", "../manifest.yaml")
	if recBad.Code != http.StatusForbidden {
		t.Fatalf("路径穿越必须返回 403，实际 %d", recBad.Code)
	}

	// 4. AuthIntercept（超管免检 / 黑名单拦截）与 SubscribeIntercept
	if !mgr.InvokeAuthIntercept(ctx, "admin", true, "127.0.0.1", nil).Allow {
		t.Fatalf("本地超管必须无条件跳过 AuthIntercept")
	}
	if dec := mgr.InvokeAuthIntercept(ctx, "bob", false, "127.0.0.1", nil); dec.Allow || !strings.Contains(dec.Reason, "黑名单") {
		t.Fatalf("期望 bob 被黑名单拦截，实际: %+v", dec)
	}
	subDec := mgr.InvokeSubscribeIntercept(ctx, "bob", false, map[string]any{"title": "示例电影"})
	if subDec.Allow || subDec.ModifiedPayload["pending_approval"] != true {
		t.Fatalf("普通用户订阅拦截失败: %+v", subDec)
	}

	// 5. MessageAction：非授权用户拒绝 + 授权审批人放行并编辑卡片 + 改名级联
	mgr.DispatchEvent(ctx, pluginsdk.PluginEvent{
		Type:    pluginsdk.HookMessageAction,
		Payload: map[string]any{"plugin_id": "BridgeProbe", "userid": "99999", "original_chat_id": "c1", "original_message_id": "m1"},
	})
	if len(subs.added) != 0 {
		t.Fatalf("非授权用户不得触发订阅新增")
	}
	mgr.DispatchEvent(ctx, pluginsdk.PluginEvent{
		Type:    pluginsdk.HookMessageAction,
		Payload: map[string]any{"plugin_id": "BridgeProbe", "userid": "10001", "original_chat_id": "c1", "original_message_id": "m1"},
	})
	if len(subs.added) != 1 || !subs.added[0].SkipIntercept || len(notify.edited) != 1 || notify.edited[0].Text != "APPROVED" {
		t.Fatalf("授权审批回传未完成订阅与消息编辑: subs=%+v edited=%+v", subs.added, notify.edited)
	}
	_, _, _, err = mgr.InvokeAction(ctx, "BridgeProbe", "/probe/rename-user", http.MethodPost, []byte(`{"old":"bob","new":"bobby"}`), nil)
	if err != nil || len(localUsers.renamed) != 1 || localUsers.renamed[0] != [2]string{"bob", "bobby"} {
		t.Fatalf("用户改名级联桥接失败: err=%v renamed=%+v", err, localUsers.renamed)
	}

	// 6. 子进程日志汇入 plugin:<id> 独立板块
	time.Sleep(50 * time.Millisecond)
	hasLog := false
	for _, r := range logSink.Snapshot() {
		if r.Scope == "plugin:BridgeProbe" {
			hasLog = true
			break
		}
	}
	if !hasLog {
		t.Fatalf("插件 stdout/stderr 未汇入 plugin:BridgeProbe 日志板块")
	}
}

// ---------------- 端到端集成测试 3：800ms Hook 硬超时熔断 + 连崩 3 次熔断标红 + 越权 403 ----------------

func TestWatchdogCircuitBreakerHookTimeoutAndPermissionGuard(t *testing.T) {
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	pluginsDir := t.TempDir()

	// 临时在 repo 外（/tmp）无法导 internal，正好验证外部插件仅依赖 pkg/pluginsdk；
	// 在仓库 temp 目录下编译一个测试辅助插件二进制（结束后清理，不留仓库垃圾）。
	helperSrc := `package main

import (
	"context"
	"os"
	"time"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type testBehaviorPlugin struct {
	host *pluginsdk.HostClient
}

func (p *testBehaviorPlugin) Manifest() pluginsdk.Manifest {
	return pluginsdk.Manifest{
		APIVersion:  1,
		Runtime:     "binary",
		ID:          "FaultyPlugin",
		Name:        "故障与超时测试插件",
		Version:     "1.0.0",
		Binary:      "faulty",
		Permissions: []string{pluginsdk.PermKVRead}, // 故意不声明 downloader:write
		Hooks:       []string{pluginsdk.HookAuthIntercept},
	}
}

func (p *testBehaviorPlugin) Init(_ context.Context, host *pluginsdk.HostClient, _ pluginsdk.InitRequest) (*pluginsdk.InitResponse, error) {
	p.host = host
	pluginsdk.LogInfo("测试日志脱敏检查 token=supersecret123 Bearer abcdefgh12345")
	return &pluginsdk.InitResponse{OK: true, Enabled: true}, nil
}

func (p *testBehaviorPlugin) OnAuthIntercept(ctx context.Context, req pluginsdk.AuthInterceptRequest) (pluginsdk.HookResponse, error) {
	if req.Username == "slow_user" {
		select {
		case <-time.After(3 * time.Second):
		case <-ctx.Done():
		}
		return pluginsdk.HookResponse{Allow: false, Reason: "too slow"}, nil
	}
	return pluginsdk.HookResponse{Allow: true}, nil
}

func (p *testBehaviorPlugin) HandleAction(ctx context.Context, req *pluginsdk.ActionRequest) *pluginsdk.ActionResponse {
	switch req.Action {
	case "/crash":
		go func() {
			time.Sleep(20 * time.Millisecond)
			os.Exit(2)
		}()
		return pluginsdk.OK(map[string]any{"crashing": true})
	case "/try-unauthorized-delete":
		_, _, err := p.host.DeleteTorrent(ctx, pluginsdk.DeleteTorrentRequest{Downloader: "qB", Hash: "abc"})
		if err != nil {
			return pluginsdk.Fail(err.Error())
		}
		return pluginsdk.OK(nil)
	}
	return nil
}

func (p *testBehaviorPlugin) Stop(_ context.Context) error { return nil }

func main() {
	_ = pluginsdk.Serve(&testBehaviorPlugin{})
}
`
	buildDir := t.TempDir()
	helperFile := filepath.Join(buildDir, "main.go")
	if err := os.WriteFile(helperFile, []byte(helperSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	plugDir := filepath.Join(pluginsDir, "faulty")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `api_version: 1
runtime: binary
id: FaultyPlugin
name: 故障与超时测试插件
version: 1.0.0
binary: faulty
permissions:
  - kv:read
hooks:
  - auth.intercept
`
	if err := os.WriteFile(filepath.Join(plugDir, "manifest.yaml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}

	buildCmd := exec.Command("go", "build", "-o", filepath.Join(plugDir, "faulty"), helperFile)
	buildCmd.Dir = repoRoot
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("编译测试插件失败: %v\n%s", err, string(out))
	}

	logSink := &mockLogSink{}
	mgr, err := pluginhost.NewManager(pluginhost.Config{
		PluginsDir:            pluginsDir,
		HookTimeout:           800 * time.Millisecond,
		HealthInterval:        200 * time.Millisecond,
		RestartBaseBackoff:    50 * time.Millisecond,
		RestartMaxBackoff:     100 * time.Millisecond,
		MaxConsecutiveCrashes: 3,
		CrashResetWindow:      30 * time.Second,
	}, pluginhost.Capabilities{
		Downloader: &mockDownloader{},
		LogSink:    logSink,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = mgr.Shutdown(shutCtx)
	}()

	ctx := context.Background()
	if err := mgr.StartAll(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. 越权调用（未声明 downloader:write）必须被宿主 403 拦截
	_, unauthBody, _, err := mgr.InvokeAction(ctx, "FaultyPlugin", "/try-unauthorized-delete", http.MethodPost, nil, nil)
	if err != nil {
		t.Fatalf("调用动作失败: %v", err)
	}
	if !strings.Contains(string(unauthBody), "未声明所需权限") {
		t.Fatalf("期望宿主拦截未声明权限调用，实际: %s", string(unauthBody))
	}

	// 2. 800ms Hook 硬超时熔断自动放行
	t0 := time.Now()
	dec := mgr.InvokeAuthIntercept(ctx, "slow_user", false, "127.0.0.1", map[string]any{"channel": "Emby"})
	elapsed := time.Since(t0)
	if !dec.Allow || !dec.TimedOut {
		t.Fatalf("800ms 超时必须自动熔断放行且标记 TimedOut=true，实际: %+v", dec)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("Hook 硬超时保护过慢: %v", elapsed)
	}

	// 3. 验证日志脱敏（不含原始 token / Bearer 明文）
	time.Sleep(50 * time.Millisecond)
	for _, r := range logSink.Snapshot() {
		if strings.Contains(r.Msg, "supersecret123") || strings.Contains(r.Msg, "abcdefgh12345") {
			t.Fatalf("日志管道未执行深度脱敏: %s", r.Msg)
		}
	}

	// 4. 连崩 3 次触发 Watchdog 指数退避后熔断标红 (circuit_open)
	for i := 0; i < 3; i++ {
		// 等待插件处于 running 后再触发崩溃
		for wait := 0; wait < 40; wait++ {
			st, _, _, err := mgr.InvokeAction(ctx, "FaultyPlugin", "/crash", http.MethodPost, nil, nil)
			if err == nil && st == http.StatusOK {
				break
			}
			time.Sleep(40 * time.Millisecond)
		}
		time.Sleep(150 * time.Millisecond)
	}

	// 等待状态进入 circuit_open
	circuitOpened := false
	for wait := 0; wait < 40; wait++ {
		for _, p := range mgr.ListPlugins(ctx) {
			if p.ID == "FaultyPlugin" && p.State == pluginhost.StateCircuitOpen {
				circuitOpened = true
				break
			}
		}
		if circuitOpened {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !circuitOpened {
		t.Fatalf("连续崩溃 3 次后未进入 circuit_open 熔断状态: %+v", mgr.ListPluginDetails())
	}

	// 手动 ReloadPlugin / StartPlugin 复位熔断恢复运行
	if err := mgr.ReloadPlugin(ctx, "FaultyPlugin"); err != nil {
		t.Fatalf("熔断后手动热重载失败: %v", err)
	}
	for _, p := range mgr.ListPlugins(ctx) {
		if p.ID == "FaultyPlugin" && p.State != pluginhost.StateRunning {
			t.Fatalf("热重载后应恢复 running，实际 %s", p.State)
		}
	}
}
