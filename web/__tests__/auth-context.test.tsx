import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, waitFor, act } from '@testing-library/react'

const checkSessionMock = vi.fn()
vi.mock('@/lib/api/auth', () => ({
  checkSession: () => checkSessionMock(),
  login: vi.fn(),
  logout: vi.fn(),
}))

import { AuthProvider, useAuth, type AuthContextValue } from '@/contexts/AuthContext'

let ctx: AuthContextValue | null = null
function Probe() {
  ctx = useAuth()
  return (
    <div data-testid="probe">
      {ctx.isLoading ? 'loading' : 'idle'}|{String(ctx.isAuthenticated)}|{ctx.sessionError?.message ?? 'no-error'}
    </div>
  )
}

// jsdom does not implement navigation, so a stub location lets the tests see
// whether AuthProvider tried to send the operator to /login.
const realLocation = window.location
function stubLocation(pathname: string) {
  Object.defineProperty(window, 'location', {
    configurable: true,
    writable: true,
    value: { pathname, href: `http://localhost${pathname}` },
  })
}

describe('AuthProvider session check (UI-02)', () => {
  beforeEach(() => {
    checkSessionMock.mockReset()
    ctx = null
    stubLocation('/dashboard')
  })
  afterEach(() => {
    Object.defineProperty(window, 'location', { configurable: true, writable: true, value: realLocation })
  })

  it('redirects to /login on an explicit logged-out answer', async () => {
    checkSessionMock.mockResolvedValue(false)
    render(<AuthProvider><Probe /></AuthProvider>)
    await waitFor(() => expect(window.location.href).toBe('/login'))
    expect(screen.getByTestId('probe')).toHaveTextContent('idle|false|no-error')
  })

  it('does NOT redirect or mark logged out when the check fails (network/5xx)', async () => {
    checkSessionMock.mockRejectedValue(new Error('Network Error'))
    render(<AuthProvider><Probe /></AuthProvider>)
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('idle|false|Network Error'))
    expect(window.location.href).toBe('http://localhost/dashboard')
  })

  it('refreshSession keeps an authenticated session when the re-check fails', async () => {
    checkSessionMock.mockResolvedValueOnce(true)
    render(<AuthProvider><Probe /></AuthProvider>)
    await waitFor(() => expect(screen.getByTestId('probe')).toHaveTextContent('idle|true|no-error'))

    checkSessionMock.mockRejectedValueOnce(new Error('timeout'))
    await act(async () => {
      await expect(ctx!.refreshSession()).rejects.toThrow('timeout')
    })
    expect(screen.getByTestId('probe')).toHaveTextContent('idle|true|timeout')
    expect(window.location.href).toBe('http://localhost/dashboard')

    checkSessionMock.mockResolvedValueOnce(false)
    await act(async () => {
      await expect(ctx!.refreshSession()).resolves.toBe(false)
    })
    expect(screen.getByTestId('probe')).toHaveTextContent('idle|false|no-error')
  })
})
