package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/downloader"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

// sharedProxyTransportPool 管理按代理 URL 缓存的可复用 http.Transport，供 Web UI 与 MCP 下载链路共享，
// 遵循 PROXY_HOST 热更新并在代理地址变更时回收旧空闲连接。
type sharedProxyTransportPool struct {
	mu                sync.Mutex
	directTransport   *http.Transport
	envProxyTransport *http.Transport
	proxyTransport    *http.Transport
	proxyTransURL     string
}

func resolveProxyURLFromDeps(ctx context.Context, deps Dependencies) string {
	raw := ""
	if deps.Config != nil {
		raw = strings.TrimSpace(deps.Config.GetString(ctx, "PROXY_HOST", ""))
	}
	if raw == "" && deps.Config == nil && deps.DB != nil {
		for _, k := range []string{"Env:PROXY_HOST", "PROXY_HOST"} {
			if v, ok, _ := deps.DB.GetConfig(ctx, k); ok {
				if ps, ok := v.(string); ok {
					raw = strings.TrimSpace(ps)
					break
				}
			}
		}
	}
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	return raw
}

func (p *sharedProxyTransportPool) transport(ctx context.Context, deps Dependencies, useProxy bool) *http.Transport {
	p.mu.Lock()
	if !useProxy {
		if p.directTransport == nil {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.MaxIdleConnsPerHost = 16
			// 直连链路严禁继承宿主机 HTTP_PROXY / HTTPS_PROXY 环境变量
			tr.Proxy = nil
			p.directTransport = tr
		}
		tr := p.directTransport
		p.mu.Unlock()
		return tr
	}
	p.mu.Unlock()

	proxyStr := strings.TrimSpace(resolveProxyURLFromDeps(ctx, deps))

	p.mu.Lock()
	defer p.mu.Unlock()

	if proxyStr == "" {
		if ctx.Err() == nil && p.proxyTransport != nil {
			p.proxyTransport.CloseIdleConnections()
			p.proxyTransport = nil
			p.proxyTransURL = ""
		}
		if p.envProxyTransport == nil {
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.MaxIdleConnsPerHost = 16
			tr.Proxy = http.ProxyFromEnvironment
			p.envProxyTransport = tr
		}
		return p.envProxyTransport
	}
	if p.proxyTransport != nil && p.proxyTransURL == proxyStr {
		return p.proxyTransport
	}
	pu, err := domain.ParseStrictProxyURL(proxyStr)
	if err != nil || pu == nil {
		if p.proxyTransport != nil {
			p.proxyTransport.CloseIdleConnections()
		}
		if err == nil {
			err = domain.ErrInvalidProxyURL
		}
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxIdleConnsPerHost = 16
		tr.Proxy = func(*http.Request) (*url.URL, error) {
			return nil, err
		}
		p.proxyTransport = tr
		p.proxyTransURL = proxyStr
		return tr
	}
	if p.proxyTransport != nil {
		p.proxyTransport.CloseIdleConnections()
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 16
	tr.Proxy = http.ProxyURL(pu)
	p.proxyTransport = tr
	p.proxyTransURL = proxyStr
	return tr
}

func (p *sharedProxyTransportPool) newHTTPClient(ctx context.Context, deps Dependencies, timeout time.Duration, useProxy bool) *http.Client {
	return &http.Client{
		Timeout:   timeout,
		Transport: p.transport(ctx, deps, useProxy),
	}
}

func pathGuardOptionsFromDeps(deps Dependencies) domain.PathGuardOptions {
	var opts domain.PathGuardOptions
	if deps.Config != nil && deps.Config.Bootstrap != nil {
		if cd := strings.TrimSpace(deps.Config.Bootstrap.ConfigDir); cd != "" {
			opts.ProtectedDirs = append(opts.ProtectedDirs, cd)
		}
		if dbp := strings.TrimSpace(deps.Config.Bootstrap.DBSQLitePath); dbp != "" {
			opts.ProtectedFiles = append(opts.ProtectedFiles, dbp, dbp+"-wal", dbp+"-shm")
		}
	}
	return opts
}

func validateSafeSavePathForDeps(deps Dependencies, raw string) (string, error) {
	sp := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(sp), "local:") {
		sp = strings.TrimSpace(sp[len("local:"):])
	}
	if sp == "" {
		return "", nil
	}
	opts := pathGuardOptionsFromDeps(deps)
	clean, status, msg := domain.ValidateSafeLocalPath(sp, opts)
	if status != domain.PathStatusOK {
		return "", fmt.Errorf("无效或不安全的保存路径 save_path: %s", msg)
	}
	if domain.IsProtectedOrAncestorPath(clean, opts) {
		return "", errors.New("禁止将敏感系统或配置目录设为保存路径")
	}
	return clean, nil
}

// fetchTorrentWithSiteClient 统一使用与 Web UI 一致的代理/直连 http.Client 预拉 .torrent（含 MTorrent genDlToken 换票与 Bencode 校验）。
func fetchTorrentWithSiteClient(ctx context.Context, httpCli *http.Client, opts indexer.TorrentFetchOptions) (*indexer.TorrentFetchResult, error) {
	if opts.ValidateTorrent == nil {
		opts.ValidateTorrent = func(b []byte) error {
			_, verr := downloader.ExtractRawInfoBytes(bytes.TrimSpace(b))
			return verr
		}
	}
	return indexer.FetchTorrent(ctx, httpCli, opts)
}
