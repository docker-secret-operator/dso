import { fetchLiveness, fetchReadiness, type ReadinessReport, type CheckState } from './readiness'
import { fetchRecovery, type RecoveryReport } from './recovery'
import { fetchAuthPolicy, type AuthPolicy } from './auth-policy'
import { fetchAuditStatus, type AuditStatus } from './audit'

export {
  fetchLiveness,
  fetchReadiness,
  fetchRecovery,
  fetchAuthPolicy,
  fetchAuditStatus,
  type ReadinessReport,
  type CheckState,
  type RecoveryReport,
  type AuthPolicy,
  type AuditStatus,
}

export type SubsystemStatusCategory = 'healthy' | 'degraded' | 'unavailable' | 'disabled' | 'not_reported'

export interface SubsystemStatus {
  key: string
  label: string
  rawState: string
  category: SubsystemStatusCategory
  categoryLabel: string
  isOptional: boolean
}

/**
 * Normalizes a raw readiness check state into a canonical UI category:
 * - 'healthy': 'ok'
 * - 'degraded': 'failed' or explicitly degraded
 * - 'unavailable': 'unavailable'
 * - 'disabled': 'disabled'
 * - 'not_reported': missing, null, or unrecognized
 */
export function classifySubsystemState(raw?: string): {
  category: SubsystemStatusCategory
  label: string
} {
  const s = (raw ?? '').toLowerCase().trim()
  if (s === 'ok' || s === 'ready' || s === 'healthy') {
    return { category: 'healthy', label: 'Healthy' }
  }
  if (s === 'failed' || s === 'corrupt' || s === 'unreadable' || s === 'degraded') {
    return { category: 'degraded', label: 'Degraded' }
  }
  if (s === 'unavailable') {
    return { category: 'unavailable', label: 'Unavailable' }
  }
  if (s === 'disabled') {
    return { category: 'disabled', label: 'Disabled' }
  }
  return { category: 'not_reported', label: 'Not Reported' }
}

/** Formats seconds into human-readable duration like "30m" or "24h". */
export function formatSecondsToDuration(seconds: number): string {
  if (seconds <= 0) return '0s'
  const hours = Math.floor(seconds / 3600)
  const minutes = Math.floor((seconds % 3600) / 60)
  const remainingSeconds = seconds % 60

  const parts: string[] = []
  if (hours > 0) parts.push(`${hours}h`)
  if (minutes > 0) parts.push(`${minutes}m`)
  if (remainingSeconds > 0 && hours === 0) parts.push(`${remainingSeconds}s`)

  return parts.join(' ') || `${seconds}s`
}
