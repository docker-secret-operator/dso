'use client'

import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import Link from 'next/link'
import { formatDistanceToNow } from 'date-fns'
import {
  KeyRound,
  Search,
  RefreshCcw,
  AlertCircle,
  Boxes,
  ShieldCheck,
  ChevronDown,
  ChevronRight,
  ArrowUp,
  ArrowDown,
  ArrowUpDown,
  ArrowRight,
  X,
  type LucideIcon,
} from 'lucide-react'
import { fetchSecrets, rotateSecret, type SecretSummary, type SecretsResponse } from '@/lib/api/dashboard'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { StatusBadge } from '@/components/ui/status-badge'
import { Table, TableHeader, TableBody, TableRow, TableHead, TableCell } from '@/components/ui/table'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { ProviderIcon } from '@/components/provider-icon'
import { useWebSocket, type Event as LiveEvent } from '@/hooks/useWebSocket'
import { latestRotationOutcomes } from '@/lib/rotation-events'
import { cn } from '@/lib/utils'
import { ApiError, AuthenticationError } from '@/lib/errors'

interface SecretsState {
  loading: boolean
  error: string | null
  errorStatus: number | null
  data: SecretsResponse | null
}

const initialState: SecretsState = { loading: true, error: null, errorStatus: null, data: null }

type SortKey = 'name' | 'status' | 'version' | 'last_updated_at'
type SortDirection = 'asc' | 'desc'

function StatTile({
  label,
  value,
  icon: Icon,
  tone = 'default',
  description,
}: {
  label: string
  value: number
  icon: LucideIcon
  tone?: 'default' | 'success' | 'destructive' | 'neutral'
  description?: string
}) {
  const toneClass =
    tone === 'success'
      ? 'text-[#10D6A0]'
      : tone === 'destructive'
        ? 'text-rose-400'
        : 'text-foreground'
  const iconTone =
    tone === 'success'
      ? 'text-[#10D6A0]'
      : tone === 'destructive'
        ? 'text-rose-400'
        : 'text-muted-foreground/70'
  const iconBg =
    tone === 'success'
      ? 'bg-[#10D6A0]/10 border-[#10D6A0]/20'
      : tone === 'destructive'
        ? 'bg-rose-500/10 border-rose-500/20'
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
        <div className="space-y-1.5">
          <p className={cn('text-3xl font-bold tracking-tight', toneClass)}>
            {value}
          </p>
          {description && (
            <p className="text-xs text-muted-foreground truncate">{description}</p>
          )}
        </div>
      </CardContent>
    </Card>
  )
}

/** Human-relative time with a full timestamp available on hover/focus via
 * `title` -- never fabricates a value: callers only reach this when
 * `last_updated_at` is actually present. */
function RelativeTime({ iso }: { iso: string }) {
  const date = new Date(iso)
  if (Number.isNaN(date.getTime())) return <span className="text-muted-foreground">Not available</span>
  return (
    <span title={date.toLocaleString()} className="text-muted-foreground">
      {formatDistanceToNow(date, { addSuffix: true })}
    </span>
  )
}

function SortButton({
  label,
  active,
  direction,
  onClick,
}: {
  label: string
  active: boolean
  direction: SortDirection
  onClick: () => void
}) {
  return (
    <button
      type="button"
      onClick={onClick}
      className="inline-flex items-center gap-1 hover:text-foreground focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring rounded"
    >
      {label}
      {active ? (
        direction === 'asc' ? (
          <ArrowUp className="h-3 w-3" />
        ) : (
          <ArrowDown className="h-3 w-3" />
        )
      ) : (
        <ArrowUpDown className="h-3 w-3 opacity-40" />
      )}
    </button>
  )
}

const selectClass =
  'h-8 rounded-lg border border-border/80 bg-card/70 px-2.5 text-xs text-foreground focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-primary/50 transition-colors cursor-pointer hover:border-border'

/**
 * Real, read-only secrets metadata workspace: GET /api/secrets.
 *
 * SECURITY: internal/server/rest.go's handleListSecrets never returns
 * plaintext secret values -- only name/provider/status/injection
 * type/rotation flag/version/timestamps and an optional error string are in the response body.
 * This component only ever reads those declared fields off SecretSummary
 * (see lib/api/dashboard.ts); it has no code path that would render a
 * `value`/`plaintext`/`secret` field even if a future or malicious response
 * included one, because no such field is destructured or interpolated
 * anywhere below. Optional error text is reduced to a generic issue indicator so an
 * unsafe upstream error can never echo a credential into the page.
 *
 * The only mutation is the existing manual-rotation endpoint. There is no
 * create/edit/delete/reveal workflow in the current API.
 *
 * KNOWN BACKEND LIMITATION (not fixed here -- see Phase 3 report): today
 * handleListSecrets hardcodes status="synced" for every cached secret and
 * never populates last_synced_at/last_updated_at/version/last_error, and
 * auto_sync_enabled is declared but never set (always false). The UI omits
 * fields that are unavailable for every row and does not present the
 * unpopulated auto_sync_enabled value as real configuration.
 */
/** Client-side status of a manual-rotation request, keyed by secret name.
 * "requesting" covers the moment between clicking "Rotate Secret" and the
 * POST resolving; "in_progress"/"succeeded"/"failed" reflect the REAL
 * backend rotation_succeeded/rotation_failed events from the existing
 * WebSocket stream, not a fabricated timer -- see RotationStatus doc below. */
type RotationPhase = 'idle' | 'requesting' | 'request_failed' | 'in_progress' | 'succeeded' | 'failed'

export function SecretsContent() {
  const [state, setState] = useState<SecretsState>(initialState)
  const [search, setSearch] = useState('')
  const [providerFilter, setProviderFilter] = useState<string>('all')
  const [injectionFilter, setInjectionFilter] = useState<string>('all')
  const [statusFilter, setStatusFilter] = useState<string>('all')
  const [rotationFilter, setRotationFilter] = useState<'all' | 'on' | 'off'>('all')
  const [sort, setSort] = useState<{ key: SortKey; direction: SortDirection }>({ key: 'name', direction: 'asc' })
  const [expanded, setExpanded] = useState<Set<string>>(new Set())
  const [confirmTarget, setConfirmTarget] = useState<string | null>(null)
  const [rotationPhase, setRotationPhase] = useState<Record<string, RotationPhase>>({})
  const [refreshing, setRefreshing] = useState(false)
  const [lastUpdated, setLastUpdated] = useState<Date | null>(null)

  // Real rotation lifecycle events -- the same EventStore/WebSocket stream
  // the Events/Audit pages already consume (internal/agent/trigger.go's
  // emitEvent). No parallel frontend status system is invented here: a
  // secret's badge only ever reflects an actual rotation_succeeded /
  // rotation_failed event for that secret, or the transient "requesting"
  // state between the click and the POST resolving.
  const { events: liveEvents } = useWebSocket('/api/events/ws')

  // UI-01: useWebSocket PREPENDS frames (newest arrival first), and the server
  // replays recent history on every reconnect. Only events not processed
  // before are considered, the latest outcome per secret is chosen by event
  // timestamp (see lib/rotation-events.ts), and an outcome is never applied
  // over one with a newer-or-equal timestamp already shown for that secret,
  // so a replayed old event cannot clobber a newer badge or an in-flight
  // "Rotating" state.
  const seenEventsRef = useRef<WeakSet<LiveEvent>>(new WeakSet())
  const appliedAtRef = useRef<Readonly<Record<string, number>>>({})

  useEffect(() => {
    const seen = seenEventsRef.current
    const fresh = liveEvents.filter((event) => !seen.has(event))
    fresh.forEach((event) => seen.add(event))
    if (fresh.length === 0) return

    const updates: Record<string, RotationPhase> = {}
    let appliedAt = appliedAtRef.current
    latestRotationOutcomes(fresh).forEach(({ outcome, timestampMs }, secret) => {
      const previous = appliedAt[secret]
      if (timestampMs !== null && previous !== undefined && timestampMs <= previous) return
      if (timestampMs !== null) appliedAt = { ...appliedAt, [secret]: timestampMs }
      updates[secret] = outcome
    })
    appliedAtRef.current = appliedAt
    if (Object.keys(updates).length === 0) return
    setRotationPhase((prev) => ({ ...prev, ...updates }))
  }, [liveEvents])

  const requestRotate = useCallback(async (name: string) => {
    setConfirmTarget(null)
    setRotationPhase((prev) => ({ ...prev, [name]: 'requesting' }))
    try {
      await rotateSecret(name)
      // The POST returning 202 only means the request was accepted -- it is
      // NOT rotation success. The real outcome arrives via
      // rotation_succeeded/rotation_failed above.
      setRotationPhase((prev) => ({ ...prev, [name]: 'in_progress' }))
    } catch {
      setRotationPhase((prev) => ({ ...prev, [name]: 'request_failed' }))
    }
  }, [])

  const load = useCallback(async () => {
    setState((s) => ({ ...s, loading: true, error: null, errorStatus: null }))
    try {
      const data = await fetchSecrets()
      setState({ loading: false, error: null, errorStatus: null, data })
      setLastUpdated(new Date())
    } catch (err) {
      setState((s) => ({
        ...s,
        loading: false,
        error: err instanceof AuthenticationError
          ? 'Your session has expired. Sign in again to view secrets.'
          : err instanceof ApiError && err.statusCode === 403
            ? 'Your session does not have permission to view the secrets inventory.'
            : 'DSO could not retrieve secret metadata. Check agent connectivity and try again.',
        errorStatus: err instanceof ApiError ? err.statusCode : null,
      }))
    }
  }, [])

  const handleRefresh = useCallback(async () => {
    setRefreshing(true)
    await load()
    setRefreshing(false)
  }, [load])

  useEffect(() => {
    load()
  }, [load])

  const allSecrets = useMemo(() => state.data?.active_secrets ?? [], [state.data])

  const providers = useMemo(() => Array.from(new Set(allSecrets.map((s) => s.provider))).sort(), [allSecrets])
  const statuses = useMemo(() => Array.from(new Set(allSecrets.map((s) => s.status))).sort(), [allSecrets])
  const injectionTypes = useMemo(
    () => Array.from(new Set(allSecrets.map((s) => s.injection_type))).sort(),
    [allSecrets]
  )
  const hasVersions = allSecrets.some((secret) => Boolean(secret.version))
  const hasUpdatedTimes = allSecrets.some((secret) => Boolean(secret.last_updated_at))

  const filtersActive =
    providerFilter !== 'all' || injectionFilter !== 'all' || statusFilter !== 'all' || rotationFilter !== 'all' || search.trim() !== ''

  const clearFilters = () => {
    setSearch('')
    setProviderFilter('all')
    setInjectionFilter('all')
    setStatusFilter('all')
    setRotationFilter('all')
  }

  const filteredSecrets = useMemo(() => {
    const query = search.trim().toLowerCase()
    return allSecrets.filter((sec) => {
      if (providerFilter !== 'all' && sec.provider !== providerFilter) return false
      if (injectionFilter !== 'all' && sec.injection_type !== injectionFilter) return false
      if (statusFilter !== 'all' && sec.status !== statusFilter) return false
      if (rotationFilter === 'on' && !sec.rotation_enabled) return false
      if (rotationFilter === 'off' && sec.rotation_enabled) return false
      if (!query) return true
      return sec.name.toLowerCase().includes(query) || sec.provider.toLowerCase().includes(query)
    })
  }, [allSecrets, search, providerFilter, injectionFilter, statusFilter, rotationFilter])

  const sortedSecrets = useMemo(() => {
    const list = [...filteredSecrets]
    const { key, direction } = sort
    const dir = direction === 'asc' ? 1 : -1
    list.sort((a, b) => {
      switch (key) {
        case 'name':
          return a.name.localeCompare(b.name) * dir
        case 'status':
          return a.status.localeCompare(b.status) * dir
        case 'version':
          return (a.version ?? '').localeCompare(b.version ?? '') * dir
        case 'last_updated_at':
          return (a.last_updated_at ?? '').localeCompare(b.last_updated_at ?? '') * dir
        default:
          return 0
      }
    })
    return list
  }, [filteredSecrets, sort])

  function toggleSort(key: SortKey) {
    setSort((s) => (s.key === key ? { key, direction: s.direction === 'asc' ? 'desc' : 'asc' } : { key, direction: 'asc' }))
  }

  function toggleExpanded(id: string) {
    setExpanded((prev) => {
      const next = new Set(prev)
      if (next.has(id)) next.delete(id)
      else next.add(id)
      return next
    })
  }

  const summary = useMemo(
    () => ({
      total: state.data?.total_count ?? allSecrets.length,
      providerCount: providers.length,
      rotationOn: allSecrets.filter((s) => s.rotation_enabled).length,
      errored: allSecrets.filter((s) => Boolean(s.last_error) || s.status.toLowerCase().includes('error')).length,
    }),
    [allSecrets, providers, state.data?.total_count]
  )

  return (
    <div className="w-full max-w-[1440px] mx-auto px-6 lg:px-8 py-6 space-y-6">
      <header className="space-y-4 border-b border-border/70 pb-5">
        <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
          <div>
            <div className="flex items-center gap-2.5">
              <h1 className="text-2xl font-bold tracking-tight text-foreground">Secrets</h1>
              {!state.error && state.data && (
                <span className="rounded-md border border-primary/30 bg-primary/10 px-2 py-0.5 text-[11px] font-mono font-medium text-primary">
                  {state.data.total_count} Configured
                </span>
              )}
            </div>
            <p className="mt-1 text-xs sm:text-sm text-muted-foreground">
              Manage configured secrets and inspect their runtime delivery and lifecycle status.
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
              disabled={refreshing || state.loading}
              className="h-8 gap-1.5 text-xs font-medium text-muted-foreground hover:text-foreground"
            >
              <RefreshCcw className={cn('h-3.5 w-3.5', refreshing && 'animate-spin')} />
              <span>Refresh</span>
            </Button>
          </div>
        </div>

        <div className="flex items-center gap-2 rounded-lg border border-border/60 bg-secondary/30 px-3.5 py-2 text-xs text-muted-foreground">
          <ShieldCheck className="h-4 w-4 text-primary shrink-0" />
          <span>Secret values are never shown in this console. The inventory displays configuration and runtime metadata only.</span>
        </div>
      </header>

      {state.loading && (
        <div data-testid="secrets-loading" aria-busy="true" className="space-y-4">
          <span className="sr-only">Loading secrets</span>
          <div className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-4">
            {Array.from({ length: 4 }).map((_, i) => (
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
            <CardContent className="space-y-2 p-4">
              <Skeleton className="h-8 w-full" />
              {Array.from({ length: 6 }).map((_, i) => (
                <Skeleton key={i} className="h-9 w-full" />
              ))}
            </CardContent>
          </Card>
        </div>
      )}

      {!state.loading && state.error && (
        <div
          data-testid="secrets-error"
          role="alert"
          aria-live="assertive"
          className="rounded-lg border border-red-500/25 bg-red-500/10 px-4 py-3 text-sm text-red-300"
        >
          <p className="font-medium">
            {state.errorStatus === 403 ? 'Access denied' : state.errorStatus === 401 ? 'Session expired' : 'Unable to load secrets'}
          </p>
          <p className="mt-1 flex flex-wrap items-center justify-between gap-3 text-red-200/80">
            <span>{state.error}</span>
            {state.errorStatus === 401 ? (
              <Link href="/login" className="inline-flex h-auto shrink-0 items-center text-sm font-medium text-red-100 underline underline-offset-4 hover:text-white">
                Sign in
              </Link>
            ) : state.errorStatus === 403 ? null : (
              <Button variant="link" size="sm" onClick={load} className="h-auto flex-shrink-0 p-0 text-red-100 hover:text-white">
                Retry
              </Button>
            )}
          </p>
        </div>
      )}

      {!state.loading && !state.error && state.data && (
        <>
          {allSecrets.length > 0 && (
            <div data-testid="secrets-summary" className="grid grid-cols-1 gap-4 sm:grid-cols-2 xl:grid-cols-4">
              <StatTile
                label="Managed Secrets"
                value={summary.total}
                icon={KeyRound}
                description="Active secret definitions"
              />
              <StatTile
                label="Providers"
                value={summary.providerCount}
                icon={Boxes}
                description="Configured secret sources"
              />
              <StatTile
                label="Rotation On"
                value={summary.rotationOn}
                icon={RefreshCcw}
                tone={summary.rotationOn > 0 ? 'success' : 'neutral'}
                description={summary.rotationOn > 0 ? 'Rotation configured' : '0 secrets with rotation configured'}
              />
              <StatTile
                label="In Error"
                value={summary.errored}
                icon={AlertCircle}
                tone={summary.errored > 0 ? 'destructive' : 'neutral'}
                description={summary.errored > 0 ? 'Requires operator review' : '0 secret errors recorded'}
              />
            </div>
          )}

          <Card data-testid="secrets-content">
            {allSecrets.length > 0 && (
              <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border/70 bg-card/40 p-3.5">
                <div className="flex flex-wrap items-center gap-2.5 flex-1 min-w-0">
                  <div className="relative w-full sm:w-64">
                    <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
                    <Input
                      data-testid="secrets-search"
                      aria-label="Search secrets by name or provider"
                      placeholder="Search by name or provider..."
                      value={search}
                      onChange={(e) => setSearch(e.target.value)}
                      className="h-8 pl-8 text-xs sm:text-sm"
                    />
                  </div>

                  {providers.length > 1 && (
                    <select
                      aria-label="Filter by provider"
                      data-testid="filter-provider"
                      value={providerFilter}
                      onChange={(e) => setProviderFilter(e.target.value)}
                      className={selectClass}
                    >
                      <option value="all">All providers</option>
                      {providers.map((p) => (
                        <option key={p} value={p}>
                          {p}
                        </option>
                      ))}
                    </select>
                  )}

                  {injectionTypes.length > 1 && (
                    <select
                      aria-label="Filter by injection type"
                      data-testid="filter-injection"
                      value={injectionFilter}
                      onChange={(e) => setInjectionFilter(e.target.value)}
                      className={selectClass}
                    >
                      <option value="all">All injection types</option>
                      {injectionTypes.map((t) => (
                        <option key={t} value={t}>
                          {t}
                        </option>
                      ))}
                    </select>
                  )}

                  {statuses.length > 1 && (
                    <select
                      aria-label="Filter by status"
                      data-testid="filter-status"
                      value={statusFilter}
                      onChange={(e) => setStatusFilter(e.target.value)}
                      className={selectClass}
                    >
                      <option value="all">All statuses</option>
                      {statuses.map((status) => (
                        <option key={status} value={status}>
                          {status}
                        </option>
                      ))}
                    </select>
                  )}

                  <select
                    aria-label="Filter by rotation"
                    data-testid="filter-rotation"
                    value={rotationFilter}
                    onChange={(e) => setRotationFilter(e.target.value as 'all' | 'on' | 'off')}
                    className={selectClass}
                  >
                    <option value="all">Rotation: all</option>
                    <option value="on">Rotation: on</option>
                    <option value="off">Rotation: off</option>
                  </select>

                  {filtersActive && (
                    <button
                      type="button"
                      data-testid="clear-filters"
                      onClick={clearFilters}
                      className="flex items-center gap-1 rounded-md px-2 py-1 text-xs text-muted-foreground hover:bg-accent hover:text-accent-foreground"
                    >
                      <X className="h-3 w-3" />
                      Clear filters
                    </button>
                  )}
                </div>

                <div className="text-xs text-muted-foreground shrink-0 font-mono">
                  Showing {sortedSecrets.length} of {allSecrets.length}
                </div>
              </div>
            )}

            <CardContent className="p-0">
              {allSecrets.length === 0 ? (
                <EmptyState
                  data-testid="secrets-empty"
                  icon={KeyRound}
                  title="No managed secrets found"
                  description="No secrets are currently present in the DSO runtime cache. Configure providers and secret mappings to populate this inventory."
                  compact
                  nextStep="Add a provider and secret mapping to the DSO configuration, then reload the agent to populate this inventory."
                  nextStepIcon={KeyRound}
                  action={
                    <Link
                      href="/configuration"
                      className="inline-flex items-center gap-1.5 whitespace-nowrap rounded-lg border border-border/80 bg-secondary/60 px-3 py-1.5 text-xs font-medium text-foreground transition-colors hover:bg-secondary hover:border-border"
                    >
                      Inspect Configuration <ArrowRight className="h-3 w-3" />
                    </Link>
                  }
                />
              ) : sortedSecrets.length === 0 ? (
                <EmptyState
                  data-testid="secrets-no-match"
                  icon={Search}
                  title={search.trim() ? `No secrets match "${search.trim()}"` : 'No secrets match the selected filters'}
                  description="Try a different search term or clear the filters."
                  compact
                  action={
                    <Button
                      variant="outline"
                      size="sm"
                      onClick={clearFilters}
                      className="h-8 text-xs"
                    >
                      Reset filters
                    </Button>
                  }
                />
              ) : (
                <Table aria-label="Managed secrets">
                  <caption className="sr-only">Managed secrets</caption>
                  <TableHeader>
                    <TableRow>
                      <TableHead className="w-8" />
                      <TableHead>
                        <SortButton
                          label="Secret"
                          active={sort.key === 'name'}
                          direction={sort.direction}
                          onClick={() => toggleSort('name')}
                        />
                      </TableHead>
                      <TableHead className="hidden sm:table-cell">Provider</TableHead>
                      <TableHead>Injection</TableHead>
                      <TableHead>
                        <SortButton
                          label="Status"
                          active={sort.key === 'status'}
                          direction={sort.direction}
                          onClick={() => toggleSort('status')}
                        />
                      </TableHead>
                      <TableHead className="hidden md:table-cell">Rotation</TableHead>
                      {hasVersions && (
                        <TableHead className="hidden lg:table-cell">
                          <SortButton
                            label="Version"
                            active={sort.key === 'version'}
                            direction={sort.direction}
                            onClick={() => toggleSort('version')}
                          />
                        </TableHead>
                      )}
                      {hasUpdatedTimes && (
                        <TableHead className="hidden lg:table-cell">
                          <SortButton
                            label="Last Updated"
                            active={sort.key === 'last_updated_at'}
                            direction={sort.direction}
                            onClick={() => toggleSort('last_updated_at')}
                          />
                        </TableHead>
                      )}
                      <TableHead className="text-right pr-3">Actions</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {sortedSecrets.map((sec) => {
                      const rowId = `${sec.provider}:${sec.name}`
                      const isOpen = expanded.has(rowId)
                      return (
                        <SecretRow
                          key={rowId}
                          secret={sec}
                          isOpen={isOpen}
                          onToggle={() => toggleExpanded(rowId)}
                          phase={rotationPhase[sec.name] ?? 'idle'}
                          hasVersion={hasVersions}
                          hasUpdatedTime={hasUpdatedTimes}
                          detailColSpan={7 + Number(hasVersions) + Number(hasUpdatedTimes)}
                          onRotateClick={() => setConfirmTarget(sec.name)}
                        />
                      )
                    })}
                  </TableBody>
                </Table>
              )}
            </CardContent>
          </Card>
        </>
      )}

      {confirmTarget && (
        <div
          role="dialog"
          aria-modal="true"
          aria-labelledby="rotate-confirm-title"
          data-testid="rotate-confirm-dialog"
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/70 backdrop-blur-sm px-4"
        >
          <Card className="w-full max-w-md border-border/80 bg-[#111927]/95 shadow-2xl backdrop-blur-md">
            <CardContent className="p-6">
              <div className="flex items-start gap-3">
                <div className="flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-amber-500/30 bg-amber-500/10 text-amber-400">
                  <RefreshCcw className="h-4 w-4" />
                </div>
                <div className="space-y-1">
                  <h2 id="rotate-confirm-title" className="text-base font-semibold text-foreground">
                    Rotate {confirmTarget} now?
                  </h2>
                  <p className="text-xs text-muted-foreground leading-relaxed">
                    Rotation will affect every container currently using this secret.
                  </p>
                </div>
              </div>
              <div className="mt-6 flex justify-end gap-2.5">
                <Button
                  variant="outline"
                  size="sm"
                  data-testid="rotate-cancel"
                  onClick={() => setConfirmTarget(null)}
                  className="h-8 text-xs font-medium"
                >
                  Cancel
                </Button>
                <Button
                  variant="destructive"
                  size="sm"
                  data-testid="rotate-confirm"
                  onClick={() => requestRotate(confirmTarget)}
                  className="h-8 gap-1.5 text-xs font-medium"
                >
                  <RefreshCcw className="h-3.5 w-3.5" />
                  Rotate Secret
                </Button>
              </div>
            </CardContent>
          </Card>
        </div>
      )}
    </div>
  )
}

const ROTATION_BADGE: Record<RotationPhase, { label: string; className: string } | null> = {
  idle: null,
  requesting: { label: 'Requesting…', className: 'text-muted-foreground/80' },
  request_failed: { label: 'Request failed', className: 'text-red-400 font-medium' },
  in_progress: { label: 'Rotating…', className: 'text-amber-400 animate-pulse' },
  succeeded: { label: '✓ Rotated', className: 'text-emerald-400 font-medium' },
  failed: { label: '✕ Rotation failed', className: 'text-red-400 font-medium' },
}

function SecretRow({
  secret,
  isOpen,
  onToggle,
  phase,
  hasVersion,
  hasUpdatedTime,
  detailColSpan,
  onRotateClick,
}: {
  secret: SecretSummary
  isOpen: boolean
  onToggle: () => void
  phase: RotationPhase
  hasVersion: boolean
  hasUpdatedTime: boolean
  detailColSpan: number
  onRotateClick: () => void
}) {
  const badge = ROTATION_BADGE[phase]
  const busy = phase === 'requesting' || phase === 'in_progress'
  return (
    <>
      <TableRow className="cursor-pointer hover:bg-accent/40" onClick={onToggle}>
        <TableCell className="w-8 pr-0">
          <button
            type="button"
            aria-expanded={isOpen}
            aria-label={isOpen ? `Collapse details for ${secret.name}` : `Expand details for ${secret.name}`}
            className="flex h-5 w-5 items-center justify-center text-muted-foreground"
            onClick={(e) => {
              e.stopPropagation()
              onToggle()
            }}
          >
            {isOpen ? <ChevronDown className="h-3.5 w-3.5" /> : <ChevronRight className="h-3.5 w-3.5" />}
          </button>
        </TableCell>
        <TableCell>
          <span className="block font-mono text-xs font-semibold text-foreground tracking-tight">{secret.name}</span>
          {secret.mount_path && (
            <span className="block font-mono text-[11px] text-muted-foreground/70">{secret.mount_path}</span>
          )}
        </TableCell>
        <TableCell className="hidden sm:table-cell text-muted-foreground">
          <span className="inline-flex items-center gap-1.5 rounded-md border border-border/50 bg-secondary/50 px-2 py-0.5 text-xs">
            <ProviderIcon provider={secret.provider} />
            {secret.provider}
          </span>
        </TableCell>
        <TableCell className="text-muted-foreground">
          <span className="font-mono text-xs text-muted-foreground/90">{secret.injection_type}</span>
        </TableCell>
        <TableCell>
          <StatusBadge status={secret.status} />
          {secret.last_error && (
            <span
              title="An operational issue was reported for this secret"
              className="ml-1.5 inline-block align-middle text-red-400"
              aria-label="An operational issue was reported for this secret"
            >
              <AlertCircle className="h-3.5 w-3.5" />
            </span>
          )}
        </TableCell>
        <TableCell className="hidden md:table-cell">
          <StatusBadge status={secret.rotation_enabled ? 'on' : 'off'} />
        </TableCell>
        {hasVersion && (
          <TableCell className="hidden lg:table-cell text-muted-foreground">
            {secret.version ?? <span className="text-muted-foreground/60">Not available</span>}
          </TableCell>
        )}
        {hasUpdatedTime && (
          <TableCell className="hidden lg:table-cell">
            {secret.last_updated_at ? (
              <RelativeTime iso={secret.last_updated_at} />
            ) : (
              <span className="text-muted-foreground/60">Not available</span>
            )}
          </TableCell>
        )}
        <TableCell className="text-right pr-3" onClick={(e) => e.stopPropagation()}>
          <div className="flex items-center justify-end gap-2">
            {badge && (
              <span data-testid={`rotate-status-${secret.name}`} className={cn('text-xs whitespace-nowrap', badge.className)}>
                {badge.label}
              </span>
            )}
            <Button
              variant="outline"
              size="sm"
              data-testid={`rotate-button-${secret.name}`}
              disabled={busy}
              onClick={onRotateClick}
            >
              {busy ? 'Rotating…' : 'Rotate'}
            </Button>
          </div>
        </TableCell>
      </TableRow>
      {isOpen && (
        <TableRow className="hover:bg-transparent" data-testid={`secret-detail-${secret.name}`}>
          <TableCell colSpan={detailColSpan} className="bg-secondary/20 p-4 border-t border-b border-border/70">
            <div className="space-y-3.5">
              <div className="flex items-center justify-between border-b border-border/50 pb-2.5">
                <div className="flex items-center gap-2">
                  <KeyRound className="h-4 w-4 text-primary" />
                  <span className="font-mono text-xs font-semibold text-foreground">{secret.name}</span>
                  <span className="text-xs text-muted-foreground">· Configuration &amp; lifecycle</span>
                </div>
              </div>

              <dl className="grid grid-cols-2 gap-x-6 gap-y-3 px-1 text-xs sm:grid-cols-4">
                <DetailField label="Provider" value={secret.provider} />
                <DetailField label="Injection type" value={secret.injection_type} />
                <DetailField label="Rotation" value={secret.rotation_enabled ? 'Enabled' : 'Off'} />
                {secret.version && <DetailField label="Version" value={secret.version} />}
                {secret.last_updated_at && (
                  <DetailField label="Last updated" value={new Date(secret.last_updated_at).toLocaleString()} />
                )}
                {secret.last_synced_at && (
                  <DetailField label="Last synced" value={new Date(secret.last_synced_at).toLocaleString()} />
                )}
                {secret.mount_path && <DetailField label="Mount path" value={secret.mount_path} mono />}
              </dl>

              {secret.last_error && (
                <div className="rounded-lg border border-red-500/25 bg-red-500/10 p-3 text-xs">
                  <div className="flex items-center gap-1.5 font-semibold text-red-400">
                    <AlertCircle className="h-4 w-4 shrink-0" />
                    <span>Last error</span>
                  </div>
                  <p className="mt-1 text-xs leading-relaxed text-red-200/90">
                    DSO reported an issue while processing this secret. Error details are hidden to prevent sensitive data from appearing in the console.
                  </p>
                </div>
              )}
            </div>
          </TableCell>
        </TableRow>
      )}
    </>
  )
}

function DetailField({ label, value, mono }: { label: string; value: string; mono?: boolean }) {
  return (
    <div>
      <dt className="text-muted-foreground">{label}</dt>
      <dd className={cn('mt-0.5 text-foreground', mono && 'font-mono text-[11px]')}>{value}</dd>
    </div>
  )
}
