import React from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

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

import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { toast } from '@/design-system'
import { api } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'
import { useUIStore } from '@/stores/uiStore'
import DashboardPage from './DashboardPage'
import {
  AiringTodayWidget,
  Cloud115Widget,
  CpuWidget,
  MediaRecommendHeroWidget,
  MediaServerLatestWidget,
  MediaServerLibraryWidget,
  MediaStatisticWidget,
  MemoryWidget,
  NeoWarpWidget,
  NetworkWidget,
  OpsStatusStrip,
  RecentImportsWidget,
  SchedulerWidget,
  WeeklyOverviewWidget,
} from './DashboardWidgets'

function wrapQuery(ui: React.ReactNode) {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return (
    <QueryClientProvider client={qc}>
      <MemoryRouter>{ui}</MemoryRouter>
    </QueryClientProvider>
  )
}

function mockHealthyDashboardApis() {
  return vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
    if (url === 'dashboard/downloader') {
      return { download_speed: 2048, upload_speed: 1024, download_size: 0, upload_size: 0, free_space: 0 }
    }
    if (url === 'dashboard/storage') return { total_storage: 1000, used_storage: 400 }
    if (url === 'dashboard/statistic') {
      return { movie_count: 100, tv_count: 20, episode_count: 300, user_count: 2 }
    }
    if (url === 'storage/usage/u115') {
      return { configured: true, user_name: 'Nest115', total: 2000, used: 500, has_openapi: true, has_cookie: true }
    }
    if (url === 'cloud/guard') return { state: 'healthy' }
    if (url === 'subscribe/') {
      return [
        { id: 1, name: '葬送的芙莉莲', year: '2026', type: '电视剧', state: 'R', season: 1, total_episode: 28, lack_episode: 4 },
        { id: 2, name: '已暂停剧集', year: '2025', type: '电视剧', state: 'S' },
      ]
    }
    if (url === 'subscribe/calendar') return []
    if (url === 'download/') return [{ hash: 'abc', title: 'Test', size: 100, progress: 50, state: 'downloading', dlspeed: '1M', upspeed: '0' }]
    if (url === 'site/statistic') {
      return [
        { domain: 'ok.site', success: 12, fail: 0, seconds: 0.4, lst_state: 0, consecutive_fails: 0 },
        { domain: 'bad.site', success: 0, fail: 3, seconds: 1, lst_state: 1, consecutive_fails: 3 },
      ]
    }
    if (url === 'mediaproxy/metrics') return { enabled: false }
    if (url === 'history/transfer') return { list: [] }
    return []
  }) as any)
}

describe('Dashboard 仪表板全量功能、错误处理与无障碍规范', () => {
  beforeEach(() => {
    localStorage.clear()
    useAuthStore.setState({ token: null, user: null, hydrated: true })
    useUIStore.getState().resetBentoWidgets()
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    vi.useRealTimers()
  })

  it('MediaStatisticWidget 在集数无数据时整体显示一致空态，不一边破折号一边显示本月增量', () => {
    render(
      wrapQuery(
        <MediaStatisticWidget
          loading={false}
          stat={{
            movie_count: 874,
            tv_count: 1046,
            episode_count: null,
            user_count: 6,
            movie_count_month: 2,
            tv_count_month: 39,
            episode_count_month: 498,
          }}
        />,
      ),
    )

    expect(screen.getByText('+2 本月')).toBeInTheDocument()
    expect(screen.getByText('+39 本月')).toBeInTheDocument()
    expect(screen.queryByText('+498 本月')).toBeNull()
    expect(screen.getByText('暂未统计')).toBeInTheDocument()
  })

  it('MediaStatisticWidget 展示完整集数、千分位本月增量、隐私模糊不裁切与 0 集显式展示', () => {
    const { rerender } = render(
      wrapQuery(
        <MediaStatisticWidget
          loading={false}
          stat={{
            movie_count: 1147,
            tv_count: 2376,
            episode_count: 42815,
            user_count: 3,
            movie_count_month: 0,
            tv_count_month: 31,
            episode_count_month: 1240,
          }}
        />,
      ),
    )

    const epVal = screen.getByText('42,815')
    expect(epVal.getAttribute('title')).toBe('42,815')
    expect(epVal.className).toContain('truncate')
    expect(screen.getByText('+31 本月')).toBeInTheDocument()
    const epDelta = screen.getByText('+1,240 本月')
    expect(epDelta.getAttribute('title')).toBe('+1,240 本月')
    expect(epDelta.className).toContain('truncate')
    expect(epDelta.className).toContain('mp-privacy')
    expect(screen.queryByText('暂未统计')).toBeNull()

    // 无本月增量的卡片（电影、用户）在窄容器下隐藏空占位行，避免图标与主数字垂直偏位
    const movieVal = screen.getByText('1,147')
    const movieSubline = movieVal.nextElementSibling as HTMLElement | null
    expect(movieSubline?.className).toContain('hidden')
    expect(movieSubline?.className).toContain('@[540px]:block')

    // episode_count 为 0 时应显示数字 "0" 而非 "—" / "暂未统计"
    rerender(
      wrapQuery(
        <MediaStatisticWidget
          loading={false}
          stat={{
            movie_count: 10,
            tv_count: 0,
            episode_count: 0,
            user_count: 1,
          }}
        />,
      ),
    )
    expect(screen.queryByText('暂未统计')).toBeNull()
    expect(screen.getAllByText('0').length).toBeGreaterThanOrEqual(2)
  })

  it('RecentImportsWidget 标题消歧为「整理入库记录」，支持失败行原地展开错因与直达 /history，并补齐状态图标 aria-label', () => {
    render(
      wrapQuery(
        <RecentImportsWidget
          loading={false}
          items={[
            {
              id: 1,
              title: '灵境行者',
              year: '2026',
              type: '电视剧',
              seasons: 'S01',
              episodes: 'E05',
              dest: '/media/Anime/灵境行者 - S01E05 - 2160p DV.mkv',
              image: 'https://image.tmdb.org/t/p/w500/poster.jpg',
              status: true,
            },
            {
              id: 2,
              title: '失败影片',
              year: '2025',
              type: '电影',
              dest: '/media/Movies/Fail.1080p.HDR.mkv',
              status: false,
              errmsg: '目标目录无写入权限',
            },
          ]}
        />,
      ),
    )

    expect(screen.getByRole('heading', { name: '整理入库记录' })).toBeInTheDocument()
    const img = screen.getByAltText('灵境行者') as HTMLImageElement
    expect(img.getAttribute('loading')).toBe('lazy')
    expect(screen.getByText('2160p')).toBeInTheDocument()
    expect(screen.getByText('DV')).toBeInTheDocument()
    expect(screen.getByText('1080p')).toBeInTheDocument()
    expect(screen.getByText('HDR')).toBeInTheDocument()
    expect(screen.getByRole('img', { name: '入库成功' })).toBeInTheDocument()
    expect(screen.getByRole('img', { name: '入库失败' })).toBeInTheDocument()

    // 图片加载失败时切到占位图（无裂图）
    fireEvent.error(img)
    expect(screen.queryByAltText('灵境行者')).toBeNull()

    // 点击失败按钮原地展开错因与 /history 跳转入口
    const failBtn = screen.getByRole('button', { name: /入库失败.*失败影片/ })
    expect(failBtn).toHaveAttribute('aria-expanded', 'false')
    fireEvent.click(failBtn)
    expect(failBtn).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByText('目标目录无写入权限')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /前往历史排查/ })).toHaveAttribute('href', '/history')
  })

  it('OpsStatusStrip 异常告警 >0 时直达排障入口（站点异常跳 /sites，仅 115 异常跳 /cloud）', () => {
    const r1 = render(
      wrapQuery(
        <OpsStatusStrip
          dl={{ download_speed: 2048, upload_speed: 1024, download_size: 0, upload_size: 0, free_space: 0 }}
          activeSubCount={12}
          totalSubCount={15}
          activeDownloadCount={3}
          failedSiteCount={2}
          cloud115IssueLabel="115 冷却中"
          storage={{ total_storage: 1000, used_storage: 500, cloud115_total: 2000, cloud115_used: 500 }}
        />,
      ),
    )
    expect(screen.getByText('3 项')).toBeInTheDocument()
    expect(screen.getByText('2 站点异常 · 115 冷却中')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /异常告警/ })).toHaveAttribute('href', '/sites')
    r1.unmount()

    render(
      wrapQuery(
        <OpsStatusStrip
          dl={{ download_speed: 0, upload_speed: 0, download_size: 0, upload_size: 0, free_space: 0 }}
          activeSubCount={5}
          totalSubCount={5}
          activeDownloadCount={0}
          failedSiteCount={0}
          cloud115IssueLabel="115 冷却中"
        />,
      ),
    )
    expect(screen.getByRole('link', { name: /异常告警/ })).toHaveAttribute('href', '/cloud')
  })

  it('DashboardPage 将「运行态势」纳入可自定义组件体系（支持显隐、调宽与重新添加），默认置顶且绝不覆盖已保存自定义顺序', async () => {
    mockHealthyDashboardApis()

    const firstRender = render(wrapQuery(<DashboardPage />))
    expect(await screen.findByRole('heading', { name: '仪表板' })).toBeInTheDocument()
    expect(screen.getByTestId('dashboard-last-refreshed')).toBeInTheDocument()

    // 1. 默认启用的「运行态势」组件正常聚合订阅/下载/站点异常
    expect(screen.getByLabelText('运行态势')).toBeInTheDocument()
    await waitFor(() => {
      expect(screen.getByText('1 活跃订阅')).toBeInTheDocument()
      expect(screen.getByText('1 在途下载')).toBeInTheDocument()
      expect(screen.getByText('1 站点异常')).toBeInTheDocument()
    })

    // 2. 默认核心业务卡标题及 md:grid-cols-6 断点
    const headings = Array.from(firstRender.container.querySelectorAll('h2')).map(el => el.textContent)
    expect(headings).toEqual(['存储空间', '媒体统计', '115 网盘', '302 直链反代', '整理入库记录', '今日播出 / 追更'])
    const mainGrid = firstRender.container.querySelector('.grid.md\\:grid-cols-6.lg\\:grid-cols-12')
    expect(mainGrid).toBeTruthy()

    // 3. 进入编辑态后可像普通卡片一样隐藏「运行态势」，并从「添加卡片」重新加回
    fireEvent.click(screen.getByRole('button', { name: /自定义/ }))
    const hideOpsBtn = await screen.findByRole('button', { name: '隐藏 运行态势' })
    fireEvent.click(hideOpsBtn)
    await waitFor(() => {
      expect(screen.queryByLabelText('运行态势')).toBeNull()
    })
    fireEvent.click(screen.getByRole('button', { name: /添加卡片/ }))
    const addOpsBtn = await screen.findByRole('button', { name: /运行态势/ })
    fireEvent.click(addOpsBtn)
    expect(await screen.findByLabelText('运行态势')).toBeInTheDocument()
    firstRender.unmount()

    // 4. 预设用户已保存顺序（cloud115 排第一）不被默认顺序覆盖
    localStorage.setItem(
      'mp-neo-dashboard-grid-layout',
      JSON.stringify({
        order: ['cloud115', 'storage'],
        spans: { cloud115: 6, storage: 6 },
      }),
    )
    const secondRender = render(wrapQuery(<DashboardPage />))
    await waitFor(() => {
      const h2s = Array.from(secondRender.container.querySelectorAll('h2')).map(el => el.textContent)
      expect(h2s[0]).toBe('115 网盘')
    })
  })

  it('cloudGuardQ 不再静默吞错：接口报错时展示统一卡片错误态与重试按钮，绝不误报「尚未连接 115 网盘」', async () => {
    let failCount = 0
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'storage/usage/u115' || url === 'cloud/guard') {
        failCount += 1
        if (failCount <= 2) throw new Error('502 Bad Gateway')
        if (url === 'storage/usage/u115') {
          return { configured: true, user_name: '恢复账号', total: 2000, used: 400, has_openapi: true }
        }
        return { state: 'healthy' }
      }
      if (url === 'dashboard/storage') throw new Error('磁盘查询超时')
      if (url === 'dashboard/downloader') return { download_speed: 0, upload_speed: 0, download_size: 0, upload_size: 0, free_space: 0 }
      return []
    }) as any)

    render(wrapQuery(<DashboardPage />))

    expect(await screen.findByText('115 网盘状态加载失败')).toBeInTheDocument()
    expect(screen.queryByText('尚未连接 115 网盘')).toBeNull()
    expect(screen.getByText('存储空间加载失败')).toBeInTheDocument()

    // 点击 115 卡片的重试按钮后恢复正常展示
    const retryButtons = screen.getAllByRole('button', { name: /重试/ })
    fireEvent.click(retryButtons[1])
    expect(await screen.findByText('恢复账号')).toBeInTheDocument()
  })

  it('Cloud115Widget 展示 429 冷却倒计时与「前往云盘处理」入口，且双通道带清晰 title 释义', () => {
    const futureIso = new Date(Date.now() + 125_000).toISOString()
    render(
      wrapQuery(
        <Cloud115Widget
          loading={false}
          account={{
            configured: true,
            user_name: '测试账号',
            total: 1000,
            used: 300,
            has_openapi: true,
            has_cookie: true,
          }}
          guard={{
            state: 'cooldown',
            tripped: true,
            reason: '触发 429 频率限制',
            cooldown_end: futureIso,
          }}
        />,
      ),
    )

    expect(screen.getByText('触发 429 频率限制')).toBeInTheDocument()
    expect(screen.getByTestId('cloud115-cooldown-countdown').textContent).toMatch(/剩余\s+02:0[45]/)
    expect(screen.getByRole('link', { name: /前往云盘处理/ })).toHaveAttribute('href', '/cloud')
    const dualBadge = screen.getByText('双通道')
    expect(dualBadge.getAttribute('title')).toContain('OpenAPI')
  })

  it('Cloud115Widget 接入移动云盘后支持 115 / 移动无缝切换查看容量与令牌续期状态', () => {
    render(
      wrapQuery(
        <Cloud115Widget
          loading={false}
          account={{
            configured: true,
            user_name: 'Lululu',
            total: 2000,
            used: 700,
            has_openapi: true,
            has_cookie: true,
          }}
          cloud139={{
            configured: true,
            healthy: true,
            mode: 'personal_new',
            phone_masked: '138****0000',
            total: 40 * 1024 ** 3,
            used: 178 * 1024 ** 2,
            total_format: '40.00 GB',
            used_format: '178.00 MB',
            remain_format: '39.83 GB',
            expires_in_days: 29,
          }}
        />,
      ),
    )

    expect(screen.getByRole('heading', { name: '115 网盘' })).toBeInTheDocument()
    // 双云盘切换槽已自带各自健康绿点，正常状态下不再重复显示右侧「正常」文字
    expect(screen.queryByText('正常')).not.toBeInTheDocument()
    const u139Tab = screen.getByRole('tab', { name: '移动' })
    fireEvent.click(u139Tab)

    expect(screen.getByRole('heading', { name: '中国移动云盘' })).toBeInTheDocument()
    expect(screen.queryByText('正常')).not.toBeInTheDocument()
    expect(screen.getByText('138****0000')).toHaveClass('mp-privacy')
    expect(screen.getByText('40.00 GB')).toHaveClass('mp-privacy')
    expect(screen.getByText('39.83 GB')).toHaveClass('mp-privacy')
    expect(screen.getByText('29 天')).toHaveClass('mp-privacy')
  })

  it('AiringTodayWidget 合并今日播出集号、展示隐私脱敏类名并在无排期时展示活跃订阅追更摘要', () => {
    const today = new Date()
    const todayKey = `${today.getFullYear()}-${String(today.getMonth() + 1).padStart(2, '0')}-${String(today.getDate()).padStart(2, '0')}`

    const { container } = render(
      wrapQuery(
        <AiringTodayWidget
          loading={false}
          calendarItems={[
            {
              subscribe_id: 10,
              name: '药屋少女的呢喃',
              season: 2,
              poster: '/poster.jpg',
              state: 'R',
              episodes: [
                { date: todayKey, season: 2, episode: 5, name: '月下独酌' },
                { date: todayKey, season: 2, episode: 6, name: '第 6 集' },
              ],
            },
          ]}
        />,
      ),
    )

    expect(screen.getByRole('heading', { name: '今日播出 / 追更' })).toBeInTheDocument()
    expect(screen.getByText('今日 1')).toBeInTheDocument()
    expect(screen.getByText('S02E05-E06')).toBeInTheDocument()
    expect(screen.getByText('月下独酌')).toBeInTheDocument()
    // 公开播出日历片名与海报不纳入隐私遮罩
    expect(container.querySelector('.mp-privacy')).toBeNull()
    expect(container.querySelector('.mp-privacy-media')).toBeNull()
  })

  it('编辑态：支持高危操作 Undo 撤销、Esc 退出编辑、persistLayout 失败弹出 warning toast、触控热区与触屏隐藏拖高柄', async () => {
    mockHealthyDashboardApis()
    const postSpy = vi.spyOn(api, 'post').mockRejectedValue(new Error('网络不可达'))
    const warnSpy = vi.spyOn(toast, 'warning')

    const { container } = render(wrapQuery(<DashboardPage />))
    expect(await screen.findByRole('heading', { name: '仪表板' })).toBeInTheDocument()

    // 进入编辑态
    fireEvent.click(screen.getByRole('button', { name: /自定义/ }))
    const incBtn = await screen.findByRole('button', { name: '增加 115 网盘 高度' })
    const resizeBar = incBtn.closest('[title*="拖拽调节高度"]') as HTMLElement
    expect(resizeBar).toBeTruthy()
    expect(resizeBar.getAttribute('draggable')).toBe('false')
    expect(resizeBar.className).toContain('[@media(pointer:coarse)]:hidden')
    expect(incBtn.className).toContain('mp-touch-target')
    expect(incBtn.className).toContain('focus-visible:outline-2')

    // 步进增高并验证 body 落实显式高度
    fireEvent.click(incBtn)
    const resetHeightBtn = await screen.findByRole('button', { name: '恢复 115 网盘 自动高度' })
    expect(resetHeightBtn.textContent).toBe('352px')

    // 远端持久化失败时弹出 warning toast（不再静默吞错）
    await waitFor(
      () => {
        expect(postSpy).toHaveBeenCalled()
        expect(warnSpy).toHaveBeenCalledWith('布局云端同步失败，已暂存本地', '网络不可达')
      },
      { timeout: 1500 },
    )

    // 点击「运维监控」预设后弹出撤销 toast，点击「撤销」一键回滚回 6 张默认卡
    fireEvent.click(screen.getByRole('button', { name: '运维监控' }))
    expect(await screen.findByTestId('dashboard-undo-toast')).toBeInTheDocument()
    expect(screen.getByRole('heading', { name: 'CPU 占用' })).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: '撤销' }))
    await waitFor(() => {
      expect(screen.queryByRole('heading', { name: 'CPU 占用' })).toBeNull()
      const h2s = Array.from(container.querySelectorAll('h2')).map(el => el.textContent)
      expect(h2s).toContain('115 网盘')
      expect(h2s).toContain('今日播出 / 追更')
    })

    // 按 Esc 退出编辑态
    fireEvent.keyDown(window, { key: 'Escape' })
    await waitFor(() => {
      expect(screen.queryByText('布局预设')).toBeNull()
    })
  })

  it('高度拖拽期间卸载组件会清理 window 监听且不再触发 persistLayout，非法日期与 NaN 指标安全降级', async () => {
    mockHealthyDashboardApis()
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true } as any)

    const { unmount } = render(wrapQuery(<DashboardPage />))
    expect(await screen.findByRole('heading', { name: '仪表板' })).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: /自定义/ }))
    const incBtn = await screen.findByRole('button', { name: '增加 115 网盘 高度' })
    const resizeBar = incBtn.closest('[title*="拖拽调节高度"]') as HTMLElement
    fireEvent.pointerDown(resizeBar, { pointerId: 9, clientY: 200 })

    // 拖拽实时浮标在内容容器外部
    expect(screen.getByTestId('dashboard-resize-height-badge')).toBeInTheDocument()

    unmount()
    fireEvent.pointerMove(window, { pointerId: 9, clientY: 260 })
    fireEvent.pointerUp(window, { pointerId: 9 })
    expect(postSpy).not.toHaveBeenCalled()

    render(
      wrapQuery(
        <>
          <Cloud115Widget
            account={{ configured: true, user_name: '测试用户', total: 1000, used: 200, vip_expire: 9e15 }}
            loading={false}
          />
          <MemoryWidget
            history={[Number.NaN]}
            latest={{ memory_usage: Number.NaN, process_memory: 1024 * 1024 * 64, process_sys: 1024 * 1024 * 128 }}
          />
        </>,
      ),
    )
    expect(screen.queryByText(/Invalid Date/)).toBeNull()
    expect(screen.queryByText(/NaN/)).toBeNull()
  })

  it('SchedulerWidget 支持 Set 并发运行态并在任务运行中禁用对应触发按钮防止重入', () => {
    const onTrigger = vi.fn()
    render(
      wrapQuery(
        <SchedulerWidget
          loading={false}
          runningJobIds={new Set(['job-a'])}
          jobs={[
            { id: 'job-a', name: '订阅刷新', status: 'waiting' },
            { id: 'job-b', name: '站点签到', status: 'waiting' },
          ]}
          onTrigger={onTrigger}
        />,
      ),
    )

    const btnA = screen.getByRole('button', { name: '立即执行 订阅刷新' })
    const btnB = screen.getByRole('button', { name: '立即执行 站点签到' })
    expect(btnA).toBeDisabled()
    expect(btnB).not.toBeDisabled()

    fireEvent.click(btnA)
    fireEvent.click(btnB)
    expect(onTrigger).toHaveBeenCalledTimes(1)
    expect(onTrigger).toHaveBeenCalledWith('job-b')
  })

  it('MediaRecommendHeroWidget 单一语义 Link、焦点可达翻页箭与 prefers-reduced-motion 关闭自动轮播', () => {
    vi.useFakeTimers()
    vi.spyOn(window, 'matchMedia').mockImplementation(
      (query: string) =>
        ({
          matches: query === '(prefers-reduced-motion: reduce)',
          media: query,
          onchange: null,
          addEventListener: vi.fn(),
          removeEventListener: vi.fn(),
          addListener: vi.fn(),
          removeListener: vi.fn(),
          dispatchEvent: vi.fn(),
        }) as unknown as MediaQueryList,
    )

    const { container } = render(
      wrapQuery(
        <MediaRecommendHeroWidget
          items={[
            { title: '电影 A', year: '2026', type: '电影', tmdb_id: 1, backdrop_path: '/a.jpg' },
            { title: '电影 B', year: '2026', type: '电影', tmdb_id: 2, backdrop_path: '/b.jpg' },
          ]}
          loading={false}
          sourcePath="recommend/tmdb_trending"
          onChangeSource={() => undefined}
        />,
      ),
    )

    // 单一语义主链接 + 无 outline-none
    const detailLinks = screen.getAllByRole('link', { name: /查看 .* 详情/ })
    expect(detailLinks).toHaveLength(1)
    expect(container.innerHTML).not.toContain('outline-none')

    // 翻页箭支持键盘 focus-visible 显现
    const prevBtn = screen.getByRole('button', { name: '上一条推荐' })
    const nextBtn = screen.getByRole('button', { name: '下一条推荐' })
    expect(prevBtn.className).toContain('focus-visible:opacity-100')
    expect(nextBtn.className).toContain('focus-visible:opacity-100')

    // prefers-reduced-motion 下经过 16 秒不自动轮播
    act(() => {
      vi.advanceTimersByTime(16_000)
    })
    expect(screen.getByRole('heading', { name: '电影 A' })).toBeInTheDocument()
  })

  it('MediaRecommendHeroWidget 清洗 AniList 简介中的 HTML 标签与实体且保留元信息与纯文本标题', () => {
    const { container } = render(
      wrapQuery(
        <MediaRecommendHeroWidget
          items={[
            {
              source: 'anilist',
              title: 'サイバーパンク: エッジランナーズ 2',
              year: '2026',
              type: '电视剧',
              genres: ['Action', 'Drama', 'Sci-Fi'],
              anilist_id: 195515,
              backdrop_path: 'https://s4.anilist.co/banner.jpg',
              overview:
                '<i>Cyberpunk: Edgerunners 2</i> pulls you back into Night City, where lives become entangled to the extreme.<br><br>Fame &amp; survival in &quot;2077&quot;.',
            },
          ]}
          loading={false}
          sourcePath="recommend/anilist_popular_this_season"
          onChangeSource={() => undefined}
        />,
      ),
    )

    expect(screen.getByRole('heading', { name: 'サイバーパンク: エッジランナーズ 2' })).toBeInTheDocument()
    expect(screen.getByText('2026 · 电视剧 · 动作 · 剧情 · 科幻')).toBeInTheDocument()
    expect(
      screen.getByText(
        'Cyberpunk: Edgerunners 2 pulls you back into Night City, where lives become entangled to the extreme. Fame & survival in "2077".',
      ),
    ).toBeInTheDocument()
    expect(container.textContent).not.toContain('<i>')
    expect(container.textContent).not.toContain('</i>')
    expect(container.textContent).not.toContain('<br>')
    expect(container.textContent).not.toContain('&amp;')
  })

  it('P2 诚实化与反套娃：CPU 真实采样窗口、4 张监控图 role=img、Library 中性徽标、Latest 隐私脱敏、NeoWarp 无框 Well 与术语释义', () => {
    const { container } = render(
      wrapQuery(
        <>
          <CpuWidget history={[10, 20, 30]} />
          <MemoryWidget history={[30, 40]} latest={{ memory_usage: 40, process_memory: 1024 ** 2 * 100 }} />
          <NetworkWidget upHistory={[1024, 2048]} downHistory={[4096, 8192]} />
          <WeeklyOverviewWidget counts={[1, 2, 3, 4, 5, 6, 7]} loading={false} />
          <MediaServerLibraryWidget
            loading={false}
            items={[{ id: '1', name: '电影库', server: 'EmbyHome', item_count: 120, image: '/cover.jpg' }]}
          />
          <MediaServerLatestWidget
            loading={false}
            items={[
              { id: 'a', title: '剧集 A', server: 'EmbyA', type: 'tv' },
              { id: 'b', title: '电影 B', server: 'EmbyB', type: 'movie' },
            ]}
          />
          <NeoWarpWidget
            loading={false}
            warp={{
              enabled: false,
              listen_port: 0,
              requests_today: 0,
              redirect_hit_rate: 0,
              preheat_hit_rate: 0,
              avg_latency_ms: 0,
              mediainfo_cached: 0,
              mediainfo_pending: 0,
              ffprobe_blocked_today: 0,
            }}
          />
          <NeoWarpWidget
            loading={false}
            warp={{
              enabled: true,
              listen_port: 8097,
              requests_today: 50,
              redirect_hit_rate: 0.9,
              preheat_hit_rate: 0.7,
              avg_latency_ms: 12,
              mediainfo_cached: 88,
              mediainfo_pending: 3,
              ffprobe_blocked_today: 9,
            }}
          />
        </>,
      ),
    )

    // 1. CPU 诚实采样窗口标注，不再出现误导性的 1m/5m/15m
    expect(screen.getByText('近 12s')).toBeInTheDocument()
    expect(screen.getByText('近 40s')).toBeInTheDocument()
    expect(screen.getByText('近 2m')).toBeInTheDocument()
    expect(screen.queryByText('1m')).toBeNull()
    expect(screen.queryByText('5m')).toBeNull()
    expect(screen.queryByText('15m')).toBeNull()

    // 2. 4 张监控图表全部补齐 role="img" + 摘要 aria-label
    expect(screen.getByRole('img', { name: /CPU 占用趋势图/ })).toBeInTheDocument()
    expect(screen.getByRole('img', { name: /内存占用趋势图/ })).toBeInTheDocument()
    expect(screen.getByRole('img', { name: /网络流量趋势图/ })).toBeInTheDocument()
    expect(screen.getByRole('img', { name: /近 7 天入库趋势图/ })).toBeInTheDocument()

    // 3. LibraryCoverTile 移除 45° 紫色折角，改为水平中性徽标
    const countBadge = screen.getByLabelText('数量 120')
    expect(countBadge.className).not.toContain('rotate-45')
    expect(container.innerHTML).not.toContain('clip-path')

    // 4. MediaServerLatestWidget 命名消歧为「媒体库最近新增」且多服务器分组标题含 mp-privacy
    expect(screen.getByRole('heading', { name: '媒体库最近新增' })).toBeInTheDocument()
    const serverLabels = screen.getAllByText('EmbyA')
    expect(serverLabels.some(el => el.className.includes('mp-privacy'))).toBe(true)

    // 5. NeoWarp 未启用态改用无框 Well (mp-well)，启用态术语带 title 释义
    const inactiveHeading = screen.getByText('302 直链反代尚未启用')
    const wellBox = inactiveHeading.closest('.mp-well')
    expect(wellBox).toBeTruthy()
    expect(screen.getByText(/拦截探针 9/).getAttribute('title')).toContain('ffprobe')
    expect(screen.getByText(/待补全 3/).getAttribute('title')).toContain('MediaInfo')

    // 6. 清理卡片内部残留 lg:col-span-* 与硬编码暗色 rgba 底值
    expect(container.innerHTML).not.toContain('lg:col-span-')
    expect(container.innerHTML).not.toContain('rgba(6,10,17,0.64)')
    expect(container.innerHTML).not.toContain('rgba(12,15,24,0.88)')
  })

  it('后台静默轮询不触发顶栏刷新按钮闪烁，仅手动点击刷新时旋转且文案固定为「刷新」', async () => {
    vi.spyOn(api, 'get').mockImplementation(
      (path: string) =>
        new Promise(resolve => {
          if (path === 'dashboard/cpu') {
            // 模拟仍在进行的后台轮询请求
            setTimeout(() => resolve(12), 200)
            return
          }
          resolve({})
        }),
    )

    render(wrapQuery(<DashboardPage />))
    const refreshBtn = screen.getByRole('button', { name: '刷新仪表板' })

    // 后台静默拉取期间：按钮非 busy、不旋转、文案恒为「刷新」（不切「刷新中」导致顶栏宽度跳动）
    expect(refreshBtn).toHaveAttribute('aria-busy', 'false')
    expect(refreshBtn.textContent?.trim()).toBe('刷新')
    expect(refreshBtn.querySelector('.animate-spin')).toBeNull()

    // 手动点击刷新后才旋转，文案仍保持固定宽度「刷新」
    fireEvent.click(refreshBtn)
    expect(refreshBtn).toHaveAttribute('aria-busy', 'true')
    expect(refreshBtn.textContent?.trim()).toBe('刷新')
    expect(refreshBtn.querySelector('.animate-spin')).not.toBeNull()

    await waitFor(() => {
      expect(refreshBtn).toHaveAttribute('aria-busy', 'false')
    })
  })

  it('MediaRecommendHeroWidget 支持 7 大平台分组选择、单源快切、多源混合勾选与竖图海报优雅适配', async () => {
    const onChangeSources = vi.fn()
    const { rerender } = render(
      wrapQuery(
        <MediaRecommendHeroWidget
          loading={false}
          selectedSourceIds={['discover/bilibili?mtype=bangumi&order=2']}
          onChangeSources={onChangeSources}
          items={[
            {
              title: '凡人修仙传',
              year: '2026',
              type: '电视剧',
              media_id: 'md28223043',
              poster_path: 'https://i0.hdslb.com/bfs/bangumi/fanren.jpg',
              _sourceId: 'discover/bilibili?mtype=bangumi&order=2',
              _sourceLabel: 'B站热门番剧',
              _fallbackSource: 'bilibili',
              _fallbackType: '电视剧',
            },
          ]}
        />,
      ),
    )

    // 1. 仅竖图 poster_path 时渲染右侧高清竖版海报卡 + 走防盗链代理 + 正确构造 B站详情跳转链接（带 title/year）
    expect(screen.getByTestId('hero-poster-card')).toBeInTheDocument()
    const posterImg = screen.getByAltText('凡人修仙传') as HTMLImageElement
    expect(posterImg.src).toContain(encodeURIComponent('https://i0.hdslb.com/bfs/bangumi/fanren.jpg'))
    const detailLink = screen.getByRole('link', { name: '查看 凡人修仙传 详情' })
    expect(detailLink.getAttribute('href')).toContain('/media/bilibili%3Amd28223043?')
    expect(detailLink.getAttribute('href')).toContain('year=2026')

    // 2. 打开分组数据源选择器，确认 7 大平台分组全部呈现
    const triggerBtn = screen.getByRole('button', { name: /选择推荐数据源，当前：B站热门番剧/ })
    fireEvent.click(triggerBtn)
    for (const groupName of ['TheMovieDb', '豆瓣', 'Bangumi', 'AniList', '哔哩哔哩', '腾讯视频', '芒果TV']) {
      expect(screen.getByRole('group', { name: groupName })).toBeInTheDocument()
    }

    // 3. 单源快切模式点击「每日放送」立即切换并关闭浮层
    fireEvent.click(screen.getByRole('button', { name: '每日放送' }))
    expect(onChangeSources).toHaveBeenCalledWith(['recommend/bangumi_calendar'])
    await waitFor(() => {
      expect(screen.queryByRole('group', { name: 'TheMovieDb' })).toBeNull()
    })

    // 4. 多源混合模式勾选第 2 个源，触发标签切换为「混合推荐 · 2 源」并展示来源角标
    rerender(
      wrapQuery(
        <MediaRecommendHeroWidget
          loading={false}
          selectedSourceIds={['recommend/bangumi_calendar']}
          onChangeSources={onChangeSources}
          items={[
            {
              title: '葬送的芙莉莲',
              year: '2026',
              bangumi_id: 400602,
              poster_path: 'https://lain.bgm.tv/frieren.jpg',
              _sourceId: 'recommend/bangumi_calendar',
              _sourceLabel: 'Bangumi 每日放送',
              _fallbackSource: 'bangumi',
              _fallbackType: '电视剧',
            },
          ]}
        />,
      ),
    )

    fireEvent.click(screen.getByRole('button', { name: /选择推荐数据源，当前：Bangumi 每日放送/ }))
    fireEvent.click(screen.getByRole('tab', { name: '多源混合' }))
    fireEvent.click(screen.getByRole('button', { name: '热门趋势' }))
    expect(onChangeSources).toHaveBeenLastCalledWith(['recommend/bangumi_calendar', 'recommend/tmdb_trending'])
    // 多源勾选时弹窗保持开启便于继续多选
    expect(screen.getByRole('group', { name: 'TheMovieDb' })).toBeInTheDocument()

    // 重新渲染为 2 源混合态，验证触发按钮文案与来源徽标
    rerender(
      wrapQuery(
        <MediaRecommendHeroWidget
          loading={false}
          selectedSourceIds={['recommend/bangumi_calendar', 'recommend/tmdb_trending']}
          onChangeSources={onChangeSources}
          items={[
            {
              title: '葬送的芙莉莲',
              year: '2026',
              bangumi_id: 400602,
              poster_path: 'https://lain.bgm.tv/frieren.jpg',
              _sourceId: 'recommend/bangumi_calendar',
              _sourceLabel: 'Bangumi 每日放送',
              _fallbackSource: 'bangumi',
              _fallbackType: '电视剧',
            },
            {
              title: '沙丘 2',
              year: '2024',
              tmdb_id: 693134,
              backdrop_path: '/dune2.jpg',
              _sourceId: 'recommend/tmdb_trending',
              _sourceLabel: '热门趋势',
              _fallbackSource: 'tmdb',
            },
          ]}
        />,
      ),
    )
    expect(screen.getByRole('button', { name: /选择推荐数据源，当前：混合推荐 · 2 源/ })).toBeInTheDocument()
    expect(screen.getByText('Bangumi 每日放送')).toBeInTheDocument()
  })

  it('DashboardPage 推荐媒体支持旧 localStorage 兼容、并行拉取多源去重轮播与持久化保存', async () => {
    // 预设老用户 localStorage 单字符串路径 + 开启推荐媒体卡片
    localStorage.setItem('mp-neo-dashboard-recommend-source', 'recommend/douban_movie_hot')
    useUIStore.getState().setBentoWidgetsVisible(['mediaRecommend'])

    const getSpy = vi.spyOn(api, 'get').mockImplementation((async (url: string, params?: Record<string, unknown>) => {
      if (url === 'recommend/douban_movie_hot') {
        return [
          { title: '好东西', year: '2024', type: '电影', douban_id: '36151692', poster_path: 'https://img.douban.com/a.jpg' },
        ]
      }
      if (url === 'discover/tencentvideo' && params?.mtype === 'tv') {
        return [
          // 与豆瓣同名同年份，测试跨源去重
          { title: '好东西', year: '2024', media_id: 'tx001', poster_path: 'https://v.qq.com/dup.jpg' },
          { title: '庆余年第二季', year: '2024', type: '电视剧', media_id: 'tx002', poster_path: 'https://v.qq.com/qyn2.jpg' },
        ]
      }
      if (url === 'dashboard/downloader') return { download_speed: 0, upload_speed: 0, download_size: 0, upload_size: 0, free_space: 0 }
      if (url === 'dashboard/storage') return { total_storage: 1000, used_storage: 400 }
      if (url === 'storage/usage/u115') return { configured: false }
      if (url === 'cloud/guard') return { state: 'healthy' }
      return []
    }) as any)
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true } as any)

    render(wrapQuery(<DashboardPage />))

    // 1. 平滑恢复旧 localStorage 中的豆瓣热门电影
    expect(await screen.findByRole('heading', { name: '好东西' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /选择推荐数据源，当前：豆瓣热门电影/ })).toBeInTheDocument()

    // 2. 打开菜单切到多源混合，追加勾选腾讯视频「热门电视剧」
    fireEvent.click(screen.getByRole('button', { name: /选择推荐数据源，当前：豆瓣热门电影/ }))
    fireEvent.click(screen.getByRole('tab', { name: '多源混合' }))
    const txGroup = screen.getByRole('group', { name: '腾讯视频' })
    const txTvBtn = Array.from(txGroup.querySelectorAll('button')).find(b => b.textContent?.includes('热门电视剧'))!
    fireEvent.click(txTvBtn)

    // 3. 并行拉取 discover/tencentvideo（透传 AbortSignal）并自动去重，仅产出 2 帧（好东西 + 庆余年第二季）
    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith(
        'discover/tencentvideo',
        expect.objectContaining({ mtype: 'tv', sort: '75', exclude_short_drama: true }),
        expect.objectContaining({ signal: expect.any(AbortSignal) }),
      )
    })
    expect(screen.getByRole('button', { name: /选择推荐数据源，当前：混合推荐 · 2 源/ })).toBeInTheDocument()

    // 点击「下一条推荐」验证第 2 帧为去重后的「庆余年第二季」且链接指向 tencentvideo
    fireEvent.click(screen.getByRole('button', { name: '下一条推荐' }))
    expect(await screen.findByRole('heading', { name: '庆余年第二季' })).toBeInTheDocument()
    expect(screen.getByRole('link', { name: '查看 庆余年第二季 详情' }).getAttribute('href')).toContain(
      '/media/tencentvideo%3Atx002?',
    )

    // 4. localStorage 与服务端 user/config 均持久化了多源选择
    expect(JSON.parse(localStorage.getItem('mp-neo-dashboard-recommend-source') || '{}')).toEqual({
      mode: 'multi',
      sources: ['recommend/douban_movie_hot', 'discover/tencentvideo?mtype=tv&sort=75'],
    })
    await waitFor(
      () => {
        expect(postSpy).toHaveBeenCalledWith('user/config/DashboardRecommendSources', {
          mode: 'multi',
          sources: ['recommend/douban_movie_hot', 'discover/tencentvideo?mtype=tv&sort=75'],
        })
      },
      { timeout: 1500 },
    )
  })

  it('Issue #33 Review: 350ms 内卸载补发 keepalive 保存、混合空源与 502 错误不误判为空态、移动端海报底图 onError 兜底', async () => {
    // 1. 移动端竖图海报背景 <img> 具备 onError，失败后切换降级背景不留裂图
    const rHero = render(
      wrapQuery(
        <MediaRecommendHeroWidget
          loading={false}
          selectedSourceIds={['discover/bilibili?mtype=bangumi&order=2']}
          onChangeSources={() => undefined}
          items={[
            {
              title: '失败海报测试',
              year: '2026',
              media_id: 'md99',
              poster_path: 'https://i0.hdslb.com/broken.jpg',
              _sourceId: 'discover/bilibili?mtype=bangumi&order=2',
              _sourceLabel: 'B站热门番剧',
              _fallbackSource: 'bilibili',
            },
          ]}
        />,
      ),
    )
    const bgImg = rHero.container.querySelector('img[aria-hidden="true"]') as HTMLImageElement | null
    expect(bgImg).toBeTruthy()
    fireEvent.error(bgImg!)
    await waitFor(() => {
      expect(rHero.container.querySelectorAll('img')).toHaveLength(0)
    })
    rHero.unmount()

    // 2. 切换源后 350ms 内立即卸载，keepalive 补发远端偏好避免下次挂载被旧配置回滚；混合空源 + 502 错误如实展示加载失败
    localStorage.setItem(
      'mp-neo-dashboard-recommend-source',
      JSON.stringify({
        mode: 'multi',
        sources: ['recommend/douban_movie_hot', 'discover/bilibili?mtype=bangumi&order=2'],
      }),
    )
    useUIStore.getState().setBentoWidgetsVisible(['mediaRecommend'])
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'recommend/douban_movie_hot') return []
      if (url === 'discover/bilibili') throw new Error('502 Bad Gateway')
      if (url === 'dashboard/downloader') return { download_speed: 0, upload_speed: 0, download_size: 0, upload_size: 0, free_space: 0 }
      if (url === 'dashboard/storage') return { total_storage: 1000, used_storage: 400 }
      if (url === 'storage/usage/u115') return { configured: false }
      if (url === 'cloud/guard') return { state: 'healthy' }
      return []
    }) as any)
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true } as any)

    const rDash = render(wrapQuery(<DashboardPage />))
    expect(await screen.findByText('推荐媒体加载失败')).toBeInTheDocument()

    // 切到「豆瓣正在热映」并在防抖定时器触发前立即卸载，应通过 keepalive 补发保存
    fireEvent.click(screen.getByRole('button', { name: /选择推荐数据源，当前：混合推荐 · 2 源/ }))
    fireEvent.click(screen.getByRole('tab', { name: '单源快切' }))
    fireEvent.click(screen.getByRole('button', { name: '正在热映' }))
    rDash.unmount()

    expect(postSpy).toHaveBeenCalledWith(
      'user/config/DashboardRecommendSources',
      { mode: 'single', sources: ['recommend/douban_showing'] },
      { keepalive: true },
    )
  })

  it('Issue #119: MediaRecommendHeroWidget 支持我的媒体库空态提示、库内徽标、无海报占位、排序切换与点击分流', async () => {
    const onChangeSources = vi.fn()
    const onChangeLibraryOrder = vi.fn()
    const onShuffleLibrary = vi.fn()

    // 1. 尚未配置媒体库目录时，菜单展示清晰空态提示且不崩溃
    const rEmpty = render(
      wrapQuery(
        <MediaRecommendHeroWidget
          loading={false}
          selectedSourceIds={['recommend/tmdb_trending']}
          librarySources={[]}
          onChangeSources={onChangeSources}
          items={[{ title: '在线示例', year: '2026', tmdb_id: 1, backdrop_path: '/demo.jpg' }]}
        />,
      ),
    )
    fireEvent.click(screen.getByRole('button', { name: /选择推荐数据源/ }))
    const emptyLibGroup = screen.getByRole('group', { name: '我的媒体库' })
    expect(emptyLibGroup).toHaveTextContent('暂未配置媒体库目录')
    rEmpty.unmount()

    // 2. 渲染无海报、无 tmdb_id 的本地库条目 + 有 tmdb_id 的本地库条目
    const rLib = render(
      wrapQuery(
        <MediaRecommendHeroWidget
          loading={false}
          selectedSourceIds={['library:AnimeLib']}
          librarySources={[
            { id: 'lib-anime', name: 'AnimeLib', media_type: '电视剧', storage: 'local' },
            { id: 'lib-movie', name: 'MovieLib', media_type: '电影', storage: 'local' },
          ]}
          libraryOrder="recent"
          onChangeSources={onChangeSources}
          onChangeLibraryOrder={onChangeLibraryOrder}
          onShuffleLibrary={onShuffleLibrary}
          items={[
            {
              title: '无海报本地番',
              year: '2025',
              type: '电视剧',
              tmdb_id: 0,
              from_library: true,
              library_name: 'AnimeLib',
              _sourceId: 'library:AnimeLib',
              _sourceLabel: '我的媒体库 · AnimeLib',
              _fallbackSource: 'library',
            },
            {
              title: '有编号本地番',
              year: '2026',
              type: '电视剧',
              tmdb_id: 209867,
              poster_path: '/frieren.jpg',
              from_library: true,
              library_name: 'AnimeLib',
              _sourceId: 'library:AnimeLib',
              _sourceLabel: '我的媒体库 · AnimeLib',
              _fallbackSource: 'library',
            },
          ]}
        />,
      ),
    )

    // 展示「库内 · AnimeLib」徽标与无海报干净占位卡（当前帧不渲染破图 img，仅下一帧预热）
    expect(screen.getByText('库内 · AnimeLib')).toBeInTheDocument()
    expect(screen.getByTestId('hero-library-placeholder')).toBeInTheDocument()
    const currentSlideLayer = rLib.container.querySelector('div[aria-hidden="false"]')
    expect(currentSlideLayer).toBeTruthy()
    expect(currentSlideLayer?.querySelectorAll('img')).toHaveLength(0)

    // 无 tmdb_id 条目点击安全跳整理历史检索，绝非 tmdb:0 死链
    const historyLink = screen.getByRole('link', { name: '查看 无海报本地番 入库记录' })
    expect(historyLink.getAttribute('href')).toBe(`/history?search=${encodeURIComponent('无海报本地番')}`)

    // 切到第 2 帧验证有 tmdb_id 的本地条目跳详情页并带 from_library=1
    fireEvent.click(screen.getByRole('button', { name: '下一条推荐' }))
    const detailLink = screen.getByRole('link', { name: '查看 有编号本地番 详情' })
    expect(detailLink.getAttribute('href')).toContain('/media/tmdb%3A209867?')
    expect(detailLink.getAttribute('href')).toContain('from_library=1')
    expect(detailLink.getAttribute('href')).toContain('library=AnimeLib')

    // 点击「随机漫游」触发排序切换回调
    fireEvent.click(screen.getByRole('button', { name: '随机漫游' }))
    expect(onChangeLibraryOrder).toHaveBeenCalledWith('random')

    // 已在随机模式下再次点击触发换一批
    rLib.rerender(
      wrapQuery(
        <MediaRecommendHeroWidget
          loading={false}
          selectedSourceIds={['library:AnimeLib']}
          librarySources={[{ id: 'lib-anime', name: 'AnimeLib', media_type: '电视剧', storage: 'local' }]}
          libraryOrder="random"
          onChangeSources={onChangeSources}
          onChangeLibraryOrder={onChangeLibraryOrder}
          onShuffleLibrary={onShuffleLibrary}
          items={[
            {
              title: '无海报本地番',
              year: '2025',
              type: '电视剧',
              from_library: true,
              library_name: 'AnimeLib',
              _sourceId: 'library:AnimeLib',
              _fallbackSource: 'library',
            },
          ]}
        />,
      ),
    )
    fireEvent.click(screen.getByRole('button', { name: '随机漫游' }))
    expect(onShuffleLibrary).toHaveBeenCalledTimes(1)
    rLib.unmount()
  })

  it('Issue #119: DashboardPage 动态加载本地媒体库源、支持在线+本地混排及切换 random/recent 请求', async () => {
    useUIStore.getState().setBentoWidgetsVisible(['mediaRecommend'])

    const getSpy = vi.spyOn(api, 'get').mockImplementation((async (url: string, params?: Record<string, unknown>) => {
      if (url === 'recommend/library/sources') {
        return [
          { id: 'lib-anime', name: 'AnimeLib', media_type: '电视剧', storage: 'local' },
          { id: 'lib-movie', name: 'MovieLib', media_type: '电影', storage: 'local' },
        ]
      }
      if (url === 'recommend/tmdb_trending') {
        return [
          { title: '在线趋势片', year: '2026', type: '电影', tmdb_id: 9001, backdrop_path: '/trend.jpg' },
        ]
      }
      if (url === 'recommend/library') {
        return [
          {
            title: params?.order === 'random' ? '随机命中番剧' : '最近入库番剧',
            year: '2025',
            type: '电视剧',
            tmdb_id: 20555,
            from_library: true,
            library_name: 'AnimeLib',
          },
        ]
      }
      if (url === 'dashboard/downloader') return { download_speed: 0, upload_speed: 0, download_size: 0, upload_size: 0, free_space: 0 }
      if (url === 'dashboard/storage') return { total_storage: 1000, used_storage: 400 }
      if (url === 'storage/usage/u115') return { configured: false }
      if (url === 'cloud/guard') return { state: 'healthy' }
      return []
    }) as any)
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true } as any)

    render(wrapQuery(<DashboardPage />))
    expect(await screen.findByRole('heading', { name: '在线趋势片' })).toBeInTheDocument()

    // 打开菜单切到多源混合，勾选「我的媒体库」中的 AnimeLib
    fireEvent.click(screen.getByRole('button', { name: /选择推荐数据源/ }))
    fireEvent.click(screen.getByRole('tab', { name: '多源混合' }))
    const libGroup = screen.getByRole('group', { name: '我的媒体库' })
    const animeBtn = Array.from(libGroup.querySelectorAll('button')).find(b => b.textContent?.includes('AnimeLib'))!
    fireEvent.click(animeBtn)

    // 验证发出 recommend/library 请求（携带 library=lib-anime 与 order=recent）
    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith(
        'recommend/library',
        expect.objectContaining({ library: 'lib-anime', order: 'recent', count: 20 }),
        expect.objectContaining({ signal: expect.any(AbortSignal) }),
      )
    })

    // 切换本地库排序为「随机漫游」，验证发出 order=random 请求并持久化 library_order
    fireEvent.click(screen.getByRole('button', { name: '随机漫游' }))
    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith(
        'recommend/library',
        expect.objectContaining({ library: 'lib-anime', order: 'random', count: 20 }),
        expect.objectContaining({ signal: expect.any(AbortSignal) }),
      )
    })
    await waitFor(
      () => {
        expect(postSpy).toHaveBeenCalledWith('user/config/DashboardRecommendSources', {
          mode: 'multi',
          sources: ['recommend/tmdb_trending', 'library:AnimeLib'],
          library_order: 'random',
        })
      },
      { timeout: 1500 },
    )
  })

  it('Issue #116: cloud/guard 返回 unconfigured 时不计入异常告警；cookie_expired 与 degraded 正常告警', async () => {
    // 1. unconfigured -> 0 条异常告警，绝不误报「115 通道降级」
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'dashboard/downloader') return { download_speed: 0, upload_speed: 0, download_size: 0, upload_size: 0, free_space: 0 }
      if (url === 'dashboard/storage') return { total_storage: 1000, used_storage: 400 }
      if (url === 'dashboard/statistic') return { movie_count: 10, tv_count: 2, episode_count: 20, user_count: 1 }
      if (url === 'storage/usage/u115') return { configured: false, total: 0, used: 0, available: 0 }
      if (url === 'cloud/guard') {
        return {
          state: 'unconfigured',
          active_channel: 'none',
          has_cookie: false,
          has_openapi: false,
          cookie_expired: false,
          cookie_ready: false,
        }
      }
      if (url === 'cloud/139/status') return { configured: false }
      if (url === 'site/statistic') return []
      if (url === 'mediaproxy/metrics') return { enabled: false }
      if (url === 'history/transfer') return { list: [] }
      return []
    }) as any)

    const r1 = render(wrapQuery(<DashboardPage />))
    expect(await screen.findByText('站点与云盘通道正常')).toBeInTheDocument()
    expect(screen.queryByText('115 通道降级')).toBeNull()
    expect(screen.queryByText('115 Cookie 已过期')).toBeNull()
    r1.unmount()
    vi.restoreAllMocks()

    // 2. cookie_expired=true & state=degraded -> 展示「115 Cookie 已过期」告警
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'dashboard/downloader') return { download_speed: 0, upload_speed: 0, download_size: 0, upload_size: 0, free_space: 0 }
      if (url === 'dashboard/storage') return { total_storage: 1000, used_storage: 400 }
      if (url === 'dashboard/statistic') return { movie_count: 10, tv_count: 2, episode_count: 20, user_count: 1 }
      if (url === 'storage/usage/u115') return { configured: true, has_cookie: true, has_openapi: false, cookie_expired: true }
      if (url === 'cloud/guard') {
        return {
          state: 'degraded',
          active_channel: 'none',
          has_cookie: true,
          has_openapi: false,
          cookie_expired: true,
          cookie_ready: false,
          cookie_auth_error: '登录超时，请重新登录 (errno=990001)',
        }
      }
      if (url === 'cloud/139/status') return { configured: false }
      if (url === 'site/statistic') return []
      if (url === 'mediaproxy/metrics') return { enabled: false }
      if (url === 'history/transfer') return { list: [] }
      return []
    }) as any)

    const r2 = render(wrapQuery(<DashboardPage />))
    expect(await screen.findByText('115 Cookie 已过期')).toBeInTheDocument()
    expect(screen.getByText('1 项')).toBeInTheDocument()
    r2.unmount()
    vi.restoreAllMocks()

    // 3. state=degraded 且非 cookie_expired -> 展示「115 通道降级」告警
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'dashboard/downloader') return { download_speed: 0, upload_speed: 0, download_size: 0, upload_size: 0, free_space: 0 }
      if (url === 'dashboard/storage') return { total_storage: 1000, used_storage: 400 }
      if (url === 'dashboard/statistic') return { movie_count: 10, tv_count: 2, episode_count: 20, user_count: 1 }
      if (url === 'storage/usage/u115') return { configured: true, has_cookie: true, has_openapi: false }
      if (url === 'cloud/guard') {
        return {
          state: 'degraded',
          active_channel: 'none',
          has_cookie: true,
          has_openapi: false,
          cookie_expired: false,
        }
      }
      if (url === 'cloud/139/status') return { configured: false }
      if (url === 'site/statistic') return []
      if (url === 'mediaproxy/metrics') return { enabled: false }
      if (url === 'history/transfer') return { list: [] }
      return []
    }) as any)

    const r3 = render(wrapQuery(<DashboardPage />))
    expect(await screen.findByText('115 通道降级')).toBeInTheDocument()
    r3.unmount()
  })

  it('Issue #116: Cloud115Widget 在 cookie_expired 时准确展示过期提示与重新登录入口', () => {
    render(
      wrapQuery(
        <Cloud115Widget
          loading={false}
          account={{ configured: true, user_name: 'Synthetic115', has_cookie: true, has_openapi: false }}
          guard={{
            state: 'degraded',
            has_cookie: true,
            has_openapi: false,
            cookie_expired: true,
            cookie_auth_error: '登录超时，请重新登录 (errno=990001)',
          }}
        />,
      ),
    )

    expect(screen.getAllByText('Cookie 已过期').length).toBeGreaterThanOrEqual(1)
    expect(screen.getByText('登录超时，请重新登录 (errno=990001)')).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /重新登录/ })).toHaveAttribute('href', '/cloud')
  })

  it('Issue #133: 本地库源带站内媒体服务器代理 backdrop_path 与中文简介时渲染非模糊宽屏背景，代理图失败平滑降级', async () => {
    const proxyBackdrop = '/api/v1/mediaserver/image/item-anime-1?maxWidth=1280&server=MainEmby&tag=bgTag01&type=Backdrop'
    const proxyPoster = '/api/v1/mediaserver/image/item-anime-1?maxWidth=500&server=MainEmby&tag=pTag01&type=Primary'
    const { container } = render(
      wrapQuery(
        <MediaRecommendHeroWidget
          loading={false}
          selectedSourceIds={['library:Anime']}
          librarySources={[{ id: 'lib-anime', name: 'Anime', media_type: '电视剧', storage: 'local' }]}
          libraryOrder="recent"
          onChangeSources={() => undefined}
          items={[
            {
              source: 'library',
              title: '冷门独立番剧',
              year: '2026',
              type: '电视剧',
              tmdb_id: 0,
              backdrop_path: proxyBackdrop,
              poster_path: proxyPoster,
              overview: '库内保留的中文简介文本，不应为空也不被英文覆盖。',
              from_library: true,
              library_name: 'Anime',
              _sourceId: 'library:Anime',
              _sourceLabel: '我的媒体库 · Anime',
              _fallbackSource: 'library',
            },
          ]}
        />,
      ),
    )

    // 1. 站内代理 backdrop_path 走宽屏非模糊分支，直接展示中文简介，不渲染竖版 poster 回退卡
    expect(screen.getByRole('heading', { name: '冷门独立番剧' })).toBeInTheDocument()
    expect(screen.getByText('库内保留的中文简介文本，不应为空也不被英文覆盖。')).toBeInTheDocument()
    expect(screen.queryByTestId('hero-poster-card')).toBeNull()
    const heroImg = screen.getByAltText('冷门独立番剧') as HTMLImageElement
    expect(heroImg.getAttribute('src')).toBe(proxyBackdrop)
    expect(heroImg.className).not.toContain('blur-2xl')

    // 2. 当上游 Backdrop 代理返回 404 时平滑切换到 poster 阶段（展示高清竖版海报卡）
    fireEvent.error(heroImg)
    expect(await screen.findByTestId('hero-poster-card')).toBeInTheDocument()
    const posterImg = screen.getByAltText('冷门独立番剧') as HTMLImageElement
    expect(posterImg.getAttribute('src')).toBe(proxyPoster)

    // 3. 当 poster 代理也失败时平滑降级到本地库干净占位卡，无裂图残留
    fireEvent.error(posterImg)
    expect(await screen.findByTestId('hero-library-placeholder')).toBeInTheDocument()
    expect(container.querySelectorAll('img')).toHaveLength(0)
  })

  it('Phase 4/5：未连接 115（且无移动云盘）且未启用 302 时合并为可关闭单行引导条；非超管首页零管理员请求', async () => {
    vi.spyOn(api, 'get').mockImplementation((async (url: string) => {
      if (url === 'dashboard/downloader') {
        return { download_speed: 0, upload_speed: 0, download_size: 0, upload_size: 0, free_space: 0 }
      }
      if (url === 'dashboard/storage') return { total_storage: 1000, used_storage: 400 }
      if (url === 'dashboard/statistic') return { movie_count: 10, tv_count: 2, episode_count: 20, user_count: 1 }
      if (url === 'storage/usage/u115') return { configured: false }
      if (url === 'storage/usage/u139') return { configured: false }
      if (url === 'cloud/guard') return { state: 'unconfigured' }
      if (url === 'mediaproxy/metrics') return { enabled: false, requests_today: 0, redirect_hit_rate: 0, avg_latency_ms: 0 }
      if (url === 'subscribe/') return []
      if (url === 'subscribe/calendar') return []
      if (url === 'download/') return []
      if (url === 'site/statistic') return []
      if (url === 'history/transfer') return { list: [] }
      return []
    }) as any)

    const r1 = render(wrapQuery(<DashboardPage />))
    const banner = await screen.findByTestId('dashboard-cloud-warp-banner')
    expect(banner).toHaveTextContent('尚未连接网盘与 302 直链反代')
    expect(screen.getByRole('link', { name: /前往云盘 \/ 302 设置/ })).toHaveAttribute('href', '/cloud')
    expect(screen.queryByRole('heading', { name: '115 网盘' })).toBeNull()
    expect(screen.queryByRole('heading', { name: '302 直链反代' })).toBeNull()

    // 点击收起引导条并持久化
    fireEvent.click(screen.getByRole('button', { name: '收起云盘与 302 引导条' }))
    expect(screen.queryByTestId('dashboard-cloud-warp-banner')).toBeNull()
    expect(localStorage.getItem('mp-neo-dashboard-cloud-warp-banner-dismissed')).toBe('1')
    r1.unmount()

    // 非超管普通成员访问仪表板：跳过所有 RequireAdmin 接口，仅保留普通用户接口
    vi.restoreAllMocks()
    localStorage.clear()
    useAuthStore.setState({
      token: 'normal-tok',
      user: { id: 2, name: 'member', nickname: '普通成员', is_superuser: false },
      hydrated: true,
    })
    const memberGetSpy = vi.spyOn(api, 'get').mockResolvedValue([] as any)
    render(wrapQuery(<DashboardPage />))
    expect(await screen.findByRole('heading', { name: '仪表板' })).toBeInTheDocument()
    await waitFor(() => {
      expect(memberGetSpy).toHaveBeenCalledWith('subscribe/')
    })
    const calledUrls = memberGetSpy.mock.calls.map(([u]) => String(u))
    for (const adminPath of [
      'dashboard/storage',
      'dashboard/statistic',
      'dashboard/downloader',
      'storage/usage/u115',
      'storage/usage/u139',
      'cloud/guard',
      'mediaproxy/metrics',
      'download/',
      'site/statistic',
      'history/transfer',
      'dashboard/schedule',
    ]) {
      expect(calledUrls).not.toContain(adminPath)
    }
  })
})
