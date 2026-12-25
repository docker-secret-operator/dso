import { beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'

const fetchAnalyticsMock = vi.fn()
const fetchSecretsMock = vi.fn()
const fetchContainersMock = vi.fn()

vi.mock('@/lib/api/analytics', () => ({ fetchAnalytics: () => fetchAnalyticsMock() }))
vi.mock('@/lib/api/dashboard', () => ({ fetchSecrets: () => fetchSecretsMock() }))
vi.mock('@/lib/api/containers', () => ({ fetchContainers: () => fetchContainersMock() }))
vi.mock('next/link', () => ({
  default: ({ href, children, ...props }: { href: string; children: React.ReactNode }) => <a href={href} {...props}>{children}</a>,
}))

import { AnalyticsContent } from '@/components/analytics-content'

const analytics = {
  current: { managed_secrets: 3, containers_targeted: 2, drifted: 0, degraded: 1 },
  since_restart: {
    rotation_success_total: 8,
    rotation_failure_total: 2,
    injection_success_total: 18,
    injection_failure_total: 1,
    note: 'Since last agent restart -- not an all-time total.',
  },
  recent_activity: {
    successful_rotations: [
      { timestamp: '2026-11-22T10:00:00Z', secret: 'db-password', provider: 'vault', event_type: 'rotation_succeeded', status: 'success' },
    ],
    failed_rotations: [
      { timestamp: '2026-11-22T09:00:00Z', secret: 'api-key', container: '0123456789abcdef', event_type: 'rotation_failed', status: 'failure', error: 'sensitive provider detail' },
    ],
    injection_failures: [],
    recent_failures: [],
  },
  degraded_services: [],
}

const secrets = {
  total_count: 3,
  active_secrets: [
    { name: 'db-password', provider: 'vault', status: 'synced', injection_type: 'env', rotation_enabled: true, auto_sync_enabled: false },
    { name: 'api-key', provider: 'aws', status: 'synced', injection_type: 'file', rotation_enabled: true, auto_sync_enabled: false },
    { name: 'smtp-password', provider: 'vault', status: 'synced', injection_type: 'env', rotation_enabled: false, auto_sync_enabled: false },
  ],
}

const containers = {
  total_count: 2,
  containers: [
    { id: '0123456789abcdef', name: '/payments-api', image: 'payments:1.2', strategy: 'rolling', secrets: ['db-password'], degraded: false, status: 'running' },
    { id: 'fedcba9876543210', name: '/billing-worker', image: 'billing:4.0', strategy: 'recreate', secrets: ['api-key'], degraded: true, status: 'exited' },
  ],
}

describe('AnalyticsContent', () => {
  beforeEach(() => {
    fetchAnalyticsMock.mockReset().mockResolvedValue(analytics)
    fetchSecretsMock.mockReset().mockResolvedValue(secrets)
    fetchContainersMock.mockReset().mockResolvedValue(containers)
  })

  it('renders live inventory, process-lifetime counters, distributions, and workload state', async () => {
    render(<AnalyticsContent />)

    expect(await screen.findByText('Operational Analytics')).toBeInTheDocument()
    expect(screen.getByText('8')).toBeInTheDocument()
    expect(screen.getByText('18')).toBeInTheDocument()
    expect(screen.getByText('Provider distribution')).toBeInTheDocument()
    expect(screen.getByText('vault')).toBeInTheDocument()
    expect(screen.getByText('aws')).toBeInTheDocument()
    expect(screen.getByText('2 targeted')).toBeInTheDocument()
    expect(screen.getByText('payments-api')).toBeInTheDocument()
    expect(screen.getByText('billing-worker')).toBeInTheDocument()
    expect(screen.getByText(/since last agent restart/i)).toBeInTheDocument()
    expect(screen.getByText(/historical trends are unavailable/i)).toBeInTheDocument()
  })

  it('searches only the actual recent runtime rotation outcomes', async () => {
    const user = userEvent.setup()
    render(<AnalyticsContent />)

    const rows = await screen.findByTestId('analytics-recent-outcomes')
    expect(within(rows).getByText('Rotation succeeded')).toBeInTheDocument()
    expect(within(rows).getByText('Rotation failed')).toBeInTheDocument()
    await user.type(screen.getByTestId('analytics-activity-search'), 'db-password')
    expect(within(rows).getByText('Rotation succeeded')).toBeInTheDocument()
    expect(within(rows).queryByText('Rotation failed')).not.toBeInTheDocument()
    expect(document.body.textContent).not.toContain('sensitive provider detail')
  })

  it('distinguishes genuine zero inventory from unavailable sources', async () => {
    fetchAnalyticsMock.mockResolvedValue({
      ...analytics,
      current: { managed_secrets: 0, containers_targeted: 0, drifted: null, degraded: null },
      recent_activity: { successful_rotations: [], failed_rotations: [], injection_failures: [], recent_failures: [] },
    })
    fetchSecretsMock.mockResolvedValue({ total_count: 0, active_secrets: [] })
    fetchContainersMock.mockResolvedValue({ total_count: 0, containers: [] })

    render(<AnalyticsContent />)

    await screen.findByText('No provider data')
    expect(screen.getByText('No tracked workloads')).toBeInTheDocument()
    expect(screen.getAllByText('0').length).toBeGreaterThan(0)
    expect(screen.getAllByText('Unavailable').length).toBeGreaterThan(0)
  })

  it('keeps available analytics visible and marks a failed source unavailable', async () => {
    fetchSecretsMock.mockRejectedValue(new Error('sensitive endpoint detail'))

    render(<AnalyticsContent />)

    expect(await screen.findByTestId('analytics-source-notice')).toBeInTheDocument()
    expect(screen.getAllByText(/breakdown is unavailable/i)).toHaveLength(2)
    expect(screen.getByText('Rotations succeeded')).toBeInTheDocument()
    expect(document.body.textContent).not.toContain('sensitive endpoint detail')
  })

  it('renders honest empty and unavailable states when event sources are missing', async () => {
    fetchAnalyticsMock.mockRejectedValue(new Error('offline'))
    fetchSecretsMock.mockResolvedValue({ total_count: 0, active_secrets: [] })
    fetchContainersMock.mockResolvedValue({ total_count: 0, containers: [] })

    render(<AnalyticsContent />)

    await waitFor(() => expect(screen.getByText(/could not be loaded/i)).toBeInTheDocument())
    expect(screen.getByText(/outcomes are unavailable/i)).toBeInTheDocument()
    expect(screen.getByText('No tracked workloads')).toBeInTheDocument()
  })
})
