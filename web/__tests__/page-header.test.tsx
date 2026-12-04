import { describe, it, expect } from 'vitest'
import { render, screen } from '@testing-library/react'
import { vi } from 'vitest'
import userEvent from '@testing-library/user-event'
import { PageContainer, PageHeader, RefreshControl } from '@/components/page-header'

describe('PageHeader', () => {
  it('renders one h1 with description, badge and actions', () => {
    render(
      <PageContainer>
        <PageHeader title="Containers" description="Desc" badge={<span>3 total</span>} actions={<button>Refresh</button>} />
      </PageContainer>
    )
    expect(screen.getByRole('heading', { level: 1, name: 'Containers' })).toBeTruthy()
    expect(screen.getByText('Desc')).toBeTruthy()
    expect(screen.getByText('3 total')).toBeTruthy()
    expect(screen.getByRole('button', { name: 'Refresh' })).toBeTruthy()
  })

  it('omits description and actions when not given', () => {
    const { container } = render(<PageHeader title="Settings" />)
    expect(container.querySelector('p')).toBeNull()
    expect(container.querySelectorAll('button').length).toBe(0)
  })
})

describe('RefreshControl', () => {
  it('shows Loading until a first load, then an Updated label', () => {
    const { rerender } = render(<RefreshControl lastUpdated={null} loading onRefresh={() => {}} />)
    expect(screen.getByText('Loading…')).toBeTruthy()
    rerender(<RefreshControl lastUpdated={new Date()} loading={false} onRefresh={() => {}} />)
    expect(screen.getByText(/^Updated /)).toBeTruthy()
  })

  it('calls onRefresh, and is disabled while loading', async () => {
    const onRefresh = vi.fn()
    const { rerender } = render(<RefreshControl lastUpdated={new Date()} loading={false} onRefresh={onRefresh} />)
    await userEvent.setup().click(screen.getByRole('button', { name: /refresh/i }))
    expect(onRefresh).toHaveBeenCalledTimes(1)
    rerender(<RefreshControl lastUpdated={new Date()} loading onRefresh={onRefresh} />)
    expect((screen.getByRole('button', { name: /refresh/i }) as HTMLButtonElement).disabled).toBe(true)
  })
})
