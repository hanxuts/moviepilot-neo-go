import { useQuery, type QueryClient } from '@tanstack/react-query'
import { api } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'

export const GLOBAL_USER_SYSTEM_QUERY_KEY = ['system', 'global', 'user'] as const

export interface GlobalUserSystemInfo {
  site_authenticated?: boolean
  site_auth_level?: number
  site_auth_primary_site?: string
  site_auth_managed?: boolean
}

export interface SiteAuthGateState {
  /** 是否已从后端拿到明确的站点认证状态字段 */
  known: boolean
  /** 后端是否启用了站点认证门禁 */
  managed: boolean
  /** 当前是否已完成站点认证（Lv.2+） */
  authenticated: boolean
  /** 明确处于「已纳管且尚未完成站点认证」状态（页面展示引导提示的唯一判定条件） */
  unauthenticated: boolean
  authLevel: number
  primarySite: string
  isLoading: boolean
}

function unwrapGlobalUserPayload(raw: unknown): GlobalUserSystemInfo | null {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null
  const obj = raw as Record<string, unknown>
  const inner = obj.data && typeof obj.data === 'object' && !Array.isArray(obj.data)
    ? (obj.data as Record<string, unknown>)
    : obj
  if (typeof inner.site_authenticated !== 'boolean') {
    return null
  }
  return {
    site_authenticated: inner.site_authenticated,
    site_auth_level: typeof inner.site_auth_level === 'number' ? inner.site_auth_level : inner.site_authenticated ? 2 : 1,
    site_auth_primary_site: typeof inner.site_auth_primary_site === 'string' ? inner.site_auth_primary_site : '',
    site_auth_managed: typeof inner.site_auth_managed === 'boolean' ? inner.site_auth_managed : true,
  }
}

/**
 * 全站共享的轻量站点认证状态查询：
 * - 基于所有已登录用户均可访问的 `GET /api/v1/system/global/user`；
 * - 仅在服务端明确返回 `site_authenticated: false` 且 `site_auth_managed !== false` 时判定为未认证，
 *   避免网络异常或旧测试桩下误显提示。
 */
export function useSiteAuthStatus(enabled = true): SiteAuthGateState {
  const token = useAuthStore(s => s.token)
  const user = useAuthStore(s => s.user)
  const shouldFetch = enabled && Boolean(token || user)

  const query = useQuery({
    queryKey: GLOBAL_USER_SYSTEM_QUERY_KEY,
    queryFn: async () => {
      try {
        const res = await api.get<unknown>('system/global/user')
        return unwrapGlobalUserPayload(res)
      } catch {
        return null
      }
    },
    enabled: shouldFetch,
    staleTime: 60_000,
    retry: false,
  })

  const data = query.data
  if (!data || typeof data.site_authenticated !== 'boolean') {
    return {
      known: false,
      managed: false,
      authenticated: true,
      unauthenticated: false,
      authLevel: 1,
      primarySite: '',
      isLoading: query.isLoading,
    }
  }

  const managed = data.site_auth_managed !== false
  const authenticated = Boolean(data.site_authenticated)
  return {
    known: true,
    managed,
    authenticated,
    unauthenticated: managed && !authenticated,
    authLevel: data.site_auth_level ?? (authenticated ? 2 : 1),
    primarySite: data.site_auth_primary_site || '',
    isLoading: query.isLoading,
  }
}

/**
 * 站点认证或复验成功后统一刷新全站关联缓存，使所有页面的未认证提示即时消失。
 */
export function invalidateSiteAuthQueries(queryClient: QueryClient): void {
  void queryClient.invalidateQueries({ queryKey: GLOBAL_USER_SYSTEM_QUERY_KEY })
  void queryClient.invalidateQueries({ queryKey: ['sites', 'auth'] })
  void queryClient.invalidateQueries({ queryKey: ['site', 'auth'] })
  void queryClient.invalidateQueries({ queryKey: ['system', 'setup-wizard'] })
}

/**
 * 判断后端响应载荷或异常消息是否属于「未完成站点认证」拦截。
 */
export function isSiteAuthRequiredSignal(input: unknown): boolean {
  if (!input) return false
  if (typeof input === 'string') {
    return input.includes('站点认证')
  }
  if (input instanceof Error) {
    return input.message.includes('站点认证')
  }
  if (typeof input === 'object') {
    const obj = input as Record<string, unknown>
    if (obj.code === 'site_auth_required') return true
    if (obj.data && typeof obj.data === 'object') {
      const data = obj.data as Record<string, unknown>
      if (data.code === 'site_auth_required') return true
    }
    const msg = typeof obj.message === 'string' ? obj.message : typeof obj.detail === 'string' ? obj.detail : ''
    if (msg.includes('站点认证')) return true
  }
  return false
}
