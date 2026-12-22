import { useCallback, useRef, useState } from 'react'
import { type QueryClient, useQuery, useQueryClient } from '@tanstack/react-query'
import { toast } from '@/design-system'
import { api } from '@/lib/api/client'
import { invalidateSubscribeQueries } from '@/lib/api/queryInvalidation'
import { assertApiSuccess } from '@/lib/api/assertSuccess'
import { stripHtmlToPlainText } from '@/lib/plainText'
import type { MediaItem, SubscribeItem } from '@/lib/api/types'
import { resolveMediaExternalIds } from '@/features/discover/mediaHref'
import { useAuthStore } from '@/stores/authStore'
import { extractSubscribeApprovalPending, showSubscribeApprovalNotice } from './SubscribeApprovalNotice'

/**
 * 持久化于 `/api/v1/user/config/SubscribeOpenEditAfterAdd` 的用户偏好键：
 * 控制在发现/推荐/搜索/详情等页面添加订阅后，是否自动弹出编辑订阅详情弹窗。
 * 默认值为 true（开启），与系统既往行为一致。
 */
export const SUBSCRIBE_OPEN_EDIT_AFTER_ADD_KEY = 'SubscribeOpenEditAfterAdd'
export const SUBSCRIBE_OPEN_EDIT_QUERY_KEY = ['user', 'config', SUBSCRIBE_OPEN_EDIT_AFTER_ADD_KEY] as const
const LOCAL_CACHE_KEY = 'mp-neo-subscribe-open-edit-after-add'

/** 解析 `/api/v1/user/config/...` 信封或原始布尔值；未显式配置时返回 null。 */
export function parseOpenEditAfterAddValue(raw: unknown): boolean | null {
  if (typeof raw === 'boolean') return raw
  if (raw && typeof raw === 'object') {
    const obj = raw as Record<string, unknown>
    if ('data' in obj) {
      const inner = obj.data
      if (typeof inner === 'boolean') return inner
      if (inner && typeof inner === 'object' && 'value' in inner) {
        const val = (inner as Record<string, unknown>).value
        if (typeof val === 'boolean') return val
      }
    }
    if ('value' in obj && typeof obj.value === 'boolean') {
      return obj.value
    }
  }
  return null
}

export function readLocalOpenEditAfterAdd(): boolean | null {
  try {
    const raw = localStorage.getItem(LOCAL_CACHE_KEY)
    if (raw === 'true') return true
    if (raw === 'false') return false
  } catch {
    // 忽略无痕模式或存储受限异常
  }
  return null
}

export function writeLocalOpenEditAfterAdd(enabled: boolean): void {
  try {
    localStorage.setItem(LOCAL_CACHE_KEY, enabled ? 'true' : 'false')
  } catch {
    // 忽略存储受限异常
  }
}

export function clearLocalOpenEditAfterAdd(): void {
  try {
    localStorage.removeItem(LOCAL_CACHE_KEY)
  } catch {
    // 忽略存储受限异常
  }
}

/**
 * 读取「添加订阅后自动弹出编辑详情」用户偏好（超级管理员默认 true；
 * 普通非超管成员统一跳过编辑弹窗，直接按系统默认规则一键提交订阅）。
 */
export function useOpenEditAfterAddSubscribe() {
  const isSuperuser = useAuthStore(s => (s.user ? Boolean(s.user.is_superuser) : true))
  const query = useQuery({
    queryKey: SUBSCRIBE_OPEN_EDIT_QUERY_KEY,
    queryFn: async () => {
      try {
        const res = await api.get<{ success?: boolean; data?: { value?: unknown } }>(
          `user/config/${SUBSCRIBE_OPEN_EDIT_AFTER_ADD_KEY}`,
        )
        const parsed = parseOpenEditAfterAddValue(res)
        if (parsed !== null) {
          writeLocalOpenEditAfterAdd(parsed)
        }
        return parsed
      } catch {
        return null
      }
    },
    enabled: isSuperuser,
    staleTime: 5 * 60_000,
    retry: false,
  })

  // 普通成员强制不弹编辑详情窗，直接按默认参数提交
  if (!isSuperuser) {
    return {
      openEditAfterAdd: false,
      isLoading: false,
      rawValue: false,
    }
  }

  // 服务端明确返回 boolean 时以服务端为准；加载前或未配置时回退本地缓存或默认 true
  const openEditAfterAdd =
    typeof query.data === 'boolean' ? query.data : (readLocalOpenEditAfterAdd() ?? true)

  return {
    openEditAfterAdd,
    isLoading: query.isLoading,
    rawValue: query.data ?? null,
  }
}

/** 持久化「添加订阅后自动弹出编辑详情」并立即同步 React Query 与本地缓存。 */
export async function persistOpenEditAfterAddSubscribe(
  enabled: boolean,
  queryClient?: QueryClient,
): Promise<void> {
  const res = await api.post<{ success?: boolean; message?: string }>(
    `user/config/${SUBSCRIBE_OPEN_EDIT_AFTER_ADD_KEY}`,
    enabled,
  )
  assertApiSuccess(res, '保存「添加订阅后自动弹出编辑详情」配置失败')
  writeLocalOpenEditAfterAdd(enabled)
  if (queryClient) {
    queryClient.setQueryData(SUBSCRIBE_OPEN_EDIT_QUERY_KEY, enabled)
    void queryClient.invalidateQueries({ queryKey: SUBSCRIBE_OPEN_EDIT_QUERY_KEY })
  }
}

function resolveMediaPoster(raw?: string | null): string | undefined {
  const src = (raw || '').trim()
  if (!src) return undefined
  if (src.startsWith('http://') || src.startsWith('https://') || src.startsWith('/api/')) return src
  if (src.startsWith('/')) return `https://image.tmdb.org/t/p/w342${src}`
  return src
}

function resolveMediaDedupKey(media: MediaItem): string {
  const ids = resolveMediaExternalIds(media)
  if (ids.tmdb_id) return `tmdb:${ids.tmdb_id}`
  if (ids.douban_id) return `douban:${ids.douban_id}`
  if (ids.bangumi_id) return `bangumi:${ids.bangumi_id}`
  return `title:${(media.title || media.original_title || '').trim().toLowerCase()}:${media.year || ''}`
}

/** 构造直接一键添加电影订阅的最小完整载荷（默认规则与二级分类填充由后端自动套用）。 */
export function buildQuickMovieSubscribePayload(media: MediaItem): Record<string, unknown> {
  const title = (media.title || media.original_title || '未命名影片').trim()
  const ids = resolveMediaExternalIds(media)
  return {
    name: title,
    year: media.year ? String(media.year).trim() : '',
    type: '电影',
    tmdbid: ids.tmdb_id || undefined,
    imdbid: ids.imdb_id || undefined,
    doubanid: ids.douban_id || undefined,
    bangumiid: ids.bangumi_id || undefined,
    poster: resolveMediaPoster(media.poster_path),
    backdrop: media.backdrop_path || undefined,
    vote: media.vote_average,
    description: stripHtmlToPlainText(media.overview) || undefined,
  }
}

/** 从 `POST /api/v1/subscribe/` 响应中提取新建订阅 ID。 */
export function extractCreatedSubscribeId(res: unknown): number | null {
  if (!res || typeof res !== 'object') return null
  const obj = res as Record<string, unknown>
  const candidates: unknown[] = []
  if (obj.data && typeof obj.data === 'object') {
    candidates.push((obj.data as Record<string, unknown>).id)
  } else {
    candidates.push(obj.data)
  }
  candidates.push(obj.id)
  for (const val of candidates) {
    const n = Number(val)
    if (Number.isInteger(n) && n > 0) return n
  }
  return null
}

/** 按新建订阅 ID 拉取完整订阅对象供自动弹出编辑详情弹窗使用；失败时返回合法兜底对象。 */
export async function fetchCreatedSubscribeForEdit(
  id: number,
  fallback: Omit<SubscribeItem, 'id'>,
): Promise<SubscribeItem> {
  try {
    const res = await api.get<SubscribeItem | { data?: SubscribeItem }>(`subscribe/${id}`)
    const item =
      res && typeof res === 'object' && 'id' in res && typeof (res as SubscribeItem).id === 'number'
        ? (res as SubscribeItem)
        : res && typeof res === 'object' && 'data' in res && (res as { data?: SubscribeItem }).data?.id
          ? (res as { data: SubscribeItem }).data
          : null
    if (item) return item
  } catch {
    // 兜底返回基础订阅字段，保证弹窗可正常打开
  }
  return { ...fallback, id }
}

/**
 * 共享电影一键添加订阅 Hook：
 * 用于「添加订阅后自动弹出编辑详情」关闭时，直接按默认规则提交电影订阅，
 * 内置并发防重锁、失败提示与订阅列表缓存刷新。
 */
export function useQuickMovieSubscribe() {
  const queryClient = useQueryClient()
  const inFlightKeysRef = useRef<Set<string>>(new Set())
  const [submitting, setSubmitting] = useState(false)

  const quickSubscribeMovie = useCallback(
    async (media: MediaItem): Promise<boolean> => {
      const key = resolveMediaDedupKey(media)
      if (inFlightKeysRef.current.has(key)) return false
      inFlightKeysRef.current.add(key)
      setSubmitting(true)
      const displayTitle = (media.title || media.original_title || '影片').trim()
      try {
        const res = await api.post<{ success?: boolean; message?: string; data?: Record<string, unknown> }>(
          'subscribe/',
          buildQuickMovieSubscribePayload(media),
        )
        const pendingApproval = extractSubscribeApprovalPending(res, {
          title: displayTitle,
          year: media.year ? String(media.year).trim() : undefined,
          mediaType: '电影',
        })
        if (pendingApproval) {
          showSubscribeApprovalNotice(pendingApproval)
          void invalidateSubscribeQueries(queryClient)
          return true
        }
        assertApiSuccess(res, '添加订阅失败')
        toast.success(`已添加订阅：${displayTitle}`)
        void invalidateSubscribeQueries(queryClient)
        return true
      } catch (err) {
        toast.error(err instanceof Error ? err.message : '添加订阅失败')
        return false
      } finally {
        inFlightKeysRef.current.delete(key)
        if (inFlightKeysRef.current.size === 0) {
          setSubmitting(false)
        }
      }
    },
    [queryClient],
  )

  return { quickSubscribeMovie, quickSubscribing: submitting }
}
