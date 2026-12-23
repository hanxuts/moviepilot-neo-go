import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

vi.hoisted(() => {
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
})

import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import { api } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'
import { DEFAULT_PINNED_SHORTCUT_TOOLS, useUIStore } from '@/stores/uiStore'
import { AppShell } from './AppShell'
import { routes } from './router'

function createClient() {
  return new QueryClient({
    defaultOptions: { queries: { retry: false } },
  })
}

function renderAppShell(initialEntry = '/') {
  const qc = createClient()
  return render(
    <QueryClientProvider client={qc}>
      <MemoryRouter initialEntries={[initialEntry]}>
        <Routes>
          <Route path="/" element={<AppShell />}>
            <Route index element={<div>首页内容</div>} />
            <Route path="recommend" element={<div>推荐页</div>} />
            <Route path="subscribe/tv" element={<div>剧集订阅</div>} />
            <Route path="downloads" element={<div>下载管理</div>} />
            <Route path="history" element={<div>媒体整理</div>} />
            <Route path="profile" element={<div>个人资料</div>} />
            <Route path="settings" element={<div>系统设定</div>} />
            <Route path="setup" element={<div>初始化向导</div>} />
          </Route>
          <Route path="/login" element={<div>登录页</div>} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  )
}

describe('AppShell 全局外框整改验证', () => {
  beforeEach(() => {
    localStorage.clear()
    useUIStore.setState({
      navLayout: 'vertical',
      sidebarCollapsed: false,
      privacyMode: false,
      mobileMoreOpen: false,
      pinnedShortcutTools: [...DEFAULT_PINNED_SHORTCUT_TOOLS],
      enabledPluginNavKeys: [],
      hiddenSidebarItemIds: [],
      sidebarGroupOrder: [],
      sidebarItemOrder: {},
      customizerOpen: false,
    })
    useAuthStore.setState({
      token: 'test-token',
      user: { id: 1, name: 'admin', nickname: '管理员', is_superuser: true },
    })
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    useAuthStore.setState({ token: null, user: null })
  })

  it('插件侧栏默认不注册，通过右上角头像「侧边栏编辑」开启后同步主侧栏/折叠态/水平导航与手机更多，且支持排序、显隐与恢复默认', async () => {
    const get = vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'plugin/nav') return [
        { plugin_id: 'Anime', nav_key: 'main', title: '番剧分季', section: 'organize', icon: 'list-video', order: 82 },
      ]
      if (path === 'system/logging/scopes') return { scopes: [] }
      return []
    })
    const { container } = renderAppShell()
    await waitFor(() => expect(get).toHaveBeenCalledWith('plugin/nav'))

    // 1. 插件声明了 sidebar_nav，但默认不注册到主侧栏、折叠态与移动端「更多」抽屉
    expect(container.querySelector('aside a[href="/plugins/Anime"]')).toBeNull()
    fireEvent.click(screen.getByRole('button', { name: '更多' }))
    const drawerBefore = await screen.findByRole('dialog', { name: '全部功能' })
    expect(drawerBefore.querySelector('a[href="/plugins/Anime"]')).toBeNull()
    fireEvent.keyDown(drawerBefore, { key: 'Escape' })

    // 2. 右上角头像菜单 → 「侧边栏编辑」
    fireEvent.keyDown(screen.getByRole('button', { name: '用户菜单' }), { key: 'Enter' })
    const editorMenuItem = await screen.findByRole('menuitem', { name: /侧边栏编辑/ })
    fireEvent.click(editorMenuItem)

    const editorDialog = await screen.findByRole('dialog', { name: /侧边栏编辑/ })
    const pluginSwitch = screen.getByRole('switch', { name: '启用插件侧栏 番剧分季' })
    expect(pluginSwitch).toHaveAttribute('aria-checked', 'false')

    // 3. 手动开启插件开关，立即出现在主侧栏
    fireEvent.click(pluginSwitch)
    expect(pluginSwitch).toHaveAttribute('aria-checked', 'true')
    await waitFor(() => {
      expect(container.querySelector('aside a[href="/plugins/Anime"]')).toHaveTextContent('番剧分季')
    })

    // 4. 分组上移排序（「整理」上移到「订阅」之前）+ 组内项上移（「番剧分季」上移一位）+ 内置项隐藏（「探索」）
    fireEvent.click(screen.getByRole('button', { name: '上移分组 整理' }))
    fireEvent.click(screen.getByRole('button', { name: '上移 番剧分季' }))
    fireEvent.click(screen.getByRole('switch', { name: '隐藏 探索' }))

    expect(container.querySelector('aside a[href="/discover"]')).toBeNull()
    const sidebarLinks = Array.from(container.querySelectorAll('aside nav a')).map(el => el.getAttribute('href'))
    expect(sidebarLinks.indexOf('/downloads')).toBeLessThan(sidebarLinks.indexOf('/subscribe/movie'))
    expect(sidebarLinks.indexOf('/plugins/Anime')).toBeLessThan(sidebarLinks.indexOf('/files'))

    // 关闭弹窗后校验折叠态、水平导航与移动端「更多」均与开启态保持一致
    fireEvent.click(screen.getByRole('button', { name: '完成' }))
    await waitFor(() => expect(screen.queryByRole('dialog', { name: /侧边栏编辑/ })).toBeNull())

    fireEvent.click(screen.getByRole('button', { name: '折叠侧边栏' }))
    expect(container.querySelector('aside a[href="/plugins/Anime"]')).toHaveAttribute('aria-label', '番剧分季')

    fireEvent.click(screen.getByRole('button', { name: '更多' }))
    const drawerAfter = await screen.findByRole('dialog', { name: '全部功能' })
    expect(drawerAfter.querySelector('a[href="/plugins/Anime"]')).toHaveTextContent('番剧分季')
    expect(drawerAfter).toHaveTextContent('整理 · 插件')
    fireEvent.keyDown(drawerAfter, { key: 'Escape' })

    // 水平导航同样仅展示已开启插件
    act(() => {
      useUIStore.getState().setNavLayout('horizontal')
    })
    fireEvent.click(screen.getByRole('button', { name: '整理' }))
    expect(await screen.findByRole('menuitem', { name: '番剧分季' })).toBeInTheDocument()

    // 5. 切回垂直布局并打开「侧边栏编辑」点击「恢复默认」，插件重新撤下且隐藏的「探索」恢复
    act(() => {
      useUIStore.getState().setNavLayout('vertical')
    })
    fireEvent.keyDown(screen.getByRole('button', { name: '用户菜单' }), { key: 'Enter' })
    fireEvent.click(await screen.findByRole('menuitem', { name: /侧边栏编辑/ }))
    fireEvent.click(await screen.findByRole('button', { name: '恢复默认' }))
    await waitFor(() => {
      expect(container.querySelector('aside a[href="/plugins/Anime"]')).toBeNull()
      expect(container.querySelector('aside a[href="/discover"]')).toHaveTextContent('探索')
    })
    void editorDialog
  })

  it('导航接口返回 null 时保留原有主导航', async () => {
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'plugin/nav') return null
      if (path === 'system/logging/scopes') return { scopes: [] }
      return []
    })
    const { container } = renderAppShell()
    await waitFor(() => expect(api.get).toHaveBeenCalledWith('plugin/nav'))
    expect(container.querySelector('aside nav a[href="/"]')).toHaveTextContent('仪表板')
    expect(container.querySelector('aside a[href="/plugins"]')).toHaveTextContent('插件')
  })

  it('水平导航默认不注入未开启的插件条目', async () => {
    useUIStore.setState({ navLayout: 'horizontal' })
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'plugin/nav') return [
        { plugin_id: 'Anime', nav_key: 'main', title: '番剧分季', section: 'organize', icon: 'list-video', order: 82 },
      ]
      if (path === 'system/logging/scopes') return { scopes: [] }
      return []
    })
    renderAppShell()
    await waitFor(() => expect(api.get).toHaveBeenCalledWith('plugin/nav'))
    fireEvent.click(screen.getByRole('button', { name: '整理' }))
    expect(await screen.findByRole('menu')).toBeInTheDocument()
    expect(screen.queryByRole('menuitem', { name: '番剧分季' })).toBeNull()
  })

  it('桌面顶栏默认固定 3 个快捷工具按钮并点击直达弹窗，工具下拉图钉支持自由增删固定与恢复默认，⌘K 直达全部工具', async () => {
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'system/logging/scopes') {
        return { scopes: [{ id: 'all', label: '全部', error_count_1h: 3 }] }
      }
      return []
    })

    renderAppShell()

    // 1. 默认外显 3 个固定快捷工具按钮：名称识别 / 自定义词表 / 规则测试
    const recognizeBtn = screen.getByRole('button', { name: '打开名称识别' })
    expect(recognizeBtn).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '打开自定义词表' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '打开规则测试' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '打开网络测试' })).toBeNull()
    expect(screen.getByRole('button', { name: '工具菜单' })).toHaveTextContent('工具')
    expect(screen.getByRole('button', { name: '打开实时日志弹窗' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /隐私模式/ })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '打开通知中心' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '用户菜单' })).toBeInTheDocument()

    // 点击外显固定按钮直达对应弹窗（无需先点开下拉）
    fireEvent.click(recognizeBtn)
    const recognizeDialog = await screen.findByRole('dialog')
    expect(recognizeDialog).toHaveTextContent('名称识别')
    fireEvent.keyDown(recognizeDialog, { key: 'Escape' })
    await waitFor(() => expect(screen.queryByRole('dialog')).toBeNull())

    // 日志告警红点使用高对比度实底 token
    const logBtn = screen.getByRole('button', { name: '打开实时日志弹窗' })
    const errBadge = await waitFor(() => {
      const badge = logBtn.querySelector('span')
      expect(badge).not.toBeNull()
      expect(badge?.textContent).toBe('3')
      return badge!
    })
    expect(errBadge.className).toContain('bg-[var(--status-err-solid)]')

    // 2. 展开「工具」下拉：点击右侧图钉可新增固定（网络测试）或取消固定（名称识别），且不关闭菜单
    fireEvent.click(screen.getByRole('button', { name: '工具菜单' }))
    expect(await screen.findByText('名称识别')).toBeInTheDocument()
    expect(screen.getByText('自定义词表')).toBeInTheDocument()
    expect(screen.getByText('规则测试')).toBeInTheDocument()
    expect(screen.getByText('粘贴文件名，查看识别结果与重命名预览')).toBeInTheDocument()
    expect(screen.getByText('管理识别词、制作组与整理屏蔽词')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '恢复默认' })).toBeNull()

    fireEvent.click(screen.getByRole('button', { name: '固定网络测试到顶栏' }))
    expect(screen.getByRole('button', { name: '打开网络测试' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '取消固定网络测试' })).toHaveAttribute('aria-pressed', 'true')
    // 下拉菜单保持打开
    expect(screen.getByText('点右侧图钉可固定到顶栏 · ⌘K 搜索也可直达')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: '取消固定名称识别' }))
    expect(screen.queryByRole('button', { name: '打开名称识别' })).toBeNull()

    // 3. 点击「恢复默认」还原默认 3 项
    const resetBtn = screen.getByRole('button', { name: '恢复默认' })
    fireEvent.click(resetBtn)
    expect(screen.getByRole('button', { name: '打开名称识别' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '打开自定义词表' })).toBeInTheDocument()
    expect(screen.getByRole('button', { name: '打开规则测试' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: '打开网络测试' })).toBeNull()
    expect(screen.queryByRole('button', { name: '恢复默认' })).toBeNull()
    fireEvent.keyDown(document.activeElement || window, { key: 'Escape' })

    // 4. ⌘K 搜索框输入「识别」可直接匹配并触发快捷工具
    fireEvent.keyDown(window, { key: 'k', metaKey: true })
    const searchInput = screen.getByLabelText('搜索媒体或资源')
    fireEvent.change(searchInput, { target: { value: '识别' } })
    const listbox = await screen.findByRole('listbox')
    expect(listbox).toHaveTextContent('快捷工具')
    expect(listbox).toHaveTextContent('名称识别')
  })

  it('用户菜单按「账号 / 界面外观 / 系统维护」三组分隔、移除重复隐私开关，且初始化向导仅在未完成时显示', async () => {
    let needsSetup = false
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'system/setup-wizard') {
        return { completed: !needsSetup, needs_setup: needsSetup }
      }
      if (path === 'system/logging/scopes') return { scopes: [] }
      return []
    })

    const first = renderAppShell()
    fireEvent.keyDown(screen.getByRole('button', { name: '用户菜单' }), { key: 'Enter' })

    expect(await screen.findByText('账号')).toBeInTheDocument()
    expect(screen.getByText('界面外观')).toBeInTheDocument()
    expect(screen.getByText('系统维护')).toBeInTheDocument()
    expect(screen.getByRole('menuitem', { name: '设定' })).toBeInTheDocument()
    expect(screen.queryByText('系统设定')).toBeNull()
    expect(screen.queryByText('隐私保护模式')).toBeNull()
    await waitFor(() => {
      expect(screen.queryByText('初始化向导')).toBeNull()
    })
    first.unmount()

    // 未完成初始化时显示「初始化向导」入口
    needsSetup = true
    renderAppShell()
    fireEvent.keyDown(screen.getByRole('button', { name: '用户菜单' }), { key: 'Enter' })
    expect(await screen.findByText('初始化向导')).toBeInTheDocument()
  })

  it('折叠侧栏展示分组分隔与中文 aria-label，移动端底部 5 格显示「订阅 / 搜索 / 仪表板 / 日历 / 更多」、活跃任务徽点与收敛顶栏', async () => {
    vi.spyOn(api, 'get').mockImplementation(async (path: string) => {
      if (path === 'download/') {
        return [{ hash: 'h-active-1', state: 'downloading' }]
      }
      if (path === 'transfer/queue') {
        return []
      }
      if (path === 'system/logging/scopes') return { scopes: [] }
      return []
    })

    const { container } = renderAppShell()
    fireEvent.click(screen.getByRole('button', { name: '折叠侧边栏' }))

    // 折叠侧栏：隐藏文字标签，保留分组分隔符（发现/订阅/整理/系统）与链接 aria-label（术语统一为「整理历史」「设定」）
    const sidebar = container.querySelector('aside')
    expect(sidebar).not.toBeNull()
    expect(sidebar?.querySelector('nav a[href="/"]')?.getAttribute('aria-label')).toBe('仪表板')
    expect(sidebar?.querySelector('nav a[href="/resource"]')?.getAttribute('aria-label')).toBe('搜索结果')
    expect(sidebar?.querySelector('nav a[href="/history"]')?.getAttribute('aria-label')).toBe('整理历史')
    expect(sidebar?.querySelector('nav a[href="/settings"]')?.getAttribute('aria-label')).toBe('设定')
    expect(sidebar?.textContent).toContain('发现')
    expect(sidebar?.textContent).toContain('系统')
    expect(sidebar?.querySelector('nav a[href="/logs"]')?.getAttribute('aria-label')).toBe('日志')

    // 移动端主导航 5 格：订阅(/subscribe/tv) | 搜索(/resource) | 仪表板(/) | 日历(/calendar) | 更多
    const mobileNav = screen.getByLabelText('移动端主导航')
    expect(mobileNav.textContent).toBe('订阅搜索仪表板日历更多')
    expect(mobileNav.querySelector('a[href="/subscribe/tv"]')).not.toBeNull()
    expect(mobileNav.querySelector('a[href="/resource"]')).not.toBeNull()
    expect(mobileNav.querySelector('a[href="/"]')).not.toBeNull()
    expect(mobileNav.querySelector('a[href="/calendar"]')).not.toBeNull()

    // 存在活跃下载任务时，「更多」Tab 展示紧凑徽点
    expect(await screen.findByTestId('mobile-more-activity-dot')).toBeInTheDocument()

    // 移动顶栏图标热区 >= 40px (h-10 w-10)，且 < sm 移动端顶栏收敛实时日志与隐私开关（收进「更多」抽屉）
    expect(screen.getByRole('button', { name: '打开导航菜单' }).className).toContain('h-10 w-10')
    expect(screen.getByRole('button', { name: '展开搜索' }).className).toContain('h-10 w-10')
    expect(screen.getByRole('button', { name: '打开实时日志弹窗' }).className).toContain('hidden sm:inline-flex')
    expect(screen.getByRole('button', { name: /隐私模式/ }).className).toContain('hidden sm:inline-flex')
    expect(screen.getByRole('button', { name: '打开通知中心' }).className).toContain('h-10 w-10')
    expect(screen.getByRole('button', { name: '用户菜单' }).className).toContain('h-10 w-10')

    // 打开「更多」抽屉：顶部 3 列快捷条移除重复的「实时日志」，系统与运维列表保留「日志」直达 /logs
    fireEvent.click(screen.getByRole('button', { name: '更多' }))
    const drawer = screen.getByRole('dialog', { name: '全部功能' })
    expect(drawer).toHaveTextContent('下载与整理')
    expect(drawer).toHaveTextContent('下载管理')
    expect(drawer).toHaveTextContent('整理历史')
    expect(drawer).toHaveTextContent('文件管理')
    expect(drawer).toHaveTextContent('推荐')
    expect(drawer).toHaveTextContent('探索')
    expect(drawer).toHaveTextContent('隐私模式')
    expect(drawer).not.toHaveTextContent('实时日志')
    expect(drawer.querySelector('a[href="/logs"]')).not.toBeNull()
    expect(drawer).toHaveTextContent('快捷工具')
    expect(drawer).toHaveTextContent('名称识别')
  })

  it('移动端展开搜索使用首行覆盖与收起按钮，层级/安全区/HeaderTab 高度与 --mp-sidebar-offset 均符合规范', () => {
    const { container } = renderAppShell()

    // 1. 顶栏与移动底栏层级、HeaderTab min-h 与 main 安全区 padding
    const header = container.querySelector('header')
    const mobileNav = screen.getByLabelText('移动端主导航')
    const tabSlot = container.querySelector('#mp-header-tab-slot')
    const main = container.querySelector('main')

    expect(header?.className).toContain('z-[var(--z-dropdown)]')
    expect(mobileNav.className).toContain('z-[var(--z-dropdown)]')
    expect(mobileNav.className).not.toContain('z-40')
    expect(tabSlot?.className).toContain('sm:min-h-[44px]')
    expect(tabSlot?.className).not.toContain('sm:h-[44px]')
    expect(main?.className).toContain('pl-[calc(1.25rem+var(--safe-left))]')
    expect(main?.className).toContain('pr-[calc(1.25rem+var(--safe-right))]')

    // 2. --mp-sidebar-offset 随布局联动（展开 260px -> 折叠 68px -> 水平 0px）
    expect(document.documentElement.style.getPropertyValue('--mp-sidebar-offset')).toBe('260px')
    fireEvent.click(screen.getByRole('button', { name: '折叠侧边栏' }))
    expect(document.documentElement.style.getPropertyValue('--mp-sidebar-offset')).toBe('68px')
    act(() => {
      useUIStore.getState().setNavLayout('horizontal')
    })
    expect(document.documentElement.style.getPropertyValue('--mp-sidebar-offset')).toBe('0px')

    // 3. 移动端展开搜索首行覆盖铺满并提供收起按钮
    fireEvent.click(screen.getByRole('button', { name: '展开搜索' }))
    const closeSearchBtn = screen.getByRole('button', { name: '收起搜索' })
    expect(closeSearchBtn).toBeInTheDocument()
    const searchWrapper = closeSearchBtn.parentElement
    expect(searchWrapper?.className).toContain('max-sm:absolute')
    expect(searchWrapper?.className).toContain('max-sm:inset-x-3')
    expect(searchWrapper?.className).toContain('max-sm:z-20')

    fireEvent.click(closeSearchBtn)
    expect(screen.queryByRole('button', { name: '收起搜索' })).toBeNull()
  })

  it('未登录访问受保护路由（requireAuth）直接跳转 /login，零子页面挂载与零 API 401 请求', async () => {
    useAuthStore.setState({ token: null, user: null, hydrated: true })
    const getSpy = vi.spyOn(api, 'get').mockResolvedValue([] as any)
    const childMounted = vi.fn()

    function ProtectedChild() {
      childMounted()
      return <div>受保护子页</div>
    }

    const qc = createClient()
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/']}>
          <Routes>
            <Route path="/" element={<AppShell requireAuth />}>
              <Route index element={<ProtectedChild />} />
            </Route>
            <Route path="/login" element={<div>登录页</div>} />
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('登录页')).toBeInTheDocument()
    expect(screen.queryByText('受保护子页')).toBeNull()
    expect(childMounted).not.toHaveBeenCalled()
    expect(getSpy).not.toHaveBeenCalled()

    // 确认 router.tsx 根路由已默认启用 requireAuth
    const rootRoute = routes.find(r => r.path === '/')
    expect((rootRoute?.element as React.ReactElement<{ requireAuth?: boolean }>)?.props?.requireAuth).toBe(true)
  })

  it('无障碍、键盘导航与对比度修复：Skip Link、主导航标签、搜索键盘切换零嵌套按钮与水平导航 Escape 关闭', async () => {
    vi.spyOn(api, 'get').mockResolvedValue([] as any)
    const { container } = renderAppShell('/')

    // 1. Skip-to-content 链接与 main 锚点、桌面侧栏主导航 aria-label
    const skipLink = screen.getByRole('link', { name: '跳至主内容' })
    expect(skipLink).toHaveAttribute('href', '#main-content')
    const mainEl = container.querySelector('main#main-content')
    expect(mainEl).not.toBeNull()
    expect(mainEl?.getAttribute('tabindex')).toBe('-1')
    expect(screen.getByRole('navigation', { name: '主导航' })).toBeInTheDocument()

    // 2. 顶栏右侧发丝分隔线、头像首字母与移动底栏激活标签使用 --accent-text
    expect(container.querySelector('[data-testid="navbar-tools-divider"]')).not.toBeNull()
    const avatarBtn = screen.getByRole('button', { name: '用户菜单' })
    expect(avatarBtn.innerHTML).toContain('text-[var(--accent-text)]')
    expect(avatarBtn.innerHTML).not.toContain('text-[var(--accent-primary)]')
    const mobileNav = screen.getByLabelText('移动端主导航')
    expect(mobileNav.innerHTML).toContain('text-[var(--accent-text)]')
    expect(mobileNav.innerHTML).not.toContain('text-[var(--accent-primary)]')

    // 3. 快捷键提示升级为 mp-text-ui
    const kbdCmdK = container.querySelector('kbd')
    expect(kbdCmdK?.className).toContain('mp-text-ui')

    // 4. 侧栏折叠态展示当前页名称锚点
    fireEvent.click(screen.getByRole('button', { name: '折叠侧边栏' }))
    expect(screen.getByTestId('navbar-current-page')).toHaveTextContent('仪表板')

    // 5. NavbarInlineSearch 键盘 ArrowDown / ArrowUp / Enter 切换与零 role="option" 嵌套 button
    const searchInput = screen.getByLabelText('搜索媒体或资源')
    fireEvent.pointerDown(searchInput)
    fireEvent.focus(searchInput)
    fireEvent.change(searchInput, { target: { value: '沙丘' } })

    const listbox = await screen.findByRole('listbox')
    const options = Array.from(listbox.querySelectorAll('[role="option"]'))
    expect(options.length).toBeGreaterThanOrEqual(4)
    for (const opt of options) {
      expect(opt.querySelector('button')).toBeNull()
    }

    expect(searchInput.getAttribute('aria-activedescendant')).toBe(options[0].id)
    fireEvent.keyDown(searchInput, { key: 'ArrowDown' })
    expect(searchInput.getAttribute('aria-activedescendant')).toBe(options[1].id)
    fireEvent.keyDown(searchInput, { key: 'ArrowUp' })
    expect(searchInput.getAttribute('aria-activedescendant')).toBe(options[0].id)

    // 按 Escape 关闭下拉
    fireEvent.keyDown(window, { key: 'Escape' })
    expect(screen.queryByRole('listbox')).toBeNull()

    // 6. HorizontalNavBar 下拉组按钮具备 aria-expanded / aria-haspopup="menu" 且支持 Escape 关闭
    act(() => {
      useUIStore.getState().setNavLayout('horizontal')
    })
    const discoverBtn = screen.getByRole('button', { name: '发现' })
    expect(discoverBtn).toHaveAttribute('aria-haspopup', 'menu')
    expect(discoverBtn).toHaveAttribute('aria-expanded', 'false')
    fireEvent.click(discoverBtn)
    expect(discoverBtn).toHaveAttribute('aria-expanded', 'true')
    expect(screen.getByRole('menu')).toBeInTheDocument()
    fireEvent.keyDown(discoverBtn, { key: 'Escape' })
    expect(discoverBtn).toHaveAttribute('aria-expanded', 'false')
    expect(screen.queryByRole('menu')).toBeNull()
  })

  it('非超管普通成员登录 AppShell 时门控管理员轮询接口，零 403 请求', async () => {
    useAuthStore.setState({
      token: 'normal-token',
      user: { id: 2, name: 'alice', nickname: '普通成员', is_superuser: false },
      hydrated: true,
    })
    const getSpy = vi.spyOn(api, 'get').mockResolvedValue([] as any)

    renderAppShell('/')
    fireEvent.keyDown(screen.getByRole('button', { name: '用户菜单' }), { key: 'Enter' })
    await waitFor(() => {
      expect(getSpy).toHaveBeenCalledWith('message/notification', { page: 1, count: 20 })
    })

    const requestedPaths = getSpy.mock.calls.map(([path]) => String(path))
    expect(requestedPaths).not.toContain('system/logging/scopes')
    expect(requestedPaths).not.toContain('transfer/queue')
    expect(requestedPaths).not.toContain('download/')
    expect(requestedPaths).not.toContain('system/setup-wizard')
    expect(requestedPaths).toContain('plugin/nav')
  })

  it('普通成员侧边栏在「发现」分组自动展示已授权 user 级插件（如年度报告）', async () => {
    useAuthStore.setState({
      token: 'normal-token-annual',
      user: { id: 8, name: 'family', nickname: '家人', is_superuser: false },
      hydrated: true,
    })
    vi.spyOn(api, 'get').mockImplementation((async (path: string) => {
      if (path === 'plugin/nav') {
        return [
          {
            plugin_id: 'AnnualReport',
            nav_key: 'main',
            title: '年度报告',
            icon: 'sparkles',
            section: 'discover',
            order: 25,
          },
        ]
      }
      return []
    }) as any)

    renderAppShell('/recommend')
    await waitFor(() => {
      const links = screen.getAllByRole('link', { name: '年度报告' })
      expect(links.length).toBeGreaterThan(0)
      expect(links[0]).toHaveAttribute('href', '/plugins/AnnualReport')
    })
  })

  it('普通成员登录时隐藏全部管理员专属页面（含仪表板与搜索结果）、空分组与顶栏工具/日志入口，直接访问自动跳至推荐页', async () => {
    useAuthStore.setState({
      token: 'member-jwt-2',
      user: { id: 3, name: 'Nest', nickname: 'Nest', is_superuser: false },
      hydrated: true,
    })
    vi.spyOn(api, 'get').mockResolvedValue([] as any)

    const qc = createClient()
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/plugins']}>
          <Routes>
            <Route path="/" element={<AppShell requireAuth />}>
              <Route index element={<div data-testid="home-landing">仪表板内容</div>} />
              <Route path="recommend" element={<div data-testid="recommend-landing">推荐页内容</div>} />
              <Route path="plugins" element={<div data-testid="plugins-page">插件页</div>} />
              <Route path="resource" element={<div data-testid="resource-page">搜索结果页</div>} />
            </Route>
          </Routes>
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 1. 直接访问 /plugins 自动重定向至 /recommend，绝不渲染插件或仪表板页
    expect(await screen.findByTestId('recommend-landing')).toBeInTheDocument()
    expect(screen.queryByTestId('plugins-page')).toBeNull()
    expect(screen.queryByTestId('home-landing')).toBeNull()

    // 2. 侧边栏仅保留普通成员有权限的页面，隐藏仪表板、搜索结果与全部管理员专属页面
    expect(screen.getAllByRole('link', { name: '推荐' }).length).toBeGreaterThan(0)
    expect(screen.getByRole('link', { name: '电影' })).toBeInTheDocument()
    expect(screen.queryByRole('link', { name: '仪表板' })).toBeNull()
    expect(screen.queryByRole('link', { name: '搜索结果' })).toBeNull()
    expect(screen.queryByRole('link', { name: '插件' })).toBeNull()
    expect(screen.queryByRole('link', { name: '站点' })).toBeNull()
    expect(screen.queryByRole('link', { name: '设定' })).toBeNull()
    expect(screen.queryByRole('link', { name: '日志' })).toBeNull()
    expect(screen.queryByRole('link', { name: '工作流' })).toBeNull()
    expect(screen.queryByRole('link', { name: '下载管理' })).toBeNull()
    expect(screen.queryByRole('link', { name: '整理历史' })).toBeNull()
    expect(screen.queryByRole('link', { name: '文件管理' })).toBeNull()
    expect(screen.queryByRole('button', { name: '工具菜单' })).toBeNull()
    expect(screen.queryByRole('button', { name: '打开实时日志弹窗' })).toBeNull()
  })
})
