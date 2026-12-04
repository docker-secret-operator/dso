import { apiFetch } from '../api-fetch'

/**
 * GET /api/delivery/{service} -- what the agent's rotation JOURNAL records about
 * secret delivery for one service. It is evidence of what the agent wrote, not a
 * live inspection: even `delivered_verified` does not mean the secret currently
 * mounted in a running container was independently checked. No secret values are
 * ever returned.
 */
export type DeliveryStatus =
  | 'delivered_verified'
  | 'reported_unverified'
  | 'pending'
  | 'blocked'
  | 'failed'
  | 'unknown'

export interface DeliveryRecord {
  rotation_id?: string
  secret?: string
  provider?: string
  strategy?: string
  status: string
  last_transition?: string
  operation_state?: string
  last_update: string
  attempted_version?: string
  gated_delivery: boolean
  delivery_verified: boolean
  delivered_version_count: number
  dispatch_targets?: number
  dispatch_finalized: boolean
}

export interface DeliveryReport {
  schema_version: number
  service: string
  delivery_status: DeliveryStatus | string
  reason: string
  journal_state: string
  blocked: boolean
  secrets: string[]
  latest?: DeliveryRecord
  records: DeliveryRecord[]
  unattributed_records: number
  limitations: string[]
}

export const SERVICE_NAME_PATTERN = /^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$/

export async function fetchDelivery(service: string): Promise<DeliveryReport> {
  if (!SERVICE_NAME_PATTERN.test(service)) {
    throw new Error('Enter a valid service name (letters, digits, ".", "_" or "-")')
  }
  const res = await apiFetch(`/api/delivery/${encodeURIComponent(service)}`)
  if (!res.ok) {
    throw new Error(`Failed to load delivery diagnostics (${res.status})`)
  }
  const data = await res.json()
  if (typeof data?.delivery_status !== 'string' || !Array.isArray(data?.records)) {
    throw new Error('Delivery response was not in the expected format')
  }
  return data as DeliveryReport
}
