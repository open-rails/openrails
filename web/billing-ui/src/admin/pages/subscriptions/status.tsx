import { Badge } from "#orck/admin/components/ui/badge"
import { useAdminUI } from "#orck/admin/ui-context"
import { formatDay, railLabel } from "#orck/admin/lib/format"
import type { Subscription } from "#orck/client/generated/wire"

import { dunningSummary } from "./dunning"

export type SubscriptionState = Subscription["state"]

// STATES are the states a merchant filters by, in the list's order.
export const STATES: { value: SubscriptionState; label: string }[] = [
  { value: "active", label: "Active" },
  { value: "overdue", label: "Overdue" },
  { value: "needs_payment_method", label: "Needs new card" },
  { value: "ending", label: "Ending" },
  { value: "ended", label: "Ended" },
  { value: "unconfirmed", label: "Unconfirmed" },
  { value: "pending", label: "Pending" },
]

// endReason says why a subscription ended, by its cancel type. An end its
// provider made without a reason, or no source's reason, is unknown.
export function endReason(cancelType: string | null): string {
  switch (cancelType) {
    case "user":
      return "canceled by member"
    case "merchant":
      return "canceled by you"
    case "chargeback":
      return "chargeback"
    case "expired":
      return "payment failed"
    case "abandoned":
      return "never paid"
    case "upgrade":
      return "changed plan"
  }
  return "unknown reason"
}

// endSeen says where an end without a reason was seen: at its provider.
export function endSeen(sub: Pick<Subscription, "cancel_type" | "rail">) {
  return sub.cancel_type === "provider"
    ? `Ended at ${railLabel(sub.rail)}, no reason given`
    : null
}

// stateLabel is a subscription's state in words: "Ends on Dec 3, 2026",
// "Ended · payment failed".
export function stateLabel(
  sub: Pick<
    Subscription,
    "state" | "cancel_type" | "current_period_ends_at" | "ended_at"
  >,
  text: (message: string) => string = (m) => m
): string {
  switch (sub.state) {
    case "ending":
      return sub.current_period_ends_at
        ? `${text("Ends on")} ${formatDay(sub.current_period_ends_at)}`
        : text("Ending")
    case "ended":
      return `${text("Ended")} · ${text(endReason(sub.cancel_type))}`
  }
  return text(STATES.find((s) => s.value === sub.state)?.label ?? "Unknown")
}

const tones: Record<SubscriptionState, string> = {
  active: "bg-settled-surface text-settled",
  overdue: "bg-held-surface text-held",
  needs_payment_method: "bg-failed-surface text-failed",
  ending: "bg-held-surface text-held",
  ended: "bg-inactive-surface text-inactive",
  unconfirmed: "bg-held-surface text-held",
  pending: "bg-held-surface text-held",
}

// SubscriptionStatus is a subscription's state as a badge; dunning adds the
// collection's line beneath it.
export function SubscriptionStatus({
  sub,
  dunning = false,
}: {
  sub: Pick<
    Subscription,
    "state" | "cancel_type" | "current_period_ends_at" | "ended_at" | "dunning"
  >
  dunning?: boolean
}) {
  const { text } = useAdminUI()
  return (
    <span className="flex flex-col items-start gap-0.5" data-state={sub.state}>
      <Badge
        variant="secondary"
        className={tones[sub.state] ?? tones.ended}
        title={
          sub.state === "unconfirmed"
            ? text("Its provider has not confirmed it yet; access is kept")
            : undefined
        }
      >
        {stateLabel(sub, text)}
      </Badge>
      {dunning && sub.dunning && (
        <span className="text-xs text-muted-foreground" data-dunning="">
          {dunningSummary(sub.dunning)}
        </span>
      )}
    </span>
  )
}
