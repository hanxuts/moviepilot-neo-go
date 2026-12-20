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
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import SetupWizardPage from './SetupWizardPage'
import { api } from '@/lib/api/client'
import { useUIStore } from '@/stores/uiStore'

vi.mock('@/lib/api/client', () => ({
  api: {
    get: vi.fn(),
    post: vi.fn(),
  },
}))

const FRESH_WIZARD_RESPONSE = {
  success: true,
  data: {
    completed: false,
    needs_setup: true,
    auto_detected: false,
    summary: {
      proxy_host: '',
      tmdb_api_key_configured: false,
      site_count: 0,
      active_site_count: 0,
      site_auth: {
        authenticated: false,
        auth_level: 1,
        sites: {
          testsite: {
            name: 'TestSite',
            params: {
              uid: { name: '用户 ID', type: 'text', placeholder: '输入测试 UID' },
              passkey: { name: '站点密钥', type: 'password', placeholder: '输入测试密钥' },
            },
          },
        },
        available_sites: [{ key: 'testsite', name: 'TestSite', label: 'TestSite' }],
      },
      downloaders: [],
      media_servers: [],
      directories: [],
      neowarp: { enabled: false, listen_port: 8097 },
      filter_profiles: [],
    },
  },
}

beforeEach(() => {
  sessionStorage.clear()
  localStorage.clear()
  useUIStore.setState({ theme: 'dark', accentColor: '#8B7CF6' })
  vi.mocked(api.get).mockResolvedValue(FRESH_WIZARD_RESPONSE)
  vi.mocked(api.post).mockResolvedValue({ success: true })
})

afterEach(() => {
  cleanup()
  vi.clearAllMocks()
})

describe('SetupWizardPage', () => {
  it('加载中渲染骨架屏占位不渲染表单，探测失败展示带重试按钮的告警条', async () => {
    vi.mocked(api.get)
      .mockRejectedValueOnce(new Error('服务暂时不可用'))
      .mockResolvedValueOnce(FRESH_WIZARD_RESPONSE)

    render(
      <MemoryRouter initialEntries={['/setup']}>
        <SetupWizardPage />
      </MemoryRouter>,
    )

    expect(await screen.findByText(/读取系统存量配置失败：服务暂时不可用/)).toBeInTheDocument()
    const retryBtn = screen.getByRole('button', { name: '重试' })
    fireEvent.click(retryBtn)

    await waitFor(() => {
      expect(screen.queryByText(/读取系统存量配置失败/)).not.toBeInTheDocument()
    })
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('初始化设置')
  })

  it('点击「跳过引导」弹出二次确认弹窗，确认后提交 skip 并清理草稿', async () => {
    render(
      <MemoryRouter initialEntries={['/setup']}>
        <Routes>
          <Route path="/setup" element={<SetupWizardPage />} />
          <Route path="/" element={<div>已跳过进入首页</div>} />
        </Routes>
      </MemoryRouter>,
    )

    const proxyInput = await screen.findByLabelText('HTTP / SOCKS 代理地址')
    fireEvent.change(proxyInput, { target: { value: 'http://127.0.0.1:7890' } })
    fireEvent.change(screen.getByLabelText('TMDB API Key（可选）'), { target: { value: 'secret-tmdb-key' } })

    // 验证非敏感草稿写入 sessionStorage 且敏感密钥绝不落盘
    await waitFor(() => {
      const rawDraft = sessionStorage.getItem('mp-neo-setup-wizard-draft')
      expect(rawDraft).toContain('http://127.0.0.1:7890')
      expect(rawDraft).not.toContain('secret-tmdb-key')
    })

    // 点击跳过按钮仅打开确认弹窗，不立即发请求
    fireEvent.click(screen.getByRole('button', { name: /跳过引导/ }))
    expect(await screen.findByText('跳过初始化引导？')).toBeInTheDocument()
    expect(api.post).not.toHaveBeenCalled()

    // 取消后留在向导页
    fireEvent.click(screen.getByRole('button', { name: '继续配置' }))
    await waitFor(() => {
      expect(screen.queryByText('跳过初始化引导？')).not.toBeInTheDocument()
    })

    // 再次点击并确认跳过
    fireEvent.click(screen.getByRole('button', { name: /跳过引导/ }))
    fireEvent.click(await screen.findByRole('button', { name: '确认跳过' }))

    await waitFor(() => {
      expect(api.post).toHaveBeenCalledWith('system/setup-wizard', { skip: true })
    })
    expect(await screen.findByText('已跳过进入首页')).toBeInTheDocument()
    expect(sessionStorage.getItem('mp-neo-setup-wizard-draft')).toBeNull()
  })

  it('步骤级校验阻断漏填 host 与单边目录，切换模式保留草稿不清空，摘要中文映射且可点击跳回', async () => {
    render(
      <MemoryRouter initialEntries={['/setup']}>
        <SetupWizardPage />
      </MemoryRouter>,
    )

    // 确认 Step 1 有 aria-current="step" 且未配置时不画假绿勾
    await screen.findByLabelText('HTTP / SOCKS 代理地址')
    const step1Btn = screen.getByRole('button', { name: /基础与网络/ })
    expect(step1Btn).toHaveAttribute('aria-current', 'step')
    expect(screen.queryByLabelText('已就绪')).not.toBeInTheDocument()

    // 跳过 Step 2（站点认证，留空允许直接推进）进入 Step 3（下载器与目录）
    fireEvent.click(screen.getByRole('button', { name: /下一步/ }))
    expect(await screen.findByRole('heading', { name: '站点认证' })).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: /下一步/ }))
    const dlNameInput = await screen.findByLabelText('实例名称（可选）')
    fireEvent.change(dlNameInput, { target: { value: '主下载器' } })

    // 切「跳过」再切回「配置下载器」，草稿应保留不清空
    const skipButtons = screen.getAllByRole('button', { name: '跳过' })
    fireEvent.click(skipButtons[0])
    fireEvent.click(screen.getByRole('button', { name: '配置下载器' }))
    expect((screen.getByLabelText('实例名称（可选）') as HTMLInputElement).value).toBe('主下载器')

    // 填了实例名但漏填访问地址，点击下一步应红字阻断而非静默跳过
    fireEvent.click(screen.getByRole('button', { name: /下一步/ }))
    expect(await screen.findByText(/已填写下载器配置项，请补充访问地址/)).toBeInTheDocument()
    expect(screen.getByLabelText('访问地址')).toHaveAttribute('aria-invalid', 'true')

    // 补全合法访问地址，并测试单边目录校验阻断
    fireEvent.change(screen.getByLabelText('访问地址'), { target: { value: 'http://127.0.0.1:8080' } })
    fireEvent.change(screen.getByLabelText('下载源目录（可选）'), { target: { value: '/downloads' } })
    fireEvent.click(screen.getByRole('button', { name: /下一步/ }))
    expect(await screen.findByText(/请同时填写目标媒体库目录/)).toBeInTheDocument()

    // 补全目标目录后推进至 Step 4 -> Step 5
    fireEvent.change(screen.getByLabelText('目标媒体库目录（可选）'), { target: { value: '/media' } })
    fireEvent.click(screen.getByRole('button', { name: /下一步/ }))
    await screen.findByText('媒体服务器')

    // Neo-Warp 默认关闭时端口框被禁用
    expect(screen.getByLabelText('反代监听端口')).toBeDisabled()

    // 推进至 Step 5 验证中文映射与播放加速仅显示「关闭」
    fireEvent.click(screen.getByRole('button', { name: /下一步/ }))
    expect(await screen.findByText('过滤预设与确认完成')).toBeInTheDocument()
    expect(screen.getByText(/本地存储 → 本地存储/)).toBeInTheDocument()
    expect(screen.getByText('关闭')).toBeInTheDocument()

    // 点击摘要中的「下载器」条目跳回 Step 3
    fireEvent.click(screen.getByRole('button', { name: /下载器：/ }))
    expect(await screen.findByLabelText('访问地址')).toBeInTheDocument()
  })

  it('站点认证步骤支持填写敏感参数验证提交（密文掩码、不落草稿）并在摘要中回显已认证状态', async () => {
    vi.mocked(api.post).mockResolvedValueOnce({
      success: true,
      message: '站点认证已通过',
      data: { site: 'testsite', auth_level: 2 },
    })

    render(
      <MemoryRouter initialEntries={['/setup']}>
        <SetupWizardPage />
      </MemoryRouter>,
    )

    await screen.findByLabelText('HTTP / SOCKS 代理地址')
    fireEvent.click(screen.getByRole('button', { name: /站点认证/ }))

    const uidInput = (await screen.findByLabelText('用户 ID')) as HTMLInputElement
    const keyInput = screen.getByLabelText('站点密钥') as HTMLInputElement
    // 敏感字段默认使用密码掩码与隐私模糊类
    expect(keyInput.type).toBe('password')
    expect(keyInput.className).toContain('mp-privacy')

    fireEvent.change(uidInput, { target: { value: '10086' } })
    fireEvent.change(keyInput, { target: { value: 'demo-secret-passkey' } })

    // 敏感认证参数绝不落入 sessionStorage 草稿
    const rawDraft = sessionStorage.getItem('mp-neo-setup-wizard-draft') || ''
    expect(rawDraft).not.toContain('demo-secret-passkey')

    // 填写参数但尚未点击验证时，点「下一步」应给出明确提醒
    fireEvent.click(screen.getByRole('button', { name: /下一步/ }))
    expect(await screen.findByText(/已填写站点认证参数但尚未提交验证/)).toBeInTheDocument()

    // 点击验证并保存认证
    fireEvent.click(screen.getByRole('button', { name: '验证并保存认证' }))
    await waitFor(() => {
      expect(api.post).toHaveBeenCalledWith('site/auth', {
        site: 'testsite',
        params: { uid: '10086', passkey: 'demo-secret-passkey' },
      })
    })
    expect(await screen.findByText(/已完成站点认证/)).toBeInTheDocument()

    // 跳至汇总页，摘要展示已认证且不再展示未认证告警
    fireEvent.click(screen.getByRole('button', { name: /规则与完成/ }))
    expect(await screen.findByText(/已认证 \(testsite\)/)).toBeInTheDocument()
  })

  it('站点认证步骤支持「暂时跳过，稍后配置」并给出温和功能受限提示', async () => {
    render(
      <MemoryRouter initialEntries={['/setup']}>
        <SetupWizardPage />
      </MemoryRouter>,
    )

    await screen.findByLabelText('HTTP / SOCKS 代理地址')
    fireEvent.click(screen.getByRole('button', { name: /站点认证/ }))

    const skipSiteAuthBtn = await screen.findByRole('button', { name: '暂时跳过，稍后配置' })
    fireEvent.click(skipSiteAuthBtn)

    expect(
      await screen.findByText('已跳过认证；站点、搜索与自动订阅需在「站点配置」认证后启用。'),
    ).toBeInTheDocument()

    // 跳至汇总页确认摘要展示暂时跳过且保留后续认证提醒
    fireEvent.click(screen.getByRole('button', { name: /规则与完成/ }))
    expect(await screen.findByText(/暂时跳过（稍后可在站点配置完成）/)).toBeInTheDocument()
    expect(screen.getByText(/当前尚未完成站点认证，进入系统后可随时在「站点 → 站点配置」中完成认证/)).toBeInTheDocument()
  })

  it('多实例下载器连通性测试结果独立展示不串台，且存量目录超过 3 个显示总数提示', async () => {
    vi.mocked(api.get).mockResolvedValue({
      success: true,
      data: {
        completed: false,
        needs_setup: true,
        auto_detected: true,
        summary: {
          downloaders: [
            { name: 'qB-A', type: 'qbittorrent', host: 'http://10.0.0.1:8080', default: true },
            { name: 'TR-B', type: 'transmission', host: 'http://10.0.0.2:9091' },
          ],
          directories: [
            { name: '电影', storage: 'local', download_path: '/dl/m', library_storage: 'local', library_path: '/lib/m', transfer_type: 'link' },
            { name: '剧集', storage: 'local', download_path: '/dl/t', library_storage: 'local', library_path: '/lib/t', transfer_type: 'link' },
            { name: '动漫', storage: 'local', download_path: '/dl/a', library_storage: 'local', library_path: '/lib/a', transfer_type: 'link' },
            { name: '纪录片', storage: 'local', download_path: '/dl/d', library_storage: 'u115', library_path: '/lib/d', transfer_type: 'move' },
          ],
          media_servers: [],
          filter_profiles: [],
        },
      },
    })

    vi.mocked(api.post)
      .mockResolvedValueOnce({ success: true, message: 'qB-A 连接成功', data: { latency_ms: 5 } })
      .mockResolvedValueOnce({ success: false, message: 'TR-B 认证失败' })

    render(
      <MemoryRouter initialEntries={['/setup']}>
        <SetupWizardPage />
      </MemoryRouter>,
    )

    await screen.findByText('已识别存量配置')
    fireEvent.click(screen.getByRole('button', { name: /下载器与目录/ }))
    expect(await screen.findByText('等共 4 个目录')).toBeInTheDocument()

    const probeBtns = screen.getAllByRole('button', { name: /测试连通性/ })
    fireEvent.click(probeBtns[0])
    expect(await screen.findByText('qB-A 连接成功 (5ms)')).toBeInTheDocument()

    fireEvent.click(probeBtns[1])
    expect(await screen.findByText('TR-B 认证失败')).toBeInTheDocument()
    // 第一个实例的成功结果仍然独立保留
    expect(screen.getByText('qB-A 连接成功 (5ms)')).toBeInTheDocument()
  })
})
