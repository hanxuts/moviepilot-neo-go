import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

// Node 22+ 试验性 localStorage 缺少标准方法时，在模块导入前补全内存实现
vi.hoisted(() => {
  if (typeof globalThis.localStorage?.setItem !== 'function') {
    const memoryStorage = new Map<string, string>()
    Object.defineProperty(globalThis, 'localStorage', {
      configurable: true,
      value: {
        getItem: (k: string) => memoryStorage.get(k) ?? null,
        setItem: (k: string, v: string) => {
          memoryStorage.set(k, String(v))
        },
        removeItem: (k: string) => {
          memoryStorage.delete(k)
        },
        clear: () => memoryStorage.clear(),
      },
    })
  }
})

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { TooltipProvider, useToastStore } from '@/design-system'
import { api } from '@/lib/api/client'
import SettingsPage from '@/features/settings/SettingsPage'
import DiscoverPage from '@/features/discover/DiscoverPage'
import MediaDetailPage from '@/features/media/MediaDetailPage'
import { SubscribeSeasonDialog } from '@/features/discover/SubscribeSeasonDialog'
import {
  SUBSCRIBE_OPEN_EDIT_AFTER_ADD_KEY,
  clearLocalOpenEditAfterAdd,
} from './subscribePreferences'
import { clearSubscribeApprovalNotice, SubscribeApprovalModal } from './SubscribeApprovalNotice'
import { useAuthStore } from '@/stores/authStore'

function createClient() {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
}

function renderWithApp(ui: React.ReactElement, initialEntries = ['/']) {
  const qc = createClient()
  return render(
    <QueryClientProvider client={qc}>
      <TooltipProvider delayDuration={0}>
        <MemoryRouter initialEntries={initialEntries}>{ui}</MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  )
}

describe('添加订阅后是否自动弹出编辑详情偏好设置与全站交互', () => {
  beforeEach(() => {
    clearLocalOpenEditAfterAdd()
    useToastStore.setState({ items: [] })
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    clearLocalOpenEditAfterAdd()
    useToastStore.setState({ items: [] })
  })

  it('设置页「订阅与洗版策略」默认开启「添加订阅后自动弹出编辑详情」，可切换保存并水合回显关闭态', async () => {
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true } as any)
    let remoteValue: boolean | null = null
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'system/env') {
        return { data: { SUBSCRIBE_MODE: 'rss', SUBSCRIBE_RSS_INTERVAL: 30 } }
      }
      if (url === `user/config/${SUBSCRIBE_OPEN_EDIT_AFTER_ADD_KEY}`) {
        return { success: true, data: { value: remoteValue } }
      }
      if (url === 'site') return []
      if (url === 'media/category/config') return { data: { movie_order: [], tv_order: [] } }
      return { success: true, data: { value: null } }
    }) as any)

    const first = renderWithApp(<SettingsPage />, ['/settings?tab=subscribe'])
    const toggle = await screen.findByRole('switch', { name: '添加订阅后自动弹出编辑详情' })
    expect(toggle).toHaveAttribute('aria-checked', 'true')

    fireEvent.click(toggle)
    expect(toggle).toHaveAttribute('aria-checked', 'false')

    const secCard = document.getElementById('sec-subscribe-basic')
    expect(secCard).not.toBeNull()
    const saveBtn = await screen.findByRole('button', { name: /全部保存/ })
    expect(saveBtn).not.toBeDisabled()
    fireEvent.click(saveBtn)

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith(`user/config/${SUBSCRIBE_OPEN_EDIT_AFTER_ADD_KEY}`, false)
    })
    first.unmount()

    // 模拟刷新页面后服务端返回 false，开关应准确水合为关闭态
    clearLocalOpenEditAfterAdd()
    remoteValue = false
    renderWithApp(<SettingsPage />, ['/settings?tab=subscribe'])
    await waitFor(() => {
      expect(screen.getByRole('switch', { name: '添加订阅后自动弹出编辑详情' })).toHaveAttribute(
        'aria-checked',
        'false',
      )
    })
  })

  it('发现页电影添加订阅：开启态弹出编辑详情弹窗，关闭态直接提交订阅且不弹出弹窗', async () => {
    let openEditPref = true
    const postSpy = vi.spyOn(api, 'post').mockImplementation((async (url: string) => {
      if (url === 'subscribe/') return { success: true, message: '添加订阅成功', data: { id: 101 } }
      return { success: true }
    }) as any)
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === `user/config/${SUBSCRIBE_OPEN_EDIT_AFTER_ADD_KEY}`) {
        return { success: true, data: { value: openEditPref } }
      }
      if (url === 'subscribe/') return []
      if (url === 'discover/tmdb_movies') {
        return [
          {
            source: 'themoviedb',
            type: '电影',
            title: '沙丘2',
            year: '2024',
            tmdb_id: 693134,
            vote_average: 8.4,
          },
        ]
      }
      if (url === 'site') return []
      return { success: true, data: { value: null } }
    }) as any)

    // 1. 开启态：点击电影卡片「订阅」弹出 SubscribeFormDialog（新建订阅）
    const rOpen = renderWithApp(<DiscoverPage />, ['/discover'])
    expect(await screen.findByText('沙丘2')).toBeInTheDocument()
    const cardOpen = document.querySelector('[data-media-card]')
    expect(cardOpen).not.toBeNull()
    fireEvent.mouseEnter(cardOpen!)
    const subBtnOpen = await screen.findByRole('button', { name: '订阅 沙丘2' })
    fireEvent.click(subBtnOpen)

    expect(await screen.findByRole('dialog')).toBeInTheDocument()
    expect(screen.getByText('新建订阅')).toBeInTheDocument()
    expect(postSpy).not.toHaveBeenCalledWith('subscribe/', expect.anything())
    rOpen.unmount()

    // 2. 关闭态：点击电影卡片「订阅」直接 POST subscribe/，不弹出编辑详情弹窗
    openEditPref = false
    clearLocalOpenEditAfterAdd()
    postSpy.mockClear()

    renderWithApp(<DiscoverPage />, ['/discover'])
    expect(await screen.findByText('沙丘2')).toBeInTheDocument()
    await waitFor(() => {
      expect(localStorage.getItem('mp-neo-subscribe-open-edit-after-add')).toBe('false')
    })

    const cardClosed = document.querySelector('[data-media-card]')
    expect(cardClosed).not.toBeNull()
    fireEvent.mouseEnter(cardClosed!)
    fireEvent.click(await screen.findByRole('button', { name: '订阅 沙丘2' }))

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith(
        'subscribe/',
        expect.objectContaining({
          name: '沙丘2',
          year: '2024',
          type: '电影',
          tmdbid: 693134,
        }),
      )
    })
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
    expect(useToastStore.getState().items.some(t => t.title.includes('已添加订阅：沙丘2'))).toBe(true)
  })

  it('影视详情页电影添加订阅：关闭态点击 Hero「订阅」直接添加且不弹出编辑弹窗', async () => {
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({
      success: true,
      message: '添加订阅成功',
      data: { id: 202 },
    } as any)
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === `user/config/${SUBSCRIBE_OPEN_EDIT_AFTER_ADD_KEY}`) {
        return { success: true, data: { value: false } }
      }
      if (url.startsWith('media/tmdb%3A693134')) {
        return {
          tmdb_id: 693134,
          title: '沙丘2',
          year: '2024',
          type: '电影',
          overview: '保罗·厄崔迪与弗雷曼人联手。',
          vote_average: 8.4,
        }
      }
      if (url === 'subscribe/') return []
      return []
    }) as any)

    renderWithApp(
      <Routes>
        <Route path="/media/:id" element={<MediaDetailPage />} />
      </Routes>,
      ['/media/tmdb%3A693134?type=%E7%94%B5%E5%BD%B1'],
    )

    const heroSubBtn = await screen.findByRole('button', { name: '订阅' })
    await waitFor(() => {
      expect(localStorage.getItem('mp-neo-subscribe-open-edit-after-add')).toBe('false')
    })
    fireEvent.click(heroSubBtn)

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith(
        'subscribe/',
        expect.objectContaining({
          name: '沙丘2',
          type: '电影',
          tmdbid: 693134,
        }),
      )
    })
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })

  it('剧集分季弹窗添加订阅：开启态自动拉取新建订阅并触发 onOpenEdit，关闭态仅提交且不弹出编辑', async () => {
    let openEditPref = true
    const getSpy = vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === `user/config/${SUBSCRIBE_OPEN_EDIT_AFTER_ADD_KEY}`) {
        return { success: true, data: { value: openEditPref } }
      }
      if (url === 'subscribe/88') {
        return {
          id: 88,
          name: '葬送的芙莉莲',
          year: '2023',
          type: '电视剧',
          tmdbid: 209867,
          season: 1,
          state: 'R',
        }
      }
      return []
    }) as any)
    vi.spyOn(api, 'post').mockImplementation((async (url: string) => {
      if (url === 'mediaserver/notexists') return []
      if (url === 'subscribe/') return { success: true, message: '添加订阅成功', data: { id: 88 } }
      return { success: true }
    }) as any)

    const tvMedia = {
      title: '葬送的芙莉莲',
      year: '2023',
      type: '电视剧',
      tmdb_id: 209867,
      season_info: [{ season_number: 1, name: '第 1 季', episode_count: 28 }],
    }

    // 1. 开启态：提交新增季后自动拉取 subscribe/88 并回调 onOpenEdit
    const onOpenEditTrue = vi.fn()
    const onOpenChangeTrue = vi.fn()
    const rTrue = renderWithApp(
      <SubscribeSeasonDialog
        open
        onOpenChange={onOpenChangeTrue}
        media={tvMedia}
        subscribes={[]}
        onOpenEdit={onOpenEditTrue}
      />,
    )
    expect(await screen.findByText('第 1 季')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '确认订阅' }))

    await waitFor(() => {
      expect(onOpenEditTrue).toHaveBeenCalledWith(
        expect.objectContaining({
          id: 88,
          name: '葬送的芙莉莲',
          season: 1,
        }),
      )
    })
    expect(onOpenChangeTrue).toHaveBeenCalledWith(false)
    rTrue.unmount()

    // 2. 关闭态：提交新增季后不请求 subscribe/88，也不触发 onOpenEdit
    openEditPref = false
    clearLocalOpenEditAfterAdd()
    getSpy.mockClear()
    const onOpenEditFalse = vi.fn()
    const onOpenChangeFalse = vi.fn()

    renderWithApp(
      <SubscribeSeasonDialog
        open
        onOpenChange={onOpenChangeFalse}
        media={tvMedia}
        subscribes={[]}
        onOpenEdit={onOpenEditFalse}
      />,
    )
    expect(await screen.findByText('第 1 季')).toBeInTheDocument()
    await waitFor(() => {
      expect(localStorage.getItem('mp-neo-subscribe-open-edit-after-add')).toBe('false')
    })

    fireEvent.click(screen.getByRole('button', { name: '确认订阅' }))

    await waitFor(() => {
      expect(onOpenChangeFalse).toHaveBeenCalledWith(false)
    })
    expect(onOpenEditFalse).not.toHaveBeenCalled()
    expect(getSpy).not.toHaveBeenCalledWith('subscribe/88')
  })

  it('普通成员点击订阅强制跳过编辑弹窗直接按默认提交，被拦截审批时弹出醒目居中提示卡而非错误 Toast', async () => {
    clearSubscribeApprovalNotice()
    useAuthStore.setState({
      token: 'member-jwt',
      user: { id: 9, name: 'Nest', nickname: 'Nest', is_superuser: false },
      hydrated: true,
    })
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({
      success: false,
      message: '已提交订阅审批，等待管理员审核',
      data: {
        pending_approval: true,
        request_id: 'b673d6fcc730',
        title: '复仇者联盟5',
        year: '2026',
        type: '电影',
        reason: '已提交订阅审批，等待管理员审核',
      },
    } as any)
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url.startsWith('media/tmdb%3A1003596')) {
        return {
          tmdb_id: 1003596,
          title: '复仇者联盟5',
          year: '2026',
          type: '电影',
          poster_path: '/avengers5.jpg',
          overview: '终局之战之后的新纪元。',
          vote_average: 8.6,
        }
      }
      if (url === 'subscribe/') return []
      return []
    }) as any)

    try {
      renderWithApp(
        <>
          <Routes>
            <Route path="/media/:id" element={<MediaDetailPage />} />
          </Routes>
          <SubscribeApprovalModal />
        </>,
        ['/media/tmdb%3A1003596?type=%E7%94%B5%E5%BD%B1'],
      )

      const heroSubBtn = await screen.findByRole('button', { name: '订阅' })
      fireEvent.click(heroSubBtn)

      await waitFor(() => {
        expect(postSpy).toHaveBeenCalledWith(
          'subscribe/',
          expect.objectContaining({
            name: '复仇者联盟5',
            type: '电影',
            tmdbid: 1003596,
          }),
        )
      })

      // 未弹出「新建订阅」编辑表单，而是展示醒目的「已提交订阅申请」居中审批提示弹窗
      expect(screen.queryByText('新建订阅')).toBeNull()
      const approvalCard = await screen.findByTestId('subscribe-approval-modal')
      expect(approvalCard).toHaveTextContent('等待管理员审核')
      expect(approvalCard).toHaveTextContent('复仇者联盟5 (2026)')
      expect(approvalCard).toHaveTextContent('b673d6fcc730')
      expect(useToastStore.getState().items.some(t => t.tone === 'err')).toBe(false)
    } finally {
      clearSubscribeApprovalNotice()
      useAuthStore.setState({ token: null, user: null, hydrated: false })
    }
  })
})
