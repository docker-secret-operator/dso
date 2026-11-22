'use client'

import { useCallback, useMemo, useState, useEffect } from 'react'
import {
  Activity,
  AlertCircle,
  AlertTriangle,
  ArrowDown,
  ArrowUp,
  ArrowUpDown,
  Bell,
  Boxes,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  KeyRound,
  RefreshCcw,
  Search,
  ShieldCheck,
  X,
  type LucideIcon,
} from 'lucide-react'
import { formatDistanceToNow } from 'date-fns'
import { useWebSocket, type Event } from '@/hooks/useWebSocket'
import { fetchEvents } from '@/lib/api/events'
import { Card, CardHeader, CardTitle, CardContent } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { StatusBadge } from '@/components/ui/status-badge'
import { Table, TableHeader, TableBody, TableRow, TableHead, TableCell } from '@/components/ui/table'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { ProviderIcon } from '@/components/provider-icon'
import { cn } from '@/lib/utils'

type SortKey = 'timestamp' | 'event_type' | 'status' | 'resource'
type SortDirection = 'asc' | 'desc'

/** A short id-key for de-duplicating the same event seen via both the REST
 * history load and the WebSocket's on-connect replay. Not a real backend
 * correlation ID -- the API exposes none (see hooks/useWebSocket.ts) -- this
 * exists purely as a React list key / de-dup heuristic, never surfaced as
 * "the" identity of an event in the UI. */
function eventKey(e: Event): string {
  return `${e.timestamp}:${e.event_type ?? ''}:${e.secret ?? ''}:${e.container ?? ''}`
}

/** The `container` field is either a raw Docker container ID or a
 * compose/service name string, depending on which producer wrote the event
 * (see hooks/useWebSocket.ts's doc comment) -- there is no way to tell which
 * from the string alone. Shortening only kicks in for values that actually
 * look like a long hex container ID, so a real service name is never
 * truncated. */
function displayResource(value: string): string {
  return /^[0-9a-f]{20,}$/i.test(value) ? value.slice(0, 12) : value
}

function RelativeTime({ iso }: { iso: string }) {
  const date = new Date(iso)
  if (Number.isNaN(date.getTime())) return <span className="text-muted-foreground">Not available</span>
  return (
      <span title={date.toLocaleString()} className="text-xs font-mono text-muted-foreground">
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
        className="inline-flex items-center gap-1.5 hover:text-foreground focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring rounded px-1 -ml-1 text-xs font-semibold uppercase tracking-wider text-muted-foreground/90 transition-colors"
      >
        <span>{label}</span>
        {active ? (
          direction === 'asc' ? (
          <ArrowUp className="h-3.5 w-3.5 text-violet-400" />
          ) : (
          <ArrowDown className="h-3.5 w-3.5 text-violet-400" />
          )
        ) : (
        <ArrowUpDown className="h-3.5 w-3.5 opacity-40 hover:opacity-100" />
        )}
      </button>
      )
}

      const selectClass =
      'h-8 rounded-md border border-border/70 bg-card/80 px-2.5 text-xs text-foreground focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring transition-colors'

      function StatTile({
        label,
        value,
        icon: Icon,
      tone = 'default',
      description,
}: {
        label: string
      value: string | number
      icon: LucideIcon
      tone?: 'default' | 'success' | 'warning' | 'destructive' | 'neutral'
      description?: string
}) {
  const toneClass =
      tone === 'success'
      ? 'text-[#10D6A0]'
      : tone === 'warning'
      ? 'text-amber-400'
      : tone === 'destructive'
      ? 'text-rose-400'
      : 'text-foreground'

      const iconTone =
      tone === 'success'
      ? 'text-[#10D6A0]'
      : tone === 'warning'
      ? 'text-amber-400'
      : tone === 'destructive'
      ? 'text-rose-400'
      : 'text-muted-foreground/70'

      const iconBg =
      tone === 'success'
      ? 'bg-[#10D6A0]/10 border-[#10D6A0]/20'
      : tone === 'warning'
      ? 'bg-amber-500/10 border-amber-500/20'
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
            <p className={cn('text-2xl sm:text-3xl font-bold tracking-tight', toneClass)}>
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

      function DetailField({label, value, mono}: {label: string; value: string; mono?: boolean }) {
  return (
      <div>
        <dt className="text-muted-foreground font-medium">{label}</dt>
        <dd className={cn('mt-0.5 text-foreground', mono && 'font-mono text-[11px] break-all')}>{value}</dd>
      </div>
      )
}

      /**
       * Runtime Events Console — Phase 7:
       * Splunk Log Observer / LiteSOC / SocTalk benchmarked event monitoring system.
       * Displays real-time WebSocket telemetry merged with initial REST history.
       *
       * SECURITY GUARANTEES:
       * 1. Only safe known fields (timestamp, event_type, secret, container, provider, status, error, user) are rendered.
       * 2. `error` strings are sanitized at backend source.
       * 3. Never renders `value` or `plaintext` fields even if present in the wire response.
       * 4. Never fabricates synthetic rotation progress stages not reported by the backend.
       */
      export function EventsContent() {
  const [history, setHistory] = useState<Event[]>([])
      const [historyLoading, setHistoryLoading] = useState(true)
      const [refreshing, setRefreshing] = useState(false)
      const [historyError, setHistoryError] = useState<string | null>(null)
      const [lastRefreshed, setLastRefreshed] = useState<Date | null>(null)

      const [search, setSearch] = useState('')
      const [statusFilter, setStatusFilter] = useState<string>('all')
        const [typeFilter, setTypeFilter] = useState<string>('all')
          const [sort, setSort] = useState<{ key: SortKey; direction: SortDirection }>({key: 'timestamp', direction: 'desc' })
          const [expanded, setExpanded] = useState<Set<string>>(new Set())

            const {events: liveEvents, connectionState } = useWebSocket('/api/events/ws')

  const load = useCallback(async () => {
              setHistoryLoading(true)
    setHistoryError(null)
            try {
      const data = await fetchEvents(50)
            setHistory(data)
            setLastRefreshed(new Date())
    } catch (err) {
              setHistoryError(err instanceof Error ? err.message : 'Failed to load events')
            } finally {
              setHistoryLoading(false)
      setRefreshing(false)
    }
  }, [])

  useEffect(() => {
              load()
            }, [load])

  const handleRefresh = () => {
              setRefreshing(true)
    load()
  }

  // Live events take priority; merge REST history without duplicates.
  const allEvents = useMemo(() => {
    const seen = new Set(liveEvents.map(eventKey))
    return [...liveEvents, ...history.filter((e) => !seen.has(eventKey(e)))]
  }, [liveEvents, history])

            const loading = historyLoading && allEvents.length === 0

            const statuses = useMemo(
    () => Array.from(new Set(allEvents.map((e) => e.status).filter((s): s is string => Boolean(s)))).sort(),
            [allEvents]
            )
            const eventTypes = useMemo(
    () => Array.from(new Set(allEvents.map((e) => e.event_type).filter((t): t is string => Boolean(t)))).sort(),
            [allEvents]
            )

            // Derived telemetry metrics for the KPI overview cards
            const criticalCount = useMemo(
    () =>
      allEvents.filter((e) => {
        const s = (e.status ?? '').toLowerCase()
            const t = (e.event_type ?? '').toLowerCase()
            return s.includes('fail') || s.includes('error') || s.includes('critical') || t.includes('fail')
      }).length,
            [allEvents]
            )

            const warningCount = useMemo(
    () =>
      allEvents.filter((e) => {
        const s = (e.status ?? '').toLowerCase()
            const t = (e.event_type ?? '').toLowerCase()
            return (
            (s.includes('warn') || s.includes('degrad') || t.includes('degrad')) &&
            !s.includes('fail') &&
            !s.includes('error')
            )
      }).length,
            [allEvents]
            )

            const successCount = useMemo(
    () =>
      allEvents.filter((e) => {
        const s = (e.status ?? '').toLowerCase()
            const t = (e.event_type ?? '').toLowerCase()
            return (
            s.includes('success') ||
            s.includes('info') ||
            s.includes('ok') ||
            t.includes('succeed')
            )
      }).length,
            [allEvents]
            )

            const filtersActive = statusFilter !== 'all' || typeFilter !== 'all' || search.trim() !== ''
  const clearFilters = () => {
              setSearch('')
    setStatusFilter('all')
            setTypeFilter('all')
  }

  const filteredEvents = useMemo(() => {
    const query = search.trim().toLowerCase()
    return allEvents.filter((e) => {
      if (statusFilter !== 'all' && e.status !== statusFilter) return false
            if (typeFilter !== 'all' && e.event_type !== typeFilter) return false
            if (!query) return true
            const haystack = [e.event_type, e.secret, e.container, e.provider, e.error]
            .filter(Boolean)
            .join(' ')
            .toLowerCase()
            return haystack.includes(query)
    })
  }, [allEvents, search, statusFilter, typeFilter])

  const sortedEvents = useMemo(() => {
    const list = [...filteredEvents]
            const {key, direction} = sort
            const dir = direction === 'asc' ? 1 : -1
    list.sort((a, b) => {
      switch (key) {
        case 'timestamp':
            return (a.timestamp < b.timestamp ? -1 : 1) * dir
            case 'event_type':
            return (a.event_type ?? '').localeCompare(b.event_type ?? '') * dir
            case 'status':
            return (a.status ?? '').localeCompare(b.status ?? '') * dir
            case 'resource':
            return (a.secret ?? a.container ?? '').localeCompare(b.secret ?? b.container ?? '') * dir
            default:
            return 0
      }
    })
            return list
  }, [filteredEvents, sort])

            function toggleSort(key: SortKey) {
    setSort((s) =>
            s.key === key
            ? {key, direction: s.direction === 'asc' ? 'desc' : 'asc' }
            : {key, direction: key === 'timestamp' ? 'desc' : 'asc' }
            )
  }

            function toggleExpanded(key: string) {
              setExpanded((prev) => {
                const next = new Set(prev)
                if (next.has(key)) next.delete(key)
                else next.add(key)
                return next
              })
            }

            return (
                  <div className="w-full max-w-[1440px] mx-auto px-6 lg:px-8 py-6 space-y-6">
                    {/* Page Header */}
                    <header className="space-y-4 border-b border-border/70 pb-5">
                      <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
                        <div>
                          <div className="flex flex-wrap items-center gap-2.5">
                            <h1 className="text-2xl font-bold tracking-tight text-foreground">Events</h1>
                            <span className="rounded-md border border-border/60 bg-secondary/60 px-2 py-0.5 text-[11px] font-mono text-muted-foreground">
                              {allEvents.length} Recorded
                            </span>
                            <div className="flex items-center gap-1.5">
                              <StatusBadge
                                status={connectionState}
                                tone={
                                  connectionState === 'connected'
                                    ? 'success'
                                    : connectionState === 'reconnecting'
                                      ? 'warning'
                                      : 'destructive'
                                }
                                data-testid="ws-connection-state"
                              />
                            </div>
                          </div>
                          <p className="mt-1 text-xs sm:text-sm text-muted-foreground">
                            Live operational telemetry, lifecycle transitions, and rotation auditing.
                          </p>
                        </div>

                        <div className="flex flex-wrap items-center gap-3">
                          <div className="text-xs font-mono text-muted-foreground/70">
                            {lastRefreshed ? `Updated ${formatDistanceToNow(lastRefreshed, { addSuffix: true })}` : 'Live Stream'}
                          </div>
                          <Button
                            variant="outline"
                            size="sm"
                            onClick={handleRefresh}
                            disabled={refreshing || historyLoading}
                            className="h-8 gap-1.5 border-border/70 bg-card/60 text-xs text-foreground hover:bg-accent hover:text-accent-foreground"
                          >
                            <RefreshCcw className={cn('h-3.5 w-3.5', refreshing && 'animate-spin')} />
                            Refresh
                          </Button>
                        </div>
                      </div>

                          {/* Security Assurance Banner */}
                          <div className="flex items-start gap-3 rounded-lg border border-violet-500/20 bg-violet-500/5 px-4 py-3 text-xs text-muted-foreground">
                            <ShieldCheck className="h-4 w-4 shrink-0 text-violet-400 mt-0.5" />
                            <div className="space-y-0.5">
                              <p className="font-medium text-foreground">
                                Cryptographic &amp; Operational Telemetry Stream
                              </p>
                              <p className="leading-relaxed">
                                DSO captures operational lifecycle transitions, secret rotations, and container injection telemetry. Plaintext secret values and credentials are never captured, stored, or emitted in telemetry streams.
                              </p>
                            </div>
                          </div>
                        </header>

                            {/* Loading State */}
                            {loading && (
                              <div data-testid="events-loading" aria-busy="true">
                                <span className="sr-only">Loading events</span>
                                <Card className="border-border/80 bg-card/75">
                                  <CardContent className="space-y-4 p-6">
                                    <Skeleton className="h-8 w-64" />
                                    <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-4">
                                      <Skeleton className="h-24 w-full" />
                                      <Skeleton className="h-24 w-full" />
                                      <Skeleton className="h-24 w-full" />
                                      <Skeleton className="h-24 w-full" />
                                    </div>
                                    <Skeleton className="h-10 w-full" />
                                    {Array.from({ length: 6 }).map((_, i) => (
                                      <Skeleton key={i} className="h-12 w-full" />
                                    ))}
                                  </CardContent>
                                </Card>
                              </div>
                            )}

                            {/* Error State */}
                            {!loading && historyError && allEvents.length === 0 && (
                              <div
                                data-testid="events-error"
                                role="alert"
                                aria-live="assertive"
                                className="rounded-lg border border-red-500/25 bg-red-500/10 px-4 py-3 text-sm text-red-400"
                              >
                                <p className="font-medium">Unable to load events</p>
                                <p className="mt-0.5 flex items-center justify-between gap-3 text-red-400/80">
                                  <span>DSO could not retrieve runtime events.</span>
                                  <Button
                                    variant="link"
                                    size="sm"
                                    onClick={load}
                                    className="h-auto flex-shrink-0 p-0 text-red-300 hover:text-red-200"
                                  >
                                    Retry
                                  </Button>
                                </p>
                              </div>
                            )}

                            {/* Main Events Workspace */}
                            {!loading && (!historyError || allEvents.length > 0) && (
                              <div className="space-y-6">
                                {/* KPI Overview Cards */}
                                <section aria-labelledby="events-overview-heading" className="space-y-3">
                                  <h2 id="events-overview-heading" className="sr-only">
                                    Events Telemetry Overview
                                  </h2>
                                  <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-4">
                                    <StatTile
                                      label="Total Events"
                                      value={allEvents.length}
                                      icon={Activity}
                                      tone="default"
                                      description="Recorded runtime occurrences"
                                    />
                                    <StatTile
                                      label="Failures / Errors"
                                      value={criticalCount}
                                      icon={AlertCircle}
                                      tone={criticalCount > 0 ? 'destructive' : 'neutral'}
                                      description="Anomalies and failed operations"
                                    />
                                    <StatTile
                                      label="Warnings / Degraded"
                                      value={warningCount}
                                      icon={AlertTriangle}
                                      tone={warningCount > 0 ? 'warning' : 'neutral'}
                                      description="Degraded states and warnings"
                                    />
                                    <StatTile
                                      label="Successful Operations"
                                      value={successCount}
                                      icon={CheckCircle2}
                                      tone={successCount > 0 ? 'success' : 'neutral'}
                                      description="Normal lifecycle transitions"
                                    />
                                  </div>
                                </section>

                                {/* Events Data Grid Card */}
                                <Card data-testid="events-content" className="border-border/80 bg-card/75 overflow-hidden">
                                  {allEvents.length > 0 && (
                                      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border/70 p-4 bg-secondary/15">
                                        <div className="flex flex-1 flex-wrap items-center gap-3">
                                          <div className="relative w-full sm:w-72">
                                            <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
                                            <Input
                                              data-testid="events-search"
                                              aria-label="Search events by type, resource, or message"
                                              placeholder="Search events by resource, error, or type..."
                                              value={search}
                                              onChange={(e) => setSearch(e.target.value)}
                                              className="h-8 pl-8 text-xs bg-card/80 border-border/70"
                                            />
                                          </div>

                                          {statuses.length > 1 && (
                                            <select
                                              aria-label="Filter by status"
                                              data-testid="filter-status"
                                              value={statusFilter}
                                              onChange={(e) => setStatusFilter(e.target.value)}
                                              className={selectClass}
                                            >
                                              <option value="all">All statuses</option>
                                              {statuses.map((s) => (
                                                <option key={s} value={s}>
                                                  {s}
                                                </option>
                                              ))}
                                            </select>
                                          )}

                                          {eventTypes.length > 1 && (
                                            <select
                                              aria-label="Filter by event type"
                                              data-testid="filter-event-type"
                                              value={typeFilter}
                                              onChange={(e) => setTypeFilter(e.target.value)}
                                              className={selectClass}
                                            >
                                              <option value="all">All event types</option>
                                              {eventTypes.map((t) => (
                                                <option key={t} value={t}>
                                                  {t.replace(/_/g, ' ')}
                                                </option>
                                              ))}
                                            </select>
                                          )}
                                        </div>

                                        <div className="flex items-center gap-3">
                                          <span className="text-xs font-mono text-muted-foreground">
                                            Showing {sortedEvents.length} of {allEvents.length} events
                                          </span>
                                          {filtersActive && (
                                            <button
                                              type="button"
                                              data-testid="clear-filters"
                                              onClick={clearFilters}
                                              className="flex items-center gap-1 rounded-md px-2.5 py-1 text-xs text-muted-foreground hover:bg-accent hover:text-accent-foreground border border-border/60 transition-colors"
                                            >
                                              <X className="h-3 w-3" />
                                              Clear filters
                                            </button>
                                          )}
                                        </div>
                                      </div>
            )}

                                      <CardContent className="p-0">
                                        {allEvents.length === 0 ? (
                                          <EmptyState
                                            data-testid="events-empty"
                                            icon={Bell}
                                            title="No recent events"
                                            description="DSO runtime activity will appear here as containers, secrets, and rotations are processed."
                                          />
                                        ) : sortedEvents.length === 0 ? (
                                          <EmptyState
                                            data-testid="events-no-match"
                                            icon={Search}
                                            title={search.trim() ? `No events match "${search.trim()}"` : 'No events match the selected filters'}
                                            description="Try adjusting your search query or reset the filter controls to display all recorded runtime events."
                                          />
                                        ) : (
                <div className="overflow-x-auto">
                  <Table aria-label="Runtime events">
                    <caption className="sr-only">Runtime events</caption>
                    <TableHeader>
                      <TableRow className="border-b border-border/80 hover:bg-transparent bg-secondary/10">
                        <TableHead className="w-8" />
                        <TableHead className="w-40">
                          <SortButton
                            label="Time"
                            active={sort.key === 'timestamp'}
                            direction={sort.direction}
                            onClick={() => toggleSort('timestamp')}
                          />
                        </TableHead>
                        <TableHead>
                          <SortButton
                            label="Event"
                            active={sort.key === 'event_type'}
                            direction={sort.direction}
                            onClick={() => toggleSort('event_type')}
                          />
                        </TableHead>
                        <TableHead className="hidden sm:table-cell">
                          <SortButton
                            label="Resource"
                            active={sort.key === 'resource'}
                            direction={sort.direction}
                            onClick={() => toggleSort('resource')}
                          />
                        </TableHead>
                        <TableHead className="hidden md:table-cell w-36">
                          Provider
                        </TableHead>
                        <TableHead className="w-32">
                          <SortButton
                            label="Status"
                            active={sort.key === 'status'}
                            direction={sort.direction}
                            onClick={() => toggleSort('status')}
                          />
                        </TableHead>
                      </TableRow>
                    </TableHeader>
                    <TableBody>
                      {sortedEvents.map((ev) => {
                        const key = eventKey(ev)
                        const isOpen = expanded.has(key)
                        return (
                          <EventRow
                            key={key}
                            event={ev}
                            rowKey={key}
                            isOpen={isOpen}
                            onToggle={() => toggleExpanded(key)}
                          />
                        )
                      })}
                    </TableBody>
                  </Table>
                </div>
                                        )}
                                      </CardContent>
                                    </Card>
        </div>
                        )}
                      </div>
                    )
                    }

                    function EventRow({
                      event: ev,
                    rowKey,
                    isOpen,
                    onToggle,
}: {
                      event: Event
                    rowKey: string
                    isOpen: boolean
  onToggle: () => void
}) {
                    const label = (ev.event_type ?? 'event').replace(/_/g, ' ')

                    return (
    <>
                        <TableRow
                          className="cursor-pointer hover:bg-accent/40 border-b border-border/60 transition-colors"
                          onClick={onToggle}
                        >
                          <TableCell className="w-8 pr-0">
                            <button
                              type="button"
                              aria-expanded={isOpen}
                              aria-label={isOpen ? `Collapse details for ${label}` : `Expand details for ${label}`}
                              className="flex h-5 w-5 items-center justify-center text-muted-foreground hover:text-foreground transition-colors"
                              onClick={(e) => {
                                e.stopPropagation()
                                onToggle()
                              }}
                            >
                              {isOpen ? <ChevronDown className="h-3.5 w-3.5" /> : <ChevronRight className="h-3.5 w-3.5" />}
                            </button>
                          </TableCell>
                          <TableCell>
                            <RelativeTime iso={ev.timestamp} />
                          </TableCell>
                          <TableCell className="capitalize font-medium text-foreground">
                            <span className="inline-flex items-center gap-1.5">
                              {label}
                            </span>
                          </TableCell>
                          <TableCell className="hidden sm:table-cell text-muted-foreground">
                            {ev.secret ? (
                              <span className="inline-flex items-center gap-1.5 font-mono text-xs text-foreground">
                                <KeyRound className="h-3 w-3 text-violet-400 shrink-0" />
                                {ev.secret}
                              </span>
                            ) : ev.container ? (
                              <span className="inline-flex items-center gap-1.5 font-mono text-xs text-muted-foreground">
                                <Boxes className="h-3 w-3 text-teal-400 shrink-0" />
                                {displayResource(ev.container)}
                              </span>
                            ) : (
                              <span className="text-muted-foreground/60">—</span>
                            )}
                          </TableCell>
                          <TableCell className="hidden md:table-cell">
                            {ev.provider ? (
                              <span className="inline-flex items-center gap-1.5 rounded-md border border-border/60 bg-secondary/50 px-2 py-0.5 text-[11px] font-mono text-muted-foreground">
                                <ProviderIcon provider={ev.provider} className="h-3 w-3 text-violet-400" />
                                {ev.provider}
                              </span>
                            ) : (
                              <span className="text-muted-foreground/60 text-xs">—</span>
                            )}
                          </TableCell>
                          <TableCell>
                            {ev.status ? (
                              <StatusBadge status={ev.status} />
                            ) : (
                              <span className="text-xs text-muted-foreground/60">Not available</span>
                            )}
                          </TableCell>
                        </TableRow>

                        {/* Expandable Detail Drawer */}
                        {isOpen && (
                                <TableRow className="hover:bg-transparent bg-secondary/20 border-b border-border/80" data-testid={`event-detail-${rowKey}`}>
                                  <TableCell colSpan={6} className="p-4 sm:p-5">
                                    <div className="space-y-4 rounded-lg border border-border/70 bg-card/90 p-4 shadow-inner">
                                      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border/60 pb-3">
                                        <div className="flex flex-wrap items-center gap-2">
                                          <span className="rounded-md border border-violet-500/30 bg-violet-500/10 px-2.5 py-0.5 text-xs font-semibold capitalize text-violet-300">
                                            {label}
                                          </span>
                                          {ev.status && <StatusBadge status={ev.status} />}
                                          {ev.provider && (
                                            <span className="inline-flex items-center gap-1 rounded-md border border-border/60 bg-secondary/60 px-2 py-0.5 text-xs font-mono text-muted-foreground">
                                              <ProviderIcon provider={ev.provider} className="h-3 w-3 text-violet-400" />
                                              {ev.provider}
                                            </span>
                                          )}
                                        </div>
                                        <div className="text-xs font-mono text-muted-foreground">
                                          {new Date(ev.timestamp).toLocaleString()}
                                        </div>
                                      </div>

                                      {ev.error && (
                <div className="rounded-md border border-rose-500/30 bg-rose-500/10 p-3 text-xs text-rose-300 flex items-start gap-2.5">
                  <AlertCircle className="h-4 w-4 shrink-0 text-rose-400 mt-0.5" />
                  <div className="space-y-0.5">
                    <p className="font-semibold text-rose-300">Message</p>
                    <p className="font-mono text-[11px] leading-relaxed text-rose-200 break-words">{ev.error}</p>
                  </div>
                </div>
              )}

              <dl className="grid grid-cols-2 gap-x-6 gap-y-3 text-xs sm:grid-cols-4">
                <DetailField label="Timestamp" value={new Date(ev.timestamp).toLocaleString()} />
                <DetailField label="Event type" value={ev.event_type ?? 'Not available'} />
                {ev.secret && <DetailField label="Secret" value={ev.secret} />}
                {ev.container && <DetailField label="Container" value={ev.container} mono />}
                {ev.provider && <DetailField label="Provider" value={ev.provider} />}
                <DetailField label="Status" value={ev.status ?? 'Not available'} />
                {ev.user && <DetailField label="User" value={ev.user} />}
              </dl>

              <div className="flex items-center gap-2 pt-2 border-t border-border/50 text-[11px] text-muted-foreground/75">
                <ShieldCheck className="h-3.5 w-3.5 text-emerald-400 shrink-0" />
                <span>DSO Telemetry Assurance: Raw credentials and plaintext values are strictly excluded from event logs.</span>
              </div>
            </div>
                                  </TableCell>
                                </TableRow>
      )}
                              </>
                              )
}
