import React, { useEffect, useRef, useState } from 'react'
import {
  Check,
  CircleAlert,
  CircleCheck,
  Monitor,
  Moon,
  Palette,
  RotateCcw,
  SlidersHorizontal,
  Sun,
  X,
} from 'lucide-react'
import { Slider, cn } from '@/design-system'
import {
  ACCENT_PRESETS,
  DEFAULT_DARK_ACCENT,
  DEFAULT_SIDEBAR_WIDTH,
  MAX_SIDEBAR_WIDTH,
  MIN_SIDEBAR_WIDTH,
  type ContentWidthMode,
  type NavLayoutMode,
  type ThemeMode,
  type ThemePreference,
  useUIStore,
} from '@/stores/uiStore'
import { shouldSkipLoginTransition } from '@/features/auth/loginTransition'

const HEX_INPUT_PATTERN = /^#?[0-9a-fA-F]{6}$/

const THEME_MODE_OPTIONS: Array<{
  value: ThemePreference
  label: string
  icon: React.ComponentType<{ className?: string }>
}> = [
  { value: 'light', label: '浅色', icon: Sun },
  { value: 'dark', label: '暗色', icon: Moon },
  { value: 'system', label: '跟随系统', icon: Monitor },
]

const NAV_LAYOUT_OPTIONS: Array<{ value: NavLayoutMode; label: string }> = [
  { value: 'vertical', label: '垂直侧栏' },
  { value: 'collapsed', label: '折叠侧栏' },
  { value: 'horizontal', label: '顶部水平' },
]

const CONTENT_WIDTH_OPTIONS: Array<{ value: ContentWidthMode; label: string; badge: string }> = [
  { value: 'standard', label: '标准', badge: '1440px' },
  { value: 'wide', label: '宽屏', badge: '1920px' },
  { value: 'full', label: '铺满', badge: '100%' },
]

const SIDEBAR_WIDTH_PRESETS: Array<{ value: number; label: string }> = [
  { value: 212, label: '紧凑' },
  { value: DEFAULT_SIDEBAR_WIDTH, label: '标准' },
  { value: 300, label: '宽松' },
]

const PREVIEW_PALETTES = {
  light: {
    canvas: '#EEF0F5',
    surface: '#FFFFFF',
    sidebar: '#E3E6ED',
    elevated: '#F6F7FA',
    line: 'rgba(24, 26, 34, 0.12)',
    muted: '#C6CBD5',
    mutedStrong: '#99A1B1',
  },
  dark: {
    canvas: '#121418',
    surface: '#1C1F26',
    sidebar: '#0E1014',
    elevated: '#242730',
    line: 'rgba(255, 255, 255, 0.09)',
    muted: '#343945',
    mutedStrong: '#596171',
  },
} as const

/** 根据色块亮度选择清晰可辨的勾选图标颜色。 */
function getCheckContrastColor(hexColor: string): string {
  const clean = hexColor.replace('#', '')
  if (clean.length !== 6) return '#FFFFFF'
  const r = Number.parseInt(clean.slice(0, 2), 16)
  const g = Number.parseInt(clean.slice(2, 4), 16)
  const b = Number.parseInt(clean.slice(4, 6), 16)
  const luminance = (0.299 * r + 0.587 * g + 0.114 * b) / 255
  return luminance > 0.68 ? '#181A22' : '#FFFFFF'
}

/** 为三联选项提供方向键、Home、End 与焦点联动。 */
function handleRadioKeyDown<T extends string>(
  event: React.KeyboardEvent<HTMLButtonElement>,
  options: ReadonlyArray<{ value: T }>,
  currentValue: T,
  onChange: (value: T) => void,
) {
  const currentIndex = Math.max(0, options.findIndex(option => option.value === currentValue))
  let nextIndex: number
  switch (event.key) {
    case 'ArrowRight':
    case 'ArrowDown':
      nextIndex = (currentIndex + 1) % options.length
      break
    case 'ArrowLeft':
    case 'ArrowUp':
      nextIndex = (currentIndex - 1 + options.length) % options.length
      break
    case 'Home':
      nextIndex = 0
      break
    case 'End':
      nextIndex = options.length - 1
      break
    default:
      return
  }

  event.preventDefault()
  onChange(options[nextIndex].value)
  const group = event.currentTarget.closest('[role="radiogroup"]')
  group?.querySelectorAll<HTMLButtonElement>('[role="radio"]')[nextIndex]?.focus()
}

interface ChoiceTileProps {
  label: string
  detail?: string
  selected: boolean
  icon?: React.ComponentType<{ className?: string }>
  onSelect: () => void
  onKeyDown: (event: React.KeyboardEvent<HTMLButtonElement>) => void
  children: React.ReactNode
}

/** 统一外观选项的线框预览、选中态、键盘语义与焦点样式。 */
function ChoiceTile({
  label,
  detail,
  selected,
  icon: Icon,
  onSelect,
  onKeyDown,
  children,
}: ChoiceTileProps) {
  return (
    <button
      type="button"
      role="radio"
      aria-checked={selected}
      tabIndex={selected ? 0 : -1}
      onClick={onSelect}
      onKeyDown={onKeyDown}
      className={cn(
        'mp-tile flex min-w-0 cursor-pointer flex-col items-stretch gap-2 p-2 text-left',
        'focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)] focus-visible:ring-offset-2 focus-visible:ring-offset-[var(--bg-surface)]',
        selected
          ? 'is-selected font-semibold text-[var(--fg-primary)]'
          : 'text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
      )}
    >
      {children}
      <span className="flex min-w-0 flex-col items-center gap-0.5">
        <span className="inline-flex items-center justify-center gap-1.5 whitespace-nowrap text-[12px] leading-4">
          {Icon && <Icon className="h-3.5 w-3.5 shrink-0" />}
          <span>{label}</span>
        </span>
        {detail && (
          <span className="font-sans mp-text-ui font-medium leading-4 tabular-nums text-[var(--fg-muted)]">
            {detail}
          </span>
        )}
      </span>
    </button>
  )
}

/** 色彩模式卡片中的轻量双色线框图。 */
function ThemeModeDiagram({ mode }: { mode: ThemePreference }) {
  const isDark = mode === 'dark'
  const isSystem = mode === 'system'
  const lineColor = isDark ? 'rgba(255,255,255,0.22)' : 'rgba(24,26,34,0.18)'

  return (
    <span
      aria-hidden="true"
      className="relative block h-[42px] w-full overflow-hidden rounded-[6px] border border-black/5"
      style={{ backgroundColor: isDark ? '#1D1F27' : '#FAFAFC' }}
    >
      {isSystem && (
        <>
          <span className="absolute inset-y-0 left-0 w-1/2 bg-[#FAFAFC]" />
          <span className="absolute inset-y-0 right-0 w-1/2 bg-[#1D1F27]" />
        </>
      )}
      <span
        className="absolute inset-y-0 left-0 flex w-[28%] flex-col gap-[4px] p-[6px]"
        style={{ backgroundColor: isDark ? '#15161C' : isSystem ? 'rgba(128,134,150,0.18)' : '#EEF0F5' }}
      >
        <i className="block h-[3px] rounded-full" style={{ backgroundColor: lineColor }} />
        <i className="block h-[3px] w-3/4 rounded-full" style={{ backgroundColor: lineColor }} />
      </span>
      <span className="absolute inset-y-0 right-0 flex w-[72%] flex-col">
        <span className="h-[9px] border-b" style={{ borderColor: 'rgba(128,134,150,0.18)' }} />
        <span className="grid flex-1 grid-cols-2 gap-[4px] p-[6px]">
          <i
            className="block rounded-[3px]"
            style={{ backgroundColor: isSystem ? 'rgba(128,134,150,0.26)' : isDark ? '#2A2D38' : '#FFFFFF' }}
          />
          <i
            className="block rounded-[3px]"
            style={{ backgroundColor: isSystem ? 'rgba(128,134,150,0.26)' : isDark ? '#2A2D38' : '#FFFFFF' }}
          />
        </span>
      </span>
    </span>
  )
}

/** 实时反映主题、强调色、导航结构与内容宽度的迷你工作台。 */
function WorkbenchPreview({
  theme,
  accentColor,
  navLayout,
  sidebarWidth,
  contentWidth,
}: {
  theme: ThemeMode
  accentColor: string
  navLayout: NavLayoutMode
  sidebarWidth: number
  contentWidth: ContentWidthMode
}) {
  const palette = PREVIEW_PALETTES[theme]
  const themeLabel = theme === 'dark' ? '暗色模式' : '浅色模式'
  const navLabel = NAV_LAYOUT_OPTIONS.find(option => option.value === navLayout)?.label ?? '垂直侧栏'
  const widthOption = CONTENT_WIDTH_OPTIONS.find(option => option.value === contentWidth) ?? CONTENT_WIDTH_OPTIONS[0]
  const previewWidth = contentWidth === 'standard' ? '72%' : contentWidth === 'wide' ? '88%' : '100%'
  const previewSidebarPx = Math.round(42 + ((sidebarWidth - MIN_SIDEBAR_WIDTH) / (MAX_SIDEBAR_WIDTH - MIN_SIDEBAR_WIDTH)) * 22)
  const accentSoft = `color-mix(in srgb, ${accentColor} 18%, transparent)`

  return (
    <div className="rounded-[12px] border border-[var(--border-subtle)] bg-[var(--surface-recessed)] p-3">
      <div className="mb-2.5 flex items-center justify-between gap-3">
        <h3 className="text-[13px] font-semibold text-[var(--fg-primary)]">实时预览</h3>
        <span className="mp-text-ui tabular-nums text-[var(--fg-muted)]">
          {themeLabel} · {widthOption.badge}
        </span>
      </div>
      <div
        role="img"
        aria-label={`实时预览：${themeLabel}，${navLabel}，内容宽度${widthOption.label} ${widthOption.badge}`}
        className="h-[146px] overflow-hidden rounded-[8px] border transition-colors duration-200"
        style={{ backgroundColor: palette.canvas, borderColor: palette.line }}
      >
        <div
          className="flex h-[24px] items-center gap-2 border-b px-2.5"
          style={{ backgroundColor: palette.surface, borderColor: palette.line }}
        >
          <span className="h-2.5 w-2.5 shrink-0 rounded-[3px]" style={{ backgroundColor: accentColor }} />
          {navLayout === 'horizontal' && (
            <span className="flex items-center gap-1.5">
              <i className="block h-[3px] w-5 rounded-full" style={{ backgroundColor: accentColor }} />
              <i className="block h-[3px] w-4 rounded-full" style={{ backgroundColor: palette.mutedStrong }} />
              <i className="block h-[3px] w-4 rounded-full" style={{ backgroundColor: palette.muted }} />
            </span>
          )}
          <span className="ml-auto flex items-center gap-1.5">
            <i className="block h-[5px] w-8 rounded-[2px]" style={{ backgroundColor: palette.elevated }} />
            <i className="block h-[5px] w-5 rounded-[2px]" style={{ backgroundColor: accentSoft }} />
          </span>
        </div>

        <div className="flex h-[calc(100%-24px)]">
          {navLayout !== 'horizontal' && (
            <div
              className="flex shrink-0 flex-col gap-2 border-r px-1.5 py-2.5 transition-[width] duration-200"
              style={{
                width: navLayout === 'collapsed' ? 22 : previewSidebarPx,
                backgroundColor: palette.sidebar,
                borderColor: palette.line,
              }}
            >
              {[0, 1, 2, 3].map(item => (
                <span
                  key={item}
                  className="flex h-[12px] items-center justify-center rounded-[3px]"
                  style={{ backgroundColor: item === 0 ? accentSoft : 'transparent' }}
                >
                  <i
                    className="block h-[3px] rounded-full"
                    style={{
                      width: navLayout === 'collapsed' ? 5 : item === 0 ? 30 : 24,
                      backgroundColor: item === 0 ? accentColor : palette.mutedStrong,
                    }}
                  />
                </span>
              ))}
            </div>
          )}

          <div className="min-w-0 flex-1 overflow-hidden p-3">
            <div
              className="mx-auto flex h-full min-w-0 flex-col transition-[width] duration-200"
              style={{ width: previewWidth }}
            >
              <div className="mb-2 flex items-center justify-between gap-2">
                <span className="flex min-w-0 flex-1 flex-col gap-1">
                  <i className="block h-[5px] w-3/5 rounded-[2px]" style={{ backgroundColor: palette.mutedStrong }} />
                  <i className="block h-[3px] w-2/5 rounded-full" style={{ backgroundColor: palette.muted }} />
                </span>
                <i className="block h-[9px] w-7 shrink-0 rounded-[3px]" style={{ backgroundColor: accentColor }} />
              </div>
              <div className="grid grid-cols-3 gap-1.5">
                {[0, 1, 2].map(item => (
                  <span
                    key={item}
                    className="flex h-[35px] flex-col justify-between rounded-[4px] border p-1.5"
                    style={{ backgroundColor: palette.surface, borderColor: palette.line }}
                  >
                    <i
                      className="block h-[5px] w-[5px] rounded-[2px]"
                      style={{ backgroundColor: item === 0 ? accentColor : palette.mutedStrong }}
                    />
                    <i className="block h-[3px] w-4/5 rounded-full" style={{ backgroundColor: palette.muted }} />
                  </span>
                ))}
              </div>
              <div
                className="mt-1.5 flex min-h-0 flex-1 flex-col gap-1.5 rounded-[4px] border p-1.5"
                style={{ backgroundColor: palette.surface, borderColor: palette.line }}
              >
                {[0, 1, 2].map(item => (
                  <span key={item} className="flex items-center gap-1.5">
                    <i
                      className="block h-[6px] w-[6px] shrink-0 rounded-[2px]"
                      style={{ backgroundColor: item === 0 ? accentSoft : palette.elevated }}
                    />
                    <i
                      className="block h-[3px] rounded-full"
                      style={{ width: item === 1 ? '58%' : '72%', backgroundColor: palette.muted }}
                    />
                  </span>
                ))}
              </div>
            </div>
          </div>
        </div>
      </div>
    </div>
  )
}

/** 外观与布局抽屉：集中管理主题、强调色、桌面导航及内容宽度。 */
export function ThemeCustomizer() {
  const open = useUIStore(s => s.customizerOpen)
  const setOpen = useUIStore(s => s.setCustomizerOpen)
  const theme = useUIStore(s => s.theme)
  const themePreference = useUIStore(s => s.themePreference)
  const setThemePreference = useUIStore(s => s.setThemePreference)
  const accentColor = useUIStore(s => s.accentColor)
  const setAccentColor = useUIStore(s => s.setAccentColor)
  const navLayout = useUIStore(s => s.navLayout)
  const setNavLayout = useUIStore(s => s.setNavLayout)
  const sidebarWidth = useUIStore(s => s.sidebarWidth)
  const setSidebarWidth = useUIStore(s => s.setSidebarWidth)
  const contentWidth = useUIStore(s => s.contentWidth)
  const setContentWidth = useUIStore(s => s.setContentWidth)
  const resetAppearance = useUIStore(s => s.resetAppearance)

  const panelRef = useRef<HTMLElement | null>(null)
  const [hexDraft, setHexDraft] = useState(accentColor.toUpperCase())
  const [rendered, setRendered] = useState(open)
  const [closing, setClosing] = useState(false)

  useEffect(() => {
    if (open) {
      setRendered(true)
      setClosing(false)
      return
    }
    if (!rendered) return
    // 测试环境或开启减少动态效果时即时卸载，真实浏览器播放 200ms 柔滑退场动画后再卸载
    if (shouldSkipLoginTransition()) {
      setRendered(false)
      setClosing(false)
      return
    }
    setClosing(true)
    const timer = window.setTimeout(() => {
      setRendered(false)
      setClosing(false)
    }, 200)
    return () => window.clearTimeout(timer)
  }, [open, rendered])

  useEffect(() => {
    if (!open) return

    ;(document.activeElement as HTMLElement | null)?.blur()
    panelRef.current?.focus({ preventScroll: true })
    document.documentElement.setAttribute('data-theme-customizer-open', 'true')

    const onKeyDown = (event: KeyboardEvent) => {
      if (event.key !== 'Escape') return
      event.stopPropagation()
      setOpen(false)
    }

    window.addEventListener('keydown', onKeyDown)
    return () => {
      document.documentElement.removeAttribute('data-theme-customizer-open')
      window.removeEventListener('keydown', onKeyDown)
    }
  }, [open, setOpen])

  useEffect(() => {
    setHexDraft(accentColor.toUpperCase())
  }, [accentColor])

  if (!open && !rendered) return null

  const normalizedAccent = accentColor.toUpperCase()
  const activeAccent = ACCENT_PRESETS.find(preset => preset.hex.toUpperCase() === normalizedAccent)
  const isHexDraftValid = HEX_INPUT_PATTERN.test(hexDraft)
  const isCustomized =
    themePreference !== 'dark' ||
    normalizedAccent !== DEFAULT_DARK_ACCENT.toUpperCase() ||
    navLayout !== 'vertical' ||
    sidebarWidth !== DEFAULT_SIDEBAR_WIDTH ||
    contentWidth !== 'standard'

  return (
    <div className={cn('fixed inset-0 z-[var(--z-drawer)]', closing && 'pointer-events-none')}>
      <button
        type="button"
        tabIndex={-1}
        aria-label="关闭外观与布局遮罩"
        onClick={() => setOpen(false)}
        className={cn(
          'absolute inset-0 h-full w-full cursor-default bg-[var(--overlay-scrim)]',
          closing ? 'mp-anim-fade-out' : 'mp-anim-fade-in',
        )}
      />
      <aside
        ref={panelRef}
        role="dialog"
        aria-modal="true"
        aria-label="外观与布局"
        tabIndex={-1}
        className={cn(
          'absolute inset-y-0 right-0 flex h-dvh w-screen flex-col border-l border-[var(--border-hairline)] bg-[var(--bg-surface)] pt-[calc(var(--safe-top)+var(--pwa-top-buffer,0px))] pr-[var(--safe-right)] pb-[var(--safe-bottom)] text-[var(--fg-primary)] outline-none [box-shadow:var(--overlay-shadow)] sm:w-[360px]',
          closing ? 'mp-anim-drawer-right-out' : 'mp-anim-drawer-right',
        )}
      >
        <header className="flex h-[60px] shrink-0 items-center justify-between gap-3 border-b border-[var(--border-subtle)] px-5">
          <div className="flex min-w-0 items-center gap-2">
            <SlidersHorizontal className="h-[18px] w-[18px] shrink-0 text-[var(--fg-secondary)]" />
            <h2 className="truncate text-[16px] font-semibold tracking-[-0.01em] text-[var(--fg-primary)]">
              外观与布局
            </h2>
          </div>
          <button
            type="button"
            onClick={() => setOpen(false)}
            aria-label="关闭外观抽屉"
            className="mp-touch-target flex h-8 w-8 shrink-0 cursor-pointer items-center justify-center rounded-[8px] text-[var(--fg-secondary)] transition-colors hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)]"
          >
            <X className="h-[17px] w-[17px]" />
          </button>
        </header>

        <div className="min-h-0 flex-1 space-y-6 overflow-y-auto overscroll-contain px-5 py-5 [scrollbar-color:var(--scrollbar-thumb)_transparent]">
          <section aria-label="实时外观预览">
            <WorkbenchPreview
              theme={theme}
              accentColor={normalizedAccent}
              navLayout={navLayout}
              sidebarWidth={sidebarWidth}
              contentWidth={contentWidth}
            />
          </section>

          <section className="space-y-3">
            <h3 className="text-[13px] font-semibold text-[var(--fg-primary)]">色彩模式</h3>
            <div role="radiogroup" aria-label="色彩模式" className="grid grid-cols-3 gap-2">
              {THEME_MODE_OPTIONS.map(option => (
                <ChoiceTile
                  key={option.value}
                  label={option.label}
                  icon={option.icon}
                  selected={themePreference === option.value}
                  onSelect={() => setThemePreference(option.value)}
                  onKeyDown={event => handleRadioKeyDown(event, THEME_MODE_OPTIONS, themePreference, setThemePreference)}
                >
                  <ThemeModeDiagram mode={option.value} />
                </ChoiceTile>
              ))}
            </div>
          </section>

          <section className="space-y-3">
            <div className="flex min-h-[30px] items-center justify-between gap-3">
              <h3 className="shrink-0 text-[13px] font-semibold text-[var(--fg-primary)]">强调色</h3>
              <div className="flex min-w-0 items-center justify-end gap-2 text-right">
                <span className="truncate text-xs text-[var(--fg-secondary)]">
                  {activeAccent?.name ?? '自定义'}
                </span>
                <span className="shrink-0 font-mono mp-text-ui font-medium tabular-nums text-[var(--fg-muted)]">
                  {normalizedAccent}
                </span>
              </div>
            </div>

            <div role="group" aria-label="强调色预设" className="grid grid-cols-6 gap-x-2 gap-y-3">
              {ACCENT_PRESETS.map(preset => {
                const active = preset.hex.toUpperCase() === normalizedAccent
                return (
                  <button
                    key={preset.hex}
                    type="button"
                    title={preset.name}
                    aria-label={`选择强调色 ${preset.name}`}
                    aria-pressed={active}
                    onClick={() => setAccentColor(preset.hex)}
                    style={{ backgroundColor: preset.hex }}
                    className={cn(
                      'flex h-9 w-full cursor-pointer items-center justify-center rounded-[8px] border border-black/15',
                      'transition-[transform,box-shadow] duration-150 hover:-translate-y-0.5 hover:[box-shadow:0_3px_8px_-3px_rgba(0,0,0,0.45)]',
                      'focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--fg-primary)] focus-visible:ring-offset-2 focus-visible:ring-offset-[var(--bg-surface)]',
                      active && 'outline-2 outline-offset-2 outline-[var(--fg-primary)]',
                    )}
                  >
                    {active && (
                      <Check
                        className="h-4 w-4 stroke-[2.8]"
                        style={{ color: getCheckContrastColor(preset.hex) }}
                      />
                    )}
                  </button>
                )
              })}
            </div>

            <div className="rounded-[10px] border border-[var(--border-subtle)] bg-[var(--field-bg)] p-3">
              <div className="flex items-center gap-2">
                <label
                  className="relative flex h-10 w-10 shrink-0 cursor-pointer items-center justify-center rounded-[8px] border border-black/15 transition-transform hover:-translate-y-0.5 focus-within:ring-2 focus-within:ring-[var(--accent-primary)] focus-within:ring-offset-2 focus-within:ring-offset-[var(--field-bg)]"
                  style={{ backgroundColor: normalizedAccent }}
                  title="打开颜色选择器"
                >
                  <Palette
                    className="pointer-events-none h-4 w-4"
                    style={{ color: getCheckContrastColor(normalizedAccent) }}
                  />
                  <input
                    type="color"
                    value={normalizedAccent}
                    aria-label="打开自定义颜色选择器"
                    onChange={event => setAccentColor(event.target.value)}
                    className="absolute inset-0 h-full w-full cursor-pointer opacity-0"
                  />
                </label>
                <div className="relative min-w-0 flex-1">
                  <label htmlFor="custom-accent-hex" className="sr-only">
                    自定义强调色 HEX
                  </label>
                  <input
                    id="custom-accent-hex"
                    type="text"
                    value={hexDraft}
                    placeholder="#6C5AE0"
                    autoComplete="off"
                    autoCapitalize="characters"
                    spellCheck={false}
                    aria-invalid={!isHexDraftValid}
                    aria-describedby="custom-accent-feedback"
                    onChange={event => {
                      const nextDraft = event.target.value.trim().toUpperCase()
                      setHexDraft(nextDraft)
                      if (HEX_INPUT_PATTERN.test(nextDraft)) {
                        setAccentColor(nextDraft.startsWith('#') ? nextDraft : `#${nextDraft}`)
                      }
                    }}
                    className={cn(
                      'h-10 w-full rounded-[8px] border bg-[var(--bg-surface)] px-3 pr-9 font-mono text-[12px] font-medium tabular-nums text-[var(--fg-primary)] caret-[var(--accent-primary)] outline-none transition-colors placeholder:text-[var(--fg-muted)]',
                      isHexDraftValid
                        ? 'border-[var(--border-hairline)] hover:border-[var(--border-strong)] focus:border-[var(--accent-primary)]'
                        : 'border-[var(--status-err)] focus:border-[var(--status-err)]',
                    )}
                  />
                  <span className="pointer-events-none absolute inset-y-0 right-3 flex items-center">
                    {isHexDraftValid ? (
                      <Check className="h-3.5 w-3.5 text-[var(--status-ok)]" aria-hidden="true" />
                    ) : (
                      <CircleAlert className="h-3.5 w-3.5 text-[var(--status-err)]" aria-hidden="true" />
                    )}
                  </span>
                </div>
              </div>
              <p
                id="custom-accent-feedback"
                className={cn(
                  'min-h-[16px] pt-1.5 mp-text-ui leading-[14px]',
                  isHexDraftValid ? 'text-[var(--fg-muted)]' : 'text-[var(--status-err)]',
                )}
              >
                {isHexDraftValid ? '支持粘贴 HEX，修改后即时生效' : '格式无效，请输入 # 加 6 位十六进制字符'}
              </p>
            </div>
          </section>

          <section className="hidden space-y-3 lg:block">
            <h3 className="text-[13px] font-semibold text-[var(--fg-primary)]">桌面导航布局</h3>
            <div role="radiogroup" aria-label="桌面导航布局" className="grid grid-cols-3 gap-2">
              {NAV_LAYOUT_OPTIONS.map(option => (
                <ChoiceTile
                  key={option.value}
                  label={option.label}
                  selected={navLayout === option.value}
                  onSelect={() => setNavLayout(option.value)}
                  onKeyDown={event => handleRadioKeyDown(event, NAV_LAYOUT_OPTIONS, navLayout, setNavLayout)}
                >
                  <span
                    aria-hidden="true"
                    className={cn(
                      'flex h-[42px] w-full overflow-hidden rounded-[6px] bg-[var(--bg-canvas)]',
                      option.value === 'horizontal' ? 'flex-col' : 'flex-row',
                    )}
                  >
                    {option.value === 'horizontal' ? (
                      <span className="flex h-[12px] items-center gap-1 bg-[var(--bg-sidebar)] px-1.5">
                        <i className="block h-[3px] w-3 rounded-full bg-[var(--accent-primary)]" />
                        <i className="block h-[3px] w-2.5 rounded-full bg-[var(--fg-muted)]/35" />
                        <i className="block h-[3px] w-2.5 rounded-full bg-[var(--fg-muted)]/25" />
                      </span>
                    ) : (
                      <span
                        className={cn(
                          'flex h-full shrink-0 flex-col gap-[4px] bg-[var(--bg-sidebar)] p-1.5',
                          option.value === 'collapsed' ? 'w-[15px]' : 'w-[28%]',
                        )}
                      >
                        <i className="block h-[3px] rounded-full bg-[var(--accent-primary)]" />
                        <i className="block h-[3px] rounded-full bg-[var(--fg-muted)]/35" />
                        <i className="block h-[3px] rounded-full bg-[var(--fg-muted)]/25" />
                      </span>
                    )}
                    <span className="grid min-w-0 flex-1 grid-cols-2 gap-1 p-1.5">
                      <i className="block rounded-[3px] bg-[var(--bg-surface)]" />
                      <i className="block rounded-[3px] bg-[var(--bg-surface)]" />
                    </span>
                  </span>
                </ChoiceTile>
              ))}
            </div>
          </section>

          {navLayout === 'vertical' && (
            <section className="hidden space-y-3 lg:block">
              <div className="flex items-center justify-between gap-2">
                <h3 className="text-[13px] font-semibold text-[var(--fg-primary)]">侧边栏宽度</h3>
                <span className="font-mono text-[12px] font-medium tabular-nums text-[var(--fg-secondary)]">
                  {sidebarWidth}px
                </span>
              </div>
              <div className="mp-well space-y-3 p-3">
                <Slider
                  aria-label="调节侧边栏宽度"
                  value={sidebarWidth}
                  min={MIN_SIDEBAR_WIDTH}
                  max={MAX_SIDEBAR_WIDTH}
                  step={4}
                  formatTooltip={v => `${v}px`}
                  onValueChange={setSidebarWidth}
                />
                <div className="grid grid-cols-3 gap-1.5">
                  {SIDEBAR_WIDTH_PRESETS.map(preset => {
                    const active = sidebarWidth === preset.value
                    return (
                      <button
                        key={preset.value}
                        type="button"
                        onClick={() => setSidebarWidth(preset.value)}
                        className={cn(
                          'h-7 rounded-[7px] text-[12px] tabular-nums transition-colors cursor-pointer border',
                          active
                            ? 'bg-[var(--accent-soft)] border-[var(--tile-selected-border)] text-[var(--accent-text)] font-semibold'
                            : 'bg-[var(--bg-surface)] border-transparent text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)]',
                        )}
                      >
                        {preset.label} {preset.value}
                      </button>
                    )
                  })}
                </div>
                <p className="text-xs leading-[1.45] text-[var(--fg-muted)]">
                  提示：也可直接拖拽桌面左侧边栏右边缘微调，双击边界恢复默认
                </p>
              </div>
            </section>
          )}

          <section className="hidden space-y-3 lg:block">
            <h3 className="text-[13px] font-semibold text-[var(--fg-primary)]">页面内容宽度</h3>
            <div role="radiogroup" aria-label="页面内容宽度" className="grid grid-cols-3 gap-2">
              {CONTENT_WIDTH_OPTIONS.map(option => {
                const stageWidthClass =
                  option.value === 'standard' ? 'w-[62%]' : option.value === 'wide' ? 'w-[82%]' : 'w-full'
                return (
                  <ChoiceTile
                    key={option.value}
                    label={option.label}
                    detail={option.badge}
                    selected={contentWidth === option.value}
                    onSelect={() => setContentWidth(option.value)}
                    onKeyDown={event => handleRadioKeyDown(event, CONTENT_WIDTH_OPTIONS, contentWidth, setContentWidth)}
                  >
                    <span
                      aria-hidden="true"
                      className="flex h-[42px] w-full flex-col overflow-hidden rounded-[6px] bg-[var(--bg-canvas)]"
                    >
                      <span className="flex h-[10px] items-center justify-center border-b border-[var(--border-subtle)] px-1">
                        <i className={cn('block h-[3px] rounded-full bg-[var(--fg-muted)]/35', stageWidthClass)} />
                      </span>
                      <span className="flex flex-1 items-stretch justify-center p-1.5">
                        <span className={cn('grid grid-cols-2 gap-1', stageWidthClass)}>
                          <i className="block rounded-[3px] bg-[var(--accent-soft)]" />
                          <i className="block rounded-[3px] bg-[var(--bg-surface)]" />
                        </span>
                      </span>
                    </span>
                  </ChoiceTile>
                )
              })}
            </div>
          </section>
        </div>

        <footer className="flex min-h-[52px] shrink-0 items-center justify-between gap-3 border-t border-[var(--border-subtle)] px-5 py-2.5">
          <span className="inline-flex items-center gap-1.5 mp-text-ui text-[var(--fg-muted)]">
            <CircleCheck className="h-3.5 w-3.5 shrink-0 text-[var(--status-ok)]" aria-hidden="true" />
            自动保存至当前浏览器
          </span>
          {isCustomized && (
            <button
              type="button"
              onClick={resetAppearance}
              className="inline-flex h-8 shrink-0 cursor-pointer items-center gap-1.5 rounded-[8px] px-2.5 text-[12px] font-medium text-[var(--fg-secondary)] transition-colors hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)]"
            >
              <RotateCcw className="h-3.5 w-3.5" />
              恢复默认
            </button>
          )}
        </footer>
      </aside>
    </div>
  )
}
