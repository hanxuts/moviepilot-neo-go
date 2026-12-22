import React, { useCallback, useContext, useEffect, useMemo, useRef, useState } from 'react'
import { QueryClientContext } from '@tanstack/react-query'
import { useInRouterContext, useNavigate } from 'react-router-dom'
import { AlertTriangle, RefreshCw, ScrollText, ShieldAlert } from 'lucide-react'
import { Button, InlineNote, Skeleton, Surface } from '@/design-system'
import { api } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'
import { useUIStore } from '@/stores/uiStore'
import {
  collectHostCssSelectors,
  findFirstHostStyleElement,
  removeInlinePluginStyles,
  splitAndDeduplicatePluginCss,
} from './lightDomCss'
import {
  attachCommunityIframeBridge,
  createPluginMountContext,
  createScopedPluginSdkApi,
  initHostPluginSDK,
  type MPPluginSDK,
  type PluginMountContext,
  type PluginTrustLevel,
} from './hostBridge'
import {
  OFFICIAL_BUILTIN_PLUGINS,
  isAllowedPluginAssetUrl,
  resolvePluginAssetUrl,
  resolvePluginCssUrl,
  resolvePluginEsmUrl,
  resolvePluginIframeUrl,
  type PluginAssetVersionInput,
} from './resolvePluginUrl'

export interface EsmPluginPanelProps {
  pluginId: string
  sdk: MPPluginSDK
}

export type PluginMountCleanup = void | (() => void) | { unmount?: () => void }

export type PluginMountFn = (
  container: HTMLElement,
  ctx: PluginMountContext,
) => PluginMountCleanup | Promise<PluginMountCleanup>

export interface EsmModuleExports {
  mount?: PluginMountFn
  unmount?: (container: HTMLElement) => void
  default?: React.ComponentType<EsmPluginPanelProps> | { mount?: PluginMountFn; unmount?: (container: HTMLElement) => void }
  PluginPanel?: React.ComponentType<EsmPluginPanelProps>
}

export interface EsmPluginMountProps {
  pluginId: string
  esmUrl?: string
  esmCss?: string | string[]
  iframeUrl?: string
  trustLevel?: PluginTrustLevel
  mountProtocol?: 'mount' | 'legacy_react' | 'react' | 'iframe' | 'auto' | string
  /** 显式传入 false 时强制 Fail-Closed 拦截，不发起任何 ESM/iframe 加载请求 */
  uiEsmAuthorized?: boolean
  assetsVersion?: PluginAssetVersionInput
  fallback?: React.ReactNode
  /** 仅测试或自定义加载器注入使用，生产默认使用原生动态 import() */
  moduleLoader?: (url: string) => Promise<EsmModuleExports>
  /** 插件面板写请求成功后的宿主回调 */
  onPluginMutated?: () => void
}

// 官方内置插件列表统一从 resolvePluginUrl.ts 导入，避免多处硬编码漂移

function RouterNavigateBridge({ children }: { children: (nav: (to: string) => void) => React.ReactNode }) {
  const navigate = useNavigate()
  const stableNavigate = useCallback((to: string) => {
    navigate(to)
  }, [navigate])
  return <>{children(stableNavigate)}</>
}

const IFRAME_LOAD_TIMEOUT_MS = 12_000

function openPluginLogs(pluginId: string) {
  useUIStore.getState().openLogModal({ scope: `plugin:${pluginId}` })
}

class PluginErrorBoundary extends React.Component<
  { pluginId: string; onRemount?: () => void; children: React.ReactNode },
  { error: Error | null; remountCount: number; lastPluginId: string }
> {
  state: { error: Error | null; remountCount: number; lastPluginId: string } = {
    error: null,
    remountCount: 0,
    lastPluginId: this.props.pluginId,
  }

  static getDerivedStateFromError(error: Error) {
    return { error }
  }

  static getDerivedStateFromProps(
    nextProps: { pluginId: string },
    prevState: { error: Error | null; remountCount: number; lastPluginId: string },
  ) {
    if (nextProps.pluginId !== prevState.lastPluginId) {
      return { error: null, lastPluginId: nextProps.pluginId }
    }
    return null
  }

  handleRemount = () => {
    this.setState(prev => ({ error: null, remountCount: prev.remountCount + 1 }))
    this.props.onRemount?.()
  }

  render() {
    if (this.state.error) {
      return (
        <Surface padding="md" className="border-[var(--status-err)]/40">
          <div className="flex flex-wrap items-start justify-between gap-3">
            <div className="flex items-start gap-2 text-[var(--status-err)] min-w-0 flex-1">
              <AlertTriangle className="h-4 w-4 mt-0.5 shrink-0" />
              <div className="min-w-0">
                <p className="text-sm font-medium">插件面板运行异常 ({this.props.pluginId})</p>
                <p className="mt-1 text-xs text-[var(--fg-secondary)] font-mono break-all">{this.state.error.message}</p>
              </div>
            </div>
            <div className="flex items-center gap-1.5 shrink-0">
              <Button size="xs" variant="primary" onClick={this.handleRemount}>
                <RefreshCw className="h-3 w-3" />
                重新挂载
              </Button>
              <Button size="xs" variant="secondary" onClick={() => openPluginLogs(this.props.pluginId)}>
                <ScrollText className="h-3 w-3" />
                查看插件日志
              </Button>
            </div>
          </div>
        </Surface>
      )
    }
    return <React.Fragment key={this.state.remountCount}>{this.props.children}</React.Fragment>
  }
}

function resolveEffectiveTrustLevel(pluginId: string, trustLevel?: PluginTrustLevel): PluginTrustLevel {
  if (trustLevel === 'official' || trustLevel === 'verified' || trustLevel === 'community') {
    return trustLevel
  }
  if (OFFICIAL_BUILTIN_PLUGINS.has(pluginId)) {
    return 'official'
  }
  return 'community'
}

export function usesSandboxIframe(pluginId: string, trustLevel?: PluginTrustLevel, mountProtocol?: string): boolean {
  return resolveEffectiveTrustLevel(pluginId, trustLevel) === 'community' || mountProtocol === 'iframe'
}

function extractMountFn(mod: EsmModuleExports): {
  mountFn?: PluginMountFn
  unmountFn?: (container: HTMLElement) => void
} {
  if (typeof mod.mount === 'function') {
    return { mountFn: mod.mount, unmountFn: mod.unmount }
  }
  if (mod.default && typeof mod.default === 'object' && typeof mod.default.mount === 'function') {
    return { mountFn: mod.default.mount, unmountFn: mod.default.unmount ?? mod.unmount }
  }
  return {}
}

function extractLegacyReactComponent(mod: EsmModuleExports): React.ComponentType<EsmPluginPanelProps> | undefined {
  if (typeof mod.default === 'function') {
    return mod.default
  }
  if (typeof mod.PluginPanel === 'function') {
    return mod.PluginPanel
  }
  return undefined
}

function normalizeCssUrls(pluginId: string, esmCss?: string | string[], assetsVersion?: PluginAssetVersionInput): string[] {
  if (!esmCss) return []
  const rawList = Array.isArray(esmCss) ? esmCss : [esmCss]
  const seen = new Set<string>()
  const resolved: string[] = []
  for (const item of rawList) {
    const safeUrl = resolvePluginCssUrl(pluginId, item, assetsVersion)
    if (safeUrl && !seen.has(safeUrl)) {
      seen.add(safeUrl)
      resolved.push(safeUrl)
    }
  }
  return resolved
}

interface MountedLegacyCssEntry {
  baseEl: HTMLStyleElement | null
  respEl: HTMLStyleElement | null
  count: number
}

const legacyPluginCssRegistry = new Map<string, MountedLegacyCssEntry>()
const legacyPluginCssTextCache = new Map<string, Promise<string>>()

function fetchPluginCssText(href: string): Promise<string> {
  const cached = legacyPluginCssTextCache.get(href)
  if (cached) return cached

  const headers: Record<string, string> = { Accept: 'text/css,*/*;q=0.1' }
  const token = useAuthStore.getState().token
  if (token) {
    headers.Authorization = `Bearer ${token}`
  }
  const req = fetch(href, { credentials: 'same-origin', headers })
    .then(async resp => {
      if (!resp.ok) {
        throw new Error(`HTTP ${resp.status}`)
      }
      return resp.text()
    })
    .catch(err => {
      legacyPluginCssTextCache.delete(href)
      throw err
    })
  legacyPluginCssTextCache.set(href, req)
  return req
}

function mountDeduplicatedLegacyCss(pluginId: string, href: string, cssText: string): MountedLegacyCssEntry {
  const hostSelectors = collectHostCssSelectors(document)
  const { baseCss, responsiveCss } = splitAndDeduplicatePluginCss(cssText, hostSelectors)

  let baseEl: HTMLStyleElement | null = null
  if (baseCss.trim()) {
    baseEl = document.createElement('style')
    baseEl.dataset.mpPluginCss = pluginId
    baseEl.dataset.mpPluginCssTier = 'base'
    baseEl.dataset.mpPluginCssHref = href
    baseEl.textContent = baseCss
    const firstHost = findFirstHostStyleElement(document.head)
    if (firstHost) {
      document.head.insertBefore(baseEl, firstHost)
    } else {
      document.head.appendChild(baseEl)
    }
  }

  let respEl: HTMLStyleElement | null = null
  if (responsiveCss.trim()) {
    respEl = document.createElement('style')
    respEl.dataset.mpPluginCss = pluginId
    respEl.dataset.mpPluginCssTier = 'responsive'
    respEl.dataset.mpPluginCssHref = href
    respEl.textContent = responsiveCss
    document.head.appendChild(respEl)
  }

  return { baseEl, respEl, count: 1 }
}

function isLegacyCssEntryConnected(entry: MountedLegacyCssEntry): boolean {
  const baseOk = entry.baseEl === null || entry.baseEl.isConnected
  const respOk = entry.respEl === null || entry.respEl.isConnected
  return baseOk && respOk
}

/**
 * 为公式直挂（legacy_react）官方插件安全挂载自包含伴生样式表（如 ui/dist/style.css）：
 * 拉取后按主站现有选择器去重，再将插件独有基础样式前插主站样式之前、插件独有响应式样式追加至末尾，
 * 彻底杜绝 `.hidden`/`.flex` 等同名工具类覆盖主站 AppShell 侧栏/顶栏响应式布局。
 */
function LegacyOfficialPluginContainer({
  pluginId,
  cssUrls,
  children,
}: {
  pluginId: string
  cssUrls: string[]
  children: React.ReactNode
}) {
  const cssKey = JSON.stringify(cssUrls)

  useEffect(() => {
    if (typeof document === 'undefined' || cssUrls.length === 0) return

    let disposed = false
    const acquired: Array<{ href: string; entry: MountedLegacyCssEntry }> = []

    const releaseAll = () => {
      for (const { href, entry } of acquired) {
        const cur = legacyPluginCssRegistry.get(href)
        if (!cur || cur !== entry) continue
        cur.count -= 1
        if (cur.count <= 0) {
          cur.baseEl?.remove()
          cur.respEl?.remove()
          legacyPluginCssRegistry.delete(href)
        }
      }
      acquired.length = 0
    }

    for (const href of cssUrls) {
      const existing = legacyPluginCssRegistry.get(href)
      if (existing && isLegacyCssEntryConnected(existing)) {
        existing.count += 1
        acquired.push({ href, entry: existing })
        removeInlinePluginStyles(pluginId)
        continue
      }

      void fetchPluginCssText(href)
        .then(cssText => {
          if (disposed) return
          const again = legacyPluginCssRegistry.get(href)
          if (again) {
            if (isLegacyCssEntryConnected(again)) {
              again.count += 1
              acquired.push({ href, entry: again })
              removeInlinePluginStyles(pluginId)
              return
            }
            // 清理半残留节点（仅一侧被外部移除时避免遗留孤立 <style>）
            again.baseEl?.remove()
            again.respEl?.remove()
            legacyPluginCssRegistry.delete(href)
          }
          const mounted = mountDeduplicatedLegacyCss(pluginId, href, cssText)
          legacyPluginCssRegistry.set(href, mounted)
          acquired.push({ href, entry: mounted })
          removeInlinePluginStyles(pluginId)
        })
        .catch(() => {
          // 伴生样式拉取失败不阻塞插件主逻辑渲染，亦不删除已有兜底内联样式
        })
    }

    return () => {
      disposed = true
      releaseAll()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [pluginId, cssKey])

  return (
    <div data-mp-plugin-scope={pluginId} className="w-full min-w-0">
      {children}
    </div>
  )
}

function buildShadowBaseStyleText(theme: string): string {
  return [
    '@layer properties, theme, base, components, utilities;',
    `@layer base { :host { display: block; color: var(--fg-primary); color-scheme: ${theme}; } *, *::before, *::after { box-sizing: border-box; border-color: var(--border-hairline); } }`,
  ].join('\n')
}

function ShadowDomPluginContainer({
  pluginId,
  trustLevel,
  mountFn,
  unmountFn,
  cssUrls,
  navigate,
  onPluginMutated,
}: {
  pluginId: string
  trustLevel: 'official' | 'verified'
  mountFn: PluginMountFn
  unmountFn?: (container: HTMLElement) => void
  cssUrls: string[]
  navigate?: (to: string) => void
  onPluginMutated?: () => void
}) {
  const hostRef = useRef<HTMLDivElement | null>(null)
  const navigateRef = useRef(navigate)
  const onPluginMutatedRef = useRef(onPluginMutated)
  const hasNavigate = Boolean(navigate)
  const [mountError, setMountError] = useState<string | null>(null)
  const [mountNonce, setMountNonce] = useState(0)

  const cssUrlsKey = JSON.stringify(cssUrls)

  useEffect(() => {
    navigateRef.current = navigate
  }, [navigate])

  useEffect(() => {
    onPluginMutatedRef.current = onPluginMutated
  }, [onPluginMutated])

  useEffect(() => {
    const hostEl = hostRef.current
    if (!hostEl) return

    let disposed = false
    let returnedCleanup: PluginMountCleanup = undefined

    removeInlinePluginStyles(pluginId)

    const shadowRoot = hostEl.shadowRoot ?? hostEl.attachShadow({ mode: 'open' })
    shadowRoot.replaceChildren()

    const initialTheme = useUIStore.getState().theme
    hostEl.dataset.theme = initialTheme

    const baseStyle = document.createElement('style')
    baseStyle.textContent = buildShadowBaseStyleText(initialTheme)
    shadowRoot.appendChild(baseStyle)

    for (const href of cssUrls) {
      const link = document.createElement('link')
      link.rel = 'stylesheet'
      link.href = href
      shadowRoot.appendChild(link)
    }

    const rootEl = document.createElement('div')
    rootEl.className = 'mp-plugin-root'
    rootEl.dataset.theme = initialTheme
    rootEl.dataset.mpPluginRoot = 'true'

    const portalRoot = document.createElement('div')
    portalRoot.className = 'mp-plugin-portal-root'
    portalRoot.dataset.theme = initialTheme
    portalRoot.dataset.mpPortalRoot = 'true'

    shadowRoot.appendChild(rootEl)
    shadowRoot.appendChild(portalRoot)

    const managed = createPluginMountContext({
      pluginId,
      trustLevel,
      portalRoot,
      navigate: hasNavigate ? to => navigateRef.current?.(to) : undefined,
      onMutated: () => onPluginMutatedRef.current?.(),
    })

    const unsubHostTheme = managed.ctx.onThemeChange(nextTheme => {
      hostEl.dataset.theme = nextTheme
      rootEl.dataset.theme = nextTheme
      portalRoot.dataset.theme = nextTheme
      baseStyle.textContent = buildShadowBaseStyleText(nextTheme)
    })

    setMountError(null)
    Promise.resolve()
      .then(() => mountFn(rootEl, managed.ctx))
      .then(cleanup => {
        if (disposed) {
          if (typeof cleanup === 'function') cleanup()
          else if (cleanup && typeof cleanup.unmount === 'function') cleanup.unmount()
          return
        }
        returnedCleanup = cleanup
      })
      .catch(err => {
        if (!disposed) {
          setMountError(err instanceof Error ? err.message : String(err))
        }
      })

    return () => {
      disposed = true
      try {
        if (typeof returnedCleanup === 'function') {
          returnedCleanup()
        } else if (returnedCleanup && typeof returnedCleanup.unmount === 'function') {
          returnedCleanup.unmount()
        } else if (typeof unmountFn === 'function') {
          unmountFn(rootEl)
        }
      } catch {
        // 卸载清理报错不影响宿主页面继续使用
      }
      unsubHostTheme()
      managed.dispose()
      shadowRoot.replaceChildren()
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [pluginId, trustLevel, mountFn, unmountFn, cssUrlsKey, hasNavigate, mountNonce])

  const handleRemount = () => {
    setMountError(null)
    setMountNonce(n => n + 1)
  }

  return (
    <div className="w-full min-w-0 space-y-3">
      {mountError && (
        <Surface padding="md" className="border-[var(--status-err)]/40">
          <div className="flex flex-wrap items-start justify-between gap-3">
            <div className="flex items-start gap-2 text-[var(--status-err)] min-w-0 flex-1">
              <AlertTriangle className="h-4 w-4 mt-0.5 shrink-0" />
              <div className="min-w-0">
                <p className="text-sm font-medium">插件 Shadow DOM 挂载失败 ({pluginId})</p>
                <p className="mt-1 text-xs text-[var(--fg-secondary)] font-mono break-all">{mountError}</p>
              </div>
            </div>
            <div className="flex items-center gap-1.5 shrink-0">
              <Button size="xs" variant="primary" onClick={handleRemount}>
                <RefreshCw className="h-3 w-3" />
                重新挂载
              </Button>
              <Button size="xs" variant="secondary" onClick={() => openPluginLogs(pluginId)}>
                <ScrollText className="h-3 w-3" />
                查看插件日志
              </Button>
            </div>
          </div>
        </Surface>
      )}
      <div
        ref={hostRef}
        data-plugin-shadow-host={pluginId}
        className={mountError ? 'hidden' : 'w-full min-w-0'}
      />
    </div>
  )
}

function CommunityIframeMount({
  pluginId,
  iframeSrc,
  navigate,
  onPluginMutated,
}: {
  pluginId: string
  iframeSrc: string
  navigate?: (to: string) => void
  onPluginMutated?: () => void
}) {
  const iframeRef = useRef<HTMLIFrameElement | null>(null)
  const navigateRef = useRef(navigate)
  const onPluginMutatedRef = useRef(onPluginMutated)
  const hasNavigate = Boolean(navigate)
  const [height, setHeight] = useState(420)

  useEffect(() => {
    navigateRef.current = navigate
  }, [navigate])

  useEffect(() => {
    onPluginMutatedRef.current = onPluginMutated
  }, [onPluginMutated])
  const [reloadNonce, setReloadNonce] = useState(0)
  const [iframeLoaded, setIframeLoaded] = useState(false)
  const [loadTimedOut, setLoadTimedOut] = useState(false)

  const effectiveSrc = useMemo(() => {
    if (reloadNonce === 0) return iframeSrc
    return `${iframeSrc}${iframeSrc.includes('?') ? '&' : '?'}reload=${reloadNonce}`
  }, [iframeSrc, reloadNonce])

  const authToken = useAuthStore(s => s.token)
  // 当存在登录态 Bearer JWT 时，预先经 POST /api/v1/plugin/assets-sign 换取免 Cookie、免 302 的直达签名 URL，
  // 彻底避免 iOS Safari / WebKit ITP 对无 allow-same-origin 沙箱 iframe 剥离 Cookie 或 PWA SW 处理 302 挂起。
  const [resolvedSrc, setResolvedSrc] = useState<string | undefined>(() =>
    authToken ? undefined : effectiveSrc,
  )

  useEffect(() => {
    let cancelled = false
    setIframeLoaded(false)
    setLoadTimedOut(false)
    const timer = window.setTimeout(() => {
      setLoadTimedOut(true)
    }, IFRAME_LOAD_TIMEOUT_MS)

    if (!authToken) {
      setResolvedSrc(effectiveSrc)
    } else {
      setResolvedSrc(undefined)
      void api
        .post<{ success?: boolean; data?: { url?: string }; url?: string }>('plugin/assets-sign', {
          plugin_id: pluginId,
          path: effectiveSrc,
        })
        .then(res => {
          if (cancelled) return
          const signed = (res?.data?.url || res?.url || '').trim()
          if (signed.startsWith('/api/v1/plugin/assets-signed/')) {
            setResolvedSrc(signed)
            return
          }
          setResolvedSrc(effectiveSrc)
        })
        .catch(() => {
          if (!cancelled) {
            setResolvedSrc(effectiveSrc)
          }
        })
    }

    return () => {
      cancelled = true
      window.clearTimeout(timer)
    }
  }, [pluginId, effectiveSrc, authToken])

  useEffect(() => {
    const iframe = iframeRef.current
    if (!iframe) return

    const managed = createPluginMountContext({
      pluginId,
      trustLevel: 'community',
      portalRoot: null,
      navigate: hasNavigate ? to => navigateRef.current?.(to) : undefined,
      onMutated: () => onPluginMutatedRef.current?.(),
    })

    const detach = attachCommunityIframeBridge(iframe, managed.ctx, {
      onReady: () => {
        setIframeLoaded(true)
        setLoadTimedOut(false)
      },
      onResize: nextHeight => {
        setHeight(nextHeight)
        setIframeLoaded(true)
        setLoadTimedOut(false)
      },
    })

    return () => {
      detach()
      managed.dispose()
    }
  }, [pluginId, effectiveSrc, hasNavigate])

  const handleReload = () => {
    setIframeLoaded(false)
    setLoadTimedOut(false)
    setReloadNonce(n => n + 1)
  }

  return (
    <div className="w-full min-w-0 space-y-3">
      {loadTimedOut && !iframeLoaded && (
        <InlineNote tone="warn" icon={<AlertTriangle className="h-4 w-4 shrink-0 mt-0.5" />}>
          <div className="flex flex-wrap items-center justify-between gap-2 w-full">
            <span>沙箱插件面板加载超时，可能前端资源缺失或插件初始化阻塞。</span>
            <div className="flex items-center gap-1.5 shrink-0">
              <Button size="xs" variant="primary" onClick={handleReload}>
                <RefreshCw className="h-3 w-3" />
                重新挂载
              </Button>
              <Button size="xs" variant="secondary" onClick={() => openPluginLogs(pluginId)}>
                <ScrollText className="h-3 w-3" />
                查看插件日志
              </Button>
            </div>
          </div>
        </InlineNote>
      )}

      <div className="relative w-full min-w-0 overflow-hidden rounded-xl border border-[var(--border-hairline)] bg-[var(--bg-surface)]">
        {!iframeLoaded && (
          <div
            data-testid="community-iframe-skeleton"
            className="absolute inset-0 z-10 p-4 space-y-3 bg-[var(--bg-surface)] pointer-events-none"
          >
            <Skeleton className="h-6 w-44" />
            <Skeleton className="h-28 w-full" />
            <Skeleton className="h-20 w-full" />
          </div>
        )}
        <iframe
          key={reloadNonce}
          ref={iframeRef}
          title={`${pluginId} 社区插件沙箱面板`}
          src={resolvedSrc}
          // 安全硬约束：严禁添加 allow-same-origin，确保社区插件无法读取主站 localStorage 中的 JWT
          sandbox="allow-scripts allow-forms"
          referrerPolicy="no-referrer"
          data-plugin-iframe={pluginId}
          onLoad={() => {
            if (!resolvedSrc) return
            setIframeLoaded(true)
            setLoadTimedOut(false)
          }}
          style={{ width: '100%', height: `${height}px`, border: 0, display: 'block' }}
        />
      </div>
    </div>
  )
}

function SecurityBlockedCard({ pluginId, rawUrl }: { pluginId: string; rawUrl: string }) {
  return (
    <Surface padding="md" className="border-[var(--status-err)]/40">
      <div className="flex items-start gap-2 text-[var(--status-err)]">
        <ShieldAlert className="h-4 w-4 mt-0.5 shrink-0" />
        <div className="min-w-0">
          <p className="text-sm font-medium">已拦截非本地插件资产地址 ({pluginId})</p>
          <p className="mt-1 text-xs text-[var(--fg-secondary)]">
            仅允许加载宿主已安装并校验的 <code className="font-mono">/api/v1/plugin/assets/{pluginId}/...</code> 静态资源，已拒绝远程或越界入口：
          </p>
          <p className="mt-1 text-xs text-[var(--fg-muted)] font-mono break-all">{rawUrl}</p>
        </div>
      </div>
    </Surface>
  )
}

function CommunityMissingHtmlEntryCard({ pluginId, rawEntry }: { pluginId: string; rawEntry?: string }) {
  return (
    <Surface padding="md" className="border-[var(--status-warn)]/40">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="flex items-start gap-2 min-w-0 flex-1">
          <AlertTriangle className="h-4 w-4 mt-0.5 shrink-0 text-[var(--status-warn)]" />
          <div className="min-w-0">
            <p className="text-sm font-medium text-[var(--fg-primary)]">
              社区沙箱模式缺少 HTML 入口 ({pluginId})
            </p>
            <p className="mt-1 text-xs text-[var(--fg-secondary)]">
              沙箱 iframe 隔离模式需要插件提供有效的 HTML 入口（<code className="font-mono">iframe_entry</code> 或{' '}
              <code className="font-mono">ui/index.html</code>），当前仅检测到非 HTML 入口。出于安全隔离约束，宿主不会降级在主站上下文中执行该脚本。
            </p>
            {rawEntry && (
              <p className="mt-1 text-xs text-[var(--fg-muted)] font-mono break-all">{rawEntry}</p>
            )}
          </div>
        </div>
        <Button size="xs" variant="secondary" onClick={() => openPluginLogs(pluginId)} className="shrink-0">
          <ScrollText className="h-3 w-3" />
          查看插件日志
        </Button>
      </div>
    </Surface>
  )
}

function EsmPluginMountInner({
  pluginId,
  esmUrl,
  esmCss,
  iframeUrl,
  trustLevel,
  mountProtocol,
  uiEsmAuthorized,
  assetsVersion,
  fallback,
  moduleLoader,
  navigate,
  onPluginMutated,
}: EsmPluginMountProps & { navigate?: (to: string) => void }) {
  const queryClient = useContext(QueryClientContext)
  const onPluginMutatedRef = useRef(onPluginMutated)
  const mutationTimerRef = useRef<number | null>(null)

  useEffect(() => {
    onPluginMutatedRef.current = onPluginMutated
  }, [onPluginMutated])

  useEffect(() => {
    return () => {
      if (mutationTimerRef.current !== null) {
        window.clearTimeout(mutationTimerRef.current)
        mutationTimerRef.current = null
      }
    }
  }, [pluginId])

  const notifyPluginMutated = useCallback(() => {
    if (mutationTimerRef.current !== null) {
      window.clearTimeout(mutationTimerRef.current)
    }
    mutationTimerRef.current = window.setTimeout(() => {
      mutationTimerRef.current = null
      onPluginMutatedRef.current?.()
      if (queryClient) {
        void queryClient.invalidateQueries({ queryKey: ['plugin', 'detail', pluginId] })
        void queryClient.invalidateQueries({ queryKey: ['plugin', 'installed'] })
        void queryClient.invalidateQueries({ queryKey: ['plugin', pluginId] })
      }
    }, 40)
  }, [pluginId, queryClient])

  const effectiveTrust = resolveEffectiveTrustLevel(pluginId, trustLevel)
  const useSandboxIframe = usesSandboxIframe(pluginId, trustLevel, mountProtocol)

  useEffect(() => {
    if (effectiveTrust === 'community' && mountProtocol && mountProtocol !== 'iframe') {
      console.warn(
        `[PluginMount] community 插件 ${pluginId} 将强制使用沙箱 iframe，忽略声明的 mount_protocol=${mountProtocol}`,
      )
    }
  }, [pluginId, effectiveTrust, mountProtocol])

  const trimmedIframeUrl = (iframeUrl || '').trim()
  const trimmedEsmUrl = (esmUrl || '').trim()
  const rawRequestedUrl = useSandboxIframe ? trimmedIframeUrl || trimmedEsmUrl : trimmedEsmUrl
  const resolvedIframeUrl = useMemo(
    () => (useSandboxIframe ? resolvePluginIframeUrl(pluginId, trimmedIframeUrl || trimmedEsmUrl || undefined, assetsVersion) : undefined),
    [useSandboxIframe, pluginId, trimmedIframeUrl, trimmedEsmUrl, assetsVersion],
  )
  const resolvedEsmUrl = useMemo(
    () => (!useSandboxIframe ? resolvePluginEsmUrl(pluginId, esmUrl, assetsVersion, effectiveTrust) : undefined),
    [useSandboxIframe, pluginId, esmUrl, assetsVersion, effectiveTrust],
  )
  const resolvedCssUrls = useMemo(
    () => normalizeCssUrls(pluginId, esmCss, assetsVersion),
    [pluginId, esmCss, assetsVersion],
  )

  // 显式传入了远程或越界地址时立即安全拦截，绝不回退加载或发起 import()
  const blockedUrl = useMemo(() => {
    if (!rawRequestedUrl) return null
    if (useSandboxIframe) {
      if (trimmedIframeUrl && !resolvePluginAssetUrl(pluginId, trimmedIframeUrl, assetsVersion)) {
        return trimmedIframeUrl
      }
      if (!trimmedIframeUrl && trimmedEsmUrl && !resolvePluginAssetUrl(pluginId, trimmedEsmUrl, assetsVersion)) {
        return trimmedEsmUrl
      }
      return null
    }
    return !resolvedEsmUrl ? rawRequestedUrl : null
  }, [rawRequestedUrl, useSandboxIframe, trimmedIframeUrl, trimmedEsmUrl, pluginId, assetsVersion, resolvedEsmUrl])

  const [loadedMod, setLoadedMod] = useState<{
    mountFn?: PluginMountFn
    unmountFn?: (container: HTMLElement) => void
    legacyComponent?: React.ComponentType<EsmPluginPanelProps>
  } | null>(null)
  const permissionBlocked = uiEsmAuthorized === false
  const [loading, setLoading] = useState(Boolean(!permissionBlocked && !useSandboxIframe && resolvedEsmUrl && !blockedUrl))
  const [failed, setFailed] = useState<string | null>(null)
  const [reloadNonce, setReloadNonce] = useState(0)

  const baseSdk = effectiveTrust === 'official' ? initHostPluginSDK() : undefined
  const sdk = useMemo(() => {
    if (!baseSdk) return undefined
    return {
      ...baseSdk,
      api: createScopedPluginSdkApi(baseSdk.api, notifyPluginMutated),
    }
  }, [baseSdk, notifyPluginMutated])

  useEffect(() => {
    if (permissionBlocked || useSandboxIframe || blockedUrl || !resolvedEsmUrl) {
      setLoadedMod(null)
      setFailed(null)
      setLoading(false)
      return
    }
    if (!isAllowedPluginAssetUrl(pluginId, resolvedEsmUrl)) {
      setLoadedMod(null)
      setFailed(`非法的插件资产路径: ${resolvedEsmUrl}`)
      setLoading(false)
      return
    }

    let active = true
    setLoading(true)
    setFailed(null)
    setLoadedMod(null)

    const targetUrl =
      reloadNonce > 0 ? `${resolvedEsmUrl}${resolvedEsmUrl.includes('?') ? '&' : '?'}reload=${reloadNonce}` : resolvedEsmUrl

    const loadPromise = moduleLoader
      ? moduleLoader(targetUrl)
      : (import(/* @vite-ignore */ targetUrl) as Promise<EsmModuleExports>)

    loadPromise
      .then((mod: EsmModuleExports) => {
        if (!active) return
        const { mountFn, unmountFn } = extractMountFn(mod)
        if (mountFn) {
          setLoadedMod({ mountFn, unmountFn })
          setLoading(false)
          return
        }
        const LegacyComp = extractLegacyReactComponent(mod)
        if (LegacyComp && effectiveTrust === 'official') {
          setLoadedMod({ legacyComponent: LegacyComp })
          setLoading(false)
          return
        }
        if (LegacyComp && effectiveTrust !== 'official') {
          throw new Error('verified 级插件必须导出标准 mount(container, ctx) 函数，不允许直挂宿主 React 上下文')
        }
        throw new Error('插件 ESM 模块未导出 mount(container, ctx) 或兼容组件')
      })
      .catch(err => {
        if (!active) return
        setFailed(err instanceof Error ? err.message : String(err))
        setLoading(false)
      })

    return () => {
      active = false
    }
  }, [permissionBlocked, useSandboxIframe, blockedUrl, resolvedEsmUrl, pluginId, effectiveTrust, reloadNonce, moduleLoader])

  if (permissionBlocked) {
    if (fallback) {
      return <>{fallback}</>
    }
    return (
      <InlineNote tone="warn" icon={<ShieldAlert className="h-4 w-4 shrink-0 mt-0.5" />}>
        插件 {pluginId} 未获得高危权限 <code className="font-mono">ui:esm</code> 授权，已安全拦截自定义前端代码加载。
      </InlineNote>
    )
  }

  if (blockedUrl) {
    return <SecurityBlockedCard pluginId={pluginId} rawUrl={blockedUrl} />
  }

  if (useSandboxIframe) {
    if (!resolvedIframeUrl) {
      return <CommunityMissingHtmlEntryCard pluginId={pluginId} rawEntry={rawRequestedUrl || undefined} />
    }
    return <CommunityIframeMount pluginId={pluginId} iframeSrc={resolvedIframeUrl} navigate={navigate} onPluginMutated={notifyPluginMutated} />
  }

  if (loading) {
    return (
      <Surface padding="md" className="space-y-3">
        <Skeleton className="h-6 w-48" />
        <Skeleton className="h-32 w-full" />
      </Surface>
    )
  }

  if (loadedMod?.mountFn) {
    return (
      <PluginErrorBoundary key={pluginId} pluginId={pluginId} onRemount={() => setReloadNonce(n => n + 1)}>
        <ShadowDomPluginContainer
          pluginId={pluginId}
          trustLevel={effectiveTrust === 'official' ? 'official' : 'verified'}
          mountFn={loadedMod.mountFn}
          unmountFn={loadedMod.unmountFn}
          cssUrls={resolvedCssUrls}
          navigate={navigate}
          onPluginMutated={notifyPluginMutated}
        />
      </PluginErrorBoundary>
    )
  }

  if (loadedMod?.legacyComponent && sdk) {
    const LegacyComp = loadedMod.legacyComponent
    return (
      <PluginErrorBoundary key={pluginId} pluginId={pluginId} onRemount={() => setReloadNonce(n => n + 1)}>
        <LegacyOfficialPluginContainer pluginId={pluginId} cssUrls={resolvedCssUrls}>
          <LegacyComp pluginId={pluginId} sdk={sdk} />
        </LegacyOfficialPluginContainer>
      </PluginErrorBoundary>
    )
  }

  if (fallback) {
    return (
      <PluginErrorBoundary key={pluginId} pluginId={pluginId}>
        {fallback}
      </PluginErrorBoundary>
    )
  }

  return (
    <Surface padding="md" className="flex flex-wrap items-center justify-between gap-4">
      <div className="min-w-0 flex-1">
        <p className="text-sm font-medium text-[var(--fg-primary)]">未加载到插件 ESM 面板</p>
        <p className="mt-0.5 text-xs text-[var(--fg-muted)] font-mono break-all">
          {failed || resolvedEsmUrl || '未提供资产路径'}
        </p>
      </div>
      <div className="flex items-center gap-1.5 shrink-0">
        <Button size="sm" variant="outline" onClick={() => setReloadNonce(n => n + 1)}>
          <RefreshCw className="h-3.5 w-3.5" />
          重新挂载
        </Button>
        <Button size="sm" variant="secondary" onClick={() => openPluginLogs(pluginId)}>
          <ScrollText className="h-3.5 w-3.5" />
          查看插件日志
        </Button>
      </div>
    </Surface>
  )
}

/**
 * 阶段 D1：按信任等级分流的插件前端挂载器。
 * - official / verified：Shadow DOM（open）+ 自动注入 esm_css + portalRoot + 受限 fetch/signUrl + data-theme 同步（official 向下兼容旧 React 直挂）。
 * - community：无 allow-same-origin 的 sandbox iframe + postMessage 受限能力桥 + ResizeObserver 高度自适应。
 */
export function EsmPluginMount(props: EsmPluginMountProps) {
  const inRouter = useInRouterContext()
  if (inRouter) {
    return (
      <RouterNavigateBridge>
        {navigate => <EsmPluginMountInner {...props} navigate={navigate} />}
      </RouterNavigateBridge>
    )
  }
  return <EsmPluginMountInner {...props} />
}
