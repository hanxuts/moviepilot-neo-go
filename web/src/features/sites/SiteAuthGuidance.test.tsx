import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

vi.hoisted(() => {
  const createMemStorage = () => {
    const map = new Map<string, string>()
    return {
      getItem: (k: string) => map.get(k) ?? null,
      setItem: (k: string, v: string) => {
        map.set(k, String(v))
      },
      removeItem: (k: string) => {
        map.delete(k)
      },
      clear: () => map.clear(),
    }
  }
  Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: createMemStorage() })
  Object.defineProperty(globalThis, 'sessionStorage', { configurable: true, value: createMemStorage() })
})

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { api } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'
import SitesPage from './SitesPage'
import SearchPage from '@/features/search/SearchPage'
import SubscribePage from '@/features/subscribe/SubscribePage'
import DashboardPage from '@/features/dashboard/DashboardPage'
import { SiteResourceDialog } from './SiteResourceDialog'
import { SiteAuthRequiredNotice } from './SiteAuthRequiredNotice'
import type { SiteItem } from '@/lib/api/types'

vi.mock('@/lib/api/client', () => ({
  ApiError: class ApiError extends Error {},
  api: {
    get: vi.fn(),
    post: vi.fn(),
    put: vi.fn(),
    delete: vi.fn(),
  },
}))

vi.mock('@/lib/api/sse', () => ({
  createFetchSSE: vi.fn(() => ({ close: vi.fn() })),
}))

function createQC() {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
}

const DEMO_SITE: SiteItem = {
  id: 1,
  name: 'TestSite',
  domain: 'testsite.example.com',
  url: 'https://testsite.example.com',
  pri: 1,
  is_active: true,
}

const SITE_AUTH_PAYLOAD = {
  authenticated: false,
  auth_level: 1,
  sites: {
    testsite: {
      name: 'TestSite',
      params: {
        uid: { name: '用户 ID', type: 'text' },
        passkey: { name: '站点密钥', type: 'password' },
      },
    },
  },
  available_sites: [{ key: 'testsite', name: 'TestSite', label: 'TestSite' }],
}

function mockBackendWithSiteAuth(authenticated: boolean) {
  vi.mocked(api.get).mockImplementation(async (path: string) => {
    if (path === 'system/global/user') {
      return {
        success: true,
        data: {
          site_authenticated: authenticated,
          site_auth_level: authenticated ? 2 : 1,
          site_auth_primary_site: authenticated ? 'testsite' : '',
          site_auth_managed: true,
        },
      }
    }
    if (path === 'site/auth') {
      return {
        ...SITE_AUTH_PAYLOAD,
        authenticated,
        auth_level: authenticated ? 2 : 1,
        primary_site: authenticated ? 'testsite' : '',
      }
    }
    if (path === 'site/') return [DEMO_SITE]
    if (path === 'site/statistic') return []
    if (path === 'site/userdata/latest') return []
    if (path.startsWith('site/icon/')) return { icon: '' }
    if (path === 'system/env') return { data: {} }
    if (path.startsWith('system/setting/')) return { data: { value: {} } }
    if (path === 'search/last') return []
    if (path === 'subscribe/') return []
    if (path === 'subscribe/calendar') return []
    if (path === 'subscribe/search-statuses') return { data: { statuses: {} } }
    if (path.startsWith('dashboard/')) return {}
    if (path.startsWith('recommend/')) return []
    if (path.startsWith('download/')) return []
    if (path.startsWith('history/')) return { list: [] }
    return []
  })
}

beforeEach(() => {
  localStorage.clear()
  sessionStorage.clear()
  useAuthStore.setState({
    token: 'demo-token',
    user: { id: 1, name: 'admin', is_superuser: true },
    remember: true,
    hydrated: true,
  })
})

afterEach(() => {
  cleanup()
  vi.clearAllMocks()
})

describe('全站未完成站点认证引导提示与直达配置回归', () => {
  it('站点管理页：未认证态展示明确引导横幅，点击一键直达站点配置 Tab 并渲染共享站点认证表单', async () => {
    mockBackendWithSiteAuth(false)
    const qc = createQC()

    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/sites']}>
          <SitesPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    const notice = await screen.findByTestId('site-auth-required-notice')
    expect(notice).toHaveTextContent('尚未完成站点认证')
    expect(notice).toHaveTextContent(/私有站点测活、资源浏览、CookieCloud 自动同步/)

    fireEvent.click(screen.getByRole('button', { name: /立即配置站点认证/ }))

    // 自动切换至站点配置 Tab 并展示共享 SiteAuthForm 的站点认证卡片
    expect(await screen.findByLabelText('认证站点')).toBeInTheDocument()
    expect(await screen.findByLabelText('站点密钥')).toHaveAttribute('type', 'password')
  })

  it('资源搜索页：未认证态展示明确提示与直达跳转，点击跳转到站点配置页认证区块', async () => {
    mockBackendWithSiteAuth(false)
    const qc = createQC()

    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/resource']}>
          <Routes>
            <Route path="/resource" element={<SearchPage />} />
            <Route path="/sites" element={<div data-testid="sites-auth-dest">已抵达站点认证配置</div>} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    )

    const notice = await screen.findByTestId('site-auth-required-notice')
    expect(notice).toHaveTextContent('尚未完成站点认证')
    expect(notice).toHaveTextContent(/私有站点资源暂无法检索/)

    const jumpBtns = screen.getAllByRole('button', { name: /前往站点认证/ })
    fireEvent.click(jumpBtns[0])
    expect(await screen.findByTestId('sites-auth-dest')).toBeInTheDocument()
  })

  it('订阅管理页与仪表板：未认证态展示清晰提示，已认证态零提示不误显', async () => {
    // 1. 未认证态：SubscribePage 与 DashboardPage 均展示明确引导
    mockBackendWithSiteAuth(false)
    const qcUnauth = createQC()
    const subView = render(
      <QueryClientProvider client={qcUnauth}>
        <MemoryRouter initialEntries={['/subscribe/tv']}>
          <Routes>
            <Route path="/subscribe/tv" element={<SubscribePage defaultMediaType="tv" />} />
            <Route path="/sites" element={<div>站点配置</div>} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    )
    expect(await screen.findByTestId('site-auth-required-notice')).toHaveTextContent(/自动订阅刷新与手动检索暂不可用/)
    subView.unmount()

    const dashView = render(
      <QueryClientProvider client={createQC()}>
        <MemoryRouter initialEntries={['/']}>
          <Routes>
            <Route path="/" element={<DashboardPage />} />
            <Route path="/sites" element={<div>站点配置</div>} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    )
    expect(await screen.findByTestId('site-auth-required-notice')).toHaveTextContent(/站点管理、资源搜索与自动订阅/)
    dashView.unmount()

    // 2. 已认证态：所有受限页面均不展示未认证引导提示
    mockBackendWithSiteAuth(true)
    const authedSites = render(
      <QueryClientProvider client={createQC()}>
        <MemoryRouter initialEntries={['/sites']}>
          <SitesPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    await waitFor(() => {
      expect(api.get).toHaveBeenCalledWith('system/global/user')
    })
    expect(screen.queryByTestId('site-auth-required-notice')).not.toBeInTheDocument()
    authedSites.unmount()

    const authedSearch = render(
      <QueryClientProvider client={createQC()}>
        <MemoryRouter initialEntries={['/resource']}>
          <SearchPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    await waitFor(() => {
      expect(screen.queryByTestId('site-auth-required-notice')).not.toBeInTheDocument()
    })
    authedSearch.unmount()
  })

  it('单站资源浏览弹窗遇到站点认证拦截错误时展示明确引导并可直达站点认证配置', async () => {
    vi.mocked(api.get).mockRejectedValueOnce(new Error('尚未完成站点认证，暂无法浏览私有站点资源，请先完成站点认证'))

    render(
      <QueryClientProvider client={createQC()}>
        <MemoryRouter initialEntries={['/sites']}>
          <Routes>
            <Route
              path="/sites"
              element={
                <SiteResourceDialog
                  site={DEMO_SITE}
                  downloadedEnclosures={new Set()}
                  onOpenChange={vi.fn()}
                  onEditSite={vi.fn()}
                  onDownloadItems={vi.fn()}
                />
              }
            />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('尚未完成站点认证')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /前往站点认证/ })).toBeInTheDocument()
  })

  it('普通非管理员用户未认证态仅提示联系管理员，不显示无权跳转按钮', async () => {
    mockBackendWithSiteAuth(false)
    useAuthStore.setState({
      token: 'member-token',
      user: { id: 2, name: 'member', is_superuser: false },
      remember: true,
      hydrated: true,
    })

    render(
      <QueryClientProvider client={createQC()}>
        <MemoryRouter initialEntries={['/resource']}>
          <SiteAuthRequiredNotice />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    const notice = await screen.findByTestId('site-auth-required-notice')
    expect(notice).toHaveTextContent('请联系管理员')
    expect(screen.queryByRole('button', { name: /前往站点认证/ })).not.toBeInTheDocument()
  })
})
