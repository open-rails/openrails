// Payments → Health: the metrics queries behind each panel, the shaping of
// their results, and the list URL every tile and cell opens. Metric and list
// filters share names, so a drill-down carries them unchanged; only the PSP
// differs (metrics group by its key, lists take its id).
import type {
  MetricsCell,
  QueryMetricsParams,
  MetricsResult,
} from "#orba/lib/api/metrics"
import {
  formatMeasure,
  indexColumns,
  undatedPSPs,
} from "#orba/pages/dashboard/lib"

export const OWNERS = [
  { value: "", label: "All owners" },
  { value: "nmi_schedule", label: "NMI-owned" },
  { value: "engine", label: "OpenRails-owned" },
  { value: "provider", label: "Provider-owned" },
] as const

export const RANGES = [
  { value: "24h", label: "Last 24 hours" },
  { value: "7d", label: "Last 7 days" },
  { value: "30d", label: "Last 30 days" },
  { value: "90d", label: "Last 90 days" },
] as const

export const isHourlyScope = (scope: Scope) => scope.last === "24h"

// Scope is the page's controls: owner, PSP id and the trailing range.
export interface Scope {
  owner: string
  psp?: { id: string }
  last: string
}

type Filters = Record<string, string[]>

export const NEW_CARD: Filters = {
  kind: ["verify", "initial"],
  card_entry: ["new"],
}
export const FAILED_OUTCOMES = ["declined", "refused", "error"]
export const FIRST_FAILED = ["declined", "refused", "error", "missed"]

function scoped(scope: Scope, extra: Filters = {}): Filters | undefined {
  const out: Filters = { ...extra }
  if (scope.owner) out.owner = [scope.owner]
  if (scope.psp) out.psp = [scope.psp.id]
  return Object.keys(out).length ? out : undefined
}

// scopedPspOnly applies the PSP filter without owner, for measures whose
// dimensions do not include subscription ownership (vamp_ratio, refund_rate,
// disputes, fraud_warnings).
function scopedPspOnly(scope: Scope, extra: Filters = {}): Filters | undefined {
  const out: Filters = { ...extra }
  if (scope.psp) out.psp = [scope.psp.id]
  return Object.keys(out).length ? out : undefined
}

export interface Tile {
  id: string
  title: string
  measure: string
  // lower: a rise is bad news.
  better: "lower" | "higher"
  // highlightNonZero draws extra attention when a non-zero rate signals a
  // problem excluded from authorization_rate (processing errors or refusals).
  highlightNonZero?: "error" | "warn"
  note?: string
  // info explains the KPI in an inline popover tooltip.
  info?: string
  query: (scope: Scope) => QueryMetricsParams
  list?: "attempts" | "cycles"
  listFilters?: Filters
}

const compared = (
  measures: string[],
  scope: Scope,
  filters: Filters = {}
): QueryMetricsParams => ({
  measures,
  range: { last: scope.last },
  filters: scoped(scope, filters),
  compare: "previous_period",
})

const comparedPspOnly = (
  measures: string[],
  scope: Scope,
  filters: Filters = {}
): QueryMetricsParams => ({
  measures,
  range: { last: scope.last },
  filters: scopedPspOnly(scope, filters),
  compare: "previous_period",
})

// TILES are the eight headline Payment Health KPIs rendered in STAT_TILES_4.
export const TILES: Tile[] = [
  {
    id: "authorization-rate",
    title: "Authorization rate",
    measure: "authorization_rate",
    better: "higher",
    info: "Share of issuer-answered payment attempts that were approved. Excludes processing errors and merchant/gateway refusals.",
    query: (scope) => compared(["authorization_rate"], scope),
    list: "attempts",
    listFilters: {},
  },
  {
    id: "processing-error-rate",
    title: "Processing error rate",
    measure: "processing_error_rate",
    better: "lower",
    highlightNonZero: "error",
    note: "Excluded from authorization rate",
    info: "Share of payment attempts that failed from PSP, network, or gateway processing errors before an issuer decision. Excluded from authorization rate.",
    query: (scope) => compared(["processing_error_rate"], scope),
    list: "attempts",
    listFilters: { outcome: ["error"] },
  },
  {
    id: "merchant-refusal-rate",
    title: "Merchant refusal rate",
    measure: "merchant_refusal_rate",
    better: "lower",
    highlightNonZero: "warn",
    note: "Excluded from authorization rate",
    info: "Share of payment attempts blocked by merchant or gateway rules (AVS, CVV, velocity, fraud filters) before reaching the card's bank. Excluded from authorization rate.",
    query: (scope) => compared(["merchant_refusal_rate"], scope),
    list: "attempts",
    listFilters: { outcome: ["refused"] },
  },
  {
    id: "first-try-rebill",
    title: "First-try rebill approval",
    measure: "first_try_rebill_approval_rate",
    better: "higher",
    info: "Share of attempted subscription renewals approved on the first try, before any dunning retries. Compare with Renewals paid to see dunning lift.",
    query: (scope) => compared(["first_try_rebill_approval_rate"], scope),
    list: "cycles",
    listFilters: {},
  },
  {
    id: "rebill-rate",
    title: "Renewals paid",
    measure: "rebill_rate",
    better: "higher",
    info: "Share of due subscription renewals eventually paid, including recoveries from dunning retries and card updates. Compare with First-try rebill approval.",
    query: (scope) => compared(["rebill_rate"], scope),
    list: "cycles",
    listFilters: {},
  },
  {
    id: "vamp-ratio",
    title: "Visa chargeback ratio (VAMP)",
    measure: "vamp_ratio",
    better: "lower",
    info: "Visa's combined fraud and dispute monitoring ratio (TC40 fraud warnings plus TC15 disputes over settled Visa sales).",
    query: (scope) => comparedPspOnly(["vamp_ratio"], scope),
  },
  {
    id: "refund-rate",
    title: "Refund rate",
    measure: "refund_rate",
    better: "lower",
    info: "Settled refunds as a share of settled sales in the selected window.",
    query: (scope) => comparedPspOnly(["refund_rate"], scope),
  },
  {
    id: "missed",
    title: "Missed rebills",
    measure: "rebills",
    better: "lower",
    info: "Due subscription renewal cycles where no charge attempt was recorded in the selected window.",
    query: (scope) =>
      compared(["rebills"], scope, { first_outcome: ["missed"] }),
    list: "cycles",
    listFilters: { first_outcome: ["missed"] },
  },
]

// DUNNING_TILES are the three headline dunning recovery ROI KPIs rendered on
// Payment Health: recovery rate, distinct subscriptions saved, and settled
// revenue saved by dunning, each with period-over-period comparison.
export const DUNNING_TILES: Tile[] = [
  {
    id: "dunning-recovery-rate",
    title: "Dunning recovery rate",
    measure: "dunning_recovery_rate",
    better: "higher",
    info: "Share of failed or missed renewal cycles later collected through retries or card updates.",
    query: (scope) => compared(["dunning_recovery_rate"], scope),
    list: "cycles",
    listFilters: { first_outcome: FIRST_FAILED },
  },
  {
    id: "recovered-subscriptions",
    title: "Subscriptions recovered",
    measure: "recovered_subscriptions",
    better: "higher",
    info: "Distinct subscriptions saved by dunning recovery in the selected window.",
    query: (scope) => compared(["recovered_subscriptions"], scope),
    list: "cycles",
    listFilters: { first_outcome: FIRST_FAILED, outcome: ["collected"] },
  },
  {
    id: "recovered-revenue",
    title: "Revenue saved by dunning",
    measure: "recovered_revenue",
    better: "higher",
    info: "Settled revenue collected from renewals recovered after a failed or missed first try.",
    query: (scope) => compared(["recovered_revenue"], scope),
    list: "cycles",
    listFilters: { first_outcome: FIRST_FAILED, outcome: ["collected"] },
  },
]

export const riskQueries = (scope: Scope) => {
  const grain = isHourlyScope(scope) ? "hour" : "auto"
  return {
    // card_testers supports psp (not owner).
    cardTesters: {
      measures: ["card_testers"],
      by: ["time"],
      grain,
      range: { last: scope.last },
      filters: scopedPspOnly(scope),
    } satisfies QueryMetricsParams,
    fraudWarnings: {
      measures: ["fraud_warnings"],
      by: ["time", "outcome"],
      grain,
      range: { last: scope.last },
      filters: scopedPspOnly(scope),
    } satisfies QueryMetricsParams,
    disputesByReason: {
      measures: ["disputes"],
      by: ["dispute_reason"],
      range: { last: scope.last },
      filters: scopedPspOnly(scope),
      order: [{ measure: "disputes", dir: "desc" }],
      limit: 10,
    } satisfies QueryMetricsParams,
  }
}

export const acquirerQueries = (scope: Scope) => {
  const by = (dim: "psp" | "card_brand" | "card_bin"): QueryMetricsParams => ({
    measures: [
      "attempts",
      "authorization_rate",
      "issuer_discretion_decline_rate",
    ],
    by: [dim],
    range: { last: scope.last },
    filters: scoped(scope),
    order: [{ measure: "attempts", dir: "desc" }],
    limit: 10,
  })
  return {
    byPsp: by("psp"),
    byBrand: by("card_brand"),
    byBin: by("card_bin"),
  }
}

export interface TileValue {
  value: MetricsCell
  unit?: string
  currency?: string
  // extraCurrencies holds additional currencies for a multi-currency money tile
  // (never summed across currencies).
  extraCurrencies?: { currency: string; value: MetricsCell }[]
  // change is the move from the previous period: percentage points for a
  // rate, the difference for a count or primary currency's money; null when
  // either side is empty.
  change: number | null
  worse: boolean
}

export function tileValue(
  result: MetricsResult | undefined,
  tile: Tile
): TileValue | undefined {
  if (!result) return undefined
  const idx = indexColumns(result.columns)
  const m = idx.measures.find((c) => c.name === tile.measure)
  if (!m) return undefined
  if (m.unit === "money") {
    const curDim = idx.dims.find((d) => d.name === "currency")?.index ?? -1
    const byCurrency = (rows: MetricsCell[][] | undefined) => {
      const map = new Map<string, MetricsCell>()
      for (const r of rows ?? []) {
        const cur = curDim >= 0 ? String(r[curDim] ?? "") : ""
        const val = r[m.index] ?? null
        if (val !== null) map.set(cur, val)
      }
      return map
    }
    const curMap = byCurrency(result.rows)
    const prevMap = byCurrency(result.compare_rows)
    const allCurrentNull =
      result.rows.length > 0 && result.rows.every((r) => r[m.index] === null)
    if (allCurrentNull || (curMap.size === 0 && prevMap.size === 0)) {
      return { value: null, unit: m.unit, change: null, worse: false }
    }
    const entries = [...curMap.entries()].sort(
      (a, b) => Number(b[1]) - Number(a[1]) || a[0].localeCompare(b[0])
    )
    let currency: string
    let current: MetricsCell
    let extraCurrencies: { currency: string; value: MetricsCell }[] | undefined
    if (entries.length > 0) {
      currency = entries[0][0]
      current = entries[0][1]
      if (entries.length > 1) {
        extraCurrencies = entries
          .slice(1)
          .map(([c, v]) => ({ currency: c, value: v }))
      }
    } else {
      const prevEntries = [...prevMap.entries()].sort(
        (a, b) => Number(b[1]) - Number(a[1]) || a[0].localeCompare(b[0])
      )
      currency = prevEntries[0][0]
      current = 0
    }
    const previous =
      prevMap.get(currency) ?? (result.compare_rows !== undefined ? 0 : null)
    let change: number | null = null
    if (current !== null && previous !== null) {
      change = Number(current) - Number(previous)
      if (!Number.isFinite(change)) change = null
    }
    const significant = isSignificantChange({ change, unit: m.unit })
    const worse =
      significant &&
      change !== null &&
      (tile.better === "lower" ? change > 0 : change < 0)
    return {
      value: current,
      unit: m.unit,
      currency: currency || undefined,
      extraCurrencies,
      change,
      worse,
    }
  }
  const current = result.rows[0]?.[m.index] ?? null
  const previous = result.compare_rows?.[0]?.[m.index] ?? null
  let change: number | null = null
  if (current !== null && previous !== null) {
    change = Number(current) - Number(previous)
    if (!Number.isFinite(change)) change = null
  }
  const significant = isSignificantChange({ change, unit: m.unit })
  const worse =
    significant &&
    change !== null &&
    (tile.better === "lower" ? change > 0 : change < 0)
  return { value: current, unit: m.unit, change, worse }
}

// isSignificantChange clamps near-zero deltas that would otherwise display as
// "-0.0 pp" (green) or "+0.0 pp" (red) when rounded to one decimal place.
export function isSignificantChange(
  v: Pick<TileValue, "change" | "unit">
): boolean {
  if (v.change === null || !Number.isFinite(v.change)) return false
  if (v.unit === "ratio") return Math.abs(v.change * 100) >= 0.05
  if (v.unit === "money") return Math.abs(v.change) >= 0.005
  return Math.round(v.change) !== 0
}

// tileAlertTone avoids turning the whole Processing error rate card bright red
// for trace rates like 0.05%: >= 1% is red, >= 0.2% is subtle amber, < 0.2% is
// neutral; Merchant refusal rate warns at >= 1%.
export function tileAlertTone(
  tile: Pick<Tile, "highlightNonZero">,
  numeric: number
): "error" | "warn" | null {
  if (!tile.highlightNonZero || !Number.isFinite(numeric) || numeric <= 0)
    return null
  if (tile.highlightNonZero === "error") {
    if (numeric >= 0.01) return "error"
    if (numeric >= 0.002) return "warn"
    return null
  }
  return numeric >= 0.01 ? "warn" : null
}

export function formatChange(v: TileValue): string {
  if (v.change === null) return "no previous period"
  if (!isSignificantChange(v)) return "No change vs previous period"
  const sign = v.change > 0 ? "+" : "-"
  if (v.unit === "ratio")
    return `${sign}${(Math.abs(v.change) * 100).toFixed(1)} pp vs previous period`
  if (v.unit === "money")
    return `${sign}${formatMeasure(Math.abs(v.change), "money", v.currency)} vs previous period`
  return `${sign}${Math.abs(v.change).toLocaleString()} vs previous period`
}

export const trendQueries = (scope: Scope) => {
  const hourly = isHourlyScope(scope)
  const series = (
    measure: string,
    filters: Filters = {}
  ): QueryMetricsParams => ({
    measures: [measure],
    by: ["time", "owner"],
    grain: hourly ? "hour" : "week",
    range: { last: hourly ? "24h" : "12w" },
    filters: scoped(scope, filters),
  })
  return {
    newCard: series("authorization_rate", NEW_CARD),
    rebill: series("first_try_rebill_approval_rate"),
  }
}

export const CHECKOUT_OUTCOMES = [
  { key: "paid_first_try", label: "Paid first try", tone: "settled" },
  { key: "paid_after_failure", label: "Paid after retry", tone: "held" },
  { key: "lost", label: "Lost", tone: "failed" },
  { key: "pending", label: "Pending", tone: "muted" },
] as const

export type CheckoutOutcomeTone = (typeof CHECKOUT_OUTCOMES)[number]["tone"]

export const DECLINE_CAUSE_LABELS: Record<string, string> = {
  customer: "Customer",
  issuer: "Issuer",
  fraud: "Fraud",
  merchant: "Merchant / gateway",
  processing: "Processing error",
  unknown: "Unknown",
}

const CODE_ACRONYMS: Record<string, string> = {
  avs: "AVS",
  cvv: "CVV",
  cvc: "CVC",
  bin: "BIN",
  psp: "PSP",
  nmi: "NMI",
  pin: "PIN",
  api: "API",
  id: "ID",
  zip: "ZIP",
  "3ds": "3DS",
}

// humanizeCode formats raw snake_case codes ("insufficient_funds", "do_not_honor")
// into readable labels ("Insufficient funds", "Do not honor") while leaving
// short uppercase gateway codes ("Y", "N", "M") untouched.
export function humanizeCode(raw: string): string {
  const trimmed = raw.trim()
  if (!trimmed) return ""
  if (/^[A-Z0-9]{1,3}$/.test(trimmed)) return trimmed
  const words = trimmed
    .split(/[_-]+/)
    .filter(Boolean)
    .map((word, index) => {
      const lower = word.toLowerCase()
      if (CODE_ACRONYMS[lower]) return CODE_ACRONYMS[lower]
      return index === 0
        ? lower.charAt(0).toUpperCase() + lower.slice(1)
        : lower
    })
  return words.join(" ")
}

export function declineCauseLabel(cause: string): string {
  return DECLINE_CAUSE_LABELS[cause] ?? humanizeCode(cause)
}

// GENERIC_DECLINE_CODES are gateway codes that carry no specific CVV/AVS
// meaning on their own; when backend evidence refines them into incorrect_cvc
// or incorrect_zip, distinguish the row from direct codes such as 225.
const GENERIC_DECLINE_CODES = new Set([
  "200",
  "201",
  "220",
  "generic_decline",
  "card_declined",
  "do_not_honor",
])

export function declineReasonLabel(
  reason: string,
  code = ""
): { label: string; title?: string } {
  if (!reason) return { label: "—" }
  const base = humanizeCode(reason)
  const trimmedCode = code.trim()
  if (trimmedCode && GENERIC_DECLINE_CODES.has(trimmedCode)) {
    if (reason === "incorrect_cvc") {
      return {
        label: `${base} (CVV mismatch)`,
        title: `Gateway returned ${trimmedCode} alongside a failed CVV check`,
      }
    }
    if (reason === "incorrect_zip") {
      return {
        label: `${base} (AVS mismatch)`,
        title: `Gateway returned ${trimmedCode} alongside a postal code AVS mismatch`,
      }
    }
  }
  return { label: base, title: reason }
}

// GATEWAY_CODE_LABELS maps published NMI/gateway response codes to concise
// meanings so rows sharing a normalized decline reason remain distinguishable.
export const GATEWAY_CODE_LABELS: Record<string, string> = {
  "200": "Declined by processor",
  "201": "Do not honor",
  "202": "Insufficient funds",
  "203": "Over limit",
  "204": "Transaction not allowed",
  "220": "Incorrect payment information",
  "221": "No such card issuer",
  "222": "No card number on file with issuer",
  "223": "Expired card",
  "224": "Invalid expiration date",
  "225": "Invalid card security code",
  "226": "Invalid PIN",
  "240": "Call issuer",
  "250": "Pick up card",
  "251": "Lost card",
  "252": "Stolen card",
  "253": "Fraudulent card",
  "260": "Declined (see response text)",
  "261": "Stop all recurring payments",
  "262": "Stop this recurring program",
  "263": "Update cardholder data available",
  "264": "Retry in a few days",
  "300": "Rejected by gateway",
  "400": "Transaction error at processor",
  "410": "Invalid merchant configuration",
  "411": "Merchant account inactive",
  "420": "Communication error",
  "421": "Communication error with issuer",
  "430": "Duplicate transaction",
  "440": "Processor format error",
  "441": "Invalid transaction information",
  "460": "Processor feature not available",
  "461": "Unsupported card type",
}

export function gatewayCodeLabel(code: string): string | null {
  const trimmed = code.trim()
  if (!trimmed) return null
  return GATEWAY_CODE_LABELS[trimmed] ?? null
}

export const AVS_RESULT_LABELS: Record<string, string> = {
  Y: "Address + ZIP match",
  X: "Exact match (address + 9-digit ZIP)",
  D: "Address + postal code match (intl)",
  F: "Address + postal code match (UK)",
  M: "Address + postal code match (intl)",
  Z: "ZIP matches (address no match)",
  W: "9-digit ZIP matches (address no match)",
  P: "Postal code matches (address not checked)",
  A: "Address matches (ZIP no match)",
  B: "Address matches (postal code not checked)",
  N: "Neither address nor ZIP matches",
  C: "Neither matches (intl)",
  I: "Address not verified (intl)",
  U: "Address unavailable",
  S: "AVS not supported by issuer",
  G: "Non-US issuer does not participate",
  R: "Retry — issuer unavailable",
  E: "AVS error / invalid data",
  "0": "AVS not checked",
  O: "No AVS response",
  K: "Cardholder name matches",
  L: "Cardholder name + ZIP match",
  H: "Cardholder name + address + ZIP match",
}

export const CVV_RESULT_LABELS: Record<string, string> = {
  M: "Match",
  Y: "Match",
  N: "No match",
  P: "Not processed",
  S: "Should be on card, not provided",
  U: "Issuer unable to process",
  X: "No response from issuer",
  I: "Invalid / failed",
}

export function checkCodeMeaning(
  dimension: "avs_result" | "cvv_result",
  code: string
): string | null {
  const key = code.trim().toUpperCase()
  if (!key) return null
  return dimension === "avs_result"
    ? (AVS_RESULT_LABELS[key] ?? null)
    : (CVV_RESULT_LABELS[key] ?? null)
}

// isResultHeld reports when provider freshness blanked a metrics result's
// figures (all rows null for the measure, or an empty result held back when
// zero in-scope PSPs are synced) so panels show a freshness notice rather than
// fake zeros. Passing pspId scopes freshness checks to the selected PSP.
export function isResultHeld(
  result: MetricsResult | undefined,
  measureName?: string,
  pspId?: string
): boolean {
  if (!result) return false
  const idx = indexColumns(result.columns)
  const target = measureName
    ? idx.measures.find((m) => m.name === measureName)
    : idx.measures[0]
  if (!target) return false
  if (result.rows.length > 0) {
    return result.rows.every((r) => r[target.index] === null)
  }
  const inScope = (result.freshness ?? []).filter(
    (f) => f.has_data && (!pspId || f.psp_id === pspId)
  )
  if (inScope.some((f) => f.current || Boolean(f.known_through))) {
    return false
  }
  return undatedPSPs(result, pspId).length > 0 && !result.known_through
}

// checkoutFrictionQueries reads clean first-purchase buyer outcomes and failed
// first-payment causes with suspected card testers and renewals excluded.
export const checkoutFrictionQueries = (scope: Scope) => ({
  // buyers supports psp (not owner).
  outcomes: {
    measures: ["buyers"],
    by: ["checkout_outcome"],
    range: { last: scope.last },
    filters: scopedPspOnly(scope),
  } satisfies QueryMetricsParams,
  // failed_first_payments supports psp (not owner).
  failuresByCause: {
    measures: ["failed_first_payments"],
    by: ["decline_cause"],
    range: { last: scope.last },
    filters: scopedPspOnly(scope),
    order: [{ measure: "failed_first_payments", dir: "desc" }],
  } satisfies QueryMetricsParams,
})

export interface CheckoutOutcomeRow {
  key: string
  label: string
  tone: CheckoutOutcomeTone
  count: number
  share: number | null
}

export interface CheckoutOutcomeSummary {
  total: number | null
  rows: CheckoutOutcomeRow[]
  held: boolean
}

export function checkoutOutcomeSummary(
  result: MetricsResult | undefined,
  pspId?: string
): CheckoutOutcomeSummary {
  if (!result) return { total: 0, rows: [], held: false }
  const idx = indexColumns(result.columns)
  const outcomeIdx =
    idx.dims.find((d) => d.name === "checkout_outcome")?.index ?? -1
  const countIdx = idx.measures.find((m) => m.name === "buyers")?.index ?? -1
  if (outcomeIdx < 0 || countIdx < 0) return { total: 0, rows: [], held: false }
  if (isResultHeld(result, "buyers", pspId)) {
    return { total: null, rows: [], held: true }
  }
  const counts = new Map<string, number>()
  for (const r of result.rows) {
    const raw = r[countIdx]
    if (raw === null || raw === undefined) continue
    const k = String(r[outcomeIdx] ?? "")
    const n = Number(raw)
    if (Number.isFinite(n) && n > 0) counts.set(k, (counts.get(k) ?? 0) + n)
  }
  const total = CHECKOUT_OUTCOMES.reduce(
    (sum, o) => sum + (counts.get(o.key) ?? 0),
    0
  )
  return {
    total,
    held: false,
    rows: CHECKOUT_OUTCOMES.map((o) => {
      const count = counts.get(o.key) ?? 0
      return {
        key: o.key,
        label: o.label,
        tone: o.tone,
        count,
        share: total > 0 ? count / total : null,
      }
    }),
  }
}

export interface FirstPaymentFailureRow {
  cause: string
  label: string
  count: number
  share: number
}

export function firstPaymentFailureRows(
  result: MetricsResult | undefined
): FirstPaymentFailureRow[] {
  if (!result) return []
  const idx = indexColumns(result.columns)
  const causeIdx =
    idx.dims.find((d) => d.name === "decline_cause")?.index ?? -1
  const countIdx =
    idx.measures.find((m) => m.name === "failed_first_payments")?.index ?? -1
  if (causeIdx < 0 || countIdx < 0) return []
  const rows: { cause: string; count: number }[] = []
  for (const r of result.rows) {
    const raw = r[countIdx]
    if (raw === null || raw === undefined) continue
    const cause = String(r[causeIdx] ?? "")
    const count = Number(raw)
    if (cause && Number.isFinite(count) && count > 0)
      rows.push({ cause, count })
  }
  const total = rows.reduce((sum, r) => sum + r.count, 0)
  return rows
    .sort((a, b) => b.count - a.count)
    .map((r) => ({
      cause: r.cause,
      label: declineCauseLabel(r.cause),
      count: r.count,
      share: total > 0 ? r.count / total : 0,
    }))
}

export const reasonsQuery = (scope: Scope): QueryMetricsParams => ({
  measures: ["attempts"],
  by: ["decline_cause", "reason", "response_code"],
  range: { last: scope.last },
  filters: scoped(scope, { outcome: FAILED_OUTCOMES }),
  compare: "previous_period",
})

export interface ReasonRow {
  cause: string
  reason: string
  code: string
  count: number
  share: number
  // previous is the count in the previous period (null when freshness held it).
  previous: number | null
}

export interface ReasonGroup {
  cause: string
  count: number
  share: number
  rows: ReasonRow[]
}

// reasonGroups nests cause → reason → code, largest first; share is of all
// failed attempts in the range. Null cells (freshness-held) are never coerced to 0.
export function reasonGroups(result: MetricsResult | undefined): ReasonGroup[] {
  if (!result) return []
  const idx = indexColumns(result.columns)
  const col = (name: string) =>
    idx.dims.find((d) => d.name === name)?.index ?? -1
  const [cat, rsn, code] = [
    col("decline_cause"),
    col("reason"),
    col("response_code"),
  ]
  const measure = idx.measures[0]?.index ?? -1
  if (cat < 0 || rsn < 0 || code < 0 || measure < 0) return []
  if (isResultHeld(result)) return []
  const key = (r: MetricsCell[]) => JSON.stringify([r[cat], r[rsn], r[code]])
  const compareHeld =
    (result.compare_rows?.length ?? 0) > 0 &&
    (result.compare_rows ?? []).every((r) => r[measure] === null)
  const previous = new Map<string, number | null>()
  for (const r of result.compare_rows ?? []) {
    const raw = r[measure]
    previous.set(key(r), raw === null || raw === undefined ? null : Number(raw))
  }
  const rows: ReasonRow[] = []
  for (const r of result.rows) {
    const raw = r[measure]
    if (raw === null || raw === undefined) continue
    const n = Number(raw)
    if (!Number.isFinite(n)) continue
    const k = key(r)
    const prev = compareHeld
      ? null
      : previous.has(k)
        ? (previous.get(k) ?? null)
        : result.compare_rows !== undefined
          ? 0
          : null
    rows.push({
      cause: String(r[cat] ?? ""),
      reason: String(r[rsn] ?? ""),
      code: String(r[code] ?? ""),
      count: n,
      share: 0,
      previous: prev,
    })
  }
  const total = rows.reduce((sum, r) => sum + r.count, 0)
  const groups = new Map<string, ReasonGroup>()
  for (const r of rows) {
    r.share = total ? r.count / total : 0
    let g = groups.get(r.cause)
    if (!g) {
      g = { cause: r.cause, count: 0, share: 0, rows: [] }
      groups.set(r.cause, g)
    }
    g.count += r.count
    g.rows.push(r)
  }
  return [...groups.values()]
    .map((g) => ({
      ...g,
      share: total ? g.count / total : 0,
      rows: g.rows.sort((a, b) => b.count - a.count),
    }))
    .sort((a, b) => b.count - a.count)
}

export const checkQueries = (scope: Scope) => {
  const by = (dim: string): QueryMetricsParams => ({
    measures: ["attempts"],
    by: [dim, "outcome"],
    range: { last: scope.last },
    filters: scoped(scope, NEW_CARD),
  })
  return { avs: by("avs_result"), cvv: by("cvv_result") }
}

export interface CheckRow {
  result: string
  attempts: number
  failureRate: number | null
}

// checkRows folds attempts by a check's result and outcome into each
// result's attempts and the share that failed. Null cells (freshness-held) are
// never coerced to 0.
export function checkRows(result: MetricsResult | undefined): CheckRow[] {
  if (!result) return []
  const idx = indexColumns(result.columns)
  const dim = idx.dims[0]?.index ?? -1
  const outcome = idx.dims.find((d) => d.name === "outcome")?.index ?? -1
  const count = idx.measures.find((m) => m.name === "attempts")?.index ?? -1
  if (dim < 0 || outcome < 0 || count < 0) return []
  if (isResultHeld(result, "attempts")) return []
  const byResult = new Map<string, { attempts: number; failed: number }>()
  for (const r of result.rows) {
    const raw = r[count]
    if (raw === null || raw === undefined) continue
    const n = Number(raw)
    if (!Number.isFinite(n)) continue
    const key = String(r[dim] ?? "")
    const row = byResult.get(key) ?? { attempts: 0, failed: 0 }
    row.attempts += n
    if (FAILED_OUTCOMES.includes(String(r[outcome]))) row.failed += n
    byResult.set(key, row)
  }
  return [...byResult]
    .map(([key, r]) => ({
      result: key,
      attempts: r.attempts,
      failureRate: r.attempts ? r.failed / r.attempts : null,
    }))
    .sort((a, b) => b.attempts - a.attempts)
}

export const RECOVERY_ATTEMPTS = ["1", "2", "3", "4", "5+"]
export const RECOVERY_DAYS = [1, 3, 7, 14, 30]

export const RECOVERED_BY_LABELS: Record<string, string> = {
  dunning_retry: "Automatic retry",
  customer_retry: "Customer retry",
  updated_card: "Card updated",
  late_provider_charge: "Late provider charge",
}

export const recoveryQueries = (scope: Scope) => {
  const q = (
    measures: string[],
    by: string[],
    filters: Filters = {}
  ): QueryMetricsParams => ({
    measures,
    by,
    range: { last: scope.last },
    filters: scoped(scope, filters),
  })
  const recovered = { outcome: ["recovered"] }
  return {
    // All due cycles whose first rebill failed (including open in dunning so
    // recent recoveries do not right-censor the denominator).
    rate: q(["rebills"], ["owner"], {
      outcome: ["recovered", "lost", "open"],
      first_outcome: FIRST_FAILED,
    }),
    byAttempt: q(["rebills"], ["owner", "recovery_attempt"], recovered),
    byDays: q(["rebills"], ["owner", "days_to_recover"], recovered),
    byChannel: q(
      ["recovered_subscriptions", "recovered_revenue"],
      ["recovered_by"]
    ),
  }
}

export interface RecoveryChannelRow {
  channel: string
  label: string
  currency: string
  subscriptions: number
  revenue: MetricsCell
}

// recoveryChannelRows folds recovered_subscriptions and recovered_revenue by
// recovered_by (and implicit currency) into sorted rows, skipping empty channels.
export function recoveryChannelRows(
  result: MetricsResult | undefined
): RecoveryChannelRow[] {
  if (!result) return []
  const idx = indexColumns(result.columns)
  const chanIdx = idx.dims.find((d) => d.name === "recovered_by")?.index ?? -1
  const curIdx = idx.dims.find((d) => d.name === "currency")?.index ?? -1
  const subIdx =
    idx.measures.find((m) => m.name === "recovered_subscriptions")?.index ?? -1
  const revIdx =
    idx.measures.find((m) => m.name === "recovered_revenue")?.index ?? -1
  if (chanIdx < 0 || subIdx < 0 || revIdx < 0) return []
  const rows: RecoveryChannelRow[] = []
  for (const r of result.rows) {
    const rawSubs = r[subIdx]
    const revenue = r[revIdx] ?? null
    if (rawSubs === null && revenue === null) continue
    const channel = String(r[chanIdx] ?? "")
    const subscriptions = Number(rawSubs ?? 0)
    if (!channel || (subscriptions <= 0 && Number(revenue ?? 0) <= 0)) continue
    rows.push({
      channel,
      label: RECOVERED_BY_LABELS[channel] ?? humanizeCode(channel),
      currency: curIdx >= 0 ? String(r[curIdx] ?? "") : "",
      subscriptions,
      revenue,
    })
  }
  return rows.sort(
    (a, b) =>
      Number(b.revenue ?? 0) - Number(a.revenue ?? 0) ||
      b.subscriptions - a.subscriptions ||
      a.channel.localeCompare(b.channel)
  )
}

export interface RecoveryCurve {
  owner: string
  // points[i] is the share of failed cycles recovered by step i.
  points: number[]
}

// recoveryCurves turns recoveries per step into cumulative shares of failed
// cycles: a step's share is its recoveries over the owner's closed cycles
// whose first rebill failed.
export function recoveryCurves(
  closed: MetricsResult | undefined,
  steps: MetricsResult | undefined,
  dimension: "recovery_attempt" | "days_to_recover"
): RecoveryCurve[] {
  if (!closed || !steps) return []
  const r = indexColumns(closed.columns)
  const s = indexColumns(steps.columns)
  const rOwner = r.dims.find((d) => d.name === "owner")?.index ?? -1
  const rCount = r.measures[0]?.index ?? -1
  const sOwner = s.dims.find((d) => d.name === "owner")?.index ?? -1
  const sStep = s.dims.find((d) => d.name === dimension)?.index ?? -1
  const sCount = s.measures[0]?.index ?? -1
  if ([rOwner, rCount, sOwner, sStep, sCount].includes(-1)) return []
  const failed = new Map<string, number>()
  for (const row of closed.rows) {
    const count = Number(row[rCount] ?? 0)
    if (count > 0) failed.set(String(row[rOwner]), count)
  }
  const buckets =
    dimension === "recovery_attempt" ? RECOVERY_ATTEMPTS : RECOVERY_DAYS
  const out: RecoveryCurve[] = []
  for (const [owner, denominator] of failed) {
    const points = buckets.map((bucket) => {
      let recovered = 0
      for (const row of steps.rows) {
        if (String(row[sOwner]) !== owner || row[sStep] === "") continue
        const step = String(row[sStep])
        const within =
          dimension === "recovery_attempt"
            ? RECOVERY_ATTEMPTS.indexOf(step) <=
              RECOVERY_ATTEMPTS.indexOf(String(bucket))
            : Number(step) <= Number(bucket)
        if (within) recovered += Number(row[sCount] ?? 0)
      }
      return recovered / denominator
    })
    out.push({ owner, points })
  }
  return out.sort((a, b) => a.owner.localeCompare(b.owner))
}

export const missedQuery = (scope: Scope): QueryMetricsParams => ({
  measures: ["rebills"],
  by: ["miss_reason", "psp"],
  range: { last: scope.last },
  filters: scoped(scope, { first_outcome: ["missed"] }),
})

export interface MissedRow {
  reason: string
  psp: string
  count: number
}

export function missedRows(result: MetricsResult | undefined): MissedRow[] {
  if (!result || isResultHeld(result)) return []
  const idx = indexColumns(result.columns)
  const reason = idx.dims.find((d) => d.name === "miss_reason")?.index ?? -1
  const psp = idx.dims.find((d) => d.name === "psp")?.index ?? -1
  const count = idx.measures[0]?.index ?? -1
  if (reason < 0 || psp < 0 || count < 0) return []
  return result.rows
    .filter((r) => r[count] !== null && r[count] !== undefined)
    .map((r) => ({
      reason: String(r[reason] ?? ""),
      psp: String(r[psp] ?? ""),
      count: Number(r[count]),
    }))
    .filter((r) => r.reason !== "" && Number.isFinite(r.count) && r.count > 0)
    .sort((a, b) => b.count - a.count)
}

// coverageQuery: how OpenRails learned of the providers' own charges.
export const coverageQuery = (scope: Scope): QueryMetricsParams => ({
  measures: ["attempts"],
  by: ["psp", "observed_via"],
  range: { last: scope.last },
  filters: scoped(scope, { source: ["provider_schedule"] }),
})

export interface CoverageRow {
  psp: string
  webhook: number
  pull: number
  // coverage is the share learned by webhook.
  coverage: number | null
}

export function coverageRows(result: MetricsResult | undefined): CoverageRow[] {
  if (!result || isResultHeld(result)) return []
  const idx = indexColumns(result.columns)
  const psp = idx.dims.find((d) => d.name === "psp")?.index ?? -1
  const via = idx.dims.find((d) => d.name === "observed_via")?.index ?? -1
  const count = idx.measures[0]?.index ?? -1
  if (psp < 0 || via < 0 || count < 0) return []
  const rows = new Map<string, CoverageRow>()
  for (const r of result.rows) {
    const raw = r[count]
    if (raw === null || raw === undefined) continue
    const n = Number(raw)
    if (!Number.isFinite(n)) continue
    const key = String(r[psp] ?? "")
    let row = rows.get(key)
    if (!row) {
      row = { psp: key, webhook: 0, pull: 0, coverage: null }
      rows.set(key, row)
    }
    if (r[via] === "webhook") row.webhook += n
    else if (r[via] === "pull") row.pull += n
  }
  return [...rows.values()]
    .map((row) => {
      const seen = row.webhook + row.pull
      return { ...row, coverage: seen ? row.webhook / seen : null }
    })
    .sort((a, b) => a.psp.localeCompare(b.psp))
}

// listURL opens the attempt or cycle list with the panel's filters, the page's
// scope and the query's resolved range.
export function listURL(
  list: "attempts" | "cycles",
  filters: Filters,
  scope: Scope,
  range?: { from: string; to: string },
  pspId?: string
): string {
  const p = new URLSearchParams()
  for (const [key, values] of Object.entries(
    list === "cycles" ? renewalAttempts(filters) : filters
  ))
    if (values.length) p.set(key, values.join(","))
  if (scope.owner && !p.has("owner")) p.set("owner", scope.owner)
  const psp = pspId ?? scope.psp?.id
  if (psp) p.set("psp_id", psp)
  if (range) {
    p.set("from", range.from)
    p.set("to", range.to)
  }
  return `/payments?${p.toString()}`
}

// renewalAttempts are the Payments list's filters for a renewal figure: its
// renewals' charges, failed at the first try, or the retries that collected
// them. Missed/failed cycles always filter to failed attempts rather than
// opening all approved renewals.
function renewalAttempts(filters: Filters): Filters {
  const failedFirst = (filters.first_outcome?.length ?? 0) > 0
  if (failedFirst && filters.outcome?.includes("collected"))
    return { kind: ["dunning_retry", "customer_retry"], outcome: ["approved"] }
  if (failedFirst)
    return { tab: ["failed"], kind: ["rebill"], outcome: FAILED_OUTCOMES }
  return { kind: ["rebill"] }
}
