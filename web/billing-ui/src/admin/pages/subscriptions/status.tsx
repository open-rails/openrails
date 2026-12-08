import { Badge } from "#orba/components/ui/badge"
import { useAdminUI } from "#orba/ui-context"
import { formatDay, railLabel } from "#orba/lib/format"
import type { Subscription } from "#orck/wire"

import { dunningSummary } from "./dunning"

export type SubscriptionStatusValue = Subscription["status"]
export type SubscriptionSubStatusValue = NonNullable<Subscription["sub_status"]>
export type SubscriptionSyncStatusValue = Subscription["sync_status"]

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

// SYNC_FILTERS are the orthogonal provider verification filter options.
export const SYNC_FILTERS: readonly { value: string; label: string }[] = [
  { value: "all", label: "All" },
  { value: "unverified", label: "Unverified" },
  { value: "unconfirmed", label: "Unconfirmed" },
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

export function subStatusLabel(
  subStatus: Subscription["sub_status"] | undefined
): string | null {
  switch (subStatus) {
    case "awaiting_method":
      return "Awaiting payment method"
    case "retrying":
      return "Retrying"
    case "resumed_backlog":
      return "Resumed backlog"
    case "issuer_deferred":
      return "Issuer deferred"
    case "user_cancel":
      return "User canceled"
    case "merchant_cancel":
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
    case "legacy_unknown":
      return "Unknown reason"
    default:
      return null
  }
}

export function syncStatusLabel(
  syncStatus: SubscriptionSyncStatusValue
): string {
  switch (syncStatus) {
    case "verified":
      return "Verified"
    case "unverified":
      return "Unverified"
    case "unconfirmed":
      return "Unconfirmed"
  }
}

export function syncStatusTooltip(
  syncStatus: SubscriptionSyncStatusValue
): string | undefined {
  switch (syncStatus) {
    case "unverified":
      return "Imported or pending a provider read; access is kept"
    case "unconfirmed":
      return "Provider read was ambiguous or paused; access is kept"
    case "verified":
      return undefined
  }
}

// endReason says why a subscription ended, by its cancel type, when sub_status
// is absent.
export function endReason(cancelType: string | null): string {
  switch (cancelType) {
    case "user":
      return "User canceled"
    case "merchant":
      return "Merchant canceled"
    case "chargeback":
      return "Chargeback"
    case "expired":
      return "Dunning exhausted"
    case "abandoned":
      return "Never paid"
    case "upgrade":
      return "Upgrade"
    case "provider":
      return "Provider ended"
  }
  return "Unknown reason"
}

// endSeen says where an end without a reason was seen: at its provider.
export function endSeen(sub: Pick<Subscription, "cancel_type" | "rail">) {
  return sub.cancel_type === "provider"
    ? `Ended at ${railLabel(sub.rail)}, no reason given`
    : null
}

// statusLabel is a subscription's status in words: "Ends on Dec 3, 2026",
// "Past due · Awaiting payment method", "Ended · User canceled".
export function statusLabel(
  sub: Pick<
    Subscription,
    | "status"
    | "sub_status"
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
  if (sub.status === "past_due") {
    const detail = subStatusLabel(sub.sub_status)
    return detail
      ? `${text("Past due")} · ${text(detail)}`
      : text("Past due")
  }
  if (sub.status === "ended") {
    const detail = subStatusLabel(sub.sub_status) ?? endReason(sub.cancel_type)
    return `${text("Ended")} · ${text(detail)}`
  }
  return text(primaryStatusLabel(sub.status))
}

const tones: Record<string, string> = {
  active: "bg-settled-surface text-settled",
  past_due: "bg-held-surface text-held",
  awaiting_method: "bg-failed-surface text-failed",
  ending: "bg-held-surface text-held",
  ended: "bg-inactive-surface text-inactive",
}

// SubscriptionStatus is a subscription's status as a badge, with a subtle
// sync indicator when provider verification is not verified; dunning adds
// the collection's line beneath it.
export function SubscriptionStatus({
  sub,
  dunning = false,
}: {
  sub: Pick<
    Subscription,
    | "status"
    | "sub_status"
    | "sync_status"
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
    sub.status === "active" && sub.cancel_at_period_end
      ? "ending"
      : sub.status === "past_due" && sub.sub_status === "awaiting_method"
        ? "awaiting_method"
        : sub.status
  const showSync = sub.sync_status !== "verified"
  const syncTip = syncStatusTooltip(sub.sync_status)
  return (
    <span
      className="flex flex-col items-start gap-0.5"
      data-status={sub.status}
      data-sub-status={sub.sub_status ?? undefined}
      data-sync-status={sub.sync_status}
      data-cancel-at-period-end={sub.cancel_at_period_end ? "true" : undefined}
    >
      <span className="flex flex-wrap items-center gap-1.5">
        <Badge variant="secondary" className={tones[toneKey] ?? tones.ended}>
          {statusLabel(sub, text)}
        </Badge>
        {showSync && (
          <Badge
            variant="outline"
            className="border-held/40 text-[11px] font-normal text-held"
            data-sync-indicator={sub.sync_status}
            title={syncTip ? text(syncTip) : undefined}
          >
            {text(syncStatusLabel(sub.sync_status))}
          </Badge>
        )}
      </span>
      {dunning && sub.dunning && (
        <span className="text-xs text-muted-foreground" data-dunning="">
          {dunningSummary(sub.dunning)}
        </span>
      )}
    </span>
  )
}
