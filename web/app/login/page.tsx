'use client'

import { useState, useEffect } from 'react'
import { useRouter } from 'next/navigation'
import {
  Eye,
  EyeOff,
  AlertCircle,
  ShieldCheck,
  ArrowRight,
  Moon,
  Sun,
} from 'lucide-react'
import { Card } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Logo } from '@/components/logo'
import { LoginGraphic } from '@/components/login-graphic'
import { applyTheme, currentTheme } from '@/lib/theme'

type LoginTheme = 'dark' | 'light'

export default function LoginPage() {
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [showPass, setShowPass] = useState(false)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')
  const [expired, setExpired] = useState(false)
  const router = useRouter()
  const [theme, setTheme] = useState<LoginTheme>('dark')

  // The saved choice (else the OS preference) is applied to <html> before paint by the
  // inline script in the root layout; read it after mount so server and client agree.
  useEffect(() => setTheme(currentTheme()), [])

  function toggleTheme() {
    const next: LoginTheme = theme === 'dark' ? 'light' : 'dark'
    applyTheme(next)
    setTheme(next)
  }

  useEffect(() => {
    if (sessionStorage.getItem('session_expired') === '1') {
      sessionStorage.removeItem('session_expired')
      setExpired(true)
    }
  }, [])

  async function handleSubmit(e: React.FormEvent) {
    e.preventDefault()
    setError('')

    const trimmedUsername = username.trim()
    if (!trimmedUsername) {
      setError('Username is required')
      return
    }

    if (!password) {
      setError('Password is required')
      return
    }

    if (password.length < 8) {
      setError('Password must be at least 8 characters')
      return
    }

    setLoading(true)
    try {
      const res = await fetch('/api/auth/login', {
        method: 'POST',
        credentials: 'include',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ username: trimmedUsername, password }),
      })
      if (!res.ok) {
        const data = await res.json().catch(() => ({}))
        if (res.status === 429) {
          setError('Too many sign-in attempts. Please wait a moment and try again.')
        } else if (res.status >= 500) {
          setError('Sign-in is temporarily unavailable. Please try again later.')
        } else {
          setError(data.error || 'Invalid credentials. Please try again.')
        }
        return
      }
      router.replace('/dashboard')
    } catch {
      setError('Unable to reach the API server. Is the DSO agent running?')
    } finally {
      setLoading(false)
    }
  }

  return (
    <div
      data-theme={theme}
      className="login-theme grid min-h-screen bg-[var(--lg-bg)] text-[var(--lg-text)] lg:grid-cols-[minmax(0,1.15fr)_minmax(0,1fr)]"
    >
      {/* ── LEFT: product story (hidden on small screens) ─────────────────── */}
      <section
        aria-label="About DSO"
        className="relative hidden flex-col overflow-hidden border-r border-[var(--lg-border)] bg-[var(--lg-hero)] lg:flex"
      >
        <div
          className="pointer-events-none absolute inset-0"
          style={{
            backgroundImage: 'radial-gradient(circle at 1px 1px, var(--lg-grid) 1px, transparent 0)',
            backgroundSize: '24px 24px',
          }}
        />

        <div className="relative z-10 flex flex-1 flex-col justify-between p-10 lg:p-14">
          <div>
            <div className="flex items-center gap-3">
              <div className="flex h-11 w-11 items-center justify-center rounded-xl border border-[var(--lg-border)] bg-[var(--lg-card)] text-[var(--lg-ink)]">
                <Logo className="h-7 w-7" />
              </div>
              <div>
                <span className="block text-lg font-bold leading-none tracking-tight">DSO</span>
                <span className="mt-1 block text-[10px] font-semibold uppercase tracking-wider text-[var(--lg-muted)]">
                  Docker Secret Operator
                </span>
              </div>
            </div>

            <div className="mt-12 max-w-xl">
              <div className="inline-flex items-center gap-2 rounded-full border border-[var(--lg-border)] bg-[var(--lg-accent-soft)] px-3.5 py-1 font-mono text-[11px] font-medium uppercase tracking-wider text-[var(--lg-accent)]">
                Docker secrets management
              </div>
              <h2 className="mt-5 bg-gradient-to-r from-[var(--lg-hero-from)] to-[var(--lg-hero-to)] bg-clip-text text-3xl font-bold leading-[1.15] tracking-tight text-transparent lg:text-4xl">
                Runtime Secret Delivery &amp; Automated Rotation for Docker
              </h2>
              <p className="mt-3 text-sm leading-relaxed text-[var(--lg-muted)]">
                Reconcile configured secrets into Docker workloads and manage rotation without changing
                container images. Delivery behavior depends on each secret’s injection and rotation settings.
              </p>
            </div>
          </div>

          <div className="my-8 rounded-2xl border border-[var(--lg-border)] bg-[var(--lg-card)] p-5">
            <div className="mb-2 flex items-center justify-between font-mono text-[11px] text-[var(--lg-muted)]">
              <span className="font-semibold tracking-wider text-[var(--lg-text)]">RUNTIME SECRET PIPELINE</span>
              <span>source → agent → workloads</span>
            </div>
            <LoginGraphic className="h-auto w-full" />
          </div>

          <div className="grid grid-cols-3 gap-3">
            {[
              ['Secret injection', 'Deliver configured values to container environments or files through the Docker runtime.'],
              ['Secret rotation', 'Rotation workflows can restart or signal workloads and verify health when checks are configured.'],
              ['Operational visibility', 'View runtime events and logs exposed by the configured DSO agent.'],
            ].map(([t, d]) => (
              <div key={t} className="rounded-xl border border-[var(--lg-border)] bg-[var(--lg-card)] p-4">
                <span className="text-xs font-semibold">{t}</span>
                <p className="mt-2 text-xs leading-relaxed text-[var(--lg-subtle)]">{d}</p>
              </div>
            ))}
          </div>

          <div className="mt-6 flex items-center justify-between border-t border-[var(--lg-border)] pt-4 font-mono text-[11px] text-[var(--lg-muted)]">
            <span>Docker Secret Operator v3.6</span>
            <span className="flex items-center gap-1.5 text-[var(--lg-ok)]">
              <span className="h-1.5 w-1.5 rounded-full bg-[var(--lg-ok)]" />
              Self-hosted container secrets
            </span>
          </div>
        </div>
      </section>

      {/* ── RIGHT: authentication ─────────────────────────────────────────── */}
      <div className="relative flex flex-col justify-between px-6 py-8 sm:px-12 lg:px-16">
        <div className="flex items-center justify-between">
          <div className="flex items-center gap-3 lg:invisible">
            <div className="flex h-10 w-10 items-center justify-center rounded-xl border border-[var(--lg-border)] bg-[var(--lg-card)] text-[var(--lg-ink)]">
              <Logo className="h-6 w-6" />
            </div>
            <div>
              <span className="block text-lg font-bold leading-none tracking-tight">DSO</span>
              <span className="mt-1 block text-[10px] font-semibold uppercase tracking-wider text-[var(--lg-muted)]">
                Docker Secret Operator
              </span>
            </div>
          </div>
          <button
            type="button"
            onClick={toggleTheme}
            aria-label={theme === 'dark' ? 'Switch to light theme' : 'Switch to dark theme'}
            className="inline-flex h-9 w-9 items-center justify-center rounded-lg border border-[var(--lg-border)] bg-[var(--lg-card)] text-[var(--lg-muted)] transition-colors hover:text-[var(--lg-text)] focus-visible:ring-2 focus-visible:ring-[var(--lg-accent)]"
          >
            {theme === 'dark' ? <Sun className="h-4 w-4" /> : <Moon className="h-4 w-4" />}
          </button>
        </div>

        <div className="relative mx-auto my-auto w-full max-w-[440px] py-8">
          <div className="mb-6">
            <h1 className="text-2xl font-bold tracking-tight">Sign in to DSO</h1>
            <p className="mt-1.5 text-sm text-[var(--lg-muted)]">
              Enter operator credentials to access the control plane
            </p>
          </div>

          <Card className="border border-[var(--lg-border)] bg-[var(--lg-card)] p-8 text-[var(--lg-text)] shadow-lg sm:p-9">
            {expired && (
              <div
                role="alert"
                className="mb-5 flex items-start gap-2.5 rounded-lg border border-amber-500/30 bg-amber-500/10 px-4 py-3 text-xs text-amber-700 [[data-theme=dark]_&]:text-amber-300"
              >
                <AlertCircle className="mt-0.5 h-4 w-4 flex-shrink-0" />
                <span>Your session expired. Please sign in again.</span>
              </div>
            )}

            {error && (
              <div
                role="alert"
                aria-live="assertive"
                className="mb-5 flex items-start gap-2.5 rounded-lg border border-rose-500/30 bg-rose-500/10 px-4 py-3 text-xs text-rose-700 [[data-theme=dark]_&]:text-rose-300"
              >
                <AlertCircle className="mt-0.5 h-4 w-4 flex-shrink-0" />
                <span>{error}</span>
              </div>
            )}

            <form onSubmit={handleSubmit} className="space-y-4">
              <div className="space-y-1.5">
                <label htmlFor="username" className="block text-xs font-medium text-[var(--lg-muted)]">
                  Username
                </label>
                <Input
                  id="username"
                  type="text"
                  value={username}
                  onChange={(e) => setUsername(e.target.value)}
                  required
                  autoFocus
                  autoComplete="username"
                  disabled={loading}
                  placeholder="admin"
                  className="h-11 rounded-lg border-[var(--lg-input-border)] bg-[var(--lg-input)] px-4 text-sm text-[var(--lg-text)] placeholder:text-[var(--lg-muted)]/60 focus:border-[var(--lg-accent)] focus:ring-2 focus:ring-[var(--lg-accent)]/30"
                />
              </div>

              <div className="space-y-1.5">
                <label htmlFor="password" className="block text-xs font-medium text-[var(--lg-muted)]">
                  Password
                </label>
                <div className="relative">
                  <Input
                    id="password"
                    type={showPass ? 'text' : 'password'}
                    value={password}
                    onChange={(e) => setPassword(e.target.value)}
                    required
                    autoComplete="current-password"
                    disabled={loading}
                    placeholder="••••••••••••"
                    className="h-11 rounded-lg border-[var(--lg-input-border)] bg-[var(--lg-input)] px-4 pr-11 text-sm text-[var(--lg-text)] placeholder:text-[var(--lg-muted)]/60 focus:border-[var(--lg-accent)] focus:ring-2 focus:ring-[var(--lg-accent)]/30"
                  />
                  <button
                    type="button"
                    onClick={() => setShowPass((v) => !v)}
                    className="absolute right-3.5 top-1/2 -translate-y-1/2 text-[var(--lg-muted)] transition-colors hover:text-[var(--lg-text)]"
                    aria-label={showPass ? 'Hide password' : 'Show password'}
                    tabIndex={-1}
                  >
                    {showPass ? <EyeOff className="h-4 w-4" /> : <Eye className="h-4 w-4" />}
                  </button>
                </div>
              </div>

              <Button
                type="submit"
                disabled={loading || !username || !password}
                className="mt-3 h-11 w-full rounded-lg bg-gradient-to-r from-[var(--lg-btn-from)] to-[var(--lg-btn-to)] text-sm font-semibold text-[var(--lg-btn-text)] shadow-sm transition-all hover:brightness-110 active:scale-[0.99] disabled:opacity-50"
              >
                {loading ? (
                  <span className="flex items-center justify-center gap-2">
                    <svg className="h-4 w-4 animate-spin" viewBox="0 0 24 24" fill="none">
                      <circle className="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" strokeWidth="4" />
                      <path className="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4z" />
                    </svg>
                    Signing in…
                  </span>
                ) : (
                  <span className="inline-flex items-center gap-2">
                    Sign in
                    <ArrowRight className="h-4 w-4" />
                  </span>
                )}
              </Button>
            </form>

            <div className="mt-5 flex items-center justify-center gap-1.5 border-t border-[var(--lg-border)] pt-4 font-mono text-[11px] text-[var(--lg-muted)]">
              <ShieldCheck className="h-3.5 w-3.5 text-[var(--lg-teal)]" />
              <span>HttpOnly session cookie</span>
            </div>
          </Card>

          <p className="mt-5 text-center text-xs text-[var(--lg-muted)]">
            Need operator access? Contact your platform administrator.
          </p>
        </div>

        <div className="flex items-center justify-between border-t border-[var(--lg-border)] pt-4 font-mono text-[11px] text-[var(--lg-muted)]">
          <span>Docker Secret Operator v3.6</span>
          <span className="flex items-center gap-1.5 text-[var(--lg-ok)]">
            <span className="h-1.5 w-1.5 rounded-full bg-[var(--lg-ok)]" />
            Protected Control Plane
          </span>
        </div>
      </div>
    </div>
  )
}
