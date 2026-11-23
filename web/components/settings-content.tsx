'use client'

import React, { useCallback, useEffect, useState } from 'react'
import Link from 'next/link'
import {
  Activity,
  ShieldCheck,
  Server,
  HardDrive,
  FileText,
  AlertTriangle,
  ArrowUpRight,
  Terminal,
  Cpu,
  Database,
  Lock,
} from 'lucide-react'

import {
  fetchLiveness,
  fetchReadiness,
  fetchRecovery,
  fetchAuthPolicy,
  fetchAuditStatus,
  classifySubsystemState,
  formatSecondsToDuration,
  type ReadinessReport,
  type RecoveryReport,
  type AuthPolicy,
  type AuditStatus,
  type SubsystemStatusCategory,
} from '@/lib/api/settings'
import { Card, CardContent, CardHeader, CardTitle } from '@/components/ui/card'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Skeleton } from '@/components/ui/skeleton'
import { PageContainer, PageHeader, RefreshControl } from '@/components/page-header'
import { cn } from '@/lib/utils'

export function SettingsContent() {
  const [loading, setLoading] = useState(true)
  const [error, setError] = useState<string | null>(null)
  const [lastUpdated, setLastUpdated] = useState<Date | null>(null)

  // Real backend states
  const [isAlive, setIsAlive] = useState<boolean | null>(null)
  const [readiness, setReadiness] = useState<ReadinessReport | null>(null)
  const [recovery, setRecovery] = useState<RecoveryReport | null>(null)
  const [policy, setPolicy] = useState<AuthPolicy | null>(null)
  const [auditStatus, setAuditStatus] = useState<AuditStatus | null>(null)

  const load = useCallback(async () => {
    setLoading(true)
    setError(null)
    try {
      const [aliveRes, readyRes, recovRes, polRes, auditRes] = await Promise.all([
        fetchLiveness(),
        fetchReadiness(),
        fetchRecovery().catch(() => null),
        fetchAuthPolicy().catch(() => null),
        fetchAuditStatus().catch(() => null),
      ])

      setIsAlive(aliveRes)
      setReadiness(readyRes)
      setRecovery(recovRes)
      setPolicy(polRes)
      setAuditStatus(auditRes)
      setLastUpdated(new Date())
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to load daemon settings')
    } finally {
      setLoading(false)
    }
  }, [])

  useEffect(() => {
    load()
  }, [load])

  // Helper for badge variant styling based on status category
  const getBadgeVariant = (category: SubsystemStatusCategory) => {
    switch (category) {
      case 'healthy':
        return 'success'
      case 'degraded':
        return 'destructive'
      case 'unavailable':
        return 'warning'
      case 'disabled':
      case 'not_reported':
      default:
        return 'secondary'
    }
  }

  return (
    <PageContainer>
      <div className="space-y-6" data-testid="settings-container">
        <PageHeader
          title="Settings"
          description="DSO Operator & Daemon Control Center: runtime readiness, storage state, and gateway policies."
          actions={<RefreshControl lastUpdated={lastUpdated} loading={loading} onRefresh={load} />}
        />

        {/* Loading Skeleton */}
        {loading && (
          <div className="space-y-6" data-testid="settings-loading">
            <div className="grid grid-cols-1 md:grid-cols-2 gap-4">
              <Card className="bg-card/70 border-border/60">
                <CardContent className="p-5 space-y-3">
                  <Skeleton className="h-5 w-40" />
                  <Skeleton className="h-8 w-48" />
                  <Skeleton className="h-4 w-full" />
                </CardContent>
              </Card>
              <Card className="bg-card/70 border-border/60">
                <CardContent className="p-5 space-y-3">
                  <Skeleton className="h-5 w-40" />
                  <Skeleton className="h-8 w-48" />
                  <Skeleton className="h-4 w-full" />
                </CardContent>
              </Card>
            </div>
            <Card className="bg-card/70 border-border/60">
              <CardContent className="p-6 space-y-4">
                <Skeleton className="h-6 w-56" />
                <Skeleton className="h-32 w-full" />
              </CardContent>
            </Card>
          </div>
        )}

        {/* Global Error Notice */}
        {!loading && error && (
          <div
            data-testid="settings-error"
            className="rounded-lg border border-rose-500/30 bg-rose-500/10 p-4 text-sm text-rose-300 flex items-start gap-3"
          >
            <AlertTriangle className="h-5 w-5 text-rose-400 shrink-0 mt-0.5" />
            <div className="space-y-1">
              <p className="font-medium text-rose-200">Unable to retrieve complete daemon settings</p>
              <p className="text-xs text-rose-300/90">{error}</p>
              <Button
                variant="outline"
                size="sm"
                onClick={load}
                className="mt-2 text-xs border-rose-500/40 hover:bg-rose-500/20 text-rose-200"
              >
                Retry Request
              </Button>
            </div>
          </div>
        )}

        {!loading && !error && (
          <>
            {/* Section A: Daemon Runtime & Readiness */}
            <div className="space-y-4" data-testid="settings-runtime-section">
              <div className="flex items-center justify-between border-b border-border/60 pb-2">
                <div>
                  <h2 className="text-sm font-semibold text-foreground uppercase tracking-wider flex items-center gap-2">
                    <Server className="h-4 w-4 text-primary" />
                    01 — Daemon Runtime &amp; Operational Readiness
                  </h2>
                  <p className="text-xs text-muted-foreground mt-0.5">
                    Live process liveness (<code className="font-mono text-[11px]">/health</code>) and multi-subsystem readiness (<code className="font-mono text-[11px]">/readyz</code>).
                  </p>
                </div>
                <div className="flex items-center gap-2">
                  <Badge
                    data-testid="settings-liveness-badge"
                    variant={isAlive ? 'success' : 'destructive'}
                    className="text-xs font-mono"
                  >
                    Process: {isAlive ? 'Alive (200)' : 'Unreachable'}
                  </Badge>
                  <Badge
                    data-testid="settings-readiness-badge"
                    variant={readiness?.state === 'ready' ? 'success' : 'destructive'}
                    className="text-xs font-mono"
                  >
                    Readiness: {readiness?.state === 'ready' ? 'Ready' : readiness?.state === 'not_ready' ? 'Not Ready (503)' : 'Unknown'}
                  </Badge>
                </div>
              </div>

              {/* Subsystem Readiness Checklist Cards */}
              <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 gap-3">
                {/* 1. Configuration Check */}
                {(() => {
                  const state = classifySubsystemState(readiness?.checks?.config)
                  return (
                    <Card data-testid="subsystem-check-config" className="bg-card/80 border-border/70 p-4 space-y-2">
                      <div className="flex items-center justify-between">
                        <span className="text-xs font-semibold text-foreground flex items-center gap-1.5">
                          <Cpu className="h-3.5 w-3.5 text-muted-foreground" />
                          Configuration
                        </span>
                        <Badge variant={getBadgeVariant(state.category)} className="text-[10px]">
                          {state.label}
                        </Badge>
                      </div>
                      <p className="text-[11px] text-muted-foreground">
                        Agent config file parsed and loaded into daemon memory.
                      </p>
                      <span className="text-[10px] text-muted-foreground/70 uppercase font-mono block">
                        Mandatory Check
                      </span>
                    </Card>
                  )
                })()}

                {/* 2. Secret Cache Check */}
                {(() => {
                  const state = classifySubsystemState(readiness?.checks?.secret_cache)
                  return (
                    <Card data-testid="subsystem-check-secret_cache" className="bg-card/80 border-border/70 p-4 space-y-2">
                      <div className="flex items-center justify-between">
                        <span className="text-xs font-semibold text-foreground flex items-center gap-1.5">
                          <Database className="h-3.5 w-3.5 text-muted-foreground" />
                          Secret Cache
                        </span>
                        <Badge variant={getBadgeVariant(state.category)} className="text-[10px]">
                          {state.label}
                        </Badge>
                      </div>
                      <p className="text-[11px] text-muted-foreground">
                        In-memory provider secret caching structure initialized.
                      </p>
                      <span className="text-[10px] text-muted-foreground/70 uppercase font-mono block">
                        Mandatory Check
                      </span>
                    </Card>
                  )
                })()}

                {/* 3. Rotation Engine Check */}
                {(() => {
                  const state = classifySubsystemState(readiness?.checks?.rotation_engine)
                  return (
                    <Card data-testid="subsystem-check-rotation_engine" className="bg-card/80 border-border/70 p-4 space-y-2">
                      <div className="flex items-center justify-between">
                        <span className="text-xs font-semibold text-foreground flex items-center gap-1.5">
                          <Activity className="h-3.5 w-3.5 text-muted-foreground" />
                          Rotation Engine
                        </span>
                        <Badge variant={getBadgeVariant(state.category)} className="text-[10px]">
                          {state.label}
                        </Badge>
                      </div>
                      <p className="text-[11px] text-muted-foreground">
                        Managed secret rotation trigger worker loop is running.
                      </p>
                      <span className="text-[10px] text-muted-foreground/70 uppercase font-mono block">
                        Mandatory Check
                      </span>
                    </Card>
                  )
                })()}

                {/* 4. Rotation Journal Check */}
                {(() => {
                  const state = classifySubsystemState(readiness?.checks?.rotation_journal)
                  return (
                    <Card data-testid="subsystem-check-rotation_journal" className="bg-card/80 border-border/70 p-4 space-y-2">
                      <div className="flex items-center justify-between">
                        <span className="text-xs font-semibold text-foreground flex items-center gap-1.5">
                          <FileText className="h-3.5 w-3.5 text-muted-foreground" />
                          Rotation Journal
                        </span>
                        <Badge variant={getBadgeVariant(state.category)} className="text-[10px]">
                          {state.label}
                        </Badge>
                      </div>
                      <p className="text-[11px] text-muted-foreground">
                        <code className="font-mono text-[10px]">rotations.json</code> disk file is readable and uncorrupted.
                      </p>
                      <span className="text-[10px] text-muted-foreground/70 uppercase font-mono block">
                        Mandatory Check
                      </span>
                    </Card>
                  )
                })()}

                {/* 5. Container Watcher Check (Optional) */}
                {(() => {
                  const state = classifySubsystemState(readiness?.optional?.container_watcher)
                  return (
                    <Card data-testid="subsystem-check-container_watcher" className="bg-card/80 border-border/70 p-4 space-y-2">
                      <div className="flex items-center justify-between">
                        <span className="text-xs font-semibold text-foreground flex items-center gap-1.5">
                          <HardDrive className="h-3.5 w-3.5 text-muted-foreground" />
                          Container Watcher
                        </span>
                        <Badge variant={getBadgeVariant(state.category)} className="text-[10px]">
                          {state.label}
                        </Badge>
                      </div>
                      <p className="text-[11px] text-muted-foreground">
                        Docker container reloader and lifecycle controller is wired.
                      </p>
                      <span className="text-[10px] text-primary/70 uppercase font-mono block">
                        Optional Wiring
                      </span>
                    </Card>
                  )
                })()}

                {/* 6. Durable Audit Sink Check (Optional) */}
                {(() => {
                  const state = classifySubsystemState(readiness?.optional?.durable_audit)
                  return (
                    <Card data-testid="subsystem-check-durable_audit" className="bg-card/80 border-border/70 p-4 space-y-2">
                      <div className="flex items-center justify-between">
                        <span className="text-xs font-semibold text-foreground flex items-center gap-1.5">
                          <ShieldCheck className="h-3.5 w-3.5 text-muted-foreground" />
                          Durable Audit Sink
                        </span>
                        <Badge variant={getBadgeVariant(state.category)} className="text-[10px]">
                          {state.label}
                        </Badge>
                      </div>
                      <p className="text-[11px] text-muted-foreground">
                        Persistent disk audit ledger sink configured and active.
                      </p>
                      <span className="text-[10px] text-primary/70 uppercase font-mono block">
                        Optional Wiring
                      </span>
                    </Card>
                  )
                })()}
              </div>
            </div>

            {/* Section B: Storage & Recovery Separation */}
            <div className="space-y-4" data-testid="settings-storage-section">
              <div className="border-b border-border/60 pb-2">
                <h2 className="text-sm font-semibold text-foreground uppercase tracking-wider flex items-center gap-2">
                  <HardDrive className="h-4 w-4 text-sky-400" />
                  02 — Storage, Recovery &amp; Retention Architecture
                </h2>
                <p className="text-xs text-muted-foreground mt-0.5">
                  Three distinct storage mechanisms are decoupled to prevent false claims of cryptographic durability.
                </p>
              </div>

              <div className="grid grid-cols-1 md:grid-cols-3 gap-4">
                {/* 1. Rotation / Recovery Journal */}
                <Card className="bg-card/80 border-border/70 flex flex-col justify-between">
                  <CardHeader className="p-4 pb-2">
                    <div className="flex items-center justify-between">
                      <CardTitle className="text-xs font-semibold text-muted-foreground uppercase tracking-wider">
                        Recovery Journal
                      </CardTitle>
                      <Badge
                        data-testid="settings-journal-status"
                        variant={recovery?.journal_state === 'ok' ? 'success' : 'destructive'}
                        className="text-[10px] font-mono"
                      >
                        {recovery?.journal_state ?? 'Unknown'}
                      </Badge>
                    </div>
                  </CardHeader>
                  <CardContent className="p-4 pt-0 space-y-2 text-xs">
                    <p className="text-foreground font-medium">
                      File: <code className="font-mono text-[11px]">rotations.json</code>
                    </p>
                    <p className="text-[11px] text-muted-foreground leading-relaxed">
                      Tracks per-service rotation state and pending intents. Blocks operations if unreadable or corrupt.
                    </p>
                    {recovery?.all_rotations_blocked && (
                      <div className="rounded border border-rose-500/30 bg-rose-500/10 p-2 text-[11px] text-rose-300">
                        All rotations currently blocked by journal integrity guard.
                      </div>
                    )}
                    <div className="pt-2">
                      <Button asChild variant="outline" size="sm" className="h-7 text-xs w-full gap-1">
                        <Link href="/recovery">
                          Open Recovery Console
                          <ArrowUpRight className="h-3 w-3" />
                        </Link>
                      </Button>
                    </div>
                  </CardContent>
                </Card>

                {/* 2. Durable Audit Ledger */}
                <Card className="bg-card/80 border-border/70 flex flex-col justify-between">
                  <CardHeader className="p-4 pb-2">
                    <div className="flex items-center justify-between">
                      <CardTitle className="text-xs font-semibold text-muted-foreground uppercase tracking-wider">
                        Durable Audit Sink
                      </CardTitle>
                      <Badge
                        data-testid="settings-audit-sink-status"
                        variant={auditStatus?.durable_enabled ? 'success' : 'secondary'}
                        className="text-[10px] font-mono"
                      >
                        {auditStatus?.durable_enabled ? 'Installed' : 'Disabled'}
                      </Badge>
                    </div>
                  </CardHeader>
                  <CardContent className="p-4 pt-0 space-y-2 text-xs">
                    <div className="flex justify-between items-center text-[11px]">
                      <span className="text-muted-foreground">Sink Status:</span>
                      <span className="font-mono text-foreground font-semibold">
                        {auditStatus?.durable_enabled ? 'Active on Host' : 'No sink configured'}
                      </span>
                    </div>
                    <div className="flex justify-between items-center text-[11px]">
                      <span className="text-muted-foreground">Write Failures:</span>
                      <span className={cn('font-mono font-semibold', (auditStatus?.write_failures ?? 0) > 0 ? 'text-rose-400' : 'text-emerald-400')}>
                        {auditStatus?.write_failures ?? 0}
                      </span>
                    </div>
                    <p className="text-[11px] text-muted-foreground leading-relaxed pt-1">
                      <strong>Important:</strong> Sink installation is separate from cryptographic verification. Chain verification is performed on the Audit page.
                    </p>
                    <div className="pt-2">
                      <Button asChild variant="outline" size="sm" className="h-7 text-xs w-full gap-1">
                        <Link href="/audit">
                          Verify Chain on /audit
                          <ArrowUpRight className="h-3 w-3" />
                        </Link>
                      </Button>
                    </div>
                  </CardContent>
                </Card>

                {/* 3. Runtime Event Buffer */}
                <Card className="bg-card/80 border-border/70 flex flex-col justify-between">
                  <CardHeader className="p-4 pb-2">
                    <div className="flex items-center justify-between">
                      <CardTitle className="text-xs font-semibold text-muted-foreground uppercase tracking-wider">
                        Runtime Event Buffer
                      </CardTitle>
                      <Badge variant="outline" className="text-[10px] font-mono border-border/70 text-foreground">
                        In-Memory (100)
                      </Badge>
                    </div>
                  </CardHeader>
                  <CardContent className="p-4 pt-0 space-y-2 text-xs">
                    <p className="text-foreground font-medium">
                      Journal: <code className="font-mono text-[11px]">events.jsonl</code>
                    </p>
                    <p className="text-[11px] text-muted-foreground leading-relaxed">
                      Replays up to 100 recent entries on cold start for runtime telemetry. Ephemeral operational buffer, not a multi-day data warehouse.
                    </p>
                    <p className="text-[11px] text-muted-foreground">
                      Forward to Loki or Datadog for durable retention.
                    </p>
                    <div className="pt-2">
                      <Button asChild variant="outline" size="sm" className="h-7 text-xs w-full gap-1">
                        <Link href="/logs">
                          Explore Logs Console
                          <ArrowUpRight className="h-3 w-3" />
                        </Link>
                      </Button>
                    </div>
                  </CardContent>
                </Card>
              </div>
            </div>

            {/* Section C: Security & Gateway Policies */}
            <div className="space-y-4" data-testid="settings-security-section">
              <div className="border-b border-border/60 pb-2">
                <h2 className="text-sm font-semibold text-foreground uppercase tracking-wider flex items-center gap-2">
                  <ShieldCheck className="h-4 w-4 text-emerald-400" />
                  03 — Security, Gateway &amp; Session Enforcement
                </h2>
                <p className="text-xs text-muted-foreground mt-0.5">
                  Actual enforced parameters queried directly from <code className="font-mono text-[11px]">/api/auth/policy</code>.
                </p>
              </div>

              <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 gap-4">
                {/* 1. Session Idle Timeout */}
                <Card data-testid="auth-policy-idle-timeout" className="bg-card/80 border-border/70 p-4 space-y-1.5">
                  <span className="text-xs font-semibold text-muted-foreground uppercase tracking-wider block">
                    Session Idle Timeout
                  </span>
                  <div className="text-xl font-bold font-mono text-foreground">
                    {policy ? formatSecondsToDuration(policy.webui.idle_timeout_seconds) : '—'}
                  </div>
                  <p className="text-[11px] text-muted-foreground">
                    Inactivity window before an idle operator session expires.
                  </p>
                </Card>

                {/* 2. Absolute Session Lifetime */}
                <Card data-testid="auth-policy-max-lifetime" className="bg-card/80 border-border/70 p-4 space-y-1.5">
                  <span className="text-xs font-semibold text-muted-foreground uppercase tracking-wider block">
                    Absolute Max Lifetime
                  </span>
                  <div className="text-xl font-bold font-mono text-foreground">
                    {policy?.webui.max_lifetime_seconds
                      ? formatSecondsToDuration(policy.webui.max_lifetime_seconds)
                      : 'Disabled (No Cap)'}
                  </div>
                  <p className="text-[11px] text-muted-foreground">
                    Hard session boundary regardless of ongoing operator activity.
                  </p>
                </Card>

                {/* 3. Session Capacity & Eviction */}
                <Card data-testid="auth-policy-capacity" className="bg-card/80 border-border/70 p-4 space-y-1.5">
                  <span className="text-xs font-semibold text-muted-foreground uppercase tracking-wider block">
                    Concurrent Session Limit
                  </span>
                  <div className="text-xl font-bold font-mono text-foreground">
                    {policy ? `${policy.webui.session_capacity} max` : '—'}
                  </div>
                  <p className="text-[11px] text-muted-foreground">
                    FIFO eviction: Oldest session is automatically evicted on overflow.
                  </p>
                </Card>

                {/* 4. Cookie Protection Flags */}
                <Card data-testid="auth-policy-cookie-flags" className="bg-card/80 border-border/70 p-4 space-y-1.5">
                  <span className="text-xs font-semibold text-muted-foreground uppercase tracking-wider block">
                    Cookie Protection Attributes
                  </span>
                  <div className="space-y-1 text-xs font-mono pt-1">
                    <div className="flex justify-between">
                      <span className="text-muted-foreground">HttpOnly:</span>
                      <span className="text-emerald-400 font-semibold">{policy?.webui.cookie_http_only ? 'true (No JS access)' : 'false'}</span>
                    </div>
                    <div className="flex justify-between">
                      <span className="text-muted-foreground">SameSite:</span>
                      <span className="text-foreground font-semibold">{policy?.webui.cookie_same_site ?? 'Strict'}</span>
                    </div>
                    <div className="flex justify-between">
                      <span className="text-muted-foreground">Secure (TLS):</span>
                      <span className="text-foreground font-semibold">{policy?.webui.cookie_secure ? 'Enforced' : 'Auto / Plain HTTP'}</span>
                    </div>
                  </div>
                </Card>

                {/* 5. Login Rate-Limiting Protection */}
                <Card data-testid="auth-policy-rate-limit" className="bg-card/80 border-border/70 p-4 space-y-1.5">
                  <span className="text-xs font-semibold text-muted-foreground uppercase tracking-wider block">
                    Brute-Force Rate Limiter
                  </span>
                  <div className="text-xl font-bold font-mono text-foreground">
                    {policy ? `${policy.webui.login_max_failures} attempts` : '—'}
                  </div>
                  <p className="text-[11px] text-muted-foreground">
                    Window: <span className="font-mono text-foreground">{policy?.webui.login_window_seconds ?? 60}s</span> before progressive delays engage.
                  </p>
                </Card>

                {/* 6. API Bearer Token Status */}
                <Card data-testid="auth-policy-api-token" className="bg-card/80 border-border/70 p-4 space-y-1.5">
                  <span className="text-xs font-semibold text-muted-foreground uppercase tracking-wider block">
                    API Bearer Authentication
                  </span>
                  <div className="flex items-center gap-2 pt-1">
                    <Badge variant={policy?.api.token_configured ? 'success' : 'secondary'} className="text-xs font-mono">
                      {policy?.api.token_configured ? 'Configured' : 'Unconfigured'}
                    </Badge>
                  </div>
                  {policy?.api.token_fingerprint ? (
                    <p className="text-[11px] font-mono text-muted-foreground truncate pt-1">
                      Fingerprint: <span className="text-foreground">{policy.api.token_fingerprint}</span>
                    </p>
                  ) : (
                    <p className="text-[11px] text-muted-foreground pt-1">
                      CLI token disabled or open-loopback development mode.
                    </p>
                  )}
                </Card>
              </div>
            </div>

            {/* Section D: Logging & Diagnostics */}
            <div className="space-y-4" data-testid="settings-logging-section">
              <div className="border-b border-border/60 pb-2">
                <h2 className="text-sm font-semibold text-foreground uppercase tracking-wider flex items-center gap-2">
                  <FileText className="h-4 w-4 text-violet-400" />
                  04 — Logging &amp; Diagnostic Telemetry
                </h2>
                <p className="text-xs text-muted-foreground mt-0.5">
                  Operational logging parameters and links to the dedicated troubleshooting viewer.
                </p>
              </div>

              <Card className="bg-card/80 border-border/70 p-5 space-y-3">
                <div className="flex flex-col sm:flex-row sm:items-center sm:justify-between gap-3">
                  <div className="space-y-1 text-xs">
                    <p className="font-semibold text-foreground text-sm">
                      Daemon Log Level &amp; Output Format
                    </p>
                    <p className="text-muted-foreground leading-relaxed">
                      Configured via <code className="font-mono text-[11px] text-foreground">logging.level</code> and{' '}
                      <code className="font-mono text-[11px] text-foreground">logging.format</code> in <code className="font-mono text-[11px]">dso.yaml</code>.
                      Logging levels are managed at daemon startup and are not dynamically queried over REST.
                    </p>
                  </div>
                  <Button asChild variant="default" size="sm" className="h-8 text-xs shrink-0 gap-1.5">
                    <Link href="/logs">
                      Open Logs Explorer
                      <ArrowUpRight className="h-3.5 w-3.5" />
                    </Link>
                  </Button>
                </div>
              </Card>
            </div>

            {/* Section E: Configuration Provenance & CLI Controls */}
            <div className="space-y-4" data-testid="settings-provenance-section">
              <div className="border-b border-border/60 pb-2">
                <h2 className="text-sm font-semibold text-foreground uppercase tracking-wider flex items-center gap-2">
                  <Terminal className="h-4 w-4 text-primary" />
                  05 — Configuration Provenance &amp; Lifecycle Commands
                </h2>
                <p className="text-xs text-muted-foreground mt-0.5">
                  Settings are declarative. The WebUI does not mutate daemon files directly.
                </p>
              </div>

              <Card className="bg-card/80 border-border/70 p-5 space-y-4 text-xs">
                <div className="space-y-1">
                  <p className="font-semibold text-foreground text-sm flex items-center gap-2">
                    <Lock className="h-4 w-4 text-primary" />
                    Read-Only Runtime Enforcement
                  </p>
                  <p className="text-muted-foreground leading-relaxed">
                    Docker Secret Operator strictly follows GitOps and infrastructure-as-code principles.
                    All daemon runtime settings, timeouts, webhooks, and provider configurations originate from{' '}
                    <code className="font-mono text-[11px] text-foreground">dso.yaml</code>.
                    To modify parameters, edit the configuration file and restart the host daemon.
                  </p>
                </div>

                <div className="space-y-2 pt-2 border-t border-border/60">
                  <p className="font-semibold text-foreground text-xs uppercase font-mono tracking-wider">
                    Documented CLI Management Commands
                  </p>
                  <div className="grid grid-cols-1 md:grid-cols-2 gap-3 font-mono text-[11px]">
                    <div className="rounded border border-border/60 bg-secondary/50 p-2.5 space-y-1">
                      <span className="text-muted-foreground block text-[10px] uppercase font-sans font-semibold">
                        Inspect Loaded Config
                      </span>
                      <code className="text-foreground block">dso config show</code>
                      <span className="text-[10px] text-muted-foreground font-sans block">
                        Displays current config with secrets automatically redacted.
                      </span>
                    </div>

                    <div className="rounded border border-border/60 bg-secondary/50 p-2.5 space-y-1">
                      <span className="text-muted-foreground block text-[10px] uppercase font-sans font-semibold">
                        Validate Syntax &amp; Schema
                      </span>
                      <code className="text-foreground block">dso config validate</code>
                      <span className="text-[10px] text-muted-foreground font-sans block">
                        Checks dso.yaml schema before restarting daemon.
                      </span>
                    </div>
                  </div>
                </div>
              </Card>
            </div>
          </>
        )}
      </div>
    </PageContainer>
  )
}
