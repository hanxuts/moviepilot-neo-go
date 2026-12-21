import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

vi.hoisted(() => {
  const createMemStorage = () => {
    const map = new Map<string, string>()
    return {
      getItem: (k: string) => map.get(k) ?? null,
      setItem: (k: string, v: string) => {
        map.set(k, String(v))
      },
      removeItem: (k: string) => {
        map.delete(k)
      },
      clear: () => map.clear(),
    }
  }
  Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: createMemStorage() })
  Object.defineProperty(globalThis, 'sessionStorage', { configurable: true, value: createMemStorage() })
})

import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { toast } from '@/design-system'
import { api } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'
import type { SiteItem } from '@/lib/api/types'
import { SiteCard } from './SiteCard'
import { SiteTableView } from './SiteTableView'
import { SiteResourceDialog } from './SiteResourceDialog'
import SitesPage from './SitesPage'
import { SiteFavicon, clearSiteFaviconCache, getSafeSiteHttpUrl, sanitizeRssUrlForExport } from './siteHelpers'

vi.mock('@/lib/api/client', () => ({
  ApiError: class ApiError extends Error {},
  api: {
    get: vi.fn(),
    post: vi.fn(),
    put: vi.fn(),
    delete: vi.fn(),
  },
}))

function createQueryClient() {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
}

const MALICIOUS_SITE: SiteItem = {
  id: 101,
  name: 'XSSSite',
  domain: 'xss.test',
  url: 'javascript:alert(1)',
  pri: 1,
  is_active: true,
}

const SAFE_SITE: SiteItem = {
  id: 102,
  name: 'SafePT',
  domain: 'safe.example.com',
  url: 'https://safe.example.com',
  pri: 2,
  is_active: true,
}

beforeEach(() => {
  localStorage.clear()
  sessionStorage.clear()
  vi.mocked(api.get).mockImplementation(async (path: string) => {
    if (path === 'site/') return [MALICIOUS_SITE, SAFE_SITE]
    if (path === 'site/statistic') return []
    if (path === 'site/userdata/latest') return []
    if (path.startsWith('site/icon/')) return { icon: '' }
    if (path.startsWith('site/resource/')) {
      return [
        {
          title: 'Demo.Movie.2026.1080p',
          page_url: 'javascript:alert(2)',
          enclosure: 'https://safe.example.com/download.php?id=1',
          size: 1024 * 1024 * 100,
          seeders: 12,
          peers: 1,
        },
      ]
    }
    return []
  })
})

afterEach(() => {
  cleanup()
  clearSiteFaviconCache()
  vi.clearAllMocks()
})

describe('getSafeSiteHttpUrl & sanitizeRssUrlForExport protocol whitelist (BUG-007)', () => {
  it('allows only valid http/https URLs and rejects dangerous schemes', () => {
    expect(getSafeSiteHttpUrl('https://safe.example.com')).toBe('https://safe.example.com/')
    expect(getSafeSiteHttpUrl('http://127.0.0.1:18080/torrents.php?cat=1')).toBe(
      'http://127.0.0.1:18080/torrents.php?cat=1',
    )

    expect(getSafeSiteHttpUrl('')).toBeNull()
    expect(getSafeSiteHttpUrl(null)).toBeNull()
    expect(getSafeSiteHttpUrl(undefined)).toBeNull()
    expect(getSafeSiteHttpUrl('javascript:alert(1)')).toBeNull()
    expect(getSafeSiteHttpUrl('  JaVaScRiPt:alert(document.domain)  ')).toBeNull()
    expect(getSafeSiteHttpUrl('data:text/html,<script>alert(1)</script>')).toBeNull()
    expect(getSafeSiteHttpUrl('vbscript:msgbox(1)')).toBeNull()
    expect(getSafeSiteHttpUrl('file:///etc/passwd')).toBeNull()
    expect(getSafeSiteHttpUrl('ftp://ftp.example.com/pub')).toBeNull()
    expect(getSafeSiteHttpUrl('http:javascript:alert(1)')).toBeNull()
    expect(getSafeSiteHttpUrl('https://bad.example.com/path with space')).toBeNull()

    expect(sanitizeRssUrlForExport('javascript:alert(1)')).toBe('')
    expect(sanitizeRssUrlForExport('https://safe.example.com/torrentrss.php?rsskey=secret123')).toBe(
      'https://safe.example.com/torrentrss.php',
    )
  })
})

describe('Sites external link XSS defense across Card, Table, Dialog and Page (BUG-007)', () => {
  it('renders disabled external trigger and plain text instead of javascript: href in SiteCard', () => {
    const noop = () => {}
    const { container } = render(
      <div>
        <SiteCard
          site={MALICIOUS_SITE}
          sortMode={false}
          onOpenResource={noop}
          onTest={noop}
          onSync={noop}
          onEdit={noop}
          onDelete={noop}
        />
        <SiteCard
          site={SAFE_SITE}
          sortMode={false}
          onOpenResource={noop}
          onTest={noop}
          onSync={noop}
          onEdit={noop}
          onDelete={noop}
        />
      </div>,
    )

    const anchors = Array.from(container.querySelectorAll('a'))
    for (const a of anchors) {
      expect(a.getAttribute('href') || '').not.toMatch(/javascript:/i)
    }

    const xssOpenBtn = screen.getByLabelText('在新标签页打开 XSSSite')
    expect(xssOpenBtn.tagName).toBe('BUTTON')
    expect(xssOpenBtn).toBeDisabled()

    const safeOpenLink = screen.getByLabelText('在新标签页打开 SafePT')
    expect(safeOpenLink.tagName).toBe('A')
    expect(safeOpenLink.getAttribute('href')).toBe('https://safe.example.com/')
  })

  it('disables unsafe site links in SiteTableView', () => {
    const noop = () => {}
    const { container } = render(
      <SiteTableView
        sites={[MALICIOUS_SITE, SAFE_SITE]}
        statMap={new Map()}
        userDataMap={new Map()}
        selectedIds={new Set()}
        testingId={null}
        syncingId={null}
        onToggleSelect={noop}
        onToggleSelectAll={noop}
        onOpenResource={noop}
        onTest={noop}
        onSync={noop}
        onEdit={noop}
        onDelete={noop}
      />,
    )

    const anchors = Array.from(container.querySelectorAll('a'))
    expect(anchors).toHaveLength(1)
    expect(anchors[0].getAttribute('href')).toBe('https://safe.example.com/')

    const xssOpenBtn = screen.getByLabelText('在新标签页打开 XSSSite')
    expect(xssOpenBtn.tagName).toBe('BUTTON')
    expect(xssOpenBtn).toBeDisabled()
  })

  it('blocks unsafe site.url and torrent page_url in SiteResourceDialog', async () => {
    const noop = () => {}
    render(
      <MemoryRouter>
        <SiteResourceDialog
          site={MALICIOUS_SITE}
          downloadedEnclosures={new Set()}
          onOpenChange={noop}
          onEditSite={noop}
          onDownloadItems={noop}
        />
      </MemoryRouter>,
    )

    await waitFor(() => {
      expect(screen.getByText('Demo.Movie.2026.1080p')).toBeInTheDocument()
    })

    const openOriginBtn = screen.getByLabelText('打开原站')
    expect(openOriginBtn.tagName).toBe('BUTTON')
    expect(openOriginBtn).toBeDisabled()

    const allLinks = Array.from(document.querySelectorAll('a'))
    for (const a of allLinks) {
      expect(a.getAttribute('href') || '').not.toMatch(/javascript:/i)
    }
    expect(screen.queryByLabelText('站点详情')).toBeNull()
  })

  it('renders SitesPage without any javascript: anchor hrefs', async () => {
    const qc = createQueryClient()
    const { container } = render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/sites']}>
          <SitesPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(screen.getByText('XSSSite')).toBeInTheDocument()
      expect(screen.getByText('SafePT')).toBeInTheDocument()
    })

    const anchors = Array.from(container.querySelectorAll('a'))
    for (const a of anchors) {
      expect(a.getAttribute('href') || '').not.toMatch(/javascript:/i)
    }
  })
})

describe('SitesPage CookieCloud sync toast feedback', () => {
  it('shows success toast with backend summary when sites are added cleanly', async () => {
    const successSpy = vi.spyOn(toast, 'success').mockImplementation(() => '')
    const warnSpy = vi.spyOn(toast, 'warning').mockImplementation(() => '')
    vi.mocked(api.post).mockResolvedValueOnce({
      success: true,
      message: 'CookieCloud 同步完成：新增 2 站',
      data: { total_domains: 2, created_domains: ['audiences.me', '0ff.cc'] },
    })

    const qc = createQueryClient()
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/sites']}>
          <SitesPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await waitFor(() => {
      expect(screen.getByLabelText('CookieCloud 同步')).toBeInTheDocument()
    })
    fireEvent.click(screen.getByLabelText('CookieCloud 同步'))

    await waitFor(() => {
      expect(successSpy).toHaveBeenCalledWith('CookieCloud 同步完成：新增 2 站')
    })
    expect(warnSpy).not.toHaveBeenCalled()
    successSpy.mockRestore()
    warnSpy.mockRestore()
  })

  it('shows warning toast when sync has unauth skipped sites or empty domains', async () => {
    const successSpy = vi.spyOn(toast, 'success').mockImplementation(() => '')
    const warnSpy = vi.spyOn(toast, 'warning').mockImplementation(() => '')
    vi.mocked(api.post)
      .mockResolvedValueOnce({
        success: true,
        message: 'CookieCloud 同步完成：新增 1 站，未认证跳过 3 站',
        data: {
          total_domains: 4,
          created_domains: ['mikanani.me'],
          skipped_unauth_domains: ['audiences.me', 'hdsky.my', '0ff.cc'],
        },
      })
      .mockResolvedValueOnce({
        success: true,
        message: 'CookieCloud 同步完成：未拉取到任何有效站点 Cookie（请确认浏览器扩展已上传数据）',
        data: { total_domains: 0 },
      })

    const qc = createQueryClient()
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/sites']}>
          <SitesPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    const syncBtn = await screen.findByLabelText('CookieCloud 同步')
    fireEvent.click(syncBtn)
    await waitFor(() => {
      expect(warnSpy).toHaveBeenCalledWith('CookieCloud 同步完成：新增 1 站，未认证跳过 3 站')
    })

    fireEvent.click(syncBtn)
    await waitFor(() => {
      expect(warnSpy).toHaveBeenCalledWith(
        'CookieCloud 同步完成：未拉取到任何有效站点 Cookie（请确认浏览器扩展已上传数据）',
      )
    })
    expect(successSpy).not.toHaveBeenCalled()
    successSpy.mockRestore()
    warnSpy.mockRestore()
  })
})

describe('SiteFavicon 图标解码占位与缓存同步', () => {
  it('解码前保持首字母占位、收到清缓存事件以 cache:reload 刷新新图、切换 site.id 在请求返回前立即清空旧图', async () => {
    const icon1 = 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUg=='
    const icon1Fresh = 'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgBB'
    let callCount = 0
    let resolveSite101: ((v: unknown) => void) | null = null
    vi.mocked(api.get).mockImplementation(async (path: string) => {
      if (path === 'site/icon/102') {
        callCount += 1
        return { success: true, data: { icon: callCount === 1 ? icon1 : icon1Fresh, fallback: false } }
      }
      if (path === 'site/icon/101') {
        return new Promise(resolve => {
          resolveSite101 = resolve
        })
      }
      return []
    })

    const { container, rerender } = render(<SiteFavicon site={SAFE_SITE} />)
    // 1. 拿到 dataURI 但图片未触发 onLoad 前，仍保留首字母占位且 <img> 保持 opacity-0
    await waitFor(() => {
      expect(container.querySelector('img')).toBeTruthy()
    })
    const imgEl = container.querySelector('img') as HTMLImageElement
    expect(imgEl.getAttribute('alt')).toBe('')
    expect(imgEl.className).toContain('opacity-0')
    expect(container.textContent).toContain('S')

    // 模拟图片完成解码（naturalWidth > 0）-> 显示图片并隐藏占位首字母
    Object.defineProperty(imgEl, 'naturalWidth', { configurable: true, value: 32 })
    fireEvent.load(imgEl)
    await waitFor(() => {
      expect(imgEl.className).toContain('opacity-100')
      expect(container.textContent).toBe('')
    })

    // 2. 收到全局清缓存事件 -> 挂载中的组件立即以 { cache: 'reload' } 重新拉取并换上新图
    window.dispatchEvent(new Event('mp:site-icon-cache-cleared'))
    await waitFor(() => {
      expect(vi.mocked(api.get)).toHaveBeenCalledWith('site/icon/102', undefined, { cache: 'reload' })
      expect(container.querySelector('img')?.getAttribute('src')).toBe(icon1Fresh)
    })

    // 3. 切换至新站点且其图标请求尚在挂起中 -> 在 Promise resolve 前即已清空前一个站点的 <img>，杜绝串图
    rerender(<SiteFavicon site={MALICIOUS_SITE} />)
    await waitFor(() => {
      expect(container.querySelector('img')).toBeNull()
      expect(container.textContent).toContain('X')
    })
    expect(resolveSite101).toBeTruthy()
    resolveSite101!({ success: true, data: { icon: '', fallback: true } })
    await waitFor(() => {
      expect(container.querySelector('img')).toBeNull()
      expect(container.textContent).toContain('X')
    })
  })
})

describe('Batch UI 3：SitesPage 单屏唯一主按钮、空态内联按钮与 SiteCard tabular-nums', () => {
  it('未完成站点认证且空态时，仅认证引导保留实底主按钮（<=1），空态文案精简并内联新增按钮', async () => {
    useAuthStore.getState().setSession(
      'tok-admin',
      { id: 1, name: 'admin', is_active: true, is_superuser: true },
      false,
    )
    vi.mocked(api.get).mockImplementation(async (path: string) => {
      if (path === 'system/global/user') {
        return { data: { site_authenticated: false, site_auth_managed: true, site_auth_level: 1 } }
      }
      if (path === 'site/') return []
      if (path === 'site/statistic') return []
      if (path === 'site/userdata/latest') return []
      return []
    })

    const qc = createQueryClient()
    const { container } = render(
      <QueryClientProvider client={qc}>
        <MemoryRouter initialEntries={['/sites']}>
          <SitesPage />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('手动添加站点或通过 CookieCloud 同步')).toBeInTheDocument()
    expect(screen.queryByText(/点击右上角/)).toBeNull()
    expect(screen.getAllByRole('button', { name: /新增站点/ }).length).toBeGreaterThanOrEqual(2)

    await waitFor(() => {
      const primaryBtns = Array.from(container.querySelectorAll('button')).filter(btn =>
        btn.className.split(/\s+/).includes('bg-[var(--accent-primary)]'),
      )
      expect(primaryBtns).toHaveLength(1)
      expect(primaryBtns[0]).toHaveTextContent('立即配置站点认证')
    })
  })

  it('SiteCard 分享率大号数值包含 tabular-nums，标题为 h2 且站点名/域名链接补齐触控热区', () => {
    const noop = () => {}
    const { container } = render(
      <SiteCard
        site={SAFE_SITE}
        userData={{
          domain: SAFE_SITE.domain,
          upload: 1024 * 1024,
          download: 512 * 1024,
          ratio: 2.35,
          seeding: 12,
          bonus: 0,
          leeching: 0,
          seeding_size: 0,
        }}
        sortMode={false}
        onOpenResource={noop}
        onTest={noop}
        onSync={noop}
        onEdit={noop}
        onDelete={noop}
      />,
    )
    const ratioEl = screen.getByText('2.35')
    expect(ratioEl.className).toContain('tabular-nums')
    expect(container.querySelector('h2')).not.toBeNull()
    expect(container.querySelector('h3')).toBeNull()
    const titleBtn = screen.getByRole('button', { name: `浏览 ${SAFE_SITE.name} 资源` })
    expect(titleBtn.className).toContain('mp-touch-target')
    expect(titleBtn.className).toContain('min-h-[24px]')
    const hostLink = screen.getByRole('link', { name: SAFE_SITE.domain })
    expect(hostLink.className).toContain('mp-touch-target')
    expect(hostLink.className).toContain('min-h-[24px]')
  })
})
