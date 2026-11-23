import { apiFetch } from '../api-fetch'

/**
 * Wire shape for GET /api/alerts (see internal/server/rest.go
 * handleAlerts / internal/alert.Alert). Alerts are DSO's event-based
 * operational alert records: enough to know what broke, where, and whether
 * it's still broken. Message is always a fixed, templated string -- never raw
 * provider error text or a secret value.
 */
export type AlertType = 'rotation_failed' | 'injection_failed' | 'service_degraded'
export type AlertStatus = 'firing' | 'resolved'
export type AlertSeverity = 'critical' | 'warning' | 'info' | string

export interface Alert {
  id: string
  type: AlertType | string
  severity: AlertSeverity
  status: AlertStatus | string
  resource: string
  message: string
  dedup_key: string
  first_triggered_at: string
  last_triggered_at: string
  resolved_at?: string
}

export interface AlertsResponse {
  alerts: Alert[]
  total_count: number
}

export async function fetchAlerts(): Promise<AlertsResponse> {
  const res = await apiFetch('/api/alerts')
  if (!res.ok) {
    throw new Error(`Failed to load alerts (${res.status})`)
  }
  return res.json()
}

/**
 * Returns true if an alert is currently in the 'firing' state.
 */
export function isAlertActive(alert: Alert): boolean {
  return alert.status.toLowerCase() === 'firing'
}

/**
 * Classifies an alert into a canonical severity level ('critical' | 'warning' | 'info')
 * based on backend severity, alert type, and resolution status.
 */
export function classifySeverity(alert: Alert): 'critical' | 'warning' | 'info' {
  if (alert.status.toLowerCase() === 'resolved') {
    return 'info'
  }
  const sev = (alert.severity ?? '').toLowerCase()
  if (sev === 'warning' || sev === 'warn') return 'warning'
  if (sev === 'info' || sev === 'informational') return 'info'

  // Service degradation represents a degraded container state (warning)
  // while rotation and injection failures represent hard operational failures (critical).
  if (alert.type === 'service_degraded') {
    return 'warning'
  }
  if (sev === 'critical') return 'critical'
  return 'critical'
}

/**
 * Determines whether the resource associated with an alert is a secret or container.
 */
export function resourceKindForAlert(type: string): 'secret' | 'container' | 'unknown' {
  const t = type.toLowerCase()
  if (t.includes('rotation') || t.includes('secret')) {
    return 'secret'
  }
  if (t.includes('injection') || t.includes('signal') || t.includes('degraded') || t.includes('container') || t.includes('service')) {
    return 'container'
  }
  return 'unknown'
}
