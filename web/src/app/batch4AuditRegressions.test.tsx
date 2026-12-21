import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { api, ApiError } from '@/lib/api/client'
import { shouldRetryQuery } from '@/app/queryClient'
import {
  ACTIVE_DOWNLOADS_QUERY_KEY,
  LOGGING_SCOPES_QUERY_KEY,
  SUBSCRIBE_CALENDAR_QUERY_KEY,
  SUBSCRIBE_LIST_QUERY_KEY,
  invalidateDownloadQueries,
  invalidateSiteQueries,
  invalidateSubscribeQueries,
} from '@/lib/api/queryInvalidation'
import { useAuthStore } from '@/stores/authStore'
import { useUIStore } from '@/stores/uiStore'
import { AppShell } from '@/app/AppShell'
import { LogConsolePanel } from '@/features/logs/LogConsolePanel'
import DownloadsPage from '@/features/downloads/DownloadsPage'
import { SiteSettingsTab } from '@/features/sites/SiteSettingsTab'
import CloudWorkbenchPage from '@/features/cloud/CloudWorkbenchPage'
import FilesPage from '@/features/files/FilesPage'
import RecommendPage, { INITIAL_EAGER_RECOMMEND_SHELVES } from '@/features/discover/RecommendPage'
import { MediaCard, clearMediaExistsCache } from '@/features/discover/MediaCard'
import { FilterPkSimulator, buildPkCandidateReasons } from '@/features/settings/FilterPkSimulator'
import { SCRAPING_SECTIONS } from '@/features/settings/settingsTypes'
import { AdvancedSettingsModal } from '@/features/settings/SettingModals'
import SettingsPage from '@/features/settings/SettingsPage'

function createTestClient() {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false, gcTime: 0 },
      mutations: { retry: false },
    },
  })
}

function mockMatchMedia(desktopMatches: boolean) {
  Object.defineProperty(window, 'matchMedia', {
    configurable: true,
    writable: true,
    value: vi.fn().mockImplementation((query: string) => ({
      matches: query.includes('min-width: 768px') ? desktopMatches : false,
      media: query,
      onchange: null,
      addListener: vi.fn(),
      removeListener: vi.fn(),
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
      dispatchEvent: vi.fn(),
    })),
  })
}

describe('v1.0.9 Batch 4 全链路回归验证（C-01 ~ C-07 + A-10）', () => {
  const originalMatchMedia = window.matchMedia
  const originalIO = globalThis.IntersectionObserver

  beforeEach(() => {
    vi.restoreAllMocks()
    if (typeof window.localStorage?.clear === 'function') {
      window.localStorage.clear()
    }
    clearMediaExistsCache()
    useAuthStore.setState({
      token: 'test-admin-token',
      user: { id: 1, name: 'admin', is_superuser: true, is_active: true },
    })
    useUIStore.setState({ privacyMode: false, sidebarCollapsed: false })
  })

  afterEach(() => {
    cleanup()
    clearMediaExistsCache()
    Object.defineProperty(window, 'matchMedia', {
      configurable: true,
      writable: true,
      value: originalMatchMedia,
    })
    Object.defineProperty(globalThis, 'IntersectionObserver', {
      configurable: true,
      writable: true,
      value: originalIO,
    })
  })

  describe('C-06: queryClient 对确定性 4xx 零盲目重试', () => {
    it('确定性 4xx 不重试，408/429/5xx 与网络异常最多重试 1 次', () => {
      for (const status of [400, 401, 403, 404, 405, 422]) {
        expect(shouldRetryQuery(0, new ApiError(`err ${status}`, status))).toBe(false)
      }
      for (const status of [408, 429, 500, 502, 503]) {
        expect(shouldRetryQuery(0, new ApiError(`err ${status}`, status))).toBe(true)
        expect(shouldRetryQuery(1, new ApiError(`err ${status}`, status))).toBe(false)
      }
      expect(shouldRetryQuery(0, new TypeError('Failed to fetch'))).toBe(true)
      expect(shouldRetryQuery(1, new TypeError('Failed to fetch'))).toBe(false)
    })

    it('QueryClient 使用 shouldRetryQuery 时遇到 404 严格只发 1 次请求', async () => {
      const qc = new QueryClient({
        defaultOptions: {
          queries: {
            retry: shouldRetryQuery,
            retryDelay: 0,
          },
        },
      })
      const fn = vi.fn().mockRejectedValue(new ApiError('Not Found', 404))
      await expect(qc.fetchQuery({ queryKey: ['c06-404'], queryFn: fn })).rejects.toThrow('Not Found')
      expect(fn).toHaveBeenCalledTimes(1)
    })
  })

  describe('C-01: 跨页 React Query queryKey 统一与集中失效 helper', () => {
    it('订阅 / 站点 / 下载变更立即失效所有跨页消费方缓存', async () => {
      const qc = createTestClient()
      const seedKeys = [
        SUBSCRIBE_LIST_QUERY_KEY,
        ['subscribe', 'list', 'for-cards'],
        ['subscribe', 'list', 'navbar'],
        SUBSCRIBE_CALENDAR_QUERY_KEY,
        ['subscribes'],
        ['dashboard', 'statistic'],
        ['sites'],
        ['sites', 'statistic'],
        ['site', 'list', 'subscribe-form'],
        ['dashboard', 'siteStats'],
        ['search', 'active-sites-count'],
        ['search', 'dialog', 'sites'],
        ACTIVE_DOWNLOADS_QUERY_KEY,
        ['download', 'tasks', 'qBittorrent'],
        ['dashboard', 'activeDownloads'],
        ['dashboard', 'downloader'],
      ] as const
      for (const key of seedKeys) {
        qc.setQueryData(key, [{ id: 1 }])
      }

      await invalidateSubscribeQueries(qc)
      expect(qc.getQueryState(SUBSCRIBE_LIST_QUERY_KEY)?.isInvalidated).toBe(true)
      expect(qc.getQueryState(['subscribe', 'list', 'for-cards'])?.isInvalidated).toBe(true)
      expect(qc.getQueryState(['subscribe', 'list', 'navbar'])?.isInvalidated).toBe(true)
      expect(qc.getQueryState(SUBSCRIBE_CALENDAR_QUERY_KEY)?.isInvalidated).toBe(true)
      expect(qc.getQueryState(['subscribes'])?.isInvalidated).toBe(true)
      expect(qc.getQueryState(['dashboard', 'statistic'])?.isInvalidated).toBe(true)

      await invalidateSiteQueries(qc)
      expect(qc.getQueryState(['sites'])?.isInvalidated).toBe(true)
      expect(qc.getQueryState(['sites', 'statistic'])?.isInvalidated).toBe(true)
      expect(qc.getQueryState(['site', 'list', 'subscribe-form'])?.isInvalidated).toBe(true)
      expect(qc.getQueryState(['dashboard', 'siteStats'])?.isInvalidated).toBe(true)
      expect(qc.getQueryState(['search', 'active-sites-count'])?.isInvalidated).toBe(true)
      expect(qc.getQueryState(['search', 'dialog', 'sites'])?.isInvalidated).toBe(true)

      await invalidateDownloadQueries(qc)
      expect(qc.getQueryState(ACTIVE_DOWNLOADS_QUERY_KEY)?.isInvalidated).toBe(true)
      expect(qc.getQueryState(['download', 'tasks', 'qBittorrent'])?.isInvalidated).toBe(true)
      expect(qc.getQueryState(['dashboard', 'activeDownloads'])?.isInvalidated).toBe(true)
      expect(qc.getQueryState(['dashboard', 'downloader'])?.isInvalidated).toBe(true)
    })
  })

  describe('C-02: /settings 多区块保存校验 HTTP 200 { success: false } 不清脏并同步规范化基线', () => {
    it('saveSearchSection 遇到 HTTP 200 { success: false } 保留未保存脏态，成功后规范化落盘值不二次误判未保存', async () => {
      vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
        if (path === 'system/env') {
          return {
            data: {
              SEARCH_SOURCE: 'themoviedb',
              TORRENT_TAG: 'MOVIEPILOT',
              SEARCH_RESOURCE_PAGES: 1,
              SEARCH_MULTIPLE_NAME: false,
            },
          }
        }
        if (path === 'system/setting/SearchFilterRuleGroups') return { data: { value: [] } }
        if (path === 'system/setting/TransferExcludeTags') return { data: { value: [] } }
        if (path === 'system/setting/TorrentsPriority') return { data: { value: ['torrent', 'site', 'seeder'] } }
        if (path === 'system/setting/SearchStrategy') return { data: { value: { search_early_stop: false, search_timeout_sec: 25 } } }
        if (path === 'system/setting/StructuredFilterProfiles') return { data: { value: [] } }
        if (path === 'site/') return []
        return { data: { value: null } }
      })

      let failNextSave = true
      const postSpy = vi.spyOn(api, 'post').mockImplementation(async (path: string) => {
        if (path === 'system/setting/SearchStrategy' && failNextSave) {
          return { success: false, message: '搜索超时策略非法' }
        }
        return { success: true }
      })

      render(
        <QueryClientProvider client={createTestClient()}>
          <MemoryRouter initialEntries={['/settings?tab=search']}>
            <SettingsPage />
          </MemoryRouter>
        </QueryClientProvider>,
      )

      const tagInput = await screen.findByDisplayValue('MOVIEPILOT')
      fireEvent.change(tagInput, { target: { value: '  CUSTOM_TAG  ' } })

      // 脏态条显现
      const saveButtons = await screen.findAllByRole('button', { name: /保存/ })
      expect(screen.getByText(/有 1 项未保存更改/)).toBeInTheDocument()

      // 首次保存：后端返回 HTTP 200 { success: false } -> 不得清脏态
      fireEvent.click(saveButtons[0])
      await waitFor(() => {
        expect(postSpy).toHaveBeenCalledWith('system/setting/SearchStrategy', expect.anything())
      })
      expect(screen.getByText(/有 1 项未保存更改/)).toBeInTheDocument()

      // 第二次保存：后端返回成功 -> 规范化为 'CUSTOM_TAG' 并同步基线清脏，不二次误判未保存
      failNextSave = false
      fireEvent.click(saveButtons[0])
      await waitFor(() => {
        expect((tagInput as HTMLInputElement).value).toBe('CUSTOM_TAG')
        expect(screen.queryByText(/有 \d+ 项未保存更改/)).not.toBeInTheDocument()
      })
    })

    it('saveOrganizeSection 与 saveSubscribeSection 遇到 HTTP 200 { success: false } 均不得清脏', async () => {
      vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
        if (path === 'system/env') {
          return {
            data: {
              SCRAP_SOURCE: 'themoviedb',
              MOVIE_RENAME_FORMAT: '{{title}} ({{year}})',
              TV_RENAME_FORMAT: '{{title}}/Season {{season}}',
              CUSTOMIZATION_PLACEHOLDER: 'custom',
              SUBSCRIBE_MODE: 'rss',
              SUBSCRIBE_RSS_INTERVAL: 30,
              SUBSCRIBE_SEARCH_INTERVAL: 24,
            },
          }
        }
        if (path === 'system/setting/FilterSubscribeStrategy') {
          return { data: { value: { subscribe_mode: 'rss', subscribe_rss_interval: 30, subscribe_search_interval: 24 } } }
        }
        if (path === 'system/setting/StructuredFilterProfiles') return { data: { value: [] } }
        if (path === 'site/') return []
        return { data: { value: null } }
      })

      const postSpy = vi.spyOn(api, 'post').mockImplementation(async (path: string) => {
        if (path === 'system/setting/TransferMediaInfoProbe') {
          return { success: false, message: 'MediaInfo 探针配置持久化失败' }
        }
        if (path === 'system/setting/FilterSubscribeStrategy') {
          return { success: false, message: '订阅策略校验失败' }
        }
        return { success: true }
      })

      const r1 = render(
        <QueryClientProvider client={createTestClient()}>
          <MemoryRouter initialEntries={['/settings?tab=directory']}>
            <SettingsPage />
          </MemoryRouter>
        </QueryClientProvider>,
      )
      const cleanEmptySwitch = await screen.findByRole('switch', { name: /挂载盘自动清理空目录/ })
      fireEvent.click(cleanEmptySwitch)
      expect(await screen.findByText(/有 1 项未保存更改/)).toBeInTheDocument()
      fireEvent.click(screen.getAllByRole('button', { name: /保存/ })[0])
      await waitFor(() => {
        expect(postSpy).toHaveBeenCalledWith('system/setting/TransferMediaInfoProbe', expect.anything())
      })
      expect(screen.getByText(/有 1 项未保存更改/)).toBeInTheDocument()
      r1.unmount()

      const r2 = render(
        <QueryClientProvider client={createTestClient()}>
          <MemoryRouter initialEntries={['/settings?tab=subscribe']}>
            <SettingsPage />
          </MemoryRouter>
        </QueryClientProvider>,
      )
      const rssInput = await screen.findByDisplayValue('30')
      fireEvent.change(rssInput, { target: { value: '45' } })
      expect(await screen.findByText(/有 1 项未保存更改/)).toBeInTheDocument()
      fireEvent.click(screen.getAllByRole('button', { name: /保存/ })[0])
      await waitFor(() => {
        expect(postSpy).toHaveBeenCalledWith('system/setting/FilterSubscribeStrategy', expect.anything())
      })
      expect(screen.getByText(/有 1 项未保存更改/)).toBeInTheDocument()
      r2.unmount()
    })
  })

  describe('C-03: /files 首屏严格去重，无 storage/list 风暴与 / 双发', () => {
    it('默认根目录进入 /files 时对 `/` 仅发 1 次 POST storage/list', async () => {
      vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
        if (path === 'system/setting/public/Storages') return { data: { value: [] } }
        if (path === 'system/setting/Directories') return { data: { value: [] } }
        if (path.startsWith('user/config/')) return {}
        return null
      })
      const postSpy = vi.spyOn(api, 'post').mockImplementation(async (path: string, payload?: unknown) => {
        const body = (payload && typeof payload === 'object' ? payload : undefined) as { path?: string } | undefined
        if (path === 'storage/list') {
          return body?.path === '/'
            ? [{ storage: 'local', type: 'dir', name: 'Movies', path: '/Movies' }]
            : []
        }
        return { success: true }
      })

      render(
        <QueryClientProvider client={createTestClient()}>
          <MemoryRouter>
            <FilesPage />
          </MemoryRouter>
        </QueryClientProvider>,
      )

      expect(await screen.findByRole('button', { name: '展开 Movies' })).toBeInTheDocument()
      const listCalls = postSpy.mock.calls.filter(([p]) => p === 'storage/list')
      const rootCalls = listCalls.filter(([, body]) => (body as { path?: string })?.path === '/')
      expect(rootCalls).toHaveLength(1)
      expect(listCalls).toHaveLength(1)
    })

    it('配置了本地默认媒体目录时，首屏每个目录路径最多仅请求 1 次 storage/list', async () => {
      vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
        if (path === 'system/setting/public/Storages') return { data: { value: [] } }
        if (path === 'system/setting/Directories') {
          return { data: { value: [{ name: '媒体库', storage: 'local', download_path: '/media/movies' }] } }
        }
        if (path.startsWith('user/config/')) return {}
        return null
      })
      const postSpy = vi.spyOn(api, 'post').mockImplementation(async (path: string) => {
        if (path === 'storage/list') {
          return [{ storage: 'local', type: 'dir', name: 'Film', path: '/media/movies/Film' }]
        }
        return { success: true }
      })

      render(
        <QueryClientProvider client={createTestClient()}>
          <MemoryRouter>
            <FilesPage />
          </MemoryRouter>
        </QueryClientProvider>,
      )

      await waitFor(() => {
        expect(postSpy).toHaveBeenCalledWith('storage/list', expect.objectContaining({ path: '/media/movies' }))
      })
      const listPaths = postSpy.mock.calls
        .filter(([p]) => p === 'storage/list')
        .map(([, body]) => (body as { path?: string })?.path)
      const uniquePaths = new Set(listPaths)
      expect(listPaths.length).toBe(uniquePaths.size)
    })
  })

  describe('C-04: 桌面端不轮询移动端徽点 + 4 处同接口双发消除', () => {
    it('桌面端 AppShell 不发移动端 download/?status=active，且与 LogConsolePanel 共享 system/logging/scopes 零双发', async () => {
      mockMatchMedia(true)
      const getSpy = vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
        if (path === 'system/logging/scopes') return { scopes: [] }
        if (path === 'system/logging/query') return { records: [], has_more: false }
        if (path === 'transfer/queue') return []
        if (path === 'message/notification') return []
        if (path === 'user/config/CustomCSS') return { data: { value: '' } }
        return []
      })

      const sharedQc = createTestClient()
      render(
        <QueryClientProvider client={sharedQc}>
          <MemoryRouter initialEntries={['/logs']}>
            <Routes>
              <Route element={<AppShell />}>
                <Route path="/logs" element={<LogConsolePanel />} />
              </Route>
            </Routes>
          </MemoryRouter>
        </QueryClientProvider>,
      )

      await waitFor(() => {
        expect(getSpy.mock.calls.some(([p]) => p === 'system/logging/scopes')).toBe(true)
      })
      // 1. 桌面端绝不触发移动端专属 download/?status=active 轮询
      expect(getSpy.mock.calls.filter(([p]) => p === 'download/')).toHaveLength(0)
      // 2. AppShell + LogConsolePanel 共享 LOGGING_SCOPES_QUERY_KEY，严格仅发 1 次
      expect(getSpy.mock.calls.filter(([p]) => p === 'system/logging/scopes')).toHaveLength(1)
      expect(sharedQc.getQueryState(LOGGING_SCOPES_QUERY_KEY)?.status).toBe('success')
    })

    it('移动端 AppShell + DownloadsPage 共享 ACTIVE_DOWNLOADS_QUERY_KEY，download/?status=active 仅发 1 次', async () => {
      mockMatchMedia(false)
      const getSpy = vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
        if (path === 'download/') return [{ hash: 'h1', state: 'downloading', title: 'Task 1', progress: 50 }]
        if (path === 'download/clients') return [{ name: 'qB', type: 'qbittorrent' }]
        if (path === 'system/logging/scopes') return { scopes: [] }
        if (path === 'transfer/queue') return []
        if (path === 'message/notification') return []
        if (path === 'user/config/CustomCSS') return { data: { value: '' } }
        return []
      })

      render(
        <QueryClientProvider client={createTestClient()}>
          <MemoryRouter initialEntries={['/downloads']}>
            <Routes>
              <Route element={<AppShell />}>
                <Route path="/downloads" element={<DownloadsPage />} />
              </Route>
            </Routes>
          </MemoryRouter>
        </QueryClientProvider>,
      )

      expect(await screen.findByTestId('mobile-more-activity-dot')).toBeInTheDocument()
      expect(getSpy.mock.calls.filter(([p]) => p === 'download/')).toHaveLength(1)
    })

    it('SiteSettingsTab 挂载时仅发起 1 次 site/auth（SiteAuthForm 不双发）', async () => {
      const getSpy = vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
        if (path === 'site/auth') {
          return {
            authenticated: true,
            auth_level: 2,
            primary_site: 'demo',
            available_sites: [{ site: 'demo', name: 'Demo', params: [] }],
          }
        }
        if (path === 'system/env') return { data: {} }
        if (path === 'system/setting/SiteNetwork') return { data: { value: {} } }
        return {}
      })

      render(
        <QueryClientProvider client={createTestClient()}>
          <SiteSettingsTab stats={[]} onTriggerCookieCloudSync={vi.fn()} cookieCloudSyncing={false} />
        </QueryClientProvider>,
      )

      expect(await screen.findByText(/Lv\.2 已认证/)).toBeInTheDocument()
      expect(getSpy.mock.calls.filter(([p]) => p === 'site/auth')).toHaveLength(1)
    })

    it('CloudWorkbenchPage 切到 STRM 与设置 Tab 时各自仅发 1 次 cloud/strm/overview', async () => {
      const getSpy = vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
        if (path === 'cloud/strm/overview') {
          return {
            data: {
              config: { strm_output_dir: '/media/strm' },
              sample_strm_url: 'http://127.0.0.1:8097/demo.mkv',
              mappings: [],
              custom_mappings: [],
              total_strm: 12,
            },
          }
        }
        if (path === 'cloud/strm/audit') return { libraries: [] }
        if (path === 'cloud/strm/records') return { items: [], total: 0 }
        if (path === 'system/setting/U115StrmConfig') return { data: { value: {} } }
        if (path === 'system/setting/Cloud115Config') return { data: { value: {} } }
        if (path === 'system/setting/Cloud115Credentials') return { data: { value: {} } }
        if (path === 'system/setting/Storages') return { data: { value: [] } }
        if (path === 'system/env') return { data: {} }
        if (path === 'mediaproxy/config') return { data: {} }
        if (path === 'cloud/sync-delete/config') return { data: {} }
        if (path === 'cloud/sync-delete/scripterx/status') return { data: { servers: [] } }
        return {}
      })

      render(
        <QueryClientProvider client={createTestClient()}>
          <MemoryRouter initialEntries={['/cloud?tab=strm']}>
            <CloudWorkbenchPage />
          </MemoryRouter>
        </QueryClientProvider>,
      )

      await waitFor(() => {
        expect(getSpy.mock.calls.filter(([p]) => p === 'cloud/strm/overview')).toHaveLength(1)
      })
      // 切到设置 Tab 后，仅由 rateConfigQ 发 1 次，strmPreviewQ 不与 rateConfigQ 双发
      getSpy.mockClear()
      fireEvent.click(screen.getByRole('tab', { name: /参数设置/ }))
      await waitFor(() => {
        expect(getSpy.mock.calls.filter(([p]) => p === 'cloud/strm/overview')).toHaveLength(1)
      })
    })
  })

  describe('C-05: /recommend 消除死接口 recommend/source + 视口懒加载 + MediaCard exists 短窗去重与离屏取消', () => {
    it('RecommendPage 绝不调用 recommend/source，首屏仅加载前 3 轨，滚入视口后再激活后续榜单', async () => {
      const observedTargets = new Map<Element, IntersectionObserverCallback>()
      class ControlledIO {
        cb: IntersectionObserverCallback
        constructor(cb: IntersectionObserverCallback) {
          this.cb = cb
        }
        observe(el: Element) {
          observedTargets.set(el, this.cb)
        }
        unobserve(el: Element) {
          observedTargets.delete(el)
        }
        disconnect() {
          observedTargets.clear()
        }
        takeRecords() {
          return []
        }
      }
      Object.defineProperty(globalThis, 'IntersectionObserver', {
        configurable: true,
        writable: true,
        value: ControlledIO,
      })

      const getSpy = vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
        if (path === 'user/config/Recommend') return { success: true, data: { value: null } }
        if (path === 'subscribe/') return []
        return [{ source: 'tmdb', type: '电影', title: '示例电影', year: '2025', tmdb_id: 1001 }]
      })

      render(
        <QueryClientProvider client={createTestClient()}>
          <MemoryRouter initialEntries={['/recommend']}>
            <RecommendPage />
          </MemoryRouter>
        </QueryClientProvider>,
      )

      await waitFor(() => {
        const shelfCalls = getSpy.mock.calls.filter(
          ([p]) => p.startsWith('recommend/') || p.startsWith('anilist/'),
        )
        expect(shelfCalls).toHaveLength(INITIAL_EAGER_RECOMMEND_SHELVES)
      })
      // 绝不打死接口 recommend/source
      expect(getSpy.mock.calls.some(([p]) => p === 'recommend/source')).toBe(false)

      // 模拟第 4 轨（anilist_trending）进入视口，应按需触发该榜单加载
      const fourthNode = Array.from(observedTargets.keys()).find(
        el => (el as HTMLElement).dataset.shelfId === 'anilist_trending',
      )
      expect(fourthNode).toBeTruthy()
      const cb = observedTargets.get(fourthNode!)!
      act(() => {
        cb([{ isIntersecting: true, target: fourthNode! } as IntersectionObserverEntry], {} as IntersectionObserver)
      })
      await waitFor(() => {
        expect(getSpy).toHaveBeenCalledWith('anilist/trending')
      })
    })

    it('MediaCard 同片短窗合并仅发 1 次 exists，离屏卡片取消排队发 0 次', async () => {
      const callbacks = new Map<Element, IntersectionObserverCallback>()
      class CardIO {
        cb: IntersectionObserverCallback
        constructor(cb: IntersectionObserverCallback) {
          this.cb = cb
        }
        observe(el: Element) {
          callbacks.set(el, this.cb)
        }
        unobserve(el: Element) {
          callbacks.delete(el)
        }
        disconnect() {}
        takeRecords() {
          return []
        }
      }
      Object.defineProperty(globalThis, 'IntersectionObserver', {
        configurable: true,
        writable: true,
        value: CardIO,
      })

      const getSpy = vi.spyOn(api, 'get').mockResolvedValue({ item: { id: 'emby-1' } })
      const dupItem = { source: 'tmdb', type: '电影', title: '盗梦空间', year: '2010', tmdb_id: 27205 }
      const transientItem = { source: 'tmdb', type: '电影', title: '星际穿越', year: '2014', tmdb_id: 157336 }

      render(
        <QueryClientProvider client={createTestClient()}>
          <MemoryRouter>
            <MediaCard item={dupItem} />
            <MediaCard item={dupItem} />
            <MediaCard item={transientItem} />
          </MemoryRouter>
        </QueryClientProvider>,
      )

      const elements = Array.from(callbacks.keys())
      expect(elements).toHaveLength(3)

      // 3 张卡同时进入视口，但第 3 张在 60ms 短窗内立即离屏
      act(() => {
        for (const el of elements) {
          callbacks.get(el)!([{ isIntersecting: true, target: el } as IntersectionObserverEntry], {} as IntersectionObserver)
        }
        const third = elements[2]
        callbacks.get(third)!([{ isIntersecting: false, target: third } as IntersectionObserverEntry], {} as IntersectionObserver)
      })

      await waitFor(() => {
        expect(getSpy).toHaveBeenCalledWith('mediaserver/exists', expect.objectContaining({ tmdbid: 27205 }))
      })
      // 前 2 张重复影片合并为 1 次请求，第 3 张离屏被取消发出 0 次
      const existsCalls = getSpy.mock.calls.filter(([p]) => p === 'mediaserver/exists')
      expect(existsCalls).toHaveLength(1)
    })
  })

  describe('C-07: FilterPkSimulator 异步水合规则组与无 L3 加权项展示 L1/L2 traces 理由', () => {
    it('ruleGroups 异步到达后自动同步默认规则组，且无 L3 评分时完整呈现 L1/L2 理由而非空白', async () => {
      const getSpy = vi.spyOn(api, 'get').mockResolvedValue({
        data: {
          matched: true,
          priority: 1000,
          filter_trace: {
            passed: true,
            l1_passed: true,
            l2_tier: '4K Remux',
            l3_score: 0,
            encoded_priority: 1000,
            traces: [
              { layer: 'L1', label: '硬性门槛', passed: true, reason: '通过分辨率与体积检查' },
              { layer: 'L2', label: '档位匹配', passed: true, reason: '命中 4K Remux 档位' },
            ],
          },
        },
      })

      const qc = createTestClient()
      const { rerender } = render(
        <QueryClientProvider client={qc}>
          <FilterPkSimulator ruleGroups={[]} />
        </QueryClientProvider>,
      )

      const input = screen.getByLabelText('规则组') as HTMLInputElement
      expect(input.value).toBe('默认 4K 洗版')

      // 异步水合到达真实规则组列表后自动同步首个规则组
      rerender(
        <QueryClientProvider client={qc}>
          <FilterPkSimulator ruleGroups={['生产 4K 洗版', '高清备选']} />
        </QueryClientProvider>,
      )
      await waitFor(() => {
        expect(input.value).toBe('生产 4K 洗版')
      })

      fireEvent.click(screen.getByRole('button', { name: /运行对比/ }))
      await waitFor(() => {
        expect(getSpy).toHaveBeenCalledWith(
          'system/ruletest',
          expect.objectContaining({ rulegroup_name: '生产 4K 洗版' }),
        )
      })
      expect((await screen.findAllByText(/\[L2\] 档位匹配：命中 4K Remux 档位/)).length).toBeGreaterThan(0)
      expect(screen.queryByText('—')).not.toBeInTheDocument()

      // 纯函数直接校验无 L3 场景
      expect(
        buildPkCandidateReasons(
          {
            passed: true,
            traces: [{ layer: 'L2', label: '档位', passed: true, reason: '命中 1080p' }],
          },
          {
            passed: true,
            l1_passed: true,
            l2_tier: '1080p',
            l3_score: 0,
            encoded_priority: 500,
            score_breakdown: [],
          },
        ),
      ).toEqual(['[L2] 档位：命中 1080p'])
    })
  })

  describe('A-10: 移除无数据源空开关 movie_disc 与死配置 FANART_ENABLE', () => {
    it('SCRAPING_SECTIONS 不含 movie_disc 且高级设置保存载荷不含 FANART_ENABLE / movie_disc', async () => {
      const allKeys = SCRAPING_SECTIONS.flatMap(sec => sec.items.map(i => i.key))
      expect(allKeys).not.toContain('movie_disc')
      expect(allKeys).toHaveLength(12)

      vi.spyOn(api, 'get').mockResolvedValue({ data: { value: { movie_disc: 'overwrite', movie_poster: 'skip' } } })
      const onSave = vi.fn()
      render(
        <QueryClientProvider client={createTestClient()}>
          <AdvancedSettingsModal
            open
            initialTab="media"
            envData={{ FANART_ENABLE: true, RECOGNIZE_SOURCE: 'themoviedb' }}
            onOpenChange={vi.fn()}
            onSave={onSave}
          />
        </QueryClientProvider>,
      )

      expect(screen.queryByText(/光盘图/)).not.toBeInTheDocument()
      fireEvent.click(await screen.findByRole('button', { name: /保存并热生效/ }))
      await waitFor(() => {
        expect(onSave).toHaveBeenCalledTimes(1)
      })
      const [envPayload, scrapingPayload] = onSave.mock.calls[0]
      expect('FANART_ENABLE' in envPayload).toBe(false)
      expect('movie_disc' in scrapingPayload).toBe(false)
    })
  })
})
