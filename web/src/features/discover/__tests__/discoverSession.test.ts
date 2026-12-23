import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  DISCOVER_SESSION_STORAGE_KEY,
  MAX_RECENT_FILTER_SNAPSHOTS,
  MAX_RESTORE_PAGES,
  clearDiscoverSession,
  hasMeaningfulDiscoverProgress,
  loadDiscoverSessionByFilterKey,
  loadLatestDiscoverSession,
  normalizeDiscoverSearch,
  resolveInitialDiscoverSearch,
  saveDiscoverSession,
} from '../discoverSession'

describe('discoverSession 轻量探索会话快照模块', () => {
  beforeEach(() => {
    window.sessionStorage.clear()
    clearDiscoverSession()
  })

  afterEach(() => {
    vi.restoreAllMocks()
    window.sessionStorage.clear()
    clearDiscoverSession()
  })

  it('规范化 query string、夹紧 loadedPages 上限并清洗非法 scrollY', () => {
    expect(normalizeDiscoverSearch('?source=douban&db_type=tvs')).toBe('source=douban&db_type=tvs')
    expect(normalizeDiscoverSearch('   ')).toBe('')

    const saved = saveDiscoverSession({
      search: '?source=douban&db_type=tvs',
      filterKey: 'douban|tvs:U::::true',
      filtersExpanded: true,
      loadedPages: 999,
      scrollY: -40,
      updatedAt: 1000,
    })

    expect(saved.search).toBe('source=douban&db_type=tvs')
    expect(saved.loadedPages).toBe(MAX_RESTORE_PAGES)
    expect(saved.scrollY).toBe(0)
    expect(loadLatestDiscoverSession()).toEqual(saved)
  })

  it('按 filterKey 维护最近 5 条快照映射，超出上限时淘汰最旧记录', () => {
    for (let i = 1; i <= MAX_RECENT_FILTER_SNAPSHOTS + 2; i += 1) {
      saveDiscoverSession({
        search: `source=tmdb&genre=${i}`,
        filterKey: `tmdb|movie:popularity.desc:${i}::::0:0:false:true`,
        filtersExpanded: i % 2 === 0,
        loadedPages: i,
        scrollY: i * 120,
        updatedAt: 1000 + i * 10,
      })
    }

    // 最旧的 1、2 条已被淘汰，3~7 条仍可精确命中
    expect(loadDiscoverSessionByFilterKey('tmdb|movie:popularity.desc:1::::0:0:false:true')).toBeNull()
    expect(loadDiscoverSessionByFilterKey('tmdb|movie:popularity.desc:2::::0:0:false:true')).toBeNull()

    const third = loadDiscoverSessionByFilterKey('tmdb|movie:popularity.desc:3::::0:0:false:true')
    expect(third).toMatchObject({
      search: 'source=tmdb&genre=3',
      filtersExpanded: false,
      loadedPages: 3,
      scrollY: 360,
    })

    const latest = loadLatestDiscoverSession()
    expect(latest?.filterKey).toBe('tmdb|movie:popularity.desc:7::::0:0:false:true')
  })

  it('resolveInitialDiscoverSearch 正确区分路径 A（无参自动恢复）与路径 B（以 URL 参数为准）', () => {
    // 默认空进度不触发路径 A 恢复
    saveDiscoverSession({
      search: '',
      filterKey: 'tmdb|movie:popularity.desc:::::0:0:false:true',
      filtersExpanded: false,
      loadedPages: 1,
      scrollY: 0,
    })
    expect(hasMeaningfulDiscoverProgress(loadLatestDiscoverSession())).toBe(false)
    expect(resolveInitialDiscoverSearch('')).toEqual({
      restoredFromLatest: false,
      effectiveSearch: '',
      latestSnapshot: null,
    })

    // 非空筛选或有翻页/滚动/展开进度时，无参 `/discover` 触发路径 A 恢复
    saveDiscoverSession({
      search: 'source=douban&db_genre=%E7%A7%91%E5%B9%BB',
      filterKey: 'douban|movies:U:科幻:::true',
      filtersExpanded: true,
      loadedPages: 3,
      scrollY: 960,
    })
    const pathA = resolveInitialDiscoverSearch('')
    expect(pathA.restoredFromLatest).toBe(true)
    expect(pathA.effectiveSearch).toBe('source=douban&db_genre=%E7%A7%91%E5%B9%BB')
    expect(pathA.latestSnapshot?.loadedPages).toBe(3)
    expect(pathA.latestSnapshot?.scrollY).toBe(960)

    // 带 query 参数访问时走路径 B，不被 latest 覆盖
    const pathB = resolveInitialDiscoverSearch('?source=tmdb&type=tv')
    expect(pathB.restoredFromLatest).toBe(false)
    expect(pathB.effectiveSearch).toBe('source=tmdb&type=tv')
    expect(pathB.latestSnapshot).toBeNull()
  })

  it('sessionStorage 不可用或抛异常（隐私模式）时自动回退内存存储而不崩溃', () => {
    const originalDescriptor = Object.getOwnPropertyDescriptor(window, 'sessionStorage')
    const getSpy = vi.fn(() => {
      throw new DOMException('Blocked', 'SecurityError')
    })
    const setSpy = vi.fn(() => {
      throw new DOMException('QuotaExceeded', 'QuotaExceededError')
    })

    Object.defineProperty(window, 'sessionStorage', {
      configurable: true,
      value: {
        getItem: getSpy,
        setItem: setSpy,
        removeItem: vi.fn(),
        clear: vi.fn(),
        key: vi.fn(),
        length: 0,
      },
    })

    try {
      const saved = saveDiscoverSession({
        search: 'source=anilist&ali_year=2025',
        filterKey: 'anilist|POPULARITY_DESC::::2025::',
        filtersExpanded: true,
        loadedPages: 2,
        scrollY: 720,
      })

      expect(setSpy).toHaveBeenCalled()
      expect(getSpy).toHaveBeenCalled()
      expect(loadLatestDiscoverSession()).toEqual(saved)
      expect(loadDiscoverSessionByFilterKey('anilist|POPULARITY_DESC::::2025::')).toEqual(saved)
    } finally {
      if (originalDescriptor) {
        Object.defineProperty(window, 'sessionStorage', originalDescriptor)
      }
    }
  })

  it('sessionStorage 被损坏的 JSON 污染时安全降级为空状态', () => {
    window.sessionStorage.setItem(DISCOVER_SESSION_STORAGE_KEY, '{broken-json')
    expect(loadLatestDiscoverSession()).toBeNull()
    expect(resolveInitialDiscoverSearch('').restoredFromLatest).toBe(false)
  })
})
