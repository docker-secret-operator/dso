'use client'

import { useCallback, useEffect, useState } from 'react'
import { usePathname, useRouter } from 'next/navigation'
import { AuthProvider } from '@/contexts/AuthContext'
import { Button } from '@/components/ui/button'
import { checkSession } from '@/lib/api/auth'

// TODO(pass 2+ UI port): feature/web-ui's AuthGuard also wraps children in
// WebSocketProvider and renders SessionTimeoutWarning. Both are deferred --
// they belong to the dashboard UI porting pass, not the auth-plumbing pass.
// Re-add them here once contexts/websocket-context.tsx and
// components/session-timeout-warning.tsx are ported.

type GuardStatus = 'checking' | 'ready' | 'error'

export function AuthGuard({ children }: { children: React.ReactNode }) {
  const [status, setStatus] = useState<GuardStatus>('checking')
  const [attempt, setAttempt] = useState(0)
  const router = useRouter()
  const pathname = usePathname()
  const isLoginPage = pathname === '/login'

  useEffect(() => {
    let cancelled = false
    ;(async () => {
      // There is no client-visible token to inspect (the session lives in an
      // HttpOnly cookie), so auth state can only be learned by asking the
      // server via GET /api/auth/session.
      let authenticated: boolean
      try {
        authenticated = await checkSession()
      } catch {
        // UI-02: the server could not be reached or failed (network error,
        // timeout, 5xx). That says nothing about the session, so do NOT
        // redirect to /login -- show a retryable error instead.
        if (!cancelled) setStatus('error')
        return
      }
      if (cancelled) return

      if (!authenticated && !isLoginPage) {
        router.replace('/login')
        setStatus('ready')
        return
      }

      if (authenticated && isLoginPage) {
        router.replace('/dashboard')
        setStatus('ready')
        return
      }

      setStatus('ready')
    })()
    return () => {
      cancelled = true
    }
  }, [isLoginPage, router, attempt])

  const retry = useCallback(() => {
    setStatus('checking')
    setAttempt((n) => n + 1)
  }, [])

  if (status === 'checking') {
    // Blank dark screen while checking auth — avoids flash
    return <div className="min-h-screen bg-background" />
  }

  if (status === 'error') {
    return (
      <div className="flex min-h-screen items-center justify-center bg-background px-4">
        <div
          data-testid="session-check-error"
          role="alert"
          aria-live="assertive"
          className="w-full max-w-md rounded-lg border border-red-500/25 bg-red-500/10 px-4 py-3 text-sm text-red-400"
        >
          <p className="font-medium">Unable to verify your session</p>
          <p className="mt-0.5 flex items-center justify-between gap-3 text-red-400/80">
            <span>The DSO agent could not be reached or returned an error. You have not been logged out.</span>
            <Button
              variant="link"
              size="sm"
              onClick={retry}
              className="h-auto flex-shrink-0 p-0 text-red-300 hover:text-red-200"
            >
              Retry
            </Button>
          </p>
        </div>
      </div>
    )
  }

  if (isLoginPage) {
    // Login page renders its own full-screen layout
    return <>{children}</>
  }

  return <AuthProvider>{children}</AuthProvider>
}
