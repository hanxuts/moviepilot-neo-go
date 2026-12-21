import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { describe, expect, it, vi } from 'vitest'
import HistoryPage from './HistoryPage'
import { toast } from '@/design-system'
import { api } from '@/lib/api/client'

describe('HistoryPage 实时上传与秒传置顶记录行', () => {
  it('将进行中的 115 上传任务直接作为置顶行融入表格，不再渲染顶部独立横幅', async () => {
    const getSpy = vi.spyOn(api, 'get').mockImplementation((url: string) => {
      if (url === 'transfer/queue') {
        return Promise.resolve([
          {
            key: 'upload-1',
            title: '光阴之外',
            type: '电视剧',
            seasons: 'S01',
            episodes: 'E52',
            category: '国漫',
            quality: '2160p',
            src: '/media/Raw/Beyond.Time.S01E52.2160p.mkv',
            dest: 'Anime/国漫/光阴之外 (2025)/Season 01/光阴之外 - S01E52 - [2160p] WEB-DL.H265.HQ.AAC-ADWeb.mkv',
            mode: 'upload_115',
            state: 'uploading',
            stage_label: '115 上传中',
            uploaded_bytes: 1600 * 1024 * 1024,
            total_bytes: 3500 * 1024 * 1024,
            progress: 44.3,
            speed_bps: 38 * 1024 * 1024,
            eta_seconds: 53,
            part_num: 26,
            total_parts: 57,
            can_cancel: true,
          },
        ]) as never
      }
      if (url === 'history/transfer') {
        return Promise.resolve({
          data: {
            list: [
              {
                id: 101,
                title: '轻松熊',
                type: '电视剧',
                seasons: 'S01',
                episodes: 'E36',
                category: '日番',
                src: '/media/Raw/Rilakkuma.S01E36.1080p.mkv',
                src_storage: 'local',
                dest: 'Anime/日番/轻松熊/Season 01/轻松熊 - S01E36 - [1080p].mkv',
                dest_storage: 'u115',
                mode: 'rapid_115',
                status: true,
                date: '2026-12-12 10:15:00',
              },
              {
                id: 102,
                title: '不擅交际的未亡人雪女与诅咒戒指',
                type: '电视剧',
                seasons: 'S01',
                episodes: 'E05',
                category: '日番',
                image: 'https://image.tmdb.org/t/p/w500/example.jpg',
                src: '/media/Raw/SnowWoman.S01E05.1080p.mkv',
                src_storage: 'local',
                dest: 'Anime/日番/不擅交际的未亡人雪女与诅咒戒指/Season 01/不擅交际的未亡人雪女与诅咒戒指 - S01E05 - [1080p].mkv',
                dest_storage: 'u115',
                mode: 'rapid_115',
                status: true,
                date: '2026-12-12 10:12:00',
              },
            ],
            total: 2,
          },
        }) as never
      }
      return Promise.resolve([]) as never
    })

    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <HistoryPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    const activeRow = await screen.findByTestId('history-active-transfer-row')
    expect(activeRow.tagName).toBe('TR')
    expect(screen.queryByTestId('history-live-upload-panel')).toBeNull()
    expect(within(activeRow).getByText('光阴之外')).toBeTruthy()
    expect(within(activeRow).getByText('S01E52')).toBeTruthy()
    expect(within(activeRow).getByText('44.3%')).toBeTruthy()
    expect(within(activeRow).getByText('115 上传中')).toBeTruthy()
    expect(within(activeRow).getByRole('progressbar')).toBeTruthy()
    // 去海报高密度排版：不渲染海报 img，长日番片名与季集完整展示
    expect(document.querySelectorAll('table img').length).toBe(0)
    expect(screen.getAllByText('不擅交际的未亡人雪女与诅咒戒指').length).toBeGreaterThanOrEqual(1)
    expect(screen.getAllByText('S01E05').length).toBeGreaterThanOrEqual(1)

    getSpy.mockRestore()
  })

  it('批量重新整理不沿用首条旧 TMDB ID、季号与指定集数，支持右栏独立列表与后台加入整理队列', async () => {
    const getSpy = vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'history/transfer') {
        return {
          success: true,
          data: {
            list: [
              {
                id: 301,
                src: '/media/Raw/Anime/Show.S01E01.mkv',
                src_storage: 'local',
                dest: '/media/TV/Wrong/S01E01.mkv',
                dest_storage: 'u115',
                type: '电视剧',
                title: 'Kimi ga Shinu made Koi wo Shitai',
                tmdbid: 338046,
                seasons: 'S01',
                episodes: 'E01',
                mode: 'move',
                status: true,
              },
              {
                id: 302,
                src: '/media/Raw/Anime/Show.S01E02.mkv',
                src_storage: 'local',
                dest: '/media/TV/Wrong/S01E02.mkv',
                dest_storage: 'u115',
                type: '电视剧',
                title: 'Kimi ga Shinu made Koi wo Shitai',
                tmdbid: 338046,
                seasons: 'S01',
                episodes: 'E02',
                mode: 'move',
                status: true,
              },
            ],
            total: 2,
          },
        }
      }
      if (path === 'transfer/queue') return []
      if (path === 'transfer/name') return { success: true, data: { name: '' } }
      return { data: [] }
    })
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({
      success: true,
      message: '已添加 2 项到整理列表，正在后台顺序整理',
      data: { background: true, queued: 2 },
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <HistoryPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findAllByText('Kimi ga Shinu made Koi wo Shitai')).toBeTruthy()
    const checkboxes = screen.getAllByRole('checkbox')
    fireEvent.click(checkboxes[1])
    fireEvent.click(checkboxes[2])
    fireEvent.click(screen.getByRole('button', { name: /重新整理/ }))

    const dialog = await screen.findByRole('dialog')
    // 批量重新整理不沿用首条旧 TMDB ID、季号与集数，默认开启「清理原目标」
    expect(within(dialog).queryByDisplayValue('338046')).toBeNull()
    expect(within(dialog).queryByDisplayValue('01')).toBeNull()
    const cleanupLabel = within(dialog).getByText('清理原目标')
    expect(cleanupLabel).toBeTruthy()
    // 多文件右栏采用独立「实时预览 / 待整理 2」标签页，点击可完整查看待整理清单
    const queueTab = within(dialog).getByRole('tab', { name: /待整理.*2/ })
    fireEvent.click(queueTab)
    expect(within(dialog).getByTestId('reorganize-queue-list')).toBeTruthy()
    expect(within(dialog).getByText('Show.S01E02.mkv')).toBeTruthy()

    // 点击「加入整理队列」以 background: true + cleanup_old_dest: true 后台整理，提交时不锁死旧 ID
    fireEvent.click(within(dialog).getByRole('button', { name: /加入整理队列/ }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith(
        'transfer/manual',
        expect.objectContaining({
          background: true,
          cleanup_old_dest: true,
          tmdbid: undefined,
          media_id: undefined,
          season: undefined,
          episodes: undefined,
          episode_detail: undefined,
          logids: [301, 302],
        }),
      )
    })

    // 再次打开弹窗并关闭「清理原目标」，验证透传 cleanup_old_dest: false
    fireEvent.click(screen.getAllByRole('checkbox')[1])
    fireEvent.click(screen.getByRole('button', { name: /重新整理/ }))
    const dialog2 = await screen.findByRole('dialog')
    fireEvent.click(within(dialog2).getByText('清理原目标'))
    fireEvent.click(within(dialog2).getByRole('button', { name: /执行整理/ }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenLastCalledWith(
        'transfer/manual',
        expect.objectContaining({
          cleanup_old_dest: false,
          reorganize: true,
        }),
      )
    })

    getSpy.mockRestore()
    postSpy.mockRestore()
  })

  it('分组模式 Shift 连选严格按当前可见渲染顺序切片，绝不越界误选无关分组或折叠分组', async () => {
    const getSpy = vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
      if (url === 'transfer/queue') return []
      if (url === 'history/transfer') {
        return {
          data: {
            list: [
              {
                id: 501,
                title: '作品A',
                type: '电视剧',
                seasons: 'S01',
                episodes: 'E01',
                src: '/media/Raw/ShowA.S01E01.mkv',
                dest: '/media/TV/ShowA/S01E01.mkv',
                status: true,
              },
              {
                id: 502,
                title: '作品B',
                type: '电视剧',
                seasons: 'S01',
                episodes: 'E01',
                src: '/media/Raw/ShowB.S01E01.mkv',
                dest: '/media/TV/ShowB/S01E01.mkv',
                status: true,
              },
              {
                id: 503,
                title: '作品A',
                type: '电视剧',
                seasons: 'S01',
                episodes: 'E02',
                src: '/media/Raw/ShowA.S01E02.mkv',
                dest: '/media/TV/ShowA/S01E02.mkv',
                status: true,
              },
              {
                id: 504,
                title: '作品C',
                type: '电视剧',
                seasons: 'S01',
                episodes: 'E01',
                src: '/media/Raw/ShowC.S01E01.mkv',
                dest: '/media/TV/ShowC/S01E01.mkv',
                status: true,
              },
            ],
            total: 4,
          },
        }
      }
      return []
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <HistoryPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await screen.findAllByText('作品A')
    fireEvent.click(screen.getByRole('button', { name: '切换分组视图' }))

    // 分组后可见顺序为：作品A(501, 503) -> 作品B(502) -> 作品C(504)
    const cbA = screen.getAllByRole('checkbox', { name: '选择 作品A' })
    const cbB = screen.getByRole('checkbox', { name: '选择 作品B' })
    const cbC = screen.getByRole('checkbox', { name: '选择 作品C' })

    // 点击 作品A 第 1 条，再 Shift+点击 作品A 第 2 条：仅选 作品A 两条，绝不误选原始下标夹在中间的 作品B
    fireEvent.click(cbA[0])
    fireEvent.click(cbA[1], { shiftKey: true })

    expect(screen.getByText('已选 2 项')).toBeTruthy()
    expect(cbA[0].getAttribute('data-state')).toBe('checked')
    expect(cbA[1].getAttribute('data-state')).toBe('checked')
    expect(cbB.getAttribute('data-state')).toBe('unchecked')
    expect(cbC.getAttribute('data-state')).toBe('unchecked')

    // 折叠 作品B 后，从 作品A 第 2 条 Shift+点击 作品C：跳过折叠组 作品B，仅多选 作品C（总计 3 项）
    fireEvent.click(screen.getByRole('button', { name: '收起 作品B' }))
    fireEvent.click(cbC, { shiftKey: true })

    expect(screen.getByText('已选 3 项')).toBeTruthy()
    expect(cbC.getAttribute('data-state')).toBe('checked')
    fireEvent.click(screen.getByRole('button', { name: '展开 作品B' }))
    expect(screen.getByRole('checkbox', { name: '选择 作品B' }).getAttribute('data-state')).toBe('unchecked')

    getSpy.mockRestore()
  })

  it('状态分段（失败）与关键词搜索支持正交叠加筛选', async () => {
    const getSpy = vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
      if (url === 'transfer/queue') return []
      if (url === 'history/transfer') {
        return {
          data: {
            list: [
              {
                id: 601,
                title: '光阴之外',
                type: '电视剧',
                seasons: 'S01',
                episodes: 'E09',
                src: '/media/Raw/Beyond.Time.S01E09.mkv',
                dest: '/media/TV/光阴之外/S01E09.mkv',
                status: false,
                errmsg: '115 秒传超时',
              },
            ],
            total: 1,
          },
        }
      }
      return []
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <HistoryPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await screen.findAllByText('光阴之外')

    // 点击桌面状态分段中的「失败」
    const desktopStatusGroup = screen.getByRole('radiogroup', { name: '按状态筛选' })
    fireEvent.click(within(desktopStatusGroup).getByRole('radio', { name: '失败' }))

    // 在搜索框输入关键词并回车
    const searchInput = screen.getByRole('combobox', { name: '搜索 (支持 * ? 通配符)' })
    fireEvent.change(searchInput, { target: { value: '光阴之外' } })
    fireEvent.keyDown(searchInput, { key: 'Enter' })

    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith(
        'history/transfer',
        expect.objectContaining({
          page: 1,
          status: 'false',
          title: '光阴之外',
        }),
      )
    })

    getSpy.mockRestore()
  })

  it('队列接口出错时弹窗展示 QueryErrorState 与重试按钮，而非伪装为空队列', async () => {
    const getSpy = vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
      if (url === 'transfer/queue') {
        throw new Error('队列服务连接超时')
      }
      if (url === 'history/transfer') {
        return { data: { list: [], total: 0 } }
      }
      return []
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <HistoryPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 打开整理队列弹窗
    fireEvent.click(screen.getByRole('button', { name: '整理队列' }))
    const dialog = await screen.findByRole('dialog')

    expect(await within(dialog).findByText('加载整理队列失败')).toBeTruthy()
    expect(within(dialog).getByText('队列服务连接超时')).toBeTruthy()
    expect(within(dialog).getByRole('button', { name: /重新加载/ })).toBeTruthy()
    expect(within(dialog).queryByText('当前整理队列为空')).toBeNull()

    getSpy.mockRestore()
  })

  it('正确渲染 upload_139 与 rapid_139 移动云盘传输模式标签', async () => {
    const getSpy = vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
      if (url === 'history/transfer') {
        return {
          data: {
            list: [
              {
                id: 901,
                src: '/downloads/Fight.Club.1999.1080p.mkv',
                src_storage: 'local',
                dest: '/media/电影/搏击俱乐部 (1999)/搏击俱乐部 (1999).mkv',
                dest_storage: 'u139',
                mode: 'upload_139',
                type: '电影',
                title: '搏击俱乐部',
                year: '1999',
                status: true,
                date: '2026-12-15 20:00:00',
              },
              {
                id: 902,
                src: '/downloads/Dune.2021.2160p.mkv',
                src_storage: 'local',
                dest: '/media/电影/沙丘 (2021)/沙丘 (2021).mkv',
                dest_storage: 'u139',
                mode: 'rapid_139',
                type: '电影',
                title: '沙丘',
                year: '2021',
                status: true,
                date: '2026-12-15 20:05:00',
              },
            ],
            total: 2,
          },
        }
      }
      return []
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <HistoryPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect((await screen.findAllByText('移动云盘上传')).length).toBeGreaterThan(0)
    expect((await screen.findAllByText('移动云盘秒传')).length).toBeGreaterThan(0)

    getSpy.mockRestore()
  })

  it('勾选记录后呈现底部浮动批量栏，展开单条记录渲染 3 步状态生命线与 /logs?domain=transfer 直达入口', async () => {
    const getSpy = vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
      if (url === 'transfer/queue') return []
      if (url === 'history/transfer') {
        return {
          data: {
            list: [
              {
                id: 951,
                src: '/downloads/Frieren.S01E01.mkv',
                src_storage: 'local',
                dest: '/media/Anime/Frieren/S01E01.mkv',
                dest_storage: 'u115',
                strm_path: '/strm/Anime/Frieren/S01E01.strm',
                mode: 'rapid_115',
                type: '电视剧',
                title: '葬送的芙莉莲',
                seasons: 'S01',
                episodes: 'E01',
                status: true,
                date: '2026-12-18 12:00:00',
              },
            ],
            total: 1,
          },
        }
      }
      return []
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <HistoryPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await screen.findAllByText('葬送的芙莉莲')

    // 勾选记录 -> 底部浮动批量栏出现
    fireEvent.click(screen.getByRole('checkbox', { name: '选择 葬送的芙莉莲' }))
    const floatingBar = await screen.findByTestId('history-floating-batch-bar')
    expect(within(floatingBar).getByText('已选 1 项')).toBeTruthy()
    expect(within(floatingBar).getByRole('button', { name: /重新整理/ })).toBeTruthy()
    expect(within(floatingBar).getByRole('button', { name: /删除/ })).toBeTruthy()
    fireEvent.click(within(floatingBar).getByRole('button', { name: '取消' }))
    expect(screen.queryByTestId('history-floating-batch-bar')).toBeNull()

    // 展开单条记录 -> 渲染 3 步状态生命线（源文件 → 整理/移动 → STRM/入库）及 /logs?domain=transfer 链接
    const expandButtons = screen.getAllByRole('button', { name: '展开完整路径' })
    fireEvent.click(expandButtons[0])
    const lifeline = await screen.findByTestId('transfer-lifeline-951')
    expect(within(lifeline).getByText('源文件')).toBeTruthy()
    expect(within(lifeline).getByText('整理/移动')).toBeTruthy()
    expect(within(lifeline).getByText('STRM/入库')).toBeTruthy()
    expect(within(lifeline).getByText(/已生成 STRM/)).toBeTruthy()
    const logLink = within(lifeline).getByRole('link', { name: /查看相关日志/ })
    expect(logLink.getAttribute('href')).toContain('/logs?domain=transfer')

    getSpy.mockRestore()
  })

  it('Batch UI 3：搜索框右置 <kbd>/</kbd> 且输入非空隐去，路径与时间戳列具备 tabular-nums', async () => {
    const getSpy = vi.spyOn(api, 'get').mockImplementation(async (url: string) => {
      if (url === 'history/transfer') {
        return {
          data: {
            list: [
              {
                id: 960,
                src: '/downloads/Show.S02E08.mkv',
                src_storage: 'local',
                dest: '/media/TV/Show/S02/Show S02E08.mkv',
                dest_storage: 'local',
                mode: 'link',
                type: '电视剧',
                title: '示例剧集',
                seasons: 'S02',
                episodes: 'E08',
                status: true,
                date: '2026-12-18 12:34:56',
              },
            ],
            total: 1,
          },
        }
      }
      return []
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <HistoryPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await screen.findAllByText('示例剧集')
    const searchInput = screen.getByRole('combobox', { name: '搜索 (支持 * ? 通配符)' })
    expect(searchInput.getAttribute('placeholder')).toBe('搜索片名或路径（支持 * ?）')
    expect(searchInput.parentElement?.querySelector('kbd')?.textContent).toBe('/')
    fireEvent.change(searchInput, { target: { value: 'S02E08' } })
    expect(searchInput.parentElement?.querySelector('kbd')).toBeNull()

    const epBadge = screen.getAllByText('S02E08')[0]
    expect(epBadge.className).toContain('tabular-nums')
    const timeCell = screen.getByTitle('2026-12-18 12:34:56')
    expect(timeCell.className).toContain('tabular-nums')

    getSpy.mockRestore()
  })

  it('删除确认弹窗展示待删范围摘要，并在返回多条 warnings 时合并提示不丢弃', async () => {
    const getSpy = vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'history/transfer') {
        return {
          success: true,
          data: {
            list: [
              {
                id: 1581,
                src: '/downloads/TV/Demo.S01E01.mkv',
                src_storage: 'local',
                dest: '/media/TV/Demo (2025)/Season 01/Demo - S01E01.mkv',
                dest_storage: 'local',
                mode: 'move',
                type: '电视剧',
                title: '范围摘要演示剧',
                seasons: 'S01',
                episodes: 'E01',
                status: true,
                date: '2026-12-20 09:00:00',
              },
            ],
            total: 1,
          },
        }
      }
      return []
    })
    const deleteSpy = vi.spyOn(api, 'delete').mockResolvedValue({
      success: true,
      data: {
        id: 1581,
        warnings: ['下载器[qb]种子仍含其他未删除正片文件，已保留做种任务', '本地保存目录不可访问已跳过删种'],
      },
    } as never)
    const warnSpy = vi.spyOn(toast, 'warning').mockImplementation(() => '')

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <HistoryPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await screen.findAllByText('范围摘要演示剧')
    const checkboxes = screen.getAllByRole('checkbox')
    fireEvent.click(checkboxes[1])
    fireEvent.click(screen.getByRole('button', { name: /删除/ }))

    const scopeSummary = await screen.findByTestId('history-delete-scope-summary')
    expect(within(scopeSummary).getByText(/历史记录（1 条）/)).toBeTruthy()
    expect(within(scopeSummary).queryByText('源文件与关联种子')).toBeNull()
    expect(within(scopeSummary).queryByText('媒体库文件')).toBeNull()

    fireEvent.click(screen.getByRole('switch', { name: '同时删除源文件' }))
    fireEvent.click(screen.getByRole('switch', { name: '同时删除媒体库文件' }))

    expect(within(scopeSummary).getByText('源文件与关联种子')).toBeTruthy()
    expect(within(scopeSummary).getByText('媒体库文件')).toBeTruthy()

    fireEvent.click(screen.getByRole('button', { name: /彻底删除记录与全部文件/ }))

    await waitFor(() => {
      expect(deleteSpy).toHaveBeenCalledWith('history/transfer', {
        params: {
          id: 1581,
          logid: 1581,
          deletesrc: true,
          deletedest: true,
        },
      })
    })
    await waitFor(() => {
      expect(warnSpy).toHaveBeenCalledTimes(1)
    })
    const warnMsg = String(warnSpy.mock.calls[0]?.[0] || '')
    expect(warnMsg).toContain('共 2 条提示')
    expect(warnMsg).toContain('仍含其他未删除正片文件')
    expect(warnMsg).toContain('本地保存目录不可访问')

    warnSpy.mockRestore()
    deleteSpy.mockRestore()
    getSpy.mockRestore()
  })

  it('本地跨盘移动与刮削阶段置顶活跃行展示实时进度、速率与阶段徽标', async () => {
    const getSpy = vi.spyOn(api, 'get').mockImplementation((url: string) => {
      if (url === 'transfer/queue') {
        return Promise.resolve([
          {
            key: 'local-move-1',
            title: '凡人修仙传',
            type: '电视剧',
            seasons: 'S01',
            episodes: 'E205',
            src: '/media/TV/Mortal.S01E205.mkv',
            dest: 'TV/凡人修仙传/Season 01/凡人修仙传 - S01E205.mkv',
            src_storage: 'local',
            dest_storage: 'local',
            mode: 'move',
            state: 'moving',
            stage_label: '正在跨盘移动',
            uploaded_bytes: 1200 * 1024 * 1024,
            total_bytes: 2400 * 1024 * 1024,
            progress: 50.0,
            speed_bps: 120 * 1024 * 1024,
            eta_seconds: 10,
          },
          {
            key: 'local-scrape-2',
            title: '火旺',
            type: '电视剧',
            seasons: 'S01',
            episodes: 'E05',
            src: '/media/TV/HuoWang.S01E05.mkv',
            dest: 'TV/火旺/Season 01/火旺 - S01E05.mkv',
            src_storage: 'local',
            dest_storage: 'local',
            mode: 'move',
            state: 'completing',
            stage_label: '正在刮削元数据',
            total_bytes: 1800 * 1024 * 1024,
            progress: 100,
          },
        ]) as never
      }
      if (url === 'history/transfer') {
        return Promise.resolve({ data: { list: [], total: 0 } }) as never
      }
      return Promise.resolve([]) as never
    })

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <HistoryPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    const activeRows = await screen.findAllByTestId('history-active-transfer-row')
    expect(activeRows.length).toBe(2)
    expect(within(activeRows[0]).getByText('凡人修仙传')).toBeTruthy()
    expect(within(activeRows[0]).getByText('正在跨盘移动')).toBeTruthy()
    expect(within(activeRows[0]).getByText('50.0%')).toBeTruthy()
    expect(within(activeRows[0]).getByText(/120\.0 MB\/s/)).toBeTruthy()
    expect(within(activeRows[1]).getByText('火旺')).toBeTruthy()
    expect(within(activeRows[1]).getAllByText('正在刮削元数据').length).toBeGreaterThanOrEqual(1)

    getSpy.mockRestore()
  })

  it('LOOP10-06: 删除最后一页末条记录后自动将页码钳制回 totalPages，不停留在越界空页', async () => {
    let items = Array.from({ length: 51 }, (_, idx) => ({
      id: idx + 1,
      title: `示例影片-${idx + 1}`,
      type: '电影',
      src: `/downloads/movie-${idx + 1}.mkv`,
      src_storage: 'local',
      dest: `/media/movie-${idx + 1}.mkv`,
      dest_storage: 'local',
      mode: 'move',
      status: true,
      date: '2026-12-20 10:00:00',
    }))

    const requestedPages: number[] = []
    const getSpy = vi.spyOn(api, 'get').mockImplementation((async (url: string, params?: Record<string, any>) => {
      if (url === 'transfer/queue') return []
      if (url === 'history/transfer') {
        const p = Number(params?.page || 1)
        const c = Number(params?.count || 50)
        requestedPages.push(p)
        const start = (p - 1) * c
        return {
          data: {
            list: items.slice(start, start + c),
            total: items.length,
          },
        }
      }
      return []
    }) as any)

    const delSpy = vi.spyOn(api, 'delete').mockImplementation((async (url: string, opts?: any) => {
      if (url === 'history/transfer') {
        const targetId = Number(opts?.params?.id)
        items = items.filter(it => it.id !== targetId)
        return { success: true }
      }
      return { success: true }
    }) as any)

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <HistoryPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 第 1 页加载后翻到第 2 页（仅 1 条：示例影片-51）
    expect(await screen.findAllByText('示例影片-1')).toBeTruthy()
    fireEvent.click(screen.getAllByRole('button', { name: '下一页' })[0])
    expect(await screen.findAllByText('示例影片-51')).toBeTruthy()

    // 勾选第 2 页最后 1 条并点击批量删除确认
    fireEvent.click(screen.getByRole('checkbox', { name: '选择 示例影片-51' }))
    fireEvent.click(screen.getByRole('button', { name: '删除' }))
    const dialog = await screen.findByRole('dialog')
    fireEvent.click(within(dialog).getByRole('button', { name: /仅删除记录/ }))

    // 自动回退到第 1 页并重新展示第 1 页记录，不显示 51 - 50 或空列表
    await waitFor(() => {
      expect(screen.getAllByText('示例影片-1').length).toBeGreaterThanOrEqual(1)
    })
    expect(screen.queryByText(/51\s*-\s*50/)).toBeNull()
    expect(requestedPages[requestedPages.length - 1]).toBe(1)

    getSpy.mockRestore()
    delSpy.mockRestore()
  })

  it('LOOP10-07: 首屏挂载 300ms 内翻到第 2 页不会被初始空搜索防抖定时器踢回第 1 页', async () => {
    const items = Array.from({ length: 60 }, (_, idx) => ({
      id: idx + 1,
      title: `示例剧集-${idx + 1}`,
      type: '电视剧',
      src: `/downloads/ep-${idx + 1}.mkv`,
      src_storage: 'local',
      dest: `/media/ep-${idx + 1}.mkv`,
      dest_storage: 'local',
      mode: 'move',
      status: true,
      date: '2026-12-20 10:00:00',
    }))
    const requestedPages: number[] = []
    const getSpy = vi.spyOn(api, 'get').mockImplementation((async (url: string, params?: Record<string, any>) => {
      if (url === 'transfer/queue') return []
      if (url === 'history/transfer') {
        const p = Number(params?.page || 1)
        const c = Number(params?.count || 50)
        requestedPages.push(p)
        const start = (p - 1) * c
        return { data: { list: items.slice(start, start + c), total: items.length } }
      }
      return []
    }) as any)

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <HistoryPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 挂载后立刻翻到第 2 页（处于 300ms 防抖窗口内）
    expect(await screen.findAllByText('示例剧集-1')).toBeTruthy()
    fireEvent.click(screen.getAllByRole('button', { name: '下一页' })[0])
    expect(await screen.findAllByText('示例剧集-51')).toBeTruthy()

    // 等待超过 300ms 防抖窗口，页码必须依然停留在第 2 页而不回弹第 1 页
    await new Promise(resolve => setTimeout(resolve, 400))
    expect(screen.getAllByText('示例剧集-51').length).toBeGreaterThanOrEqual(1)
    expect(requestedPages).toEqual([1, 2])

    getSpy.mockRestore()
  })
})
