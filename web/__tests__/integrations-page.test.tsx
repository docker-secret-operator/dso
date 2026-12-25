import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'

const fetchIntegrationsMock = vi.fn()
const testNotificationsMock = vi.fn()
const fetchConfigRawMock = vi.fn()
const fetchSecretsMock = vi.fn()

vi.mock('@/lib/api/integrations', () => ({
  fetchIntegrations: () => fetchIntegrationsMock(),
  testNotifications: () => testNotificationsMock(),
}))

vi.mock('@/lib/api/config', () => ({
  fetchConfigRaw: () => fetchConfigRawMock(),
}))

vi.mock('@/lib/api/dashboard', () => ({
  fetchSecrets: () => fetchSecretsMock(),
}))

import { IntegrationsContent } from '@/components/integrations-content'

describe('IntegrationsContent Console Redesign', () => {
  beforeEach(() => {
    fetchIntegrationsMock.mockReset()
    testNotificationsMock.mockReset()
    fetchConfigRawMock.mockReset()
    fetchSecretsMock.mockReset()

    fetchConfigRawMock.mockResolvedValue({
      providers: ['local'],
      secrets: [{ name: 'postgres-password', provider: 'local' }],
    })
    fetchSecretsMock.mockResolvedValue({
      total_count: 1,
      active_secrets: [
        {
          name: 'postgres-password',
          provider: 'local',
          status: 'synced',
          injection_type: 'env',
          rotation_enabled: true,
          auto_sync_enabled: true,
        },
      ],
    })
  })

  it('renders loading skeleton while loading', () => {
    fetchIntegrationsMock.mockReturnValue(new Promise(() => {}))
    render(<IntegrationsContent />)
    expect(screen.getByTestId('integrations-loading')).toBeInTheDocument()
  })

  it('renders error state when fetchIntegrations fails', async () => {
    fetchIntegrationsMock.mockRejectedValue(new Error('Internal server error (500)'))
    render(<IntegrationsContent />)
    const errorEl = await screen.findByTestId('integrations-error')
    expect(errorEl).toHaveTextContent('Internal server error (500)')
  })

  it('renders honest empty state when zero integrations exist', async () => {
    fetchIntegrationsMock.mockResolvedValue({ integrations: [], total_count: 0 })
    render(<IntegrationsContent />)
    const emptyEl = await screen.findByTestId('integrations-empty')
    expect(emptyEl).toBeInTheDocument()
    expect(screen.getByText('No integrations configured')).toBeInTheDocument()
  })

  it('disables Test Notification button and explains when webhook is disabled', async () => {
    fetchIntegrationsMock.mockResolvedValue({
      integrations: [
        { name: 'secret-update-webhook', type: 'webhook', enabled: false, auth_configured: false },
        { name: 'secret-providers', type: 'provider', enabled: true, provider_count: 1 },
      ],
      total_count: 2,
    })

    render(<IntegrationsContent />)
    const button = await screen.findByTestId('test-notification-button')
    expect(button).toBeDisabled()
    expect(
      screen.getByText(/Test notification is unavailable because the webhook listener is disabled/i)
    ).toBeInTheDocument()
  })

  it('enables Test Notification button when webhook is enabled AND authenticated', async () => {
    fetchIntegrationsMock.mockResolvedValue({
      integrations: [
        { name: 'secret-update-webhook', type: 'webhook', enabled: true, auth_configured: true },
        { name: 'secret-providers', type: 'provider', enabled: true, provider_count: 1 },
      ],
      total_count: 2,
    })

    render(<IntegrationsContent />)
    const button = await screen.findByTestId('test-notification-button')
    expect(button).not.toBeDisabled()
    expect(
      screen.queryByText(/Test notification is unavailable because the webhook listener is disabled/i)
    ).not.toBeInTheDocument()
  })

  it('renders overview stat tiles, configured provider cards, and supported ecosystem', async () => {
    fetchIntegrationsMock.mockResolvedValue({
      integrations: [
        { name: 'secret-update-webhook', type: 'webhook', enabled: false, auth_configured: false },
        { name: 'secret-providers', type: 'provider', enabled: true, provider_count: 1 },
      ],
      total_count: 2,
    })

    render(<IntegrationsContent />)
    await waitFor(() => expect(screen.getByText('Configured Integration Points')).toBeInTheDocument())

    expect(screen.getByTestId('integration-card-secret-providers')).toBeInTheDocument()
    expect(screen.getByTestId('integration-card-secret-update-webhook')).toBeInTheDocument()
    expect(screen.getByText('Supported Provider Ecosystem')).toBeInTheDocument()
    expect(screen.getByText('HashiCorp Vault')).toBeInTheDocument()
    expect(screen.getByText('AWS Secrets Manager')).toBeInTheDocument()
    expect(screen.getByText('Azure Key Vault')).toBeInTheDocument()
    expect(screen.getByText('Local File Backend')).toBeInTheDocument()
  })

  it('never displays tokens, auth secrets, or credentials', async () => {
    fetchIntegrationsMock.mockResolvedValue({
      integrations: [
        { name: 'secret-update-webhook', type: 'webhook', enabled: true, auth_configured: true },
        { name: 'secret-providers', type: 'provider', enabled: true, provider_count: 1 },
      ],
      total_count: 2,
    })

    render(<IntegrationsContent />)
    await screen.findByTestId('test-notification-button')
    const content = document.body.textContent?.toLowerCase() ?? ''
    expect(content).not.toContain('bearer ')
    expect(content).not.toContain('auth_token')
    expect(content).not.toContain('hmac_secret')
  })
})
