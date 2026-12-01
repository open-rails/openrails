import type { SubscriptionDunning } from "#orck/client/generated/wire"
import { formatDate, formatNativeAmount } from "#orck/admin/lib/format"

// dunningSummary is one line for a dunning case: attempt k of n, what comes
// next, and the renewal it collects.
export function dunningSummary(d: SubscriptionDunning): string {
  const due =
    d.amount !== null && d.currency
      ? ` · ${formatNativeAmount(d.amount, d.currency)} due`
      : ""
  const resumed = d.resumed ? " · resumed" : ""
  if (d.waiting_for_new_card)
    return `${d.attempts} declined · needs a new card by ${formatDate(d.final_retry_at)}${due}${resumed}`
  const attempts =
    d.retries_left === null
      ? `${d.attempts} declined · provider retries`
      : `attempt ${d.attempts} of ${d.attempts + d.retries_left}`
  const next = d.next_retry_at ? ` · next ${formatDate(d.next_retry_at)}` : ""
  return `${attempts}${next}${due}${resumed}`
}
