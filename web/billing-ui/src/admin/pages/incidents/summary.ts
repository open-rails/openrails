import {
  cycleLabel,
  formatDate,
  formatDay,
  formatStoredAmount,
  railLabel,
  shortId,
} from "#orba/lib/format"
import type { Customer, Incident } from "#orck/wire"

import { actionLabel, isDriftType } from "./model"

export interface DuplicateLegFacts {
  subscriptionId?: string
  amount?: string
  currency?: string
  rail?: string
  railSubscriptionId?: string
  status?: string
  endReason?: string
  endedAt?: string
  startedAt?: string
  lastChargeAt?: string
  providerSchedule?: ProviderScheduleFacts
}

export interface ProviderScheduleFacts {
  pspId?: string
  rail?: string
  railSubscriptionId?: string
  status?: string
  rawStatus?: string
  amount?: string
  rawAmount?: string
  currency?: string
  intervalDays?: number
  intervalMonths?: number
  nextBillingAt?: string
  lastPaidAt?: string
  observedAt?: string
  observationSource?: string
  remotePlanId?: string
  remoteCustomerRef?: string
}

export interface LocalSubscriptionFacts {
  subscriptionId?: string
  status?: string
  dunningState?: string
  endReason?: string
  endedAt?: string
  amount?: string
  currency?: string
  currentPeriodEndsAt?: string
  intervalMonths?: number
  intervalHours?: number
  rail?: string
  startedAt?: string
}

export interface BlastRadiusChargeFacts {
  paymentId: string
  transactionId?: string
  occurredAt?: string
  amount: string
  refundedAmount: string
  refundableAmount: string
  currency: string
  refundable: boolean
}

export interface BlastRadiusFacts {
  currency?: string
  monthsBilled: number
  totalBilled: string
  recommendedRefundAmount: string
  overlapNetTotal?: string
  refundable180dTotal?: string
  refundable180dCount?: number
  nonRefundableOlderTotal?: string
  refundableCharges: BlastRadiusChargeFacts[]
}

export interface IncidentFacts {
  driftClass?: string
  rail?: string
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
  endReason?: string
  railSubscriptionId?: string
  transactionId?: string
  scheduleActive?: boolean
  productKey?: string
  duplicate?: DuplicateLegFacts
  kept?: DuplicateLegFacts
  refundableTotals?: Record<string, string>
  providerSchedule?: ProviderScheduleFacts
  localSubscription?: LocalSubscriptionFacts
  blastRadius?: BlastRadiusFacts
}

function asRecord(value: unknown): Record<string, unknown> | null {
  return value && typeof value === "object" && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : null
}

function nonEmptyString(value: unknown): string | undefined {
  return typeof value === "string" && value.trim() !== "" ? value : undefined
}

function numericString(value: unknown): string | undefined {
  if (typeof value === "number" && Number.isFinite(value)) {
    return String(Math.trunc(value))
  }
  return nonEmptyString(value)
}

function positiveInt(value: unknown): number | undefined {
  if (typeof value === "number" && Number.isFinite(value) && value > 0) {
    return Math.trunc(value)
  }
  if (typeof value === "string" && /^\d+$/.test(value.trim())) {
    const parsed = Number.parseInt(value.trim(), 10)
    return parsed > 0 ? parsed : undefined
  }
  return undefined
}

function nonNegativeInt(value: unknown): number | undefined {
  if (typeof value === "number" && Number.isFinite(value) && value >= 0) {
    return Math.trunc(value)
  }
  if (typeof value === "string" && /^\d+$/.test(value.trim())) {
    return Number.parseInt(value.trim(), 10)
  }
  return undefined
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

function parseProviderScheduleSnapshot(
  rec: Record<string, unknown>,
  fallbackRail?: string,
  fallbackLastPaid?: string
): ProviderScheduleFacts | undefined {
  const status =
    nonEmptyString(rec.status) ??
    (rec.absent_from_recurring_report === true || rec.found === false
      ? "absent"
      : undefined)
  const railSubscriptionId = nonEmptyString(rec.rail_subscription_id)
  const amount = numericString(rec.amount)
  const rawAmount = nonEmptyString(rec.raw_amount)
  if (!status && !railSubscriptionId && !amount && !rawAmount) {
    return undefined
  }
  return {
    pspId: nonEmptyString(rec.psp_id),
    rail: nonEmptyString(rec.rail) ?? fallbackRail,
    railSubscriptionId,
    status,
    rawStatus: nonEmptyString(rec.raw_status),
    amount,
    rawAmount,
    currency: nonEmptyString(rec.currency),
    intervalDays: positiveInt(rec.interval_days),
    intervalMonths: positiveInt(rec.interval_months),
    nextBillingAt:
      nonEmptyString(rec.next_billing_at) ?? nonEmptyString(rec.next_bill_at),
    lastPaidAt:
      nonEmptyString(rec.last_billed_at) ??
      nonEmptyString(rec.last_paid_at) ??
      nonEmptyString(rec.last_charge_at) ??
      fallbackLastPaid,
    observedAt: nonEmptyString(rec.observed_at),
    observationSource: nonEmptyString(rec.observation_source),
    remotePlanId:
      nonEmptyString(rec.remote_plan_id) ?? nonEmptyString(rec.plan_id),
    remoteCustomerRef:
      nonEmptyString(rec.remote_customer_ref) ??
      nonEmptyString(rec.customer_id) ??
      nonEmptyString(rec.email),
  }
}

function extractDuplicateLeg(raw: unknown): DuplicateLegFacts | undefined {
  const rec = asRecord(raw)
  if (!rec) return undefined
  const rail = nonEmptyString(rec.rail)
  const lastChargeAt = nonEmptyString(rec.last_charge_at)
  const psRec = asRecord(rec.provider_schedule)
  const providerSchedule = psRec
    ? parseProviderScheduleSnapshot(psRec, rail, lastChargeAt)
    : undefined
  const leg: DuplicateLegFacts = {
    subscriptionId: nonEmptyString(rec.subscription_id),
    amount: numericString(rec.amount),
    currency: nonEmptyString(rec.currency),
    rail,
    railSubscriptionId: nonEmptyString(rec.rail_subscription_id),
    status: nonEmptyString(rec.status),
    endReason: nonEmptyString(rec.end_reason),
    endedAt: nonEmptyString(rec.ended_at),
    startedAt: nonEmptyString(rec.started_at),
    lastChargeAt,
    providerSchedule,
  }
  return leg.subscriptionId || leg.amount || leg.providerSchedule
    ? leg
    : undefined
}

function extractProviderSchedule(
  body: Record<string, unknown> | null,
  sources: Record<string, unknown>[]
): ProviderScheduleFacts | undefined {
  const fallbackRail = pickString(sources, "rail")
  const fallbackLastPaid = pickString(
    sources,
    "last_billed_at",
    "last_paid_at",
    "charged_at"
  )
  const fromSnapshot = (rec: Record<string, unknown>) =>
    parseProviderScheduleSnapshot(rec, fallbackRail, fallbackLastPaid)

  for (const src of sources) {
    const explicit = asRecord(src.provider_schedule)
    if (explicit) {
      const parsed = fromSnapshot(explicit)
      if (parsed) return parsed
    }
  }
  if (body) {
    const dup = asRecord(body.duplicate)
    const dupPs = dup ? asRecord(dup.provider_schedule) : null
    if (dupPs) {
      const parsed = fromSnapshot(dupPs)
      if (parsed) return parsed
    }
    const remote = asRecord(body.remote)
    if (remote) {
      const parsed = fromSnapshot(remote)
      if (parsed) return parsed
    }
  }
  return undefined
}

function extractLocalSubscription(
  body: Record<string, unknown> | null,
  sources: Record<string, unknown>[],
  duplicate?: DuplicateLegFacts
): LocalSubscriptionFacts | undefined {
  const fromRecord = (
    rec: Record<string, unknown>
  ): LocalSubscriptionFacts | undefined => {
    const subscriptionId = nonEmptyString(rec.subscription_id)
    const status = nonEmptyString(rec.status)
    if (!subscriptionId && !status) return undefined
    return {
      subscriptionId,
      status,
      dunningState: nonEmptyString(rec.dunning_state),
      endReason: nonEmptyString(rec.end_reason),
      endedAt: nonEmptyString(rec.ended_at),
      amount: numericString(rec.amount),
      currency: nonEmptyString(rec.currency),
      currentPeriodEndsAt: nonEmptyString(rec.current_period_ends_at),
      intervalMonths:
        positiveInt(rec.interval_months) ?? positiveInt(rec.cadence_months),
      intervalHours:
        positiveInt(rec.interval_hours) ?? positiveInt(rec.cadence_hours),
      rail: nonEmptyString(rec.rail),
      startedAt: nonEmptyString(rec.started_at),
    }
  }

  for (const src of sources) {
    const explicit = asRecord(src.local_subscription)
    if (explicit) {
      const parsed = fromRecord(explicit)
      if (parsed) {
        return {
          ...parsed,
          amount: parsed.amount ?? duplicate?.amount,
          currency: parsed.currency ?? duplicate?.currency,
          rail: parsed.rail ?? duplicate?.rail ?? pickString(sources, "rail"),
          startedAt: parsed.startedAt ?? duplicate?.startedAt,
          currentPeriodEndsAt:
            parsed.currentPeriodEndsAt ??
            pickString(sources, "current_period_ends_at"),
        }
      }
    }
  }
  if (body) {
    const local = asRecord(body.local)
    if (local) {
      const parsed = fromRecord(local)
      if (parsed) return parsed
    }
  }
  if (duplicate?.subscriptionId) {
    return {
      subscriptionId: duplicate.subscriptionId,
      status: duplicate.status,
      endReason: duplicate.endReason,
      endedAt: duplicate.endedAt,
      amount: duplicate.amount,
      currency: duplicate.currency,
      rail: duplicate.rail,
      startedAt: duplicate.startedAt,
    }
  }
  return undefined
}

function extractBlastRadius(
  sources: Record<string, unknown>[]
): BlastRadiusFacts | undefined {
  for (const src of sources) {
    const raw = asRecord(src.blast_radius)
    if (!raw) continue
    const rawCharges = Array.isArray(raw.refundable_charges)
      ? raw.refundable_charges
      : []
    const refundableCharges: BlastRadiusChargeFacts[] = []
    for (const entry of rawCharges) {
      const c = asRecord(entry)
      if (!c) continue
      const paymentId = nonEmptyString(c.payment_id)
      const amount = numericString(c.amount)
      const currency =
        nonEmptyString(c.currency) ?? nonEmptyString(raw.currency) ?? ""
      if (!paymentId || !amount) continue
      refundableCharges.push({
        paymentId,
        transactionId: nonEmptyString(c.transaction_id),
        occurredAt:
          nonEmptyString(c.occurred_at) ??
          nonEmptyString(c.purchased_at) ??
          nonEmptyString(c.charged_at),
        amount,
        refundedAmount: numericString(c.refunded_amount) ?? "0",
        refundableAmount: numericString(c.refundable_amount) ?? amount,
        currency,
        refundable: Boolean(c.refundable),
      })
    }
    const monthsBilled = nonNegativeInt(raw.months_billed) ?? 0
    const totalBilled = numericString(raw.total_billed) ?? "0"
    const recommendedRefundAmount =
      numericString(raw.recommended_refund_amount) ?? "0"
    const currency =
      nonEmptyString(raw.currency) ?? refundableCharges[0]?.currency
    return {
      currency,
      monthsBilled,
      totalBilled,
      recommendedRefundAmount,
      overlapNetTotal: numericString(raw.overlap_net_total),
      refundable180dTotal: numericString(raw.refundable_180d_total),
      refundable180dCount: nonNegativeInt(raw.refundable_180d_count),
      nonRefundableOlderTotal: numericString(raw.non_refundable_older_total),
      refundableCharges,
    }
  }
  return undefined
}

function extractLatestChargePaymentId(
  blastRadius?: BlastRadiusFacts
): string | undefined {
  if (!blastRadius || blastRadius.refundableCharges.length === 0) {
    return undefined
  }
  const targeted = blastRadius.refundableCharges.find((c) => c.refundable)
  return (targeted ?? blastRadius.refundableCharges[0]).paymentId
}

function extractRefundableTotals(
  sources: Record<string, unknown>[]
): Record<string, string> | undefined {
  for (const src of sources) {
    const raw = asRecord(src.refundable_totals)
    if (!raw) continue
    const totals: Record<string, string> = {}
    for (const [currency, amount] of Object.entries(raw)) {
      const val = numericString(amount)
      if (val) totals[currency] = val
    }
    if (Object.keys(totals).length > 0) return totals
  }
  return undefined
}

// INTERNAL_ACTION_KEYS are machine action-offer keys embedded in incident
// evidence/item bodies by internal/reconcile/recommend; they drive operator
// buttons and must never render as raw evidence fields.
const INTERNAL_ACTION_KEYS = new Set(["actions", "recommended_action"])

// stripRecommendation removes internal action-offer payloads (`actions` and
// `recommended_action`) recursively so internal execution parameters (such as
// `refund_payment_id` or `kept_subscription_id`) never render as user-facing
// evidence fields or raw JSON dumps.
export function stripRecommendation<T>(value: T): T {
  if (Array.isArray(value)) {
    return value.map((entry) => stripRecommendation(entry)) as T
  }
  const rec = asRecord(value)
  if (!rec) return value
  const out: Record<string, unknown> = {}
  for (const [k, v] of Object.entries(rec)) {
    if (INTERNAL_ACTION_KEYS.has(k)) continue
    const cleaned = stripRecommendation(v)
    // Drop a nested object if stripping action keys left it empty.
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
// internal action-offer metadata is excluded.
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
  const root = asRecord(body)
  const sources = collectLayers(root)
  const duplicate = (() => {
    for (const src of sources) {
      const leg = extractDuplicateLeg(src.duplicate)
      if (leg) return leg
    }
    return undefined
  })()
  const kept = (() => {
    for (const src of sources) {
      const leg =
        extractDuplicateLeg(src.kept) ??
        extractDuplicateLeg(src.kept_subscription)
      if (leg) return leg
    }
    return undefined
  })()
  const providerSchedule = extractProviderSchedule(root, sources)
  const localSubscription = extractLocalSubscription(root, sources, duplicate)
  const blastRadius = extractBlastRadius(sources)
  const rawAmount = (() => {
    for (const src of sources) {
      const val = numericString(src.amount)
      if (val) return val
    }
    return undefined
  })()

  return {
    driftClass: pickString(sources, "drift_class"),
    rail:
      providerSchedule?.rail ??
      localSubscription?.rail ??
      pickString(sources, "rail"),
    customerId: pickString(sources, "customer_id"),
    subscriptionId:
      localSubscription?.subscriptionId ??
      pickString(sources, "subscription_id"),
    duplicateSubscriptionId: duplicate?.subscriptionId,
    keptSubscriptionId:
      kept?.subscriptionId ?? pickString(sources, "kept_subscription_id"),
    paymentId:
      pickString(sources, "payment_id", "latest_payment_id") ??
      extractLatestChargePaymentId(blastRadius),
    invoiceId: pickString(sources, "invoice_id"),
    amount: rawAmount,
    currency:
      pickString(sources, "currency") ??
      blastRadius?.currency ??
      providerSchedule?.currency ??
      localSubscription?.currency,
    chargedAt: pickString(sources, "charged_at", "paid_at", "purchased_at"),
    canceledAt: pickString(sources, "canceled_at"),
    endedAt: localSubscription?.endedAt ?? pickString(sources, "ended_at"),
    endReason:
      localSubscription?.endReason ?? pickString(sources, "end_reason"),
    railSubscriptionId:
      providerSchedule?.railSubscriptionId ??
      pickString(sources, "rail_subscription_id"),
    transactionId: pickString(sources, "transaction_id"),
    scheduleActive: pickBoolean(sources, "schedule_active"),
    productKey: pickString(sources, "product_key"),
    duplicate,
    kept,
    refundableTotals: extractRefundableTotals(sources),
    providerSchedule,
    localSubscription,
    blastRadius,
  }
}

export function isMultiRecordAggregate(
  incident: Pick<Incident, "type"> & {
    open_items?: number
    subject?: string | null
  }
): boolean {
  if ((incident.open_items ?? 0) <= 1) return false
  if (incident.subject?.startsWith("customer:")) return false
  return true
}

// sharedItemsCustomerId returns the one customer_id every loaded item shares
// when the full item list is in view (no cursor paging, no dropped items, and
// at least all open items loaded); otherwise undefined so multi-customer or
// partially loaded aggregate incidents never attribute to a single customer.
export function sharedItemsCustomerId(
  rows: readonly { body?: Record<string, unknown> | null }[],
  opts: {
    hasMore?: boolean
    hasPrev?: boolean
    itemsDropped?: number
    openItems?: number
  } = {}
): string | undefined {
  if (
    rows.length === 0 ||
    opts.hasMore ||
    opts.hasPrev ||
    (opts.itemsDropped ?? 0) > 0
  ) {
    return undefined
  }
  if (opts.openItems !== undefined && rows.length < opts.openItems) {
    return undefined
  }
  let shared: string | undefined
  for (const row of rows) {
    const cid = extractFactsFromBody(row.body).customerId
    if (!cid) return undefined
    if (shared === undefined) shared = cid
    else if (shared !== cid) return undefined
  }
  return shared
}

export function extractIncidentFacts(
  incident: Pick<Incident, "evidence"> & {
    type?: string
    open_items?: number
    subject?: string | null
  },
  singleItemBody?: Record<string, unknown> | null
): IncidentFacts {
  if (
    !singleItemBody &&
    incident.type &&
    isMultiRecordAggregate({
      type: incident.type,
      open_items: incident.open_items,
      subject: incident.subject,
    })
  ) {
    return {}
  }
  const fromEvidence = extractFactsFromBody(incident.evidence)
  if (!singleItemBody) return fromEvidence
  const fromItem = extractFactsFromBody(singleItemBody)
  return {
    driftClass: fromEvidence.driftClass ?? fromItem.driftClass,
    rail: fromEvidence.rail ?? fromItem.rail,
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
    endReason: fromEvidence.endReason ?? fromItem.endReason,
    railSubscriptionId:
      fromEvidence.railSubscriptionId ?? fromItem.railSubscriptionId,
    transactionId: fromEvidence.transactionId ?? fromItem.transactionId,
    scheduleActive: fromEvidence.scheduleActive ?? fromItem.scheduleActive,
    productKey: fromEvidence.productKey ?? fromItem.productKey,
    duplicate: fromEvidence.duplicate ?? fromItem.duplicate,
    kept: fromEvidence.kept ?? fromItem.kept,
    refundableTotals:
      fromEvidence.refundableTotals ?? fromItem.refundableTotals,
    providerSchedule:
      fromEvidence.providerSchedule ?? fromItem.providerSchedule,
    localSubscription:
      fromEvidence.localSubscription ?? fromItem.localSubscription,
    blastRadius: fromEvidence.blastRadius ?? fromItem.blastRadius,
  }
}

export function hasDriftComparison(
  incidentType: string,
  facts: IncidentFacts
): boolean {
  if (facts.duplicate && facts.kept) return true
  if (
    isDriftType(incidentType) &&
    Boolean(
      facts.providerSchedule ||
      facts.localSubscription ||
      facts.blastRadius ||
      facts.railSubscriptionId
    )
  ) {
    return true
  }
  return Boolean(
    facts.providerSchedule && (facts.localSubscription || facts.blastRadius)
  )
}

export function hasTicketSummary(
  incident: Pick<Incident, "type"> & {
    open_items?: number
    subject?: string | null
  },
  facts: IncidentFacts
): boolean {
  if (isMultiRecordAggregate(incident)) return false
  if (incident.type === "pull.charge.after_cancel") return true
  if (hasDriftComparison(incident.type, facts)) return true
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

export function formatCadence(
  months?: number,
  days?: number,
  hours?: number
): string | null {
  if (!months && !days && !hours) return null
  const totalHours = days ? days * 24 : (hours ?? null)
  return `Every ${cycleLabel(months ?? null, totalHours)}`
}

export function formatZeroAmount(currency?: string): string {
  if (currency) return formatStoredAmount("0", currency)
  return "$0.00"
}

export function parsePositiveNativeBigInt(value?: string): bigint {
  if (!value || !/^-?\d+$/.test(value.trim())) return 0n
  const parsed = BigInt(value.trim())
  return parsed > 0n ? parsed : 0n
}

export function formatBlastRefundAmount(facts: IncidentFacts): string | null {
  const br = facts.blastRadius
  if (br) {
    const amount = parsePositiveNativeBigInt(br.recommendedRefundAmount)
    const currency = br.currency ?? facts.currency
    if (amount > 0n && currency) {
      return formatStoredAmount(amount.toString(), currency)
    }
  }
  return formatRefundableTotals(facts.refundableTotals)
}

export function formatBlastCreditAmount(facts: IncidentFacts): string | null {
  const br = facts.blastRadius
  if (!br) return null
  const amount = parsePositiveNativeBigInt(br.overlapNetTotal)
  const currency = br.currency ?? facts.currency
  if (amount > 0n && currency) {
    return formatStoredAmount(amount.toString(), currency)
  }
  return null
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
    const label = Number.isInteger(tenths) ? String(tenths) : tenths.toFixed(1)
    return label === "1" ? "1 hour" : `${label} hours`
  }
  const days = Math.round(hours / 24)
  return days === 1 ? "1 day" : `${days.toLocaleString()} days`
}

const END_REASON_LABELS: Record<string, string> = {
  user: "customer",
  merchant: "merchant",
  dunning_exhausted: "dunning exhausted",
  unpaid_cutoff: "unpaid cutoff",
  provider_ended: "provider",
  chargeback: "chargeback",
  refund: "refund",
  upgrade: "upgrade",
  abandoned: "abandoned",
  unknown: "unknown reason",
}

export function formatEndReason(endReason?: string): string | null {
  if (!endReason) return null
  return END_REASON_LABELS[endReason] ?? endReason
}

export function formatRefundableTotals(
  totals?: Record<string, string>
): string | null {
  if (!totals) return null
  const parts = Object.entries(totals)
    .filter(([, amount]) => parsePositiveNativeBigInt(amount) > 0n)
    .map(([currency, amount]) => formatStoredAmount(amount, currency))
  return parts.length > 0 ? parts.join(" + ") : null
}

export interface AggregateBlastRadius {
  itemCount: number
  totalBilledByCurrency: Record<string, bigint>
  recommendedRefundByCurrency: Record<string, bigint>
  refundableChargeCount: number
  overlapNetByCurrency: Record<string, bigint>
  refundable180dByCurrency: Record<string, bigint>
  refundable180dCount: number
  nonRefundableOlderByCurrency: Record<string, bigint>
}

function addCurrencyBigInt(
  target: Record<string, bigint>,
  currency: string,
  delta: bigint
) {
  if (!currency || delta <= 0n) return
  const code = currency.trim().toUpperCase()
  target[code] = (target[code] ?? 0n) + delta
}

export function aggregateBlastRadius(
  records: (Record<string, unknown> | null | undefined)[]
): AggregateBlastRadius {
  const totalBilledByCurrency: Record<string, bigint> = {}
  const recommendedRefundByCurrency: Record<string, bigint> = {}
  const overlapNetByCurrency: Record<string, bigint> = {}
  const refundable180dByCurrency: Record<string, bigint> = {}
  const nonRefundableOlderByCurrency: Record<string, bigint> = {}
  let itemCount = 0
  let refundableChargeCount = 0
  let refundable180dCount = 0

  for (const record of records) {
    if (!record) continue
    const facts = extractFactsFromBody(record)
    if (facts.blastRadius) {
      itemCount += 1
      const currency = facts.blastRadius.currency ?? facts.currency ?? ""
      addCurrencyBigInt(
        totalBilledByCurrency,
        currency,
        parsePositiveNativeBigInt(facts.blastRadius.totalBilled)
      )
      addCurrencyBigInt(
        recommendedRefundByCurrency,
        currency,
        parsePositiveNativeBigInt(facts.blastRadius.recommendedRefundAmount)
      )
      refundableChargeCount += facts.blastRadius.refundableCharges.filter(
        (c) => c.refundable
      ).length
      addCurrencyBigInt(
        overlapNetByCurrency,
        currency,
        parsePositiveNativeBigInt(facts.blastRadius.overlapNetTotal)
      )
      addCurrencyBigInt(
        refundable180dByCurrency,
        currency,
        parsePositiveNativeBigInt(facts.blastRadius.refundable180dTotal)
      )
      refundable180dCount += facts.blastRadius.refundable180dCount ?? 0
      addCurrencyBigInt(
        nonRefundableOlderByCurrency,
        currency,
        parsePositiveNativeBigInt(facts.blastRadius.nonRefundableOlderTotal)
      )
    } else if (facts.refundableTotals) {
      itemCount += 1
      for (const [currency, amount] of Object.entries(facts.refundableTotals)) {
        addCurrencyBigInt(
          recommendedRefundByCurrency,
          currency,
          parsePositiveNativeBigInt(amount)
        )
      }
    }
  }

  return {
    itemCount,
    totalBilledByCurrency,
    recommendedRefundByCurrency,
    refundableChargeCount,
    overlapNetByCurrency,
    refundable180dByCurrency,
    refundable180dCount,
    nonRefundableOlderByCurrency,
  }
}

export function formatBigIntTotals(
  totals: Record<string, bigint>
): string | null {
  const parts = Object.entries(totals)
    .filter(([, amount]) => amount > 0n)
    .map(([currency, amount]) =>
      formatStoredAmount(amount.toString(), currency)
    )
  return parts.length > 0 ? parts.join(" + ") : null
}

// incidentListSubtitle returns a concise human-readable subtitle for incident
// list rows when structured evidence is available, avoiding cryptic raw
// payment:<uuid> or subscription:<uuid> subjects.
export function incidentListSubtitle(
  incident: Pick<Incident, "type" | "subject" | "evidence">
): string {
  const facts = extractFactsFromBody(incident.evidence)
  if (incident.type === "pull.charge.after_cancel") {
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
  if (isDriftType(incident.type)) {
    const parts: string[] = []
    if (facts.productKey) parts.push(facts.productKey)
    if (facts.rail) parts.push(railLabel(facts.rail))
    if (
      incident.type === "drift.unlinked_schedule" &&
      facts.railSubscriptionId
    ) {
      parts.push(facts.railSubscriptionId)
    }
    if (
      incident.type === "drift.provider_ended" &&
      facts.providerSchedule?.status
    ) {
      parts.push(`PSP ${facts.providerSchedule.status}`)
      if (facts.localSubscription?.status) {
        parts.push(`local ${facts.localSubscription.status}`)
      }
    }
    if (facts.blastRadius) {
      const currency = facts.blastRadius.currency ?? facts.currency
      const total = parsePositiveNativeBigInt(facts.blastRadius.totalBilled)
      const refund = parsePositiveNativeBigInt(
        facts.blastRadius.recommendedRefundAmount
      )
      if (facts.blastRadius.monthsBilled > 0) {
        parts.push(
          facts.blastRadius.monthsBilled === 1
            ? "1 month billed"
            : `${facts.blastRadius.monthsBilled} months billed`
        )
      }
      if (total > 0n && currency) {
        parts.push(`${formatStoredAmount(total.toString(), currency)} billed`)
      }
      if (refund > 0n && currency) {
        parts.push(
          `${formatStoredAmount(refund.toString(), currency)} refundable`
        )
      }
    } else {
      const refundable = formatRefundableTotals(facts.refundableTotals)
      if (refundable) parts.push(`${refundable} refundable`)
    }
    if (parts.length > 0) return parts.join(" · ")
  }
  if (
    incident.type === "access.missing" ||
    incident.type === "access.unjustified" ||
    incident.type === "access.refunded"
  ) {
    const parts: string[] = []
    if (facts.productKey) parts.push(facts.productKey)
    if (facts.rail) parts.push(railLabel(facts.rail))
    if (facts.railSubscriptionId) {
      parts.push(facts.railSubscriptionId)
    } else if (facts.subscriptionId) {
      parts.push(`Subscription ${shortId(facts.subscriptionId, 16)}`)
    } else if (facts.customerId) {
      parts.push(`Customer ${shortId(facts.customerId, 12)}`)
    }
    if (facts.amount && facts.currency) {
      parts.push(formatStoredAmountWithCode(facts.amount, facts.currency))
    }
    if (parts.length > 0) return parts.join(" · ")
    if (incident.subject?.startsWith("active_subscription:")) {
      return "Active subscription missing access"
    }
    if (incident.subject?.startsWith("still_billing_canceled:")) {
      return "Still billing after cancellation without access"
    }
  }
  if (incident.type === "hold.controls") {
    const labelBySubject: Record<string, string> = {
      readonly: "Merchant writes are read-only",
      limited: "Merchant writes are limited",
      disarmed: "Destructive actions require approval",
      destructive: "Destructive actions require approval",
    }
    const base =
      (incident.subject && labelBySubject[incident.subject]) ||
      "Merchant controls hold"
    const ops = nonNegativeInt(asRecord(incident.evidence)?.operations)
    if (ops !== undefined && ops > 0) {
      return `${base} · ${ops.toLocaleString()} held ${ops === 1 ? "operation" : "operations"}`
    }
    return base
  }
  if (incident.type === "provider.unapplied") {
    const subjectLabels: Record<string, string> = {
      unplaced: "Unplaced provider transactions",
      psp_read_unreadable: "Unreadable provider subscriptions",
      ccbill_reactivation: "CCBill reactivation could not be applied",
      psp_wrong_key_suspected: "Provider credentials may belong to another account",
    }
    if (incident.subject && subjectLabels[incident.subject]) {
      return subjectLabels[incident.subject]
    }
  }
  if (incident.type === "pull.reversal.unlinked") {
    if (facts.transactionId) {
      return facts.rail
        ? `${railLabel(facts.rail)} transaction ${facts.transactionId}`
        : `Transaction ${facts.transactionId}`
    }
    if (incident.subject) {
      const colon = incident.subject.indexOf(":")
      if (colon > 0) {
        const rail = incident.subject.slice(0, colon)
        const txId = incident.subject.slice(colon + 1)
        return `${railLabel(rail)} transaction ${txId}`
      }
    }
  }
  return incident.subject
    ? `${incident.type} · ${incident.subject}`
    : incident.type
}

const CCBILL_RAW_STATUS_LABELS: Record<string, string> = {
  "2": "Active (recurring)",
  "1": "Active (not rebilling)",
  "0": "Inactive / expired",
}

// formatProviderRawStatus translates opaque rail-native status codes (such as
// CCBill's numeric subscriptionStatus 0/1/2) into plain operator labels.
export function formatProviderRawStatus(
  rawStatus: string,
  rail?: string
): string {
  const trimmed = rawStatus.trim()
  if (!trimmed) return rawStatus
  if (rail?.trim().toLowerCase() === "ccbill") {
    return CCBILL_RAW_STATUS_LABELS[trimmed] ?? trimmed
  }
  return trimmed
}

const AUDIENCE_PREFIX_RE =
  /^(?:The merchant's operator|The deployment's operator|Engineering):\s*/i

const PAREN_ACTION_CODE_RE =
  /\s*\((?:grant_access|revoke_access|refund_charge|cancel_and_refund|credit_and_takeover|cancel_provider_schedule|adopt_or_revive|release_held|discard_held|cancel_operation|charge_from_now|end_subscription|soft_delete_subscription|confirm_sale|release_sale)\)/g

const INLINE_ACTION_CODE_RE =
  /\b(grant_access|revoke_access|refund_charge|cancel_and_refund|credit_and_takeover|cancel_provider_schedule|adopt_or_revive|release_held|discard_held|cancel_operation|end_subscription|soft_delete_subscription)\b/g

const END_REASON_PAREN_RE =
  /\bafter cancellation \((user|merchant|dunning_exhausted|unpaid_cutoff|provider_ended|chargeback|refund|upgrade|abandoned|unknown)\)/gi

// formatUnlinkedReversalText rewrites legacy pull.reversal.unlinked action copy
// so refund amounts are displayed positively ($23.00 USD, not -23.00 USD) and
// the guidance matches the available Dismiss/Resolve actions.
export function formatUnlinkedReversalText(text: string): string {
  let out = text.trim()
  if (!out) return ""
  // Format signed amounts like "-23.00 USD" or "23.00 USD" positively as "$23.00 USD".
  out = out.replace(
    /\bof\s+-?(\d+(?:\.\d{1,2})?)\s+([A-Z]{3})\b/g,
    (_, amt: string, cur: string) =>
      cur === "USD" ? `of $${amt} USD` : `of ${amt} ${cur}`
  )
  out = out.replace(
    /without its original sale;\s*record it against the sale it reverses\.?$/i,
    "without a matching local sale. Review this reversal at the provider, then dismiss or resolve this incident once verified."
  )
  out = out.replace(
    /;\s*record it against the sale it reverses\.?$/i,
    ". Review this reversal at the provider, then dismiss or resolve this incident once verified."
  )
  if (out.length > 0) {
    out = out.charAt(0).toUpperCase() + out.slice(1)
  }
  return out
}

// humanizeIncidentText strips internal persona prefixes ("The merchant's
// operator:") and raw action identifiers like "(grant_access)" from backend
// incident guidance text.
export function humanizeIncidentText(text: string): string {
  let out = text.trim()
  if (!out) return ""
  out = out.replace(AUDIENCE_PREFIX_RE, "")
  out = out.replace(PAREN_ACTION_CODE_RE, "")
  out = out.replace(INLINE_ACTION_CODE_RE, (code) => actionLabel(code))
  out = out.replace(END_REASON_PAREN_RE, (_, rawReason: string) => {
    const label = formatEndReason(rawReason.toLowerCase()) ?? rawReason
    return `after cancellation (canceled by ${label})`
  })
  out = out.replace(/\s{2,}/g, " ").trim()
  if (out.length > 0) {
    out = out.charAt(0).toUpperCase() + out.slice(1)
  }
  return out
}

export interface ConfirmSummaryBullet {
  label: string
  value: string
  mono?: boolean
}

const SKIPPED_CONFIRM_SCALAR_KEYS = new Set([
  "actions",
  "recommended_action",
  "local",
  "remote",
  "provider_schedule",
  "local_subscription",
  "blast_radius",
  "duplicate",
  "kept",
  "kept_subscription",
  "charges",
  "refundable_totals",
  "currency",
])

// actionConfirmSummaryBullets distills an incident item's evidence into
// concise human-readable bullets for confirmation dialogs, stripping raw
// nested `local`/`remote` JSON dumps so warnings and the reason field stay
// immediately visible.
export function actionConfirmSummaryBullets(
  facts: IncidentFacts,
  rawBody: Record<string, unknown>
): ConfirmSummaryBullet[] {
  const bullets: ConfirmSummaryBullet[] = []
  const seen = new Set<string>()
  const push = (label: string, value?: string | null, mono = false) => {
    const clean = value?.trim()
    if (!clean) return
    const key = `${label}:${clean}`
    if (seen.has(key)) return
    seen.add(key)
    bullets.push({ label, value: clean, mono })
  }

  if (facts.productKey) push("Product", facts.productKey, true)
  if (facts.rail) push("Provider", railLabel(facts.rail))

  const subId = facts.duplicateSubscriptionId ?? facts.subscriptionId
  if (subId) {
    push(
      facts.duplicateSubscriptionId ? "Duplicate subscription" : "Subscription",
      subId,
      true
    )
  }
  if (facts.keptSubscriptionId) {
    push("Kept subscription", facts.keptSubscriptionId, true)
  }
  if (facts.railSubscriptionId) {
    push("Provider schedule", facts.railSubscriptionId, true)
  }
  if (facts.paymentId) push("Payment", facts.paymentId, true)
  if (facts.transactionId) push("Transaction", facts.transactionId, true)
  if (facts.invoiceId) push("Invoice", facts.invoiceId, true)

  const refundable = formatBlastRefundAmount(facts)
  const currency =
    facts.currency ??
    facts.blastRadius?.currency ??
    facts.duplicate?.currency ??
    facts.providerSchedule?.currency ??
    facts.localSubscription?.currency
  const rawAmount =
    facts.amount ??
    facts.duplicate?.amount ??
    facts.providerSchedule?.amount ??
    facts.localSubscription?.amount
  if (refundable) {
    push("Refundable", refundable)
  } else if (rawAmount && currency) {
    push("Amount", formatStoredAmountWithCode(rawAmount, currency))
  }
  if (facts.chargedAt) push("Charged", formatDate(facts.chargedAt))
  const cancelAt = facts.canceledAt ?? facts.endedAt
  if (cancelAt) push("Canceled", formatDate(cancelAt))

  // Fallback for non-drift / generic records without recognized structured facts:
  // surface top-level primitive fields only, never raw nested JSON trees.
  if (bullets.length === 0) {
    const ownCurrency =
      typeof rawBody.currency === "string" ? rawBody.currency : ""
    for (const [k, v] of Object.entries(rawBody)) {
      if (SKIPPED_CONFIRM_SCALAR_KEYS.has(k)) continue
      if (v === null || v === undefined || v === "") continue
      if (typeof v === "object") continue
      const text = String(v)
      const label = k.charAt(0).toUpperCase() + k.slice(1).replaceAll("_", " ")
      if (ownCurrency && /(^|_)amount$/.test(k) && /^-?\d+$/.test(text)) {
        push(label, formatStoredAmount(text, ownCurrency))
      } else if (k.endsWith("_at")) {
        push(label, formatDate(text))
      } else {
        push(label, text, k.endsWith("_id") || k === "key")
      }
      if (bullets.length >= 6) break
    }
  }
  return bullets
}
