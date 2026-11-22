import type { Event } from '@/hooks/useWebSocket'

/**
 * Derives the latest rotation outcome per secret from the live WebSocket
 * event list (UI-01).
 *
 * Ordering contract: useWebSocket PREPENDS each frame, so `events` is
 * newest-ARRIVAL-first. Arrival order is not event order, though: the
 * server replays its recent history on every (re)connect
 * (internal/server/rest.go handleEventWS), so an old event can arrive after
 * a newer one. The event's own `timestamp` therefore wins when both
 * candidates have a parseable one; otherwise (unparseable or equal
 * timestamps) the most recently ARRIVED event wins.
 */

export type RotationOutcome = 'succeeded' | 'failed'

export interface RotationOutcomeEntry {
  outcome: RotationOutcome
  /** Parsed event timestamp in ms, or null when it is not a valid date. */
  timestampMs: number | null
}

const OUTCOME_BY_EVENT_TYPE: Record<string, RotationOutcome> = {
  rotation_succeeded: 'succeeded',
  rotation_failed: 'failed',
}

export function parseEventTimestamp(timestamp: unknown): number | null {
  if (typeof timestamp !== 'string') return null
  const ms = Date.parse(timestamp)
  return Number.isNaN(ms) ? null : ms
}

/** True when `candidate` should replace `current` as the latest event.
 * `candidate` always arrived EARLIER than `current` (we walk newest-first). */
function isStrictlyNewer(candidate: number | null, current: number | null): boolean {
  return candidate !== null && current !== null && candidate > current
}

export function latestRotationOutcomes(events: readonly Event[]): Map<string, RotationOutcomeEntry> {
  const latest = new Map<string, RotationOutcomeEntry>()
  for (const event of events) {
    const outcome = event.event_type ? OUTCOME_BY_EVENT_TYPE[event.event_type] : undefined
    if (!outcome || typeof event.secret !== 'string' || event.secret === '') continue

    const timestampMs = parseEventTimestamp(event.timestamp)
    const current = latest.get(event.secret)
    if (!current || isStrictlyNewer(timestampMs, current.timestampMs)) {
      latest.set(event.secret, { outcome, timestampMs })
    }
  }
  return latest
}
