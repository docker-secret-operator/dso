import { apiFetch } from '../api-fetch'

/**
 * GET /api/recovery -- read-only view of the agent's rotation journal (same
 * document as `dso recovery list --json`, minus host paths). Nothing here
 * mutates recovery state; the page exposes no recovery actions.
 */
export type RecoveryBlocks = 'yes' | 'possibly' | 'no'

export interface RecoveryRecord {
  journal_key: string
  key_shape: string
  rotation_id?: string
  provider?: string
  secret?: string
  service?: string
  strategy?: string
  status: string
  last_transition?: string
  pending_intent?: string
  operation_state?: string
  manual_reasons?: string[]
  last_update: string
  error_message?: string
  detail?: string
  blocks_new_rotations: RecoveryBlocks | string
  unrecognized?: string[]
}

export interface RecoveryReport {
  schema_version: number
  journal_state: 'ok' | 'absent' | 'state_dir_missing' | 'unreadable' | 'corrupt' | string
  journal_error?: string
  all_rotations_blocked: boolean
  records: RecoveryRecord[]
  resolved_records: number
  preserved_files?: string[]
  blocked: boolean
}

export async function fetchRecovery(): Promise<RecoveryReport> {
  const res = await apiFetch('/api/recovery')
  if (!res.ok) {
    throw new Error(`Failed to load recovery state (${res.status})`)
  }
  const data = await res.json()
  if (typeof data?.journal_state !== 'string' || !Array.isArray(data?.records)) {
    throw new Error('Recovery response was not in the expected format')
  }
  return data as RecoveryReport
}
