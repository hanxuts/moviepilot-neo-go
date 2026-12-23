import React, { useEffect, useId, useMemo, useRef, useState } from 'react'
import { Link, useSearchParams } from 'react-router-dom'
import { keepPreviousData, useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  AlertTriangle,
  ArrowDown,
  ArrowRight,
  CheckCircle2,
  CheckSquare,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  ChevronsDownUp,
  ChevronsLeft,
  ChevronsRight,
  ChevronsUpDown,
  Copy,
  CornerDownRight,
  Database,
  FolderOpen,
  FolderTree,
  HardDrive,
  Layers,
  List,
  MinusCircle,
  MoreHorizontal,
  MoreVertical,
  RefreshCw,
  RotateCcw,
  ScrollText,
  Search,
  Square,
  Trash2,
  X,
  XCircle,
} from 'lucide-react'
import {
  Badge,
  Button,
  Checkbox,
  DangerConfirmDialog,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  EmptyState,
  Input,
  PageTitle,
  QueryErrorState,
  SegmentedControl,
  Select,
  Skeleton,
  Switch,
  cn,
  formatBytes,
  parseTimestampMs,
  toast,
} from '@/design-system'
import { api } from '@/lib/api/client'
import { copyTextToClipboard } from '@/lib/clipboard'
import type { TransferHistoryItem } from '@/lib/api/types'
import { formatEpisodeStringRange } from '@/lib/formatEpisodes'
import { useUIStore } from '@/stores/uiStore'
import { ReorganizeDialog, type ReorganizeHistorySeed } from '@/features/files/ReorganizeDialog'

const MODE_LABELS: Record<string, string> = {
  move: '移动',
  copy: '复制',
  link: '硬链接',
  softlink: '软链接',
  rclone_copy: 'Rclone 复制',
  rclone_move: 'Rclone 移动',
}

const STORAGE_LABELS: Record<string, string> = {
  local: '本地',
  alipan: '阿里云盘',
  rclone: 'Rclone',
  alist: 'Alist',
  smb: 'SMB',
}

interface ApiWriteResult {
  success?: boolean
  message?: string
  data?: {
    warnings?: string[]
    deleted?: number
    [key: string]: unknown
  }
}

/** 将历史记录的 mode 规范化为 /api/v1/transfer/manual 白名单可接受的整理模式（云盘上传/秒传留空由后端按目录规则自动解析） */
function normalizeRetryTransferType(raw?: string): string | undefined {
  const s = (raw || '').trim().toLowerCase()
  switch (s) {
    case 'move':
    case '移动':
      return 'move'
    case 'copy':
    case '复制':
      return 'copy'
    case 'link':
    case 'hardlink':
    case '硬链接':
      return 'link'
    case 'softlink':
    case 'symlink':
    case '软链接':
      return 'softlink'
    case 'rclone_copy':
      return 'rclone_copy'
    case 'rclone_move':
      return 'rclone_move'
    default:
      return undefined
  }
}

function parseRetrySeason(raw?: string): number | undefined {
  const m = (raw || '').match(/\d+/)
  if (!m) return undefined
  const n = Number(m[0])
  return Number.isInteger(n) && n >= 0 && n <= 100 ? n : undefined
}

function parseRetryEpisodes(raw?: string): number[] {
  const text = (raw || '').trim()
  if (!text) return []
  const out = new Set<number>()
  for (const part of text.split(/[,，\s]+/)) {
    const seg = part.trim().replace(/^e/i, '')
    if (!seg) continue
    const rangeMatch = seg.match(/^(\d+)[-~]e?(\d+)$/i)
    if (rangeMatch) {
      const start = Number(rangeMatch[1])
      const end = Number(rangeMatch[2])
      if (Number.isInteger(start) && Number.isInteger(end) && start >= 0 && end >= start && end - start <= 200) {
        for (let i = start; i <= end; i += 1) out.add(i)
      }
      continue
    }
    const numMatch = seg.match(/^\d+$/)
    if (numMatch) {
      const n = Number(seg)
      if (Number.isInteger(n) && n >= 0) out.add(n)
    }
  }
  return Array.from(out).sort((a, b) => a - b)
}

function normalizeRetryMediaType(raw?: string): '电影' | '电视剧' | undefined {
  const s = (raw || '').trim().toLowerCase()
  if (s === '电影' || s === 'movie' || s === 'film') return '电影'
  if (s === '电视剧' || s === 'tv' || s === 'series') return '电视剧'
  return undefined
}

function buildDirectRetryPayload(item: TransferHistoryItem): Record<string, unknown> {
  const srcPath = (item.src || '').trim()
  const srcStorage = (item.src_storage || 'local').trim() || 'local'
  const baseName = srcPath.replace(/\/+$/, '').split('/').pop() || item.title || srcPath
  const tmdbVal = item.tmdbid && item.tmdbid > 0 ? item.tmdbid : undefined
  const cleanEpRaw = sanitizeEpisodes(item)
  const epDetail = cleanEpRaw.replace(/^E/i, '').trim()
  const parsedEps = parseRetryEpisodes(cleanEpRaw)
  const parsedSeason = parseRetrySeason(item.seasons)

  return {
    path: srcPath,
    src: srcPath,
    src_storage: srcStorage,
    fileitems: [{ storage: srcStorage, path: srcPath, name: baseName }],
    target_storage: (item.dest_storage || '').trim().toLowerCase() || undefined,
    transfer_type: normalizeRetryTransferType(item.mode),
    type_name: normalizeRetryMediaType(item.type),
    media_source: tmdbVal ? 'themoviedb' : undefined,
    media_id: tmdbVal ? String(tmdbVal) : undefined,
    tmdbid: tmdbVal,
    season: parsedSeason,
    episodes: parsedEps.length > 0 ? parsedEps : undefined,
    episode_detail: epDetail || undefined,
    from_history: true,
    reorganize: true,
    cleanup_old_dest: false,
    background: true,
    preview: false,
    dry_run: false,
    logid: item.id,
    logids: [item.id],
  }
}

function toHistorySeed(item: TransferHistoryItem): ReorganizeHistorySeed {
  return {
    logid: item.id,
    src: item.src,
    src_storage: item.src_storage,
    dest_storage: item.dest_storage,
    dest: item.dest,
    mode: item.mode,
    type: item.type,
    tmdbid: item.tmdbid,
    seasons: item.seasons,
    episodes: sanitizeEpisodes(item),
    title: item.title,
  }
}

function getApiFailureMessage(res: unknown, fallback: string): string | null {
  if (res && typeof res === 'object' && (res as ApiWriteResult).success === false) {
    const msg = (res as ApiWriteResult).message
    return typeof msg === 'string' && msg.trim() ? msg.trim() : fallback
  }
  return null
}

function isTvItem(item: TransferHistoryItem): boolean {
  const t = (item.type || '').trim()
  if (t === '电影' || t.toLowerCase() === 'movie') return false
  return t.includes('电视') || t.includes('剧') || Boolean(item.seasons)
}

/** 过滤早期存量电影记录误写的 E00 / E0 占位集号 */
function sanitizeEpisodes(item: TransferHistoryItem): string {
  const ep = (item.episodes || '').trim()
  if (!ep) return ''
  const upper = ep.toUpperCase()
  if (!isTvItem(item) && (upper === 'E00' || upper === 'E0' || upper === '0')) {
    return ''
  }
  if (upper === 'E00' || upper === 'E0') {
    return ''
  }
  return ep
}

/** 拼接并压缩剧集季集标签（如 S01E09 或 S01 E01–E52），电影返回空串 */
function getSeasonEpisodeTagMeta(item: TransferHistoryItem): { short: string; full: string } {
  if (!isTvItem(item)) return { short: '', full: '' }
  const seasons = (item.seasons || '').trim()
  const episodes = sanitizeEpisodes(item)
  const combined = `${seasons}${episodes}`
  if (!combined) return { short: '', full: '' }
  return formatEpisodeStringRange(combined)
}

function getSeasonEpisodeTag(item: TransferHistoryItem): string {
  return getSeasonEpisodeTagMeta(item).short
}

/** 从目标/源文件名解析画质标签（分辨率 + 动态范围），如「2160p · DV」，无法识别返回空串 */
function getQualityTag(item: TransferHistoryItem): string {
  const hay = [item.dest, item.src, item.dest_fileitem?.name, item.src_fileitem?.name]
    .map(v => splitPathDirAndName(typeof v === 'string' ? v : '').name)
    .filter(Boolean)
    .join(' ')
  if (!hay) return ''
  let resolution = ''
  if (/(?:^|[^a-z0-9])(?:2160p|4k|uhd)(?:[^a-z0-9]|$)/i.test(hay)) resolution = '2160p'
  else if (/1080[pi]/i.test(hay)) resolution = '1080p'
  else if (/720p/i.test(hay)) resolution = '720p'
  else if (/(?:480|576)p/i.test(hay)) resolution = 'SD'
  let range = ''
  if (/(?:^|[^a-z0-9])(?:dv|dovi|dolby[ ._-]?vision)(?:[^a-z0-9]|$)/i.test(hay)) range = 'DV'
  else if (/hdr10\+|hdr10plus/i.test(hay)) range = 'HDR10+'
  else if (/(?:^|[^a-z0-9])hdr(?:10)?(?:[^a-z0-9]|$)/i.test(hay)) range = 'HDR'
  return [resolution, range].filter(Boolean).join(' · ')
}

/** 获取记录的文件大小（兼容 src_fileitem.size / dest_fileitem.size / filesize / size） */
function getHistoryFileSize(item: TransferHistoryItem): number {
  const candidates = [
    item.src_fileitem?.size,
    item.dest_fileitem?.size,
    item.filesize,
    item.size,
  ]
  for (const v of candidates) {
    if (typeof v === 'number' && Number.isFinite(v) && v > 0) {
      return v
    }
  }
  return 0
}

function splitPathDirAndName(fullPath?: string | null): { dir: string; name: string } {
  if (!fullPath) return { dir: '', name: '' }
  const normalized = fullPath.replace(/\\/g, '/')
  const idx = normalized.lastIndexOf('/')
  if (idx < 0) return { dir: '', name: normalized }
  return {
    dir: normalized.slice(0, idx + 1),
    name: normalized.slice(idx + 1),
  }
}

export function formatCompactNaturalTime(
  raw?: string | null,
  dateTs?: number | null,
): { compact: string; full: string } {
  const ts = parseTimestampMs(dateTs, raw)
  if (!Number.isFinite(ts)) {
    if (!raw) return { compact: '—', full: '' }
    return { compact: raw, full: raw }
  }
  const d = new Date(ts)
  const now = new Date()
  const pad = (n: number) => String(n).padStart(2, '0')
  const hm = `${pad(d.getHours())}:${pad(d.getMinutes())}`
  const full = `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${hm}:${pad(d.getSeconds())}`

  const todayStart = new Date(now.getFullYear(), now.getMonth(), now.getDate()).getTime()
  const itemDayStart = new Date(d.getFullYear(), d.getMonth(), d.getDate()).getTime()
  const dayDiff = Math.round((todayStart - itemDayStart) / 86400000)

  if (dayDiff === 0) return { compact: `今天 ${hm}`, full }
  if (dayDiff === 1) return { compact: `昨天 ${hm}`, full }
  if (d.getFullYear() === now.getFullYear()) {
    return { compact: `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${hm}`, full }
  }
  return { compact: `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`, full }
}

function getStorageLabel(storage?: string): string {
  if (!storage) return '本地'
  return STORAGE_LABELS[storage.toLowerCase()] || storage
}

function getModeLabel(mode?: string): string {
  if (!mode) return '整理'
  return MODE_LABELS[mode.toLowerCase()] || mode
}

function copyText(text: string, label = '路径') {
  void copyTextToClipboard(text).then(ok => {
    if (ok) {
      toast.success(`已复制${label}`)
    } else {
      toast.error(`复制${label}失败，请手动复制`)
    }
  })
}

/** 生成老版风格的完整数字分页序列（如 1 2 3 4 5 6 ... 183） */
function buildPaginationItems(current: number, total: number): Array<number | 'ellipsis-left' | 'ellipsis-right'> {
  if (total <= 7) {
    return Array.from({ length: total }, (_, i) => i + 1)
  }
  if (current <= 5) {
    return [1, 2, 3, 4, 5, 6, 'ellipsis-right', total]
  }
  if (current >= total - 4) {
    return [1, 'ellipsis-left', total - 5, total - 4, total - 3, total - 2, total - 1, total]
  }
  return [1, 'ellipsis-left', current - 1, current, current + 1, 'ellipsis-right', total]
}

type HistoryStatusFilter = 'all' | 'success' | 'failed'

interface BatchDeleteProgress {
  current: number
  total: number
  okCount: number
  failCount: number
}

const STATUS_FILTER_OPTIONS: Array<{ value: HistoryStatusFilter; label: string }> = [
  { value: 'all', label: '全部' },
  { value: 'success', label: '成功' },
  { value: 'failed', label: '失败' },
]

export default function HistoryPage() {
  const queryClient = useQueryClient()
  const openLogModal = useUIStore(s => s.openLogModal)
  const privacyMode = useUIStore(s => s.privacyMode)
  const safeTitle = (val?: string | null) => (privacyMode || !val ? undefined : val)

  const [searchParams] = useSearchParams()
  const urlSearch = (searchParams.get('search') || '').trim()
  const urlStatusParam = (searchParams.get('status') || '').trim().toLowerCase()
  const initialStatusFilter: HistoryStatusFilter =
    urlStatusParam === 'true' || urlStatusParam === 'success'
      ? 'success'
      : urlStatusParam === 'false' || urlStatusParam === 'failed'
        ? 'failed'
        : 'all'

  const [searchInput, setSearchInput] = useState(urlSearch)
  const [debouncedSearch, setDebouncedSearch] = useState(urlSearch)
  const [statusFilter, setStatusFilter] = useState<HistoryStatusFilter>(initialStatusFilter)
  const [searchSuggestOpen, setSearchSuggestOpen] = useState(false)
  const [activeSuggestIdx, setActiveSuggestIdx] = useState(-1)
  const searchBoxRef = useRef<HTMLDivElement>(null)
  const desktopSearchInputRef = useRef<HTMLInputElement>(null)
  const mobileSearchInputRef = useRef<HTMLInputElement>(null)
  const suggestListboxId = useId()

  const [page, setPage] = useState(1)
  const [pageSize, setPageSize] = useState(50)
  const [groupMode, setGroupMode] = useState(false)
  const [collapsedGroups, setCollapsedGroups] = useState<Record<string, boolean>>({})

  // URL ?search= 变化时自动同步填入筛选框
  useEffect(() => {
    if (urlSearch) {
      setSearchInput(urlSearch)
      setDebouncedSearch(urlSearch)
      setPage(1)
    }
  }, [urlSearch])

  // 点击外部关闭搜索建议浮层
  useEffect(() => {
    if (!searchSuggestOpen) return
    const handleOutside = (e: MouseEvent) => {
      if (searchBoxRef.current && !searchBoxRef.current.contains(e.target as Node)) {
        setSearchSuggestOpen(false)
        setActiveSuggestIdx(-1)
      }
    }
    document.addEventListener('mousedown', handleOutside)
    return () => document.removeEventListener('mousedown', handleOutside)
  }, [searchSuggestOpen])

  // 多选与 Shift 连选
  const [selectedIds, setSelectedIds] = useState<Record<number, TransferHistoryItem>>({})
  const [mobileBatchMode, setMobileBatchMode] = useState(false)
  const [mobileExpandedPaths, setMobileExpandedPaths] = useState<Record<number, boolean>>({})
  const [desktopExpandedPaths, setDesktopExpandedPaths] = useState<Record<number, boolean>>({})
  const lastSelectedIdRef = useRef<number | null>(null)
  const pendingShiftClickRef = useRef(false)

  // 弹窗状态
  const [deleteTargets, setDeleteTargets] = useState<TransferHistoryItem[]>([])
  const [deleteSrcChecked, setDeleteSrcChecked] = useState(false)
  const [deleteDestChecked, setDeleteDestChecked] = useState(false)
  const [deleteProgress, setDeleteProgress] = useState<BatchDeleteProgress | null>(null)
  const [deleteAborting, setDeleteAborting] = useState(false)
  const deleteAbortRef = useRef(false)
  const [reorganizeTargets, setReorganizeTargets] = useState<TransferHistoryItem[]>([])
  const [retryingIds, setRetryingIds] = useState<Record<number, boolean>>({})
  const [clearAllOpen, setClearAllOpen] = useState(false)

  const handleDirectRetryTransfer = async (item: TransferHistoryItem) => {
    if (retryingIds[item.id]) return
    if (!item.src?.trim()) {
      setReorganizeTargets([item])
      return
    }
    setRetryingIds(prev => ({ ...prev, [item.id]: true }))
    try {
      const res = await api.post<ApiWriteResult>('transfer/manual', buildDirectRetryPayload(item))
      const failMsg = getApiFailureMessage(res, '重新整理提交失败')
      if (failMsg) {
        toast.error(failMsg)
        return
      }
      toast.success(res?.message || '已加入整理队列，正在后台重试')
      void queryClient.refetchQueries({ queryKey: ['transfer', 'queue'] })
      void queryClient.invalidateQueries({ queryKey: ['history', 'transfer'] })
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '重新整理提交失败')
    } finally {
      setRetryingIds(prev => {
        if (!prev[item.id]) return prev
        const next = { ...prev }
        delete next[item.id]
        return next
      })
    }
  }

  // 每次打开删除整理记录弹窗时重置为最安全的默认态（仅删记录）
  useEffect(() => {
    if (deleteTargets.length > 0) {
      setDeleteSrcChecked(false)
      setDeleteDestChecked(false)
      setDeleteAborting(false)
      deleteAbortRef.current = false
    }
  }, [deleteTargets])

  const deleteSummary = useMemo(() => {
    let totalBytes = 0
    let srcCount = 0
    let destCount = 0
    const srcStorages = new Set<string>()
    const destStorages = new Set<string>()
    for (const item of deleteTargets) {
      totalBytes += getHistoryFileSize(item)
      if (item.src?.trim()) {
        srcCount += 1
        srcStorages.add(getStorageLabel(item.src_storage))
      }
      if (item.dest?.trim()) {
        destCount += 1
        destStorages.add(getStorageLabel(item.dest_storage))
      }
    }
    return {
      totalBytes,
      srcCount,
      destCount,
      srcStorageText: Array.from(srcStorages).join(' / ') || '本地',
      destStorageText: Array.from(destStorages).join(' / ') || '媒体库',
    }
  }, [deleteTargets])

  // 搜索防抖 300ms：仅当规范化搜索词真正变化时才更新并重置回第 1 页，避免首屏挂载 300ms 内翻页被踢回第 1 页
  const trimmedSearchInput = searchInput.trim()
  useEffect(() => {
    if (trimmedSearchInput === debouncedSearch) return
    const t = window.setTimeout(() => {
      setDebouncedSearch(trimmedSearchInput)
      setPage(1)
    }, 300)
    return () => window.clearTimeout(t)
  }, [trimmedSearchInput, debouncedSearch])

  // 状态分段与关键词搜索正交叠加；同时兼容用户在「全部」下手动输入「成功」/「失败」
  const effectiveQuery = useMemo(() => {
    if (statusFilter === 'success') {
      return { title: debouncedSearch || undefined, status: 'true' as string | undefined }
    }
    if (statusFilter === 'failed') {
      return { title: debouncedSearch || undefined, status: 'false' as string | undefined }
    }
    if (debouncedSearch === '成功') {
      return { title: undefined as string | undefined, status: 'true' as string | undefined }
    }
    if (debouncedSearch === '失败') {
      return { title: undefined as string | undefined, status: 'false' as string | undefined }
    }
    return { title: debouncedSearch || undefined, status: undefined as string | undefined }
  }, [debouncedSearch, statusFilter])

  const hasActiveFilters = Boolean(searchInput.trim() || statusFilter !== 'all')

  const historyQ = useQuery({
    queryKey: ['history', 'transfer', page, pageSize, effectiveQuery.title ?? '', effectiveQuery.status ?? ''],
    queryFn: async () => {
      const res = await api.get<{
        data?: { list?: TransferHistoryItem[]; total?: number }
        list?: TransferHistoryItem[]
        total?: number
      }>('history/transfer', {
        page,
        count: pageSize,
        title: effectiveQuery.title,
        status: effectiveQuery.status,
      })
      const list = res?.data?.list || res?.list || (Array.isArray(res) ? res : [])
      const total = res?.data?.total ?? res?.total ?? list.length
      return { list, total }
    },
    placeholderData: keepPreviousData,
    // 首页默认视图在前台每 5s 自动轻刷新，确保毫秒级同盘 move 等快速整理落盘后无需手动刷新即可可见
    refetchInterval: page === 1 && !hasActiveFilters ? 5000 : false,
  })

  const deleteMut = useMutation({
    mutationFn: async ({
      items,
      deleteSrc,
      deleteDest,
    }: {
      items: TransferHistoryItem[]
      deleteSrc: boolean
      deleteDest: boolean
      scope?: 'record' | 'src' | 'dest' | 'all'
    }) => {
      deleteAbortRef.current = false
      setDeleteAborting(false)
      let okCount = 0
      let failCount = 0
      let firstError = ''
      let aborted = false
      const warnings: string[] = []
      const deletedIds: number[] = []
      const totalItems = items.length

      if (totalItems > 1) {
        setDeleteProgress({ current: 0, total: totalItems, okCount: 0, failCount: 0 })
      }

      for (let i = 0; i < totalItems; i++) {
        if (deleteAbortRef.current) {
          aborted = true
          break
        }
        const item = items[i]
        if (totalItems > 1) {
          setDeleteProgress({ current: i + 1, total: totalItems, okCount, failCount })
        }
        const res = await api.delete<ApiWriteResult>('history/transfer', {
          params: {
            id: item.id,
            logid: item.id,
            deletesrc: deleteSrc,
            deletedest: deleteDest,
          },
        })
        const errMsg = getApiFailureMessage(res, '删除历史记录失败')
        if (errMsg) {
          failCount += 1
          firstError ||= errMsg
        } else {
          okCount += 1
          deletedIds.push(item.id)
          if (Array.isArray(res?.data?.warnings) && res.data.warnings.length > 0) {
            warnings.push(...res.data.warnings)
          }
        }
        if (totalItems > 1) {
          setDeleteProgress({ current: i + 1, total: totalItems, okCount, failCount })
        }
        if (deleteAbortRef.current && i + 1 < totalItems) {
          aborted = true
          break
        }
      }
      const remaining = Math.max(0, totalItems - okCount - failCount)
      return { okCount, failCount, firstError, warnings, deleteSrc, deleteDest, aborted, remaining, deletedIds }
    },
    onSuccess: result => {
      const removeDeletedFromSelection = () => {
        if (result.deletedIds.length === 0) return
        setSelectedIds(prev => {
          const next = { ...prev }
          for (const id of result.deletedIds) delete next[id]
          return next
        })
      }

      const clampPageAfterDelete = () => {
        if (result.deletedIds.length === 0 || page <= 1) return
        const deletedSet = new Set(result.deletedIds)
        const currentList = historyQ.data?.list || []
        const currentTotal = historyQ.data?.total || 0
        const currentTotalPages = Math.max(1, Math.ceil(currentTotal / pageSize))
        if (page >= currentTotalPages && currentList.length > 0 && currentList.every(r => deletedSet.has(r.id))) {
          setPage(Math.max(1, page - 1))
        }
      }

      if (result.aborted) {
        toast.warning(
          `已停止剩余删除：已删除 ${result.okCount} 条${result.failCount > 0 ? `，失败 ${result.failCount} 条` : ''}，剩余 ${result.remaining} 条未处理`,
        )
        removeDeletedFromSelection()
        clampPageAfterDelete()
        setDeleteTargets([])
        void queryClient.invalidateQueries({ queryKey: ['history', 'transfer'] })
        return
      }

      if (result.failCount > 0) {
        toast.error(
          result.okCount > 0
            ? `删除部分失败：成功 ${result.okCount} 条，失败 ${result.failCount} 条（${result.firstError || '删除失败'}）`
            : result.firstError || '删除失败',
        )
        if (result.okCount > 0) {
          removeDeletedFromSelection()
          clampPageAfterDelete()
          setDeleteTargets([])
          void queryClient.invalidateQueries({ queryKey: ['history', 'transfer'] })
        }
        return
      }
      const scopeHint =
        result.deleteSrc && result.deleteDest
          ? '（含源文件与媒体库文件）'
          : result.deleteSrc
            ? '（含源文件）'
            : result.deleteDest
              ? '（含媒体库文件）'
              : ''
      const uniqueWarnings = Array.from(
        new Set(result.warnings.map(w => String(w || '').trim()).filter(Boolean)),
      )
      if (uniqueWarnings.length > 0) {
        const warnText =
          uniqueWarnings.length === 1
            ? uniqueWarnings[0]
            : `共 ${uniqueWarnings.length} 条提示：${uniqueWarnings.join('；')}`
        toast.warning(`已删除 ${result.okCount} 条历史记录${scopeHint}，${warnText}`)
      } else {
        toast.success(`已删除 ${result.okCount} 条历史记录${scopeHint}`)
      }
      removeDeletedFromSelection()
      clampPageAfterDelete()
      setDeleteTargets([])
      void queryClient.invalidateQueries({ queryKey: ['history', 'transfer'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '删除失败'),
    onSettled: () => {
      setDeleteProgress(null)
      setDeleteAborting(false)
      deleteAbortRef.current = false
    },
  })

  const clearAllMut = useMutation({
    mutationFn: () => api.delete<ApiWriteResult>('history/empty/transfer'),
    onSuccess: res => {
      const errMsg = getApiFailureMessage(res, '清空整理记录失败')
      if (errMsg) {
        toast.error(errMsg)
        return
      }
      const count = res?.data?.deleted
      toast.success(typeof count === 'number' ? `已清空 ${count} 条整理记录` : '已清空全部整理记录')
      setClearAllOpen(false)
      setSelectedIds({})
      setPage(1)
      void queryClient.invalidateQueries({ queryKey: ['history', 'transfer'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '清空整理记录失败'),
  })

  const rows = useMemo(() => historyQ.data?.list || [], [historyQ.data?.list])
  const total = historyQ.data?.total || 0
  const totalPages = Math.max(1, Math.ceil(total / pageSize))
  const effectivePage = Math.min(page, totalPages)
  const beginIndex = total === 0 ? 0 : (effectivePage - 1) * pageSize + 1
  const endIndex = Math.min(total, effectivePage * pageSize)
  const paginationItems = useMemo(() => buildPaginationItems(effectivePage, totalPages), [effectivePage, totalPages])

  // 当总页数收缩（如删除末页末条、外部删除或切换每页条数）导致当前页越界时，钳制回 [1, totalPages]
  useEffect(() => {
    if (!historyQ.data || historyQ.isPlaceholderData) return
    if (page > totalPages) {
      setPage(totalPages)
    }
  }, [historyQ.data, historyQ.isPlaceholderData, page, totalPages])

  // 搜索建议词（当前页作品名去重；状态筛选已独立至 SegmentedControl）
  const searchSuggestions = useMemo(() => {
    const titles = Array.from(new Set(rows.map(r => (r.title || '').trim()).filter(Boolean))).slice(0, 12)
    const kw = searchInput.trim().toLowerCase()
    if (!kw) return titles
    const filtered = titles.filter(item => item.toLowerCase().includes(kw))
    return filtered.length > 0 ? filtered : titles
  }, [rows, searchInput])

  const applySearchValue = (value: string) => {
    setSearchInput(value)
    setDebouncedSearch(value.trim())
    setPage(1)
    setSearchSuggestOpen(false)
    setActiveSuggestIdx(-1)
  }

  const resetAllFilters = () => {
    setSearchInput('')
    setDebouncedSearch('')
    setStatusFilter('all')
    setPage(1)
    setSearchSuggestOpen(false)
    setActiveSuggestIdx(-1)
  }

  const selectedArray = useMemo(() => Object.values(selectedIds), [selectedIds])
  const currentPageIdSet = useMemo(() => new Set(rows.map(r => r.id)), [rows])
  const otherPageSelectedCount = useMemo(
    () => selectedArray.filter(item => !currentPageIdSet.has(item.id)).length,
    [selectedArray, currentPageIdSet],
  )
  const allRowsSelected = rows.length > 0 && rows.every(r => Boolean(selectedIds[r.id]))

  // 按 title 分组，并统计每组失败条目数
  const groupedRows = useMemo(() => {
    const map = new Map<string, TransferHistoryItem[]>()
    for (const r of rows) {
      const key = r.title?.trim() || '未识别条目'
      const arr = map.get(key)
      if (arr) arr.push(r)
      else map.set(key, [r])
    }
    return Array.from(map.entries()).map(([title, items]) => ({
      title,
      items,
      failedCount: items.filter(i => !i.status).length,
    }))
  }, [rows])

  const allGroupsCollapsed = useMemo(
    () => groupedRows.length > 0 && groupedRows.every(g => Boolean(collapsedGroups[g.title])),
    [groupedRows, collapsedGroups],
  )

  const toggleAllGroups = () => {
    if (allGroupsCollapsed) {
      setCollapsedGroups({})
    } else {
      const next: Record<string, boolean> = {}
      for (const g of groupedRows) next[g.title] = true
      setCollapsedGroups(next)
    }
  }

  // 严格按当前页面渲染顺序构建可见行序列（分组模式下仅拼接已展开组的条目，折叠组不参与 Shift 连选）
  const visibleOrderedRows = useMemo(() => {
    if (!groupMode) return rows
    const ordered: TransferHistoryItem[] = []
    for (const group of groupedRows) {
      if (!collapsedGroups[group.title]) {
        ordered.push(...group.items)
      }
    }
    return ordered
  }, [groupMode, rows, groupedRows, collapsedGroups])

  // 全局快捷键：`/` 聚焦搜索框，`Esc` 清空选区
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      const hasOpenModal =
        clearAllOpen ||
        deleteTargets.length > 0 ||
        reorganizeTargets.length > 0
      if (hasOpenModal) return

      const target = e.target as HTMLElement | null
      const tagName = target?.tagName || ''
      const isEditable =
        tagName === 'INPUT' ||
        tagName === 'TEXTAREA' ||
        tagName === 'SELECT' ||
        Boolean(target?.isContentEditable)

      if (e.key === '/' && !e.metaKey && !e.ctrlKey && !e.altKey && !isEditable) {
        e.preventDefault()
        const desktopEl = desktopSearchInputRef.current
        const mobileEl = mobileSearchInputRef.current
        if (desktopEl && desktopEl.offsetParent !== null) {
          desktopEl.focus()
        } else if (mobileEl && mobileEl.offsetParent !== null) {
          mobileEl.focus()
        } else {
          desktopEl?.focus()
        }
        return
      }

      if (e.key === 'Escape' && !searchSuggestOpen && !isEditable && selectedArray.length > 0) {
        e.preventDefault()
        setSelectedIds({})
        lastSelectedIdRef.current = null
      }
    }
    document.addEventListener('keydown', onKeyDown)
    return () => document.removeEventListener('keydown', onKeyDown)
  }, [
    clearAllOpen,
    deleteTargets.length,
    reorganizeTargets.length,
    searchSuggestOpen,
    selectedArray.length,
  ])

  const toggleRowSelect = (item: TransferHistoryItem, shiftKey: boolean) => {
    const curIdx = visibleOrderedRows.findIndex(r => r.id === item.id)
    const anchorIdx =
      lastSelectedIdRef.current !== null
        ? visibleOrderedRows.findIndex(r => r.id === lastSelectedIdRef.current)
        : -1

    setSelectedIds(prev => {
      const next = { ...prev }
      if (shiftKey && anchorIdx !== -1 && curIdx !== -1) {
        const start = Math.min(anchorIdx, curIdx)
        const end = Math.max(anchorIdx, curIdx)
        for (let i = start; i <= end; i++) {
          const target = visibleOrderedRows[i]
          if (target) next[target.id] = target
        }
      } else if (next[item.id]) {
        delete next[item.id]
      } else {
        next[item.id] = item
      }
      return next
    })
    lastSelectedIdRef.current = item.id
  }

  // 增量合并本页 ID / 仅移除本页 ID，绝不覆写清除跨页选区
  const toggleAllSelect = () => {
    setSelectedIds(prev => {
      const next = { ...prev }
      if (allRowsSelected) {
        for (const r of rows) {
          delete next[r.id]
        }
      } else {
        for (const r of rows) {
          next[r.id] = r
        }
      }
      return next
    })
  }

  const toggleGroupSelect = (items: TransferHistoryItem[]) => {
    const allIn = items.every(i => Boolean(selectedIds[i.id]))
    setSelectedIds(prev => {
      const next = { ...prev }
      for (const i of items) {
        if (allIn) delete next[i.id]
        else next[i.id] = i
      }
      return next
    })
  }

  /**
   * 单条整理记录的水平 2 步排障生命线（源文件 → 整理/移动）
   * 仅在记录展开时渲染，标明成功/失败/跳过卡点，并附一键直达 /logs?domain=transfer 与重新整理。
   */
  const renderTransferLifeline = (item: TransferHistoryItem) => {
    const srcOk = Boolean(item.src)
    const transferOk = Boolean(item.status)
    const modeLabel = getModeLabel(item.mode)
    const srcName = splitPathDirAndName(item.src).name
    const logParams = new URLSearchParams({
      domain: 'transfer',
      scope: 'transfer',
    })
    if (item.trace_id) {
      logParams.set('trace_id', item.trace_id)
    } else if (item.title || srcName) {
      logParams.set('q', item.title || srcName)
    }
    const logHref = `/logs?${logParams.toString()}`

    const steps: Array<{
      key: string
      title: string
      detail: string
      tone: 'ok' | 'err' | 'skip'
    }> = [
      {
        key: 'src',
        title: '源文件',
        detail: srcOk ? getStorageLabel(item.src_storage) : '缺失',
        tone: srcOk ? 'ok' : 'skip',
      },
      {
        key: 'transfer',
        title: '整理/移动',
        detail: transferOk ? modeLabel : `${modeLabel}失败`,
        tone: transferOk ? 'ok' : 'err',
      },
    ]

    return (
      <div
        data-testid={`transfer-lifeline-${item.id}`}
        onClick={e => e.stopPropagation()}
        className="mt-1.5 pt-2 border-t border-[var(--mp-hairline)] flex flex-wrap items-center justify-between gap-2 mp-text-ui"
      >
        <ol className="flex flex-wrap items-center gap-1.5 min-w-0" aria-label="整理状态生命线">
          {steps.map((step, idx) => (
            <React.Fragment key={step.key}>
              <li
                className={cn(
                  'inline-flex items-center gap-1 h-[22px] px-2 rounded-[6px] font-medium whitespace-nowrap',
                  step.tone === 'ok'
                    ? 'bg-[var(--status-ok-soft)] text-[var(--status-ok)]'
                    : step.tone === 'err'
                      ? 'bg-[var(--status-err-soft)] text-[var(--status-err)]'
                      : 'bg-[var(--tile-bg)] text-[var(--fg-muted)]',
                )}
              >
                {step.tone === 'ok' ? (
                  <CheckCircle2 className="h-3 w-3 shrink-0" />
                ) : step.tone === 'err' ? (
                  <XCircle className="h-3 w-3 shrink-0" />
                ) : (
                  <MinusCircle className="h-3 w-3 shrink-0" />
                )}
                <span>{step.title}</span>
                <span className="opacity-80">· {step.detail}</span>
              </li>
              {idx < steps.length - 1 && (
                <ArrowRight aria-hidden="true" className="h-3 w-3 text-[var(--fg-muted)] shrink-0 opacity-65" />
              )}
            </React.Fragment>
          ))}
        </ol>

        <div className="flex items-center gap-1 shrink-0">
          <Link
            to={logHref}
            onClick={e => e.stopPropagation()}
            className="mp-tile mp-touch-target h-[22px] px-2 rounded-[6px] inline-flex items-center gap-1 mp-text-ui font-medium text-[var(--fg-secondary)] hover:text-[var(--fg-primary)] transition-colors whitespace-nowrap"
          >
            <ScrollText className="h-3 w-3" />
            查看相关日志
          </Link>
          <button
            type="button"
            disabled={Boolean(retryingIds[item.id])}
            onClick={e => {
              e.stopPropagation()
              void handleDirectRetryTransfer(item)
            }}
            className="mp-tile mp-touch-target h-[22px] px-2 rounded-[6px] inline-flex items-center gap-1 mp-text-ui font-medium text-[var(--fg-secondary)] hover:text-[var(--fg-primary)] transition-colors cursor-pointer whitespace-nowrap disabled:opacity-50 disabled:cursor-not-allowed"
          >
            <RotateCcw className="h-3 w-3" />
            {retryingIds[item.id] ? '重试中…' : '重新整理'}
          </button>
        </div>
      </div>
    )
  }

  const renderDesktopRow = (item: TransferHistoryItem) => {
    const checked = Boolean(selectedIds[item.id])
    const srcSplit = splitPathDirAndName(item.src)
    const destSplit = splitPathDirAndName(item.dest)
    const timeMeta = formatCompactNaturalTime(item.date, item.date_ts)
    const fileSize = getHistoryFileSize(item)
    const episodeMeta = getSeasonEpisodeTagMeta(item)
    const qualityTag = getQualityTag(item)
    const secondaryLine = item.category || [item.year, item.type].filter(Boolean).join(' · ') || item.type || ''
    const pathExpanded = Boolean(desktopExpandedPaths[item.id])
    const hasAnyPath = Boolean(item.src || item.dest)
    // 路径为次要信息：默认仅单行展示文件名（非隐私模式下 title 悬停可看全路径），展开后显示完整目录 + 文件名
    const renderPathText = (split: { dir: string; name: string }, nameClass: string) =>
      pathExpanded ? (
        <>
          <span className="text-[var(--fg-muted)]/75">{split.dir}</span>
          <span className={nameClass}>{split.name}</span>
        </>
      ) : (
        <span className={nameClass}>{split.name || split.dir}</span>
      )
    const pathTextClass = cn(
      'flex-1 min-w-0 text-[12px] leading-[1.42] tabular-nums',
      pathExpanded ? 'break-words [overflow-wrap:anywhere]' : 'truncate',
    )
    const copyBtnClass =
      'h-5 w-5 mp-touch-target mt-[1px] rounded-[5px] inline-flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)] transition-colors cursor-pointer shrink-0'

    return (
      <tr
        key={item.id}
        className={cn(
          'border-b border-[var(--border-hairline)] transition-colors align-middle',
          checked ? 'bg-[var(--tile-selected-bg)]' : 'hover:bg-[var(--tile-bg)]/70',
        )}
      >
        {/* 1. 复选框列 */}
        <td className="w-[44px] pl-4 pr-2 py-2.5 align-middle">
          <div className="flex items-center">
            <Checkbox
              checked={checked}
              aria-label={`选择 ${item.title || item.src || `记录 #${item.id}`}`}
              onClick={e => {
                e.stopPropagation()
                pendingShiftClickRef.current = e.shiftKey
              }}
              onCheckedChange={() => {
                const shiftKey = pendingShiftClickRef.current
                pendingShiftClickRef.current = false
                toggleRowSelect(item, shiftKey)
              }}
            />
          </div>
        </td>

        {/* 2. 主信息列：无海报纯文本高密度排版，完整展示片名与季度集数 */}
        <td
          className={cn(
            'px-3 py-2.5 min-w-0 align-middle',
            groupMode ? 'w-[200px] max-w-[200px]' : 'w-[260px] xl:w-[290px] max-w-[290px]',
          )}
        >
          <div className="min-w-0 space-y-1">
            {groupMode ? (
              <div
                className="text-[13px] font-semibold text-[var(--fg-primary)] leading-[1.4] break-words tabular-nums"
                title={safeTitle(episodeMeta.full || item.title || '未识别')}
              >
                {episodeMeta.full ? (
                  <span
                    title={episodeMeta.full}
                    className="inline-block max-w-[140px] truncate align-middle px-1.5 py-[1px] rounded-[5px] bg-[var(--accent-soft)] text-[var(--accent-text)] mp-text-ui font-semibold leading-[1.4] tabular-nums"
                  >
                    {episodeMeta.short || episodeMeta.full}
                  </span>
                ) : (
                  <span>{item.year || item.title || '单集'}</span>
                )}
              </div>
            ) : (
              <div
                className="text-sm font-semibold text-[var(--fg-primary)] leading-[1.42] break-words"
                title={[item.title, episodeMeta.full].filter(Boolean).join(' ') || '未识别'}
              >
                <span>{item.title || '未识别'}</span>
                {episodeMeta.full && (
                  <span
                    title={episodeMeta.full}
                    className="ml-1.5 inline-block max-w-[140px] truncate align-[-3px] px-1.5 py-[1px] rounded-[5px] bg-[var(--accent-soft)] text-[var(--accent-text)] mp-text-ui font-semibold leading-[1.4] tabular-nums"
                  >
                    {episodeMeta.short || episodeMeta.full}
                  </span>
                )}
              </div>
            )}
            {(secondaryLine || qualityTag) && (
              <div className="flex flex-wrap items-center gap-1.5 min-w-0 leading-[1.35]">
                {secondaryLine && (
                  <span className="shrink-0 h-[18px] px-1.5 rounded-[5px] inline-flex items-center bg-[var(--tile-bg)] text-[var(--fg-secondary)] mp-text-ui font-medium truncate max-w-[140px]">
                    {secondaryLine}
                  </span>
                )}
                {qualityTag && (
                  <span className="mp-text-ui text-[var(--fg-muted)] tabular-nums truncate min-w-0">
                    {qualityTag}
                  </span>
                )}
              </div>
            )}
          </div>
        </td>

        {/* 3. 多行结构化路径列（次要信息：默认单行文件名，可展开完整路径，支持全路径一键复制） */}
        <td className="relative px-3 py-2.5 min-w-[260px] align-middle">
          <div className={cn('flex flex-col gap-1 min-w-0 py-0.5', hasAnyPath && 'pr-8')}>
            {/* 源路径行 */}
            {item.src && (
              <div className="flex items-start gap-1.5 min-w-0">
                <span className="inline-flex shrink-0 items-center px-1.5 py-[1px] mt-[1px] rounded-[5px] bg-[var(--tile-bg)] text-[var(--fg-secondary)] mp-text-ui font-medium leading-[1.4] whitespace-nowrap">
                  {getStorageLabel(item.src_storage)}
                </span>
                <span className={cn(pathTextClass, 'mp-privacy')} title={safeTitle(item.src)}>
                  {renderPathText(srcSplit, 'text-[var(--fg-secondary)]')}
                </span>
                <button
                  type="button"
                  onClick={e => {
                    e.stopPropagation()
                    copyText(item.src || '', '源路径')
                  }}
                  title="复制源路径"
                  aria-label="复制源路径"
                  className={copyBtnClass}
                >
                  <Copy className="h-3 w-3" />
                </button>
              </div>
            )}

            {/* 目标路径行 */}
            {item.dest && (
              <div className="flex items-start gap-1.5 min-w-0">
                <CornerDownRight className="h-3.5 w-3.5 text-[var(--fg-muted)]/60 shrink-0 mt-[2px]" />
                <span className="inline-flex shrink-0 items-center px-1.5 py-[1px] mt-[1px] rounded-[5px] bg-[var(--tile-bg)] text-[var(--fg-secondary)] mp-text-ui font-medium leading-[1.4] whitespace-nowrap">
                  {getStorageLabel(item.dest_storage)}
                </span>
                <span className={cn(pathTextClass, 'mp-privacy')} title={safeTitle(item.dest)}>
                  {renderPathText(destSplit, 'text-[var(--fg-primary)]/90')}
                </span>
                <button
                  type="button"
                  onClick={e => {
                    e.stopPropagation()
                    copyText(item.dest || '', '目标路径')
                  }}
                  title="复制目标路径"
                  aria-label="复制目标路径"
                  className={copyBtnClass}
                >
                  <Copy className="h-3 w-3" />
                </button>
              </div>
            )}

            {/* 失败原因告警条（内联排障操作闭环） */}
            {!item.status && item.errmsg && (
              <div className="flex flex-wrap items-start justify-between gap-2 text-xs text-[var(--status-err)] bg-[var(--status-err-soft)] rounded-md px-2.5 py-1.5 mt-0.5">
                <span className="min-w-0 flex-1 break-words [overflow-wrap:anywhere] mp-privacy" title={safeTitle(item.errmsg)}>
                  {item.errmsg}
                </span>
                <div className="flex items-center gap-1 shrink-0">
                  <button
                    type="button"
                    onClick={e => {
                      e.stopPropagation()
                      openLogModal({
                        scope: 'transfer',
                        traceId: item.trace_id || undefined,
                        search: item.trace_id ? undefined : item.title || item.src,
                      })
                    }}
                    className="h-6 px-1.5 rounded-md mp-text-ui font-medium text-[var(--status-err)] hover:bg-[var(--status-err)]/15 focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-[var(--status-err)] transition-colors cursor-pointer"
                  >
                    查看失败日志
                  </button>
                  <button
                    type="button"
                    disabled={Boolean(retryingIds[item.id])}
                    onClick={e => {
                      e.stopPropagation()
                      void handleDirectRetryTransfer(item)
                    }}
                    className="h-6 px-1.5 rounded-md mp-text-ui font-medium text-[var(--status-err)] hover:bg-[var(--status-err)]/15 focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-[var(--status-err)] transition-colors cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed"
                  >
                    {retryingIds[item.id] ? '重试中…' : '重新整理'}
                  </button>
                  <button
                    type="button"
                    onClick={e => {
                      e.stopPropagation()
                      copyText(item.errmsg || '', '错误信息')
                    }}
                    className="h-6 px-1.5 rounded-md mp-text-ui font-medium text-[var(--status-err)] hover:bg-[var(--status-err)]/15 focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-[var(--status-err)] transition-colors cursor-pointer"
                  >
                    复制错误
                  </button>
                </div>
              </div>
            )}

            {/* 展开时渲染水平 2 步排障生命线（源文件 → 整理/移动） */}
            {pathExpanded && renderTransferLifeline(item)}
          </div>
          {hasAnyPath && (
            <button
              type="button"
              onClick={e => {
                e.stopPropagation()
                setDesktopExpandedPaths(prev => ({ ...prev, [item.id]: !pathExpanded }))
              }}
              title={pathExpanded ? '收起完整路径' : '展开完整路径'}
              aria-label={pathExpanded ? '收起完整路径' : '展开完整路径'}
              aria-expanded={pathExpanded}
              className="absolute right-2 top-1/2 -translate-y-1/2 h-6 w-6 mp-touch-target rounded-[6px] inline-flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)] transition-colors cursor-pointer"
            >
              <ChevronDown className={cn('h-3.5 w-3.5 transition-transform duration-150', pathExpanded && 'rotate-180')} />
            </button>
          )}
        </td>

        {/* 4. 状态 / 大小与时间列（1:1 对齐老版紧凑双行） */}
        <td className="w-[172px] px-3 py-2.5 whitespace-nowrap align-middle">
          <div className="flex flex-col gap-[5px]">
            <div className="flex items-center gap-1.5">
              {item.status ? (
                <span className="h-[22px] px-2 rounded-[6px] mp-text-ui font-medium inline-flex items-center bg-[var(--status-ok-soft)] text-[var(--status-ok)]">
                  成功
                </span>
              ) : (
                <span
                  title={safeTitle(item.errmsg) ?? '整理失败'}
                  className="h-[22px] px-2 rounded-[6px] mp-text-ui font-medium inline-flex items-center bg-[var(--status-err-soft)] text-[var(--status-err)] cursor-help"
                >
                  失败
                </span>
              )}
              <span className="h-[22px] px-2 rounded-[6px] mp-text-ui font-medium inline-flex items-center gap-1 bg-[var(--tile-bg)] text-[var(--fg-secondary)]">
                {getModeLabel(item.mode)}
              </span>
            </div>

            <div className="flex items-center gap-1 text-[12px] text-[var(--fg-muted)] tabular-nums leading-tight">
              {fileSize > 0 && (
                <>
                  <span>{formatBytes(fileSize, 2)}</span>
                  <span className="opacity-45">·</span>
                </>
              )}
              <span title={timeMeta.full} className="tabular-nums">{timeMeta.compact}</span>
            </div>
          </div>
        </td>

        {/* 5. 操作列：28×28 三点菜单 */}
        <td className="w-[44px] pl-1 pr-3 py-2.5 text-right align-middle">
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <button
                type="button"
                className="h-7 w-7 mp-touch-target rounded-[6px] inline-flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)] transition-colors cursor-pointer"
                title="更多操作"
                aria-label="更多操作"
              >
                <MoreVertical className="h-4 w-4" />
              </button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              <DropdownMenuItem onSelect={() => setReorganizeTargets([item])}>
                <RotateCcw className="h-3.5 w-3.5" />
                重新整理
              </DropdownMenuItem>
              {!item.status && (
                <DropdownMenuItem
                  onSelect={() =>
                    openLogModal({
                      scope: 'transfer',
                      traceId: item.trace_id || undefined,
                      search: item.trace_id ? undefined : item.title || item.src,
                    })
                  }
                >
                  <ScrollText className="h-3.5 w-3.5" />
                  查看失败日志
                </DropdownMenuItem>
              )}
              <DropdownMenuSeparator />
              <DropdownMenuItem danger onSelect={() => setDeleteTargets([item])}>
                <Trash2 className="h-3.5 w-3.5" />
                删除记录
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        </td>
      </tr>
    )
  }

  return (
    <div className="space-y-4">
      <PageTitle>整理历史</PageTitle>
      {/* ==================== 桌面端：1:1 老版高密度单卡片工作台 ==================== */}
      <div className="hidden md:flex flex-col mp-card">
        {/* 顶部 54px 标准工具栏 */}
        <div className="min-h-[54px] px-4 py-2.5 border-b border-[var(--border-hairline)] flex flex-wrap items-center justify-between gap-2">
          {/* 左：搜索框（combobox + 键盘建议选择） + 独立状态分段筛选 */}
          <div className="flex flex-wrap items-center gap-2">
            <div ref={searchBoxRef} className="relative w-[240px] xl:w-[280px]">
              <Search className="h-3.5 w-3.5 text-[var(--fg-muted)] absolute left-2.5 top-1/2 -translate-y-1/2 pointer-events-none" />
              <Input
                ref={desktopSearchInputRef}
                role="combobox"
                aria-expanded={searchSuggestOpen && searchSuggestions.length > 0}
                aria-controls={suggestListboxId}
                aria-autocomplete="list"
                aria-activedescendant={
                  searchSuggestOpen && activeSuggestIdx >= 0 ? `${suggestListboxId}-opt-${activeSuggestIdx}` : undefined
                }
                value={searchInput}
                onFocus={() => setSearchSuggestOpen(true)}
                onChange={e => {
                  setSearchInput(e.target.value)
                  setSearchSuggestOpen(true)
                  setActiveSuggestIdx(-1)
                }}
                onKeyDown={e => {
                  if (e.key === 'ArrowDown') {
                    if (searchSuggestions.length === 0) return
                    e.preventDefault()
                    setSearchSuggestOpen(true)
                    setActiveSuggestIdx(prev => (prev + 1) % searchSuggestions.length)
                    return
                  }
                  if (e.key === 'ArrowUp') {
                    if (searchSuggestions.length === 0) return
                    e.preventDefault()
                    setSearchSuggestOpen(true)
                    setActiveSuggestIdx(prev => (prev <= 0 ? searchSuggestions.length - 1 : prev - 1))
                    return
                  }
                  if (e.key === 'Escape') {
                    setSearchSuggestOpen(false)
                    setActiveSuggestIdx(-1)
                    return
                  }
                  if (e.key === 'Enter') {
                    e.preventDefault()
                    if (searchSuggestOpen && activeSuggestIdx >= 0 && searchSuggestions[activeSuggestIdx]) {
                      applySearchValue(searchSuggestions[activeSuggestIdx])
                    } else {
                      setDebouncedSearch(searchInput.trim())
                      setPage(1)
                      setSearchSuggestOpen(false)
                      setActiveSuggestIdx(-1)
                    }
                  }
                }}
                placeholder="搜索片名或路径（支持 * ?）"
                aria-label="搜索 (支持 * ? 通配符)"
                className="pl-8 pr-14 h-8 text-xs"
              />
              <div className="absolute right-1 top-1/2 -translate-y-1/2 flex items-center gap-0.5">
                {searchInput ? (
                  <button
                    type="button"
                    onClick={() => applySearchValue('')}
                    title="清空搜索"
                    aria-label="清空搜索"
                    className="mp-touch-target h-6 w-6 rounded-md inline-flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)] cursor-pointer"
                  >
                    <X className="h-3 w-3" />
                  </button>
                ) : (
                  <kbd
                    aria-hidden="true"
                    className="pointer-events-none hidden sm:inline-flex items-center justify-center h-[18px] min-w-[18px] px-1 mr-0.5 rounded-[4px] bg-[var(--tile-bg)] border border-[var(--border-subtle)] font-mono mp-text-ui text-[var(--fg-muted)]"
                  >
                    /
                  </kbd>
                )}
                {searchSuggestions.length > 0 && (
                  <button
                    type="button"
                    onClick={() => {
                      setSearchSuggestOpen(prev => !prev)
                      setActiveSuggestIdx(-1)
                    }}
                    title="作品快捷建议"
                    aria-label="作品快捷建议"
                    aria-expanded={searchSuggestOpen}
                    className="mp-touch-target h-6 w-6 rounded-md inline-flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)] cursor-pointer"
                  >
                    <ChevronDown className={cn('h-3.5 w-3.5 transition-transform', searchSuggestOpen && 'rotate-180')} />
                  </button>
                )}
              </div>

              {searchSuggestOpen && searchSuggestions.length > 0 && (
                <div
                  id={suggestListboxId}
                  role="listbox"
                  aria-label="搜索建议"
                  className="absolute left-0 right-0 top-[calc(100%+4px)] z-[var(--z-dropdown)] rounded-[10px] border border-[var(--border-subtle)] bg-[var(--bg-elevated)] [box-shadow:var(--menu-shadow)] py-1 max-h-[260px] overflow-y-auto"
                >
                  {searchSuggestions.map((hint, i) => {
                    const isCurrent = searchInput.trim() === hint
                    const isFocused = i === activeSuggestIdx
                    return (
                      <button
                        key={hint}
                        id={`${suggestListboxId}-opt-${i}`}
                        role="option"
                        aria-selected={isFocused || isCurrent}
                        type="button"
                        onMouseEnter={() => setActiveSuggestIdx(i)}
                        onClick={() => applySearchValue(hint)}
                        className={cn(
                          'w-full px-3 py-1.5 text-left text-xs flex items-center gap-2 transition-colors cursor-pointer',
                          isFocused || isCurrent
                            ? 'bg-[var(--accent-soft)] text-[var(--accent-text)] font-medium'
                            : 'text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)]',
                        )}
                      >
                        <span className="truncate mp-privacy" title={safeTitle(hint)}>
                          {hint}
                        </span>
                      </button>
                    )
                  })}
                </div>
              )}
            </div>

            <SegmentedControl
              size="sm"
              ariaLabel="按状态筛选"
              value={statusFilter}
              onValueChange={val => {
                setStatusFilter(val)
                setPage(1)
              }}
              options={STATUS_FILTER_OPTIONS}
            />
          </div>

          {/* 右：顶栏恒定 ≤3 个决策点（整理队列 / 分组视图 / 更多），多选态操作统一迁至底部浮动栏 */}
          <div className="flex items-center gap-1.5 flex-wrap">
            <Button
              size="sm"
              variant={groupMode ? 'tonal' : 'ghost'}
              onClick={() => setGroupMode(prev => !prev)}
              aria-label={groupMode ? '切回列表视图' : '切换分组视图'}
            >
              {groupMode ? <List className="h-3.5 w-3.5" /> : <Layers className="h-3.5 w-3.5" />}
              {groupMode ? '列表视图' : '分组视图'}
            </Button>

            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <Button size="icon" variant="ghost" title="更多操作" aria-label="更多操作">
                  <MoreHorizontal className="h-4 w-4" />
                </Button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                <DropdownMenuItem onSelect={() => void historyQ.refetch()}>
                  <RefreshCw className={cn('h-3.5 w-3.5', historyQ.isFetching && 'animate-spin motion-reduce:animate-none')} />
                  刷新列表
                </DropdownMenuItem>
                {groupMode && groupedRows.length > 0 && (
                  <DropdownMenuItem onSelect={toggleAllGroups}>
                    {allGroupsCollapsed ? (
                      <ChevronsUpDown className="h-3.5 w-3.5" />
                    ) : (
                      <ChevronsDownUp className="h-3.5 w-3.5" />
                    )}
                    {allGroupsCollapsed ? '全部展开分组' : '全部折叠分组'}
                  </DropdownMenuItem>
                )}
                <DropdownMenuSeparator />
                <DropdownMenuItem
                  danger
                  disabled={total === 0 && rows.length === 0}
                  onSelect={() => setClearAllOpen(true)}
                >
                  <Trash2 className="h-3.5 w-3.5" />
                  清空全部记录
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </div>
        </div>

        {/* 4 列高密度表格 */}
        {historyQ.isLoading && !historyQ.data ? (
          <div className="p-4 space-y-3">
            {Array.from({ length: 6 }).map((_, i) => (
              <Skeleton key={i} className="h-14 w-full rounded-lg" />
            ))}
          </div>
        ) : historyQ.isError ? (
          <QueryErrorState
            framed={false}
            title="加载整理历史失败"
            error={historyQ.error}
            onRetry={() => void historyQ.refetch()}
            retrying={historyQ.isFetching}
          />
        ) : rows.length === 0 ? (
          <EmptyState
            icon={<FolderTree className="h-8 w-8" />}
            title="暂无整理记录"
            action={
              hasActiveFilters ? (
                <Button size="sm" variant="tonal" onClick={resetAllFilters}>
                  清空搜索条件
                </Button>
              ) : undefined
            }
          />
        ) : (
          <div className="overflow-x-auto">
            <table className="w-full min-w-[820px] table-fixed border-collapse text-left">
              <thead>
                <tr className="h-[38px] bg-[var(--surface-recessed)] border-b border-[var(--border-hairline)] text-[12px] font-medium text-[var(--fg-muted)]">
                  <th className="w-[44px] pl-4 pr-2">
                    <Checkbox checked={allRowsSelected} onCheckedChange={toggleAllSelect} aria-label="全选本页记录" />
                  </th>
                  <th
                    className={cn(
                      'px-3 font-medium',
                      groupMode ? 'w-[200px] max-w-[200px]' : 'w-[260px] xl:w-[290px] max-w-[290px]',
                    )}
                  >
                    {groupMode ? '季集' : '标题'}
                  </th>
                  <th className="px-3 font-medium min-w-[260px]">路径</th>
                  <th className="w-[172px] px-3 font-medium">状态 / 大小</th>
                  <th className="w-[44px] pl-1 pr-3" aria-label="行操作" />
                </tr>
              </thead>
              <tbody>
                {groupMode
                  ? groupedRows.map(group => {
                      const collapsed = Boolean(collapsedGroups[group.title])
                      const groupAllSelected = group.items.every(i => Boolean(selectedIds[i.id]))
                      return (
                        <React.Fragment key={group.title}>
                          <tr className="bg-[var(--surface-recessed)] border-b border-[var(--border-hairline)]">
                            <td colSpan={5} className="px-4 py-2">
                              <div className="flex items-center gap-2">
                                <button
                                  type="button"
                                  onClick={() =>
                                    setCollapsedGroups(prev => ({ ...prev, [group.title]: !collapsed }))
                                  }
                                  title={collapsed ? `展开 ${group.title}` : `收起 ${group.title}`}
                                  aria-label={collapsed ? `展开 ${group.title}` : `收起 ${group.title}`}
                                  aria-expanded={!collapsed}
                                  className="h-6 w-6 mp-touch-target rounded-md inline-flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--fg-primary)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)] cursor-pointer"
                                >
                                  {collapsed ? (
                                    <ChevronRight className="h-3.5 w-3.5" />
                                  ) : (
                                    <ChevronDown className="h-3.5 w-3.5" />
                                  )}
                                </button>
                                <Checkbox
                                  checked={groupAllSelected}
                                  onCheckedChange={() => toggleGroupSelect(group.items)}
                                  aria-label={`选择分组 ${group.title} 全部记录`}
                                />
                                <span
                                  className="text-[13px] font-semibold text-[var(--fg-primary)]"
                                  title={group.title}
                                >
                                  {group.title}
                                </span>
                                <span className="px-1.5 h-[18px] rounded-full mp-text-ui font-medium tabular-nums bg-[var(--tile-hover-bg)] text-[var(--fg-secondary)] inline-flex items-center">
                                  {group.items.length}
                                </span>
                                {group.failedCount > 0 && (
                                  <span className="px-1.5 h-[18px] rounded-full mp-text-ui font-medium tabular-nums bg-[var(--status-err-soft)] text-[var(--status-err)] inline-flex items-center">
                                    {group.failedCount} 失败
                                  </span>
                                )}
                              </div>
                            </td>
                          </tr>
                          {!collapsed && group.items.map(item => renderDesktopRow(item))}
                        </React.Fragment>
                      )
                    })
                  : rows.map(item => renderDesktopRow(item))}
              </tbody>
            </table>
          </div>
        )}

        {/* 底部分页栏（空数据时隐藏；1:1 复刻老版完整数字分页条） */}
        {total > 0 && (
          <div className="px-4 py-2 border-t border-[var(--border-hairline)] flex flex-wrap items-center justify-between gap-3 text-xs text-[var(--fg-secondary)]">
            <div className="flex items-center gap-3">
              <div className="w-[96px]">
                <Select
                  value={String(pageSize)}
                  onValueChange={v => {
                    setPageSize(Number(v) || 50)
                    setPage(1)
                  }}
                  options={[
                    { value: '25', label: '25 条/页' },
                    { value: '50', label: '50 条/页' },
                    { value: '100', label: '100 条/页' },
                    { value: '500', label: '500 条/页' },
                    { value: '1000', label: '1000 条/页' },
                  ]}
                  aria-label="每页显示条数"
                  className="h-[30px] text-xs"
                />
              </div>
              <span className="tabular-nums text-[var(--fg-muted)]">
                {beginIndex} - {endIndex} / {total}
              </span>
            </div>

            <nav aria-label="分页导航" className="flex items-center gap-0.5">
              <button
                type="button"
                disabled={page <= 1}
                onClick={() => setPage(1)}
                title="首页"
                aria-label="首页"
                className="h-7 w-7 mp-touch-target rounded-[6px] inline-flex items-center justify-center text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)] disabled:opacity-35 disabled:pointer-events-none transition-colors cursor-pointer"
              >
                <ChevronsLeft className="h-3.5 w-3.5" />
              </button>
              <button
                type="button"
                disabled={page <= 1}
                onClick={() => setPage(p => Math.max(1, p - 1))}
                title="上一页"
                aria-label="上一页"
                className="h-7 w-7 mp-touch-target rounded-[6px] inline-flex items-center justify-center text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)] disabled:opacity-35 disabled:pointer-events-none transition-colors cursor-pointer"
              >
                <ChevronLeft className="h-3.5 w-3.5" />
              </button>

              {paginationItems.map(p =>
                typeof p === 'number' ? (
                  <button
                    key={p}
                    type="button"
                    onClick={() => setPage(p)}
                    aria-current={p === page ? 'page' : undefined}
                    className={cn(
                      'min-w-7 h-7 mp-touch-target px-1.5 rounded-[6px] text-xs tabular-nums inline-flex items-center justify-center focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)] transition-colors cursor-pointer',
                      p === page
                        ? 'bg-[var(--accent-soft)] text-[var(--accent-text)] font-semibold'
                        : 'text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)]',
                    )}
                  >
                    {p}
                  </button>
                ) : (
                  <span
                    key={p}
                    className="w-6 h-7 inline-flex items-center justify-center text-xs text-[var(--fg-muted)] select-none"
                  >
                    …
                  </span>
                ),
              )}

              <button
                type="button"
                disabled={page >= totalPages}
                onClick={() => setPage(p => Math.min(totalPages, p + 1))}
                title="下一页"
                aria-label="下一页"
                className="h-7 w-7 mp-touch-target rounded-[6px] inline-flex items-center justify-center text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)] disabled:opacity-35 disabled:pointer-events-none transition-colors cursor-pointer"
              >
                <ChevronRight className="h-3.5 w-3.5" />
              </button>
              <button
                type="button"
                disabled={page >= totalPages}
                onClick={() => setPage(totalPages)}
                title="尾页"
                aria-label="尾页"
                className="h-7 w-7 mp-touch-target rounded-[6px] inline-flex items-center justify-center text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)] disabled:opacity-35 disabled:pointer-events-none transition-colors cursor-pointer"
              >
                <ChevronsRight className="h-3.5 w-3.5" />
              </button>
            </nav>
          </div>
        )}
      </div>

      {/* ==================== 移动端（<md）：紧凑卡片流 ==================== */}
      <div className="md:hidden space-y-3">
        <div className="flex items-center justify-between gap-2">
          <div className="relative flex-1">
            <Search className="h-3.5 w-3.5 text-[var(--fg-muted)] absolute left-2.5 top-1/2 -translate-y-1/2 pointer-events-none" />
            <Input
              ref={mobileSearchInputRef}
              value={searchInput}
              onChange={e => setSearchInput(e.target.value)}
              placeholder="搜索 (支持 * ? 通配符)"
              aria-label="搜索整理记录（支持 * ? 通配符）"
              className="pl-8 pr-10 h-10 text-xs"
            />
            {searchInput && (
              <button
                type="button"
                onClick={() => applySearchValue('')}
                aria-label="清空搜索"
                className="h-10 w-10 rounded-md absolute right-0 top-1/2 -translate-y-1/2 inline-flex items-center justify-center text-[var(--fg-muted)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)] cursor-pointer"
              >
                <X className="h-3.5 w-3.5" />
              </button>
            )}
          </div>

          <div className="flex items-center gap-1 shrink-0">
            <Button
              size="icon"
              variant="secondary"
              className="h-10 w-10"
              onClick={() => void historyQ.refetch()}
              title="刷新列表"
              aria-label="刷新列表"
            >
              <RefreshCw className={cn('h-4 w-4', historyQ.isFetching && 'animate-spin motion-reduce:animate-none')} />
            </Button>
            <Button
              size="icon"
              variant={mobileBatchMode ? 'primary' : 'secondary'}
              className="h-10 w-10"
              onClick={() => {
                setMobileBatchMode(prev => !prev)
                setSelectedIds({})
                lastSelectedIdRef.current = null
              }}
              title="批量选择"
              aria-label={mobileBatchMode ? '退出批量选择' : '进入批量选择'}
              aria-pressed={mobileBatchMode}
            >
              <CheckSquare className="h-4 w-4" />
            </Button>
          </div>
        </div>

        {/* 移动端独立状态分段筛选（多选批量操作已统一迁至页面底部浮动上下文操作栏） */}
        <SegmentedControl
          size="sm"
          fullWidth
          ariaLabel="移动端按状态筛选"
          value={statusFilter}
          onValueChange={val => {
            setStatusFilter(val)
            setPage(1)
          }}
          options={STATUS_FILTER_OPTIONS}
        />

        {historyQ.isLoading && !historyQ.data ? (
          <div className="space-y-3">
            {Array.from({ length: 4 }).map((_, i) => (
              <Skeleton key={i} className="h-40 w-full rounded-xl" />
            ))}
          </div>
        ) : historyQ.isError ? (
          <QueryErrorState
            title="加载整理历史失败"
            error={historyQ.error}
            onRetry={() => void historyQ.refetch()}
            retrying={historyQ.isFetching}
          />
        ) : rows.length === 0 ? (
          <div className="mp-card">
            <EmptyState
              icon={<FolderTree className="h-7 w-7" />}
              title="暂无整理记录"
              action={
                hasActiveFilters ? (
                  <Button size="sm" variant="tonal" onClick={resetAllFilters}>
                    清空搜索条件
                  </Button>
                ) : undefined
              }
            />
          </div>
        ) : (
          <div className="space-y-3">
            {rows.map(item => {
              const checked = Boolean(selectedIds[item.id])
              const expanded = Boolean(mobileExpandedPaths[item.id])
              const isTv = isTvItem(item)
              const timeMeta = formatCompactNaturalTime(item.date, item.date_ts)
              const fileSize = getHistoryFileSize(item)
              const episodeMeta = getSeasonEpisodeTagMeta(item)
              const qualityTag = getQualityTag(item)
              const srcName = splitPathDirAndName(item.src).name
              const destName = splitPathDirAndName(item.dest).name
              const itemLabel = item.title || srcName || `记录 #${item.id}`
              const mobileCheckboxId = `history-mobile-select-${item.id}`
              return (
                <div key={item.id} className="mp-card p-3 space-y-2">
                  <div className="grid grid-cols-[1fr_40px] gap-2 items-start">
                    <div className="min-w-0">
                      <div className="flex flex-wrap items-center gap-x-1.5 gap-y-1 text-sm font-semibold text-[var(--fg-primary)] leading-[1.4] break-words">
                        <span className="min-w-0" title={item.title || undefined}>
                          {item.title || '未识别'}
                        </span>
                        {episodeMeta.full && (
                          <span
                            title={episodeMeta.full}
                            className="inline-flex items-center max-w-[140px] truncate px-1.5 py-[1px] rounded-[5px] bg-[var(--accent-soft)] text-[var(--accent-text)] mp-text-ui font-semibold leading-[1.4] tabular-nums shrink-0"
                          >
                            {episodeMeta.short || episodeMeta.full}
                          </span>
                        )}
                      </div>
                      <div className="mt-1 flex flex-wrap items-center gap-1.5 min-w-0">
                        {item.category && (
                          <span className="shrink-0 h-[18px] px-1.5 rounded-[5px] inline-flex items-center bg-[var(--tile-bg)] text-[var(--fg-secondary)] mp-text-ui font-medium">
                            {item.category}
                          </span>
                        )}
                        <span className="shrink-0 h-[18px] px-1.5 rounded-[5px] inline-flex items-center bg-[var(--tile-bg)] text-[var(--fg-muted)] mp-text-ui font-medium">
                          {isTv ? '剧集' : '电影'}
                        </span>
                        {qualityTag && (
                          <span className="mp-text-ui text-[var(--fg-muted)] tabular-nums">
                            {qualityTag}
                          </span>
                        )}
                        {item.year && (
                          <span className="mp-text-ui text-[var(--fg-muted)] tabular-nums">
                            {item.year}
                          </span>
                        )}
                      </div>
                    </div>

                    <div className="flex justify-end">
                      {mobileBatchMode ? (
                        <label
                          htmlFor={mobileCheckboxId}
                          className="h-10 w-10 -mt-2 -mr-2 inline-flex items-center justify-center cursor-pointer"
                        >
                          <Checkbox
                            id={mobileCheckboxId}
                            checked={checked}
                            aria-label={`选择 ${itemLabel}`}
                            onCheckedChange={() => toggleRowSelect(item, false)}
                          />
                        </label>
                      ) : (
                        <DropdownMenu>
                          <DropdownMenuTrigger asChild>
                            <button
                              type="button"
                              title="更多操作"
                              aria-label={`更多操作：${itemLabel}`}
                              className="h-10 w-10 -mt-2 -mr-2 rounded-lg inline-flex items-center justify-center text-[var(--fg-muted)] hover:bg-[var(--tile-hover-bg)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)] cursor-pointer"
                            >
                              <MoreVertical className="h-4 w-4" />
                            </button>
                          </DropdownMenuTrigger>
                          <DropdownMenuContent align="end">
                            <DropdownMenuItem onSelect={() => setReorganizeTargets([item])}>
                              <RotateCcw className="h-3.5 w-3.5" />
                              重新整理
                            </DropdownMenuItem>
                            {!item.status && (
                              <DropdownMenuItem
                                onSelect={() =>
                                  openLogModal({
                                    scope: 'transfer',
                                    traceId: item.trace_id || undefined,
                                    search: item.trace_id ? undefined : item.title || item.src,
                                  })
                                }
                              >
                                <ScrollText className="h-3.5 w-3.5" />
                                查看失败日志
                              </DropdownMenuItem>
                            )}
                            <DropdownMenuSeparator />
                            <DropdownMenuItem danger onSelect={() => setDeleteTargets([item])}>
                              <Trash2 className="h-3.5 w-3.5" />
                              删除记录
                            </DropdownMenuItem>
                          </DropdownMenuContent>
                        </DropdownMenu>
                      )}
                    </div>
                  </div>

                  {/* 中段路径凹槽（次要信息：默认仅文件名，点击展开完整路径，支持一键复制） */}
                  <div
                    role="button"
                    tabIndex={0}
                    aria-expanded={expanded}
                    aria-label={expanded ? '收起完整路径' : '展开完整路径'}
                    onClick={() =>
                      setMobileExpandedPaths(prev => ({ ...prev, [item.id]: !expanded }))
                    }
                    onKeyDown={e => {
                      if (e.key === 'Enter' || e.key === ' ') {
                        e.preventDefault()
                        setMobileExpandedPaths(prev => ({ ...prev, [item.id]: !expanded }))
                      }
                    }}
                    className="mp-well p-3 space-y-1.5 text-xs cursor-pointer focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)]"
                  >
                    <div className="flex items-start gap-1.5 min-w-0">
                      <span className="px-1.5 py-[1px] rounded-md mp-text-ui bg-[var(--bg-surface)] text-[var(--fg-secondary)] shrink-0">
                        {getStorageLabel(item.src_storage)}
                      </span>
                      <span
                        title={safeTitle(item.src)}
                        className={cn(
                          'flex-1 min-w-0 text-[var(--fg-secondary)] tabular-nums mp-privacy',
                          expanded ? 'break-words [overflow-wrap:anywhere]' : 'truncate',
                        )}
                      >
                        {(expanded ? item.src : srcName) || '—'}
                      </span>
                      {item.src && (
                        <button
                          type="button"
                          onClick={e => {
                            e.stopPropagation()
                            copyText(item.src || '', '源路径')
                          }}
                          title="复制源路径"
                          aria-label="复制源路径"
                          className="h-5 w-5 mp-touch-target rounded-md inline-flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--fg-primary)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)] shrink-0 cursor-pointer"
                        >
                          <Copy className="h-3 w-3" />
                        </button>
                      )}
                    </div>
                    <div className="pl-2 text-[var(--fg-muted)]">
                      <ArrowDown className="h-3 w-3" />
                    </div>
                    <div className="flex items-start gap-1.5 min-w-0">
                      <span className="px-1.5 py-[1px] rounded-md mp-text-ui bg-[var(--tile-hover-bg)] text-[var(--fg-primary)] shrink-0">
                        {getStorageLabel(item.dest_storage)}
                      </span>
                      <span
                        title={safeTitle(item.dest)}
                        className={cn(
                          'flex-1 min-w-0 text-[var(--fg-primary)] font-medium tabular-nums mp-privacy',
                          expanded ? 'break-words [overflow-wrap:anywhere]' : 'truncate',
                        )}
                      >
                        {(expanded ? item.dest : destName) || '—'}
                      </span>
                      {item.dest && (
                        <button
                          type="button"
                          onClick={e => {
                            e.stopPropagation()
                            copyText(item.dest || '', '目标路径')
                          }}
                          title="复制目标路径"
                          aria-label="复制目标路径"
                          className="h-5 w-5 mp-touch-target rounded-md inline-flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--fg-primary)] focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)] shrink-0 cursor-pointer"
                        >
                          <Copy className="h-3 w-3" />
                        </button>
                      )}
                    </div>
                    {expanded && renderTransferLifeline(item)}
                  </div>

                  {!item.status && item.errmsg && (
                    <div className="rounded-lg bg-[var(--status-err-soft)] px-2.5 py-2 space-y-1.5 text-xs text-[var(--status-err)]">
                      <div className="break-words [overflow-wrap:anywhere] mp-privacy" title={safeTitle(item.errmsg)}>
                        {item.errmsg}
                      </div>
                      <div className="flex flex-wrap items-center gap-1.5">
                        <button
                          type="button"
                          onClick={() =>
                            openLogModal({
                              scope: 'transfer',
                              traceId: item.trace_id || undefined,
                              search: item.trace_id ? undefined : item.title || item.src,
                            })
                          }
                          className="h-7 px-2 rounded-md mp-text-ui font-medium bg-[var(--status-err)]/12 text-[var(--status-err)] focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-[var(--status-err)] cursor-pointer"
                        >
                          查看失败日志
                        </button>
                        <button
                          type="button"
                          disabled={Boolean(retryingIds[item.id])}
                          onClick={() => void handleDirectRetryTransfer(item)}
                          className="h-7 px-2 rounded-md mp-text-ui font-medium bg-[var(--status-err)]/12 text-[var(--status-err)] focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-[var(--status-err)] cursor-pointer disabled:opacity-50 disabled:cursor-not-allowed"
                        >
                          {retryingIds[item.id] ? '重试中…' : '重新整理'}
                        </button>
                        <button
                          type="button"
                          onClick={() => copyText(item.errmsg || '', '错误信息')}
                          className="h-7 px-2 rounded-md mp-text-ui font-medium bg-[var(--status-err)]/12 text-[var(--status-err)] focus-visible:outline-2 focus-visible:outline-offset-1 focus-visible:outline-[var(--status-err)] cursor-pointer"
                        >
                          复制错误
                        </button>
                      </div>
                    </div>
                  )}

                  <div className="flex items-center justify-between gap-2 pt-0.5">
                    <div className="flex items-center gap-1.5">
                      <Badge tone={item.status ? 'ok' : 'err'}>{item.status ? '成功' : '失败'}</Badge>
                      <Badge tone="neutral">{getModeLabel(item.mode)}</Badge>
                    </div>
                    <span className="mp-text-ui text-[var(--fg-muted)] tabular-nums">
                      {fileSize > 0 ? `${formatBytes(fileSize, 2)} · ` : ''}
                      {timeMeta.compact}
                    </span>
                  </div>
                </div>
              )
            })}

            {totalPages > 1 && (
              <div className="flex items-center justify-center gap-2 pt-1">
                <Button
                  size="sm"
                  variant="secondary"
                  className="h-10 px-4"
                  disabled={page <= 1}
                  onClick={() => setPage(p => Math.max(1, p - 1))}
                >
                  上一页
                </Button>
                <span className="text-xs tabular-nums text-[var(--fg-secondary)]">
                  {page} / {totalPages}
                </span>
                <Button
                  size="sm"
                  variant="secondary"
                  className="h-10 px-4"
                  disabled={page >= totalPages}
                  onClick={() => setPage(p => Math.min(totalPages, p + 1))}
                >
                  下一页
                </Button>
              </div>
            )}
          </div>
        )}
      </div>

      {/* 重新设计的「删除整理记录」确认面板：摘要预览 + 无框凹槽范围开关 + 高危防错确认 + 可控批量进度 */}
      <Dialog
        open={deleteTargets.length > 0}
        onOpenChange={open => (!open && !deleteMut.isPending ? setDeleteTargets([]) : undefined)}
      >
        <DialogContent size="md">
          {(() => {
            const willDeleteSrc = deleteSrcChecked && deleteSummary.srcCount > 0
            const willDeleteDest = deleteDestChecked && deleteSummary.destCount > 0
            const isDestructiveFileOp = willDeleteSrc || willDeleteDest
            const singleItem = deleteTargets.length === 1 ? deleteTargets[0] : null
            const singleEpTag = singleItem ? getSeasonEpisodeTag(singleItem) : ''
            const confirmLabel =
              willDeleteSrc && willDeleteDest
                ? '彻底删除记录与全部文件'
                : willDeleteSrc
                  ? '删除记录与源文件'
                  : willDeleteDest
                    ? '删除记录与媒体库文件'
                    : '仅删除记录'
            const scope: 'record' | 'src' | 'dest' | 'all' =
              willDeleteSrc && willDeleteDest
                ? 'all'
                : willDeleteSrc
                  ? 'src'
                  : willDeleteDest
                    ? 'dest'
                    : 'record'
            const destDetailText =
              deleteSummary.destCount === 0
                ? '所选记录无已入库的目标文件'
                : '移除整理后的媒体库目标文件'
            const deleteProgressPct =
              deleteProgress && deleteProgress.total > 0
                ? Math.min(100, Math.round((deleteProgress.current / deleteProgress.total) * 100))
                : 0

            return (
              <>
                <DialogHeader>
                  <div className="flex items-start gap-3">
                    <span
                      className={cn(
                        'h-9 w-9 rounded-xl inline-flex items-center justify-center shrink-0 transition-colors',
                        isDestructiveFileOp
                          ? 'bg-[var(--status-err-soft)] text-[var(--status-err)]'
                          : 'bg-[var(--tile-bg)] text-[var(--fg-secondary)]',
                      )}
                    >
                      {isDestructiveFileOp ? <AlertTriangle className="h-4.5 w-4.5" /> : <Trash2 className="h-4.5 w-4.5" />}
                    </span>
                    <div className="min-w-0 flex-1">
                      <DialogTitle>删除整理记录</DialogTitle>
                      <DialogDescription className="mt-0.5 tabular-nums">
                        {singleItem ? (
                          <>
                            <span className="mp-privacy">
                              {singleItem.title || splitPathDirAndName(singleItem.src).name || '未识别条目'}
                            </span>
                            {singleEpTag ? ` ${singleEpTag}` : ''}
                            {deleteSummary.totalBytes > 0 ? ` · ${formatBytes(deleteSummary.totalBytes, 2)}` : ''}
                          </>
                        ) : (
                          `已选 ${deleteTargets.length} 条记录${deleteSummary.totalBytes > 0 ? ` · 合计 ${formatBytes(deleteSummary.totalBytes, 2)}` : ''}`
                        )}
                      </DialogDescription>
                    </div>
                  </div>
                </DialogHeader>

                <DialogBody className="space-y-4">
                  {/* 区块 1：受影响对象紧凑摘要 */}
                  <div className="mp-well min-w-0 overflow-hidden px-3.5 py-2.5 text-xs space-y-1.5">
                    {singleItem ? (
                      <>
                        {singleItem.src && (
                          <div className="flex items-start gap-2 min-w-0">
                            <span className="px-1.5 py-[1px] rounded-md bg-[var(--bg-surface)] mp-text-ui font-medium text-[var(--fg-muted)] shrink-0">
                              源 · {getStorageLabel(singleItem.src_storage)}
                            </span>
                            <span
                              className="min-w-0 flex-1 font-mono text-xs text-[var(--fg-secondary)] break-all mp-privacy"
                              title={safeTitle(singleItem.src)}
                            >
                              {splitPathDirAndName(singleItem.src).name || singleItem.src}
                            </span>
                          </div>
                        )}
                        {singleItem.dest && (
                          <div className="flex items-start gap-2 min-w-0">
                            <span className="px-1.5 py-[1px] rounded-md bg-[var(--bg-surface)] mp-text-ui font-medium text-[var(--fg-muted)] shrink-0">
                              库 · {getStorageLabel(singleItem.dest_storage)}
                            </span>
                            <span
                              className="min-w-0 flex-1 font-mono text-xs text-[var(--fg-primary)] break-all mp-privacy"
                              title={safeTitle(singleItem.dest)}
                            >
                              {splitPathDirAndName(singleItem.dest).name || singleItem.dest}
                            </span>
                          </div>
                        )}
                      </>
                    ) : (
                      <div className="space-y-1.5">
                        {deleteTargets.slice(0, 3).map(it => {
                          const ep = getSeasonEpisodeTag(it)
                          return (
                            <div key={it.id} className="flex items-center justify-between gap-2 min-w-0">
                              <div className="flex items-center gap-2 min-w-0">
                                <span
                                  className={cn(
                                    'h-1.5 w-1.5 rounded-full shrink-0',
                                    it.status ? 'bg-[var(--status-ok)]' : 'bg-[var(--status-err)]',
                                  )}
                                />
                                <span
                                  className="text-[var(--fg-primary)] font-medium truncate mp-privacy"
                                  title={safeTitle(it.title || it.src)}
                                >
                                  {it.title || splitPathDirAndName(it.src).name || '未识别条目'}
                                  {ep ? ` ${ep}` : ''}
                                </span>
                              </div>
                              <span className="mp-text-ui text-[var(--fg-muted)] shrink-0">
                                {getModeLabel(it.mode)}
                              </span>
                            </div>
                          )
                        })}
                        {deleteTargets.length > 3 && (
                          <div className="mp-text-ui text-[var(--fg-muted)] pt-0.5 tabular-nums">
                            另含 {deleteTargets.length - 3} 条整理记录
                          </div>
                        )}
                      </div>
                    )}
                  </div>

                  {/* 区块 2：删除范围（无框凹槽 + 发丝分割，杜绝子卡片套娃；默认仅删历史记录） */}
                  <div className="mp-well overflow-hidden divide-y divide-[var(--border-hairline)]">
                    {/* 固定项：历史记录 */}
                    <div className="px-3.5 py-2.5 flex items-center justify-between gap-3">
                      <div className="flex items-center gap-2 min-w-0">
                        <span className="h-7 w-7 rounded-lg bg-[var(--tile-bg)] text-[var(--fg-secondary)] inline-flex items-center justify-center shrink-0">
                          <Database className="h-3.5 w-3.5" />
                        </span>
                        <div className="min-w-0">
                          <div className="text-[13px] font-medium text-[var(--fg-primary)]">删除历史记录</div>
                          <div className="mp-text-ui text-[var(--fg-muted)]">仅清除整理记录，不影响磁盘文件</div>
                        </div>
                      </div>
                      <span className="px-2 py-0.5 rounded-md bg-[var(--tile-bg)] mp-text-ui font-medium text-[var(--fg-muted)] shrink-0">
                        默认
                      </span>
                    </div>

                    {/* 可选项 1：同时删除源文件（纯布局容器，由 Switch 唯一承担键盘焦点） */}
                    <div
                      onClick={() => {
                        if (deleteSummary.srcCount > 0 && !deleteMut.isPending) {
                          setDeleteSrcChecked(v => !v)
                        }
                      }}
                      className={cn(
                        'px-3.5 py-2.5 flex items-center justify-between gap-3 transition-colors select-none',
                        deleteSummary.srcCount === 0
                          ? 'opacity-45 cursor-not-allowed'
                          : 'cursor-pointer hover:bg-[var(--tile-bg)]/60',
                        willDeleteSrc && 'bg-[color-mix(in_srgb,var(--status-err)_6%,transparent)]',
                      )}
                    >
                      <div className="flex items-center gap-2 min-w-0">
                        <span
                          className={cn(
                            'h-7 w-7 rounded-lg inline-flex items-center justify-center shrink-0 transition-colors',
                            willDeleteSrc
                              ? 'bg-[var(--status-err-soft)] text-[var(--status-err)]'
                              : 'bg-[var(--tile-bg)] text-[var(--fg-secondary)]',
                          )}
                        >
                          <HardDrive className="h-3.5 w-3.5" />
                        </span>
                        <div className="min-w-0">
                          <div className="flex items-center gap-1.5 flex-wrap">
                            <span className="text-[13px] font-medium text-[var(--fg-primary)]">同时删除源文件</span>
                            {deleteSummary.srcCount > 0 && (
                              <span className="mp-text-ui tabular-nums text-[var(--fg-muted)]">
                                {deleteSummary.srcStorageText} · {deleteSummary.srcCount} 项
                              </span>
                            )}
                          </div>
                          <div className="mp-text-ui text-[var(--fg-muted)]">
                            {deleteSummary.srcCount > 0
                              ? '移除原始文件，并联动清理下载器中已无其他文件的对应种子'
                              : '所选记录无关联源文件路径'}
                          </div>
                        </div>
                      </div>
                      <div onClick={e => e.stopPropagation()}>
                        <Switch
                          aria-label="同时删除源文件"
                          disabled={deleteSummary.srcCount === 0 || deleteMut.isPending}
                          checked={willDeleteSrc}
                          onCheckedChange={setDeleteSrcChecked}
                        />
                      </div>
                    </div>

                    {/* 可选项 2：同时删除媒体库文件 */}
                    <div
                      onClick={() => {
                        if (deleteSummary.destCount > 0 && !deleteMut.isPending) {
                          setDeleteDestChecked(v => !v)
                        }
                      }}
                      className={cn(
                        'px-3.5 py-2.5 flex items-center justify-between gap-3 transition-colors select-none',
                        deleteSummary.destCount === 0
                          ? 'opacity-45 cursor-not-allowed'
                          : 'cursor-pointer hover:bg-[var(--tile-bg)]/60',
                        willDeleteDest && 'bg-[color-mix(in_srgb,var(--status-err)_6%,transparent)]',
                      )}
                    >
                      <div className="flex items-center gap-2 min-w-0">
                        <span
                          className={cn(
                            'h-7 w-7 rounded-lg inline-flex items-center justify-center shrink-0 transition-colors',
                            willDeleteDest
                              ? 'bg-[var(--status-err-soft)] text-[var(--status-err)]'
                              : 'bg-[var(--tile-bg)] text-[var(--fg-secondary)]',
                          )}
                        >
                          <FolderOpen className="h-3.5 w-3.5" />
                        </span>
                        <div className="min-w-0">
                          <div className="flex items-center gap-1.5 flex-wrap">
                            <span className="text-[13px] font-medium text-[var(--fg-primary)]">同时删除媒体库文件</span>
                            {deleteSummary.destCount > 0 && (
                              <span className="mp-text-ui tabular-nums text-[var(--fg-muted)]">
                                {deleteSummary.destStorageText} · {deleteSummary.destCount} 项
                              </span>
                            )}
                          </div>
                          <div className="mp-text-ui text-[var(--fg-muted)] tabular-nums">{destDetailText}</div>
                        </div>
                      </div>
                      <div onClick={e => e.stopPropagation()}>
                        <Switch
                          aria-label="同时删除媒体库文件"
                          disabled={deleteSummary.destCount === 0 || deleteMut.isPending}
                          checked={willDeleteDest}
                          onCheckedChange={setDeleteDestChecked}
                        />
                      </div>
                    </div>
                  </div>

                  {/* 待删范围高对比度摘要提示（消除开关状态视差误判） */}
                  <div
                    data-testid="history-delete-scope-summary"
                    className={cn(
                      'rounded-lg border px-3 py-2 flex flex-wrap items-center gap-2 text-xs',
                      isDestructiveFileOp
                        ? 'border-[color-mix(in_srgb,var(--status-err)_40%,transparent)] bg-[var(--status-err-soft)] text-[var(--fg-primary)]'
                        : 'border-[var(--border-subtle)] bg-[var(--surface-recessed)] text-[var(--fg-secondary)]',
                    )}
                  >
                    <span className="font-semibold text-[var(--fg-primary)]">本次将删除：</span>
                    <span className="inline-flex items-center rounded-md px-2 py-1 mp-text-ui font-medium bg-[var(--surface-elevated)] text-[var(--fg-primary)] border border-[var(--border-subtle)]">
                      历史记录（{deleteTargets.length} 条）
                    </span>
                    {willDeleteSrc && (
                      <span className="inline-flex items-center rounded-md px-2 py-1 mp-text-ui font-semibold bg-[var(--status-err-solid)] text-white">
                        源文件与关联种子
                      </span>
                    )}
                    {willDeleteDest && (
                      <span className="inline-flex items-center rounded-md px-2 py-1 mp-text-ui font-semibold bg-[var(--status-err-solid)] text-white">
                        媒体库文件
                      </span>
                    )}
                  </div>

                  {/* 批量串行删除实时进度条 */}
                  {deleteMut.isPending && deleteProgress && (
                    <div className="mp-well px-3.5 py-2.5 space-y-2">
                      <div className="flex items-center justify-between gap-2 text-xs tabular-nums">
                        <span className="font-medium text-[var(--fg-primary)]">
                          正在删除 {deleteProgress.current} / {deleteProgress.total}
                        </span>
                        <span className="mp-text-ui text-[var(--fg-muted)]">
                          成功 {deleteProgress.okCount}
                          {deleteProgress.failCount > 0 ? ` · 失败 ${deleteProgress.failCount}` : ''}
                        </span>
                      </div>
                      <div
                        role="progressbar"
                        aria-valuenow={deleteProgressPct}
                        aria-valuemin={0}
                        aria-valuemax={100}
                        aria-label="批量删除进度"
                        className="h-1.5 w-full rounded-full bg-[var(--surface-recessed)] overflow-hidden"
                      >
                        <div
                          className="h-full rounded-full bg-[var(--status-err)] transition-[width] duration-200 ease-out"
                          style={{ width: `${Math.max(deleteProgressPct, 4)}%` }}
                        />
                      </div>
                    </div>
                  )}
                </DialogBody>

                <DialogFooter>
                  {deleteMut.isPending && deleteProgress ? (
                    <Button
                      variant="secondary"
                      size="sm"
                      disabled={deleteAborting}
                      onClick={() => {
                        deleteAbortRef.current = true
                        setDeleteAborting(true)
                      }}
                    >
                      <Square className="h-3 w-3" />
                      {deleteAborting ? '正在停止…' : '停止剩余'}
                    </Button>
                  ) : (
                    <Button
                      variant="ghost"
                      size="sm"
                      disabled={deleteMut.isPending}
                      onClick={() => setDeleteTargets([])}
                    >
                      取消
                    </Button>
                  )}
                  <Button
                    variant={isDestructiveFileOp ? 'danger' : 'primary'}
                    size="sm"
                    loading={deleteMut.isPending}
                    onClick={() =>
                      deleteMut.mutate({
                        items: deleteTargets,
                        deleteSrc: willDeleteSrc,
                        deleteDest: willDeleteDest,
                        scope,
                      })
                    }
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                    {confirmLabel}
                  </Button>
                </DialogFooter>
              </>
            )
          })()}
        </DialogContent>
      </Dialog>

      {/* 清空全部记录二次确认弹窗（仅删库记录，不影响物理文件） */}
      <DangerConfirmDialog
        open={clearAllOpen}
        onOpenChange={setClearAllOpen}
        title="清空全部整理记录？"
        description={`将清空共 ${total || rows.length} 条入库整理历史记录，仅清除数据库记录，不影响磁盘文件。`}
        confirmText="清空全部记录"
        loading={clearAllMut.isPending}
        onConfirm={() => clearAllMut.mutate()}
      />

      {/* 通用全功能重新整理弹窗（自动预填源路径/媒体 ID/季集，带右侧实时预览） */}
      <ReorganizeDialog
        open={reorganizeTargets.length > 0}
        onOpenChange={open => (!open ? setReorganizeTargets([]) : undefined)}
        historyItems={reorganizeTargets.map(toHistorySeed)}
        onSuccess={() => {
          setReorganizeTargets([])
          setSelectedIds({})
          lastSelectedIdRef.current = null
          void queryClient.invalidateQueries({ queryKey: ['history', 'transfer'] })
        }}
      />

      {/* 多选态底部浮动上下文操作栏（桌面与移动端共用，保持顶栏始终 ≤4 主控点） */}
      {(selectedArray.length > 0 || mobileBatchMode) && (
        <div
          role="region"
          aria-label="批量操作栏"
          data-testid="history-floating-batch-bar"
          className="fixed bottom-[max(16px,var(--safe-bottom))] left-1/2 -translate-x-1/2 z-[var(--z-popover,70)] w-[min(calc(100vw-24px),640px)] rounded-xl bg-[var(--bg-elevated)] border border-[var(--border-strong)] [box-shadow:var(--menu-shadow)] px-3.5 py-2 flex flex-wrap items-center justify-between gap-2"
        >
          <div className="flex items-center gap-2 min-w-0">
            <span className="px-2 h-6 rounded-md text-xs font-medium tabular-nums bg-[var(--accent-soft)] text-[var(--accent-text)] inline-flex items-center gap-1.5 whitespace-nowrap">
              <span>已选 {selectedArray.length} 项</span>
              {otherPageSelectedCount > 0 && (
                <span className="mp-text-ui opacity-85">含其他页 {otherPageSelectedCount} 项</span>
              )}
            </span>
            {mobileBatchMode && (
              <Button size="xs" variant="ghost" disabled={rows.length === 0} onClick={toggleAllSelect}>
                {allRowsSelected ? '取消本页' : '全选本页'}
              </Button>
            )}
          </div>

          <div className="flex items-center gap-1.5 flex-wrap shrink-0">
            <Button
              size="xs"
              variant="secondary"
              disabled={selectedArray.length === 0}
              onClick={() => setReorganizeTargets(selectedArray)}
            >
              <RotateCcw className="h-3 w-3" />
              重新整理
            </Button>
            <Button
              size="xs"
              variant="danger"
              disabled={selectedArray.length === 0}
              onClick={() => setDeleteTargets(selectedArray)}
            >
              <Trash2 className="h-3 w-3" />
              删除
            </Button>
            <Button
              size="xs"
              variant="ghost"
              onClick={() => {
                setSelectedIds({})
                lastSelectedIdRef.current = null
                if (mobileBatchMode) setMobileBatchMode(false)
              }}
            >
              取消
            </Button>
          </div>
        </div>
      )}
    </div>
  )
}
