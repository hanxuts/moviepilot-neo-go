// 以文档顶部为基准。宿主页滚动时 iframe 的可用高度不应跟着增长。
export function panelViewportHeight(frame: HTMLIFrameElement): number {
  const main = frame.closest('main')
  const padding = main ? parseFloat(getComputedStyle(main).paddingBottom) || 0 : 0
  const border = frame.parentElement ? parseFloat(getComputedStyle(frame.parentElement).borderBottomWidth) || 0 : 0
  const top = frame.getBoundingClientRect().top + window.scrollY
  return Math.max(0, Math.floor(window.innerHeight - top - padding - border))
}

export function observePanelViewport(frame: HTMLIFrameElement, onChange: () => void) {
  let previous = panelViewportHeight(frame)
  const measure = () => {
    const height = panelViewportHeight(frame)
    if (height === previous) return
    previous = height
    onChange()
  }
  const observer = typeof ResizeObserver === 'function' ? new ResizeObserver(measure) : undefined
  const main = frame.closest('main')
  // 标题换行、诊断横幅、主站导航布局都会改变面板起点。
  for (let node = frame.parentElement; node && node !== document.body; node = node.parentElement) {
    observer?.observe(node)
    if (node === main) break
  }
  if (main?.previousElementSibling) observer?.observe(main.previousElementSibling)
  main?.addEventListener('animationend', measure)
  window.addEventListener('resize', measure)
  return () => {
    observer?.disconnect()
    main?.removeEventListener('animationend', measure)
    window.removeEventListener('resize', measure)
  }
}
