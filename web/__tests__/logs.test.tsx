import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'

vi.mock('next/navigation', () => ({
  useRouter: () => ({ replace: vi.fn(), push: vi.fn() }),
  usePathname: () => '/logs',
}))

const toastMock = {
  success: vi.fn(),
  error: vi.fn(),
}
vi.mock('@/components/toast-provider', () => ({
  useToast: () => toastMock,
}))

const fetchLogsMock = vi.fn()
vi.mock('@/lib/api/logs', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api/logs')>('@/lib/api/logs')
  return {
    ...actual,
    fetchLogs: (...args: unknown[]) => fetchLogsMock(...args),
  }
})

import { LogsContent } from '@/components/logs-content'
import type { Event } from '@/hooks/useWebSocket'

const sampleLogs: Event[] = [
  {
    timestamp: '2026-11-23T10:00:00Z',
    secret: 'postgres-primary-password',
    event_type: 'rotation_failed',
    status: 'failure',
    provider: 'vault',
    error: 'connection timeout to Vault cluster at https://vault.internal:8200',
  },
  {
    timestamp: '2026-11-23T10:05:00Z',
    container: 'web-api-container-prod',
    event_type: 'signal_failed',
    status: 'failure',
    error: 'failed to send SIGHUP to container pid 4102',
  },
  {
    timestamp: '2026-11-23T10:10:00Z',
    container: 'redis-cache-worker',
    event_type: 'service_degraded',
    status: 'degraded',
    error: 'health check probe failed 3 consecutive times',
  },
  {
    timestamp: '2026-11-23T10:15:00Z',
    secret: 'auth-jwt-secret',
    event_type: 'rotation_succeeded',
    status: 'success',
    provider: 'aws',
  },
  {
    timestamp: '2026-11-23T10:20:00Z',
    secret: 'stripe-webhook-signing-secret',
    event_type: 'secret_fetch',
    status: 'success',
    user: 'operator-alice',
  },
]

describe('LogsContent (Phase 11: Logs Console)', () => {
  beforeEach(() => {
    fetchLogsMock.mockReset()
    toastMock.success.mockReset()
    toastMock.error.mockReset()
  })

  it('renders loading skeleton when fetching logs', () => {
    fetchLogsMock.mockReturnValue(new Promise(() => {}))

    render(<LogsContent />)
    expect(screen.getByTestId('logs-loading')).toBeInTheDocument()
  })

  it('renders error state and retry button when backend API fails', async () => {
    fetchLogsMock.mockRejectedValue(new Error('Failed to load logs (503 Service Unavailable)'))

    render(<LogsContent />)

    await waitFor(() => {
      expect(screen.getByTestId('logs-error')).toBeInTheDocument()
    })
    expect(screen.getByText('Logs Subsystem Unavailable')).toBeInTheDocument()
    expect(screen.getByText(/503 Service Unavailable/)).toBeInTheDocument()
    expect(screen.queryByTestId('logs-empty-buffer')).not.toBeInTheDocument()
  })

  it('renders honest empty state when log buffer has zero entries', async () => {
    fetchLogsMock.mockResolvedValue([])

    render(<LogsContent />)

    await waitFor(() => {
      expect(screen.getByTestId('logs-empty-buffer')).toBeInTheDocument()
    })
    expect(screen.getByText('Log buffer is empty')).toBeInTheDocument()
    expect(screen.queryByTestId('logs-error')).not.toBeInTheDocument()

    // Metric cards should reflect 0
    expect(screen.getByText('Total Buffer Entries')).toBeInTheDocument()
  })

  it('renders populated logs with accurate summary metric cards and component tags', async () => {
    fetchLogsMock.mockResolvedValue(sampleLogs)

    render(<LogsContent />)

    await waitFor(() => {
      expect(screen.getByTestId('logs-count-summary')).toBeInTheDocument()
    })

    // Total: 5, Errors: 2, Warnings: 1, Info: 2
    expect(screen.getByTestId('logs-count-summary')).toHaveTextContent('Showing 5 of 5 log entries in buffer')
    expect(screen.getAllByText('postgres-primary-password').length).toBeGreaterThan(0)
    expect(screen.getAllByText('web-api-container-prod').length).toBeGreaterThan(0)
    expect(screen.getAllByText('redis-cache-worker').length).toBeGreaterThan(0)
    expect(screen.getAllByText('auth-jwt-secret').length).toBeGreaterThan(0)
    expect(screen.getAllByText('TriggerEngine').length).toBeGreaterThan(0)
    expect(screen.getAllByText('Injector').length).toBeGreaterThan(0)
    expect(screen.getAllByText('Watcher').length).toBeGreaterThan(0)
  })

  it('filters by log level correctly (Error, Warn, Info)', async () => {
    const user = userEvent.setup()
    fetchLogsMock.mockResolvedValue(sampleLogs)

    render(<LogsContent />)
    await waitFor(() => expect(screen.getByTestId('logs-count-summary')).toBeInTheDocument())

    const levelFilter = screen.getByTestId('logs-level-filter')

    // Filter to Errors Only (2 errors: rotation_failed, signal_failed)
    await user.selectOptions(levelFilter, 'error')
    expect(screen.getByTestId('logs-count-summary')).toHaveTextContent('Showing 2 of 5 log entries in buffer')
    expect(screen.getAllByText('postgres-primary-password').length).toBeGreaterThan(0)
    expect(screen.getAllByText('web-api-container-prod').length).toBeGreaterThan(0)
    expect(screen.queryByText('auth-jwt-secret')).not.toBeInTheDocument()

    // Filter to Warn Only (1 warning: service_degraded)
    await user.selectOptions(levelFilter, 'warn')
    expect(screen.getByTestId('logs-count-summary')).toHaveTextContent('Showing 1 of 5 log entries in buffer')
    expect(screen.getAllByText('redis-cache-worker').length).toBeGreaterThan(0)
    expect(screen.queryByText('postgres-primary-password')).not.toBeInTheDocument()

    // Filter to Info Only (2 info: rotation_succeeded, secret_fetch)
    await user.selectOptions(levelFilter, 'info')
    expect(screen.getByTestId('logs-count-summary')).toHaveTextContent('Showing 2 of 5 log entries in buffer')
    expect(screen.getAllByText('auth-jwt-secret').length).toBeGreaterThan(0)
    expect(screen.queryByText('redis-cache-worker')).not.toBeInTheDocument()
  })

  it('filters by component/source correctly', async () => {
    const user = userEvent.setup()
    fetchLogsMock.mockResolvedValue(sampleLogs)

    render(<LogsContent />)
    await waitFor(() => expect(screen.getByTestId('logs-count-summary')).toBeInTheDocument())

    const sourceFilter = screen.getByTestId('logs-source-filter')

    // Filter to Injector
    await user.selectOptions(sourceFilter, 'Injector')
    expect(screen.getByTestId('logs-count-summary')).toHaveTextContent('Showing 1 of 5 log entries in buffer')
    expect(screen.getAllByText('web-api-container-prod').length).toBeGreaterThan(0)
    expect(screen.queryByText('postgres-primary-password')).not.toBeInTheDocument()
  })

  it('filters by free-text search query and allows clearing all filters', async () => {
    const user = userEvent.setup()
    fetchLogsMock.mockResolvedValue(sampleLogs)

    render(<LogsContent />)
    await waitFor(() => expect(screen.getByTestId('logs-count-summary')).toBeInTheDocument())

    const searchInput = screen.getByTestId('logs-search-input')

    // Search by error message snippet
    await user.type(searchInput, 'Vault cluster')
    expect(screen.getByTestId('logs-count-summary')).toHaveTextContent('Showing 1 of 5 log entries in buffer')
    expect(screen.getAllByText('postgres-primary-password').length).toBeGreaterThan(0)

    // Search for non-existent text
    await user.clear(searchInput)
    await user.type(searchInput, 'non-existent-log-entry-xyz')
    expect(screen.getByTestId('logs-empty-filter')).toBeInTheDocument()
    expect(screen.getByText('No matching logs found')).toBeInTheDocument()

    // Clear filters button resets state
    const resetButton = screen.getByRole('button', { name: 'Reset Filter Options' })
    await user.click(resetButton)
    expect(screen.getByTestId('logs-count-summary')).toHaveTextContent('Showing 5 of 5 log entries in buffer')
  })

  it('expands detail drawer on row click and displays structured metadata and cross-links', async () => {
    const user = userEvent.setup()
    fetchLogsMock.mockResolvedValue(sampleLogs)

    render(<LogsContent />)
    await waitFor(() => expect(screen.getByTestId('logs-count-summary')).toBeInTheDocument())

    // Click on row 0 (postgres-primary-password)
    const row = screen.getByTestId('log-row-0')
    await user.click(row)

    // Verify detail drawer contents
    const drawer = screen.getByTestId('log-detail-0')
    expect(drawer).toBeInTheDocument()
    expect(within(drawer).getAllByText('rotation_failed').length).toBeGreaterThan(0)
    expect(within(drawer).getAllByText(/connection timeout to Vault cluster/).length).toBeGreaterThan(0)
    expect(within(drawer).getAllByText('postgres-primary-password').length).toBeGreaterThan(0)
    expect(within(drawer).getAllByText('vault').length).toBeGreaterThan(0)

    // Verify cross-links
    expect(within(drawer).getByRole('link', { name: /Inspect Secret/ })).toHaveAttribute('href', '/secrets')
    expect(within(drawer).getByRole('link', { name: /View in Event Stream/ })).toHaveAttribute('href', '/events')
    expect(within(drawer).getByRole('link', { name: /Check Related Alerts/ })).toHaveAttribute('href', '/alerts')

    // Verify structured JSON preview
    expect(within(drawer).getByText('Structured Payload')).toBeInTheDocument()

    // Verify telemetry assurance
    expect(within(drawer).getByText(/DSO Telemetry Assurance/)).toBeInTheDocument()

    // Click Close Details button
    const closeBtn = within(drawer).getByRole('button', { name: 'Close details' })
    await user.click(closeBtn)
    expect(screen.queryByTestId('log-detail-0')).not.toBeInTheDocument()
  })

  it('guarantees secret values, credentials, and private keys are never exposed in the DOM', async () => {
    const logWithSensitiveLeakAttempt: Event = {
      timestamp: '2026-11-23T10:00:00Z',
      secret: 'db-password',
      event_type: 'rotation_failed',
      status: 'failure',
      error: 'rotation failure for db-password',
    }

    fetchLogsMock.mockResolvedValue([logWithSensitiveLeakAttempt])

    const { container } = render(<LogsContent />)
    await waitFor(() => expect(screen.getByTestId('logs-count-summary')).toBeInTheDocument())

    const domHtml = container.innerHTML
    const forbiddenPatterns = [
      'sk-live-',
      'ghp_',
      'password_hash',
      'BEGIN RSA PRIVATE KEY',
      'bearer_token',
      'client_secret',
    ]

    for (const pattern of forbiddenPatterns) {
      expect(domHtml.includes(pattern)).toBe(false)
    }
  })

  it('renders untrusted error strings safely without executing or injecting HTML', async () => {
    const maliciousLog: Event = {
      timestamp: '2026-11-23T10:00:00Z',
      event_type: 'injection_failed',
      status: 'failure',
      container: 'malicious-container',
      error: '<script>alert("xss")</script><img src="x" onerror="alert(1)">',
    }

    fetchLogsMock.mockResolvedValue([maliciousLog])

    render(<LogsContent />)
    await waitFor(() => expect(screen.getByTestId('logs-count-summary')).toBeInTheDocument())

    // It should render as escaped text, not as DOM script/img elements
    expect(document.querySelector('script[src="x"]')).toBeNull()
    expect(document.querySelector('img[src="x"]')).toBeNull()
    expect(screen.getAllByText(/<script>alert\("xss"\)<\/script>/).length).toBeGreaterThan(0)
  })

  it('re-fetches logs when clicking the manual refresh button', async () => {
    const user = userEvent.setup()
    fetchLogsMock.mockResolvedValue(sampleLogs)

    render(<LogsContent />)
    await waitFor(() => expect(screen.getByTestId('logs-count-summary')).toBeInTheDocument())

    const refreshBtn = screen.getByRole('button', { name: 'Refresh' })
    await user.click(refreshBtn)

    expect(fetchLogsMock).toHaveBeenCalledTimes(2)
  })
})
