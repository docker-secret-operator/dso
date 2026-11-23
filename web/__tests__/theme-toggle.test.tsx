import { describe, it, expect, beforeEach } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { ThemeToggle } from '@/components/theme-toggle'
import { THEME_INIT_SCRIPT } from '@/lib/theme'

describe('ThemeToggle', () => {
  beforeEach(() => {
    localStorage.clear()
    document.documentElement.dataset.theme = 'dark'
  })

  it('switches the page theme, labels the next action, and remembers the choice', async () => {
    render(<ThemeToggle />)
    const user = userEvent.setup()
    await user.click(screen.getByRole('button', { name: 'Switch to light theme' }))
    expect(document.documentElement.dataset.theme).toBe('light')
    expect(localStorage.getItem('dso-theme')).toBe('light')
    await user.click(screen.getByRole('button', { name: 'Switch to dark theme' }))
    expect(document.documentElement.dataset.theme).toBe('dark')
    expect(localStorage.getItem('dso-theme')).toBe('dark')
  })

  it('reflects a theme set before first paint', () => {
    document.documentElement.dataset.theme = 'light'
    render(<ThemeToggle />)
    expect(screen.getByRole('button', { name: 'Switch to dark theme' })).toBeTruthy()
  })
})

describe('theme init script', () => {
  const run = () => new Function(THEME_INIT_SCRIPT)()
  beforeEach(() => {
    localStorage.clear()
    delete document.documentElement.dataset.theme
  })

  it('uses a saved choice', () => {
    localStorage.setItem('dso-theme', 'light')
    run()
    expect(document.documentElement.dataset.theme).toBe('light')
  })

  it('ignores junk and falls back to dark when no system preference matches', () => {
    localStorage.setItem('dso-theme', 'purple')
    window.matchMedia = ((q: string) => ({ matches: false, media: q })) as typeof window.matchMedia
    run()
    expect(document.documentElement.dataset.theme).toBe('dark')
  })

  it('follows a light system preference when nothing is saved', () => {
    window.matchMedia = ((q: string) => ({ matches: q.includes('light'), media: q })) as typeof window.matchMedia
    run()
    expect(document.documentElement.dataset.theme).toBe('light')
  })
})
