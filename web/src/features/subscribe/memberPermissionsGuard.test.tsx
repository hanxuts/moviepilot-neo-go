import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { TooltipProvider, useToastStore } from '@/design-system'
import { api } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'
import { SubscribeFormDialog } from './SubscribeFormDialog'
import { MediaCard } from '@/features/discover/MediaCard'
import { SearchSiteDialog } from '@/features/search/SearchSiteDialog'

function renderWithProviders(ui: React.ReactElement) {
  const qc = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
  return render(
    <QueryClientProvider client={qc}>
      <TooltipProvider delayDuration={0}>
        <MemoryRouter>{ui}</MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  )
}

const ADMIN_ONLY_ENDPOINTS = new Set([
  'system/setting/StructuredFilterProfiles',
  'site/',
  'system/setting/RssSites',
  'download/clients',
  'system/setting/Directories',
  'system/setting/IndexerSites',
])

describe('普通成员订阅与搜索入口权限收敛（零 403 回归）', () => {
  beforeEach(() => {
    useToastStore.setState({ items: [] })
    useAuthStore.setState({
      token: 'member-token',
      hydrated: true,
      user: {
        id: 2,
        name: 'Nest',
        is_active: true,
        is_superuser: false,
      },
    })
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    useToastStore.setState({ items: [] })
    useAuthStore.setState({ token: null, user: null, hydrated: false })
  })

  it('普通成员打开 SubscribeFormDialog 时不请求任何管理员配置接口且隐藏站点/下载器/规则组区', async () => {
    const requestedUrls: string[] = []
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      requestedUrls.push(url)
      return []
    }) as any)

    renderWithProviders(
      <SubscribeFormDialog open onOpenChange={() => {}} defaultMediaType="tv" />,
    )

    await waitFor(() => {
      expect(screen.getByText('新建订阅')).toBeInTheDocument()
    })

    // 给异步查询一个微任务刷新窗口，确保无任何管理员接口被触发
    await new Promise(resolve => setTimeout(resolve, 20))
    const forbiddenHits = requestedUrls.filter(u => ADMIN_ONLY_ENDPOINTS.has(u))
    expect(forbiddenHits).toEqual([])
    expect(screen.queryByLabelText('选择订阅站点')).not.toBeInTheDocument()
    expect(screen.queryByLabelText('选择优先级过滤规则组')).not.toBeInTheDocument()
  })

  it('普通成员浏览 MediaCard 隐藏站内搜索按钮，SearchSiteDialog 亦不发起管理员查询', async () => {
    const requestedUrls: string[] = []
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      requestedUrls.push(url)
      return []
    }) as any)

    renderWithProviders(
      <>
        <MediaCard
          item={{
            title: '复仇者联盟5',
            year: '2026',
            type: '电影',
            tmdb_id: 1003596,
          }}
        />
        <SearchSiteDialog open onOpenChange={() => {}} onConfirm={() => {}} />
      </>,
    )

    await new Promise(resolve => setTimeout(resolve, 20))
    expect(screen.queryByRole('button', { name: /搜索 复仇者联盟5/ })).not.toBeInTheDocument()
    const forbiddenHits = requestedUrls.filter(u => ADMIN_ONLY_ENDPOINTS.has(u))
    expect(forbiddenHits).toEqual([])
  })
})
