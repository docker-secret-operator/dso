import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { apiFetch } from '@/lib/api-fetch'
import { AuthenticationError } from '@/lib/errors'

describe('apiFetch', () => {
  const originalFetch = global.fetch

  afterEach(() => {
    global.fetch = originalFetch
  })

  beforeEach(() => {
    vi.restoreAllMocks()
  })

  it('returns the response as-is on a normal successful fetch', async () => {
    const okResponse = new Response(JSON.stringify({ ok: true }), { status: 200 })
    global.fetch = vi.fn().mockResolvedValue(okResponse)

    const res = await apiFetch('/api/secrets')
    expect(res.status).toBe(200)
  })

  it('throws AuthenticationError on a 401 instead of returning the response', async () => {
    const unauthorized = new Response(null, { status: 401 })
    global.fetch = vi.fn().mockResolvedValue(unauthorized)

    await expect(apiFetch('/api/secrets')).rejects.toBeInstanceOf(AuthenticationError)
  })

  it('sends the operator to /login when the session has ended', async () => {
    const location = { pathname: '/dashboard/', href: '' }
    vi.stubGlobal('window', { ...window, location })
    global.fetch = vi.fn().mockResolvedValue(new Response(null, { status: 401 }))

    await expect(apiFetch('/api/logs')).rejects.toBeInstanceOf(AuthenticationError)
    expect(location.href).toBe('/login')

    Object.assign(location, { pathname: '/login/', href: '' }) // no reload loop
    await expect(apiFetch('/api/logs')).rejects.toBeInstanceOf(AuthenticationError)
    expect(location.href).toBe('')
    vi.unstubAllGlobals()
  })

  it('does not throw for other non-OK statuses (left to the caller)', async () => {
    const serverError = new Response(null, { status: 500 })
    global.fetch = vi.fn().mockResolvedValue(serverError)

    const res = await apiFetch('/api/secrets')
    expect(res.status).toBe(500)
  })

  it('always sends credentials: include', async () => {
    const okResponse = new Response(JSON.stringify({}), { status: 200 })
    const fetchMock = vi.fn().mockResolvedValue(okResponse)
    global.fetch = fetchMock

    await apiFetch('/api/secrets')
    expect(fetchMock).toHaveBeenCalledWith('/api/secrets', expect.objectContaining({ credentials: 'include' }))
  })

  it('marks requests made after a minute without input as background', async () => {
    const fetchMock = vi.fn().mockImplementation(async () => new Response('{}', { status: 200 }))
    global.fetch = fetchMock
    const now = Date.now()
    const clock = vi.spyOn(Date, 'now')
    const header = () => (fetchMock.mock.lastCall![1].headers as Headers).get('X-DSO-Background')

    clock.mockReturnValue(now + 10 * 60_000)
    await apiFetch('/api/logs')
    expect(header()).toBe('1')

    window.dispatchEvent(new Event('keydown'))
    await apiFetch('/api/logs')
    expect(header()).toBeNull()
    clock.mockRestore()
  })
})
