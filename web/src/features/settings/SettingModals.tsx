import React, { useEffect, useId, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ArrowRight,
  CheckCircle2,
  Cloud,
  Copy,
  Cpu,
  Database,
  Download,
  FileText,
  FlaskConical,
  Globe,
  Save,
  Send,
  Share2,
  Sliders,
  Trash2,
  Tv,
  Upload,
  X,
} from 'lucide-react'
import {
  Badge,
  Button,
  Checkbox,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  InlineNote,
  Input,
  Label,
  NumberInput,
  SegmentedControl,
  Select,
  Textarea,
  cn,
  formatBytes,
  toast,
  useUnsavedGuard,
} from '@/design-system'
import { api } from '@/lib/api/client'
import { copyTextToClipboard } from '@/lib/clipboard'
import { resolveCloud115AvatarUrl } from '@/lib/mediaImage'
import type { Cloud115AccountInfo, Cloud139StatusInfo } from '@/lib/api/types'
import { useUIStore } from '@/stores/uiStore'
import {
  parsePathMappingLinesDetailed,
  resolveDownloaderPathMappings,
  resolveMediaServerPathMappings,
  unwrapSettingValue,
} from './settingsHydrate'
import type { AdvancedSettingTabId } from './settingsCatalog'
import {
  DOWNLOADER_TYPE_META,
  MEDIASERVER_TYPE_META,
  NOTIFICATION_TYPE_META,
  SCRAPING_SECTIONS,
  STORAGE_TYPE_META,
  adaptDefaultInstanceName,
  type CustomFilterRule,
  type DownloaderConf,
  type L2QualityTier,
  type L3WeightRule,
  type MediaServerConf,
  type NotificationConf,
  type ScrapingPolicyValue,
  type StorageConf,
  type StructuredFilterProfile,
} from './settingsTypes'
export { FilterRuleGroupModal, CustomRuleModal } from './FilterRuleModals'
export { SubscribeCategoryRuleModal } from './SubscribeCategoryRuleModal'
import { SettingSwitchTile } from './SettingCards'
import { CategoryYamlEditor } from './CategoryYamlEditor'
import { FilterPkSimulator } from './FilterPkSimulator'
import { NeoLexSandbox } from './NeoLexSandbox'
import { Cloud115QrPanel } from './Cloud115QrPanel'
import { SecretInput } from './SecretInput'

export { SecretInput }

// ==================== 1. 下载器配置弹窗 ====================

export function DownloaderModal({
  open,
  initial,
  isNew,
  existingNames = [],
  saving,
  onOpenChange,
  onSave,
}: {
  open: boolean
  initial: DownloaderConf | null
  isNew: boolean
  existingNames?: string[]
  saving?: boolean
  onOpenChange: (open: boolean) => void
  onSave: (next: DownloaderConf) => void
}) {
  const idPrefix = useId()
  const [draft, setDraft] = useState<DownloaderConf | null>(null)
  const [mappingText, setMappingText] = useState('')
  const [baselineJson, setBaselineJson] = useState('')

  useEffect(() => {
    if (open && initial) {
      const cloned = structuredClone(initial)
      cloned.config = cloned.config || {}
      const initMapping = resolveDownloaderPathMappings(cloned)
        .map(([remote, local]) => `${remote}:${local}`)
        .join('\n')
      setDraft(cloned)
      setMappingText(initMapping)
      setBaselineJson(JSON.stringify({ draft: cloned, mappingText: initMapping }))
    }
  }, [open, initial])

  const isDirty = Boolean(open && draft && baselineJson && JSON.stringify({ draft, mappingText }) !== baselineJson)
  const { confirmLeave, guardDialog } = useUnsavedGuard(isDirty)

  if (!draft) return guardDialog

  const updateCfg = (key: string, val: any) =>
    setDraft(prev => (prev ? { ...prev, config: { ...(prev.config || {}), [key]: val } } : prev))

  const handleSubmit = () => {
    if (!draft.name.trim()) {
      toast.error('请填写下载器名称')
      return
    }
    const { mappings: parsedMapping, invalidLines } = parsePathMappingLinesDetailed(mappingText)
    if (invalidLines.length > 0) {
      toast.error(`路径映射格式无效：「${invalidLines[0]}」，请使用「容器路径:本地路径」格式`)
      return
    }
    const nextConfig: Record<string, any> = {
      ...draft.config,
      host: (draft.config?.host || '').trim(),
      apikey: (draft.config?.apikey || '').trim(),
    }
    delete nextConfig.path_mapping
    delete nextConfig.path_mappings
    onSave({
      ...draft,
      name: draft.name.trim(),
      bt_save_path: (draft.bt_save_path || '').trim(),
      path_mapping: parsedMapping,
      config: nextConfig,
    })
  }

  return (
    <>
    <Dialog open={open} onOpenChange={next => (next ? onOpenChange(true) : confirmLeave(() => onOpenChange(false)))}>
      <DialogContent size="md">
        <DialogHeader>
          <DialogTitle>{isNew ? '添加下载器' : `编辑下载器 · ${initial?.name}`}</DialogTitle>
        </DialogHeader>
        <DialogBody className="space-y-4">
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
            <div>
              <Label htmlFor={`${idPrefix}-type`}>下载器类型</Label>
              <Select
                id={`${idPrefix}-type`}
                value={String(draft.type || 'qbittorrent')}
                onValueChange={v =>
                  setDraft(prev => {
                    if (!prev) return prev
                    const nextName = isNew
                      ? adaptDefaultInstanceName(prev.name || '', v, DOWNLOADER_TYPE_META, existingNames, '下载器')
                      : prev.name
                    return { ...prev, type: v, name: nextName }
                  })
                }
                options={[
                  { value: 'qbittorrent', label: 'qBittorrent' },
                  { value: 'transmission', label: 'Transmission' },
                  { value: 'rtorrent', label: 'rTorrent' },
                ]}
              />
            </div>
            <div>
              <Label htmlFor="dl-modal-name">实例名称</Label>
              <Input
                id="dl-modal-name"
                value={draft.name}
                onChange={e => setDraft(prev => (prev ? { ...prev, name: e.target.value } : prev))}
                placeholder="如：qB-Main"
              />
            </div>
            <div className="sm:col-span-2">
              <Label htmlFor="dl-modal-host">访问地址</Label>
              <Input
                id="dl-modal-host"
                value={draft.config?.host || ''}
                onChange={e => updateCfg('host', e.target.value)}
                placeholder="http://192.168.1.10:8080"
                className="font-mono text-xs mp-privacy"
              />
            </div>
            <div>
              <Label htmlFor="dl-modal-user">用户名</Label>
              <Input
                id="dl-modal-user"
                value={draft.config?.username || ''}
                onChange={e => updateCfg('username', e.target.value)}
                placeholder="admin"
                className="mp-privacy"
              />
            </div>
            <div>
              <Label htmlFor="dl-modal-pass">密码</Label>
              <SecretInput id="dl-modal-pass" value={draft.config?.password || ''} onChange={v => updateCfg('password', v)} />
            </div>
            {String(draft.type || 'qbittorrent') === 'qbittorrent' && (
              <div className="sm:col-span-2">
                <Label htmlFor="dl-modal-apikey">API Key（qBittorrent 5.x 原生令牌，填写后优先于账密）</Label>
                <SecretInput
                  id="dl-modal-apikey"
                  value={draft.config?.apikey || ''}
                  onChange={v => updateCfg('apikey', v)}
                  placeholder="留空则使用上方用户名与密码"
                />
              </div>
            )}
            <div className="sm:col-span-2">
              <Label htmlFor="dl-modal-mapping">路径映射（容器路径:本地路径，每行一条）</Label>
              <Textarea
                id="dl-modal-mapping"
                rows={3}
                spellCheck={false}
                value={mappingText}
                onChange={e => setMappingText(e.target.value)}
                placeholder="/downloads:/media/downloads"
                className="font-mono text-xs mp-privacy"
              />
            </div>
          </div>

          <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
            <SettingSwitchTile
              label="启用下载器"
              checked={draft.enabled !== false}
              onCheckedChange={v => setDraft(prev => (prev ? { ...prev, enabled: v } : prev))}
            />
            <SettingSwitchTile
              label="设为默认下载器"
              checked={Boolean(draft.default)}
              onCheckedChange={v => setDraft(prev => (prev ? { ...prev, default: v } : prev))}
            />
            <SettingSwitchTile
              label="设为公开 BT 默认下载器"
              checked={Boolean(draft.bt_default)}
              onCheckedChange={v => setDraft(prev => (prev ? { ...prev, bt_default: v } : prev))}
            />
            <SettingSwitchTile
              label="自动分类管理"
              checked={draft.config?.category !== false}
              onCheckedChange={v => updateCfg('category', v)}
            />
            <SettingSwitchTile
              label="顺序下载 / 首尾优先"
              checked={Boolean(draft.config?.sequential)}
              onCheckedChange={v => updateCfg('sequential', v)}
            />
          </div>

          {Boolean(draft.bt_default) && (
            <div>
              <Label htmlFor="dl-modal-bt-path">BT 默认保存路径（可选）</Label>
              <Input
                id="dl-modal-bt-path"
                value={draft.bt_save_path || ''}
                onChange={e => setDraft(prev => (prev ? { ...prev, bt_save_path: e.target.value } : prev))}
                placeholder="/media/Raw/AnimeBT"
                className="font-mono text-xs"
              />
            </div>
          )}
        </DialogBody>
        <DialogFooter>
          <Button variant="ghost" size="sm" onClick={() => confirmLeave(() => onOpenChange(false))}>
            取消
          </Button>
          <Button variant="primary" size="sm" loading={saving} onClick={handleSubmit}>
            <Save className="h-3.5 w-3.5" /> 保存下载器
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
    {guardDialog}
    </>
  )
}

// ==================== 2. 媒体服务器配置弹窗 ====================

export type MediaServerSyncDeleteMode = 'confirm' | 'auto_strm' | 'auto_both'

export interface MediaServerSaveExtra {
  syncDelete?: {
    enabled: boolean
    mode: MediaServerSyncDeleteMode
  }
  plexLocalRefresh?: boolean
}

interface SyncDeleteConfigSnapshot {
  enabled?: boolean
  mode?: string
}

const SYNC_DELETE_MODE_OPTIONS: Array<{
  value: MediaServerSyncDeleteMode
  title: string
  desc: string
  danger?: boolean
}> = [
  { value: 'confirm', title: 'Telegram 二次确认', desc: '进入待确认列表并推送 TG 审批' },
  { value: 'auto_strm', title: '仅删本地 STRM', desc: '自动删本地 .strm，保留云端源文件' },
  { value: 'auto_both', title: '自动同步删 STRM 与云端', desc: '同时删除本地 .strm 与云端源文件', danger: true },
]

function normalizeSyncDeleteMode(raw?: string): MediaServerSyncDeleteMode {
  if (raw === 'auto_both' || raw === 'auto_strm' || raw === 'confirm') return raw
  return 'confirm'
}

export function MediaServerModal({
  open,
  initial,
  isNew,
  existingNames = [],
  saving,
  plexLocalRefresh = true,
  onOpenChange,
  onSave,
  onNavigateSyncDelete,
}: {
  open: boolean
  initial: MediaServerConf | null
  isNew: boolean
  existingNames?: string[]
  saving?: boolean
  plexLocalRefresh?: boolean
  onOpenChange: (open: boolean) => void
  onSave: (next: MediaServerConf, extra?: MediaServerSaveExtra) => void
  onNavigateSyncDelete?: () => void
}) {
  const idPrefix = useId()
  const [draft, setDraft] = useState<MediaServerConf | null>(null)
  const [mappingText, setMappingText] = useState('')
  const [baselineJson, setBaselineJson] = useState('')
  const [syncDeleteEnabled, setSyncDeleteEnabled] = useState(true)
  const [syncDeleteMode, setSyncDeleteMode] = useState<MediaServerSyncDeleteMode>('confirm')
  const [syncDeleteHydrated, setSyncDeleteHydrated] = useState(false)
  const [syncDeleteDirty, setSyncDeleteDirty] = useState(false)
  const [autoBothConfirmed, setAutoBothConfirmed] = useState(false)
  const [plexPartialRefresh, setPlexPartialRefresh] = useState(true)
  const [plexRefreshDirty, setPlexRefreshDirty] = useState(false)

  const typeKey = String(draft?.type || initial?.type || 'emby').toLowerCase()

  const syncDeleteQ = useQuery({
    queryKey: ['cloud', 'sync-delete', 'config'],
    queryFn: async () => {
      const res = await api.get<{ success?: boolean; message?: string; data?: SyncDeleteConfigSnapshot }>(
        'cloud/sync-delete/config',
      )
      if (res && typeof res === 'object' && res.success === false) {
        throw new Error(res.message || '加载 Emby 同步删除配置失败')
      }
      if (!res?.data || typeof res.data !== 'object') {
        throw new Error('Emby 同步删除配置响应异常')
      }
      return res.data
    },
    enabled: open && typeKey === 'emby',
    staleTime: 10_000,
  })

  useEffect(() => {
    if (open && initial) {
      const cloned = structuredClone(initial)
      cloned.config = cloned.config || {}
      const initMapping = resolveMediaServerPathMappings(cloned)
        .map(([local, remote]) => `${local}:${remote}`)
        .join('\n')
      setDraft(cloned)
      setMappingText(initMapping)
      setBaselineJson(JSON.stringify({ draft: cloned, mappingText: initMapping }))
      setSyncDeleteHydrated(false)
      setSyncDeleteDirty(false)
      setAutoBothConfirmed(false)
      setPlexRefreshDirty(false)
      setPlexPartialRefresh(
        typeof cloned.config.partial_refresh === 'boolean' ? cloned.config.partial_refresh : plexLocalRefresh !== false,
      )
    }
    // plexLocalRefresh 单独同步，避免后台刷新设置时清空用户未保存编辑
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [open, initial])

  useEffect(() => {
    if (!open || plexRefreshDirty || !initial) return
    if (typeof initial.config?.partial_refresh !== 'boolean') {
      setPlexPartialRefresh(plexLocalRefresh !== false)
    }
  }, [open, initial, plexRefreshDirty, plexLocalRefresh])

  useEffect(() => {
    if (!open || typeKey !== 'emby' || syncDeleteHydrated || syncDeleteDirty || !syncDeleteQ.data) return
    if (typeof syncDeleteQ.data.enabled === 'boolean') {
      setSyncDeleteEnabled(syncDeleteQ.data.enabled)
    }
    setSyncDeleteMode(normalizeSyncDeleteMode(syncDeleteQ.data.mode))
    setSyncDeleteHydrated(true)
  }, [open, typeKey, syncDeleteHydrated, syncDeleteDirty, syncDeleteQ.data])

  const isDirty = Boolean(
    open &&
      draft &&
      ((baselineJson && JSON.stringify({ draft, mappingText }) !== baselineJson) || syncDeleteDirty || plexRefreshDirty),
  )
  const { confirmLeave, guardDialog } = useUnsavedGuard(isDirty)

  if (!draft) return guardDialog

  const updateCfg = (key: string, val: any) =>
    setDraft(prev => (prev ? { ...prev, config: { ...(prev.config || {}), [key]: val } } : prev))

  const syncDeleteReady = !syncDeleteQ.isError && (syncDeleteHydrated || Boolean(syncDeleteQ.data))
  const needsAutoBothConfirm =
    typeKey === 'emby' && syncDeleteReady && syncDeleteDirty && syncDeleteEnabled && syncDeleteMode === 'auto_both'

  const handleSubmit = () => {
    if (!draft.name.trim()) {
      toast.error('请填写媒体服务器名称')
      return
    }
    if (needsAutoBothConfirm && !autoBothConfirmed) {
      toast.warning('请先勾选确认「自动同步删 STRM 与云端」高危风险')
      return
    }
    const { mappings: parsedPairs, invalidLines } = parsePathMappingLinesDetailed(mappingText)
    if (invalidLines.length > 0) {
      toast.error(`路径映射格式无效：「${invalidLines[0]}」，请使用「本地路径:媒体服路径」格式`)
      return
    }
    const parsedMappings = parsedPairs.map(([local_prefix, remote_prefix]) => ({
      local_prefix,
      remote_prefix,
    }))
    const nextConfig: Record<string, any> = {
      ...draft.config,
      host: (draft.config?.host || '').trim(),
      play_host: (draft.config?.play_host || '').trim(),
    }
    delete nextConfig.path_mapping
    if (parsedMappings.length > 0) {
      nextConfig.path_mappings = parsedMappings
    } else {
      delete nextConfig.path_mappings
    }
    const extra: MediaServerSaveExtra = {}
    if (typeKey === 'emby' && syncDeleteDirty && syncDeleteReady) {
      extra.syncDelete = {
        enabled: syncDeleteEnabled,
        mode: syncDeleteMode,
      }
    }
    if (typeKey === 'plex') {
      nextConfig.partial_refresh = plexPartialRefresh
      if (plexRefreshDirty || isNew) {
        extra.plexLocalRefresh = plexPartialRefresh
      }
    }
    const nextRoot: MediaServerConf = {
      ...draft,
      name: draft.name.trim(),
      config: nextConfig,
    }
    delete nextRoot.path_mappings
    delete nextRoot.path_mapping
    onSave(nextRoot, extra)
  }

  return (
    <>
    <Dialog open={open} onOpenChange={next => (next ? onOpenChange(true) : confirmLeave(() => onOpenChange(false)))}>
      <DialogContent size="md">
        <DialogHeader>
          <DialogTitle>{isNew ? '添加媒体服务器' : `编辑媒体服务器 · ${initial?.name}`}</DialogTitle>
          <DialogDescription>
            {typeKey === 'ugreen'
              ? '绿联影视支持 9999 内部加密接口（自动局部扫描刷新）与 9443 Emby 兼容媒体库服务（可搭配 Neo-Warp 302 加速）。'
              : typeKey === 'plex'
                ? 'Plex 仅支持入库目录局部刷新，不支持 302 播放加速。'
                : '配置媒体服务器连接地址、凭据与路径映射，支持入库后自动局部刷新与同步管理。'}
          </DialogDescription>
        </DialogHeader>
        <DialogBody className="space-y-4">
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
            <div>
              <Label htmlFor={`${idPrefix}-type`}>服务器类型</Label>
              <Select
                id={`${idPrefix}-type`}
                value={typeKey}
                onValueChange={v =>
                  setDraft(prev => {
                    if (!prev) return prev
                    const nextCfg = { ...(prev.config || {}) }
                    if (v === 'ugreen') {
                      if (!nextCfg.mode) nextCfg.mode = 'auto'
                      if (!nextCfg.scan_mode) nextCfg.scan_mode = 'supplement_missing'
                      if (typeof nextCfg.verify_ssl !== 'boolean') nextCfg.verify_ssl = true
                    }
                    const nextName = isNew
                      ? adaptDefaultInstanceName(prev.name || '', v, MEDIASERVER_TYPE_META, existingNames, '媒体服务器')
                      : prev.name
                    return { ...prev, type: v, name: nextName, config: nextCfg }
                  })
                }
                options={[
                  { value: 'emby', label: 'Emby' },
                  { value: 'jellyfin', label: 'Jellyfin' },
                  { value: 'plex', label: 'Plex（仅局部刷新）' },
                  { value: 'ugreen', label: '绿联影视（UGOS Pro）' },
                ]}
              />
            </div>
            <div>
              <Label htmlFor="ms-modal-name">实例名称</Label>
              <Input
                id="ms-modal-name"
                value={draft.name}
                onChange={e => setDraft(prev => (prev ? { ...prev, name: e.target.value } : prev))}
                placeholder={typeKey === 'ugreen' ? '如：绿联影视' : '如：Emby 主库'}
              />
            </div>
            <div className="sm:col-span-2">
              <Label htmlFor="ms-modal-host">服务器内网地址</Label>
              <Input
                id="ms-modal-host"
                value={draft.config?.host || ''}
                onChange={e => updateCfg('host', e.target.value)}
                placeholder={typeKey === 'ugreen' ? 'http://192.168.1.10:9999 或 https://192.168.1.10:9443' : 'http://192.168.1.10:8096'}
                className="font-mono text-xs mp-privacy"
              />
            </div>
            <div className="sm:col-span-2">
              <Label htmlFor="ms-modal-play-host">外网播放跳转地址（可选）</Label>
              <Input
                id="ms-modal-play-host"
                value={draft.config?.play_host || ''}
                onChange={e => updateCfg('play_host', e.target.value)}
                placeholder={typeKey === 'ugreen' ? 'https://nas.example.com:9443' : 'https://emby.example.com'}
                className="font-mono text-xs mp-privacy"
              />
            </div>
            {typeKey === 'ugreen' ? (
              <>
                <div>
                  <Label htmlFor="ms-modal-user">绿联账号</Label>
                  <Input
                    id="ms-modal-user"
                    value={draft.config?.username || ''}
                    onChange={e => updateCfg('username', e.target.value)}
                    placeholder="NAS 管理员或媒体库账号"
                    className="mp-privacy"
                  />
                </div>
                <div>
                  <Label htmlFor="ms-modal-key">登录密码</Label>
                  <SecretInput
                    id="ms-modal-key"
                    value={draft.config?.password || ''}
                    onChange={v => updateCfg('password', v)}
                  />
                </div>
              </>
            ) : (
              <>
                <div>
                  <Label htmlFor="ms-modal-key">{typeKey === 'plex' ? 'Plex Token' : 'API Key'}</Label>
                  <SecretInput
                    id="ms-modal-key"
                    value={typeKey === 'plex' ? draft.config?.token || draft.config?.apikey || '' : draft.config?.apikey || ''}
                    onChange={v => updateCfg(typeKey === 'plex' ? 'token' : 'apikey', v)}
                  />
                </div>
                <div>
                  <Label htmlFor="ms-modal-user">管理员用户名（可选）</Label>
                  <Input
                    id="ms-modal-user"
                    value={draft.config?.username || ''}
                    onChange={e => updateCfg('username', e.target.value)}
                    placeholder="admin"
                    className="mp-privacy"
                  />
                </div>
              </>
            )}
            <div className="sm:col-span-2">
              <Label htmlFor="ms-modal-mapping">路径映射（本地路径:媒体服路径，每行一条，可选）</Label>
              <Textarea
                id="ms-modal-mapping"
                rows={2}
                spellCheck={false}
                aria-describedby={`${idPrefix}-mapping-help`}
                value={mappingText}
                onChange={e => setMappingText(e.target.value)}
                placeholder={'/video/media:/media\n/video_4/media:/media_4'}
                className="font-mono text-xs mp-privacy"
              />
              <p id={`${idPrefix}-mapping-help`} className="mt-1 text-xs text-[var(--fg-muted)] leading-4">
                当 MoviePilot 与媒体服务器容器挂载路径不一致时填写，用于入库后的精准局部刷新。
              </p>
            </div>
          </div>

          <SettingSwitchTile
            label="启用该媒体服务器"
            checked={draft.enabled !== false}
            onCheckedChange={v => setDraft(prev => (prev ? { ...prev, enabled: v } : prev))}
          />

          {typeKey === 'emby' && (
            <div className="mp-well p-4 space-y-3">
              <div className="flex items-center justify-between gap-2 flex-wrap">
                <span className="text-[13px] font-semibold text-[var(--fg-primary)]">Emby 同步删除联动</span>
                {onNavigateSyncDelete ? (
                  <button
                    type="button"
                    onClick={onNavigateSyncDelete}
                    className="inline-flex items-center gap-1 mp-text-ui font-medium text-[var(--accent-text)] hover:underline cursor-pointer"
                  >
                    <span>前往 STRM → 同步删除</span>
                    <ArrowRight className="h-3 w-3" />
                  </button>
                ) : (
                  <span className="mp-text-ui text-[var(--fg-muted)]">与「STRM → 同步删除」共用配置</span>
                )}
              </div>

              {syncDeleteQ.isError && (
                <InlineNote tone="err" role="alert">
                  <div className="flex items-center justify-between gap-2 flex-wrap">
                    <span>
                      同步删除配置加载失败，已禁用此处修改以防默认值覆盖后端配置：
                      {syncDeleteQ.error instanceof Error ? syncDeleteQ.error.message : '请重试'}
                    </span>
                    <Button
                      type="button"
                      size="xs"
                      variant="secondary"
                      loading={syncDeleteQ.isFetching}
                      onClick={() => void syncDeleteQ.refetch()}
                    >
                      重试加载
                    </Button>
                  </div>
                </InlineNote>
              )}

              {!syncDeleteQ.isError && !syncDeleteReady && (
                <div className="text-xs text-[var(--fg-muted)]">正在加载 Emby 同步删除配置…</div>
              )}

              <SettingSwitchTile
                label="启用 Emby 同步删除"
                description="Emby 删除影片时联动清理 STRM 与云端文件"
                checked={syncDeleteEnabled}
                disabled={!syncDeleteReady}
                onCheckedChange={v => {
                  if (!syncDeleteReady) return
                  setSyncDeleteEnabled(v)
                  setSyncDeleteDirty(true)
                }}
              />

              <div
                className={cn(
                  'space-y-1.5 transition-opacity',
                  (!syncDeleteReady || !syncDeleteEnabled) && 'opacity-50 pointer-events-none',
                )}
              >
                <div className="block text-xs font-medium text-[var(--fg-secondary)] mb-0">删片处理策略</div>
                <div className="grid grid-cols-1 gap-1.5">
                  {SYNC_DELETE_MODE_OPTIONS.map(opt => {
                    const active = syncDeleteMode === opt.value
                    return (
                      <button
                        key={opt.value}
                        type="button"
                        disabled={!syncDeleteReady || !syncDeleteEnabled}
                        onClick={() => {
                          if (!syncDeleteReady) return
                          setSyncDeleteMode(opt.value)
                          setSyncDeleteDirty(true)
                          if (opt.value !== 'auto_both') setAutoBothConfirmed(false)
                        }}
                        className={cn(
                          'rounded-lg px-3 py-2 text-left transition-colors cursor-pointer border',
                          active
                            ? opt.danger
                              ? 'bg-[var(--status-err-soft)] border-[color-mix(in_srgb,var(--status-err)_40%,transparent)]'
                              : 'bg-[var(--accent-soft)] border-[color-mix(in_srgb,var(--accent-primary)_40%,transparent)]'
                            : 'bg-[var(--bg-surface)]/70 border-transparent hover:bg-[var(--tile-hover-bg)]',
                        )}
                      >
                        <div className="flex items-center justify-between gap-2">
                          <span
                            className={cn(
                              'text-xs font-semibold',
                              active
                                ? opt.danger
                                  ? 'text-[var(--status-err)]'
                                  : 'text-[var(--accent-text)]'
                                : 'text-[var(--fg-primary)]',
                            )}
                          >
                            {opt.title}
                          </span>
                          {opt.danger && <Badge tone={active ? 'err' : 'neutral'}>高危</Badge>}
                        </div>
                        <div className="mt-0.5 text-xs text-[var(--fg-muted)]">{opt.desc}</div>
                      </button>
                    )
                  })}
                </div>
              </div>

              {needsAutoBothConfirm && (
                <InlineNote tone="err" role="alert">
                  <div className="space-y-2">
                    <div className="font-medium">
                      高危操作提示：开启「自动同步删 STRM 与云端」后，Emby 删片将直接删除云端原片且不可撤销。
                    </div>
                    <div className="flex items-start gap-2">
                      <Checkbox
                        id={`${idPrefix}-auto-both-confirm`}
                        checked={autoBothConfirmed}
                        onCheckedChange={v => setAutoBothConfirmed(Boolean(v))}
                        className="mt-0.5"
                      />
                      <Label
                        htmlFor={`${idPrefix}-auto-both-confirm`}
                        className="mb-0 text-xs font-medium text-[var(--status-err)] cursor-pointer leading-4"
                      >
                        我已了解风险，确认允许自动同步删除云端原片
                      </Label>
                    </div>
                  </div>
                </InlineNote>
              )}

              <p className="text-xs text-[var(--fg-muted)] leading-4">
                与「STRM → 同步删除」共用同一份配置；Scripter-X 安装与待确认列表请前往该页面管理。
              </p>
            </div>
          )}

          {typeKey === 'plex' && (
            <div className="mp-well p-3 space-y-1.5">
              <SettingSwitchTile
                label="Plex 精准局部刷新"
                description="入库后按最长前缀匹配精准刷新目录，避免全库扫描"
                checked={plexPartialRefresh}
                onCheckedChange={v => {
                  setPlexPartialRefresh(v)
                  setPlexRefreshDirty(true)
                  updateCfg('partial_refresh', v)
                }}
              />
            </div>
          )}

          {typeKey === 'ugreen' && (
            <div className="mp-well p-4 space-y-3">
              <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                <div>
                  <Label htmlFor={`${idPrefix}-ugreen-mode`}>连接协议模式</Label>
                  <Select
                    id={`${idPrefix}-ugreen-mode`}
                    value={String(draft.config?.mode || 'auto')}
                    onValueChange={v => updateCfg('mode', v)}
                    options={[
                      { value: 'auto', label: '自动识别（9443 优先媒体库服务）' },
                      { value: 'internal', label: '绿联内部接口（支持入库刷新）' },
                      { value: 'media_service', label: '9443 媒体库服务（Emby 兼容）' },
                    ]}
                  />
                </div>
                <div>
                  <Label htmlFor={`${idPrefix}-ugreen-scan`}>入库扫描刷新模式</Label>
                  <Select
                    id={`${idPrefix}-ugreen-scan`}
                    value={String(draft.config?.scan_mode || 'supplement_missing')}
                    onValueChange={v => updateCfg('scan_mode', v)}
                    options={[
                      { value: 'supplement_missing', label: '补充缺失（推荐）' },
                      { value: 'new_and_modified', label: '仅扫描新建和修改' },
                      { value: 'full_override', label: '覆盖扫描' },
                    ]}
                  />
                </div>
              </div>
              <SettingSwitchTile
                label="校验 HTTPS 证书"
                description="若使用局域网自签名 HTTPS 证书（如 9443 端口），请关闭此项"
                checked={draft.config?.verify_ssl !== false}
                onCheckedChange={v => updateCfg('verify_ssl', v)}
              />
            </div>
          )}
        </DialogBody>
        <DialogFooter>
          <Button variant="ghost" size="sm" onClick={() => confirmLeave(() => onOpenChange(false))}>
            取消
          </Button>
          <Button
            variant="primary"
            size="sm"
            loading={saving}
            disabled={needsAutoBothConfirm && !autoBothConfirmed}
            onClick={handleSubmit}
          >
            <Save className="h-3.5 w-3.5" /> 保存媒体服务器
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
    {guardDialog}
    </>
  )
}

// ==================== 3. 存储实例配置弹窗（含 115 PKCE/Cookie 双扫码） ====================

export function StorageModal({
  open,
  initial,
  isNew,
  existingNames = [],
  saving,
  onOpenChange,
  onSave,
  onCloudAuthorized,
}: {
  open: boolean
  initial: StorageConf | null
  isNew: boolean
  existingNames?: string[]
  saving?: boolean
  onOpenChange: (open: boolean) => void
  onSave: (next: StorageConf) => void
  onCloudAuthorized?: () => void
}) {
  const idPrefix = useId()
  const queryClient = useQueryClient()
  const [draft, setDraft] = useState<StorageConf | null>(null)
  const [baselineJson, setBaselineJson] = useState('')
  const [cloudAuthedHint, setCloudAuthedHint] = useState<string | null>(null)
  const [confirmClearU139, setConfirmClearU139] = useState(false)

  const typeKey = String(draft?.type || initial?.type || 'local').toLowerCase()

  const u115InfoQ = useQuery({
    queryKey: ['storage', 'usage', 'u115'],
    queryFn: () => api.get<Cloud115AccountInfo>('storage/usage/u115').catch(() => null),
    enabled: open && typeKey === 'u115',
    staleTime: 15_000,
  })

  const u139InfoQ = useQuery({
    queryKey: ['storage', 'usage', 'u139'],
    queryFn: () => api.get<Cloud139StatusInfo>('storage/usage/u139').catch(() => null),
    enabled: open && typeKey === 'u139',
    staleTime: 15_000,
  })

  const [u139TestedInfo, setU139TestedInfo] = useState<Cloud139StatusInfo | null>(null)
  const test139Mut = useMutation({
    mutationFn: () =>
      api.post<{ success?: boolean; message?: string; data?: Cloud139StatusInfo }>('cloud/139/test', {
        authorization: draft?.config?.authorization || '',
        mode: draft?.config?.mode || 'personal_new',
        root_id: draft?.config?.root_id || '',
      }),
    onSuccess: res => {
      if (res?.success && res.data) {
        setU139TestedInfo(res.data)
        toast.success(`移动云盘连接成功${res.data.phone_masked ? `（${res.data.phone_masked}）` : ''}`)
      } else {
        toast.error(res?.message || '移动云盘连接测试失败')
      }
    },
    onError: err => {
      toast.error(err instanceof Error ? err.message : '移动云盘连接测试失败')
    },
  })

  const clear139Mut = useMutation({
    mutationFn: () => api.delete<{ success?: boolean; message?: string }>('cloud/139/auth'),
    onSuccess: res => {
      if (res && res.success === false) {
        toast.error(res.message || '清除移动云盘凭据失败')
        return
      }
      setConfirmClearU139(false)
      setU139TestedInfo(null)
      setDraft(prev => {
        if (!prev) return prev
        const nextCfg = { ...(prev.config || {}) }
        delete nextCfg.authorization
        delete nextCfg.auth
        delete nextCfg.token
        delete nextCfg.api_host
        return { ...prev, config: nextCfg }
      })
      setBaselineJson(prevBase => {
        if (!prevBase) return prevBase
        try {
          const parsed = JSON.parse(prevBase) as StorageConf
          const nextCfg = { ...(parsed.config || {}) }
          delete nextCfg.authorization
          delete nextCfg.auth
          delete nextCfg.token
          delete nextCfg.api_host
          parsed.config = nextCfg
          return JSON.stringify(parsed)
        } catch {
          return prevBase
        }
      })
      toast.success(res?.message || '已清除移动云盘凭据')
      void u139InfoQ.refetch()
      void queryClient.invalidateQueries({ queryKey: ['cloud', '139', 'status'] })
      void queryClient.invalidateQueries({ queryKey: ['storage', 'usage', 'u139'] })
      void queryClient.invalidateQueries({ queryKey: ['dashboard', 'storage'] })
      void queryClient.invalidateQueries({ queryKey: ['system', 'settings-hydration'] })
      onCloudAuthorized?.()
    },
    onError: err => {
      toast.error(err instanceof Error ? err.message : '清除移动云盘凭据失败')
    },
  })

  useEffect(() => {
    if (open && initial) {
      const cloned = structuredClone(initial)
      cloned.config = cloned.config || {}
      // 兼容旧前端误写的复数 cookies 键，统一归入 cookie
      if (!cloned.config.cookie && cloned.config.cookies) {
        cloned.config.cookie = cloned.config.cookies
      }
      setDraft(cloned)
      setBaselineJson(JSON.stringify(cloned))
      setCloudAuthedHint(null)
      setU139TestedInfo(null)
      setConfirmClearU139(false)
    }
  }, [open, initial])

  const isDirty = Boolean(open && draft && baselineJson && JSON.stringify(draft) !== baselineJson)
  const { confirmLeave, guardDialog } = useUnsavedGuard(isDirty)

  if (!draft) return guardDialog

  const updateCfg = (key: string, val: any) =>
    setDraft(prev => (prev ? { ...prev, config: { ...(prev.config || {}), [key]: val } } : prev))

  const handleSubmit = () => {
    if (!draft.name.trim()) {
      toast.error('请填写存储名称')
      return
    }
    const nextConfig = { ...(draft.config || {}) }
    if (String(draft.type || '').toLowerCase() === 'u115') {
      delete nextConfig.cookies
    }
    onSave({
      ...draft,
      name: draft.name.trim(),
      config: nextConfig,
    })
  }

  const u115Info = u115InfoQ.data
  const u115Total = u115Info?.total || 0
  const u115Used =
    u115Info?.used !== undefined
      ? u115Info.used
      : u115Total > 0 && u115Info?.available !== undefined
        ? Math.max(0, u115Total - u115Info.available)
        : 0
  const u115Pct = u115Total > 0 ? Math.min(100, Math.round((u115Used / u115Total) * 1000) / 10) : 0
  const u115ExpireDate = (() => {
    const ts = u115Info?.vip_expire
    if (typeof ts !== 'number' || !Number.isFinite(ts) || ts <= 0) return ''
    const d = new Date(ts * 1000)
    return Number.isNaN(d.getTime()) ? '' : d.toLocaleDateString('zh-CN')
  })()

  const u139Info = u139TestedInfo || u139InfoQ.data
  const u139Total = u139Info?.total || 0
  const u139Used =
    u139Info?.used !== undefined
      ? u139Info.used
      : u139Total > 0 && u139Info?.available !== undefined
        ? Math.max(0, u139Total - u139Info.available)
        : 0
  const u139Pct = u139Total > 0 ? Math.min(100, Math.round((u139Used / u139Total) * 1000) / 10) : 0
  const u139ExpireDate = (() => {
    const ts = u139Info?.expires_at
    if (typeof ts !== 'number' || !Number.isFinite(ts) || ts <= 0) return ''
    const d = new Date(ts > 1e12 ? ts : ts * 1000)
    return Number.isNaN(d.getTime()) ? '' : d.toLocaleDateString('zh-CN')
  })()

  return (
    <>
    <Dialog open={open} onOpenChange={next => (next ? onOpenChange(true) : confirmLeave(() => onOpenChange(false)))}>
      <DialogContent size="md">
        <DialogHeader>
          <DialogTitle>{isNew ? '添加存储实例' : `编辑存储 · ${initial?.name}`}</DialogTitle>
        </DialogHeader>
        <DialogBody className="space-y-4">
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
            <div>
              <Label htmlFor={`${idPrefix}-type`}>存储类型</Label>
              <Select
                id={`${idPrefix}-type`}
                value={typeKey}
                disabled={!isNew && typeKey === 'local'}
                onValueChange={v =>
                  setDraft(prev => {
                    if (!prev) return prev
                    const nextName = isNew
                      ? adaptDefaultInstanceName(prev.name || '', v, STORAGE_TYPE_META, existingNames, '存储')
                      : prev.name
                    return { ...prev, type: v, name: nextName }
                  })
                }
                options={[
                  { value: 'local', label: '本地存储' },
                  { value: 'u115', label: '115 网盘' },
                  { value: 'u139', label: '中国移动云盘' },
                  { value: 'alipan', label: '阿里云盘' },
                  { value: 'openlist', label: 'OpenList' },
                  { value: 'alist', label: 'Alist / WebDAV' },
                  { value: 'rclone', label: 'Rclone' },
                  { value: 'smb', label: 'SMB / NAS' },
                ]}
              />
            </div>
            <div>
              <Label htmlFor="storage-modal-name">显示名称</Label>
              <Input
                id="storage-modal-name"
                value={draft.name}
                onChange={e => setDraft(prev => (prev ? { ...prev, name: e.target.value } : prev))}
                placeholder="如：115 影音主盘"
              />
            </div>

            {typeKey === 'local' && (
              <div className="sm:col-span-2">
                <Label htmlFor="storage-modal-local-path">默认根路径</Label>
                <Input
                  id="storage-modal-local-path"
                  value={draft.config?.path || ''}
                  onChange={e => updateCfg('path', e.target.value)}
                  placeholder="/media"
                  className="font-mono text-xs mp-privacy"
                />
              </div>
            )}

            {typeKey === 'u115' && (
              <div className="sm:col-span-2 space-y-3">
                {u115Info?.configured && (
                  <div className="mp-well p-3 space-y-2">
                    <div className="flex items-center justify-between gap-2 flex-wrap">
                      <div className="flex items-center gap-2 min-w-0">
                        {u115Info.avatar ? (
                          <img
                            src={resolveCloud115AvatarUrl(u115Info.avatar) || u115Info.avatar}
                            alt={u115Info.user_name || '115 账号'}
                            loading="lazy"
                            decoding="async"
                            referrerPolicy="no-referrer"
                            className="h-9 w-9 rounded-full object-cover border border-[var(--border-subtle)] shrink-0 mp-privacy-media"
                          />
                        ) : (
                          <div className="h-9 w-9 rounded-full bg-[var(--accent-soft)] text-[var(--accent-text)] flex items-center justify-center shrink-0">
                            <Cloud className="h-4 w-4" />
                          </div>
                        )}
                        <div className="min-w-0">
                          <div className="flex items-center gap-1.5 flex-wrap">
                            <span className="text-[13px] font-semibold text-[var(--fg-primary)] truncate mp-privacy">
                              {u115Info.user_name || '115 账号已连接'}
                            </span>
                            {u115Info.vip_level && <Badge tone="info">{u115Info.vip_level}</Badge>}
                            <Badge tone="ok">
                              {u115Info.has_openapi && u115Info.has_cookie
                                ? 'OpenAPI + Cookie'
                                : u115Info.has_openapi
                                  ? 'OpenAPI 已连接'
                                  : 'Cookie 已连接'}
                            </Badge>
                          </div>
                          <div className="mp-text-ui text-[var(--fg-muted)] tabular-nums mt-0.5 flex items-center gap-2 flex-wrap">
                            {u115Info.user_id && <span className="mp-privacy">UID: {u115Info.user_id}</span>}
                            {u115ExpireDate && <span>VIP 到期：{u115ExpireDate}</span>}
                          </div>
                        </div>
                      </div>
                      {u115Total > 0 && (
                        <div className="text-right mp-text-ui tabular-nums text-[var(--fg-secondary)]">
                          <div>
                            已用 {u115Info.used_format || formatBytes(u115Used)} /{' '}
                            {u115Info.total_format || formatBytes(u115Total)}
                          </div>
                          <div className="text-[var(--fg-muted)]">
                            剩余 {u115Info.remain_format || formatBytes(u115Info.available || 0)}（{u115Pct}%）
                          </div>
                        </div>
                      )}
                    </div>
                    {u115Total > 0 && (
                      <div className="h-1.5 rounded-full bg-[var(--tile-hover-bg)] overflow-hidden">
                        <div
                          className="h-full bg-[var(--accent-primary)] rounded-full transition-[width] duration-300"
                          style={{ width: `${u115Pct}%` }}
                        />
                      </div>
                    )}
                  </div>
                )}

                <Cloud115QrPanel
                  defaultMode="oauth"
                  compact
                  onAuthorized={({ mode: authedMode, app }) => {
                    const syncPersistedCfgPatch = (patch: Record<string, string>) => {
                      if (Object.keys(patch).length === 0) return
                      setDraft(prev => (prev ? { ...prev, config: { ...(prev.config || {}), ...patch } } : prev))
                      setBaselineJson(prevBase => {
                        if (!prevBase) return prevBase
                        try {
                          const parsed = JSON.parse(prevBase) as StorageConf
                          parsed.config = { ...(parsed.config || {}), ...patch }
                          return JSON.stringify(parsed)
                        } catch {
                          return prevBase
                        }
                      })
                    }
                    if (authedMode === 'cookie') {
                      if (app) syncPersistedCfgPatch({ cookie_app: app })
                      setCloudAuthedHint(
                        `115 多端 Cookie (${app || 'web'}) 凭证已自动落库并热生效，可直接关闭弹窗；如修改了显示名称等配置，请点击下方「保存存储」。`,
                      )
                    } else {
                      setCloudAuthedHint(
                        authedMode === 'oauth'
                          ? '115 Open 官方令牌已自动落库并热生效，可直接关闭弹窗；如修改了显示名称等配置，请点击下方「保存存储」。'
                          : '115 自建应用（PKCE）令牌已自动落库并热生效，可直接关闭弹窗；如修改了显示名称等配置，请点击下方「保存存储」。',
                      )
                    }
                    void api
                      .get('system/setting/Storages', { reveal: '1' })
                      .then(res => {
                        const list = unwrapSettingValue(res)
                        if (!Array.isArray(list)) return
                        const matched =
                          list.find(
                            (it: any) =>
                              String(it?.type || '').toLowerCase() === 'u115' &&
                              (!draft.name || it?.name === draft.name),
                          ) || list.find((it: any) => String(it?.type || '').toLowerCase() === 'u115')
                        const latestCfg = matched?.config
                        if (latestCfg && typeof latestCfg === 'object') {
                          const patch: Record<string, string> = {}
                          if (latestCfg.cookie) patch.cookie = String(latestCfg.cookie)
                          if (latestCfg.access_token) patch.access_token = String(latestCfg.access_token)
                          syncPersistedCfgPatch(patch)
                        }
                      })
                      .catch(() => undefined)
                    void u115InfoQ.refetch()
                    onCloudAuthorized?.()
                  }}
                  onCookieDeleted={({ remainingApps }) => {
                    if (remainingApps.length === 0) {
                      setDraft(prev => {
                        if (!prev) return prev
                        const nextCfg = { ...(prev.config || {}) }
                        delete nextCfg.cookie
                        delete nextCfg.cookies
                        delete nextCfg.cookie_app
                        return { ...prev, config: nextCfg }
                      })
                      setBaselineJson(prevBase => {
                        if (!prevBase) return prevBase
                        try {
                          const parsed = JSON.parse(prevBase) as StorageConf
                          const nextCfg = { ...(parsed.config || {}) }
                          delete nextCfg.cookie
                          delete nextCfg.cookies
                          delete nextCfg.cookie_app
                          parsed.config = nextCfg
                          return JSON.stringify(parsed)
                        } catch {
                          return prevBase
                        }
                      })
                    }
                    setCloudAuthedHint(null)
                    void u115InfoQ.refetch()
                    onCloudAuthorized?.()
                  }}
                />
                {cloudAuthedHint && (
                  <div className="flex items-center gap-2 rounded-lg border border-[color-mix(in_srgb,var(--status-ok)_35%,transparent)] bg-[color-mix(in_srgb,var(--status-ok)_10%,transparent)] px-3 py-2 text-xs text-[var(--status-ok)]">
                    <CheckCircle2 className="h-4 w-4 shrink-0" />
                    <span>{cloudAuthedHint}</span>
                  </div>
                )}
                <div>
                  <Label htmlFor="storage-modal-u115-cookie">
                    {isNew ? '手动填写 Cookie（可选，扫码后无需填写）' : 'Cookie（可选，未改动自动保留原值）'}
                  </Label>
                  <SecretInput
                    id="storage-modal-u115-cookie"
                    value={draft.config?.cookie || ''}
                    onChange={v => updateCfg('cookie', v)}
                    placeholder="UID=...; CID=...; SEID=..."
                  />
                </div>
                <div>
                  <Label htmlFor="storage-modal-u115-token">
                    {isNew
                      ? '开放平台访问令牌（OpenAPI Access Token，扫码授权后自动获取）'
                      : '开放平台访问令牌（OpenAPI Access Token，留空保留原值）'}
                  </Label>
                  <SecretInput
                    id="storage-modal-u115-token"
                    value={draft.config?.access_token || ''}
                    onChange={v => updateCfg('access_token', v)}
                    placeholder="留空或通过上方 115 扫码授权自动获取"
                  />
                </div>
              </div>
            )}

            {typeKey === 'u139' && (
              <div className="sm:col-span-2 space-y-3">
                {u139Info?.configured && (
                  <div className="mp-well p-3 space-y-2">
                    <div className="flex items-center justify-between gap-2 flex-wrap">
                      <div className="flex items-center gap-2 min-w-0">
                        <div className="h-9 w-9 rounded-full bg-[var(--tone-cyan-soft)] text-[var(--tone-cyan)] flex items-center justify-center shrink-0">
                          <Cloud className="h-4 w-4" />
                        </div>
                        <div className="min-w-0">
                          <div className="flex items-center gap-1.5 flex-wrap">
                            <span className="text-[13px] font-semibold text-[var(--fg-primary)] truncate mp-privacy">
                              {u139Info.phone_masked || u139Info.user_name || '移动云盘已连接'}
                            </span>
                            <Badge tone="info">
                              {u139Info.mode === 'personal_old' ? '旧版个人云' : '新版个人云'}
                            </Badge>
                            <Badge tone="ok">已连接</Badge>
                          </div>
                          <div className="mp-text-ui text-[var(--fg-muted)] tabular-nums mt-0.5 flex items-center gap-2 flex-wrap">
                            {u139ExpireDate && (
                              <span>
                                令牌到期：{u139ExpireDate}
                                {typeof u139Info.expires_in_days === 'number' && u139Info.expires_in_days > 0
                                  ? `（剩余 ${u139Info.expires_in_days} 天，15 天内自动续期）`
                                  : ''}
                              </span>
                            )}
                          </div>
                        </div>
                      </div>
                      {u139Total > 0 && (
                        <div className="text-right mp-text-ui tabular-nums text-[var(--fg-secondary)]">
                          <div>
                            已用 {u139Info.used_format || formatBytes(u139Used)} /{' '}
                            {u139Info.total_format || formatBytes(u139Total)}
                          </div>
                          <div className="text-[var(--fg-muted)]">
                            剩余 {u139Info.remain_format || formatBytes(u139Info.available || 0)}（{u139Pct}%）
                          </div>
                        </div>
                      )}
                    </div>
                    {u139Total > 0 && (
                      <div className="h-1.5 rounded-full bg-[var(--tile-hover-bg)] overflow-hidden">
                        <div
                          className="h-full bg-[var(--accent-primary)] rounded-full transition-[width] duration-300"
                          style={{ width: `${u139Pct}%` }}
                        />
                      </div>
                    )}
                  </div>
                )}

                <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                  <div>
                    <Label htmlFor="storage-modal-u139-mode">个人云版本</Label>
                    <Select
                      id="storage-modal-u139-mode"
                      value={draft.config?.mode || 'personal_new'}
                      onValueChange={v => updateCfg('mode', v)}
                      options={[
                        { value: 'personal_new', label: '新版个人云（推荐 · 支持秒传/上传/STRM）' },
                        { value: 'personal_old', label: '旧版个人云（仅浏览/直链/STRM）' },
                      ]}
                    />
                  </div>
                  <div>
                    <Label htmlFor="storage-modal-u139-root">根目录 ID（可选，默认根目录）</Label>
                    <Input
                      id="storage-modal-u139-root"
                      value={draft.config?.root_id || ''}
                      onChange={e => updateCfg('root_id', e.target.value)}
                      placeholder={draft.config?.mode === 'personal_old' ? '00019700101000000001' : '/'}
                      className="font-mono text-xs mp-privacy"
                    />
                  </div>
                </div>

                <div>
                  <div className="flex items-center justify-between gap-2 mb-1">
                    <Label htmlFor="storage-modal-u139-auth" className="mb-0">
                      {isNew ? 'Authorization 凭据' : 'Authorization 凭据（留空保留原值）'}
                    </Label>
                    <div className="flex items-center gap-1.5 shrink-0">
                      {(u139Info?.configured || Boolean(String(draft.config?.authorization || '').trim())) &&
                        !isNew &&
                        (confirmClearU139 ? (
                          <>
                            <Button
                              type="button"
                              variant="danger"
                              size="xs"
                              loading={clear139Mut.isPending}
                              onClick={() => clear139Mut.mutate()}
                            >
                              确认清除
                            </Button>
                            <Button
                              type="button"
                              variant="ghost"
                              size="xs"
                              disabled={clear139Mut.isPending}
                              onClick={() => setConfirmClearU139(false)}
                            >
                              取消
                            </Button>
                          </>
                        ) : (
                          <Button
                            type="button"
                            variant="ghost"
                            size="xs"
                            disabled={clear139Mut.isPending || test139Mut.isPending}
                            className="text-[var(--status-err)] hover:bg-[var(--status-err-soft)] hover:text-[var(--status-err)]"
                            onClick={() => setConfirmClearU139(true)}
                          >
                            <Trash2 className="h-3.5 w-3.5" /> 清除凭据
                          </Button>
                        ))}
                      <Button
                        type="button"
                        variant="secondary"
                        size="xs"
                        loading={test139Mut.isPending}
                        onClick={() => test139Mut.mutate()}
                      >
                        <FlaskConical className="h-3.5 w-3.5" /> 测试连接
                      </Button>
                    </div>
                  </div>
                  <SecretInput
                    id="storage-modal-u139-auth"
                    value={draft.config?.authorization || ''}
                    onChange={v => updateCfg('authorization', v)}
                    placeholder="Basic ... 或直接粘贴 Basic 后的完整 Base64 字符串"
                  />
                  <p className="mt-1 text-xs text-[var(--fg-muted)]">
                    打开 yun.139.com 登录后，在浏览器 F12 → 网络中复制任意接口请求头中的 Authorization 值；剩余不足 15 天时将自动续期并落库。
                  </p>
                </div>
              </div>
            )}

            {['openlist', 'alist', 'smb'].includes(typeKey) && (
              <>
                <div className="sm:col-span-2">
                  <Label htmlFor="storage-modal-host">服务地址 / 主机</Label>
                  <Input
                    id="storage-modal-host"
                    value={draft.config?.host || ''}
                    onChange={e => updateCfg('host', e.target.value)}
                    placeholder={typeKey === 'smb' ? '192.168.1.10' : 'http://192.168.1.10:5244'}
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
                <div>
                  <Label htmlFor="storage-modal-user">用户名</Label>
                  <Input
                    id="storage-modal-user"
                    value={draft.config?.username || ''}
                    onChange={e => updateCfg('username', e.target.value)}
                    className="mp-privacy"
                  />
                </div>
                <div>
                  <Label htmlFor="storage-modal-pass">密码 / Token</Label>
                  <SecretInput id="storage-modal-pass" value={draft.config?.password || ''} onChange={v => updateCfg('password', v)} />
                </div>
              </>
            )}

            {typeKey === 'rclone' && (
              <div className="sm:col-span-2">
                <Label htmlFor="storage-modal-remote">Remote 名称与根路径</Label>
                <Input
                  id="storage-modal-remote"
                  value={draft.config?.remote || ''}
                  onChange={e => updateCfg('remote', e.target.value)}
                  placeholder="gdrive:/media"
                  className="font-mono text-xs mp-privacy"
                />
              </div>
            )}

            {typeKey === 'alipan' && (
              <div className="sm:col-span-2">
                <Label htmlFor="storage-modal-alipan-token">Refresh Token</Label>
                <SecretInput id="storage-modal-alipan-token" value={draft.config?.refresh_token || ''} onChange={v => updateCfg('refresh_token', v)} />
              </div>
            )}
          </div>
        </DialogBody>
        <DialogFooter>
          <Button variant="ghost" size="sm" onClick={() => confirmLeave(() => onOpenChange(false))}>
            取消
          </Button>
          <Button variant="primary" size="sm" loading={saving} onClick={handleSubmit}>
            <Save className="h-3.5 w-3.5" /> 保存存储
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
    {guardDialog}
    </>
  )
}

// ==================== 4. 通知渠道配置弹窗 ====================

export function NotificationChannelModal({
  open,
  initial,
  isNew,
  existingNames = [],
  saving,
  onOpenChange,
  onSave,
  onTest,
}: {
  open: boolean
  initial: NotificationConf | null
  isNew: boolean
  existingNames?: string[]
  saving?: boolean
  onOpenChange: (open: boolean) => void
  onSave: (next: NotificationConf) => void
  onTest: (channel: NotificationConf) => Promise<void>
}) {
  const idPrefix = useId()
  const [draft, setDraft] = useState<NotificationConf | null>(null)
  const [baselineJson, setBaselineJson] = useState('')
  const [testing, setTesting] = useState(false)

  useEffect(() => {
    if (open && initial) {
      const cloned = structuredClone(initial)
      cloned.config = cloned.config || {}
      if (String(cloned.type || 'telegram').toLowerCase() === 'telegram') {
        const resolvedApiUrl =
          cloned.config.TELEGRAM_API_URL ?? cloned.config.API_URL ?? cloned.config.api_url ?? ''
        cloned.config.TELEGRAM_API_URL = typeof resolvedApiUrl === 'string' ? resolvedApiUrl : String(resolvedApiUrl || '')
        cloned.config.TELEGRAM_RICH_MESSAGE = cloned.config.TELEGRAM_RICH_MESSAGE !== false
        delete cloned.config.api_url
        delete cloned.config.api_base_url
        delete cloned.config.API_URL
      }
      setDraft(cloned)
      setBaselineJson(JSON.stringify(cloned))
    }
  }, [open, initial])

  const isDirty = Boolean(open && draft && baselineJson && JSON.stringify(draft) !== baselineJson)
  const { confirmLeave, guardDialog } = useUnsavedGuard(isDirty)

  if (!draft) return guardDialog

  const updateCfg = (key: string, val: any) =>
    setDraft(prev => (prev ? { ...prev, config: { ...(prev.config || {}), [key]: val } } : prev))

  const typeKey = String(draft.type || 'telegram').toLowerCase()

  const buildSanitizedChannel = (src: NotificationConf): NotificationConf => {
    const nextConfig = { ...(src.config || {}) }
    if (String(src.type || 'telegram').toLowerCase() === 'telegram') {
      const apiUrl = String(nextConfig.TELEGRAM_API_URL ?? nextConfig.API_URL ?? nextConfig.api_url ?? '').trim()
      nextConfig.TELEGRAM_API_URL = apiUrl
      nextConfig.TELEGRAM_RICH_MESSAGE = nextConfig.TELEGRAM_RICH_MESSAGE !== false
      delete nextConfig.api_url
      delete nextConfig.api_base_url
      delete nextConfig.API_URL
    }
    return {
      ...src,
      name: src.name.trim(),
      config: nextConfig,
    }
  }

  const handleSubmit = () => {
    if (!draft.name.trim()) {
      toast.error('请填写渠道名称')
      return
    }
    onSave(buildSanitizedChannel(draft))
  }

  return (
    <>
    <Dialog open={open} onOpenChange={next => (next ? onOpenChange(true) : confirmLeave(() => onOpenChange(false)))}>
      <DialogContent size="md">
        <DialogHeader>
          <DialogTitle>{isNew ? '添加通知渠道' : `编辑通知渠道 · ${initial?.name}`}</DialogTitle>
        </DialogHeader>
        <DialogBody className="space-y-4">
          <div className="grid grid-cols-1 sm:grid-cols-2 gap-4">
            <div>
              <Label htmlFor={`${idPrefix}-type`}>渠道类型</Label>
              <Select
                id={`${idPrefix}-type`}
                value={typeKey}
                onValueChange={v =>
                  setDraft(prev => {
                    if (!prev) return prev
                    const nextName = isNew
                      ? adaptDefaultInstanceName(prev.name || '', v, NOTIFICATION_TYPE_META, existingNames, '通知渠道')
                      : prev.name
                    return { ...prev, type: v, name: nextName }
                  })
                }
                options={[
                  { value: 'telegram', label: 'Telegram' },
                  { value: 'wechat', label: '企业微信' },
                  { value: 'webhook', label: 'Webhook' },
                  { value: 'apppush', label: 'App 推送' },
                ]}
              />
            </div>
            <div>
              <Label htmlFor="notif-modal-name">渠道名称</Label>
              <Input
                id="notif-modal-name"
                value={draft.name}
                onChange={e => setDraft(prev => (prev ? { ...prev, name: e.target.value } : prev))}
                placeholder="如：主 Telegram 机器人"
              />
            </div>

            {typeKey === 'telegram' && (
              <>
                <div className="sm:col-span-2">
                  <Label htmlFor="notif-modal-tg-token">Bot Token</Label>
                  <SecretInput
                    id="notif-modal-tg-token"
                    value={draft.config?.TELEGRAM_TOKEN || ''}
                    onChange={v => updateCfg('TELEGRAM_TOKEN', v)}
                    placeholder="123456:ABC-DEF..."
                  />
                </div>
                <div>
                  <Label htmlFor="notif-modal-tg-chatid">Chat ID</Label>
                  <Input
                    id="notif-modal-tg-chatid"
                    value={draft.config?.TELEGRAM_CHAT_ID || ''}
                    onChange={e => updateCfg('TELEGRAM_CHAT_ID', e.target.value)}
                    placeholder="10086"
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
                <div>
                  <Label htmlFor="notif-modal-tg-admins">管理员用户 ID（逗号分隔）</Label>
                  <Input
                    id="notif-modal-tg-admins"
                    value={draft.config?.TELEGRAM_ADMINS || ''}
                    onChange={e => updateCfg('TELEGRAM_ADMINS', e.target.value)}
                    placeholder="可选"
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
                <div className="sm:col-span-2">
                  <Label htmlFor="notif-modal-tg-apiurl">API 地址（可选）</Label>
                  <Input
                    id="notif-modal-tg-apiurl"
                    value={draft.config?.TELEGRAM_API_URL ?? draft.config?.API_URL ?? draft.config?.api_url ?? ''}
                    onChange={e => updateCfg('TELEGRAM_API_URL', e.target.value)}
                    placeholder="https://api.telegram.org（留空使用官方地址）"
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
                <div className="sm:col-span-2">
                  <SettingSwitchTile
                    label="启用 Rich HTML 富文本卡片"
                    checked={draft.config?.TELEGRAM_RICH_MESSAGE !== false}
                    onCheckedChange={v => updateCfg('TELEGRAM_RICH_MESSAGE', v)}
                  />
                </div>
              </>
            )}

            {typeKey === 'wechat' && (
              <>
                <div>
                  <Label htmlFor={`${idPrefix}-wechat-corpid`}>企业 ID (CorpID)</Label>
                  <Input
                    id={`${idPrefix}-wechat-corpid`}
                    value={draft.config?.WECHAT_CORPID || ''}
                    onChange={e => updateCfg('WECHAT_CORPID', e.target.value)}
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
                <div>
                  <Label htmlFor={`${idPrefix}-wechat-appid`}>应用 AgentID</Label>
                  <Input
                    id={`${idPrefix}-wechat-appid`}
                    value={draft.config?.WECHAT_APP_ID || ''}
                    onChange={e => updateCfg('WECHAT_APP_ID', e.target.value)}
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
                <div className="sm:col-span-2">
                  <Label htmlFor={`${idPrefix}-wechat-secret`}>应用 Secret</Label>
                  <SecretInput
                    id={`${idPrefix}-wechat-secret`}
                    value={draft.config?.WECHAT_APP_SECRET || ''}
                    onChange={v => updateCfg('WECHAT_APP_SECRET', v)}
                  />
                </div>
                <div className="sm:col-span-2">
                  <Label htmlFor={`${idPrefix}-wechat-proxy`}>反代地址（可选）</Label>
                  <Input
                    id={`${idPrefix}-wechat-proxy`}
                    value={draft.config?.WECHAT_PROXY || ''}
                    onChange={e => updateCfg('WECHAT_PROXY', e.target.value)}
                    placeholder="https://qyapi.weixin.qq.com"
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
              </>
            )}

            {typeKey === 'webhook' && (
              <>
                <div className="sm:col-span-2">
                  <Label htmlFor={`${idPrefix}-webhook-url`}>Webhook URL</Label>
                  <Input
                    id={`${idPrefix}-webhook-url`}
                    value={draft.config?.WEBHOOK_URL || ''}
                    onChange={e => updateCfg('WEBHOOK_URL', e.target.value)}
                    placeholder="https://hooks.example.com/notify"
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
                <div className="sm:col-span-2">
                  <Label htmlFor={`${idPrefix}-webhook-method`}>请求方法</Label>
                  <Select
                    id={`${idPrefix}-webhook-method`}
                    value={draft.config?.WEBHOOK_METHOD || 'POST'}
                    onValueChange={v => updateCfg('WEBHOOK_METHOD', v)}
                    options={[
                      { value: 'POST', label: 'POST (JSON)' },
                      { value: 'GET', label: 'GET' },
                    ]}
                  />
                </div>
                <div className="sm:col-span-2">
                  <Label htmlFor={`${idPrefix}-webhook-headers`}>自定义 Header（可选，每行一条）</Label>
                  <SecretInput
                    id={`${idPrefix}-webhook-headers`}
                    multiline
                    rows={3}
                    value={draft.config?.WEBHOOK_HEADERS || ''}
                    onChange={v => updateCfg('WEBHOOK_HEADERS', v)}
                    placeholder="Authorization: Bearer ..."
                  />
                </div>
              </>
            )}

            {typeKey === 'apppush' && (
              <>
                <div className="sm:col-span-2">
                  <Label htmlFor={`${idPrefix}-push-relay-url`}>中继推送地址</Label>
                  <Input
                    id={`${idPrefix}-push-relay-url`}
                    value={draft.config?.PUSH_RELAY_URL || ''}
                    onChange={e => updateCfg('PUSH_RELAY_URL', e.target.value)}
                    className="font-mono text-xs mp-privacy"
                  />
                </div>
                <div className="sm:col-span-2">
                  <Label htmlFor={`${idPrefix}-push-relay-key`}>推送密钥</Label>
                  <SecretInput
                    id={`${idPrefix}-push-relay-key`}
                    value={draft.config?.PUSH_RELAY_KEY || ''}
                    onChange={v => updateCfg('PUSH_RELAY_KEY', v)}
                  />
                </div>
              </>
            )}
          </div>

          <SettingSwitchTile
            label="启用该通知渠道"
            checked={draft.enabled !== false}
            onCheckedChange={v => setDraft(prev => (prev ? { ...prev, enabled: v } : prev))}
          />
        </DialogBody>
        <DialogFooter className="justify-between">
          <Button
            variant="secondary"
            size="sm"
            loading={testing}
            onClick={async () => {
              setTesting(true)
              try {
                await onTest(buildSanitizedChannel(draft))
              } finally {
                setTesting(false)
              }
            }}
          >
            <Send className="h-3.5 w-3.5" /> 发送测试
          </Button>
          <div className="flex items-center gap-2">
            <Button variant="ghost" size="sm" onClick={() => confirmLeave(() => onOpenChange(false))}>
              取消
            </Button>
            <Button variant="primary" size="sm" loading={saving} onClick={handleSubmit}>
              <Save className="h-3.5 w-3.5" /> 保存渠道
            </Button>
          </div>
        </DialogFooter>
      </DialogContent>
    </Dialog>
    {guardDialog}
    </>
  )
}

// FilterRuleGroupModal 与 CustomRuleModal 已独立迁至 FilterRuleModals.tsx 并由上方统一重导出
// SubscribeCategoryRuleModal 已独立迁至 SubscribeCategoryRuleModal.tsx 并由上方统一重导出

// ==================== 8. 高级设置双栏弹窗（Antigravity IDE 范式 1:1 复刻） ====================

const ADVANCED_NAV_ITEMS: Array<{ id: AdvancedSettingTabId; label: string; desc: string; icon: React.ReactNode }> = [
  { id: 'system', label: '系统', desc: '缓存、内存与资源包更新', icon: <Sliders className="h-4 w-4" /> },
  { id: 'media', label: '媒体', desc: 'TMDB、识别源与三态刮削', icon: <Tv className="h-4 w-4" /> },
  { id: 'network', label: '网络', desc: 'GitHub 加速、DoH 与图片白名单', icon: <Globe className="h-4 w-4" /> },
  { id: 'data', label: '数据', desc: '历史记录自动清理周期', icon: <Database className="h-4 w-4" /> },
  { id: 'log', label: '日志', desc: '日志级别与文件滚动上限', icon: <FileText className="h-4 w-4" /> },
  { id: 'lab', label: '实验室', desc: '信息密度、并发协程与热重载', icon: <FlaskConical className="h-4 w-4" /> },
]

export function AdvancedSettingsModal({
  open,
  initialTab = 'system',
  envData,
  saving,
  onOpenChange,
  onSave,
}: {
  open: boolean
  initialTab?: AdvancedSettingTabId
  envData: Record<string, any>
  saving?: boolean
  onOpenChange: (open: boolean) => void
  onSave: (envPatch: Record<string, any>, scrapingPolicies: Record<string, ScrapingPolicyValue>) => void
}) {
  const idPrefix = useId()
  const density = useUIStore(s => s.density)
  const setDensity = useUIStore(s => s.setDensity)

  const [tab, setTab] = useState<AdvancedSettingTabId>(initialTab)
  const [form, setForm] = useState<Record<string, any>>({})
  const [baselineFormJson, setBaselineFormJson] = useState('')
  const [scraping, setScraping] = useState<Record<string, ScrapingPolicyValue>>({})
  const [baselineScrapingJson, setBaselineScrapingJson] = useState('')

  // 拉取已保存的 ScrapingSwitchs 刮削三态策略，防止每次打开重置默认覆盖
  const scrapingSwitchsQ = useQuery({
    queryKey: ['system', 'setting', 'ScrapingSwitchs'],
    queryFn: async () => {
      try {
        const res = await api.get('system/setting/ScrapingSwitchs')
        const val = unwrapSettingValue(res)
        return val && typeof val === 'object' ? (val as Record<string, unknown>) : null
      } catch {
        return null
      }
    },
    enabled: open,
  })

  useEffect(() => {
    if (open) {
      setTab(initialTab)
      const e = envData || {}
      const nextForm = {
        GLOBAL_IMAGE_CACHE: Boolean(e.GLOBAL_IMAGE_CACHE),
        ADVANCED_MODE: Boolean(e.ADVANCED_MODE),
        DB_WAL_ENABLE: e.DB_WAL_ENABLE !== false,
        RECOGNIZE_SOURCE: e.RECOGNIZE_SOURCE || 'themoviedb',
        TMDB_API_DOMAIN: e.TMDB_API_DOMAIN || 'api.themoviedb.org',
        TMDB_IMAGE_DOMAIN: e.TMDB_IMAGE_DOMAIN || 'image.tmdb.org',
        TMDB_API_KEY: e.TMDB_API_KEY || '',
        TMDB_LOCALE: e.TMDB_LOCALE || 'zh-CN',
        META_CACHE_EXPIRE: Number(e.META_CACHE_EXPIRE || 7),
        PROXY_HOST: e.PROXY_HOST || '',
        GITHUB_PROXY: e.GITHUB_PROXY || '',
        SECURITY_IMAGE_DOMAINS: Array.isArray(e.SECURITY_IMAGE_DOMAINS)
          ? e.SECURITY_IMAGE_DOMAINS.join(', ')
          : e.SECURITY_IMAGE_DOMAINS || '',
        DATA_CLEANUP_ENABLE: Boolean(e.DATA_CLEANUP_ENABLE),
        DATA_CLEANUP_MESSAGE_DAYS: Number(e.DATA_CLEANUP_MESSAGE_DAYS || 90),
        DATA_CLEANUP_DOWNLOAD_HISTORY_DAYS: Number(e.DATA_CLEANUP_DOWNLOAD_HISTORY_DAYS || 180),
        DATA_CLEANUP_TRANSFER_HISTORY_DAYS: Number(e.DATA_CLEANUP_TRANSFER_HISTORY_DAYS || 1095),
        LOG_LEVEL: e.LOG_LEVEL || (e.DEBUG ? 'DEBUG' : 'INFO'),
        LOG_MAX_FILE_SIZE: Number(e.LOG_MAX_FILE_SIZE || 10),
        TRANSFER_THREADS: Number(e.TRANSFER_THREADS || 2),
      }
      setForm(nextForm)
      setBaselineFormJson(JSON.stringify(nextForm))
    }
  }, [open, initialTab, envData])

  useEffect(() => {
    if (!open) return
    const saved = scrapingSwitchsQ.data || {}
    const merged: Record<string, ScrapingPolicyValue> = {}
    for (const sec of SCRAPING_SECTIONS) {
      for (const it of sec.items) {
        const rawVal = saved[it.key]
        merged[it.key] =
          rawVal === 'skip' || rawVal === 'missingOnly' || rawVal === 'overwrite' ? rawVal : 'missingOnly'
      }
    }
    setScraping(merged)
    setBaselineScrapingJson(JSON.stringify(merged))
  }, [open, scrapingSwitchsQ.data])

  const isDirty = Boolean(
    open &&
      ((baselineFormJson && JSON.stringify(form) !== baselineFormJson) ||
        (baselineScrapingJson && JSON.stringify(scraping) !== baselineScrapingJson)),
  )
  const { confirmLeave, guardDialog } = useUnsavedGuard(isDirty)

  const setField = (k: string, v: any) => setForm(prev => ({ ...prev, [k]: v }))
  const activeMeta = ADVANCED_NAV_ITEMS.find(i => i.id === tab) || ADVANCED_NAV_ITEMS[0]

  return (
    <>
    <Dialog open={open} onOpenChange={next => (next ? onOpenChange(true) : confirmLeave(() => onOpenChange(false)))}>
      <DialogContent size="xl" className="max-w-[58rem] h-[min(82vh,660px)] p-0 overflow-hidden">
        <div className="flex flex-col md:flex-row h-full min-h-0">
          {/* 左侧 176px 导航栏（移动端切为顶部横向分段条） */}
          <aside className="md:w-[176px] shrink-0 bg-[var(--surface-recessed)] border-b md:border-b-0 md:border-r border-[var(--mp-hairline)] flex flex-col">
            <div className="px-4 py-3.5 border-b border-[var(--mp-hairline)] hidden md:flex items-center gap-2">
              <Cpu className="h-4 w-4 text-[var(--accent-text)]" />
              <span className="text-sm font-semibold text-[var(--fg-primary)]">高级设置</span>
            </div>
            <nav className="p-2 max-md:pr-12 flex md:flex-col gap-1 overflow-x-auto mp-no-scrollbar">
              {ADVANCED_NAV_ITEMS.map(item => {
                const active = item.id === tab
                return (
                  <button
                    key={item.id}
                    type="button"
                    onClick={() => setTab(item.id)}
                    className={cn(
                      'flex items-center gap-2 px-3 py-2 rounded-lg text-[13px] whitespace-nowrap transition-colors cursor-pointer text-left',
                      active
                        ? 'bg-[var(--mp-nav-pill-active-bg)] text-[var(--fg-primary)] font-semibold border border-[var(--mp-nav-pill-active-border)]'
                        : 'text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] border border-transparent',
                    )}
                  >
                    <span className={active ? 'text-[var(--accent-text)]' : 'text-[var(--fg-muted)]'}>{item.icon}</span>
                    <span>{item.label}</span>
                  </button>
                )
              })}
            </nav>
          </aside>

          {/* 右侧固定头 + 滚动表单 + 固定底栏 */}
          <div className="flex-1 flex flex-col min-w-0 min-h-0">
            <div className="px-5 py-3.5 pr-12 border-b border-[var(--mp-hairline)] shrink-0">
              <DialogTitle>{activeMeta.label}参数</DialogTitle>
              <DialogDescription>{activeMeta.desc}</DialogDescription>
            </div>

            <div key={`adv-setting-tab-${tab}`} className="flex-1 overflow-y-auto px-5 py-4 space-y-4 mp-anim-tab-in">
              {tab === 'system' && (
                <>
                  <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
                    <SettingSwitchTile
                      label="全局图片本地缓存"
                      checked={Boolean(form.GLOBAL_IMAGE_CACHE)}
                      onCheckedChange={v => setField('GLOBAL_IMAGE_CACHE', v)}
                    />
                    <SettingSwitchTile
                      label="高阶专业模式"
                      checked={Boolean(form.ADVANCED_MODE)}
                      onCheckedChange={v => setField('ADVANCED_MODE', v)}
                    />
                  </div>
                </>
              )}

              {tab === 'media' && (
                <>
                  <div className="mp-well p-4 grid grid-cols-1 sm:grid-cols-2 gap-4">
                    <div>
                      <Label htmlFor={`${idPrefix}-recognize-source`}>主识别数据源</Label>
                      <Select
                        id={`${idPrefix}-recognize-source`}
                        value={form.RECOGNIZE_SOURCE || 'themoviedb'}
                        onValueChange={v => setField('RECOGNIZE_SOURCE', v)}
                        options={[
                          { value: 'themoviedb', label: 'TheMovieDb' },
                          { value: 'douban', label: '豆瓣' },
                        ]}
                      />
                    </div>
                    <div>
                      <Label htmlFor={`${idPrefix}-tmdb-locale`}>刮削语言</Label>
                      <Select
                        id={`${idPrefix}-tmdb-locale`}
                        value={form.TMDB_LOCALE || 'zh-CN'}
                        onValueChange={v => setField('TMDB_LOCALE', v)}
                        options={[
                          { value: 'zh-CN', label: '简体中文 (zh-CN)' },
                          { value: 'zh-TW', label: '繁体中文 (zh-TW)' },
                          { value: 'en-US', label: 'English (en-US)' },
                        ]}
                      />
                    </div>
                    <div>
                      <Label htmlFor={`${idPrefix}-tmdb-api-domain`}>TMDB API 域名</Label>
                      <Input
                        id={`${idPrefix}-tmdb-api-domain`}
                        value={form.TMDB_API_DOMAIN || ''}
                        onChange={e => setField('TMDB_API_DOMAIN', e.target.value)}
                        className="font-mono text-xs"
                      />
                    </div>
                    <div>
                      <Label htmlFor={`${idPrefix}-tmdb-image-domain`}>TMDB 图片域名</Label>
                      <Input
                        id={`${idPrefix}-tmdb-image-domain`}
                        value={form.TMDB_IMAGE_DOMAIN || ''}
                        onChange={e => setField('TMDB_IMAGE_DOMAIN', e.target.value)}
                        className="font-mono text-xs"
                      />
                    </div>
                    <div>
                      <Label htmlFor={`${idPrefix}-tmdb-api-key`}>TMDB API Key（可选覆写）</Label>
                      <SecretInput
                        id={`${idPrefix}-tmdb-api-key`}
                        value={form.TMDB_API_KEY || ''}
                        onChange={v => setField('TMDB_API_KEY', v)}
                      />
                    </div>
                    <div>
                      <Label htmlFor={`${idPrefix}-meta-cache-expire`}>元数据缓存</Label>
                      <NumberInput
                        id={`${idPrefix}-meta-cache-expire`}
                        min={0}
                        unit="天"
                        value={form.META_CACHE_EXPIRE ?? 7}
                        onValueChange={v => setField('META_CACHE_EXPIRE', v)}
                      />
                    </div>
                  </div>

                  {/* 刮削三态策略（跳过 / 仅缺失 / 覆盖） */}
                  <div className="space-y-3">
                    {SCRAPING_SECTIONS.map(sec => (
                      <div key={sec.section} className="mp-well p-4 space-y-3">
                        <div className="text-xs font-semibold text-[var(--fg-primary)]">{sec.label}策略</div>
                        <div className="grid grid-cols-1 sm:grid-cols-2 gap-2">
                          {sec.items.map(it => (
                            <div key={it.key} className="flex items-center justify-between gap-2 px-2.5 py-1.5 rounded-lg bg-[var(--bg-surface)]/70">
                              <span className="text-xs text-[var(--fg-secondary)]">{it.label}</span>
                              <SegmentedControl
                                size="sm"
                                ariaLabel={`${it.label}刮削策略`}
                                value={scraping[it.key] || 'missingOnly'}
                                onValueChange={v => setScraping(prev => ({ ...prev, [it.key]: v }))}
                                options={[
                                  { value: 'skip' as const, label: '跳过' },
                                  { value: 'missingOnly' as const, label: '仅缺失' },
                                  { value: 'overwrite' as const, label: '覆盖' },
                                ]}
                              />
                            </div>
                          ))}
                        </div>
                      </div>
                    ))}
                  </div>
                </>
              )}

              {tab === 'network' && (
                <div className="space-y-4">
                  <div className="mp-well p-4 grid grid-cols-1 sm:grid-cols-2 gap-4">
                    <div className="sm:col-span-2">
                      <Label htmlFor={`${idPrefix}-proxy-host`}>全局网络代理</Label>
                      <Input
                        id={`${idPrefix}-proxy-host`}
                        value={form.PROXY_HOST || ''}
                        onChange={e => setField('PROXY_HOST', e.target.value)}
                        placeholder="http://127.0.0.1:7890"
                        className="font-mono text-xs mp-privacy"
                      />
                    </div>
                    <div className="sm:col-span-2">
                      <Label htmlFor={`${idPrefix}-github-proxy`}>GitHub 加速前缀（留空不启用；插件页未单独配置时自动沿用）</Label>
                      <Input
                        id={`${idPrefix}-github-proxy`}
                        value={form.GITHUB_PROXY || ''}
                        onChange={e => setField('GITHUB_PROXY', e.target.value)}
                        placeholder="https://ghproxy.net/"
                        className="font-mono text-xs"
                      />
                    </div>
                    <div className="sm:col-span-2">
                      <Label htmlFor={`${idPrefix}-security-image-domains`}>安全图片白名单域名（逗号分隔，留空不限域名）</Label>
                      <Input
                        id={`${idPrefix}-security-image-domains`}
                        value={form.SECURITY_IMAGE_DOMAINS || ''}
                        onChange={e => setField('SECURITY_IMAGE_DOMAINS', e.target.value)}
                        placeholder="image.tmdb.org,img1.doubanio.com"
                        className="font-mono text-xs"
                      />
                    </div>
                  </div>
                </div>
              )}

              {tab === 'data' && (
                <div className="space-y-4">
                  <SettingSwitchTile
                    label="启用定时数据自动清理"
                    checked={Boolean(form.DATA_CLEANUP_ENABLE)}
                    onCheckedChange={v => setField('DATA_CLEANUP_ENABLE', v)}
                  />
                  <div className="mp-well p-4 grid grid-cols-1 sm:grid-cols-3 gap-4">
                    <div>
                      <Label htmlFor={`${idPrefix}-cleanup-msg-days`}>消息记录保留</Label>
                      <NumberInput
                        id={`${idPrefix}-cleanup-msg-days`}
                        min={1}
                        unit="天"
                        value={form.DATA_CLEANUP_MESSAGE_DAYS ?? 90}
                        onValueChange={v => setField('DATA_CLEANUP_MESSAGE_DAYS', v)}
                      />
                    </div>
                    <div>
                      <Label htmlFor={`${idPrefix}-cleanup-dl-days`}>下载历史保留</Label>
                      <NumberInput
                        id={`${idPrefix}-cleanup-dl-days`}
                        min={1}
                        unit="天"
                        value={form.DATA_CLEANUP_DOWNLOAD_HISTORY_DAYS ?? 180}
                        onValueChange={v => setField('DATA_CLEANUP_DOWNLOAD_HISTORY_DAYS', v)}
                      />
                    </div>
                    <div>
                      <Label htmlFor={`${idPrefix}-cleanup-tf-days`}>整理历史保留</Label>
                      <NumberInput
                        id={`${idPrefix}-cleanup-tf-days`}
                        min={1}
                        unit="天"
                        value={form.DATA_CLEANUP_TRANSFER_HISTORY_DAYS ?? 1095}
                        onValueChange={v => setField('DATA_CLEANUP_TRANSFER_HISTORY_DAYS', v)}
                      />
                    </div>
                  </div>
                </div>
              )}

              {tab === 'log' && (
                <div className="space-y-4">
                  <div className="mp-well p-4 grid grid-cols-1 sm:grid-cols-2 gap-4">
                    <div>
                      <Label htmlFor={`${idPrefix}-log-level`}>全局日志级别</Label>
                      <Select
                        id={`${idPrefix}-log-level`}
                        value={form.LOG_LEVEL || 'INFO'}
                        onValueChange={v => setField('LOG_LEVEL', v)}
                        options={[
                          { value: 'DEBUG', label: 'DEBUG' },
                          { value: 'INFO', label: 'INFO（推荐）' },
                          { value: 'WARNING', label: 'WARNING' },
                          { value: 'ERROR', label: 'ERROR' },
                        ]}
                      />
                    </div>
                    <div>
                      <Label htmlFor={`${idPrefix}-log-max-size`}>单文件滚动上限</Label>
                      <NumberInput
                        id={`${idPrefix}-log-max-size`}
                        min={1}
                        max={200}
                        unit="MB"
                        value={form.LOG_MAX_FILE_SIZE ?? 10}
                        onValueChange={v => setField('LOG_MAX_FILE_SIZE', v)}
                      />
                    </div>
                  </div>
                </div>
              )}

              {tab === 'lab' && (
                <div className="space-y-4">
                  <div className="mp-switch-card flex items-center justify-between gap-3 px-3.5 py-2.5">
                    <span className="text-[13px] font-medium text-[var(--fg-primary)]">信息密度</span>
                    <SegmentedControl
                      size="sm"
                      ariaLabel="界面信息密度"
                      value={density}
                      onValueChange={setDensity}
                      options={[
                        { value: 'default' as const, label: '标准' },
                        { value: 'compact' as const, label: '紧凑' },
                      ]}
                    />
                  </div>

                  <div className="mp-well p-4 grid grid-cols-1 sm:grid-cols-2 gap-4 items-end">
                    <div>
                      <Label htmlFor={`${idPrefix}-transfer-threads`}>并发整理协程数</Label>
                      <NumberInput
                        id={`${idPrefix}-transfer-threads`}
                        min={1}
                        max={16}
                        value={form.TRANSFER_THREADS ?? 2}
                        onValueChange={v => setField('TRANSFER_THREADS', v)}
                      />
                    </div>
                  </div>
                </div>
              )}
            </div>

            <div className="px-5 py-3 border-t border-[var(--mp-hairline)] flex items-center justify-end gap-2 shrink-0">
              <Button variant="ghost" size="sm" onClick={() => confirmLeave(() => onOpenChange(false))}>
                <X className="h-3.5 w-3.5" /> 取消
              </Button>
              <Button
                variant="primary"
                size="sm"
                loading={saving}
                onClick={() => {
                  const envPayload = {
                    ...form,
                    DEBUG: String(form.LOG_LEVEL || 'INFO').toUpperCase() === 'DEBUG',
                    SECURITY_IMAGE_DOMAINS: String(form.SECURITY_IMAGE_DOMAINS || '')
                      .split(',')
                      .map(s => s.trim())
                      .filter(Boolean),
                  }
                  onSave(envPayload, scraping)
                }}
              >
                <Save className="h-3.5 w-3.5" /> 保存并热生效
              </Button>
            </div>
          </div>
        </div>
      </DialogContent>
    </Dialog>
    {guardDialog}
    </>
  )
}

// ==================== 9. 工具弹窗（二级分类 / Filter PK / NeoLex 沙盒） ====================

export function CategoryYamlModal({ open, onOpenChange }: { open: boolean; onOpenChange: (open: boolean) => void }) {
  const [yamlDirty, setYamlDirty] = useState(false)
  const { confirmLeave, guardDialog } = useUnsavedGuard(open && yamlDirty)

  return (
    <>
    <Dialog open={open} onOpenChange={next => (next ? onOpenChange(true) : confirmLeave(() => onOpenChange(false)))}>
      <DialogContent size="lg">
        <DialogHeader>
          <DialogTitle>二级分类策略 (category.yaml)</DialogTitle>
        </DialogHeader>
        <DialogBody>
          <CategoryYamlEditor onDirtyChange={setYamlDirty} />
        </DialogBody>
      </DialogContent>
    </Dialog>
    {guardDialog}
    </>
  )
}

export function FilterPkModal({
  open,
  ruleGroups,
  onOpenChange,
}: {
  open: boolean
  ruleGroups?: string[]
  onOpenChange: (open: boolean) => void
}) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="lg">
        <DialogHeader>
          <DialogTitle>规则对比模拟器（Filter PK）</DialogTitle>
        </DialogHeader>
        <DialogBody>
          <FilterPkSimulator ruleGroups={ruleGroups} />
        </DialogBody>
      </DialogContent>
    </Dialog>
  )
}

export function NeoLexSandboxModal({ open, onOpenChange }: { open: boolean; onOpenChange: (open: boolean) => void }) {
  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="lg">
        <DialogHeader>
          <DialogTitle>词法识别对比沙盒（NeoLex v2）</DialogTitle>
        </DialogHeader>
        <DialogBody>
          <NeoLexSandbox />
        </DialogBody>
      </DialogContent>
    </Dialog>
  )
}

// ==================== 10. 过滤规则组分享码（Base64 / JSON）导入与导出弹窗 ====================

export function encodeRuleShareBase64(payload: unknown): string {
  const json = JSON.stringify(payload)
  const bytes = new TextEncoder().encode(json)
  let binary = ''
  for (let i = 0; i < bytes.length; i += 1) {
    binary += String.fromCharCode(bytes[i])
  }
  return btoa(binary)
}

export function decodeRuleSharePayload(raw: string): {
  profiles: StructuredFilterProfile[]
  customRules: CustomFilterRule[]
  error?: string
} {
  const trimmed = raw.trim()
  if (!trimmed) return { profiles: [], customRules: [], error: '请输入分享码或 JSON 内容' }

  const tryParseJson = (text: string): unknown => {
    return JSON.parse(text)
  }

  let parsed: unknown = null
  try {
    parsed = tryParseJson(trimmed)
  } catch {
    // 按 Base64（兼容带 MP-RULE: 前缀或 URL-safe 字符）解码
    try {
      const cleaned = trimmed
        .replace(/^mp[-_]?rule:/i, '')
        .replace(/\s+/g, '')
        .replace(/-/g, '+')
        .replace(/_/g, '/')
      const padded = cleaned + '='.repeat((4 - (cleaned.length % 4)) % 4)
      const binary = atob(padded)
      const bytes = new Uint8Array(binary.length)
      for (let i = 0; i < binary.length; i += 1) {
        bytes[i] = binary.charCodeAt(i)
      }
      const decoded = new TextDecoder('utf-8').decode(bytes)
      parsed = tryParseJson(decoded)
    } catch {
      return { profiles: [], customRules: [], error: '无法解析分享码，请确认内容为有效的 Base64 分享码或 JSON' }
    }
  }

  const profiles: StructuredFilterProfile[] = []
  const customRules: CustomFilterRule[] = []

  const absorbItem = (entry: unknown) => {
    if (!entry || typeof entry !== 'object') return
    const rec = entry as Record<string, unknown>
    if (
      typeof rec.name === 'string' &&
      rec.name.trim() &&
      (rec.l1 !== undefined || Array.isArray(rec.l2_tiers) || Array.isArray(rec.l3_weights))
    ) {
      profiles.push({
        name: rec.name.trim(),
        description: typeof rec.description === 'string' ? rec.description : '',
        enabled: rec.enabled !== false,
        media_type: typeof rec.media_type === 'string' ? rec.media_type : '',
        category: typeof rec.category === 'string' ? rec.category : '',
        l1: rec.l1 && typeof rec.l1 === 'object' ? (rec.l1 as StructuredFilterProfile['l1']) : {},
        l2_tiers: Array.isArray(rec.l2_tiers) ? (rec.l2_tiers as L2QualityTier[]) : [],
        l3_weights: Array.isArray(rec.l3_weights) ? (rec.l3_weights as L3WeightRule[]) : [],
        upgrade_min_delta: Number.isFinite(Number(rec.upgrade_min_delta)) ? Number(rec.upgrade_min_delta) : 25,
      })
      return
    }
    if (typeof rec.id === 'string' && rec.id.trim() && typeof rec.name === 'string' && rec.name.trim()) {
      customRules.push({
        id: rec.id.trim(),
        name: rec.name.trim(),
        include: typeof rec.include === 'string' ? rec.include : '',
        exclude: typeof rec.exclude === 'string' ? rec.exclude : '',
        size_range: typeof rec.size_range === 'string' ? rec.size_range : '',
        seeders: typeof rec.seeders === 'string' ? rec.seeders : '',
        publish_time: typeof rec.publish_time === 'string' ? rec.publish_time : '',
        description: typeof rec.description === 'string' ? rec.description : '',
      })
    }
  }

  if (Array.isArray(parsed)) {
    parsed.forEach(absorbItem)
  } else if (parsed && typeof parsed === 'object') {
    const obj = parsed as Record<string, unknown>
    if (Array.isArray(obj.profiles)) obj.profiles.forEach(absorbItem)
    if (Array.isArray(obj.rule_groups)) obj.rule_groups.forEach(absorbItem)
    if (Array.isArray(obj.custom_rules)) obj.custom_rules.forEach(absorbItem)
    if (Array.isArray(obj.rules)) obj.rules.forEach(absorbItem)
    if (profiles.length === 0 && customRules.length === 0) {
      absorbItem(obj)
    }
  }

  if (profiles.length === 0 && customRules.length === 0) {
    return { profiles: [], customRules: [], error: '未在内容中识别到有效的过滤规则组或自定义规则' }
  }
  return { profiles, customRules }
}

export function RuleShareModal({
  open,
  mode,
  profiles,
  customRules,
  saving = false,
  onOpenChange,
  onImport,
}: {
  open: boolean
  mode: 'export' | 'import'
  profiles: StructuredFilterProfile[]
  customRules: CustomFilterRule[]
  saving?: boolean
  onOpenChange: (open: boolean) => void
  onImport: (imported: { profiles: StructuredFilterProfile[]; customRules: CustomFilterRule[] }) => void
}) {
  const [activeMode, setActiveMode] = useState<'export' | 'import'>(mode)
  const [exportFormat, setExportFormat] = useState<'base64' | 'json'>('base64')
  const [includeCustomRules, setIncludeCustomRules] = useState(true)
  const [inputText, setInputText] = useState('')

  useEffect(() => {
    if (open) {
      setActiveMode(mode)
      setInputText('')
    }
  }, [open, mode])

  const exportPayload = includeCustomRules
    ? {
        version: 'mp-neo-rules-v1',
        profiles,
        custom_rules: customRules,
      }
    : {
        version: 'mp-neo-rules-v1',
        profiles,
      }

  const exportText =
    exportFormat === 'base64'
      ? `MP-RULE:${encodeRuleShareBase64(exportPayload)}`
      : JSON.stringify(exportPayload, null, 2)

  const parsedImport = inputText.trim() ? decodeRuleSharePayload(inputText) : null
  const isDirty = open && activeMode === 'import' && inputText.trim().length > 0
  const { confirmLeave, guardDialog } = useUnsavedGuard(isDirty)

  return (
    <>
    <Dialog open={open} onOpenChange={next => (next ? onOpenChange(true) : confirmLeave(() => onOpenChange(false)))}>
      <DialogContent size="lg">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <Share2 className="h-4 w-4 text-[var(--accent-text)]" />
            过滤规则分享码（导入 / 导出）
          </DialogTitle>
          <DialogDescription>支持 Base64 分享码与 JSON 导入导出</DialogDescription>
        </DialogHeader>

        <DialogBody className="space-y-4">
          <div className="flex items-center justify-between gap-2 flex-wrap">
            <SegmentedControl
              size="sm"
              roleMode="tab"
              ariaLabel="分享码模式"
              value={activeMode}
              onValueChange={setActiveMode}
              options={[
                { value: 'export' as const, label: '导出分享码' },
                { value: 'import' as const, label: '导入分享码' },
              ]}
            />

            {activeMode === 'export' && (
              <div className="flex items-center gap-2">
                <button
                  type="button"
                  onClick={() => setExportFormat(f => (f === 'base64' ? 'json' : 'base64'))}
                  className="text-xs px-2.5 h-7 rounded-md border border-[var(--border-hairline)] bg-[var(--surface-recessed)] text-[var(--fg-secondary)] hover:text-[var(--fg-primary)] cursor-pointer"
                >
                  当前格式：{exportFormat === 'base64' ? 'Base64 分享码' : 'JSON 原文'}（点此切换）
                </button>
                {customRules.length > 0 && (
                  <label className="inline-flex items-center gap-1.5 text-xs text-[var(--fg-secondary)] cursor-pointer select-none">
                    <Checkbox
                      checked={includeCustomRules}
                      onCheckedChange={checked => setIncludeCustomRules(Boolean(checked))}
                    />
                    <span>附带旧自定义规则 ({customRules.length})</span>
                  </label>
                )}
              </div>
            )}
          </div>

          {activeMode === 'export' ? (
            <div className="space-y-3">
              <div className="text-xs text-[var(--fg-muted)]">
                将导出 <span className="font-semibold text-[var(--fg-primary)]">{profiles.length}</span> 个三层过滤规则组（L1-L3）
                {includeCustomRules && customRules.length > 0 ? ` 与 ${customRules.length} 条自定义规则` : ''}。
              </div>
              <Textarea
                aria-label="导出的过滤规则分享码或 JSON"
                rows={10}
                readOnly
                value={exportText}
                className="font-mono text-xs break-all"
              />
            </div>
          ) : (
            <div className="space-y-3">
              <Label htmlFor="rule-share-import-text">粘贴 Base64 分享码（支持 MP-RULE:... 前缀）或原始 JSON</Label>
              <Textarea
                id="rule-share-import-text"
                rows={10}
                value={inputText}
                onChange={e => setInputText(e.target.value)}
                placeholder="粘贴 MP-RULE:eyJ... 分享码或 JSON 文本..."
                className="font-mono text-xs"
              />
              {parsedImport?.error ? (
                <div className="text-xs text-[var(--status-err)]">{parsedImport.error}</div>
              ) : parsedImport ? (
                <div className="mp-well px-3 py-2 text-xs text-[var(--fg-secondary)] flex items-center gap-2 flex-wrap">
                  <span>解析成功：</span>
                  {parsedImport.profiles.length > 0 && (
                    <Badge tone="accent">{parsedImport.profiles.length} 个三层过滤规则组（L1-L3）</Badge>
                  )}
                  {parsedImport.customRules.length > 0 && (
                    <Badge tone="ok">{parsedImport.customRules.length} 条自定义规则</Badge>
                  )}
                  <span className="mp-text-ui text-[var(--fg-muted)]">（同名规则组/同 ID 规则将覆盖更新，其余追加）</span>
                </div>
              ) : null}
            </div>
          )}
        </DialogBody>

        <DialogFooter>
          <Button variant="ghost" size="sm" onClick={() => confirmLeave(() => onOpenChange(false))}>
            关闭
          </Button>
          {activeMode === 'export' ? (
            <>
              <Button
                variant="secondary"
                size="sm"
                onClick={() => {
                  const blob = new Blob([exportText], { type: 'text/plain;charset=utf-8' })
                  const url = URL.createObjectURL(blob)
                  const a = document.createElement('a')
                  a.href = url
                  a.download = exportFormat === 'base64' ? 'moviepilot-rules-share.txt' : 'moviepilot-rules.json'
                  a.click()
                  URL.revokeObjectURL(url)
                  toast.success('已导出规则文件')
                }}
              >
                <Download className="h-3.5 w-3.5" />
                下载文件
              </Button>
              <Button
                variant="primary"
                size="sm"
                onClick={async () => {
                  const ok = await copyTextToClipboard(exportText)
                  if (ok) {
                    toast.success(exportFormat === 'base64' ? 'Base64 分享码已复制' : '规则 JSON 已复制')
                  } else {
                    toast.error('复制失败，请手动选中复制或下载文件')
                  }
                }}
              >
                <Copy className="h-3.5 w-3.5" />
                复制{exportFormat === 'base64' ? '分享码' : ' JSON'}
              </Button>
            </>
          ) : (
            <Button
              variant="primary"
              size="sm"
              loading={saving}
              disabled={!parsedImport || Boolean(parsedImport.error)}
              onClick={() => {
                if (!parsedImport || parsedImport.error) return
                onImport({
                  profiles: parsedImport.profiles,
                  customRules: parsedImport.customRules,
                })
              }}
            >
              <Upload className="h-3.5 w-3.5" />
              确认导入
            </Button>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
    {guardDialog}
    </>
  )
}
