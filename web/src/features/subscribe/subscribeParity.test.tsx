import React from 'react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { toast } from '@/design-system'
import { api } from '@/lib/api/client'
import type { SiteItem, SubscribeItem } from '@/lib/api/types'
import BroadcastCalendarPage from '@/features/calendar/BroadcastCalendarPage'
import SubscribePage from './SubscribePage'
import { SubscribeCard } from './SubscribeCard'
import { SubscribeFormDialog } from './SubscribeFormDialog'
import { SubscribeVersionsDialog } from './SubscribeVersionsDialog'
import { SubscribeFilesDialog } from './SubscribeFilesDialog'
import { SubscribeDecisionDialog } from './SubscribeDecisionDialog'
import { useAuthStore } from '@/stores/authStore'

function renderWithProviders(ui: React.ReactElement) {
  const qc = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
  return render(
    <QueryClientProvider client={qc}>
      <MemoryRouter>{ui}</MemoryRouter>
    </QueryClientProvider>,
  )
}

beforeEach(() => {
  useAuthStore.setState({
    token: 'tok-parity-admin',
    hydrated: true,
    user: { id: 1, name: 'admin', is_active: true, is_superuser: true },
  })
})

afterEach(() => {
  cleanup()
  vi.restoreAllMocks()
  useAuthStore.setState({ token: null, user: null, hydrated: false })
})

describe('老 Neo 订阅卡片点击行为 & 编辑弹窗布局对标回归测试', () => {
  const mockSub: SubscribeItem = {
    id: 201,
    name: '葬送的芙莉莲',
    year: '2023',
    type: '电视剧',
    tmdbid: 209867,
    season: 1,
    total_episode: 28,
    completed_episodes: [1, 2],
    lack_episode: 26,
    state: 'R',
    episode_groups_hint: [
      { id: 'eg-bd', name: 'BD 完整季', group_count: 1, episode_count: 28 },
      { id: 'eg-abs', name: '绝对集数', group_count: 1, episode_count: 28 },
    ],
    decision_summary: {
      rounds: [
        {
          round_id: 'r1',
          trigger: 'manual',
          timestamp: '2026-04-30T10:00:00Z',
          total_found: 2,
          selected_count: 1,
          rejected_l1_count: 1,
          rejected_blacklist_count: 0,
          covered_inflight_count: 0,
          covered_existing_count: 0,
          delta_insufficient_count: 0,
          folded_by_season_pack_count: 0,
          candidates: [],
        },
      ],
    },
  }

  const manySites: SiteItem[] = Array.from({ length: 27 }, (_, idx) => ({
    id: idx + 1,
    name: `站点-${idx + 1}`,
    domain: `site${idx + 1}.example.com`,
    url: `https://site${idx + 1}.example.com`,
    is_active: idx < 25,
  }))

  it('点击订阅卡片主体直接打开「编辑订阅」弹窗，点击底部「决策追踪卡 (N)」打开决策抽屉', async () => {
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return [mockSub]
      if (path === 'subscribe/calendar') return []
      if (path === 'site/') return manySites
      if (path === 'system/setting/RssSites') return { success: true, data: { value: [1, 2, 3] } }
      return []
    })

    renderWithProviders(<SubscribePage />)
    const titleEl = await screen.findByText('葬送的芙莉莲')

    // 点击卡片主体 → 直接弹出「编辑订阅」弹窗
    fireEvent.click(titleEl)
    expect(await screen.findByText('编辑订阅')).toBeInTheDocument()
    // 绝不打开决策抽屉
    expect(screen.queryByText(/决策记录 ·/)).not.toBeInTheDocument()

    // 关闭编辑弹窗
    fireEvent.click(screen.getByRole('button', { name: '取消' }))
    await waitFor(() => {
      expect(screen.queryByText('编辑订阅')).not.toBeInTheDocument()
    })

    // 点击底部紧凑决策按钮「决策 (1)」→ 打开决策抽屉且不触发编辑弹窗
    const decisionBtn = screen.getByTitle('查看决策追踪卡 (1)')
    expect(decisionBtn).toHaveTextContent('决策 (1)')
    fireEvent.click(decisionBtn)
    expect(await screen.findByText('决策记录 · 葬送的芙莉莲')).toBeInTheDocument()
    expect(screen.queryByRole('heading', { name: '编辑订阅' })).not.toBeInTheDocument()
  })

  it('编辑弹窗：基本 Tab 无大横幅、订阅站点采用紧凑下拉并遵循 RssSites、目标存储默认留空', async () => {
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'site/') return manySites
      if (path === 'system/setting/RssSites') return { success: true, data: { value: [1, 2, 3] } }
      if (path === 'download/clients') return [{ name: 'qBittorrent', type: 'qbittorrent' }]
      if (path === 'system/setting/Directories') {
        return { success: true, data: { value: [{ name: '剧集', download_path: '/downloads/tv' }] } }
      }
      if (path === 'system/setting/StructuredFilterProfiles') return { success: true, data: { value: [] } }
      return []
    })
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({ success: true })

    renderWithProviders(<SubscribeFormDialog open onOpenChange={vi.fn()} subscribe={mockSub} />)

    // 编辑模式基本 Tab 顶部绝不渲染紫色大块「检测到多剧集组」横幅
    expect(screen.queryByText(/检测到多剧集组/)).not.toBeInTheDocument()

    // 27 个站点绝不平铺在表单内；展示一行清爽提示遵循 RssSites（3 站）
    expect(await screen.findByText('留空遵循系统订阅站点配置（已配 3 站）')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '站点-20' })).not.toBeInTheDocument()

    // 点击紧凑多选下拉选择器展开浮层，优先列出 RssSites 的 3 站，且可展开其他站点并勾选
    fireEvent.click(screen.getByRole('combobox', { name: '选择订阅站点' }))
    expect(await screen.findByText('系统已配置订阅站点（3）')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '站点-1' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /站点-10/ })).not.toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: /显示其他站点（\+24）/ }))
    expect(await screen.findByRole('button', { name: /站点-10/ })).toBeInTheDocument()

    // 勾选站点-1 后行内显示可叉掉 Chip
    fireEvent.click(screen.getByRole('button', { name: '站点-1' }))
    fireEvent.click(screen.getByRole('button', { name: '完成' }))
    expect(screen.getByRole('button', { name: '移除 站点-1' })).toBeInTheDocument()

    // 目标存储已迁入「基本」Tab 与保存路径同组并排，默认留空
    expect(screen.getByText('留空自动匹配目录规则')).toBeInTheDocument()

    // 切到「高级」Tab，可见「剧集组」标签与下拉框
    fireEvent.click(screen.getByRole('tab', { name: /高级/ }))
    expect(screen.getByText('剧集组', { selector: 'label' })).toBeInTheDocument()
    expect(screen.getByText('默认播出季')).toBeInTheDocument()

    // 保存提交时 target_storage 默认留空，编辑态空串显式传 "" 以供后端清空掩码识别
    fireEvent.click(screen.getByRole('button', { name: '保存修改' }))
    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledTimes(1)
    })
    const [, payload] = putSpy.mock.calls[0] as [string, Record<string, unknown>]
    expect(payload.sites).toEqual([1])
    expect(payload.target_storage).toBe('')
    expect(payload.keyword).toBe('')
    expect(payload.save_path).toBe('')
  })

  it('编辑弹窗保存返回 { success: false } 时弹出 toast.error 且不关闭弹窗', async () => {
    vi.spyOn(api, 'get').mockResolvedValue([])
    vi.spyOn(api, 'put').mockResolvedValue({ success: false, message: '订阅规则校验失败' })
    const errSpy = vi.spyOn(toast, 'error')
    const okSpy = vi.spyOn(toast, 'success')
    const onOpenChange = vi.fn()

    renderWithProviders(<SubscribeFormDialog open onOpenChange={onOpenChange} subscribe={mockSub} />)
    fireEvent.click(screen.getByRole('button', { name: '保存修改' }))

    await waitFor(() => {
      expect(errSpy).toHaveBeenCalledWith('订阅规则校验失败')
    })
    expect(okSpy).not.toHaveBeenCalled()
    expect(onOpenChange).not.toHaveBeenCalledWith(false)
  })

  it('SubscribePage 暂停订阅返回 { success: false } 时拦截假成功并弹 toast.error', async () => {
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return [mockSub]
      if (path === 'subscribe/calendar') return []
      return []
    })
    vi.spyOn(api, 'put').mockResolvedValue({ success: false, message: '无权修改该订阅状态' })
    const errSpy = vi.spyOn(toast, 'error')
    const okSpy = vi.spyOn(toast, 'success')

    renderWithProviders(<SubscribePage />)
    expect(await screen.findByText('葬送的芙莉莲')).toBeInTheDocument()
    fireEvent.click(screen.getByTitle('暂停订阅'))

    await waitFor(() => {
      expect(errSpy).toHaveBeenCalledWith('无权修改该订阅状态')
    })
    expect(okSpy).not.toHaveBeenCalled()
  })
})

describe('前端组 B 1:1 复刻订阅能力：可视化多版本、订阅文件、强制重搜、默认规则、拖拽排序与零 window.confirm', () => {
  const multiVersionSub: SubscribeItem = {
    id: 301,
    name: '葬送的芙莉莲',
    year: '2023',
    type: '电视剧',
    tmdbid: 209867,
    season: 1,
    total_episode: 28,
    completed_episodes: [1, 2],
    lack_episode: 26,
    state: 'R',
    version_rules: [
      {
        version_id: 'v-1080',
        name: '1080p 追番版',
        enabled: true,
        release_group: 'ANi',
        filter_groups: ['1080p WEB-DL'],
      },
      {
        version_id: 'v-4k',
        name: '4K 洗版收藏',
        enabled: true,
        filter_groups: ['4K Remux'],
      },
    ],
    version_progress: {
      'v-1080': { completed_episodes: [1, 2], lack_episode: 26 },
      'v-4k': { completed_episodes: [], lack_episode: 28 },
    },
  }

  it('SubscribeVersionsDialog 可视化展示多版本卡片，支持独立启停、应用内确认删除（零 window.confirm）与跳决策追踪卡', async () => {
    const confirmSpy = vi.spyOn(window, 'confirm').mockImplementation(() => true)
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({ success: true })
    const onOpenDecision = vi.fn()

    renderWithProviders(
      <SubscribeVersionsDialog
        open
        onOpenChange={vi.fn()}
        subscribe={multiVersionSub}
        onEditVersion={vi.fn()}
        onAddVersion={vi.fn()}
        onOpenDecision={onOpenDecision}
      />,
    )

    expect(await screen.findByText('1080p 追番版')).toBeInTheDocument()
    expect(screen.getByText('4K 洗版收藏')).toBeInTheDocument()

    // 独立启停第一个版本
    fireEvent.click(screen.getByRole('button', { name: '停用 1080p 追番版' }))
    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledWith(
        'subscribe/',
        expect.objectContaining({
          id: 301,
          version_rules: expect.arrayContaining([
            expect.objectContaining({ version_id: 'v-1080', enabled: false }),
          ]),
        }),
      )
    })

    // 删除第二个版本走应用内二次确认弹窗，不调用 window.confirm
    const delBtns = screen.getAllByTitle('删除版本')
    fireEvent.click(delBtns[1])
    expect(await screen.findByText('确认删除版本')).toBeInTheDocument()
    const confirmDeleteBtns = screen.getAllByRole('button', { name: '删除版本' })
    fireEvent.click(confirmDeleteBtns[confirmDeleteBtns.length - 1])
    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledTimes(2)
    })
    expect(confirmSpy).not.toHaveBeenCalled()

    // 点击底部「决策追踪卡」回调
    fireEvent.click(screen.getByRole('button', { name: '决策追踪卡' }))
    expect(onOpenDecision).toHaveBeenCalled()
  })

  it('SubscribeFilesDialog 调 GET subscribe/files/{id} 展示已入库/下载目录/缺集统计与逐集明细', async () => {
    const getSpy = vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/files/301') {
        return {
          subscribe: multiVersionSub,
          episodes: {
            1: {
              title: '冒险的终点',
              library: [
                { storage: 'local', server_type: 'emby', file_path: '/media/Frieren/S01E01.mkv' },
                { storage: 'alipan', server_type: 'jellyfin', file_path: '/alipan/Frieren/S01E01.mkv' },
              ],
              download: [{ storage: 'local', file_path: '/dl/Frieren.S01E01.mkv' }],
            },
            2: {
              title: '不必是魔法也无妨',
              library: [],
              download: [],
            },
          },
          summary: {
            total_episodes: 2,
            library_count: 1,
            downloaded_count: 1,
            missing_count: 1,
            missing_episodes: [2],
          },
        }
      }
      return []
    })

    renderWithProviders(
      <SubscribeFilesDialog open onOpenChange={vi.fn()} subscribe={multiVersionSub} />,
    )

    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith('subscribe/files/301')
    })
    expect((await screen.findAllByText(/冒险的终点/)).length).toBeGreaterThan(0)
    expect(screen.getByText('/media/Frieren/S01E01.mkv')).toBeInTheDocument()
    expect(screen.getByText('本地存储')).toBeInTheDocument()
    expect(screen.getByText('阿里云盘')).toBeInTheDocument()
    expect(screen.getByText('Emby')).toBeInTheDocument()
    expect(screen.getByText('Jellyfin')).toBeInTheDocument()
    expect(screen.queryByText(/^local$/)).not.toBeInTheDocument()
    expect(screen.queryByText(/^alipan$/)).not.toBeInTheDocument()
    expect(screen.getAllByText(/缺集|缺失/).length).toBeGreaterThan(0)
  })

  it('SubscribeFormDialog 多版本 Tab 提供可视化多版本卡片表单（支持复制版本、浏览目录，不暴露原始 JSON）', async () => {
    vi.spyOn(api, 'get').mockResolvedValue([])
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({ success: true })

    renderWithProviders(
      <SubscribeFormDialog open onOpenChange={vi.fn()} subscribe={multiVersionSub} />,
    )

    fireEvent.click(screen.getByRole('tab', { name: /多版本/ }))
    // 可视化版本规则卡片默认直接展示，不展示多余的原始 JSON 排查入口
    expect(await screen.findByDisplayValue('1080p 追番版')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /查看原始 JSON/ })).not.toBeInTheDocument()

    // 新增与复制可视化版本规则卡片
    fireEvent.click(screen.getByRole('button', { name: '新增版本' }))
    expect(await screen.findByDisplayValue('版本 3')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '复制版本 1080p 追番版' }))
    expect(await screen.findByDisplayValue('1080p 追番版 副本')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: '保存修改' }))
    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledWith(
        'subscribe/',
        expect.objectContaining({
          id: 301,
          version_rules: expect.arrayContaining([
            expect.objectContaining({ name: '版本 3' }),
            expect.objectContaining({ name: '1080p 追番版 副本' }),
          ]),
        }),
      )
    })
  })

  it('SubscribePage 顶栏支持「默认订阅规则」配置保存与拖拽排序保存 user/config/SubscribeTvOrder，且卡片菜单支持强制重搜与零 window.confirm 删除', async () => {
    const confirmSpy = vi.spyOn(window, 'confirm').mockImplementation(() => true)
    const sub2: SubscribeItem = {
      id: 302,
      name: '进击的巨人',
      year: '2013',
      type: '电视剧',
      tmdbid: 1429,
      season: 1,
      total_episode: 25,
      completed_episodes: [1],
      lack_episode: 24,
      state: 'R',
    }

    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return [multiVersionSub, sub2]
      if (path === 'subscribe/calendar') return []
      if (path === 'user/config/SubscribeTvOrder') return { success: true, data: { value: [] } }
      if (path === 'system/setting/DefaultTvSubscribeConfig') {
        return { success: true, data: { value: { include: '简体', best_version: true } } }
      }
      return []
    })
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true })
    const deleteSpy = vi.spyOn(api, 'delete').mockResolvedValue({ success: true })

    renderWithProviders(<SubscribePage />)
    expect(await screen.findByText('葬送的芙莉莲')).toBeInTheDocument()
    expect(screen.getByText('进击的巨人')).toBeInTheDocument()

    // 1. 顶栏「更多」菜单 ->「默认订阅规则」打开模板配置弹窗并保存 DefaultTvSubscribeConfig
    fireEvent.keyDown(screen.getByRole('button', { name: '订阅工具菜单' }), { key: 'Enter' })
    fireEvent.click(await screen.findByRole('menuitem', { name: /默认订阅规则/ }))
    expect(await screen.findByText('默认电视剧订阅规则')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('tab', { name: /高级/ }))
    expect(await screen.findByDisplayValue('简体')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '保存默认规则' }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith(
        'system/setting/DefaultTvSubscribeConfig',
        expect.objectContaining({ include: '简体', best_version: true }),
      )
    })

    // 2. 从「更多」菜单开启拖拽排序模式，拖放后立即以老 Neo 兼容格式 [{ id }] 写回 SubscribeTvOrder
    // 拖放前卡片顺序：[301, 302]；拖放后顺序：[302, 301]
    fireEvent.keyDown(screen.getByRole('button', { name: '订阅工具菜单' }), { key: 'Enter' })
    fireEvent.click(await screen.findByRole('menuitem', { name: /^排序$/ }))
    const cards = document.querySelectorAll('[draggable="true"]')
    expect(cards.length).toBe(2)
    fireEvent.dragStart(cards[0])
    fireEvent.dragOver(cards[1])
    fireEvent.drop(cards[1])
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('user/config/SubscribeTvOrder', [{ id: 302 }, { id: 301 }])
    })
    fireEvent.click(screen.getAllByRole('button', { name: '完成排序' })[0])

    // 3. 卡片三点菜单（已拍平一级分组）直接点「强制重新搜索」调 POST subscribe/301/force-search（301 此时位于第 2 张卡片）
    const menuTriggers = screen.getAllByRole('button', { name: '更多操作' })
    fireEvent.keyDown(menuTriggers[1], { key: 'Enter' })
    fireEvent.click(await screen.findByRole('menuitem', { name: /强制重新搜索/ }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('subscribe/301/force-search')
    })

    // 4. 点击卡片底部多版本徽标直达 SubscribeVersionsDialog
    fireEvent.click(screen.getByRole('button', { name: '0 / 2' }))
    expect(await screen.findByText('订阅多版本管理')).toBeInTheDocument()
    fireEvent.keyDown(document.activeElement || document.body, { key: 'Escape' })
    await waitFor(() => {
      expect(screen.queryByText('订阅多版本管理')).not.toBeInTheDocument()
    })

    // 5. 取消订阅（经由编辑弹窗「取消订阅」）使用应用内二次确认弹窗，零 window.confirm
    fireEvent.click(screen.getByText('葬送的芙莉莲'))
    expect(await screen.findByText('编辑订阅')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '取消订阅' }))
    const confirmDialog = await screen.findByRole('alertdialog')
    expect(within(confirmDialog).getByRole('heading', { name: '确认取消订阅' })).toBeInTheDocument()
    fireEvent.click(within(confirmDialog).getByRole('button', { name: '取消订阅' }))
    await waitFor(() => {
      expect(deleteSpy).toHaveBeenCalledWith('subscribe/301')
    })
    expect(confirmSpy).not.toHaveBeenCalled()
  })

  it('SubscribePage 与 SubscribeFormDialog 不再暴露单字母状态码与内部配置键名，且空态链接不非法嵌套 <button>', async () => {
    vi.spyOn(api, 'get').mockResolvedValue([])
    renderWithProviders(<SubscribePage />)

    // 空态下「前往探索」为 <a> 元素，不嵌套 <button>
    const discoverLink = await screen.findByRole('link', { name: '前往探索' })
    expect(discoverLink.querySelector('button')).toBeNull()

    // 打开筛选弹窗：状态选项统一为「订阅中」且不暴露 (R)/(H)/(S)/(P)
    fireEvent.click(screen.getByRole('button', { name: /筛选/ }))
    expect(await screen.findByRole('button', { name: '订阅中' })).toBeInTheDocument()
    expect(screen.queryByText(/运行中 \(R\)/)).not.toBeInTheDocument()
    expect(screen.queryByText(/订阅中 \(R\)/)).not.toBeInTheDocument()
    expect(screen.queryByText(/待机洗版 \(H\)/)).not.toBeInTheDocument()

    // 从「更多」菜单开启排序模式：提示条不暴露 SubscribeTvOrder
    fireEvent.keyDown(screen.getByRole('button', { name: '订阅工具菜单' }), { key: 'Enter' })
    fireEvent.click(await screen.findByRole('menuitem', { name: /^排序$/ }))
    expect(screen.queryByText(/SubscribeTvOrder/)).not.toBeInTheDocument()

    // 从「更多」菜单打开默认订阅规则弹窗：副标题不暴露 DefaultTvSubscribeConfig，开关描述不暴露 H 态
    fireEvent.keyDown(screen.getByRole('button', { name: '订阅工具菜单' }), { key: 'Enter' })
    fireEvent.click(await screen.findByRole('menuitem', { name: /默认订阅规则/ }))
    expect(await screen.findByText('默认电视剧订阅规则')).toBeInTheDocument()
    expect(screen.queryByText(/DefaultTvSubscribeConfig/)).not.toBeInTheDocument()
    expect(screen.queryByText(/H 态/)).not.toBeInTheDocument()
  })

  it('订阅列表卡片严格固定等高（auto-rows-fr + h-[142px]）且进度与紧凑决策按钮零遮挡', async () => {
    const richSub: SubscribeItem = {
      ...multiVersionSub,
      id: 401,
      name: '超长番剧名称用于验证两行截断与底部严格不遮挡测试第一季',
      total_episode: 300,
      completed_episodes: Array.from({ length: 76 }, (_, i) => i + 1),
      lack_episode: 224,
      in_flight_episodes: [77, 78],
      best_version: true,
      countdown_days: 2,
      username: 'admin',
      last_update: '2026-12-10T10:00:00Z',
      decision_summary: {
        rounds: Array.from({ length: 5 }, (_, idx) => ({
          round_id: `r-${idx}`,
          trigger: 'manual',
          timestamp: `2026-12-10T0${idx}:00:00Z`,
          total_found: 3,
          selected_count: 1,
          rejected_l1_count: 0,
          rejected_blacklist_count: 0,
          covered_inflight_count: 0,
          covered_existing_count: 0,
          delta_insufficient_count: 0,
          folded_by_season_pack_count: 0,
          candidates: [],
        })),
      },
    }
    const simpleSub: SubscribeItem = {
      id: 402,
      name: '短片名',
      year: '2025',
      type: '电视剧',
      tmdbid: 99999,
      season: 1,
      total_episode: 12,
      completed_episodes: [1, 2, 3],
      lack_episode: 9,
      state: 'R',
      username: 'admin',
    }

    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return [richSub, simpleSub]
      if (path === 'subscribe/calendar') return []
      return []
    })

    const { container } = renderWithProviders(<SubscribePage />)
    expect(await screen.findByText('短片名')).toBeInTheDocument()

    // 网格具备 auto-rows-fr，每张桌面卡片均采用语义 <article data-sub-card="true">（消除嵌套按钮）并锁定 h-[142px] 紧凑等高
    const gridEl = container.querySelector('.grid.auto-rows-fr')
    expect(gridEl).toBeTruthy()
    const cardEls = container.querySelectorAll('article[data-sub-card="true"].h-\\[142px\\]')
    expect(cardEls.length).toBe(2)

    // 进度文本精简去除「已完成」与卡内多余「订阅中」+ 防换行 + 紧凑决策按钮 (5) + 底栏元信息行包含在途与多版本
    const progressEl = screen.getByText('76 / 300')
    expect(progressEl.closest('span')?.className).toContain('whitespace-nowrap')
    expect(screen.queryByText(/已完成\s*76/)).not.toBeInTheDocument()
    expect(cardEls[0].textContent).not.toContain('订阅中')
    const decisionBtn = screen.getByTitle('查看决策追踪卡 (5)')
    expect(decisionBtn).toHaveTextContent('决策 (5)')
    expect(screen.getByText(/在途 E77–E78/)).toBeInTheDocument()
  })

  it('独立播出日历页 (/calendar)：极简 7 天真实排期（连更跨天 + 同日多集合并 + 单集标题 + 点击编辑且无旧日历启停选项）', async () => {
    const now = new Date()
    const fmtDate = (d: Date) =>
      `${d.getFullYear()}-${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')}`
    const todayStr = fmtDate(now)
    const tomorrow = new Date(now.getFullYear(), now.getMonth(), now.getDate() + 1)
    const tomorrowStr = fmtDate(tomorrow)

    const todaySub: SubscribeItem = {
      id: 501,
      name: '日更连播番',
      year: '2026',
      type: '电视剧',
      tmdbid: 50101,
      season: 1,
      poster: 'https://img.example/today.jpg',
      total_episode: 24,
      completed_episodes: [1, 2, 3, 4],
      lack_episode: 20,
      in_flight_episodes: [5],
      state: 'R',
    }
    const weeklySub: SubscribeItem = {
      id: 502,
      name: '周更独播剧',
      year: '2026',
      type: '电视剧',
      tmdbid: 50202,
      season: 2,
      total_episode: 12,
      completed_episodes: [1, 2],
      lack_episode: 10,
      state: 'R',
    }
    const unscheduledSub: SubscribeItem = {
      id: 503,
      name: '近期无排期剧',
      year: '2024',
      type: '电视剧',
      tmdbid: 50303,
      season: 1,
      total_episode: 12,
      completed_episodes: Array.from({ length: 12 }, (_, i) => i + 1),
      lack_episode: 0,
      state: 'H',
    }

    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return [todaySub, weeklySub, unscheduledSub]
      if (path === 'subscribe/calendar') {
        return [
          {
            subscribe_id: 501,
            name: '日更连播番',
            season: 1,
            poster: 'https://img.example/today.jpg',
            state: 'R',
            episodes: [
              { date: todayStr, season: 1, episode: 5, name: '暗涌' },
              { date: todayStr, season: 1, episode: 6, name: '破局' },
              { date: tomorrowStr, season: 1, episode: 7, name: '第 7 集' }, // 占位名应自动隐藏
            ],
          },
          {
            subscribe_id: 502,
            name: '周更独播剧',
            season: 2,
            state: 'R',
            episodes: [{ date: tomorrowStr, season: 2, episode: 8, name: '孤星' }],
          },
          {
            subscribe_id: 503,
            name: '近期无排期剧',
            season: 1,
            state: 'H',
            episodes: [],
          },
        ]
      }
      return []
    })

    renderWithProviders(<BroadcastCalendarPage />)
    expect((await screen.findAllByText('日更连播番')).length).toBe(2)

    // 7 天连续周历日期胶囊高亮「今天」与「明天」
    expect(screen.getByRole('tab', { name: /今天/ })).toBeInTheDocument()
    expect(screen.getByRole('tab', { name: /明天/ })).toBeInTheDocument()

    // 同日多集合并 S01E05-E06，连更次日 S01E07，单集名展示且自动过滤「第 7 集」占位名
    expect(screen.getByText('S01E05-E06')).toBeInTheDocument()
    expect(screen.getByText('暗涌 / 破局')).toBeInTheDocument()
    expect(screen.getByText('S01E07')).toBeInTheDocument()
    expect(screen.queryByText('第 7 集')).not.toBeInTheDocument()
    expect(screen.getByText('S02E08')).toBeInTheDocument()
    expect(screen.getByText('孤星')).toBeInTheDocument()
    expect(screen.getAllByAltText('日更连播番').length).toBe(2)

    // 极简化验证：无未定档折叠、无进度条统计、无决策卡按钮、无在途下载、无近期无排期剧
    expect(screen.queryByText('近期无排期剧')).not.toBeInTheDocument()
    expect(screen.queryByText(/未定档/)).not.toBeInTheDocument()
    expect(screen.queryByText(/持续追更/)).not.toBeInTheDocument()
    expect(screen.queryByText(/下载中/)).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /决策/ })).not.toBeInTheDocument()

    // 卡片主体点击直达影视详情页，角落「更多操作」菜单打开「编辑订阅」弹窗且不再存在「提前更新 / 超前点播」开关
    const cardLink = screen.getByRole('link', { name: '周更独播剧' })
    expect(cardLink.getAttribute('href')).toContain('/media/tmdb:50202')
    const moreBtn = screen.getByRole('button', { name: '更多操作：周更独播剧' })
    fireEvent.keyDown(moreBtn, { key: 'Enter' })
    fireEvent.click(await screen.findByRole('menuitem', { name: '编辑订阅' }))
    expect(await screen.findByRole('heading', { name: '编辑订阅' })).toBeInTheDocument()
    expect(screen.queryByText(/提前更新/)).not.toBeInTheDocument()
  })

  it('电影订阅页不请求 subscribe/calendar 且旧 ?tab=calendar 自动跳至 /calendar；未来 7 天无排期展示极简空态', async () => {
    const movieSub: SubscribeItem = {
      id: 601,
      name: '星际穿越',
      year: '2014',
      type: '电影',
      tmdbid: 157336,
      state: 'R',
    }
    const getSpy = vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return [movieSub]
      return []
    })

    renderWithProviders(<SubscribePage defaultMediaType="movie" />)
    expect(await screen.findByText('星际穿越')).toBeInTheDocument()
    expect(screen.queryByRole('tab', { name: /播出日历/ })).not.toBeInTheDocument()
    expect(getSpy).not.toHaveBeenCalledWith('subscribe/calendar')

    // 验证桌面卡片使用主题自适应 CSS 变量而非硬编码黑底
    const cardEl = screen.getByText('星际穿越').closest('[data-sub-card="true"]')
    expect(cardEl?.className).toContain('bg-[var(--sub-card-bg)]')
    expect(cardEl?.className).not.toContain('bg-[#17181c]')

    cleanup()

    // 旧链接 /subscribe/tv?tab=calendar 自动重定向到 /calendar
    const qcRedirect = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qcRedirect}>
        <MemoryRouter initialEntries={['/subscribe/tv?tab=calendar']}>
          <Routes>
            <Route path="/subscribe/tv" element={<SubscribePage defaultMediaType="tv" />} />
            <Route path="/calendar" element={<div>已跳转至独立播出日历</div>} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    )
    expect(await screen.findByText('已跳转至独立播出日历')).toBeInTheDocument()

    cleanup()

    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return []
      if (path === 'subscribe/calendar') return []
      return []
    })

    renderWithProviders(<BroadcastCalendarPage />)
    expect(await screen.findByText('未来 7 天暂无更新排期')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /未定档 \/ 待映/ })).not.toBeInTheDocument()
  })

  it('SubscribeFormDialog 脏态关闭弹出放弃确认，且非法正则实时报错并阻止提交', async () => {
    vi.spyOn(api, 'get').mockResolvedValue([])
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({ success: true })
    const onOpenChange = vi.fn()

    renderWithProviders(<SubscribeFormDialog open onOpenChange={onOpenChange} subscribe={multiVersionSub} />)

    // 切到「高级」输入非法正则，实时展示 alert 报错并阻止提交
    fireEvent.click(screen.getByRole('tab', { name: /高级/ }))
    const includeInput = await screen.findByLabelText(/包含（支持正则）/)
    fireEvent.change(includeInput, { target: { value: '[未闭合正则' } })
    expect(await screen.findByRole('alert')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: '保存修改' }))
    expect(putSpy).not.toHaveBeenCalled()

    // 脏态下点「取消」被拦截并弹出「放弃未保存的修改？」二次确认
    fireEvent.click(screen.getByRole('button', { name: '取消' }))
    expect(await screen.findByText('放弃未保存的修改？')).toBeInTheDocument()
    expect(onOpenChange).not.toHaveBeenCalledWith(false)

    fireEvent.click(screen.getByRole('button', { name: '放弃修改' }))
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })

  it('SubscribeFilesDialog 手动点击 0 文件的「媒体库」Tab 不再被自动弹回「下载目录」', async () => {
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/files/301') {
        return {
          subscribe: multiVersionSub,
          episodes: {
            1: {
              title: '仅在下载目录',
              library: [],
              download: [{ storage: 'local', file_path: '/dl/Frieren.S01E01.mkv' }],
            },
          },
          summary: { total_episodes: 1, library_count: 0, downloaded_count: 1, missing_count: 0, missing_episodes: [] },
        }
      }
      return []
    })

    renderWithProviders(<SubscribeFilesDialog open onOpenChange={vi.fn()} subscribe={multiVersionSub} />)
    // 首次默认切至有文件的「下载目录」
    expect(await screen.findByText('/dl/Frieren.S01E01.mkv')).toBeInTheDocument()

    // 手动点击空的「媒体库」Tab，必须停留在媒体库空态而非被弹回下载目录
    const libTab = screen.getByRole('tab', { name: /媒体库/ })
    fireEvent.click(libTab)
    expect(libTab).toHaveAttribute('aria-selected', 'true')
    expect(await screen.findByText(/尚未整理入库/)).toBeInTheDocument()
  })

  it('SubscribePage 支持页内「新建订阅」入口及「卡片 / 表格」双视图切换', async () => {
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return [multiVersionSub]
      if (path === 'subscribe/calendar') return []
      return []
    })

    renderWithProviders(<SubscribePage />)
    expect(await screen.findByText('葬送的芙莉莲')).toBeInTheDocument()

    // 切换至表格视图后渲染 <table>
    fireEvent.click(screen.getByRole('radio', { name: /表格/ }))
    expect(await screen.findByRole('table')).toBeInTheDocument()

    // 点击页头「新建订阅」按钮打开独立新建弹窗
    fireEvent.click(screen.getByRole('button', { name: /新建订阅/ }))
    expect(await screen.findByRole('heading', { name: /新建.*订阅/ })).toBeInTheDocument()
  })

  it('SubscribeDecisionDialog 支持 loading 骨架屏、error 重试态，且 4 格统计卡无重复 SegmentedControl', async () => {
    const onRetry = vi.fn()
    const baseDecisionProps = {
      open: true,
      onOpenChange: vi.fn(),
      subscribe: { ...multiVersionSub, decision_summary: undefined },
      history: { rounds: [], latest: null, holdMode: false },
      inFlightLabel: '',
      onEdit: vi.fn(),
      onSearchNow: vi.fn(),
      onForceRelease: vi.fn(),
      onToggleState: vi.fn(),
      onOpenLogs: vi.fn(),
    }
    const { rerender } = renderWithProviders(
      <SubscribeDecisionDialog {...baseDecisionProps} loading />,
    )
    // loading 时不误闪空态
    expect(screen.queryByText(/暂无本轮资源明细|暂无搜索决策记录/)).not.toBeInTheDocument()

    // error 时渲染重试按钮并触发 onRetry
    rerender(
      <QueryClientProvider client={new QueryClient()}>
        <MemoryRouter>
          <SubscribeDecisionDialog {...baseDecisionProps} error onRetry={onRetry} />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    const retryBtn = await screen.findByRole('button', { name: /重新加载/ })
    fireEvent.click(retryBtn)
    expect(onRetry).toHaveBeenCalledTimes(1)
  })

  it('SubscribeDecisionDialog 多轮记录支持一键展开全部并切换到 #12 等历史轮次', async () => {
    const rounds = Array.from({ length: 16 }, (_, idx) => {
      const roundNo = 16 - idx
      return {
        round_id: `r-${roundNo}`,
        trigger: 'schedule',
        timestamp: new Date(Date.now() - (idx + 1) * 3600_000).toISOString(),
        total_found: roundNo === 12 ? 1 : 0,
        selected_count: roundNo === 12 ? 1 : 0,
        rejected_l1_count: 0,
        rejected_blacklist_count: 0,
        covered_inflight_count: 0,
        covered_existing_count: 0,
        delta_insufficient_count: 0,
        folded_by_season_pack_count: 0,
        season_pack_used: false,
        candidates:
          roundNo === 12
            ? [
                {
                  candidate_id: 'cand-12',
                  title: 'Round12.Target.2160p.WEB-DL-ADWeb',
                  outcome: 'selected' as const,
                  reason: '命中最优规则',
                  site_name: '观众',
                  size: 4_000_000_000,
                  seeders: 20,
                  episodes: [],
                  is_season_pack: false,
                  traces: [],
                },
              ]
            : [],
      }
    })

    renderWithProviders(
      <SubscribeDecisionDialog
        open
        onOpenChange={vi.fn()}
        subscribe={{ ...multiVersionSub, name: '手捧繁星', type: '电影', decision_summary: undefined }}
        history={{ rounds, latest: rounds[0], holdMode: false }}
        inFlightLabel=""
        onEdit={vi.fn()}
        onSearchNow={vi.fn()}
        onForceRelease={vi.fn()}
        onToggleState={vi.fn()}
        onOpenLogs={vi.fn()}
      />,
    )

    const expandBtn = await screen.findByRole('button', { name: '全部 (16)' })
    fireEvent.click(expandBtn)

    const round12Btn = await screen.findByRole('button', { name: /#12 · 定时补搜/ })
    fireEvent.click(round12Btn)
    expect(round12Btn).toHaveAttribute('aria-pressed', 'true')
    expect(await screen.findByText('Round12.Target.2160p.WEB-DL-ADWeb')).toBeInTheDocument()

    // 支持收起回单行视图
    fireEvent.click(screen.getByRole('button', { name: '收起单行' }))
    expect(screen.getByRole('button', { name: '全部 (16)' })).toBeInTheDocument()
  })

  it('SubscribeFormDialog 洗版方式直白化切换（按集洗版 / 仅整季合集包）与「洗版自动替旧」提交、重置及回显', async () => {
    vi.spyOn(api, 'get').mockResolvedValue([])
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({ success: true })
    const onOpenChange = vi.fn()

    const baseSub: SubscribeItem = {
      id: 701,
      name: '鬼灭之刃',
      year: '2019',
      type: '电视剧',
      tmdbid: 85937,
      season: 1,
      total_episode: 26,
      state: 'R',
      best_version: false,
      best_version_full: false,
    }

    // 1. 打开编辑弹窗：开启「洗版」默认选中「按集洗版」，先验证提交 best_version_full: false & replace_old_on_upgrade: true
    renderWithProviders(<SubscribeFormDialog open onOpenChange={onOpenChange} subscribe={baseSub} />)

    const bestVersionSwitch = screen.getByRole('switch', { name: /洗版/ })
    expect(bestVersionSwitch).toHaveAttribute('aria-checked', 'false')
    expect(screen.queryByRole('radiogroup', { name: '洗版方式' })).not.toBeInTheDocument()

    fireEvent.click(bestVersionSwitch)

    const episodeRadio = await screen.findByRole('radio', { name: '按集洗版' })
    const seasonPackRadio = screen.getByRole('radio', { name: '仅整季合集包' })
    expect(episodeRadio).toHaveAttribute('aria-checked', 'true')
    expect(seasonPackRadio).toHaveAttribute('aria-checked', 'false')
    expect(screen.getByText('每出一集更高质量或目标字幕组资源即逐集洗版')).toBeInTheDocument()

    // 开启「洗版自动替旧」后直接关闭「洗版」总开关：应安全收起且不产生残留脏态（取消直接关闭不弹二次确认）
    const replaceOldSwitch = screen.getByRole('switch', { name: /洗版自动替旧/ })
    expect(replaceOldSwitch).toHaveAttribute('aria-checked', 'false')
    fireEvent.click(replaceOldSwitch)
    expect(replaceOldSwitch).toHaveAttribute('aria-checked', 'true')

    fireEvent.click(bestVersionSwitch)
    expect(screen.queryByRole('radiogroup', { name: '洗版方式' })).not.toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '取消' }))
    expect(screen.queryByText('放弃未保存的修改？')).not.toBeInTheDocument()
    expect(onOpenChange).toHaveBeenCalledWith(false)

    // 再次开启「洗版」，默认仍回到「按集洗版」且「洗版自动替旧」已安全重置为关闭
    fireEvent.click(bestVersionSwitch)
    expect(await screen.findByRole('radio', { name: '按集洗版' })).toHaveAttribute('aria-checked', 'true')
    expect(screen.getByRole('switch', { name: /洗版自动替旧/ })).toHaveAttribute('aria-checked', 'false')

    // 保持默认「按集洗版」并开启「洗版自动替旧」，保存应提交 best_version_full: false & replace_old_on_upgrade: true
    fireEvent.click(screen.getByRole('switch', { name: /洗版自动替旧/ }))
    fireEvent.click(screen.getByRole('button', { name: '保存修改' }))
    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledTimes(1)
    })
    const [, firstPayload] = putSpy.mock.calls[0] as [string, Record<string, unknown>]
    expect(firstPayload.best_version).toBe(true)
    expect(firstPayload.best_version_full).toBe(false)
    expect(firstPayload.replace_old_on_upgrade).toBe(true)

    // 切换至「仅整季合集包」并再次保存，应展示连载期禁单集洗版 + 完结后整季合集包说明并提交 best_version_full: true
    fireEvent.click(screen.getByRole('radio', { name: '仅整季合集包' }))
    expect(screen.getByRole('radio', { name: '仅整季合集包' })).toHaveAttribute('aria-checked', 'true')
    expect(
      screen.getByText(
        '连载期间只补缺集，不对已入库集做单集洗版；完结后仅接受整季合集包统一洗版（开启洗版自动替旧时入库后清理旧单集）',
      ),
    ).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '保存修改' }))
    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledTimes(2)
    })
    const [, secondPayload] = putSpy.mock.calls[1] as [string, Record<string, unknown>]
    expect(secondPayload.best_version).toBe(true)
    expect(secondPayload.best_version_full).toBe(true)
    expect(secondPayload.replace_old_on_upgrade).toBe(true)

    cleanup()

    // 2. 编辑回显：顶层 replace_old_on_upgrade 与 note.replace_old_on_upgrade 兜底均能准确恢复状态
    const noteFallbackSub: SubscribeItem = {
      ...baseSub,
      id: 702,
      best_version: true,
      best_version_full: true,
      note: { replace_old_on_upgrade: true, user_note: '保留备注' },
    }
    renderWithProviders(<SubscribeFormDialog open onOpenChange={vi.fn()} subscribe={noteFallbackSub} />)
    expect(await screen.findByRole('radio', { name: '仅整季合集包' })).toHaveAttribute('aria-checked', 'true')
    expect(screen.getByRole('switch', { name: /洗版自动替旧/ })).toHaveAttribute('aria-checked', 'true')
    expect(screen.getByDisplayValue('保留备注')).toBeInTheDocument()

    cleanup()

    // 3. 顶层 replace_old_on_upgrade 直接回显，且电影模式下隐藏「洗版方式」分段器但保留「洗版自动替旧」
    const movieUpgradeSub = {
      ...baseSub,
      id: 703,
      type: '电影',
      best_version: true,
      replace_old_on_upgrade: true,
    } as SubscribeItem
    renderWithProviders(<SubscribeFormDialog open onOpenChange={vi.fn()} subscribe={movieUpgradeSub} />)
    expect(screen.queryByRole('radiogroup', { name: '洗版方式' })).not.toBeInTheDocument()
    expect(screen.getByRole('switch', { name: /洗版自动替旧/ })).toHaveAttribute('aria-checked', 'true')
  })

  it('单卡独立展示搜索中/排队中状态且批量搜索走单请求 POST subscribe/batch-search', async () => {
    const subs: SubscribeItem[] = [
      {
        id: 801,
        name: '搜寻中剧集A',
        year: '2025',
        type: '电视剧',
        season: 1,
        state: 'R',
        total_episode: 12,
        lack_episode: 4,
        search_status: 'running',
      },
      {
        id: 802,
        name: '排队中剧集B',
        year: '2025',
        type: '电视剧',
        season: 1,
        state: 'R',
        total_episode: 12,
        lack_episode: 6,
        search_status: 'queued',
      },
      {
        id: 803,
        name: '空闲剧集C',
        year: '2025',
        type: '电视剧',
        season: 1,
        state: 'R',
        total_episode: 12,
        lack_episode: 2,
      },
    ]

    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') return subs
      if (path === 'subscribe/calendar') return []
      if (path.startsWith('user/config/')) return []
      return { success: true, message: '已加入后台搜索队列', data: { sub_id: 803, status: 'queued' } }
    })
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({
      success: true,
      message: '已将 2 项订阅加入后台搜索队列',
      data: { queued: [802, 803], already_running: [801], already_queued: [], skipped: [] },
    })

    renderWithProviders(<SubscribePage />)

    // 1. A 显示「搜索中」，B 显示「排队中」，C 无搜索中标且仍可独立触发搜索
    expect(await screen.findByText('搜寻中剧集A')).toBeInTheDocument()
    expect(screen.getByText('搜索中')).toBeInTheDocument()
    expect(screen.getByText('排队中')).toBeInTheDocument()

    // 2. 开启批量模式、全选并点批量「立即搜索」，验证单次 POST subscribe/batch-search 而非 N 个 GET，且无跳过时自动清空选中
    fireEvent.keyDown(screen.getByRole('button', { name: '订阅工具菜单' }), { key: 'Enter' })
    fireEvent.click(await screen.findByRole('menuitem', { name: /批量管理/ }))
    fireEvent.click(await screen.findByRole('button', { name: '全选当前' }))
    fireEvent.click(screen.getByRole('button', { name: /批量立即搜索/ }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('subscribe/batch-search', { ids: [801, 802, 803] })
    })
    await waitFor(() => {
      expect(screen.getByText('已选 0 / 3 项')).toBeInTheDocument()
    })
  })

  it('SubscribeCard 洗版徽章移出右上角按钮区并带文字提示，今日播出移至底栏防截断（桌面端与移动端）', () => {
    const sub: SubscribeItem = {
      id: 901,
      name: '雪中悍刀行',
      year: '2026',
      type: '电视剧',
      season: 1,
      state: 'N',
      total_episode: 24,
      completed_episodes: [1, 2, 3],
      lack_episode: 21,
      best_version: true,
      best_version_full: false,
      countdown_days: 0,
      next_air_date: '2026-12-17',
      next_air_episode: 4,
      last_update: '2026-12-17T01:50:00Z',
    }

    const noop = vi.fn()
    const onEdit = vi.fn()
    const onSelectToggle = vi.fn()
    const { rerender } = renderWithProviders(
      <SubscribeCard
        subscribe={sub}
        onOpenDecision={noop}
        onEdit={onEdit}
        onSelectToggle={onSelectToggle}
        onForceSearch={noop}
        onToggleState={noop}
        onDelete={noop}
        onOpenMediaDetail={noop}
      />,
    )

    // 1. 右上角操作区仅包含纯操作按钮（暂停 + 更多），不含洗版状态标
    const pauseBtn = screen.getByTitle('暂停订阅')
    const topRightBar = pauseBtn.parentElement!
    expect(topRightBar.querySelector('[title="分集洗版已开启"]')).toBeNull()

    // 2. 洗版状态标移至底栏且带清晰文字「分集洗版」+ pointer-events-auto 悬停提示可用
    const bestBadge = screen.getByTitle('分集洗版已开启')
    expect(bestBadge).toHaveTextContent('分集洗版')
    expect(bestBadge.className).toContain('pointer-events-auto')

    // 3. 「今日播出」移至底部进度行（与 3 / 24 同行，不再与「新建」挤在窄顶行被硬截断）
    const countdownTextEl = screen.getByText('今日播出')
    expect(countdownTextEl.className).toContain('truncate')
    const countdownPill = countdownTextEl.closest('[title]')!
    expect(countdownPill.getAttribute('title')).toBe('今日播出 · 第 4 集（2026-12-17）')
    expect(countdownPill.className).toContain('pointer-events-auto')
    expect(countdownPill.className).toContain('leading-none')
    const progressEl = screen.getByText('3 / 24')
    expect(progressEl.closest('span')?.parentElement).toBe(countdownPill.parentElement)

    // 4. 点击带 pointer-events-auto 的徽章及其内部 SVG 图标均单次触发 onEdit，无双触发
    fireEvent.click(bestBadge)
    expect(onEdit).toHaveBeenCalledTimes(1)
    const clockSvg = countdownPill.querySelector('svg')!
    fireEvent.click(clockSvg)
    expect(onEdit).toHaveBeenCalledTimes(2)

    // 5. 批量模式下点击徽章触发选中切换而非编辑；排序模式下点击不触发编辑
    rerender(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <MemoryRouter>
          <SubscribeCard
            subscribe={sub}
            batchMode
            onOpenDecision={noop}
            onEdit={onEdit}
            onSelectToggle={onSelectToggle}
            onForceSearch={noop}
            onToggleState={noop}
            onDelete={noop}
            onOpenMediaDetail={noop}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    fireEvent.click(screen.getByTitle('分集洗版已开启'))
    expect(onSelectToggle).toHaveBeenCalledTimes(1)
    expect(onEdit).toHaveBeenCalledTimes(2)

    // 6. 整季洗版切换为「整季洗版」文字与提示；移动端同样带 >=11px 文字且不穿透失效
    rerender(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <MemoryRouter>
          <SubscribeCard
            subscribe={{ ...sub, best_version_full: true }}
            isMobile
            onOpenDecision={noop}
            onEdit={onEdit}
            onForceSearch={noop}
            onToggleState={noop}
            onDelete={noop}
            onOpenMediaDetail={noop}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    const mobileBestBadge = screen.getByTitle('整季洗版已开启')
    expect(mobileBestBadge).toHaveTextContent('整季洗版')
    expect(mobileBestBadge.className).toContain('pointer-events-auto')
    expect(mobileBestBadge.className).toContain('mp-text-ui')
    const mobileCountdownEl = screen.getByText('今日播出')
    expect(mobileCountdownEl.className).toContain('truncate')
    expect(mobileCountdownEl.closest('[title]')?.className).toContain('pointer-events-auto')
  })

  it('存在排队/运行订阅时 2.5s 仅轮询轻量状态接口不重拉全量列表，完成后按需增量刷新受影响行', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true })
    try {
      const initialSubs: SubscribeItem[] = [
        {
          id: 951,
          name: 'TestMovie001',
          year: '2026',
          type: '电视剧',
          season: 1,
          state: 'R',
          total_episode: 10,
          lack_episode: 5,
          search_status: 'running',
        },
        {
          id: 952,
          name: 'TestMovie002',
          year: '2026',
          type: '电视剧',
          season: 1,
          state: 'R',
          total_episode: 10,
          lack_episode: 3,
          search_status: '',
        },
      ]

      let statusPollCount = 0
      let fullListCalls = 0
      const deltaCalls: Array<Record<string, unknown> | undefined> = []

      vi.spyOn(api, 'get').mockImplementation(async (path: string, params?: Record<string, unknown>) => {
        if (path === 'subscribe/') {
          if (params && typeof params.ids === 'string' && params.ids.length > 0) {
            deltaCalls.push(params)
            return [
              {
                ...initialSubs[0],
                lack_episode: 2,
                search_status: '',
              },
            ]
          }
          fullListCalls += 1
          return initialSubs
        }
        if (path === 'subscribe/search-statuses') {
          statusPollCount += 1
          if (statusPollCount <= 2) {
            return { statuses: { '951': 'running' }, version: statusPollCount }
          }
          return { statuses: {}, version: statusPollCount }
        }
        if (path === 'subscribe/calendar') return []
        if (path.startsWith('user/config/')) return []
        return []
      })

      renderWithProviders(<SubscribePage />)

      expect(await screen.findByText('TestMovie001')).toBeInTheDocument()
      expect(screen.getByText('搜索中')).toBeInTheDocument()
      expect(fullListCalls).toBe(1)

      await waitFor(() => {
        expect(statusPollCount).toBeGreaterThanOrEqual(1)
      })
      const pollsBeforeFinish = statusPollCount

      // 推进 2.5s 轮询周期：只调用 subscribe/search-statuses，绝不重拉全量 subscribe/
      await vi.advanceTimersByTimeAsync(2550)
      await waitFor(() => {
        expect(statusPollCount).toBeGreaterThan(pollsBeforeFinish)
      })
      expect(fullListCalls).toBe(1)
      expect(deltaCalls).toHaveLength(0)

      // 再推进 2.5s 周期，状态从 running 变为完成：触发 ?ids=951 增量刷新并更新 UI
      await vi.advanceTimersByTimeAsync(2550)
      await waitFor(() => {
        expect(screen.queryByText('搜索中')).not.toBeInTheDocument()
      })
      await waitFor(() => {
        expect(deltaCalls).toHaveLength(1)
      })
      expect(deltaCalls[0]).toEqual({ ids: '951' })
      expect(fullListCalls).toBe(1)
      // 进度从 5 / 10 更新为 8 / 10（lack_episode: 5 -> 2）
      expect(await screen.findByText('8 / 10')).toBeInTheDocument()
    } finally {
      vi.useRealTimers()
    }
  })

  it('明置移动端 2 段类型切换、接入 / 快捷聚焦，且异常订阅自动呈现 4 步内联排障链路条', async () => {
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'subscribe/') {
        return [
          {
            id: 960,
            name: '排障剧集示例',
            year: '2026',
            type: '电视剧',
            season: 1,
            state: 'R',
            total_episode: 12,
            lack_episode: 4,
            last_error_trace_id: 'trace-err-960',
          },
        ]
      }
      if (path === 'subscribe/calendar') return []
      return []
    })

    renderWithProviders(<SubscribePage />)
    expect(await screen.findAllByText('排障剧集示例')).toBeTruthy()

    // 页头下方存在明置 2 段类型切换 SegmentedControl
    expect(screen.getByRole('radiogroup', { name: '切换订阅类型' })).toBeInTheDocument()

    // 按 `/` 聚焦桌面搜索框
    const searchInput = screen.getByRole('textbox', { name: '搜索订阅片名、备注或规则组' })
    fireEvent.keyDown(window, { key: '/' })
    expect(document.activeElement).toBe(searchInput)

    // 异常订阅渲染 4 步排障链路条（订阅 → 搜索/匹配 → 下载 → 入库）
    const strip = screen.getByTestId('subscribe-pipeline-strip')
    expect(strip.textContent).toContain('排障链路')
    expect(strip.textContent).toContain('匹配异常')
    expect(strip.textContent).toContain('站点搜种')
    expect(strip.textContent).toContain('订阅日志')
  })

  it('Batch UI 3：纯字页头去紫底方块、洗版待机带 tooltip、搜索框右置 <kbd>/</kbd> 且未认证单屏唯一主按钮', async () => {
    const { useAuthStore } = await import('@/stores/authStore')
    useAuthStore.getState().setSession(
      'tok-admin',
      { id: 1, name: 'admin', is_active: true, is_superuser: true },
      false,
    )
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'system/global/user') {
        return { data: { site_authenticated: false, site_auth_managed: true, site_auth_level: 1 } }
      }
      if (path === 'subscribe/') return []
      if (path === 'subscribe/calendar') return []
      return []
    })

    const { container } = renderWithProviders(<SubscribePage />)
    const heading = await screen.findByRole('heading', { level: 1 })
    // 页头标题左侧不再包裹紫底图标方块
    expect(heading.previousElementSibling).toBeNull()

    // 状态分段改为「洗版待机」并附带解释 tooltip
    const holdTab = screen.getByRole('radio', { name: '洗版待机' })
    expect(holdTab).toHaveAttribute('title', '已完结，持续监控更优画质')

    // 桌面搜索框移除 (按 / 聚焦) 后缀并展示右置 <kbd>/</kbd>
    const searchInput = screen.getByRole('textbox', { name: '搜索订阅片名、备注或规则组' })
    expect(searchInput.getAttribute('placeholder')).toBe('搜索片名、备注或规则组')
    expect(searchInput.parentElement?.querySelector('kbd')?.textContent).toBe('/')
    fireEvent.change(searchInput, { target: { value: '沙丘' } })
    expect(searchInput.parentElement?.querySelector('kbd')).toBeNull()

    // 未认证时同一视口实底 primary 按钮严格 <= 1
    await waitFor(() => {
      const primaryBtns = Array.from(container.querySelectorAll('button')).filter(btn =>
        btn.className.split(/\s+/).includes('bg-[var(--accent-primary)]'),
      )
      expect(primaryBtns).toHaveLength(1)
      expect(primaryBtns[0]).toHaveTextContent('前往站点认证')
    })
  })

  it('LOOP10-02: SubscribeFormDialog 与 SubscribeVersionsDialog 保留多版本订阅既有 version_mode: any，不强行覆写为 all', async () => {
    vi.spyOn(api, 'get').mockResolvedValue([])
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({ success: true })

    const anyModeMultiSub: SubscribeItem = {
      id: 401,
      name: '示例多版本剧集',
      year: '2025',
      type: '电视剧',
      tmdbid: 900001,
      season: 1,
      total_episode: 12,
      state: 'R',
      version_mode: 'any',
      version_rules: [
        { version_id: 'v-1080', name: '1080p 追更', enabled: true, filter_groups: ['1080p'] },
        { version_id: 'v-4k', name: '4K 收藏', enabled: true, filter_groups: ['4K'] },
      ],
    }

    // 1. SubscribeFormDialog 直接保存保留 version_mode: 'any'
    const formView = renderWithProviders(
      <SubscribeFormDialog open onOpenChange={vi.fn()} subscribe={anyModeMultiSub} />,
    )
    fireEvent.click(screen.getByRole('button', { name: '保存修改' }))
    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledTimes(1)
    })
    const [, formPayload] = putSpy.mock.calls[0] as [string, Record<string, unknown>]
    expect(formPayload.version_mode).toBe('any')
    formView.unmount()

    // 2. SubscribeVersionsDialog 停用任一子版本仍保留 version_mode: 'any'
    putSpy.mockClear()
    renderWithProviders(
      <SubscribeVersionsDialog
        open
        onOpenChange={vi.fn()}
        subscribe={anyModeMultiSub}
        onEditVersion={vi.fn()}
        onAddVersion={vi.fn()}
        onOpenDecision={vi.fn()}
      />,
    )
    fireEvent.click(await screen.findByRole('button', { name: '停用 1080p 追更' }))
    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledWith(
        'subscribe/',
        expect.objectContaining({
          id: 401,
          version_mode: 'any',
        }),
      )
    })
  })

  it('LOOP10-08: SubscribeFormDialog 编辑态清空 start_episode 时显式发送 start_episode: 0 以便后端清空旧值', async () => {
    vi.spyOn(api, 'get').mockResolvedValue([])
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({ success: true })

    const subWithStartEp: SubscribeItem = {
      id: 402,
      name: '示例追更剧集',
      year: '2025',
      type: '电视剧',
      tmdbid: 900002,
      season: 1,
      total_episode: 12,
      start_episode: 5,
      state: 'R',
    }

    renderWithProviders(<SubscribeFormDialog open onOpenChange={vi.fn()} subscribe={subWithStartEp} />)

    const startEpInput = screen.getByDisplayValue('5')
    fireEvent.change(startEpInput, { target: { value: '' } })
    fireEvent.click(screen.getByRole('button', { name: '保存修改' }))

    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledTimes(1)
    })
    const [, payload] = putSpy.mock.calls[0] as [string, Record<string, unknown>]
    expect(Object.prototype.hasOwnProperty.call(payload, 'start_episode')).toBe(true)
    expect(payload.start_episode).toBe(0)
  })
})
