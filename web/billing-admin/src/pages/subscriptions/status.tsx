import { Badge } from "#orba/components/ui/badge"
import { useAdminUI } from "#orba/ui-context"
import { formatDay, railLabel } from "#orba/lib/format"
import type { Subscription } from "@openrails/billing-ui/wire"

import { dunningSummary } from "./dunning"

export type SubscriptionStatusValue = Subscription["status"]

export interface StatusTab {
  value: string
  label: string
  status?: SubscriptionStatusValue
  cancel_at_period_end?: "true" | "false"
}

// STATUS_TABS are the status filters a merchant selects in the list's order.
export const STATUS_TABS: StatusTab[] = [
  { value: "active", label: "Active", status: "active" },
  { value: "past_due", label: "Overdue", status: "past_due" },
  { value: "awaiting_method", label: "Needs new card", status: "awaiting_method" },
  {
    value: "ending",
    label: "Ending",
    status: "active",
    cancel_at_period_end: "true",
  },
  { value: "canceled", label: "Ended", status: "canceled" },
  { value: "unverified", label: "Unconfirmed", status: "unverified" },
  { value: "pending", label: "Pending", status: "pending" },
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

// statusLabel is a subscription's status in words: "Ends on Dec 3, 2026",
// "Ended · payment failed".
export function statusLabel(
  sub: Pick<
    Subscription,
    | "status"
    | "cancel_at_period_end"
    | "cancel_type"
    | "current_period_ends_at"
    | "ended_at"
  >,
  text: (message: string) => string = (m) => m
): string {
  if (sub.status === "active" && sub.cancel_at_period_end) {
    return sub.current_period_ends_at
      ? `${text("Ends on")} ${formatDay(sub.current_period_ends_at)}`
      : text("Ending")
  }
  if (sub.status === "canceled") {
    return `${text("Ended")} · ${text(endReason(sub.cancel_type))}`
  }
  return text(
    STATUS_TABS.find((t) => t.status === sub.status && !t.cancel_at_period_end)
      ?.label ?? "Unknown"
  )
}

const tones: Record<string, string> = {
  active: "bg-settled-surface text-settled",
  past_due: "bg-held-surface text-held",
  awaiting_method: "bg-failed-surface text-failed",
  ending: "bg-held-surface text-held",
  canceled: "bg-inactive-surface text-inactive",
  unverified: "bg-held-surface text-held",
  pending: "bg-held-surface text-held",
}

// SubscriptionStatus is a subscription's status as a badge; dunning adds the
// collection's line beneath it.
export function SubscriptionStatus({
  sub,
  dunning = false,
}: {
  sub: Pick<
    Subscription,
    | "status"
    | "cancel_at_period_end"
    | "cancel_type"
    | "current_period_ends_at"
    | "ended_at"
    | "dunning"
  >
  dunning?: boolean
}) {
  const { text } = useAdminUI()
  const toneKey =
    sub.status === "active" && sub.cancel_at_period_end ? "ending" : sub.status
  return (
    <span
      className="flex flex-col items-start gap-0.5"
      data-status={sub.status}
      data-cancel-at-period-end={sub.cancel_at_period_end ? "true" : undefined}
    >
      <Badge
        variant="secondary"
        className={tones[toneKey] ?? tones.canceled}
        title={
          sub.status === "unverified"
            ? text("Its provider has not confirmed it yet; access is kept")
            : undefined
        }
      >
        {statusLabel(sub, text)}
      </Badge>
      {dunning && sub.dunning && (
        <span className="text-xs text-muted-foreground" data-dunning="">
          {dunningSummary(sub.dunning)}
        </span>
      )}
    </span>
  )
}
