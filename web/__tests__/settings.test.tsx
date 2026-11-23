import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'

const fetchLivenessMock = vi.fn()
const fetchReadinessMock = vi.fn()
const fetchRecoveryMock = vi.fn()
const fetchAuthPolicyMock = vi.fn()
const fetchAuditStatusMock = vi.fn()

vi.mock('@/lib/api/settings', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/lib/api/settings')>()
  return {
    ...actual,
    fetchLiveness: () => fetchLivenessMock(),
    fetchReadiness: () => fetchReadinessMock(),
    fetchRecovery: () => fetchRecoveryMock(),
    fetchAuthPolicy: () => fetchAuthPolicyMock(),
    fetchAuditStatus: () => fetchAuditStatusMock(),
  }
})

import { SettingsContent } from '@/components/settings-content'

const sampleReadyzHealthy = {
  state: 'ready' as const,
  checks: {
    config: 'ok',
    secret_cache: 'ok',
    rotation_engine: 'ok',
    rotation_journal: 'ok',
  },
  optional: {
    container_watcher: 'ok',
    durable_audit: 'ok',
  },
}

const sampleReadyzDegraded = {
  state: 'not_ready' as const,
  checks: {
    config: 'ok',
    secret_cache: 'unavailable',
    rotation_engine: 'ok',
    rotation_journal: 'failed',
  },
  optional: {
    container_watcher: 'unavailable',
    durable_audit: 'disabled',
  },
}

const sampleAuthPolicy = {
  server_time: '2026-11-23T19:50:00Z',
  webui: {
    enabled: true,
    idle_timeout_seconds: 1800,
    max_lifetime_seconds: 86400,
    session_capacity: 10,
    active_sessions: 2,
    cookie_name: 'dso_webui_session',
    cookie_http_only: true,
    cookie_same_site: 'Strict',
    cookie_secure: true,
    login_max_failures: 5,
    login_window_seconds: 60,
  },
  api: {
    token_configured: true,
    token_fingerprint: 'a1b2c3d4e5f6',
  },
}

const sampleRecoveryHealthy = {
  schema_version: 1,
  journal_state: 'ok',
  all_rotations_blocked: false,
  records: [],
  resolved_records: 0,
  blocked: false,
}

const sampleAuditStatus = {
  durable_enabled: true,
  write_failures: 0,
}

describe('SettingsContent Operator & Daemon Control Center', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    fetchLivenessMock.mockResolvedValue(true)
    fetchReadinessMock.mockResolvedValue(sampleReadyzHealthy)
    fetchRecoveryMock.mockResolvedValue(sampleRecoveryHealthy)
    fetchAuthPolicyMock.mockResolvedValue(sampleAuthPolicy)
    fetchAuditStatusMock.mockResolvedValue(sampleAuditStatus)
  })

  it('renders loading skeleton while fetching settings data', () => {
    fetchLivenessMock.mockReturnValue(new Promise(() => {}))
    render(<SettingsContent />)
    expect(screen.getByTestId('settings-loading')).toBeInTheDocument()
  })

  it('renders error notice and allows retry on network failure', async () => {
    fetchLivenessMock.mockRejectedValue(new Error('Connection timeout to daemon socket'))
    render(<SettingsContent />)

    expect(await screen.findByTestId('settings-error')).toBeInTheDocument()
    expect(screen.getByText(/Connection timeout to daemon socket/)).toBeInTheDocument()

    // Retry recovery
    fetchLivenessMock.mockResolvedValue(true)
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: /retry/i }))
    expect(await screen.findByTestId('settings-container')).toBeInTheDocument()
  })

  it('handles HTTP 200 readyz state and renders all mandatory and optional subsystems as Healthy', async () => {
    render(<SettingsContent />)

    expect(await screen.findByTestId('settings-container')).toBeInTheDocument()
    expect(screen.getByTestId('settings-liveness-badge')).toHaveTextContent('Process: Alive (200)')
    expect(screen.getByTestId('settings-readiness-badge')).toHaveTextContent('Readiness: Ready')

    // Verify all 6 subsystem cards
    expect(within(screen.getByTestId('subsystem-check-config')).getByText('Healthy')).toBeInTheDocument()
    expect(within(screen.getByTestId('subsystem-check-secret_cache')).getByText('Healthy')).toBeInTheDocument()
    expect(within(screen.getByTestId('subsystem-check-rotation_engine')).getByText('Healthy')).toBeInTheDocument()
    expect(within(screen.getByTestId('subsystem-check-rotation_journal')).getByText('Healthy')).toBeInTheDocument()
    expect(within(screen.getByTestId('subsystem-check-container_watcher')).getByText('Healthy')).toBeInTheDocument()
    expect(within(screen.getByTestId('subsystem-check-durable_audit')).getByText('Healthy')).toBeInTheDocument()
  })

  it('handles HTTP 503 readyz state and accurately presents degraded subsystems without discarding JSON payload', async () => {
    fetchReadinessMock.mockResolvedValue(sampleReadyzDegraded)
    render(<SettingsContent />)

    expect(await screen.findByTestId('settings-container')).toBeInTheDocument()
    expect(screen.getByTestId('settings-readiness-badge')).toHaveTextContent('Readiness: Not Ready (503)')

    // secret_cache: unavailable
    expect(within(screen.getByTestId('subsystem-check-secret_cache')).getByText('Unavailable')).toBeInTheDocument()
    // rotation_journal: failed -> Degraded
    expect(within(screen.getByTestId('subsystem-check-rotation_journal')).getByText('Degraded')).toBeInTheDocument()
    // optional durable_audit: disabled -> Disabled
    expect(within(screen.getByTestId('subsystem-check-durable_audit')).getByText('Disabled')).toBeInTheDocument()
  })

  it('handles missing or malformed subsystem checks gracefully (Not Reported status)', async () => {
    fetchReadinessMock.mockResolvedValue({
      state: 'unknown',
      checks: {},
      optional: {},
    })
    render(<SettingsContent />)

    expect(await screen.findByTestId('settings-container')).toBeInTheDocument()
    expect(screen.getByTestId('settings-readiness-badge')).toHaveTextContent('Readiness: Unknown')
    expect(within(screen.getByTestId('subsystem-check-config')).getByText('Not Reported')).toBeInTheDocument()
    expect(within(screen.getByTestId('subsystem-check-secret_cache')).getByText('Not Reported')).toBeInTheDocument()
  })

  it('clearly distinguishes process liveness (/health) from operational readiness (/readyz)', async () => {
    fetchLivenessMock.mockResolvedValue(true)
    fetchReadinessMock.mockResolvedValue(sampleReadyzDegraded)
    render(<SettingsContent />)

    expect(await screen.findByTestId('settings-container')).toBeInTheDocument()
    // Liveness is Alive (200)
    expect(screen.getByTestId('settings-liveness-badge')).toHaveTextContent('Process: Alive (200)')
    // But readiness is Not Ready (503)
    expect(screen.getByTestId('settings-readiness-badge')).toHaveTextContent('Readiness: Not Ready (503)')
  })

  it('renders enforced authentication policies from /api/auth/policy accurately', async () => {
    render(<SettingsContent />)

    expect(await screen.findByTestId('settings-security-section')).toBeInTheDocument()
    expect(within(screen.getByTestId('auth-policy-idle-timeout')).getByText('30m')).toBeInTheDocument()
    expect(within(screen.getByTestId('auth-policy-max-lifetime')).getByText('24h')).toBeInTheDocument()
    expect(within(screen.getByTestId('auth-policy-capacity')).getByText('10 max')).toBeInTheDocument()
    expect(within(screen.getByTestId('auth-policy-rate-limit')).getByText('5 attempts')).toBeInTheDocument()
    expect(within(screen.getByTestId('auth-policy-cookie-flags')).getByText(/Strict/)).toBeInTheDocument()
    expect(within(screen.getByTestId('auth-policy-cookie-flags')).getByText(/Enforced/)).toBeInTheDocument()
    expect(within(screen.getByTestId('auth-policy-api-token')).getByText('Configured')).toBeInTheDocument()
    expect(within(screen.getByTestId('auth-policy-api-token')).getByText(/a1b2c3d4e5f6/)).toBeInTheDocument()
  })

  it('renders durable audit sink status and distinguishes sink installation from chain verification', async () => {
    render(<SettingsContent />)

    expect(await screen.findByTestId('settings-storage-section')).toBeInTheDocument()
    expect(screen.getByTestId('settings-audit-sink-status')).toHaveTextContent('Installed')
    expect(screen.getByText(/Sink installation is separate from cryptographic verification/i)).toBeInTheDocument()
    expect(screen.getByRole('link', { name: /verify chain on \/audit/i })).toHaveAttribute('href', '/audit')
  })

  it('renders recovery journal status and warns when all rotations are blocked', async () => {
    fetchRecoveryMock.mockResolvedValue({
      schema_version: 1,
      journal_state: 'corrupt',
      all_rotations_blocked: true,
      records: [],
      resolved_records: 0,
      blocked: true,
    })
    render(<SettingsContent />)

    expect(await screen.findByTestId('settings-storage-section')).toBeInTheDocument()
    expect(screen.getByTestId('settings-journal-status')).toHaveTextContent('corrupt')
    expect(screen.getByText(/All rotations currently blocked by journal integrity guard/i)).toBeInTheDocument()
  })

  it('renders configuration provenance with documented CLI commands and zero fake save/restart controls', async () => {
    render(<SettingsContent />)

    const provenance = await screen.findByTestId('settings-provenance-section')
    expect(within(provenance).getByText(/Read-Only Runtime Enforcement/i)).toBeInTheDocument()
    expect(within(provenance).getByText('dso config show')).toBeInTheDocument()
    expect(within(provenance).getByText('dso config validate')).toBeInTheDocument()

    // Assert zero fake mutation buttons
    expect(screen.queryByRole('button', { name: /save/i })).toBeNull()
    expect(screen.queryByRole('button', { name: /apply/i })).toBeNull()
    expect(screen.queryByRole('button', { name: /restart/i })).toBeNull()
  })

  it('provides a diagnostic link to the Logs Console without fabricating dynamic log levels', async () => {
    render(<SettingsContent />)

    const logging = await screen.findByTestId('settings-logging-section')
    expect(within(logging).getByText(/logging\.level/)).toBeInTheDocument()
    expect(within(logging).getByText(/logging\.format/)).toBeInTheDocument()
    expect(within(logging).getByRole('link', { name: /open logs explorer/i })).toHaveAttribute('href', '/logs')
  })

  it('ensures zero token, password, or credential leakage in DOM', async () => {
    render(<SettingsContent />)

    await screen.findByTestId('settings-container')
    const bodyText = document.body.textContent ?? ''

    expect(bodyText).not.toContain('$2a$12$')
    expect(bodyText).not.toContain('$2b$12$')
    expect(bodyText).not.toContain('supersecret')
    expect(bodyText).not.toContain('raw_token')
    expect(bodyText).not.toContain('bearer_secret')
  })
})
