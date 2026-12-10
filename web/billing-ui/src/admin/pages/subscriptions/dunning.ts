import type { SubscriptionDunning } from "#orck/wire"
import { formatDate } from "#orba/lib/format"

export function dunningPauseLabel(pauseReason?: string): string {
  switch (pauseReason) {
    case "provider_writes_disabled":
      return "Paused (read-only mode)"
    case "automatic_collection_paused":
      return "Paused (automatic collection off)"
    default:
      return "Paused"
  }
}

export function dunningPauseDescription(pauseReason?: string): string {
  switch (pauseReason) {
    case "provider_writes_disabled":
      return "Automatic dunning retries are paused while provider writes are disabled (read-only mode). Scheduled retry dates will not run until writes are enabled."
    case "automatic_collection_paused":
      return "Automatic dunning retries are paused while automatic collection is off. Scheduled retry dates will not run until collection is enabled."
    default:
      return "Automatic dunning retries are currently paused. Scheduled retry dates will not run until collection resumes."
  }
}

// dunningSummary is one line for a dunning case: the declines so far and
// what comes next.
export function dunningSummary(d: SubscriptionDunning): string {
  const declined = `${d.attempts} declined`
  if (d.waiting_for_new_card) {
    const base = `${declined} · needs a new card by ${formatDate(d.final_retry_at)}`
    return d.paused ? `${base} · ${dunningPauseLabel(d.pause_reason)}` : base
  }
  const left =
    d.retries_left === null ? "provider retries" : `${d.retries_left} left`
  if (d.paused) {
    return `${declined} · ${left} · ${dunningPauseLabel(d.pause_reason)}`
  }
  const next = d.next_retry_at ? ` · next ${formatDate(d.next_retry_at)}` : ""
  return `${declined} · ${left}${next}`
}
