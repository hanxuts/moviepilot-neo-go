import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from 'vitest'
import React from 'react'
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { Link, RouterProvider, createMemoryRouter } from 'react-router-dom'
import {
  ConfirmDialog,
  DangerConfirmDialog,
  DataTable,
  Drawer,
  HeaderTab,
  NumberInput,
  PageTitle,
  Slider,
  UnsavedChangesBar,
  useUnsavedGuard,
} from '@/design-system'

afterEach(() => cleanup())

// jsdom 的 AbortSignal 与 Node undici 的 Request 不兼容：数据路由导航时会报 RequestInit signal 类型错误，测试内剥离 signal
const NativeRequest = globalThis.Request
class JsdomSafeRequest extends NativeRequest {
  constructor(input: RequestInfo | URL, init?: RequestInit) {
    const { signal: _signal, ...rest } = init ?? {}
    void _signal
    super(input, rest)
  }
}
beforeAll(() => vi.stubGlobal('Request', JsdomSafeRequest))
afterAll(() => vi.unstubAllGlobals())

describe('DangerConfirmDialog', () => {
  it('渲染影响范围列表与具体动作文案，确认后回调', () => {
    const onConfirm = vi.fn()
    render(
      <DangerConfirmDialog
        open
        onOpenChange={() => {}}
        title="停止 302 反代？"
        description="正在播放的 Emby 会立刻断流。"
        impacts={['在播会话中断', '直链播放不可用']}
        confirmText="停止反代"
        onConfirm={onConfirm}
      />,
    )
    expect(screen.getByRole('alertdialog')).toBeInTheDocument()
    const list = screen.getByRole('list', { name: '影响范围' })
    expect(list.querySelectorAll('li')).toHaveLength(2)
    expect(screen.getByText('在播会话中断')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '停止反代' }))
    expect(onConfirm).toHaveBeenCalledTimes(1)
  })

  it('需要输入名称时未匹配禁用确认，匹配后可回车确认', () => {
    const onConfirm = vi.fn()
    render(
      <DangerConfirmDialog
        open
        onOpenChange={() => {}}
        title="删除映射？"
        confirmText="删除映射"
        confirmPhrase="Movies"
        onConfirm={onConfirm}
      />,
    )
    const btn = screen.getByRole('button', { name: '删除映射' })
    expect(btn).toBeDisabled()
    const input = screen.getByLabelText(/以确认/)
    fireEvent.change(input, { target: { value: 'Movie' } })
    expect(btn).toBeDisabled()
    fireEvent.keyDown(input, { key: 'Enter' })
    expect(onConfirm).not.toHaveBeenCalled()
    fireEvent.change(input, { target: { value: 'Movies' } })
    expect(btn).toBeEnabled()
    fireEvent.keyDown(input, { key: 'Enter' })
    expect(onConfirm).toHaveBeenCalledTimes(1)
  })

  it('加载中不可取消关闭', () => {
    const onOpenChange = vi.fn()
    render(
      <DangerConfirmDialog open onOpenChange={onOpenChange} title="清空日志？" confirmText="清空日志" loading onConfirm={() => {}} />,
    )
    expect(screen.getByRole('button', { name: '取消' })).toBeDisabled()
    expect(screen.queryByRole('button', { name: '关闭' })).not.toBeInTheDocument()
    fireEvent.keyDown(screen.getByRole('alertdialog'), { key: 'Escape' })
    expect(onOpenChange).not.toHaveBeenCalled()
  })
})

describe('UnsavedChangesBar', () => {
  it('不可见时不渲染，可见时展示数量并触发保存 / 放弃', () => {
    const onSave = vi.fn()
    const onDiscard = vi.fn()
    const { rerender } = render(<UnsavedChangesBar visible={false} count={3} onSave={onSave} onDiscard={onDiscard} />)
    expect(screen.queryByRole('region', { name: '未保存更改' })).not.toBeInTheDocument()
    rerender(<UnsavedChangesBar visible count={3} onSave={onSave} onDiscard={onDiscard} />)
    expect(screen.getByRole('status')).toHaveTextContent('有 3 项未保存更改')
    fireEvent.click(screen.getByRole('button', { name: '保存' }))
    fireEvent.click(screen.getByRole('button', { name: '放弃' }))
    expect(onSave).toHaveBeenCalledTimes(1)
    expect(onDiscard).toHaveBeenCalledTimes(1)
  })
})

function GuardHarness({ initialDirty = true, withLink = false }: { initialDirty?: boolean; withLink?: boolean }) {
  const [dirty, setDirty] = React.useState(initialDirty)
  const [tab, setTab] = React.useState('a')
  const { confirmLeave, guardDialog } = useUnsavedGuard(dirty, { count: 2 })
  return (
    <div>
      <span data-testid="tab">{tab}</span>
      <button type="button" onClick={() => confirmLeave(() => setTab('b'))}>
        切换页签
      </button>
      <button type="button" onClick={() => setDirty(false)}>
        标记已保存
      </button>
      {withLink && <Link to="/other">去别处</Link>}
      {guardDialog}
    </div>
  )
}

describe('useUnsavedGuard', () => {
  it('无 Router 环境下可用：脏状态切页签先确认，继续编辑则保持原页签', () => {
    render(<GuardHarness />)
    fireEvent.click(screen.getByRole('button', { name: '切换页签' }))
    expect(screen.getByText('放弃未保存的更改？')).toBeInTheDocument()
    expect(screen.getByText('有 2 项更改尚未保存，离开后将丢失。')).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '继续编辑' }))
    expect(screen.getByTestId('tab')).toHaveTextContent('a')
  })

  it('确认放弃后执行动作；非脏状态直接执行', () => {
    render(<GuardHarness />)
    fireEvent.click(screen.getByRole('button', { name: '切换页签' }))
    fireEvent.click(screen.getByRole('button', { name: '放弃更改' }))
    expect(screen.getByTestId('tab')).toHaveTextContent('b')
    cleanup()
    render(<GuardHarness initialDirty={false} />)
    fireEvent.click(screen.getByRole('button', { name: '切换页签' }))
    expect(screen.queryByText('放弃未保存的更改？')).not.toBeInTheDocument()
    expect(screen.getByTestId('tab')).toHaveTextContent('b')
  })

  it('数据路由下拦截跨页面跳转，确认放弃后放行', async () => {
    const router = createMemoryRouter(
      [
        { path: '/', element: <GuardHarness withLink /> },
        { path: '/other', element: <p>别处页面</p> },
      ],
      { initialEntries: ['/'] },
    )
    render(<RouterProvider router={router} />)
    await act(async () => {
      fireEvent.click(screen.getByRole('link', { name: '去别处' }))
    })
    expect(screen.getByText('放弃未保存的更改？')).toBeInTheDocument()
    expect(router.state.location.pathname).toBe('/')
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: '继续编辑' }))
    })
    expect(router.state.location.pathname).toBe('/')
    await act(async () => {
      fireEvent.click(screen.getByRole('link', { name: '去别处' }))
    })
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: '放弃更改' }))
    })
    expect(await screen.findByText('别处页面')).toBeInTheDocument()
  })

  it('已保存（非脏）时路由跳转不拦截，并注册 / 注销 beforeunload', async () => {
    const addSpy = vi.spyOn(window, 'addEventListener')
    const removeSpy = vi.spyOn(window, 'removeEventListener')
    const router = createMemoryRouter(
      [
        { path: '/', element: <GuardHarness withLink /> },
        { path: '/other', element: <p>别处页面</p> },
      ],
      { initialEntries: ['/'] },
    )
    render(<RouterProvider router={router} />)
    expect(addSpy.mock.calls.some(([type]) => type === 'beforeunload')).toBe(true)
    await act(async () => {
      fireEvent.click(screen.getByRole('button', { name: '标记已保存' }))
    })
    expect(removeSpy.mock.calls.some(([type]) => type === 'beforeunload')).toBe(true)
    await act(async () => {
      fireEvent.click(screen.getByRole('link', { name: '去别处' }))
    })
    expect(await screen.findByText('别处页面')).toBeInTheDocument()
    addSpy.mockRestore()
    removeSpy.mockRestore()
  })
})

describe('页面语义标题', () => {
  it('HeaderTab 输出「页面名 · 当前页签」h1，heading=false 时不输出', () => {
    const items = [
      { value: 'system', label: '系统' },
      { value: 'rules', label: '规则' },
    ]
    const { rerender } = render(<HeaderTab inline title="系统设定" items={items} value="rules" onChange={() => {}} />)
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('系统设定 · 规则')
    rerender(<HeaderTab inline items={items} value="system" onChange={() => {}} />)
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('系统')
    rerender(<HeaderTab inline heading={false} items={items} value="system" onChange={() => {}} />)
    expect(screen.queryByRole('heading', { level: 1 })).not.toBeInTheDocument()
  })

  it('PageTitle 默认 sr-only', () => {
    render(<PageTitle>文件管理</PageTitle>)
    expect(screen.getByRole('heading', { level: 1, name: '文件管理' })).toHaveClass('sr-only')
  })
})

describe('tokens.css 对比度与热区底线', () => {
  it('双主题主色、次要文字、状态色、禁用色与触控热区规则齐全', async () => {
    const fs = await import('node:fs')
    const path = await import('node:path')
    const css = fs.readFileSync(path.resolve(__dirname, 'tokens.css'), 'utf8')
    expect(css).toContain('--accent-primary: #6C5AE0')
    expect(css).toContain('--accent-primary: #6450C8')
    expect(css).toContain('--fg-muted: #969CAA')
    expect(css).toContain('--fg-muted: #52596B')
    expect(css).toContain('--media-stage-bg:')
    expect(css).toContain('.mp-number-input-stack')
    expect(css).toContain('--status-err-solid: #DC2626')
    expect(css).toContain('--status-ok: #147437')
    expect(css).toContain('--status-warn: #A14A08')
    expect(css).toContain('.mp-type-hero')
    expect(css).toContain('.mp-text-ui')
    expect(css).toContain('.mp-text-body')
    expect(css).toContain('line-height: 16px')
    expect(css).toContain('font-size: max(13px, var(--text-body-min))')
    expect(css).toContain('line-height: 20px')
    expect(css).toContain('@media (pointer: coarse)')
    expect(css).toContain('min-width: 40px')
    // --font-mono 必须在通用 monospace 之前配置中文黑体回退，防止 Windows 落回宋体 SimSun
    const monoLine = css.split('\n').find(l => l.includes('--font-mono:')) || ''
    expect(monoLine).toContain('Microsoft YaHei')
    expect(monoLine).toContain('PingFang SC')
    expect(monoLine.indexOf('Microsoft YaHei')).toBeLessThan(monoLine.indexOf('ui-monospace'))
    expect(css).toContain('textarea::placeholder')
    // Batch UI 1: Motion Tokens、深暗舞台成功色、亮色禁用色、排版均衡、防抖动悬停与降级动效
    expect(css).toContain('--mp-dur-instant: 120ms')
    expect(css).toContain('--mp-dur-fast: 160ms')
    expect(css).toContain('--mp-dur-normal: 200ms')
    expect(css).toContain('--mp-dur-overlay: 240ms')
    expect(css).toContain('--mp-ease-out:')
    expect(css).toContain('--mp-ease-in:')
    expect(css).toContain('--mp-ease-std:')
    expect(css).toContain('--media-stage-ok: #34D399')
    expect(css).toContain('--media-stage-ok-soft: rgba(52, 211, 153, 0.18)')
    expect(css).toContain('--fg-disabled: #6E778B')
    expect(css).toContain('text-wrap: balance')
    expect(css).toContain('text-wrap: pretty')
    expect(css).toContain('.mp-hover-area:hover .mp-hover-lift')
    expect(css).not.toContain('.mp-hover-lift:hover')
    expect(css).toContain('@keyframes mp-dialog-out')
    expect(css).toContain('@keyframes mp-drawer-bottom-out')
    expect(css).toContain('[class*="group-hover:scale-"]')
    expect(css).toContain('[class*="active:scale-"]:active')
  })
})

describe('Batch UI 1 原语无障碍与退场动效回归', () => {
  it('ConfirmDialog 显式 confirmText 渲染具体动作文案且绑定 Dialog 退场动画类', () => {
    const onConfirm = vi.fn()
    render(
      <ConfirmDialog
        open
        onOpenChange={() => {}}
        title="删除站点"
        description="删除后不可恢复"
        confirmText="删除站点"
        onConfirm={onConfirm}
      />,
    )
    const dialog = screen.getByRole('dialog')
    expect(dialog.className).toContain('data-[state=closed]:mp-anim-dialog-out')
    const overlay = document.querySelector('[class*="mp-anim-fade-out"]')
    expect(overlay).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: '删除站点' }))
    expect(onConfirm).toHaveBeenCalledTimes(1)
  })

  it('外部 SDK 省略 confirmText 时仍有可访问的确认按钮并执行回调', () => {
    const onConfirm = vi.fn()
    render(
      <ConfirmDialog
        open
        onOpenChange={() => {}}
        title="旧插件确认"
        description="兼容省略确认文案的既有调用"
        onConfirm={onConfirm}
      />,
    )
    fireEvent.click(screen.getByRole('button', { name: /^确认$/ }))
    expect(onConfirm).toHaveBeenCalledTimes(1)
  })

  it('Drawer 右侧与底部抽屉均绑定 data-[state=closed] 退场动画类', () => {
    const { rerender } = render(
      <Drawer open onOpenChange={() => {}} title="右侧抽屉" side="right">
        内容
      </Drawer>,
    )
    expect(screen.getByRole('dialog').className).toContain('data-[state=closed]:mp-anim-drawer-right-out')
    rerender(
      <Drawer open onOpenChange={() => {}} title="底部抽屉" side="bottom">
        内容
      </Drawer>,
    )
    expect(screen.getByRole('dialog').className).toContain('data-[state=closed]:mp-anim-drawer-bottom-out')
  })

  it('DataTable 排序表头按钮使用已定义的 var(--accent-primary) 焦点环', () => {
    render(
      <DataTable
        data={[{ id: 1, name: 'Demo' }]}
        columns={[{ accessorKey: 'name', header: '名称', enableSorting: true }]}
      />,
    )
    const sortBtn = screen.getByRole('button', { name: '名称' })
    expect(sortBtn.className).toContain('focus-visible:ring-[var(--accent-primary)]')
    expect(sortBtn.className).not.toContain('--focus-ring')
  })

  it('NumberInput 与 Slider 在移动端满足 >=36px 触控高度基线', () => {
    render(
      <div>
        <NumberInput size="sm" value={10} onValueChange={() => {}} aria-label="最低评分数" />
        <Slider value={7} min={0} max={9} onValueChange={() => {}} aria-label="最低评分" />
      </div>,
    )
    const numInput = screen.getByRole('textbox', { name: '最低评分数' })
    expect(numInput.className).toContain('min-h-[36px]')
    const slider = screen.getByRole('slider', { name: '最低评分' })
    expect(slider.parentElement?.className).toContain('h-9')
  })
})

describe('Button loading 图标替换防挤压', () => {
  it('纯图标按钮在 loading 时仅渲染单个居中转圈图标，不与原图标并排挤压', async () => {
    const { Button } = await import('./components/Primitives')
    const { RefreshCw } = await import('lucide-react')
    const { container } = render(
      <Button size="icon-sm" loading aria-label="刷新">
        <RefreshCw className="h-3.5 w-3.5" />
      </Button>,
    )
    expect(container.querySelectorAll('svg')).toHaveLength(1)
  })

  it('未传 icon 尺寸但仅含图标子节点的按钮，loading 时同样替换为单个居中转圈', async () => {
    const { Button } = await import('./components/Primitives')
    const { MoreHorizontal } = await import('lucide-react')
    const { container } = render(
      <Button size="xs" loading aria-label="更多">
        <MoreHorizontal className="h-3.5 w-3.5" />
      </Button>,
    )
    expect(container.querySelectorAll('svg')).toHaveLength(1)
  })

  it('带前置图标文字按钮在 loading 时原地替换图标并保留尺寸与文案', async () => {
    const { Button } = await import('./components/Primitives')
    const { RefreshCw } = await import('lucide-react')
    const { container } = render(
      <Button size="xs" loading>
        <RefreshCw className="h-3 w-3" />
        刷新数据
      </Button>,
    )
    const svgs = container.querySelectorAll('svg')
    expect(svgs).toHaveLength(1)
    expect(svgs[0].getAttribute('class') || '').toContain('h-3')
    expect(svgs[0].getAttribute('class') || '').toContain('animate-spin')
    expect(screen.getByRole('button', { name: '刷新数据' })).toBeDisabled()
  })

  it('Fragment 包裹图标与文案时（如恢复/暂停订阅按钮）仍原地替换避免双图标', async () => {
    const { Button } = await import('./components/Primitives')
    const { Play } = await import('lucide-react')
    const { container } = render(
      <Button size="sm" loading>
        <>
          <Play className="h-3.5 w-3.5" />
          恢复订阅
        </>
      </Button>,
    )
    expect(container.querySelectorAll('svg')).toHaveLength(1)
    expect(screen.getByRole('button', { name: '恢复订阅' })).toBeDisabled()
  })

  it('行内 span 包裹图标与文案时（justify-between 弹层按钮）原地替换且不破坏双段结构', async () => {
    const { Button } = await import('./components/Primitives')
    const { Bug } = await import('lucide-react')
    const { container } = render(
      <Button size="xs" loading className="w-full justify-between">
        <span className="inline-flex items-center gap-1.5">
          <Bug className="h-3 w-3" />
          调试采集（30分钟）
        </span>
        <span>关闭</span>
      </Button>,
    )
    const svgs = container.querySelectorAll('svg')
    expect(svgs).toHaveLength(1)
    expect(svgs[0].getAttribute('class') || '').toContain('animate-spin')
    // 仍保持 button 下只有 2 个直接 span 子节点，justify-between 布局不被第三个外层图标拆散
    const button = container.querySelector('button')!
    expect(button.children).toHaveLength(2)
  })

  it('响应式隐藏文案按钮（hidden md:inline）在 loading 时仍严格渲染单个旋转图标', async () => {
    const { Button } = await import('./components/Primitives')
    const { RefreshCw } = await import('lucide-react')
    const { container } = render(
      <Button size="sm" variant="ghost" loading>
        <RefreshCw className="h-3.5 w-3.5" />
        <span className="hidden md:inline">刷新数据</span>
      </Button>,
    )
    expect(container.querySelectorAll('svg')).toHaveLength(1)
  })

  it('纯文字按钮或调用方已手动隐藏图标时，loading 自动前置单个旋转图标', async () => {
    const { Button } = await import('./components/Primitives')
    const { RefreshCw } = await import('lucide-react')
    const loading = true
    const { container } = render(
      <Button size="sm" loading={loading}>
        {!loading && <RefreshCw className="h-3.5 w-3.5" />}
        重新加载
      </Button>,
    )
    expect(container.querySelectorAll('svg')).toHaveLength(1)
    expect(screen.getByRole('button', { name: '重新加载' })).toBeDisabled()
  })

  it('Batch UI 3：SearchInput 空态展示右置 <kbd>/</kbd>，输入非空时隐去避免与清空按钮重叠；SegmentedControl 透传 title', async () => {
    const { SearchInput } = await import('./components/Primitives')
    const { SegmentedControl } = await import('./components/Controls')
    const { container, rerender } = render(
      <>
        <SearchInput value="" onValueChange={() => {}} placeholder="搜索片名" shortcutHint="/" />
        <SegmentedControl
          value="H"
          onValueChange={() => {}}
          options={[
            { value: 'R', label: '订阅中' },
            { value: 'H', label: '洗版待机', title: '已完结，持续监控更优画质' },
          ]}
        />
      </>,
    )

    const kbd = container.querySelector('kbd')
    expect(kbd).not.toBeNull()
    expect(kbd?.textContent).toBe('/')
    expect(screen.queryByRole('button', { name: '清空搜索' })).toBeNull()
    expect(screen.getByRole('radio', { name: '洗版待机' })).toHaveAttribute('title', '已完结，持续监控更优画质')

    rerender(<SearchInput value="沙丘" onValueChange={() => {}} placeholder="搜索片名" shortcutHint="/" />)
    expect(container.querySelector('kbd')).toBeNull()
    expect(screen.getByRole('button', { name: '清空搜索' })).toBeInTheDocument()
  })
})

describe('Batch UI 4：Type Scale、4px 栅格、圆角、显式过渡与原语统一门禁', () => {
  it('全站非测试源码零破下限/非标字号、零裸 text-[11px]、零 transition-all、零非 4px 间距且 DashboardWidgets 统一使用 SegmentedControl', async () => {
    const fs = await import('node:fs')
    const path = await import('node:path')
    const srcRoot = path.resolve(__dirname, '..')

    const files: string[] = []
    const walk = (dir: string) => {
      for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
        const full = path.join(dir, entry.name)
        if (entry.isDirectory()) {
          walk(full)
        } else if (/\.(ts|tsx|css)$/.test(entry.name) && !/\.(test|spec)\./.test(entry.name)) {
          files.push(full)
        }
      }
    }
    walk(srcRoot)

    const forbiddenTextRe = /\btext-\[(10\.5|11|11\.5|12\.5|13\.5|15|17|18|19|21|22|23|26|27|32)px\]/
    const non4GridRe = /\b(gap-2\.5|gap-3\.5|space-y-2\.5|space-y-3\.5|p-2\.5|p-3\.5)\b/

    const textHits: string[] = []
    const transitionAllHits: string[] = []
    const non4GridHits: string[] = []
    const shadowXsHits: string[] = []

    for (const file of files) {
      const content = fs.readFileSync(file, 'utf8')
      const rel = path.relative(srcRoot, file)
      if (forbiddenTextRe.test(content)) textHits.push(rel)
      if (content.includes('transition-all')) transitionAllHits.push(rel)
      if (non4GridRe.test(content)) non4GridHits.push(rel)
      if (content.includes('shadow-xs')) shadowXsHits.push(rel)
    }

    expect(textHits).toEqual([])
    expect(transitionAllHits).toEqual([])
    expect(non4GridHits).toEqual([])
    expect(shadowXsHits).toEqual([])

    const widgetsSrc = fs.readFileSync(path.resolve(srcRoot, 'features/dashboard/DashboardWidgets.tsx'), 'utf8')
    expect(widgetsSrc).toContain('<SegmentedControl')
    expect(widgetsSrc).not.toContain('text-[10.5px]')
    expect(widgetsSrc).not.toContain('shadow-xs')
  })

  it('SectionHeader 使用 14px (text-sm)，Surface sm 使用 16px (p-4)，SegmentedControl xs 支持 tab 模式', async () => {
    const { SectionHeader, Surface } = await import('./components/Primitives')
    const { SegmentedControl } = await import('./components/Controls')
    const onChange = vi.fn()
    const { container } = render(
      <Surface padding="sm" data-testid="compact-surface">
        <SectionHeader title="网络诊断" />
        <SegmentedControl
          size="xs"
          roleMode="tab"
          ariaLabel="切换网盘"
          value="local"
          onValueChange={onChange}
          options={[
            { value: 'local', label: '本地' },
            { value: 'alipan', label: '阿里' },
          ]}
        />
      </Surface>,
    )

    expect(screen.getByTestId('compact-surface').className).toContain('p-4')
    expect(screen.getByRole('heading', { level: 2, name: '网络诊断' }).className).toContain('text-sm')
    const tabAlipan = screen.getByRole('tab', { name: '阿里' })
    expect(tabAlipan.className).toContain('mp-text-ui')
    fireEvent.click(tabAlipan)
    expect(onChange).toHaveBeenCalledWith('alipan')
    expect(container.querySelector('.shadow-xs')).toBeNull()
  })

  it('Phase 4/5 终局门禁：工作流内置模板横向步长 >= 380px，且全站源码零残余「右上角」指路文案', async () => {
    const fs = await import('node:fs')
    const path = await import('node:path')
    const { BUILTIN_WORKFLOW_TEMPLATES } = await import('@/features/workflows/WorkflowTemplateDialog')

    // 1. 校验所有内置模板相邻节点横向步长 >= 380px，避免连线标签与 Handle 重叠
    expect(BUILTIN_WORKFLOW_TEMPLATES.length).toBeGreaterThan(0)
    for (const tpl of BUILTIN_WORKFLOW_TEMPLATES) {
      const xs = tpl.actions.map(a => a.position?.x ?? 0).sort((a, b) => a - b)
      for (let i = 1; i < xs.length; i += 1) {
        expect(xs[i] - xs[i - 1], `模板 ${tpl.id} 步长不足`).toBeGreaterThanOrEqual(380)
      }
    }

    // 2. 校验全站非测试源码不再出现「点击右上角 / 可在右上角」等指路废话
    const srcRoot = path.resolve(__dirname, '..')
    const badCopyHits: string[] = []
    const walk = (dir: string) => {
      for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
        const full = path.join(dir, entry.name)
        if (entry.isDirectory()) {
          walk(full)
        } else if (/\.(ts|tsx)$/.test(entry.name) && !/\.(test|spec)\./.test(entry.name)) {
          const content = fs.readFileSync(full, 'utf8')
          if (/(点击|可在)右上角/.test(content)) {
            badCopyHits.push(path.relative(srcRoot, full))
          }
        }
      }
    }
    walk(srcRoot)
    expect(badCopyHits).toEqual([])
  })
})
