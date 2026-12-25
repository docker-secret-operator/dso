'use client'

import { useCallback, useEffect, useState } from 'react'
import { RefreshCcw } from 'lucide-react'

import { fetchLiveness, fetchReadiness, type ReadinessReport } from '@/lib/api/readiness'
import { Card, CardContent } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { StatusBadge } from '@/components/ui/status-badge'

const REQUIRED_LABELS: Record<string, string> = {
  config: 'Configuration loaded',
  secret_cache: 'Secret cache initialised',
  rotation_engine: 'Rotation engine running',
  rotation_journal: 'Rotation journal readable',
}

const OPTIONAL_LABELS: Record<string, string> = {
  container_watcher: 'Container watcher',
  durable_audit: 'Durable audit file',
}

// What an optional "ok" does and does not establish. The watcher note is the
// important one: "wired" must never be read as "Docker is reachable".
const OPTIONAL_NOTES: Record<string, string> = {
  container_watcher: 'Wiring only: this does not prove the Docker daemon is reachable.',
  durable_audit: 'Whether the durable audit sink is installed; the chain is not verified here.',
}

function checkTone(state: string): 'success' | 'warning' | 'destructive' | 'neutral' {
  if (state === 'ok') return 'success'
  if (state === 'failed') return 'destructive'
  if (state === 'unavailable') return 'warning'
  return 'neutral'
}

/**
 * Compact host status: liveness (/health) and readiness (/readyz) are shown as
 * two separate rows because they answer different questions. Optional
 * dependencies are listed separately and never change the readiness verdict.
 */
export function HostReadiness() {
  const [alive, setAlive] = useState<boolean | null>(null)
  const [ready, setReady] = useState<ReadinessReport | null>(null)
  const [loading, setLoading] = useState(true)

  const load = useCallback(async () => {
    setLoading(true)
    const [a, r] = await Promise.all([fetchLiveness(), fetchReadiness()])
    setAlive(a)
    setReady(r)
    setLoading(false)
  }, [])

  useEffect(() => {
    void load()
  }, [load])

  const readyState = ready?.state ?? 'unknown'

  return (
    <Card data-testid="host-readiness" aria-labelledby="host-readiness-heading" role="region" className="border-border/80 bg-card/75">
      <CardContent className="space-y-3 p-4">
        <div className="flex items-center justify-between gap-3">
          <h2 id="host-readiness-heading" className="text-xs font-semibold uppercase tracking-wider text-muted-foreground">
            Host status
          </h2>
          <Button
            variant="ghost"
            size="sm"
            onClick={() => void load()}
            disabled={loading}
            aria-label="Recheck host status"
            className="h-7 gap-1.5 px-2 text-xs"
          >
            <RefreshCcw className={loading ? 'h-3.5 w-3.5 animate-spin' : 'h-3.5 w-3.5'} />
            Recheck
          </Button>
        </div>

        <div role="status" aria-live="polite" aria-busy={loading} className="space-y-2">
          {loading ? (
            <p className="text-sm text-muted-foreground">Checking host status…</p>
          ) : (
            <dl className="grid grid-cols-1 gap-2 sm:grid-cols-2">
              <div className="flex items-center justify-between gap-2 rounded-md border border-border/50 px-3 py-2">
                <dt className="text-xs text-muted-foreground">Agent liveness (/health)</dt>
                <dd>
                  <StatusBadge data-testid="liveness-badge" status={alive ? 'Alive' : 'Unreachable'} tone={alive ? 'success' : 'destructive'} />
                </dd>
              </div>
              <div className="flex items-center justify-between gap-2 rounded-md border border-border/50 px-3 py-2">
                <dt className="text-xs text-muted-foreground">Agent readiness (/readyz)</dt>
                <dd>
                  <StatusBadge
                    data-testid="readiness-badge"
                    status={readyState === 'ready' ? 'Ready' : readyState === 'not_ready' ? 'Not ready' : 'Unknown'}
                    tone={readyState === 'ready' ? 'success' : readyState === 'not_ready' ? 'destructive' : 'neutral'}
                  />
                </dd>
              </div>
            </dl>
          )}
        </div>

        {!loading && (
          <p className="text-xs text-muted-foreground">
            Alive means the agent answers requests. Ready means its required components can safely serve DSO operations.
            {alive && readyState === 'unknown' ? ' Readiness could not be read.' : ''}
          </p>
        )}

        {!loading && ready && ready.state !== 'unknown' && (
          <details className="text-xs">
            <summary className="cursor-pointer rounded text-muted-foreground hover:text-foreground focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring">
              Readiness checks
            </summary>
            <div className="mt-2 space-y-3">
              <ul aria-label="Required checks" className="space-y-1.5">
                {Object.entries(ready.checks).map(([k, v]) => (
                  <li key={k} className="flex items-center justify-between gap-2">
                    <span>{REQUIRED_LABELS[k] ?? k} <span className="text-muted-foreground">(required)</span></span>
                    <StatusBadge status={v} tone={checkTone(v)} />
                  </li>
                ))}
              </ul>
              <ul aria-label="Optional dependencies" className="space-y-1.5">
                {Object.entries(ready.optional).map(([k, v]) => (
                  <li key={k} className="space-y-0.5">
                    <div className="flex items-center justify-between gap-2">
                      <span>{OPTIONAL_LABELS[k] ?? k} <span className="text-muted-foreground">(optional)</span></span>
                      <StatusBadge status={v} tone={v === 'ok' ? 'success' : 'neutral'} />
                    </div>
                    {OPTIONAL_NOTES[k] && <p className="text-muted-foreground">{OPTIONAL_NOTES[k]}</p>}
                  </li>
                ))}
              </ul>
            </div>
          </details>
        )}
      </CardContent>
    </Card>
  )
}
