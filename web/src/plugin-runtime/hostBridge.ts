import React from 'react'
import ReactDOM from 'react-dom'
import * as ReactQuery from '@tanstack/react-query'
import {
  Activity,
  AlertTriangle,
  ArrowLeft,
  ArrowUpRight,
  Calendar,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Clock,
  Cloud,
  Copy,
  Download,
  Edit3,
  ExternalLink,
  Eye,
  File,
  Film,
  Filter,
  FlaskConical,
  Folder,
  Globe,
  HardDrive,
  Info,
  KeyRound,
  Lock,
  Pause,
  Play,
  Plus,
  Power,
  Puzzle,
  RefreshCw,
  RotateCcw,
  Save,
  ScrollText,
  Search,
  Send,
  Settings,
  Shield,
  ShieldAlert,
  ShieldCheck,
  Sparkles,
  Trash2,
  Upload,
  User,
  UserPlus,
  Users,
  Workflow,
  X,
  XCircle,
  Zap,
} from 'lucide-react'
import * as DesignSystem from '@/design-system'
import { api } from '@/lib/api/client'
import { createFetchSSE } from '@/lib/api/sse'
import { useAuthStore } from '@/stores/authStore'
import { useUIStore, type ThemeMode } from '@/stores/uiStore'
import { collectHostDesignTokens } from './designTokens'
import { observePanelViewport, panelViewportHeight } from './panelViewport'

export const pluginIconRegistry = {
  Activity,
  AlertTriangle,
  ArrowLeft,
  ArrowUpRight,
  Calendar,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Clock,
  Cloud,
  Copy,
  Download,
  Edit3,
  ExternalLink,
  Eye,
  File,
  Film,
  Filter,
  FlaskConical,
  Folder,
  Globe,
  HardDrive,
  Info,
  KeyRound,
  Lock,
  Pause,
  Play,
  Plus,
  Power,
  Puzzle,
  RefreshCw,
  RotateCcw,
  Save,
  ScrollText,
  Search,
  Send,
  Settings,
  Shield,
  ShieldAlert,
  ShieldCheck,
  Sparkles,
  Trash2,
  Upload,
  User,
  UserPlus,
  Users,
  Workflow,
  X,
  XCircle,
  Zap,
}

const LUCIDE_ICON_NAME_PATTERN = /^[A-Z][A-Za-z0-9]*$/
const LUCIDE_PASSTHROUGH_PROPS = new Set<string>([
  '__esModule',
  'default',
  'then',
  'toJSON',
  '$$typeof',
])

/**
 * 为插件 SDK 暴露的 lucide 图标表包裹轻量安全 Proxy 兜底：
 * - 已登记图标、Symbol、原型方法、模块互操作与特殊属性及非大写开头属性按原生行为透传；
 * - 未登记的大写开头 Lucide 图标名降级返回兜底图标（默认 Puzzle），且每图标名仅告警一次，
 *   避免插件因单个缺失图标触发 React error #130 整页崩溃。
 */
export function createPluginLucideProxy<T extends Record<string, unknown>>(
  registry: T,
  fallbackIcon: T[keyof T],
): T {
  const warnedMissingIcons = new Set<string>()
  return new Proxy(registry, {
    get(target, prop, receiver) {
      if (
        typeof prop !== 'string' ||
        prop in target ||
        LUCIDE_PASSTHROUGH_PROPS.has(prop) ||
        !LUCIDE_ICON_NAME_PATTERN.test(prop)
      ) {
        return Reflect.get(target, prop, receiver)
      }
      if (!warnedMissingIcons.has(prop)) {
        warnedMissingIcons.add(prop)
        console.warn(
          `[MPPluginSDK] 未登记的 Lucide 图标 "${prop}"，已降级为兜底图标 Puzzle，请补充至 pluginIconRegistry`,
        )
      }
      return fallbackIcon
    },
  })
}

export interface MPPluginSDK {
  version: string
  /** 标识宿主已原生支持按需去重挂载官方插件 ui/dist/style.css，供插件跳过老宿主内联样式兜底 */
  supportsPluginCss: boolean
  React: typeof React
  ReactDOM: typeof ReactDOM
  ReactQuery: typeof ReactQuery
  lucide: typeof pluginIconRegistry
  ui: typeof DesignSystem
  api: typeof api
  createFetchSSE: typeof createFetchSSE
  toast: typeof DesignSystem.toast
  openLogModal: (opts?: { scope?: string; traceId?: string; search?: string }) => void
}

export type PluginTrustLevel = 'official' | 'verified' | 'community'
export type PluginTheme = ThemeMode

export interface PluginToastApi {
  success: (title: string, description?: string) => void
  info: (title: string, description?: string) => void
  warning: (title: string, description?: string) => void
  error: (title: string, description?: string) => void
}

/**
 * 阶段 D1 标准插件挂载上下文（Shadow DOM 的 mount(container, ctx) 与 community iframe postMessage 桥共用同一契约）。
 */
export interface PluginMountContext {
  pluginId: string
  trustLevel: PluginTrustLevel
  portalRoot: HTMLElement | null
  proxyBaseUrl: string
  fetch: (input: string, init?: RequestInit) => Promise<Response>
  signUrl: (path: string) => Promise<string>
  toast: PluginToastApi
  navigate: (to: string) => void
  readonly theme: PluginTheme
  getTheme: () => PluginTheme
  onThemeChange: (listener: (theme: PluginTheme) => void) => () => void
  openLogModal: (opts?: { traceId?: string; search?: string }) => void
}

export const MP_PLUGIN_BRIDGE_CHANNEL = 'mp-plugin-bridge'
export const MP_PLUGIN_BRIDGE_VERSION = 1

export type PluginBridgeMethod = 'fetch' | 'signUrl' | 'toast' | 'navigate' | 'getTheme' | 'getTokens' | 'openLogModal'

export interface PluginBridgeRequestMessage {
  channel: typeof MP_PLUGIN_BRIDGE_CHANNEL
  version?: number
  type: 'request'
  id: string
  method: PluginBridgeMethod
  payload?: Record<string, unknown>
}

export interface PluginBridgeResponseMessage {
  channel: typeof MP_PLUGIN_BRIDGE_CHANNEL
  version: number
  type: 'response'
  id: string
  ok: boolean
  data?: unknown
  error?: string
}

export interface PluginBridgeResizeMessage {
  channel: typeof MP_PLUGIN_BRIDGE_CHANNEL
  version?: number
  type: 'resize'
  height: number
}

export interface PluginBridgeReadyMessage {
  channel: typeof MP_PLUGIN_BRIDGE_CHANNEL
  version?: number
  type: 'ready'
}

export interface PluginBridgeThemeMessage {
  channel: typeof MP_PLUGIN_BRIDGE_CHANNEL
  version: number
  type: 'theme'
  theme: PluginTheme
  colorScheme: PluginTheme
  tokens: Record<string, string>
}

export interface SerializedBridgeFetchResponse {
  status: number
  statusText: string
  ok: boolean
  headers: Record<string, string>
  body: string
  bodyEncoding: 'text' | 'base64'
}

declare global {
  interface Window {
    __MP_PLUGIN_SDK__?: MPPluginSDK
    MoviePilotAPI?: typeof api
  }
}

/**
 * Host Singleton Bridge：保留给 official 官方插件旧 React 直挂协议使用，保持 100% 向下兼容。
 */
export function initHostPluginSDK(): MPPluginSDK {
  if (typeof window === 'undefined') {
    return buildSDK()
  }
  if (!window.__MP_PLUGIN_SDK__) {
    window.__MP_PLUGIN_SDK__ = buildSDK()
  }
  if (!window.MoviePilotAPI) {
    window.MoviePilotAPI = api
  }
  return window.__MP_PLUGIN_SDK__
}

function buildSDK(): MPPluginSDK {
  return {
    version: '2.0.0',
    supportsPluginCss: true,
    React,
    ReactDOM,
    ReactQuery,
    lucide: createPluginLucideProxy(pluginIconRegistry, Puzzle),
    ui: DesignSystem,
    api,
    createFetchSSE,
    toast: DesignSystem.toast,
    openLogModal: opts => useUIStore.getState().openLogModal(opts),
  }
}

export function getPluginProxyBaseUrl(pluginId: string): string {
  return `/api/v1/plugin/proxy/${encodeURIComponent(pluginId)}`
}

/**
 * 将插件发起的相对路径或完整 proxy 路径严格约束在本插件 /api/v1/plugin/proxy/<id> 范围内。
 * 拒绝任何外站 URL、跨插件路径或 .. 路径穿越。
 */
export function resolveScopedProxyUrl(pluginId: string, input: string): string {
  const trimmed = (input || '').trim()
  if (!trimmed) {
    throw new Error('插件请求路径不能为空')
  }
  if (/^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(trimmed) || trimmed.startsWith('//') || trimmed.includes('\\')) {
    throw new Error(`插件请求越界：禁止访问外部或非代理地址 (${trimmed})`)
  }

  const proxyBase = getPluginProxyBaseUrl(pluginId)
  const rawProxyBase = `/api/v1/plugin/proxy/${pluginId}`

  let candidate: string
  if (trimmed === proxyBase || trimmed.startsWith(`${proxyBase}/`) || trimmed.startsWith(`${proxyBase}?`)) {
    candidate = trimmed
  } else if (
    trimmed === rawProxyBase ||
    trimmed.startsWith(`${rawProxyBase}/`) ||
    trimmed.startsWith(`${rawProxyBase}?`)
  ) {
    candidate = `${proxyBase}${trimmed.slice(rawProxyBase.length)}`
  } else if (trimmed.startsWith('/api/')) {
    throw new Error(`插件请求越界：仅允许访问本插件代理前缀 ${proxyBase}`)
  } else {
    const rel = trimmed.replace(/^\/+/, '')
    candidate = `${proxyBase}/${rel}`
  }

  const parsed = new URL(candidate, 'http://mp-plugin-scope.invalid')
  if (parsed.origin !== 'http://mp-plugin-scope.invalid') {
    throw new Error('插件请求越界：非法目标源')
  }
  if (parsed.pathname !== proxyBase && !parsed.pathname.startsWith(`${proxyBase}/`)) {
    throw new Error(`插件请求越界：路径规范化后逃逸出代理前缀 ${proxyBase}`)
  }

  return `${parsed.pathname}${parsed.search}`
}

const MUTATING_HTTP_METHODS = new Set(['POST', 'PUT', 'PATCH', 'DELETE'])

/**
 * 判断 HTTP 方法是否为会改变后端状态的写请求。
 */
export function isPluginMutatingMethod(method?: string): boolean {
  return MUTATING_HTTP_METHODS.has((method || 'GET').trim().toUpperCase())
}

/**
 * 包装宿主 api 客户端，仅在插件写请求（POST/PUT/DELETE/postForm）成功后触发宿主状态刷新。
 */
export function createScopedPluginSdkApi(baseApi: typeof api, onMutated?: () => void): typeof api {
  return {
    get: (...args) => baseApi.get(...args),
    post: async (...args) => {
      const res = await baseApi.post(...args)
      onMutated?.()
      return res
    },
    put: async (...args) => {
      const res = await baseApi.put(...args)
      onMutated?.()
      return res
    },
    delete: async (...args) => {
      const res = await baseApi.delete(...args)
      onMutated?.()
      return res
    },
    postForm: async (...args) => {
      const res = await baseApi.postForm(...args)
      onMutated?.()
      return res
    },
  }
}

/**
 * 构造限定在 /api/v1/plugin/proxy/<id> 前缀内的受限 fetch。
 * 自动附带当前宿主会话令牌，并清除插件试图伪造的 X-MP-* 头。
 */
export function createScopedPluginFetch(
  pluginId: string,
  opts: { onMutated?: () => void } = {},
): (input: string, init?: RequestInit) => Promise<Response> {
  return async (input: string, init?: RequestInit) => {
    const scopedUrl = resolveScopedProxyUrl(pluginId, input)
    const method = (init?.method || 'GET').toUpperCase()
    const headers = new Headers(init?.headers)
    // 防御性清洗插件侧伪造的宿主身份头
    for (const key of Array.from(headers.keys())) {
      if (key.toLowerCase().startsWith('x-mp-')) {
        headers.delete(key)
      }
    }
    const token = useAuthStore.getState().token
    if (token) {
      headers.set('Authorization', `Bearer ${token}`)
    }
    const res = await fetch(scopedUrl, {
      ...init,
      headers,
      credentials: 'same-origin',
    })
    if (res.ok && isPluginMutatingMethod(method)) {
      opts.onMutated?.()
    }
    return res
  }
}

/**
 * 调用宿主 POST /api/v1/plugin/proxy-sign 签发 60s 短时代理访问 URL（用于 <img>、文件下载等无法附带 Bearer 头的场景）。
 */
export async function requestPluginProxySign(pluginId: string, rawPath: string): Promise<string> {
  const scopedUrl = resolveScopedProxyUrl(pluginId, rawPath)
  const proxyBase = getPluginProxyBaseUrl(pluginId)
  const relWithQuery = scopedUrl.slice(proxyBase.length).replace(/^\/+/, '')

  const res = await api.post<Record<string, unknown>>('plugin/proxy-sign', {
    plugin_id: pluginId,
    path: relWithQuery,
  })
  const payload = (res && typeof res === 'object' && 'data' in res && res.data && typeof res.data === 'object'
    ? (res.data as Record<string, unknown>)
    : res) as Record<string, unknown> | null

  if (payload && typeof payload.url === 'string' && payload.url.trim()) {
    return payload.url.trim()
  }
  if (payload && typeof payload.signed_url === 'string' && payload.signed_url.trim()) {
    return payload.signed_url.trim()
  }
  if (payload && typeof payload.sig === 'string' && payload.sig.trim()) {
    const sep = scopedUrl.includes('?') ? '&' : '?'
    return `${scopedUrl}${sep}sig=${encodeURIComponent(payload.sig.trim())}`
  }
  throw new Error('宿主未返回有效的代理签名 URL')
}

function safeNavigate(to: string, routerNavigate?: (path: string) => void) {
  const target = (to || '').trim()
  if (!target.startsWith('/') || target.startsWith('//')) {
    throw new Error('插件仅允许跳转到站内相对路径')
  }
  if (routerNavigate) {
    routerNavigate(target)
    return
  }
  if (typeof window !== 'undefined') {
    window.history.pushState({}, '', target)
    window.dispatchEvent(new PopStateEvent('popstate'))
  }
}

export interface ManagedPluginMountContext {
  ctx: PluginMountContext
  dispose: () => void
}

/**
 * 构建阶段 D1 的标准插件上下文对象（支持 Shadow DOM 与 iframe postMessage 桥）。
 */
export function createPluginMountContext(opts: {
  pluginId: string
  trustLevel: PluginTrustLevel
  portalRoot: HTMLElement | null
  navigate?: (to: string) => void
  onMutated?: () => void
}): ManagedPluginMountContext {
  const { pluginId, trustLevel, portalRoot, navigate: routerNavigate, onMutated } = opts
  const proxyBaseUrl = getPluginProxyBaseUrl(pluginId)
  const scopedFetch = createScopedPluginFetch(pluginId, { onMutated })
  const unsubscribers = new Set<() => void>()

  const ctx: PluginMountContext = {
    pluginId,
    trustLevel,
    portalRoot,
    proxyBaseUrl,
    fetch: scopedFetch,
    signUrl: (path: string) => requestPluginProxySign(pluginId, path),
    toast: {
      success: (title, description) => DesignSystem.toast.success(title, description),
      info: (title, description) => DesignSystem.toast.info(title, description),
      warning: (title, description) => DesignSystem.toast.warning(title, description),
      error: (title, description) => DesignSystem.toast.error(title, description),
    },
    navigate: (to: string) => safeNavigate(to, routerNavigate),
    get theme(): PluginTheme {
      return useUIStore.getState().theme
    },
    getTheme: () => useUIStore.getState().theme,
    onThemeChange: listener => {
      let lastTheme = useUIStore.getState().theme
      const unsub = useUIStore.subscribe(state => {
        if (state.theme !== lastTheme) {
          lastTheme = state.theme
          listener(state.theme)
        }
      })
      const wrapped = () => {
        unsub()
        unsubscribers.delete(wrapped)
      }
      unsubscribers.add(wrapped)
      return wrapped
    },
    openLogModal: logOpts => {
      useUIStore.getState().openLogModal({
        scope: `plugin:${pluginId}`,
        traceId: logOpts?.traceId,
        search: logOpts?.search,
      })
    },
  }

  return {
    ctx,
    dispose: () => {
      for (const unsub of Array.from(unsubscribers)) {
        unsub()
      }
      unsubscribers.clear()
    },
  }
}

function decodeBase64ToBytes(b64: string): Uint8Array {
  const bin = atob(b64)
  const out = new Uint8Array(bin.length)
  for (let i = 0; i < bin.length; i += 1) {
    out[i] = bin.charCodeAt(i)
  }
  return out
}

function encodeBytesToBase64(bytes: Uint8Array): string {
  let bin = ''
  const chunk = 0x8000
  for (let i = 0; i < bytes.length; i += chunk) {
    bin += String.fromCharCode(...bytes.subarray(i, i + chunk))
  }
  return btoa(bin)
}

function isTextualContentType(contentType: string): boolean {
  const lower = contentType.toLowerCase()
  return (
    !lower ||
    lower.startsWith('text/') ||
    lower.includes('application/json') ||
    lower.includes('application/xml') ||
    lower.includes('application/javascript') ||
    lower.includes('+json') ||
    lower.includes('+xml')
  )
}

function clampIframeHeight(height: number): number {
  return Math.max(200, Math.min(4096, Math.ceil(height)))
}

/**
 * 为 community 级沙箱 iframe 挂载 postMessage 受限能力桥。
 * 严格校验 event.source === iframe.contentWindow，确保令牌绝不暴露给沙箱。
 */
export function attachCommunityIframeBridge(
  iframe: HTMLIFrameElement,
  ctx: PluginMountContext,
  options: {
    onReady?: () => void
    onResize?: (height: number) => void
  } = {},
): () => void {
  const postToIframe = (msg: PluginBridgeResponseMessage | PluginBridgeThemeMessage) => {
    try {
      // 无 allow-same-origin 的 sandbox iframe origin 为 "null"，由发送侧绑定到特定 iframe.contentWindow
      iframe.contentWindow?.postMessage(msg, '*')
    } catch {
      // iframe 已被移除时忽略
    }
  }

  const panelTokens = (theme: PluginTheme) => ({
    ...collectHostDesignTokens(theme),
    '--mp-panel-available-height': panelViewportHeight(iframe) + 'px',
  })
  const pushTheme = (theme: PluginTheme) => {
    postToIframe({
      channel: MP_PLUGIN_BRIDGE_CHANNEL,
      version: MP_PLUGIN_BRIDGE_VERSION,
      type: 'theme',
      theme,
      colorScheme: theme,
      tokens: panelTokens(theme),
    })
  }

  const stopViewport = observePanelViewport(iframe, () => pushTheme(ctx.getTheme()))
  const unsubTheme = ctx.onThemeChange(pushTheme)
  let lastTheme = useUIStore.getState().theme
  let lastAccent = useUIStore.getState().accentColor
  const unsubAccent = useUIStore.subscribe(state => {
    const accentChanged = state.accentColor !== lastAccent
    const themeChanged = state.theme !== lastTheme
    lastAccent = state.accentColor
    lastTheme = state.theme
    if (accentChanged && !themeChanged) {
      pushTheme(ctx.getTheme())
    }
  })

  const handleMessage = async (event: MessageEvent) => {
    if (!iframe.contentWindow || event.source !== iframe.contentWindow) {
      return
    }
    const raw = event.data
    if (!raw || typeof raw !== 'object' || (raw as { channel?: unknown }).channel !== MP_PLUGIN_BRIDGE_CHANNEL) {
      return
    }

    const msg = raw as PluginBridgeRequestMessage | PluginBridgeResizeMessage | PluginBridgeReadyMessage

    if (msg.type === 'ready') {
      pushTheme(ctx.getTheme())
      options.onReady?.()
      return
    }

    if (msg.type === 'resize') {
      if (typeof msg.height === 'number' && Number.isFinite(msg.height) && msg.height > 0) {
        options.onResize?.(clampIframeHeight(msg.height))
      }
      return
    }

    if (msg.type !== 'request' || typeof msg.id !== 'string') {
      return
    }

    const reply = (ok: boolean, data?: unknown, error?: string) => {
      postToIframe({
        channel: MP_PLUGIN_BRIDGE_CHANNEL,
        version: MP_PLUGIN_BRIDGE_VERSION,
        type: 'response',
        id: msg.id,
        ok,
        data,
        error,
      })
    }

    try {
      const payload = (msg.payload || {}) as Record<string, unknown>
      switch (msg.method) {
        case 'fetch': {
          const target = typeof payload.path === 'string' ? payload.path : typeof payload.url === 'string' ? payload.url : ''
          const method = typeof payload.method === 'string' ? payload.method.toUpperCase() : 'GET'
          const headersObj =
            payload.headers && typeof payload.headers === 'object' ? (payload.headers as Record<string, string>) : undefined

          let reqBody: BodyInit | undefined
          if (payload.body !== undefined && payload.body !== null && method !== 'GET' && method !== 'HEAD') {
            if (payload.bodyEncoding === 'base64' && typeof payload.body === 'string') {
              const bytes = decodeBase64ToBytes(payload.body)
              reqBody = bytes.buffer.slice(bytes.byteOffset, bytes.byteOffset + bytes.byteLength) as ArrayBuffer
            } else if (typeof payload.body === 'string') {
              reqBody = payload.body
            } else {
              reqBody = JSON.stringify(payload.body)
            }
          }

          const res = await ctx.fetch(target, {
            method,
            headers: headersObj,
            body: reqBody,
          })

          const resHeaders: Record<string, string> = {}
          res.headers.forEach((v, k) => {
            resHeaders[k] = v
          })
          const contentType = res.headers.get('content-type') || ''
          let serialized: SerializedBridgeFetchResponse
          if (isTextualContentType(contentType)) {
            serialized = {
              status: res.status,
              statusText: res.statusText,
              ok: res.ok,
              headers: resHeaders,
              body: await res.text(),
              bodyEncoding: 'text',
            }
          } else {
            const buf = new Uint8Array(await res.arrayBuffer())
            serialized = {
              status: res.status,
              statusText: res.statusText,
              ok: res.ok,
              headers: resHeaders,
              body: encodeBytesToBase64(buf),
              bodyEncoding: 'base64',
            }
          }
          reply(true, serialized)
          return
        }

        case 'signUrl': {
          const path = typeof payload.path === 'string' ? payload.path : ''
          const signedUrl = await ctx.signUrl(path)
          reply(true, { url: signedUrl })
          return
        }

        case 'toast': {
          const level = typeof payload.level === 'string' ? payload.level : 'info'
          const title = typeof payload.title === 'string' ? payload.title : ''
          const description = typeof payload.description === 'string' ? payload.description : undefined
          if (!title) {
            reply(false, undefined, 'toast title 不能为空')
            return
          }
          if (level === 'success') ctx.toast.success(title, description)
          else if (level === 'warning') ctx.toast.warning(title, description)
          else if (level === 'error') ctx.toast.error(title, description)
          else ctx.toast.info(title, description)
          reply(true, { shown: true })
          return
        }

        case 'navigate': {
          const to = typeof payload.to === 'string' ? payload.to : ''
          ctx.navigate(to)
          reply(true, { navigated: true })
          return
        }

        case 'getTheme': {
          const theme = ctx.getTheme()
          reply(true, {
            theme,
            colorScheme: theme,
            tokens: panelTokens(theme),
          })
          return
        }

        case 'getTokens': {
          const theme = ctx.getTheme()
          reply(true, {
            theme,
            colorScheme: theme,
            tokens: panelTokens(theme),
          })
          return
        }

        case 'openLogModal': {
          ctx.openLogModal({
            traceId: typeof payload.traceId === 'string' ? payload.traceId : undefined,
            search: typeof payload.search === 'string' ? payload.search : undefined,
          })
          reply(true, { opened: true })
          return
        }

        default: {
          reply(false, undefined, `不支持的插件桥方法: ${String(msg.method)}`)
        }
      }
    } catch (err) {
      reply(false, undefined, err instanceof Error ? err.message : String(err))
    }
  }

  const handleLoad = () => {
    pushTheme(ctx.getTheme())
  }

  window.addEventListener('message', handleMessage)
  iframe.addEventListener('load', handleLoad)

  return () => {
    window.removeEventListener('message', handleMessage)
    iframe.removeEventListener('load', handleLoad)
    stopViewport()
    unsubTheme()
    unsubAccent()
  }
}
