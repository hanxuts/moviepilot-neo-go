import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { TooltipProvider } from '@/design-system'
import { api } from '@/lib/api/client'
import { CategoryYamlEditor } from './CategoryYamlEditor'
import { FilterRuleGroupModal, buildFilterCategoryOptions } from './FilterRuleModals'
import {
  L3_FEATURE_CATALOG,
  RESOLUTION_OPTIONS,
  CODEC_OPTIONS,
  SOURCE_OPTION_ITEMS,
  normalizeCodecValue,
  normalizeResolutionValue,
  normalizeSourceValue,
  type StructuredFilterProfile,
} from './settingsTypes'

afterEach(() => {
  cleanup()
})

function renderRuleModal(
  initial: StructuredFilterProfile,
  onSave = vi.fn(),
  onOpenChange = vi.fn(),
  categoryOptionsByType?: Partial<Record<'电影' | '电视剧', string[]>>,
) {
  return {
    onSave,
    onOpenChange,
    ...render(
      <TooltipProvider delayDuration={0}>
        <FilterRuleGroupModal
          open
          isNew={false}
          initial={initial}
          categoryOptionsByType={categoryOptionsByType}
          onOpenChange={onOpenChange}
          onSave={onSave}
        />
      </TooltipProvider>,
    ),
  }
}

describe('FilterRuleGroupModal source case-insensitive chip toggle (Issue #244)', () => {
  it('normalizes source case and aliases consistently', () => {
    expect(normalizeSourceValue('REMUX')).toBe('Remux')
    expect(normalizeSourceValue('Remux')).toBe('Remux')
    expect(normalizeSourceValue('remux')).toBe('Remux')
    expect(normalizeSourceValue('WEBDL')).toBe('WEB-DL')
    expect(normalizeSourceValue('BLURAY')).toBe('BluRay')
    expect(normalizeSourceValue('BDRip')).toBe('BDRIP')
    expect(normalizeSourceValue('pure_webdl')).toBe('PUREWEBDL')
  })

  it('highlights and toggles REMUX cleanly when stored as uppercase REMUX in L1 and L2', () => {
    const profile: StructuredFilterProfile = {
      name: '示例规则组',
      enabled: true,
      media_type: '电影',
      l1: {
        blocked_sources: ['REMUX', 'CAM'],
      },
      l2_tiers: [
        {
          name: '1080p 档',
          resolutions: ['1080p'],
          sources: ['REMUX', 'BDRIP'],
          video_codecs: [],
          dynamic_ranges: [],
        },
      ],
      l3_weights: [],
      upgrade_min_delta: 20,
    }

    const { onSave } = renderRuleModal(profile)

    // 1. L1 中已存 'REMUX' 时按钮必须立即高亮（aria-pressed=true），点击一次干净取消选中
    const l1RemuxBtn = screen.getByRole('button', { name: 'REMUX' })
    expect(l1RemuxBtn).toHaveAttribute('aria-pressed', 'true')
    fireEvent.click(l1RemuxBtn)
    expect(l1RemuxBtn).toHaveAttribute('aria-pressed', 'false')

    // 2. 切到 L2 品质分档，已存 'REMUX' 与 'BDRIP' 均必须正确高亮，点击可干净取消并可重新选中且无重复
    fireEvent.click(screen.getByRole('tab', { name: /品质分档/ }))
    const l2RemuxBtn = screen.getByRole('button', { name: 'REMUX' })
    const l2BdripBtn = screen.getByRole('button', { name: 'BDRip 蓝光压制' })
    expect(l2RemuxBtn).toHaveAttribute('aria-pressed', 'true')
    expect(l2BdripBtn).toHaveAttribute('aria-pressed', 'true')

    // 取消选中 REMUX
    fireEvent.click(l2RemuxBtn)
    expect(l2RemuxBtn).toHaveAttribute('aria-pressed', 'false')

    // 再次点击重新选中 REMUX，并保存验证无重复项
    fireEvent.click(l2RemuxBtn)
    expect(l2RemuxBtn).toHaveAttribute('aria-pressed', 'true')

    fireEvent.click(screen.getByRole('button', { name: /保存/ }))
    expect(onSave).toHaveBeenCalledTimes(1)
    const saved = onSave.mock.calls[0][0] as StructuredFilterProfile
    expect(saved.l1.blocked_sources).toEqual(['CAM'])
    expect(saved.l2_tiers[0].sources).toEqual(['BDRIP', 'Remux'])
  })

  it('deduplicates mixed-case REMUX/Remux stored values and does not trigger unsaved prompt on immediate close', () => {
    const profile: StructuredFilterProfile = {
      name: '存量混合大小写组',
      enabled: true,
      media_type: '电影',
      l1: { blocked_sources: [] },
      l2_tiers: [
        {
          name: 'T1',
          resolutions: ['2160p'],
          sources: ['REMUX', 'Remux'],
          video_codecs: [],
          dynamic_ranges: [],
        },
      ],
      l3_weights: [],
      upgrade_min_delta: 20,
    }

    const { onOpenChange } = renderRuleModal(profile)
    fireEvent.click(screen.getByRole('tab', { name: /品质分档/ }))

    const l2RemuxBtn = screen.getByRole('button', { name: 'REMUX' })
    expect(l2RemuxBtn).toHaveAttribute('aria-pressed', 'true')

    // 未改动任何选项直接取消关闭，不应触发未保存拦截
    fireEvent.click(screen.getByRole('button', { name: '取消' }))
    expect(onOpenChange).toHaveBeenCalledWith(false)
  })
})

describe('FilterRuleGroupModal Batch 2 alignment (Issue #245)', () => {
  it('distinguishes DVD disc from DVDRip, normalizes ENCODE/HDDVD/TVRip/HDRip, and aligns 1440p/VP9/labels', () => {
    expect(normalizeSourceValue('DVD')).toBe('DVD')
    expect(normalizeSourceValue('DVD5')).toBe('DVD')
    expect(normalizeSourceValue('DVD9')).toBe('DVD')
    expect(normalizeSourceValue('VIDEO_TS')).toBe('DVD')
    expect(normalizeSourceValue('DVDRIP')).toBe('DVDRip')
    expect(normalizeSourceValue('DVD-RIP')).toBe('DVDRip')
    expect(normalizeSourceValue('VCD')).toBe('DVDRip')
    expect(normalizeSourceValue('SVCD')).toBe('DVDRip')
    expect(normalizeSourceValue('ENCODE')).toBe('ENCODE')
    expect(normalizeSourceValue('hddvd')).toBe('HDDVD')
    expect(normalizeSourceValue('tvrip')).toBe('TVRip')
    expect(normalizeSourceValue('hdrip')).toBe('HDRip')

    expect(normalizeResolutionValue('1440P')).toBe('1440p')
    expect(normalizeResolutionValue('4K')).toBe('2160p')
    expect(normalizeCodecValue('h265')).toBe('HEVC')
    expect(normalizeCodecValue('vp9')).toBe('VP9')

    expect(RESOLUTION_OPTIONS).toContain('1440p')
    expect(CODEC_OPTIONS).toContain('VP9')
    expect(SOURCE_OPTION_ITEMS).toEqual(
      expect.arrayContaining([
        { value: 'DVD', label: 'DVD 原盘' },
        { value: 'DVDRip', label: 'DVDRip 压制' },
        { value: 'ENCODE', label: '蓝光压制 (ENCODE)' },
        { value: 'HDDVD', label: 'HD DVD' },
        { value: 'TVRip', label: 'TVRip' },
        { value: 'HDRip', label: 'HDRip' },
        { value: 'CAM', label: 'CAM / TS / SCR 枪版' },
      ]),
    )
    const webdlFeature = L3_FEATURE_CATALOG.find(item => item.value === 'webdl')
    expect(webdlFeature?.label).toBe('WEB-DL 流媒体')

    const profile: StructuredFilterProfile = {
      name: 'Issue245对齐验证',
      enabled: true,
      media_type: '电影',
      l1: {
        blocked_resolutions: ['1440P'],
        blocked_sources: ['DVD5', 'VCD', 'TS'],
      },
      l2_tiers: [
        {
          name: '压制与多源档',
          resolutions: ['1440p'],
          sources: ['ENCODE', 'HDDVD', 'TVRIP', 'HDRIP'],
          video_codecs: ['vp9'],
          dynamic_ranges: [],
        },
      ],
      l3_weights: [],
      upgrade_min_delta: 20,
    }

    const { onSave } = renderRuleModal(profile)
    expect(screen.getByRole('button', { name: '1440p' })).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByRole('button', { name: 'DVD 原盘' })).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByRole('button', { name: 'DVDRip 压制' })).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByRole('button', { name: 'CAM / TS / SCR 枪版' })).toHaveAttribute('aria-pressed', 'true')

    fireEvent.click(screen.getByRole('tab', { name: /品质分档/ }))
    expect(screen.getByRole('button', { name: '1440p' })).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByRole('button', { name: '蓝光压制 (ENCODE)' })).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByRole('button', { name: 'HD DVD' })).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByRole('button', { name: 'TVRip' })).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByRole('button', { name: 'HDRip' })).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByRole('button', { name: 'VP9' })).toHaveAttribute('aria-pressed', 'true')

    fireEvent.click(screen.getByRole('button', { name: /保存/ }))
    expect(onSave).toHaveBeenCalledTimes(1)
    const saved = onSave.mock.calls[0][0] as StructuredFilterProfile
    expect(saved.l1.blocked_resolutions).toEqual(['1440p'])
    expect(saved.l1.blocked_sources).toEqual(['DVD', 'DVDRip', 'CAM'])
    expect(saved.l2_tiers[0].sources).toEqual(['ENCODE', 'HDDVD', 'TVRip', 'HDRip'])
    expect(saved.l2_tiers[0].video_codecs).toEqual(['VP9'])
  })
})

describe('FilterRuleGroupModal dynamic nested slash categories (Issue #270 AC-3.2)', () => {
  it('merges dynamic category.yaml options first, preserves selected custom categories, and deduplicates presets', () => {
    const tvMerged = buildFilterCategoryOptions(
      '电视剧',
      { 电视剧: ['剧集/华语剧集', '动漫/日韩动漫', '国产剧'] },
      ['剧集/欧美剧集', '剧集/华语剧集'],
    )
    expect(tvMerged.slice(0, 4)).toEqual(['剧集/华语剧集', '动漫/日韩动漫', '国产剧', '剧集/欧美剧集'])
    expect(tvMerged.filter(c => c === '国产剧')).toHaveLength(1)

    const allMerged = buildFilterCategoryOptions(
      '',
      { 电影: ['电影/华语电影'], 电视剧: ['剧集/华语剧集'] },
      ['动漫/自定义番剧'],
    )
    expect(allMerged.slice(0, 3)).toEqual(['电影/华语电影', '剧集/华语剧集', '动漫/自定义番剧'])
  })

  it('renders dynamic nested categories for TV/Movie/All and toggles them without splitting on slash', () => {
    const dynamicCats = {
      电影: ['电影/华语电影', '电影/外语电影'],
      电视剧: ['剧集/华语剧集', '剧集/欧美剧集', '动漫/日韩动漫'],
    }
    const tvProfile: StructuredFilterProfile = {
      name: '新建剧集规则组',
      enabled: true,
      media_type: '电视剧',
      category: '',
      l1: {},
      l2_tiers: [],
      l3_weights: [],
      upgrade_min_delta: 20,
    }

    const { onSave } = renderRuleModal(tvProfile, vi.fn(), vi.fn(), dynamicCats)
    const cnDramaChip = screen.getByRole('button', { name: '剧集/华语剧集' })
    const animeChip = screen.getByRole('button', { name: '动漫/日韩动漫' })
    expect(cnDramaChip).toHaveAttribute('aria-pressed', 'false')
    expect(animeChip).toHaveAttribute('aria-pressed', 'false')

    fireEvent.click(cnDramaChip)
    fireEvent.click(animeChip)
    expect(cnDramaChip).toHaveAttribute('aria-pressed', 'true')
    expect(animeChip).toHaveAttribute('aria-pressed', 'true')

    fireEvent.click(screen.getByRole('button', { name: /保存/ }))
    expect(onSave).toHaveBeenCalledTimes(1)
    const saved = onSave.mock.calls[0][0] as StructuredFilterProfile
    expect(saved.category).toBe('剧集/华语剧集,动漫/日韩动漫')

    // 电影类型同样完整渲染并可勾选含 '/' 多级分类
    cleanup()
    const movieProfile: StructuredFilterProfile = {
      name: '新建电影规则组',
      enabled: true,
      media_type: '电影',
      category: '',
      l1: {},
      l2_tiers: [],
      l3_weights: [],
      upgrade_min_delta: 20,
    }
    const { onSave: onSaveMovie } = renderRuleModal(movieProfile, vi.fn(), vi.fn(), dynamicCats)
    const cnMovieChip = screen.getByRole('button', { name: '电影/华语电影' })
    expect(cnMovieChip).toHaveAttribute('aria-pressed', 'false')
    fireEvent.click(cnMovieChip)
    expect(cnMovieChip).toHaveAttribute('aria-pressed', 'true')
    fireEvent.click(screen.getByRole('button', { name: /保存/ }))
    expect((onSaveMovie.mock.calls[0][0] as StructuredFilterProfile).category).toBe('电影/华语电影')
  })

  it('rehydrates pre-saved nested slash categories, keeps them selected, and saves updated selection cleanly', () => {
    const profile: StructuredFilterProfile = {
      name: '预存多级分类规则组',
      enabled: true,
      media_type: '电视剧',
      category: '剧集/华语剧集,剧集/欧美剧集',
      l1: {},
      l2_tiers: [],
      l3_weights: [],
      upgrade_min_delta: 20,
    }

    // 即使不传动态配置（或动态配置尚未包含旧预存项），已选多级分类芯片仍必须完整渲染并处于选中态
    const { onSave } = renderRuleModal(profile, vi.fn(), vi.fn(), {
      电视剧: ['剧集/华语剧集', '动漫/日韩动漫'],
    })

    const cnChip = screen.getByRole('button', { name: '剧集/华语剧集' })
    const usChip = screen.getByRole('button', { name: '剧集/欧美剧集' })
    const animeChip = screen.getByRole('button', { name: '动漫/日韩动漫' })

    expect(cnChip).toHaveAttribute('aria-pressed', 'true')
    expect(usChip).toHaveAttribute('aria-pressed', 'true')
    expect(animeChip).toHaveAttribute('aria-pressed', 'false')
    // 绝不可被 '/' 拆裂为独立「剧集」按钮
    expect(screen.queryByRole('button', { name: '剧集' })).toBeNull()

    // 取消勾选「剧集/欧美剧集」，勾选「动漫/日韩动漫」
    fireEvent.click(usChip)
    fireEvent.click(animeChip)
    expect(cnChip).toHaveAttribute('aria-pressed', 'true')
    expect(usChip).toHaveAttribute('aria-pressed', 'false')
    expect(animeChip).toHaveAttribute('aria-pressed', 'true')

    fireEvent.click(screen.getByRole('button', { name: /保存/ }))
    expect(onSave).toHaveBeenCalledTimes(1)
    const saved = onSave.mock.calls[0][0] as StructuredFilterProfile
    expect(saved.category).toBe('剧集/华语剧集,动漫/日韩动漫')
  })

  it('renders combined dynamic nested categories when media_type is empty (全部媒体)', () => {
    const profile: StructuredFilterProfile = {
      name: '跨媒体多级分类规则组',
      enabled: true,
      media_type: '',
      category: '电影/华语电影,剧集/华语剧集',
      l1: {},
      l2_tiers: [],
      l3_weights: [],
      upgrade_min_delta: 20,
    }
    const { onSave } = renderRuleModal(profile, vi.fn(), vi.fn(), {
      电影: ['电影/华语电影'],
      电视剧: ['剧集/华语剧集'],
    })

    const movieChip = screen.getByRole('button', { name: '电影/华语电影' })
    const tvChip = screen.getByRole('button', { name: '剧集/华语剧集' })
    expect(movieChip).toHaveAttribute('aria-pressed', 'true')
    expect(tvChip).toHaveAttribute('aria-pressed', 'true')

    fireEvent.click(movieChip)
    fireEvent.click(screen.getByRole('button', { name: /保存/ }))
    expect((onSave.mock.calls[0][0] as StructuredFilterProfile).category).toBe('剧集/华语剧集')
  })

  it('invalidates media category config query cache immediately after CategoryYamlEditor saves', async () => {
    const queryClient = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    })
    const invalidateSpy = vi.spyOn(queryClient, 'invalidateQueries')
    const getSpy = vi.spyOn(api, 'get').mockResolvedValue({
      data: { content: 'tv:\n  剧集/华语剧集:\n    origin_country: CN\n' },
    } as never)
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({
      success: true,
      message: 'ok',
    } as never)

    try {
      render(
        <QueryClientProvider client={queryClient}>
          <CategoryYamlEditor />
        </QueryClientProvider>,
      )

      await waitFor(() => {
        expect(screen.getByText('剧集/华语剧集')).toBeTruthy()
      })

      fireEvent.click(screen.getByRole('button', { name: /保存分类/ }))

      await waitFor(() => {
        expect(putSpy).toHaveBeenCalledWith('media/category/config/raw', expect.any(Object))
        expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['media', 'category', 'config'] })
        expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: ['media', 'category', 'raw'] })
      })
    } finally {
      getSpy.mockRestore()
      putSpy.mockRestore()
      invalidateSpy.mockRestore()
      queryClient.clear()
    }
  })
})
