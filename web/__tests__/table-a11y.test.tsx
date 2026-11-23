import { describe, it, expect } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'

import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'

const sample = (props: React.ComponentProps<typeof Table> = {}) => (
  <Table {...props}>
    <TableHeader>
      <TableRow>
        <TableHead scope="col">Name</TableHead>
        <TableHead scope="col">Value</TableHead>
      </TableRow>
    </TableHeader>
    <TableBody>
      <TableRow>
        <TableCell>alpha</TableCell>
        <TableCell>1</TableCell>
      </TableRow>
    </TableBody>
  </Table>
)

describe('shared Table scroll region (keyboard accessibility)', () => {
  it('wrapper is keyboard-focusable (tabIndex 0)', () => {
    render(sample({ regionLabel: 'Things' }))
    expect(screen.getByRole('region', { name: 'Things' })).toHaveAttribute('tabindex', '0')
  })

  it('exposes a named region from regionLabel', () => {
    render(sample({ regionLabel: 'Active alerts' }))
    expect(screen.getByRole('region', { name: 'Active alerts' })).toBeInTheDocument()
  })

  it('falls back to the table aria-label, and regionLabel wins when both are given', () => {
    const { unmount } = render(sample({ 'aria-label': 'Audit history' }))
    expect(screen.getByRole('region', { name: 'Audit history' })).toBeInTheDocument()
    unmount()
    render(sample({ 'aria-label': 'Audit history', regionLabel: 'Audit history (scrolls)' }))
    expect(screen.getByRole('region', { name: 'Audit history (scrolls)' })).toBeInTheDocument()
  })

  it('without any label it stays focusable but does not invent a generic region name', () => {
    const { container } = render(sample())
    const wrapper = container.firstElementChild as HTMLElement
    expect(wrapper).toHaveAttribute('tabindex', '0')
    expect(wrapper).not.toHaveAttribute('role')
    expect(wrapper).not.toHaveAttribute('aria-label')
    expect(screen.queryByRole('region')).toBeNull()
  })

  it('keeps horizontal scrolling and a visible focus ring', () => {
    render(sample({ regionLabel: 'Things' }))
    const cls = screen.getByRole('region', { name: 'Things' }).className
    expect(cls).toContain('overflow-x-auto')
    expect(cls).toContain('w-full')
    expect(cls).toMatch(/focus-visible:ring-2/)
  })

  it('still renders an ordinary table with headers and cells, and passes aria-label/className to <table>', () => {
    render(sample({ 'aria-label': 'Things', className: 'extra' }))
    const table = screen.getByRole('table', { name: 'Things' })
    expect(table).toHaveClass('extra')
    expect(screen.getAllByRole('columnheader')).toHaveLength(2)
    expect(screen.getByRole('cell', { name: 'alpha' })).toBeInTheDocument()
  })

  it('keyboard Tab reaches the region', async () => {
    render(
      <>
        <button type="button">before</button>
        {sample({ regionLabel: 'Things' })}
      </>
    )
    await userEvent.tab()
    expect(screen.getByRole('button', { name: 'before' })).toHaveFocus()
    await userEvent.tab()
    expect(screen.getByRole('region', { name: 'Things' })).toHaveFocus()
  })

  it('two tables on one page get distinct region names', () => {
    render(
      <>
        {sample({ regionLabel: 'Active alerts' })}
        {sample({ regionLabel: 'Recent alerts' })}
      </>
    )
    const names = screen.getAllByRole('region').map((r) => r.getAttribute('aria-label'))
    expect(new Set(names).size).toBe(2)
  })
})

describe('shared TableHead contrast regression', () => {
  // Muted-foreground token hsl(215 16% 58%) on the card surface measured in Chrome.
  const lum = (hex: string) => {
    const h = hex.replace('#', '')
    const [r, g, b] = [0, 2, 4].map((i) => parseInt(h.slice(i, i + 2), 16) / 255).map((c) => (c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4))
    return 0.2126 * r + 0.7152 * g + 0.0722 * b
  }
  const ratio = (a: string, b: string) => {
    const [hi, lo] = [lum(a), lum(b)].sort((x, y) => y - x)
    return (hi + 0.05) / (lo + 0.05)
  }

  it('header text uses the full muted-foreground token, not an opacity-reduced one (was /80 = 4.16:1)', () => {
    render(sample({ regionLabel: 'Things' }))
    for (const th of screen.getAllByRole('columnheader')) {
      expect(th.className).toContain('text-muted-foreground')
      expect(th.className).not.toMatch(/text-muted-foreground\/\d+/)
    }
  })

  it('the chosen colour meets WCAG AA (4.5:1) on the measured surfaces', () => {
    expect(ratio('#8391a5', '#111112')).toBeGreaterThanOrEqual(4.5) // card surface
    expect(ratio('#8391a5', '#0f0f10')).toBeGreaterThanOrEqual(4.5) // page background
  })
})
