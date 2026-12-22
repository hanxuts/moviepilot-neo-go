import { useEffect, useMemo, useRef, useState } from 'react'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  ArrowLeftRight,
  ArrowUpCircle,
  CheckCircle2,
  Download,
  ExternalLink,
  FileArchive,
  Globe,
  Plus,
  RefreshCw,
  ShieldAlert,
  Trash2,
  Upload,
} from 'lucide-react'
import {
  Badge,
  Button,
  ConfirmDialog,
  Dialog,
  DialogBody,
  DialogContent,
  DialogHeader,
  DialogTitle,
  EmptyState,
  InlineNote,
  Input,
  Label,
  SearchInput,
  SegmentedControl,
  Skeleton,
  Well,
  cn,
  toast,
} from '@/design-system'
import {
  addPluginRegistry,
  compareSemver,
  deletePluginRegistry,
  fetchPluginCatalog,
  inspectUploadedPluginArchive,
  listPluginRegistries,
  savePluginDownloadProxy,
  type InstalledPlugin,
  type PluginCatalogEntry,
  type PluginInstallInspectRequest,
  type PluginInstallInspectResult,
  type PluginRegistrySource,
} from '@/api/plugins'
import type { PluginTrustLevel } from '@/plugin-runtime/hostBridge'
import { PluginPermissionDialog } from './PluginPermissionDialog'
import { PluginTrustBadge } from './PluginTrustBadge'

type DrawerTab = 'catalog' | 'sources' | 'upload'
type VersionRelation = 'install' | 'upgrade' | 'same' | 'switch'

function resolveSafeExternalUrl(raw?: string): string | undefined {
  const trimmed = (raw || '').trim()
  if (!trimmed) return undefined
  try {
    const parsed = new URL(trimmed)
    if (parsed.protocol === 'https:' || parsed.protocol === 'http:') {
      return parsed.href
    }
    return undefined
  } catch {
    return undefined
  }
}

function classifyVersionRelation(installed: boolean, targetVersion?: string, installedVersion?: string): VersionRelation {
  if (!installed) return 'install'
  const target = (targetVersion || '').trim()
  const current = (installedVersion || '').trim()
  if (!target || !current) return 'same'

  const cmp = compareSemver(target, current)
  if (cmp !== null) {
    if (cmp > 0) return 'upgrade'
    if (cmp === 0) return 'same'
    return 'switch'
  }
  const normTarget = target.replace(/^v/i, '')
  const normCurrent = current.replace(/^v/i, '')
  return normTarget === normCurrent ? 'same' : 'switch'
}

export interface PluginRegistryDrawerProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  installedPlugins: InstalledPlugin[]
  onInstalledChange?: () => void
}

export function PluginRegistryDrawer({
  open,
  onOpenChange,
  installedPlugins,
  onInstalledChange,
}: PluginRegistryDrawerProps) {
  const queryClient = useQueryClient()
  const fileInputRef = useRef<HTMLInputElement | null>(null)

  const [activeTab, setActiveTab] = useState<DrawerTab>('catalog')
  const [search, setSearch] = useState('')
  const [trustFilter, setTrustFilter] = useState<'all' | PluginTrustLevel>('all')

  // 源配置表单
  const [newSourceName, setNewSourceName] = useState('')
  const [newSourceUrl, setNewSourceUrl] = useState('')
  const [proxyPrefix, setProxyPrefix] = useState('')

  // 本地归档上传
  const [selectedFile, setSelectedFile] = useState<File | null>(null)
  const [isDraggingFile, setIsDraggingFile] = useState(false)

  // 移除自定义源二次确认
  const [deleteSourceTarget, setDeleteSourceTarget] = useState<PluginRegistrySource | null>(null)

  // 权限审批弹窗状态
  const [permDialogOpen, setPermDialogOpen] = useState(false)
  const [inspectReq, setInspectReq] = useState<PluginInstallInspectRequest | null>(null)
  const [uploadInspect, setUploadInspect] = useState<PluginInstallInspectResult | null>(null)
  const [uploadPendingFile, setUploadPendingFile] = useState<File | null>(null)

  const registriesQ = useQuery({
    queryKey: ['plugin', 'registries'],
    queryFn: listPluginRegistries,
    enabled: open,
  })

  const catalogQ = useQuery({
    queryKey: ['plugin', 'registries', 'catalog'],
    queryFn: () => fetchPluginCatalog(),
    enabled: open,
  })

  useEffect(() => {
    if (registriesQ.data) {
      setProxyPrefix(registriesQ.data.download_proxy || '')
    }
  }, [registriesQ.data])

  const installedById = useMemo(() => {
    const map = new Map<string, InstalledPlugin>()
    for (const p of installedPlugins) {
      map.set(p.id, p)
    }
    return map
  }, [installedPlugins])

  const mergedCatalog = useMemo(() => {
    const items = catalogQ.data?.items || []
    return items.map(item => {
      const local = installedById.get(item.id)
      const installed = item.installed || Boolean(local)
      const installedVersion = item.installed_version || local?.version
      const versionRelation = classifyVersionRelation(installed, item.version, installedVersion)
      const upgradable = versionRelation === 'upgrade'
      const sourceLink =
        resolveSafeExternalUrl(item.homepage) ||
        resolveSafeExternalUrl(item.author_url) ||
        resolveSafeExternalUrl(local?.author_url)
      return {
        ...item,
        installed,
        installed_version: installedVersion,
        upgradable,
        versionRelation,
        sourceLink,
      }
    })
  }, [catalogQ.data, installedById])

  const filteredCatalog = useMemo(() => {
    const q = search.trim().toLowerCase()
    const orderRank = (rel: VersionRelation) => {
      if (rel === 'upgrade') return 0
      if (rel === 'install') return 1
      if (rel === 'switch') return 2
      return 3
    }
    return mergedCatalog
      .filter(item => {
        if (trustFilter !== 'all' && item.trust_level !== trustFilter) return false
        if (!q) return true
        return `${item.name} ${item.id} ${item.description} ${item.author} ${item.registry_name}`
          .toLowerCase()
          .includes(q)
      })
      .sort((a, b) => orderRank(a.versionRelation) - orderRank(b.versionRelation))
  }, [mergedCatalog, search, trustFilter])

  const addSourceMut = useMutation({
    mutationFn: () =>
      addPluginRegistry({
        name: newSourceName.trim() || undefined,
        url: newSourceUrl.trim(),
        enabled: true,
      }),
    onSuccess: () => {
      toast.success('插件源已添加')
      setNewSourceName('')
      setNewSourceUrl('')
      void queryClient.invalidateQueries({ queryKey: ['plugin', 'registries'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '添加插件源失败'),
  })

  const deleteSourceMut = useMutation({
    mutationFn: (idOrUrl: string) => deletePluginRegistry(idOrUrl),
    onSuccess: () => {
      toast.success('已移除插件源')
      setDeleteSourceTarget(null)
      void queryClient.invalidateQueries({ queryKey: ['plugin', 'registries'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '移除插件源失败'),
  })

  const saveProxyMut = useMutation({
    mutationFn: () => savePluginDownloadProxy(proxyPrefix),
    onSuccess: () => {
      toast.success('GitHub 加速前缀已保存')
      void queryClient.invalidateQueries({ queryKey: ['plugin', 'registries'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '保存加速前缀失败'),
  })

  const uploadInspectMut = useMutation({
    mutationFn: (file: File) => inspectUploadedPluginArchive(file),
    onSuccess: (result, file) => {
      setInspectReq(null)
      setUploadInspect(result)
      setUploadPendingFile(file)
      setPermDialogOpen(true)
    },
    onError: err => toast.error(err instanceof Error ? err.message : '插件归档包预检失败'),
  })

  const openCatalogInstall = (entry: PluginCatalogEntry) => {
    setUploadInspect(null)
    setUploadPendingFile(null)
    setInspectReq({
      plugin_id: entry.id,
      registry_id: entry.registry_id || undefined,
      version: entry.version || undefined,
      package_url: entry.package_url,
    })
    setPermDialogOpen(true)
  }

  const handleFileChange = (file?: File | null) => {
    if (!file) {
      setSelectedFile(null)
      return
    }
    const lower = file.name.toLowerCase()
    if (!lower.endsWith('.tar.gz') && !lower.endsWith('.tgz') && !lower.endsWith('.zip')) {
      toast.error('仅支持 .tar.gz / .tgz / .zip 格式的插件归档包')
      return
    }
    setSelectedFile(file)
  }

  const refreshCatalog = async () => {
    try {
      await queryClient.fetchQuery({
        queryKey: ['plugin', 'registries', 'catalog'],
        queryFn: () => fetchPluginCatalog({ refresh: true }),
      })
    } catch (err) {
      toast.error(err instanceof Error ? err.message : '刷新插件目录失败，请稍后重试')
    }
  }

  const registries = registriesQ.data?.registries || []

  return (
    <>
      <Dialog open={open} onOpenChange={onOpenChange}>
        <DialogContent size="xl" className="max-w-4xl">
          <DialogHeader className="flex flex-wrap items-center justify-between gap-3">
            <DialogTitle>插件源与安装</DialogTitle>
            <SegmentedControl
              value={activeTab}
              onValueChange={setActiveTab}
              ariaLabel="插件安装方式"
              options={[
                { value: 'catalog', label: '插件目录', badge: mergedCatalog.length || undefined },
                { value: 'sources', label: '插件源与代理', badge: registries.length || undefined },
                { value: 'upload', label: '本地导入' },
              ]}
            />
          </DialogHeader>

          <DialogBody className="min-h-[360px] max-h-[70vh] overflow-y-auto space-y-4">
            {/* Tab 1: 可用插件目录（居中双列精简卡片） */}
            {activeTab === 'catalog' && (
              <div className="space-y-3">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <div className="flex items-center gap-2 flex-1 min-w-[200px]">
                    <SearchInput
                      size="sm"
                      value={search}
                      onValueChange={setSearch}
                      placeholder="搜索插件..."
                      className="flex-1 min-w-0"
                    />
                    <Button
                      size="icon"
                      variant="secondary"
                      title="刷新目录"
                      aria-label="刷新插件目录"
                      onClick={() => void refreshCatalog()}
                    >
                      <RefreshCw className={cn('h-3.5 w-3.5', catalogQ.isFetching && 'animate-spin')} />
                    </Button>
                  </div>

                  <div className="flex items-center gap-1 flex-wrap">
                    {(
                      [
                        { id: 'all', label: '全部' },
                        { id: 'official', label: '官方' },
                        { id: 'verified', label: '认证作者' },
                        { id: 'community', label: '社区来源' },
                      ] as const
                    ).map(item => (
                      <button
                        key={item.id}
                        type="button"
                        onClick={() => setTrustFilter(item.id)}
                        className={cn(
                          'mp-touch-target h-7 px-2.5 rounded-md text-xs font-medium transition-colors cursor-pointer',
                          trustFilter === item.id
                            ? 'bg-[var(--accent-soft)] text-[var(--accent-text)]'
                            : 'bg-[var(--tile-bg)] text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
                        )}
                      >
                        {item.label}
                      </button>
                    ))}
                  </div>
                </div>

                {catalogQ.data?.fetched_via_proxy && (
                  <InlineNote tone="warn">
                    部分源索引直连失败，已回退通过加速代理获取；安装前请核对来源与权限。
                  </InlineNote>
                )}

                {catalogQ.data?.registries
                  ?.filter(r => Boolean(r.error))
                  .map(r => (
                    <InlineNote key={`err-${r.registry_id || r.url}`} tone="err">
                      源「{r.registry_name || r.registry_id}」拉取异常：{r.error}
                    </InlineNote>
                  ))}

                {catalogQ.isLoading ? (
                  <div className="grid grid-cols-1 md:grid-cols-2 gap-3">
                    {Array.from({ length: 6 }).map((_, idx) => (
                      <Skeleton key={idx} className="h-[108px] w-full rounded-xl" />
                    ))}
                  </div>
                ) : catalogQ.isError ? (
                  <InlineNote tone="err">
                    拉取插件目录失败：{catalogQ.error instanceof Error ? catalogQ.error.message : '网络异常'}
                  </InlineNote>
                ) : filteredCatalog.length === 0 ? (
                  <Well padding="md">
                    <EmptyState
                      icon={<Globe className="h-7 w-7" />}
                      title={mergedCatalog.length === 0 ? '当前插件源暂无可用插件' : '没有匹配的插件'}
                      description={
                        mergedCatalog.length === 0
                          ? '可在「插件源与代理」添加自定义源，或通过「本地导入」安装归档包'
                          : undefined
                      }
                    />
                  </Well>
                ) : (
                  <div className="grid grid-cols-1 md:grid-cols-2 gap-3">
                    {filteredCatalog.map(entry => {
                      return (
                        <div
                          key={`${entry.registry_id}:${entry.id}:${entry.version}`}
                          className="mp-card p-4 flex flex-col justify-between gap-2"
                        >
                          <div className="space-y-2 min-w-0">
                            <div className="flex items-center justify-between gap-2">
                              <div className="flex items-baseline gap-1.5 min-w-0">
                                <span
                                  title={entry.name}
                                  className="text-sm font-semibold text-[var(--fg-primary)] truncate"
                                >
                                  {entry.name}
                                </span>
                                {entry.version && (
                                  <span className="mp-text-ui tabular-nums text-[var(--fg-muted)] shrink-0">
                                    v{entry.version}
                                  </span>
                                )}
                              </div>

                              <div className="shrink-0">
                                {!entry.compatible || !entry.platform_supported ? (
                                  <Button size="xs" variant="secondary" disabled>
                                    {!entry.platform_supported ? '架构不符' : '不兼容'}
                                  </Button>
                                ) : entry.versionRelation === 'upgrade' ? (
                                  <Button size="xs" variant="primary" onClick={() => openCatalogInstall(entry)}>
                                    <ArrowUpCircle className="h-3.5 w-3.5" />
                                    升级
                                  </Button>
                                ) : entry.versionRelation === 'switch' ? (
                                  <Button size="xs" variant="secondary" onClick={() => openCatalogInstall(entry)}>
                                    <ArrowLeftRight className="h-3.5 w-3.5" />
                                    切换版本
                                  </Button>
                                ) : entry.installed ? (
                                  <Button size="xs" variant="outline" onClick={() => openCatalogInstall(entry)}>
                                    重装
                                  </Button>
                                ) : (
                                  <Button size="xs" variant="primary" onClick={() => openCatalogInstall(entry)}>
                                    <Download className="h-3.5 w-3.5" />
                                    安装
                                  </Button>
                                )}
                              </div>
                            </div>

                            {entry.description && (
                              <p
                                title={entry.description}
                                className="text-xs text-[var(--fg-secondary)] leading-5 line-clamp-1"
                              >
                                {entry.description}
                              </p>
                            )}
                          </div>

                          <div className="pt-2 border-t border-[var(--mp-hairline)] flex items-center justify-between gap-2 mp-text-ui">
                            <div className="flex items-center gap-1.5 min-w-0">
                              <PluginTrustBadge level={entry.trust_level} author={entry.publisher || entry.author} />
                              {entry.author && (
                                <span className="text-[var(--fg-muted)] truncate">{entry.author}</span>
                              )}
                              {entry.sourceLink && (
                                <a
                                  href={entry.sourceLink}
                                  target="_blank"
                                  rel="noopener noreferrer"
                                  aria-label="核验来源"
                                  title={`核验来源：${entry.sourceLink}`}
                                  className="inline-flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--accent-text)] transition-colors shrink-0"
                                >
                                  <ExternalLink className="h-3 w-3" />
                                </a>
                              )}
                            </div>

                            <div className="flex items-center gap-1.5 shrink-0 flex-wrap justify-end">
                              {entry.versionRelation === 'same' && (
                                <span className="inline-flex items-center gap-1 text-[var(--status-ok)]">
                                  <CheckCircle2 className="h-3 w-3" />
                                  已安装
                                </span>
                              )}
                              {entry.versionRelation === 'upgrade' && entry.installed_version && (
                                <Badge tone="accent">
                                  可升级 v{entry.installed_version} → v{entry.version}
                                </Badge>
                              )}
                              {entry.versionRelation === 'switch' && entry.installed_version && (
                                <Badge tone="warn">
                                  已装 v{entry.installed_version}
                                </Badge>
                              )}
                              {entry.fetched_via_proxy && <Badge tone="warn">经代理获取</Badge>}
                              {!entry.platform_supported && <Badge tone="err">不支持当前平台</Badge>}
                              {!entry.compatible && (
                                <Badge tone="err" title={entry.compat_reason}>
                                  不兼容{entry.min_core_version ? ` (需 ≥${entry.min_core_version})` : ''}
                                </Badge>
                              )}
                            </div>
                          </div>
                        </div>
                      )
                    })}
                  </div>
                )}
              </div>
            )}

            {/* Tab 2: 插件源与 GitHub 加速前缀 */}
            {activeTab === 'sources' && (
              <div className="space-y-4">
                <Well padding="sm" className="space-y-2">
                  <Label htmlFor="plugin-download-proxy">GitHub 加速前缀（可选覆盖）</Label>
                  <div className="flex items-center gap-2">
                    <Input
                      id="plugin-download-proxy"
                      value={proxyPrefix}
                      onChange={e => setProxyPrefix(e.target.value)}
                      placeholder={
                        !proxyPrefix &&
                        registriesQ.data?.download_proxy_source === 'github_proxy' &&
                        registriesQ.data?.effective_download_proxy
                          ? `留空沿用系统 GITHUB_PROXY（${registriesQ.data.effective_download_proxy}）`
                          : '例如 https://gh-proxy.com/（留空自动沿用系统 GITHUB_PROXY）'
                      }
                      className="font-mono text-xs mp-privacy"
                    />
                    <Button
                      size="sm"
                      variant="secondary"
                      loading={saveProxyMut.isPending}
                      onClick={() => saveProxyMut.mutate()}
                    >
                      保存
                    </Button>
                  </div>
                  <p className="text-xs text-[var(--fg-muted)]">
                    留空沿用系统 <code className="font-mono">GITHUB_PROXY</code>，索引直连失败时自动回退加速前缀，安装包严格校验 SHA-256。
                  </p>
                </Well>

                <Well padding="sm" className="space-y-3">
                  <p className="text-xs font-semibold text-[var(--fg-primary)]">添加自定义 GitHub 插件源</p>
                  <div className="grid grid-cols-1 sm:grid-cols-3 gap-2">
                    <div>
                      <Label htmlFor="registry-name-input">名称（可选）</Label>
                      <Input
                        id="registry-name-input"
                        value={newSourceName}
                        onChange={e => setNewSourceName(e.target.value)}
                        placeholder="如：社区字幕源"
                      />
                    </div>
                    <div className="sm:col-span-2">
                      <Label htmlFor="registry-url-input">源索引地址（registry.json URL）</Label>
                      <div className="flex items-center gap-2">
                        <Input
                          id="registry-url-input"
                          value={newSourceUrl}
                          onChange={e => setNewSourceUrl(e.target.value)}
                          placeholder="https://raw.githubusercontent.com/<owner>/<repo>/main/registry.json"
                          className="font-mono text-xs mp-privacy"
                        />
                        <Button
                          size="sm"
                          variant="primary"
                          disabled={!newSourceUrl.trim()}
                          loading={addSourceMut.isPending}
                          onClick={() => addSourceMut.mutate()}
                          className="shrink-0"
                        >
                          <Plus className="h-3.5 w-3.5" />
                          添加插件源
                        </Button>
                      </div>
                    </div>
                  </div>
                </Well>

                <div className="space-y-2">
                  <p className="text-xs font-semibold text-[var(--fg-secondary)]">已配置插件源（{registries.length}）</p>
                  {registriesQ.isLoading ? (
                    <Skeleton className="h-20 w-full rounded-xl" />
                  ) : registries.length === 0 ? (
                    <Well padding="sm" className="text-xs text-[var(--fg-muted)]">
                      暂无已配置插件源
                    </Well>
                  ) : (
                    <div className="space-y-2">
                      {registries.map(source => {
                        const isBuiltin = Boolean(source.builtin || source.trust_level === 'official')
                        return (
                          <Well key={source.id || source.url} padding="sm" className="flex items-start justify-between gap-2">
                            <div className="min-w-0 space-y-1">
                              <div className="flex items-center gap-1.5 flex-wrap">
                                <span className="text-[13px] font-medium text-[var(--fg-primary)] truncate">
                                  {source.name || source.id}
                                </span>
                                {source.trust_level && <PluginTrustBadge level={source.trust_level} />}
                                {isBuiltin && <Badge tone="neutral">内置</Badge>}
                              </div>
                              <p className="text-xs font-mono text-[var(--fg-muted)] break-all mp-privacy">{source.url}</p>
                              {source.last_error && (
                                <p className="text-xs text-[var(--status-err)] mp-privacy">最近拉取异常：{source.last_error}</p>
                              )}
                            </div>
                            {!isBuiltin && (
                              <Button
                                size="icon-sm"
                                variant="ghost"
                                title="移除该插件源"
                                aria-label={`移除插件源 ${source.name || source.id || source.url}`}
                                disabled={deleteSourceMut.isPending}
                                onClick={() => setDeleteSourceTarget(source)}
                                className="text-[var(--fg-muted)] hover:text-[var(--status-err)] shrink-0"
                              >
                                <Trash2 className="h-3.5 w-3.5" />
                              </Button>
                            )}
                          </Well>
                        )
                      })}
                    </div>
                  )}
                </div>
              </div>
            )}

            {/* Tab 3: 本地归档上传导入 */}
            {activeTab === 'upload' && (
              <div className="space-y-4">
                <InlineNote tone="warn" icon={<ShieldAlert className="h-4 w-4 shrink-0 mt-0.5" />}>
                  本地导入的归档包信任等级固定为 <strong>「社区来源」（未经过官方签名认证）</strong>，上传后将进行清单与架构安全预检，并在无同源沙箱中隔离运行。
                </InlineNote>

                <Well
                  padding="md"
                  data-testid="plugin-archive-dropzone"
                  onDragOver={e => {
                    e.preventDefault()
                    if (e.dataTransfer) e.dataTransfer.dropEffect = 'copy'
                    if (!isDraggingFile) setIsDraggingFile(true)
                  }}
                  onDragLeave={e => {
                    if (e.currentTarget.contains(e.relatedTarget as Node | null)) return
                    setIsDraggingFile(false)
                  }}
                  onDrop={e => {
                    e.preventDefault()
                    setIsDraggingFile(false)
                    const droppedFile = e.dataTransfer?.files?.[0] || null
                    if (droppedFile) handleFileChange(droppedFile)
                  }}
                  className={cn(
                    'space-y-3 text-center border border-dashed transition-colors',
                    isDraggingFile
                      ? 'border-[var(--accent-primary)] bg-[var(--accent-soft)]/50'
                      : 'border-[var(--border-hairline)]',
                  )}
                >
                  <input
                    ref={fileInputRef}
                    type="file"
                    accept=".tar.gz,.tgz,.zip,application/gzip,application/zip"
                    aria-label="选择本地插件归档包"
                    className="hidden"
                    onChange={e => handleFileChange(e.target.files?.[0] || null)}
                  />
                  <div className="mx-auto h-11 w-11 rounded-xl bg-[var(--tile-bg)] flex items-center justify-center text-[var(--fg-secondary)]">
                    <FileArchive className="h-5 w-5" />
                  </div>
                  <div className="space-y-1">
                    <p className="text-[13px] font-medium text-[var(--fg-primary)]">
                      {selectedFile
                        ? selectedFile.name
                        : isDraggingFile
                          ? '松开鼠标以导入该归档包'
                          : '拖拽或选择本地插件压缩包'}
                    </p>
                    <p className="text-xs text-[var(--fg-muted)]">
                      {selectedFile
                        ? `${(selectedFile.size / 1024 / 1024).toFixed(2)} MB · 将先进行安全解压与清单预检`
                        : '支持 .tar.gz / .tgz / .zip，自动校验架构与路径安全'}
                    </p>
                  </div>
                  <div className="flex items-center justify-center gap-2 pt-1">
                    <Button size="sm" variant="secondary" onClick={() => fileInputRef.current?.click()}>
                      <Upload className="h-3.5 w-3.5" />
                      {selectedFile ? '重新选择' : '选择文件'}
                    </Button>
                    <Button
                      size="sm"
                      variant="primary"
                      disabled={!selectedFile}
                      loading={uploadInspectMut.isPending}
                      onClick={() => selectedFile && uploadInspectMut.mutate(selectedFile)}
                    >
                      预检并审批权限
                    </Button>
                  </div>
                </Well>
              </div>
            )}
          </DialogBody>
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        open={Boolean(deleteSourceTarget)}
        onOpenChange={nextOpen => {
          if (!nextOpen && !deleteSourceMut.isPending) setDeleteSourceTarget(null)
        }}
        title="移除自定义插件源？"
        description={
          deleteSourceTarget
            ? `确认移除插件源「${deleteSourceTarget.name || deleteSourceTarget.id}」（${deleteSourceTarget.url}）？已安装的插件不会受影响，但目录将不再从此源拉取更新。`
            : undefined
        }
        confirmText="确认移除"
        tone="danger"
        loading={deleteSourceMut.isPending}
        onConfirm={() => {
          if (deleteSourceTarget) {
            deleteSourceMut.mutate(deleteSourceTarget.id || deleteSourceTarget.url)
          }
        }}
      />

      <PluginPermissionDialog
        open={permDialogOpen}
        onOpenChange={nextOpen => {
          setPermDialogOpen(nextOpen)
          if (!nextOpen) {
            setInspectReq(null)
            setUploadInspect(null)
            setUploadPendingFile(null)
          }
        }}
        inspectRequest={inspectReq}
        initialInspect={uploadInspect}
        uploadFile={uploadPendingFile}
        onCompleted={() => {
          setSelectedFile(null)
          void queryClient.invalidateQueries({ queryKey: ['plugin'] })
          onInstalledChange?.()
        }}
      />
    </>
  )
}
