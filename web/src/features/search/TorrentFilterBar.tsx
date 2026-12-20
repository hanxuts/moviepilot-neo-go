import React, { useMemo, useState } from 'react'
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

/**
 * 资源结果紧凑筛选条（首屏严格 ≤4 个核心控制点）：
 * - 默认首屏仅平铺：排序 + 仅 Free + 画质/分辨率 + 「更多筛选(已激活数)」折叠开关；
 * - 点击「更多筛选」再展开其余次要维度与「全部筛选」总览弹窗，消除 15+ 按钮森林；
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

  const visibleDimensions = useMemo(
    () => TORRENT_FILTER_DIMENSIONS.filter(dim => (filterOptions[dim]?.length || 0) > 0 || (filterForm[dim]?.length || 0) > 0),
    [filterOptions, filterForm],
  )

  // 首屏外露唯一核心画质维度：优先 resolution（分辨率），若当前结果无分辨率选项则回退至首个可用维度
  const primaryDimension = useMemo<TorrentFilterDimension | null>(() => {
    if (visibleDimensions.includes('resolution')) return 'resolution'
    return visibleDimensions[0] ?? null
  }, [visibleDimensions])

  const secondaryDimensions = useMemo(
    () => visibleDimensions.filter(dim => dim !== primaryDimension),
    [visibleDimensions, primaryDimension],
  )

  const secondaryActiveCount = useMemo(
    () => secondaryDimensions.reduce((sum, dim) => sum + (filterForm[dim]?.length || 0), 0),
    [secondaryDimensions, filterForm],
  )

  const selectedTags = useMemo(() => {
    const out: Array<{ dim: TorrentFilterDimension; label: string; value: string }> = []
    for (const dim of TORRENT_FILTER_DIMENSIONS) {
      for (const value of filterForm[dim] || []) {
        out.push({ dim, label: TORRENT_FILTER_TITLES[dim], value })
      }
    }
    return out
  }, [filterForm])

  const freeOptions = useMemo(
    () => (filterOptions.freeState || []).filter(v => /free/i.test(v)),
    [filterOptions.freeState],
  )
  const freeQuickActive =
    freeOptions.length > 0 && freeOptions.every(v => (filterForm.freeState || []).includes(v))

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
      {/* 首屏核心 4 控制点：排序 + 仅 Free + 画质/分辨率 + 更多筛选(已激活数) */}
      <div className="flex flex-wrap items-center justify-between gap-2 min-w-0">
        <div className="flex flex-wrap items-center gap-1.5 min-w-0">
          {/* 1. 排序 */}
          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <button
                type="button"
                className="mp-tile mp-touch-target h-[28px] px-2.5 rounded-[7px] inline-flex items-center gap-1.5 text-xs font-medium text-[var(--fg-primary)] cursor-pointer whitespace-nowrap"
              >
                <ArrowUpDown className="h-3.5 w-3.5 text-[var(--fg-muted)]" />
                <span>{TORRENT_SORT_TITLES[sortField]}</span>
                {sortOrder === 'asc' ? (
                  <ArrowUp className="h-3 w-3 text-[var(--accent-text)]" />
                ) : (
                  <ArrowDown className="h-3 w-3 text-[var(--accent-text)]" />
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
                'mp-touch-target h-[28px] px-2.5 rounded-[7px] text-xs font-medium border transition-colors cursor-pointer whitespace-nowrap',
                freeQuickActive
                  ? 'bg-[var(--status-ok-soft)] text-[var(--status-ok)] border-[var(--status-ok)]/35'
                  : 'mp-tile border-transparent text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
              )}
            >
              仅 Free
            </button>
          )}

          {/* 3. 核心画质/分辨率维度 */}
          {primaryDimension && renderDimensionPopover(primaryDimension)}
        </div>

        {/* 4. 更多筛选折叠开关 */}
        {secondaryDimensions.length > 0 && (
          <button
            type="button"
            aria-expanded={moreOpen}
            onClick={() => setMoreOpen(v => !v)}
            className={cn(
              'mp-tile mp-touch-target h-[28px] px-2.5 rounded-[7px] inline-flex items-center gap-1.5 text-xs whitespace-nowrap shrink-0 cursor-pointer transition-colors',
              moreOpen || secondaryActiveCount > 0
                ? 'is-selected text-[var(--accent-text)] font-medium'
                : 'text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
            )}
          >
            <SlidersHorizontal className="h-3.5 w-3.5 shrink-0" />
            <span className="tabular-nums">
              {secondaryActiveCount > 0 ? `更多筛选 (${secondaryActiveCount})` : '更多筛选'}
            </span>
            <ChevronDown
              className={cn(
                'h-3 w-3 shrink-0 transition-transform duration-150 motion-reduce:transition-none',
                moreOpen && 'rotate-180',
              )}
            />
          </button>
        )}
      </div>

      {/* 展开后的次要筛选维度行（默认折叠，保持首屏安静） */}
      {moreOpen && secondaryDimensions.length > 0 && (
        <div className="pt-2 border-t border-[var(--mp-hairline)] flex flex-wrap items-center justify-between gap-2">
          <div className="flex flex-wrap items-center gap-1.5 min-w-0">
            {secondaryDimensions.map(dim => renderDimensionPopover(dim))}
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
