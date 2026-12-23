import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type CSSProperties,
  type KeyboardEvent as ReactKeyboardEvent,
  type PointerEvent as ReactPointerEvent,
} from 'react'
import { useNavigate } from 'react-router-dom'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Activity,
  ArrowRight,
  BookText,
  Check,
  ChevronDown,
  ChevronRight,
  Clock,
  Copy,
  Film,
  FlaskConical,
  FolderOutput,
  HelpCircle,
  Play,
  Plus,
  RefreshCw,
  RotateCcw,
  Save,
  ScanText,
  Search,
  ShieldCheck,
  Tag,
  Trash2,
  Tv,
} from 'lucide-react'
import {
  Badge,
  Button,
  ConfirmDialog,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Input,
  Label,
  QueryErrorState,
  SegmentedControl,
  Select,
  Skeleton,
  Switch,
  Tabs,
  TabsContent,
  TabsList,
  TabsTrigger,
  Textarea,
  Well,
  cn,
  formatBytes,
  formatDuration,
  toast,
} from '@/design-system'
import { api } from '@/lib/api/client'
import { assertApiSuccess } from '@/lib/api/assertSuccess'
import { copyTextToClipboard } from '@/lib/clipboard'
import { stripHtmlToPlainText } from '@/lib/plainText'
import {
  resolveRecognizeDialectBadge,
  resolveRecognizeModelBadge,
  resolveRecognizeTypeBadge,
} from '@/lib/recognizeMetaDisplay'
import type { MediaItem, ParsedMetaInfo } from '@/lib/api/types'
import { extractRuleProfiles } from '@/features/search/searchSelection'
import { CacheManagerModal, ModuleHealthCheckPanel, NetTestModal } from './NetTestAndCacheModals'
import { CustomWordsEditor } from './CustomWordsEditor'
import { serializeWordsDraftForSave } from './customWordsSyntax'

export { ShortcutToolsMenu } from './ShortcutToolsMenu'

export type ActiveShortcutModal =
  | null
  | 'recognize'
  | 'words'
  | 'ruletest'
  | 'scheduler'
  | 'health'
  | 'health:modules'
  | 'nettest'
  | 'cache'

interface RecognizeResponse {
  success?: boolean
  ext_model_mode?: string
  meta_info?: ParsedMetaInfo & {
    org_string?: string
    original_name?: string
    cn_name?: string
    en_name?: string
    episode_list?: number[]
    dynamic_range?: string
    dv_profile?: string
    overall_confidence?: number
    source_engine?: string
    ext_model_used?: boolean
    ext_model_applied?: boolean
    ext_model_protocol?: string
    ext_model_hash?: string
    edition?: string
    subtitle_tags?: string[]
    audio_tags?: string[]
    apply_words?: string[]
    customization?: string
  }
  media_info?: MediaItem | null
  data?: {
    ext_model_mode?: string
    meta_info?: RecognizeResponse['meta_info']
    media_info?: MediaItem | null
  }
}

interface TransferNamePreviewResponse {
  success?: boolean
  message?: string
  data?: {
    filename?: string
    name?: string
  }
}

function parseSavableCustomWordLines(raw: string): string[] {
  return raw
    .split(/\r?\n/)
    .map(l => l.trim())
    .filter(l => l.length > 0 && l.toLowerCase() !== '@global')
}

/**
 * 名称识别弹窗（桌面双栏 max-w-[65rem]）：
 * - 左栏：标题、副标题、临时自定义识别词（默认留空、可选叠加全局词表）、文件路径模式、追加到全局词表、打开词表
 * - 右栏：Hero 卡片（跳转 /media/...）、识别前后对比 & 命中识别词 apply_words、NeoLex v2 dialect/confidence/dv_profile、整理命名路径预览（一键复制）
 */
function RecognizeModal({
  open,
  onOpenChange,
  onOpenWords,
}: {
  open: boolean
  onOpenChange: (v: boolean) => void
  onOpenWords?: () => void
}) {
  const navigate = useNavigate()
  const queryClient = useQueryClient()
  const [title, setTitle] = useState('')
  const [subtitle, setSubtitle] = useState('')
  const [customWords, setCustomWords] = useState('')
  const [mergeGlobalWords, setMergeGlobalWords] = useState(true)
  const [isFile, setIsFile] = useState(false)
  const [result, setResult] = useState<RecognizeResponse | null>(null)
  const [previewPath, setPreviewPath] = useState<string>('')
  const [previewLoading, setPreviewLoading] = useState(false)
  const [previewCopied, setPreviewCopied] = useState(false)
  const previewSeqRef = useRef(0)
  const resultPanelRef = useRef<HTMLDivElement | null>(null)

  const savableWords = useMemo(() => parseSavableCustomWordLines(customWords), [customWords])

  const recognizeMut = useMutation({
    mutationFn: async () => {
      const cleanTitle = title.trim()
      const cleanSubtitle = subtitle.trim()
      const rawLines = customWords
        .split(/\r?\n/)
        .map(line => line.trim())
        .filter(Boolean)

      let effectiveCustomWords: string | undefined
      if (rawLines.length > 0) {
        if (mergeGlobalWords) {
          const hasGlobal = rawLines.some(line => line.toLowerCase() === '@global')
          effectiveCustomWords = hasGlobal ? rawLines.join('\n') : `@global\n${rawLines.join('\n')}`
        } else {
          effectiveCustomWords = rawLines.join('\n')
        }
      }

      const data = await api.get<RecognizeResponse & { success?: boolean; message?: string }>('media/recognize', {
        title: cleanTitle,
        subtitle: cleanSubtitle || undefined,
        custom_words: effectiveCustomWords,
        isfile: isFile ? 'true' : undefined,
      })
      assertApiSuccess(data, '名称识别失败')
      return { data, cleanTitle, cleanSubtitle, effectiveCustomWords }
    },
    onSuccess: async ({ data, cleanTitle, cleanSubtitle, effectiveCustomWords }) => {
      setResult(data)
      setPreviewPath('')
      // 移动端单列纵向排布时，识别完成后自动定位至结果区，避免停留在表单区看不到新结果
      if (typeof window !== 'undefined' && window.innerWidth < 1024) {
        window.requestAnimationFrame(() => {
          const el = resultPanelRef.current
          if (el && typeof el.scrollIntoView === 'function') {
            const reduced =
              typeof window.matchMedia === 'function' && window.matchMedia('(prefers-reduced-motion: reduce)').matches
            el.scrollIntoView({ behavior: reduced ? 'auto' : 'smooth', block: 'start' })
          }
        })
      }
      const mInfo = data?.media_info || data?.data?.media_info
      const metaInfo = data?.meta_info || data?.data?.meta_info
      const filetype = mInfo?.type || metaInfo?.type
      const tmdbid = mInfo?.tmdb_id
      const reqSeq = ++previewSeqRef.current
      setPreviewLoading(true)
      try {
        const prev = await api.get<TransferNamePreviewResponse>('transfer/name', {
          filename: cleanTitle,
          subtitle: cleanSubtitle || undefined,
          custom_words: effectiveCustomWords,
          filetype: filetype || undefined,
          tmdbid: tmdbid ? String(tmdbid) : undefined,
          isfile: isFile ? 'true' : undefined,
        })
        if (previewSeqRef.current === reqSeq && prev?.data?.name) {
          setPreviewPath(prev.data.name)
        }
      } catch {
        // 整理预览失败不阻断识别结果展示
      } finally {
        if (previewSeqRef.current === reqSeq) {
          setPreviewLoading(false)
        }
      }
    },
    onError: err => toast.error(err instanceof Error ? err.message : '名称识别失败'),
  })

  const submitRecognize = () => {
    if (!title.trim()) {
      toast.warning('请输入要识别的标题或文件名')
      return
    }
    if (recognizeMut.isPending) return
    recognizeMut.mutate()
  }

  const handleShortcutKeyDown = (e: ReactKeyboardEvent<HTMLTextAreaElement | HTMLInputElement>) => {
    if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
      e.preventDefault()
      submitRecognize()
    }
  }

  const appendGlobalWordsMut = useMutation({
    mutationFn: async () => {
      if (savableWords.length === 0) return { status: 'empty' as const }
      const existingRes = await api.get<{ success?: boolean; message?: string; detail?: string; data?: { value?: unknown } }>(
        'system/setting/CustomIdentifiers',
      )
      assertApiSuccess(existingRes, '读取全局识别词失败')
      const rawExisting = existingRes?.data?.value
      const existingLines = Array.isArray(rawExisting)
        ? rawExisting.map(v => String(v ?? '').trim()).filter(Boolean)
        : typeof rawExisting === 'string'
          ? rawExisting
              .split(/\r?\n/)
              .map(s => s.trim())
              .filter(Boolean)
          : []
      const toAppend = savableWords.filter(line => !existingLines.includes(line))
      if (toAppend.length === 0) return { status: 'unchanged' as const }
      const saveRes = await api.post('system/setting/CustomIdentifiers', [...existingLines, ...toAppend])
      assertApiSuccess(saveRes, '追加全局词表失败')
      return { status: 'saved' as const, count: toAppend.length }
    },
    onSuccess: res => {
      if (res.status === 'unchanged') {
        toast.info('输入的识别词已存在于全局词表中')
      } else if (res.status === 'saved') {
        toast.success(`已追加 ${res.count} 条识别词至全局词表`)
        void queryClient.invalidateQueries({ queryKey: ['system', 'setting', 'CustomIdentifiers'] })
      }
    },
    onError: err => toast.error(err instanceof Error ? err.message : '追加全局词表失败'),
  })

  const meta = result?.meta_info || result?.data?.meta_info
  const media = result?.media_info || result?.data?.media_info
  const extModelMode = result?.ext_model_mode || result?.data?.ext_model_mode
  const appliedWords = Array.isArray(meta?.apply_words) ? meta.apply_words.filter(Boolean) : []
  const modelBadge = useMemo(() => resolveRecognizeModelBadge(meta, extModelMode), [meta, extModelMode])
  const dialectBadge = useMemo(() => resolveRecognizeDialectBadge(meta?.dialect), [meta?.dialect])
  const typeBadge = useMemo(() => resolveRecognizeTypeBadge(meta?.type, media?.type), [meta?.type, media?.type])

  const seasonEpisodeText = (() => {
    if (!meta) return ''
    if (meta.season_episode) return meta.season_episode
    const parts: string[] = []
    if (meta.begin_season !== undefined && meta.begin_season !== null) {
      parts.push(`S${String(meta.begin_season).padStart(2, '0')}`)
    }
    if (meta.begin_episode !== undefined && meta.begin_episode !== null) {
      const end =
        meta.end_episode && meta.end_episode > meta.begin_episode
          ? `-E${String(meta.end_episode).padStart(2, '0')}`
          : ''
      parts.push(`E${String(meta.begin_episode).padStart(2, '0')}${end}`)
    }
    return parts.join('')
  })()

  const openDetail = () => {
    if (!media) return
    const routeId = media.tmdb_id
      ? `tmdb:${media.tmdb_id}`
      : media.douban_id
        ? `douban:${media.douban_id}`
        : media.bangumi_id
          ? `bangumi:${media.bangumi_id}`
          : encodeURIComponent(media.title || '')
    onOpenChange(false)
    navigate(`/media/${encodeURIComponent(routeId)}?type=${encodeURIComponent(media.type || '电影')}`)
  }

  const handleCopyPreview = async () => {
    if (!previewPath) return
    const ok = await copyTextToClipboard(previewPath)
    if (ok) {
      setPreviewCopied(true)
      toast.success('整理路径已复制')
      window.setTimeout(() => setPreviewCopied(false), 1800)
    } else {
      toast.error('复制失败')
    }
  }

  const specTags = useMemo(() => {
    if (!meta) return []
    const raw = [
      meta.resource_pix,
      meta.resource_type,
      meta.web_source,
      meta.edition,
      meta.video_encode,
      meta.audio_encode,
      meta.dynamic_range || meta.resource_effect,
      meta.resource_team || meta.release_group,
      meta.customization ? `占位:${meta.customization}` : undefined,
      ...(meta.subtitle_tags || []),
      ...(meta.audio_tags || []),
    ]
    const seen = new Set<string>()
    if (meta.dv_profile) {
      seen.add(meta.dv_profile.trim().toLowerCase())
    }
    const out: string[] = []
    for (const item of raw) {
      const cleaned = typeof item === 'string' ? item.trim() : ''
      if (!cleaned) continue
      const key = cleaned.toLowerCase()
      if (seen.has(key)) continue
      seen.add(key)
      out.push(cleaned)
    }
    return out
  }, [meta])

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent className="max-w-[65rem]">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <ScanText className="h-4 w-4 text-[var(--accent-text)]" />
            名称识别
          </DialogTitle>
          <DialogDescription>输入片名或文件名，实时预览识别与重命名路径</DialogDescription>
        </DialogHeader>
        <DialogBody className="p-0 flex-1 min-h-0 flex flex-col overflow-y-auto lg:overflow-hidden">
          <div className="flex flex-col lg:flex-row lg:flex-1 lg:min-h-0 lg:overflow-hidden divide-y lg:divide-y-0 lg:divide-x divide-[var(--border-subtle)]">
            {/* 左栏：输入与临时识别词（移动端 shrink-0 禁止纵向挤压溢出，桌面端独立滚动） */}
            <form
              onSubmit={e => {
                e.preventDefault()
                submitRecognize()
              }}
              className="shrink-0 lg:w-[42%] p-4 sm:p-5 space-y-4 lg:min-h-0 lg:overflow-y-auto"
            >
              <div>
                <div className="flex items-center justify-between gap-2 mb-1.5">
                  <Label htmlFor="recognize-title" className="mb-0">
                    标题 / 文件名
                  </Label>
                  {title.length > 0 && (
                    <button
                      type="button"
                      onClick={() => setTitle('')}
                      className="mp-text-ui text-[var(--fg-muted)] hover:text-[var(--fg-primary)] transition-colors cursor-pointer"
                    >
                      清空
                    </button>
                  )}
                </div>
                <Textarea
                  id="recognize-title"
                  rows={2}
                  value={title}
                  onChange={e => setTitle(e.target.value)}
                  onKeyDown={handleShortcutKeyDown}
                  placeholder="例如：[ANi] 葬送的芙莉莲 - 01 [1080P][Baha][WEB-DL][AAC AVC][CHT].mp4"
                />
              </div>

              <div>
                <Label htmlFor="recognize-subtitle">副标题（可选）</Label>
                <Input
                  id="recognize-subtitle"
                  value={subtitle}
                  onChange={e => setSubtitle(e.target.value)}
                  onKeyDown={handleShortcutKeyDown}
                  placeholder="种子站副标题或目录备注"
                />
              </div>

              <div>
                <div className="flex items-center justify-between gap-2 mb-1.5">
                  <Label htmlFor="recognize-custom-words" className="mb-0">
                    临时自定义识别词
                  </Label>
                  {onOpenWords && (
                    <button
                      type="button"
                      onClick={onOpenWords}
                      className="mp-text-ui font-medium text-[var(--accent-text)] hover:underline inline-flex items-center gap-1 cursor-pointer"
                    >
                      <BookText className="h-3 w-3" />
                      <span>打开词表</span>
                    </button>
                  )}
                </div>
                <Textarea
                  id="recognize-custom-words"
                  rows={4}
                  value={customWords}
                  onChange={e => setCustomWords(e.target.value)}
                  onKeyDown={handleShortcutKeyDown}
                  placeholder="可选，每行一条临时识别词，仅本次试跑生效"
                  className="font-mono text-xs leading-5"
                />
              </div>

              <div className="rounded-[9px] bg-[var(--surface-recessed)]/75 px-3 py-2 flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
                <label className="inline-flex items-center gap-2 text-xs text-[var(--fg-secondary)] cursor-pointer select-none">
                  <Switch checked={mergeGlobalWords} onCheckedChange={setMergeGlobalWords} />
                  <span>叠加全局词表</span>
                </label>
                <label className="inline-flex items-center gap-2 text-xs text-[var(--fg-secondary)] cursor-pointer select-none">
                  <Switch checked={isFile} onCheckedChange={setIsFile} />
                  <span>按文件路径模式识别</span>
                </label>
              </div>

              <div className="flex flex-col-reverse sm:flex-row sm:items-center sm:justify-between gap-2 pt-3 border-t border-[var(--border-subtle)]">
                <Button
                  type="button"
                  variant="secondary"
                  size="sm"
                  className="w-full sm:w-auto"
                  disabled={savableWords.length === 0}
                  loading={appendGlobalWordsMut.isPending}
                  onClick={() => appendGlobalWordsMut.mutate()}
                >
                  <Plus className="h-3.5 w-3.5" />
                  追加到全局词表
                </Button>
                <Button
                  type="submit"
                  variant="primary"
                  size="sm"
                  className="w-full sm:w-auto"
                  loading={recognizeMut.isPending}
                >
                  <Search className="h-3.5 w-3.5" />
                  开始识别
                </Button>
              </div>
            </form>

            {/* 右栏：Hero 卡片 + 词法解析 + 识别前后对比 + 整理路径预览 */}
            <div
              ref={resultPanelRef}
              className="shrink-0 lg:shrink lg:flex-1 min-w-0 p-4 sm:p-5 space-y-4 lg:min-h-0 lg:overflow-y-auto bg-[var(--surface-recessed)]/45"
            >
              {recognizeMut.isPending && !meta ? (
                <div className="space-y-4" aria-busy="true" aria-label="正在识别名称">
                  <Well padding="sm" className="flex items-center gap-3">
                    <Skeleton className="w-[56px] h-[84px] rounded-lg shrink-0" />
                    <div className="flex-1 min-w-0 space-y-2">
                      <Skeleton className="h-4 w-2/3" />
                      <Skeleton className="h-3 w-1/2" />
                      <Skeleton className="h-3 w-full" />
                    </div>
                  </Well>
                  <Well padding="sm" className="space-y-3">
                    <Skeleton className="h-4 w-1/2" />
                    <div className="flex flex-wrap gap-1.5">
                      <Skeleton className="h-5 w-14 rounded-md" />
                      <Skeleton className="h-5 w-20 rounded-md" />
                      <Skeleton className="h-5 w-16 rounded-md" />
                    </div>
                  </Well>
                  <Well padding="sm" className="space-y-2">
                    <Skeleton className="h-3.5 w-24" />
                    <Skeleton className="h-8 w-full rounded-lg" />
                  </Well>
                </div>
              ) : !meta ? (
                <div className="lg:h-full min-h-[168px] lg:min-h-[260px] flex flex-col items-center justify-center text-center gap-3 px-4 text-xs text-[var(--fg-muted)]">
                  <div className="h-10 w-10 rounded-[10px] bg-[var(--tile-bg)] flex items-center justify-center text-[var(--fg-muted)]">
                    <ScanText className="h-5 w-5" />
                  </div>
                  <p className="max-w-[34ch] leading-5">
                    输入片名或文件名并点击「开始识别」，实时查看匹配媒体、词法拆解与重命名路径
                  </p>
                </div>
              ) : (
                <div className={cn('space-y-4 transition-opacity duration-150', recognizeMut.isPending && 'opacity-65')}>
                  {/* 1. 媒体匹配 Hero 卡片（整卡语义化按钮，无嵌套 button，移动端零挤压） */}
                  {media && (
                    <button
                      type="button"
                      onClick={openDetail}
                      className="group mp-tile w-full text-left overflow-hidden relative rounded-[10px] cursor-pointer focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-[var(--accent-primary)]"
                    >
                      {media.backdrop_path && (
                        <div className="pointer-events-none absolute inset-0 opacity-[0.14] dark:opacity-20">
                          <img src={media.backdrop_path} alt="" loading="lazy" decoding="async" className="w-full h-full object-cover" />
                          <div className="absolute inset-0 bg-gradient-to-r from-[var(--bg-surface)] via-[var(--bg-surface)]/90 to-[var(--bg-surface)]/55" />
                        </div>
                      )}
                      <div className="relative p-4 flex items-start gap-3">
                        <div className="w-[56px] h-[84px] rounded-lg overflow-hidden bg-[var(--bg-elevated)] border border-[var(--border-hairline)] shrink-0 flex items-center justify-center">
                          {media.poster_path ? (
                            <img src={media.poster_path} alt={media.title || ''} loading="lazy" decoding="async" className="w-full h-full object-cover" />
                          ) : media.type === '电视剧' ? (
                            <Tv className="h-5 w-5 text-[var(--fg-muted)]" />
                          ) : (
                            <Film className="h-5 w-5 text-[var(--fg-muted)]" />
                          )}
                        </div>
                        <div className="min-w-0 flex-1 space-y-1.5">
                          <div className="flex items-start justify-between gap-2">
                            <span className="text-sm font-semibold leading-snug text-[var(--fg-primary)] line-clamp-2">
                              {media.title}
                            </span>
                            <span className="inline-flex items-center gap-1 shrink-0 whitespace-nowrap rounded-md bg-[var(--tile-bg)] group-hover:bg-[var(--tile-hover-bg)] px-2 py-0.5 mp-text-ui font-medium text-[var(--fg-secondary)] group-hover:text-[var(--fg-primary)] transition-colors">
                              <span>详情</span>
                              <ArrowRight className="h-3 w-3 transition-transform duration-150 group-hover:translate-x-0.5" />
                            </span>
                          </div>
                          <div className="flex items-center gap-1.5 flex-wrap">
                            {media.year && (
                              <span className="text-xs text-[var(--fg-muted)] tabular-nums">({media.year})</span>
                            )}
                            {media.tmdb_id && <Badge tone="accent">TMDB #{media.tmdb_id}</Badge>}
                            {media.category && <Badge tone="neutral">{media.category}</Badge>}
                          </div>
                          {(() => {
                            const mediaOverview = stripHtmlToPlainText(media.overview)
                            return mediaOverview ? (
                              <p className="text-xs text-[var(--fg-secondary)] line-clamp-2 leading-5">
                                {mediaOverview}
                              </p>
                            ) : null
                          })()}
                        </div>
                      </div>
                    </button>
                  )}

                  {/* 2. 词法/模型解析与保留字段 */}
                  <Well padding="sm" className="space-y-3">
                    <div className="space-y-2">
                      <div className="flex items-center gap-1.5 flex-wrap">
                        <span className="text-[14px] font-semibold leading-snug text-[var(--fg-primary)]">
                          {meta.title || meta.cn_name || meta.en_name || '未提取片名'}
                        </span>
                        {meta.year && <Badge tone="neutral">{meta.year}</Badge>}
                        {typeBadge && (
                          <span title={typeBadge.tooltip}>
                            <Badge tone={typeBadge.tone}>{typeBadge.label}</Badge>
                          </span>
                        )}
                        {seasonEpisodeText && <Badge tone="ok">{seasonEpisodeText}</Badge>}
                        {meta.content_variant && <Badge tone="warn">变体: {meta.content_variant}</Badge>}
                      </div>
                      {(modelBadge || dialectBadge || (typeof meta.overall_confidence === 'number' && meta.overall_confidence > 0) || meta.dv_profile) && (
                        <div className="flex items-center gap-1.5 flex-wrap tabular-nums">
                          {modelBadge && (
                            <span title={modelBadge.tooltip}>
                              <Badge tone={modelBadge.tone}>{modelBadge.label}</Badge>
                            </span>
                          )}
                          {dialectBadge && (
                            <span title={dialectBadge.tooltip}>
                              <Badge tone="neutral">{dialectBadge.label}</Badge>
                            </span>
                          )}
                          {typeof meta.overall_confidence === 'number' && meta.overall_confidence > 0 && (
                            <Badge tone="ok">置信 {(meta.overall_confidence * 100).toFixed(0)}%</Badge>
                          )}
                          {meta.dv_profile && <Badge tone="accent">{meta.dv_profile}</Badge>}
                        </div>
                      )}
                    </div>

                    {specTags.length > 0 && (
                      <div className="flex flex-wrap gap-1.5 pt-2 border-t border-[var(--border-subtle)]">
                        {specTags.map((tag, i) => (
                          <span
                            key={`${tag}-${i}`}
                            className="inline-flex items-center h-[22px] px-2 rounded-md bg-[var(--tile-bg)] mp-text-ui text-[var(--fg-secondary)]"
                          >
                            {tag}
                          </span>
                        ))}
                      </div>
                    )}
                  </Well>

                  {/* 3. 识别前后对比与命中识别词 */}
                  <Well padding="sm" className="space-y-3 text-xs">
                    <div className="font-semibold text-[var(--fg-primary)] flex items-center gap-1.5">
                      <Tag className="h-3.5 w-3.5 text-[var(--accent-text)]" />
                      <span>识别前后对比</span>
                    </div>
                    <div className="space-y-2 text-xs">
                      <div className="flex flex-col sm:flex-row sm:items-baseline gap-0.5 sm:gap-3">
                        <span className="mp-text-ui text-[var(--fg-muted)] shrink-0 sm:w-14">原始输入</span>
                        <span className="font-mono text-xs leading-5 text-[var(--fg-secondary)] break-all mp-privacy">
                          {title.trim()}
                        </span>
                      </div>
                      <div className="flex flex-col sm:flex-row sm:items-baseline gap-0.5 sm:gap-3">
                        <span className="mp-text-ui text-[var(--fg-muted)] shrink-0 sm:w-14">清洗结果</span>
                        <span className="font-mono text-xs leading-5 text-[var(--fg-primary)] break-all mp-privacy">
                          {meta.org_string || meta.title || '—'}
                        </span>
                      </div>
                    </div>
                    {appliedWords.length > 0 && (
                      <div className="pt-2 border-t border-[var(--border-subtle)] space-y-1.5">
                        <div className="mp-text-ui text-[var(--fg-muted)] tabular-nums">
                          命中识别词 ({appliedWords.length})
                        </div>
                        <div className="flex flex-wrap gap-1.5">
                          {appliedWords.map((w, idx) => (
                            <span
                              key={`${w}-${idx}`}
                              className="inline-flex items-center px-2 py-0.5 rounded-md bg-[var(--accent-soft)] text-[var(--accent-text)] font-mono mp-text-ui break-all"
                            >
                              {w}
                            </span>
                          ))}
                        </div>
                      </div>
                    )}
                  </Well>

                  {/* 4. 整理命名路径预览（一键复制） */}
                  <Well padding="sm" className="space-y-2">
                    <div className="flex items-center justify-between gap-2">
                      <div className="text-xs font-semibold text-[var(--fg-primary)] flex items-center gap-1.5">
                        <FolderOutput className="h-3.5 w-3.5 text-[var(--status-ok)]" />
                        <span>整理路径预览</span>
                      </div>
                      {previewPath && (
                        <Button size="xs" variant="ghost" type="button" onClick={() => void handleCopyPreview()}>
                          {previewCopied ? <Check className="h-3 w-3 text-[var(--status-ok)]" /> : <Copy className="h-3 w-3" />}
                          <span>{previewCopied ? '已复制' : '复制路径'}</span>
                        </Button>
                      )}
                    </div>
                    {previewLoading ? (
                      <Skeleton className="h-8 w-full rounded-lg" />
                    ) : previewPath ? (
                      <div className="rounded-lg bg-[var(--bg-surface)] border border-[var(--border-subtle)] px-3 py-2 font-mono text-xs leading-5 text-[var(--fg-primary)] break-all mp-privacy">
                        {previewPath}
                      </div>
                    ) : (
                      <div className="text-xs text-[var(--fg-muted)]">暂无可用的重命名路径预览</div>
                    )}
                  </Well>
                </div>
              )}
            </div>
          </div>
        </DialogBody>
      </DialogContent>
    </Dialog>
  )
}

/* ==================== 自定义词表（6 大分区） ==================== */

const TEXT_WORD_TABS = [
  {
    key: 'CustomIdentifiers',
    label: '自定义识别词',
    shortLabel: '识别词',
    placeholder: '每行一条，支持：\n屏蔽词\n被替换词 => 替换词\n前定位词 <> 后定位词 >> 集偏移量',
    hint: '按行保存，支持屏蔽词、替换词与集数偏移规则，保存后热更新 NeoLex v2。',
  },
  {
    key: 'CustomReleaseGroups',
    label: '自定义制作组',
    shortLabel: '制作组',
    placeholder: '每行一个制作组/字幕组名称，例如：\nLoliHouse\nANi\nVCB-Studio',
    hint: '补充高优先级官组与字幕组白名单，支持正则匹配。',
  },
  {
    key: 'Customization',
    label: '自定义占位符',
    shortLabel: '占位符',
    placeholder: '每行一条匹配词，命中后注入重命名模板 {{customization}} 变量',
    hint: '命中的自定义标记可直接在重命名模板中通过 {{customization}} 引用。',
  },
  {
    key: 'ContentVariantRules',
    label: '内容变体规则',
    shortLabel: '变体规则',
    placeholder: '每行一条变体匹配规则（如 Plus/Pure/Special 正则）',
    hint: '区分衍生内容与正片，避免国综加更/纯享/花絮误认正片集数。',
  },
  {
    key: 'TransferExcludeWords',
    label: '整理屏蔽词',
    shortLabel: '整理屏蔽',
    placeholder: '每行一条关键字或正则，命中则跳过自动整理入库，例如：\nSample\nNCOP',
    hint: '整理阶段忽略命中的预告片、样片或特典文件。',
  },
] as const

type TextWordKey = (typeof TEXT_WORD_TABS)[number]['key']
type WordSectionKey = TextWordKey | 'WordsSyncSources'

interface WordsSyncSourceItem {
  url: string
  enabled: boolean
  interval_days: number
  tables: string[]
}

const SYNC_TABLE_LABELS: Array<{ id: string; label: string }> = [
  { id: 'identifiers', label: '识别词' },
  { id: 'releaseGroups', label: '制作组' },
  { id: 'customization', label: '占位符' },
  { id: 'excludeWords', label: '整理屏蔽' },
]

function serializeSettingToLines(val: unknown): string {
  if (Array.isArray(val)) return val.map(v => String(v ?? '')).join('\n')
  if (typeof val === 'string') return val
  if (val && typeof val === 'object') return JSON.stringify(val, null, 2)
  return ''
}

function countNonEmptyLines(text: string): number {
  return text
    .split(/\r?\n/)
    .map(s => s.trim())
    .filter(Boolean).length
}

function normalizeSyncSources(val: unknown): WordsSyncSourceItem[] {
  if (!Array.isArray(val)) return []
  return val
    .filter(item => item && typeof item === 'object')
    .map(item => {
      const obj = item as Record<string, unknown>
      return {
        url: typeof obj.url === 'string' ? obj.url : '',
        enabled: obj.enabled !== false,
        interval_days: typeof obj.interval_days === 'number' && obj.interval_days > 0 ? obj.interval_days : 7,
        tables: Array.isArray(obj.tables)
          ? obj.tables.map(t => String(t)).filter(Boolean)
          : SYNC_TABLE_LABELS.map(t => t.id),
      }
    })
}

export const WORDS_WORKBENCH_HEIGHT_STORAGE_KEY = 'mp.words.workbench.height'
export const MIN_WORDS_WORKBENCH_HEIGHT = 260
const DEFAULT_WORDS_WORKBENCH_FALLBACK_HEIGHT = 560
const WORDS_WORKBENCH_STEP = 16
const WORDS_WORKBENCH_FAST_STEP = 40

function getMaxWordsWorkbenchHeight(): number {
  const vh =
    typeof window !== 'undefined' && Number.isFinite(window.innerHeight) && window.innerHeight > 0
      ? window.innerHeight
      : 900
  return Math.max(520, Math.round(vh * 1.6))
}

export function clampWordsWorkbenchHeight(px: number): number {
  const maxHeight = getMaxWordsWorkbenchHeight()
  const rounded = Math.round(px)
  if (!Number.isFinite(rounded)) return DEFAULT_WORDS_WORKBENCH_FALLBACK_HEIGHT
  return Math.max(MIN_WORDS_WORKBENCH_HEIGHT, Math.min(rounded, maxHeight))
}

function readStoredWordsWorkbenchHeight(): number | null {
  try {
    const raw = window.localStorage.getItem(WORDS_WORKBENCH_HEIGHT_STORAGE_KEY)
    if (!raw) return null
    const parsed = Number(raw)
    if (!Number.isFinite(parsed) || parsed <= 0) return null
    return clampWordsWorkbenchHeight(parsed)
  } catch {
    return null
  }
}

function writeStoredWordsWorkbenchHeight(height: number): void {
  try {
    window.localStorage.setItem(WORDS_WORKBENCH_HEIGHT_STORAGE_KEY, String(clampWordsWorkbenchHeight(height)))
  } catch {
    // 忽略受限存储环境异常
  }
}

function clearStoredWordsWorkbenchHeight(): void {
  try {
    window.localStorage.removeItem(WORDS_WORKBENCH_HEIGHT_STORAGE_KEY)
  } catch {
    // 忽略受限存储环境异常
  }
}

/**
 * 自定义词表弹窗（完整 6 大分区 + 条数统计 + 未保存脏标 + 可折叠识别词语法指南 + 可拖拽调节高度）
 */
export function CustomWordsModal({ open, onOpenChange }: { open: boolean; onOpenChange: (v: boolean) => void }) {
  const queryClient = useQueryClient()
  const [activeKey, setActiveKey] = useState<WordSectionKey>('CustomIdentifiers')
  const [syntaxHelpOpen, setSyntaxHelpOpen] = useState(false)
  const [drafts, setDrafts] = useState<Record<TextWordKey, string>>({
    CustomIdentifiers: '',
    CustomReleaseGroups: '',
    Customization: '',
    ContentVariantRules: '',
    TransferExcludeWords: '',
  })
  const [savedSnapshots, setSavedSnapshots] = useState<Record<TextWordKey, string>>({
    CustomIdentifiers: '',
    CustomReleaseGroups: '',
    Customization: '',
    ContentVariantRules: '',
    TransferExcludeWords: '',
  })
  const [syncSources, setSyncSources] = useState<WordsSyncSourceItem[]>([])
  const [savedSyncJson, setSavedSyncJson] = useState('[]')
  const [loadingAll, setLoadingAll] = useState(false)
  const [sectionErrors, setSectionErrors] = useState<Partial<Record<WordSectionKey, string>>>({})
  const [confirmCloseOpen, setConfirmCloseOpen] = useState(false)
  const loadSeqRef = useRef(0)

  const [customHeight, setCustomHeight] = useState<number | null>(() => readStoredWordsWorkbenchHeight())
  const [isResizingHeight, setIsResizingHeight] = useState(false)
  const sectionHostRef = useRef<HTMLDivElement | null>(null)
  const latestHeightRef = useRef<number | null>(customHeight)
  const dragStateRef = useRef<{ pointerId: number; startY: number; startHeight: number } | null>(null)

  const commitHeight = useCallback((nextPx: number, persist: boolean) => {
    const clamped = clampWordsWorkbenchHeight(nextPx)
    latestHeightRef.current = clamped
    setCustomHeight(clamped)
    if (persist) {
      writeStoredWordsWorkbenchHeight(clamped)
    }
  }, [])

  const resetHeight = useCallback(() => {
    latestHeightRef.current = null
    setCustomHeight(null)
    clearStoredWordsWorkbenchHeight()
  }, [])

  const getCurrentMeasuredHeight = useCallback(() => {
    if (latestHeightRef.current !== null) return latestHeightRef.current
    const rectH = sectionHostRef.current?.getBoundingClientRect().height
    if (rectH && Number.isFinite(rectH) && rectH > 0) return Math.round(rectH)
    return DEFAULT_WORDS_WORKBENCH_FALLBACK_HEIGHT
  }, [])

  useEffect(() => {
    if (!isResizingHeight) return
    const handlePointerMove = (e: PointerEvent) => {
      const drag = dragStateRef.current
      if (!drag) return
      if (e.pointerId !== undefined && drag.pointerId !== undefined && e.pointerId !== drag.pointerId) return
      if (!Number.isFinite(e.clientY)) return
      commitHeight(drag.startHeight + (e.clientY - drag.startY), false)
    }
    const finishDrag = (e: PointerEvent) => {
      const drag = dragStateRef.current
      if (!drag) return
      if (e.pointerId !== undefined && drag.pointerId !== undefined && e.pointerId !== drag.pointerId) return
      dragStateRef.current = null
      setIsResizingHeight(false)
      if (latestHeightRef.current !== null) {
        writeStoredWordsWorkbenchHeight(latestHeightRef.current)
      }
    }
    window.addEventListener('pointermove', handlePointerMove)
    window.addEventListener('pointerup', finishDrag)
    window.addEventListener('pointercancel', finishDrag)
    return () => {
      window.removeEventListener('pointermove', handlePointerMove)
      window.removeEventListener('pointerup', finishDrag)
      window.removeEventListener('pointercancel', finishDrag)
    }
  }, [isResizingHeight, commitHeight])

  const handleResizePointerDown = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (e.button !== undefined && e.button !== 0 && e.pointerType === 'mouse') return
    e.preventDefault()
    dragStateRef.current = {
      pointerId: e.pointerId,
      startY: e.clientY,
      startHeight: getCurrentMeasuredHeight(),
    }
    setIsResizingHeight(true)
    try {
      e.currentTarget.setPointerCapture?.(e.pointerId)
    } catch {
      // 忽略不支持或非活跃 pointerId 异常
    }
  }

  const handleResizeKeyDown = (e: ReactKeyboardEvent<HTMLDivElement>) => {
    if (e.key === 'Home') {
      e.preventDefault()
      resetHeight()
    } else if (e.key === 'ArrowUp') {
      e.preventDefault()
      const step = e.shiftKey ? WORDS_WORKBENCH_FAST_STEP : WORDS_WORKBENCH_STEP
      commitHeight(getCurrentMeasuredHeight() - step, true)
    } else if (e.key === 'ArrowDown') {
      e.preventDefault()
      const step = e.shiftKey ? WORDS_WORKBENCH_FAST_STEP : WORDS_WORKBENCH_STEP
      commitHeight(getCurrentMeasuredHeight() + step, true)
    }
  }

  const loadAllSections = useCallback(async () => {
    const seq = ++loadSeqRef.current
    setLoadingAll(true)
    const nextErrors: Partial<Record<WordSectionKey, string>> = {}
    const results = await Promise.all([
      ...TEXT_WORD_TABS.map(async tab => {
        try {
          const res = await api.get<{ data?: { value?: unknown } }>(`system/setting/${tab.key}`)
          return { key: tab.key, value: serializeSettingToLines(res?.data?.value), ok: true as const }
        } catch (err) {
          nextErrors[tab.key] = err instanceof Error ? err.message : '加载词表失败，请重试'
          return { key: tab.key, value: '', ok: false as const }
        }
      }),
      (async () => {
        try {
          const res = await api.get<{ data?: { value?: unknown } }>('system/setting/WordsSyncSources')
          return { items: normalizeSyncSources(res?.data?.value), ok: true as const }
        } catch (err) {
          nextErrors.WordsSyncSources = err instanceof Error ? err.message : '加载远程同步源失败，请重试'
          return { items: [] as WordsSyncSourceItem[], ok: false as const }
        }
      })(),
    ])
    if (loadSeqRef.current !== seq) return
    const nextText = {
      CustomIdentifiers: '',
      CustomReleaseGroups: '',
      Customization: '',
      ContentVariantRules: '',
      TransferExcludeWords: '',
    } as Record<TextWordKey, string>
    for (let i = 0; i < TEXT_WORD_TABS.length; i++) {
      const item = results[i] as { key: TextWordKey; value: string; ok: boolean }
      nextText[item.key] = item.value
    }
    const syncRes = results[TEXT_WORD_TABS.length] as { items: WordsSyncSourceItem[]; ok: boolean }
    setSectionErrors(nextErrors)
    setDrafts(nextText)
    setSavedSnapshots(nextText)
    setSyncSources(syncRes.items)
    setSavedSyncJson(JSON.stringify(syncRes.items))
    setLoadingAll(false)
  }, [])

  useEffect(() => {
    if (!open) return
    void loadAllSections()
    return () => {
      loadSeqRef.current += 1
    }
  }, [open, loadAllSections])

  const saveMut = useMutation({
    mutationFn: async () => {
      if (sectionErrors[activeKey]) {
        throw new Error('当前分区加载失败，禁止保存以防覆写线上词表，请先重试加载')
      }
      if (activeKey === 'WordsSyncSources') {
        const cleaned = syncSources
          .map(s => ({
            ...s,
            url: s.url.trim(),
            interval_days: Math.max(1, Number(s.interval_days) || 7),
          }))
          .filter(s => s.url.length > 0)
        const res = await api.post('system/setting/WordsSyncSources', cleaned)
        assertApiSuccess(res, '保存远程同步源失败')
        return { kind: 'sync' as const, key: 'WordsSyncSources' as const, cleaned }
      }
      const key = activeKey
      const raw = drafts[key]
      const lines = serializeWordsDraftForSave(raw)
      const res = await api.post(`system/setting/${key}`, lines)
      assertApiSuccess(res, '保存词表失败')
      return { kind: 'text' as const, key, value: raw }
    },
    onSuccess: res => {
      if (res.kind === 'sync') {
        setSyncSources(res.cleaned)
        setSavedSyncJson(JSON.stringify(res.cleaned))
        toast.success('远程同步源已保存')
      } else {
        setSavedSnapshots(prev => ({ ...prev, [res.key]: res.value }))
        toast.success('词表已保存并即时热加载')
      }
      void queryClient.invalidateQueries({ queryKey: ['system', 'setting', res.key] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '保存词表失败'),
  })

  const isSectionDirty = (key: WordSectionKey): boolean => {
    if (sectionErrors[key]) return false
    if (key === 'WordsSyncSources') return JSON.stringify(syncSources) !== savedSyncJson
    return drafts[key] !== savedSnapshots[key]
  }

  const getSectionCount = (key: WordSectionKey): number => {
    if (key === 'WordsSyncSources') return syncSources.length
    return countNonEmptyLines(drafts[key])
  }

  const activeTextMeta = TEXT_WORD_TABS.find(t => t.key === activeKey)
  const activeDirty = isSectionDirty(activeKey)
  const activeLoadError = sectionErrors[activeKey]
  const hasAnyDirty =
    TEXT_WORD_TABS.some(t => isSectionDirty(t.key)) || isSectionDirty('WordsSyncSources')

  const handleRequestOpenChange = (nextOpen: boolean) => {
    if (!nextOpen) {
      if (saveMut.isPending) return
      if (hasAnyDirty) {
        setConfirmCloseOpen(true)
        return
      }
    }
    onOpenChange(nextOpen)
  }

  const resetActive = () => {
    if (activeKey === 'WordsSyncSources') {
      try {
        setSyncSources(JSON.parse(savedSyncJson) as WordsSyncSourceItem[])
      } catch {
        setSyncSources([])
      }
    } else {
      setDrafts(prev => ({ ...prev, [activeKey]: savedSnapshots[activeKey] }))
    }
  }

  return (
    <>
    <Dialog open={open} onOpenChange={handleRequestOpenChange}>
      <DialogContent className="max-w-[68rem]">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <BookText className="h-4 w-4 text-[var(--accent-text)]" />
            自定义词表
          </DialogTitle>
          <DialogDescription>保存后立即生效，无需重启</DialogDescription>
        </DialogHeader>
        <DialogBody className="flex flex-col gap-3 sm:gap-4 overflow-y-auto">
          {/* 6 分区切换条（平滑滑块指示器 + 条数统计 + 脏标） */}
          <SegmentedControl<WordSectionKey>
            size="md"
            roleMode="tab"
            ariaLabel="自定义词表分区"
            value={activeKey}
            onValueChange={setActiveKey}
            className="shrink-0 words-section-tabs"
            options={[
              ...TEXT_WORD_TABS.map(t => ({ key: t.key as WordSectionKey, label: t.shortLabel })),
              { key: 'WordsSyncSources' as WordSectionKey, label: '远程同步' },
            ].map(tab => ({
              value: tab.key,
              label: tab.label,
              badge: sectionErrors[tab.key] ? undefined : getSectionCount(tab.key),
              extra: sectionErrors[tab.key] ? (
                <span
                  title="加载失败"
                  className="h-1.5 w-1.5 rounded-full bg-[var(--status-err)] shrink-0"
                />
              ) : isSectionDirty(tab.key) ? (
                <span
                  title="有未保存修改"
                  className="h-1.5 w-1.5 rounded-full bg-[var(--status-warn)] shrink-0"
                />
              ) : undefined,
            }))}
          />

          {/* 统一 6 分区工作区容器：默认自适应、支持 CSS 变量与底部把手拖拽调高 + 柔和淡入 */}
          <div
            ref={sectionHostRef}
            data-testid="words-section-host"
            className="words-section-host"
            style={
              customHeight !== null
                ? ({ '--words-workbench-h': `${customHeight}px` } as CSSProperties)
                : undefined
            }
          >
            <div key={`words-section-${activeKey}`} className="flex-1 min-h-0 flex flex-col min-w-0 mp-anim-tab-in">
            {loadingAll ? (
              <Skeleton className="flex-1 w-full rounded-lg" />
            ) : activeLoadError ? (
              <div className="flex-1 flex items-center justify-center">
                <QueryErrorState
                  framed={false}
                  title="加载词表分区失败"
                  error={new Error(activeLoadError)}
                  onRetry={() => void loadAllSections()}
                  retrying={loadingAll}
                />
              </div>
            ) : activeKey === 'WordsSyncSources' ? (
              <div className="flex-1 min-h-0 flex flex-col gap-3">
                <div className="flex items-center justify-between gap-2 shrink-0">
                  <p className="text-xs text-[var(--fg-muted)]">配置远程词表订阅地址（JSON / 文本源），定期增量追加生效。</p>
                  <Button
                    size="xs"
                    variant="secondary"
                    onClick={() =>
                      setSyncSources(prev => [
                        ...prev,
                        {
                          url: '',
                          enabled: true,
                          interval_days: 7,
                          tables: SYNC_TABLE_LABELS.map(t => t.id),
                        },
                      ])
                    }
                  >
                    <Plus className="h-3 w-3" />
                    新增同步源
                  </Button>
                </div>

                <div className="flex-1 min-h-0 overflow-y-auto pr-0.5">
                  {syncSources.length === 0 ? (
                    <Well
                      padding="md"
                      className="h-full min-h-[220px] flex items-center justify-center text-center text-xs text-[var(--fg-muted)]"
                    >
                      暂无远程同步源，可点击「新增同步源」配置 GitHub / Gist 词表地址。
                    </Well>
                  ) : (
                    <div className="space-y-3">
                      {syncSources.map((src, idx) => (
                        <Well key={idx} padding="sm" className="space-y-3">
                          <div className="flex items-center gap-2">
                            <Switch
                              aria-label={`启用同步源 ${idx + 1}`}
                              checked={src.enabled}
                              onCheckedChange={checked =>
                                setSyncSources(prev => prev.map((it, i) => (i === idx ? { ...it, enabled: checked } : it)))
                              }
                            />
                            <Input
                              aria-label={`同步源 ${idx + 1} 地址`}
                              value={src.url}
                              onChange={e =>
                                setSyncSources(prev =>
                                  prev.map((it, i) => (i === idx ? { ...it, url: e.target.value } : it)),
                                )
                              }
                              placeholder="https://raw.githubusercontent.com/..."
                              className="flex-1 font-mono text-xs mp-privacy"
                            />
                            <Input
                              type="number"
                              min={1}
                              value={src.interval_days}
                              onChange={e =>
                                setSyncSources(prev =>
                                  prev.map((it, i) =>
                                    i === idx ? { ...it, interval_days: Math.max(1, Number(e.target.value) || 1) } : it,
                                  ),
                                )
                              }
                              aria-label="同步间隔天数"
                              className="w-20 text-xs tabular-nums"
                            />
                            <span className="mp-text-ui text-[var(--fg-muted)] shrink-0">天</span>
                            <Button
                              size="icon"
                              variant="ghost"
                              aria-label="删除同步源"
                              onClick={() => setSyncSources(prev => prev.filter((_, i) => i !== idx))}
                            >
                              <Trash2 className="h-3.5 w-3.5 text-[var(--status-err)]" />
                            </Button>
                          </div>
                          <div className="flex flex-wrap items-center gap-1.5">
                            {SYNC_TABLE_LABELS.map(tb => {
                              const checked = src.tables.includes(tb.id)
                              return (
                                <button
                                  key={tb.id}
                                  type="button"
                                  onClick={() =>
                                    setSyncSources(prev =>
                                      prev.map((it, i) => {
                                        if (i !== idx) return it
                                        const nextTables = checked
                                          ? it.tables.filter(x => x !== tb.id)
                                          : [...it.tables, tb.id]
                                        return { ...it, tables: nextTables }
                                      }),
                                    )
                                  }
                                  className={cn(
                                    'h-6 px-2 rounded-[6px] mp-text-ui border transition-colors cursor-pointer',
                                    checked
                                      ? 'bg-[var(--accent-soft)] border-[color-mix(in_srgb,var(--accent-primary)_40%,transparent)] text-[var(--accent-text)] font-medium'
                                      : 'bg-[var(--tile-bg)] border-transparent text-[var(--fg-muted)] hover:text-[var(--fg-primary)]',
                                  )}
                                >
                                  {tb.label}
                                </button>
                              )
                            })}
                          </div>
                        </Well>
                      ))}
                    </div>
                  )}
                </div>
              </div>
            ) : (
              <div className="flex-1 min-h-0 flex flex-col gap-3">
                <div className="flex items-center justify-between gap-2 flex-wrap shrink-0">
                  <p className="text-xs text-[var(--fg-muted)]">{activeTextMeta?.hint}</p>
                  {activeKey === 'CustomIdentifiers' && (
                    <button
                      type="button"
                      onClick={() => setSyntaxHelpOpen(v => !v)}
                      className="inline-flex items-center gap-1 text-xs text-[var(--accent-text)] hover:underline cursor-pointer"
                    >
                      <HelpCircle className="h-3.5 w-3.5" />
                      <span>{syntaxHelpOpen ? '收起语法说明' : '语法说明'}</span>
                      {syntaxHelpOpen ? <ChevronDown className="h-3 w-3" /> : <ChevronRight className="h-3 w-3" />}
                    </button>
                  )}
                </div>

                {activeKey === 'CustomIdentifiers' && syntaxHelpOpen && (
                  <Well padding="sm" className="shrink-0 text-xs text-[var(--fg-secondary)] grid grid-cols-1 md:grid-cols-2 gap-x-4 gap-y-1 leading-5">
                    <div>
                      <strong className="text-[var(--fg-primary)]">1. 屏蔽词：</strong>直接填写正则或关键字（如 <code>某广告前缀</code>）
                    </div>
                    <div>
                      <strong className="text-[var(--fg-primary)]">2. 替换词：</strong><code>被替换正则 =&gt; 替换文本</code>（保留右侧尾空格）
                    </div>
                    <div>
                      <strong className="text-[var(--fg-primary)]">3. 集数偏移：</strong><code>前定位词 &lt;&gt; 后定位词 &gt;&gt; EP-12</code>
                    </div>
                    <div>
                      <strong className="text-[var(--fg-primary)]">4. 复合规则：</strong><code>正则 =&gt; 文本 &amp;&amp; 前 &lt;&gt; 后 &gt;&gt; EP-12</code>
                    </div>
                    <div className="md:col-span-2">
                      <strong className="text-[var(--fg-primary)]">5. 指定锚点：</strong><code>{'{[tmdbid=12345;type=tv;s=2]}'}</code>（支持 <code>tmdbid</code> / <code>doubanid</code> / <code>bangumiid</code> / <code>type</code> / <code>s</code> / <code>e</code> / <code>episode_group</code>）
                    </div>
                  </Well>
                )}

                <CustomWordsEditor
                  sectionKey={activeKey}
                  value={drafts[activeKey]}
                  placeholder={activeTextMeta?.placeholder}
                  onChange={next => setDrafts(prev => ({ ...prev, [activeKey]: next }))}
                  onSave={() => {
                    if (!loadingAll && !activeLoadError && !saveMut.isPending) {
                      saveMut.mutate()
                    }
                  }}
                />
              </div>
            )}
            </div>
            <div
              role="separator"
              tabIndex={0}
              aria-orientation="horizontal"
              aria-label="调节词表工作区高度"
              aria-valuemin={MIN_WORDS_WORKBENCH_HEIGHT}
              aria-valuemax={getMaxWordsWorkbenchHeight()}
              aria-valuenow={customHeight ?? undefined}
              data-testid="words-resize-handle"
              data-resizing={isResizingHeight ? 'true' : undefined}
              title="拖拽调节高度，双击或按 Home 键恢复默认高度"
              onPointerDown={handleResizePointerDown}
              onDoubleClick={resetHeight}
              onKeyDown={handleResizeKeyDown}
              className="words-resize-handle"
            >
              <span className="words-resize-pill" aria-hidden="true" />
            </div>
          </div>
        </DialogBody>
        <DialogFooter className="justify-between flex-wrap gap-y-2">
          <div className="flex items-center gap-2 text-xs text-[var(--fg-muted)] tabular-nums">
            <span>当前共 {getSectionCount(activeKey)} 条</span>
            {activeDirty && <Badge tone="warn">未保存</Badge>}
          </div>
          <div className="flex items-center gap-2">
            {activeDirty && (
              <Button variant="ghost" size="sm" onClick={resetActive}>
                <RotateCcw className="h-3.5 w-3.5" />
                还原
              </Button>
            )}
            <Button variant="ghost" size="sm" disabled={saveMut.isPending} onClick={() => handleRequestOpenChange(false)}>
              关闭
            </Button>
            <Button
              variant="primary"
              size="sm"
              disabled={loadingAll || Boolean(activeLoadError)}
              loading={saveMut.isPending}
              onClick={() => saveMut.mutate()}
            >
              <Save className="h-3.5 w-3.5" />
              保存词表
            </Button>
          </div>
        </DialogFooter>
      </DialogContent>
    </Dialog>

    <ConfirmDialog
      open={confirmCloseOpen}
      onOpenChange={setConfirmCloseOpen}
      title="放弃未保存的词表修改？"
      description="当前有未保存的自定义词表改动，关闭后将丢失本次编辑内容。"
      confirmText="放弃并关闭"
      cancelText="继续编辑"
      tone="danger"
      onConfirm={() => {
        setConfirmCloseOpen(false)
        onOpenChange(false)
      }}
    />
    </>
  )
}

/* ==================== 规则测试弹窗（动态规则组下拉 + L1-L3 透明账单） ==================== */

interface RuleTestTraceItem {
  layer?: string
  rule_id?: string
  label?: string
  delta?: number
  passed?: boolean
  reason?: string
}

interface RuleTestResultPayload {
  matched?: boolean
  priority?: number
  parsed?: ParsedMetaInfo
  decision?: {
    passed?: boolean
    tier_name?: string
    tier_index?: number
    tier_count?: number
    l3_score?: number
    total_score?: number
    encoded_priority?: number
    reject_reason?: string
    reject_reasons?: string[]
    traces?: RuleTestTraceItem[]
  }
  filter_trace?: {
    passed?: boolean
    tier_name?: string
    l3_score?: number
    total_score?: number
    reject_reason?: string
    traces?: RuleTestTraceItem[]
  }
}

/**
 * 规则测试弹窗：拉取 StructuredFilterProfiles 动态下拉选择，完整展示 L1-L3 透明账单明细。
 */
function RuleTestModal({ open, onOpenChange }: { open: boolean; onOpenChange: (v: boolean) => void }) {
  const [title, setTitle] = useState('')
  const [subtitle, setSubtitle] = useState('')
  const [profile, setProfile] = useState('')
  const [result, setResult] = useState<RuleTestResultPayload | null>(null)

  const profilesQ = useQuery({
    queryKey: ['system', 'setting', 'StructuredFilterProfiles', 'profiles'],
    queryFn: async () => {
      try {
        const res = await api.get('system/setting/StructuredFilterProfiles')
        return extractRuleProfiles(res)
      } catch {
        return []
      }
    },
    enabled: open,
    staleTime: 60_000,
  })

  const profileOptions = useMemo(
    () => [
      { value: '', label: '默认规则组' },
      ...(profilesQ.data || []).map(p => ({
        value: p.name,
        label: p.media_type ? `${p.name} (${p.media_type})` : p.name,
      })),
    ],
    [profilesQ.data],
  )

  const testMut = useMutation({
    mutationFn: async () => {
      const res = await api.get<{ success?: boolean; message?: string; data?: RuleTestResultPayload }>('system/ruletest', {
        title: title.trim(),
        subtitle: subtitle.trim() || undefined,
        rulegroup_name: profile.trim() || undefined,
      })
      assertApiSuccess(res, '规则测试失败')
      return res?.data || null
    },
    onSuccess: data => setResult(data),
    onError: err => toast.error(err instanceof Error ? err.message : '规则测试失败'),
  })

  const decision = result?.decision || result?.filter_trace
  const traces = decision?.traces || []
  const rejectReason =
    result?.decision?.reject_reason ||
    result?.decision?.reject_reasons?.join('；') ||
    result?.filter_trace?.reject_reason

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="lg">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <FlaskConical className="h-4 w-4 text-[var(--accent-text)]" />
            过滤规则测试
          </DialogTitle>
          <DialogDescription>输入种子标题，查看过滤命中与优先级打分</DialogDescription>
        </DialogHeader>
        <DialogBody className="space-y-4 max-h-[68vh]">
          <div className="space-y-3">
            <div>
              <Label>种子标题</Label>
              <Input
                value={title}
                onChange={e => setTitle(e.target.value)}
                placeholder="例如：Dune.Part.Two.2024.2160p.BluRay.REMUX.HEVC.DV.TrueHD.7.1-WiKi"
              />
            </div>
            <div className="grid grid-cols-1 sm:grid-cols-2 gap-3">
              <div>
                <Label>副标题（可选）</Label>
                <Input value={subtitle} onChange={e => setSubtitle(e.target.value)} placeholder="中字 / 特效字幕" />
              </div>
              <div>
                <Label>过滤规则组</Label>
                <Select
                  value={profile}
                  onValueChange={setProfile}
                  options={profileOptions}
                  placeholder="默认规则组"
                />
              </div>
            </div>
            <div className="flex justify-end">
              <Button
                variant="primary"
                size="sm"
                loading={testMut.isPending}
                onClick={() => {
                  if (!title.trim()) {
                    toast.warning('请输入测试标题')
                    return
                  }
                  testMut.mutate()
                }}
              >
                执行测试
              </Button>
            </div>
          </div>

          {result && (
            <div className="space-y-3 pt-2 border-t border-[var(--border-subtle)]">
              <Well padding="sm" className="space-y-2">
                <div className="flex items-center justify-between gap-2 flex-wrap">
                  <div className="flex items-center gap-2">
                    <Badge tone={result.matched ? 'ok' : 'err'}>{result.matched ? '通过过滤' : '已被拦截'}</Badge>
                    {decision?.tier_name && <Badge tone="accent">L2: {decision.tier_name}</Badge>}
                    {typeof decision?.l3_score === 'number' && (
                      <Badge tone="neutral">L3 得分 {decision.l3_score >= 0 ? `+${decision.l3_score}` : decision.l3_score}</Badge>
                    )}
                  </div>
                  {typeof result.priority === 'number' && (
                    <span className="text-xs font-semibold text-[var(--fg-primary)] tabular-nums">
                      编码优先级 #{result.priority}
                    </span>
                  )}
                </div>
                {rejectReason && <div className="text-xs text-[var(--status-err)]">拦截原因：{rejectReason}</div>}
              </Well>

              {/* L1-L3 透明账单明细 */}
              {traces.length > 0 && (
                <div className="rounded-[10px] border border-[var(--border-subtle)] bg-[var(--surface-recessed)] overflow-hidden">
                  <div className="px-3.5 py-2 border-b border-[var(--mp-hairline)] text-xs font-semibold text-[var(--fg-primary)]">
                    L1-L3 透明裁决账单 ({traces.length} 项)
                  </div>
                  <div className="divide-y divide-[var(--mp-hairline)]">
                    {traces.map((tr, idx) => (
                      <div key={`${tr.layer}-${tr.rule_id || tr.label}-${idx}`} className="px-3.5 py-2 flex items-center justify-between gap-3 text-xs">
                        <div className="flex items-center gap-2 min-w-0">
                          <Badge tone={tr.layer === 'L1' ? (tr.passed ? 'ok' : 'err') : tr.layer === 'L2' ? 'accent' : 'neutral'}>
                            {tr.layer || 'L3'}
                          </Badge>
                          <div className="min-w-0">
                            <div className="font-medium text-[var(--fg-primary)] truncate">{tr.label || tr.rule_id || '规则项'}</div>
                            {tr.reason && <div className="mp-text-ui text-[var(--fg-muted)] truncate">{tr.reason}</div>}
                          </div>
                        </div>
                        <div className="flex items-center gap-2 shrink-0 tabular-nums">
                          {typeof tr.delta === 'number' && tr.delta !== 0 && (
                            <span className={tr.delta > 0 ? 'text-[var(--status-ok)] font-semibold' : 'text-[var(--status-err)] font-semibold'}>
                              {tr.delta > 0 ? `+${tr.delta}` : tr.delta}
                            </span>
                          )}
                          <Badge tone={tr.passed === false ? 'err' : 'ok'}>{tr.passed === false ? '未通过' : '命中'}</Badge>
                        </div>
                      </div>
                    ))}
                  </div>
                </div>
              )}
            </div>
          )}
        </DialogBody>
      </DialogContent>
    </Dialog>
  )
}

interface ScheduleJobItem {
  id: string
  name: string
  provider?: string
  status?: string
  next_run?: string
}

/**
 * 定时服务弹窗：查看并手动触发后台调度任务。
 */
function SchedulerModal({ open, onOpenChange }: { open: boolean; onOpenChange: (v: boolean) => void }) {
  const queryClient = useQueryClient()
  const jobsQ = useQuery({
    queryKey: ['dashboard', 'schedule'],
    queryFn: async () => {
      const res = await api.get<ScheduleJobItem[] | { data?: ScheduleJobItem[] }>('dashboard/schedule')
      return Array.isArray(res) ? res : Array.isArray(res?.data) ? res.data : []
    },
    enabled: open,
  })

  const runMut = useMutation({
    mutationFn: async (jobid: string) => {
      const res = await api.get<{ success?: boolean; message?: string }>('system/runscheduler', { jobid })
      return assertApiSuccess(res, '触发失败')
    },
    onSuccess: res => {
      toast.success(res?.message || '已触发后台执行')
      void queryClient.invalidateQueries({ queryKey: ['dashboard', 'schedule'] })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '触发失败'),
  })

  const jobs = Array.isArray(jobsQ.data) ? jobsQ.data : []

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="md">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <Clock className="h-4 w-4 text-[var(--accent-text)]" />
            定时服务
          </DialogTitle>
        </DialogHeader>
        <DialogBody className="space-y-2 max-h-[60vh]">
          {jobsQ.isLoading ? (
            <div className="space-y-2">
              {Array.from({ length: 5 }).map((_, i) => (
                <Skeleton key={i} className="h-12 w-full" />
              ))}
            </div>
          ) : jobs.length === 0 ? (
            <div className="py-8 text-center text-xs text-[var(--fg-muted)]">暂无已注册定时任务</div>
          ) : (
            jobs.map(job => {
              const running = String(job.status || '').toLowerCase() === 'running' || job.status === '正在运行'
              return (
                <Well key={job.id} padding="xs" className="flex items-center justify-between gap-3">
                  <div className="min-w-0">
                    <div className="text-[13px] font-medium text-[var(--fg-primary)] truncate">{job.name}</div>
                    <div className="mp-text-ui text-[var(--fg-muted)] tabular-nums truncate">
                      {[job.provider, job.next_run].filter(Boolean).join(' · ') || job.id}
                    </div>
                  </div>
                  <div className="flex items-center gap-2 shrink-0">
                    <Badge tone={running ? 'accent' : 'neutral'}>{running ? '运行中' : '等待'}</Badge>
                    <Button
                      size="xs"
                      variant="secondary"
                      disabled={runMut.isPending}
                      onClick={() => runMut.mutate(job.id)}
                      title="立即运行"
                    >
                      <Play className="h-3 w-3" />
                      运行
                    </Button>
                  </div>
                </Well>
              )
            })
          )}
        </DialogBody>
      </DialogContent>
    </Dialog>
  )
}

/**
 * 系统健康双 Tab 弹窗：
 * - Tab 1：完整保留新版 Go 运行时状态卡片
 * - Tab 2：8 大核心模块逐项自检与进度条
 */
function SystemHealthModal({
  open,
  defaultTab = 'runtime',
  onOpenChange,
}: {
  open: boolean
  defaultTab?: 'runtime' | 'modules'
  onOpenChange: (v: boolean) => void
}) {
  const [tab, setTab] = useState<'runtime' | 'modules'>(defaultTab)

  useEffect(() => {
    if (open) {
      setTab(defaultTab)
    }
  }, [open, defaultTab])

  const sysQ = useQuery({
    queryKey: ['dashboard', 'system'],
    queryFn: () =>
      api.get<{
        version?: string
        go_version?: string
        os?: string
        arch?: string
        hostname?: string
        cpu_count?: number
        goroutines?: number
        uptime_seconds?: number
        memory_alloc?: number
      }>('dashboard/system'),
    enabled: open && tab === 'runtime',
  })

  const sys = sysQ.data

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="md">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <Activity className="h-4 w-4 text-[var(--accent-text)]" />
            系统健康与模块自检
          </DialogTitle>
        </DialogHeader>
        <DialogBody className="space-y-4 max-h-[68vh]">
          <Tabs value={tab} onValueChange={v => setTab(v as 'runtime' | 'modules')}>
            <TabsList variant="segmented" className="w-full grid grid-cols-2">
              <TabsTrigger variant="segmented" value="runtime">
                <Activity className="h-3.5 w-3.5" />
                运行时与风控
              </TabsTrigger>
              <TabsTrigger variant="segmented" value="modules">
                <ShieldCheck className="h-3.5 w-3.5" />
                模块自检
              </TabsTrigger>
            </TabsList>

            <TabsContent value="runtime" className="mt-3.5 space-y-3">
              {sysQ.isLoading ? (
                <Skeleton className="h-36 w-full" />
              ) : (
                <Well padding="sm" className="divide-y divide-[var(--mp-hairline)] text-xs">
                  {(
                    [
                      ['版本', sys?.version || 'Neo-Go', false],
                      ['主机名', sys?.hostname || '—', true],
                      ['平台', [sys?.os, sys?.arch].filter(Boolean).join('/') || '—', false],
                      ['运行时', `${sys?.go_version || 'Go'} · ${sys?.goroutines ?? 0} Goroutines`, false],
                      ['内存分配', formatBytes(sys?.memory_alloc), false],
                      ['已运行', formatDuration(sys?.uptime_seconds), false],
                    ] as Array<[string, string, boolean]>
                  ).map(([k, v, isSensitive]) => (
                    <div key={k} className="py-2 first:pt-0 last:pb-0 flex items-center justify-between gap-2">
                      <span className="text-[var(--fg-muted)]">{k}</span>
                      <span className={cn('text-[var(--fg-primary)] tabular-nums', isSensitive && 'mp-privacy')}>{v}</span>
                    </div>
                  ))}
                </Well>
              )}
            </TabsContent>

            <TabsContent value="modules" className="mt-3.5">
              <ModuleHealthCheckPanel active={open && tab === 'modules'} />
            </TabsContent>
          </Tabs>
        </DialogBody>
        <DialogFooter>
          {tab === 'runtime' && (
            <Button
              variant="secondary"
              size="sm"
              onClick={() => {
                void sysQ.refetch()
              }}
            >
              <RefreshCw className="h-3.5 w-3.5" />
              刷新
            </Button>
          )}
          <Button variant="primary" size="sm" onClick={() => onOpenChange(false)}>
            完成
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

/**
 * 聚合挂载全部顶栏快捷弹窗，供 AppShell 统一托管。
 */
export function ShortcutModalsHost({
  activeModal,
  onClose,
  onSelectModal,
}: {
  activeModal: ActiveShortcutModal
  onClose: () => void
  onSelectModal?: (modal: ActiveShortcutModal) => void
}) {
  return (
    <>
      <RecognizeModal
        open={activeModal === 'recognize'}
        onOpenChange={v => !v && onClose()}
        onOpenWords={onSelectModal ? () => onSelectModal('words') : undefined}
      />
      <CustomWordsModal open={activeModal === 'words'} onOpenChange={v => !v && onClose()} />
      <RuleTestModal open={activeModal === 'ruletest'} onOpenChange={v => !v && onClose()} />
      <NetTestModal open={activeModal === 'nettest'} onOpenChange={v => !v && onClose()} />
      <CacheManagerModal open={activeModal === 'cache'} onOpenChange={v => !v && onClose()} />
      <SchedulerModal open={activeModal === 'scheduler'} onOpenChange={v => !v && onClose()} />
      <SystemHealthModal
        open={activeModal === 'health' || activeModal === 'health:modules'}
        defaultTab={activeModal === 'health:modules' ? 'modules' : 'runtime'}
        onOpenChange={v => !v && onClose()}
      />
    </>
  )
}
