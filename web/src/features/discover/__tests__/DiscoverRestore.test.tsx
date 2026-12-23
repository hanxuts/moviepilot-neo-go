import { describe, expect, it, vi, beforeEach, afterEach } from 'vitest'

// 兜底补全 jsdom / Node localStorage 与 sessionStorage，确保 Zustand persist 与会话快照可用
vi.hoisted(() => {
  const createMemoryStorage = () => {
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
      get length() {
        return map.size
      },
      key: (idx: number) => Array.from(map.keys())[idx] ?? null,
    }
  }
  if (typeof globalThis.localStorage?.getItem !== 'function') {
    Object.defineProperty(globalThis, 'localStorage', {
      configurable: true,
      value: createMemoryStorage(),
    })
  }
  if (typeof globalThis.sessionStorage?.getItem !== 'function') {
    Object.defineProperty(globalThis, 'sessionStorage', {
      configurable: true,
      value: createMemoryStorage(),
    })
  }
})

import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { Link, MemoryRouter, Route, Routes, useLocation, useNavigate } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { HEADER_TAB_SLOT_ID } from '@/design-system'
import { api } from '@/lib/api/client'
import DiscoverPage from '../DiscoverPage'
import {
  clearDiscoverSession,
  loadLatestDiscoverSession,
  saveDiscoverSession,
} from '../discoverSession'

vi.mock('@/lib/api/client', () => ({
  ApiError: class ApiError extends Error {
    status: number
    payload: unknown
    constructor(message: string, status: number, payload?: unknown) {
      super(message)
      this.status = status
      this.payload = payload
    }
  },
  api: {
    get: vi.fn(),
    post: vi.fn(async () => ({ success: true })),
    postForm: vi.fn(async () => ({})),
    delete: vi.fn(async () => ({ success: true })),
  },
}))

const mockedGet = vi.mocked(api.get)

function createTestQueryClient() {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
}

function buildMockPageItems(prefix: string, page: number, count = 12) {
  return Array.from({ length: count }, (_, idx) => {
    const seq = (page - 1) * count + idx + 1
    return {
      source: prefix.startsWith('douban') ? 'douban' : 'tmdb',
      type: prefix.includes('tv') ? '电视剧' : '电影',
      title: `${prefix} P${page}-#${seq}`,
      year: '2025',
      tmdb_id: prefix.startsWith('tmdb') ? 10000 + page * 100 + idx : undefined,
      douban_id: prefix.startsWith('douban') ? `db_${page}_${idx}` : undefined,
      vote_average: 8.2,
    }
  })
}

function setWindowScrollY(y: number) {
  Object.defineProperty(window, 'scrollY', {
    configurable: true,
    writable: true,
    value: y,
  })
}

function setDocumentScrollHeight(height: number, viewportHeight = 800) {
  Object.defineProperty(document.documentElement, 'scrollHeight', {
    configurable: true,
    value: height,
  })
  Object.defineProperty(window, 'innerHeight', {
    configurable: true,
    writable: true,
    value: viewportHeight,
  })
}

function LocationProbe() {
  const location = useLocation()
  return (
    <div data-testid="location-probe">
      {location.pathname}
      {location.search}
    </div>
  )
}

function TestNavShell() {
  const navigate = useNavigate()
  return (
    <div>
      <nav aria-label="测试导航">
        <Link to="/discover">侧栏探索</Link>
        <Link to="/resource?keyword=demo">去搜索结果</Link>
        <button type="button" onClick={() => navigate(-1)}>
          浏览器后退
        </button>
      </nav>
      <LocationProbe />
      <Routes>
        <Route path="/discover" element={<DiscoverPage />} />
        <Route
          path="/resource"
          element={
            <div>
              <h2>搜索结果占位页</h2>
              <button type="button" onClick={() => navigate('/discover')}>
                去探索影视
              </button>
            </div>
          }
        />
      </Routes>
    </div>
  )
}

describe('DiscoverPage 跳转搜索后返回保留探索进度与滚动位置 (Issue #256)', () => {
  let headerSlot: HTMLDivElement | null = null
  let scrollToSpy: ReturnType<typeof vi.fn>

  beforeEach(() => {
    window.localStorage.clear()
    window.sessionStorage.clear()
    clearDiscoverSession()
    mockedGet.mockReset()

    headerSlot = document.createElement('div')
    headerSlot.id = HEADER_TAB_SLOT_ID
    document.body.appendChild(headerSlot)

    setWindowScrollY(0)
    setDocumentScrollHeight(0, 800)

    scrollToSpy = vi.fn((arg1: unknown, arg2?: unknown) => {
      if (typeof arg1 === 'object' && arg1 !== null && 'top' in arg1) {
        setWindowScrollY(Number((arg1 as { top?: number }).top ?? 0))
      } else if (typeof arg2 === 'number') {
        setWindowScrollY(arg2)
      }
    })
    Object.defineProperty(window, 'scrollTo', {
      configurable: true,
      writable: true,
      value: scrollToSpy,
    })
  })

  afterEach(() => {
    cleanup()
    headerSlot?.remove()
    headerSlot = null
    vi.restoreAllMocks()
    window.sessionStorage.clear()
    clearDiscoverSession()
  })

  it('路径 A：修改豆瓣筛选、展开筛选栏、加载第 2 页并滚动到 960 后跳 /resource，再点无参 /discover 完整恢复', async () => {
    const qc = createTestQueryClient()
    const requestLog: Array<{ path: string; page?: number; tags?: string }> = []

    mockedGet.mockImplementation(async (path: string, params?: Record<string, unknown>) => {
      if (path === 'subscribe/') return []
      const page = Number(params?.page ?? 1)
      requestLog.push({ path, page, tags: typeof params?.tags === 'string' ? params.tags : undefined })
      if (path === 'discover/douban_tvs') {
        return buildMockPageItems('douban-tv', page, 12)
      }
      if (path === 'discover/douban_movies') {
        return buildMockPageItems('douban-movie', page, 12)
      }
      return buildMockPageItems('tmdb-movie', page, 12)
    })

    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/discover']}>
          <TestNavShell />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 1. 切换数据源到豆瓣 -> 剧集 -> 展开筛选 -> 选科幻与 2025
    fireEvent.click(screen.getByRole('tab', { name: '豆瓣' }))
    fireEvent.click(await screen.findByRole('button', { name: '剧集' }))

    const filterToggle = screen.getByRole('button', { name: /^筛选/ })
    expect(filterToggle).toHaveAttribute('aria-expanded', 'false')
    fireEvent.click(filterToggle)
    expect(filterToggle).toHaveAttribute('aria-expanded', 'true')

    fireEvent.click(screen.getByRole('button', { name: '科幻' }))
    fireEvent.click(screen.getByRole('button', { name: '2025' }))

    expect(await screen.findByText('douban-tv P1-#1')).toBeInTheDocument()

    // 2. 点击加载第 2 页
    fireEvent.click(await screen.findByRole('button', { name: /加载更多（第 2 页）/ }))
    expect(await screen.findByText('douban-tv P2-#13')).toBeInTheDocument()

    // 3. 模拟滚动至 960px，随后路由跳转 /resource（卸载 DiscoverPage，即使路由切换将 window.scrollY 归零也不丢值）
    setWindowScrollY(960)
    fireEvent.scroll(window)
    setWindowScrollY(0)

    fireEvent.click(screen.getByRole('link', { name: '去搜索结果' }))
    expect(await screen.findByText('搜索结果占位页')).toBeInTheDocument()

    const savedBeforeReturn = loadLatestDiscoverSession()
    expect(savedBeforeReturn).toMatchObject({
      filtersExpanded: true,
      loadedPages: 2,
      scrollY: 960,
    })
    expect(savedBeforeReturn?.search).toContain('source=douban')
    expect(savedBeforeReturn?.search).toContain('db_type=tvs')

    // 4. 通过搜索页空态按钮「去探索影视」（navigate('/discover') 裸路径 A）返回
    scrollToSpy.mockClear()
    const callsBeforeReturn = requestLog.filter(r => r.path === 'discover/douban_tvs').length

    fireEvent.click(screen.getByRole('button', { name: '去探索影视' }))

    // 验证 URL searchParams 同步还原、筛选栏保持展开、第 2 页数据命中缓存保留且滚动位置精准恢复
    await waitFor(() => {
      const locText = screen.getByTestId('location-probe').textContent || ''
      expect(locText).toContain('/discover?')
      expect(locText).toContain('source=douban')
      expect(locText).toContain('db_type=tvs')
    })

    expect(screen.getByRole('button', { name: /^筛选/ })).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByText('douban-tv P1-#1')).toBeInTheDocument()
    expect(screen.getByText('douban-tv P2-#13')).toBeInTheDocument()

    // 验证缓存命中不重拉整批数据
    expect(requestLog.filter(r => r.path === 'discover/douban_tvs').length).toBe(callsBeforeReturn)

    await waitFor(() => {
      expect(scrollToSpy).toHaveBeenCalledWith({ top: 960, behavior: 'auto' })
    })
  })

  it('路径 B（缓存命中）：浏览器后退回带 query 参数的 /discover?... 时直接命中缓存、不重复请求第 1 页并恢复展开态与滚动位置', async () => {
    const qc = createTestQueryClient()
    let tmdbTvPage1Calls = 0
    let tmdbTvPage2Calls = 0

    mockedGet.mockImplementation(async (path: string, params?: Record<string, unknown>) => {
      if (path === 'subscribe/') return []
      const page = Number(params?.page ?? 1)
      if (path === 'discover/tmdb_tvs') {
        if (page === 1) tmdbTvPage1Calls += 1
        if (page === 2) tmdbTvPage2Calls += 1
        return buildMockPageItems('tmdb-tv', page, 12)
      }
      return buildMockPageItems('tmdb-movie', page, 12)
    })

    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/discover?type=tv&genre=16']}>
          <TestNavShell />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('tmdb-tv P1-#1')).toBeInTheDocument()
    expect(tmdbTvPage1Calls).toBe(1)

    // 展开筛选栏 + 加载第 2 页 + 滚动至 840
    fireEvent.click(screen.getByRole('button', { name: /^筛选/ }))
    fireEvent.click(await screen.findByRole('button', { name: /加载更多（第 2 页）/ }))
    expect(await screen.findByText('tmdb-tv P2-#13')).toBeInTheDocument()
    expect(tmdbTvPage2Calls).toBe(1)

    setWindowScrollY(840)
    fireEvent.scroll(window)

    // 跳转到 /resource
    fireEvent.click(screen.getByRole('link', { name: '去搜索结果' }))
    expect(await screen.findByText('搜索结果占位页')).toBeInTheDocument()

    // 模拟浏览器后退返回 /discover?type=tv&genre=16
    scrollToSpy.mockClear()
    setWindowScrollY(0)
    fireEvent.click(screen.getByRole('button', { name: '浏览器后退' }))

    await waitFor(() => {
      expect(screen.getByTestId('location-probe').textContent).toBe('/discover?type=tv&genre=16')
    })

    expect(screen.getByRole('button', { name: /^筛选/ })).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByText('tmdb-tv P1-#1')).toBeInTheDocument()
    expect(screen.getByText('tmdb-tv P2-#13')).toBeInTheDocument()

    // refetchOnMount: false，不应重拉第 1 页或第 2 页
    expect(tmdbTvPage1Calls).toBe(1)
    expect(tmdbTvPage2Calls).toBe(1)

    await waitFor(() => {
      expect(scrollToSpy).toHaveBeenCalledWith({ top: 840, behavior: 'auto' })
    })
  })

  it('路径 B（缓存过期 / 新 QueryClient）：保留 sessionStorage 快照时自动串行补拉多页并恢复展开态与滚动位置', async () => {
    // 预置会话快照（模拟超过 gcTime 或页面刷新后重新打开，QueryClient 内存为空）
    saveDiscoverSession({
      search: 'source=douban&db_type=tvs&db_genre=%E7%A7%91%E5%B9%BB',
      filterKey: 'douban|tvs:U:科幻:::true',
      filtersExpanded: true,
      loadedPages: 3,
      scrollY: 1280,
    })

    const requestedPages: number[] = []
    mockedGet.mockImplementation(async (path: string, params?: Record<string, unknown>) => {
      if (path === 'subscribe/') return []
      if (path === 'discover/douban_tvs') {
        const page = Number(params?.page ?? 1)
        requestedPages.push(page)
        return buildMockPageItems('douban-tv-cold', page, 12)
      }
      return []
    })

    const freshQc = createTestQueryClient()
    render(
      <QueryClientProvider client={freshQc}>
        <MemoryRouter initialEntries={['/discover?source=douban&db_type=tvs&db_genre=%E7%A7%91%E5%B9%BB']}>
          <DiscoverPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 筛选栏首帧即展开
    expect(screen.getByRole('button', { name: /^筛选/ })).toHaveAttribute('aria-expanded', 'true')

    // 自动串行补拉第 1、2、3 页
    expect(await screen.findByText('douban-tv-cold P3-#25')).toBeInTheDocument()
    expect(requestedPages).toEqual([1, 2, 3])

    // 补页完成后精准恢复滚动位置
    await waitFor(() => {
      expect(scrollToSpy).toHaveBeenCalledWith({ top: 1280, behavior: 'auto' })
    })
  })

  it('重置筛选与主动切源：点击重置后离开再回裸 /discover 不会复活已被重置的旧筛选与旧 scrollY', async () => {
    const qc = createTestQueryClient()
    mockedGet.mockImplementation(async (path: string, params?: Record<string, unknown>) => {
      if (path === 'subscribe/') return []
      const page = Number(params?.page ?? 1)
      return buildMockPageItems(path.replace('discover/', ''), page, 12)
    })

    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/discover']}>
          <TestNavShell />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 展开筛选并选 TMDB 科幻 + 加载第 2 页 + 滚动到 960
    fireEvent.click(screen.getByRole('button', { name: /^筛选/ }))
    fireEvent.click(screen.getByRole('button', { name: '科幻' }))
    expect(await screen.findByText('tmdb_movies P1-#1')).toBeInTheDocument()
    fireEvent.click(await screen.findByRole('button', { name: /加载更多（第 2 页）/ }))
    expect(await screen.findByText('tmdb_movies P2-#13')).toBeInTheDocument()

    setWindowScrollY(960)
    fireEvent.scroll(window)

    // 点击「重置」按钮清除筛选，然后收起筛选栏并跳去搜索页
    fireEvent.click(screen.getByRole('button', { name: /重置/ }))
    await waitFor(() => {
      expect(screen.getByTestId('location-probe').textContent).toBe('/discover')
    })
    fireEvent.click(screen.getByRole('button', { name: /^筛选/ }))

    fireEvent.click(screen.getByRole('link', { name: '去搜索结果' }))
    expect(await screen.findByText('搜索结果占位页')).toBeInTheDocument()

    const snapAfterReset = loadLatestDiscoverSession()
    expect(snapAfterReset?.search).toBe('')
    expect(snapAfterReset?.scrollY).toBe(0)

    // 再回裸 /discover，不会复活 genre=878，也不会自动滚到旧的 960
    scrollToSpy.mockClear()
    fireEvent.click(screen.getByRole('link', { name: '侧栏探索' }))
    expect(await screen.findByText('tmdb_movies P1-#1')).toBeInTheDocument()
    expect(screen.getByTestId('location-probe').textContent).toBe('/discover')
    expect(scrollToSpy).not.toHaveBeenCalled()
  })

  it('用户手动滚动打断：自动滚动恢复等待期间触发 wheel 事件后立即中止，不再抢夺滚动条', async () => {
    saveDiscoverSession({
      search: 'type=tv',
      filterKey: 'tmdb|tv:popularity.desc:::::0:0:false:true',
      filtersExpanded: false,
      loadedPages: 1,
      scrollY: 960,
    })

    // 模拟真实高度场景：首帧内容高度不足以容纳 960px，使恢复进入 rAF 等待窗口
    setDocumentScrollHeight(900, 800)

    let resolveData!: (items: ReturnType<typeof buildMockPageItems>) => void
    const pendingPromise = new Promise<ReturnType<typeof buildMockPageItems>>(resolve => {
      resolveData = resolve
    })

    mockedGet.mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return []
      return pendingPromise
    })

    const qc = createTestQueryClient()
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/discover?type=tv']}>
          <DiscoverPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 在列表数据尚未就绪的等待窗口内，用户主动滚轮操作
    fireEvent.wheel(window, { deltaY: 120 })

    // 随后列表数据加载完成并撑开页面高度
    setDocumentScrollHeight(3000, 800)
    await act(async () => {
      resolveData(buildMockPageItems('tmdb-tv-wheel', 1, 12))
    })
    expect(await screen.findByText('tmdb-tv-wheel P1-#1')).toBeInTheDocument()

    // 等两帧 rAF，验证绝不调用 window.scrollTo 抢夺用户滚动条
    await act(async () => {
      await new Promise(r => window.requestAnimationFrame(() => window.requestAnimationFrame(r)))
    })
    expect(scrollToSpy).not.toHaveBeenCalled()
  })

  it('在 /discover 页内点击侧栏「探索」链接时保留当前筛选、展开态与已加载进度', async () => {
    const qc = createTestQueryClient()
    mockedGet.mockImplementation(async (path: string, params?: Record<string, unknown>) => {
      if (path === 'subscribe/') return []
      const page = Number(params?.page ?? 1)
      return buildMockPageItems(path.replace('discover/', ''), page, 12)
    })

    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/discover?source=douban&db_type=tvs']}>
          <TestNavShell />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('douban_tvs P1-#1')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: /^筛选/ }))
    expect(screen.getByRole('button', { name: /^筛选/ })).toHaveAttribute('aria-expanded', 'true')

    // 页内直接点击指向裸 `/discover` 的侧栏「探索」链接
    fireEvent.click(screen.getByRole('link', { name: '侧栏探索' }))

    // 当前筛选条件、展开态与数据保持不被清空
    await waitFor(() => {
      const loc = screen.getByTestId('location-probe').textContent || ''
      expect(loc).toContain('source=douban')
      expect(loc).toContain('db_type=tvs')
    })
    expect(screen.getByRole('button', { name: /^筛选/ })).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByText('douban_tvs P1-#1')).toBeInTheDocument()
  })
})
