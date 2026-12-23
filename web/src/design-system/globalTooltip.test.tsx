import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { GlobalTooltipHost } from './components/GlobalTooltipHost'

function mockElementRect(el: Element, rect: Partial<DOMRect>) {
  const full: DOMRect = {
    x: rect.left ?? 100,
    y: rect.top ?? 120,
    left: rect.left ?? 100,
    top: rect.top ?? 120,
    right: (rect.left ?? 100) + (rect.width ?? 120),
    bottom: (rect.top ?? 120) + (rect.height ?? 28),
    width: rect.width ?? 120,
    height: rect.height ?? 28,
    toJSON: () => ({}),
  }
  vi.spyOn(el, 'getBoundingClientRect').mockReturnValue(full)
}

describe('GlobalTooltipHost', () => {
  beforeEach(() => {
    vi.useFakeTimers()
  })

  afterEach(() => {
    cleanup()
    vi.useRealTimers()
    vi.restoreAllMocks()
  })

  it('接管主站原生 title 属性并剥离浏览器黑框，渲染统一 Tooltip', () => {
    render(
      <>
        <GlobalTooltipHost />
        <span data-testid="trunc-title" title="29岁单身冒险家的日常">
          29岁单身冒险...
        </span>
      </>,
    )

    const target = screen.getByTestId('trunc-title')
    mockElementRect(target, { left: 200, top: 200, width: 140, height: 24 })

    fireEvent.pointerOver(target, { bubbles: true, pointerType: 'mouse' })
    // 立即剥离原生 title，阻止浏览器弹出默认黑框
    expect(target.getAttribute('title')).toBeNull()
    expect(target.getAttribute('data-mp-tooltip')).toBe('29岁单身冒险家的日常')

    act(() => {
      vi.advanceTimersByTime(220)
    })

    const tooltip = screen.getByRole('tooltip')
    expect(tooltip).toHaveTextContent('29岁单身冒险家的日常')
    expect(tooltip.getAttribute('data-mp-global-tooltip')).toBe('true')

    // 移出后自动隐藏
    fireEvent.pointerOut(target, { bubbles: true, pointerType: 'mouse', relatedTarget: document.body })
    expect(screen.queryByRole('tooltip')).toBeNull()
  })

  it('穿透 Shadow DOM 接管插件内部的原生 title 提示', () => {
    render(<GlobalTooltipHost />)
    const host = document.createElement('div')
    document.body.appendChild(host)
    const shadow = host.attachShadow({ mode: 'open' })
    const btn = document.createElement('button')
    btn.title = '推送当前分册至通知渠道'
    btn.textContent = '推送'
    shadow.appendChild(btn)
    mockElementRect(btn, { left: 320, top: 240, width: 100, height: 32 })

    const ev = new Event('pointerover', { bubbles: true, composed: true }) as PointerEvent
    Object.defineProperty(ev, 'pointerType', { value: 'mouse' })
    btn.dispatchEvent(ev)

    expect(btn.getAttribute('title')).toBeNull()
    act(() => {
      vi.advanceTimersByTime(220)
    })
    expect(screen.getByRole('tooltip')).toHaveTextContent('推送当前分册至通知渠道')

    // 按 Escape 立即关闭
    fireEvent.keyDown(document, { key: 'Escape' })
    expect(screen.queryByRole('tooltip')).toBeNull()
    host.remove()
  })

  it('顶部空间不足时自动向下翻转定位', () => {
    render(
      <>
        <GlobalTooltipHost />
        <button data-testid="top-edge" title="顶边按钮提示">
          顶边
        </button>
      </>,
    )

    const btn = screen.getByTestId('top-edge')
    mockElementRect(btn, { left: 100, top: 4, width: 80, height: 24 })

    fireEvent.pointerOver(btn, { bubbles: true, pointerType: 'mouse' })
    act(() => {
      vi.advanceTimersByTime(220)
    })

    const tooltip = screen.getByRole('tooltip')
    expect(tooltip.getAttribute('data-side')).toBe('bottom')
  })
})
