/** Compact countdown text for a remaining time in milliseconds ("12m 30s", "2h 4m", "Expired"). */
export function formatRemaining(ms: number): string {
  if (!Number.isFinite(ms)) return '—'
  if (ms <= 0) return 'Expired'
  const s = Math.floor(ms / 1000)
  const d = Math.floor(s / 86400)
  const h = Math.floor((s % 86400) / 3600)
  const m = Math.floor((s % 3600) / 60)
  if (d > 0) return `${d}d ${h}h`
  if (h > 0) return `${h}h ${m}m`
  if (m > 0) return `${m}m ${s % 60}s`
  return `${s}s`
}

/** A configured length of time in seconds, as "30 min", "24 h" or "No limit" for 0. */
export function formatDurationSeconds(sec: number): string {
  if (!sec || sec <= 0) return 'No limit'
  if (sec % 3600 === 0) return `${sec / 3600} h`
  if (sec % 60 === 0) return `${sec / 60} min`
  return `${sec} s`
}
