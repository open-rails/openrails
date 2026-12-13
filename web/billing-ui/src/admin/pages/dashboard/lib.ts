// Result-shaping helpers for dashboard widgets: unit-aware formatting,
// time-series pivoting, and deep links (every count tile links to its list).
import type {
  MetricsCell,
  MetricsColumn,
  QueryMetricsParams,
  MetricsRange,
  MetricsResult,
} from "#orba/lib/api/metrics"
import {
  absDecimal,
  formatSummaryAmount,
  isAmount,
  isZeroDecimal,
  subDecimals,
  type MerchantUnits,
} from "#orba/lib/format"

// formatMeasure renders one measure cell by its column unit.
export function formatMeasure(
  value: MetricsCell,
  unit: string | undefined,
  currency?: string,
  units?: MerchantUnits
): string {
  if (value === null || value === undefined) return "—"
  // "money" cells are exact major-unit decimal strings at the currency's
  // scale (the registry's, or a merchant unit's in units); a tile or chart
  // shows a fiat amount to the cent.
  if (unit === "money") return formatSummaryAmount(value, currency ?? "", units)
  const n = typeof value === "number" ? value : Number(value)
  if (!Number.isFinite(n)) return String(value)
  switch (unit) {
    case "ratio":
      return `${(n * 100).toLocaleString(undefined, { maximumFractionDigits: 2 })}%`
    case "days":
      return `${n.toLocaleString(undefined, { maximumFractionDigits: 1 })} d`
    case "seconds": {
      // An age reads in the largest unit it fills.
      const [size, suffix] =
        Math.abs(n) >= 172_800
          ? [86_400, "d"]
          : Math.abs(n) >= 7_200
            ? [3_600, "h"]
            : Math.abs(n) >= 120
              ? [60, "min"]
              : [1, "s"]
      return `${(n / size).toLocaleString(undefined, { maximumFractionDigits: 1 })} ${suffix}`
    }
    default:
      return n.toLocaleString(undefined, { maximumFractionDigits: 2 })
  }
}

// formatBucket renders a time-bucket label for the query grain, on the
// calendar of the result's timezone.
export function formatBucket(
  iso: string,
  grain?: string,
  timeZone = "UTC"
): string {
  const d = new Date(iso)
  if (Number.isNaN(d.getTime())) return iso
  switch (grain) {
    case "hour":
      return d.toLocaleString(undefined, {
        month: "short",
        day: "numeric",
        hour: "numeric",
        timeZone,
      })
    case "month":
    case "quarter":
      return d.toLocaleDateString(undefined, {
        month: "short",
        year: "numeric",
        timeZone,
      })
    case "year":
      return d.toLocaleDateString(undefined, {
        year: "numeric",
        timeZone,
      })
    default:
      return d.toLocaleDateString(undefined, {
        month: "short",
        day: "numeric",
        timeZone,
      })
  }
}

export interface ColumnIndex {
  time: number
  dims: { name: string; index: number }[]
  measures: { name: string; unit?: string; index: number }[]
  currency: number
}

// A product is read by product_id, or by product_group: a tier group's
// products as one, else the product.
export const PRODUCT_DIM = "product_id"
export const GROUP_DIM = "product_group"
const PRODUCT_DIMS = [GROUP_DIM, PRODUCT_DIM]

export const isProductDim = (dim: string) => PRODUCT_DIMS.includes(dim)

// productDim is the dimension a result is split by product on, if any.
export function productDim<T extends { name: string }>(
  dims: T[]
): T | undefined {
  return (
    dims.find((d) => d.name === GROUP_DIM) ??
    dims.find((d) => d.name === PRODUCT_DIM)
  )
}

export function indexColumns(columns: MetricsColumn[]): ColumnIndex {
  const idx: ColumnIndex = { time: -1, dims: [], measures: [], currency: -1 }
  columns.forEach((c, i) => {
    if (c.kind === "time") idx.time = i
    else if (c.kind === "dimension") {
      idx.dims.push({ name: c.name, index: i })
      if (c.name === "currency") idx.currency = i
    } else idx.measures.push({ name: c.name, unit: c.unit, index: i })
  })
  return idx
}

export interface PivotSeries {
  key: string
  label: string
  measure: string
  dimensions: MetricsCell[]
  unit?: string
  currency?: string
  // product is the product (product_group or product_id) a series split by
  // product counts.
  product?: string
  // stack is the stack it joins in a stacked chart: its measure's, unless
  // products' figures may not be summed.
  stack?: string
  // color is the series' own when its value has one (a member state).
  color?: string
}

// DimValue is how a dimension's value reads: a short label, its definition
// and, where a chart keeps it apart by meaning, its colour.
export interface DimValue {
  value: string
  label: string
  tip: string
  color?: string
}

// DIM_VALUES are the dimensions whose values read in their own words, in
// their order.
export const DIM_VALUES: Record<string, DimValue[]> = {
  member_state: [
    {
      value: "new",
      label: "New",
      tip: "First month of their first subscription.",
      color: "var(--chart-1)",
    },
    {
      value: "returning",
      label: "Returning",
      tip: "Returned to a subscription after an earlier period ended.",
      color: "var(--chart-2)",
    },
    {
      value: "stable",
      label: "Stable",
      tip: "Second month or later, no billing issue.",
      color: "var(--settled)",
    },
    {
      value: "leaving",
      label: "Leaving",
      tip: "Canceled: access runs to the end of the period they paid for.",
      color: "var(--held)",
    },
    {
      value: "at_risk",
      label: "At risk",
      tip: "In dunning or delinquent, or their card expires before the renewal.",
      color: "var(--failed)",
    },
    {
      value: "unknown",
      label: "Unknown",
      tip: "Their provider has not confirmed the subscription, or the import did not record when it started.",
      color: "var(--inactive)",
    },
    {
      value: "no_subscription",
      label: "No subscription",
      tip: "Access from a grant, a comp or a one-off purchase.",
      color: "var(--chart-3)",
    },
  ],
  checkout_outcome: [
    {
      value: "paid_first_try",
      label: "Paid at first try",
      tip: "Their first attempt went through.",
      color: "var(--settled)",
    },
    {
      value: "paid_after_failure",
      label: "Paid after a failure",
      tip: "A card was refused, then one went through within 7 days.",
      color: "var(--held)",
    },
    {
      value: "lost",
      label: "Lost",
      tip: "A card was refused and nothing went through within 7 days: they gave up.",
      color: "var(--failed)",
    },
    {
      value: "pending",
      label: "Pending",
      tip: "A card was refused under 7 days ago and nothing has gone through yet.",
      color: "var(--inactive)",
    },
  ],
  owner: [
    {
      value: "engine",
      label: "OpenRails-owned",
      tip: "Subscriptions billed on OpenRails' own schedule.",
    },
    {
      value: "nmi_schedule",
      label: "NMI-owned",
      tip: "Subscriptions billed on NMI's recurring schedule.",
    },
    {
      value: "provider",
      label: "Provider-owned",
      tip: "Subscriptions billed by the payment provider.",
    },
    {
      value: "none",
      label: "No subscription",
      tip: "One-time purchases or card verifications without a subscription.",
    },
  ],
  movement: [
    {
      value: "new",
      label: "New",
      tip: "MRR from customers starting their first subscription.",
    },
    {
      value: "expansion",
      label: "Expansion",
      tip: "MRR added by existing customers upgrading or adding subscriptions.",
    },
    {
      value: "reactivation",
      label: "Reactivation",
      tip: "MRR from returning customers who started a subscription after a gap.",
    },
    {
      value: "contraction",
      label: "Contraction",
      tip: "MRR lost from downgrades or reduced subscriptions while still paying.",
    },
    {
      value: "churn",
      label: "Churn",
      tip: "MRR lost from customers whose subscriptions ended.",
    },
    {
      value: "correction",
      label: "Correction",
      tip: "MRR adjustment from a reconciliation or import correction.",
    },
  ],
}

// dimValue is a dimension value's own words, when it has them.
export function dimValue(
  dim: string,
  value: MetricsCell
): DimValue | undefined {
  return DIM_VALUES[dim]?.find((v) => v.value === String(value ?? ""))
}

// ownOrder sorts series whose one dimension (beside a product's) has its
// own values into their order, each in its colour; any other series keeps
// its order.
export function ownOrder<T extends PivotSeries>(
  series: T[],
  dims: string[]
): T[] {
  const rest = dims.filter((d) => !isProductDim(d))
  const own = rest.length === 1 ? DIM_VALUES[rest[0]] : undefined
  if (!own) return series
  const at = dims.indexOf(rest[0])
  const rank = (s: T) =>
    own.findIndex((v) => v.value === String(s.dimensions[at] ?? ""))
  return [...series]
    .sort((a, b) => rank(a) - rank(b))
    .map((s) => ({ ...s, color: own[rank(s)]?.color }))
}

export function filteredCurrency(
  query?: QueryMetricsParams
): string | undefined {
  const currencies = query?.filters?.currency
  return currencies?.length === 1 ? currencies[0].trim() : undefined
}

export function rowCurrency(
  row: MetricsCell[],
  idx: ColumnIndex,
  fallback?: string
): string | undefined {
  return idx.currency >= 0
    ? String(row[idx.currency] ?? "") || undefined
    : fallback
}

// StatChange is how far a figure moved from its comparison: amount in the
// figure's unit (points for a ratio), share relative to the comparison, null
// when that is zero.
export interface StatChange {
  amount: number
  share: number | null
  // before is the value compared with.
  before: number
  // exactAmount and exactBefore carry exact major-unit decimals when both
  // inputs are exact decimals, avoiding float rounding in money displays.
  exactAmount?: string
  exactBefore?: string
}

// statChange is a figure's change from its comparison row: defined only for
// a single value per dimension tuple, and only when the comparison is known
// (a level's comparison is the level less its change, so the amount is its
// net movement). Never sum ratios or unlike monies.
export function statChange(
  result: MetricsResult,
  row: MetricsCell[],
  measureIndex: number
): StatChange | null {
  if (!result.compare_rows || row[measureIndex] === null) return null
  const idx = indexColumns(result.columns)
  const key = (r: MetricsCell[]) =>
    JSON.stringify(idx.dims.map((d) => r[d.index]))
  const currentKey = key(row)
  if (result.rows.filter((r) => key(r) === currentKey).length !== 1) return null
  const previous = result.compare_rows.filter((r) => key(r) === currentKey)
  if (previous.length > 1) return null
  // A flow the window before holds nothing of was none; a rate unknown.
  const unit = idx.measures.find((m) => m.index === measureIndex)?.unit
  if (previous.length === 0)
    return unit === "ratio" ? null : changeOf(row[measureIndex], 0)
  return changeOf(row[measureIndex], previous[0][measureIndex])
}

// changeOf is cur's change from prev, null when either is unknown.
export function changeOf(
  cur: MetricsCell,
  prev: MetricsCell
): StatChange | null {
  if (cur === null || cur === undefined || prev === null || prev === undefined)
    return null
  const now = Number(cur)
  const before = Number(prev)
  if (!Number.isFinite(now) || !Number.isFinite(before)) return null
  const curStr = typeof cur === "string" ? cur : String(cur)
  const prevStr = typeof prev === "string" ? prev : String(prev)
  const exactAmount =
    isAmount(curStr) && isAmount(prevStr)
      ? (subDecimals(curStr, prevStr) ?? undefined)
      : undefined
  return {
    amount: now - before,
    share: before !== 0 ? (now - before) / Math.abs(before) : null,
    before,
    exactAmount,
    exactBefore: isAmount(prevStr) ? prevStr : undefined,
  }
}

// moved reports a change that shows: a ratio's points, anything else's
// share or, against zero, its amount.
export function moved(change: StatChange, unit?: string): boolean {
  if (unit === "ratio") return Math.round(change.amount * 1000) !== 0
  if (change.share !== null) return Math.round(change.share * 1000) !== 0
  if (unit === "money")
    return change.exactAmount !== undefined
      ? !isZeroDecimal(change.exactAmount)
      : change.amount !== 0
  return Math.round(change.amount) !== 0
}

// changeAmount says how far a change moved, signed: a count's percentage
// ("+165.0%"), money's amount ("+$1,761"), a ratio's points ("+1.0 pp").
export function changeAmount(
  change: StatChange,
  unit?: string,
  currency?: string,
  units?: MerchantUnits
): string {
  if (!moved(change, unit)) return "No change"
  const sign = change.amount > 0 ? "+" : "−"
  if (unit === "ratio")
    return `${sign}${(Math.abs(change.amount) * 100).toFixed(1)} pp`
  if (unit === "money") {
    const mag =
      change.exactAmount !== undefined
        ? (absDecimal(change.exactAmount) ?? Math.abs(change.amount))
        : Math.abs(change.amount)
    return `${sign}${formatMeasure(mag, "money", currency, units)}`
  }
  if (change.share === null)
    return `${sign}${Math.abs(change.amount).toLocaleString()}`
  return `${sign}${(Math.abs(change.share) * 100).toFixed(1)}%`
}

// changeLine says a change in one line, signed, from what: "+165.0% from
// 428", "+$1,761 from $79,754", "+1.0 pp from 13.0%". The page's comparison
// says when.
export function changeLine(
  change: StatChange,
  unit?: string,
  currency?: string,
  units?: MerchantUnits
): string {
  const from =
    unit === "money"
      ? formatMeasure(
          change.exactBefore ?? change.before,
          "money",
          currency,
          units
        )
      : formatMeasure(change.before, unit, currency, units)
  return `${changeAmount(change, unit, currency, units)} from ${from}`
}

// collectedRevenue is the revenue a read collected over its range, null unless
// its providers' records reach the range's end: a figure known only part way
// or held back by an undated stale PSP is no comparison.
export function collectedRevenue(
  collected: MetricsResult,
  psp?: string
): string | null {
  if (collected.known_through) return null
  if (
    (collected.freshness ?? []).some(
      (f) =>
        f.has_data &&
        !f.current &&
        !f.known_through &&
        (!psp || f.psp_id === psp)
    )
  )
    return null
  const idx = indexColumns(collected.columns)
  const measure = idx.measures[0]
  if (!measure) return null
  const row = collected.rows[0]
  if (!row) return "0"
  const val = row[measure.index]
  if (val === null || val === undefined) return null
  return String(val)
}

// collectedPausedReason explains why a forecast comparison is paused behind
// stale provider records when collectedRevenue returns null, or null when a
// comparison is available (or absent for a non-freshness reason).
export function collectedPausedReason(
  collected: MetricsResult,
  psp?: string
): string | null {
  if (collectedRevenue(collected, psp) !== null) return null
  const stale = (collected.freshness ?? []).filter(
    (f) => f.has_data && !f.current && (!psp || f.psp_id === psp)
  )
  if (stale.length === 1) {
    return `Comparison paused while ${stale[0].key} catches up`
  }
  if (stale.length > 1) {
    return `Comparison paused while ${stale.map((f) => f.key).join(", ")} catch up`
  }
  if (collected.known_through) {
    return "Comparison paused while provider records catch up"
  }
  return null
}

// One axis (or donut total) may only combine the same measurement unit and
// currency. Counts do not become money just because a currency dimension exists.
// With productName, each product's series are a group apart, named by it:
// figures that count each product's customers apart never share a stack.
export interface SeriesGroup<T extends PivotSeries> {
  key: string
  label: string
  product?: string
  series: T[]
}

export function groupSeries<T extends PivotSeries>(
  series: T[],
  productName?: (id: string) => string
): SeriesGroup<T>[] {
  const groups = new Map<string, SeriesGroup<T>>()
  for (const item of series) {
    const currency = item.unit === "money" ? item.currency : undefined
    const product = productName ? (item.product ?? null) : null
    const key = JSON.stringify([
      item.unit ?? "number",
      currency ?? null,
      product,
    ])
    let group = groups.get(key)
    if (!group) {
      const label =
        item.unit === "money"
          ? currency || "Amount (currency not supplied)"
          : item.unit || "Values"
      group =
        product !== null
          ? { key, label: productName!(product), product, series: [] }
          : { key, label, series: [] }
      groups.set(key, group)
    }
    group.series.push(item)
  }
  return [...groups.values()]
}

export interface Pivoted {
  data: Record<string, number | string | null>[]
  series: PivotSeries[]
}

// Drawn is what a chart draws of a result. A refetch telling the same figures
// keeps each of its parts (the query cache shares what did not change),
// though the read's freshness moves: a current PSP is known through each
// read's own instant.
export interface Drawn {
  columns: MetricsColumn[]
  rows: MetricsCell[][]
  grain?: string
  timezone?: string
  range: { from: string; to: string }
  known_through?: string | null
  // undated: a stale PSP with data has no known-through.
  undated: boolean
}

// exactKey names the pivoted row field that keeps a series' exact wire cell
// (a money decimal string) beside the Number recharts plots, so tooltips
// format the exact value rather than a Number-coerced one.
export function exactKey(seriesKey: string): string {
  return `${seriesKey}:exact`
}

const PLAN_DIMS = new Set(["plan", "from_plan", "to_plan"])

// Trailing PSP / rail tags that often appear at the end of legacy plan slugs.
const PLAN_PROVIDER_SUFFIXES = new Set([
  "mobius",
  "nmi",
  "stripe",
  "ccbill",
  "solana",
  "provider",
  "psp",
])

const PLAN_ACRONYMS: Record<string, string> = {
  vip: "VIP",
  usd: "USD",
  eur: "EUR",
  gbp: "GBP",
  api: "API",
  pro: "Pro",
  hd: "HD",
}

const DURATION_UNITS = new Set([
  "h",
  "hr",
  "hrs",
  "hour",
  "hours",
  "d",
  "day",
  "days",
  "w",
  "wk",
  "wks",
  "week",
  "weeks",
  "m",
  "mo",
  "mos",
  "month",
  "months",
  "y",
  "yr",
  "yrs",
  "year",
  "years",
  "seat",
  "seats",
  "pack",
  "tier",
])

function humanizePlanSlug(slug: string): string {
  const rawTokens = slug.split(/[-_\s]+/).filter(Boolean)
  if (rawTokens.length === 0) return slug
  const tokens = [...rawTokens]
  while (
    tokens.length > 1 &&
    PLAN_PROVIDER_SUFFIXES.has(tokens[tokens.length - 1].toLowerCase())
  ) {
    tokens.pop()
  }
  return tokens
    .map((tok, i) => {
      const lower = tok.toLowerCase()
      const next = tokens[i + 1]?.toLowerCase()
      if (
        /^\d+(?:\.\d{1,2})?$/.test(tok) &&
        (!next || !DURATION_UNITS.has(next))
      ) {
        return `$${tok}`
      }
      if (PLAN_ACRONYMS[lower]) return PLAN_ACRONYMS[lower]
      return lower.charAt(0).toUpperCase() + lower.slice(1)
    })
    .join(" ")
}

// formatPlanLabel turns a raw plan key ("product:premium-monthly-legacy-19-mobius"
// or "basic:basic-plan") into a concise merchant-friendly label.
export function formatPlanLabel(raw: string): string {
  const trimmed = raw.trim()
  if (!trimmed) return ""
  const colon = trimmed.indexOf(":")
  if (colon < 0) return humanizePlanSlug(trimmed)
  const prod = trimmed.slice(0, colon).trim()
  const price = trimmed.slice(colon + 1).trim()
  if (!price) return humanizePlanSlug(prod)
  const prodLower = prod.toLowerCase()
  const priceLower = price.toLowerCase()
  const redundant =
    !prodLower ||
    prodLower === "product" ||
    priceLower === prodLower ||
    priceLower.startsWith(`${prodLower}-`) ||
    priceLower.startsWith(`${prodLower}_`)
  if (redundant) return humanizePlanSlug(price)
  return `${humanizePlanSlug(prod)} · ${humanizePlanSlug(price)}`
}

// IDENTIFIER_DIMS hold identifiers, shown as they are; any other dimension's
// values are words (needs_payment_method reads "needs payment method").
const IDENTIFIER_DIMS = new Set([
  "psp",
  "product_id",
  "product_group",
  "price_id",
  "customer",
  "card_bin",
  "currency",
  "cohort",
])

const CARD_BRAND_LABELS: Record<string, string> = {
  visa: "Visa",
  mastercard: "Mastercard",
  amex: "Amex",
  american_express: "Amex",
  discover: "Discover",
  diners: "Diners Club",
  diners_club: "Diners Club",
  jcb: "JCB",
  unionpay: "UnionPay",
  maestro: "Maestro",
  elo: "Elo",
  mir: "Mir",
  rupay: "RuPay",
  cartes_bancaires: "Cartes Bancaires",
  unknown: "Unknown",
}

export function formatCardBrand(raw: string): string {
  const trimmed = raw.trim()
  if (!trimmed) return ""
  const lower = trimmed.toLowerCase()
  if (CARD_BRAND_LABELS[lower]) return CARD_BRAND_LABELS[lower]
  return lower
    .split(/[_-\s]+/)
    .filter(Boolean)
    .map((w) => w.charAt(0).toUpperCase() + w.slice(1))
    .join(" ")
}

export function dimValueLabel(dim: string, value: MetricsCell): string {
  const text = String(value ?? "")
  const own = dimValue(dim, value)
  if (own) return own.label
  if (PLAN_DIMS.has(dim)) return formatPlanLabel(text)
  if (dim === "card_brand") return formatCardBrand(text)
  return IDENTIFIER_DIMS.has(dim) ? text : text.replaceAll("_", " ")
}

// DimLabel names a dimension's value for people: dimValueLabel, or one that
// also names PSPs by key and products by name.
export type DimLabel = (dim: string, value: MetricsCell) => string

// undatedPSPs is the keys of the stale PSPs with data and no known-through:
// when pspId is given, only that PSP is evaluated so PSP-filtered queries are
// never treated as held by another unrelated undated PSP.
export function undatedPSPs(result: MetricsResult, pspId?: string): string[] {
  return (result.freshness ?? [])
    .filter(
      (f) =>
        f.has_data &&
        !f.current &&
        !f.known_through &&
        (!pspId || f.psp_id === pspId)
    )
    .map((f) => f.key)
}

export type PartialBoundKind = "lower_bound" | "partial" | "partial_syncing"

// NON_PSP_MEASURES read from provider-independent tables across all PSPs
// (product_access, subscriptions, usage/incidents, checkouts) and therefore do
// not exclude undated PSPs like CCBill.
const NON_PSP_MEASURES = new Set([
  "members",
  "net_new_members",
  "cancellations",
  "usage_units",
  "usage_charged",
  "active_customers",
  "customers_at_depletion_risk",
  "open_incidents",
  "webhook_silence_age_seconds",
  "webhook_rejects",
  "webhook_drift_events",
  "scheduled_mrr",
  "scheduled_revenue",
  "scheduled_renewal_loss",
  "expected_renewal_loss",
  "expected_new_sales_daily_rate",
  "expected_new_sales_trend",
  "unconfirmed_mrr",
  "checkouts",
  "checkout_conversion_rate",
])

// BOOK_BACKED_MEASURES include priced subscriptions from all PSPs (including
// undated PSPs whose remaining unpriced subscriptions are still syncing). They
// show "Partial · <psp> syncing" rather than claiming "Excludes <psp>".
const BOOK_BACKED_MEASURES = new Set([
  "mrr",
  "cmrr",
  "subscribers",
  "net_new_mrr",
  "mrr_movements",
  "subscriber_movements",
  "subscribers_gained",
  "subscribers_lost",
  "subscriber_net_change",
  "mrr_at_risk",
  "subscribers_at_risk",
  "net_new_mrr_at_risk",
  "arpa",
  "entry_arpa",
  "ltv",
  "entries",
  "net_expansion_mrr",
  "plan_moves",
  "plan_move_rate",
  "subscriber_churn_rate",
  "nrr",
  "committed_nrr",
  "grr",
  "cohort_retention",
  "cohort_members",
  "renewals_due",
  "expected_renewal_revenue",
  "expected_renewals",
  "expected_cancel_rate",
  "expected_involuntary_rate",
  "expected_rebill_rate",
])

// Signed net-change or average measures can move higher or lower when an
// excluded PSP finishes syncing, so they carry a "partial" qualifier rather
// than a monotonic lower bound ("≥").
const NON_MONOTONIC_MEASURES = new Set([
  "arpa",
  "entry_arpa",
  "ltv",
  "cohort_ltv",
  "net_new_mrr",
  "net_expansion_mrr",
  "mrr_movements",
  "subscriber_net_change",
  "net_new_members",
  "net_new_mrr_at_risk",
])

// partialExcludedPSPs returns the keys of undated active PSPs excluded from a
// combined ("All PSPs") result when at least one other PSP is synced. Returns
// [] when filtered to a single PSP, when no PSP is undated, or when zero PSPs
// are synced (where the result stays blank / held).
export function partialExcludedPSPs(
  result: MetricsResult | undefined,
  pspId?: string
): string[] {
  if (!result || pspId) return []
  const list = result.freshness ?? []
  const hasSynced = list.some(
    (f) => f.has_data && (f.current || Boolean(f.known_through))
  )
  if (!hasSynced) return []
  return list
    .filter((f) => f.has_data && !f.current && !f.known_through)
    .map((f) => f.key)
}

// partialBoundKind classifies how a partial-PSP figure should be qualified:
// "partial_syncing" for book-backed MRR/Churn/NRR/Forecast measures that
// already include priced subscriptions from syncing PSPs, "lower_bound" for
// monotonic payment/attempt/revenue totals (prefixed with "≥"), "partial" for
// payment/attempt/revenue rates and averages, or null for measures unaffected
// by PSP history.
export function partialBoundKind(
  measure: string,
  unit?: string,
  filters?: Record<string, string[]> | null
): PartialBoundKind | null {
  if (!measure || NON_PSP_MEASURES.has(measure)) return null
  if (BOOK_BACKED_MEASURES.has(measure)) return "partial_syncing"
  if (unit === "ratio" || NON_MONOTONIC_MEASURES.has(measure)) return "partial"
  if (measure === "subscriber_movements") {
    const mv = filters?.movement ?? []
    const onlyPositive =
      mv.length > 0 && mv.every((v) => v === "new" || v === "reactivation")
    return onlyPositive ? "lower_bound" : "partial"
  }
  return "lower_bound"
}

export function partialBoundLabel(
  excluded: string[],
  kind?: PartialBoundKind
): string {
  void kind
  const who = excluded.join(", ")
  return `Partial · ${who} syncing`
}

export function partialBoundNote(
  excluded: string[],
  kind: PartialBoundKind,
  unit?: string
): string {
  const who = excluded.join(", ")
  const verb = excluded.length === 1 ? "finishes" : "finish"
  if (kind === "partial_syncing") {
    return `Includes priced subscriptions from ${who}; figure is partial while remaining ${who} subscriptions finish syncing.`
  }
  if (kind === "lower_bound") {
    return `Lower bound while ${who} ${verb} syncing; true total is higher once provider catch-up completes.`
  }
  const noun = unit === "ratio" ? "combined rate" : "combined figure"
  return `Partial while ${who} ${verb} syncing; ${noun} may move higher or lower once provider catch-up completes.`
}

// PROJECTED_MEASURES keep server-projected values past known_through (shading
// the trailing window grey) rather than nulling trailing buckets.
export const PROJECTED_MEASURES = new Set(["members", "net_new_members"])

export function isProjectedMeasure(measure: string): boolean {
  return PROJECTED_MEASURES.has(measure)
}

// pivotTimeSeries turns tabular rows into recharts rows keyed by bucket, one
// series per measure × dimension-value combination. Server-zero-filled
// buckets render as-is; combos absent for a bucket fill 0 so stacks align.
// A ratio with nothing to divide by is no data, not 0%: it stays null; so
// does a value the server reports missing past a stale PSP's known-through,
// or anywhere while one it sums has none.
export function pivotTimeSeries(
  result: Drawn,
  currency?: string,
  label: DimLabel = dimValueLabel
): Pivoted {
  const idx = indexColumns(result.columns)
  if (idx.time < 0) return { data: [], series: [] }
  const product = productDim(idx.dims)
  const { undated } = result
  const ktMs = result.known_through ? Date.parse(result.known_through) : NaN
  const hasKT = Number.isFinite(ktMs)
  const splitByPSPOrRail = idx.dims.some(
    (d) => d.name === "psp" || d.name === "rail"
  )
  const buckets = new Map<string, Record<string, number | string | null>>()
  const series = new Map<string, PivotSeries>()
  for (const row of result.rows) {
    const t = String(row[idx.time])
    const tMs = Date.parse(t)
    let entry = buckets.get(t)
    if (!entry) {
      entry = {
        bucket: formatBucket(t, result.grain, result.timezone),
        bucketISO: t,
      }
      buckets.set(t, entry)
    }
    const dimensions = idx.dims.map((d) => row[d.index])
    const dimLabel = idx.dims
      .map((d) => label(d.name, row[d.index]))
      .filter(Boolean)
      .join(" · ")
    for (const m of idx.measures) {
      const identity = JSON.stringify([m.name, ...dimensions])
      let item = series.get(identity)
      if (!item) {
        item = {
          key: `series-${series.size}`,
          label:
            dimLabel && idx.measures.length > 1
              ? `${m.name} · ${dimLabel}`
              : dimLabel || m.name,
          measure: m.name,
          dimensions,
          unit: m.unit,
          currency:
            m.unit === "money" ? rowCurrency(row, idx, currency) : undefined,
          product: product ? String(row[product.index] ?? "") : undefined,
        }
        series.set(identity, item)
      }
      const cell = row[m.index]
      const missing =
        (undated && !hasKT) || (hasKT && Number.isFinite(tMs) && tMs >= ktMs)
      const empty = m.unit === "ratio" || missing ? null : 0
      entry[item.key] = cell === null ? empty : Number(cell)
      entry[exactKey(item.key)] = cell ?? empty
    }
  }
  const data = [...buckets.entries()]
    .sort(([a], [b]) => {
      const am = Date.parse(a)
      const bm = Date.parse(b)
      if (Number.isFinite(am) && Number.isFinite(bm)) return am - bm
      return a < b ? -1 : a > b ? 1 : 0
    })
    .map(([, entry]) => entry)
  const keys = ownOrder(
    [...series.values()],
    idx.dims.map((d) => d.name)
  )
  for (const entry of data) {
    const tMs = Date.parse(String(entry.bucketISO ?? ""))
    const missing =
      (undated && !hasKT) || (hasKT && Number.isFinite(tMs) && tMs >= ktMs)
    for (const s of keys)
      if (!(s.key in entry)) {
        const projected =
          !splitByPSPOrRail &&
          PROJECTED_MEASURES.has(s.measure) &&
          keys.some(
            (o) =>
              o.measure === s.measure && o.key in entry && entry[o.key] !== null
          )
        const empty = s.unit === "ratio" || (missing && !projected) ? null : 0
        entry[s.key] = empty
        entry[exactKey(s.key)] = empty
      }
  }
  return { data, series: keys }
}

// DonutSlice is one pie slice: the plotted Number beside the exact wire cell
// (under exactKey) the tooltip formats, as the time-series rows do.
export type DonutSlice = PivotSeries & {
  value: number
  [exact: string]: unknown
}

// donutSlices turns the result's rows into slices for the primary measure,
// dropping zero slices.
export function donutSlices(
  result: Pick<MetricsResult, "columns" | "rows">,
  currency?: string,
  label: DimLabel = dimValueLabel
): DonutSlice[] {
  const idx = indexColumns(result.columns)
  const primary = idx.measures[0]
  if (!primary) return []
  const product = productDim(idx.dims)
  const slices = result.rows
    .map((row, i) => {
      const key = `slice-${i}`
      const cell = row[primary.index]
      return {
        key,
        label:
          idx.dims
            .map((d) => label(d.name, row[d.index]))
            .filter(Boolean)
            .join(" · ") || primary.name,
        measure: primary.name,
        dimensions: idx.dims.map((d) => row[d.index]),
        unit: primary.unit,
        currency:
          primary.unit === "money"
            ? rowCurrency(row, idx, currency)
            : undefined,
        product: product ? String(row[product.index] ?? "") : undefined,
        value: Number(cell ?? 0),
        [exactKey(key)]: cell ?? 0,
      }
    })
    .filter((slice) => slice.value !== 0)
  return ownOrder(
    slices,
    idx.dims.map((d) => d.name)
  )
}

// chartColor cycles the shadcn --chart-N tokens.
export function chartColor(i: number): string {
  return `var(--chart-${(i % 5) + 1})`
}

// Payment-health measures open Payments → Health.
const HEALTH_MEASURES = new Set([
  "attempts",
  "authorization_rate",
  "issuer_discretion_decline_rate",
  "processing_error_rate",
  "merchant_refusal_rate",
  "rebills",
  "rebill_rate",
  "first_try_rebill_approval_rate",
  "dunning_recovery_rate",
  "recovered_subscriptions",
  "recovered_revenue",
  "failed_first_payments",
  "buyers",
  "checkout_loss_rate",
  "card_testers",
])

// deepLinkFor maps a widget to the admin page carrying the same filter: health
// measures in any viz open the health page, count stats open their list. Null
// = no sensible link.
export function deepLinkFor(
  query: QueryMetricsParams,
  viz: string = "stat"
): string | null {
  const measures = query.measures ?? []
  if (measures.some((m) => HEALTH_MEASURES.has(m))) return "/payments/health"
  if (viz !== "stat" && viz !== "kpi" && viz !== "breakdown") return null
  const has = (...names: string[]) => names.some((n) => measures.includes(n))
  if (has("mrr_at_risk")) return "/subscriptions?view=at_risk"
  if (has("mrr", "subscribers", "arpa")) return "/subscriptions"
  if (has("cancellations", "subscriber_churn_rate"))
    return "/subscriptions?view=recently_canceled"
  if (has("cash", "payments", "refund_rate", "chargeback_rate"))
    return "/payments"
  if (has("members")) return "/customers?members=true"
  return null
}

// ownRange says in words what a saved query's range covers.
export function ownRange(range: MetricsRange | undefined): string {
  if (!range) return "its saved range"
  if (range.from && range.to) return `${range.from} to ${range.to}`
  const ahead = !range.last && !!range.next
  const m = /^(\d+)([hdwmy])$/.exec((ahead ? range.next : range.last) ?? "")
  if (!m) return "its saved range"
  if (m[1] === "1" && m[2] === "d") return "today"
  const unit = { h: "hour", d: "day", w: "week", m: "month", y: "year" }[m[2]]!
  return `the ${ahead ? "next" : "last"} ${m[1]} ${unit}${m[1] === "1" ? "" : "s"}`
}

export interface FunnelStep {
  key: string
  value: number
  // ofFirst is the share of the first step; fromPrevious of the step before.
  ofFirst: number | null
  fromPrevious: number | null
}

// funnelSteps reads a count by one ordered dimension (order lists its values
// from the first step to the last) as the funnel it describes: each step is
// the rows at it or further.
export function funnelSteps(
  result: MetricsResult,
  order: string[]
): FunnelStep[] {
  const idx = indexColumns(result.columns)
  const dim = idx.dims.find((d) => d.name !== "currency")
  const measure = idx.measures[0]
  if (!dim || !measure) return []
  const at = new Map<string, number>()
  for (const row of result.rows) {
    const key = String(row[dim.index] ?? "")
    at.set(key, (at.get(key) ?? 0) + Number(row[measure.index] ?? 0))
  }
  const keys = order.length > 0 ? order : [...at.keys()]
  const steps: FunnelStep[] = []
  let reached = 0
  for (let i = keys.length - 1; i >= 0; i--) {
    reached += at.get(keys[i]) ?? 0
    steps.unshift({
      key: keys[i],
      value: reached,
      ofFirst: null,
      fromPrevious: null,
    })
  }
  const first = steps[0]?.value ?? 0
  steps.forEach((step, i) => {
    step.ofFirst = first > 0 ? step.value / first : null
    const before = steps[i - 1]?.value ?? 0
    step.fromPrevious = i > 0 && before > 0 ? step.value / before : null
  })
  return steps
}

// SHOWN_CHURN are the churn types the overview's churn tiles show; the
// caption names the rest.
const SHOWN_CHURN = ["voluntary", "involuntary"]

// churnSplitQuery is a churn tile's query by churn_type and unfiltered by
// it, for its caption; null for any other widget.
export function churnSplitQuery(
  viz: string,
  query: QueryMetricsParams
): QueryMetricsParams | null {
  if (
    viz !== "kpi" ||
    query.measures.length !== 1 ||
    query.measures[0] !== "subscriber_churn_rate" ||
    !query.filters?.churn_type
  )
    return null
  const filters = { ...query.filters }
  delete filters.churn_type
  return {
    ...query,
    filters,
    by: [...(query.by ?? []), "churn_type"],
    compare: undefined,
  }
}

// otherChurn is the churn of the types neither churn tile shows, each with
// its rate, when not zero: an unknown cause, chargebacks; by product when
// the tile is split by it.
export function otherChurn(
  result: MetricsResult | undefined
): { type: string; rate: number; product?: string }[] {
  if (!result) return []
  const idx = indexColumns(result.columns)
  const dim = idx.dims.find((d) => d.name === "churn_type")
  const product = productDim(idx.dims)
  const rate = idx.measures[0]
  if (!dim || !rate) return []
  const out: { type: string; rate: number; product?: string }[] = []
  for (const row of result.rows) {
    const type = String(row[dim.index] ?? "")
    const value = Number(row[rate.index] ?? 0)
    if (!SHOWN_CHURN.includes(type) && value > 0)
      out.push({
        type,
        rate: value,
        product: product ? String(row[product.index] ?? "") : undefined,
      })
  }
  return out
}

// pspNarrowable is a widget the PSP picker narrows: every measure takes psp
// and its own query neither groups nor filters by it.
export function pspNarrowable(
  query: QueryMetricsParams,
  dims: (measures: string[]) => string[]
): boolean {
  return (
    query.measures.length > 0 &&
    dims(query.measures).includes("psp") &&
    !query.by?.includes("psp") &&
    !query.filters?.psp
  )
}

export interface NewSalesSplit {
  brandNew: number
  returning: number
  total: number
  brandNewPct: number
  returningPct: number
}

// isNewSalesTileQuery reports whether a KPI widget shows total new sales
// (brand-new + returning acquisitions), eligible for the brand-new / returning
// split subtitle.
export function isNewSalesTileQuery(
  viz: string,
  query: QueryMetricsParams
): boolean {
  if (viz !== "kpi" || query.measures.length !== 1) return false
  const measure = query.measures[0]
  if (measure === "subscribers_gained") return true
  if (measure !== "subscriber_movements") return false
  const mv = query.filters?.movement
  return (
    Boolean(mv?.length) &&
    mv!.length === 2 &&
    mv!.includes("new") &&
    mv!.includes("reactivation")
  )
}

// newSalesSplitQuery asks for brand-new vs returning counts beside a New Sales
// KPI tile so it batches in the same /v1/metrics/batch request.
export function newSalesSplitQuery(
  viz: string,
  query: QueryMetricsParams
): QueryMetricsParams | null {
  if (!isNewSalesTileQuery(viz, query)) return null
  const by = [...(query.by ?? [])]
  if (!by.includes("movement")) by.push("movement")
  return {
    ...query,
    measures: ["subscriber_movements"],
    filters: { ...query.filters, movement: ["new", "reactivation"] },
    by,
    compare: undefined,
  }
}

// newSalesSplit summarizes brand-new (movement="new") vs returning
// (movement="reactivation") counts and percentages from a split query result.
export function newSalesSplit(
  result: MetricsResult | undefined
): NewSalesSplit | null {
  if (!result) return null
  const idx = indexColumns(result.columns)
  const mv = idx.dims.find((d) => d.name === "movement")
  const measure = idx.measures[0]
  if (!mv || !measure) return null
  let brandNew = 0
  let returning = 0
  for (const row of result.rows) {
    const n = Number(row[measure.index] ?? 0)
    if (!Number.isFinite(n) || n <= 0) continue
    const kind = String(row[mv.index] ?? "")
    if (kind === "new") brandNew += n
    else if (kind === "reactivation") returning += n
  }
  const total = brandNew + returning
  if (total <= 0) {
    return {
      brandNew: 0,
      returning: 0,
      total: 0,
      brandNewPct: 0,
      returningPct: 0,
    }
  }
  const brandNewPct = Math.round((brandNew / total) * 100)
  const returningPct = 100 - brandNewPct
  return { brandNew, returning, total, brandNewPct, returningPct }
}

// formatNewSalesSplit formats the crisp tile subtitle (omitting percentages
// when total is zero).
export function formatNewSalesSplit(
  split: NewSalesSplit | null
): string | null {
  if (!split || split.total <= 0) return null
  return `${split.brandNewPct}% brand new (${split.brandNew.toLocaleString()}) · ${split.returningPct}% returning (${split.returning.toLocaleString()})`
}
