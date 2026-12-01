// The dashboard's range, kept in the URL: a preset (?range=7d) or a custom
// span of dates in the accounting timezone (?from=2026-09-01&to=2026-09-30,
// both inclusive). Every widget runs over it except one that keeps its own
// (fixed_range).
import type {
  Compare,
  QueryMetricsParams,
  MetricsRange,
  MetricsResult,
  Widget,
  WidgetChart,
} from "#orck/admin/lib/api/metrics"

import { GROUP_DIM } from "./lib"
import { productScoped, type ProductView } from "./products"
import type { Registry } from "./registry"

// RANGE_PRESETS count back from today, today included, in the unit their
// label names: days in days, months in calendar months ("3m" from 30
// November is 1 September to 30 November), as the API reads "last".
export const RANGE_PRESETS = [
  { value: "7d", label: "Last 7 days" },
  { value: "30d", label: "Last 30 days" },
  { value: "3m", label: "Last 3 months" },
  { value: "6m", label: "Last 6 months" },
  { value: "12m", label: "Last 12 months" },
] as const

export const DEFAULT_PRESET = "30d"

export interface CalendarRange {
  from: string
  to: string
}

export type DashboardRange = { preset: string } | CalendarRange

const DATE = /^\d{4}-\d{2}-\d{2}$/

const validDate = (s: string | null): s is string =>
  !!s && DATE.test(s) && !Number.isNaN(Date.parse(`${s}T00:00:00Z`))

export function rangeFromParams(params: URLSearchParams): DashboardRange {
  const from = params.get("from")
  const to = params.get("to")
  if (validDate(from) && validDate(to)) {
    return from <= to ? { from, to } : { from: to, to: from }
  }
  const preset = params.get("range")
  return {
    preset: RANGE_PRESETS.some((p) => p.value === preset)
      ? preset!
      : DEFAULT_PRESET,
  }
}

// withRange is params showing range; the default preset leaves no trace.
export function withRange(
  params: URLSearchParams,
  range: DashboardRange
): URLSearchParams {
  const p = new URLSearchParams(params)
  p.delete("range")
  p.delete("from")
  p.delete("to")
  if ("from" in range) {
    p.set("from", range.from)
    p.set("to", range.to)
  } else if (range.preset !== DEFAULT_PRESET) {
    p.set("range", range.preset)
  }
  return p
}

export function metricsRange(range: DashboardRange): MetricsRange {
  return "from" in range
    ? { from: range.from, to: range.to }
    : { last: range.preset }
}

const dayMs = 86_400_000

const utcDate = (d: Date) => d.toISOString().slice(0, 10)

// rangeDates is the range as inclusive UTC dates, near enough to count its
// days; the dates a result covers are resolvedDates'. A preset ends today and
// counts back as the API resolves "last": "6m" is six calendar months.
export function rangeDates(
  range: DashboardRange,
  now = new Date()
): CalendarRange {
  if ("from" in range) return range
  const [, n, unit] = /^(\d+)([dwmy])$/.exec(range.preset) ?? ["", "30", "d"]
  const count = Number(n)
  const start = new Date(
    Date.UTC(now.getUTCFullYear(), now.getUTCMonth(), now.getUTCDate() + 1)
  )
  if (unit === "d") start.setUTCDate(start.getUTCDate() - count)
  if (unit === "w") start.setUTCDate(start.getUTCDate() - 7 * count)
  if (unit === "m") start.setUTCMonth(start.getUTCMonth() - count)
  if (unit === "y") start.setUTCFullYear(start.getUTCFullYear() - count)
  return { from: utcDate(start), to: utcDate(now) }
}

// calendarDate is the YYYY-MM-DD date an instant falls on in timeZone.
export function calendarDate(iso: string, timeZone = "UTC"): string {
  const date = new Date(iso)
  if (Number.isNaN(date.getTime())) return iso.slice(0, 10)
  return new Intl.DateTimeFormat("en-CA", {
    timeZone,
    year: "numeric",
    month: "2-digit",
    day: "2-digit",
  }).format(date)
}

// resolvedDates is the inclusive dates a result covers in its timezone, the
// accounting one: its range ends exclusive.
export function resolvedDates(
  result: Pick<MetricsResult, "range" | "timezone">
): CalendarRange | undefined {
  const from = Date.parse(result.range?.from)
  const to = Date.parse(result.range?.to)
  if (!Number.isFinite(from) || !Number.isFinite(to) || from >= to) return
  return {
    from: calendarDate(result.range.from, result.timezone),
    to: calendarDate(new Date(to - 1).toISOString(), result.timezone),
  }
}

export function rangeLabel(
  { from, to }: CalendarRange,
  now = new Date()
): string {
  const fmt = (s: string) =>
    new Date(`${s}T00:00:00Z`).toLocaleDateString(undefined, {
      month: "short",
      day: "numeric",
      year: s.slice(0, 4) === utcDate(now).slice(0, 4) ? undefined : "numeric",
      timeZone: "UTC",
    })
  return from === to ? fmt(from) : `${fmt(from)} – ${fmt(to)}`
}

// MAX_BUCKETS is the metrics API's limit on a time series.
const MAX_BUCKETS = 400
const GRAINS = ["day", "week", "month", "quarter", "year"]
const GRAIN_DAYS: Record<string, number> = {
  day: 1,
  week: 7,
  month: 28,
  quarter: 89,
  year: 365,
}

// fitGrain coarsens grain until the range fits the bucket limit, so a long
// custom range never turns a daily chart into an error.
export function fitGrain(
  grain: string,
  range: DashboardRange,
  now = new Date()
): string {
  const { from, to } = rangeDates(range, now)
  const days = (Date.parse(to) - Date.parse(from)) / dayMs + 1
  let i = Math.max(GRAINS.indexOf(grain), 0)
  while (
    i < GRAINS.length - 1 &&
    days / GRAIN_DAYS[GRAINS[i]] > MAX_BUCKETS - 2
  )
    i++
  return GRAINS[i]
}

// DashboardView is what the page applies to every widget: its range, the
// currency each widget whose measures take one shows alone, the window a
// change is measured against and its products.
export interface DashboardView extends ProductView {
  range: DashboardRange
  dates?: CalendarRange
  currency?: string
  compare?: Compare
}

// widgetQuery is the query a widget runs on a dashboard showing view, as
// the registry says its measures take the view's currency and products;
// onPage, it is read in its page's batch, whose server applies both.
export function widgetQuery(
  widget: Widget,
  view: DashboardView,
  registry: Registry,
  onPage = false
): QueryMetricsParams {
  const query: QueryMetricsParams = widget.fixed_range
    ? { ...widget.query }
    : {
        ...widget.query,
        range:
          widget.viz === "forecast"
            ? aheadOf(view.range)
            : metricsRange(view.range),
      }
  if (!widget.fixed_range && query.grain && query.grain !== "auto")
    query.grain = fitGrain(query.grain, view.range)
  if (view.compare && query.compare) query.compare = view.compare
  if (onPage) return query
  return productScoped(
    inCurrency(query, view.currency, registry),
    view,
    registry
  )
}

// inCurrency is query in currency where its measures take one and it names
// none, as the server applies a page's.
export function inCurrency(
  query: QueryMetricsParams,
  currency: string | undefined,
  registry: Registry
): QueryMetricsParams {
  if (!currency || !registry.takesCurrency(query) || query.filters?.currency)
    return query
  return { ...query, filters: { ...query.filters, currency: [currency] } }
}

// aheadOf is a forecast's range for a page showing range: as long again
// from today.
export function aheadOf(range: DashboardRange): MetricsRange {
  if (!("from" in range)) return { next: range.preset }
  return { next: `${rangeDays(range)}d` }
}

// rangeDays is how many days range spans, today included.
export function rangeDays(range: DashboardRange, now = new Date()): number {
  const { from, to } = rangeDates(range, now)
  return Math.round((Date.parse(to) - Date.parse(from)) / dayMs) + 1
}

// collectedQuery is what renewals brought over the page's range: a
// forecast's comparison.
export function collectedQuery(
  view: DashboardView,
  currency?: string
): QueryMetricsParams {
  return {
    measures: ["cash"],
    range: metricsRange(view.range),
    filters: {
      kind: ["renewal"],
      cash_kind: ["payment"],
      ...(currency ? { currency: [currency] } : {}),
    },
  }
}

// RangeWords say a page's comparison in words: previous for a flow or a
// rate ("in the previous 30 days"), ago for a level ("30 days ago"), last
// for what the range itself held ("in the last 30 days").
export interface RangeWords {
  previous: string
  ago: string
  last: string
}

const UNITS: Record<string, string> = {
  d: "days",
  w: "weeks",
  m: "months",
  y: "years",
}

// rangeWords names range and its comparison in words, a preset in its own
// unit.
export function rangeWords(
  range: DashboardRange,
  compare?: Compare
): RangeWords {
  const preset = "from" in range ? null : /^(\d+)([dwmy])$/.exec(range.preset)
  const span = preset
    ? `${preset[1]} ${UNITS[preset[2]]}`
    : `${rangeDays(range)} days`
  const last = `in the last ${span}`
  if (compare === "previous_year")
    return { previous: "a year before", ago: "a year before", last }
  return { previous: `in the previous ${span}`, ago: `${span} ago`, last }
}

// undatedQuery is the renewals no one has dated over a forecast's range,
// with what the forecast estimates of them from MRR, by the PSP whose read
// would date them.
export function undatedQuery(
  view: DashboardView,
  currency?: string
): QueryMetricsParams {
  return {
    measures: [
      "undated_renewals",
      "undated_renewal_mrr",
      "estimated_renewals_due",
    ],
    by: ["psp"],
    range: aheadOf(view.range),
    ...(currency ? { filters: { currency: [currency] } } : {}),
  }
}

// sparkQuery is a kpi's query by time: a level at each day, a flow each
// day's, a rate each week's (each day's over a week or less, each month's
// past half a year); a tile of a day or less draws its last 30 days by day.
export function sparkQuery(
  query: QueryMetricsParams,
  rate = false
): QueryMetricsParams {
  const last = query.range?.last ?? ""
  const short = /^\d+h$/.test(last) || last === "1d"
  const days = short ? 30 : queryDays(query)
  const grain = rate
    ? days <= 7
      ? "day"
      : days <= 183
        ? "week"
        : "month"
    : days > MAX_BUCKETS - 2
      ? "week"
      : "day"
  return {
    ...query,
    by: ["time", ...(query.by ?? [])],
    grain,
    range: short ? { last: "30d" } : query.range,
    compare: undefined,
  }
}

// chartQuery is a kpi's chart by day (a rate by week) over the tile's range:
// the chart's measures, dimensions and filters, with the tile's own filters
// the chart's measures take (the page's currency, a PSP, products) and its
// split by product.
export function chartQuery(
  chart: WidgetChart,
  query: QueryMetricsParams,
  takes: string[],
  rate = false
): QueryMetricsParams {
  const filters: Record<string, string[]> = { ...chart.filters }
  for (const [dim, values] of Object.entries(query.filters ?? {}))
    if (takes.includes(dim) && !(dim in filters)) filters[dim] = values
  const split = takes.includes(GROUP_DIM) && query.by?.includes(GROUP_DIM)
  return sparkQuery(
    {
      measures: chart.measures,
      by: [...(split ? [GROUP_DIM] : []), ...(chart.by ?? [])],
      filters,
      range: query.range,
    },
    rate
  )
}

// oneSeries reports whether a tile's chart is one line: one measure, no
// dimension apart. Only such a chart is also the tile's sparkline.
export function oneSeries(chart: WidgetChart): boolean {
  return chart.measures.length === 1 && !chart.by?.length
}

// queryDays is how many days a query's range spans, near enough to pick a
// grain.
function queryDays(query: QueryMetricsParams): number {
  const r = query.range
  if (!r) return 30
  const rel = /^(\d+)([hdwmy])$/.exec(r.last ?? r.next ?? "")
  if (rel) {
    const n = Number(rel[1])
    return { h: n / 24, d: n, w: 7 * n, m: 31 * n, y: 366 * n }[
      rel[2] as "h" | "d" | "w" | "m" | "y"
    ]
  }
  if (r.from && r.to)
    return Math.round((Date.parse(r.to) - Date.parse(r.from)) / dayMs) + 1
  return 30
}
