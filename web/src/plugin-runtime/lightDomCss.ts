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

export const TAILWIND_V4_LAYER_ORDER = '@layer properties, theme, base, components, utilities;'

function stripCssComments(css: string): string {
  let out = ''
  let i = 0
  let quote: string | null = null
  while (i < css.length) {
    const ch = css[i]
    if (ch === '\\' && i + 1 < css.length) {
      out += ch + css[i + 1]
      i += 2
      continue
    }
    if (quote) {
      out += ch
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
      if (ch === '\\' && i + 1 < n) {
        i += 2
        continue
      }
      if (quote) {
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
      if (ch === '\\' && i + 1 < n) {
        i += 2
        continue
      }
      if (quote) {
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
  const s = selector.replace(/\s+/g, ' ').trim()
  let out = ''
  let quote: string | null = null
  let bracketDepth = 0

  for (let i = 0; i < s.length; i += 1) {
    const ch = s[i]
    if (ch === '\\' && i + 1 < s.length) {
      out += ch + s[i + 1]
      i += 1
      continue
    }
    if (quote) {
      out += ch
      if (ch === quote) quote = null
      continue
    }
    if (ch === '"' || ch === "'") {
      quote = ch
      out += ch
      continue
    }
    if (ch === '[') {
      bracketDepth += 1
      out += ch
      continue
    }
    if (ch === ']') {
      if (bracketDepth > 0) bracketDepth -= 1
      out += ch
      continue
    }
    if (bracketDepth === 0 && (ch === ',' || ch === '>' || ch === '+' || ch === '~')) {
      if (out.endsWith(' ')) out = out.slice(0, -1)
      out += ch
      while (i + 1 < s.length && s[i + 1] === ' ') i += 1
      continue
    }
    if (bracketDepth === 0 && ch === ':' && s[i - 1] !== ':') {
      const rest = s.slice(i)
      const pseudoMatch = /^:(before|after|first-line|first-letter)(?![a-z0-9_-])/i.exec(rest)
      if (pseudoMatch) {
        out += `::${pseudoMatch[1].toLowerCase()}`
        i += pseudoMatch[0].length - 1
        continue
      }
    }
    out += ch
  }

  // 对未转义的简单属性选择器 [attr=val] 统一补齐双引号，对齐浏览器 CSSOM selectorText 序列化
  return out.replace(/(^|[^\\])\[([A-Za-z0-9_-]+)=([^"'\s\]]+)\]/g, '$1[$2="$3"]')
}

export function normalizeMediaKey(condition: string): string {
  return condition
    .replace(/^@media\s*/i, '')
    .replace(/\s+/g, ' ')
    .replace(/\s*([():,>=<])\s*/g, '$1')
    .trim()
    .toLowerCase()
    .replace(/\((width|height)>=([^()]+)\)/g, '(min-$1:$2)')
    .replace(/\((width|height)<=([^()]+)\)/g, '(max-$1:$2)')
    .replace(/\(([^()]+)<=(width|height)\)/g, '(min-$2:$1)')
    .replace(/\(([^()]+)>=(width|height)\)/g, '(max-$2:$1)')
}

export function isViewportMediaCondition(condition: string): boolean {
  const norm = normalizeMediaKey(condition)
  return /\b(?:min-|max-)?(?:width|height|aspect-ratio)\b|\borientation\b/.test(norm)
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
  const parsedStyleNodes = new Set<Element>()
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
      sheet.ownerNode.textContent
    ) {
      parsedStyleNodes.add(sheet.ownerNode as Element)
      if (!collectedFromCssom || sheet.ownerNode.textContent.includes('@layer')) {
        collectSelectorsFromCssText(sheet.ownerNode.textContent, selectors)
      }
    }
  }
  const inlineStyles = doc.querySelectorAll('style')
  inlineStyles.forEach(styleEl => {
    if (parsedStyleNodes.has(styleEl) || isPluginOwnedStyleNode(styleEl)) return
    if (styleEl.textContent) {
      collectSelectorsFromCssText(styleEl.textContent, selectors)
    }
  })
  return selectors
}

function filterRuleNodesForContext(
  nodes: ParsedCssNode[],
  hostSelectors: Set<string>,
  mediaKey: string,
): string[] {
  const kept: string[] = []
  for (const child of nodes) {
    if (child.body === null) continue
    const cp = child.prelude
    const cpLower = cp.toLowerCase()
    if (!cp.startsWith('@')) {
      const key = `${mediaKey ? `media:${mediaKey}` : 'base'}||${normalizeSelectorKey(cp)}`
      if (!hostSelectors.has(key)) {
        kept.push(child.raw)
      }
      continue
    }
    if (cpLower.startsWith('@supports')) {
      const innerKept = filterRuleNodesForContext(parseTopLevelCssNodes(child.body), hostSelectors, mediaKey)
      if (innerKept.length > 0) {
        kept.push(`${cp}{${innerKept.join('')}}`)
      }
      continue
    }
    if (cpLower.startsWith('@media')) {
      const mKey = normalizeMediaKey(cp)
      const combined = mediaKey ? `${mediaKey}&&${mKey}` : mKey
      const innerKept = filterRuleNodesForContext(parseTopLevelCssNodes(child.body), hostSelectors, combined)
      if (innerKept.length > 0) {
        kept.push(`${cp}{${innerKept.join('')}}`)
      }
      continue
    }
    if (cpLower.startsWith('@keyframes') || cpLower.startsWith('@property')) {
      const key = `at||${cp.replace(/\s+/g, ' ').trim()}`
      if (!hostSelectors.has(key)) {
        kept.push(child.raw)
      }
      continue
    }
    kept.push(child.raw)
  }
  return kept
}

/**
 * 将插件 CSS 按主站已有选择器去重，并拆分为：
 * - `baseCss`（含 `@layer properties, theme, base, components, utilities;` 层序声明与插件独有基础/交互规则，
 *   插入主站样式表之前，永不反转全局层优先级、永不覆盖主站响应式类）；
 * - `responsiveCss`（插件独有视口断点 `@media` 响应式规则，追加到 `<head>` 末尾以覆盖基础类）。
 */
export function splitAndDeduplicatePluginCss(cssText: string, hostSelectors: Set<string>): SplitPluginCssResult {
  const propertiesChunks: string[] = []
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
          propertiesChunks.push(node.raw)
          continue
        }
        processNodes(parseTopLevelCssNodes(node.body), layerName || null, mediaChain)
        continue
      }

      if (lower.startsWith('@media')) {
        const nextChain = [...mediaChain, p]
        const mKey = nextChain.map(normalizeMediaKey).join('&&')
        const keptInner = filterRuleNodesForContext(parseTopLevelCssNodes(node.body), hostSelectors, mKey)
        if (keptInner.length > 0) {
          const mediaBlock = `${p}{${keptInner.join('')}}`
          if (nextChain.some(isViewportMediaCondition)) {
            localResp.push(mediaBlock)
          } else {
            // 非视口断点媒体查询（如 @media(hover:hover) / prefers-reduced-motion）留在 base 层，
            // 避免被提升到 <head> 末尾后覆盖宿主 disabled:/focus-visible:/断点规则。
            localBase.push(mediaBlock)
          }
        }
        continue
      }

      if (lower.startsWith('@supports')) {
        const mKey = mediaChain.map(normalizeMediaKey).join('&&')
        const keptInner = filterRuleNodesForContext(parseTopLevelCssNodes(node.body), hostSelectors, mKey)
        if (keptInner.length > 0) {
          const supportsBlock = `${p}{${keptInner.join('')}}`
          if (mediaChain.some(isViewportMediaCondition)) {
            localResp.push(supportsBlock)
          } else {
            localBase.push(supportsBlock)
          }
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
  const orderedBase = [...propertiesChunks, ...baseChunks]
  return {
    baseCss: orderedBase.length > 0 ? [TAILWIND_V4_LAYER_ORDER, ...orderedBase].join('\n') : '',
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
