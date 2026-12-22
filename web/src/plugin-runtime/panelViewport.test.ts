import { afterEach, expect, it, vi } from 'vitest'
import { observePanelViewport, panelViewportHeight } from './panelViewport'

afterEach(() => {
  vi.unstubAllGlobals()
  document.body.replaceChildren()
})

it('扣除顶部、边框与底部导航，按窗口调整并忽略页面滚动', () => {
  const main = document.createElement('main')
  const wrapper = document.createElement('div')
  const frame = document.createElement('iframe')
  main.style.paddingBottom = '92px'
  wrapper.style.borderBottom = '1px solid'
  wrapper.append(frame)
  main.append(wrapper)
  document.body.append(main)
  vi.stubGlobal('innerHeight', 900)
  vi.spyOn(frame, 'getBoundingClientRect').mockImplementation(() => new DOMRect(0, 147 - window.scrollY, 600, 420))
  expect(panelViewportHeight(frame)).toBe(660)
  const changed = vi.fn(() => panelViewportHeight(frame))
  const stop = observePanelViewport(frame, changed)
  vi.stubGlobal('scrollY', 220)
  window.dispatchEvent(new Event('resize'))
  expect(changed).not.toHaveBeenCalled()
  vi.stubGlobal('innerHeight', 720)
  window.dispatchEvent(new Event('resize'))
  expect(changed).toHaveReturnedWith(480)
  stop()
  vi.stubGlobal('innerHeight', 1080)
  window.dispatchEvent(new Event('resize'))
  expect(changed).toHaveBeenCalledTimes(1)
})
