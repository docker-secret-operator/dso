import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'

const fetchSessionsMock = vi.fn()
const revokeSessionMock = vi.fn()
const revokeOthersMock = vi.fn()
const fetchPolicyMock = vi.fn()
const fetchActivityMock = vi.fn()
const logoutMock = vi.fn()
const identityMock = vi.fn()
const toastSuccess = vi.fn()
const toastError = vi.fn()

vi.mock('@/lib/api/sessions', () => ({
  fetchSessions: () => fetchSessionsMock(),
  revokeSession: (id: string) => revokeSessionMock(id),
  revokeOtherSessions: () => revokeOthersMock(),
}))
vi.mock('@/lib/api/auth', () => ({
  fetchOperatorIdentity: () => identityMock(),
  logout: () => logoutMock(),
}))
vi.mock('@/lib/api/auth-policy', () => ({ fetchAuthPolicy: () => fetchPolicyMock() }))
vi.mock('@/lib/api/auth-activity', () => ({ fetchAuthActivity: () => fetchActivityMock() }))
vi.mock('@/components/toast-provider', () => ({ useToast: () => ({ success: toastSuccess, error: toastError }) }))

import { UsersContent } from '@/components/users-content'

const NOW = new Date('2026-11-23T12:00:00Z')
const iso = (offsetMin: number) => new Date(NOW.getTime() + offsetMin * 60_000).toISOString()

const TOKEN = 'super-secret-bearer-token-value-9999'

const policy = {
  server_time: NOW.toISOString(),
  webui: {
    enabled: true,
    idle_timeout_seconds: 1800,
    max_lifetime_seconds: 86400,
    session_capacity: 10,
    active_sessions: 2,
    cookie_name: 'dso_webui_session',
    cookie_http_only: true,
    cookie_same_site: 'Strict',
    cookie_secure: false,
    login_max_failures: 5,
    login_window_seconds: 900,
  },
  api: { token_configured: true, token_fingerprint: 'a1b2c3d4e5f6' },
}

const sessions = [
  {
    id: 'sess-aaaaaaaaaaaaaaaa',
    username: 'operator',
    created_at: iso(-60),
    last_seen_at: iso(-1),
    current: true,
    idle_expires_at: iso(29),
    absolute_expires_at: iso(23 * 60),
    status: 'active',
    user_agent: 'Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/130.0.0.0 Safari/537.36',
    client_ip: '198.51.100.7',
  },
  {
    id: 'sess-bbbbbbbbbbbbbbbb',
    username: 'operator',
    created_at: iso(-120),
    last_seen_at: iso(-20),
    current: false,
    idle_expires_at: iso(10),
    absolute_expires_at: iso(22 * 60),
    status: 'active',
    user_agent: 'Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:130.0) Gecko/20100101 Firefox/130.0',
    client_ip: '203.0.113.9',
  },
]

const activity = {
  error: null,
  events: [
    { seq: 3, time: iso(-5), event: 'auth_login', actor: 'unauthenticated', status: 'failure' },
    { seq: 2, time: iso(-30), event: 'auth_login', actor: 'unauthenticated', status: 'rate_limited' },
    { seq: 1, time: iso(-90), event: 'auth_logout', actor: 'webui:user:operator', status: 'success' },
  ],
}

beforeEach(() => {
  vi.useFakeTimers({ toFake: ['Date'] })
  vi.setSystemTime(NOW)
  fetchSessionsMock.mockReset().mockResolvedValue(sessions)
  revokeSessionMock.mockReset().mockResolvedValue({ status: 'ok' })
  revokeOthersMock.mockReset().mockResolvedValue({ status: 'ok', revoked: 1 })
  fetchPolicyMock.mockReset().mockResolvedValue(policy)
  fetchActivityMock.mockReset().mockResolvedValue(activity)
  identityMock.mockReset().mockResolvedValue({ username: 'operator' })
  logoutMock.mockReset().mockResolvedValue({})
  toastSuccess.mockReset()
  toastError.mockReset()
})
afterEach(() => vi.useRealTimers())

const setup = () => ({ user: userEvent.setup({ advanceTimers: () => {} }) })

describe('Access console: overview and sessions', () => {
  it('lists sessions with shortened ids, reported browser/OS and address', async () => {
    render(<UsersContent />)
    const row = await screen.findByTestId('session-sess-bbbbbbbbbbbbbbbb')
    expect(within(row).getByText(/sess-bbbb….*bbbb/)).toBeInTheDocument()
    expect(within(row).getByText(/Firefox 130 on Windows 10\/11/)).toBeInTheDocument()
    expect(within(row).getByText(/203\.0\.113\.9/)).toBeInTheDocument()
  })

  it('marks only the current session and does not offer to sign it out individually', async () => {
    render(<UsersContent />)
    const cur = await screen.findByTestId('session-sess-aaaaaaaaaaaaaaaa')
    expect(within(cur).getByText('This session')).toBeInTheDocument()
    expect(screen.queryByTestId('revoke-button-sess-aaaaaaaaaaaaaaaa')).toBeNull()
    expect(screen.getByTestId('revoke-button-sess-bbbbbbbbbbbbbbbb')).toBeInTheDocument()
  })

  it('shows expiry countdowns measured against the SERVER clock, not the browser clock', async () => {
    // the browser clock is 10 minutes ahead of the server; the countdown must not drift with it
    fetchPolicyMock.mockResolvedValue({ ...policy, server_time: iso(-10) })
    render(<UsersContent />)
    const row = await screen.findByTestId('session-sess-bbbbbbbbbbbbbbbb')
    // idle expiry is 10 min after the NOW-based timestamp; server "now" is NOW-10 => 20 min left
    expect(within(row).getByText('20m 0s')).toBeInTheDocument()
  })

  it('shows policy-derived overview values', async () => {
    render(<UsersContent />)
    expect(await screen.findByText('2 / 10')).toBeInTheDocument()
    expect(screen.getAllByText('30 min').length).toBeGreaterThan(0)
    expect(screen.getAllByText('24 h').length).toBeGreaterThan(0)
  })

  it('expands a session to show full id, raw User-Agent and exact times, labelled as reported', async () => {
    const { user } = setup()
    render(<UsersContent />)
    await user.click(await screen.findByRole('button', { name: /show details for session sess-bbbb/i }))
    const d = screen.getByTestId('details-sess-bbbbbbbbbbbbbbbb')
    expect(within(d).getByText('sess-bbbbbbbbbbbbbbbb')).toBeInTheDocument()
    expect(within(d).getByText(/Firefox\/130\.0/)).toBeInTheDocument()
    expect(within(d).getByText(/not a verified device identity/i)).toBeInTheDocument()
  })

  it('degrades honestly when sessions lack client metadata and expiry (older server)', async () => {
    fetchSessionsMock.mockResolvedValue([{ id: 'sess-cccccccccccccccc', username: 'operator', created_at: iso(-5), last_seen_at: iso(-1), current: true }])
    fetchPolicyMock.mockResolvedValue(null)
    render(<UsersContent />)
    const row = await screen.findByTestId('session-sess-cccccccccccccccc')
    expect(within(row).getByText(/Browser not reported/)).toBeInTheDocument()
    expect(within(row).getByText(/address not recorded/)).toBeInTheDocument()
    expect(within(row).getAllByText('Unavailable').length).toBeGreaterThanOrEqual(2)
    expect(screen.getByRole('status')).toHaveTextContent(/did not report its authentication policy/i)
  })

  it('renders an empty state when there are no sessions', async () => {
    fetchSessionsMock.mockResolvedValue([])
    render(<UsersContent />)
    expect(await screen.findByText('No active sessions.')).toBeInTheDocument()
  })

  it('shows a loading state, then an error banner when sessions cannot be loaded', async () => {
    fetchSessionsMock.mockRejectedValue(new Error('Failed to load sessions (500)'))
    render(<UsersContent />)
    expect(screen.getByTestId('users-loading')).toBeInTheDocument()
    expect(await screen.findByRole('alert')).toHaveTextContent('Failed to load sessions (500)')
  })
})

describe('Access console: revocation', () => {
  it('opens a confirmation dialog and revokes nothing until confirmed', async () => {
    const { user } = setup()
    render(<UsersContent />)
    await user.click(await screen.findByTestId('revoke-button-sess-bbbbbbbbbbbbbbbb'))
    expect(screen.getByRole('alertdialog')).toBeInTheDocument()
    expect(revokeSessionMock).not.toHaveBeenCalled()
    await user.click(screen.getByTestId('revoke-cancel'))
    expect(screen.queryByRole('alertdialog')).toBeNull()
    expect(revokeSessionMock).not.toHaveBeenCalled()
  })

  it('Escape dismisses the dialog without revoking', async () => {
    const { user } = setup()
    render(<UsersContent />)
    await user.click(await screen.findByTestId('revoke-button-sess-bbbbbbbbbbbbbbbb'))
    await user.keyboard('{Escape}')
    expect(screen.queryByRole('alertdialog')).toBeNull()
    expect(revokeSessionMock).not.toHaveBeenCalled()
  })

  it('revokes the chosen session after confirmation and reloads', async () => {
    const { user } = setup()
    render(<UsersContent />)
    await user.click(await screen.findByTestId('revoke-button-sess-bbbbbbbbbbbbbbbb'))
    await user.click(screen.getByTestId('revoke-confirm-sess-bbbbbbbbbbbbbbbb'))
    await waitFor(() => expect(revokeSessionMock).toHaveBeenCalledWith('sess-bbbbbbbbbbbbbbbb'))
    await waitFor(() => expect(toastSuccess).toHaveBeenCalledWith('Session signed out'))
    expect(fetchSessionsMock.mock.calls.length).toBeGreaterThan(1)
  })

  it('reports a revocation failure and keeps the list', async () => {
    revokeSessionMock.mockRejectedValue(new Error('That session no longer exists'))
    const { user } = setup()
    render(<UsersContent />)
    await user.click(await screen.findByTestId('revoke-button-sess-bbbbbbbbbbbbbbbb'))
    await user.click(screen.getByTestId('revoke-confirm-sess-bbbbbbbbbbbbbbbb'))
    await waitFor(() => expect(toastError).toHaveBeenCalledWith('Failed to sign out session', 'That session no longer exists'))
    expect(await screen.findByTestId('session-sess-bbbbbbbbbbbbbbbb')).toBeInTheDocument()
  })

  it('"sign out other sessions" states how many sessions it affects and needs confirmation', async () => {
    const { user } = setup()
    render(<UsersContent />)
    await user.click(await screen.findByTestId('revoke-others-button'))
    expect(screen.getByRole('alertdialog')).toHaveTextContent('1 other session will be signed out')
    expect(revokeOthersMock).not.toHaveBeenCalled()
    await user.click(screen.getByTestId('revoke-others-confirm'))
    await waitFor(() => expect(revokeOthersMock).toHaveBeenCalledTimes(1))
  })

  it('disables "sign out other sessions" when there are none', async () => {
    fetchSessionsMock.mockResolvedValue([sessions[0]])
    render(<UsersContent />)
    expect(await screen.findByTestId('revoke-others-button')).toBeDisabled()
  })

  it('signs out the current session through the logout API after confirmation', async () => {
    const { user } = setup()
    const loc = { href: '' }
    const orig = window.location
    Object.defineProperty(window, 'location', { value: loc, writable: true, configurable: true })
    render(<UsersContent />)
    await user.click(await screen.findByTestId('signout-current-button'))
    expect(logoutMock).not.toHaveBeenCalled()
    await user.click(screen.getByTestId('signout-current-confirm'))
    await waitFor(() => expect(logoutMock).toHaveBeenCalledTimes(1))
    await waitFor(() => expect(loc.href).toBe('/login'))
    Object.defineProperty(window, 'location', { value: orig, writable: true, configurable: true })
  })
})

describe('Access console: authentication architecture and activity', () => {
  it('shows WebUI cookie settings from the server and flags a non-Secure cookie', async () => {
    render(<UsersContent />)
    expect(await screen.findByText('dso_webui_session')).toBeInTheDocument()
    expect(screen.getByText('Strict')).toBeInTheDocument()
    expect(screen.getByText(/not marked Secure/i)).toBeInTheDocument()
  })

  it('shows API token status and fingerprint, and never any token value', async () => {
    const { container } = render(<UsersContent />)
    expect(await screen.findByTestId('token-fingerprint')).toHaveTextContent('a1b2c3d4e5f6')
    expect(screen.getByText('Configured')).toBeInTheDocument()
    expect(container.textContent).not.toContain(TOKEN)
    expect(container.textContent).not.toMatch(/dso_webui_session=/)
  })

  it('shows "Not configured" and no fingerprint when no API token is set', async () => {
    fetchPolicyMock.mockResolvedValue({ ...policy, api: { token_configured: false } })
    render(<UsersContent />)
    expect(await screen.findByText('Not configured')).toBeInTheDocument()
    expect(screen.queryByTestId('token-fingerprint')).toBeNull()
  })

  it('lists authentication events with result badges and explains what the trail does not record', async () => {
    render(<UsersContent />)
    const list = await screen.findByTestId('auth-activity')
    expect(within(list).getAllByText('Sign-in').length).toBe(2)
    expect(within(list).getByText('failure')).toBeInTheDocument()
    expect(within(list).getByText('rate limited')).toBeInTheDocument()
    expect(within(list).getByText('Sign-out')).toBeInTheDocument()
    expect(screen.getByText(/do not record which session they concern/i)).toBeInTheDocument()
  })

  it('shows an empty state when no events exist', async () => {
    fetchActivityMock.mockResolvedValue({ events: [], error: null })
    render(<UsersContent />)
    expect(await screen.findByText(/No authentication events have been recorded yet/i)).toBeInTheDocument()
  })

  it('shows why activity is missing when the audit trail cannot be read', async () => {
    fetchActivityMock.mockResolvedValue({ events: [], error: 'The durable audit trail is not enabled on this agent.' })
    render(<UsersContent />)
    expect(await screen.findByText(/durable audit trail is not enabled/i)).toBeInTheDocument()
  })
})
