import type { MetricsResult, QueryMetricsParams } from "#orba/lib/api/metrics"
import type { IncidentGauges } from "#orba/lib/api/types"
import type { Incident } from "#orck/wire"

export const INCIDENT_TRIAGE_QUERY: QueryMetricsParams = {
  measures: ["open_incidents"],
  by: ["incident_group", "incident_type", "needs_person", "severity"],
  range: { last: "1d" },
}

const TRIAGE_CATEGORY_LABELS: Record<string, string> = {
  drift: "Drift",
  orphan: "Orphans",
  hold: "Holds",
  operation: "Operations",
  webhook: "Webhooks",
  config: "Config",
  pull: "Provider reads",
}

export interface IncidentTriageCategory {
  prefix: string
  label: string
  filterType: string
  count: number
  needsPerson: number
}

export interface IncidentTriageSummary {
  total: number
  needsPerson: number
  repairing: number
  lowSeverityOrphans: number
  driftCount: number
  categories: IncidentTriageCategory[]
  gauges: IncidentGauges
}

export function parseIncidentTriage(
  result?: MetricsResult
): IncidentTriageSummary | undefined {
  if (!result) return undefined
  const groupCol = result.columns.findIndex((c) => c.name === "incident_group")
  const typeCol = result.columns.findIndex((c) => c.name === "incident_type")
  const needCol = result.columns.findIndex((c) => c.name === "needs_person")
  const sevCol = result.columns.findIndex((c) => c.name === "severity")
  const countCol = result.columns.findIndex((c) => c.name === "open_incidents")
  if (typeCol < 0 || needCol < 0 || sevCol < 0 || countCol < 0) {
    return undefined
  }
  let total = 0
  let needsPerson = 0
  let repairing = 0
  let lowSeverityOrphans = 0
  let driftCount = 0
  let orphanedMembers = 0
  let freeloaders = 0
  let duplicateCoverage = 0
  const byPrefix = new Map<string, IncidentTriageCategory>()
  for (const row of result.rows) {
    const rawGroup =
      groupCol >= 0 && typeof row[groupCol] === "string" ? row[groupCol] : ""
    const rawType = typeof row[typeCol] === "string" ? row[typeCol] : ""
    const rawNeed = String(row[needCol] ?? "") === "true"
    const rawSev = typeof row[sevCol] === "string" ? row[sevCol] : ""
    const n = Number(row[countCol] ?? 0)
    if (!Number.isFinite(n) || n <= 0) continue
    total += n
    if (rawGroup === "orphaned") orphanedMembers += n
    else if (rawGroup === "freeloader") freeloaders += n
    else if (rawGroup === "duplicate_coverage") duplicateCoverage += n
    if (rawNeed) needsPerson += n
    else repairing += n
    if (rawType.startsWith("orphan.") && rawSev === "low") {
      lowSeverityOrphans += n
    }
    const prefix = rawType.includes(".")
      ? rawType.slice(0, rawType.indexOf("."))
      : rawType || "other"
    if (prefix === "drift") driftCount += n
    const existing = byPrefix.get(prefix)
    if (existing) {
      existing.count += n
      if (rawNeed) existing.needsPerson += n
    } else {
      const label =
        TRIAGE_CATEGORY_LABELS[prefix] ??
        prefix.charAt(0).toUpperCase() + prefix.slice(1).replaceAll("_", " ")
      byPrefix.set(prefix, {
        prefix,
        label,
        filterType: rawType.includes(".") ? `${prefix}.*` : rawType,
        count: n,
        needsPerson: rawNeed ? n : 0,
      })
    }
  }
  const categories = Array.from(byPrefix.values()).sort(
    (a, b) => b.count - a.count || a.label.localeCompare(b.label)
  )
  return {
    total,
    needsPerson,
    repairing,
    lowSeverityOrphans,
    driftCount,
    categories,
    gauges: {
      total_open: total,
      orphaned_members: orphanedMembers,
      freeloaders,
      duplicate_coverage: duplicateCoverage,
    },
  }
}

export function openIncidentsSubtitle(
  triage?: IncidentTriageSummary
): string | undefined {
  if (!triage || triage.total === 0) return undefined
  const parts: string[] = []
  if (triage.needsPerson > 0) {
    parts.push(`${triage.needsPerson.toLocaleString()} need a person`)
  }
  if (triage.lowSeverityOrphans > 0) {
    parts.push(
      `${triage.lowSeverityOrphans.toLocaleString()} low-sev ${triage.lowSeverityOrphans === 1 ? "orphan" : "orphans"}`
    )
  } else if (triage.repairing > 0) {
    parts.push(`${triage.repairing.toLocaleString()} repairing`)
  }
  if (parts.length === 0) return undefined
  return parts.join(" · ")
}

export const SEVERITIES = ["critical", "high", "medium", "low"] as const

export const STATES: [Incident["status"], string][] = [
  ["open", "Open"],
  ["resolved", "Resolved"],
  ["dismissed", "Dismissed"],
]

export const DRIFT_TYPES = [
  "drift.duplicate_billing",
  "drift.still_billing_canceled",
  "drift.unlinked_schedule",
  "drift.provider_ended",
  "drift.terms_mismatch",
  "drift.wrong_account",
] as const

export type DriftType = (typeof DRIFT_TYPES)[number]

export const DRIFT_TYPE_LABELS: Record<DriftType, string> = {
  "drift.duplicate_billing": "Duplicate billing",
  "drift.still_billing_canceled": "Still billing canceled",
  "drift.unlinked_schedule": "Unlinked schedule",
  "drift.provider_ended": "Ended at provider",
  "drift.terms_mismatch": "Terms mismatch",
  "drift.wrong_account": "Wrong account",
}

export const isDriftType = (type: string | undefined | null): type is DriftType =>
  typeof type === "string" && type.startsWith("drift.")

export const driftBadgeLabel = (type: string | undefined | null): string | null =>
  typeof type === "string" && Object.hasOwn(DRIFT_TYPE_LABELS, type)
    ? DRIFT_TYPE_LABELS[type as DriftType]
    : isDriftType(type)
      ? "Drift"
      : null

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
// release or a waiting operation's cancel is the pending actions'; every other
// adopts, revives, refunds, cancels or changes access, customer support's.
export type ActionGrant = "pending" | "customer"
export function actionGrant(action: string): ActionGrant {
  if (["release_held", "discard_held", "cancel_operation"].includes(action))
    return "pending"
  return "customer"
}

// actionWritesProvider reports whether approving action queues or releases
// outbound provider operations (which pause while merchant writes are read-only).
// Discard is local-only and executes immediately without contacting a provider.
export function actionWritesProvider(action: string): boolean {
  return [
    "refund_charge",
    "cancel_and_refund",
    "credit_and_takeover",
    "cancel_provider_schedule",
    "release_held",
  ].includes(action)
}

export type ActionSide = "match_psp" | "match_local" | "other"

export function actionSide(action: string): ActionSide {
  if (action === "adopt_or_revive") return "match_psp"
  if (
    action === "cancel_provider_schedule" ||
    action === "cancel_and_refund" ||
    action === "credit_and_takeover" ||
    action === "refund_charge"
  ) {
    return "match_local"
  }
  return "other"
}

export function actionButtonVariant(
  action: string,
  availableActions: string[],
  recommendedAction?: string
): "default" | "outline" | "destructive" {
  if (
    actionSide(action) === "match_psp" ||
    action === "credit_and_takeover" ||
    action === "grant_access" ||
    action === "confirm_sale"
  ) {
    return "default"
  }
  if (recommendedAction && action === recommendedAction) {
    return "destructive"
  }
  if (
    action === "cancel_provider_schedule" &&
    (availableActions.includes("cancel_and_refund") ||
      availableActions.includes("credit_and_takeover"))
  ) {
    return "outline"
  }
  return "destructive"
}

export type ActionMeta = { label: string; does: string }

// ACTIONS name each action and say what approving it does.
export const ACTIONS: Record<string, ActionMeta> = {
  adopt_or_revive: {
    label: "Adopt / Revive",
    does: "Updates the local subscription in OpenRails to match what the payment provider reports, and recomputes customer access.",
  },
  refund_charge: {
    label: "Refund the charge",
    does: "Re-reads the charge at its PSP, then refunds it. Nothing is sent if it was refunded, voided or charged back there.",
  },
  cancel_and_refund: {
    label: "Cancel, delete schedule & refund",
    does: "Deletes the duplicate provider schedule, cancels the duplicate local subscription in OpenRails, and refunds its most recent charge (within the last month) after re-reading it.",
  },
  credit_and_takeover: {
    label: "Credit overlap & take over",
    does: "Cancels the duplicate subscription, converts the kept NMI schedule to OpenRails billing if needed, issues same-currency prepaid credit for the net overlap, and notifies the customer. Remaining credit can be converted to card refunds for 180-day eligible charges at any time.",
  },
  cancel_provider_schedule: {
    label: "Delete provider schedule (no refund)",
    does: "Re-reads the schedule at its provider, then deletes the provider schedule without issuing any refund.",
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
    does: "Pre-approves every operation this hold holds as your request. While merchant writes are read-only, released operations stay parked until writes are raised to Limited or Full in Settings › Payment providers.",
  },
  confirm_sale: {
    label: "It was charged",
    does: "Reads the NMI transaction you name back at NMI. If it is this sale's approved charge, the purchase completes and the customer gets access; nothing is charged again.",
  },
  release_sale: {
    label: "It wasn't charged",
    does: "Releases this sale as not charged. NMI's order search is read first and must show no charge under it, or NMI's decline; nothing changes at NMI.",
  },
  discard_held: {
    label: "Discard what it holds",
    does: "Cancels every operation this hold holds that never reached its provider; a renewal or a bill's payment is owed and stays. Nothing is discarded if it holds another number by then.",
  },
  end_subscription: {
    label: "End subscription",
    does: "Ends the local subscription and recomputes customer access.",
  },
  soft_delete_subscription: {
    label: "Soft-delete legacy import error",
    does: "Soft-deletes a zero-payment subscription record, revokes its stale access, and resolves this item. Refused if the subscription has recorded payments.",
  },
}

const ACTION_OVERRIDES: Record<string, Record<string, ActionMeta>> = {
  end_subscription: {
    "drift.wrong_account": {
      label: "End as provider ended",
      does: "Ends the local subscription as provider_ended to preserve historical records, revokes stale access, and resolves this item.",
    },
  },
  adopt_or_revive: {
    "drift.still_billing_canceled": {
      label: "Revive local subscription",
      does: "Reinstates the locally canceled subscription to match the live provider schedule, adopts provider terms, and restores customer access.",
    },
    "drift.unlinked_schedule": {
      label: "Adopt into local book",
      does: "Creates a local subscription linked to this live provider schedule, adopts its terms, and recomputes customer access.",
    },
    "drift.provider_ended": {
      label: "Accept provider end",
      does: "Ends the local subscription to match the provider's ended, paused, or absent schedule, and recomputes customer access.",
    },
    "drift.terms_mismatch": {
      label: "Adopt provider terms",
      does: "Accepts the provider schedule's recurring amount and cadence locally and restates MRR.",
    },
  },
  cancel_provider_schedule: {
    "drift.duplicate_billing": {
      label: "Cancel & delete schedule (no refund)",
      does: "Re-reads the duplicate schedule at its provider, deletes the provider schedule, and cancels the duplicate local subscription in OpenRails without issuing any refund.",
    },
    "drift.terms_mismatch": {
      label: "Cancel & delete schedule (no refund)",
      does: "Re-reads the schedule at its provider, deletes the provider schedule, and cancels the local subscription in OpenRails without issuing any refund.",
    },
  },
  cancel_and_refund: {
    "drift.still_billing_canceled": {
      label: "Delete provider schedule & refund",
      does: "Re-reads the schedule and its most recent post-cancel charge at the provider, deletes the provider schedule, and refunds the most recent charge (within the last month).",
    },
    "drift.unlinked_schedule": {
      label: "Delete provider schedule & refund",
      does: "Re-reads the unlinked schedule and its most recent charge at the provider, deletes the provider schedule, and refunds the most recent charge (within the last month).",
    },
  },
}

export function actionMeta(
  action: string,
  incidentType?: string
): ActionMeta | undefined {
  if (incidentType && ACTION_OVERRIDES[action]?.[incidentType]) {
    return ACTION_OVERRIDES[action][incidentType]
  }
  return ACTIONS[action]
}

export const actionLabel = (action: string, incidentType?: string) =>
  actionMeta(action, incidentType)?.label ?? action

export const actionDoes = (action: string, incidentType?: string) =>
  actionMeta(action, incidentType)?.does ?? ""

export type ActionOfferParams = Record<string, unknown>

export interface ActionOffers {
  actions: Record<string, ActionOfferParams>
  recommendedAction?: string
}

function asPlainRecord(value: unknown): Record<string, unknown> | null {
  return value && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : null
}

// parseActionOffers extracts the multi-action `actions` map and optional
// `recommended_action` hint from an incident item's body or incident evidence,
// checking top-level first and then nested `local` (matching
// internal/reconcile/recommend.FromEvidence).
export function parseActionOffers(
  ...records: (Record<string, unknown> | null | undefined)[]
): ActionOffers | null {
  for (const raw of records) {
    const rec = asPlainRecord(raw)
    if (!rec) continue
    let source: Record<string, unknown> = rec
    let rawActions = asPlainRecord(rec.actions)
    if (!rawActions) {
      const local = asPlainRecord(rec.local)
      if (local) {
        const localActions = asPlainRecord(local.actions)
        if (localActions) {
          source = local
          rawActions = localActions
        }
      }
    }
    if (!rawActions) continue
    const actions: Record<string, ActionOfferParams> = {}
    for (const [key, val] of Object.entries(rawActions)) {
      const name = key.trim()
      if (!name) continue
      actions[name] = asPlainRecord(val) ?? {}
    }
    if (Object.keys(actions).length === 0) continue
    const recommendedAction =
      typeof source.recommended_action === "string" &&
      source.recommended_action.trim() !== ""
        ? source.recommended_action.trim()
        : undefined
    return { actions, recommendedAction }
  }
  return null
}

// resolveRecommendedAction honors the backend's `recommended_action` hint from
// item body or incident evidence (top-level or nested under `local`). It only
// falls back to `credit_and_takeover` (or `cancel_and_refund` when unavailable)
// on legacy `drift.duplicate_billing` items that carry no backend
// recommendation.
export function resolveRecommendedAction(
  incidentType: string,
  actions: readonly string[],
  ...records: (Record<string, unknown> | null | undefined)[]
): string | undefined {
  const offers = parseActionOffers(...records)
  let rawRecommended = offers?.recommendedAction
  if (!rawRecommended) {
    for (const raw of records) {
      const rec = asPlainRecord(raw)
      if (!rec) continue
      const direct =
        typeof rec.recommended_action === "string" &&
        rec.recommended_action.trim() !== ""
          ? rec.recommended_action.trim()
          : undefined
      if (direct) {
        rawRecommended = direct
        break
      }
      const local = asPlainRecord(rec.local)
      const nested =
        local &&
        typeof local.recommended_action === "string" &&
        local.recommended_action.trim() !== ""
          ? local.recommended_action.trim()
          : undefined
      if (nested) {
        rawRecommended = nested
        break
      }
    }
  }
  if (rawRecommended) {
    return actions.includes(rawRecommended) ? rawRecommended : undefined
  }
  if (incidentType === "drift.duplicate_billing") {
    if (actions.includes("credit_and_takeover")) {
      return "credit_and_takeover"
    }
    if (actions.includes("cancel_and_refund")) {
      return "cancel_and_refund"
    }
  }
  return undefined
}

// orderActionsWithRecommended places recommendedAction first while preserving
// the relative order of all other actions.
export function orderActionsWithRecommended(
  actions: readonly string[],
  recommendedAction?: string
): string[] {
  if (!recommendedAction || !actions.includes(recommendedAction)) {
    return [...actions]
  }
  return [
    recommendedAction,
    ...actions.filter((action) => action !== recommendedAction),
  ]
}

export type IncidentGaugeGroup = "orphaned" | "freeloader"

export interface IncidentGaugeGroupDef {
  label: string
  types: readonly { type: string; label: string }[]
  matches: (incident: Pick<Incident, "type" | "evidence">) => boolean
}

// INCIDENT_GAUGE_GROUPS mirrors internal/modules/metrics/registry.go's
// incidentGroup SQL expression so clicking the Paying, no access or Access,
// not paying gauges drills into the exact incidents those gauges count.
export const INCIDENT_GAUGE_GROUPS: Record<
  IncidentGaugeGroup,
  IncidentGaugeGroupDef
> = {
  orphaned: {
    label: "Paying, no access",
    types: [
      { type: "access.missing", label: "Paid without access" },
      { type: "drift.unlinked_schedule", label: "Unlinked schedule" },
      {
        type: "drift.still_billing_canceled",
        label: "Still billing canceled",
      },
    ],
    matches: (incident) => {
      if (
        incident.type === "access.missing" ||
        incident.type === "drift.unlinked_schedule"
      ) {
        return true
      }
      if (incident.type === "drift.still_billing_canceled") {
        const local = asPlainRecord(incident.evidence?.local)
        const hasActiveAccess = local?.has_active_access
        return hasActiveAccess !== true && String(hasActiveAccess) !== "true"
      }
      return false
    },
  },
  freeloader: {
    label: "Access, not paying",
    types: [
      { type: "access.unjustified", label: "Access without paid source" },
      { type: "access.refunded", label: "Refunded access" },
      { type: "drift.provider_ended", label: "Ended at provider" },
    ],
    matches: (incident) => {
      if (
        incident.type === "access.unjustified" ||
        incident.type === "access.refunded"
      ) {
        return true
      }
      if (incident.type === "drift.provider_ended") {
        const local = asPlainRecord(incident.evidence?.local)
        const hasActiveAccess = local?.has_active_access
        return (
          hasActiveAccess === undefined ||
          hasActiveAccess === null ||
          hasActiveAccess === true ||
          String(hasActiveAccess) === "true"
        )
      }
      return false
    },
  },
}

export function parseIncidentGaugeGroup(
  value: string | null
): IncidentGaugeGroup | "" {
  return value === "orphaned" || value === "freeloader" ? value : ""
}

// resolveIncidentGaugeGroup keeps a gauge group active when no type is set or
// when type is one of the group's constituent types so sub-pill filtering
// preserves the group's predicate (e.g. has_active_access !== true on
// Paying, no access). An unrelated type exits the group.
export function resolveIncidentGaugeGroup(
  rawGroup: string | null,
  type: string,
  deployment = false
): { group: IncidentGaugeGroup | ""; groupType: string } {
  if (deployment) return { group: "", groupType: "" }
  const parsed = parseIncidentGaugeGroup(rawGroup)
  if (!parsed) return { group: "", groupType: "" }
  if (!type) return { group: parsed, groupType: "" }
  const def = INCIDENT_GAUGE_GROUPS[parsed]
  if (def.types.some((entry) => entry.type === type)) {
    return { group: parsed, groupType: type }
  }
  return { group: "", groupType: "" }
}

// incidentGaugeGroupTypes returns the constituent types to fetch for a gauge
// group, narrowed to groupType when a sub-pill is active.
export function incidentGaugeGroupTypes(
  group: IncidentGaugeGroup,
  groupType?: string
): readonly { type: string; label: string }[] {
  const def = INCIDENT_GAUGE_GROUPS[group]
  if (groupType) {
    const match = def.types.filter((entry) => entry.type === groupType)
    if (match.length > 0) return match
  }
  return def.types
}

const SEVERITY_RANK: Record<string, number> = {
  critical: 0,
  high: 1,
  medium: 2,
  low: 3,
}

export function severityRank(severity: string): number {
  return SEVERITY_RANK[severity] ?? 3
}

export function compareIncidents(
  a: Pick<Incident, "severity" | "opened_at" | "id">,
  b: Pick<Incident, "severity" | "opened_at" | "id">
): number {
  const rankDiff = severityRank(a.severity) - severityRank(b.severity)
  if (rankDiff !== 0) return rankDiff
  const aMs = Date.parse(a.opened_at)
  const bMs = Date.parse(b.opened_at)
  if (!Number.isNaN(aMs) && !Number.isNaN(bMs) && aMs !== bMs) {
    return aMs - bMs
  }
  return a.id.localeCompare(b.id)
}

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
  // A stuck sale is settled on its record, which asks for its transaction or
  // warns of a second payment.
  const itemActions = incident.actions.filter(
    (a) => !holdAction(a) && a !== "confirm_sale" && a !== "release_sale"
  )
  const offers = parseActionOffers(incident.evidence)
  if (offers) {
    return itemActions.filter((a) => Object.hasOwn(offers.actions, a))
  }
  if (incident.type === "drift.duplicate_billing") {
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
      subject.startsWith("duplicate:") ||
      subject.startsWith("still_billing_canceled")
    ) {
      return itemActions.filter(
        (a) =>
          a === "cancel_and_refund" ||
          a === "credit_and_takeover" ||
          a === "cancel_provider_schedule"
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
