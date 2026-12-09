import type { Incident } from "#orck/wire"

export const SEVERITIES = ["critical", "high", "medium", "low"] as const

export const STATES: [Incident["status"], string][] = [
  ["open", "Open"],
  ["resolved", "Resolved"],
  ["dismissed", "Dismissed"],
]

export const severityTone: Record<string, string> = {
  critical: "bg-failed-surface text-failed",
  high: "bg-held-surface text-held",
  medium: "bg-held-surface text-held",
  low: "bg-inactive-surface text-inactive",
}

// incidentPath is an incident's page.
export const incidentPath = (id: string) =>
  `/ops/incidents/${encodeURIComponent(id)}`

// kept: its items are provider facts no read restores; it is never resolved
// or dismissed whole, only item by item.
export const kept = (i: Incident) => i.type === "orphan.unplaced"

// personReset: a hold a person resolves, saying why: a breaker trip or an
// erasure hold. Any other hold lifts when its cause clears.
export const personReset = (i: Incident) =>
  i.type === "hold.breaker" || i.type === "hold.erasures"

// The permission an action needs beside configuration's manage: a hold's
// release or a waiting operation's cancel is the pending actions'; a usage
// envelope's the configuration's alone; every other refunds, cancels or
// changes access, customer support's.
export type ActionGrant = "pending" | "config" | "customer"
export function actionGrant(action: string): ActionGrant {
  if (["release_held", "discard_held", "cancel_operation"].includes(action))
    return "pending"
  if (action === "deliver_envelope" || action === "discard_envelope")
    return "config"
  return "customer"
}

// ACTIONS name each action and say what approving it does.
export const ACTIONS: Record<string, { label: string; does: string }> = {
  refund_charge: {
    label: "Refund the charge",
    does: "Re-reads the charge at its PSP, then refunds it. Nothing is sent if it was refunded, voided or charged back there.",
  },
  cancel_and_refund: {
    label: "Cancel and refund",
    does: "Cancels this duplicate subscription, at its provider and in OpenRails, and refunds what it charged since the kept one began, after re-reading each charge.",
  },
  cancel_provider_schedule: {
    label: "Stop the provider's schedule",
    does: "Re-reads the schedule at its provider, then stops it.",
  },
  revoke_access: {
    label: "Revoke access",
    does: "Ends the access this record names.",
  },
  grant_access: {
    label: "Grant access",
    does: "Grants the product this record names, free.",
  },
  cancel_operation: {
    label: "Cancel the operation",
    does: "Cancels the provider operations this record names that never reached their provider.",
  },
  release_held: {
    label: "Release what it holds",
    does: "Releases every operation this hold holds: each runs as your request. Nothing is released if it holds another number by then.",
  },
  discard_held: {
    label: "Discard what it holds",
    does: "Cancels every operation this hold holds that never reached its provider; a renewal or a bill's payment is owed and stays. Nothing is discarded if it holds another number by then.",
  },
  deliver_envelope: { label: "Deliver", does: "Delivers the parked usage." },
  discard_envelope: { label: "Discard", does: "Discards the parked usage." },
}

const DUPLICATE_SCHEDULE_CANCEL = {
  label: "Cancel duplicate schedule (no refund)",
  does: "Re-reads the duplicate schedule at its provider, then cancels it at its provider and in OpenRails without issuing any refund.",
}

export function actionMeta(
  action: string,
  incidentType?: string
): { label: string; does: string } | undefined {
  if (
    action === "cancel_provider_schedule" &&
    incidentType === "billing.duplicate"
  ) {
    return DUPLICATE_SCHEDULE_CANCEL
  }
  return ACTIONS[action]
}

export const actionLabel = (action: string, incidentType?: string) =>
  actionMeta(action, incidentType)?.label ?? action

export const actionDoes = (action: string, incidentType?: string) =>
  actionMeta(action, incidentType)?.does ?? ""

// incidentBulkActions are the item actions a single-item open merchant incident
// offers from the incidents list bulk toolbar.
export function incidentBulkActions(incident: Incident): string[] {
  if (
    incident.deployment ||
    incident.status !== "open" ||
    incident.open_items !== 1
  ) {
    return []
  }
  const itemActions = incident.actions.filter((a) => !holdAction(a))
  if (incident.type === "billing.duplicate") {
    const subject = incident.subject ?? ""
    if (
      subject === "charge" ||
      subject.startsWith("charge:") ||
      subject === "ownership" ||
      subject.startsWith("ownership:")
    ) {
      return itemActions.filter((a) => a === "refund_charge")
    }
    if (
      subject === "subscription" ||
      subject.startsWith("still_billing_canceled")
    ) {
      return itemActions.filter(
        (a) => a === "cancel_and_refund" || a === "cancel_provider_schedule"
      )
    }
  }
  return itemActions
}

// holdAction: an action on every operation a hold holds, which sends the
// count it holds (expect).
export const holdAction = (action: string) =>
  action === "release_held" || action === "discard_held"

// holdActions are what a merchant's open hold does with every operation it
// holds.
export const holdActions = (i: Incident) =>
  !i.deployment && i.status === "open" ? i.actions.filter(holdAction) : []

// UNMAPPED_PRICE begins the subject of the orphans an unmapped provider
// price keeps: price.unmapped:<psp>:<ref>; ref is the provider's reference.
const UNMAPPED_PRICE = "price.unmapped:"
export const unmappedPrice = (i: Incident) =>
  kept(i) && i.subject.startsWith(UNMAPPED_PRICE)
    ? i.subject.split(":").slice(2).join(":")
    : null

// RECORDS are the console pages a body's id fields open.
const RECORDS: Record<string, string> = {
  customer_id: "/customers/",
  subscription_id: "/subscriptions/",
  payment_id: "/payments/",
  invoice_id: "/invoices/",
}
export const recordPath = (field: string, value: string) =>
  RECORDS[field] ? RECORDS[field] + encodeURIComponent(value) : null
