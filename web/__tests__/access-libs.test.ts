import { describe, it, expect, vi, beforeEach } from 'vitest'
import { parseUserAgent, describeClient } from '@/lib/user-agent'
import { formatRemaining, formatDurationSeconds } from '@/lib/duration'

const apiFetchMock = vi.fn()
vi.mock('@/lib/api-fetch', () => ({ apiFetch: (...a: unknown[]) => apiFetchMock(...a) }))

import { fetchAuthActivity } from '@/lib/api/auth-activity'
import { fetchAuthPolicy } from '@/lib/api/auth-policy'

describe('parseUserAgent', () => {
  it.each([
    ['Mozilla/5.0 (X11; Linux x86_64) Chrome/130.0.0.0 Safari/537.36', 'Chrome 130', 'Linux'],
    ['Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/130.0 Safari/537.36 Edg/130.0', 'Edge 130', 'Windows 10/11'],
    ['Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Version/17.1 Safari/605.1.15', 'Safari 17', 'macOS'],
    ['Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) Version/17.0 Mobile Safari/604.1', 'Safari 17', 'iOS'],
    ['Mozilla/5.0 (Android 14; Mobile; rv:130.0) Gecko/130.0 Firefox/130.0', 'Firefox 130', 'Android'],
    ['curl/8.5.0', 'curl 8.5.0', null],
  ])('%s', (ua, browser, os) => {
    expect(parseUserAgent(ua)).toEqual({ browser, os })
  })

  it('returns nulls, never invented values, for missing or unrecognised input', () => {
    expect(parseUserAgent(undefined)).toEqual({ browser: null, os: null })
    expect(parseUserAgent('')).toEqual({ browser: null, os: null })
    expect(describeClient('totally-custom-agent')).toBeNull()
  })

  it('does not execute or interpret markup inside a hostile User-Agent', () => {
    expect(describeClient('<img src=x onerror=alert(1)> Chrome/130')).toBe('Chrome 130')
  })
})

describe('duration helpers', () => {
  it('formats remaining time', () => {
    expect(formatRemaining(0)).toBe('Expired')
    expect(formatRemaining(-5)).toBe('Expired')
    expect(formatRemaining(45_000)).toBe('45s')
    expect(formatRemaining(10 * 60_000 + 30_000)).toBe('10m 30s')
    expect(formatRemaining(2 * 3600_000 + 4 * 60_000)).toBe('2h 4m')
    expect(formatRemaining(26 * 3600_000)).toBe('1d 2h')
    expect(formatRemaining(NaN)).toBe('—')
  })
  it('formats configured durations', () => {
    expect(formatDurationSeconds(1800)).toBe('30 min')
    expect(formatDurationSeconds(86400)).toBe('24 h')
    expect(formatDurationSeconds(0)).toBe('No limit')
    expect(formatDurationSeconds(90)).toBe('90 s')
  })
})

const jsonRes = (status: number, body: unknown = {}) => ({ ok: status >= 200 && status < 300, status, json: async () => body })

describe('fetchAuthActivity (bounded endpoint)', () => {
  beforeEach(() => {
    apiFetchMock.mockReset()
  })

  it('asks for one bounded page and maps the redacted fields', async () => {
    apiFetchMock.mockResolvedValue(
      jsonRes(200, {
        events: [
          { seq: 4, time: 't4', event: 'auth_login', actor: 'unauthenticated', status: 'rate_limited' },
          { seq: 3, time: 't3', event: 'session_revoke', actor: 'webui:user:operator', status: 'success' },
        ],
        has_more: true,
        next_before_seq: 3,
        window_truncated: false,
        verified_through_seq: 9,
      })
    )
    const a = await fetchAuthActivity(2)
    expect(apiFetchMock).toHaveBeenCalledWith('/api/audit/auth-activity?limit=2')
    expect(a.error).toBeNull()
    expect(a.events).toEqual([
      { seq: 4, time: 't4', event: 'auth_login', actor: 'unauthenticated', status: 'rate_limited' },
      { seq: 3, time: 't3', event: 'session_revoke', actor: 'webui:user:operator', status: 'success' },
    ])
    expect(a.hasMore).toBe(true)
    expect(a.nextBeforeSeq).toBe(3)
  })

  it('passes the cursor through for the next page', async () => {
    apiFetchMock.mockResolvedValue(jsonRes(200, { events: [], has_more: false }))
    await fetchAuthActivity(25, 17)
    expect(apiFetchMock).toHaveBeenCalledWith('/api/audit/auth-activity?limit=25&before_seq=17')
  })

  it('never downloads the full export', async () => {
    apiFetchMock.mockResolvedValue(jsonRes(200, { events: [] }))
    await fetchAuthActivity()
    expect(apiFetchMock.mock.calls.every((c) => !String(c[0]).includes('/api/audit/export'))).toBe(true)
  })

  it('skips malformed or foreign records instead of guessing', async () => {
    apiFetchMock.mockResolvedValue(
      jsonRes(200, {
        events: [null, { event: 'auth_login' }, { seq: 1, time: 't', event: 'manual_rotation_triggered', status: 'success' }, { seq: 9, time: 't', event: 'auth_logout', status: 'success' }],
      })
    )
    const a = await fetchAuthActivity()
    expect(a.events).toHaveLength(1)
    expect(a.events[0].actor).toBe('unknown')
  })

  it('surfaces only the redacted fields even if the server sent more', async () => {
    apiFetchMock.mockResolvedValue(jsonRes(200, { events: [{ seq: 1, time: 't', event: 'auth_login', actor: 'u', status: 'success', hash: 'SECRETHASH', prev_hash: 'P' }] }))
    expect(JSON.stringify(await fetchAuthActivity())).not.toContain('SECRETHASH')
  })

  it('explains an unavailable trail', async () => {
    apiFetchMock.mockResolvedValue(jsonRes(503))
    expect((await fetchAuthActivity()).error).toMatch(/not enabled/)
    apiFetchMock.mockResolvedValue(jsonRes(500))
    expect((await fetchAuthActivity()).error).toMatch(/500/)
    apiFetchMock.mockResolvedValue(jsonRes(400))
    expect((await fetchAuthActivity()).error).toMatch(/400/)
  })

  it('reports a network failure without throwing', async () => {
    apiFetchMock.mockImplementation(() => Promise.reject(new Error('network')))
    await expect(fetchAuthActivity()).resolves.toMatchObject({ events: [], error: expect.stringMatching(/could not be read/) })
  })
})

describe('fetchAuthPolicy', () => {
  beforeEach(() => {
    apiFetchMock.mockReset()
  })
  it('returns null on failure or a malformed body, never a fabricated policy', async () => {
    apiFetchMock.mockResolvedValue({ ok: false, status: 500, json: async () => ({}) })
    expect(await fetchAuthPolicy()).toBeNull()
    apiFetchMock.mockResolvedValue({ ok: true, status: 200, json: async () => ({ hello: 1 }) })
    expect(await fetchAuthPolicy()).toBeNull()
  })

  it('returns null when the request itself fails', async () => {
    apiFetchMock.mockImplementation(() => Promise.reject(new Error('x')))
    await expect(fetchAuthPolicy()).resolves.toBeNull()
  })
})
