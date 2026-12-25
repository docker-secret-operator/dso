import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, waitFor, act } from '@testing-library/react'
import userEvent from '@testing-library/user-event'

const { redirectMock, apiFetchMock, fetchLogsMock, fetchSecretsMock } = vi.hoisted(() => ({
  redirectMock: vi.fn(),
  apiFetchMock: vi.fn(),
  fetchLogsMock: vi.fn(),
  fetchSecretsMock: vi.fn(),
}))
vi.mock('next/navigation', () => ({ useRouter: () => ({ replace: vi.fn(), push: vi.fn() }) }))
vi.mock('@/lib/handle-api-error', () => ({ redirectToLogin: redirectMock }))
vi.mock('@/lib/api-fetch', () => ({ apiFetch: apiFetchMock }))
vi.mock('@/lib/api/logs', () => ({ fetchLogs: fetchLogsMock }))
vi.mock('@/lib/api/dashboard', () => ({ fetchSecrets: fetchSecretsMock, rotateSecret: vi.fn() }))
vi.mock('@/components/toast-provider', () => ({ useToast: () => ({ success: vi.fn(), error: vi.fn() }) }))

import LoginPage from '@/app/login/page'
import { NotificationBell } from '@/components/notification-bell'
import { SecretsContent } from '@/components/secrets-content'
import { useWebSocket, type Event } from '@/hooks/useWebSocket'
import { fetchAuthActivity } from '@/lib/api/auth-activity'

class FakeWebSocket {
  static instances: FakeWebSocket[] = []
  onopen: (() => void) | null = null
  onclose: ((e?: { code: number }) => void) | null = null
  onmessage: ((e: { data: string }) => void) | null = null
  onerror: (() => void) | null = null
  constructor() { FakeWebSocket.instances.push(this) }
  close() {}
  send() {}
}

let hook: { events: Event[]; connectionState: string }
function Probe() {
  hook = useWebSocket()
  return null
}

beforeEach(() => {
  FakeWebSocket.instances = []
  redirectMock.mockReset()
  vi.stubGlobal('WebSocket', FakeWebSocket)
})
afterEach(() => {
  vi.useRealTimers()
  vi.unstubAllGlobals()
})

async function submitLogin(res: object) {
  vi.stubGlobal('fetch', vi.fn().mockResolvedValue(res))
  render(<LoginPage />)
  const user = userEvent.setup()
  await user.type(screen.getByLabelText(/username/i), 'admin')
  await user.type(screen.getByLabelText('Password'), 'supersecret1')
  await user.click(screen.getByRole('button', { name: /sign in/i }))
}

describe('login errors', () => {
  it('reports rate limiting on a plain-text 429', async () => {
    await submitLogin({ ok: false, status: 429, json: async () => { throw new SyntaxError('text') } })
    expect(await screen.findByText(/too many sign-in attempts/i)).toBeInTheDocument()
    expect(screen.queryByText(/invalid credentials/i)).toBeNull()
  })

  it('does not show the raw unavailable code on 503', async () => {
    await submitLogin({ ok: false, status: 503, json: async () => ({ error: 'authentication_unavailable' }) })
    expect(await screen.findByText(/temporarily unavailable/i)).toBeInTheDocument()
    expect(screen.queryByText(/authentication_unavailable/)).toBeNull()
  })
})

describe('auth activity', () => {
  it('keeps emergency_access_removal records', async () => {
    apiFetchMock.mockResolvedValue({
      ok: true,
      status: 200,
      json: async () => ({ events: [{ seq: 1, time: 't', event: 'emergency_access_removal', actor: 'a', status: 'success' }] }),
    })
    expect((await fetchAuthActivity()).events.map((e) => e.event)).toEqual(['emergency_access_removal'])
  })
})

describe('notification bell', () => {
  it('lists the newest failures, newest first', async () => {
    fetchLogsMock.mockResolvedValue(
      Array.from({ length: 25 }, (_, i) => ({ timestamp: `2026-01-01T00:00:${String(i).padStart(2, '0')}Z`, event_type: `e${i}` }))
    )
    render(<NotificationBell />)
    await waitFor(() => expect(screen.getByRole('button', { name: /unread/i })).toBeInTheDocument())
    await userEvent.setup().click(screen.getByTestId('notification-bell'))
    const text = screen.getByTestId('notification-panel').textContent ?? ''
    expect(text).toContain('e24')
    expect(text).not.toMatch(/e4(?!\d)/)
    expect(text.indexOf('e24')).toBeLessThan(text.indexOf('e23'))
  })
})

describe('useWebSocket', () => {
  const frame = (n: number) => ({ data: JSON.stringify({ timestamp: `t${n}` }) })

  it('does not duplicate history replayed on reconnect', async () => {
    vi.useFakeTimers()
    render(<Probe />)
    const first = FakeWebSocket.instances[0]
    act(() => { first.onopen?.(); first.onmessage?.(frame(1)); first.onmessage?.(frame(2)) })
    act(() => { first.onclose?.({ code: 1006 }) })
    act(() => { vi.advanceTimersByTime(1000) })
    const second = FakeWebSocket.instances[1]
    act(() => { second.onopen?.(); [1, 2, 3].forEach((n) => second.onmessage?.(frame(n))) })
    expect(hook.events.map((e) => e.timestamp)).toEqual(['t3', 't2', 't1'])
    // a repeat that arrives live, after the replayed copy, is still a real event
    act(() => { second.onmessage?.(frame(3)) })
    expect(hook.events).toHaveLength(4)
  })

  it('redirects to login and stops retrying when the session ends', () => {
    vi.useFakeTimers()
    render(<Probe />)
    act(() => { FakeWebSocket.instances[0].onclose?.({ code: 1008 }) })
    act(() => { vi.advanceTimersByTime(60000) })
    expect(redirectMock).toHaveBeenCalledTimes(1)
    expect(FakeWebSocket.instances).toHaveLength(1)
    expect(hook.connectionState).toBe('disconnected')
  })
})

describe('secrets summary', () => {
  it('claims no error count, since the backend reports no error source', async () => {
    fetchSecretsMock.mockResolvedValue({
      total_count: 1,
      active_secrets: [{ name: 'a', provider: 'vault', status: 'synced', injection_type: 'env', rotation_enabled: false }],
    })
    render(<SecretsContent />)
    expect(await screen.findByTestId('secrets-summary')).toBeInTheDocument()
    expect(screen.queryByText('In Error')).toBeNull()
  })
})
