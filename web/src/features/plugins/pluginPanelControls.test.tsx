import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { api } from '@/lib/api/client'
import PluginDetailPage from './PluginDetailPage'

afterEach(() => { cleanup(); vi.restoreAllMocks() })

function setup(authorized = true, trustLevel = 'community', mountProtocol = 'iframe') {
  const get = vi.spyOn(api, 'get').mockImplementation(async (path: string) => path === 'plugin/PanelTest' ? {
    id: 'PanelTest', name: '测试面板', version: '1.0.0', enabled: true, state: 'running',
    trust_level: trustLevel, mount_protocol: mountProtocol, grant_status: authorized ? 'granted' : 'pending',
    permissions: ['ui:esm'], granted_permissions: authorized ? ['ui:esm'] : [],
    pending_permissions: authorized ? [] : ['ui:esm'], missing_binaries: [],
    ui_esm_authorized: authorized, iframe_entry: 'ui/index.html',
  } : { schema_version: 1, title: '测试面板', kpis: [], tabs: [] })
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const view = render(<QueryClientProvider client={client}><MemoryRouter initialEntries={['/plugins/PanelTest']}><Routes>
    <Route path="/plugins/:id" element={<PluginDetailPage />} />
  </Routes></MemoryRouter></QueryClientProvider>)
  return { ...view, get }
}

describe('插件面板标题栏操作', () => {
  it('沙箱状态与刷新图标位于日志前，刷新会实际重建 iframe', async () => {
    const { container, get } = setup()
    await screen.findByRole('heading', { name: '测试面板' })
    const status = screen.getByLabelText('沙箱隔离运行中')
    const refresh = screen.getByRole('button', { name: '刷新插件界面' })
    expect(status.nextElementSibling).toBe(refresh)
    expect(refresh.nextElementSibling).toBe(screen.getByRole('button', { name: '日志' }))
    expect(status.textContent).toBe('')
    expect(refresh.textContent).toBe('')
    expect(screen.queryByText('沙箱隔离运行中')).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '重新挂载' })).not.toBeInTheDocument()
    const original = container.querySelector('iframe')
    expect(original).toHaveAttribute('sandbox', 'allow-scripts allow-forms')
    fireEvent.click(refresh)
    await waitFor(() => expect(container.querySelector('iframe')).not.toBe(original))
    expect(get.mock.calls.filter(([path]) => path === 'plugin/PanelTest').length).toBeGreaterThan(1)
    expect(container.querySelector('iframe')).toHaveAttribute('sandbox', 'allow-scripts allow-forms')
  })

  it('没有授权时不展示自定义界面操作，也不加载 iframe', async () => {
    const { container } = setup(false)
    await screen.findByRole('heading', { name: '测试面板' })
    expect(screen.queryByLabelText('沙箱隔离运行中')).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '刷新插件界面' })).not.toBeInTheDocument()
    expect(container.querySelector('iframe')).toBeNull()
  })

  it('显式选择 iframe 的 verified 插件同样显示沙箱状态', async () => {
    setup(true, 'verified')
    await screen.findByRole('heading', { name: '测试面板' })
    expect(screen.getByLabelText('沙箱隔离运行中')).toBeInTheDocument()
  })
})
