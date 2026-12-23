import { useState } from 'react'
import { useMutation } from '@tanstack/react-query'
import { Sparkles } from 'lucide-react'
import { Badge, Button, Input, Label, toast } from '@/design-system'
import { api } from '@/lib/api/client'
import {
  resolveRecognizeDialectBadge,
  resolveRecognizeModelBadge,
  resolveRecognizeTypeBadge,
} from '@/lib/recognizeMetaDisplay'
import type { MediaItem, ParsedMetaInfo } from '@/lib/api/types'

export function NeoLexSandbox() {
  const [title, setTitle] = useState('[ANi] 葬送的芙莉莲 / Sousou no Frieren - 28v2 [1080P][Baha][WEB-DL][AAC AVC][CHT].mp4')
  const [subtitle, setSubtitle] = useState('第28话 完结 不含国语 简繁内封')
  const [result, setResult] = useState<{
    meta?: ParsedMetaInfo
    media?: MediaItem | null
    ext_model_mode?: string
    rename_path?: string
    elapsed_ms?: number
  } | null>(null)

  const testMut = useMutation({
    mutationFn: async () => {
      const t0 = performance.now()
      const res = await api.get<{
        meta_info?: ParsedMetaInfo
        media_info?: MediaItem | null
        ext_model_mode?: string
        data?: { meta_info?: ParsedMetaInfo; media_info?: MediaItem | null; ext_model_mode?: string }
        rename_path?: string
      }>('media/recognize', { title, subtitle })
      return {
        meta: res?.meta_info || res?.data?.meta_info,
        media: res?.media_info || res?.data?.media_info,
        ext_model_mode: res?.ext_model_mode || res?.data?.ext_model_mode,
        rename_path: res?.rename_path,
        elapsed_ms: performance.now() - t0,
      }
    },
    onSuccess: data => setResult(data),
    onError: err => toast.error(err instanceof Error ? err.message : '识别测试失败'),
  })

  return (
    <div className="space-y-4 rounded-[10px] bg-[var(--surface-recessed,color-mix(in_srgb,var(--fg-primary)_3.5%,transparent))] p-4">
      <div className="flex items-center justify-between gap-2">
        <div className="flex items-center gap-2">
          <Sparkles className="h-3.5 w-3.5 text-[var(--accent-text)]" />
          <span className="text-[13px] font-semibold text-[var(--fg-primary)]">识别测试</span>
        </div>
        <Button size="xs" variant="secondary" loading={testMut.isPending} onClick={() => testMut.mutate()}>
          测试识别
        </Button>
      </div>

      <div className="grid grid-cols-1 gap-3">
        <div>
          <Label htmlFor="neolex-sandbox-title" className="mp-text-ui">主标题</Label>
          <Input id="neolex-sandbox-title" value={title} onChange={e => setTitle(e.target.value)} className="h-8 text-xs font-mono" />
        </div>
        <div>
          <Label htmlFor="neolex-sandbox-subtitle" className="mp-text-ui">副标题</Label>
          <Input id="neolex-sandbox-subtitle" value={subtitle} onChange={e => setSubtitle(e.target.value)} placeholder="可选" className="h-8 text-xs" />
        </div>
      </div>

      {result?.meta && (
        <div className="pt-3 border-t border-[var(--border-hairline)] space-y-2 text-xs">
          <div className="flex flex-wrap items-center gap-1.5">
            {(() => {
              const tb = resolveRecognizeTypeBadge(result.meta.type, result.media?.type)
              return tb ? (
                <span title={tb.tooltip}>
                  <Badge tone={tb.tone}>{tb.label}</Badge>
                </span>
              ) : null
            })()}
            {(() => {
              const mb = resolveRecognizeModelBadge(result.meta, result.ext_model_mode)
              return mb ? (
                <span title={mb.tooltip}>
                  <Badge tone={mb.tone}>{mb.label}</Badge>
                </span>
              ) : null
            })()}
            {(() => {
              const db = resolveRecognizeDialectBadge(result.meta.dialect)
              return db ? (
                <span title={db.tooltip}>
                  <Badge tone="neutral">{db.label}</Badge>
                </span>
              ) : null
            })()}
            {typeof (result.meta.overall_confidence ?? result.meta.confidence) === 'number' &&
              Number.isFinite(result.meta.overall_confidence ?? result.meta.confidence) &&
              ((result.meta.overall_confidence ?? result.meta.confidence) || 0) > 0 && (
                <Badge tone={(result.meta.overall_confidence ?? result.meta.confidence ?? 0) >= 0.85 ? 'ok' : 'warn'}>
                  置信度 {(((result.meta.overall_confidence ?? result.meta.confidence) || 0) * 100).toFixed(0)}%
                </Badge>
              )}
            {result.meta.resource_pix && <Badge tone="neutral">{result.meta.resource_pix}</Badge>}
            {result.meta.resource_team && <Badge tone="neutral">{result.meta.resource_team}</Badge>}
            {result.meta.content_variant && <Badge tone="warn">{result.meta.content_variant}</Badge>}
            {typeof result.elapsed_ms === 'number' && Number.isFinite(result.elapsed_ms) && (
              <span className="mp-text-ui text-[var(--fg-muted)] tabular-nums ml-auto">
                {result.elapsed_ms.toFixed(0)}ms
              </span>
            )}
          </div>
          <div className="grid grid-cols-2 sm:grid-cols-4 gap-2 mp-text-ui tabular-nums bg-[var(--bg-surface)]/80 rounded-lg p-3">
            <div>
              <span className="text-[var(--fg-muted)]">片名：</span>
              <span className="text-[var(--fg-primary)]">{result.meta.cn_name || result.meta.en_name || result.meta.title || '—'}</span>
            </div>
            <div>
              <span className="text-[var(--fg-muted)]">季集：</span>
              <span className="text-[var(--accent-text)]">{result.meta.season_episode || '—'}</span>
            </div>
            <div>
              <span className="text-[var(--fg-muted)]">编码：</span>
              <span className="text-[var(--fg-primary)]">{result.meta.video_encode || '—'}</span>
            </div>
            <div>
              <span className="text-[var(--fg-muted)]">排除特征：</span>
              <span className="text-[var(--status-warn)]">{(result.meta.negated_features || []).join(',') || '无'}</span>
            </div>
          </div>
        </div>
      )}
    </div>
  )
}
