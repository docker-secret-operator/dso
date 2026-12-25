import { describe, it, expect, vi } from 'vitest'
import { render, screen, within } from '@testing-library/react'

vi.mock('next/navigation', () => ({
  useRouter: () => ({ replace: vi.fn(), push: vi.fn() }),
  usePathname: () => '/recovery',
}))
vi.mock('@/lib/api/dashboard', () => ({ fetchSecrets: () => Promise.resolve([]) }))

import { Sidebar } from '@/components/sidebar'
import { GlobalSearch } from '@/components/global-search'

// Backgrounds measured in real Chrome (axe) behind each element.
const SURFACE = { card: '#111112', primaryTint: '#1a192a', kbd: '#161619' }
// Full muted-foreground token (hsl 215 16% 58%).
const MUTED_FOREGROUND = '#8391a5'

function lum(hex: string): number {
  const h = hex.replace('#', '')
  const [r, g, b] = [0, 2, 4].map((i) => parseInt(h.slice(i, i + 2), 16) / 255).map((c) => (c <= 0.03928 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4))
  return 0.2126 * r + 0.7152 * g + 0.0722 * b
}
function ratio(a: string, b: string): number {
  const [hi, lo] = [lum(a), lum(b)].sort((x, y) => y - x)
  return (hi + 0.05) / (lo + 0.05)
}
const hexIn = (cls: string) => /text-\[(#[0-9a-fA-F]{6})\]/.exec(cls)?.[1]
const reducedMuted = /text-muted-foreground\/\d+/

describe('shared shell accessibility regressions', () => {
  it('the logo is not a heading: the sidebar contains no heading elements', () => {
    const { container } = render(<Sidebar open />)
    expect(container.querySelectorAll('h1,h2,h3,h4,h5,h6')).toHaveLength(0)
    expect(within(container).queryAllByRole('heading')).toHaveLength(0)
    // The brand text is still rendered, with its original styling.
    const brand = screen.getByText('DSO')
    expect(brand.tagName).toBe('P')
    expect(brand.className).toContain('text-sm font-semibold')
  })

  it('navigation section labels use full-strength muted foreground (was /50 = 2.35:1)', () => {
    render(<Sidebar open />)
    for (const label of ['Workspace', 'Operations', 'Access', 'System']) {
      const cls = screen.getByText(label).className
      expect(cls).not.toMatch(reducedMuted)
      expect(cls).toContain('text-muted-foreground')
    }
    expect(ratio(MUTED_FOREGROUND, SURFACE.card)).toBeGreaterThanOrEqual(4.5)
  })

  it('active navigation text meets 4.5:1 on its tinted background (was 4.36:1)', () => {
    render(<Sidebar open />)
    const active = screen.getByRole('link', { name: 'Recovery' })
    expect(active).toHaveAttribute('aria-current', 'page')
    expect(active.className).not.toMatch(/(^|\s)text-primary(\s|$)/)
    const hex = hexIn(active.className)
    expect(hex).toBeTruthy()
    expect(ratio(hex!, SURFACE.primaryTint)).toBeGreaterThanOrEqual(4.5)
  })

  it('inactive navigation items are not opacity-reduced below the muted token', () => {
    render(<Sidebar open />)
    const inactive = screen.getByRole('link', { name: 'Dashboard' })
    expect(inactive).not.toHaveAttribute('aria-current')
    expect(inactive.className).toMatch(/text-muted-foreground\/90/) // measured passing (no axe finding)
  })

  it('version badge meets 4.5:1 on its tinted background (was 4.35:1)', () => {
    render(<Sidebar open />)
    const badge = screen.getByText('v3.6')
    expect(badge.className).not.toMatch(/(^|\s)text-primary(\s|$)/)
    const hex = hexIn(badge.className)
    expect(hex).toBeTruthy()
    expect(ratio(hex!, SURFACE.primaryTint)).toBeGreaterThanOrEqual(4.5)
  })

  it('keyboard shortcut hint uses full muted foreground (was /80 = 4.03:1)', () => {
    render(<GlobalSearch />)
    const kbd = screen.getByText('⌘K')
    expect(kbd.tagName).toBe('KBD')
    expect(kbd.className).not.toMatch(reducedMuted)
    expect(ratio(MUTED_FOREGROUND, SURFACE.kbd)).toBeGreaterThanOrEqual(4.5)
  })
})
