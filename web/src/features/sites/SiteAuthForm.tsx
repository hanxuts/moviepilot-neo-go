import { useCallback, useContext, useEffect, useId, useMemo, useState } from 'react'
import { QueryClientContext } from '@tanstack/react-query'
import { CheckCircle2, Copy, Eye, EyeOff, RefreshCw } from 'lucide-react'
import {
  Badge,
  Button,
  InlineNote,
  Input,
  Label,
  Select,
  Skeleton,
  cn,
  formatRelativeTime,
  toast,
} from '@/design-system'
import { api } from '@/lib/api/client'
import { copyTextToClipboard } from '@/lib/clipboard'
import type { SiteAuthStatus } from '@/lib/api/types'
import {
  getApiFailureMessage,
  normalizeSiteAuthStatus,
  type NormalizedAuthParamSpec,
  type NormalizedSiteAuthStatus,
} from './siteHelpers'
import { invalidateSiteAuthQueries } from './useSiteAuthStatus'

const INLINE_ACTION_BTN_CLS =
  'mp-touch-target h-6 w-6 rounded-md flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)] cursor-pointer transition-colors focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-1'

function isSecretAuthParam(param: NormalizedAuthParamSpec): boolean {
  if (param.secret) return true
  return /pass|token|key|cookie|secret|pwd|auth/i.test(param.key)
}

export interface SiteAuthFormProps {
  /** 可选初始状态快照（例如来自向导摘要接口或父级查询） */
  initialStatus?: NormalizedSiteAuthStatus | null
  /** 是否在挂载时主动拉取 `GET site/auth`（若父级已传入包含可用站点的 initialStatus 可按需设为 false） */
  fetchOnMount?: boolean
  /** 是否在表单底部渲染提交按钮（默认 true） */
  showInlineActions?: boolean
  /** 是否展示“复验”按钮（默认 false，站点配置页可开启） */
  showReverifyAction?: boolean
  /** 提交按钮文案 */
  submitLabel?: string
  /** 提交按钮样式变体 */
  submitVariant?: 'primary' | 'secondary' | 'tonal'
  /** 是否展示当前认证状态摘要条 */
  showStatusSummary?: boolean
  /** 认证成功后的回调 */
  onAuthenticated?: (result: { site: string; authLevel: number; message?: string }) => void
  /** 状态刷新后的回调 */
  onStatusChange?: (status: NormalizedSiteAuthStatus) => void
  /** 参数输入变化回调（用于父级感知是否存在未提交输入） */
  onDraftChange?: (info: { siteKey: string; hasInput: boolean }) => void
  /** 表单底部右侧附加操作（如向导中的跳过按钮） */
  extraActions?: React.ReactNode
  className?: string
}

/**
 * 可复用的站点认证核心表单（供「站点 → 站点配置」与「首次配置向导」共用，零重复实现）：
 * - 统一拉取 `GET site/auth` 与提交 `POST site/auth` / `POST site/auth/reverify`；
 * - 不强依赖外层 QueryClientProvider（有则自动失效全站缓存），兼容独立向导与单测渲染；
 * - 敏感凭据字段默认密码掩码 + 显隐切换 + `.mp-privacy` 模糊保护，不回显服务端明文。
 */
export function SiteAuthForm({
  initialStatus = null,
  fetchOnMount = true,
  showInlineActions = true,
  showReverifyAction = false,
  submitLabel = '提交认证',
  submitVariant = 'primary',
  showStatusSummary = false,
  onAuthenticated,
  onStatusChange,
  onDraftChange,
  extraActions,
  className,
}: SiteAuthFormProps) {
  const qc = useContext(QueryClientContext)
  const formId = useId()

  const [fetchedStatus, setFetchedStatus] = useState<NormalizedSiteAuthStatus | null>(null)
  const [loadingStatus, setLoadingStatus] = useState(
    Boolean(fetchOnMount && (!initialStatus || initialStatus.available_sites.length === 0)),
  )
  const [authSiteKey, setAuthSiteKey] = useState(
    () => initialStatus?.primary_site || initialStatus?.available_sites[0]?.site || '',
  )
  const [authParams, setAuthParams] = useState<Record<string, string>>({})
  const [revealedKeys, setRevealedKeys] = useState<Record<string, boolean>>({})
  const [submitting, setSubmitting] = useState(false)
  const [reverifying, setReverifying] = useState(false)
  const [feedback, setFeedback] = useState<{ tone: 'ok' | 'err'; message: string } | null>(null)

  const authData = fetchedStatus ?? initialStatus ?? null

  const refreshStatus = useCallback(async () => {
    try {
      const res = await api.get<SiteAuthStatus>('site/auth')
      if (!res || typeof res !== 'object' || Array.isArray(res)) return null
      const normalized = normalizeSiteAuthStatus(res)
      // 若接口返回有效站点列表或认证字段则更新状态，防止空桩覆盖父级传入的有效快照
      if (normalized.available_sites.length > 0 || normalized.authenticated || !initialStatus) {
        setFetchedStatus(normalized)
        onStatusChange?.(normalized)
      }
      return normalized
    } catch {
      return null
    } finally {
      setLoadingStatus(false)
    }
  }, [initialStatus, onStatusChange])

  useEffect(() => {
    if (!fetchOnMount) {
      setLoadingStatus(false)
      return
    }
    let cancelled = false
    if (!initialStatus || initialStatus.available_sites.length === 0) {
      setLoadingStatus(true)
    }
    void api
      .get<SiteAuthStatus>('site/auth')
      .then(res => {
        if (cancelled || !res || typeof res !== 'object' || Array.isArray(res)) return
        const normalized = normalizeSiteAuthStatus(res)
        if (normalized.available_sites.length > 0 || normalized.authenticated || !initialStatus) {
          setFetchedStatus(normalized)
          onStatusChange?.(normalized)
        }
      })
      .catch(() => {
        // 忽略探测异常，保留父级快照或空态提示
      })
      .finally(() => {
        if (!cancelled) setLoadingStatus(false)
      })
    return () => {
      cancelled = true
    }
  }, [fetchOnMount, initialStatus, onStatusChange])

  useEffect(() => {
    if (!authData) return
    if (!authSiteKey) {
      const def = authData.primary_site || authData.available_sites[0]?.site || ''
      if (def) setAuthSiteKey(def)
    }
  }, [authData, authSiteKey])

  const selectedAuthSpec = useMemo(() => {
    const list = authData?.available_sites || []
    return list.find(s => s.site === authSiteKey) || null
  }, [authData?.available_sites, authSiteKey])

  const hasAuthParamInput = useMemo(
    () => Object.values(authParams).some(v => v.trim().length > 0),
    [authParams],
  )

  useEffect(() => {
    onDraftChange?.({ siteKey: authSiteKey, hasInput: hasAuthParamInput })
  }, [authSiteKey, hasAuthParamInput, onDraftChange])

  const handleSubmit = async () => {
    if (!authSiteKey) {
      const msg = '请选择认证站点'
      setFeedback({ tone: 'err', message: msg })
      toast.error(msg)
      return
    }
    const cleanedParams: Record<string, string> = {}
    for (const [k, v] of Object.entries(authParams)) {
      const trimmed = v.trim()
      if (trimmed) cleanedParams[k] = trimmed
    }
    if (Object.keys(cleanedParams).length === 0) {
      const msg = '请填写站点认证所需参数'
      setFeedback({ tone: 'err', message: msg })
      toast.error(msg)
      return
    }

    setSubmitting(true)
    setFeedback(null)
    try {
      const res = await api.post<{
        success?: boolean
        message?: string
        data?: { site?: string; auth_level?: number }
      }>('site/auth', {
        site: authSiteKey,
        params: cleanedParams,
      })
      const fail = getApiFailureMessage(res, '站点认证失败，请核对凭据后重试')
      if (fail) throw new Error(fail)

      const msg = res?.message?.trim() || '站点认证已通过'
      const verifiedSite = res?.data?.site || authSiteKey
      const verifiedLevel = res?.data?.auth_level ?? 2
      setFeedback({ tone: 'ok', message: msg })
      setAuthParams({})
      setRevealedKeys({})
      setFetchedStatus(prev => {
        const base = prev ?? authData
        const next: NormalizedSiteAuthStatus = {
          authenticated: true,
          auth_level: verifiedLevel,
          primary_site: verifiedSite,
          backup_site: base?.backup_site,
          in_grace_period: false,
          grace_until: base?.grace_until,
          last_verified_at: new Date().toISOString(),
          available_sites: base?.available_sites || [],
        }
        onStatusChange?.(next)
        return next
      })
      toast.success(msg)
      if (qc) invalidateSiteAuthQueries(qc)
      onAuthenticated?.({
        site: verifiedSite,
        authLevel: verifiedLevel,
        message: msg,
      })
    } catch (err) {
      const msg = err instanceof Error && err.message ? err.message : '站点认证失败，请核对凭据后重试'
      setFeedback({ tone: 'err', message: msg })
      toast.error(msg)
    } finally {
      setSubmitting(false)
    }
  }

  const handleReverify = async () => {
    setReverifying(true)
    setFeedback(null)
    try {
      const res = await api.post<{ success?: boolean; message?: string }>('site/auth/reverify')
      const fail = getApiFailureMessage(res, '站点认证复验失败，请稍后重试')
      if (fail) throw new Error(fail)
      const msg = res?.message?.trim() || '站点认证复验通过'
      setFeedback({ tone: 'ok', message: msg })
      toast.success(msg)
      if (qc) invalidateSiteAuthQueries(qc)
      await refreshStatus()
    } catch (err) {
      const msg = err instanceof Error && err.message ? err.message : '站点认证复验失败，请稍后重试'
      setFeedback({ tone: 'err', message: msg })
      toast.error(msg)
    } finally {
      setReverifying(false)
    }
  }

  if (loadingStatus && !authData) {
    return (
      <div className={cn('space-y-3', className)} aria-busy="true">
        <Skeleton className="h-9 w-full" />
        <Skeleton className="h-9 w-full" />
        <Skeleton className="h-9 w-full" />
      </div>
    )
  }

  const availableSites = authData?.available_sites || []

  return (
    <div className={cn('space-y-4', className)}>
      {showStatusSummary && authData && (
        <div className="flex items-center justify-between gap-2 flex-wrap">
          <div className="flex items-center gap-2 flex-wrap">
            <Badge tone={authData.authenticated ? 'ok' : 'warn'}>
              {authData.authenticated ? `Lv.${authData.auth_level} 已认证` : '未认证'}
            </Badge>
            {authData.in_grace_period && <Badge tone="warn">离线宽限中</Badge>}
            {authData.primary_site && (
              <span className="text-xs text-[var(--fg-muted)] tabular-nums">
                <span className="mp-privacy">{authData.primary_site}</span>
                {authData.last_verified_at ? ` · ${formatRelativeTime(authData.last_verified_at)}` : ''}
              </span>
            )}
          </div>
        </div>
      )}

      <div>
        <Label htmlFor={`${formId}-auth-site`}>认证站点</Label>
        <Select
          id={`${formId}-auth-site`}
          value={authSiteKey}
          onValueChange={v => {
            setAuthSiteKey(v)
            setAuthParams({})
            setRevealedKeys({})
            setFeedback(null)
          }}
          placeholder="选择支持的认证站点"
          options={availableSites.map(s => ({
            value: s.site,
            label: s.name || s.site,
          }))}
        />
      </div>

      {selectedAuthSpec?.params.map(p => {
        const val = authParams[p.key] || ''
        const isSecret = isSecretAuthParam(p)
        const revealed = Boolean(revealedKeys[p.key])
        const inputType = isSecret && !revealed ? 'password' : 'text'
        return (
          <div key={p.key}>
            <Label htmlFor={`${formId}-auth-param-${p.key}`}>{p.label}</Label>
            <div className="relative">
              <Input
                id={`${formId}-auth-param-${p.key}`}
                type={inputType}
                autoComplete="off"
                spellCheck={false}
                value={val}
                onChange={e => {
                  setFeedback(null)
                  setAuthParams(prev => ({ ...prev, [p.key]: e.target.value }))
                }}
                placeholder={p.placeholder || `输入 ${p.label}`}
                className={cn(
                  'font-mono text-xs mp-privacy',
                  isSecret && val ? 'pr-16' : isSecret || val ? 'pr-9' : '',
                )}
              />
              {(isSecret || val) && (
                <div className="absolute right-1 top-1/2 -translate-y-1/2 flex items-center gap-0.5">
                  {isSecret && (
                    <button
                      type="button"
                      title={revealed ? `隐藏 ${p.label}` : `显示 ${p.label}`}
                      aria-label={revealed ? `隐藏 ${p.label}` : `显示 ${p.label}`}
                      onClick={() => setRevealedKeys(prev => ({ ...prev, [p.key]: !prev[p.key] }))}
                      className={INLINE_ACTION_BTN_CLS}
                    >
                      {revealed ? <EyeOff className="h-3.5 w-3.5" /> : <Eye className="h-3.5 w-3.5" />}
                    </button>
                  )}
                  {val && (
                    <button
                      type="button"
                      title={`复制 ${p.label}`}
                      aria-label={`复制 ${p.label}`}
                      onClick={async () => {
                        const ok = await copyTextToClipboard(val)
                        if (ok) toast.info(`已复制 ${p.label}`)
                        else toast.error(`复制 ${p.label} 失败，请手动选中复制`)
                      }}
                      className={INLINE_ACTION_BTN_CLS}
                    >
                      <Copy className="h-3.5 w-3.5" />
                    </button>
                  )}
                </div>
              )}
            </div>
          </div>
        )
      })}

      {availableSites.length === 0 && !loadingStatus && (
        <InlineNote tone="neutral">
          当前未检测到可用的认证站点模板，请确认站点索引器已正常初始化。
        </InlineNote>
      )}

      {feedback && (
        <InlineNote tone={feedback.tone} role={feedback.tone === 'err' ? 'alert' : 'status'}>
          {feedback.message}
        </InlineNote>
      )}

      {showInlineActions && (
        <div className="flex items-center justify-between gap-2 flex-wrap pt-1">
          <div className="flex items-center gap-2 flex-wrap">
            <Button
              type="button"
              size="sm"
              variant={submitVariant}
              disabled={!authSiteKey || !hasAuthParamInput}
              loading={submitting}
              onClick={() => void handleSubmit()}
            >
              <CheckCircle2 className="h-3.5 w-3.5" />
              <span>{submitLabel}</span>
            </Button>
            {showReverifyAction && (
              <Button
                type="button"
                size="sm"
                variant="secondary"
                loading={reverifying}
                onClick={() => void handleReverify()}
              >
                <RefreshCw className="h-3.5 w-3.5" />
                <span>复验</span>
              </Button>
            )}
          </div>
          {extraActions}
        </div>
      )}
    </div>
  )
}
