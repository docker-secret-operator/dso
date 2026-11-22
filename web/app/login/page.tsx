'use client'

import { useState, useEffect } from 'react'
import { useRouter } from 'next/navigation'
import {
  Eye,
  EyeOff,
  AlertCircle,
  ShieldCheck,
  ArrowRight,
  Boxes,
  Activity,
  Database,
  Lock,
} from 'lucide-react'
import { Card } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Logo } from '@/components/logo'

export default function LoginPage() {
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [showPass, setShowPass] = useState(false)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState('')
  const [expired, setExpired] = useState(false)
  const router = useRouter()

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
        setError(data.error || 'Invalid credentials. Please try again.')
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
    <div className="grid min-h-screen bg-[#08090D] text-[#F4F7FB] lg:grid-cols-2">
      {/* ── LEFT PANEL: Authentication ──────────────────────────────────── */}
      <div className="relative flex flex-col justify-between px-6 py-10 sm:px-12 lg:px-16">
        {/* Subtle ambient background glow */}
        <div className="pointer-events-none absolute inset-0 overflow-hidden">
          <div className="absolute -left-20 -top-20 h-96 w-96 rounded-full bg-[#756BFF]/[0.07] blur-3xl" />
          <div className="absolute bottom-10 right-10 h-80 w-80 rounded-full bg-[#00DDB2]/[0.035] blur-3xl" />
        </div>

        {/* Top brand header */}
        <div className="relative flex items-center justify-between pt-2">
          <div className="flex items-center gap-3">
            <div className="flex h-10 w-10 items-center justify-center rounded-xl border border-[#756BFF]/35 bg-gradient-to-br from-[#756BFF]/20 to-[#00DDB2]/10 shadow-sm shadow-[#756BFF]/15">
              <Logo className="h-5 w-5 text-[#B1ABFF]" />
            </div>
            <div>
              <span className="block text-lg font-bold tracking-tight text-[#F4F7FB] leading-none">DSO</span>
              <span className="block text-[10px] font-semibold tracking-wider uppercase text-[#94A3B8]/80 mt-1">
                Docker Secret Operator
              </span>
            </div>
          </div>
          <span className="hidden sm:inline-flex items-center gap-1.5 rounded-full border border-white/[0.08] bg-white/[0.03] px-3 py-1 font-mono text-[11px] text-[#94A3B8]/80">
            <span className="h-1.5 w-1.5 rounded-full bg-emerald-400" />
            v3.6
          </span>
        </div>

        {/* Center: Auth form card */}
        <div className="relative my-auto mx-auto w-full max-w-[440px] py-8">
          <div className="mb-6">
            <h1 className="text-2xl font-bold tracking-tight text-[#F4F7FB]">Sign in to DSO</h1>
            <p className="mt-1.5 text-sm text-[#94A3B8]">
              Enter operator credentials to access the control plane
            </p>
          </div>

          <Card className="border border-white/[0.08] bg-[#121216]/95 p-8 shadow-2xl backdrop-blur-md sm:p-9">
            {/* Session expired notice */}
            {expired && (
              <div
                role="alert"
                className="mb-5 flex items-start gap-2.5 rounded-lg border border-amber-500/25 bg-amber-500/10 px-4 py-3 text-xs text-amber-300"
              >
                <AlertCircle className="mt-0.5 h-4 w-4 flex-shrink-0 text-amber-400" />
                <span>Your session expired. Please sign in again.</span>
              </div>
            )}

            {/* Error notice */}
            {error && (
              <div
                role="alert"
                aria-live="assertive"
                className="mb-5 flex items-start gap-2.5 rounded-lg border border-rose-500/25 bg-rose-500/10 px-4 py-3 text-xs text-rose-300"
              >
                <AlertCircle className="mt-0.5 h-4 w-4 flex-shrink-0 text-rose-400" />
                <span>{error}</span>
              </div>
            )}

            <form onSubmit={handleSubmit} className="space-y-4">
              {/* Username field */}
              <div className="space-y-1.5">
                <label
                  htmlFor="username"
                  className="block text-xs font-medium text-[#94A3B8]"
                >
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
                  className="h-11 rounded-lg border-white/[0.12] bg-[#101013] px-4 text-sm text-[#F4F7FB] placeholder:text-[#94A3B8]/40 transition-colors focus:border-[#756BFF] focus:ring-2 focus:ring-[#756BFF]/30"
                />
              </div>

              {/* Password field */}
              <div className="space-y-1.5">
                <label
                  htmlFor="password"
                  className="block text-xs font-medium text-[#94A3B8]"
                >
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
                    className="h-11 rounded-lg border-white/[0.12] bg-[#101013] px-4 pr-11 text-sm text-[#F4F7FB] placeholder:text-[#94A3B8]/40 transition-colors focus:border-[#756BFF] focus:ring-2 focus:ring-[#756BFF]/30"
                  />
                  <button
                    type="button"
                    onClick={() => setShowPass((v) => !v)}
                    className="absolute right-3.5 top-1/2 -translate-y-1/2 text-[#94A3B8] transition-colors hover:text-[#F4F7FB]"
                    aria-label={showPass ? 'Hide password' : 'Show password'}
                    tabIndex={-1}
                  >
                    {showPass ? <EyeOff className="h-4 w-4" /> : <Eye className="h-4 w-4" />}
                  </button>
                </div>
              </div>

              {/* Primary Sign In Button */}
              <Button
                type="submit"
                disabled={loading || !username || !password}
                className="mt-3 h-11 w-full rounded-lg bg-gradient-to-r from-[#756BFF] via-[#657CFF] to-[#00DDB2] font-semibold text-[#08090D] text-sm shadow-md shadow-[#756BFF]/15 transition-all hover:brightness-110 hover:shadow-[#00DDB2]/15 active:scale-[0.99] disabled:opacity-50"
              >
                {loading ? (
                  <span className="flex items-center justify-center gap-2">
                    <svg className="h-4 w-4 animate-spin text-[#08090D]" viewBox="0 0 24 24" fill="none">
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

            {/* Subtle Security Badge */}
            <div className="mt-5 flex items-center justify-center gap-1.5 border-t border-white/[0.06] pt-4 text-[11px] font-mono text-[#94A3B8]/70">
              <ShieldCheck className="h-3.5 w-3.5 text-[#00DDB2]" />
              <span>HttpOnly session cookie</span>
            </div>
          </Card>

          <p className="mt-5 text-center text-xs text-[#94A3B8]/60">
            Need operator access? Contact your platform administrator.
          </p>
        </div>

        {/* Bottom copyright / identity */}
        <div className="relative flex items-center justify-between border-t border-white/[0.06] pt-4 font-mono text-[11px] text-[#94A3B8]/60">
          <span>Docker Secret Operator v3.6</span>
          <span className="flex items-center gap-1.5 text-emerald-400/90">
            <span className="h-1.5 w-1.5 rounded-full bg-emerald-400" />
            Protected Control Plane
          </span>
        </div>
      </div>

      {/* ── RIGHT PANEL: Product Identity & Security Architecture ───────── */}
      <div className="relative hidden flex-col justify-between overflow-hidden border-l border-white/[0.06] bg-[#0B0C10] p-10 lg:flex lg:p-14">
        {/* Subtle grid pattern background */}
        <div
          className="pointer-events-none absolute inset-0 opacity-[0.03]"
          style={{
            backgroundImage: `radial-gradient(circle at 1px 1px, #ffffff 1px, transparent 0)`,
            backgroundSize: '24px 24px',
          }}
        />

        {/* Header section (Primary Focal Point) */}
        <div className="relative z-10 max-w-xl">
          <div className="inline-flex items-center gap-2 rounded-full border border-[#756BFF]/30 bg-[#756BFF]/10 px-3.5 py-1 font-mono text-[11px] font-medium uppercase tracking-wider text-[#B1ABFF]">
            <span className="relative flex h-1.5 w-1.5">
              <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-[#756BFF] opacity-75" />
              <span className="relative inline-flex h-1.5 w-1.5 rounded-full bg-[#756BFF]" />
            </span>
            Docker Secrets Management
          </div>

          <h2 className="mt-6 max-w-2xl bg-gradient-to-r from-[#8B83FF] via-[#798CFF] to-[#00DDB2] bg-clip-text text-3xl font-bold leading-[1.15] tracking-tight text-transparent lg:text-4xl">
            Runtime Secret Delivery &amp; Automated Rotation for Docker
          </h2>
          <p className="mt-3 text-sm leading-relaxed text-[#94A3B8]">
            Reconcile configured secrets into Docker workloads and manage rotation without changing container images. Delivery behavior depends on each secret’s injection and rotation settings.
          </p>
        </div>

        {/* Center: Secret Delivery Architecture Diagram (Secondary Visual Anchor) */}
        <div className="relative z-10 my-4 rounded-xl border border-white/[0.06] bg-[#121216]/85 p-5 shadow-xl backdrop-blur-sm">
          <div className="mb-3.5 flex items-center justify-between border-b border-white/[0.05] pb-2.5">
            <span className="font-mono text-xs font-semibold text-[#F4F7FB] flex items-center gap-2">
              <Activity className="h-3.5 w-3.5 text-[#00DDB2]" />
              RUNTIME SECRET PIPELINE
            </span>
            <span className="rounded-full border border-emerald-500/20 bg-emerald-500/10 px-2 py-0.5 font-mono text-[10px] text-emerald-400">
              Architecture
            </span>
          </div>

          {/* Architecture Node Flow */}
          <div className="grid grid-cols-3 items-stretch gap-3 py-1">
            {/* Step 1: Upstream Provider Node */}
            <div className="flex flex-col items-center rounded-lg border border-white/[0.08] bg-white/[0.02] p-3.5 text-center">
              <div className="flex h-8 w-8 items-center justify-center rounded-lg border border-white/[0.1] bg-white/[0.04] text-muted-foreground shadow-xs">
                <Database className="h-4 w-4" />
              </div>
              <span className="mt-2 text-xs font-semibold text-[#F4F7FB]">Secret Source</span>
              <span className="mt-1 font-mono text-[11px] leading-relaxed text-[#94A3B8]">Configured source</span>
            </div>

            {/* Step 2: DSO Core Agent */}
            <div className="relative flex flex-col items-center rounded-lg border border-[#756BFF]/35 bg-[#756BFF]/[0.08] p-3.5 text-center shadow-md shadow-[#756BFF]/10">
              <div className="absolute -top-2 rounded bg-[#756BFF] px-1.5 py-0.2 font-mono text-[9px] font-bold text-white">
                CORE ENGINE
              </div>
              <div className="flex h-8 w-8 items-center justify-center rounded-lg border border-[#756BFF]/40 bg-[#756BFF]/15 text-[#B1ABFF]">
                <Lock className="h-4 w-4" />
              </div>
              <span className="mt-2 text-xs font-semibold text-[#F4F7FB]">DSO Agent</span>
              <span className="mt-1 font-mono text-[11px] leading-relaxed text-[#B1ABFF]">Runtime reconciler</span>
            </div>

            {/* Step 3: Workload Containers */}
            <div className="flex flex-col items-center rounded-lg border border-white/[0.08] bg-white/[0.02] p-3.5 text-center">
              <div className="flex h-8 w-8 items-center justify-center rounded-lg border border-white/[0.1] bg-white/[0.04] text-[#F4F7FB]">
                <Boxes className="h-4 w-4" />
              </div>
              <span className="mt-2 text-xs font-semibold text-[#F4F7FB]">Target Workloads</span>
              <span className="mt-1 font-mono text-[11px] leading-relaxed text-emerald-400">
                Configured delivery
              </span>
            </div>
          </div>

          {/* Flow Indicator Stream */}
          <div className="mt-3 rounded-lg border border-white/[0.04] bg-[#08090D]/80 px-3.5 py-2 font-mono text-[11px] text-[#94A3B8] flex items-center justify-between">
            <span className="flex items-center gap-2">
              <span className="h-2 w-2 rounded-full bg-[#00DDB2] animate-pulse" />
              Docker runtime
            </span>
              <span className="text-right text-[11px] text-[#94A3B8]/70">Local socket and Docker API</span>
          </div>
        </div>

        {/* 3 Real Product Capabilities (Tertiary Concise Cards) */}
        <div className="relative z-10 grid grid-cols-1 gap-3 sm:grid-cols-3">
          <div className="rounded-xl border border-white/[0.06] bg-[#121216]/80 p-4 backdrop-blur-sm">
            <div className="flex items-center justify-between">
              <span className="text-xs font-semibold text-[#F4F7FB]">Secret Injection</span>
              <span className="font-mono text-[11px] font-medium text-[#94A3B8]">Supported</span>
            </div>
            <p className="mt-2 text-xs leading-relaxed text-[#A9B5C6]">
              Deliver configured values to container environments or files through the Docker runtime.
            </p>
          </div>

          <div className="rounded-xl border border-white/[0.06] bg-[#121216]/80 p-4 backdrop-blur-sm">
            <div className="flex items-center justify-between">
              <span className="text-xs font-semibold text-[#F4F7FB]">Secret Rotation</span>
              <span className="font-mono text-[11px] font-medium text-[#94A3B8]">Configurable</span>
            </div>
            <p className="mt-2 text-xs leading-relaxed text-[#A9B5C6]">
              Rotation workflows can restart or signal workloads and verify health when checks are configured.
            </p>
          </div>

          <div className="rounded-xl border border-white/[0.06] bg-[#121216]/80 p-4 backdrop-blur-sm">
            <div className="flex items-center justify-between">
              <span className="text-xs font-semibold text-[#F4F7FB]">Operational Visibility</span>
              <span className="font-mono text-[11px] font-medium text-[#94A3B8]">Available</span>
            </div>
            <p className="mt-2 text-xs leading-relaxed text-[#A9B5C6]">
              View runtime events and logs exposed by the configured DSO agent.
            </p>
          </div>
        </div>

        {/* Footer */}
        <div className="relative z-10 flex items-center justify-between border-t border-white/[0.06] pt-4 font-mono text-[11px] text-[#94A3B8]/60">
          <span>Docker Secret Operator v3.6</span>
          <span className="flex items-center gap-1.5 text-emerald-400/90">
            <span className="h-1.5 w-1.5 rounded-full bg-emerald-400" />
            Self-hosted container secrets
          </span>
        </div>
      </div>
    </div>
  )
}
