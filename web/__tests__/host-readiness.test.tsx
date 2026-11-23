import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'

const live = vi.fn()
const ready = vi.fn()
vi.mock('@/lib/api/readiness', () => ({ fetchLiveness: () => live(), fetchReadiness: () => ready() }))

import { HostReadiness } from '@/components/host-readiness'

const okReady = {
  state: 'ready',
  checks: { config: 'ok', secret_cache: 'ok', rotation_engine: 'ok', rotation_journal: 'ok' },
  optional: { container_watcher: 'ok', durable_audit: 'disabled' },
}

describe('HostReadiness', () => {
  beforeEach(() => {
    live.mockReset()
    ready.mockReset()
  })

  it('shows liveness and readiness as two separate indicators', async () => {
    live.mockResolvedValue(true)
    ready.mockResolvedValue({ ...okReady, state: 'not_ready', checks: { ...okReady.checks, rotation_engine: 'unavailable' } })
    render(<HostReadiness />)
    await waitFor(() => expect(screen.getByTestId('liveness-badge')).toBeInTheDocument())
    expect(screen.getByTestId('liveness-badge')).toHaveTextContent('Alive')
    expect(screen.getByTestId('readiness-badge')).toHaveTextContent('Not ready')
    expect(screen.getByText('Agent liveness (/health)')).toBeInTheDocument()
    expect(screen.getByText('Agent readiness (/readyz)')).toBeInTheDocument()
  })

  it('alive and ready', async () => {
    live.mockResolvedValue(true)
    ready.mockResolvedValue(okReady)
    render(<HostReadiness />)
    await waitFor(() => expect(screen.getByTestId('readiness-badge')).toHaveTextContent('Ready'))
    expect(screen.getByTestId('liveness-badge')).toHaveTextContent('Alive')
  })

  it('unreachable agent is reported as unreachable with readiness unknown', async () => {
    live.mockResolvedValue(false)
    ready.mockResolvedValue({ state: 'unknown', checks: {}, optional: {} })
    render(<HostReadiness />)
    await waitFor(() => expect(screen.getByTestId('liveness-badge')).toHaveTextContent('Unreachable'))
    expect(screen.getByTestId('readiness-badge')).toHaveTextContent('Unknown')
  })

  it('lists optional dependencies separately and says a wired watcher does not prove Docker connectivity', async () => {
    live.mockResolvedValue(true)
    ready.mockResolvedValue({ ...okReady, optional: { container_watcher: 'unavailable', durable_audit: 'disabled' } })
    render(<HostReadiness />)
    await waitFor(() => expect(screen.getByTestId('readiness-badge')).toHaveTextContent('Ready'))
    // Optional dependency unavailable does not make the host "not ready".
    expect(screen.getByTestId('readiness-badge')).not.toHaveTextContent('Not ready')
    expect(screen.getByRole('list', { name: 'Optional dependencies' })).toBeInTheDocument()
    expect(screen.getByRole('list', { name: 'Required checks' })).toBeInTheDocument()
    expect(screen.getByText(/does not prove the Docker daemon is reachable/)).toBeInTheDocument()
  })

  it('recheck button re-queries both endpoints and is keyboard operable', async () => {
    live.mockResolvedValue(true)
    ready.mockResolvedValue(okReady)
    render(<HostReadiness />)
    await waitFor(() => expect(screen.getByTestId('readiness-badge')).toBeInTheDocument())
    const btn = screen.getByRole('button', { name: 'Recheck host status' })
    btn.focus()
    await userEvent.keyboard('{Enter}')
    await waitFor(() => expect(live).toHaveBeenCalledTimes(2))
    expect(ready).toHaveBeenCalledTimes(2)
  })

  it('announces status changes through a polite live region', async () => {
    live.mockResolvedValue(true)
    ready.mockResolvedValue(okReady)
    render(<HostReadiness />)
    const region = await screen.findByRole('status')
    expect(region).toHaveAttribute('aria-live', 'polite')
  })
})

describe('HostReadiness contrast regression', () => {
  it('heading does not use an opacity-reduced muted colour (measured 4.22:1 < 4.5:1 in a real browser)', async () => {
    live.mockResolvedValue(true)
    ready.mockResolvedValue(okReady)
    render(<HostReadiness />)
    const h = await screen.findByRole('heading', { name: 'Host status' })
    expect(h.className).not.toMatch(/text-muted-foreground\/\d+/)
  })
})
