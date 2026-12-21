import { useState } from 'react'
import { ChevronDown, Wrench } from 'lucide-react'
import { Popover, PopoverContent, PopoverTrigger, cn } from '@/design-system'
import { SHORTCUT_TOOLS, type ShortcutTool } from './shortcutTools'

/**
 * 顶栏快捷工具下拉菜单：
 * - 统一收纳全部快捷工具，保持桌面顶栏右侧收敛为 5 个清晰入口（工具 / 日志 / 隐私 / 通知 / 头像）；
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

  return (
    <div className={cn('items-center', className ?? 'inline-flex')}>
      <Popover open={open} onOpenChange={setOpen}>
        <PopoverTrigger asChild>
          <button
            type="button"
            aria-label="工具菜单"
            title="快捷工具"
            className="h-9 w-9 sm:h-[34px] sm:w-auto sm:pl-2.5 sm:pr-2 rounded-[8px] inline-flex items-center justify-center gap-1 text-[13px] font-medium text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] data-[state=open]:bg-[var(--tile-hover-bg)] data-[state=open]:text-[var(--fg-primary)] transition-colors cursor-pointer"
          >
            <Wrench className="h-[16px] w-[16px]" />
            <span className="hidden sm:inline">工具</span>
            <ChevronDown className="hidden sm:inline h-3.5 w-3.5 text-[var(--fg-muted)]" />
          </button>
        </PopoverTrigger>
        <PopoverContent align="end" className="w-[min(320px,calc(100vw-24px))] p-1.5">
          <div className="flex items-center justify-between gap-2 px-2.5 pt-1.5 pb-2 border-b border-[var(--border-subtle)]">
            <span className="mp-text-ui font-medium text-[var(--fg-muted)]">快捷工具</span>
          </div>

          <div className="py-1 space-y-0.5">
            {SHORTCUT_TOOLS.map(tool => {
              const Icon = tool.icon
              return (
                <button
                  key={tool.id}
                  type="button"
                  onClick={() => {
                    setOpen(false)
                    onRunTool(tool)
                  }}
                  className="w-full flex items-start gap-2 rounded-[8px] px-2 py-2 text-left hover:bg-[var(--tile-hover-bg)] transition-colors cursor-pointer"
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
              )
            })}
          </div>

          <div className="mt-0.5 px-2.5 pt-2 pb-1 border-t border-[var(--border-subtle)] text-xs text-[var(--fg-muted)]">
            按 ⌘K 输入工具名也可直达
          </div>
        </PopoverContent>
      </Popover>
    </div>
  )
}
