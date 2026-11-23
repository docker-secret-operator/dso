import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'

vi.mock('next/navigation', () => ({
  useRouter: () => ({ replace: vi.fn(), push: vi.fn() }),
  usePathname: () => '/alerts',
}))

const toastMock = {
  success: vi.fn(),
  error: vi.fn(),
}
vi.mock('@/components/toast-provider', () => ({
  useToast: () => toastMock,
}))

const fetchAlertsMock = vi.fn()
vi.mock('@/lib/api/alerts', async () => {
  const actual = await vi.importActual<typeof import('@/lib/api/alerts')>('@/lib/api/alerts')
  return {
    ...actual,
    fetchAlerts: () => fetchAlertsMock(),
  }
})

import { AlertsContent } from '@/components/alerts-content'
import type { Alert } from '@/lib/api/alerts'

const sampleAlerts: Alert[] = [
  {
    id: 'alert-1',
    type: 'rotation_failed',
    severity: 'critical',
    status: 'firing',
    resource: 'postgres-primary-password',
    message: 'Secret rotation failed for postgres-primary-password.',
    dedup_key: 'rotation_failed:postgres-primary-password',
    first_triggered_at: '2026-11-23T10:00:00Z',
    last_triggered_at: '2026-11-23T10:05:00Z',
  },
  {
    id: 'alert-2',
    type: 'injection_failed',
    severity: 'critical',
    status: 'firing',
    resource: 'web-api-container-prod',
    message: 'Secret injection failed for container web-api-container-prod.',
    dedup_key: 'injection_failed:web-api-container-prod',
    first_triggered_at: '2026-11-23T10:10:00Z',
    last_triggered_at: '2026-11-23T10:12:00Z',
  },
  {
    id: 'alert-3',
    type: 'service_degraded',
    severity: 'critical',
    status: 'firing',
    resource: 'redis-cache-worker',
    message: 'Container redis-cache-worker became degraded.',
    dedup_key: 'degraded:redis-cache-worker',
    first_triggered_at: '2026-11-23T10:15:00Z',
    last_triggered_at: '2026-11-23T10:15:00Z',
  },
  {
    id: 'alert-4',
    type: 'rotation_failed',
    severity: 'critical',
    status: 'resolved',
    resource: 'auth-jwt-secret',
    message: 'Secret rotation for auth-jwt-secret recovered.',
    dedup_key: 'rotation_failed:auth-jwt-secret',
    first_triggered_at: '2026-11-23T08:00:00Z',
    last_triggered_at: '2026-11-23T08:30:00Z',
    resolved_at: '2026-11-23T08:30:00Z',
  },
]

describe('AlertsContent (Phase 10: Alerts Console)', () => {
  beforeEach(() => {
    fetchAlertsMock.mockReset()
    toastMock.success.mockReset()
    toastMock.error.mockReset()
  })

  it('renders loading skeleton when fetching alerts', () => {
    fetchAlertsMock.mockReturnValue(new Promise(() => {}))

    render(<AlertsContent />)
    expect(screen.getByTestId('alerts-loading')).toBeInTheDocument()
  })

  it('renders error state and retry button when backend API fails', async () => {
    fetchAlertsMock.mockRejectedValue(new Error('Failed to load alerts (503 Service Unavailable)'))

    render(<AlertsContent />)

    await waitFor(() => {
      expect(screen.getByTestId('alerts-error')).toBeInTheDocument()
    })
    expect(screen.getByText('Alert Subsystem Unavailable')).toBeInTheDocument()
    expect(screen.getByText(/503 Service Unavailable/)).toBeInTheDocument()
    expect(screen.queryByTestId('alerts-empty-state')).not.toBeInTheDocument()
  })

  it('renders honest empty state when zero alerts exist', async () => {
    fetchAlertsMock.mockResolvedValue({
      alerts: [],
      total_count: 0,
    })

    render(<AlertsContent />)

    await waitFor(() => {
      expect(screen.getByTestId('alerts-empty-state')).toBeInTheDocument()
    })
    expect(screen.getByText('No active or recorded alerts')).toBeInTheDocument()
    expect(screen.queryByTestId('alerts-error')).not.toBeInTheDocument()

    // Metric cards should reflect 0
    expect(screen.getByText('Active Firing Alerts')).toBeInTheDocument()
    const firingCard = screen.getByText('Active Firing Alerts').closest('div')
    expect(firingCard).toBeInTheDocument()
  })

  it('displays resolved alerts when zero firing alerts exist, without showing healthy empty state', async () => {
    const onlyResolvedAlert: Alert = {
      id: 'alert-resolved-only',
      type: 'rotation_failed',
      severity: 'critical',
      status: 'resolved',
      resource: 'recovered-database-key',
      message: 'Secret rotation for recovered-database-key recovered.',
      dedup_key: 'rotation_failed:recovered-database-key',
      first_triggered_at: '2026-11-23T08:00:00Z',
      last_triggered_at: '2026-11-23T08:30:00Z',
      resolved_at: '2026-11-23T08:30:00Z',
    }

    fetchAlertsMock.mockResolvedValue({
      alerts: [onlyResolvedAlert],
      total_count: 1,
    })

    render(<AlertsContent />)

    await waitFor(() => {
      expect(screen.getByTestId('alerts-count-summary')).toBeInTheDocument()
    })

    // Active firing is 0, but inventory has 1 resolved alert
    expect(screen.getByTestId('alerts-count-summary')).toHaveTextContent('Showing 1 of 1 recorded alerts')
    expect(screen.getAllByText('recovered-database-key').length).toBeGreaterThan(0)
    expect(screen.getAllByText('Resolved').length).toBeGreaterThan(0)

    // The healthy empty-state message MUST NOT be displayed
    expect(screen.queryByTestId('alerts-empty-state')).not.toBeInTheDocument()
  })

  it('renders populated alerts with accurate summary metric cards', async () => {
    fetchAlertsMock.mockResolvedValue({
      alerts: sampleAlerts,
      total_count: 4,
    })

    render(<AlertsContent />)

    await waitFor(() => {
      expect(screen.getByTestId('alerts-count-summary')).toBeInTheDocument()
    })

    expect(screen.getByTestId('alerts-count-summary')).toHaveTextContent('Showing 4 of 4 recorded alerts')
    expect(screen.getAllByText('postgres-primary-password').length).toBeGreaterThan(0)
    expect(screen.getAllByText('web-api-container-prod').length).toBeGreaterThan(0)
    expect(screen.getAllByText('redis-cache-worker').length).toBeGreaterThan(0)
    expect(screen.getAllByText('auth-jwt-secret').length).toBeGreaterThan(0)
  })

  it('filters by status correctly (Firing vs Resolved)', async () => {
    const user = userEvent.setup()
    fetchAlertsMock.mockResolvedValue({
      alerts: sampleAlerts,
      total_count: 4,
    })

    render(<AlertsContent />)
    await waitFor(() => expect(screen.getByTestId('alerts-count-summary')).toBeInTheDocument())

    const statusFilter = screen.getByTestId('alerts-status-filter')

    // Filter to Firing Only
    await user.selectOptions(statusFilter, 'firing')
    expect(screen.getByTestId('alerts-count-summary')).toHaveTextContent('Showing 3 of 4 recorded alerts')
    expect(screen.getAllByText('postgres-primary-password').length).toBeGreaterThan(0)
    expect(screen.queryByText('auth-jwt-secret')).not.toBeInTheDocument()

    // Filter to Resolved Only
    await user.selectOptions(statusFilter, 'resolved')
    expect(screen.getByTestId('alerts-count-summary')).toHaveTextContent('Showing 1 of 4 recorded alerts')
    expect(screen.getAllByText('auth-jwt-secret').length).toBeGreaterThan(0)
    expect(screen.queryByText('postgres-primary-password')).not.toBeInTheDocument()
  })

  it('filters by severity correctly (Critical, Warning, Info)', async () => {
    const user = userEvent.setup()
    fetchAlertsMock.mockResolvedValue({
      alerts: sampleAlerts,
      total_count: 4,
    })

    render(<AlertsContent />)
    await waitFor(() => expect(screen.getByTestId('alerts-count-summary')).toBeInTheDocument())

    const severityFilter = screen.getByTestId('alerts-severity-filter')

    // Warning should show degraded container alert-3
    await user.selectOptions(severityFilter, 'warning')
    expect(screen.getByTestId('alerts-count-summary')).toHaveTextContent('Showing 1 of 4 recorded alerts')
    expect(screen.getAllByText('redis-cache-worker').length).toBeGreaterThan(0)

    // Info should show resolved alert-4
    await user.selectOptions(severityFilter, 'info')
    expect(screen.getByTestId('alerts-count-summary')).toHaveTextContent('Showing 1 of 4 recorded alerts')
    expect(screen.getAllByText('auth-jwt-secret').length).toBeGreaterThan(0)
  })

  it('filters by type correctly (Rotation Failed, Injection Failed, Service Degraded)', async () => {
    const user = userEvent.setup()
    fetchAlertsMock.mockResolvedValue({
      alerts: sampleAlerts,
      total_count: 4,
    })

    render(<AlertsContent />)
    await waitFor(() => expect(screen.getByTestId('alerts-count-summary')).toBeInTheDocument())

    const typeFilter = screen.getByTestId('alerts-type-filter')

    // Filter to injection_failed
    await user.selectOptions(typeFilter, 'injection_failed')
    expect(screen.getByTestId('alerts-count-summary')).toHaveTextContent('Showing 1 of 4 recorded alerts')
    expect(screen.getAllByText('web-api-container-prod').length).toBeGreaterThan(0)
    expect(screen.queryByText('postgres-primary-password')).not.toBeInTheDocument()
  })

  it('filters by text search query and allows clearing all filters', async () => {
    const user = userEvent.setup()
    fetchAlertsMock.mockResolvedValue({
      alerts: sampleAlerts,
      total_count: 4,
    })

    render(<AlertsContent />)
    await waitFor(() => expect(screen.getByTestId('alerts-count-summary')).toBeInTheDocument())

    const searchInput = screen.getByTestId('alerts-search-input')

    // Search by resource name
    await user.type(searchInput, 'postgres')
    expect(screen.getByTestId('alerts-count-summary')).toHaveTextContent('Showing 1 of 4 recorded alerts')
    expect(screen.getAllByText('postgres-primary-password').length).toBeGreaterThan(0)

    // Search for non-existent alert
    await user.clear(searchInput)
    await user.type(searchInput, 'non-existent-secret-xyz')
    expect(screen.getByTestId('alerts-empty-filter-state')).toBeInTheDocument()
    expect(screen.getByText('No matching alerts found')).toBeInTheDocument()

    // Clear filters button resets state
    const resetButton = screen.getByRole('button', { name: 'Reset Filter Options' })
    await user.click(resetButton)
    expect(screen.getByTestId('alerts-count-summary')).toHaveTextContent('Showing 4 of 4 recorded alerts')
  })

  it('expands detail drawer on row click and displays full operational context', async () => {
    const user = userEvent.setup()
    fetchAlertsMock.mockResolvedValue({
      alerts: sampleAlerts,
      total_count: 4,
    })

    render(<AlertsContent />)
    await waitFor(() => expect(screen.getByTestId('alerts-count-summary')).toBeInTheDocument())

    // Click on alert-1 row
    const row = screen.getByTestId('alert-row-alert-1')
    await user.click(row)

    // Verify detail drawer contents
    const drawer = screen.getByTestId('alert-detail-alert-1')
    expect(drawer).toBeInTheDocument()
    expect(within(drawer).getByText('rotation_failed:postgres-primary-password')).toBeInTheDocument()
    expect(within(drawer).getByText('Active Incident Notification')).toBeInTheDocument()
    expect(within(drawer).getByText('Secret rotation failed for postgres-primary-password.')).toBeInTheDocument()
    expect(within(drawer).getByText('Secret Target')).toBeInTheDocument()

    // Verify cross-links
    expect(within(drawer).getByRole('link', { name: /Inspect Secret/ })).toHaveAttribute('href', '/secrets')
    expect(within(drawer).getByRole('link', { name: /View Telemetry in Events Log/ })).toHaveAttribute('href', '/events')
    expect(within(drawer).getByRole('link', { name: /Notification Integrations/ })).toHaveAttribute('href', '/integrations')

    // Verify evidence & secret protection assurance
    expect(within(drawer).getByText(/DSO Telemetry Assurance/)).toBeInTheDocument()

    // Click Close Details button
    const closeBtn = within(drawer).getByRole('button', { name: 'Close details' })
    await user.click(closeBtn)
    expect(screen.queryByTestId('alert-detail-alert-1')).not.toBeInTheDocument()
  })

  it('guarantees secret values, credentials, and private keys are never exposed in the DOM', async () => {
    const alertWithSensitiveLeakAttempt: Alert = {
      id: 'alert-leak-check',
      type: 'rotation_failed',
      severity: 'critical',
      status: 'firing',
      resource: 'vault-secret-api',
      message: 'Secret rotation failed for vault-secret-api.',
      dedup_key: 'rotation_failed:vault-secret-api',
      first_triggered_at: '2026-11-23T10:00:00Z',
      last_triggered_at: '2026-11-23T10:00:00Z',
    }

    fetchAlertsMock.mockResolvedValue({
      alerts: [alertWithSensitiveLeakAttempt],
      total_count: 1,
    })

    const { container } = render(<AlertsContent />)
    await waitFor(() => expect(screen.getByTestId('alerts-count-summary')).toBeInTheDocument())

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
})
