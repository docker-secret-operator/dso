'use client'

import { useEffect, useState, useCallback, useRef } from 'react'
import {
  ShieldCheck,
  ShieldAlert,
  KeyRound,
  Radio,
  Bell,
  Boxes,
  RefreshCcw,
  AlertTriangle,
  ArrowRight,
  type LucideIcon,
} from 'lucide-react'
import { fetchHealth, fetchSecrets, fetchDiscovery, type SecretSummary, type SecretsResponse, type DiscoveryResponse } from '@/lib/api/dashboard'
import { fetchEvents } from '@/lib/api/events'
import { fetchAnalytics, type AnalyticsResponse } from '@/lib/api/analytics'
import type { Event } from '@/hooks/useWebSocket'
import { AuthenticationError } from '@/lib/errors'
import { useAuth } from '@/contexts/AuthContext'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { Table, TableHeader, TableBody, TableRow, TableHead, TableCell } from '@/components/ui/table'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { StatusBadge } from '@/components/ui/status-badge'
import { cn } from '@/lib/utils'
import { formatDistanceToNow } from 'date-fns'
import Link from 'next/link'

interface CoreState {
  loading: boolean
  error: string | null
  healthUp: boolean | null
  secrets: SecretsResponse | null
  discovery: DiscoveryResponse | null
}

const initialCoreState: CoreState = {
  loading: true,
  error: null,
  healthUp: null,
  secrets: null,
  discovery: null,
}

interface AnalyticsState {
  loading: boolean
  error: string | null
  data: AnalyticsResponse | null
}

const initialAnalyticsState: AnalyticsState = { loading: true, error: null, data: null }

/** One merged, chronologically-sortable row built from analytics'
 * recent_activity arrays -- each array tells us which bucket (and therefore
 * tone/label) an Event belongs to; nothing here is inferred or fabricated. */
interface RotationActivityRow {
  event: Event
  label: string
  tone: 'success' | 'destructive'
}

function buildRotationActivity(data: AnalyticsResponse | null): RotationActivityRow[] {
  if (!data) return []
  const rows: RotationActivityRow[] = [
    ...data.recent_activity.successful_rotations.map((event) => ({ event, label: 'Rotation succeeded', tone: 'success' as const })),
    ...data.recent_activity.failed_rotations.map((event) => ({ event, label: 'Rotation failed', tone: 'destructive' as const })),
    ...data.recent_activity.injection_failures.map((event) => ({ event, label: 'Injection failed', tone: 'destructive' as const })),
  ]
  return rows
    .sort((a, b) => new Date(b.event.timestamp).getTime() - new Date(a.event.timestamp).getTime())
    .slice(0, 6)
}

/**
 * Real, honest dashboard content. Wired to every source the backend
 * actually provides for an overview: GET /health, GET /api/secrets,
 * GET /api/discovery, GET /api/analytics, GET /api/events. No
 * forecast/correlation/autonomy/scheduler/graph/plugins/policy/insights
 * data exists server-side, so no cards for any of that appear here.
 *
 * /api/analytics is fetched independently of the core Promise.all (health +
 * secrets + discovery): analytics is a richer, secondary view built from the
 * same underlying state, and a slow/failed analytics call must never blank
 * the primary agent-status/secrets-count/webhook cards that already render
 * from the core fetch. Same best-effort convention as the events feed below.
 */
export function DashboardContent() {
  const [core, setCore] = useState<CoreState>(initialCoreState)
  const [analytics, setAnalytics] = useState<AnalyticsState>(initialAnalyticsState)
  const [events, setEvents] = useState<Event[]>([])
  const [refreshing, setRefreshing] = useState(false)
  const [lastUpdated, setLastUpdated] = useState<Date | null>(null)
  const { logout } = useAuth()
  const redirectingRef = useRef(false)

  const loadCore = useCallback(async () => {
    setCore((s) => ({ ...s, loading: true, error: null }))
    try {
      const [health, secrets, discovery] = await Promise.all([
        fetchHealth(),
        fetchSecrets(),
        fetchDiscovery(),
      ])
      setCore({
        loading: false,
        error: null,
        healthUp: health.status === 'up',
        secrets,
        discovery,
      })
      setLastUpdated(new Date())
    } catch (err) {
      if (err instanceof AuthenticationError) {
        if (!redirectingRef.current) {
          redirectingRef.current = true
          void logout()
        }
        return
      }
      setCore((s) => ({
        ...s,
        loading: false,
        error: err instanceof Error ? err.message : 'Failed to load dashboard data',
      }))
    }
  }, [logout])

  const loadAnalytics = useCallback(async () => {
    setAnalytics((s) => ({ ...s, loading: true, error: null }))
    try {
      const data = await fetchAnalytics()
      setAnalytics({ loading: false, error: null, data })
    } catch (err) {
      if (err instanceof AuthenticationError) {
        return
      }
      setAnalytics({
        loading: false,
        error: err instanceof Error ? err.message : 'Failed to load runtime analytics',
        data: null,
      })
    }
  }, [])

  const handleRefresh = useCallback(async () => {
    setRefreshing(true)
    await Promise.allSettled([loadCore(), loadAnalytics()])
    setRefreshing(false)
  }, [loadCore, loadAnalytics])

  useEffect(() => {
    loadCore()
  }, [loadCore])

  useEffect(() => {
    loadAnalytics()
  }, [loadAnalytics])

  useEffect(() => {
    let cancelled = false
    fetchEvents(6)
      .then((ev) => {
        if (!cancelled) setEvents(ev)
      })
      .catch(() => {
        // Best-effort widget -- leave events empty on failure rather than
        // surfacing an error the operator can't act on.
      })
    return () => {
      cancelled = true
    }
  }, [])

  const rotationActivity = buildRotationActivity(analytics.data)
  const degradedServices = analytics.data?.degraded_services ?? []
  const previewSecrets: SecretSummary[] = core.secrets?.active_secrets.slice(0, 5) ?? []

  return (
    <div className="w-full max-w-[1440px] mx-auto px-6 lg:px-8 py-6 space-y-6">
      <header className="space-y-4 border-b border-border/70 pb-5">
        <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
          <div>
            <div className="flex items-center gap-2.5">
              <h1 className="text-2xl font-bold tracking-tight text-foreground">DSO Dashboard</h1>
              <span className="rounded-md border border-primary/25 bg-primary/10 px-2 py-0.5 text-[11px] font-mono font-medium text-primary">
                Control Plane
              </span>
            </div>
            <p className="mt-1 text-xs sm:text-sm text-muted-foreground">
              Docker Secret Operator — runtime secret operations, container injection status, and rotation health.
            </p>
          </div>

          <div className="flex flex-wrap items-center gap-3">
            <div className="text-xs font-mono text-muted-foreground/70">
              {lastUpdated ? `Updated ${formatDistanceToNow(lastUpdated, { addSuffix: true })}` : 'Live'}
            </div>
            <Button
              variant="outline"
              size="sm"
              onClick={handleRefresh}
              disabled={refreshing || core.loading}
              className="h-8 gap-1.5 text-xs font-medium text-muted-foreground hover:text-foreground"
            >
              <RefreshCcw className={cn('h-3.5 w-3.5', refreshing && 'animate-spin')} />
              <span>Refresh</span>
            </Button>
          </div>
        </div>

        {/* Second row: Agent and Webhook status pills */}
        <div className="flex flex-wrap items-center gap-2.5 pt-0.5">
          <StatusPill
            icon={core.healthUp ? ShieldCheck : ShieldAlert}
            label="Agent"
            value={core.healthUp ? 'Up' : 'Down'}
            tone={core.healthUp ? 'success' : 'destructive'}
          />
          <StatusPill
            icon={Radio}
            label="Webhook"
            value={core.discovery?.webhook_enabled ? 'Enabled' : 'Disabled'}
            tone={core.discovery?.webhook_enabled ? 'success' : 'neutral'}
          />
        </div>
      </header>

      {core.loading && (
        <div data-testid="dashboard-loading" aria-busy="true" className="space-y-5">
          <span className="sr-only">Loading dashboard</span>
          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-5">
            {Array.from({ length: 5 }).map((_, i) => (
              <Card key={i}>
                <CardHeader className="flex-row items-center gap-2 space-y-0 p-4 pb-2">
                  <Skeleton className="h-4 w-4 rounded-full" />
                  <Skeleton className="h-3.5 w-16" />
                </CardHeader>
                <CardContent className="p-4 pt-1">
                  <Skeleton className="h-8 w-12" />
                </CardContent>
              </Card>
            ))}
          </div>
          <Card>
            <CardHeader className="flex-row items-center gap-2 space-y-0 p-4 pb-2">
              <Skeleton className="h-4 w-4 rounded-full" />
              <Skeleton className="h-4 w-20" />
            </CardHeader>
            <CardContent className="space-y-2 p-4 pt-0">
              {Array.from({ length: 4 }).map((_, i) => (
                <Skeleton key={i} className="h-8 w-full" />
              ))}
            </CardContent>
          </Card>
        </div>
      )}

      {!core.loading && core.error && (
        <div
          data-testid="dashboard-error"
          role="alert"
          aria-live="assertive"
          className="flex items-center justify-between rounded-lg border border-red-500/25 bg-red-500/10 px-4 py-3 text-sm text-red-400"
        >
          <span>{core.error}</span>
          <Button variant="link" size="sm" onClick={loadCore} className="h-auto p-0 text-red-300 hover:text-red-200">
            Retry
          </Button>
        </div>
      )}

      {!core.loading && !core.error && (
        <div data-testid="dashboard-content" className="flex flex-col gap-4">
          {/* Operational summary -- from /api/analytics */}
          {analytics.loading ? (
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-5" data-testid="analytics-loading">
              {Array.from({ length: 5 }).map((_, i) => (
                <Card key={i}>
                  <CardHeader className="flex-row items-center gap-2 space-y-0 p-4 pb-2">
                    <Skeleton className="h-4 w-4 rounded-full" />
                    <Skeleton className="h-3.5 w-16" />
                  </CardHeader>
                  <CardContent className="p-4 pt-1">
                    <Skeleton className="h-8 w-12" />
                  </CardContent>
                </Card>
              ))}
            </div>
          ) : analytics.error ? (
            <div
              data-testid="analytics-error"
              role="alert"
              className="rounded-lg border border-amber-500/25 bg-amber-500/10 px-4 py-3 text-sm text-amber-400"
            >
              <p className="font-medium">Unable to load runtime analytics</p>
              <p className="mt-0.5 text-amber-400/80">
                DSO could not retrieve analytics from the running agent. Check agent connectivity or run{' '}
                <code className="rounded bg-black/20 px-1 py-0.5 font-mono text-xs">docker dso doctor</code>.
              </p>
            </div>
          ) : (
            <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-5" data-testid="analytics-summary">
              <StatCard
                icon={KeyRound}
                label="Managed Secrets"
                value={analytics.data?.current.managed_secrets}
                description={analytics.data?.current.managed_secrets === 0 ? '0 active definitions' : 'Active secret definitions'}
              />
              <StatCard
                icon={Boxes}
                label="Containers"
                value={analytics.data?.current.containers_targeted}
                description={analytics.data?.current.containers_targeted === 0 ? '0 workloads connected' : 'Injected container targets'}
              />
              <StatCard
                icon={RefreshCcw}
                label="Rotations OK"
                value={analytics.data?.since_restart.rotation_success_total}
                tone={
                  analytics.data && analytics.data.since_restart.rotation_success_total > 0
                    ? 'success'
                    : undefined
                }
                hint="since restart"
                description={
                  analytics.data && analytics.data.since_restart.rotation_success_total > 0
                    ? 'Zero-downtime rotations'
                    : '0 rotations completed'
                }
              />
              <StatCard
                icon={AlertTriangle}
                label="Rotations Failed"
                value={analytics.data?.since_restart.rotation_failure_total}
                tone={
                  analytics.data && analytics.data.since_restart.rotation_failure_total > 0
                    ? 'destructive'
                    : undefined
                }
                hint="since restart"
                description={
                  analytics.data && analytics.data.since_restart.rotation_failure_total > 0
                    ? 'Requires operator review'
                    : '0 failures recorded'
                }
              />
              <StatCard
                icon={ShieldAlert}
                label="Degraded"
                value={analytics.data?.current.degraded}
                tone={analytics.data && (analytics.data.current.degraded ?? 0) > 0 ? 'warning' : undefined}
                description={
                  analytics.data && (analytics.data.current.degraded ?? 0) > 0
                    ? 'Service attention required'
                    : '0 degraded services'
                }
              />
            </div>
          )}

            {/* Attention -- only rendered when there is something real to
                show. No "0 degraded services" card. */}
            {degradedServices.length > 0 && (
              <Card data-testid="dashboard-degraded" className="border-amber-500/25">
                <CardHeader className="flex-row items-center gap-2 space-y-0 p-4 pb-2">
                  <AlertTriangle className="h-4 w-4 text-amber-400" />
                  <CardTitle className="text-xs font-medium text-muted-foreground">
                    Attention required — {degradedServices.length} degraded
                  </CardTitle>
                </CardHeader>
                <CardContent className="p-4 pt-0">
                  <ul className="divide-y divide-border">
                    {degradedServices.map((d) => (
                      <li key={d.service} className="flex items-center justify-between gap-3 py-2 text-sm">
                        <span className="font-mono text-foreground">{d.service}</span>
                        <span className="text-xs text-muted-foreground">{d.reason}</span>
                      </li>
                    ))}
                  </ul>
                </CardContent>
              </Card>
            )}

            {/* Secrets preview -- primary resource, placed above secondary event streams */}
            <Card data-testid="dashboard-secrets-card">
              <CardHeader className="flex-row items-center justify-between space-y-0 p-4 pb-2">
                <span className="flex items-center gap-2">
                  <KeyRound className="h-4 w-4 text-primary" />
                  <CardTitle className="text-xs font-semibold text-muted-foreground uppercase tracking-wider">
                    {core.secrets?.total_count ?? 0} managed secret{core.secrets?.total_count === 1 ? '' : 's'}
                  </CardTitle>
                </span>
                {core.secrets && core.secrets.total_count > 0 && (
                  <Link
                    href="/secrets"
                    className="flex items-center gap-1 text-xs font-medium text-primary hover:underline"
                  >
                    View all <ArrowRight className="h-3 w-3" />
                  </Link>
                )}
              </CardHeader>
              <CardContent className="p-4 pt-0">
                {!core.secrets || core.secrets.active_secrets.length === 0 ? (
                  <EmptyState
                    data-testid="dashboard-secrets-empty"
                    icon={KeyRound}
                    title="No managed secrets yet"
                    description="DSO has not loaded any managed secrets from the current Docker Compose configuration."
                    nextStep="Review your compose file and verify that secrets: definitions match your configuration."
                    nextStepIcon={KeyRound}
                    compact
                    action={
                      <Link
                        href="/configuration"
                        className="inline-flex items-center gap-1.5 whitespace-nowrap rounded-lg border border-border/80 bg-secondary/60 px-3 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-secondary hover:border-border"
                      >
                        Inspect Configuration <ArrowRight className="h-3 w-3" />
                      </Link>
                    }
                  />
                ) : (
                  <Table aria-label="Managed secrets">
                    <caption className="sr-only">Managed secrets</caption>
                    <TableHeader>
                      <TableRow>
                        <TableHead>Name</TableHead>
                        <TableHead>Provider</TableHead>
                        <TableHead>Status</TableHead>
                        <TableHead>Injection</TableHead>
                        <TableHead>Rotation</TableHead>
                      </TableRow>
                    </TableHeader>
                    <TableBody>
                      {previewSecrets.map((sec) => (
                        <TableRow key={`${sec.provider}:${sec.name}`}>
                          <TableCell>{sec.name}</TableCell>
                          <TableCell className="text-muted-foreground">{sec.provider}</TableCell>
                          <TableCell>
                            <StatusBadge status={sec.status} />
                          </TableCell>
                          <TableCell className="text-muted-foreground">{sec.injection_type}</TableCell>
                          <TableCell className="text-muted-foreground">
                            {sec.rotation_enabled ? 'on' : 'off'}
                          </TableCell>
                        </TableRow>
                      ))}
                    </TableBody>
                  </Table>
                )}
              </CardContent>
            </Card>

            <div className="grid grid-cols-1 gap-4 lg:grid-cols-2">
              {/* Rotation activity -- from /api/analytics recent_activity */}
              <Card>
                <CardHeader className="flex-row items-center gap-2 space-y-0 p-4 pb-2">
                  <RefreshCcw className="h-4 w-4 text-muted-foreground" />
                  <CardTitle className="text-xs font-semibold text-muted-foreground uppercase tracking-wider">
                    Rotation Activity
                  </CardTitle>
                </CardHeader>
                <CardContent className="p-4 pt-0">
                  {analytics.loading ? (
                    <div className="space-y-2">
                      {Array.from({ length: 3 }).map((_, i) => (
                        <Skeleton key={i} className="h-8 w-full" />
                      ))}
                    </div>
                  ) : rotationActivity.length === 0 ? (
                    <EmptyState
                      icon={RefreshCcw}
                      title="No rotation activity yet"
                      description="Rotation events will appear here when DSO processes a secret change or scheduled rotation."
                      compact
                      nextStep="Navigate to the Secrets page to inspect secret rotation policies or trigger manual rotation."
                      nextStepIcon={RefreshCcw}
                      action={
                        <Link
                          href="/secrets"
                          className="inline-flex items-center gap-1.5 whitespace-nowrap rounded-lg border border-border/80 bg-secondary/60 px-3 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-secondary hover:border-border"
                        >
                          Review Secrets <ArrowRight className="h-3 w-3" />
                        </Link>
                      }
                    />
                  ) : (
                    <ul className="divide-y divide-border">
                      {rotationActivity.map((row, i) => (
                        <li key={i} className="flex items-center justify-between gap-3 py-2 text-sm">
                          <span className="min-w-0 flex-1">
                            <span className="block truncate text-foreground">
                              {row.event.secret ?? row.event.container ?? 'unknown resource'}
                            </span>
                            <StatusBadge status={row.label} tone={row.tone} className="mt-1" />
                          </span>
                          <span className="flex-shrink-0 text-xs text-muted-foreground">
                            {new Date(row.event.timestamp).toLocaleString()}
                          </span>
                        </li>
                      ))}
                    </ul>
                  )}
                </CardContent>
              </Card>

              {/* Recent events -- from GET /api/events */}
              <Card>
                <CardHeader className="flex-row items-center gap-2 space-y-0 p-4 pb-2">
                  <Bell className="h-4 w-4 text-muted-foreground" />
                  <CardTitle className="text-xs font-semibold text-muted-foreground uppercase tracking-wider">
                    Recent Events
                  </CardTitle>
                </CardHeader>
                <CardContent className="p-4 pt-0">
                  {events.length === 0 ? (
                    <EmptyState
                      icon={Bell}
                      title="No recent activity"
                      description="DSO logs agent lifecycle, container discovery, and secret update events in real time."
                      compact
                      nextStep="Runtime activity and audit events stream here automatically as containers start or restart."
                      nextStepIcon={Bell}
                      action={
                        <Link
                          href="/events"
                          className="inline-flex items-center gap-1.5 whitespace-nowrap rounded-lg border border-border/80 bg-secondary/60 px-3 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-secondary hover:border-border"
                        >
                          View Events <ArrowRight className="h-3 w-3" />
                        </Link>
                      }
                    />
                  ) : (
                    <ul className="divide-y divide-border">
                      {events.map((ev, i) => (
                        <li key={i} className="flex items-center justify-between gap-3 py-2 text-sm">
                          <span className="min-w-0 truncate text-foreground">
                            {ev.event_type ?? 'event'}
                            {ev.secret ? ` — ${ev.secret}` : ''}
                            {ev.container ? ` (${ev.container})` : ''}
                          </span>
                          <span className="flex-shrink-0 text-xs text-muted-foreground">
                            {new Date(ev.timestamp).toLocaleString()}
                          </span>
                        </li>
                      ))}
                    </ul>
                  )}
                </CardContent>
              </Card>
            </div>
          </div>
        )}
    </div>
  )
}

function StatusPill({
  icon: Icon,
  label,
  value,
  tone,
}: {
  icon: LucideIcon
  label: string
  value: string
  tone: 'success' | 'destructive' | 'neutral'
}) {
  const toneClass =
    tone === 'success' ? 'text-emerald-400' : tone === 'destructive' ? 'text-red-400' : 'text-muted-foreground'
  const dotClass =
    tone === 'success' ? 'bg-emerald-500 shadow-emerald-500/50 shadow-xs' : tone === 'destructive' ? 'bg-red-500 shadow-red-500/50 shadow-xs' : 'bg-zinc-500'
  return (
    <div className="flex items-center gap-2 rounded-full border border-border/80 bg-card/60 backdrop-blur-sm px-3.5 py-1 text-xs">
      <span className={cn('h-1.5 w-1.5 rounded-full', dotClass)} />
      <Icon className={cn('h-3.5 w-3.5', toneClass)} />
      <span className="text-muted-foreground">{label}</span>
      <span className={cn('font-semibold', toneClass)}>{value}</span>
    </div>
  )
}

function StatCard({
  icon: Icon,
  label,
  value,
  tone,
  hint,
  description,
}: {
  icon: LucideIcon
  label: string
  value: number | null | undefined
  tone?: 'success' | 'destructive' | 'warning'
  hint?: string
  description?: string
}) {
  const toneClass =
    tone === 'success'
      ? 'text-emerald-400'
      : tone === 'destructive'
        ? 'text-rose-400'
        : tone === 'warning'
          ? 'text-amber-400'
          : 'text-foreground'
  const iconTone =
    tone === 'success'
      ? 'text-emerald-400'
      : tone === 'destructive'
        ? 'text-rose-400'
        : tone === 'warning'
          ? 'text-amber-400'
          : 'text-muted-foreground/70'
  const iconBg =
    tone === 'success'
      ? 'bg-emerald-500/10 border-emerald-500/20'
      : tone === 'destructive'
        ? 'bg-rose-500/10 border-rose-500/20'
        : tone === 'warning'
          ? 'bg-amber-500/10 border-amber-500/20'
          : 'bg-secondary/60 border-border/40'

  return (
    <Card className="h-full flex flex-col justify-between border-border/80 bg-card/75 hover:border-border transition-all">
      <CardHeader className="flex-row items-center justify-between space-y-0 p-4 pb-2">
        <CardTitle className="text-xs font-semibold uppercase tracking-wider text-muted-foreground/80">
          {label}
        </CardTitle>
        <div className={cn('flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border shadow-xs', iconBg)}>
          <Icon className={cn('h-4 w-4', iconTone)} />
        </div>
      </CardHeader>
      <CardContent className="flex flex-col justify-between flex-1 p-4 pt-1">
        {value === null || value === undefined ? (
          <p className="text-sm font-medium text-muted-foreground/70">Unavailable</p>
        ) : (
          <div className="space-y-1.5">
            <div className="flex items-baseline gap-2">
              <p className={cn('text-3xl font-bold tracking-tight', toneClass)}>
                {value}
              </p>
              {hint && <span className="text-xs font-normal text-muted-foreground">{hint}</span>}
            </div>
            {description && (
              <p className="text-xs text-muted-foreground truncate">{description}</p>
            )}
          </div>
        )}
      </CardContent>
    </Card>
  )
}
