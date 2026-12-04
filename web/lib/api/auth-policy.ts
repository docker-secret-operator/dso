import { apiFetch } from '../api-fetch'

/**
 * GET /api/auth/policy: the session and login policy the server enforces, plus whether
 * API-token authentication is configured. It never carries a credential; the API token
 * appears only as an HMAC-derived fingerprint (the identifier the audit log uses).
 */
export interface AuthPolicy {
  server_time: string
  webui: {
    enabled: boolean
    idle_timeout_seconds: number
    max_lifetime_seconds: number
    session_capacity: number
    active_sessions: number
    cookie_name: string
    cookie_http_only: boolean
    cookie_same_site: string
    cookie_secure: boolean
    login_max_failures: number
    login_window_seconds: number
  }
  api: {
    token_configured: boolean
    token_fingerprint?: string
  }
}

/** Returns null when the policy cannot be read, so the page never shows invented values. */
export async function fetchAuthPolicy(): Promise<AuthPolicy | null> {
  try {
    const res = await apiFetch('/api/auth/policy')
    if (!res.ok) return null
    const data = await res.json()
    if (!data || typeof data !== 'object' || !data.webui || !data.api || typeof data.server_time !== 'string') return null
    return data as AuthPolicy
  } catch {
    return null
  }
}
