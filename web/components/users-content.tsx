'use client'

import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import { formatDistanceToNow } from 'date-fns'
import {
  ChevronDown,
  ChevronRight,
  Clock,
  KeyRound,
  LogOut,
  Monitor,
  ShieldCheck,
  Terminal,
  Timer,
  UsersRound,
} from 'lucide-react'

import { fetchOperatorIdentity, logout as apiLogout } from '@/lib/api/auth'
import { fetchSessions, revokeOtherSessions, revokeSession, type SessionInfo } from '@/lib/api/sessions'
import { fetchAuthPolicy, type AuthPolicy } from '@/lib/api/auth-policy'
import { fetchAuthActivity, type AuthActivity } from '@/lib/api/auth-activity'
import { describeClient } from '@/lib/user-agent'
import { formatDurationSeconds, formatRemaining } from '@/lib/duration'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { ConfirmDialog } from '@/components/confirm-dialog'
import { useToast } from '@/components/toast-provider'
import { PageContainer, PageHeader, RefreshControl } from '@/components/page-header'
import { cn } from '@/lib/utils'

/**
 * "Access & Authentication" console. DSO's webui has exactly one operator identity
 * (internal/webuiauth); nothing here implies multi-user accounts or roles. Every value
 * shown comes from the server (GET /api/sessions, /api/auth/policy, /api/auth/session,
 * the durable audit export) and a value the server did not supply is shown as
 * unavailable, never guessed. Session tokens and the API token are never present.
 */

type Dialog = { kind: 'one'; id: string } | { kind: 'others' } | { kind: 'current' } | null

const EVENT_LABELS: Record<string, string> = {
  auth_login: 'Sign-in',
  auth_logout: 'Sign-out',
  session_revoke: 'Session revoked',
  sessions_revoke_others: 'Other sessions revoked',
  emergency_access_removal: 'Emergency access removal',
}

function shortId(id: string) {
  return id.length > 14 ? `${id.slice(0, 9)}…${id.slice(-4)}` : id
}

function fmt(ts?: string) {
  if (!ts) return '—'
  const d = new Date(ts)
  return Number.isNaN(d.getTime()) ? '—' : d.toLocaleString()
}

function resultVariant(status: string): 'success' | 'warning' | 'destructive' | 'secondary' {
  if (status === 'success') return 'success'
  if (status === 'rate_limited') return 'warning'
  if (status === 'failure') return 'destructive'
  return 'secondary'
}

function Kpi({ icon: Icon, label, value, sub }: { icon: typeof Monitor; label: string; value: string; sub?: string }) {
  return (
    <Card className="p-4">
      <div className="flex items-center justify-between">
        <span className="text-[11px] font-semibold uppercase tracking-wider text-muted-foreground">{label}</span>
        <Icon className="h-4 w-4 text-primary" aria-hidden="true" />
      </div>
      <p className="mt-2 truncate text-xl font-bold tracking-tight text-foreground">{value}</p>
      {sub && <p className="mt-0.5 truncate text-xs text-muted-foreground">{sub}</p>}
    </Card>
  )
}

function Row({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="flex items-start justify-between gap-4 py-2 text-sm">
      <span className="text-muted-foreground">{label}</span>
      <span className="text-right font-medium text-foreground">{children}</span>
    </div>
  )
}

export function UsersContent() {
  const [username, setUsername] = useState<string | null>(null)
  const [sessions, setSessions] = useState<SessionInfo[]>([])
  const [policy, setPolicy] = useState<AuthPolicy | null>(null)
  const [activity, setActivity] = useState<AuthActivity | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [revoking, setRevoking] = useState(false)
  const [dialog, setDialog] = useState<Dialog>(null)
  const [expanded, setExpanded] = useState<Set<string>>(new Set())
  const [lastUpdated, setLastUpdated] = useState<Date | null>(null)
  // server clock = Date.now() + offset; countdowns use the server's time, not the browser's
  const [offsetMs, setOffsetMs] = useState(0)
  const [, setTick] = useState(0)
  const toast = useToast()
  const mounted = useRef(true)

  const load = useCallback(async () => {
    setLoading(true)
    setError(null)
    try {
      const [identity, sessionList, pol, act] = await Promise.all([
        fetchOperatorIdentity(),
        fetchSessions(),
        fetchAuthPolicy().catch(() => null),
        fetchAuthActivity().catch(() => ({ events: [], error: 'The audit trail could not be read.' }) as AuthActivity),
      ])
      if (!mounted.current) return
      setUsername(identity?.username ?? null)
      setSessions(sessionList)
      setPolicy(pol)
      setActivity(act)
      setOffsetMs(pol ? new Date(pol.server_time).getTime() - Date.now() : 0)
      setLastUpdated(new Date())
    } catch (err) {
      if (mounted.current) setError(err instanceof Error ? err.message : 'Failed to load access information')
    } finally {
      if (mounted.current) setLoading(false)
    }
  }, [])

  useEffect(() => {
    mounted.current = true
    load()
    const t = setInterval(() => setTick((n) => n + 1), 10_000)
    return () => {
      mounted.current = false
      clearInterval(t)
    }
  }, [load])

  const serverNow = Date.now() + offsetMs
  const current = sessions.find((s) => s.current)
  const others = useMemo(() => sessions.filter((s) => !s.current), [sessions])
  const w = policy?.webui

  function remaining(ts?: string) {
    if (!ts) return null
    const t = new Date(ts).getTime()
    return Number.isNaN(t) ? null : formatRemaining(t - serverNow)
  }

  function toggle(id: string) {
    setExpanded((prev) => {
      const next = new Set(prev)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })
  }

  async function handleRevokeOne(id: string) {
    setRevoking(true)
    setDialog(null)
    try {
      await revokeSession(id)
      toast.success('Session signed out')
    } catch (err) {
      toast.error('Failed to sign out session', err instanceof Error ? err.message : undefined)
    } finally {
      setRevoking(false)
      await load()
    }
  }

  async function handleRevokeOthers() {
    setRevoking(true)
    setDialog(null)
    try {
      const result = await revokeOtherSessions()
      toast.success(
        result.revoked > 0 ? 'Other sessions signed out' : 'No other sessions to sign out',
        result.revoked > 0 ? `${result.revoked} session(s) revoked.` : undefined
      )
      await load()
    } catch (err) {
      toast.error('Failed to sign out other sessions', err instanceof Error ? err.message : undefined)
    } finally {
      setRevoking(false)
    }
  }

  async function handleSignOutCurrent() {
    setRevoking(true)
    try {
      await apiLogout()
    } catch {
      /* the redirect below is what ends the visit; the cookie is HttpOnly */
    } finally {
      window.location.href = '/login'
    }
  }

  return (
    <PageContainer>
      <PageHeader
        title="Access & Authentication"
        description="One operator identity, authenticated by a server-side session cookie. No multi-user accounts or roles."
        actions={<RefreshControl lastUpdated={lastUpdated} loading={loading} onRefresh={load} />}
      />

      {loading && !lastUpdated && (
        <div className="space-y-4" aria-busy="true" data-testid="users-loading">
          <span className="sr-only">Loading access information</span>
          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-5">
            {Array.from({ length: 5 }).map((_, i) => (
              <Skeleton key={i} className="h-24 w-full" />
            ))}
          </div>
          <Skeleton className="h-48 w-full" />
        </div>
      )}

      {!loading && error && (
        <div role="alert" className="rounded-lg border border-red-500/25 bg-red-500/10 px-4 py-3 text-sm text-red-400">
          {error}
        </div>
      )}

      {lastUpdated && !error && (
        <>
          {/* ── Access overview ─────────────────────────────────────────── */}
          <section aria-label="Access overview" className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-5">
            <Kpi icon={ShieldCheck} label="Authentication" value="Enabled" sub={username ? `Operator: ${username}` : 'Single operator'} />
            <Kpi
              icon={UsersRound}
              label="Active sessions"
              value={w ? `${w.active_sessions} / ${w.session_capacity}` : String(sessions.length)}
              sub={w ? 'Oldest is evicted at capacity' : 'Capacity not reported'}
            />
            <Kpi
              icon={Monitor}
              label="This session"
              value={current ? shortId(current.id) : 'Not listed'}
              sub={current ? `Idle expiry in ${remaining(current.idle_expires_at) ?? 'unknown'}` : 'Signed in with an API token'}
            />
            <Kpi icon={Timer} label="Idle timeout" value={w ? formatDurationSeconds(w.idle_timeout_seconds) : 'Unavailable'} sub="Extended by activity" />
            <Kpi
              icon={Clock}
              label="Absolute lifetime"
              value={w ? formatDurationSeconds(w.max_lifetime_seconds) : 'Unavailable'}
              sub="Not extended by activity"
            />
          </section>

          {!policy && (
            <p role="status" className="rounded-lg border border-amber-500/25 bg-amber-500/10 px-4 py-2.5 text-xs text-amber-400">
              The server did not report its authentication policy, so timeouts, capacity and cookie settings are shown as unavailable.
            </p>
          )}

          {/* ── Authentication architecture ─────────────────────────────── */}
          <section aria-label="Authentication methods" className="grid grid-cols-1 gap-4 lg:grid-cols-2">
            <Card>
              <CardHeader>
                <CardTitle className="flex items-center gap-2 text-base">
                  <ShieldCheck className="h-4 w-4 text-primary" aria-hidden="true" />
                  WebUI authentication
                </CardTitle>
              </CardHeader>
              <CardContent className="divide-y divide-border/60 pt-0">
                <Row label="Method">Session cookie</Row>
                <Row label="Cookie">{w ? <code className="font-mono text-xs">{w.cookie_name}</code> : 'Unavailable'}</Row>
                <Row label="HttpOnly">{w ? (w.cookie_http_only ? 'Yes' : 'No') : 'Unavailable'}</Row>
                <Row label="SameSite">{w ? w.cookie_same_site : 'Unavailable'}</Row>
                <Row label="Secure">
                  {w ? (
                    w.cookie_secure ? (
                      'Yes'
                    ) : (
                      <span className="text-amber-400">No: the cookie is not marked Secure on this server</span>
                    )
                  ) : (
                    'Unavailable'
                  )}
                </Row>
                <Row label="Idle timeout">{w ? formatDurationSeconds(w.idle_timeout_seconds) : 'Unavailable'}</Row>
                <Row label="Absolute lifetime">{w ? formatDurationSeconds(w.max_lifetime_seconds) : 'Unavailable'}</Row>
              </CardContent>
            </Card>

            <Card>
              <CardHeader>
                <CardTitle className="flex items-center gap-2 text-base">
                  <Terminal className="h-4 w-4 text-primary" aria-hidden="true" />
                  CLI / API authentication
                </CardTitle>
              </CardHeader>
              <CardContent className="divide-y divide-border/60 pt-0">
                <Row label="Method">Bearer token (DSO_AUTH_TOKEN)</Row>
                <Row label="Status">
                  {policy ? (
                    policy.api.token_configured ? (
                      <Badge variant="success">Configured</Badge>
                    ) : (
                      <Badge variant="secondary">Not configured</Badge>
                    )
                  ) : (
                    'Unavailable'
                  )}
                </Row>
                <Row label="Fingerprint">
                  {policy?.api.token_fingerprint ? (
                    <code className="font-mono text-xs" data-testid="token-fingerprint">
                      {policy.api.token_fingerprint}
                    </code>
                  ) : (
                    '—'
                  )}
                </Row>
                <p className="pt-3 text-xs leading-relaxed text-muted-foreground">
                  The token authenticates scripts and the CLI against the API. It is separate from browser sessions: signing a session
                  out does not affect it, and it is never displayed here. The fingerprint is a one-way identifier, the same one the audit
                  log records for bearer requests.
                </p>
              </CardContent>
            </Card>
          </section>

          {/* ── Active sessions ─────────────────────────────────────────── */}
          <Card>
            <CardHeader className="flex flex-col gap-3 space-y-0 sm:flex-row sm:items-center sm:justify-between">
              <CardTitle className="flex items-center gap-2 text-base">
                <Monitor className="h-4 w-4 text-primary" aria-hidden="true" />
                Active sessions
                <Badge variant="secondary">{sessions.length}</Badge>
              </CardTitle>
              <div className="flex flex-wrap gap-2">
                <Button
                  size="sm"
                  variant="outline"
                  disabled={revoking || others.length === 0}
                  onClick={() => setDialog({ kind: 'others' })}
                  data-testid="revoke-others-button"
                >
                  <LogOut className="mr-1.5 h-3.5 w-3.5" />
                  Sign out other sessions
                </Button>
                <Button size="sm" variant="outline" disabled={revoking} onClick={() => setDialog({ kind: 'current' })} data-testid="signout-current-button">
                  <LogOut className="mr-1.5 h-3.5 w-3.5" />
                  Sign out this session
                </Button>
              </div>
            </CardHeader>
            <CardContent className="divide-y divide-border p-0">
              {sessions.length === 0 && <p className="px-6 py-6 text-center text-sm text-muted-foreground">No active sessions.</p>}
              {sessions.map((sess) => {
                const open = expanded.has(sess.id)
                const client = describeClient(sess.user_agent)
                const idle = remaining(sess.idle_expires_at)
                const abs = remaining(sess.absolute_expires_at)
                return (
                  <div key={sess.id} data-testid={`session-${sess.id}`} className="px-4 py-3 sm:px-6">
                    <div className="flex flex-col gap-3 lg:flex-row lg:items-center lg:justify-between">
                      <div className="flex min-w-0 items-start gap-2">
                        <button
                          type="button"
                          onClick={() => toggle(sess.id)}
                          aria-expanded={open}
                          aria-label={`${open ? 'Hide' : 'Show'} details for session ${shortId(sess.id)}`}
                          className="mt-0.5 rounded p-0.5 text-muted-foreground hover:text-foreground"
                        >
                          {open ? <ChevronDown className="h-4 w-4" /> : <ChevronRight className="h-4 w-4" />}
                        </button>
                        <div className="min-w-0">
                          <p className="flex flex-wrap items-center gap-2 text-sm text-foreground">
                            <span className="font-mono">{shortId(sess.id)}</span>
                            {sess.current && <Badge variant="success">This session</Badge>}
                            {sess.status === 'expired' && <Badge variant="warning">Expired</Badge>}
                          </p>
                          <p className="truncate text-xs text-muted-foreground">
                            {client ?? 'Browser not reported'} · {sess.client_ip ?? 'address not recorded'}
                          </p>
                        </div>
                      </div>
                      <dl className="grid grid-cols-2 gap-x-6 gap-y-1 text-xs sm:grid-cols-4 lg:flex-1 lg:max-w-xl">
                        <div>
                          <dt className="text-muted-foreground">Last activity</dt>
                          <dd className="text-foreground">{formatDistanceToNow(new Date(sess.last_seen_at), { addSuffix: true })}</dd>
                        </div>
                        <div>
                          <dt className="text-muted-foreground">Idle expires</dt>
                          <dd className="text-foreground">{idle ?? 'Unavailable'}</dd>
                        </div>
                        <div>
                          <dt className="text-muted-foreground">Absolute expires</dt>
                          <dd className="text-foreground">{sess.absolute_expires_at ? (abs ?? 'Unavailable') : policy ? 'No limit' : 'Unavailable'}</dd>
                        </div>
                        <div>
                          <dt className="text-muted-foreground">Created</dt>
                          <dd className="text-foreground">{formatDistanceToNow(new Date(sess.created_at), { addSuffix: true })}</dd>
                        </div>
                      </dl>
                      <div className="lg:w-24 lg:text-right">
                        {!sess.current && (
                          <Button size="sm" variant="outline" disabled={revoking} onClick={() => setDialog({ kind: 'one', id: sess.id })} data-testid={`revoke-button-${sess.id}`}>
                            Sign out
                          </Button>
                        )}
                      </div>
                    </div>
                    {open && (
                      <dl className="mt-3 grid grid-cols-1 gap-x-8 gap-y-2 rounded-lg border border-border/60 bg-secondary/30 p-3 text-xs sm:grid-cols-2" data-testid={`details-${sess.id}`}>
                        <div>
                          <dt className="text-muted-foreground">Session identifier</dt>
                          <dd className="break-all font-mono text-foreground">{sess.id}</dd>
                        </div>
                        <div>
                          <dt className="text-muted-foreground">Client address</dt>
                          <dd className="font-mono text-foreground">{sess.client_ip ?? 'Not recorded'}</dd>
                        </div>
                        <div className="sm:col-span-2">
                          <dt className="text-muted-foreground">Reported User-Agent</dt>
                          <dd className="break-all font-mono text-foreground">{sess.user_agent ?? 'Not reported'}</dd>
                        </div>
                        <div>
                          <dt className="text-muted-foreground">Created</dt>
                          <dd className="text-foreground">{fmt(sess.created_at)}</dd>
                        </div>
                        <div>
                          <dt className="text-muted-foreground">Last activity</dt>
                          <dd className="text-foreground">{fmt(sess.last_seen_at)}</dd>
                        </div>
                        <div>
                          <dt className="text-muted-foreground">Idle expiry</dt>
                          <dd className="text-foreground">{fmt(sess.idle_expires_at)}</dd>
                        </div>
                        <div>
                          <dt className="text-muted-foreground">Absolute expiry</dt>
                          <dd className="text-foreground">{sess.absolute_expires_at ? fmt(sess.absolute_expires_at) : policy ? 'No limit' : 'Unavailable'}</dd>
                        </div>
                        <p className="text-muted-foreground sm:col-span-2">
                          Browser and address are what the client reported at sign-in. They are not a verified device identity.
                        </p>
                      </dl>
                    )}
                  </div>
                )
              })}
            </CardContent>
          </Card>

          {/* ── Activity and security configuration ─────────────────────── */}
          <section aria-label="Activity and security" className="grid grid-cols-1 gap-4 xl:grid-cols-3">
            <Card className="xl:col-span-2">
              <CardHeader>
                <CardTitle className="flex items-center gap-2 text-base">
                  <KeyRound className="h-4 w-4 text-primary" aria-hidden="true" />
                  Authentication activity
                </CardTitle>
              </CardHeader>
              <CardContent className="pt-0">
                {activity?.error && (
                  <p role="status" className="rounded-lg border border-amber-500/25 bg-amber-500/10 px-3 py-2 text-xs text-amber-400">
                    {activity.error}
                  </p>
                )}
                {!activity?.error && activity && activity.events.length === 0 && (
                  <p className="py-4 text-center text-sm text-muted-foreground">No authentication events have been recorded yet.</p>
                )}
                {activity && activity.events.length > 0 && (
                  <ul className="divide-y divide-border/60" data-testid="auth-activity">
                    {activity.events.map((ev) => (
                      <li key={ev.seq} className="flex flex-wrap items-center justify-between gap-2 py-2.5 text-sm">
                        <div className="min-w-0">
                          <p className="font-medium text-foreground">{EVENT_LABELS[ev.event] ?? ev.event}</p>
                          <p className="truncate text-xs text-muted-foreground">
                            {fmt(ev.time)} · {ev.actor}
                          </p>
                        </div>
                        <Badge variant={resultVariant(ev.status)}>{ev.status.replace('_', ' ')}</Badge>
                      </li>
                    ))}
                  </ul>
                )}
                <p className="mt-3 text-xs text-muted-foreground">
                  From the durable audit trail. Events do not record which session they concern, and session expiry is not an audited event.
                </p>
              </CardContent>
            </Card>

            <Card>
              <CardHeader>
                <CardTitle className="flex items-center gap-2 text-base">
                  <ShieldCheck className="h-4 w-4 text-primary" aria-hidden="true" />
                  Security configuration
                </CardTitle>
              </CardHeader>
              <CardContent className="divide-y divide-border/60 pt-0">
                <Row label="Login protection">
                  {w ? `${w.login_max_failures} failed attempts per ${formatDurationSeconds(w.login_window_seconds)}, per client` : 'Unavailable'}
                </Row>
                <Row label="Session capacity">{w ? `${w.session_capacity} (oldest evicted)` : 'Unavailable'}</Row>
                <Row label="Session storage">In server memory; cleared on restart</Row>
                <Row label="Cookie flags">{w ? `HttpOnly, SameSite=${w.cookie_same_site}${w.cookie_secure ? ', Secure' : ''}` : 'Unavailable'}</Row>
              </CardContent>
            </Card>
          </section>
        </>
      )}

      {dialog?.kind === 'one' && (
        <ConfirmDialog
          title="Sign out this session?"
          description={`Session ${shortId(dialog.id)} will be signed out immediately and must sign in again.`}
          confirmLabel="Sign out session"
          busy={revoking}
          confirmTestId={`revoke-confirm-${dialog.id}`}
          onConfirm={() => handleRevokeOne(dialog.id)}
          onCancel={() => setDialog(null)}
        />
      )}
      {dialog?.kind === 'others' && (
        <ConfirmDialog
          title="Sign out all other sessions?"
          description={`${others.length} other session${others.length === 1 ? '' : 's'} will be signed out. Your current session stays signed in.`}
          confirmLabel="Sign out others"
          busy={revoking}
          confirmTestId="revoke-others-confirm"
          onConfirm={handleRevokeOthers}
          onCancel={() => setDialog(null)}
        />
      )}
      {dialog?.kind === 'current' && (
        <ConfirmDialog
          title="Sign out of this session?"
          description="You will be returned to the sign-in page. Other sessions are not affected."
          confirmLabel="Sign out"
          busy={revoking}
          confirmTestId="signout-current-confirm"
          onConfirm={handleSignOutCurrent}
          onCancel={() => setDialog(null)}
        />
      )}
      <span className={cn('sr-only')} aria-live="polite">
        {revoking ? 'Working' : ''}
      </span>
    </PageContainer>
  )
}
