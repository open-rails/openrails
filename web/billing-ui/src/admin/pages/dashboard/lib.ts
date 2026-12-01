// Result-shaping helpers for dashboard widgets: unit-aware formatting,
// time-series pivoting, and deep links (every count tile links to its list).
import type {
  MetricsCell,
  MetricsColumn,
  QueryMetricsParams,
  MetricsRange,
  MetricsResult,
} from "#orck/admin/lib/api/metrics"
import { formatSummaryAmount, type MerchantUnits } from "#orck/admin/lib/format"

// formatMeasure renders one measure cell by its column unit.
export function formatMeasure(
  value: MetricsCell,
  unit: string | undefined,
  currency?: string,
  units?: MerchantUnits
): string {
  if (value === null || value === undefined) return "—"
  // "money" cells are exact decimal strings of native units at the
  // currency's scale: the registry's, or a merchant unit's (units); a tile
  // or chart shows a fiat amount to the cent.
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
      tip: "First month of a subscription, their first or after earlier access.",
      color: "var(--chart-1)",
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
  return {
    amount: now - before,
    share: before !== 0 ? (now - before) / Math.abs(before) : null,
    before,
  }
}

// moved reports a change that shows: a ratio's points, anything else's
// share or, against zero, its amount, rounding to something.
export function moved(change: StatChange, unit?: string): boolean {
  if (unit === "ratio") return Math.round(change.amount * 1000) !== 0
  if (change.share !== null) return Math.round(change.share * 1000) !== 0
  return Math.round(change.amount) !== 0
}

const roundedMoney = (n: number, currency?: string, units?: MerchantUnits) =>
  formatMeasure(String(Math.round(n)), "money", currency, units)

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
  if (unit === "money")
    return `${sign}${roundedMoney(Math.abs(change.amount), currency, units)}`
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
      ? roundedMoney(change.before, currency, units)
      : formatMeasure(change.before, unit, currency, units)
  return `${changeAmount(change, unit, currency, units)} from ${from}`
}

// collectedRevenue is the renewal revenue a read collected over its range,
// null unless its providers' records reach the range's end: a figure
// known only part way is no comparison.
export function collectedRevenue(collected: MetricsResult): string | null {
  if (collected.known_through) return null
  const idx = indexColumns(collected.columns)
  const measure = idx.measures[0]
  if (!measure) return null
  const row = collected.rows[0]
  return row ? String(row[measure.index] ?? 0) : "0"
}

// Undated is the renewals no one has dated yet: how many, their MRR, what
// the forecast counts of them from that MRR, and the PSPs whose read would
// date them.
export interface Undated {
  count: number
  mrr: string
  estimated: string
  psps: string[]
}

// undatedOf sums an undated renewals read by psp; keyOf names a PSP.
export function undatedOf(
  result: MetricsResult | undefined,
  keyOf: (id: string) => string
): Undated | null {
  if (!result) return null
  const idx = indexColumns(result.columns)
  const count = idx.measures.find((m) => m.name === "undated_renewals")
  const mrr = idx.measures.find((m) => m.name === "undated_renewal_mrr")
  const due = idx.measures.find((m) => m.name === "estimated_renewals_due")
  const psp = idx.dims.find((d) => d.name === "psp")
  if (!count || !mrr) return null
  let n = 0
  let money = 0
  let estimated = 0
  const psps: string[] = []
  for (const row of result.rows) {
    const c = Number(row[count.index] ?? 0)
    if (c <= 0) continue
    n += c
    money += Number(row[mrr.index] ?? 0)
    if (due) estimated += Number(row[due.index] ?? 0)
    const id = psp ? String(row[psp.index] ?? "") : ""
    if (id && !psps.includes(keyOf(id))) psps.push(keyOf(id))
  }
  return n > 0
    ? { count: n, mrr: String(money), estimated: String(estimated), psps }
    : null
}

// undatedText says what the forecast estimated from MRR and what would
// date it: "2,836 renewals estimated from MRR ($62,924), no confirmed date
// until mobius is read".
export function undatedText(
  undated: Undated,
  mrr: string,
  text: (s: string) => string
): string {
  const who = undated.psps.length
    ? undated.psps.join(", ")
    : text("its provider")
  return `${undated.count.toLocaleString()} ${text(undated.count === 1 ? "renewal" : "renewals")} ${text("estimated from MRR")} (${mrr}), ${text("no confirmed date until")} ${who} ${text(undated.psps.length > 1 ? "are read" : "is read")}`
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

// IDENTIFIER_DIMS hold identifiers, shown as they are; any other dimension's
// values are words (needs_payment_method reads "needs payment method").
const IDENTIFIER_DIMS = new Set([
  "psp",
  "product_id",
  "product_group",
  "price_id",
  "from_plan",
  "to_plan",
  "plan",
  "customer",
  "card_bin",
  "currency",
  "cohort",
  "discount_code",
])

export function dimValueLabel(dim: string, value: MetricsCell): string {
  const text = String(value ?? "")
  const own = dimValue(dim, value)
  if (own) return own.label
  return IDENTIFIER_DIMS.has(dim) ? text : text.replaceAll("_", " ")
}

// DimLabel names a dimension's value for people: dimValueLabel, or one that
// also names PSPs by key and products by name.
export type DimLabel = (dim: string, value: MetricsCell) => string

// undatedPSPs is the keys of the stale PSPs with data and no known-through:
// the result is incomplete over its whole range for them.
export function undatedPSPs(result: MetricsResult): string[] {
  return (result.freshness ?? [])
    .filter((f) => f.has_data && !f.current && !f.known_through)
    .map((f) => f.key)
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
  const buckets = new Map<string, Record<string, number | string | null>>()
  const series = new Map<string, PivotSeries>()
  for (const row of result.rows) {
    const t = String(row[idx.time])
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
        undated || (!!result.known_through && t >= result.known_through)
      const empty = m.unit === "ratio" || missing ? null : 0
      entry[item.key] = cell === null ? empty : Number(cell)
      entry[exactKey(item.key)] = cell ?? empty
    }
  }
  const data = [...buckets.entries()]
    .sort(([a], [b]) => (a < b ? -1 : 1))
    .map(([, entry]) => entry)
  const keys = ownOrder(
    [...series.values()],
    idx.dims.map((d) => d.name)
  )
  for (const entry of data) {
    for (const s of keys)
      if (!(s.key in entry)) {
        const empty = s.unit === "ratio" ? null : 0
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
  "purchases",
  "rebills",
  "rebill_rate",
  "first_try_rebill_approval_rate",
  "dunning_recovery_rate",
  "failed_first_payments",
  "buyers",
  "checkout_loss_rate",
  "card_testers",
  "card_test_attempts",
  "card_trying_customers",
  "card_trying_attempts",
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
  if (has("entitled_customers", "members")) return "/customers"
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
