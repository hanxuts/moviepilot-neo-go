import React from 'react'
import {
  Activity,
  ArrowDown,
  ArrowUp,
  ArrowUpDown,
  ChevronDown,
  ChevronUp,
  Edit3,
  ExternalLink,
  Filter,
  Gauge,
  Globe,
  GripVertical,
  MoreHorizontal,
  RefreshCw,
  RotateCcw,
  Rss,
  ShieldAlert,
  Sprout,
  Trash2,
} from 'lucide-react'
import {
  Badge,
  Button,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  cn,
  formatBytes,
} from '@/design-system'
import type { SiteItem, SiteStatisticItem, SiteUserDataItem } from '@/lib/api/types'
import { useUIStore } from '@/stores/uiStore'
import {
  SiteFavicon,
  formatRatio,
  formatSiteLatency,
  getConnectionStatus,
  getConnectionStatusLabel,
  getSafeSiteHttpUrl,
} from './siteHelpers'

export interface SiteCardProps {
  site: SiteItem
  stat?: SiteStatisticItem
  userData?: SiteUserDataItem
  sortMode: boolean
  reorderDisabled?: boolean
  reorderDisabledReason?: string
  canMoveUp?: boolean
  canMoveDown?: boolean
  onMoveUp?: () => void
  onMoveDown?: () => void
  onEnterSortMode?: () => void
  isDragging?: boolean
  isDragOver?: boolean
  testing?: boolean
  syncing?: boolean
  resettingCircuit?: boolean
  onOpenResource: () => void
  onTest: () => void
  onSync: () => void
  onEdit: () => void
  onDelete: () => void
  onResetCircuit?: () => void
  onDragStart?: (e: React.DragEvent<HTMLElement>) => void
  onDragOver?: (e: React.DragEvent<HTMLElement>) => void
  onDragLeave?: () => void
  onDrop?: (e: React.DragEvent<HTMLElement>) => void
  onDragEnd?: () => void
}

/**
 * 精密哑光工作台站点卡片：
 * - 语义化 <article> + 底层铺满主 <button> + 上层 z-[2] 独立交互控件，彻底消除交互元素嵌套；
 * - 三层呼吸节奏：顶部身份与状态胶囊 → 中部无框 .mp-well 遥测带 → 底部收敛操作栏（测活/编辑/外链 + 更多菜单）。
 */
export function SiteCard({
  site,
  stat,
  userData,
  sortMode,
  reorderDisabled = false,
  reorderDisabledReason = '当前处于搜索或筛选状态，清空筛选后可调整优先级',
  canMoveUp = false,
  canMoveDown = false,
  onMoveUp,
  onMoveDown,
  onEnterSortMode,
  isDragging = false,
  isDragOver = false,
  testing = false,
  syncing = false,
  resettingCircuit = false,
  onOpenResource,
  onTest,
  onSync,
  onEdit,
  onDelete,
  onResetCircuit,
  onDragStart,
  onDragOver,
  onDragLeave,
  onDrop,
  onDragEnd,
}: SiteCardProps) {
  const privacyMode = useUIStore(s => s.privacyMode)
  const connStatus = getConnectionStatus(stat)
  const connLabel = getConnectionStatusLabel(connStatus)
  const dotCls =
    connStatus === 'connected'
      ? 'bg-[var(--status-ok)]'
      : connStatus === 'slow'
        ? 'bg-[var(--status-warn)]'
        : connStatus === 'failed'
          ? 'bg-[var(--status-err)]'
          : 'bg-[var(--fg-muted)]'

  const latencyText = formatSiteLatency(stat?.seconds)
  const latencyBadgeCls =
    connStatus === 'failed'
      ? 'bg-[var(--status-err-soft)] text-[var(--status-err)]'
      : connStatus === 'slow'
        ? 'bg-[var(--status-warn-soft)] text-[var(--status-warn)]'
        : connStatus === 'connected'
          ? 'bg-[var(--status-ok-soft)] text-[var(--status-ok)]'
          : 'bg-[var(--tile-bg)] text-[var(--fg-muted)]'

  const isPublic = Boolean(site.public)
  const safeSiteUrl = getSafeSiteHttpUrl(site.url)
  const displayHost = (site.domain || site.url || '').replace(/^https?:\/\//i, '').replace(/\/$/, '')
  const canDrag = sortMode && !reorderDisabled
  const priorityValue = typeof site.pri === 'number' && site.pri > 0 ? site.pri : null

  const ratioVal = typeof userData?.ratio === 'number' && Number.isFinite(userData.ratio) ? userData.ratio : null
  const ratioToneCls =
    ratioVal === null
      ? 'text-[var(--fg-muted)]'
      : ratioVal < 1
        ? 'text-[var(--status-warn)]'
        : ratioVal >= 2
          ? 'text-[var(--status-ok)]'
          : 'text-[var(--fg-primary)]'

  const featureTags: Array<{ key: string; label: string; icon: React.ReactNode }> = []
  if (site.rss) featureTags.push({ key: 'rss', label: 'RSS', icon: <Rss className="h-2.5 w-2.5" aria-hidden="true" /> })
  if (site.proxy) featureTags.push({ key: 'proxy', label: '代理', icon: <Globe className="h-2.5 w-2.5" aria-hidden="true" /> })
  if (Number(site.limit_interval) > 0) {
    featureTags.push({ key: 'limit', label: '限流', icon: <Gauge className="h-2.5 w-2.5" aria-hidden="true" /> })
  }
  if (site.filter) featureTags.push({ key: 'filter', label: '过滤', icon: <Filter className="h-2.5 w-2.5" aria-hidden="true" /> })

  return (
    <div
      draggable={canDrag}
      onDragStart={onDragStart}
      onDragOver={onDragOver}
      onDragLeave={onDragLeave}
      onDrop={onDrop}
      onDragEnd={onDragEnd}
      className="mp-hover-area h-full"
    >
      <article
        className={cn(
          'mp-hover-lift group relative h-full min-h-[168px] rounded-xl bg-[var(--bg-surface)] border border-[var(--border-hairline)] [box-shadow:var(--card-shadow)] flex flex-col justify-between overflow-hidden transition-[border-color,box-shadow,transform]',
          'hover:border-[var(--border-strong)]',
          canDrag ? 'cursor-grab active:cursor-grabbing' : sortMode ? 'cursor-default' : 'cursor-pointer',
          site.is_active === false && 'opacity-55',
          isDragging && 'opacity-40 scale-[0.98]',
          isDragOver && 'border-[var(--accent-primary)] ring-2 ring-[var(--accent-primary)]/35',
        )}
      >
        {/* 1. 顶部身份区：站点图标 + 站名(Stretched-Link 主按钮)/域名 + 右上状态与延迟胶囊 */}
        <div className="px-4 pt-3.5 pb-3 space-y-3">
          <div className="flex items-start justify-between gap-2 min-w-0">
            <div className="flex items-center gap-3 min-w-0 flex-1">
              {sortMode && (
                <span
                  title={canDrag ? '拖拽卡片调整优先级' : reorderDisabledReason}
                  aria-label={canDrag ? `拖拽 ${site.name} 调整优先级` : reorderDisabledReason}
                  className={cn(
                    '-ml-1.5 shrink-0 transition-colors',
                    canDrag
                      ? 'text-[var(--fg-secondary)] group-hover:text-[var(--accent-text)]'
                      : 'text-[var(--fg-muted)] opacity-40 cursor-not-allowed',
                  )}
                >
                  <GripVertical className="h-4 w-4" aria-hidden="true" />
                </span>
              )}
              <div className="shrink-0">
                <SiteFavicon site={site} />
              </div>
              <div className="min-w-0 flex-1">
                <div className="flex items-center gap-1.5 min-w-0">
                  <h2 className="min-w-0 flex-1 leading-6">
                    {sortMode ? (
                      <span className={cn('block text-sm font-semibold tracking-[-0.015em] text-[var(--fg-primary)] truncate', !isPublic && 'mp-privacy')}>
                        {site.name}
                      </span>
                    ) : (
                      <button
                        type="button"
                        onClick={onOpenResource}
                        aria-label={`浏览 ${site.name} 资源`}
                        className={cn(
                          'mp-touch-target !static inline-flex items-center max-w-full min-h-[24px] leading-6 text-left text-sm font-semibold tracking-[-0.015em] text-[var(--fg-primary)] truncate cursor-pointer rounded-sm focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-2 before:content-[\'\'] before:absolute before:inset-0 before:z-[1]',
                          !isPublic && 'mp-privacy',
                        )}
                      >
                        <span className="truncate">{site.name}</span>
                      </button>
                    )}
                  </h2>
                  {site.is_active === false && (
                    <Badge tone="neutral" className="relative z-[2] px-1.5 py-0 shrink-0">
                      停用
                    </Badge>
                  )}
                  {isPublic && (
                    <span className="relative z-[2] inline-flex items-center h-[18px] px-1.5 rounded-[5px] bg-[var(--status-ok-soft)] text-[var(--status-ok)] mp-text-ui font-medium shrink-0">
                      公开
                    </span>
                  )}
                </div>
                <div className="mt-0.5 flex items-center gap-1.5 min-w-0">
                  {priorityValue !== null && (
                    <span
                      title={
                        sortMode && !canDrag
                          ? `优先级 ${priorityValue}（${reorderDisabledReason}）`
                          : `优先级 ${priorityValue}（数值越小越优先，可拖拽或点击按钮调整顺序）`
                      }
                      aria-label={`优先级 ${priorityValue}`}
                      className={cn(
                        'relative z-[2] inline-flex items-center h-[18px] px-1.5 rounded-md border mp-text-ui font-medium tabular-nums shrink-0 transition-colors',
                        sortMode
                          ? 'border-[var(--accent-primary)]/30 bg-[var(--accent-soft)] text-[var(--accent-text)]'
                          : 'border-[var(--border-subtle)] bg-[var(--tile-bg)] text-[var(--fg-secondary)]',
                      )}
                    >
                      #{priorityValue}
                    </span>
                  )}
                  {safeSiteUrl ? (
                    <a
                      href={safeSiteUrl}
                      target="_blank"
                      rel="noopener noreferrer"
                      className="mp-touch-target relative z-[2] inline-flex items-center min-w-0 min-h-[24px] sm:min-h-0 max-w-full text-xs text-[var(--fg-muted)] hover:text-[var(--fg-primary)] truncate transition-colors rounded-sm focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] mp-privacy"
                      title={privacyMode ? undefined : safeSiteUrl}
                    >
                      <span className="truncate">{displayHost}</span>
                    </a>
                  ) : (
                    <span className="relative z-[2] min-w-0 text-xs text-[var(--fg-muted)] truncate mp-privacy">
                      {displayHost || '未配置有效地址'}
                    </span>
                  )}
                </div>
              </div>
            </div>

            {/* 右上角：状态微点 + 延迟/状态胶囊 */}
            <div
              className={cn(
                'inline-flex items-center gap-1.5 h-[22px] px-2 rounded-full mp-text-ui font-medium tabular-nums shrink-0',
                latencyBadgeCls,
              )}
              title={stat?.circuit_open ? '已熔断' : connLabel}
            >
              <span className={cn('h-[6px] w-[6px] rounded-full shrink-0', dotCls)} aria-hidden="true" />
              <span>{stat?.circuit_open ? '已熔断' : latencyText || connLabel}</span>
            </div>
          </div>

          {/* 熔断单行告警条（含快捷解除熔断入口，报错内容纳入隐私保护） */}
          {stat?.circuit_open && (
            <div className="relative z-[2] rounded-lg bg-[var(--status-err-soft)] px-2.5 py-1.5 mp-text-ui text-[var(--status-err)] flex items-center justify-between gap-2">
              <div className="flex items-center gap-1.5 min-w-0">
                <ShieldAlert className="h-3.5 w-3.5 shrink-0" aria-hidden="true" />
                <span className="truncate mp-privacy">{stat.last_error || '连续失败已熔断'}</span>
              </div>
              {onResetCircuit && (
                <Button
                  size="xs"
                  variant="ghost"
                  loading={resettingCircuit}
                  onClick={onResetCircuit}
                  aria-label={`解除 ${site.name} 熔断`}
                  className="mp-touch-target h-5 px-1.5 mp-text-ui text-[var(--status-err)] hover:bg-[var(--status-err)]/15 shrink-0"
                >
                  <RotateCcw className="h-3 w-3" />
                  解除熔断
                </Button>
              )}
            </div>
          )}
        </div>

        {/* 2. 中部核心遥测带：无框 .mp-well 凹槽 */}
        <div className="px-4 pb-3 flex-1 flex items-center">
          {isPublic ? (
            <div className="mp-well w-full px-3 py-2.5 flex items-center justify-between gap-2 text-xs">
              <span className="text-[var(--fg-secondary)] truncate">公开索引源 · 免 Cookie 鉴权</span>
              <span className="mp-text-ui font-medium text-[var(--accent-text)] shrink-0">浏览资源 →</span>
            </div>
          ) : (
            <div className="mp-well w-full px-3 py-2.5 grid grid-cols-[1fr_auto] items-center gap-3">
              {/* 左侧主指标：上传 / 下载流量对比 */}
              <div className="grid grid-cols-2 gap-2 min-w-0 tabular-nums">
                <div className="min-w-0" title="上传量">
                  <div className="h-3.5 flex items-center gap-1 mp-text-ui text-[var(--fg-muted)] leading-none mb-1.5">
                    <ArrowUp className="h-2.5 w-2.5 text-[var(--status-ok)] shrink-0" aria-hidden="true" />
                    <span>上传</span>
                  </div>
                  <div className="text-sm font-semibold text-[var(--fg-primary)] truncate leading-none mp-privacy">
                    {userData ? formatBytes(userData.upload || 0) : '—'}
                  </div>
                </div>
                <div className="min-w-0" title="下载量">
                  <div className="h-3.5 flex items-center gap-1 mp-text-ui text-[var(--fg-muted)] leading-none mb-1.5">
                    <ArrowDown className="h-2.5 w-2.5 text-[var(--status-info)] shrink-0" aria-hidden="true" />
                    <span>下载</span>
                  </div>
                  <div className="text-sm font-medium text-[var(--fg-secondary)] truncate leading-none mp-privacy">
                    {userData ? formatBytes(userData.download || 0) : '—'}
                  </div>
                </div>
              </div>

              {/* 右侧竖隔双指标：分享率 + 做种数 */}
              <div className="pl-3 border-l border-[var(--border-subtle)] flex items-center gap-3 shrink-0 tabular-nums">
                <div className="text-right" title="分享率">
                  <div className="h-3.5 flex items-center justify-end mp-text-ui text-[var(--fg-muted)] leading-none mb-1.5">
                    <span>分享率</span>
                  </div>
                  <div className={cn('text-sm font-semibold leading-none tabular-nums mp-privacy', ratioToneCls)}>
                    {formatRatio(userData?.ratio)}
                  </div>
                </div>
                <div
                  className="text-right"
                  title={userData?.seeding_size ? `做种 ${userData.seeding} · 保种体积 ${formatBytes(userData.seeding_size)}` : '做种数'}
                >
                  <div className="h-3.5 flex items-center justify-end gap-0.5 mp-text-ui text-[var(--fg-muted)] leading-none mb-1.5">
                    <Sprout className="h-2.5 w-2.5 shrink-0" aria-hidden="true" />
                    <span>做种</span>
                  </div>
                  <div className="text-sm font-semibold text-[var(--fg-primary)] leading-none mp-privacy">
                    {userData ? userData.seeding : '—'}
                  </div>
                </div>
              </div>
            </div>
          )}
        </div>

        {/* 3. 底部统一操作行：左侧特性标签 + 右侧收敛动作区（3 主动作 + 更多菜单） */}
        <div className="relative z-[2] px-3.5 py-2 border-t border-[var(--border-subtle)] flex items-center justify-between gap-2 min-h-[38px]">
          <div className="pointer-events-none flex items-center gap-1.5 min-w-0 overflow-hidden">
            {featureTags.length > 0 ? (
              featureTags.slice(0, 3).map(tag => (
                <span
                  key={tag.key}
                  className="inline-flex items-center gap-1 h-[20px] px-1.5 rounded-[5px] bg-[var(--tile-bg)] mp-text-ui text-[var(--fg-muted)] shrink-0"
                >
                  {tag.icon}
                  <span>{tag.label}</span>
                </span>
              ))
            ) : (
              <span
                className={cn(
                  'mp-text-ui text-[var(--fg-muted)] truncate',
                  Boolean(userData?.seeding_size) && 'mp-privacy',
                )}
              >
                {userData?.seeding_size ? `保种 ${formatBytes(userData.seeding_size)}` : isPublic ? '实时检索' : '就绪'}
              </span>
            )}
          </div>

          {sortMode ? (
            <div className="flex items-center gap-1 shrink-0">
              <Button
                size="icon-sm"
                variant="secondary"
                disabled={!canDrag || !canMoveUp}
                onClick={() => onMoveUp?.()}
                title={!canDrag ? reorderDisabledReason : canMoveUp ? '上移优先级（更优先）' : '已是最高优先级'}
                aria-label={`将 ${site.name} 优先级前移`}
                className="h-8 w-8 sm:h-7 sm:w-7"
              >
                <ChevronUp className="h-3.5 w-3.5" />
              </Button>
              <Button
                size="icon-sm"
                variant="secondary"
                disabled={!canDrag || !canMoveDown}
                onClick={() => onMoveDown?.()}
                title={!canDrag ? reorderDisabledReason : canMoveDown ? '下移优先级' : '已是最低优先级'}
                aria-label={`将 ${site.name} 优先级后移`}
                className="h-8 w-8 sm:h-7 sm:w-7"
              >
                <ChevronDown className="h-3.5 w-3.5" />
              </Button>
            </div>
          ) : (
            <div className="flex items-center gap-0.5 shrink-0">
              <Button
                size="icon-sm"
                variant="ghost"
                loading={testing}
                onClick={onTest}
                title="测活"
                aria-label={`测活 ${site.name}`}
                className="h-8 w-8 sm:h-7 sm:w-7 text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]"
              >
                <Activity className="h-3.5 w-3.5" />
              </Button>
              <Button
                size="icon-sm"
                variant="ghost"
                onClick={onEdit}
                title="编辑站点"
                aria-label={`编辑 ${site.name}`}
                className="h-8 w-8 sm:h-7 sm:w-7 text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]"
              >
                <Edit3 className="h-3.5 w-3.5" />
              </Button>
              {safeSiteUrl ? (
                <a
                  href={safeSiteUrl}
                  target="_blank"
                  rel="noopener noreferrer"
                  title="打开站点"
                  aria-label={`在新标签页打开 ${site.name}`}
                  className="mp-touch-target h-8 w-8 sm:h-7 sm:w-7 rounded-md inline-flex items-center justify-center text-[var(--fg-secondary)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-bg)] transition-colors focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-2"
                >
                  <ExternalLink className="h-3.5 w-3.5" />
                </a>
              ) : (
                <button
                  type="button"
                  disabled
                  title="站点地址无效，已禁用外链跳转"
                  aria-label={`在新标签页打开 ${site.name}`}
                  className="mp-touch-target h-8 w-8 sm:h-7 sm:w-7 rounded-md inline-flex items-center justify-center text-[var(--fg-muted)] opacity-40 cursor-not-allowed"
                >
                  <ExternalLink className="h-3.5 w-3.5" />
                </button>
              )}
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <Button
                    size="icon-sm"
                    variant="ghost"
                    loading={syncing}
                    title="更多操作"
                    aria-label={`${site.name} 更多操作`}
                    className="h-8 w-8 sm:h-7 sm:w-7 text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]"
                  >
                    <MoreHorizontal className="h-3.5 w-3.5" />
                  </Button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="end">
                  {!isPublic && (
                    <DropdownMenuItem disabled={syncing} onClick={onSync}>
                      <RefreshCw className="h-3.5 w-3.5" />
                      同步数据
                    </DropdownMenuItem>
                  )}
                  {stat?.circuit_open && onResetCircuit && (
                    <DropdownMenuItem disabled={resettingCircuit} onClick={onResetCircuit}>
                      <RotateCcw className="h-3.5 w-3.5" />
                      解除熔断
                    </DropdownMenuItem>
                  )}
                  {onEnterSortMode && (
                    <DropdownMenuItem onClick={onEnterSortMode}>
                      <ArrowUpDown className="h-3.5 w-3.5" />
                      调整优先级
                    </DropdownMenuItem>
                  )}
                  {(!isPublic || (stat?.circuit_open && Boolean(onResetCircuit)) || Boolean(onEnterSortMode)) && (
                    <DropdownMenuSeparator />
                  )}
                  <DropdownMenuItem danger onClick={onDelete}>
                    <Trash2 className="h-3.5 w-3.5" />
                    删除站点
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          )}
        </div>
      </article>
    </div>
  )
}
