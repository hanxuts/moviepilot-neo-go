import React, { useCallback, useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from 'react'
import {
  ArrowDown,
  ArrowUp,
  ArrowUpDown,
  Check,
  ChevronDown,
  Film,
  Filter,
  Gift,
  Monitor,
  Server,
  SlidersHorizontal,
  Sparkles,
  Subtitles,
  Tv,
  Users,
  X,
} from 'lucide-react'
import {
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  Popover,
  PopoverContent,
  PopoverTrigger,
  cn,
} from '@/design-system'
import {
  TORRENT_FILTER_DIMENSIONS,
  TORRENT_FILTER_TITLES,
  TORRENT_SORT_TITLES,
  type TorrentFilterDimension,
  type TorrentFilterForm,
  type TorrentSortField,
  type TorrentSortOrder,
} from './torrentFilter'

export interface TorrentFilterBarProps {
  totalCount: number
  filterForm: TorrentFilterForm
  filterOptions: TorrentFilterForm
  sortField: TorrentSortField
  sortOrder: TorrentSortOrder
  onSortFieldChange: (field: TorrentSortField) => void
  onSortOrderChange: (order: TorrentSortOrder) => void
  onToggleFilterValue: (dim: TorrentFilterDimension, value: string) => void
  onSelectAllDimension: (dim: TorrentFilterDimension) => void
  onClearDimension: (dim: TorrentFilterDimension) => void
  onClearAllFilters: () => void
}

const DIMENSION_ICONS: Record<TorrentFilterDimension, React.ComponentType<{ className?: string }>> = {
  site: Server,
  season: Tv,
  freeState: Gift,
  videoCode: Film,
  edition: Sparkles,
  resolution: Monitor,
  releaseGroup: Users,
  subtitle: Subtitles,
}

const SORT_FIELDS: TorrentSortField[] = ['default', 'site', 'size', 'seeder', 'publishTime']
const FILTER_ITEM_GAP = 6 // 对应 gap-1.5
const FILTER_ROW_GAP = 8 // 对应 gap-2

export interface InlineDimensionLayoutInput {
  containerWidth: number
  fixedLeftWidth: number
  dimensionWidths: number[]
  dimensionActiveCounts: number[]
  morePlainWidth: number
  moreWithCountWidth: number
  itemGap?: number
  rowGap?: number
}

/**
 * 根据第一行容器可用宽度与各控件实测宽度，计算可直接平铺在第一行的常规筛选维度数量。
 * - 若所有维度均可在不展示「更多筛选」按钮时排入单行，则全部平铺（返回 dimensionWidths.length）；
 * - 若空间不足，则预留「更多筛选（含折叠项已激活计数）」宽度，返回最多可安全平铺的维度数量。
 */
export function computeInlineDimensionCount({
  containerWidth,
  fixedLeftWidth,
  dimensionWidths,
  dimensionActiveCounts,
  morePlainWidth,
  moreWithCountWidth,
  itemGap = FILTER_ITEM_GAP,
  rowGap = FILTER_ROW_GAP,
}: InlineDimensionLayoutInput): number {
  const count = dimensionWidths.length
  if (count === 0) return 0
  if (containerWidth <= 0) return count

  // 1. 优先尝试全量平铺（不渲染空壳「更多筛选」按钮）
  let allDimsWidth = fixedLeftWidth
  for (let i = 0; i < count; i++) {
    allDimsWidth += itemGap + dimensionWidths[i]
  }
  if (allDimsWidth <= containerWidth) {
    return count
  }

  // 2. 容器宽度不足时，从多到少寻找可安全平铺的最大维度数，并为右侧「更多筛选」预留空间
  for (let k = count - 1; k >= 0; k--) {
    let overflowActive = 0
    for (let j = k; j < count; j++) {
      overflowActive += dimensionActiveCounts[j] || 0
    }
    const moreWidth = overflowActive > 0 ? moreWithCountWidth : morePlainWidth

    let leftWidth = fixedLeftWidth
    for (let i = 0; i < k; i++) {
      leftWidth += itemGap + dimensionWidths[i]
    }
    if (leftWidth + rowGap + moreWidth <= containerWidth) {
      return k
    }
  }

  return 0
}

function estimateTextWidth(text: string): number {
  let width = 0
  for (const ch of text) {
    if (ch === ' ') width += 4
    else if (ch.charCodeAt(0) > 127) width += 12
    else width += 7
  }
  return width
}

function estimateDimensionButtonWidth(label: string, selectedCount: number): number {
  // px-2.5 (20) + icon (14) + gap (6) + 文案宽 + 可选计数徽标
  const badgeWidth = selectedCount > 0 ? 6 + Math.max(17, String(selectedCount).length * 7 + 8) : 0
  return 40 + estimateTextWidth(label) + badgeWidth
}

function estimateFixedLeftWidth(sortLabel: string, hasQuickFree: boolean): number {
  // 排序按钮：px-2.5 (20) + icon (14) + gap (6) + 文案宽 + gap (6) + 方向箭头 (12)
  const sortWidth = 58 + estimateTextWidth(sortLabel)
  if (!hasQuickFree) return sortWidth
  // 仅 Free 按钮：px-2.5 (20) + border (2) + 文案宽 (44)
  return sortWidth + FILTER_ITEM_GAP + 66
}

function estimateMoreButtonWidth(count: number): number {
  const label = count > 0 ? `更多筛选 (${count})` : '更多筛选'
  // px-2.5 (20) + icon (14) + gap (6) + 文案宽 + gap (6) + 下拉箭头 (12)
  return 58 + estimateTextWidth(label)
}

/**
 * 资源结果自适应筛选条：
 * - 宽屏 / 容器宽度充足时，在第一行直接平铺展示排序、仅 Free 与全部可用常规筛选维度；
 * - 仅在窄屏或可用宽度不足以容纳全部按钮时，将超出维度优雅折叠进「更多筛选(已激活数)」展开行；
 * - 有激活筛选时底部展示紧凑已选条件汇总条 + 「清除筛选」。
 */
export function TorrentFilterBar({
  totalCount,
  filterForm,
  filterOptions,
  sortField,
  sortOrder,
  onSortFieldChange,
  onSortOrderChange,
  onToggleFilterValue,
  onSelectAllDimension,
  onClearDimension,
  onClearAllFilters,
}: TorrentFilterBarProps) {
  const [moreOpen, setMoreOpen] = useState(false)
  const [allFiltersOpen, setAllFiltersOpen] = useState(false)
  const morePanelId = useId()

  const visibleDimensions = useMemo(
    () => TORRENT_FILTER_DIMENSIONS.filter(dim => (filterOptions[dim]?.length || 0) > 0 || (filterForm[dim]?.length || 0) > 0),
    [filterOptions, filterForm],
  )

  const [inlineCount, setInlineCount] = useState<number>(visibleDimensions.length)
  const rowRef = useRef<HTMLDivElement | null>(null)
  const fixedLeftRef = useRef<HTMLDivElement | null>(null)
  const dimMeasureRefs = useRef<Partial<Record<TorrentFilterDimension, HTMLSpanElement | null>>>({})
  const morePlainMeasureRef = useRef<HTMLSpanElement | null>(null)
  const moreWithCountMeasureRef = useRef<HTMLSpanElement | null>(null)

  const freeOptions = useMemo(
    () => (filterOptions.freeState || []).filter(v => /free/i.test(v)),
    [filterOptions.freeState],
  )
  const freeQuickActive =
    freeOptions.length > 0 && freeOptions.every(v => (filterForm.freeState || []).includes(v))

  const totalActiveCount = useMemo(
    () => visibleDimensions.reduce((sum, dim) => sum + (filterForm[dim]?.length || 0), 0),
    [visibleDimensions, filterForm],
  )

  const recalculateLayout = useCallback(
    (observedWidth?: number) => {
      const rowEl = rowRef.current
      if (!rowEl) return

      const rectWidth = rowEl.getBoundingClientRect().width
      const rawContainerWidth =
        typeof observedWidth === 'number' && observedWidth > 0
          ? observedWidth
          : rowEl.clientWidth > 0
            ? rowEl.clientWidth
            : rectWidth
      const containerWidth = Math.floor(rawContainerWidth)

      if (containerWidth <= 0) {
        setInlineCount(visibleDimensions.length)
        return
      }

      const measuredFixedWidth = fixedLeftRef.current
        ? Math.ceil(fixedLeftRef.current.getBoundingClientRect().width)
        : 0
      const fixedLeftWidth =
        measuredFixedWidth > 0
          ? measuredFixedWidth
          : estimateFixedLeftWidth(TORRENT_SORT_TITLES[sortField], freeOptions.length > 0)

      const dimensionWidths = visibleDimensions.map(dim => {
        const el = dimMeasureRefs.current[dim]
        const measured = el ? Math.ceil(el.getBoundingClientRect().width) : 0
        const selectedCount = filterForm[dim]?.length || 0
        return measured > 0 ? measured : estimateDimensionButtonWidth(TORRENT_FILTER_TITLES[dim], selectedCount)
      })

      const dimensionActiveCounts = visibleDimensions.map(dim => filterForm[dim]?.length || 0)

      const measuredMorePlain = morePlainMeasureRef.current
        ? Math.ceil(morePlainMeasureRef.current.getBoundingClientRect().width)
        : 0
      const morePlainWidth = measuredMorePlain > 0 ? measuredMorePlain : estimateMoreButtonWidth(0)

      const measuredMoreWithCount = moreWithCountMeasureRef.current
        ? Math.ceil(moreWithCountMeasureRef.current.getBoundingClientRect().width)
        : 0
      const moreWithCountWidth =
        measuredMoreWithCount > 0 ? measuredMoreWithCount : estimateMoreButtonWidth(Math.max(totalActiveCount, 1))

      const nextCount = computeInlineDimensionCount({
        containerWidth,
        fixedLeftWidth,
        dimensionWidths,
        dimensionActiveCounts,
        morePlainWidth,
        moreWithCountWidth,
      })
      setInlineCount(nextCount)
    },
    [visibleDimensions, filterForm, sortField, freeOptions.length, totalActiveCount],
  )

  useLayoutEffect(() => {
    recalculateLayout()
  }, [recalculateLayout])

  useEffect(() => {
    const rowEl = rowRef.current
    if (!rowEl) return

    if (typeof ResizeObserver !== 'undefined') {
      const observer = new ResizeObserver(entries => {
        const entry = entries[0]
        const width = entry?.contentRect?.width
        recalculateLayout(typeof width === 'number' && width > 0 ? width : undefined)
      })
      observer.observe(rowEl)
      return () => observer.disconnect()
    }

    const handleResize = () => recalculateLayout()
    window.addEventListener('resize', handleResize)
    return () => window.removeEventListener('resize', handleResize)
  }, [recalculateLayout])

  const clampedInlineCount = Math.min(inlineCount, visibleDimensions.length)
  const inlineDimensions = useMemo(
    () => visibleDimensions.slice(0, clampedInlineCount),
    [visibleDimensions, clampedInlineCount],
  )
  const overflowDimensions = useMemo(
    () => visibleDimensions.slice(clampedInlineCount),
    [visibleDimensions, clampedInlineCount],
  )

  const overflowActiveCount = useMemo(
    () => overflowDimensions.reduce((sum, dim) => sum + (filterForm[dim]?.length || 0), 0),
    [overflowDimensions, filterForm],
  )

  const hasOverflow = overflowDimensions.length > 0
  const isMoreOpen = moreOpen && hasOverflow

  // 容器变宽且全部筛选维度已平铺时重置展开态，避免后续缩窄时意外自动展开
  useEffect(() => {
    if (!hasOverflow && moreOpen) {
      setMoreOpen(false)
    }
  }, [hasOverflow, moreOpen])

  const selectedTags = useMemo(() => {
    const out: Array<{ dim: TorrentFilterDimension; label: string; value: string }> = []
    for (const dim of TORRENT_FILTER_DIMENSIONS) {
      for (const value of filterForm[dim] || []) {
        out.push({ dim, label: TORRENT_FILTER_TITLES[dim], value })
      }
    }
    return out
  }, [filterForm])

  const toggleQuickFree = () => {
    if (freeOptions.length === 0) return
    if (freeQuickActive) {
      for (const opt of freeOptions) {
        if ((filterForm.freeState || []).includes(opt)) onToggleFilterValue('freeState', opt)
      }
    } else {
      for (const opt of freeOptions) {
        if (!(filterForm.freeState || []).includes(opt)) onToggleFilterValue('freeState', opt)
      }
    }
  }

  const renderDimensionPopover = (dim: TorrentFilterDimension) => {
    const Icon = DIMENSION_ICONS[dim]
    const options = filterOptions[dim] || []
    const selected = filterForm[dim] || []
    const hasSelection = selected.length > 0

    return (
      <Popover key={dim}>
        <PopoverTrigger asChild>
          <button
            type="button"
            className={cn(
              'mp-tile mp-touch-target h-[28px] px-2.5 rounded-[7px] inline-flex items-center gap-1.5 text-xs whitespace-nowrap shrink-0 cursor-pointer',
              hasSelection
                ? 'is-selected text-[var(--accent-text)] font-medium'
                : 'text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
            )}
          >
            <Icon className="h-3.5 w-3.5 shrink-0" />
            <span>{TORRENT_FILTER_TITLES[dim]}</span>
            {hasSelection && (
              <span className="h-[17px] min-w-[17px] px-1 rounded-[5px] bg-[var(--accent-primary)] text-[var(--accent-fg)] mp-text-ui font-semibold inline-flex items-center justify-center tabular-nums">
                {selected.length}
              </span>
            )}
          </button>
        </PopoverTrigger>
        <PopoverContent align="start" className="w-[min(320px,88vw)] p-3 space-y-2">
          <div className="flex items-center justify-between gap-2 pb-1.5 border-b border-[var(--border-subtle)]">
            <span className="text-xs font-semibold text-[var(--fg-primary)] inline-flex items-center gap-1.5">
              <Icon className="h-3.5 w-3.5 text-[var(--accent-text)]" />
              {TORRENT_FILTER_TITLES[dim]}
              <span className="mp-text-ui font-normal text-[var(--fg-muted)] tabular-nums">
                ({options.length})
              </span>
            </span>
            <div className="flex items-center gap-1">
              <Button size="xs" variant="ghost" onClick={() => onSelectAllDimension(dim)}>
                全选
              </Button>
              <Button
                size="xs"
                variant="ghost"
                disabled={!hasSelection}
                onClick={() => onClearDimension(dim)}
              >
                清除
              </Button>
            </div>
          </div>
          <div className="flex flex-wrap gap-1.5 max-h-56 overflow-y-auto">
            {options.map(opt => {
              const active = selected.includes(opt)
              return (
                <button
                  key={opt}
                  type="button"
                  onClick={() => onToggleFilterValue(dim, opt)}
                  className={cn(
                    'mp-tile mp-touch-target h-7 px-2.5 rounded-[6px] text-xs inline-flex items-center gap-1 cursor-pointer tabular-nums',
                    active && 'is-selected text-[var(--accent-text)] font-medium',
                  )}
                >
                  <Check
                    className={cn(
                      'h-3 w-3 shrink-0 transition-opacity',
                      active ? 'opacity-100' : 'opacity-25',
                    )}
                  />
                  <span className={cn(dim === 'site' && 'mp-privacy')}>{opt}</span>
                </button>
              )
            })}
          </div>
        </PopoverContent>
      </Popover>
    )
  }

  return (
    <div className="mp-well px-3 py-2 space-y-2">
      {/* 第一行：排序 + 仅 Free + 自适应平铺常规筛选维度；仅在空间不足时于右侧显示「更多筛选」 */}
      <div ref={rowRef} className="relative flex flex-wrap items-center justify-between gap-2 min-w-0">
        <div className="flex flex-wrap items-center gap-1.5 min-w-0">
          <div ref={fixedLeftRef} className="flex items-center gap-1.5 shrink-0">
            {/* 1. 排序 */}
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <button
                  type="button"
                  className="mp-tile mp-touch-target h-[28px] px-2.5 rounded-[7px] inline-flex items-center gap-1.5 text-xs font-medium text-[var(--fg-primary)] cursor-pointer whitespace-nowrap shrink-0"
                >
                  <ArrowUpDown className="h-3.5 w-3.5 text-[var(--fg-muted)] shrink-0" />
                  <span>{TORRENT_SORT_TITLES[sortField]}</span>
                  {sortOrder === 'asc' ? (
                    <ArrowUp className="h-3 w-3 text-[var(--accent-text)] shrink-0" />
                  ) : (
                    <ArrowDown className="h-3 w-3 text-[var(--accent-text)] shrink-0" />
                  )}
                </button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="start" className="min-w-[172px]">
                <div className="px-2.5 py-1 mp-text-ui font-medium text-[var(--fg-muted)]">排序方式</div>
                {SORT_FIELDS.map(field => {
                  const active = field === sortField
                  return (
                    <DropdownMenuItem
                      key={field}
                      onSelect={() => onSortFieldChange(field)}
                      className="justify-between"
                    >
                      <span>{TORRENT_SORT_TITLES[field]}</span>
                      {active && <Check className="h-3.5 w-3.5 text-[var(--accent-text)]" />}
                    </DropdownMenuItem>
                  )
                })}
                <DropdownMenuSeparator />
                <div className="px-2 py-1 grid grid-cols-2 gap-1">
                  <button
                    type="button"
                    onClick={() => onSortOrderChange('desc')}
                    className={cn(
                      'mp-tile mp-touch-target h-7 rounded-md text-xs inline-flex items-center justify-center gap-1 cursor-pointer',
                      sortOrder === 'desc' && 'is-selected text-[var(--accent-text)] font-medium',
                    )}
                  >
                    <ArrowDown className="h-3 w-3" />
                    降序
                  </button>
                  <button
                    type="button"
                    onClick={() => onSortOrderChange('asc')}
                    className={cn(
                      'mp-tile mp-touch-target h-7 rounded-md text-xs inline-flex items-center justify-center gap-1 cursor-pointer',
                      sortOrder === 'asc' && 'is-selected text-[var(--accent-text)] font-medium',
                    )}
                  >
                    <ArrowUp className="h-3 w-3" />
                    升序
                  </button>
                </div>
              </DropdownMenuContent>
            </DropdownMenu>

            {/* 2. 仅 Free 快筛 */}
            {freeOptions.length > 0 && (
              <button
                type="button"
                aria-pressed={freeQuickActive}
                onClick={toggleQuickFree}
                className={cn(
                  'mp-touch-target h-[28px] px-2.5 rounded-[7px] inline-flex items-center text-xs font-medium border transition-colors cursor-pointer whitespace-nowrap shrink-0',
                  freeQuickActive
                    ? 'bg-[var(--status-ok-soft)] text-[var(--status-ok)] border-[var(--status-ok)]/35'
                    : 'mp-tile border-transparent text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
                )}
              >
                仅 Free
              </button>
            )}
          </div>

          {/* 3. 自适应平铺的常规筛选维度 */}
          {inlineDimensions.map(dim => renderDimensionPopover(dim))}
        </div>

        {/* 4. 仅当存在被折叠的筛选维度时展示「更多筛选」开关 */}
        {hasOverflow && (
          <button
            type="button"
            aria-expanded={isMoreOpen}
            aria-controls={morePanelId}
            onClick={() => setMoreOpen(v => !v)}
            className={cn(
              'mp-tile mp-touch-target h-[28px] px-2.5 rounded-[7px] inline-flex items-center gap-1.5 text-xs whitespace-nowrap shrink-0 cursor-pointer transition-colors',
              isMoreOpen || overflowActiveCount > 0
                ? 'is-selected text-[var(--accent-text)] font-medium'
                : 'text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
            )}
          >
            <SlidersHorizontal className="h-3.5 w-3.5 shrink-0" />
            <span className="tabular-nums">
              {overflowActiveCount > 0 ? `更多筛选 (${overflowActiveCount})` : '更多筛选'}
            </span>
            <ChevronDown
              className={cn(
                'h-3 w-3 shrink-0 transition-transform duration-150 motion-reduce:transition-none',
                isMoreOpen && 'rotate-180',
              )}
            />
          </button>
        )}

        {/* 不可见测量镜像层（仅使用非交互 span，不参与可访问性树、焦点序或横向滚动） */}
        <div
          aria-hidden="true"
          className="pointer-events-none invisible absolute inset-x-0 top-0 h-0 overflow-hidden"
        >
          <div className="inline-flex items-center gap-1.5 whitespace-nowrap w-max">
            {visibleDimensions.map(dim => {
              const Icon = DIMENSION_ICONS[dim]
              const selectedCount = filterForm[dim]?.length || 0
              return (
                <span
                  key={dim}
                  ref={el => {
                    dimMeasureRefs.current[dim] = el
                  }}
                  className={cn(
                    'mp-tile h-[28px] px-2.5 rounded-[7px] inline-flex items-center gap-1.5 text-xs whitespace-nowrap shrink-0',
                    selectedCount > 0 && 'font-medium',
                  )}
                >
                  <Icon className="h-3.5 w-3.5 shrink-0" />
                  <span>{TORRENT_FILTER_TITLES[dim]}</span>
                  {selectedCount > 0 && (
                    <span className="h-[17px] min-w-[17px] px-1 rounded-[5px] mp-text-ui font-semibold inline-flex items-center justify-center tabular-nums">
                      {selectedCount}
                    </span>
                  )}
                </span>
              )
            })}
            <span
              ref={morePlainMeasureRef}
              className="mp-tile h-[28px] px-2.5 rounded-[7px] inline-flex items-center gap-1.5 text-xs font-medium whitespace-nowrap shrink-0"
            >
              <SlidersHorizontal className="h-3.5 w-3.5 shrink-0" />
              <span className="tabular-nums">更多筛选</span>
              <ChevronDown className="h-3 w-3 shrink-0" />
            </span>
            <span
              ref={moreWithCountMeasureRef}
              className="mp-tile h-[28px] px-2.5 rounded-[7px] inline-flex items-center gap-1.5 text-xs font-medium whitespace-nowrap shrink-0"
            >
              <SlidersHorizontal className="h-3.5 w-3.5 shrink-0" />
              <span className="tabular-nums">{`更多筛选 (${Math.max(totalActiveCount, 1)})`}</span>
              <ChevronDown className="h-3 w-3 shrink-0" />
            </span>
          </div>
        </div>
      </div>

      {/* 空间不足被折叠的筛选维度展开行 */}
      {isMoreOpen && (
        <div
          id={morePanelId}
          className="pt-2 border-t border-[var(--mp-hairline)] flex flex-wrap items-center justify-between gap-2"
        >
          <div className="flex flex-wrap items-center gap-1.5 min-w-0">
            {overflowDimensions.map(dim => renderDimensionPopover(dim))}
          </div>
          <Button
            type="button"
            variant="ghost"
            size="xs"
            onClick={() => setAllFiltersOpen(true)}
            className="mp-touch-target text-[var(--fg-secondary)] hover:text-[var(--fg-primary)] shrink-0"
          >
            <SlidersHorizontal className="h-3 w-3" />
            全部筛选
          </Button>
        </div>
      )}

      {/* 已选条件汇总行 */}
      {selectedTags.length > 0 && (
        <div className="pt-2 border-t border-[var(--mp-hairline)] flex flex-wrap items-center justify-between gap-2">
          <div className="flex flex-wrap items-center gap-1.5 min-w-0">
            <span className="inline-flex items-center gap-1 mp-text-ui text-[var(--fg-muted)] mr-0.5">
              <Filter className="h-3 w-3" />
              已选条件
            </span>
            {selectedTags.map(tag => (
              <button
                key={`${tag.dim}:${tag.value}`}
                type="button"
                onClick={() => onToggleFilterValue(tag.dim, tag.value)}
                className="mp-touch-target inline-flex items-center gap-1 h-[22px] px-2 rounded-[6px] bg-[var(--accent-soft)] text-[var(--accent-text)] mp-text-ui font-medium hover:opacity-85 transition-opacity cursor-pointer"
              >
                <span className="opacity-75">{tag.label}:</span>
                <span className={cn(tag.dim === 'site' && 'mp-privacy')}>{tag.value}</span>
                <X className="h-3 w-3 ml-0.5" />
              </button>
            ))}
          </div>
          <Button
            type="button"
            variant="ghost"
            size="xs"
            onClick={onClearAllFilters}
            className="mp-touch-target text-[var(--fg-secondary)] hover:text-[var(--fg-primary)] shrink-0"
          >
            清除筛选
          </Button>
        </div>
      )}

      {/* 统一「全部筛选」弹窗 */}
      <Dialog open={allFiltersOpen} onOpenChange={setAllFiltersOpen}>
        <DialogContent size="md">
          <DialogHeader>
            <DialogTitle>全部筛选条件</DialogTitle>
          </DialogHeader>
          <DialogBody className="space-y-4">
            {visibleDimensions.map(dim => {
              const Icon = DIMENSION_ICONS[dim]
              const options = filterOptions[dim] || []
              const selected = filterForm[dim] || []
              return (
                <div key={dim} className="space-y-2">
                  <div className="flex items-center justify-between">
                    <span className="text-xs font-semibold text-[var(--fg-primary)] inline-flex items-center gap-1.5">
                      <Icon className="h-3.5 w-3.5 text-[var(--accent-text)]" />
                      {TORRENT_FILTER_TITLES[dim]}
                    </span>
                    <div className="flex items-center gap-1">
                      <Button size="xs" variant="ghost" onClick={() => onSelectAllDimension(dim)}>
                        全选
                      </Button>
                      <Button
                        size="xs"
                        variant="ghost"
                        disabled={selected.length === 0}
                        onClick={() => onClearDimension(dim)}
                      >
                        清除
                      </Button>
                    </div>
                  </div>
                  <div className="flex flex-wrap gap-1.5">
                    {options.map(opt => {
                      const active = selected.includes(opt)
                      return (
                        <button
                          key={opt}
                          type="button"
                          onClick={() => onToggleFilterValue(dim, opt)}
                          className={cn(
                            'mp-tile mp-touch-target h-7 px-2.5 rounded-[6px] text-xs inline-flex items-center gap-1 cursor-pointer tabular-nums',
                            active && 'is-selected text-[var(--accent-text)] font-medium',
                          )}
                        >
                          <Check
                            className={cn(
                              'h-3 w-3 shrink-0 transition-opacity',
                              active ? 'opacity-100' : 'opacity-25',
                            )}
                          />
                          <span className={cn(dim === 'site' && 'mp-privacy')}>{opt}</span>
                        </button>
                      )
                    })}
                  </div>
                </div>
              )
            })}
          </DialogBody>
          <DialogFooter className="justify-between">
            <Button
              variant="secondary"
              size="sm"
              disabled={selectedTags.length === 0}
              onClick={onClearAllFilters}
            >
              清除全部筛选
            </Button>
            <Button variant="primary" size="sm" onClick={() => setAllFiltersOpen(false)}>
              完成 ({totalCount} 资源)
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </div>
  )
}
