import { QueryClient } from '@tanstack/react-query'
import { ApiError } from '@/lib/api/client'

function extractHttpStatus(error: unknown): number | null {
  if (error instanceof ApiError && Number.isFinite(error.status)) {
    return error.status
  }
  if (error && typeof error === 'object') {
    const obj = error as { status?: unknown; response?: { status?: unknown } }
    if (typeof obj.status === 'number' && Number.isFinite(obj.status)) {
      return obj.status
    }
    if (typeof obj.response?.status === 'number' && Number.isFinite(obj.response.status)) {
      return obj.response.status
    }
  }
  return null
}

/**
 * 全局查询重试判定：对确定性 4xx（400/401/403/404/405/422 等，排除 408 超时与 429 限流）不盲目重试，
 * 避免不存在的媒体/插件页重复报错并延迟错误态呈现；网络错误与 5xx/408/429 保留最多 1 次重试。
 */
export function shouldRetryQuery(failureCount: number, error: unknown): boolean {
  if (failureCount >= 1) return false
  const status = extractHttpStatus(error)
  if (status !== null && status >= 400 && status < 500 && status !== 408 && status !== 429) {
    return false
  }
  return true
}

export const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 15_000,
      gcTime: 5 * 60_000,
      retry: shouldRetryQuery,
      refetchOnWindowFocus: false,
    },
    mutations: {
      retry: 0,
    },
  },
})
