'use client'

import React, { useCallback, useEffect, useMemo, useState } from 'react'
import Link from 'next/link'
import { formatDistanceToNow } from 'date-fns'
import {
  Activity,
  AlertCircle,
  AlertTriangle,
  ArrowRight,
  ArrowUpRight,
  BellRing,
  CheckCircle2,
  ChevronDown,
  ChevronUp,
  Container,
  ExternalLink,
  GitCompare,
  KeyRound,
  Radio,
  Search,
  ShieldAlert,
  ShieldCheck,
  X,
  XCircle,
} from 'lucide-react'

import {
  fetchAlerts,
  classifySeverity,
  isAlertActive,
  resourceKindForAlert,
  type Alert,
} from '@/lib/api/alerts'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { StatusBadge } from '@/components/ui/status-badge'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { PageContainer, PageHeader, RefreshControl } from '@/components/page-header'
import { Table, TableHeader, TableBody, TableRow, TableHead, TableCell } from '@/components/ui/table'
import { useToast } from '@/components/toast-provider'
import { cn } from '@/lib/utils'

const TYPE_CONFIG: Record<
  string,
  { label: string; icon: typeof KeyRound; description: string }
> = {
  rotation_failed: {
    label: 'Rotation Failed',
    icon: KeyRound,
    description: 'Secret provider rotation or sync failure',
  },
  injection_failed: {
    label: 'Injection Failed',
    icon: Container,
    description: 'Secret payload delivery or signal error',
  },
  service_degraded: {
    label: 'Service Degraded',
    icon: Activity,
    description: 'Container health check or watcher degradation',
  },
}

function getTypeMeta(type: string) {
  return (
    TYPE_CONFIG[type] ?? {
      label: type.replace(/_/g, ' '),
      icon: AlertCircle,
      description: 'Operational alert event',
    }
  )
}

function formatExactDate(isoString: string): string {
  try {
    const d = new Date(isoString)
    return isNaN(d.getTime()) ? isoString : d.toLocaleString()
  } catch {
    return isoString
  }
}

function formatRelativeTime(isoString: string): string {
  try {
    const d = new Date(isoString)
    return isNaN(d.getTime()) ? '' : formatDistanceToNow(d, { addSuffix: true })
  } catch {
    return ''
  }
}

function SeverityBadge({ severity }: { severity: 'critical' | 'warning' | 'info' }) {
  if (severity === 'critical') {
    return (
      <Badge variant="destructive" className="capitalize text-[11px] font-mono tracking-tight font-medium gap-1">
        <XCircle className="h-3 w-3" strokeWidth={2} />
        Critical
      </Badge>
    )
  }
  if (severity === 'warning') {
    return (
      <Badge variant="warning" className="capitalize text-[11px] font-mono tracking-tight font-medium gap-1">
        <AlertTriangle className="h-3 w-3" strokeWidth={2} />
        Warning
      </Badge>
    )
  }
  return (
    <Badge variant="secondary" className="capitalize text-[11px] font-mono tracking-tight font-medium gap-1 text-sky-400 border-sky-500/20 bg-sky-500/10">
      <CheckCircle2 className="h-3 w-3" strokeWidth={2} />
      Info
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
 * Phase 10: Alerts Console (/alerts)
 *
 * Enterprise-grade operational alert monitoring console.
 * Integrates directly with DSO's internal/alert.Evaluator via GET /api/alerts.
 *
 * Architectural Guarantees:
 * 1. Truthful backend reflection: Never fabricates alerts or resolves alerts locally.
 * 2. Event-driven: Evaluates real runtime EventStream events (rotation_failed, signal_failed, service_degraded).
 * 3. Secret-value protection: Raw credentials, secret plaintext, and tokens are strictly excluded.
 * 4. Distinct states: Differentiates backend unavailable, empty states, and filtered empty states.
 */
export function AlertsContent() {
  const [alerts, setAlerts] = useState<Alert[] | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [lastUpdated, setLastUpdated] = useState<Date | null>(null)

  // Filters & Search
  const [searchQuery, setSearchQuery] = useState('')
  const [statusFilter, setStatusFilter] = useState<'all' | 'firing' | 'resolved'>('all')
  const [severityFilter, setSeverityFilter] = useState<'all' | 'critical' | 'warning' | 'info'>('all')
  const [typeFilter, setTypeFilter] = useState<'all' | 'rotation_failed' | 'injection_failed' | 'service_degraded'>('all')
  const [expandedAlertId, setExpandedAlertId] = useState<string | null>(null)

  const toast = useToast()

  const loadAlerts = useCallback(async (isManualRefresh = false) => {
    setLoading(true)
    setError(null)
    try {
      const res = await fetchAlerts()
      setAlerts(res.alerts ?? [])
      setLastUpdated(new Date())
      if (isManualRefresh) {
        toast.success('Alerts refreshed', `Loaded ${res.alerts.length} alert records.`)
      }
    } catch (err) {
      const message = err instanceof Error ? err.message : 'Failed to load alerts'
      setError(message)
      setAlerts(null)
      toast.error('Alerts unavailable', message)
    } finally {
      setLoading(false)
    }
  }, [toast])

  useEffect(() => {
    let cancelled = false
    ;(async () => {
      try {
        const res = await fetchAlerts()
        if (!cancelled) {
          setAlerts(res.alerts ?? [])
          setLastUpdated(new Date())
          setError(null)
        }
      } catch (err) {
        if (!cancelled) {
          const message = err instanceof Error ? err.message : 'Failed to load alerts'
          setError(message)
          setAlerts(null)
          toast.error('Alerts unavailable', message)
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

  // Metrics computation based on real alerts
  const metrics = useMemo(() => {
    if (!alerts) {
      return { totalFiring: null, criticalCount: null, warningCount: null, resolvedCount: null }
    }
    const firing = alerts.filter(isAlertActive)
    const resolved = alerts.filter((a) => !isAlertActive(a))

    const critical = firing.filter((a) => classifySeverity(a) === 'critical')
    const warning = firing.filter((a) => classifySeverity(a) === 'warning')

    return {
      totalFiring: firing.length,
      criticalCount: critical.length,
      warningCount: warning.length,
      resolvedCount: resolved.length,
    }
  }, [alerts])

  // Filtered alert list
  const filteredAlerts = useMemo(() => {
    if (!alerts) return []

    return alerts.filter((alert) => {
      // Status filter
      if (statusFilter === 'firing' && !isAlertActive(alert)) return false
      if (statusFilter === 'resolved' && isAlertActive(alert)) return false

      // Severity filter
      const sev = classifySeverity(alert)
      if (severityFilter !== 'all' && sev !== severityFilter) return false

      // Type filter
      if (typeFilter !== 'all' && alert.type !== typeFilter) return false

      // Search query (case-insensitive across ID, resource, message, dedup_key, type)
      if (searchQuery.trim()) {
        const q = searchQuery.toLowerCase().trim()
        const matchesId = alert.id.toLowerCase().includes(q)
        const matchesResource = alert.resource.toLowerCase().includes(q)
        const matchesMessage = alert.message.toLowerCase().includes(q)
        const matchesDedup = alert.dedup_key.toLowerCase().includes(q)
        const matchesType = alert.type.toLowerCase().includes(q)
        if (!matchesId && !matchesResource && !matchesMessage && !matchesDedup && !matchesType) {
          return false
        }
      }

      return true
    })
  }, [alerts, statusFilter, severityFilter, typeFilter, searchQuery])

  const hasActiveFilters =
    searchQuery.trim() !== '' ||
    statusFilter !== 'all' ||
    severityFilter !== 'all' ||
    typeFilter !== 'all'

  const clearAllFilters = () => {
    setSearchQuery('')
    setStatusFilter('all')
    setSeverityFilter('all')
    setTypeFilter('all')
  }

  const toggleExpand = (id: string) => {
    setExpandedAlertId((prev) => (prev === id ? null : id))
  }

  return (
    <PageContainer>
      {/* Header & Subsystem Status */}
      <PageHeader
        title="Alerts Console"
        badge={
          <Badge variant="outline" className="hidden sm:inline-flex items-center gap-1.5 border-border/70 bg-secondary/50 font-mono text-[11px]">
            <Radio className="h-3 w-3 text-emerald-400 animate-pulse" />
            Live Telemetry
          </Badge>
        }
        description="Deduplicated, cooldown-gated operational notifications evaluated from runtime EventStream telemetry."
        actions={
          <RefreshControl
            lastUpdated={lastUpdated}
            loading={loading}
            onRefresh={() => loadAlerts(true)}
          />
        }
      />

      {/* Operational Architecture Badges */}
      <div className="flex flex-wrap items-center gap-2 rounded-lg border border-border/70 bg-card/50 p-2.5 text-xs text-muted-foreground -mt-2">
          <span className="font-semibold text-foreground flex items-center gap-1.5">
            <ShieldCheck className="h-4 w-4 text-emerald-400" />
            Evaluator Engine:
          </span>
          <span className="inline-flex items-center gap-1 rounded bg-secondary/60 px-2 py-0.5 font-mono text-[11px]">
            In-Memory Ring Buffer (500 max)
          </span>
          <span className="inline-flex items-center gap-1 rounded bg-secondary/60 px-2 py-0.5 font-mono text-[11px]">
            5m Flap Cooldown
          </span>
          <span className="inline-flex items-center gap-1 rounded bg-secondary/60 px-2 py-0.5 font-mono text-[11px]">
            Dedup Key Partitioned
          </span>
          <span className="hidden sm:inline-flex text-[11px] text-muted-foreground/80 ml-auto">
            Historical time-series not stored
          </span>
        </div>

        {/* Severity & Incident Summary Cards */}
        <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-4">
          <SummaryStatCard
            title="Active Firing Alerts"
            value={metrics.totalFiring}
            description="Active operational incidents currently firing"
            icon={ShieldAlert}
            tone={metrics.totalFiring && metrics.totalFiring > 0 ? 'destructive' : 'success'}
          />
          <SummaryStatCard
            title="Critical Severity"
            value={metrics.criticalCount}
            description="Failed rotations and delivery errors"
            icon={XCircle}
            tone={metrics.criticalCount && metrics.criticalCount > 0 ? 'destructive' : 'neutral'}
          />
          <SummaryStatCard
            title="Warnings / Degraded"
            value={metrics.warningCount}
            description="Containers marked degraded by watcher"
            icon={AlertTriangle}
            tone={metrics.warningCount && metrics.warningCount > 0 ? 'warning' : 'neutral'}
          />
          <SummaryStatCard
            title="Resolved / Retained"
            value={metrics.resolvedCount}
            description="Recovered events retained in evaluator state"
            icon={CheckCircle2}
            tone="neutral"
          />
        </div>

        {/* Operational Context Cards for Related Systems */}
        <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
          <Card className="border-border/70 bg-card/60 p-4 flex flex-col justify-between">
            <div className="space-y-1.5">
              <div className="flex items-center justify-between">
                <span className="text-xs font-semibold uppercase tracking-wider text-muted-foreground/80 flex items-center gap-1.5">
                  <GitCompare className="h-3.5 w-3.5 text-violet-400" />
                  Configuration Drift
                </span>
                <Badge variant="outline" className="text-[10px] font-mono">Live Compare</Badge>
              </div>
              <p className="text-xs text-muted-foreground leading-relaxed">
                Drift evaluates declared secret targets against live Docker containers on demand at <code className="font-mono text-[11px] text-foreground">/drift</code>, rather than through background push alerts.
              </p>
            </div>
            <div className="mt-3 pt-2 border-t border-border/50">
              <Button asChild variant="ghost" size="sm" className="h-7 text-xs text-primary px-0 hover:bg-transparent">
                <Link href="/drift" className="inline-flex items-center gap-1">
                  Inspect Drift Status
                  <ArrowRight className="h-3 w-3" />
                </Link>
              </Button>
            </div>
          </Card>

          <Card className="border-border/70 bg-card/60 p-4 flex flex-col justify-between">
            <div className="space-y-1.5">
              <div className="flex items-center justify-between">
                <span className="text-xs font-semibold uppercase tracking-wider text-muted-foreground/80 flex items-center gap-1.5">
                  <BellRing className="h-3.5 w-3.5 text-[#10D6A0]" />
                  Notification Webhooks
                </span>
                <Badge variant="outline" className="text-[10px] font-mono">Dispatch</Badge>
              </div>
              <p className="text-xs text-muted-foreground leading-relaxed">
                Firing alerts trigger webhook and notification dispatches during live evaluation. Test active channels and destinations at <code className="font-mono text-[11px] text-foreground">/integrations</code>.
              </p>
            </div>
            <div className="mt-3 pt-2 border-t border-border/50">
              <Button asChild variant="ghost" size="sm" className="h-7 text-xs text-primary px-0 hover:bg-transparent">
                <Link href="/integrations" className="inline-flex items-center gap-1">
                  View Notification Channels
                  <ArrowRight className="h-3 w-3" />
                </Link>
              </Button>
            </div>
          </Card>

          <Card className="border-border/70 bg-card/60 p-4 flex flex-col justify-between">
            <div className="space-y-1.5">
              <div className="flex items-center justify-between">
                <span className="text-xs font-semibold uppercase tracking-wider text-muted-foreground/80 flex items-center gap-1.5">
                  <Activity className="h-3.5 w-3.5 text-sky-400" />
                  Runtime Event Stream
                </span>
                <Badge variant="outline" className="text-[10px] font-mono">Event Log</Badge>
              </div>
              <p className="text-xs text-muted-foreground leading-relaxed">
                Alerts are generated by raw runtime operational events (<code className="font-mono text-[11px] text-foreground">rotation_failed</code>, <code className="font-mono text-[11px] text-foreground">signal_failed</code>, <code className="font-mono text-[11px] text-foreground">service_degraded</code>).
              </p>
            </div>
            <div className="mt-3 pt-2 border-t border-border/50">
              <Button asChild variant="ghost" size="sm" className="h-7 text-xs text-primary px-0 hover:bg-transparent">
                <Link href="/events" className="inline-flex items-center gap-1">
                  Inspect Raw Event Stream
                  <ArrowRight className="h-3 w-3" />
                </Link>
              </Button>
            </div>
          </Card>
        </div>

        {/* Loading Skeleton */}
        {loading && (
          <Card data-testid="alerts-loading" className="divide-y divide-border overflow-hidden">
            <div className="p-4 space-y-3">
              <Skeleton className="h-8 w-1/3" />
              <Skeleton className="h-4 w-2/3" />
            </div>
            {Array.from({ length: 4 }).map((_, i) => (
              <div key={i} className="flex items-center justify-between px-5 py-4">
                <div className="space-y-2">
                  <Skeleton className="h-4 w-48" />
                  <Skeleton className="h-3 w-32" />
                </div>
                <Skeleton className="h-6 w-20" />
              </div>
            ))}
          </Card>
        )}

        {/* Error State Banner */}
        {!loading && error && (
          <div
            data-testid="alerts-error"
            className="rounded-lg border border-red-500/30 bg-red-500/10 p-4 text-sm text-red-400 space-y-2"
          >
            <div className="flex items-center gap-2 font-semibold text-red-300">
              <AlertCircle className="h-5 w-5 text-red-400 shrink-0" />
              Alert Subsystem Unavailable
            </div>
            <p className="text-xs leading-relaxed text-red-300/90 pl-7">{error}</p>
            <div className="pl-7 pt-1">
              <Button
                variant="outline"
                size="sm"
                onClick={() => loadAlerts(true)}
                className="h-7 text-xs border-red-500/40 text-red-300 hover:bg-red-500/20"
              >
                Retry Request
              </Button>
            </div>
          </div>
        )}

        {/* Main Content Area */}
        {!loading && !error && alerts && (
          <Card className="border-border/80 overflow-hidden shadow-xs">
            {/* Filter & Search Bar */}
            <div className="border-b border-border/70 bg-card/90 p-4 space-y-3">
              <div className="flex flex-col sm:flex-row items-stretch sm:items-center justify-between gap-3">
                <div className="relative flex-1">
                  <Search className="absolute left-3 top-1/2 -translate-y-1/2 h-4 w-4 text-muted-foreground" />
                  <Input
                    data-testid="alerts-search-input"
                    placeholder="Search by ID, resource, message, or dedup key..."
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
                  {/* Status Filter */}
                  <select
                    data-testid="alerts-status-filter"
                    aria-label="Filter by status"
                    value={statusFilter}
                    onChange={(e) => setStatusFilter(e.target.value as typeof statusFilter)}
                    className="h-9 rounded-lg border border-border/70 bg-secondary/60 px-2.5 text-xs text-foreground focus:outline-none focus:ring-1 focus:ring-primary/40"
                  >
                    <option value="all">All Statuses</option>
                    <option value="firing">Firing Only</option>
                    <option value="resolved">Resolved Only</option>
                  </select>

                  {/* Severity Filter */}
                  <select
                    data-testid="alerts-severity-filter"
                    aria-label="Filter by severity"
                    value={severityFilter}
                    onChange={(e) => setSeverityFilter(e.target.value as typeof severityFilter)}
                    className="h-9 rounded-lg border border-border/70 bg-secondary/60 px-2.5 text-xs text-foreground focus:outline-none focus:ring-1 focus:ring-primary/40"
                  >
                    <option value="all">All Severities</option>
                    <option value="critical">Critical</option>
                    <option value="warning">Warning</option>
                    <option value="info">Info</option>
                  </select>

                  {/* Type Filter */}
                  <select
                    data-testid="alerts-type-filter"
                    aria-label="Filter by alert type"
                    value={typeFilter}
                    onChange={(e) => setTypeFilter(e.target.value as typeof typeFilter)}
                    className="h-9 rounded-lg border border-border/70 bg-secondary/60 px-2.5 text-xs text-foreground focus:outline-none focus:ring-1 focus:ring-primary/40"
                  >
                    <option value="all">All Event Types</option>
                    <option value="rotation_failed">Rotation Failed</option>
                    <option value="injection_failed">Injection Failed</option>
                    <option value="service_degraded">Service Degraded</option>
                  </select>

                  {hasActiveFilters && (
                    <Button
                      data-testid="alerts-clear-filters"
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
                <span data-testid="alerts-count-summary">
                  Showing <span className="font-semibold text-foreground">{filteredAlerts.length}</span> of{' '}
                  <span className="font-semibold text-foreground">{alerts.length}</span> recorded alerts
                </span>
                {hasActiveFilters && (
                  <span className="text-[11px] text-primary font-medium">Filter active</span>
                )}
              </div>
            </div>

            {/* Empty States */}
            {alerts.length === 0 ? (
              <EmptyState
                data-testid="alerts-empty-state"
                icon={ShieldCheck}
                title="No active or recorded alerts"
                description="Every tracked secret rotation, injection delivery, and container workload is currently healthy."
              />
            ) : filteredAlerts.length === 0 ? (
              <EmptyState
                data-testid="alerts-empty-filter-state"
                icon={Search}
                title="No matching alerts found"
                description="No alerts match the active search query or filter selection."
                action={
                  <Button variant="outline" size="sm" onClick={clearAllFilters} className="text-xs">
                    Reset Filter Options
                  </Button>
                }
              />
            ) : (
              /* Alerts Table & Mobile List */
              <div>
                {/* Desktop View Table */}
                <div className="hidden md:block">
                  <Table aria-label="Alerts inventory" regionLabel="Alerts Table">
                    <TableHeader>
                      <TableRow>
                        <TableHead className="pl-5 w-24">Severity</TableHead>
                        <TableHead className="w-28">Status</TableHead>
                        <TableHead className="w-44">Event Type</TableHead>
                        <TableHead className="w-48">Resource</TableHead>
                        <TableHead>Message</TableHead>
                        <TableHead className="w-44">Last Triggered</TableHead>
                        <TableHead className="pr-5 w-20 text-right">Details</TableHead>
                      </TableRow>
                    </TableHeader>
                    <TableBody>
                      {filteredAlerts.map((alert) => {
                        const meta = getTypeMeta(alert.type)
                        const Icon = meta.icon
                        const severity = classifySeverity(alert)
                        const isActive = isAlertActive(alert)
                        const isExpanded = expandedAlertId === alert.id
                        const kind = resourceKindForAlert(alert.type)

                        return (
                          <React.Fragment key={alert.id}>
                            <TableRow
                              data-testid={`alert-row-${alert.id}`}
                              onClick={() => toggleExpand(alert.id)}
                              className={cn(
                                'cursor-pointer transition-colors',
                                isExpanded ? 'bg-secondary/40' : 'hover:bg-accent/40',
                                isActive && 'bg-rose-500/[0.03]'
                              )}
                            >
                              <TableCell className="pl-5">
                                <SeverityBadge severity={severity} />
                              </TableCell>
                              <TableCell>
                                <StatusBadge
                                  status={isActive ? 'Firing' : 'Resolved'}
                                  tone={isActive ? 'destructive' : 'success'}
                                />
                              </TableCell>
                              <TableCell>
                                <div className="flex items-center gap-1.5 text-xs font-medium text-foreground">
                                  <Icon className="h-3.5 w-3.5 text-muted-foreground shrink-0" />
                                  <span>{meta.label}</span>
                                </div>
                              </TableCell>
                              <TableCell>
                                <div className="flex items-center gap-1">
                                  <span className="font-mono text-xs font-semibold text-foreground truncate max-w-[180px]">
                                    {alert.resource}
                                  </span>
                                  {kind === 'secret' && (
                                    <Link
                                      href="/secrets"
                                      onClick={(e) => e.stopPropagation()}
                                      title="Inspect secret in inventory"
                                      className="text-muted-foreground hover:text-primary"
                                    >
                                      <ArrowUpRight className="h-3 w-3" />
                                    </Link>
                                  )}
                                  {kind === 'container' && (
                                    <Link
                                      href="/containers"
                                      onClick={(e) => e.stopPropagation()}
                                      title="Inspect container in inventory"
                                      className="text-muted-foreground hover:text-primary"
                                    >
                                      <ArrowUpRight className="h-3 w-3" />
                                    </Link>
                                  )}
                                </div>
                              </TableCell>
                              <TableCell>
                                <p className="text-xs text-muted-foreground truncate max-w-[340px]">
                                  {alert.message}
                                </p>
                              </TableCell>
                              <TableCell>
                                <div className="text-xs">
                                  <span className="text-foreground block font-mono text-[11px]">
                                    {formatExactDate(alert.last_triggered_at)}
                                  </span>
                                  <span className="text-muted-foreground text-[10px] block">
                                    {formatRelativeTime(alert.last_triggered_at)}
                                  </span>
                                </div>
                              </TableCell>
                              <TableCell className="pr-5 text-right">
                                <Button
                                  variant="ghost"
                                  size="sm"
                                  aria-label={`Toggle details for alert ${alert.id}`}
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
                                data-testid={`alert-detail-${alert.id}`}
                                className="bg-secondary/20 hover:bg-secondary/20 border-b border-border/80"
                              >
                                <TableCell colSpan={7} className="p-4 sm:p-6">
                                  <div className="space-y-4 rounded-lg border border-border/70 bg-card/90 p-4 shadow-inner">
                                    {/* Drawer Header */}
                                    <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border/60 pb-3">
                                      <div className="flex flex-wrap items-center gap-2">
                                        <span className="rounded-md border border-violet-500/30 bg-violet-500/10 px-2.5 py-0.5 text-xs font-mono font-semibold text-violet-300">
                                          {alert.id}
                                        </span>
                                        <SeverityBadge severity={severity} />
                                        <StatusBadge
                                          status={isActive ? 'Firing' : 'Resolved'}
                                          tone={isActive ? 'destructive' : 'success'}
                                        />
                                        <span className="rounded-md border border-border/60 bg-secondary/60 px-2 py-0.5 text-xs font-mono text-muted-foreground">
                                          {meta.label}
                                        </span>
                                      </div>

                                      <Button
                                        variant="ghost"
                                        size="sm"
                                        onClick={() => toggleExpand(alert.id)}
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
                                        isActive
                                          ? 'border-rose-500/30 bg-rose-500/10 text-rose-300'
                                          : 'border-emerald-500/30 bg-emerald-500/10 text-emerald-300'
                                      )}
                                    >
                                      {isActive ? (
                                        <AlertCircle className="h-4 w-4 shrink-0 text-rose-400 mt-0.5" />
                                      ) : (
                                        <CheckCircle2 className="h-4 w-4 shrink-0 text-emerald-400 mt-0.5" />
                                      )}
                                      <div className="space-y-0.5">
                                        <p className="font-semibold">
                                          {isActive ? 'Active Incident Notification' : 'Resolved Incident Record'}
                                        </p>
                                        <p className="font-mono text-[11px] leading-relaxed break-words">
                                          {alert.message}
                                        </p>
                                      </div>
                                    </div>

                                    {/* Operational Specification Grid */}
                                    <dl className="grid grid-cols-2 gap-x-6 gap-y-3 text-xs sm:grid-cols-4">
                                      <DetailField label="Alert Identifier" value={alert.id} mono />
                                      <DetailField label="Deduplication Key" value={alert.dedup_key} mono />
                                      <DetailField
                                        label="Target Resource"
                                        value={alert.resource}
                                        mono
                                      />
                                      <DetailField
                                        label="Resource Kind"
                                        value={kind === 'secret' ? 'Secret Target' : kind === 'container' ? 'Container Workload' : 'Generic Resource'}
                                      />
                                      <DetailField
                                        label="First Triggered"
                                        value={formatExactDate(alert.first_triggered_at)}
                                        mono
                                      />
                                      <DetailField
                                        label="Last Triggered"
                                        value={formatExactDate(alert.last_triggered_at)}
                                        mono
                                      />
                                      <DetailField
                                        label="Lifecycle Status"
                                        value={isActive ? 'Active (Firing)' : alert.resolved_at ? `Resolved at ${formatExactDate(alert.resolved_at)}` : 'Resolved'}
                                        mono
                                      />
                                      <DetailField
                                        label="Evaluator Cooldown"
                                        value="5m Deduplicated Window"
                                      />
                                    </dl>

                                    {/* Direct Context Links */}
                                    <div className="flex flex-wrap items-center gap-2 pt-2 border-t border-border/50">
                                      {kind === 'secret' && (
                                        <Button asChild variant="outline" size="sm" className="h-8 text-xs gap-1.5">
                                          <Link href="/secrets">
                                            <KeyRound className="h-3.5 w-3.5 text-violet-400" />
                                            Inspect Secret ({alert.resource})
                                            <ExternalLink className="h-3 w-3 text-muted-foreground" />
                                          </Link>
                                        </Button>
                                      )}

                                      {kind === 'container' && (
                                        <Button asChild variant="outline" size="sm" className="h-8 text-xs gap-1.5">
                                          <Link href="/containers">
                                            <Container className="h-3.5 w-3.5 text-violet-400" />
                                            Inspect Container ({alert.resource})
                                            <ExternalLink className="h-3 w-3 text-muted-foreground" />
                                          </Link>
                                        </Button>
                                      )}

                                      <Button asChild variant="outline" size="sm" className="h-8 text-xs gap-1.5">
                                        <Link href="/events">
                                          <Activity className="h-3.5 w-3.5 text-sky-400" />
                                          View Telemetry in Events Log
                                          <ExternalLink className="h-3 w-3 text-muted-foreground" />
                                        </Link>
                                      </Button>

                                      <Button asChild variant="outline" size="sm" className="h-8 text-xs gap-1.5">
                                        <Link href="/integrations">
                                          <BellRing className="h-3.5 w-3.5 text-[#10D6A0]" />
                                          Notification Integrations
                                          <ExternalLink className="h-3 w-3 text-muted-foreground" />
                                        </Link>
                                      </Button>
                                    </div>

                                    {/* Telemetry Assurance Guarantee */}
                                    <div className="flex items-center gap-2 pt-2 border-t border-border/50 text-[11px] text-muted-foreground/75">
                                      <ShieldCheck className="h-3.5 w-3.5 text-emerald-400 shrink-0" />
                                      <span>
                                        DSO Telemetry Assurance: Raw credentials, secret plaintext, and provider auth tokens are strictly excluded from alert payloads.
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
                  {filteredAlerts.map((alert) => {
                    const meta = getTypeMeta(alert.type)
                    const Icon = meta.icon
                    const severity = classifySeverity(alert)
                    const isActive = isAlertActive(alert)
                    const isExpanded = expandedAlertId === alert.id
                    const kind = resourceKindForAlert(alert.type)

                    return (
                      <div
                        key={alert.id}
                        data-testid={`alert-mobile-card-${alert.id}`}
                        className={cn('p-4 space-y-3', isActive && 'bg-rose-500/[0.02]')}
                      >
                        <div className="flex items-center justify-between gap-2">
                          <div className="flex items-center gap-1.5">
                            <SeverityBadge severity={severity} />
                            <StatusBadge
                              status={isActive ? 'Firing' : 'Resolved'}
                              tone={isActive ? 'destructive' : 'success'}
                            />
                          </div>
                          <span className="font-mono text-[11px] text-muted-foreground">
                            {formatRelativeTime(alert.last_triggered_at)}
                          </span>
                        </div>

                        <div className="space-y-1">
                          <div className="flex items-center gap-1.5 text-xs font-semibold text-foreground">
                            <Icon className="h-3.5 w-3.5 text-muted-foreground shrink-0" />
                            <span>{meta.label}</span>
                          </div>
                          <div className="font-mono text-xs font-semibold text-primary truncate">
                            {alert.resource}
                          </div>
                          <p className="text-xs text-muted-foreground leading-relaxed">
                            {alert.message}
                          </p>
                        </div>

                        <div className="pt-2 flex items-center justify-between border-t border-border/40">
                          <span className="font-mono text-[11px] text-muted-foreground">
                            {alert.id}
                          </span>
                          <Button
                            variant="ghost"
                            size="sm"
                            onClick={() => toggleExpand(alert.id)}
                            className="h-7 text-xs text-primary gap-1 px-2"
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
                            data-testid={`alert-mobile-detail-${alert.id}`}
                            className="mt-3 p-3.5 rounded-lg border border-border/70 bg-secondary/30 space-y-3 text-xs"
                          >
                            <dl className="space-y-2">
                              <DetailField label="Deduplication Key" value={alert.dedup_key} mono />
                              <DetailField label="First Triggered" value={formatExactDate(alert.first_triggered_at)} mono />
                              <DetailField label="Last Triggered" value={formatExactDate(alert.last_triggered_at)} mono />
                              <DetailField
                                label="Lifecycle"
                                value={isActive ? 'Active (Firing)' : alert.resolved_at ? `Resolved at ${formatExactDate(alert.resolved_at)}` : 'Resolved'}
                                mono
                              />
                            </dl>

                            <div className="flex flex-col gap-2 pt-2 border-t border-border/50">
                              {kind === 'secret' && (
                                <Button asChild variant="outline" size="sm" className="h-8 text-xs justify-start gap-1.5">
                                  <Link href="/secrets">
                                    <KeyRound className="h-3.5 w-3.5 text-violet-400" />
                                    Inspect Secret in Inventory
                                  </Link>
                                </Button>
                              )}
                              {kind === 'container' && (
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
                                  View Events Telemetry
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
