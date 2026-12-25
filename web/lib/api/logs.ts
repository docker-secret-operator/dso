import { apiFetch } from '../api-fetch'
import type { Event } from '@/hooks/useWebSocket'

export type LogLevel = 'error' | 'warn' | 'info'

/**
 * GET /api/logs -- runtime diagnostic log entries from DSO's in-memory EventStore.
 * Serves real runtime telemetry entries, optionally bounded by limit and filtered
 * by backend status/severity.
 */
export async function fetchLogs(limit = 100, severity?: string): Promise<Event[]> {
  const params = new URLSearchParams({ limit: String(limit) })
  if (severity) params.set('severity', severity)
  const res = await apiFetch(`/api/logs?${params.toString()}`)
  if (!res.ok) {
    throw new Error(`Failed to load logs (${res.status})`)
  }
  const data = await res.json().catch(() => [])
  return Array.isArray(data) ? (data as Event[]) : []
}

/**
 * Classifies a raw EventStore entry into a canonical log level:
 * - 'error': explicit failure statuses or error message present
 * - 'warn': degraded states, warnings, or pending transitions
 * - 'info': successful rotations, healthy injections, standard telemetry
 */
export function classifyLogLevel(log: Event): LogLevel {
  const status = (log.status ?? '').toLowerCase()
  const eventType = (log.event_type ?? '').toLowerCase()

  // Degraded workloads and warnings represent degraded states (warn),
  // even if an error message/probe failure reason is recorded.
  if (
    ['degraded', 'warn', 'warning', 'pending', 'stale', 'unhealthy'].some((s) => status.includes(s)) ||
    eventType.includes('degraded')
  ) {
    return 'warn'
  }

  if (
    log.error ||
    ['failure', 'failed', 'error', 'critical', 'fatal'].some((s) => status.includes(s)) ||
    eventType.includes('failed')
  ) {
    return 'error'
  }

  return 'info'
}

/**
 * Determines the originating subsystem component for a log entry:
 * - 'TriggerEngine': secret rotation lifecycle and provider synchronization
 * - 'Injector': secret payload delivery and container signaling
 * - 'Watcher': container workload health and lifecycle monitoring
 * - 'AgentDaemon': Unix domain socket authentication and audit logging
 * - 'Core': generic platform events
 */
export function getLogComponent(log: Event): string {
  const eventType = (log.event_type ?? '').toLowerCase()

  if (eventType.includes('rotation') || eventType.includes('rotate')) {
    return 'TriggerEngine'
  }
  if (eventType.includes('signal') || eventType.includes('inject') || eventType.includes('delivery')) {
    return 'Injector'
  }
  if (eventType.includes('degraded') || eventType.includes('recovered') || eventType.includes('watch')) {
    return 'Watcher'
  }
  if (eventType.includes('fetch') || eventType.includes('auth') || log.user) {
    return 'AgentDaemon'
  }
  if (log.provider) {
    return `Provider:${log.provider}`
  }
  return 'Core'
}

/**
 * Produces a clear, safe, human-readable operational message for a log entry
 * without leaking raw credentials or provider connection tokens.
 */
export function getLogMessage(log: Event): string {
  if (log.error) {
    return log.error
  }

  const eventType = log.event_type ?? 'event'
  const target = log.secret ?? log.container ?? log.provider ?? 'workload'

  switch (eventType) {
    case 'rotation_failed':
      return `Secret rotation failed for ${target}`
    case 'rotation_succeeded':
      return `Secret rotation completed successfully for ${target}`
    case 'signal_failed':
    case 'injection_failed':
      return `Signal delivery failed for container ${target}`
    case 'signal_success':
    case 'injection_success':
      return `Signal delivered successfully to container ${target}`
    case 'service_degraded':
      return `Container workload ${target} health state marked degraded`
    case 'service_recovered':
      return `Container workload ${target} recovered healthy status`
    case 'secret_fetch':
      return `Secret ${target} retrieved by operator ${log.user ?? 'client'}`
    default:
      return `${eventType.replace(/_/g, ' ')} (${log.status ?? 'recorded'}) for ${target}`
  }
}

/**
 * Extracts the primary resource identifier associated with the log entry.
 */
export function getLogResource(log: Event): string | undefined {
  return log.secret ?? log.container ?? (log.provider ? `provider:${log.provider}` : undefined)
}
