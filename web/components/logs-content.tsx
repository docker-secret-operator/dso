'use client'

import React, { useCallback, useEffect, useMemo, useState } from 'react'
import Link from 'next/link'
import { formatDistanceToNow } from 'date-fns'
import {
  Activity,
  AlertCircle,
  AlertTriangle,
  ArrowRight,
  BellRing,
  CheckCircle2,
  ChevronDown,
  ChevronUp,
  Container,
  ExternalLink,
  KeyRound,
  Radio,
  Search,
  ShieldAlert,
  ShieldCheck,
  Terminal,
  X,
  XCircle,
} from 'lucide-react'

import {
  fetchLogs,
  classifyLogLevel,
  getLogComponent,
  getLogMessage,
  getLogResource,
  type LogLevel,
} from '@/lib/api/logs'
import type { Event } from '@/hooks/useWebSocket'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { PageContainer, PageHeader, RefreshControl } from '@/components/page-header'
import { Table, TableHeader, TableBody, TableRow, TableHead, TableCell } from '@/components/ui/table'
import { useToast } from '@/components/toast-provider'
import { cn } from '@/lib/utils'

function formatExactDate(isoString?: string): string {
  if (!isoString) return 'Not available'
  try {
    const d = new Date(isoString)
    return isNaN(d.getTime()) ? isoString : d.toLocaleString()
  } catch {
    return isoString
  }
}

function formatRelativeTime(isoString?: string): string {
  if (!isoString) return ''
  try {
    const d = new Date(isoString)
    return isNaN(d.getTime()) ? '' : formatDistanceToNow(d, { addSuffix: true })
  } catch {
    return ''
  }
}

function LogLevelBadge({ level }: { level: LogLevel }) {
  if (level === 'error') {
    return (
      <Badge variant="destructive" className="capitalize text-[11px] font-mono tracking-tight font-medium gap-1">
        <XCircle className="h-3 w-3" strokeWidth={2} />
        ERROR
      </Badge>
    )
  }
  if (level === 'warn') {
    return (
      <Badge variant="warning" className="capitalize text-[11px] font-mono tracking-tight font-medium gap-1">
        <AlertTriangle className="h-3 w-3" strokeWidth={2} />
        WARN
      </Badge>
    )
  }
  return (
    <Badge
      variant="secondary"
      className="capitalize text-[11px] font-mono tracking-tight font-medium gap-1 text-sky-400 border-sky-500/20 bg-sky-500/10"
    >
      <CheckCircle2 className="h-3 w-3" strokeWidth={2} />
      INFO
    </Badge>
  )
}

function SummaryStatCard({
  title,
  value,
  description,
  icon: Icon,
  tone = 'neutral',
}: {
  title: string
  value: number | null
  description: string
  icon: typeof ShieldAlert
  tone?: 'neutral' | 'success' | 'warning' | 'destructive'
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
          : 'text-violet-400'

  const iconBg =
    tone === 'success'
      ? 'bg-[#10D6A0]/10 border-[#10D6A0]/20'
      : tone === 'warning'
        ? 'bg-amber-500/10 border-amber-500/20'
        : tone === 'destructive'
          ? 'bg-rose-500/10 border-rose-500/20'
          : 'bg-violet-500/10 border-violet-500/20'

  return (
    <Card className="h-full flex flex-col justify-between border-border/80 bg-card/75 hover:border-border transition-all">
      <CardHeader className="flex-row items-center justify-between space-y-0 p-4 pb-2">
        <CardTitle className="text-xs font-semibold uppercase tracking-wider text-muted-foreground/80">
          {title}
        </CardTitle>
        <div className={cn('flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border shadow-xs', iconBg)}>
          <Icon className={cn('h-4 w-4', iconTone)} />
        </div>
      </CardHeader>
      <CardContent className="flex flex-col justify-between flex-1 p-4 pt-1">
        <div className="space-y-1">
          <p className={cn('text-2xl sm:text-3xl font-bold tracking-tight', toneClass)}>
            {value === null ? '—' : value}
          </p>
          <p className="text-xs text-muted-foreground leading-relaxed">{description}</p>
        </div>
      </CardContent>
    </Card>
  )
}

function DetailField({
  label,
  value,
  mono,
  children,
}: {
  label: string
  value?: React.ReactNode
  mono?: boolean
  children?: React.ReactNode
}) {
  return (
    <div>
      <dt className="text-muted-foreground font-medium text-[11px] uppercase tracking-wider">{label}</dt>
      <dd className={cn('mt-1 text-foreground', mono && 'font-mono text-[12px] break-all')}>
        {children ?? value ?? 'Not available'}
      </dd>
    </div>
  )
}

/**
 * Phase 11: Logs Console (/logs)
 *
 * Enterprise-grade diagnostic log viewer benchmarked against Grafana Loki and Datadog Logs.
 * Integrates directly with DSO's runtime EventStore via GET /api/logs.
 *
 * Architectural Guarantees:
 * 1. Truthful backend reflection: Reads bounded in-memory buffer without fabricating historical persistence.
 * 2. Strict separation: Focuses purely on diagnostic telemetry and troubleshooting.
 * 3. Secret-value protection: Strips credentials and provider tokens from messages and viewer.
 * 4. Distinct operational states: Differentiates loading, empty buffer, no filter matches, and backend errors.
 */
export function LogsContent() {
  const [logs, setLogs] = useState<Event[] | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [lastUpdated, setLastUpdated] = useState<Date | null>(null)

  // Filters & Search
  const [searchQuery, setSearchQuery] = useState('')
  const [levelFilter, setLevelFilter] = useState<'all' | 'error' | 'warn' | 'info'>('all')
  const [componentFilter, setComponentFilter] = useState('all')
  const [timeFilter, setTimeFilter] = useState<'all' | '15m' | '1h' | '24h'>('all')
  const [expandedLogId, setExpandedLogId] = useState<string | null>(null)

  const toast = useToast()

  const loadLogs = useCallback(
    async (isManualRefresh = false) => {
      setLoading(true)
      setError(null)
      try {
        const data = await fetchLogs(100)
        setLogs(data)
        setLastUpdated(new Date())
        if (isManualRefresh) {
          toast.success('Logs refreshed', `Loaded ${data.length} buffer entries.`)
        }
      } catch (err) {
        const message = err instanceof Error ? err.message : 'Failed to load logs'
        setError(message)
        setLogs(null)
        toast.error('Logs unavailable', message)
      } finally {
        setLoading(false)
      }
    },
    [toast]
  )

  useEffect(() => {
    let cancelled = false
    ;(async () => {
      try {
        const data = await fetchLogs(100)
        if (!cancelled) {
          setLogs(data)
          setLastUpdated(new Date())
          setError(null)
        }
      } catch (err) {
        if (!cancelled) {
          const message = err instanceof Error ? err.message : 'Failed to load logs'
          setError(message)
          setLogs(null)
          toast.error('Logs unavailable', message)
        }
      } finally {
        if (!cancelled) {
          setLoading(false)
        }
      }
    })()

    return () => {
      cancelled = true
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps -- toast identity is stable
  }, [])

  // Metrics computation based on real log entries
  const metrics = useMemo(() => {
    if (!logs) {
      return { total: null, errors: null, warnings: null, info: null }
    }

    let errors = 0
    let warnings = 0
    let info = 0

    for (const log of logs) {
      const lvl = classifyLogLevel(log)
      if (lvl === 'error') errors++
      else if (lvl === 'warn') warnings++
      else info++
    }

    return {
      total: logs.length,
      errors,
      warnings,
      info,
    }
  }, [logs])

  // Extract unique available components from buffer
  const availableComponents = useMemo(() => {
    if (!logs) return []
    const set = new Set<string>()
    for (const log of logs) {
      set.add(getLogComponent(log))
    }
    return Array.from(set).sort()
  }, [logs])

  // Filtered log list
  const filteredLogs = useMemo(() => {
    if (!logs) return []

    const now = Date.now()
    const maxAgeMs =
      timeFilter === '15m'
        ? 15 * 60 * 1000
        : timeFilter === '1h'
          ? 60 * 60 * 1000
          : timeFilter === '24h'
            ? 24 * 60 * 60 * 1000
            : Infinity

    return logs.filter((log) => {
      // Level filter
      const lvl = classifyLogLevel(log)
      if (levelFilter !== 'all' && lvl !== levelFilter) return false

      // Component filter
      const comp = getLogComponent(log)
      if (componentFilter !== 'all' && comp !== componentFilter) return false

      // Time filter
      if (maxAgeMs !== Infinity && log.timestamp) {
        const logTime = new Date(log.timestamp).getTime()
        if (!isNaN(logTime) && now - logTime > maxAgeMs) {
          return false
        }
      }

      // Search query (case-insensitive across message, resource, component, event_type, status, error, user)
      if (searchQuery.trim()) {
        const q = searchQuery.toLowerCase().trim()
        const message = getLogMessage(log).toLowerCase()
        const resource = (getLogResource(log) ?? '').toLowerCase()
        const eventType = (log.event_type ?? '').toLowerCase()
        const status = (log.status ?? '').toLowerCase()
        const errorText = (log.error ?? '').toLowerCase()
        const user = (log.user ?? '').toLowerCase()
        const compLower = comp.toLowerCase()

        if (
          !message.includes(q) &&
          !resource.includes(q) &&
          !eventType.includes(q) &&
          !status.includes(q) &&
          !errorText.includes(q) &&
          !user.includes(q) &&
          !compLower.includes(q)
        ) {
          return false
        }
      }

      return true
    })
  }, [logs, levelFilter, componentFilter, timeFilter, searchQuery])

  const hasActiveFilters =
    searchQuery.trim() !== '' ||
    levelFilter !== 'all' ||
    componentFilter !== 'all' ||
    timeFilter !== 'all'

  const clearAllFilters = () => {
    setSearchQuery('')
    setLevelFilter('all')
    setComponentFilter('all')
    setTimeFilter('all')
  }

  const toggleExpand = (id: string) => {
    setExpandedLogId((prev) => (prev === id ? null : id))
  }

  return (
    <PageContainer>
      {/* Header & Subsystem Overview */}
      <PageHeader
        title="Logs Explorer"
        badge={
          <Badge
            variant="outline"
            className="hidden sm:inline-flex items-center gap-1.5 border-border/70 bg-secondary/50 font-mono text-[11px]"
          >
            <Radio className="h-3 w-3 text-emerald-400 animate-pulse" />
            Live Buffer
          </Badge>
        }
        description="Diagnostic messages, execution traces, and troubleshooting logs from DSO's runtime buffer."
        actions={
          <RefreshControl
            lastUpdated={lastUpdated}
            loading={loading}
            onRefresh={() => loadLogs(true)}
          />
        }
      />

      {/* Operational Architecture Badges */}
      <div className="flex flex-wrap items-center gap-2 rounded-lg border border-border/70 bg-card/50 p-2.5 text-xs text-muted-foreground -mt-2">
          <span className="font-semibold text-foreground flex items-center gap-1.5">
            <ShieldCheck className="h-4 w-4 text-emerald-400" />
            Buffer Subsystem:
          </span>
          <span className="inline-flex items-center gap-1 rounded bg-secondary/60 px-2 py-0.5 font-mono text-[11px]">
            In-Memory EventStore (100 entries)
          </span>
          <span className="inline-flex items-center gap-1 rounded bg-secondary/60 px-2 py-0.5 font-mono text-[11px]">
            /var/run/dso/events.jsonl Replay
          </span>
          <span className="hidden sm:inline-flex text-[11px] text-muted-foreground/80 ml-auto">
            Historical time-series not stored in memory
          </span>
        </div>

        {/* Summary Metric Cards */}
        <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-4">
          <SummaryStatCard
            title="Total Buffer Entries"
            value={metrics.total}
            description="Active log entries in memory ring buffer"
            icon={Terminal}
            tone="neutral"
          />
          <SummaryStatCard
            title="Errors & Failures"
            value={metrics.errors}
            description="Failed rotations, injections, and errors"
            icon={XCircle}
            tone={metrics.errors && metrics.errors > 0 ? 'destructive' : 'success'}
          />
          <SummaryStatCard
            title="Warnings & Degradations"
            value={metrics.warnings}
            description="Degraded container workloads and warnings"
            icon={AlertTriangle}
            tone={metrics.warnings && metrics.warnings > 0 ? 'warning' : 'neutral'}
          />
          <SummaryStatCard
            title="Informational Events"
            value={metrics.info}
            description="Successful rotations and normal operations"
            icon={CheckCircle2}
            tone="neutral"
          />
        </div>

        {/* Operational Subsystem Context Cards */}
        <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
          <Card className="border-border/70 bg-card/60 p-4 flex flex-col justify-between">
            <div className="space-y-1.5">
              <div className="flex items-center justify-between">
                <span className="text-xs font-semibold uppercase tracking-wider text-muted-foreground/80 flex items-center gap-1.5">
                  <Activity className="h-3.5 w-3.5 text-sky-400" />
                  Events vs Logs
                </span>
                <Badge variant="outline" className="text-[10px] font-mono">Telemetry</Badge>
              </div>
              <p className="text-xs text-muted-foreground leading-relaxed">
                Logs provide point-in-time diagnostic troubleshooting, while <code className="font-mono text-[11px] text-foreground">/events</code> streams real-time WebSocket lifecycle changes.
              </p>
            </div>
            <div className="mt-3 pt-2 border-t border-border/50">
              <Button asChild variant="ghost" size="sm" className="h-7 text-xs text-primary px-0 hover:bg-transparent">
                <Link href="/events" className="inline-flex items-center gap-1">
                  Open Events Console
                  <ArrowRight className="h-3 w-3" />
                </Link>
              </Button>
            </div>
          </Card>

          <Card className="border-border/70 bg-card/60 p-4 flex flex-col justify-between">
            <div className="space-y-1.5">
              <div className="flex items-center justify-between">
                <span className="text-xs font-semibold uppercase tracking-wider text-muted-foreground/80 flex items-center gap-1.5">
                  <BellRing className="h-3.5 w-3.5 text-rose-400" />
                  Operational Alerts
                </span>
                <Badge variant="outline" className="text-[10px] font-mono">Incidents</Badge>
              </div>
              <p className="text-xs text-muted-foreground leading-relaxed">
                Critical failures in log telemetry trigger deduplicated operational alerts in <code className="font-mono text-[11px] text-foreground">/alerts</code> with automatic flap suppression.
              </p>
            </div>
            <div className="mt-3 pt-2 border-t border-border/50">
              <Button asChild variant="ghost" size="sm" className="h-7 text-xs text-primary px-0 hover:bg-transparent">
                <Link href="/alerts" className="inline-flex items-center gap-1">
                  View Active Alerts
                  <ArrowRight className="h-3 w-3" />
                </Link>
              </Button>
            </div>
          </Card>

          <Card className="border-border/70 bg-card/60 p-4 flex flex-col justify-between">
            <div className="space-y-1.5">
              <div className="flex items-center justify-between">
                <span className="text-xs font-semibold uppercase tracking-wider text-muted-foreground/80 flex items-center gap-1.5">
                  <ShieldCheck className="h-3.5 w-3.5 text-[#10D6A0]" />
                  Audit & Compliance
                </span>
                <Badge variant="outline" className="text-[10px] font-mono">Evidence</Badge>
              </div>
              <p className="text-xs text-muted-foreground leading-relaxed">
                For security accountability and durable audit trail verification, inspect cryptographic chain proofs at <code className="font-mono text-[11px] text-foreground">/audit</code>.
              </p>
            </div>
            <div className="mt-3 pt-2 border-t border-border/50">
              <Button asChild variant="ghost" size="sm" className="h-7 text-xs text-primary px-0 hover:bg-transparent">
                <Link href="/audit" className="inline-flex items-center gap-1">
                  Inspect Audit Trail
                  <ArrowRight className="h-3 w-3" />
                </Link>
              </Button>
            </div>
          </Card>
        </div>

        {/* Loading Skeleton */}
        {loading && (
          <Card data-testid="logs-loading" className="divide-y divide-border overflow-hidden">
            <div className="p-4 space-y-3">
              <Skeleton className="h-8 w-1/3" />
              <Skeleton className="h-4 w-2/3" />
            </div>
            {Array.from({ length: 5 }).map((_, i) => (
              <div key={i} className="flex items-center justify-between px-5 py-4">
                <div className="space-y-2">
                  <Skeleton className="h-4 w-64" />
                  <Skeleton className="h-3 w-40" />
                </div>
                <Skeleton className="h-6 w-20" />
              </div>
            ))}
          </Card>
        )}

        {/* Error State Banner */}
        {!loading && error && (
          <div
            data-testid="logs-error"
            className="rounded-lg border border-red-500/30 bg-red-500/10 p-4 text-sm text-red-400 space-y-2"
          >
            <div className="flex items-center gap-2 font-semibold text-red-300">
              <AlertCircle className="h-5 w-5 text-red-400 shrink-0" />
              Logs Subsystem Unavailable
            </div>
            <p className="text-xs leading-relaxed text-red-300/90 pl-7">{error}</p>
            <div className="pl-7 pt-1">
              <Button
                variant="outline"
                size="sm"
                onClick={() => loadLogs(true)}
                className="h-7 text-xs border-red-500/40 text-red-300 hover:bg-red-500/20"
              >
                Retry Request
              </Button>
            </div>
          </div>
        )}

        {/* Main Content Area */}
        {!loading && !error && logs && (
          <Card className="border-border/80 overflow-hidden shadow-xs">
            {/* Filter & Search Bar */}
            <div className="border-b border-border/70 bg-card/90 p-4 space-y-3">
              <div className="flex flex-col sm:flex-row items-stretch sm:items-center justify-between gap-3">
                <div className="relative flex-1">
                  <Search className="absolute left-3 top-1/2 -translate-y-1/2 h-4 w-4 text-muted-foreground" />
                  <Input
                    data-testid="logs-search-input"
                    placeholder="Search by message, resource, component, error, or user..."
                    value={searchQuery}
                    onChange={(e) => setSearchQuery(e.target.value)}
                    className="pl-9 h-9 text-xs bg-secondary/60 border-border/70"
                  />
                  {searchQuery && (
                    <button
                      type="button"
                      onClick={() => setSearchQuery('')}
                      aria-label="Clear search query"
                      className="absolute right-2.5 top-1/2 -translate-y-1/2 text-muted-foreground hover:text-foreground"
                    >
                      <X className="h-3.5 w-3.5" />
                    </button>
                  )}
                </div>

                <div className="flex flex-wrap items-center gap-2 text-xs">
                  {/* Severity Level Filter */}
                  <select
                    data-testid="logs-level-filter"
                    aria-label="Filter by log level"
                    value={levelFilter}
                    onChange={(e) => setLevelFilter(e.target.value as typeof levelFilter)}
                    className="h-9 rounded-lg border border-border/70 bg-secondary/60 px-2.5 text-xs text-foreground focus:outline-none focus:ring-1 focus:ring-primary/40"
                  >
                    <option value="all">All Levels</option>
                    <option value="error">Error Only</option>
                    <option value="warn">Warn Only</option>
                    <option value="info">Info Only</option>
                  </select>

                  {/* Component Filter */}
                  <select
                    data-testid="logs-source-filter"
                    aria-label="Filter by component"
                    value={componentFilter}
                    onChange={(e) => setComponentFilter(e.target.value)}
                    className="h-9 rounded-lg border border-border/70 bg-secondary/60 px-2.5 text-xs text-foreground focus:outline-none focus:ring-1 focus:ring-primary/40"
                  >
                    <option value="all">All Components</option>
                    {availableComponents.map((comp) => (
                      <option key={comp} value={comp}>
                        {comp}
                      </option>
                    ))}
                  </select>

                  {/* Time Filter */}
                  <select
                    data-testid="logs-time-filter"
                    aria-label="Filter by time range"
                    value={timeFilter}
                    onChange={(e) => setTimeFilter(e.target.value as typeof timeFilter)}
                    className="h-9 rounded-lg border border-border/70 bg-secondary/60 px-2.5 text-xs text-foreground focus:outline-none focus:ring-1 focus:ring-primary/40"
                  >
                    <option value="all">All Time (Buffer)</option>
                    <option value="15m">Last 15 minutes</option>
                    <option value="1h">Last 1 hour</option>
                    <option value="24h">Last 24 hours</option>
                  </select>

                  {hasActiveFilters && (
                    <Button
                      data-testid="logs-clear-filters"
                      variant="ghost"
                      size="sm"
                      onClick={clearAllFilters}
                      className="h-9 text-xs text-muted-foreground hover:text-foreground gap-1"
                    >
                      <X className="h-3.5 w-3.5" />
                      Clear
                    </Button>
                  )}
                </div>
              </div>

              {/* Status and count banner */}
              <div className="flex items-center justify-between text-xs text-muted-foreground pt-1">
                <span data-testid="logs-count-summary">
                  Showing <span className="font-semibold text-foreground">{filteredLogs.length}</span> of{' '}
                  <span className="font-semibold text-foreground">{logs.length}</span> log entries in buffer
                </span>
                {hasActiveFilters && (
                  <span className="text-[11px] text-primary font-medium">Filter active</span>
                )}
              </div>
            </div>

            {/* Empty States */}
            {logs.length === 0 ? (
              <EmptyState
                data-testid="logs-empty-buffer"
                icon={Terminal}
                title="Log buffer is empty"
                description="No runtime events or diagnostic messages have been recorded in the current agent buffer."
              />
            ) : filteredLogs.length === 0 ? (
              <EmptyState
                data-testid="logs-empty-filter"
                icon={Search}
                title="No matching logs found"
                description="No log entries match the active search query or filter selection."
                action={
                  <Button variant="outline" size="sm" onClick={clearAllFilters} className="text-xs">
                    Reset Filter Options
                  </Button>
                }
              />
            ) : (
              /* Logs Table & Mobile View */
              <div>
                {/* Desktop View Table */}
                <div className="hidden md:block">
                  <Table aria-label="Logs inventory" regionLabel="Logs Table">
                    <TableHeader>
                      <TableRow>
                        <TableHead className="pl-5 w-24">Level</TableHead>
                        <TableHead className="w-44">Timestamp</TableHead>
                        <TableHead className="w-36">Component</TableHead>
                        <TableHead className="w-44">Resource</TableHead>
                        <TableHead>Message</TableHead>
                        <TableHead className="pr-5 w-20 text-right">Details</TableHead>
                      </TableRow>
                    </TableHeader>
                    <TableBody>
                      {filteredLogs.map((log, index) => {
                        const level = classifyLogLevel(log)
                        const component = getLogComponent(log)
                        const message = getLogMessage(log)
                        const resource = getLogResource(log)
                        const logKey = `${log.timestamp ?? 'log'}-${index}`
                        const isExpanded = expandedLogId === logKey

                        return (
                          <React.Fragment key={logKey}>
                            <TableRow
                              data-testid={`log-row-${index}`}
                              onClick={() => toggleExpand(logKey)}
                              className={cn(
                                'cursor-pointer transition-colors font-mono text-xs',
                                isExpanded ? 'bg-secondary/40' : 'hover:bg-accent/40',
                                level === 'error' && 'bg-rose-500/[0.03]'
                              )}
                            >
                              <TableCell className="pl-5">
                                <LogLevelBadge level={level} />
                              </TableCell>
                              <TableCell>
                                <div>
                                  <span className="text-foreground block font-mono text-[11px]">
                                    {formatExactDate(log.timestamp)}
                                  </span>
                                  <span className="text-muted-foreground text-[10px] block font-sans">
                                    {formatRelativeTime(log.timestamp)}
                                  </span>
                                </div>
                              </TableCell>
                              <TableCell>
                                <span className="inline-flex items-center rounded border border-border/60 bg-secondary/60 px-2 py-0.5 font-mono text-[11px] text-muted-foreground">
                                  {component}
                                </span>
                              </TableCell>
                              <TableCell>
                                {resource ? (
                                  <span className="font-mono text-xs font-semibold text-foreground truncate max-w-[170px] block">
                                    {resource}
                                  </span>
                                ) : (
                                  <span className="text-muted-foreground/60 text-xs italic">—</span>
                                )}
                              </TableCell>
                              <TableCell>
                                <p
                                  className={cn(
                                    'text-xs truncate max-w-[420px] font-mono',
                                    level === 'error' ? 'text-rose-300' : 'text-muted-foreground'
                                  )}
                                >
                                  {message}
                                </p>
                              </TableCell>
                              <TableCell className="pr-5 text-right">
                                <Button
                                  variant="ghost"
                                  size="sm"
                                  aria-label={`Toggle details for log entry ${index}`}
                                  className="h-7 w-7 p-0"
                                >
                                  {isExpanded ? (
                                    <ChevronUp className="h-4 w-4" />
                                  ) : (
                                    <ChevronDown className="h-4 w-4" />
                                  )}
                                </Button>
                              </TableCell>
                            </TableRow>

                            {/* Detail Drawer (Expanded Row) */}
                            {isExpanded && (
                              <TableRow
                                data-testid={`log-detail-${index}`}
                                className="bg-secondary/20 hover:bg-secondary/20 border-b border-border/80"
                              >
                                <TableCell colSpan={6} className="p-4 sm:p-6 font-sans">
                                  <div className="space-y-4 rounded-lg border border-border/70 bg-card/90 p-4 shadow-inner">
                                    {/* Drawer Header */}
                                    <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border/60 pb-3">
                                      <div className="flex flex-wrap items-center gap-2">
                                        <LogLevelBadge level={level} />
                                        <span className="rounded-md border border-border/60 bg-secondary/60 px-2 py-0.5 font-mono text-xs text-muted-foreground">
                                          Component: {component}
                                        </span>
                                        {log.event_type && (
                                          <span className="rounded-md border border-violet-500/30 bg-violet-500/10 px-2.5 py-0.5 text-xs font-mono font-semibold text-violet-300">
                                            {log.event_type}
                                          </span>
                                        )}
                                      </div>

                                      <Button
                                        variant="ghost"
                                        size="sm"
                                        onClick={() => toggleExpand(logKey)}
                                        aria-label="Close details"
                                        className="h-7 text-xs text-muted-foreground hover:text-foreground"
                                      >
                                        <X className="h-3.5 w-3.5 mr-1" />
                                        Close Details
                                      </Button>
                                    </div>

                                    {/* Message Callout */}
                                    <div
                                      className={cn(
                                        'rounded-md border p-3 text-xs flex items-start gap-2.5',
                                        level === 'error'
                                          ? 'border-rose-500/30 bg-rose-500/10 text-rose-300'
                                          : level === 'warn'
                                            ? 'border-amber-500/30 bg-amber-500/10 text-amber-300'
                                            : 'border-emerald-500/30 bg-emerald-500/10 text-emerald-300'
                                      )}
                                    >
                                      {level === 'error' ? (
                                        <AlertCircle className="h-4 w-4 shrink-0 text-rose-400 mt-0.5" />
                                      ) : level === 'warn' ? (
                                        <AlertTriangle className="h-4 w-4 shrink-0 text-amber-400 mt-0.5" />
                                      ) : (
                                        <CheckCircle2 className="h-4 w-4 shrink-0 text-emerald-400 mt-0.5" />
                                      )}
                                      <div className="space-y-0.5">
                                        <p className="font-semibold uppercase tracking-wider text-[11px]">
                                          Log Message
                                        </p>
                                        <p className="font-mono text-[11px] leading-relaxed break-words">
                                          {message}
                                        </p>
                                      </div>
                                    </div>

                                    {/* Operational Specification Grid */}
                                    <dl className="grid grid-cols-2 gap-x-6 gap-y-3 text-xs sm:grid-cols-4">
                                      <DetailField
                                        label="Recorded Timestamp"
                                        value={formatExactDate(log.timestamp)}
                                        mono
                                      />
                                      <DetailField label="Subsystem" value={component} mono />
                                      <DetailField label="Event Type" value={log.event_type ?? 'N/A'} mono />
                                      <DetailField label="Status Value" value={log.status ?? 'N/A'} mono />
                                      {log.secret && (
                                        <DetailField label="Secret Target" value={log.secret} mono />
                                      )}
                                      {log.container && (
                                        <DetailField label="Container Target" value={log.container} mono />
                                      )}
                                      {log.provider && (
                                        <DetailField label="Provider Backend" value={log.provider} />
                                      )}
                                      {log.user && (
                                        <DetailField label="Actor Identity" value={log.user} />
                                      )}
                                    </dl>

                                    {/* Raw Structured Entry (Safe JSON) */}
                                    <div className="pt-2 border-t border-border/50 space-y-1.5">
                                      <div className="flex items-center justify-between text-[11px] text-muted-foreground font-semibold uppercase tracking-wider">
                                        <span>Structured Payload</span>
                                        <span className="font-mono text-[10px]">JSON Payload</span>
                                      </div>
                                      <pre className="rounded-md border border-border/60 bg-secondary/40 p-3 font-mono text-[11px] text-foreground/90 overflow-x-auto max-h-48">
                                        {JSON.stringify(log, null, 2)}
                                      </pre>
                                    </div>

                                    {/* Direct Context Links */}
                                    <div className="flex flex-wrap items-center gap-2 pt-2 border-t border-border/50">
                                      {log.secret && (
                                        <Button asChild variant="outline" size="sm" className="h-8 text-xs gap-1.5">
                                          <Link href="/secrets">
                                            <KeyRound className="h-3.5 w-3.5 text-violet-400" />
                                            Inspect Secret ({log.secret})
                                            <ExternalLink className="h-3 w-3 text-muted-foreground" />
                                          </Link>
                                        </Button>
                                      )}

                                      {log.container && (
                                        <Button asChild variant="outline" size="sm" className="h-8 text-xs gap-1.5">
                                          <Link href="/containers">
                                            <Container className="h-3.5 w-3.5 text-violet-400" />
                                            Inspect Container ({log.container})
                                            <ExternalLink className="h-3 w-3 text-muted-foreground" />
                                          </Link>
                                        </Button>
                                      )}

                                      <Button asChild variant="outline" size="sm" className="h-8 text-xs gap-1.5">
                                        <Link href="/events">
                                          <Activity className="h-3.5 w-3.5 text-sky-400" />
                                          View in Event Stream
                                          <ExternalLink className="h-3 w-3 text-muted-foreground" />
                                        </Link>
                                      </Button>

                                      <Button asChild variant="outline" size="sm" className="h-8 text-xs gap-1.5">
                                        <Link href="/alerts">
                                          <BellRing className="h-3.5 w-3.5 text-rose-400" />
                                          Check Related Alerts
                                          <ExternalLink className="h-3 w-3 text-muted-foreground" />
                                        </Link>
                                      </Button>
                                    </div>

                                    {/* Telemetry Assurance Guarantee */}
                                    <div className="flex items-center gap-2 pt-2 border-t border-border/50 text-[11px] text-muted-foreground/75">
                                      <ShieldCheck className="h-3.5 w-3.5 text-emerald-400 shrink-0" />
                                      <span>
                                        DSO Telemetry Assurance: Raw credentials, secret values, and authorization tokens are strictly excluded from log records.
                                      </span>
                                    </div>
                                  </div>
                                </TableCell>
                              </TableRow>
                            )}
                          </React.Fragment>
                        )
                      })}
                    </TableBody>
                  </Table>
                </div>

                {/* Mobile View Card List (< md) */}
                <div className="block md:hidden divide-y divide-border/60">
                  {filteredLogs.map((log, index) => {
                    const level = classifyLogLevel(log)
                    const component = getLogComponent(log)
                    const message = getLogMessage(log)
                    const resource = getLogResource(log)
                    const logKey = `${log.timestamp ?? 'log'}-${index}`
                    const isExpanded = expandedLogId === logKey

                    return (
                      <div
                        key={logKey}
                        data-testid={`log-mobile-card-${index}`}
                        className={cn('p-4 space-y-3', level === 'error' && 'bg-rose-500/[0.02]')}
                      >
                        <div className="flex items-center justify-between gap-2">
                          <div className="flex items-center gap-1.5">
                            <LogLevelBadge level={level} />
                            <span className="font-mono text-[11px] rounded bg-secondary/60 px-1.5 py-0.5 text-muted-foreground">
                              {component}
                            </span>
                          </div>
                          <span className="font-mono text-[11px] text-muted-foreground">
                            {formatRelativeTime(log.timestamp)}
                          </span>
                        </div>

                        <div className="space-y-1 font-mono text-xs">
                          {resource && (
                            <div className="font-semibold text-primary truncate">{resource}</div>
                          )}
                          <p
                            className={cn(
                              'text-xs leading-relaxed break-words',
                              level === 'error' ? 'text-rose-300' : 'text-muted-foreground'
                            )}
                          >
                            {message}
                          </p>
                        </div>

                        <div className="pt-2 flex items-center justify-between border-t border-border/40 font-mono text-[11px]">
                          <span className="text-muted-foreground truncate max-w-[200px]">
                            {formatExactDate(log.timestamp)}
                          </span>
                          <Button
                            variant="ghost"
                            size="sm"
                            onClick={() => toggleExpand(logKey)}
                            className="h-7 text-xs text-primary gap-1 px-2 font-sans"
                          >
                            {isExpanded ? 'Hide Details' : 'View Details'}
                            {isExpanded ? (
                              <ChevronUp className="h-3.5 w-3.5" />
                            ) : (
                              <ChevronDown className="h-3.5 w-3.5" />
                            )}
                          </Button>
                        </div>

                        {/* Mobile Expanded Drawer */}
                        {isExpanded && (
                          <div
                            data-testid={`log-mobile-detail-${index}`}
                            className="mt-3 p-3.5 rounded-lg border border-border/70 bg-secondary/30 space-y-3 text-xs font-sans"
                          >
                            <dl className="space-y-2">
                              <DetailField label="Timestamp" value={formatExactDate(log.timestamp)} mono />
                              <DetailField label="Event Type" value={log.event_type ?? 'N/A'} mono />
                              <DetailField label="Status" value={log.status ?? 'N/A'} mono />
                              {resource && <DetailField label="Resource" value={resource} mono />}
                            </dl>

                            <div className="flex flex-col gap-2 pt-2 border-t border-border/50">
                              {log.secret && (
                                <Button asChild variant="outline" size="sm" className="h-8 text-xs justify-start gap-1.5">
                                  <Link href="/secrets">
                                    <KeyRound className="h-3.5 w-3.5 text-violet-400" />
                                    Inspect Secret in Inventory
                                  </Link>
                                </Button>
                              )}
                              {log.container && (
                                <Button asChild variant="outline" size="sm" className="h-8 text-xs justify-start gap-1.5">
                                  <Link href="/containers">
                                    <Container className="h-3.5 w-3.5 text-violet-400" />
                                    Inspect Container in Inventory
                                  </Link>
                                </Button>
                              )}
                              <Button asChild variant="outline" size="sm" className="h-8 text-xs justify-start gap-1.5">
                                <Link href="/events">
                                  <Activity className="h-3.5 w-3.5 text-sky-400" />
                                  View in Event Stream
                                </Link>
                              </Button>
                            </div>
                          </div>
                        )}
                      </div>
                    )
                  })}
                </div>
              </div>
            )}
          </Card>
        )}
    </PageContainer>
  )
}
