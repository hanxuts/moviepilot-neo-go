import type { ComponentType } from 'react'
import { Cloud, ListVideo, Puzzle, Subtitles, Workflow } from 'lucide-react'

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

const PLUGIN_ICONS: Record<string, NavItem['icon']> = {
  'list-video': ListVideo,
  subtitles: Subtitles,
  cloud: Cloud,
  workflow: Workflow,
  puzzle: Puzzle,
}

const SECTION_LABELS: Record<string, string> = {
  organize: '整理',
  system: '系统',
  automation: '自动化',
  cloud: '云盘',
}

export function mergePluginNavigation(
  groups: NavGroup[],
  entries: PluginNavEntry[] | null | undefined,
): NavGroup[] {
  const result = groups.map(group => ({ ...group, items: [...group.items] }))
  const sorted = [...(entries ?? [])].sort((a, b) =>
    a.order - b.order || a.plugin_id.localeCompare(b.plugin_id) || a.nav_key.localeCompare(b.nav_key),
  )
  for (const entry of sorted) {
    // The current plugin router has one detail page per plugin, no nav_key subroutes.
    const item: NavItem = {
      key: JSON.stringify([entry.plugin_id, entry.nav_key]),
      to: '/plugins/' + encodeURIComponent(entry.plugin_id),
      label: entry.title,
      icon: Object.hasOwn(PLUGIN_ICONS, entry.icon) ? PLUGIN_ICONS[entry.icon] : Puzzle,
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
