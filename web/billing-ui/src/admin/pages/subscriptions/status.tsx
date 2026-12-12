import { Badge } from "#orba/components/ui/badge"
import { formatDate, formatDay, railLabel, timeAgo } from "#orba/lib/format"
import type { Subscription } from "#orck/wire"

import { dunningSummary } from "./dunning"

export type SubscriptionStatusValue = Subscription["status"]
export type SubscriptionDunningStateValue = NonNullable<
  Subscription["dunning_state"]
>
export type SubscriptionEndReasonValue = NonNullable<Subscription["end_reason"]>

export interface StatusTab {
  value: string
  label: string
  status?: SubscriptionStatusValue
}

// STATUS_TABS are the 3 primary subscription status filters in the list's order.
export const STATUS_TABS: StatusTab[] = [
  { value: "active", label: "Active", status: "active" },
  { value: "past_due", label: "Past Due", status: "past_due" },
  { value: "ended", label: "Ended", status: "ended" },
]

export function primaryStatusLabel(status: SubscriptionStatusValue): string {
  switch (status) {
    case "active":
      return "Active"
    case "past_due":
      return "Past due"
    case "ended":
      return "Ended"
  }
}

export function dunningStateLabel(
  dunningState: Subscription["dunning_state"] | undefined
): string | null {
  switch (dunningState) {
    case "awaiting_method":
      return "Awaiting payment method"
    case "retrying":
      return "Retrying"
    case "resumed_backlog":
      return "Resumed backlog"
    case "issuer_deferred":
      return "Issuer deferred"
    default:
      return null
  }
}

export function endReasonLabel(
  reason: Subscription["end_reason"] | undefined
): string {
  switch (reason) {
    case "user":
      return "User canceled"
    case "merchant":
      return "Merchant canceled"
    case "dunning_exhausted":
      return "Dunning exhausted"
    case "unpaid_cutoff":
      return "Unpaid cutoff"
    case "provider_ended":
      return "Provider ended"
    case "chargeback":
      return "Chargeback"
    case "refund":
      return "Refund"
    case "upgrade":
      return "Upgrade"
    case "abandoned":
      return "Never paid"
    case "unknown":
    default:
      return "Unknown reason"
  }
}

// endSeen says where an end without a reason was seen: at its provider.
export function endSeen(sub: Pick<Subscription, "end_reason" | "rail">) {
  return sub.end_reason === "provider_ended"
    ? `Ended at ${railLabel(sub.rail)}, no reason given`
    : null
}

// isFutureEnded is a UI defense-in-depth guard for a row whose status is
// "ended" while its ended_at timestamp is still in the future relative to
// both the local clock and its own cancellation timestamp (preventing server
// vs browser clock skew on immediate cancellations from looking future-dated).
export function isFutureEnded(
  sub: Pick<Subscription, "status" | "ended_at"> & {
    canceled_at?: string | null
  },
  now = new Date()
): boolean {
  if (sub.status !== "ended" || !sub.ended_at) return false
  const endMs = Date.parse(sub.ended_at)
  if (Number.isNaN(endMs) || endMs <= now.getTime()) return false
  if (sub.canceled_at) {
    const canceledMs = Date.parse(sub.canceled_at)
    if (!Number.isNaN(canceledMs) && endMs <= canceledMs) return false
  }
  return true
}

// statusLabel is a subscription's status in words: "Ends on Dec 3, 2026",
// "Past due · Awaiting payment method", "Ended · User canceled".
export function statusLabel(
  sub: Pick<
    Subscription,
    | "status"
    | "dunning_state"
    | "cancel_at_period_end"
    | "end_reason"
    | "current_period_ends_at"
    | "ended_at"
  > & { canceled_at?: string | null },
  now = new Date()
): string {
  if (sub.status === "active" && sub.cancel_at_period_end) {
    return sub.current_period_ends_at
      ? `Ends on ${formatDay(sub.current_period_ends_at)}`
      : "Ending"
  }
  if (sub.status === "past_due") {
    const detail = dunningStateLabel(sub.dunning_state)
    return detail ? `Past due · ${detail}` : "Past due"
  }
  if (sub.status === "ended") {
    if (isFutureEnded(sub, now)) {
      return `Ends on ${formatDay(sub.ended_at)}`
    }
    return `Ended · ${endReasonLabel(sub.end_reason)}`
  }
  return primaryStatusLabel(sub.status)
}

const tones: Record<string, string> = {
  active: "bg-settled-surface text-settled",
  past_due: "bg-held-surface text-held",
  awaiting_method: "bg-failed-surface text-failed",
  ending: "bg-held-surface text-held",
  ended: "bg-inactive-surface text-inactive",
}

// SubscriptionStatus is a subscription's status as a badge; dunning adds
// the collection's line beneath it.
export function SubscriptionStatus({
  sub,
  dunning = false,
}: {
  sub: Pick<
    Subscription,
    | "status"
    | "dunning_state"
    | "cancel_at_period_end"
    | "end_reason"
    | "current_period_ends_at"
    | "ended_at"
    | "dunning"
  > & { canceled_at?: string | null }
  dunning?: boolean
}) {
  const toneKey =
    (sub.status === "active" && sub.cancel_at_period_end) || isFutureEnded(sub)
      ? "ending"
      : sub.status === "past_due" && sub.dunning_state === "awaiting_method"
        ? "awaiting_method"
        : sub.status
  return (
    <span
      className="flex flex-col items-start gap-0.5"
      data-status={sub.status}
      data-dunning-state={sub.dunning_state ?? undefined}
      data-end-reason={sub.end_reason ?? undefined}
      data-cancel-at-period-end={sub.cancel_at_period_end ? "true" : undefined}
    >
      <span className="flex flex-wrap items-center gap-1.5">
        <Badge variant="secondary" className={tones[toneKey] ?? tones.ended}>
          {statusLabel(sub)}
        </Badge>
      </span>
      {dunning && sub.dunning && (
        <span className="text-xs text-muted-foreground" data-dunning="">
          {dunningSummary(sub.dunning)}
        </span>
      )}
    </span>
  )
}

export type ProviderScheduleSyncLike = {
  status?: string
  sync_status: "verified" | "unverified" | "unconfirmed"
  observed_at?: string
  next_billing_at?: string
}

const syncTones: Record<ProviderScheduleSyncLike["sync_status"], string> = {
  verified: "bg-settled-surface text-settled",
  unverified: "bg-held-surface text-held",
  unconfirmed: "bg-failed-surface text-failed",
}

const syncLabels: Record<ProviderScheduleSyncLike["sync_status"], string> = {
  verified: "Verified",
  unverified: "Unverified",
  unconfirmed: "Unconfirmed",
}

// ProviderSyncBadge shows the derived provider-schedule sync state and, when
// compact is set, a muted observation subtext beneath it.
export function ProviderSyncBadge({
  schedule,
  compact = false,
}: {
  schedule: ProviderScheduleSyncLike
  compact?: boolean
}) {
  const observedTitle = schedule.observed_at
    ? `Last observed: ${formatDate(schedule.observed_at)}`
    : "Not yet observed at provider"
  const observedShort = schedule.observed_at
    ? timeAgo(schedule.observed_at)
    : null
  return (
    <span
      className="flex flex-col items-start gap-0.5"
      data-provider-sync={schedule.sync_status}
      title={observedTitle}
    >
      <Badge
        variant="secondary"
        className={syncTones[schedule.sync_status] ?? syncTones.unconfirmed}
      >
        {syncLabels[schedule.sync_status] ?? "Unconfirmed"}
      </Badge>
      {compact && (
        <span className="text-xs text-muted-foreground tabular-nums">
          {observedShort ?? "Never observed"}
        </span>
      )}
    </span>
  )
}
