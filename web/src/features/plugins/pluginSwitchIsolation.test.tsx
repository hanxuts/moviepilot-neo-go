import React from 'react'
import { MemoryRouter, Route, Routes, useNavigate } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { api } from '@/lib/api/client'
import * as pluginsApi from '@/api/plugins'
import type { InstalledPlugin } from '@/api/plugins'
import PluginDetailPage from '@/features/plugins/PluginDetailPage'
import { DeclarativeRenderer, type DeclarativeSchema } from '@/plugin-runtime/DeclarativeRenderer'
import { EsmPluginMount, type EsmModuleExports } from '@/plugin-runtime/EsmPluginMount'

function makePlugin(id: string, name: string): InstalledPlugin {
  return {
    id,
    name,
    version: '1.0.0',
    author: 'Tester',
    publisher: 'Tester',
    description: `${name} desc`,
    enabled: true,
    running: true,
    state_raw: 'running',
    health: 'healthy',
    trust_level: 'official',
    render_mode: 'declarative',
    grant_status: 'granted',
    permissions: [],
    granted_permissions: [],
    pending_permissions: [],
    missing_binaries: [],
    backup_versions: [],
    hooks: [],
    can_rollback: false,
    ui_esm_blocked: false,
  }
}

const schemaPluginA: DeclarativeSchema = {
  schema_version: '1.0',
  plugin_id: 'plugin-a',
  title: 'Plugin A',
  tabs: [
    {
      id: 'cfg',
      label: '配置',
      sections: [
        {
          id: 'main-form',
          title: '插件 A 配置',
          kind: 'form',
          data_action: 'config/get',
          submit_action: 'config/save',
          fields: [
            { key: 'secret_token', label: '敏感令牌', type: 'password', default: '' },
            { key: 'shared_note', label: '共享备注', type: 'text', default: '' },
          ],
        },
        {
          id: 'action-bar',
          kind: 'action_bar',
          actions: [
            {
              id: 'dry-run',
              label: '预演扫描',
              action: 'preview/run',
              method: 'POST',
              opens_dry_run_view: true,
            },
            {
              id: 'danger-act',
              label: '高危动作',
              action: 'danger/run',
              confirm_title: '确认高危操作',
              confirm_message: '是否继续？',
            },
          ],
        },
        {
          id: 'dry-run-table',
          title: '预演结果',
          kind: 'dry_run_table',
          columns: [{ key: 'item', label: '条目' }],
        },
        {
          id: 'dyn-table',
          title: '动态表格',
          kind: 'data_table',
          data_action: 'rows/list',
          columns: [{ key: 'name', label: '名称' }],
        },
      ],
    },
  ],
}

const schemaPluginB: DeclarativeSchema = {
  schema_version: '1.0',
  plugin_id: 'plugin-b',
  title: 'Plugin B',
  tabs: [
    {
      id: 'cfg',
      label: '配置',
      sections: [
        {
          id: 'main-form',
          title: '插件 B 配置',
          kind: 'form',
          data_action: 'config/get',
          submit_action: 'config/save',
          fields: [
            { key: 'shared_note', label: '共享备注', type: 'text', default: '' },
            { key: 'plugin_b_opt', label: '插件 B 开关', type: 'text', default: 'default-b' },
          ],
        },
        {
          id: 'dry-run-table',
          title: '预演结果',
          kind: 'dry_run_table',
          columns: [{ key: 'item', label: '条目' }],
        },
        {
          id: 'dyn-table',
          title: '动态表格',
          kind: 'data_table',
          columns: [{ key: 'name', label: '名称' }],
        },
      ],
    },
  ],
}

function SwitchToolbar() {
  const navigate = useNavigate()
  return (
    <div>
      <button type="button" onClick={() => navigate('/plugins/plugin-a')}>
        切到A
      </button>
      <button type="button" onClick={() => navigate('/plugins/plugin-b')}>
        切到B
      </button>
    </div>
  )
}

describe('HUNT2-01: 跨插件切换隔离、表单白名单载荷与 ErrorBoundary 自动复位', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  afterEach(() => {
    cleanup()
  })

  it('PluginDetailPage 从 plugin-a 切回缓存中的 plugin-b 后提交保存，绝不泄露 secret_token 或 plugin-a 残留值', async () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: 60_000 }, mutations: { retry: false } },
    })

    // 预热 plugin-b 缓存，模拟用户先前访问过 plugin-b 后再从 plugin-a 切回
    qc.setQueryData(['plugin', 'detail', 'plugin-b'], makePlugin('plugin-b', 'Plugin B'))
    qc.setQueryData(['plugin', 'page', 'plugin-b'], schemaPluginB)

    vi.spyOn(pluginsApi, 'getInstalledPlugin').mockImplementation(async (id: string) =>
      id === 'plugin-a' ? makePlugin('plugin-a', 'Plugin A') : makePlugin('plugin-b', 'Plugin B'),
    )

    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'plugin/page/plugin-a') return schemaPluginA
      if (path === 'plugin/page/plugin-b') return schemaPluginB
      if (path === 'plugin/plugin-a/action/config/get') {
        return {
          success: true,
          data: { secret_token: 'top-secret-from-a', shared_note: 'note-from-a' },
        }
      }
      if (path === 'plugin/plugin-a/action/rows/list') {
        return { success: true, data: [{ name: 'row-from-a' }] }
      }
      if (path === 'plugin/plugin-b/action/config/get') {
        // 故意不返回 shared_note 且夹带非 schema 声明字段 extra_unlisted_field，验证只保留白名单字段且不混入 plugin-a 值
        return {
          success: true,
          data: { plugin_b_opt: 'value-b', extra_unlisted_field: 'must-not-submit' },
        }
      }
      return { success: true, data: {} }
    })

    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true, message: '已保存' })

    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/plugins/plugin-a']}>
          <SwitchToolbar />
          <Routes>
            <Route path="/plugins/:id" element={<PluginDetailPage />} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 确认 plugin-a 敏感字段已加载且可被用户修改
    const secretInput = (await screen.findByLabelText('敏感令牌')) as HTMLInputElement
    expect(secretInput.value).toBe('top-secret-from-a')
    const noteInputA = screen.getByLabelText('共享备注') as HTMLInputElement
    fireEvent.change(noteInputA, { target: { value: 'edited-secret-note-a' } })
    expect(noteInputA.value).toBe('edited-secret-note-a')

    // 切换至已缓存的 plugin-b
    fireEvent.click(screen.getByRole('button', { name: '切到B' }))

    const optInputB = (await screen.findByLabelText('插件 B 开关')) as HTMLInputElement
    expect(optInputB.value).toBe('value-b')
    const noteInputB = screen.getByLabelText('共享备注') as HTMLInputElement
    expect(noteInputB.value).toBe('')
    expect(screen.queryByLabelText('敏感令牌')).toBeNull()

    // 在 plugin-b 点击保存配置
    const saveBtns = screen.getAllByRole('button', { name: '保存配置' })
    fireEvent.click(saveBtns[0])

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('plugin/plugin-b/action/config/save', {
        shared_note: '',
        plugin_b_opt: 'value-b',
      })
    })
    const submittedPayload = postSpy.mock.calls[0][1] as Record<string, unknown>
    expect(submittedPayload).not.toHaveProperty('secret_token')
    expect(submittedPayload).not.toHaveProperty('extra_unlisted_field')
    expect(submittedPayload.shared_note).not.toBe('note-from-a')
    expect(submittedPayload.shared_note).not.toBe('edited-secret-note-a')
  })

  it('DeclarativeRenderer 即使未传外部 key 切换 pluginId，也会按白名单重置表单并清理 dryRunRows/dynamicRows/pendingConfirm', async () => {
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'plugin/plugin-a/action/config/get') {
        return { success: true, data: { secret_token: 'tok-a', shared_note: 'from-a' } }
      }
      if (path === 'plugin/plugin-a/action/rows/list') {
        return { success: true, data: [{ name: 'row-a-1' }] }
      }
      if (path === 'plugin/plugin-b/action/config/get') {
        return { success: true, data: { plugin_b_opt: 'opt-b' } }
      }
      return { success: true, data: {} }
    })

    const postSpy = vi.spyOn(api, 'post').mockImplementation(async (path: string) => {
      if (path === 'plugin/plugin-a/action/preview/run') {
        return { success: true, data: { items: [{ item: 'dry-run-from-a' }] } }
      }
      return { success: true, message: 'ok' }
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const { rerender } = render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <DeclarativeRenderer pluginId="plugin-a" schema={schemaPluginA} />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('row-a-1')).toBeInTheDocument()

    // 触发 dry-run 写入 dryRunRows 与确认弹窗写入 pendingConfirm
    fireEvent.click(screen.getByRole('button', { name: '预演扫描' }))
    expect(await screen.findByText('dry-run-from-a')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: '高危动作' }))
    expect(await screen.findByText('确认高危操作')).toBeInTheDocument()

    // 不传外部 key 直接切换 pluginId 与 schema
    rerender(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <DeclarativeRenderer pluginId="plugin-b" schema={schemaPluginB} />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    const optInputB = (await screen.findByLabelText('插件 B 开关')) as HTMLInputElement
    expect(optInputB.value).toBe('opt-b')
    expect(screen.queryByText('dry-run-from-a')).toBeNull()
    expect(screen.queryByText('row-a-1')).toBeNull()
    expect(screen.queryByText('确认高危操作')).toBeNull()

    postSpy.mockClear()
    fireEvent.click(screen.getAllByRole('button', { name: '保存配置' })[0])

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('plugin/plugin-b/action/config/save', {
        shared_note: '',
        plugin_b_opt: 'opt-b',
      })
    })
  })

  it('PluginErrorBoundary 在插件崩溃后切换至另一 pluginId 时自动重置错误态并恢复渲染', async () => {
    const consoleErrSpy = vi.spyOn(console, 'error').mockImplementation(() => {})
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })

    const CrashPanel: React.FC = () => {
      throw new Error('boom-from-plugin-a')
    }
    const HealthyPanel: React.FC<{ pluginId: string }> = ({ pluginId }) => (
      <div data-testid="healthy-panel">healthy:{pluginId}</div>
    )

    const loader = vi.fn(async (url: string): Promise<EsmModuleExports> => {
      if (url.includes('/CrashPlugin/')) {
        return { default: CrashPanel }
      }
      return { default: HealthyPanel }
    })

    const { rerender } = render(
      <QueryClientProvider client={qc}>
        <EsmPluginMount
          pluginId="CrashPlugin"
          esmUrl="/api/v1/plugin/assets/CrashPlugin/ui/dist/index.mjs"
          trustLevel="official"
          uiEsmAuthorized
          moduleLoader={loader}
        />
      </QueryClientProvider>,
    )

    expect(await screen.findByText(/插件面板运行异常 \(CrashPlugin\)/)).toBeInTheDocument()
    expect(screen.getByText('boom-from-plugin-a')).toBeInTheDocument()

    // 不更换外部 key，仅更新 pluginId 与 esmUrl，验证错误边界自动恢复
    rerender(
      <QueryClientProvider client={qc}>
        <EsmPluginMount
          pluginId="HealthyPlugin"
          esmUrl="/api/v1/plugin/assets/HealthyPlugin/ui/dist/index.mjs"
          trustLevel="official"
          uiEsmAuthorized
          moduleLoader={loader}
        />
      </QueryClientProvider>,
    )

    expect(await screen.findByTestId('healthy-panel')).toHaveTextContent('healthy:HealthyPlugin')
    expect(screen.queryByText(/插件面板运行异常/)).toBeNull()
    consoleErrSpy.mockRestore()
  })
})
