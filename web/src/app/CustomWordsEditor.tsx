import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { useMutation } from '@tanstack/react-query'
import {
  AlertCircle,
  AlertTriangle,
  ArrowRight,
  CheckCircle2,
  ChevronDown,
  ChevronUp,
  Code2,
  Columns2,
  Eye,
  FlaskConical,
  ListTree,
  Play,
  Plus,
  Search,
  Sparkles,
  X,
} from 'lucide-react'
import {
  Badge,
  Button,
  Input,
  Popover,
  PopoverContent,
  PopoverTrigger,
  cn,
  toast,
} from '@/design-system'
import { api } from '@/lib/api/client'
import { assertApiSuccess } from '@/lib/api/assertSuccess'
import {
  IDENTIFIER_INSERT_SNIPPETS,
  analyzeWordsDocument,
  serializeWordsDraftForSave,
  type CustomWordsSectionKey,
  type ParsedWordLine,
  type WordInsertSnippet,
  type WordToken,
  type WordTokenType,
} from './customWordsSyntax'
import './CustomWordsEditor.css'

const LINE_HEIGHT = 22
const OVERSCAN_LINES = 24
const PREVIEW_INITIAL_LIMIT = 150

type EditorViewMode = 'code' | 'split' | 'preview'
type PreviewKindFilter = 'all' | 'replace' | 'offset' | 'replace_offset' | 'block' | 'error'

interface SandboxRecognizeResult {
  meta_info?: {
    title?: string
    cn_name?: string
    en_name?: string
    year?: string
    season_episode?: string
    org_string?: string
    applied_words?: string[]
  }
  media_info?: {
    title?: string
    year?: string
    tmdb_id?: number
    type?: string
  }
}

export interface CustomWordsEditorProps {
  sectionKey: CustomWordsSectionKey
  value: string
  placeholder?: string
  onChange: (next: string) => void
  onSave?: () => void
}

const TOKEN_CLASS_MAP: Record<WordTokenType, string> = {
  text: 'wt-text',
  comment: 'wt-comment',
  section: 'wt-section',
  directive: 'wt-directive',
  operator: 'wt-operator',
  regex: 'wt-regex',
  escape: 'wt-escape',
  replacement: 'wt-replacement',
  'anchor-brace': 'wt-anchor-brace',
  'anchor-key': 'wt-anchor-key',
  'anchor-val': 'wt-anchor-val',
  offset: 'wt-offset',
  'trailing-space': 'wt-trailing-space',
}

function getLineOffsets(text: string, lineNumber: number): { start: number; end: number } {
  const lines = text.split('\n')
  const safeLine = Math.max(1, Math.min(lineNumber, lines.length))
  let start = 0
  for (let i = 0; i < safeLine - 1; i += 1) {
    start += lines[i].length + 1
  }
  return { start, end: start + (lines[safeLine - 1]?.length ?? 0) }
}

/**
 * 渲染单行语法高亮 token，并叠加可选的搜索词高亮（严格 1:1 保留字符宽度）。
 */
function renderHighlightedTokens(tokens: WordToken[], queryLower: string): React.ReactNode {
  if (tokens.length === 0) return '\u00A0'
  return tokens.map((tok, idx) => {
    const cls = TOKEN_CLASS_MAP[tok.type]
    if (!queryLower) {
      return (
        <span key={idx} className={cls}>
          {tok.text}
        </span>
      )
    }
    const lowerText = tok.text.toLowerCase()
    if (!lowerText.includes(queryLower)) {
      return (
        <span key={idx} className={cls}>
          {tok.text}
        </span>
      )
    }
    const nodes: React.ReactNode[] = []
    let cursor = 0
    let hit = lowerText.indexOf(queryLower, cursor)
    let segIdx = 0
    while (hit >= 0) {
      if (hit > cursor) {
        nodes.push(tok.text.slice(cursor, hit))
      }
      nodes.push(
        <mark key={segIdx++} className="wt-search-hit text-inherit">
          {tok.text.slice(hit, hit + queryLower.length)}
        </mark>,
      )
      cursor = hit + queryLower.length
      hit = lowerText.indexOf(queryLower, cursor)
    }
    if (cursor < tok.text.length) {
      nodes.push(tok.text.slice(cursor))
    }
    return (
      <span key={idx} className={cls}>
        {nodes}
      </span>
    )
  })
}

function getRuleKindBadge(kind: ParsedWordLine['kind']): { label: string; tone: 'accent' | 'ok' | 'warn' | 'neutral' | 'info' } {
  switch (kind) {
    case 'replace':
      return { label: '替换', tone: 'ok' }
    case 'offset':
      return { label: '偏移', tone: 'warn' }
    case 'replace_offset':
      return { label: '复合', tone: 'accent' }
    case 'directive':
      return { label: '指令', tone: 'info' }
    case 'block':
      return { label: '屏蔽', tone: 'neutral' }
    default:
      return { label: '规则', tone: 'neutral' }
  }
}

export function CustomWordsEditor({
  sectionKey,
  value,
  placeholder,
  onChange,
  onSave,
}: CustomWordsEditorProps) {
  const isIdentifierSection = sectionKey === 'CustomIdentifiers'

  const textareaRef = useRef<HTMLTextAreaElement | null>(null)
  const searchInputRef = useRef<HTMLInputElement | null>(null)
  const stageRef = useRef<HTMLDivElement | null>(null)

  const [viewMode, setViewMode] = useState<EditorViewMode>('code')
  const [searchQuery, setSearchQuery] = useState('')
  const [matchCursor, setMatchCursor] = useState(0)
  const [previewFilter, setPreviewFilter] = useState<PreviewKindFilter>('all')
  const [previewExpanded, setPreviewExpanded] = useState(false)
  const [outlineOpen, setOutlineOpen] = useState(false)
  const [insertOpen, setInsertOpen] = useState(false)
  const [sandboxOpen, setSandboxOpen] = useState(false)
  const [sandboxTitle, setSandboxTitle] = useState('')
  const [sandboxResult, setSandboxResult] = useState<SandboxRecognizeResult | null>(null)

  const [scrollTop, setScrollTop] = useState(0)
  const [scrollLeft, setScrollLeft] = useState(0)
  const [viewportHeight, setViewportHeight] = useState(460)
  const [cursorInfo, setCursorInfo] = useState<{ line: number; col: number }>({ line: 1, col: 1 })
  const [diagCursor, setDiagCursor] = useState(0)

  // 监听编辑器可视高度以精确驱动行虚拟化
  useEffect(() => {
    const el = stageRef.current
    if (!el || typeof ResizeObserver === 'undefined') return
    const update = () => {
      if (el.clientHeight > 0) setViewportHeight(el.clientHeight)
    }
    update()
    const obs = new ResizeObserver(update)
    obs.observe(el)
    return () => obs.disconnect()
  }, [viewMode])

  // 切换分区时重置局部搜索/滚动态，保持清爽
  useEffect(() => {
    setMatchCursor(0)
    setPreviewFilter('all')
    setPreviewExpanded(false)
    setDiagCursor(0)
    setScrollTop(0)
    setScrollLeft(0)
    setCursorInfo({ line: 1, col: 1 })
    if (textareaRef.current) {
      textareaRef.current.scrollTop = 0
      textareaRef.current.scrollLeft = 0
    }
  }, [sectionKey])

  const analysis = useMemo(() => analyzeWordsDocument(value, sectionKey), [value, sectionKey])

  const queryLower = searchQuery.trim().toLowerCase()
  const matchedLineNumbers = useMemo(() => {
    if (!queryLower) return [] as number[]
    const out: number[] = []
    for (const item of analysis.lines) {
      if (item.raw.toLowerCase().includes(queryLower)) {
        out.push(item.line)
      }
    }
    return out
  }, [analysis.lines, queryLower])

  const matchedLineSet = useMemo(() => new Set(matchedLineNumbers), [matchedLineNumbers])
  const safeMatchCursor = matchedLineNumbers.length > 0 ? matchCursor % matchedLineNumbers.length : 0
  const currentMatchedLine = matchedLineNumbers[safeMatchCursor] ?? null

  const diagnosticByLine = useMemo(() => {
    const map = new Map<number, { severity: 'error' | 'warning'; message: string }>()
    for (const d of analysis.diagnostics) {
      map.set(d.line, { severity: d.severity, message: d.message })
    }
    return map
  }, [analysis.diagnostics])

  const errorCount = useMemo(
    () => analysis.diagnostics.filter(d => d.severity === 'error').length,
    [analysis.diagnostics],
  )
  const warningCount = analysis.diagnostics.length - errorCount

  const syncCursorFromTextarea = useCallback((el: HTMLTextAreaElement | null) => {
    if (!el) return
    const pos = el.selectionStart ?? 0
    const before = el.value.slice(0, pos)
    const lastNl = before.lastIndexOf('\n')
    const line = before.split('\n').length
    const col = pos - lastNl
    setCursorInfo(prev => (prev.line === line && prev.col === col ? prev : { line, col }))
  }, [])

  const jumpToLine = useCallback(
    (lineNumber: number, options?: { selectLine?: boolean; focusEditor?: boolean }) => {
      const targetLine = Math.max(1, Math.min(lineNumber, analysis.lines.length))
      if (viewMode === 'preview') {
        setViewMode('code')
      }
      const focusAfter = () => {
        const el = textareaRef.current
        if (!el) return
        const { start, end } = getLineOffsets(value, targetLine)
        const targetScrollTop = Math.max(0, (targetLine - 1) * LINE_HEIGHT - Math.floor(viewportHeight * 0.32))
        el.scrollTop = targetScrollTop
        setScrollTop(targetScrollTop)
        if (options?.focusEditor !== false) {
          el.focus()
        }
        el.setSelectionRange(start, options?.selectLine ? end : start)
        setCursorInfo({ line: targetLine, col: 1 })
      }
      requestAnimationFrame(focusAfter)
    },
    [analysis.lines.length, value, viewMode, viewportHeight],
  )

  const stepSearchMatch = (delta: number) => {
    if (matchedLineNumbers.length === 0) return
    const nextIdx = (safeMatchCursor + delta + matchedLineNumbers.length) % matchedLineNumbers.length
    setMatchCursor(nextIdx)
    jumpToLine(matchedLineNumbers[nextIdx], { selectLine: true, focusEditor: false })
  }

  const jumpNextDiagnostic = () => {
    if (analysis.diagnostics.length === 0) return
    const idx = diagCursor % analysis.diagnostics.length
    const target = analysis.diagnostics[idx]
    setDiagCursor((idx + 1) % analysis.diagnostics.length)
    jumpToLine(target.line, { selectLine: true })
  }

  const insertSnippet = (snippet: WordInsertSnippet) => {
    setInsertOpen(false)
    if (viewMode === 'preview') setViewMode('code')
    const el = textareaRef.current
    const start = el ? (el.selectionStart ?? value.length) : value.length
    const end = el ? (el.selectionEnd ?? start) : value.length

    // 若光标所在行已有内容，自动换到下一行插入，不破坏已有规则
    const lineStart = value.lastIndexOf('\n', Math.max(0, start - 1)) + 1
    const lineEndIdx = value.indexOf('\n', end)
    const lineEnd = lineEndIdx === -1 ? value.length : lineEndIdx
    const currentLineEmpty = value.slice(lineStart, lineEnd).trim() === ''

    let nextValue: string
    let insertOffset: number
    if (currentLineEmpty) {
      nextValue = `${value.slice(0, lineStart)}${snippet.template}${value.slice(lineEnd)}`
      insertOffset = lineStart
    } else {
      const prefix = value.slice(0, lineEnd)
      const suffix = value.slice(lineEnd)
      nextValue = `${prefix}\n${snippet.template}${suffix}`
      insertOffset = lineEnd + 1
    }

    onChange(nextValue)
    requestAnimationFrame(() => {
      const targetEl = textareaRef.current
      if (!targetEl) return
      targetEl.focus()
      targetEl.setSelectionRange(insertOffset + snippet.selectStart, insertOffset + snippet.selectEnd)
      syncCursorFromTextarea(targetEl)
    })
  }

  const handleKeyDown = (e: React.KeyboardEvent<HTMLTextAreaElement>) => {
    const el = e.currentTarget
    const mod = e.metaKey || e.ctrlKey

    // Ctrl/Cmd + F：聚焦词表内搜索框
    if (mod && e.key.toLowerCase() === 'f') {
      e.preventDefault()
      searchInputRef.current?.focus()
      searchInputRef.current?.select()
      return
    }

    // Ctrl/Cmd + S：快捷保存
    if (mod && e.key.toLowerCase() === 's') {
      e.preventDefault()
      onSave?.()
      return
    }

    // Ctrl/Cmd + /：批量注释或取消注释当前选区行
    if (mod && e.key === '/') {
      e.preventDefault()
      const start = el.selectionStart ?? 0
      const end = el.selectionEnd ?? start
      const blockStart = value.lastIndexOf('\n', Math.max(0, start - 1)) + 1
      const blockEndIdx = value.indexOf('\n', end)
      const blockEnd = blockEndIdx === -1 ? value.length : blockEndIdx
      const selectedLines = value.slice(blockStart, blockEnd).split('\n')
      const nonEmptyLines = selectedLines.filter(l => l.trim().length > 0)
      const allCommented = nonEmptyLines.length > 0 && nonEmptyLines.every(l => l.trimStart().startsWith('#'))
      const transformed = selectedLines.map(line => {
        if (!line.trim()) return line
        if (allCommented) {
          return line.replace(/^(\s*)#\s?/, '$1')
        }
        return `# ${line}`
      })
      const replacement = transformed.join('\n')
      const next = `${value.slice(0, blockStart)}${replacement}${value.slice(blockEnd)}`
      onChange(next)
      requestAnimationFrame(() => {
        el.focus()
        el.setSelectionRange(blockStart, blockStart + replacement.length)
        syncCursorFromTextarea(el)
      })
      return
    }

    // Ctrl/Cmd + D：快速复制当前行到下一行
    if (mod && e.key.toLowerCase() === 'd') {
      e.preventDefault()
      const start = el.selectionStart ?? 0
      const lineStart = value.lastIndexOf('\n', Math.max(0, start - 1)) + 1
      const lineEndIdx = value.indexOf('\n', start)
      const lineEnd = lineEndIdx === -1 ? value.length : lineEndIdx
      const lineText = value.slice(lineStart, lineEnd)
      const next = `${value.slice(0, lineEnd)}\n${lineText}${value.slice(lineEnd)}`
      const nextPos = lineEnd + 1 + (start - lineStart)
      onChange(next)
      requestAnimationFrame(() => {
        el.focus()
        el.setSelectionRange(nextPos, nextPos)
        syncCursorFromTextarea(el)
      })
      return
    }

    // Alt + ↑ / ↓：上下移动当前行
    if (e.altKey && !mod && (e.key === 'ArrowUp' || e.key === 'ArrowDown')) {
      e.preventDefault()
      const start = el.selectionStart ?? 0
      const lines = value.split('\n')
      const idx = value.slice(0, start).split('\n').length - 1
      const swapIdx = e.key === 'ArrowUp' ? idx - 1 : idx + 1
      if (swapIdx < 0 || swapIdx >= lines.length) return
      const colOffset = start - getLineOffsets(value, idx + 1).start
      const nextLines = [...lines]
      const temp = nextLines[idx]
      nextLines[idx] = nextLines[swapIdx]
      nextLines[swapIdx] = temp
      const nextVal = nextLines.join('\n')
      const targetStart = getLineOffsets(nextVal, swapIdx + 1).start + Math.min(colOffset, nextLines[swapIdx].length)
      onChange(nextVal)
      requestAnimationFrame(() => {
        el.focus()
        el.setSelectionRange(targetStart, targetStart)
        syncCursorFromTextarea(el)
      })
      return
    }

    // Tab：插入 2 空格而非跳出焦点
    if (e.key === 'Tab') {
      e.preventDefault()
      const start = el.selectionStart ?? 0
      const end = el.selectionEnd ?? start
      const next = `${value.slice(0, start)}  ${value.slice(end)}`
      onChange(next)
      requestAnimationFrame(() => {
        el.focus()
        el.setSelectionRange(start + 2, start + 2)
        syncCursorFromTextarea(el)
      })
    }
  }

  // 实时试跑：携带当前未保存草稿词表直连后端 NeoLex v2 试跑
  const sandboxMut = useMutation({
    mutationFn: async () => {
      const cleanedTitle = sandboxTitle.trim()
      if (!cleanedTitle) throw new Error('请输入测试标题或文件名')
      const draftWords = serializeWordsDraftForSave(value)
      const params: Record<string, string> = {
        title: cleanedTitle,
        custom_words: draftWords.join('\n'),
      }
      const data = await api.get<SandboxRecognizeResult>('media/recognize', params)
      assertApiSuccess(data, '试跑识别失败')
      return data
    },
    onSuccess: data => setSandboxResult(data),
    onError: err => toast.error(err instanceof Error ? err.message : '试跑识别失败'),
  })

  // 计算高亮层行虚拟化范围（超千行依旧 60fps）
  const totalLines = analysis.lines.length
  const visibleCount = Math.ceil((viewportHeight || 460) / LINE_HEIGHT)
  const startLineIdx = Math.max(0, Math.floor(scrollTop / LINE_HEIGHT) - OVERSCAN_LINES)
  const endLineIdx = Math.min(totalLines, startLineIdx + visibleCount + OVERSCAN_LINES * 2)
  const topSpacer = startLineIdx * LINE_HEIGHT
  const bottomSpacer = Math.max(0, (totalLines - endLineIdx) * LINE_HEIGHT)
  const visibleParsedLines = analysis.lines.slice(startLineIdx, endLineIdx)

  // 结构化预览列表过滤
  const previewRows = useMemo(() => {
    const out: ParsedWordLine[] = []
    for (const item of analysis.lines) {
      if (item.kind === 'empty') continue
      if (queryLower && !item.raw.toLowerCase().includes(queryLower)) continue
      if (previewFilter === 'error') {
        if (!item.diagnostic) continue
      } else if (previewFilter !== 'all') {
        if (item.kind === 'section' || item.kind === 'comment') continue
        if (previewFilter === 'block') {
          if (item.kind !== 'block' && item.kind !== 'plain') continue
        } else if (item.kind !== previewFilter) {
          continue
        }
      }
      out.push(item)
    }
    return out
  }, [analysis.lines, previewFilter, queryLower])

  const displayedPreviewRows = previewExpanded ? previewRows : previewRows.slice(0, PREVIEW_INITIAL_LIMIT)

  const locateAppliedWord = (word: string) => {
    const target = word.trim()
    if (!target) return
    const exact = analysis.lines.find(l => l.raw.trim() === target)
    if (exact) {
      jumpToLine(exact.line, { selectLine: true })
      return
    }
    const partial = analysis.lines.find(l => l.raw.includes(target))
    if (partial) {
      jumpToLine(partial.line, { selectLine: true })
    } else {
      toast.info('该命中词来自远程同步词表或内置规则')
    }
  }

  const currentLineDiag = diagnosticByLine.get(cursorInfo.line)

  return (
    <div className="words-workbench">
      {/* 1. 顶部实用工具栏：搜索跳转 + 目录 + 快捷模板 + 诊断 + 视图切换 + 试跑 */}
      <div className="words-toolbar">
        <div className="words-toolbar-group">
          <div className="words-search-box">
            <Search className="h-3.5 w-3.5 text-[var(--fg-muted)] shrink-0" aria-hidden="true" />
            <input
              ref={searchInputRef}
              type="text"
              value={searchQuery}
              onChange={e => {
                setSearchQuery(e.target.value)
                setMatchCursor(0)
              }}
              onKeyDown={e => {
                if (e.key === 'Enter') {
                  e.preventDefault()
                  stepSearchMatch(e.shiftKey ? -1 : 1)
                } else if (e.key === 'Escape') {
                  setSearchQuery('')
                  textareaRef.current?.focus()
                }
              }}
              aria-label="在当前词表中搜索"
              placeholder="搜索词表 (⌘F)"
              className="words-search-input"
            />
            {searchQuery && (
              <>
                <span className="mp-text-ui tabular-nums text-[var(--fg-muted)] shrink-0 px-0.5">
                  {matchedLineNumbers.length > 0 ? `${safeMatchCursor + 1}/${matchedLineNumbers.length}` : '0'}
                </span>
                <button
                  type="button"
                  aria-label="上一个匹配"
                  disabled={matchedLineNumbers.length === 0}
                  onClick={() => stepSearchMatch(-1)}
                  className="words-search-nav-btn"
                >
                  <ChevronUp className="h-3.5 w-3.5" />
                </button>
                <button
                  type="button"
                  aria-label="下一个匹配"
                  disabled={matchedLineNumbers.length === 0}
                  onClick={() => stepSearchMatch(1)}
                  className="words-search-nav-btn"
                >
                  <ChevronDown className="h-3.5 w-3.5" />
                </button>
                <button
                  type="button"
                  aria-label="清空搜索"
                  onClick={() => setSearchQuery('')}
                  className="words-search-nav-btn"
                >
                  <X className="h-3 w-3" />
                </button>
              </>
            )}
          </div>

          {analysis.sections.length > 0 && (
            <Popover open={outlineOpen} onOpenChange={setOutlineOpen}>
              <PopoverTrigger asChild>
                <Button size="xs" variant="secondary" type="button" aria-label="章节目录快跳">
                  <ListTree className="h-3.5 w-3.5" />
                  <span>目录</span>
                  <span className="mp-text-ui text-[var(--fg-muted)] tabular-nums">{analysis.sections.length}</span>
                </Button>
              </PopoverTrigger>
              <PopoverContent align="start" className="w-64 p-1.5 max-h-72 overflow-y-auto">
                <div className="px-2 py-1 mp-text-ui font-medium text-[var(--fg-muted)]">点击章节快速定位</div>
                <div className="space-y-0.5">
                  {analysis.sections.map(sec => (
                    <button
                      key={`${sec.line}-${sec.title}`}
                      type="button"
                      onClick={() => {
                        setOutlineOpen(false)
                        jumpToLine(sec.line, { selectLine: false })
                      }}
                      className="w-full flex items-center justify-between gap-2 px-2 py-1.5 rounded-[6px] text-left text-xs text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)] transition-colors cursor-pointer"
                    >
                      <span className="truncate font-medium">{sec.title}</span>
                      <span className="shrink-0 mp-text-ui text-[var(--fg-muted)] tabular-nums">
                        L{sec.line}
                        {sec.count > 0 ? ` · ${sec.count}` : ''}
                      </span>
                    </button>
                  ))}
                </div>
              </PopoverContent>
            </Popover>
          )}

          {isIdentifierSection && (
            <Popover open={insertOpen} onOpenChange={setInsertOpen}>
              <PopoverTrigger asChild>
                <Button size="xs" variant="secondary" type="button" aria-label="插入识别词模板">
                  <Plus className="h-3.5 w-3.5" />
                  <span>插入模板</span>
                </Button>
              </PopoverTrigger>
              <PopoverContent align="start" className="w-76 p-1.5">
                <div className="px-2 py-1 mp-text-ui font-medium text-[var(--fg-muted)]">在当前行快速插入标准语法</div>
                <div className="space-y-0.5">
                  {IDENTIFIER_INSERT_SNIPPETS.map(sn => (
                    <button
                      key={sn.id}
                      type="button"
                      onClick={() => insertSnippet(sn)}
                      className="w-full px-2 py-1.5 rounded-[6px] text-left hover:bg-[var(--tile-hover-bg)] transition-colors cursor-pointer"
                    >
                      <div className="text-xs font-medium text-[var(--fg-primary)]">{sn.label}</div>
                      <div className="text-xs text-[var(--fg-muted)] mt-0.5">{sn.description}</div>
                    </button>
                  ))}
                </div>
              </PopoverContent>
            </Popover>
          )}
        </div>

        <div className="words-toolbar-group">
          {/* 实时语法诊断按钮 */}
          {analysis.diagnostics.length > 0 ? (
            <button
              type="button"
              onClick={jumpNextDiagnostic}
              title={analysis.diagnostics[0]?.message}
              className={cn(
                'inline-flex items-center gap-1 h-7 px-2 rounded-[7px] mp-text-ui font-medium tabular-nums cursor-pointer transition-colors',
                errorCount > 0
                  ? 'bg-[var(--status-err-soft)] text-[var(--status-err)] hover:opacity-90'
                  : 'bg-[var(--status-warn-soft)] text-[var(--status-warn)] hover:opacity-90',
              )}
            >
              {errorCount > 0 ? <AlertCircle className="h-3.5 w-3.5" /> : <AlertTriangle className="h-3.5 w-3.5" />}
              <span>
                {errorCount > 0 ? `${errorCount} 处语法错误` : `${warningCount} 处提醒`}
              </span>
            </button>
          ) : (
            analysis.stats.ruleCount > 0 && (
              <span className="inline-flex items-center gap-1 h-7 px-2 mp-text-ui text-[var(--status-ok)]">
                <CheckCircle2 className="h-3.5 w-3.5" />
                <span>语法正常</span>
              </span>
            )
          )}

          {isIdentifierSection && (
            <Button
              size="xs"
              variant={sandboxOpen ? 'primary' : 'secondary'}
              type="button"
              onClick={() => setSandboxOpen(v => !v)}
              aria-expanded={sandboxOpen}
            >
              <FlaskConical className="h-3.5 w-3.5" />
              <span>实时试跑</span>
            </Button>
          )}

          {/* 视图切换：源码 / 分栏 / 结构化预览 */}
          <div
            role="group"
            aria-label="词表视图模式"
            className="inline-flex items-center rounded-[7px] bg-[var(--mp-tab-groove-bg)] p-0.5 border border-[var(--border-subtle)]"
          >
            {(
              [
                { id: 'code', label: '源码', icon: Code2, hideOnMobile: false },
                { id: 'split', label: '分栏', icon: Columns2, hideOnMobile: true },
                { id: 'preview', label: '预览', icon: Eye, hideOnMobile: false },
              ] as const
            ).map(item => {
              const Icon = item.icon
              const active = viewMode === item.id
              return (
                <button
                  key={item.id}
                  type="button"
                  onClick={() => setViewMode(item.id)}
                  className={cn(
                    'inline-flex items-center gap-1 h-6 px-2 rounded-[5px] mp-text-ui font-medium transition-colors cursor-pointer',
                    item.hideOnMobile && 'hidden lg:inline-flex',
                    active
                      ? 'bg-[var(--mp-tab-active-bg)] text-[var(--fg-primary)] shadow-[var(--mp-tab-active-shadow)]'
                      : 'text-[var(--fg-muted)] hover:text-[var(--fg-primary)]',
                  )}
                >
                  <Icon className="h-3 w-3" />
                  <span>{item.label}</span>
                </button>
              )
            })}
          </div>
        </div>
      </div>

      {/* 2. 主工作区：高亮源码编辑器 + 结构化预览面板 */}
      <div className={cn('words-main-pane', viewMode === 'split' && 'words-main-pane--split')}>
        {(viewMode === 'code' || viewMode === 'split') && (
          <div className="words-code-shell">
            {/* 同步行号槽 */}
            <div className="words-gutter" aria-hidden="true">
              <div
                className="words-gutter-viewport"
                style={{ transform: `translateY(-${scrollTop}px)` }}
              >
                {topSpacer > 0 && <div style={{ height: topSpacer }} />}
                {visibleParsedLines.map(item => {
                  const diag = diagnosticByLine.get(item.line)
                  const isMatch = matchedLineSet.has(item.line)
                  const isActive = cursorInfo.line === item.line
                  return (
                    <div
                      key={item.line}
                      data-line={item.line}
                      title={diag?.message}
                      onClick={() => jumpToLine(item.line, { selectLine: true })}
                      className={cn(
                        'words-gutter-line',
                        isActive && !diag && !isMatch && 'is-active',
                        isMatch && !diag && 'is-match',
                        diag?.severity === 'warning' && 'is-warning',
                        diag?.severity === 'error' && 'is-error',
                      )}
                    >
                      {diag && (
                        <span
                          className={cn(
                            'words-gutter-dot',
                            diag.severity === 'error' ? 'words-gutter-dot--error' : 'words-gutter-dot--warning',
                          )}
                        />
                      )}
                      <span>{item.line}</span>
                    </div>
                  )
                })}
                {bottomSpacer > 0 && <div style={{ height: bottomSpacer }} />}
              </div>
            </div>

            {/* 高亮展示层 + 透明原生 Textarea */}
            <div ref={stageRef} className="words-stage">
              <div className="words-backdrop" aria-hidden="true">
                <div
                  className="words-backdrop-inner"
                  style={{ transform: `translate3d(-${scrollLeft}px, -${scrollTop}px, 0)` }}
                >
                  {topSpacer > 0 && <div style={{ height: topSpacer }} />}
                  {visibleParsedLines.map(item => {
                    const diag = diagnosticByLine.get(item.line)
                    const isMatch = matchedLineSet.has(item.line)
                    const isCurrentMatch = currentMatchedLine === item.line
                    const isActive = cursorInfo.line === item.line
                    return (
                      <div
                        key={item.line}
                        className={cn(
                          'words-code-row',
                          item.kind === 'section' && 'is-section',
                          isActive && !diag && !isCurrentMatch && 'is-active',
                          isMatch && !isCurrentMatch && !diag && 'is-match',
                          isCurrentMatch && !diag && 'is-current-match',
                          diag?.severity === 'warning' && 'is-warning',
                          diag?.severity === 'error' && 'is-error',
                        )}
                      >
                        {renderHighlightedTokens(item.tokens, queryLower)}
                      </div>
                    )
                  })}
                  {bottomSpacer > 0 && <div style={{ height: bottomSpacer }} />}
                </div>
              </div>

              <textarea
                ref={textareaRef}
                data-testid="custom-words-textarea"
                aria-label="自定义词表源码编辑器"
                value={value}
                placeholder={placeholder}
                spellCheck={false}
                autoCapitalize="off"
                autoCorrect="off"
                wrap="off"
                className="words-textarea"
                onChange={e => {
                  onChange(e.target.value)
                  syncCursorFromTextarea(e.currentTarget)
                }}
                onScroll={e => {
                  const target = e.currentTarget
                  setScrollTop(target.scrollTop)
                  setScrollLeft(target.scrollLeft)
                }}
                onKeyUp={e => syncCursorFromTextarea(e.currentTarget)}
                onClick={e => syncCursorFromTextarea(e.currentTarget)}
                onSelect={e => syncCursorFromTextarea(e.currentTarget)}
                onFocus={e => syncCursorFromTextarea(e.currentTarget)}
                onKeyDown={handleKeyDown}
              />
            </div>
          </div>
        )}

        {(viewMode === 'preview' || viewMode === 'split') && (
          <div className="words-preview-pane">
            <div className="words-preview-header">
              <div className="flex items-center gap-1.5 flex-wrap">
                {(
                  (isIdentifierSection
                    ? [
                        { id: 'all', label: '全部', count: analysis.stats.nonEmptyLines },
                        { id: 'replace', label: '替换', count: analysis.stats.replaceCount },
                        { id: 'offset', label: '偏移', count: analysis.stats.offsetCount },
                        { id: 'replace_offset', label: '复合', count: analysis.stats.replaceOffsetCount },
                        { id: 'block', label: '屏蔽', count: analysis.stats.blockCount },
                        ...(analysis.diagnostics.length > 0
                          ? [{ id: 'error', label: '异常', count: analysis.diagnostics.length }]
                          : []),
                      ]
                    : [
                        { id: 'all', label: '全部', count: analysis.stats.nonEmptyLines },
                        ...(analysis.diagnostics.length > 0
                          ? [{ id: 'error', label: '异常', count: analysis.diagnostics.length }]
                          : []),
                      ]) as Array<{ id: PreviewKindFilter; label: string; count: number }>
                ).map(tab => {
                  const active = previewFilter === tab.id
                  return (
                    <button
                      key={tab.id}
                      type="button"
                      onClick={() => {
                        setPreviewFilter(tab.id)
                        setPreviewExpanded(false)
                      }}
                      className={cn(
                        'inline-flex items-center gap-1 h-6 px-2 rounded-[6px] mp-text-ui font-medium transition-colors cursor-pointer',
                        active
                          ? 'bg-[var(--accent-soft)] text-[var(--accent-text)]'
                          : 'text-[var(--fg-muted)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)]',
                      )}
                    >
                      <span>{tab.label}</span>
                      <span className="tabular-nums opacity-75">{tab.count}</span>
                    </button>
                  )
                })}
              </div>
              {viewMode === 'preview' && (
                <span className="mp-text-ui text-[var(--fg-muted)]">点击条目定位源码行</span>
              )}
            </div>

            <div className="words-preview-list space-y-1.5">
              {displayedPreviewRows.length === 0 ? (
                <div className="h-full min-h-[180px] flex flex-col items-center justify-center text-center gap-1.5 text-xs text-[var(--fg-muted)]">
                  <Sparkles className="h-5 w-5 opacity-45" />
                  <span>{queryLower ? '没有匹配当前搜索词的规则' : '当前词表暂无可预览规则'}</span>
                </div>
              ) : (
                <>
                  {displayedPreviewRows.map(item => {
                    if (item.kind === 'section') {
                      return (
                        <button
                          key={item.line}
                          type="button"
                          onClick={() => jumpToLine(item.line, { selectLine: false })}
                          className="w-full flex items-center justify-between gap-2 pt-2.5 pb-1 px-1.5 text-left cursor-pointer group"
                        >
                          <span className="text-xs font-semibold text-[var(--tone-cyan)] truncate group-hover:underline">
                            {item.sectionTitle || item.raw.trim()}
                          </span>
                          <span className="mp-text-ui font-mono tabular-nums text-[var(--fg-muted)] shrink-0">
                            L{item.line}
                          </span>
                        </button>
                      )
                    }
                    if (item.kind === 'comment') {
                      return (
                        <button
                          key={item.line}
                          type="button"
                          onClick={() => jumpToLine(item.line, { selectLine: false })}
                          className="w-full flex items-center justify-between gap-2 px-2 py-1 text-left text-xs italic text-[var(--fg-muted)] hover:text-[var(--fg-secondary)] cursor-pointer"
                        >
                          <span className="truncate">{item.raw.trim()}</span>
                          <span className="mp-text-ui font-mono tabular-nums opacity-70 shrink-0">L{item.line}</span>
                        </button>
                      )
                    }

                    const badge = getRuleKindBadge(item.kind)
                    const cleanReplacement = item.replacement
                      ?.replace(/\{\[[^\]]*\]\}/g, '')
                      .replace(/\.$/, '')
                      .trim()

                    return (
                      <button
                        key={item.line}
                        type="button"
                        onClick={() => jumpToLine(item.line, { selectLine: true })}
                        className={cn(
                          'words-preview-row',
                          cursorInfo.line === item.line && 'is-active',
                          item.diagnostic?.severity === 'error' && 'is-error',
                        )}
                      >
                        <span className="w-8 text-right font-mono mp-text-ui tabular-nums text-[var(--fg-muted)] shrink-0 pt-0.5">
                          {item.line}
                        </span>
                        <Badge tone={badge.tone} className="shrink-0 mt-0.5">
                          {badge.label}
                        </Badge>
                        <div className="min-w-0 flex-1 space-y-1">
                          {(item.kind === 'replace' || item.kind === 'replace_offset') && (
                            <div className="flex flex-wrap items-center gap-1.5 font-mono text-xs leading-5">
                              <span className="text-[var(--fg-primary)] break-all">{item.pattern}</span>
                              <ArrowRight className="h-3 w-3 text-[var(--tone-violet)] shrink-0" aria-hidden="true" />
                              <span className="text-[var(--tone-emerald)] break-all">
                                {cleanReplacement || (item.anchors.length > 0 ? '(仅注入锚点)' : '(置空)')}
                              </span>
                              {item.hasTrailingReplacementSpace && (
                                <span
                                  title="保留了替换结果末尾的空格"
                                  className="px-1 rounded-md mp-text-ui bg-[var(--tone-emerald-soft)] text-[var(--tone-emerald)]"
                                >
                                  尾空格
                                </span>
                              )}
                            </div>
                          )}

                          {(item.kind === 'offset' || item.kind === 'replace_offset') && (
                            <div className="flex flex-wrap items-center gap-1.5 font-mono text-xs leading-5">
                              <span className="text-[var(--fg-secondary)] break-all">
                                {item.front || '∅'} <span className="text-[var(--tone-violet)]">&lt;&gt;</span>{' '}
                                {item.back || '∅'}
                              </span>
                              <span className="px-1.5 py-0.5 rounded-[5px] bg-[var(--tone-amber-soft)] text-[var(--tone-amber)] font-semibold mp-text-ui">
                                {item.offsetExpr}
                              </span>
                            </div>
                          )}

                          {(item.kind === 'block' || item.kind === 'plain' || item.kind === 'directive') && (
                            <div className="font-mono text-xs leading-5 text-[var(--fg-primary)] break-all">
                              {item.raw.trim()}
                            </div>
                          )}

                          {item.anchors.length > 0 && (
                            <div className="flex flex-wrap items-center gap-1">
                              {item.anchors.map((a, idx) => (
                                <span
                                  key={`${a.key}-${a.value}-${idx}`}
                                  className="inline-flex items-center px-1.5 py-0.5 rounded-[5px] bg-[var(--tone-cyan-soft)] text-[var(--tone-cyan)] font-mono mp-text-ui font-medium tabular-nums"
                                >
                                  {a.label}
                                </span>
                              ))}
                            </div>
                          )}

                          {item.diagnostic && (
                            <div
                              className={cn(
                                'mp-text-ui leading-4',
                                item.diagnostic.severity === 'error'
                                  ? 'text-[var(--status-err)]'
                                  : 'text-[var(--status-warn)]',
                              )}
                            >
                              {item.diagnostic.message}
                            </div>
                          )}
                        </div>
                      </button>
                    )
                  })}
                  {!previewExpanded && previewRows.length > PREVIEW_INITIAL_LIMIT && (
                    <div className="pt-1 text-center">
                      <Button
                        size="xs"
                        variant="secondary"
                        type="button"
                        onClick={() => setPreviewExpanded(true)}
                      >
                        展开剩余 {previewRows.length - PREVIEW_INITIAL_LIMIT} 条规则
                      </Button>
                    </div>
                  )}
                </>
              )}
            </div>
          </div>
        )}
      </div>

      {/* 3. 实时试跑验证条（使用当前未保存草稿词表实时试跑，点击命中规则直跳对应行） */}
      {isIdentifierSection && sandboxOpen && (
        <div className="words-sandbox-bar space-y-2">
          <form
            onSubmit={e => {
              e.preventDefault()
              sandboxMut.mutate()
            }}
            className="flex items-center gap-2"
          >
            <Input
              value={sandboxTitle}
              onChange={e => setSandboxTitle(e.target.value)}
              aria-label="试跑测试标题"
              placeholder="粘贴文件名或种子标题，立即用当前草稿词表试跑验证（无需先保存）"
              className="flex-1 h-8 text-xs font-mono"
            />
            <Button size="xs" variant="primary" type="submit" loading={sandboxMut.isPending} className="h-8 shrink-0">
              <Play className="h-3 w-3" />
              <span>试跑</span>
            </Button>
          </form>

          {sandboxResult?.meta_info && (
            <div className="rounded-[8px] bg-[var(--bg-surface)] border border-[var(--border-subtle)] px-3 py-2 space-y-1.5 text-xs">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex flex-wrap items-center gap-1.5">
                  <span className="font-semibold text-[var(--fg-primary)]">
                    {sandboxResult.media_info?.title ||
                      sandboxResult.meta_info.title ||
                      sandboxResult.meta_info.cn_name ||
                      sandboxResult.meta_info.en_name ||
                      '未提取片名'}
                  </span>
                  {(sandboxResult.media_info?.year || sandboxResult.meta_info.year) && (
                    <Badge tone="neutral">{sandboxResult.media_info?.year || sandboxResult.meta_info.year}</Badge>
                  )}
                  {sandboxResult.meta_info.season_episode && (
                    <Badge tone="ok">{sandboxResult.meta_info.season_episode}</Badge>
                  )}
                  {sandboxResult.media_info?.tmdb_id && (
                    <Badge tone="accent">TMDB #{sandboxResult.media_info.tmdb_id}</Badge>
                  )}
                </div>
                {sandboxResult.meta_info.org_string && (
                  <span className="mp-text-ui font-mono text-[var(--fg-muted)] truncate max-w-[46ch]" title={sandboxResult.meta_info.org_string}>
                    清洗：{sandboxResult.meta_info.org_string}
                  </span>
                )}
              </div>

              {Array.isArray(sandboxResult.meta_info.applied_words) && sandboxResult.meta_info.applied_words.length > 0 ? (
                <div className="flex flex-wrap items-center gap-1.5 pt-1 border-t border-[var(--mp-hairline)]">
                  <span className="mp-text-ui text-[var(--fg-muted)] shrink-0">
                    命中 ({sandboxResult.meta_info.applied_words.length})：
                  </span>
                  {sandboxResult.meta_info.applied_words.map((w, idx) => (
                    <button
                      key={`${w}-${idx}`}
                      type="button"
                      onClick={() => locateAppliedWord(w)}
                      title="点击定位到词表对应行"
                      className="inline-flex items-center px-1.5 py-0.5 rounded-[5px] bg-[var(--accent-soft)] text-[var(--accent-text)] font-mono mp-text-ui text-left break-all hover:underline cursor-pointer"
                    >
                      {w}
                    </button>
                  ))}
                </div>
              ) : (
                <div className="mp-text-ui text-[var(--fg-muted)]">未命中自定义识别词</div>
              )}
            </div>
          )}
        </div>
      )}

      {/* 4. 底部紧凑状态栏：当前行诊断 / 光标位置 / 规则拆解统计 / 快捷键提示 */}
      <div className="words-statusbar">
        <div className="flex items-center gap-3 min-w-0">
          {currentLineDiag ? (
            <span
              className={cn(
                'truncate font-medium',
                currentLineDiag.severity === 'error' ? 'text-[var(--status-err)]' : 'text-[var(--status-warn)]',
              )}
            >
              第 {cursorInfo.line} 行：{currentLineDiag.message}
            </span>
          ) : (
            <span className="tabular-nums">
              有效规则 <strong className="text-[var(--fg-secondary)] font-semibold">{analysis.stats.ruleCount}</strong>
              {analysis.stats.commentCount > 0 && ` · 注释 ${analysis.stats.commentCount}`}
              {isIdentifierSection && analysis.stats.ruleCount > 0 && (
                <span className="hidden sm:inline text-[var(--fg-muted)]">
                  {' '}
                  （替换 {analysis.stats.replaceCount} / 偏移 {analysis.stats.offsetCount} / 复合{' '}
                  {analysis.stats.replaceOffsetCount} / 屏蔽 {analysis.stats.blockCount}）
                </span>
              )}
            </span>
          )}
        </div>
        <div className="flex items-center gap-3 shrink-0 tabular-nums">
          <span className="hidden md:inline opacity-80">⌘/ 注释 · ⌘D 复制行 · ⌥↑↓ 移行 · ⌘S 保存</span>
          <span className="font-mono text-[var(--fg-secondary)]">
            行 {cursorInfo.line}, 列 {cursorInfo.col}
          </span>
        </div>
      </div>
    </div>
  )
}
