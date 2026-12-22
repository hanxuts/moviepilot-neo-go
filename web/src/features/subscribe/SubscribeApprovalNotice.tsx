import { useEffect, useState } from 'react'
import { CheckCircle2, Clock3 } from 'lucide-react'
import {
  Badge,
  Button,
  Dialog,
  DialogBody,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/design-system'

export interface SubscribeApprovalNotice {
  title: string
  year?: string
  mediaType?: string
  seasons?: number[]
  reason?: string
  requestId?: string
  sourcePlugin?: string
}

type Listener = (notice: SubscribeApprovalNotice | null) => void

let currentNotice: SubscribeApprovalNotice | null = null
const listeners = new Set<Listener>()

function emit(next: SubscribeApprovalNotice | null) {
  currentNotice = next
  listeners.forEach(fn => fn(next))
}

/** 唤起全站醒目的「订阅已提交管理员审核」居中提示卡。 */
export function showSubscribeApprovalNotice(notice: SubscribeApprovalNotice): void {
  emit(notice)
}

export function clearSubscribeApprovalNotice(): void {
  emit(null)
}

/**
 * 识别 `POST /api/v1/subscribe/` 返回的「已被插件转入管理员审批」响应。
 * 优先匹配后端结构化 `data.pending_approval === true`，并兼容旧版纯文案前缀。
 */
export function extractSubscribeApprovalPending(
  res: unknown,
  fallback?: { title?: string; year?: string; mediaType?: string; season?: number },
): SubscribeApprovalNotice | null {
  if (!res || typeof res !== 'object') return null
  const obj = res as Record<string, unknown>
  const data = obj.data && typeof obj.data === 'object' ? (obj.data as Record<string, unknown>) : null
  const rawMessage = typeof obj.message === 'string' ? obj.message.trim() : ''
  const isStructuredPending = Boolean(data && data.pending_approval === true)
  const isLegacyPendingText =
    obj.success === false &&
    (rawMessage.includes('拦截审批') || rawMessage.includes('订阅审批') || rawMessage.includes('等待管理员审核'))

  if (!isStructuredPending && !isLegacyPendingText) {
    return null
  }

  const cleanReason =
    (typeof data?.reason === 'string' && data.reason.trim()) ||
    rawMessage.replace(/^订阅请求已被插件拦截审批[:：]\s*/, '').trim() ||
    '已提交订阅审批，等待管理员审核'

  const title =
    (typeof data?.title === 'string' && data.title.trim()) ||
    (fallback?.title || '').trim() ||
    '该影视作品'
  const year = (typeof data?.year === 'string' && data.year.trim()) || (fallback?.year || '').trim() || undefined
  const mediaType =
    (typeof data?.type === 'string' && data.type.trim()) || (fallback?.mediaType || '').trim() || undefined
  const rawSeason = data?.season ?? fallback?.season
  const seasonNum = typeof rawSeason === 'number' && rawSeason > 0 ? rawSeason : undefined

  return {
    title,
    year,
    mediaType,
    seasons: seasonNum ? [seasonNum] : undefined,
    reason: cleanReason,
    requestId: typeof data?.request_id === 'string' && data.request_id.trim() ? data.request_id.trim() : undefined,
    sourcePlugin:
      typeof data?.source_plugin === 'string' && data.source_plugin.trim() ? data.source_plugin.trim() : undefined,
  }
}

/**
 * 全站挂载于 AppShell 的醒目居中审批提示弹窗：
 * 替代过去容易被误认成失败且转瞬即逝的小红叉 Toast。
 */
export function SubscribeApprovalModal() {
  const [notice, setNotice] = useState<SubscribeApprovalNotice | null>(currentNotice)

  useEffect(() => {
    const onChange: Listener = next => setNotice(next)
    listeners.add(onChange)
    return () => {
      listeners.delete(onChange)
    }
  }, [])

  if (!notice) return null

  const seasonLabel =
    notice.seasons && notice.seasons.length > 0
      ? notice.seasons.map(s => `第 ${s} 季`).join('、')
      : null

  return (
    <Dialog
      open
      onOpenChange={(open: boolean) => {
        if (!open) clearSubscribeApprovalNotice()
      }}
    >
      <DialogContent className="max-w-[440px]">
        <DialogHeader>
          <DialogTitle>已提交订阅申请</DialogTitle>
        </DialogHeader>
        <DialogBody>
          <div className="space-y-4 py-1" data-testid="subscribe-approval-modal">
            <div className="flex items-start gap-3 rounded-xl border border-[color-mix(in_srgb,var(--status-warn)_38%,transparent)] bg-[color-mix(in_srgb,var(--status-warn)_10%,transparent)] px-4 py-3">
              <span className="mt-0.5 inline-flex h-10 w-10 shrink-0 items-center justify-center rounded-xl bg-[color-mix(in_srgb,var(--status-warn)_18%,transparent)] text-[var(--status-warn)]">
                <Clock3 className="h-5 w-5" aria-hidden="true" />
              </span>
              <div className="min-w-0 flex-1 space-y-1">
                <div className="text-base font-semibold text-[var(--fg-primary)] leading-snug">
                  等待管理员审核
                </div>
                <p className="text-[13px] text-[var(--fg-secondary)] leading-relaxed">
                  {notice.reason || '已提交订阅审批，等待管理员审核'}。审核通过后将自动加入订阅列表并开始追更。
                </p>
              </div>
            </div>

            <div className="mp-well px-4 py-3 space-y-2">
              <div className="flex flex-wrap items-center gap-2">
                <span className="text-sm font-semibold text-[var(--fg-primary)]">
                  {notice.title}
                  {notice.year ? ` (${notice.year})` : ''}
                </span>
                {notice.mediaType && <Badge tone="neutral">{notice.mediaType}</Badge>}
                {seasonLabel && <Badge tone="accent">{seasonLabel}</Badge>}
              </div>
              {notice.requestId && (
                <div className="text-xs text-[var(--fg-muted)] font-mono">
                  审批单号：{notice.requestId}
                </div>
              )}
            </div>
          </div>
        </DialogBody>
        <DialogFooter>
          <Button variant="primary" size="sm" onClick={clearSubscribeApprovalNotice}>
            <CheckCircle2 className="h-4 w-4" aria-hidden="true" />
            我知道了
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
