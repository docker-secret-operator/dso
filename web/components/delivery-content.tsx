'use client'

import { useId, useState } from 'react'
import { PackageSearch, Search } from 'lucide-react'

import { fetchDelivery, SERVICE_NAME_PATTERN, type DeliveryRecord, type DeliveryReport } from '@/lib/api/delivery'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { StatusBadge, type StatusTone } from '@/components/ui/status-badge'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { HostReadiness } from '@/components/host-readiness'
import { PageContainer, PageHeader } from '@/components/page-header'

interface StatusPresentation {
  label: string
  tone: StatusTone
  meaning: string
}

// Every status describes what the rotation JOURNAL records. None of them is an
// inspection of the secret currently mounted in a running container.
export const DELIVERY_STATUS: Record<string, StatusPresentation> = {
  delivered_verified: {
    label: 'Verified delivery (journal-recorded)',
    tone: 'success',
    meaning: 'The journal records that every delivered file was probed when the rotation completed.',
  },
  reported_unverified: {
    label: 'Reported, not verified',
    tone: 'warning',
    meaning: 'The rotation is recorded as completed, but the journal holds no evidence that delivery was verified.',
  },
  pending: { label: 'Pending', tone: 'warning', meaning: 'A rotation is recorded as in progress; delivery is not recorded as finished.' },
  blocked: { label: 'Blocked', tone: 'destructive', meaning: 'The operation guard refuses new rotations or deliveries for this service.' },
  failed: { label: 'Failed', tone: 'destructive', meaning: 'The latest record ended in a failure, partial delivery or rollback.' },
  unknown: { label: 'Unknown — insufficient evidence', tone: 'neutral', meaning: 'There is no usable journal evidence for this service. Absence of a record is not evidence of delivery.' },
}

function fmt(ts: string): string {
  const d = new Date(ts)
  return Number.isNaN(d.getTime()) || d.getFullYear() < 2000 ? '—' : d.toLocaleString()
}

function Field({ label, children }: { label: string; children: React.ReactNode }) {
  return (
    <div className="space-y-0.5">
      <dt className="text-xs text-muted-foreground">{label}</dt>
      <dd className="break-words text-sm text-foreground">{children}</dd>
    </div>
  )
}

function LatestRecord({ r }: { r: DeliveryRecord }) {
  return (
    <dl className="grid grid-cols-1 gap-3 sm:grid-cols-2 lg:grid-cols-3" data-testid="delivery-latest">
      <Field label="Rotation id"><span className="font-mono text-xs">{r.rotation_id || '—'}</span></Field>
      <Field label="Journal status">{r.status}</Field>
      <Field label="Last transition"><span className="font-mono text-xs">{r.last_transition || '—'}</span></Field>
      <Field label="Last update">{fmt(r.last_update)}</Field>
      <Field label="Strategy">{r.strategy || '—'}</Field>
      <Field label="Provider">{r.provider || '—'}</Field>
      <Field label="Attempted version identity (opaque)"><span className="font-mono text-xs" data-testid="delivery-attempted-version">{r.attempted_version || 'not recorded'}</span></Field>
      <Field label="Delivered versions recorded in journal"><span data-testid="delivery-version-count">{r.delivered_version_count}</span></Field>
      <Field label="Delivery verification recorded">{r.delivery_verified ? 'Yes (journal)' : 'No'}</Field>
    </dl>
  )
}

export function DeliveryContent() {
  const inputId = useId()
  const [service, setService] = useState('')
  const [report, setReport] = useState<DeliveryReport | null>(null)
  const [loading, setLoading] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [validation, setValidation] = useState<string | null>(null)

  const run = async (name: string) => {
    setLoading(true)
    setError(null)
    try {
      setReport(await fetchDelivery(name))
    } catch (err) {
      // Not treated as a logged-out session: AuthGuard owns session state.
      setReport(null)
      setError(err instanceof Error ? err.message : 'Failed to load delivery diagnostics')
    } finally {
      setLoading(false)
    }
  }

  const submit = (e: React.FormEvent) => {
    e.preventDefault()
    const name = service.trim()
    if (!SERVICE_NAME_PATTERN.test(name)) {
      setValidation('Enter a valid service name (letters, digits, ".", "_" or "-").')
      return
    }
    setValidation(null)
    void run(name)
  }

  const presentation = report ? DELIVERY_STATUS[report.delivery_status] : undefined

  return (
    <PageContainer>
      <PageHeader
        title="Secret delivery"
        description="What the agent's rotation journal records about secret delivery for one service. Read-only: nothing here rotates, reloads or restarts anything."
      />

      <div
        role="note"
        data-testid="delivery-evidence-notice"
        className="rounded-lg border border-amber-500/30 bg-amber-500/10 px-4 py-3 text-sm text-amber-200"
      >
        <p className="font-medium">Journal-recorded evidence, not a live check</p>
        <p className="mt-0.5 text-amber-200/90">
          Every status below describes what the rotation journal records. Even &ldquo;verified delivery&rdquo; means the agent recorded probing the delivered files at
          rotation time; it does <strong>not</strong> mean DSO has inspected the secret currently mounted in a running container, and a running container is never taken as proof of delivery.
        </p>
      </div>

      <HostReadiness />

      <form onSubmit={submit} className="flex flex-col gap-2 sm:flex-row sm:items-end" noValidate>
        <div className="flex-1 space-y-1.5">
          <label htmlFor={inputId} className="text-xs font-medium text-muted-foreground">Service name</label>
          <Input
            id={inputId}
            value={service}
            onChange={(e) => setService(e.target.value)}
            placeholder="e.g. web"
            autoComplete="off"
            spellCheck={false}
            aria-invalid={validation ? true : undefined}
            aria-describedby={validation ? `${inputId}-error` : undefined}
          />
          {validation && (
            <p id={`${inputId}-error`} role="alert" className="text-xs text-red-400">{validation}</p>
          )}
        </div>
        <Button type="submit" disabled={loading} className="gap-1.5">
          <Search className="h-3.5 w-3.5" aria-hidden="true" />
          {loading ? 'Checking…' : 'Check delivery'}
        </Button>
      </form>

      {loading && (
        <div data-testid="delivery-loading" aria-busy="true">
          <span className="sr-only">Loading delivery diagnostics</span>
          <Card className="border-border/80 bg-card/75"><CardContent className="space-y-3 p-6"><Skeleton className="h-8 w-64" /><Skeleton className="h-24 w-full" /></CardContent></Card>
        </div>
      )}

      {!loading && error && (
        <div data-testid="delivery-error" role="alert" className="rounded-lg border border-red-500/25 bg-red-500/10 px-4 py-3 text-sm text-red-400">
          <p className="font-medium">Unable to load delivery diagnostics</p>
          <p className="mt-0.5 text-red-400/80">{error}</p>
        </div>
      )}

      {!loading && !error && !report && (
        <EmptyState
          icon={PackageSearch}
          title="Enter a service to inspect"
          description="Delivery evidence is looked up per service from the rotation journal."
          data-testid="delivery-idle"
        />
      )}

      {!loading && report && (
        <div className="space-y-6" data-testid="delivery-result">
          <section aria-labelledby="delivery-status-heading">
            <Card className="border-border/80 bg-card/75">
              <CardHeader className="flex-row flex-wrap items-center justify-between gap-2 space-y-0">
                <CardTitle id="delivery-status-heading">
                  Service <span className="font-mono">{report.service}</span>
                </CardTitle>
                <StatusBadge
                  data-testid="delivery-status"
                  className="normal-case"
                  status={presentation?.label ?? report.delivery_status}
                  tone={presentation?.tone ?? 'neutral'}
                />
              </CardHeader>
              <CardContent className="space-y-2">
                <p className="text-xs font-mono text-muted-foreground" data-testid="delivery-status-code">journal status: {report.delivery_status}</p>
                <p className="text-sm text-foreground" data-testid="delivery-meaning">{presentation?.meaning ?? 'This status is not recognised by this version of the interface.'}</p>
                <p className="text-sm text-muted-foreground" data-testid="delivery-reason">{report.reason}</p>
                {(report.delivery_status === 'blocked' || report.delivery_status === 'failed') && (
                  <p role="alert" className="rounded-md border border-red-500/25 bg-red-500/10 px-3 py-2 text-sm text-red-400" data-testid="delivery-problem">
                    {report.delivery_status === 'blocked'
                      ? 'Delivery is blocked. See the Recovery page and the runbook for how a blocked operation is resolved.'
                      : 'The latest recorded delivery did not complete.'}
                  </p>
                )}
              </CardContent>
            </Card>
          </section>

          <section aria-labelledby="delivery-secrets-heading" className="space-y-2">
            <h2 id="delivery-secrets-heading" className="text-sm font-semibold text-foreground">Secret references recorded in the journal</h2>
            {report.secrets.length > 0 ? (
              <ul className="flex flex-wrap gap-2" data-testid="delivery-secrets">
                {report.secrets.map((s) => (
                  <li key={s} className="rounded-md border border-border/60 bg-secondary/60 px-2 py-0.5 font-mono text-xs">{s}</li>
                ))}
              </ul>
            ) : (
              <p className="text-sm text-muted-foreground" data-testid="delivery-no-secrets">No secret reference is recorded for this service. Names only; values are never shown.</p>
            )}
          </section>

          <section aria-labelledby="delivery-latest-heading" className="space-y-3">
            <h2 id="delivery-latest-heading" className="text-sm font-semibold text-foreground">Latest rotation</h2>
            {report.latest ? (
              <Card className="border-border/80 bg-card/75"><CardContent className="space-y-3 p-5">
                <LatestRecord r={report.latest} />
                <p className="text-xs text-muted-foreground" data-testid="delivery-version-caveat">
                  The attempted version and the delivered versions are reported separately. DSO does not establish that they match.
                </p>
              </CardContent></Card>
            ) : (
              <p className="text-sm text-muted-foreground" data-testid="delivery-no-latest">No rotation record exists for this service.</p>
            )}
            {report.records.length > 1 && (
              <p className="text-xs text-muted-foreground">{report.records.length} journal records exist for this service; the newest is shown.</p>
            )}
            {report.unattributed_records > 0 && (
              <p className="text-xs text-muted-foreground">{report.unattributed_records} journal record{report.unattributed_records === 1 ? '' : 's'} carry no service id and cannot be attributed to any service.</p>
            )}
          </section>

          <section aria-labelledby="delivery-limits-heading" className="space-y-2 rounded-lg border border-border/60 bg-secondary/30 p-4">
            <h2 id="delivery-limits-heading" className="text-sm font-semibold text-foreground">Limitations and unknown evidence</h2>
            <ul className="list-disc space-y-1 pl-5 text-sm text-muted-foreground" data-testid="delivery-limitations">
              {report.limitations.map((l) => <li key={l}>{l}</li>)}
            </ul>
          </section>
        </div>
      )}
    </PageContainer>
  )
}
