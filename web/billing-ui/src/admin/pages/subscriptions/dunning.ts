import type {
  CurrencyAmount,
  DunningAgingBucket,
  SubscriptionDunning,
} from "#orck/wire"
import { formatDate, formatMoneyCode } from "#orba/lib/format"

export function formatMRRTotals(mrr: CurrencyAmount[] | undefined): string {
  if (!mrr || mrr.length === 0) return "$0 / mo"
  return mrr
    .map((entry) => `${formatMoneyCode(entry.amount, entry.currency)} / mo`)
    .join(" · ")
}

export function dunningAgeBucketLabel(
  bucket: DunningAgingBucket["bucket"]
): string {
  switch (bucket) {
    case "0_3d":
      return "0–3d"
    case "4_7d":
      return "4–7d"
    case "8_14d":
      return "8–14d"
    case "15d_plus":
      return "15d+"
  }
}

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

// dunningAttempt is a case's progress: Attempt k of n (counting total billing
// attempts including the initial declined bill) while OpenRails retries, else
// what it waits for. Shared across Dunning, Subscriptions -> Past due, and
// Subscription detail so every surface agrees.
export function dunningAttempt(d: SubscriptionDunning): string {
  if (d.waiting_for_new_card) {
    if (d.final_retry_at) {
      return d.attempts > 0
        ? `${d.attempts} declined · waiting on new card by ${formatDate(d.final_retry_at)}`
        : `Waiting on new card · by ${formatDate(d.final_retry_at)}`
    }
    return d.attempts > 0
      ? `${d.attempts} declined · waiting on new card`
      : "Waiting on new card"
  }
  if (d.retries_left === null)
    return `${d.attempts} declined · provider retries`
  if (d.attempts === 0 && d.retries_left === 0) {
    return "Skipped near next billing"
  }
  const completed = d.resumed ? d.attempts + 1 : Math.max(d.attempts, 1)
  return `Attempt ${completed} of ${completed + d.retries_left}`
}

// dunningSummary is one line for a dunning case on Subscription detail and
// Subscriptions -> Past due: the total-attempts progress and what comes next.
export function dunningSummary(d: SubscriptionDunning): string {
  const base = dunningAttempt(d)
  if (d.waiting_for_new_card || (d.retries_left === 0 && d.attempts === 0)) {
    return d.paused ? `${base} · ${dunningPauseLabel(d.pause_reason)}` : base
  }
  if (d.paused) {
    return `${base} · ${dunningPauseLabel(d.pause_reason)}`
  }
  const next = d.next_retry_at ? ` · next ${formatDate(d.next_retry_at)}` : ""
  return `${base}${next}`
}
