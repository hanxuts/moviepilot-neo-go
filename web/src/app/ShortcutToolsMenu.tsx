import { useMemo, useState } from 'react'
import { ChevronDown, Pin, Wrench } from 'lucide-react'
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
  Tooltip,
  TooltipContent,
  TooltipTrigger,
  cn,
} from '@/design-system'
import { DEFAULT_PINNED_SHORTCUT_TOOLS, useUIStore } from '@/stores/uiStore'
import { SHORTCUT_TOOLS, type ShortcutTool } from './shortcutTools'

/**
 * 顶栏快捷工具区：
 * - 左侧直接平铺用户固定的快捷工具按钮（默认 3 项：名称识别 / 自定义词表 / 规则测试），点击直达；
 * - 右侧「工具」下拉收纳全部快捷工具，并支持通过行尾图钉自由固定或取消固定到顶栏；
 * - 所有工具同时支持在 ⌘K 全局搜索中直达。
 */
export function ShortcutToolsMenu({
  onRunTool,
  className,
}: {
  onRunTool: (tool: ShortcutTool) => void
  className?: string
}) {
  const [open, setOpen] = useState(false)
  const pinnedShortcutTools = useUIStore(s => s.pinnedShortcutTools)
  const togglePinnedShortcutTool = useUIStore(s => s.togglePinnedShortcutTool)
  const resetPinnedShortcutTools = useUIStore(s => s.resetPinnedShortcutTools)

  const toolById = useMemo(() => new Map(SHORTCUT_TOOLS.map(tool => [tool.id, tool])), [])
  const pinnedSet = useMemo(() => new Set(pinnedShortcutTools), [pinnedShortcutTools])
  const pinnedTools = useMemo(
    () =>
      pinnedShortcutTools
        .map(id => toolById.get(id))
        .filter((tool): tool is ShortcutTool => Boolean(tool)),
    [pinnedShortcutTools, toolById],
  )

  const isDefaultPinned =
    pinnedTools.length === DEFAULT_PINNED_SHORTCUT_TOOLS.length &&
    pinnedTools.every((tool, idx) => tool.id === DEFAULT_PINNED_SHORTCUT_TOOLS[idx])

  return (
    <div className={cn('items-center gap-1', className ?? 'inline-flex')}>
      {pinnedTools.length > 0 && (
        <div
          data-testid="pinned-shortcut-tools"
          className="hidden md:inline-flex items-center gap-1 shrink-0"
        >
          {pinnedTools.map(tool => {
            const Icon = tool.icon
            return (
              <Tooltip key={tool.id}>
                <TooltipTrigger asChild>
                  <button
                    type="button"
                    onClick={() => onRunTool(tool)}
                    aria-label={`打开${tool.label}`}
                    className="h-[34px] w-[34px] rounded-[8px] inline-flex items-center justify-center text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] transition-colors cursor-pointer shrink-0"
                  >
                    <Icon className="h-[17px] w-[17px]" />
                  </button>
                </TooltipTrigger>
                <TooltipContent side="bottom">{tool.label}</TooltipContent>
              </Tooltip>
            )
          })}
        </div>
      )}

      <Popover open={open} onOpenChange={setOpen}>
        <PopoverTrigger asChild>
          <button
            type="button"
            aria-label="工具菜单"
            title="快捷工具"
            className="h-9 w-9 sm:h-[34px] sm:w-auto sm:pl-2.5 sm:pr-2 rounded-[8px] inline-flex items-center justify-center gap-1 text-[13px] font-medium text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] data-[state=open]:bg-[var(--tile-hover-bg)] data-[state=open]:text-[var(--fg-primary)] transition-colors cursor-pointer shrink-0"
          >
            <Wrench className="h-[16px] w-[16px]" />
            <span className="hidden sm:inline">工具</span>
            <ChevronDown className="hidden sm:inline h-3.5 w-3.5 text-[var(--fg-muted)]" />
          </button>
        </PopoverTrigger>
        <PopoverContent align="end" className="w-[min(340px,calc(100vw-24px))] p-1.5">
          <div className="flex items-center justify-between gap-2 px-2.5 pt-1.5 pb-2 border-b border-[var(--border-subtle)]">
            <span className="mp-text-ui font-medium text-[var(--fg-muted)]">快捷工具</span>
            {!isDefaultPinned && (
              <button
                type="button"
                onClick={resetPinnedShortcutTools}
                className="mp-text-ui font-medium text-[var(--accent-text)] hover:underline cursor-pointer"
              >
                恢复默认
              </button>
            )}
          </div>

          <div className="py-1 space-y-0.5">
            {SHORTCUT_TOOLS.map(tool => {
              const Icon = tool.icon
              const isPinned = pinnedSet.has(tool.id)
              return (
                <div
                  key={tool.id}
                  className="flex items-center gap-1 rounded-[8px] pr-1 hover:bg-[var(--tile-hover-bg)] transition-colors"
                >
                  <button
                    type="button"
                    onClick={() => {
                      setOpen(false)
                      onRunTool(tool)
                    }}
                    className="flex-1 min-w-0 flex items-start gap-2 px-2 py-2 text-left cursor-pointer"
                  >
                    <span className="mt-px h-7 w-7 rounded-[7px] bg-[var(--tile-bg)] text-[var(--accent-text)] flex items-center justify-center shrink-0">
                      <Icon className="h-3.5 w-3.5" />
                    </span>
                    <span className="min-w-0">
                      <span className="block text-[13px] font-medium text-[var(--fg-primary)] leading-snug">
                        {tool.label}
                      </span>
                      <span className="block mt-0.5 text-xs leading-4 text-[var(--fg-muted)] truncate">
                        {tool.desc}
                      </span>
                    </span>
                  </button>
                  <button
                    type="button"
                    onClick={() => togglePinnedShortcutTool(tool.id)}
                    aria-label={isPinned ? `取消固定${tool.label}` : `固定${tool.label}到顶栏`}
                    aria-pressed={isPinned}
                    title={isPinned ? '取消固定' : '固定到顶栏'}
                    className={cn(
                      'h-7 w-7 rounded-[7px] inline-flex items-center justify-center shrink-0 transition-colors cursor-pointer',
                      isPinned
                        ? 'text-[var(--accent-text)] bg-[var(--accent-soft)]'
                        : 'text-[var(--fg-muted)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)]',
                    )}
                  >
                    <Pin className={cn('h-3.5 w-3.5', isPinned && 'fill-current')} />
                  </button>
                </div>
              )
            })}
          </div>

          <div className="mt-0.5 px-2.5 pt-2 pb-1 border-t border-[var(--border-subtle)] text-xs text-[var(--fg-muted)]">
            点右侧图钉可固定到顶栏 · ⌘K 搜索也可直达
          </div>
        </PopoverContent>
      </Popover>
    </div>
  )
}
