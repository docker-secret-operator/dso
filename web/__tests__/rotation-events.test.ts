import { describe, it, expect } from 'vitest'
import { latestRotationOutcomes } from '@/lib/rotation-events'
import type { Event } from '@/hooks/useWebSocket'

// useWebSocket PREPENDS frames, so index 0 is the most recently ARRIVED event.
const ev = (secret: string | undefined, event_type: string, timestamp: string): Event => ({
  secret,
  event_type,
  timestamp,
  status: event_type === 'rotation_failed' ? 'failure' : 'success',
})

describe('latestRotationOutcomes (UI-01)', () => {
  it('returns nothing for an empty list', () => {
    expect(latestRotationOutcomes([]).size).toBe(0)
  })

  it('picks the newest event (index 0), not the oldest, for the same secret', () => {
    const events = [
      ev('db', 'rotation_failed', '2026-01-01T00:02:00Z'),
      ev('db', 'rotation_succeeded', '2026-01-01T00:01:00Z'),
    ]
    expect(latestRotationOutcomes(events).get('db')?.outcome).toBe('failed')
  })

  it('prefers the later timestamp when arrival order disagrees (history replay)', () => {
    // An older event replayed on reconnect arrives AFTER (index 0) a newer one.
    const events = [
      ev('db', 'rotation_failed', '2026-01-01T00:01:00Z'),
      ev('db', 'rotation_succeeded', '2026-01-01T00:05:00Z'),
    ]
    const entry = latestRotationOutcomes(events).get('db')
    expect(entry?.outcome).toBe('succeeded')
    expect(entry?.timestampMs).toBe(Date.parse('2026-01-01T00:05:00Z'))
  })

  it('falls back to arrival order for equal or unparseable timestamps', () => {
    const equal = [
      ev('db', 'rotation_succeeded', '2026-01-01T00:00:00Z'),
      ev('db', 'rotation_failed', '2026-01-01T00:00:00Z'),
    ]
    expect(latestRotationOutcomes(equal).get('db')?.outcome).toBe('succeeded')

    const unparseable = [
      ev('db', 'rotation_failed', 'not-a-date'),
      ev('db', 'rotation_succeeded', '2026-01-01T00:00:00Z'),
    ]
    expect(latestRotationOutcomes(unparseable).get('db')).toEqual({ outcome: 'failed', timestampMs: null })
  })

  it('keys outcomes per secret and ignores other items and irrelevant events', () => {
    const events = [
      ev('api-key', 'rotation_failed', '2026-01-01T00:03:00Z'),
      ev('db', 'secret_fetch', '2026-01-01T00:04:00Z'),
      ev(undefined, 'rotation_succeeded', '2026-01-01T00:05:00Z'),
      ev('', 'rotation_succeeded', '2026-01-01T00:05:00Z'),
      ev('db', 'rotation_succeeded', '2026-01-01T00:02:00Z'),
    ]
    const result = latestRotationOutcomes(events)
    expect(result.get('db')?.outcome).toBe('succeeded')
    expect(result.get('api-key')?.outcome).toBe('failed')
    expect(result.size).toBe(2)
  })
})
