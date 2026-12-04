import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'

const replaceMock = vi.fn()
let pathname = '/dashboard'

// Stable identity, like Next's real router: `router` is an effect dependency
// of AuthGuard, so a fresh object per render would re-run the session check.
const router = { replace: replaceMock }
vi.mock('next/navigation', () => ({
  useRouter: () => router,
  usePathname: () => pathname,
}))

const checkSessionMock = vi.fn()
vi.mock('@/lib/api/auth', () => ({
  checkSession: () => checkSessionMock(),
  login: vi.fn(),
  logout: vi.fn(),
}))

import { AuthGuard } from '@/components/auth-guard'

describe('AuthGuard', () => {
  beforeEach(() => {
    replaceMock.mockReset()
    checkSessionMock.mockReset()
    pathname = '/dashboard'
  })

  it('redirects unauthenticated users to /login', async () => {
    checkSessionMock.mockResolvedValue(false)
    render(
      <AuthGuard>
        <div>protected content</div>
      </AuthGuard>
    )
    await waitFor(() => expect(replaceMock).toHaveBeenCalledWith('/login'))
  })

  it('renders protected content for authenticated users', async () => {
    checkSessionMock.mockResolvedValue(true)
    render(
      <AuthGuard>
        <div>protected content</div>
      </AuthGuard>
    )
    expect(await screen.findByText('protected content')).toBeInTheDocument()
    expect(replaceMock).not.toHaveBeenCalled()
  })

  // UI-02: a failed session check is not a logged-out session.
  it('shows a retryable error and does NOT redirect when the session check fails', async () => {
    checkSessionMock.mockRejectedValueOnce(new Error('Network Error')).mockResolvedValue(true)
    const user = userEvent.setup()
    render(
      <AuthGuard>
        <div>protected content</div>
      </AuthGuard>
    )
    const alert = await screen.findByTestId('session-check-error')
    expect(alert).toHaveTextContent('You have not been logged out')
    expect(replaceMock).not.toHaveBeenCalled()
    expect(screen.queryByText('protected content')).not.toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: 'Retry' }))
    expect(await screen.findByText('protected content')).toBeInTheDocument()
    expect(checkSessionMock).toHaveBeenCalledTimes(3) // guard x2, AuthProvider x1
    expect(replaceMock).not.toHaveBeenCalled()
  })

  it('does not redirect away from /login when the session check fails there', async () => {
    pathname = '/login'
    checkSessionMock.mockRejectedValue(new Error('timeout'))
    render(
      <AuthGuard>
        <div>login form</div>
      </AuthGuard>
    )
    expect(await screen.findByTestId('session-check-error')).toBeInTheDocument()
    expect(replaceMock).not.toHaveBeenCalled()
  })

  it('redirects authenticated users away from /login to /dashboard', async () => {
    pathname = '/login'
    checkSessionMock.mockResolvedValue(true)
    render(
      <AuthGuard>
        <div>login form</div>
      </AuthGuard>
    )
    await waitFor(() => expect(replaceMock).toHaveBeenCalledWith('/dashboard'))
  })
})
