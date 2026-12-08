import { formatDay, formatStoredAmount } from "#orba/lib/format"
import type { Customer, Incident } from "#orck/wire"

export interface DuplicateLegFacts {
  subscriptionId?: string
  amount?: string
  currency?: string
  rail?: string
  startedAt?: string
}

export interface IncidentFacts {
  customerId?: string
  subscriptionId?: string
  duplicateSubscriptionId?: string
  keptSubscriptionId?: string
  paymentId?: string
  invoiceId?: string
  amount?: string
  currency?: string
  chargedAt?: string
  canceledAt?: string
  endedAt?: string
  cancelType?: string
  railSubscriptionId?: string
  transactionId?: string
  scheduleActive?: boolean
  productKey?: string
  duplicate?: DuplicateLegFacts
  kept?: DuplicateLegFacts
  refundableTotals?: Record<string, string>
}

function asRecord(value: unknown): Record<string, unknown> | null {
  return value && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : null
}

function nonEmptyString(value: unknown): string | undefined {
  return typeof value === "string" && value.trim() !== "" ? value : undefined
}

function pickString(
  sources: Record<string, unknown>[],
  ...keys: string[]
): string | undefined {
  for (const key of keys) {
    for (const src of sources) {
      const hit = nonEmptyString(src[key])
      if (hit) return hit
    }
  }
  return undefined
}

function pickBoolean(
  sources: Record<string, unknown>[],
  key: string
): boolean | undefined {
  for (const src of sources) {
    if (typeof src[key] === "boolean") return src[key]
  }
  return undefined
}

function collectLayers(
  ...records: (Record<string, unknown> | null | undefined)[]
): Record<string, unknown>[] {
  const out: Record<string, unknown>[] = []
  for (const raw of records) {
    const rec = asRecord(raw)
    if (!rec) continue
    out.push(rec)
    const local = asRecord(rec.local)
    if (local) out.push(local)
    const remote = asRecord(rec.remote)
    if (remote) out.push(remote)
  }
  return out
}

function extractDuplicateLeg(raw: unknown): DuplicateLegFacts | undefined {
  const rec = asRecord(raw)
  if (!rec) return undefined
  const leg: DuplicateLegFacts = {
    subscriptionId: nonEmptyString(rec.subscription_id),
    amount:
      typeof rec.amount === "number"
        ? String(rec.amount)
        : nonEmptyString(rec.amount),
    currency: nonEmptyString(rec.currency),
    rail: nonEmptyString(rec.rail),
    startedAt: nonEmptyString(rec.started_at),
  }
  return leg.subscriptionId || leg.amount ? leg : undefined
}

function extractLatestChargePaymentId(
  sources: Record<string, unknown>[]
): string | undefined {
  for (const src of sources) {
    if (!Array.isArray(src.charges) || src.charges.length === 0) continue
    let bestId: string | undefined
    let bestMs = -Infinity
    for (const entry of src.charges) {
      const charge = asRecord(entry)
      if (!charge) continue
      const payId = nonEmptyString(charge.payment_id)
      if (!payId) continue
      const ts = nonEmptyString(charge.purchased_at) ?? nonEmptyString(charge.charged_at)
      const ms = ts ? Date.parse(ts) : NaN
      if (!bestId || (!Number.isNaN(ms) && ms >= bestMs)) {
        bestId = payId
        bestMs = Number.isNaN(ms) ? bestMs : ms
      }
    }
    if (bestId) return bestId
  }
  return undefined
}

function extractRefundableTotals(
  sources: Record<string, unknown>[]
): Record<string, string> | undefined {
  for (const src of sources) {
    const raw = asRecord(src.refundable_totals)
    if (!raw) continue
    const totals: Record<string, string> = {}
    for (const [currency, amount] of Object.entries(raw)) {
      const val =
        typeof amount === "number" ? String(amount) : nonEmptyString(amount)
      if (val) totals[currency] = val
    }
    if (Object.keys(totals).length > 0) return totals
  }
  return undefined
}

// stripRecommendation removes internal recommendation payloads (including
// recommendation.params such as refund_payment_id) recursively so they never
// render as user-facing evidence fields or raw JSON dumps.
export function stripRecommendation<T>(value: T): T {
  if (Array.isArray(value)) {
    return value.map((entry) => stripRecommendation(entry)) as T
  }
  const rec = asRecord(value)
  if (!rec) return value
  const out: Record<string, unknown> = {}
  for (const [k, v] of Object.entries(rec)) {
    if (k === "recommendation") continue
    const cleaned = stripRecommendation(v)
    // Drop a nested object if stripping recommendation left it empty.
    if (
      asRecord(v) &&
      Object.keys(v as Record<string, unknown>).length > 0 &&
      asRecord(cleaned) &&
      Object.keys(cleaned as Record<string, unknown>).length === 0
    ) {
      continue
    }
    out[k] = cleaned
  }
  return out as T
}

export function sanitizedRecord(
  value: Record<string, unknown> | null | undefined
): Record<string, unknown> | null {
  if (!value) return null
  const cleaned = stripRecommendation(value)
  return Object.keys(cleaned).length > 0 ? cleaned : null
}

function stableStringify(value: unknown): string {
  if (Array.isArray(value)) {
    return `[${value.map(stableStringify).join(",")}]`
  }
  const rec = asRecord(value)
  if (rec) {
    const keys = Object.keys(rec).sort()
    return `{${keys
      .map((k) => `${JSON.stringify(k)}:${stableStringify(rec[k])}`)
      .join(",")}}`
  }
  return JSON.stringify(value)
}

// evidenceMatches reports whether two evidence/body records are identical once
// internal recommendation metadata is excluded.
export function evidenceMatches(
  a?: Record<string, unknown> | null,
  b?: Record<string, unknown> | null
): boolean {
  const ca = sanitizedRecord(a)
  const cb = sanitizedRecord(b)
  if (!ca || !cb) return false
  return stableStringify(ca) === stableStringify(cb)
}

export function extractFactsFromBody(
  body?: Record<string, unknown> | null
): IncidentFacts {
  const sources = collectLayers(body)
  const duplicate = (() => {
    for (const src of sources) {
      const leg = extractDuplicateLeg(src.duplicate)
      if (leg) return leg
    }
    return undefined
  })()
  const kept = (() => {
    for (const src of sources) {
      const leg = extractDuplicateLeg(src.kept)
      if (leg) return leg
    }
    return undefined
  })()
  const rawAmount = (() => {
    for (const src of sources) {
      const val = src.amount
      if (typeof val === "number") return String(val)
      const str = nonEmptyString(val)
      if (str) return str
    }
    return undefined
  })()

  return {
    customerId: pickString(sources, "customer_id"),
    subscriptionId: pickString(sources, "subscription_id"),
    duplicateSubscriptionId: duplicate?.subscriptionId,
    keptSubscriptionId: kept?.subscriptionId,
    paymentId:
      pickString(sources, "payment_id") ?? extractLatestChargePaymentId(sources),
    invoiceId: pickString(sources, "invoice_id"),
    amount: rawAmount,
    currency: pickString(sources, "currency"),
    chargedAt: pickString(sources, "charged_at", "paid_at", "purchased_at"),
    canceledAt: pickString(sources, "canceled_at"),
    endedAt: pickString(sources, "ended_at"),
    cancelType: pickString(sources, "cancel_type"),
    railSubscriptionId: pickString(sources, "rail_subscription_id"),
    transactionId: pickString(sources, "transaction_id"),
    scheduleActive: pickBoolean(sources, "schedule_active"),
    productKey: pickString(sources, "product_key"),
    duplicate,
    kept,
    refundableTotals: extractRefundableTotals(sources),
  }
}

export function extractIncidentFacts(
  incident: Pick<Incident, "evidence">,
  singleItemBody?: Record<string, unknown> | null
): IncidentFacts {
  const fromEvidence = extractFactsFromBody(incident.evidence)
  if (!singleItemBody) return fromEvidence
  const fromItem = extractFactsFromBody(singleItemBody)
  return {
    customerId: fromEvidence.customerId ?? fromItem.customerId,
    subscriptionId: fromEvidence.subscriptionId ?? fromItem.subscriptionId,
    duplicateSubscriptionId:
      fromEvidence.duplicateSubscriptionId ?? fromItem.duplicateSubscriptionId,
    keptSubscriptionId:
      fromEvidence.keptSubscriptionId ?? fromItem.keptSubscriptionId,
    paymentId: fromEvidence.paymentId ?? fromItem.paymentId,
    invoiceId: fromEvidence.invoiceId ?? fromItem.invoiceId,
    amount: fromEvidence.amount ?? fromItem.amount,
    currency: fromEvidence.currency ?? fromItem.currency,
    chargedAt: fromEvidence.chargedAt ?? fromItem.chargedAt,
    canceledAt: fromEvidence.canceledAt ?? fromItem.canceledAt,
    endedAt: fromEvidence.endedAt ?? fromItem.endedAt,
    cancelType: fromEvidence.cancelType ?? fromItem.cancelType,
    railSubscriptionId:
      fromEvidence.railSubscriptionId ?? fromItem.railSubscriptionId,
    transactionId: fromEvidence.transactionId ?? fromItem.transactionId,
    scheduleActive: fromEvidence.scheduleActive ?? fromItem.scheduleActive,
    productKey: fromEvidence.productKey ?? fromItem.productKey,
    duplicate: fromEvidence.duplicate ?? fromItem.duplicate,
    kept: fromEvidence.kept ?? fromItem.kept,
    refundableTotals:
      fromEvidence.refundableTotals ?? fromItem.refundableTotals,
  }
}

export function hasTicketSummary(
  incident: Pick<Incident, "type">,
  facts: IncidentFacts
): boolean {
  if (incident.type === "pull.charge.after_cancel") return true
  if (facts.duplicate && facts.kept) return true
  if (facts.customerId) return true
  if (facts.subscriptionId && facts.paymentId) return true
  return false
}

export function isDuplicateRecord(facts: IncidentFacts): boolean {
  return Boolean(facts.duplicate && facts.kept)
}

export function formatHydratedCustomer(
  customer: Pick<Customer, "contact"> | undefined,
  fallbackId?: string
): string {
  const contact = customer?.contact
  const name = nonEmptyString(contact?.name)
  const username = nonEmptyString(contact?.username)
  const email = nonEmptyString(contact?.email)
  if (name && email) return `${name} (${email})`
  if (username && email) return `${username} (${email})`
  if (name) return name
  if (email) return email
  if (username) return username
  return fallbackId ?? ""
}

export function formatStoredAmountWithCode(
  native: string,
  currency: string
): string {
  const formatted = formatStoredAmount(native, currency)
  const code = currency.trim().toUpperCase()
  if (!code || formatted.toUpperCase().includes(code)) return formatted
  return `${formatted} ${code}`
}

export function formatAfterCancelGap(
  chargedAt?: string,
  canceledAt?: string
): string | null {
  if (!chargedAt || !canceledAt) return null
  const chargedMs = Date.parse(chargedAt)
  const canceledMs = Date.parse(canceledAt)
  if (Number.isNaN(chargedMs) || Number.isNaN(canceledMs)) return null
  const diffMs = chargedMs - canceledMs
  if (diffMs <= 0) return null
  const mins = diffMs / 60_000
  if (mins < 1) return "moments"
  if (mins < 60) {
    const rounded = Math.round(mins)
    return rounded === 1 ? "1 minute" : `${rounded} minutes`
  }
  const hours = diffMs / 3_600_000
  if (hours < 48) {
    const tenths = Math.round(hours * 10) / 10
    const label = Number.isInteger(tenths)
      ? String(tenths)
      : tenths.toFixed(1)
    return label === "1" ? "1 hour" : `${label} hours`
  }
  const days = Math.round(hours / 24)
  return days === 1 ? "1 day" : `${days} days`
}

const CANCEL_TYPE_LABELS: Record<string, string> = {
  user: "customer",
  merchant: "merchant",
  chargeback: "chargeback",
  upgrade: "upgrade",
  provider: "provider",
  abandoned: "abandoned",
  expired: "expiration",
}

export function formatCancelType(cancelType?: string): string | null {
  if (!cancelType) return null
  return CANCEL_TYPE_LABELS[cancelType] ?? cancelType
}

export function formatRefundableTotals(
  totals?: Record<string, string>
): string | null {
  if (!totals) return null
  const parts = Object.entries(totals).map(([currency, amount]) =>
    formatStoredAmount(amount, currency)
  )
  return parts.length > 0 ? parts.join(" + ") : null
}

// incidentListSubtitle returns a concise human-readable subtitle for incident
// list rows when structured evidence is available, avoiding cryptic raw
// payment:<uuid> subjects on pull.charge.after_cancel rows.
export function incidentListSubtitle(
  incident: Pick<Incident, "type" | "subject" | "evidence">
): string {
  if (incident.type === "pull.charge.after_cancel") {
    const facts = extractFactsFromBody(incident.evidence)
    const parts: string[] = []
    if (facts.amount && facts.currency) {
      parts.push(formatStoredAmountWithCode(facts.amount, facts.currency))
    }
    if (facts.chargedAt) {
      parts.push(`on ${formatDay(facts.chargedAt)}`)
    }
    const effectiveCancelAt = facts.canceledAt ?? facts.endedAt
    const gap = formatAfterCancelGap(facts.chargedAt, effectiveCancelAt)
    if (gap) {
      parts.push(`${gap} after cancel`)
    } else if (effectiveCancelAt) {
      parts.push(`canceled ${formatDay(effectiveCancelAt)}`)
    }
    if (facts.scheduleActive === true) {
      parts.push("schedule active")
    } else if (facts.scheduleActive === false) {
      parts.push("schedule stopped")
    }
    if (parts.length > 0) return parts.join(" · ")
  }
  return incident.subject
    ? `${incident.type} · ${incident.subject}`
    : incident.type
}
