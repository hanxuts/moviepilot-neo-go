import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { TooltipProvider } from '@/design-system'
import { api } from '@/lib/api/client'
import { useUIStore } from '@/stores/uiStore'
import CloudWorkbenchPage from './CloudWorkbenchPage'
import { StrmManagementTab } from './StrmManagementTab'
import { SyncDeleteTab } from './SyncDeleteTab'

// jsdom 不实现 scrollIntoView，Radix Select 展开时需要该原型方法
if (typeof Element !== 'undefined' && !Element.prototype.scrollIntoView) {
  Element.prototype.scrollIntoView = vi.fn()
}

function renderCloud(initialEntry = '/cloud') {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <TooltipProvider delayDuration={0}>
        <MemoryRouter initialEntries={[initialEntry]}>
          <CloudWorkbenchPage />
        </MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  )
}

function mockDefaultCloudApis() {
  vi.spyOn(api, 'get').mockImplementation((async (endpoint: string) => {
    if (endpoint === 'cloud/guard') {
      return {
        data: {
          state: 'healthy',
          active_channel: 'cookie',
          p0_queue: 3,
          p1_queue: 1,
          p2_queue: 2,
          has_openapi: true,
          has_cookie: true,
        },
      }
    }
    if (endpoint === 'cloud/139/status') {
      return {
        configured: true,
        healthy: true,
        mode: 'personal_new',
        phone_masked: '198****7415',
        expires_at: 1799884800,
        expires_in_days: 29,
        total: 42949672960,
        used: 187695104,
        available: 42761977856,
        total_format: '40.00 GB',
        used_format: '179.00 MB',
        remain_format: '39.83 GB',
      }
    }
    if (endpoint === 'mediaproxy/metrics') {
      return { enabled: true, listen_port: 8097, requests_today: 5 }
    }
    if (endpoint === 'mediaproxy/config') {
      return {
        data: {
          listen_addr: ':8097',
          server_name: 'Emby',
          server_type: 'emby',
          upstream_url: 'http://192.168.1.10:8096',
        },
      }
    }
    if (endpoint === 'system/setting/MediaServers') {
      return { data: { value: [{ name: 'Emby', type: 'emby', config: { host: 'http://192.168.1.10:8096' } }] } }
    }
    if (endpoint === 'cloud/emby-delete-confirm') {
      return { items: [] }
    }
    if (endpoint === 'cloud/offline/tasks') {
      return { items: [] }
    }
    if (endpoint === 'cloud/sync-delete/config') {
      return {
        data: {
          enabled: true,
          mode: 'confirm',
          notify_telegram: true,
          skip_virtual: true,
          emby_path_prefix: '',
          webhook_base_url: 'http://127.0.0.1:3801',
          local_strm_root: '/media/strm',
        },
      }
    }
    if (endpoint === 'cloud/sync-delete/scripterx/status') {
      return { data: { servers: [], default_callback_base_url: 'http://127.0.0.1:3801' } }
    }
    if (endpoint === 'cloud/strm/overview') {
      return {
        data: {
          config: { strm_output_dir: '/media/strm' },
          sample_strm_url: 'http://192.168.1.10:8097/Dune.Part.Two.mkv?pick_code=abc123&sig=deadbeef',
          mappings: [
            {
              id: 'custom-1',
              name: '4K 电影库',
              source: 'custom',
              storage_slug: 'u115',
              cloud_dir: '/Movies/4K',
              strm_dir: '/media/strm/4K',
              enabled: true,
              auto_sync: true,
            },
          ],
          custom_mappings: [
            {
              id: 'custom-1',
              name: '4K 电影库',
              source: 'custom',
              storage_slug: 'u115',
              cloud_dir: '/Movies/4K',
              strm_dir: '/media/strm/4K',
              enabled: true,
              auto_sync: true,
            },
          ],
          total_strm: 42,
          mediainfo_ready: 40,
          mediainfo_pending: 2,
        },
      }
    }
    if (endpoint === 'system/setting/U115StrmConfig') {
      return {
        data: {
          value: {
            channel_priority: 'cookie_first',
            api_qps: 2.5,
            downurl_qps: 1,
            cloudguard_cooldown_min: 30,
            strm_output_dir: '/media/strm',
            strm_url_template: '',
            lifeevent_interval_sec: 120,
            audit_12libs_cron: '0 4 * * *',
            strm_follow_subtitles: true,
          },
        },
      }
    }
    if (endpoint === 'cloud115/upload-policy') {
      return {
        data: {
          non_rapid_strategy: 'direct',
          check_instant_upload: true,
          delay_upload_seconds: 3600,
          instant_check_interval: 300,
          instant_check_count: 3,
          small_file_threshold_mb: 100,
          pre_upload_local_strm: false,
          max_upload_tasks: 2,
          upload_retry_count: 3,
          upload_retry_interval: 60,
        },
      }
    }
    if (endpoint === 'cloud/strm/audit') {
      return { libraries: [] }
    }
    if (endpoint === 'cloud/strm/records') {
      return { items: [] }
    }
    return { data: {} }
  }) as any)
}

describe('CloudWorkbenchPage 与子页签防呆及可访问性校验', () => {
  afterEach(() => {
    window.localStorage?.removeItem?.('mp-neo-cloud115-share-target-path')
    useUIStore.setState({ privacyMode: false })
    cleanup()
    vi.restoreAllMocks()
  })

  it('首屏补齐 h1 与 h2 层级、输入框 aria-label 及通俗术语转译', async () => {
    mockDefaultCloudApis()
    renderCloud('/cloud')

    expect(await screen.findByRole('heading', { level: 1, name: /云盘与 STRM/ })).toBeTruthy()
    expect(screen.getByRole('heading', { level: 2, name: '离线下载' })).toBeTruthy()
    expect(screen.getByRole('heading', { level: 2, name: '分享转存 / 直挂' })).toBeTruthy()
    expect(screen.getByRole('heading', { level: 2, name: '离线任务队列' })).toBeTruthy()

    expect(screen.getByLabelText('离线下载链接（每行一条）')).toBeTruthy()
    expect(screen.getByLabelText('115 分享链接')).toBeTruthy()
    expect(screen.getByLabelText('分享访问码')).toBeTruthy()
    expect(await screen.findByText('直链 3 · 上传 1 · 巡检 2')).toBeTruthy()
    expect(await screen.findByText('中国移动云盘')).toBeTruthy()
    expect(screen.getByText('通道已连接')).toBeTruthy()
    expect(screen.getByText('39.83 GB')).toHaveClass('mp-privacy')
  })

  it('停止 302 反代前弹出 DangerConfirmDialog，取消不中断、确认后调用 mediaproxy/stop', async () => {
    mockDefaultCloudApis()
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true })
    renderCloud('/cloud?tab=neowarp')

    const stopBtn = await screen.findByRole('button', { name: /停止反代/ })
    fireEvent.click(stopBtn)

    expect(await screen.findByText('停止 302 反代服务？')).toBeTruthy()
    expect(screen.getByText(/正在播放中的 Emby \/ Jellyfin 302 直链流会立即中断/)).toBeTruthy()
    expect(postSpy).not.toHaveBeenCalledWith('mediaproxy/stop')

    fireEvent.click(screen.getByRole('button', { name: '取消' }))
    expect(postSpy).not.toHaveBeenCalledWith('mediaproxy/stop')

    fireEvent.click(screen.getByRole('button', { name: /停止反代/ }))
    const confirmBtns = await screen.findAllByRole('button', { name: '停止反代' })
    fireEvent.click(confirmBtns[confirmBtns.length - 1])

    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('mediaproxy/stop')
    })
  })

  it('修改 302 反代设置出现 UnsavedChangesBar，切 Tab 弹出未保存拦截并支持放弃', async () => {
    mockDefaultCloudApis()
    renderCloud('/cloud?tab=neowarp')

    const urlInput = await screen.findByDisplayValue('http://192.168.1.10:8096')
    fireEvent.change(urlInput, { target: { value: 'http://192.168.1.20:8096' } })

    expect(await screen.findByText(/有 1 项未保存更改/)).toBeTruthy()

    // 切到「云盘总览」Tab 应触发未保存拦截
    fireEvent.click(screen.getByRole('tab', { name: /云盘总览/ }))
    expect(await screen.findByText('放弃未保存的更改？')).toBeTruthy()

    // 点继续编辑停留在 302 反代 Tab
    fireEvent.click(screen.getByRole('button', { name: '继续编辑' }))
    expect(screen.getByText('Neo-Warp 极速直链引擎')).toBeTruthy()

    // 再次切 Tab 并放弃更改后成功切走
    fireEvent.click(screen.getByRole('tab', { name: /云盘总览/ }))
    fireEvent.click(await screen.findByRole('button', { name: '放弃更改' }))
    expect(await screen.findByRole('heading', { level: 2, name: '离线下载' })).toBeTruthy()
  })

  it('SyncDeleteTab 切到 auto_both 保存前二次确认且禁用区 inert + disabled 阻断键盘穿透', async () => {
    mockDefaultCloudApis()
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true })
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <SyncDeleteTab records={[]} onRefreshRecords={() => {}} />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    await screen.findByDisplayValue('http://127.0.0.1:3801')
    // 未修改时保存策略按钮禁用
    const saveBtn = screen.getByRole('button', { name: /保存策略/ }) as HTMLButtonElement
    expect(saveBtn.disabled).toBe(true)

    const modeGroup = screen.getByRole('radiogroup', { name: '同步删除执行模式' })
    const autoBothBtn = await within(modeGroup).findByRole('radio', { name: /自动同时删云端源文件/ })
    expect(autoBothBtn.getAttribute('aria-checked')).toBe('false')
    fireEvent.click(autoBothBtn)
    expect(autoBothBtn.getAttribute('aria-checked')).toBe('true')
    expect(saveBtn.disabled).toBe(false)

    fireEvent.click(screen.getAllByRole('button', { name: /保存策略/ })[0])

    expect(await screen.findByText('启用「自动同时删云端源文件」？')).toBeTruthy()
    expect(screen.getByText(/云盘中的原始视频文件/)).toBeTruthy()
    expect(postSpy).not.toHaveBeenCalled()

    fireEvent.click(screen.getByRole('button', { name: '确认启用自动删云端' }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith(
        'cloud/sync-delete/config',
        expect.objectContaining({ enabled: true, mode: 'auto_both' }),
      )
    })

    // 关闭「启用同步删除」总开关：区域加 inert 且内部控件全部 disabled
    const masterSwitch = screen.getByRole('switch', { name: '启用同步删除' })
    fireEvent.click(masterSwitch)
    await waitFor(() => {
      expect((autoBothBtn as HTMLButtonElement).disabled).toBe(true)
      expect((screen.getByLabelText('Emby 路径前缀') as HTMLInputElement).disabled).toBe(true)
      expect((screen.getByRole('switch', { name: '发送 Telegram 通知' }) as HTMLButtonElement).disabled).toBe(true)
      expect(autoBothBtn.closest('[inert]')).toBeTruthy()
    })
  })

  it('StrmManagementTab 删除自定义同步映射前必须二次确认', async () => {
    mockDefaultCloudApis()
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true })
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <StrmManagementTab
            onOpenCleanOrphan={() => {}}
            onTriggerLifeEvent={() => {}}
            lifeEventPending={false}
            onTriggerAudit={() => {}}
            auditPending={false}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    const removeBtn = await screen.findByRole('button', { name: '移除同步目录 4K 电影库' })
    fireEvent.click(removeBtn)

    expect(await screen.findByText('移除自定义同步目录？')).toBeTruthy()
    expect(screen.getByText(/云盘路径：\/Movies\/4K/)).toBeTruthy()
    expect(postSpy).not.toHaveBeenCalled()

    fireEvent.click(screen.getByRole('button', { name: '移除映射' }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('cloud/strm/mappings', { custom_mappings: [] })
    })
  })

  it('Tab 5 移除冗余访问基址框、补齐 radiogroup、光标处插入变量、默认折叠高级参数与转换存量 STRM 防呆取消', async () => {
    mockDefaultCloudApis()
    let capturedSignal: AbortSignal | undefined
    const postSpy = vi.spyOn(api, 'post').mockImplementation(((endpoint: string, _body?: unknown, opts?: any) => {
      if (endpoint === 'cloud/strm/rewrite') {
        capturedSignal = opts?.signal
        return new Promise((_resolve, reject) => {
          opts?.signal?.addEventListener('abort', () => {
            const abortErr = new Error('aborted')
            abortErr.name = 'AbortError'
            reject(abortErr)
          })
        })
      }
      return Promise.resolve({ success: true })
    }) as any)

    renderCloud('/cloud?tab=settings')

    // 0. 校验三个手风琴分区默认展开/折叠态（仅「115 播放与请求限速」默认展开），以及去工程行话标签与设置直达入口
    const rateAccordion = await screen.findByRole('button', { name: /115 播放与请求限速/ })
    const strmAccordion = screen.getByRole('button', { name: /STRM 生成与路径模板/ })
    const uploadAccordion = screen.getByRole('button', { name: /云端上传与秒传策略/ })
    expect(rateAccordion.getAttribute('aria-expanded')).toBe('true')
    expect(strmAccordion.getAttribute('aria-expanded')).toBe('false')
    expect(uploadAccordion.getAttribute('aria-expanded')).toBe('false')
    expect(screen.getByLabelText('直链请求速率上限')).toBeTruthy()
    expect(screen.getByRole('button', { name: /管理 115 \/ 移动云盘账号授权/ })).toBeTruthy()

    // 展开「STRM 生成与路径模板」与「云端上传与秒传策略」分区
    fireEvent.click(strmAccordion)
    expect(strmAccordion.getAttribute('aria-expanded')).toBe('true')
    fireEvent.click(uploadAccordion)
    expect(uploadAccordion.getAttribute('aria-expanded')).toBe('true')

    // 1. 删除语义矛盾的「STRM 访问基址」冗余输入框，并验证通俗化标签
    await screen.findByLabelText(/URL 模板表达式/)
    expect(screen.queryByLabelText(/STRM 访问基址/)).toBeNull()
    expect(screen.getByLabelText('云盘变更实时监听')).toBeTruthy()
    expect(screen.getByLabelText('云盘定时巡检')).toBeTruthy()

    // 2. 模板预设与秒传方案均补齐 radiogroup / radio / aria-checked
    const presetGroup = screen.getByRole('radiogroup', { name: 'STRM URL 模板预设' })
    const minimalPreset = within(presetGroup).getByRole('radio', { name: /极简直读/ })
    expect(minimalPreset.getAttribute('aria-checked')).toBe('true')
    const strategyGroup = screen.getByRole('radiogroup', { name: '未命中秒传处理方案' })
    expect(within(strategyGroup).getByRole('radio', { name: /立即上传/ }).getAttribute('aria-checked')).toBe('true')

    // 3. 高级参数默认折叠，点击展开
    const advTrigger = screen.getByRole('button', { name: /高级参数（延迟等待秒传与失败重试）/ })
    expect(advTrigger.getAttribute('aria-expanded')).toBe('false')
    fireEvent.click(advTrigger)
    expect(advTrigger.getAttribute('aria-expanded')).toBe('true')

    // 4. 光标处精准插入变量芯片，并在分区头展示未保存提示徽标
    const tplInput = screen.getByLabelText(/URL 模板表达式/) as HTMLInputElement
    fireEvent.change(tplInput, { target: { value: 'https://host/abc' } })
    tplInput.setSelectionRange(13, 13)
    fireEvent.click(screen.getByRole('button', { name: /\{\{filename\}\}/ }))
    expect(tplInput.value).toBe('https://host/{{filename}}abc')
    expect(within(strmAccordion).getByText('未保存 1 项')).toBeTruthy()

    // 5. 转换存量 STRM 先弹出 DangerConfirmDialog，确认后接入 AbortController 且支持取消
    fireEvent.click(screen.getByRole('button', { name: /转换存量 STRM/ }))
    expect(await screen.findByText('转换全部存量 STRM 文件？')).toBeTruthy()
    expect(screen.getByText(/预计扫描并重写 42 个存量 \.strm 文件/)).toBeTruthy()
    expect(postSpy).not.toHaveBeenCalledWith('cloud/strm/rewrite', expect.anything(), expect.anything())

    fireEvent.click(screen.getByRole('button', { name: '确认保存并转换' }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith(
        'cloud/strm/rewrite',
        expect.objectContaining({ save_template: true }),
        expect.objectContaining({ signal: expect.any(AbortSignal) }),
      )
    })

    const cancelBtn = await screen.findByRole('button', { name: /取消转换/ })
    expect(capturedSignal?.aborted).toBe(false)
    fireEvent.click(cancelBtn)
    expect(capturedSignal?.aborted).toBe(true)
  })

  it('Tab 5 配置表单存在未保存草稿时后台 refetch 绝不覆写本地编辑', async () => {
    let strmDirFromServer = '/srv/strm'
    let fetchCount = 0
    vi.spyOn(api, 'get').mockImplementation((async (endpoint: string) => {
      if (endpoint === 'system/setting/U115StrmConfig') {
        fetchCount += 1
        return {
          data: {
            value: {
              channel_priority: 'cookie_first',
              api_qps: 2.5,
              downurl_qps: 1,
              cloudguard_cooldown_min: 30,
              strm_output_dir: strmDirFromServer,
              strm_url_template: '',
              lifeevent_interval_sec: 120,
              audit_12libs_cron: '0 4 * * *',
              strm_follow_subtitles: true,
            },
          },
        }
      }
      if (endpoint === 'cloud/strm/overview') {
        return { data: { config: { strm_output_dir: strmDirFromServer }, total_strm: 10 } }
      }
      if (endpoint === 'cloud/guard') {
        return { data: { state: 'healthy', has_openapi: true, has_cookie: true } }
      }
      if (endpoint === 'cloud115/upload-policy') {
        return { data: { non_rapid_strategy: 'direct', max_upload_tasks: 2 } }
      }
      return { data: {} }
    }) as any)

    renderCloud('/cloud?tab=settings')
    const strmDirInput = (await screen.findByDisplayValue('/srv/strm')) as HTMLInputElement

    // 用户修改本地草稿
    fireEvent.change(strmDirInput, { target: { value: '/custom/draft/strm' } })
    expect(await screen.findByText(/有 1 项未保存更改/)).toBeTruthy()

    // 模拟后台刷新返回不同的服务端值，草稿绝不被覆写
    strmDirFromServer = '/srv/strm-updated'
    const prevCount = fetchCount
    fireEvent.click(screen.getByRole('button', { name: '刷新当前标签页' }))
    await waitFor(() => {
      expect(fetchCount).toBeGreaterThan(prevCount)
    })
    expect(strmDirInput.value).toBe('/custom/draft/strm')
  })

  it('SyncDeleteTab 支持待确认多选批量审批（仅删 STRM 与 删 STRM + 云端防呆确认）且加载报错不误报未配置 Emby', async () => {
    vi.spyOn(api, 'get').mockImplementation((async (endpoint: string) => {
      if (endpoint === 'cloud/sync-delete/config') {
        return { data: { enabled: true, mode: 'confirm', webhook_base_url: 'http://127.0.0.1:3801' } }
      }
      if (endpoint === 'cloud/sync-delete/scripterx/status') {
        throw new Error('Emby 网关超时')
      }
      return { data: {} }
    }) as any)
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true })
    const onRefresh = vi.fn()
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const records = [
      {
        id: 101,
        item_name: '沙丘2 S01E01',
        item_path: '/media/strm/Dune/S01E01.strm',
        strm_path: '/media/strm/Dune/S01E01.strm',
        cloud_path: '/115/Dune/S01E01.mkv',
        status: 'pending',
        server_name: 'Emby',
        created_at: '2026-01-01T00:00:00Z',
      },
      {
        id: 102,
        item_name: '沙丘2 S01E02',
        item_path: '/media/strm/Dune/S01E02.strm',
        strm_path: '/media/strm/Dune/S01E02.strm',
        cloud_path: '/115/Dune/S01E02.mkv',
        status: 'pending',
        server_name: 'Emby',
        created_at: '2026-01-01T00:00:00Z',
      },
    ] as any

    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <SyncDeleteTab records={records} onRefreshRecords={onRefresh} />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // Scripter-X 报错时展示真实错误态，不再闪现「尚未配置 Emby 服务器」
    expect(await screen.findByText('检测 Emby Scripter-X 状态失败')).toBeTruthy()
    expect(screen.queryByText(/尚未配置 Emby 服务器/)).toBeNull()

    // 全选待确认记录并测试「批量删 STRM + 云端」二次确认
    fireEvent.click(screen.getByRole('checkbox', { name: '全选待确认记录' }))
    fireEvent.click(screen.getByRole('button', { name: /批量删 STRM \+ 云端 \(2\)/ }))
    expect(await screen.findByText('批量删除 2 项 STRM 与云端源文件？')).toBeTruthy()
    expect(postSpy).not.toHaveBeenCalled()

    fireEvent.click(screen.getByRole('button', { name: '确认一并删除 (2)' }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('cloud/emby-delete-confirm/101/both')
      expect(postSpy).toHaveBeenCalledWith('cloud/emby-delete-confirm/102/both')
      expect(onRefresh).toHaveBeenCalled()
    })
  })

  it('StrmManagementTab 隐私模式下抑制敏感 title 泄漏且扫描 mappings_total=0 展示动态计数不确定进度条', async () => {
    useUIStore.setState({ privacyMode: true })
    vi.spyOn(api, 'get').mockImplementation((async (endpoint: string) => {
      if (endpoint === 'cloud/strm/overview') {
        return {
          data: {
            config: { strm_output_dir: '/secret/media/strm' },
            mappings: [],
            custom_mappings: [],
            total_strm: 1,
            mediainfo_ready: 1,
            mediainfo_pending: 0,
            generate_status: {
              running: true,
              mode: 'incremental',
              current_dir: '/secret/cloud/dir',
              mappings_total: 0,
              mappings_done: 0,
              scanned_dirs: 5,
              scanned_files: 120,
              created: 10,
              updated: 0,
              unchanged: 0,
              skipped_bdmv: 0,
              skipped_staging: 0,
              cleaned_orphans: 0,
              errors: 0,
            },
          },
        }
      }
      if (endpoint === 'cloud/strm/audit') return { libraries: [] }
      if (endpoint === 'cloud/strm/records') {
        return {
          items: [
            {
              id: 1,
              media_rel_path: 'Movies/SecretMovie.strm',
              cloud_path: '/115/SecretMovie.mkv',
              file_size: 1024,
              source: 'u115',
              mediainfo_status: 'ready',
            },
          ],
        }
      }
      return { data: {} }
    }) as any)

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <StrmManagementTab
            onOpenCleanOrphan={() => {}}
            onTriggerLifeEvent={() => {}}
            lifeEventPending={false}
            onTriggerAudit={() => {}}
            auditPending={false}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 扫描进度 current_dir 带 mp-privacy 且隐私态不暴露原生 title
    const curDirEl = await screen.findByText('/secret/cloud/dir')
    expect(curDirEl.className).toContain('mp-privacy')
    expect(curDirEl.getAttribute('title')).toBeNull()

    // mappings_total === 0 时显示动态计数 + 不确定进度条
    expect(screen.getByText('已扫描 5 目录 · 120 文件')).toBeTruthy()
    expect(screen.getByRole('progressbar', { name: 'STRM 扫描进行中' })).toBeTruthy()

    // STRM 索引主文件名带 mp-privacy 且抑制原生 title
    const fileNameEl = await screen.findByText('SecretMovie.strm')
    expect(fileNameEl.className).toContain('mp-privacy')
    expect(fileNameEl.getAttribute('title')).toBeNull()

    // SegmentedControl 状态筛选存在 radiogroup
    expect(screen.getByRole('radiogroup', { name: '按 MediaInfo 状态筛选 STRM 索引' })).toBeTruthy()
  })

  it('StrmManagementTab 切换至 sync_clean 模式后主按钮与单行按钮标示破坏性动作且执行前弹出 DangerConfirmDialog', async () => {
    mockDefaultCloudApis()
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true })
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <StrmManagementTab
            onOpenCleanOrphan={() => {}}
            onTriggerLifeEvent={() => {}}
            lifeEventPending={false}
            onTriggerAudit={() => {}}
            auditPending={false}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 打开模式下拉框并选择「同步清孤儿」
    const modeTrigger = await screen.findByRole('combobox', { name: 'STRM 生成模式' })
    fireEvent.click(modeTrigger)
    fireEvent.click(await screen.findByRole('option', { name: '同步清孤儿' }))

    // 主按钮与单行按钮均明确标示「同步清孤儿」，消除隐式跨区
    const syncCleanBtns = await screen.findAllByRole('button', { name: /同步清孤儿/ })
    expect(syncCleanBtns.length).toBeGreaterThanOrEqual(2)

    // 点击单行「同步清孤儿」按钮应先弹出二次确认，不直接发请求
    fireEvent.click(syncCleanBtns[1])
    expect(await screen.findByText('确认执行「同步清孤儿」？')).toBeTruthy()
    expect(screen.getByText(/目标目录：\/Movies\/4K → \/media\/strm\/4K/)).toBeTruthy()
    expect(postSpy).not.toHaveBeenCalled()

    // 确认后发送带 storage_slug 与 mode: 'sync_clean' 的生成请求
    fireEvent.click(screen.getByRole('button', { name: '确认同步清孤儿' }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('cloud/strm/generate', {
        storage_slug: 'u115',
        cloud_dir: '/Movies/4K',
        strm_dir: '/media/strm/4K',
        mode: 'sync_clean',
      })
    })
  })

  it('StrmManagementTab 对移动云盘(u139)单目录生成透传 storage_slug=u139，且 mediainfo_ready < total_strm 不误显 100% 全部就绪', async () => {
    vi.spyOn(api, 'get').mockImplementation((async (endpoint: string) => {
      if (endpoint === 'cloud/strm/overview') {
        return {
          data: {
            config: { strm_output_dir: '/media/strm' },
            mappings: [
              {
                id: 'custom-139',
                name: '移动云盘动漫',
                source: 'custom',
                storage_slug: 'u139',
                cloud_dir: '/Anime',
                strm_dir: '/media/strm/Anime',
                enabled: true,
                auto_sync: true,
              },
            ],
            custom_mappings: [],
            total_strm: 35627,
            mediainfo_ready: 35626,
            mediainfo_pending: 0,
            mediainfo_failed: 1,
          },
        }
      }
      if (endpoint === 'cloud/strm/audit') return { libraries: [] }
      if (endpoint === 'cloud/strm/records') return { items: [] }
      return { data: {} }
    }) as any)
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true })
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <StrmManagementTab
            onOpenCleanOrphan={() => {}}
            onTriggerLifeEvent={() => {}}
            lifeEventPending={false}
            onTriggerAudit={() => {}}
            auditPending={false}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    expect(await screen.findByText('99%')).toBeTruthy()
    expect(screen.queryByText('全部就绪')).toBeNull()
    expect(screen.getByText('探测异常 1')).toBeTruthy()

    const genBtn = await screen.findByRole('button', { name: '生成' })
    fireEvent.click(genBtn)
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('cloud/strm/generate', {
        storage_slug: 'u139',
        cloud_dir: '/Anime',
        strm_dir: '/media/strm/Anime',
        mode: 'incremental',
      })
    })
  })

  it('Tab 5 同时修改速率与 STRM 策略点击底部统一保存时，合并为单次 POST U115StrmConfig 不并发覆写', async () => {
    mockDefaultCloudApis()
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true })
    renderCloud('/cloud?tab=settings')

    const strmDirInput = (await screen.findByDisplayValue('/media/strm')) as HTMLInputElement
    fireEvent.change(strmDirInput, { target: { value: '/media/strm-v2' } })
    const tempDirInput = screen.getByLabelText(/分身临时目录/) as HTMLInputElement
    fireEvent.change(tempDirInput, { target: { value: '/TempStreamV2' } })

    expect(await screen.findByText(/有 2 项未保存更改/)).toBeTruthy()
    const bar = screen.getByRole('region', { name: '未保存更改' })
    fireEvent.click(within(bar).getByRole('button', { name: '保存' }))

    await waitFor(() => {
      const cfgCalls = postSpy.mock.calls.filter(([ep]) => ep === 'system/setting/U115StrmConfig')
      expect(cfgCalls).toHaveLength(1)
      expect(cfgCalls[0][1]).toEqual(
        expect.objectContaining({
          strm_output_dir: '/media/strm-v2',
          multi_playback_temp_dir: '/TempStreamV2',
        }),
      )
    })
  })

  it('Issue #37: 115 分享转存自动读取默认 115 目录并提交 target_path，按钮改名为「转存到 115」且支持未选目录拦截', async () => {
    window.localStorage?.removeItem?.('mp-neo-cloud115-share-target-path')
    mockDefaultCloudApis()
    const origGet = vi.mocked(api.get).getMockImplementation()
    vi.mocked(api.get).mockImplementation((async (endpoint: string, params?: any) => {
      if (endpoint === 'system/setting/Directories') {
        return {
          data: {
            value: [{ name: '115 待整理', storage: 'u115', download_path: '/云下载/转存' }],
          },
        }
      }
      return origGet ? origGet(endpoint, params) : { data: {} }
    }) as any)

    const postSpy = vi.spyOn(api, 'post').mockImplementation((async (endpoint: string) => {
      if (endpoint === 'cloud/share/tree') {
        return {
          success: true,
          nodes: [{ file_id: 'f101', name: 'Dune.2021.mkv', is_dir: false, size: 1024 }],
        }
      }
      if (endpoint === 'cloud/share/transfer') {
        return {
          success: true,
          message: '已转存 1 项到 115：/云下载/转存',
          data: { target_cid: '778899', target_path: '/云下载/转存', count: 1 },
        }
      }
      return { success: true }
    }) as any)

    renderCloud('/cloud')
    const urlInput = await screen.findByLabelText('115 分享链接')
    fireEvent.change(urlInput, { target: { value: 'https://115cdn.com/s/sw3abc123?password=9x8y' } })
    fireEvent.click(screen.getByRole('button', { name: '解析目录' }))

    expect(await screen.findByText('Dune.2021.mkv')).toBeTruthy()
    expect(await screen.findByText('/云下载/转存')).toBeTruthy()
    expect(screen.queryByRole('button', { name: '转存并整理' })).toBeNull()

    fireEvent.click(screen.getByRole('button', { name: '转存到 115' }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith(
        'cloud/share/transfer',
        expect.objectContaining({
          share_url: 'https://115cdn.com/s/sw3abc123?password=9x8y',
          file_ids: ['f101'],
          target_path: '/云下载/转存',
        }),
      )
    })
    expect(await screen.findByRole('button', { name: '前往文件管理整理' })).toBeTruthy()

    // 隐私模式下目标路径与按钮 tooltip 均不泄露明文路径
    useUIStore.setState({ privacyMode: true })
    await waitFor(() => {
      const pathSpan = screen.getByText('/云下载/转存')
      expect(pathSpan.getAttribute('title')).toBeNull()
      const transferBtn = screen.getByRole('button', { name: '转存到 115' })
      expect(transferBtn.getAttribute('title')).toBe('转存到 115')
    })
  })

  it('Issue #37 Review: u115DirsQ 优先下载目录高于媒体库目录，未配置目录时拦截转存并弹出禁止根目录的目录选择器', async () => {
    window.localStorage?.removeItem?.('mp-neo-cloud115-share-target-path')
    mockDefaultCloudApis()
    const origGet = vi.mocked(api.get).getMockImplementation()
    vi.mocked(api.get).mockImplementation((async (endpoint: string, params?: any) => {
      if (endpoint === 'system/setting/Directories') {
        return {
          data: {
            value: [
              { name: '本地入115库', storage: 'local', library_storage: 'u115', library_path: '/媒体库/电影' },
              { name: '115待整理', storage: 'u115', download_path: '/云下载/待整理' },
            ],
          },
        }
      }
      return origGet ? origGet(endpoint, params) : { data: {} }
    }) as any)
    vi.spyOn(api, 'post').mockImplementation((async (endpoint: string) => {
      if (endpoint === 'cloud/share/tree') {
        return {
          success: true,
          nodes: [{ file_id: 'f201', name: 'Arrival.2016.mkv', is_dir: false, size: 2048 }],
        }
      }
      return { success: true }
    }) as any)

    const r1 = renderCloud('/cloud')
    const urlInput = await screen.findByLabelText('115 分享链接')
    fireEvent.change(urlInput, { target: { value: 'https://115cdn.com/s/sw3abc123?password=9x8y' } })
    fireEvent.click(screen.getByRole('button', { name: '解析目录' }))
    // 优先选中 download_path (/云下载/待整理) 而非排在前面的 library_path (/媒体库/电影)
    expect(await screen.findByText('/云下载/待整理')).toBeTruthy()
    r1.unmount()

    // 未配置任何 115 目录时，点击「转存到 115」自动拦截并打开选择器，且根目录 / 禁止直接提交
    window.localStorage?.removeItem?.('mp-neo-cloud115-share-target-path')
    vi.mocked(api.get).mockImplementation((async (endpoint: string, params?: any) => {
      if (endpoint === 'system/setting/Directories') return { data: { value: [] } }
      return origGet ? origGet(endpoint, params) : { data: {} }
    }) as any)
    renderCloud('/cloud')
    fireEvent.change(await screen.findByLabelText('115 分享链接'), {
      target: { value: 'https://115cdn.com/s/sw3abc123?password=9x8y' },
    })
    fireEvent.click(screen.getByRole('button', { name: '解析目录' }))
    expect(await screen.findByText('Arrival.2016.mkv')).toBeTruthy()
    fireEvent.click(screen.getByRole('button', { name: '转存到 115' }))
    const pickerDialog = await screen.findByRole('dialog', { name: '选择 115 分享转存目标目录' })
    expect(within(pickerDialog).getByRole('button', { name: '选择此目录' })).toBeDisabled()
  })

  it('PR2 离线队列闭环：刷新走 refresh=1、展示 skipped/failed 操作按钮、支持重试/删除/清理终态与条件轮询', async () => {
    mockDefaultCloudApis()
    const offlineTasks = [
      {
        id: 101,
        storage_slug: 'u115',
        info_hash: 'aaaa1111',
        name: 'Demo.Pending.2025.mkv',
        status: '1',
        percent: 55,
        transfer_state: 'pending',
        retries: 0,
        updated_at: '2026-12-19T00:00:00Z',
      },
      {
        id: 102,
        storage_slug: 'u115',
        info_hash: 'bbbb2222',
        name: 'Demo.Skipped.2025.mkv',
        status: '2',
        percent: 100,
        transfer_state: 'skipped',
        retries: 0,
        last_error: '未配置 115 云盘整理目标目录规则，已跳过自动整理',
        updated_at: '2026-12-19T00:00:00Z',
      },
      {
        id: 103,
        storage_slug: 'u115',
        info_hash: 'cccc3333',
        name: 'Demo.Failed.2025.mkv',
        status: '-1',
        percent: 0,
        transfer_state: 'failed',
        retries: 3,
        last_error: '115 离线下载失败',
        updated_at: '2026-12-19T00:00:00Z',
      },
    ]

    const origGet = vi.mocked(api.get).getMockImplementation()
    vi.mocked(api.get).mockImplementation((async (endpoint: string, params?: any) => {
      if (endpoint === 'cloud/offline/tasks') {
        return { success: true, items: offlineTasks, synced: Boolean(params?.refresh) }
      }
      return origGet ? origGet(endpoint, params) : { data: {} }
    }) as any)
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true, message: '操作成功' } as any)
    const delSpy = vi.spyOn(api, 'delete').mockResolvedValue({ success: true, message: '已删除' } as any)

    renderCloud('/cloud')

    expect(await screen.findByText('Demo.Pending.2025.mkv')).toBeTruthy()
    expect(screen.getByText('云端下载中')).toBeTruthy()
    expect(screen.getByText('已跳过')).toBeTruthy()
    expect(screen.getByText('Demo.Failed.2025.mkv')).toBeTruthy()

    // 1. 点击队列卡片「刷新」按钮，应传 { refresh: 1 }
    const queueHeading = screen.getByText('离线任务队列')
    const queueCard = queueHeading.closest('section')!
    fireEvent.click(within(queueCard).getByRole('button', { name: '刷新' }))
    await waitFor(() => {
      expect(api.get).toHaveBeenCalledWith('cloud/offline/tasks', { refresh: 1 })
    })

    // 2. 点击「清理终态」按钮
    fireEvent.click(within(queueCard).getByRole('button', { name: '清理终态' }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('cloud/offline/tasks/cleanup', { scope: 'all_terminal' })
    })

    // 3. 点击 skipped/failed 项的「重试」按钮
    const retryBtns = within(queueCard).getAllByRole('button', { name: '重试' })
    expect(retryBtns.length).toBe(2)
    fireEvent.click(retryBtns[0])
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('cloud/offline/tasks/102/retry')
    })

    // 4. 点击单条「删除」按钮
    fireEvent.click(within(queueCard).getByRole('button', { name: '删除离线任务 Demo.Pending.2025.mkv' }))
    await waitFor(() => {
      expect(delSpy).toHaveBeenCalledWith('cloud/offline/tasks/101')
    })
  })

  it('Issue #116: 云盘总览页准确区分 unconfigured、cookie_expired（单 Cookie / OpenAPI 兜底）与 healthy 状态', async () => {
    const setupGuardMock = (guardPayload: Record<string, unknown>) => {
      mockDefaultCloudApis()
      const origGet = vi.mocked(api.get).getMockImplementation()
      vi.mocked(api.get).mockImplementation((async (endpoint: string, params?: any) => {
        if (endpoint === 'cloud/guard') return { data: guardPayload }
        if (endpoint === 'system/setting/Cloud115Credentials?reveal=all') return { data: { value: {} } }
        return origGet ? origGet(endpoint, params) : { data: {} }
      }) as any)
    }

    // 1. unconfigured -> 显示中性「未配置 115 云盘」，绝不显示「已就绪 / 通道正常」
    setupGuardMock({
      state: 'unconfigured',
      active_channel: 'none',
      has_openapi: false,
      has_cookie: false,
      cookie_healthy: false,
      cookie_ready: false,
      cookie_expired: false,
      p0_queue: 0,
      p1_queue: 0,
      p2_queue: 0,
    })
    const rUnconf = renderCloud('/cloud')
    expect(await screen.findByText('未配置 115 云盘')).toBeInTheDocument()
    expect(screen.getByText('未配置')).toBeInTheDocument()
    expect(screen.queryByText('115 Cookie 通道已就绪')).toBeNull()
    expect(screen.queryByText('通道正常')).toBeNull()
    rUnconf.unmount()
    vi.restoreAllMocks()

    // 2. cookie_expired（无 OpenAPI）-> 显示「115 Cookie 已过期 · 请重新登录」与脱敏原因，绝不显示「已就绪 / 通道正常」
    setupGuardMock({
      state: 'degraded',
      active_channel: 'none',
      has_openapi: false,
      has_cookie: true,
      cookie_healthy: false,
      cookie_ready: false,
      cookie_expired: true,
      cookie_auth_error: '登录超时，请重新登录 (errno=990001)',
      p0_queue: 0,
      p1_queue: 0,
      p2_queue: 2,
    })
    const rExp = renderCloud('/cloud')
    expect(await screen.findByText('115 Cookie 已过期 · 请重新登录')).toBeInTheDocument()
    expect(screen.getByText('登录超时，请重新登录 (errno=990001)')).toBeInTheDocument()
    expect(screen.getAllByText(/Cookie 已过期/).length).toBeGreaterThanOrEqual(1)
    expect(screen.queryByText('115 Cookie 通道已就绪')).toBeNull()
    expect(screen.queryByText('通道正常')).toBeNull()
    rExp.unmount()
    vi.restoreAllMocks()

    // 3. cookie_expired + OpenAPI 兜底 -> 标示「Cookie 已过期（当前走 OpenAPI 通道）」，绝不误报 Cookie 已登录
    setupGuardMock({
      state: 'healthy',
      active_channel: 'openapi',
      has_openapi: true,
      has_cookie: true,
      cookie_healthy: false,
      cookie_ready: false,
      cookie_expired: true,
      cookie_auth_error: '登录超时，请重新登录 (errno=990001)',
      account: {
        user_id: '10001',
        user_name: 'SyntheticOpenAPI',
        total: 1000,
        used: 200,
        available: 800,
      },
      p0_queue: 1,
      p1_queue: 0,
      p2_queue: 1,
    })
    const rFallback = renderCloud('/cloud')
    expect(await screen.findByText(/Cookie 已过期（当前走 OpenAPI 通道）/)).toBeInTheDocument()
    expect(screen.queryByText(/Cookie 已登录/)).toBeNull()
    rFallback.unmount()
    vi.restoreAllMocks()

    // 4. healthy（仅有效 Cookie）-> 保持原有「115 Cookie 通道已就绪」与「通道正常」
    setupGuardMock({
      state: 'healthy',
      active_channel: 'cookie',
      has_openapi: false,
      has_cookie: true,
      cookie_healthy: true,
      cookie_ready: true,
      cookie_expired: false,
      p0_queue: 0,
      p1_queue: 0,
      p2_queue: 2,
    })
    const rHealthy = renderCloud('/cloud')
    expect(await screen.findByText('115 Cookie 通道已就绪')).toBeInTheDocument()
    expect(screen.getByText('通道正常')).toBeInTheDocument()
    rHealthy.unmount()
  })

  it('Issue #140: 离线下载支持留空默认目录、手动自定义路径、目录选择回填、手改解绑旧 wp_path_id 与一键清空恢复默认', async () => {
    mockDefaultCloudApis()
    const postSpy = vi.spyOn(api, 'post').mockImplementation((async (endpoint: string) => {
      if (endpoint === 'storage/list') {
        return [
          {
            storage: 'u115',
            type: 'dir',
            fileid: '10086001',
            name: 'anime',
            path: '/offline/anime',
            size: 0,
          },
        ]
      }
      if (endpoint === 'cloud/offline/submit') {
        return { success: true, message: '已提交 115 离线任务' }
      }
      return { success: true }
    }) as any)

    renderCloud('/cloud')

    const linksInput = await screen.findByLabelText('离线下载链接（每行一条）')
    const savePathInput = screen.getByLabelText('离线保存目录（可选）') as HTMLInputElement
    const submitBtn = screen.getByRole('button', { name: '提交离线' })

    // 1. 留空提交 -> 不携带 save_path 与 wp_path_id（沿用默认目录）
    fireEvent.change(linksInput, {
      target: { value: 'magnet:?xt=urn:btih:1111111111111111111111111111111111111111&dn=DefaultDir' },
    })
    fireEvent.click(submitBtn)
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith('cloud/offline/submit', {
        urls: ['magnet:?xt=urn:btih:1111111111111111111111111111111111111111&dn=DefaultDir'],
      })
    })

    // 2. 手动输入自定义路径 -> 仅携带 save_path，不带 wp_path_id
    fireEvent.change(savePathInput, { target: { value: '/offline/movies' } })
    fireEvent.change(linksInput, {
      target: { value: 'magnet:?xt=urn:btih:2222222222222222222222222222222222222222&dn=CustomMovies' },
    })
    fireEvent.click(submitBtn)
    await waitFor(() => {
      expect(postSpy).toHaveBeenLastCalledWith('cloud/offline/submit', {
        urls: ['magnet:?xt=urn:btih:2222222222222222222222222222222222222222&dn=CustomMovies'],
        save_path: '/offline/movies',
      })
    })

    // 3. 通过云盘目录选择器选中目录 -> 自动回填路径并提交精确 save_path + wp_path_id
    fireEvent.click(screen.getByRole('button', { name: '选择离线保存目录' }))
    const dirItemBtn = await screen.findByRole('button', { name: '选择目录 anime' })
    fireEvent.click(dirItemBtn)
    fireEvent.click(screen.getByRole('button', { name: '选择此目录' }))

    await waitFor(() => {
      expect(savePathInput.value).toBe('/offline/anime')
    })

    fireEvent.change(linksInput, {
      target: { value: 'magnet:?xt=urn:btih:3333333333333333333333333333333333333333&dn=PickedAnime' },
    })
    fireEvent.click(submitBtn)
    await waitFor(() => {
      expect(postSpy).toHaveBeenLastCalledWith('cloud/offline/submit', {
        urls: ['magnet:?xt=urn:btih:3333333333333333333333333333333333333333&dn=PickedAnime'],
        save_path: '/offline/anime',
        wp_path_id: '10086001',
      })
    })

    // 4. 选取后手动改写文本 -> 自动清除旧的 wp_path_id，绝不错位提交旧 CID
    fireEvent.change(savePathInput, { target: { value: '/offline/series' } })
    fireEvent.change(linksInput, {
      target: { value: 'magnet:?xt=urn:btih:4444444444444444444444444444444444444444&dn=EditedSeries' },
    })
    fireEvent.click(submitBtn)
    await waitFor(() => {
      const lastCall = postSpy.mock.calls.filter(([ep]) => ep === 'cloud/offline/submit').at(-1)
      expect(lastCall?.[1]).toEqual({
        urls: ['magnet:?xt=urn:btih:4444444444444444444444444444444444444444&dn=EditedSeries'],
        save_path: '/offline/series',
      })
      expect((lastCall?.[1] as Record<string, unknown>).wp_path_id).toBeUndefined()
    })

    // 5. 一键清空自定义路径 -> 恢复默认目录提交
    fireEvent.click(screen.getByRole('button', { name: '清空自定义保存目录' }))
    expect(savePathInput.value).toBe('')
    fireEvent.change(linksInput, {
      target: { value: 'magnet:?xt=urn:btih:5555555555555555555555555555555555555555&dn=BackToDefault' },
    })
    fireEvent.click(submitBtn)
    await waitFor(() => {
      const lastCall = postSpy.mock.calls.filter(([ep]) => ep === 'cloud/offline/submit').at(-1)
      expect(lastCall?.[1]).toEqual({
        urls: ['magnet:?xt=urn:btih:5555555555555555555555555555555555555555&dn=BackToDefault'],
      })
    })
  })

  it('Batch UI 2: 卡片副标题升级 12px、消除留空复读与孤字折行、未配置说明不截断且中段采用无框 Well', async () => {
    vi.spyOn(api, 'get').mockImplementation((async (endpoint: string) => {
      if (endpoint === 'cloud/guard') {
        return {
          data: {
            state: 'unconfigured',
            has_openapi: false,
            has_cookie: false,
            p0_queue: 0,
            p1_queue: 0,
            p2_queue: 0,
          },
        }
      }
      if (endpoint === 'cloud/139/status') {
        return { configured: false }
      }
      if (endpoint === 'cloud/offline/tasks') {
        return { data: [] }
      }
      return { data: {} }
    }) as any)

    renderCloud('/cloud')

    // 1. 顶部未配置状态说明精简且左侧文本容器具备 flex-1 min-w-0
    const authHint = await screen.findByText('扫码或填写 OpenAPI / Cookie 授权')
    expect(authHint.parentElement?.className).toContain('flex-1')
    expect(authHint.parentElement?.className).toContain('min-w-0')

    // 2. 卡片头副标题升级为 text-xs (12px)
    const offlineSubtitle = screen.getByText('支持批量 magnet / ed2k 链接')
    const shareSubtitle = screen.getByText('解析分享链接并直挂 STRM 或转存')
    expect(offlineSubtitle.className).toContain('text-xs')
    expect(shareSubtitle.className).toContain('text-xs')

    // 3. 消除「留空沿用默认目录」上下复读并精简 placeholder
    expect(screen.queryByText('留空沿用默认目录')).toBeNull()
    const savePathInput = screen.getByLabelText('离线保存目录（可选）') as HTMLInputElement
    expect(savePathInput.placeholder).toBe('默认离线目录（如 /离线下载/剧集）')
    fireEvent.change(savePathInput, { target: { value: '/离线/剧集' } })
    expect(screen.getByText('将离线到指定 115 目录')).toBeTruthy()

    // 4. 空态精简文案防孤字折行
    expect(screen.getByText('提交 magnet / ed2k 链接后在此追踪进度')).toBeTruthy()

    // 5. 115 授权状态条中段使用无框 Well（mp-well）替代嵌套 border-x
    const openApiPill = screen.getByRole('button', { name: /OpenAPI 未授权/ })
    expect(openApiPill.parentElement?.className).toContain('mp-well')
    expect(openApiPill.parentElement?.className).not.toContain('border-x')
  })

  it('Issue #167: SyncDeleteTab 精确渲染 executing 为「执行中」而非「已保留」，顶部统计不误显「全部已处理」且未知状态中性兜底', async () => {
    vi.spyOn(api, 'get').mockImplementation((async (endpoint: string) => {
      if (endpoint === 'cloud/sync-delete/config') {
        return { data: { enabled: true, mode: 'auto_both', webhook_base_url: 'http://example.invalid:3801' } }
      }
      if (endpoint === 'cloud/sync-delete/scripterx/status') {
        return { data: { servers: [] } }
      }
      return { data: {} }
    }) as any)

    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
    const records = [
      {
        id: 220,
        item_name: 'Sample Show Season 01',
        item_path: '/media/strm/TV/Sample Show/Season 01',
        strm_path: '/media/strm/TV/Sample Show/Season 01',
        cloud_path: '/media/TV/Sample Show/Season 01',
        status: 'executing',
        server_name: 'Emby',
        created_at: '2026-01-01T00:00:00Z',
      },
      {
        id: 221,
        item_name: 'Deleted Movie',
        item_path: '/media/strm/Movies/Deleted.strm',
        strm_path: '/media/strm/Movies/Deleted.strm',
        status: 'executed',
        server_name: 'Emby',
        created_at: '2026-01-01T00:00:00Z',
      },
      {
        id: 222,
        item_name: 'Kept Movie',
        item_path: '/media/strm/Movies/Kept.strm',
        strm_path: '/media/strm/Movies/Kept.strm',
        status: 'rejected',
        server_name: 'Emby',
        created_at: '2026-01-01T00:00:00Z',
      },
      {
        id: 223,
        item_name: 'Custom State Movie',
        item_path: '/media/strm/Movies/Custom.strm',
        strm_path: '/media/strm/Movies/Custom.strm',
        status: 'queued_retry',
        server_name: 'Emby',
        created_at: '2026-01-01T00:00:00Z',
      },
    ] as any

    const { rerender } = render(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <SyncDeleteTab records={records} onRefreshRecords={() => {}} />
        </MemoryRouter>
      </QueryClientProvider>,
    )

    // 1. 顶部统计在存在 executing 时显示「执行中 1 条」，绝不显示「全部已处理」
    expect(await screen.findByText('执行中 1 条')).toBeTruthy()
    expect(screen.queryByText('全部已处理')).toBeNull()

    // 2. executing 行精准渲染为「执行中」+ 后台清理中，不可勾选、无操作按钮
    expect(screen.getByText('执行中')).toBeTruthy()
    expect(screen.getByText('后台清理中')).toBeTruthy()
    expect(screen.queryByRole('checkbox', { name: /Sample Show Season 01/ })).toBeNull()
    expect(screen.queryByRole('button', { name: '仅删 STRM' })).toBeNull()

    // 3. executed -> 已删除；rejected -> 已保留（仅 1 个，executing/未知状态绝不落入「已保留」）；未知状态中性兜底
    expect(screen.getByText('已删除')).toBeTruthy()
    expect(screen.getAllByText('已保留')).toHaveLength(1)
    expect(screen.getByText('未知状态 (queued_retry)')).toBeTruthy()

    // 4. 全部变为终态（无 pending 且无 executing）后，顶部才显示「全部已处理」
    rerender(
      <QueryClientProvider client={qc}>
        <MemoryRouter>
          <SyncDeleteTab
            records={records.map((r: any) => (r.id === 220 ? { ...r, status: 'executed' } : r))}
            onRefreshRecords={() => {}}
          />
        </MemoryRouter>
      </QueryClientProvider>,
    )
    expect(screen.getByText('全部已处理')).toBeTruthy()
    expect(screen.queryByText(/执行中 \d+ 条/)).toBeNull()
  })

  it('Issue #167: CloudWorkbenchPage 存在 executing 记录时自动轮询刷新，状态变为 executed 后自动停止轮询', async () => {
    vi.useFakeTimers()
    try {
      let deleteConfirmFetchCount = 0
      vi.spyOn(api, 'get').mockImplementation((async (endpoint: string) => {
        if (endpoint === 'cloud/emby-delete-confirm') {
          deleteConfirmFetchCount += 1
          return {
            items: [
              {
                id: 301,
                server_name: 'Emby',
                item_id: 's-301',
                item_name: 'Polling Season S01',
                item_path: '/media/strm/TV/Polling Season/Season 01',
                strm_path: '/media/strm/TV/Polling Season/Season 01',
                status: deleteConfirmFetchCount === 1 ? 'executing' : 'executed',
                created_at: '2026-01-01T00:00:00Z',
              },
            ],
          }
        }
        if (endpoint === 'cloud/sync-delete/config') {
          return { data: { enabled: true, mode: 'auto_both' } }
        }
        if (endpoint === 'cloud/sync-delete/scripterx/status') {
          return { data: { servers: [] } }
        }
        if (endpoint === 'cloud/guard') {
          return { data: { state: 'healthy', has_openapi: true, has_cookie: true } }
        }
        if (endpoint === 'cloud/139/status') {
          return { configured: false }
        }
        if (endpoint === 'cloud/offline/tasks') {
          return { data: [] }
        }
        return { data: {} }
      }) as any)

      renderCloud('/cloud?tab=sync-delete')

      // 首次加载拿到 executing，显示「执行中 1 条」
      await vi.waitFor(() => {
        expect(deleteConfirmFetchCount).toBe(1)
        expect(screen.getByText('执行中 1 条')).toBeTruthy()
      })

      // 推进 2500ms 触发自动轮询，第二次返回 executed，页面自动切换为「已删除」与「全部已处理」
      await vi.advanceTimersByTimeAsync(2600)
      await vi.waitFor(() => {
        expect(deleteConfirmFetchCount).toBe(2)
        expect(screen.getByText('已删除')).toBeTruthy()
        expect(screen.getByText('全部已处理')).toBeTruthy()
      })

      // 继续推进 10 秒，确认不再有多余轮询请求
      await vi.advanceTimersByTimeAsync(10000)
      expect(deleteConfirmFetchCount).toBe(2)
    } finally {
      vi.useRealTimers()
    }
  })

  it('Issue #186: 参数设置页 115 Cookie 已配置时支持轻确认删除并刷新未配置状态，未配置时隐藏删除按钮', async () => {
    let hasCookie = true
    let cookiesMap: Record<string, string> = {
      web: 'UID=123456_A1_1700000000; CID=test_cid_placeholder; SEID=test_seid_placeholder',
    }

    vi.spyOn(api, 'get').mockImplementation((async (endpoint: string) => {
      if (endpoint === 'cloud/guard') {
        return {
          data: {
            state: hasCookie ? 'healthy' : 'unconfigured',
            active_channel: hasCookie ? 'cookie' : 'none',
            has_openapi: false,
            has_cookie: hasCookie,
            cookie_healthy: hasCookie,
            cookie_ready: hasCookie,
            cookie_expired: false,
            p0_queue: 0,
            p1_queue: 0,
            p2_queue: 0,
          },
        }
      }
      if (endpoint === 'system/setting/Cloud115Credentials') {
        return { data: { value: { openapi: {}, cookies: cookiesMap } } }
      }
      if (endpoint === 'system/setting/Storages') {
        return { data: { value: [{ type: 'u115', name: '115 主盘', config: {} }] } }
      }
      if (endpoint === 'system/setting/U115StrmConfig') {
        return { data: { value: { channel_priority: 'cookie_first', api_qps: 1.5, downurl_qps: 1 } } }
      }
      if (endpoint === 'system/setting/Cloud115Config') {
        return { data: { value: {} } }
      }
      if (endpoint === 'system/env') {
        return { data: {} }
      }
      if (endpoint === 'cloud115/upload-policy') {
        return { data: { non_rapid_strategy: 'upload_now' } }
      }
      return { data: {} }
    }) as any)

    const delSpy = vi.spyOn(api, 'delete').mockImplementation((async (endpoint: string) => {
      if (endpoint === 'cloud/auth/cookie') {
        hasCookie = false
        cookiesMap = {}
        return {
          success: true,
          message: '已清空 115 Cookie 凭证',
          data: { app: 'all', removed_apps: ['web'], remaining_apps: [], has_cookie: false },
        }
      }
      return { success: true }
    }) as any)

    renderCloud('/cloud?tab=settings')

    // 1. 已配置 115 Cookie：显示「已登录 · 网页端」与「删除 Cookie」按钮
    expect(await screen.findByText('已登录 · 网页端')).toBeInTheDocument()
    const deleteBtn = screen.getByRole('button', { name: /删除 Cookie/ })
    expect(deleteBtn).toBeInTheDocument()

    // 2. 点击「删除 Cookie」进入内联轻确认，先点取消不触发删除请求
    fireEvent.click(deleteBtn)
    expect(screen.getByRole('button', { name: '确认删除' })).toBeInTheDocument()
    fireEvent.click(screen.getByRole('button', { name: '取消' }))
    expect(delSpy).not.toHaveBeenCalled()

    // 3. 再次点击并确认删除 -> 触发 DELETE cloud/auth/cookie -> 状态刷新为「未登录」且隐藏删除按钮
    fireEvent.click(screen.getByRole('button', { name: /删除 Cookie/ }))
    fireEvent.click(screen.getByRole('button', { name: '确认删除' }))

    await waitFor(() => {
      expect(delSpy).toHaveBeenCalledWith('cloud/auth/cookie')
    })
    expect(await screen.findByText('未登录')).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: /删除 Cookie/ })).toBeNull()
  })

  it('LOOP10-03: 保存期间继续编辑不丢失脏态（以提交瞬间快照更新 baseline 而非最新闭包表单）', async () => {
    mockDefaultCloudApis()
    let resolveConfigSave: ((val: { success: boolean }) => void) | null = null
    let resolveRateSave: ((val: { success: boolean }) => void) | null = null
    let resolveUploadSave: ((val: { success: boolean }) => void) | null = null

    vi.spyOn(api, 'post').mockImplementation(((endpoint: string) => {
      if (endpoint === 'mediaproxy/config') {
        return new Promise<{ success: boolean }>(resolve => {
          resolveConfigSave = resolve
        })
      }
      if (endpoint === 'system/setting/U115StrmConfig') {
        return new Promise<{ success: boolean }>(resolve => {
          resolveRateSave = resolve
        })
      }
      return Promise.resolve({ success: true })
    }) as any)
    vi.spyOn(api, 'put').mockImplementation(((endpoint: string) => {
      if (endpoint === 'cloud115/upload-policy') {
        return new Promise<{ success: boolean }>(resolve => {
          resolveUploadSave = resolve
        })
      }
      return Promise.resolve({ success: true })
    }) as any)

    // 1. Neo-Warp 保存期间继续修改上游地址 -> 保存返回后依然保留未保存脏态与最新输入
    const view1 = renderCloud('/cloud?tab=neowarp')
    const urlInput = await screen.findByDisplayValue('http://192.168.1.10:8096')
    fireEvent.change(urlInput, { target: { value: 'http://192.168.1.11:8096' } })
    const saveBar1 = await screen.findByLabelText('未保存更改')
    fireEvent.click(within(saveBar1).getByRole('button', { name: '保存' }))
    await waitFor(() => {
      expect(resolveConfigSave).not.toBeNull()
    })

    // 请求在途继续修改为 192.168.1.99
    fireEvent.change(urlInput, { target: { value: 'http://192.168.1.99:8096' } })
    resolveConfigSave!({ success: true })

    await waitFor(() => {
      expect(screen.getByText(/未保存 1 项/)).toBeInTheDocument()
      expect((urlInput as HTMLInputElement).value).toBe('http://192.168.1.99:8096')
    })
    view1.unmount()

    // 2. 115 速率保存期间继续修改临时目录 -> 保存返回后仍保持未保存 1 项
    const view2 = renderCloud('/cloud?tab=settings')
    const tempDirInput = await screen.findByDisplayValue('/TempStream')
    fireEvent.change(tempDirInput, { target: { value: '/TempStreamA' } })
    const saveBar2 = await screen.findByLabelText('未保存更改')
    fireEvent.click(within(saveBar2).getByRole('button', { name: '保存' }))
    await waitFor(() => {
      expect(resolveRateSave).not.toBeNull()
    })
    fireEvent.change(tempDirInput, { target: { value: '/TempStreamB' } })
    resolveRateSave!({ success: true })

    await waitFor(() => {
      expect(screen.getByText(/有 1 项未保存更改/)).toBeInTheDocument()
      expect((tempDirInput as HTMLInputElement).value).toBe('/TempStreamB')
    })
    view2.unmount()

    // 3. 上传策略保存期间继续切换策略 -> 保存返回后仍保持未保存 1 项
    const view3 = renderCloud('/cloud?tab=settings')
    fireEvent.click(await screen.findByRole('button', { name: /云端上传与秒传策略/ }))
    const delayRadio = await screen.findByRole('radio', { name: /延迟等待秒传/ })
    const rapidOnlyRadio = screen.getByRole('radio', { name: /仅允许秒传/ })
    fireEvent.click(delayRadio)
    const saveBar3 = await screen.findByLabelText('未保存更改')
    fireEvent.click(within(saveBar3).getByRole('button', { name: '保存' }))
    await waitFor(() => {
      expect(resolveUploadSave).not.toBeNull()
    })
    // 请求在途继续切换为「仅允许秒传」-> 与已提交快照不同，应仍显示未保存 1 项
    fireEvent.click(rapidOnlyRadio)
    resolveUploadSave!({ success: true })

    await waitFor(() => {
      expect(screen.getByText(/有 1 项未保存更改/)).toBeInTheDocument()
      expect(rapidOnlyRadio.getAttribute('aria-checked')).toBe('true')
    })
    view3.unmount()

    // 4. STRM 策略保存期间继续编辑输出目录 -> 保存返回后仍保持未保存 1 项
    resolveRateSave = null
    renderCloud('/cloud?tab=settings')
    fireEvent.click(await screen.findByRole('button', { name: /STRM 生成与路径模板/ }))
    const strmDirInput = await screen.findByDisplayValue('/media/strm')
    fireEvent.change(strmDirInput, { target: { value: '/media/strm-a' } })
    const saveBar4 = await screen.findByLabelText('未保存更改')
    fireEvent.click(within(saveBar4).getByRole('button', { name: '保存' }))
    await waitFor(() => {
      expect(resolveRateSave).not.toBeNull()
    })
    fireEvent.change(strmDirInput, { target: { value: '/media/strm-b' } })
    resolveRateSave!({ success: true })

    await waitFor(() => {
      expect(screen.getByText(/有 1 项未保存更改/)).toBeInTheDocument()
      expect((strmDirInput as HTMLInputElement).value).toBe('/media/strm-b')
    })
  })

  it('LOOP10-04: 反代配置加载失败时禁用「启动反代」，水合后启动与保存保留远端 default_storage 与 prewarm_on_progress', async () => {
    let failWarpConfig = true
    vi.spyOn(api, 'get').mockImplementation((async (endpoint: string) => {
      if (endpoint === 'mediaproxy/metrics') {
        return { enabled: false, listen_port: 8097, requests_today: 0 }
      }
      if (endpoint === 'mediaproxy/config') {
        if (failWarpConfig) {
          throw new Error('读取 NeoWarpConfig 失败')
        }
        return {
          data: {
            listen_addr: ':8097',
            server_name: 'Emby',
            server_type: 'emby',
            upstream_url: 'http://192.168.1.10:8096',
            default_storage: 'u139',
            prewarm_on_progress: false,
          },
        }
      }
      if (endpoint === 'system/setting/MediaServers') {
        return { data: { value: [{ name: 'Emby', type: 'emby', config: { host: 'http://192.168.1.10:8096' } }] } }
      }
      if (endpoint === 'cloud/guard') {
        return { data: { state: 'healthy', active_channel: 'cookie' } }
      }
      if (endpoint === 'cloud/emby-delete-confirm') return { items: [] }
      return { data: {} }
    }) as any)
    const postSpy = vi.spyOn(api, 'post').mockResolvedValue({ success: true })

    renderCloud('/cloud?tab=neowarp')

    // 1. 加载失败时展示错误横幅且「启动反代」按钮禁用，点击绝不发 mediaproxy/start
    expect(await screen.findByText(/加载 302 反代配置失败/)).toBeInTheDocument()
    const startBtn = screen.getByRole('button', { name: /启动反代/ })
    expect(startBtn).toBeDisabled()
    fireEvent.click(startBtn)
    expect(postSpy).not.toHaveBeenCalledWith('mediaproxy/start', expect.anything())

    // 2. 重试恢复加载后解锁「启动反代」，且 payload 保留远端 default_storage: 'u139' 与 prewarm_on_progress: false
    failWarpConfig = false
    fireEvent.click(screen.getByRole('button', { name: /重试/ }))
    await screen.findByDisplayValue('http://192.168.1.10:8096')
    await waitFor(() => {
      expect(screen.getByRole('button', { name: /启动反代/ })).not.toBeDisabled()
    })

    fireEvent.click(screen.getByRole('button', { name: /启动反代/ }))
    await waitFor(() => {
      expect(postSpy).toHaveBeenCalledWith(
        'mediaproxy/start',
        expect.objectContaining({
          default_storage: 'u139',
          prewarm_on_progress: false,
          upstream_url: 'http://192.168.1.10:8096',
        }),
      )
    })
  })
})
