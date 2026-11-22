'use client'

import { useCallback, useEffect, useMemo, useState } from 'react'
import Link from 'next/link'
import { formatDistanceToNow } from 'date-fns'
import {
  Activity,
  AlertTriangle,
  ArrowRight,
  Boxes,
  Clock3,
  Container,
  KeyRound,
  RefreshCcw,
  Search,
  ShieldAlert,
  ShieldCheck,
  Waypoints,
  FileCode2,
} from 'lucide-react'

import { fetchAnalytics, type AnalyticsResponse } from '@/lib/api/analytics'
import { fetchSecrets, type SecretsResponse } from '@/lib/api/dashboard'
import { fetchContainers, type ContainersResponse, type ContainerSummary } from '@/lib/api/containers'
import type { Event } from '@/hooks/useWebSocket'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Badge } from '@/components/ui/badge'
import { EmptyState } from '@/components/ui/empty-state'
import { Skeleton } from '@/components/ui/skeleton'
import { StatusBadge } from '@/components/ui/status-badge'
import { ProviderIcon } from '@/components/provider-icon'
import { cn } from '@/lib/utils'

interface AnalyticsPageState {
  loading: boolean
  updatedAt: Date | null
  analytics: AnalyticsResponse | null
  analyticsUnavailable: boolean
  secrets: SecretsResponse | null
  secretsUnavailable: boolean
  containers: ContainersResponse | null
  containersUnavailable: boolean
}

const initialState: AnalyticsPageState = {
  loading: true,
  updatedAt: null,
  analytics: null,
  analyticsUnavailable: false,
  secrets: null,
  secretsUnavailable: false,
  containers: null,
  containersUnavailable: false,
}

const EMPTY_SECRETS: SecretsResponse['active_secrets'] = []

interface DistributionEntry {
  label: string
  count: number
}

interface RotationOutcome {
  event: Event
  outcome: 'success' | 'failure'
}

function MetricValue({ value }: { value: number | null | undefined }) {
  return value === null || value === undefined ? (
    <span className="text-muted-foreground text-xl font-normal">Unavailable</span>
  ) : (
    <>{value.toLocaleString()}</>
  )
}

function MetricCard({
  label,
  value,
  hint,
  icon: Icon,
  tone = 'neutral',
}: {
  label: string
  value: number | null | undefined
  hint: string
  icon: typeof Activity
  tone?: 'neutral' | 'success' | 'warning' | 'danger'
}) {
  const toneClass =
    tone === 'success'
      ? 'text-[#10D6A0]'
      : tone === 'warning'
        ? 'text-amber-400'
        : tone === 'danger'
          ? 'text-rose-400'
          : 'text-foreground'

  const iconTone =
    tone === 'success'
      ? 'text-[#10D6A0]'
      : tone === 'warning'
        ? 'text-amber-400'
        : tone === 'danger'
          ? 'text-rose-400'
          : 'text-violet-400'

  const iconBg =
    tone === 'success'
      ? 'bg-[#10D6A0]/10 border-[#10D6A0]/20'
      : tone === 'warning'
        ? 'bg-amber-500/10 border-amber-500/20'
        : tone === 'danger'
          ? 'bg-rose-500/10 border-rose-500/20'
          : 'bg-violet-500/10 border-violet-500/20'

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
                <div className="space-y-1.5">
                  <p className={cn('text-2xl sm:text-3xl font-bold tracking-tight', toneClass)}>
                    <MetricValue value={value} />
                  </p>
                  <p className="text-xs text-muted-foreground truncate">{hint}</p>
                </div>
              </CardContent>
            </Card>
            )
}

            function Distribution({
              title,
              description,
              entries,
              loading,
              unavailable,
              emptyTitle,
              isProvider,
}: {
              title: string
            description: string
            entries: DistributionEntry[]
            loading: boolean
            unavailable: boolean
            emptyTitle: string
            isProvider?: boolean
}) {
  const total = entries.reduce((sum, entry) => sum + entry.count, 0)

            return (
                <Card className="border-border/80 bg-card/75 flex flex-col justify-between">
                  <CardHeader className="space-y-1 p-4 pb-3 sm:p-5 sm:pb-3 border-b border-border/60">
                    <div className="flex items-center justify-between">
                      <CardTitle className="text-sm font-semibold text-foreground">{title}</CardTitle>
                      <span className="rounded-md border border-border/60 bg-secondary/50 px-2 py-0.5 text-[11px] font-mono text-muted-foreground">
                        {total} Total
                      </span>
                    </div>
                    <p className="text-xs text-muted-foreground">{description}</p>
                  </CardHeader>
                    <CardContent className="space-y-4 p-4 sm:p-5 flex-1">
                      {loading ? (
                        <div aria-busy="true" className="space-y-4">
                          <Skeleton className="h-8 w-full" />
                          <Skeleton className="h-8 w-4/5" />
                          <Skeleton className="h-8 w-3/5" />
                        </div>
                      ) : unavailable ? (
                          <p role="status" className="rounded-md border border-amber-500/20 bg-amber-500/5 px-3 py-3 text-xs text-muted-foreground">
                            This breakdown is unavailable because secret metadata could not be loaded.
                          </p>
                          ) : entries.length === 0 ? (
                          <EmptyState
                            icon={KeyRound}
                            title={emptyTitle}
                            description="There are no secret definitions in the current DSO inventory."
                          />
                          ) : (
                          <>
                              <ul className="space-y-3.5">
                                {entries.map((entry, index) => {
                                  const palette = ['bg-violet-500', 'bg-emerald-400', 'bg-teal-400', 'bg-indigo-400', 'bg-amber-400']
                                  const percent = Math.round((entry.count / total) * 100)
                                  return (
                                    <li key={entry.label} className="space-y-1.5">
                                      <div className="flex items-center justify-between gap-3 text-sm">
                                          <span className="flex min-w-0 items-center gap-2">
                                            {isProvider ? (
                                              <ProviderIcon provider={entry.label} className="h-3.5 w-3.5 text-violet-400 shrink-0" />
                                            ) : (
                                              <FileCode2 className="h-3.5 w-3.5 text-teal-400 shrink-0" />
                                            )}
                                            <span className="truncate text-foreground font-medium text-xs sm:text-sm">{entry.label}</span>
                                          </span>
                                          <span className="shrink-0 font-mono text-xs text-muted-foreground">
                                            {entry.count} <span className="text-muted-foreground/70">({percent}%)</span>
                                          </span>
                                      </div>
                                        <div
                                          className="h-1.5 overflow-hidden rounded-full bg-secondary/80"
                                          role="meter"
                                          aria-label={`${entry.label} share`}
                                          aria-valuemin={0}
                                          aria-valuemax={100}
                                          aria-valuenow={percent}
                                        >
                                          <span
                                            className={cn('block h-full rounded-full transition-all', palette[index % palette.length], distributionWidth(percent))}
                                          />
                                        </div>
                                    </li>
                                  )
                                })}
                              </ul>
                              <p className="border-t border-border/70 pt-3 text-xs text-muted-foreground font-mono">
                                {total} active secret definitions
                              </p>
                            </>
        )}
                          </CardContent>
                        </Card>
                      )
}

                      function countBy(values: string[]): DistributionEntry[] {
  const counts = new Map<string, number>()
  values.forEach((value) => counts.set(value, (counts.get(value) ?? 0) + 1))
                      return [...counts.entries()]
    .map(([label, count]) => ({label, count}))
    .sort((a, b) => b.count - a.count || a.label.localeCompare(b.label))
}

                      function distributionWidth(percent: number): string {
  if (percent >= 90) return 'w-full'
  if (percent >= 70) return 'w-4/5'
  if (percent >= 55) return 'w-2/3'
  if (percent >= 40) return 'w-1/2'
  if (percent >= 25) return 'w-1/3'
  if (percent >= 12) return 'w-1/4'
                      return 'w-1/5'
}

                      function timeLabel(timestamp: string): string {
  const date = new Date(timestamp)
                      return Number.isNaN(date.getTime()) ? 'Time unavailable' : formatDistanceToNow(date, {addSuffix: true })
}

                      function safeContainerName(container: ContainerSummary): string {
  if (container.name) return container.name.replace(/^\//, '')
                      if (container.id) return `${container.id.slice(0, 12)}…`
                      return 'Tracked container'
}

                      export function AnalyticsContent() {
  const [state, setState] = useState<AnalyticsPageState>(initialState)
                        const [refreshing, setRefreshing] = useState(false)
                        const [activitySearch, setActivitySearch] = useState('')
                        const [workloadSearch, setWorkloadSearch] = useState('')

  const load = useCallback(async () => {
                          setState((current) => ({ ...current, loading: true }))
    const results = await Promise.allSettled([fetchAnalytics(), fetchSecrets(), fetchContainers()])
                        const [analyticsResult, secretsResult, containersResult] = results
                        setState({
                          loading: false,
                        updatedAt: new Date(),
                        analytics: analyticsResult.status === 'fulfilled' ? analyticsResult.value : null,
                        analyticsUnavailable: analyticsResult.status === 'rejected',
                        secrets: secretsResult.status === 'fulfilled' ? secretsResult.value : null,
                        secretsUnavailable: secretsResult.status === 'rejected',
                        containers: containersResult.status === 'fulfilled' ? containersResult.value : null,
                        containersUnavailable: containersResult.status === 'rejected',
    })
                        setRefreshing(false)
  }, [])

  useEffect(() => {
                          void load()
                        }, [load])

                        const secrets = state.secrets?.active_secrets ?? EMPTY_SECRETS
  const providers = useMemo(() => countBy(secrets.map((secret) => secret.provider)), [secrets])
  const injectionTypes = useMemo(() => countBy(secrets.map((secret) => secret.injection_type)), [secrets])
                        const outcomes = useMemo<RotationOutcome[]>(() => {
    const recent = state.analytics?.recent_activity
                        if (!recent) return []
                        return [
      ...recent.successful_rotations.map((event) => ({event, outcome: 'success' as const })),
      ...recent.failed_rotations.map((event) => ({event, outcome: 'failure' as const })),
    ].sort((a, b) => new Date(b.event.timestamp).getTime() - new Date(a.event.timestamp).getTime())
  }, [state.analytics])

  const filteredOutcomes = useMemo(() => {
    const query = activitySearch.trim().toLowerCase()
                        if (!query) return outcomes
                        return outcomes.filter(({event}) =>
                        [event.secret, event.provider, event.container, event.event_type].some(
        (value) => typeof value === 'string' && value.toLowerCase().includes(query)
                        )
                        )
  }, [activitySearch, outcomes])

  const workloads = useMemo(() => {
    const rows = state.containers?.containers ?? []
                        const query = workloadSearch.trim().toLowerCase()
                        if (!query) return rows
    return rows.filter((container) =>
                        [container.name, container.id, container.image, container.strategy].some(
        (value) => typeof value === 'string' && value.toLowerCase().includes(query)
                        )
                        )
  }, [state.containers, workloadSearch])

                        const current = state.analytics?.current
                        const counters = state.analytics?.since_restart
                        const managedSecrets = state.secrets?.total_count ?? current?.managed_secrets
                        const targetedContainers = state.containers?.total_count ?? current?.containers_targeted
  const runningContainers = state.containers?.containers.filter((container) => container.status === 'running').length
  const degradedContainers = state.containers?.containers.filter((container) => container.degraded).length

                        return (
                          <div className="mx-auto w-full max-w-[1440px] space-y-6 px-6 lg:px-8 py-6">
                            {/* Page Header */}
                            <header className="flex flex-col gap-4 border-b border-border/70 pb-5 sm:flex-row sm:items-end sm:justify-between">
                              <div>
                                <div className="flex flex-wrap items-center gap-2.5">
                                  <h1 className="text-2xl font-bold tracking-tight text-foreground">Operational Analytics</h1>
                                  <Badge variant="outline" className="border-violet-500/30 bg-violet-500/10 text-violet-300 font-mono text-[11px]">
                                    Live snapshot
                                  </Badge>
                                </div>
                                  <p className="mt-1 text-xs sm:text-sm text-muted-foreground">
                                    Current DSO inventory and workload state, process-lifetime outcomes, and recent runtime events.
                                  </p>
                              </div>
                              <div className="flex items-center gap-3 self-start sm:self-auto">
                                {state.updatedAt && (
                                    <span className="hidden text-xs text-muted-foreground sm:inline font-mono">
                                      Updated {formatDistanceToNow(state.updatedAt, { addSuffix: true })}
                                    </span>
          )}
                                    <Button
                                      variant="outline"
                                      size="sm"
                                      onClick={() => {
                                        setRefreshing(true)
                                        void load()
                                      }}
                                      disabled={refreshing || state.loading}
                                      className="h-8 gap-2 border-border/70 bg-card/60 text-xs text-foreground hover:bg-accent hover:text-accent-foreground"
                                    >
                                      <RefreshCcw className={cn('h-3.5 w-3.5', (refreshing || state.loading) && 'animate-spin')} />
                                      Refresh
                                    </Button>
                                  </div>
      </header>

                            {state.loading ? (
                              <div data-testid="analytics-loading" aria-busy="true" className="space-y-6">
                                <div className="grid grid-cols-2 gap-3 lg:grid-cols-4 lg:gap-4">
                                  {Array.from({ length: 4 }).map((_, index) => (
                                    <Skeleton key={index} className="h-28 w-full" />
                                  ))}
                                </div>
                                <div className="grid gap-4 lg:grid-cols-2">
                                  <Skeleton className="h-64 w-full" />
                                  <Skeleton className="h-64 w-full" />
                                </div>
                              </div>
                            ) : (
        <>
                                {(state.analyticsUnavailable || state.secretsUnavailable || state.containersUnavailable) && (
                                    <div
                                      role="status"
                                      data-testid="analytics-source-notice"
                                      className="flex items-start gap-2.5 rounded-lg border border-amber-500/25 bg-amber-500/5 px-4 py-3 text-xs text-muted-foreground"
                                    >
                                      <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-400" />
                                      <p>Some analytics sources could not be read. Affected sections show “Unavailable”; available sections remain current.</p>
                                    </div>
          )}

                                      {/* Section 1: Current Operational Snapshot (Top 4 KPIs) */}
                                      <section aria-label="Current operational overview" className="space-y-2">
                                        <h2 className="sr-only">Current Operational Overview</h2>
                                        <div className="grid grid-cols-2 gap-3 lg:grid-cols-4 lg:gap-4">
                                          <MetricCard
                                            label="Managed secrets"
                                            value={managedSecrets}
                                            hint="Current inventory"
                                            icon={KeyRound}
                                            tone="neutral"
                                          />
                                          <MetricCard
                                            label="Targeted containers"
                                            value={targetedContainers}
                                            hint="Current DSO targets"
                                            icon={Container}
                                            tone="neutral"
                                          />
                                          <MetricCard
                                            label="Drifted"
                                            value={current?.drifted}
                                            hint="Current live comparison"
                                            icon={Waypoints}
                                            tone={current?.drifted ? 'danger' : 'neutral'}
                                          />
                                          <MetricCard
                                            label="Degraded"
                                            value={current?.degraded}
                                            hint="Current degraded targets"
                                            icon={ShieldAlert}
                                            tone={current?.degraded ? 'warning' : 'neutral'}
                                          />
                                        </div>
                                      </section>

                                      {/* Section 2: Process-Lifetime Operational Outcomes (Since Restart) */}
                                      <section aria-labelledby="analytics-outcomes-heading" className="space-y-3">
                                          <div className="flex flex-wrap items-end justify-between gap-2 border-b border-border/60 pb-2">
                                            <div>
                                              <h2 id="analytics-outcomes-heading" className="text-base font-semibold text-foreground">
                                                Operational outcomes
                                              </h2>
                                              <p className="mt-0.5 text-xs text-muted-foreground">
                                                Cumulative counters since the current agent process started. They reset on restart.
                                              </p>
                                            </div>
                                            <Badge variant="secondary" className="font-mono text-[10px] uppercase tracking-wider">
                                              SINCE RESTART
                                            </Badge>
                                          </div>
                                          <div className="grid grid-cols-2 gap-3 lg:grid-cols-4 lg:gap-4">
                                            <MetricCard
                                              label="Rotations succeeded"
                                              value={counters?.rotation_success_total}
                                              hint="Since agent restart"
                                              icon={ShieldCheck}
                                              tone="success"
                                            />
                                            <MetricCard
                                              label="Rotations failed"
                                              value={counters?.rotation_failure_total}
                                              hint="Since agent restart"
                                              icon={AlertTriangle}
                                              tone="danger"
                                            />
                                            <MetricCard
                                              label="Injections succeeded"
                                              value={counters?.injection_success_total}
                                              hint="Since agent restart"
                                              icon={KeyRound}
                                              tone="success"
                                            />
                                            <MetricCard
                                              label="Injections failed"
                                              value={counters?.injection_failure_total}
                                              hint="Since agent restart"
                                              icon={AlertTriangle}
                                              tone="danger"
                                            />
                                          </div>
                                          {state.analytics && (
              <p className="text-xs text-muted-foreground/80 font-mono">
                {state.analytics.since_restart.note}
              </p>
                                          )}
                                      </section>

                                      {/* Section 3: Secret Inventory Distributions */}
                                      <section aria-labelledby="analytics-distribution-heading" className="space-y-3">
                                          <div className="flex items-center justify-between border-b border-border/60 pb-2">
                                            <div>
                                              <h2 id="analytics-distribution-heading" className="text-base font-semibold text-foreground">
                                                Secret inventory
                                              </h2>
                                              <p className="mt-0.5 text-xs text-muted-foreground">
                                                Breakdowns use current secret metadata; they are not historical trends.
                                              </p>
                                            </div>
                                            <Link
                                              href="/secrets"
                                              className="inline-flex items-center gap-1 text-xs font-medium text-violet-400 hover:text-violet-300 transition-colors"
                                            >
                                              Inspect secrets <ArrowRight className="h-3.5 w-3.5" />
                                            </Link>
                                          </div>
                                          <div className="grid gap-4 lg:grid-cols-2">
                                            <Distribution
                                              title="Provider distribution"
                                              description="Active definitions by configured provider backend"
                                              entries={providers}
                                              loading={false}
                                              unavailable={state.secretsUnavailable}
                                              emptyTitle="No provider data"
                                              isProvider
                                            />
                                            <Distribution
                                              title="Injection methods"
                                              description="Active definitions by configured delivery mode"
                                              entries={injectionTypes}
                                              loading={false}
                                              unavailable={state.secretsUnavailable}
                                              emptyTitle="No injection data"
                                            />
                                          </div>
                                      </section>

                                      {/* Section 4: Recent Rotation Outcomes & Workload Snapshot */}
                                      <section className="grid gap-4 xl:grid-cols-[1.15fr_0.85fr]">
                                                  {/* Recent Rotation Outcomes Card */}
            <Card className="border-border/80 bg-card/75 flex flex-col justify-between">
                                                  <div>
                                                    <CardHeader className="flex flex-col gap-3 border-b border-border/70 p-4 sm:flex-row sm:items-center sm:justify-between sm:p-5">
                                                      <div>
                                                        <CardTitle className="text-sm font-semibold text-foreground">Recent rotation outcomes</CardTitle>
                                                        <p className="mt-1 text-xs text-muted-foreground">Latest recorded runtime events, not a complete history.</p>
                                                      </div>
                                                      {outcomes.length > 0 && (
                                                        <div className="relative w-full sm:w-64">
                                                          <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
                                                          <Input
                                                            aria-label="Search recent rotation outcomes"
                                                            data-testid="analytics-activity-search"
                                                            placeholder="Search secret or container"
                                                            value={activitySearch}
                                                            onChange={(event) => setActivitySearch(event.target.value)}
                                                            className="h-8 pl-8 text-xs bg-card/80 border-border/70"
                                                          />
                                                        </div>
                                                      )}
                                                    </CardHeader>
                                                    <CardContent className="p-0">
                                                      {state.analyticsUnavailable ? (
                                                        <p role="status" className="px-5 py-8 text-center text-sm text-muted-foreground">
                                                          Recent outcomes are unavailable because analytics could not be loaded.
                                                        </p>
                                                      ) : outcomes.length === 0 ? (
                                                        <EmptyState
                                                          icon={Activity}
                                                          title="No recent rotation outcomes"
                                                          description="No rotation outcome events are present in the current runtime event buffer."
                                                        />
                                                                ) : filteredOutcomes.length === 0 ? (
                                                                <p data-testid="analytics-activity-no-match" className="px-5 py-8 text-center text-sm text-muted-foreground">
                                                                  No outcomes match this search.
                                                                </p>
                                                                ) : (
                                                                <>
                                                                  <ul data-testid="analytics-recent-outcomes" className="divide-y divide-border/60">
                                                                    {filteredOutcomes.map(({ event, outcome }, index) => (
                          <li
                            key={`${event.timestamp}:${event.secret ?? ''}:${outcome}:${index}`}
                            className="flex items-center justify-between gap-3 px-4 py-3 sm:px-5 hover:bg-accent/30 transition-colors"
                          >
                            <div className="flex min-w-0 items-center gap-3">
                              <span
                                className={cn(
                                  'flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border shadow-xs',
                                  outcome === 'success'
                                    ? 'border-emerald-500/20 bg-emerald-500/10 text-emerald-400'
                                    : 'border-rose-500/20 bg-rose-500/10 text-rose-400'
                                )}
                              >
                                {outcome === 'success' ? (
                                  <ShieldCheck className="h-4 w-4" />
                                ) : (
                                  <AlertTriangle className="h-4 w-4" />
                                )}
                              </span>
                              <div className="min-w-0">
                                <p className="truncate text-sm font-medium text-foreground">
                                  {outcome === 'success' ? 'Rotation succeeded' : 'Rotation failed'}
                                </p>
                                <p className="truncate font-mono text-xs text-muted-foreground">
                                  {[
                                    event.secret,
                                    event.provider,
                                    event.container ? `${event.container.slice(0, 12)}…` : undefined,
                                  ]
                                    .filter((value): value is string => Boolean(value))
                                    .join(' · ') || 'Resource details unavailable'}
                                </p>
                              </div>
                            </div>
                            <span className="flex shrink-0 items-center gap-1.5 text-xs text-muted-foreground font-mono">
                              <Clock3 className="h-3.5 w-3.5" />
                              {timeLabel(event.timestamp)}
                            </span>
                                                          </li>
                                                        ))}
                                                      </ul>
                                                      <p className="border-t border-border/70 px-4 py-3 text-[11px] leading-relaxed text-muted-foreground sm:px-5">
                                                        The event buffer holds at most 500 runtime events; this view includes up to 10 successes and 10 failures. It is separate from the verified durable audit ledger.
                                                      </p>
                                                    </>
                                                  )}
                                                </CardContent>
                                              </div>
            </Card>

                                                {/* Workload Snapshot Card */}
                                                <Card className="border-border/80 bg-card/75 flex flex-col justify-between">
                                                  <div>
                                                    <CardHeader className="flex flex-col gap-3 border-b border-border/70 p-4 sm:flex-row sm:items-center sm:justify-between sm:p-5">
                                                      <div>
                                                        <CardTitle className="text-sm font-semibold text-foreground">Workload snapshot</CardTitle>
                                                        <p className="mt-1 text-xs text-muted-foreground">Current containers tracked for secret delivery and rotation.</p>
                                                      </div>
                                                            {workloads.length > 0 && (
                    <div className="relative w-full sm:w-52">
                      <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
                      <Input
                        aria-label="Search workloads"
                        data-testid="analytics-workload-search"
                        placeholder="Search workloads"
                        value={workloadSearch}
                        onChange={(event) => setWorkloadSearch(event.target.value)}
                        className="h-8 pl-8 text-xs bg-card/80 border-border/70"
                      />
                    </div>
                  )}
                                                    </CardHeader>
                                                    <CardContent className="p-0">
                                                      {state.containersUnavailable ? (
                                                        <p role="status" className="px-5 py-8 text-center text-sm text-muted-foreground">
                                                          Workload metadata is unavailable.
                                                        </p>
                                                      ) : !state.containers || state.containers.total_count === 0 ? (
                                                        <EmptyState
                                                          icon={Boxes}
                                                          title="No tracked workloads"
                                                          description="DSO is not currently tracking any containers for secret operations."
                                                        />
                                                      ) : workloads.length === 0 ? (
                                                        <p data-testid="analytics-workload-no-match" className="px-5 py-8 text-center text-sm text-muted-foreground">
                                                          No workloads match this search.
                                                        </p>
                                                      ) : (
                                                        <>
                                                          <div className="flex flex-wrap gap-2 border-b border-border/70 px-4 py-3 sm:px-5 bg-secondary/10">
                                                            <Badge variant="secondary" className="font-mono text-xs">
                                                              {state.containers.total_count} targeted
                                                            </Badge>
                                                            <Badge variant="outline" className="border-emerald-500/25 bg-emerald-500/10 text-emerald-400 font-mono text-xs">
                                                              {runningContainers ?? '—'} running
                                                            </Badge>
                                                            <Badge
                                                              variant="outline"
                                                              className={cn(
                                                                'font-mono text-xs',
                                                                degradedContainers
                                                                  ? 'border-amber-500/25 bg-amber-500/10 text-amber-400'
                                                                  : 'border-border/70 text-muted-foreground'
                                                              )}
                                                            >
                                                              {degradedContainers ?? '—'} degraded
                                                            </Badge>
                                                          </div>
                                                          <ul data-testid="analytics-workloads" className="divide-y divide-border/60">
                                                            {workloads.slice(0, 8).map((container) => (
                                                              <li key={container.id} className="flex items-start justify-between gap-3 px-4 py-3 sm:px-5 hover:bg-accent/30 transition-colors">
                                                                <div className="min-w-0">
                                                                  <p className="truncate text-sm font-medium text-foreground">{safeContainerName(container)}</p>
                                                                  <p className="mt-0.5 truncate text-xs text-muted-foreground font-mono">
                                                                    {container.image ?? container.strategy ?? 'Container metadata unavailable'}
                                                                  </p>
                                                                </div>
                                                                <div className="flex shrink-0 flex-col items-end gap-1">
                                                                  {container.status ? (
                                                                    <StatusBadge status={container.status} />
                                                                  ) : (
                                                                    <span className="text-xs text-muted-foreground">Status unavailable</span>
                                                                  )}
                                                                  {container.degraded && <span className="text-[11px] font-medium text-amber-400">Degraded</span>}
                                                                </div>
                                                              </li>
                                                            ))}
                                                          </ul>
                                                          {workloads.length > 8 && (
                                                            <p className="px-5 py-3 text-xs text-muted-foreground">
                                                              Showing 8 of {workloads.length} matching workloads.
                                                            </p>
                                                          )}
                                                        </>
                                                      )}
                                                    </CardContent>
                                                  </div>
                                                  <div className="flex justify-end border-t border-border/70 px-4 py-3 sm:px-5">
                                                      <Link
                                                        href="/containers"
                                                        className="inline-flex items-center gap-1 text-xs font-medium text-violet-400 hover:text-violet-300 transition-colors"
                                                      >
                                                        Inspect containers <ArrowRight className="h-3.5 w-3.5" />
                                                      </Link>
                                                  </div>
                                                </Card>
                                              </section>

          {/* Section 5: Honest Temporal Boundaries Disclaimer */}
                                            <Card className="border-border/70 bg-secondary/15">
                                              <CardContent className="flex items-start gap-3 p-4 sm:p-5">
                                                  <Activity className="mt-0.5 h-4 w-4 shrink-0 text-violet-400" />
                                                  <div className="space-y-1">
                                                    <h2 className="text-sm font-medium text-foreground">Historical trends are unavailable</h2>
                                                      <p className="text-xs leading-relaxed text-muted-foreground">
                                                        DSO exposes current snapshots, counters since restart, and bounded recent runtime events. It does not expose queryable time-series data or historical windows, so this console does not calculate trends or date-range totals.
                                                      </p>
                                                  </div>
                                              </CardContent>
                                            </Card>
                                          </>
      )}
                                        </div>
                                        )
}
