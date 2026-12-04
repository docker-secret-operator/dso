import { describe, it, expect, vi, beforeEach } from 'vitest'
import { AxiosError, AxiosHeaders } from 'axios'
import { ApiError, AuthenticationError, ForbiddenError, NetworkError, TimeoutError } from '@/lib/errors'

const getMock = vi.fn()
vi.mock('@/lib/api-client', () => ({
  apiClient: { client: { get: (...args: unknown[]) => getMock(...args) } },
  default: { client: { get: (...args: unknown[]) => getMock(...args) } },
}))

import { checkSession, isAuthRejection } from '@/lib/api/auth'

function rawAxiosError(status: number): AxiosError {
  const config = { headers: new AxiosHeaders() }
  return new AxiosError('failed', 'ERR_BAD_RESPONSE', config, null, {
    status,
    statusText: '',
    headers: {},
    config,
    data: null,
  })
}

describe('checkSession (UI-02)', () => {
  // Block body: a function returned from beforeEach is run as teardown, and
  // mockReset() returns the mock itself.
  beforeEach(() => {
    getMock.mockReset()
  })

  it('resolves true for 200 {"authenticated":true}', async () => {
    getMock.mockResolvedValue({ data: { authenticated: true, username: 'op' } })
    await expect(checkSession()).resolves.toBe(true)
  })

  it('resolves false when a 200 does not report authenticated', async () => {
    getMock.mockResolvedValue({ data: { authenticated: false } })
    await expect(checkSession()).resolves.toBe(false)
  })

  it.each([
    ['401 (typed)', () => new AuthenticationError()],
    ['403 (typed)', () => new ForbiddenError()],
    ['401 (raw axios)', () => rawAxiosError(401)],
    ['403 (raw axios)', () => rawAxiosError(403)],
  ])('resolves false only for an explicit auth rejection: %s', async (_label, makeError) => {
    getMock.mockRejectedValue(makeError())
    await expect(checkSession()).resolves.toBe(false)
  })

  it.each([
    ['network error / offline', () => new NetworkError()],
    ['timeout', () => new TimeoutError()],
    ['500', () => new ApiError(500, 'server error')],
    ['503', () => new ApiError(503, 'unavailable')],
    ['404 (webui disabled)', () => new ApiError(404, 'not found')],
    ['raw fetch rejection', () => new TypeError('Failed to fetch')],
    ['raw axios 502', () => rawAxiosError(502)],
  ])('rejects (does NOT report logged out) on %s', async (_label, makeError) => {
    const error = makeError()
    getMock.mockRejectedValue(error)
    await expect(checkSession()).rejects.toBe(error)
  })
})

describe('isAuthRejection', () => {
  it('is false for non-auth failures and non-errors', () => {
    expect(isAuthRejection(new NetworkError())).toBe(false)
    expect(isAuthRejection(new ApiError(500, 'x'))).toBe(false)
    expect(isAuthRejection('401')).toBe(false)
    expect(isAuthRejection(undefined)).toBe(false)
  })
})
