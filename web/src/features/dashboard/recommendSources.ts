import type { LibraryRecommendSource, MediaItem } from '@/lib/api/types'
import { buildMediaDetailHref, resolveMediaExternalIds } from '@/features/discover/mediaHref'

export type RecommendPlatformKey =
  | 'library'
  | 'tmdb'
  | 'douban'
  | 'bangumi'
  | 'anilist'
  | 'bilibili'
  | 'tencentvideo'
  | 'mangguo'

export type LibraryRecommendOrder = 'recent' | 'random'

export const DEFAULT_LIBRARY_RECOMMEND_ORDER: LibraryRecommendOrder = 'recent'
export const LIBRARY_ALL_SOURCE_ID = 'library:all'
export const RECOMMEND_LIBRARY_ORDER_STORAGE_KEY = 'mp-neo-dashboard-recommend-library-order'

export interface DashboardRecommendSource {
  /** 稳定唯一标识（用于持久化与 QueryKey；历史 5 项严格保持原路径不变以兼容老缓存） */
  id: string
  /** 平台分组键（同时作为 buildMediaDetailHref 的 fallbackSource） */
  platform: RecommendPlatformKey
  /** 平台显示名 */
  platformLabel: string
  /** 分组菜单内紧凑短名称 */
  shortLabel: string
  /** 触发按钮与来源角标完整名称 */
  label: string
  /** 后端请求路径（不含 query string） */
  apiPath: string
  /** 后端请求查询参数 */
  apiParams?: Record<string, string | number | boolean>
  /** buildMediaDetailHref 回退来源标识 */
  fallbackSource: RecommendPlatformKey
  /** 当条目缺 type 字段时的回退类型 */
  fallbackType?: '电影' | '电视剧'
}

export interface DashboardRecommendPlatformGroup {
  platform: RecommendPlatformKey
  label: string
  sources: DashboardRecommendSource[]
}

export interface DashboardRecommendSlideItem extends MediaItem {
  _sourceId?: string
  _sourceLabel?: string
  _platformLabel?: string
  _fallbackSource?: RecommendPlatformKey
  _fallbackType?: '电影' | '电视剧'
}

export const RECOMMEND_SOURCE_STORAGE_KEY = 'mp-neo-dashboard-recommend-source'
export const RECOMMEND_SOURCE_REMOTE_CONFIG_KEY = 'DashboardRecommendSources'
export const MAX_RECOMMEND_SOURCES = 6
export const SINGLE_SOURCE_MAX_SLIDES = 5
export const MULTI_SOURCE_MAX_SLIDES = 8

export const DASHBOARD_RECOMMEND_SOURCES: readonly DashboardRecommendSource[] = [
  // ── TheMovieDb ──
  {
    id: 'recommend/tmdb_trending',
    platform: 'tmdb',
    platformLabel: 'TheMovieDb',
    shortLabel: '热门趋势',
    label: '热门趋势',
    apiPath: 'recommend/tmdb_trending',
    fallbackSource: 'tmdb',
  },
  {
    id: 'recommend/tmdb_movies',
    platform: 'tmdb',
    platformLabel: 'TheMovieDb',
    shortLabel: '热门电影',
    label: 'TMDB 电影',
    apiPath: 'recommend/tmdb_movies',
    fallbackSource: 'tmdb',
    fallbackType: '电影',
  },
  {
    id: 'recommend/tmdb_tvs',
    platform: 'tmdb',
    platformLabel: 'TheMovieDb',
    shortLabel: '热门剧集',
    label: 'TMDB 剧集',
    apiPath: 'recommend/tmdb_tvs',
    fallbackSource: 'tmdb',
    fallbackType: '电视剧',
  },
  {
    id: 'discover/tmdb_movies?sort_by=vote_average.desc&vote_count.gte=500',
    platform: 'tmdb',
    platformLabel: 'TheMovieDb',
    shortLabel: '高分电影',
    label: 'TMDB 高分电影',
    apiPath: 'discover/tmdb_movies',
    apiParams: { sort_by: 'vote_average.desc', 'vote_count.gte': 500 },
    fallbackSource: 'tmdb',
    fallbackType: '电影',
  },
  {
    id: 'discover/tmdb_tvs?sort_by=vote_average.desc&vote_count.gte=300',
    platform: 'tmdb',
    platformLabel: 'TheMovieDb',
    shortLabel: '高分剧集',
    label: 'TMDB 高分剧集',
    apiPath: 'discover/tmdb_tvs',
    apiParams: { sort_by: 'vote_average.desc', 'vote_count.gte': 300 },
    fallbackSource: 'tmdb',
    fallbackType: '电视剧',
  },

  // ── 豆瓣 ──
  {
    id: 'recommend/douban_showing',
    platform: 'douban',
    platformLabel: '豆瓣',
    shortLabel: '正在热映',
    label: '豆瓣正在热映',
    apiPath: 'recommend/douban_showing',
    fallbackSource: 'douban',
    fallbackType: '电影',
  },
  {
    id: 'recommend/douban_movie_hot',
    platform: 'douban',
    platformLabel: '豆瓣',
    shortLabel: '热门电影',
    label: '豆瓣热门电影',
    apiPath: 'recommend/douban_movie_hot',
    fallbackSource: 'douban',
    fallbackType: '电影',
  },
  {
    id: 'recommend/douban_tv_hot',
    platform: 'douban',
    platformLabel: '豆瓣',
    shortLabel: '热门剧集',
    label: '豆瓣热门剧集',
    apiPath: 'recommend/douban_tv_hot',
    fallbackSource: 'douban',
    fallbackType: '电视剧',
  },
  {
    id: 'recommend/douban_tv_animation',
    platform: 'douban',
    platformLabel: '豆瓣',
    shortLabel: '热门动漫',
    label: '豆瓣热门动漫',
    apiPath: 'recommend/douban_tv_animation',
    fallbackSource: 'douban',
    fallbackType: '电视剧',
  },
  {
    id: 'recommend/douban_movies',
    platform: 'douban',
    platformLabel: '豆瓣',
    shortLabel: '最新电影',
    label: '豆瓣最新电影',
    apiPath: 'recommend/douban_movies',
    fallbackSource: 'douban',
    fallbackType: '电影',
  },
  {
    id: 'recommend/douban_tvs',
    platform: 'douban',
    platformLabel: '豆瓣',
    shortLabel: '最新剧集',
    label: '豆瓣最新剧集',
    apiPath: 'recommend/douban_tvs',
    fallbackSource: 'douban',
    fallbackType: '电视剧',
  },
  {
    id: 'recommend/douban_movie_top250',
    platform: 'douban',
    platformLabel: '豆瓣',
    shortLabel: '高分 Top 250',
    label: '豆瓣 Top 250',
    apiPath: 'recommend/douban_movie_top250',
    fallbackSource: 'douban',
    fallbackType: '电影',
  },
  {
    id: 'recommend/douban_tv_weekly_chinese',
    platform: 'douban',
    platformLabel: '豆瓣',
    shortLabel: '国产口碑剧',
    label: '豆瓣国产口碑剧',
    apiPath: 'recommend/douban_tv_weekly_chinese',
    fallbackSource: 'douban',
    fallbackType: '电视剧',
  },
  {
    id: 'recommend/douban_tv_weekly_global',
    platform: 'douban',
    platformLabel: '豆瓣',
    shortLabel: '全球口碑剧',
    label: '豆瓣全球口碑剧',
    apiPath: 'recommend/douban_tv_weekly_global',
    fallbackSource: 'douban',
    fallbackType: '电视剧',
  },
  {
    id: 'discover/douban_tvs?sort=T&tags=综艺',
    platform: 'douban',
    platformLabel: '豆瓣',
    shortLabel: '热门综艺',
    label: '豆瓣热门综艺',
    apiPath: 'discover/douban_tvs',
    apiParams: { sort: 'T', tags: '综艺', exclude_short_drama: true },
    fallbackSource: 'douban',
    fallbackType: '电视剧',
  },

  // ── Bangumi ──
  {
    id: 'recommend/bangumi_calendar',
    platform: 'bangumi',
    platformLabel: 'Bangumi',
    shortLabel: '每日放送',
    label: 'Bangumi 每日放送',
    apiPath: 'recommend/bangumi_calendar',
    fallbackSource: 'bangumi',
    fallbackType: '电视剧',
  },
  {
    id: 'discover/bangumi?type=2&sort=rank',
    platform: 'bangumi',
    platformLabel: 'Bangumi',
    shortLabel: '热门番剧',
    label: 'Bangumi 热门番剧',
    apiPath: 'discover/bangumi',
    apiParams: { type: 2, sort: 'rank' },
    fallbackSource: 'bangumi',
    fallbackType: '电视剧',
  },

  // ── AniList ──
  {
    id: 'anilist/trending',
    platform: 'anilist',
    platformLabel: 'AniList',
    shortLabel: '正在热播',
    label: 'AniList 正在热播',
    apiPath: 'anilist/trending',
    fallbackSource: 'anilist',
    fallbackType: '电视剧',
  },
  {
    id: 'anilist/popular-this-season',
    platform: 'anilist',
    platformLabel: 'AniList',
    shortLabel: '本季热门',
    label: 'AniList 本季热门',
    apiPath: 'anilist/popular-this-season',
    fallbackSource: 'anilist',
    fallbackType: '电视剧',
  },

  // ── 哔哩哔哩 ──
  {
    id: 'discover/bilibili?mtype=bangumi&order=2',
    platform: 'bilibili',
    platformLabel: '哔哩哔哩',
    shortLabel: '热门番剧',
    label: 'B站热门番剧',
    apiPath: 'discover/bilibili',
    apiParams: { mtype: 'bangumi', order: '2', exclude_short_drama: true },
    fallbackSource: 'bilibili',
    fallbackType: '电视剧',
  },
  {
    id: 'discover/bilibili?mtype=guo&order=2',
    platform: 'bilibili',
    platformLabel: '哔哩哔哩',
    shortLabel: '热门国创',
    label: 'B站热门国创',
    apiPath: 'discover/bilibili',
    apiParams: { mtype: 'guo', order: '2', exclude_short_drama: true },
    fallbackSource: 'bilibili',
    fallbackType: '电视剧',
  },

  // ── 腾讯视频 ──
  {
    id: 'discover/tencentvideo?mtype=tv&sort=75',
    platform: 'tencentvideo',
    platformLabel: '腾讯视频',
    shortLabel: '热门电视剧',
    label: '腾讯热门电视剧',
    apiPath: 'discover/tencentvideo',
    apiParams: { mtype: 'tv', sort: '75', exclude_short_drama: true },
    fallbackSource: 'tencentvideo',
    fallbackType: '电视剧',
  },
  {
    id: 'discover/tencentvideo?mtype=movie&sort=75',
    platform: 'tencentvideo',
    platformLabel: '腾讯视频',
    shortLabel: '热门电影',
    label: '腾讯热门电影',
    apiPath: 'discover/tencentvideo',
    apiParams: { mtype: 'movie', sort: '75', exclude_short_drama: true },
    fallbackSource: 'tencentvideo',
    fallbackType: '电影',
  },
  {
    id: 'discover/tencentvideo?mtype=variety&sort=75',
    platform: 'tencentvideo',
    platformLabel: '腾讯视频',
    shortLabel: '热门综艺',
    label: '腾讯热门综艺',
    apiPath: 'discover/tencentvideo',
    apiParams: { mtype: 'variety', sort: '75', exclude_short_drama: true },
    fallbackSource: 'tencentvideo',
    fallbackType: '电视剧',
  },
  {
    id: 'discover/tencentvideo?mtype=anime&sort=75',
    platform: 'tencentvideo',
    platformLabel: '腾讯视频',
    shortLabel: '热门动漫',
    label: '腾讯热门动漫',
    apiPath: 'discover/tencentvideo',
    apiParams: { mtype: 'anime', sort: '75', exclude_short_drama: true },
    fallbackSource: 'tencentvideo',
    fallbackType: '电视剧',
  },

  // ── 芒果TV ──
  {
    id: 'discover/mangguo?mtype=tv&sort=c2',
    platform: 'mangguo',
    platformLabel: '芒果TV',
    shortLabel: '热门电视剧',
    label: '芒果热门电视剧',
    apiPath: 'discover/mangguo',
    apiParams: { mtype: 'tv', sort: 'c2', exclude_short_drama: true },
    fallbackSource: 'mangguo',
    fallbackType: '电视剧',
  },
  {
    id: 'discover/mangguo?mtype=variety&sort=c2',
    platform: 'mangguo',
    platformLabel: '芒果TV',
    shortLabel: '热门综艺',
    label: '芒果热门综艺',
    apiPath: 'discover/mangguo',
    apiParams: { mtype: 'variety', sort: 'c2', exclude_short_drama: true },
    fallbackSource: 'mangguo',
    fallbackType: '电视剧',
  },
] as const

export const DEFAULT_RECOMMEND_SOURCE_ID = DASHBOARD_RECOMMEND_SOURCES[0].id

const RECOMMEND_SOURCE_BY_ID = new Map<string, DashboardRecommendSource>(
  DASHBOARD_RECOMMEND_SOURCES.map(src => [src.id, src]),
)

export const DASHBOARD_RECOMMEND_GROUPS: readonly DashboardRecommendPlatformGroup[] = (() => {
  const order: Exclude<RecommendPlatformKey, 'library'>[] = [
    'tmdb',
    'douban',
    'bangumi',
    'anilist',
    'bilibili',
    'tencentvideo',
    'mangguo',
  ]
  const labelMap: Record<Exclude<RecommendPlatformKey, 'library'>, string> = {
    tmdb: 'TheMovieDb',
    douban: '豆瓣',
    bangumi: 'Bangumi',
    anilist: 'AniList',
    bilibili: '哔哩哔哩',
    tencentvideo: '腾讯视频',
    mangguo: '芒果TV',
  }
  return order.map(platform => ({
    platform,
    label: labelMap[platform],
    sources: DASHBOARD_RECOMMEND_SOURCES.filter(s => s.platform === platform),
  }))
})()

function normalizeLibraryFallbackType(raw?: string): '电影' | '电视剧' | undefined {
  const s = (raw || '').trim().toLowerCase()
  if (s === '电影' || s === 'movie' || s === 'movies' || s === 'film') return '电影'
  if (s === '电视剧' || s === '剧集' || s === 'tv' || s === 'series' || s === 'anime' || s === '动漫') return '电视剧'
  return undefined
}

function formatLibraryStorageShort(storage?: string): string {
  const s = (storage || '').trim().toLowerCase()
  if (!s || s === 'local' || s === '本地') return '本地'
  return storage?.trim() || ''
}

/** 校验是否为合法的动态本地媒体库推荐源 ID（严禁路径穿越或分隔符注入） */
export function isLibraryRecommendSourceId(id: string): boolean {
  const trimmed = id.trim()
  if (trimmed === LIBRARY_ALL_SOURCE_ID) return true
  if (!trimmed.startsWith('library:')) return false
  const body = trimmed.slice('library:'.length)
  if (!body) return false
  const rawToken = body.startsWith('id:') ? body.slice('id:'.length) : body
  if (!rawToken) return false
  try {
    const decoded = decodeURIComponent(rawToken).trim()
    if (!decoded) return false
    if (decoded.includes('..') || /[/\\\0]/.test(decoded)) return false
    return true
  } catch {
    return false
  }
}

export function hasLibraryRecommendSource(ids: readonly string[]): boolean {
  return ids.some(id => isLibraryRecommendSourceId(id))
}

/** 根据后端返回的白名单媒体库目录动态构建「我的媒体库」推荐源列表 */
export function buildDynamicLibrarySources(libraries: readonly LibraryRecommendSource[]): DashboardRecommendSource[] {
  const validLibs = libraries.filter(lib => Boolean(lib && lib.name?.trim()))
  if (validLibs.length === 0) return []

  const nameCounts = new Map<string, number>()
  for (const lib of validLibs) {
    const key = lib.name.trim().toLowerCase()
    nameCounts.set(key, (nameCounts.get(key) || 0) + 1)
  }

  const sources: DashboardRecommendSource[] = [
    {
      id: LIBRARY_ALL_SOURCE_ID,
      platform: 'library',
      platformLabel: '我的媒体库',
      shortLabel: '全部媒体库',
      label: '全部本地媒体库',
      apiPath: 'recommend/library',
      fallbackSource: 'library',
    },
  ]

  const usedIds = new Set<string>([LIBRARY_ALL_SOURCE_ID])
  for (const lib of validLibs) {
    const cleanName = lib.name.trim()
    const cleanId = (lib.id || '').trim()
    const isDuplicateName = (nameCounts.get(cleanName.toLowerCase()) || 0) > 1
    let sourceId =
      isDuplicateName && cleanId
        ? `library:id:${encodeURIComponent(cleanId)}`
        : `library:${encodeURIComponent(cleanName)}`
    if (usedIds.has(sourceId) && cleanId) {
      sourceId = `library:id:${encodeURIComponent(cleanId)}`
    }
    if (usedIds.has(sourceId)) continue
    usedIds.add(sourceId)

    const storageTag = isDuplicateName ? formatLibraryStorageShort(lib.storage) : ''
    const displayName = storageTag ? `${cleanName} (${storageTag})` : cleanName
    const queryTarget = cleanId || cleanName

    sources.push({
      id: sourceId,
      platform: 'library',
      platformLabel: '我的媒体库',
      shortLabel: displayName,
      label: `我的媒体库 · ${displayName}`,
      apiPath: 'recommend/library',
      apiParams: { library: queryTarget },
      fallbackSource: 'library',
      fallbackType: normalizeLibraryFallbackType(lib.media_type),
    })
  }

  return sources
}

/** 构建完整仪表板推荐源分组：「我的媒体库」动态分组 + 7 大在线平台静态分组 */
export function buildDashboardRecommendGroups(
  libraries: readonly LibraryRecommendSource[],
): DashboardRecommendPlatformGroup[] {
  return [
    {
      platform: 'library',
      label: '我的媒体库',
      sources: buildDynamicLibrarySources(libraries),
    },
    ...DASHBOARD_RECOMMEND_GROUPS,
  ]
}

export function getRecommendSourceById(id: string): DashboardRecommendSource | undefined {
  return RECOMMEND_SOURCE_BY_ID.get(id)
}

/** 解析静态或动态本地库推荐源；在 library/sources 尚未返回前也能对已持久化的 library:* 平滑兜底 */
export function resolveRecommendSourceById(
  id: string,
  dynamicSources?: readonly DashboardRecommendSource[],
): DashboardRecommendSource | undefined {
  const staticHit = RECOMMEND_SOURCE_BY_ID.get(id)
  if (staticHit) return staticHit
  if (dynamicSources && dynamicSources.length > 0) {
    const dynHit = dynamicSources.find(s => s.id === id)
    if (dynHit) return dynHit
  }
  const trimmed = id.trim()
  if (!isLibraryRecommendSourceId(trimmed)) return undefined
  if (trimmed === LIBRARY_ALL_SOURCE_ID) {
    return {
      id: LIBRARY_ALL_SOURCE_ID,
      platform: 'library',
      platformLabel: '我的媒体库',
      shortLabel: '全部媒体库',
      label: '全部本地媒体库',
      apiPath: 'recommend/library',
      fallbackSource: 'library',
    }
  }
  const body = trimmed.slice('library:'.length)
  const isById = body.startsWith('id:')
  const decoded = decodeURIComponent(isById ? body.slice('id:'.length) : body).trim()
  const displayName = isById ? '指定媒体库' : decoded
  return {
    id: trimmed,
    platform: 'library',
    platformLabel: '我的媒体库',
    shortLabel: displayName,
    label: `我的媒体库 · ${displayName}`,
    apiPath: 'recommend/library',
    apiParams: { library: decoded },
    fallbackSource: 'library',
  }
}

function isKnownOrLibrarySourceId(id: string, extraValidIds?: ReadonlySet<string>): boolean {
  return RECOMMEND_SOURCE_BY_ID.has(id) || isLibraryRecommendSourceId(id) || Boolean(extraValidIds?.has(id))
}

/** 规范化源 ID 列表：保留已注册在线源与合法本地库源、去重并裁剪至上限，至少返回默认源 */
export function normalizeRecommendSourceIds(ids: unknown, extraValidIds?: ReadonlySet<string>): string[] {
  const rawList: string[] = Array.isArray(ids)
    ? ids.filter((v): v is string => typeof v === 'string')
    : typeof ids === 'string'
      ? [ids]
      : []

  const seen = new Set<string>()
  const out: string[] = []
  for (const raw of rawList) {
    const trimmed = raw.trim()
    if (!trimmed || seen.has(trimmed) || !isKnownOrLibrarySourceId(trimmed, extraValidIds)) continue
    seen.add(trimmed)
    out.push(trimmed)
    if (out.length >= MAX_RECOMMEND_SOURCES) break
  }
  return out.length > 0 ? out : [DEFAULT_RECOMMEND_SOURCE_ID]
}

/** 解析来自 localStorage 或远端 user/config 的持久化数据（平滑兼容旧版纯字符串格式与新版 library:* 源） */
export function parsePersistedRecommendSources(raw: unknown): string[] | null {
  if (raw === null || raw === undefined) return null

  if (typeof raw === 'string') {
    const trimmed = raw.trim()
    if (!trimmed) return null
    // 兼容旧版直接存储单个路径字符串，如 "recommend/tmdb_movies" 或 "library:all"
    if (isKnownOrLibrarySourceId(trimmed)) {
      return [trimmed]
    }
    try {
      const parsed = JSON.parse(trimmed)
      return parsePersistedRecommendSources(parsed)
    } catch {
      return null
    }
  }

  if (Array.isArray(raw)) {
    const filtered = raw.filter((v): v is string => typeof v === 'string' && isKnownOrLibrarySourceId(v.trim()))
    if (filtered.length === 0) return null
    return normalizeRecommendSourceIds(filtered)
  }

  if (typeof raw === 'object') {
    const obj = raw as Record<string, unknown>
    if (Array.isArray(obj.sources)) {
      return parsePersistedRecommendSources(obj.sources)
    }
    if (typeof obj.source === 'string') {
      return parsePersistedRecommendSources(obj.source)
    }
  }

  return null
}

export function normalizeRecommendLibraryOrder(raw: unknown): LibraryRecommendOrder {
  if (typeof raw === 'string' && raw.trim().toLowerCase() === 'random') {
    return 'random'
  }
  return DEFAULT_LIBRARY_RECOMMEND_ORDER
}

export function parsePersistedRecommendLibraryOrder(raw: unknown): LibraryRecommendOrder | null {
  if (raw === null || raw === undefined) return null
  if (typeof raw === 'string') {
    const trimmed = raw.trim()
    if (!trimmed) return null
    const low = trimmed.toLowerCase()
    if (low === 'random') return 'random'
    if (low === 'recent' || low === 'added') return 'recent'
    try {
      return parsePersistedRecommendLibraryOrder(JSON.parse(trimmed))
    } catch {
      return null
    }
  }
  if (typeof raw === 'object') {
    const obj = raw as Record<string, unknown>
    if (typeof obj.library_order === 'string') {
      return normalizeRecommendLibraryOrder(obj.library_order)
    }
  }
  return null
}

export function loadLocalRecommendLibraryOrder(): LibraryRecommendOrder {
  try {
    if (typeof window === 'undefined' || typeof window.localStorage?.getItem !== 'function') {
      return DEFAULT_LIBRARY_RECOMMEND_ORDER
    }
    const raw = window.localStorage.getItem(RECOMMEND_LIBRARY_ORDER_STORAGE_KEY)
    return parsePersistedRecommendLibraryOrder(raw) || DEFAULT_LIBRARY_RECOMMEND_ORDER
  } catch {
    return DEFAULT_LIBRARY_RECOMMEND_ORDER
  }
}

export function saveLocalRecommendLibraryOrder(order: LibraryRecommendOrder): LibraryRecommendOrder {
  const normalized = normalizeRecommendLibraryOrder(order)
  try {
    if (typeof window !== 'undefined' && typeof window.localStorage?.setItem === 'function') {
      window.localStorage.setItem(RECOMMEND_LIBRARY_ORDER_STORAGE_KEY, normalized)
    }
  } catch {
    // ignore storage errors
  }
  return normalized
}

/** 序列化本地持久化值：单源直接存字符串（100% 向后兼容旧版），多源存结构化 JSON */
export function serializeLocalRecommendSources(ids: string[]): string {
  const normalized = normalizeRecommendSourceIds(ids)
  if (normalized.length === 1) {
    return normalized[0]
  }
  return JSON.stringify({ mode: 'multi', sources: normalized })
}

export function loadLocalRecommendSources(): string[] {
  try {
    if (typeof window === 'undefined' || typeof window.localStorage?.getItem !== 'function') {
      return [DEFAULT_RECOMMEND_SOURCE_ID]
    }
    const raw = window.localStorage.getItem(RECOMMEND_SOURCE_STORAGE_KEY)
    const parsed = parsePersistedRecommendSources(raw)
    return parsed || [DEFAULT_RECOMMEND_SOURCE_ID]
  } catch {
    return [DEFAULT_RECOMMEND_SOURCE_ID]
  }
}

export function saveLocalRecommendSources(ids: string[]): string[] {
  const normalized = normalizeRecommendSourceIds(ids)
  try {
    if (typeof window !== 'undefined' && typeof window.localStorage?.setItem === 'function') {
      window.localStorage.setItem(RECOMMEND_SOURCE_STORAGE_KEY, serializeLocalRecommendSources(normalized))
    }
  } catch {
    // ignore storage errors
  }
  return normalized
}

/** 规范化片名用于跨平台去重（移除空白及常见中英文标点，统一小写） */
function normalizeDedupTitle(title?: string): string {
  if (!title) return ''
  return title
    .toLowerCase()
    .replace(/[\s·•:：\-—_.,，。!！?？'"“”‘’()（）【】[\]《》<>~～/\\]+/g, '')
    .trim()
}

function normalizeDedupYear(year?: string | number): string {
  if (year === null || year === undefined) return ''
  const match = String(year).match(/\d{4}/)
  return match ? match[0] : ''
}

function normalizeDedupMediaType(raw?: string, fallbackType?: '电影' | '电视剧'): string {
  const s = (raw || fallbackType || '').trim().toLowerCase()
  if (s === '电影' || s === 'movie' || s === 'movies' || s === 'film') return 'movie'
  if (s === '电视剧' || s === '剧集' || s === 'tv' || s === 'series' || s === 'anime' || s === '动漫') return 'tv'
  return ''
}

function extractTitleDedupKeys(item: MediaItem): string[] {
  const set = new Set<string>()
  for (const raw of [item.title, item.original_title]) {
    const norm = normalizeDedupTitle(raw)
    if (norm) set.add(norm)
  }
  return Array.from(set)
}

function extractIdDedupKeys(
  item: MediaItem,
  fallbackSource: RecommendPlatformKey,
  fallbackType?: '电影' | '电视剧',
): string[] {
  const keys: string[] = []
  if (item.tmdb_id) {
    const normType = normalizeDedupMediaType(item.type, fallbackType)
    keys.push(normType ? `tmdb:${normType}:${item.tmdb_id}` : `tmdb:${item.tmdb_id}`)
  }
  if (item.douban_id) keys.push(`douban:${String(item.douban_id).trim()}`)
  if (item.bangumi_id) keys.push(`bangumi:${String(item.bangumi_id).trim()}`)
  if (item.anilist_id) keys.push(`anilist:${item.anilist_id}`)
  if (item.imdb_id && String(item.imdb_id).trim()) {
    keys.push(`imdb:${String(item.imdb_id).trim().toLowerCase()}`)
  }
  if (item.media_id && String(item.media_id).trim()) {
    const prefix = (item.mediaid_prefix || item.source || fallbackSource || '').trim().toLowerCase()
    if (prefix) keys.push(`mid:${prefix}:${String(item.media_id).trim()}`)
  }
  return keys
}

function hasNonEmptyMediaPath(p?: string): boolean {
  return typeof p === 'string' && p.trim().length > 0
}

function isValidSlideCandidate(item: MediaItem, source?: DashboardRecommendSource): boolean {
  if (!item || !item.title || !item.title.trim()) return false
  if (item.from_library || source?.platform === 'library') {
    // 本地媒体库条目缺海报不丢弃，前端用合规占位卡片呈现
    return true
  }
  return hasNonEmptyMediaPath(item.backdrop_path) || hasNonEmptyMediaPath(item.poster_path)
}

function orderBucketByVisualPriority(items: MediaItem[], source?: DashboardRecommendSource): MediaItem[] {
  const valid = items.filter(it => isValidSlideCandidate(it, source))
  // 本地媒体库严格尊重后端「最近入库 / 随机漫游」顺序，不因有无横图二次重排
  if (source?.platform === 'library') {
    return valid
  }
  const withBackdrop = valid.filter(it => hasNonEmptyMediaPath(it.backdrop_path))
  const posterOnly = valid.filter(it => !hasNonEmptyMediaPath(it.backdrop_path))
  return [...withBackdrop, ...posterOnly]
}

/** 判断条目是否具备可跳往既有媒体详情页的有效外部媒体 ID（避免 tmdb_id=0 死链） */
export function hasValidExternalMediaId(item: MediaItem): boolean {
  const ids = resolveMediaExternalIds(item)
  if (ids.tmdb_id && ids.tmdb_id > 0) return true
  if (ids.douban_id) return true
  if (ids.bangumi_id) return true
  if (item.anilist_id && item.anilist_id > 0) return true
  return false
}

/** 构造推荐媒体轮播条目的安全跳转链接：本地库有外部 ID 跳媒体详情（附库来源），无外部 ID 跳整理历史检索（零死链） */
export function buildRecommendSlideHref(
  item: DashboardRecommendSlideItem,
  fallbackSource: RecommendPlatformKey = 'tmdb',
  fallbackType?: '电影' | '电视剧',
): string {
  const isLibraryItem = Boolean(item.from_library || item._fallbackSource === 'library' || fallbackSource === 'library')
  if (isLibraryItem) {
    if (hasValidExternalMediaId(item)) {
      const baseHref = buildMediaDetailHref(item, 'tmdb', fallbackType)
      const sep = baseHref.includes('?') ? '&' : '?'
      const extra = new URLSearchParams({ from_library: '1' })
      if (item.library_name?.trim()) {
        extra.set('library', item.library_name.trim())
      }
      return `${baseHref}${sep}${extra.toString()}`
    }
    const cleanTitle = (item.title || '').trim()
    if (cleanTitle) {
      return `/history?search=${encodeURIComponent(cleanTitle)}`
    }
    return '/history'
  }
  return buildMediaDetailHref(item, fallbackSource, fallbackType)
}

export interface RecommendSourceBucket {
  source: DashboardRecommendSource
  items: MediaItem[]
}

/**
 * 合并单源或多源推荐条目：
 * - 单源：保持横图优先排序并取前 5 帧；
 * - 多源：按选中源顺序 Round-Robin 轮询交错拉平，基于跨平台 ID（TMDB 按电影/剧集分命名空间）与规范化「片名/原名 + 年份」自动去重，
 *   保留每帧所属源元信息（fallbackSource / fallbackType / label）以便正确跳转详情页，最多输出 8 帧。
 */
export function mergeRecommendSlides(
  buckets: RecommendSourceBucket[],
  maxSlides?: number,
): DashboardRecommendSlideItem[] {
  if (buckets.length === 0) return []

  const isMulti = buckets.length > 1
  const limit = maxSlides ?? (isMulti ? MULTI_SOURCE_MAX_SLIDES : SINGLE_SOURCE_MAX_SLIDES)
  if (limit <= 0) return []

  const prepared = buckets.map(b => ({
    source: b.source,
    queue: orderBucketByVisualPriority(b.items, b.source),
    cursor: 0,
  }))

  const seenIds = new Set<string>()
  // 记录已出现片名（含原名）对应的年份集合（空字符串表示缺失年份）
  const seenTitleYears = new Map<string, Set<string>>()
  const result: DashboardRecommendSlideItem[] = []

  const tryAccept = (item: MediaItem, source: DashboardRecommendSource): boolean => {
    const idKeys = extractIdDedupKeys(item, source.fallbackSource, source.fallbackType)
    for (const key of idKeys) {
      if (seenIds.has(key)) return false
    }

    const titleKeys = extractTitleDedupKeys(item)
    const normYear = normalizeDedupYear(item.year || item.release_date || item.first_air_date)
    for (const normTitle of titleKeys) {
      const existingYears = seenTitleYears.get(normTitle)
      if (existingYears) {
        // 同片名同年份，或至少一方缺年份时视为同一作品去重；两者都有不同年份（如翻拍）保留
        if (!normYear || existingYears.has('') || existingYears.has(normYear)) {
          return false
        }
      }
    }

    for (const key of idKeys) {
      seenIds.add(key)
    }
    for (const normTitle of titleKeys) {
      let years = seenTitleYears.get(normTitle)
      if (!years) {
        years = new Set<string>()
        seenTitleYears.set(normTitle, years)
      }
      years.add(normYear)
    }

    result.push({
      ...item,
      _sourceId: source.id,
      _sourceLabel: source.label,
      _platformLabel: source.platformLabel,
      _fallbackSource: source.fallbackSource,
      _fallbackType: source.fallbackType,
    })
    return true
  }

  let progressed = true
  while (result.length < limit && progressed) {
    progressed = false
    for (const bucket of prepared) {
      while (bucket.cursor < bucket.queue.length) {
        const candidate = bucket.queue[bucket.cursor++]
        if (tryAccept(candidate, bucket.source)) {
          progressed = true
          break
        }
      }
      if (result.length >= limit) break
    }
  }

  return result
}
