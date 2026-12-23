import { describe, expect, it } from 'vitest'
import { validateCategoryName } from './CategoryYamlEditor'
import { normalizeSubscribeCategoryRule, serializeSubscribeCategoryRule } from './settingsTypes'

describe('Issue #270: nested category name validation and preservation', () => {
  it('accepts single-level and valid nested slash category paths', () => {
    const valid = [
      '华语电影',
      '电影/华语电影',
      '剧集/华语剧集',
      '动漫/日韩动漫',
      '剧集/亚洲/华语剧集',
      'Movies/Sci-Fi (CN)/4K HDR/Remux',
    ]
    for (const name of valid) {
      expect(validateCategoryName(name), `should allow ${name}`).toBeNull()
    }
  })

  it('rejects traversal, empty segments, backslash, control chars, and excessive depth', () => {
    const invalid = [
      '',
      '   ',
      '/电影/华语',
      '电影/华语/',
      '电影//华语',
      '电影/ /华语',
      '电影 /华语',
      '电影/ 华语',
      '电影\\华语',
      '../电影',
      '电影/../剧集',
      './电影',
      '电影/.',
      '电影/..',
      '...',
      '电影/...',
      '电影\u0000/华语',
      'C:/电影',
      '电影:测试',
      'a/b/c/d/e',
    ]
    for (const name of invalid) {
      expect(validateCategoryName(name), `should reject ${JSON.stringify(name)}`).not.toBeNull()
    }
  })

  it('preserves nested slash categories in subscribe category rules without splitting on /', () => {
    const fromArray = normalizeSubscribeCategoryRule({
      type: '电视剧',
      categories: ['剧集/华语剧集', '动漫/日韩动漫'],
    })
    expect(fromArray.categories).toEqual(['剧集/华语剧集', '动漫/日韩动漫'])

    const fromLegacyString = normalizeSubscribeCategoryRule({
      type: '电影',
      category: '电影/华语电影,电影/外语电影',
    })
    expect(fromLegacyString.categories).toEqual(['电影/华语电影', '电影/外语电影'])

    const serialized = serializeSubscribeCategoryRule(fromLegacyString)
    expect(serialized.categories).toEqual(['电影/华语电影', '电影/外语电影'])
  })
})
