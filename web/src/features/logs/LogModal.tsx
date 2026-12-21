import { useNavigate } from 'react-router-dom'
import { ExternalLink, FileText, X } from 'lucide-react'
import {
  Badge,
  Button,
  Dialog,
  DialogBody,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
} from '@/design-system'
import { useUIStore } from '@/stores/uiStore'
import { LogConsolePanel, STANDARD_LOG_SCOPES } from './LogConsolePanel'

function resolveModalScopeLabel(scope?: string): string {
  const s = (scope || 'all').trim()
  if (s === 'cloud139') return '云盘与 STRM'
  const found = STANDARD_LOG_SCOPES.find(item => item.id === s)
  if (found) return found.name
  if (s.startsWith('plugin:')) return s.slice('plugin:'.length) || '插件宿主'
  return s
}

export function LogModal() {
  const navigate = useNavigate()
  const logModal = useUIStore(s => s.logModal)
  const closeLogModal = useUIStore(s => s.closeLogModal)

  const isSinglePlugin = Boolean(logModal.scope && logModal.scope.startsWith('plugin:'))

  const openFullPage = () => {
    const qs = new URLSearchParams()
    if (logModal.scope) qs.set('scope', logModal.scope)
    if (logModal.traceId) qs.set('trace_id', logModal.traceId)
    if (logModal.search) qs.set('q', logModal.search)
    closeLogModal()
    navigate(`/logs?${qs.toString()}`)
  }

  return (
    <Dialog open={logModal.open} onOpenChange={open => (!open ? closeLogModal() : undefined)}>
      <DialogContent
        size="full"
        hideClose
        className="max-w-[90rem] h-[min(86dvh,calc(100dvh-var(--safe-top)-var(--safe-bottom)-24px))] p-0 overflow-hidden"
      >
        <DialogHeader className="px-4 py-3 pr-3 flex flex-row items-center justify-between gap-3">
          <div className="flex items-center gap-2 min-w-0">
            <FileText className="h-4 w-4 text-[var(--accent-text)] shrink-0" />
            <DialogTitle className="text-base truncate">实时日志</DialogTitle>
            <DialogDescription className="sr-only">
              查看当前板块的实时运行日志、筛选级别与展开详情
            </DialogDescription>
            <Badge tone="accent" className="shrink-0">
              {resolveModalScopeLabel(logModal.scope)}
            </Badge>
            {logModal.traceId && (
              <Badge tone="neutral" className="font-mono hidden sm:inline-flex">
                trace:{logModal.traceId.slice(0, 12)}
              </Badge>
            )}
          </div>
          <div className="flex items-center gap-1.5 shrink-0">
            <Button size="sm" variant="secondary" onClick={openFullPage} className="shrink-0">
              <ExternalLink className="h-3.5 w-3.5" />
              进入日志页
            </Button>
            <DialogClose
              aria-label="关闭"
              className="mp-touch-target shrink-0 h-8 w-8 inline-flex items-center justify-center rounded-lg text-[var(--fg-muted)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] active:scale-95 transition-[background-color,color,transform] duration-150 cursor-pointer"
            >
              <X className="h-4 w-4" />
            </DialogClose>
          </div>
        </DialogHeader>
        <DialogBody className="p-0 min-h-0 overflow-hidden flex flex-col">
          {logModal.open && (
            <LogConsolePanel
              initialScope={logModal.scope}
              initialTraceId={logModal.traceId}
              initialSearch={logModal.search}
              compact
              embedded
              hideSidebar={isSinglePlugin}
            />
          )}
        </DialogBody>
      </DialogContent>
    </Dialog>
  )
}
