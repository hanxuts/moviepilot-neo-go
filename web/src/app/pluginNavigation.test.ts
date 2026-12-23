import { describe, expect, it } from 'vitest'
import { Puzzle } from 'lucide-react'
import { SHORTCUT_TOOLS } from './shortcutTools'
import {
  DEFAULT_PINNED_SHORTCUT_TOOLS,
  VALID_SHORTCUT_TOOL_IDS,
  useUIStore,
} from '@/stores/uiStore'
import {
  applySidebarPreferences,
  buildEditableSidebarGroups,
  filterEnabledPluginEntries,
  getNavItemId,
  getPluginNavKey,
  mergePluginNavigation,
  type NavGroup,
  type PluginNavEntry,
  type SidebarPreferences,
} from './pluginNavigation'

const groups: NavGroup[] = [
  { id: 'start', items: [{ to: '/', label: '仪表板', icon: Puzzle }] },
  {
    id: 'organize',
    label: '整理',
    items: [
      { to: '/downloads', label: '下载管理', icon: Puzzle },
      { to: '/files', label: '文件管理', icon: Puzzle },
    ],
  },
  { id: 'system', label: '系统', items: [{ to: '/plugins', label: '插件', icon: Puzzle }] },
]
const entry = (overrides: Partial<PluginNavEntry> = {}): PluginNavEntry => ({
  plugin_id: 'Anime', nav_key: 'main', title: '番剧分季', icon: 'list-video', section: 'organize', order: 82,
  ...overrides,
})

const defaultPrefs = (overrides: Partial<SidebarPreferences> = {}): SidebarPreferences => ({
  enabledPluginNavKeys: [],
  hiddenSidebarItemIds: [],
  sidebarGroupOrder: [],
  sidebarItemOrder: {},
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
    expect(result[1].items.map(i => i.label)).toEqual(['下载管理', '文件管理', '字幕', '番剧分季'])
    expect(result[4].items.map(i => i.to)).toEqual(['/plugins', '/plugins/SystemTool'])
    expect(groups[1].items).toHaveLength(2)
  })

  it('链接使用已存在的插件详情路由，编码插件ID，多入口具有独立key', () => {
    const result = mergePluginNavigation([], [
      entry({ plugin_id: '番剧 插件', nav_key: 'main' }),
      entry({ plugin_id: '番剧 插件', nav_key: 'history' }),
    ])
    expect(result[0].items[0].to).toBe('/plugins/' + encodeURIComponent('番剧 插件'))
    expect(result[0].items[0].key).not.toBe(result[0].items[1].key)
  })

  it('applySidebarPreferences 默认不注册任何插件入口，仅挂载显式开启项', () => {
    const pluginList = [
      entry(),
      entry({ plugin_id: 'CloudHelper', nav_key: 'main', title: '网盘助手', section: 'cloud', order: 10 }),
    ]

    const defaultRes = applySidebarPreferences(groups, pluginList, defaultPrefs())
    expect(defaultRes.map(g => g.id)).toEqual(['start', 'organize', 'system'])
    expect(defaultRes.flatMap(g => g.items).some(i => Boolean(i.key))).toBe(false)
    expect(filterEnabledPluginEntries(pluginList, [])).toEqual([])

    const enabledKey = getPluginNavKey(pluginList[0])
    const enabledRes = applySidebarPreferences(
      groups,
      pluginList,
      defaultPrefs({ enabledPluginNavKeys: [enabledKey] }),
    )
    expect(enabledRes.map(g => g.id)).toEqual(['start', 'organize', 'system'])
    expect(enabledRes[1].items.map(i => i.label)).toEqual(['下载管理', '文件管理', '番剧分季'])
    expect(getNavItemId(enabledRes[1].items[2])).toBe(enabledKey)
  })

  it('支持分组自定义排序（新增分组保留相对位置）与组内项排序（失效旧键忽略、新增追尾）', () => {
    const pluginList = [
      entry(),
      entry({ plugin_id: 'CloudHelper', nav_key: 'main', title: '网盘助手', section: 'cloud', order: 10 }),
    ]
    const enabledKeys = pluginList.map(getPluginNavKey)
    const animeKey = enabledKeys[0]

    const result = applySidebarPreferences(
      groups,
      pluginList,
      defaultPrefs({
        enabledPluginNavKeys: enabledKeys,
        sidebarGroupOrder: ['system', 'start', 'organize'],
        sidebarItemOrder: {
          organize: [animeKey, '/obsolete-route', '/files'],
        },
      }),
    )

    // cloud 是不在 sidebarGroupOrder 中的新增分组，默认位于 organize 之后，平滑插在 organize 后
    expect(result.map(g => g.id)).toEqual(['system', 'start', 'organize', 'cloud'])
    // organize 内按自定义顺序排，失效键被忽略，未列出的 /downloads 追尾
    expect(result[2].items.map(getNavItemId)).toEqual([animeKey, '/files', '/downloads'])
  })

  it('隐藏内置项会剔除空分组且全部隐藏不崩溃，编辑视图保留隐藏项便于恢复', () => {
    const prefs = defaultPrefs({ hiddenSidebarItemIds: ['/', '/downloads', '/files', '/plugins'] })
    const visible = applySidebarPreferences(groups, [entry()], prefs)
    expect(visible).toEqual([])

    const editable = buildEditableSidebarGroups(groups, [entry()], prefs)
    expect(editable.map(g => g.id)).toEqual(['start', 'organize', 'system'])
    expect(editable[1].items.map(i => i.to)).toEqual(['/downloads', '/files'])
  })

  it('VALID_SHORTCUT_TOOL_IDS 与 SHORTCUT_TOOLS 清单保持一致', () => {
    expect([...VALID_SHORTCUT_TOOL_IDS].sort()).toEqual(SHORTCUT_TOOLS.map(t => t.id).sort())
  })

  it('useUIStore 持久化水合：保留空数组 pinnedShortcutTools、过滤非法工具并兼容旧版侧边栏存储', async () => {
    const store = new Map<string, string>()
    const prevStorage = globalThis.localStorage
    Object.defineProperty(globalThis, 'localStorage', {
      configurable: true,
      value: {
        getItem: (k: string) => store.get(k) ?? null,
        setItem: (k: string, v: string) => {
          store.set(k, String(v))
        },
        removeItem: (k: string) => {
          store.delete(k)
        },
        clear: () => store.clear(),
      },
    })

    try {
      // 1. 用户显式全部取消固定时保留 []，旧版缺少侧边栏字段时自动安全兜底
      store.set(
        'mp-neo-ui',
        JSON.stringify({
          state: {
            pinnedShortcutTools: [],
            enabledPluginNavKeys: 'invalid',
            sidebarItemOrder: 'invalid',
          },
          version: 0,
        }),
      )
      await useUIStore.persist.rehydrate()
      expect(useUIStore.getState().pinnedShortcutTools).toEqual([])
      expect(useUIStore.getState().enabledPluginNavKeys).toEqual([])
      expect(useUIStore.getState().hiddenSidebarItemIds).toEqual([])
      expect(useUIStore.getState().sidebarGroupOrder).toEqual([])
      expect(useUIStore.getState().sidebarItemOrder).toEqual({})

      // 2. 过滤无效工具 ID 与重复项
      store.set(
        'mp-neo-ui',
        JSON.stringify({
          state: {
            pinnedShortcutTools: ['nettest', 'unknown-tool', 'nettest', 'cache'],
          },
          version: 0,
        }),
      )
      await useUIStore.persist.rehydrate()
      expect(useUIStore.getState().pinnedShortcutTools).toEqual(['nettest', 'cache'])

      // 3. pinnedShortcutTools 缺失/非数组时回退默认 3 项
      store.set(
        'mp-neo-ui',
        JSON.stringify({
          state: {
            pinnedShortcutTools: null,
          },
          version: 0,
        }),
      )
      await useUIStore.persist.rehydrate()
      expect(useUIStore.getState().pinnedShortcutTools).toEqual(DEFAULT_PINNED_SHORTCUT_TOOLS)
    } finally {
      Object.defineProperty(globalThis, 'localStorage', {
        configurable: true,
        value: prevStorage,
      })
    }
  })
})
