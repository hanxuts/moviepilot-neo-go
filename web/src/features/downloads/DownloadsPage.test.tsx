import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { api } from '@/lib/api/client'
import { useUIStore } from '@/stores/uiStore'
import DownloadsPage from './DownloadsPage'

function renderDownloads() {
  const qc = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
  return render(
    <QueryClientProvider client={qc}>
      <MemoryRouter initialEntries={['/downloads']}>
        <DownloadsPage />
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

describe('DownloadsPage', () => {
  afterEach(() => {
    cleanup()
    useUIStore.setState({ privacyMode: false })
    vi.restoreAllMocks()
  })

  it('拆分待整理计数、仅请求活跃未整理任务、去重相同文件名、支持保存路径复制与下载历史删除二次确认', async () => {
    const writeTextMock = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText: writeTextMock },
      configurable: true,
    })

    const getSpy = vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') {
        return [{ name: 'qBittorrent', type: 'qbittorrent' }]
      }
      if (path === 'download/') {
        return [
          {
            hash: 'h-dl',
            title: '沙丘2',
            name: 'Dune.Part.Two.2024.2160p.WEB-DL.mkv',
            progress: 45,
            state: 'downloading',
            size: 10_000,
            save_path: '/downloads/movies/Dune2',
            site_name: 'Audiences',
            downloader: 'qBittorrent',
            dlspeed: 1024,
            upspeed: 128,
          },
          {
            hash: 'h-seed',
            // 未识别出片名：title 与 name 一致，应去重只展示一行（已完成但尚未整理）
            title: 'Seeding.Only.2026.1080p.mkv',
            name: 'Seeding.Only.2026.1080p.mkv',
            progress: 100,
            state: 'uploading',
            size: 20_000,
            save_path: '/downloads/seeding/SeedingOnly',
            dlspeed: 0,
            upspeed: 2048,
          },
          {
            hash: 'h-pause',
            title: '暂停任务',
            name: 'Paused.mkv',
            progress: 20,
            state: 'pausedDL',
            size: 5_000,
          },
        ]
      }
      if (path === 'history/download') {
        return [
          {
            id: 77,
            title: '历史电影',
            torrent_name: 'History.Movie.2025.mkv',
            downloader: 'qBittorrent',
            torrent_site: 'Audiences',
          },
        ]
      }
      return []
    })

    const deleteSpy = vi.spyOn(api, 'delete').mockResolvedValue({ success: true })

    renderDownloads()

    // 1. 顶栏状态 Tab 拆分独立计数：全部 3、下载中 1、待整理 1、已暂停 1
    expect(await screen.findByText('沙丘2')).toBeInTheDocument()
    expect(getSpy).toHaveBeenCalledWith('download/', { name: undefined, status: 'active' })
    const allTab = screen.getByRole('tab', { name: /全部\s*3/ })
    const dlTab = screen.getByRole('tab', { name: /下载中\s*1/ })
    const pendingTab = screen.getByRole('tab', { name: /待整理\s*1/ })
    const pausedTab = screen.getByRole('tab', { name: /已暂停\s*1/ })
    expect(allTab).toBeInTheDocument()
    expect(dlTab).toBeInTheDocument()
    expect(pendingTab).toBeInTheDocument()
    expect(pausedTab).toBeInTheDocument()

    // 进度条 ARIA 与汇总速率条
    const progressBars = screen.getAllByRole('progressbar', { name: '下载进度' })
    expect(progressBars[0]).toHaveAttribute('aria-valuenow', '45')
    expect(screen.getByTestId('downloads-summary-bar')).toBeInTheDocument()

    // 2. 相同任务名去重（Seeding.Only.2026.1080p.mkv 仅渲染一次）
    expect(screen.getAllByText('Seeding.Only.2026.1080p.mkv')).toHaveLength(1)

    // 3. 保存路径 title 可看全 + 复制按钮可用且具备触控热区
    expect(screen.getByTitle(/\/downloads\/movies\/Dune2/)).toBeInTheDocument()
    const copyBtns = screen.getAllByRole('button', { name: '复制保存路径' })
    expect(copyBtns[0].className).toContain('mp-touch-target')
    fireEvent.click(copyBtns[0])
    expect(writeTextMock).toHaveBeenCalledWith('/downloads/movies/Dune2')

    // 4. 切到「待整理」只显示 100% 未整理任务
    fireEvent.click(pendingTab)
    expect(screen.queryByText('沙丘2')).not.toBeInTheDocument()
    expect(screen.getByText('Seeding.Only.2026.1080p.mkv')).toBeInTheDocument()

    // 5. 下载历史删除走 DangerConfirmDialog 二次确认
    fireEvent.click(screen.getByRole('button', { name: /下载历史/ }))
    expect(await screen.findByText('历史电影')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '删除下载历史 历史电影' }))

    expect(await screen.findByText('删除下载历史？')).toBeInTheDocument()
    expect(deleteSpy).not.toHaveBeenCalled()

    fireEvent.click(screen.getByRole('button', { name: '删除记录' }))
    await waitFor(() => {
      expect(deleteSpy).toHaveBeenCalledWith('history/download', { params: { id: 77 } })
    })
  })

  it('隐私模式脱敏卡片与抑制 title、单任务独立忙碌态不锁其他任务、删除弹窗回显上下文', async () => {
    useUIStore.setState({ privacyMode: true })

    let resolveStop!: (val: unknown) => void
    const stopPromise = new Promise(resolve => {
      resolveStop = resolve
    })

    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') {
        return [{ name: 'qB-Main', type: 'qbittorrent' }]
      }
      if (path === 'download/') {
        return [
          {
            hash: 'h-1',
            title: '秘密影片A',
            name: 'Secret.Movie.A.2025.mkv',
            progress: 50,
            state: 'downloading',
            size: 1024 * 1024 * 500,
            save_path: '/secret/path/A',
            site_name: 'PrivateSite',
            downloader: 'qB-Main',
            poster: 'https://example.com/poster-a.jpg',
            dlspeed: 2048,
            upspeed: 512,
          },
          {
            hash: 'h-2',
            title: '影片B',
            name: 'Movie.B.2025.mkv',
            progress: 80,
            state: 'downloading',
            size: 1024 * 1024 * 200,
            downloader: 'qB-Main',
            dlspeed: 1024,
            upspeed: 0,
          },
        ]
      }
      if (path === 'download/stop/h-1') {
        return stopPromise
      }
      return []
    })

    renderDownloads()

    const titleA = await screen.findByText('秘密影片A')
    // 公开影片名与海报清晰可读，站点/下载器/保存路径与原始种子名仍严格保持 mp-privacy
    expect(titleA.className).not.toContain('mp-privacy')
    expect(document.querySelector('img.mp-privacy-media')).toBeNull()
    expect(document.querySelector('.mp-privacy')).toBeTruthy()

    // 暂停任务 A：仅任务 A 按钮忙碌，任务 B 按钮依然可点
    const pauseBtnA = screen.getByRole('button', { name: '暂停 秘密影片A' })
    const pauseBtnB = screen.getByRole('button', { name: '暂停 影片B' })
    fireEvent.click(pauseBtnA)

    await waitFor(() => {
      expect(pauseBtnA).toBeDisabled()
      expect(pauseBtnB).not.toBeDisabled()
    })

    resolveStop({ success: true })
    await waitFor(() => {
      expect(pauseBtnA).not.toBeDisabled()
    })

    // 打开删除弹窗，应回显下载器、体积与保存路径（带 mp-privacy）
    fireEvent.click(screen.getByRole('button', { name: '删除任务 秘密影片A' }))
    expect(await screen.findByText('删除下载任务')).toBeInTheDocument()
    expect(screen.getByText('所属下载器')).toBeInTheDocument()
    expect(screen.getByText('文件体积')).toBeInTheDocument()
    expect(screen.getByText('保存路径')).toBeInTheDocument()
  })

  it('clientsQ 报错显示弱警示条，轮询 tasksQ 报错保留已有任务列表', async () => {
    let taskCall = 0
    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') {
        throw new Error('下载器配置读取失败')
      }
      if (path === 'download/') {
        taskCall += 1
        if (taskCall === 1) {
          return [
            {
              hash: 'h-keep',
              title: '保留显示的任务',
              progress: 30,
              state: 'downloading',
              size: 1000,
              dlspeed: 500,
              upspeed: 100,
            },
          ]
        }
        throw new Error('轮询超时')
      }
      return []
    })

    renderDownloads()

    expect(await screen.findByText('保留显示的任务')).toBeInTheDocument()
    expect(await screen.findByTestId('downloads-clients-error')).toBeInTheDocument()

    // 手动触发第二次拉取报错：已有列表保留，顶部出现降级提示条
    fireEvent.click(screen.getByRole('button', { name: '刷新下载列表' }))
    expect(await screen.findByTestId('downloads-polling-error')).toBeInTheDocument()
    expect(screen.getByText('保留显示的任务')).toBeInTheDocument()
  })

  it('0.01%~1.00% 起步进度严格按后端 0~100 百分数渲染与分桶，不被误放大 100 倍或误判待整理', async () => {
    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') {
        return [{ name: 'qBittorrent', type: 'qbittorrent' }]
      }
      if (path === 'download/') {
        return [
          {
            hash: 'h-035',
            title: '起步任务035',
            name: 'Start.035.mkv',
            progress: 0.35,
            state: 'downloading',
            size: 10_000,
            dlspeed: 512,
            upspeed: 0,
          },
          {
            hash: 'h-05',
            title: '起步任务05',
            name: 'Start.05.mkv',
            progress: 0.5,
            state: 'downloading',
            size: 10_000,
            dlspeed: 1024,
            upspeed: 0,
          },
          {
            hash: 'h-100',
            title: '起步任务100',
            name: 'Start.100.mkv',
            progress: 1,
            state: 'downloading',
            size: 10_000,
            dlspeed: 2048,
            upspeed: 0,
          },
          {
            hash: 'h-101',
            title: '起步任务101',
            name: 'Start.101.mkv',
            progress: 1.01,
            state: 'downloading',
            size: 10_000,
            dlspeed: 3072,
            upspeed: 0,
          },
        ]
      }
      return []
    })

    renderDownloads()

    expect(await screen.findByText('起步任务05')).toBeInTheDocument()
    // 四条均应归入「下载中 4」，不得将 progress=1 误归类为「待整理」（待整理数为 0 时不渲染该 Tab）
    expect(screen.getByRole('tab', { name: /下载中\s*4/ })).toBeInTheDocument()
    expect(screen.queryByRole('tab', { name: /待整理/ })).not.toBeInTheDocument()

    // 默认保留列表顺序：0.35 -> 0.5 -> 1 -> 1.01
    const bars = screen.getAllByRole('progressbar', { name: '下载进度' })
    expect(bars.map(b => b.getAttribute('aria-valuenow'))).toEqual(['0', '1', '1', '1'])
    expect(bars.map(b => (b.firstElementChild as HTMLElement | null)?.style.width)).toEqual([
      '0.35%',
      '0.5%',
      '1%',
      '1.01%',
    ])
    expect(screen.queryByText('35%')).not.toBeInTheDocument()
    expect(screen.queryByText('50%')).not.toBeInTheDocument()
    expect(screen.queryByText('100%')).not.toBeInTheDocument()
  })

  it('支持 / 快捷聚焦筛选、多选模式底部浮动批量操作栏及 DangerConfirmDialog 批量删种', async () => {
    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') {
        return [{ name: 'qBittorrent', type: 'qbittorrent' }]
      }
      if (path === 'download/') {
        return [
          {
            hash: 'h-batch-1',
            title: '批量片A',
            name: 'Batch.A.2025.mkv',
            progress: 40,
            state: 'downloading',
            size: 1024 * 1024 * 100,
            downloader: 'qBittorrent',
            dlspeed: 1024,
            upspeed: 0,
          },
          {
            hash: 'h-batch-2',
            title: '批量片B',
            name: 'Batch.B.2025.mkv',
            progress: 60,
            state: 'pausedDL',
            size: 1024 * 1024 * 200,
            downloader: 'qBittorrent',
            dlspeed: 0,
            upspeed: 0,
          },
        ]
      }
      return []
    })

    const deleteSpy = vi.spyOn(api, 'delete').mockResolvedValue({ success: true })

    renderDownloads()
    expect(await screen.findByText('批量片A')).toBeInTheDocument()

    // 1. 按 / 快捷聚焦搜索筛选框
    const searchInput = screen.getByLabelText('筛选种子名称、站点或路径')
    fireEvent.keyDown(window, { key: '/' })
    expect(document.activeElement).toBe(searchInput)
    searchInput.blur()

    // 2. 开启多选模式，勾选两个任务后显示底部浮动批量操作栏
    fireEvent.click(screen.getByRole('button', { name: '多选' }))
    fireEvent.click(screen.getByRole('checkbox', { name: '选择任务 批量片A' }))
    fireEvent.click(screen.getByRole('checkbox', { name: '选择任务 批量片B' }))

    const batchBar = await screen.findByTestId('downloads-batch-bar')
    expect(batchBar).toHaveTextContent('已选 2 项')
    expect(batchBar).toHaveTextContent('批量暂停')
    expect(batchBar).toHaveTextContent('批量恢复')
    expect(batchBar).toHaveTextContent('批量删除')
    expect(batchBar).toHaveTextContent('取消')

    // 3. 点击「批量删除」走 DangerConfirmDialog 二次确认并并发删除
    fireEvent.click(screen.getByRole('button', { name: '批量删除' }))
    expect(await screen.findByRole('alertdialog')).toHaveTextContent('批量删除 2 个下载任务？')
    expect(deleteSpy).not.toHaveBeenCalled()

    fireEvent.click(screen.getByRole('button', { name: /批量删除并删文件 \(2\)|仅删除任务 \(2\)/ }))
    await waitFor(() => {
      expect(deleteSpy).toHaveBeenCalledTimes(2)
    })
  })

  it('Batch UI 3：空态直接提供内联主按钮且单屏唯一 primary，下载与上传速率具备 tabular-nums', async () => {
    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') return []
      if (path === 'download/') return []
      return []
    })

    const { container, unmount } = renderDownloads()
    expect(await screen.findByText('暂无进行中的下载任务')).toBeInTheDocument()
    expect(screen.queryByText(/点击右上角/)).toBeNull()

    const primaryBtns = Array.from(container.querySelectorAll('button')).filter(btn =>
      btn.className.split(/\s+/).includes('bg-[var(--accent-primary)]'),
    )
    expect(primaryBtns).toHaveLength(1)
    expect(primaryBtns[0]).toHaveTextContent('添加种子')
    unmount()

    vi.spyOn(api, 'get').mockImplementation(async path => {
      if (path === 'download/clients') return [{ name: 'qB', type: 'qbittorrent' }]
      if (path === 'download/') {
        return [
          {
            hash: 'h-speed',
            title: '速度测试片',
            name: 'Speed.Test.2026.mkv',
            progress: 20,
            state: 'downloading',
            size: 1024 * 1024,
            save_path: '/downloads',
            downloader: 'qB',
            dlspeed: '2.5 MB/s',
            upspeed: '512 KB/s',
          },
        ]
      }
      return []
    })

    renderDownloads()
    const dlTexts = await screen.findAllByText('2.5 MB/s')
    const upTexts = screen.getAllByText('512 KB/s')
    expect(dlTexts.length).toBeGreaterThanOrEqual(1)
    expect(upTexts.length).toBeGreaterThanOrEqual(1)
    for (const el of [...dlTexts, ...upTexts]) {
      expect(el.className).toContain('tabular-nums')
    }
  })
})
