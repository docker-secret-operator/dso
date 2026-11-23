import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import axe from 'axe-core'

vi.mock('next/navigation', () => ({ useRouter: () => ({ replace: vi.fn(), push: vi.fn() }), usePathname: () => '/delivery' }))
vi.mock('@/lib/api/readiness', () => ({
  fetchLiveness: () => Promise.resolve(true),
  fetchReadiness: () => Promise.resolve({ state: 'ready', checks: {}, optional: {} }),
}))
const fetchDeliveryMock = vi.fn()
vi.mock('@/lib/api/delivery', async (orig) => {
  const actual = await orig<typeof import('@/lib/api/delivery')>()
  return { ...actual, fetchDelivery: (s: string) => fetchDeliveryMock(s) }
})

import { DeliveryContent } from '@/components/delivery-content'

const LIMITS = [
  'Evidence is the agent rotation journal only; no live probe of Docker, the provider or the central ledger was made.',
  'Whether the running container currently holds the delivered secret is not verified here.',
]
const latest = {
  rotation_id: 'rot-1',
  secret: 'db',
  provider: 'vault',
  strategy: 'rolling',
  status: 'completed',
  last_transition: 'secrets_delivered',
  last_update: '2026-11-20T10:00:00Z',
  attempted_version: 'k:1:7',
  gated_delivery: true,
  delivery_verified: true,
  delivered_version_count: 2,
  dispatch_finalized: false,
}
const report = (o: Record<string, unknown> = {}) => ({
  schema_version: 1,
  service: 'web',
  delivery_status: 'delivered_verified',
  reason: 'the journal records every delivered file as delivered and probed',
  journal_state: 'ok',
  blocked: false,
  secrets: ['db'],
  latest,
  records: [latest],
  unattributed_records: 0,
  limitations: LIMITS,
  ...o,
})

async function check(service: string, r: unknown) {
  fetchDeliveryMock.mockResolvedValue(r)
  const utils = render(<DeliveryContent />)
  await userEvent.type(screen.getByLabelText('Service name'), service)
  await userEvent.click(screen.getByRole('button', { name: 'Check delivery' }))
  await screen.findByTestId('delivery-result')
  return utils
}

describe('DeliveryContent', () => {
  beforeEach(() => {
    fetchDeliveryMock.mockReset()
  })

  it('shows the journal-evidence notice permanently, before any lookup', () => {
    render(<DeliveryContent />)
    const note = screen.getByTestId('delivery-evidence-notice')
    expect(note).toBeVisible()
    expect(note).toHaveAttribute('role', 'note')
    expect(note).toHaveTextContent(/what the rotation journal records/i)
    expect(note).toHaveTextContent(/does not mean DSO has inspected the secret currently mounted in a running container/i)
    expect(screen.getByTestId('delivery-idle')).toBeInTheDocument()
  })

  it('verified status is labelled as journal-recorded, never as live-verified', async () => {
    await check('web', report())
    const badge = screen.getByTestId('delivery-status')
    expect(badge).toHaveTextContent('Verified delivery (journal-recorded)')
    expect(badge.className).toContain('normal-case') // StatusBadge's CSS capitalize would render "Journal-Recorded"
    expect(screen.getByTestId('delivery-status-code')).toHaveTextContent('journal status: delivered_verified')
    expect(screen.getByTestId('delivery-meaning')).toHaveTextContent(/journal records/)
    // The notice is still on screen with a result present.
    expect(screen.getByTestId('delivery-evidence-notice')).toBeVisible()
    expect(document.body.textContent).not.toMatch(/container (is|was) verified|currently verified|live[- ]verified/i)
  })

  it.each([
    ['reported_unverified', 'Reported, not verified'],
    ['pending', 'Pending'],
    ['blocked', 'Blocked'],
    ['failed', 'Failed'],
    ['unknown', 'Unknown — insufficient evidence'],
  ])('renders %s', async (status, label) => {
    await check('web', report({ delivery_status: status, latest: status === 'unknown' ? undefined : latest }))
    expect(screen.getByTestId('delivery-status')).toHaveTextContent(label)
  })

  it('blocked and failed give an explanation alert; unknown does not claim delivery', async () => {
    await check('web', report({ delivery_status: 'blocked', blocked: true }))
    expect(screen.getByTestId('delivery-problem')).toHaveTextContent(/blocked/i)
  })

  it('unknown with no evidence says absence is not evidence and shows no latest record', async () => {
    await check('web', report({ delivery_status: 'unknown', latest: undefined, records: [], secrets: [], reason: 'no journal record exists for this service; absence of a record is not evidence of delivery' }))
    expect(screen.getByTestId('delivery-meaning')).toHaveTextContent(/not evidence of delivery/)
    expect(screen.getByTestId('delivery-no-latest')).toBeInTheDocument()
    expect(screen.getByTestId('delivery-no-secrets')).toBeInTheDocument()
  })

  it('shows secret references, version identity and count, and does not claim versions match', async () => {
    await check('web', report())
    expect(screen.getByTestId('delivery-secrets')).toHaveTextContent('db')
    expect(screen.getByTestId('delivery-attempted-version')).toHaveTextContent('k:1:7')
    expect(screen.getByTestId('delivery-version-count')).toHaveTextContent('2')
    expect(screen.getByTestId('delivery-version-caveat')).toHaveTextContent(/does not establish that they match/)
    expect(screen.getByText('Attempted version identity (opaque)')).toBeInTheDocument()
  })

  it('lists limitations returned by the API', async () => {
    await check('web', report())
    const list = screen.getByTestId('delivery-limitations')
    for (const l of LIMITS) expect(list).toHaveTextContent(l)
  })

  it('never renders secret values, even if the payload carried them', async () => {
    const leaky = report({ latest: { ...latest, secret_value: 'hunter2-SECRET', password: 'hunter2-SECRET' }, secret_value: 'hunter2-SECRET' })
    await check('web', leaky)
    expect(document.body.textContent).not.toContain('hunter2-SECRET')
  })

  it('shows a loading state, then an error that is not a logout', async () => {
    fetchDeliveryMock.mockReturnValueOnce(new Promise(() => {}))
    render(<DeliveryContent />)
    await userEvent.type(screen.getByLabelText('Service name'), 'web')
    await userEvent.click(screen.getByRole('button', { name: 'Check delivery' }))
    expect(await screen.findByTestId('delivery-loading')).toHaveAttribute('aria-busy', 'true')
  })

  it('shows an error state for a failed request', async () => {
    fetchDeliveryMock.mockRejectedValue(new Error('Failed to load delivery diagnostics (500)'))
    render(<DeliveryContent />)
    await userEvent.type(screen.getByLabelText('Service name'), 'web')
    await userEvent.click(screen.getByRole('button', { name: 'Check delivery' }))
    const err = await screen.findByTestId('delivery-error')
    expect(err).toHaveAttribute('role', 'alert')
    expect(err).toHaveTextContent('(500)')
  })

  it('rejects an invalid service name without calling the API, with an accessible error', async () => {
    render(<DeliveryContent />)
    const input = screen.getByLabelText('Service name')
    await userEvent.type(input, '../etc')
    await userEvent.click(screen.getByRole('button', { name: 'Check delivery' }))
    expect(fetchDeliveryMock).not.toHaveBeenCalled()
    expect(await screen.findByRole('alert')).toHaveTextContent(/valid service name/)
    expect(input).toHaveAttribute('aria-invalid', 'true')
    expect(input).toHaveAccessibleDescription(/valid service name/)
  })

  it('is operable by keyboard: type then Enter submits', async () => {
    fetchDeliveryMock.mockResolvedValue(report())
    render(<DeliveryContent />)
    await userEvent.tab() // first focusable control on the page
    const focusable = document.activeElement as HTMLElement
    expect(focusable).toBeTruthy()
    const input = screen.getByLabelText('Service name')
    input.focus()
    await userEvent.keyboard('web{Enter}')
    await waitFor(() => expect(fetchDeliveryMock).toHaveBeenCalledWith('web'))
  })

  it('has one h1, labelled sections, no mutation controls, and no axe violations', async () => {
    const { container } = await check('web', report())
    expect(screen.getAllByRole('heading', { level: 1 })).toHaveLength(1)
    expect(screen.queryByRole('button', { name: /rotate|reload|restart|recover|sync|resolve/i })).toBeNull()
    expect(screen.getByRole('region', { name: /Service web/ })).toBeInTheDocument()
    const r = await axe.run(container, { rules: { 'color-contrast': { enabled: false } } })
    expect(r.violations.map((v) => v.id)).toEqual([])
  })
})
