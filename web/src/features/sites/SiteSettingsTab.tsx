import { useEffect, useId, useMemo, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Copy,
  KeyRound,
  Mail,
  RotateCcw,
  Save,
  ShieldAlert,
  ShieldCheck,
} from 'lucide-react'
import {
  Badge,
  Button,
  ConfirmDialog,
  InlineNote,
  Input,
  Label,
  NumberInput,
  QueryErrorState,
  Switch,
  UnsavedChangesBar,
  cn,
  formatRelativeTime,
  toast,
  useUnsavedGuard,
} from '@/design-system'
import { api } from '@/lib/api/client'
import { invalidateSiteQueries } from '@/lib/api/queryInvalidation'
import { copyTextToClipboard } from '@/lib/clipboard'
import type { SiteAuthStatus, SiteStatisticItem } from '@/lib/api/types'
import { SiteAuthForm } from './SiteAuthForm'
import {
  getApiFailureMessage,
  normalizeSiteAuthStatus,
} from './siteHelpers'

export interface SiteSettingsTabProps {
  stats: SiteStatisticItem[]
  onTriggerCookieCloudSync: () => void
  cookieCloudSyncing: boolean
  onRegisterConfirmLeave?: (fn: ((proceed: () => void) => void) | null) => void
}

const INLINE_COPY_BTN_CLS =
  'mp-touch-target absolute right-1 top-1/2 -translate-y-1/2 h-6 w-6 rounded-md flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)] cursor-pointer transition-colors focus-visible:outline-2 focus-visible:outline-[var(--accent-primary)] focus-visible:outline-offset-1'

/**
 * 站点配置 Tab（统一收口：站点认证 + CookieCloud 同步 + 健康与熔断保护）：
 * - CookieCloud 卡与熔断保护卡彻底解耦，各自只提交本卡字段，杜绝跨卡串写；
 * - 接入 useUnsavedGuard 与底部 UnsavedChangesBar 统一护栏，严格收敛同屏 primary 按钮数量；
 * - 全部敏感凭据/主认证站/熔断域名与报错均纳入 .mp-privacy 保护。
 */
export function SiteSettingsTab({
  stats,
  onTriggerCookieCloudSync,
  cookieCloudSyncing,
  onRegisterConfirmLeave,
}: SiteSettingsTabProps) {
  const qc = useQueryClient()
  const formId = useId()
  const siteAuthSectionRef = useRef<HTMLElement | null>(null)

  useEffect(() => {
    if (typeof window === 'undefined') return
    if (window.location.hash !== '#site-auth') return
    const timer = window.setTimeout(() => {
      siteAuthSectionRef.current?.scrollIntoView?.({ behavior: 'smooth', block: 'center' })
    }, 60)
    return () => window.clearTimeout(timer)
  }, [])

  const siteAuthQ = useQuery({
    queryKey: ['sites', 'auth'],
    queryFn: async () => {
      try {
        const res = await api.get<SiteAuthStatus>('site/auth')
        return normalizeSiteAuthStatus(res)
      } catch {
        return null
      }
    },
  })

  const envQ = useQuery({
    queryKey: ['system', 'env', 'site-setting'],
    queryFn: async () => {
      const res = await api.get<{ data?: Record<string, any> } | Record<string, any>>('system/env', {
        reveal: 'all',
      })
      return (res && 'data' in res && res.data ? res.data : res) as Record<string, any>
    },
  })

  const siteNetQ = useQuery({
    queryKey: ['system', 'setting', 'SiteNetwork'],
    queryFn: async () => {
      const res: any = await api.get('system/setting/SiteNetwork')
      return (res?.data?.value ?? res?.data ?? res ?? {}) as Record<string, any>
    },
  })

  // CookieCloud 同步卡字段
  const [ccEnableLocal, setCcEnableLocal] = useState(false)
  const [ccHost, setCcHost] = useState('')
  const [ccKey, setCcKey] = useState('')
  const [ccPassword, setCcPassword] = useState('')
  const [ccInterval, setCcInterval] = useState(1440)
  const [ccOnlyOnInvalid, setCcOnlyOnInvalid] = useState(true)
  const [globalUa, setGlobalUa] = useState('')

  const parseEnvBool = (raw: unknown, fallback = false): boolean => {
    if (typeof raw === 'boolean') return raw
    if (typeof raw === 'number') return raw !== 0
    if (typeof raw === 'string') {
      const low = raw.trim().toLowerCase()
      if (low === 'true' || low === '1' || low === 'yes' || low === 'on') return true
      if (low === 'false' || low === '0' || low === 'no' || low === 'off') return false
    }
    return fallback
  }

  const localCookieCloudEndpoint = useMemo(() => {
    if (typeof window === 'undefined' || !window.location?.origin) return '/cookiecloud'
    return `${window.location.origin}/cookiecloud`
  }, [])

  // 健康与熔断保护 & 站点消息推送卡字段
  const [failThreshold, setFailThreshold] = useState(3)
  const [healthAlertEnabled, setHealthAlertEnabled] = useState(true)
  const [siteMessageEnabled, setSiteMessageEnabled] = useState(true)
  const [siteMessageInterval, setSiteMessageInterval] = useState(30)
  const [resetAllConfirmOpen, setResetAllConfirmOpen] = useState(false)

  // 服务端基线值（用于精确计算各卡脏态与「放弃」回滚）
  const baseline = useMemo(() => {
    const env = envQ.data || {}
    const sn = siteNetQ.data && typeof siteNetQ.data === 'object' ? siteNetQ.data : {}
    return {
      ccEnableLocal:
        typeof sn.cookiecloud_enable_local === 'boolean'
          ? sn.cookiecloud_enable_local
          : parseEnvBool(env.COOKIECLOUD_ENABLE_LOCAL, false),
      ccHost: String(env.COOKIECLOUD_HOST ?? ''),
      ccKey: String(env.COOKIECLOUD_KEY ?? ''),
      ccPassword: String(env.COOKIECLOUD_PASSWORD ?? ''),
      ccInterval: Number(env.COOKIECLOUD_INTERVAL) || 1440,
      globalUa: String(env.USER_AGENT ?? ''),
      ccOnlyOnInvalid:
        typeof sn.cookiecloud_only_on_invalid === 'boolean'
          ? sn.cookiecloud_only_on_invalid
          : parseEnvBool(env.COOKIECLOUD_ONLY_ON_INVALID, true),
      failThreshold:
        Number.isFinite(Number(sn.sentinel_fail_threshold)) && Number(sn.sentinel_fail_threshold) > 0
          ? Number(sn.sentinel_fail_threshold)
          : 3,
      healthAlertEnabled:
        typeof sn.site_health_alert_enabled === 'boolean'
          ? sn.site_health_alert_enabled
          : parseEnvBool(sn.site_health_alert_enabled, true),
      siteMessageEnabled:
        typeof sn.site_message_enabled === 'boolean'
          ? sn.site_message_enabled
          : parseEnvBool(sn.site_message_enabled, true),
      siteMessageInterval:
        Number.isFinite(Number(sn.site_message_interval)) && Number(sn.site_message_interval) >= 5
          ? Math.min(1440, Number(sn.site_message_interval))
          : 30,
    }
  }, [envQ.data, siteNetQ.data])

  useEffect(() => {
    if (!envQ.data) return
    setCcEnableLocal(baseline.ccEnableLocal)
    setCcHost(baseline.ccHost)
    setCcKey(baseline.ccKey)
    setCcPassword(baseline.ccPassword)
    setCcInterval(baseline.ccInterval)
    setGlobalUa(baseline.globalUa)
  }, [envQ.data, baseline.ccEnableLocal, baseline.ccHost, baseline.ccKey, baseline.ccPassword, baseline.ccInterval, baseline.globalUa])

  useEffect(() => {
    if (!siteNetQ.data) return
    setCcEnableLocal(baseline.ccEnableLocal)
    setCcOnlyOnInvalid(baseline.ccOnlyOnInvalid)
    setFailThreshold(baseline.failThreshold)
    setHealthAlertEnabled(baseline.healthAlertEnabled)
    setSiteMessageEnabled(baseline.siteMessageEnabled)
    setSiteMessageInterval(baseline.siteMessageInterval)
  }, [
    siteNetQ.data,
    baseline.ccEnableLocal,
    baseline.ccOnlyOnInvalid,
    baseline.failThreshold,
    baseline.healthAlertEnabled,
    baseline.siteMessageEnabled,
    baseline.siteMessageInterval,
  ])

  const configLoadError = envQ.isError || siteNetQ.isError
  const dataReady = Boolean(envQ.data && siteNetQ.data) && !configLoadError

  const ccDirtyCount = useMemo(() => {
    if (!dataReady) return 0
    let n = 0
    if (ccEnableLocal !== baseline.ccEnableLocal) n += 1
    if (ccHost.trim() !== baseline.ccHost.trim()) n += 1
    if (ccKey.trim() !== baseline.ccKey.trim()) n += 1
    if (ccPassword !== baseline.ccPassword) n += 1
    if ((ccInterval || 1440) !== baseline.ccInterval) n += 1
    if (globalUa.trim() !== baseline.globalUa.trim()) n += 1
    if (ccOnlyOnInvalid !== baseline.ccOnlyOnInvalid) n += 1
    return n
  }, [dataReady, ccEnableLocal, ccHost, ccKey, ccPassword, ccInterval, globalUa, ccOnlyOnInvalid, baseline])

  const sentinelDirtyCount = useMemo(() => {
    if (!dataReady) return 0
    let n = 0
    if ((failThreshold || 3) !== baseline.failThreshold) n += 1
    if (healthAlertEnabled !== baseline.healthAlertEnabled) n += 1
    if (siteMessageEnabled !== baseline.siteMessageEnabled) n += 1
    if ((siteMessageInterval || 30) !== baseline.siteMessageInterval) n += 1
    return n
  }, [
    dataReady,
    failThreshold,
    healthAlertEnabled,
    siteMessageEnabled,
    siteMessageInterval,
    baseline.failThreshold,
    baseline.healthAlertEnabled,
    baseline.siteMessageEnabled,
    baseline.siteMessageInterval,
  ])

  const totalDirtyCount = ccDirtyCount + sentinelDirtyCount
  const isDirty = totalDirtyCount > 0

  const { confirmLeave, guardDialog } = useUnsavedGuard(isDirty, { count: totalDirtyCount })

  useEffect(() => {
    onRegisterConfirmLeave?.(confirmLeave)
    return () => {
      onRegisterConfirmLeave?.(null)
    }
  }, [confirmLeave, onRegisterConfirmLeave])

  const handleDiscardAll = () => {
    setCcEnableLocal(baseline.ccEnableLocal)
    setCcHost(baseline.ccHost)
    setCcKey(baseline.ccKey)
    setCcPassword(baseline.ccPassword)
    setCcInterval(baseline.ccInterval)
    setGlobalUa(baseline.globalUa)
    setCcOnlyOnInvalid(baseline.ccOnlyOnInvalid)
    setFailThreshold(baseline.failThreshold)
    setHealthAlertEnabled(baseline.healthAlertEnabled)
    setSiteMessageEnabled(baseline.siteMessageEnabled)
    setSiteMessageInterval(baseline.siteMessageInterval)
  }

  // CookieCloud 同步卡独立保存：绝不写入未保存的 sentinel_fail_threshold
  const saveCookieCloudMut = useMutation({
    mutationFn: async () => {
      const serverNet = siteNetQ.data && typeof siteNetQ.data === 'object' ? siteNetQ.data : {}
      const [envRes, netRes] = await Promise.all([
        api.post<unknown>('system/env', {
          COOKIECLOUD_ENABLE_LOCAL: ccEnableLocal,
          COOKIECLOUD_HOST: ccHost.trim(),
          COOKIECLOUD_KEY: ccKey.trim(),
          COOKIECLOUD_PASSWORD: ccPassword,
          COOKIECLOUD_INTERVAL: Math.max(5, ccInterval || 1440),
          COOKIECLOUD_ONLY_ON_INVALID: ccOnlyOnInvalid,
          USER_AGENT: globalUa.trim(),
        }),
        api.post<unknown>('system/setting/SiteNetwork', {
          ...serverNet,
          cookiecloud_enable_local: ccEnableLocal,
          cookiecloud_only_on_invalid: ccOnlyOnInvalid,
        }),
      ])
      const fail =
        getApiFailureMessage(envRes, '保存 CookieCloud 配置失败，请稍后重试') ||
        getApiFailureMessage(netRes, '保存 CookieCloud 覆盖策略失败，请稍后重试')
      if (fail) throw new Error(fail)
    },
    onSuccess: () => {
      toast.success('CookieCloud 同步配置已保存')
      void qc.invalidateQueries({ queryKey: ['system', 'env'] })
      void qc.invalidateQueries({ queryKey: ['system', 'setting', 'SiteNetwork'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '保存 CookieCloud 配置失败，请稍后重试'),
  })

  // 健康与熔断保护卡独立保存：绝不写入未保存的 cookiecloud_only_on_invalid
  const saveSentinelMut = useMutation({
    mutationFn: async () => {
      const serverNet = siteNetQ.data && typeof siteNetQ.data === 'object' ? siteNetQ.data : {}
      const res = await api.post<unknown>('system/setting/SiteNetwork', {
        ...serverNet,
        sentinel_fail_threshold: Math.max(1, failThreshold || 3),
        site_health_alert_enabled: healthAlertEnabled,
        site_message_enabled: siteMessageEnabled,
        site_message_interval: Math.min(1440, Math.max(5, siteMessageInterval || 30)),
      })
      const fail = getApiFailureMessage(res, '保存站点健康与消息推送配置失败，请稍后重试')
      if (fail) throw new Error(fail)
    },
    onSuccess: () => {
      toast.success('站点健康与消息推送配置已保存')
      void qc.invalidateQueries({ queryKey: ['system', 'setting', 'SiteNetwork'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '保存站点健康与消息推送配置失败，请稍后重试'),
  })

  const checkSiteMessagesMut = useMutation({
    mutationFn: async () => {
      const res = await api.post<{ success?: boolean; message?: string }>('site/messages/check', {})
      const fail = getApiFailureMessage(res, '巡检站点站内信失败，请稍后重试')
      if (fail) throw new Error(fail)
      return res
    },
    onSuccess: res => {
      toast.success(res?.message || '站点站内信巡检已完成')
      void invalidateSiteQueries(qc, 'statistic')
    },
    onError: err => toast.error(err instanceof Error ? err.message : '巡检站点站内信失败，请稍后重试'),
  })

  // 底部 UnsavedChangesBar 统一保存全部脏卡（合并单次 SiteNetwork 提交，避免并发覆写）
  const saveAllDirtyMut = useMutation({
    mutationFn: async () => {
      const serverNet = siteNetQ.data && typeof siteNetQ.data === 'object' ? siteNetQ.data : {}
      const tasks: Array<Promise<{ res: unknown; fallback: string }>> = []
      const nextNet: Record<string, unknown> = { ...serverNet }
      let needUpdateNet = false

      if (ccDirtyCount > 0) {
        tasks.push(
          api
            .post<unknown>('system/env', {
              COOKIECLOUD_ENABLE_LOCAL: ccEnableLocal,
              COOKIECLOUD_HOST: ccHost.trim(),
              COOKIECLOUD_KEY: ccKey.trim(),
              COOKIECLOUD_PASSWORD: ccPassword,
              COOKIECLOUD_INTERVAL: Math.max(5, ccInterval || 1440),
              COOKIECLOUD_ONLY_ON_INVALID: ccOnlyOnInvalid,
              USER_AGENT: globalUa.trim(),
            })
            .then(res => ({ res, fallback: '保存 CookieCloud 配置失败，请稍后重试' })),
        )
        nextNet.cookiecloud_enable_local = ccEnableLocal
        nextNet.cookiecloud_only_on_invalid = ccOnlyOnInvalid
        needUpdateNet = true
      }

      if (sentinelDirtyCount > 0) {
        nextNet.sentinel_fail_threshold = Math.max(1, failThreshold || 3)
        nextNet.site_health_alert_enabled = healthAlertEnabled
        nextNet.site_message_enabled = siteMessageEnabled
        nextNet.site_message_interval = Math.min(1440, Math.max(5, siteMessageInterval || 30))
        needUpdateNet = true
      }

      if (needUpdateNet) {
        tasks.push(
          api
            .post<unknown>('system/setting/SiteNetwork', nextNet)
            .then(res => ({ res, fallback: '保存站点网络保护配置失败，请稍后重试' })),
        )
      }

      const settled = await Promise.all(tasks)
      for (const item of settled) {
        const fail = getApiFailureMessage(item.res, item.fallback)
        if (fail) throw new Error(fail)
      }
    },
    onSuccess: () => {
      toast.success('站点配置已全部保存')
      void qc.invalidateQueries({ queryKey: ['system', 'env'] })
      void qc.invalidateQueries({ queryKey: ['system', 'setting', 'SiteNetwork'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '保存站点配置失败，请稍后重试'),
  })

  const resetCircuitMut = useMutation({
    mutationFn: async (domain?: string) => {
      const res = await api.post<unknown>('site/circuit/reset', domain ? { domain } : {})
      const fail = getApiFailureMessage(res, '解除站点熔断失败，请稍后重试')
      if (fail) throw new Error(fail)
    },
    onSuccess: (_, domain) => {
      toast.success(domain ? `已解除 ${domain} 熔断` : '已解除全部站点熔断')
      if (!domain) setResetAllConfirmOpen(false)
      void invalidateSiteQueries(qc, 'statistic')
    },
    onError: err => toast.error(err instanceof Error ? err.message : '解除站点熔断失败，请稍后重试'),
  })

  const circuitSites = stats.filter(s => s.circuit_open || (s.consecutive_fails || 0) > 0)
  const savingAny = saveCookieCloudMut.isPending || saveSentinelMut.isPending || saveAllDirtyMut.isPending

  return (
    <div className="space-y-4">
      {configLoadError && (
        <QueryErrorState
          title="加载站点配置失败"
          error={envQ.error || siteNetQ.error}
          onRetry={() => {
            if (envQ.isError) void envQ.refetch()
            if (siteNetQ.isError) void siteNetQ.refetch()
          }}
          retrying={envQ.isFetching || siteNetQ.isFetching}
        />
      )}

      {/* 行 1：宽屏 7:5 双列（左 CookieCloud 同步｜右站点认证） */}
      <div className="grid grid-cols-1 xl:grid-cols-12 gap-4 items-stretch">
        {/* Card 1: CookieCloud 同步 */}
        <section className="mp-setting-card overflow-hidden xl:col-span-7 flex flex-col">
          <header className="px-4 sm:px-[18px] py-2.5 border-b border-[var(--mp-hairline)] flex flex-wrap items-center justify-between gap-2">
            <div className="flex items-center gap-2 min-w-0">
              <KeyRound className="h-4 w-4 text-[var(--fg-secondary)] shrink-0" aria-hidden="true" />
              <h2 className="text-sm font-semibold text-[var(--fg-primary)]">CookieCloud 同步</h2>
              {ccDirtyCount > 0 && <Badge tone="warn">未保存</Badge>}
            </div>
            <div className="flex items-center gap-1.5 shrink-0">
              <Button size="sm" variant="secondary" loading={cookieCloudSyncing} onClick={onTriggerCookieCloudSync}>
                立即同步
              </Button>
              <Button
                size="sm"
                variant="secondary"
                disabled={savingAny || !dataReady}
                loading={saveCookieCloudMut.isPending}
                onClick={() => saveCookieCloudMut.mutate()}
              >
                <Save className="h-3.5 w-3.5" />
                保存
              </Button>
            </div>
          </header>

          <div className="p-4 space-y-4 flex-1">
            <div className="mp-switch-card flex items-center justify-between gap-3 min-h-[38px] px-3 py-1.5">
              <label
                htmlFor={`${formId}-cc-enable-local`}
                className="cursor-pointer select-none flex-1 min-w-0"
              >
                <span className="text-xs font-medium text-[var(--fg-primary)]">
                  启用内置本地 CookieCloud 服务
                </span>
                <span className="block text-xs text-[var(--fg-muted)] mt-0.5">
                  浏览器 CookieCloud 扩展可直接加密推送至本机
                </span>
              </label>
              <Switch
                id={`${formId}-cc-enable-local`}
                checked={ccEnableLocal}
                onCheckedChange={setCcEnableLocal}
              />
            </div>

            <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
              <div className="sm:col-span-2">
                <Label htmlFor={`${formId}-cc-host`}>
                  {ccEnableLocal ? '内置服务推送地址（填入浏览器扩展）' : '服务地址'}
                </Label>
                {ccEnableLocal ? (
                  <div className="relative">
                    <Input
                      id={`${formId}-cc-host`}
                      type="text"
                      readOnly
                      value={localCookieCloudEndpoint}
                      className="font-mono text-xs pr-8 mp-privacy"
                    />
                    <button
                      type="button"
                      title="复制内置服务地址"
                      aria-label="复制内置服务地址"
                      onClick={async () => {
                        const ok = await copyTextToClipboard(localCookieCloudEndpoint)
                        if (ok) toast.info('已复制内置 CookieCloud 服务地址')
                        else toast.error('复制服务地址失败，请手动选中复制')
                      }}
                      className={INLINE_COPY_BTN_CLS}
                    >
                      <Copy className="h-3.5 w-3.5" />
                    </button>
                  </div>
                ) : (
                  <div className="relative">
                    <Input
                      id={`${formId}-cc-host`}
                      type="text"
                      value={ccHost}
                      onChange={e => setCcHost(e.target.value)}
                      placeholder="https://cookiecloud.example.com"
                      className={cn('font-mono text-xs mp-privacy', ccHost && 'pr-8')}
                    />
                    {ccHost && (
                      <button
                        type="button"
                        title="复制服务地址"
                        aria-label="复制服务地址"
                        onClick={async () => {
                          const ok = await copyTextToClipboard(ccHost)
                          if (ok) toast.info('已复制服务地址')
                          else toast.error('复制服务地址失败，请手动选中复制')
                        }}
                        className={INLINE_COPY_BTN_CLS}
                      >
                        <Copy className="h-3.5 w-3.5" />
                      </button>
                    )}
                  </div>
                )}
              </div>
              <div>
                <Label htmlFor={`${formId}-cc-key`}>用户 Key (UUID)</Label>
                <div className="relative">
                  <Input
                    id={`${formId}-cc-key`}
                    type="text"
                    value={ccKey}
                    onChange={e => setCcKey(e.target.value)}
                    placeholder="CookieCloud UUID"
                    className={cn('font-mono text-xs mp-privacy', ccKey && 'pr-8')}
                  />
                  {ccKey && (
                    <button
                      type="button"
                      title="复制用户 Key"
                      aria-label="复制用户 Key"
                      onClick={async () => {
                        const ok = await copyTextToClipboard(ccKey)
                        if (ok) toast.info('已复制用户 Key')
                        else toast.error('复制用户 Key 失败，请手动选中复制')
                      }}
                      className={INLINE_COPY_BTN_CLS}
                    >
                      <Copy className="h-3.5 w-3.5" />
                    </button>
                  )}
                </div>
              </div>
              <div>
                <Label htmlFor={`${formId}-cc-password`}>端对端密码</Label>
                <div className="relative">
                  <Input
                    id={`${formId}-cc-password`}
                    type="text"
                    value={ccPassword}
                    onChange={e => setCcPassword(e.target.value)}
                    placeholder="端对端加密密码"
                    className={cn('font-mono text-xs mp-privacy', ccPassword && 'pr-8')}
                  />
                  {ccPassword && (
                    <button
                      type="button"
                      title="复制端对端密码"
                      aria-label="复制端对端密码"
                      onClick={async () => {
                        const ok = await copyTextToClipboard(ccPassword)
                        if (ok) toast.info('已复制端对端密码')
                        else toast.error('复制端对端密码失败，请手动选中复制')
                      }}
                      className={INLINE_COPY_BTN_CLS}
                    >
                      <Copy className="h-3.5 w-3.5" />
                    </button>
                  )}
                </div>
              </div>
              <div>
                <Label htmlFor={`${formId}-cc-interval`}>同步间隔</Label>
                <NumberInput id={`${formId}-cc-interval`} min={5} unit="分钟" value={ccInterval} onValueChange={setCcInterval} />
              </div>
              <div>
                <Label htmlFor={`${formId}-global-ua`}>全局 User-Agent</Label>
                <Input
                  id={`${formId}-global-ua`}
                  value={globalUa}
                  onChange={e => setGlobalUa(e.target.value)}
                  placeholder="Mozilla/5.0 ..."
                  className="font-mono text-xs"
                />
              </div>
            </div>

            <div>
              <div className="mp-switch-card flex items-center justify-between min-h-[38px] px-3.5">
                <label
                  htmlFor={`${formId}-cc-only-invalid`}
                  className="text-xs font-medium text-[var(--fg-primary)] cursor-pointer select-none flex-1"
                >
                  仅在 Cookie 失效时同步覆盖
                </label>
                <Switch
                  id={`${formId}-cc-only-invalid`}
                  checked={ccOnlyOnInvalid}
                  onCheckedChange={setCcOnlyOnInvalid}
                />
              </div>
            </div>
          </div>
        </section>

        {/* Card 2: 站点认证 */}
        <section
          id="site-auth"
          ref={siteAuthSectionRef}
          className="mp-setting-card overflow-hidden xl:col-span-5 flex flex-col scroll-mt-20"
        >
          <header className="px-4 sm:px-[18px] py-2.5 border-b border-[var(--mp-hairline)] flex flex-wrap items-center justify-between gap-2">
            <div className="flex items-center gap-2 min-w-0">
              <ShieldCheck className="h-4 w-4 text-[var(--fg-secondary)] shrink-0" aria-hidden="true" />
              <div className="min-w-0">
                <div className="flex items-center gap-2 flex-wrap">
                  <h2 className="text-sm font-semibold text-[var(--fg-primary)]">站点认证</h2>
                  <Badge tone={siteAuthQ.data?.authenticated ? 'ok' : 'warn'}>
                    {siteAuthQ.data?.authenticated ? `Lv.${siteAuthQ.data.auth_level} 已认证` : '未认证'}
                  </Badge>
                  {siteAuthQ.data?.in_grace_period && <Badge tone="warn">离线宽限中</Badge>}
                </div>
                {siteAuthQ.data?.primary_site && (
                  <div className="mp-text-ui text-[var(--fg-muted)] tabular-nums mt-0.5 truncate">
                    <span className="mp-privacy">{siteAuthQ.data.primary_site}</span>
                    {siteAuthQ.data.last_verified_at ? ` · ${formatRelativeTime(siteAuthQ.data.last_verified_at)}` : ''}
                  </div>
                )}
              </div>
            </div>
          </header>

          <div className="p-[18px] space-y-4 flex-1">
            {siteAuthQ.data && !siteAuthQ.data.authenticated && (
              <InlineNote tone="warn">
                尚未完成站点认证，请任选下方支持的认证站点并填写对应凭据，验证通过后即可解锁私有站点管理、资源搜索与自动订阅功能。
              </InlineNote>
            )}
            <SiteAuthForm
              initialStatus={siteAuthQ.data ?? null}
              fetchOnMount={false}
              showReverifyAction
              submitLabel="提交认证"
              submitVariant={!isDirty ? 'primary' : 'secondary'}
            />
          </div>
        </section>
      </div>

      {/* 行 2：健康与熔断保护（左阈值配置｜右异常熔断列表） */}
      <section className="mp-setting-card overflow-hidden">
        <header className="px-4 sm:px-[18px] py-2.5 border-b border-[var(--mp-hairline)] flex flex-wrap items-center justify-between gap-2">
          <div className="flex items-center gap-2 min-w-0 flex-wrap">
            <ShieldAlert className="h-4 w-4 text-[var(--fg-secondary)] shrink-0" aria-hidden="true" />
            <h2 className="text-sm font-semibold text-[var(--fg-primary)]">健康熔断与站点推送</h2>
            <Badge tone={circuitSites.length > 0 ? 'err' : 'ok'}>
              {circuitSites.length > 0 ? `${circuitSites.length} 异常` : '全部正常'}
            </Badge>
            {sentinelDirtyCount > 0 && <Badge tone="warn">未保存</Badge>}
          </div>
          <div className="flex items-center gap-2 shrink-0 flex-wrap">
            <Button
              size="sm"
              variant="secondary"
              disabled={checkSiteMessagesMut.isPending}
              loading={checkSiteMessagesMut.isPending}
              onClick={() => checkSiteMessagesMut.mutate()}
            >
              <Mail className="h-3.5 w-3.5" />
              巡检站内信
            </Button>
            <Button
              size="sm"
              variant="secondary"
              disabled={circuitSites.length === 0 || resetCircuitMut.isPending}
              onClick={() => setResetAllConfirmOpen(true)}
            >
              <RotateCcw className="h-3.5 w-3.5" />
              全部解除
            </Button>
            <Button
              size="sm"
              variant="secondary"
              disabled={savingAny || !dataReady}
              loading={saveSentinelMut.isPending}
              onClick={() => saveSentinelMut.mutate()}
            >
              <Save className="h-3.5 w-3.5" />
              保存
            </Button>
          </div>
        </header>

        <div className="p-[18px] space-y-4">
          <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-4 items-end">
            <div>
              <Label htmlFor={`${formId}-fail-threshold`}>连续失败熔断阈值</Label>
              <NumberInput
                id={`${formId}-fail-threshold`}
                min={1}
                max={20}
                unit="次"
                value={failThreshold}
                onValueChange={setFailThreshold}
              />
            </div>

            <div className="mp-switch-card flex items-center justify-between h-8.5">
              <label
                htmlFor={`${formId}-health-alert`}
                className="text-xs font-medium text-[var(--fg-primary)] cursor-pointer select-none flex-1"
              >
                站点异常告警推送
              </label>
              <Switch
                id={`${formId}-health-alert`}
                checked={healthAlertEnabled}
                onCheckedChange={setHealthAlertEnabled}
              />
            </div>

            <div className="mp-switch-card flex items-center justify-between h-8.5">
              <label
                htmlFor={`${formId}-site-msg`}
                className="text-xs font-medium text-[var(--fg-primary)] cursor-pointer select-none flex-1"
              >
                站内信定时巡检推送
              </label>
              <Switch
                id={`${formId}-site-msg`}
                checked={siteMessageEnabled}
                onCheckedChange={setSiteMessageEnabled}
              />
            </div>

            <div>
              <Label htmlFor={`${formId}-site-msg-interval`}>站内信巡检间隔</Label>
              <NumberInput
                id={`${formId}-site-msg-interval`}
                min={5}
                max={1440}
                unit="分钟"
                disabled={!siteMessageEnabled}
                value={siteMessageInterval}
                onValueChange={setSiteMessageInterval}
              />
            </div>
          </div>

          {circuitSites.length === 0 ? (
            <div className="mp-well h-8.5 px-3.5 flex items-center text-xs text-[var(--fg-muted)]">
              当前无异常或熔断站点，全部启用站运行健康
            </div>
          ) : (
            <div className="mp-well divide-y divide-[var(--mp-hairline)] overflow-hidden max-h-[260px] overflow-y-auto">
              {circuitSites.map(st => (
                <div key={st.domain} className="px-3.5 py-2.5 flex items-center justify-between gap-3 text-xs">
                  <div className="min-w-0">
                    <div className="flex items-center gap-2 flex-wrap">
                      <span className="font-mono font-medium text-[var(--fg-primary)] mp-privacy">{st.domain}</span>
                      {st.circuit_open && <Badge tone="err">熔断中</Badge>}
                      <span className="text-[var(--fg-muted)] tabular-nums">连续失败 {st.consecutive_fails ?? 0} 次</span>
                    </div>
                    {st.last_error && (
                      <div className="mt-0.5 text-xs text-[var(--status-err)] truncate mp-privacy">
                        {st.last_error}
                      </div>
                    )}
                  </div>
                  <Button
                    size="xs"
                    variant="secondary"
                    loading={resetCircuitMut.isPending && resetCircuitMut.variables === st.domain}
                    onClick={() => resetCircuitMut.mutate(st.domain)}
                    className="mp-touch-target shrink-0"
                  >
                    解除
                  </Button>
                </div>
              ))}
            </div>
          )}
        </div>
      </section>

      {/* 吸底未保存更改条（唯一 primary 主保存按钮） */}
      <UnsavedChangesBar
        visible={isDirty && !configLoadError}
        count={totalDirtyCount}
        saving={savingAny}
        onSave={() => saveAllDirtyMut.mutate()}
        onDiscard={handleDiscardAll}
      />

      {/* 路由 / 切 Tab 未保存护栏弹窗 */}
      {guardDialog}

      {/* 「全部解除」熔断二次确认 */}
      <ConfirmDialog
        open={resetAllConfirmOpen}
        onOpenChange={setResetAllConfirmOpen}
        title="解除全部站点熔断？"
        description={`将清空当前 ${circuitSites.length} 个异常/熔断站点的连续失败计数与熔断保护锁，站点会立即恢复参与搜索与订阅。`}
        confirmText="解除熔断"
        cancelText="取消"
        tone="danger"
        loading={resetCircuitMut.isPending}
        onConfirm={() => resetCircuitMut.mutate(undefined)}
      />
    </div>
  )
}
