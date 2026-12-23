import { useMemo, useState } from 'react'
import { ArrowDown, ArrowUp, GripVertical, PanelLeft, Puzzle, RotateCcw } from 'lucide-react'
import {
  Badge,
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  EmptyState,
  Switch,
  cn,
  toast,
} from '@/design-system'
import { useUIStore } from '@/stores/uiStore'
import {
  buildEditableSidebarGroups,
  getNavItemId,
  getPluginIcon,
  getPluginNavKey,
  getPluginSectionLabel,
  sortPluginNavEntries,
  type NavGroup,
  type PluginNavEntry,
} from './pluginNavigation'

const CORE_SIDEBAR_PATHS = new Set(['/', '/settings'])

export interface SidebarEditorModalProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  baseGroups: NavGroup[]
  pluginEntries: PluginNavEntry[] | null | undefined
  isSuperuser: boolean
}

/**
 * 侧边栏编辑弹窗：
 * - 区块 1（超管）：控制运行中插件声明的侧边栏入口开关（默认全部关闭）；
 * - 区块 2：对侧边栏分组与组内菜单进行显隐、上下移动及组内拖拽排序。
 */
export function SidebarEditorModal({
  open,
  onOpenChange,
  baseGroups,
  pluginEntries,
  isSuperuser,
}: SidebarEditorModalProps) {
  const enabledPluginNavKeys = useUIStore(s => s.enabledPluginNavKeys)
  const hiddenSidebarItemIds = useUIStore(s => s.hiddenSidebarItemIds)
  const sidebarGroupOrder = useUIStore(s => s.sidebarGroupOrder)
  const sidebarItemOrder = useUIStore(s => s.sidebarItemOrder)
  const togglePluginNavEnabled = useUIStore(s => s.togglePluginNavEnabled)
  const toggleSidebarItemHidden = useUIStore(s => s.toggleSidebarItemHidden)
  const moveSidebarGroup = useUIStore(s => s.moveSidebarGroup)
  const setSidebarItemOrder = useUIStore(s => s.setSidebarItemOrder)
  const moveSidebarItem = useUIStore(s => s.moveSidebarItem)
  const resetSidebarConfig = useUIStore(s => s.resetSidebarConfig)

  const [dragging, setDragging] = useState<{ groupId: string; itemId: string } | null>(null)
  const [dragOver, setDragOver] = useState<{ groupId: string; itemId: string } | null>(null)

  const sortedPluginEntries = useMemo(() => sortPluginNavEntries(pluginEntries), [pluginEntries])
  const enabledPluginSet = useMemo(() => new Set(enabledPluginNavKeys), [enabledPluginNavKeys])
  const hiddenSet = useMemo(() => new Set(hiddenSidebarItemIds), [hiddenSidebarItemIds])

  const enabledPluginCount = useMemo(
    () => sortedPluginEntries.filter(entry => enabledPluginSet.has(getPluginNavKey(entry))).length,
    [sortedPluginEntries, enabledPluginSet],
  )

  const editableGroups = useMemo(
    () =>
      buildEditableSidebarGroups(baseGroups, isSuperuser ? pluginEntries : null, {
        enabledPluginNavKeys,
        hiddenSidebarItemIds,
        sidebarGroupOrder,
        sidebarItemOrder,
      }),
    [baseGroups, isSuperuser, pluginEntries, enabledPluginNavKeys, hiddenSidebarItemIds, sidebarGroupOrder, sidebarItemOrder],
  )

  const currentGroupIds = useMemo(() => editableGroups.map(group => group.id), [editableGroups])

  const totalVisibleItems = useMemo(
    () =>
      editableGroups.reduce(
        (sum, group) => sum + group.items.filter(item => Boolean(item.key) || !hiddenSet.has(item.to)).length,
        0,
      ),
    [editableGroups, hiddenSet],
  )

  const handleDropItem = (groupId: string, targetItemId: string, currentKeys: string[]) => {
    if (!dragging || dragging.groupId !== groupId || dragging.itemId === targetItemId) {
      setDragging(null)
      setDragOver(null)
      return
    }
    const fromIdx = currentKeys.indexOf(dragging.itemId)
    const toIdx = currentKeys.indexOf(targetItemId)
    if (fromIdx >= 0 && toIdx >= 0) {
      const next = [...currentKeys]
      const [moved] = next.splice(fromIdx, 1)
      next.splice(toIdx, 0, moved)
      setSidebarItemOrder(groupId, next)
    }
    setDragging(null)
    setDragOver(null)
  }

  const handleReset = () => {
    resetSidebarConfig()
    toast.success('已恢复默认侧边栏配置')
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="lg" className="max-h-[85dvh]">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <PanelLeft className="h-4 w-4 text-[var(--accent-text)] shrink-0" />
            <span>侧边栏编辑</span>
          </DialogTitle>
          <DialogDescription>
            自由决定插件入口是否挂载，并调整侧边栏分组与菜单显示顺序。修改立即生效，随时可从头像菜单重新打开恢复。
          </DialogDescription>
        </DialogHeader>

        <DialogBody className="space-y-5">
          {isSuperuser && (
            <section aria-label="插件侧边栏入口" className="space-y-3">
              <div className="flex items-center justify-between gap-2">
                <div>
                  <h3 className="text-[13px] font-semibold text-[var(--fg-primary)]">插件侧边栏入口</h3>
                  <p className="text-xs text-[var(--fg-muted)] mt-0.5">
                    插件声明的侧边栏入口默认关闭，手动开启后才会显示在主侧栏、水平导航及移动端「更多」中。
                  </p>
                </div>
                {sortedPluginEntries.length > 0 && (
                  <Badge tone={enabledPluginCount > 0 ? 'accent' : 'neutral'}>
                    已开 {enabledPluginCount} / {sortedPluginEntries.length}
                  </Badge>
                )}
              </div>

              {sortedPluginEntries.length === 0 ? (
                <EmptyState
                  icon={<Puzzle className="h-5 w-5" />}
                  title="暂无声明侧边栏入口的运行中插件"
                  description="安装并启用提供导航入口的插件后，可在此自由控制是否挂载到侧边栏。"
                  className="py-5 rounded-[10px] border border-[var(--border-subtle)] bg-[var(--surface-recessed)]"
                />
              ) : (
                <div className="rounded-[10px] border border-[var(--border-subtle)] bg-[var(--surface-recessed)] divide-y divide-[var(--border-subtle)]">
                  {sortedPluginEntries.map(entry => {
                    const entryKey = getPluginNavKey(entry)
                    const enabled = enabledPluginSet.has(entryKey)
                    const Icon = getPluginIcon(entry.icon)
                    const sectionLabel = getPluginSectionLabel(entry.section)
                    return (
                      <div
                        key={entryKey}
                        className="px-3 py-2 flex items-center justify-between gap-3"
                      >
                        <div className="min-w-0 flex items-center gap-2">
                          <span
                            className={cn(
                              'h-7 w-7 rounded-[7px] flex items-center justify-center shrink-0',
                              enabled
                                ? 'bg-[var(--accent-soft)] text-[var(--accent-text)]'
                                : 'bg-[var(--tile-bg)] text-[var(--fg-muted)]',
                            )}
                          >
                            <Icon className="h-3.5 w-3.5" />
                          </span>
                          <div className="min-w-0">
                            <div className="flex items-center gap-1.5 min-w-0">
                              <span className="text-[13px] font-medium text-[var(--fg-primary)] truncate">
                                {entry.title}
                              </span>
                              <Badge tone="neutral">{sectionLabel}</Badge>
                            </div>
                            <div className="text-xs font-mono text-[var(--fg-muted)] truncate">
                              {entry.plugin_id}
                            </div>
                          </div>
                        </div>
                        <Switch
                          checked={enabled}
                          onCheckedChange={() => togglePluginNavEnabled(entryKey)}
                          aria-label={`启用插件侧栏 ${entry.title}`}
                        />
                      </div>
                    )
                  })}
                </div>
              )}
            </section>
          )}

          <section aria-label="侧边栏分组与菜单编排" className="space-y-3">
            <div className="flex items-center justify-between gap-2">
              <div>
                <h3 className="text-[13px] font-semibold text-[var(--fg-primary)]">分组与菜单编排</h3>
                <p className="text-xs text-[var(--fg-muted)] mt-0.5">
                  支持上下按钮与组内拖拽排序；隐藏核心入口后仍可通过头像菜单进入「设定」或重新打开此弹窗。
                </p>
              </div>
              {totalVisibleItems === 0 && (
                <Badge tone="warn">已全部隐藏</Badge>
              )}
            </div>

            <div className="space-y-3">
              {editableGroups.map((group, groupIdx) => {
                const groupTitle = group.label ?? '开始'
                const itemKeys = group.items.map(getNavItemId)
                const visibleCount = group.items.filter(item => Boolean(item.key) || !hiddenSet.has(item.to)).length
                return (
                  <div
                    key={group.id}
                    data-testid={`sidebar-editor-group-${group.id}`}
                    className="rounded-[10px] border border-[var(--border-subtle)] bg-[var(--surface-recessed)] overflow-hidden"
                  >
                    <div className="px-3 py-2 border-b border-[var(--border-subtle)] bg-[var(--tile-bg)]/60 flex items-center justify-between gap-2">
                      <div className="flex items-center gap-2 min-w-0">
                        <span className="text-xs font-semibold text-[var(--fg-primary)] truncate">
                          {groupTitle}
                        </span>
                        <span className="mp-text-ui text-[var(--fg-muted)] tabular-nums">
                          {visibleCount}/{group.items.length}
                        </span>
                      </div>
                      <div className="flex items-center gap-1 shrink-0">
                        <Button
                          variant="ghost"
                          size="icon-xs"
                          disabled={groupIdx === 0}
                          onClick={() => moveSidebarGroup(group.id, 'up', currentGroupIds)}
                          aria-label={`上移分组 ${groupTitle}`}
                          title="上移分组"
                        >
                          <ArrowUp className="h-3.5 w-3.5" />
                        </Button>
                        <Button
                          variant="ghost"
                          size="icon-xs"
                          disabled={groupIdx === editableGroups.length - 1}
                          onClick={() => moveSidebarGroup(group.id, 'down', currentGroupIds)}
                          aria-label={`下移分组 ${groupTitle}`}
                          title="下移分组"
                        >
                          <ArrowDown className="h-3.5 w-3.5" />
                        </Button>
                      </div>
                    </div>

                    <div className="divide-y divide-[var(--border-subtle)]">
                      {group.items.map((item, itemIdx) => {
                        const itemId = getNavItemId(item)
                        const isPlugin = Boolean(item.key)
                        const isVisible = isPlugin ? enabledPluginSet.has(itemId) : !hiddenSet.has(item.to)
                        const isCore = !isPlugin && CORE_SIDEBAR_PATHS.has(item.to)
                        const isDraggingSelf = dragging?.groupId === group.id && dragging.itemId === itemId
                        const isDragTarget =
                          dragOver?.groupId === group.id && dragOver.itemId === itemId && !isDraggingSelf
                        const Icon = item.icon

                        return (
                          <div
                            key={itemId}
                            draggable
                            onDragStart={e => {
                              e.dataTransfer.effectAllowed = 'move'
                              e.dataTransfer.setData('text/plain', itemId)
                              setDragging({ groupId: group.id, itemId })
                            }}
                            onDragOver={e => {
                              if (dragging?.groupId !== group.id) return
                              e.preventDefault()
                              e.dataTransfer.dropEffect = 'move'
                              setDragOver({ groupId: group.id, itemId })
                            }}
                            onDragLeave={() => {
                              setDragOver(prev =>
                                prev?.groupId === group.id && prev.itemId === itemId ? null : prev,
                              )
                            }}
                            onDrop={e => {
                              e.preventDefault()
                              handleDropItem(group.id, itemId, itemKeys)
                            }}
                            onDragEnd={() => {
                              setDragging(null)
                              setDragOver(null)
                            }}
                            className={cn(
                              'px-3 py-2 flex items-center justify-between gap-2 transition-colors',
                              isDraggingSelf && 'opacity-50',
                              isDragTarget && 'bg-[var(--accent-soft)] ring-1 ring-inset ring-[var(--accent-primary)]',
                            )}
                          >
                            <div className={cn('min-w-0 flex items-center gap-2', !isVisible && 'opacity-55')}>
                              <GripVertical
                                className="h-3.5 w-3.5 text-[var(--fg-muted)] shrink-0 cursor-grab active:cursor-grabbing"
                                aria-hidden="true"
                              />
                              <Icon className="h-4 w-4 text-[var(--fg-secondary)] shrink-0" />
                              <span className="text-[13px] font-medium text-[var(--fg-primary)] truncate">
                                {item.label}
                              </span>
                              {isPlugin && <Badge tone="accent">插件</Badge>}
                              {isCore && <Badge tone="neutral">核心</Badge>}
                            </div>

                            <div className="flex items-center gap-1 shrink-0">
                              <Button
                                variant="ghost"
                                size="icon-xs"
                                disabled={itemIdx === 0}
                                onClick={() => moveSidebarItem(group.id, itemId, 'up', itemKeys)}
                                aria-label={`上移 ${item.label}`}
                                title="上移"
                              >
                                <ArrowUp className="h-3.5 w-3.5" />
                              </Button>
                              <Button
                                variant="ghost"
                                size="icon-xs"
                                disabled={itemIdx === group.items.length - 1}
                                onClick={() => moveSidebarItem(group.id, itemId, 'down', itemKeys)}
                                aria-label={`下移 ${item.label}`}
                                title="下移"
                              >
                                <ArrowDown className="h-3.5 w-3.5" />
                              </Button>
                              <div className="pl-1.5">
                                <Switch
                                  checked={isVisible}
                                  onCheckedChange={() => {
                                    if (isPlugin) {
                                      togglePluginNavEnabled(itemId)
                                    } else {
                                      toggleSidebarItemHidden(item.to)
                                    }
                                  }}
                                  aria-label={`${isVisible ? '隐藏' : '显示'} ${item.label}`}
                                />
                              </div>
                            </div>
                          </div>
                        )
                      })}
                    </div>
                  </div>
                )
              })}
            </div>
          </section>
        </DialogBody>

        <DialogFooter className="justify-between">
          <Button variant="ghost" size="sm" onClick={handleReset}>
            <RotateCcw className="h-3.5 w-3.5" />
            恢复默认
          </Button>
          <Button variant="primary" size="sm" onClick={() => onOpenChange(false)}>
            完成
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
