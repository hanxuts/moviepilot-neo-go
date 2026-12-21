import { useEffect, useRef, useState } from 'react'
import { Link } from 'react-router-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Clock,
  CloudUpload,
  FileVideo,
  HardDrive,
  Loader2,
  Play,
  Square,
  Zap,
} from 'lucide-react'
import { Button, ConfirmDialog, cn, formatBytes, toast } from '@/design-system'
import { api } from '@/lib/api/client'
import { useUIStore } from '@/stores/uiStore'

export interface ActiveTransferQueueItem {
  key: string
  title?: string
  src?: string
  dest?: string
  mode?: string
  state?: 'hashing' | 'rapid_checking' | 'waiting_rapid' | 'queued' | 'uploading' | 'moving' | 'copying' | 'completing' | 'running' | string
  stage_label?: string
  is_rapid?: boolean
  uploaded_bytes?: number
  total_bytes?: number
  progress?: number
  speed_bps?: number
  eta_seconds?: number
  part_num?: number
  total_parts?: number
  retry_count?: number
  max_retries?: number
  next_retry_at?: string
  upload_at?: string
  local_strm_ready?: boolean
  strategy?: string
  can_force_upload?: boolean
  can_cancel?: boolean
  started_at?: string
  type?: string
  image?: string
  seasons?: string
  episodes?: string
  category?: string
  quality?: string
  src_storage?: string
  dest_storage?: string
}

export function formatDurationShort(sec?: number): string {
  if (!sec || sec <= 0 || !Number.isFinite(sec)) return ''
  if (sec < 60) return `${Math.ceil(sec)}s`
  const m = Math.floor(sec / 60)
  const s = Math.floor(sec % 60)
  if (m < 60) return s > 0 ? `${m}m ${s}s` : `${m}m`
  const h = Math.floor(m / 60)
  const rm = m % 60
  return rm > 0 ? `${h}h ${rm}m` : `${h}h`
}

export function formatSpeed(bps?: number): string {
  if (!bps || bps <= 0 || !Number.isFinite(bps)) return ''
  return `${formatBytes(bps, 1)}/s`
}

export function getStageBadgeMeta(item: ActiveTransferQueueItem): { label: string; className: string } {
  const is139 = (item.dest_storage || '').trim().toLowerCase() === 'u139'
  switch (item.state) {
    case 'hashing':
      return {
        label: item.stage_label || (is139 ? '计算 SHA256' : '计算 SHA1'),
        className: 'bg-[var(--tile-bg)] text-[var(--fg-secondary)]',
      }
    case 'rapid_checking':
      return {
        label: item.stage_label || (is139 ? '校验移动云盘秒传' : '校验 115 秒传'),
        className: 'bg-[var(--status-info-soft)] text-[var(--status-info)]',
      }
    case 'waiting_rapid':
      return {
        label: item.stage_label || '等待秒传',
        className: 'bg-[var(--status-warn-soft)] text-[var(--status-warn)]',
      }
    case 'queued':
      return {
        label: item.stage_label || '排队上传',
        className: 'bg-[var(--tile-bg)] text-[var(--fg-secondary)]',
      }
    case 'uploading':
      return {
        label: item.stage_label || (is139 ? '移动云盘上传中' : '115 上传中'),
        className: 'bg-[var(--accent-soft)] text-[var(--accent-text)]',
      }
    case 'moving':
      return {
        label: item.stage_label || '正在移动文件',
        className: 'bg-[var(--accent-soft)] text-[var(--accent-text)]',
      }
    case 'copying':
      return {
        label: item.stage_label || '正在复制文件',
        className: 'bg-[var(--status-info-soft)] text-[var(--status-info)]',
      }
    case 'completing':
      return {
        label: item.stage_label || (item.is_rapid ? (is139 ? '移动云盘秒传命中' : '115 秒传命中') : '合并与 STRM'),
        className: 'bg-[var(--status-ok-soft)] text-[var(--status-ok)]',
      }
    default:
      return {
        label: item.stage_label || '整理中',
        className: 'bg-[var(--tile-bg)] text-[var(--fg-secondary)]',
      }
  }
}

export interface UseTransferQueueOptions {
  /** 队列为空时的保活轮询间隔（ms），传 `false` 表示空队列不自动轮询（由业务写操作/进入历史页触发刷新） */
  idlePollInterval?: number | false
}

/** 共享实时整理/上传队列轮询 Hook：有任务时 1.5s 高频刷新，空队列按需低频保活或静默，任一活跃任务消失时自动刷新整理历史 */
export function useTransferQueue(enabled = true, options?: UseTransferQueueOptions) {
  const queryClient = useQueryClient()
  const prevKeysRef = useRef<Set<string>>(new Set())
  const idlePollInterval = options?.idlePollInterval === undefined ? 5000 : options.idlePollInterval

  const q = useQuery({
    queryKey: ['transfer', 'queue'],
    queryFn: async () => {
      const res = await api.get<ActiveTransferQueueItem[] | { data?: ActiveTransferQueueItem[] }>('transfer/queue')
      if (Array.isArray(res)) return res
      return Array.isArray(res?.data) ? res.data : []
    },
    enabled,
    refetchIntervalInBackground: false,
    refetchInterval: query => {
      const list = query.state.data
      if (Array.isArray(list) && list.length > 0) return 1500
      return idlePollInterval
    },
  })

  useEffect(() => {
    if (!q.data) return
    const nextKeys = new Set(q.data.map(item => item.key))
    let hasDisappeared = false
    for (const prevKey of prevKeysRef.current) {
      if (!nextKeys.has(prevKey)) {
        hasDisappeared = true
        break
      }
    }
    if (hasDisappeared) {
      void queryClient.invalidateQueries({ queryKey: ['history', 'transfer'] })
    }
    prevKeysRef.current = nextKeys
  }, [q.data, queryClient])

  return q
}

/** 共享活跃整理队列单项操作 Hook（供表格内嵌活跃行与队列弹窗复用） */
export function useTransferQueueActions() {
  const queryClient = useQueryClient()
  const [busyKey, setBusyKey] = useState<string | null>(null)

  const forceUploadMut = useMutation({
    mutationFn: (key: string) =>
      api.post<{ success?: boolean; message?: string }>('transfer/queue/force-upload', { key }),
    onMutate: key => setBusyKey(key),
    onSuccess: res => {
      if (res?.success === false) {
        toast.error(res.message || '触发立即上传失败')
      } else {
        toast.info(res?.message || '已触发立即上传至云盘')
        void queryClient.invalidateQueries({ queryKey: ['transfer', 'queue'] })
      }
    },
    onError: err => toast.error(err instanceof Error ? err.message : '触发立即上传失败'),
    onSettled: () => setBusyKey(null),
  })

  const cancelMut = useMutation({
    mutationFn: (key: string) =>
      api.post<{ success?: boolean; message?: string }>('transfer/queue/cancel', { key }),
    onMutate: key => setBusyKey(key),
    onSuccess: res => {
      if (res?.success === false) {
        toast.error(res.message || '取消任务失败')
      } else {
        toast.warning(res?.message || '已取消上传任务')
        void queryClient.invalidateQueries({ queryKey: ['transfer', 'queue'] })
      }
    },
    onError: err => toast.error(err instanceof Error ? err.message : '取消任务失败'),
    onSettled: () => setBusyKey(null),
  })

  return { busyKey, forceUploadMut, cancelMut }
}

export function TransferQueueList({
  items,
  compact = false,
  onRequestCancel,
}: {
  items: ActiveTransferQueueItem[]
  compact?: boolean
  onRequestCancel?: (item: ActiveTransferQueueItem) => void
}) {
  const privacyMode = useUIStore(s => s.privacyMode)
  const { busyKey, forceUploadMut, cancelMut } = useTransferQueueActions()
  const [internalCancelTarget, setInternalCancelTarget] = useState<ActiveTransferQueueItem | null>(null)
  const safeTitle = (val?: string | null) => (privacyMode || !val ? undefined : val)

  const requestCancel = (item: ActiveTransferQueueItem) => {
    if (onRequestCancel) {
      onRequestCancel(item)
    } else {
      setInternalCancelTarget(item)
    }
  }

  return (
    <>
      <div className={cn('divide-y divide-[var(--border-hairline)]', compact ? 'text-xs' : 'text-[13px]')}>
        {items.map(item => {
          const badge = getStageBadgeMeta(item)
          const pct = Math.max(0, Math.min(100, Number(item.progress) || 0))
          const isCloudUploading = item.state === 'uploading' || item.state === 'completing'
          const isLocalTransfer = item.state === 'moving' || item.state === 'copying'
          const isTransferring = isCloudUploading || isLocalTransfer
          const isWaiting = item.state === 'waiting_rapid'
          const isChecking = item.state === 'hashing' || item.state === 'rapid_checking'
          const hasByteProgress = isCloudUploading || (isLocalTransfer && (pct > 0 || (item.uploaded_bytes || 0) > 0))
          const isIndeterminate = isChecking || ((isLocalTransfer || item.state === 'running') && !hasByteProgress)
          const speedText = formatSpeed(item.speed_bps)
          const etaText = formatDurationShort(item.eta_seconds)
          const hasBytes = (item.total_bytes || 0) > 0
          const isBusy = busyKey === item.key

          return (
            <div key={item.key} className={cn(compact ? 'px-3 py-2.5 space-y-2' : 'px-4 py-3 space-y-2')}>
              {/* 第一行：标题 + 阶段徽标 + 快捷操作 */}
              <div className="flex items-center justify-between gap-2 min-w-0">
                <div className="flex items-center gap-2 min-w-0 flex-1">
                  <span
                    className={cn(
                      'h-6 w-6 rounded-md inline-flex items-center justify-center shrink-0',
                      isTransferring
                        ? 'bg-[var(--accent-soft)] text-[var(--accent-text)]'
                        : isWaiting
                          ? 'bg-[var(--status-warn-soft)] text-[var(--status-warn)]'
                          : 'bg-[var(--tile-bg)] text-[var(--fg-secondary)]',
                    )}
                  >
                    {isCloudUploading ? (
                      <CloudUpload className="h-3.5 w-3.5" />
                    ) : isLocalTransfer ? (
                      <HardDrive className="h-3.5 w-3.5" />
                    ) : isWaiting ? (
                      <Clock className="h-3.5 w-3.5" />
                    ) : isChecking ? (
                      <Loader2 className="h-3.5 w-3.5 animate-spin motion-reduce:animate-none" />
                    ) : (
                      <FileVideo className="h-3.5 w-3.5" />
                    )}
                  </span>
                  <div className="min-w-0 flex-1">
                    <div className="flex items-center gap-1.5 min-w-0">
                      <span
                        className="font-medium text-[var(--fg-primary)] truncate mp-privacy"
                        title={safeTitle(item.dest || item.title)}
                      >
                        {item.title || item.dest || item.src}
                      </span>
                      <span
                        className={cn(
                          'px-1.5 py-[1px] rounded-md mp-text-ui font-medium shrink-0 whitespace-nowrap',
                          badge.className,
                        )}
                      >
                        {badge.label}
                      </span>
                      {item.local_strm_ready && (
                        <span
                          title="等待上传期间已生成本地临时 STRM，媒体服可直接播放"
                          className="hidden sm:inline-flex items-center gap-1 px-1.5 py-[1px] rounded-md mp-text-ui bg-[var(--status-ok-soft)] text-[var(--status-ok)] shrink-0"
                        >
                          <HardDrive className="h-2.5 w-2.5" />
                          本地临时 STRM 可播
                        </span>
                      )}
                    </div>
                  </div>
                </div>

                <div className="flex items-center gap-1.5 shrink-0">
                  {hasByteProgress && (
                    <span className="text-xs font-semibold tabular-nums text-[var(--fg-primary)]">
                      {pct.toFixed(1)}%
                    </span>
                  )}
                  {item.can_force_upload && (
                    <Button
                      type="button"
                      size="xs"
                      variant="secondary"
                      disabled={isBusy}
                      onClick={() => forceUploadMut.mutate(item.key)}
                      title="跳过剩余延迟等待，立即上传至云盘"
                    >
                      <Play className="h-3 w-3" />
                      立即上传
                    </Button>
                  )}
                  {item.can_cancel && (
                    <Button
                      type="button"
                      size="xs"
                      variant="ghost"
                      disabled={isBusy}
                      onClick={() => requestCancel(item)}
                      aria-label={`取消 ${item.title || item.key}`}
                      title="取消任务（已传分片保留续传）"
                      className="text-[var(--fg-muted)] hover:text-[var(--status-err)]"
                    >
                      <Square className="h-3 w-3" />
                      取消
                    </Button>
                  )}
                </div>
              </div>

              {/* 第二行：实时进度条 */}
              <div
                role="progressbar"
                aria-valuenow={Math.round(pct)}
                aria-valuemin={0}
                aria-valuemax={100}
                aria-label={`${item.title || '整理任务'} 进度`}
                className="h-1.5 w-full rounded-full bg-[var(--surface-recessed)] overflow-hidden"
              >
                {isIndeterminate ? (
                  <div className="h-full w-1/3 rounded-full bg-[var(--status-info)]/75 animate-pulse motion-reduce:animate-none" />
                ) : isWaiting ? (
                  <div className="h-full w-full rounded-full bg-[var(--status-warn)]/30" />
                ) : (
                  <div
                    className={cn(
                      'h-full rounded-full transition-[width] duration-300 ease-out',
                      item.state === 'completing'
                        ? 'bg-[var(--status-ok)]'
                        : 'bg-[var(--accent-primary)]',
                    )}
                    style={{ width: `${Math.max(pct, hasByteProgress ? 2 : 0)}%` }}
                  />
                )}
              </div>

              {/* 第三行：速率、字节、分片或等待秒传倒计时详情 */}
              <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1 mp-text-ui text-[var(--fg-muted)] tabular-nums">
                <div className="flex flex-wrap items-center gap-x-2.5 gap-y-0.5 min-w-0">
                  {hasBytes && (
                    <span>
                      {hasByteProgress && (item.uploaded_bytes || 0) > 0
                        ? `${formatBytes(item.uploaded_bytes || 0, 1)} / ${formatBytes(item.total_bytes || 0, 1)}`
                        : formatBytes(item.total_bytes || 0, 1)}
                    </span>
                  )}
                  {speedText && <span className="text-[var(--fg-primary)] font-medium">{speedText}</span>}
                  {etaText && <span>剩余 {etaText}</span>}
                  {(item.total_parts || 0) > 1 && isCloudUploading && (
                    <span>
                      分片 {item.part_num || 0}/{item.total_parts}
                    </span>
                  )}
                  {isWaiting && item.next_retry_at && <span>下次秒传校验 {item.next_retry_at}</span>}
                  {isWaiting && item.upload_at && <span>超时转上传 {item.upload_at}</span>}
                </div>
                {item.dest && (
                  <span className="truncate max-w-[260px] mp-text-ui mp-privacy" title={safeTitle(item.dest)}>
                    {item.dest}
                  </span>
                )}
              </div>
            </div>
          )
        })}
      </div>

      {!onRequestCancel && (
        <ConfirmDialog
          open={Boolean(internalCancelTarget)}
          onOpenChange={open => {
            if (!open && !cancelMut.isPending) setInternalCancelTarget(null)
          }}
          title="取消云盘上传任务？"
          description={
            internalCancelTarget ? (
              <span>
                将中止「<span className="mp-privacy font-medium text-[var(--fg-primary)]">{internalCancelTarget.title || internalCancelTarget.dest || internalCancelTarget.key}</span>」的上传任务，已上传分片会保留以便后续续传。
              </span>
            ) : undefined
          }
          confirmText="取消上传"
          tone="danger"
          loading={cancelMut.isPending}
          onConfirm={() => {
            if (!internalCancelTarget) return
            cancelMut.mutate(internalCancelTarget.key, {
              onSettled: () => setInternalCancelTarget(null),
            })
          }}
        />
      )}
    </>
  )
}

/** 顶栏全局轻量上传进度胶囊：仅在有活跃上传或延迟秒传任务时自动显现 */
export function TransferQueueNavbarIndicator({
  items: externalItems,
}: {
  items?: ActiveTransferQueueItem[]
} = {}) {
  const selfQueueQ = useTransferQueue(externalItems === undefined, { idlePollInterval: false })
  const items = externalItems ?? selfQueueQ.data ?? []
  const { cancelMut } = useTransferQueueActions()
  const [open, setOpen] = useState(false)
  const [cancelTarget, setCancelTarget] = useState<ActiveTransferQueueItem | null>(null)
  const boxRef = useRef<HTMLDivElement>(null)

  useEffect(() => {
    if (!open) return
    const onDown = (e: MouseEvent) => {
      if (cancelTarget) return
      if (boxRef.current && !boxRef.current.contains(e.target as Node)) {
        setOpen(false)
      }
    }
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !cancelTarget) {
        setOpen(false)
      }
    }
    document.addEventListener('mousedown', onDown)
    document.addEventListener('keydown', onKeyDown)
    return () => {
      document.removeEventListener('mousedown', onDown)
      document.removeEventListener('keydown', onKeyDown)
    }
  }, [open, cancelTarget])

  if (items.length === 0 && !cancelTarget) return null

  const activeTransferItem = items.find(
    it =>
      it.state === 'uploading' ||
      it.state === 'completing' ||
      it.state === 'moving' ||
      it.state === 'copying',
  )
  const isLocalActive = activeTransferItem?.state === 'moving' || activeTransferItem?.state === 'copying'
  const waitingCount = items.filter(it => it.state === 'waiting_rapid').length
  const totalSpeed = items.reduce((acc, it) => acc + (it.speed_bps || 0), 0)

  return (
    <div ref={boxRef} className="relative">
      {items.length > 0 && (
        <button
          type="button"
          onClick={() => setOpen(v => !v)}
          data-testid="navbar-transfer-progress"
          title="查看整理与上传队列进度"
          aria-label="查看整理与上传队列进度"
          aria-expanded={open}
          aria-haspopup="dialog"
          className={cn(
            'h-[32px] px-2.5 rounded-[8px] inline-flex items-center gap-1.5 text-xs tabular-nums transition-colors cursor-pointer border focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)]',
            activeTransferItem
              ? 'bg-[var(--accent-soft)] border-[var(--accent-primary)]/35 text-[var(--accent-text)] font-medium'
              : 'bg-[var(--status-warn-soft)] border-[var(--status-warn)]/30 text-[var(--status-warn)] font-medium',
          )}
        >
          {activeTransferItem ? (
            <>
              {isLocalActive ? (
                <HardDrive className="h-3.5 w-3.5 shrink-0" />
              ) : (
                <CloudUpload className="h-3.5 w-3.5 shrink-0" />
              )}
              <span>
                {(activeTransferItem.progress || 0) > 0
                  ? `${Math.round(activeTransferItem.progress || 0)}%`
                  : activeTransferItem.stage_label || '整理中'}
              </span>
              {totalSpeed > 0 && <span className="hidden md:inline mp-text-ui">{formatSpeed(totalSpeed)}</span>}
            </>
          ) : (
            <>
              <Zap className="h-3.5 w-3.5 shrink-0" />
              <span className="font-sans tabular-nums">
                {waitingCount > 0 ? `等待秒传 (${waitingCount})` : `整理中 (${items.length})`}
              </span>
            </>
          )}
        </button>
      )}

      {open && items.length > 0 && (
        <div
          role="dialog"
          aria-label="云盘上传与整理队列"
          className="absolute right-0 top-[calc(100%+6px)] z-[var(--z-dropdown)] w-[min(420px,calc(100vw-24px))] rounded-xl bg-[var(--bg-elevated)] border border-[var(--border-subtle)] [box-shadow:var(--menu-shadow)] overflow-hidden"
        >
          <div className="px-3.5 py-2.5 border-b border-[var(--border-hairline)] flex items-center justify-between gap-2">
            <div className="flex items-center gap-1.5 text-xs font-semibold text-[var(--fg-primary)] tabular-nums">
              <CloudUpload className="h-3.5 w-3.5 text-[var(--accent-text)]" />
              <span>云盘上传与整理队列（{items.length}）</span>
            </div>
            <Link
              to="/history"
              onClick={() => setOpen(false)}
              className="mp-text-ui text-[var(--accent-text)] hover:underline"
            >
              前往整理记录
            </Link>
          </div>
          <div className="max-h-[340px] overflow-y-auto">
            <TransferQueueList items={items} compact onRequestCancel={setCancelTarget} />
          </div>
        </div>
      )}

      <ConfirmDialog
        open={Boolean(cancelTarget)}
        onOpenChange={nextOpen => {
          if (!nextOpen && !cancelMut.isPending) setCancelTarget(null)
        }}
        title="取消云盘上传任务？"
        description={
          cancelTarget ? (
            <span>
              将中止「<span className="mp-privacy font-medium text-[var(--fg-primary)]">{cancelTarget.title || cancelTarget.dest || cancelTarget.key}</span>」的上传任务，已上传分片会保留以便后续续传。
            </span>
          ) : undefined
        }
        confirmText="取消上传"
        tone="danger"
        loading={cancelMut.isPending}
        onConfirm={() => {
          if (!cancelTarget) return
          cancelMut.mutate(cancelTarget.key, {
            onSettled: () => setCancelTarget(null),
          })
        }}
      />
    </div>
  )
}
