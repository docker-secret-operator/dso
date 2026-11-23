import { apiFetch } from '../api-fetch'

/**
 * Liveness (/health) and readiness (/readyz) are separate questions:
 *  - alive:  the agent process is up and answering HTTP.
 *  - ready:  the agent can safely serve DSO operations (required checks pass).
 * Readiness reflects wiring and recorded state, not a live Docker or provider
 * probe; "container_watcher: ok" means the watcher is wired, NOT that the
 * Docker daemon is reachable.
 */
export type CheckState = 'ok' | 'unavailable' | 'failed' | 'disabled' | string

export interface ReadinessReport {
  state: 'ready' | 'not_ready' | 'unknown'
  checks: Record<string, CheckState>
  optional: Record<string, CheckState>
}

export async function fetchLiveness(): Promise<boolean> {
  try {
    const res = await apiFetch('/health')
    return res.ok
  } catch {
    return false
  }
}

/** /readyz answers 503 with a JSON body when not ready, so both codes are parsed. */
export async function fetchReadiness(): Promise<ReadinessReport> {
  try {
    const res = await apiFetch('/readyz')
    if (res.status !== 200 && res.status !== 503) return { state: 'unknown', checks: {}, optional: {} }
    const data = await res.json()
    if ((data?.status !== 'ready' && data?.status !== 'not_ready') || typeof data?.checks !== 'object') {
      return { state: 'unknown', checks: {}, optional: {} }
    }
    return { state: data.status, checks: data.checks ?? {}, optional: data.optional ?? {} }
  } catch {
    return { state: 'unknown', checks: {}, optional: {} }
  }
}
