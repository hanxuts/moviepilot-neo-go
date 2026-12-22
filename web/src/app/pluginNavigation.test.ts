import { describe, expect, it } from 'vitest'
import { Puzzle } from 'lucide-react'
import { mergePluginNavigation, type NavGroup, type PluginNavEntry } from './pluginNavigation'

const groups: NavGroup[] = [
  { id: 'start', items: [{ to: '/', label: '仪表板', icon: Puzzle }] },
  { id: 'organize', label: '整理', items: [{ to: '/files', label: '文件管理', icon: Puzzle }] },
  { id: 'system', label: '系统', items: [{ to: '/plugins', label: '插件', icon: Puzzle }] },
]
const entry = (overrides: Partial<PluginNavEntry> = {}): PluginNavEntry => ({
  plugin_id: 'Anime', nav_key: 'main', title: '番剧分季', icon: 'list-video', section: 'organize', order: 82,
  ...overrides,
})

describe('插件侧栏导航', () => {
  it.each([null, undefined, []])('空数据保留全部主导航 (%s)', data => {
    expect(mergePluginNavigation(groups, data)).toEqual(groups)
  })

  it('按声明分组和 order 排序，不修改固定主导航', () => {
    const result = mergePluginNavigation(groups, [
      entry(),
      entry({ plugin_id: 'Subtitle', title: '字幕', order: 10 }),
      entry({ plugin_id: 'SystemTool', section: 'system' }),
      entry({ plugin_id: 'Workflow', section: 'automation' }),
      entry({ plugin_id: 'Cloud', section: 'cloud' }),
    ])
    expect(result.map(g => g.id)).toEqual(['start', 'organize', 'cloud', 'automation', 'system'])
    expect(result[1].items.map(i => i.label)).toEqual(['文件管理', '字幕', '番剧分季'])
    expect(result[4].items.map(i => i.to)).toEqual(['/plugins', '/plugins/SystemTool'])
    expect(groups[1].items).toHaveLength(1)
  })

  it('链接使用已存在的插件详情路由，编码插件ID，多入口具有独立key', () => {
    const result = mergePluginNavigation([], [
      entry({ plugin_id: '番剧 插件', nav_key: 'main' }),
      entry({ plugin_id: '番剧 插件', nav_key: 'history' }),
    ])
    expect(result[0].items[0].to).toBe('/plugins/' + encodeURIComponent('番剧 插件'))
    expect(result[0].items[0].key).not.toBe(result[0].items[1].key)
  })
})
