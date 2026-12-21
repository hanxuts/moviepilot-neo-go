/**
 * Light DOM（legacy_react）官方插件伴生样式去重与安全挂载工具：
 *
 * 根因防护：主站与插件同为 Tailwind v4 构建，均向 `@layer utilities` 输出工具类。
 * 若将插件完整 `style.css` 原样追加到主站样式表之后，插件的 `.hidden` / `.flex` / `.w-full`
 * 会以源顺序压倒主站 `AppShell` 与 `sdk.ui` 的响应式类（如 `hidden xl:flex`、`sm:hidden flex`）。
 *
 * 本模块在 Light DOM 挂载前对插件 CSS 做宿主选择器去重并分层插入：
 * 1. 已存在于主站样式表中的选择器直接跳过，彻底杜绝污染主站全局布局与响应式断点；
 * 2. 插件独有的基础工具类 / `@property` / `@keyframes` 插入主站样式表之前（base 层），
 *    确保永不覆写主站响应式规则；
 * 3. 插件独有的 `@media` 响应式工具类追加至 `<head>` 末尾（responsive 层），
 *    确保插件自身的 `w-full sm:w-[420px]` 等组合按断点正常生效。
 */

export interface SplitPluginCssResult {
  baseCss: string
  responsiveCss: string
}

interface ParsedCssNode {
  prelude: string
  body: string | null // null 表示无花括号语句（如 @import / @layer foo;）
  raw: string
}

function stripCssComments(css: string): string {
  let out = ''
  let i = 0
  let quote: string | null = null
  while (i < css.length) {
    const ch = css[i]
    if (quote) {
      out += ch
      if (ch === '\\' && i + 1 < css.length) {
        out += css[i + 1]
        i += 2
        continue
      }
      if (ch === quote) quote = null
      i += 1
      continue
    }
    if (ch === '"' || ch === "'") {
      quote = ch
      out += ch
      i += 1
      continue
    }
    if (ch === '/' && css[i + 1] === '*') {
      const end = css.indexOf('*/', i + 2)
      if (end < 0) break
      i = end + 2
      continue
    }
    out += ch
    i += 1
  }
  return out
}

function parseTopLevelCssNodes(css: string): ParsedCssNode[] {
  const clean = stripCssComments(css)
  const nodes: ParsedCssNode[] = []
  let i = 0
  const n = clean.length

  while (i < n) {
    while (i < n && /\s/.test(clean[i])) i += 1
    if (i >= n) break

    const start = i
    let quote: string | null = null
    let braceStart = -1
    let semiPos = -1

    while (i < n) {
      const ch = clean[i]
      if (quote) {
        if (ch === '\\' && i + 1 < n) {
          i += 2
          continue
        }
        if (ch === quote) quote = null
        i += 1
        continue
      }
      if (ch === '"' || ch === "'") {
        quote = ch
        i += 1
        continue
      }
      if (ch === '{') {
        braceStart = i
        break
      }
      if (ch === ';') {
        semiPos = i
        break
      }
      i += 1
    }

    if (semiPos >= 0) {
      const stmt = clean.slice(start, semiPos + 1).trim()
      if (stmt) {
        nodes.push({ prelude: stmt.slice(0, -1).trim(), body: null, raw: stmt })
      }
      i = semiPos + 1
      continue
    }

    if (braceStart < 0) {
      break
    }

    const prelude = clean.slice(start, braceStart).trim()
    let depth = 0
    quote = null
    i = braceStart
    while (i < n) {
      const ch = clean[i]
      if (quote) {
        if (ch === '\\' && i + 1 < n) {
          i += 2
          continue
        }
        if (ch === quote) quote = null
        i += 1
        continue
      }
      if (ch === '"' || ch === "'") {
        quote = ch
        i += 1
        continue
      }
      if (ch === '{') {
        depth += 1
      } else if (ch === '}') {
        depth -= 1
        if (depth === 0) {
          const body = clean.slice(braceStart + 1, i)
          const raw = clean.slice(start, i + 1).trim()
          nodes.push({ prelude, body, raw })
          i += 1
          break
        }
      }
      i += 1
    }
  }

  return nodes
}

export function normalizeSelectorKey(selector: string): string {
  return selector
    .replace(/\s+/g, ' ')
    .replace(/\s*,\s*/g, ',')
    .trim()
}

export function normalizeMediaKey(condition: string): string {
  return condition
    .replace(/^@media\s*/i, '')
    .replace(/\s+/g, ' ')
    .replace(/\s*([():,>=<])\s*/g, '$1')
    .trim()
    .toLowerCase()
}

function collectSelectorsFromCssText(cssText: string, out: Set<string>, mediaKey = ''): void {
  const nodes = parseTopLevelCssNodes(cssText)
  for (const node of nodes) {
    if (node.body === null) continue
    const p = node.prelude
    const lower = p.toLowerCase()
    if (lower.startsWith('@layer')) {
      collectSelectorsFromCssText(node.body, out, mediaKey)
    } else if (lower.startsWith('@media')) {
      const mKey = normalizeMediaKey(p)
      const combined = mediaKey ? `${mediaKey}&&${mKey}` : mKey
      collectSelectorsFromCssText(node.body, out, combined)
    } else if (lower.startsWith('@supports')) {
      collectSelectorsFromCssText(node.body, out, mediaKey)
    } else if (lower.startsWith('@keyframes') || lower.startsWith('@property')) {
      out.add(`at||${p.replace(/\s+/g, ' ').trim()}`)
    } else if (!p.startsWith('@')) {
      const selKey = normalizeSelectorKey(p)
      out.add(`${mediaKey ? `media:${mediaKey}` : 'base'}||${selKey}`)
    }
  }
}

function collectSelectorsFromCssRuleList(rules: CSSRuleList, out: Set<string>, mediaKey = ''): void {
  for (let i = 0; i < rules.length; i += 1) {
    const rule = rules[i]
    const anyRule = rule as unknown as {
      selectorText?: string
      cssRules?: CSSRuleList
      conditionText?: string
      media?: MediaList
      name?: string
      cssText?: string
    }
    if (typeof anyRule.selectorText === 'string' && anyRule.selectorText.trim()) {
      const selKey = normalizeSelectorKey(anyRule.selectorText)
      out.add(`${mediaKey ? `media:${mediaKey}` : 'base'}||${selKey}`)
      continue
    }
    const cssText = typeof anyRule.cssText === 'string' ? anyRule.cssText.trim() : ''
    const lowerText = cssText.toLowerCase()
    if (lowerText.startsWith('@keyframes') || lowerText.startsWith('@property')) {
      const braceIdx = cssText.indexOf('{')
      const prelude = (braceIdx >= 0 ? cssText.slice(0, braceIdx) : cssText).replace(/\s+/g, ' ').trim()
      if (prelude) out.add(`at||${prelude}`)
      continue
    }
    if (anyRule.cssRules) {
      let nextMedia = mediaKey
      if (lowerText.startsWith('@media')) {
        const cond = anyRule.conditionText || anyRule.media?.mediaText || ''
        if (cond) {
          const mKey = normalizeMediaKey(cond)
          nextMedia = mediaKey ? `${mediaKey}&&${mKey}` : mKey
        }
      }
      collectSelectorsFromCssRuleList(anyRule.cssRules, out, nextMedia)
    }
  }
}

function isPluginOwnedStyleNode(node: Element | ProcessingInstruction | null): boolean {
  if (!node || !('hasAttribute' in node)) return false
  return node.hasAttribute('data-mp-plugin-css') || node.hasAttribute('data-mp-plugin-inline-css')
}

/**
 * 收集当前页面主站样式表中已存在的所有选择器与媒体查询键（自动跳过插件注入节点与跨域不可读样式表）。
 */
export function collectHostCssSelectors(doc: Document = document): Set<string> {
  const selectors = new Set<string>()
  const sheets = doc.styleSheets
  for (let i = 0; i < sheets.length; i += 1) {
    const sheet = sheets[i]
    if (isPluginOwnedStyleNode(sheet.ownerNode)) continue
    let collectedFromCssom = false
    try {
      if (sheet.cssRules && sheet.cssRules.length > 0) {
        collectSelectorsFromCssRuleList(sheet.cssRules, selectors)
        collectedFromCssom = true
      }
    } catch {
      // 跨域样式表不允许读取 cssRules，安全跳过
    }
    // 兼容 jsdom 等部分 CSSOM 实现跳过 @layer 块的场景：直接补充解析内联 <style> 源码
    if (
      sheet.ownerNode &&
      'tagName' in sheet.ownerNode &&
      sheet.ownerNode.tagName === 'STYLE' &&
      sheet.ownerNode.textContent &&
      (!collectedFromCssom || sheet.ownerNode.textContent.includes('@layer'))
    ) {
      collectSelectorsFromCssText(sheet.ownerNode.textContent, selectors)
    }
  }
  return selectors
}

/**
 * 将插件 CSS 按主站已有选择器去重，并拆分为：
 * - `baseCss`（应插入主站样式表之前，永不覆盖主站响应式类）；
 * - `responsiveCss`（插件独有 `@media` 响应式规则，追加到 `<head>` 末尾以覆盖基础类）。
 */
export function splitAndDeduplicatePluginCss(cssText: string, hostSelectors: Set<string>): SplitPluginCssResult {
  const baseChunks: string[] = []
  const responsiveChunks: string[] = []

  const processNodes = (
    nodes: ParsedCssNode[],
    wrapLayer: string | null,
    mediaChain: string[],
  ): void => {
    const localBase: string[] = []
    const localResp: string[] = []

    for (const node of nodes) {
      if (node.body === null) continue
      const p = node.prelude
      const lower = p.toLowerCase()

      if (lower.startsWith('@layer')) {
        const layerName = p.slice('@layer'.length).trim()
        if (layerName === 'properties') {
          localBase.push(node.raw)
          continue
        }
        processNodes(parseTopLevelCssNodes(node.body), layerName || null, mediaChain)
        continue
      }

      if (lower.startsWith('@media')) {
        const nextChain = [...mediaChain, p]
        const inner = parseTopLevelCssNodes(node.body)
        const keptInner: string[] = []
        const mKey = nextChain.map(normalizeMediaKey).join('&&')
        for (const child of inner) {
          if (child.body === null) continue
          const cp = child.prelude
          if (!cp.startsWith('@')) {
            const key = `media:${mKey}||${normalizeSelectorKey(cp)}`
            if (!hostSelectors.has(key)) {
              keptInner.push(child.raw)
            }
          } else {
            // 嵌套 @supports / @media 等保守保留（仅在确实未命中宿主时常见）
            keptInner.push(child.raw)
          }
        }
        if (keptInner.length > 0) {
          const mediaBlock = `${p}{${keptInner.join('')}}`
          localResp.push(mediaBlock)
        }
        continue
      }

      if (lower.startsWith('@supports')) {
        if (mediaChain.length > 0) {
          localResp.push(node.raw)
        } else {
          localBase.push(node.raw)
        }
        continue
      }

      if (lower.startsWith('@keyframes') || lower.startsWith('@property')) {
        const key = `at||${p.replace(/\s+/g, ' ').trim()}`
        if (!hostSelectors.has(key)) {
          localBase.push(node.raw)
        }
        continue
      }

      if (!p.startsWith('@')) {
        const key = `base||${normalizeSelectorKey(p)}`
        if (!hostSelectors.has(key)) {
          localBase.push(node.raw)
        }
      }
    }

    if (localBase.length > 0) {
      const joined = localBase.join('')
      baseChunks.push(wrapLayer ? `@layer ${wrapLayer}{${joined}}` : joined)
    }
    if (localResp.length > 0) {
      const joined = localResp.join('')
      responsiveChunks.push(wrapLayer ? `@layer ${wrapLayer}{${joined}}` : joined)
    }
  }

  processNodes(parseTopLevelCssNodes(cssText), null, [])
  return {
    baseCss: baseChunks.join('\n'),
    responsiveCss: responsiveChunks.join('\n'),
  }
}

/**
 * 查找 `<head>` 中首个主站样式表节点（跳过插件自身注入节点），供基础插件样式前插定位。
 */
export function findFirstHostStyleElement(head: HTMLHeadElement): Element | null {
  for (let i = 0; i < head.children.length; i += 1) {
    const child = head.children[i]
    if (isPluginOwnedStyleNode(child)) continue
    if (child.tagName === 'STYLE') return child
    if (child.tagName === 'LINK' && child.getAttribute('rel')?.toLowerCase() === 'stylesheet') {
      return child
    }
  }
  return null
}

/**
 * 安全清理指定插件的旧版内联 `<style data-mp-plugin-inline-css>`（禁止向 querySelector 拼接未转义 pluginId）。
 */
export function removeInlinePluginStyles(pluginId: string, doc: Document = document): void {
  const nodes = doc.head.querySelectorAll('style[data-mp-plugin-inline-css]')
  nodes.forEach(el => {
    if (el.getAttribute('data-mp-plugin-inline-css') === pluginId) {
      el.remove()
    }
  })
}
