import { describe, expect, it } from 'vitest'
import {
  resolveRecognizeDialectBadge,
  resolveRecognizeModelBadge,
  resolveRecognizeTypeBadge,
} from './recognizeMetaDisplay'

describe('recognizeMetaDisplay', () => {
  it('区分纯 NeoLex v2、NeoLex+TSLM 核验、协同融合与外置 TSLM 主导四种模型标识', () => {
    const pureLex = resolveRecognizeModelBadge({ source_engine: 'neolex_v2' }, 'ingest_and_fallback')
    expect(pureLex?.label).toBe('模型: NeoLex v2')
    expect(pureLex?.tone).toBe('neutral')
    expect(pureLex?.tooltip).toContain('低置信兜底模式')

    const verified = resolveRecognizeModelBadge(
      {
        source_engine: 'neolex_v2',
        ext_model_used: true,
        ext_model_applied: false,
        ext_model_protocol: 'tslm_v2',
        ext_model_hash: '3a6ebf2e515a',
      },
      'ingest_and_fallback',
    )
    expect(verified?.label).toBe('模型: NeoLex + TSLM v2 核验')
    expect(verified?.tone).toBe('ok')
    expect(verified?.tooltip).toContain('3a6ebf2e515a')

    const hybrid = resolveRecognizeModelBadge(
      {
        source_engine: 'hybrid',
        ext_model_used: true,
        ext_model_applied: true,
        ext_model_protocol: 'tslm_v2',
      },
      'ingest_and_fallback',
    )
    expect(hybrid?.label).toBe('模型: NeoLex + TSLM v2')
    expect(hybrid?.tone).toBe('accent')

    const preferModel = resolveRecognizeModelBadge({
      source_engine: 'tslm_v2',
      ext_model_used: true,
      ext_model_applied: true,
      ext_model_protocol: 'tslm_v2',
    })
    expect(preferModel?.label).toBe('模型: TSLM v2')
    expect(preferModel?.tone).toBe('accent')
  })

  it('将内部词法方言枚举映射为易懂的中文命名格式标签', () => {
    expect(resolveRecognizeDialectBadge('anime')?.label).toBe('动漫组格式')
    expect(resolveRecognizeDialectBadge('scene')?.label).toBe('PT/0day 格式')
    expect(resolveRecognizeDialectBadge('domestic')?.label).toBe('华语剧综格式')
    expect(resolveRecognizeDialectBadge('archive')?.label).toBe('归档目录格式')
    expect(resolveRecognizeDialectBadge('unknown')).toBeNull()
    expect(resolveRecognizeDialectBadge('')).toBeNull()
  })

  it('在合集无单集号词法初判未知时优先采用元数据消歧类型，避免渲染误导性高亮未知标签', () => {
    // 词法初判未知，但 TMDB 已消歧为电视剧（如 [VCB-Studio] 2.5次元的诱惑 ... BDRip [Fin]）
    const resolvedByMedia = resolveRecognizeTypeBadge('未知', '电视剧')
    expect(resolvedByMedia?.label).toBe('电视剧')
    expect(resolvedByMedia?.tone).toBe('accent')

    // 词法本身已确认为电影
    const lexMovie = resolveRecognizeTypeBadge('电影', undefined)
    expect(lexMovie?.label).toBe('电影')
    expect(lexMovie?.tone).toBe('accent')

    // 词法与元数据均未知时降级为低噪中性灰「未定类型」
    const trulyUnknown = resolveRecognizeTypeBadge('未知', undefined)
    expect(trulyUnknown?.label).toBe('未定类型')
    expect(trulyUnknown?.tone).toBe('neutral')
  })
})
