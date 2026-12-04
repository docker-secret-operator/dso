import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import axe from 'axe-core'

vi.mock('next/navigation', () => ({ useRouter: () => ({ replace: vi.fn(), push: vi.fn() }), usePathname: () => '/recovery' }))
vi.mock('@/lib/api/readiness', () => ({
  fetchLiveness: () => Promise.resolve(true),
  fetchReadiness: () => Promise.resolve({ state: 'ready', checks: {}, optional: {} }),
}))
const fetchRecoveryMock = vi.fn()
vi.mock('@/lib/api/recovery', () => ({ fetchRecovery: () => fetchRecoveryMock() }))

import { RecoveryContent, summarizeRecovery } from '@/components/recovery-content'

const base = {
  schema_version: 1,
  journal_state: 'ok',
  all_rotations_blocked: false,
  records: [] as unknown[],
  resolved_records: 0,
  blocked: false,
}
const rec = (o: Record<string, unknown>) => ({
  journal_key: 'journal:' + Math.random(),
  key_shape: 'operation',
  status: 'completed',
  last_update: '2026-11-20T10:00:00Z',
  blocks_new_rotations: 'no',
  ...o,
})

async function open(report: unknown) {
  fetchRecoveryMock.mockResolvedValue(report)
  const utils = render(<RecoveryContent />)
  await waitFor(() => expect(screen.getByTestId('recovery-content')).toBeInTheDocument())
  await screen.findByTestId('readiness-badge')
  return utils
}

describe('RecoveryContent', () => {
  beforeEach(() => {
    fetchRecoveryMock.mockReset()
  })

  it('shows a loading state while the request is pending', async () => {
    fetchRecoveryMock.mockReturnValue(new Promise(() => {}))
    render(<RecoveryContent />)
    expect(screen.getByTestId('recovery-loading')).toHaveAttribute('aria-busy', 'true')
  })

  it('shows an error state with retry, and does not treat it as a logout', async () => {
    fetchRecoveryMock.mockRejectedValueOnce(new Error('Failed to load recovery state (500)'))
    render(<RecoveryContent />)
    const err = await screen.findByTestId('recovery-error')
    expect(err).toHaveAttribute('role', 'alert')
    expect(err).toHaveTextContent('Failed to load recovery state (500)')
    fetchRecoveryMock.mockResolvedValue(base)
    await userEvent.click(screen.getByRole('button', { name: 'Retry' }))
    await waitFor(() => expect(screen.getByTestId('recovery-content')).toBeInTheDocument())
  })

  it('healthy empty state', async () => {
    await open({ ...base, journal_state: 'absent' })
    expect(screen.getByTestId('recovery-overall')).toHaveTextContent('Healthy')
    expect(screen.getByTestId('recovery-empty')).toHaveTextContent('No recovery records')
  })

  it('blocked: critical_error explains which service is blocked and lists the record', async () => {
    await open({
      ...base,
      blocked: true,
      records: [rec({ status: 'critical_error', service: 'web', secret: 'db', blocks_new_rotations: 'yes', error_message: 'swap failed' })],
    })
    expect(screen.getByTestId('recovery-overall')).toHaveTextContent('Blocked')
    expect(screen.getByTestId('recovery-explanation')).toHaveTextContent(/refuses new rotations of web/)
    expect(screen.getByTestId('recovery-record')).toHaveTextContent('swap failed')
    expect(screen.getByText('Blocks')).toBeInTheDocument()
  })

  it('blocked: corrupt journal blocks everything', async () => {
    await open({ ...base, journal_state: 'corrupt', all_rotations_blocked: true, blocked: true })
    expect(screen.getByTestId('recovery-overall')).toHaveTextContent('Blocked')
    expect(screen.getByTestId('recovery-explanation')).toHaveTextContent(/blocks every rotation/)
  })

  it('pending: in_progress may block only if inherited', async () => {
    await open({ ...base, blocked: true, records: [rec({ status: 'in_progress', service: 'web', blocks_new_rotations: 'possibly' })] })
    expect(screen.getByTestId('recovery-overall')).toHaveTextContent('Pending')
    expect(screen.getByText('May block')).toBeInTheDocument()
  })

  it('unknown: unrecognized transition is shown and does not block', async () => {
    await open({ ...base, records: [rec({ status: 'from_the_future', unrecognized: ['status "from_the_future"'] })] })
    expect(screen.getByTestId('recovery-overall')).toHaveTextContent('Unknown')
    expect(screen.getByText(/Unrecognized status/)).toBeInTheDocument()
  })

  it('unknown: missing state directory', async () => {
    await open({ ...base, journal_state: 'state_dir_missing' })
    expect(screen.getByTestId('recovery-overall')).toHaveTextContent('Unknown')
  })

  it('offers refresh, shows runbook reference, and has NO mutation controls', async () => {
    await open({ ...base, records: [rec({ status: 'critical_error', blocks_new_rotations: 'yes' })] })
    expect(screen.getByText(/MANUAL-RECOVERY-RUNBOOK\.md/)).toBeInTheDocument()
    const names = screen.getAllByRole('button').map((b) => b.getAttribute('aria-label') || b.textContent || '')
    expect(names.join('|')).toMatch(/Refresh recovery state/)
    expect(screen.queryByRole('button', { name: /resolve|recover now|restart|rotate|release|force|clear/i })).toBeNull()
    expect(screen.queryAllByRole('textbox')).toHaveLength(0)
  })

  it('refresh reloads', async () => {
    await open(base)
    await userEvent.click(screen.getByRole('button', { name: 'Refresh recovery state' }))
    await waitFor(() => expect(fetchRecoveryMock).toHaveBeenCalledTimes(2))
  })

  it('has labelled regions, one h1, and no axe violations', async () => {
    const { container } = await open({ ...base, records: [rec({ status: 'critical_error', service: 'web', blocks_new_rotations: 'yes' })] })
    expect(screen.getAllByRole('heading', { level: 1 })).toHaveLength(1)
    expect(screen.getByRole('region', { name: 'Overall recovery state' })).toBeInTheDocument()
    const r = await axe.run(container, { rules: { 'color-contrast': { enabled: false } } })
    expect(r.violations.map((v) => v.id)).toEqual([])
  })
})

describe('summarizeRecovery', () => {
  it('critical_error beats pending', () => {
    const s = summarizeRecovery({
      ...base,
      records: [rec({ status: 'in_progress', blocks_new_rotations: 'possibly' }), rec({ status: 'critical_error', blocks_new_rotations: 'yes' })],
    } as never)
    expect(s.overall).toBe('blocked')
  })
})

describe('RecoveryContent contrast regression', () => {
  it('table headers do not use an opacity-reduced muted colour (measured 4.16:1 < 4.5:1 in a real browser)', async () => {
    fetchRecoveryMock.mockResolvedValue({ ...base, records: [rec({ status: 'critical_error', service: 'web', blocks_new_rotations: 'yes' })] })
    render(<RecoveryContent />)
    await screen.findByTestId('recovery-content')
    const heads = screen.getAllByRole('columnheader')
    expect(heads.length).toBe(6)
    for (const h of heads) expect(h.className).not.toMatch(/text-muted-foreground\/\d+/)
  })
})
