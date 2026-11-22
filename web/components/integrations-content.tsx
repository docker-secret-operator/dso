'use client'

import { useEffect, useState, useCallback } from 'react'
import Link from 'next/link'
import {
  Plug,
  Webhook,
  Database,
  RefreshCcw,
  ShieldCheck,
  AlertCircle,
  CheckCircle2,
  KeyRound,
  Cloud,
  CloudCog,
  Server,
  HardDrive,
  Terminal,
  Send,
  Boxes,
  ArrowRight,
  Info,
  type LucideIcon,
} from 'lucide-react'
import { formatDistanceToNow } from 'date-fns'

import { fetchIntegrations, testNotifications, type IntegrationInfo } from '@/lib/api/integrations'
import { fetchConfigRaw } from '@/lib/api/config'
import { fetchSecrets, type SecretSummary } from '@/lib/api/dashboard'
import { Card, CardHeader, CardTitle, CardContent } from '@/components/ui/card'
import { Button } from '@/components/ui/button'
import { StatusBadge } from '@/components/ui/status-badge'
import { Skeleton } from '@/components/ui/skeleton'
import { EmptyState } from '@/components/ui/empty-state'
import { ProviderIcon } from '@/components/provider-icon'
import { cn } from '@/lib/utils'

type TestPhase = 'idle' | 'testing' | 'success' | 'failure'

interface SupportedDriver {
  id: string
  name: string
  driverType: 'Native In-Process' | 'Go-Plugin RPC'
  icon: LucideIcon
  implementationStatus: 'Implemented' | 'Unqualified Plugin'
  description: string
  authTypes: string
}

const SUPPORTED_DRIVERS: SupportedDriver[] = [
  {
    id: 'file',
    name: 'Local File Backend',
    driverType: 'Native In-Process',
    icon: HardDrive,
    implementationStatus: 'Implemented',
    description: 'Direct in-process filesystem driver for air-gapped workloads and local development.',
    authTypes: 'POSIX Permissions, Directory Mount',
  },
  {
    id: 'env',
    name: 'Environment Backend',
    driverType: 'Native In-Process',
    icon: Terminal,
    implementationStatus: 'Implemented',
    description: 'In-process process memory driver injecting variables directly into container environments.',
    authTypes: 'Process Memory Isolation',
  },
  {
    id: 'vault',
    name: 'HashiCorp Vault',
    driverType: 'Go-Plugin RPC',
    icon: KeyRound,
    implementationStatus: 'Implemented',
    description: 'Out-of-process RPC plugin driver supporting KV v1/v2 engines and AppRole authentication.',
    authTypes: 'AppRole, Token Auth',
  },
  {
    id: 'aws',
    name: 'AWS Secrets Manager',
    driverType: 'Go-Plugin RPC',
    icon: Cloud,
    implementationStatus: 'Unqualified Plugin',
    description: 'Out-of-process RPC plugin driver with IAM role and STS authentication support.',
    authTypes: 'IAM Role, Instance Profile',
  },
  {
    id: 'azure',
    name: 'Azure Key Vault',
    driverType: 'Go-Plugin RPC',
    icon: CloudCog,
    implementationStatus: 'Unqualified Plugin',
    description: 'Out-of-process RPC plugin driver with Managed Identity and Service Principal support.',
    authTypes: 'Managed Identity, Service Principal',
  },
  {
    id: 'huawei',
    name: 'Huawei Cloud CSMS',
    driverType: 'Go-Plugin RPC',
    icon: Server,
    implementationStatus: 'Unqualified Plugin',
    description: 'Out-of-process RPC plugin driver with AK/SK and IAM Agency authentication support.',
    authTypes: 'AK/SK, IAM Agency',
  },
]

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

/**
 * Integrations Console — Phase 6.2: Final consistency, semantic accuracy, and layout polish.
 * Distinguishes Configured Points from Enabled Points, presents honest provider engine status,
 * and maintains strict visual secondary hierarchy for the supported provider ecosystem.
 *
 * SECURITY: Never renders credentials, auth tokens, or private endpoints.
 */
export function IntegrationsContent() {
  const [integrations, setIntegrations] = useState<IntegrationInfo[]>([])
  const [configuredProviders, setConfiguredProviders] = useState<string[]>([])
  const [secrets, setSecrets] = useState<SecretSummary[]>([])
  const [loading, setLoading] = useState(true)
  const [refreshing, setRefreshing] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [lastUpdated, setLastUpdated] = useState<Date | null>(null)

  const [testPhase, setTestPhase] = useState<TestPhase>('idle')
  const [testMessage, setTestMessage] = useState<string | null>(null)

  const loadData = useCallback(async () => {
    try {
      setError(null)
      const [intRes, configRes, secretsRes] = await Promise.all([
        fetchIntegrations().catch((err) => {
          throw err
        }),
        fetchConfigRaw().catch(() => ({ providers: [], secrets: [] })),
        fetchSecrets().catch(() => ({ active_secrets: [], total_count: 0 })),
      ])

      setIntegrations(intRes.integrations)
      setConfiguredProviders(configRes.providers || [])
      setSecrets(secretsRes.active_secrets || [])
      setLastUpdated(new Date())
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to load integrations')
    } finally {
      setLoading(false)
      setRefreshing(false)
    }
  }, [])

  useEffect(() => {
    loadData()
  }, [loadData])

  const handleRefresh = () => {
    setRefreshing(true)
    loadData()
  }

  // Derive webhook integration info
  const webhookIntegration = integrations.find(
    (i) => i.type === 'webhook' || i.name === 'secret-update-webhook'
  )
  const webhookEnabled = Boolean(webhookIntegration?.enabled)
  const webhookAuth = Boolean(webhookIntegration?.auth_configured)
  // Gated: Test action is available ONLY when webhook is enabled AND authenticated
  const webhookCanTest = webhookEnabled && webhookAuth

  // Derive provider integration info
  const providerIntegration = integrations.find(
    (i) => i.type === 'provider' || i.name === 'secret-providers'
  )
  const totalProviderCount = providerIntegration?.provider_count ?? configuredProviders.length

  // Calculate accurate count semantics
  const totalConfiguredPoints = integrations.length
  const activeEnabledPoints = integrations.filter((i) => i.enabled).length

  // Synthetic notification test
  async function handleTestNotification() {
    if (!webhookCanTest) return

    setTestPhase('testing')
    setTestMessage(null)
    try {
      const result = await testNotifications()
      if (result.total_count === 0) {
        setTestPhase('failure')
        setTestMessage('No notification destinations are configured.')
        return
      }
      if (result.failed > 0) {
        setTestPhase('failure')
        setTestMessage(`${result.failed} of ${result.total_count} destination(s) failed.`)
        return
      }
      setTestPhase('success')
    } catch (err) {
      setTestPhase('failure')
      setTestMessage(err instanceof Error ? err.message : 'Test notification failed')
    }
  }

  return (
    <div className="w-full max-w-[1440px] mx-auto px-6 lg:px-8 py-6 space-y-6">
      {/* Page Header */}
      <header className="space-y-4 border-b border-border/70 pb-5">
        <div className="flex flex-col gap-3 sm:flex-row sm:items-center sm:justify-between">
          <div>
            <div className="flex flex-wrap items-center gap-2.5">
              <h1 className="text-2xl font-bold tracking-tight text-foreground">Integrations</h1>
              <span className="rounded-md border border-border/60 bg-secondary/60 px-2 py-0.5 text-[11px] font-mono text-muted-foreground">
                {totalConfiguredPoints} Integration Points
              </span>
              <span
                className={cn(
                  'rounded-md border px-2 py-0.5 text-[11px] font-mono font-medium',
                  activeEnabledPoints > 0
                    ? 'border-emerald-500/30 bg-emerald-500/10 text-emerald-400'
                    : 'border-border/50 bg-secondary/40 text-muted-foreground'
                )}
              >
                {activeEnabledPoints} of {totalConfiguredPoints} Active
              </span>
            </div>
            <p className="mt-1 text-xs sm:text-sm text-muted-foreground">
              Manage configured secret providers and external notification connections.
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
              disabled={refreshing || loading}
              className="h-8 gap-1.5 text-xs font-medium text-muted-foreground hover:text-foreground"
            >
              <RefreshCcw className={cn('h-3.5 w-3.5', refreshing && 'animate-spin')} />
              <span>Refresh</span>
            </Button>
          </div>
        </div>

        {/* Security assurance banner */}
        <div className="flex items-center gap-2.5 rounded-lg border border-border/60 bg-secondary/30 px-3.5 py-2.5 text-xs text-muted-foreground/90">
          <ShieldCheck className="h-4 w-4 shrink-0 text-[#10D6A0]" />
          <span>
            DSO never exposes provider credentials or webhook authentication tokens. This console displays integration topology, listener configuration, and delivery test capabilities.
          </span>
        </div>
      </header>

      {/* Loading state skeleton */}
      {loading && (
        <div data-testid="integrations-loading" className="space-y-6">
          <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-4">
            {Array.from({ length: 4 }).map((_, i) => (
              <Card key={i} className="p-4 space-y-3">
                <Skeleton className="h-4 w-28" />
                <Skeleton className="h-8 w-16" />
                <Skeleton className="h-3 w-40" />
              </Card>
            ))}
          </div>
          <div className="grid grid-cols-1 lg:grid-cols-2 gap-6">
            <Skeleton className="h-72 w-full rounded-lg" />
            <Skeleton className="h-72 w-full rounded-lg" />
          </div>
        </div>
      )}

      {/* Error state */}
      {!loading && error && (
        <div
          data-testid="integrations-error"
          className="rounded-lg border border-red-500/25 bg-red-500/10 px-4 py-3.5 text-sm text-red-400 flex items-center gap-3"
        >
          <AlertCircle className="h-5 w-5 shrink-0" />
          <span>{error}</span>
        </div>
      )}

      {/* Empty state */}
      {!loading && !error && integrations.length === 0 && (
        <Card>
          <EmptyState
            data-testid="integrations-empty"
            icon={Plug}
            title="No integrations configured"
            description="Configure a secret-update webhook or secret providers in dso.yaml to activate external integrations."
            compact
            nextStep="Add providers or webhook configuration in dso.yaml."
            nextStepIcon={Plug}
            action={
              <Link href="/configuration">
                <Button size="sm" className="h-8 gap-1.5 text-xs">
                  <span>Inspect Configuration</span>
                  <ArrowRight className="h-3 w-3" />
                </Button>
              </Link>
            }
          />
        </Card>
      )}

      {/* Main Content */}
      {!loading && !error && integrations.length > 0 && (
        <div className="space-y-8">
          {/* Summary KPI Tiles */}
          <div className="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-4 gap-4">
            <StatTile
              label="Secret Providers"
              value={totalProviderCount}
              icon={Database}
              tone={totalProviderCount > 0 ? 'success' : 'neutral'}
              description={
                configuredProviders.length > 0
                  ? configuredProviders.join(', ')
                  : 'Configured secret sources'
              }
            />
            <StatTile
              label="Webhook Listener"
              value={webhookEnabled ? (webhookAuth ? 'Active' : 'Missing Auth') : 'Disabled'}
              icon={Webhook}
              tone={webhookEnabled ? (webhookAuth ? 'success' : 'warning') : 'neutral'}
              description={webhookAuth ? 'Auth token configured' : 'No authentication token'}
            />
            <StatTile
              label="Notification Test"
              value={webhookCanTest ? 'Ready' : 'Unavailable'}
              icon={Send}
              tone={webhookCanTest ? 'success' : 'neutral'}
              description={
                webhookCanTest
                  ? 'Delivery verification ready'
                  : 'Webhook inactive or unauthenticated'
              }
            />
            <StatTile
              label="Provider Ecosystem"
              value="2 Native · 4 Plugins"
              icon={Boxes}
              tone="default"
              description="Native in-process & RPC plugin drivers"
            />
          </div>

          {/* PRIMARY SECTION: Configured Integration Points Cards */}
          <div className="space-y-4">
            <div>
              <h2 className="text-base font-semibold text-foreground">Configured Integration Points</h2>
              <p className="text-xs text-muted-foreground">
                Authoritative active connections and event listeners loaded from dso.yaml.
              </p>
            </div>

            <div data-testid="integrations-table" className="grid grid-cols-1 lg:grid-cols-2 gap-6">
              {/* Secret Providers Card */}
              <Card
                data-testid="integration-card-secret-providers"
                className="border-border/80 bg-card/75 flex flex-col justify-between transition-all hover:border-border/90"
              >
                <div>
                  <CardHeader className="border-b border-border/60 pb-4">
                    <div className="flex items-start justify-between gap-3">
                      <div className="flex items-center gap-3">
                        <div className="flex h-10 w-10 shrink-0 items-center justify-center rounded-lg border border-[#8B5CF6]/30 bg-[#8B5CF6]/10 text-[#8B5CF6]">
                          <Database className="h-5 w-5" />
                        </div>
                        <div>
                          <div className="flex items-center gap-2">
                            <CardTitle className="text-base font-semibold text-foreground">
                              Secret Providers
                            </CardTitle>
                            <span className="rounded bg-secondary/80 px-2 py-0.5 text-[10px] font-mono uppercase text-muted-foreground">
                              Provider Engine
                            </span>
                          </div>
                          <p className="mt-1 text-xs text-muted-foreground leading-relaxed">
                            Connects container workloads to upstream secret backends for automated retrieval and rotation.
                          </p>
                        </div>
                      </div>
                      <StatusBadge
                        status={totalProviderCount > 0 ? 'Loaded' : 'Unconfigured'}
                        tone={totalProviderCount > 0 ? 'success' : 'neutral'}
                      />
                    </div>
                  </CardHeader>

                  <CardContent className="p-5 space-y-4 text-xs">
                    <div className="grid grid-cols-2 gap-4 rounded-lg border border-border/50 bg-secondary/20 p-3.5">
                      <div>
                        <span className="text-muted-foreground text-[11px] block">Configured Providers</span>
                        <div className="mt-1 flex flex-wrap gap-1.5">
                          {configuredProviders.length > 0 ? (
                            configuredProviders.map((prov) => (
                              <span
                                key={prov}
                                className="inline-flex items-center gap-1 rounded border border-border/60 bg-secondary/60 px-2 py-0.5 font-mono text-[11px] text-foreground"
                              >
                                <ProviderIcon provider={prov} className="h-3 w-3" />
                                {prov}
                              </span>
                            ))
                          ) : (
                            <span className="font-mono text-muted-foreground">
                              {providerIntegration?.provider_count ?? 0} provider(s)
                            </span>
                          )}
                        </div>
                      </div>

                      <div>
                        <span className="text-muted-foreground text-[11px] block">In-Scope Secrets</span>
                        <span className="mt-1 block font-mono font-medium text-foreground text-sm">
                          {secrets.length} secret{secrets.length === 1 ? '' : 's'} managed
                        </span>
                      </div>

                      <div>
                        <span className="text-muted-foreground text-[11px] block">Driver Architecture</span>
                        <span className="mt-1 block text-muted-foreground/90 font-mono text-[11px]">
                          Native In-Process & Plugin IPC
                        </span>
                      </div>

                      <div>
                        <span className="text-muted-foreground text-[11px] block">Configuration Status</span>
                        <span className="mt-1 block text-emerald-400 font-medium text-[11px]">
                          Loaded from dso.yaml
                        </span>
                      </div>
                    </div>

                    <div className="text-[11px] text-muted-foreground leading-relaxed">
                      Provider credentials remain securely held by upstream sources or local environment mounts. Connectivity is verified on-demand during secret sync or rotation.
                    </div>
                  </CardContent>
                </div>

                <div className="border-t border-border/60 p-4 bg-secondary/10 flex items-center justify-between">
                  <span className="text-[11px] font-mono text-muted-foreground/80">
                    Source: dso.yaml · providers
                  </span>
                  <div className="flex items-center gap-2">
                    <Link href="/configuration">
                      <Button variant="outline" size="sm" className="h-8 gap-1.5 text-xs font-medium">
                        <span>Inspect Configuration</span>
                        <ArrowRight className="h-3 w-3" />
                      </Button>
                    </Link>
                  </div>
                </div>
              </Card>

              {/* Secret Update Webhook Card */}
              <Card
                data-testid="integration-card-secret-update-webhook"
                className="border-border/80 bg-card/75 flex flex-col justify-between transition-all hover:border-border/90"
              >
                <div>
                  <CardHeader className="border-b border-border/60 pb-4">
                    <div className="flex items-start justify-between gap-3">
                      <div className="flex items-center gap-3">
                        <div className="flex h-10 w-10 shrink-0 items-center justify-center rounded-lg border border-[#8B5CF6]/30 bg-[#8B5CF6]/10 text-[#8B5CF6]">
                          <Webhook className="h-5 w-5" />
                        </div>
                        <div>
                          <div className="flex items-center gap-2">
                            <CardTitle className="text-base font-semibold text-foreground">
                              Secret Update Webhook
                            </CardTitle>
                            <span className="rounded bg-secondary/80 px-2 py-0.5 text-[10px] font-mono uppercase text-muted-foreground">
                              Event Listener
                            </span>
                          </div>
                          <p className="mt-1 text-xs text-muted-foreground leading-relaxed">
                            Inbound HTTP listener triggering automated container restarts when upstream secrets change.
                          </p>
                        </div>
                      </div>
                      <StatusBadge
                        status={webhookEnabled ? (webhookAuth ? 'Active' : 'Missing Auth') : 'Disabled'}
                        tone={webhookEnabled ? (webhookAuth ? 'success' : 'warning') : 'neutral'}
                      />
                    </div>
                  </CardHeader>

                  <CardContent className="p-5 space-y-4 text-xs">
                    <div className="grid grid-cols-2 gap-4 rounded-lg border border-border/50 bg-secondary/20 p-3.5">
                      <div>
                        <span className="text-muted-foreground text-[11px] block">Listener Endpoint</span>
                        <code className="mt-1 inline-block rounded bg-black/25 px-1.5 py-0.5 font-mono text-[11px] text-foreground">
                          /api/events/secret-update
                        </code>
                      </div>

                      <div>
                        <span className="text-muted-foreground text-[11px] block">Authentication</span>
                        <span
                          className={cn(
                            'mt-1 block font-medium text-[11px]',
                            webhookAuth ? 'text-emerald-400' : 'text-amber-400'
                          )}
                        >
                          {webhookAuth ? 'Token / HMAC Configured' : 'No authentication token set'}
                        </span>
                      </div>

                      <div>
                        <span className="text-muted-foreground text-[11px] block">Listener State</span>
                        <span className="mt-1 block text-muted-foreground/90 font-mono text-[11px]">
                          {webhookEnabled ? 'Listening on API port' : 'Disabled in dso.yaml'}
                        </span>
                      </div>

                      <div>
                        <span className="text-muted-foreground text-[11px] block">Delivery Test Capability</span>
                        <span
                          className={cn(
                            'mt-1 block font-medium text-[11px]',
                            webhookCanTest ? 'text-emerald-400' : 'text-muted-foreground/70'
                          )}
                        >
                          {webhookCanTest ? 'Supported & Ready' : 'Unavailable (Requires Enabled + Auth)'}
                        </span>
                      </div>
                    </div>

                    {/* Delivery Test Action Panel */}
                    <div className="rounded-lg border border-border/50 bg-secondary/30 p-3.5 space-y-2.5">
                      <div className="flex flex-col sm:flex-row sm:items-center sm:justify-between gap-3">
                        <div>
                          <div className="font-semibold text-foreground text-xs flex items-center gap-1.5">
                            <Send className="h-3.5 w-3.5 text-[#8B5CF6]" />
                            <span>Test External Notifications</span>
                          </div>
                          <p className="text-[11px] text-muted-foreground mt-0.5">
                            Delivers a synthetic test event to configured webhook destinations.
                          </p>
                        </div>

                        <div className="shrink-0 flex items-center gap-2">
                          <Button
                            variant="outline"
                            size="sm"
                            data-testid="test-notification-button"
                            disabled={testPhase === 'testing' || !webhookCanTest}
                            onClick={handleTestNotification}
                            className="h-8 gap-1.5 text-xs font-medium"
                          >
                            <Send className={cn('h-3.5 w-3.5', testPhase === 'testing' && 'animate-spin')} />
                            <span>{testPhase === 'testing' ? 'Testing...' : 'Test Notification'}</span>
                          </Button>
                        </div>
                      </div>

                      {/* Explanation when disabled */}
                      {!webhookCanTest && (
                        <div className="flex items-start gap-2 pt-1 text-[11px] text-amber-400/90 leading-tight">
                          <AlertCircle className="h-3.5 w-3.5 shrink-0 mt-0.5" />
                          <span>
                            Test notification is unavailable because the webhook listener is disabled or missing authentication token in dso.yaml.
                          </span>
                        </div>
                      )}

                      {/* Test feedback */}
                      {testPhase === 'success' && (
                        <div
                          data-testid="test-notification-success"
                          className="flex items-center gap-2 pt-1 text-xs text-emerald-400 font-medium"
                        >
                          <CheckCircle2 className="h-3.5 w-3.5" />
                          <span>Test notification sent</span>
                        </div>
                      )}

                      {testPhase === 'failure' && (
                        <div
                          data-testid="test-notification-failure"
                          className="flex items-center gap-2 pt-1 text-xs text-red-400 font-medium"
                        >
                          <AlertCircle className="h-3.5 w-3.5" />
                          <span>
                            Test notification failed{testMessage ? `: ${testMessage}` : ''}
                          </span>
                        </div>
                      )}
                    </div>
                  </CardContent>
                </div>

                <div className="border-t border-border/60 p-4 bg-secondary/10 flex items-center justify-between">
                  <span className="text-[11px] font-mono text-muted-foreground/80">
                    Source: dso.yaml · agent.watch.webhook
                  </span>
                  <Link href="/configuration">
                    <Button variant="ghost" size="sm" className="h-8 gap-1.5 text-xs text-muted-foreground hover:text-foreground">
                      <span>Webhook Settings</span>
                      <ArrowRight className="h-3 w-3" />
                    </Button>
                  </Link>
                </div>
              </Card>
            </div>
          </div>

          {/* SECONDARY SECTION: Supported Provider Ecosystem */}
          <div className="space-y-4 pt-4 border-t border-border/40">
            <div>
              <div className="flex items-center gap-2">
                <h2 className="text-sm font-semibold text-foreground uppercase tracking-wide">
                  Supported Provider Ecosystem
                </h2>
                <span className="rounded bg-secondary/70 px-2 py-0.5 text-[10px] font-mono text-muted-foreground">
                  Reference Architecture
                </span>
              </div>
              <p className="mt-0.5 text-xs text-muted-foreground">
                Driver implementations supported by DSO. External plugins require binary compilation via <code className="rounded bg-black/25 px-1 py-0.5 text-[11px] text-foreground">docker dso system setup --providers &lt;name&gt;</code>.
              </p>
            </div>

            <div className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-4">
              {SUPPORTED_DRIVERS.map((driver) => {
                const isConfigured =
                  configuredProviders.some(
                    (p) => p.toLowerCase() === driver.id.toLowerCase() || p.toLowerCase().includes(driver.id.toLowerCase())
                  ) ||
                  (driver.id === 'file' && configuredProviders.includes('local'))

                const Icon = driver.icon
                return (
                  <Card
                    key={driver.id}
                    className="border-border/60 bg-card/50 p-4 space-y-3 transition-all hover:border-border/80 hover:bg-card/70 flex flex-col justify-between"
                  >
                    <div className="space-y-2.5">
                      <div className="flex items-start justify-between gap-2">
                        <div className="flex items-center gap-2.5">
                          <div className="flex h-8 w-8 shrink-0 items-center justify-center rounded-md border border-border/70 bg-secondary/50 text-foreground">
                            <Icon className="h-4 w-4" />
                          </div>
                          <div>
                            <h3 className="text-xs font-semibold text-foreground">{driver.name}</h3>
                            <span className="font-mono text-[10px] text-muted-foreground">
                              {driver.driverType}
                            </span>
                          </div>
                        </div>

                        {/* Status Pills */}
                        <div className="flex flex-col items-end gap-1">
                          {isConfigured ? (
                            <span className="rounded-full border border-emerald-500/30 bg-emerald-500/10 px-2 py-0.5 text-[10px] font-mono font-medium text-emerald-400">
                              Configured
                            </span>
                          ) : driver.implementationStatus === 'Implemented' ? (
                            <span className="rounded-full border border-[#8B5CF6]/30 bg-[#8B5CF6]/10 px-2 py-0.5 text-[10px] font-mono font-medium text-[#8B5CF6]">
                              Implemented
                            </span>
                          ) : (
                            <span className="rounded-full border border-amber-500/30 bg-amber-500/10 px-2 py-0.5 text-[10px] font-mono font-medium text-amber-400">
                              Unqualified Plugin
                            </span>
                          )}
                        </div>
                      </div>

                      <p className="text-[11px] text-muted-foreground leading-relaxed">
                        {driver.description}
                      </p>
                    </div>

                    <div className="pt-2 flex items-center justify-between text-[10px] font-mono text-muted-foreground/80 border-t border-border/40">
                      <span>Auth: {driver.authTypes}</span>
                      <span className="text-muted-foreground/60">{driver.id}</span>
                    </div>
                  </Card>
                )
              })}
            </div>

            {/* Provider Accuracy Notice */}
            <div className="rounded-lg border border-border/40 bg-secondary/15 p-3 text-[11px] text-muted-foreground flex items-center gap-2">
              <Info className="h-4 w-4 shrink-0 text-muted-foreground/70" />
              <span>
                <strong>Operational status note:</strong> A provider marked &quot;Configured&quot; is actively loaded from dso.yaml. Native drivers (file, env) execute in-process without dependencies; external plugins (vault, aws, azure, huawei) run out-of-process and must be compiled to <code className="rounded bg-black/25 px-1 py-0.2 text-[10px] text-foreground">/usr/local/lib/dso/plugins/</code>.
              </span>
            </div>
          </div>
        </div>
      )}
    </div>
  )
}
