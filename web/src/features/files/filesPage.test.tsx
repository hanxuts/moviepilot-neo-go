import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import type { FileItem } from '@/lib/api/types'
import { useUIStore } from '@/stores/uiStore'

const FILE_ITEMS: FileItem[] = [
  { storage: 'local', type: 'dir', name: 'Movies', path: '/Movies' },
  {
    storage: 'local',
    type: 'file',
    name: 'Demo.2024.1080p.mkv',
    path: '/Demo.2024.1080p.mkv',
    extension: 'mkv',
    size: 2048,
    modify_time: 1_700_000_000,
    pickcode: 'abc123pick',
  },
]

const apiGetMock = vi.fn()
const apiPostMock = vi.fn()
const copyTextMock = vi.fn(async (_text: string) => true)

vi.mock('@/lib/api/client', () => ({
  api: {
    get: (...args: unknown[]) => apiGetMock(...args),
    post: (...args: unknown[]) => apiPostMock(...args),
  },
  apiRequest: vi.fn(),
}))

vi.mock('@/lib/clipboard', () => ({
  copyTextToClipboard: (text: string) => copyTextMock(text),
}))

import FilesPage from './FilesPage'
import { FileInfoDrawer } from './FileInfoDrawer'
import { ReorganizeDialog } from './ReorganizeDialog'
import { ScrapeDialog } from './ScrapeDialog'
import { StoragePathPickerDialog } from './StoragePathPickerDialog'

function resetDefaultApiMocks() {
  apiGetMock.mockImplementation(async (path: string) => {
    if (path === 'system/setting/public/Storages') return { data: { value: [] } }
    if (path === 'system/setting/Directories') return { data: { value: [] } }
    if (path.startsWith('user/config/')) return {}
    if (path === 'storage/usage/u115') return { configured: false }
    if (path.startsWith('media/groups/')) return []
    if (path === 'transfer/name') return { success: true, data: { name: '' } }
    return null
  })
  apiPostMock.mockImplementation(async (path: string, payload?: { path?: string }) => {
    if (path === 'storage/list') return payload?.path === '/' ? FILE_ITEMS : []
    return { success: true }
  })
}

function renderPage(withRouter = false) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  const ui = <FilesPage />
  return render(
    <QueryClientProvider client={client}>
      {withRouter ? <MemoryRouter>{ui}</MemoryRouter> : ui}
    </QueryClientProvider>,
  )
}

beforeEach(() => {
  vi.clearAllMocks()
  useUIStore.setState({ privacyMode: false })
  resetDefaultApiMocks()
})

afterEach(() => {
  cleanup()
  useUIStore.setState({ privacyMode: false })
})

describe('FilesPage 行交互与无障碍', () => {
  it('单击非图片文件打开文件信息侧栏而非整理弹窗', async () => {
    renderPage()
    const nameBtn = await screen.findByRole('button', { name: 'Demo.2024.1080p.mkv' })
    fireEvent.click(nameBtn)
    const drawer = await screen.findByRole('dialog', { name: '文件信息' })
    expect(within(drawer).getByText('/Demo.2024.1080p.mkv')).toBeInTheDocument()
    expect(within(drawer).getByRole('button', { name: '复制完整路径' })).toBeInTheDocument()
    expect(within(drawer).getByRole('button', { name: /整理/ })).toBeInTheDocument()
    expect(within(drawer).getByRole('button', { name: /刮削/ })).toBeInTheDocument()
    expect(screen.queryAllByRole('dialog')).toHaveLength(1)
  })

  it('行内露出手动整理 / 识别媒体 / 重命名 +「更多」菜单（含原地刮削与删除）', async () => {
    renderPage()
    await screen.findByRole('button', { name: 'Demo.2024.1080p.mkv' })
    expect(screen.getByRole('button', { name: '手动整理 Demo.2024.1080p.mkv' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '识别媒体 Demo.2024.1080p.mkv' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '重命名 Demo.2024.1080p.mkv' })).toBeInTheDocument()

    const moreTriggers = screen.getAllByRole('button', { name: '更多操作：Demo.2024.1080p.mkv' })
    // 桌面「更多」+ 移动端三点菜单
    expect(moreTriggers).toHaveLength(2)
    fireEvent.keyDown(moreTriggers[0], { key: 'Enter' })
    const menu = await screen.findByRole('menu')
    const labels = within(menu)
      .getAllByRole('menuitem')
      .map(el => el.textContent?.trim())
    expect(labels).toEqual(['文件信息', '下载文件', '原地刮削', '删除'])
  })

  it('目录树箭头、搜索框与工具栏图标按钮具备可读名称，且零 div[role="button"] 嵌套交互', async () => {
    const { container } = renderPage()
    expect(screen.getByRole('heading', { level: 1, name: '文件管理' })).toBeInTheDocument()
    const arrow = await screen.findByRole('button', { name: '展开 Movies' })
    expect(arrow).toHaveAttribute('aria-expanded', 'false')
    expect(screen.getByRole('tree', { name: '目录结构' })).toBeInTheDocument()
    expect(container.querySelectorAll('div[role="button"]')).toHaveLength(0)

    // 键盘方向键导航目录树：ArrowDown 从根目录移到 Movies，ArrowRight 展开 Movies
    const rootTreeBtn = screen.getByRole('button', { name: /本地存储 \(\/\)/ })
    rootTreeBtn.focus()
    fireEvent.keyDown(screen.getByRole('tree', { name: '目录结构' }), { key: 'ArrowDown' })
    const moviesTreeBtn = screen.getByRole('button', { name: '目录 Movies' })
    expect(document.activeElement).toBe(moviesTreeBtn)
    fireEvent.keyDown(screen.getByRole('tree', { name: '目录结构' }), { key: 'ArrowRight' })
    await waitFor(() => {
      expect(screen.getByRole('button', { name: '收起 Movies' })).toHaveAttribute('aria-expanded', 'true')
    })

    const filterInput = screen.getByRole('textbox', { name: /按名称过滤/ })
    expect(filterInput).toBeInTheDocument()
    // 按 `/` 快捷聚焦目录过滤框
    fireEvent.keyDown(window, { key: '/' })
    expect(document.activeElement).toBe(filterInput)

    for (const name of ['根目录', '输入路径跳转', '新建文件夹', '刷新目录树', '区分大小写', '更多目录操作']) {
      expect(screen.getByRole('button', { name })).toBeInTheDocument()
    }
    // 低频目录动作收敛进「更多目录操作」菜单
    fireEvent.keyDown(screen.getByRole('button', { name: '更多目录操作' }), { key: 'Enter' })
    const moreMenu = await screen.findByRole('menu')
    expect(within(moreMenu).getByRole('menuitem', { name: /刷新目录/ })).toBeInTheDocument()
    expect(within(moreMenu).getByRole('menuitem', { name: /默认路径与快捷目录/ })).toBeInTheDocument()
  })

  it('隐私模式全覆盖 .mp-privacy 且抑制敏感原生 title', async () => {
    useUIStore.setState({ privacyMode: true })
    renderPage()
    const nameBtn = await screen.findByRole('button', { name: 'Demo.2024.1080p.mkv' })
    expect(nameBtn.getAttribute('title')).toBeNull()
    expect(nameBtn.querySelector('.mp-privacy')).toBeTruthy()
    expect(screen.getByRole('button', { name: '手动整理 Demo.2024.1080p.mkv' })).toHaveAttribute('title', '手动整理')
  })

  it('未授权 115 空态文案清晰并提供直达 /cloud 的授权入口', async () => {
    apiPostMock.mockImplementation(async (path: string, payload?: { storage?: string; path?: string }) => {
      if (path === 'storage/list') {
        return payload?.storage === 'u115' ? [] : FILE_ITEMS
      }
      return { success: true }
    })
    renderPage(true)
    await screen.findByRole('button', { name: 'Demo.2024.1080p.mkv' })
    fireEvent.keyDown(screen.getByRole('button', { name: '本地存储' }), { key: 'Enter' })
    const u115Item = await screen.findByRole('menuitem', { name: /115 网盘/ })
    fireEvent.click(u115Item)
    expect(await screen.findByText('尚未完成 115 网盘授权')).toBeInTheDocument()
    expect(screen.getByText('请前往「云盘与 STRM」完成 115 Open 授权后再浏览云盘目录')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /前往 115 授权/ })).toBeInTheDocument()
  })

  it('重命名按 Enter 复用同名校验不发请求，且识别媒体防慢请求竞态覆盖', async () => {
    let resolveFirst!: (val: unknown) => void
    let resolveSecond!: (val: unknown) => void
    let callCount = 0
    apiGetMock.mockImplementation((path: string) => {
      if (path === 'system/setting/public/Storages') return Promise.resolve({ data: { value: [] } })
      if (path === 'system/setting/Directories') return Promise.resolve({ data: { value: [] } })
      if (path.startsWith('user/config/')) return Promise.resolve({})
      if (path === 'media/recognize_file') {
        callCount += 1
        return new Promise(resolve => {
          if (callCount === 1) resolveFirst = resolve
          else resolveSecond = resolve
        })
      }
      return Promise.resolve(null)
    })

    renderPage()
    await screen.findByRole('button', { name: 'Demo.2024.1080p.mkv' })

    // 1. 打开重命名弹窗，未改动直接按 Enter 不应触发 storage/rename
    fireEvent.click(screen.getByRole('button', { name: '重命名 Demo.2024.1080p.mkv' }))
    const renameInput = await screen.findByLabelText('新名称')
    fireEvent.keyDown(renameInput, { key: 'Enter' })
    expect(apiPostMock).not.toHaveBeenCalledWith('storage/rename', expect.anything())
    fireEvent.click(screen.getByRole('button', { name: '取消' }))

    // 2. 连续触发两次识别：先关闭再触发第二次，让第二次先返回、第一次慢返回不应覆盖
    fireEvent.click(screen.getByRole('button', { name: '识别媒体 Demo.2024.1080p.mkv' }))
    await screen.findByRole('dialog', { name: '媒体识别结果' })
    fireEvent.click(screen.getAllByRole('button', { name: '关闭' })[0])

    fireEvent.click(screen.getByRole('button', { name: '识别媒体 Movies' }))
    await screen.findByRole('dialog', { name: '媒体识别结果' })

    resolveSecond({ media_info: { title: '最新识别结果', year: '2025' } })
    expect(await screen.findByText('最新识别结果')).toBeInTheDocument()

    resolveFirst({ media_info: { title: '过期慢请求结果', year: '2020' } })
    await waitFor(() => {
      expect(screen.queryByText('过期慢请求结果')).toBeNull()
      expect(screen.getByText('最新识别结果')).toBeInTheDocument()
    })
  })

  it('批量删除支持实时进度、可中止剩余任务并展示逐项汇总', async () => {
    let deleteCall = 0
    let resolveFirstDelete!: (val: unknown) => void
    apiPostMock.mockImplementation((path: string, payload?: { path?: string }) => {
      if (path === 'storage/list') return Promise.resolve(payload?.path === '/' ? FILE_ITEMS : [])
      if (path === 'storage/delete') {
        deleteCall += 1
        if (deleteCall === 1) {
          return new Promise(resolve => {
            resolveFirstDelete = resolve
          })
        }
        return Promise.resolve({ success: true })
      }
      return Promise.resolve({ success: true })
    })

    renderPage()
    await screen.findByRole('button', { name: 'Demo.2024.1080p.mkv' })
    fireEvent.click(screen.getByRole('button', { name: /多选/ }))
    fireEvent.click(screen.getByRole('button', { name: '全选' }))
    fireEvent.click(screen.getAllByRole('button', { name: /删除/ })[0])

    expect(screen.queryByLabelText(/输入 .* 以确认/)).toBeNull()
    const confirmBtn = await screen.findByRole('button', { name: '永久删除 2 项' })
    expect(confirmBtn).not.toBeDisabled()
    fireEvent.click(confirmBtn)

    expect(await screen.findByText('已完成 0 / 2')).toBeInTheDocument()
    const stopBtn = screen.getByRole('button', { name: /停止剩余任务/ })
    fireEvent.click(stopBtn)
    resolveFirstDelete({ success: true })

    expect(await screen.findByText('删除任务结果')).toBeInTheDocument()
    expect(screen.getByText('已手动停止')).toBeInTheDocument()
    expect(deleteCall).toBe(1)
  })
})

describe('FileInfoDrawer', () => {
  it('操作按钮复用传入的处理函数，复制路径复用 copyTextToClipboard 并受隐私模式保护', async () => {
    useUIStore.setState({ privacyMode: true })
    const handlers = {
      onTransfer: vi.fn(),
      onScrape: vi.fn(),
      onRecognize: vi.fn(),
      onRename: vi.fn(),
      onMove: vi.fn(),
      onDownload: vi.fn(),
      onDelete: vi.fn(),
    }
    const item = FILE_ITEMS[1]
    render(
      <FileInfoDrawer
        item={item}
        storageName="本地存储"
        isLocalFile
        downloading={false}
        onOpenChange={() => {}}
        {...handlers}
      />,
    )
    const drawer = await screen.findByRole('dialog', { name: '文件信息' })
    expect(within(drawer).getByText(item.name)).toHaveClass('mp-privacy')
    expect(within(drawer).getByText(item.path)).toHaveClass('mp-privacy')
    expect(within(drawer).getByText('abc123pick')).toHaveClass('mp-privacy')

    fireEvent.click(within(drawer).getByRole('button', { name: '复制完整路径' }))
    await waitFor(() => {
      expect(copyTextMock).toHaveBeenCalledWith(item.path)
    })

    const click = (name: RegExp) => fireEvent.click(within(drawer).getByRole('button', { name }))
    click(/^整理$/)
    click(/^刮削$/)
    click(/识别媒体/)
    click(/重命名/)
    click(/移动到/)
    click(/下载文件/)
    click(/删除/)
    await waitFor(() => {
      for (const fn of Object.values(handlers)) expect(fn).toHaveBeenCalledWith(item)
    })
  })
})

describe('ReorganizeDialog 安全默认值与键盘可达联想', () => {
  it('默认采用自动按目录规则（不硬编码 115 与移动），目标目录联想支持方向键/Enter/Escape 键盘选择', async () => {
    apiGetMock.mockImplementation(async (path: string) => {
      if (path === 'system/setting/public/Storages') return { data: { value: [] } }
      if (path === 'system/setting/Directories') {
        return {
          data: {
            value: [
              { name: '电影库', library_path: '/media/Movies', library_storage: 'local', transfer_type: 'move' },
              { name: '剧集库', library_path: '/media/TV', library_storage: 'local', transfer_type: 'copy' },
            ],
          },
        }
      }
      if (path === 'transfer/name') return { success: true, data: { name: 'Demo (2024)/Demo.mkv' } }
      return {}
    })

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={client}>
        <ReorganizeDialog
          open
          onOpenChange={() => {}}
          items={[
            { storage: 'local', path: '/downloads/Demo.2024.mkv', name: 'Demo.2024.mkv', type: 'file' },
            { storage: 'local', path: '/downloads/Demo2.2024.mkv', name: 'Demo2.2024.mkv', type: 'file' },
          ]}
        />
      </QueryClientProvider>,
    )

    // 默认非移动模式，不应展示移动模式警告
    expect(screen.queryByText(/移动模式将在整理成功后删除源文件/)).toBeNull()

    // 右侧多文件切换已收编为 SegmentedControl (role=tablist)
    expect(screen.getByRole('tablist', { name: '右侧预览视图切换' })).toBeInTheDocument()

    // 直接执行整理，验证默认不强传 target_storage / dest_root / transfer_type
    fireEvent.click(screen.getByRole('button', { name: '执行整理' }))
    await waitFor(() => {
      expect(apiPostMock).toHaveBeenCalledWith(
        'transfer/manual',
        expect.objectContaining({
          target_storage: undefined,
          dest_root: undefined,
          transfer_type: undefined,
        }),
      )
    })

    // 聚焦目标目录并按 ArrowDown + Enter 选中第一项（带 transfer_type='move'），温和提示出现
    const pathInput = screen.getByRole('combobox', { name: '目标目录' })
    fireEvent.focus(pathInput)
    const listbox = await screen.findByRole('listbox', { name: '配置目录联想' })
    expect(listbox).toBeInTheDocument()
    fireEvent.keyDown(pathInput, { key: 'ArrowDown' })
    fireEvent.keyDown(pathInput, { key: 'Enter' })

    expect(pathInput).toHaveValue('/media/Movies')
    expect(await screen.findByText('移动模式将在整理成功后删除源文件，保种目录请谨慎选择')).toBeInTheDocument()
  })
})

describe('ScrapeDialog 批量进度、中止与汇总', () => {
  it('批量原地刮削展示实时进度条、支持停止剩余任务并呈现逐项结果', async () => {
    let scrapeCount = 0
    let resolveFirst!: (val: unknown) => void
    apiPostMock.mockImplementation((path: string) => {
      if (path.startsWith('media/scrape/')) {
        scrapeCount += 1
        if (scrapeCount === 1) {
          return new Promise(resolve => {
            resolveFirst = resolve
          })
        }
        return Promise.resolve({ success: false, message: '未匹配到刮削信息' })
      }
      return Promise.resolve({ success: true })
    })

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={client}>
        <ScrapeDialog
          open
          onOpenChange={() => {}}
          items={[
            { storage: 'local', type: 'file', name: 'Ep01.mkv', path: '/Ep01.mkv' },
            { storage: 'local', type: 'file', name: 'Ep02.mkv', path: '/Ep02.mkv' },
          ]}
        />
      </QueryClientProvider>,
    )

    fireEvent.click(screen.getByRole('button', { name: /开始原地刮削/ }))
    expect(await screen.findByText('已完成 0 / 2')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: /停止剩余任务/ }))
    resolveFirst({ success: true, data: { nfo_files: ['/Ep01.nfo'] } })

    expect(await screen.findByText('成功（写入 1 份 NFO）')).toBeInTheDocument()
    expect(screen.getByText('已手动停止')).toBeInTheDocument()
    expect(scrapeCount).toBe(1)
  })
})

describe('StoragePathPickerDialog 无障碍与隐私保护', () => {
  it('零 div[role="button"] 嵌套，隐私态隐藏目录 title 并添加 .mp-privacy', async () => {
    useUIStore.setState({ privacyMode: true })
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={client}>
        <StoragePathPickerDialog
          open
          onOpenChange={() => {}}
          storage="local"
          initialPath="/"
          storageOptions={[{ value: 'local', label: '本地存储' }]}
          onSelect={() => {}}
        />
      </QueryClientProvider>,
    )

    const dirBtn = await screen.findByRole('button', { name: '选择目录 Movies' })
    expect(dirBtn.querySelector('.mp-privacy')).toBeTruthy()
    expect(document.querySelectorAll('div[role="button"]')).toHaveLength(0)
    expect(screen.getByRole('button', { name: '进入 Movies' })).toHaveAttribute('title', '进入下级目录')
  })
})

describe('FilesPage 目录重命名支持自动重命名目录内文件', () => {
  it('文件夹重命名弹窗提供「自动重命名目录内文件」开关，勾选后可不改目录名直接提交 recursive=true', async () => {
    renderPage()
    const dirNameBtn = await screen.findByRole('button', { name: 'Movies' })
    const row = dirNameBtn.closest('div.h-\\[44px\\]') as HTMLElement
    expect(row).toBeTruthy()

    // 打开该目录行尾的重命名操作
    const renameBtn = within(row).getByRole('button', { name: /重命名/ })
    fireEvent.click(renameBtn)

    const dialog = await screen.findByRole('dialog', { name: '重命名' })
    const confirmBtn = within(dialog).getByRole('button', { name: '确认重命名' })
    // 未改名且未勾选递归时禁用提交
    expect(confirmBtn).toBeDisabled()

    const recursiveCheckbox = within(dialog).getByRole('checkbox', { name: /自动重命名目录内文件/ })
    fireEvent.click(recursiveCheckbox)
    // 勾选后即使目录名不变也允许点击确认，直接批量重命名目录内文件
    expect(confirmBtn).not.toBeDisabled()

    fireEvent.click(confirmBtn)
    await waitFor(() => {
      expect(apiPostMock).toHaveBeenCalledWith(
        'storage/rename',
        expect.objectContaining({
          storage: 'local',
          path: '/Movies',
          type: 'dir',
          new_name: 'Movies',
          recursive: true,
        }),
      )
    })
  })

  it('支持 URL 查询参数 ?storage=u115&path=... 直达目标存储与目录，且 StoragePathPickerDialog disallowRoot 禁用根目录提交', async () => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={['/files?storage=u115&path=%2F%E4%BA%91%E4%B8%8B%E8%BD%BD%2F%E8%BD%AC%E5%AD%98']}>
          <FilesPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(apiPostMock).toHaveBeenCalledWith(
        'storage/list',
        expect.objectContaining({
          storage: 'u115',
          path: '/云下载/转存',
        }),
      )
    })

    // disallowRoot=true 时处于根目录 / 禁用「选择此目录」且不会误关闭弹窗
    const onOpenChange = vi.fn()
    const onSelect = vi.fn()
    render(
      <QueryClientProvider client={client}>
        <StoragePathPickerDialog
          open
          onOpenChange={onOpenChange}
          storage="u115"
          initialPath="/"
          storageOptions={[{ value: 'u115', label: '115 网盘' }]}
          allowClear={false}
          disallowRoot
          onSelect={onSelect}
        />
      </QueryClientProvider>,
    )
    const selectBtn = await screen.findByRole('button', { name: '选择此目录' })
    expect(selectBtn).toBeDisabled()
    fireEvent.click(selectBtn)
    expect(onSelect).not.toHaveBeenCalled()
    expect(onOpenChange).not.toHaveBeenCalled()
  })

  it('重命名弹窗点击「自动识别推荐名」时透传完整 path 与 src_storage（保留目录上下文）', async () => {
    apiGetMock.mockImplementation(async (path: string) => {
      if (path === 'system/setting/public/Storages') return { data: { value: [] } }
      if (path === 'system/setting/Directories') return { data: { value: [] } }
      if (path.startsWith('user/config/')) return {}
      if (path === 'storage/usage/u115') return { configured: false }
      if (path.startsWith('media/groups/')) return []
      if (path === 'transfer/name') {
        return { success: true, data: { name: 'Example Show (2024)/Season 1/Example Show S01E01 1080p.TestSub.mkv' } }
      }
      return null
    })

    renderPage()
    const fileBtn = await screen.findByRole('button', { name: 'Demo.2024.1080p.mkv' })
    const row = fileBtn.closest('div.h-\\[44px\\]') as HTMLElement
    expect(row).toBeTruthy()

    fireEvent.click(within(row).getByRole('button', { name: /重命名/ }))
    const dialog = await screen.findByRole('dialog', { name: '重命名' })
    fireEvent.click(within(dialog).getByRole('button', { name: /自动识别推荐名/ }))

    await waitFor(() => {
      expect(apiGetMock).toHaveBeenCalledWith(
        'transfer/name',
        expect.objectContaining({
          path: '/Demo.2024.1080p.mkv',
          src_storage: 'local',
        }),
      )
    })
  })

  it('Batch UI 3：FilesPage 过滤框去后缀改右置 <kbd>/</kbd>，ReorganizeDialog 消除中文自动目录链伪斜体', async () => {
    apiGetMock.mockImplementation(async (path: string) => {
      if (path === 'system/setting/public/Storages') return { data: { value: [] } }
      if (path === 'system/setting/Directories') return { data: { value: [] } }
      if (path.startsWith('user/config/')) return {}
      if (path === 'storage/usage/u115') return { configured: false }
      if (path === 'transfer/name') return { success: true, data: { name: 'Demo (2024)/Demo.mkv' } }
      return null
    })

    const page = renderPage()
    const filterInput = await screen.findByLabelText('按名称过滤当前目录（支持 * 与 ? 通配符）')
    expect(filterInput.getAttribute('placeholder')).toBe('过滤当前目录（支持 *）')
    expect(filterInput.parentElement?.querySelector('kbd')?.textContent).toBe('/')
    fireEvent.change(filterInput, { target: { value: 'Demo' } })
    expect(filterInput.parentElement?.querySelector('kbd')).toBeNull()
    page.unmount()

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={client}>
        <ReorganizeDialog
          open
          onOpenChange={() => {}}
          items={[{ storage: 'local', path: '/downloads/Demo.2024.mkv', name: 'Demo.2024.mkv', type: 'file' }]}
        />
      </QueryClientProvider>,
    )

    const autoRootSeg = await screen.findByText('自动根目录')
    expect(autoRootSeg.className).toContain('not-italic')
    expect(autoRootSeg.className.split(/\s+/)).not.toContain('italic')
  })

  it('Phase 4/5：本地存储未配置默认目录但 Directories 已有本地媒体目录时，首次自动定位首个媒体根路径且面包屑可回退 /', async () => {
    apiGetMock.mockImplementation(async (path: string) => {
      if (path === 'system/setting/public/Storages') return { data: { value: [] } }
      if (path === 'system/setting/Directories') {
        return {
          data: {
            value: [
              {
                name: '剧集库',
                storage: 'local',
                download_path: '/downloads/tv',
                library_storage: 'local',
                library_path: '/media/TV',
              },
            ],
          },
        }
      }
      if (path.startsWith('user/config/')) return {}
      if (path === 'storage/usage/u115') return { configured: false }
      return null
    })
    apiPostMock.mockImplementation(async (path: string, payload?: { path?: string }) => {
      if (path === 'storage/list') {
        if (payload?.path === '/media/TV') {
          return [{ storage: 'local', type: 'dir', name: 'Season 1', path: '/media/TV/Season 1' }]
        }
        return FILE_ITEMS
      }
      return { success: true }
    })

    renderPage()

    // 自动定位到首个本地媒体库根路径 /media/TV
    expect(await screen.findByRole('button', { name: 'Season 1' })).toBeInTheDocument()
    expect(apiPostMock).toHaveBeenCalledWith(
      'storage/list',
      expect.objectContaining({ storage: 'local', path: '/media/TV' }),
    )

    // 点击面包屑根目录按钮可随时回退 `/` 浏览，不会被再次拉回
    const rootBreadcrumbBtn = screen.getByRole('button', { name: '根目录' })
    fireEvent.click(rootBreadcrumbBtn)
    expect(await screen.findByRole('button', { name: 'Demo.2024.1080p.mkv' })).toBeInTheDocument()
  })
})

describe('Issue #165：文件移动、冲突跳过、重命名冲突与网盘回收站删除文案', () => {
  it('行内单选移动：打开锁定当前存储的目录选择器并调用 storage/move', async () => {
    apiPostMock.mockImplementation(async (path: string, payload?: { path?: string }) => {
      if (path === 'storage/list') {
        if (payload?.path === '/') return FILE_ITEMS
        if (payload?.path === '/Movies') return []
        return []
      }
      if (path === 'storage/move') {
        return {
          success: true,
          message: '移动成功',
          total: 1,
          succeeded: 1,
          skipped: 0,
          failed: 0,
          results: [{ name: 'Demo.2024.1080p.mkv', path: '/Demo.2024.1080p.mkv', status: 'moved', new_path: '/Movies/Demo.2024.1080p.mkv' }],
        }
      }
      return { success: true }
    })

    renderPage()
    await screen.findByRole('button', { name: 'Demo.2024.1080p.mkv' })

    // 桌面行内「移动」按钮触发目录选择器
    fireEvent.click(screen.getByRole('button', { name: '移动 Demo.2024.1080p.mkv' }))
    const picker = await screen.findByRole('dialog', { name: /移动「Demo.2024.1080p.mkv」/ })
    expect(within(picker).getByText(/不支持跨存储移动/)).toBeInTheDocument()

    // 单击选中目标目录 Movies 并确认
    fireEvent.click(await within(picker).findByRole('button', { name: '选择目录 Movies' }))
    fireEvent.click(within(picker).getByRole('button', { name: '选择此目录' }))

    await waitFor(() => {
      expect(apiPostMock).toHaveBeenCalledWith(
        'storage/move',
        expect.objectContaining({
          storage: 'local',
          target_path: '/Movies',
          on_conflict: 'error',
          items: [expect.objectContaining({ path: '/Demo.2024.1080p.mkv', name: 'Demo.2024.1080p.mkv' })],
        }),
      )
    })
  })

  it('批量移动遇 409 同名冲突展示冲突清单，并支持「跳过冲突项继续移动其余 N 项」展示逐项明细', async () => {
    const batchItems: FileItem[] = [
      { storage: 'u115', type: 'dir', name: 'Archive', path: '/Archive', fileid: '300' },
      { storage: 'u115', type: 'file', name: 'alpha.mkv', path: '/alpha.mkv', fileid: '201', size: 1024 },
      { storage: 'u115', type: 'file', name: 'beta.mkv', path: '/beta.mkv', fileid: '202', size: 2048 },
    ]
    apiPostMock.mockImplementation(async (path: string, payload?: { path?: string; on_conflict?: string }) => {
      if (path === 'storage/list') {
        return payload?.path === '/' ? batchItems : []
      }
      if (path === 'storage/move') {
        if (payload?.on_conflict === 'error') {
          const err = Object.assign(new Error('目标目录已存在 1 个同名项（alpha.mkv），已取消移动'), {
            status: 409,
            payload: {
              success: false,
              message: '目标目录已存在 1 个同名项（alpha.mkv），已取消移动',
              conflicts: ['alpha.mkv'],
              total: 2,
              succeeded: 0,
              skipped: 0,
              failed: 1,
              results: [{ name: 'alpha.mkv', path: '/alpha.mkv', status: 'conflict', reason: '目标目录已存在同名项: alpha.mkv' }],
            },
          })
          throw err
        }
        return {
          success: true,
          message: '已移动 1 项，跳过 1 项',
          total: 2,
          succeeded: 1,
          skipped: 1,
          failed: 0,
          results: [
            { name: 'alpha.mkv', path: '/alpha.mkv', status: 'skipped', reason: '目标目录已存在同名项（已跳过）' },
            { name: 'beta.mkv', path: '/beta.mkv', status: 'moved', new_path: '/Archive/beta.mkv' },
          ],
        }
      }
      return { success: true }
    })

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={['/files?storage=u115&path=%2F']}>
          <FilesPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await screen.findByRole('button', { name: 'alpha.mkv' })
    fireEvent.click(screen.getByRole('button', { name: /多选/ }))
    fireEvent.click(screen.getByRole('checkbox', { name: '选择 alpha.mkv' }))
    fireEvent.click(screen.getByRole('checkbox', { name: '选择 beta.mkv' }))

    // 桌面端与移动端多选栏均呈现「移动」按钮
    const moveBtns = screen.getAllByRole('button', { name: /^移动$/ })
    expect(moveBtns.length).toBeGreaterThanOrEqual(2)
    fireEvent.click(moveBtns[0])

    const picker = await screen.findByRole('dialog', { name: '移动所选 2 项' })
    fireEvent.click(await within(picker).findByRole('button', { name: '选择目录 Archive' }))
    fireEvent.click(within(picker).getByRole('button', { name: '选择此目录' }))

    // 弹出 409 同名冲突决策弹窗，展示冲突清单与跳过续移按钮
    const conflictDlg = await screen.findByRole('alertdialog')
    expect(within(conflictDlg).getByText('目标目录存在同名冲突')).toBeInTheDocument()
    const conflictList = within(conflictDlg).getByRole('list', { name: '同名冲突项' })
    expect(within(conflictList).getByText('alpha.mkv')).toBeInTheDocument()

    const skipBtn = within(conflictDlg).getByRole('button', { name: '跳过冲突项继续移动其余 1 项' })
    fireEvent.click(skipBtn)

    await waitFor(() => {
      expect(apiPostMock).toHaveBeenCalledWith(
        'storage/move',
        expect.objectContaining({
          storage: 'u115',
          target_path: '/Archive',
          on_conflict: 'skip',
        }),
      )
    })

    // 展示逐项移动结果明细弹窗
    const resultDlg = await screen.findByRole('dialog', { name: '移动任务结果' })
    expect(within(resultDlg).getByText('目标目录已存在同名项（已跳过）')).toBeInTheDocument()
    expect(within(resultDlg).getByText('已移动')).toBeInTheDocument()
  })

  it('重命名返回 409 同名冲突时在弹窗内联提示原因', async () => {
    apiPostMock.mockImplementation(async (path: string, payload?: { path?: string }) => {
      if (path === 'storage/list') return payload?.path === '/' ? FILE_ITEMS : []
      if (path === 'storage/rename') {
        throw Object.assign(new Error('目标已存在，禁止覆盖: Movies'), { status: 409 })
      }
      return { success: true }
    })

    renderPage()
    await screen.findByRole('button', { name: 'Demo.2024.1080p.mkv' })
    fireEvent.click(screen.getByRole('button', { name: '重命名 Demo.2024.1080p.mkv' }))
    const dlg = await screen.findByRole('dialog', { name: '重命名' })
    fireEvent.change(within(dlg).getByLabelText('新名称'), { target: { value: 'Movies' } })
    fireEvent.click(within(dlg).getByRole('button', { name: '确认重命名' }))

    const alertEl = await within(dlg).findByRole('alert')
    expect(alertEl).toHaveTextContent('目标已存在，禁止覆盖: Movies')
  })

  it('删除确认弹窗区分网盘移入回收站 vs 本地永久删除，且含目录时醒目提示文件夹风险', async () => {
    const cloudItems: FileItem[] = [
      { storage: 'u115', type: 'dir', name: 'Season 1', path: '/Season 1', fileid: '501' },
      { storage: 'u115', type: 'file', name: 'ep01.mkv', path: '/ep01.mkv', fileid: '502', size: 1024 },
    ]
    apiPostMock.mockImplementation(async (path: string, payload?: { storage?: string; path?: string }) => {
      if (path === 'storage/list') {
        return payload?.storage === 'u115' ? cloudItems : FILE_ITEMS
      }
      return { success: true }
    })

    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const { unmount } = render(
      <QueryClientProvider client={client}>
        <MemoryRouter initialEntries={['/files?storage=u115&path=%2F']}>
          <FilesPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await screen.findByRole('button', { name: 'Season 1' })
    fireEvent.click(screen.getByRole('button', { name: /多选/ }))
    fireEvent.click(screen.getByRole('button', { name: '全选' }))
    fireEvent.click(screen.getAllByRole('button', { name: /删除/ })[0])

    const cloudDlg = await screen.findByRole('alertdialog')
    expect(within(cloudDlg).getByText(/移入网盘回收站（可在网盘回收站恢复）/)).toBeInTheDocument()
    expect(within(cloudDlg).getByText(/所选包含/)).toBeInTheDocument()
    expect(within(cloudDlg).getByRole('button', { name: '移入回收站 (2 项)' })).toBeInTheDocument()
    expect(within(cloudDlg).queryByText(/无法恢复/)).toBeNull()
    unmount()

    // 本地存储明确提示永久删除且无法恢复
    renderPage()
    await screen.findByRole('button', { name: 'Movies' })
    fireEvent.click(screen.getByRole('button', { name: /多选/ }))
    fireEvent.click(screen.getByRole('button', { name: '全选' }))
    fireEvent.click(screen.getAllByRole('button', { name: /删除/ })[0])

    const localDlg = await screen.findByRole('alertdialog')
    expect(within(localDlg).getByText(/永久删除所选内容（含文件夹及子项），无法恢复/)).toBeInTheDocument()
    expect(within(localDlg).getByRole('button', { name: '永久删除 2 项' })).toBeInTheDocument()
  })
})
