'use client'

import { useCallback, useEffect, useState } from 'react'
import { LifeBuoy, RefreshCcw, ShieldCheck } from 'lucide-react'

import { fetchRecovery, type RecoveryRecord, type RecoveryReport } from '@/lib/api/recovery'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { StatusBadge, type StatusTone } from '@/components/ui/status-badge'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { HostReadiness } from '@/components/host-readiness'
import { PageContainer, PageHeader } from '@/components/page-header'

export type RecoveryOverall = 'healthy' | 'blocked' | 'pending' | 'unknown'

export interface RecoverySummary {
  overall: RecoveryOverall
  label: string
  tone: StatusTone
  explanation: string
}

// The shared TableHead now uses full-strength muted-foreground (AA); this only
// adds the left padding the first column needs inside the card.
const HEAD_CLASS = 'first:pl-4'

const RUNBOOK = 'docs/operations/MANUAL-RECOVERY-RUNBOOK.md'

/**
 * Derives the overall state from the report. blocked: the guard refuses (or the
 * journal is unusable so it refuses everything). pending: operations are in
 * progress or awaiting rollback. unknown: the journal can't be interpreted
 * (state dir missing, or only records this binary does not recognise). healthy:
 * a readable journal with nothing unresolved. Absence of records is healthy only
 * when the journal itself was readable or never written.
 */
export function summarizeRecovery(r: RecoveryReport): RecoverySummary {
  const blocking = r.records.filter((x) => x.blocks_new_rotations === 'yes')
  if (r.journal_state === 'corrupt' || r.journal_state === 'unreadable' || r.all_rotations_blocked) {
    return {
      overall: 'blocked',
      label: 'Blocked',
      tone: 'destructive',
      explanation:
        'The rotation journal cannot be read or decoded. The agent blocks every rotation until this is resolved. This page left the journal untouched.',
    }
  }
  if (blocking.length > 0) {
    const services = Array.from(new Set(blocking.map((x) => x.service).filter(Boolean)))
    return {
      overall: 'blocked',
      label: 'Blocked',
      tone: 'destructive',
      explanation: `${blocking.length} record${blocking.length === 1 ? '' : 's'} in critical_error: the operation guard refuses new rotations${
        services.length ? ` of ${services.join(', ')}` : ''
      } until each is resolved.`,
    }
  }
  if (r.journal_state === 'state_dir_missing') {
    return {
      overall: 'unknown',
      label: 'Unknown',
      tone: 'neutral',
      explanation: 'The agent state directory does not exist, so no recovery state can be read. The agent may never have run here.',
    }
  }
  const pending = r.records.filter((x) => x.blocks_new_rotations === 'possibly' || x.status === 'rollback_required')
  if (pending.length > 0) {
    return {
      overall: 'pending',
      label: 'Pending',
      tone: 'warning',
      explanation: `${pending.length} operation${pending.length === 1 ? ' is' : 's are'} unresolved (in progress or awaiting rollback). An in-progress record blocks new rotations only if it was inherited from a previous agent process.`,
    }
  }
  if (r.records.length > 0) {
    return {
      overall: 'unknown',
      label: 'Unknown',
      tone: 'neutral',
      explanation: 'Some journal records use a status or transition this version does not recognise, so their effect cannot be determined. They do not block rotations.',
    }
  }
  return {
    overall: 'healthy',
    label: 'Healthy',
    tone: 'success',
    explanation:
      r.journal_state === 'absent'
        ? 'No rotation journal exists yet: no rotation operation has been recorded.'
        : 'Nothing unresolved: every recorded operation has completed or been recovered.',
  }
}

const BLOCKS_TEXT: Record<string, { label: string; tone: StatusTone; text: string }> = {
  yes: { label: 'Blocks', tone: 'destructive', text: 'The guard refuses new rotations of this service.' },
  possibly: { label: 'May block', tone: 'warning', text: 'Blocks only if inherited from a previous agent process that recovery did not resolve.' },
  no: { label: 'Does not block', tone: 'neutral', text: 'The guard ignores this record.' },
}

function fmt(ts: string): string {
  const d = new Date(ts)
  return Number.isNaN(d.getTime()) || d.getFullYear() < 2000 ? '—' : d.toLocaleString()
}

function RecordRow({ r }: { r: RecoveryRecord }) {
  const b = BLOCKS_TEXT[r.blocks_new_rotations] ?? { label: r.blocks_new_rotations, tone: 'neutral' as StatusTone, text: '' }
  const statusTone: StatusTone = r.status === 'critical_error' ? 'destructive' : r.status === 'in_progress' || r.status === 'rollback_required' ? 'warning' : 'neutral'
  return (
    <TableRow data-testid="recovery-record">
      <TableCell className="font-mono text-xs first:pl-4">{r.service || '—'}</TableCell>
      <TableCell className="font-mono text-xs">{r.secret || '—'}</TableCell>
      <TableCell>
        <StatusBadge status={r.status || 'unrecognized'} tone={statusTone} />
      </TableCell>
      <TableCell className="font-mono text-xs">{r.last_transition || '—'}</TableCell>
      <TableCell>
        <StatusBadge status={b.label} tone={b.tone} />
        <p className="mt-1 max-w-xs text-xs text-muted-foreground">{b.text}</p>
      </TableCell>
      <TableCell className="text-xs">
        {fmt(r.last_update)}
        {r.rotation_id && <p className="mt-1 font-mono text-muted-foreground">{r.rotation_id}</p>}
        {r.error_message && <p className="mt-1 text-red-400">{r.error_message}</p>}
        {r.manual_reasons?.map((m) => (
          <p key={m} className="mt-1 text-amber-400">Manual: {m}</p>
        ))}
        {r.unrecognized?.map((u) => (
          <p key={u} className="mt-1 text-muted-foreground">Unrecognized {u}</p>
        ))}
      </TableCell>
    </TableRow>
  )
}

export function RecoveryContent() {
  const [report, setReport] = useState<RecoveryReport | null>(null)
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)

  const load = useCallback(async () => {
    setLoading(true)
    setError(null)
    try {
      setReport(await fetchRecovery())
    } catch (err) {
      // Network failures and 401s are shown as a load error: this page never
      // treats them as a logged-out session (AuthGuard owns session state).
      setError(err instanceof Error ? err.message : 'Failed to load recovery state')
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => {
    void load()
  }, [load])

  const summary = report ? summarizeRecovery(report) : null
  const critical = report?.records.filter((r) => r.status === 'critical_error') ?? []
  const inProgress = report?.records.filter((r) => r.status === 'in_progress') ?? []
  const unrecognized = report?.records.filter((r) => (r.unrecognized?.length ?? 0) > 0) ?? []

  return (
    <PageContainer>
      <PageHeader
        title="Recovery"
        description="Read-only view of unresolved rotation operations. Nothing on this page changes recovery state."
        actions={
          <Button variant="outline" size="sm" onClick={() => void load()} disabled={loading} aria-label="Refresh recovery state" className="h-8 gap-1.5 text-xs font-medium text-muted-foreground hover:text-foreground">
            <RefreshCcw className={loading ? 'h-3.5 w-3.5 animate-spin' : 'h-3.5 w-3.5'} />
            <span>Refresh</span>
          </Button>
        }
      />

      <HostReadiness />

      {loading && !report && (
        <div data-testid="recovery-loading" aria-busy="true">
          <span className="sr-only">Loading recovery state</span>
          <Card className="border-border/80 bg-card/75">
            <CardContent className="space-y-3 p-6">
              <Skeleton className="h-8 w-64" />
              <Skeleton className="h-20 w-full" />
              <Skeleton className="h-12 w-full" />
            </CardContent>
          </Card>
        </div>
      )}

      {!loading && error && (
        <div data-testid="recovery-error" role="alert" className="rounded-lg border border-red-500/25 bg-red-500/10 px-4 py-3 text-sm text-red-400">
          <p className="font-medium">Unable to load recovery state</p>
          <p className="mt-0.5 flex items-center justify-between gap-3 text-red-400/80">
            <span>{error}</span>
            <Button variant="link" size="sm" onClick={() => void load()} className="h-auto flex-shrink-0 p-0 text-red-300 hover:text-red-200">
              Retry
            </Button>
          </p>
        </div>
      )}

      {report && summary && !error && (
        <div className="space-y-6" data-testid="recovery-content" aria-busy={loading}>
          <section aria-labelledby="recovery-overall-heading">
            <Card className="border-border/80 bg-card/75">
              <CardHeader className="flex-row items-center justify-between space-y-0">
                <CardTitle id="recovery-overall-heading">Overall recovery state</CardTitle>
                <StatusBadge data-testid="recovery-overall" status={summary.label} tone={summary.tone} />
              </CardHeader>
              <CardContent className="space-y-3">
                <p className="text-sm text-foreground" data-testid="recovery-explanation">{summary.explanation}</p>
                <dl className="grid grid-cols-2 gap-3 text-xs sm:grid-cols-4">
                  <div><dt className="text-muted-foreground">Critical errors</dt><dd className="text-lg font-semibold">{critical.length}</dd></div>
                  <div><dt className="text-muted-foreground">In progress</dt><dd className="text-lg font-semibold">{inProgress.length}</dd></div>
                  <div><dt className="text-muted-foreground">Unrecognized</dt><dd className="text-lg font-semibold">{unrecognized.length}</dd></div>
                  <div><dt className="text-muted-foreground">Resolved (not listed)</dt><dd className="text-lg font-semibold">{report.resolved_records}</dd></div>
                </dl>
              </CardContent>
            </Card>
          </section>

          <section aria-labelledby="recovery-records-heading" className="space-y-3">
            <h2 id="recovery-records-heading" className="text-sm font-semibold text-foreground">Unresolved and unrecognized records</h2>
            {report.records.length === 0 ? (
              <EmptyState
                icon={ShieldCheck}
                title="No recovery records"
                description="There is no unresolved, blocked or unrecognized rotation record to show."
                data-testid="recovery-empty"
              />
            ) : (
              <Card className="overflow-x-auto border-border/80 bg-card/75">
                <Table aria-label="Unresolved and unrecognized rotation records">
                  <TableHeader>
                    <TableRow>
                      <TableHead scope="col" className={HEAD_CLASS}>Service</TableHead>
                      <TableHead scope="col" className={HEAD_CLASS}>Secret</TableHead>
                      <TableHead scope="col" className={HEAD_CLASS}>Status</TableHead>
                      <TableHead scope="col" className={HEAD_CLASS}>Last transition</TableHead>
                      <TableHead scope="col" className={HEAD_CLASS}>Blocks new rotations</TableHead>
                      <TableHead scope="col" className={HEAD_CLASS}>Details</TableHead>
                    </TableRow>
                  </TableHeader>
                  <TableBody>{report.records.map((r) => <RecordRow key={r.journal_key} r={r} />)}</TableBody>
                </Table>
              </Card>
            )}
          </section>

          <section aria-labelledby="recovery-help-heading" className="space-y-2 rounded-lg border border-border/60 bg-secondary/30 p-4 text-sm">
            <h2 id="recovery-help-heading" className="flex items-center gap-2 text-sm font-semibold text-foreground">
              <LifeBuoy className="h-4 w-4" aria-hidden="true" /> Resolving a blocked operation
            </h2>
            <p className="text-muted-foreground">
              This page only reports. Recovery is performed by the agent at start-up or by an operator following the runbook; it is never triggered from here.
            </p>
            <ul className="list-disc space-y-1 pl-5 text-muted-foreground">
              <li>Runbook: <code className="font-mono text-xs">{RUNBOOK}</code></li>
              <li>Explain a record from the host: <code className="font-mono text-xs">dso recovery explain &lt;rotation-id&gt;</code></li>
            </ul>
          </section>
        </div>
      )}
    </PageContainer>
  )
}
