import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { useAuthStore } from '@/stores/authStore'
import { createFetchSSE } from './sse'

describe('createFetchSSE 鉴权与非重试 4xx 守卫', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    useAuthStore.setState({
      token: 'valid-token',
      user: { id: 1, name: 'admin', is_superuser: true },
    })
  })

  afterEach(() => {
    vi.useRealTimers()
    vi.restoreAllMocks()
    useAuthStore.setState({ token: null, user: null })
  })

  it('收到 401 时调用 resetSession 并立即终止重连', async () => {
    const fetchMock = vi.fn().mockResolvedValue(new Response(null, { status: 401 }))
    vi.stubGlobal('fetch', fetchMock)

    const onError = vi.fn()
    const onClose = vi.fn()

    const handle = createFetchSSE('system/logging', {
      reconnect: true,
      maxRetries: 12,
      initialRetryMs: 100,
      onEvent: vi.fn(),
      onError,
      onClose,
    })

    await vi.advanceTimersByTimeAsync(5000)

    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(useAuthStore.getState().token).toBeNull()
    expect(useAuthStore.getState().user).toBeNull()
    expect(onError).toHaveBeenCalledTimes(1)
    expect(onError.mock.calls[0][1]).toBeUndefined()
    expect(onClose).toHaveBeenCalledTimes(1)
    handle.close()
  })

  it('收到 403 / 404 时直接报错回调并停止重连，不清空会话', async () => {
    for (const status of [403, 404]) {
      useAuthStore.setState({
        token: 'valid-token',
        user: { id: 1, name: 'admin', is_superuser: true },
      })
      const fetchMock = vi.fn().mockResolvedValue(new Response(null, { status }))
      vi.stubGlobal('fetch', fetchMock)

      const onError = vi.fn()
      const onClose = vi.fn()

      const handle = createFetchSSE('system/logging', {
        reconnect: true,
        maxRetries: 12,
        initialRetryMs: 100,
        onEvent: vi.fn(),
        onError,
        onClose,
      })

      await vi.advanceTimersByTimeAsync(5000)

      expect(fetchMock).toHaveBeenCalledTimes(1)
      expect(useAuthStore.getState().token).toBe('valid-token')
      expect(onError).toHaveBeenCalledTimes(1)
      expect(onError.mock.calls[0][1]).toBeUndefined()
      expect(onClose).toHaveBeenCalledTimes(1)
      handle.close()
    }
  })

  it('HUNT2-11: 服务端持续返回 200 空流时按 maxRetries 指数退避熔断并触发 onClose，避免无限重连风暴', async () => {
    const fetchMock = vi.fn().mockImplementation(async () => {
      const emptyStream = new ReadableStream<Uint8Array>({
        start(ctrl) {
          ctrl.close()
        },
      })
      return new Response(emptyStream, {
        status: 200,
        headers: { 'Content-Type': 'text/event-stream' },
      })
    })
    vi.stubGlobal('fetch', fetchMock)

    const onOpen = vi.fn()
    const onError = vi.fn()
    const onClose = vi.fn()

    const handle = createFetchSSE('system/logging', {
      reconnect: true,
      maxRetries: 2,
      initialRetryMs: 1000,
      maxRetryMs: 15000,
      onOpen,
      onEvent: vi.fn(),
      onError,
      onClose,
    })

    // 初始请求立即 EOF -> 排入第 1 次重连（1000ms）
    await vi.advanceTimersByTimeAsync(0)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(onError).toHaveBeenLastCalledWith(expect.any(Error), 1000)
    expect(onClose).not.toHaveBeenCalled()

    // 第 1 次重连 -> 排入第 2 次重连（2000ms）
    await vi.advanceTimersByTimeAsync(1000)
    expect(fetchMock).toHaveBeenCalledTimes(2)
    expect(onError).toHaveBeenLastCalledWith(expect.any(Error), 2000)
    expect(onClose).not.toHaveBeenCalled()

    // 第 2 次重连仍 200 空流 -> 达到 maxRetries=2，立即熔断并触发 onClose
    await vi.advanceTimersByTimeAsync(2000)
    expect(fetchMock).toHaveBeenCalledTimes(3)
    expect(onError).toHaveBeenCalledTimes(3)
    expect(onError.mock.calls[2][1]).toBeUndefined()
    expect(onClose).toHaveBeenCalledTimes(1)

    // 持续推进 60s 不得再发起任何 fetch
    await vi.advanceTimersByTimeAsync(60_000)
    expect(fetchMock).toHaveBeenCalledTimes(3)
    expect(onClose).toHaveBeenCalledTimes(1)
    handle.close()
  })

  it('HUNT2-11 / LOOP10-05: 仅在连接稳定存活超过 5s 后才重置退避计数，短命流收到事件后瞬断不得清零 retryCount', async () => {
    const encoder = new TextEncoder()
    let callIdx = 0
    let secondStreamCtrl: ReadableStreamDefaultController<Uint8Array> | null = null
    const fetchMock = vi.fn().mockImplementation(async () => {
      callIdx += 1
      if (callIdx === 2) {
        // 第 2 次连接保持存活超过 STABLE_CONNECTION_RESET_MS (5000ms) 且发送有效事件后再断开
        const stream = new ReadableStream<Uint8Array>({
          start(ctrl) {
            secondStreamCtrl = ctrl
            ctrl.enqueue(encoder.encode('id: evt-1\ndata: hello\n\n'))
          },
        })
        return new Response(stream, {
          status: 200,
          headers: { 'Content-Type': 'text/event-stream' },
        })
      }
      const stream = new ReadableStream<Uint8Array>({
        start(ctrl) {
          ctrl.close()
        },
      })
      return new Response(stream, {
        status: 200,
        headers: { 'Content-Type': 'text/event-stream' },
      })
    })
    vi.stubGlobal('fetch', fetchMock)

    const onEvent = vi.fn()
    const onError = vi.fn()
    const onClose = vi.fn()

    const handle = createFetchSSE('system/logging', {
      reconnect: true,
      maxRetries: 2,
      initialRetryMs: 1000,
      maxRetryMs: 15000,
      onEvent,
      onError,
      onClose,
    })

    // 第 1 次空流 -> retryCount=1, backoff=1000ms
    await vi.advanceTimersByTimeAsync(0)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(onError).toHaveBeenLastCalledWith(expect.any(Error), 1000)

    // 第 2 次收到有效事件并稳定存活 5000ms -> 触发稳定性计时器归零 retryCount
    await vi.advanceTimersByTimeAsync(1000)
    expect(fetchMock).toHaveBeenCalledTimes(2)
    expect(onEvent).toHaveBeenCalledWith(expect.objectContaining({ id: 'evt-1', data: 'hello' }))
    await vi.advanceTimersByTimeAsync(5000)

    // 稳定存活后再断开 -> retryCount 已归零，重连退避重新从 1000ms 开始
    secondStreamCtrl!.close()
    await vi.advanceTimersByTimeAsync(0)
    expect(onError).toHaveBeenLastCalledWith(expect.any(Error), 1000)
    expect(onClose).not.toHaveBeenCalled()

    // 第 3 次空流 -> retryCount=2, backoff=2000ms
    await vi.advanceTimersByTimeAsync(1000)
    expect(fetchMock).toHaveBeenCalledTimes(3)
    expect(onError).toHaveBeenLastCalledWith(expect.any(Error), 2000)
    expect(onClose).not.toHaveBeenCalled()

    // 第 4 次空流 -> 达到 maxRetries=2 熔断
    await vi.advanceTimersByTimeAsync(2000)
    expect(fetchMock).toHaveBeenCalledTimes(4)
    expect(onClose).toHaveBeenCalledTimes(1)
    handle.close()
  })

  it('LOOP10-05: 服务端持续发送 retry: 0 与单条事件后瞬断时，钳制最小退避 >= 1000ms 并按 maxRetries 熔断', async () => {
    const encoder = new TextEncoder()
    const fetchMock = vi.fn().mockImplementation(async () => {
      const stream = new ReadableStream<Uint8Array>({
        start(ctrl) {
          ctrl.enqueue(encoder.encode('retry: 0\ndata: ping\n\n'))
          ctrl.close()
        },
      })
      return new Response(stream, {
        status: 200,
        headers: { 'Content-Type': 'text/event-stream' },
      })
    })
    vi.stubGlobal('fetch', fetchMock)

    const onEvent = vi.fn()
    const onError = vi.fn()
    const onClose = vi.fn()

    const handle = createFetchSSE('system/logging', {
      reconnect: true,
      maxRetries: 3,
      initialRetryMs: 1000,
      maxRetryMs: 15000,
      onEvent,
      onError,
      onClose,
    })

    // 推进 50ms 不应发生 0ms 紧循环重连，仍只有初始 1 次请求且排入 1000ms 退避
    await vi.advanceTimersByTimeAsync(50)
    expect(fetchMock).toHaveBeenCalledTimes(1)
    expect(onEvent).toHaveBeenCalledTimes(1)
    expect(onError).toHaveBeenLastCalledWith(expect.any(Error), 1000)
    expect(onClose).not.toHaveBeenCalled()

    // 连续 3 次重连后达到 maxRetries=3 熔断并触发 onClose（总计 4 次 fetch）
    await vi.advanceTimersByTimeAsync(1000)
    expect(fetchMock).toHaveBeenCalledTimes(2)
    expect(onError).toHaveBeenLastCalledWith(expect.any(Error), 1000)

    await vi.advanceTimersByTimeAsync(1000)
    expect(fetchMock).toHaveBeenCalledTimes(3)
    expect(onError).toHaveBeenLastCalledWith(expect.any(Error), 1000)

    await vi.advanceTimersByTimeAsync(1000)
    expect(fetchMock).toHaveBeenCalledTimes(4)
    expect(onError.mock.calls[3][1]).toBeUndefined()
    expect(onClose).toHaveBeenCalledTimes(1)

    // 熔断后推进 60s 不再发起任何重连
    await vi.advanceTimersByTimeAsync(60_000)
    expect(fetchMock).toHaveBeenCalledTimes(4)
    handle.close()
  })
})
