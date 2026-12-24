import { apiFetch } from '../api-fetch'

/** The authentication-related events in the durable audit trail. */
export const AUTH_EVENT_NAMES = ['auth_login', 'auth_logout', 'session_revoke', 'sessions_revoke_others', 'emergency_access_removal'] as const
export type AuthEventName = (typeof AUTH_EVENT_NAMES)[number]

export interface AuthActivityEvent {
  seq: number
  time: string
  event: AuthEventName
  actor: string
  status: string
}

export interface AuthActivity {
  events: AuthActivityEvent[]
  /** Set when the durable audit trail could not be read; events is then empty. */
  error: string | null
  /** True when older events exist (continue with beforeSeq = nextBeforeSeq). */
  hasMore?: boolean
  nextBeforeSeq?: number
  /** True when older events exist in the ledger beyond what the server indexes. */
  windowTruncated?: boolean
}

/**
 * Reads one bounded page of authentication events from GET /api/audit/auth-activity, which
 * serves them from the same durable, hash-chained audit ledger the export uses (verified
 * server-side before it answers). Newest first. A record without the fields this view needs
 * is skipped rather than guessed at, and nothing but seq/time/event/actor/status is read.
 */
export async function fetchAuthActivity(limit = 25, beforeSeq?: number): Promise<AuthActivity> {
  try {
    const params = new URLSearchParams({ limit: String(limit) })
    if (beforeSeq !== undefined) params.set('before_seq', String(beforeSeq))
    const res = await apiFetch(`/api/audit/auth-activity?${params.toString()}`)
    if (res.status === 503) return { events: [], error: 'The durable audit trail is not enabled on this agent.' }
    if (!res.ok) return { events: [], error: `The audit trail could not be read (${res.status}).` }
    const data = await res.json()
    const names = new Set<string>(AUTH_EVENT_NAMES)
    const events: AuthActivityEvent[] = []
    for (const rec of Array.isArray(data?.events) ? data.events : []) {
      if (!rec || typeof rec.event !== 'string' || !names.has(rec.event)) continue
      if (typeof rec.time !== 'string' || typeof rec.status !== 'string') continue
      events.push({
        seq: typeof rec.seq === 'number' ? rec.seq : 0,
        time: rec.time,
        event: rec.event as AuthEventName,
        actor: typeof rec.actor === 'string' ? rec.actor : 'unknown',
        status: rec.status,
      })
    }
    return {
      events,
      error: null,
      hasMore: data?.has_more === true,
      nextBeforeSeq: typeof data?.next_before_seq === 'number' ? data.next_before_seq : undefined,
      windowTruncated: data?.window_truncated === true,
    }
  } catch {
    return { events: [], error: 'The audit trail could not be read.' }
  }
}
