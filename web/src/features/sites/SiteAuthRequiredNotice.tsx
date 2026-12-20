import { useNavigate } from 'react-router-dom'
import { ArrowRight, KeyRound, ShieldAlert } from 'lucide-react'
import { Button, cn } from '@/design-system'
import { useAuthStore } from '@/stores/authStore'
import { useSiteAuthStatus } from './useSiteAuthStatus'

export const SITE_AUTH_SETTINGS_PATH = '/sites?tab=setting#site-auth'

export interface SiteAuthRequiredNoticeProps {
  /** 提示标题 */
  title?: string
  /** 提示正文，可根据所在页面说明具体受限功能 */
  description?: string
  /** 紧凑横幅用于高密度首页，标准横幅用于功能主页面 */
  variant?: 'banner' | 'compact'
  /** 强制展示（例如接口已明确返回 site_auth_required 时），默认自动订阅全局站点认证状态 */
  forceVisible?: boolean
  /** 自定义「前往站点认证」动作（例如在站点页内直接切至配置 Tab） */
  onAction?: () => void
  /** 自定义动作按钮文案 */
  actionLabel?: string
  className?: string
}

const DEFAULT_TITLE = '尚未完成站点认证'
const DEFAULT_DESCRIPTION =
  '当前尚未完成站点认证，私有站点管理、资源搜索与自动订阅等功能暂不可用，请先完成站点认证以解锁全部功能。'

/**
 * 全站统一的未完成站点认证引导提示组件：
 * - 遵循 DESIGN.md 语义变量与无硬框淡底层级，兼容亮/暗双主题与移动端换行；
 * - 已完成站点认证时自动隐藏（返回 null），零视觉干扰；
 * - 管理员展示一键直达「站点认证」按钮，普通用户展示联系管理员的友好指引。
 */
export function SiteAuthRequiredNotice({
  title = DEFAULT_TITLE,
  description = DEFAULT_DESCRIPTION,
  variant = 'banner',
  forceVisible = false,
  onAction,
  actionLabel = '前往站点认证',
  className,
}: SiteAuthRequiredNoticeProps) {
  const navigate = useNavigate()
  const user = useAuthStore(s => s.user)
  const siteAuth = useSiteAuthStatus(!forceVisible)

  const visible = forceVisible || siteAuth.unauthenticated
  if (!visible) return null

  const isAdmin = user ? Boolean(user.is_superuser) : true
  const handleNavigate = () => {
    if (onAction) {
      onAction()
      return
    }
    navigate(SITE_AUTH_SETTINGS_PATH)
  }

  if (variant === 'compact') {
    return (
      <div
        role="status"
        data-testid="site-auth-required-notice"
        className={cn(
          'rounded-[10px] bg-[var(--status-warn-soft)] px-3.5 py-2.5 flex flex-col sm:flex-row sm:items-center sm:justify-between gap-3 text-xs',
          className,
        )}
      >
        <div className="flex items-start sm:items-center gap-2 min-w-0">
          <ShieldAlert className="h-4 w-4 text-[var(--status-warn)] shrink-0 mt-0.5 sm:mt-0" aria-hidden="true" />
          <div className="min-w-0 text-[var(--fg-primary)] leading-5">
            <span className="font-semibold text-[var(--status-warn)] mr-1.5">{title}</span>
            <span className="text-[var(--fg-secondary)]">{description}</span>
          </div>
        </div>
        {isAdmin ? (
          <Button
            type="button"
            size="xs"
            variant="primary"
            onClick={handleNavigate}
            className="shrink-0 self-start sm:self-auto"
          >
            <KeyRound className="h-3 w-3" />
            <span>{actionLabel}</span>
            <ArrowRight className="h-3 w-3" />
          </Button>
        ) : (
          <span className="mp-text-ui text-[var(--fg-muted)] shrink-0">
            请联系管理员完成站点认证
          </span>
        )}
      </div>
    )
  }

  return (
    <section
      role="status"
      aria-label={title}
      data-testid="site-auth-required-notice"
      className={cn(
        'rounded-[12px] bg-[var(--status-warn-soft)] px-4 py-3.5 flex flex-col sm:flex-row sm:items-center sm:justify-between gap-3',
        className,
      )}
    >
      <div className="flex items-start gap-3 min-w-0">
        <span
          aria-hidden="true"
          className="h-8 w-8 rounded-[9px] bg-[var(--bg-surface)]/80 text-[var(--status-warn)] inline-flex items-center justify-center shrink-0 mt-0.5"
        >
          <ShieldAlert className="h-4 w-4" />
        </span>
        <div className="min-w-0 space-y-0.5">
          <div className="text-[13px] font-semibold text-[var(--fg-primary)] leading-5">
            {title}
          </div>
          <p className="text-xs text-[var(--fg-secondary)] leading-5">
            {description}
            {!isAdmin && '（请联系管理员前往「站点 → 站点配置」完成认证）'}
          </p>
        </div>
      </div>

      {isAdmin && (
        <div className="flex items-center gap-2 shrink-0 sm:pl-2">
          <Button
            type="button"
            size="sm"
            variant="primary"
            onClick={handleNavigate}
          >
            <KeyRound className="h-3.5 w-3.5" />
            <span>{actionLabel}</span>
            <ArrowRight className="h-3.5 w-3.5" />
          </Button>
        </div>
      )}
    </section>
  )
}
