import React, { Suspense, lazy, useEffect, useMemo, useRef, useState } from 'react'
import { Link, NavLink, Navigate, Outlet, useLocation, useNavigate } from 'react-router-dom'
import { AppErrorBoundary } from './RouteErrorBoundary'
import { ACTIVE_DOWNLOADS_QUERY_KEY, LOGGING_SCOPES_QUERY_KEY } from '@/lib/api/queryInvalidation'
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  Bell,
  CalendarDays,
  CheckCheck,
  ChevronDown,
  ChevronLeft,
  ChevronRight,
  Clock,
  Code2,
  Compass,
  CornerDownLeft,
  Download,
  Eye,
  EyeOff,
  ExternalLink,
  Film,
  FolderOpen,
  Clapperboard,
  Globe,
  History,
  Home,
  Info,
  KeyRound,
  Layers,
  Loader2,
  LogOut,
  Menu,
  Monitor,
  Palette,
  PanelLeft,
  Power,
  Puzzle,
  RefreshCw,
  ScrollText,
  Search,
  Settings,
  ShieldCheck,
  SlidersHorizontal,
  Smartphone,
  Sparkles,
  Star,
  Trash2,
  Tv,
  User,
  Users,
  Wand2,
  Workflow,
  X,
} from 'lucide-react'
import {
  Badge,
  Button,
  DangerConfirmDialog,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Drawer,
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
  HEADER_TAB_SLOT_ID,
  InlineNote,
  NeoLogoMark,
  Popover,
  PopoverContent,
  PopoverTrigger,
  SegmentedControl,
  Skeleton,
  StatusDot,
  Textarea,
  Tooltip,
  TooltipContent,
  TooltipProvider,
  TooltipTrigger,
  Well,
  cn,
  formatDuration,
  formatRelativeTime,
  parseTimestampMs,
  toast,
} from '@/design-system'
import { api } from '@/lib/api/client'
import { assertApiSuccess, getApiFailureReason } from '@/lib/api/assertSuccess'
import type { SubscribeItem } from '@/lib/api/types'
import { useAuthStore } from '@/stores/authStore'
import {
  DEFAULT_SIDEBAR_WIDTH,
  MAX_SIDEBAR_WIDTH,
  MIN_SIDEBAR_WIDTH,
  clampSidebarWidth,
  type ContentWidthMode,
  useUIStore,
} from '@/stores/uiStore'
import { normalizeLogScopesResponse, type RawLogScopesPayload } from '@/features/logs/logScopes'
import { loadStoredSearchSelection } from '@/features/search/searchSelection'
import { SITE_AUTH_SETTINGS_PATH } from '@/features/sites/SiteAuthRequiredNotice'
import { invalidateSiteAuthQueries } from '@/features/sites/useSiteAuthStatus'
import { SubscribeApprovalModal } from '@/features/subscribe/SubscribeApprovalNotice'
import { ShortcutToolsMenu } from './ShortcutToolsMenu'
import { SidebarEditorModal } from './SidebarEditorModal'
import type { ActiveShortcutModal } from './ShortcutModals'
import { SHORTCUT_TOOLS, type ShortcutTool, matchShortcutTools } from './shortcutTools'
import { consumeLoginEntrance } from '@/features/auth/loginTransition'
import {
  applyMemberSidebarPreferences,
  applySidebarPreferences,
  filterEnabledPluginEntries,
  mergePluginNavigation,
  type NavGroup,
  type NavItem,
  type PluginNavEntry,
} from './pluginNavigation'

const LazyLogModal = lazy(() =>
  import('@/features/logs/LogModal').then(m => ({ default: m.LogModal })),
)
const LazySearchSiteDialog = lazy(() =>
  import('@/features/search/SearchSiteDialog').then(m => ({ default: m.SearchSiteDialog })),
)
const LazyThemeCustomizer = lazy(() =>
  import('./ThemeCustomizer').then(m => ({ default: m.ThemeCustomizer })),
)
const LazyShortcutModalsHost = lazy(() =>
  import('./ShortcutModals').then(m => ({ default: m.ShortcutModalsHost })),
)

const ADMIN_ONLY_ROUTE_PREFIXES = [
  '/resource',
  '/search',
  '/dashboard',
  '/workflows',
  '/downloads',
  '/history',
  '/files',
  '/plugins',
  '/sites',
  '/settings',
  '/logs',
] as const

function isAdminOnlyPathname(pathname: string): boolean {
  if (pathname === '/') return true
  if (pathname === '/plugins' || pathname === '/plugins/') return true
  return ADMIN_ONLY_ROUTE_PREFIXES.some(prefix => {
    if (prefix === '/plugins') return false
    return pathname === prefix || pathname.startsWith(`${prefix}/`)
  })
}

// 5 个分组严格按旧版 MoviePilot-Neo 顺序排列
const NAV_GROUPS: NavGroup[] = [
  {
    id: 'start',
    items: [
      { to: '/', label: '仪表板', icon: Home, exact: true, adminOnly: true },
      { to: '/resource', label: '搜索结果', icon: Search, matchPrefixes: ['/resource', '/search'], adminOnly: true },
    ],
  },
  {
    id: 'discover',
    label: '发现',
    items: [
      { to: '/recommend', label: '推荐', icon: Star },
      { to: '/discover', label: '探索', icon: Compass },
      { to: '/calendar', label: '播出日历', icon: CalendarDays },
    ],
  },
  {
    id: 'subscribe',
    label: '订阅',
    items: [
      { to: '/subscribe/movie', label: '电影', icon: Film },
      { to: '/subscribe/tv', label: '电视剧', icon: Tv },
      { to: '/workflows', label: '工作流', icon: Workflow, adminOnly: true },
    ],
  },
  {
    id: 'organize',
    label: '整理',
    items: [
      { to: '/downloads', label: '下载管理', icon: Download, adminOnly: true },
      { to: '/history', label: '整理历史', icon: Clapperboard, adminOnly: true },
      { to: '/files', label: '文件管理', icon: FolderOpen, adminOnly: true },
    ],
  },
  {
    id: 'system',
    label: '系统',
    items: [
      { to: '/plugins', label: '插件', icon: Puzzle, adminOnly: true },
      { to: '/sites', label: '站点', icon: Globe, adminOnly: true },
      { to: '/settings', label: '设定', icon: Settings, adminOnly: true },
      { to: '/logs', label: '日志', icon: ScrollText, adminOnly: true },
    ],
  },
]

const ALL_NAV_ITEMS: NavItem[] = NAV_GROUPS.flatMap(g => g.items)

const QUICK_JUMP_PAGES: NavItem[] = [
  ...ALL_NAV_ITEMS,
  { to: '/profile', label: '个人资料', icon: User },
]

// 移动端底部主导航（超管：订阅 | 搜索 | 仪表板 | 日历 | 更多；普通成员：推荐 | 探索 | 订阅 | 日历 | 更多）
const MOBILE_PRIMARY_TABS: NavItem[] = [
  { to: '/subscribe/tv', label: '订阅', icon: Tv, matchPrefixes: ['/subscribe'] },
  { to: '/resource', label: '搜索', icon: Search, matchPrefixes: ['/resource', '/search'] },
  { to: '/', label: '仪表板', icon: Home, exact: true, matchPrefixes: ['/dashboard'] },
  { to: '/calendar', label: '日历', icon: CalendarDays },
]

const MOBILE_MEMBER_PRIMARY_TABS: NavItem[] = [
  { to: '/recommend', label: '推荐', icon: Star },
  { to: '/discover', label: '探索', icon: Compass },
  { to: '/subscribe/tv', label: '订阅', icon: Tv, matchPrefixes: ['/subscribe'] },
  { to: '/calendar', label: '日历', icon: CalendarDays },
]

// 移动端「更多」抽屉第一分组：原底栏下载/整理及文件（管理员专属）
const MOBILE_MORE_TASK_ITEMS: Array<NavItem & { desc: string }> = [
  { to: '/downloads', label: '下载管理', desc: '活跃任务与队列', icon: Download, adminOnly: true },
  { to: '/history', label: '整理历史', desc: '入库记录与重试', icon: Clapperboard, adminOnly: true },
  { to: '/files', label: '文件管理', desc: '本地与网盘', icon: FolderOpen, adminOnly: true },
]

// 移动端「更多」抽屉第二分组：发现与订阅（剔除底部主导航已直达的订阅/搜索/仪表板/日历）
const MOBILE_MORE_MEDIA_ITEMS: Array<NavItem & { desc: string }> = [
  { to: '/recommend', label: '推荐', desc: '热门榜单', icon: Star },
  { to: '/discover', label: '探索', desc: '按条件找片', icon: Compass },
  { to: '/subscribe/movie', label: '电影订阅', desc: '电影追更管理', icon: Film },
  { to: '/workflows', label: '工作流', desc: '自动化编排', icon: Workflow, adminOnly: true },
]

const MOBILE_MORE_SYSTEM_ITEMS: NavItem[] = [
  { to: '/sites', label: '站点', icon: Globe, adminOnly: true },
  { to: '/plugins', label: '插件', icon: Puzzle, adminOnly: true },
  { to: '/settings', label: '设定', icon: Settings, adminOnly: true },
  { to: '/logs', label: '日志', icon: ScrollText, adminOnly: true },
]

const RECENT_SEARCH_KEY = 'mp-neo-recent-searches'
const READ_NOTIFY_TS_KEY = 'mp-neo-notify-read-at'
const UI_MODE_KEY = 'mp-neo-ui-mode'
const CUSTOM_CSS_KEY = 'mp-neo-custom-css'
const CUSTOM_CSS_STYLE_ID = 'mp-custom-css'

function applyCustomCssToHead(cssText: string) {
  if (typeof document === 'undefined') return
  let styleEl = document.getElementById(CUSTOM_CSS_STYLE_ID) as HTMLStyleElement | null
  const trimmed = cssText.trim()
  if (!trimmed) {
    styleEl?.remove()
    return
  }
  if (!styleEl) {
    styleEl = document.createElement('style')
    styleEl.id = CUSTOM_CSS_STYLE_ID
    document.head.appendChild(styleEl)
  }
  styleEl.textContent = cssText
}

function loadLocalCustomCss(): string {
  try {
    if (typeof window === 'undefined' || typeof window.localStorage?.getItem !== 'function') return ''
    return window.localStorage.getItem(CUSTOM_CSS_KEY) || ''
  } catch {
    return ''
  }
}

type UIModeOption = 'auto' | 'desktop' | 'mobile'

interface NotificationRecord {
  id?: number
  channel?: string
  source?: string
  mtype?: string
  title?: string
  text?: string
  image?: string
  link?: string
  date?: string
  date_ts?: number
  reg_time?: string
  read?: boolean
}

function getContentWidthClass(mode: ContentWidthMode): string {
  if (mode === 'wide') return 'max-w-[1920px]'
  if (mode === 'full') return 'max-w-none'
  return 'max-w-[1440px]'
}

function isNavItemActive(item: NavItem, pathname: string): boolean {
  if (item.exact) {
    if (pathname === item.to) return true
    if (item.matchPrefixes) {
      return item.matchPrefixes.some(p => pathname === p || pathname.startsWith(`${p}/`))
    }
    return false
  }
  if (item.matchPrefixes) {
    return item.matchPrefixes.some(p => pathname === p || pathname.startsWith(`${p}/`))
  }
  return pathname === item.to || pathname.startsWith(`${item.to}/`)
}

/** 解析当前路由对应的紧凑中文页面名，供桌面折叠侧栏与移动端顶栏作为当前位置锚点 */
function resolveCurrentPageLabel(pathname: string): string {
  const matched = ALL_NAV_ITEMS.find(item => isNavItemActive(item, pathname))
  if (matched) return matched.label
  if (pathname === '/profile' || pathname.startsWith('/profile/')) return '个人资料'
  if (pathname === '/subscribe' || pathname.startsWith('/subscribe/')) return '订阅'
  if (pathname.startsWith('/browse/')) return '媒体浏览'
  if (pathname.startsWith('/media/')) return '媒体详情'
  if (pathname.startsWith('/person/')) return '人物详情'
  if (pathname.startsWith('/plugins/')) return '插件详情'
  if (pathname === '/setup') return '初始化向导'
  return '仪表板'
}

function isSystemNotification(msg: NotificationRecord): boolean {
  const mtype = msg.mtype || ''
  if (!mtype) return true
  return mtype.includes('系统') || mtype.includes('站点') || mtype.includes('插件') || mtype.includes('告警')
}

function parseNotificationTimestamp(raw?: string, dateTs?: number): number {
  return parseTimestampMs(dateTs, raw)
}

function getNotificationItemKey(msg: NotificationRecord, fallbackIndex: number): string {
  if (typeof msg.id === 'number' && msg.id > 0) return `id:${msg.id}`
  const sig = `${msg.date || msg.reg_time || ''}|${msg.mtype || ''}|${msg.title || ''}|${msg.text || ''}`
  return sig !== '|||' ? `sig:${sig}` : `idx:${fallbackIndex}`
}

function parseStoredNotifyReadState(raw: string | null, userKey: string): { ts: number; readBeforeId: number } {
  if (!raw) return { ts: 0, readBeforeId: 0 }
  const trimmed = raw.trim()
  if (!trimmed) return { ts: 0, readBeforeId: 0 }
  if (/^\d+$/.test(trimmed)) {
    const ts = Number(trimmed)
    return { ts: Number.isFinite(ts) && ts > 0 ? ts : 0, readBeforeId: 0 }
  }
  try {
    const parsed = JSON.parse(trimmed) as { ts?: unknown; readBeforeId?: unknown; userKey?: unknown }
    if (parsed && typeof parsed === 'object') {
      if (typeof parsed.userKey === 'string' && parsed.userKey && parsed.userKey !== userKey) {
        return { ts: 0, readBeforeId: 0 }
      }
      const ts = Number(parsed.ts || 0)
      const readBeforeId = Number(parsed.readBeforeId || 0)
      return {
        ts: Number.isFinite(ts) && ts > 0 ? ts : 0,
        readBeforeId: Number.isFinite(readBeforeId) && readBeforeId > 0 ? readBeforeId : 0,
      }
    }
  } catch {
    // ignore malformed storage value
  }
  return { ts: 0, readBeforeId: 0 }
}

function isNotificationUnread(
  msg: NotificationRecord,
  readAt: number,
  optimisticReadBeforeId = 0,
  optimisticReadIds?: ReadonlySet<number>,
): boolean {
  if (msg.read === true) return false
  if (typeof msg.id === 'number' && msg.id > 0) {
    if (optimisticReadIds?.has(msg.id)) return false
    if (optimisticReadBeforeId > 0 && msg.id <= optimisticReadBeforeId) return false
  }
  // 当后端返回明确布尔 read 状态时，以服务端持久化状态为准（避免被旧 localStorage 掩盖），仅叠加本次会话的乐观标记
  if (typeof msg.read === 'boolean') {
    return !msg.read
  }
  const ts = parseNotificationTimestamp(msg.date || msg.reg_time, msg.date_ts)
  if (ts > 0) return ts > readAt
  return readAt === 0
}

function getNotificationCategoryMeta(msg: NotificationRecord): {
  label: string
  badgeClass: string
  iconBgClass: string
  kind: 'organize' | 'download' | 'subscribe' | 'system'
} {
  const mtype = (msg.mtype || '').trim()
  const probe = `${mtype} ${msg.title || ''}`
  if (/告警|异常|失败|错误|系统|站点|插件|error|warn/i.test(probe) || isSystemNotification(msg)) {
    return {
      label: mtype || '系统通知',
      badgeClass: 'bg-[var(--status-warn-soft)] text-[var(--status-warn)]',
      iconBgClass: 'bg-[var(--status-warn-soft)] text-[var(--status-warn)]',
      kind: 'system',
    }
  }
  if (/订阅|追更|洗版|subscribe/i.test(probe)) {
    return {
      label: mtype || '订阅',
      badgeClass: 'bg-[var(--accent-soft)] text-[var(--accent-text)]',
      iconBgClass: 'bg-[var(--accent-soft)] text-[var(--accent-text)]',
      kind: 'subscribe',
    }
  }
  if (/下载|资源|种子|download|torrent/i.test(probe)) {
    return {
      label: mtype || '资源下载',
      badgeClass: 'bg-[var(--status-info-soft)] text-[var(--status-info)]',
      iconBgClass: 'bg-[var(--status-info-soft)] text-[var(--status-info)]',
      kind: 'download',
    }
  }
  return {
    label: mtype || '整理入库',
    badgeClass: 'bg-[var(--status-ok-soft)] text-[var(--status-ok)]',
    iconBgClass: 'bg-[var(--status-ok-soft)] text-[var(--status-ok)]',
    kind: 'organize',
  }
}

function isSafeExternalHttpUrl(raw?: string): boolean {
  if (!raw) return false
  const trimmed = raw.trim()
  if (!trimmed || /\s/.test(trimmed)) return false
  for (let i = 0; i < trimmed.length; i += 1) {
    const code = trimmed.charCodeAt(i)
    if (code <= 0x1f || code === 0x7f) return false
  }
  try {
    const u = new URL(trimmed)
    return (u.protocol === 'http:' || u.protocol === 'https:') && Boolean(u.hostname)
  } catch {
    return false
  }
}

function resolveNotificationPosterUrl(raw?: string): string {
  if (!raw) return ''
  const trimmed = raw.trim()
  if (!trimmed) return ''
  if (trimmed.startsWith('/api/')) return trimmed
  if (/^data:image\/(?!svg\+xml\b)/i.test(trimmed)) return trimmed
  if (trimmed.startsWith('//')) {
    return `/api/v1/system/img/0?imgurl=${encodeURIComponent(`https:${trimmed}`)}`
  }
  if (trimmed.startsWith('/')) {
    return `/api/v1/system/img/0?imgurl=${encodeURIComponent(`https://image.tmdb.org/t/p/w342${trimmed}`)}`
  }
  if (/^https?:\/\//i.test(trimmed)) {
    return `/api/v1/system/img/0?imgurl=${encodeURIComponent(trimmed)}`
  }
  return ''
}

function stripNotificationMarkdownLinks(raw: string): { text: string; link?: string } {
  let firstLink: string | undefined
  let out = ''
  let i = 0
  const n = raw.length

  while (i < n) {
    if (raw[i] === '[' && (i === 0 || raw[i - 1] !== '!')) {
      // 查找配对的 ]，允许单行内嵌套一层/多层平衡 [...]（如 [[VCB-Studio] 剧名](url)）
      let depth = 1
      let j = i + 1
      while (j < n && depth > 0 && raw[j] !== '\n' && raw[j] !== '\r') {
        if (raw[j] === '[') depth += 1
        else if (raw[j] === ']') depth -= 1
        j += 1
      }
      const closeBracket = depth === 0 ? j - 1 : -1
      if (closeBracket > i + 1 && closeBracket + 1 < n && raw[closeBracket + 1] === '(') {
        // 查找配对的 )，支持 URL 内含平衡括号（如 Wikipedia 词条链接）
        let parenDepth = 1
        let k = closeBracket + 2
        while (k < n && parenDepth > 0 && raw[k] !== '\n' && raw[k] !== '\r') {
          if (raw[k] === '(') parenDepth += 1
          else if (raw[k] === ')') parenDepth -= 1
          k += 1
        }
        const closeParen = parenDepth === 0 ? k - 1 : -1
        if (closeParen > closeBracket + 2) {
          const label = raw.slice(i + 1, closeBracket).trim()
          const rawUrlInner = raw.slice(closeBracket + 2, closeParen).trim()
          const urlToken = rawUrlInner.replace(/^<([^>]+)>$/, '$1').split(/\s+/)[0] || ''
          // 仅对带协议或协议相对的 Markdown 链接去壳，保留普通 `[剧名](2026)` 文案
          if (/^[a-z][a-z0-9+.-]*:/i.test(urlToken) || urlToken.startsWith('//')) {
            const candidate = urlToken.startsWith('//') ? `https:${urlToken}` : urlToken
            if (!firstLink && isSafeExternalHttpUrl(candidate)) {
              firstLink = candidate
            }
            out += label
            i = closeParen + 1
            continue
          }
        }
      }
    }
    out += raw[i]
    i += 1
  }

  return { text: out, link: firstLink }
}

function stripPairedMarkdownEmphasis(raw: string): string {
  return raw
    .replace(/\*\*([^*\n]+?)\*\*/g, '$1')
    .replace(/(^|[^\w])__([^_\n]+?)__(?=[^\w]|$)/g, '$1$2')
    .replace(/~~([^~\n]+?)~~/g, '$1')
    .replace(/`([^`\n]+?)`/g, '$1')
    .replace(/(^|\s)\*([^*\s][^*\n]*?[^*\s]|[^*\s])\*(?=\s|[.,;:!?，。；：！？]|$)/g, '$1$2')
}

function formatNotificationTitle(raw?: string): { title: string; link?: string } {
  if (!raw) return { title: '' }
  const { text, link } = stripNotificationMarkdownLinks(raw)
  const parts = text
    .replace(/\r\n/g, '\n')
    .split('\n')
    .map(line => stripPairedMarkdownEmphasis(line).replace(/\s+/g, ' ').trim())
    .filter(Boolean)
  return { title: parts.join(' · '), link }
}

function formatNotificationSummary(raw?: string): { summary: string; link?: string } {
  if (!raw) return { summary: '' }
  const { text, link } = stripNotificationMarkdownLinks(raw)
  const lines = text
    .replace(/\r\n/g, '\n')
    .split('\n')
    .map(line => stripPairedMarkdownEmphasis(line).replace(/\s+/g, ' ').trim())
    .filter(Boolean)
  return { summary: lines.join(' · '), link }
}

function formatNotificationExpandedText(raw?: string): string {
  if (!raw) return ''
  const { text } = stripNotificationMarkdownLinks(raw)
  return text
    .replace(/\r\n/g, '\n')
    .split('\n')
    .map(line => stripPairedMarkdownEmphasis(line).replace(/\s+$/g, ''))
    .filter((line, idx, arr) => line.trim() !== '' || (idx > 0 && arr[idx - 1].trim() !== ''))
    .join('\n')
    .trim()
}

function loadRecentSearches(): string[] {
  try {
    if (typeof window === 'undefined' || typeof window.localStorage?.getItem !== 'function') return []
    const raw = window.localStorage.getItem(RECENT_SEARCH_KEY)
    const arr = raw ? JSON.parse(raw) : []
    return Array.isArray(arr) ? arr.filter(x => typeof x === 'string' && x.trim()).slice(0, 5) : []
  } catch {
    return []
  }
}

function saveRecentSearch(term: string): string[] {
  const clean = term.trim()
  if (!clean) return loadRecentSearches()
  const next = [clean, ...loadRecentSearches().filter(x => x !== clean)].slice(0, 5)
  try {
    window.localStorage.setItem(RECENT_SEARCH_KEY, JSON.stringify(next))
  } catch {
    // ignore storage errors
  }
  return next
}

type NavbarMediaSource = 'themoviedb' | 'douban' | 'bangumi' | 'anilist'
type NavbarMediaType = 'media' | 'collection' | 'person'

const MEDIA_SEARCH_SOURCES: Record<NavbarMediaType, Array<{ value: NavbarMediaSource; label: string }>> = {
  media: [
    { value: 'themoviedb', label: 'TMDB' },
    { value: 'douban', label: '豆瓣' },
    { value: 'bangumi', label: 'Bangumi' },
    { value: 'anilist', label: 'AniList' },
  ],
  collection: [{ value: 'themoviedb', label: 'TMDB' }],
  person: [
    { value: 'themoviedb', label: 'TMDB' },
    { value: 'douban', label: '豆瓣' },
  ],
}

const NAV_ITEM_KEYWORDS: Record<string, string[]> = {
  '/': ['仪表板', '首页', '概览', 'dashboard', 'home'],
  '/resource': ['搜索', '搜索结果', '站点资源', '种子', 'resource', 'search'],
  '/recommend': ['推荐', '榜单', '热门', 'recommend'],
  '/discover': ['探索', '发现', '筛选', 'discover'],
  '/calendar': ['播出日历', '日历', '追番', '放送', '排期', 'calendar'],
  '/subscribe/movie': ['电影', '电影订阅', '订阅', 'subscribe', 'movie'],
  '/subscribe/tv': ['电视剧', '剧集', '剧集订阅', '番剧', '订阅', 'subscribe', 'tv'],
  '/workflows': ['工作流', '自动化', '流程', 'workflow'],
  '/downloads': ['下载', '下载管理', '下载器', '任务', 'download'],
  '/history': ['整理', '媒体整理', '整理历史', '历史', '转移', 'history'],
  '/files': ['文件', '文件管理', '目录', 'files'],
  '/plugins': ['插件', '扩展', 'plugin'],
  '/sites': ['站点', '索引', 'pt', 'site'],
  '/settings': ['设定', '设置', '系统设置', '配置', '规则', 'setting'],
  '/logs': ['日志', '实时日志', 'log'],
  '/profile': ['个人资料', '个人中心', '账号', '密码', 'mcp', 'api', 'passkey', 'otp', 'profile'],
}

/**
 * 顶栏原生行内聚焦搜索栏（1:1 复刻旧版 `SearchBarDialog.vue` 双通道逻辑）：
 * - 回车默认跳 `/browse/media/search?title=<kw>&type=media&source=<src>` 展示海报选片；
 * - 下拉分组覆盖：媒体搜索（电影/剧集+4源分段、合集、人物+2源分段）、站点资源（直搜+选站弹窗）、站内直达（整理历史、匹配订阅、匹配功能菜单）；
 * - 无输入时展示最近搜索芯片（支持单条删除/清空）与常用入口。
 */
/**
 * 包裹纯图标按钮提供一致的 Radix Tooltip 悬浮提示；无 TooltipProvider 时（如部分单元测试）安全退回纯按钮。
 */
function IconTooltip({
  label,
  side = 'bottom',
  enabled = true,
  children,
}: {
  label: string
  side?: 'top' | 'right' | 'bottom' | 'left'
  enabled?: boolean
  children: React.ReactElement
}) {
  if (!enabled) return children
  return (
    <Tooltip>
      <TooltipTrigger asChild>{children}</TooltipTrigger>
      <TooltipContent side={side}>{label}</TooltipContent>
    </Tooltip>
  )
}

function NavbarInlineSearch({
  onNavigate,
  onRunTool,
  isSuperuser = true,
}: {
  onNavigate?: () => void
  onRunTool: (tool: ShortcutTool) => void
  isSuperuser?: boolean
}) {
  const navigate = useNavigate()
  const wrapperRef = useRef<HTMLDivElement | null>(null)
  const inputRef = useRef<HTMLInputElement | null>(null)
  const lastEscapeAtRef = useRef(0)
  const lastDialogCloseAtRef = useRef(0)

  const [query, setQuery] = useState('')
  const [dropdownOpen, setDropdownOpen] = useState(false)
  const [mobileExpanded, setMobileExpanded] = useState(false)
  const [recentSearches, setRecentSearches] = useState<string[]>(() => loadRecentSearches())
  const [selectedSources, setSelectedSources] = useState<Record<NavbarMediaType, NavbarMediaSource>>({
    media: 'themoviedb',
    collection: 'themoviedb',
    person: 'themoviedb',
  })
  const [siteDialogOpen, setSiteDialogOpen] = useState(false)
  const [activeOptionIndex, setActiveOptionIndex] = useState(-1)

  const trimmedQuery = query.trim()

  // ⌘K / Ctrl+K 直接聚焦行内搜索框，展开原地行内下拉卡；捕获全局 Escape 防止其它弹窗关闭回焦时误弹下拉
  useEffect(() => {
    const onKeyDownCapture = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        lastEscapeAtRef.current = Date.now()
      }
    }
    const onKeyDown = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
        e.preventDefault()
        lastEscapeAtRef.current = 0
        lastDialogCloseAtRef.current = 0
        setMobileExpanded(true)
        setDropdownOpen(true)
        requestAnimationFrame(() => inputRef.current?.focus())
      } else if (e.key === 'Escape' && dropdownOpen) {
        setDropdownOpen(false)
        setMobileExpanded(false)
        inputRef.current?.blur()
      }
    }
    const onPointerDown = (e: PointerEvent) => {
      if (!(e.target instanceof Node)) return
      if (wrapperRef.current?.contains(e.target)) return
      setDropdownOpen(false)
      if (document.activeElement === inputRef.current) {
        inputRef.current?.blur()
      }
      if (!query.trim()) setMobileExpanded(false)
    }
    window.addEventListener('keydown', onKeyDownCapture, true)
    window.addEventListener('keydown', onKeyDown)
    document.addEventListener('pointerdown', onPointerDown, true)
    return () => {
      window.removeEventListener('keydown', onKeyDownCapture, true)
      window.removeEventListener('keydown', onKeyDown)
      document.removeEventListener('pointerdown', onPointerDown, true)
    }
  }, [dropdownOpen, query])

  // 懒加载订阅列表用于关键词即时匹配（归口 ['subscribe', ...] 命名空间，订阅增删改后跨页立即同步）
  const subscribesQ = useQuery({
    queryKey: ['subscribe', 'list', 'navbar'],
    queryFn: async () => {
      try {
        const res = await api.get<SubscribeItem[] | { data?: SubscribeItem[] }>('subscribe/')
        return Array.isArray(res) ? res : Array.isArray(res?.data) ? res.data : []
      } catch {
        return []
      }
    },
    enabled: dropdownOpen,
    staleTime: 60_000,
    retry: false,
  })

  const matchedSubscribes = useMemo(() => {
    if (!trimmedQuery) return []
    const lower = trimmedQuery.toLowerCase()
    return (subscribesQ.data || [])
      .filter(sub => Boolean(sub?.name && sub.name.toLowerCase().includes(lower)))
      .slice(0, 6)
  }, [subscribesQ.data, trimmedQuery])

  const matchedMenus = useMemo(() => {
    if (!trimmedQuery) return []
    const lower = trimmedQuery.toLowerCase()
    return QUICK_JUMP_PAGES.filter(item => {
      if (!isSuperuser && item.adminOnly) return false
      if (item.label.toLowerCase().includes(lower) || item.to.toLowerCase().includes(lower)) return true
      const aliases = NAV_ITEM_KEYWORDS[item.to] || []
      return aliases.some(alias => alias.toLowerCase().includes(lower))
    }).slice(0, 6)
  }, [trimmedQuery, isSuperuser])

  const matchedTools = useMemo(
    () => (isSuperuser ? matchShortcutTools(trimmedQuery, 6) : []),
    [trimmedQuery, isSuperuser],
  )

  const closeOverlay = () => {
    setDropdownOpen(false)
    setMobileExpanded(false)
    inputRef.current?.blur()
    onNavigate?.()
  }

  const goMediaBrowse = (type: NavbarMediaType, overrideKeyword?: string) => {
    const kw = (overrideKeyword ?? query).trim()
    if (!kw) return
    setRecentSearches(saveRecentSearch(kw))
    closeOverlay()
    const params = new URLSearchParams()
    params.set('title', kw)
    params.set('type', type)
    params.set('source', selectedSources[type])
    navigate(`/browse/media/search?${params.toString()}`)
  }

  const goSiteResourceSearch = (override?: { sites?: number[]; ruleGroups?: string; keyword?: string }) => {
    const kw = (override?.keyword ?? query).trim()
    if (!kw) return
    setRecentSearches(saveRecentSearch(kw))
    closeOverlay()
    const params = new URLSearchParams()
    params.set('keyword', kw)
    params.set('area', 'title')
    const targetSites = override?.sites
    const targetRules =
      override && 'ruleGroups' in override ? override.ruleGroups : loadStoredSearchSelection()?.ruleGroups
    if (targetSites && targetSites.length > 0) {
      params.set('sites', targetSites.join(','))
    }
    if (targetRules) {
      params.set('rule_groups', targetRules)
    }
    navigate(`/resource?${params.toString()}`)
  }

  const goHistorySearch = () => {
    if (!trimmedQuery) return
    setRecentSearches(saveRecentSearch(trimmedQuery))
    closeOverlay()
    navigate(`/history?search=${encodeURIComponent(trimmedQuery)}`)
  }

  const goSubscribeItem = (sub: SubscribeItem) => {
    closeOverlay()
    const basePath = sub.type === '电影' ? '/subscribe/movie' : '/subscribe/tv'
    navigate(`${basePath}?id=${encodeURIComponent(String(sub.id))}`)
  }

  const goMenuPage = (to: string) => {
    closeOverlay()
    navigate(to)
  }

  const removeRecent = (term: string) => {
    const next = recentSearches.filter(x => x !== term)
    setRecentSearches(next)
    try {
      if (next.length === 0) window.localStorage.removeItem(RECENT_SEARCH_KEY)
      else window.localStorage.setItem(RECENT_SEARCH_KEY, JSON.stringify(next))
    } catch {
      // ignore
    }
  }

  const clearRecent = () => {
    setRecentSearches([])
    try {
      window.localStorage.removeItem(RECENT_SEARCH_KEY)
    } catch {
      // ignore
    }
  }

  const mediaActions: Array<{
    type: NavbarMediaType
    title: string
    subtitle: string
    icon: React.ComponentType<{ className?: string }>
    isDefault?: boolean
  }> = [
    {
      type: 'media',
      title: '电影、电视剧',
      subtitle: '相关影视',
      icon: Film,
      isDefault: true,
    },
    {
      type: 'collection',
      title: '合集',
      subtitle: '相关的系列作品',
      icon: Layers,
    },
    {
      type: 'person',
      title: '人物',
      subtitle: '相关的演员、导演等',
      icon: Users,
    },
  ]

  const quickEntries = [
    { to: '/recommend', label: '推荐', icon: Star },
    { to: '/discover', label: '探索', icon: Compass },
    { to: '/subscribe/tv', label: '剧集订阅', icon: Tv },
    ...(isSuperuser
      ? [
          { to: '/downloads', label: '下载管理', icon: Download },
          { to: '/history', label: '整理历史', icon: Clapperboard },
        ]
      : []),
  ] as const

  // 构建有序键盘候选项列表，驱动 ArrowDown / ArrowUp / Enter 与 aria-activedescendant
  const keyboardOptions: Array<{ id: string; onSelect: () => void }> = trimmedQuery
    ? [
        ...mediaActions.map(action => ({
          id: `navbar-search-opt-media-${action.type}`,
          onSelect: () => goMediaBrowse(action.type),
        })),
        ...(isSuperuser
          ? [
              {
                id: 'navbar-search-opt-history',
                onSelect: () => goHistorySearch(),
              },
            ]
          : []),
        ...matchedSubscribes.map(sub => ({
          id: `navbar-search-opt-sub-${sub.id}`,
          onSelect: () => goSubscribeItem(sub),
        })),
        ...matchedMenus.map(item => ({
          id: `navbar-search-opt-menu-${item.to.replace(/[^a-z0-9]/gi, '-')}`,
          onSelect: () => goMenuPage(item.to),
        })),
        ...matchedTools.map(tool => ({
          id: `navbar-search-opt-tool-${tool.id}`,
          onSelect: () => {
            closeOverlay()
            onRunTool(tool)
          },
        })),
        ...(isSuperuser
          ? [
              {
                id: 'navbar-search-opt-site-resource',
                onSelect: () => goSiteResourceSearch(),
              },
            ]
          : []),
      ]
    : [
        ...recentSearches.map((term, idx) => ({
          id: `navbar-search-opt-recent-${idx}`,
          onSelect: () => {
            setQuery(term)
            setDropdownOpen(true)
            inputRef.current?.focus()
          },
        })),
        ...quickEntries.map(entry => ({
          id: `navbar-search-opt-entry-${entry.to.replace(/[^a-z0-9]/gi, '-')}`,
          onSelect: () => goMenuPage(entry.to),
        })),
      ]

  const optionIndexById = new Map(keyboardOptions.map((opt, idx) => [opt.id, idx]))

  // 输入词变化或下拉展开时，有查询词默认高亮第一项（电影/电视剧），无查询词不预设高亮
  useEffect(() => {
    if (!dropdownOpen) {
      setActiveOptionIndex(-1)
      return
    }
    setActiveOptionIndex(trimmedQuery ? 0 : -1)
  }, [dropdownOpen, trimmedQuery])

  // 候选项数量收缩时钳制索引边界
  useEffect(() => {
    if (activeOptionIndex >= keyboardOptions.length) {
      setActiveOptionIndex(keyboardOptions.length > 0 ? keyboardOptions.length - 1 : -1)
    }
  }, [activeOptionIndex, keyboardOptions.length])

  const activeOptionId =
    dropdownOpen && activeOptionIndex >= 0 && activeOptionIndex < keyboardOptions.length
      ? keyboardOptions[activeOptionIndex].id
      : undefined

  useEffect(() => {
    if (!activeOptionId || typeof document === 'undefined') return
    document.getElementById(activeOptionId)?.scrollIntoView?.({ block: 'nearest' })
  }, [activeOptionId])

  return (
    <div
      ref={wrapperRef}
      className={cn(
        'flex items-center min-w-0 sm:flex-1 sm:max-w-[22rem]',
        mobileExpanded
          ? 'max-sm:absolute max-sm:inset-x-3 max-sm:inset-y-0 max-sm:z-20 max-sm:bg-[var(--bg-canvas)] max-sm:gap-1.5 sm:relative'
          : 'relative',
      )}
    >
      {/* 小屏未展开时为 40×40 触摸热区图标按钮 */}
      {!mobileExpanded && (
        <IconTooltip label="搜索媒体或资源">
          <button
            type="button"
            onClick={() => {
              setMobileExpanded(true)
              setDropdownOpen(true)
              requestAnimationFrame(() => inputRef.current?.focus())
            }}
            title="搜索媒体或资源"
            aria-label="展开搜索"
            className="sm:hidden h-10 w-10 rounded-[8px] flex items-center justify-center text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] cursor-pointer"
          >
            <Search className="h-[18px] w-[18px]" />
          </button>
        </IconTooltip>
      )}

      {/* 桌面常驻 clamp(15rem, 32vw, 22rem) × 34px 凹槽输入：回车默认跳转媒体搜索结果页 */}
      <form
        onSubmit={e => {
          e.preventDefault()
          goMediaBrowse('media')
        }}
        className={cn(
          'relative items-center',
          mobileExpanded
            ? 'flex flex-1 min-w-0 sm:w-full sm:max-w-[22rem]'
            : 'hidden sm:flex sm:w-full sm:max-w-[22rem] min-w-0',
        )}
      >
        <Search className="h-[16px] w-[16px] text-[var(--fg-muted)] absolute left-3 top-1/2 -translate-y-1/2 pointer-events-none" />
        <input
          ref={inputRef}
          type="text"
          role="combobox"
          aria-expanded={dropdownOpen}
          aria-controls="navbar-search-listbox"
          aria-autocomplete="list"
          aria-activedescendant={activeOptionId}
          value={query}
          onPointerDown={() => {
            lastEscapeAtRef.current = 0
            lastDialogCloseAtRef.current = 0
            setDropdownOpen(true)
          }}
          onFocus={() => {
            const now = Date.now()
            if (now - lastEscapeAtRef.current < 300 || now - lastDialogCloseAtRef.current < 300) {
              return
            }
            setDropdownOpen(true)
          }}
          onChange={e => {
            setQuery(e.target.value)
            setDropdownOpen(true)
          }}
          onKeyDown={e => {
            if (e.nativeEvent.isComposing) {
              if (e.key === 'Enter') e.preventDefault()
              return
            }
            if (e.key === 'ArrowDown') {
              e.preventDefault()
              if (!dropdownOpen) {
                setDropdownOpen(true)
                setActiveOptionIndex(keyboardOptions.length > 0 ? 0 : -1)
                return
              }
              if (keyboardOptions.length > 0) {
                setActiveOptionIndex(prev => (prev < 0 ? 0 : (prev + 1) % keyboardOptions.length))
              }
              return
            }
            if (e.key === 'ArrowUp') {
              e.preventDefault()
              if (!dropdownOpen) {
                setDropdownOpen(true)
                setActiveOptionIndex(keyboardOptions.length > 0 ? keyboardOptions.length - 1 : -1)
                return
              }
              if (keyboardOptions.length > 0) {
                setActiveOptionIndex(prev => (prev <= 0 ? keyboardOptions.length - 1 : prev - 1))
              }
              return
            }
            if (e.key === 'Enter' && dropdownOpen && activeOptionIndex >= 0 && keyboardOptions[activeOptionIndex]) {
              e.preventDefault()
              keyboardOptions[activeOptionIndex].onSelect()
            }
          }}
          placeholder="搜索电影、剧集以及更多..."
          aria-label="搜索媒体或资源"
          className="h-[34px] w-full rounded-[9px] bg-[var(--field-bg)] hover:bg-[var(--field-hover-bg)] [box-shadow:var(--field-inset-shadow)] pl-9 pr-14 text-[13px] text-[var(--fg-primary)] placeholder:text-[var(--fg-muted)] border border-[var(--border-subtle)] hover:border-[var(--border-hairline)] focus:border-[var(--accent-primary)] focus:bg-[var(--bg-surface)] focus:outline-none transition-colors duration-150"
        />
        {query ? (
          <button
            type="button"
            onClick={() => {
              setQuery('')
              inputRef.current?.focus()
            }}
            aria-label="清空搜索"
            className="mp-touch-target absolute right-2.5 top-1/2 -translate-y-1/2 h-5 w-5 rounded-md flex items-center justify-center text-[var(--fg-muted)] hover:text-[var(--fg-primary)] cursor-pointer"
          >
            <X className="h-3.5 w-3.5" />
          </button>
        ) : (
          <kbd className="pointer-events-none hidden md:inline-flex items-center gap-0.5 absolute right-2 top-1/2 -translate-y-1/2 h-[20px] px-1.5 rounded-[5px] bg-[var(--tile-bg)] border border-[var(--border-subtle)] font-mono mp-text-ui text-[var(--fg-muted)]">
            ⌘K
          </kbd>
        )}
      </form>

      {mobileExpanded && (
        <button
          type="button"
          onClick={closeOverlay}
          aria-label="收起搜索"
          className="sm:hidden mp-touch-target h-9 px-2.5 rounded-[8px] text-xs font-medium text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] shrink-0 cursor-pointer"
        >
          取消
        </button>
      )}

      {/* 原生行内聚焦下拉卡（1:1 复刻旧版 SearchBarDialog.vue template 顺序，绝不边输入边请求 media/search） */}
      {dropdownOpen && (
        <div
          id="navbar-search-listbox"
          role="listbox"
          aria-label="搜索建议"
          className="absolute left-0 top-[calc(100%+4px)] sm:top-[calc(100%+8px)] z-[var(--z-popover)] w-full sm:w-[min(34rem,calc(100vw-2rem))] rounded-[12px] bg-[var(--bg-elevated)] border border-[var(--border-hairline)] [box-shadow:var(--menu-shadow)] overflow-hidden"
        >
          <div className="max-h-[min(520px,70vh)] overflow-y-auto p-2 space-y-2">
            {trimmedQuery ? (
              <>
                {/* 1. 媒体搜索区块：电影/电视剧（默认回车高亮项）+ 合集 + 人物 + 整理历史 */}
                <div className="space-y-0.5">
                  <div className="px-2.5 pt-0.5 pb-1 mp-text-ui font-semibold tracking-wide text-[var(--fg-muted)]">
                    媒体搜索
                  </div>
                  {mediaActions.map(action => {
                    const Icon = action.icon
                    const sourceOptions = MEDIA_SEARCH_SOURCES[action.type]
                    const activeSource = selectedSources[action.type]
                    const optId = `navbar-search-opt-media-${action.type}`
                    const optIdx = optionIndexById.get(optId) ?? -1
                    const isHighlighted = activeOptionIndex === optIdx
                    return (
                      <div
                        key={action.type}
                        onMouseEnter={() => setActiveOptionIndex(optIdx)}
                        className={cn(
                          'rounded-[9px] px-2.5 py-2 flex flex-wrap sm:flex-nowrap items-center justify-between gap-2 transition-colors',
                          isHighlighted
                            ? 'bg-[var(--tile-hover-bg)]'
                            : action.isDefault
                              ? 'bg-[var(--tile-bg)] hover:bg-[var(--tile-hover-bg)]'
                              : 'hover:bg-[var(--tile-hover-bg)]',
                        )}
                      >
                        {/* 主选项为纯触发按钮，严格避免在 role="option" 内嵌套来源切换按钮 */}
                        <button
                          id={optId}
                          type="button"
                          role="option"
                          aria-selected={isHighlighted}
                          onClick={() => goMediaBrowse(action.type)}
                          className="flex-1 min-w-0 flex items-center gap-2 text-left cursor-pointer outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)] rounded-[6px]"
                        >
                          <span
                            className={cn(
                              'h-7 w-7 rounded-[7px] flex items-center justify-center shrink-0',
                              action.isDefault || isHighlighted
                                ? 'bg-[var(--accent-soft)] text-[var(--accent-text)]'
                                : 'bg-[var(--tile-bg)] text-[var(--fg-secondary)]',
                            )}
                          >
                            <Icon className="h-3.5 w-3.5" />
                          </span>
                          <span className="min-w-0 block">
                            <span className="flex items-center gap-1.5">
                              <span className="text-[13px] font-medium text-[var(--fg-primary)]">
                                {action.title}
                              </span>
                              {action.isDefault && (
                                <kbd
                                  title="按回车默认搜索"
                                  className="inline-flex items-center gap-0.5 h-[18px] px-1.5 rounded-[4px] bg-[var(--accent-soft)] text-[var(--accent-text)] font-mono mp-text-ui font-medium"
                                >
                                  <CornerDownLeft className="h-2.5 w-2.5" />
                                </kbd>
                              )}
                            </span>
                            <span className="block mp-text-ui text-[var(--fg-muted)] truncate">
                              搜索 <span className="text-[var(--accent-text)] font-medium">{trimmedQuery}</span>{' '}
                              {action.subtitle}
                            </span>
                          </span>
                        </button>

                        {/* 右侧平级内联凹槽分段来源切换（位于 role="option" 外部，点击不关闭下拉） */}
                        {sourceOptions.length > 1 ? (
                          <div
                            className="mp-tab-groove inline-flex items-center gap-0.5 p-[2px] rounded-[7px] shrink-0"
                            role="group"
                            aria-label={`${action.title}数据源`}
                          >
                            {sourceOptions.map(src => {
                              const selected = activeSource === src.value
                              return (
                                <button
                                  key={src.value}
                                  type="button"
                                  aria-pressed={selected}
                                  onClick={() => setSelectedSources(prev => ({ ...prev, [action.type]: src.value }))}
                                  className={cn(
                                    'h-[21px] px-1.5 rounded-[5px] mp-text-ui whitespace-nowrap transition-[background-color,color,box-shadow] cursor-pointer',
                                    selected
                                      ? 'bg-[var(--mp-tab-active-bg)] text-[var(--accent-text)] font-semibold [box-shadow:var(--mp-tab-active-shadow)]'
                                      : 'text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
                                  )}
                                >
                                  {src.label}
                                </button>
                              )
                            })}
                          </div>
                        ) : (
                          <span className="h-[21px] px-2 rounded-[5px] bg-[var(--tile-bg)] mp-text-ui font-medium text-[var(--fg-muted)] inline-flex items-center shrink-0">
                            {sourceOptions[0].label}
                          </span>
                        )}
                      </div>
                    )
                  })}

                  {/* 整理历史（紧随媒体搜索动作，对齐旧版 SearchBarDialog.vue；仅管理员可见） */}
                  {isSuperuser && (() => {
                    const optId = 'navbar-search-opt-history'
                    const optIdx = optionIndexById.get(optId) ?? -1
                    const isHighlighted = activeOptionIndex === optIdx
                    return (
                      <button
                        id={optId}
                        type="button"
                        role="option"
                        aria-selected={isHighlighted}
                        onMouseEnter={() => setActiveOptionIndex(optIdx)}
                        onClick={goHistorySearch}
                        className={cn(
                          'w-full rounded-[9px] px-2.5 py-2 flex items-center justify-between gap-2 text-left transition-colors cursor-pointer',
                          isHighlighted ? 'bg-[var(--tile-hover-bg)]' : 'hover:bg-[var(--tile-hover-bg)]',
                        )}
                      >
                        <span className="flex items-center gap-2 min-w-0">
                          <span className="h-7 w-7 rounded-[7px] bg-[var(--tile-bg)] text-[var(--fg-secondary)] flex items-center justify-center shrink-0">
                            <History className="h-3.5 w-3.5" />
                          </span>
                          <span className="min-w-0 block">
                            <span className="block text-[13px] font-medium text-[var(--fg-primary)]">整理历史</span>
                            <span className="block mp-text-ui text-[var(--fg-muted)] truncate">
                              搜索 <span className="text-[var(--accent-text)] font-medium">{trimmedQuery}</span>{' '}
                              相关的历史记录
                            </span>
                          </span>
                        </span>
                        <ChevronRight className="h-3.5 w-3.5 text-[var(--fg-muted)] shrink-0" />
                      </button>
                    )
                  })()}
                </div>

                {/* 2. 本地匹配的订阅 */}
                {matchedSubscribes.length > 0 && (
                  <div className="space-y-0.5 pt-2 border-t border-[var(--border-subtle)]">
                    <div className="px-2.5 pb-1 mp-text-ui font-semibold tracking-wide text-[var(--fg-muted)]">
                      匹配的订阅
                    </div>
                    {matchedSubscribes.map(sub => {
                      const optId = `navbar-search-opt-sub-${sub.id}`
                      const optIdx = optionIndexById.get(optId) ?? -1
                      const isHighlighted = activeOptionIndex === optIdx
                      return (
                        <button
                          key={sub.id}
                          id={optId}
                          type="button"
                          role="option"
                          aria-selected={isHighlighted}
                          onMouseEnter={() => setActiveOptionIndex(optIdx)}
                          onClick={() => goSubscribeItem(sub)}
                          className={cn(
                            'w-full rounded-[8px] px-2.5 py-1.5 flex items-center justify-between gap-2 text-left transition-colors cursor-pointer',
                            isHighlighted ? 'bg-[var(--tile-hover-bg)]' : 'hover:bg-[var(--tile-hover-bg)]',
                          )}
                        >
                          <span className="flex items-center gap-2 min-w-0">
                            <span className="h-7 w-7 rounded-[7px] bg-[var(--tile-bg)] text-[var(--fg-secondary)] flex items-center justify-center shrink-0">
                              {sub.type === '电影' ? <Film className="h-3.5 w-3.5" /> : <Tv className="h-3.5 w-3.5" />}
                            </span>
                            <span className="min-w-0 block">
                              <span className="block text-[13px] font-medium text-[var(--fg-primary)] truncate">
                                {sub.name}
                                {sub.season ? (
                                  <span className="ml-1.5 mp-text-ui text-[var(--fg-muted)]">
                                    第 {sub.season} 季
                                  </span>
                                ) : null}
                              </span>
                            </span>
                          </span>
                          <Badge tone="neutral">{sub.type || '订阅'}</Badge>
                        </button>
                      )
                    })}
                  </div>
                )}

                {/* 3. 本地匹配的功能菜单与快捷工具 */}
                {(matchedMenus.length > 0 || matchedTools.length > 0) && (
                  <div className="space-y-2 pt-2 border-t border-[var(--border-subtle)]">
                    {matchedMenus.length > 0 && (
                      <div className="space-y-1.5">
                        <div className="px-2.5 mp-text-ui font-semibold tracking-wide text-[var(--fg-muted)]">
                          功能菜单
                        </div>
                        <div className="px-1.5 flex flex-wrap gap-1.5">
                          {matchedMenus.map(item => {
                            const Icon = item.icon
                            const optId = `navbar-search-opt-menu-${item.to.replace(/[^a-z0-9]/gi, '-')}`
                            const optIdx = optionIndexById.get(optId) ?? -1
                            const isHighlighted = activeOptionIndex === optIdx
                            return (
                              <button
                                key={item.to}
                                id={optId}
                                type="button"
                                role="option"
                                aria-selected={isHighlighted}
                                data-active={isHighlighted || undefined}
                                onMouseEnter={() => setActiveOptionIndex(optIdx)}
                                onClick={() => goMenuPage(item.to)}
                                className={cn(
                                  'mp-tile h-7 px-2.5 inline-flex items-center gap-1.5 text-xs text-[var(--fg-primary)] cursor-pointer',
                                  isHighlighted && 'is-selected',
                                )}
                              >
                                <Icon className="h-3.5 w-3.5 text-[var(--accent-text)]" />
                                <span>{item.label}</span>
                              </button>
                            )
                          })}
                        </div>
                      </div>
                    )}
                    {matchedTools.length > 0 && (
                      <div className="space-y-1.5">
                        <div className="px-2.5 mp-text-ui font-semibold tracking-wide text-[var(--fg-muted)]">
                          快捷工具
                        </div>
                        <div className="px-1.5 flex flex-wrap gap-1.5">
                          {matchedTools.map(tool => {
                            const Icon = tool.icon
                            const optId = `navbar-search-opt-tool-${tool.id}`
                            const optIdx = optionIndexById.get(optId) ?? -1
                            const isHighlighted = activeOptionIndex === optIdx
                            return (
                              <button
                                key={tool.id}
                                id={optId}
                                type="button"
                                role="option"
                                aria-selected={isHighlighted}
                                data-active={isHighlighted || undefined}
                                onMouseEnter={() => setActiveOptionIndex(optIdx)}
                                onClick={() => {
                                  closeOverlay()
                                  onRunTool(tool)
                                }}
                                className={cn(
                                  'mp-tile h-7 px-2.5 inline-flex items-center gap-1.5 text-xs text-[var(--fg-primary)] cursor-pointer',
                                  isHighlighted && 'is-selected',
                                )}
                              >
                                <Icon className="h-3.5 w-3.5 text-[var(--accent-text)]" />
                                <span>{tool.label}</span>
                              </button>
                            )
                          })}
                        </div>
                      </div>
                    )}
                  </div>
                )}

                {/* 4. 底部独立区块：站点资源（仅管理员可见，普通成员不暴露站点资源搜索页） */}
                {isSuperuser && (
                <div className="space-y-0.5 pt-2 border-t border-[var(--border-subtle)]">
                  <div className="px-2.5 pb-1 mp-text-ui font-semibold tracking-wide text-[var(--fg-muted)]">
                    站点资源
                  </div>
                  {(() => {
                    const optId = 'navbar-search-opt-site-resource'
                    const optIdx = optionIndexById.get(optId) ?? -1
                    const isHighlighted = activeOptionIndex === optIdx
                    return (
                      <div
                        onMouseEnter={() => setActiveOptionIndex(optIdx)}
                        className={cn(
                          'rounded-[9px] px-2.5 py-2 flex items-center justify-between gap-2 transition-colors',
                          isHighlighted ? 'bg-[var(--tile-hover-bg)]' : 'hover:bg-[var(--tile-hover-bg)]',
                        )}
                      >
                        <button
                          id={optId}
                          type="button"
                          role="option"
                          aria-selected={isHighlighted}
                          onClick={() => goSiteResourceSearch()}
                          className="flex-1 min-w-0 flex items-center gap-2 text-left cursor-pointer outline-none focus-visible:ring-2 focus-visible:ring-[var(--accent-primary)] rounded-[6px]"
                        >
                          <span className="h-7 w-7 rounded-[7px] bg-[var(--tile-bg)] text-[var(--fg-secondary)] flex items-center justify-center shrink-0">
                            <Search className="h-3.5 w-3.5" />
                          </span>
                          <span className="min-w-0 block">
                            <span className="block text-[13px] font-medium text-[var(--fg-primary)] truncate">
                              搜索站点资源
                            </span>
                            <span className="block mp-text-ui text-[var(--fg-muted)] truncate">
                              搜索 <span className="text-[var(--accent-text)] font-medium">{trimmedQuery}</span>{' '}
                              相关资源
                            </span>
                          </span>
                        </button>
                        <button
                          type="button"
                          onClick={() => {
                            setDropdownOpen(false)
                            setSiteDialogOpen(true)
                          }}
                          className="h-[24px] px-2.5 rounded-[7px] bg-[var(--accent-soft)] text-[var(--accent-text)] hover:brightness-110 mp-text-ui font-medium inline-flex items-center gap-1 shrink-0 cursor-pointer transition-[background-color,color,filter]"
                        >
                          <SlidersHorizontal className="h-3 w-3" />
                          <span>选站</span>
                        </button>
                      </div>
                    )
                  })()}
                </div>
                )}
              </>
            ) : (
              <>
                {/* 最近搜索芯片（最多 5 条，支持单条删除/一键清空） */}
                {recentSearches.length > 0 && (
                  <div className="space-y-2 p-1">
                    <div className="px-1 flex items-center justify-between mp-text-ui font-medium text-[var(--fg-muted)]">
                      <span>最近搜索</span>
                      <button
                        type="button"
                        onClick={clearRecent}
                        className="mp-text-ui hover:text-[var(--fg-primary)] cursor-pointer"
                      >
                        清空
                      </button>
                    </div>
                    <div className="flex flex-wrap gap-1.5">
                      {recentSearches.map((term, idx) => {
                        const optId = `navbar-search-opt-recent-${idx}`
                        const optIdx = optionIndexById.get(optId) ?? -1
                        const isHighlighted = activeOptionIndex === optIdx
                        return (
                          <span
                            key={term}
                            onMouseEnter={() => setActiveOptionIndex(optIdx)}
                            className={cn(
                              'inline-flex items-center gap-1 h-7 pl-2.5 pr-1.5 rounded-[7px] text-xs text-[var(--fg-primary)]',
                              isHighlighted
                                ? 'bg-[var(--tile-hover-bg)] ring-1 ring-[var(--border-hairline)]'
                                : 'bg-[var(--tile-bg)] hover:bg-[var(--tile-hover-bg)]',
                            )}
                          >
                            <button
                              id={optId}
                              type="button"
                              role="option"
                              aria-selected={isHighlighted}
                              data-active={isHighlighted || undefined}
                              onClick={() => {
                                setQuery(term)
                                setDropdownOpen(true)
                                inputRef.current?.focus()
                              }}
                              className="inline-flex items-center gap-1.5 cursor-pointer"
                            >
                              <Clock className="h-3 w-3 text-[var(--fg-muted)]" />
                              <span>{term}</span>
                            </button>
                            <button
                              type="button"
                              onClick={() => removeRecent(term)}
                              aria-label={`移除 ${term}`}
                              className="p-0.5 rounded-md text-[var(--fg-muted)] hover:text-[var(--fg-primary)] cursor-pointer"
                            >
                              <X className="h-3 w-3" />
                            </button>
                          </span>
                        )
                      })}
                    </div>
                  </div>
                )}

                {/* 常用入口 */}
                <div className="space-y-2 p-1">
                  <div className="px-1 mp-text-ui font-medium text-[var(--fg-muted)]">常用入口</div>
                  <div className="grid grid-cols-3 gap-1.5">
                    {quickEntries.map(entry => {
                      const Icon = entry.icon
                      const optId = `navbar-search-opt-entry-${entry.to.replace(/[^a-z0-9]/gi, '-')}`
                      const optIdx = optionIndexById.get(optId) ?? -1
                      const isHighlighted = activeOptionIndex === optIdx
                      return (
                        <button
                          key={entry.to}
                          id={optId}
                          type="button"
                          role="option"
                          aria-selected={isHighlighted}
                          data-active={isHighlighted || undefined}
                          onMouseEnter={() => setActiveOptionIndex(optIdx)}
                          onClick={() => goMenuPage(entry.to)}
                          className={cn(
                            'mp-tile px-2.5 py-2 flex items-center gap-2 text-xs text-[var(--fg-primary)] cursor-pointer',
                            isHighlighted && 'is-selected',
                          )}
                        >
                          <Icon className="h-3.5 w-3.5 text-[var(--accent-text)] shrink-0" />
                          <span className="truncate">{entry.label}</span>
                        </button>
                      )
                    })}
                  </div>
                </div>
              </>
            )}
          </div>
        </div>
      )}

      {/* 站点与规则组选择弹窗（按需懒加载，避免未点击时进入首屏主包） */}
      {siteDialogOpen && (
        <Suspense fallback={null}>
          <LazySearchSiteDialog
            open={siteDialogOpen}
            onOpenChange={nextOpen => {
              if (!nextOpen) {
                lastDialogCloseAtRef.current = Date.now()
              }
              setSiteDialogOpen(nextOpen)
            }}
            initialRuleGroups={loadStoredSearchSelection()?.ruleGroups}
            onConfirm={(nextSites, nextRuleGroups) => {
              goSiteResourceSearch({ sites: nextSites, ruleGroups: nextRuleGroups })
            }}
          />
        </Suspense>
      )}
    </div>
  )
}

/**
 * 顶栏通知中心 Popover（420px/440px 宽，紧凑海报排版、语义分类微标、正文去空行浓缩摘要与点击原地平滑展开/收起）。
 */
function NotificationPopover({
  userKey,
  notificationQueryKey,
  notifications,
  extraNotifications,
  onSetExtraNotifications,
  hasMore,
  loadingMore,
  onLoadMore,
  onCleared,
}: {
  userKey: string
  notificationQueryKey: readonly [string, string, string]
  notifications: NotificationRecord[]
  extraNotifications: NotificationRecord[]
  onSetExtraNotifications: React.Dispatch<React.SetStateAction<NotificationRecord[]>>
  hasMore: boolean
  loadingMore: boolean
  onLoadMore: () => void
  onCleared: () => void
}) {
  const queryClient = useQueryClient()
  const popoverContentRef = useRef<HTMLDivElement>(null)
  const [tab, setTab] = useState<'all' | 'system' | 'media'>('all')
  const [expandedId, setExpandedId] = useState<string | null>(null)
  const [loadedImages, setLoadedImages] = useState<Record<string, boolean>>({})
  const [brokenImages, setBrokenImages] = useState<Record<string, boolean>>({})
  const [pendingClearScope, setPendingClearScope] = useState<null | 'all' | 'system' | 'media'>(null)
  const initialStored = useMemo(() => {
    try {
      return parseStoredNotifyReadState(localStorage.getItem(READ_NOTIFY_TS_KEY), userKey)
    } catch {
      return { ts: 0, readBeforeId: 0 }
    }
  }, [userKey])
  const [optimisticReadBeforeId, setOptimisticReadBeforeId] = useState<number>(initialStored.readBeforeId)
  const [optimisticReadIds, setOptimisticReadIds] = useState<Set<number>>(() => new Set())
  const [readAt, setReadAt] = useState<number>(initialStored.ts)

  // 多标签页同步已读水位线（按用户作用域校验并同步第二页及以后列表）
  useEffect(() => {
    if (typeof window === 'undefined') return
    const onStorage = (ev: StorageEvent) => {
      if (ev.key === READ_NOTIFY_TS_KEY && ev.newValue) {
        const parsed = parseStoredNotifyReadState(ev.newValue, userKey)
        if (parsed.ts > 0) {
          setReadAt(prev => Math.max(prev, parsed.ts))
        }
        if (parsed.readBeforeId > 0) {
          setOptimisticReadBeforeId(prev => Math.max(prev, parsed.readBeforeId))
          onSetExtraNotifications(prev =>
            prev.map(item =>
              typeof item.id === 'number' && item.id <= parsed.readBeforeId ? { ...item, read: true } : item,
            ),
          )
        }
        if (parsed.ts > 0 || parsed.readBeforeId > 0) {
          void queryClient.invalidateQueries({ queryKey: notificationQueryKey })
        }
      }
    }
    window.addEventListener('storage', onStorage)
    return () => window.removeEventListener('storage', onStorage)
  }, [notificationQueryKey, onSetExtraNotifications, queryClient, userKey])

  type MarkReadVars = { id?: number; up_to_id?: number; nextReadAt?: number; markAll?: boolean }
  const markReadMut = useMutation({
    mutationFn: async (vars: MarkReadVars) => {
      const payload: { id?: number; up_to_id?: number } =
        typeof vars.id === 'number' && vars.id > 0 ? { id: vars.id } : { up_to_id: vars.up_to_id || 0 }
      const res = await api.post<{
        success?: boolean
        message?: string
        data?: { read_before_id?: number; read_at?: number }
      }>('message/notification/read', payload)
      return assertApiSuccess(res, '标记已读失败')
    },
    onMutate: vars => {
      const prevCache = queryClient.getQueryData<NotificationRecord[]>(notificationQueryKey)
      const prevExtra = extraNotifications
      const prevReadAt = readAt
      const prevReadBeforeId = optimisticReadBeforeId

      if (typeof vars.id === 'number' && vars.id > 0) {
        const targetId = vars.id
        setOptimisticReadIds(prev => {
          if (prev.has(targetId)) return prev
          const next = new Set(prev)
          next.add(targetId)
          return next
        })
        queryClient.setQueryData<NotificationRecord[]>(notificationQueryKey, prev =>
          Array.isArray(prev) ? prev.map(item => (item.id === targetId ? { ...item, read: true } : item)) : prev,
        )
        onSetExtraNotifications(prev =>
          prev.map(item => (item.id === targetId ? { ...item, read: true } : item)),
        )
      } else if (vars.markAll) {
        const nextReadAt = vars.nextReadAt || Date.now()
        const upToId = vars.up_to_id || 0
        setReadAt(prev => Math.max(prev, nextReadAt))
        if (upToId > 0) {
          setOptimisticReadBeforeId(prev => Math.max(prev, upToId))
        }
        const applyAll = (list: NotificationRecord[]) =>
          list.map(item =>
            upToId <= 0 || (typeof item.id === 'number' && item.id <= upToId) ? { ...item, read: true } : item,
          )
        queryClient.setQueryData<NotificationRecord[]>(notificationQueryKey, prev =>
          Array.isArray(prev) ? applyAll(prev) : prev,
        )
        onSetExtraNotifications(applyAll)
      }

      return { prevCache, prevExtra, prevReadAt, prevReadBeforeId }
    },
    onSuccess: (res, vars) => {
      const serverReadBeforeId = Number(res?.data?.read_before_id || 0)
      const serverReadAtMs = Number(res?.data?.read_at || 0) * 1000
      if (serverReadBeforeId > 0) {
        setOptimisticReadBeforeId(prev => Math.max(prev, serverReadBeforeId))
      }
      const applySync = (list: NotificationRecord[]) =>
        list.map(item => {
          if (typeof vars.id === 'number' && vars.id > 0) {
            return item.id === vars.id ? { ...item, read: true } : item
          }
          const cutoffId = Math.max(vars.up_to_id || 0, serverReadBeforeId)
          if (cutoffId <= 0 || (typeof item.id === 'number' && item.id <= cutoffId)) {
            return { ...item, read: true }
          }
          return item
        })
      queryClient.setQueryData<NotificationRecord[]>(notificationQueryKey, prev =>
        Array.isArray(prev) ? applySync(prev) : prev,
      )
      onSetExtraNotifications(applySync)

      if (vars.markAll) {
        const syncedTs = Math.max(vars.nextReadAt || Date.now(), serverReadAtMs)
        const syncedCutoffId = Math.max(vars.up_to_id || 0, serverReadBeforeId)
        try {
          localStorage.setItem(
            READ_NOTIFY_TS_KEY,
            JSON.stringify({ ts: syncedTs, readBeforeId: syncedCutoffId, userKey }),
          )
        } catch {
          // ignore
        }
        toast.success('已全部标为已读')
      }
    },
    onError: (err, vars, ctx) => {
      if (typeof vars.id === 'number' && vars.id > 0) {
        const targetId = vars.id
        setOptimisticReadIds(prev => {
          if (!prev.has(targetId)) return prev
          const next = new Set(prev)
          next.delete(targetId)
          return next
        })
        const prevCacheItem = ctx?.prevCache?.find(i => i.id === targetId)
        queryClient.setQueryData<NotificationRecord[]>(notificationQueryKey, prev =>
          Array.isArray(prev)
            ? prev.map(item => (item.id === targetId ? { ...item, read: prevCacheItem?.read ?? false } : item))
            : prev,
        )
        const prevExtraItem = ctx?.prevExtra.find(i => i.id === targetId)
        onSetExtraNotifications(prev =>
          prev.map(item => (item.id === targetId ? { ...item, read: prevExtraItem?.read ?? false } : item)),
        )
      } else if (ctx) {
        setReadAt(ctx.prevReadAt)
        setOptimisticReadBeforeId(ctx.prevReadBeforeId)
        if (ctx.prevCache !== undefined) {
          queryClient.setQueryData<NotificationRecord[]>(notificationQueryKey, ctx.prevCache)
        }
        onSetExtraNotifications(ctx.prevExtra)
      }
      toast.error(err instanceof Error ? err.message : '标记已读失败')
    },
  })

  const clearMut = useMutation({
    mutationFn: async (scope: 'all' | 'system' | 'media') => {
      const res = await api.delete(`message/notification?scope=${encodeURIComponent(scope)}`)
      return assertApiSuccess(res, '清理失败')
    },
    onSuccess: () => {
      setPendingClearScope(null)
      setExpandedId(null)
      setBrokenImages({})
      setLoadedImages({})
      toast.success('已清理通知记录')
      onCleared()
      void queryClient.invalidateQueries({ queryKey: notificationQueryKey })
    },
    onError: err => toast.error(err instanceof Error ? err.message : '清理失败'),
  })

  const systemList = useMemo(() => notifications.filter(isSystemNotification), [notifications])
  const mediaList = useMemo(() => notifications.filter(n => !isSystemNotification(n)), [notifications])
  const filtered = tab === 'system' ? systemList : tab === 'media' ? mediaList : notifications

  const unreadCount = useMemo(
    () =>
      notifications.filter(n => isNotificationUnread(n, readAt, optimisticReadBeforeId, optimisticReadIds)).length,
    [notifications, readAt, optimisticReadBeforeId, optimisticReadIds],
  )
  const hasUnread = unreadCount > 0

  const markSingleRead = (msg: NotificationRecord) => {
    if (!isNotificationUnread(msg, readAt, optimisticReadBeforeId, optimisticReadIds)) return
    if (typeof msg.id === 'number' && msg.id > 0) {
      markReadMut.mutate({ id: msg.id })
    }
  }

  const markAllRead = () => {
    let maxLoadedId = optimisticReadBeforeId
    let maxLoadedTs = 0
    for (const item of notifications) {
      if (typeof item.id === 'number' && item.id > maxLoadedId) {
        maxLoadedId = item.id
      }
      const ts = parseNotificationTimestamp(item.date || item.reg_time, item.date_ts)
      if (ts > maxLoadedTs) maxLoadedTs = ts
    }
    const nextReadAt = Math.max(Date.now(), maxLoadedTs)
    markReadMut.mutate({ up_to_id: maxLoadedId, nextReadAt, markAll: true })
  }

  const clearScopeLabel =
    pendingClearScope === 'system' ? '系统消息' : pendingClearScope === 'media' ? '媒体消息' : '全部通知'

  const renderKeyCounts = new Map<string, number>()

  return (
    <Popover
      onOpenChange={open => {
        if (!open) {
          setPendingClearScope(null)
          setBrokenImages({})
          setLoadedImages({})
        }
      }}
    >
      <IconTooltip label="通知中心">
        <PopoverTrigger asChild>
          <button
            type="button"
            aria-label="打开通知中心"
            className="relative h-10 w-10 sm:h-[34px] sm:w-[34px] rounded-[8px] flex items-center justify-center text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] transition-colors cursor-pointer"
          >
            <Bell className="h-[18px] w-[18px]" />
            {hasUnread && (
              <span
                aria-hidden="true"
                className="absolute right-[9px] top-[9px] sm:right-[7px] sm:top-[7px] h-[7px] w-[7px] rounded-full bg-[var(--status-err-solid)] ring-2 ring-[var(--bg-canvas)]"
              />
            )}
          </button>
        </PopoverTrigger>
      </IconTooltip>
      <PopoverContent
        align="end"
        collisionPadding={12}
        aria-label="通知中心"
        onOpenAutoFocus={e => {
          e.preventDefault()
          popoverContentRef.current?.focus({ preventScroll: true })
        }}
        className="w-[min(420px,calc(100vw-24px))] sm:w-[440px] p-0 overflow-hidden"
      >
        <div ref={popoverContentRef} tabIndex={-1} className="outline-none">
        {/* 顶部清爽栏：标题 + 未读数徽章 + 一键全部已读 + 清空 */}
        <div className="px-3.5 py-2.5 border-b border-[var(--border-subtle)] flex items-center justify-between gap-2">
          <div className="flex items-center gap-2 min-w-0">
            <span className="text-sm font-semibold text-[var(--fg-primary)]">通知中心</span>
            {unreadCount > 0 ? (
              <Badge tone="accent">{unreadCount} 未读</Badge>
            ) : notifications.length > 0 ? (
              <Badge tone="neutral">{notifications.length}</Badge>
            ) : null}
          </div>
          <div className="flex items-center gap-1 shrink-0">
            <button
              type="button"
              onClick={markAllRead}
              disabled={!hasUnread || (markReadMut.isPending && Boolean(markReadMut.variables?.markAll))}
              title="全部标为已读"
              className="h-7 px-2 rounded-[6px] inline-flex items-center gap-1 mp-text-ui text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] disabled:opacity-40 disabled:pointer-events-none cursor-pointer transition-colors"
            >
              <CheckCheck className="h-3.5 w-3.5" aria-hidden="true" />
              <span>全部已读</span>
            </button>
            <DropdownMenu>
              <DropdownMenuTrigger asChild>
                <button
                  type="button"
                  title="清理通知"
                  aria-label="清理通知"
                  className="mp-touch-target h-7 w-7 rounded-[6px] inline-flex items-center justify-center text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--status-err)] cursor-pointer transition-colors"
                >
                  <Trash2 className="h-3.5 w-3.5" aria-hidden="true" />
                </button>
              </DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                <DropdownMenuItem onSelect={() => setPendingClearScope('system')}>
                  清理系统消息 ({systemList.length})
                </DropdownMenuItem>
                <DropdownMenuItem onSelect={() => setPendingClearScope('media')}>
                  清理媒体消息 ({mediaList.length})
                </DropdownMenuItem>
                <DropdownMenuSeparator />
                <DropdownMenuItem danger onSelect={() => setPendingClearScope('all')}>
                  清理全部 ({notifications.length})
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </div>
        </div>

        {/* 应用内二次确认清理条（零 window.confirm） */}
        {pendingClearScope && (
          <div className="px-3.5 py-2 bg-[var(--status-err-soft)] border-b border-[color-mix(in_srgb,var(--status-err)_28%,transparent)] flex items-center justify-between gap-2 text-xs">
            <span className="text-[var(--status-err)] font-medium">确认清理{clearScopeLabel}？</span>
            <div className="flex items-center gap-1.5 shrink-0">
              <Button size="xs" variant="ghost" disabled={clearMut.isPending} onClick={() => setPendingClearScope(null)}>
                取消
              </Button>
              <Button
                size="xs"
                variant="danger"
                loading={clearMut.isPending}
                onClick={() => clearMut.mutate(pendingClearScope)}
              >
                确认清理
              </Button>
            </div>
          </div>
        )}

        {/* 分组切换分段控件（带平滑滑块指示器） */}
        <div className="px-3 py-2 border-b border-[var(--border-subtle)]">
          <SegmentedControl<'all' | 'media' | 'system'>
            fullWidth
            size="sm"
            ariaLabel="通知分类切换"
            value={tab}
            onValueChange={setTab}
            options={[
              { value: 'all', label: '全部', badge: notifications.length },
              { value: 'media', label: '媒体消息', badge: mediaList.length },
              { value: 'system', label: '系统消息', badge: systemList.length },
            ]}
          />
        </div>

        {/* 通知列表正文 */}
        <div key={`notify-tab-${tab}`} className="max-h-[min(480px,60vh)] overflow-y-auto divide-y divide-[var(--mp-hairline)] mp-anim-tab-in">
          {filtered.length === 0 ? (
            <div className="py-10 text-center text-xs text-[var(--fg-muted)]">暂无通知消息</div>
          ) : (
            <>
              {filtered.map((msg, idx) => {
                const baseKey = getNotificationItemKey(msg, idx)
                const occ = renderKeyCounts.get(baseKey) || 0
                renderKeyCounts.set(baseKey, occ + 1)
                const key = occ === 0 ? baseKey : `${baseKey}#${occ}`
                const expanded = expandedId === key
                const unread = isNotificationUnread(msg, readAt, optimisticReadBeforeId, optimisticReadIds)
                const cat = getNotificationCategoryMeta(msg)
                const { title: displayTitle, link: titleLink } = formatNotificationTitle(msg.title)
                const { summary: summaryText, link: bodyLink } = formatNotificationSummary(msg.text)
                const fullText = formatNotificationExpandedText(msg.text)
                const itemLink = isSafeExternalHttpUrl(msg.link) ? msg.link!.trim() : titleLink || bodyLink
                const posterUrl = resolveNotificationPosterUrl(msg.image)
                const showPoster = Boolean(posterUrl && !brokenImages[key])
                const posterLoaded = Boolean(loadedImages[key])
                const canExpand = Boolean((fullText && (fullText.includes('\n') || fullText.length > 48)) || itemLink)

                return (
                  <div
                    key={key}
                    className={cn(
                      'transition-colors',
                      expanded ? 'bg-[var(--tile-bg)]' : 'hover:bg-[var(--tile-bg)]',
                    )}
                  >
                    <button
                      type="button"
                      aria-expanded={expanded}
                      onClick={() => {
                        setExpandedId(expanded ? null : key)
                        if (unread) markSingleRead(msg)
                      }}
                      className="w-full text-left px-3 py-2.5 flex items-start gap-2 cursor-pointer"
                    >
                      {/* 左侧海报 44×64（解码前柔和分类图标占位防灰框）或分类图标块 + 未读蓝紫微点 */}
                      <div className="relative shrink-0 mt-0.5">
                        <div
                          className={cn(
                            'relative overflow-hidden flex items-center justify-center',
                            showPoster
                              ? 'w-[44px] h-[64px] rounded-[6px] border border-[var(--border-hairline)]'
                              : 'w-[44px] h-[44px] rounded-[8px]',
                            cat.iconBgClass,
                          )}
                        >
                          {(!showPoster || !posterLoaded) && (
                            <span aria-hidden="true" className="flex items-center justify-center">
                              {cat.kind === 'download' ? (
                                <Download className="h-4 w-4" />
                              ) : cat.kind === 'subscribe' ? (
                                <Sparkles className="h-4 w-4" />
                              ) : cat.kind === 'system' ? (
                                <Bell className="h-4 w-4" />
                              ) : (
                                <Film className="h-4 w-4" />
                              )}
                            </span>
                          )}
                          {showPoster && (
                            <img
                              ref={el => {
                                if (!posterLoaded && el && el.complete && el.naturalWidth > 0) {
                                  setLoadedImages(prev => (prev[key] ? prev : { ...prev, [key]: true }))
                                }
                              }}
                              src={posterUrl}
                              alt=""
                              loading="lazy"
                              decoding="async"
                              onLoad={e => {
                                if (e.currentTarget.naturalWidth > 0) {
                                  setLoadedImages(prev => (prev[key] ? prev : { ...prev, [key]: true }))
                                } else {
                                  setBrokenImages(prev => (prev[key] ? prev : { ...prev, [key]: true }))
                                }
                              }}
                              onError={() => setBrokenImages(prev => (prev[key] ? prev : { ...prev, [key]: true }))}
                              className={cn(
                                'absolute inset-0 w-full h-full object-cover transition-opacity duration-150 motion-reduce:transition-none mp-privacy-media',
                                posterLoaded ? 'opacity-100' : 'opacity-0 pointer-events-none',
                              )}
                            />
                          )}
                        </div>
                        {unread && (
                          <span
                            aria-label="未读"
                            className="absolute -top-1 -left-1 h-2 w-2 rounded-full bg-[var(--accent-primary)] ring-2 ring-[var(--bg-elevated)]"
                          />
                        )}
                      </div>

                      {/* 右侧紧凑三行结构 */}
                      <div className="flex-1 min-w-0 space-y-1">
                        {/* 第 1 行：分类语义小徽标 + 渠道 + 相对时间靠右 */}
                        <div className="flex items-center justify-between gap-2 min-w-0">
                          <div className="flex items-center gap-1.5 min-w-0">
                            <span
                              className={cn(
                                'inline-flex items-center h-[18px] px-1.5 rounded-[4px] mp-text-ui font-medium leading-none shrink-0',
                                cat.badgeClass,
                              )}
                            >
                              {cat.label}
                            </span>
                            {msg.channel && (
                              <span className="mp-text-ui text-[var(--fg-muted)] truncate">{msg.channel}</span>
                            )}
                          </div>
                          <div className="flex items-center gap-1 shrink-0">
                            <span className="mp-text-ui text-[var(--fg-muted)] tabular-nums whitespace-nowrap">
                              {formatRelativeTime(msg.date_ts, msg.date || msg.reg_time)}
                            </span>
                            {canExpand && (
                              <ChevronDown
                                aria-hidden="true"
                                className={cn(
                                  'h-3 w-3 text-[var(--fg-muted)] transition-transform duration-150',
                                  expanded && 'rotate-180 text-[var(--accent-text)]',
                                )}
                              />
                            )}
                          </div>
                        </div>

                        {/* 第 2 行：清洗 Markdown 链接后的完整可读标题（2 行截断，展开后全显） */}
                        <div
                          className={cn(
                            'text-[13px] font-medium leading-snug text-[var(--fg-primary)] break-words mp-privacy',
                            !expanded && 'line-clamp-2',
                          )}
                        >
                          {displayTitle || msg.mtype || '系统通知'}
                        </div>

                        {/* 第 3 行：清洗去空行浓缩摘要，点击原地平滑展开完整正文 */}
                        {summaryText && (
                          <p
                            className={cn(
                              'text-xs text-[var(--fg-secondary)] leading-relaxed break-words mp-privacy',
                              expanded ? 'whitespace-pre-line pt-0.5 text-[var(--fg-primary)]/85' : 'line-clamp-2',
                            )}
                          >
                            {expanded ? fullText : summaryText}
                          </p>
                        )}
                      </div>
                    </button>
                    {expanded && itemLink && (
                      <div className="pr-3 pb-2.5 pl-[calc(44px+1.375rem)]">
                        <a
                          href={itemLink}
                          target="_blank"
                          rel="noopener noreferrer"
                          className="inline-flex items-center gap-1 mp-text-ui font-medium text-[var(--accent-text)] hover:underline"
                        >
                          <span>查看原链接</span>
                          <ExternalLink className="h-3 w-3" aria-hidden="true" />
                        </a>
                      </div>
                    )}
                  </div>
                )
              })}
              {hasMore && (
                <div className="p-3 text-center">
                  <Button size="xs" variant="secondary" loading={loadingMore} onClick={onLoadMore}>
                    加载更多
                  </Button>
                </div>
              )}
            </>
          )}
        </div>
        </div>
      </PopoverContent>
    </Popover>
  )
}

/** 关于弹窗：读取系统运行信息与版本构建信息 */
function AboutModal({
  open,
  onOpenChange,
  isSuperuser = true,
}: {
  open: boolean
  onOpenChange: (v: boolean) => void
  isSuperuser?: boolean
}) {
  const sysQ = useQuery({
    queryKey: ['dashboard', 'system', 'about'],
    queryFn: () =>
      api.get<{
        version?: string
        go_version?: string
        os?: string
        arch?: string
        hostname?: string
        goroutines?: number
        uptime_seconds?: number
      }>('dashboard/system'),
    enabled: open && isSuperuser,
    retry: false,
  })
  const sys = sysQ.data

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="sm">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <Info className="h-4 w-4 text-[var(--accent-text)]" />
            关于 MoviePilot NEO
          </DialogTitle>
        </DialogHeader>
        <DialogBody className="space-y-3">
          {sysQ.isLoading ? (
            <Skeleton className="h-32 w-full" />
          ) : (
            <Well padding="sm" className="divide-y divide-[var(--mp-hairline)] text-xs">
              {(
                [
                  ['软件版本', sys?.version || 'Neo-Go', false],
                  ['Go 运行时', sys?.go_version || 'Go', false],
                  ['系统架构', [sys?.os, sys?.arch].filter(Boolean).join('/') || '—', false],
                  ['主机名', sys?.hostname || '—', true],
                  ['运行时长', formatDuration(sys?.uptime_seconds), false],
                  ['活跃协程', String(sys?.goroutines ?? '—'), false],
                ] as Array<[string, string, boolean]>
              ).map(([k, v, isSensitive]) => (
                <div key={k} className="py-2 first:pt-0 last:pb-0 flex items-center justify-between gap-2">
                  <span className="text-[var(--fg-muted)]">{k}</span>
                  <span className={cn('text-[var(--fg-primary)] tabular-nums', isSensitive && 'mp-privacy')}>{v}</span>
                </div>
              ))}
            </Well>
          )}
          <div className="flex items-center justify-between text-xs text-[var(--fg-muted)]">
            <span>开源仓库</span>
            <a
              href="https://github.com/4Nest/moviepilot-neo-go"
              target="_blank"
              rel="noopener noreferrer"
              className="inline-flex items-center gap-1 text-[var(--accent-text)] hover:underline"
            >
              <span>4Nest/moviepilot-neo-go</span>
              <ExternalLink className="h-3 w-3" />
            </a>
          </div>
        </DialogBody>
        <DialogFooter>
          <Button variant="primary" size="sm" onClick={() => onOpenChange(false)}>
            关闭
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

/** 自定义 CSS 弹窗：实时注入 <style id="mp-custom-css"> 预览，仅保存时写回父态并同步 localStorage 与 /user/config/CustomCSS */
function CustomCssModal({
  open,
  value,
  onSaved,
  onOpenChange,
}: {
  open: boolean
  value: string
  onSaved: (next: string) => void
  onOpenChange: (v: boolean) => void
}) {
  const [draft, setDraft] = useState(value)

  useEffect(() => {
    if (open) setDraft(value)
  }, [open, value])

  const saveMut = useMutation({
    mutationFn: async (cssText: string) => {
      try {
        if (cssText.trim()) window.localStorage.setItem(CUSTOM_CSS_KEY, cssText)
        else window.localStorage.removeItem(CUSTOM_CSS_KEY)
      } catch {
        // ignore storage errors
      }
      applyCustomCssToHead(cssText)
      let remoteError: string | undefined
      try {
        const res = await api.post('user/config/CustomCSS', cssText)
        assertApiSuccess(res, '远端同步失败')
      } catch (err) {
        remoteError = err instanceof Error ? err.message : '远端同步失败'
      }
      return { cssText, remoteError }
    },
    onSuccess: ({ cssText, remoteError }) => {
      onSaved(cssText)
      if (remoteError) {
        toast.warning(`自定义 CSS 已在本地生效，但远端同步失败：${remoteError}`)
      } else {
        toast.success(cssText.trim() ? '自定义 CSS 已保存生效' : '已清空自定义 CSS')
      }
      onOpenChange(false)
    },
  })

  return (
    <Dialog
      open={open}
      onOpenChange={nextOpen => {
        if (!nextOpen) {
          if (saveMut.isPending) return
          applyCustomCssToHead(value)
        }
        onOpenChange(nextOpen)
      }}
    >
      <DialogContent size="lg">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <Code2 className="h-4 w-4 text-[var(--accent-text)]" />
            自定义 CSS
          </DialogTitle>
          <DialogDescription>即时预览，保存后仅对当前账号生效</DialogDescription>
        </DialogHeader>
        <DialogBody className="space-y-3">
          <Textarea
            rows={14}
            value={draft}
            onChange={e => {
              const next = e.target.value
              setDraft(next)
              applyCustomCssToHead(next)
            }}
            placeholder={'/* 示例：自定义页面圆角或字体 */\n:root {\n  /* --accent-primary: #8B7CF6; */\n}'}
            className="font-mono text-xs leading-5"
          />
        </DialogBody>
        <DialogFooter className="justify-between">
          <Button
            variant="ghost"
            size="sm"
            disabled={saveMut.isPending}
            onClick={() => {
              setDraft('')
              applyCustomCssToHead('')
            }}
          >
            清空样式
          </Button>
          <div className="flex items-center gap-2">
            <Button
              variant="ghost"
              size="sm"
              disabled={saveMut.isPending}
              onClick={() => {
                applyCustomCssToHead(value)
                onOpenChange(false)
              }}
            >
              取消
            </Button>
            <Button variant="primary" size="sm" loading={saveMut.isPending} onClick={() => saveMut.mutate(draft)}>
              保存生效
            </Button>
          </div>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

/** 站点认证快入口弹窗：查看认证状态、触发复验或直达站点页配置 */
function SiteAuthQuickModal({
  open,
  onOpenChange,
  isSuperuser = true,
}: {
  open: boolean
  onOpenChange: (v: boolean) => void
  isSuperuser?: boolean
}) {
  const navigate = useNavigate()
  const queryClient = useQueryClient()

  const authQ = useQuery({
    queryKey: ['site', 'auth', 'quick'],
    queryFn: async () => {
      const res = await api.get<{
        authenticated?: boolean
        auth_level?: number
        primary_site?: string
        backup_site?: string
        last_verified_at?: string
        status?: {
          authenticated?: boolean
          auth_level?: number
          primary_site?: string
          backup_site?: string
          last_verified_at?: string
        }
      }>('site/auth')
      return res?.status || res
    },
    enabled: open && isSuperuser,
    retry: false,
  })

  const reverifyMut = useMutation({
    mutationFn: async () => {
      const res = await api.post<{ success?: boolean; message?: string }>('site/auth/reverify')
      return assertApiSuccess(res, '认证复验失败')
    },
    onSuccess: res => {
      toast.success(res?.message || '站点认证复验成功')
      invalidateSiteAuthQueries(queryClient)
    },
    onError: err => toast.error(err instanceof Error ? err.message : '复验请求失败'),
  })

  const status = authQ.data

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="sm">
        <DialogHeader>
          <DialogTitle className="flex items-center gap-2">
            <KeyRound className="h-4 w-4 text-[var(--accent-text)]" />
            站点认证
          </DialogTitle>
        </DialogHeader>
        <DialogBody className="space-y-3">
          {authQ.isLoading ? (
            <Skeleton className="h-28 w-full" />
          ) : (
            <Well padding="sm" className="divide-y divide-[var(--mp-hairline)] text-xs">
              <div className="py-2 first:pt-0 flex items-center justify-between gap-2">
                <span className="text-[var(--fg-muted)]">认证状态</span>
                <StatusDot
                  status={status?.authenticated ? 'ok' : 'warn'}
                  label={status?.authenticated ? `已认证 · Lv.${status.auth_level ?? 1}` : '未认证'}
                />
              </div>
              <div className="py-2 flex items-center justify-between gap-2">
                <span className="text-[var(--fg-muted)]">主认证站点</span>
                <span className="text-[var(--fg-primary)] mp-privacy">{status?.primary_site || '—'}</span>
              </div>
              <div className="py-2 last:pb-0 flex items-center justify-between gap-2">
                <span className="text-[var(--fg-muted)]">上次验证</span>
                <span className="text-[var(--fg-primary)] tabular-nums">
                  {status?.last_verified_at ? formatRelativeTime(status.last_verified_at) : '—'}
                </span>
              </div>
            </Well>
          )}
          {!authQ.isLoading && status && !status.authenticated && (
            <InlineNote tone="warn">
              当前尚未完成站点认证，私有站点管理、资源搜索与自动订阅暂不可用，请点击下方前往站点配置完成认证。
            </InlineNote>
          )}
        </DialogBody>
        <DialogFooter className="justify-between">
          <Button
            variant={status && !status.authenticated ? 'primary' : 'ghost'}
            size="sm"
            onClick={() => {
              onOpenChange(false)
              navigate(SITE_AUTH_SETTINGS_PATH)
            }}
          >
            {status && !status.authenticated ? '前往配置站点认证' : '前往站点配置'}
          </Button>
          <Button
            variant={status && !status.authenticated ? 'secondary' : 'primary'}
            size="sm"
            loading={reverifyMut.isPending}
            onClick={() => reverifyMut.mutate()}
          >
            <ShieldCheck className="h-3.5 w-3.5" />
            立即复验
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}

/**
 * 桌面水平导航条（`navLayout === 'horizontal'` 时展示在 56px 顶栏下方，高 48px）。
 */
function HorizontalNavBar({
  containerTrackClass,
  navGroups,
}: {
  containerTrackClass: string
  navGroups: NavGroup[]
}) {
  const location = useLocation()
  const navigate = useNavigate()
  const [openGroupId, setOpenGroupId] = useState<string | null>(null)
  const triggerRefs = useRef<Record<string, HTMLButtonElement | null>>({})

  // 按 Escape 关闭当前展开的分组下拉，并将焦点归还至触发按钮
  useEffect(() => {
    if (!openGroupId) return
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.preventDefault()
        const closingId = openGroupId
        setOpenGroupId(null)
        triggerRefs.current[closingId]?.focus()
      }
    }
    window.addEventListener('keydown', onKeyDown)
    return () => window.removeEventListener('keydown', onKeyDown)
  }, [openGroupId])

  return (
    <nav aria-label="主导航" className="hidden xl:block bg-[var(--bg-canvas)] border-b border-[var(--border-subtle)]">
      <div className={cn(containerTrackClass, 'h-[48px] flex items-center gap-1')}>
        {navGroups.map(group => {
          const groupActive = group.items.some(item => isNavItemActive(item, location.pathname))
          // 单组“开始”直接平铺两项，其余 4 组采用悬停/点击下拉菜单
          if (!group.label) {
            return (
              <React.Fragment key={group.id}>
                {group.items.map(item => {
                  const Icon = item.icon
                  const active = isNavItemActive(item, location.pathname)
                  return (
                    <NavLink
                      key={item.key ?? item.to}
                      to={item.to}
                      end={item.exact}
                      className={cn(
                        'h-[34px] px-3 rounded-[8px] inline-flex items-center gap-2 text-[13px] border transition-[background-color,color,border-color,box-shadow]',
                        active
                          ? 'bg-[var(--mp-nav-pill-active-bg)] text-[var(--fg-primary)] font-semibold border-[var(--mp-nav-pill-active-border)] [box-shadow:var(--mp-nav-pill-active-shadow)]'
                          : 'border-transparent text-[var(--fg-secondary)] hover:bg-[var(--tile-bg)] hover:text-[var(--fg-primary)]',
                      )}
                    >
                      <Icon className={cn('h-4 w-4', active ? 'text-[var(--accent-text)]' : 'text-[var(--fg-muted)]')} />
                      <span>{item.label}</span>
                    </NavLink>
                  )
                })}
              </React.Fragment>
            )
          }

          const GroupIcon = group.items[0].icon
          const isOpen = openGroupId === group.id
          const menuId = `horizontal-nav-menu-${group.id}`

          return (
            <div
              key={group.id}
              className="relative"
              onMouseEnter={() => setOpenGroupId(group.id)}
              onMouseLeave={() => setOpenGroupId(curr => (curr === group.id ? null : curr))}
              onKeyDown={e => {
                if (e.key === 'Escape' && isOpen) {
                  e.preventDefault()
                  setOpenGroupId(null)
                  triggerRefs.current[group.id]?.focus()
                }
              }}
            >
              <button
                ref={el => {
                  triggerRefs.current[group.id] = el
                }}
                type="button"
                aria-expanded={isOpen}
                aria-haspopup="menu"
                aria-controls={isOpen ? menuId : undefined}
                onClick={() => setOpenGroupId(curr => (curr === group.id ? null : group.id))}
                className={cn(
                  'h-[34px] px-3 rounded-[8px] inline-flex items-center gap-1.5 text-[13px] border transition-[background-color,color,border-color,box-shadow] cursor-pointer',
                  groupActive
                    ? 'bg-[var(--mp-nav-pill-active-bg)] text-[var(--fg-primary)] font-semibold border-[var(--mp-nav-pill-active-border)] [box-shadow:var(--mp-nav-pill-active-shadow)]'
                    : 'border-transparent text-[var(--fg-secondary)] hover:bg-[var(--tile-bg)] hover:text-[var(--fg-primary)]',
                )}
              >
                <GroupIcon
                  className={cn('h-4 w-4', groupActive ? 'text-[var(--accent-text)]' : 'text-[var(--fg-muted)]')}
                />
                <span>{group.label}</span>
                <ChevronDown className={cn('h-3.5 w-3.5 text-[var(--fg-muted)] transition-transform', isOpen && 'rotate-180')} />
              </button>

              {isOpen && (
                <div className="absolute left-0 top-full pt-1.5 z-[var(--z-dropdown)]">
                  <div
                    id={menuId}
                    role="menu"
                    aria-label={`${group.label}导航菜单`}
                    className="min-w-[180px] rounded-[10px] bg-[var(--bg-elevated)] border border-[var(--border-hairline)] [box-shadow:var(--menu-shadow)] p-1.5 space-y-0.5"
                  >
                    {group.items.map(item => {
                      const Icon = item.icon
                      const active = isNavItemActive(item, location.pathname)
                      return (
                        <button
                          key={item.key ?? item.to}
                          type="button"
                          role="menuitem"
                          onClick={() => {
                            setOpenGroupId(null)
                            navigate(item.to)
                          }}
                          className={cn(
                            'w-full h-[34px] px-2.5 rounded-[8px] flex items-center gap-2 text-[13px] transition-colors cursor-pointer',
                            active
                              ? 'bg-[var(--accent-soft)] text-[var(--accent-text)] font-medium'
                              : 'text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)]',
                          )}
                        >
                          <Icon className="h-4 w-4 shrink-0" />
                          <span>{item.label}</span>
                        </button>
                      )
                    })}
                  </div>
                </div>
              )}
            </div>
          )
        })}
      </div>
    </nav>
  )
}

export function AppShell({ requireAuth = false }: { requireAuth?: boolean } = {}) {
  const navigate = useNavigate()
  const location = useLocation()
  const queryClient = useQueryClient()

  const [scrolled, setScrolled] = useState(false)
  const [loginEntrance, setLoginEntrance] = useState<boolean>(() => consumeLoginEntrance())
  const [avatarFailed, setAvatarFailed] = useState(false)
  const [overlayNavOpen, setOverlayNavOpen] = useState(false)
  const [activeShortcutModal, setActiveShortcutModal] = useState<ActiveShortcutModal>(null)
  const [aboutOpen, setAboutOpen] = useState(false)
  const [customCssOpen, setCustomCssOpen] = useState(false)
  const [sidebarEditorOpen, setSidebarEditorOpen] = useState(false)
  const [siteAuthOpen, setSiteAuthOpen] = useState(false)
  const [userMenuOpen, setUserMenuOpen] = useState(false)
  const [restartConfirmOpen, setRestartConfirmOpen] = useState(false)
  const [restartingOverlay, setRestartingOverlay] = useState(false)
  const [customCss, setCustomCss] = useState<string>(() => loadLocalCustomCss())
  const [extraNotifications, setExtraNotifications] = useState<NotificationRecord[]>([])
  const [notifyPage, setNotifyPage] = useState(1)
  const [notifyHasMore, setNotifyHasMore] = useState(false)
  const [notifyLoadingMore, setNotifyLoadingMore] = useState(false)
  const [uiMode, setUiMode] = useState<UIModeOption>(() => {
    try {
      const saved = localStorage.getItem(UI_MODE_KEY)
      if (saved === 'desktop' || saved === 'mobile' || saved === 'auto') return saved
    } catch {
      // ignore
    }
    return 'auto'
  })

  const token = useAuthStore(s => s.token)
  const user = useAuthStore(s => s.user)
  const hydrated = useAuthStore(s => s.hydrated)
  const logout = useAuthStore(s => s.logout)
  const isAuthRoute = location.pathname === '/login' || location.pathname.startsWith('/login/')
  const isAuthenticated = !isAuthRoute && Boolean(token || user)
  // 普通成员（is_superuser === false）跳过管理员专属轮询接口，消除首页 403 Toast；未显式注入 user 的单测场景保持兼容
  const isSuperuser = user ? Boolean(user.is_superuser) : true
  const userKey = user?.id != null ? `uid:${user.id}` : user?.name ? `user:${user.name}` : 'anon'
  const notificationQueryKey = useMemo(() => ['message', 'notification', userKey] as const, [userKey])

  const enabledPluginNavKeys = useUIStore(s => s.enabledPluginNavKeys)
  const hiddenSidebarItemIds = useUIStore(s => s.hiddenSidebarItemIds)
  const sidebarGroupOrder = useUIStore(s => s.sidebarGroupOrder)
  const sidebarItemOrder = useUIStore(s => s.sidebarItemOrder)

  const pluginNavQ = useQuery({
    queryKey: ['plugin', 'nav', userKey, isSuperuser],
    queryFn: () => api.get<PluginNavEntry[] | null>('plugin/nav'),
    enabled: isAuthenticated,
    staleTime: 30_000,
    refetchInterval: isSuperuser ? 30_000 : false,
    refetchIntervalInBackground: false,
  })
  const pluginEntries = isAuthenticated ? pluginNavQ.data : null
  const enabledPluginEntries = useMemo(
    () =>
      isSuperuser
        ? filterEnabledPluginEntries(pluginEntries, enabledPluginNavKeys)
        : (pluginEntries ?? []),
    [isSuperuser, pluginEntries, enabledPluginNavKeys],
  )
  const mobilePluginGroups = useMemo(
    () => mergePluginNavigation([], enabledPluginEntries),
    [enabledPluginEntries],
  )
  const visibleBaseGroups = useMemo(
    () =>
      NAV_GROUPS.map(g => ({
        ...g,
        items: g.items.filter(item => {
          if (!isSuperuser && item.adminOnly) return false
          return true
        }),
      })).filter(g => g.items.length > 0),
    [isSuperuser],
  )
  const visibleNavGroups = useMemo(
    () =>
      isSuperuser
        ? applySidebarPreferences(visibleBaseGroups, pluginEntries, {
            enabledPluginNavKeys,
            hiddenSidebarItemIds,
            sidebarGroupOrder,
            sidebarItemOrder,
          })
        : applyMemberSidebarPreferences(visibleBaseGroups, pluginEntries, {
            enabledPluginNavKeys,
            hiddenSidebarItemIds,
            sidebarGroupOrder,
            sidebarItemOrder,
          }),
    [isSuperuser, visibleBaseGroups, pluginEntries, enabledPluginNavKeys, hiddenSidebarItemIds, sidebarGroupOrder, sidebarItemOrder],
  )
  const visibleMobileTaskItems = useMemo(
    () => (isSuperuser ? MOBILE_MORE_TASK_ITEMS : []),
    [isSuperuser],
  )
  const visibleMobileMediaItems = useMemo(
    () => (isSuperuser ? MOBILE_MORE_MEDIA_ITEMS : MOBILE_MORE_MEDIA_ITEMS.filter(item => !item.adminOnly)),
    [isSuperuser],
  )
  const visibleMobileSystemItems = useMemo(
    () => (isSuperuser ? MOBILE_MORE_SYSTEM_ITEMS : []),
    [isSuperuser],
  )

  useEffect(() => {
    setExtraNotifications([])
    setNotifyPage(1)
    setNotifyHasMore(false)
  }, [userKey])

  useEffect(() => {
    setAvatarFailed(false)
  }, [user?.avatar])

  const themePreference = useUIStore(s => s.themePreference)
  const navLayout = useUIStore(s => s.navLayout)
  const contentWidth = useUIStore(s => s.contentWidth)
  const sidebarCollapsed = useUIStore(s => s.sidebarCollapsed)
  const sidebarWidth = useUIStore(s => s.sidebarWidth)
  const setSidebarWidth = useUIStore(s => s.setSidebarWidth)
  const toggleSidebar = useUIStore(s => s.toggleSidebar)
  const [draggingSidebarWidth, setDraggingSidebarWidth] = useState<number | null>(null)
  const privacyMode = useUIStore(s => s.privacyMode)
  const togglePrivacyMode = useUIStore(s => s.togglePrivacyMode)
  const customizerOpen = useUIStore(s => s.customizerOpen)
  const setCustomizerOpen = useUIStore(s => s.setCustomizerOpen)
  const [customizerMounted, setCustomizerMounted] = useState(customizerOpen)
  useEffect(() => {
    if (customizerOpen) setCustomizerMounted(true)
  }, [customizerOpen])
  const mobileMoreOpen = useUIStore(s => s.mobileMoreOpen)
  const setMobileMoreOpen = useUIStore(s => s.setMobileMoreOpen)
  const logModalOpen = useUIStore(s => s.logModal.open)
  const openLogModal = useUIStore(s => s.openLogModal)

  // 监测页面滚动 >5px 触发顶栏边界阴影
  useEffect(() => {
    const onScroll = () => setScrolled(window.scrollY > 5)
    onScroll()
    window.addEventListener('scroll', onScroll, { passive: true })
    return () => window.removeEventListener('scroll', onScroll)
  }, [])

  // 登录后「幕启舒展」三层错峰进场动画播完后自动释放标记，保持日常 sticky 与交互零开销
  useEffect(() => {
    if (!loginEntrance) return
    const timer = window.setTimeout(() => setLoginEntrance(false), 720)
    return () => window.clearTimeout(timer)
  }, [loginEntrance])

  // 路由切换时自动收起滑出式侧栏
  useEffect(() => {
    setOverlayNavOpen(false)
  }, [location.pathname])

  // 同步 UI 模式到根文档属性，驱动真实桌面/移动紧凑模式
  useEffect(() => {
    if (typeof document !== 'undefined') {
      document.documentElement.dataset.uiMode = uiMode
    }
  }, [uiMode])

  // 监听跨页面触发快捷弹窗事件（供 Dashboard 快捷工具卡复用顶栏弹窗）
  useEffect(() => {
    const handler = (e: Event) => {
      const detail = (e as CustomEvent<ActiveShortcutModal>).detail
      if (detail) setActiveShortcutModal(detail)
    }
    window.addEventListener('mp:open-shortcut', handler)
    return () => window.removeEventListener('mp:open-shortcut', handler)
  }, [])

  // 首次挂载时注入本地自定义 CSS；仅已认证状态才后台同步远端配置
  useEffect(() => {
    const localCss = loadLocalCustomCss()
    if (localCss) applyCustomCssToHead(localCss)
    if (!isAuthenticated) return
    let cancelled = false
    void api
      .get<{ data?: { value?: unknown } }>('user/config/CustomCSS')
      .then(res => {
        if (cancelled) return
        const remote = typeof res?.data?.value === 'string' ? res.data.value : ''
        if (remote && remote !== localCss) {
          setCustomCss(remote)
          applyCustomCssToHead(remote)
          try {
            window.localStorage.setItem(CUSTOM_CSS_KEY, remote)
          } catch {
            // ignore
          }
        }
      })
      .catch(() => {
        // 忽略未配置或测试桩失败
      })
    return () => {
      cancelled = true
    }
  }, [isAuthenticated])

  // 响应式视口探测：桌面端（>= 768px）隐藏移动端底栏，不为空队列移动端徽点无条件轮询
  const [isDesktopViewport, setIsDesktopViewport] = useState<boolean>(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return false
    return window.matchMedia('(min-width: 768px)').matches
  })

  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return
    const mql = window.matchMedia('(min-width: 768px)')
    const onChange = (e: MediaQueryListEvent) => setIsDesktopViewport(e.matches)
    setIsDesktopViewport(mql.matches)
    if (typeof mql.addEventListener === 'function') {
      mql.addEventListener('change', onChange)
      return () => mql.removeEventListener('change', onChange)
    }
    mql.addListener?.(onChange)
    return () => mql.removeListener?.(onChange)
  }, [])

  const logScopesQuery = useQuery({
    queryKey: LOGGING_SCOPES_QUERY_KEY,
    queryFn: () => api.get<RawLogScopesPayload>('system/logging/scopes'),
    enabled: isAuthenticated && isSuperuser,
    staleTime: 15_000,
    refetchInterval: isAuthenticated && isSuperuser ? 30000 : false,
    refetchIntervalInBackground: false,
    retry: false,
  })

  const notificationsQuery = useQuery({
    queryKey: notificationQueryKey,
    queryFn: () => api.get<NotificationRecord[]>('message/notification', { page: 1, count: 20 }),
    enabled: isAuthenticated,
    refetchInterval: isAuthenticated ? 45000 : false,
    refetchIntervalInBackground: false,
    retry: false,
  })

  // 活跃下载徽点仅在移动端视口或「更多」抽屉打开时启用，且复用 ['download', 'tasks', ''] 避免与下载页双发。
  const mobileActivityEnabled = isAuthenticated && isSuperuser && (!isDesktopViewport || mobileMoreOpen)
  const activeDownloadsQuery = useQuery({
    queryKey: ACTIVE_DOWNLOADS_QUERY_KEY,
    queryFn: async () => {
      try {
        const res = await api.get<Array<{ hash?: string; state?: string }>>('download/', { status: 'active' })
        return Array.isArray(res) ? res : []
      } catch {
        return []
      }
    },
    enabled: mobileActivityEnabled,
    staleTime: 10_000,
    refetchInterval: mobileActivityEnabled ? 30000 : false,
    refetchIntervalInBackground: false,
    retry: false,
  })
  const activeDownloadCount = activeDownloadsQuery.data?.length ?? 0
  const hasMoreActivity = activeDownloadCount > 0

  // 仅在打开用户菜单且为超管时惰性查询初始化向导状态（未登录/非超管或菜单关闭时不发请求）
  const setupWizardQuery = useQuery({
    queryKey: ['system', 'setup-wizard', 'menu-check'],
    queryFn: () =>
      api.get<{
        needs_setup?: boolean
        completed?: boolean
        data?: { needs_setup?: boolean; completed?: boolean }
      }>('system/setup-wizard'),
    enabled: isAuthenticated && isSuperuser && userMenuOpen,
    staleTime: 60_000,
    retry: false,
  })

  const showSetupWizardEntry = useMemo(() => {
    const raw = setupWizardQuery.data
    if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return false
    const payload = raw.data && typeof raw.data === 'object' ? raw.data : raw
    return payload.needs_setup === true || payload.completed === false
  }, [setupWizardQuery.data])

  useEffect(() => {
    if (notifyPage === 1 && Array.isArray(notificationsQuery.data)) {
      setNotifyHasMore(notificationsQuery.data.length >= 20)
    }
  }, [notificationsQuery.data, notifyPage])

  const errorCount1h = useMemo(() => normalizeLogScopesResponse(logScopesQuery.data).errorCount1h, [logScopesQuery.data])
  const notifications = useMemo(() => {
    const base = Array.isArray(notificationsQuery.data) ? notificationsQuery.data : []
    if (extraNotifications.length === 0) return base
    const seen = new Set(base.map((n, idx) => getNotificationItemKey(n, idx)))
    const merged = [...base]
    for (let i = 0; i < extraNotifications.length; i += 1) {
      const item = extraNotifications[i]
      const k = getNotificationItemKey(item, base.length + i)
      if (!seen.has(k)) {
        seen.add(k)
        merged.push(item)
      }
    }
    return merged
  }, [notificationsQuery.data, extraNotifications])

  const loadMoreNotifications = async () => {
    if (notifyLoadingMore) return
    const nextPage = notifyPage + 1
    setNotifyLoadingMore(true)
    try {
      const nextItems = await api.get<NotificationRecord[]>('message/notification', { page: nextPage, count: 20 })
      const arr = Array.isArray(nextItems) ? nextItems : []
      setExtraNotifications(prev => [...prev, ...arr])
      setNotifyPage(nextPage)
      setNotifyHasMore(arr.length >= 20)
    } catch {
      toast.error('加载更多通知失败')
    } finally {
      setNotifyLoadingMore(false)
    }
  }

  // 重启系统逻辑（应用内确认 + POST system/restart + 轮询 system/ping 恢复）
  const restartMut = useMutation({
    mutationFn: () => api.post<{ success?: boolean; message?: string }>('system/restart'),
    onSuccess: res => {
      const failureReason = getApiFailureReason(res, '重启系统失败')
      if (failureReason) {
        toast.error(failureReason)
        return
      }
      setRestartConfirmOpen(false)
      setRestartingOverlay(true)
    },
    onError: err => {
      // 若为 404/405 等明确服务端不支持响应则提示；若为网络断连（服务端正在重启）则进入轮询等待恢复
      const status = (err as { status?: number })?.status
      if (status && status >= 400 && status < 500) {
        toast.error(err instanceof Error ? err.message : '当前实例不支持接口重启')
        return
      }
      setRestartConfirmOpen(false)
      setRestartingOverlay(true)
    },
  })

  useEffect(() => {
    if (!restartingOverlay) return
    let active = true
    const timer = window.setInterval(async () => {
      try {
        const res = await api.get<{ success?: boolean }>('system/ping', undefined, { skipAuthRedirect: true })
        if (active && res?.success !== false) {
          window.clearInterval(timer)
          toast.success('服务已恢复，正在刷新页面')
          window.location.reload()
        }
      } catch {
        // 服务仍在重启中，继续轮询
      }
    }, 2000)
    return () => {
      active = false
      window.clearInterval(timer)
    }
  }, [restartingOverlay])

  const isForcedDesktop = uiMode === 'desktop'
  const isForcedMobile = uiMode === 'mobile'
  const isHorizontalDesktop = navLayout === 'horizontal' && !isForcedMobile
  const isCollapsed = navLayout === 'collapsed' || sidebarCollapsed
  const effectiveSidebarWidth = draggingSidebarWidth ?? sidebarWidth
  const desktopSidebarOffset = isHorizontalDesktop || isForcedMobile ? '0px' : isCollapsed ? '68px' : `${effectiveSidebarWidth}px`
  const sidebarOffsetClass =
    isHorizontalDesktop || isForcedMobile
      ? '[--mp-sidebar-offset:0px]'
      : isForcedDesktop
        ? isCollapsed
          ? '[--mp-sidebar-offset:68px]'
          : '[--mp-sidebar-offset:var(--mp-sidebar-w)]'
        : isCollapsed
          ? '[--mp-sidebar-offset:0px] xl:[--mp-sidebar-offset:68px]'
          : '[--mp-sidebar-offset:0px] xl:[--mp-sidebar-offset:var(--mp-sidebar-w)]'

  const startSidebarResize = (e: React.MouseEvent<HTMLDivElement>) => {
    if (isCollapsed) return
    e.preventDefault()
    const startX = e.clientX
    const startWidth = sidebarWidth
    let latestWidth = startWidth
    setDraggingSidebarWidth(startWidth)
    document.body.style.cursor = 'col-resize'
    document.body.style.userSelect = 'none'

    const onMove = (ev: MouseEvent) => {
      latestWidth = clampSidebarWidth(startWidth + (ev.clientX - startX))
      setDraggingSidebarWidth(latestWidth)
    }
    const onUp = () => {
      window.removeEventListener('mousemove', onMove)
      window.removeEventListener('mouseup', onUp)
      document.body.style.cursor = ''
      document.body.style.userSelect = ''
      setDraggingSidebarWidth(null)
      setSidebarWidth(latestWidth)
    }
    window.addEventListener('mousemove', onMove)
    window.addEventListener('mouseup', onUp)
  }
  const containerTrackClass = cn(
    'w-full mx-auto px-5 lg:px-7',
    isForcedMobile ? 'max-w-[768px] px-4' : getContentWidthClass(contentWidth),
  )

  // 将当前桌面侧栏宽度同步到 :root，供同级挂载的 ToastViewport 对齐主内容区中线
  useEffect(() => {
    if (typeof document === 'undefined') return
    document.documentElement.style.setProperty('--mp-sidebar-offset', desktopSidebarOffset)
    return () => {
      document.documentElement.style.removeProperty('--mp-sidebar-offset')
    }
  }, [desktopSidebarOffset])

  const handleUIModeChange = (mode: UIModeOption) => {
    setUiMode(mode)
    try {
      localStorage.setItem(UI_MODE_KEY, mode)
    } catch {
      // ignore
    }
    toast.info(`已切换 UI 模式：${mode === 'auto' ? '自动' : mode === 'desktop' ? '桌面' : '移动'}`)
  }

  const handleLogout = async () => {
    try {
      window.localStorage.removeItem(READ_NOTIFY_TS_KEY)
    } catch {
      // ignore
    }
    setExtraNotifications([])
    setNotifyPage(1)
    setNotifyHasMore(false)
    queryClient.clear()
    await logout()
    navigate('/login', { replace: true })
  }

  const runShortcutTool = (tool: ShortcutTool) => {
    if (tool.action.kind === 'modal') {
      setActiveShortcutModal(tool.action.modal)
    } else {
      navigate(tool.action.to)
    }
  }

  const appearanceSummary = `${
    themePreference === 'system' ? '自动' : themePreference === 'light' ? '浅色' : '暗色'
  } · ${navLayout === 'horizontal' ? '水平' : isCollapsed ? '折叠' : '垂直'}`

  const currentPageLabel = useMemo(() => resolveCurrentPageLabel(location.pathname), [location.pathname])
  const showDesktopCollapsedAnchor = !isHorizontalDesktop && !isForcedMobile && isCollapsed

  // 未登录首屏零 401 门卫：在渲染受保护子路由与运行期轮询查询前直接重定向至 /login
  if (requireAuth && !isAuthenticated) {
    if (!hydrated) return null
    return <Navigate to="/login" replace state={{ from: `${location.pathname}${location.search}` }} />
  }

  const homePath = isSuperuser ? '/' : '/recommend'
  const mobilePrimaryTabs = isSuperuser ? MOBILE_PRIMARY_TABS : MOBILE_MEMBER_PRIMARY_TABS

  // 普通成员访问管理员专属路由（含仪表板与搜索结果页）时直接重定向至 /recommend
  if (isAuthenticated && !isSuperuser && isAdminOnlyPathname(location.pathname)) {
    return <Navigate to="/recommend" replace />
  }

  const renderSidebarNavItems = (collapsed: boolean, onSelectItem?: () => void, navLabel = '主导航') => (
    <nav aria-label={navLabel} className="flex-1 min-h-0 overflow-y-auto pt-1.5 pb-4">
      {visibleNavGroups.length === 0 && (
        <div className={cn('px-3 py-4 text-center', collapsed && 'px-1.5')}>
          <button
            type="button"
            onClick={() => {
              onSelectItem?.()
              setSidebarEditorOpen(true)
            }}
            aria-label="编辑侧边栏"
            title="编辑侧边栏"
            className={cn(
              'w-full rounded-[8px] border border-dashed border-[var(--border-strong)] text-xs text-[var(--fg-muted)] hover:text-[var(--fg-primary)] hover:bg-[var(--tile-bg)] transition-colors cursor-pointer inline-flex items-center justify-center gap-1.5',
              collapsed ? 'h-9 px-0' : 'h-9 px-2.5',
            )}
          >
            <PanelLeft className="h-3.5 w-3.5 shrink-0" />
            {!collapsed && <span>编辑侧边栏</span>}
          </button>
        </div>
      )}
      {visibleNavGroups.map((group, groupIdx) => (
        <div key={group.id}>
          {group.label &&
            (collapsed ? (
              <div className="my-2.5 flex items-center justify-center gap-1 px-3" aria-hidden="true">
                <span className="h-px flex-1 bg-[var(--mp-hairline)]" />
                <span className="mp-text-ui font-medium text-[var(--fg-muted)] leading-none">{group.label}</span>
                <span className="h-px flex-1 bg-[var(--mp-hairline)]" />
              </div>
            ) : (
              <div
                className={cn(
                  'h-[19px] px-[20px] mb-[3px] flex items-center mp-text-ui font-semibold tracking-[0.02em] text-[var(--fg-muted)]',
                  groupIdx > 0 && 'mt-[10px]',
                )}
              >
                {group.label}
              </div>
            ))}
          <div className="space-y-0.5">
            {group.items.map(item => {
              const Icon = item.icon
              const active = isNavItemActive(item, location.pathname)
              const linkNode = (
                <Link
                  to={item.to}
                  onClick={onSelectItem}
                  title={collapsed ? item.label : undefined}
                  aria-label={collapsed ? item.label : undefined}
                  className={cn(
                    'group h-[33px] mx-[10px] px-[10px] rounded-[8px] flex items-center text-sm font-medium border transition-[background-color,color,border-color,box-shadow] duration-150',
                    collapsed && 'justify-center px-0',
                    active
                      ? 'bg-[var(--mp-nav-pill-active-bg)] text-[var(--fg-primary)] font-semibold border-[var(--mp-nav-pill-active-border)] [box-shadow:var(--mp-nav-pill-active-shadow)]'
                      : 'border-transparent text-[var(--fg-secondary)] hover:bg-[var(--tile-bg)] hover:text-[var(--fg-primary)]',
                  )}
                >
                  <Icon
                    className={cn(
                      'h-[17px] w-[17px] shrink-0 transition-colors',
                      !collapsed && 'mr-[10px]',
                      active ? 'text-[var(--accent-text)]' : 'text-[var(--fg-muted)] group-hover:text-[var(--fg-secondary)]',
                    )}
                  />
                  {!collapsed && <span className="truncate">{item.label}</span>}
                </Link>
              )
              return (
                <IconTooltip key={item.key ?? item.to} label={item.label} side="right" enabled={collapsed}>
                  {linkNode}
                </IconTooltip>
              )
            })}
          </div>
        </div>
      ))}
    </nav>
  )

  return (
    <TooltipProvider delayDuration={200}>
    <div
      data-login-entrance={loginEntrance ? 'true' : undefined}
      style={{ '--mp-sidebar-w': `${effectiveSidebarWidth}px` } as React.CSSProperties}
      className={cn('min-h-dvh flex bg-[var(--bg-canvas)] text-[var(--fg-primary)]', sidebarOffsetClass)}
    >
      {/* 键盘无障碍 Skip-to-content 链接：Tab 聚焦立即可见，回车直达主内容区 */}
      <a
        href="#main-content"
        className="sr-only focus:not-sr-only focus:fixed focus:top-2 focus:left-2 focus:z-[var(--z-system)] focus:px-3 focus:py-2 focus:rounded-[8px] focus:bg-[var(--bg-elevated)] focus:text-[var(--fg-primary)] focus:border focus:border-[var(--accent-primary)] focus:text-xs focus:font-medium focus:[box-shadow:var(--overlay-shadow)]"
      >
        跳至主内容
      </a>

      {/* 桌面固定左侧边栏（垂直/折叠布局，自动模式 >=1280px 展示，桌面模式常驻，移动模式隐藏） */}
      {!isHorizontalDesktop && !isForcedMobile && (
        <aside
          style={{ width: isCollapsed ? 68 : effectiveSidebarWidth }}
          className={cn(
            'relative flex-col shrink-0 bg-[var(--bg-sidebar)] border-r border-[var(--border-subtle)] sticky top-0 h-dvh pt-[var(--safe-top)] pb-[var(--safe-bottom)] pl-[var(--safe-left)]',
            draggingSidebarWidth === null && 'transition-[width] duration-150',
            isForcedDesktop ? 'flex' : 'hidden xl:flex',
            loginEntrance && 'mp-entrance-sidebar',
          )}
        >
          {/* 顶部 56px 品牌区：居中 NeoLogoMark (28×28) + NEO */}
          <div className="h-[56px] shrink-0 flex items-center justify-center px-3">
            <Link to={homePath} className="inline-flex items-center justify-center gap-[9px] text-[var(--fg-primary)]">
              <NeoLogoMark
                className={cn(
                  'shrink-0 transition-[width,height]',
                  isCollapsed ? 'h-[30px] w-[30px]' : 'h-[28px] w-[28px]',
                )}
              />
              {!isCollapsed && (
                <span className="text-base font-bold tracking-[0.08em] leading-none">NEO</span>
              )}
            </Link>
          </div>

          {renderSidebarNavItems(isCollapsed, undefined, '主导航')}

          {/* 底部 .nav-collapse-footer 折叠键 */}
          <div
            className={cn(
              'shrink-0 border-t border-[var(--mp-hairline)] py-2 px-3 flex items-center',
              isCollapsed ? 'justify-center' : 'justify-end',
            )}
          >
            <IconTooltip label={isCollapsed ? '展开侧边栏' : '折叠侧边栏'} side="right">
              <button
                type="button"
                onClick={toggleSidebar}
                aria-label={isCollapsed ? '展开侧边栏' : '折叠侧边栏'}
                className="h-[30px] w-[30px] rounded-[8px] flex items-center justify-center text-[var(--fg-muted)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] transition-colors cursor-pointer"
              >
                {isCollapsed ? <ChevronRight className="h-4 w-4" /> : <ChevronLeft className="h-4 w-4" />}
              </button>
            </IconTooltip>
          </div>
          {/* 右侧无感拖拽调宽手柄（展开态可用，悬停亮起 2px 强调色发丝线，双击恢复默认 260px） */}
          {!isCollapsed && (
            <div
              role="separator"
              aria-orientation="vertical"
              aria-label="调节侧边栏宽度"
              aria-valuemin={MIN_SIDEBAR_WIDTH}
              aria-valuemax={MAX_SIDEBAR_WIDTH}
              aria-valuenow={effectiveSidebarWidth}
              tabIndex={0}
              title="拖拽调节侧边栏宽度，双击恢复默认"
              onMouseDown={startSidebarResize}
              onDoubleClick={() => setSidebarWidth(DEFAULT_SIDEBAR_WIDTH)}
              onKeyDown={e => {
                if (e.key === 'ArrowRight') {
                  e.preventDefault()
                  setSidebarWidth(sidebarWidth + 8)
                } else if (e.key === 'ArrowLeft') {
                  e.preventDefault()
                  setSidebarWidth(sidebarWidth - 8)
                } else if (e.key === 'Home') {
                  e.preventDefault()
                  setSidebarWidth(DEFAULT_SIDEBAR_WIDTH)
                }
              }}
              className="group/resize absolute top-0 bottom-0 -right-[3px] z-20 w-[6px] cursor-col-resize select-none focus-visible:outline-none"
            >
              <span
                aria-hidden="true"
                className={cn(
                  'pointer-events-none absolute inset-y-0 left-[2px] w-[2px] rounded-full transition-colors duration-150',
                  draggingSidebarWidth !== null
                    ? 'bg-[var(--accent-primary)]'
                    : 'bg-transparent group-hover/resize:bg-[var(--accent-primary)]/70 group-focus-visible/resize:bg-[var(--accent-primary)]',
                )}
              />
            </div>
          )}
        </aside>
      )}

      {/* 小屏/平板/强制移动模式滑出式左侧导航抽屉 */}
      {overlayNavOpen && (
        <div className={cn('fixed inset-0 z-[var(--z-drawer)]', !isForcedMobile && 'xl:hidden')}>
          <div
            className="absolute inset-0 bg-[var(--overlay-scrim)] mp-anim-fade-in"
            onClick={() => setOverlayNavOpen(false)}
            aria-hidden="true"
          />
          <aside className="relative z-10 flex flex-col w-[260px] max-w-[82vw] h-full bg-[var(--bg-sidebar)] border-r border-[var(--border-subtle)] [box-shadow:var(--overlay-shadow)] pt-[calc(var(--safe-top)+var(--pwa-top-buffer,0px))] pb-[var(--safe-bottom)] pl-[var(--safe-left)] mp-anim-drawer-left">
            <div className="h-[56px] shrink-0 px-4 flex items-center justify-between border-b border-[var(--border-subtle)]">
              <Link
                to={homePath}
                onClick={() => setOverlayNavOpen(false)}
                className="inline-flex items-center gap-[9px] text-[var(--fg-primary)]"
              >
                <NeoLogoMark className="h-[28px] w-[28px]" />
                <span className="text-base font-bold tracking-[0.08em] leading-none">NEO</span>
              </Link>
              <IconTooltip label="关闭导航">
                <button
                  type="button"
                  onClick={() => setOverlayNavOpen(false)}
                  aria-label="关闭导航"
                  className="h-10 w-10 rounded-[8px] flex items-center justify-center text-[var(--fg-muted)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] cursor-pointer"
                >
                  <X className="h-4 w-4" />
                </button>
              </IconTooltip>
            </div>
            {renderSidebarNavItems(false, () => setOverlayNavOpen(false), '侧边导航')}
          </aside>
        </div>
      )}

      {/* 右侧主区域 */}
      <div className="flex-1 min-w-0 flex flex-col min-h-dvh">
        {/* 固定实色顶栏（零 backdrop-filter，完整延展覆盖 iOS 26 顶部安全区与 Liquid Glass 状态栏衬底，严格双轨居中对齐） */}
        <header
          className={cn(
            'sticky top-0 z-[var(--z-dropdown)] bg-[var(--bg-canvas)] border-b transition-[box-shadow,border-color] duration-150 pt-[calc(var(--safe-top)+var(--pwa-top-buffer,0px))] pl-[var(--safe-left)] pr-[var(--safe-right)]',
            scrolled
              ? 'border-[var(--border-hairline)] [box-shadow:var(--mp-navbar-scrolled-shadow)]'
              : 'border-[var(--border-subtle)]',
            loginEntrance && 'mp-entrance-topbar',
          )}
        >
          {/* 第一行：主顶栏 56px */}
          <div className={cn(containerTrackClass, 'relative h-[56px] flex items-center justify-between gap-2 sm:gap-3')}>
            <div className="flex items-center gap-1.5 sm:gap-2 min-w-0 flex-1">
              {/* 移动/平板汉堡按钮（桌面强制模式隐藏，移动强制模式常显，移动端 ≥40px 触摸热区） */}
              {!isForcedDesktop && (
                <IconTooltip label="打开导航菜单">
                  <button
                    type="button"
                    onClick={() => setOverlayNavOpen(true)}
                    aria-label="打开导航菜单"
                    className={cn(
                      'h-10 w-10 sm:h-[34px] sm:w-[34px] rounded-[8px] items-center justify-center text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] shrink-0 cursor-pointer',
                      isForcedMobile ? 'hidden' : 'hidden lg:flex xl:hidden',
                    )}
                  >
                    <Menu className="h-[19px] w-[19px]" />
                  </button>
                </IconTooltip>
              )}

              {/* 水平导航模式时在顶栏最左展示品牌标志 */}
              {isHorizontalDesktop && (
                <Link
                  to={homePath}
                  className="hidden xl:inline-flex items-center gap-[9px] mr-3 text-[var(--fg-primary)] shrink-0"
                >
                  <NeoLogoMark className="h-[28px] w-[28px]" />
                  <span className="text-base font-bold tracking-[0.08em] leading-none">NEO</span>
                </Link>
              )}

              {/* 桌面侧栏折叠态紧凑当前页名称锚点（移动端由页面 h1/HeaderTab 承载，避免 390px 顶栏单字截断） */}
              {showDesktopCollapsedAnchor && (
                <div
                  data-testid="navbar-current-page"
                  className={cn(
                    'items-center gap-2 min-w-0 shrink-0',
                    isForcedDesktop ? 'inline-flex' : 'hidden xl:inline-flex',
                  )}
                >
                  <span className="text-[13px] font-semibold text-[var(--fg-primary)] truncate max-w-[140px]">
                    {currentPageLabel}
                  </span>
                  <span aria-hidden="true" className="h-4 w-px bg-[var(--border-hairline)] shrink-0" />
                </div>
              )}

              {/* 原生行内凹槽搜索栏（聚焦下拉卡，含 ⌘K 直达工具） */}
              <NavbarInlineSearch
                onRunTool={runShortcutTool}
                isSuperuser={isSuperuser}
              />
            </div>

            {/* 顶栏右侧动作区：管理员展示工具/日志/隐私/通知/头像；普通成员隐藏管理专属的工具与日志入口 */}
            <div className="flex items-center gap-1 sm:gap-1.5 shrink-0">
              {isSuperuser && (
                <>
                  {/* 1. 「工具」下拉菜单（移动端收纳于「更多」抽屉） */}
                  <ShortcutToolsMenu onRunTool={runShortcutTool} className="hidden sm:inline-flex" />

                  {/* 快捷工具与系统状态图标组之间的 1px 竖向发丝分隔线 */}
                  <span
                    aria-hidden="true"
                    data-testid="navbar-tools-divider"
                    className="hidden sm:block h-4 w-px bg-[var(--border-hairline)] mx-0.5 shrink-0"
                  />

                  {/* 2. 实时日志弹窗（桌面/平板外显，移动端收纳于「更多」抽屉） */}
                  <IconTooltip label="实时日志">
                    <button
                      type="button"
                      onClick={() => openLogModal({ scope: 'all' })}
                      aria-label="打开实时日志弹窗"
                      className="relative hidden sm:inline-flex h-10 w-10 sm:h-[34px] sm:w-[34px] rounded-[8px] items-center justify-center text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)] transition-colors cursor-pointer"
                    >
                      <ScrollText className="h-[18px] w-[18px]" />
                      {errorCount1h > 0 && (
                        <span
                          title={`${errorCount1h} 条未读日志错误`}
                          className="absolute -top-0.5 -right-0.5 min-w-[16px] h-[16px] px-1 rounded-full bg-[var(--status-err-solid)] ring-2 ring-[var(--bg-surface)] text-white mp-text-ui leading-none font-semibold tabular-nums flex items-center justify-center"
                        >
                          {errorCount1h > 99 ? '99+' : errorCount1h}
                        </span>
                      )}
                    </button>
                  </IconTooltip>
                </>
              )}

              {/* 3. 全局隐私高斯模糊开关（桌面/平板外显，移动端收纳于「更多」抽屉） */}
              <IconTooltip label={privacyMode ? '关闭隐私模式' : '开启隐私模式'}>
                <button
                  type="button"
                  onClick={togglePrivacyMode}
                  aria-pressed={privacyMode}
                  aria-label={privacyMode ? '关闭隐私模式' : '开启隐私模式'}
                  className={cn(
                    'relative hidden sm:inline-flex h-10 w-10 sm:h-[34px] sm:w-[34px] rounded-[8px] items-center justify-center transition-colors cursor-pointer',
                    privacyMode
                      ? 'bg-[var(--accent-soft)] text-[var(--accent-text)] ring-1 ring-[color-mix(in_srgb,var(--accent-primary)_35%,transparent)]'
                      : 'text-[var(--fg-secondary)] hover:bg-[var(--tile-hover-bg)] hover:text-[var(--fg-primary)]',
                  )}
                >
                  {privacyMode ? <EyeOff className="h-[18px] w-[18px]" /> : <Eye className="h-[18px] w-[18px]" />}
                  {privacyMode && (
                    <span
                      aria-hidden="true"
                      className="absolute right-[8px] top-[8px] sm:right-[6px] sm:top-[6px] h-[6px] w-[6px] rounded-full bg-[var(--accent-primary)] mp-dot-pulse"
                    />
                  )}
                </button>
              </IconTooltip>

              {/* 4. 通知中心 */}
              <NotificationPopover
                key={userKey}
                userKey={userKey}
                notificationQueryKey={notificationQueryKey}
                notifications={notifications}
                extraNotifications={extraNotifications}
                onSetExtraNotifications={setExtraNotifications}
                hasMore={notifyHasMore}
                loadingMore={notifyLoadingMore}
                onLoadMore={() => void loadMoreNotifications()}
                onCleared={() => {
                  setExtraNotifications([])
                  setNotifyPage(1)
                  setNotifyHasMore(false)
                }}
              />

              {/* 5. 用户头像菜单（三组分隔：账号 / 界面外观 / 系统维护） */}
              <DropdownMenu open={userMenuOpen} onOpenChange={setUserMenuOpen}>
                <IconTooltip label="用户菜单">
                  <DropdownMenuTrigger asChild>
                    <button
                      type="button"
                      aria-label="用户菜单"
                      className="ml-0.5 h-10 w-10 sm:h-[34px] sm:w-[34px] rounded-full flex items-center justify-center hover:ring-2 hover:ring-[var(--border-strong)] transition-shadow cursor-pointer"
                    >
                      {user?.avatar && !avatarFailed ? (
                        <span className="h-[32px] w-[32px] rounded-full overflow-hidden border border-[var(--mp-hairline)] inline-flex items-center justify-center shrink-0">
                          <img
                            src={user.avatar}
                            alt={user.nickname || user.name || 'admin'}
                            onError={() => setAvatarFailed(true)}
                            className="h-full w-full object-cover mp-privacy-media"
                          />
                        </span>
                      ) : (
                        <span className="h-[32px] w-[32px] rounded-full bg-[var(--accent-soft)] text-[var(--accent-text)] border border-[var(--mp-hairline)] text-xs font-semibold flex items-center justify-center mp-privacy">
                          {(user?.nickname || user?.name || 'A').slice(0, 1).toUpperCase()}
                        </span>
                      )}
                    </button>
                  </DropdownMenuTrigger>
                </IconTooltip>
                <DropdownMenuContent align="end" className="w-[244px] p-1.5">
                  {/* 顶部 40px 头像与角色 */}
                  <div className="px-2 py-2 flex items-center gap-2">
                    {user?.avatar && !avatarFailed ? (
                      <span className="h-[40px] w-[40px] rounded-full overflow-hidden border border-[var(--mp-hairline)] inline-flex items-center justify-center shrink-0">
                        <img
                          src={user.avatar}
                          alt={user.nickname || user.name || 'admin'}
                          onError={() => setAvatarFailed(true)}
                          className="h-full w-full object-cover mp-privacy-media"
                        />
                      </span>
                    ) : (
                      <span className="h-[40px] w-[40px] rounded-full bg-[var(--accent-soft)] text-[var(--accent-text)] text-sm font-semibold flex items-center justify-center shrink-0 mp-privacy">
                        {(user?.nickname || user?.name || 'A').slice(0, 1).toUpperCase()}
                      </span>
                    )}
                    <div className="min-w-0">
                      <div className="text-sm font-semibold text-[var(--fg-primary)] truncate mp-privacy">
                        {user?.nickname || user?.name || 'admin'}
                      </div>
                      <div className="text-xs text-[var(--fg-muted)]">
                        {user?.is_superuser ? '超级管理员' : '普通成员'}
                      </div>
                    </div>
                  </div>
                  <DropdownMenuSeparator />

                  {/* 分组 1：账号 */}
                  <div className="px-2 pt-1 pb-0.5 mp-text-ui font-medium text-[var(--fg-muted)]">账号</div>
                  <DropdownMenuItem onSelect={() => navigate('/profile')}>
                    <User className="h-4 w-4 text-[var(--fg-muted)]" />
                    个人资料
                  </DropdownMenuItem>
                  {isSuperuser && (
                    <DropdownMenuItem onSelect={() => setSiteAuthOpen(true)}>
                      <KeyRound className="h-4 w-4 text-[var(--fg-muted)]" />
                      站点认证
                    </DropdownMenuItem>
                  )}

                  <DropdownMenuSeparator />

                  {/* 分组 2：界面外观 */}
                  <div className="px-2 pt-1 pb-0.5 mp-text-ui font-medium text-[var(--fg-muted)]">界面外观</div>
                  <div className="px-2 py-1.5 space-y-1.5" onClick={e => e.stopPropagation()}>
                    <div className="mp-text-ui font-medium text-[var(--fg-muted)]">UI 模式</div>
                    <div className="mp-tab-groove grid grid-cols-3 gap-0.5">
                      {(
                        [
                          { id: 'auto', label: '自动', icon: Monitor },
                          { id: 'desktop', label: '桌面', icon: Monitor },
                          { id: 'mobile', label: '移动', icon: Smartphone },
                        ] as const
                      ).map(mode => {
                        const active = uiMode === mode.id
                        return (
                          <button
                            key={mode.id}
                            type="button"
                            onClick={() => handleUIModeChange(mode.id)}
                            className={cn(
                              'h-[24px] rounded-[6px] mp-text-ui transition-[background-color,color,border-color,box-shadow] cursor-pointer border',
                              active
                                ? 'bg-[var(--mp-tab-active-bg)] text-[var(--fg-primary)] font-semibold border-[var(--mp-tab-active-border)] [box-shadow:var(--mp-tab-active-shadow)]'
                                : 'border-transparent text-[var(--fg-secondary)] hover:text-[var(--fg-primary)]',
                            )}
                          >
                            {mode.label}
                          </button>
                        )
                      })}
                    </div>
                  </div>
                  <DropdownMenuItem onSelect={() => setCustomizerOpen(true)} className="justify-between mt-0.5">
                    <span className="inline-flex items-center gap-2">
                      <Palette className="h-4 w-4 text-[var(--accent-text)]" />
                      <span>主题外观</span>
                    </span>
                    <span className="mp-text-ui text-[var(--fg-muted)]">{appearanceSummary}</span>
                  </DropdownMenuItem>
                  <DropdownMenuItem onSelect={() => setSidebarEditorOpen(true)} className="justify-between">
                    <span className="inline-flex items-center gap-2">
                      <PanelLeft className="h-4 w-4 text-[var(--fg-muted)]" />
                      <span>侧边栏编辑</span>
                    </span>
                    {isSuperuser && enabledPluginEntries.length > 0 && (
                      <span className="mp-text-ui text-[var(--fg-muted)]">已开 {enabledPluginEntries.length} 个插件</span>
                    )}
                  </DropdownMenuItem>
                  <DropdownMenuItem onSelect={() => setCustomCssOpen(true)}>
                    <Code2 className="h-4 w-4 text-[var(--fg-muted)]" />
                    自定义 CSS
                  </DropdownMenuItem>

                  <DropdownMenuSeparator />

                  {/* 分组 3：系统维护（重启与退出同归最后一组；管理项仅超管可见） */}
                  <div className="px-2 pt-1 pb-0.5 mp-text-ui font-medium text-[var(--fg-muted)]">
                    {isSuperuser ? '系统维护' : '其他'}
                  </div>
                  {isSuperuser && (
                    <DropdownMenuItem onSelect={() => navigate('/settings')}>
                      <Settings className="h-4 w-4 text-[var(--fg-muted)]" />
                      设定
                    </DropdownMenuItem>
                  )}
                  {isSuperuser && showSetupWizardEntry && (
                    <DropdownMenuItem onSelect={() => navigate('/setup')}>
                      <Wand2 className="h-4 w-4 text-[var(--accent-text)]" />
                      初始化向导
                    </DropdownMenuItem>
                  )}
                  <DropdownMenuItem onSelect={() => setAboutOpen(true)}>
                    <Info className="h-4 w-4 text-[var(--fg-muted)]" />
                    关于
                  </DropdownMenuItem>
                  {isSuperuser && (
                    <DropdownMenuItem danger onSelect={() => setRestartConfirmOpen(true)}>
                      <Power className="h-4 w-4" />
                      重启系统
                    </DropdownMenuItem>
                  )}
                  <DropdownMenuItem danger onSelect={handleLogout}>
                    <LogOut className="h-4 w-4" />
                    退出登录
                  </DropdownMenuItem>
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          </div>

          {/* 水平导航模式第二行：48px 横向分组菜单条 */}
          {isHorizontalDesktop && (
            <HorizontalNavBar containerTrackClass={containerTrackClass} navGroups={visibleNavGroups} />
          )}

          {/* 第二行动态 HeaderTab Portal 挂载槽：无内容时完全隐藏，移动端与平板窄宽支持优雅折行不裁切 */}
          <div
            id={HEADER_TAB_SLOT_ID}
            className={cn(
              containerTrackClass,
              'hidden [&[data-has-tabs=true]]:flex items-center min-h-[44px] py-1.5 sm:py-0 sm:min-h-[44px] sm:pb-[6px]',
            )}
          />
        </header>

        {/* 主内容区：与顶栏及 HeaderTab 严格同轨对齐，并保留左右横屏安全区不被 px 覆盖 */}
        <main
          id="main-content"
          tabIndex={-1}
          className={cn(
            containerTrackClass,
            'flex-1 py-5 lg:py-[22px] focus:outline-none',
            isForcedMobile
              ? 'pl-[calc(1rem+var(--safe-left))] pr-[calc(1rem+var(--safe-right))] pb-[calc(5.75rem+var(--safe-bottom))]'
              : cn(
                  'pl-[calc(1.25rem+var(--safe-left))] pr-[calc(1.25rem+var(--safe-right))] lg:pl-[calc(1.75rem+var(--safe-left))] lg:pr-[calc(1.75rem+var(--safe-right))]',
                  isForcedDesktop
                    ? 'pb-[calc(2rem+var(--safe-bottom))]'
                    : 'pb-[calc(5.75rem+var(--safe-bottom))] lg:pb-[calc(2rem+var(--safe-bottom))]',
                ),
          )}
        >
          <AppErrorBoundary resetKey={`${location.pathname}${location.search}`}>
            <div key={location.pathname} className={loginEntrance ? 'mp-entrance-main' : 'mp-anim-page-in'}>
              <Outlet />
            </div>
          </AppErrorBoundary>
        </main>
      </div>

      {/* 移动端固定底部导航栏（实色 surface 背景；桌面模式隐藏，移动模式常显） */}
      {!isForcedDesktop && (
        <nav
          aria-label="移动端主导航"
          className={cn(
            'fixed bottom-0 left-0 right-0 z-[var(--z-dropdown)] bg-[var(--bg-surface)] border-t border-[var(--border-subtle)] pb-[var(--safe-bottom)] pl-[var(--safe-left)] pr-[var(--safe-right)]',
            !isForcedMobile && 'lg:hidden',
          )}
        >
        <div className="max-w-[640px] mx-auto px-2 py-1.5 grid grid-cols-5 gap-1">
          {mobilePrimaryTabs.map(tab => {
            const Icon = tab.icon
            const active = isNavItemActive(tab, location.pathname)
            return (
              <Link
                key={tab.to}
                to={tab.to}
                className={cn(
                  'h-[46px] rounded-[10px] flex flex-col items-center justify-center gap-0.5 mp-text-ui border transition-colors',
                  active
                    ? 'bg-[var(--accent-soft)] border-[color-mix(in_srgb,var(--accent-primary)_18%,transparent)] text-[var(--accent-text)] font-semibold'
                    : 'border-transparent text-[var(--fg-muted)]',
                )}
              >
                <Icon className="h-[20px] w-[20px]" />
                <span>{tab.label}</span>
              </Link>
            )
          })}
          {(() => {
            const onPrimaryTab = MOBILE_PRIMARY_TABS.some(t => isNavItemActive(t, location.pathname))
            const moreActive = mobileMoreOpen || !onPrimaryTab
            return (
              <button
                type="button"
                onClick={() => setMobileMoreOpen(true)}
                title={
                  hasMoreActivity
                    ? `有 ${activeDownloadCount} 个活跃下载任务`
                    : undefined
                }
                className={cn(
                  'h-[46px] rounded-[10px] flex flex-col items-center justify-center gap-0.5 mp-text-ui border transition-colors cursor-pointer',
                  moreActive
                    ? 'bg-[var(--accent-soft)] border-[color-mix(in_srgb,var(--accent-primary)_18%,transparent)] text-[var(--accent-text)] font-semibold'
                    : 'border-transparent text-[var(--fg-muted)]',
                )}
              >
                <span className="relative inline-flex">
                  <Menu className="h-[20px] w-[20px]" />
                  {hasMoreActivity && (
                    <span
                      data-testid="mobile-more-activity-dot"
                      aria-hidden="true"
                      className="absolute -right-1 -top-0.5 h-[7px] w-[7px] rounded-full bg-[var(--accent-primary)] ring-2 ring-[var(--bg-surface)] mp-dot-pulse"
                    />
                  )}
                </span>
                <span>更多</span>
              </button>
            )
          })()}
        </div>
      </nav>
      )}

      {/* 移动端「更多」中心（去重底部主导航，清晰分「快捷状态 / 下载与整理 / 发现与订阅 / 系统与运维 / 快捷工具」） */}
      <Drawer
        open={mobileMoreOpen}
        onOpenChange={setMobileMoreOpen}
        side="bottom"
        title="全部功能"
      >
        <div className="space-y-5 pb-[var(--safe-bottom)]">
          {/* 1. 单手快捷控制条（3 项均衡三等分：外观主题 / 隐私模式 / 个人资料；日志统一归口下方「系统与运维」） */}
          <div className="grid grid-cols-3 gap-2">
            <button
              type="button"
              onClick={() => {
                setMobileMoreOpen(false)
                setCustomizerOpen(true)
              }}
              className="mp-tile h-10 px-2 flex items-center justify-center gap-1.5 text-xs font-medium text-[var(--fg-primary)] whitespace-nowrap cursor-pointer"
            >
              <Palette className="h-4 w-4 text-[var(--accent-text)] shrink-0" />
              <span>外观主题</span>
            </button>
            <button
              type="button"
              onClick={() => togglePrivacyMode()}
              className={cn(
                'mp-tile h-10 px-2 flex items-center justify-center gap-1.5 text-xs font-medium whitespace-nowrap cursor-pointer',
                privacyMode ? 'is-selected text-[var(--accent-text)]' : 'text-[var(--fg-primary)]',
              )}
            >
              {privacyMode ? <EyeOff className="h-4 w-4 shrink-0" /> : <Eye className="h-4 w-4 text-[var(--fg-secondary)] shrink-0" />}
              <span>{privacyMode ? '隐私已开' : '隐私模式'}</span>
            </button>
            <Link
              to="/profile"
              onClick={() => setMobileMoreOpen(false)}
              className="mp-tile h-10 px-2 flex items-center justify-center gap-1.5 text-xs font-medium text-[var(--fg-primary)] whitespace-nowrap"
            >
              <User className="h-4 w-4 text-[var(--fg-secondary)] shrink-0" />
              <span>个人资料</span>
            </Link>
          </div>

          {/* 2. 第一分组：下载与整理（管理员专属，普通成员不渲染） */}
          {visibleMobileTaskItems.length > 0 && (
          <div>
            <div className="mp-text-ui font-medium text-[var(--fg-muted)] mb-2">下载与整理</div>
            <div className="grid grid-cols-2 gap-2">
              {visibleMobileTaskItems.map(item => {
                const Icon = item.icon
                const active = isNavItemActive(item, location.pathname)
                const badgeCount = item.to === '/downloads' ? activeDownloadCount : 0
                return (
                  <Link
                    key={item.to}
                    to={item.to}
                    onClick={() => setMobileMoreOpen(false)}
                    className={cn(
                      'mp-tile min-h-[54px] px-3 py-2.5 flex items-center gap-2 text-left',
                      active && 'is-selected',
                    )}
                  >
                    <span
                      className={cn(
                        'h-8 w-8 rounded-[8px] flex items-center justify-center shrink-0',
                        active
                          ? 'bg-[var(--accent-soft)] text-[var(--accent-text)]'
                          : 'bg-[var(--bg-elevated)] text-[var(--fg-secondary)]',
                      )}
                    >
                      <Icon className="h-4 w-4" />
                    </span>
                    <span className="min-w-0 flex-1">
                      <span className="flex items-center justify-between gap-1.5">
                        <span
                          className={cn(
                            'block text-[13px] font-medium leading-tight truncate',
                            active ? 'text-[var(--accent-text)]' : 'text-[var(--fg-primary)]',
                          )}
                        >
                          {item.label}
                        </span>
                        {badgeCount > 0 && (
                          <Badge tone="accent" className="shrink-0">
                            {badgeCount}
                          </Badge>
                        )}
                      </span>
                      <span className="block mt-0.5 text-xs text-[var(--fg-muted)] truncate">{item.desc}</span>
                    </span>
                  </Link>
                )
              })}
            </div>
          </div>
          )}

          {/* 3. 第二分组：发现与订阅（2 列带说明卡片，触控宽敞） */}
          <div>
            <div className="mp-text-ui font-medium text-[var(--fg-muted)] mb-2">发现与订阅</div>
            <div className="grid grid-cols-2 gap-2">
              {visibleMobileMediaItems.map(item => {
                const Icon = item.icon
                const active = isNavItemActive(item, location.pathname)
                return (
                  <Link
                    key={item.to}
                    to={item.to}
                    onClick={() => setMobileMoreOpen(false)}
                    className={cn(
                      'mp-tile min-h-[54px] px-3 py-2.5 flex items-center gap-2 text-left',
                      active && 'is-selected',
                    )}
                  >
                    <span
                      className={cn(
                        'h-8 w-8 rounded-[8px] flex items-center justify-center shrink-0',
                        active
                          ? 'bg-[var(--accent-soft)] text-[var(--accent-text)]'
                          : 'bg-[var(--bg-elevated)] text-[var(--fg-secondary)]',
                      )}
                    >
                      <Icon className="h-4 w-4" />
                    </span>
                    <span className="min-w-0">
                      <span
                        className={cn(
                          'block text-[13px] font-medium leading-tight truncate',
                          active ? 'text-[var(--accent-text)]' : 'text-[var(--fg-primary)]',
                        )}
                      >
                        {item.label}
                      </span>
                      <span className="block mt-0.5 text-xs text-[var(--fg-muted)] truncate">{item.desc}</span>
                    </span>
                  </Link>
                )
              })}
            </div>
          </div>

          {/* 3. 系统与运维（管理员专属） */}
          {visibleMobileSystemItems.length > 0 && (
          <div>
            <div className="mp-text-ui font-medium text-[var(--fg-muted)] mb-2">系统与运维</div>
            <div className="rounded-[10px] border border-[var(--border-hairline)] bg-[var(--bg-surface)] divide-y divide-[var(--border-subtle)] overflow-hidden">
              {visibleMobileSystemItems.map(item => {
                const Icon = item.icon
                const active = isNavItemActive(item, location.pathname)
                return (
                  <Link
                    key={item.to}
                    to={item.to}
                    onClick={() => setMobileMoreOpen(false)}
                    className={cn(
                      'min-h-[44px] px-3.5 py-2.5 flex items-center justify-between gap-2 transition-colors',
                      active
                        ? 'bg-[var(--accent-soft)] text-[var(--accent-text)] font-medium'
                        : 'text-[var(--fg-primary)] hover:bg-[var(--tile-hover-bg)]',
                    )}
                  >
                    <span className="inline-flex items-center gap-2 text-sm">
                      <Icon className={cn('h-4 w-4', active ? 'text-[var(--accent-text)]' : 'text-[var(--fg-secondary)]')} />
                      <span>{item.label}</span>
                    </span>
                    <span className="inline-flex items-center gap-2 shrink-0">
                      {item.to === '/logs' && errorCount1h > 0 && (
                        <span className="min-w-[18px] h-[18px] px-1 rounded-full bg-[var(--status-err-solid)] text-white mp-text-ui leading-none font-semibold tabular-nums inline-flex items-center justify-center">
                          {errorCount1h > 99 ? '99+' : errorCount1h}
                        </span>
                      )}
                      <ChevronRight className="h-4 w-4 text-[var(--fg-muted)]" />
                    </span>
                  </Link>
                )
              })}
            </div>
          </div>
          )}

          {mobilePluginGroups.map(group => (
            <div key={group.id}>
              <div className="mp-text-ui font-medium text-[var(--fg-muted)] mb-2">{group.label} · 插件</div>
              <div className="grid grid-cols-2 gap-2">
                {group.items.map(item => {
                  const Icon = item.icon
                  return (
                    <Link
                      key={item.key}
                      to={item.to}
                      onClick={() => setMobileMoreOpen(false)}
                      className={cn(
                        'mp-tile min-h-[44px] px-3 py-2.5 flex items-center gap-2 text-sm text-[var(--fg-primary)]',
                        isNavItemActive(item, location.pathname) && 'is-selected',
                      )}
                    >
                      <Icon className="h-4 w-4 shrink-0 text-[var(--fg-secondary)]" />
                      <span className="truncate">{item.label}</span>
                    </Link>
                  )
                })}
              </div>
            </div>
          ))}

          {/* 4. 快捷工具（管理员专属） */}
          {isSuperuser && (
          <div>
            <div className="mp-text-ui font-medium text-[var(--fg-muted)] mb-2">快捷工具</div>
            <div className="grid grid-cols-2 gap-2">
              {SHORTCUT_TOOLS.filter(t => t.id !== 'cloud').map(tool => {
                const Icon = tool.icon
                return (
                  <button
                    key={tool.id}
                    type="button"
                    onClick={() => {
                      setMobileMoreOpen(false)
                      runShortcutTool(tool)
                    }}
                    className="mp-tile min-h-[42px] px-3 py-2 flex items-center gap-2 text-[13px] font-medium text-[var(--fg-primary)] cursor-pointer text-left"
                  >
                    <Icon className="h-4 w-4 text-[var(--accent-text)] shrink-0" />
                    <span className="truncate">{tool.label}</span>
                  </button>
                )
              })}
            </div>
          </div>
          )}
        </div>
      </Drawer>

      {/* 右侧外观与布局抽屉（首次打开后按需懒加载并常驻外壳，确保开合双向滑入/滑出动画完整顺滑） */}
      {customizerMounted && (
        <Suspense fallback={null}>
          <LazyThemeCustomizer />
        </Suspense>
      )}

      {/* 顶栏快捷弹窗集合（按需懒加载） */}
      {activeShortcutModal !== null && (
        <Suspense fallback={null}>
          <LazyShortcutModalsHost
            activeModal={activeShortcutModal}
            onClose={() => setActiveShortcutModal(null)}
            onSelectModal={setActiveShortcutModal}
          />
        </Suspense>
      )}

      {/* 用户菜单衍生弹窗：关于 / 侧边栏编辑 / 自定义 CSS / 站点认证 / 重启确认 */}
      <AboutModal open={aboutOpen} onOpenChange={setAboutOpen} isSuperuser={isSuperuser} />
      <SidebarEditorModal
        open={sidebarEditorOpen}
        onOpenChange={setSidebarEditorOpen}
        baseGroups={visibleBaseGroups}
        pluginEntries={pluginEntries}
        isSuperuser={isSuperuser}
      />
      <CustomCssModal
        open={customCssOpen}
        value={customCss}
        onSaved={setCustomCss}
        onOpenChange={setCustomCssOpen}
      />
      <SiteAuthQuickModal open={siteAuthOpen} onOpenChange={setSiteAuthOpen} isSuperuser={isSuperuser} />

      <DangerConfirmDialog
        open={restartConfirmOpen}
        onOpenChange={setRestartConfirmOpen}
        title="确认重启系统？"
        description="服务将短暂中断并在恢复后自动重连"
        impacts={['正在执行的下载查询、整理与媒体刷新会短暂中断', '重启完成前 Web 控制台暂不可操作']}
        confirmText="重启系统"
        loading={restartMut.isPending}
        onConfirm={() => restartMut.mutate()}
      />

      {/* 服务重启等待恢复全屏遮罩 */}
      {restartingOverlay && (
        <div
          role="alertdialog"
          aria-live="assertive"
          className="fixed inset-0 z-[var(--z-system)] bg-[var(--overlay-scrim)] flex items-center justify-center p-4 mp-anim-fade-in"
        >
          <div className="w-full max-w-xs rounded-[14px] bg-[var(--bg-surface)] border border-[var(--border-strong)] [box-shadow:var(--overlay-shadow)] p-6 text-center space-y-3 mp-anim-dialog-in">
            <Loader2 className="h-7 w-7 animate-spin text-[var(--accent-text)] mx-auto" />
            <div className="text-[14px] font-semibold text-[var(--fg-primary)]">系统重启中</div>
            <p className="text-xs text-[var(--fg-muted)]">正在轮询服务健康探针，恢复后自动重新加载...</p>
            <Button size="xs" variant="ghost" onClick={() => window.location.reload()}>
              <RefreshCw className="h-3 w-3" />
              手动刷新
            </Button>
          </div>
        </div>
      )}

      {/* 全局 13 域结构化日志弹窗（按需懒加载） */}
      {logModalOpen && (
        <Suspense fallback={null}>
          <LazyLogModal />
        </Suspense>
      )}

      {/* 普通成员订阅提交审核的醒目居中提示弹窗 */}
      <SubscribeApprovalModal />
    </div>
    </TooltipProvider>
  )
}
