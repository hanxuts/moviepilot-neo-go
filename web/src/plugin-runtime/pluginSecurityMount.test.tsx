import React from 'react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, render, screen, waitFor } from '@testing-library/react'
import { api } from '@/lib/api/client'
import { EsmPluginMount, type EsmModuleExports } from '@/plugin-runtime/EsmPluginMount'
import {
  MP_PLUGIN_BRIDGE_CHANNEL,
  attachCommunityIframeBridge,
  createPluginMountContext,
  createScopedPluginSdkApi,
  initHostPluginSDK,
  pluginIconRegistry,
  resolveScopedProxyUrl,
} from '@/plugin-runtime/hostBridge'
import {
  collectHostDesignTokens,
  getDesignSystemTokenNames,
  getStaticDesignTokens,
  isSafeCssTokenName,
  sanitizeCssTokenValue,
} from '@/plugin-runtime/designTokens'
import {
  OFFICIAL_BUILTIN_PLUGINS,
  isAllowedPluginAssetUrl,
  resolvePluginCssUrl,
  resolvePluginEsmUrl,
  resolvePluginIframeUrl,
} from '@/plugin-runtime/resolvePluginUrl'
import { normalizeInstalledPlugin } from '@/api/plugins'
import { useAuthStore } from '@/stores/authStore'
import { useUIStore } from '@/stores/uiStore'
import { useToastStore } from '@/design-system'

describe('阶段 D1: 插件 URL 安全隔离、Shadow DOM 挂载与 community iframe 桥', () => {
  beforeEach(() => {
    useUIStore.setState({ theme: 'dark', themePreference: 'dark' })
    const origAuthState = useAuthStore.getState()
    vi.spyOn(useAuthStore, 'getState').mockReturnValue({
      ...origAuthState,
      token: 'secret-superadmin-jwt-token',
      user: null,
    })
    useToastStore.setState({ items: [] })
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
  })

  describe('resolvePluginUrl 资产白名单与防缓存参数', () => {
    it('彻底拒绝 https://、http://、//、javascript:、data: 等远程或非法 ESM 入口', () => {
      expect(resolvePluginEsmUrl('SubtitleMaster', 'https://evil.example.com/panel.mjs')).toBeUndefined()
      expect(resolvePluginEsmUrl('SubtitleMaster', 'http://evil.example.com/panel.mjs')).toBeUndefined()
      expect(resolvePluginEsmUrl('SubtitleMaster', '//evil.example.com/panel.mjs')).toBeUndefined()
      expect(resolvePluginEsmUrl('SubtitleMaster', 'javascript:alert(1)')).toBeUndefined()
      expect(resolvePluginEsmUrl('SubtitleMaster', 'data:text/javascript,alert(1)')).toBeUndefined()
      expect(resolvePluginEsmUrl('SubtitleMaster', '../OtherPlugin/ui/index.mjs')).toBeUndefined()
      expect(resolvePluginEsmUrl('SubtitleMaster', 'ui/%2e%2e/%2e%2e/secret.mjs')).toBeUndefined()
      expect(resolvePluginEsmUrl('SubtitleMaster', '/api/v1/plugin/assets/OtherPlugin/ui/index.mjs')).toBeUndefined()
      expect(isAllowedPluginAssetUrl('SubtitleMaster', 'https://cdn.example.com/a.mjs')).toBe(false)
    })

    it('允许本插件 /api/v1/plugin/assets/<id>/... 并自动附加 ?v=<version>-<sha8>', () => {
      expect(
        resolvePluginEsmUrl('SubtitleMaster', 'ui/dist/index.mjs', {
          version: '1.2.24',
          sha: 'a1b2c3d4e5f67890',
        }),
      ).toBe('/api/v1/plugin/assets/SubtitleMaster/ui/dist/index.mjs?v=1.2.24-a1b2c3d4')

      expect(
        resolvePluginCssUrl('SubtitleMaster', './ui/dist/style.css', '1.2.24-deadbeef'),
      ).toBe('/api/v1/plugin/assets/SubtitleMaster/ui/dist/style.css?v=1.2.24-deadbeef')

      expect(
        resolvePluginIframeUrl('SubtitleMaster', undefined, { version: '1.2.24', sha: '123456789abc' }),
      ).toBe('/api/v1/plugin/assets/SubtitleMaster/ui/index.html?v=1.2.24-12345678')

      // 显式传入远程 iframe URL 也必须拒绝
      expect(resolvePluginIframeUrl('SubtitleMaster', 'https://evil.example.com/frame.html')).toBeUndefined()

      // 传入非 HTML 的 .mjs/.js 入口时不得盲目改写为 ui/index.html
      expect(resolvePluginIframeUrl('ExampleCommunity', '/api/v1/plugin/assets/ExampleCommunity/ui/dist/index.mjs')).toBeUndefined()
      expect(resolvePluginIframeUrl('ExampleCommunity', 'ui/dist/index.mjs')).toBeUndefined()
    })
  })

  describe('hostBridge proxyBaseUrl 范围限定与 signUrl', () => {
    it('resolveScopedProxyUrl 严格限定在本插件 proxy 前缀内，拒绝路径穿越与跨插件访问', () => {
      expect(resolveScopedProxyUrl('HyruleSub', 'upload')).toBe('/api/v1/plugin/proxy/HyruleSub/upload')
      expect(resolveScopedProxyUrl('HyruleSub', '/subtitles/list?page=1')).toBe(
        '/api/v1/plugin/proxy/HyruleSub/subtitles/list?page=1',
      )
      expect(resolveScopedProxyUrl('HyruleSub', '/api/v1/plugin/proxy/HyruleSub/status')).toBe(
        '/api/v1/plugin/proxy/HyruleSub/status',
      )

      expect(() => resolveScopedProxyUrl('HyruleSub', 'https://evil.example.com/x')).toThrow(/越界/)
      expect(() => resolveScopedProxyUrl('HyruleSub', '/api/v1/system/setting')).toThrow(/越界/)
      expect(() => resolveScopedProxyUrl('HyruleSub', '/api/v1/plugin/proxy/OtherPlugin/secret')).toThrow(/越界/)
      expect(() => resolveScopedProxyUrl('HyruleSub', '../OtherPlugin/secret')).toThrow(/越界/)
    })

    it('ctx.fetch 附带 Bearer 并剥离伪造 X-MP-* 头，ctx.signUrl 调 POST /api/v1/plugin/proxy-sign', async () => {
      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async (input, init) => {
        const url = String(input)
        if (url === '/api/v1/plugin/proxy-sign') {
          return new Response(
            JSON.stringify({ url: '/api/v1/plugin/proxy/HyruleSub/thumb.jpg?sig=short-lived-token' }),
            { status: 200, headers: { 'content-type': 'application/json' } },
          )
        }
        const headers = new Headers(init?.headers)
        expect(headers.get('Authorization')).toBe('Bearer secret-superadmin-jwt-token')
        expect(headers.get('X-MP-Actor')).toBeNull()
        return new Response(JSON.stringify({ ok: true }), {
          status: 200,
          headers: { 'content-type': 'application/json' },
        })
      })

      const managed = createPluginMountContext({
        pluginId: 'HyruleSub',
        trustLevel: 'verified',
        portalRoot: null,
      })

      const res = await managed.ctx.fetch('subtitles/ping', {
        headers: { 'X-MP-Actor': 'spoofed-admin' },
      })
      expect(res.ok).toBe(true)
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/plugin/proxy/HyruleSub/subtitles/ping',
        expect.objectContaining({ credentials: 'same-origin' }),
      )

      const signed = await managed.ctx.signUrl('thumb.jpg')
      expect(signed).toBe('/api/v1/plugin/proxy/HyruleSub/thumb.jpg?sig=short-lived-token')
      managed.dispose()
    })
  })

  describe('official / verified Shadow DOM 挂载与卸载', () => {
    it('verified 插件在 open Shadow DOM 内挂载，注入 esm_css、提供 portalRoot、同步 data-theme 并在卸载时清理', async () => {
      const cleanupSpy = vi.fn()
      const themeEvents: string[] = []
      let capturedPortalRoot: HTMLElement | null = null
      let capturedProxyBase = ''

      const loader = vi.fn(async (url: string): Promise<EsmModuleExports> => {
        expect(url).toBe('/api/v1/plugin/assets/VerifiedSub/ui/dist/index.mjs?v=1.2.0-abcdef12')
        return {
          mount: (container, ctx) => {
            capturedPortalRoot = ctx.portalRoot
            capturedProxyBase = ctx.proxyBaseUrl
            const el = document.createElement('div')
            el.id = 'verified-plugin-inner'
            el.textContent = `Theme:${ctx.theme}`
            container.appendChild(el)

            const unsub = ctx.onThemeChange(next => {
              themeEvents.push(next)
              el.textContent = `Theme:${next}`
            })
            return () => {
              unsub()
              cleanupSpy()
            }
          },
        }
      })

      const { container, unmount } = render(
        <EsmPluginMount
          pluginId="VerifiedSub"
          trustLevel="verified"
          esmUrl="ui/dist/index.mjs"
          esmCss="ui/dist/style.css"
          assetsVersion={{ version: '1.2.0', sha: 'abcdef123456' }}
          moduleLoader={loader}
        />,
      )

      await waitFor(() => {
        const host = container.querySelector('[data-plugin-shadow-host="VerifiedSub"]') as HTMLElement | null
        expect(host?.shadowRoot?.querySelector('#verified-plugin-inner')?.textContent).toBe('Theme:dark')
      })

      const host = container.querySelector('[data-plugin-shadow-host="VerifiedSub"]') as HTMLElement
      const shadow = host.shadowRoot!
      expect(shadow).toBeTruthy()
      expect(host.dataset.theme).toBe('dark')

      // 自动注入 esm_css（带版本参数）且 Shadow 基础样式必须将 reset 包裹在 @layer base 内（绝不以未分层 * 覆盖 @layer utilities）
      const shadowBaseStyle = shadow.querySelector('style') as HTMLStyleElement | null
      expect(shadowBaseStyle?.textContent).toContain('@layer properties, theme, base, components, utilities;')
      expect(shadowBaseStyle?.textContent).toMatch(/@layer base\s*\{[\s\S]*\*,\s*\*::before,\s*\*::after/)
      const cssLink = shadow.querySelector('link[rel="stylesheet"]') as HTMLLinkElement | null
      expect(cssLink).toBeTruthy()
      expect(cssLink?.getAttribute('href')).toBe(
        '/api/v1/plugin/assets/VerifiedSub/ui/dist/style.css?v=1.2.0-abcdef12',
      )

      // portalRoot 位于 shadowRoot 内且存在
      expect(capturedPortalRoot).toBeTruthy()
      expect(shadow.contains(capturedPortalRoot)).toBe(true)
      expect(capturedProxyBase).toBe('/api/v1/plugin/proxy/VerifiedSub')

      // 切换宿主主题，Shadow DOM 内部 data-theme 与插件回调同步更新
      act(() => {
        useUIStore.getState().setTheme('light')
      })

      expect(host.dataset.theme).toBe('light')
      expect((shadow.querySelector('[data-mp-plugin-root="true"]') as HTMLElement).dataset.theme).toBe('light')
      expect((shadow.querySelector('[data-mp-portal-root="true"]') as HTMLElement).dataset.theme).toBe('light')
      expect(themeEvents).toEqual(['light'])
      expect(shadow.querySelector('#verified-plugin-inner')?.textContent).toBe('Theme:light')

      // 卸载时触发 cleanup 并清空 shadowRoot
      unmount()
      expect(cleanupSpy).toHaveBeenCalledTimes(1)
      expect(shadow.childNodes.length).toBe(0)
    })

    it('official 插件向下兼容旧 React default 导出直挂', async () => {
      const LegacyPanel: React.FC<{ pluginId: string }> = ({ pluginId }) => (
        <div data-testid="legacy-official-panel">Legacy {pluginId}</div>
      )

      const loader = vi.fn(async (): Promise<EsmModuleExports> => ({
        default: LegacyPanel,
      }))

      render(
        <EsmPluginMount
          pluginId="SeedCleaner"
          trustLevel="official"
          esmUrl="ui/dist/index.mjs"
          moduleLoader={loader}
        />,
      )

      expect(await screen.findByTestId('legacy-official-panel')).toHaveTextContent('Legacy SeedCleaner')
    })

    it('拒绝直接传入 https:// 远程 ESM 地址，绝不触发 moduleLoader', () => {
      const loader = vi.fn()
      render(
        <EsmPluginMount
          pluginId="VerifiedSub"
          trustLevel="verified"
          esmUrl="https://attacker.example.com/steal-jwt.mjs"
          moduleLoader={loader}
        />,
      )

      expect(screen.getByText(/已拦截非本地插件资产地址/)).toBeInTheDocument()
      expect(loader).not.toHaveBeenCalled()
    })
  })

  describe('community 沙箱 iframe 与 postMessage 受限桥', () => {
    it('community 渲染 sandbox="allow-scripts allow-forms"（严禁 allow-same-origin），支持 resize 与受限 postMessage 桥', async () => {
      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockImplementation(async input => {
        const url = String(input)
        if (url === '/api/v1/plugin/proxy/HyruleCommunity/subtitles') {
          return new Response(JSON.stringify({ items: ['zh.ass'] }), {
            status: 200,
            headers: { 'content-type': 'application/json' },
          })
        }
        return new Response('not found', { status: 404 })
      })

      const { container } = render(
        <EsmPluginMount
          pluginId="HyruleCommunity"
          trustLevel="community"
          assetsVersion="1.2.24-cafe1234"
        />,
      )

      const iframe = container.querySelector('iframe[data-plugin-iframe="HyruleCommunity"]') as HTMLIFrameElement
      expect(iframe).toBeTruthy()
      expect(iframe.getAttribute('sandbox')).toBe('allow-scripts allow-forms')
      expect(iframe.getAttribute('sandbox')).not.toContain('allow-same-origin')
      expect(iframe.getAttribute('src')).toBe(
        '/api/v1/plugin/assets/HyruleCommunity/ui/index.html?v=1.2.24-cafe1234',
      )

      // 模拟 iframe contentWindow
      const postedToIframe: unknown[] = []
      const fakeContentWindow = {
        postMessage: (msg: unknown) => {
          postedToIframe.push(msg)
        },
      } as unknown as Window
      Object.defineProperty(iframe, 'contentWindow', {
        value: fakeContentWindow,
        configurable: true,
      })

      // 1) ResizeObserver 高度消息自适应
      act(() => {
        window.dispatchEvent(
          new MessageEvent('message', {
            source: fakeContentWindow,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: 1, type: 'resize', height: 680 },
          }),
        )
      })
      expect(iframe.style.height).toBe('680px')

      // 2) 合法 proxy 前缀 fetch 请求由宿主代发并返回响应
      await act(async () => {
        window.dispatchEvent(
          new MessageEvent('message', {
            source: fakeContentWindow,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: 1,
              type: 'request',
              id: 'req-1',
              method: 'fetch',
              payload: { path: 'subtitles', method: 'GET' },
            },
          }),
        )
      })

      await waitFor(() => {
        expect(postedToIframe).toContainEqual(
          expect.objectContaining({
            channel: MP_PLUGIN_BRIDGE_CHANNEL,
            type: 'response',
            id: 'req-1',
            ok: true,
            data: expect.objectContaining({
              status: 200,
              body: '{"items":["zh.ass"]}',
              bodyEncoding: 'text',
            }),
          }),
        )
      })
      expect(fetchSpy).toHaveBeenCalledWith(
        '/api/v1/plugin/proxy/HyruleCommunity/subtitles',
        expect.anything(),
      )

      // 3) 越界路径（试图访问主站 API 或其他插件）被宿主桥拒绝
      await act(async () => {
        window.dispatchEvent(
          new MessageEvent('message', {
            source: fakeContentWindow,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: 1,
              type: 'request',
              id: 'req-evil',
              method: 'fetch',
              payload: { path: '/api/v1/user/list', method: 'GET' },
            },
          }),
        )
      })

      await waitFor(() => {
        expect(postedToIframe).toContainEqual(
          expect.objectContaining({
            channel: MP_PLUGIN_BRIDGE_CHANNEL,
            type: 'response',
            id: 'req-evil',
            ok: false,
            error: expect.stringContaining('越界'),
          }),
        )
      })

      // 4) 宿主主题切换主动推送到 iframe
      act(() => {
        useUIStore.getState().setTheme('light')
      })
      expect(postedToIframe).toContainEqual(
        expect.objectContaining({
          channel: MP_PLUGIN_BRIDGE_CHANNEL,
          type: 'theme',
          theme: 'light',
        }),
      )
    })

    it('community 传入远程 https:// iframe 入口时被安全拦截', () => {
      const { container } = render(
        <EsmPluginMount
          pluginId="HyruleCommunity"
          trustLevel="community"
          iframeUrl="https://evil.example.com/phish.html"
        />,
      )
      expect(screen.getByText(/已拦截非本地插件资产地址/)).toBeInTheDocument()
      expect(container.querySelector('iframe')).toBeNull()
    })

    it('community 声明非 iframe mount_protocol 时输出非破坏性告警并仍使用沙箱 iframe', () => {
      const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {})
      try {
        const { container } = render(
          <EsmPluginMount
            pluginId="HyruleCommunity"
            trustLevel="community"
            mountProtocol="legacy_react"
            iframeUrl="/api/v1/plugin/assets/HyruleCommunity/ui/panel.html"
          />,
        )
        const iframe = container.querySelector('iframe')
        expect(iframe).not.toBeNull()
        expect(iframe?.getAttribute('sandbox')).toBe('allow-scripts allow-forms')
        expect(warnSpy).toHaveBeenCalledWith(
          expect.stringContaining('community 插件 HyruleCommunity 将强制使用沙箱 iframe，忽略声明的 mount_protocol=legacy_react'),
        )
      } finally {
        warnSpy.mockRestore()
      }
    })

    it('FeishuWebhook 已纳入内置官方插件白名单，默认走同源 ESM 挂载而非社区 iframe', async () => {
      const mountFn = vi.fn(() => () => {})
      const loader = vi.fn(async () => ({ mount: mountFn }))
      const { container } = render(
        <EsmPluginMount
          pluginId="FeishuWebhook"
          assetsVersion="1.0.0-feishu01"
          moduleLoader={loader}
        />,
      )
      await waitFor(() => {
        expect(mountFn).toHaveBeenCalledTimes(1)
      })
      expect(container.querySelector('iframe')).toBeNull()
      expect(loader).toHaveBeenCalledWith('/api/v1/plugin/assets/FeishuWebhook/ui/dist/index.mjs?v=1.0.0-feishu01')
    })

    it('docs/plugin-sdk/bridge.js 客户端 SDK 自动完成 ready/resize 握手与并发 request 关联', async () => {
      const bridgeMod = await import('../../../docs/plugin-sdk/bridge.js')
      const posted: unknown[] = []
      const listeners = new Map<string, Set<(e: unknown) => void>>()
      const fakeParent = {
        postMessage: (msg: unknown) => {
          posted.push(msg)
        },
      }
      const fakeWin = {
        parent: fakeParent,
        btoa: (s: string) => Buffer.from(s, 'binary').toString('base64'),
        atob: (s: string) => Buffer.from(s, 'base64').toString('binary'),
        addEventListener: (type: string, fn: (e: unknown) => void) => {
          if (!listeners.has(type)) listeners.set(type, new Set())
          listeners.get(type)!.add(fn)
        },
        removeEventListener: (type: string, fn: (e: unknown) => void) => {
          listeners.get(type)?.delete(fn)
        },
      }
      const fakeDoc = {
        readyState: 'complete',
        documentElement: { scrollHeight: 420, offsetHeight: 420, setAttribute: vi.fn() },
        body: { scrollHeight: 420, offsetHeight: 420 },
      }
      const client = bridgeMod.createBridge(fakeWin, fakeDoc)
      expect(posted).toEqual(
        expect.arrayContaining([
          { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: 1, type: 'ready' },
          { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: 1, type: 'resize', height: 420 },
        ]),
      )

      // 并发发起 fetch 与 toast 请求并按 id 精确回传响应
      const fetchPromise = client.fetch('/status')
      const toastPromise = client.toast.success('完成')
      const reqs = posted.filter((m): m is { type: string; id: string; method: string } =>
        Boolean(m && typeof m === 'object' && (m as { type?: string }).type === 'request'),
      )
      expect(reqs).toHaveLength(2)

      const dispatch = (payload: unknown) => {
        for (const fn of listeners.get('message') ?? []) {
          fn({ source: fakeParent, data: payload })
        }
      }
      dispatch({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: 1,
        type: 'response',
        id: reqs[1].id,
        ok: true,
        data: { shown: true },
      })
      dispatch({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: 1,
        type: 'response',
        id: reqs[0].id,
        ok: true,
        data: { status: 200, statusText: 'OK', ok: true, headers: {}, body: '{"ok":true}', bodyEncoding: 'text' },
      })

      const res = await fetchPromise
      expect(res.ok).toBe(true)
      expect(await res.json()).toEqual({ ok: true })
      expect(await toastPromise).toEqual({ shown: true })
      client.destroy()
    })

    it('normalizeInstalledPlugin 保留后端返回的 iframe_entry 并驱动 EsmPluginMount 挂载 ui/panel.html', () => {
      const normalized = normalizeInstalledPlugin({
        id: 'PureIframe',
        name: 'PureIframe',
        version: '1.0.0',
        trust_level: 'community',
        render_mode: 'hybrid',
        iframe_entry: '/api/v1/plugin/assets/PureIframe/ui/panel.html',
        assets_version: '1.0.0-pure01',
      })
      expect(normalized.esm_entry).toBeUndefined()
      expect(normalized.iframe_entry).toBe('/api/v1/plugin/assets/PureIframe/ui/panel.html')

      const { container } = render(
        <EsmPluginMount
          pluginId={normalized.id}
          trustLevel={normalized.trust_level}
          mountProtocol={normalized.mount_protocol}
          esmUrl={normalized.esm_entry}
          iframeUrl={normalized.iframe_entry}
          assetsVersion={normalized.assets_version}
        />,
      )
      const iframe = container.querySelector('iframe')
      expect(iframe).not.toBeNull()
      expect(iframe?.getAttribute('src')).toBe('/api/v1/plugin/assets/PureIframe/ui/panel.html?v=1.0.0-pure01')
    })

    it('AutoSignIn 已纳入 OFFICIAL_BUILTIN_PLUGINS，默认走同源 ESM 挂载而非社区 iframe', async () => {
      expect(OFFICIAL_BUILTIN_PLUGINS.has('AutoSignIn')).toBe(true)
      const mountFn = vi.fn(() => () => {})
      const loader = vi.fn(async () => ({ mount: mountFn }))
      const { container } = render(
        <EsmPluginMount
          pluginId="AutoSignIn"
          assetsVersion="1.0.0-sign0001"
          moduleLoader={loader}
        />,
      )
      await waitFor(() => {
        expect(mountFn).toHaveBeenCalledTimes(1)
      })
      expect(container.querySelector('iframe')).toBeNull()
      expect(loader).toHaveBeenCalledWith('/api/v1/plugin/assets/AutoSignIn/ui/dist/index.mjs?v=1.0.0-sign0001')
    })

    it('community 纯 ESM 插件缺失 iframe_entry 时展示明确安全提示卡片，不请求缺失 ui/index.html 也不绕过沙箱执行 ESM', () => {
      const loader = vi.fn(async () => ({ mount: vi.fn() }))
      const { container } = render(
        <EsmPluginMount
          pluginId="ExampleCommunity"
          trustLevel="community"
          esmUrl="/api/v1/plugin/assets/ExampleCommunity/ui/dist/index.mjs"
          assetsVersion="1.0.0-comm0001"
          moduleLoader={loader}
        />,
      )
      expect(container.querySelector('iframe')).toBeNull()
      expect(loader).not.toHaveBeenCalled()
      expect(screen.getByText(/社区沙箱模式缺少 HTML 入口 \(ExampleCommunity\)/)).toBeInTheDocument()
      expect(screen.getByText(/不会降级在主站上下文中执行该脚本/)).toBeInTheDocument()
    })
  })

  describe('hostBridge 写请求触发宿主状态同步与防抖去重', () => {
    it('createPluginMountContext 仅在 POST/PUT/PATCH/DELETE 且响应 ok 时触发 onMutated，GET/HEAD/失败响应不触发', async () => {
      vi.spyOn(globalThis, 'fetch').mockImplementation(async (_input, init) => {
        const method = (init?.method || 'GET').toUpperCase()
        if (method === 'DELETE') {
          return new Response(JSON.stringify({ error: 'bad' }), { status: 400 })
        }
        return new Response(JSON.stringify({ ok: true }), { status: 200 })
      })

      const onMutated = vi.fn()
      const managed = createPluginMountContext({
        pluginId: 'HyruleSub',
        trustLevel: 'verified',
        portalRoot: null,
        onMutated,
      })

      await managed.ctx.fetch('config', { method: 'GET' })
      await managed.ctx.fetch('config', { method: 'HEAD' })
      await managed.ctx.fetch('config', { method: 'DELETE' })
      expect(onMutated).not.toHaveBeenCalled()

      await managed.ctx.fetch('config', { method: 'POST', body: '{}' })
      await managed.ctx.fetch('config', { method: 'PUT', body: '{}' })
      await managed.ctx.fetch('config', { method: 'PATCH', body: '{}' })
      expect(onMutated).toHaveBeenCalledTimes(3)
    })

    it('createScopedPluginSdkApi 仅在 post/put/delete/postForm 成功时触发 onMutated，get 或异常不触发', async () => {
      const onMutated = vi.fn()
      const getSpy = vi.spyOn(api, 'get').mockResolvedValue({ ok: true })
      const postSpy = vi
        .spyOn(api, 'post')
        .mockResolvedValueOnce({ success: true })
        .mockRejectedValueOnce(new Error('save failed'))

      const scopedApi = createScopedPluginSdkApi(api, onMutated)

      await scopedApi.get('/api/v1/plugin/proxy/SmartRename/overview')
      expect(getSpy).toHaveBeenCalledTimes(1)
      expect(onMutated).not.toHaveBeenCalled()

      await scopedApi.post('/api/v1/plugin/proxy/SmartRename/config', { enabled: true })
      expect(postSpy).toHaveBeenCalledTimes(1)
      expect(onMutated).toHaveBeenCalledTimes(1)

      await expect(scopedApi.post('/api/v1/plugin/proxy/SmartRename/config', { enabled: false })).rejects.toThrow(
        'save failed',
      )
      expect(onMutated).toHaveBeenCalledTimes(1)
    })

    it('EsmPluginMount 对短时间连续多次写请求做防抖合并，仅触发一次插件缓存失效', async () => {
      vi.spyOn(globalThis, 'fetch').mockResolvedValue(
        new Response(JSON.stringify({ ok: true }), {
          status: 200,
          headers: { 'content-type': 'application/json' },
        }),
      )

      const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
      const invalidateSpy = vi.spyOn(qc, 'invalidateQueries')

      let capturedCtx: any
      const loader = vi.fn(async (): Promise<EsmModuleExports> => ({
        mount: (_container, ctx) => {
          capturedCtx = ctx
          return () => {}
        },
      }))

      render(
        <QueryClientProvider client={qc}>
          <EsmPluginMount pluginId="VerifiedSub" trustLevel="verified" esmUrl="ui/dist/index.mjs" moduleLoader={loader} />
        </QueryClientProvider>,
      )

      await waitFor(() => expect(capturedCtx).toBeDefined())

      await act(async () => {
        await capturedCtx.fetch('config', { method: 'POST', body: '{}' })
        await capturedCtx.fetch('rules', { method: 'PUT', body: '{}' })
      })

      await waitFor(() => {
        expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['plugin', 'detail', 'VerifiedSub'] })
      })
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['plugin', 'installed'] })
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['plugin', 'VerifiedSub'] })
      expect(invalidateSpy).toHaveBeenCalledTimes(3)
    })
  })

  describe('Issue #121: 社区插件沙箱 iframe 设计令牌自动注入与实时主题同步', () => {
    it('单源解析 tokens.css 覆盖全部核心设计令牌，且 dark 与 light 色阶互异无遗漏', () => {
      const names = getDesignSystemTokenNames()
      const darkTokens = getStaticDesignTokens('dark')
      const lightTokens = getStaticDesignTokens('light')

      expect(names.length).toBeGreaterThanOrEqual(80)

      const requiredTokens = [
        '--bg-canvas',
        '--bg-sidebar',
        '--bg-surface',
        '--bg-elevated',
        '--fg-primary',
        '--fg-secondary',
        '--fg-muted',
        '--border-subtle',
        '--border-hairline',
        '--border-strong',
        '--accent-primary',
        '--accent-hover',
        '--accent-soft',
        '--accent-fg',
        '--accent-text',
        '--status-info',
        '--status-ok',
        '--status-warn',
        '--status-err',
        '--tone-violet',
        '--tone-sky',
        '--tone-emerald',
        '--tone-amber',
        '--tone-rose',
        '--tone-cyan',
        '--tone-teal',
        '--tone-indigo',
        '--card-shadow',
        '--font-sans',
        '--font-mono',
      ]

      for (const token of requiredTokens) {
        expect(names).toContain(token)
        expect(darkTokens[token]).toBeTruthy()
        expect(lightTokens[token]).toBeTruthy()
        expect(isSafeCssTokenName(token)).toBe(true)
        expect(sanitizeCssTokenValue(darkTokens[token])).toBe(darkTokens[token])
        expect(sanitizeCssTokenValue(lightTokens[token])).toBe(lightTokens[token])
      }

      // 关键明暗色阶在 dark 与 light 下必须区分，避免浅灰字叠白底或边界消失
      expect(darkTokens['--bg-canvas']).not.toBe(lightTokens['--bg-canvas'])
      expect(darkTokens['--bg-surface']).not.toBe(lightTokens['--bg-surface'])
      expect(darkTokens['--fg-primary']).not.toBe(lightTokens['--fg-primary'])
      expect(darkTokens['--fg-secondary']).not.toBe(lightTokens['--fg-secondary'])
      expect(darkTokens['--border-hairline']).not.toBe(lightTokens['--border-hairline'])
      expect(darkTokens['--accent-primary']).not.toBe(lightTokens['--accent-primary'])
      expect(darkTokens['--tone-violet']).not.toBe(lightTokens['--tone-violet'])

      // @media (display-mode: standalone) 下的条件覆盖不应污染默认静态表
      expect(darkTokens['--pwa-top-buffer']).toBe('0px')
      expect(lightTokens['--pwa-top-buffer']).toBe('0px')

      // 当宿主 documentElement 挂有自定义强调色覆盖时，实时采集应优先采用运行期计算值
      const probeRoot = document.createElement('div')
      probeRoot.classList.add('light')
      probeRoot.dataset.theme = 'light'
      probeRoot.style.setProperty('--accent-primary', '#009688')
      const liveLight = collectHostDesignTokens('light', probeRoot)
      expect(liveLight['--accent-primary']).toBe('#009688')
      expect(liveLight['--bg-canvas']).toBe(lightTokens['--bg-canvas'])
    })

    it('宿主向沙箱 iframe 推送握手/主题/强调色变更均携带完整 tokens，且严格维持 sandbox="allow-scripts allow-forms"', async () => {
      const { container } = render(
        <EsmPluginMount
          pluginId="TokenConsumerCommunity"
          trustLevel="community"
          iframeUrl="/api/v1/plugin/assets/TokenConsumerCommunity/ui/panel.html"
          assetsVersion="1.0.0-tok12101"
        />,
      )

      const iframe = container.querySelector('iframe[data-plugin-iframe="TokenConsumerCommunity"]') as HTMLIFrameElement
      expect(iframe).toBeTruthy()
      expect(iframe.getAttribute('sandbox')).toBe('allow-scripts allow-forms')
      expect(iframe.getAttribute('sandbox')).not.toContain('allow-same-origin')

      const postedToIframe: Array<Record<string, unknown>> = []
      const fakeContentWindow = {
        postMessage: (msg: Record<string, unknown>) => {
          postedToIframe.push(msg)
        },
      } as unknown as Window
      Object.defineProperty(iframe, 'contentWindow', {
        value: fakeContentWindow,
        configurable: true,
      })

      // 1) iframe ready 握手触发宿主下发暗色主题与完整 tokens
      act(() => {
        window.dispatchEvent(
          new MessageEvent('message', {
            source: fakeContentWindow,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: 1, type: 'ready' },
          }),
        )
      })

      const darkMsg = postedToIframe.find(m => m.type === 'theme' && m.theme === 'dark')
      expect(darkMsg).toBeDefined()
      expect(darkMsg?.colorScheme).toBe('dark')
      const darkMsgTokens = darkMsg?.tokens as Record<string, string>
      expect(darkMsgTokens['--bg-canvas']).toBe('#121418')
      expect(darkMsgTokens['--fg-primary']).toBe('#F4F4F6')
      expect(darkMsgTokens['--border-hairline']).toBe('rgba(255, 255, 255, 0.085)')

      // 2) 主站切换为亮色模式，实时推送亮色 theme + tokens
      act(() => {
        useUIStore.getState().setTheme('light')
      })

      const lightMsg = postedToIframe.find(m => m.type === 'theme' && m.theme === 'light')
      expect(lightMsg).toBeDefined()
      expect(lightMsg?.colorScheme).toBe('light')
      const lightMsgTokens = lightMsg?.tokens as Record<string, string>
      expect(lightMsgTokens['--bg-canvas']).toBe('#f3f4f8')
      expect(lightMsgTokens['--bg-surface']).toBe('#ffffff')
      expect(lightMsgTokens['--fg-primary']).toBe('#181A22')

      // 3) 修改主站自定义强调色，实时同步至沙箱
      act(() => {
        useUIStore.getState().setAccentColor('#009688')
      })
      const accentMsg = [...postedToIframe]
        .reverse()
        .find(m => m.type === 'theme' && (m.tokens as Record<string, string>)?.['--accent-primary'] === '#009688')
      expect(accentMsg).toBeDefined()

      // 4) iframe 主动调用 getTheme / getTokens 均返回当前 theme + colorScheme + tokens
      await act(async () => {
        window.dispatchEvent(
          new MessageEvent('message', {
            source: fakeContentWindow,
            data: {
              channel: MP_PLUGIN_BRIDGE_CHANNEL,
              version: 1,
              type: 'request',
              id: 'req-tokens-1',
              method: 'getTokens',
              payload: {},
            },
          }),
        )
      })

      await waitFor(() => {
        expect(postedToIframe).toContainEqual(
          expect.objectContaining({
            channel: MP_PLUGIN_BRIDGE_CHANNEL,
            type: 'response',
            id: 'req-tokens-1',
            ok: true,
            data: expect.objectContaining({
              theme: 'light',
              colorScheme: 'light',
              tokens: expect.objectContaining({
                '--bg-canvas': '#f3f4f8',
                '--fg-primary': '#181A22',
              }),
            }),
          }),
        )
      })

      // 还原全局 store 强调色，避免影响后续用例
      act(() => {
        useUIStore.getState().resetAppearance()
      })
    })

    it('沙箱 bridge.js 自动写入合法 CSS 变量、切换主题同步更新并清理旧变量、拒绝注入、getTokens 返回安全副本', async () => {
      const bridgeMod = await import('../../../docs/plugin-sdk/bridge.js')
      const sandboxDoc = document.implementation.createHTMLDocument('sandbox-plugin')
      // 模拟插件自身提前写入的自定义属性，确保 bridge 不会误删
      sandboxDoc.documentElement.style.setProperty('--plugin-own-token', '12px')

      const listeners = new Map<string, Set<(e: unknown) => void>>()
      const fakeParent = { postMessage: vi.fn() }
      const fakeWin = {
        parent: fakeParent,
        btoa: (s: string) => Buffer.from(s, 'binary').toString('base64'),
        atob: (s: string) => Buffer.from(s, 'base64').toString('binary'),
        addEventListener: (type: string, fn: (e: unknown) => void) => {
          if (!listeners.has(type)) listeners.set(type, new Set())
          listeners.get(type)!.add(fn)
        },
        removeEventListener: (type: string, fn: (e: unknown) => void) => {
          listeners.get(type)?.delete(fn)
        },
      }

      const client = bridgeMod.createBridge(fakeWin, sandboxDoc)
      const themeEvents: string[] = []
      client.onThemeChange((t: string) => themeEvents.push(t))

      const dispatchFromHost = (payload: unknown) => {
        for (const fn of listeners.get('message') ?? []) {
          fn({ source: fakeParent, data: payload })
        }
      }

      // 1) 初始暗色推送：混合合法 token 与多种恶意注入 payload
      const darkTokens = getStaticDesignTokens('dark')
      const maliciousPayload: Record<string, unknown> = {
        ...darkTokens,
        '--temporary-host-token': '#123456',
        // 非法变量名
        color: 'red',
        '--Invalid_Upper': '#fff',
        '--bad;injection': '#000',
        constructor: 'polluted',
        // 非法值
        '--bg-evil-brace': 'red; } body { display: none',
        '--bg-evil-html': '<style>body{background:red}</style>',
        '--bg-evil-url': 'url(https://evil.example/exfil)',
        '--bg-evil-expr': 'expression(alert(1))',
        '--bg-evil-js': 'javascript:alert(1)',
        '--bg-evil-ctrl': '#fff\ncolor:red',
        '--bg-evil-empty': '   ',
        '--bg-evil-num': 12345,
      }

      dispatchFromHost({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: 1,
        type: 'theme',
        theme: 'dark',
        colorScheme: 'dark',
        tokens: maliciousPayload,
      })

      expect(sandboxDoc.documentElement.dataset.theme).toBe('dark')
      expect(sandboxDoc.documentElement.style.colorScheme).toBe('dark')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-canvas')).toBe(darkTokens['--bg-canvas'])
      expect(sandboxDoc.documentElement.style.getPropertyValue('--fg-primary')).toBe(darkTokens['--fg-primary'])
      expect(sandboxDoc.documentElement.style.getPropertyValue('--border-hairline')).toBe(darkTokens['--border-hairline'])
      expect(sandboxDoc.documentElement.style.getPropertyValue('--tone-violet')).toBe(darkTokens['--tone-violet'])
      expect(sandboxDoc.documentElement.style.getPropertyValue('--temporary-host-token')).toBe('#123456')

      // 所有非法变量与注入值均被拦截，且绝不向 DOM 注入 <style> 标签
      expect(sandboxDoc.documentElement.style.getPropertyValue('color')).toBe('')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--Invalid_Upper')).toBe('')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-evil-brace')).toBe('')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-evil-html')).toBe('')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-evil-url')).toBe('')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-evil-expr')).toBe('')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-evil-js')).toBe('')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-evil-ctrl')).toBe('')
      expect(sandboxDoc.querySelectorAll('style')).toHaveLength(0)

      // getTokens() 返回安全浅拷贝，篡改副本不影响内部状态
      const copy1 = client.getTokens()
      expect(copy1['--bg-canvas']).toBe(darkTokens['--bg-canvas'])
      expect(copy1['--bg-evil-html']).toBeUndefined()
      expect(copy1['color']).toBeUndefined()
      copy1['--bg-canvas'] = '#000000'
      delete copy1['--fg-primary']
      const copy2 = client.getTokens()
      expect(copy2['--bg-canvas']).toBe(darkTokens['--bg-canvas'])
      expect(copy2['--fg-primary']).toBe(darkTokens['--fg-primary'])

      // 2) 切换为亮色推送：更新全部令牌、自动清理本次已移除的 --temporary-host-token、保留插件自身变量
      const lightTokens = getStaticDesignTokens('light')
      dispatchFromHost({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: 1,
        type: 'theme',
        theme: 'light',
        colorScheme: 'light',
        tokens: lightTokens,
      })

      expect(sandboxDoc.documentElement.dataset.theme).toBe('light')
      expect(sandboxDoc.documentElement.style.colorScheme).toBe('light')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-canvas')).toBe(lightTokens['--bg-canvas'])
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-surface')).toBe(lightTokens['--bg-surface'])
      expect(sandboxDoc.documentElement.style.getPropertyValue('--fg-primary')).toBe(lightTokens['--fg-primary'])
      expect(sandboxDoc.documentElement.style.getPropertyValue('--temporary-host-token')).toBe('')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--plugin-own-token')).toBe('12px')
      expect(themeEvents).toEqual(['dark', 'light'])

      client.destroy()
    })

    it('宿主 attachCommunityIframeBridge 与沙箱 bridge.js 端到端握手同步并实时响应明暗切换', async () => {
      const bridgeMod = await import('../../../docs/plugin-sdk/bridge.js')
      const sandboxDoc = document.implementation.createHTMLDocument('sandbox-e2e')
      Object.defineProperty(sandboxDoc, 'readyState', { value: 'complete', configurable: true })
      const iframeListeners = new Map<string, Set<(e: unknown) => void>>()

      const iframe = document.createElement('iframe')
      iframe.setAttribute('sandbox', 'allow-scripts allow-forms')
      const fakeContentWindow = {
        postMessage: (msg: unknown) => {
          for (const fn of iframeListeners.get('message') ?? []) {
            fn({ source: fakeParent, data: msg })
          }
        },
      } as unknown as Window
      const fakeParent = {
        postMessage: (msg: unknown) => {
          window.dispatchEvent(new MessageEvent('message', { source: fakeContentWindow, data: msg }))
        },
      }
      Object.defineProperty(iframe, 'contentWindow', {
        value: fakeContentWindow,
        configurable: true,
      })

      const managed = createPluginMountContext({
        pluginId: 'EndToEndCommunity',
        trustLevel: 'community',
        portalRoot: null,
      })
      const detachHost = attachCommunityIframeBridge(iframe, managed.ctx)

      const fakeIframeWin = {
        parent: fakeParent,
        btoa: (s: string) => Buffer.from(s, 'binary').toString('base64'),
        atob: (s: string) => Buffer.from(s, 'base64').toString('binary'),
        addEventListener: (type: string, fn: (e: unknown) => void) => {
          if (!iframeListeners.has(type)) iframeListeners.set(type, new Set())
          iframeListeners.get(type)!.add(fn)
        },
        removeEventListener: (type: string, fn: (e: unknown) => void) => {
          iframeListeners.get(type)?.delete(fn)
        },
      }

      // 沙箱加载 bridge.js 即自动发 ready → 宿主立刻回推暗色全量 tokens
      const client = bridgeMod.createBridge(fakeIframeWin, sandboxDoc)
      expect(sandboxDoc.documentElement.dataset.theme).toBe('dark')
      expect(sandboxDoc.documentElement.style.colorScheme).toBe('dark')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-canvas')).toBe('#121418')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--fg-primary')).toBe('#F4F4F6')

      // 宿主切亮色 → 沙箱自动刷新所有变量
      act(() => {
        useUIStore.getState().setTheme('light')
      })
      expect(sandboxDoc.documentElement.dataset.theme).toBe('light')
      expect(sandboxDoc.documentElement.style.colorScheme).toBe('light')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--bg-canvas')).toBe('#f3f4f8')
      expect(sandboxDoc.documentElement.style.getPropertyValue('--fg-primary')).toBe('#181A22')
      expect(client.getTokens()['--bg-surface']).toBe('#ffffff')

      // 沙箱主动调用 getTheme() 返回亮色并保持 token 同步
      const resolvedTheme = await client.getTheme()
      expect(resolvedTheme).toBe('light')
      expect(client.getTokens()['--fg-primary']).toBe('#181A22')

      client.destroy()
      detachHost()
      managed.dispose()
      act(() => {
        useUIStore.getState().resetAppearance()
      })
    })
  })

  describe('hostBridge sdk.lucide 图标补齐与防崩溃 Proxy 兜底', () => {
    beforeEach(() => {
      delete window.__MP_PLUGIN_SDK__
    })

    afterEach(() => {
      delete window.__MP_PLUGIN_SDK__
    })

    it('sdk.lucide.Send 已登记并可被 React 正常渲染，且在 EsmPluginMount 旧协议面板中无崩溃', async () => {
      const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {})
      const sdk = initHostPluginSDK()

      expect(sdk.lucide.Send).toBe(pluginIconRegistry.Send)
      expect(sdk.lucide.Send).toBeDefined()

      const SendIcon = sdk.lucide.Send
      const { container } = render(<SendIcon data-testid="sdk-send-icon" className="h-4 w-4" />)
      const svg = container.querySelector('svg[data-testid="sdk-send-icon"]')
      expect(svg).not.toBeNull()
      expect(warnSpy).not.toHaveBeenCalled()

      // 端到端验证官方插件通过 EsmPluginMount 直挂渲染 sdk.lucide.Send
      const FeishuPanel: React.FC<{ pluginId: string; sdk: typeof sdk }> = ({ sdk: panelSdk }) => {
        const PanelSend = panelSdk.lucide.Send
        return (
          <div data-testid="feishu-send-panel">
            <PanelSend data-testid="feishu-send-svg" />
          </div>
        )
      }
      const loader = vi.fn(async (): Promise<EsmModuleExports> => ({
        default: FeishuPanel,
      }))
      const mounted = render(
        <EsmPluginMount
          pluginId="FeishuWebhook"
          trustLevel="official"
          esmUrl="ui/dist/index.mjs"
          moduleLoader={loader}
        />,
      )
      expect(await screen.findByTestId('feishu-send-panel')).toBeInTheDocument()
      expect(mounted.container.querySelector('svg[data-testid="feishu-send-svg"]')).not.toBeNull()
      expect(warnSpy).not.toHaveBeenCalled()
    })

    it('访问未登记 Lucide 图标降级返回可渲染兜底组件且每图标名仅 warn 一次，特殊属性与原型方法不被 Proxy 劫持', async () => {
      const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {})
      const sdk = initHostPluginSDK()
      const lucideAny = sdk.lucide as unknown as Record<PropertyKey, unknown>

      // 1) 未登记大写开头图标降级返回 Puzzle，且可正常被 React 渲染（无 React error #130）
      const FallbackFirst = lucideAny.NonExistentIconXyz as React.ComponentType<React.SVGProps<SVGSVGElement>>
      const FallbackSecond = lucideAny.NonExistentIconXyz as React.ComponentType<React.SVGProps<SVGSVGElement>>
      expect(FallbackFirst).toBe(pluginIconRegistry.Puzzle)
      expect(FallbackSecond).toBe(pluginIconRegistry.Puzzle)
      expect(warnSpy).toHaveBeenCalledTimes(1)
      expect(warnSpy).toHaveBeenCalledWith(expect.stringContaining('NonExistentIconXyz'))

      const { container } = render(<FallbackFirst data-testid="fallback-icon-svg" className="h-4 w-4" />)
      expect(container.querySelector('svg[data-testid="fallback-icon-svg"]')).not.toBeNull()

      // 访问另一个未登记图标，单独再 warn 一次
      const AnotherFallback = lucideAny.AnotherMissingIcon2
      expect(AnotherFallback).toBe(pluginIconRegistry.Puzzle)
      expect(warnSpy).toHaveBeenCalledTimes(2)
      expect(warnSpy).toHaveBeenLastCalledWith(expect.stringContaining('AnotherMissingIcon2'))

      // 2) 特殊互操作属性、Symbol、非大写开头属性不被劫持，也不触发 warn
      expect(lucideAny.then).toBeUndefined()
      expect(lucideAny.__esModule).toBeUndefined()
      expect(lucideAny.default).toBeUndefined()
      expect(lucideAny.toJSON).toBeUndefined()
      expect(lucideAny.$$typeof).toBeUndefined()
      expect(lucideAny[Symbol.toStringTag]).toBeUndefined()
      expect(lucideAny[Symbol.iterator]).toBeUndefined()
      expect(lucideAny.nonUppercaseProp).toBeUndefined()
      expect(lucideAny._privateField).toBeUndefined()
      expect(lucideAny['123Invalid']).toBeUndefined()
      expect(warnSpy).toHaveBeenCalledTimes(2)

      // 3) 原型方法与 Promise.resolve 不受影响（无 thenable 陷阱）
      expect(Object.prototype.toString.call(sdk.lucide)).toBe('[object Object]')
      expect(Object.prototype.hasOwnProperty.call(sdk.lucide, 'Send')).toBe(true)
      expect(typeof sdk.lucide.hasOwnProperty).toBe('function')
      await expect(Promise.resolve(sdk.lucide)).resolves.toBe(sdk.lucide)
      expect(warnSpy).toHaveBeenCalledTimes(2)
    })

    it('社区沙箱在已登录态预先经 /api/v1/plugin/assets-sign 换取免 Cookie 签名 URL，并在收到 ready 或签发失败时稳妥处理', async () => {
      const prevToken = useAuthStore.getState().token
      useAuthStore.setState({ token: 'jwt-mobile-webkit-token' })
      const postSpy = vi
        .spyOn(api, 'post')
        .mockResolvedValueOnce({
          success: true,
          data: {
            url: '/api/v1/plugin/assets-signed/tok-xyz/CloudflareSpeedTest/ui/panel.html?v=1.0.0',
          },
        })
        .mockRejectedValueOnce(new Error('404 legacy host'))

      try {
        const { container, unmount } = render(
          <EsmPluginMount
            pluginId="CloudflareSpeedTest"
            trustLevel="community"
            iframeUrl="/api/v1/plugin/assets/CloudflareSpeedTest/ui/panel.html"
            assetsVersion="1.0.0"
          />,
        )

        const iframe = container.querySelector('iframe[data-plugin-iframe="CloudflareSpeedTest"]') as HTMLIFrameElement
        expect(iframe).not.toBeNull()
        await waitFor(() => {
          expect(iframe.getAttribute('src')).toBe(
            '/api/v1/plugin/assets-signed/tok-xyz/CloudflareSpeedTest/ui/panel.html?v=1.0.0',
          )
        })
        expect(postSpy).toHaveBeenCalledWith('plugin/assets-sign', {
          plugin_id: 'CloudflareSpeedTest',
          path: '/api/v1/plugin/assets/CloudflareSpeedTest/ui/panel.html?v=1.0.0',
        })

        // 模拟沙箱发送 ready，即使未触发 iframe onLoad 也能立即消除骨架屏
        const fakeWin = { postMessage: vi.fn() }
        Object.defineProperty(iframe, 'contentWindow', { configurable: true, value: fakeWin })
        window.dispatchEvent(
          new MessageEvent('message', {
            source: fakeWin as unknown as Window,
            data: { channel: MP_PLUGIN_BRIDGE_CHANNEL, version: 1, type: 'ready' },
          }),
        )
        await waitFor(() => {
          expect(screen.queryByTestId('community-iframe-skeleton')).toBeNull()
        })
        unmount()

        // 兼容旧版宿主（assets-sign 失败）自动回退原 /api/v1/plugin/assets/...
        const { container: cFallback } = render(
          <EsmPluginMount
            pluginId="CloudflareSpeedTest"
            trustLevel="community"
            iframeUrl="/api/v1/plugin/assets/CloudflareSpeedTest/ui/panel.html"
            assetsVersion="1.0.0"
          />,
        )
        const iframeFallback = cFallback.querySelector(
          'iframe[data-plugin-iframe="CloudflareSpeedTest"]',
        ) as HTMLIFrameElement
        await waitFor(() => {
          expect(iframeFallback.getAttribute('src')).toBe(
            '/api/v1/plugin/assets/CloudflareSpeedTest/ui/panel.html?v=1.0.0',
          )
        })
      } finally {
        postSpy.mockRestore()
        useAuthStore.setState({ token: prevToken })
      }
    })
  })

  describe('独立插件仓零主程序耦合（非硬编码官方插件 + 自包含样式表）', () => {
    it('未列入硬编码白名单的新官方插件凭借 trustLevel="official" 可自动解析默认 ESM 入口并直挂', async () => {
      expect(OFFICIAL_BUILTIN_PLUGINS.has('FutureOfficialPlugin')).toBe(false)

      const FuturePanel: React.FC<{ pluginId: string }> = ({ pluginId }) => (
        <div data-testid="future-official-panel">Future {pluginId}</div>
      )
      const loader = vi.fn(async (): Promise<EsmModuleExports> => ({
        default: FuturePanel,
      }))

      render(
        <EsmPluginMount
          pluginId="FutureOfficialPlugin"
          trustLevel="official"
          assetsVersion="1.0.0-abc12345"
          moduleLoader={loader}
        />,
      )

      expect(await screen.findByTestId('future-official-panel')).toHaveTextContent('Future FutureOfficialPlugin')
      expect(loader).toHaveBeenCalledWith(
        '/api/v1/plugin/assets/FutureOfficialPlugin/ui/dist/index.mjs?v=1.0.0-abc12345',
      )
    })

    it('resolvePluginEsmUrl 对显式 community 等级强制 Fail-Closed（即使 ID 碰撞历史官方名单）', () => {
      expect(resolvePluginEsmUrl('AutoSignIn', undefined, '1.0.0', 'community')).toBeUndefined()
      expect(resolvePluginEsmUrl('AutoSignIn', 'ui/dist/index.mjs', '1.0.0', 'community')).toBeUndefined()
      expect(resolvePluginEsmUrl('FutureOfficialPlugin', undefined, '1.0.0', 'official')).toBe(
        '/api/v1/plugin/assets/FutureOfficialPlugin/ui/dist/index.mjs?v=1.0.0',
      )
    })

    it('legacy_react 官方插件提供 esmCss 时按宿主样式去重并分层挂载，不覆盖主站 .hidden/xl:flex，卸载时彻底清理', async () => {
      // 模拟主站已加载的 Tailwind v4 样式表（含 AppShell 依赖的 .hidden 与 xl:flex）
      const hostStyle = document.createElement('style')
      hostStyle.textContent = '@layer utilities{.hidden{display:none}.flex{display:flex}@media (width >= 80rem){.xl\\:flex{display:flex}}}'
      document.head.appendChild(hostStyle)

      // 模拟老版本兜底内联样式残留，确认新版正式挂载后会安全清理
      const staleInline = document.createElement('style')
      staleInline.setAttribute('data-mp-plugin-inline-css', 'FutureOfficialPlugin')
      staleInline.textContent = '.stale{}'
      document.head.appendChild(staleInline)

      const pluginCssPayload =
        '@layer utilities{.hidden{display:none}.w-\\[333px\\]{width:333px}@media (width >= 64rem){.lg\\:grid-cols-5{grid-template-columns:repeat(5,minmax(0,1fr))}}}'

      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue(
        new Response(pluginCssPayload, { status: 200, headers: { 'Content-Type': 'text/css' } }),
      )

      try {
        const StyledPanel: React.FC<{ pluginId: string }> = ({ pluginId }) => (
          <div data-testid="styled-legacy-panel">Styled {pluginId}</div>
        )
        const loader = vi.fn(async (): Promise<EsmModuleExports> => ({
          default: StyledPanel,
        }))

        const { unmount, container } = render(
          <EsmPluginMount
            pluginId="FutureOfficialPlugin"
            trustLevel="official"
            esmUrl="ui/dist/index.mjs"
            esmCss="ui/dist/style.css"
            assetsVersion="1.2.0-deadbeef"
            moduleLoader={loader}
          />,
        )

        expect(await screen.findByTestId('styled-legacy-panel')).toBeInTheDocument()
        expect(container.querySelector('[data-mp-plugin-scope="FutureOfficialPlugin"]')).not.toBeNull()

        await waitFor(() => {
          expect(
            document.head.querySelector('style[data-mp-plugin-css="FutureOfficialPlugin"][data-mp-plugin-css-tier="base"]'),
          ).not.toBeNull()
        })

        expect(fetchSpy).toHaveBeenCalledWith(
          '/api/v1/plugin/assets/FutureOfficialPlugin/ui/dist/style.css?v=1.2.0-deadbeef',
          expect.objectContaining({ credentials: 'same-origin' }),
        )

        const baseStyleEl = document.head.querySelector<HTMLStyleElement>(
          'style[data-mp-plugin-css="FutureOfficialPlugin"][data-mp-plugin-css-tier="base"]',
        )!
        const respStyleEl = document.head.querySelector<HTMLStyleElement>(
          'style[data-mp-plugin-css="FutureOfficialPlugin"][data-mp-plugin-css-tier="responsive"]',
        )!

        // 1) 主站已有的 .hidden 已被去重剔除，绝不污染 AppShell 响应式布局
        expect(baseStyleEl.textContent).not.toContain('.hidden')
        // 2) 插件独有基础类 .w-[333px] 保留并前插于主站样式表之前
        expect(baseStyleEl.textContent).toContain('.w-\\[333px\\]')
        expect(
          Boolean(baseStyleEl.compareDocumentPosition(hostStyle) & Node.DOCUMENT_POSITION_FOLLOWING),
        ).toBe(true)
        // 3) 插件独有响应式类 lg:grid-cols-5 追加于主站样式表之后
        expect(respStyleEl).not.toBeNull()
        expect(respStyleEl.textContent).toContain('.lg\\:grid-cols-5')
        expect(
          Boolean(hostStyle.compareDocumentPosition(respStyleEl) & Node.DOCUMENT_POSITION_FOLLOWING),
        ).toBe(true)
        // 4) 残留老兜底内联样式已清理
        expect(document.head.querySelector('style[data-mp-plugin-inline-css="FutureOfficialPlugin"]')).toBeNull()

        unmount()
        expect(document.head.querySelector('style[data-mp-plugin-css="FutureOfficialPlugin"]')).toBeNull()
      } finally {
        fetchSpy.mockRestore()
        hostStyle.remove()
        staleInline.remove()
      }
    })

    it('Light DOM 伴生样式前插时保持全局 @layer 声明顺序、解析转义引号并隔离 @media(hover:hover) 与 @supports 去重', async () => {
      // 模拟真实编译后的多层级 Tailwind v4 宿主样式表（含转义引号、组合器空格与 color-mix @supports）
      const hostStyle = document.createElement('style')
      hostStyle.textContent = [
        '@layer properties{@supports(animation-timeline:scroll()){*,::before,::after{--tw-border-style:solid}}}',
        '@layer theme{:root{--spacing:.25rem}}',
        '@layer base{*,::after,::before{margin:0;padding:0;border:0 solid}}',
        '@layer components{.mp-card{border-radius:12px}}',
        '@layer utilities{',
        '.before\\:content-\\[\\\'\\\'\\]:before{content:""}',
        ':where(.space-y-2 > :not(:last-child)){margin-bottom:.5rem}',
        '@supports (color:color-mix(in lab,red,red)){.border-\\[color-mix\\(in_srgb\\,var\\(--accent-primary\\)_42\\%\\,transparent\\)\\]{border-color:red}}',
        '@media (width >= 40rem){.sm\\:flex{display:flex}}',
        '}',
      ].join('\n')
      document.head.appendChild(hostStyle)

      const pluginCssPayload = [
        '@layer properties{@supports(animation-timeline:scroll()){*,::before,::after{--tw-shadow:0 0 #0000}}}',
        '@layer utilities{',
        ':where(.space-y-2>:not(:last-child)){margin-bottom:.5rem}',
        '.w-\\[377px\\]{width:377px}',
        '@media(hover:hover){.hover\\:bg-plugin:hover{background:red}}',
        '@supports (color:color-mix(in lab,red,red)){.border-\\[color-mix\\(in_srgb\\,var\\(--accent-primary\\)_42\\%\\,transparent\\)\\]{border-color:red}.bg-plugin-mix{background:blue}}',
        '@media(min-width:40rem){.sm\\:flex{display:flex}.sm\\:w-\\[420px\\]{width:420px}}',
        '}',
      ].join('\n')

      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue(
        new Response(pluginCssPayload, { status: 200, headers: { 'Content-Type': 'text/css' } }),
      )

      try {
        const StyledPanel: React.FC<{ pluginId: string }> = ({ pluginId }) => (
          <div data-testid="cascade-guard-panel">Cascade {pluginId}</div>
        )
        const loader = vi.fn(async (): Promise<EsmModuleExports> => ({ default: StyledPanel }))

        const { unmount } = render(
          <EsmPluginMount
            pluginId="CascadeGuardPlugin"
            trustLevel="official"
            esmUrl="ui/dist/index.mjs"
            esmCss="ui/dist/style.css"
            assetsVersion="1.2.3"
            moduleLoader={loader}
          />,
        )

        expect(await screen.findByTestId('cascade-guard-panel')).toBeInTheDocument()
        await waitFor(() => {
          expect(
            document.head.querySelector('style[data-mp-plugin-css="CascadeGuardPlugin"][data-mp-plugin-css-tier="base"]'),
          ).not.toBeNull()
        })

        const baseEl = document.head.querySelector<HTMLStyleElement>(
          'style[data-mp-plugin-css="CascadeGuardPlugin"][data-mp-plugin-css-tier="base"]',
        )!
        const respEl = document.head.querySelector<HTMLStyleElement>(
          'style[data-mp-plugin-css="CascadeGuardPlugin"][data-mp-plugin-css-tier="responsive"]',
        )!

        // 1) 文档顺序首次注册的 @layer 严格维持 properties < theme < base < components < utilities（杜绝 Preflight 压倒 utilities）
        const firstSeenLayers: string[] = []
        const registerLayer = (name: string) => {
          const clean = name.trim()
          if (clean && !firstSeenLayers.includes(clean)) firstSeenLayers.push(clean)
        }
        const styleNodes = Array.from(document.head.querySelectorAll('style'))
        for (const el of styleNodes) {
          const text = el.textContent || ''
          const re = /@layer\s+([^;{]+)\s*([;{])/g
          let match: RegExpExecArray | null
          while ((match = re.exec(text)) !== null) {
            if (match[2] === ';') {
              match[1].split(',').forEach(registerLayer)
            } else {
              registerLayer(match[1])
            }
          }
        }
        expect(firstSeenLayers.indexOf('properties')).toBeGreaterThanOrEqual(0)
        expect(firstSeenLayers.indexOf('properties')).toBeLessThan(firstSeenLayers.indexOf('theme'))
        expect(firstSeenLayers.indexOf('theme')).toBeLessThan(firstSeenLayers.indexOf('base'))
        expect(firstSeenLayers.indexOf('base')).toBeLessThan(firstSeenLayers.indexOf('components'))
        expect(firstSeenLayers.indexOf('components')).toBeLessThan(firstSeenLayers.indexOf('utilities'))

        // 2) baseEl 内 @layer properties 位于 @layer utilities 之前，且包含插件独有 @media(hover:hover) 与 @supports 独有类
        const baseText = baseEl.textContent || ''
        expect(baseText.indexOf('@layer properties{')).toBeGreaterThan(-1)
        expect(baseText.indexOf('@layer properties{')).toBeLessThan(baseText.indexOf('@layer utilities{'))
        expect(baseText).toContain('.w-\\[377px\\]')
        expect(baseText).toContain('@media(hover:hover)')
        expect(baseText).toContain('.bg-plugin-mix')
        // 宿主已存在的 combinator / @supports 规则均被精准去重（尽管宿主样式表前面存在 escaped quotes）
        expect(baseText).not.toContain('space-y-2')
        expect(baseText).not.toContain('accent-primary')

        // 3) respEl 仅包含视口断点下的插件独有类，跳过已在宿主 (width >= 40rem) 定义的 .sm:flex，也不夹带 hover 媒体查询
        const respText = respEl.textContent || ''
        expect(respText).toContain('.sm\\:w-\\[420px\\]')
        expect(respText).not.toContain('.sm\\:flex')
        expect(respText).not.toContain('hover:hover')

        unmount()
      } finally {
        fetchSpy.mockRestore()
        hostStyle.remove()
      }
    })
  })
})
