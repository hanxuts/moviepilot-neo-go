import { useCallback, useEffect, useId, useMemo, useRef, useState } from 'react'
import { useLocation, useNavigate, useSearchParams } from 'react-router-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ArrowRight,
  Check,
  ChevronDown,
  ChevronRight,
  Cloud,
  Cookie,
  Copy,
  FileCode2,
  FolderOpen,
  FolderTree,
  HardDrive,
  KeyRound,
  Link2,
  Power,
  QrCode,
  RefreshCw,
  ScrollText,
  Settings,
  ShieldAlert,
  ShieldCheck,
  Square,
  Trash2,
  Upload,
  X,
  Zap,
} from 'lucide-react'
import {
  Badge,
  Button,
  Checkbox,
  Collapsible,
  DangerConfirmDialog,
  EmptyState,
  HeaderTab,
  Input,
  Label,
  NumberInput,
  ProgressBar,
  QueryErrorState,
  Select,
  Skeleton,
  StatusDot,
  Switch,
  Textarea,
  UnsavedChangesBar,
  Well,
  cn,
  formatBytes,
  formatTimeMs,
  toast,
  useUnsavedGuard,
} from '@/design-system'
import { api } from '@/lib/api/client'
import { copyTextToClipboard } from '@/lib/clipboard'
import { formatCloudChannelLabel, formatTransferStateLabel } from '@/lib/displayLabels'
import { formatPercentSafe, normalizeNeoWarpMetrics, type RawNeoWarpMetrics } from '@/lib/formatMetrics'
import { resolveCloud115AvatarUrl } from '@/lib/mediaImage'
import type {
  Cloud139StatusInfo,
  CloudGuardStatus,
  EmbyDeleteConfirmItem,
  OfflineTaskTrack,
  ShareTreeNode,
} from '@/lib/api/types'
import { useUIStore } from '@/stores/uiStore'
import {
  COOKIE_APP_SHORT_LABELS,
  Cloud115QrModal,
  extractCloud115CredentialMeta,
  type Cloud115ChannelStatusSnapshot,
  type Cloud115QrMode,
} from '@/features/settings/Cloud115QrPanel'
import { StrmManagementTab } from './StrmManagementTab'
import { SyncDeleteTab } from './SyncDeleteTab'
import { StoragePathPickerDialog, type PathPickerPreset } from '@/features/files/StoragePathPickerDialog'

const SHARE_TARGET_PATH_STORAGE_KEY = 'mp-neo-cloud115-share-target-path'

function loadStoredShareTargetPath(): string {
  try {
    if (typeof window === 'undefined' || typeof window.localStorage?.getItem !== 'function') return ''
    const raw = (window.localStorage.getItem(SHARE_TARGET_PATH_STORAGE_KEY) || '').trim()
    return raw && raw !== '/' ? raw : ''
  } catch {
    return ''
  }
}

function saveStoredShareTargetPath(path: string): void {
  try {
    if (typeof window === 'undefined' || typeof window.localStorage?.setItem !== 'function') return
    if (path && path !== '/') {
      window.localStorage.setItem(SHARE_TARGET_PATH_STORAGE_KEY, path)
    }
  } catch {
    // 忽略存储不可用错误
  }
}

type CloudTabId = 'cloud115' | 'strm' | 'neowarp' | 'sync-delete' | 'settings'

interface ApiWriteResult {
  success?: boolean
  message?: string
}

interface RawCloudGuardStatus extends CloudGuardStatus {
  tripped?: boolean
  reason?: string
  cooldown_end?: string
  frozen_p1_p2?: boolean
  openapi_cooling?: boolean
  openapi_tier?: number
  openapi_cooldown_end?: string
  openapi_reason?: string
  cookie_healthy?: boolean
  cookie_ready?: boolean
  cookie_expired?: boolean
  cookie_auth_error?: string
}

interface Cloud115RateForm {
  channel_priority: 'cookie_first' | 'openapi_first' | 'openapi_only' | 'cookie_only'
  api_qps: number
  downurl_qps: number
  cloudguard_cooldown_min: number
  multi_playback: boolean
  multi_playback_temp_dir: string
  multi_playback_delete_delay: number
}

interface Cloud115UploadPolicyForm {
  non_rapid_strategy: 'direct' | 'delay_then_upload' | 'rapid_only'
  check_instant_upload: boolean
  delay_upload_seconds: number
  instant_check_interval: number
  instant_check_count: number
  small_file_threshold_mb: number
  pre_upload_local_strm: boolean
  max_upload_tasks: number
  upload_retry_count: number
  upload_retry_interval: number
}

interface NeoWarpConfigForm {
  port: number
  server_type: 'emby' | 'jellyfin' | 'ugreen'
  upstream_server: string
  upstream_url: string
  upstream_insecure_skip_verify: boolean
  ip_bucket_mode: 'server_egress' | 'client_ip'
  lead_seconds: number
  ua_mode: 'off' | 'whitelist' | 'blacklist'
  ua_list: string
  disable_strm_transcode: boolean
  block_ffprobe: boolean
  web_cors_patch: boolean
  detail_preheat: boolean
  subtitle_srt_to_ass: boolean
}

interface StrmPolicyForm {
  strm_output_dir: string
  strm_url_template: string
  lifeevent_interval_sec: number
  audit_12libs_cron: string
  strm_follow_subtitles: boolean
}

interface MediaServerBrief {
  name?: string
  type?: string
  config?: { host?: string }
}

const DEFAULT_NEOWARP_FORM: NeoWarpConfigForm = {
  port: 8097,
  server_type: 'emby',
  upstream_server: 'Emby',
  upstream_url: '',
  upstream_insecure_skip_verify: false,
  ip_bucket_mode: 'server_egress',
  lead_seconds: 180,
  ua_mode: 'off',
  ua_list: 'Infuse,VidHub,SenPlayer,Emby',
  disable_strm_transcode: true,
  block_ffprobe: true,
  web_cors_patch: true,
  detail_preheat: true,
  subtitle_srt_to_ass: true,
}

// STRM 预设与可用变量标签（参照 Muvyo STRM 格式规范）
const STRM_TEMPLATE_PRESETS = [
  {
    id: 'minimal',
    label: '极简直读（推荐）',
    desc: '省略冗余 path 与 storage，直接保留完整可读文件名',
    template: '',
  },
  {
    id: 'explicit_minimal',
    label: '显式极简模板',
    desc: '显式固定 URL 结构，便于直观查阅或按需微调参数',
    template: '{{redirect_base}}/{{filename}}?pick_code={{pick_code}}&sig={{sig}}',
  },
  {
    id: 'full_compat',
    label: '全参数兼容',
    desc: '额外附带 storage 与相对 path 兜底参数',
    template: '{{redirect_base}}/{{filename}}?storage={{storage}}&pick_code={{pick_code}}&path={{path}}&sig={{sig}}',
  },
] as const

const STRM_TEMPLATE_TOKENS = [
  { token: '{{redirect_base}}', label: '反代基址' },
  { token: '{{filename}}', label: '可读文件名' },
  { token: '{{raw_filename}}', label: '原始文件名' },
  { token: '{{pick_code}}', label: '提取码' },
  { token: '{{file_id}}', label: '文件ID(139)' },
  { token: '{{sig}}', label: 'HMAC签名' },
  { token: '{{storage}}', label: '存储标识' },
  { token: '{{path}}', label: '相对路径' },
  { token: '{{share_code}}', label: '分享码' },
] as const

const DEFAULT_STRM_POLICY: StrmPolicyForm = {
  strm_output_dir: '/media/strm',
  strm_url_template: '',
  lifeevent_interval_sec: 120,
  audit_12libs_cron: '0 4 * * *',
  strm_follow_subtitles: true,
}

const DEFAULT_RATE_FORM: Cloud115RateForm = {
  channel_priority: 'cookie_first',
  api_qps: 2.5,
  downurl_qps: 1,
  cloudguard_cooldown_min: 30,
  multi_playback: true,
  multi_playback_temp_dir: '/TempStream',
  multi_playback_delete_delay: 0,
}

const DEFAULT_UPLOAD_POLICY: Cloud115UploadPolicyForm = {
  non_rapid_strategy: 'direct',
  check_instant_upload: true,
  delay_upload_seconds: 3600,
  instant_check_interval: 300,
  instant_check_count: 3,
  small_file_threshold_mb: 100,
  pre_upload_local_strm: false,
  max_upload_tasks: 2,
  upload_retry_count: 3,
  upload_retry_interval: 60,
}

function unwrapSettingValue(res: unknown): any {
  if (!res || typeof res !== 'object') return null
  const obj = res as Record<string, any>
  if (obj.data && typeof obj.data === 'object' && 'value' in obj.data) return obj.data.value
  if ('value' in obj) return obj.value
  return obj.data ?? null
}

function normalizePriority(raw?: unknown): Cloud115RateForm['channel_priority'] {
  const s = String(raw || '')
    .trim()
    .toLowerCase()
  if (s === 'openapi_first' || s === 'openapi_only' || s === 'cookie_only') return s
  return 'cookie_first'
}

function parseTabParam(raw?: string | null): CloudTabId | null {
  const s = String(raw || '')
    .trim()
    .toLowerCase()
  if (!s) return null
  if (s === 'strm') return 'strm'
  if (s === 'neowarp' || s === '302') return 'neowarp'
  if (s === 'sync-delete' || s === 'delete-confirm') return 'sync-delete'
  if (s === 'settings' || s === '115-settings' || s === 'config' || s === 'auth') return 'settings'
  if (s === 'cloud115' || s === '115') return 'cloud115'
  return null
}

function resolveTabFromUrl(searchParams: URLSearchParams, hash: string): CloudTabId {
  const fromQuery = parseTabParam(searchParams.get('tab'))
  if (fromQuery) return fromQuery
  const cleanedHash = hash.replace(/^#/, '').trim()
  if (cleanedHash) {
    if (cleanedHash.startsWith('tab=')) {
      const fromHashQuery = parseTabParam(cleanedHash.slice(4))
      if (fromHashQuery) return fromHashQuery
    }
    const fromHash = parseTabParam(cleanedHash)
    if (fromHash) return fromHash
  }
  return 'cloud115'
}

function formatCooldownEnd(raw?: string | null): string {
  if (!raw) return ''
  const ts = Date.parse(raw)
  if (Number.isNaN(ts) || ts <= 0) return ''
  const d = new Date(ts)
  if (d.getFullYear() <= 1970) return ''
  const pad = (n: number) => String(n).padStart(2, '0')
  return `${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`
}

function getApiFailureMessage(res: unknown, fallback: string): string | null {
  if (res && typeof res === 'object' && (res as ApiWriteResult).success === false) {
    const msg = (res as ApiWriteResult).message
    return typeof msg === 'string' && msg.trim() ? msg.trim() : fallback
  }
  return null
}

function formatActiveChannelBadge(raw?: string | null): string {
  const s = String(raw || '')
    .trim()
    .toLowerCase()
  if (!s || s === 'none') return '未连接通道'
  return formatCloudChannelLabel(s)
}

function countDiffKeys<T extends Record<string, any>>(a: T, b: T): number {
  let count = 0
  for (const k of Object.keys(a) as Array<keyof T>) {
    if (a[k] !== b[k]) count += 1
  }
  return count
}

const CLOUD_HERO_GRID_CLASS =
  'p-4 sm:px-5 sm:py-4 grid grid-cols-1 lg:grid-cols-[minmax(268px,1.05fr)_minmax(0,1.25fr)_196px_228px] xl:grid-cols-[minmax(296px,1.05fr)_minmax(0,1.25fr)_210px_236px] items-center gap-4 lg:gap-5'

export default function CloudWorkbenchPage() {
  const formId = useId()
  const queryClient = useQueryClient()
  const openLogModal = useUIStore(s => s.openLogModal)
  const location = useLocation()
  const navigate = useNavigate()
  const [searchParams] = useSearchParams()

  const activeTab = resolveTabFromUrl(searchParams, location.hash)

  const setActiveTab = (next: string) => {
    const p = new URLSearchParams(searchParams)
    if (next === 'cloud115') p.delete('tab')
    else p.set('tab', next)
    const qs = p.toString()
    navigate({ pathname: location.pathname, search: qs ? `?${qs}` : '', hash: '' }, { replace: true })
  }

  // 115 授权弹窗状态与头像加载失败回退
  const [avatarErr, setAvatarErr] = useState(false)
  const [qrModal, setQrModal] = useState<{ open: boolean; mode: Cloud115QrMode }>({
    open: false,
    mode: 'oauth',
  })
  const [confirmClearCookie, setConfirmClearCookie] = useState(false)
  const openQrModal = (mode: Cloud115QrMode) => setQrModal({ open: true, mode })

  useEffect(() => {
    setConfirmClearCookie(false)
  }, [activeTab])

  // 离线与分享表单状态
  const [offlineLinks, setOfflineLinks] = useState('')
  const [offlineSavePath, setOfflineSavePath] = useState('')
  const [offlineWpPathId, setOfflineWpPathId] = useState('')
  const [offlineTargetPickerOpen, setOfflineTargetPickerOpen] = useState(false)
  const [shareUrl, setShareUrl] = useState('')
  const [shareCode, setShareCode] = useState('')
  const [shareNodes, setShareNodes] = useState<ShareTreeNode[]>([])
  const [selectedShareIds, setSelectedShareIds] = useState<Record<string, boolean>>({})
  const [shareTargetPath, setShareTargetPath] = useState<string>(() => loadStoredShareTargetPath())
  const [shareTargetPickerOpen, setShareTargetPickerOpen] = useState(false)
  const [lastTransferredPath, setLastTransferredPath] = useState('')
  const [cleanOrphanOpen, setCleanOrphanOpen] = useState(false)
  const [stopWarpConfirmOpen, setStopWarpConfirmOpen] = useState(false)
  const [resetGuardConfirmOpen, setResetGuardConfirmOpen] = useState(false)
  const [syncDeleteDirtyCount, setSyncDeleteDirtyCount] = useState(0)

  // 115 速率防风控、秒传上传策略、Neo-Warp 反代参数与 STRM 同步策略表单状态及已保存基线
  const [rateForm, setRateForm] = useState<Cloud115RateForm>(DEFAULT_RATE_FORM)
  const [rateBaseline, setRateBaseline] = useState<Cloud115RateForm>(DEFAULT_RATE_FORM)
  const [uploadPolicy, setUploadPolicy] = useState<Cloud115UploadPolicyForm>(DEFAULT_UPLOAD_POLICY)
  const [uploadPolicyBaseline, setUploadPolicyBaseline] = useState<Cloud115UploadPolicyForm>(DEFAULT_UPLOAD_POLICY)
  const [neoWarpForm, setNeoWarpForm] = useState<NeoWarpConfigForm>(DEFAULT_NEOWARP_FORM)
  const [neoWarpBaseline, setNeoWarpBaseline] = useState<NeoWarpConfigForm>(DEFAULT_NEOWARP_FORM)
  const [neoWarpHydrated, setNeoWarpHydrated] = useState(false)
  const [strmPolicy, setStrmPolicy] = useState<StrmPolicyForm>(DEFAULT_STRM_POLICY)
  const [strmBaseline, setStrmBaseline] = useState<StrmPolicyForm>(DEFAULT_STRM_POLICY)
  const [strmOutputPickerOpen, setStrmOutputPickerOpen] = useState(false)
  const [rewriteConfirmOpen, setRewriteConfirmOpen] = useState(false)
  const [uploadAdvancedOpen, setUploadAdvancedOpen] = useState(false)
  // 参数设置 Tab 三个手风琴分区的展开态：仅「115 播放与请求限速」默认展开，其余两区默认折叠
  const [settingsOpenSections, setSettingsOpenSections] = useState<{
    rate: boolean
    strm: boolean
    upload: boolean
  }>({
    rate: true,
    strm: false,
    upload: false,
  })
  const toggleSettingsSection = (section: 'rate' | 'strm' | 'upload') => {
    setSettingsOpenSections(prev => ({ ...prev, [section]: !prev[section] }))
  }
  const [savingCombinedSettings, setSavingCombinedSettings] = useState(false)
  const privacyMode = useUIStore(s => s.privacyMode)

  // 表单水合守卫与最新服务端基线快照（防止后台 refetch 覆写未保存草稿）
  const rateHydratedRef = useRef(false)
  const strmHydratedRef = useRef(false)
  const neoWarpHydratedRef = useRef(false)
  const uploadHydratedRef = useRef(false)
  const latestRateServerRef = useRef<Cloud115RateForm | null>(null)
  const latestStrmServerRef = useRef<StrmPolicyForm | null>(null)
  const latestNeoWarpServerRef = useRef<NeoWarpConfigForm | null>(null)
  const latestUploadServerRef = useRef<Cloud115UploadPolicyForm | null>(null)
  const rateDirtyRef = useRef(0)
  const strmDirtyRef = useRef(0)
  const neoWarpDirtyRef = useRef(0)
  const uploadDirtyRef = useRef(0)

  // STRM 模板输入框 Ref（用于变量芯片在光标处精准插入）与存量转换中止控制器
  const strmTemplateInputRef = useRef<HTMLInputElement | null>(null)
  const rewriteAbortRef = useRef<AbortController | null>(null)

  useEffect(() => {
    return () => {
      rewriteAbortRef.current?.abort()
    }
  }, [])

  const guardQ = useQuery({
    queryKey: ['cloud', 'guard'],
    queryFn: async () => {
      const res = await api.get<RawCloudGuardStatus | { data?: RawCloudGuardStatus }>('cloud/guard')
      if (res && typeof res === 'object' && 'data' in res && res.data && typeof res.data === 'object') {
        return res.data
      }
      return res as RawCloudGuardStatus
    },
    refetchInterval: 10000,
  })

  const cloud139Q = useQuery({
    queryKey: ['cloud', '139', 'status'],
    queryFn: () => api.get<Cloud139StatusInfo>('cloud/139/status'),
    enabled: activeTab === 'cloud115',
    staleTime: 30_000,
    retry: false,
  })

  // 读取脱敏后的凭据元数据（仅提取 AppID 与已绑定 Cookie 客户端列表，不接触明文密钥）
  const credsQ = useQuery({
    queryKey: ['cloud', 'credentials'],
    queryFn: async () => {
      const [credsRes, storagesRes] = await Promise.all([
        api.get('system/setting/Cloud115Credentials').catch(() => null),
        api.get('system/setting/Storages').catch(() => null),
      ])
      return extractCloud115CredentialMeta(unwrapSettingValue(credsRes), unwrapSettingValue(storagesRes))
    },
    enabled: activeTab === 'cloud115' || activeTab === 'settings',
  })

  // 读取 115 速率与防风控配置（直连 system/setting/U115StrmConfig + Cloud115Config + system/env）
  const rateConfigQ = useQuery({
    queryKey: ['cloud', 'u115-rate-config'],
    queryFn: async () => {
      const [strmCfgRes, envRes, cloudCfgRes, strmOverviewRes] = await Promise.all([
        api.get('system/setting/U115StrmConfig'),
        api.get<Record<string, any>>('system/env').catch(() => null),
        api.get('system/setting/Cloud115Config').catch(() => null),
        api
          .get<{
            data?: { config?: { strm_output_dir?: string }; sample_strm_url?: string; total_strm?: number }
            config?: { strm_output_dir?: string }
            sample_strm_url?: string
            total_strm?: number
          }>('cloud/strm/overview')
          .catch(() => null),
      ])
      const effectiveStrmRoot = String(
        strmOverviewRes?.data?.config?.strm_output_dir || strmOverviewRes?.config?.strm_output_dir || '',
      ).trim()
      const overviewSampleUrl = String(
        strmOverviewRes?.data?.sample_strm_url || strmOverviewRes?.sample_strm_url || '',
      )
      const overviewTotalStrm = Number(
        strmOverviewRes?.data?.total_strm ?? strmOverviewRes?.total_strm ?? 0,
      ) || 0
      const env =
        envRes && typeof envRes === 'object' && 'data' in envRes && envRes.data && typeof envRes.data === 'object'
          ? (envRes.data as Record<string, any>)
          : envRes && typeof envRes === 'object'
            ? (envRes as Record<string, any>)
            : {}
      const rawStrm = unwrapSettingValue(strmCfgRes)
      const rawCloud = unwrapSettingValue(cloudCfgRes)
      const u115StrmObj = rawStrm && typeof rawStrm === 'object' && !Array.isArray(rawStrm) ? rawStrm : {}
      const mergedObj = {
        ...(rawCloud && typeof rawCloud === 'object' && !Array.isArray(rawCloud) ? rawCloud : {}),
        ...u115StrmObj,
      }
      const envLookup = (k: string) => env[k] ?? env[k.toUpperCase()] ?? env[k.toLowerCase()]
      const rawPriority =
        mergedObj.channel_priority ||
        mergedObj.u115_channel_priority ||
        envLookup('U115_AUTH_MODE') ||
        DEFAULT_RATE_FORM.channel_priority
      const rawApiQps = Number(mergedObj.api_qps ?? mergedObj.u115_api_qps ?? envLookup('U115_QPS_LIMIT'))
      const rawDownQps = Number(mergedObj.downurl_qps ?? mergedObj.u115_downurl_qps ?? envLookup('U115_DOWNURL_QPS'))
      const rawCooldown = Number(mergedObj.cloudguard_cooldown_min)
      const rawMultiPlayback =
        typeof mergedObj.multi_playback === 'boolean'
          ? mergedObj.multi_playback
          : DEFAULT_RATE_FORM.multi_playback
      const rawMultiTempDir = String(mergedObj.multi_playback_temp_dir || '').trim() || DEFAULT_RATE_FORM.multi_playback_temp_dir
      const rawMultiDelay = Number(mergedObj.multi_playback_delete_delay)

      return {
        rawU115StrmConfig: u115StrmObj as Record<string, any>,
        overviewSampleUrl,
        overviewTotalStrm,
        form: {
          channel_priority: normalizePriority(rawPriority),
          api_qps: Number.isFinite(rawApiQps) && rawApiQps > 0 ? rawApiQps : DEFAULT_RATE_FORM.api_qps,
          downurl_qps: Number.isFinite(rawDownQps) && rawDownQps > 0 ? rawDownQps : DEFAULT_RATE_FORM.downurl_qps,
          cloudguard_cooldown_min:
            Number.isFinite(rawCooldown) && rawCooldown > 0 ? rawCooldown : DEFAULT_RATE_FORM.cloudguard_cooldown_min,
          multi_playback: rawMultiPlayback,
          multi_playback_temp_dir: rawMultiTempDir,
          multi_playback_delete_delay:
            Number.isFinite(rawMultiDelay) && rawMultiDelay >= 0
              ? Math.min(1440, Math.floor(rawMultiDelay))
              : DEFAULT_RATE_FORM.multi_playback_delete_delay,
        } satisfies Cloud115RateForm,
        strmPolicy: {
          strm_output_dir: String(
            u115StrmObj.strm_output_dir ||
              u115StrmObj.dir_strm_output ||
              effectiveStrmRoot ||
              DEFAULT_STRM_POLICY.strm_output_dir,
          ),
          strm_url_template: String(u115StrmObj.strm_url_template || u115StrmObj.dir_strm_template || ''),
          lifeevent_interval_sec:
            Number.isFinite(Number(u115StrmObj.lifeevent_interval_sec)) && Number(u115StrmObj.lifeevent_interval_sec) >= 30
              ? Number(u115StrmObj.lifeevent_interval_sec)
              : DEFAULT_STRM_POLICY.lifeevent_interval_sec,
          audit_12libs_cron: String(u115StrmObj.audit_12libs_cron || DEFAULT_STRM_POLICY.audit_12libs_cron),
          strm_follow_subtitles:
            typeof u115StrmObj.strm_follow_subtitles === 'boolean'
              ? u115StrmObj.strm_follow_subtitles
              : DEFAULT_STRM_POLICY.strm_follow_subtitles,
        } satisfies StrmPolicyForm,
      }
    },
    enabled: activeTab === 'settings',
  })

  useEffect(() => {
    if (rateConfigQ.data?.form) {
      latestRateServerRef.current = rateConfigQ.data.form
      if (rateDirtyRef.current === 0) {
        setRateForm(rateConfigQ.data.form)
        setRateBaseline(rateConfigQ.data.form)
        rateHydratedRef.current = true
      }
    }
    if (rateConfigQ.data?.strmPolicy) {
      latestStrmServerRef.current = rateConfigQ.data.strmPolicy
      if (strmDirtyRef.current === 0) {
        setStrmPolicy(rateConfigQ.data.strmPolicy)
        setStrmBaseline(rateConfigQ.data.strmPolicy)
        strmHydratedRef.current = true
      }
    }
  }, [rateConfigQ.data])

  // 读取 Neo-Warp 302 反代参数与上游 Emby/Jellyfin 列表
  const neoWarpConfigQ = useQuery({
    queryKey: ['mediaproxy', 'config-workbench'],
    queryFn: async () => {
      const [mpRes, msRes, envRes] = await Promise.all([
        api.get('mediaproxy/config', { reveal: '1' }),
        api.get('system/setting/MediaServers').catch(() => null),
        api.get<Record<string, any>>('system/env').catch(() => null),
      ])
      const mp = unwrapSettingValue(mpRes) as Record<string, any> | null
      const rawMs = unwrapSettingValue(msRes)
      const servers: MediaServerBrief[] = Array.isArray(rawMs)
        ? rawMs.filter(
            (s: any) => s && ['emby', 'jellyfin', 'ugreen'].includes(String(s.type || '').trim().toLowerCase()),
          )
        : []
      const env =
        envRes && typeof envRes === 'object' && 'data' in envRes && envRes.data && typeof envRes.data === 'object'
          ? (envRes.data as Record<string, any>)
          : envRes && typeof envRes === 'object'
            ? (envRes as Record<string, any>)
            : {}

      let port = DEFAULT_NEOWARP_FORM.port
      if (mp && typeof mp.listen_addr === 'string' && mp.listen_addr.includes(':')) {
        const parsed = Number(mp.listen_addr.split(':').pop())
        if (Number.isFinite(parsed) && parsed > 0) port = parsed
      } else if (mp && Number.isFinite(Number(mp.listen_port)) && Number(mp.listen_port) > 0) {
        port = Number(mp.listen_port)
      } else if (Number.isFinite(Number(env.NEOWARP_PORT)) && Number(env.NEOWARP_PORT) > 0) {
        port = Number(env.NEOWARP_PORT)
      }

      const rawType = String(mp?.server_type || servers[0]?.type || 'emby').toLowerCase()
      const serverType: 'emby' | 'jellyfin' | 'ugreen' =
        rawType === 'jellyfin' ? 'jellyfin' : rawType === 'ugreen' ? 'ugreen' : 'emby'
      const rawBucket = String(mp?.ip_bucket_mode || '').trim().toLowerCase()
      const ipBucket: 'server_egress' | 'client_ip' = rawBucket === 'client_ip' ? 'client_ip' : 'server_egress'
      const rawUaMode = String(mp?.client_filter_mode || '').trim().toLowerCase()
      const uaMode: 'off' | 'whitelist' | 'blacklist' =
        rawUaMode === 'whitelist' || rawUaMode === 'blacklist' ? rawUaMode : 'off'
      const leadRaw = Number(mp?.prewarm_lead_seconds ?? mp?.preheat_lead_seconds)

      return {
        servers,
        rawConfig: mp,
        form: {
          port,
          server_type: serverType,
          upstream_server: String(mp?.server_name || servers[0]?.name || 'Emby'),
          upstream_url: String(mp?.upstream_url || servers[0]?.config?.host || ''),
          upstream_insecure_skip_verify: Boolean(mp?.upstream_insecure_skip_verify),
          ip_bucket_mode: ipBucket,
          lead_seconds: Number.isFinite(leadRaw) && leadRaw >= 30 ? leadRaw : DEFAULT_NEOWARP_FORM.lead_seconds,
          ua_mode: uaMode,
          ua_list: Array.isArray(mp?.client_filter_patterns) && mp.client_filter_patterns.length > 0
            ? mp.client_filter_patterns.join(',')
            : DEFAULT_NEOWARP_FORM.ua_list,
          disable_strm_transcode:
            typeof mp?.disable_transcode_for_strm === 'boolean'
              ? mp.disable_transcode_for_strm
              : DEFAULT_NEOWARP_FORM.disable_strm_transcode,
          block_ffprobe:
            typeof mp?.block_ffprobe_on_hit === 'boolean'
              ? mp.block_ffprobe_on_hit
              : DEFAULT_NEOWARP_FORM.block_ffprobe,
          web_cors_patch:
            typeof mp?.modify_base_html_player === 'boolean'
              ? mp.modify_base_html_player
              : DEFAULT_NEOWARP_FORM.web_cors_patch,
          detail_preheat:
            typeof mp?.prewarm_on_detail === 'boolean'
              ? mp.prewarm_on_detail
              : DEFAULT_NEOWARP_FORM.detail_preheat,
          subtitle_srt_to_ass:
            typeof mp?.enable_emby_srt_to_ass === 'boolean'
              ? mp.enable_emby_srt_to_ass
              : DEFAULT_NEOWARP_FORM.subtitle_srt_to_ass,
        } satisfies NeoWarpConfigForm,
      }
    },
    enabled: activeTab === 'neowarp',
  })

  useEffect(() => {
    if (neoWarpConfigQ.data?.form) {
      latestNeoWarpServerRef.current = neoWarpConfigQ.data.form
      if (neoWarpDirtyRef.current === 0) {
        setNeoWarpForm(neoWarpConfigQ.data.form)
        setNeoWarpBaseline(neoWarpConfigQ.data.form)
        neoWarpHydratedRef.current = true
        setNeoWarpHydrated(true)
      }
    }
  }, [neoWarpConfigQ.data])

  // 读取 115 秒传与上传策略（直连 GET cloud115/upload-policy）
  const uploadPolicyQ = useQuery({
    queryKey: ['cloud115', 'upload-policy'],
    queryFn: async () => {
      const res: any = await api.get('cloud115/upload-policy')
      return (res?.data || res || null) as Partial<Cloud115UploadPolicyForm> | null
    },
    enabled: activeTab === 'settings',
  })

  useEffect(() => {
    const d = uploadPolicyQ.data
    if (!d || typeof d !== 'object') return
    const merged: Cloud115UploadPolicyForm = {
      ...DEFAULT_UPLOAD_POLICY,
      non_rapid_strategy:
        d.non_rapid_strategy === 'delay_then_upload' || d.non_rapid_strategy === 'rapid_only'
          ? d.non_rapid_strategy
          : 'direct',
      check_instant_upload:
        typeof d.check_instant_upload === 'boolean' ? d.check_instant_upload : DEFAULT_UPLOAD_POLICY.check_instant_upload,
      delay_upload_seconds:
        typeof d.delay_upload_seconds === 'number' ? d.delay_upload_seconds : DEFAULT_UPLOAD_POLICY.delay_upload_seconds,
      instant_check_interval:
        typeof d.instant_check_interval === 'number' ? d.instant_check_interval : DEFAULT_UPLOAD_POLICY.instant_check_interval,
      instant_check_count:
        typeof d.instant_check_count === 'number' ? d.instant_check_count : DEFAULT_UPLOAD_POLICY.instant_check_count,
      small_file_threshold_mb:
        typeof d.small_file_threshold_mb === 'number' ? d.small_file_threshold_mb : DEFAULT_UPLOAD_POLICY.small_file_threshold_mb,
      pre_upload_local_strm:
        typeof d.pre_upload_local_strm === 'boolean' ? d.pre_upload_local_strm : DEFAULT_UPLOAD_POLICY.pre_upload_local_strm,
      max_upload_tasks: typeof d.max_upload_tasks === 'number' ? d.max_upload_tasks : DEFAULT_UPLOAD_POLICY.max_upload_tasks,
      upload_retry_count: typeof d.upload_retry_count === 'number' ? d.upload_retry_count : DEFAULT_UPLOAD_POLICY.upload_retry_count,
      upload_retry_interval:
        typeof d.upload_retry_interval === 'number' ? d.upload_retry_interval : DEFAULT_UPLOAD_POLICY.upload_retry_interval,
    }
    latestUploadServerRef.current = merged
    if (uploadDirtyRef.current === 0) {
      setUploadPolicy(merged)
      setUploadPolicyBaseline(merged)
      uploadHydratedRef.current = true
    }
  }, [uploadPolicyQ.data])

  const warpQ = useQuery({
    queryKey: ['mediaproxy', 'metrics'],
    queryFn: async () => normalizeNeoWarpMetrics(await api.get<RawNeoWarpMetrics>('mediaproxy/metrics')),
    refetchInterval: 10000,
  })

  const parseOfflineTasksPayload = (res: any): OfflineTaskTrack[] => {
    const list = Array.isArray(res)
      ? res
      : Array.isArray(res?.items)
        ? res.items
        : Array.isArray(res?.data)
          ? res.data
          : Array.isArray(res?.data?.items)
            ? res.data.items
            : []
    return list as OfflineTaskTrack[]
  }

  const offlineQ = useQuery({
    queryKey: ['cloud', 'offline'],
    queryFn: async () => parseOfflineTasksPayload(await api.get('cloud/offline/tasks')),
    enabled: activeTab === 'cloud115',
    refetchInterval: query => {
      if (activeTab !== 'cloud115') return false
      const items = query.state.data
      return Array.isArray(items) && items.some(t => t.transfer_state === 'pending') ? 15000 : false
    },
  })

  const deleteConfirmQ = useQuery({
    queryKey: ['cloud', 'emby-delete-confirm'],
    queryFn: async () => {
      const res: any = await api.get('cloud/emby-delete-confirm')
      const list = Array.isArray(res)
        ? res
        : Array.isArray(res?.items)
          ? res.items
          : Array.isArray(res?.data)
            ? res.data
            : Array.isArray(res?.data?.items)
              ? res.data.items
              : []
      return list as EmbyDeleteConfirmItem[]
    },
    refetchInterval: query => {
      const items = query.state.data
      return Array.isArray(items) && items.some(i => i.status === 'executing') ? 2500 : false
    },
  })

  // Mutations
  const invalidateCloud115CredentialQueries = useCallback(() => {
    void queryClient.invalidateQueries({ queryKey: ['cloud', 'guard'] })
    void queryClient.invalidateQueries({ queryKey: ['cloud', 'credentials'] })
    void queryClient.invalidateQueries({ queryKey: ['dashboard', 'storage'] })
    void queryClient.invalidateQueries({ queryKey: ['storage', 'usage', 'u115'] })
    void queryClient.invalidateQueries({ queryKey: ['system', 'settings-hydration'] })
  }, [queryClient])

  const clearCookieMut = useMutation({
    mutationFn: async () => {
      const res = await api.delete<ApiWriteResult>('cloud/auth/cookie')
      const errMsg = getApiFailureMessage(res, '删除 115 Cookie 失败')
      if (errMsg) throw new Error(errMsg)
      return res
    },
    onSuccess: res => {
      setConfirmClearCookie(false)
      toast.success(res?.message || '已清空 115 Cookie 凭证')
      invalidateCloud115CredentialQueries()
    },
    onError: err => toast.error(err instanceof Error ? err.message : '删除 115 Cookie 失败'),
  })

  const resetGuardMut = useMutation({
    mutationFn: () => api.post<ApiWriteResult>('cloud/guard/reset', {}),
    onSuccess: res => {
      const errMsg = getApiFailureMessage(res, '解除 115 冷却失败')
      if (errMsg) {
        toast.error(errMsg)
        return
      }
      setResetGuardConfirmOpen(false)
      toast.success(res?.message || '已解除 115 风控冷却')
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'guard'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '解除 115 冷却失败'),
  })

  const saveRateMut = useMutation({
    mutationFn: async () => {
      const snapshot: Cloud115RateForm = { ...rateForm }
      const apiQps = Math.max(0.5, Number(snapshot.api_qps) || DEFAULT_RATE_FORM.api_qps)
      const downurlQps = Math.max(0.5, Number(snapshot.downurl_qps) || DEFAULT_RATE_FORM.downurl_qps)
      const cooldownMin = Math.max(
        1,
        Number(snapshot.cloudguard_cooldown_min) || DEFAULT_RATE_FORM.cloudguard_cooldown_min,
      )
      const multiTempDir = snapshot.multi_playback_temp_dir.trim() || DEFAULT_RATE_FORM.multi_playback_temp_dir
      const multiDelay = Math.max(0, Math.min(1440, Math.floor(Number(snapshot.multi_playback_delete_delay) || 0)))
      const [cfgRes, envRes] = await Promise.all([
        api.post<ApiWriteResult>('system/setting/U115StrmConfig', {
          ...(rateConfigQ.data?.rawU115StrmConfig || {}),
          channel_priority: snapshot.channel_priority,
          api_qps: apiQps,
          downurl_qps: downurlQps,
          cloudguard_cooldown_min: cooldownMin,
          multi_playback: snapshot.multi_playback,
          multi_playback_temp_dir: multiTempDir,
          multi_playback_delete_delay: multiDelay,
        }),
        api.post<ApiWriteResult>('system/env', {
          U115_AUTH_MODE: snapshot.channel_priority,
          U115_QPS_LIMIT: apiQps,
          U115_DOWNURL_QPS: downurlQps,
        }),
      ])
      const err1 = getApiFailureMessage(cfgRes, '保存 115 速率配置失败')
      if (err1) throw new Error(err1)
      const err2 = getApiFailureMessage(envRes, '同步 115 速率环境变量失败')
      if (err2) throw new Error(err2)
      return snapshot
    },
    onSuccess: savedSnapshot => {
      setRateBaseline(savedSnapshot)
      latestRateServerRef.current = savedSnapshot
      toast.success('115 速率与风控参数已保存')
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'u115-rate-config'] })
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'guard'] })
      void queryClient.invalidateQueries({ queryKey: ['system', 'settings-hydration'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '保存 115 速率与风控配置失败'),
  })

  const saveUploadPolicyMut = useMutation({
    mutationFn: async () => {
      const snapshot: Cloud115UploadPolicyForm = { ...uploadPolicy }
      const res = await api.put<ApiWriteResult>('cloud115/upload-policy', snapshot)
      const errMsg = getApiFailureMessage(res, '保存 115 秒传与上传策略失败')
      if (errMsg) throw new Error(errMsg)
      return { res, snapshot }
    },
    onSuccess: ({ res, snapshot }) => {
      setUploadPolicyBaseline(snapshot)
      latestUploadServerRef.current = snapshot
      toast.success(res?.message || '115 秒传与上传策略已保存并生效')
      void queryClient.invalidateQueries({ queryKey: ['cloud115', 'upload-policy'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '保存 115 秒传与上传策略失败'),
  })

  const buildNeoWarpPayload = (form: NeoWarpConfigForm = neoWarpForm) => {
    const rawMp = neoWarpConfigQ.data?.rawConfig
    const preservedDefaultStorage =
      typeof rawMp?.default_storage === 'string' && rawMp.default_storage.trim()
        ? rawMp.default_storage.trim()
        : undefined
    const preservedPrewarmOnProgress =
      typeof rawMp?.prewarm_on_progress === 'boolean' ? rawMp.prewarm_on_progress : undefined
    return {
      listen_addr: `:${Number(form.port) || DEFAULT_NEOWARP_FORM.port}`,
      server_name: form.upstream_server || 'Emby',
      server_type:
        form.server_type === 'jellyfin'
          ? 'jellyfin'
          : form.server_type === 'ugreen'
            ? 'ugreen'
            : 'emby',
      upstream_url: form.upstream_url.trim(),
      upstream_insecure_skip_verify: Boolean(form.upstream_insecure_skip_verify),
      ...(preservedDefaultStorage !== undefined ? { default_storage: preservedDefaultStorage } : {}),
      block_ffprobe_on_hit: Boolean(form.block_ffprobe),
      disable_transcode_for_strm: Boolean(form.disable_strm_transcode),
      ip_bucket_mode: form.ip_bucket_mode || 'server_egress',
      prewarm_on_detail: Boolean(form.detail_preheat),
      ...(preservedPrewarmOnProgress !== undefined ? { prewarm_on_progress: preservedPrewarmOnProgress } : {}),
      prewarm_lead_seconds: Math.max(30, Number(form.lead_seconds) || DEFAULT_NEOWARP_FORM.lead_seconds),
      modify_base_html_player: Boolean(form.web_cors_patch),
      enable_emby_srt_to_ass: Boolean(form.subtitle_srt_to_ass),
      client_filter_mode: form.ua_mode || 'off',
      client_filter_patterns: String(form.ua_list || '')
        .split(',')
        .map(s => s.trim())
        .filter(Boolean),
    }
  }

  const canStartNeoWarp = neoWarpConfigQ.isSuccess && !neoWarpConfigQ.isError && neoWarpHydrated

  const saveNeoWarpMut = useMutation({
    mutationFn: async () => {
      const snapshot: NeoWarpConfigForm = { ...neoWarpForm }
      const port = Number(snapshot.port) || DEFAULT_NEOWARP_FORM.port
      const [cfgRes, envRes] = await Promise.all([
        api.post<ApiWriteResult>('mediaproxy/config', buildNeoWarpPayload(snapshot)),
        api.post<ApiWriteResult>('system/env', { NEOWARP_PORT: port }),
      ])
      const err1 = getApiFailureMessage(cfgRes, '保存 Neo-Warp 302 反代配置失败')
      if (err1) throw new Error(err1)
      const err2 = getApiFailureMessage(envRes, '同步反代端口环境变量失败')
      if (err2) throw new Error(err2)
      return snapshot
    },
    onSuccess: savedSnapshot => {
      setNeoWarpBaseline(savedSnapshot)
      latestNeoWarpServerRef.current = savedSnapshot
      toast.success('Neo-Warp 302 反代配置已保存')
      void queryClient.invalidateQueries({ queryKey: ['mediaproxy'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '保存 Neo-Warp 302 反代配置失败'),
  })

  const [strmDraftPreview, setStrmDraftPreview] = useState('')
  const [strmRewriteResult, setStrmRewriteResult] = useState<{
    total: number
    updated: number
    unchanged: number
    skipped_missing: number
    failed: number
    duration_ms: number
  } | null>(null)
  // 仅在设置 Tab 且用户编辑了与服务端生效值不同的模板草稿时才增量请求预览，
  // 避免在「STRM 管理」Tab 与 StrmManagementTab 双发或在「设置」Tab 与 rateConfigQ 双发 cloud/strm/overview
  const savedStrmTemplate = rateConfigQ.data?.strmPolicy.strm_url_template ?? ''
  const needsLiveTemplatePreview =
    activeTab === 'settings' &&
    rateConfigQ.isFetched &&
    strmPolicy.strm_url_template !== savedStrmTemplate
  const strmPreviewQ = useQuery({
    queryKey: ['cloud', 'strm', 'preview', strmPolicy.strm_url_template],
    queryFn: async () => {
      const res: any = await api.get('cloud/strm/overview', { template: strmPolicy.strm_url_template })
      return {
        sampleUrl: String(res?.data?.sample_strm_url || res?.sample_strm_url || ''),
        totalStrm: Number(res?.data?.total_strm ?? res?.total_strm ?? 0) || 0,
      }
    },
    enabled: needsLiveTemplatePreview,
    placeholderData: prev => prev,
  })

  useEffect(() => {
    const sample =
      (needsLiveTemplatePreview ? strmPreviewQ.data?.sampleUrl : undefined) ||
      rateConfigQ.data?.overviewSampleUrl ||
      ''
    if (sample) {
      setStrmDraftPreview(sample)
    }
  }, [needsLiveTemplatePreview, strmPreviewQ.data, rateConfigQ.data?.overviewSampleUrl])

  const strmOverviewTotal =
    (needsLiveTemplatePreview ? strmPreviewQ.data?.totalStrm : undefined) ??
    rateConfigQ.data?.overviewTotalStrm ??
    0

  const rewriteStrmMut = useMutation({
    mutationFn: async () => {
      const submittedTemplate = strmPolicy.strm_url_template
      rewriteAbortRef.current?.abort()
      const controller = new AbortController()
      rewriteAbortRef.current = controller
      const res = await api.post<{
        success?: boolean
        message?: string
        data?: {
          stats?: {
            total: number
            updated: number
            unchanged: number
            skipped_missing: number
            failed: number
            duration_ms: number
          }
          sample_strm_url?: string
        }
      }>(
        'cloud/strm/rewrite',
        {
          save_template: true,
          strm_url_template: submittedTemplate,
        },
        { signal: controller.signal },
      )
      return { res, submittedTemplate }
    },
    onSuccess: ({ res, submittedTemplate }) => {
      const errMsg = getApiFailureMessage(res, '批量转换存量 STRM 失败')
      if (errMsg) {
        toast.error(errMsg)
        return
      }
      if (res?.data?.stats) setStrmRewriteResult(res.data.stats)
      if (res?.data?.sample_strm_url) setStrmDraftPreview(res.data.sample_strm_url)
      // 仅按提交瞬间捕获的模板快照回写基线，避免转换期间的后续编辑被静默吞掉
      setStrmBaseline(prev => ({ ...prev, strm_url_template: submittedTemplate }))
      if (latestStrmServerRef.current) {
        latestStrmServerRef.current = { ...latestStrmServerRef.current, strm_url_template: submittedTemplate }
      }
      toast.success(res?.message || '存量 STRM 格式转换已完成（已保持修改时间不变）')
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'u115-rate-config'] })
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'strm'] })
    },
    onError: err => {
      if (err instanceof Error && err.name === 'AbortError') {
        toast.info('已中止存量 STRM 格式转换（已写入文件保持原子完整）')
        void queryClient.invalidateQueries({ queryKey: ['cloud', 'strm'] })
        return
      }
      toast.error(err instanceof Error ? err.message : '转换失败')
    },
    onSettled: () => {
      rewriteAbortRef.current = null
    },
  })

  const handleCancelRewriteStrm = () => {
    if (!rewriteAbortRef.current) return
    rewriteAbortRef.current.abort()
  }

  const insertStrmTemplateToken = (token: string) => {
    const input = strmTemplateInputRef.current
    const rawCur = strmPolicy.strm_url_template
    if (!rawCur.trim()) {
      const baseInit = '{{redirect_base}}/{{filename}}?pick_code={{pick_code}}&sig={{sig}}'
      const nextVal = baseInit.includes(token) ? baseInit : `${baseInit}${token}`
      setStrmPolicy(prev => ({ ...prev, strm_url_template: nextVal }))
      requestAnimationFrame(() => {
        if (!input) return
        input.focus()
        input.setSelectionRange(nextVal.length, nextVal.length)
      })
      return
    }
    const start = input?.selectionStart ?? rawCur.length
    const end = input?.selectionEnd ?? rawCur.length
    const nextVal = `${rawCur.slice(0, start)}${token}${rawCur.slice(end)}`
    const nextCursor = start + token.length
    setStrmPolicy(prev => ({ ...prev, strm_url_template: nextVal }))
    requestAnimationFrame(() => {
      if (!input) return
      input.focus()
      input.setSelectionRange(nextCursor, nextCursor)
    })
  }

  const saveStrmPolicyMut = useMutation({
    mutationFn: async () => {
      const snapshot: StrmPolicyForm = { ...strmPolicy }
      const interval = Math.max(30, Number(snapshot.lifeevent_interval_sec) || DEFAULT_STRM_POLICY.lifeevent_interval_sec)
      const res = await api.post<ApiWriteResult>('system/setting/U115StrmConfig', {
        ...(rateConfigQ.data?.rawU115StrmConfig || {}),
        strm_output_dir: snapshot.strm_output_dir.trim() || DEFAULT_STRM_POLICY.strm_output_dir,
        strm_url_template: snapshot.strm_url_template.trim(),
        strm_follow_subtitles: Boolean(snapshot.strm_follow_subtitles),
        lifeevent_interval_sec: interval,
        audit_12libs_cron: snapshot.audit_12libs_cron.trim() || DEFAULT_STRM_POLICY.audit_12libs_cron,
      })
      const errMsg = getApiFailureMessage(res, '保存 STRM 与云端变更同步策略失败')
      if (errMsg) throw new Error(errMsg)
      return snapshot
    },
    onSuccess: savedSnapshot => {
      setStrmBaseline(savedSnapshot)
      latestStrmServerRef.current = savedSnapshot
      toast.success('STRM 与云端变更同步策略已保存')
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'u115-rate-config'] })
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'strm'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '保存 STRM 与云端变更同步策略失败'),
  })

  const toggleWarpMut = useMutation({
    mutationFn: async (nextEnabled: boolean) => {
      if (nextEnabled) {
        if (!canStartNeoWarp) {
          throw new Error('302 反代配置尚未加载完成，已拦截启动以防默认值覆写线上配置')
        }
        return api.post<ApiWriteResult>('mediaproxy/start', buildNeoWarpPayload())
      }
      return api.post<ApiWriteResult>('mediaproxy/stop')
    },
    onSuccess: (res, nextEnabled) => {
      const errMsg = getApiFailureMessage(res, nextEnabled ? '启动 302 反代失败' : '停止 302 反代失败')
      if (errMsg) {
        toast.error(errMsg)
        return
      }
      if (!nextEnabled) setStopWarpConfirmOpen(false)
      toast.success(res?.message || (nextEnabled ? '已启动 302 反代服务' : '已停止 302 反代服务'))
      void queryClient.invalidateQueries({ queryKey: ['mediaproxy'] })
    },
    onError: (err, nextEnabled) =>
      toast.error(err instanceof Error ? err.message : nextEnabled ? '启动 302 反代失败' : '停止 302 反代失败'),
  })

  const submitOfflineMut = useMutation({
    mutationFn: () => {
      const payload: Record<string, unknown> = {
        urls: offlineLinks
          .split('\n')
          .map(s => s.trim())
          .filter(Boolean),
      }
      const trimmedSavePath = offlineSavePath.trim()
      const trimmedWpPathId = offlineWpPathId.trim()
      if (trimmedSavePath) {
        payload.save_path = trimmedSavePath
        if (trimmedWpPathId) {
          payload.wp_path_id = trimmedWpPathId
        }
      }
      return api.post<ApiWriteResult>('cloud/offline/submit', payload)
    },
    onSuccess: res => {
      const errMsg = getApiFailureMessage(res, '提交离线任务失败')
      if (errMsg) {
        toast.error(errMsg)
        return
      }
      toast.success(res?.message || '已提交离线任务')
      setOfflineLinks('')
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'offline'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '提交离线失败'),
  })

  const refreshOfflineMut = useMutation({
    mutationFn: () => api.get<any>('cloud/offline/tasks', { refresh: 1 }),
    onSuccess: res => {
      queryClient.setQueryData(['cloud', 'offline'], parseOfflineTasksPayload(res))
      if (res?.guard_cooling) {
        toast.warning('115 风控冷却中，已展示本地最新进度')
      } else if (res?.throttled) {
        toast.info('刷新节流保护中（30s），已展示最新缓存进度')
      } else if (res?.sync_error) {
        toast.warning(`同步远端进度受阻：${res.sync_error}`)
      }
    },
    onError: err => toast.error(err instanceof Error ? err.message : '刷新离线进度失败'),
  })

  const cleanupOfflineMut = useMutation({
    mutationFn: () => api.post<ApiWriteResult>('cloud/offline/tasks/cleanup', { scope: 'all_terminal' }),
    onSuccess: res => {
      const errMsg = getApiFailureMessage(res, '清理离线记录失败')
      if (errMsg) {
        toast.error(errMsg)
        return
      }
      toast.success(res?.message || '已清理终态离线记录')
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'offline'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '清理离线记录失败'),
  })

  const retryOfflineMut = useMutation({
    mutationFn: (taskId: number) => api.post<ApiWriteResult>(`cloud/offline/tasks/${taskId}/retry`),
    onSuccess: res => {
      const errMsg = getApiFailureMessage(res, '重试离线整理失败')
      if (errMsg) {
        toast.error(errMsg)
        return
      }
      toast.success(res?.message || '已重新加入离线整理队列')
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'offline'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '重试离线整理失败'),
  })

  const deleteOfflineMut = useMutation({
    mutationFn: (taskId: number) => api.delete<ApiWriteResult>(`cloud/offline/tasks/${taskId}`),
    onSuccess: res => {
      const errMsg = getApiFailureMessage(res, '删除离线记录失败')
      if (errMsg) {
        toast.error(errMsg)
        return
      }
      toast.success(res?.message || '已删除离线记录')
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'offline'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '删除离线记录失败'),
  })

  const parseShareMut = useMutation({
    mutationFn: () =>
      api.post<{ success?: boolean; message?: string; nodes?: ShareTreeNode[]; data?: ShareTreeNode[] }>(
        'cloud/share/tree',
        {
          share_url: shareUrl.trim(),
          receive_code: shareCode.trim() || undefined,
        },
      ),
    onSuccess: res => {
      const errMsg = getApiFailureMessage(res, '解析分享链接失败')
      if (errMsg) {
        toast.error(errMsg)
        return
      }
      const nodes = res?.nodes || res?.data || []
      setShareNodes(nodes)
      const allSel: Record<string, boolean> = {}
      nodes.forEach(n => {
        allSel[n.file_id] = true
      })
      setSelectedShareIds(allSel)
      toast.success(`已解析目录树（${nodes.length} 项）`)
    },
    onError: err => toast.error(err instanceof Error ? err.message : '解析分享链接失败'),
  })

  const u115DirsQ = useQuery({
    queryKey: ['cloud', 'u115-directories'],
    queryFn: async () => {
      try {
        const res = await api.get<any>('system/setting/Directories')
        const raw = res?.data?.value ?? res?.value ?? res?.data ?? res
        const list = Array.isArray(raw) ? raw : []
        const downloadPresets: PathPickerPreset[] = []
        const libraryPresets: PathPickerPreset[] = []
        const seen = new Set<string>()
        const pushPreset = (
          bucket: PathPickerPreset[],
          pathVal: unknown,
          labelPrefix: string,
          nameVal: unknown,
        ) => {
          const p = typeof pathVal === 'string' ? pathVal.trim() : ''
          if (!p || p === '/' || seen.has(p)) return
          seen.add(p)
          const dirName = typeof nameVal === 'string' && nameVal.trim() ? nameVal.trim() : labelPrefix
          bucket.push({ value: p, label: `${dirName} (${p})`, storage: 'u115' })
        }
        for (const item of list) {
          if (!item || typeof item !== 'object') continue
          const dlStorage = String(item.storage || item.download_storage || '').trim().toLowerCase()
          if (dlStorage === 'u115' || dlStorage === '115') {
            pushPreset(downloadPresets, item.download_path || item.dir_src_path, '115 下载目录', item.name)
          }
          const rawLibStorage = String(item.library_storage || item.dir_dest_storage || '').trim().toLowerCase()
          const libStorage = rawLibStorage || dlStorage
          if (libStorage === 'u115' || libStorage === '115') {
            pushPreset(libraryPresets, item.library_path || item.dir_dest_path, '115 媒体库', item.name)
          }
        }
        return [...downloadPresets, ...libraryPresets]
      } catch {
        return [] as PathPickerPreset[]
      }
    },
    enabled: activeTab === 'cloud115',
    staleTime: 60_000,
    retry: false,
  })

  useEffect(() => {
    if (!shareTargetPath && u115DirsQ.data && u115DirsQ.data.length > 0) {
      setShareTargetPath(u115DirsQ.data[0].value)
    }
  }, [shareTargetPath, u115DirsQ.data])

  const transferShareMut = useMutation({
    mutationFn: (mode: 'transfer' | 'share_mount') => {
      const fileIds = Object.entries(selectedShareIds)
        .filter(([, checked]) => checked)
        .map(([id]) => id)
      const payload: Record<string, unknown> = {
        share_url: shareUrl.trim(),
        receive_code: shareCode.trim() || undefined,
        file_ids: fileIds,
      }
      if (mode === 'transfer') {
        payload.target_path = shareTargetPath.trim()
      }
      return api.post<ApiWriteResult & { data?: { target_path?: string } }>(
        mode === 'share_mount' ? 'cloud/share/mount' : 'cloud/share/transfer',
        payload,
      )
    },
    onSuccess: (res, mode) => {
      const errMsg = getApiFailureMessage(res, mode === 'share_mount' ? '直挂 STRM 失败' : '转存到 115 失败')
      if (errMsg) {
        toast.error(errMsg)
        return
      }
      if (mode === 'transfer') {
        const finalPath = res?.data?.target_path || shareTargetPath.trim()
        if (finalPath && finalPath !== '/') {
          setLastTransferredPath(finalPath)
          saveStoredShareTargetPath(finalPath)
        }
      }
      toast.success(res?.message || (mode === 'share_mount' ? '已直挂 STRM' : '分享文件已转存到 115'))
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'strm'] })
    },
    onError: (err, mode) =>
      toast.error(err instanceof Error ? err.message : mode === 'share_mount' ? '直挂 STRM 失败' : '转存到 115 失败'),
  })

  const handleShareTransferClick = () => {
    const cleanTarget = shareTargetPath.trim()
    if (!cleanTarget || cleanTarget === '/') {
      toast.error('请先选择 115 转存目标目录（不能为根目录）')
      setShareTargetPickerOpen(true)
      return
    }
    transferShareMut.mutate('transfer')
  }

  const lifeEventMut = useMutation({
    mutationFn: () => api.post<ApiWriteResult>('cloud/lifeevent/sync'),
    onSuccess: res => {
      const errMsg = getApiFailureMessage(res, '触发目录增量同步失败')
      if (errMsg) {
        toast.error(errMsg)
        return
      }
      toast.success(res?.message || '已触发目录增量同步')
      void queryClient.invalidateQueries({ queryKey: ['cloud'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '触发同步失败'),
  })

  const runAuditMut = useMutation({
    mutationFn: (cleanOrphans: boolean) =>
      api.post<ApiWriteResult>('cloud/strm/audit/run', { clean_orphans: cleanOrphans }),
    onSuccess: (res, clean) => {
      const errMsg = getApiFailureMessage(res, clean ? '清理失效死链失败' : '巡检失败')
      if (errMsg) {
        toast.error(errMsg)
        return
      }
      toast.success(res?.message || (clean ? '已清理失效 STRM' : '巡检已完成'))
      setCleanOrphanOpen(false)
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'strm', 'audit'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '巡检失败'),
  })

  const guard = guardQ.data
  const account = guard?.account
  const hasOpenAPI = Boolean(guard?.has_openapi || account?.has_openapi || account?.user_name)
  const cookieApps = useMemo(() => credsQ.data?.cookieApps || [], [credsQ.data?.cookieApps])
  const hasCookie = Boolean(guard?.has_cookie || account?.has_cookie || cookieApps.length > 0)
  const cookieExpired = Boolean(hasCookie && guard?.cookie_expired)
  const cookieAuthError = guard?.cookie_auth_error?.trim() || ''
  const isCloudAuthorized = hasOpenAPI || hasCookie
  const guardTripped = Boolean(guard?.tripped || guard?.state === 'cooldown')
  const openApiCooling = Boolean(!guardTripped && (guard?.openapi_cooling || guard?.state === 'openapi_cooldown'))
  const isUnconfigured =
    guard?.state === 'unconfigured' || (!isCloudAuthorized && !guardTripped && !openApiCooling)
  const guardStatusTone: 'ok' | 'warn' | 'err' | 'idle' = guardTripped
    ? 'err'
    : isUnconfigured
      ? 'idle'
      : cookieExpired && !hasOpenAPI
        ? 'err'
        : openApiCooling || cookieExpired || guard?.state === 'degraded'
          ? 'warn'
          : 'ok'
  const guardStatusLabel = guardTripped
    ? '冷却保护中'
    : openApiCooling
      ? `OpenAPI 冷却 L${guard?.openapi_tier || 1}`
      : isUnconfigured
        ? '未配置'
        : cookieExpired
          ? hasOpenAPI
            ? 'Cookie 已过期'
            : 'Cookie 已过期'
          : guard?.state === 'degraded'
            ? '通道降级'
            : '通道正常'
  const guardCooldownText = formatCooldownEnd(
    guardTripped ? guard?.cooldown_end || guard?.cooldown_until : guard?.openapi_cooldown_end,
  )
  // 115 三档优先级通道累计执行数：直链播放(P0) > 上传离线(P1) > 目录巡检(P2)
  const channelQueueSummary = `直链 ${guard?.p0_queue ?? 0} · 上传 ${guard?.p1_queue ?? 0} · 巡检 ${guard?.p2_queue ?? 0}`
  const channelQueueTitle = `直链播放通道（P0）${guard?.p0_queue ?? 0} · 上传离线通道（P1）${guard?.p1_queue ?? 0} · 目录巡检通道（P2）${guard?.p2_queue ?? 0}`
  const warp = warpQ.data
  const deleteRecords = deleteConfirmQ.data || []
  const pendingDeletesCount = deleteRecords.filter(i => i.status === 'pending').length
  const executingDeletesCount = deleteRecords.filter(i => i.status === 'executing').length
  const activeDeletesCount = pendingDeletesCount + executingDeletesCount

  const openApiAppId = credsQ.data?.appId || ''
  const cookieAppsSummary = cookieApps.map(a => COOKIE_APP_SHORT_LABELS[a]).join(' / ')

  const channelSnapshot = useMemo<Cloud115ChannelStatusSnapshot>(
    () => ({
      hasOpenAPI,
      hasCookie,
      userName: account?.user_name,
      vipLevel: account?.vip_level,
      appId: openApiAppId || undefined,
      cookieApps,
    }),
    [account?.user_name, account?.vip_level, cookieApps, hasCookie, hasOpenAPI, openApiAppId],
  )

  const spaceUsedPct =
    account && (account.total || 0) > 0
      ? Math.min(100, Math.max(0, Math.round(((account.used || 0) / (account.total || 1)) * 100)))
      : 0

  const defaultAuthModalMode: Cloud115QrMode = hasOpenAPI && !hasCookie ? 'cookie' : 'oauth'

  const neoWarpServers = useMemo(() => neoWarpConfigQ.data?.servers || [], [neoWarpConfigQ.data?.servers])
  const selectedNeoWarpServer = useMemo(() => {
    const normalizeUrl = (u: string) => u.trim().replace(/\/+$/, '').toLowerCase()
    const currentUrl = normalizeUrl(neoWarpForm.upstream_url || '')
    if (currentUrl) {
      const byUrl = neoWarpServers.find(s => s.name && normalizeUrl(String(s.config?.host || '')) === currentUrl)
      return byUrl?.name ? String(byUrl.name) : undefined
    }
    const byName = neoWarpServers.find(s => s.name && String(s.name) === neoWarpForm.upstream_server)
    return byName?.name ? String(byName.name) : undefined
  }, [neoWarpForm.upstream_server, neoWarpForm.upstream_url, neoWarpServers])

  const refreshActiveTab = () => {
    void guardQ.refetch()
    void warpQ.refetch()
    if (activeTab === 'cloud115') {
      void offlineQ.refetch()
      void credsQ.refetch()
      void cloud139Q.refetch()
    }
    if (activeTab === 'strm') {
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'strm'] })
    }
    if (activeTab === 'sync-delete') {
      void deleteConfirmQ.refetch()
      void queryClient.invalidateQueries({ queryKey: ['cloud', 'sync-delete'] })
    }
    if (activeTab === 'neowarp') {
      void neoWarpConfigQ.refetch()
    }
    if (activeTab === 'settings') {
      void credsQ.refetch()
      void rateConfigQ.refetch()
      void uploadPolicyQ.refetch()
    }
  }

  const neoWarpDirtyRaw = useMemo(
    () => countDiffKeys(neoWarpForm, neoWarpBaseline),
    [neoWarpBaseline, neoWarpForm],
  )
  const neoWarpDirtyCount = activeTab === 'neowarp' ? neoWarpDirtyRaw : 0
  const rateDirtyCount = useMemo(() => countDiffKeys(rateForm, rateBaseline), [rateBaseline, rateForm])
  const strmDirtyCount = useMemo(() => countDiffKeys(strmPolicy, strmBaseline), [strmBaseline, strmPolicy])
  const uploadDirtyCount = useMemo(
    () => countDiffKeys(uploadPolicy, uploadPolicyBaseline),
    [uploadPolicy, uploadPolicyBaseline],
  )
  rateDirtyRef.current = rateDirtyCount
  strmDirtyRef.current = strmDirtyCount
  neoWarpDirtyRef.current = neoWarpDirtyRaw
  uploadDirtyRef.current = uploadDirtyCount

  const settingsDirtyCount = useMemo(
    () => (activeTab === 'settings' ? rateDirtyCount + strmDirtyCount + uploadDirtyCount : 0),
    [activeTab, rateDirtyCount, strmDirtyCount, uploadDirtyCount],
  )
  const activeDirtyCount =
    activeTab === 'neowarp'
      ? neoWarpDirtyCount
      : activeTab === 'settings'
        ? settingsDirtyCount
        : activeTab === 'sync-delete'
          ? syncDeleteDirtyCount
          : 0

  const discardActiveTabChanges = () => {
    if (activeTab === 'neowarp') {
      const target = latestNeoWarpServerRef.current ?? neoWarpBaseline
      setNeoWarpForm(target)
      setNeoWarpBaseline(target)
    } else if (activeTab === 'settings') {
      const rateTarget = latestRateServerRef.current ?? rateBaseline
      const strmTarget = latestStrmServerRef.current ?? strmBaseline
      const uploadTarget = latestUploadServerRef.current ?? uploadPolicyBaseline
      setRateForm(rateTarget)
      setRateBaseline(rateTarget)
      setStrmPolicy(strmTarget)
      setStrmBaseline(strmTarget)
      setUploadPolicy(uploadTarget)
      setUploadPolicyBaseline(uploadTarget)
    } else if (activeTab === 'sync-delete') {
      setSyncDeleteDirtyCount(0)
    }
  }

  const buildRateStrmFields = (form: Cloud115RateForm = rateForm) => {
    const apiQps = Math.max(0.5, Number(form.api_qps) || DEFAULT_RATE_FORM.api_qps)
    const downurlQps = Math.max(0.5, Number(form.downurl_qps) || DEFAULT_RATE_FORM.downurl_qps)
    const cooldownMin = Math.max(
      1,
      Number(form.cloudguard_cooldown_min) || DEFAULT_RATE_FORM.cloudguard_cooldown_min,
    )
    const multiTempDir = form.multi_playback_temp_dir.trim() || DEFAULT_RATE_FORM.multi_playback_temp_dir
    const multiDelay = Math.max(0, Math.min(1440, Math.floor(Number(form.multi_playback_delete_delay) || 0)))
    return {
      apiQps,
      downurlQps,
      patch: {
        channel_priority: form.channel_priority,
        api_qps: apiQps,
        downurl_qps: downurlQps,
        cloudguard_cooldown_min: cooldownMin,
        multi_playback: form.multi_playback,
        multi_playback_temp_dir: multiTempDir,
        multi_playback_delete_delay: multiDelay,
      },
    }
  }

  const buildStrmPolicyFields = (policy: StrmPolicyForm = strmPolicy) => {
    const interval = Math.max(30, Number(policy.lifeevent_interval_sec) || DEFAULT_STRM_POLICY.lifeevent_interval_sec)
    return {
      strm_output_dir: policy.strm_output_dir.trim() || DEFAULT_STRM_POLICY.strm_output_dir,
      strm_url_template: policy.strm_url_template.trim(),
      strm_follow_subtitles: Boolean(policy.strm_follow_subtitles),
      lifeevent_interval_sec: interval,
      audit_12libs_cron: policy.audit_12libs_cron.trim() || DEFAULT_STRM_POLICY.audit_12libs_cron,
    }
  }

  const saveAllDirtySettings = async () => {
    if (savingCombinedSettings) return
    const needRate = rateDirtyCount > 0
    const needStrm = strmDirtyCount > 0
    const needUpload = uploadDirtyCount > 0
    if (!needRate && !needStrm && !needUpload) return
    // 当速率与 STRM 两区均修改时，合并为单次 POST system/setting/U115StrmConfig，彻底消除并发全量覆写丢配置竞态
    if (needRate && needStrm) {
      const rateSnapshot: Cloud115RateForm = { ...rateForm }
      const strmSnapshot: StrmPolicyForm = { ...strmPolicy }
      setSavingCombinedSettings(true)
      try {
        const ratePart = buildRateStrmFields(rateSnapshot)
        const strmPart = buildStrmPolicyFields(strmSnapshot)
        const mergedPayload = {
          ...(rateConfigQ.data?.rawU115StrmConfig || {}),
          ...ratePart.patch,
          ...strmPart,
        }
        const [cfgRes, envRes] = await Promise.all([
          api.post<ApiWriteResult>('system/setting/U115StrmConfig', mergedPayload),
          api.post<ApiWriteResult>('system/env', {
            U115_AUTH_MODE: rateSnapshot.channel_priority,
            U115_QPS_LIMIT: ratePart.apiQps,
            U115_DOWNURL_QPS: ratePart.downurlQps,
          }),
        ])
        const err1 = getApiFailureMessage(cfgRes, '保存云盘与 STRM 配置失败')
        if (err1) throw new Error(err1)
        const err2 = getApiFailureMessage(envRes, '同步 115 速率环境变量失败')
        if (err2) throw new Error(err2)
        setRateBaseline(rateSnapshot)
        latestRateServerRef.current = rateSnapshot
        setStrmBaseline(strmSnapshot)
        latestStrmServerRef.current = strmSnapshot
        toast.success('云盘速率与 STRM 策略已合并保存')
        void queryClient.invalidateQueries({ queryKey: ['cloud', 'u115-rate-config'] })
        void queryClient.invalidateQueries({ queryKey: ['cloud', 'guard'] })
        void queryClient.invalidateQueries({ queryKey: ['cloud', 'strm'] })
        void queryClient.invalidateQueries({ queryKey: ['system', 'settings-hydration'] })
        if (needUpload) {
          await saveUploadPolicyMut.mutateAsync()
        }
      } catch (err) {
        toast.error(err instanceof Error ? err.message : '保存配置失败')
      } finally {
        setSavingCombinedSettings(false)
      }
      return
    }
    const tasks: Array<Promise<unknown>> = []
    if (needRate) tasks.push(saveRateMut.mutateAsync())
    if (needStrm) tasks.push(saveStrmPolicyMut.mutateAsync())
    if (needUpload) tasks.push(saveUploadPolicyMut.mutateAsync())
    if (tasks.length > 0) {
      await Promise.all(tasks)
    }
  }

  const { confirmLeave, guardDialog } = useUnsavedGuard(activeDirtyCount > 0, { count: activeDirtyCount })

  const handleTabChange = (next: string) => {
    if (next === activeTab) return
    confirmLeave(() => {
      discardActiveTabChanges()
      setActiveTab(next)
    })
  }

  return (
    <div className="space-y-4">
      <HeaderTab
        title="云盘与 STRM"
        items={[
          { value: 'cloud115', label: '云盘总览', icon: <Cloud /> },
          { value: 'strm', label: 'STRM 维护', icon: <FileCode2 /> },
          { value: 'neowarp', label: '302 反代', icon: <Zap /> },
          {
            value: 'sync-delete',
            label: '同步删除',
            icon: <Trash2 />,
            badge: activeDeletesCount > 0 ? activeDeletesCount : undefined,
          },
          { value: 'settings', label: '参数设置', icon: <Settings /> },
        ]}
        value={activeTab}
        onChange={handleTabChange}
        append={
          <>
            <Button
              size="sm"
              variant="ghost"
              className="mp-touch-target"
              aria-label={activeTab === 'neowarp' ? '查看反代日志' : '查看云盘日志'}
              onClick={() => openLogModal({ scope: activeTab === 'neowarp' ? 'mediaproxy' : 'cloud115' })}
            >
              <ScrollText className="h-3.5 w-3.5" />
              <span className="hidden sm:inline">{activeTab === 'neowarp' ? '反代日志' : '云盘日志'}</span>
            </Button>
            <Button size="icon" variant="secondary" onClick={refreshActiveTab} title="刷新" aria-label="刷新当前标签页">
              <RefreshCw className="h-3.5 w-3.5" />
            </Button>
          </>
        }
      />

      {/* ==================== Tab 1：115 网盘（去盒套盒三段式 Hero + 5:7 离线/分享与任务队列双栏） ==================== */}
      {activeTab === 'cloud115' && (
        <div key="cloud-tab-cloud115" className="space-y-4 mp-anim-tab-in">
          {/* 1. 账号、双通道与容量一体化概览卡（三段式均衡排布，零盒套盒、零中部留白黑洞） */}
          <section className="mp-card overflow-hidden">
            {guardQ.isLoading ? (
              <div className="p-4 sm:px-5 sm:py-4 flex flex-col lg:flex-row lg:items-center justify-between gap-4" aria-label="正在加载 115 账号状态">
                <div className="flex items-center gap-3">
                  <Skeleton className="h-11 w-11 rounded-full shrink-0" />
                  <div className="space-y-1.5">
                    <Skeleton className="h-4 w-32" />
                    <Skeleton className="h-3.5 w-44" />
                  </div>
                </div>
                <div className="flex items-center gap-2">
                  <Skeleton className="h-6 w-28 rounded-full" />
                  <Skeleton className="h-6 w-28 rounded-full" />
                  <Skeleton className="h-6 w-36 rounded-full" />
                </div>
                <div className="flex items-center gap-2">
                  <Skeleton className="h-8 w-24" />
                  <Skeleton className="h-8 w-24" />
                </div>
              </div>
            ) : guardQ.isError ? (
              <div className="p-4 sm:px-5 flex flex-wrap items-center justify-between gap-3">
                <div className="flex items-center gap-2 text-xs text-[var(--status-err)]">
                  <ShieldAlert className="h-4 w-4 shrink-0" />
                  <span>
                    加载 115 账号与风控状态失败：
                    {guardQ.error instanceof Error ? guardQ.error.message : '请检查服务连接后重试'}
                  </span>
                </div>
                <Button
                  size="xs"
                  variant="secondary"
                  className="mp-touch-target"
                  loading={guardQ.isFetching}
                  onClick={() => void guardQ.refetch()}
                >
                  <RefreshCw className="h-3 w-3" />
                  重试
                </Button>
              </div>
            ) : (
            <div className={CLOUD_HERO_GRID_CLASS}>
              {/* 第 1 列：115 账号身份 */}
              {account ? (
                <div className="flex items-center gap-3 min-w-0">
                  {account.avatar && !avatarErr ? (
                    <div className="h-11 w-11 rounded-full overflow-hidden ring-2 ring-[var(--border-subtle)] bg-[var(--accent-soft)] shrink-0">
                      <img
                        src={resolveCloud115AvatarUrl(account.avatar) || account.avatar}
                        alt={account.user_name || '115 账号'}
                        loading="lazy"
                        decoding="async"
                        onError={() => setAvatarErr(true)}
                        className="h-full w-full object-cover mp-privacy-media"
                      />
                    </div>
                  ) : (
                    <div className="h-11 w-11 rounded-full bg-[var(--accent-soft)] text-[var(--accent-text)] flex items-center justify-center shrink-0">
                      <Cloud className="h-5 w-5" />
                    </div>
                  )}
                  <div className="flex-1 min-w-0 space-y-0.5">
                    <div className="flex items-center gap-2 flex-wrap">
                      <span className="text-sm font-semibold tracking-[-0.01em] text-[var(--fg-primary)] truncate mp-privacy">
                        {account.user_name || '115 账号'}
                      </span>
                      {account.vip_level && <Badge tone="info">{account.vip_level}</Badge>}
                    </div>
                    <div className="text-xs tabular-nums text-[var(--fg-muted)] flex items-center gap-1.5 flex-wrap">
                      {account.user_id ? (
                        <span className="mp-privacy">UID {account.user_id}</span>
                      ) : (
                        <span>115 OpenAPI</span>
                      )}
                      {(() => {
                        const ts = account.vip_expire
                        if (typeof ts !== 'number' || !Number.isFinite(ts) || ts <= 0) return null
                        const d = new Date(ts * 1000)
                        if (Number.isNaN(d.getTime())) return null
                        return (
                          <>
                            <span className="opacity-50">·</span>
                            <span>
                              到期 <span className="mp-privacy">{d.toLocaleDateString('zh-CN')}</span>
                            </span>
                          </>
                        )
                      })()}
                    </div>
                    {cookieExpired && (
                      <div
                        className="text-xs text-[var(--status-warn)] truncate"
                        title={cookieAuthError || '115 Cookie 会话已失效，当前走 OpenAPI 通道'}
                      >
                        Cookie 已过期（当前走 OpenAPI 通道）{cookieAuthError ? ` · ${cookieAuthError}` : ''}
                      </div>
                    )}
                  </div>
                </div>
              ) : (
                <div className="flex items-center gap-3 min-w-0">
                  <div
                    className={cn(
                      'h-11 w-11 rounded-full flex items-center justify-center shrink-0',
                      cookieExpired
                        ? 'bg-[var(--status-err-soft)] text-[var(--status-err)]'
                        : 'bg-[var(--tile-bg)] text-[var(--fg-muted)]',
                    )}
                  >
                    {cookieExpired ? <ShieldAlert className="h-5 w-5" /> : <HardDrive className="h-5 w-5" />}
                  </div>
                  <div className="flex-1 min-w-0 space-y-0.5">
                    <div
                      className={cn(
                        'text-[14px] font-semibold',
                        cookieExpired ? 'text-[var(--status-err)]' : 'text-[var(--fg-primary)]',
                      )}
                    >
                      {cookieExpired
                        ? hasOpenAPI
                          ? 'Cookie 已过期（当前走 OpenAPI 通道）'
                          : '115 Cookie 已过期 · 请重新登录'
                        : hasCookie
                          ? '115 Cookie 通道已就绪'
                          : hasOpenAPI
                            ? '115 OpenAPI 通道已连接'
                            : '未配置 115 云盘'}
                    </div>
                    <div
                      className="text-xs text-[var(--fg-muted)] truncate"
                      title={
                        cookieExpired
                          ? cookieAuthError || '登录会话已失效，请重新登录 115 Cookie'
                          : hasCookie
                            ? '补充 OpenAPI 授权以查看容量与上传'
                            : hasOpenAPI
                              ? '可补充 Cookie 通道以启用 LifeEvent 增量同步'
                              : '扫码或填写 OpenAPI / Cookie 授权'
                      }
                    >
                      {cookieExpired
                        ? cookieAuthError || '登录会话已失效，已暂停自动增量同步，请重新扫码或更新 Cookie'
                        : hasCookie
                          ? '补充 OpenAPI 授权以查看容量与上传'
                          : hasOpenAPI
                            ? '可补充 Cookie 通道以启用 LifeEvent 增量同步'
                            : '扫码或填写 OpenAPI / Cookie 授权'}
                    </div>
                  </div>
                </div>
              )}

              {/* 中段：双通道独立授权状态 + 风控保护队列遥测（无框 Well 分区） */}
              <Well padding="none" className="flex flex-wrap items-center lg:justify-center gap-2 px-3 py-2">
                <button
                  type="button"
                  onClick={() => openQrModal('oauth')}
                  title="点击管理 115 OpenAPI 授权"
                  className={cn(
                    'mp-touch-target inline-flex items-center gap-1.5 rounded-full px-2.5 h-6 mp-text-ui font-medium cursor-pointer transition-opacity hover:opacity-85',
                    hasOpenAPI
                      ? 'bg-[var(--status-ok-soft)] text-[var(--status-ok)]'
                      : isUnconfigured
                        ? 'bg-[var(--bg-surface)]/80 text-[var(--fg-muted)]'
                        : 'bg-[var(--status-warn-soft)] text-[var(--status-warn)]',
                  )}
                >
                  <span
                    className={cn(
                      'h-1.5 w-1.5 rounded-full shrink-0',
                      hasOpenAPI
                        ? 'bg-[var(--status-ok)]'
                        : isUnconfigured
                          ? 'bg-[var(--fg-muted)]/60'
                          : 'bg-[var(--status-warn)]',
                    )}
                  />
                  <span>OpenAPI {hasOpenAPI ? '已登录' : '未授权'}</span>
                </button>

                <button
                  type="button"
                  onClick={() => openQrModal('cookie')}
                  title={
                    cookieExpired
                      ? `Cookie 已过期${cookieAuthError ? `：${cookieAuthError}` : ''}，点击重新登录`
                      : '点击扫码或手动管理 115 Cookie 通道'
                  }
                  className={cn(
                    'mp-touch-target inline-flex items-center gap-1.5 rounded-full px-2.5 h-6 mp-text-ui font-medium cursor-pointer transition-opacity hover:opacity-85',
                    cookieExpired
                      ? 'bg-[var(--status-err-soft)] text-[var(--status-err)]'
                      : hasCookie
                        ? 'bg-[var(--status-ok-soft)] text-[var(--status-ok)]'
                        : isUnconfigured
                          ? 'bg-[var(--bg-surface)]/80 text-[var(--fg-muted)]'
                          : 'bg-[var(--status-warn-soft)] text-[var(--status-warn)]',
                  )}
                >
                  <span
                    className={cn(
                      'h-1.5 w-1.5 rounded-full shrink-0',
                      cookieExpired
                        ? 'bg-[var(--status-err)]'
                        : hasCookie
                          ? 'bg-[var(--status-ok)]'
                          : isUnconfigured
                            ? 'bg-[var(--fg-muted)]/60'
                            : 'bg-[var(--status-warn)]',
                    )}
                  />
                  <span>
                    Cookie{' '}
                    {cookieExpired
                      ? `已过期${cookieAppsSummary ? ` · ${cookieAppsSummary}` : ''}`
                      : hasCookie
                        ? `已登录${cookieAppsSummary ? ` · ${cookieAppsSummary}` : ''}`
                        : '未登录'}
                  </span>
                </button>

                <span className="inline-flex items-center gap-2 px-2 h-6 rounded-full bg-[var(--bg-surface)]/80 mp-text-ui tabular-nums text-[var(--fg-muted)]">
                  <StatusDot status={guardStatusTone} pulse={guardTripped} label={guardStatusLabel} />
                  <span className="hidden sm:inline" title={channelQueueTitle}>
                    {channelQueueSummary}
                  </span>
                </span>
              </Well>

              {/* 第 3 列：空间容量进度（固定列宽与移动云盘严格对齐） */}
              <div className="min-w-0">
                {account && (account.total || 0) > 0 && (
                  <div className="w-full space-y-1.5">
                    <div className="flex items-baseline justify-between gap-2 text-xs tabular-nums">
                      <span className="text-[var(--fg-primary)] font-semibold mp-privacy">
                        {account.used_format || formatBytes(account.used || 0)}
                        <span className="text-[var(--fg-muted)] font-normal">
                          {' '}
                          / {account.total_format || formatBytes(account.total || 0)}
                        </span>
                      </span>
                      <span className="mp-text-ui text-[var(--fg-muted)] shrink-0">
                        剩 <span className="mp-privacy">{account.remain_format || formatBytes(account.available || 0)}</span>
                      </span>
                    </div>
                    <ProgressBar value={spaceUsedPct} tone={spaceUsedPct > 90 ? 'warn' : 'accent'} />
                  </div>
                )}
              </div>

              {/* 第 4 列：快捷操作（固定列宽左对齐，保证两行主/次按钮纵向齐头） */}
              <div className="flex items-center lg:justify-start gap-1.5 shrink-0">
                {(account || hasCookie) && (
                  <Button
                    size="sm"
                    variant="secondary"
                    className="mp-touch-target"
                    loading={lifeEventMut.isPending}
                    onClick={() => lifeEventMut.mutate()}
                  >
                    <RefreshCw className="h-3.5 w-3.5" />
                    增量同步
                  </Button>
                )}
                <Button
                  size="sm"
                  variant={account ? 'ghost' : 'primary'}
                  className="mp-touch-target"
                  onClick={() => openQrModal(account ? defaultAuthModalMode : 'oauth')}
                >
                  <QrCode className="h-3.5 w-3.5" />
                  {account ? '授权登录' : hasCookie ? '授权 OpenAPI' : '立即扫码登录'}
                </Button>
                <Button
                  size="icon"
                  variant="ghost"
                  title="115 参数设置"
                  aria-label="115 参数设置"
                  onClick={() => setActiveTab('settings')}
                >
                  <Settings className="h-3.5 w-3.5" />
                </Button>
              </div>
            </div>
            )}

            {(guardTripped || openApiCooling) && (
              <div
                className={cn(
                  'px-4 sm:px-5 py-2 border-t flex flex-wrap items-center justify-between gap-2 text-xs',
                  guardTripped
                    ? 'border-[color-mix(in_srgb,var(--status-err)_22%,transparent)] bg-[var(--status-err-soft)] text-[var(--status-err)]'
                    : 'border-[color-mix(in_srgb,var(--status-warn)_24%,transparent)] bg-[var(--status-warn-soft)] text-[var(--status-warn)]',
                )}
              >
                <div className="flex items-center gap-2 min-w-0">
                  <ShieldAlert className="h-4 w-4 shrink-0" />
                  <span className="font-medium">
                    {guardTripped
                      ? `115 通道熔断保护中${guard?.reason ? `：${guard.reason}` : ''}`
                      : `115 OpenAPI 阶梯冷却 L${guard?.openapi_tier || 1}（Cookie 直链播放不受影响）${guard?.openapi_reason ? `：${guard.openapi_reason}` : ''}`}
                  </span>
                </div>
                <div className="flex items-center gap-2 shrink-0">
                  {guardCooldownText && (
                    <span className="tabular-nums mp-text-ui">冷却至 {guardCooldownText}</span>
                  )}
                  <Button
                    size="xs"
                    variant="secondary"
                    className="mp-touch-target"
                    loading={resetGuardMut.isPending}
                    onClick={() => setResetGuardConfirmOpen(true)}
                  >
                    解除冷却
                  </Button>
                </div>
              </div>
            )}
          </section>

          {/* 1.5 中国移动云盘（139）一体化概览卡（与 115 Hero 对齐三段式均衡栅格，消除中部留白黑洞） */}
          {(() => {
            const c139 = cloud139Q.data
            const c139Configured = Boolean(c139?.configured)
            const c139Healthy = c139Configured && c139?.healthy !== false
            const c139Total = c139?.total || 0
            const c139Used = c139?.used || 0
            const c139Avail =
              typeof c139?.available === 'number' && Number.isFinite(c139.available) && c139.available >= 0
                ? c139.available
                : Math.max(0, c139Total - c139Used)
            const c139Pct = c139Total > 0 ? Math.min(100, Math.round((c139Used / c139Total) * 1000) / 10) : 0
            const c139ExpireStr = (() => {
              const ts = c139?.expires_at
              if (typeof ts !== 'number' || !Number.isFinite(ts) || ts <= 0) return ''
              const d = new Date(ts > 1e12 ? ts : ts * 1000)
              return Number.isNaN(d.getTime()) ? '' : d.toLocaleDateString('zh-CN')
            })()
            const c139Days = typeof c139?.expires_in_days === 'number' && Number.isFinite(c139.expires_in_days) ? c139.expires_in_days : 0
            const c139ExpiringSoon = c139Days > 0 && c139Days <= 15
            const c139ModeLabel = c139?.mode === 'personal_old' ? '旧版个人云' : '新版个人云'
            return (
              <section className="mp-card overflow-hidden" aria-label="中国移动云盘状态概览">
                {cloud139Q.isLoading ? (
                  <div
                    className="p-4 sm:px-5 sm:py-4 flex flex-col lg:flex-row lg:items-center justify-between gap-4"
                    aria-label="正在加载中国移动云盘状态"
                  >
                    <div className="flex items-center gap-3">
                      <Skeleton className="h-11 w-11 rounded-full shrink-0" />
                      <div className="space-y-1.5">
                        <Skeleton className="h-4 w-32" />
                        <Skeleton className="h-3.5 w-44" />
                      </div>
                    </div>
                    <div className="flex items-center gap-2">
                      <Skeleton className="h-6 w-24 rounded-full" />
                      <Skeleton className="h-6 w-32 rounded-full" />
                    </div>
                    <div className="flex items-center gap-2">
                      <Skeleton className="h-8 w-44" />
                      <Skeleton className="h-8 w-20" />
                    </div>
                  </div>
                ) : cloud139Q.isError ? (
                  <div className="p-4 sm:px-5 flex flex-wrap items-center justify-between gap-3">
                    <div className="flex items-center gap-2 text-xs text-[var(--status-err)]">
                      <ShieldAlert className="h-4 w-4 shrink-0" />
                      <span>
                        加载中国移动云盘状态失败：
                        {cloud139Q.error instanceof Error ? cloud139Q.error.message : '请检查服务连接后重试'}
                      </span>
                    </div>
                    <Button
                      size="xs"
                      variant="secondary"
                      className="mp-touch-target"
                      loading={cloud139Q.isFetching}
                      onClick={() => void cloud139Q.refetch()}
                    >
                      <RefreshCw className="h-3 w-3" />
                      重试
                    </Button>
                  </div>
                ) : !c139Configured ? (
                  <div className="px-4 sm:px-5 py-2.5 flex flex-wrap items-center justify-between gap-2 text-xs">
                    <div className="flex items-center gap-2 min-w-0">
                      <Cloud className="h-4 w-4 text-[var(--fg-muted)] shrink-0" />
                      <span className="font-medium text-[var(--fg-primary)]">中国移动云盘</span>
                      <span className="text-[var(--fg-muted)]">未配置 · 绑定后支持多云 302 直链与 STRM</span>
                    </div>
                    <Button
                      size="xs"
                      variant="secondary"
                      className="mp-touch-target shrink-0"
                      onClick={() => navigate('/settings?tab=directory')}
                    >
                      去配置
                    </Button>
                  </div>
                ) : (
                  <div className={CLOUD_HERO_GRID_CLASS}>
                    {/* 第 1 列：移动云盘身份与账号信息 */}
                    <div className="flex items-center gap-3 min-w-0">
                      <div
                        className={cn(
                          'h-11 w-11 rounded-full flex items-center justify-center shrink-0',
                          c139Configured
                            ? 'bg-[var(--tone-cyan-soft)] text-[var(--tone-cyan)]'
                            : 'bg-[var(--tile-bg)] text-[var(--fg-muted)]',
                        )}
                      >
                        <Cloud className="h-5 w-5" />
                      </div>
                      <div className="flex-1 min-w-0 space-y-0.5">
                        <div className="flex items-center gap-2 flex-wrap">
                          <span className="text-sm font-semibold tracking-[-0.01em] text-[var(--fg-primary)] truncate">
                            中国移动云盘
                          </span>
                          {c139Configured ? (
                            <Badge tone="info">{c139ModeLabel}</Badge>
                          ) : (
                            <Badge tone="neutral">未配置</Badge>
                          )}
                        </div>
                        <div className="text-xs tabular-nums text-[var(--fg-muted)] flex items-center gap-1.5 min-w-0">
                          {c139Configured ? (
                            <>
                              <span className="mp-privacy truncate">
                                {c139?.phone_masked || c139?.user_name || '139 个人云'}
                              </span>
                              {c139ExpireStr && (
                                <>
                                  <span className="opacity-50 shrink-0">·</span>
                                  <span className="shrink-0">
                                    到期 <span className="mp-privacy">{c139ExpireStr}</span>
                                  </span>
                                </>
                              )}
                            </>
                          ) : (
                            '配置 Authorization 即可启用 139 云盘'
                          )}
                        </div>
                      </div>
                    </div>

                    {/* 中段：连接状态、令牌续期与多云能力遥测（无框 Well 与 115 Hero 对齐） */}
                    <Well padding="none" className="flex flex-wrap items-center lg:justify-center gap-2 px-3 py-2">
                      <button
                        type="button"
                        onClick={() => navigate('/settings?tab=directory')}
                        title="点击前往存储设置管理移动云盘凭据"
                        className={cn(
                          'mp-touch-target inline-flex items-center gap-1.5 rounded-full px-2.5 h-6 mp-text-ui font-medium cursor-pointer transition-opacity hover:opacity-85',
                          c139Healthy
                            ? 'bg-[var(--status-ok-soft)] text-[var(--status-ok)]'
                            : c139Configured
                              ? 'bg-[var(--status-err-soft)] text-[var(--status-err)]'
                              : 'bg-[var(--status-warn-soft)] text-[var(--status-warn)]',
                        )}
                      >
                        <span
                          className={cn(
                            'h-1.5 w-1.5 rounded-full shrink-0',
                            c139Healthy
                              ? 'bg-[var(--status-ok)]'
                              : c139Configured
                                ? 'bg-[var(--status-err)]'
                                : 'bg-[var(--status-warn)]',
                          )}
                        />
                        <span>{c139Healthy ? '通道已连接' : c139Configured ? '连接异常' : '未授权'}</span>
                      </button>

                      {c139Configured && c139Days > 0 && (
                        <span
                          className={cn(
                            'inline-flex items-center gap-1.5 rounded-full px-2.5 h-6 mp-text-ui font-medium tabular-nums',
                            c139ExpiringSoon
                              ? 'bg-[var(--status-warn-soft)] text-[var(--status-warn)]'
                              : 'bg-[var(--status-ok-soft)] text-[var(--status-ok)]',
                          )}
                        >
                          <span
                            className={cn(
                              'h-1.5 w-1.5 rounded-full shrink-0',
                              c139ExpiringSoon ? 'bg-[var(--status-warn)]' : 'bg-[var(--status-ok)]',
                            )}
                          />
                          <span>
                            令牌剩余 <span className="mp-privacy">{c139Days} 天</span>
                            {c139ExpiringSoon ? ' · 即将自动续期' : ' · 自动续期'}
                          </span>
                        </span>
                      )}

                      <span
                        className="inline-flex items-center gap-2 px-2.5 h-6 rounded-full bg-[var(--bg-surface)]/80 mp-text-ui tabular-nums text-[var(--fg-muted)]"
                        title={privacyMode || !c139?.api_host ? undefined : `个人云节点：${c139.api_host}`}
                      >
                        <StatusDot
                          status={c139Healthy ? 'ok' : c139Configured ? 'err' : 'idle'}
                          label={c139Healthy ? '多云就绪' : c139Configured ? '需检查凭据' : '支持能力'}
                        />
                        <span className="hidden sm:inline">
                          {c139?.mode === 'personal_old'
                            ? '浏览 · 302 直链 · STRM'
                            : 'SHA256 秒传 · 302 直链 · STRM'}
                        </span>
                      </span>
                    </Well>

                    {/* 第 3 列：空间容量进度条（固定列宽与 115 严格对齐） */}
                    <div className="min-w-0">
                      {c139Configured && c139Total > 0 && (
                        <div className="w-full space-y-1.5">
                          <div className="flex items-baseline justify-between gap-2 text-xs tabular-nums">
                            <span className="text-[var(--fg-primary)] font-semibold mp-privacy">
                              {c139?.used_format || formatBytes(c139Used)}
                              <span className="text-[var(--fg-muted)] font-normal">
                                {' '}
                                / {c139?.total_format || formatBytes(c139Total)}
                              </span>
                            </span>
                            <span className="mp-text-ui text-[var(--fg-muted)] shrink-0">
                              剩 <span className="mp-privacy">{c139?.remain_format || formatBytes(c139Avail)}</span>
                            </span>
                          </div>
                          <ProgressBar value={c139Pct} tone={c139Pct > 90 ? 'warn' : 'accent'} />
                        </div>
                      )}
                    </div>

                    {/* 第 4 列：快捷操作（固定列宽左对齐，保证两行主/次按钮纵向齐头） */}
                    <div className="flex items-center lg:justify-start gap-1.5 shrink-0">
                      {c139Configured && (
                        <Button
                          size="sm"
                          variant="secondary"
                          className="mp-touch-target"
                          loading={cloud139Q.isFetching}
                          onClick={() => void cloud139Q.refetch()}
                        >
                          <RefreshCw className="h-3.5 w-3.5" />
                          刷新状态
                        </Button>
                      )}
                      <Button
                        size="sm"
                        variant={c139Configured ? 'ghost' : 'primary'}
                        className="mp-touch-target"
                        onClick={() => navigate('/settings?tab=directory')}
                      >
                        <Settings className="h-3.5 w-3.5" />
                        {c139Configured ? '管理配置' : '立即配置'}
                      </Button>
                    </div>
                  </div>
                )}

                {c139Configured && !c139Healthy && (
                  <div className="px-4 sm:px-5 py-2 border-t border-[color-mix(in_srgb,var(--status-err)_22%,transparent)] bg-[var(--status-err-soft)] text-[var(--status-err)] flex flex-wrap items-center justify-between gap-2 text-xs">
                    <div className="flex items-center gap-2 min-w-0">
                      <ShieldAlert className="h-4 w-4 shrink-0" />
                      <span className="font-medium truncate">
                        移动云盘连接异常：{c139?.error || '凭据校验失败，请检查 Authorization 是否过期'}
                      </span>
                    </div>
                    <Button
                      size="xs"
                      variant="secondary"
                      className="mp-touch-target shrink-0"
                      onClick={() => navigate('/settings?tab=directory')}
                    >
                      检查凭据
                    </Button>
                  </div>
                )}
              </section>
            )
          })()}

          {/* 2. 主体 5:7 双栏工作台：左 5 列（离线下载 + 分享转存）｜右 7 列（离线任务队列） */}
          <div className="grid grid-cols-1 xl:grid-cols-12 gap-4 items-stretch">
            {/* 左 5 列：操作提交区 */}
            <div className="xl:col-span-5 flex flex-col gap-4">
              <section className="mp-card overflow-hidden flex flex-col">
                <header className="px-4 py-3 border-b border-[var(--mp-hairline)] flex items-center justify-between gap-2">
                  <div className="flex items-center gap-2 min-w-0">
                    <span className="h-7 w-7 rounded-lg bg-[var(--accent-soft)] text-[var(--accent-text)] inline-flex items-center justify-center shrink-0">
                      <Link2 className="h-3.5 w-3.5" />
                    </span>
                    <div className="min-w-0">
                      <h2 className="text-sm font-semibold text-[var(--fg-primary)] leading-4">离线下载</h2>
                      <p className="text-xs text-[var(--fg-muted)] mt-0.5 truncate">支持批量 magnet / ed2k 链接</p>
                    </div>
                  </div>
                  <Button
                    size="sm"
                    variant={isCloudAuthorized && offlineLinks.trim() ? 'primary' : 'secondary'}
                    disabled={!isCloudAuthorized || !offlineLinks.trim()}
                    title={
                      !isCloudAuthorized
                        ? '请先完成 115 授权登录'
                        : !offlineLinks.trim()
                          ? '请先输入 magnet 或 ed2k 链接'
                          : undefined
                    }
                    loading={submitOfflineMut.isPending}
                    onClick={() => submitOfflineMut.mutate()}
                  >
                    <Cloud className="h-3.5 w-3.5" />
                    提交离线
                  </Button>
                </header>
                <div className="p-4 space-y-3">
                  {!isCloudAuthorized && (
                    <p className="text-xs text-[var(--fg-muted)]">
                      请先完成上方 115 授权登录，再提交离线下载任务。
                    </p>
                  )}
                  <Textarea
                    rows={4}
                    value={offlineLinks}
                    onChange={e => setOfflineLinks(e.target.value)}
                    aria-label="离线下载链接（每行一条）"
                    placeholder="每行一条 magnet:?xt=... 或 ed2k://... 链接"
                    className="font-mono text-xs min-h-[104px] resize-y mp-privacy"
                  />
                  <div className="space-y-1.5 pt-0.5">
                    <div className="flex items-center justify-between gap-2 text-xs">
                      <Label
                        htmlFor={`${formId}-offline-save-path`}
                        className="mb-0 text-xs font-medium text-[var(--fg-secondary)]"
                      >
                        保存目录（可选）
                      </Label>
                      {offlineSavePath.trim() && (
                        <span className="text-[var(--fg-muted)] truncate">将离线到指定 115 目录</span>
                      )}
                    </div>
                    <div className="flex items-center gap-1.5">
                      <div className="relative flex-1 min-w-0">
                        <Input
                          id={`${formId}-offline-save-path`}
                          value={offlineSavePath}
                          onChange={e => {
                            setOfflineSavePath(e.target.value)
                            setOfflineWpPathId('')
                          }}
                          aria-label="离线保存目录（可选）"
                          placeholder="默认离线目录（如 /离线下载/剧集）"
                          title={privacyMode ? undefined : offlineSavePath.trim() || undefined}
                          className={cn(
                            'font-mono text-xs w-full mp-privacy',
                            offlineSavePath && 'pr-7',
                          )}
                        />
                        {offlineSavePath && (
                          <button
                            type="button"
                            aria-label="清空自定义保存目录"
                            title="清空并恢复默认目录"
                            onClick={() => {
                              setOfflineSavePath('')
                              setOfflineWpPathId('')
                            }}
                            className="absolute right-1.5 top-1/2 -translate-y-1/2 h-5 w-5 rounded-md inline-flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)] cursor-pointer transition-colors"
                          >
                            <X className="h-3 w-3" />
                          </button>
                        )}
                      </div>
                      <Button
                        type="button"
                        size="sm"
                        variant="secondary"
                        disabled={!isCloudAuthorized}
                        title={!isCloudAuthorized ? '请先完成 115 授权登录' : '浏览选择 115 保存目录'}
                        aria-label="选择离线保存目录"
                        className="shrink-0"
                        onClick={() => setOfflineTargetPickerOpen(true)}
                      >
                        <FolderOpen className="h-3.5 w-3.5" />
                        选择目录
                      </Button>
                    </div>
                  </div>
                </div>
              </section>

              <section className="mp-card overflow-hidden flex flex-col flex-1">
                <header className="px-4 py-3 border-b border-[var(--mp-hairline)] flex items-center justify-between gap-2">
                  <div className="flex items-center gap-2 min-w-0">
                    <span className="h-7 w-7 rounded-lg bg-[var(--status-info-soft)] text-[var(--status-info)] inline-flex items-center justify-center shrink-0">
                      <FolderTree className="h-3.5 w-3.5" />
                    </span>
                    <div className="min-w-0">
                      <h2 className="text-sm font-semibold text-[var(--fg-primary)] leading-4">分享转存 / 直挂</h2>
                      <p className="text-xs text-[var(--fg-muted)] mt-0.5 truncate">解析分享链接并直挂 STRM 或转存</p>
                    </div>
                  </div>
                  <Button
                    size="sm"
                    variant={isCloudAuthorized && shareUrl.trim() ? 'primary' : 'secondary'}
                    disabled={!isCloudAuthorized || !shareUrl.trim()}
                    title={
                      !isCloudAuthorized
                        ? '请先完成 115 授权登录'
                        : !shareUrl.trim()
                          ? '请先粘贴 115 分享链接'
                          : undefined
                    }
                    loading={parseShareMut.isPending}
                    onClick={() => parseShareMut.mutate()}
                  >
                    解析目录
                  </Button>
                </header>

                <div className="p-4 space-y-3 flex-1 flex flex-col">
                  {!isCloudAuthorized && (
                    <p className="text-xs text-[var(--fg-muted)]">
                      请先完成上方 115 授权登录，再解析或转存 115 分享链接。
                    </p>
                  )}
                  <div className="flex items-center gap-2">
                    <Input
                      value={shareUrl}
                      onChange={e => setShareUrl(e.target.value)}
                      aria-label="115 分享链接"
                      placeholder="粘贴 115 分享链接（https://115cdn.com/s/...）"
                      className="font-mono text-xs flex-1 min-w-0 mp-privacy"
                    />
                    <Input
                      value={shareCode}
                      onChange={e => setShareCode(e.target.value)}
                      aria-label="分享访问码"
                      placeholder="访问码"
                      className="font-mono text-xs w-24 shrink-0 mp-privacy"
                    />
                  </div>

                  {shareNodes.length > 0 && (
                    <div className="space-y-3 pt-1">
                      <Well padding="none" className="max-h-48 overflow-y-auto divide-y divide-[var(--mp-hairline)]">
                        {shareNodes.map(node => (
                          <label
                            key={node.file_id}
                            className="px-3 py-2 flex items-center justify-between gap-2 text-xs cursor-pointer hover:bg-[var(--tile-bg)]/40"
                          >
                            <div className="flex items-center gap-2 min-w-0">
                              <Checkbox
                                checked={Boolean(selectedShareIds[node.file_id])}
                                onCheckedChange={v =>
                                  setSelectedShareIds(prev => ({ ...prev, [node.file_id]: Boolean(v) }))
                                }
                              />
                              <span className="truncate text-[var(--fg-primary)] mp-privacy">{node.name}</span>
                            </div>
                            <span className="tabular-nums text-[var(--fg-muted)] shrink-0">
                              {node.is_dir ? '目录' : formatBytes(node.size)}
                            </span>
                          </label>
                        ))}
                      </Well>
                      <Well padding="none" className="px-3 py-2 flex items-center justify-between gap-2 text-xs">
                        <div className="min-w-0 flex items-center gap-2">
                          <FolderOpen className="h-3.5 w-3.5 text-[var(--fg-muted)] shrink-0" />
                          <span className="text-[var(--fg-muted)] shrink-0">转存目标</span>
                          <span
                            className={cn(
                              'font-mono truncate',
                              shareTargetPath ? 'text-[var(--fg-primary)] mp-privacy' : 'text-[var(--fg-muted)]',
                            )}
                            title={privacyMode ? undefined : shareTargetPath || '请选择 115 子目录'}
                          >
                            {shareTargetPath || '未选择（请选择 115 子目录）'}
                          </span>
                        </div>
                        <Button
                          size="xs"
                          variant="secondary"
                          className="shrink-0"
                          onClick={() => setShareTargetPickerOpen(true)}
                        >
                          选择目录
                        </Button>
                      </Well>
                      <div className="flex items-center justify-between gap-2 flex-wrap">
                        <div className="min-w-0">
                          {lastTransferredPath && (
                            <Button
                              size="xs"
                              variant="ghost"
                              onClick={() =>
                                navigate(`/files?storage=u115&path=${encodeURIComponent(lastTransferredPath)}`)
                              }
                            >
                              前往文件管理整理
                            </Button>
                          )}
                        </div>
                        <div className="flex items-center justify-end gap-2">
                          {(() => {
                            const selectedCount = Object.values(selectedShareIds).filter(Boolean).length
                            return (
                              <>
                                <Button
                                  size="xs"
                                  variant="secondary"
                                  className="mp-touch-target"
                                  loading={transferShareMut.isPending && transferShareMut.variables === 'share_mount'}
                                  disabled={transferShareMut.isPending || selectedCount === 0}
                                  title={selectedCount === 0 ? '请先勾选至少一个文件或目录' : undefined}
                                  onClick={() => transferShareMut.mutate('share_mount')}
                                >
                                  直挂 STRM
                                </Button>
                                <Button
                                  size="xs"
                                  variant="primary"
                                  className="mp-touch-target"
                                  loading={transferShareMut.isPending && transferShareMut.variables === 'transfer'}
                                  disabled={transferShareMut.isPending || selectedCount === 0}
                                  title={
                                    selectedCount === 0
                                      ? '请先勾选至少一个文件或目录'
                                      : !shareTargetPath
                                        ? '点击选择 115 转存目标目录'
                                        : privacyMode
                                          ? '转存到 115'
                                          : `转存到 115：${shareTargetPath}`
                                  }
                                  onClick={handleShareTransferClick}
                                >
                                  转存到 115
                                </Button>
                              </>
                            )
                          })()}
                        </div>
                      </div>
                    </div>
                  )}
                </div>
              </section>
            </div>

            {/* 右 7 列：离线任务队列独立大卡（与左栏视觉等高） */}
            <section className="mp-card overflow-hidden xl:col-span-7 flex flex-col">
              <header className="px-4 py-3 border-b border-[var(--mp-hairline)] flex items-center justify-between gap-2 shrink-0">
                <div className="flex items-center gap-2">
                  <h2 className="text-[14px] font-semibold text-[var(--fg-primary)]">离线任务队列</h2>
                  <Badge tone={(offlineQ.data || []).length > 0 ? 'accent' : 'neutral'}>
                    {(offlineQ.data || []).length}
                  </Badge>
                </div>
                <div className="flex items-center gap-1.5">
                  {(offlineQ.data || []).some(
                    t => t.transfer_state === 'transferred' || t.transfer_state === 'skipped' || t.transfer_state === 'failed',
                  ) && (
                    <Button
                      size="xs"
                      variant="ghost"
                      className="mp-touch-target"
                      loading={cleanupOfflineMut.isPending}
                      onClick={() => cleanupOfflineMut.mutate()}
                    >
                      <Trash2 className="h-3 w-3" />
                      清理终态
                    </Button>
                  )}
                  <Button
                    size="xs"
                    variant="ghost"
                    className="mp-touch-target"
                    loading={refreshOfflineMut.isPending || offlineQ.isFetching}
                    onClick={() => refreshOfflineMut.mutate()}
                  >
                    <RefreshCw className="h-3 w-3" />
                    刷新
                  </Button>
                </div>
              </header>

              {offlineQ.isLoading ? (
                <div className="p-4 space-y-4 flex-1" aria-label="正在加载离线任务列表">
                  {[0, 1, 2, 3].map(idx => (
                    <div key={idx} className="space-y-2">
                      <div className="flex items-center justify-between gap-3">
                        <Skeleton className="h-4 w-56" />
                        <Skeleton className="h-4 w-10" />
                      </div>
                      <Skeleton className="h-1.5 w-full rounded-full" />
                    </div>
                  ))}
                </div>
              ) : offlineQ.isError ? (
                <div className="flex-1 min-h-[260px] flex items-center justify-center p-4">
                  <QueryErrorState
                    framed={false}
                    title="加载离线任务失败"
                    error={offlineQ.error}
                    retrying={offlineQ.isFetching}
                    onRetry={() => void offlineQ.refetch()}
                    className="py-6"
                  />
                </div>
              ) : (offlineQ.data || []).length === 0 ? (
                <div className="flex-1 min-h-[260px] flex items-center justify-center p-6">
                  <EmptyState
                    icon={<Cloud className="h-8 w-8" />}
                    title="暂无离线任务"
                    description="提交 magnet / ed2k 链接后在此追踪进度"
                  />
                </div>
              ) : (
                <div className="divide-y divide-[var(--mp-hairline)] max-h-[480px] overflow-y-auto flex-1">
                  {(offlineQ.data || []).map(task => {
                    const isTerminalRetryable = task.transfer_state === 'failed' || task.transfer_state === 'skipped'
                    const badgeTone =
                      task.transfer_state === 'transferred'
                        ? 'ok'
                        : task.transfer_state === 'failed'
                          ? 'err'
                          : task.transfer_state === 'skipped'
                            ? 'neutral'
                            : 'accent'
                    const progressTone =
                      task.transfer_state === 'failed'
                        ? 'err'
                        : task.transfer_state === 'transferred'
                          ? 'ok'
                          : 'accent'
                    const cloudStageHint =
                      task.transfer_state === 'pending'
                        ? task.status === '2'
                          ? '云端已完成 · 等待整理'
                          : task.status === '1'
                            ? '云端下载中'
                            : '云端排队中'
                        : null
                    return (
                      <div key={task.id} className="px-4 py-3 flex flex-col sm:flex-row sm:items-center justify-between gap-3 hover:bg-[var(--tile-bg)]/35 transition-colors">
                        <div className="min-w-0 flex-1 space-y-1.5">
                          <div className="flex items-center gap-2 flex-wrap">
                            <Badge tone={badgeTone}>
                              {formatTransferStateLabel(task.transfer_state)}
                            </Badge>
                            {cloudStageHint && (
                              <span className="mp-text-ui text-[var(--fg-muted)]">{cloudStageHint}</span>
                            )}
                            <span className="text-[13px] font-medium text-[var(--fg-primary)] truncate mp-privacy">
                              {task.name || task.info_hash}
                            </span>
                          </div>
                          <ProgressBar value={task.percent} tone={progressTone} />
                          {task.last_error && (
                            <p
                              className={cn(
                                'text-xs mp-privacy',
                                task.transfer_state === 'failed' ? 'text-[var(--status-err)]' : 'text-[var(--fg-muted)]',
                              )}
                            >
                              {task.last_error}
                            </p>
                          )}
                        </div>
                        <div className="flex items-center gap-1.5 shrink-0 text-xs tabular-nums text-[var(--fg-muted)]">
                          <span className="mr-1">{Number.isFinite(task.percent) ? `${task.percent.toFixed(0)}%` : '—'}</span>
                          {isTerminalRetryable && (
                            <Button
                              size="xs"
                              variant="secondary"
                              className="mp-touch-target"
                              loading={retryOfflineMut.isPending && retryOfflineMut.variables === task.id}
                              onClick={() => retryOfflineMut.mutate(task.id)}
                            >
                              重试
                            </Button>
                          )}
                          {task.transfer_state === 'failed' && (
                            <Button
                              size="xs"
                              variant="secondary"
                              className="mp-touch-target"
                              onClick={() => openLogModal({ scope: 'cloud115', traceId: task.trace_id, search: task.info_hash })}
                            >
                              查日志
                            </Button>
                          )}
                          <Button
                            size="xs"
                            variant="ghost"
                            className="mp-touch-target text-[var(--fg-muted)] hover:text-[var(--status-err)]"
                            aria-label={`删除离线任务 ${task.name || task.info_hash}`}
                            loading={deleteOfflineMut.isPending && deleteOfflineMut.variables === task.id}
                            onClick={() => deleteOfflineMut.mutate(task.id)}
                          >
                            <Trash2 className="h-3.5 w-3.5" />
                          </Button>
                        </div>
                      </div>
                    )
                  })}
                </div>
              )}
            </section>
          </div>
        </div>
      )}

      {/* ==================== Tab 2：STRM 维护 ==================== */}
      {activeTab === 'strm' && (
        <div key="cloud-tab-strm" className="mp-anim-tab-in">
          <StrmManagementTab
            lastSyncAt={guard?.last_sync_at}
            onOpenCleanOrphan={() => setCleanOrphanOpen(true)}
            onTriggerLifeEvent={() => lifeEventMut.mutate()}
            lifeEventPending={lifeEventMut.isPending}
            onTriggerAudit={() => runAuditMut.mutate(false)}
            auditPending={runAuditMut.isPending}
          />
        </div>
      )}

      {/* ==================== Tab 3：302 反代（顶部实时指标 + 宽屏两列参数/增强工作台） ==================== */}
      {activeTab === 'neowarp' && (
        <div key="cloud-tab-neowarp" className="space-y-4 mp-anim-tab-in">
          {neoWarpConfigQ.isError && (
            <div className="mp-card px-4 py-3 flex flex-wrap items-center justify-between gap-2 text-xs text-[var(--status-err)]">
              <div className="flex items-center gap-2 min-w-0">
                <ShieldAlert className="h-4 w-4 shrink-0" />
                <span>
                  加载 302 反代配置失败，已禁用保存与启动以防默认值覆盖线上配置：
                  {neoWarpConfigQ.error instanceof Error ? neoWarpConfigQ.error.message : '请重试'}
                </span>
              </div>
              <Button size="xs" variant="secondary" loading={neoWarpConfigQ.isFetching} onClick={() => void neoWarpConfigQ.refetch()}>
                <RefreshCw className="h-3 w-3" /> 重试
              </Button>
            </div>
          )}
          {/* 1. 顶部主控与实时指标总览（无框数据带，零嵌套指标盒） */}
          <section className="mp-setting-card overflow-hidden">
            <header className="flex flex-wrap items-center justify-between gap-3 px-4 sm:px-[18px] py-3 border-b border-[var(--mp-hairline)]">
              <div className="flex items-start gap-2 min-w-0">
                <Zap className="h-4 w-4 text-[var(--accent-text)] shrink-0 mt-0.5" />
                <div className="min-w-0">
                  <div className="flex items-center gap-2 flex-wrap">
                    <h2 className="text-sm font-semibold tracking-[-0.01em] text-[var(--fg-primary)] leading-5">
                      Neo-Warp 极速直链引擎
                    </h2>
                    <Badge tone={warp?.enabled ? 'ok' : 'neutral'} className="tabular-nums">
                      {warp?.enabled ? (
                        warp.listen_port ? <span className="mp-privacy">:{warp.listen_port}</span> : '运行中'
                      ) : '已停止'}
                    </Badge>
                    {neoWarpDirtyCount > 0 && (
                      <Badge tone="warn" className="tabular-nums">
                        未保存 {neoWarpDirtyCount} 项
                      </Badge>
                    )}
                  </div>
                  <p className="mt-0.5 text-xs text-[var(--fg-muted)] leading-4">
                    拦截 Emby / Jellyfin 播放请求，将云盘视频通过 302 反代直连转交给播放器原画秒开
                  </p>
                </div>
              </div>
              <div className="flex items-center gap-2 shrink-0">
                <Button
                  size="sm"
                  variant={warp?.enabled ? 'danger' : 'primary'}
                  loading={toggleWarpMut.isPending}
                  disabled={!warp?.enabled && !canStartNeoWarp}
                  title={
                    !warp?.enabled && !canStartNeoWarp
                      ? neoWarpConfigQ.isError
                        ? '反代配置加载失败，请先重试加载后再启动'
                        : '正在加载 302 反代配置…'
                      : undefined
                  }
                  onClick={() => {
                    if (warp?.enabled) {
                      setStopWarpConfirmOpen(true)
                    } else if (canStartNeoWarp) {
                      toggleWarpMut.mutate(true)
                    }
                  }}
                >
                  <Power className="h-3.5 w-3.5" />
                  {warp?.enabled ? '停止反代' : '启动反代'}
                </Button>
              </div>
            </header>

            <div className="grid grid-cols-2 sm:grid-cols-3 lg:grid-cols-6 divide-y sm:divide-y-0 lg:divide-x divide-[var(--mp-hairline)]">
              <div className="px-4 py-3">
                <div className="mp-text-ui text-[var(--fg-muted)]">今日 302</div>
                <div className="mt-0.5 text-base font-semibold tabular-nums text-[var(--fg-primary)] mp-privacy">
                  {warp?.requests_today ?? 0}
                </div>
              </div>
              <div className="px-4 py-3">
                <div className="mp-text-ui text-[var(--fg-muted)]">缓存命中率</div>
                <div className="mt-0.5 text-base font-semibold tabular-nums text-[var(--fg-primary)] mp-privacy">
                  {formatPercentSafe(warp?.redirect_hit_rate)}
                </div>
              </div>
              <div className="px-4 py-3">
                <div className="mp-text-ui text-[var(--fg-muted)]">预热命中率</div>
                <div className="mt-0.5 text-base font-semibold tabular-nums text-[var(--status-ok)] mp-privacy">
                  {formatPercentSafe(warp?.preheat_hit_rate)}
                </div>
              </div>
              <div className="px-4 py-3">
                <div className="mp-text-ui text-[var(--fg-muted)]">平均起播</div>
                <div className="mt-0.5 text-base font-semibold tabular-nums text-[var(--accent-text)] mp-privacy">
                  {warp && warp.avg_latency_ms !== null ? formatTimeMs(warp.avg_latency_ms) : '—'}
                </div>
              </div>
              <div className="px-4 py-3">
                <div className="mp-text-ui text-[var(--fg-muted)]">MediaInfo 缓存</div>
                <div className="mt-0.5 text-base font-semibold tabular-nums text-[var(--fg-primary)] mp-privacy">
                  {warp?.mediainfo_cached ?? 0}
                  {warp && warp.mediainfo_pending > 0 ? (
                    <span className="text-xs text-[var(--fg-muted)] ml-1">/{warp.mediainfo_pending}</span>
                  ) : null}
                </div>
              </div>
              <div className="px-4 py-3">
                <div className="mp-text-ui text-[var(--fg-muted)]">阻断探测</div>
                <div className="mt-0.5 text-base font-semibold tabular-nums text-[var(--fg-primary)] mp-privacy">
                  {warp?.ffprobe_blocked_today ?? 0}
                </div>
              </div>
            </div>
          </section>

          {/* 2. 宽屏两列 Bento：左 7 列接入与路由策略 | 右 5 列直连与播放增强 */}
          <div className="grid grid-cols-1 xl:grid-cols-12 gap-4 items-stretch">
            <section className="mp-setting-card overflow-hidden xl:col-span-7 flex flex-col">
              <header className="px-4 sm:px-[18px] py-2.5 border-b border-[var(--mp-hairline)] flex items-center justify-between gap-2">
                <h3 className="text-sm font-semibold text-[var(--fg-primary)]">接入与路由策略</h3>
              </header>
              <div className="p-4 sm:p-[18px] space-y-4 flex-1">
                <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
                  <div>
                    <Label htmlFor={`${formId}-neowarp-port`}>监听端口</Label>
                    <NumberInput
                      id={`${formId}-neowarp-port`}
                      min={1}
                      max={65535}
                      value={neoWarpForm.port}
                      onValueChange={v => setNeoWarpForm(prev => ({ ...prev, port: v }))}
                      inputClassName="mp-privacy"
                    />
                  </div>
                  <div>
                    <Label htmlFor={`${formId}-neowarp-server-type`}>上游服务器类型</Label>
                    <Select
                      id={`${formId}-neowarp-server-type`}
                      value={neoWarpForm.server_type}
                      onValueChange={v =>
                        setNeoWarpForm(prev => ({
                          ...prev,
                          server_type: v === 'jellyfin' ? 'jellyfin' : v === 'ugreen' ? 'ugreen' : 'emby',
                        }))
                      }
                      options={[
                        { value: 'emby', label: 'Emby' },
                        { value: 'jellyfin', label: 'Jellyfin' },
                        { value: 'ugreen', label: '绿联影视（9443 媒体库服务）' },
                      ]}
                    />
                  </div>
                </div>

                <div>
                  <Label htmlFor={`${formId}-neowarp-upstream-url`}>上游媒体服务器地址</Label>
                  <div className="flex flex-col sm:flex-row gap-2">
                    <Input
                      id={`${formId}-neowarp-upstream-url`}
                      value={neoWarpForm.upstream_url}
                      onChange={e => setNeoWarpForm(prev => ({ ...prev, upstream_url: e.target.value }))}
                      placeholder={
                        neoWarpForm.server_type === 'ugreen'
                          ? 'https://192.168.1.10:9443'
                          : 'http://192.168.1.10:8096'
                      }
                      className="font-mono text-xs flex-1 min-w-0 mp-privacy"
                    />
                    {neoWarpServers.length > 0 && (
                      <Select
                        aria-label="从已配置媒体服务器填入"
                        value={selectedNeoWarpServer}
                        placeholder="从媒体服填入"
                        onValueChange={name => {
                          const found = neoWarpServers.find(s => String(s.name || '') === name)
                          if (found) {
                            const ft = String(found.type || 'emby').toLowerCase()
                            setNeoWarpForm(prev => ({
                              ...prev,
                              upstream_server: String(found.name || prev.upstream_server),
                              server_type: ft === 'jellyfin' ? 'jellyfin' : ft === 'ugreen' ? 'ugreen' : 'emby',
                              upstream_url: String(found.config?.host || prev.upstream_url),
                              upstream_insecure_skip_verify:
                                ft === 'ugreen' ? true : prev.upstream_insecure_skip_verify,
                            }))
                          }
                        }}
                        options={neoWarpServers
                          .filter(s => Boolean(s.name))
                          .map(s => ({
                            value: String(s.name),
                            label: String(s.name),
                          }))}
                        className="w-full sm:w-36 shrink-0"
                        valueClassName={selectedNeoWarpServer ? 'mp-privacy' : undefined}
                      />
                    )}
                  </div>
                </div>

                <div className="grid grid-cols-1 sm:grid-cols-2 gap-4 pt-3 border-t border-[var(--mp-hairline)]">
                  <div>
                    <Label htmlFor={`${formId}-neowarp-ip-bucket`}>直链缓存隔离策略</Label>
                    <Select
                      id={`${formId}-neowarp-ip-bucket`}
                      value={neoWarpForm.ip_bucket_mode}
                      onValueChange={v =>
                        setNeoWarpForm(prev => ({
                          ...prev,
                          ip_bucket_mode: v === 'client_ip' ? 'client_ip' : 'server_egress',
                        }))
                      }
                      options={[
                        { value: 'server_egress', label: '单出口共享缓存' },
                        { value: 'client_ip', label: '按客户端 IP 隔离' },
                      ]}
                    />
                  </div>
                  <div>
                    <Label htmlFor={`${formId}-neowarp-lead-seconds`}>下一集预热提前</Label>
                    <NumberInput
                      id={`${formId}-neowarp-lead-seconds`}
                      min={30}
                      unit="秒"
                      value={neoWarpForm.lead_seconds}
                      onValueChange={v => setNeoWarpForm(prev => ({ ...prev, lead_seconds: v }))}
                    />
                  </div>
                  <div>
                    <Label htmlFor={`${formId}-neowarp-ua-mode`}>播放器客户端放行策略（UA）</Label>
                    <Select
                      id={`${formId}-neowarp-ua-mode`}
                      value={neoWarpForm.ua_mode}
                      onValueChange={v =>
                        setNeoWarpForm(prev => ({
                          ...prev,
                          ua_mode: v === 'whitelist' || v === 'blacklist' ? v : 'off',
                        }))
                      }
                      options={[
                        { value: 'off', label: '全部放行' },
                        { value: 'whitelist', label: '仅放行白名单' },
                        { value: 'blacklist', label: '拦截黑名单' },
                      ]}
                    />
                  </div>
                  <div>
                    <Label htmlFor={`${formId}-neowarp-ua-list`}>客户端标识关键词（逗号分隔）</Label>
                    <Input
                      id={`${formId}-neowarp-ua-list`}
                      value={neoWarpForm.ua_list}
                      onChange={e => setNeoWarpForm(prev => ({ ...prev, ua_list: e.target.value }))}
                      placeholder="Infuse,VidHub,SenPlayer"
                    />
                  </div>
                </div>
              </div>
            </section>

            <section className="mp-setting-card overflow-hidden xl:col-span-5 flex flex-col">
              <header className="px-4 sm:px-[18px] py-3 border-b border-[var(--mp-hairline)] flex items-center justify-between gap-2">
                <h3 className="text-[14px] font-semibold text-[var(--fg-primary)]">直连与播放增强</h3>
                <span className="text-xs text-[var(--fg-muted)]">实时拦截与播放器优化</span>
              </header>
              <div className="p-4 sm:p-[18px] space-y-3 flex-1">
                {(
                  [
                    {
                      key: 'disable_strm_transcode' as const,
                      title: 'STRM 强制直连禁转码',
                      desc: '拦截服务端转码决策，强制客户端走 302 直连原画播放',
                    },
                    {
                      key: 'block_ffprobe' as const,
                      title: '命中缓存跳过媒体探测（ffprobe）',
                      desc: '已有媒体信息缓存时跳过二次探测，消除起播卡顿',
                    },
                    {
                      key: 'detail_preheat' as const,
                      title: '详情页预解析直链',
                      desc: '打开影视详情页时提前预热云盘直链与分片信息',
                    },
                    {
                      key: 'web_cors_patch' as const,
                      title: 'Web 跨域与外置播放器',
                      desc: '注入网页端直链放行与 Infuse / IINA / PotPlayer 唤起支持',
                    },
                    {
                      key: 'subtitle_srt_to_ass' as const,
                      title: 'Emby 外挂字幕自动美化（SRT → ASS）',
                      desc: '动态将纯文本 SRT 外挂字幕增强渲染为统一居中样式 ASS',
                    },
                    {
                      key: 'upstream_insecure_skip_verify' as const,
                      title: '跳过上游自签 HTTPS 证书校验',
                      desc: '对接绿联 9443 等局域网自签名 HTTPS 媒体库服务时建议开启',
                    },
                  ] as const
                ).map(item => (
                  <label
                    key={item.key}
                    className="mp-well px-3.5 py-2.5 flex items-center justify-between gap-3 cursor-pointer select-none hover:bg-[var(--tile-hover-bg)] transition-colors"
                  >
                    <div className="min-w-0">
                      <div className="text-[13px] font-medium text-[var(--fg-primary)] leading-4">{item.title}</div>
                      <div className="mt-0.5 text-xs text-[var(--fg-muted)] leading-4">{item.desc}</div>
                    </div>
                    <Switch
                      aria-label={item.title}
                      checked={neoWarpForm[item.key]}
                      onCheckedChange={checked => setNeoWarpForm(prev => ({ ...prev, [item.key]: checked }))}
                    />
                  </label>
                ))}
              </div>
            </section>
          </div>

          <UnsavedChangesBar
            visible={neoWarpDirtyCount > 0}
            count={neoWarpDirtyCount}
            saving={saveNeoWarpMut.isPending}
            saveDisabled={!canStartNeoWarp}
            onSave={async () => {
              await saveNeoWarpMut.mutateAsync()
            }}
            onDiscard={() => setNeoWarpForm(neoWarpBaseline)}
          />
        </div>
      )}

      {/* ==================== Tab 4：同步删除（含 Scripter-X 一键配置） ==================== */}
      {activeTab === 'sync-delete' && (
        <div key="cloud-tab-sync-delete" className="mp-anim-tab-in">
          <SyncDeleteTab
            records={deleteRecords}
            recordsLoading={deleteConfirmQ.isLoading}
            recordsError={deleteConfirmQ.isError ? deleteConfirmQ.error : null}
            recordsFetching={deleteConfirmQ.isFetching}
            onRefreshRecords={() => void deleteConfirmQ.refetch()}
            onDirtyChange={setSyncDeleteDirtyCount}
          />
        </div>
      )}

      {/* ==================== Tab 5：参数设置（顶部双通道授权 + 3 组可折叠手风琴分区） ==================== */}
      {activeTab === 'settings' && (() => {
        const activeStrmPresetLabel =
          STRM_TEMPLATE_PRESETS.find(p => strmPolicy.strm_url_template.trim() === p.template)?.label.replace(
            '（推荐）',
            '',
          ) || '自定义模板'
        const activeUploadStrategyLabel =
          uploadPolicy.non_rapid_strategy === 'delay_then_upload'
            ? '延迟等待秒传'
            : uploadPolicy.non_rapid_strategy === 'rapid_only'
              ? '仅允许秒传'
              : '立即上传'
        const ratePanelId = `${formId}-settings-panel-rate`
        const strmPanelId = `${formId}-settings-panel-strm`
        const uploadPanelId = `${formId}-settings-panel-upload`

        return (
        <div key="cloud-tab-settings" className="space-y-4 mp-anim-tab-in">
          {(rateConfigQ.isError || uploadPolicyQ.isError) && (
            <div className="mp-card px-4 py-3 flex flex-wrap items-center justify-between gap-2 text-xs text-[var(--status-err)]">
              <div className="flex items-center gap-2 min-w-0">
                <ShieldAlert className="h-4 w-4 shrink-0" />
                <span>
                  部分云盘/STRM 配置读取失败，已禁用保存以防默认值覆盖线上配置。
                </span>
              </div>
              <Button
                size="xs"
                variant="secondary"
                loading={rateConfigQ.isFetching || uploadPolicyQ.isFetching}
                onClick={() => {
                  if (rateConfigQ.isError) void rateConfigQ.refetch()
                  if (uploadPolicyQ.isError) void uploadPolicyQ.refetch()
                }}
              >
                <RefreshCw className="h-3 w-3" /> 重试
              </Button>
            </div>
          )}

          {/* 1. 双通道授权紧凑状态条 + 存储账号设置直达链接 */}
          <section className="mp-setting-card overflow-hidden">
            <div className="grid grid-cols-1 lg:grid-cols-2 divide-y lg:divide-y-0 lg:divide-x divide-[var(--mp-hairline)]">
              <div className="px-4 sm:px-[18px] py-3 flex flex-wrap items-center justify-between gap-3">
                <div className="flex items-center gap-2 min-w-0">
                  <KeyRound className="h-4 w-4 text-[var(--fg-secondary)] shrink-0" />
                  <div className="min-w-0">
                    <div className="flex items-center gap-2 flex-wrap">
                      <span className="text-sm font-semibold text-[var(--fg-primary)]">115 OpenAPI</span>
                      <Badge tone={hasOpenAPI ? 'ok' : 'neutral'}>{hasOpenAPI ? '已登录' : '未授权'}</Badge>
                    </div>
                    <div className="text-xs text-[var(--fg-muted)] truncate mp-privacy">
                      {account?.user_name || (hasOpenAPI ? '令牌有效' : '用于稳定上传与目录同步')}
                      {openApiAppId ? ` · AppID ${openApiAppId}` : ''}
                    </div>
                  </div>
                </div>
                <div className="flex items-center gap-1.5 shrink-0">
                  <Button size="xs" variant="ghost" className="mp-touch-target" onClick={() => openQrModal('pkce')}>
                    PKCE 自建
                  </Button>
                  <Button
                    size="xs"
                    variant={hasOpenAPI ? 'secondary' : 'primary'}
                    className="mp-touch-target"
                    onClick={() => openQrModal('oauth')}
                  >
                    <QrCode className="h-3 w-3" />
                    {hasOpenAPI ? '重新授权' : '扫码登录'}
                  </Button>
                </div>
              </div>

              <div className="px-4 sm:px-[18px] py-3 flex flex-wrap items-center justify-between gap-3">
                <div className="flex items-center gap-2 min-w-0">
                  <Cookie className="h-4 w-4 text-[var(--fg-secondary)] shrink-0" />
                  <div className="min-w-0">
                    <div className="flex items-center gap-2 flex-wrap">
                      <span className="text-sm font-semibold text-[var(--fg-primary)]">115 Cookie</span>
                      <Badge tone={cookieExpired ? 'err' : hasCookie ? 'ok' : isUnconfigured ? 'neutral' : 'warn'}>
                        {cookieExpired
                          ? `已过期${cookieAppsSummary ? ` · ${cookieAppsSummary}` : ''}`
                          : hasCookie
                            ? `已登录${cookieAppsSummary ? ` · ${cookieAppsSummary}` : ''}`
                            : '未登录'}
                      </Badge>
                    </div>
                    <div
                      className="text-xs text-[var(--fg-muted)] truncate"
                      title={cookieExpired ? cookieAuthError || '登录会话已失效，请重新登录' : undefined}
                    >
                      {cookieExpired
                        ? cookieAuthError || 'Cookie 登录态已失效，请重新扫码或更新 Cookie'
                        : hasCookie
                          ? `已激活 ${Math.max(cookieApps.length, 1)} 个终端凭证，优先承担 302 极速直链`
                          : '302 极速直链主通道，支持多端扫码或手动填写'}
                    </div>
                  </div>
                </div>
                <div className="flex items-center gap-1.5 shrink-0">
                  {hasCookie &&
                    (confirmClearCookie ? (
                      <>
                        <Button
                          size="xs"
                          variant="danger"
                          className="mp-touch-target"
                          loading={clearCookieMut.isPending}
                          onClick={() => clearCookieMut.mutate()}
                        >
                          确认删除
                        </Button>
                        <Button
                          size="xs"
                          variant="ghost"
                          className="mp-touch-target"
                          disabled={clearCookieMut.isPending}
                          onClick={() => setConfirmClearCookie(false)}
                        >
                          取消
                        </Button>
                      </>
                    ) : (
                      <Button
                        size="xs"
                        variant="ghost"
                        className="mp-touch-target text-[var(--status-err)] hover:bg-[var(--status-err-soft)] hover:text-[var(--status-err)]"
                        disabled={clearCookieMut.isPending}
                        onClick={() => setConfirmClearCookie(true)}
                      >
                        <Trash2 className="h-3 w-3" />
                        删除 Cookie
                      </Button>
                    ))}
                  <Button
                    size="xs"
                    variant={hasCookie && !cookieExpired ? 'secondary' : 'primary'}
                    className="mp-touch-target shrink-0"
                    onClick={() => {
                      setConfirmClearCookie(false)
                      openQrModal('cookie')
                    }}
                  >
                    <QrCode className="h-3 w-3" />
                    {cookieExpired ? '重新登录 Cookie' : hasCookie ? '管理 Cookie' : '扫码 / 填 Cookie'}
                  </Button>
                </div>
              </div>
            </div>

            <div className="px-4 sm:px-[18px] py-2 border-t border-[var(--mp-hairline)] bg-[var(--surface-recessed)]/60 flex flex-wrap items-center justify-between gap-2 text-xs">
              <span className="text-[var(--fg-muted)]">
                添加或编辑多网盘存储凭据（115 / 移动云盘 / 阿里云盘 / OpenList）请前往系统存储设置。
              </span>
              <button
                type="button"
                onClick={() =>
                  confirmLeave(() => {
                    if (activeDirtyCount > 0) discardActiveTabChanges()
                    navigate('/settings?tab=storage')
                  })
                }
                className="mp-touch-target inline-flex items-center gap-1 font-medium text-[var(--accent-text)] hover:underline cursor-pointer shrink-0"
              >
                <span>管理 115 / 移动云盘账号授权</span>
                <ArrowRight className="h-3.5 w-3.5" />
              </button>
            </div>
          </section>

          {/* 分区 1（默认展开）：115 播放与请求限速 */}
          <section className="mp-setting-card overflow-hidden">
            <header className="flex items-center justify-between gap-2 px-4 sm:px-[18px] py-3">
              <button
                type="button"
                aria-expanded={settingsOpenSections.rate}
                aria-controls={ratePanelId}
                onClick={() => toggleSettingsSection('rate')}
                className="mp-touch-target flex-1 min-w-0 flex items-center justify-between gap-3 text-left cursor-pointer group"
              >
                <div className="flex items-start gap-2 min-w-0">
                  <ShieldCheck className="h-4 w-4 text-[var(--fg-secondary)] shrink-0 mt-0.5" />
                  <div className="min-w-0">
                    <div className="flex items-center gap-2 flex-wrap">
                      <h2 className="text-sm font-semibold tracking-[-0.01em] text-[var(--fg-primary)] leading-5">
                        115 播放与请求限速
                      </h2>
                      <Badge tone={guardTripped ? 'err' : hasOpenAPI || hasCookie ? 'info' : 'neutral'}>
                        {guardTripped ? '限流冷却中' : formatActiveChannelBadge(guard?.active_channel)}
                      </Badge>
                      <Badge tone="neutral" className="tabular-nums">
                        直链 {rateForm.downurl_qps} QPS · 目录 {rateForm.api_qps} QPS · {rateForm.multi_playback ? '多端分身已开' : '单端直链'}
                      </Badge>
                      {rateDirtyCount > 0 && (
                        <Badge tone="warn" className="tabular-nums">
                          未保存 {rateDirtyCount} 项
                        </Badge>
                      )}
                    </div>
                    <p className="mt-0.5 text-xs text-[var(--fg-muted)] leading-4">
                      管理直链通道优先级、请求限流阈值与多设备同时播放分身目录
                    </p>
                  </div>
                </div>
                <span className="shrink-0 text-[var(--fg-muted)] group-hover:text-[var(--fg-primary)] transition-colors">
                  {settingsOpenSections.rate ? (
                    <ChevronDown className="h-4 w-4" />
                  ) : (
                    <ChevronRight className="h-4 w-4" />
                  )}
                </span>
              </button>
            </header>

            <Collapsible open={settingsOpenSections.rate}>
              <div
                id={ratePanelId}
                className="px-4 sm:px-[18px] pb-4 sm:pb-[18px] pt-3.5 border-t border-[var(--mp-hairline)] space-y-4"
              >
                {guardTripped && (
                  <div className="flex flex-wrap items-center justify-between gap-2 pb-3 border-b border-[var(--mp-hairline)] text-xs text-[var(--status-err)]">
                    <span className="inline-flex items-center gap-1.5 min-w-0">
                      <StatusDot status="err" pulse />
                      <span className="truncate">{guard?.reason || '当前处于限流冷却保护中'}</span>
                    </span>
                    {guardCooldownText && <span className="tabular-nums mp-text-ui shrink-0">冷却至 {guardCooldownText}</span>}
                  </div>
                )}

                <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-4">
                  <div>
                    <Label htmlFor={`${formId}-rate-channel-priority`}>直链通道优先级</Label>
                    <Select
                      id={`${formId}-rate-channel-priority`}
                      value={rateForm.channel_priority}
                      onValueChange={v =>
                        setRateForm(prev => ({ ...prev, channel_priority: normalizePriority(v) }))
                      }
                      options={[
                        { value: 'cookie_first', label: 'Cookie 优先，OpenAPI 兜底' },
                        { value: 'openapi_first', label: 'OpenAPI 优先，Cookie 兜底' },
                        { value: 'openapi_only', label: '仅 OpenAPI' },
                        { value: 'cookie_only', label: '仅 Cookie' },
                      ]}
                    />
                    <p className="mt-1 text-xs text-[var(--fg-muted)] leading-4">
                      播放获取直链时的首选通道与异常回退顺序
                    </p>
                  </div>
                  <div>
                    <Label htmlFor={`${formId}-rate-cooldown`}>触发限流冷却上限</Label>
                    <NumberInput
                      id={`${formId}-rate-cooldown`}
                      min={1}
                      max={240}
                      unit="分钟"
                      value={rateForm.cloudguard_cooldown_min}
                      onValueChange={v => setRateForm(prev => ({ ...prev, cloudguard_cooldown_min: v }))}
                    />
                    <p className="mt-1 text-xs text-[var(--fg-muted)] leading-4">
                      遇到 115 频率风控时的阶梯冷却封顶时长
                    </p>
                  </div>
                  <div>
                    <Label htmlFor={`${formId}-rate-api-qps`}>目录浏览速率上限</Label>
                    <NumberInput
                      id={`${formId}-rate-api-qps`}
                      min={0.5}
                      max={10}
                      step={0.5}
                      unit="QPS"
                      value={rateForm.api_qps}
                      onValueChange={v => setRateForm(prev => ({ ...prev, api_qps: v }))}
                    />
                    <p className="mt-1 text-xs text-[var(--fg-muted)] leading-4">
                      每秒目录列表请求上限（平滑单发，建议 2–3 QPS）
                    </p>
                  </div>
                  <div>
                    <Label htmlFor={`${formId}-rate-downurl-qps`}>直链请求速率上限</Label>
                    <NumberInput
                      id={`${formId}-rate-downurl-qps`}
                      min={0.5}
                      max={10}
                      step={0.5}
                      unit="QPS"
                      value={rateForm.downurl_qps}
                      onValueChange={v => setRateForm(prev => ({ ...prev, downurl_qps: v }))}
                    />
                    <p className="mt-1 text-xs text-[var(--fg-muted)] leading-4">
                      每秒获取播放直链上限（原 downurl QPS）
                    </p>
                  </div>
                </div>

                {/* 多端播放独立直链（分身播放） */}
                <div className="pt-3.5 border-t border-[var(--mp-hairline)] space-y-3">
                  <div className="flex items-center justify-between gap-3">
                    <div className="min-w-0">
                      <div className="text-[13px] font-medium text-[var(--fg-primary)]">多端同时播放分身</div>
                      <p className="mt-0.5 text-xs text-[var(--fg-muted)] leading-4">
                        多台设备同时播同一文件时，自动在 115 临时目录秒复制副本签发独立直链并定时清理
                      </p>
                    </div>
                    <Switch
                      checked={rateForm.multi_playback}
                      onCheckedChange={checked => setRateForm(prev => ({ ...prev, multi_playback: checked }))}
                      aria-label="多端同时播放分身"
                    />
                  </div>
                  {rateForm.multi_playback && (
                    <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
                      <div>
                        <Label htmlFor={`${formId}-multi-temp-dir`}>分身临时目录（115）</Label>
                        <Input
                          id={`${formId}-multi-temp-dir`}
                          value={rateForm.multi_playback_temp_dir}
                          placeholder="/TempStream"
                          className="font-mono text-xs mp-privacy"
                          onChange={e =>
                            setRateForm(prev => ({ ...prev, multi_playback_temp_dir: e.target.value }))
                          }
                        />
                      </div>
                      <div>
                        <Label htmlFor={`${formId}-multi-delete-delay`}>副本清理延迟（填 0 表示 60 秒后自动清理）</Label>
                        <NumberInput
                          id={`${formId}-multi-delete-delay`}
                          min={0}
                          max={1440}
                          unit="分钟"
                          value={rateForm.multi_playback_delete_delay}
                          onValueChange={v =>
                            setRateForm(prev => ({ ...prev, multi_playback_delete_delay: v }))
                          }
                        />
                      </div>
                    </div>
                  )}
                </div>
              </div>
            </Collapsible>
          </section>

          {/* 分区 2（默认折叠）：STRM 生成与路径模板 */}
          <section className="mp-setting-card overflow-hidden">
            <header className="flex flex-wrap items-center justify-between gap-2 px-4 sm:px-[18px] py-3">
              <button
                type="button"
                aria-expanded={settingsOpenSections.strm}
                aria-controls={strmPanelId}
                onClick={() => toggleSettingsSection('strm')}
                className="mp-touch-target flex-1 min-w-0 flex items-center justify-between gap-3 text-left cursor-pointer group"
              >
                <div className="flex items-start gap-2 min-w-0">
                  <FileCode2 className="h-4 w-4 text-[var(--fg-secondary)] shrink-0 mt-0.5" />
                  <div className="min-w-0">
                    <div className="flex items-center gap-2 flex-wrap">
                      <h2 className="text-sm font-semibold tracking-[-0.01em] text-[var(--fg-primary)] leading-5">
                        STRM 生成与路径模板
                      </h2>
                      <Badge tone="neutral" className="tabular-nums">
                        {activeStrmPresetLabel} · 监听 {strmPolicy.lifeevent_interval_sec}s · {strmPolicy.strm_follow_subtitles ? '同步外挂字幕' : '仅视频'}
                      </Badge>
                      {strmDirtyCount > 0 && (
                        <Badge tone="warn" className="tabular-nums">
                          未保存 {strmDirtyCount} 项
                        </Badge>
                      )}
                    </div>
                    <p className="mt-0.5 text-xs text-[var(--fg-muted)] leading-4">
                      配置本地 STRM 根目录、云盘变更实时监听、定时巡检与直链路径模板
                    </p>
                  </div>
                </div>
                <span className="shrink-0 text-[var(--fg-muted)] group-hover:text-[var(--fg-primary)] transition-colors">
                  {settingsOpenSections.strm ? (
                    <ChevronDown className="h-4 w-4" />
                  ) : (
                    <ChevronRight className="h-4 w-4" />
                  )}
                </span>
              </button>
              <div className="flex items-center gap-1.5 shrink-0">
                <Button
                  size="xs"
                  variant="secondary"
                  className="mp-touch-target"
                  loading={lifeEventMut.isPending}
                  onClick={() => lifeEventMut.mutate()}
                >
                  <RefreshCw className="h-3 w-3" />
                  立即同步
                </Button>
              </div>
            </header>

            <Collapsible open={settingsOpenSections.strm}>
              <div
                id={strmPanelId}
                className="px-4 sm:px-[18px] pb-4 sm:pb-[18px] pt-3.5 border-t border-[var(--mp-hairline)] space-y-5"
              >
                {/* 2.1 STRM 根目录与云盘同步巡检 */}
                <div className="space-y-4">
                  <div className="grid grid-cols-1 lg:grid-cols-12 gap-4 items-start">
                    <div className="lg:col-span-6">
                      <Label htmlFor={`${formId}-strm-output-dir`}>STRM 本地输出根目录</Label>
                      <div className="flex items-center gap-1.5">
                        <Input
                          id={`${formId}-strm-output-dir`}
                          value={strmPolicy.strm_output_dir}
                          onChange={e => setStrmPolicy(prev => ({ ...prev, strm_output_dir: e.target.value }))}
                          placeholder="/media/strm"
                          className="font-mono text-xs flex-1 min-w-0 mp-privacy"
                        />
                        <Button
                          type="button"
                          size="icon"
                          variant="secondary"
                          title="浏览并选择本地 STRM 输出根目录"
                          aria-label="浏览并选择本地 STRM 输出根目录"
                          className="h-8.5 w-8.5 shrink-0"
                          onClick={() => setStrmOutputPickerOpen(true)}
                        >
                          <FolderOpen className="h-3.5 w-3.5" />
                        </Button>
                      </div>
                      <p className="mt-1 text-xs text-[var(--fg-muted)] leading-4">
                        本地存放 .strm 镜像目录树的根文件夹
                      </p>
                    </div>
                    <div className="lg:col-span-3">
                      <Label htmlFor={`${formId}-strm-lifeevent-interval`}>云盘变更实时监听</Label>
                      <NumberInput
                        id={`${formId}-strm-lifeevent-interval`}
                        min={30}
                        unit="秒"
                        value={strmPolicy.lifeevent_interval_sec}
                        onValueChange={v => setStrmPolicy(prev => ({ ...prev, lifeevent_interval_sec: v }))}
                      />
                      <p className="mt-1 text-xs text-[var(--fg-muted)] leading-4">
                        按间隔拉取云盘新增与删改记录（LifeEvent 监听机制）
                      </p>
                    </div>
                    <div className="lg:col-span-3">
                      <Label htmlFor={`${formId}-strm-audit-cron`}>云盘定时巡检</Label>
                      <Input
                        id={`${formId}-strm-audit-cron`}
                        value={strmPolicy.audit_12libs_cron}
                        onChange={e => setStrmPolicy(prev => ({ ...prev, audit_12libs_cron: e.target.value }))}
                        placeholder="0 4 * * *"
                        className="font-mono text-xs"
                      />
                      <p className="mt-1 text-xs text-[var(--fg-muted)] leading-4">
                        Cron 定时核对云盘文件与本地 STRM 一致性
                      </p>
                    </div>
                  </div>

                  <label className="mp-well min-h-[38px] flex items-center justify-between gap-3 px-3 py-2 cursor-pointer select-none hover:bg-[var(--tile-hover-bg)] transition-colors">
                    <span className="text-[13px] font-medium text-[var(--fg-primary)]">
                      上传云盘时伴生外挂字幕同步至 STRM 同目录
                    </span>
                    <Switch
                      checked={strmPolicy.strm_follow_subtitles}
                      onCheckedChange={checked => setStrmPolicy(prev => ({ ...prev, strm_follow_subtitles: checked }))}
                    />
                  </label>
                </div>

                {/* 2.2 STRM 路径与直链模板 */}
                <div className="pt-4 border-t border-[var(--mp-hairline)] space-y-4">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="min-w-0">
                      <h3 className="text-[13px] font-semibold text-[var(--fg-primary)]">STRM 路径与直链模板</h3>
                      <p className="mt-0.5 text-xs text-[var(--fg-muted)]">
                        选择推荐模板或自定义写入 .strm 文件的直链格式
                      </p>
                    </div>
                    {rewriteStrmMut.isPending ? (
                      <Button
                        size="sm"
                        variant="danger"
                        className="mp-touch-target"
                        onClick={handleCancelRewriteStrm}
                      >
                        <Square className="h-3.5 w-3.5" />
                        取消转换
                      </Button>
                    ) : (
                      <Button
                        size="sm"
                        variant="secondary"
                        className="mp-touch-target"
                        onClick={() => setRewriteConfirmOpen(true)}
                        title="保存当前格式并原地原子重写存量 .strm（保留原有修改时间不触发 Emby 全库重扫）"
                      >
                        <RefreshCw className="h-3.5 w-3.5" />
                        转换存量 STRM
                      </Button>
                    )}
                  </div>

                  <div className="grid grid-cols-1 xl:grid-cols-12 gap-4 items-start">
                    <div className="xl:col-span-7 space-y-3">
                      <div
                        role="radiogroup"
                        aria-label="STRM URL 模板预设"
                        onKeyDown={e => {
                          const idx = STRM_TEMPLATE_PRESETS.findIndex(
                            p => strmPolicy.strm_url_template.trim() === p.template,
                          )
                          if (e.key === 'ArrowRight' || e.key === 'ArrowDown') {
                            e.preventDefault()
                            const next = STRM_TEMPLATE_PRESETS[(idx + 1) % STRM_TEMPLATE_PRESETS.length]
                            setStrmPolicy(prev => ({ ...prev, strm_url_template: next.template }))
                          } else if (e.key === 'ArrowLeft' || e.key === 'ArrowUp') {
                            e.preventDefault()
                            const next =
                              STRM_TEMPLATE_PRESETS[(idx <= 0 ? STRM_TEMPLATE_PRESETS.length - 1 : idx - 1)]
                            setStrmPolicy(prev => ({ ...prev, strm_url_template: next.template }))
                          }
                        }}
                        className="grid grid-cols-1 sm:grid-cols-3 gap-2"
                      >
                        {STRM_TEMPLATE_PRESETS.map(preset => {
                          const active = strmPolicy.strm_url_template.trim() === preset.template
                          return (
                            <button
                              key={preset.id}
                              type="button"
                              role="radio"
                              aria-checked={active}
                              onClick={() => setStrmPolicy(prev => ({ ...prev, strm_url_template: preset.template }))}
                              title={preset.desc}
                              className={cn(
                                'rounded-[10px] px-3 py-2 text-left transition-colors cursor-pointer border focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)]/40',
                                active
                                  ? 'bg-[var(--accent-soft)] border-[var(--accent-primary)]/45 text-[var(--accent-text)]'
                                  : 'bg-[var(--surface-recessed)] border-transparent text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)]',
                              )}
                            >
                              <div className="flex items-center justify-between gap-1.5">
                                <span className="text-[12px] font-semibold truncate">{preset.label}</span>
                                {active && <Check className="h-3 w-3 shrink-0 text-[var(--accent-text)]" />}
                              </div>
                              <div className="mt-0.5 text-xs text-[var(--fg-muted)] truncate">{preset.desc}</div>
                            </button>
                          )
                        })}
                      </div>

                      <div className="space-y-1.5">
                        <div className="flex items-center justify-between gap-2">
                          <Label htmlFor={`${formId}-strm-url-template`} className="mb-0">
                            URL 模板表达式（留空默认输出精简直读直链）
                          </Label>
                          {strmPolicy.strm_url_template.includes('{{') &&
                            !strmPolicy.strm_url_template.includes('{{sig}}') && (
                              <span className="mp-text-ui text-[var(--status-warn)]">
                                建议包含 {'{{sig}}'} 以通过重定向签名校验
                              </span>
                            )}
                        </div>
                        <Input
                          ref={strmTemplateInputRef}
                          id={`${formId}-strm-url-template`}
                          value={strmPolicy.strm_url_template}
                          onChange={e => setStrmPolicy(prev => ({ ...prev, strm_url_template: e.target.value }))}
                          placeholder="留空默认极简直链；点击下方变量或选择上方预设快速填充"
                          className="font-mono text-xs mp-privacy"
                        />
                      </div>

                      <div className="flex flex-wrap items-center gap-1.5">
                        <span className="mp-text-ui text-[var(--fg-muted)] mr-0.5">可用变量：</span>
                        {STRM_TEMPLATE_TOKENS.map(item => (
                          <button
                            key={item.token}
                            type="button"
                            onClick={() => insertStrmTemplateToken(item.token)}
                            title={`在光标处插入 ${item.token}（${item.label}）`}
                            className="mp-touch-target h-6 px-2 rounded-md bg-[var(--tile-bg)] hover:bg-[var(--tile-hover-bg)] mp-text-ui text-[var(--fg-secondary)] hover:text-[var(--fg-primary)] inline-flex items-center gap-1 cursor-pointer transition-colors"
                          >
                            <code className="font-mono text-[var(--accent-text)]">{item.token}</code>
                            <span className="mp-text-ui text-[var(--fg-muted)]">{item.label}</span>
                          </button>
                        ))}
                      </div>
                    </div>

                    <div className="xl:col-span-5 mp-well p-4 space-y-3 flex flex-col justify-between">
                      <div className="space-y-1.5">
                        <div className="flex items-center justify-between gap-2 text-xs">
                          <span className="font-medium text-[var(--fg-secondary)]">写入内容实时预览（沙丘2 样例）</span>
                          {strmDraftPreview && (
                            <button
                              type="button"
                              onClick={async () => {
                                const ok = await copyTextToClipboard(strmDraftPreview)
                                if (ok) toast.success('已复制预览 STRM URL')
                                else toast.error('复制预览 STRM URL 失败，请手动选中复制')
                              }}
                              className="mp-touch-target inline-flex items-center gap-1 text-[var(--fg-muted)] hover:text-[var(--fg-primary)] cursor-pointer"
                            >
                              <Copy className="h-3 w-3" />
                              复制
                            </button>
                          )}
                        </div>
                        <div className="rounded-lg bg-[var(--field-bg)] px-2.5 py-2 font-mono text-xs leading-relaxed text-[var(--fg-primary)] break-all select-all min-h-[58px] mp-privacy">
                          {strmDraftPreview || '正在生成实时预览...'}
                        </div>
                      </div>

                      {rewriteStrmMut.isPending ? (
                        <div className="pt-2 border-t border-[var(--mp-hairline)] space-y-2">
                          <div className="flex items-center justify-between gap-2 mp-text-ui text-[var(--accent-text)]">
                            <span className="inline-flex items-center gap-1.5 font-medium">
                              <StatusDot status="accent" pulse />
                              正在原地重写存量 .strm（保留原修改时间）…
                            </span>
                            <span className="tabular-nums text-[var(--fg-muted)]">
                              {strmOverviewTotal > 0 ? `共约 ${strmOverviewTotal} 项` : '处理中'}
                            </span>
                          </div>
                          <div
                            role="progressbar"
                            aria-label="正在转换存量 STRM"
                            className="h-1.5 w-full rounded-full bg-[var(--tile-hover-bg)] overflow-hidden"
                          >
                            <div className="h-full w-full rounded-full bg-[var(--accent-primary)]/75 animate-pulse" />
                          </div>
                        </div>
                      ) : strmRewriteResult ? (
                        <div className="pt-2 border-t border-[var(--mp-hairline)] mp-text-ui tabular-nums text-[var(--fg-secondary)] flex flex-wrap items-center gap-x-3 gap-y-1">
                          <span>
                            转换完成（{formatTimeMs(strmRewriteResult.duration_ms)}，保留修改时间）：
                          </span>
                          <span className="text-[var(--status-ok)]">更新 {strmRewriteResult.updated}</span>
                          <span>未变 {strmRewriteResult.unchanged}</span>
                          {strmRewriteResult.skipped_missing > 0 && (
                            <span className="text-[var(--fg-muted)]">缺失 {strmRewriteResult.skipped_missing}</span>
                          )}
                          {strmRewriteResult.failed > 0 && (
                            <span className="text-[var(--status-err)]">失败 {strmRewriteResult.failed}</span>
                          )}
                        </div>
                      ) : (
                        <div className="pt-2 border-t border-[var(--mp-hairline)] mp-text-ui text-[var(--fg-muted)]">
                          转换存量 .strm 时将原地原子写入并严格恢复原文件修改时间，不会触发 Emby / Jellyfin 重新刮削或全库重扫。
                        </div>
                      )}
                    </div>
                  </div>
                </div>
              </div>
            </Collapsible>
          </section>

          {/* 分区 3（默认折叠）：云端上传与秒传策略 */}
          <section className="mp-setting-card overflow-hidden">
            <header className="flex items-center justify-between gap-2 px-4 sm:px-[18px] py-3">
              <button
                type="button"
                aria-expanded={settingsOpenSections.upload}
                aria-controls={uploadPanelId}
                onClick={() => toggleSettingsSection('upload')}
                className="mp-touch-target flex-1 min-w-0 flex items-center justify-between gap-3 text-left cursor-pointer group"
              >
                <div className="flex items-start gap-2 min-w-0">
                  <Upload className="h-4 w-4 text-[var(--fg-secondary)] shrink-0 mt-0.5" />
                  <div className="min-w-0">
                    <div className="flex items-center gap-2 flex-wrap">
                      <h2 className="text-sm font-semibold tracking-[-0.01em] text-[var(--fg-primary)] leading-5">
                        云端上传与秒传策略
                      </h2>
                      <Badge tone="neutral" className="tabular-nums">
                        {activeUploadStrategyLabel} · 并发 {uploadPolicy.max_upload_tasks} · {uploadPolicy.check_instant_upload ? '预检秒传' : '直接上传'}
                      </Badge>
                      {uploadDirtyCount > 0 && (
                        <Badge tone="warn" className="tabular-nums">
                          未保存 {uploadDirtyCount} 项
                        </Badge>
                      )}
                    </div>
                    <p className="mt-0.5 text-xs text-[var(--fg-muted)] leading-4">
                      控制未命中秒传时的处理策略、分片上传并发数与失败重试机制
                    </p>
                  </div>
                </div>
                <span className="shrink-0 text-[var(--fg-muted)] group-hover:text-[var(--fg-primary)] transition-colors">
                  {settingsOpenSections.upload ? (
                    <ChevronDown className="h-4 w-4" />
                  ) : (
                    <ChevronRight className="h-4 w-4" />
                  )}
                </span>
              </button>
            </header>

            <Collapsible open={settingsOpenSections.upload}>
              <div
                id={uploadPanelId}
                className="px-4 sm:px-[18px] pb-4 sm:pb-[18px] pt-3.5 border-t border-[var(--mp-hairline)] space-y-4"
              >
                {/* 未命中秒传处理方案三选卡片 */}
                <div className="space-y-2">
                  <div className="block text-xs font-medium text-[var(--fg-secondary)] mb-1.5">未命中秒传处理方案</div>
                  <div
                    role="radiogroup"
                    aria-label="未命中秒传处理方案"
                    onKeyDown={e => {
                      const order = ['direct', 'delay_then_upload', 'rapid_only'] as const
                      const curIdx = order.indexOf(uploadPolicy.non_rapid_strategy)
                      if (e.key === 'ArrowRight' || e.key === 'ArrowDown') {
                        e.preventDefault()
                        setUploadPolicy(prev => ({
                          ...prev,
                          non_rapid_strategy: order[(curIdx + 1) % order.length],
                        }))
                      } else if (e.key === 'ArrowLeft' || e.key === 'ArrowUp') {
                        e.preventDefault()
                        setUploadPolicy(prev => ({
                          ...prev,
                          non_rapid_strategy: order[(curIdx - 1 + order.length) % order.length],
                        }))
                      }
                    }}
                    className="grid grid-cols-1 md:grid-cols-3 gap-3"
                  >
                    {(
                      [
                        { value: 'direct', title: '立即上传', desc: '未命中秒传即刻走分片上传' },
                        { value: 'delay_then_upload', title: '延迟等待秒传', desc: '先挂起复检秒传，超时后再上传' },
                        { value: 'rapid_only', title: '仅允许秒传', desc: '未命中跳过，不消耗上行带宽' },
                      ] as const
                    ).map(opt => {
                      const active = uploadPolicy.non_rapid_strategy === opt.value
                      return (
                        <button
                          key={opt.value}
                          type="button"
                          role="radio"
                          aria-checked={active}
                          onClick={() => setUploadPolicy(prev => ({ ...prev, non_rapid_strategy: opt.value }))}
                          className={cn(
                            'rounded-[10px] px-3.5 py-2.5 text-left transition-colors cursor-pointer border focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)]/40',
                            active
                              ? 'bg-[var(--accent-soft)] border-[var(--accent-primary)]/45'
                              : 'bg-[var(--surface-recessed)] border-transparent hover:bg-[var(--tile-hover-bg)]',
                          )}
                        >
                          <div className="flex items-center justify-between gap-2">
                            <span
                              className={cn(
                                'text-[13px] font-semibold',
                                active ? 'text-[var(--accent-text)]' : 'text-[var(--fg-primary)]',
                              )}
                            >
                              {opt.title}
                            </span>
                            {opt.value === 'delay_then_upload' && (
                              <Badge tone={active ? 'accent' : 'neutral'} className="mp-text-ui">
                                推荐
                              </Badge>
                            )}
                          </div>
                          <p className="mt-1 text-xs text-[var(--fg-muted)]">{opt.desc}</p>
                        </button>
                      )
                    })}
                  </div>
                </div>

                {/* 常显核心控制：并发数 + 预校验秒传 */}
                <div className="grid grid-cols-1 sm:grid-cols-2 gap-4 items-end">
                  <div>
                    <Label htmlFor={`${formId}-upload-max-tasks`}>分片上传并发数</Label>
                    <NumberInput
                      id={`${formId}-upload-max-tasks`}
                      min={1}
                      max={6}
                      value={uploadPolicy.max_upload_tasks}
                      onValueChange={v => setUploadPolicy(prev => ({ ...prev, max_upload_tasks: v }))}
                    />
                  </div>
                  <label className="mp-switch-card h-8.5 flex items-center justify-between gap-3 px-3 cursor-pointer select-none">
                    <span className="text-[13px] font-medium text-[var(--fg-primary)] truncate">
                      上传前预校验秒传
                    </span>
                    <Switch
                      checked={uploadPolicy.check_instant_upload}
                      onCheckedChange={checked =>
                        setUploadPolicy(prev => ({ ...prev, check_instant_upload: checked }))
                      }
                    />
                  </label>
                </div>

                {/* 渐进披露：低频高级参数（延迟等待秒传、复检间隔与失败重试）默认折叠 */}
                <div className="border-t border-[var(--mp-hairline)] pt-3">
                  <button
                    type="button"
                    aria-expanded={uploadAdvancedOpen}
                    onClick={() => setUploadAdvancedOpen(v => !v)}
                    className="mp-touch-target w-full flex items-center justify-between gap-2 text-left text-xs font-medium text-[var(--fg-secondary)] hover:text-[var(--fg-primary)] transition-colors cursor-pointer"
                  >
                    <span className="inline-flex items-center gap-1.5">
                      {uploadAdvancedOpen ? (
                        <ChevronDown className="h-3.5 w-3.5 text-[var(--fg-muted)]" />
                      ) : (
                        <ChevronRight className="h-3.5 w-3.5 text-[var(--fg-muted)]" />
                      )}
                      高级参数（延迟等待秒传与失败重试）
                    </span>
                    <span className="mp-text-ui tabular-nums text-[var(--fg-muted)]">
                      重试 {uploadPolicy.upload_retry_count} 次 · 延迟 {uploadPolicy.delay_upload_seconds}s
                    </span>
                  </button>

                  <Collapsible open={uploadAdvancedOpen}>
                    <div className="mt-3 mp-well p-4 space-y-4">
                      <div
                        inert={uploadPolicy.non_rapid_strategy !== 'delay_then_upload' || undefined}
                        aria-disabled={uploadPolicy.non_rapid_strategy !== 'delay_then_upload' || undefined}
                        className={cn(
                          'space-y-3 transition-opacity',
                          uploadPolicy.non_rapid_strategy !== 'delay_then_upload' && 'opacity-50 pointer-events-none',
                        )}
                      >
                        <div className="flex items-center justify-between gap-2">
                          <span className="text-xs font-semibold text-[var(--fg-secondary)]">延迟等待与秒传复检</span>
                          {uploadPolicy.non_rapid_strategy !== 'delay_then_upload' && (
                            <span className="mp-text-ui text-[var(--fg-muted)]">仅「延迟等待秒传」方案生效</span>
                          )}
                        </div>
                        <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-3">
                          <div>
                            <Label htmlFor={`${formId}-upload-delay-sec`}>延迟等待时长</Label>
                            <NumberInput
                              id={`${formId}-upload-delay-sec`}
                              min={0}
                              unit="秒"
                              disabled={uploadPolicy.non_rapid_strategy !== 'delay_then_upload'}
                              value={uploadPolicy.delay_upload_seconds}
                              onValueChange={v => setUploadPolicy(prev => ({ ...prev, delay_upload_seconds: v }))}
                            />
                          </div>
                          <div>
                            <Label htmlFor={`${formId}-upload-instant-interval`}>秒传重试间隔</Label>
                            <NumberInput
                              id={`${formId}-upload-instant-interval`}
                              min={10}
                              unit="秒"
                              disabled={uploadPolicy.non_rapid_strategy !== 'delay_then_upload'}
                              value={uploadPolicy.instant_check_interval}
                              onValueChange={v => setUploadPolicy(prev => ({ ...prev, instant_check_interval: v }))}
                            />
                          </div>
                          <div>
                            <Label htmlFor={`${formId}-upload-instant-count`}>最大秒传重试</Label>
                            <NumberInput
                              id={`${formId}-upload-instant-count`}
                              min={0}
                              max={50}
                              unit="次"
                              disabled={uploadPolicy.non_rapid_strategy !== 'delay_then_upload'}
                              value={uploadPolicy.instant_check_count}
                              onValueChange={v => setUploadPolicy(prev => ({ ...prev, instant_check_count: v }))}
                            />
                          </div>
                          <div>
                            <Label htmlFor={`${formId}-upload-small-threshold`}>小文件直传阈值</Label>
                            <NumberInput
                              id={`${formId}-upload-small-threshold`}
                              min={0}
                              unit="MB"
                              disabled={uploadPolicy.non_rapid_strategy !== 'delay_then_upload'}
                              value={uploadPolicy.small_file_threshold_mb}
                              onValueChange={v => setUploadPolicy(prev => ({ ...prev, small_file_threshold_mb: v }))}
                            />
                          </div>
                        </div>
                        <label className="flex items-center justify-between gap-3 pt-1 cursor-pointer select-none">
                          <span className="text-[13px] text-[var(--fg-secondary)]">
                            等待上传期间先生成本地 STRM
                          </span>
                          <Switch
                            disabled={uploadPolicy.non_rapid_strategy !== 'delay_then_upload'}
                            checked={uploadPolicy.pre_upload_local_strm}
                            onCheckedChange={checked =>
                              setUploadPolicy(prev => ({ ...prev, pre_upload_local_strm: checked }))
                            }
                          />
                        </label>
                      </div>

                      <div className="pt-3 border-t border-[var(--mp-hairline)] space-y-3">
                        <div className="text-xs font-semibold text-[var(--fg-secondary)]">分片上传失败重试</div>
                        <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                          <div>
                            <Label htmlFor={`${formId}-upload-retry-count`}>失败自动重试</Label>
                            <NumberInput
                              id={`${formId}-upload-retry-count`}
                              min={0}
                              max={10}
                              unit="次"
                              value={uploadPolicy.upload_retry_count}
                              onValueChange={v => setUploadPolicy(prev => ({ ...prev, upload_retry_count: v }))}
                            />
                          </div>
                          <div>
                            <Label htmlFor={`${formId}-upload-retry-interval`}>失败重试间隔</Label>
                            <NumberInput
                              id={`${formId}-upload-retry-interval`}
                              min={5}
                              unit="秒"
                              value={uploadPolicy.upload_retry_interval}
                              onValueChange={v => setUploadPolicy(prev => ({ ...prev, upload_retry_interval: v }))}
                            />
                          </div>
                        </div>
                      </div>
                    </div>
                  </Collapsible>
                </div>
              </div>
            </Collapsible>
          </section>

          <UnsavedChangesBar
            visible={settingsDirtyCount > 0}
            count={settingsDirtyCount}
            saving={savingCombinedSettings || saveRateMut.isPending || saveStrmPolicyMut.isPending || saveUploadPolicyMut.isPending}
            saveDisabled={rateConfigQ.isError || uploadPolicyQ.isError}
            onSave={saveAllDirtySettings}
            onDiscard={discardActiveTabChanges}
          />
        </div>
        )
      })()}

      <StoragePathPickerDialog
        open={offlineTargetPickerOpen}
        onOpenChange={setOfflineTargetPickerOpen}
        storage="u115"
        initialPath={offlineSavePath.trim() || '/'}
        storageOptions={[{ value: 'u115', label: '115 网盘' }]}
        presets={u115DirsQ.data || []}
        title="选择 115 离线保存目录"
        description="选择 115 网盘子目录，留空则沿用系统默认离线目录；支持原地新建文件夹。"
        allowClear
        disallowRoot
        onSelect={({ path, fileid }) => {
          const clean = path.trim()
          if (!clean) {
            setOfflineSavePath('')
            setOfflineWpPathId('')
            setOfflineTargetPickerOpen(false)
            return
          }
          if (clean === '/') {
            toast.error('不支持直接离线到 115 根目录，请选择子目录或留空沿用默认目录')
            return false
          }
          setOfflineSavePath(clean)
          setOfflineWpPathId((fileid || '').trim())
          setOfflineTargetPickerOpen(false)
        }}
      />

      <StoragePathPickerDialog
        open={shareTargetPickerOpen}
        onOpenChange={setShareTargetPickerOpen}
        storage="u115"
        initialPath={shareTargetPath.trim() || '/'}
        storageOptions={[{ value: 'u115', label: '115 网盘' }]}
        presets={u115DirsQ.data || []}
        title="选择 115 分享转存目标目录"
        description="请选择 115 网盘子目录（不支持直接转存到根目录 /），支持原地新建文件夹。"
        allowClear={false}
        disallowRoot
        onSelect={({ path }) => {
          const clean = path.trim()
          if (!clean || clean === '/') {
            toast.error('不支持直接转存到 115 根目录，请选择子目录')
            return false
          }
          setShareTargetPath(clean)
          saveStoredShareTargetPath(clean)
          setShareTargetPickerOpen(false)
        }}
      />

      <StoragePathPickerDialog
        open={strmOutputPickerOpen}
        onOpenChange={setStrmOutputPickerOpen}
        storage="local"
        initialPath={strmPolicy.strm_output_dir.trim() || '/'}
        storageOptions={[{ value: 'local', label: '本地存储' }]}
        title="选择 STRM 本地输出根目录"
        description="选择本地存放 .strm 镜像目录树的根文件夹。"
        allowClear={false}
        onSelect={({ path }) => {
          setStrmPolicy(prev => ({ ...prev, strm_output_dir: path }))
          setStrmOutputPickerOpen(false)
        }}
      />

      {/* 115 双通道扫码授权弹窗 */}
      <Cloud115QrModal
        open={qrModal.open}
        initialMode={qrModal.mode}
        channelStatus={channelSnapshot}
        onOpenChange={open => setQrModal(prev => ({ ...prev, open }))}
        onAuthorized={invalidateCloud115CredentialQueries}
        onCookieDeleted={invalidateCloud115CredentialQueries}
      />

      {/* 强行解除 115 风控冷却二次确认 */}
      <DangerConfirmDialog
        open={resetGuardConfirmOpen}
        onOpenChange={setResetGuardConfirmOpen}
        title="强行解除 115 风控冷却？"
        description="冷却保护用于避免账号被 115 持续限流，建议等待倒计时自然结束。"
        impacts={[
          '强行解除并恢复高频请求可能立即触发 115 二次限流，并升级为更长冷却时长',
          'OpenAPI 冷却期间 Cookie 302 播放直链通道不受影响',
        ]}
        confirmText="确认解除冷却"
        loading={resetGuardMut.isPending}
        onConfirm={() => resetGuardMut.mutate()}
      />

      {/* 停止 302 反代二次确认 */}
      <DangerConfirmDialog
        open={stopWarpConfirmOpen}
        onOpenChange={setStopWarpConfirmOpen}
        title="停止 302 反代服务？"
        description="停止后，正在进行的直链播放与预热任务将立即中断。"
        impacts={[
          '正在播放中的 Emby / Jellyfin 302 直链流会立即中断',
          '播放器预热与媒体信息回填将暂停，直到重新启动反代',
        ]}
        confirmText="停止反代"
        loading={toggleWarpMut.isPending}
        onConfirm={() => toggleWarpMut.mutate(false)}
      />

      {/* 批量转换存量 STRM 二次确认 */}
      <DangerConfirmDialog
        open={rewriteConfirmOpen}
        onOpenChange={setRewriteConfirmOpen}
        title="转换全部存量 STRM 文件？"
        description="执行前将同步保存当前 URL 模板配置，并原地原子重写存量 .strm 文件（保留原文件修改时间）。"
        impacts={[
          <span className="mp-privacy">
            {`目标模板：${strmPolicy.strm_url_template.trim() || '极简直读（默认模板）'}`}
          </span>,
          <span className="font-mono text-xs break-all mp-privacy">
            {`样例预览 URL：${strmDraftPreview || '待生成'}`}
          </span>,
          `预计扫描并重写 ${strmOverviewTotal > 0 ? `${strmOverviewTotal} 个` : '全部'}存量 .strm 文件`,
          '将同步保存当前 URL 模板为全局默认格式，执行期间可随时点击「取消转换」中止',
        ]}
        confirmText="确认保存并转换"
        onConfirm={() => {
          setRewriteConfirmOpen(false)
          rewriteStrmMut.mutate()
        }}
      />

      {/* 清理失效 STRM 二次确认 */}
      <DangerConfirmDialog
        open={cleanOrphanOpen}
        onOpenChange={setCleanOrphanOpen}
        title="清理失效 STRM？"
        description="将批量扫描本地目录并移除失效或孤立的 STRM 文件。"
        impacts={[
          '仅删除本地失效或孤立的 .strm 文件',
          '同目录外挂字幕与云端源文件均保留不受影响',
        ]}
        confirmText="清理失效 STRM"
        loading={runAuditMut.isPending}
        onConfirm={() => runAuditMut.mutate(true)}
      />

      {guardDialog}
    </div>
  )
}
