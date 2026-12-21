import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useMutation, useQueries, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  AlertTriangle,
  ArrowLeft,
  ArrowRight,
  Check,
  EyeOff,
  GripVertical,
  LayoutGrid,
  Minus,
  Plus,
  RefreshCw,
  RotateCcw,
  SlidersHorizontal,
  Undo2,
  Wand2,
  X,
} from 'lucide-react'
import {
  Badge,
  Button,
  EmptyState,
  PageHeader,
  Popover,
  PopoverContent,
  PopoverTrigger,
  Surface,
  cn,
  toast,
} from '@/design-system'
import type { ActiveShortcutModal } from '@/app/ShortcutModals'
import { api } from '@/lib/api/client'
import {
  ACTIVE_DOWNLOADS_QUERY_KEY,
  SUBSCRIBE_CALENDAR_QUERY_KEY,
  SUBSCRIBE_LIST_QUERY_KEY,
  invalidateSubscribeQueries,
} from '@/lib/api/queryInvalidation'
import { normalizeNeoWarpMetrics, type RawNeoWarpMetrics } from '@/lib/formatMetrics'
import type {
  Cloud115AccountInfo,
  Cloud139StatusInfo,
  CloudGuardStatus,
  DownloaderInfo,
  DownloadingTask,
  LibraryRecommendSource,
  MediaItem,
  MediaStatistic,
  SiteStatisticItem,
  StorageStat,
  SubscribeCalendarItem,
  SubscribeItem,
  TransferHistoryItem,
} from '@/lib/api/types'
import { useAuthStore } from '@/stores/authStore'
import { type BentoWidgetId, DEFAULT_BENTO_WIDGETS, useUIStore } from '@/stores/uiStore'
import { SiteAuthRequiredNotice } from '@/features/sites/SiteAuthRequiredNotice'
import {
  AiringTodayWidget,
  Cloud115Widget,
  CloudWarpSetupBanner,
  CpuWidget,
  type DashboardMemoryPayload,
  type DashboardScheduleItem,
  type DashboardSystemPayload,
  MediaRecommendHeroWidget,
  MediaServerLatestWidget,
  MediaServerLibraryWidget,
  type MediaServerLatestItem,
  type MediaServerLibraryItem,
  type MediaServerPlayingItem,
  MediaStatisticWidget,
  MemoryWidget,
  NeoWarpWidget,
  NetworkWidget,
  OpsStatusStrip,
  PlayingWidget,
  QuickActionsWidget,
  RecentImportsWidget,
  SchedulerWidget,
  SpeedWidget,
  StorageWidget,
  SystemInfoWidget,
  WeeklyOverviewWidget,
} from './DashboardWidgets'
import {
  RECOMMEND_SOURCE_REMOTE_CONFIG_KEY,
  type DashboardRecommendSlideItem,
  type DashboardRecommendSource,
  type LibraryRecommendOrder,
  buildDynamicLibrarySources,
  hasLibraryRecommendSource,
  loadLocalRecommendLibraryOrder,
  loadLocalRecommendSources,
  mergeRecommendSlides,
  parsePersistedRecommendLibraryOrder,
  parsePersistedRecommendSources,
  resolveRecommendSourceById,
  saveLocalRecommendLibraryOrder,
  saveLocalRecommendSources,
} from './recommendSources'

const GRID_LAYOUT_STORAGE_KEY = 'mp-neo-dashboard-grid-layout'
const CLOUD_WARP_BANNER_DISMISSED_KEY = 'mp-neo-dashboard-cloud-warp-banner-dismissed'

type WidgetColSpan = 4 | 6 | 8 | 12

const MIN_WIDGET_HEIGHT = 144
const MAX_WIDGET_HEIGHT = 768
const WIDGET_HEIGHT_STEP = 16

function clampWidgetHeight(px: number, snap = true): number {
  const clamped = Math.max(MIN_WIDGET_HEIGHT, Math.min(MAX_WIDGET_HEIGHT, Math.round(px)))
  if (!snap) return clamped
  return Math.round(clamped / WIDGET_HEIGHT_STEP) * WIDGET_HEIGHT_STEP
}

function isValidHeight(v: unknown): v is number {
  return typeof v === 'number' && Number.isFinite(v) && v >= MIN_WIDGET_HEIGHT && v <= MAX_WIDGET_HEIGHT
}

interface WidgetErrorBoundaryProps {
  widgetTitle: string
  children: React.ReactNode
}

interface WidgetErrorBoundaryState {
  hasError: boolean
  errorMessage: string
}

/**
 * 轻量卡片级错误边界：单个 Bento 卡片遇到脏数据或渲染异常时仅就地降级，
 * 提供卡片级重试按钮，防止冲垮整个仪表板页面。
 */
class WidgetErrorBoundary extends React.Component<WidgetErrorBoundaryProps, WidgetErrorBoundaryState> {
  state: WidgetErrorBoundaryState = { hasError: false, errorMessage: '' }

  static getDerivedStateFromError(error: unknown): WidgetErrorBoundaryState {
    const msg = error instanceof Error && error.message.trim() ? error.message.trim() : '卡片渲染出现意外异常'
    return { hasError: true, errorMessage: msg }
  }

  componentDidCatch(error: unknown) {
    // 仅在开发/诊断控制台输出，不影响其余仪表板卡片渲染
    if (typeof console !== 'undefined' && typeof console.error === 'function') {
      console.error(`[Dashboard WidgetErrorBoundary:${this.props.widgetTitle}]`, error)
    }
  }

  private handleRetry = () => {
    this.setState({ hasError: false, errorMessage: '' })
  }

  render() {
    if (this.state.hasError) {
      return (
        <div
          role="alert"
          className="mp-card h-full min-h-[168px] p-4 flex flex-col items-center justify-center text-center gap-3"
        >
          <span className="h-9 w-9 rounded-xl bg-[var(--status-err-soft)] text-[var(--status-err)] inline-flex items-center justify-center">
            <AlertTriangle className="h-4.5 w-4.5" />
          </span>
          <div className="space-y-0.5 max-w-[260px]">
            <div className="text-xs font-semibold text-[var(--fg-primary)]">
              「{this.props.widgetTitle}」渲染异常
            </div>
            <p className="text-xs text-[var(--fg-muted)] break-words line-clamp-2">
              {this.state.errorMessage}
            </p>
          </div>
          <Button size="xs" variant="secondary" onClick={this.handleRetry}>
            <RefreshCw className="h-3 w-3" />
            重试
          </Button>
        </div>
      )
    }
    return this.props.children
  }
}

interface PersistedGridLayout {
  order?: BentoWidgetId[]
  spans?: Partial<Record<BentoWidgetId, WidgetColSpan>>
  heights?: Partial<Record<BentoWidgetId, number>>
  hidden?: BentoWidgetId[]
}

interface LayoutSnapshot {
  order: BentoWidgetId[]
  spans: Partial<Record<BentoWidgetId, WidgetColSpan>>
  heights: Partial<Record<BentoWidgetId, number>>
  visibleIds: BentoWidgetId[]
}

const DEFAULT_WIDGET_SPANS: Partial<Record<BentoWidgetId, WidgetColSpan>> = {
  opsStatus: 12,
  storage: 4,
  mediaStatistic: 8,
  cloud115: 4,
  neowarp: 8,
  recentImports: 6,
  airingToday: 6,
  scheduler: 8,
  speed: 4,
  mediaRecommend: 8,
  library: 12,
  latest: 12,
  playing: 12,
  weeklyOverview: 4,
  cpu: 4,
  memory: 4,
  network: 4,
  quickActions: 4,
  systemInfo: 4,
}

const DEFAULT_LAYOUT_ORDER: BentoWidgetId[] = [
  'opsStatus',
  'storage',
  'mediaStatistic',
  'cloud115',
  'neowarp',
  'recentImports',
  'airingToday',
  'scheduler',
  'speed',
  'mediaRecommend',
  'library',
  'latest',
  'playing',
  'weeklyOverview',
  'cpu',
  'memory',
  'network',
  'quickActions',
  'systemInfo',
]

const LAYOUT_PRESETS: Array<{
  id: string
  label: string
  visible: BentoWidgetId[]
  spans: Partial<Record<BentoWidgetId, WidgetColSpan>>
}> = [
  {
    id: 'default',
    label: '默认精简',
    visible: ['opsStatus', 'storage', 'mediaStatistic', 'cloud115', 'neowarp', 'recentImports', 'airingToday'],
    spans: DEFAULT_WIDGET_SPANS,
  },
  {
    id: 'cloud_media',
    label: '云盘影音',
    visible: [
      'opsStatus',
      'cloud115',
      'neowarp',
      'airingToday',
      'recentImports',
      'mediaRecommend',
      'library',
      'latest',
      'playing',
    ],
    spans: {
      ...DEFAULT_WIDGET_SPANS,
      opsStatus: 12,
      cloud115: 4,
      neowarp: 8,
      airingToday: 6,
      recentImports: 6,
      mediaRecommend: 12,
      library: 12,
      latest: 12,
      playing: 12,
    },
  },
  {
    id: 'ops',
    label: '运维监控',
    visible: [
      'opsStatus',
      'storage',
      'cloud115',
      'systemInfo',
      'cpu',
      'memory',
      'network',
      'speed',
      'scheduler',
      'neowarp',
      'weeklyOverview',
      'quickActions',
    ],
    spans: {
      ...DEFAULT_WIDGET_SPANS,
      opsStatus: 12,
      storage: 4,
      cloud115: 4,
      systemInfo: 4,
      cpu: 4,
      memory: 4,
      network: 4,
      speed: 4,
      scheduler: 8,
      neowarp: 12,
      weeklyOverview: 8,
      quickActions: 4,
    },
  },
]

const COL_SPAN_OPTIONS: Array<{ value: WidgetColSpan; label: string }> = [
  { value: 4, label: '1/3' },
  { value: 6, label: '1/2' },
  { value: 8, label: '2/3' },
  { value: 12, label: '满宽' },
]

function getColSpanClass(span: WidgetColSpan): string {
  if (span === 4) return 'md:col-span-3 lg:col-span-4'
  if (span === 6) return 'md:col-span-3 lg:col-span-6'
  if (span === 8) return 'md:col-span-6 lg:col-span-8'
  return 'md:col-span-6 lg:col-span-12'
}

function getColSpanLabel(span: WidgetColSpan): string {
  return COL_SPAN_OPTIONS.find(opt => opt.value === span)?.label ?? '1/3'
}

/**
 * 智能 12 列紧凑装箱算法：
 * 1. 按当前可见卡片顺序执行 First-Fit 贪心装箱（优先精确凑满 12 列，其次用 4 列卡填补 8 列空洞，最后尝试任意可塞入卡片）；
 * 2. 对未凑满 12 列的孤立行微调卡片跨度（单张拉满 12 列，两张均分为 6+6 列），确保每行严丝合缝加满 12 列；
 * 3. 不增删任何已启用卡片。
 */
function autoArrangeWidgets(
  visibleIds: BentoWidgetId[],
  currentSpans: Partial<Record<BentoWidgetId, WidgetColSpan>>,
): { order: BentoWidgetId[]; spans: Partial<Record<BentoWidgetId, WidgetColSpan>> } {
  const rows: Array<Array<{ id: BentoWidgetId; span: WidgetColSpan }>> = []
  const pinnedTop = new Set<BentoWidgetId>()

  // 顶行态势带约定：若「运行态势」可见，自动排版优先以满宽 12 列置顶
  if (visibleIds.includes('opsStatus')) {
    rows.push([{ id: 'opsStatus', span: 12 }])
    pinnedTop.add('opsStatus')
  }

  // 核心概览约定：若「存储空间」与「媒体统计」均可见，自动排版优先将两者配对置顶（4 + 8 = 12 列）
  if (visibleIds.includes('storage') && visibleIds.includes('mediaStatistic')) {
    rows.push([
      { id: 'storage', span: 4 },
      { id: 'mediaStatistic', span: 8 },
    ])
    pinnedTop.add('storage')
    pinnedTop.add('mediaStatistic')
  }

  const remaining = visibleIds
    .filter(id => !pinnedTop.has(id))
    .map(id => ({
      id,
      span: (currentSpans[id] ?? DEFAULT_WIDGET_SPANS[id] ?? 4) as WidgetColSpan,
    }))

  while (remaining.length > 0) {
    const first = remaining.shift()!
    const row = [first]
    let used: number = first.span

    while (used < 12) {
      const left = 12 - used
      // 1. 优先精确填满本行剩余列数
      let matchIdx = remaining.findIndex(item => item.span === left)
      // 2. 剩余 8 列且无 8 列卡时，优先挑选 4 列卡以便后续凑成 4+4+4
      if (matchIdx === -1 && left === 8) {
        matchIdx = remaining.findIndex(item => item.span === 4)
      }
      // 3. 退而求其次，挑选任意能放进剩余空位的卡片
      if (matchIdx === -1) {
        matchIdx = remaining.findIndex(item => item.span <= left)
      }
      if (matchIdx === -1) break
      const [picked] = remaining.splice(matchIdx, 1)
      row.push(picked)
      used += picked.span
    }

    rows.push(row)
  }

  // 防小卡过度拉伸：若存在单张 4 列孤立行，尝试从某张 4+8 行拆出 4 列卡凑成 6+6，并让 8 列大卡自然扩为 12 列
  const loneFourIdx = rows.findIndex(r => r.length === 1 && r[0].span === 4)
  if (loneFourIdx >= 0) {
    const pairIdx = rows.findIndex(
      (r, idx) => idx !== loneFourIdx && r.length === 2 && r.some(item => item.span === 4) && r.some(item => item.span === 8),
    )
    if (pairIdx >= 0) {
      const donorRow = rows[pairIdx]
      const fourItemIdx = donorRow.findIndex(item => item.span === 4)
      const [fourItem] = donorRow.splice(fourItemIdx, 1)
      rows[loneFourIdx].push(fourItem)
    }
  }

  // 对孤立未满行微调 span，确保每一行严格加满 12 列
  for (const row of rows) {
    const sum = row.reduce((acc, item) => acc + item.span, 0)
    if (sum === 12) continue
    if (row.length === 1) {
      row[0].span = 12
    } else if (row.length === 2) {
      row[0].span = 6
      row[1].span = 6
    }
  }

  const nextOrder: BentoWidgetId[] = []
  const nextSpans: Partial<Record<BentoWidgetId, WidgetColSpan>> = { ...currentSpans }
  for (const row of rows) {
    for (const item of row) {
      nextOrder.push(item.id)
      nextSpans[item.id] = item.span
    }
  }
  return { order: nextOrder, spans: nextSpans }
}

function isValidSpan(v: unknown): v is WidgetColSpan {
  return v === 4 || v === 6 || v === 8 || v === 12
}

function loadLocalGridLayout(): PersistedGridLayout | null {
  try {
    if (typeof window === 'undefined' || typeof window.localStorage?.getItem !== 'function') return null
    const raw = window.localStorage.getItem(GRID_LAYOUT_STORAGE_KEY)
    if (!raw) return null
    const parsed = JSON.parse(raw) as PersistedGridLayout
    return parsed && typeof parsed === 'object' ? parsed : null
  } catch {
    return null
  }
}

function saveLocalGridLayout(layout: PersistedGridLayout) {
  try {
    if (typeof window !== 'undefined' && typeof window.localStorage?.setItem === 'function') {
      window.localStorage.setItem(GRID_LAYOUT_STORAGE_KEY, JSON.stringify(layout))
    }
  } catch {
    // ignore storage errors
  }
}

function unwrapArray<T>(res: unknown): T[] {
  if (Array.isArray(res)) return res as T[]
  if (res && typeof res === 'object') {
    const obj = res as Record<string, unknown>
    if (Array.isArray(obj.data)) return obj.data as T[]
    if (Array.isArray(obj.items)) return obj.items as T[]
    if (Array.isArray(obj.list)) return obj.list as T[]
  }
  return []
}

/**
 * 一体化所见即所得仪表板：
 * 支持实时拖拽换位、单卡宽度调节（1/3 · 1/2 · 2/3 · 满宽）、一键显隐/恢复卡片与 3 套快捷预设，
 * 并自动持久化至 /user/config/DashboardGridLayout（本地 localStorage 兜底）。
 */
export default function DashboardPage() {
  const queryClient = useQueryClient()
  const authUser = useAuthStore(s => s.user)
  // 普通成员（is_superuser === false）跳过后端 RequireAdmin 查询，彻底消除首页 403 Toast；未显式注入 user 的单测场景保持兼容
  const isSuperuser = authUser ? Boolean(authUser.is_superuser) : true
  const [cloudWarpBannerDismissed, setCloudWarpBannerDismissed] = useState<boolean>(() => {
    try {
      return typeof window !== 'undefined' && window.localStorage?.getItem(CLOUD_WARP_BANNER_DISMISSED_KEY) === '1'
    } catch {
      return false
    }
  })
  const handleDismissCloudWarpBanner = useCallback(() => {
    setCloudWarpBannerDismissed(true)
    try {
      window.localStorage?.setItem(CLOUD_WARP_BANNER_DISMISSED_KEY, '1')
    } catch {
      // ignore
    }
  }, [])
  const [isManualRefreshing, setIsManualRefreshing] = useState(false)
  const mountedRef = useRef(true)
  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
    }
  }, [])
  const [editLayout, setEditLayout] = useState(false)
  const [addCardOpen, setAddCardOpen] = useState(false)
  const [runningJobIds, setRunningJobIds] = useState<Set<string>>(() => new Set())
  const [undoToast, setUndoToast] = useState<{ id: string; message: string; snapshot: LayoutSnapshot } | null>(null)
  const [lastRefreshedAt, setLastRefreshedAt] = useState<number>(() => Date.now())
  const [draggingId, setDraggingId] = useState<BentoWidgetId | null>(null)
  const [dragOverId, setDragOverId] = useState<BentoWidgetId | null>(null)
  const [resizingState, setResizingState] = useState<{ id: BentoWidgetId; height: number } | null>(null)
  const lastLiveSwapRef = useRef<number>(0)
  const cardBodyRefs = useRef<Partial<Record<BentoWidgetId, HTMLDivElement | null>>>({})
  const undoTimerRef = useRef<number | null>(null)

  const [recommendSources, setRecommendSources] = useState<string[]>(() => loadLocalRecommendSources())
  const [recommendLibraryOrder, setRecommendLibraryOrder] = useState<LibraryRecommendOrder>(() =>
    loadLocalRecommendLibraryOrder(),
  )
  const [libraryShuffleSeed, setLibraryShuffleSeed] = useState(0)
  const [cachedRecommendItems, setCachedRecommendItems] = useState<DashboardRecommendSlideItem[]>([])
  const recommendSaveTimerRef = useRef<number | null>(null)
  const recommendDirtyRef = useRef(false)
  const recommendVersionRef = useRef(0)
  const recommendRemoteAbortRef = useRef<AbortController | null>(null)
  const pendingRecommendPayloadRef = useRef<{
    mode: 'single' | 'multi'
    sources: string[]
    library_order?: LibraryRecommendOrder
  } | null>(null)

  const [cpuHistory, setCpuHistory] = useState<number[]>([0, 0])
  const [memHistory, setMemHistory] = useState<number[]>([0, 0])
  const [netUpHistory, setNetUpHistory] = useState<number[]>([0, 0])
  const [netDownHistory, setNetDownHistory] = useState<number[]>([0, 0])

  const bentoWidgets = useUIStore(s => s.bentoWidgets)
  const toggleBentoWidget = useUIStore(s => s.toggleBentoWidget)
  const setBentoWidgetsVisible = useUIStore(s => s.setBentoWidgetsVisible)
  const resetBentoWidgets = useUIStore(s => s.resetBentoWidgets)
  const openLogModal = useUIStore(s => s.openLogModal)

  // 自定义排序与跨宽状态（本地优先初始化，后台同步 /user/config/DashboardGridLayout）
  // 仅在未自定义布局时采用新的默认顺序与紧凑横幅跨度，已保存布局完全保留
  const [layoutOrder, setLayoutOrder] = useState<BentoWidgetId[]>(() => {
    const saved = loadLocalGridLayout()
    const baseIds = DEFAULT_LAYOUT_ORDER
    if (saved?.order && Array.isArray(saved.order) && saved.order.length > 0) {
      const valid = saved.order.filter(id => baseIds.includes(id))
      for (const id of baseIds) {
        if (!valid.includes(id)) {
          if (id === 'opsStatus') {
            valid.unshift(id)
          } else {
            valid.push(id)
          }
        }
      }
      return valid
    }
    return baseIds
  })

  const [layoutSpans, setLayoutSpans] = useState<Partial<Record<BentoWidgetId, WidgetColSpan>>>(() => {
    const saved = loadLocalGridLayout()
    const merged: Partial<Record<BentoWidgetId, WidgetColSpan>> = { ...DEFAULT_WIDGET_SPANS }
    if (saved?.spans && typeof saved.spans === 'object') {
      for (const [k, v] of Object.entries(saved.spans)) {
        if (isValidSpan(v)) merged[k as BentoWidgetId] = v
      }
    }
    return merged
  })

  const [layoutHeights, setLayoutHeights] = useState<Partial<Record<BentoWidgetId, number>>>(() => {
    const saved = loadLocalGridLayout()
    const out: Partial<Record<BentoWidgetId, number>> = {}
    if (saved?.heights && typeof saved.heights === 'object') {
      for (const [k, v] of Object.entries(saved.heights)) {
        if (isValidHeight(v)) out[k as BentoWidgetId] = clampWidgetHeight(v)
      }
    }
    return out
  })

  const saveTimerRef = useRef<number | null>(null)
  const resizeCleanupRef = useRef<(() => void) | null>(null)
  const unmountedRef = useRef(false)
  // BUG-263: 追踪本地布局编辑版本号与 dirty 状态，并在用户编辑时取消在途的初始远端 GET，
  // 防止迟到的远端旧布局快照覆盖用户刚编辑并保存的本地/服务端布局。
  const layoutVersionRef = useRef(0)
  const layoutDirtyRef = useRef(false)
  const remoteLoadAbortRef = useRef<AbortController | null>(null)

  useEffect(() => {
    unmountedRef.current = false
    return () => {
      unmountedRef.current = true
      remoteLoadAbortRef.current?.abort()
      remoteLoadAbortRef.current = null
      recommendRemoteAbortRef.current?.abort()
      recommendRemoteAbortRef.current = null
      if (recommendSaveTimerRef.current) {
        window.clearTimeout(recommendSaveTimerRef.current)
        recommendSaveTimerRef.current = null
      }
      // 卸载前若存在尚未发出的防抖偏好保存，立即 keepalive 补发，避免刷新/跳详情返回时被远端旧值回滚
      if (pendingRecommendPayloadRef.current) {
        const pendingPayload = pendingRecommendPayloadRef.current
        pendingRecommendPayloadRef.current = null
        void api
          .post(`user/config/${RECOMMEND_SOURCE_REMOTE_CONFIG_KEY}`, pendingPayload, { keepalive: true })
          .catch(() => {
            // 卸载补发失败时本地 localStorage 仍已保存
          })
      }
      resizeCleanupRef.current?.()
      resizeCleanupRef.current = null
      if (undoTimerRef.current) {
        window.clearTimeout(undoTimerRef.current)
        undoTimerRef.current = null
      }
    }
  }, [])

  // 跨设备/重新登录同步推荐数据源偏好（本地 localStorage 优先初始化，服务端有合法配置时平滑对齐）
  useEffect(() => {
    let cancelled = false
    const controller = new AbortController()
    recommendRemoteAbortRef.current = controller
    const loadStartVersion = recommendVersionRef.current
    void api
      .get<{ data?: { value?: unknown } }>(`user/config/${RECOMMEND_SOURCE_REMOTE_CONFIG_KEY}`, undefined, {
        signal: controller.signal,
      })
      .then(res => {
        if (
          cancelled ||
          unmountedRef.current ||
          controller.signal.aborted ||
          recommendDirtyRef.current ||
          recommendVersionRef.current !== loadStartVersion
        ) {
          return
        }
        const parsed = parsePersistedRecommendSources(res?.data?.value)
        if (parsed) {
          setRecommendSources(prev => {
            const same = prev.length === parsed.length && prev.every((id, idx) => id === parsed[idx])
            if (same) return prev
            saveLocalRecommendSources(parsed)
            return parsed
          })
        }
        const parsedOrder = parsePersistedRecommendLibraryOrder(res?.data?.value)
        if (parsedOrder) {
          setRecommendLibraryOrder(prev => {
            if (prev === parsedOrder) return prev
            saveLocalRecommendLibraryOrder(parsedOrder)
            return parsedOrder
          })
        }
      })
      .catch(() => {
        // 远端无配置或请求已中止时保持本地兜底
      })
      .finally(() => {
        if (recommendRemoteAbortRef.current === controller) {
          recommendRemoteAbortRef.current = null
        }
      })
    return () => {
      cancelled = true
      controller.abort()
      if (recommendRemoteAbortRef.current === controller) {
        recommendRemoteAbortRef.current = null
      }
    }
  }, [])

  // 编辑态支持按 Esc 退出（添加卡片浮层打开时交由 Popover 优先消费 Esc）
  useEffect(() => {
    if (!editLayout) return
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key !== 'Escape' || e.defaultPrevented || addCardOpen) return
      setEditLayout(false)
      setAddCardOpen(false)
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [editLayout, addCardOpen])

  const persistLayout = useCallback(
    (
      nextOrder: BentoWidgetId[],
      nextSpans: Partial<Record<BentoWidgetId, WidgetColSpan>>,
      nextHeights?: Partial<Record<BentoWidgetId, number>>,
      nextHidden?: BentoWidgetId[],
    ) => {
      if (unmountedRef.current) return
      // 一旦用户产生本地布局编辑，立即递增编辑版本、标记 dirty 并中止在途初始远端 GET
      const saveVersion = ++layoutVersionRef.current
      layoutDirtyRef.current = true
      remoteLoadAbortRef.current?.abort()
      remoteLoadAbortRef.current = null

      const hidden =
        nextHidden ??
        useUIStore
          .getState()
          .bentoWidgets.filter(w => !w.visible)
          .map(w => w.id)
      const payload: PersistedGridLayout = {
        order: nextOrder,
        spans: nextSpans,
        heights: nextHeights,
        hidden,
      }
      saveLocalGridLayout(payload)
      if (saveTimerRef.current) window.clearTimeout(saveTimerRef.current)
      saveTimerRef.current = window.setTimeout(() => {
        void api
          .post('user/config/DashboardGridLayout', payload)
          .then(() => {
            if (unmountedRef.current) return
            // 仅当此 POST 对应当前最新编辑版本时同步本地与远端状态并清除 dirty
            if (saveVersion === layoutVersionRef.current) {
              layoutDirtyRef.current = false
              saveLocalGridLayout(payload)
            }
          })
          .catch(err => {
            if (unmountedRef.current) return
            toast.warning(
              '布局云端同步失败，已暂存本地',
              err instanceof Error && err.message.trim() ? err.message.trim() : '稍后刷新或再次调整将重试同步',
            )
          })
      }, 350)
    },
    [],
  )

  useEffect(() => {
    let cancelled = false
    const controller = new AbortController()
    remoteLoadAbortRef.current = controller
    const loadStartVersion = layoutVersionRef.current
    void api
      .get<{ data?: { value?: PersistedGridLayout } }>('user/config/DashboardGridLayout', undefined, {
        signal: controller.signal,
      })
      .then(res => {
        if (
          cancelled ||
          unmountedRef.current ||
          controller.signal.aborted ||
          layoutDirtyRef.current ||
          layoutVersionRef.current !== loadStartVersion
        ) {
          return
        }
        const remote = res?.data?.value
        if (!remote || typeof remote !== 'object') return
        const baseIds = DEFAULT_BENTO_WIDGETS.map(w => w.id)
        if (Array.isArray(remote.order) && remote.order.length > 0) {
          const valid = remote.order.filter(id => baseIds.includes(id))
          for (const id of baseIds) {
            if (!valid.includes(id)) {
              if (id === 'opsStatus') {
                valid.unshift(id)
              } else {
                valid.push(id)
              }
            }
          }
          setLayoutOrder(valid)
        }
        if (remote.spans && typeof remote.spans === 'object') {
          const nextSpans: Partial<Record<BentoWidgetId, WidgetColSpan>> = { ...DEFAULT_WIDGET_SPANS }
          for (const [k, v] of Object.entries(remote.spans)) {
            if (isValidSpan(v)) nextSpans[k as BentoWidgetId] = v
          }
          setLayoutSpans(nextSpans)
        }
        if (remote.heights && typeof remote.heights === 'object') {
          const nextHeights: Partial<Record<BentoWidgetId, number>> = {}
          for (const [k, v] of Object.entries(remote.heights)) {
            if (isValidHeight(v)) nextHeights[k as BentoWidgetId] = clampWidgetHeight(v)
          }
          setLayoutHeights(nextHeights)
        }
        if (Array.isArray(remote.hidden)) {
          const hiddenSet = new Set(remote.hidden)
          const current = useUIStore.getState().bentoWidgets
          for (const w of current) {
            const shouldVisible = !hiddenSet.has(w.id)
            if (w.visible !== shouldVisible) {
              useUIStore.getState().toggleBentoWidget(w.id)
            }
          }
        }
        saveLocalGridLayout(remote)
      })
      .catch(() => {
        // 远端无配置或请求已中止时保持本地兜底
      })
      .finally(() => {
        if (remoteLoadAbortRef.current === controller) {
          remoteLoadAbortRef.current = null
        }
      })
    return () => {
      cancelled = true
      controller.abort()
      if (remoteLoadAbortRef.current === controller) {
        remoteLoadAbortRef.current = null
      }
      if (saveTimerRef.current) window.clearTimeout(saveTimerRef.current)
    }
  }, [])

  const widgetMap = useMemo(() => new Map(bentoWidgets.map(w => [w.id, w])), [bentoWidgets])

  const orderedWidgets = useMemo(() => {
    const out = layoutOrder.map(id => widgetMap.get(id)).filter((w): w is (typeof bentoWidgets)[number] => Boolean(w))
    for (const w of bentoWidgets) {
      if (!out.some(x => x.id === w.id)) out.push(w)
    }
    return out
  }, [layoutOrder, widgetMap, bentoWidgets])

  const visibleWidgets = useMemo(() => orderedWidgets.filter(w => w.visible), [orderedWidgets])
  const hiddenWidgets = useMemo(() => orderedWidgets.filter(w => !w.visible), [orderedWidgets])
  const visibleSet = useMemo(() => new Set(visibleWidgets.map(w => w.id)), [visibleWidgets])

  const reorderWidgets = (sourceId: BentoWidgetId, targetId: BentoWidgetId) => {
    if (sourceId === targetId) return
    const next = [...orderedWidgets.map(w => w.id)]
    const fromIdx = next.indexOf(sourceId)
    const toIdx = next.indexOf(targetId)
    if (fromIdx < 0 || toIdx < 0) return
    const [moved] = next.splice(fromIdx, 1)
    next.splice(toIdx, 0, moved)
    setLayoutOrder(next)
    persistLayout(next, layoutSpans, layoutHeights)
  }

  /** 仅在当前可见卡片间精确前移/后移 1 格，绝不会被中间隐藏卡片吃掉步数 */
  const moveVisibleWidget = (id: BentoWidgetId, delta: -1 | 1) => {
    const visIds = visibleWidgets.map(w => w.id)
    const curVisIdx = visIds.indexOf(id)
    const targetVisIdx = curVisIdx + delta
    if (curVisIdx < 0 || targetVisIdx < 0 || targetVisIdx >= visIds.length) return
    const targetId = visIds[targetVisIdx]
    const allIds = [...orderedWidgets.map(w => w.id)]
    const fromAll = allIds.indexOf(id)
    const toAll = allIds.indexOf(targetId)
    if (fromAll < 0 || toAll < 0) return
    ;[allIds[fromAll], allIds[toAll]] = [allIds[toAll], allIds[fromAll]]
    setLayoutOrder(allIds)
    persistLayout(allIds, layoutSpans, layoutHeights)
  }

  const updateWidgetSpan = (id: BentoWidgetId, span: WidgetColSpan) => {
    const nextSpans = { ...layoutSpans, [id]: span }
    setLayoutSpans(nextSpans)
    persistLayout(
      orderedWidgets.map(w => w.id),
      nextSpans,
      layoutHeights,
    )
  }

  const updateWidgetHeight = useCallback(
    (id: BentoWidgetId, heightPx: number | null) => {
      const next = { ...layoutHeights }
      if (heightPx === null) {
        delete next[id]
      } else {
        next[id] = clampWidgetHeight(heightPx)
      }
      setLayoutHeights(next)
      persistLayout(
        orderedWidgets.map(w => w.id),
        layoutSpans,
        next,
      )
    },
    [layoutHeights, layoutSpans, orderedWidgets, persistLayout],
  )

  const stepWidgetHeight = (id: BentoWidgetId, delta: number) => {
    const currentExplicit = layoutHeights[id]
    const measured = cardBodyRefs.current[id]?.getBoundingClientRect().height
    const base = currentExplicit ?? (measured && measured > 80 ? clampWidgetHeight(measured) : 320)
    updateWidgetHeight(id, clampWidgetHeight(base + delta))
  }

  const startHeightResize = (id: BentoWidgetId, e: React.PointerEvent<HTMLDivElement>) => {
    e.preventDefault()
    e.stopPropagation()
    resizeCleanupRef.current?.()
    resizeCleanupRef.current = null

    const handleEl = e.currentTarget
    const pointerId = e.pointerId
    try {
      handleEl.setPointerCapture?.(pointerId)
    } catch {
      // 合成事件或不支持 pointer capture 时安全降级为 window 监听
    }
    const startY = e.clientY
    const measured = cardBodyRefs.current[id]?.getBoundingClientRect().height
    const initialH = layoutHeights[id] ?? (measured && measured > 80 ? Math.round(measured) : 320)
    let latestH = clampWidgetHeight(initialH, false)
    setResizingState({ id, height: latestH })

    const onMove = (ev: PointerEvent) => {
      if (unmountedRef.current || ev.pointerId !== pointerId) return
      latestH = clampWidgetHeight(initialH + (ev.clientY - startY), false)
      setResizingState({ id, height: latestH })
    }
    const cleanupListeners = () => {
      window.removeEventListener('pointermove', onMove)
      window.removeEventListener('pointerup', finish)
      window.removeEventListener('pointercancel', finish)
      window.removeEventListener('blur', finish)
      try {
        if (handleEl.hasPointerCapture?.(pointerId)) {
          handleEl.releasePointerCapture(pointerId)
        }
      } catch {
        // ignore
      }
    }
    const finish = () => {
      cleanupListeners()
      if (resizeCleanupRef.current === cleanupListeners) {
        resizeCleanupRef.current = null
      }
      if (unmountedRef.current) return
      const snapped = clampWidgetHeight(latestH, true)
      setResizingState(null)
      updateWidgetHeight(id, snapped)
    }
    resizeCleanupRef.current = cleanupListeners
    window.addEventListener('pointermove', onMove)
    window.addEventListener('pointerup', finish)
    window.addEventListener('pointercancel', finish)
    window.addEventListener('blur', finish)
  }

  const handleToggleVisible = (id: BentoWidgetId, insertPosition?: 'start' | 'end') => {
    const wasVisible = visibleSet.has(id)
    toggleBentoWidget(id)
    let nextOrder = orderedWidgets.map(w => w.id)
    if (!wasVisible && insertPosition) {
      // 新添加的卡片可置顶（立即可见）或放至可见列表末尾
      const otherVis = nextOrder.filter(x => x !== id && visibleSet.has(x))
      const otherHidden = nextOrder.filter(x => x !== id && !visibleSet.has(x))
      nextOrder = insertPosition === 'start' ? [id, ...otherVis, ...otherHidden] : [...otherVis, id, ...otherHidden]
      setLayoutOrder(nextOrder)
      if (otherHidden.length === 0) {
        setAddCardOpen(false)
      }
    }
    const hidden = useUIStore
      .getState()
      .bentoWidgets.filter(w => !w.visible)
      .map(w => w.id)
    persistLayout(nextOrder, layoutSpans, layoutHeights, hidden)
  }

  const captureLayoutSnapshot = useCallback((): LayoutSnapshot => {
    return {
      order: [...orderedWidgets.map(w => w.id)],
      spans: { ...layoutSpans },
      heights: { ...layoutHeights },
      visibleIds: visibleWidgets.map(w => w.id),
    }
  }, [orderedWidgets, layoutSpans, layoutHeights, visibleWidgets])

  const showUndoToast = useCallback((message: string, snapshot: LayoutSnapshot) => {
    if (undoTimerRef.current) window.clearTimeout(undoTimerRef.current)
    setUndoToast({
      id: `${Date.now()}-${Math.random().toString(36).slice(2, 6)}`,
      message,
      snapshot,
    })
    undoTimerRef.current = window.setTimeout(() => {
      setUndoToast(null)
      undoTimerRef.current = null
    }, 6000)
  }, [])

  const handleUndoLayout = useCallback(() => {
    if (!undoToast) return
    const { snapshot } = undoToast
    if (undoTimerRef.current) {
      window.clearTimeout(undoTimerRef.current)
      undoTimerRef.current = null
    }
    setUndoToast(null)
    const allIds = DEFAULT_BENTO_WIDGETS.map(w => w.id)
    const nextHidden = allIds.filter(id => !snapshot.visibleIds.includes(id))
    setBentoWidgetsVisible(snapshot.visibleIds)
    setLayoutOrder(snapshot.order)
    setLayoutSpans(snapshot.spans)
    setLayoutHeights(snapshot.heights)
    persistLayout(snapshot.order, snapshot.spans, snapshot.heights, nextHidden)
    toast.info('已撤销布局更改')
  }, [undoToast, setBentoWidgetsVisible, persistLayout])

  const dismissUndoToast = useCallback(() => {
    if (undoTimerRef.current) {
      window.clearTimeout(undoTimerRef.current)
      undoTimerRef.current = null
    }
    setUndoToast(null)
  }, [])

  const handleAutoArrange = () => {
    if (visibleWidgets.length === 0) return
    const prevSnapshot = captureLayoutSnapshot()
    const { order: arrangedVisible, spans: arrangedSpans } = autoArrangeWidgets(
      visibleWidgets.map(w => w.id),
      layoutSpans,
    )
    const nextOrder: BentoWidgetId[] = [...arrangedVisible, ...hiddenWidgets.map(w => w.id)]
    const nextHeights: Partial<Record<BentoWidgetId, number>> = {}
    setLayoutOrder(nextOrder)
    setLayoutSpans(arrangedSpans)
    setLayoutHeights(nextHeights)
    persistLayout(nextOrder, arrangedSpans, nextHeights)
    showUndoToast('已按 12 列自动整齐排版', prevSnapshot)
  }

  const applyPreset = (presetId: string) => {
    const preset = LAYOUT_PRESETS.find(p => p.id === presetId)
    if (!preset) return
    const prevSnapshot = captureLayoutSnapshot()
    const allIds = DEFAULT_BENTO_WIDGETS.map(w => w.id)
    const nextOrder: BentoWidgetId[] = [
      ...preset.visible,
      ...allIds.filter(id => !preset.visible.includes(id)),
    ]
    const nextSpans: Partial<Record<BentoWidgetId, WidgetColSpan>> = {
      ...DEFAULT_WIDGET_SPANS,
      ...preset.spans,
    }
    const nextHidden = allIds.filter(id => !preset.visible.includes(id))
    setBentoWidgetsVisible(preset.visible)
    setLayoutOrder(nextOrder)
    setLayoutSpans(nextSpans)
    setLayoutHeights({})
    persistLayout(nextOrder, nextSpans, {}, nextHidden)
    showUndoToast(`已套用「${preset.label}」布局`, prevSnapshot)
  }

  const handleResetAllLayout = () => {
    const prevSnapshot = captureLayoutSnapshot()
    resetBentoWidgets()
    const defaultOrder = [...DEFAULT_LAYOUT_ORDER]
    const defaultSpans = { ...DEFAULT_WIDGET_SPANS }
    const defaultHidden = DEFAULT_BENTO_WIDGETS.filter(w => !w.visible).map(w => w.id)
    setLayoutOrder(defaultOrder)
    setLayoutSpans(defaultSpans)
    setLayoutHeights({})
    persistLayout(defaultOrder, defaultSpans, {}, defaultHidden)
    showUndoToast('已恢复默认仪表板布局', prevSnapshot)
  }

  const storageQ = useQuery({
    queryKey: ['dashboard', 'storage'],
    queryFn: () => api.get<StorageStat>('dashboard/storage'),
    enabled: isSuperuser,
  })

  const cloud115UsageQ = useQuery({
    queryKey: ['storage', 'usage', 'u115'],
    queryFn: () => api.get<Cloud115AccountInfo>('storage/usage/u115'),
    enabled: isSuperuser,
    retry: false,
    staleTime: 60_000,
  })

  const cloud139UsageQ = useQuery({
    queryKey: ['storage', 'usage', 'u139'],
    queryFn: () => api.get<Cloud139StatusInfo>('storage/usage/u139').catch(() => null),
    enabled: isSuperuser,
    retry: false,
    staleTime: 60_000,
  })

  const cloudGuardQ = useQuery({
    queryKey: ['cloud', 'guard'],
    queryFn: async () => {
      const res: any = await api.get('cloud/guard')
      return (res?.data || res || null) as
        | (CloudGuardStatus & {
            tripped?: boolean
            reason?: string
            cooldown_end?: string
            cookie_expired?: boolean
            cookie_auth_error?: string
          })
        | null
    },
    enabled: isSuperuser,
    refetchInterval: isSuperuser ? 30_000 : false,
    retry: false,
  })

  const subscribesQ = useQuery({
    queryKey: SUBSCRIBE_LIST_QUERY_KEY,
    queryFn: async () => unwrapArray<SubscribeItem>(await api.get('subscribe/')),
    enabled: visibleSet.has('opsStatus') || visibleSet.has('airingToday'),
    staleTime: 30_000,
    retry: false,
  })

  const calendarQ = useQuery({
    queryKey: SUBSCRIBE_CALENDAR_QUERY_KEY,
    queryFn: async () => unwrapArray<SubscribeCalendarItem>(await api.get('subscribe/calendar')),
    enabled: visibleSet.has('airingToday'),
    staleTime: 60_000,
    retry: false,
  })

  const activeDownloadsQ = useQuery({
    queryKey: ACTIVE_DOWNLOADS_QUERY_KEY,
    queryFn: async () => unwrapArray<DownloadingTask>(await api.get('download/', { status: 'active' })),
    enabled: isSuperuser && visibleSet.has('opsStatus'),
    refetchInterval: isSuperuser && visibleSet.has('opsStatus') ? 15_000 : false,
    refetchIntervalInBackground: false,
    retry: false,
  })

  const siteStatsQ = useQuery({
    queryKey: ['dashboard', 'siteStats'],
    queryFn: async () => unwrapArray<SiteStatisticItem>(await api.get('site/statistic')),
    enabled: isSuperuser && visibleSet.has('opsStatus'),
    staleTime: 60_000,
    retry: false,
  })

  const statQ = useQuery({
    queryKey: ['dashboard', 'statistic'],
    queryFn: () => api.get<MediaStatistic>('dashboard/statistic'),
    enabled: isSuperuser && visibleSet.has('mediaStatistic'),
  })

  const libraryRecommendSourcesQ = useQuery({
    queryKey: ['dashboard', 'recommend', 'library', 'sources'],
    queryFn: async () => unwrapArray<LibraryRecommendSource>(await api.get('recommend/library/sources')),
    enabled: visibleSet.has('mediaRecommend'),
    staleTime: 5 * 60_000,
    retry: false,
  })

  const configuredLibrarySources = useMemo(
    () => libraryRecommendSourcesQ.data || [],
    [libraryRecommendSourcesQ.data],
  )

  const dynamicLibrarySources = useMemo(
    () => buildDynamicLibrarySources(configuredLibrarySources),
    [configuredLibrarySources],
  )

  const activeRecommendSourceConfigs = useMemo<DashboardRecommendSource[]>(
    () =>
      recommendSources
        .map(id => resolveRecommendSourceById(id, dynamicLibrarySources))
        .filter((s): s is DashboardRecommendSource => Boolean(s)),
    [recommendSources, dynamicLibrarySources],
  )

  const recommendQueries = useQueries({
    queries: activeRecommendSourceConfigs.map(src => {
      const isLibrary = src.platform === 'library'
      const params = isLibrary
        ? {
            ...(src.apiParams || {}),
            order: recommendLibraryOrder,
            count: 20,
            with_backdrop: 1,
          }
        : {
            ...(src.apiParams || {}),
            with_backdrop: 1,
          }
      return {
        queryKey: isLibrary
          ? (['dashboard', 'recommend', src.id, recommendLibraryOrder, recommendLibraryOrder === 'random' ? libraryShuffleSeed : 0] as const)
          : (['dashboard', 'recommend', src.id] as const),
        queryFn: async ({ signal }) => unwrapArray<MediaItem>(await api.get(src.apiPath, params, { signal })),
        enabled: visibleSet.has('mediaRecommend'),
        staleTime: isLibrary && recommendLibraryOrder === 'random' ? 0 : 5 * 60_000,
        retry: false,
      }
    }),
  })

  const recommendDataSignature = recommendQueries
    .map((q, idx) => `${activeRecommendSourceConfigs[idx]?.id || idx}:${q.dataUpdatedAt}:${q.data?.length ?? 0}`)
    .join('|')

  const mergedRecommendItems = useMemo(() => {
    const buckets = activeRecommendSourceConfigs.map((source, idx) => ({
      source,
      items: recommendQueries[idx]?.data || [],
    }))
    return mergeRecommendSlides(buckets)
    // 仅在选中源配置或任一查询数据更新时重算，避免 useQueries 每次返回新数组引用触发无效重渲染
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [activeRecommendSourceConfigs, recommendDataSignature])

  useEffect(() => {
    if (mergedRecommendItems.length > 0) {
      setCachedRecommendItems(prev => (prev === mergedRecommendItems ? prev : mergedRecommendItems))
    }
  }, [mergedRecommendItems])

  const recommendLoading =
    recommendQueries.length > 0 &&
    mergedRecommendItems.length === 0 &&
    recommendQueries.some(q => q.isLoading)
  const recommendFetching = recommendQueries.some(q => q.isFetching)
  const recommendError =
    recommendQueries.length > 0 &&
    mergedRecommendItems.length === 0 &&
    !recommendLoading &&
    recommendQueries.some(q => q.isError)
  const displayRecommendItems =
    mergedRecommendItems.length > 0
      ? mergedRecommendItems
      : recommendLoading
        ? cachedRecommendItems
        : []

  const recentImportsQ = useQuery({
    queryKey: ['history', 'transfer', 'dashboard'],
    queryFn: async () => {
      const res = await api.get<{ data?: { list?: TransferHistoryItem[] }; list?: TransferHistoryItem[] }>(
        'history/transfer',
        { page: 1, count: 5 },
      )
      return res?.data?.list || res?.list || (Array.isArray(res) ? res : [])
    },
    enabled: isSuperuser && visibleSet.has('recentImports'),
  })

  const dlQ = useQuery({
    queryKey: ['dashboard', 'downloader'],
    queryFn: () => api.get<DownloaderInfo>('dashboard/downloader'),
    enabled: isSuperuser && (visibleSet.has('opsStatus') || visibleSet.has('speed')),
    refetchInterval: isSuperuser && (visibleSet.has('opsStatus') || visibleSet.has('speed')) ? 5000 : false,
  })

  const scheduleQ = useQuery({
    queryKey: ['dashboard', 'schedule'],
    queryFn: async () => unwrapArray<DashboardScheduleItem>(await api.get('dashboard/schedule')),
    enabled: isSuperuser && visibleSet.has('scheduler'),
    refetchInterval: isSuperuser && visibleSet.has('scheduler') ? 15000 : false,
  })

  const warpQ = useQuery({
    queryKey: ['mediaproxy', 'metrics'],
    queryFn: async () => normalizeNeoWarpMetrics(await api.get<RawNeoWarpMetrics>('mediaproxy/metrics')),
    enabled: isSuperuser && visibleSet.has('neowarp'),
    refetchInterval: isSuperuser && visibleSet.has('neowarp') ? 15000 : false,
  })

  const libraryQ = useQuery({
    queryKey: ['mediaserver', 'library'],
    queryFn: async () => unwrapArray<MediaServerLibraryItem>(await api.get('mediaserver/library')),
    enabled: visibleSet.has('library'),
    retry: false,
  })

  const latestQ = useQuery({
    queryKey: ['mediaserver', 'latest'],
    queryFn: async () => unwrapArray<MediaServerLatestItem>(await api.get('mediaserver/latest')),
    enabled: visibleSet.has('latest'),
    retry: false,
  })

  const playingQ = useQuery({
    queryKey: ['mediaserver', 'playing'],
    queryFn: async () => unwrapArray<MediaServerPlayingItem>(await api.get('mediaserver/playing')),
    enabled: visibleSet.has('playing'),
    refetchInterval: 20000,
    retry: false,
  })

  const weeklyQ = useQuery({
    queryKey: ['dashboard', 'transfer', 7],
    queryFn: async () => {
      const res = await api.get<number[]>('dashboard/transfer', { days: 7 })
      return Array.isArray(res) ? res : []
    },
    enabled: isSuperuser && visibleSet.has('weeklyOverview'),
  })

  const cpuQ = useQuery({
    queryKey: ['dashboard', 'cpu'],
    queryFn: () => api.get<number>('dashboard/cpu'),
    enabled: isSuperuser && visibleSet.has('cpu'),
    refetchInterval: isSuperuser && visibleSet.has('cpu') ? 4000 : false,
  })

  const memoryQ = useQuery({
    queryKey: ['dashboard', 'memory'],
    queryFn: () => api.get<DashboardMemoryPayload>('dashboard/memory'),
    enabled: isSuperuser && visibleSet.has('memory'),
    refetchInterval: isSuperuser && visibleSet.has('memory') ? 4000 : false,
  })

  const networkQ = useQuery({
    queryKey: ['dashboard', 'network'],
    queryFn: () => api.get<number[]>('dashboard/network'),
    enabled: isSuperuser && visibleSet.has('network'),
    refetchInterval: isSuperuser && visibleSet.has('network') ? 4000 : false,
  })

  const systemQ = useQuery({
    queryKey: ['dashboard', 'system'],
    queryFn: () => api.get<DashboardSystemPayload>('dashboard/system'),
    enabled: isSuperuser && visibleSet.has('systemInfo'),
  })

  // 未连接 115（且无其他活跃云盘）且未启用 302 直链反代时，将 2 张空/全 0.0% 大卡片合并为可折叠的单行引导条
  const shouldCollapseCloudAndWarp = useMemo(() => {
    if (editLayout || !isSuperuser) return false
    if (!visibleSet.has('cloud115') || !visibleSet.has('neowarp')) return false
    if (cloud115UsageQ.isLoading || cloudGuardQ.isLoading || warpQ.isLoading) return false
    if (!cloud115UsageQ.isFetched || !cloudGuardQ.isFetched || !warpQ.isFetched) return false
    if (cloud115UsageQ.isError || cloudGuardQ.isError || warpQ.isError) return false

    const effective115 = cloud115UsageQ.data?.configured
      ? cloud115UsageQ.data
      : cloudGuardQ.data?.account || cloud115UsageQ.data
    const is115Configured = Boolean(
      effective115?.configured ||
        effective115?.user_name ||
        effective115?.user_id ||
        (effective115?.total || 0) > 0 ||
        (cloudGuardQ.data?.state !== 'unconfigured' && (cloudGuardQ.data?.has_cookie || cloudGuardQ.data?.has_openapi)),
    )
    const is139Configured = Boolean(cloud139UsageQ.data?.configured)
    const warp = warpQ.data
    const isWarpInactive =
      !warp?.enabled &&
      (warp?.requests_today ?? 0) === 0 &&
      (warp?.mediainfo_cached ?? 0) === 0 &&
      (warp?.redirect_hit_rate ?? 0) === 0 &&
      (warp?.avg_latency_ms ?? 0) === 0

    return !is115Configured && !is139Configured && isWarpInactive
  }, [
    editLayout,
    isSuperuser,
    visibleSet,
    cloud115UsageQ.isLoading,
    cloud115UsageQ.isFetched,
    cloud115UsageQ.isError,
    cloud115UsageQ.data,
    cloudGuardQ.isLoading,
    cloudGuardQ.isFetched,
    cloudGuardQ.isError,
    cloudGuardQ.data,
    cloud139UsageQ.data,
    warpQ.isLoading,
    warpQ.isFetched,
    warpQ.isError,
    warpQ.data,
  ])

  const firstCollapsedCloudWarpId = useMemo<BentoWidgetId | null>(() => {
    if (!shouldCollapseCloudAndWarp) return null
    return visibleWidgets.find(w => w.id === 'cloud115' || w.id === 'neowarp')?.id ?? null
  }, [shouldCollapseCloudAndWarp, visibleWidgets])

  // 聚合最新刷新时间（供顶栏低噪展示）
  const latestDataUpdatedAt = Math.max(
    lastRefreshedAt,
    storageQ.dataUpdatedAt,
    cloud115UsageQ.dataUpdatedAt,
    cloudGuardQ.dataUpdatedAt,
    dlQ.dataUpdatedAt,
    statQ.dataUpdatedAt,
    recentImportsQ.dataUpdatedAt,
    warpQ.dataUpdatedAt,
    calendarQ.dataUpdatedAt,
    scheduleQ.dataUpdatedAt,
  )

  const refreshedTimeLabel = useMemo(() => {
    const d = new Date(latestDataUpdatedAt)
    if (Number.isNaN(d.getTime())) return ''
    return d.toLocaleTimeString('zh-CN', { hour12: false, hour: '2-digit', minute: '2-digit', second: '2-digit' })
  }, [latestDataUpdatedAt])

  // OpsStatusStrip 实时态势聚合
  const activeSubCount = useMemo(
    () => (subscribesQ.data || []).filter(s => s.state === 'R' || s.state === 'N').length,
    [subscribesQ.data],
  )
  const totalSubCount = subscribesQ.data?.length ?? 0
  const activeDownloadCount = activeDownloadsQ.data?.length ?? 0
  const failedSiteCount = useMemo(
    () =>
      (siteStatsQ.data || []).filter(
        s => Boolean(s.circuit_open) || s.lst_state === 1 || (typeof s.consecutive_fails === 'number' && s.consecutive_fails > 0),
      ).length,
    [siteStatsQ.data],
  )
  const cloud115IssueLabel = useMemo(() => {
    const issues: string[] = []
    const g = cloudGuardQ.data
    if (g?.tripped || g?.state === 'cooldown' || g?.state === 'openapi_cooldown') issues.push('115 冷却中')
    else if (g?.state === 'unconfigured') {
      // 未配置 115 云盘属于正常空闲态，不计入仪表板异常告警
    } else if (g?.cookie_expired) issues.push('115 Cookie 已过期')
    else if (g?.state === 'degraded') issues.push('115 通道降级')
    else if (cloudGuardQ.isError) issues.push('115 状态异常')
    const c139 = cloud139UsageQ.data
    if (c139?.configured && c139.healthy === false) issues.push('移动云盘异常')
    return issues.length > 0 ? issues.join(' · ') : null
  }, [cloudGuardQ.data, cloudGuardQ.isError, cloud139UsageQ.data])

  useEffect(() => {
    if (typeof cpuQ.data === 'number' && Number.isFinite(cpuQ.data)) {
      setCpuHistory(prev => [...prev.slice(-29), cpuQ.data!])
    }
  }, [cpuQ.data, cpuQ.dataUpdatedAt])

  useEffect(() => {
    if (memoryQ.data) {
      const val =
        typeof memoryQ.data.memory_usage === 'number' && memoryQ.data.memory_usage > 0
          ? memoryQ.data.memory_usage
          : memoryQ.data.process_sys && memoryQ.data.process_memory
            ? (memoryQ.data.process_memory / memoryQ.data.process_sys) * 100
            : 0
      setMemHistory(prev => [...prev.slice(-29), val])
    }
  }, [memoryQ.data, memoryQ.dataUpdatedAt])

  useEffect(() => {
    if (Array.isArray(networkQ.data) && networkQ.data.length >= 2) {
      setNetUpHistory(prev => [...prev.slice(-29), Number(networkQ.data![0]) || 0])
      setNetDownHistory(prev => [...prev.slice(-29), Number(networkQ.data![1]) || 0])
    }
  }, [networkQ.data, networkQ.dataUpdatedAt])

  const triggerJobMut = useMutation({
    mutationFn: (jobid: string) => api.get<{ success?: boolean; message?: string }>('system/runscheduler', { jobid }),
    onMutate: jobid => {
      setRunningJobIds(prev => {
        const next = new Set(prev)
        next.add(jobid)
        return next
      })
    },
    onSuccess: res => {
      if (res?.success === false) toast.warning(res.message || '触发任务失败')
      else toast.success(res?.message || '后台任务已触发')
      void queryClient.invalidateQueries({ queryKey: ['dashboard', 'schedule'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '触发任务失败'),
    onSettled: (_data, _err, jobid) => {
      setRunningJobIds(prev => {
        if (!prev.has(jobid)) return prev
        const next = new Set(prev)
        next.delete(jobid)
        return next
      })
    },
  })

  const handleTriggerJob = useCallback(
    (jobId: string) => {
      if (runningJobIds.has(jobId)) return
      triggerJobMut.mutate(jobId)
    },
    [runningJobIds, triggerJobMut],
  )

  const persistRecommendPreference = useCallback((nextSources: string[], nextOrder: LibraryRecommendOrder) => {
    const saveVersion = ++recommendVersionRef.current
    recommendDirtyRef.current = true
    recommendRemoteAbortRef.current?.abort()
    recommendRemoteAbortRef.current = null

    const payload: { mode: 'single' | 'multi'; sources: string[]; library_order?: LibraryRecommendOrder } = {
      mode: nextSources.length > 1 ? 'multi' : 'single',
      sources: nextSources,
    }
    if (hasLibraryRecommendSource(nextSources) || nextOrder === 'random') {
      payload.library_order = nextOrder
    }
    pendingRecommendPayloadRef.current = payload
    if (recommendSaveTimerRef.current) window.clearTimeout(recommendSaveTimerRef.current)
    recommendSaveTimerRef.current = window.setTimeout(() => {
      recommendSaveTimerRef.current = null
      pendingRecommendPayloadRef.current = null
      void api
        .post(`user/config/${RECOMMEND_SOURCE_REMOTE_CONFIG_KEY}`, payload)
        .then(() => {
          if (unmountedRef.current) return
          if (saveVersion === recommendVersionRef.current) {
            recommendDirtyRef.current = false
          }
        })
        .catch(() => {
          // 远端同步失败时保留本地 localStorage 持久化，静默降级
        })
    }, 350)
  }, [])

  const handleChangeRecommendSources = useCallback(
    (nextIds: string[]) => {
      const normalized = saveLocalRecommendSources(nextIds)
      setRecommendSources(normalized)
      persistRecommendPreference(normalized, recommendLibraryOrder)
    },
    [persistRecommendPreference, recommendLibraryOrder],
  )

  const handleChangeRecommendLibraryOrder = useCallback(
    (nextOrder: LibraryRecommendOrder) => {
      const normalized = saveLocalRecommendLibraryOrder(nextOrder)
      setRecommendLibraryOrder(normalized)
      if (normalized === 'random') {
        setLibraryShuffleSeed(s => s + 1)
      }
      persistRecommendPreference(recommendSources, normalized)
    },
    [persistRecommendPreference, recommendSources],
  )

  const handleShuffleRecommendLibrary = useCallback(() => {
    setLibraryShuffleSeed(s => s + 1)
  }, [])

  const openGlobalShortcut = (modal: ActiveShortcutModal) => {
    if (typeof window !== 'undefined') {
      window.dispatchEvent(new CustomEvent('mp:open-shortcut', { detail: modal }))
    }
  }

  const refreshAll = async () => {
    if (isManualRefreshing) return
    setIsManualRefreshing(true)
    setLastRefreshedAt(Date.now())
    try {
      await Promise.allSettled([
        queryClient.invalidateQueries({ queryKey: ['dashboard'] }),
        queryClient.invalidateQueries({ queryKey: ['mediaproxy'] }),
        queryClient.invalidateQueries({ queryKey: ['mediaserver'] }),
        queryClient.invalidateQueries({ queryKey: ['cloud', 'guard'] }),
        queryClient.invalidateQueries({ queryKey: ['history', 'transfer', 'dashboard'] }),
        queryClient.invalidateQueries({ queryKey: ['storage', 'usage', 'u115'] }),
        queryClient.invalidateQueries({ queryKey: ['download'] }),
        invalidateSubscribeQueries(queryClient),
        new Promise(resolve => window.setTimeout(resolve, 360)),
      ])
    } finally {
      if (mountedRef.current) {
        setLastRefreshedAt(Date.now())
        setIsManualRefreshing(false)
      }
    }
  }

  const renderWidgetContent = (id: BentoWidgetId, hasCustomHeight: boolean, span: WidgetColSpan): React.ReactNode => {
    switch (id) {
      case 'opsStatus':
        return (
          <OpsStatusStrip
            dl={dlQ.data}
            activeSubCount={activeSubCount}
            totalSubCount={totalSubCount}
            activeDownloadCount={activeDownloadCount}
            failedSiteCount={failedSiteCount}
            cloud115IssueLabel={cloud115IssueLabel}
            storage={storageQ.data}
            cloud115={cloud115UsageQ.data}
            cloud139={cloud139UsageQ.data}
            loading={subscribesQ.isLoading && activeDownloadsQ.isLoading}
            colSpan={span}
          />
        )
      case 'storage':
        return (
          <StorageWidget
            storage={storageQ.data}
            cloud115={cloud115UsageQ.data}
            hideCloud115Summary={visibleSet.has('cloud115')}
            loading={storageQ.isLoading}
            error={storageQ.isError ? storageQ.error || true : null}
            retrying={storageQ.isFetching && !storageQ.isLoading}
            onRetry={() => void storageQ.refetch()}
          />
        )
      case 'cloud115':
        return (
          <Cloud115Widget
            account={cloud115UsageQ.data}
            guard={cloudGuardQ.data}
            cloud139={cloud139UsageQ.data}
            loading={cloud115UsageQ.isLoading && !cloudGuardQ.data && !cloud115UsageQ.isError}
            error={cloud115UsageQ.isError ? cloud115UsageQ.error || true : null}
            guardError={cloudGuardQ.isError ? cloudGuardQ.error || true : null}
            retrying={(cloud115UsageQ.isFetching || cloudGuardQ.isFetching || cloud139UsageQ.isFetching) && !cloud115UsageQ.isLoading}
            onRetry={() => {
              void cloud115UsageQ.refetch()
              void cloudGuardQ.refetch()
              void cloud139UsageQ.refetch()
            }}
          />
        )
      case 'mediaStatistic':
        return (
          <MediaStatisticWidget
            stat={statQ.data}
            loading={statQ.isLoading}
            error={statQ.isError ? statQ.error || true : null}
            retrying={statQ.isFetching && !statQ.isLoading}
            onRetry={() => void statQ.refetch()}
          />
        )
      case 'mediaRecommend':
        return (
          <MediaRecommendHeroWidget
            items={displayRecommendItems}
            loading={recommendLoading && displayRecommendItems.length === 0}
            fetching={recommendFetching && (!recommendLoading || displayRecommendItems.length > 0)}
            error={recommendError}
            hasCustomHeight={hasCustomHeight}
            sourcePath={recommendSources[0]}
            selectedSourceIds={recommendSources}
            librarySources={configuredLibrarySources}
            libraryOrder={recommendLibraryOrder}
            onChangeSource={path => handleChangeRecommendSources([path])}
            onChangeSources={handleChangeRecommendSources}
            onChangeLibraryOrder={handleChangeRecommendLibraryOrder}
            onShuffleLibrary={handleShuffleRecommendLibrary}
            onRetry={() => {
              for (const q of recommendQueries) {
                void q.refetch()
              }
            }}
          />
        )
      case 'recentImports':
        return (
          <RecentImportsWidget
            items={recentImportsQ.data || []}
            loading={recentImportsQ.isLoading}
            error={recentImportsQ.isError ? recentImportsQ.error || true : null}
            retrying={recentImportsQ.isFetching && !recentImportsQ.isLoading}
            onRetry={() => void recentImportsQ.refetch()}
          />
        )
      case 'airingToday':
        return (
          <AiringTodayWidget
            calendarItems={calendarQ.data || []}
            subscribes={subscribesQ.data || []}
            loading={calendarQ.isLoading && subscribesQ.isLoading}
            error={calendarQ.isError && subscribesQ.isError ? calendarQ.error || subscribesQ.error || true : null}
            retrying={(calendarQ.isFetching || subscribesQ.isFetching) && !calendarQ.isLoading}
            onRetry={() => {
              void calendarQ.refetch()
              void subscribesQ.refetch()
            }}
          />
        )
      case 'speed':
        return (
          <SpeedWidget
            dl={dlQ.data}
            loading={dlQ.isLoading}
            error={dlQ.isError ? dlQ.error || true : null}
            retrying={dlQ.isFetching && !dlQ.isLoading}
            onRetry={() => void dlQ.refetch()}
          />
        )
      case 'scheduler':
        return (
          <SchedulerWidget
            jobs={scheduleQ.data || []}
            loading={scheduleQ.isLoading}
            runningJobIds={runningJobIds}
            hasCustomHeight={hasCustomHeight}
            onTrigger={handleTriggerJob}
            error={scheduleQ.isError ? scheduleQ.error || true : null}
            retrying={scheduleQ.isFetching && !scheduleQ.isLoading}
            onRetry={() => void scheduleQ.refetch()}
          />
        )
      case 'neowarp':
        return (
          <NeoWarpWidget
            warp={warpQ.data}
            loading={warpQ.isLoading}
            error={warpQ.isError ? warpQ.error || true : null}
            retrying={warpQ.isFetching && !warpQ.isLoading}
            onRetry={() => void warpQ.refetch()}
          />
        )
      case 'library':
        return (
          <MediaServerLibraryWidget
            items={libraryQ.data || []}
            loading={libraryQ.isLoading}
            error={libraryQ.isError ? libraryQ.error || true : null}
            retrying={libraryQ.isFetching && !libraryQ.isLoading}
            onRetry={() => void libraryQ.refetch()}
          />
        )
      case 'latest':
        return (
          <MediaServerLatestWidget
            items={latestQ.data || []}
            loading={latestQ.isLoading}
            error={latestQ.isError ? latestQ.error || true : null}
            retrying={latestQ.isFetching && !latestQ.isLoading}
            onRetry={() => void latestQ.refetch()}
          />
        )
      case 'playing':
        return (
          <PlayingWidget
            items={playingQ.data || []}
            loading={playingQ.isLoading}
            error={playingQ.isError ? playingQ.error || true : null}
            retrying={playingQ.isFetching && !playingQ.isLoading}
            onRetry={() => void playingQ.refetch()}
          />
        )
      case 'weeklyOverview':
        return (
          <WeeklyOverviewWidget
            counts={weeklyQ.data || []}
            loading={weeklyQ.isLoading}
            error={weeklyQ.isError ? weeklyQ.error || true : null}
            retrying={weeklyQ.isFetching && !weeklyQ.isLoading}
            onRetry={() => void weeklyQ.refetch()}
          />
        )
      case 'cpu':
        return (
          <CpuWidget
            history={cpuHistory}
            error={cpuQ.isError ? cpuQ.error || true : null}
            retrying={cpuQ.isFetching && !cpuQ.isLoading}
            onRetry={() => void cpuQ.refetch()}
          />
        )
      case 'memory':
        return (
          <MemoryWidget
            history={memHistory}
            latest={memoryQ.data}
            error={memoryQ.isError ? memoryQ.error || true : null}
            retrying={memoryQ.isFetching && !memoryQ.isLoading}
            onRetry={() => void memoryQ.refetch()}
          />
        )
      case 'network':
        return (
          <NetworkWidget
            upHistory={netUpHistory}
            downHistory={netDownHistory}
            error={networkQ.isError ? networkQ.error || true : null}
            retrying={networkQ.isFetching && !networkQ.isLoading}
            onRetry={() => void networkQ.refetch()}
          />
        )
      case 'quickActions':
        return (
          <QuickActionsWidget
            onOpenLogs={() => openLogModal({ scope: 'all' })}
            onOpenShortcut={openGlobalShortcut}
          />
        )
      case 'systemInfo':
        return (
          <SystemInfoWidget
            sys={systemQ.data}
            loading={systemQ.isLoading}
            error={systemQ.isError ? systemQ.error || true : null}
            retrying={systemQ.isFetching && !systemQ.isLoading}
            onRetry={() => void systemQ.refetch()}
          />
        )
      default:
        return null
    }
  }

  return (
    <div className="space-y-4">
      <PageHeader
        title="仪表板"
        actions={
          <>
            {refreshedTimeLabel && (
              <span
                data-testid="dashboard-last-refreshed"
                className="hidden md:inline-flex items-center mp-text-ui text-[var(--fg-muted)] tabular-nums"
              >
                更新于 {refreshedTimeLabel}
              </span>
            )}
            <Button
              variant="ghost"
              size="sm"
              onClick={() => void refreshAll()}
              aria-label="刷新仪表板"
              aria-busy={isManualRefreshing}
            >
              <RefreshCw className={cn('h-3.5 w-3.5', isManualRefreshing && 'animate-spin')} />
              <span className="hidden sm:inline">刷新</span>
            </Button>
            <Button
              variant={editLayout ? 'primary' : 'secondary'}
              size="sm"
              onClick={() =>
                setEditLayout(v => {
                  if (v) setAddCardOpen(false)
                  return !v
                })
              }
            >
              {editLayout ? <Check className="h-3.5 w-3.5" /> : <LayoutGrid className="h-3.5 w-3.5" />}
              <span>{editLayout ? '完成编辑' : '自定义'}</span>
            </Button>
          </>
        }
      />

      {!editLayout && (
        <SiteAuthRequiredNotice
          variant="compact"
          description="站点管理、资源搜索与自动订阅等功能需完成站点认证后方可使用。"
          actionLabel="前往认证"
        />
      )}

      {/* 布局变更撤销浮动 Toast（支持一键回滚预设 / 自动排版 / 恢复默认） */}
      {undoToast && (
        <div
          role="status"
          aria-live="polite"
          data-testid="dashboard-undo-toast"
          className="fixed bottom-[calc(var(--safe-bottom)+74px)] lg:bottom-[calc(var(--safe-bottom)+18px)] left-1/2 xl:left-[calc(50%+var(--mp-sidebar-offset,0px)/2)] -translate-x-1/2 z-[var(--z-toast)] mp-anim-toast-in flex items-center gap-2 rounded-full pl-3.5 pr-2 py-1.5 bg-[var(--bg-elevated)] border border-[var(--border-strong)] [box-shadow:var(--menu-shadow)] text-[13px] max-w-[calc(100vw-24px)]"
        >
          <span className="font-medium text-[var(--fg-primary)] truncate">{undoToast.message}</span>
          <button
            type="button"
            onClick={handleUndoLayout}
            className="mp-touch-target inline-flex items-center gap-1 h-7 px-2.5 rounded-full bg-[var(--accent-soft)] text-[var(--accent-text)] hover:bg-[var(--accent-primary)] hover:text-[var(--accent-fg)] text-xs font-semibold transition-colors cursor-pointer shrink-0 focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-1"
          >
            <Undo2 className="h-3 w-3" />
            <span>撤销</span>
          </button>
          <button
            type="button"
            aria-label="关闭撤销提示"
            onClick={dismissUndoToast}
            className="mp-touch-target h-6 w-6 rounded-full inline-flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)] transition-colors cursor-pointer shrink-0 focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-1"
          >
            <X className="h-3.5 w-3.5" />
          </button>
        </div>
      )}

      {/* 一体化所见即所得编辑工具条 */}
      {editLayout && (
        <div className="mp-card px-3.5 py-2.5 flex flex-wrap items-center justify-between gap-2 border-[var(--tile-selected-border)]">
          <div className="flex items-center gap-2 flex-wrap">
            <span className="text-xs font-medium text-[var(--fg-secondary)]">布局预设</span>
            <div className="mp-tab-groove inline-flex items-center gap-0.5 p-[2px]">
              {LAYOUT_PRESETS.map(p => (
                <button
                  key={p.id}
                  type="button"
                  onClick={() => applyPreset(p.id)}
                  className="mp-touch-target h-6 px-2.5 rounded-[5px] text-[12px] font-medium text-[var(--fg-secondary)] hover:bg-[var(--mp-tab-active-bg)] hover:text-[var(--fg-primary)] transition-colors cursor-pointer focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-1"
                >
                  {p.label}
                </button>
              ))}
            </div>
            <Badge tone="neutral">
              已启用 {visibleWidgets.length} / {orderedWidgets.length}
            </Badge>
            <span className="hidden md:inline mp-text-ui text-[var(--fg-muted)]">按 Esc 退出编辑</span>
          </div>
          <div className="flex items-center gap-1.5 flex-wrap">
            {hiddenWidgets.length > 0 ? (
              <Popover open={addCardOpen} onOpenChange={setAddCardOpen}>
                <PopoverTrigger asChild>
                  <Button size="xs" variant="tonal" className="mp-touch-target">
                    <Plus className="h-3 w-3" />
                    <span>添加卡片 ({hiddenWidgets.length})</span>
                  </Button>
                </PopoverTrigger>
                <PopoverContent align="end" className="w-[min(336px,calc(100vw-24px))] sm:w-[388px] p-3 space-y-2">
                  <div className="flex items-center justify-between gap-2 pb-1 border-b border-[var(--mp-hairline)]">
                    <span className="text-xs font-semibold text-[var(--fg-primary)]">可添加的卡片</span>
                    <span className="mp-text-ui text-[var(--fg-muted)]">点击加入画布顶部</span>
                  </div>
                  <div className="grid grid-cols-2 gap-1.5 max-h-[300px] overflow-y-auto pr-0.5">
                    {hiddenWidgets.map(w => {
                      const recommendedSpan = (layoutSpans[w.id] ?? DEFAULT_WIDGET_SPANS[w.id] ?? 4) as WidgetColSpan
                      return (
                        <button
                          key={w.id}
                          type="button"
                          onClick={() => handleToggleVisible(w.id, 'start')}
                          className="group/add mp-tile mp-touch-target h-10 px-2.5 rounded-[8px] flex items-center justify-between gap-1.5 text-left hover:border-[var(--accent-primary)] transition-colors cursor-pointer focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-1"
                        >
                          <div className="min-w-0 flex flex-col">
                            <span className="text-xs font-medium text-[var(--fg-primary)] group-hover/add:text-[var(--accent-text)] truncate">
                              {w.label}
                            </span>
                            <span className="mp-text-ui text-[var(--fg-muted)] tabular-nums">
                              推荐 {getColSpanLabel(recommendedSpan)}
                            </span>
                          </div>
                          <Plus className="h-3.5 w-3.5 text-[var(--fg-muted)] group-hover/add:text-[var(--accent-text)] shrink-0 transition-colors" />
                        </button>
                      )
                    })}
                  </div>
                </PopoverContent>
              </Popover>
            ) : (
              <Button size="xs" variant="ghost" disabled>
                已全部添加
              </Button>
            )}

            <Button
              size="xs"
              variant="secondary"
              disabled={visibleWidgets.length === 0}
              onClick={handleAutoArrange}
              title="清除自定义高度并按 12 列紧凑整齐排版"
              className="mp-touch-target"
            >
              <Wand2 className="h-3 w-3" /> 自动排版
            </Button>

            <Button size="xs" variant="ghost" onClick={handleResetAllLayout} className="mp-touch-target">
              <RotateCcw className="h-3 w-3" /> 恢复默认
            </Button>
          </div>
        </div>
      )}

      {visibleWidgets.length === 0 ? (
        <Surface>
          <EmptyState
            icon={<SlidersHorizontal className="h-6 w-6" />}
            title="仪表板卡片已全部隐藏"
            action={
              <Button variant="secondary" size="sm" onClick={handleResetAllLayout}>
                恢复默认卡片
              </Button>
            }
          />
        </Surface>
      ) : (
        <div className="grid grid-cols-1 md:grid-cols-6 lg:grid-cols-12 gap-4 items-stretch">
          {visibleWidgets.map((w, visIdx) => {
            if (shouldCollapseCloudAndWarp && (w.id === 'cloud115' || w.id === 'neowarp')) {
              if (cloudWarpBannerDismissed || w.id !== firstCollapsedCloudWarpId) {
                return null
              }
              return (
                <div key="cloud-warp-setup-banner" className="min-w-0 md:col-span-6 lg:col-span-12">
                  <CloudWarpSetupBanner onDismiss={handleDismissCloudWarpBanner} />
                </div>
              )
            }
            const span = layoutSpans[w.id] ?? DEFAULT_WIDGET_SPANS[w.id] ?? 4
            const activeResizeH = resizingState?.id === w.id ? resizingState.height : undefined
            const explicitHeight = activeResizeH ?? layoutHeights[w.id]
            const hasCustomHeight = typeof explicitHeight === 'number' && explicitHeight > 0
            const isDragging = draggingId === w.id
            const isDragOver = dragOverId === w.id && draggingId !== null && draggingId !== w.id
            const isResizingThis = resizingState?.id === w.id
            return (
              <div
                key={w.id}
                draggable={editLayout && !resizingState}
                onDragStart={e => {
                  if (!editLayout || resizingState) return
                  setDraggingId(w.id)
                  e.dataTransfer.effectAllowed = 'move'
                  e.dataTransfer.setData('text/plain', w.id)
                }}
                onDragOver={e => {
                  if (!editLayout || !draggingId || draggingId === w.id) return
                  e.preventDefault()
                  e.dataTransfer.dropEffect = 'move'
                  if (dragOverId !== w.id) setDragOverId(w.id)
                  const now = Date.now()
                  if (now - lastLiveSwapRef.current > 140) {
                    lastLiveSwapRef.current = now
                    reorderWidgets(draggingId, w.id)
                  }
                }}
                onDragLeave={() => {
                  if (dragOverId === w.id) setDragOverId(null)
                }}
                onDrop={e => {
                  if (!editLayout) return
                  e.preventDefault()
                  const srcId = (e.dataTransfer.getData('text/plain') as BentoWidgetId) || draggingId
                  if (srcId) reorderWidgets(srcId, w.id)
                  setDraggingId(null)
                  setDragOverId(null)
                }}
                onDragEnd={() => {
                  setDraggingId(null)
                  setDragOverId(null)
                }}
                className={cn(
                  'relative flex flex-col min-w-0 transition-[transform,opacity,border-color,box-shadow] duration-150',
                  getColSpanClass(span),
                  hasCustomHeight && 'self-start',
                  editLayout &&
                    'rounded-[14px] p-1.5 bg-[var(--surface-recessed)] border border-dashed border-[var(--border-strong)] cursor-grab active:cursor-grabbing',
                  isDragging && 'opacity-45 scale-[0.985]',
                  isDragOver && 'border-solid border-[var(--accent-primary)] ring-2 ring-[var(--accent-primary)]/35',
                  isResizingThis && 'border-solid border-[var(--accent-primary)] ring-2 ring-[var(--accent-primary)]/35 transition-none',
                )}
              >
                {/* 编辑态卡片专属顶部控制栏（不遮挡卡片主体内容） */}
                {editLayout && (
                  <div className="mb-1.5 px-2 min-h-[34px] py-1 rounded-[9px] bg-[var(--bg-elevated)] border border-[var(--border-subtle)] flex items-center justify-between gap-2 shrink-0 select-none">
                    <div className="flex items-center gap-1.5 min-w-0">
                      <GripVertical className="h-3.5 w-3.5 text-[var(--fg-muted)] shrink-0" />
                      <span className="text-[12px] font-semibold text-[var(--fg-primary)] truncate">{w.label}</span>
                    </div>

                    <div className="flex items-center gap-1 shrink-0">
                      {/* 4 档宽度快捷切换（≥24×24px + 触控热区 44px） */}
                      <div className="hidden sm:inline-flex items-center gap-0.5 rounded-[6px] bg-[var(--mp-tab-groove-bg)] p-[2px]">
                        {COL_SPAN_OPTIONS.map(opt => (
                          <button
                            key={opt.value}
                            type="button"
                            onClick={e => {
                              e.stopPropagation()
                              updateWidgetSpan(w.id, opt.value)
                            }}
                            className={cn(
                              'mp-touch-target h-6 min-w-6 px-1.5 rounded-[4px] mp-text-ui tabular-nums cursor-pointer transition-colors focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-1',
                              span === opt.value
                                ? 'bg-[var(--accent-primary)] text-[var(--accent-fg)] font-semibold'
                                : 'text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
                            )}
                          >
                            {opt.label}
                          </button>
                        ))}
                      </div>

                      {/* 可见顺序微调 */}
                      <button
                        type="button"
                        disabled={visIdx === 0}
                        onClick={e => {
                          e.stopPropagation()
                          moveVisibleWidget(w.id, -1)
                        }}
                        aria-label={`前移 ${w.label}`}
                        title="前移"
                        className="mp-touch-target h-6 w-6 rounded-[6px] inline-flex items-center justify-center text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] disabled:opacity-30 cursor-pointer focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-1"
                      >
                        <ArrowLeft className="h-3.5 w-3.5" />
                      </button>
                      <button
                        type="button"
                        disabled={visIdx === visibleWidgets.length - 1}
                        onClick={e => {
                          e.stopPropagation()
                          moveVisibleWidget(w.id, 1)
                        }}
                        aria-label={`后移 ${w.label}`}
                        title="后移"
                        className="mp-touch-target h-6 w-6 rounded-[6px] inline-flex items-center justify-center text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] disabled:opacity-30 cursor-pointer focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-1"
                      >
                        <ArrowRight className="h-3.5 w-3.5" />
                      </button>

                      {/* 一键隐藏 */}
                      <button
                        type="button"
                        onClick={e => {
                          e.stopPropagation()
                          handleToggleVisible(w.id)
                        }}
                        aria-label={`隐藏 ${w.label}`}
                        title="隐藏此卡片"
                        className="mp-touch-target h-6 w-6 rounded-[6px] inline-flex items-center justify-center text-[var(--fg-muted)] hover:bg-[var(--status-err-soft)] hover:text-[var(--status-err)] cursor-pointer transition-colors focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-1"
                      >
                        <EyeOff className="h-3.5 w-3.5" />
                      </button>
                    </div>
                  </div>
                )}

                <div
                  ref={el => {
                    cardBodyRefs.current[w.id] = el
                  }}
                  style={hasCustomHeight ? { height: `${explicitHeight}px` } : undefined}
                  className={cn(
                    'min-h-0 flex flex-col relative',
                    hasCustomHeight
                      ? 'flex-none overflow-hidden [&>*]:!h-full [&>*]:!min-h-0 [&>*]:!max-h-none'
                      : 'flex-1',
                    editLayout && 'pointer-events-none select-none opacity-92',
                  )}
                >
                  <WidgetErrorBoundary widgetTitle={w.label}>
                    {renderWidgetContent(w.id, hasCustomHeight, span)}
                  </WidgetErrorBoundary>
                </div>

                {/* 拖拽调高实时像素浮标：挂载在卡片外层容器，避免被内容区 [&>*]:!h-full 规则拉成竖条 */}
                {isResizingThis && (
                  <span
                    data-testid="dashboard-resize-height-badge"
                    className="pointer-events-none absolute right-4 bottom-10 z-[var(--z-dropdown)] inline-flex items-center px-2 py-0.5 rounded-full bg-[var(--accent-primary)] text-[var(--accent-fg)] mp-text-ui font-semibold leading-tight tabular-nums shadow"
                  >
                    {explicitHeight}px
                  </span>
                )}

                {/* 编辑态底部高度调节条：桌面端可上下拖拉自由调高 + ±32px 快捷步进 + 一键恢复自动；触屏端自动隐藏防误触 */}
                {editLayout && (
                  <div
                    draggable={false}
                    onDragStart={e => {
                      e.preventDefault()
                      e.stopPropagation()
                    }}
                    onPointerDown={e => startHeightResize(w.id, e)}
                    onDoubleClick={e => {
                      e.stopPropagation()
                      updateWidgetHeight(w.id, null)
                    }}
                    title="按住上下拖拽调节高度，双击恢复自动"
                    className="group/resize [@media(pointer:coarse)]:hidden mt-1.5 min-h-7 py-0.5 px-2 rounded-[7px] hover:bg-[var(--tile-hover-bg)] flex items-center justify-between gap-2 cursor-ns-resize select-none touch-none transition-colors"
                  >
                    <span className="mp-text-ui text-[var(--fg-muted)] shrink-0">高度</span>
                    <span
                      aria-hidden="true"
                      className="h-[3px] w-10 rounded-full bg-[var(--border-strong)] group-hover/resize:bg-[var(--accent-primary)] group-hover/resize:w-14 transition-[width,background-color]"
                    />
                    <div
                      className="inline-flex items-center gap-0.5 shrink-0"
                      onPointerDown={e => e.stopPropagation()}
                    >
                      <button
                        type="button"
                        onClick={e => {
                          e.stopPropagation()
                          stepWidgetHeight(w.id, -32)
                        }}
                        aria-label={`降低 ${w.label} 高度`}
                        title="降低高度 (-32px)"
                        className="mp-touch-target h-6 w-6 rounded-[4px] inline-flex items-center justify-center text-[var(--fg-secondary)] hover:bg-[var(--bg-elevated)] hover:text-[var(--fg-primary)] cursor-pointer focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-1"
                      >
                        <Minus className="h-3 w-3" />
                      </button>
                      <button
                        type="button"
                        onClick={e => {
                          e.stopPropagation()
                          if (hasCustomHeight) updateWidgetHeight(w.id, null)
                        }}
                        aria-label={hasCustomHeight ? `恢复 ${w.label} 自动高度` : `${w.label} 当前自动高度`}
                        title={hasCustomHeight ? '点击恢复自动高度' : '当前自动高度'}
                        className={cn(
                          'mp-touch-target h-6 min-w-[44px] px-1.5 rounded-[4px] mp-text-ui tabular-nums transition-colors focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-1',
                          hasCustomHeight
                            ? 'bg-[var(--accent-soft)] text-[var(--accent-text)] hover:bg-[var(--accent-primary)] hover:text-[var(--accent-fg)] cursor-pointer font-semibold'
                            : 'text-[var(--fg-muted)] cursor-default',
                        )}
                      >
                        {hasCustomHeight ? `${explicitHeight}px` : '自动'}
                      </button>
                      <button
                        type="button"
                        onClick={e => {
                          e.stopPropagation()
                          stepWidgetHeight(w.id, 32)
                        }}
                        aria-label={`增加 ${w.label} 高度`}
                        title="增加高度 (+32px)"
                        className="mp-touch-target h-6 w-6 rounded-[4px] inline-flex items-center justify-center text-[var(--fg-secondary)] hover:bg-[var(--bg-elevated)] hover:text-[var(--fg-primary)] cursor-pointer focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-1"
                      >
                        <Plus className="h-3 w-3" />
                      </button>
                    </div>
                  </div>
                )}
              </div>
            )
          })}
        </div>
      )}
    </div>
  )
}
