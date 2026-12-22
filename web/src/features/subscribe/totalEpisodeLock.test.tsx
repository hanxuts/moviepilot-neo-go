import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MemoryRouter } from 'react-router-dom'
import { TooltipProvider, useToastStore } from '@/design-system'
import { api } from '@/lib/api/client'
import { useAuthStore } from '@/stores/authStore'
import { SubscribeFormDialog } from './SubscribeFormDialog'

function renderWithProviders(ui: React.ReactElement) {
  const qc = new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  })
  return render(
    <QueryClientProvider client={qc}>
      <TooltipProvider delayDuration={0}>
        <MemoryRouter>{ui}</MemoryRouter>
      </TooltipProvider>
    </QueryClientProvider>,
  )
}

describe('SubscribeFormDialog 总集数显式锁按钮与自动追更契约', () => {
  beforeEach(() => {
    useToastStore.setState({ items: [] })
    useAuthStore.setState({
      token: 'admin-token',
      hydrated: true,
      user: { id: 1, name: 'admin', is_active: true, is_superuser: true },
    })
  })

  afterEach(() => {
    cleanup()
    vi.restoreAllMocks()
    useToastStore.setState({ items: [] })
    useAuthStore.setState({ token: null, user: null, hydrated: false })
  })

  it('编辑未锁定订阅修改总集数但不点锁时，仍提交 manual_total_episode=false；点击锁按钮后提交 true', async () => {
    vi.spyOn(api, 'get').mockResolvedValue([] as any)
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({ success: true } as any)

    renderWithProviders(
      <SubscribeFormDialog
        open
        onOpenChange={() => {}}
        subscribe={{
          id: 101,
          name: '葬送的芙莉莲',
          year: '2026',
          type: '电视剧',
          tmdbid: 209867,
          season: 2,
          total_episode: 6,
          manual_total_episode: false,
          state: 'R',
        }}
      />,
    )

    await waitFor(() => {
      expect(screen.getByText('自动追更')).toBeInTheDocument()
    })

    const lockBtn = screen.getByRole('button', { name: '锁定总集数防止自动调整' })
    expect(lockBtn).toHaveAttribute('aria-pressed', 'false')

    // 1. 直接修改总集数为 12 但不点锁，提交后 manual_total_episode 仍为 false（自动追更）
    const totalInput = screen.getByLabelText('总集数')
    fireEvent.change(totalInput, { target: { value: '12' } })
    fireEvent.click(screen.getByRole('button', { name: '保存修改' }))

    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledTimes(1)
    })
    const firstPayload = putSpy.mock.calls[0][1] as Record<string, unknown>
    expect(firstPayload.total_episode).toBe(12)
    expect(firstPayload.manual_total_episode).toBe(false)

    // 2. 点击锁按钮锁定后，状态变为「已锁定」并提交 manual_total_episode=true
    fireEvent.click(lockBtn)
    expect(screen.getByText('已锁定')).toBeInTheDocument()
    const unlockBtn = screen.getByRole('button', { name: '解锁总集数以恢复自动追更' })
    expect(unlockBtn).toHaveAttribute('aria-pressed', 'true')

    fireEvent.click(screen.getByRole('button', { name: '保存修改' }))
    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledTimes(2)
    })
    const secondPayload = putSpy.mock.calls[1][1] as Record<string, unknown>
    expect(secondPayload.total_episode).toBe(12)
    expect(secondPayload.manual_total_episode).toBe(true)
  })

  it('编辑已锁定订阅时初始展示「已锁定」，仅点击解锁即可保存并提交 manual_total_episode=false', async () => {
    vi.spyOn(api, 'get').mockResolvedValue([] as any)
    const putSpy = vi.spyOn(api, 'put').mockResolvedValue({ success: true } as any)

    renderWithProviders(
      <SubscribeFormDialog
        open
        onOpenChange={() => {}}
        subscribe={{
          id: 102,
          name: '某连载剧',
          year: '2026',
          type: '电视剧',
          tmdbid: 990051,
          season: 1,
          total_episode: 6,
          manual_total_episode: true,
          state: 'R',
        }}
      />,
    )

    await waitFor(() => {
      expect(screen.getByText('已锁定')).toBeInTheDocument()
    })

    const unlockBtn = screen.getByRole('button', { name: '解锁总集数以恢复自动追更' })
    fireEvent.click(unlockBtn)
    expect(screen.getByText('自动追更')).toBeInTheDocument()

    fireEvent.click(screen.getByRole('button', { name: '保存修改' }))
    await waitFor(() => {
      expect(putSpy).toHaveBeenCalledTimes(1)
    })
    const payload = putSpy.mock.calls[0][1] as Record<string, unknown>
    expect(payload.total_episode).toBe(6)
    expect(payload.manual_total_episode).toBe(false)
  })
})
