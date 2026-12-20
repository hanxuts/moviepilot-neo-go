import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { afterEach, describe, expect, it, vi } from 'vitest'
import { TooltipProvider, toast } from '@/design-system'
import { api } from '@/lib/api/client'
import { StrmManagementTab } from './StrmManagementTab'

interface CapturedRecordCall {
  params: Record<string, unknown> | undefined
  signal: AbortSignal | undefined
}

function renderStrmTab() {
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  return render(
    <QueryClientProvider client={qc}>
      <TooltipProvider delayDuration={0}>
        <MemoryRouter>
          <StrmManagementTab
            onOpenCleanOrphan={vi.fn()}
            onTriggerLifeEvent={vi.fn()}
            lifeEventPending={false}
            onTriggerAudit={vi.fn()}
            auditPending={false}
          />
        </MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  )
}

function mockBaseOverviewAndAudit(
  recordsHandler: (params: Record<string, unknown> | undefined, opts?: { signal?: AbortSignal }) => Promise<unknown>,
) {
  return vi.spyOn(api, 'get').mockImplementation(((
    endpoint: string,
    params?: Record<string, unknown>,
    opts?: { signal?: AbortSignal },
  ) => {
    if (endpoint === 'cloud/strm/overview') {
      return Promise.resolve({
        data: {
          config: { strm_output_dir: '/media/strm' },
          mappings: [],
          custom_mappings: [],
          total_strm: 1,
          mediainfo_ready: 1,
          mediainfo_pending: 0,
          mediainfo_failed: 0,
          generate_status: {
            running: false,
            mode: 'incremental',
            mappings_total: 0,
            mappings_done: 0,
            scanned_dirs: 0,
            scanned_files: 0,
            created: 0,
            updated: 0,
            unchanged: 0,
            skipped_bdmv: 0,
            skipped_staging: 0,
            cleaned_orphans: 0,
            errors: 0,
          },
        },
      })
    }
    if (endpoint === 'cloud/strm/audit') {
      return Promise.resolve({ libraries: [] })
    }
    if (endpoint === 'cloud/strm/records') {
      return recordsHandler(params, opts)
    }
    return Promise.resolve({})
  }) as any)
}

describe('StrmManagementTab 搜索防抖、IME 组合态与 AbortSignal 回归校验', () => {
  afterEach(() => {
    vi.useRealTimers()
    cleanup()
    vi.restoreAllMocks()
  })

  it('以 20ms 间隔连续输入 zzzzz 时防抖期内不逐键查询，结束后仅对 zzzzz 发出 1 次查询', async () => {
    vi.useFakeTimers()
    const recordCalls: CapturedRecordCall[] = []

    mockBaseOverviewAndAudit((params, opts) => {
      recordCalls.push({ params, signal: opts?.signal })
      return Promise.resolve({ items: [] })
    })

    renderStrmTab()
    await act(async () => {
      await Promise.resolve()
    })

    expect(recordCalls).toHaveLength(1)
    expect(recordCalls[0]?.params?.q).toBeUndefined()
    expect(recordCalls[0]?.signal).toBeInstanceOf(AbortSignal)

    const input = screen.getByLabelText('搜索 STRM 记录')
    const sequence = ['z', 'zz', 'zzz', 'zzzz', 'zzzzz']
    for (let i = 0; i < sequence.length; i += 1) {
      fireEvent.change(input, { target: { value: sequence[i] } })
      if (i < sequence.length - 1) {
        await act(async () => {
          await vi.advanceTimersByTimeAsync(20)
        })
      }
    }

    // 防抖窗口结束前不发出新请求
    await act(async () => {
      await vi.advanceTimersByTimeAsync(200)
    })
    expect(recordCalls).toHaveLength(1)

    // 防抖结束后仅针对最终词 zzzzz 发出 1 次请求
    await act(async () => {
      await vi.advanceTimersByTimeAsync(100)
    })
    expect(recordCalls).toHaveLength(2)
    expect(recordCalls[1]?.params?.q).toBe('zzzzz')
    expect(recordCalls[1]?.signal).toBeInstanceOf(AbortSignal)
  })

  it('IME 组合输入期间不提前触发查询，compositionEnd 后按防抖生效值触发 1 次查询', async () => {
    vi.useFakeTimers()
    const recordCalls: CapturedRecordCall[] = []

    mockBaseOverviewAndAudit((params, opts) => {
      recordCalls.push({ params, signal: opts?.signal })
      return Promise.resolve({ items: [] })
    })

    renderStrmTab()
    await act(async () => {
      await Promise.resolve()
    })
    expect(recordCalls).toHaveLength(1)

    const input = screen.getByLabelText('搜索 STRM 记录')
    fireEvent.compositionStart(input)
    fireEvent.change(input, { target: { value: 'h' } })
    fireEvent.change(input, { target: { value: 'he' } })
    fireEvent.change(input, { target: { value: 'hecheng' } })

    // 组合输入期间即使超过防抖时长也不触发请求
    await act(async () => {
      await vi.advanceTimersByTimeAsync(500)
    })
    expect(recordCalls).toHaveLength(1)

    // 结束组合输入后，经防抖触发 1 次最终查询
    fireEvent.compositionEnd(input, { target: { value: '合成剧集' } })
    await act(async () => {
      await vi.advanceTimersByTimeAsync(200)
    })
    expect(recordCalls).toHaveLength(1)

    await act(async () => {
      await vi.advanceTimersByTimeAsync(100)
    })
    expect(recordCalls).toHaveLength(2)
    expect(recordCalls[1]?.params?.q).toBe('合成剧集')
  })

  it('新查询开始与组件卸载时 abort 前序在途请求，且优雅忽略 AbortError 不误报错误或回写旧结果', async () => {
    vi.useFakeTimers()
    const toastErrSpy = vi.spyOn(toast, 'error').mockImplementation(() => '')
    const recordCalls: CapturedRecordCall[] = []
    const slowFirstDeferred: {
      resolve?: (v: unknown) => void
      reject?: (err: unknown) => void
    } = {}

    mockBaseOverviewAndAudit((params, opts) => {
      recordCalls.push({ params, signal: opts?.signal })
      if (recordCalls.length === 1) {
        return Promise.resolve({ items: [] })
      }
      if (recordCalls.length === 2) {
        return new Promise((resolve, reject) => {
          slowFirstDeferred.resolve = resolve
          slowFirstDeferred.reject = reject
          opts?.signal?.addEventListener('abort', () => {
            const abortErr = new Error('Aborted')
            abortErr.name = 'AbortError'
            reject(abortErr)
          })
        })
      }
      if (recordCalls.length === 3) {
        return Promise.resolve({
          items: [
            {
              id: 202,
              media_rel_path: '/media/strm/new-result.strm',
              cloud_path: '/cloud/new-result.mkv',
              source: 'u115',
              pick_code: 'pc-new',
              file_size: 1024,
              mediainfo_status: 'ready',
            },
          ],
        })
      }
      // 第 4 次保持挂起，用于验证组件卸载时自动 abort
      return new Promise(() => {})
    })

    const view = renderStrmTab()
    await act(async () => {
      await Promise.resolve()
    })
    expect(recordCalls).toHaveLength(1)

    // 触发第 2 次查询（慢请求，保持在途）
    const input = screen.getByLabelText('搜索 STRM 记录')
    fireEvent.change(input, { target: { value: 'alpha' } })
    await act(async () => {
      await vi.advanceTimersByTimeAsync(300)
    })
    expect(recordCalls).toHaveLength(2)
    const slowSignal = recordCalls[1]?.signal
    expect(slowSignal).toBeInstanceOf(AbortSignal)
    expect(slowSignal?.aborted).toBe(false)

    // 在第 2 次请求未完成时切换筛选条件，立即发起第 3 次查询并 abort 第 2 次
    fireEvent.click(screen.getByRole('radio', { name: '就绪' }))
    await act(async () => {
      await Promise.resolve()
    })

    expect(recordCalls).toHaveLength(3)
    expect(slowSignal?.aborted).toBe(true)

    // 模拟极端情况下旧回调仍尝试 resolve/reject，均不应覆盖新结果或触发错误
    slowFirstDeferred.resolve?.({
      items: [
        {
          id: 101,
          media_rel_path: '/media/strm/stale-result.strm',
          cloud_path: '/cloud/stale-result.mkv',
          source: 'u115',
          pick_code: 'pc-stale',
          file_size: 512,
          mediainfo_status: 'ready',
        },
      ],
    })
    slowFirstDeferred.reject?.(Object.assign(new Error('Aborted'), { name: 'AbortError' }))
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0)
    })

    expect(screen.getByText('new-result.strm')).toBeTruthy()
    expect(screen.queryByText('stale-result.strm')).toBeNull()
    expect(screen.queryByText('加载 STRM 索引失败')).toBeNull()
    expect(toastErrSpy).not.toHaveBeenCalled()

    // 发起第 4 次挂起请求并卸载组件，验证卸载时 abort 在途请求
    fireEvent.click(screen.getByRole('radio', { name: '待探测' }))
    await act(async () => {
      await Promise.resolve()
    })
    expect(recordCalls).toHaveLength(4)
    const unmountSignal = recordCalls[3]?.signal
    expect(unmountSignal?.aborted).toBe(false)

    view.unmount()
    expect(unmountSignal?.aborted).toBe(true)
    expect(toastErrSpy).not.toHaveBeenCalled()
  })

  it('点击清空搜索按钮时立即触发清空查询而不等待防抖', async () => {
    vi.useFakeTimers()
    const recordCalls: CapturedRecordCall[] = []

    mockBaseOverviewAndAudit((params, opts) => {
      recordCalls.push({ params, signal: opts?.signal })
      return Promise.resolve({ items: [] })
    })

    renderStrmTab()
    await act(async () => {
      await Promise.resolve()
    })

    const input = screen.getByLabelText('搜索 STRM 记录')
    fireEvent.change(input, { target: { value: 'demo' } })
    await act(async () => {
      await vi.advanceTimersByTimeAsync(300)
    })
    expect(recordCalls).toHaveLength(2)
    expect(recordCalls[1]?.params?.q).toBe('demo')

    fireEvent.click(screen.getByRole('button', { name: '清空搜索' }))
    await act(async () => {
      await Promise.resolve()
    })
    expect(recordCalls).toHaveLength(3)
    expect(recordCalls[2]?.params?.q).toBeUndefined()
  })

  it('Batch UI 2: 添加云盘同步目录弹窗描述精简为单行明确指引', async () => {
    mockBaseOverviewAndAudit(() => Promise.resolve({ items: [] }))

    renderStrmTab()
    const addBtn = await screen.findByRole('button', { name: /添加目录/ })
    fireEvent.click(addBtn)

    expect(
      await screen.findByText('仅补充未在整理目录中的存量云盘路径（115 / 移动云盘）'),
    ).toBeTruthy()
  })
})
