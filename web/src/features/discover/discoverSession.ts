export const DISCOVER_SESSION_STORAGE_KEY = 'mp_discover_session_v1'
export const MAX_RESTORE_PAGES = 20
export const MAX_RECENT_FILTER_SNAPSHOTS = 5

export interface DiscoverSessionSnapshot {
  /** 规范化后的 query string（不含前导 ?，例如 "source=douban&db_type=tvs"） */
  search: string
  /** 与 DiscoverPage 一致的筛选组合键 */
  filterKey: string
  /** 高维筛选栏是否处于展开态 */
  filtersExpanded: boolean
  /** 已加载页数（>= 1，受 MAX_RESTORE_PAGES 上限约束） */
  loadedPages: number
  /** 页面垂直滚动位置（>= 0） */
  scrollY: number
  /** 最近更新时间戳（毫秒） */
  updatedAt: number
}

export interface DiscoverSessionStoreData {
  latest: DiscoverSessionSnapshot | null
  byFilterKey: Record<string, DiscoverSessionSnapshot>
}

export type DiscoverSessionSaveInput = Omit<DiscoverSessionSnapshot, 'updatedAt'> & {
  updatedAt?: number
}

/** 隐私模式或 storage 异常时的进程内存回退缓存 */
let memoryFallbackStore: DiscoverSessionStoreData | null = null

export function normalizeDiscoverSearch(raw: string): string {
  if (!raw) return ''
  const trimmed = raw.trim().replace(/^\?+/, '')
  if (!trimmed) return ''
  try {
    return new URLSearchParams(trimmed).toString()
  } catch {
    return ''
  }
}

export function clampLoadedPages(pages: number): number {
  if (!Number.isFinite(pages) || pages <= 1) return 1
  return Math.min(MAX_RESTORE_PAGES, Math.max(1, Math.trunc(pages)))
}

export function clampScrollY(scrollY: number): number {
  if (!Number.isFinite(scrollY) || scrollY <= 0) return 0
  return Math.round(scrollY)
}

function sanitizeSnapshot(raw: unknown): DiscoverSessionSnapshot | null {
  if (!raw || typeof raw !== 'object') return null
  const rec = raw as Record<string, unknown>
  if (typeof rec.filterKey !== 'string' || !rec.filterKey.trim()) return null
  const search = typeof rec.search === 'string' ? normalizeDiscoverSearch(rec.search) : ''
  const filtersExpanded = Boolean(rec.filtersExpanded)
  const loadedPages = clampLoadedPages(Number(rec.loadedPages ?? 1))
  const scrollY = clampScrollY(Number(rec.scrollY ?? 0))
  const updatedAtRaw = Number(rec.updatedAt ?? 0)
  const updatedAt = Number.isFinite(updatedAtRaw) && updatedAtRaw > 0 ? updatedAtRaw : 0
  return {
    search,
    filterKey: rec.filterKey.trim(),
    filtersExpanded,
    loadedPages,
    scrollY,
    updatedAt,
  }
}

function emptyStore(): DiscoverSessionStoreData {
  return { latest: null, byFilterKey: {} }
}

function sanitizeStoreData(raw: unknown): DiscoverSessionStoreData {
  if (!raw || typeof raw !== 'object') return emptyStore()
  const rec = raw as Record<string, unknown>
  const latest = sanitizeSnapshot(rec.latest)
  const byFilterKey: Record<string, DiscoverSessionSnapshot> = {}
  if (rec.byFilterKey && typeof rec.byFilterKey === 'object') {
    for (const [key, val] of Object.entries(rec.byFilterKey as Record<string, unknown>)) {
      const snap = sanitizeSnapshot(val)
      if (snap && key.trim()) {
        byFilterKey[snap.filterKey] = snap
      }
    }
  }
  if (latest && !byFilterKey[latest.filterKey]) {
    byFilterKey[latest.filterKey] = latest
  }
  return { latest, byFilterKey }
}

function cloneStore(store: DiscoverSessionStoreData): DiscoverSessionStoreData {
  const byFilterKey: Record<string, DiscoverSessionSnapshot> = {}
  for (const [k, v] of Object.entries(store.byFilterKey)) {
    byFilterKey[k] = { ...v }
  }
  return {
    latest: store.latest ? { ...store.latest } : null,
    byFilterKey,
  }
}

function readSessionStore(): DiscoverSessionStoreData {
  if (typeof window === 'undefined') {
    return memoryFallbackStore ? cloneStore(memoryFallbackStore) : emptyStore()
  }
  try {
    const storage = window.sessionStorage
    if (!storage || typeof storage.getItem !== 'function') {
      return memoryFallbackStore ? cloneStore(memoryFallbackStore) : emptyStore()
    }
    const raw = storage.getItem(DISCOVER_SESSION_STORAGE_KEY)
    if (!raw) {
      // sessionStorage 可正常访问且已被清空时同步释放内存回退，避免陈旧残留
      memoryFallbackStore = null
      return emptyStore()
    }
    const parsed = sanitizeStoreData(JSON.parse(raw))
    memoryFallbackStore = cloneStore(parsed)
    return parsed
  } catch {
    return memoryFallbackStore ? cloneStore(memoryFallbackStore) : emptyStore()
  }
}

function writeSessionStore(store: DiscoverSessionStoreData): void {
  const cloned = cloneStore(store)
  memoryFallbackStore = cloned
  if (typeof window === 'undefined') return
  try {
    const storage = window.sessionStorage
    if (storage && typeof storage.setItem === 'function') {
      storage.setItem(DISCOVER_SESSION_STORAGE_KEY, JSON.stringify(cloned))
    }
  } catch {
    // 隐私模式或配额受限时自动保留在 memoryFallbackStore 中
  }
}

/**
 * 判断快照是否包含值得从无参 `/discover` 自动恢复的有效进度（非默认筛选、展开态、多页或已滚动）。
 */
export function hasMeaningfulDiscoverProgress(snapshot: DiscoverSessionSnapshot | null): boolean {
  if (!snapshot) return false
  return (
    snapshot.search !== '' ||
    snapshot.filtersExpanded ||
    snapshot.loadedPages > 1 ||
    snapshot.scrollY > 0
  )
}

/**
 * 持久化最近一次探索会话快照，并按 filterKey 维护最近 5 条映射，
 * 以便浏览器后退到任意历史 `/discover?...` 时也能按精确筛选键恢复展开态、页数与滚动位置。
 */
export function saveDiscoverSession(input: DiscoverSessionSaveInput): DiscoverSessionSnapshot {
  const snap: DiscoverSessionSnapshot = {
    search: normalizeDiscoverSearch(input.search),
    filterKey: input.filterKey.trim(),
    filtersExpanded: Boolean(input.filtersExpanded),
    loadedPages: clampLoadedPages(input.loadedPages),
    scrollY: clampScrollY(input.scrollY),
    updatedAt:
      typeof input.updatedAt === 'number' && Number.isFinite(input.updatedAt) && input.updatedAt > 0
        ? input.updatedAt
        : Date.now(),
  }

  const current = readSessionStore()
  const mergedEntries: Record<string, DiscoverSessionSnapshot> = {
    ...current.byFilterKey,
    [snap.filterKey]: snap,
  }

  const prunedEntries = Object.values(mergedEntries)
    .sort((a, b) => {
      if (a.filterKey === snap.filterKey) return -1
      if (b.filterKey === snap.filterKey) return 1
      return b.updatedAt - a.updatedAt
    })
    .slice(0, MAX_RECENT_FILTER_SNAPSHOTS)

  const byFilterKey: Record<string, DiscoverSessionSnapshot> = {}
  for (const item of prunedEntries) {
    byFilterKey[item.filterKey] = item
  }

  writeSessionStore({
    latest: snap,
    byFilterKey,
  })

  return snap
}

export function loadLatestDiscoverSession(): DiscoverSessionSnapshot | null {
  return readSessionStore().latest
}

export function loadDiscoverSessionByFilterKey(filterKey: string): DiscoverSessionSnapshot | null {
  const key = filterKey.trim()
  if (!key) return null
  const store = readSessionStore()
  if (store.byFilterKey[key]) return { ...store.byFilterKey[key] }
  if (store.latest && store.latest.filterKey === key) return { ...store.latest }
  return null
}

/**
 * 在 DiscoverPage 挂载初始化阶段决定应该采用哪份 URL 参数：
 * - 当前 URL 无参数且会话中存在有效进度：返回最近快照的 search 供首帧直接初始化（路径 A）；
 * - 当前 URL 已带参数：严格以当前 URL 为准，由调用方再按解析出的 filterKey 精确匹配进度（路径 B）。
 */
export function resolveInitialDiscoverSearch(currentSearch: string): {
  restoredFromLatest: boolean
  effectiveSearch: string
  latestSnapshot: DiscoverSessionSnapshot | null
} {
  const normalizedCurrent = normalizeDiscoverSearch(currentSearch)
  if (normalizedCurrent !== '') {
    return {
      restoredFromLatest: false,
      effectiveSearch: normalizedCurrent,
      latestSnapshot: null,
    }
  }
  const latest = loadLatestDiscoverSession()
  if (hasMeaningfulDiscoverProgress(latest)) {
    return {
      restoredFromLatest: true,
      effectiveSearch: latest!.search,
      latestSnapshot: latest,
    }
  }
  return {
    restoredFromLatest: false,
    effectiveSearch: '',
    latestSnapshot: null,
  }
}

export function clearDiscoverSession(): void {
  memoryFallbackStore = null
  if (typeof window === 'undefined') return
  try {
    window.sessionStorage?.removeItem(DISCOVER_SESSION_STORAGE_KEY)
  } catch {
    // ignore storage errors
  }
}
