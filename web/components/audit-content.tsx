'use client'

import { useCallback, useEffect, useMemo, useState } from 'react'
import {
  FileClock,
  Search,
  ChevronDown,
  ChevronRight,
  ArrowUp,
  ArrowDown,
  ArrowUpDown,
  X,
  ShieldCheck,
  AlertTriangle,
  CheckCircle2,
  AlertCircle,
  RefreshCcw,
  KeyRound,
  Boxes,
  Download,
  type LucideIcon,
} from 'lucide-react'
import type { Event } from '@/hooks/useWebSocket'
import { fetchAudit, fetchAuditStatus, fetchAuditVerify, type AuditStatus, type AuditVerifyResult } from '@/lib/api/audit'
import { Card, CardHeader, CardTitle, CardContent } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { StatusBadge } from '@/components/ui/status-badge'
import { Table, TableHeader, TableBody, TableRow, TableHead, TableCell } from '@/components/ui/table'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { ProviderIcon } from '@/components/provider-icon'
import { cn } from '@/lib/utils'

type SortKey = 'timestamp' | 'user' | 'event_type' | 'status'
type SortDirection = 'asc' | 'desc'

function displayResource(value: string): string {
  return /^[0-9a-f]{20,}$/i.test(value) ? value.slice(0, 12) : value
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

function DetailField({ label, value, mono }: { label: string; value: string; mono?: boolean }) {
  return (
    <div>
      <dt className="text-muted-foreground font-medium">{label}</dt>
      <dd className={cn('mt-0.5 text-foreground', mono && 'font-mono text-[11px] break-all')}>{value}</dd>
    </div>
  )
}

/**
 * Audit Console — Phase 8:
 * Security Accountability & Cryptographic Ledger Inspection.
 *
 * CRITICAL SEPARATION OF CONCERNS:
 * 1. Runtime Audit Feed: GET /api/audit reads the in-memory EventStore. Bounded,
 *    non-persistent across restarts, displays recent security events.
 * 2. Durable Audit Ledger: Appended to /var/lib/dso/state/audit.jsonl, hash-chained via SHA-256.
 *    Verified on-demand via GET /api/audit/verify and exported via GET /api/audit/export.
 * 3. Never claims cryptographic verification for in-memory records that have not been verified.
 * 4. Never exposes plaintext secrets, credentials, or tokens.
 */
export function AuditContent() {
  const [events, setEvents] = useState<Event[]>([])
  const [loading, setLoading] = useState(true)
  const [refreshing, setRefreshing] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [search, setSearch] = useState('')
  const [statusFilter, setStatusFilter] = useState('all')
  const [typeFilter, setTypeFilter] = useState('all')
  const [sort, setSort] = useState<{ key: SortKey; direction: SortDirection }>({ key: 'timestamp', direction: 'desc' })
  const [expanded, setExpanded] = useState<Set<string>>(new Set())

  const [auditStatus, setAuditStatus] = useState<AuditStatus | null>(null)
  const [verifyResult, setVerifyResult] = useState<AuditVerifyResult | null>(null)
  const [verifying, setVerifying] = useState(false)

  const load = useCallback(async () => {
    setLoading(true)
    setError(null)
    try {
      const data = await fetchAudit(200)
      setEvents(data)
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to load audit history')
    } finally {
      setLoading(false)
      setRefreshing(false)
    }
  }, [])

  useEffect(() => {
    load()
    fetchAuditStatus().then(setAuditStatus)
  }, [load])

  const handleRefresh = () => {
    setRefreshing(true)
    load()
    fetchAuditStatus().then(setAuditStatus)
  }

  const handleVerify = async () => {
    setVerifying(true)
    try {
      const result = await fetchAuditVerify()
      setVerifyResult(result)
    } finally {
      setVerifying(false)
    }
  }

  const statuses = useMemo(
    () => Array.from(new Set(events.map((e) => e.status).filter((s): s is string => Boolean(s)))).sort(),
    [events]
  )
  const eventTypes = useMemo(
    () => Array.from(new Set(events.map((e) => e.event_type).filter((t): t is string => Boolean(t)))).sort(),
    [events]
  )

  const filtersActive = statusFilter !== 'all' || typeFilter !== 'all' || search.trim() !== ''
  const clearFilters = () => {
    setSearch('')
    setStatusFilter('all')
    setTypeFilter('all')
  }

  const filtered = useMemo(() => {
    const query = search.trim().toLowerCase()
    return events.filter((ev) => {
      if (statusFilter !== 'all' && ev.status !== statusFilter) return false
      if (typeFilter !== 'all' && ev.event_type !== typeFilter) return false
      if (!query) return true
      const haystack = [ev.event_type, ev.secret, ev.container, ev.user, ev.provider, ev.error]
        .filter(Boolean)
        .join(' ')
        .toLowerCase()
      return haystack.includes(query)
    })
  }, [events, search, statusFilter, typeFilter])

  const sorted = useMemo(() => {
    const list = [...filtered]
    const { key, direction } = sort
    const dir = direction === 'asc' ? 1 : -1
    list.sort((a, b) => {
      switch (key) {
        case 'timestamp':
          return (a.timestamp < b.timestamp ? -1 : 1) * dir
        case 'user':
          return (a.user ?? '').localeCompare(b.user ?? '') * dir
        case 'event_type':
          return (a.event_type ?? '').localeCompare(b.event_type ?? '') * dir
        case 'status':
          return (a.status ?? '').localeCompare(b.status ?? '') * dir
        default:
          return 0
      }
    })
    return list
  }, [filtered, sort])

  function toggleSort(key: SortKey) {
    setSort((s) =>
      s.key === key
        ? { key, direction: s.direction === 'asc' ? 'desc' : 'asc' }
        : { key, direction: key === 'timestamp' ? 'desc' : 'asc' }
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

  // Derive verification presentation values
  const verifiedRecordsCount =
    verifyResult?.status === 'verified'
      ? (verifyResult.record_count ?? 0)
      : verifyResult?.status === 'integrity_failure'
        ? 0
        : 'Unverified'

  const integrityFailuresCount =
    verifyResult?.status === 'integrity_failure' ? 1 : 0

  const verificationStatusLabel =
    verifyResult?.status === 'verified'
      ? 'Chain Verified'
      : verifyResult?.status === 'integrity_failure'
        ? 'Integrity Failure'
        : 'Unverified'

  const verificationStatusTone =
    verifyResult?.status === 'verified'
      ? 'success'
      : verifyResult?.status === 'integrity_failure'
        ? 'destructive'
        : 'neutral'

  return (
    <div className="w-full max-w-[1440px] mx-auto px-6 lg:px-8 py-6 space-y-6">
      {/* Page Header */}
      <header className="space-y-4 border-b border-border/70 pb-5">
        <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
          <div>
            <div className="flex flex-wrap items-center gap-2.5">
              <h1 className="text-2xl font-bold tracking-tight text-foreground">Audit</h1>
              <span className="rounded-md border border-border/60 bg-secondary/60 px-2 py-0.5 text-[11px] font-mono text-muted-foreground">
                {events.length} Runtime Entries
              </span>
              {auditStatus?.durable_enabled ? (
                <span className="rounded-md border border-emerald-500/30 bg-emerald-500/10 px-2 py-0.5 text-[11px] font-mono text-emerald-400 font-medium">
                  Durable Ledger: Active
                </span>
              ) : (
                <span className="rounded-md border border-border/60 bg-secondary/40 px-2 py-0.5 text-[11px] font-mono text-muted-foreground">
                  Durable Ledger: Not Active
                </span>
              )}
              {verifyResult && (
                <span
                  className={cn(
                    'rounded-md border px-2 py-0.5 text-[11px] font-mono font-medium',
                    verifyResult.status === 'verified'
                      ? 'border-emerald-500/30 bg-emerald-500/10 text-emerald-400'
                      : verifyResult.status === 'integrity_failure'
                        ? 'border-rose-500/30 bg-rose-500/10 text-rose-400'
                        : 'border-border/60 bg-secondary/40 text-muted-foreground'
                  )}
                >
                  {verificationStatusLabel}
                </span>
              )}
            </div>
            <p className="mt-1 text-xs sm:text-sm text-muted-foreground">
              Track security-relevant operations, administrative access, and cryptographically hash-chained audit evidence.
            </p>
          </div>

          <div className="flex flex-wrap items-center gap-3">
            {auditStatus?.durable_enabled && (
              <Button
                variant="outline"
                size="sm"
                onClick={handleVerify}
                disabled={verifying}
                className="h-8 gap-1.5 border-violet-500/40 bg-violet-500/10 text-xs text-violet-300 hover:bg-violet-500/20"
              >
                <ShieldCheck className={cn('h-3.5 w-3.5', verifying && 'animate-spin')} />
                {verifying ? 'Verifying...' : 'Verify Ledger'}
              </Button>
            )}
            {auditStatus?.durable_enabled && (
              <Button
                asChild
                variant="outline"
                size="sm"
                className="h-8 gap-1.5 border-border/70 bg-card/60 text-xs text-foreground hover:bg-accent hover:text-accent-foreground"
              >
                <a href="/api/audit/export" download="dso-audit.ndjson">
                  <Download className="h-3.5 w-3.5" />
                  Export NDJSON
                </a>
              </Button>
            )}
            <Button
              variant="outline"
              size="sm"
              onClick={handleRefresh}
              disabled={refreshing || loading}
              className="h-8 gap-1.5 border-border/70 bg-card/60 text-xs text-foreground hover:bg-accent hover:text-accent-foreground"
            >
              <RefreshCcw className={cn('h-3.5 w-3.5', refreshing && 'animate-spin')} />
              Refresh
            </Button>
          </div>
        </div>

        {/* Cryptographic Assurance & Evidence Preservation Banner */}
        <div className="space-y-2 rounded-lg border border-violet-500/20 bg-violet-500/5 px-4 py-3 text-xs text-muted-foreground">
          <div className="flex items-start gap-2.5">
            <ShieldCheck className="h-4 w-4 shrink-0 text-violet-400 mt-0.5" />
            <div className="space-y-1">
              <p className="font-semibold text-foreground">
                Cryptographic Accountability &amp; Audit Trail Assurance
              </p>
              <p className="leading-relaxed">
                DSO captures security-critical administrative access, secret retrieval, and lifecycle events. Plaintext secret values, auth tokens, and live session credentials are never captured, stored, or emitted in audit records.
              </p>
              <p className="text-[11px] text-muted-foreground/80">
                This table shows DSO&apos;s in-memory runtime event log (the same store behind Events and Logs). Bounded and resets on agent restart.
              </p>
              {auditStatus?.durable_enabled ? (
                <p data-testid="audit-durable-status" className="text-[11px] text-muted-foreground/90">
                  A separate durable audit file is active (hash-chained, best effort, not tamper-proof).{' '}
                  {auditStatus.write_failures > 0 ? (
                    <strong data-testid="audit-durable-failures" className="text-amber-400">
                      {auditStatus.write_failures} event(s) could not be persisted since the agent started.{' '}
                    </strong>
                  ) : null}
                  <a data-testid="audit-export-link" href="/api/audit/export" className="underline hover:text-foreground">
                    Export (verified NDJSON)
                  </a>
                </p>
              ) : (
                <p data-testid="audit-durable-status" className="text-[11px] text-muted-foreground/80">
                  No durable audit file is reported as active, so nothing shown here is persisted.
                </p>
              )}
            </div>
          </div>
        </div>
      </header>

      {/* Loading State */}
      {loading && (
        <div data-testid="audit-loading" aria-busy="true">
          <span className="sr-only">Loading audit history</span>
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
      {!loading && error && (
        <div
          data-testid="audit-error"
          role="alert"
          aria-live="assertive"
          className="rounded-lg border border-red-500/25 bg-red-500/10 px-4 py-3 text-sm text-red-400"
        >
          <p className="font-medium">Unable to load audit history</p>
          <p className="mt-0.5 flex items-center justify-between gap-3 text-red-400/80">
            <span>DSO could not retrieve audit history.</span>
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

      {/* Main Audit Workspace */}
      {!loading && !error && (
        <div className="space-y-6">
          {/* KPI Overview Cards */}
          <section aria-labelledby="audit-overview-heading" className="space-y-3">
            <h2 id="audit-overview-heading" className="sr-only">
              Audit Telemetry Overview
            </h2>
            <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-4">
              <StatTile
                label="Total Records"
                value={events.length}
                icon={FileClock}
                tone="default"
                description="In-memory audit occurrences"
              />
              <StatTile
                label="Verified Records"
                value={verifiedRecordsCount}
                icon={ShieldCheck}
                tone={verifyResult?.status === 'verified' ? 'success' : 'neutral'}
                description={
                  verifyResult?.status === 'verified'
                    ? `Tip Seq #${verifyResult.tip_seq ?? 0} intact`
                    : 'Cryptographically checked'
                }
              />
              <StatTile
                label="Integrity Failures"
                value={integrityFailuresCount}
                icon={AlertTriangle}
                tone={integrityFailuresCount > 0 ? 'destructive' : 'neutral'}
                description={
                  verifyResult?.status === 'integrity_failure'
                    ? 'Integrity failure in this verification'
                    : 'Hash or linkage discrepancies'
                }
              />
              <StatTile
                label="Verification Status"
                value={verificationStatusLabel}
                icon={CheckCircle2}
                tone={verificationStatusTone}
                description={
                  verifyResult?.status === 'verified'
                    ? 'No discrepancies in this verification'
                    : verifyResult?.status === 'integrity_failure'
                      ? 'Integrity discrepancy detected'
                      : 'No verification result yet'
                }
              />
            </div>
          </section>

          {/* Audit Records Table Card */}
          <Card data-testid="audit-content" className="border-border/80 bg-card/75 overflow-hidden">
            {events.length > 0 && (
              <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border/70 p-4 bg-secondary/15">
                <div className="flex flex-1 flex-wrap items-center gap-3">
                  <div className="relative w-full sm:w-72">
                    <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-muted-foreground" />
                    <Input
                      data-testid="audit-search"
                      aria-label="Search audit history"
                      placeholder="Search audit history..."
                      value={search}
                      onChange={(e) => setSearch(e.target.value)}
                      className="h-8 pl-8 text-xs bg-card/80 border-border/70"
                    />
                  </div>

                  {statuses.length > 1 && (
                    <select
                      aria-label="Filter by result"
                      data-testid="filter-status"
                      value={statusFilter}
                      onChange={(e) => setStatusFilter(e.target.value)}
                      className={selectClass}
                    >
                      <option value="all">All results</option>
                      {statuses.map((s) => (
                        <option key={s} value={s}>
                          {s}
                        </option>
                      ))}
                    </select>
                  )}

                  {eventTypes.length > 1 && (
                    <select
                      aria-label="Filter by action"
                      data-testid="filter-action"
                      value={typeFilter}
                      onChange={(e) => setTypeFilter(e.target.value)}
                      className={selectClass}
                    >
                      <option value="all">All actions</option>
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
                    Showing {sorted.length} of {events.length} records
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
              {events.length === 0 ? (
                <EmptyState
                  data-testid="audit-empty"
                  icon={FileClock}
                  title="No audit history yet"
                  description="Rotation, injection, and secret-fetch outcomes will appear here as they happen."
                />
              ) : sorted.length === 0 ? (
                <EmptyState
                  data-testid="audit-no-match"
                  icon={Search}
                  title={search.trim() ? `No entries match "${search.trim()}"` : 'No entries match the selected filters'}
                  description="Try adjusting your search query or reset the filter controls to display all recorded audit events."
                />
              ) : (
                <div className="overflow-x-auto">
                  <Table aria-label="Audit history">
                    <caption className="sr-only">Audit history</caption>
                    <TableHeader>
                      <TableRow className="border-b border-border/80 hover:bg-transparent bg-secondary/10">
                        <TableHead className="w-8" />
                        <TableHead className="w-48">
                          <SortButton
                            label="Time"
                            active={sort.key === 'timestamp'}
                            direction={sort.direction}
                            onClick={() => toggleSort('timestamp')}
                          />
                        </TableHead>
                        <TableHead className="hidden sm:table-cell w-44">
                          <SortButton
                            label="Actor"
                            active={sort.key === 'user'}
                            direction={sort.direction}
                            onClick={() => toggleSort('user')}
                          />
                        </TableHead>
                        <TableHead>
                          <SortButton
                            label="Action"
                            active={sort.key === 'event_type'}
                            direction={sort.direction}
                            onClick={() => toggleSort('event_type')}
                          />
                        </TableHead>
                        <TableHead className="hidden md:table-cell">Resource</TableHead>
                        <TableHead className="w-32">
                          <SortButton
                            label="Result"
                            active={sort.key === 'status'}
                            direction={sort.direction}
                            onClick={() => toggleSort('status')}
                          />
                        </TableHead>
                      </TableRow>
                    </TableHeader>
                    <TableBody>
                      {sorted.map((ev, idx) => {
                        const key = `${ev.timestamp}:${ev.event_type ?? ''}:${idx}`
                        const isOpen = expanded.has(key)
                        return (
                          <AuditRow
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

function AuditRow({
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
  const resource = ev.secret ?? (ev.container ? displayResource(ev.container) : undefined)
  const action = (ev.event_type ?? 'event').replace(/_/g, ' ')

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
            aria-label={isOpen ? `Collapse details for ${action}` : `Expand details for ${action}`}
            className="flex h-5 w-5 items-center justify-center text-muted-foreground hover:text-foreground transition-colors"
            onClick={(e) => {
              e.stopPropagation()
              onToggle()
            }}
          >
            {isOpen ? <ChevronDown className="h-3.5 w-3.5" /> : <ChevronRight className="h-3.5 w-3.5" />}
          </button>
        </TableCell>
        <TableCell className="text-xs text-muted-foreground font-mono" title={new Date(ev.timestamp).toLocaleString()}>
          {new Date(ev.timestamp).toLocaleString()}
        </TableCell>
        <TableCell className="hidden sm:table-cell text-muted-foreground font-mono text-xs">
          {ev.user ? (
            <span className="text-foreground">{ev.user}</span>
          ) : (
            <span className="text-muted-foreground/60">Not available</span>
          )}
        </TableCell>
        <TableCell className="capitalize font-medium text-foreground">
          {action}
        </TableCell>
        <TableCell className="hidden md:table-cell text-muted-foreground">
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
          ) : resource ? (
            <span className="font-mono text-xs">{resource}</span>
          ) : (
            <span className="text-muted-foreground/60">—</span>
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
        <TableRow className="hover:bg-transparent bg-secondary/20 border-b border-border/80" data-testid={`audit-detail-${rowKey}`}>
          <TableCell colSpan={6} className="p-4 sm:p-5">
            <div className="space-y-4 rounded-lg border border-border/70 bg-card/90 p-4 shadow-inner">
              <div className="flex flex-wrap items-center justify-between gap-3 border-b border-border/60 pb-3">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="rounded-md border border-violet-500/30 bg-violet-500/10 px-2.5 py-0.5 text-xs font-semibold capitalize text-violet-300">
                    {action}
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
                <DetailField label="Actor" value={ev.user ?? 'Not available'} />
                <DetailField label="Action" value={ev.event_type ?? 'Not available'} />
                {ev.secret && <DetailField label="Secret" value={ev.secret} />}
                {ev.container && <DetailField label="Container" value={ev.container} mono />}
                {ev.provider && <DetailField label="Provider" value={ev.provider} />}
                <DetailField label="Result" value={ev.status ?? 'Not available'} />
              </dl>

              <div className="flex items-center gap-2 pt-2 border-t border-border/50 text-[11px] text-muted-foreground/75">
                <ShieldCheck className="h-3.5 w-3.5 text-emerald-400 shrink-0" />
                <span>DSO Evidence Assurance: Raw credentials and plaintext values are strictly excluded from audit records.</span>
              </div>
            </div>
          </TableCell>
        </TableRow>
      )}
    </>
  )
}
