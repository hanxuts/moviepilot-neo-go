import React, { useEffect, useLayoutEffect, useRef, useState } from 'react'
import { createPortal } from 'react-dom'
import { cn } from '../cn'

const TOOLTIP_ATTR = 'data-mp-tooltip'
const OPEN_DELAY_MS = 200
const WARM_OPEN_DELAY_MS = 45
const WARM_WINDOW_MS = 400
const VIEWPORT_MARGIN = 8
const SIDE_OFFSET = 8

interface ActiveTooltipState {
  target: Element
  text: string
  placement: 'top' | 'bottom'
  left: number
  top: number
  ready: boolean
}

/**
 * 读取并接管元素的提示文本：
 * - 若存在原生 title 属性，立即迁移到 data-mp-tooltip 并移除 title，彻底禁止浏览器弹出原生黑框；
 * - 兼容 React / 第三方插件在运行时动态更新 title 属性。
 */
function claimTooltipText(el: Element): string {
  const nativeTitle = el.getAttribute('title')
  if (nativeTitle !== null) {
    const trimmed = nativeTitle.trim()
    el.removeAttribute('title')
    if (trimmed) {
      el.setAttribute(TOOLTIP_ATTR, trimmed)
      // 若无可见文本且未显式设置 aria-label，保留无障碍朗读标签
      if (!el.getAttribute('aria-label') && !(el.textContent || '').trim()) {
        el.setAttribute('aria-label', trimmed)
      }
      return trimmed
    }
    el.removeAttribute(TOOLTIP_ATTR)
    return ''
  }
  return (el.getAttribute(TOOLTIP_ATTR) || '').trim()
}

function isManagedByRadixTooltip(el: Element): boolean {
  const state = el.getAttribute('data-state')
  if (state === 'delayed-open' || state === 'instant-open') return true
  if (state === 'closed' && el.hasAttribute('data-radix-collection-item') === false) {
    // Radix TooltipTrigger 会挂 data-state（closed / delayed-open / instant-open）且配合 aria-describedby
    const describedBy = el.getAttribute('aria-describedby') || ''
    if (describedBy.includes('radix')) return true
  }
  return false
}

/**
 * 沿 composedPath（原生穿透任意深度 Shadow DOM，覆盖所有官方/ESM 插件）查找首个带提示的元素。
 */
function findTooltipCandidate(path: EventTarget[]): { el: Element; text: string } | null {
  for (const node of path) {
    if (!(node instanceof Element)) continue
    const tag = node.tagName
    if (tag === 'IFRAME' || tag === 'HTML' || tag === 'BODY') continue
    if (node.getAttribute('data-mp-native-tooltip') === 'off') {
      if (node.hasAttribute('title')) node.removeAttribute('title')
      continue
    }
    const text = claimTooltipText(node)
    if (!text) continue
    // 若该元素已由 Radix <Tooltip> 接管，则不弹出重复浮层（但已清理原生 title 避免双框）
    if (isManagedByRadixTooltip(node)) return null
    return { el: node, text }
  }
  return null
}

function computeTooltipPosition(
  targetRect: DOMRect,
  tipWidth: number,
  tipHeight: number,
): { left: number; top: number; placement: 'top' | 'bottom' } {
  const vw = window.innerWidth
  const vh = window.innerHeight

  let placement: 'top' | 'bottom' = 'top'
  let top = targetRect.top - tipHeight - SIDE_OFFSET
  if (top < VIEWPORT_MARGIN) {
    const bottomTop = targetRect.bottom + SIDE_OFFSET
    if (bottomTop + tipHeight <= vh - VIEWPORT_MARGIN || bottomTop > Math.abs(top)) {
      placement = 'bottom'
      top = bottomTop
    }
  }
  top = Math.max(VIEWPORT_MARGIN, Math.min(top, Math.max(VIEWPORT_MARGIN, vh - tipHeight - VIEWPORT_MARGIN)))

  const centerX = targetRect.left + targetRect.width / 2 - tipWidth / 2
  const left = Math.max(
    VIEWPORT_MARGIN,
    Math.min(centerX, Math.max(VIEWPORT_MARGIN, vw - tipWidth - VIEWPORT_MARGIN)),
  )

  return { left, top, placement }
}

/**
 * 全站统一 Tooltip 托管器（含 Shadow DOM 穿透）：
 * 挂载在应用根节点，自动将主站及所有插件（含 Shadow DOM ESM 插件）中的原生 title / data-mp-tooltip
 * 统一接管为与设计系统 TooltipContent 完全同源的高级悬浮提示，彻底消除浏览器原生黑框。
 */
export const GlobalTooltipHost: React.FC = () => {
  const [tip, setTip] = useState<ActiveTooltipState | null>(null)
  const tipRef = useRef<HTMLDivElement | null>(null)
  const openTimerRef = useRef<number | null>(null)
  const activeTargetRef = useRef<Element | null>(null)
  const lastClosedAtRef = useRef<number>(0)

  useEffect(() => {
    if (typeof document === 'undefined') return

    const clearOpenTimer = () => {
      if (openTimerRef.current !== null) {
        window.clearTimeout(openTimerRef.current)
        openTimerRef.current = null
      }
    }

    const hide = (markWarm = false) => {
      clearOpenTimer()
      if (activeTargetRef.current) {
        activeTargetRef.current = null
        if (markWarm) {
          lastClosedAtRef.current = Date.now()
        }
        setTip(null)
      }
    }

    const scheduleShow = (el: Element, text: string, immediate = false) => {
      clearOpenTimer()
      if (activeTargetRef.current === el) {
        setTip(prev => (prev && prev.target === el ? { ...prev, text } : prev))
        return
      }
      const isWarm = activeTargetRef.current !== null || Date.now() - lastClosedAtRef.current < WARM_WINDOW_MS
      const delay = immediate ? 0 : isWarm ? WARM_OPEN_DELAY_MS : OPEN_DELAY_MS

      const commit = () => {
        if (!el.isConnected) {
          hide(false)
          return
        }
        const latestText = claimTooltipText(el) || text
        if (!latestText || isManagedByRadixTooltip(el)) {
          hide(false)
          return
        }
        const rect = el.getBoundingClientRect()
        if (rect.width === 0 && rect.height === 0) {
          hide(false)
          return
        }
        activeTargetRef.current = el
        setTip({
          target: el,
          text: latestText,
          placement: 'top',
          left: rect.left + rect.width / 2,
          top: rect.top - SIDE_OFFSET,
          ready: false,
        })
      }

      if (delay <= 0) {
        commit()
      } else {
        openTimerRef.current = window.setTimeout(commit, delay)
      }
    }

    const handlePointerOver = (e: PointerEvent) => {
      if (e.pointerType === 'touch') return
      const path = typeof e.composedPath === 'function' ? e.composedPath() : e.target ? [e.target] : []
      const hit = findTooltipCandidate(path)
      if (!hit) {
        if (activeTargetRef.current) {
          const related = e.target instanceof Node ? e.target : null
          if (!related || !activeTargetRef.current.contains(related)) {
            hide(true)
          }
        } else {
          clearOpenTimer()
        }
        return
      }
      scheduleShow(hit.el, hit.text)
    }

    const handlePointerOut = (e: PointerEvent) => {
      if (e.pointerType === 'touch') return
      const cur = activeTargetRef.current
      if (!cur) {
        clearOpenTimer()
        return
      }
      const related = e.relatedTarget
      if (related instanceof Node && cur.contains(related)) return
      hide(true)
    }

    const handleFocusIn = (e: FocusEvent) => {
      const target = e.target
      // 仅响应键盘聚焦（:focus-visible），避免鼠标点击按钮后残留提示框
      if (target instanceof Element) {
        try {
          if (!target.matches(':focus-visible')) return
        } catch {
          return
        }
      }
      const path = typeof e.composedPath === 'function' ? e.composedPath() : target ? [target] : []
      const hit = findTooltipCandidate(path)
      if (!hit) return
      scheduleShow(hit.el, hit.text, true)
    }

    const handleFocusOut = () => hide(false)
    const handlePointerDown = () => hide(false)
    const handleScrollOrResize = () => hide(false)
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') hide(false)
    }

    document.addEventListener('pointerover', handlePointerOver, true)
    document.addEventListener('pointerout', handlePointerOut, true)
    document.addEventListener('pointerdown', handlePointerDown, true)
    document.addEventListener('focusin', handleFocusIn, true)
    document.addEventListener('focusout', handleFocusOut, true)
    document.addEventListener('scroll', handleScrollOrResize, true)
    document.addEventListener('keydown', handleKeyDown, true)
    window.addEventListener('resize', handleScrollOrResize)
    window.addEventListener('blur', handleFocusOut)

    return () => {
      clearOpenTimer()
      document.removeEventListener('pointerover', handlePointerOver, true)
      document.removeEventListener('pointerout', handlePointerOut, true)
      document.removeEventListener('pointerdown', handlePointerDown, true)
      document.removeEventListener('focusin', handleFocusIn, true)
      document.removeEventListener('focusout', handleFocusOut, true)
      document.removeEventListener('scroll', handleScrollOrResize, true)
      document.removeEventListener('keydown', handleKeyDown, true)
      window.removeEventListener('resize', handleScrollOrResize)
      window.removeEventListener('blur', handleFocusOut)
    }
  }, [])

  useLayoutEffect(() => {
    if (!tip || !tipRef.current) return
    if (!tip.target.isConnected) {
      activeTargetRef.current = null
      setTip(null)
      return
    }
    const targetRect = tip.target.getBoundingClientRect()
    const tipRect = tipRef.current.getBoundingClientRect()
    const pos = computeTooltipPosition(targetRect, tipRect.width || 120, tipRect.height || 28)
    if (
      !tip.ready ||
      Math.abs(pos.left - tip.left) > 0.5 ||
      Math.abs(pos.top - tip.top) > 0.5 ||
      pos.placement !== tip.placement
    ) {
      setTip(prev => (prev && prev.target === tip.target ? { ...prev, ...pos, ready: true } : prev))
    }
  }, [tip])

  if (!tip || typeof document === 'undefined') return null

  return createPortal(
    <div
      ref={tipRef}
      role="tooltip"
      data-mp-global-tooltip="true"
      data-side={tip.placement}
      style={{
        position: 'fixed',
        left: `${Math.round(tip.left)}px`,
        top: `${Math.round(tip.top)}px`,
        visibility: tip.ready ? 'visible' : 'hidden',
      }}
      className={cn(
        'pointer-events-none select-none z-[var(--z-tooltip,120)] max-w-[320px] break-words rounded-lg bg-[var(--bg-elevated)] border border-[var(--border-hairline)] [box-shadow:var(--menu-shadow)] px-2.5 py-1.5 text-xs leading-relaxed text-[var(--fg-primary)]',
        tip.ready && 'mp-anim-tooltip-in',
      )}
    >
      {tip.text}
    </div>,
    document.body,
  )
}
