import { useEffect, useState } from 'react'
import { useNavigate, useParams } from 'react-router-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  AlertTriangle,
  ArrowLeft,
  History,
  MoreHorizontal,
  Play,
  RefreshCw,
  RotateCcw,
  RotateCw,
  ScrollText,
  ShieldAlert,
  Terminal,
  Trash2,
} from 'lucide-react'
import {
  Badge,
  Button,
  ConfirmDialog,
  DangerConfirmDialog,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  EmptyState,
  InlineNote,
  QueryErrorState,
  Skeleton,
  StatusDot,
  Switch,
  cn,
  toast,
} from '@/design-system'
import { api } from '@/lib/api/client'
import { assertApiSuccess } from '@/lib/api/assertSuccess'
import { getInstalledPlugin, isPluginPendingGrant, isPluginUIESMAuthorized, rollbackPlugin } from '@/api/plugins'
import { DeclarativeRenderer, type DeclarativeSchema } from '@/plugin-runtime/DeclarativeRenderer'
import { EsmPluginMount } from '@/plugin-runtime/EsmPluginMount'
import { useUIStore } from '@/stores/uiStore'
import { PluginPermissionDialog } from './PluginPermissionDialog'
import { PluginTrustBadge } from './PluginTrustBadge'
import { PluginUninstallDialog } from './PluginUninstallDialog'

export default function PluginDetailPage() {
  const { id = '' } = useParams()
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const openLogModal = useUIStore(s => s.openLogModal)
  const pluginId = decodeURIComponent(id)

  const [grantDialogOpen, setGrantDialogOpen] = useState(false)
  const [rollbackOpen, setRollbackOpen] = useState(false)
  const [resetOpen, setResetOpen] = useState(false)
  const [uninstallOpen, setUninstallOpen] = useState(false)

  // 切换插件详情路由时立即关闭页面内弹窗，避免跨插件误触发确认操作
  useEffect(() => {
    setGrantDialogOpen(false)
    setRollbackOpen(false)
    setResetOpen(false)
    setUninstallOpen(false)
  }, [pluginId])

  const metaQ = useQuery({
    queryKey: ['plugin', 'detail', pluginId],
    queryFn: () => getInstalledPlugin(pluginId),
    enabled: Boolean(pluginId),
  })

  const pageSchemaQ = useQuery({
    queryKey: ['plugin', 'page', pluginId],
    queryFn: () => api.get<DeclarativeSchema | { data?: DeclarativeSchema }>(`plugin/page/${encodeURIComponent(pluginId)}`),
    enabled: Boolean(pluginId),
    retry: false,
  })

  const reloadMut = useMutation({
    mutationFn: async () => {
      const res = await api.get(`plugin/reload/${encodeURIComponent(pluginId)}`)
      return assertApiSuccess(res, '热重载插件失败，请查看插件日志后重试')
    },
    onSuccess: () => {
      toast.success('插件已热重载')
      void queryClient.invalidateQueries({ queryKey: ['plugin'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '热重载插件失败，请查看插件日志后重试'),
  })

  const toggleMut = useMutation({
    mutationFn: async (running: boolean) => {
      const res = await api.post(`plugin/${encodeURIComponent(pluginId)}/${running ? 'stop' : 'start'}`)
      return assertApiSuccess(res, running ? '停用插件失败，请稍后重试' : '启用插件失败，请查看插件日志后重试')
    },
    onSuccess: (_, running) => {
      toast.success(running ? '插件进程已停用' : '插件进程已启动')
      void queryClient.invalidateQueries({ queryKey: ['plugin'] })
    },
    onError: (err, running) =>
      toast.error(
        err instanceof Error
          ? err.message
          : running
            ? '停用插件失败，请稍后重试'
            : '启用插件失败，请查看插件日志后重试',
      ),
  })

  const rollbackMut = useMutation({
    mutationFn: () => rollbackPlugin(pluginId, plugin?.backup_versions[0]),
    onSuccess: () => {
      toast.success('已回滚至上一版本')
      setRollbackOpen(false)
      void queryClient.invalidateQueries({ queryKey: ['plugin'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '回滚失败'),
  })

  const resetMut = useMutation({
    mutationFn: async () => {
      const res = await api.post(`plugin/${encodeURIComponent(pluginId)}/reset`)
      return assertApiSuccess(res, '重置插件状态失败，请稍后重试')
    },
    onSuccess: () => {
      toast.success(`已重置 ${plugin?.name || pluginId}`)
      setResetOpen(false)
      void queryClient.invalidateQueries({ queryKey: ['plugin'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '重置插件状态失败，请稍后重试'),
  })

  const plugin = metaQ.data
  const rawSchema = pageSchemaQ.data
  const schema: DeclarativeSchema | null =
    rawSchema && ('tabs' in rawSchema || 'kpis' in rawSchema || 'schema_version' in rawSchema)
      ? rawSchema
      : rawSchema && 'data' in rawSchema && rawSchema.data
        ? rawSchema.data
        : null

  // Fail-Closed：仅在后端详情接口明确确认已声明并获授 ui:esm 高危权限后，才允许挂载自定义 ESM / 沙箱 iframe 面板；
  // 严禁在插件详情未就绪或未授权时回退读取 schema.esm_entry / schema.iframe_entry 发起前端代码加载请求。
  const uiEsmAuthorized = Boolean(plugin && isPluginUIESMAuthorized(plugin))
  const uiEsmDeclared = Boolean(plugin?.permissions.includes('ui:esm'))
  const rawEsmEntry = uiEsmAuthorized ? plugin?.esm_entry || undefined : undefined
  const rawEsmCss = uiEsmAuthorized ? plugin?.esm_css || schema?.esm_css : undefined
  const rawIframeEntry = uiEsmAuthorized ? plugin?.iframe_entry || undefined : undefined
  const mountProtocol = uiEsmAuthorized ? plugin?.mount_protocol || schema?.mount_protocol : undefined
  const renderMode = plugin?.render_mode || schema?.render_mode || 'hybrid'
  const hasCustomUiEntry = uiEsmAuthorized && Boolean(rawEsmEntry || rawIframeEntry)
  const useCustomMount = hasCustomUiEntry && renderMode !== 'json_schema' && renderMode !== 'declarative'
  const uiEsmBlocked = Boolean(
    plugin &&
      !uiEsmAuthorized &&
      (plugin.ui_esm_blocked ||
        Boolean(plugin.esm_entry || plugin.iframe_entry || schema?.esm_entry || schema?.iframe_entry) ||
        renderMode === 'esm'),
  )

  const title = schema?.title || plugin?.name || pluginId
  const isActive = Boolean(plugin?.running)
  const isBusinessDisabled = Boolean(plugin && plugin.running && !plugin.enabled)
  const pendingGrant = Boolean(plugin && isPluginPendingGrant(plugin))

  return (
    <div className="space-y-4">
      {/* 极简轻盈单行页头 */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="flex items-center gap-2 min-w-0">
          <Button
            size="icon"
            variant="secondary"
            onClick={() => navigate('/plugins')}
            title="返回插件"
            aria-label="返回插件列表"
          >
            <ArrowLeft className="h-4 w-4" />
          </Button>
          <div className="min-w-0">
            <div className="flex items-center gap-2 min-w-0 flex-wrap">
              <StatusDot
                status={
                  plugin?.missing_binaries.length || plugin?.health === 'circuit_open'
                    ? 'err'
                    : pendingGrant || plugin?.health === 'degraded' || isBusinessDisabled
                      ? 'warn'
                      : isActive
                        ? 'ok'
                        : 'idle'
                }
              />
              <h1 className="text-[20px] font-semibold tracking-[-0.02em] text-[var(--fg-primary)] truncate">
                {title}
              </h1>
              {plugin?.version && (
                <span className="text-xs tabular-nums text-[var(--fg-muted)] shrink-0">
                  v{plugin.version}
                </span>
              )}
              {plugin && <PluginTrustBadge level={plugin.trust_level} author={plugin.publisher || plugin.author} />}
              {isBusinessDisabled && (
                <Badge tone="warn" className="shrink-0" title="插件进程已运行以便访问配置界面，但插件内启用开关尚未开启">
                  已运行 · 未启用
                </Badge>
              )}
            </div>
          </div>
        </div>

        <div className="flex items-center gap-2 shrink-0">
          {plugin && (
            <label className="inline-flex items-center gap-2 min-h-[36px] sm:h-8 px-2.5 rounded-lg bg-[var(--tile-bg)] text-xs text-[var(--fg-secondary)] cursor-pointer select-none">
              <span>{isActive ? (plugin.enabled ? '运行中' : '已运行 · 未启用') : '已停用'}</span>
              <Switch
                aria-label={`切换 ${title} 进程启停`}
                checked={isActive}
                disabled={toggleMut.isPending}
                className="mp-touch-target h-6 sm:h-5"
                onCheckedChange={() => toggleMut.mutate(isActive)}
              />
            </label>
          )}

          <Button size="sm" variant="ghost" onClick={() => openLogModal({ scope: `plugin:${pluginId}` })}>
            <ScrollText className="h-3.5 w-3.5" />
            日志
          </Button>

          <DropdownMenu>
            <DropdownMenuTrigger asChild>
              <Button size="icon" variant="secondary" title="更多操作" aria-label="更多插件操作">
                <MoreHorizontal className="h-4 w-4" />
              </Button>
            </DropdownMenuTrigger>
            <DropdownMenuContent align="end">
              {plugin && (
                <DropdownMenuItem onSelect={() => setGrantDialogOpen(true)}>
                  <ShieldAlert className="h-3.5 w-3.5" />
                  {pendingGrant ? '待授权：审批权限' : '已授权限审计'}
                </DropdownMenuItem>
              )}
              <DropdownMenuItem
                disabled={reloadMut.isPending}
                onSelect={() => reloadMut.mutate()}
              >
                <RotateCw className={cn('h-3.5 w-3.5', reloadMut.isPending && 'animate-spin')} />
                热重载插件
              </DropdownMenuItem>
              <DropdownMenuItem
                onSelect={() => {
                  void metaQ.refetch()
                  void pageSchemaQ.refetch()
                }}
              >
                <RefreshCw className={cn('h-3.5 w-3.5', (metaQ.isFetching || pageSchemaQ.isFetching) && 'animate-spin')} />
                刷新界面
              </DropdownMenuItem>
              <DropdownMenuSeparator />
              <DropdownMenuItem
                disabled={!plugin || (!plugin.can_rollback && plugin.backup_versions.length === 0)}
                onSelect={() => setRollbackOpen(true)}
              >
                <History className="h-3.5 w-3.5" />
                回滚上一版本
              </DropdownMenuItem>
              <DropdownMenuItem disabled={!plugin} onSelect={() => setResetOpen(true)}>
                <RotateCcw className="h-3.5 w-3.5" />
                重置状态
              </DropdownMenuItem>
              <DropdownMenuItem danger disabled={!plugin} onSelect={() => setUninstallOpen(true)}>
                <Trash2 className="h-3.5 w-3.5" />
                卸载插件
              </DropdownMenuItem>
            </DropdownMenuContent>
          </DropdownMenu>
        </div>
      </div>

      {/* 熔断 / 降级 / 待授权 / 依赖缺失诊断横幅 */}
      {plugin && (plugin.health === 'circuit_open' || plugin.health === 'degraded') && (
        <InlineNote
          tone={plugin.health === 'circuit_open' ? 'err' : 'warn'}
          icon={<AlertTriangle className="h-4 w-4 shrink-0 mt-0.5" />}
        >
          <div className="flex flex-wrap items-start justify-between gap-3 w-full">
            <div className="min-w-0 flex-1 space-y-1">
              <div className="flex items-center gap-2 flex-wrap">
                <span className="font-semibold">
                  {plugin.health === 'circuit_open'
                    ? '插件已熔断，宿主已暂停自动拉起以保护系统稳定性'
                    : '插件当前处于降级状态，部分功能可能受限'}
                </span>
                {typeof plugin.consecutive_crashes === 'number' && plugin.consecutive_crashes > 0 && (
                  <span className="px-1.5 py-0.5 rounded-md bg-[var(--tile-bg)] font-mono mp-text-ui tabular-nums">
                    连续崩溃 {plugin.consecutive_crashes} 次
                  </span>
                )}
              </div>
              {plugin.last_error && (
                <p className="text-xs font-mono opacity-90 break-all mp-privacy">{plugin.last_error}</p>
              )}
            </div>
            <div className="flex items-center gap-1.5 shrink-0">
              <Button
                size="xs"
                variant="primary"
                loading={reloadMut.isPending}
                onClick={() => reloadMut.mutate()}
              >
                <RotateCw className="h-3 w-3" />
                热重载恢复
              </Button>
              <Button
                size="xs"
                variant="secondary"
                onClick={() => openLogModal({ scope: `plugin:${pluginId}` })}
              >
                <ScrollText className="h-3 w-3" />
                查看插件日志
              </Button>
            </div>
          </div>
        </InlineNote>
      )}

      {pendingGrant && plugin && (
        <InlineNote tone="warn" icon={<ShieldAlert className="h-4 w-4 shrink-0 mt-0.5" />}>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span>
              当前插件有 {plugin.pending_permissions.length || plugin.permissions.length} 项权限待授权，未授权能力调用将被宿主拒绝（403）。
            </span>
            <Button size="xs" variant="primary" onClick={() => setGrantDialogOpen(true)}>
              立即授权
            </Button>
          </div>
        </InlineNote>
      )}

      {plugin && plugin.missing_binaries.length > 0 && (
        <InlineNote tone="err" icon={<Terminal className="h-4 w-4 shrink-0 mt-0.5" />}>
          宿主机缺少该插件声明的外部二进制依赖：
          <span className="font-mono font-semibold ml-1">{plugin.missing_binaries.join(', ')}</span>
          ，请在运行环境安装后重载插件。
        </InlineNote>
      )}

      {isBusinessDisabled && (
        <InlineNote tone="warn" icon={<AlertTriangle className="h-4 w-4 shrink-0 mt-0.5" />}>
          插件进程已运行，但启用开关尚未开启；请在下方配置中开启启用开关并保存，Hook 与后台功能才会生效。
        </InlineNote>
      )}

      {uiEsmBlocked && plugin && (
        <InlineNote tone="warn" icon={<ShieldAlert className="h-4 w-4 shrink-0 mt-0.5" />}>
          <div className="flex flex-wrap items-center justify-between gap-2 w-full">
            <span>
              {uiEsmDeclared
                ? '该插件的自定义前端界面权限（ui:esm）尚未授权或已被撤销，宿主已拦截前端模块加载并自动安全降级。'
                : '该插件未在 manifest 中声明高危权限 ui:esm，宿主已拦截自定义前端代码加载并自动安全降级。'}
            </span>
            {uiEsmDeclared && (
              <Button size="xs" variant="primary" onClick={() => setGrantDialogOpen(true)}>
                立即授权
              </Button>
            )}
          </div>
        </InlineNote>
      )}

      {/* 纯净插件内容画布 */}
      <div className="w-full min-w-0">
        {metaQ.isLoading ? (
          <Skeleton className="h-64 w-full rounded-xl" />
        ) : metaQ.isError ? (
          <QueryErrorState
            title="加载插件详情失败"
            error={metaQ.error}
            onRetry={() => {
              void metaQ.refetch()
              void pageSchemaQ.refetch()
            }}
            retrying={metaQ.isFetching}
          />
        ) : useCustomMount ? (
          <EsmPluginMount
            key={pluginId}
            pluginId={pluginId}
            esmUrl={rawEsmEntry}
            esmCss={rawEsmCss}
            iframeUrl={rawIframeEntry}
            trustLevel={plugin?.trust_level}
            mountProtocol={mountProtocol}
            uiEsmAuthorized={uiEsmAuthorized}
            assetsVersion={plugin?.assets_version || plugin?.version}
            fallback={
              schema ? (
                <DeclarativeRenderer
                  key={pluginId}
                  pluginId={pluginId}
                  schema={schema}
                  onRefresh={() => {
                    void pageSchemaQ.refetch()
                    void queryClient.invalidateQueries({ queryKey: ['plugin', 'detail', pluginId] })
                    void queryClient.invalidateQueries({ queryKey: ['plugin', 'installed'] })
                  }}
                />
              ) : undefined
            }
          />
        ) : schema ? (
          <DeclarativeRenderer
            key={pluginId}
            pluginId={pluginId}
            schema={schema}
            onRefresh={() => {
              void pageSchemaQ.refetch()
              void queryClient.invalidateQueries({ queryKey: ['plugin', 'detail', pluginId] })
              void queryClient.invalidateQueries({ queryKey: ['plugin', 'installed'] })
            }}
          />
        ) : (
          <div className="mp-card">
            {plugin && !isActive ? (
              <EmptyState
                title="插件已停用"
                description="启用插件后即可初始化并加载其专属管理面板与功能"
                action={
                  <Button
                    size="sm"
                    variant="primary"
                    loading={toggleMut.isPending}
                    onClick={() => toggleMut.mutate(false)}
                  >
                    <Play className="h-3.5 w-3.5" />
                    启用插件
                  </Button>
                }
              />
            ) : uiEsmBlocked ? (
              <EmptyState
                title="自定义前端界面已拦截"
                description={
                  uiEsmDeclared
                    ? '需要授予高危权限 ui:esm 后才能加载该插件的自定义前端面板'
                    : '该插件未声明高危权限 ui:esm 且未提供声明式降级界面'
                }
                action={
                  uiEsmDeclared ? (
                    <Button size="sm" variant="primary" onClick={() => setGrantDialogOpen(true)}>
                      <ShieldAlert className="h-3.5 w-3.5" />
                      立即授权 ui:esm
                    </Button>
                  ) : undefined
                }
              />
            ) : (
              <EmptyState
                title="暂无可用界面"
                description="请确认插件已完成初始化，或尝试刷新界面"
                action={
                  <Button
                    size="sm"
                    variant="secondary"
                    loading={metaQ.isFetching || pageSchemaQ.isFetching}
                    onClick={() => {
                      void metaQ.refetch()
                      void pageSchemaQ.refetch()
                    }}
                  >
                    <RefreshCw className="h-3.5 w-3.5" />
                    刷新界面
                  </Button>
                }
              />
            )}
          </div>
        )}
      </div>

      <PluginPermissionDialog
        open={grantDialogOpen}
        onOpenChange={setGrantDialogOpen}
        grantPlugin={plugin || null}
        onCompleted={() => void queryClient.invalidateQueries({ queryKey: ['plugin'] })}
      />

      <ConfirmDialog
        open={rollbackOpen}
        onOpenChange={open => {
          if (!open && !rollbackMut.isPending) setRollbackOpen(false)
        }}
        title="回滚至上一版本"
        description={
          plugin
            ? `确认将插件「${plugin.name}」回滚至上一版本${plugin.backup_versions[0] ? ` (v${plugin.backup_versions[0]})` : ''}？`
            : undefined
        }
        confirmText="确认回滚"
        tone="primary"
        loading={rollbackMut.isPending}
        onConfirm={() => rollbackMut.mutate()}
      />

      <DangerConfirmDialog
        open={resetOpen}
        onOpenChange={open => {
          if (!open && !resetMut.isPending) setResetOpen(false)
        }}
        title="重置插件状态？"
        description={
          plugin ? `确认重置「${plugin.name || plugin.id}」？此操作不可撤销。` : undefined
        }
        impacts={['停止当前运行中的插件子进程', '清空该插件的全部配置与 KV 存储数据', '使用默认初始状态重新启动插件']}
        confirmText="重置插件状态"
        loading={resetMut.isPending}
        onConfirm={() => resetMut.mutate()}
      />

      <PluginUninstallDialog
        plugin={plugin || null}
        open={uninstallOpen}
        onOpenChange={setUninstallOpen}
        onUninstalled={() => {
          void queryClient.invalidateQueries({ queryKey: ['plugin'] })
          navigate('/plugins')
        }}
      />
    </div>
  )
}
