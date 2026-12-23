import type { ComponentType } from 'react'
import { BarChart3, CalendarCheck, Cloud, Film, ListVideo, Puzzle, Sparkles, Subtitles, Tv, Workflow } from 'lucide-react'

export interface NavItem {
  to: string
  label: string
  icon: ComponentType<{ className?: string }>
  exact?: boolean
  matchPrefixes?: string[]
  adminOnly?: boolean
  key?: string
}

export interface NavGroup {
  id: string
  label?: string
  items: NavItem[]
}

// Permissions and running/enabled state are filtered by GET plugin/nav.
export interface PluginNavEntry {
  plugin_id: string
  nav_key: string
  title: string
  icon: string
  section: string
  order: number
}

export interface SidebarPreferences {
  enabledPluginNavKeys: string[]
  hiddenSidebarItemIds: string[]
  sidebarGroupOrder: string[]
  sidebarItemOrder: Record<string, string[]>
}

const PLUGIN_ICONS: Record<string, NavItem['icon']> = {
  'list-video': ListVideo,
  subtitles: Subtitles,
  cloud: Cloud,
  workflow: Workflow,
  puzzle: Puzzle,
  sparkles: Sparkles,
  film: Film,
  'bar-chart-3': BarChart3,
  'calendar-check': CalendarCheck,
  tv: Tv,
}

const SECTION_LABELS: Record<string, string> = {
  discover: '发现',
  subscribe: '订阅',
  organize: '整理',
  system: '系统',
  automation: '自动化',
  cloud: '云盘',
}

export function getPluginNavKey(entry: Pick<PluginNavEntry, 'plugin_id' | 'nav_key'>): string {
  return JSON.stringify([entry.plugin_id, entry.nav_key])
}

export function getNavItemId(item: Pick<NavItem, 'key' | 'to'>): string {
  return item.key ?? item.to
}

export function getPluginIcon(icon: string): NavItem['icon'] {
  return Object.hasOwn(PLUGIN_ICONS, icon) ? PLUGIN_ICONS[icon] : Puzzle
}

export function getPluginSectionLabel(section: string): string {
  return Object.hasOwn(SECTION_LABELS, section) ? SECTION_LABELS[section] : SECTION_LABELS.system
}

export function sortPluginNavEntries(entries: PluginNavEntry[] | null | undefined): PluginNavEntry[] {
  return [...(entries ?? [])].sort(
    (a, b) => a.order - b.order || a.plugin_id.localeCompare(b.plugin_id) || a.nav_key.localeCompare(b.nav_key),
  )
}

export function filterEnabledPluginEntries(
  entries: PluginNavEntry[] | null | undefined,
  enabledPluginNavKeys: string[] | null | undefined,
): PluginNavEntry[] {
  if (!entries?.length || !enabledPluginNavKeys?.length) return []
  const enabledSet = new Set(enabledPluginNavKeys)
  return entries.filter(entry => enabledSet.has(getPluginNavKey(entry)))
}

export function mergePluginNavigation(
  groups: NavGroup[],
  entries: PluginNavEntry[] | null | undefined,
): NavGroup[] {
  const result = groups.map(group => ({ ...group, items: [...group.items] }))
  const sorted = sortPluginNavEntries(entries)
  for (const entry of sorted) {
    // The current plugin router has one detail page per plugin, no nav_key subroutes.
    const item: NavItem = {
      key: getPluginNavKey(entry),
      to: '/plugins/' + encodeURIComponent(entry.plugin_id),
      label: entry.title,
      icon: getPluginIcon(entry.icon),
      exact: true,
    }
    const section = Object.hasOwn(SECTION_LABELS, entry.section) ? entry.section : 'system'
    let group = result.find(candidate => candidate.id === section)
    if (!group) {
      group = { id: section, label: SECTION_LABELS[section], items: [] }
      const systemIndex = result.findIndex(candidate => candidate.id === 'system')
      result.splice(systemIndex < 0 ? result.length : systemIndex, 0, group)
    }
    group.items.push(item)
  }
  return result
}

function orderNavGroups(groups: NavGroup[], groupOrder: string[]): NavGroup[] {
  if (!groupOrder.length) return groups
  const byId = new Map(groups.map(group => [group.id, group]))
  const ordered: NavGroup[] = []
  const placed = new Set<string>()

  for (const id of groupOrder) {
    const group = byId.get(id)
    if (group && !placed.has(id)) {
      ordered.push(group)
      placed.add(id)
    }
  }

  // 未知或新增分组按默认相对位置平滑插回
  for (let i = 0; i < groups.length; i++) {
    const group = groups[i]
    if (placed.has(group.id)) continue
    let insertAt = -1
    for (let prev = i - 1; prev >= 0; prev--) {
      const idx = ordered.findIndex(candidate => candidate.id === groups[prev].id)
      if (idx >= 0) {
        insertAt = idx + 1
        break
      }
    }
    if (insertAt < 0) {
      for (let next = i + 1; next < groups.length; next++) {
        const idx = ordered.findIndex(candidate => candidate.id === groups[next].id)
        if (idx >= 0) {
          insertAt = idx
          break
        }
      }
    }
    if (insertAt < 0) {
      ordered.push(group)
    } else {
      ordered.splice(insertAt, 0, group)
    }
    placed.add(group.id)
  }

  return ordered
}

function orderNavItems(items: NavItem[], itemOrder: string[] | undefined): NavItem[] {
  if (!itemOrder?.length) return items
  const byId = new Map(items.map(item => [getNavItemId(item), item]))
  const ordered: NavItem[] = []
  const placed = new Set<string>()

  for (const id of itemOrder) {
    const item = byId.get(id)
    if (item && !placed.has(id)) {
      ordered.push(item)
      placed.add(id)
    }
  }

  for (const item of items) {
    const id = getNavItemId(item)
    if (!placed.has(id)) {
      ordered.push(item)
      placed.add(id)
    }
  }

  return ordered
}

/**
 * 构建侧边栏编辑界面展示的完整分组列表：
 * - 插件条目仅包含已开启项；
 * - 应用分组与组内自定义顺序；
 * - 保留被隐藏的内置项，便于用户在原地重新开启或继续排序。
 */
export function buildEditableSidebarGroups(
  baseGroups: NavGroup[],
  pluginEntries: PluginNavEntry[] | null | undefined,
  prefs: SidebarPreferences,
): NavGroup[] {
  const enabledEntries = filterEnabledPluginEntries(pluginEntries, prefs.enabledPluginNavKeys)
  const merged = mergePluginNavigation(baseGroups, enabledEntries)
  const orderedGroups = orderNavGroups(merged, prefs.sidebarGroupOrder)
  return orderedGroups.map(group => ({
    ...group,
    items: orderNavItems(group.items, prefs.sidebarItemOrder[group.id]),
  }))
}

/**
 * 侧边栏纯函数编排引擎：
 * 1. 插件入口默认关闭，仅保留 enabledPluginNavKeys 命中的条目；
 * 2. 应用自定义分组顺序与组内菜单项顺序；
 * 3. 过滤 hiddenSidebarItemIds 指定的隐藏内置项与空分组。
 */
export function applySidebarPreferences(
  baseGroups: NavGroup[],
  pluginEntries: PluginNavEntry[] | null | undefined,
  prefs: SidebarPreferences,
): NavGroup[] {
  const hiddenSet = new Set(prefs.hiddenSidebarItemIds)
  const editable = buildEditableSidebarGroups(baseGroups, pluginEntries, prefs)
  return editable
    .map(group => ({
      ...group,
      items: group.items.filter(item => Boolean(item.key) || !hiddenSet.has(item.to)),
    }))
    .filter(group => group.items.length > 0)
}

/**
 * 普通家庭成员侧边栏编排：
 * 后端 GET /api/v1/plugin/nav 对普通成员仅返回显式开放 permission=="user" 的插件入口（如「发现 -> 年度报告」），
 * 普通成员无插件管理总表，因此默认展示这些已授权成员入口（除非该成员自己在侧边栏编辑中将其加入 hiddenSidebarItemIds）。
 */
export function applyMemberSidebarPreferences(
  baseGroups: NavGroup[],
  memberPluginEntries: PluginNavEntry[] | null | undefined,
  prefs: SidebarPreferences,
): NavGroup[] {
  const hiddenSet = new Set(prefs.hiddenSidebarItemIds)
  const merged = mergePluginNavigation(baseGroups, memberPluginEntries)
  const orderedGroups = orderNavGroups(merged, prefs.sidebarGroupOrder)
  return orderedGroups
    .map(group => ({
      ...group,
      items: orderNavItems(group.items, prefs.sidebarItemOrder[group.id]).filter(
        item => !hiddenSet.has(getNavItemId(item)) && !hiddenSet.has(item.to),
      ),
    }))
    .filter(group => group.items.length > 0)
}
