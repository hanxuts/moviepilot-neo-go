package pluginsdk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

type remapTestBasePlugin struct {
	manifest Manifest
}

func (p *remapTestBasePlugin) Manifest() Manifest { return p.manifest }
func (p *remapTestBasePlugin) Init(_ context.Context, _ *HostClient, _ InitRequest) (*InitResponse, error) {
	return &InitResponse{OK: true, Enabled: true}, nil
}
func (p *remapTestBasePlugin) HandleAction(_ context.Context, _ *ActionRequest) *ActionResponse {
	return OK(nil)
}
func (p *remapTestBasePlugin) Stop(_ context.Context) error { return nil }

type stubEpisodeRemapPlugin struct {
	remapTestBasePlugin
	fn func(ctx context.Context, req EpisodeRemapRequest) (EpisodeRemapResponse, error)
}

func (p *stubEpisodeRemapPlugin) OnEpisodeRemap(ctx context.Context, req EpisodeRemapRequest) (EpisodeRemapResponse, error) {
	return p.fn(ctx, req)
}

func TestEpisodeRemapSDK(t *testing.T) {
	if !IsKnownHook(HookEpisodeRemap) {
		t.Fatalf("HookEpisodeRemap %q 必须已注册在 knownHooks 白名单中", HookEpisodeRemap)
	}

	rawManifest := []byte(`
api_version: 1
runtime: binary
id: AnimeRemapTest
name: Anime Remap Test
version: 1.0.0
binary: bin/remap
hooks:
  - episode.remap
`)
	m, err := ParseManifest(rawManifest)
	if err != nil {
		t.Fatalf("解析声明 episode.remap 的 manifest 失败: %v", err)
	}
	if len(m.Hooks) != 1 || m.Hooks[0] != HookEpisodeRemap {
		t.Fatalf("解析出的 hooks=%v，期望 [%s]", m.Hooks, HookEpisodeRemap)
	}

	// 启动带 EpisodeRemapPlugin 实现的插件 UDS 服务端
	tmpDir := t.TempDir()
	sock := filepath.Join(tmpDir, "remap.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var returnErr bool
	plug := &stubEpisodeRemapPlugin{
		remapTestBasePlugin: remapTestBasePlugin{manifest: *m},
		fn: func(_ context.Context, req EpisodeRemapRequest) (EpisodeRemapResponse, error) {
			if returnErr {
				return EpisodeRemapResponse{}, errors.New("mock remap failure")
			}
			s2 := 2
			e1 := 1
			return EpisodeRemapResponse{
				Results: []EpisodeRemapResult{{
					Index:        req.Items[0].Index,
					Updated:      true,
					Source:       "AnimeRemapTest",
					BeginSeason:  &s2,
					BeginEpisode: &e1,
					EpisodeList:  []int{1},
				}},
			}, nil
		},
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- ServeWithOptions(ctx, ServeOptions{
			PluginID:     m.ID,
			PluginSocket: sock,
			HostToken:    "remap-tok",
		}, plug)
	}()

	cli := &http.Client{
		Transport: &http.Transport{
			DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(c, "unix", sock)
			},
		},
	}
	// 等待 UDS 就绪
	ready := false
	for i := 0; i < 50; i++ {
		req, _ := http.NewRequest(http.MethodGet, "http://plugin/_internal/health", nil)
		req.Header.Set(HeaderPluginToken, "remap-tok")
		if resp, rerr := cli.Do(req); rerr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("插件 UDS 服务未在预期时间内就绪")
	}

	s1, e13 := 1, 13
	payload, _ := json.Marshal(EpisodeRemapRequest{
		Scene: "search",
		Items: []EpisodeRemapItem{{
			Index:        0,
			Title:        "StarlightChronicle S01E13 1080p",
			TMDBID:       90001,
			BeginSeason:  &s1,
			BeginEpisode: &e13,
		}},
	})

	// 1. 缺少令牌应 401
	unauthReq, _ := http.NewRequest(http.MethodPost, "http://plugin/_internal/hook/episode-remap", bytes.NewReader(payload))
	unauthResp, err := cli.Do(unauthReq)
	if err != nil {
		t.Fatalf("未鉴权请求失败: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("缺少令牌期望 401，实际 %d", unauthResp.StatusCode)
	}

	// 2. 合法批量调用应返回 S02E01 修正结果
	req, _ := http.NewRequest(http.MethodPost, "http://plugin/_internal/hook/episode-remap", bytes.NewReader(payload))
	req.Header.Set(HeaderPluginToken, "remap-tok")
	req.Header.Set("Content-Type", "application/json")
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatalf("调用 /_internal/hook/episode-remap 失败: %v", err)
	}
	var out EpisodeRemapResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		_ = resp.Body.Close()
		t.Fatalf("解码响应失败: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(out.Results) != 1 || !out.Results[0].Updated {
		t.Fatalf("期望返回 1 条 Updated 修正，实际 status=%d out=%+v", resp.StatusCode, out)
	}
	if out.Results[0].BeginSeason == nil || *out.Results[0].BeginSeason != 2 || out.Results[0].BeginEpisode == nil || *out.Results[0].BeginEpisode != 1 {
		t.Fatalf("期望 S02E01，实际 %+v", out.Results[0])
	}

	// 3. 插件返回错误时应优雅返回空 EpisodeRemapResponse{} (HTTP 200)
	returnErr = true
	req2, _ := http.NewRequest(http.MethodPost, "http://plugin/_internal/hook/episode-remap", bytes.NewReader(payload))
	req2.Header.Set(HeaderPluginToken, "remap-tok")
	req2.Header.Set("Content-Type", "application/json")
	resp2, err := cli.Do(req2)
	if err != nil {
		t.Fatalf("异常降级请求失败: %v", err)
	}
	var out2 EpisodeRemapResponse
	if err := json.NewDecoder(resp2.Body).Decode(&out2); err != nil {
		_ = resp2.Body.Close()
		t.Fatalf("解码降级响应失败: %v", err)
	}
	_ = resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK || len(out2.Results) != 0 {
		t.Fatalf("插件报错时应优雅返回 HTTP 200 空结果，实际 status=%d out=%+v", resp2.StatusCode, out2)
	}

	cancel()
	select {
	case <-errCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("插件服务未及时退出")
	}
}

func TestEpisodeRemapFallback(t *testing.T) {
	tmpDir := t.TempDir()
	sock := filepath.Join(tmpDir, "plain.sock")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	plug := &remapTestBasePlugin{
		manifest: Manifest{
			APIVersion: 1,
			Runtime:    RuntimeBinary,
			ID:         "PlainPlug",
			Name:       "Plain",
			Version:    "1.0.0",
			Binary:     "bin/plain",
		},
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- ServeWithOptions(ctx, ServeOptions{
			PluginID:     "PlainPlug",
			PluginSocket: sock,
			HostToken:    "tok",
		}, plug)
	}()

	cli := &http.Client{
		Transport: &http.Transport{
			DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(c, "unix", sock)
			},
		},
	}
	for i := 0; i < 50; i++ {
		req, _ := http.NewRequest(http.MethodGet, "http://plugin/_internal/health", nil)
		req.Header.Set(HeaderPluginToken, "tok")
		if resp, rerr := cli.Do(req); rerr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}

	payload, _ := json.Marshal(EpisodeRemapRequest{
		Scene: "transfer",
		Items: []EpisodeRemapItem{{Index: 0, Title: "StarlightChronicle.S01E13.mkv"}},
	})
	req, _ := http.NewRequest(http.MethodPost, "http://plugin/_internal/hook/episode-remap", bytes.NewReader(payload))
	req.Header.Set(HeaderPluginToken, "tok")
	resp, err := cli.Do(req)
	if err != nil {
		t.Fatalf("请求未实现接口插件失败: %v", err)
	}
	var out EpisodeRemapResponse
	_ = json.NewDecoder(resp.Body).Decode(&out)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(out.Results) != 0 {
		t.Fatalf("未实现 EpisodeRemapPlugin 应优雅返回 200 空结果，实际 status=%d out=%+v", resp.StatusCode, out)
	}

	cancel()
	<-errCh
}
